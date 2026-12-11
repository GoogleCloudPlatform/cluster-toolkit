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
	"hpc-toolkit/pkg/shell"
	"strings"
	"time"
)

const (
	// podContainersJSONPath prints one line per pod with all container names for pod and stream counting.
	podContainersJSONPath = `{range .items[*]}{.spec.initContainers[*].name}{" "}{.spec.containers[*].name}{" "}{.spec.ephemeralContainers[*].name}{"\n"}{end}`

	// unscheduledPodsJSONPath prints one tab-separated line per pod with name, phase, and PodScheduled condition status/reason/message.
	unscheduledPodsJSONPath = `{range .items[*]}{.metadata.name}{"\t"}{.status.phase}{"\t"}{.status.conditions[?(@.type=="PodScheduled")].status}{"\t"}{.status.conditions[?(@.type=="PodScheduled")].reason}{"\t"}{.status.conditions[?(@.type=="PodScheduled")].message}{"\n"}{end}`

	// logsMaxAttempts bounds both wait loops: 12 attempts 5s apart (~1 minute plus kubectl latency).
	logsMaxAttempts = 12
)

// LogsRetryInterval is the wait between waitForJobPods and fetchLogsWithRetryForWorkload attempts; tests shorten it.
var LogsRetryInterval = 5 * time.Second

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
			logging.Info("%s", c.MainOnlyLogsNotice(name, foundNamespace, opts, podCount, streamCount, jsInfo.isBatchJob))
		}
	}
	selector, mainOnly := resolveLogsSelectorForWorkload(name, opts.MainOnly, podCount, jsInfo.firstJob, jsInfo.isBatchJob)
	if podCount > MaxLogRequests && !mainOnly {
		return "", c.TooManyLogStreamsError(name, foundNamespace, opts, podCount, streamCount, jsInfo.isBatchJob)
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
	return c.KubectlStream(args...)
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
			time.Sleep(LogsRetryInterval)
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
			return c.formatPendingSliceDiagnostics(ns, jobsetName, isBatchJob)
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
	if sliceDiag := c.formatWorkloadSliceDiagnostics(ns, jobsetName, isBatchJob); sliceDiag != "" {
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
			time.Sleep(LogsRetryInterval)
		}
		pods, streams, done, err := c.pollJobPodsOnce(ns, jobsetName, &selector, &info)
		if err != nil || done {
			return pods, streams, info, err
		}
		if i == 0 {
			if sliceDiag := c.formatPendingSliceDiagnostics(ns, jobsetName, info.isBatchJob); sliceDiag != "" {
				logging.Info("Waiting for job '%s' TPU slice(s) to become ready:\n%s", jobsetName, sliceDiag)
			} else {
				logging.Info("Waiting for job '%s' pods to be created...", jobsetName)
			}
		}
	}
	if sliceDiag := c.formatPendingSliceDiagnostics(ns, jobsetName, info.isBatchJob); sliceDiag != "" {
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
