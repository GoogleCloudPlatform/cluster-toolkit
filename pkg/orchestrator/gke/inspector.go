// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package gke

import (
	"encoding/json"
	"errors"
	"fmt"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/k8s"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	corev1 "k8s.io/api/core/v1"
)

const spacer = "========================================================"

type inspectWriter struct {
	writer io.Writer
	orc    *GKEOrchestrator
}

// runAndLog pins kubectl to the chosen context before logging so the report shows the command that ran.
func (w *inspectWriter) runAndLog(description string, command string, args ...string) {
	_, _ = w.runAndLogResult(description, command, args...)
}

func (w *inspectWriter) runAndLogResult(description string, command string, args ...string) (int, string) {
	if command == "kubectl" {
		args = orchestrator.WithContext(w.orc.client.KubeContext, args)
	}
	outputStr := fmt.Sprintf("Description: %s\nCommand: %s %v\n", description, command, args)
	_, _ = fmt.Fprint(w.writer, outputStr)

	res := w.orc.client.Executor.ExecuteCommand(command, args...)
	if res.ExitCode != 0 {
		errStr := fmt.Sprintf("Error (%d):\n%s\n", res.ExitCode, res.Stderr)
		_, _ = fmt.Fprint(w.writer, errStr)
	} else {
		outStr := fmt.Sprintf("Output:\n%s\n", res.Stdout)
		_, _ = fmt.Fprint(w.writer, outStr)
	}
	divider := fmt.Sprintf("\n%s\n\n", spacer)
	_, _ = fmt.Fprint(w.writer, divider)
	return res.ExitCode, res.Stderr
}

// InspectCluster runs diagnostic checks on the cluster and writes them to a log file.
// With opts.Filter == "pathways-sps" it writes only the SPS instance summary for opts.WorkloadName.
func (g *GKEOrchestrator) InspectCluster(opts orchestrator.InspectOptions) error {
	g.client.Namespace = opts.GKENamespace
	if strings.TrimSpace(opts.ProjectID) == "" {
		opts.ProjectID = strings.TrimSpace(g.projectID)
	}
	isGKE := g.isGKE(opts.ProjectID)

	// 1. Setup Kubectl (Critical, fail fast)
	if err := g.prepareInspectKubectl(opts, isGKE); err != nil {
		return err
	}

	// Resolve namespace context
	targetNamespace, err := g.client.CurrentNamespace(opts.ClusterName, opts.ClusterLocation, opts.ProjectID)
	if err != nil {
		return err
	}

	if opts.Filter == "pathways-sps" {
		return g.inspectSPSInstanceToLog(opts, targetNamespace)
	}

	// 2. Create log file (Critical, fail fast)
	file, outputTarget, filePath, err := openInspectOutput(opts, ".log")
	if err != nil {
		return err
	}
	defer func() {
		_ = file.Close()
	}()

	// Initial header in log
	_, _ = fmt.Fprintf(outputTarget, "==================\nGCLUSTER INSPECT OUTPUT:\n==================\n\n")
	hasJobSet := g.hasJobSetInstalled()
	if hasJobSet {
		g.logSPSSummaryIfInstance(outputTarget, opts.WorkloadName, targetNamespace)
	}

	writer := &inspectWriter{
		writer: outputTarget,
		orc:    g,
	}

	hasKueue := g.hasKueueInstalled()

	if isGKE {
		g.logGKEInfrastructure(writer, opts, targetNamespace)
	}

	// --- 3. Node Status ---
	writer.runAndLog("Kubectl: All Nodes", "kubectl", "get", "nodes", "-o", "wide")
	g.logNodeCounts(outputTarget)

	// --- 4. Kueue & JobSet Resources ---
	if hasKueue {
		g.logKueueResources(writer)
	}
	if hasJobSet {
		writer.runAndLog("JobSet: Deployment Details", "kubectl", "describe", "Deployment", "jobset-controller-manager", "-n", "jobset-system")
		writer.runAndLog("JobSet: JobSet Controller Manager Logs (tail 100)", "kubectl", "logs", "deployment/jobset-controller-manager", "-n", "jobset-system", "-c", "manager", "--tail=100")
	}

	// --- 5. Slice Controller (Dynamic Slicing) ---
	if hasKueue {
		g.logSliceControllerResources(writer)
	}
	if g.hasTPUSliceAPI() {
		writer.runAndLog("TPU Slices: All Slices", "kubectl", "get", k8s.TPUSliceResource, "-o", "wide")
	}

	// --- 6. Workloads ---
	g.logClusterWorkloads(writer, hasKueue, hasJobSet, targetNamespace)
	g.inspectWorkload(writer, opts.WorkloadName, targetNamespace, hasKueue, hasJobSet)

	// --- 7. Console Links ---
	if isGKE {
		logConsoleLinks(outputTarget, opts, targetNamespace)
	}

	logging.Info("Cluster inspection report saved to %s", filePath)
	return nil
}

func (g *GKEOrchestrator) prepareInspectKubectl(opts orchestrator.InspectOptions, isGKE bool) error {
	if isGKE {
		if err := g.configureKubectl(opts.ClusterName, opts.ClusterLocation, opts.ProjectID); err != nil {
			return fmt.Errorf("failed to configure kubectl: %w", err)
		}
		return nil
	}
	if err := g.configureK8sKubectl(opts.ClusterName); err != nil {
		return fmt.Errorf("failed to configure kubectl: %w", err)
	}
	return g.verifyK8sClusterReachable()
}

// hasKueueInstalled checks the non-privileged /apis/kueue.x-k8s.io discovery endpoint.
// Unexpected errors fail open so Kueue diagnostics are not silently hidden from RBAC-restricted users.
func (g *GKEOrchestrator) hasKueueInstalled() bool {
	if !g.client.KueueEnabled() {
		return false
	}
	present, err := g.HasAPIGroupVersion("kueue.x-k8s.io")
	if err != nil {
		return true
	}
	return present
}

// hasJobSetInstalled checks the non-privileged /apis/jobset.x-k8s.io discovery endpoint when JobSet is not disabled.
// Unexpected errors fail open so JobSet diagnostics are not silently hidden from RBAC-restricted users.
func (g *GKEOrchestrator) hasJobSetInstalled() bool {
	if !g.client.JobSetEnabled() {
		return false
	}
	present, err := g.HasAPIGroupVersion("jobset.x-k8s.io")
	if err != nil {
		return true
	}
	return present
}

func (g *GKEOrchestrator) logGKEInfrastructure(writer *inspectWriter, opts orchestrator.InspectOptions, targetNamespace string) {
	// --- 1. Local Setup ---
	writer.runAndLog("Local Setup: gcloud version", "gcloud", "version")
	writer.runAndLog("Local Setup: Active gcloud configuration", "gcloud", "config", "list")

	// --- 2. GKE Infrastructure ---
	writer.runAndLog("GKE: Cluster Details", "gcloud", "container", "clusters", "describe", opts.ClusterName, "--location", opts.ClusterLocation, "--project", opts.ProjectID, "--format=yaml")
	writer.runAndLog("GKE: Node Pool Details", "gcloud", "container", "node-pools", "list", "--cluster", opts.ClusterName, "--location", opts.ClusterLocation, "--project", opts.ProjectID)

	// ConfigMaps (graceful handle if not present)
	metadataCM := fmt.Sprintf("%s-metadata", opts.ClusterName)
	resourcesCM := fmt.Sprintf("%s-resources", opts.ClusterName)
	writer.runAndLog("GKE: Cluster Metadata ConfigMap Details", "kubectl", "get", "configmap", metadataCM, "-n", targetNamespace, "-o", "yaml")
	writer.runAndLog("GKE: Cluster Resources ConfigMap Details", "kubectl", "get", "configmap", resourcesCM, "-n", targetNamespace, "-o", "yaml")
}

func (g *GKEOrchestrator) logKueueResources(writer *inspectWriter) {
	writer.runAndLog("Kueue: ClusterQueue Details", "kubectl", "describe", "ClusterQueue")
	writer.runAndLog("Kueue: LocalQueue Details", "kubectl", "describe", "LocalQueue", "-A")
	writer.runAndLog("Kueue: ResourceFlavor Details", "kubectl", "describe", "ResourceFlavor")
	writer.runAndLog("Kueue: Kueue Deployment Details", "kubectl", "describe", "Deployment", kueueControllerDeployment, "-n", kueueNamespace)
	writer.runAndLog("Kueue: Kueue Controller Manager Logs (tail 100)", "kubectl", "logs", "deployment/"+kueueControllerDeployment, "-n", kueueNamespace, "-c", "manager", "--tail=100")
}

func (g *GKEOrchestrator) logSliceControllerResources(writer *inspectWriter) {
	cResult := g.client.Kubectl("get", "crd", "topologies.kueue.x-k8s.io", k8s.KubectlReadTimeout)
	if cResult.ExitCode == 0 {
		writer.runAndLog("Slice Controller: Deployment Details", "kubectl", "describe", "deployment", "slice-controller-controller-manager", "-n", "slice-controller-system")
		writer.runAndLog("Slice Controller: Logs (tail 100)", "kubectl", "logs", "deployment/slice-controller-controller-manager", "-n", "slice-controller-system", "-c", "manager", "--tail=100")
	}
}

func (g *GKEOrchestrator) logClusterWorkloads(writer *inspectWriter, hasKueue, hasJobSet bool, targetNamespace string) {
	if hasKueue {
		g.logWorkloadList(writer.writer, "EVERYTHING", "", targetNamespace)
		g.logWorkloadList(writer.writer, "QUEUED", "", targetNamespace)
		g.logWorkloadList(writer.writer, "RUNNING", "", targetNamespace)
	}
	nsArgs := []string{"-A"}
	if targetNamespace != "" {
		nsArgs = []string{"-n", targetNamespace}
	}
	if hasJobSet {
		writer.runAndLog("JobSet: All JobSets", "kubectl", append(append([]string{"get", "jobsets"}, nsArgs...), "-o", "wide")...)
	}
	writer.runAndLog("Batch Jobs: gcluster Workloads", "kubectl", append(append([]string{"get", "jobs", "-l", k8s.WorkloadLabel + ",!jobset.sigs.k8s.io/jobset-name"}, nsArgs...), "-o", "wide")...)
}

func (g *GKEOrchestrator) inspectWorkload(writer *inspectWriter, workloadName, workloadNamespace string, hasKueue, hasJobSet bool) {
	if workloadName == "" {
		return
	}
	if hasKueue {
		g.logWorkloadList(writer.writer, "EVERYTHING", workloadName, workloadNamespace)
	}

	isBatchJob := g.describeWorkloadResource(writer, workloadName, workloadNamespace, hasJobSet)
	if hasKueue {
		g.inspectKueueWorkload(writer, workloadName, workloadNamespace, isBatchJob)
	}
	g.inspectWorkloadSlices(writer, workloadName, workloadNamespace, isBatchJob)

	podSelector := k8s.WorkloadPodSelector(workloadName, isBatchJob)
	writer.runAndLog(fmt.Sprintf("Pods: Status for %s", workloadName), "kubectl", "get", "pods", "-l", podSelector, "-n", workloadNamespace, "-o", "wide")
	writer.runAndLog(fmt.Sprintf("Pods: Config and Events for %s", workloadName), "kubectl", "describe", "pods", "-l", podSelector, "-n", workloadNamespace)
}

// inspectWorkloadSlices logs Slice CR readiness, details, and events into an inspect report.
func (g *GKEOrchestrator) inspectWorkloadSlices(writer *inspectWriter, workloadName, workloadNamespace string, isBatchJob bool) {
	if !g.hasTPUSliceAPI() || strings.TrimSpace(workloadName) == "" {
		return
	}
	sliceList, staticNames := g.client.FetchWorkloadSlices(workloadNamespace, workloadName, isBatchJob)
	if len(staticNames) > 0 {
		args := append([]string{"describe", k8s.TPUSliceResource, "--"}, staticNames...)
		writer.runAndLog(fmt.Sprintf("TPU Slice: Static slice(s) %s for %s", strings.Join(staticNames, ", "), workloadName), "kubectl", args...)
	} else if names := k8s.ValidSliceNames(sliceList); len(names) > 0 {
		getArgs := append([]string{"get", k8s.TPUSliceResource, "-o", "wide", "--"}, names...)
		writer.runAndLog(fmt.Sprintf("TPU Slices: Provisioned slices for %s", workloadName), "kubectl", getArgs...)
		descArgs := append([]string{"describe", k8s.TPUSliceResource, "--"}, names...)
		writer.runAndLog(fmt.Sprintf("TPU Slices: Details for %s", workloadName), "kubectl", descArgs...)
	}
	if len(sliceList) == 0 {
		return
	}
	summary := k8s.FormatSliceReadiness(sliceList)
	events := g.client.FetchSliceEvents(sliceList)
	_, _ = fmt.Fprintf(writer.writer, "Description: TPU Slice Readiness Summary for %s\nOutput:\n%s\n", workloadName, summary)
	if events != "" {
		_, _ = fmt.Fprintf(writer.writer, "\nSlice Events:\n%s\n", events)
	}
	_, _ = fmt.Fprintf(writer.writer, "\n%s\n\n", spacer)
}

func (g *GKEOrchestrator) describeWorkloadResource(writer *inspectWriter, workloadName, workloadNamespace string, hasJobSet bool) bool {
	isBatchJob := !hasJobSet
	checkBatchJob := !hasJobSet
	if hasJobSet {
		exitCode, stderr := writer.runAndLogResult(fmt.Sprintf("JobSet: Config for %s", workloadName), "kubectl", "describe", "jobsets", workloadName, "-n", workloadNamespace)
		descErr := errors.New(stderr)
		checkBatchJob = exitCode != 0 && exitCode != -1 && (k8s.IsNotFoundOrNoMatchError(descErr) || k8s.IsForbiddenError(descErr))
	}
	if !checkBatchJob {
		return isBatchJob
	}
	_, err := g.getBatchJobInfo(workloadNamespace, workloadName)
	if err == nil || !hasJobSet {
		isBatchJob = true
		writer.runAndLog(fmt.Sprintf("Job: Config for %s", workloadName), "kubectl", "describe", "job", workloadName, "-n", workloadNamespace)
		if err == nil {
			writer.runAndLog(fmt.Sprintf("Service: Config for %s", workloadName), "kubectl", "describe", "service", workloadName, "-n", workloadNamespace)
		}
	}
	return isBatchJob
}

func (g *GKEOrchestrator) inspectKueueWorkload(writer *inspectWriter, workloadName, workloadNamespace string, isBatchJob bool) {
	targetWorkload := fmt.Sprintf("jobset-%s", workloadName)
	if isBatchJob {
		targetWorkload = fmt.Sprintf("job-%s", workloadName)
	}
	if g.client.UsableKubeClient() != nil {
		if tw, err := g.findTargetWorkloadForKind(workloadNamespace, workloadName, 2*time.Second, isBatchJob); err == nil {
			targetWorkload = tw
		}
	}
	writer.runAndLog(fmt.Sprintf("Kueue: Workload config for %s", workloadName), "kubectl", "describe", "workloads", targetWorkload, "-n", workloadNamespace)
}

func (g *GKEOrchestrator) logNodeCounts(w io.Writer) {
	desc := "Kubectl: Node count analysis"
	_, _ = fmt.Fprintf(w, "Description: %s\n", desc)

	nodeList, err := g.fetchNodeList()
	if err != nil {
		errStr := fmt.Sprintf("Error fetching nodes for analysis: %v\n", err)
		_, _ = fmt.Fprint(w, errStr)
		_, _ = fmt.Fprintf(w, "\n%s\n\n", spacer)
		return
	}

	totalNodesPerPool, healthyNodesPerPool := countNodes(nodeList)

	// Sort keys for deterministic output
	var pools []string
	for k := range totalNodesPerPool {
		pools = append(pools, k)
	}
	sort.Strings(pools)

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
	_, _ = fmt.Fprintf(w, "\n%s\n\n", spacer)
}

func (g *GKEOrchestrator) fetchNodeList() (*corev1.NodeList, error) {
	res := g.client.Kubectl("get", "nodes", "-o", "json", k8s.KubectlReadTimeout)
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
		nodePoolLabel,
		"node.kubernetes.io/instance-type",
		"beta.kubernetes.io/instance-type",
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

func logConsoleLinks(w io.Writer, opts orchestrator.InspectOptions, workloadNamespace string) {
	desc := "Cloud Console Links"
	_, _ = fmt.Fprintf(w, "Description: %s\n", desc)

	links := []struct {
		desc string
		url  string
	}{
		{
			desc: "Cloud Console for GKE Cluster",
			url:  fmt.Sprintf("https://console.cloud.google.com/kubernetes/clusters/details/%s/%s/details?project=%s", opts.ClusterLocation, opts.ClusterName, opts.ProjectID),
		},
		{
			desc: "Cloud Console for GKE Workloads Overview",
			url:  fmt.Sprintf("https://console.cloud.google.com/kubernetes/workload/overview?project=%s&pageState=((gke%%2F%s%%2F%s))", opts.ProjectID, opts.ClusterLocation, opts.ClusterName),
		},
		{
			desc: "Cloud Console for IAM Permissions",
			url:  fmt.Sprintf("https://console.cloud.google.com/iam-admin/iam?project=%s", opts.ProjectID),
		},
		{
			desc: "Cloud Console for Quotas",
			url:  fmt.Sprintf("https://console.cloud.google.com/iam-admin/quotas?project=%s", opts.ProjectID),
		},
	}

	if opts.WorkloadName != "" {
		workloadLink := struct {
			desc string
			url  string
		}{
			desc: fmt.Sprintf("Cloud Console for workload %s", opts.WorkloadName),
			url:  fmt.Sprintf("https://console.cloud.google.com/kubernetes/workload/details/%s/%s/%s/%s?project=%s", opts.ClusterLocation, opts.ClusterName, workloadNamespace, opts.WorkloadName, opts.ProjectID),
		}
		links = append(links, workloadLink)
	}

	outputStr := "Output:\n"
	for _, l := range links {
		outputStr += fmt.Sprintf("Link Description: %s\nLink: %s\n\n", l.desc, l.url)
	}

	_, _ = fmt.Fprint(w, outputStr)
	_, _ = fmt.Fprintf(w, "\n%s\n\n", spacer)
}

func (g *GKEOrchestrator) logWorkloadList(w io.Writer, filterStatus string, filterWorkload string, namespace string) {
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
	args = append(args, "-o", "json", k8s.KubectlReadTimeout)
	res := g.client.Kubectl(args...)
	if res.ExitCode != 0 {
		errStr := fmt.Sprintf("Error listing workloads (%d):\n%s\n", res.ExitCode, res.Stderr)
		_, _ = fmt.Fprint(w, errStr)
		_, _ = fmt.Fprintf(w, "\n%s\n\n", spacer)
		return
	}

	var wlList kueueWorkloadList
	if err := json.Unmarshal([]byte(res.Stdout), &wlList); err != nil {
		errStr := fmt.Sprintf("Error parsing workloads JSON: %v\n", err)
		_, _ = fmt.Fprint(w, errStr)
		_, _ = fmt.Fprintf(w, "\n%s\n\n", spacer)
		return
	}

	filtered := filterWorkloads(wlList.Items, filterStatus, filterWorkload)
	renderWorkloadsTable(w, filtered)
}

func filterWorkloads(items []kueueWorkload, filterStatus string, filterWorkload string) []kueueWorkload {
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
	fmt.Fprintln(tw, "Jobset Name\tCreated Time\tPriority\tTPU VMs Needed\tTPU VMs Running/Ran\tTPU VMs Done\tStatus\tStatus Message\tStatus Time")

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

		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%d\t%d\t%s\t%s\t%s\n",
			jobsetName, createdTime, priority, needed, running, done, status, msg, statusTime)
	}
	_ = tw.Flush()

	outStr := sb.String()
	_, _ = fmt.Fprint(w, outStr)
	_, _ = fmt.Fprintf(w, "\n%s\n\n", spacer)
}

var (
	spsReadySlicesRe = regexp.MustCompile(`(\d+)/(\d+) Pathways Slices Now Ready`)
	jaxVersionRe     = regexp.MustCompile(`(?i)jax[-_]?v?(\d+\.\d+(?:\.\d+)?)`)
	pythonVersionRe  = regexp.MustCompile(`(?i)(?:python|py)[-_]?(3\.\d+)`)
)

const spsSidecarVersionScript = "import jax, jaxlib, sys; print(f'{sys.version_info.major}.{sys.version_info.minor},{jax.__version__},{jaxlib.__version__}')"

func openInspectOutput(opts orchestrator.InspectOptions, defaultSuffix string) (*os.File, io.Writer, string, error) {
	var (
		file     *os.File
		filePath string
		err      error
	)
	if opts.OutputPath != "" {
		filePath = opts.OutputPath
		file, err = os.Create(filePath)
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
	file, cwdErr := os.Create(cwdPath)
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
			if file, createErr := os.OpenFile(homePath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600); createErr == nil {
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

func (g *GKEOrchestrator) inspectSPSInstanceToLog(opts orchestrator.InspectOptions, targetNamespace string) error {
	summary, err := g.inspectSPSInstance(opts.WorkloadName, targetNamespace)
	if err != nil {
		return err
	}
	file, outputTarget, filePath, err := openInspectOutput(opts, "-sps.log")
	if err != nil {
		return err
	}
	defer func() {
		_ = file.Close()
	}()
	_, _ = fmt.Fprint(outputTarget, formatSPSSummary(summary))
	logging.Info("Cluster inspection report saved to %s", filePath)
	return nil
}

// inspectSPSInstance reads the JobSet name in namespace ns and summarizes it as an SPS instance.
// It works for instances deployed with --pathways-deploy-sps and with the SPS deploy script.
func (g *GKEOrchestrator) inspectSPSInstance(name, ns string) (spsInstanceSummary, error) {
	res := g.client.Kubectl("get", "jobset", name, "-n", ns, "-o", "json", k8s.KubectlReadTimeout)
	if res.ExitCode != 0 {
		return spsInstanceSummary{}, fmt.Errorf("failed to read JobSet %q in namespace %q: %s", name, ns, strings.TrimSpace(res.Stderr))
	}
	summary, err := parseSPSInstance(name, ns, []byte(res.Stdout))
	if err != nil {
		return spsInstanceSummary{}, err
	}
	if summary.Status == "Running" {
		logs := g.client.Kubectl("logs", "-n", ns, "-l", "jobset.sigs.k8s.io/jobset-name="+name+",jobset.sigs.k8s.io/replicatedjob-name=pathways-head",
			"-c", "pathways-rm", "--tail=-1", k8s.KubectlReadTimeout)
		if logs.ExitCode == 0 {
			if ready := lastReadySlices(logs.Stdout); ready != "" {
				summary.ReadySlices = ready
			}
		}
		g.probeSPSSidecarVersions(name, ns, &summary)
	}
	return summary, nil
}

// probeSPSSidecarVersions queries a running worker's sidecar container for its installed
// Python, JAX, and jaxlib versions (as pathwaysutils get_sidecar_versions does), falling back
// to the image-tag versions when no worker pod is running or pods/exec is not permitted.
func (g *GKEOrchestrator) probeSPSSidecarVersions(name, ns string, s *spsInstanceSummary) {
	if s.SidecarImage == "" {
		return
	}
	pods := g.client.Kubectl("get", "pods", "-n", ns,
		"-l", "jobset.sigs.k8s.io/jobset-name="+name+",jobset.sigs.k8s.io/replicatedjob-name!=pathways-head",
		"--field-selector=status.phase=Running",
		"-o", "jsonpath={.items[*].metadata.name}",
		k8s.KubectlReadTimeout)
	if pods.ExitCode != 0 {
		return
	}
	workerPods := strings.Fields(pods.Stdout)
	for _, pod := range workerPods[:min(len(workerPods), 3)] {
		res := g.client.KubectlWithTimeout(10*time.Second, "exec", "-n", ns, "pod/"+pod, "-c", s.SidecarName, "--", "python3", "-c", spsSidecarVersionScript)
		if res.ExitCode == 0 && applyProbedVersions(res.Stdout, s) {
			return
		}
	}
}

func applyProbedVersions(stdout string, s *spsInstanceSummary) bool {
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	parts := strings.Split(strings.TrimSpace(lines[len(lines)-1]), ",")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" {
		return false
	}
	s.SidecarPython = strings.TrimSpace(parts[0])
	jax := strings.TrimSpace(parts[1])
	if jaxlib := strings.TrimSpace(parts[2]); jaxlib != "" {
		jax = fmt.Sprintf("%s (jaxlib %s)", jax, jaxlib)
	}
	s.SidecarJAX = jax
	return true
}

// logSPSSummaryIfInstance adds the SPS summary to the top of the full inspect report when name is an SPS instance.
func (g *GKEOrchestrator) logSPSSummaryIfInstance(w io.Writer, name, ns string) {
	if name == "" {
		return
	}
	summary, err := g.inspectSPSInstance(name, ns)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintf(w, "SPS instance summary:\n%s\n%s\n\n", formatSPSSummary(summary), spacer)
}

func parseSPSInstance(name, ns string, data []byte) (spsInstanceSummary, error) {
	var js spsJobSetView
	if err := json.Unmarshal(data, &js); err != nil {
		return spsInstanceSummary{}, fmt.Errorf("failed to parse JobSet %q: %w", name, err)
	}
	summary := spsInstanceSummary{Name: name, Namespace: ns}
	var head, worker *spsPodSpecView
	var workerReplicas int
	for i := range js.Spec.ReplicatedJobs {
		rj := &js.Spec.ReplicatedJobs[i]
		switch rj.Name {
		case "pathways-head":
			head = &rj.Template.Spec.Template.Spec
		case "worker", "pathways-worker":
			worker = &rj.Template.Spec.Template.Spec
			workerReplicas = rj.Replicas
		}
	}
	if head == nil || worker == nil {
		return spsInstanceSummary{}, fmt.Errorf("JobSet %q is not an SPS instance: it needs a pathways-head job and a worker job", name)
	}
	if err := parseSPSHead(name, head, &summary); err != nil {
		return spsInstanceSummary{}, err
	}
	parseSPSWorker(worker, workerReplicas, &summary)
	summary.Status = spsInstanceStatus(&js)
	if summary.Status == "Running" {
		summary.ReadySlices = statusReadySlices(&js, summary.InstanceCount)
	}
	return summary, nil
}

func parseSPSWorker(worker *spsPodSpecView, replicas int, summary *spsInstanceSummary) {
	if summary.InstanceCount == 0 && replicas > 0 {
		summary.InstanceCount = replicas
	}
	for _, c := range append(append([]spsContainerView{}, worker.InitContainers...), worker.Containers...) {
		switch c.Name {
		case "pathways-worker":
			if c.Image != "" {
				summary.ServerImage = c.Image
			}
		case "colocated-python-sidecar", "external-sidecar":
			summary.SidecarImage = c.Image
			summary.SidecarName = c.Name
			summary.SidecarPython, summary.SidecarJAX = imageVersions(c.Image)
		}
	}
}

func statusReadySlices(js *spsJobSetView, instanceCount int) string {
	if instanceCount <= 0 {
		return ""
	}
	for _, rj := range js.Status.ReplicatedJobsStatus {
		if (rj.Name == "worker" || rj.Name == "pathways-worker") && rj.Ready > 0 {
			return fmt.Sprintf("%d/%d", rj.Ready, instanceCount)
		}
	}
	return ""
}

// parseSPSHead checks that pathways-head runs only the resource manager and reads the slice shape from it.
func parseSPSHead(name string, head *spsPodSpecView, summary *spsInstanceSummary) error {
	var rm spsContainerView
	var foundRM bool
	for _, c := range append(append([]spsContainerView{}, head.InitContainers...), head.Containers...) {
		switch {
		case c.Name == "pathways-rm":
			rm = c
			foundRM = true
		case c.Name == "pathways-proxy" || strings.HasPrefix(c.Name, "workload-container") || c.Name == "user-workload":
			return fmt.Errorf("JobSet %q is not an SPS instance: its pathways-head runs %s, so it is a regular or headless Pathways job", name, c.Name)
		}
	}
	if !foundRM {
		return fmt.Errorf("JobSet %q is not an SPS instance: its pathways-head does not run pathways-rm", name)
	}
	summary.ServerImage = rm.Image
	parseRMArgs(rm.Args, summary)
	return nil
}

func parseRMArgs(args []string, summary *spsInstanceSummary) {
	summary.InstanceType, summary.InstanceCount, _ = parsePathwaysRMArgs(args)
}

func parsePathwaysRMArgs(args []string) (instanceType string, instanceCount int, gcsLocation string) {
	for i := 0; i < len(args); i++ {
		key, value, ok := strings.Cut(args[i], "=")
		if !ok && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
			value = args[i+1]
			i++
		} else if !ok {
			continue
		}
		switch strings.TrimLeft(key, "-") {
		case "gcs_scratch_location":
			gcsLocation = value
		case "instance_type":
			instanceType = value
		case "instance_count":
			instanceCount, _ = strconv.Atoi(value)
		}
	}
	return instanceType, instanceCount, gcsLocation
}

func spsInstanceStatus(js *spsJobSetView) string {
	if js.Status.TerminalState != "" {
		return js.Status.TerminalState
	}
	for _, c := range js.Status.Conditions {
		if (c.Type == "Completed" || c.Type == "Failed") && c.Status == "True" {
			return c.Type
		}
		if c.Type == "Suspended" && c.Status == "True" {
			return "Suspended (waiting for Kueue admission)"
		}
	}
	if js.Spec.Suspend {
		return "Suspended (waiting for Kueue admission)"
	}
	for _, rj := range js.Status.ReplicatedJobsStatus {
		if rj.Name == "pathways-head" && rj.Ready > 0 {
			return "Running"
		}
	}
	return "Starting"
}

// lastReadySlices returns the most recent "N/M" from pathways-rm's "N/M Pathways Slices Now Ready" log line.
func lastReadySlices(logs string) string {
	matches := spsReadySlicesRe.FindAllStringSubmatch(logs, -1)
	if len(matches) == 0 {
		return ""
	}
	last := matches[len(matches)-1]
	return last[1] + "/" + last[2]
}

// imageVersions reads the Python and JAX versions from an image tag such as
// sidecar:20260831-maxtext-v0.2.4-jax0.11.1-pwutils. Missing versions are returned empty.
func imageVersions(image string) (python, jax string) {
	parsed, ok := k8s.ParseImageRef(image)
	if !ok || parsed.Tag == "" {
		return "", ""
	}
	tag := parsed.Tag
	if m := pythonVersionRe.FindStringSubmatch(tag); m != nil {
		python = m[1]
	}
	if m := jaxVersionRe.FindStringSubmatch(tag); m != nil {
		jax = m[1]
	}
	return python, jax
}

func formatSPSSummary(s spsInstanceSummary) string {
	var b strings.Builder
	tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	row := func(k, v string) { _, _ = fmt.Fprintf(tw, "%s:\t%s\n", k, v) }
	row("Name", fmt.Sprintf("%s (namespace: %s)", s.Name, s.Namespace))
	row("Status", s.Status)
	row("Endpoint", fmt.Sprintf(spsEndpointFormat, s.Name))
	ready := "readiness not logged yet"
	if s.ReadySlices != "" {
		ready = s.ReadySlices + " ready"
	}
	row("Slices", fmt.Sprintf("%d x %s (%s)", s.InstanceCount, s.InstanceType, ready))
	row("Server image", s.ServerImage)
	if s.SidecarImage == "" {
		row("Sidecar image", "none")
	} else {
		orUnknown := func(v string) string {
			if v == "" {
				return "unknown (not in image tag)"
			}
			return v
		}
		row("Sidecar image", s.SidecarImage)
		row("Sidecar Python", orUnknown(s.SidecarPython))
		row("Sidecar JAX", orUnknown(s.SidecarJAX))
	}
	_ = tw.Flush()
	return b.String()
}

func (g *GKEOrchestrator) verifyK8sClusterReachable() error {
	outcome, stderr := g.client.ProbeContext(g.client.KubeContext)
	detail := k8s.FirstLine(stderr)
	switch outcome {
	case k8s.ProbeOK, k8s.ProbeForbidden:
		return nil
	case k8s.ProbeAuth:
		return fmt.Errorf("authentication to Kubernetes context %q failed: %s; refresh or update your kubeconfig credentials", g.client.KubeContext, detail)
	case k8s.ProbeConnectivity:
		return fmt.Errorf("kubeconfig context %q is unreachable: %s; verify cluster connectivity and kubeconfig server and CA settings", g.client.KubeContext, detail)
	case k8s.ProbeUnknown:
		if detail != "" {
			logging.Warn("Could not verify Kubernetes context %q (%s). Proceeding with inspection.", g.client.KubeContext, detail)
		} else {
			logging.Warn("Could not verify Kubernetes context %q. Proceeding with inspection.", g.client.KubeContext)
		}
		return nil
	default:
		return fmt.Errorf("cannot verify Kubernetes context %q: %s", g.client.KubeContext, detail)
	}
}
