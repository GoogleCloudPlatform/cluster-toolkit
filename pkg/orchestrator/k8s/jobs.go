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
	"encoding/json"
	"fmt"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"strings"
	"time"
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

	jobConsoleLink := c.WorkloadConsoleURL(clusterName, clusterLocation, projectID, ns, workloadName)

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
