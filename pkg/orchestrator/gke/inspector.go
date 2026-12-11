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
	"fmt"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/k8s"
	"io"
	"regexp"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
)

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
	file, outputTarget, filePath, err := k8s.OpenInspectOutput(opts, ".log")
	if err != nil {
		return err
	}
	defer func() {
		_ = file.Close()
	}()

	// Initial header in log
	_, _ = fmt.Fprintf(outputTarget, "==================\nGCLUSTER INSPECT OUTPUT:\n==================\n\n")
	hasJobSet := g.client.HasJobSetInstalled()
	if hasJobSet {
		g.logSPSSummaryIfInstance(outputTarget, opts.WorkloadName, targetNamespace)
	}

	writer := g.client.NewInspectWriter(outputTarget)
	hasKueue := g.client.HasKueueInstalled()

	if isGKE {
		g.logGKEInfrastructure(writer, opts, targetNamespace)
	}

	g.client.WriteClusterDiagnostics(writer, opts, targetNamespace, hasKueue, hasJobSet, g.hasTPUSliceAPI())

	// --- Console Links ---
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
	return g.client.VerifyClusterReachable()
}

func (g *GKEOrchestrator) logGKEInfrastructure(writer *k8s.InspectWriter, opts orchestrator.InspectOptions, targetNamespace string) {
	// --- 1. Local Setup ---
	writer.RunAndLog("Local Setup: gcloud version", "gcloud", "version")
	writer.RunAndLog("Local Setup: Active gcloud configuration", "gcloud", "config", "list")

	// --- 2. GKE Infrastructure ---
	writer.RunAndLog("GKE: Cluster Details", "gcloud", "container", "clusters", "describe", opts.ClusterName, "--location", opts.ClusterLocation, "--project", opts.ProjectID, "--format=yaml")
	writer.RunAndLog("GKE: Node Pool Details", "gcloud", "container", "node-pools", "list", "--cluster", opts.ClusterName, "--location", opts.ClusterLocation, "--project", opts.ProjectID)

	// ConfigMaps (graceful handle if not present)
	metadataCM := fmt.Sprintf("%s-metadata", opts.ClusterName)
	resourcesCM := fmt.Sprintf("%s-resources", opts.ClusterName)
	writer.RunAndLog("GKE: Cluster Metadata ConfigMap Details", "kubectl", "get", "configmap", metadataCM, "-n", targetNamespace, "-o", "yaml")
	writer.RunAndLog("GKE: Cluster Resources ConfigMap Details", "kubectl", "get", "configmap", resourcesCM, "-n", targetNamespace, "-o", "yaml")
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
	_, _ = fmt.Fprintf(w, "\n%s\n\n", k8s.InspectSpacer)
}

var (
	spsReadySlicesRe = regexp.MustCompile(`(\d+)/(\d+) Pathways Slices Now Ready`)
	jaxVersionRe     = regexp.MustCompile(`(?i)jax[-_]?v?(\d+\.\d+(?:\.\d+)?)`)
	pythonVersionRe  = regexp.MustCompile(`(?i)(?:python|py)[-_]?(3\.\d+)`)
)

const spsSidecarVersionScript = "import jax, jaxlib, sys; print(f'{sys.version_info.major}.{sys.version_info.minor},{jax.__version__},{jaxlib.__version__}')"

func (g *GKEOrchestrator) inspectSPSInstanceToLog(opts orchestrator.InspectOptions, targetNamespace string) error {
	summary, err := g.inspectSPSInstance(opts.WorkloadName, targetNamespace)
	if err != nil {
		return err
	}
	file, outputTarget, filePath, err := k8s.OpenInspectOutput(opts, "-sps.log")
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
	_, _ = fmt.Fprintf(w, "SPS instance summary:\n%s\n%s\n\n", formatSPSSummary(summary), k8s.InspectSpacer)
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
