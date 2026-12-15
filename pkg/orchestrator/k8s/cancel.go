// Copyright 2026 Google LLC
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

package k8s

import (
	"fmt"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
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
	PodGVR, JobSetGVR, JobGVR, cronJobGVR, DeploymentGVR, statefulSetGVR, DaemonsetGVR,
}

// CancelJob deletes a JobSet or standalone batch/v1 Job from the cluster, waits for any owned dynamic TPU slices
// to tear down, and reclaims unused gcluster-managed storage gateways in the namespace.
// Callers must configure kubectl context before calling CancelJob.
func (c *Client) CancelJob(name string, opts orchestrator.CancelOptions, cfg CancelConfig) error {
	if _, err := c.RequireKubeClient(); err != nil {
		return fmt.Errorf("failed to initialize k8s client: %w", err)
	}

	foundNamespace, err := c.CurrentNamespace(opts.ClusterName, opts.ClusterLocation, opts.ProjectID)
	if err != nil {
		return err
	}

	// Read before the delete so this job's gateways skip the grace period and slice teardown polling only runs for dynamic TPU JobSets.
	actionVerb, ownClaims, mayOwnTPUSlices := c.resolveCancelActionVerb(foundNamespace, name)
	if actionVerb == "Cleanup" {
		logging.Info("Cleaning up resources for finished job '%s' in cluster '%s'...", name, opts.ClusterName)
	} else {
		logging.Info("Canceling job '%s' in cluster '%s'...", name, opts.ClusterName)
	}

	if !c.JobSetEnabled() {
		return c.cancelFallbackOrReportNotFound(foundNamespace, name, actionVerb, ownClaims, nil, nil, false, cfg.ExtraGatewayClaimPrefixes)
	}

	// Sweep the whole namespace to also catch gateways of TTL-deleted jobs.
	if err := c.KubeClient.DeleteJobSet(foundNamespace, name); err != nil {
		return c.handleDeleteJobSetError(foundNamespace, name, actionVerb, ownClaims, err, cfg.ExtraGatewayClaimPrefixes)
	}
	logging.Info("%s operation on Job '%s' completed successfully.", actionVerb, name)
	if mayOwnTPUSlices {
		c.waitForOwnedSlicesTeardownIfNeeded(foundNamespace, name, !cfg.SkipSliceTeardownProbe)
	}
	c.reclaimStorageGateways(foundNamespace, name, ownClaims, cfg.ExtraGatewayClaimPrefixes)
	return nil
}

func (c *Client) waitForOwnedSlicesTeardownIfNeeded(ns, workloadName string, allowProbe bool) {
	if allowProbe {
		if !c.canPollTPUSliceTeardown(workloadName) {
			return
		}
		c.waitForOwnedSlicesTeardown(ns, workloadName)
		return
	}
	if c.KubeClient != nil && strings.TrimSpace(workloadName) != "" &&
		c.Inventory != nil && (c.Inventory.TPUSliceAPIPresent || c.Inventory.LabelScheme == SchemeTPUSlice) {
		c.waitForOwnedSlicesTeardown(ns, workloadName)
	}
}

func (c *Client) resolveCancelActionVerb(namespace, name string) (string, []string, bool) {
	if !c.JobSetEnabled() {
		verb, claims := c.peekBatchJobActionVerb(namespace, name)
		return verb, claims, false
	}
	js, err := c.KubeClient.GetResource(JobSetGVR, namespace, name)
	if err == nil && js != nil {
		verb := "Cancel"
		if isFinished(js) {
			verb = "Cleanup"
		}
		return verb, collectClaimNames(js.Object), jobSetMayOwnTPUSlices(js)
	}
	if c.isJobSetAPIAbsent(err) {
		verb, claims := c.peekBatchJobActionVerb(namespace, name)
		return verb, claims, false
	}
	return "Cancel", nil, true
}

func (c *Client) handleDeleteJobSetError(namespace, name, actionVerb string, ownClaims []string, err error, extraPrefixes []string) error {
	opErr := fmt.Errorf("%s operation failed for %s in namespace %s: %w", strings.ToLower(actionVerb), name, namespace, err)
	if !c.isJobSetAPIAbsent(err) {
		return opErr
	}
	return c.cancelFallbackOrReportNotFound(namespace, name, actionVerb, ownClaims, err, opErr, true, extraPrefixes)
}

func (c *Client) peekBatchJobActionVerb(namespace, name string) (string, []string) {
	jobObj, err := c.KubeClient.GetResource(JobGVR, namespace, name)
	if err != nil || jobObj == nil || jobObj.GetLabels()[WorkloadLabel] != name {
		return "Cancel", nil
	}
	verb := "Cancel"
	if isFinished(jobObj) {
		verb = "Cleanup"
	}
	return verb, collectClaimNames(jobObj.Object)
}

func (c *Client) cancelFallbackOrReportNotFound(namespace, name, actionVerb string, ownClaims []string, origErr, opErr error, jobSetAttempted bool, extraPrefixes []string) error {
	deleted, fallbackVerb, fallbackClaims, fallbackErr := c.CancelFallbackBatchJob(namespace, name)
	if fallbackErr != nil {
		return fallbackErr
	}
	if deleted {
		logging.Info("%s operation on Job '%s' completed successfully.", fallbackVerb, name)
		c.reclaimStorageGatewaysForWorkload(namespace, name, fallbackClaims, true, extraPrefixes)
		return nil
	}
	if jobSetAttempted {
		logging.Info("Job '%s' was not found in namespace '%s'; it may already have been removed by --gke-ttl-after-finished. Checking for unused storage gateways...", name, namespace)
		c.reclaimStorageGatewaysForWorkload(namespace, name, ownClaims, false, extraPrefixes)
	} else {
		logging.Info("Standalone batch/v1 Job '%s' was not found in namespace '%s' (%s is set; JobSets were not considered). Checking for unused storage gateways...", name, namespace, DisableJobSetEnvVar)
		// DeleteJobSet was not attempted (e.g. GCLUSTER_DISABLE_JOBSET=1), so a live JobSet
		// with the same name may still exist; do not exempt it from grace-period or consumer checks.
		c.reclaimStorageGatewaysForWorkload(namespace, "", nil, true, extraPrefixes)
	}
	if origErr != nil && apierrors.IsNotFound(origErr) && opErr != nil {
		return opErr
	}
	if !jobSetAttempted {
		return fmt.Errorf("%s operation failed for %s in namespace %s (%s is set; JobSets were not considered): %w",
			strings.ToLower(actionVerb), name, namespace, DisableJobSetEnvVar, apierrors.NewNotFound(JobGVR.GroupResource(), name))
	}
	return fmt.Errorf("%s operation failed for %s in namespace %s: %w",
		strings.ToLower(actionVerb), name, namespace, apierrors.NewNotFound(JobGVR.GroupResource(), name))
}

// CancelFallbackBatchJob deletes a standalone batch/v1 Job (and its companion headless Service) when the
// JobSet API is absent (NoMatch) or the JobSet object is NotFound. It reads each object first and requires
// label gcluster.google.com/workload=<name> so unrelated same-named objects are never deleted.
func (c *Client) CancelFallbackBatchJob(namespace, name string) (bool, string, []string, error) {
	kc, err := c.RequireKubeClient()
	if err != nil {
		return false, "", nil, err
	}
	jobObj, err := kc.GetResource(JobGVR, namespace, name)
	if err != nil {
		if !IsNotFoundOrNoMatchError(err) {
			return false, "", nil, fmt.Errorf("failed to inspect batch/v1 Job %q in namespace %q before fallback cancel: %w", name, namespace, err)
		}
		jobObj = nil
	}
	if jobObj == nil {
		svcDeleted, svcErr := c.deleteOwnedFallbackService(namespace, name)
		if svcErr != nil {
			return false, "", nil, svcErr
		}
		if svcDeleted {
			return true, "Cleanup", nil, nil
		}
		return false, "", nil, nil
	}
	if jobObj.GetLabels()[WorkloadLabel] != name {
		logging.Warn("Refusing to delete batch/v1 Job '%s' in namespace '%s': missing label %s=%s.", name, namespace, WorkloadLabel, name)
		return false, "", nil, fmt.Errorf("refusing to delete batch/v1 Job %q in namespace %q: missing required label %s=%s", name, namespace, WorkloadLabel, name)
	}

	verb := "Cancel"
	if isFinished(jobObj) {
		verb = "Cleanup"
	}
	ownClaims := collectClaimNames(jobObj.Object)
	if err := kc.DeleteResource(JobGVR, namespace, name, preconditionsFor(jobObj, false)); err != nil && !apierrors.IsNotFound(err) {
		return false, "", nil, fmt.Errorf("failed to delete batch/v1 Job %q in namespace %q: %w", name, namespace, err)
	}
	if _, svcErr := c.deleteOwnedFallbackService(namespace, name); svcErr != nil {
		return false, "", nil, svcErr
	}
	return true, verb, ownClaims, nil
}

func (c *Client) deleteOwnedFallbackService(namespace, name string) (bool, error) {
	svcObj, err := c.KubeClient.GetResource(ServiceGVR, namespace, name)
	if err != nil {
		if IsNotFoundOrNoMatchError(err) {
			return false, nil
		}
		logging.Warn("Could not verify ownership of Service '%s' in namespace '%s': %v. Skipping Service cleanup.", name, namespace, err)
		return false, fmt.Errorf("failed to inspect headless Service %q in namespace %q: %w", name, namespace, err)
	}
	if svcObj == nil {
		return false, nil
	}
	if svcObj.GetLabels()[WorkloadLabel] != name || isJobSetOwnedJob(svcObj) {
		logging.Warn("Refusing to delete Service '%s' in namespace '%s': not a standalone gcluster-managed Service (%s=%s).", name, namespace, WorkloadLabel, name)
		return false, nil
	}
	if err := c.KubeClient.DeleteResource(ServiceGVR, namespace, name, preconditionsFor(svcObj, false)); err != nil && !apierrors.IsNotFound(err) {
		logging.Warn("Failed to delete headless Service '%s' in namespace '%s': %v", name, namespace, err)
		return false, fmt.Errorf("failed to delete headless Service %q in namespace %q: %w", name, namespace, err)
	}
	return true, nil
}

// reclaimStorageGateways deletes unused toolkit gateways in the namespace. Failures only warn.
func (c *Client) reclaimStorageGateways(namespace, cancelledJobSet string, ownClaims, extraPrefixes []string) {
	c.reclaimStorageGatewaysForWorkload(namespace, cancelledJobSet, ownClaims, false, extraPrefixes)
}

// IsGatewayClaimName reports whether claim matches an NFS or extra platform gateway PVC prefix.
func IsGatewayClaimName(claim string, extraPrefixes []string) bool {
	if IsNFSGatewayClaimName(claim) {
		return true
	}
	return slices.ContainsFunc(extraPrefixes, func(prefix string) bool {
		return prefix != "" && strings.HasPrefix(claim, prefix)
	})
}

func (c *Client) reclaimStorageGatewaysForWorkload(namespace, cancelledWorkload string, ownClaims []string, batchJobOnly bool, extraPrefixes []string) {
	if c.KubeClient == nil {
		return
	}
	pvcs, err := c.KubeClient.ListResources(PVCGVR, namespace, ManagedByLabel+"="+ManagedByValue, "")
	if err != nil {
		logging.Warn("Could not list managed storage gateways in namespace '%s': %v", namespace, err)
		return
	}
	pvcs = slices.DeleteFunc(pvcs, func(pvc unstructured.Unstructured) bool {
		return !IsGatewayClaimName(pvc.GetName(), extraPrefixes) || withinGracePeriod(&pvc, cancelledWorkload, ownClaims)
	})
	if len(pvcs) == 0 {
		return
	}

	// No re-check needed: the PVC delete is conditional on the resourceVersion listed above, and every submit
	// bumps it by re-stamping last-claimed-at, so a gateway claimed after this scan fails the delete.
	consumers, err := c.namespaceClaimConsumers(namespace, cancelledWorkload, batchJobOnly)
	if err != nil {
		logging.Warn("Skipping storage cleanup in namespace '%s': failed to determine active storage consumers: %v", namespace, err)
		return
	}
	for i := range pvcs {
		if user, used := consumers[pvcs[i].GetName()]; used {
			logging.Info("Storage gateway '%s' is still used by %s in namespace '%s'. Preserving gateway.", pvcs[i].GetName(), user, namespace)
			continue
		}
		c.deleteStorageGateway(namespace, &pvcs[i])
	}
}

// withinGracePeriod reports whether a submit may still be creating the job that claimed pvc. The cancelled job's own
// claim is exempt, identified by last-claimed-by, or by ownClaims for PVCs rendered without the annotations.
func withinGracePeriod(pvc *unstructured.Unstructured, cancelledJobSet string, ownClaims []string) bool {
	annotations := pvc.GetAnnotations()
	claimedBy, stamped := annotations[LastClaimedByAnnotation]
	if stamped && cancelledJobSet != "" && claimedBy == cancelledJobSet {
		return false
	}
	if !stamped && slices.Contains(ownClaims, pvc.GetName()) {
		return false
	}
	claimed := pvc.GetCreationTimestamp().Time
	if at, err := time.Parse(time.RFC3339Nano, annotations[LastClaimedAtAnnotation]); err == nil && at.After(claimed) {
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
func (c *Client) gatewayPV(namespace string, pvc *unstructured.Unstructured) (*unstructured.Unstructured, bool) {
	claim := pvc.GetName()
	pvName, _, _ := unstructured.NestedString(pvc.Object, "spec", "volumeName")
	if pvName == "" {
		return nil, true
	}
	pv, err := c.KubeClient.GetResource(PVGVR, "", pvName)
	switch {
	case apierrors.IsNotFound(err):
		return nil, true
	case err != nil:
		logging.Warn("Skipping cleanup of storage gateway '%s' in namespace '%s': could not read PersistentVolume '%s' to verify ownership: %v", claim, namespace, pvName, err)
		return nil, false
	case pv.GetLabels()[ManagedByLabel] != ManagedByValue:
		logging.Warn("PersistentVolume '%s' bound to gateway '%s' does not carry the '%s: %s' label. Refusing to delete storage gcluster does not own.", pvName, claim, ManagedByLabel, ManagedByValue)
		return nil, false
	}
	return pv, true
}

func (c *Client) deleteStorageGateway(namespace string, pvc *unstructured.Unstructured) {
	claim := pvc.GetName()
	pv, ok := c.gatewayPV(namespace, pvc)
	if !ok {
		return
	}

	err := c.KubeClient.DeleteResource(PVCGVR, namespace, claim, preconditionsFor(pvc, true))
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
	if err := c.KubeClient.DeleteResource(PVGVR, "", pvName, preconditionsFor(pv, false)); err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
		logging.Error("Failed to delete PersistentVolume '%s': %v\n"+
			"  The PersistentVolumeClaim was removed, so this volume is now stuck in phase Released with a stale claimRef.\n"+
			"  The next 'gcluster job submit' using the same storage in namespace '%s' recreates it automatically.\n"+
			"  To remove it now, run:\n"+
			"    %s",
			pvName, err, namespace, KubectlCommandLine(c.KubeContext, "delete", "pv", pvName))
		return
	}
	logging.Info("Reclaimed storage gateway PVC '%s' and PV '%s'. Bucket and share data are unaffected.", claim, pvName)
}

// namespaceClaimConsumers maps each claim used by a live workload to "<resource>/<name>".
func (c *Client) namespaceClaimConsumers(namespace, cancelledWorkload string, batchJobOnly bool) (map[string]string, error) {
	consumers := map[string]string{}
	for _, gvr := range storageConsumerGVRs {
		objs, err := c.KubeClient.ListResources(gvr, namespace, "", "")
		if (gvr == JobSetGVR && c.isJobSetAPIAbsent(err)) || IsNotFoundOrNoMatchError(err) {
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
		if gvr == JobSetGVR || isJobSetOwnedJob(obj) {
			return false
		}
		labels := obj.GetLabels()
		switch gvr {
		case JobGVR:
			return obj.GetName() == workloadName && labels[WorkloadLabel] == workloadName
		case PodGVR:
			return labels["batch.kubernetes.io/job-name"] == workloadName || labels["job-name"] == workloadName
		default:
			return false
		}
	}
	if gvr == JobSetGVR {
		return obj.GetName() == workloadName
	}
	labels := obj.GetLabels()
	return labels["jobset.sigs.k8s.io/jobset-name"] == workloadName ||
		labels[WorkloadLabel] == workloadName
}

func isFinished(obj *unstructured.Unstructured) bool {
	if phase, _, _ := unstructured.NestedString(obj.Object, "status", "phase"); phase == "Succeeded" || phase == "Failed" {
		return true
	}
	status, _ := ParseJobStatus(obj.Object)
	return status == "Succeeded" || status == "Failed"
}
