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
	"cmp"
	"errors"
	"fmt"
	"hpc-toolkit/pkg/config"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"k8s.io/apimachinery/pkg/api/resource"
)

func allocatableMilliToWholeCPUs(milli int64) int {
	if milli <= 0 {
		return 0
	}
	return int((milli + 999) / 1000)
}

const (
	MiBBytes             int64 = 1024 * 1024
	GKEEvictionMemoryMiB int64 = 100
)

// FormatAllocatableMemory floors bytes to MiB (~GiB when >= 1 GiB) so remediation hints never exceed allocatable.
func FormatAllocatableMemory(bytes int64) string {
	if bytes < MiBBytes {
		return fmt.Sprintf("%d bytes", bytes)
	}
	mib := bytes / MiBBytes
	if mib >= 1024 {
		return fmt.Sprintf("%dMi (~%dGi)", mib, mib/1024)
	}
	return fmt.Sprintf("%dMi", mib)
}

// CalculateAllocatableMemoryBytes estimates GKE allocatable memory using tiered system reservations plus 100 MiB eviction headroom.
func CalculateAllocatableMemoryBytes(memoryMb int) int64 {
	if memoryMb <= 0 {
		return 0
	}
	totalBytes := int64(memoryMb) * MiBBytes
	evictionBytes := GKEEvictionMemoryMiB * MiBBytes
	if memoryMb < 1024 {
		return max(0, totalBytes-255*MiBBytes-evictionBytes)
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
		reserveBytes += (chunk * MiBBytes * tier.pct) / 100
		remaining -= chunk
	}
	return max(0, totalBytes-reserveBytes-evictionBytes)
}

// CalculateMaxAllocatableMemoryBytes returns the GKE 1.37.2+ upper-bound allocatable memory.
func CalculateMaxAllocatableMemoryBytes(memoryMb int) int64 {
	legacy := CalculateAllocatableMemoryBytes(memoryMb)
	if memoryMb < 1024 {
		return legacy
	}
	// Min GKE 1.37.2+ reserve: 15Mi*8 (min max-pods) + 500Mi (COS) + 100Mi eviction.
	const minGKE137ReserveMiB = 15*8 + 500 + GKEEvictionMemoryMiB
	totalBytes := int64(memoryMb) * MiBBytes
	return max(legacy, totalBytes-minGKE137ReserveMiB*MiBBytes)
}

// CalculateMaxAllocatableCPUMilli returns the GKE 1.37.2+ upper-bound allocatable CPU (1000m reserve cap).
func CalculateMaxAllocatableCPUMilli(vCPUs int) int64 {
	if vCPUs <= 0 {
		return 0
	}
	legacy := CalculateAllocatableCPUMilli(vCPUs)
	if vCPUs <= 1 {
		return legacy
	}
	return max(legacy, int64(vCPUs)*1000-1000)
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
	qty, err := ParseCPURequest(cpuReq)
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
	qty, err := ParseMemoryRequest(memReq)
	if err != nil {
		return err
	}
	if memMiB <= 0 {
		return nil
	}
	allocBytes := int64(memMiB) * MiBBytes
	allocQty := resource.NewQuantity(allocBytes, resource.BinarySI)
	if qty.Cmp(*allocQty) > 0 {
		allocDesc := FormatAllocatableMemory(allocBytes)
		return fmt.Errorf("requested --memory %s exceeds node allocatable memory (%s) for %s; lower --memory to at most %s, choose a larger --compute-type, or omit --cpu/--memory for full-node sizing", memReq, allocDesc, target, allocDesc)
	}
	return nil
}

// CalculateAllocatableCPUMilli mirrors modules/compute/gke-node-pool/outputs.tf
func CalculateAllocatableCPUMilli(vCPUs int) int64 {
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

func calculateK8sCPUResourceLimit(profile JobProfile) string {
	if profile.AllocatableCPUMilli > 0 {
		return fmt.Sprintf("%dm", calculateFullNodeCPURequestFromAllocatableMilli(profile.AllocatableCPUMilli, 0))
	}
	if profile.CapacityCount <= 0 {
		return ""
	}
	return fmt.Sprintf("%dm", CalculateFullNodeCPURequestMilli(profile.CapacityCount, 0))
}

func calculateFullNodeCPURequestFromAllocatableMilli(allocatable, sidecarCPUMilli int64) int64 {
	var request int64
	if allocatable > 2000 {
		// Leave headroom for 1 CPU of system DaemonSets
		request = allocatable - 1000
	} else {
		// On small nodes, take just over half to guarantee scheduling
		request = allocatable/2 + 100
	}
	request -= sidecarCPUMilli
	return max(100, request)
}

// CalculateFullNodeCPURequestMilli mirrors modules/compute/gke-job-template/main.tf
func CalculateFullNodeCPURequestMilli(vCPUs int, sidecarCPUMilli int64) int64 {
	return calculateFullNodeCPURequestFromAllocatableMilli(CalculateAllocatableCPUMilli(vCPUs), sidecarCPUMilli)
}

func (c *Client) resolveK8sGKECPUPinMachine(job orchestrator.JobDefinition, profile JobProfile) string {
	if c.labelScheme() != SchemeGKE || !profile.IsCPUMachine || (job.CPURequest == "" && job.MemoryRequest == "") {
		return ""
	}
	if profile.K8sPool != nil {
		return strings.TrimSpace(profile.K8sPool.InstanceTypeLabel)
	}
	return strings.TrimSpace(job.MachineType)
}

func (c *Client) hasK8sGPUTarget(computeType, machineType string, profile JobProfile) bool {
	if profile.K8sPool != nil {
		return profile.K8sPool.IsGPU
	}
	if strings.TrimSpace(profile.GPUResourceName) != "" {
		return true
	}
	if pool, ok := c.findK8sPoolForRequest(computeType, machineType); ok {
		return pool.IsGPU
	}
	if profile.CapacityCount > 0 {
		return true
	}
	target := cmp.Or(strings.TrimSpace(machineType), strings.TrimSpace(computeType))
	if target == "" {
		return false
	}
	_, isGPU, _ := inferFallbackGPUCount(target)
	return isGPU
}

func k8sGPUTolerations(gpuResourceName string) []corev1.Toleration {
	res := normalizeGPUResourceOrKeep(gpuResourceName)
	if res == "" {
		return nil
	}
	tolerations := []corev1.Toleration{
		{
			Key:      res,
			Operator: corev1.TolerationOpExists,
			Effect:   corev1.TaintEffectNoSchedule,
		},
	}
	// NVIDIA GPU Operator and cluster admins commonly taint MIG and time-sliced GPU nodes
	// with nvidia.com/gpu:NoSchedule rather than the per-profile resource key.
	if strings.HasPrefix(res, "nvidia.com/") && res != "nvidia.com/gpu" {
		tolerations = append(tolerations, corev1.Toleration{
			Key:      "nvidia.com/gpu",
			Operator: corev1.TolerationOpExists,
			Effect:   corev1.TaintEffectNoSchedule,
		})
	}
	return tolerations
}

const customTemplatesExtractHint = "--gke-custom-templates-path (extract defaults with 'gcluster job gke-template-extract --output-dir=<dir>')"

func validateK8sPoolGPUs(pool PoolCapacity) (int, error) {
	if pool.GPUsPerNode <= 0 {
		return 0, fmt.Errorf("matched GPU pool %q reports 0 allocatable GPUs per node", cmp.Or(pool.MachineType, pool.GPUType))
	}
	return pool.GPUsPerNode, nil
}

func normalizeGPUResourceOrKeep(raw string) string {
	res := strings.TrimSpace(raw)
	if res == "" {
		return ""
	}
	if norm, ok := normalizeGPUResourceName(res); ok {
		return norm
	}
	return res
}

func (c *Client) resolveGPUResourceName(computeType, machineType string, profile JobProfile) string {
	if res := normalizeGPUResourceOrKeep(profile.GPUResourceName); res != "" {
		return res
	}
	if profile.K8sPool != nil {
		if res := normalizeGPUResourceOrKeep(profile.K8sPool.GPUResourceName); res != "" {
			return res
		}
	}
	if mt, ok := normalizeGPUResourceName(machineType); ok {
		return mt
	}
	if ct, ok := normalizeGPUResourceName(computeType); ok {
		return ct
	}
	if pool, ok := c.findK8sPoolForRequest(computeType, machineType); ok {
		if res := normalizeGPUResourceOrKeep(pool.GPUResourceName); res != "" {
			return res
		}
	}
	return "nvidia.com/gpu"
}

func (c *Client) calculateK8sMachineResourceLimits(opts ManifestOptions, profile JobProfile) (cpu, mem, gpu, tpu string, err error) {
	if profile.CapacityCount > 0 {
		if profile.IsTPU {
			return "", "", "", strconv.Itoa(profile.CapacityCount), nil
		}
		return "", "", strconv.Itoa(profile.CapacityCount), "", nil
	}
	if profile.K8sPool != nil {
		return limitsFromK8sPool(*profile.K8sPool)
	}
	if pool, ok := c.findK8sPoolForRequest(opts.ComputeType, opts.MachineType); ok {
		return limitsFromK8sPool(pool)
	}
	machineName := cmp.Or(strings.TrimSpace(opts.MachineType), strings.TrimSpace(opts.ComputeType))
	return "", "", "", "", fmt.Errorf("failed to determine accelerator capacity for machine type %s", machineName)
}

func limitsFromK8sPool(pool PoolCapacity) (cpu, mem, gpu, tpu string, err error) {
	if pool.IsTPU {
		chips := pool.TPUsPerNode
		if chips <= 0 {
			chips = resolveFallbackTPUChips(pool.MachineType)
		}
		return "", "", "", strconv.Itoa(chips), nil
	}
	if pool.IsGPU {
		gpus, err := validateK8sPoolGPUs(pool)
		if err != nil {
			return "", "", "", "", err
		}
		return "", "", strconv.Itoa(gpus), "", nil
	}
	return "", "", "", "", fmt.Errorf("pool %q has no accelerator capacity", pool.MachineType)
}

func selectBestK8sPool(candidates []PoolCapacity) (PoolCapacity, bool) {
	top := topPreferredPools(candidates)
	if len(top) == 0 {
		return PoolCapacity{}, false
	}
	return top[0], true
}

// k8sPoolIdentityKey distinguishes pools by hardware class plus GPU device-plugin resource name (e.g. MIG profiles).
func k8sPoolIdentityKey(pool PoolCapacity) string {
	key := k8sPoolHardwareClassKey(pool)
	if pool.IsGPU {
		key += ":" + strings.ToLower(strings.TrimSpace(pool.GPUResourceName))
	}
	return key
}

// k8sPoolHardwareClassKey identifies hardware without the device-plugin resource name, which a restarting node
// may not advertise yet.
func k8sPoolHardwareClassKey(p PoolCapacity) string {
	mt := strings.ToLower(strings.TrimSpace(p.MachineType))
	switch {
	case p.IsTPU:
		return "tpu:" + mt + ":" + strings.ToLower(strings.TrimSpace(p.TPUType))
	case p.IsGPU:
		return "gpu:" + mt + ":" + strings.ToLower(strings.TrimSpace(p.GPUType))
	}
	return "cpu:" + mt
}

func k8sPoolDisplayLabel(pool PoolCapacity) string {
	if pool.IsTPU {
		base := cmp.Or(strings.TrimSpace(pool.MachineType), strings.TrimSpace(pool.TPUType), "tpu")
		if pool.TPUType != "" && !strings.EqualFold(pool.TPUType, base) {
			return fmt.Sprintf("%s (%s)", base, pool.TPUType)
		}
		return base
	}
	if pool.IsGPU {
		base := cmp.Or(strings.TrimSpace(pool.MachineType), strings.TrimSpace(pool.GPUType), strings.TrimSpace(pool.GPUResourceName), "gpu")
		var details []string
		if gt := strings.TrimSpace(pool.GPUType); gt != "" && !strings.EqualFold(gt, base) {
			details = append(details, gt)
		}
		if res := strings.TrimSpace(pool.GPUResourceName); res != "" && !strings.EqualFold(res, base) && !strings.EqualFold(res, pool.GPUType) && !strings.EqualFold(res, "nvidia.com/gpu") {
			details = append(details, res)
		}
		if len(details) > 0 {
			return fmt.Sprintf("%s (%s)", base, strings.Join(details, ", "))
		}
		return base
	}
	return cmp.Or(strings.TrimSpace(pool.MachineType), "cpu (unlabeled)")
}

func distinctK8sPools(pools []PoolCapacity) ([]PoolCapacity, []string) {
	seen := make(map[string]struct{}, len(pools))
	var distinct []PoolCapacity
	var labels []string
	for _, p := range pools {
		key := k8sPoolIdentityKey(p)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		distinct = append(distinct, p)
		labels = append(labels, k8sPoolDisplayLabel(p))
	}
	slices.Sort(labels)
	return distinct, labels
}

func (c *Client) findK8sPoolForRequest(computeType, machineType string) (PoolCapacity, bool) {
	if c.Inventory == nil || len(c.Inventory.PoolNames) == 0 {
		return PoolCapacity{}, false
	}
	ct := strings.TrimSpace(computeType)
	mt := strings.TrimSpace(machineType)
	if ct != "" {
		if pool, ok := c.findK8sGPUPoolByQuery(ct); ok {
			return pool, true
		}
	}
	if mt != "" {
		if pool, ok := c.findK8sPoolByToken(mt, c.requestedK8sTPUType(ct), true); ok {
			return pool, true
		}
	}
	if ct != "" && ct != mt {
		return c.findK8sPoolByToken(ct, "", false)
	}
	return PoolCapacity{}, false
}

func (c *Client) findK8sPoolByToken(token, wantTPUType string, tryGPU bool) (PoolCapacity, bool) {
	if pool, ok := c.findK8sPoolByMachineType(token, wantTPUType); ok {
		return pool, true
	}
	if tryGPU {
		if pool, ok := c.findK8sGPUPoolByQuery(token); ok {
			return pool, true
		}
	}
	if defaultTPUHardwareResolver.IsTPUMachine(token) {
		return c.findK8sTPUPoolForMachineType(token)
	}
	return c.findK8sTPUPoolByCustomType(token)
}

// findK8sTPUPoolByCustomType matches non-GCE TPU types (e.g. "custom-tpu", "tpu-custom-a") discovered from node labels by exact
// pool TPUType, so auto-discovered custom TPU pools resolve back to themselves instead of a BestEffort CPU job.
func (c *Client) findK8sTPUPoolByCustomType(tpuType string) (PoolCapacity, bool) {
	var matches []PoolCapacity
	for _, name := range c.Inventory.PoolNames {
		pool := c.Inventory.Pools[name]
		if pool.IsTPU && pool.TPUType != "" && strings.EqualFold(strings.TrimSpace(pool.TPUType), tpuType) {
			matches = append(matches, pool)
		}
	}
	return selectBestK8sPool(matches)
}

// findK8sPoolByMachineType matches pools by machine type; a non-empty wantTPUType restricts matches to TPU pools of
// that type, so pools sharing a generic host label (e.g. "bm-host") across TPU generations stay distinguishable.
func (c *Client) findK8sPoolByMachineType(machineType, wantTPUType string) (PoolCapacity, bool) {
	var matches []PoolCapacity
	for _, name := range c.Inventory.PoolNames {
		pool := c.Inventory.Pools[name]
		if strings.EqualFold(pool.MachineType, machineType) && k8sPoolMatchesTPUType(pool, wantTPUType) {
			matches = append(matches, pool)
		}
	}
	return selectBestK8sPool(matches)
}

func gpuPoolMatchesQuery(name string, pool PoolCapacity, query string) bool {
	for _, candidate := range []string{
		pool.GPUType,
		pool.GPUResourceName,
		pool.GPUProductLabel,
		pool.GKEAcceleratorLabel,
		name,
	} {
		if candidate != "" && strings.EqualFold(candidate, query) {
			return true
		}
	}
	return false
}

func (c *Client) matchingK8sGPUPoolsByQuery(query string) []PoolCapacity {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil
	}
	var matches []PoolCapacity
	for _, name := range c.Inventory.PoolNames {
		pool := c.Inventory.Pools[name]
		if !pool.IsGPU {
			continue
		}
		if gpuPoolMatchesQuery(name, pool, query) {
			matches = append(matches, pool)
		}
	}
	return matches
}

func (c *Client) findK8sGPUPoolByQuery(query string) (PoolCapacity, bool) {
	return selectBestK8sPool(c.matchingK8sGPUPoolsByQuery(query))
}

func (c *Client) checkAmbiguousK8sPoolQuery(computeType, machineType string) error {
	if c.Inventory == nil {
		return nil
	}
	q := strings.TrimSpace(computeType)
	if q != "" {
		gpuMatches := c.matchingK8sGPUPoolsByQuery(q)
		if len(gpuMatches) > 0 {
			distinct, labels := distinctK8sPools(topPreferredPools(gpuMatches))
			if len(distinct) > 1 {
				return fmt.Errorf("--compute-type is required; %q matches multiple GPU pools, discovered: %s", q, strings.Join(labels, ", "))
			}
			return nil
		}
	}
	mt := strings.TrimSpace(machineType)
	if mt == "" {
		return nil
	}
	wantTPUType := c.requestedK8sTPUType(q)
	var mtMatches []PoolCapacity
	for _, name := range c.Inventory.PoolNames {
		pool := c.Inventory.Pools[name]
		if strings.EqualFold(pool.MachineType, mt) && k8sPoolMatchesTPUType(pool, wantTPUType) {
			mtMatches = append(mtMatches, pool)
		}
	}
	distinct, labels := distinctK8sPools(topPreferredPools(mtMatches))
	if len(distinct) > 1 {
		return fmt.Errorf("--compute-type is required; %q matches multiple pools, discovered: %s", cmp.Or(q, mt), strings.Join(labels, ", "))
	}
	return nil
}

// requestedK8sTPUType returns the TPU type named by --compute-type (GCE TPU names/shorthands, or a custom TPU type
// observed on a pool), or "" when the request does not identify a TPU type.
func (c *Client) requestedK8sTPUType(computeType string) string {
	ct := strings.TrimSpace(computeType)
	if ct == "" {
		return ""
	}
	if defaultTPUHardwareResolver.IsTPUMachine(ct) {
		return defaultTPUHardwareResolver.NormalizeTPUType(ct)
	}
	if pool, ok := c.findK8sTPUPoolByCustomType(ct); ok {
		return pool.TPUType
	}
	return ""
}

func k8sPoolMatchesTPUType(pool PoolCapacity, wantTPUType string) bool {
	if wantTPUType == "" {
		return true
	}
	if !pool.IsTPU {
		return false
	}
	have := strings.TrimSpace(pool.TPUType)
	return have == "" || strings.EqualFold(have, wantTPUType)
}

func (c *Client) findK8sTPUPoolForMachineType(machineType string) (PoolCapacity, bool) {
	wantType := defaultTPUHardwareResolver.NormalizeTPUType(machineType)
	wantChips, _ := parseStrictChipSuffix(machineType)
	var matches []PoolCapacity
	for _, name := range c.Inventory.PoolNames {
		pool := c.Inventory.Pools[name]
		if !pool.IsTPU || wantType == "" || !strings.EqualFold(pool.TPUType, wantType) {
			continue
		}
		if wantChips > 0 && pool.TPUsPerNode > 0 && pool.TPUsPerNode != wantChips {
			continue
		}
		matches = append(matches, pool)
	}
	return selectBestK8sPool(matches)
}

func (c *Client) isUnmatchedK8sTPU(computeType, machineType string) bool {
	if defaultTPUHardwareResolver.IsTPUMachine(machineType) || defaultTPUHardwareResolver.IsTPUMachine(computeType) {
		return true
	}
	return c.labelScheme() == SchemeTPUSlice && (isTPUSliceFamilyName(machineType) || isTPUSliceFamilyName(computeType))
}

func (c *Client) isK8sTPURequest(computeType, machineType string) bool {
	if pool, ok := c.findK8sPoolForRequest(computeType, machineType); ok {
		return pool.IsTPU
	}
	return c.isUnmatchedK8sTPU(computeType, machineType)
}

func (c *Client) isK8sResolvedTPU(computeType, machineType string, nodeConstraint map[string]string, matchedPool PoolCapacity, hasPool bool) bool {
	if hasPool {
		return matchedPool.IsTPU
	}
	if hasSliceNameConstraintKey(nodeConstraint) {
		return true
	}
	return c.isUnmatchedK8sTPU(computeType, machineType)
}

func (c *Client) resolveK8sHardwareRequirements(job *orchestrator.JobDefinition) (JobProfile, error) {
	if err := validateSliceNameConstraintNotEmpty(job.NodeConstraint); err != nil {
		return JobProfile{}, err
	}
	unlabeledCPU, err := c.resolveK8sComputeType(job)
	if err != nil {
		return JobProfile{}, err
	}
	if unlabeledCPU {
		return c.buildUnlabeledCPUProfile(job)
	}

	job.MachineType = c.resolveK8sMachineType(job.ComputeType, job.NodeConstraint)
	if err := c.checkAmbiguousK8sPoolQuery(job.ComputeType, job.MachineType); err != nil {
		return JobProfile{}, err
	}
	matchedPool, hasPool := c.findK8sPoolForRequest(job.ComputeType, job.MachineType)
	isTPU := c.isK8sResolvedTPU(job.ComputeType, job.MachineType, job.NodeConstraint, matchedPool, hasPool)
	if isTPU {
		if job.NumNodesSpecified {
			return JobProfile{}, ErrTPUNumNodes
		}
		if err := c.resolveK8sTPURequirements(job, matchedPool, hasPool); err != nil {
			return JobProfile{}, err
		}
	} else if job.Topology != "" {
		return JobProfile{}, fmt.Errorf("topology is not allowed for GPU and CPU jobs")
	}

	return c.buildK8sJobProfile(job, matchedPool, hasPool, isTPU)
}

func (c *Client) buildUnlabeledCPUProfile(job *orchestrator.JobDefinition) (JobProfile, error) {
	if job.Topology != "" {
		return JobProfile{}, fmt.Errorf("topology is not allowed for GPU and CPU jobs")
	}
	if job.NodesPerSlice <= 0 {
		job.NodesPerSlice = 1
	}
	var cp PoolCapacity
	if c.Inventory != nil && c.Inventory.CPUPoolCap != nil {
		cp = *c.Inventory.CPUPoolCap
	} else if c.Inventory != nil {
		if best, ok := selectBestK8sPool(c.candidateAutoDiscoverPools()); ok {
			cp = best
		}
	}
	return JobProfile{
		IsCPUMachine:        true,
		CapacityCount:       allocatableMilliToWholeCPUs(cp.AllocatableCPUMilli),
		AllocatableCPUMilli: cp.AllocatableCPUMilli,
		K8sPool:             &cp,
	}, nil
}

func (c *Client) resolveK8sComputeType(job *orchestrator.JobDefinition) (unlabeledCPU bool, err error) {
	if strings.TrimSpace(job.ComputeType) != "" {
		return false, nil
	}
	if c.Inventory != nil && c.Inventory.ExplicitMode {
		return false, fmt.Errorf("--compute-type is required because listing cluster nodes was denied (403 Forbidden; explicit mode)")
	}
	ct, source, unlabeled, err := c.discoverK8sDefaultComputeType(job.NodeConstraint)
	if err != nil {
		return false, err
	}
	if unlabeled {
		logging.Info("Auto-discovered unlabeled Kubernetes CPU worker pool.")
		return true, nil
	}
	job.ComputeType = ct
	logging.Info("Auto-discovered compute type %q from %s.", ct, source)
	return false, nil
}

func (c *Client) candidateAutoDiscoverPools() []PoolCapacity {
	var workers, nonCtrl, all []PoolCapacity
	for _, name := range c.Inventory.PoolNames {
		pool := c.Inventory.Pools[name]
		all = append(all, pool)
		if !pool.IsControlPlane {
			nonCtrl = append(nonCtrl, pool)
			if !pool.IsSystemPool {
				workers = append(workers, pool)
			}
		}
	}
	candidates := all
	if len(workers) > 0 {
		candidates = workers
	} else if len(nonCtrl) > 0 {
		candidates = nonCtrl
	}
	return filterUsableAutoDiscoverPools(candidates)
}

// filterUsableAutoDiscoverPools drops an accelerator pool reporting 0 allocatable devices only when a usable pool
// with the same hardware identity exists, so a restarting device plugin never hides a distinct hardware class.
func filterUsableAutoDiscoverPools(pools []PoolCapacity) []PoolCapacity {
	usableClasses := make(map[string]struct{}, len(pools))
	for _, p := range pools {
		if p.hasUsableCapacity() {
			usableClasses[k8sPoolHardwareClassKey(p)] = struct{}{}
		}
	}
	var kept []PoolCapacity
	for _, p := range pools {
		if _, shadowed := usableClasses[k8sPoolHardwareClassKey(p)]; shadowed && !p.hasUsableCapacity() {
			continue
		}
		kept = append(kept, p)
	}
	return kept
}

func k8sPoolComputeTarget(pool PoolCapacity) (computeType, source string, unlabeledCPU bool) {
	if pool.IsTPU {
		return cmp.Or(strings.TrimSpace(pool.TPUType), strings.TrimSpace(pool.MachineType)), "Kubernetes TPU inventory", false
	}
	if pool.IsGPU {
		return cmp.Or(strings.TrimSpace(pool.MachineType), strings.TrimSpace(pool.GPUType), strings.TrimSpace(pool.GPUResourceName)), "Kubernetes GPU inventory", false
	}
	if mt := strings.TrimSpace(pool.MachineType); mt != "" {
		return mt, "Kubernetes CPU inventory", false
	}
	return "", "Kubernetes CPU inventory", true
}

func (c *Client) discoverK8sDefaultComputeType(nodeConstraint map[string]string) (computeType, source string, unlabeledCPU bool, err error) {
	if slices, err := c.findTargetSlices(nodeConstraint); err == nil && len(slices) > 0 {
		for _, s := range slices {
			if ct := cmp.Or(strings.TrimSpace(s.MachineType), strings.TrimSpace(s.TPUType)); ct != "" {
				return ct, fmt.Sprintf("TPU slice %q", s.Name), false, nil
			}
		}
	}
	if c.Inventory == nil {
		return "", "", false, fmt.Errorf("--compute-type is required: no schedulable worker nodes were discovered in Kubernetes inventory")
	}
	distinct, labels := distinctK8sPools(c.candidateAutoDiscoverPools())
	if len(distinct) > 1 {
		return "", "", false, fmt.Errorf("--compute-type is required; discovered: %s", strings.Join(labels, ", "))
	}
	if len(distinct) == 1 {
		ct, src, unlabeled := k8sPoolComputeTarget(distinct[0])
		if unlabeled || ct != "" {
			return ct, src, unlabeled, nil
		}
	}
	return c.discoverK8sDefaultFromSummary()
}

func (c *Client) discoverK8sDefaultFromSummary() (computeType, source string, unlabeledCPU bool, err error) {
	tpuCT := ""
	if c.Inventory.TPU != nil {
		tpuCT = cmp.Or(strings.TrimSpace(c.Inventory.TPU.TPUType), strings.TrimSpace(c.Inventory.TPU.MachineType))
	}
	hasCPU := c.Inventory.CPUPoolCap != nil
	if tpuCT != "" && hasCPU {
		cpuLabel := cmp.Or(strings.TrimSpace(c.Inventory.CPUPoolCap.MachineType), "cpu (unlabeled)")
		discovered := []string{tpuCT, cpuLabel}
		slices.Sort(discovered)
		return "", "", false, fmt.Errorf("--compute-type is required; discovered: %s", strings.Join(discovered, ", "))
	}
	if tpuCT != "" {
		return tpuCT, "Kubernetes TPU inventory", false, nil
	}
	if hasCPU {
		if mt := strings.TrimSpace(c.Inventory.CPUPoolCap.MachineType); mt != "" {
			return mt, "Kubernetes CPU inventory", false, nil
		}
		return "", "Kubernetes CPU inventory", true, nil
	}
	return "", "", false, fmt.Errorf("--compute-type is required: no schedulable worker nodes were discovered in Kubernetes inventory")
}

func (c *Client) preferK8sPoolMachineType(computeType, candidate string) string {
	if pool, found := c.findK8sPoolForRequest(computeType, candidate); found && pool.MachineType != "" {
		return pool.MachineType
	}
	return candidate
}

func (c *Client) resolveK8sTPUShorthandFromPools(computeType, defaultCandidate string) string {
	if pool, found := c.findK8sPoolForRequest("", defaultCandidate); found && pool.MachineType != "" {
		return pool.MachineType
	}
	if c.Inventory == nil {
		return defaultCandidate
	}
	wantType := defaultTPUHardwareResolver.NormalizeTPUType(defaultCandidate)
	normalizedShorthand := normalizeTPUShorthandForTopology(computeType)
	var matches []PoolCapacity
	for _, name := range c.Inventory.PoolNames {
		pool := c.Inventory.Pools[name]
		if !pool.IsTPU || pool.MachineType == "" || (wantType != "" && !strings.EqualFold(pool.TPUType, wantType)) {
			continue
		}
		if IsCandidateCompatibleForComputeType(normalizedShorthand, pool.MachineType) {
			matches = append(matches, pool)
		}
	}
	if best, ok := selectBestK8sPool(matches); ok {
		return best.MachineType
	}
	if candidate := c.resolveTPUShorthandFromInventoryTPU(wantType, normalizedShorthand); candidate != "" {
		return candidate
	}
	return defaultCandidate
}

func (c *Client) resolveTPUShorthandFromInventoryTPU(wantType, normalizedShorthand string) string {
	if c.Inventory == nil || len(c.Inventory.PoolNames) > 0 || c.Inventory.TPU == nil {
		return ""
	}
	invTPU := c.Inventory.TPU
	if wantType != "" && !strings.EqualFold(invTPU.TPUType, wantType) {
		return ""
	}
	candidate := strings.TrimSpace(invTPU.MachineType)
	if candidate == "" && invTPU.ChipsPerNode > 0 {
		candidate = defaultTPUHardwareResolver.InferTPUMachine(invTPU.TPUType, "", invTPU.ChipsPerNode)
	}
	if candidate != "" && IsCandidateCompatibleForComputeType(normalizedShorthand, candidate) {
		return candidate
	}
	return ""
}

func (c *Client) resolveK8sMachineType(computeType string, nodeConstraint map[string]string) string {
	trimmed := strings.TrimSpace(computeType)
	lower := strings.ToLower(trimmed)
	if norm, ok := normalizeGPUResourceName(trimmed); ok {
		return c.preferK8sPoolMachineType(norm, norm)
	}
	if mapped, ok := config.GetMachineMappings().AcceleratorShorthandMap[lower]; ok {
		if defaultTPUHardwareResolver.IsTPUMachine(mapped) {
			if fromSlice := c.resolveShorthandFromNamedSlices(lower, nodeConstraint); fromSlice != "" {
				return fromSlice
			}
			return c.resolveK8sTPUShorthandFromPools(lower, mapped)
		}
		return c.preferK8sPoolMachineType(trimmed, mapped)
	}
	if resolved := c.resolveK8sFamilyShorthand(trimmed, lower, nodeConstraint); resolved != "" {
		return resolved
	}
	return c.preferK8sPoolMachineType(trimmed, trimmed)
}

func (c *Client) resolveK8sFamilyShorthand(computeType, lower string, nodeConstraint map[string]string) string {
	fam, _, isChip, isFam := parseGCETPUChipShorthand(lower)
	if !isFam {
		return ""
	}
	if fromSlice := c.resolveMachineFromNamedSlices(lower, fam.canonical, nodeConstraint, isChip); fromSlice != "" {
		return fromSlice
	}
	chipsHint := 0
	if !isChip && c.Inventory != nil && c.Inventory.TPU != nil {
		if c.Inventory.TPU.TPUType == "" || strings.EqualFold(c.Inventory.TPU.TPUType, fam.canonical) {
			chipsHint = c.Inventory.TPU.ChipsPerNode
		}
	}
	if inferred := defaultTPUHardwareResolver.InferTPUMachine("", computeType, chipsHint); defaultTPUHardwareResolver.IsTPUMachine(inferred) {
		return c.resolveK8sTPUShorthandFromPools(lower, inferred)
	}
	return ""
}

func (c *Client) resolveK8sTPURequirements(job *orchestrator.JobDefinition, matchedPool PoolCapacity, hasPool bool) error {
	if err := c.validateDynamicTPUSliceWorkloadName(*job, true); err != nil {
		return err
	}
	if done, err := c.resolveAndValidateTPUSlices(job); err != nil || done {
		return err
	}
	if job.Topology == "" {
		topo, err := c.resolveK8sTPUTopology(job)
		if err != nil {
			return err
		}
		job.Topology = topo
	}
	if err := validateK8sTPUTopology(job.MachineType, job.Topology); err != nil {
		return err
	}
	chipsPerNode := c.resolveK8sTPUChipsPerNode(job.MachineType, matchedPool, hasPool, c.resolveTargetSliceChips(job.NodeConstraint))
	return calculateK8sTPUNodesPerSlice(job, chipsPerNode)
}

func (c *Client) buildK8sJobProfile(job *orchestrator.JobDefinition, matchedPool PoolCapacity, hasPool, isTPU bool) (JobProfile, error) {
	var poolPtr *PoolCapacity
	if hasPool {
		poolCopy := matchedPool
		poolPtr = &poolCopy
	}
	if isTPU {
		chips := c.resolveK8sTPUChipsPerNode(job.MachineType, matchedPool, hasPool, c.resolveTargetSliceChips(job.NodeConstraint))
		return JobProfile{
			IsCPUMachine:  false,
			IsTPU:         true,
			CapacityCount: chips,
			K8sPool:       poolPtr,
		}, nil
	}
	if job.NodesPerSlice <= 0 {
		job.NodesPerSlice = 1
	}
	if hasPool {
		if matchedPool.IsGPU {
			gpus, err := validateK8sPoolGPUs(matchedPool)
			if err != nil {
				return JobProfile{}, err
			}
			return JobProfile{
				IsCPUMachine:    false,
				CapacityCount:   gpus,
				GPUResourceName: matchedPool.GPUResourceName,
				K8sPool:         poolPtr,
			}, nil
		}
		return JobProfile{
			IsCPUMachine:        true,
			CapacityCount:       allocatableMilliToWholeCPUs(matchedPool.AllocatableCPUMilli),
			AllocatableCPUMilli: matchedPool.AllocatableCPUMilli,
			K8sPool:             poolPtr,
		}, nil
	}
	return c.buildK8sFallbackJobProfile(job.ComputeType, job.MachineType), nil
}

func (c *Client) buildK8sFallbackJobProfile(computeType, machineType string) JobProfile {
	gpuKey := ""
	if norm, ok := normalizeGPUResourceName(machineType); ok {
		gpuKey = norm
	} else if norm, ok := normalizeGPUResourceName(computeType); ok {
		gpuKey = norm
	}
	target := cmp.Or(strings.TrimSpace(machineType), strings.TrimSpace(computeType))
	if count, isGPU, defaulted := inferFallbackGPUCount(target); isGPU {
		if defaulted {
			c.warnDefaultedGPUCount(target, gpuKey)
		}
		return JobProfile{
			IsCPUMachine:    false,
			CapacityCount:   count,
			GPUResourceName: gpuKey,
		}
	}
	vCPUs := inferFallbackGCECPUCount(target)
	if vCPUs == 0 && target != "" {
		logging.Warn("Unable to infer vCPU count for machine type %q without cluster node inventory; pod will omit CPU requests/limits (BestEffort QoS), which ResourceQuota or Kueue may reject.", target)
	}
	return JobProfile{
		IsCPUMachine:  true,
		CapacityCount: vCPUs,
	}
}

func (c *Client) warnDefaultedGPUCount(target, gpuKey string) {
	effectiveRes := cmp.Or(strings.TrimSpace(gpuKey), "nvidia.com/gpu")
	if c.Inventory != nil && c.Inventory.ExplicitMode {
		logging.Warn("Unable to infer GPU count for %q without cluster node inventory (explicit mode); requesting 1 %s per pod. Grant read access to cluster nodes or customize resource requests/limits with %s.", target, effectiveRes, customTemplatesExtractHint)
		return
	}
	if c.Inventory.hasGPUPools() {
		logging.Warn("No matching GPU pool found for %q in cluster node inventory; requesting 1 %s per pod. Specify a discovered GPU pool/product with --compute-type or customize resource requests/limits with %s.", target, effectiveRes, customTemplatesExtractHint)
		return
	}
	logging.Warn("No GPU pools were discovered in cluster node inventory for %q; requesting 1 %s per pod. Customize resource requests/limits with %s.", target, effectiveRes, customTemplatesExtractHint)
}

// GenerateGKENodeSelectorLabel maps a GCE machine type or shorthand to its GKE accelerator node-selector label,
// returning acceleratorType unchanged when no mapping applies.
func GenerateGKENodeSelectorLabel(acceleratorType string) string {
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

// SplitParallelTPULimit divides tpuLim evenly across parallelContainers when parallelContainers > 1.
func SplitParallelTPULimit(tpuLim string, parallelContainers int) (string, error) {
	if parallelContainers <= 1 || tpuLim == "" {
		return tpuLim, nil
	}
	tpuInt, err := strconv.Atoi(tpuLim)
	if err != nil {
		return "", fmt.Errorf("failed to parse tpu limit %q: %w", tpuLim, err)
	}
	if tpuInt < parallelContainers || tpuInt%parallelContainers != 0 {
		return "", fmt.Errorf("TPU chip count %d cannot be evenly split across %d parallel containers", tpuInt, parallelContainers)
	}
	return strconv.Itoa(tpuInt / parallelContainers), nil
}

// WarnUnpairedCPUMemory warns when only one of --cpu or --memory is specified on a fractional CPU workload.
func WarnUnpairedCPUMemory(cpuReq, memReq string) {
	if cpuReq == "" && memReq != "" {
		logging.Warn("--memory is set without --cpu; pods on shared CPU nodes receive minimal CPU share when sibling pods are busy; consider setting --cpu as well")
	} else if memReq == "" && cpuReq != "" {
		logging.Warn("--cpu is set without --memory; pods on shared CPU nodes have no memory reservation and are prioritized for OOM eviction; consider setting --memory as well")
	}
}

func (c *Client) resolveK8sHardwareWithCPUValidation(job *orchestrator.JobDefinition) (JobProfile, error) {
	profile, err := c.resolveK8sHardwareRequirements(job)
	if err != nil {
		return JobProfile{}, err
	}
	if err := validateK8sCPUJobResources(cmp.Or(job.MachineType, job.ComputeType), job.CPURequest, job.MemoryRequest, profile); err != nil {
		return JobProfile{}, err
	}
	return profile, nil
}

// ErrTPUNumNodes is shared by the GKE preflight and the k8s post-discovery TPU --num-nodes checks.
var ErrTPUNumNodes = errors.New("--num-nodes cannot be used with TPU jobs (it is calculated automatically from topology)")

func IsCandidateCompatibleForComputeType(computeType, candidate string) bool {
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

func isK8sTPUTarget(computeType, machineType string, profile JobProfile) bool {
	if profile.IsTPU {
		return true
	}
	if profile.K8sPool != nil {
		return profile.K8sPool.IsTPU
	}
	if profile.IsCPUMachine {
		return false
	}
	return defaultTPUHardwareResolver.IsTPUMachine(machineType) || defaultTPUHardwareResolver.IsTPUMachine(computeType)
}

func (c *Client) resolveK8sGKEAcceleratorLabel(machineType string, profile JobProfile, isTPU bool) string {
	if isTPU {
		return c.resolveK8sGKETPUAcceleratorLabel(machineType, profile)
	}
	if profile.K8sPool != nil && profile.K8sPool.IsGPU {
		return strings.TrimSpace(profile.K8sPool.GKEAcceleratorLabel)
	}
	mapped := GenerateGKENodeSelectorLabel(machineType)
	if mapped == "" || strings.Contains(mapped, "/") {
		return ""
	}
	if config.ValidGPUAccelerators[strings.ToLower(mapped)] || !strings.EqualFold(mapped, strings.TrimSpace(machineType)) {
		return mapped
	}
	return ""
}

// resolveK8sGKETPUAcceleratorLabel prefers the observed pool label and falls back to the static machine map only
// when no pool matched. GenerateGKENodeSelectorLabel echoes unmapped input (e.g. "ct5l-hightpu-8t", "bm-host"),
// so a raw machine type is never emitted as the accelerator label.
func (c *Client) resolveK8sGKETPUAcceleratorLabel(machineType string, profile JobProfile) string {
	if profile.K8sPool != nil && profile.K8sPool.IsTPU {
		if obs := strings.TrimSpace(profile.K8sPool.GKETPUAcceleratorLabel); obs != "" && !strings.Contains(obs, "/") {
			return obs
		}
		return ""
	}
	mapped := GenerateGKENodeSelectorLabel(machineType)
	if mapped == "" || strings.Contains(mapped, "/") || strings.EqualFold(mapped, strings.TrimSpace(machineType)) {
		return ""
	}
	return mapped
}

func hasNodeLabelConstraint(nodeSelector, affinityLabels map[string]string, keys ...string) bool {
	for _, key := range keys {
		if _, inSel := nodeSelector[key]; inSel {
			return true
		}
		if _, inAff := affinityLabels[key]; inAff {
			return true
		}
	}
	return false
}

func gpuProductLabelConstraintKeys(prodKey string) []string {
	if prodKey == amdGPUProductLabel || prodKey == betaAMDGPUProductLabel {
		return []string{amdGPUProductLabel, betaAMDGPUProductLabel}
	}
	return []string{prodKey}
}

func resolveVendorGPUResourceName(poolGPURes, profileGPURes, computeType, machineType string) string {
	if res := cmp.Or(strings.TrimSpace(poolGPURes), strings.TrimSpace(profileGPURes)); res != "" {
		return res
	}
	for _, q := range []string{computeType, machineType} {
		if res, ok := normalizeGPUResourceName(q); ok {
			return res
		}
	}
	return ""
}

func (c *Client) applyGenericObservedNodeSelector(nodeSelector, affinityLabels map[string]string, profile JobProfile, computeType, machineType string, isGPU bool) {
	if nodeSelector == nil {
		return
	}
	var pool PoolCapacity
	if profile.K8sPool != nil {
		pool = *profile.K8sPool
	} else if strings.TrimSpace(computeType) != "" || strings.TrimSpace(machineType) != "" {
		foundPool, ok := c.findK8sPoolForRequest(computeType, machineType)
		if !ok {
			return
		}
		pool = foundPool
	} else {
		return
	}
	if pool.InstanceTypeLabel != "" && !hasNodeLabelConstraint(nodeSelector, affinityLabels, corev1.LabelInstanceTypeStable) {
		nodeSelector[corev1.LabelInstanceTypeStable] = pool.InstanceTypeLabel
	}
	if isGPU && pool.GPUProductLabel != "" {
		vendorRes := resolveVendorGPUResourceName(pool.GPUResourceName, profile.GPUResourceName, computeType, machineType)
		prodKey := cmp.Or(strings.TrimSpace(pool.GPUProductLabelKey), defaultGPUProductLabelKey(vendorRes))
		if prodKey != "" && !hasNodeLabelConstraint(nodeSelector, affinityLabels, gpuProductLabelConstraintKeys(prodKey)...) {
			nodeSelector[prodKey] = pool.GPUProductLabel
		}
	}
}
