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
	"context"
	"encoding/json"
	"fmt"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"strconv"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

const (
	// jobSetInfoJSONPath reads terminalState, the Suspended condition status, and the first replicated job's
	// name on line 1 (tab-separated), followed by "<replicas> <parallelism>\t<container names>" per replicated job.
	jobSetInfoJSONPath = `{.status.terminalState}{"\t"}{.status.conditions[?(@.type=="Suspended")].status}{"\t"}{.spec.replicatedJobs[0].name}{"\n"}{range .spec.replicatedJobs[*]}{.replicas}{" "}{.template.spec.parallelism}{"\t"}{.template.spec.template.spec.initContainers[*].name}{" "}{.template.spec.template.spec.containers[*].name}{"\n"}{end}`

	// orphanedTier3ServiceStatus marks a leftover standalone gcluster headless Service whose Job is gone.
	orphanedTier3ServiceStatus = "orphaned-service"
)

func workloadKindLabel(isBatchJob bool) string {
	if isBatchJob {
		return "Job"
	}
	return "JobSet"
}

func isJobSetOwnedJob(obj *unstructured.Unstructured) bool {
	if obj == nil {
		return false
	}
	if _, hasJS := obj.GetLabels()["jobset.sigs.k8s.io/jobset-name"]; hasJS {
		return true
	}
	for _, ref := range obj.GetOwnerReferences() {
		if ref.Kind == "JobSet" {
			return true
		}
	}
	return false
}

func parseBatchJobStatus(obj map[string]interface{}) (string, string) {
	statusStr := "Unknown"
	completionTime := ""

	statusMap, hasStatus := obj["status"].(map[string]interface{})
	if hasStatus {
		if compTime, ok := statusMap["completionTime"].(string); ok && compTime != "" {
			completionTime = compTime
		}
		if conditions, ok := statusMap["conditions"].([]interface{}); ok {
			parseConditions(conditions, &statusStr, &completionTime)
		}
	}
	if statusStr != "Unknown" {
		return statusStr, completionTime
	}
	if specMap, ok := obj["spec"].(map[string]interface{}); ok {
		if suspend, ok := specMap["suspend"].(bool); ok && suspend {
			return "Suspended", completionTime
		}
	}
	if !hasStatus {
		return "Pending", completionTime
	}
	return parseBatchJobActiveCounters(obj, statusMap, completionTime)
}

func parseBatchJobActiveCounters(obj, statusMap map[string]interface{}, completionTime string) (string, string) {
	active, _, _ := unstructured.NestedInt64(statusMap, "active")
	if active > 0 {
		return "Running", completionTime
	}
	succeeded, _, _ := unstructured.NestedInt64(statusMap, "succeeded")
	completions, hasCompletions, _ := unstructured.NestedInt64(obj, "spec", "completions")
	if succeeded > 0 && (!hasCompletions || completions <= 1 || succeeded >= completions) {
		return "Succeeded", completionTime
	}
	if failed, _, _ := unstructured.NestedInt64(statusMap, "failed"); failed > 0 {
		return "Failed", completionTime
	}
	if succeeded > 0 {
		return "Running", completionTime
	}
	return "Pending", completionTime
}

func (c *Client) getJobSetInfo(ns, jobsetName string) (jobSetInfo, error) {
	if !c.JobSetEnabled() {
		return c.getBatchJobInfo(ns, jobsetName)
	}
	res := c.Kubectl("get", "jobsets.jobset.x-k8s.io", jobsetName, "-n", ns, "-o", "jsonpath="+jobSetInfoJSONPath, KubectlReadTimeout)
	if res.ExitCode != 0 {
		if rawErr := KubectlOutputError(res); rawErr != nil && c.isJobSetAPIAbsent(rawErr) {
			return c.getBatchJobInfo(ns, jobsetName)
		}
		return jobSetInfo{}, kubectlCommandError(fmt.Sprintf("failed to read status of job '%s'", jobsetName), res)
	}
	info := parseJobSetInfo(res.Stdout)
	info.queried = true
	return info, nil
}

func (c *Client) getBatchJobInfo(ns, name string) (jobSetInfo, error) {
	res := c.Kubectl("get", "job", name, "-n", ns, "-o", "json", KubectlReadTimeout)
	if res.ExitCode != 0 {
		if rawErr := KubectlOutputError(res); rawErr != nil && IsNotFoundOrNoMatchError(rawErr) {
			return jobSetInfo{}, fmt.Errorf("job '%s' not found in namespace '%s' (run 'gcluster job list' or check --gke-namespace)", name, ns)
		}
		return jobSetInfo{}, kubectlCommandError(fmt.Sprintf("failed to read status of job '%s'", name), res)
	}
	if strings.TrimSpace(res.Stdout) == "" {
		return jobSetInfo{}, fmt.Errorf("job '%s' not found in namespace '%s' (run 'gcluster job list' or check --gke-namespace)", name, ns)
	}
	var jobObj batchv1.Job
	if err := json.Unmarshal([]byte(res.Stdout), &jobObj); err != nil {
		return jobSetInfo{}, fmt.Errorf("failed to parse batch/v1 Job '%s': %w", name, err)
	}
	if jobObj.Labels[WorkloadLabel] != name {
		return jobSetInfo{}, fmt.Errorf("job '%s' not found in namespace '%s' (run 'gcluster job list' or check --gke-namespace)", name, ns)
	}
	return parseBatchJobInfo(jobObj), nil
}

func parseBatchJobInfo(jobObj batchv1.Job) jobSetInfo {
	expectedPods := 1
	if jobObj.Spec.Parallelism != nil && *jobObj.Spec.Parallelism >= 0 {
		expectedPods = int(*jobObj.Spec.Parallelism)
	} else if jobObj.Spec.Completions != nil && *jobObj.Spec.Completions >= 0 {
		expectedPods = int(*jobObj.Spec.Completions)
	}
	containers := len(jobObj.Spec.Template.Spec.InitContainers) + len(jobObj.Spec.Template.Spec.Containers)
	info := jobSetInfo{
		queried:         true,
		isBatchJob:      true,
		suspended:       jobObj.Spec.Suspend != nil && *jobObj.Spec.Suspend,
		expectedPods:    expectedPods,
		expectedStreams: expectedPods * containers,
	}
	for _, cond := range jobObj.Status.Conditions {
		if cond.Status != corev1.ConditionTrue {
			continue
		}
		switch cond.Type {
		case batchv1.JobComplete, "Succeeded":
			info.terminalState = "Completed"
		case batchv1.JobFailed:
			info.terminalState = "Failed"
		case batchv1.JobSuspended:
			info.suspended = true
		}
	}
	return info
}

func (c *Client) ensureJobSetInfo(ns, jobsetName string, info jobSetInfo) jobSetInfo {
	if info.queried {
		return info
	}
	queried, err := c.getJobSetInfo(ns, jobsetName)
	if err != nil {
		logging.Warn("Failed to query JobSet: %v", err)
		return info
	}
	return queried
}

// parseJobSetInfo parses the output of jobSetInfoJSONPath. Each line after the tab-separated header is one
// replicated job; a missing replicas or parallelism field defaults to 1 (the API default), so a blank line
// still counts as one pod, while an explicit 0 counts as zero.
func parseJobSetInfo(stdout string) jobSetInfo {
	stdout = strings.ReplaceAll(stdout, "\r\n", "\n")
	header, rest, _ := strings.Cut(stdout, "\n")
	var info jobSetInfo
	if parts := strings.Split(header, "\t"); len(parts) == 3 {
		info.terminalState = strings.TrimSpace(parts[0])
		info.suspended = strings.Contains(parts[1], "True")
		info.firstJob = strings.TrimSpace(parts[2])
	}
	rest = strings.TrimRight(rest, "\n")
	if rest == "" {
		return info
	}
	for _, line := range strings.Split(rest, "\n") {
		countsPart, containersPart, _ := strings.Cut(line, "\t")
		pods := 1
		for _, f := range strings.Fields(countsPart) {
			if n, err := strconv.Atoi(f); err == nil && n >= 0 {
				pods *= n
			}
		}
		info.expectedPods += pods
		if containers := len(strings.Fields(containersPart)); containers > 0 {
			info.expectedStreams += pods * containers
		}
	}
	return info
}

// resolveTier3ClientAndNamespace lazily prepares the Kubernetes client and target namespace for
// post-apply Tier-3 headless Service ownership/rollback helpers without reading host kubeconfig when unconfigured.
func (c *Client) resolveTier3ClientAndNamespace(clusterName, location, projectID string) (KubeClient, string) {
	kc := c.UsableKubeClient()
	if kc == nil {
		return nil, ""
	}
	ns := strings.TrimSpace(c.Namespace)
	if ns == "" && strings.TrimSpace(c.KubeContext) != "" {
		resolved, err := c.CurrentNamespace(clusterName, location, projectID)
		if err == nil {
			ns = strings.TrimSpace(resolved)
			if ns != "" {
				c.Namespace = ns
			}
		}
	}
	return kc, ns
}

// RollbackPartialBatchJobService removes a gcluster-owned headless Service left behind if in-process apply
// created the Service before batch/v1 Job admission failed. Never touches the Service if the Job exists
// or if Job lookup fails with a non-NotFound error.
func (c *Client) RollbackPartialBatchJobService(name, clusterName, location, projectID string) {
	if name == "" {
		return
	}
	kc, ns := c.resolveTier3ClientAndNamespace(clusterName, location, projectID)
	if kc == nil || ns == "" {
		return
	}
	_, err := kc.GetResource(JobGVR, ns, name)
	if err == nil {
		return
	}
	if !apierrors.IsNotFound(err) {
		logging.Warn("Could not verify whether batch/v1 Job %q exists in namespace %q after apply failure (%v); a headless Service may remain. Run '%s' if cleanup is needed.",
			name, ns, err, c.FormatCancelCommand(name, clusterName, location, projectID, ns))
		return
	}
	if _, delErr := c.deleteOwnedFallbackService(ns, name); delErr != nil {
		logging.Warn("Failed to clean up headless Service %q in namespace %q after partial batch/v1 Job apply (%v); run '%s' to remove it.",
			name, ns, delErr, c.FormatCancelCommand(name, clusterName, location, projectID, ns))
	}
}

// AttachBatchJobServiceOwnerRefWithTarget binds the Tier-3 headless Service to its batch/v1 Job via metadata.ownerReferences
// (with controller=true and without blockOwnerDeletion to avoid jobs/finalizers RBAC requirements), so Kubernetes
// garbage-collects the Service when ttlSecondsAfterFinished deletes the Job and prevents stale DNS selectors.
func (c *Client) AttachBatchJobServiceOwnerRefWithTarget(name, clusterName, location, projectID string) {
	if name == "" {
		return
	}
	_, ns := c.resolveTier3ClientAndNamespace(clusterName, location, projectID)
	if c.DynClient == nil || ns == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	jobUID, ok := c.lookupOwnedBatchJobUID(ctx, ns, name)
	if !ok {
		return
	}
	svcObj, ok := c.lookupOwnedServiceForOwnerRef(ctx, ns, name)
	if !ok {
		return
	}
	patchBytes, conflictOwner := buildOwnerRefJSONPatch(svcObj.GetOwnerReferences(), name, jobUID)
	if conflictOwner != "" {
		logging.Warn("Headless Service %q in namespace %q is already controlled by %s; skipping Job ownerReference patch. Run '%s' to clean up the Service after the Job expires.",
			name, ns, conflictOwner, c.FormatCancelCommand(name, clusterName, location, projectID, ns))
		return
	}
	if len(patchBytes) == 0 {
		return
	}
	if _, err := c.DynClient.Resource(ServiceGVR).Namespace(ns).Patch(ctx, name, k8stypes.JSONPatchType, patchBytes, metav1.PatchOptions{}); err != nil {
		logging.Warn("Could not attach Job ownerReference to headless Service %q in namespace %q (%v); run '%s' to clean up the Service after the Job expires.", name, ns, err, c.FormatCancelCommand(name, clusterName, location, projectID, ns))
	}
}

func buildOwnerRefJSONPatch(existing []metav1.OwnerReference, name, jobUID string) ([]byte, string) {
	for _, ref := range existing {
		if string(ref.UID) == jobUID {
			return nil, ""
		}
		if ref.Controller != nil && *ref.Controller {
			return nil, fmt.Sprintf("%s/%s (uid %s)", ref.Kind, ref.Name, ref.UID)
		}
	}
	ownerRef := metav1.OwnerReference{
		APIVersion: "batch/v1",
		Kind:       "Job",
		Name:       name,
		UID:        k8stypes.UID(jobUID),
		Controller: new(true),
	}
	type jsonPatchOp struct {
		Op    string `json:"op"`
		Path  string `json:"path"`
		Value any    `json:"value"`
	}
	patchOp := jsonPatchOp{
		Op:    "add",
		Path:  "/metadata/ownerReferences",
		Value: []metav1.OwnerReference{ownerRef},
	}
	if len(existing) > 0 {
		patchOp.Path = "/metadata/ownerReferences/-"
		patchOp.Value = ownerRef
	}
	patchBytes, err := json.Marshal([]jsonPatchOp{patchOp})
	if err != nil {
		return nil, ""
	}
	return patchBytes, ""
}

func (c *Client) lookupOwnedBatchJobUID(ctx context.Context, ns, name string) (string, bool) {
	jobObj, err := c.DynClient.Resource(JobGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		logging.Warn("Could not read batch/v1 Job %q UID to attach ownerReferences to headless Service %q: %v", name, name, err)
		return "", false
	}
	if jobObj == nil || jobObj.GetLabels()[WorkloadLabel] != name || jobObj.GetUID() == "" {
		return "", false
	}
	return string(jobObj.GetUID()), true
}

func (c *Client) lookupOwnedServiceForOwnerRef(ctx context.Context, ns, name string) (*unstructured.Unstructured, bool) {
	svcObj, err := c.DynClient.Resource(ServiceGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if !IsNotFoundOrNoMatchError(err) {
			logging.Warn("Could not inspect headless Service %q before attaching ownerReferences: %v", name, err)
		}
		return nil, false
	}
	if svcObj == nil || svcObj.GetLabels()[WorkloadLabel] != name || isJobSetOwnedJob(svcObj) {
		return nil, false
	}
	return svcObj, true
}

func getPodAggregatedStatus(client dynamic.Interface, ns, workloadName string) (string, error) {
	listOpts := metav1.ListOptions{
		LabelSelector: fmt.Sprintf("gcluster.google.com/workload=%s", workloadName),
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultKubeListTimeout)
	defer cancel()
	podList, err := client.Resource(PodGVR).Namespace(ns).List(ctx, listOpts)
	if err != nil {
		return "", err
	}

	if len(podList.Items) == 0 {
		return "Pending", nil
	}

	allPending := true

	for _, p := range podList.Items {
		podStatus, ok := p.Object["status"].(map[string]interface{})
		if !ok {
			continue
		}
		phase, _ := podStatus["phase"].(string)
		if phase == "Running" {
			allPending = false
			break
		}
		if phase != "Pending" {
			allPending = false
		}
	}

	if allPending {
		return "Pending", nil
	}
	return "Running", nil
}

// getJobStatus checks whether a conflicting JobSet, batch/v1 Job, or headless Service named name already exists.
// When namespaceScopedOnly is true and c.Namespace is set, strict JobSet lookup queries only c.Namespace instead
// of listing JobSets across all namespaces.
func (c *Client) getJobStatus(name string, namespaceScopedOnly bool) (string, error) {
	client, err := c.GetDynamicClient()
	if err != nil {
		return "", err
	}
	if c.JobSetEnabled() {
		status, noMatch, err := c.lookupJobSetConflict(client, name, true, namespaceScopedOnly)
		if err != nil || status != "" {
			return status, err
		}
		if status, err := c.lookupBatchJobConflict(client, name, noMatch); err != nil || status != "" {
			return status, err
		}
		return c.lookupServiceConflict(client, name, !noMatch)
	}
	if status, err := c.lookupBatchJobConflict(client, name, true); err != nil || status != "" {
		return status, err
	}
	if status, _, err := c.lookupJobSetConflict(client, name, false, namespaceScopedOnly); err != nil || status != "" {
		return status, err
	}
	return c.lookupServiceConflict(client, name, false)
}

func (c *Client) lookupJobSetConflict(client dynamic.Interface, name string, strict, namespaceScopedOnly bool) (string, bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultKubeListTimeout)
	defer cancel()
	if c.Namespace != "" && (!strict || namespaceScopedOnly) {
		return c.lookupNamespacedJobSetConflict(ctx, client, c.Namespace, name, strict)
	}
	list, err := client.Resource(JobSetGVR).Namespace("").List(ctx, metav1.ListOptions{
		FieldSelector: fmt.Sprintf("metadata.name=%s", name),
	})
	if err != nil {
		if IsNotFoundOrNoMatchError(err) {
			return "", true, nil
		}
		if IsForbiddenError(err) {
			if strict && c.Namespace != "" {
				return c.lookupNamespacedJobSetConflict(ctx, client, c.Namespace, name, true)
			}
			if !strict {
				return "", false, nil
			}
		}
		return "", false, fmt.Errorf("failed to search for jobset %s across namespaces: %w", name, err)
	}
	if len(list.Items) > 1 {
		return "", false, fmt.Errorf("found multiple jobsets named %s in different namespaces; this is not currently supported", name)
	}
	if len(list.Items) == 0 {
		return "", false, nil
	}
	st, err := c.resolveWorkloadObjectStatus(client, name, list.Items[0], false)
	return st, false, err
}

func (c *Client) lookupNamespacedJobSetConflict(ctx context.Context, client dynamic.Interface, ns, name string, strict bool) (string, bool, error) {
	obj, err := client.Resource(JobSetGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if IsNotFoundOrNoMatchError(err) {
			return "", isNoMatchError(err), nil
		}
		if !strict && IsForbiddenError(err) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("failed to check existing jobset %s in namespace %s: %w", name, ns, err)
	}
	if obj == nil {
		return "", false, nil
	}
	st, err := c.resolveWorkloadObjectStatus(client, name, *obj, false)
	return st, false, err
}

func (c *Client) lookupBatchJobConflict(client dynamic.Interface, name string, strict bool) (string, error) {
	if c.Namespace == "" {
		return "", nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultKubeClientTimeout)
	defer cancel()
	return c.lookupNamespacedBatchJobConflict(ctx, client, c.Namespace, name, strict)
}

func (c *Client) lookupNamespacedBatchJobConflict(ctx context.Context, client dynamic.Interface, ns, name string, strict bool) (string, error) {
	obj, err := client.Resource(JobGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if IsNotFoundOrNoMatchError(err) || (!strict && IsForbiddenError(err)) {
			return "", nil
		}
		return "", fmt.Errorf("failed to check existing batch/v1 job %s in namespace %s: %w", name, ns, err)
	}
	if obj == nil {
		return "", nil
	}
	if isJobSetOwnedJob(obj) || obj.GetLabels()[WorkloadLabel] != name {
		if strict {
			return "", fmt.Errorf("a batch/v1 Job named %q already exists in namespace %q (not managed by gcluster); resubmit with a different --name", name, ns)
		}
		return "", nil
	}
	return c.resolveWorkloadObjectStatus(client, name, *obj, true)
}

func (c *Client) lookupServiceConflict(client dynamic.Interface, name string, checkOwnedOrphan bool) (string, error) {
	if c.Namespace == "" || name == "" {
		return "", nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultKubeClientTimeout)
	defer cancel()
	svc, err := client.Resource(ServiceGVR).Namespace(c.Namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if IsNotFoundOrNoMatchError(err) || IsForbiddenError(err) {
			return "", nil
		}
		return "", fmt.Errorf("failed to check existing service %s in namespace %s: %w", name, c.Namespace, err)
	}
	if svc == nil {
		return "", nil
	}
	if svc.GetLabels()[WorkloadLabel] == name && !isJobSetOwnedJob(svc) {
		if checkOwnedOrphan {
			return orphanedTier3ServiceStatus, nil
		}
		return "", nil
	}
	if !checkOwnedOrphan {
		return "", fmt.Errorf("a Kubernetes Service named %q already exists in namespace %q (not managed by gcluster); resubmit with a different --name", name, c.Namespace)
	}
	return "", nil
}

func (c *Client) resolveWorkloadObjectStatus(client dynamic.Interface, name string, obj unstructured.Unstructured, isBatchJob bool) (string, error) {
	ns := obj.GetNamespace()
	metadata, ok := obj.Object["metadata"].(map[string]interface{})
	if !ok {
		return "", fmt.Errorf("failed to get JobSet metadata")
	}
	uid, _ := metadata["uid"].(string)

	if c.KueueEnabled() && uid != "" {
		wlStatus, err := getKueueWorkloadStatus(client, ns, uid)
		if err == nil && (wlStatus == "QuotaReserved" || wlStatus == "Evicted") {
			return wlStatus, nil
		}
	}

	var status string
	if isBatchJob {
		status, _ = parseBatchJobStatus(obj.Object)
	} else {
		status, _ = ParseJobStatus(obj.Object)
	}

	if status == "Running" {
		podStatus, err := getPodAggregatedStatus(client, ns, name)
		if err != nil {
			return status, nil
		}
		return podStatus, nil
	}

	return status, nil
}

func (c *Client) CheckJobSetWarningEvents(ns, workloadName string) string {
	return c.checkWorkloadWarningEvents(ns, workloadName, false)
}

func (c *Client) checkWorkloadWarningEvents(ns, workloadName string, isBatchJob bool) string {
	if workloadName == "" {
		return ""
	}
	involvedKind := workloadKindLabel(isBatchJob)
	podSelector := workloadPodSelector(workloadName, isBatchJob)
	var events []string
	res := c.Kubectl("get", "events", "-n", ns,
		fmt.Sprintf("--field-selector=involvedObject.name=%s,involvedObject.kind=%s,type=Warning", workloadName, involvedKind),
		KubectlReadTimeout,
		"--no-headers")
	if res.ExitCode == 0 && strings.TrimSpace(res.Stdout) != "" {
		events = append(events, strings.TrimSpace(res.Stdout))
	}
	podsRes := c.Kubectl("get", "pods", "-n", ns, "-l", podSelector, "-o", "name", KubectlReadTimeout)
	if podsRes.ExitCode == 0 {
		jobPods := make(map[string]bool)
		for _, line := range strings.Split(strings.TrimSpace(podsRes.Stdout), "\n") {
			if name := strings.TrimSpace(line); name != "" {
				jobPods[name] = true
			}
		}
		if podEvents := c.checkPodWarningEvents(ns, jobPods); podEvents != "" {
			events = append(events, podEvents)
		}
	}
	return strings.Join(events, "\n")
}

func (c *Client) checkPodWarningEvents(ns string, jobPods map[string]bool) string {
	if len(jobPods) == 0 {
		return ""
	}
	res := c.Kubectl("get", "events", "-n", ns,
		"--field-selector=involvedObject.kind=Pod",
		KubectlReadTimeout,
		"--no-headers")
	if res.ExitCode != 0 || strings.TrimSpace(res.Stdout) == "" {
		return ""
	}
	var matched []string
	for _, line := range strings.Split(strings.TrimSpace(res.Stdout), "\n") {
		line = strings.TrimSpace(line)
		fields := strings.Fields(line)
		if len(fields) < 4 || !jobPods[fields[3]] {
			continue
		}
		if fields[1] == "Warning" || fields[2] == "NotTriggerScaleUp" || fields[2] == "FailedScheduling" {
			matched = append(matched, line)
		}
	}
	return strings.Join(matched, "\n")
}

// ValidateGKEMultiHostTier3 rejects multi-host TPU jobs without JobSet on GKE-labeled clusters unless a single
// TPU node pool is pinned via cloud.google.com/gke-nodepool.
func ValidateGKEMultiHostTier3(job *orchestrator.JobDefinition) error {
	pinnedPool := strings.TrimSpace(job.NodeConstraint[GKENodePoolLabel])
	if job.NodesPerSlice > 1 && (pinnedPool == "" || strings.Contains(pinnedPool, "|")) {
		return fmt.Errorf("multi-host TPU workloads (nodes_per_slice=%d) without JobSet on GKE cannot guarantee intra-node-pool pod co-scheduling and may split pods across TPU node pools; install/enable JobSet (or unset %s if set), or pin a single TPU node pool via --node-constraint %s=<node-pool>",
			job.NodesPerSlice, DisableJobSetEnvVar, GKENodePoolLabel)
	}
	return nil
}
