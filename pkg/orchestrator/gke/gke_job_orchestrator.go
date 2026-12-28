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
	"cmp"
	"fmt"
	"hpc-toolkit/pkg/hardware"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/k8s"
	"net/url"
	"strings"
	"sync"

	corev1 "k8s.io/api/core/v1"
)

const (
	// spsEndpointFormat is the address SPS clients use to reach an SPS instance's resource manager,
	// formatted with the instance's workload name.
	spsEndpointFormat = "%[1]s-pathways-head-0-0.%[1]s:29001"
)

func NewGKEOrchestrator() *GKEOrchestrator {
	client := k8s.NewClient(resolveGKEContext)
	client.Guidance = gkeGuidance()
	return &GKEOrchestrator{
		client:            client,
		machineTypeClient: &defaultMachineTypeClient{},
		machineCapCache:   make(map[string]machineTypeCap),
		submissionSession: newSubmissionSession(),
	}
}

func (g *GKEOrchestrator) SetExecutor(e k8s.Executor) {
	g.client.Executor = e
}

func (g *GKEOrchestrator) SetKubeClient(c k8s.KubeClient) {
	g.client.SetKubeClient(c)
	g.clusterAPICaches = newClusterAPICaches()
}

func (g *GKEOrchestrator) resetClusterContextCaches() {
	g.client.ResetContextCaches()
	g.clusterAPICaches = newClusterAPICaches()
	g.resourcePolicyCache = make(map[string]resourcePolicyCacheEntry)
}

func (g *GKEOrchestrator) newStorageManager() *k8s.StorageManager {
	return g.client.NewStorageManager(&gkeCloudMounts{g: g})
}

func (g *GKEOrchestrator) storageManager() *k8s.StorageManager {
	if g.sm != nil {
		return g.sm
	}
	return g.newStorageManager()
}

func sameClusterTarget(stored, want string) bool {
	stored, want = strings.TrimSpace(stored), strings.TrimSpace(want)
	return stored == "" || want == "" || strings.EqualFold(stored, want)
}

func (cs clusterState) matchesClusterTarget(clusterName, location, projectID string) bool {
	if !sameClusterTarget(cmp.Or(strings.TrimSpace(cs.clusterName), strings.TrimSpace(cs.clusterDesc.Name)), clusterName) ||
		!sameClusterTarget(cs.projectID, projectID) {
		return false
	}
	wantLoc := strings.TrimSpace(location)
	storedLoc := cmp.Or(strings.TrimSpace(cs.location), strings.TrimSpace(cs.clusterDesc.Location))
	reqLoc := strings.TrimSpace(cs.requestedLocation)
	if wantLoc == "" || (storedLoc == "" && reqLoc == "") {
		return true
	}
	return strings.EqualFold(storedLoc, wantLoc) || strings.EqualFold(reqLoc, wantLoc)
}

func (g *GKEOrchestrator) clearClusterStateIfMismatched(clusterName, location, projectID string) {
	if !g.matchesClusterTarget(clusterName, location, projectID) {
		g.clusterState = clusterState{}
	}
}

func (g *GKEOrchestrator) resetSubmissionSession() {
	g.submissionSession = newSubmissionSession()
	g.client.ResetSubmissionState()
}

// SubmitJob submits a job to the GKE cluster. It processes the job definition,
// creates the required Kubernetes manifests (JobSet, or standalone batch/v1 Indexed Job when JobSet is absent),
// and applies them to the cluster.
func (g *GKEOrchestrator) SubmitJob(job orchestrator.JobDefinition) error {
	job.GKENamespace = strings.TrimSpace(job.GKENamespace)
	job.Pathways.RunSPSWorkload = strings.TrimSpace(job.Pathways.RunSPSWorkload)
	job.Pathways.ColocatedPythonSidecarImage = strings.TrimSpace(job.Pathways.ColocatedPythonSidecarImage)
	job.GkeCustomTemplatesPath = strings.TrimSpace(job.GkeCustomTemplatesPath)
	job.CPURequest = strings.TrimSpace(job.CPURequest)
	job.MemoryRequest = strings.TrimSpace(job.MemoryRequest)
	g.client.Namespace = job.GKENamespace
	g.clearClusterStateIfMismatched(job.ClusterName, job.ClusterLocation, job.ProjectID)
	g.resetSubmissionSession()
	logging.Info("Starting gcluster job submit workflow...")
	g.client.CustomTemplatesPath = job.GkeCustomTemplatesPath

	sm := g.newStorageManager()
	g.sm = sm
	if err := g.validateSubmitLocalPreflight(sm, job); err != nil {
		return err
	}
	if job.Pathways.RunSPSWorkload != "" {
		return g.runSPSWorkload(job)
	}

	if err := g.initializeJobSubmission(&job); err != nil {
		return err
	}

	profile, isDynamicSlicing, isStaticSlicing, err := g.resolveHardwareRequirements(&job)
	if err != nil {
		return err
	}
	if err := g.validatePostHardwareChecks(sm, &job, profile); err != nil {
		return err
	}
	if err := g.ensureJobQueueCoverage(job, profile); err != nil {
		return err
	}

	fullImageName, err := g.buildContainerImage(job)
	if err != nil {
		return err
	}

	if err := g.submitWorkloadTemplate(g.resolveWorkloadTemplateName(job), job, fullImageName, profile, isDynamicSlicing, isStaticSlicing); err != nil {
		return err
	}

	if err := g.finishJobSubmission(job); err != nil {
		return err
	}
	logging.Info("gcluster job submit workflow completed.")

	return nil
}

func (g *GKEOrchestrator) validatePostHardwareChecks(sm *k8s.StorageManager, job *orchestrator.JobDefinition, profile k8s.JobProfile) error {
	if err := g.validateTier3Workload(job, profile.IsTPU); err != nil {
		return err
	}
	if err := sm.ValidateClusterMounts(*job); err != nil {
		return err
	}
	if err := sm.RunStorageProfilePreflight(job.RawMounts, job.ProjectID, job.ClusterLocation, job.DryRunManifest != ""); err != nil {
		return err
	}
	return g.pinTelemetryAndValidate(job, profile.IsTPU)
}

func (g *GKEOrchestrator) ensureJobQueueCoverage(job orchestrator.JobDefinition, profile k8s.JobProfile) error {
	if job.DryRunManifest != "" || !g.client.KueueEnabled() || strings.TrimSpace(job.KueueQueueName) == "" {
		return nil
	}
	needCPU := job.IsPathwaysJob || job.CPURequest != "" || (profile.IsCPUMachine && job.MemoryRequest == "")
	needMem := job.IsPathwaysJob || job.MemoryRequest != ""
	if !needCPU && !needMem {
		return nil
	}
	cqName, cqObj, err := g.ensureClusterQueueCoverage(job.KueueQueueName, g.client.Namespace, needCPU, needMem)
	if err != nil {
		return err
	}
	if job.IsPathwaysJob {
		return g.ensurePathwaysFlavorAlignmentForCQ(cqName, cqObj)
	}
	return nil
}

// workloadTemplateName selects the JobSet workload template assumed before cluster add-on resolution.
func workloadTemplateName(job orchestrator.JobDefinition) string {
	if job.IsPathwaysJob || job.Pathways.RunSPSWorkload != "" {
		return k8s.PathwaysJobSetTemplate
	}
	return k8s.JobSetTemplate
}

func (g *GKEOrchestrator) resolveWorkloadTemplateName(job orchestrator.JobDefinition) string {
	if job.IsPathwaysJob || job.Pathways.RunSPSWorkload != "" {
		return k8s.PathwaysJobSetTemplate
	}
	if !g.client.JobSetEnabled() {
		return k8s.JobTemplate
	}
	return k8s.JobSetTemplate
}

func (g *GKEOrchestrator) validateResolvedCustomTemplate(job orchestrator.JobDefinition) error {
	if g.client.CustomTemplatesPath == "" || g.client.IsEnvTruthy(k8s.DisableJobSetEnvVar) {
		return nil
	}
	resolved := g.resolveWorkloadTemplateName(job)
	if resolved == workloadTemplateName(job) {
		return nil
	}
	return k8s.ValidateCustomWorkloadTemplates(g.client.CustomTemplatesPath, resolved)
}

// pinTelemetryAndValidate runs the cheap name-conflict check, then resolves the ML Diagnostics collector before
// the image build, and finally validates the MTC configuration.
func (g *GKEOrchestrator) pinTelemetryAndValidate(job *orchestrator.JobDefinition, isTPU bool) error {
	if err := g.client.ValidateJobConflicts(*job, false); err != nil {
		return err
	}
	telemetryImg, _, err := resolveTelemetryCollector(*job, isTPU, g.client.Getenv())
	if err != nil {
		return err
	}
	job.MLDiagnosticsImage = telemetryImg
	return g.validateMTCConfig(job)
}

// validateSubmitLocalPreflight runs the checks that need no cluster access or image build: TPU num-nodes,
// CPU/memory request bounds, Tier-3 flag compatibility when GCLUSTER_DISABLE_JOBSET is set, mount syntax,
// ML Diagnostics flags, Pathways image resolution, and custom template parsing.
func (g *GKEOrchestrator) validateSubmitLocalPreflight(sm *k8s.StorageManager, job orchestrator.JobDefinition) error {
	if err := k8s.ValidateWorkloadName(job.WorkloadName); err != nil {
		return err
	}
	if err := validateGKETPUNumNodes(job); err != nil {
		return err
	}
	if err := k8s.ValidateCPURequestPreflight(job.ComputeType, job.CPURequest, job.MemoryRequest, job.IsPathwaysJob || job.Pathways.HasMode(), hardware.IsKnownAccelerator(job.ComputeType), true); err != nil {
		return err
	}
	if !g.client.JobSetEnabled() {
		if err := g.validateGKETier3Flags(&job, false); err != nil {
			return err
		}
	}
	if err := validateGKEJobMounts(sm, job.RawMounts, job.IsPathwaysJob, job.Pathways.HasColocatedSidecar()); err != nil {
		return err
	}
	if err := validateTelemetryFlags(job, g.client.Getenv()); err != nil {
		return err
	}
	return g.validatePathwaysAndCustomTemplatesPreflight(job)
}

func (g *GKEOrchestrator) validatePathwaysAndCustomTemplatesPreflight(job orchestrator.JobDefinition) error {
	if job.IsPathwaysJob && job.Pathways.RunSPSWorkload == "" {
		if err := validatePathwaysPreflight(job.Pathways); err != nil {
			return err
		}
	}
	if err := k8s.ValidateCustomWorkloadTemplates(g.client.CustomTemplatesPath, g.resolveWorkloadTemplateName(job)); err != nil {
		return err
	}
	return g.validatePathwaysMountTargets(job)
}

func validatePathwaysPreflight(p orchestrator.PathwaysJobDefinition) error {
	if err := orchestrator.ValidatePathwaysSidecarEnv(len(p.SidecarEnv) > 0, p.ColocatedPythonSidecarImage); err != nil {
		return err
	}
	_, _, _, err := resolvePathwaysImages(p)
	return err
}

func (g *GKEOrchestrator) finishJobSubmission(job orchestrator.JobDefinition) error {
	if job.DryRunManifest != "" {
		return nil
	}
	g.printSubmissionLinks(job)
	if job.AwaitJobCompletion {
		return g.client.AwaitCompletion(job.WorkloadName, job.ClusterName, job.ClusterLocation, job.ProjectID, job.Timeout, strings.TrimSpace(job.KueueQueueName) != "")
	}
	return nil
}

// ListJobs retrieves a list of jobs in the cluster filtered by opts.
func (g *GKEOrchestrator) ListJobs(opts orchestrator.ListOptions) ([]orchestrator.JobStatus, error) {
	g.client.Namespace = opts.GKENamespace
	logging.Info("Listing jobs in cluster '%s'...", opts.ClusterName)
	if err := g.configureKubectl(opts.ClusterName, opts.ClusterLocation, opts.ProjectID); err != nil {
		return nil, err
	}
	return g.client.ListJobs(opts)
}

// GetJobLogs fetches the logs for a specific job in the cluster.
func (g *GKEOrchestrator) GetJobLogs(name string, opts orchestrator.LogsOptions) (string, error) {
	g.client.Namespace = opts.GKENamespace
	logging.Info("Fetching logs for job '%s' in cluster '%s'...", name, opts.ClusterName)
	if err := g.configureKubectl(opts.ClusterName, opts.ClusterLocation, opts.ProjectID); err != nil {
		return "", err
	}
	return g.client.GetJobLogs(name, opts)
}

var gkeGatewayClaimPrefixes = []string{gcsFuseGatewayPrefix + "-", filestoreGatewayPrefix + "-"}

// CancelJob deletes a job from the cluster by name and reclaims unused gcluster-managed storage gateways.
func (g *GKEOrchestrator) CancelJob(name string, opts orchestrator.CancelOptions) error {
	g.client.Namespace = opts.GKENamespace
	if err := g.configureKubectl(opts.ClusterName, opts.ClusterLocation, opts.ProjectID); err != nil {
		return err
	}
	return g.client.CancelJob(name, opts, gkeGatewayClaimPrefixes)
}

// submitWorkloadTemplate renders and applies the manifest for tmplName. Every workload template has an explicit
// case; an unknown name is an internal error rather than a silent fallback to the JobSet path.
func (g *GKEOrchestrator) submitWorkloadTemplate(tmplName string, job orchestrator.JobDefinition, fullImageName string, profile k8s.JobProfile, isDynamicSlicing, isStaticSlicing bool) error {
	switch tmplName {
	case k8s.PathwaysJobSetTemplate:
		manifestContent, err := g.generatePathwaysManifest(job, fullImageName, profile, isDynamicSlicing, isStaticSlicing)
		if err != nil {
			return err
		}
		return g.applyManifest(manifestContent, job.DryRunManifest, job.WorkloadName)
	case k8s.JobSetTemplate:
		manifestOpts, err := g.prepareManifestOptions(job, fullImageName, profile, isDynamicSlicing, isStaticSlicing)
		if err != nil {
			return err
		}
		return g.generateAndApplyManifest(manifestOpts, profile, job.DryRunManifest)
	case k8s.JobTemplate:
		manifestOpts, err := g.prepareManifestOptions(job, fullImageName, profile, isDynamicSlicing, isStaticSlicing)
		if err != nil {
			return err
		}
		return g.generateAndApplyJobManifest(manifestOpts, profile, job.DryRunManifest)
	default:
		return fmt.Errorf("internal error: no manifest generator is wired for workload template %q", tmplName)
	}
}

func getCloudConsoleLogsURL(projectID, location, clusterName, namespace, podNamePrefix string) string {
	query := fmt.Sprintf(`resource.type="k8s_container"
resource.labels.project_id="%s"
resource.labels.location="%s"
resource.labels.cluster_name="%s"
resource.labels.namespace_name="%s"
resource.labels.pod_name:"%s-"
severity>=DEFAULT`, projectID, location, clusterName, namespace, podNamePrefix)

	encodedFilter := url.QueryEscape(query)
	return fmt.Sprintf("https://console.cloud.google.com/logs/query;query=%s;storageScope=project;duration=P1D?project=%s",
		encodedFilter, projectID)
}

// applyManifest validates the workload manifest and either saves it to outputManifestPath or applies it to the
// cluster in g.client.Namespace.
func (g *GKEOrchestrator) applyManifest(manifestContent, outputManifestPath, workloadName string) error {
	_, err := g.applyManifestWithTracking(manifestContent, outputManifestPath, workloadName)
	return err
}

func (g *GKEOrchestrator) applyManifestWithTracking(manifestContent, outputManifestPath, workloadName string) (applyAttempted bool, err error) {
	return g.client.ApplyWorkloadManifestWithTracking(manifestContent, outputManifestPath, workloadName, "GKE", gkeGatewayClaimPrefixes)
}

func (g *GKEOrchestrator) prepareClusterAccess(job *orchestrator.JobDefinition) error {
	if err := g.prepareClusterMetadata(job); err != nil {
		return err
	}
	logging.Info("Configuring kubectl for GKE cluster '%s'...", job.ClusterName)
	return g.configureKubectl(job.ClusterName, job.ClusterLocation, job.ProjectID)
}

func (g *GKEOrchestrator) initializeJobSubmission(job *orchestrator.JobDefinition) error {
	if err := g.validateMTCJobFlags(job); err != nil {
		return err
	}
	if err := g.prepareClusterAccess(job); err != nil {
		return err
	}

	if job.DryRunManifest == "" {
		if err := g.validateClusterState(job); err != nil {
			return err
		}
	} else if g.client.IsEnvTruthy(k8s.DisableJobSetEnvVar) || g.client.IsEnvTruthy(k8s.DisableKueueEnvVar) || g.client.IsAirGapped() {
		if err := g.resolveClusterAddons(job, true); err != nil {
			return err
		}
	}
	if err := g.validateGKETier3Flags(job, true); err != nil {
		return err
	}
	if err := g.validateResolvedCustomTemplate(*job); err != nil {
		return err
	}

	return g.configureClusterEnvironment(job)
}

func (g *GKEOrchestrator) buildContainerImage(job orchestrator.JobDefinition) (string, error) {
	if job.Pathways.Headless || job.Pathways.DeploySPS {
		return "", nil
	}
	return g.client.BuildContainerImage(job)
}

func (g *GKEOrchestrator) generateAndApplyManifest(opts k8s.ManifestOptions, profile k8s.JobProfile, outputManifestPath string) error {
	logging.Info("Generating GKE manifest...")
	gkeManifestContent, err := g.generateGKEManifest(opts, profile)
	if err != nil {
		return fmt.Errorf("failed to generate GKE manifest: %w", err)
	}

	return g.applyManifest(gkeManifestContent, outputManifestPath, opts.WorkloadName)
}

func (g *GKEOrchestrator) generateAndApplyJobManifest(opts k8s.ManifestOptions, profile k8s.JobProfile, outputManifestPath string) error {
	logging.Info("Generating standalone batch/v1 Indexed Job manifest...")
	jobManifestContent, err := g.generateJobManifest(opts, profile)
	if err != nil {
		return fmt.Errorf("failed to generate batch/v1 Job manifest: %w", err)
	}

	resolvedProject := cmp.Or(strings.TrimSpace(opts.ProjectID), strings.TrimSpace(g.projectID))
	applyAttempted, err := g.applyManifestWithTracking(jobManifestContent, outputManifestPath, opts.WorkloadName)
	if err != nil {
		if applyAttempted && outputManifestPath == "" {
			g.client.RollbackPartialBatchJobService(opts.WorkloadName, opts.ClusterName, opts.ClusterLocation, resolvedProject)
		}
		return err
	}
	if outputManifestPath == "" {
		g.client.AttachBatchJobServiceOwnerRefWithTarget(opts.WorkloadName, opts.ClusterName, opts.ClusterLocation, resolvedProject)
	}
	return nil
}

func (g *GKEOrchestrator) printSubmissionLinks(job orchestrator.JobDefinition) {
	jobName := job.WorkloadName + "-main-job-0"
	if !g.client.JobSetEnabled() {
		jobName = job.WorkloadName
	} else if job.IsPathwaysJob {
		jobName = job.WorkloadName + "-pathways-head-0"
	}

	ns, err := g.client.CurrentNamespace(job.ClusterName, job.ClusterLocation, job.ProjectID)
	if err != nil {
		// Non-critical path (printing informational links).
		// Fallback to 'default' to avoid failing the command output if namespace cannot be determined.
		ns = corev1.NamespaceDefault
	}

	gkeLink := fmt.Sprintf("https://console.cloud.google.com/kubernetes/job/%s/%s/%s/%s/details?project=%s",
		job.ClusterLocation, job.ClusterName, ns, jobName, job.ProjectID)

	logging.Info("Follow your workload details here: %s", gkeLink)

	logsLink := getCloudConsoleLogsURL(job.ProjectID, job.ClusterLocation, job.ClusterName, ns, jobName)
	logging.Info("View your workload logs in real-time here: %s or use gcluster job logs [job-name] to view logs using kubectl", logsLink)

	if job.Pathways.DeploySPS {
		logging.Info("SPS instance %s submitted. Endpoint: %s", job.WorkloadName, fmt.Sprintf(spsEndpointFormat, job.WorkloadName))
	}
}

var registerProvidersOnce sync.Once

func init() {
	RegisterProviders()
}

// RegisterProviders registers the GKE orchestrator provider once.
func RegisterProviders() {
	registerProvidersOnce.Do(func() {
		orchestrator.RegisterProvider(orchestrator.ProviderSpec{
			Type:           orchestrator.TypeGKE,
			Prerequisites:  []orchestrator.PrereqKind{orchestrator.PrereqGKE},
			ResolveContext: resolveGKEContext,
			Probe:          detectGKE,
			Factory:        newDetectedOrchestrator,
		})
	})
}

func newDetectedOrchestrator(_ orchestrator.Detection) orchestrator.JobOrchestrator {
	return NewGKEOrchestrator()
}

func gkeGuidance() k8s.Guidance {
	return k8s.Guidance{
		ClusterKind:            "GKE cluster",
		CancelCommand:          formatGKECancelCommand,
		WorkloadConsoleURL:     gkeWorkloadConsoleURL,
		MainOnlyLogsNotice:     gkeMainOnlyLogsNotice,
		TooManyLogStreamsError: gkeTooManyLogStreamsError,
	}
}

func formatGKECancelCommand(name, clusterName, location, projectID, ns string) string {
	parts := []string{"gcluster", "job", "cancel", name}
	if c := strings.TrimSpace(clusterName); c != "" {
		parts = append(parts, "--cluster", c)
	}
	if l := strings.TrimSpace(location); l != "" {
		parts = append(parts, "--location", l)
	}
	if p := strings.TrimSpace(projectID); p != "" {
		parts = append(parts, "--project", p)
	}
	if trimmedNS := strings.TrimSpace(ns); trimmedNS != "" {
		parts = append(parts, "--gke-namespace", trimmedNS)
	}
	return strings.Join(parts, " ")
}

func gkeWorkloadConsoleURL(clusterName, location, projectID, _, workloadName string) string {
	return fmt.Sprintf("https://console.cloud.google.com/kubernetes/workload/gke/%s/%s/details/%s?project=%s",
		location, clusterName, workloadName, projectID)
}

func gkeMainOnlyLogsNotice(name, namespace string, opts orchestrator.LogsOptions, podCount, _ int, _ bool) string {
	consoleURL := getCloudConsoleLogsURL(opts.ProjectID, opts.ClusterLocation, opts.ClusterName, namespace, name)
	return fmt.Sprintf("Job has %d pods (> %d). Defaulting to --main-only logs. To view logs from all pods, use the Google Cloud Console:\n%s", podCount, k8s.MaxLogRequests, consoleURL)
}

func gkeTooManyLogStreamsError(name, namespace string, opts orchestrator.LogsOptions, podCount, _ int, _ bool) error {
	consoleURL := getCloudConsoleLogsURL(opts.ProjectID, opts.ClusterLocation, opts.ClusterName, namespace, name)
	return fmt.Errorf("job '%s' has %d pods matching logs query, which exceeds the max fetch limit (%d). Please view logs directly in the Google Cloud Console:\n%s", name, podCount, k8s.MaxLogRequests, consoleURL)
}
