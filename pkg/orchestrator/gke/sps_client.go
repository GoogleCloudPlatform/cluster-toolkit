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
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/k8s"
	"hpc-toolkit/pkg/shell"

	corev1 "k8s.io/api/core/v1"
)

const (
	spsProxyStartTimeout = 10 * time.Minute
	spsProxyPort         = 29000
	spsProxyReadyLog     = "IFRT proxy server started"
)

// spsInstanceRef turns a JobSet name or endpoint into the instance name and the endpoint the proxy connects to.
func spsInstanceRef(ref string) (name, endpoint string) {
	ref = strings.TrimPrefix(strings.TrimSpace(ref), "grpc://")
	if i := strings.Index(ref, "-pathways-head-0-0"); i > 0 {
		endpoint = ref
		if !strings.Contains(ref, ":") {
			endpoint += ":29001"
		}
		return ref[:i], endpoint
	}
	return ref, fmt.Sprintf(spsEndpointFormat, ref)
}

func parseSPSClientTarget(name string, data []byte) (spsInstance, error) {
	var js spsJobSetView
	if err := json.Unmarshal(data, &js); err != nil {
		return spsInstance{}, fmt.Errorf("failed to parse SPS instance %q: %w", name, err)
	}
	inst := spsInstance{
		Name:           name,
		KueueQueueName: js.Metadata.Labels["kueue.x-k8s.io/queue-name"],
	}
	var hasHead, hasWorker bool
	for i := range js.Spec.ReplicatedJobs {
		rj := &js.Spec.ReplicatedJobs[i]
		pod := &rj.Template.Spec.Template.Spec
		switch rj.Name {
		case "pathways-head":
			hasHead = true
			if err := parseSPSClientTargetHead(name, pod, &inst); err != nil {
				return spsInstance{}, err
			}
		case "worker", "pathways-worker":
			hasWorker = parseSPSClientTargetWorker(pod, rj.Replicas, &inst)
		}
	}
	if !hasHead || !hasWorker || inst.InstanceType == "" || inst.ServerImage == "" {
		return spsInstance{}, fmt.Errorf("JobSet %q is not an SPS instance: it needs a pathways-head job running pathways-rm and a worker job running pathways-worker", name)
	}
	return inst, nil
}

func parseSPSClientTargetHead(name string, pod *spsPodSpecView, inst *spsInstance) error {
	inst.HeadNodePool = pod.NodeSelector[k8s.GKENodePoolLabel]
	for _, c := range slices.Concat(pod.InitContainers, pod.Containers) {
		switch {
		case c.Name == "pathways-rm":
			if inst.ServerImage == "" {
				inst.ServerImage = c.Image
			}
			inst.InstanceType, inst.InstanceCount, inst.GCSLocation = parsePathwaysRMArgs(c.Args)
		case c.Name == "pathways-proxy" || strings.HasPrefix(c.Name, "workload-container") || c.Name == "user-workload":
			return fmt.Errorf("JobSet %q is not an SPS instance: its pathways-head runs %s, so it is a regular or headless Pathways job", name, c.Name)
		}
	}
	return nil
}

func parseSPSClientTargetWorker(pod *spsPodSpecView, replicas int, inst *spsInstance) bool {
	if inst.InstanceCount == 0 && replicas > 0 {
		inst.InstanceCount = replicas
	}
	hasWorker := false
	for _, c := range slices.Concat(pod.InitContainers, pod.Containers) {
		switch c.Name {
		case "pathways-worker":
			hasWorker = true
			if inst.ServerImage == "" && c.Image != "" {
				inst.ServerImage = c.Image
			}
		case "colocated-python-sidecar", "external-sidecar":
			inst.HasSidecar = true
		}
	}
	return hasWorker
}

func spsVirtualInstances(instanceType string, n int) string {
	if n <= 0 {
		return ""
	}
	return strings.Join(slices.Repeat([]string{instanceType}, n), ",")
}

func (g *GKEOrchestrator) readSPSInstance(ref, ns string) (spsInstance, error) {
	name, endpoint := spsInstanceRef(ref)
	kc, err := g.client.RequireKubeClient()
	if err != nil {
		return spsInstance{}, fmt.Errorf("failed to read SPS instance %q in namespace %q: %w", name, ns, err)
	}
	obj, err := kc.GetResource(k8s.JobSetGVR, ns, name)
	if err != nil {
		return spsInstance{}, fmt.Errorf("failed to read SPS instance %q in namespace %q: %w", name, ns, err)
	}
	if obj == nil {
		return spsInstance{}, fmt.Errorf("failed to read SPS instance %q in namespace %q: empty JobSet object", name, ns)
	}
	raw, err := obj.MarshalJSON()
	if err != nil {
		return spsInstance{}, fmt.Errorf("failed to serialize SPS instance %q in namespace %q: %w", name, ns, err)
	}
	inst, err := parseSPSClientTarget(name, raw)
	if err != nil {
		return spsInstance{}, err
	}
	inst.Endpoint = endpoint
	inst.ProxyImage = proxyImageFor(inst.ServerImage)

	selector := k8s.JobSetNameLabel + "=" + name + "," + k8s.JobSetReplicatedJobLabel + "=pathways-head"
	pods, err := kc.ListResources(k8s.PodGVR, ns, selector, "")
	if err != nil {
		return spsInstance{}, fmt.Errorf("failed to check SPS instance pods: %w", err)
	}
	hasRunning := false
	for i := range pods {
		pod, decErr := k8s.DecodeUnstructured[corev1.Pod](&pods[i])
		if decErr != nil {
			return spsInstance{}, fmt.Errorf("failed to parse SPS instance pod: %w", decErr)
		}
		if pod.DeletionTimestamp == nil && pod.Status.Phase == corev1.PodRunning {
			hasRunning = true
			break
		}
	}
	if !hasRunning {
		return spsInstance{}, fmt.Errorf("SPS instance %q has no running pathways-head pod", name)
	}
	return inst, nil
}

// runSPSWorkload runs job.CommandToRun on an existing SPS instance: on this machine when no image is given, in the cluster otherwise.
func (g *GKEOrchestrator) runSPSWorkload(job orchestrator.JobDefinition) error {
	job.Pathways.RunSPSWorkload = strings.TrimSpace(job.Pathways.RunSPSWorkload)
	if !g.client.JobSetEnabled() {
		return fmt.Errorf("Pathways workloads (--pathways / --pathways-run-sps-workload) require JobSet, which is not installed or is disabled on this cluster; ask your cluster administrator to install JobSet (or unset %s if set)", k8s.DisableJobSetEnvVar) //nolint:staticcheck // Pathways is a proper noun
	}
	if job.ImageName == "" && job.BaseImage == "" && len(job.RawMounts) > 0 {
		return fmt.Errorf("--mount requires --image or --base-image when used with --pathways-run-sps-workload")
	}
	logging.Info("Configuring kubectl for GKE cluster '%s'...", job.ClusterName)
	if err := g.configureKubectl(job.ClusterName, job.ClusterLocation, job.ProjectID); err != nil {
		return err
	}
	ns, err := g.client.CurrentNamespace(job.ClusterName, job.ClusterLocation, job.ProjectID)
	if err != nil {
		return err
	}
	inst, err := g.readSPSInstance(job.Pathways.RunSPSWorkload, ns)
	if err != nil {
		return err
	}
	if err := g.prepareSPSWorkload(&job, &inst); err != nil {
		return err
	}
	logging.Info("Using SPS instance %s (%s): %d x %s", inst.Name, inst.Endpoint, inst.InstanceCount, inst.InstanceType)

	if job.ImageName == "" && job.BaseImage == "" {
		return g.runSPSWorkloadLocally(job, inst, ns)
	}
	return g.submitSPSClusterWorkload(job, inst)
}

func (g *GKEOrchestrator) prepareSPSWorkload(job *orchestrator.JobDefinition, inst *spsInstance) error {
	if job.WorkloadName == inst.Name {
		return fmt.Errorf("--name %q must differ from the target SPS instance %q", job.WorkloadName, inst.Name)
	}
	if inst.InstanceCount > 0 && job.NumSlices > inst.InstanceCount {
		return fmt.Errorf("--num-slices %d is more than the %d slices of SPS instance %q", job.NumSlices, inst.InstanceCount, inst.Name)
	}
	if err := g.client.ValidateJobConflicts(*job, false); err != nil {
		return err
	}
	if err := g.applySPSKueueAndHeadDefaults(job, inst); err != nil {
		return err
	}
	resolved, err := resolveSPSClientPathways(job.Pathways, *inst)
	if err != nil {
		return err
	}
	if err := g.validatePathwaysHeadNodePool(resolved.HeadNodePool, job.ClusterName); err != nil {
		return err
	}
	job.Pathways = resolved
	g.resolvedHeadNodePool = resolved.HeadNodePool
	g.capacityLocation = cmp.Or(g.capacityLocation, job.ClusterLocation)
	return nil
}

func (g *GKEOrchestrator) hasKueueInstalledForSPS() (bool, error) {
	if !g.client.KueueEnabled() {
		return false, nil
	}
	kc := g.client.UsableKubeClient()
	if kc == nil {
		return g.client.HasKueueInstalled(), nil
	}
	exists, forbidden, err := k8s.ProbeGVRResourceExists(kc, k8s.CRDGVR, "Kueue CRD", k8s.KueueCRDName, "")
	if err != nil {
		return false, fmt.Errorf("failed to check Kueue CRD: %w", err)
	}
	if forbidden {
		if present, checked := g.client.ProbeAPIGroupOnForbidden(k8s.KueueAPIGroup); checked {
			return present, nil
		}
	}
	return exists, nil
}

func (g *GKEOrchestrator) applySPSKueueAndHeadDefaults(job *orchestrator.JobDefinition, inst *spsInstance) error {
	job.KueueQueueName = strings.TrimSpace(job.KueueQueueName)
	inst.KueueQueueName = strings.TrimSpace(inst.KueueQueueName)
	if !g.client.Addons.Resolved && (job.KueueQueueName != "" || inst.KueueQueueName != "") {
		hasKueue, err := g.hasKueueInstalledForSPS()
		if err != nil {
			return err
		}
		g.client.Addons = k8s.AddonPlan{
			Resolved:      true,
			JobSetEnabled: true,
			KueueEnabled:  hasKueue,
		}
	}
	if !g.client.ClearQueueIfKueueDisabled(job) && job.KueueQueueName == "" {
		job.KueueQueueName = inst.KueueQueueName
	}
	if inst.HeadNodePool == "" {
		inst.HeadNodePool = g.autoDetectCPUNodePool()
	}
	return nil
}

// ensureSPSPathwaysFlavorAlignment ensures the target ClusterQueue has a matching Pathways head flavor.
// Expects prepareSPSWorkload to have already validated and set g.resolvedHeadNodePool and g.capacityLocation.
func (g *GKEOrchestrator) ensureSPSPathwaysFlavorAlignment(job orchestrator.JobDefinition, ns string) error {
	if job.DryRunManifest != "" || !g.client.KueueEnabled() || strings.TrimSpace(job.KueueQueueName) == "" {
		return nil
	}
	targetNS := cmp.Or(strings.TrimSpace(ns), strings.TrimSpace(g.client.Namespace), strings.TrimSpace(job.GKENamespace), corev1.NamespaceDefault)
	return g.ensurePathwaysFlavorAlignment(job.KueueQueueName, targetNS)
}

func (g *GKEOrchestrator) submitSPSClusterWorkload(job orchestrator.JobDefinition, inst spsInstance) error {
	sm := g.storageManager()
	if err := sm.ValidateClusterMounts(job); err != nil {
		return err
	}
	if err := sm.RunStorageProfilePreflight(job.RawMounts, job.ProjectID, job.ClusterLocation, job.DryRunManifest != ""); err != nil {
		return err
	}
	if err := g.ensureSPSPathwaysFlavorAlignment(job, g.client.Namespace); err != nil {
		return err
	}
	fullImageName, err := g.buildContainerImage(job)
	if err != nil {
		return err
	}
	manifest, err := g.generateSPSClientManifest(job, inst, fullImageName)
	if err != nil {
		return err
	}
	if err := g.applyManifest(manifest, job.DryRunManifest, job.WorkloadName); err != nil {
		return err
	}
	return g.finishJobSubmission(job)
}

func resolveSPSClientPathways(p orchestrator.PathwaysJobDefinition, inst spsInstance) (orchestrator.PathwaysJobDefinition, error) {
	if p.HeadNodePool == "" {
		p.HeadNodePool = inst.HeadNodePool
	}
	if p.HeadNodePool == "" {
		return p, fmt.Errorf("failed to auto-detect a suitable CPU node pool for the Pathways head job; pass --pathways-head-np")
	}
	if p.ProxyServerImage == "" {
		p.ProxyServerImage = inst.ProxyImage
	}
	if parsed, ok := k8s.ParseImageRef(inst.ServerImage); p.ProxyServerImage == "" && ok && parsed.HasDigest {
		return p, fmt.Errorf("could not derive the proxy image from SPS server image %q: it is pinned by digest, and Pathways server and proxy images have different digests; pass --pathways-proxy-server-image with the proxy image of the same Pathways release", inst.ServerImage)
	}
	if p.ProxyServerImage == "" {
		return p, fmt.Errorf("could not derive the proxy image from SPS server image %q; pass --pathways-proxy-server-image", inst.ServerImage)
	}
	if p.GCSLocation == "" {
		p.GCSLocation = inst.GCSLocation
	}
	if p.GCSLocation == "" {
		return p, fmt.Errorf("could not determine GCS scratch location from SPS instance %q; pass --pathways-gcs-location", inst.Name)
	}
	return p, nil
}

func (g *GKEOrchestrator) buildSPSClientManifestOptions(job orchestrator.JobDefinition, fullImageName string) (k8s.ManifestOptions, error) {
	job.IsPathwaysJob = true
	pullSecrets, err := g.resolveImagePullSecrets(job, fullImageName, "")
	if err != nil {
		return k8s.ManifestOptions{}, err
	}
	var pfpContainers []string
	if fullImageName != "" {
		pfpContainers = []string{"workload-container"}
	}
	pfpStr, err := k8s.GeneratePodFailurePolicy(job.RestartOnExitCodes, pfpContainers...)
	if err != nil {
		return k8s.ManifestOptions{}, err
	}
	opts := k8s.ManifestOptions{
		WorkloadName:                  job.WorkloadName,
		ProjectID:                     job.ProjectID,
		ClusterName:                   job.ClusterName,
		KueueQueueName:                job.KueueQueueName,
		TtlSecondsAfterFinished:       job.TtlSecondsAfterFinished,
		TerminationGracePeriodSeconds: job.TerminationGracePeriodSeconds,
		MaxRestarts:                   job.MaxRestarts,
		NumSlices:                     job.NumSlices,
		NodesPerSlice:                 1,
		FullImageName:                 fullImageName,
		CommandToRun:                  job.CommandToRun,
		Env:                           job.Env,
		PriorityClassName:             job.PriorityClassName,
		ServiceAccountName:            job.ServiceAccountName,
		ImagePullSecrets:              k8s.IndentYAML(k8s.GenerateImagePullSecrets(pullSecrets), 16),
		PodFailurePolicy:              k8s.IndentYAML(pfpStr, 12),
		MLDiagnosticsEnabled:          job.MLDiagnosticsEnabled,
		IsPathwaysJob:                 true,
		Pathways:                      job.Pathways,
	}
	if fullImageName != "" && len(job.RawMounts) > 0 {
		sm := g.storageManager()
		mountInfos, manifests, err := sm.ProcessMounts(job.RawMounts, job)
		if err != nil {
			return k8s.ManifestOptions{}, err
		}
		opts.AdditionalManifests = manifests
		addVolumeOptions(&opts, mountInfos)
	}
	return opts, nil
}

// generateSPSClientManifest renders the client JobSet from pathways_jobset.tmpl: a proxy pointed at the
// instance, plus the workload container when fullImageName is set. No resource manager, no TPU workers.
// Expects job.Pathways to have been resolved by resolveSPSClientPathways.
func (g *GKEOrchestrator) generateSPSClientManifest(job orchestrator.JobDefinition, inst spsInstance, fullImageName string) (string, error) {
	opts, err := g.buildSPSClientManifestOptions(job, fullImageName)
	if err != nil {
		return "", err
	}
	data := g.prepareJobSetTemplateData(opts, k8s.WorkloadContainerCommand(job.CommandToRun), "", false, false)
	data.PathwaysRMEnabled = false
	data.PathwaysWorkersEnabled = false
	data.PathwaysProxyEnabled = true
	data.PathwaysWorkloadEnabled = fullImageName != ""
	data.PathwaysRMAddress = inst.Endpoint
	data.ProxyArgsList = append(data.ProxyArgsList, "--virtual_instances="+spsVirtualInstances(inst.InstanceType, job.NumSlices))
	if inst.HasSidecar {
		data.ProxyArgsList = withSidecarNameArg(data.ProxyArgsList)
	}

	tmpl, baseBlocks, err := k8s.LoadWorkloadTemplate(g.client.CustomTemplatesPath, k8s.PathwaysJobSetTemplate)
	if err != nil {
		return "", fmt.Errorf("failed to parse pathways jobset template: %w", err)
	}
	data.SetBaseBlocks(baseBlocks)
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return "", fmt.Errorf("failed to execute pathways jobset template: %w", err)
	}
	if err := validateSPSClientManifest(buf.String(), inst.Endpoint); err != nil {
		return "", err
	}
	manifest := k8s.AssembleManifest(buf.String(), opts.AdditionalManifests)
	if err := k8s.ValidateJobSetManifest(manifest); err != nil {
		return "", err
	}
	return manifest, nil
}

func validateSPSClientManifest(jobSet, endpoint string) error {
	workerTmpl, headTmpl, err := extractPathwaysPodTemplates(jobSet)
	if err != nil {
		return err
	}
	if workerTmpl != nil {
		return fmt.Errorf("--pathways-run-sps-workload is set but the Pathways manifest has a worker replicatedJob; an SPS client runs only pathways-head. %s", pathwaysTemplateExtractHint)
	}
	if headTmpl == nil {
		return fmt.Errorf("--pathways-run-sps-workload is set but the Pathways manifest has no pathways-head replicatedJob. %s", pathwaysTemplateExtractHint)
	}
	for _, c := range slices.Concat(headTmpl.Spec.InitContainers, headTmpl.Spec.Containers) {
		if c.Name == "pathways-rm" {
			return fmt.Errorf("--pathways-run-sps-workload is set but pathways-head runs container %q; an SPS client connects to an existing resource manager. %s", c.Name, pathwaysTemplateExtractHint)
		}
	}
	if !strings.Contains(jobSet, "--resource_manager_address="+endpoint) {
		return fmt.Errorf("--pathways-run-sps-workload is set but pathways-proxy does not target %q. %s", endpoint, pathwaysTemplateExtractHint)
	}
	return nil
}

// runSPSWorkloadLocally works like pathwaysutils run_workload: it starts a proxy in the cluster, port-forwards
// to it and runs the command on this machine with the terminal attached, so pdb works. The proxy is deleted on exit.
func (g *GKEOrchestrator) runSPSWorkloadLocally(job orchestrator.JobDefinition, inst spsInstance, ns string) error {
	manifest, err := g.generateSPSClientManifest(job, inst, "")
	if err != nil {
		return err
	}
	if job.DryRunManifest != "" {
		return g.applyManifest(manifest, job.DryRunManifest, job.WorkloadName)
	}
	if err := g.ensureSPSPathwaysFlavorAlignment(job, ns); err != nil {
		return err
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	if err := g.applyManifest(manifest, "", job.WorkloadName); err != nil {
		return err
	}
	defer g.deleteSPSClient(job.WorkloadName, ns)

	pod, err := g.waitForSPSProxy(job.WorkloadName, ns, sigCh)
	if err != nil {
		return err
	}
	port, stop, err := g.startPortForward(pod, ns, sigCh)
	if err != nil {
		return err
	}
	defer stop()

	logging.Info("Proxy %s is ready. Running the command on this machine with JAX_BACKEND_TARGET=grpc://127.0.0.1:%d", pod, port)
	return runLocalCommand(job.CommandToRun, port, job.Env, sigCh)
}

func (g *GKEOrchestrator) waitForSPSProxy(name, ns string, sigCh <-chan os.Signal) (string, error) {
	logging.Info("Waiting for the SPS proxy to start (Kueue admission and CPU node scale-up can take a few minutes)...")
	selector := k8s.JobSetNameLabel + "=" + name
	deadline := time.Now().Add(spsProxyStartTimeout)
	var lastTransientErr string
	for time.Now().Before(deadline) {
		pod, transientErr, err := g.readySPSProxyPod(ns, selector)
		if err != nil {
			return "", err
		}
		lastTransientErr = logTransientSPSProxyWarning(ns, transientErr, lastTransientErr)
		if pod != "" {
			return pod, nil
		}
		select {
		case <-sigCh:
			return "", fmt.Errorf("interrupted while waiting for the SPS proxy")
		case <-time.After(5 * time.Second):
		}
	}
	var warnSuffix string
	if warnEvents := g.client.CheckWorkloadWarningEvents(ns, name, false); warnEvents != "" {
		warnSuffix = fmt.Sprintf("\nJobSet warning events:\n%s", warnEvents)
	}
	return "", fmt.Errorf("timed out after %s waiting for the SPS proxy of %q%s", spsProxyStartTimeout, name, warnSuffix)
}

func logTransientSPSProxyWarning(ns, detail, lastDetail string) string {
	if detail == "" {
		return ""
	}
	if detail != lastDetail {
		logging.Warn("Transient error listing SPS proxy pods in namespace %q: %s", ns, detail)
	}
	return detail
}

func kubectlAuthError(res shell.CommandResult) error {
	rawErr := k8s.KubectlOutputError(res)
	if rawErr == nil {
		return nil
	}
	lower := strings.ToLower(rawErr.Error())
	if k8s.IsForbiddenError(rawErr) || strings.Contains(lower, "unauthorized") || strings.Contains(lower, "must be logged in") {
		return rawErr
	}
	return nil
}

func (g *GKEOrchestrator) readySPSProxyPod(ns, selector string) (string, string, error) {
	res := g.client.Kubectl("get", "pods", "-n", ns, "-l", selector, "-o", `jsonpath={range .items[*]}{.metadata.name}{" "}{.status.phase}{"\n"}{end}`, k8s.KubectlReadTimeout)
	if res.ExitCode != 0 {
		if authErr := kubectlAuthError(res); authErr != nil {
			return "", "", fmt.Errorf("failed to list SPS proxy pods in namespace %q: %w", ns, authErr)
		}
		return "", k8s.KubectlFailureDetail(res), nil
	}
	for _, line := range strings.Split(strings.TrimSpace(res.Stdout), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		switch fields[1] {
		case "Running":
			logs := g.client.Kubectl("logs", "-n", ns, fields[0], "-c", "pathways-proxy", k8s.KubectlReadTimeout)
			if logs.ExitCode != 0 {
				if authErr := kubectlAuthError(logs); authErr != nil {
					return "", "", fmt.Errorf("failed to read SPS proxy logs for pod %s: %w", fields[0], authErr)
				}
				continue
			}
			if strings.Contains(logs.Stdout+logs.Stderr, spsProxyReadyLog) {
				return fields[0], "", nil
			}
		case "Failed", "Succeeded":
			logs := g.client.Kubectl("logs", "-n", ns, fields[0], "-c", "pathways-proxy", "--tail=50", k8s.KubectlReadTimeout)
			return "", "", fmt.Errorf("SPS proxy pod %s exited (%s):\n%s", fields[0], fields[1], strings.TrimSpace(logs.Stdout+logs.Stderr))
		}
	}
	return "", "", nil
}

var portForwardRe = regexp.MustCompile(`(?:127\.0\.0\.1|\[::1\]):(\d+)`)

func (g *GKEOrchestrator) startPortForward(pod, ns string, sigCh <-chan os.Signal) (int, func(), error) {
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, "kubectl", orchestrator.WithContext(g.client.KubeContext, []string{"port-forward", "-n", ns, "pod/" + pod, fmt.Sprintf(":%d", spsProxyPort)})...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return 0, nil, fmt.Errorf("failed to create stdout pipe for port-forward: %w", err)
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		cancel()
		return 0, nil, fmt.Errorf("failed to start kubectl port-forward: %w", err)
	}

	var errOut strings.Builder
	portCh := make(chan int, 1)
	pipeDone := make(chan struct{})
	go readForwardedPort(stdout, &errOut, portCh, pipeDone)

	startTimer := time.NewTimer(30 * time.Second)
	defer startTimer.Stop()
	select {
	case port, ok := <-portCh:
		if !ok {
			cancel()
			<-pipeDone
			_ = cmd.Wait()
			return 0, nil, fmt.Errorf("port-forward to %s did not become ready: %s", pod, strings.TrimSpace(errOut.String()))
		}
		done := make(chan struct{})
		restartArgs := []string{"port-forward", "-n", ns, "pod/" + pod, fmt.Sprintf("%d:%d", port, spsProxyPort)}
		go keepPortForwardAlive(ctx, cmd, pipeDone, g.client.KubeContext, restartArgs, done)
		return port, func() { cancel(); <-done }, nil
	case <-sigCh:
		cancel()
		<-pipeDone
		_ = cmd.Wait()
		return 0, nil, fmt.Errorf("interrupted while starting port-forward to %s", pod)
	case <-startTimer.C:
		cancel()
		<-pipeDone
		_ = cmd.Wait()
		return 0, nil, fmt.Errorf("timed out waiting for port-forward to %s", pod)
	}
}

func readForwardedPort(r io.Reader, errOut *strings.Builder, portCh chan<- int, pipeDone chan<- struct{}) {
	defer close(pipeDone)
	for scanner := bufio.NewScanner(r); scanner.Scan(); {
		line := scanner.Text()
		if m := portForwardRe.FindStringSubmatch(line); len(m) == 2 {
			if port, err := strconv.Atoi(m[1]); err == nil {
				portCh <- port
				close(portCh)
				_, _ = io.Copy(io.Discard, r)
				return
			}
		}
		errOut.WriteString(line + "\n")
	}
	close(portCh)
}

const (
	portForwardInitialBackoff    = 500 * time.Millisecond
	portForwardMaxBackoff        = 10 * time.Second
	portForwardHealthyRunWindow  = 5 * time.Second
	portForwardMaxConsecFailures = 10
)

// keepPortForwardAlive restarts kubectl port-forward if it exits before ctx is cancelled (e.g. on Ctrl-C in pdb).
func keepPortForwardAlive(ctx context.Context, cmd *exec.Cmd, pipeDone <-chan struct{}, kubeContext string, args []string, done chan<- struct{}) {
	defer close(done)
	waitInitial := func() error {
		<-pipeDone
		return cmd.Wait()
	}
	start := func(ctx context.Context) (func() error, error) {
		next := exec.CommandContext(ctx, "kubectl", orchestrator.WithContext(kubeContext, args)...)
		if err := next.Start(); err != nil {
			return nil, err
		}
		return next.Wait, nil
	}
	keepPortForwardAliveWith(ctx, portForwardRestartConfig{
		waitCurrent:       waitInitial,
		startNext:         start,
		sleepFn:           sleepWithContext,
		nowFn:             time.Now,
		initialBackoff:    portForwardInitialBackoff,
		maxBackoff:        portForwardMaxBackoff,
		healthyWindow:     portForwardHealthyRunWindow,
		maxConsecFailures: portForwardMaxConsecFailures,
	})
}

func keepPortForwardAliveWith(ctx context.Context, cfg portForwardRestartConfig) {
	waitCurrent := cfg.waitCurrent
	backoff := cfg.initialBackoff
	consecFailures := 0
	startedAt := cfg.nowFn()

	for {
		_ = waitCurrent()
		if ctx.Err() != nil {
			return
		}
		if cfg.nowFn().Sub(startedAt) >= cfg.healthyWindow {
			backoff = cfg.initialBackoff
			consecFailures = 0
		} else {
			consecFailures++
			if consecFailures >= cfg.maxConsecFailures {
				logging.Warn("kubectl port-forward exited %d consecutive times without staying healthy; stopping automatic restart", consecFailures)
				return
			}
		}
		if err := cfg.sleepFn(ctx, backoff); err != nil {
			return
		}
		backoff = min(backoff*2, cfg.maxBackoff)

		startedAt = cfg.nowFn()
		nextWait, err := cfg.startNext(ctx)
		if err != nil {
			if ctx.Err() == nil {
				logging.Warn("failed to restart kubectl port-forward: %v", err)
			}
			return
		}
		waitCurrent = nextWait
	}
}

// isWindowsSystemBash reports whether bashPath points at the Windows System32 or SysWOW64 WSL shim.
func isWindowsSystemBash(bashPath, systemRoot, windir string) bool {
	root := strings.TrimSpace(cmp.Or(systemRoot, windir))
	if root == "" {
		return false
	}
	norm := strings.ToLower(strings.TrimRight(strings.ReplaceAll(bashPath, "/", `\`), `\`))
	idx := strings.LastIndex(norm, `\`)
	if idx < 0 {
		return false
	}
	dir := norm[:idx]
	root = strings.ToLower(strings.TrimRight(strings.ReplaceAll(root, "/", `\`), `\`))
	return dir == root+`\system32` || dir == root+`\syswow64`
}

func runLocalCommand(command string, port int, env map[string]string, sigCh <-chan os.Signal) error {
	if v, ok := env["JAX_BACKEND_TARGET"]; ok {
		logging.Warn("Ignoring --env JAX_BACKEND_TARGET=%q in SPS terminal mode; using local port-forward grpc://127.0.0.1:%d instead.", v, port)
	}
	cmd := localShellCommand(command)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Env = localCommandEnv(os.Environ(), env, port)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("failed to start %q: %w", command, err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	for {
		select {
		case err := <-done:
			if err != nil {
				return fmt.Errorf("command %q failed: %w", command, err)
			}
			return nil
		case s := <-sigCh:
			// Ctrl-C reaches the command directly (same process group), e.g. inside pdb; forward only SIGTERM.
			if s == syscall.SIGTERM {
				terminateLocalProcess(cmd.Process, s)
			}
		}
	}
}

// localCommandEnv returns the environment of a command run on this machine against an SPS instance. os/exec keeps the
// last value of a duplicate key, so JAX_PLATFORMS=proxy replaces a value exported in the shell but not one passed with
// --env, and JAX_BACKEND_TARGET always targets the port-forward, whose local port is only known here.
func localCommandEnv(base []string, env map[string]string, port int) []string {
	out := append(slices.Clone(base), "JAX_PLATFORMS=proxy")
	for _, k := range slices.Sorted(maps.Keys(env)) {
		out = append(out, k+"="+env[k])
	}
	return append(out, fmt.Sprintf("JAX_BACKEND_TARGET=grpc://127.0.0.1:%d", port))
}

func (g *GKEOrchestrator) deleteSPSClient(name, ns string) {
	logging.Info("Deleting SPS client %s...", name)
	if res := g.client.Kubectl("delete", "jobset", name, "-n", ns, "--ignore-not-found", "--wait=false", k8s.KubectlReadTimeout); res.ExitCode != 0 {
		logging.Warn("failed to delete SPS client %s: %s", name, strings.TrimSpace(res.Stderr))
	}
}
