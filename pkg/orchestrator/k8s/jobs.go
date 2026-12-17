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
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/shell"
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

// MaxLogRequests caps the number of pods from which gcluster fetches logs in the terminal before
// redirecting to Cloud Logging or direct kubectl, and serves as the floor for kubectl's --max-log-requests flag.
const MaxLogRequests = 10

const maxDirectAwaitTimeout = 168 * time.Hour

// directAwaitSleep sleeps between awaitWorkloadDirect and Kueue workload discovery poll attempts;
// tests override it to avoid real-time waits.
var directAwaitSleep = time.Sleep

// workloadPodSelector returns the label selector matching the pods of a JobSet, or of a standalone batch/v1
// Job when isBatchJob is set.
func workloadPodSelector(name string, isBatchJob bool) string {
	if isBatchJob {
		return fmt.Sprintf("%s=%s,batch.kubernetes.io/job-name=%s", WorkloadLabel, name, name)
	}
	return fmt.Sprintf("jobset.sigs.k8s.io/jobset-name=%s", name)
}

// ListJobs retrieves and filters JobSets and standalone batch/v1 Jobs in the resolved namespace.
// Callers must configure kubectl context before calling ListJobs.
func (c *Client) ListJobs(opts orchestrator.ListOptions) ([]orchestrator.JobStatus, error) {
	if _, err := c.RequireKubeClient(); err != nil {
		return nil, err
	}

	ns, err := c.CurrentNamespace(opts.ClusterName, opts.ClusterLocation, opts.ProjectID)
	if err != nil {
		return nil, err
	}

	list, err := c.listWorkloadsWithFallback(ns)
	if err != nil {
		return nil, err
	}

	var filteredJobs []orchestrator.JobStatus
	for _, job := range list {
		if opts.NameContains != "" && !strings.Contains(job.Name, opts.NameContains) {
			continue
		}
		if opts.Status != "" && !strings.EqualFold(job.Status, opts.Status) {
			continue
		}
		filteredJobs = append(filteredJobs, job)
	}

	return filteredJobs, nil
}

func (c *Client) listWorkloadsWithFallback(ns string) ([]orchestrator.JobStatus, error) {
	if !c.JobSetEnabled() {
		return c.listStandaloneBatchJobs(ns)
	}
	list, err := c.KubeClient.ListJobSets(ns, WorkloadLabel)
	if err != nil {
		if !c.isJobSetAPIAbsent(err) {
			return nil, fmt.Errorf("failed to list jobsets in namespace %s: %w", ns, err)
		}
		logging.Info("JobSet API unavailable in namespace %q; listing standalone batch/v1 Jobs.", ns)
		return c.listStandaloneBatchJobs(ns)
	}
	batchJobs, batchErr := c.listStandaloneBatchJobs(ns)
	if batchErr != nil {
		if IsForbiddenError(batchErr) {
			logging.Info("Skipping standalone batch/v1 Job listing in namespace %q due to RBAC permissions: %v", ns, batchErr)
		} else {
			logging.Warn("Unable to list standalone batch/v1 Jobs in namespace %q: %v", ns, batchErr)
		}
		return list, nil
	}
	seen := make(map[string]bool, len(list))
	for _, j := range list {
		seen[j.Name] = true
	}
	for _, bj := range batchJobs {
		if !seen[bj.Name] {
			list = append(list, bj)
		}
	}
	return list, nil
}

func (c *Client) listStandaloneBatchJobs(ns string) ([]orchestrator.JobStatus, error) {
	items, err := c.KubeClient.ListResources(JobGVR, ns, WorkloadLabel+",!jobset.sigs.k8s.io/jobset-name", "")
	if err != nil {
		return nil, fmt.Errorf("failed to list batch/v1 jobs in namespace %s: %w", ns, err)
	}
	var jobs []orchestrator.JobStatus
	for i := range items {
		item := items[i]
		if isJobSetOwnedJob(&item) || item.GetLabels()[WorkloadLabel] != item.GetName() {
			continue
		}
		statusStr, completionTime := parseBatchJobStatus(item.Object)
		jobs = append(jobs, orchestrator.JobStatus{
			Name:           item.GetName(),
			Status:         statusStr,
			CreationTime:   item.GetCreationTimestamp().Format(time.RFC3339),
			CompletionTime: completionTime,
		})
	}
	return jobs, nil
}

// AwaitCompletion waits for workloadName to reach a terminal state via Kueue (when queued and Kueue is enabled)
// or by polling the JobSet / standalone batch/v1 Job directly.
func (c *Client) AwaitCompletion(workloadName, clusterName, clusterLocation, projectID, timeout string, queued bool) error {
	logging.Info("Waiting for job '%s' to complete...", workloadName)

	if _, err := c.GetDynamicClient(); err != nil {
		return fmt.Errorf("failed to get dynamic client: %w", err)
	}

	ns, err := c.CurrentNamespace(clusterName, clusterLocation, projectID)
	if err != nil {
		return fmt.Errorf("failed to get current namespace: %w", err)
	}

	jobConsoleLink := c.workloadConsoleURL(clusterName, clusterLocation, projectID, ns, workloadName)

	if !c.KueueEnabled() || !queued {
		return c.awaitWorkloadDirect(workloadName, clusterName, ns, timeout, jobConsoleLink)
	}

	targetWorkloadName, err := c.findTargetWorkload(ns, workloadName, 60*time.Second)
	if err != nil {
		return err
	}

	err = c.waitWorkloadFinished(targetWorkloadName, clusterName, ns, timeout, jobConsoleLink, workloadName)
	if err != nil {
		return err
	}

	logging.Info("Job '%s' has finished. Checking final status...", workloadName)

	status, err := c.getFinalWorkloadStatus(workloadName, ns)
	if err != nil {
		return err
	}

	return c.reportWorkloadTerminal(workloadName, clusterName, ns, jobConsoleLink, status)
}

func parseDirectAwaitTimeout(timeout string) (time.Duration, error) {
	trimmed := strings.TrimSpace(timeout)
	if trimmed == "" || trimmed == "-1s" {
		return maxDirectAwaitTimeout, nil
	}
	dur, err := time.ParseDuration(trimmed)
	if err != nil {
		return 0, fmt.Errorf("invalid --timeout value %q: %w", timeout, err)
	}
	if dur < 0 {
		return maxDirectAwaitTimeout, nil
	}
	return dur, nil
}

func (c *Client) readDirectWorkloadInfo(ns, workloadName string) (jobSetInfo, error) {
	if !c.JobSetEnabled() {
		return c.getBatchJobInfo(ns, workloadName)
	}
	return c.getJobSetInfo(ns, workloadName)
}

func (c *Client) getFinalWorkloadStatus(workloadName, ns string) (string, error) {
	if !c.JobSetEnabled() {
		info, err := c.getBatchJobInfo(ns, workloadName)
		if err != nil {
			return "", err
		}
		if info.terminalState != "" {
			return info.terminalState, nil
		}
		if info.suspended {
			return "Suspended", nil
		}
		return "Running", nil
	}
	return c.getJobSetStatus(workloadName, ns)
}

func isPermanentAwaitError(err error) bool {
	if err == nil {
		return false
	}
	return IsForbiddenError(err) || IsNotFoundOrNoMatchError(err) || strings.Contains(strings.ToLower(err.Error()), "not found in namespace")
}

func (c *Client) awaitWorkloadDirect(workloadName, clusterName, ns, timeout, jobConsoleLink string) error {
	dur, err := parseDirectAwaitTimeout(timeout)
	if err != nil {
		return err
	}
	pollInterval := calculatePollInterval(dur)
	deadline := time.Now().Add(dur)
	warnedTransient := false
	for {
		info, err := c.readDirectWorkloadInfo(ns, workloadName)
		if err != nil {
			if isPermanentAwaitError(err) || dur == 0 || time.Now().After(deadline) {
				return err
			}
			if !warnedTransient {
				logging.Warn("Transient error polling job '%s' status (%v); retrying until timeout...", workloadName, err)
				warnedTransient = true
			}
			directAwaitSleep(pollInterval)
			continue
		}
		if info.terminal() {
			return c.reportWorkloadTerminal(workloadName, clusterName, ns, jobConsoleLink, info.terminalState)
		}
		if dur == 0 || time.Now().After(deadline) {
			return c.formatDirectTimeoutError(ns, workloadName, info.isBatchJob)
		}
		directAwaitSleep(pollInterval)
	}
}

func (c *Client) reportWorkloadTerminal(workloadName, clusterName, ns, jobConsoleLink, terminalState string) error {
	if terminalState != "Completed" {
		if jobConsoleLink != "" {
			logging.Error("Job '%s' finished with status '%s'. Check details in the Cloud Console: %s", workloadName, terminalState, jobConsoleLink)
		} else {
			logging.Error("Job '%s' finished with status '%s'. Run 'gcluster job inspect --name %s%s' for details.", workloadName, terminalState, workloadName, c.jobCLIFlags(clusterName, ns))
		}
		return fmt.Errorf("job completed unsuccessfully with status: %s", terminalState)
	}
	if jobConsoleLink != "" {
		logging.Info("Job '%s' completed successfully. View details in the Cloud Console: %s", workloadName, jobConsoleLink)
	} else {
		logging.Info("Job '%s' completed successfully.", workloadName)
	}
	return nil
}

func (c *Client) formatDirectTimeoutError(ns, workloadName string, isBatchJob bool) error {
	if warnEvents := c.checkWorkloadWarningEvents(ns, workloadName, isBatchJob); warnEvents != "" {
		return fmt.Errorf("job timed out\nWorkload warning events:\n%s", warnEvents)
	}
	return fmt.Errorf("job timed out")
}

func (c *Client) getJobSetStatus(workloadName, ns string) (string, error) {
	statusRes := c.Kubectl("get", "jobset", workloadName, "-n", ns, "-o", "json", KubectlReadTimeout)
	if statusRes.ExitCode != 0 {
		return "", fmt.Errorf("failed to get final job status: %s\n%s", statusRes.Stderr, statusRes.Stdout)
	}

	var jsStatus jobSetStatus
	if err := json.Unmarshal([]byte(statusRes.Stdout), &jsStatus); err != nil {
		return "", fmt.Errorf("failed to parse jobset status JSON: %w", err)
	}

	if terminal := getTerminalJobSetCondition(jsStatus.Status.Conditions); terminal != "" {
		return terminal, nil
	}

	if latest := getLatestActiveJobSetCondition(jsStatus.Status.Conditions); latest != "" {
		return latest, nil
	}

	if jsStatus.Spec.Suspend {
		return "Suspended", nil
	}

	return "Running", nil
}

func getTerminalJobSetCondition(conditions []jobSetCondition) string {
	for _, cond := range conditions {
		if cond.Status == "True" {
			switch cond.Type {
			case "Completed", "JobSetCompleted", "Succeeded":
				return "Completed"
			case "Failed", "JobSetFailed":
				return "Failed"
			}
		}
	}
	return ""
}

func getLatestActiveJobSetCondition(conditions []jobSetCondition) string {
	var latestCondition jobSetCondition
	var latestTime time.Time

	for _, cond := range conditions {
		if cond.Status != "True" || cond.LastTransitionTime == "" {
			continue
		}
		transitionTime, err := time.Parse(time.RFC3339, cond.LastTransitionTime)
		if err != nil {
			continue
		}
		if transitionTime.After(latestTime) {
			latestTime = transitionTime
			latestCondition = cond
		}
	}
	return latestCondition.Type
}

func calculatePollInterval(timeout time.Duration) time.Duration {
	pollInterval := 2 * time.Second
	if timeout < pollInterval {
		pollInterval = timeout / 2
		if pollInterval < 100*time.Millisecond {
			pollInterval = 100 * time.Millisecond
		}
	}
	return pollInterval
}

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
			return "", IsAPIVersionMissing(err), nil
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
		status, _ = parseJobStatus(obj.Object)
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

const (
	// podContainersJSONPath prints one line per pod with all container names for pod and stream counting.
	podContainersJSONPath = `{range .items[*]}{.spec.initContainers[*].name}{" "}{.spec.containers[*].name}{" "}{.spec.ephemeralContainers[*].name}{"\n"}{end}`

	// unscheduledPodsJSONPath prints one tab-separated line per pod with name, phase, and PodScheduled condition status/reason/message.
	unscheduledPodsJSONPath = `{range .items[*]}{.metadata.name}{"\t"}{.status.phase}{"\t"}{.status.conditions[?(@.type=="PodScheduled")].status}{"\t"}{.status.conditions[?(@.type=="PodScheduled")].reason}{"\t"}{.status.conditions[?(@.type=="PodScheduled")].message}{"\n"}{end}`

	// logsMaxAttempts bounds both wait loops: 12 attempts 5s apart (~1 minute plus kubectl latency).
	logsMaxAttempts = 12

	defaultLogsRetryInterval = 5 * time.Second
)

func (c *Client) logsRetryInterval() time.Duration {
	if c.LogsRetryInterval > 0 {
		return c.LogsRetryInterval
	}
	return defaultLogsRetryInterval
}

// GetJobLogs fetches or streams logs for name in the resolved namespace.
// Callers must configure kubectl context before calling GetJobLogs.
func (c *Client) GetJobLogs(name string, opts orchestrator.LogsOptions) (string, error) {
	foundNamespace, err := c.CurrentNamespace(opts.ClusterName, opts.ClusterLocation, opts.ProjectID)
	if err != nil {
		return "", err
	}

	podCount, streamCount, jsInfo, err := c.waitForJobPods(foundNamespace, name)
	if err != nil {
		return "", err
	}
	if podCount == 0 {
		return "Job exists but has no live logs available (it may have finished or failed to start pods)", nil
	}

	// Pods appear in batches (and after the leader with InOrder startup), so size decisions on the spec.
	jsInfo = c.ensureJobSetInfo(foundNamespace, name, jsInfo)
	livePods := podCount
	podCount = max(podCount, jsInfo.expectedPods)
	streamCount = scaleExpectedStreams(livePods, streamCount, podCount, jsInfo.expectedStreams)
	if opts.MainOnly == nil && podCount > 5 {
		if podCount <= MaxLogRequests {
			logging.Info("Job has %d pods (> 5). Defaulting to --main-only logs. To fetch logs from all pods, run with --main-only=false.", podCount)
		} else {
			logging.Info("%s", c.mainOnlyLogsNotice(name, foundNamespace, opts, podCount, streamCount, jsInfo.isBatchJob))
		}
	}
	selector, mainOnly := resolveLogsSelectorForWorkload(name, opts.MainOnly, podCount, jsInfo.firstJob, jsInfo.isBatchJob)
	if podCount > MaxLogRequests && !mainOnly {
		return "", c.tooManyLogStreamsError(name, foundNamespace, opts, podCount, streamCount, jsInfo.isBatchJob)
	}

	allContainers := !mainOnly
	if opts.Follow {
		return "", c.followJobLogs(foundNamespace, name, selector, allContainers, streamCount, jsInfo.isBatchJob)
	}
	return c.fetchJobLogs(foundNamespace, name, selector, allContainers, streamCount, jsInfo.isBatchJob)
}

func (c *Client) fetchJobLogs(ns, name, selector string, allContainers bool, streamCount int, isBatchJob bool) (string, error) {
	res, err := c.fetchLogsWithRetryForWorkload(ns, name, selector, allContainers, streamCount, -1, isBatchJob)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(res.Stdout) == "" {
		if schedMsg := c.checkUnscheduledPods(ns, name, isBatchJob); schedMsg != "" {
			return fmt.Sprintf("Job pods are waiting to be scheduled (no container logs available yet):\n%s", schedMsg), nil
		}
		return "Job exists but has no live logs available (it may have finished or failed to start pods)", nil
	}
	return res.Stdout, nil
}

func (c *Client) followJobLogs(ns, name, selector string, allContainers bool, streamCount int, isBatchJob bool) error {
	logging.Info("Streaming logs for job '%s'...", name)
	res, err := c.fetchLogsWithRetryForWorkload(ns, name, selector, allContainers, streamCount, 1, isBatchJob)
	if err != nil {
		return err
	}
	if strings.TrimSpace(res.Stdout) == "" {
		if schedMsg := c.checkUnscheduledPods(ns, name, isBatchJob); schedMsg != "" {
			logging.Warn("Job pods are waiting to be scheduled (no container logs available yet):\n%s", schedMsg)
		}
	}
	if _, fresh, err := c.getJobPodStreams(ns, selector); err == nil {
		streamCount = max(streamCount, fresh) // pods created while the probe waited
	}
	args := buildKubectlLogsArgs(ns, selector, allContainers, true, streamCount, -1)
	return c.kubectlStream(args...)
}

// buildKubectlLogsArgs leaves the container to kubectl unless allContainers is set. kubectl (1.24+) then reads the
// pod's kubectl.kubernetes.io/default-container, else spec.containers[0]; native sidecars are never picked.
func buildKubectlLogsArgs(ns, selector string, allContainers, follow bool, streamCount, tail int) []string {
	args := []string{"logs", "-n", ns, "-l", selector}
	if allContainers {
		args = append(args, "--all-containers")
	}
	if follow {
		args = append(args, "-f")
	}
	maxReqs := MaxLogRequests
	if allContainers && streamCount > maxReqs {
		maxReqs = streamCount
	}
	args = append(args, fmt.Sprintf("--max-log-requests=%d", maxReqs), fmt.Sprintf("--tail=%d", tail))
	return args
}

func (c *Client) fetchLogsWithRetryForWorkload(ns, jobsetName, selector string, allContainers bool, streamCount, tail int, isBatchJob bool) (shell.CommandResult, error) {
	var res shell.CommandResult
	cmdArgs := buildKubectlLogsArgs(ns, selector, allContainers, false, streamCount, tail)
	for i := 0; i < logsMaxAttempts; i++ {
		if i > 0 {
			c.sleep(c.logsRetryInterval())
		}
		res = c.Kubectl(cmdArgs...)
		if res.ExitCode == 0 {
			return res, nil
		}

		if strings.Contains(res.Stderr, "is waiting to start") {
			if i == 0 {
				if schedMsg := c.checkUnscheduledPods(ns, jobsetName, isBatchJob); schedMsg != "" {
					logging.Warn("Job pods are waiting to be scheduled:\n%s", schedMsg)
				} else {
					logging.Info("Job containers are waiting to start (likely pulling images). Waiting...")
				}
			}
			continue
		}

		return res, fmt.Errorf("failed to get logs: %s\n%s", res.Stderr, res.Stdout)
	}

	if schedMsg := c.checkUnscheduledPods(ns, jobsetName, isBatchJob); schedMsg != "" {
		return res, fmt.Errorf("timed out waiting for job to start; unscheduled pods:\n%s\nlatest error: %s\n%s", schedMsg, res.Stderr, res.Stdout)
	}
	if warnEvents := c.checkWorkloadWarningEvents(ns, jobsetName, isBatchJob); warnEvents != "" {
		return res, fmt.Errorf("timed out waiting for job to start; %s reported warning events:\n%s\nlatest error: %s\n%s", workloadKindLabel(isBatchJob), warnEvents, res.Stderr, res.Stdout)
	}
	return res, fmt.Errorf("timed out waiting for job to start; latest error: %s\n%s", res.Stderr, res.Stdout)
}

func (c *Client) checkUnscheduledPods(ns, jobsetName string, isBatchJob bool) string {
	podSelector := workloadPodSelector(jobsetName, isBatchJob)
	res := c.Kubectl("get", "pods", "-n", ns, "-l", podSelector, "-o", "jsonpath="+unscheduledPodsJSONPath, KubectlReadTimeout)
	if res.ExitCode != 0 {
		return ""
	}
	var unscheduled []string
	jobPods := make(map[string]bool)
	totalPods := 0
	hasPendingPod := false
	for _, line := range strings.Split(strings.TrimRight(res.Stdout, "\r\n"), "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		parts := strings.Split(line, "\t")
		if len(parts) < 2 {
			continue
		}
		totalPods++
		podName := strings.TrimSpace(parts[0])
		phase := strings.TrimSpace(parts[1])
		scheduledStatus := ""
		if len(parts) > 2 {
			scheduledStatus = strings.TrimSpace(parts[2])
		}
		if isPodPendingScheduling(phase, scheduledStatus) {
			hasPendingPod = true
		}
		if scheduledStatus == "False" {
			jobPods["pod/"+podName] = true
			unscheduled = append(unscheduled, formatUnscheduledPodLine(podName, parts))
		}
	}
	if len(unscheduled) == 0 {
		if totalPods == 0 || hasPendingPod {
			return c.formatSliceDiagnostics(ns, jobsetName, isBatchJob, true)
		}
		return ""
	}
	return c.appendUnscheduledDiagnostics(ns, jobsetName, isBatchJob, jobPods, unscheduled)
}

func isPodPendingScheduling(phase, scheduledStatus string) bool {
	if phase == "Running" || phase == "Succeeded" || phase == "Failed" {
		return false
	}
	return scheduledStatus != "True"
}

func formatUnscheduledPodLine(podName string, parts []string) string {
	var reason, msg string
	if len(parts) > 3 {
		reason = parts[3]
	}
	if len(parts) > 4 {
		msg = parts[4]
	}
	if reason != "" || msg != "" {
		return fmt.Sprintf("%s (%s: %s)", podName, reason, msg)
	}
	return fmt.Sprintf("%s (PodScheduled=False)", podName)
}

func (c *Client) appendUnscheduledDiagnostics(ns, jobsetName string, isBatchJob bool, jobPods map[string]bool, unscheduled []string) string {
	if podEvents := c.checkPodWarningEvents(ns, jobPods); podEvents != "" {
		unscheduled = append(unscheduled, podEvents)
	}
	if sliceDiag := c.formatSliceDiagnostics(ns, jobsetName, isBatchJob, false); sliceDiag != "" {
		unscheduled = append(unscheduled, sliceDiag)
	}
	return strings.Join(unscheduled, "\n")
}

// waitForJobPods polls until the JobSet (or fallback batch/v1 Job) has at least one pod, or returns 0 pods if already finished.
// If it queries the workload while waiting, it returns the parsed jobSetInfo so the caller does not re-query it.
func (c *Client) waitForJobPods(ns, jobsetName string) (int, int, jobSetInfo, error) {
	info := jobSetInfo{isBatchJob: !c.JobSetEnabled()}
	selector := workloadPodSelector(jobsetName, info.isBatchJob)
	for i := 0; i < logsMaxAttempts; i++ {
		if i > 0 {
			c.sleep(c.logsRetryInterval())
		}
		pods, streams, done, err := c.pollJobPodsOnce(ns, jobsetName, &selector, &info)
		if err != nil || done {
			return pods, streams, info, err
		}
		if i == 0 {
			if sliceDiag := c.formatSliceDiagnostics(ns, jobsetName, info.isBatchJob, true); sliceDiag != "" {
				logging.Info("Waiting for job '%s' TPU slice(s) to become ready:\n%s", jobsetName, sliceDiag)
			} else {
				logging.Info("Waiting for job '%s' pods to be created...", jobsetName)
			}
		}
	}
	if sliceDiag := c.formatSliceDiagnostics(ns, jobsetName, info.isBatchJob, true); sliceDiag != "" {
		return 0, 0, jobSetInfo{}, fmt.Errorf("timed out waiting for job '%s' to start; TPU slice provisioning is still pending:\n%s", jobsetName, sliceDiag)
	}
	if warnEvents := c.checkWorkloadWarningEvents(ns, jobsetName, info.isBatchJob); warnEvents != "" {
		return 0, 0, jobSetInfo{}, fmt.Errorf("timed out waiting for job to start; %s reported warning events:\n%s", workloadKindLabel(info.isBatchJob), warnEvents)
	}
	if info.suspended {
		return 0, 0, jobSetInfo{}, fmt.Errorf("timed out waiting for job '%s' to start: job is still queued (%s suspended, waiting for Kueue admission); re-run once admitted or check gcluster job inspect", jobsetName, workloadKindLabel(info.isBatchJob))
	}
	return 0, 0, jobSetInfo{}, fmt.Errorf("timed out waiting for job to start: no pods created for job '%s'", jobsetName)
}

func (c *Client) pollJobPodsOnce(ns, jobsetName string, selector *string, info *jobSetInfo) (int, int, bool, error) {
	pods, streams, err := c.getJobPodStreams(ns, *selector)
	if err != nil || pods > 0 {
		return pods, streams, true, err
	}
	queried, err := c.getJobSetInfo(ns, jobsetName)
	if err != nil {
		return 0, 0, true, err
	}
	*info = queried
	if info.isBatchJob {
		batchSel := workloadPodSelector(jobsetName, true)
		if *selector != batchSel {
			*selector = batchSel
			if pods, streams, err := c.getJobPodStreams(ns, *selector); err != nil || pods > 0 {
				return pods, streams, true, err
			}
		}
	}
	return 0, 0, info.terminal(), nil
}

func (c *Client) getJobPodStreams(ns, selector string) (int, int, error) {
	res := c.Kubectl("get", "pods", "-n", ns, "-l", selector, "-o", "jsonpath="+podContainersJSONPath, KubectlReadTimeout)
	if res.ExitCode != 0 {
		return 0, 0, fmt.Errorf("failed to query pods: %s", res.Stderr)
	}
	stdout := strings.TrimSpace(res.Stdout)
	if stdout == "" {
		return 0, 0, nil
	}
	pods, streams := 0, 0
	for _, line := range strings.Split(stdout, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		pods++
		streams += len(fields)
	}
	return pods, streams, nil
}

// resolveLogsSelectorForWorkload returns the pod selector and whether logs are main-only. Main-only selects rank-0 of the
// first replicated job (for JobSets) or rank-0 completion index (for fallback batch/v1 Indexed Jobs).
func resolveLogsSelectorForWorkload(name string, optsMainOnly *bool, podCount int, firstJob string, isBatchJob bool) (string, bool) {
	mainOnly := podCount > 5
	if optsMainOnly != nil {
		mainOnly = *optsMainOnly
	}
	selector := workloadPodSelector(name, isBatchJob)
	if isBatchJob {
		if mainOnly {
			return selector + ",batch.kubernetes.io/job-completion-index=0", true
		}
		return selector, false
	}

	if mainOnly {
		if firstJob != "" {
			selector += ",jobset.sigs.k8s.io/replicatedjob-name=" + firstJob
		} else {
			logging.Info("Falling back to the rank-0 pod of every replicated job in '%s'.", name)
		}
		selector = fmt.Sprintf("%s,jobset.sigs.k8s.io/job-index=0,batch.kubernetes.io/job-completion-index=0", selector)
	}

	return selector, mainOnly
}

func scaleExpectedStreams(livePods, liveStreams, expectedPods, expectedStreams int) int {
	streams := max(liveStreams, expectedStreams)
	if expectedStreams == 0 && livePods > 0 && expectedPods > livePods {
		perPod := max(1, (liveStreams+livePods-1)/livePods)
		streams = max(streams, expectedPods*perPod)
	}
	return max(expectedPods, streams)
}

// ValidateJobConflicts rejects submission when a workload (or leftover Tier-3 headless Service) with the same name exists.
func (c *Client) ValidateJobConflicts(job orchestrator.JobDefinition, namespaceScopedOnly bool) error {
	if job.DryRunManifest != "" {
		return nil
	}
	status, err := c.getJobStatus(job.WorkloadName, namespaceScopedOnly)
	if err != nil {
		return err
	}
	if status != "" {
		ns := cmp.Or(strings.TrimSpace(c.Namespace), strings.TrimSpace(job.GKENamespace))
		hint := c.FormatCancelCommand(job.WorkloadName, job.ClusterName, job.ClusterLocation, job.ProjectID, ns)
		if status == orphanedTier3ServiceStatus {
			return fmt.Errorf("a leftover headless Service named '%s' from a previous job already exists in namespace '%s'. You can remove it using '%s' or resubmit this workload with a different name using '--name'", job.WorkloadName, ns, hint)
		}
		return fmt.Errorf("job with name '%s' already exists in state '%s'. You can cancel the existing job using '%s' or resubmit this workload with a different name using '--name'", job.WorkloadName, status, hint)
	}
	return nil
}
