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
	"hpc-toolkit/pkg/config"
	"hpc-toolkit/pkg/imagebuilder"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/k8s"
	"net/url"
	"os"
	"strings"

	"k8s.io/client-go/dynamic"
)

const (
	// spsEndpointFormat is the address SPS clients use to reach an SPS instance's resource manager,
	// formatted with the instance's workload name.
	spsEndpointFormat = "%[1]s-pathways-head-0-0.%[1]s:29001"
)

func NewGKEOrchestrator() *GKEOrchestrator {
	client := k8s.NewClient(resolveGKEContext)
	client.Guidance = gkeGuidance()
	client.SkipTPUSliceProbe = true
	return &GKEOrchestrator{
		client:            client,
		machineTypeClient: &DefaultMachineTypeClient{},
		machineCapCache:   make(map[string]MachineTypeCap),
		submissionSession: newSubmissionSession(),
	}
}

func (g *GKEOrchestrator) SetExecutor(e k8s.Executor) {
	g.client.Executor = e
}

func (g *GKEOrchestrator) SetKubeClient(c k8s.KubeClient) {
	g.client.SetKubeClient(c)
	g.resetOwnedClusterAPICaches()
}

func (g *GKEOrchestrator) SetDynamicClient(c dynamic.Interface) {
	g.client.SetDynamicClient(c)
	g.resetOwnedClusterAPICaches()
}

func (g *GKEOrchestrator) HasAPIGroupVersion(groupVersion string) (bool, error) {
	return g.client.HasAPIGroupVersion(groupVersion)
}

func (g *GKEOrchestrator) DiscoverK8sInventory() (*k8s.Inventory, error) {
	return g.client.DiscoverK8sInventory()
}

func (g *GKEOrchestrator) GenerateGKENodeSelectorLabel(acceleratorType string) string {
	return g.client.GenerateGKENodeSelectorLabel(acceleratorType)
}

func (g *GKEOrchestrator) resetClusterContextCaches() {
	g.client.ResetContextCaches()
	g.resetOwnedClusterAPICaches()
	g.resetOwnedContextCaches()
}

func (g *GKEOrchestrator) newStorageManager() *k8s.StorageManager {
	if g.mode == orchestrator.TypeK8s {
		return g.client.NewStorageManager(nil)
	}
	return g.client.NewStorageManager(&gkeCloudMounts{g: g})
}

func (g *GKEOrchestrator) configureKubectl(clusterName, clusterLocation, projectID string) error {
	if g.mode == orchestrator.TypeK8s {
		return g.configureK8sKubectl(clusterName)
	}
	return g.configureGKEKubectl(clusterName, clusterLocation, projectID)
}

func (g *GKEOrchestrator) hasTPUSliceAPI() bool {
	if g.client.Inventory != nil {
		return g.client.HasTPUSliceAPI()
	}
	if g.mode != orchestrator.TypeK8s {
		return false
	}
	return g.client.HasTPUSliceAPI()
}

func (g *GKEOrchestrator) resolveGPUResourceName(computeType, machineType string, profile k8s.JobProfile) string {
	if g.mode == orchestrator.TypeK8s {
		return g.client.ResolveGPUResourceName(computeType, machineType, profile)
	}
	if res := k8s.NormalizeGPUResourceOrKeep(profile.GPUResourceName); res != "" {
		return res
	}
	return "nvidia.com/gpu"
}

func (g *GKEOrchestrator) shouldEnableTPUCommPort(isTPU, isPathways bool) bool {
	return g.mode == orchestrator.TypeK8s && g.client.ShouldEnableTPUCommPort(isTPU, isPathways)
}

func (g *GKEOrchestrator) isDynamicTPUSliceWorkload(job orchestrator.JobDefinition, isTPU bool) bool {
	return g.mode == orchestrator.TypeK8s && g.client.IsDynamicTPUSliceWorkload(job, isTPU)
}

func (g *GKEOrchestrator) configureK8sKubectl(clusterName string) error {
	err := g.client.ConfigureK8sContext(clusterName)
	g.resetOwnedClusterAPICaches()
	g.resetOwnedContextCaches()
	return err
}

// resetOwnedClusterAPICaches clears the cluster- and context-scoped API discovery and read caches GKEOrchestrator
// owns, without disturbing submission-wide add-on plans.
func (g *GKEOrchestrator) resetOwnedClusterAPICaches() {
	g.dynamicSlicingCache = make(map[string]bool)
	g.staticSlicingCache = make(map[string]bool)
	g.topologyCache = make(map[string]cachedTopology)
	g.discoveredTopologiesCache = make(map[string]map[string]bool)
	g.slicingTopologiesChecked = false
	g.slicingTopologiesDetected = false
	g.sliceAdmissionCheckChecked = false
	g.sliceAdmissionCheckDetected = false
	g.sliceAdmissionChecks = nil
}

// resetOwnedContextCaches clears the resource-policy cache GKEOrchestrator owns whenever kubectl switches contexts.
func (g *GKEOrchestrator) resetOwnedContextCaches() {
	g.resourcePolicyCache = make(map[string]resourcePolicyCacheEntry)
}

func (g *GKEOrchestrator) resetSubmissionSession() {
	g.submissionSession = newSubmissionSession()
	g.client.ResetSubmissionState()
}

// SubmitJob submits a job to the cluster. It processes the job definition,
// creates the required Kubernetes manifests (JobSet, or standalone batch/v1 Indexed Job when JobSet is absent),
// and applies them to the cluster.
func (g *GKEOrchestrator) SubmitJob(job orchestrator.JobDefinition) error {
	job.GKENamespace = strings.TrimSpace(job.GKENamespace)
	job.Pathways.RunSPSWorkload = strings.TrimSpace(job.Pathways.RunSPSWorkload)
	job.CPURequest = strings.TrimSpace(job.CPURequest)
	job.MemoryRequest = strings.TrimSpace(job.MemoryRequest)
	g.client.Namespace = job.GKENamespace
	g.resetSubmissionSession()
	logging.Info("Starting gcluster job submit workflow...")
	g.client.CustomTemplatesPath = job.GkeCustomTemplatesPath

	sm := g.newStorageManager()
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

	fullImageName, err := g.BuildContainerImage(job)
	if err != nil {
		return err
	}

	if err := g.generateAndSubmitManifests(job, fullImageName, profile, isDynamicSlicing, isStaticSlicing); err != nil {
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
	if job.IsPathwaysJob && g.mode != orchestrator.TypeK8s {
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
// the image build, so a missing TPU node image cache or an RBAC denial fails fast and PrepareManifestOptions sees
// the resolved image as explicit, and finally validates the MTC configuration.
func (g *GKEOrchestrator) pinTelemetryAndValidate(job *orchestrator.JobDefinition, isTPU bool) error {
	if err := g.validateJobConflicts(*job); err != nil {
		return err
	}
	telemetryImg, _, err := g.resolveTelemetryCollector(*job, isTPU)
	if err != nil {
		return err
	}
	job.MLDiagnosticsImage = telemetryImg
	return g.validateMTCConfig(job)
}

// validateSubmitLocalPreflight runs the checks that need no cluster access or image build: GKE-only flag
// rejection in TypeK8s, Tier-3 flag compatibility when GCLUSTER_DISABLE_JOBSET is set, mount syntax,
// ML Diagnostics flags, Pathways image resolution, and custom template parsing.
func (g *GKEOrchestrator) validateSubmitLocalPreflight(sm *k8s.StorageManager, job orchestrator.JobDefinition) error {
	if g.mode == orchestrator.TypeK8s {
		if err := orchestrator.ValidateK8sSubmitJob(job); err != nil {
			return err
		}
	} else if err := validateGKETPUNumNodes(job); err != nil {
		return err
	}
	if err := k8s.ValidateCPURequestPreflight(job.ComputeType, job.CPURequest, job.MemoryRequest, job.IsPathwaysJob || job.Pathways.HasMode(), config.IsKnownAccelerator(job.ComputeType), g.mode != orchestrator.TypeK8s); err != nil {
		return err
	}
	if !g.client.JobSetEnabled() {
		if err := g.validateGKETier3Flags(&job, false); err != nil {
			return err
		}
	}
	if err := sm.ValidateJobMounts(job.RawMounts, job.IsPathwaysJob, job.Pathways.ColocatedPythonSidecarImage != ""); err != nil {
		return err
	}
	if err := g.validateTelemetryFlags(job); err != nil {
		return err
	}
	if job.IsPathwaysJob && job.Pathways.RunSPSWorkload == "" {
		if err := validatePathwaysPreflight(job.Pathways); err != nil {
			return err
		}
	}
	return k8s.ValidateCustomWorkloadTemplates(g.client.CustomTemplatesPath, g.resolveWorkloadTemplateName(job))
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
	if g.mode == orchestrator.TypeK8s {
		g.printK8sSubmissionLinks(job)
	} else {
		g.printSubmissionLinks(job)
	}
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

func (g *GKEOrchestrator) generateAndSubmitManifests(job orchestrator.JobDefinition, fullImageName string, profile k8s.JobProfile, isDynamicSlicing, isStaticSlicing bool) error {
	return g.submitWorkloadTemplate(g.resolveWorkloadTemplateName(job), job, fullImageName, profile, isDynamicSlicing, isStaticSlicing)
}

// submitWorkloadTemplate renders and applies the manifest for tmplName. Every workload template has an explicit
// case; an unknown name is an internal error rather than a silent fallback to the JobSet path.
func (g *GKEOrchestrator) submitWorkloadTemplate(tmplName string, job orchestrator.JobDefinition, fullImageName string, profile k8s.JobProfile, isDynamicSlicing, isStaticSlicing bool) error {
	switch tmplName {
	case k8s.PathwaysJobSetTemplate:
		manifestContent, err := g.GeneratePathwaysManifest(job, fullImageName, profile, isDynamicSlicing, isStaticSlicing)
		if err != nil {
			return err
		}
		return g.ApplyManifest(manifestContent, job.DryRunManifest, job.WorkloadName)
	case k8s.JobSetTemplate:
		manifestOpts, err := g.PrepareManifestOptions(job, fullImageName, profile, isDynamicSlicing, isStaticSlicing)
		if err != nil {
			return err
		}
		return g.generateAndApplyManifest(manifestOpts, profile, job.DryRunManifest)
	case k8s.JobTemplate:
		manifestOpts, err := g.PrepareManifestOptions(job, fullImageName, profile, isDynamicSlicing, isStaticSlicing)
		if err != nil {
			return err
		}
		return g.generateAndApplyJobManifest(manifestOpts, profile, job.DryRunManifest, job.ClusterName, job.ProjectID)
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

func (g *GKEOrchestrator) validateJobConflicts(job orchestrator.JobDefinition) error {
	if job.DryRunManifest != "" {
		return nil
	}
	status, err := g.client.GetJobStatus(job.WorkloadName, g.mode == orchestrator.TypeK8s)
	if err != nil {
		return err
	}
	if status != "" {
		ns := cmp.Or(strings.TrimSpace(g.client.Namespace), strings.TrimSpace(job.GKENamespace))
		hint := g.client.FormatCancelCommand(job.WorkloadName, job.ClusterName, job.ClusterLocation, job.ProjectID, ns)
		if status == k8s.OrphanedTier3ServiceStatus {
			return fmt.Errorf("a leftover headless Service named '%s' from a previous job already exists in namespace '%s'. You can remove it using '%s' or resubmit this workload with a different name using '--name'", job.WorkloadName, ns, hint)
		}
		return fmt.Errorf("job with name '%s' already exists in state '%s'. You can cancel the existing job using '%s' or resubmit this workload with a different name using '--name'", job.WorkloadName, status, hint)
	}
	return nil
}

// ApplyManifest validates the workload manifest and either saves it to outputManifestPath or applies it to the
// cluster in g.client.Namespace. SubmitJob resolves g.client.Namespace (configureClusterEnvironment -> CurrentNamespace) before
// reaching this point; when it is empty, ApplyManifestYAML falls back to the pinned context's namespace, matching
// CurrentNamespace.
func (g *GKEOrchestrator) ApplyManifest(manifestContent, outputManifestPath, workloadName string) error {
	_, err := g.applyManifestWithTracking(manifestContent, outputManifestPath, workloadName)
	return err
}

func (g *GKEOrchestrator) applyManifestWithTracking(manifestContent, outputManifestPath, workloadName string) (applyAttempted bool, err error) {
	if err := ValidateJobSetManifest(manifestContent); err != nil {
		return false, err
	}
	if outputManifestPath != "" {
		logging.Info("Saving GKE manifest to %s", outputManifestPath)
		if err := os.WriteFile(outputManifestPath, []byte(manifestContent), 0644); err != nil {
			return false, fmt.Errorf("failed to write GKE manifest to file %s: %w", outputManifestPath, err)
		}
		logging.Info("GKE manifest saved successfully.")
		return false, nil
	}
	g.checkNamespaceResourcePolicies(manifestContent)
	// Submit will fail if a job with the same name already exists. The embedded workload templates render
	// metadata.namespace from the same resolved namespace, but a custom template extracted before that
	// existed may omit it, so pass g.client.Namespace to ApplyManifestYAML: unnamespaced objects adopt the resolved
	// namespace and any object declaring a conflicting namespace is rejected before writing.
	logging.Info("Applying GKE manifest to cluster...")
	if _, err := k8s.WriteGeneratedManifest([]byte(manifestContent), workloadName+".yaml"); err != nil {
		return false, fmt.Errorf("failed to apply GKE manifest: %w", err)
	}
	attempted, err := g.client.ApplyManifestYAML([]byte(manifestContent), strings.TrimSpace(g.client.Namespace))
	if err != nil {
		return attempted, fmt.Errorf("failed to apply GKE manifest: %w", err)
	}
	if err := g.verifyStorageGateways(manifestContent, workloadName); err != nil {
		return true, err
	}
	logging.Info("GKE workload deployed successfully.")
	return true, nil
}

func (g *GKEOrchestrator) prepareClusterAccess(job *orchestrator.JobDefinition) error {
	if g.mode == orchestrator.TypeK8s {
		logging.Info("Configuring kubectl for Kubernetes cluster '%s'...", job.ClusterName)
		if err := g.configureKubectl(job.ClusterName, job.ClusterLocation, job.ProjectID); err != nil {
			return err
		}
		_, err := g.client.DiscoverK8sInventory()
		return err
	}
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
		if err := g.ValidateClusterState(job); err != nil {
			return err
		}
	} else if g.mode == orchestrator.TypeK8s || g.client.IsEnvTruthy(k8s.DisableJobSetEnvVar) || g.client.IsEnvTruthy(k8s.DisableKueueEnvVar) || g.client.IsAirGapped() {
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

func (g *GKEOrchestrator) resolveBuildTargetNamespace(explicitNS, clusterName, location, projectID string, dryRun bool) (string, error) {
	if ns := strings.TrimSpace(explicitNS); ns != "" {
		return ns, nil
	}
	ns, err := g.client.CurrentNamespace(clusterName, location, projectID)
	if err != nil {
		if dryRun {
			return "default", nil
		}
		return "", fmt.Errorf("failed to resolve target namespace for image build: %w", err)
	}
	return ns, nil
}

func (g *GKEOrchestrator) BuildContainerImage(job orchestrator.JobDefinition) (string, error) {
	if job.Pathways.Headless || job.Pathways.DeploySPS {
		return "", nil
	}
	if job.DryRunManifest != "" {
		if job.BaseImage != "" {
			logging.Info("[Dry Run] Skipping Crane build, generating predicted URI...")
			targetNS, err := g.resolveBuildTargetNamespace(job.GKENamespace, job.ClusterName, job.ClusterLocation, job.ProjectID, true)
			if err != nil {
				return "", err
			}
			return imagebuilder.GenerateImageName(job.ProjectID, job.ClusterLocation, targetNS, job.WorkloadName, job.BaseImage, "")
		}
		if job.ImageName != "" {
			logging.Info("[Dry Run] Using pre-existing container image: %s", job.ImageName)
			return job.ImageName, nil
		}
	}

	if job.BaseImage != "" {
		logging.Info("Building container image using Crane (Go implementation) on top of %s...", job.BaseImage)

		targetNS, err := g.resolveBuildTargetNamespace(job.GKENamespace, job.ClusterName, job.ClusterLocation, job.ProjectID, false)
		if err != nil {
			return "", err
		}

		ignorePatterns := []string{
			".git", ".terraform", ".ghpc", ".ansible", "vendor", "bin", "pkg", "node_modules", "*.log", "tmp/", ".DS_Store", "__pycache__",
		}

		ignoreMatcher, err := imagebuilder.ReadDockerignorePatterns(job.BuildContext, ignorePatterns)
		if err != nil {
			return "", fmt.Errorf("failed to read .dockerignore patterns: %w", err)
		}

		fullImageName, err := imagebuilder.BuildContainerImageFromBaseImage(
			job.ProjectID,
			job.ClusterLocation,
			targetNS,
			job.WorkloadName,
			job.BaseImage,
			job.BuildContext,
			job.Platform,
			ignoreMatcher,
		)
		if err != nil {
			return "", fmt.Errorf("crane-based image build failed: %w", err)
		}
		logging.Info("Built image will be available at: %s", fullImageName)
		return fullImageName, nil
	} else if job.ImageName != "" {
		logging.Info("Using pre-existing container image: %s", job.ImageName)
		return job.ImageName, nil
	}
	return "", fmt.Errorf("either --image or --base-image must be provided")
}

func (g *GKEOrchestrator) generateAndApplyManifest(opts k8s.ManifestOptions, profile k8s.JobProfile, outputManifestPath string) error {
	logging.Info("Generating GKE manifest...")
	gkeManifestContent, err := g.GenerateGKEManifest(opts, profile)
	if err != nil {
		return fmt.Errorf("failed to generate GKE manifest: %w", err)
	}

	return g.ApplyManifest(gkeManifestContent, outputManifestPath, opts.WorkloadName)
}

func (g *GKEOrchestrator) generateAndApplyJobManifest(opts k8s.ManifestOptions, profile k8s.JobProfile, outputManifestPath, clusterName, projectID string) error {
	logging.Info("Generating standalone batch/v1 Indexed Job manifest...")
	jobManifestContent, err := g.GenerateJobManifest(opts, profile)
	if err != nil {
		return fmt.Errorf("failed to generate batch/v1 Job manifest: %w", err)
	}

	resolvedProject := cmp.Or(strings.TrimSpace(projectID), strings.TrimSpace(g.projectID))
	applyAttempted, err := g.applyManifestWithTracking(jobManifestContent, outputManifestPath, opts.WorkloadName)
	if err != nil {
		if applyAttempted && outputManifestPath == "" {
			g.client.RollbackPartialBatchJobService(opts.WorkloadName, clusterName, opts.ClusterLocation, resolvedProject)
		}
		return err
	}
	if outputManifestPath == "" {
		g.client.AttachBatchJobServiceOwnerRefWithTarget(opts.WorkloadName, clusterName, opts.ClusterLocation, resolvedProject)
	}
	return nil
}

// isGKE reports whether this orchestrator targets a GKE cluster in projectID.
func (g *GKEOrchestrator) isGKE(projectID string) bool {
	return g.mode == orchestrator.TypeGKE || (g.mode == "" && (strings.TrimSpace(g.projectID) != "" || strings.TrimSpace(projectID) != ""))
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
		ns = "default"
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
