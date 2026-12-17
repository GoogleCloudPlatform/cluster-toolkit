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

package k8s

import (
	"cmp"
	"fmt"
	"hpc-toolkit/pkg/hardware"
	"hpc-toolkit/pkg/imagebuilder"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"strings"
	"sync"
)

var registerProvidersOnce sync.Once

func init() {
	RegisterProviders()
}

// RegisterProviders registers the generic Kubernetes orchestrator provider once.
func RegisterProviders() {
	registerProvidersOnce.Do(func() {
		orchestrator.RegisterProvider(orchestrator.ProviderSpec{
			Type:          orchestrator.TypeK8s,
			Prerequisites: []orchestrator.PrereqKind{orchestrator.PrereqKubectl},
			Factory:       newDetectedOrchestrator,
		})
	})
}

// NewOrchestrator constructs a generic Kubernetes job orchestrator.
func NewOrchestrator() *Orchestrator {
	c := NewClient(nil)
	c.EnableTPUSliceProbe = true
	return &Orchestrator{
		client: c,
	}
}

func newDetectedOrchestrator(det orchestrator.Detection) orchestrator.JobOrchestrator {
	o := NewOrchestrator()
	o.client.SetContext(det.KubeContext)
	o.client.KubeCluster = strings.TrimSpace(det.ClusterName)
	return o
}

// Initialize validates no cloud metadata for generic Kubernetes and returns location unchanged.
func (o *Orchestrator) Initialize(_, location, _ string) (string, error) {
	return location, nil
}

// SubmitJob validates, renders, and applies a workload manifest on a generic Kubernetes cluster.
func (o *Orchestrator) SubmitJob(job orchestrator.JobDefinition) error {
	job.GKENamespace = strings.TrimSpace(job.GKENamespace)
	job.CPURequest = strings.TrimSpace(job.CPURequest)
	job.MemoryRequest = strings.TrimSpace(job.MemoryRequest)
	o.client.Namespace = job.GKENamespace
	o.client.ResetSubmissionState()
	logging.Info("Starting gcluster job submit workflow...")
	o.client.CustomTemplatesPath = job.GkeCustomTemplatesPath

	sm := o.client.NewStorageManager(nil)
	if err := o.validateSubmitLocalPreflight(sm, job); err != nil {
		return err
	}
	if err := o.initializeJobSubmission(&job); err != nil {
		return err
	}

	profile, err := o.client.resolveK8sHardwareWithCPUValidation(&job)
	if err != nil {
		return err
	}
	if err := o.validatePostHardwareChecks(sm, &job, profile); err != nil {
		return err
	}
	if err := o.ensureJobQueueCoverage(job, profile); err != nil {
		return err
	}

	fullImageName, err := o.client.BuildContainerImage(job)
	if err != nil {
		return err
	}
	if err := o.generateAndSubmitManifests(job, fullImageName, profile); err != nil {
		return err
	}
	if err := o.finishJobSubmission(job); err != nil {
		return err
	}

	logging.Info("gcluster job submit workflow completed.")
	return nil
}

// ListJobs retrieves a list of jobs in the cluster filtered by opts.
func (o *Orchestrator) ListJobs(opts orchestrator.ListOptions) ([]orchestrator.JobStatus, error) {
	o.client.Namespace = strings.TrimSpace(opts.GKENamespace)
	logging.Info("Listing jobs in cluster '%s'...", opts.ClusterName)
	if err := o.client.configureK8sContext(opts.ClusterName); err != nil {
		return nil, err
	}
	return o.client.ListJobs(opts)
}

// CancelJob deletes a job from the cluster by name, waits for any owned dynamic TPU slices to tear down,
// and reclaims unused gcluster-managed NFS storage gateways.
func (o *Orchestrator) CancelJob(name string, opts orchestrator.CancelOptions) error {
	o.client.Namespace = strings.TrimSpace(opts.GKENamespace)
	if err := o.client.configureK8sContext(opts.ClusterName); err != nil {
		return err
	}
	return o.client.CancelJob(name, opts, CancelConfig{})
}

// GetJobLogs fetches the logs for a specific job in the cluster.
func (o *Orchestrator) GetJobLogs(name string, opts orchestrator.LogsOptions) (string, error) {
	o.client.Namespace = strings.TrimSpace(opts.GKENamespace)
	logging.Info("Fetching logs for job '%s' in cluster '%s'...", name, opts.ClusterName)
	if err := o.client.configureK8sContext(opts.ClusterName); err != nil {
		return "", err
	}
	return o.client.GetJobLogs(name, opts)
}

// InspectCluster runs generic Kubernetes diagnostic checks and writes them to a log file.
func (o *Orchestrator) InspectCluster(opts orchestrator.InspectOptions) error {
	o.client.Namespace = strings.TrimSpace(opts.GKENamespace)
	if filter := strings.TrimSpace(opts.Filter); filter != "" {
		return fmt.Errorf("--filter=%s is not supported in Kubernetes (k8s) mode", filter)
	}
	if err := o.client.configureK8sContext(opts.ClusterName); err != nil {
		return fmt.Errorf("failed to configure kubectl: %w", err)
	}
	if err := o.client.verifyClusterReachable(); err != nil {
		return err
	}
	targetNamespace, err := o.client.CurrentNamespace(opts.ClusterName, opts.ClusterLocation, opts.ProjectID)
	if err != nil {
		return err
	}
	file, outputTarget, filePath, err := OpenInspectOutput(opts, ".log")
	if err != nil {
		return err
	}
	defer func() {
		_ = file.Close()
	}()

	_, _ = fmt.Fprintf(outputTarget, "==================\nGCLUSTER INSPECT OUTPUT:\n==================\n\n")
	hasJobSet := o.client.HasJobSetInstalled()
	writer := o.client.NewInspectWriter(outputTarget)
	hasKueue := o.client.HasKueueInstalled()
	o.client.WriteClusterDiagnostics(writer, opts, targetNamespace, hasKueue, hasJobSet, o.client.HasTPUSliceAPI())

	logging.Info("Cluster inspection report saved to %s", filePath)
	return nil
}

// validateClusterState runs cluster-specific pre-submit validations (target namespace, PriorityClass, add-ons).
func (o *Orchestrator) validateClusterState(job *orchestrator.JobDefinition) error {
	if err := o.client.ValidateTargetNamespaceExists(job.ClusterName, job.ClusterLocation, job.ProjectID); err != nil {
		return err
	}
	if job.PriorityClassName != "" {
		if err := o.client.validateK8sPriorityClass(job.PriorityClassName); err != nil {
			return err
		}
	}
	return o.client.resolveClusterAddons(job, false, AddonPolicy{})
}

// applyManifest validates the workload manifest and either saves it to outputManifestPath or applies it to the cluster.
func (o *Orchestrator) applyManifest(manifestContent, outputManifestPath, workloadName string) error {
	_, err := o.client.ApplyWorkloadManifestWithTracking(manifestContent, outputManifestPath, workloadName, "Kubernetes", nil)
	return err
}

func (o *Orchestrator) resolveWorkloadTemplateName() string {
	if !o.client.JobSetEnabled() {
		return JobTemplate
	}
	return JobSetTemplate
}

func (o *Orchestrator) validateSubmitLocalPreflight(sm *StorageManager, job orchestrator.JobDefinition) error {
	if err := orchestrator.ValidateK8sSubmitJob(job); err != nil {
		return err
	}
	if err := ValidateCPURequestPreflight(job.ComputeType, job.CPURequest, job.MemoryRequest, false, hardware.IsKnownAccelerator(job.ComputeType), false); err != nil {
		return err
	}
	if !o.client.JobSetEnabled() {
		if err := o.client.ValidateTier3FlagsWithWarn(&job, false); err != nil {
			return err
		}
	}
	if err := sm.ValidateJobMounts(job.RawMounts); err != nil {
		return err
	}
	if err := ValidateK8sTelemetryFlags(job); err != nil {
		return err
	}
	return ValidateCustomWorkloadTemplates(o.client.CustomTemplatesPath, o.resolveWorkloadTemplateName())
}

func (o *Orchestrator) initializeJobSubmission(job *orchestrator.JobDefinition) error {
	logging.Info("Configuring kubectl for Kubernetes cluster '%s'...", job.ClusterName)
	if err := o.client.configureK8sContext(job.ClusterName); err != nil {
		return err
	}
	if _, err := o.client.discoverK8sInventory(); err != nil {
		return err
	}

	if job.DryRunManifest == "" {
		if err := o.validateClusterState(job); err != nil {
			return err
		}
	} else {
		if err := o.client.resolveClusterAddons(job, true, AddonPolicy{}); err != nil {
			return err
		}
	}
	if err := o.client.ValidateTier3FlagsWithWarn(job, true); err != nil {
		return err
	}
	if err := o.validateResolvedCustomTemplate(); err != nil {
		return err
	}
	return o.configureClusterEnvironment(job)
}

func (o *Orchestrator) validateResolvedCustomTemplate() error {
	if o.client.CustomTemplatesPath == "" || o.client.IsEnvTruthy(DisableJobSetEnvVar) {
		return nil
	}
	resolved := o.resolveWorkloadTemplateName()
	if resolved == JobSetTemplate {
		return nil
	}
	return ValidateCustomWorkloadTemplates(o.client.CustomTemplatesPath, resolved)
}

func (o *Orchestrator) configureClusterEnvironment(job *orchestrator.JobDefinition) error {
	ns, err := o.client.CurrentNamespace(job.ClusterName, job.ClusterLocation, job.ProjectID)
	if err != nil {
		return err
	}
	if o.client.ClearQueueIfKueueDisabled(job) {
		return nil
	}
	return o.client.configureK8sKueueEnvironment(job, ns)
}

func (o *Orchestrator) validatePostHardwareChecks(sm *StorageManager, job *orchestrator.JobDefinition, profile JobProfile) error {
	if err := o.validateTier3Workload(job, profile.IsTPU); err != nil {
		return err
	}
	if err := sm.ValidateClusterMounts(*job); err != nil {
		return err
	}
	if err := o.client.ValidateJobConflicts(*job, true); err != nil {
		return err
	}
	telemetryImg, _, err := o.client.resolveK8sTelemetryCollector(*job, profile.IsTPU)
	if err != nil {
		return err
	}
	job.MLDiagnosticsImage = telemetryImg
	return nil
}

func (o *Orchestrator) validateTier3Workload(job *orchestrator.JobDefinition, isTPU bool) error {
	if err := o.client.ValidateTier3FlagsWithWarn(job, false); err != nil {
		return err
	}
	if o.client.JobSetEnabled() || !isTPU || o.client.labelScheme() != SchemeGKE {
		return nil
	}
	return ValidateGKEMultiHostTier3(job)
}

func queueCoverageNeeds(job orchestrator.JobDefinition, profile JobProfile) (needCPU, needMem bool) {
	needCPU = job.CPURequest != "" || (profile.IsCPUMachine && job.MemoryRequest == "")
	needMem = job.MemoryRequest != ""
	return needCPU, needMem
}

func (o *Orchestrator) ensureJobQueueCoverage(job orchestrator.JobDefinition, profile JobProfile) error {
	if job.DryRunManifest != "" || !o.client.KueueEnabled() || strings.TrimSpace(job.KueueQueueName) == "" {
		return nil
	}
	needCPU, needMem := queueCoverageNeeds(job, profile)
	if !needCPU && !needMem {
		return nil
	}
	cqName, err := o.client.GetClusterQueueName(job.KueueQueueName, o.client.Namespace)
	if err != nil || cqName == "" {
		return err
	}
	missingCPU, missingMem, _, cqObj, err := o.client.CheckClusterQueueCoverage(cqName, needCPU, needMem)
	if err != nil {
		return err
	}
	if !missingCPU && !missingMem {
		if cqObj != nil {
			logging.Info("Kueue ClusterQueue '%s' covers required resources.", cqName)
		}
		return nil
	}
	missingDesc := RequiredResourceLabel(missingCPU, missingMem)
	inspectCmd := KubectlCommandLine(o.client.KubeContext, "get", "clusterqueue", cqName, "-o", "yaml")
	return fmt.Errorf("ClusterQueue '%s' is missing required resource coverage for %s; inspect it with '%s' and add %s to spec.resourceGroups[].coveredResources with flavor quotas", cqName, missingDesc, inspectCmd, missingDesc)
}

func (o *Orchestrator) generateAndSubmitManifests(job orchestrator.JobDefinition, fullImageName string, profile JobProfile) error {
	manifestOpts, err := o.prepareManifestOptions(job, fullImageName, profile)
	if err != nil {
		return err
	}
	switch tmplName := o.resolveWorkloadTemplateName(); tmplName {
	case JobSetTemplate:
		return o.generateAndApplyJobSetManifest(manifestOpts, profile, job.DryRunManifest)
	case JobTemplate:
		return o.generateAndApplyJobManifest(manifestOpts, profile, job.DryRunManifest)
	default:
		return fmt.Errorf("internal error: no manifest generator is wired for workload template %q", tmplName)
	}
}

func (o *Orchestrator) generateAndApplyJobSetManifest(opts ManifestOptions, profile JobProfile, outputManifestPath string) error {
	logging.Info("Generating Kubernetes manifest...")
	manifestContent, err := o.generateJobSetManifest(opts, profile)
	if err != nil {
		return fmt.Errorf("failed to generate Kubernetes manifest: %w", err)
	}
	return o.applyManifest(manifestContent, outputManifestPath, opts.WorkloadName)
}

func (o *Orchestrator) generateAndApplyJobManifest(opts ManifestOptions, profile JobProfile, outputManifestPath string) error {
	logging.Info("Generating standalone batch/v1 Indexed Job manifest...")
	jobManifestContent, err := o.generateJobManifest(opts, profile)
	if err != nil {
		return fmt.Errorf("failed to generate batch/v1 Job manifest: %w", err)
	}
	applyAttempted, err := o.client.ApplyWorkloadManifestWithTracking(jobManifestContent, outputManifestPath, opts.WorkloadName, "Kubernetes", nil)
	if err != nil {
		if applyAttempted && outputManifestPath == "" {
			o.client.RollbackPartialBatchJobService(opts.WorkloadName, opts.ClusterName, opts.ClusterLocation, strings.TrimSpace(opts.ProjectID))
		}
		return err
	}
	if outputManifestPath == "" {
		o.client.AttachBatchJobServiceOwnerRefWithTarget(opts.WorkloadName, opts.ClusterName, opts.ClusterLocation, strings.TrimSpace(opts.ProjectID))
	}
	return nil
}

func (o *Orchestrator) finishJobSubmission(job orchestrator.JobDefinition) error {
	if job.DryRunManifest != "" {
		return nil
	}
	o.printSubmissionLinks(job)
	if job.AwaitJobCompletion {
		return o.client.AwaitCompletion(job.WorkloadName, job.ClusterName, job.ClusterLocation, job.ProjectID, job.Timeout, strings.TrimSpace(job.KueueQueueName) != "")
	}
	return nil
}

func (o *Orchestrator) printSubmissionLinks(job orchestrator.JobDefinition) {
	flags := o.client.jobCLIFlags(job.ClusterName, job.GKENamespace)
	logging.Info("Workload '%s' submitted. Run 'gcluster job logs %s%s' to stream logs or 'gcluster job inspect --name %s%s' for diagnostics.",
		job.WorkloadName, job.WorkloadName, flags, job.WorkloadName, flags)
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

func (c *Client) resolveBuildTargetNamespace(explicitNS, clusterName, location, projectID string, dryRun bool) (string, error) {
	if ns := strings.TrimSpace(explicitNS); ns != "" {
		return ns, nil
	}
	ns, err := c.CurrentNamespace(clusterName, location, projectID)
	if err != nil {
		if dryRun {
			return "default", nil
		}
		return "", fmt.Errorf("failed to resolve target namespace for image build: %w", err)
	}
	return ns, nil
}

// BuildContainerImage returns the pre-existing image or builds an image on top of job.BaseImage via Crane.
func (c *Client) BuildContainerImage(job orchestrator.JobDefinition) (string, error) {
	if job.DryRunManifest != "" {
		if job.BaseImage != "" {
			logging.Info("[Dry Run] Skipping Crane build, generating predicted URI...")
			targetNS, err := c.resolveBuildTargetNamespace(job.GKENamespace, job.ClusterName, job.ClusterLocation, job.ProjectID, true)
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

		targetNS, err := c.resolveBuildTargetNamespace(job.GKENamespace, job.ClusterName, job.ClusterLocation, job.ProjectID, false)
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
