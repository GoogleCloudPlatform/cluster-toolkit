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
	"hpc-toolkit/pkg/hardware"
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
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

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
	isRegion := !shell.IsZone(zone)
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

func (g *GKEOrchestrator) fetchMachineCapabilities(machineType, zone string) (machineTypeCap, error) {
	cap, discoveredZone, err := g.fetchMachineCapabilitiesQuiet(machineType, zone)
	if err != nil {
		return machineTypeCap{}, err
	}
	if discoveredZone != "" {
		logging.Info("Discovered machine capabilities for %s in zone %s", machineType, discoveredZone)
	}
	return cap, nil
}

func (g *GKEOrchestrator) buildMachineTypeCap(mt *compute.MachineType, machineType string) machineTypeCap {
	cap := machineTypeCap{
		GuestCpus: int(mt.GuestCpus),
		MemoryMb:  int(mt.MemoryMb),
	}
	count, accelType, isTPU := config.ResolveAcceleratorInfo(mt, machineType)
	if count > 0 {
		if isTPU {
			mapped := k8s.GenerateGKENodeSelectorLabel(machineType)
			if accelType == "" || (mapped != "" && !strings.EqualFold(mapped, machineType)) {
				accelType = mapped
			}
		}
		cap.Accelerators = append(cap.Accelerators, machineAcceleratorCap{Count: count, Type: accelType})
	}
	return cap
}

func (g *GKEOrchestrator) fetchMachineCapabilitiesQuiet(machineType, zone string) (machineTypeCap, string, error) {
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
		return machineTypeCap{}, "", err
	}

	if g.machineTypeClient == nil {
		return machineTypeCap{}, "", fmt.Errorf("failed to fetch machine capabilities for %s: machine type client is not initialized", machineType)
	}

	var lastErr error
	for _, z := range zonesToTry {
		mt, err := g.machineTypeClient.getMachineType(g.projectID, z, machineType)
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
			g.machineCapCache = make(map[string]machineTypeCap)
		}
		g.machineCapCache[cacheKey] = cap
		// Also cache for the specific zone that succeeded
		g.machineCapCache[machineType+":"+z] = cap
		g.machineCapMu.Unlock()
		return cap, z, nil
	}

	if isRegion || len(zonesToTry) > 1 {
		return machineTypeCap{}, "", fmt.Errorf("failed to fetch machine capabilities for %s across candidate zones %v: %w", machineType, zonesToTry, lastErr)
	}
	return machineTypeCap{}, "", fmt.Errorf("failed to fetch machine capabilities for %s in zone %s: %w", machineType, zone, lastErr)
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

const (
	gcsFuseCPUMilli    int64 = 250
	gcsFuseMemoryMiB   int64 = 256
	gcsFuseMemoryBytes int64 = gcsFuseMemoryMiB * k8s.MiBBytes
)

func warnFractionalCPUOptions(machineType, cpuReq, memReq string, gcsFuseEnabled bool, effectiveCPUs, memoryMb int) {
	k8s.WarnUnpairedCPUMemory(cpuReq, memReq)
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
	allocMilli := k8s.CalculateAllocatableCPUMilli(effectiveCPUs)
	allocQty := resource.NewMilliQuantity(allocMilli, resource.DecimalSI)
	headroomMilli := max(0, allocMilli-gcsFuseCPUMilli)
	headroomQty := resource.NewMilliQuantity(headroomMilli, resource.DecimalSI)
	if qty.Cmp(*headroomQty) > 0 {
		logging.Warn("--cpu %s leaves less than %dm headroom on machine type %s for the GKE GCS FUSE CSI sidecar (pre-GKE 1.37.2 tiered allocatable CPU estimate: %s); pods may stay Pending unless you lower --cpu to at most %s or add the gke-gcsfuse/cpu-request pod annotation under pod_template in a custom base.tmpl (--gke-custom-templates-path)", cpuReq, gcsFuseCPUMilli, machineType, allocQty.String(), headroomQty.String())
	}
}

const gkeEvictionMemoryMiB int64 = 100

// calculateAllocatableMemoryBytes estimates GKE allocatable memory using tiered system reservations plus 100 MiB eviction headroom.
func calculateAllocatableMemoryBytes(memoryMb int) int64 {
	if memoryMb <= 0 {
		return 0
	}
	totalBytes := int64(memoryMb) * k8s.MiBBytes
	evictionBytes := gkeEvictionMemoryMiB * k8s.MiBBytes
	if memoryMb < 1024 {
		return max(0, totalBytes-255*k8s.MiBBytes-evictionBytes)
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
		reserveBytes += (chunk * k8s.MiBBytes * tier.pct) / 100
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
	totalBytes := int64(memoryMb) * k8s.MiBBytes
	return max(legacy, totalBytes-minGKE137ReserveMiB*k8s.MiBBytes)
}

// calculateMaxAllocatableCPUMilli returns the GKE 1.37.2+ upper-bound allocatable CPU (1000m reserve cap).
func calculateMaxAllocatableCPUMilli(vCPUs int) int64 {
	if vCPUs <= 0 {
		return 0
	}
	legacy := k8s.CalculateAllocatableCPUMilli(vCPUs)
	if vCPUs <= 1 {
		return legacy
	}
	return max(legacy, int64(vCPUs)*1000-1000)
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
		logging.Warn("--memory %s on machine type %s (pre-GKE 1.37.2 tiered allocatable memory estimate %s) leaves less than %dMi for the GKE GCS FUSE CSI sidecar; pods may stay Pending unless you use a larger --compute-type or add the gke-gcsfuse/memory-request pod annotation under pod_template in a custom base.tmpl (--gke-custom-templates-path)", memReq, machineType, k8s.FormatAllocatableMemory(allocBytes), gcsFuseMemoryMiB)
		return
	}
	headroomBytes := allocBytes - gcsFuseMemoryBytes
	headroomQty := resource.NewQuantity(headroomBytes, resource.BinarySI)
	if qty.Cmp(*headroomQty) > 0 {
		logging.Warn("--memory %s leaves less than %dMi headroom on machine type %s for the GKE GCS FUSE CSI sidecar (pre-GKE 1.37.2 tiered allocatable memory estimate: %s); pods may stay Pending on clusters older than GKE 1.37.2 unless you lower --memory to at most %s or add the gke-gcsfuse/memory-request pod annotation under pod_template in a custom base.tmpl (--gke-custom-templates-path)", memReq, gcsFuseMemoryMiB, machineType, k8s.FormatAllocatableMemory(allocBytes), k8s.FormatAllocatableMemory(headroomBytes))
	}
}

func (g *GKEOrchestrator) calculatePlatformResourceLimits(opts k8s.ManifestOptions, profile k8s.JobProfile) (cpu, mem, gpu, tpu string, err error) {
	if profile.IsCPUMachine {
		machineType := opts.MachineType
		if machineType == "" {
			machineType = opts.ComputeType
		}
		vCPUs := g.getEffectiveCPUs(machineType, profile.CapacityCount)
		logging.Info("Using cached capacity for CPU machine %s during limits calculation: %d", machineType, vCPUs)
		var sidecarCPUMilli int64
		if opts.GCSFuseEnabled {
			sidecarCPUMilli = gcsFuseCPUMilli
		}
		cpuMilli := k8s.CalculateFullNodeCPURequestMilli(vCPUs, sidecarCPUMilli)
		return fmt.Sprintf("%dm", cpuMilli), "", "", "", nil
	}
	return g.calculateGCPMachineResourceLimits(opts, k8s.GenerateGKENodeSelectorLabel(opts.ComputeType))
}

func (g *GKEOrchestrator) calculateResourceLimits(opts k8s.ManifestOptions, profile k8s.JobProfile) (cpu, mem, gpu, tpu string, err error) {
	cpuLim, memLim, gpuLim, tpuLim, err := g.calculatePlatformResourceLimits(opts, profile)
	if err != nil {
		return "", "", "", "", fmt.Errorf("cluster resolution failed for %s: %w", opts.ComputeType, err)
	}
	tpuLim, err = k8s.SplitParallelTPULimit(tpuLim, opts.ParallelContainers)
	if err != nil {
		return "", "", "", "", err
	}
	return cpuLim, memLim, gpuLim, tpuLim, nil
}

func matchPoolAttachedAccelerator(np gkeJobNodePool, computeType, machineType string) (string, int, bool) {
	if isSystemPool(np) || len(np.Config.Accelerators) == 0 {
		return "", 0, false
	}
	if machineType != "" && !strings.EqualFold(np.Config.MachineType, machineType) {
		return "", 0, false
	}
	target := strings.TrimSpace(computeType)
	matchAny := target == "" || strings.EqualFold(target, np.Config.MachineType)
	for _, acc := range np.Config.Accelerators {
		accType := strings.TrimSpace(acc.AcceleratorType)
		if accType == "" || (!matchAny && !strings.EqualFold(accType, target)) {
			continue
		}
		if n, err := acc.AcceleratorCount.Int64(); err == nil && n > 0 {
			return accType, int(n), true
		}
	}
	return "", 0, false
}

func pinnedNodePools(constraints map[string]string) []string {
	raw := strings.TrimSpace(constraints[k8s.GKENodePoolLabel])
	if raw == "" {
		return nil
	}
	var pools []string
	for part := range strings.SplitSeq(raw, "|") {
		if p := strings.TrimSpace(part); p != "" {
			pools = append(pools, p)
		}
	}
	return pools
}

func matchesAnyNodePool(name string, nodePools []string) bool {
	return len(nodePools) == 0 || slices.ContainsFunc(nodePools, func(p string) bool {
		return strings.EqualFold(name, p)
	})
}

func attachedPoolMachineFilter(computeType, machineType string, nodePools []string) string {
	if len(nodePools) > 0 && strings.TrimSpace(computeType) != "" &&
		!strings.EqualFold(strings.TrimSpace(computeType), strings.TrimSpace(machineType)) {
		return ""
	}
	return machineType
}

func shouldReplacePoolAccelerator(bestCount, count int) bool {
	return bestCount == 0 || count < bestCount
}

// attachedPoolAccelerator resolves the attached accelerator type, host machine type, and compatible
// minimum per-node count from cluster node pool metadata when a job targets an attached-GPU pool
// (e.g. n1-standard-8 + nvidia-tesla-t4). When nodePools is non-empty, only those named pools are
// considered. Among matching pools, active pools (node count > 0) are preferred over zero-node pools,
// and the minimum per-node count is chosen so pods remain schedulable across all matching pools.
func (g *GKEOrchestrator) attachedPoolAccelerator(computeType, machineType string, nodePools []string) (string, string, int, bool) {
	filterMachine := attachedPoolMachineFilter(computeType, machineType, nodePools)
	var activeType, activeMachine, fallbackType, fallbackMachine string
	var activeCount, fallbackCount int
	for _, np := range g.clusterDesc.NodePools {
		if !matchesAnyNodePool(np.Name, nodePools) {
			continue
		}
		accType, count, ok := matchPoolAttachedAccelerator(np, computeType, filterMachine)
		if !ok {
			continue
		}
		if g.getNodeCount(np) > 0 {
			if shouldReplacePoolAccelerator(activeCount, count) {
				activeType, activeMachine, activeCount = accType, np.Config.MachineType, count
			}
			continue
		}
		if shouldReplacePoolAccelerator(fallbackCount, count) {
			fallbackType, fallbackMachine, fallbackCount = accType, np.Config.MachineType, count
		}
	}
	if activeCount > 0 {
		return activeType, activeMachine, activeCount, true
	}
	if fallbackCount > 0 {
		return fallbackType, fallbackMachine, fallbackCount, true
	}
	return "", "", 0, false
}

func (g *GKEOrchestrator) resolveAcceleratorLimitCount(opts k8s.ManifestOptions, mapped string) (int, string, error) {
	cap, err := g.fetchMachineCapabilities(opts.MachineType, opts.ClusterLocation)
	if err != nil {
		return 0, mapped, fmt.Errorf("failed to resolve machine type %s: %w", opts.MachineType, err)
	}
	if len(cap.Accelerators) > 0 {
		return cap.Accelerators[0].Count, mapped, nil
	}
	if attachedType, _, attachedCount, ok := g.attachedPoolAccelerator(opts.ComputeType, opts.MachineType, pinnedNodePools(opts.NodeConstraint)); ok {
		lowerMapped := strings.ToLower(mapped)
		if !strings.Contains(lowerMapped, "nvidia") && !strings.Contains(lowerMapped, "tpu") {
			mapped = attachedType
		}
		return attachedCount, mapped, nil
	}
	return 0, mapped, fmt.Errorf("failed to determine accelerator capacity for machine type %s", opts.MachineType)
}

func (g *GKEOrchestrator) calculateGCPMachineResourceLimits(opts k8s.ManifestOptions, mapped string) (cpu, mem, gpu, tpu string, err error) {
	machineName := opts.MachineType

	count, mapped, err := g.resolveAcceleratorLimitCount(opts, mapped)
	if err != nil {
		return "", "", "", "", err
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
	shorthands := hardware.GetMachineMappings().AcceleratorShorthandMap
	// Check if shorthand (key) exists in the static map
	if fullType, exists := shorthands[strings.ToLower(acceleratorType)]; exists {
		return fullType, nil
	}
	// Check if the passed value is a full machine type (value) in the static map
	for _, v := range shorthands {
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
	if mapped, isShorthand := hardware.GetMachineMappings().AcceleratorShorthandMap[strings.ToLower(computeType)]; isShorthand {
		if hardware.IsTPU(mapped) {
			return g.resolveShorthandFromCluster(computeType, mapped)
		}
		return mapped, nil
	}

	machineName, err := g.resolveMachineName(computeType)
	if err != nil {
		return g.resolveUnmatchedComputeType(computeType, hasComputeClass)
	}
	if g.napEnabled && !hardware.IsKnownAccelerator(computeType) &&
		isNAPUnsupportedMachineType(strings.ToLower(strings.TrimSpace(machineName)), hasComputeClass) &&
		!g.hasStaticNodePoolForMachineType(machineName, napProvisioning, napReservation) {
		return "", napUnsupportedMachineTypeError(computeType)
	}
	return machineName, nil
}

func isKnownGCECPUMachineSeries(lower string) bool {
	return strings.HasPrefix(lower, "custom-") || k8s.HasGCECPUPrefix(lower)
}

func (g *GKEOrchestrator) resolveUnmatchedComputeType(computeType string, hasComputeClass bool) (string, error) {
	resolved, shortErr := g.resolveShorthandFromCluster(computeType, "")
	if shortErr == nil {
		return resolved, nil
	}
	lower := strings.ToLower(strings.TrimSpace(computeType))
	napPassthrough := g.napEnabled && !hardware.IsKnownAccelerator(computeType) && strings.Contains(computeType, "-")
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
	job.Topology = strings.ToLower(strings.TrimSpace(job.Topology))
	isTPU7x := strings.Contains(strings.ToLower(job.MachineType), "tpu7x")
	if isTPU7x && job.Topology == "" {
		return false, false, fmt.Errorf("topology must be specified explicitly via --topology flag for TPU 7x machine type %s", job.MachineType)
	}

	// Validate topology shape before resolving/discovering
	if job.Topology != "" {
		if err := hardware.ValidateHardwareRequest(job.MachineType, job.Topology); err != nil {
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
// and validates their locality plus existence, topology, and static mode for TPU 7x and supported GPU workloads.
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

func (g *GKEOrchestrator) resolveMachineTypeForJob(job *orchestrator.JobDefinition) (string, error) {
	if pools := pinnedNodePools(job.NodeConstraint); len(pools) > 0 {
		if _, pinnedMT, _, ok := g.attachedPoolAccelerator(job.ComputeType, "", pools); ok && pinnedMT != "" {
			return pinnedMT, nil
		}
	}
	hasComputeClass := strings.TrimSpace(job.NodeConstraint[k8s.ComputeClassLabel]) != ""
	return g.resolveJobMachineType(job.ComputeType, job.GKENAPProvisioning, job.GKENAPReservation, hasComputeClass)
}

func (g *GKEOrchestrator) resolveHardwareRequirements(job *orchestrator.JobDefinition) (profile k8s.JobProfile, isDynamicSlicing bool, isStaticSlicing bool, err error) {
	if job.ComputeType == "" {
		return k8s.JobProfile{}, false, false, nil
	}

	machineName, err := g.resolveMachineTypeForJob(job)
	if err != nil {
		return k8s.JobProfile{}, false, false, err
	}
	job.MachineType = machineName
	if hardware.IsTPU(machineName) {
		isDynamicSlicing, isStaticSlicing, err = g.resolveGKETPUHardware(job)
		if err != nil {
			return k8s.JobProfile{}, false, false, err
		}
	} else {
		if err := g.resolveGPUPlacementPolicy(job); err != nil {
			return k8s.JobProfile{}, isDynamicSlicing, isStaticSlicing, err
		}
	}
	profile, err = g.determineIfCPUMachine(job.ComputeType, job.MachineType, job.ClusterLocation)
	if err != nil {
		return k8s.JobProfile{}, isDynamicSlicing, isStaticSlicing, err
	}
	profile.IsTPU = !profile.IsCPUMachine && hardware.IsTPU(machineName)
	if err := validateCPUJobResources(job.MachineType, job.CPURequest, job.MemoryRequest, profile); err != nil {
		return k8s.JobProfile{}, isDynamicSlicing, isStaticSlicing, err
	}
	if !profile.IsCPUMachine {
		if err := g.checkStaticAttachedGPUMachineError(job.ComputeType, job.MachineType); err != nil {
			return k8s.JobProfile{}, isDynamicSlicing, isStaticSlicing, err
		}
	}

	if err := g.validateConsumptionForStaticCluster(job); err != nil {
		return k8s.JobProfile{}, isDynamicSlicing, isStaticSlicing, err
	}

	return profile, isDynamicSlicing, isStaticSlicing, nil
}

// isSharedCoreMachineType returns true for GCE shared-core shapes (e.g., e2-micro, f1-micro)
// that expose 1 allocatable vCPU in GKE even when guestCpus is 2.
func isSharedCoreMachineType(machineType string) bool {
	trimmed := strings.TrimSpace(machineType)
	return trimmed != "" && strings.Count(trimmed, "-") <= 1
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
	if hardware.IsKnownAccelerator(computeType) {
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

func (g *GKEOrchestrator) determineIfCPUMachine(computeType, machineType, clusterLocation string) (k8s.JobProfile, error) {
	if hardware.IsKnownAccelerator(computeType) || hardware.IsKnownAccelerator(machineType) {
		return k8s.JobProfile{}, nil
	}
	if _, isAttachedAccel := g.acceleratorToMachineType[strings.ToLower(strings.TrimSpace(computeType))]; isAttachedAccel {
		return k8s.JobProfile{}, nil
	}
	if len(g.staticAttachedGPUAccelerators(machineType)) > 0 {
		return k8s.JobProfile{}, nil
	}

	cap, err := g.fetchMachineCapabilities(machineType, clusterLocation)
	if err != nil {
		return k8s.JobProfile{}, fmt.Errorf("failed to fetch machine capabilities for %s: %w", machineType, err)
	}

	if len(cap.Accelerators) > 0 {
		return k8s.JobProfile{}, nil
	}

	logging.Info("Dynamically determined %s is a CPU-only machine during manifest preparation", machineType)
	return k8s.JobProfile{
		IsCPUMachine:  true,
		CapacityCount: g.getEffectiveCPUs(machineType, cap.GuestCpus),
		MemoryMb:      cap.MemoryMb,
	}, nil
}

// validateGKETPUNumNodes rejects --num-nodes on GKE TPU jobs before any cluster access or add-on prompts.
func validateGKETPUNumNodes(job orchestrator.JobDefinition) error {
	if !job.NumNodesSpecified {
		return nil
	}
	if hardware.IsTPU(job.ComputeType) {
		return k8s.ErrTPUNumNodes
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

func (g *GKEOrchestrator) resolveShorthandFromCluster(computeType, defaultMachineType string) (string, error) {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(computeType)), "tpu-") {
		return "", fmt.Errorf("compute type %q is an accelerator label, not a shorthand", computeType)
	}
	prefix, _, _ := strings.Cut(computeType, "-")
	candidates := hardware.GetCandidatesForShorthand(prefix)
	if len(candidates) == 0 {
		return "", fmt.Errorf("compute type %q is not a known shorthand and could not be resolved", computeType)
	}

	clusterMachineTypes := g.queryAllMachineTypes()

	var inCluster []string
	for _, c := range candidates {
		if !k8s.IsCandidateCompatibleForComputeType(computeType, c) {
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
	if job.Topology == "" {
		return fmt.Errorf("could not resolve TPU topology for the provided machine type: %q", job.MachineType)
	}
	machineType := job.MachineType
	var accelsPerVM int
	cap, err := g.fetchMachineCapabilities(machineType, job.ClusterLocation)
	if err != nil {
		logging.Warn("Failed to fetch machine capacity for %s: %v. Falling back to static defaults.", machineType, err)
	} else if len(cap.Accelerators) > 0 {
		accelsPerVM = cap.Accelerators[0].Count
	} else {
		logging.Warn("Machine capabilities for %s reported no accelerators. Falling back to static defaults.", machineType)
	}
	nodes, err := hardware.CalculateAcceleratorNodes(machineType, job.Topology, accelsPerVM)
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

func requireDynamicSlicingForTwisted(topology string) error {
	if _, isTwisted := hardware.StripTwistedTopology(topology); isTwisted {
		return fmt.Errorf("twisted topology %q requires TPU 7x dynamic slicing (PROVISION_ONLY workload policy and Kueue slice AdmissionCheck)", topology)
	}
	return nil
}

func (g *GKEOrchestrator) resolveTopology(job *orchestrator.JobDefinition) (string, bool, error) {
	if g.topologyCache == nil {
		g.topologyCache = make(map[string]cachedTopology)
	}

	ns := cmp.Or(strings.TrimSpace(g.client.Namespace), corev1.NamespaceDefault)
	normTopo := strings.ToLower(strings.TrimSpace(job.Topology))
	cacheKey := job.ComputeType + ":" + normTopo + ":" + job.MachineType + ":" + ns + ":" + strings.TrimSpace(job.KueueQueueName)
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
	if err := requireDynamicSlicingForTwisted(normTopo); err != nil {
		return "", false, err
	}

	if normTopo == "" {
		topo, err := hardware.ResolveTopologyForChips(job.ComputeType, job.MachineType)
		if err == nil {
			logging.Info("Auto-resolved topology %s for shorthand %s", topo, job.ComputeType)
			job.Topology = topo
			normTopo = topo
		} else {
			if !errors.Is(err, hardware.ErrInvalidAcceleratorTypeFormat) {
				return "", false, err
			}
		}
	}

	logging.Info("Auto-discovering Topology for %s...", job.MachineType)
	accelLabel := k8s.GenerateGKENodeSelectorLabel(job.MachineType)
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
	res, err := g.selectTopology(normTopo, topologies, requestedChips)
	if err == nil {
		g.topologyCache[cacheKey] = cachedTopology{topology: res, isDynamicSlicing: false}
	}
	return res, false, err
}

func calculateChipsFromTopology(topology string) int {
	base, _ := hardware.StripTwistedTopology(topology)
	if base == "" {
		return 0
	}
	chips := 1
	for p := range strings.SplitSeq(base, "x") {
		n, err := strconv.Atoi(p)
		if err != nil || n <= 0 {
			return 0
		}
		chips *= n
	}
	return chips
}

func (g *GKEOrchestrator) selectTopology(requested string, topologies map[string]bool, requestedChips int) (string, error) {
	if len(topologies) == 0 {
		if requested != "" {
			logging.Info("Warning: No active topologies discovered from Kueue or Nodes. Fast-tracking provided topology: %s", requested)
			return requested, nil
		}
		return "", nil
	}

	if requested != "" {
		if err := g.validateRequestedTopology(requested, topologies); err != nil {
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

func (g *GKEOrchestrator) validateRequestedTopology(requested string, topologies map[string]bool) error {
	if topologies[requested] {
		logging.Info("Validated provided Topology: %s", requested)
		return nil
	}

	if g.napEnabled {
		logging.Info("NAP is enabled. Allowing requested topology %s which differs from currently discovered limits (may trigger new node pool creation).", requested)
		return nil
	}

	for t := range topologies {
		fit, err := hardware.CheckTopologyContainment(requested, t)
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
		topo := strings.ToLower(strings.TrimSpace(job.Topology))
		if topo != "" {
			if err := hardware.Validate3DTopology(topo, job.MachineType, true); err != nil {
				return "", true, err
			}
			logging.Info("Validated provided Topology (Dynamic-Slicing): %s", topo)
			return topo, true, nil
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

func (g *GKEOrchestrator) queryResourceFlavorTopologies(kc k8s.KubeClient, accelLabel string) ([]string, bool, error) {
	// ResourceFlavors store accelerator selectors under spec.nodeLabels (not metadata.labels),
	// so server-side metadata labelSelector misses standard Kueue flavors; filter client-side.
	items, err := g.client.ListResourceFlavorsCached(kc)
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
		if topo, _, _ := unstructured.NestedString(item.Object, "spec", "nodeLabels", k8s.GKETPUTopologyLabel); strings.TrimSpace(topo) != "" {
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

	kc, err := g.client.RequireKubeClient()
	if err != nil {
		return nil, fmt.Errorf("failed to initialize Kubernetes client for topology discovery: %w", err)
	}

	var discovered []string
	hasUnpinned := false
	if g.client.KueueEnabled() {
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
				if topo := strings.TrimSpace(n.GetLabels()[k8s.GKETPUTopologyLabel]); topo != "" {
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

func validateCPUJobResources(machineType, cpuReq, memReq string, profile k8s.JobProfile) error {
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
	legacyMilli := k8s.CalculateAllocatableCPUMilli(effectiveCPUs)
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
		allocDesc := k8s.FormatAllocatableMemory(maxBytes)
		boundLabel := "estimated allocatable memory"
		if maxBytes > legacyBytes {
			boundLabel = "estimated GKE 1.37.2+ upper-bound allocatable memory"
		}
		return fmt.Errorf("requested --memory %s exceeds %s (%s) for machine type %s; lower --memory to at most %s, choose a larger --compute-type, or omit --cpu/--memory for full-node sizing", memReq, boundLabel, allocDesc, machineType, allocDesc)
	}
	legacyQty := resource.NewQuantity(legacyBytes, resource.BinarySI)
	if qty.Cmp(*legacyQty) > 0 {
		const defaultMaxPodsReserveMiB = 15*110 + 500 + gkeEvictionMemoryMiB
		defaultPodsBytes := max(legacyBytes, int64(memoryMb)*k8s.MiBBytes-defaultMaxPodsReserveMiB*k8s.MiBBytes)
		podDensityHint := "higher max-pods-per-node"
		if qty.Cmp(*resource.NewQuantity(defaultPodsBytes, resource.BinarySI)) > 0 {
			podDensityHint = "default or higher max-pods-per-node"
		}
		logging.Warn("Requested --memory %s exceeds the pre-GKE 1.37.2 tiered allocatable estimate (%s) for %s; pods may remain Pending on clusters older than GKE 1.37.2 or with %s.", memReq, k8s.FormatAllocatableMemory(legacyBytes), machineType, podDensityHint)
	}
	return nil
}

func (g *GKEOrchestrator) resolveParallelContainerCount(job orchestrator.JobDefinition) int {
	mt := strings.ToLower(strings.TrimSpace(job.MachineType))
	if !job.UseParallelContainers || job.IsPathwaysJob || !strings.Contains(mt, "tpu7x") {
		return 1
	}
	if chips := hardware.AcceleratorsPerVM(mt); chips >= 2 && chips%2 == 0 {
		return 2
	}
	return 1
}
