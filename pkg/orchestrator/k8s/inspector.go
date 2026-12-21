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
	"errors"
	"fmt"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	corev1 "k8s.io/api/core/v1"
)

const InspectSpacer = "========================================================"

// NewInspectWriter constructs an InspectWriter backed by c.
func (c *Client) NewInspectWriter(w io.Writer) *InspectWriter {
	return &InspectWriter{
		Writer: w,
		client: c,
	}
}

// RunAndLog pins kubectl to the chosen context before logging so the report shows the command that ran.
func (w *InspectWriter) RunAndLog(description, command string, args ...string) {
	_, _ = w.runAndLogResult(description, command, args...)
}

// runAndLogResult runs command, writes its output to w.Writer, and returns its exit code and stderr.
func (w *InspectWriter) runAndLogResult(description, command string, args ...string) (int, string) {
	if command == "kubectl" {
		args = orchestrator.WithContext(w.client.KubeContext, args)
	}
	outputStr := fmt.Sprintf("Description: %s\nCommand: %s %v\n", description, command, args)
	_, _ = fmt.Fprint(w.Writer, outputStr)

	res := w.client.Executor.ExecuteCommand(command, args...)
	if res.ExitCode != 0 {
		errStr := fmt.Sprintf("Error (%d):\n%s\n", res.ExitCode, res.Stderr)
		_, _ = fmt.Fprint(w.Writer, errStr)
	} else {
		outStr := fmt.Sprintf("Output:\n%s\n", res.Stdout)
		_, _ = fmt.Fprint(w.Writer, outStr)
	}
	divider := fmt.Sprintf("\n%s\n\n", InspectSpacer)
	_, _ = fmt.Fprint(w.Writer, divider)
	return res.ExitCode, res.Stderr
}

// WriteClusterDiagnostics appends the generic Kubernetes sections (nodes, Kueue, JobSet, slice controller,
// TPU slices, and workloads) to writer.
func (c *Client) WriteClusterDiagnostics(writer *InspectWriter, opts orchestrator.InspectOptions, targetNamespace string, hasKueue, hasJobSet, hasTPUSliceAPI bool) {
	// --- Node Status ---
	writer.RunAndLog("Kubectl: All Nodes", "kubectl", "get", "nodes", "-o", "wide")
	c.logNodeCounts(writer.Writer)

	// --- Kueue & JobSet Resources ---
	if hasKueue {
		c.logKueueResources(writer)
	}
	if hasJobSet {
		writer.RunAndLog("JobSet: Deployment Details", "kubectl", "describe", "Deployment", jobSetControllerManagerName, "-n", jobSetNamespace)
		writer.RunAndLog("JobSet: JobSet Controller Manager Logs (tail 100)", "kubectl", "logs", "deployment/"+jobSetControllerManagerName, "-n", jobSetNamespace, "-c", "manager", "--tail=100")
	}

	// --- Slice Controller (Dynamic Slicing) ---
	if hasKueue {
		c.logSliceControllerResources(writer)
	}
	if hasTPUSliceAPI {
		writer.RunAndLog("TPU Slices: All Slices", "kubectl", "get", TPUSliceResource, "-o", "wide")
	}

	// --- Workloads ---
	c.logClusterWorkloads(writer, hasKueue, hasJobSet, targetNamespace)
	c.inspectWorkload(writer, opts.WorkloadName, targetNamespace, hasKueue, hasJobSet, hasTPUSliceAPI)
}

func (c *Client) logKueueResources(writer *InspectWriter) {
	writer.RunAndLog("Kueue: ClusterQueue Details", "kubectl", "describe", "ClusterQueue")
	writer.RunAndLog("Kueue: LocalQueue Details", "kubectl", "describe", "LocalQueue", "-A")
	writer.RunAndLog("Kueue: ResourceFlavor Details", "kubectl", "describe", "ResourceFlavor")
	writer.RunAndLog("Kueue: Kueue Deployment Details", "kubectl", "describe", "Deployment", kueueControllerDeployment, "-n", kueueNamespace)
	writer.RunAndLog("Kueue: Kueue Controller Manager Logs (tail 100)", "kubectl", "logs", "deployment/"+kueueControllerDeployment, "-n", kueueNamespace, "-c", "manager", "--tail=100")
}

func (c *Client) logSliceControllerResources(writer *InspectWriter) {
	cResult := c.Kubectl("get", "crd", "topologies.kueue.x-k8s.io", KubectlReadTimeout)
	if cResult.ExitCode == 0 {
		writer.RunAndLog("Slice Controller: Deployment Details", "kubectl", "describe", "deployment", "slice-controller-controller-manager", "-n", "slice-controller-system")
		writer.RunAndLog("Slice Controller: Logs (tail 100)", "kubectl", "logs", "deployment/slice-controller-controller-manager", "-n", "slice-controller-system", "-c", "manager", "--tail=100")
	}
}

func (c *Client) logClusterWorkloads(writer *InspectWriter, hasKueue, hasJobSet bool, targetNamespace string) {
	if hasKueue {
		c.logWorkloadList(writer.Writer, "EVERYTHING", "", targetNamespace)
		c.logWorkloadList(writer.Writer, "QUEUED", "", targetNamespace)
		c.logWorkloadList(writer.Writer, "RUNNING", "", targetNamespace)
	}
	nsArgs := []string{"-A"}
	if targetNamespace != "" {
		nsArgs = []string{"-n", targetNamespace}
	}
	if hasJobSet {
		writer.RunAndLog("JobSet: All JobSets", "kubectl", append(append([]string{"get", "jobsets"}, nsArgs...), "-o", "wide")...)
	}
	writer.RunAndLog("Batch Jobs: gcluster Workloads", "kubectl", append(append([]string{"get", "jobs", "-l", WorkloadLabel + ",!" + JobSetNameLabel}, nsArgs...), "-o", "wide")...)
}

func (c *Client) inspectWorkload(writer *InspectWriter, workloadName, workloadNamespace string, hasKueue, hasJobSet, hasTPUSliceAPI bool) {
	if workloadName == "" {
		return
	}
	if hasKueue {
		c.logWorkloadList(writer.Writer, "EVERYTHING", workloadName, workloadNamespace)
	}

	isBatchJob := c.describeWorkloadResource(writer, workloadName, workloadNamespace, hasJobSet)
	if hasKueue {
		c.inspectKueueWorkload(writer, workloadName, workloadNamespace, isBatchJob)
	}
	if hasTPUSliceAPI {
		c.inspectWorkloadSlices(writer, workloadName, workloadNamespace, isBatchJob)
	}

	podSelector := workloadPodSelector(workloadName, isBatchJob)
	writer.RunAndLog(fmt.Sprintf("Pods: Status for %s", workloadName), "kubectl", "get", "pods", "-l", podSelector, "-n", workloadNamespace, "-o", "wide")
	writer.RunAndLog(fmt.Sprintf("Pods: Config and Events for %s", workloadName), "kubectl", "describe", "pods", "-l", podSelector, "-n", workloadNamespace)
}

// inspectWorkloadSlices logs Slice CR readiness, details, and events into an inspect report.
func (c *Client) inspectWorkloadSlices(writer *InspectWriter, workloadName, workloadNamespace string, isBatchJob bool) {
	if strings.TrimSpace(workloadName) == "" {
		return
	}
	sliceList, staticNames := c.fetchWorkloadSlices(workloadNamespace, workloadName, isBatchJob)
	if len(staticNames) > 0 {
		args := append([]string{"describe", TPUSliceResource, "--"}, staticNames...)
		writer.RunAndLog(fmt.Sprintf("TPU Slice: Static slice(s) %s for %s", strings.Join(staticNames, ", "), workloadName), "kubectl", args...)
	} else if names := validSliceNames(sliceList); len(names) > 0 {
		getArgs := append([]string{"get", TPUSliceResource, "-o", "wide", "--"}, names...)
		writer.RunAndLog(fmt.Sprintf("TPU Slices: Provisioned slices for %s", workloadName), "kubectl", getArgs...)
		descArgs := append([]string{"describe", TPUSliceResource, "--"}, names...)
		writer.RunAndLog(fmt.Sprintf("TPU Slices: Details for %s", workloadName), "kubectl", descArgs...)
	}
	if len(sliceList) == 0 {
		return
	}
	summary := formatSliceReadiness(sliceList)
	events := c.fetchSliceEvents(sliceList)
	_, _ = fmt.Fprintf(writer.Writer, "Description: TPU Slice Readiness Summary for %s\nOutput:\n%s\n", workloadName, summary)
	if events != "" {
		_, _ = fmt.Fprintf(writer.Writer, "\nSlice Events:\n%s\n", events)
	}
	_, _ = fmt.Fprintf(writer.Writer, "\n%s\n\n", InspectSpacer)
}

func (c *Client) describeWorkloadResource(writer *InspectWriter, workloadName, workloadNamespace string, hasJobSet bool) bool {
	isBatchJob := !hasJobSet
	checkBatchJob := !hasJobSet
	if hasJobSet {
		exitCode, stderr := writer.runAndLogResult(fmt.Sprintf("JobSet: Config for %s", workloadName), "kubectl", "describe", "jobsets", workloadName, "-n", workloadNamespace)
		descErr := errors.New(stderr)
		checkBatchJob = exitCode != 0 && exitCode != -1 && (IsNotFoundOrNoMatchError(descErr) || IsForbiddenError(descErr))
	}
	if !checkBatchJob {
		return isBatchJob
	}
	_, err := c.getBatchJobInfo(workloadNamespace, workloadName)
	if err == nil || !hasJobSet {
		isBatchJob = true
		writer.RunAndLog(fmt.Sprintf("Job: Config for %s", workloadName), "kubectl", "describe", "job", workloadName, "-n", workloadNamespace)
		if err == nil {
			writer.RunAndLog(fmt.Sprintf("Service: Config for %s", workloadName), "kubectl", "describe", "service", workloadName, "-n", workloadNamespace)
		}
	}
	return isBatchJob
}

func (c *Client) inspectKueueWorkload(writer *InspectWriter, workloadName, workloadNamespace string, isBatchJob bool) {
	targetWorkload := fmt.Sprintf("jobset-%s", workloadName)
	if isBatchJob {
		targetWorkload = fmt.Sprintf("job-%s", workloadName)
	}
	if c.UsableKubeClient() != nil {
		if tw, err := c.findTargetWorkloadForKind(workloadNamespace, workloadName, 2*time.Second, isBatchJob); err == nil {
			targetWorkload = tw
		}
	}
	writer.RunAndLog(fmt.Sprintf("Kueue: Workload config for %s", workloadName), "kubectl", "describe", "workloads", targetWorkload, "-n", workloadNamespace)
}

func (c *Client) logNodeCounts(w io.Writer) {
	desc := "Kubectl: Node count analysis"
	_, _ = fmt.Fprintf(w, "Description: %s\n", desc)

	nodeList, err := c.fetchNodeList()
	if err != nil {
		errStr := fmt.Sprintf("Error fetching nodes for analysis: %v\n", err)
		_, _ = fmt.Fprint(w, errStr)
		_, _ = fmt.Fprintf(w, "\n%s\n\n", InspectSpacer)
		return
	}

	totalNodesPerPool, healthyNodesPerPool := countNodes(nodeList)

	// Sort keys for deterministic output
	pools := slices.Sorted(maps.Keys(totalNodesPerPool))

	outputStr := "Output:\n"
	outputStr += "Node Pool Node Counts:\n"
	for _, pool := range pools {
		outputStr += fmt.Sprintf("  - %s: %d total\n", pool, totalNodesPerPool[pool])
	}
	outputStr += "Healthy Node Counts Per Node Pool:\n"
	for _, pool := range pools {
		outputStr += fmt.Sprintf("  - %s: %d healthy\n", pool, healthyNodesPerPool[pool])
	}

	_, _ = fmt.Fprint(w, outputStr)
	_, _ = fmt.Fprintf(w, "\n%s\n\n", InspectSpacer)
}

func (c *Client) fetchNodeList() (*corev1.NodeList, error) {
	res := c.Kubectl("get", "nodes", "-o", "json", KubectlReadTimeout)
	if res.ExitCode != 0 {
		return nil, fmt.Errorf("kubectl get nodes failed (%d): %s", res.ExitCode, res.Stderr)
	}

	var nodeList corev1.NodeList
	if err := json.Unmarshal([]byte(res.Stdout), &nodeList); err != nil {
		return nil, fmt.Errorf("failed to parse node JSON: %w", err)
	}
	return &nodeList, nil
}

func inspectNodeGroup(labels map[string]string) string {
	for _, key := range []string{
		GKENodePoolLabel,
		corev1.LabelInstanceTypeStable,
		corev1.LabelInstanceType,
	} {
		if val := strings.TrimSpace(labels[key]); val != "" {
			return val
		}
	}
	return "unknown"
}

func countNodes(nodeList *corev1.NodeList) (map[string]int, map[string]int) {
	totalNodesPerPool := make(map[string]int)
	healthyNodesPerPool := make(map[string]int)

	for _, node := range nodeList.Items {
		nodepool := inspectNodeGroup(node.Labels)
		totalNodesPerPool[nodepool]++

		isReady := false
		for _, cond := range node.Status.Conditions {
			if cond.Type == corev1.NodeReady && cond.Status == corev1.ConditionTrue {
				isReady = true
				break
			}
		}
		if isReady {
			healthyNodesPerPool[nodepool]++
		}
	}
	return totalNodesPerPool, healthyNodesPerPool
}

func (c *Client) logWorkloadList(w io.Writer, filterStatus, filterWorkload, namespace string) {
	desc := fmt.Sprintf("Kubectl: List Jobs with filter-by-status=%s", filterStatus)
	if filterWorkload != "" {
		desc += fmt.Sprintf(" with filter-by-job=%s", filterWorkload)
	}

	_, _ = fmt.Fprintf(w, "Description: %s\n", desc)

	args := []string{"get", "workloads"}
	if namespace != "" {
		args = append(args, "-n", namespace)
	} else {
		args = append(args, "-A")
	}
	args = append(args, "-o", "json", KubectlReadTimeout)
	res := c.Kubectl(args...)
	if res.ExitCode != 0 {
		errStr := fmt.Sprintf("Error listing workloads (%d):\n%s\n", res.ExitCode, res.Stderr)
		_, _ = fmt.Fprint(w, errStr)
		_, _ = fmt.Fprintf(w, "\n%s\n\n", InspectSpacer)
		return
	}

	var wlList kueueWorkloadList
	if err := json.Unmarshal([]byte(res.Stdout), &wlList); err != nil {
		errStr := fmt.Sprintf("Error parsing workloads JSON: %v\n", err)
		_, _ = fmt.Fprint(w, errStr)
		_, _ = fmt.Fprintf(w, "\n%s\n\n", InspectSpacer)
		return
	}

	filtered := filterWorkloads(wlList.Items, filterStatus, filterWorkload)
	renderWorkloadsTable(w, filtered)
}

func filterWorkloads(items []kueueWorkload, filterStatus, filterWorkload string) []kueueWorkload {
	var filtered []kueueWorkload
	for _, wl := range items {
		// Filter by workload name
		if filterWorkload != "" {
			jobsetName := wl.Metadata.Name
			if len(wl.Metadata.OwnerReferences) > 0 {
				jobsetName = wl.Metadata.OwnerReferences[0].Name
			}
			if !strings.Contains(jobsetName, filterWorkload) {
				continue
			}
		}

		// Filter by status
		if filterStatus == "QUEUED" && !isWorkloadQueued(wl) {
			continue
		}
		if filterStatus == "RUNNING" && !isWorkloadRunning(wl) {
			continue
		}

		filtered = append(filtered, wl)
	}
	return filtered
}

func getWorkloadStats(wl kueueWorkload) (int, string) {
	running := 0
	if wl.Status.Admission != nil && len(wl.Status.Admission.PodSetAssignments) > 0 {
		running = wl.Status.Admission.PodSetAssignments[len(wl.Status.Admission.PodSetAssignments)-1].Count
	}
	status := ""
	if len(wl.Status.Conditions) > 0 {
		status = wl.Status.Conditions[len(wl.Status.Conditions)-1].Type
	}
	return running, status
}

func isWorkloadQueued(wl kueueWorkload) bool {
	running, status := getWorkloadStats(wl)
	statusMatch := strings.Contains(status, "Admitted") || strings.Contains(status, "Evicted") || strings.Contains(status, "QuotaReserved")
	return statusMatch && running == 0
}

func isWorkloadRunning(wl kueueWorkload) bool {
	running, status := getWorkloadStats(wl)
	statusMatch := strings.Contains(status, "Admitted") || strings.Contains(status, "Evicted")
	return statusMatch && running > 0
}

func renderWorkloadsTable(w io.Writer, filtered []kueueWorkload) {
	var sb strings.Builder
	sb.WriteString("Output:\n")

	tw := tabwriter.NewWriter(&sb, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "Jobset Name\tCreated Time\tPriority\tTPU VMs Needed\tTPU VMs Running/Ran\tTPU VMs Done\tStatus\tStatus Message\tStatus Time")

	for _, wl := range filtered {
		jobsetName := wl.Metadata.Name
		if len(wl.Metadata.OwnerReferences) > 0 {
			jobsetName = wl.Metadata.OwnerReferences[0].Name
		}

		createdTime := wl.Metadata.CreationTimestamp
		priority := wl.Spec.PriorityClassName
		if priority == "" {
			priority = "<none>"
		}

		needed := 0
		if len(wl.Spec.PodSets) > 0 {
			needed = wl.Spec.PodSets[0].Count
		}

		running := 0
		if wl.Status.Admission != nil && len(wl.Status.Admission.PodSetAssignments) > 0 {
			running = wl.Status.Admission.PodSetAssignments[len(wl.Status.Admission.PodSetAssignments)-1].Count
		}

		done := 0
		if len(wl.Status.ReclaimablePods) > 0 {
			done = wl.Status.ReclaimablePods[0].Count
		}

		status := "<none>"
		msg := "<none>"
		statusTime := "<none>"
		if len(wl.Status.Conditions) > 0 {
			cond := wl.Status.Conditions[len(wl.Status.Conditions)-1]
			status = cond.Type
			msg = cond.Message
			statusTime = cond.LastTransitionTime
		}

		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%d\t%d\t%s\t%s\t%s\n",
			jobsetName, createdTime, priority, needed, running, done, status, msg, statusTime)
	}
	_ = tw.Flush()

	outStr := sb.String()
	_, _ = fmt.Fprint(w, outStr)
	_, _ = fmt.Fprintf(w, "\n%s\n\n", InspectSpacer)
}

func openPrivateOutputFile(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return nil, err
	}
	info, statErr := file.Stat()
	if statErr != nil {
		_ = file.Close()
		return nil, statErr
	}
	if info.Mode().IsRegular() && info.Mode().Perm() != 0600 {
		var chmodErr error
		if runtime.GOOS == "windows" {
			chmodErr = os.Chmod(path, 0600)
		} else {
			chmodErr = file.Chmod(0600)
		}
		if chmodErr != nil {
			_ = file.Close()
			return nil, chmodErr
		}
	}
	return file, nil
}

func writePrivateOutputFile(path string, data []byte) error {
	file, err := openPrivateOutputFile(path)
	if err != nil {
		return err
	}
	_, writeErr := file.Write(data)
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	return closeErr
}

func OpenInspectOutput(opts orchestrator.InspectOptions, defaultSuffix string) (*os.File, io.Writer, string, error) {
	var (
		file     *os.File
		filePath string
		err      error
	)
	if opts.OutputPath != "" {
		filePath = opts.OutputPath
		file, err = openPrivateOutputFile(filePath)
		if err != nil {
			return nil, nil, "", fmt.Errorf("failed to create log file %s: %w", filePath, err)
		}
	} else {
		file, filePath, err = createDefaultInspectFile(opts.ClusterName, defaultSuffix)
		if err != nil {
			return nil, nil, "", err
		}
	}
	var outputTarget io.Writer = file
	if opts.Show {
		outputTarget = io.MultiWriter(file, os.Stdout)
	}
	return file, outputTarget, filePath, nil
}

var inspectFileSegmentSanitizer = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)

func sanitizeInspectFileSegment(clusterName string) string {
	seg := inspectFileSegmentSanitizer.ReplaceAllString(strings.TrimSpace(clusterName), "-")
	seg = strings.Trim(seg, "-._")
	if seg == "" {
		return "cluster"
	}
	return seg
}

func createDefaultInspectFile(clusterName, defaultSuffix string) (*os.File, string, error) {
	clusterSegment := sanitizeInspectFileSegment(clusterName)
	timestamp := time.Now().UTC().Format("20060102-150405")
	fileName := fmt.Sprintf("gcluster-inspect-%s-%s%s", clusterSegment, timestamp, defaultSuffix)

	cwdPath := filepath.Join(".", fileName)
	file, cwdErr := openPrivateOutputFile(cwdPath)
	if cwdErr == nil {
		return file, cwdPath, nil
	}
	return createFallbackInspectFile(clusterSegment, timestamp, defaultSuffix, fileName, cwdPath, cwdErr)
}

func createFallbackInspectFile(clusterSegment, timestamp, defaultSuffix, fileName, cwdPath string, cwdErr error) (*os.File, string, error) {
	if homeDir, err := os.UserHomeDir(); err == nil && strings.TrimSpace(homeDir) != "" {
		logsDir := filepath.Join(homeDir, ".gcluster", "logs")
		if mkErr := os.MkdirAll(logsDir, 0750); mkErr == nil {
			homePath := filepath.Join(logsDir, fileName)
			if file, createErr := openPrivateOutputFile(homePath); createErr == nil {
				logging.Warn("Unable to create inspect log file %s (%v); writing to %s instead.", cwdPath, cwdErr, homePath)
				return file, homePath, nil
			}
		}
	}
	tmpPattern := fmt.Sprintf("gcluster-inspect-%s-%s-*%s", clusterSegment, timestamp, defaultSuffix)
	file, tmpErr := os.CreateTemp(os.TempDir(), tmpPattern)
	if tmpErr == nil {
		logging.Warn("Unable to create inspect log file %s (%v); writing to %s instead.", cwdPath, cwdErr, file.Name())
		return file, file.Name(), nil
	}
	return nil, "", fmt.Errorf("failed to create log file %s (and fallback locations ~/.gcluster/logs and %s: %v): %w", cwdPath, os.TempDir(), tmpErr, cwdErr)
}

// verifyClusterReachable probes c.KubeContext and returns an error for auth or connectivity failures.
func (c *Client) verifyClusterReachable() error {
	outcome, stderr := c.ProbeContext(c.KubeContext)
	detail := FirstLine(stderr)
	switch outcome {
	case ProbeOK, ProbeForbidden:
		return nil
	case ProbeAuth:
		return fmt.Errorf("authentication to Kubernetes context %q failed: %s; refresh or update your kubeconfig credentials", c.KubeContext, detail)
	case ProbeConnectivity:
		return fmt.Errorf("kubeconfig context %q is unreachable: %s; verify cluster connectivity and kubeconfig server and CA settings", c.KubeContext, detail)
	case ProbeUnknown:
		if detail != "" {
			logging.Warn("Could not verify Kubernetes context %q (%s). Proceeding with inspection.", c.KubeContext, detail)
		} else {
			logging.Warn("Could not verify Kubernetes context %q. Proceeding with inspection.", c.KubeContext)
		}
		return nil
	default:
		return fmt.Errorf("cannot verify Kubernetes context %q: %s", c.KubeContext, detail)
	}
}
