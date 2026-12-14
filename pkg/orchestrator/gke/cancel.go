// Copyright 2026 "Google LLC"
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package gke

import (
	"fmt"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/k8s"
	"maps"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

const (
	// gatewayGracePeriod protects gateways a concurrent submit may have just created.
	gatewayGracePeriod = 2 * time.Minute
)

// storageConsumerGVRs are the kinds that may reference a gateway claim. ReplicaSets are covered by Deployments.
var storageConsumerGVRs = []schema.GroupVersionResource{
	k8s.PodGVR, k8s.JobSetGVR, k8s.JobGVR, k8s.CronJobGVR, k8s.DeploymentGVR, k8s.StatefulSetGVR, k8s.DaemonsetGVR,
}

// CancelJob deletes a job from the GKE cluster by name.
// Jobs are filtered via cluster name and location provided through CancelOptions.
func (g *GKEOrchestrator) CancelJob(name string, opts orchestrator.CancelOptions) error {
	g.client.Namespace = opts.GKENamespace
	if err := g.configureKubectl(opts.ClusterName, opts.ClusterLocation, opts.ProjectID); err != nil {
		return err
	}

	if _, err := g.client.RequireKubeClient(); err != nil {
		return fmt.Errorf("failed to initialize k8s client: %w", err)
	}

	ns, err := g.client.CurrentNamespace(opts.ClusterName, opts.ClusterLocation, opts.ProjectID)
	if err != nil {
		return err
	}
	foundNamespace := ns

	// Read before the delete so this job's gateways skip the grace period and slice teardown polling only runs for dynamic TPU JobSets.
	actionVerb, ownClaims, mayOwnTPUSlices := g.resolveCancelActionVerb(foundNamespace, name)
	if actionVerb == "Cleanup" {
		logging.Info("Cleaning up resources for finished job '%s' in cluster '%s'...", name, opts.ClusterName)
	} else {
		logging.Info("Canceling job '%s' in cluster '%s'...", name, opts.ClusterName)
	}

	if !g.client.JobSetEnabled() {
		return g.cancelFallbackOrReportNotFound(foundNamespace, name, actionVerb, ownClaims, nil, nil, false)
	}

	// Sweep the whole namespace to also catch gateways of TTL-deleted jobs.
	if err := g.client.KubeClient.DeleteJobSet(foundNamespace, name); err != nil {
		return g.handleDeleteJobSetError(foundNamespace, name, actionVerb, ownClaims, err)
	}
	logging.Info("%s operation on Job '%s' completed successfully.", actionVerb, name)
	if mayOwnTPUSlices {
		g.waitForOwnedSlicesTeardown(foundNamespace, name)
	}
	g.reclaimStorageGateways(foundNamespace, name, ownClaims)
	return nil
}

func (g *GKEOrchestrator) resolveCancelActionVerb(namespace, name string) (string, []string, bool) {
	if !g.client.JobSetEnabled() {
		verb, claims := g.peekBatchJobActionVerb(namespace, name)
		return verb, claims, false
	}
	js, err := g.client.KubeClient.GetResource(k8s.JobSetGVR, namespace, name)
	if err == nil && js != nil {
		verb := "Cancel"
		if isFinished(js) {
			verb = "Cleanup"
		}
		return verb, collectClaimNames(js.Object), k8s.JobSetMayOwnTPUSlices(js)
	}
	if g.isJobSetAPIAbsent(err) {
		verb, claims := g.peekBatchJobActionVerb(namespace, name)
		return verb, claims, false
	}
	return "Cancel", nil, true
}

func (g *GKEOrchestrator) handleDeleteJobSetError(namespace, name, actionVerb string, ownClaims []string, err error) error {
	opErr := fmt.Errorf("%s operation failed for %s in namespace %s: %w", strings.ToLower(actionVerb), name, namespace, err)
	if !g.isJobSetAPIAbsent(err) {
		return opErr
	}
	return g.cancelFallbackOrReportNotFound(namespace, name, actionVerb, ownClaims, err, opErr, true)
}

func (g *GKEOrchestrator) peekBatchJobActionVerb(namespace, name string) (string, []string) {
	jobObj, err := g.client.KubeClient.GetResource(k8s.JobGVR, namespace, name)
	if err != nil || jobObj == nil || jobObj.GetLabels()[k8s.WorkloadLabel] != name {
		return "Cancel", nil
	}
	verb := "Cancel"
	if isFinished(jobObj) {
		verb = "Cleanup"
	}
	return verb, collectClaimNames(jobObj.Object)
}

func (g *GKEOrchestrator) cancelFallbackOrReportNotFound(namespace, name, actionVerb string, ownClaims []string, origErr, opErr error, jobSetAttempted bool) error {
	deleted, fallbackVerb, fallbackClaims, fallbackErr := g.cancelFallbackBatchJob(namespace, name)
	if fallbackErr != nil {
		return fallbackErr
	}
	if deleted {
		logging.Info("%s operation on Job '%s' completed successfully.", fallbackVerb, name)
		g.reclaimStorageGatewaysForWorkload(namespace, name, fallbackClaims, true)
		return nil
	}
	if jobSetAttempted {
		logging.Info("Job '%s' was not found in namespace '%s'; it may already have been removed by --gke-ttl-after-finished. Checking for unused storage gateways...", name, namespace)
		g.reclaimStorageGatewaysForWorkload(namespace, name, ownClaims, false)
	} else {
		logging.Info("Standalone batch/v1 Job '%s' was not found in namespace '%s' (%s is set; JobSets were not considered). Checking for unused storage gateways...", name, namespace, k8s.DisableJobSetEnvVar)
		// DeleteJobSet was not attempted (e.g. GCLUSTER_DISABLE_JOBSET=1), so a live JobSet
		// with the same name may still exist; do not exempt it from grace-period or consumer checks.
		g.reclaimStorageGatewaysForWorkload(namespace, "", nil, true)
	}
	if origErr != nil && apierrors.IsNotFound(origErr) && opErr != nil {
		return opErr
	}
	if !jobSetAttempted {
		return fmt.Errorf("%s operation failed for %s in namespace %s (%s is set; JobSets were not considered): %w",
			strings.ToLower(actionVerb), name, namespace, k8s.DisableJobSetEnvVar, apierrors.NewNotFound(k8s.JobGVR.GroupResource(), name))
	}
	return fmt.Errorf("%s operation failed for %s in namespace %s: %w",
		strings.ToLower(actionVerb), name, namespace, apierrors.NewNotFound(k8s.JobGVR.GroupResource(), name))
}

// cancelFallbackBatchJob deletes a standalone batch/v1 Job (and its companion headless Service) when the
// JobSet API is absent (NoMatch) or the JobSet object is NotFound. It reads each object first and requires
// label gcluster.google.com/workload=<name> so unrelated same-named objects are never deleted.
func (g *GKEOrchestrator) cancelFallbackBatchJob(namespace, name string) (bool, string, []string, error) {
	jobObj, err := g.client.KubeClient.GetResource(k8s.JobGVR, namespace, name)
	if err != nil {
		if !k8s.IsNotFoundOrNoMatchError(err) {
			return false, "", nil, fmt.Errorf("failed to inspect batch/v1 Job %q in namespace %q before fallback cancel: %w", name, namespace, err)
		}
		jobObj = nil
	}
	if jobObj == nil {
		svcDeleted, svcErr := g.deleteOwnedFallbackService(namespace, name)
		if svcErr != nil {
			return false, "", nil, svcErr
		}
		if svcDeleted {
			return true, "Cleanup", nil, nil
		}
		return false, "", nil, nil
	}
	if jobObj.GetLabels()[k8s.WorkloadLabel] != name {
		logging.Warn("Refusing to delete batch/v1 Job '%s' in namespace '%s': missing label %s=%s.", name, namespace, k8s.WorkloadLabel, name)
		return false, "", nil, fmt.Errorf("refusing to delete batch/v1 Job %q in namespace %q: missing required label %s=%s", name, namespace, k8s.WorkloadLabel, name)
	}

	verb := "Cancel"
	if isFinished(jobObj) {
		verb = "Cleanup"
	}
	ownClaims := collectClaimNames(jobObj.Object)
	if err := g.client.KubeClient.DeleteResource(k8s.JobGVR, namespace, name, preconditionsFor(jobObj, false)); err != nil && !apierrors.IsNotFound(err) {
		return false, "", nil, fmt.Errorf("failed to delete batch/v1 Job %q in namespace %q: %w", name, namespace, err)
	}
	if _, svcErr := g.deleteOwnedFallbackService(namespace, name); svcErr != nil {
		return false, "", nil, svcErr
	}
	return true, verb, ownClaims, nil
}

func (g *GKEOrchestrator) deleteOwnedFallbackService(namespace, name string) (bool, error) {
	svcObj, err := g.client.KubeClient.GetResource(k8s.ServiceGVR, namespace, name)
	if err != nil {
		if k8s.IsNotFoundOrNoMatchError(err) {
			return false, nil
		}
		logging.Warn("Could not verify ownership of Service '%s' in namespace '%s': %v. Skipping Service cleanup.", name, namespace, err)
		return false, fmt.Errorf("failed to inspect headless Service %q in namespace %q: %w", name, namespace, err)
	}
	if svcObj == nil {
		return false, nil
	}
	if svcObj.GetLabels()[k8s.WorkloadLabel] != name || isJobSetOwnedJob(svcObj) {
		logging.Warn("Refusing to delete Service '%s' in namespace '%s': not a standalone gcluster-managed Service (%s=%s).", name, namespace, k8s.WorkloadLabel, name)
		return false, nil
	}
	if err := g.client.KubeClient.DeleteResource(k8s.ServiceGVR, namespace, name, preconditionsFor(svcObj, false)); err != nil && !apierrors.IsNotFound(err) {
		logging.Warn("Failed to delete headless Service '%s' in namespace '%s': %v", name, namespace, err)
		return false, fmt.Errorf("failed to delete headless Service %q in namespace %q: %w", name, namespace, err)
	}
	return true, nil
}

// reclaimStorageGateways deletes unused toolkit gateways in the namespace. Failures only warn.
func (g *GKEOrchestrator) reclaimStorageGateways(namespace, cancelledJobSet string, ownClaims []string) {
	g.reclaimStorageGatewaysForWorkload(namespace, cancelledJobSet, ownClaims, false)
}

func (g *GKEOrchestrator) reclaimStorageGatewaysForWorkload(namespace, cancelledWorkload string, ownClaims []string, batchJobOnly bool) {
	if g.client.KubeClient == nil {
		return
	}
	pvcs, err := g.client.KubeClient.ListResources(k8s.PVCGVR, namespace, k8s.ManagedByLabel+"="+k8s.ManagedByValue, "")
	if err != nil {
		logging.Warn("Could not list managed storage gateways in namespace '%s': %v", namespace, err)
		return
	}
	pvcs = slices.DeleteFunc(pvcs, func(pvc unstructured.Unstructured) bool {
		return !isToolkitGatewayClaimName(pvc.GetName()) || withinGracePeriod(&pvc, cancelledWorkload, ownClaims)
	})
	if len(pvcs) == 0 {
		return
	}

	// No re-check needed: the PVC delete is conditional on the resourceVersion listed above, and every submit
	// bumps it by re-stamping last-claimed-at, so a gateway claimed after this scan fails the delete.
	consumers, err := g.namespaceClaimConsumers(namespace, cancelledWorkload, batchJobOnly)
	if err != nil {
		logging.Warn("Skipping storage cleanup in namespace '%s': failed to determine active storage consumers: %v", namespace, err)
		return
	}
	for i := range pvcs {
		if user, used := consumers[pvcs[i].GetName()]; used {
			logging.Info("Storage gateway '%s' is still used by %s in namespace '%s'. Preserving gateway.", pvcs[i].GetName(), user, namespace)
			continue
		}
		g.deleteStorageGateway(namespace, &pvcs[i])
	}
}

// withinGracePeriod reports whether a submit may still be creating the job that claimed pvc. The cancelled job's own
// claim is exempt, identified by last-claimed-by, or by ownClaims for PVCs rendered without the annotations.
func withinGracePeriod(pvc *unstructured.Unstructured, cancelledJobSet string, ownClaims []string) bool {
	annotations := pvc.GetAnnotations()
	claimedBy, stamped := annotations[k8s.LastClaimedByAnnotation]
	if stamped && cancelledJobSet != "" && claimedBy == cancelledJobSet {
		return false
	}
	if !stamped && slices.Contains(ownClaims, pvc.GetName()) {
		return false
	}
	claimed := pvc.GetCreationTimestamp().Time
	if at, err := time.Parse(time.RFC3339Nano, annotations[k8s.LastClaimedAtAnnotation]); err == nil && at.After(claimed) {
		claimed = at
	}
	return time.Since(claimed) < gatewayGracePeriod
}

// preconditionsFor pins a delete to the exact object version that was inspected.
func preconditionsFor(obj *unstructured.Unstructured, withVersion bool) *metav1.Preconditions {
	pre := &metav1.Preconditions{}
	if uid := obj.GetUID(); uid != "" {
		pre.UID = &uid
	}
	if rv := obj.GetResourceVersion(); withVersion && rv != "" {
		pre.ResourceVersion = &rv
	}
	return pre
}

// gatewayPV returns the PV bound to pvc (nil if none) and whether cleanup may proceed.
func (g *GKEOrchestrator) gatewayPV(namespace string, pvc *unstructured.Unstructured) (*unstructured.Unstructured, bool) {
	claim := pvc.GetName()
	pvName, _, _ := unstructured.NestedString(pvc.Object, "spec", "volumeName")
	if pvName == "" {
		return nil, true
	}
	pv, err := g.client.KubeClient.GetResource(k8s.PVGVR, "", pvName)
	switch {
	case apierrors.IsNotFound(err):
		return nil, true
	case err != nil:
		logging.Warn("Skipping cleanup of storage gateway '%s' in namespace '%s': could not read PersistentVolume '%s' to verify ownership: %v", claim, namespace, pvName, err)
		return nil, false
	case pv.GetLabels()[k8s.ManagedByLabel] != k8s.ManagedByValue:
		logging.Warn("PersistentVolume '%s' bound to gateway '%s' does not carry the '%s: %s' label. Refusing to delete storage gcluster does not own.", pvName, claim, k8s.ManagedByLabel, k8s.ManagedByValue)
		return nil, false
	}
	return pv, true
}

func (g *GKEOrchestrator) deleteStorageGateway(namespace string, pvc *unstructured.Unstructured) {
	claim := pvc.GetName()
	pv, ok := g.gatewayPV(namespace, pvc)
	if !ok {
		return
	}

	err := g.client.KubeClient.DeleteResource(k8s.PVCGVR, namespace, claim, preconditionsFor(pvc, true))
	switch {
	case apierrors.IsConflict(err):
		logging.Info("Storage gateway '%s' was claimed by another job during cleanup. Preserving gateway.", claim)
		return
	case err != nil && !apierrors.IsNotFound(err):
		logging.Warn("Failed to delete PersistentVolumeClaim '%s' in namespace '%s': %v", claim, namespace, err)
		return
	}
	if pv == nil {
		logging.Info("Reclaimed storage gateway PVC '%s'. Bucket and share data are unaffected.", claim)
		return
	}
	pvName := pv.GetName()
	// Only remove the PV that was bound to this exact claim; a recreated PV belongs to a newer gateway.
	if uid, _, _ := unstructured.NestedString(pv.Object, "spec", "claimRef", "uid"); uid != "" && uid != string(pvc.GetUID()) {
		logging.Info("Reclaimed storage gateway PVC '%s'; PersistentVolume '%s' is bound to a newer claim and was kept.", claim, pvName)
		return
	}
	if err := g.client.KubeClient.DeleteResource(k8s.PVGVR, "", pvName, preconditionsFor(pv, false)); err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
		logging.Error("Failed to delete PersistentVolume '%s': %v\n"+
			"  The PersistentVolumeClaim was removed, so this volume is now stuck in phase Released with a stale claimRef.\n"+
			"  The next 'gcluster job submit' using the same storage in namespace '%s' recreates it automatically.\n"+
			"  To remove it now, run:\n"+
			"    %s",
			pvName, err, namespace, k8s.KubectlCommandLine(g.client.KubeContext, "delete", "pv", pvName))
		return
	}
	logging.Info("Reclaimed storage gateway PVC '%s' and PV '%s'. Bucket and share data are unaffected.", claim, pvName)
}

// namespaceClaimConsumers maps each claim used by a live workload to "<resource>/<name>".
func (g *GKEOrchestrator) namespaceClaimConsumers(namespace, cancelledWorkload string, batchJobOnly bool) (map[string]string, error) {
	consumers := map[string]string{}
	for _, gvr := range storageConsumerGVRs {
		objs, err := g.client.KubeClient.ListResources(gvr, namespace, "", "")
		if (gvr == k8s.JobSetGVR && g.isJobSetAPIAbsent(err)) || k8s.IsNotFoundOrNoMatchError(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("failed to list %s in namespace %s: %w", gvr.Resource, namespace, err)
		}
		for i := range objs {
			obj := &objs[i]
			if isFinished(obj) || createdByWorkload(obj, gvr, cancelledWorkload, batchJobOnly) {
				continue
			}
			for _, claim := range collectClaimNames(obj.Object) {
				if _, seen := consumers[claim]; !seen {
					consumers[claim] = gvr.Resource + "/" + obj.GetName()
				}
			}
		}
	}
	return consumers, nil
}

func collectClaimNames(obj interface{}) []string {
	found := map[string]bool{}
	walkForClaimNames(obj, found)
	return slices.Sorted(maps.Keys(found))
}

func walkForClaimNames(node interface{}, found map[string]bool) {
	switch typed := node.(type) {
	case map[string]interface{}:
		if pvc, ok := typed["persistentVolumeClaim"].(map[string]interface{}); ok {
			if claimName, ok := pvc["claimName"].(string); ok && claimName != "" {
				found[claimName] = true
			}
		}
		for _, v := range typed {
			walkForClaimNames(v, found)
		}
	case []interface{}:
		for _, v := range typed {
			walkForClaimNames(v, found)
		}
	}
}

func createdByWorkload(obj *unstructured.Unstructured, gvr schema.GroupVersionResource, workloadName string, batchJobOnly bool) bool {
	if workloadName == "" {
		return false
	}
	if batchJobOnly {
		if gvr == k8s.JobSetGVR || isJobSetOwnedJob(obj) {
			return false
		}
		labels := obj.GetLabels()
		switch gvr {
		case k8s.JobGVR:
			return obj.GetName() == workloadName && labels[k8s.WorkloadLabel] == workloadName
		case k8s.PodGVR:
			return labels["batch.kubernetes.io/job-name"] == workloadName || labels["job-name"] == workloadName
		default:
			return false
		}
	}
	if gvr == k8s.JobSetGVR {
		return obj.GetName() == workloadName
	}
	labels := obj.GetLabels()
	return labels["jobset.sigs.k8s.io/jobset-name"] == workloadName ||
		labels["gcluster.google.com/workload"] == workloadName
}

func isFinished(obj *unstructured.Unstructured) bool {
	if phase, _, _ := unstructured.NestedString(obj.Object, "status", "phase"); phase == "Succeeded" || phase == "Failed" {
		return true
	}
	status, _ := k8s.ParseJobStatus(obj.Object)
	return status == "Succeeded" || status == "Failed"
}
