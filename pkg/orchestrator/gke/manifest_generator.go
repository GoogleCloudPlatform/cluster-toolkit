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
	"bytes"
	"cmp"
	"fmt"
	"hpc-toolkit/pkg/hardware"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/k8s"
	"maps"
	"math"
	"path"
	"slices"
	"strconv"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	k8syaml "sigs.k8s.io/yaml"
)

const (
	pathwaysTemplateExtractHint = "If you use --gke-custom-templates-path, re-extract pathways_jobset.tmpl and base.tmpl with '" + k8s.TemplateExtractCmd + "' and merge your customizations"
	// minPathwaysWorkerRestartsPerVM is the per-VM floor of the worker Job backoffLimit; see pathwaysWorkerBackoffLimit.
	minPathwaysWorkerRestartsPerVM = 4
)

// generateGKEManifest generates the Kubernetes JobSet manifest for a standard GKE workload.
func (g *GKEOrchestrator) generateGKEManifest(opts k8s.ManifestOptions, profile k8s.JobProfile) (string, error) {
	var coordHost string
	if opts.WorkloadName != "" {
		coordHost = fmt.Sprintf("%s-main-job-0-0.%s", opts.WorkloadName, opts.WorkloadName)
	}
	return g.generateWorkloadManifest(opts, profile, k8s.JobSetTemplate, coordHost, "")
}

// generateJobManifest generates a headless Service and batch/v1 Indexed Job manifest for single-slice workloads.
func (g *GKEOrchestrator) generateJobManifest(opts k8s.ManifestOptions, profile k8s.JobProfile) (string, error) {
	if opts.NumSlices > 1 {
		return "", fmt.Errorf("multi-slice workloads (numSlices=%d) require JobSet and cannot be rendered with job.tmpl", opts.NumSlices)
	}
	var coordHost string
	if opts.WorkloadName != "" {
		coordHost = fmt.Sprintf("%s-0.%s", opts.WorkloadName, opts.WorkloadName)
	}
	return g.generateWorkloadManifest(opts, profile, k8s.JobTemplate, coordHost, opts.WorkloadName)
}

func (g *GKEOrchestrator) generateWorkloadManifest(opts k8s.ManifestOptions, profile k8s.JobProfile, tmplName, coordinatorHost, subdomain string) (string, error) {
	opts.IsCPUMachine = opts.IsCPUMachine || profile.IsCPUMachine
	profile.IsCPUMachine = opts.IsCPUMachine
	opts.CPURequest = strings.TrimSpace(opts.CPURequest)
	opts.MemoryRequest = strings.TrimSpace(opts.MemoryRequest)

	resourcesString, isTPU, isGPU, err := g.resolveWorkloadResourcesYAML(opts, profile, 16)
	if err != nil {
		return "", err
	}

	cmdSlice := k8s.WorkloadContainerCommand(opts.CommandToRun)
	opts.Env = k8s.WithCoordinatorEnv(coordinatorHost, opts.Env)
	data := g.prepareJobSetTemplateData(opts, cmdSlice, resourcesString, isTPU, isGPU)
	data.Subdomain = subdomain

	return k8s.RenderAndValidateWorkloadManifest(g.client.CustomTemplatesPath, tmplName, data, opts)
}

func (g *GKEOrchestrator) resolveWorkloadResourcesYAML(opts k8s.ManifestOptions, profile k8s.JobProfile, indent int) (string, bool, bool, error) {
	if opts.CPURequest != "" || opts.MemoryRequest != "" {
		if !opts.IsCPUMachine {
			return "", false, false, fmt.Errorf("--cpu and --memory are only supported for CPU workloads, not accelerator machine type %q", cmp.Or(opts.MachineType, opts.ComputeType))
		}
		resourcesString, err := k8s.BuildFractionalCPUResources(opts.CPURequest, opts.MemoryRequest, indent)
		return resourcesString, false, false, err
	}
	cpuLimit, memoryLimit, gpuLimit, tpuLimit, err := g.calculateResourceLimits(opts, profile)
	if err != nil {
		return "", false, false, fmt.Errorf("failed to calculate resource limits: %w", err)
	}
	resourcesString, err := k8s.BuildLimitResources(cpuLimit, memoryLimit, gpuLimit, "", tpuLimit, indent)
	return resourcesString, tpuLimit != "", gpuLimit != "", err
}

func isManifestTPU(computeType, machineType string, profile k8s.JobProfile) bool {
	return profile.IsTPU || hardware.IsTPU(machineType) || hardware.IsTPU(computeType)
}

func (g *GKEOrchestrator) buildSchedulingOptions(job orchestrator.JobDefinition, profile k8s.JobProfile, originalAccelType string, isDynamicSlicing, isStaticSlicing bool) gkeSchedulingOptions {
	pinCPU := g.shouldPinCPUMachine(profile.IsCPUMachine, job.CPURequest, job.MemoryRequest, job.GKENAPProvisioning, job.GKENAPReservation, job.MachineType)
	schedOpts := gkeSchedulingOptions{
		SchedulingOptions: k8s.SchedulingOptions{
			NodeAffinityLabels:  job.NodeConstraint,
			Topology:            job.Topology,
			IsDynamicSlicing:    isDynamicSlicing,
			IsStaticSlicing:     isStaticSlicing,
			MachineType:         job.MachineType,
			IsTPU:               isManifestTPU(originalAccelType, job.MachineType, profile),
			PinCPUMachine:       pinCPU,
			ExcludeAccelerators: profile.IsCPUMachine && !job.IsPathwaysJob,
		},
		PlacementPolicy:   job.PlacementPolicy,
		IsNAP:             job.GKENAPProvisioning != "",
		ClusterNAPEnabled: g.napEnabled,
	}
	g.applyCPUHeadPoolAvoidance(&schedOpts.SchedulingOptions, job.GKENAPProvisioning, job.GKENAPReservation, job.DryRunManifest != "")
	return schedOpts
}

// prepareManifestOptions resolves scheduling, storage, pull-secret, and telemetry options for GKE manifest rendering.
func (g *GKEOrchestrator) prepareManifestOptions(job orchestrator.JobDefinition, fullImageName string, profile k8s.JobProfile, isDynamicSlicing bool, isStaticSlicing bool) (k8s.ManifestOptions, error) {
	job.CPURequest = strings.TrimSpace(job.CPURequest)
	job.MemoryRequest = strings.TrimSpace(job.MemoryRequest)
	job.Topology = strings.ToLower(strings.TrimSpace(job.Topology))
	originalAccelType := job.ComputeType

	schedOpts := g.buildSchedulingOptions(job, profile, originalAccelType, isDynamicSlicing, isStaticSlicing)

	pathwaysInstanceType := derivePathwaysInstanceType(k8s.GenerateGKENodeSelectorLabel(originalAccelType), job.MachineType, originalAccelType, schedOpts.Topology)

	telemetryImg, telemetryPort, err := resolveTelemetryCollector(job, schedOpts.IsTPU, g.client.Getenv())
	if err != nil {
		return k8s.ManifestOptions{}, err
	}

	if job.ImagePullSecrets, err = g.resolveImagePullSecrets(job, fullImageName, telemetryImg); err != nil {
		return k8s.ManifestOptions{}, err
	}

	opts := k8s.ManifestOptions{
		IsDynamicSlicing:              isDynamicSlicing,
		IsStaticSlicing:               isStaticSlicing,
		WorkloadName:                  job.WorkloadName,
		FullImageName:                 fullImageName,
		CommandToRun:                  job.CommandToRun,
		ComputeType:                   job.ComputeType,
		MachineType:                   job.MachineType,
		CPURequest:                    job.CPURequest,
		MemoryRequest:                 job.MemoryRequest,
		IsCPUMachine:                  profile.IsCPUMachine,
		PathwaysInstanceType:          pathwaysInstanceType,
		ProjectID:                     job.ProjectID,
		ClusterName:                   job.ClusterName,
		ClusterLocation:               job.ClusterLocation,
		KueueQueueName:                job.KueueQueueName,
		NumSlices:                     job.NumSlices,
		NodesPerSlice:                 job.NodesPerSlice,
		MaxRestarts:                   job.MaxRestarts,
		TtlSecondsAfterFinished:       job.TtlSecondsAfterFinished,
		TerminationGracePeriodSeconds: job.TerminationGracePeriodSeconds,
		ServiceAccountName:            job.ServiceAccountName,
		NodeConstraint:                job.NodeConstraint,
		SchedulerName:                 strings.TrimSpace(job.GKEScheduler),
		PriorityClassName:             job.PriorityClassName,
		Topology:                      schedOpts.Topology,
		Verbose:                       job.Verbose,
		Env:                           job.Env,
		IsPathwaysJob:                 job.IsPathwaysJob,
		Pathways:                      job.Pathways,
		MLDiagnosticsEnabled:          job.MLDiagnosticsEnabled,
		TelemetryCollectorImage:       telemetryImg,
		TelemetryCollectorPort:        telemetryPort,
		GKEMTCEnabled:                 job.GKEMTCEnabled,
		GKEMTCRamdiskDirectory:        job.GKEMTCRamdiskDirectory,
	}
	// Single injection point for the telemetry env defaults; the renderers read opts.Env / opts.Pathways.WorkerEnv as is.
	if opts.TelemetryCollectorImage != "" {
		if opts.IsPathwaysJob {
			opts.Pathways.WorkerEnv = k8s.WithTelemetryEnv(opts.Pathways.WorkerEnv)
		} else {
			opts.Env = k8s.WithTelemetryEnv(opts.Env)
		}
	}

	if err := g.fillManifestStrings(&opts, schedOpts, job, profile); err != nil {
		return k8s.ManifestOptions{}, err
	}

	sm := g.storageManager()
	mountInfos, manifests, err := sm.ProcessMounts(job.RawMounts, job)
	if err != nil {
		return k8s.ManifestOptions{}, err
	}
	opts.AdditionalManifests = manifests

	addVolumeOptions(&opts, mountInfos)
	if opts.IsFractionalCPU() {
		warnFractionalCPUOptions(cmp.Or(opts.MachineType, opts.ComputeType), opts.CPURequest, opts.MemoryRequest, opts.GCSFuseEnabled, profile.CapacityCount, profile.MemoryMb)
	}

	g.applySchedulingGatesAndParallelism(&opts, profile, job)

	podFailurePolicyStr, err := k8s.GeneratePodFailurePolicy(job.RestartOnExitCodes, podFailurePolicyContainers(opts)...)
	if err != nil {
		return k8s.ManifestOptions{}, err
	}
	opts.PodFailurePolicy = k8s.IndentYAML(podFailurePolicyStr, 12)

	return opts, nil
}

func (g *GKEOrchestrator) applySchedulingGatesAndParallelism(opts *k8s.ManifestOptions, profile k8s.JobProfile, job orchestrator.JobDefinition) {
	isTPU := isManifestTPU(job.ComputeType, job.MachineType, profile)
	isGPU := !opts.IsCPUMachine && !isTPU
	if isGPU && opts.SchedulerName == "gke.io/topology-aware-auto" {
		opts.SchedulingGates = k8s.IndentYAML("schedulingGates:\n  - name: "+strconv.Quote("gke.io/topology-aware-auto-"+opts.WorkloadName), 14)
		opts.SchedulerName = ""
	}
	opts.ParallelContainers = g.resolveParallelContainerCount(job)
}

// podFailurePolicyContainers returns the container names the --restart-on-exit-codes rules are scoped to, so
// that only the workload's exit code decides the outcome.
func podFailurePolicyContainers(opts k8s.ManifestOptions) []string {
	if opts.IsPathwaysJob {
		if opts.Pathways.RunsWorkloadContainer() {
			return []string{"workload-container"}
		}
		return nil
	}
	return k8s.WorkloadContainerNames(opts.ParallelContainers)
}

func derivePathwaysInstanceType(gkeLabel, machineType, accelType, topology string) string {
	normalizedLabel := gkeLabel
	if strings.Contains(gkeLabel, "v5-lite") {
		normalizedLabel = strings.ReplaceAll(gkeLabel, "v5-lite", "v5e")
	} else if strings.Contains(gkeLabel, "v5p") {
		normalizedLabel = strings.ReplaceAll(gkeLabel, "v5p", "v5")
	}
	pathwaysPlatform := strings.ReplaceAll(normalizedLabel, "-podslice", "")
	pathwaysPlatform = strings.ReplaceAll(pathwaysPlatform, "-slice", "")
	pathwaysPlatform = strings.ReplaceAll(pathwaysPlatform, "-", "")
	if (pathwaysPlatform == "tpuv6e" || pathwaysPlatform == "tpuv5e") &&
		(strings.HasSuffix(machineType, "-8t") || strings.HasSuffix(accelType, "-8t")) {
		pathwaysPlatform += "1t"
	}
	return fmt.Sprintf("%s:%s", pathwaysPlatform, topology)
}

func (g *GKEOrchestrator) fillManifestStrings(opts *k8s.ManifestOptions, schedOpts gkeSchedulingOptions, job orchestrator.JobDefinition, profile k8s.JobProfile) error {
	nodeSelectorStr, err := g.buildNodeSelectorWithProfile(schedOpts, job, profile)
	if err != nil {
		return err
	}
	opts.NodeSelector = nodeSelectorStr

	affinityStr, err := k8s.BuildAffinityYAML(schedOpts.SchedulingOptions)
	if err != nil {
		return err
	}
	opts.Affinity = affinityStr

	if imagePullSecretsStr := k8s.GenerateImagePullSecrets(job.ImagePullSecrets); imagePullSecretsStr != "" {
		opts.ImagePullSecrets = k8s.IndentYAML(imagePullSecretsStr, 16)
	}

	opts.TopologyAnnotation = g.buildTopologyAnnotation(*opts)

	tolerationsStr, err := g.resolveTolerationsForWorkload(job.MachineType, job.GKENAPProvisioning, job.GKENAPReservation, 16)
	if err != nil {
		return err
	}
	opts.Tolerations = tolerationsStr

	return nil
}

func (g *GKEOrchestrator) resolveReservationTolerations(machineType, reservationName string) []corev1.Toleration {
	var tolerations []corev1.Toleration
	res := parseReservationURI(reservationName)
	// Always add the standard GKE reservation toleration to support NAP where the node pool may not exist yet
	tolerations = append(tolerations, corev1.Toleration{
		Key:      "cloud.google.com/reservation-name",
		Operator: corev1.TolerationOpEqual,
		Value:    res.Name,
		Effect:   corev1.TaintEffectNoSchedule,
	})

	for _, np := range g.clusterDesc.NodePools {
		if !strings.EqualFold(np.Config.MachineType, machineType) || !poolMatchesReservation(np.Config, reservationName) {
			continue
		}
		for _, t := range np.Config.Taints {
			tol := corev1.Toleration{
				Key:      t.Key,
				Value:    t.Value,
				Effect:   normalizeGKETaintEffect(t.Effect),
				Operator: corev1.TolerationOpEqual,
			}
			if !slices.Contains(tolerations, tol) {
				tolerations = append(tolerations, tol)
			}
		}
	}
	return tolerations
}

func (g *GKEOrchestrator) resolveTolerationsForWorkload(acceleratorType, consumptionModel, reservationName string, indent int) (string, error) {
	tolerations := slices.Clone(k8s.GetTolerations(acceleratorType))

	switch consumptionModel {
	case "spot":
		tolerations = append(tolerations, corev1.Toleration{
			Key:      "cloud.google.com/gke-provisioning",
			Operator: corev1.TolerationOpEqual,
			Value:    "spot",
			Effect:   corev1.TaintEffectNoSchedule,
		})
	case "reservation":
		tolerations = append(tolerations, g.resolveReservationTolerations(acceleratorType, reservationName)...)
	}

	return k8s.MarshalTolerationsYAML(tolerations, indent)
}

// pathwaysWorkerBackoffLimit returns the worker Job backoffLimit for --pathways-max-slice-restarts and the number of
// VMs per slice.
func pathwaysWorkerBackoffLimit(maxSliceRestarts, nodesPerSlice int) int {
	if nodesPerSlice <= 0 {
		return 0
	}
	perVM := min(max(maxSliceRestarts, minPathwaysWorkerRestartsPerVM), math.MaxInt32)
	limit := int64(perVM) * int64(min(nodesPerSlice, math.MaxInt32))
	return int(min(limit, math.MaxInt32))
}

func (g *GKEOrchestrator) renderPathwaysWorkerResources(opts k8s.ManifestOptions, profile k8s.JobProfile) (string, bool, bool, error) {
	cpuLimit, memoryLimit, gpuLimit, tpuLimit, err := g.calculateResourceLimits(opts, profile)
	if err != nil {
		logging.Warn("failed to calculate resource limits for Pathways job: %v", err)
		return "", false, false, nil
	}
	resStr, err := k8s.BuildLimitResources(cpuLimit, memoryLimit, gpuLimit, "", tpuLimit, 14)
	return resStr, tpuLimit != "", gpuLimit != "", err
}

// generatePathwaysManifest generates the Kubernetes JobSet manifest for a Pathways job.
func (g *GKEOrchestrator) generatePathwaysManifest(job orchestrator.JobDefinition, fullImageName string, profile k8s.JobProfile, isDynamicSlicing bool, isStaticSlicing bool) (string, error) {
	job.IsPathwaysJob = true
	if err := orchestrator.ValidatePathwaysSidecarEnv(len(job.Pathways.SidecarEnv) > 0, job.Pathways.ColocatedPythonSidecarImage); err != nil {
		return "", err
	}
	var imageNotice string
	var imageNoticeIsWarning bool
	var err error
	job.Pathways, imageNotice, imageNoticeIsWarning, err = resolvePathwaysImages(job.Pathways)
	if err != nil {
		return "", err
	}
	switch {
	case imageNotice == "":
	case imageNoticeIsWarning:
		logging.Warn("%s", imageNotice)
	default:
		logging.Info("%s", imageNotice)
	}

	tmpl, baseBlocks, err := k8s.LoadWorkloadTemplate(g.client.CustomTemplatesPath, k8s.PathwaysJobSetTemplate)
	if err != nil {
		return "", err
	}

	opts, err := g.prepareManifestOptions(job, fullImageName, profile, isDynamicSlicing, isStaticSlicing)
	if err != nil {
		return "", err
	}

	resStr, isTPU, isGPU, err := g.renderPathwaysWorkerResources(opts, profile)
	if err != nil {
		return "", err
	}

	cmdSlice := k8s.WorkloadContainerCommand(opts.CommandToRun)
	data := g.prepareJobSetTemplateData(opts, cmdSlice, resStr, isTPU, isGPU)
	data.SetBaseBlocks(baseBlocks)

	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return "", fmt.Errorf("failed to execute pathways jobset template: %w", err)
	}
	customHint := ""
	if g.client.CustomTemplatesPath != "" {
		customHint = pathwaysTemplateExtractHint
	}
	if err := validateRenderedPathwaysManifest(buf.String(), opts, customHint); err != nil {
		return "", err
	}
	warnPathwaysHostNetworkManifest(buf.String(), opts, data.HostNetworkEnabled)
	warnPathwaysWorkerRestartPolicy(buf.String())
	warnPathwaysMountManifest(buf.String(), data)

	manifest := k8s.AssembleManifest(buf.String(), opts.AdditionalManifests)
	if err := k8s.ValidateJobSetManifest(manifest); err != nil {
		return "", err
	}
	return manifest, nil
}

func validateRenderedPathwaysManifest(jobSet string, opts k8s.ManifestOptions, customHint string) error {
	if err := validatePathwaysMTCManifest(jobSet, opts); err != nil {
		return err
	}
	if err := validatePathwaysSPSManifest(jobSet, opts); err != nil {
		return err
	}
	return validatePathwaysTelemetryManifest(jobSet, opts.TelemetryCollectorImage, opts.WorkloadName, customHint)
}

func findCSIVolumeName(podSpec *corev1.PodSpec, driver string) string {
	for _, v := range podSpec.Volumes {
		if v.CSI != nil && v.CSI.Driver == driver {
			return v.Name
		}
	}
	return ""
}

func containerMountsVolumeAt(podSpec *corev1.PodSpec, containerName, volumeName, mountPath string) bool {
	for _, c := range slices.Concat(podSpec.InitContainers, podSpec.Containers) {
		if c.Name != containerName {
			continue
		}
		for _, m := range c.VolumeMounts {
			if m.Name == volumeName && path.Clean(m.MountPath) == path.Clean(mountPath) {
				return true
			}
		}
		return false
	}
	return false
}

func extractPathwaysPodTemplates(jobSet string) (workerTmpl, headTmpl *corev1.PodTemplateSpec, err error) {
	err = k8s.ForEachWorkloadJobSpec(jobSet, func(kind, jobName string, _ *batchv1.PodFailurePolicy, tmpl *corev1.PodTemplateSpec) error {
		if kind == "JobSet" {
			switch jobName {
			case "worker":
				workerTmpl = tmpl
			case "pathways-head":
				headTmpl = tmpl
			}
		}
		return nil
	})
	return workerTmpl, headTmpl, err
}

// validatePathwaysMTCManifest checks that Pathways MTC jobs mount the CSI volume only on worker pods.
func validatePathwaysMTCManifest(jobSet string, opts k8s.ManifestOptions) error {
	if !opts.GKEMTCEnabled {
		return nil
	}
	workerTmpl, headTmpl, err := extractPathwaysPodTemplates(jobSet)
	if err != nil {
		return err
	}
	if headTmpl != nil && findCSIVolumeName(&headTmpl.Spec, multitierCheckpointCSIDriver) != "" {
		return fmt.Errorf("--gke-mtc-enabled is set but pathways-head declares a %s volume; the MTC volume must only be declared on worker pods. %s", multitierCheckpointCSIDriver, pathwaysTemplateExtractHint)
	}
	if workerTmpl == nil {
		return fmt.Errorf("--gke-mtc-enabled is set but the Pathways manifest has no worker replicatedJob. %s", pathwaysTemplateExtractHint)
	}
	mtcVolName := findCSIVolumeName(&workerTmpl.Spec, multitierCheckpointCSIDriver)
	if mtcVolName == "" {
		return fmt.Errorf("--gke-mtc-enabled is set but the Pathways manifest has no %s volume on worker pods. %s", multitierCheckpointCSIDriver, pathwaysTemplateExtractHint)
	}
	if !containerMountsVolumeAt(&workerTmpl.Spec, "pathways-worker", mtcVolName, opts.GKEMTCRamdiskDirectory) {
		return fmt.Errorf("--gke-mtc-enabled is set but container \"pathways-worker\" does not mount %s volume %q at %q. %s", multitierCheckpointCSIDriver, mtcVolName, opts.GKEMTCRamdiskDirectory, pathwaysTemplateExtractHint)
	}
	if opts.Pathways.ColocatedPythonSidecarImage != "" && !containerMountsVolumeAt(&workerTmpl.Spec, "colocated-python-sidecar", mtcVolName, opts.GKEMTCRamdiskDirectory) {
		return fmt.Errorf("--gke-mtc-enabled is set with --pathways-colocated-python-sidecar-image, but container \"colocated-python-sidecar\" does not mount %s volume %q at %q. %s", multitierCheckpointCSIDriver, mtcVolName, opts.GKEMTCRamdiskDirectory, pathwaysTemplateExtractHint)
	}
	return nil
}

// validatePathwaysSPSManifest checks that an SPS server's pathways-head runs only pathways-rm.
func validatePathwaysSPSManifest(jobSet string, opts k8s.ManifestOptions) error {
	if !opts.Pathways.DeploySPS {
		return nil
	}
	_, headTmpl, err := extractPathwaysPodTemplates(jobSet)
	if err != nil {
		return err
	}
	if headTmpl == nil {
		return fmt.Errorf("--pathways-deploy-sps is set but the Pathways manifest has no pathways-head replicatedJob. %s", pathwaysTemplateExtractHint)
	}
	for _, c := range slices.Concat(headTmpl.Spec.InitContainers, headTmpl.Spec.Containers) {
		if c.Name == "pathways-proxy" || strings.HasPrefix(c.Name, "workload-container") {
			return fmt.Errorf("--pathways-deploy-sps is set but pathways-head runs container %q; an SPS server runs only pathways-rm. %s", c.Name, pathwaysTemplateExtractHint)
		}
	}
	return nil
}

// warnPathwaysHostNetworkManifest logs a warning when hostNetwork was disabled for
// --service-account, but a custom or stale pathways_jobset.tmpl still renders hostNetwork: true.
func warnPathwaysHostNetworkManifest(jobSet string, opts k8s.ManifestOptions, hostNetworkEnabled bool) bool {
	if hostNetworkEnabled {
		return false
	}
	workerTmpl, headTmpl, err := extractPathwaysPodTemplates(jobSet)
	if err != nil {
		return false
	}
	if (headTmpl != nil && headTmpl.Spec.HostNetwork) || (workerTmpl != nil && workerTmpl.Spec.HostNetwork) {
		logging.Warn("--service-account %q disabled hostNetwork for GKE Workload Identity, but the rendered Pathways manifest still sets hostNetwork: true (pods with hostNetwork: true bypass GKE Workload Identity unless GCS FUSE CSI with hostNetworkPodKSA is used). %s", opts.ServiceAccountName, pathwaysTemplateExtractHint)
		return true
	}
	return false
}

// warnPathwaysWorkerRestartPolicy logs a warning when a custom or stale pathways_jobset.tmpl renders worker pods
// with a restartPolicy other than OnFailure.
func warnPathwaysWorkerRestartPolicy(jobSet string) bool {
	workerTmpl, _, err := extractPathwaysPodTemplates(jobSet)
	if err != nil || workerTmpl == nil {
		return false
	}
	if rp := workerTmpl.Spec.RestartPolicy; rp != "" && rp != corev1.RestartPolicyOnFailure {
		logging.Warn("The rendered Pathways worker pods use restartPolicy %q. Pathways restarts each worker when its client disconnects, so without restartPolicy: OnFailure every disconnect, including the end of a run, fails a worker pod; with --pathways-max-slice-restarts 0 that fails the worker Job, so the JobSet restarts or fails instead of completing. %s", rp, pathwaysTemplateExtractHint)
		return true
	}
	return false
}

const mountProbeVolumeName = "gcluster-mount-probe"

func podSpecDeclaresVolume(podSpec *corev1.PodSpec, volumeName string) bool {
	return slices.ContainsFunc(podSpec.Volumes, func(v corev1.Volume) bool {
		return v.Name == volumeName
	})
}

func rawMountsMayUseGCSFuse(rawMounts []string) bool {
	sm := &k8s.StorageManager{}
	for _, raw := range rawMounts {
		pm, err := sm.ParseSingleVolume(raw)
		if err != nil {
			continue
		}
		if strings.HasPrefix(pm.Src, "gs://") || k8s.IsPVCMountSource(pm.Src) {
			return true
		}
	}
	return false
}

func buildPathwaysMountProbeData(job orchestrator.JobDefinition) k8s.JobSetTemplateData {
	probePathways := job.Pathways
	probePathways.ColocatedPythonSidecarImage = strings.TrimSpace(probePathways.ColocatedPythonSidecarImage)
	probePathways.HeadNodePool = cmp.Or(strings.TrimSpace(probePathways.HeadNodePool), "probe-head-np")
	probePathways.ServerImage = cmp.Or(strings.TrimSpace(probePathways.ServerImage), "probe-server:latest")
	probePathways.ProxyServerImage = cmp.Or(strings.TrimSpace(probePathways.ProxyServerImage), "probe-proxy:latest")
	probePathways.WorkerImage = cmp.Or(strings.TrimSpace(probePathways.WorkerImage), "probe-worker:latest")
	probePathways.GCSLocation = cmp.Or(strings.TrimSpace(probePathways.GCSLocation), "gs://probe-bucket")

	data := k8s.JobSetTemplateData{
		WorkloadName:                  "probe",
		NumSlices:                     max(1, job.NumSlices),
		NodesPerSlice:                 max(1, job.NodesPerSlice),
		PathwaysInstanceType:          "tpuv6e:2x2",
		FullImageName:                 "probe-workload:latest",
		Command:                       []string{"/bin/true"},
		VolumesYAML:                   k8s.IndentYAML("- name: "+mountProbeVolumeName+"\n  emptyDir: {}\n", 14),
		VolumeMountsYAML:              k8s.IndentYAML("- name: "+mountProbeVolumeName+"\n  mountPath: /"+mountProbeVolumeName+"\n", 16),
		GCSFuseEnabled:                rawMountsMayUseGCSFuse(job.RawMounts),
		ServiceAccountName:            job.ServiceAccountName,
		HostNetworkEnabled:            strings.TrimSpace(job.ServiceAccountName) == "",
		Env:                           k8s.SortedEnvVars(job.Env),
		WorkerArgsList:                strings.Fields(probePathways.WorkerArgs),
		PathwaysProxyEnv:              k8s.SortedEnvVars(probePathways.ProxyEnv),
		PathwaysServerEnv:             k8s.SortedEnvVars(probePathways.ServerEnv),
		PathwaysWorkerEnv:             k8s.SortedEnvVars(probePathways.WorkerEnv),
		GKEMTCEnabled:                 job.GKEMTCEnabled,
		GKEMTCRamdiskDirectory:        job.GKEMTCRamdiskDirectory,
		MLDiagnosticsEnabled:          job.MLDiagnosticsEnabled,
		TelemetryCollectorImage:       job.MLDiagnosticsImage,
		TelemetryCollectorPort:        k8s.EffectiveTelemetryPort(job.MLDiagnosticsImage, job.MLDiagnosticsTelemetryPort),
		Pathways:                      probePathways,
		PathwaysProxyEnabled:          !probePathways.DeploySPS,
		PathwaysWorkloadEnabled:       probePathways.RunsWorkloadContainer(),
		PathwaysRMEnabled:             true,
		PathwaysWorkersEnabled:        true,
		TerminationGracePeriodSeconds: 30,
	}
	if isInClusterSPSWorkload(job) {
		_, rmAddr := spsInstanceRef(job.Pathways.RunSPSWorkload)
		data.PathwaysRMEnabled = false
		data.PathwaysWorkersEnabled = false
		data.PathwaysProxyEnabled = true
		data.PathwaysWorkloadEnabled = true
		data.PathwaysRMAddress = rmAddr
	}
	return data
}

// probeCustomPathwaysMountTargets renders a custom pathways_jobset.tmpl with a sentinel user volume
// to determine which pod roles (pathways-head, worker) actually declare .VolumesYAML in pod.Spec.Volumes.
// Returns ok=false if the template cannot be probed cleanly or attaches the volume to an unrecognized
// replicatedJob, signaling callers to fall back conservatively.
func probeCustomPathwaysMountTargets(customDir string, job orchestrator.JobDefinition) (headAttaches, workerAttaches, ok bool) {
	tmpl, baseBlocks, err := k8s.LoadWorkloadTemplateQuiet(customDir, k8s.PathwaysJobSetTemplate)
	if err != nil {
		return false, false, false
	}
	data := buildPathwaysMountProbeData(job)
	data.SetBaseBlocks(baseBlocks)

	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return false, false, false
	}

	var sawKnownJob, otherAttaches bool
	err = k8s.ForEachWorkloadJobSpec(buf.String(), func(kind, jobName string, _ *batchv1.PodFailurePolicy, tmpl *corev1.PodTemplateSpec) error {
		if kind != "JobSet" || tmpl == nil {
			return nil
		}
		declares := podSpecDeclaresVolume(&tmpl.Spec, mountProbeVolumeName)
		switch jobName {
		case "pathways-head":
			sawKnownJob = true
			headAttaches = declares
		case "worker":
			sawKnownJob = true
			workerAttaches = declares
		default:
			if declares {
				otherAttaches = true
			}
		}
		return nil
	})
	if err != nil || !sawKnownJob || otherAttaches {
		return false, false, false
	}
	return headAttaches, workerAttaches, true
}

func parseUserVolumeNames(volumesYAML string) map[string]bool {
	reindented := k8s.ReindentYAML(0, volumesYAML)
	if reindented == "" {
		return nil
	}
	var vols []corev1.Volume
	if err := k8syaml.Unmarshal([]byte(reindented), &vols); err != nil || len(vols) == 0 {
		return nil
	}
	names := make(map[string]bool, len(vols))
	for _, v := range vols {
		if v.Name != "" {
			names[v.Name] = true
		}
	}
	return names
}

func podUserVolumeAttachment(tmpl *corev1.PodTemplateSpec, userVolNames map[string]bool, gcsFuseEnabled bool) (hasVols, hasGCSFuse, mountedInContainer bool) {
	if tmpl == nil {
		return false, false, false
	}
	hasGCSFuse = gcsFuseEnabled && tmpl.Annotations["gke-gcsfuse/volumes"] == "true"
	for _, v := range tmpl.Spec.Volumes {
		if userVolNames[v.Name] {
			hasVols = true
			break
		}
	}
	for _, c := range slices.Concat(tmpl.Spec.InitContainers, tmpl.Spec.Containers) {
		for _, m := range c.VolumeMounts {
			if userVolNames[m.Name] {
				return hasVols, hasGCSFuse, true
			}
		}
	}
	return hasVols, hasGCSFuse, false
}

func describePathwaysUserVolumeImpact(hasVols, hasGCSFuse, mounted bool) (subject, effect string) {
	switch {
	case hasVols && hasGCSFuse:
		if mounted {
			return "user --mount volumes and gke-gcsfuse/volumes", "attaches user volumes and spawns GCS FUSE sidecars"
		}
		return "user --mount volumes and gke-gcsfuse/volumes", "attaches unused volumes and spawns unused GCS FUSE sidecars"
	case hasVols:
		if mounted {
			return "user --mount volumes", "attaches user volumes"
		}
		return "user --mount volumes", "attaches unused volumes"
	default:
		return "gke-gcsfuse/volumes", "spawns unused GCS FUSE sidecars"
	}
}

func warnPathwaysMountManifest(jobSet string, data k8s.JobSetTemplateData) {
	needVolumeWarn := data.VolumesYAML != "" || data.GCSFuseEnabled
	needWorkerRefWarn := data.PathwaysWorkersEnabled && data.VolumeMountsYAML != "" && (len(data.WorkerArgsList) > 0 || len(data.PathwaysWorkerEnv) > 0)
	if !needVolumeWarn && !needWorkerRefWarn {
		return
	}
	workerTmpl, headTmpl, err := extractPathwaysPodTemplates(jobSet)
	if err != nil {
		return
	}
	if needVolumeWarn {
		warnPathwaysUserVolumes(workerTmpl, headTmpl, data)
	}
	if needWorkerRefWarn {
		warnPathwaysWorkerArgsEnvUnmountedPaths(workerTmpl, data)
	}
}

// warnPathwaysUserVolumes logs a warning when a custom or stale pathways_jobset.tmpl renders user
// --mount volumes or gke-gcsfuse/volumes on pathways-head without a workload container (headless /
// deploy-SPS) or on worker pods without a colocated Python sidecar.
func warnPathwaysUserVolumes(workerTmpl, headTmpl *corev1.PodTemplateSpec, data k8s.JobSetTemplateData) bool {
	userVolNames := parseUserVolumeNames(data.VolumesYAML)
	warned := false
	if !data.PathwaysWorkloadEnabled {
		if hasVols, hasGCSFuse, _ := podUserVolumeAttachment(headTmpl, userVolNames, data.GCSFuseEnabled); hasVols || hasGCSFuse {
			subject, effect := describePathwaysUserVolumeImpact(hasVols, hasGCSFuse, false)
			logging.Warn("The rendered Pathways pathways-head pod declares %s without a workload container; this %s on the head pod. %s", subject, effect, pathwaysTemplateExtractHint)
			warned = true
		}
	}
	if data.PathwaysWorkersEnabled && !data.Pathways.HasColocatedSidecar() {
		if hasVols, hasGCSFuse, mounted := podUserVolumeAttachment(workerTmpl, userVolNames, data.GCSFuseEnabled); hasVols || hasGCSFuse {
			intentionallyMounted := hasVols && mounted
			subject, effect := describePathwaysUserVolumeImpact(hasVols, hasGCSFuse, intentionallyMounted)
			note := ""
			if intentionallyMounted {
				if data.GCSFuseEnabled && !hasGCSFuse {
					note = "GCSFuseEnabled is true, but the worker pod is missing annotation gke-gcsfuse/volumes: \"true\", so GKE Cloud Storage FUSE volumes will fail to mount in ContainerCreating; render gke-gcsfuse/volumes: \"true\" when .GCSFuseEnabled is set. "
				} else {
					note = "Ignore this if you intentionally mount user volumes on worker pods without a colocated Python sidecar. "
				}
			}
			logging.Warn("The rendered Pathways worker pod declares %s without --pathways-colocated-python-sidecar-image; this %s on TPU worker hosts. %s%s", subject, effect, note, pathwaysTemplateExtractHint)
			warned = true
		}
	}
	return warned
}

func parseUserMountPaths(volumeMountsYAML string) []string {
	reindented := k8s.ReindentYAML(0, volumeMountsYAML)
	if reindented == "" {
		return nil
	}
	var mounts []corev1.VolumeMount
	if err := k8syaml.Unmarshal([]byte(reindented), &mounts); err != nil || len(mounts) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(mounts))
	var paths []string
	for _, m := range mounts {
		p := k8s.NormalizeMountPath(strings.TrimSpace(m.MountPath))
		if p == "" || p == "." || p == "/" || seen[p] {
			continue
		}
		seen[p] = true
		paths = append(paths, p)
	}
	slices.Sort(paths)
	return paths
}

func isMountPathLeftDelim(b byte) bool {
	switch b {
	case ' ', '\t', '\r', '\n', '=', ':', ',', ';', '"', '\'', '(', '[', '{':
		return true
	default:
		return false
	}
}

func isMountPathRightDelim(b byte) bool {
	switch b {
	case '/', ' ', '\t', '\r', '\n', ':', ',', ';', '"', '\'', ')', ']', '}':
		return true
	default:
		return false
	}
}

func hasMountPathLeftBoundary(s string, start int) bool {
	if start == 0 || isMountPathLeftDelim(s[start-1]) {
		return true
	}
	const fileScheme = "file://"
	if start >= len(fileScheme) && strings.EqualFold(s[start-len(fileScheme):start], fileScheme) {
		schemeStart := start - len(fileScheme)
		return schemeStart == 0 || isMountPathLeftDelim(s[schemeStart-1])
	}
	return false
}

func valueReferencesMountPath(s, mountPath string) bool {
	if mountPath == "" || mountPath == "/" || !strings.Contains(s, mountPath) {
		return false
	}
	for off := 0; off < len(s); {
		idx := strings.Index(s[off:], mountPath)
		if idx < 0 {
			return false
		}
		start := off + idx
		end := start + len(mountPath)
		if hasMountPathLeftBoundary(s, start) && (end == len(s) || isMountPathRightDelim(s[end])) {
			return true
		}
		off = start + 1
	}
	return false
}

func containerMountedPaths(podSpec *corev1.PodSpec, containerName string) map[string]bool {
	mounted := make(map[string]bool)
	for _, c := range slices.Concat(podSpec.InitContainers, podSpec.Containers) {
		if c.Name != containerName {
			continue
		}
		for _, m := range c.VolumeMounts {
			if m.MountPath != "" {
				mounted[k8s.NormalizeMountPath(m.MountPath)] = true
			}
		}
	}
	return mounted
}

func workerArgsOrEnvMentionPath(workerArgs []string, workerEnv k8s.EnvVars, mountPath string) bool {
	for _, arg := range workerArgs {
		if valueReferencesMountPath(arg, mountPath) {
			return true
		}
	}
	for _, e := range workerEnv {
		if valueReferencesMountPath(e.Value, mountPath) {
			return true
		}
	}
	return false
}

// warnPathwaysWorkerArgsEnvUnmountedPaths logs a warning when --pathways-worker-args or
// --pathways-worker-env references a user --mount path that is not mounted on pathways-worker.
func warnPathwaysWorkerArgsEnvUnmountedPaths(workerTmpl *corev1.PodTemplateSpec, data k8s.JobSetTemplateData) bool {
	if workerTmpl == nil || !data.PathwaysWorkersEnabled || data.VolumeMountsYAML == "" || (len(data.WorkerArgsList) == 0 && len(data.PathwaysWorkerEnv) == 0) {
		return false
	}
	workerMounted := containerMountedPaths(&workerTmpl.Spec, "pathways-worker")
	var referenced []string
	for _, p := range parseUserMountPaths(data.VolumeMountsYAML) {
		if !workerMounted[p] && workerArgsOrEnvMentionPath(data.WorkerArgsList, data.PathwaysWorkerEnv, p) {
			referenced = append(referenced, fmt.Sprintf("%q", p))
		}
	}
	if len(referenced) == 0 {
		return false
	}
	joined := strings.Join(referenced, ", ")
	if data.Pathways.HasColocatedSidecar() {
		logging.Warn("--pathways-worker-args/--pathways-worker-env references --mount path(s) %s, which are not mounted on container \"pathways-worker\" even though --pathways-colocated-python-sidecar-image is set (pathways-worker will write to container-local storage instead). Render .VolumeMountsYAML on pathways-worker in your custom pathways_jobset.tmpl. %s", joined, pathwaysTemplateExtractHint)
		return true
	}
	logging.Warn("--pathways-worker-args/--pathways-worker-env references --mount path(s) %s, which are not mounted on TPU worker pods unless --pathways-colocated-python-sidecar-image is set (pathways-worker will write to container-local storage instead). To mount user volumes on worker pods without a colocated sidecar, customize pathways_jobset.tmpl via --gke-custom-templates-path and ungate .VolumesYAML, pathways-worker's .VolumeMountsYAML, and (for GCS FUSE mounts) gke-gcsfuse/volumes: \"true\" on the worker pod.", joined)
	return true
}

func resolveExclusiveTopologyAnnotation(opts k8s.ManifestOptions) string {
	if opts.IsDynamicSlicing || opts.IsStaticSlicing || opts.IsFractionalCPU() {
		return ""
	}
	if opts.NodesPerSlice <= 1 {
		return k8s.ExclusiveTopologyAnnotation + ": " + corev1.LabelHostname
	}
	return k8s.ExclusiveTopologyAnnotation + ": " + k8s.GKENodePoolLabel
}

func (g *GKEOrchestrator) prepareJobSetTemplateData(opts k8s.ManifestOptions, command []string, resourcesYAML string, isTPU, isGPU bool) k8s.JobSetTemplateData {
	exclusiveTopology := resolveExclusiveTopologyAnnotation(opts)
	workerBackoffLimit := pathwaysWorkerBackoffLimit(opts.Pathways.MaxSliceRestarts, opts.NodesPerSlice)

	var proxyArgsList []string
	if opts.Pathways.ProxyArgs != "" {
		proxyArgsList = strings.Fields(opts.Pathways.ProxyArgs)
	}
	opts.Pathways.ColocatedPythonSidecarImage = strings.TrimSpace(opts.Pathways.ColocatedPythonSidecarImage)
	if opts.Pathways.HasColocatedSidecar() {
		proxyArgsList = withSidecarNameArg(proxyArgsList)
	}
	var serverArgsList []string
	if opts.Pathways.ServerArgs != "" {
		serverArgsList = strings.Fields(opts.Pathways.ServerArgs)
	}
	var workerArgsList []string
	if opts.Pathways.WorkerArgs != "" {
		workerArgsList = strings.Fields(opts.Pathways.WorkerArgs)
	}

	names := k8s.WorkloadContainerNames(opts.ParallelContainers)
	containers := make([]k8s.ContainerData, len(names))
	for i, name := range names {
		containers[i] = k8s.ContainerData{
			Name:          name,
			ResourcesYAML: resourcesYAML,
		}
	}

	proxyEnv, workloadEnv := resolvePathwaysEnv(opts)
	hostNetworkEnabled := resolveHostNetwork(opts, isTPU, isGPU)

	return k8s.JobSetTemplateData{
		WorkloadName:                  opts.WorkloadName,
		Namespace:                     g.client.Namespace,
		ClusterName:                   opts.ClusterName,
		Containers:                    containers,
		ProjectID:                     opts.ProjectID,
		KueueQueueName:                opts.KueueQueueName,
		TtlSecondsAfterFinished:       opts.TtlSecondsAfterFinished,
		TerminationGracePeriodSeconds: opts.TerminationGracePeriodSeconds,
		MaxRestarts:                   opts.MaxRestarts,
		NumSlices:                     opts.NumSlices,
		NodesPerSlice:                 opts.NodesPerSlice,
		WorkerBackoffLimit:            workerBackoffLimit,
		WorkerBackoffLimitPerIndex:    opts.Pathways.MaxSliceRestarts,
		ProxyArgsList:                 proxyArgsList,
		ServerArgsList:                serverArgsList,
		WorkerArgsList:                workerArgsList,
		PathwaysInstanceType:          opts.PathwaysInstanceType,
		CommandToRun:                  opts.CommandToRun,
		ResourcesString:               resourcesYAML,
		FullImageName:                 opts.FullImageName,
		Command:                       command,
		ResourcesYAML:                 resourcesYAML,
		NodeSelector:                  opts.NodeSelector,
		Affinity:                      opts.Affinity,
		PodFailurePolicy:              opts.PodFailurePolicy,
		ImagePullSecrets:              opts.ImagePullSecrets,
		ServiceAccountName:            opts.ServiceAccountName,
		WorkloadLabels:                opts.WorkloadLabels,
		PodLabels:                     opts.PodLabels,
		TopologyAnnotation:            opts.TopologyAnnotation,
		SchedulerName:                 opts.SchedulerName,
		SchedulingGates:               opts.SchedulingGates,
		Tolerations:                   opts.Tolerations,
		PriorityClassName:             opts.PriorityClassName,
		VolumesYAML:                   opts.VolumesYAML,
		VolumeMountsYAML:              opts.VolumeMountsYAML,
		GCSFuseEnabled:                opts.GCSFuseEnabled,
		HostNetworkEnabled:            hostNetworkEnabled,
		Pathways:                      opts.Pathways,
		PathwaysProxyEnabled:          !opts.Pathways.DeploySPS,
		PathwaysWorkloadEnabled:       opts.Pathways.RunsWorkloadContainer(),
		PathwaysRMEnabled:             true,
		PathwaysWorkersEnabled:        true,
		ExclusiveTopologyAnnotation:   exclusiveTopology,
		Verbose:                       opts.Verbose,
		Env:                           k8s.SortedEnvVars(workloadEnv),
		PathwaysProxyEnv:              k8s.SortedEnvVars(proxyEnv),
		PathwaysServerEnv:             k8s.SortedEnvVars(opts.Pathways.ServerEnv),
		PathwaysWorkerEnv:             k8s.SortedEnvVars(opts.Pathways.WorkerEnv),
		PathwaysSidecarEnv:            k8s.SortedEnvVars(opts.Pathways.SidecarEnv),
		IsTPU:                         isTPU,
		IsGPU:                         isGPU,
		MLDiagnosticsEnabled:          opts.MLDiagnosticsEnabled,
		TelemetryCollectorImage:       opts.TelemetryCollectorImage,
		TelemetryCollectorPort:        k8s.EffectiveTelemetryPort(opts.TelemetryCollectorImage, opts.TelemetryCollectorPort),
		GKEMTCEnabled:                 opts.GKEMTCEnabled,
		GKEMTCRamdiskDirectory:        opts.GKEMTCRamdiskDirectory,
	}
}

func validatePathwaysTelemetryManifest(jobSet, collectorImage, workloadName, hint string) error {
	if collectorImage == "" {
		return nil
	}
	workerTmpl, headTmpl, err := extractPathwaysPodTemplates(jobSet)
	if err != nil {
		return err
	}
	if err := k8s.ForEachWorkloadObject(jobSet, func(obj k8s.WorkloadManifestObject) error {
		return k8s.ValidateNoManagedWebhookLabel(obj.Kind, hint, obj.ObjectMeta.Labels)
	}); err != nil {
		return err
	}
	if headTmpl != nil {
		hasCollector := func(cs []corev1.Container) bool {
			return slices.ContainsFunc(cs, func(c corev1.Container) bool { return c.Name == k8s.TelemetryCollectorContainerName })
		}
		if hasCollector(headTmpl.Spec.InitContainers) || hasCollector(headTmpl.Spec.Containers) {
			return fmt.Errorf("%s", k8s.AppendHint(fmt.Sprintf("pathways-head must not run %q; telemetry sidecar belongs only on TPU worker pods", k8s.TelemetryCollectorContainerName), hint))
		}
		if _, hasLbl := headTmpl.Labels[k8s.TPUWorkloadNameLabel]; hasLbl {
			return fmt.Errorf("%s", k8s.AppendHint(fmt.Sprintf("pathways-head must not carry label %q; telemetry pod labels belong only on TPU worker pods", k8s.TPUWorkloadNameLabel), hint))
		}
	}
	if workerTmpl == nil {
		return fmt.Errorf("%s", k8s.AppendHint("ML Diagnostics sidecar is enabled but the Pathways manifest has no worker replicatedJob", hint))
	}
	return k8s.ValidatePodTelemetry("Pathways worker pod template", hint, workloadName, workerTmpl.Spec, workerTmpl.Labels)
}

// withSidecarNameArg appends --sidecar_name=external to the pathways-proxy
// args; call it when the colocated Python sidecar is enabled.
func withSidecarNameArg(proxyArgs []string) []string {
	for _, arg := range proxyArgs {
		name := strings.TrimLeft(arg, "-")
		if name == "sidecar_name" || strings.HasPrefix(name, "sidecar_name=") {
			return proxyArgs
		}
	}
	return append(proxyArgs, "--sidecar_name=external")
}

func resolveHostNetwork(opts k8s.ManifestOptions, isTPU, isGPU bool) bool {
	if opts.IsPathwaysJob || isTPU {
		if opts.ServiceAccountName != "" {
			if opts.NumSlices > 1 {
				logging.Warn("Disabling hostNetwork for --service-account %q (GKE Workload Identity); GKE recommends hostNetwork: true for multi-slice TPU DCN performance.", opts.ServiceAccountName)
			} else {
				logging.Info("Disabling hostNetwork for --service-account %q (GKE Workload Identity).", opts.ServiceAccountName)
			}
			return false
		}
		return true
	}
	if isGPU && opts.ServiceAccountName != "" {
		logging.Warn("--service-account %q is set on a GPU workload, which uses hostNetwork: true. Pods with hostNetwork: true bypass GKE Workload Identity and authenticate to Google Cloud APIs as the node pool IAM service account unless GCS FUSE CSI with hostNetworkPodKSA is used.", opts.ServiceAccountName)
	}
	return isGPU
}

func resolvePathwaysEnv(opts k8s.ManifestOptions) (map[string]string, map[string]string) {
	proxyEnv := opts.Pathways.ProxyEnv
	workloadEnv := opts.Env
	if !opts.IsPathwaysJob || opts.Pathways.DeploySPS {
		return proxyEnv, workloadEnv
	}
	const ifrtInsecureEnv = "IFRT_PROXY_USE_INSECURE_GRPC_CREDENTIALS"
	proxyVal, hasProxy := proxyEnv[ifrtInsecureEnv]
	workloadVal, hasWorkload := workloadEnv[ifrtInsecureEnv]
	if !opts.Pathways.Headless && hasProxy && hasWorkload && proxyVal != workloadVal {
		logging.Warn("%s is set to %q in --pathways-proxy-env and %q in --env; mismatched gRPC credentials between pathways-proxy and the workload container may cause connection failures.", ifrtInsecureEnv, proxyVal, workloadVal)
	}
	defaultVal := "true"
	if hasProxy {
		defaultVal = proxyVal
	} else if !opts.Pathways.Headless && hasWorkload {
		defaultVal = workloadVal
	} else if opts.ServiceAccountName == "" {
		return proxyEnv, workloadEnv
	}
	proxyEnv = withDefaultEnvVar(proxyEnv, ifrtInsecureEnv, defaultVal)
	if !opts.Pathways.Headless {
		workloadEnv = withDefaultEnvVar(workloadEnv, ifrtInsecureEnv, defaultVal)
	}
	return proxyEnv, workloadEnv
}

func withDefaultEnvVar(env map[string]string, key, defaultVal string) map[string]string {
	if _, ok := env[key]; ok {
		return env
	}
	cloned := maps.Clone(env)
	if cloned == nil {
		cloned = make(map[string]string)
	}
	cloned[key] = defaultVal
	return cloned
}
