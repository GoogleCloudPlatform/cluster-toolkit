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
	"errors"
	"fmt"
	"hpc-toolkit/pkg/config"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/k8s"
	"hpc-toolkit/pkg/shell"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"

	compute "google.golang.org/api/compute/v1"
	"google.golang.org/api/googleapi"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func (g *GKEOrchestrator) FetchMachineCapacity(machineType, zone string) (int, error) {
	cap, err := g.FetchMachineCapabilities(machineType, zone)
	if err != nil {
		return 0, err
	}

	if len(cap.Accelerators) > 0 {
		return cap.Accelerators[0].Count, nil
	}
	if cap.GuestCpus > 0 {
		return g.getEffectiveCPUs(machineType, cap.GuestCpus), nil
	}
	return 0, fmt.Errorf("no accelerators or guestCpus found for machine type %s in zone %s", machineType, zone)
}

// getZonesForMachineType finds all candidate zones hosting the specified machineType in the cluster's node pools.
func (g *GKEOrchestrator) getZonesForMachineType(machineType string) []string {
	if strings.TrimSpace(machineType) == "" {
		return nil
	}
	seen := make(map[string]struct{})
	for _, np := range g.clusterDesc.NodePools {
		if !strings.EqualFold(np.Config.MachineType, machineType) {
			continue
		}
		locs := np.Locations
		if len(locs) == 0 {
			locs = g.clusterZones
		}
		for _, loc := range locs {
			if trimmed := strings.TrimSpace(loc); trimmed != "" {
				seen[trimmed] = struct{}{}
			}
		}
	}

	return slices.Sorted(maps.Keys(seen))
}

func (g *GKEOrchestrator) napCandidateZones() []string {
	var zones []string
	for _, loc := range slices.Concat(g.clusterZones, g.clusterDesc.Autoscaling.AutoprovisioningLocations) {
		if trimmed := strings.TrimSpace(loc); trimmed != "" && !slices.Contains(zones, trimmed) {
			zones = append(zones, trimmed)
		}
	}
	return zones
}

func (g *GKEOrchestrator) resolveCandidateZonesForMachineType(machineType, zone string) ([]string, bool, error) {
	isRegion := strings.Count(zone, "-") < 2
	if !isRegion {
		zones := []string{zone}
		for _, npZone := range g.getZonesForMachineType(machineType) {
			if !slices.Contains(zones, npZone) {
				zones = append(zones, npZone)
			}
		}
		return zones, false, nil
	}
	if npZones := g.getZonesForMachineType(machineType); len(npZones) > 0 {
		return npZones, true, nil
	}
	if !g.napEnabled && !g.clusterDesc.Autoscaling.EnableNodeAutoprovisioning {
		return nil, true, fmt.Errorf("failed to fetch machine capabilities for %s: no node pool matching machine type found and GKE Node Auto-Provisioning is disabled", machineType)
	}
	if candidates := g.napCandidateZones(); len(candidates) > 0 {
		return candidates, true, nil
	}
	return nil, true, fmt.Errorf("failed to fetch machine capabilities for %s: regional cluster %q reported no candidate zones", machineType, zone)
}

func (g *GKEOrchestrator) FetchMachineCapabilities(machineType, zone string) (MachineTypeCap, error) {
	cap, discoveredZone, err := g.fetchMachineCapabilitiesQuiet(machineType, zone)
	if err != nil {
		return MachineTypeCap{}, err
	}
	if discoveredZone != "" {
		logging.Info("Discovered machine capabilities for %s in zone %s", machineType, discoveredZone)
	}
	return cap, nil
}

func (g *GKEOrchestrator) buildMachineTypeCap(mt *compute.MachineType, machineType string) MachineTypeCap {
	cap := MachineTypeCap{
		GuestCpus:    int(mt.GuestCpus),
		MemoryMb:     int(mt.MemoryMb),
		Architecture: inferMachineArchitecture(mt.Architecture, machineType),
	}
	count, accelType, isTPU := config.ResolveAcceleratorInfo(mt, machineType)
	if count > 0 {
		if isTPU {
			mapped := g.GenerateGKENodeSelectorLabel(machineType)
			if accelType == "" || (mapped != "" && !strings.EqualFold(mapped, machineType)) {
				accelType = mapped
			}
		}
		cap.Accelerators = append(cap.Accelerators, MachineAcceleratorCap{Count: count, Type: accelType})
	}
	return cap
}

func (g *GKEOrchestrator) fetchMachineCapabilitiesQuiet(machineType, zone string) (MachineTypeCap, string, error) {
	cacheKey := machineType + ":" + zone
	g.machineCapMu.RLock()
	if g.machineCapCache != nil {
		if cap, ok := g.machineCapCache[cacheKey]; ok {
			g.machineCapMu.RUnlock()
			return cap, "", nil
		}
	}
	g.machineCapMu.RUnlock()

	zonesToTry, isRegion, err := g.resolveCandidateZonesForMachineType(machineType, zone)
	if err != nil {
		return MachineTypeCap{}, "", err
	}

	if g.machineTypeClient == nil {
		return MachineTypeCap{}, "", fmt.Errorf("failed to fetch machine capabilities for %s: machine type client is not initialized", machineType)
	}

	var lastErr error
	for _, z := range zonesToTry {
		mt, err := g.machineTypeClient.GetMachineType(g.projectID, z, machineType)
		if err != nil {
			lastErr = selectCandidateZoneErr(lastErr, err)
			continue
		}
		if mt == nil {
			lastErr = selectCandidateZoneErr(lastErr, fmt.Errorf("empty machine type response in zone %s", z))
			continue
		}

		cap := g.buildMachineTypeCap(mt, machineType)
		g.machineCapMu.Lock()
		if g.machineCapCache == nil {
			g.machineCapCache = make(map[string]MachineTypeCap)
		}
		g.machineCapCache[cacheKey] = cap
		// Also cache for the specific zone that succeeded
		g.machineCapCache[machineType+":"+z] = cap
		g.machineCapMu.Unlock()
		return cap, z, nil
	}

	if isRegion || len(zonesToTry) > 1 {
		return MachineTypeCap{}, "", fmt.Errorf("failed to fetch machine capabilities for %s across candidate zones %v: %w", machineType, zonesToTry, lastErr)
	}
	return MachineTypeCap{}, "", fmt.Errorf("failed to fetch machine capabilities for %s in zone %s: %w", machineType, zone, lastErr)
}

func isMachineTypeNotFoundErr(err error) bool {
	if err == nil {
		return false
	}
	var gerr *googleapi.Error
	if errors.As(err, &gerr) {
		return gerr.Code == http.StatusNotFound
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "not found") || strings.Contains(lower, "404")
}

// selectCandidateZoneErr keeps the first non-404 error so a trailing 404 in another
// candidate zone does not mask an auth, quota, or transport failure.
func selectCandidateZoneErr(prev, next error) error {
	if prev != nil && !isMachineTypeNotFoundErr(prev) {
		return prev
	}
	return next
}

func (g *GKEOrchestrator) calculateResourceLimits(opts ManifestOptions, profile JobProfile) (cpu, mem, gpu, tpu string, err error) {
	if profile.IsCPUMachine {
		if g.mode == orchestrator.TypeK8s {
			return calculateK8sCPUResourceLimit(profile, opts.GCSFuseEnabled), "", "", "", nil
		}
		machineType := opts.MachineType
		if machineType == "" {
			machineType = opts.ComputeType
		}
		vCPUs := g.getEffectiveCPUs(machineType, profile.CapacityCount)
		logging.Info("Using cached capacity for CPU machine %s during limits calculation: %d", machineType, vCPUs)
		cpuMilli := calculateFullNodeCPURequestMilli(vCPUs, opts.GCSFuseEnabled)
		return fmt.Sprintf("%dm", cpuMilli), "", "", "", nil
	}

	var cpuLim, memLim, gpuLim, tpuLim string
	if g.mode == orchestrator.TypeK8s {
		cpuLim, memLim, gpuLim, tpuLim, err = g.calculateK8sMachineResourceLimits(opts, profile)
	} else {
		mapped := g.GenerateGKENodeSelectorLabel(opts.ComputeType)
		cpuLim, memLim, gpuLim, tpuLim, err = g.calculateGCPMachineResourceLimits(opts, mapped)
	}
	if err != nil {
		return "", "", "", "", fmt.Errorf("cluster resolution failed for %s: %w", opts.ComputeType, err)
	}
	if opts.ParallelContainers > 1 && tpuLim != "" {
		tpuInt, err := strconv.Atoi(tpuLim)
		if err != nil {
			return "", "", "", "", fmt.Errorf("failed to parse tpu limit %q: %w", tpuLim, err)
		}
		if tpuInt < opts.ParallelContainers || tpuInt%opts.ParallelContainers != 0 {
			return "", "", "", "", fmt.Errorf("TPU chip count %d cannot be evenly split across %d parallel containers", tpuInt, opts.ParallelContainers)
		}
		tpuLim = strconv.Itoa(tpuInt / opts.ParallelContainers)
	}
	return cpuLim, memLim, gpuLim, tpuLim, nil
}

func (g *GKEOrchestrator) calculateGCPMachineResourceLimits(opts ManifestOptions, mapped string) (cpu, mem, gpu, tpu string, err error) {
	machineName := opts.MachineType

	count, err := g.FetchMachineCapacity(machineName, opts.ClusterLocation)
	if err != nil {
		return "", "", "", "", fmt.Errorf("failed to resolve machine type %s: %w", machineName, err)
	}

	if count > 0 {
		logging.Info("Dynamically determined capacity for %s: %d", machineName, count)

		if strings.Contains(strings.ToLower(mapped), "nvidia") {
			return "", "", fmt.Sprintf("%d", count), "", nil
		}
		if strings.Contains(strings.ToLower(mapped), "tpu") {
			return "", "", "", fmt.Sprintf("%d", count), nil
		}
		return "", "", "", "", fmt.Errorf("machine type %s resolved to %d capacity but could not be classified as GPU or TPU (mapped label: %s)", machineName, count, mapped)
	}
	return "", "", "", "", fmt.Errorf("failed to determine capacity for machine type %s", machineName)
}

func (g *GKEOrchestrator) resolveMachineName(acceleratorType string) (string, error) {
	// Check if shorthand (key) existis in the static mao
	if fullType, exists := config.AcceleratorShorthandMap[strings.ToLower(acceleratorType)]; exists {
		return fullType, nil
	}
	// Check if the passed value is a full machine type (value) in the static map
	for _, v := range config.AcceleratorShorthandMap {
		if strings.EqualFold(v, acceleratorType) {
			return v, nil
		}
	}

	// Check cluster state [Dynamic accelerator to machine type mapping from the cluster]
	if g.acceleratorToMachineType != nil {
		if machineType, exists := g.acceleratorToMachineType[strings.ToLower(acceleratorType)]; exists {
			return machineType, nil
		}
	}

	// Check if the input is a full machine type and present in the cluster (required for CPUs).
	clusterMachineTypes := g.queryAllMachineTypes()
	if idx := slices.IndexFunc(clusterMachineTypes, func(cmt string) bool { return strings.EqualFold(acceleratorType, cmt) }); idx >= 0 {
		return clusterMachineTypes[idx], nil
	}

	// 3. Fail fast
	return "", fmt.Errorf("machine type %q could not be resolved from static maps or cluster state", acceleratorType)
}

func isNAPUnsupportedMachineType(lower string, hasComputeClass bool) bool {
	if lower == "f1-micro" || lower == "g1-small" {
		return true
	}
	return !hasComputeClass && isCustomMachineType(lower)
}

func napUnsupportedMachineTypeError(computeType string) error {
	return fmt.Errorf("machine type %q is not present in any eligible static node pool and cannot be auto-provisioned directly by GKE Node Auto-Provisioning; specify a predefined non-legacy GCE machine type with --compute-type (for example, n2-standard-32) or create a static node pool for %s", computeType, computeType)
}

// resolveJobMachineType maps --compute-type to a machine type, preferring the host shape used by the cluster's node pools for TPU shorthands.
func (g *GKEOrchestrator) resolveJobMachineType(computeType, napProvisioning, napReservation string, hasComputeClass bool) (string, error) {
	if mapped, isShorthand := config.AcceleratorShorthandMap[strings.ToLower(computeType)]; isShorthand {
		if config.IsTPU(mapped) {
			return g.resolveShorthandFromCluster(computeType, mapped)
		}
		return mapped, nil
	}

	machineName, err := g.resolveMachineName(computeType)
	if err != nil {
		return g.resolveUnmatchedComputeType(computeType, hasComputeClass)
	}
	if g.napEnabled && !config.IsKnownAccelerator(computeType) &&
		isNAPUnsupportedMachineType(strings.ToLower(strings.TrimSpace(machineName)), hasComputeClass) &&
		!g.hasStaticNodePoolForMachineType(machineName, napProvisioning, napReservation) {
		return "", napUnsupportedMachineTypeError(computeType)
	}
	return machineName, nil
}

// GenerateGKENodeSelectorLabel maps a GCE machine type or shorthand to its GKE accelerator node-selector label,
// returning acceleratorType unchanged when no mapping applies.
func (g *GKEOrchestrator) GenerateGKENodeSelectorLabel(acceleratorType string) string {
	resolvedLower := strings.ToLower(acceleratorType)

	parts := strings.Split(resolvedLower, "-")

	// Try matching first two parts (e.g., "g2-standard").
	if len(parts) >= 2 {
		family := parts[0] + "-" + parts[1]
		if label, ok := config.GetMachineMappings().MachineFamilyToLabelMap[family]; ok {
			return label
		}
	}

	// Try matching first part (e.g., "v6e").
	if len(parts) >= 1 {
		if label, ok := config.GetMachineMappings().MachineFamilyToLabelMap[parts[0]]; ok {
			return label
		}
	}

	return acceleratorType
}

var gceCPUMachinePrefixes = []string{
	"e2-", "f1-", "g1-",
	"n1-", "n2-", "n2d-", "n4-", "n4a-", "n4d-",
	"c2-", "c2d-", "c3-", "c3d-", "c4-", "c4a-", "c4d-",
	"t2a-", "t2d-",
	"m1-", "m2-", "m3-", "m4-",
	"h3-", "h4d-", "x4-", "z3-",
}

func hasGCECPUPrefix(lower string) bool {
	return slices.ContainsFunc(gceCPUMachinePrefixes, func(prefix string) bool {
		return strings.HasPrefix(lower, prefix)
	})
}

func isKnownGCECPUMachineSeries(lower string) bool {
	return strings.HasPrefix(lower, "custom-") || hasGCECPUPrefix(lower)
}

func (g *GKEOrchestrator) resolveUnmatchedComputeType(computeType string, hasComputeClass bool) (string, error) {
	resolved, shortErr := g.resolveShorthandFromCluster(computeType, "")
	if shortErr == nil {
		return resolved, nil
	}
	lower := strings.ToLower(strings.TrimSpace(computeType))
	napPassthrough := g.napEnabled && !config.IsKnownAccelerator(computeType) && strings.Contains(computeType, "-")
	if !isKnownGCECPUMachineSeries(lower) {
		lazyResolved, ok, capErr := g.resolveMachineTypeViaLazyCapacity(computeType)
		if capErr != nil {
			return "", fmt.Errorf("%w (failed to inspect cluster node pool machine capabilities: %w)", shortErr, capErr)
		}
		if ok {
			return lazyResolved, nil
		}
	}
	if napPassthrough {
		if isNAPUnsupportedMachineType(lower, hasComputeClass) {
			return "", napUnsupportedMachineTypeError(computeType)
		}
		return lower, nil
	}
	return resolved, shortErr
}

func (g *GKEOrchestrator) resolveMachineTypeViaLazyCapacity(computeType string) (string, bool, error) {
	if g.capacityResolved || g.capacityLocation == "" || len(g.clusterDesc.NodePools) == 0 {
		return "", false, nil
	}
	if err := g.ensureClusterCapacity(); err != nil {
		return "", false, err
	}
	mt, ok := g.acceleratorToMachineType[strings.ToLower(computeType)]
	return mt, ok && mt != "", nil
}

func (g *GKEOrchestrator) resolveTPURequirements(job *orchestrator.JobDefinition) (isDynamicSlicing bool, isStaticSlicing bool, err error) {
	isTPU7x := strings.Contains(strings.ToLower(job.MachineType), "tpu7x")
	if isTPU7x && job.Topology == "" {
		return false, false, fmt.Errorf("topology must be specified explicitly via --topology flag for TPU 7x machine type %s", job.MachineType)
	}

	// Validate topology shape before resolving/discovering
	if job.Topology != "" {
		if err := config.ValidateHardwareRequest(job.MachineType, job.Topology); err != nil {
			return false, false, err
		}
	}

	var topology string
	topology, isDynamicSlicing, err = g.resolveTopology(job)
	if err != nil {
		return false, false, err
	}
	job.Topology = topology

	if !isDynamicSlicing && job.Topology != "" {
		isStaticSlicing, err = g.verifyStaticSlicingActive(job.MachineType, job.Topology)
		if err != nil {
			return false, false, err
		}
	}

	if err = g.dynamicallyCalculateNodesPerSlice(job); err != nil {
		return false, false, err
	}

	if err = g.resolveTPUPlacementPolicy(job, isTPU7x, isDynamicSlicing); err != nil {
		return false, false, err
	}

	return isDynamicSlicing, isStaticSlicing, nil
}

func (g *GKEOrchestrator) resolveTPUPlacementPolicy(job *orchestrator.JobDefinition, isTPU7x, isDynamicSlicing bool) error {
	if job.PlacementPolicy != "" {
		return g.resolveWorkloadPlacementPolicy(job, isTPU7x, isDynamicSlicing)
	}
	if isTPU7x && !isDynamicSlicing && job.NodesPerSlice > 1 {
		policy, err := g.resolveWorkloadPolicy(job.MachineType, job.Topology, job.ClusterLocation, job.ProjectID, job.DryRunManifest != "")
		if err != nil {
			return err
		}
		job.PlacementPolicy = policy
	}
	return nil
}

// resolveWorkloadPlacementPolicy sanitizes user-specified placement policy URIs into bare resource names
// and validates their existence, project/region locality, topology, and static mode for TPU 7x workloads.
func (g *GKEOrchestrator) resolveWorkloadPlacementPolicy(job *orchestrator.JobDefinition, isTPU7x, isDynamicSlicing bool) error {
	if job.PlacementPolicy == "" {
		return nil
	}

	parsed := parseResourcePolicyURI(job.PlacementPolicy)
	if parsed.Name == "" {
		return fmt.Errorf("invalid placement policy %q: unable to determine policy name", job.PlacementPolicy)
	}
	job.PlacementPolicy = parsed.Name

	if err := validateResourcePolicyLocality(parsed, job.ProjectID, job.ClusterLocation); err != nil {
		return err
	}

	// GCE workload policies are queried and validated only where the hardware requires one:
	// static multi-host TPU 7x and GPU families listed in gpuWorkloadPolicyTopologies.
	// Other GPUs/CPUs may use either a compact placement or a workload policy, so only locality is checked.
	expectedTopology := ""
	if isTPU7x && !isDynamicSlicing && job.NodesPerSlice > 1 {
		expectedTopology = job.Topology
	} else if !isTPU7x {
		expectedTopology = gpuWorkloadPolicyTopology(job.MachineType)
	}
	if expectedTopology != "" && job.DryRunManifest == "" {
		clusterRegion := shell.ExtractRegion(job.ClusterLocation)
		return g.validateWorkloadPlacementPolicy(parsed.Name, clusterRegion, job.ProjectID, expectedTopology)
	}

	return nil
}

// resolveGPUPlacementPolicy validates a user-specified placement policy for GPU/CPU jobs and,
// for GPU families that cannot schedule without a GCE workload policy (e.g. A4X), discovers one
// when none was given: from the matching node pool on static clusters, or from GCE (creating the
// canonical policy if missing) under NAP. A policy is never created for a static cluster because
// nodes only carry the policy their node pool was built with.
func (g *GKEOrchestrator) resolveGPUPlacementPolicy(job *orchestrator.JobDefinition) error {
	if job.PlacementPolicy != "" {
		return g.resolveWorkloadPlacementPolicy(job, false, false)
	}
	topology := gpuWorkloadPolicyTopology(job.MachineType)
	if topology == "" {
		return nil
	}
	if job.GKENAPProvisioning != "" {
		policy, err := g.resolveWorkloadPolicy(job.MachineType, topology, job.ClusterLocation, job.ProjectID, job.DryRunManifest != "")
		if err != nil {
			return err
		}
		job.PlacementPolicy = policy
		return nil
	}
	policy, err := g.findPolicyInClusterNodePools(job.MachineType, topology, job.ClusterLocation, job.ProjectID, job.DryRunManifest != "")
	if err != nil {
		return err
	}
	if policy != "" {
		job.PlacementPolicy = policy
		return nil
	}
	logging.Warn("No node pool for %s carries a placement policy. %s requires a HIGH_THROUGHPUT workload policy with topology %s attached to its node pool; pods may fail to schedule or run with degraded performance. Create a node pool with the workload policy attached (it will then be discovered automatically), or use --gke-nap-provisioning.", job.MachineType, job.MachineType, topology)
	return nil
}

func (g *GKEOrchestrator) resolveK8sHardwareWithCPUValidation(job *orchestrator.JobDefinition) (JobProfile, bool, bool, error) {
	profile, isDynamicSlicing, isStaticSlicing, err := g.resolveK8sHardwareRequirements(job)
	if err != nil {
		return JobProfile{}, false, false, err
	}
	if err := validateK8sCPUJobResources(cmp.Or(job.MachineType, job.ComputeType), job.CPURequest, job.MemoryRequest, profile); err != nil {
		return JobProfile{}, false, false, err
	}
	return profile, isDynamicSlicing, isStaticSlicing, nil
}

func (g *GKEOrchestrator) resolveHardwareRequirements(job *orchestrator.JobDefinition) (profile JobProfile, isDynamicSlicing bool, isStaticSlicing bool, err error) {
	if g.mode == orchestrator.TypeK8s {
		return g.resolveK8sHardwareWithCPUValidation(job)
	}
	if job.ComputeType == "" {
		return JobProfile{}, false, false, nil
	}

	hasComputeClass := strings.TrimSpace(job.NodeConstraint[computeClassLabel]) != ""
	machineName, err := g.resolveJobMachineType(job.ComputeType, job.GKENAPProvisioning, job.GKENAPReservation, hasComputeClass)
	if err != nil {
		return JobProfile{}, false, false, err
	}
	job.MachineType = machineName
	if config.IsTPU(machineName) {
		isDynamicSlicing, isStaticSlicing, err = g.resolveGKETPUHardware(job)
		if err != nil {
			return JobProfile{}, false, false, err
		}
	} else {
		if err := g.resolveGPUPlacementPolicy(job); err != nil {
			return JobProfile{}, isDynamicSlicing, isStaticSlicing, err
		}
	}
	profile, err = g.determineIfCPUMachine(job.ComputeType, job.MachineType, job.ClusterLocation)
	if err != nil {
		return JobProfile{}, isDynamicSlicing, isStaticSlicing, err
	}
	profile.IsTPU = !profile.IsCPUMachine && config.IsTPU(machineName)
	if err := validateCPUJobResources(job.MachineType, job.CPURequest, job.MemoryRequest, profile); err != nil {
		return JobProfile{}, isDynamicSlicing, isStaticSlicing, err
	}
	if !profile.IsCPUMachine {
		if err := g.checkStaticAttachedGPUMachineError(job.ComputeType, job.MachineType); err != nil {
			return JobProfile{}, isDynamicSlicing, isStaticSlicing, err
		}
	}

	if err := g.validateConsumptionForStaticCluster(job); err != nil {
		return JobProfile{}, isDynamicSlicing, isStaticSlicing, err
	}

	return profile, isDynamicSlicing, isStaticSlicing, nil
}

// isSharedCoreMachineType returns true for GCE shared-core shapes (e.g., e2-micro, f1-micro)
// that expose 1 allocatable vCPU in GKE even when guestCpus is 2.
func isSharedCoreMachineType(machineType string) bool {
	trimmed := strings.TrimSpace(machineType)
	return trimmed != "" && strings.Count(trimmed, "-") <= 1
}

var (
	// arm64MachineFamilies lists GCE ARM64 machine families used as fallback when Compute API
	// architecture metadata is unavailable or unspecified.
	arm64MachineFamilies = []string{"a4x", "a5x", "c4a", "n4a", "t2a"}
	// arm64AcceleratorLabels lists GKE accelerator labels exclusive to ARM64 hosts.
	arm64AcceleratorLabels = []string{"nvidia-gb200", "nvidia-gb300", "nvidia-vr200"}
	// x86GPUMachinePrefixes lists GCE x86_64 GPU machine-type prefixes used as fallback when
	// Compute API architecture metadata is unavailable.
	x86GPUMachinePrefixes = []string{"a2-", "a3-", "a4-", "g2-", "g4-"}
	// x86GPUAcceleratorLabels lists GKE accelerator labels hosted on x86_64 machines.
	x86GPUAcceleratorLabels = []string{
		"nvidia-l4",
		"nvidia-tesla-t4",
		"nvidia-tesla-v100",
		"nvidia-tesla-a100",
		"nvidia-h100-80gb",
		"nvidia-h100-mega-80gb",
		"nvidia-h200-141gb",
		"nvidia-b200",
		"nvidia-rtx-pro-6000",
	}
)

func resolveArchitectureMachineToken(machineType string) string {
	lower := strings.ToLower(strings.TrimSpace(machineType))
	if lower == "" {
		return ""
	}
	if mapped, ok := config.AcceleratorShorthandMap[lower]; ok {
		return strings.ToLower(mapped)
	}
	return lower
}

func isKnownARM64MachineType(machineType string) bool {
	lower := resolveArchitectureMachineToken(machineType)
	if lower == "" {
		return false
	}
	if slices.Contains(arm64AcceleratorLabels, lower) {
		return true
	}
	return slices.ContainsFunc(arm64MachineFamilies, func(family string) bool {
		return lower == family || strings.HasPrefix(lower, family+"-")
	})
}

func isKnownX86MachineType(machineType string) bool {
	lower := resolveArchitectureMachineToken(machineType)
	if lower == "" || isKnownARM64MachineType(lower) {
		return false
	}
	isBareCustom := strings.HasPrefix(lower, "custom-") && len(lower) > len("custom-") && lower[len("custom-")] >= '0' && lower[len("custom-")] <= '9'
	if config.IsTPU(lower) || hasGCECPUPrefix(lower) || isBareCustom || slices.Contains(x86GPUAcceleratorLabels, lower) {
		return true
	}
	return slices.ContainsFunc(x86GPUMachinePrefixes, func(prefix string) bool {
		return strings.HasPrefix(lower, prefix)
	})
}

func inferMachineArchitecture(apiArch, machineType string) string {
	if arch := k8s.NormalizeArchitecture(apiArch); arch != "" {
		return arch
	}
	if isKnownARM64MachineType(machineType) {
		return "arm64"
	}
	if isKnownX86MachineType(machineType) {
		return "amd64"
	}
	return ""
}

func singleNodeConstraintArch(constraints map[string]string) string {
	for _, key := range []string{k8s.ArchLabel, k8s.BetaArchLabel} {
		raw := strings.TrimSpace(constraints[key])
		if raw == "" || strings.Contains(raw, "|") {
			continue
		}
		if arch := k8s.NormalizeArchitecture(raw); arch != "" {
			return arch
		}
	}
	return ""
}

func (g *GKEOrchestrator) cachedMachineArchitecture(machineType, location string) string {
	mt := strings.TrimSpace(machineType)
	if mt == "" {
		return ""
	}
	g.machineCapMu.RLock()
	defer g.machineCapMu.RUnlock()
	if g.machineCapCache == nil {
		return ""
	}
	if location != "" {
		if cap, ok := g.machineCapCache[mt+":"+location]; ok && cap.Architecture != "" {
			return cap.Architecture
		}
	}
	prefix := mt + ":"
	for k, cap := range g.machineCapCache {
		if strings.HasPrefix(k, prefix) && cap.Architecture != "" {
			return cap.Architecture
		}
	}
	return ""
}

// resolveTargetArchitecture returns the canonical target CPU architecture ("arm64", "amd64", or "" if unknown).
// When fetchIfUncached is true in GKE mode and no cached MachineTypeCap exists, it queries Compute Engine so
// unknown future ARM64/x86 machine families are detected via MachineType.Architecture before falling back to
// known family prefixes.
func (g *GKEOrchestrator) resolveTargetArchitecture(job orchestrator.JobDefinition, profile JobProfile, fetchIfUncached bool) string {
	if arch := k8s.NormalizeArchitecture(profile.Architecture); arch != "" {
		return arch
	}
	if g.mode == orchestrator.TypeK8s {
		return g.resolveK8sTargetArchitecture(job.ComputeType, job.MachineType, job.NodeConstraint, profile.K8sPool)
	}
	target := cmp.Or(strings.TrimSpace(job.MachineType), strings.TrimSpace(job.ComputeType))
	if arch := g.cachedMachineArchitecture(target, job.ClusterLocation); arch != "" {
		return arch
	}
	if fetchIfUncached && strings.TrimSpace(job.MachineType) != "" && strings.TrimSpace(job.ClusterLocation) != "" && g.machineTypeClient != nil {
		if cap, err := g.FetchMachineCapabilities(job.MachineType, job.ClusterLocation); err == nil && cap.Architecture != "" {
			return cap.Architecture
		}
	}
	if arch := inferMachineArchitecture("", target); arch != "" {
		return arch
	}
	return singleNodeConstraintArch(job.NodeConstraint)
}

func (g *GKEOrchestrator) resolveK8sTargetArchitecture(computeType, machineType string, nodeConstraint map[string]string, pool *k8s.PoolCapacity) string {
	if pool != nil {
		if arch := k8s.NormalizeArchitecture(pool.Architecture); arch != "" {
			return arch
		}
	}
	if matched, ok := g.findK8sPoolForRequest(computeType, machineType); ok {
		if arch := k8s.NormalizeArchitecture(matched.Architecture); arch != "" {
			return arch
		}
	}
	if arch := singleNodeConstraintArch(nodeConstraint); arch != "" {
		return arch
	}
	return inferMachineArchitecture("", cmp.Or(strings.TrimSpace(machineType), strings.TrimSpace(computeType)))
}

var singleThreadPerCorePrefixes = []string{"t2a-", "t2d-", "c4a-", "n4a-", "h3-", "h4d-"}

func isSingleThreadPerCoreFamily(machineType string) bool {
	lower := strings.ToLower(strings.TrimSpace(machineType))
	return slices.ContainsFunc(singleThreadPerCorePrefixes, func(prefix string) bool {
		return strings.HasPrefix(lower, prefix)
	})
}

func (g *GKEOrchestrator) getThreadsPerCore(machineType string) string {
	if tpc, ok := g.machineTypeToThreadsPerCore[machineType]; ok {
		return tpc
	}
	for _, np := range g.clusterDesc.NodePools {
		if isSystemPool(np) {
			continue
		}
		if strings.EqualFold(np.Config.MachineType, machineType) && np.Config.AdvancedMachineFeatures != nil {
			return np.Config.AdvancedMachineFeatures.ThreadsPerCore
		}
	}
	return ""
}

func (g *GKEOrchestrator) isCachedHalvedCPUs(machineType string, guestCpus int) bool {
	g.machineCapMu.RLock()
	defer g.machineCapMu.RUnlock()
	for k, cap := range g.machineCapCache {
		if strings.HasPrefix(k, machineType+":") && cap.GuestCpus > 0 && guestCpus == cap.GuestCpus/2 && cap.GuestCpus != guestCpus {
			return true
		}
	}
	return false
}

func (g *GKEOrchestrator) getEffectiveCPUs(machineType string, guestCpus int) int {
	return g.getEffectiveCPUsForThreadsPerCore(machineType, guestCpus, g.getThreadsPerCore(machineType))
}

func (g *GKEOrchestrator) getEffectiveCPUsForThreadsPerCore(machineType string, guestCpus int, threadsPerCore string) int {
	if guestCpus <= 0 {
		return 0
	}
	if isSharedCoreMachineType(machineType) {
		return 1
	}
	if threadsPerCore == "1" && !isSingleThreadPerCoreFamily(machineType) {
		if g.isCachedHalvedCPUs(machineType, guestCpus) {
			return guestCpus
		}
		return guestCpus / 2
	}
	return guestCpus
}

func appendPoolAcceleratorTypes(accels []string, poolAccels []gkeAccelerator) []string {
	for _, a := range poolAccels {
		if t := strings.TrimSpace(a.AcceleratorType); t != "" && !slices.Contains(accels, t) {
			accels = append(accels, t)
		}
	}
	return accels
}

// staticAttachedGPUAccelerators returns the unique attached GPU types when static non-system pools
// for machineType only provide attached GPUs (no active CPU-only pool exists).
func (g *GKEOrchestrator) staticAttachedGPUAccelerators(machineType string) []string {
	if g.napEnabled || strings.TrimSpace(machineType) == "" {
		return nil
	}
	var accels []string
	for _, np := range g.clusterDesc.NodePools {
		if np.Name == "default-pool" || isSystemPool(np) || !strings.EqualFold(np.Config.MachineType, machineType) {
			continue
		}
		if len(np.Config.Accelerators) == 0 {
			if g.getNodeCount(np) > 0 {
				return nil
			}
			continue
		}
		accels = appendPoolAcceleratorTypes(accels, np.Config.Accelerators)
	}
	slices.Sort(accels)
	return accels
}

func (g *GKEOrchestrator) checkStaticAttachedGPUMachineError(computeType, machineType string) error {
	if config.IsKnownAccelerator(computeType) {
		return nil
	}
	if _, isAttachedAccel := g.acceleratorToMachineType[strings.ToLower(strings.TrimSpace(computeType))]; isAttachedAccel {
		return nil
	}
	if accels := g.staticAttachedGPUAccelerators(machineType); len(accels) > 0 {
		return fmt.Errorf("static node pools for machine type %s only provide attached GPUs (%s); pass the accelerator label (e.g., --compute-type %s) or add a CPU-only node pool", machineType, strings.Join(accels, ", "), accels[0])
	}
	return nil
}

func (g *GKEOrchestrator) determineIfCPUMachine(computeType, machineType, clusterLocation string) (JobProfile, error) {
	if config.IsKnownAccelerator(computeType) || config.IsKnownAccelerator(machineType) {
		return JobProfile{}, nil
	}
	if _, isAttachedAccel := g.acceleratorToMachineType[strings.ToLower(strings.TrimSpace(computeType))]; isAttachedAccel {
		return JobProfile{}, nil
	}
	if len(g.staticAttachedGPUAccelerators(machineType)) > 0 {
		return JobProfile{}, nil
	}

	cap, err := g.FetchMachineCapabilities(machineType, clusterLocation)
	if err != nil {
		return JobProfile{}, fmt.Errorf("failed to fetch machine capabilities for %s: %w", machineType, err)
	}

	if len(cap.Accelerators) > 0 {
		return JobProfile{Architecture: cap.Architecture}, nil
	}

	logging.Info("Dynamically determined %s is a CPU-only machine during manifest preparation", machineType)
	return JobProfile{
		IsCPUMachine:  true,
		Architecture:  cap.Architecture,
		CapacityCount: g.getEffectiveCPUs(machineType, cap.GuestCpus),
		MemoryMb:      cap.MemoryMb,
	}, nil
}

// errTPUNumNodes is shared by the GKE preflight and the k8s post-discovery TPU --num-nodes checks.
var errTPUNumNodes = errors.New("--num-nodes cannot be used with TPU jobs (it is calculated automatically from topology)")

// validateGKETPUNumNodes rejects --num-nodes on GKE TPU jobs before any cluster access or add-on prompts. In k8s
// mode the equivalent check runs after node discovery, since custom TPU pools are only identifiable from inventory.
func validateGKETPUNumNodes(job orchestrator.JobDefinition) error {
	if !job.NumNodesSpecified {
		return nil
	}
	if config.IsTPU(job.ComputeType) {
		return errTPUNumNodes
	}
	return nil
}

func (g *GKEOrchestrator) resolveGKETPUHardware(job *orchestrator.JobDefinition) (isDynamicSlicing, isStaticSlicing bool, err error) {
	isDynamicSlicing, isStaticSlicing, err = g.resolveTPURequirements(job)
	if err != nil {
		return false, false, err
	}
	if job.GKENAPProvisioning != "" {
		if isDynamicSlicing {
			return false, false, fmt.Errorf("TPU Dynamic Slicing is not supported on GKE Node Auto-Provisioning (NAP) workloads")
		}
		if isStaticSlicing {
			return false, false, fmt.Errorf("TPU Static Sub-slicing is not supported on GKE Node Auto-Provisioning (NAP) workloads")
		}
		if job.GKEScheduler == "gke.io/tpu-provisioning-request" {
			return false, false, fmt.Errorf("TPU ProvisioningRequest (DWS Flex) is not supported on GKE Node Auto-Provisioning (NAP) workloads")
		}
	}
	return isDynamicSlicing, isStaticSlicing, nil
}

func isCandidateCompatibleForComputeType(computeType, candidate string) bool {
	if !config.IsTPU(candidate) {
		return true
	}
	topo, err := config.ResolveTopologyForChips(strings.ToLower(computeType), candidate)
	if err != nil {
		return true
	}
	nodes, err := config.CalculateAcceleratorNodes(candidate, topo, 0)
	if err != nil {
		return false
	}
	hostChips := config.AcceleratorsPerVM(candidate)
	return nodes == 1 || hostChips == 4
}

func (g *GKEOrchestrator) resolveShorthandFromCluster(computeType, defaultMachineType string) (string, error) {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(computeType)), "tpu-") {
		return "", fmt.Errorf("compute type %q is an accelerator label, not a shorthand", computeType)
	}
	prefix := strings.Split(computeType, "-")[0]
	candidates := config.GetCandidatesForShorthand(prefix)
	if len(candidates) == 0 {
		return "", fmt.Errorf("compute type %q is not a known shorthand and could not be resolved", computeType)
	}

	clusterMachineTypes := g.queryAllMachineTypes()

	var inCluster []string
	for _, c := range candidates {
		if !isCandidateCompatibleForComputeType(computeType, c) {
			continue
		}
		if slices.ContainsFunc(clusterMachineTypes, func(cmt string) bool { return strings.EqualFold(cmt, c) }) {
			inCluster = append(inCluster, c)
		}
	}

	if defaultMachineType != "" && (len(inCluster) == 0 || slices.Contains(inCluster, defaultMachineType)) {
		// Present, or absent along with the rest of its family: node auto-provisioning
		// may still create it, and otherwise the capacity lookup reports the gap.
		return defaultMachineType, nil
	}

	switch len(inCluster) {
	case 1:
		logging.Info("Disambiguated %q to %q based on cluster state.", prefix, inCluster[0])
		return inCluster[0], nil
	case 0:
		return "", fmt.Errorf("no matching machine types found in cluster for shorthand %q. Available candidates: %v", prefix, candidates)
	default:
		return "", fmt.Errorf("multiple matching machine types found in cluster for shorthand %q: %v. Please pass the required machine type with --compute-type to disambiguate", prefix, inCluster)
	}
}

func (g *GKEOrchestrator) dynamicallyCalculateNodesPerSlice(job *orchestrator.JobDefinition) error {
	if !config.IsTPU(job.MachineType) {
		if job.NodesPerSlice <= 0 {
			job.NodesPerSlice = 1 // default to 1 for non-TPU jobs if not provided
		}
		return nil
	}
	if job.Topology == "" {
		return fmt.Errorf("could not resolve TPU topology for the provided machine type: %q", job.MachineType)
	}
	machineType := job.MachineType
	accelsPerVM, err := g.FetchMachineCapacity(machineType, job.ClusterLocation)
	if err != nil {
		logging.Warn("Failed to fetch machine capacity for %s: %v. Falling back to static defaults.", machineType, err)
		accelsPerVM = 0 // Fallback to static logic in CalculateAcceleratorNodes
	}
	nodes, err := config.CalculateAcceleratorNodes(machineType, job.Topology, accelsPerVM)
	if err != nil {
		return fmt.Errorf("failed to calculate nodes from topology: %w", err)
	}
	job.NodesPerSlice = nodes
	if job.NodesPerSlice <= 0 {
		return fmt.Errorf("invalid nodes_per_slice (%d) for topology %s", job.NodesPerSlice, job.Topology)
	}
	logging.Info("Dynamically determined nodes_per_slice for %s: %d", job.Topology, job.NodesPerSlice)
	return nil
}

func (g *GKEOrchestrator) queryAllMachineTypes() []string {
	uniqueMap := make(map[string]struct{})
	for _, np := range g.clusterDesc.NodePools {
		if np.Config.MachineType != "" {
			uniqueMap[np.Config.MachineType] = struct{}{}
		}
	}
	return slices.Collect(maps.Keys(uniqueMap))
}

func (g *GKEOrchestrator) resolveTopology(job *orchestrator.JobDefinition) (string, bool, error) {
	if g.topologyCache == nil {
		g.topologyCache = make(map[string]cachedTopology)
	}

	ns := cmp.Or(strings.TrimSpace(g.namespace), "default")
	cacheKey := job.ComputeType + ":" + job.Topology + ":" + job.MachineType + ":" + ns + ":" + strings.TrimSpace(job.KueueQueueName)
	if val, ok := g.topologyCache[cacheKey]; ok {
		return val.topology, val.isDynamicSlicing, nil
	}

	top, dynSlicing, err := g.resolveDynamicSlicingTopology(job)
	if err != nil {
		return "", dynSlicing, err
	}
	if dynSlicing {
		g.topologyCache[cacheKey] = cachedTopology{topology: top, isDynamicSlicing: true}
		return top, true, nil
	}

	if job.Topology == "" {
		topo, err := config.ResolveTopologyForChips(job.ComputeType, job.MachineType)
		if err == nil {
			logging.Info("Auto-resolved topology %s for shorthand %s", topo, job.ComputeType)
			job.Topology = topo
		} else {
			if !strings.Contains(err.Error(), "invalid accelerator type format") {
				return "", false, err
			}
		}
	}

	logging.Info("Auto-discovering Topology for %s...", job.MachineType)
	accelLabel := g.GenerateGKENodeSelectorLabel(job.MachineType)
	topologies, err := g.queryDiscoveredTopologies(accelLabel, job.MachineType)
	if err != nil {
		return "", false, err
	}

	parts := strings.Split(job.ComputeType, "-")
	var requestedChips int
	if len(parts) == 2 {
		// If parts[1] is not a valid integer, Atoi returns 0.
		// We ignore the error and fall back to resolving without size restriction.
		requestedChips, _ = strconv.Atoi(parts[1])
	}
	res, err := g.selectTopology(job.Topology, topologies, job.MachineType, requestedChips)
	if err == nil {
		g.topologyCache[cacheKey] = cachedTopology{topology: res, isDynamicSlicing: false}
	}
	return res, false, err
}

func calculateChipsFromTopology(topology string) int {
	parts := strings.Split(topology, "x")
	chips := 1
	for _, p := range parts {
		n, _ := strconv.Atoi(p)
		if n > 0 {
			chips *= n
		}
	}
	return chips
}

func (g *GKEOrchestrator) selectTopology(requested string, topologies map[string]bool, accelType string, requestedChips int) (string, error) {
	if len(topologies) == 0 {
		if requested != "" {
			logging.Info("Warning: No active topologies discovered from Kueue or Nodes. Fast-tracking provided topology: %s", requested)
			return requested, nil
		}
		return "", nil
	}

	if requested != "" {
		if err := g.validateRequestedTopology(requested, topologies, accelType); err != nil {
			return "", err
		}
		return requested, nil
	}

	if requestedChips > 0 {
		for t := range topologies {
			chips := calculateChipsFromTopology(t)
			if chips == requestedChips {
				logging.Info("Auto-discovered Topology matching requested size (%d chips): %s", requestedChips, t)
				return t, nil
			}
		}
		return "", fmt.Errorf("no discovered topologies match the requested size of %d chips", requestedChips)
	}

	uniqueTops := slices.Sorted(maps.Keys(topologies))

	if len(uniqueTops) == 1 {
		logging.Info("Auto-discovered Topology: %s", uniqueTops[0])
		return uniqueTops[0], nil
	}

	logging.Info("Warning: Multiple Topologies found (%v). Defaulting to the first one: %s", uniqueTops, uniqueTops[0])
	return uniqueTops[0], nil
}

func (g *GKEOrchestrator) validateRequestedTopology(requested string, topologies map[string]bool, accelType string) error {
	if topologies[requested] {
		logging.Info("Validated provided Topology: %s", requested)
		return nil
	}

	if g.napEnabled {
		logging.Info("NAP is enabled. Allowing requested topology %s which differs from currently discovered limits (may trigger new node pool creation).", requested)
		return nil
	}

	for t := range topologies {
		fit, err := config.CheckTopologyContainment(requested, t, accelType)
		if err != nil {
			return fmt.Errorf("failed to check topology containment: %w", err)
		}
		if fit {
			hasSlicing, err := g.hasSlicingTopologies()
			if err != nil {
				return err
			}
			if !hasSlicing {
				valid := slices.Sorted(maps.Keys(topologies))
				return fmt.Errorf("requested topology %s fits inside discovered limits but no slicing labels found. It must match discovered limits exactly: %v", requested, valid)
			}
			logging.Info("Validated provided Topology: %s", requested)
			return nil
		}
	}

	valid := slices.Sorted(maps.Keys(topologies))
	return fmt.Errorf("requested topology %s is not valid for cluster. It must match or fit inside discovered limits: %v", requested, valid)
}

func (g *GKEOrchestrator) resolveDynamicSlicingTopology(job *orchestrator.JobDefinition) (string, bool, error) {
	active, err := g.verifyDynamicSlicingActive(job.ComputeType, job.MachineType, job.Topology, job.ClusterLocation, job.ProjectID, job.KueueQueueName)
	if err != nil {
		return "", active, err
	}
	if active {
		logging.Info("Dynamic-slicing detected. Skipping strict physical state queries for topology.")
		if job.Topology != "" {
			if err := config.Validate3DTopology(job.Topology, job.MachineType, true); err != nil {
				return "", true, err
			}
			logging.Info("Validated provided Topology (Dynamic-Slicing): %s", job.Topology)
			return job.Topology, true, nil
		}
		return "", true, nil
	}
	return "", false, nil
}

func (g *GKEOrchestrator) nodePoolTopologiesForMachine(machineType string) []string {
	var topologies []string
	for _, np := range g.clusterDesc.NodePools {
		if !strings.EqualFold(np.Config.MachineType, machineType) {
			continue
		}
		if topo := nodePoolTopology(np); topo != "" {
			topologies = append(topologies, topo)
		}
	}
	return topologies
}

func (g *GKEOrchestrator) queryResourceFlavorTopologies(kc KubeClient, accelLabel string) ([]string, bool, error) {
	// ResourceFlavors store accelerator selectors under spec.nodeLabels (not metadata.labels),
	// so server-side metadata labelSelector misses standard Kueue flavors; filter client-side.
	items, err := g.listResourceFlavorsCached(kc)
	if err != nil {
		switch {
		case k8s.IsNotFoundOrNoMatchError(err):
			return nil, false, nil
		case k8s.IsForbiddenError(err):
			logging.Warn("Could not query Kueue ResourceFlavors for topology (%v); falling back to Nodes.", err)
			return nil, false, nil
		default:
			return nil, false, fmt.Errorf("failed to query Kueue ResourceFlavors for topology: %w", err)
		}
	}
	var topos []string
	hasUnpinned := false
	for _, item := range items {
		rfAccel, _, _ := unstructured.NestedString(item.Object, "spec", "nodeLabels", k8s.GKETPUAcceleratorLabel)
		if rfAccel == "" {
			rfAccel = item.GetLabels()[k8s.GKETPUAcceleratorLabel]
		}
		if accelLabel != "" && !strings.EqualFold(strings.TrimSpace(rfAccel), accelLabel) {
			continue
		}
		if topo, _, _ := unstructured.NestedString(item.Object, "spec", "nodeLabels", tpuTopologyLabel); strings.TrimSpace(topo) != "" {
			topos = append(topos, strings.TrimSpace(topo))
		} else {
			hasUnpinned = true
		}
	}
	return topos, hasUnpinned, nil
}

func toTopologySet(values ...[]string) map[string]bool {
	set := make(map[string]bool)
	for _, slice := range values {
		for _, v := range slice {
			if trimmed := strings.TrimSpace(v); trimmed != "" {
				set[trimmed] = true
			}
		}
	}
	return set
}

func (g *GKEOrchestrator) queryDiscoveredTopologies(accelLabel string, machineType string) (map[string]bool, error) {
	cacheKey := accelLabel + ":" + machineType
	if g.discoveredTopologiesCache != nil {
		if cached, ok := g.discoveredTopologiesCache[cacheKey]; ok {
			return maps.Clone(cached), nil
		}
	}

	nodePoolTopologies := g.nodePoolTopologiesForMachine(machineType)

	kc, err := g.requireKubeClient()
	if err != nil {
		return nil, fmt.Errorf("failed to initialize Kubernetes client for topology discovery: %w", err)
	}

	var discovered []string
	hasUnpinned := false
	if g.kueueEnabled() {
		discovered, hasUnpinned, err = g.queryResourceFlavorTopologies(kc, accelLabel)
		if err != nil {
			return nil, err
		}
	}

	if len(discovered) == 0 || hasUnpinned {
		selector := fmt.Sprintf("%s=%s", k8s.GKETPUAcceleratorLabel, accelLabel)
		nodes, err := kc.ListResources(k8s.NodeGVR, "", selector, "")
		if err != nil {
			if !k8s.IsForbiddenError(err) {
				return nil, fmt.Errorf("failed to query Nodes for topology: %w", err)
			}
			logging.Warn("Insufficient RBAC permissions to query Nodes for topology (403 Forbidden); falling back to node pool metadata topologies.")
		} else {
			for _, n := range nodes {
				if topo := strings.TrimSpace(n.GetLabels()[tpuTopologyLabel]); topo != "" {
					discovered = append(discovered, topo)
				}
			}
		}
	}

	result := toTopologySet(nodePoolTopologies, discovered)
	if g.discoveredTopologiesCache == nil {
		g.discoveredTopologiesCache = make(map[string]map[string]bool)
	}
	g.discoveredTopologiesCache[cacheKey] = result
	return maps.Clone(result), nil
}

const (
	mibBytes             int64 = 1024 * 1024
	gkeEvictionMemoryMiB int64 = 100
	gcsFuseCPUMilli      int64 = 250
	gcsFuseMemoryMiB     int64 = 256
	gcsFuseMemoryBytes   int64 = gcsFuseMemoryMiB * mibBytes
)

// formatAllocatableMemory floors bytes to MiB (~GiB when >= 1 GiB) so remediation hints never exceed allocatable.
func formatAllocatableMemory(bytes int64) string {
	if bytes < mibBytes {
		return fmt.Sprintf("%d bytes", bytes)
	}
	mib := bytes / mibBytes
	if mib >= 1024 {
		return fmt.Sprintf("%dMi (~%dGi)", mib, mib/1024)
	}
	return fmt.Sprintf("%dMi", mib)
}

func warnFractionalCPUOptions(machineType, cpuReq, memReq string, gcsFuseEnabled bool, effectiveCPUs, memoryMb int) {
	if cpuReq == "" {
		logging.Warn("--memory is set without --cpu; pods on shared CPU nodes receive minimal CPU share when sibling pods are busy; consider setting --cpu as well")
	} else if memReq == "" {
		logging.Warn("--cpu is set without --memory; pods on shared CPU nodes have no memory reservation and are prioritized for OOM eviction; consider setting --memory as well")
	}
	if !gcsFuseEnabled {
		return
	}
	warnGCSFuseCPUHeadroom(machineType, cpuReq, effectiveCPUs)
	warnGCSFuseMemoryHeadroom(machineType, memReq, memoryMb)
}

func warnGCSFuseCPUHeadroom(machineType, cpuReq string, effectiveCPUs int) {
	if cpuReq == "" || effectiveCPUs <= 0 {
		return
	}
	qty, err := k8s.ParseCPURequest(cpuReq)
	if err != nil {
		return
	}
	allocMilli := calculateAllocatableCPUMilli(effectiveCPUs)
	allocQty := resource.NewMilliQuantity(allocMilli, resource.DecimalSI)
	headroomMilli := max(0, allocMilli-gcsFuseCPUMilli)
	headroomQty := resource.NewMilliQuantity(headroomMilli, resource.DecimalSI)
	if qty.Cmp(*headroomQty) > 0 {
		logging.Warn("--cpu %s leaves less than %dm headroom on machine type %s for the GKE GCS FUSE CSI sidecar (pre-GKE 1.37.2 tiered allocatable CPU estimate: %s); pods may stay Pending unless you lower --cpu to at most %s or add the gke-gcsfuse/cpu-request pod annotation under pod_template in a custom base.tmpl (--gke-custom-templates-path)", cpuReq, gcsFuseCPUMilli, machineType, allocQty.String(), headroomQty.String())
	}
}

func warnGCSFuseMemoryHeadroom(machineType, memReq string, memoryMb int) {
	if memReq == "" || memoryMb <= 0 {
		return
	}
	qty, err := k8s.ParseMemoryRequest(memReq)
	if err != nil {
		return
	}
	allocBytes := calculateAllocatableMemoryBytes(memoryMb)
	if allocBytes <= gcsFuseMemoryBytes {
		logging.Warn("--memory %s on machine type %s (pre-GKE 1.37.2 tiered allocatable memory estimate %s) leaves less than %dMi for the GKE GCS FUSE CSI sidecar; pods may stay Pending unless you use a larger --compute-type or add the gke-gcsfuse/memory-request pod annotation under pod_template in a custom base.tmpl (--gke-custom-templates-path)", memReq, machineType, formatAllocatableMemory(allocBytes), gcsFuseMemoryMiB)
		return
	}
	headroomBytes := allocBytes - gcsFuseMemoryBytes
	headroomQty := resource.NewQuantity(headroomBytes, resource.BinarySI)
	if qty.Cmp(*headroomQty) > 0 {
		logging.Warn("--memory %s leaves less than %dMi headroom on machine type %s for the GKE GCS FUSE CSI sidecar (pre-GKE 1.37.2 tiered allocatable memory estimate: %s); pods may stay Pending on clusters older than GKE 1.37.2 unless you lower --memory to at most %s or add the gke-gcsfuse/memory-request pod annotation under pod_template in a custom base.tmpl (--gke-custom-templates-path)", memReq, gcsFuseMemoryMiB, machineType, formatAllocatableMemory(allocBytes), formatAllocatableMemory(headroomBytes))
	}
}

// calculateAllocatableMemoryBytes estimates GKE allocatable memory using tiered system reservations plus 100 MiB eviction headroom.
func calculateAllocatableMemoryBytes(memoryMb int) int64 {
	if memoryMb <= 0 {
		return 0
	}
	totalBytes := int64(memoryMb) * mibBytes
	evictionBytes := gkeEvictionMemoryMiB * mibBytes
	if memoryMb < 1024 {
		return max(0, totalBytes-255*mibBytes-evictionBytes)
	}
	var reserveBytes int64
	tiers := []struct {
		spanMiB int64
		pct     int64
	}{
		{4096, 25},   // first 4 GiB: 25%
		{4096, 20},   // next 4 GiB (4..8 GiB): 20%
		{8192, 10},   // next 8 GiB (8..16 GiB): 10%
		{114688, 6},  // next 112 GiB (16..128 GiB): 6%
		{1 << 60, 2}, // above 128 GiB: 2%
	}
	remaining := int64(memoryMb)
	for _, tier := range tiers {
		if remaining <= 0 {
			break
		}
		chunk := min(remaining, tier.spanMiB)
		reserveBytes += (chunk * mibBytes * tier.pct) / 100
		remaining -= chunk
	}
	return max(0, totalBytes-reserveBytes-evictionBytes)
}

// calculateMaxAllocatableMemoryBytes returns the GKE 1.37.2+ upper-bound allocatable memory.
func calculateMaxAllocatableMemoryBytes(memoryMb int) int64 {
	legacy := calculateAllocatableMemoryBytes(memoryMb)
	if memoryMb < 1024 {
		return legacy
	}
	// Min GKE 1.37.2+ reserve: 15Mi*8 (min max-pods) + 500Mi (COS) + 100Mi eviction.
	const minGKE137ReserveMiB = 15*8 + 500 + gkeEvictionMemoryMiB
	totalBytes := int64(memoryMb) * mibBytes
	return max(legacy, totalBytes-minGKE137ReserveMiB*mibBytes)
}

// calculateMaxAllocatableCPUMilli returns the GKE 1.37.2+ upper-bound allocatable CPU (1000m reserve cap).
func calculateMaxAllocatableCPUMilli(vCPUs int) int64 {
	if vCPUs <= 0 {
		return 0
	}
	legacy := calculateAllocatableCPUMilli(vCPUs)
	if vCPUs <= 1 {
		return legacy
	}
	return max(legacy, int64(vCPUs)*1000-1000)
}

func validateCPUJobResources(machineType, cpuReq, memReq string, profile JobProfile) error {
	cpuReq = strings.TrimSpace(cpuReq)
	memReq = strings.TrimSpace(memReq)
	if cpuReq == "" && memReq == "" {
		return nil
	}
	if !profile.IsCPUMachine {
		return fmt.Errorf("--cpu and --memory are only supported for CPU workloads, not accelerator machine type %q", machineType)
	}
	if err := validateCPURequestBound(machineType, cpuReq, profile.CapacityCount); err != nil {
		return err
	}
	return validateMemoryRequestBound(machineType, memReq, profile.MemoryMb)
}

func validateK8sCPUJobResources(machineType, cpuReq, memReq string, profile JobProfile) error {
	cpuReq = strings.TrimSpace(cpuReq)
	memReq = strings.TrimSpace(memReq)
	if cpuReq == "" && memReq == "" {
		return nil
	}
	if !profile.IsCPUMachine {
		return fmt.Errorf("--cpu and --memory are only supported for CPU workloads, not accelerator machine type %q", machineType)
	}
	target := cmp.Or(machineType, "discovered CPU node pool")
	if err := validateK8sCPURequestBound(target, cpuReq, profile.AllocatableCPUMilli); err != nil {
		return err
	}
	memMiB := 0
	if profile.K8sPool != nil {
		memMiB = profile.K8sPool.MemMiBPerNode
	}
	return validateK8sMemoryRequestBound(target, memReq, memMiB)
}

func validateK8sCPURequestBound(target, cpuReq string, allocatableMilli int64) error {
	if cpuReq == "" {
		return nil
	}
	qty, err := k8s.ParseCPURequest(cpuReq)
	if err != nil {
		return err
	}
	if allocatableMilli <= 0 {
		return nil
	}
	allocQty := resource.NewMilliQuantity(allocatableMilli, resource.DecimalSI)
	if qty.Cmp(*allocQty) > 0 {
		return fmt.Errorf("requested --cpu %s exceeds node allocatable CPU (%s) for %s; lower --cpu to at most %s, choose a larger --compute-type, or omit --cpu/--memory for full-node sizing", cpuReq, allocQty.String(), target, allocQty.String())
	}
	return nil
}

func validateK8sMemoryRequestBound(target, memReq string, memMiB int) error {
	if memReq == "" {
		return nil
	}
	qty, err := k8s.ParseMemoryRequest(memReq)
	if err != nil {
		return err
	}
	if memMiB <= 0 {
		return nil
	}
	allocBytes := int64(memMiB) * mibBytes
	allocQty := resource.NewQuantity(allocBytes, resource.BinarySI)
	if qty.Cmp(*allocQty) > 0 {
		allocDesc := formatAllocatableMemory(allocBytes)
		return fmt.Errorf("requested --memory %s exceeds node allocatable memory (%s) for %s; lower --memory to at most %s, choose a larger --compute-type, or omit --cpu/--memory for full-node sizing", memReq, allocDesc, target, allocDesc)
	}
	return nil
}

func validateCPURequestBound(machineType, cpuReq string, effectiveCPUs int) error {
	if cpuReq == "" {
		return nil
	}
	qty, err := k8s.ParseCPURequest(cpuReq)
	if err != nil {
		return err
	}
	if effectiveCPUs <= 0 {
		return nil
	}
	legacyMilli := calculateAllocatableCPUMilli(effectiveCPUs)
	maxMilli := calculateMaxAllocatableCPUMilli(effectiveCPUs)
	maxQty := resource.NewMilliQuantity(maxMilli, resource.DecimalSI)
	unit := "effective vCPUs"
	if effectiveCPUs == 1 {
		unit = "effective vCPU"
	}
	if qty.Cmp(*maxQty) > 0 {
		boundLabel := "estimated allocatable CPU"
		if maxMilli > legacyMilli {
			boundLabel = "estimated GKE 1.37.2+ upper-bound allocatable CPU"
		}
		return fmt.Errorf("requested --cpu %s exceeds %s (%s from %d %s) for machine type %s; lower --cpu to at most %s, choose a larger --compute-type, or omit --cpu/--memory for full-node sizing", cpuReq, boundLabel, maxQty.String(), effectiveCPUs, unit, machineType, maxQty.String())
	}
	legacyQty := resource.NewMilliQuantity(legacyMilli, resource.DecimalSI)
	if qty.Cmp(*legacyQty) > 0 {
		logging.Warn("Requested --cpu %s exceeds the pre-GKE 1.37.2 tiered allocatable estimate (%s from %d %s) for %s; pods may remain Pending on clusters older than GKE 1.37.2.", cpuReq, legacyQty.String(), effectiveCPUs, unit, machineType)
	}
	return nil
}

func validateMemoryRequestBound(machineType, memReq string, memoryMb int) error {
	if memReq == "" {
		return nil
	}
	qty, err := k8s.ParseMemoryRequest(memReq)
	if err != nil {
		return err
	}
	if memoryMb <= 0 {
		return nil
	}
	legacyBytes := calculateAllocatableMemoryBytes(memoryMb)
	maxBytes := calculateMaxAllocatableMemoryBytes(memoryMb)
	maxQty := resource.NewQuantity(maxBytes, resource.BinarySI)
	if qty.Cmp(*maxQty) > 0 {
		allocDesc := formatAllocatableMemory(maxBytes)
		boundLabel := "estimated allocatable memory"
		if maxBytes > legacyBytes {
			boundLabel = "estimated GKE 1.37.2+ upper-bound allocatable memory"
		}
		return fmt.Errorf("requested --memory %s exceeds %s (%s) for machine type %s; lower --memory to at most %s, choose a larger --compute-type, or omit --cpu/--memory for full-node sizing", memReq, boundLabel, allocDesc, machineType, allocDesc)
	}
	legacyQty := resource.NewQuantity(legacyBytes, resource.BinarySI)
	if qty.Cmp(*legacyQty) > 0 {
		const defaultMaxPodsReserveMiB = 15*110 + 500 + gkeEvictionMemoryMiB
		defaultPodsBytes := max(legacyBytes, int64(memoryMb)*mibBytes-defaultMaxPodsReserveMiB*mibBytes)
		podDensityHint := "higher max-pods-per-node"
		if qty.Cmp(*resource.NewQuantity(defaultPodsBytes, resource.BinarySI)) > 0 {
			podDensityHint = "default or higher max-pods-per-node"
		}
		logging.Warn("Requested --memory %s exceeds the pre-GKE 1.37.2 tiered allocatable estimate (%s) for %s; pods may remain Pending on clusters older than GKE 1.37.2 or with %s.", memReq, formatAllocatableMemory(legacyBytes), machineType, podDensityHint)
	}
	return nil
}

func (g *GKEOrchestrator) resolveParallelContainerCount(job orchestrator.JobDefinition) int {
	mt := strings.ToLower(strings.TrimSpace(job.MachineType))
	if g.mode == orchestrator.TypeK8s || !job.UseParallelContainers || job.IsPathwaysJob || !strings.Contains(mt, "tpu7x") {
		return 1
	}
	if chips := config.AcceleratorsPerVM(mt); chips >= 2 && chips%2 == 0 {
		return 2
	}
	return 1
}

// calculateAllocatableCPUMilli mirrors modules/compute/gke-node-pool/outputs.tf
func calculateAllocatableCPUMilli(vCPUs int) int64 {
	if vCPUs <= 0 {
		return 0
	}
	// GKE CPU reservations: 60m (1st core), 10m (2nd), 10m (3rd & 4th), 2.5m/core (>4)
	var reserveMilli int64 = 60
	if vCPUs > 1 {
		reserveMilli += 10
	}
	if vCPUs > 2 {
		thirdFourth := min(vCPUs-2, 2)
		reserveMilli += int64(thirdFourth) * 5
	}
	if vCPUs > 4 {
		reserveMilli += int64(vCPUs-4) * 5 / 2 // 2.5m per core
	}
	return int64(vCPUs)*1000 - reserveMilli
}

func calculateK8sCPUResourceLimit(profile JobProfile, hasGCSFuse bool) string {
	if profile.AllocatableCPUMilli > 0 {
		return fmt.Sprintf("%dm", calculateFullNodeCPURequestFromAllocatableMilli(profile.AllocatableCPUMilli, hasGCSFuse))
	}
	if profile.CapacityCount <= 0 {
		return ""
	}
	return fmt.Sprintf("%dm", calculateFullNodeCPURequestMilli(profile.CapacityCount, hasGCSFuse))
}

func calculateFullNodeCPURequestFromAllocatableMilli(allocatable int64, hasGCSFuse bool) int64 {
	var request int64
	if allocatable > 2000 {
		// Leave headroom for 1 CPU of system DaemonSets
		request = allocatable - 1000
	} else {
		// On small nodes, take just over half to guarantee scheduling
		request = allocatable/2 + 100
	}
	if hasGCSFuse {
		request -= gcsFuseCPUMilli
	}
	return max(100, request)
}

// calculateFullNodeCPURequestMilli mirrors modules/compute/gke-job-template/main.tf
func calculateFullNodeCPURequestMilli(vCPUs int, hasGCSFuse bool) int64 {
	return calculateFullNodeCPURequestFromAllocatableMilli(calculateAllocatableCPUMilli(vCPUs), hasGCSFuse)
}
