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
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var defaultTPUHardwareResolver = gceTPUHardwareResolver{}

// tpuSliceUnmatchedTypeRegex matches custom or future non-GCE TPU slice family names (such as tpu-custom-a,
// tpu-custom-b, ct0x-standard-4t) under ExplicitMode without matching unrelated substrings like "output-worker" or "ct-worker".
var tpuSliceUnmatchedTypeRegex = regexp.MustCompile(`^(?:tpu(?:[0-9]|-|$)|ct[0-9][a-z]+(?:-|$))`)

// gceTPUFamilies centralizes GCE/GKE/TPU-slice family tokens and observed cluster-label shorthands
// (such as ironwood, v7x, tpu7x-podslice, v5lite-*, and tpu-v*-slice) locally to gceTPUHardwareResolver
// without expanding user-facing config.AcceleratorShorthandMap.
var gceTPUFamilies = []gceTPUFamilySpec{
	{
		canonical:      "tpu7x",
		normTokens:     []string{"tpu7x", "tpu-v7x", "tpu-7x", "ironwood"},
		shorthandBases: []string{"tpu7", "tpu7x", "tpu-7x", "tpu-v7x", "v7x", "ironwood"},
		tpu7xChipRules: true,
	},
	{
		canonical:      "v6e",
		normTokens:     []string{"ct6e", "v6e", "trillium"},
		shorthandBases: []string{"v6e", "tpu-v6e", "trillium"},
	},
	{
		canonical:      "v5p",
		normTokens:     []string{"ct5p", "v5p"},
		shorthandBases: []string{"v5p", "tpu-v5p"},
	},
	{
		canonical:      "v5e",
		normTokens:     []string{"ct5lp", "ct5l", "v5e", "v5lite", "v5-lite"},
		shorthandBases: []string{"v5e", "v5lite", "v5-lite", "v5litepod", "tpu-v5e", "tpu-v5-lite", "tpu-v5-lite-podslice", "tpu-v5-lite-device"},
	},
	{
		canonical:      "v4",
		normTokens:     []string{"ct4p", "tpu-v4"},
		shorthandBases: []string{"v4", "tpu-v4"},
	},
}

func (gceTPUHardwareResolver) IsTPUMachine(machineType string) bool {
	s := strings.ToLower(strings.TrimSpace(machineType))
	if s == "" {
		return false
	}
	return isKnownGCETPUMachine(s) || isGCEAcceleratorShorthand(s)
}

func (gceTPUHardwareResolver) NormalizeTPUType(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return ""
	}
	norm := strings.ReplaceAll(s, "_", "-")
	for _, fam := range gceTPUFamilies {
		if matchesNormalizedTPUFamily(norm, fam) {
			return fam.canonical
		}
	}
	return s
}

func (r gceTPUHardwareResolver) InferTPUMachine(tpuType, rawMachine string, chipsPerNode int) string {
	trimmedMachine := strings.TrimSpace(rawMachine)
	if trimmedMachine != "" && !isGCEAcceleratorShorthand(trimmedMachine) {
		return trimmedMachine
	}
	chips := chipsPerNode
	if chips <= 0 && trimmedMachine != "" {
		chips = r.ChipsPerNode(trimmedMachine)
	}
	normType := r.NormalizeTPUType(tpuType)
	if normType == "" && trimmedMachine != "" {
		normType = r.NormalizeTPUType(trimmedMachine)
	}
	return defaultGCETPUMachineType(normType, chips)
}

func (r gceTPUHardwareResolver) ChipsPerNode(machineType string) int {
	trimmed := strings.TrimSpace(machineType)
	if trimmed == "" || !r.IsTPUMachine(trimmed) {
		return 0
	}
	lower := strings.ToLower(trimmed)
	resolved := resolveGCETPUShorthand(lower)
	if isKnownGCETPUMachine(resolved) {
		if n, ok := parseStrictChipSuffix(resolved); ok {
			return n
		}
		return config.AcceleratorsPerVM(resolved)
	}
	return extraTPUShorthandChips(lower)
}

func resolveFallbackTPUChips(machineType string) int {
	if chips := defaultTPUHardwareResolver.ChipsPerNode(machineType); chips > 0 {
		return chips
	}
	return 4
}

func validateK8sPoolGPUs(pool k8s.PoolCapacity) (int, error) {
	if pool.GPUsPerNode <= 0 {
		return 0, fmt.Errorf("matched GPU pool %q reports 0 allocatable GPUs per node", cmp.Or(pool.MachineType, pool.GPUType))
	}
	return pool.GPUsPerNode, nil
}

func matchesNormalizedTPUFamily(norm string, fam gceTPUFamilySpec) bool {
	for _, tok := range fam.normTokens {
		if strings.Contains(norm, tok) {
			return true
		}
	}
	for _, base := range fam.shorthandBases {
		if norm == base || strings.HasPrefix(norm, base+"-") {
			return true
		}
	}
	return false
}

// parseGCETPUChipShorthand parses raw into a known GCE TPU family spec and optional numeric
// chip-count shorthand suffix (e.g. "v6e-16" -> (v6e, "16", true, true); "v6e" -> (v6e, "", false, true)).
func parseGCETPUChipShorthand(raw string) (fam gceTPUFamilySpec, chips string, isChipShorthand, isFam bool) {
	lower := strings.ToLower(strings.TrimSpace(raw))
	fam, rest, isFam := matchGCEFamilyShorthand(lower)
	if !isFam {
		return gceTPUFamilySpec{}, "", false, false
	}
	if rest != "" && isAllDigits(rest) {
		return fam, rest, true, true
	}
	return fam, "", false, true
}

// resolveGCETPUShorthand delegates official shorthands to config.ResolveMachineType
// and normalizes cluster-label family aliases (e.g. v5lite-*, tpu-v6e-*, tpu-v5-lite-*)
// via gceTPUFamilies before lookup.
func resolveGCETPUShorthand(lower string) string {
	candidate := lower
	if fam, chips, isChip, _ := parseGCETPUChipShorthand(lower); isChip {
		candidate = fam.canonical + "-" + chips
	}
	if resolved := config.ResolveMachineType(candidate); resolved != candidate && config.IsTPU(resolved) {
		return strings.ToLower(resolved)
	}
	return lower
}

func parseStrictChipSuffix(machineType string) (int, bool) {
	lower := strings.ToLower(strings.TrimSpace(machineType))
	idx := strings.LastIndex(lower, "-")
	if idx < 0 || !strings.HasSuffix(lower, "t") {
		return 0, false
	}
	digits := lower[idx+1 : len(lower)-1]
	if digits == "" || !isAllDigits(digits) {
		return 0, false
	}
	n, err := strconv.Atoi(digits)
	return n, err == nil && n > 0
}

func extraTPUShorthandChips(lower string) int {
	fam, rest, ok := matchGCEFamilyShorthand(lower)
	if !ok || !fam.tpu7xChipRules {
		return 0
	}
	if rest == "1" {
		return 1
	}
	return 4
}

func isKnownGCETPUMachine(lower string) bool {
	switch lower {
	case "tpu7x-standard", "ct6e-standard", "ct5p-hightpu", "ct5lp-hightpu", "ct5l-hightpu", "ct4p-hightpu":
		return true
	}
	if _, hasChipSuffix := parseStrictChipSuffix(lower); !hasChipSuffix {
		return false
	}
	for _, prefix := range []string{"tpu7x-", "ct6e-", "ct5p-", "ct5lp-", "ct5l-", "ct4p-"} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

func isGCEAcceleratorShorthand(raw string) bool {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" || isKnownGCETPUMachine(s) {
		return false
	}
	if resolved := resolveGCETPUShorthand(s); resolved != s {
		return true
	}
	_, _, ok := matchGCEFamilyShorthand(s)
	return ok
}

func matchGCEFamilyShorthand(s string) (gceTPUFamilySpec, string, bool) {
	for _, fam := range gceTPUFamilies {
		for _, base := range fam.shorthandBases {
			if s == base {
				return fam, "", true
			}
			if rest, hasPrefix := strings.CutPrefix(s, base+"-"); hasPrefix && isValidShorthandSuffix(rest) {
				return fam, rest, true
			}
		}
	}
	return gceTPUFamilySpec{}, "", false
}

func isValidShorthandSuffix(rest string) bool {
	return (rest != "" && isAllDigits(rest)) || rest == "slice" || rest == "podslice"
}

func defaultGCETPUMachineType(tpuType string, chipsPerNode int) string {
	switch tpuType {
	case "tpu7x":
		if chipsPerNode == 1 {
			return "tpu7x-standard-1t"
		}
		return config.ResolveMachineType("tpu7x")
	case "v6e":
		return config.ResolveMachineType(fmt.Sprintf("v6e-%d", normalizeGCEChipCount(chipsPerNode)))
	case "v5p":
		return config.ResolveMachineType("v5p-8")
	case "v5e":
		return config.ResolveMachineType(fmt.Sprintf("v5e-%d", normalizeGCEChipCount(chipsPerNode)))
	case "v4":
		return config.ResolveMachineType("v4-8")
	default:
		return ""
	}
}

func normalizeGCEChipCount(chips int) int {
	switch chips {
	case 1, 4, 8:
		return chips
	default:
		return 4
	}
}

func allocatableMilliToWholeCPUs(milli int64) int {
	if milli <= 0 {
		return 0
	}
	return int((milli + 999) / 1000)
}

func (g *GKEOrchestrator) resolveGPUResourceName(opts ManifestOptions, profile JobProfile) string {
	if res := strings.TrimSpace(profile.GPUResourceName); res != "" {
		return res
	}
	if g.mode == orchestrator.TypeK8s {
		if profile.K8sPool != nil {
			if res := strings.TrimSpace(profile.K8sPool.GPUResourceName); res != "" {
				return res
			}
		}
		if mt := strings.TrimSpace(opts.MachineType); k8s.IsGPUResourceName(mt) {
			return mt
		}
		if ct := strings.TrimSpace(opts.ComputeType); k8s.IsGPUResourceName(ct) {
			return ct
		}
		if pool, ok := g.findK8sPoolForRequest(opts.ComputeType, opts.MachineType); ok {
			if res := strings.TrimSpace(pool.GPUResourceName); res != "" {
				return res
			}
		}
	}
	return "nvidia.com/gpu"
}

func (g *GKEOrchestrator) calculateK8sMachineResourceLimits(opts ManifestOptions, profile JobProfile) (cpu, mem, gpu, tpu string, err error) {
	if profile.CapacityCount > 0 {
		if profile.IsTPU {
			return "", "", "", strconv.Itoa(profile.CapacityCount), nil
		}
		return "", "", strconv.Itoa(profile.CapacityCount), "", nil
	}
	if profile.K8sPool != nil {
		return limitsFromK8sPool(*profile.K8sPool)
	}
	if pool, ok := g.findK8sPoolForRequest(opts.ComputeType, opts.MachineType); ok {
		return limitsFromK8sPool(pool)
	}
	machineName := cmp.Or(strings.TrimSpace(opts.MachineType), strings.TrimSpace(opts.ComputeType))
	return "", "", "", "", fmt.Errorf("failed to determine accelerator capacity for machine type %s", machineName)
}

func limitsFromK8sPool(pool k8s.PoolCapacity) (cpu, mem, gpu, tpu string, err error) {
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

func selectBestK8sPool(candidates []k8s.PoolCapacity) (k8s.PoolCapacity, bool) {
	top := k8s.TopPreferredPools(candidates)
	if len(top) == 0 {
		return k8s.PoolCapacity{}, false
	}
	return top[0], true
}

// k8sPoolIdentityKey distinguishes pools by hardware class plus GPU device-plugin resource name (e.g. MIG profiles).
func k8sPoolIdentityKey(pool k8s.PoolCapacity) string {
	key := k8sPoolHardwareClassKey(pool)
	if pool.IsGPU {
		key += ":" + strings.ToLower(strings.TrimSpace(pool.GPUResourceName))
	}
	return key
}

// k8sPoolHardwareClassKey identifies hardware without the device-plugin resource name, which a restarting node
// may not advertise yet.
func k8sPoolHardwareClassKey(p k8s.PoolCapacity) string {
	mt := strings.ToLower(strings.TrimSpace(p.MachineType))
	switch {
	case p.IsTPU:
		return "tpu:" + mt + ":" + strings.ToLower(strings.TrimSpace(p.TPUType))
	case p.IsGPU:
		return "gpu:" + mt + ":" + strings.ToLower(strings.TrimSpace(p.GPUType))
	}
	return "cpu:" + mt
}

func k8sPoolDisplayLabel(pool k8s.PoolCapacity) string {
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
		if res := strings.TrimSpace(pool.GPUResourceName); res != "" && !strings.EqualFold(res, base) && !strings.EqualFold(res, pool.GPUType) && res != "nvidia.com/gpu" {
			details = append(details, res)
		}
		if len(details) > 0 {
			return fmt.Sprintf("%s (%s)", base, strings.Join(details, ", "))
		}
		return base
	}
	return cmp.Or(strings.TrimSpace(pool.MachineType), "cpu (unlabeled)")
}

func distinctK8sPools(pools []k8s.PoolCapacity) ([]k8s.PoolCapacity, []string) {
	seen := make(map[string]struct{}, len(pools))
	var distinct []k8s.PoolCapacity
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

func (g *GKEOrchestrator) findK8sPoolForRequest(computeType, machineType string) (k8s.PoolCapacity, bool) {
	if g.inventory == nil {
		return k8s.PoolCapacity{}, false
	}
	ct := strings.TrimSpace(computeType)
	mt := strings.TrimSpace(machineType)
	if len(g.inventory.PoolNames) == 0 {
		return g.findK8sSummaryGPUPool(ct, mt)
	}
	if ct != "" {
		if pool, ok := g.findK8sGPUPoolByQuery(ct); ok {
			return pool, true
		}
	}
	if mt != "" {
		if pool, ok := g.findK8sPoolByMachineToken(mt, g.requestedK8sTPUType(ct)); ok {
			return pool, true
		}
	}
	if ct != "" && ct != mt {
		return g.findK8sPoolBySecondaryToken(ct)
	}
	return k8s.PoolCapacity{}, false
}

func (g *GKEOrchestrator) findK8sSummaryGPUPool(ct, mt string) (k8s.PoolCapacity, bool) {
	if g.inventory.GPUPoolCap != nil && g.inventory.GPUPoolCap.IsGPU && matchesSummaryGPUPool(*g.inventory.GPUPoolCap, ct, mt) {
		return *g.inventory.GPUPoolCap, true
	}
	return k8s.PoolCapacity{}, false
}

func (g *GKEOrchestrator) findK8sPoolByMachineToken(mt, wantTPUType string) (k8s.PoolCapacity, bool) {
	if pool, ok := g.findK8sPoolByMachineType(mt, wantTPUType); ok {
		return pool, true
	}
	if pool, ok := g.findK8sGPUPoolByQuery(mt); ok {
		return pool, true
	}
	if defaultTPUHardwareResolver.IsTPUMachine(mt) {
		return g.findK8sTPUPoolForMachineType(mt)
	}
	return g.findK8sTPUPoolByCustomType(mt)
}

func (g *GKEOrchestrator) findK8sPoolBySecondaryToken(ct string) (k8s.PoolCapacity, bool) {
	if pool, ok := g.findK8sPoolByMachineType(ct, ""); ok {
		return pool, true
	}
	if defaultTPUHardwareResolver.IsTPUMachine(ct) {
		return g.findK8sTPUPoolForMachineType(ct)
	}
	return g.findK8sTPUPoolByCustomType(ct)
}

func matchesSummaryGPUPool(pool k8s.PoolCapacity, ct, mt string) bool {
	for _, q := range []string{ct, mt} {
		q = strings.TrimSpace(q)
		if q == "" {
			continue
		}
		if gpuPoolMatchesQuery("", pool, q) || (pool.MachineType != "" && strings.EqualFold(pool.MachineType, q)) {
			return true
		}
	}
	return false
}

// findK8sTPUPoolByCustomType matches non-GCE TPU types (e.g. "custom-tpu", "tpu-custom-a") discovered from node labels by exact
// pool TPUType, so auto-discovered custom TPU pools resolve back to themselves instead of a BestEffort CPU job.
func (g *GKEOrchestrator) findK8sTPUPoolByCustomType(tpuType string) (k8s.PoolCapacity, bool) {
	var matches []k8s.PoolCapacity
	for _, name := range g.inventory.PoolNames {
		pool := g.inventory.Pools[name]
		if pool.IsTPU && pool.TPUType != "" && strings.EqualFold(strings.TrimSpace(pool.TPUType), tpuType) {
			matches = append(matches, pool)
		}
	}
	return selectBestK8sPool(matches)
}

// findK8sPoolByMachineType matches pools by machine type; a non-empty wantTPUType restricts matches to TPU pools of
// that type, so pools sharing a generic host label (e.g. "bm-host") across TPU generations stay distinguishable.
func (g *GKEOrchestrator) findK8sPoolByMachineType(machineType, wantTPUType string) (k8s.PoolCapacity, bool) {
	var matches []k8s.PoolCapacity
	for _, name := range g.inventory.PoolNames {
		pool := g.inventory.Pools[name]
		if strings.EqualFold(pool.MachineType, machineType) && k8sPoolMatchesTPUType(pool, wantTPUType) {
			matches = append(matches, pool)
		}
	}
	return selectBestK8sPool(matches)
}

func gpuPoolMatchesQuery(name string, pool k8s.PoolCapacity, query string) bool {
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

func (g *GKEOrchestrator) matchingK8sGPUPoolsByQuery(query string) []k8s.PoolCapacity {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil
	}
	var matches []k8s.PoolCapacity
	for _, name := range g.inventory.PoolNames {
		pool := g.inventory.Pools[name]
		if !pool.IsGPU {
			continue
		}
		if gpuPoolMatchesQuery(name, pool, query) {
			matches = append(matches, pool)
		}
	}
	return matches
}

func (g *GKEOrchestrator) findK8sGPUPoolByQuery(query string) (k8s.PoolCapacity, bool) {
	return selectBestK8sPool(g.matchingK8sGPUPoolsByQuery(query))
}

func (g *GKEOrchestrator) checkAmbiguousK8sPoolQuery(computeType, machineType string) error {
	if g.inventory == nil {
		return nil
	}
	q := strings.TrimSpace(computeType)
	if q != "" {
		gpuMatches := g.matchingK8sGPUPoolsByQuery(q)
		if len(gpuMatches) > 0 {
			distinct, labels := distinctK8sPools(k8s.TopPreferredPools(gpuMatches))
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
	wantTPUType := g.requestedK8sTPUType(q)
	var mtMatches []k8s.PoolCapacity
	for _, name := range g.inventory.PoolNames {
		pool := g.inventory.Pools[name]
		if strings.EqualFold(pool.MachineType, mt) && k8sPoolMatchesTPUType(pool, wantTPUType) {
			mtMatches = append(mtMatches, pool)
		}
	}
	distinct, labels := distinctK8sPools(k8s.TopPreferredPools(mtMatches))
	if len(distinct) > 1 {
		return fmt.Errorf("--compute-type is required; %q matches multiple pools, discovered: %s", cmp.Or(q, mt), strings.Join(labels, ", "))
	}
	return nil
}

// requestedK8sTPUType returns the TPU type named by --compute-type (GCE TPU names/shorthands, or a custom TPU type
// observed on a pool), or "" when the request does not identify a TPU type.
func (g *GKEOrchestrator) requestedK8sTPUType(computeType string) string {
	ct := strings.TrimSpace(computeType)
	if ct == "" {
		return ""
	}
	if defaultTPUHardwareResolver.IsTPUMachine(ct) {
		return defaultTPUHardwareResolver.NormalizeTPUType(ct)
	}
	if pool, ok := g.findK8sTPUPoolByCustomType(ct); ok {
		return pool.TPUType
	}
	return ""
}

func k8sPoolMatchesTPUType(pool k8s.PoolCapacity, wantTPUType string) bool {
	if wantTPUType == "" {
		return true
	}
	if !pool.IsTPU {
		return false
	}
	have := strings.TrimSpace(pool.TPUType)
	return have == "" || strings.EqualFold(have, wantTPUType)
}

func (g *GKEOrchestrator) findK8sTPUPoolForMachineType(machineType string) (k8s.PoolCapacity, bool) {
	wantType := defaultTPUHardwareResolver.NormalizeTPUType(machineType)
	wantChips, _ := parseStrictChipSuffix(machineType)
	var matches []k8s.PoolCapacity
	for _, name := range g.inventory.PoolNames {
		pool := g.inventory.Pools[name]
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

func stripGCEMachineVariantSuffixes(lower string) string {
	for {
		trimmed := lower
		for _, suffix := range []string{"-nolocalssd", "-nolssd", "-lssd", "-metal", "-ext"} {
			if cut, ok := strings.CutSuffix(trimmed, suffix); ok {
				trimmed = cut
			}
		}
		if trimmed == lower {
			return trimmed
		}
		lower = trimmed
	}
}

func hasKnownGPUFamilyPrefix(lower string) bool {
	for _, prefix := range []string{"a2-", "a3-", "a4-", "a4x-", "a5-", "a5x-", "g2-", "g4-"} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return strings.Contains(lower, "gpu")
}

func inferG2OrG4GPUCount(lower string) (count int, ok, defaulted bool) {
	if rest, ok := strings.CutPrefix(lower, "g2-standard-"); ok {
		return g2GPUCountFromVCPUs(rest)
	}
	if rest, ok := strings.CutPrefix(lower, "g2-custom-"); ok {
		parts := strings.SplitN(rest, "-", 2)
		return g2GPUCountFromVCPUs(parts[0])
	}
	if rest, ok := strings.CutPrefix(lower, "g4-standard-"); ok {
		vcpus, err := strconv.Atoi(rest)
		if err != nil || vcpus <= 0 {
			return 0, false, false
		}
		switch vcpus {
		case 384:
			return 8, true, false
		case 192:
			return 4, true, false
		case 96:
			return 2, true, false
		case 48:
			return 1, true, false
		default:
			return 1, true, true
		}
	}
	return 0, false, false
}

func g2GPUCountFromVCPUs(vcpuStr string) (count int, ok, defaulted bool) {
	vcpus, err := strconv.Atoi(vcpuStr)
	if err != nil || vcpus <= 0 {
		return 0, false, false
	}
	switch vcpus {
	case 96:
		return 8, true, false
	case 48:
		return 4, true, false
	case 24:
		return 2, true, false
	case 4, 8, 12, 16, 32:
		return 1, true, false
	default:
		return 1, true, true
	}
}

func inferFallbackGPUCount(machineType string) (count int, isGPU, defaulted bool) {
	trimmed := strings.TrimSpace(machineType)
	if k8s.IsGPUResourceName(trimmed) {
		return 1, true, true
	}
	lower := stripGCEMachineVariantSuffixes(strings.ToLower(trimmed))
	if count, ok, def := inferG2OrG4GPUCount(lower); ok {
		return count, true, def
	}
	if hasKnownGPUFamilyPrefix(lower) {
		if idx := strings.LastIndex(lower, "-"); idx != -1 && strings.HasSuffix(lower, "g") {
			if n, err := strconv.Atoi(lower[idx+1 : len(lower)-1]); err == nil && n > 0 {
				return n, true, false
			}
		}
	}
	if strings.Contains(lower, "nvidia") || strings.Contains(lower, "gpu") {
		return 1, true, true
	}
	return 0, false, false
}

func inferFallbackGCECPUCount(machineType string) int {
	lower := stripGCEMachineVariantSuffixes(strings.ToLower(strings.TrimSpace(machineType)))
	if rest, ok := strings.CutPrefix(lower, "custom-"); ok {
		return parsePositiveInt(strings.SplitN(rest, "-", 2)[0])
	}
	if !hasGCECPUPrefix(lower) {
		return 0
	}
	parts := strings.Split(lower, "-")
	if len(parts) < 3 {
		return 0
	}
	if parts[1] == "custom" {
		return parsePositiveInt(parts[2])
	}
	return parsePositiveInt(parts[len(parts)-1])
}

func parsePositiveInt(s string) int {
	if n, err := strconv.Atoi(s); err == nil && n > 0 {
		return n
	}
	return 0
}

func isTPUSliceFamilyName(raw string) bool {
	norm := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(raw)), "_", "-")
	return norm != "" && tpuSliceUnmatchedTypeRegex.MatchString(norm)
}

func (g *GKEOrchestrator) isUnmatchedK8sTPU(computeType, machineType string) bool {
	if g.mode != orchestrator.TypeK8s {
		return config.IsTPU(machineType) || config.IsTPU(computeType)
	}
	if defaultTPUHardwareResolver.IsTPUMachine(machineType) || defaultTPUHardwareResolver.IsTPUMachine(computeType) {
		return true
	}
	return g.labelScheme() == k8s.SchemeTPUSlice && (isTPUSliceFamilyName(machineType) || isTPUSliceFamilyName(computeType))
}

func (g *GKEOrchestrator) isK8sTPURequest(computeType, machineType string) bool {
	if pool, ok := g.findK8sPoolForRequest(computeType, machineType); ok {
		return pool.IsTPU
	}
	return g.isUnmatchedK8sTPU(computeType, machineType)
}

func (g *GKEOrchestrator) isK8sResolvedTPU(computeType, machineType string, nodeConstraint map[string]string, matchedPool k8s.PoolCapacity, hasPool bool) bool {
	if hasPool {
		return matchedPool.IsTPU
	}
	if hasSliceNameConstraintKey(nodeConstraint) {
		return true
	}
	return g.isUnmatchedK8sTPU(computeType, machineType)
}

func (g *GKEOrchestrator) resolveK8sHardwareRequirements(job *orchestrator.JobDefinition) (JobProfile, bool, bool, error) {
	if err := validateSliceNameConstraintNotEmpty(job.NodeConstraint); err != nil {
		return JobProfile{}, false, false, err
	}
	unlabeledCPU, err := g.resolveK8sComputeType(job)
	if err != nil {
		return JobProfile{}, false, false, err
	}
	if unlabeledCPU {
		return g.buildUnlabeledCPUProfile(job)
	}

	job.MachineType = g.resolveK8sMachineType(job.ComputeType, job.NodeConstraint)
	if err := g.checkAmbiguousK8sPoolQuery(job.ComputeType, job.MachineType); err != nil {
		return JobProfile{}, false, false, err
	}
	matchedPool, hasPool := g.findK8sPoolForRequest(job.ComputeType, job.MachineType)
	isTPU := g.isK8sResolvedTPU(job.ComputeType, job.MachineType, job.NodeConstraint, matchedPool, hasPool)
	if isTPU {
		if job.NumNodesSpecified {
			return JobProfile{}, false, false, errTPUNumNodes
		}
		if err := g.resolveK8sTPURequirements(job, matchedPool, hasPool); err != nil {
			return JobProfile{}, false, false, err
		}
	} else if job.Topology != "" {
		return JobProfile{}, false, false, fmt.Errorf("topology is not allowed for GPU and CPU jobs")
	}

	profile, err := g.buildK8sJobProfile(job, matchedPool, hasPool, isTPU)
	if err != nil {
		return JobProfile{}, false, false, err
	}
	return profile, false, false, nil
}

func (g *GKEOrchestrator) buildUnlabeledCPUProfile(job *orchestrator.JobDefinition) (JobProfile, bool, bool, error) {
	if job.Topology != "" {
		return JobProfile{}, false, false, fmt.Errorf("topology is not allowed for GPU and CPU jobs")
	}
	if job.NodesPerSlice <= 0 {
		job.NodesPerSlice = 1
	}
	var cp k8s.PoolCapacity
	if g.inventory != nil && g.inventory.CPUPoolCap != nil {
		cp = *g.inventory.CPUPoolCap
	} else if g.inventory != nil {
		if best, ok := selectBestK8sPool(g.candidateAutoDiscoverPools()); ok {
			cp = best
		}
	}
	return JobProfile{
		IsCPUMachine:        true,
		CapacityCount:       allocatableMilliToWholeCPUs(cp.AllocatableCPUMilli),
		AllocatableCPUMilli: cp.AllocatableCPUMilli,
		K8sPool:             &cp,
	}, false, false, nil
}

func (g *GKEOrchestrator) resolveK8sComputeType(job *orchestrator.JobDefinition) (unlabeledCPU bool, err error) {
	if strings.TrimSpace(job.ComputeType) != "" {
		return false, nil
	}
	if g.inventory != nil && g.inventory.ExplicitMode {
		return false, fmt.Errorf("--compute-type is required because listing cluster nodes was denied (403 Forbidden; explicit mode)")
	}
	ct, source, unlabeled, err := g.discoverK8sDefaultComputeType(job.NodeConstraint)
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

func (g *GKEOrchestrator) findSliceByName(name string) (k8s.SliceInfo, bool) {
	if g.inventory == nil {
		return k8s.SliceInfo{}, false
	}
	for _, s := range g.inventory.Slices {
		if s.Name == name {
			return s, true
		}
	}
	return k8s.SliceInfo{}, false
}

func (g *GKEOrchestrator) findTargetSlices(nodeConstraint map[string]string) ([]k8s.SliceInfo, error) {
	names, err := parseAffinityValues(k8s.TPUSliceNameLabel, strings.TrimSpace(nodeConstraint[k8s.TPUSliceNameLabel]))
	if err != nil || len(names) == 0 {
		return nil, err
	}
	var found []k8s.SliceInfo
	for _, name := range names {
		if s, ok := g.findSliceByName(name); ok {
			found = append(found, s)
		}
	}
	return found, nil
}

func (g *GKEOrchestrator) candidateAutoDiscoverPools() []k8s.PoolCapacity {
	var workers, nonCtrl, all []k8s.PoolCapacity
	for _, name := range g.inventory.PoolNames {
		pool := g.inventory.Pools[name]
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
func filterUsableAutoDiscoverPools(pools []k8s.PoolCapacity) []k8s.PoolCapacity {
	usableClasses := make(map[string]struct{}, len(pools))
	for _, p := range pools {
		if p.HasUsableCapacity() {
			usableClasses[k8sPoolHardwareClassKey(p)] = struct{}{}
		}
	}
	var kept []k8s.PoolCapacity
	for _, p := range pools {
		if _, shadowed := usableClasses[k8sPoolHardwareClassKey(p)]; shadowed && !p.HasUsableCapacity() {
			continue
		}
		kept = append(kept, p)
	}
	return kept
}

func k8sPoolComputeTarget(pool k8s.PoolCapacity) (computeType, source string, unlabeledCPU bool) {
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

func (g *GKEOrchestrator) discoverK8sDefaultComputeType(nodeConstraint map[string]string) (computeType, source string, unlabeledCPU bool, err error) {
	if slices, err := g.findTargetSlices(nodeConstraint); err == nil && len(slices) > 0 {
		for _, s := range slices {
			if ct := cmp.Or(strings.TrimSpace(s.MachineType), strings.TrimSpace(s.TPUType)); ct != "" {
				return ct, fmt.Sprintf("TPU slice %q", s.Name), false, nil
			}
		}
	}
	if g.inventory == nil {
		return "", "", false, fmt.Errorf("--compute-type is required: no schedulable worker nodes were discovered in Kubernetes inventory")
	}
	distinct, labels := distinctK8sPools(g.candidateAutoDiscoverPools())
	if len(distinct) > 1 {
		return "", "", false, fmt.Errorf("--compute-type is required; discovered: %s", strings.Join(labels, ", "))
	}
	if len(distinct) == 1 {
		ct, src, unlabeled := k8sPoolComputeTarget(distinct[0])
		if unlabeled || ct != "" {
			return ct, src, unlabeled, nil
		}
	}
	return g.discoverK8sDefaultFromSummary()
}

func (g *GKEOrchestrator) summaryComputeTargets() []summaryComputeTarget {
	var targets []summaryComputeTarget
	if g.inventory.TPU != nil {
		if tpuCT := cmp.Or(strings.TrimSpace(g.inventory.TPU.TPUType), strings.TrimSpace(g.inventory.TPU.MachineType)); tpuCT != "" {
			targets = append(targets, summaryComputeTarget{
				computeType:  tpuCT,
				source:       "Kubernetes TPU inventory",
				displayLabel: tpuCT,
			})
		}
	}
	if g.inventory.GPUPoolCap != nil && g.inventory.GPUPoolCap.IsGPU {
		if gpuCT, src, _ := k8sPoolComputeTarget(*g.inventory.GPUPoolCap); gpuCT != "" {
			targets = append(targets, summaryComputeTarget{
				computeType:  gpuCT,
				source:       src,
				displayLabel: k8sPoolDisplayLabel(*g.inventory.GPUPoolCap),
			})
		}
	}
	if g.inventory.CPUPoolCap != nil {
		mt := strings.TrimSpace(g.inventory.CPUPoolCap.MachineType)
		targets = append(targets, summaryComputeTarget{
			computeType:  mt,
			source:       "Kubernetes CPU inventory",
			displayLabel: cmp.Or(mt, "cpu (unlabeled)"),
			unlabeledCPU: mt == "",
		})
	}
	return targets
}

func (g *GKEOrchestrator) discoverK8sDefaultFromSummary() (computeType, source string, unlabeledCPU bool, err error) {
	targets := g.summaryComputeTargets()
	if len(targets) > 1 {
		discovered := make([]string, len(targets))
		for i, t := range targets {
			discovered[i] = t.displayLabel
		}
		slices.Sort(discovered)
		return "", "", false, fmt.Errorf("--compute-type is required; discovered: %s", strings.Join(discovered, ", "))
	}
	if len(targets) == 1 {
		return targets[0].computeType, targets[0].source, targets[0].unlabeledCPU, nil
	}
	return "", "", false, fmt.Errorf("--compute-type is required: no schedulable worker nodes were discovered in Kubernetes inventory")
}

func (g *GKEOrchestrator) preferK8sPoolMachineType(computeType, candidate string) string {
	if pool, found := g.findK8sPoolForRequest(computeType, candidate); found && pool.MachineType != "" {
		return pool.MachineType
	}
	return candidate
}

func (g *GKEOrchestrator) resolveK8sTPUShorthandFromPools(computeType, defaultCandidate string) string {
	if pool, found := g.findK8sPoolForRequest("", defaultCandidate); found && pool.MachineType != "" {
		return pool.MachineType
	}
	if g.inventory == nil {
		return defaultCandidate
	}
	wantType := defaultTPUHardwareResolver.NormalizeTPUType(defaultCandidate)
	normalizedShorthand := normalizeTPUShorthandForTopology(computeType)
	var matches []k8s.PoolCapacity
	for _, name := range g.inventory.PoolNames {
		pool := g.inventory.Pools[name]
		if !pool.IsTPU || pool.MachineType == "" || (wantType != "" && !strings.EqualFold(pool.TPUType, wantType)) {
			continue
		}
		if isCandidateCompatibleForComputeType(normalizedShorthand, pool.MachineType) {
			matches = append(matches, pool)
		}
	}
	if best, ok := selectBestK8sPool(matches); ok {
		return best.MachineType
	}
	if candidate := g.resolveTPUShorthandFromInventoryTPU(wantType, normalizedShorthand); candidate != "" {
		return candidate
	}
	return defaultCandidate
}

func (g *GKEOrchestrator) resolveTPUShorthandFromInventoryTPU(wantType, normalizedShorthand string) string {
	if g.inventory == nil || len(g.inventory.PoolNames) > 0 || g.inventory.TPU == nil {
		return ""
	}
	invTPU := g.inventory.TPU
	if wantType != "" && !strings.EqualFold(invTPU.TPUType, wantType) {
		return ""
	}
	candidate := strings.TrimSpace(invTPU.MachineType)
	if candidate == "" && invTPU.ChipsPerNode > 0 {
		candidate = defaultTPUHardwareResolver.InferTPUMachine(invTPU.TPUType, "", invTPU.ChipsPerNode)
	}
	if candidate != "" && isCandidateCompatibleForComputeType(normalizedShorthand, candidate) {
		return candidate
	}
	return ""
}

func sliceCandidateMachineType(s k8s.SliceInfo, wantType string) string {
	if s.TPUType != "" && wantType != "" && !strings.EqualFold(wantType, s.TPUType) {
		return ""
	}
	if s.MachineType != "" {
		return s.MachineType
	}
	if s.ChipsPerNode > 0 {
		return defaultTPUHardwareResolver.InferTPUMachine(cmp.Or(s.TPUType, wantType), "", s.ChipsPerNode)
	}
	return ""
}

func (g *GKEOrchestrator) resolveMachineFromNamedSlices(lower, wantType string, nodeConstraint map[string]string, isChipShorthand bool) string {
	slices, err := g.findTargetSlices(nodeConstraint)
	if err != nil || len(slices) == 0 {
		return ""
	}
	normalized := normalizeTPUShorthandForTopology(lower)
	for _, s := range slices {
		cand := sliceCandidateMachineType(s, wantType)
		if cand == "" {
			continue
		}
		if !isChipShorthand || isCandidateCompatibleForComputeType(normalized, cand) {
			return cand
		}
	}
	return ""
}

func (g *GKEOrchestrator) resolveK8sMachineType(computeType string, nodeConstraint map[string]string) string {
	trimmed := strings.TrimSpace(computeType)
	lower := strings.ToLower(trimmed)
	if k8s.IsGPUResourceName(trimmed) {
		return g.preferK8sPoolMachineType(trimmed, trimmed)
	}
	if mapped, ok := config.AcceleratorShorthandMap[lower]; ok {
		if defaultTPUHardwareResolver.IsTPUMachine(mapped) {
			if fromSlice := g.resolveShorthandFromNamedSlices(lower, nodeConstraint); fromSlice != "" {
				return fromSlice
			}
			return g.resolveK8sTPUShorthandFromPools(lower, mapped)
		}
		return g.preferK8sPoolMachineType(trimmed, mapped)
	}
	if resolved := g.resolveK8sFamilyShorthand(trimmed, lower, nodeConstraint); resolved != "" {
		return resolved
	}
	return g.preferK8sPoolMachineType(trimmed, trimmed)
}

func (g *GKEOrchestrator) resolveShorthandFromNamedSlices(lower string, nodeConstraint map[string]string) string {
	fam, _, isChip, isFam := parseGCETPUChipShorthand(lower)
	if !isFam {
		return ""
	}
	return g.resolveMachineFromNamedSlices(lower, fam.canonical, nodeConstraint, isChip)
}

func (g *GKEOrchestrator) resolveK8sFamilyShorthand(computeType, lower string, nodeConstraint map[string]string) string {
	fam, _, isChip, isFam := parseGCETPUChipShorthand(lower)
	if !isFam {
		return ""
	}
	if fromSlice := g.resolveMachineFromNamedSlices(lower, fam.canonical, nodeConstraint, isChip); fromSlice != "" {
		return fromSlice
	}
	chipsHint := 0
	if !isChip && g.inventory != nil && g.inventory.TPU != nil {
		if g.inventory.TPU.TPUType == "" || strings.EqualFold(g.inventory.TPU.TPUType, fam.canonical) {
			chipsHint = g.inventory.TPU.ChipsPerNode
		}
	}
	if inferred := defaultTPUHardwareResolver.InferTPUMachine("", computeType, chipsHint); defaultTPUHardwareResolver.IsTPUMachine(inferred) {
		return g.resolveK8sTPUShorthandFromPools(lower, inferred)
	}
	return ""
}

func (g *GKEOrchestrator) resolveK8sTPURequirements(job *orchestrator.JobDefinition, matchedPool k8s.PoolCapacity, hasPool bool) error {
	if err := g.validateDynamicTPUSliceWorkloadName(*job, true); err != nil {
		return err
	}
	if done, err := g.resolveAndValidateTPUSlices(job); err != nil || done {
		return err
	}
	if job.Topology == "" {
		topo, err := g.resolveK8sTPUTopology(job)
		if err != nil {
			return err
		}
		job.Topology = topo
	}
	if err := validateK8sTPUTopology(job.MachineType, job.Topology); err != nil {
		return err
	}
	chipsPerNode := g.resolveK8sTPUChipsPerNode(job.MachineType, matchedPool, hasPool, g.resolveTargetSliceChips(job.NodeConstraint))
	return calculateK8sTPUNodesPerSlice(job, chipsPerNode)
}

func (g *GKEOrchestrator) resolveTargetSliceChips(nodeConstraint map[string]string) int {
	slices, err := g.findTargetSlices(nodeConstraint)
	if err != nil {
		return 0
	}
	for _, s := range slices {
		if s.ChipsPerNode > 0 {
			return s.ChipsPerNode
		}
	}
	return 0
}

func validateK8sTPUTopology(machineType, topology string) error {
	if !config.TopologyRegex.MatchString(topology) {
		return fmt.Errorf("provided topology has invalid format %q", topology)
	}
	mt := strings.ToLower(strings.TrimSpace(machineType))
	if topology == "1x1x1" && strings.HasPrefix(mt, "tpu7x") && defaultTPUHardwareResolver.ChipsPerNode(mt) == 1 {
		return nil
	}
	if defaultTPUHardwareResolver.IsTPUMachine(mt) {
		if err := config.ValidateHardwareRequest(mt, topology); err != nil {
			// Newer GCE TPU families not yet in config's static 2D/3D shape tables still pass TopologyRegex.
			if !strings.Contains(err.Error(), "topology family is unknown") {
				return err
			}
		}
	}
	return nil
}

func (g *GKEOrchestrator) resolveK8sTPUChipsPerNode(machineType string, matchedPool k8s.PoolCapacity, hasPool bool, sliceChips int) int {
	if hasPool && matchedPool.TPUsPerNode > 0 {
		return matchedPool.TPUsPerNode
	}
	if sliceChips > 0 {
		return sliceChips
	}
	if chips, hasExplicit := parseStrictChipSuffix(machineType); hasExplicit {
		return chips
	}
	if g.inventory != nil && g.inventory.TPU != nil && g.inventory.TPU.ChipsPerNode > 0 {
		wantType := defaultTPUHardwareResolver.NormalizeTPUType(machineType)
		if g.inventory.TPU.TPUType == "" || wantType == "" || strings.EqualFold(g.inventory.TPU.TPUType, wantType) {
			return g.inventory.TPU.ChipsPerNode
		}
	}
	return resolveFallbackTPUChips(machineType)
}

func calculateK8sTPUNodesPerSlice(job *orchestrator.JobDefinition, chipsPerNode int) error {
	if job.Topology == "" {
		return fmt.Errorf("could not resolve TPU topology for the provided machine type: %q", job.MachineType)
	}
	nodes, err := config.CalculateAcceleratorNodes(job.MachineType, job.Topology, chipsPerNode)
	if err != nil {
		return fmt.Errorf("failed to calculate nodes from topology: %w", err)
	}
	if nodes <= 0 {
		return fmt.Errorf("invalid nodes_per_slice (%d) for topology %s", nodes, job.Topology)
	}
	job.NodesPerSlice = nodes
	logging.Info("Dynamically determined nodes_per_slice for %s: %d", job.Topology, job.NodesPerSlice)
	return nil
}

func (g *GKEOrchestrator) validateSliceHardwareMatch(job *orchestrator.JobDefinition, sliceName string, s k8s.SliceInfo) error {
	if err := g.validateSliceTypeAndChipsMatch(job, sliceName, s); err != nil {
		return err
	}
	if job.Topology != "" && s.Topology != "" && !strings.EqualFold(job.Topology, s.Topology) {
		return fmt.Errorf("requested topology %q does not match slice %q topology %q", job.Topology, sliceName, s.Topology)
	}
	if job.Topology != "" && s.Topology == "" && s.NodesPerSlice > 0 {
		chips := cmp.Or(s.ChipsPerNode, defaultTPUHardwareResolver.ChipsPerNode(job.MachineType))
		if chips > 0 {
			nodes, err := config.CalculateAcceleratorNodes(job.MachineType, job.Topology, chips)
			if err != nil {
				return fmt.Errorf("requested topology %q is invalid for slice %q: %w", job.Topology, sliceName, err)
			}
			if nodes != s.NodesPerSlice {
				return fmt.Errorf("requested topology %q (%d nodes) does not match slice %q (%d nodes)", job.Topology, nodes, sliceName, s.NodesPerSlice)
			}
		}
	}
	return nil
}

func (g *GKEOrchestrator) validateSliceTypeAndChipsMatch(job *orchestrator.JobDefinition, sliceName string, s k8s.SliceInfo) error {
	resolver := defaultTPUHardwareResolver
	sameMachine := s.MachineType != "" && strings.EqualFold(strings.TrimSpace(job.MachineType), strings.TrimSpace(s.MachineType))
	if !sameMachine && s.TPUType != "" {
		jobTPUType := ""
		if pool, ok := g.findK8sPoolForRequest(job.ComputeType, job.MachineType); ok && pool.IsTPU && pool.TPUType != "" {
			jobTPUType = pool.TPUType
		} else {
			jobTPUType = resolver.NormalizeTPUType(cmp.Or(strings.TrimSpace(job.MachineType), strings.TrimSpace(job.ComputeType)))
		}
		if jobTPUType != "" && !strings.EqualFold(jobTPUType, s.TPUType) {
			return fmt.Errorf("requested TPU type %q does not match slice %q type %q", jobTPUType, sliceName, s.TPUType)
		}
	}
	if wantChips := resolver.ChipsPerNode(job.MachineType); wantChips > 0 && s.ChipsPerNode > 0 && wantChips != s.ChipsPerNode {
		return fmt.Errorf("requested TPU host shape %q (%d chips/node) does not match slice %q (%d chips/node)", job.MachineType, wantChips, sliceName, s.ChipsPerNode)
	}
	return nil
}

func deriveSliceTopologyFromNodes(job *orchestrator.JobDefinition, s k8s.SliceInfo) string {
	if s.NodesPerSlice <= 0 {
		return ""
	}
	resolver := defaultTPUHardwareResolver
	chips := cmp.Or(s.ChipsPerNode, resolver.ChipsPerNode(job.MachineType))
	if chips <= 0 {
		return ""
	}
	familyTarget := cmp.Or(strings.TrimSpace(s.TPUType), resolver.NormalizeTPUType(cmp.Or(job.MachineType, job.ComputeType)))
	if resolver.IsTPUMachine(job.MachineType) {
		familyTarget = job.MachineType
	}
	topo, ok := config.DefaultTopologyForChips(familyTarget, s.NodesPerSlice*chips)
	if !ok {
		return ""
	}
	return topo
}

// resolveAndValidateTPUSlices validates target TPU slice constraints and populates topology/nodes from
// matching slices. On SchemeTPUSlice, standalone batch/v1 Indexed Jobs require an explicit READY slice
// (they cannot dynamically provision new slices), whereas JobSet workloads without a slice constraint
// provision fresh slices dynamically via JobSet slice-prefix and pod-template labels.
func (g *GKEOrchestrator) resolveAndValidateTPUSlices(job *orchestrator.JobDefinition) (bool, error) {
	if err := validateSliceNameConstraintNotEmpty(job.NodeConstraint); err != nil {
		return false, err
	}
	isSliceScheme := g.labelScheme() == k8s.SchemeTPUSlice
	hasSlices := g.inventory != nil && len(g.inventory.Slices) > 0
	if !isSliceScheme && !hasSlices {
		return false, nil
	}
	rawSlice := strings.TrimSpace(job.NodeConstraint[k8s.TPUSliceNameLabel])
	names, err := parseAffinityValues(k8s.TPUSliceNameLabel, rawSlice)
	if err != nil {
		return false, err
	}
	if err := g.validateTPUSliceTargetCount(job, rawSlice, names, isSliceScheme); err != nil {
		return false, err
	}
	if len(names) == 0 {
		return false, nil
	}
	resolved, err := g.resolveNamedTPUSlices(names, isSliceScheme)
	if err != nil || len(resolved) == 0 {
		return false, err
	}
	return g.applyResolvedTargetSlices(job, resolved, isSliceScheme && !g.jobSetEnabled())
}

func (g *GKEOrchestrator) validateTPUSliceTargetCount(job *orchestrator.JobDefinition, rawSlice string, names []string, isSliceScheme bool) error {
	tier3 := !g.jobSetEnabled()
	if len(names) == 0 {
		if isSliceScheme && tier3 {
			return fmt.Errorf("standalone batch/v1 Indexed Job without JobSet cannot dynamically provision a new TPU slice; target an existing READY slice via --node-constraint %s=<ready-slice-name>", k8s.TPUSliceNameLabel)
		}
		return nil
	}
	if tier3 && len(names) > 1 {
		return fmt.Errorf("standalone batch/v1 Indexed Job without JobSet cannot target multiple TPU slices (%q); specify a single existing READY slice via --node-constraint %s=<ready-slice-name>", rawSlice, k8s.TPUSliceNameLabel)
	}
	if isSliceScheme && !tier3 {
		if need := max(1, job.NumSlices); len(names) < need {
			return fmt.Errorf("--num-slices=%d requires at least %d distinct READY slices in --node-constraint %s (got %d: %s); omit --node-constraint %s to provision fresh slices dynamically",
				need, need, k8s.TPUSliceNameLabel, len(names), strings.Join(names, ", "), k8s.TPUSliceNameLabel)
		}
	}
	return nil
}

func (g *GKEOrchestrator) resolveNamedTPUSlices(names []string, isSliceScheme bool) ([]k8s.SliceInfo, error) {
	tier3 := !g.jobSetEnabled()
	var resolved []k8s.SliceInfo
	for _, name := range names {
		s, found := g.findSliceByName(name)
		if !found {
			if isSliceScheme && g.inventory != nil && !(g.inventory.ExplicitMode && g.inventory.SliceInventoryUnavailable) {
				return nil, missingTPUSliceError(name, tier3, g.inventory.SliceInventoryUnavailable)
			}
			if isSliceScheme && tier3 {
				logging.Info("JobSet is unavailable; targeting explicitly named TPU slice %q via standalone batch/v1 Indexed Job.", name)
			}
			continue
		}
		if err := validateNamedTPUSliceReady(name, s, isSliceScheme, tier3); err != nil {
			return nil, err
		}
		resolved = append(resolved, s)
	}
	return resolved, nil
}

func validateNamedTPUSliceReady(name string, s k8s.SliceInfo, isSliceScheme, tier3 bool) error {
	if s.Terminating {
		if tier3 {
			return notReadyTPUSliceError(name, "Terminating", true)
		}
		return fmt.Errorf("TPU slice %q is terminating and cannot accept new workloads; omit --node-constraint %s to provision a fresh slice or target a READY slice",
			name, k8s.TPUSliceNameLabel)
	}
	if isSliceScheme && !s.IsSchedulable() {
		state := s.State
		if s.Ready && s.NodesLabeledKnown && !s.NodesLabeled {
			state = cmp.Or(s.NodesLabeledReason, "SliceNodesLabeled=False")
		}
		return notReadyTPUSliceError(name, state, tier3)
	}
	return nil
}

func missingTPUSliceError(sliceName string, tier3, sliceAPIDenied bool) error {
	note := ""
	if sliceAPIDenied {
		note = " (Slice objects could not be listed; only node-derived slices were checked)"
	}
	if tier3 {
		return fmt.Errorf("standalone batch/v1 Indexed Job without JobSet cannot dynamically provision TPU slice %q (not found in cluster inventory)%s; target an existing READY slice via --node-constraint %s=<ready-slice-name>",
			sliceName, note, k8s.TPUSliceNameLabel)
	}
	return fmt.Errorf("TPU slice %q does not exist%s; target an existing READY slice via --node-constraint %s=<ready-slice-name>", sliceName, note, k8s.TPUSliceNameLabel)
}

func notReadyTPUSliceError(sliceName, state string, tier3 bool) error {
	s := cmp.Or(state, "unknown")
	if tier3 {
		return fmt.Errorf("standalone batch/v1 Indexed Job without JobSet requires a READY TPU slice, but slice %q is not READY (state=%q); wait for it to become READY or target a READY slice via --node-constraint %s=<ready-slice-name>",
			sliceName, s, k8s.TPUSliceNameLabel)
	}
	return fmt.Errorf("TPU slice %q is not READY (state=%q); wait for it to become READY or target a READY slice via --node-constraint %s=<ready-slice-name>",
		sliceName, s, k8s.TPUSliceNameLabel)
}

func (g *GKEOrchestrator) applyResolvedTargetSlices(job *orchestrator.JobDefinition, slices []k8s.SliceInfo, logTier3Reuse bool) (bool, error) {
	first := slices[0]
	if err := g.populateSliceTopology(job, first.Name, first); err != nil {
		return false, err
	}
	for _, s := range slices[1:] {
		if err := g.validateSliceHardwareMatch(job, s.Name, s); err != nil {
			return false, err
		}
		if first.NodesPerSlice > 0 && s.NodesPerSlice > 0 && s.NodesPerSlice != first.NodesPerSlice {
			return false, fmt.Errorf("target TPU slice %q (%d nodes) does not match slice %q (%d nodes)", s.Name, s.NodesPerSlice, first.Name, first.NodesPerSlice)
		}
	}
	if logTier3Reuse {
		logging.Info("JobSet is unavailable; reusing existing READY TPU slice %q (type=%s, topology=%s) via standalone batch/v1 Indexed Job.", first.Name, first.TPUType, first.Topology)
	}
	if first.NodesPerSlice > 0 && job.Topology != "" {
		job.NodesPerSlice = first.NodesPerSlice
		return true, nil
	}
	return false, nil
}

func (g *GKEOrchestrator) populateSliceTopology(job *orchestrator.JobDefinition, sliceName string, s k8s.SliceInfo) error {
	if job.Topology == "" {
		if shorthandTopo, err := resolveShorthandTopologyIfPresent(job.ComputeType, job.MachineType); err != nil {
			return err
		} else if shorthandTopo != "" {
			job.Topology = shorthandTopo
		}
	}
	if err := g.validateSliceHardwareMatch(job, sliceName, s); err != nil {
		return err
	}
	if job.Topology == "" {
		if s.Topology != "" {
			job.Topology = s.Topology
			logging.Info("Auto-discovered topology %q from TPU slice %q.", job.Topology, sliceName)
		} else if derived := deriveSliceTopologyFromNodes(job, s); derived != "" {
			job.Topology = derived
			logging.Info("Derived topology %q from TPU slice %q (%d nodes).", job.Topology, sliceName, s.NodesPerSlice)
		}
	}
	if job.Topology != "" {
		return validateK8sTPUTopology(job.MachineType, job.Topology)
	}
	return nil
}

func resolveShorthandTopologyIfPresent(computeType, machineType string) (string, error) {
	fam, chips, isChip, _ := parseGCETPUChipShorthand(computeType)
	if !isChip {
		return "", nil
	}
	return config.ResolveTopologyForChips(fam.canonical+"-"+chips, machineType)
}

func normalizeTPUShorthandForTopology(computeType string) string {
	if fam, chips, isChip, _ := parseGCETPUChipShorthand(computeType); isChip {
		return fam.canonical + "-" + chips
	}
	return strings.ToLower(strings.TrimSpace(computeType))
}

func (g *GKEOrchestrator) resolveK8sTPUTopology(job *orchestrator.JobDefinition) (string, error) {
	topo, err := resolveShorthandTopologyIfPresent(job.ComputeType, job.MachineType)
	if err != nil {
		return "", err
	}
	if topo != "" {
		logging.Info("Auto-resolved topology %s for shorthand %s", topo, job.ComputeType)
		return topo, nil
	}
	if g.inventory != nil && g.inventory.ExplicitMode {
		return "", fmt.Errorf("--topology is required for TPU workloads because listing cluster nodes was denied (403 Forbidden; explicit mode)")
	}
	if g.labelScheme() == k8s.SchemeTPUSlice && g.jobSetEnabled() && !hasSliceNameConstraint(job.NodeConstraint) {
		return "", g.missingTPUSliceTopologyError(job)
	}
	if g.labelScheme() != k8s.SchemeTPUSlice && g.inventory != nil && g.inventory.TPU != nil && g.inventory.TPU.Topology != "" {
		logging.Info("Auto-discovered topology %q from Kubernetes inventory.", g.inventory.TPU.Topology)
		return g.inventory.TPU.Topology, nil
	}
	return "", fmt.Errorf("--topology is required for TPU machine type %s", job.MachineType)
}

func (g *GKEOrchestrator) missingTPUSliceTopologyError(job *orchestrator.JobDefinition) error {
	tpuType, clusterChips, hintChips, shapes, hasClusterInfo := g.resolveMissingTPUSliceContext(job)
	exampleSlice := g.readySliceConstraintHint(tpuType, hintChips, job.NumSlices)

	var b strings.Builder
	b.WriteString("--topology is required to provision a new slice.")
	if hasClusterInfo {
		if clusterChips > 0 {
			fmt.Fprintf(&b, " Cluster has %s nodes with %d chips each", tpuType, clusterChips)
		} else {
			fmt.Fprintf(&b, " Cluster has %s nodes", tpuType)
		}
		if len(shapes) > 0 {
			fmt.Fprintf(&b, "; shapes present: %s", strings.Join(shapes, ", "))
		}
		b.WriteByte('.')
	}
	reuseTarget := "an existing slice"
	if job.NumSlices > 1 {
		reuseTarget = "existing slices"
	}
	fmt.Fprintf(&b, " To reuse %s, pass --node-constraint %s=%s.", reuseTarget, k8s.TPUSliceNameLabel, exampleSlice)
	return errors.New(b.String())
}

func (g *GKEOrchestrator) resolveMissingTPUSliceContext(job *orchestrator.JobDefinition) (tpuType string, clusterChips, hintChips int, shapes []string, hasClusterInfo bool) {
	rawReq := cmp.Or(strings.TrimSpace(job.MachineType), strings.TrimSpace(job.ComputeType))
	tpuType = defaultTPUHardwareResolver.NormalizeTPUType(rawReq)
	reqChips := defaultTPUHardwareResolver.ChipsPerNode(job.MachineType)
	var poolMachine string
	if pool, ok := g.findK8sPoolForRequest(job.ComputeType, job.MachineType); ok && pool.IsTPU {
		hasClusterInfo = true
		tpuType = cmp.Or(strings.TrimSpace(pool.TPUType), tpuType)
		poolMachine = strings.TrimSpace(pool.MachineType)
		clusterChips = cmp.Or(pool.TPUsPerNode, defaultTPUHardwareResolver.ChipsPerNode(poolMachine))
		shapes = pool.Topologies
	}
	wantChips := cmp.Or(clusterChips, reqChips)
	if g.matchesPrimaryInventoryTPU(tpuType, cmp.Or(poolMachine, job.MachineType, job.ComputeType)) &&
		(wantChips == 0 || g.inventory.TPU.ChipsPerNode == 0 || wantChips == g.inventory.TPU.ChipsPerNode) {
		hasClusterInfo = true
		inv := g.inventory.TPU
		tpuType = cmp.Or(strings.TrimSpace(inv.TPUType), tpuType)
		if clusterChips == 0 && inv.ChipsPerNode > 0 {
			clusterChips = inv.ChipsPerNode
		}
		if len(shapes) == 0 && (poolMachine == "" || inv.MachineType == "" || strings.EqualFold(poolMachine, inv.MachineType)) {
			shapes = inv.Topologies
		}
	}
	return cmp.Or(tpuType, "TPU"), clusterChips, cmp.Or(clusterChips, reqChips), shapes, hasClusterInfo
}

func (g *GKEOrchestrator) readySliceConstraintHint(tpuType string, chipsPerNode, numSlices int) string {
	needed := max(numSlices, 1)
	matched := g.readySliceHintNames(tpuType, chipsPerNode, needed)
	if len(matched) == needed {
		return strings.Join(matched, "|")
	}
	if needed == 1 {
		return "<slice-name>"
	}
	if needed > 2 {
		return fmt.Sprintf("<slice-1>|...|<slice-%d>", needed)
	}
	return "<slice-1>|<slice-2>"
}

func (g *GKEOrchestrator) readySliceHintNames(tpuType string, chipsPerNode, limit int) []string {
	if g.inventory == nil || limit <= 0 {
		return nil
	}
	if limit == 1 {
		for _, s := range g.inventory.Slices {
			if sliceMatchesHintCandidate(s, tpuType, chipsPerNode) {
				return []string{s.Name}
			}
		}
		return nil
	}
	groups := make(map[string][]string)
	for _, s := range g.inventory.Slices {
		if !sliceMatchesHintCandidate(s, tpuType, chipsPerNode) || (s.Topology == "" && s.NodesPerSlice == 0) {
			continue
		}
		key := fmt.Sprintf("%s|%d", strings.ToLower(s.Topology), s.NodesPerSlice)
		groups[key] = append(groups[key], s.Name)
		if len(groups[key]) == limit {
			return groups[key]
		}
	}
	return nil
}

func sliceMatchesHintCandidate(s k8s.SliceInfo, tpuType string, chipsPerNode int) bool {
	if !s.IsSchedulable() || s.Name == "" {
		return false
	}
	if chipsPerNode > 0 && s.ChipsPerNode > 0 && s.ChipsPerNode != chipsPerNode {
		return false
	}
	return tpuType == "" || tpuType == "TPU" || s.TPUType == "" || strings.EqualFold(s.TPUType, tpuType)
}

func (g *GKEOrchestrator) buildK8sJobProfile(job *orchestrator.JobDefinition, matchedPool k8s.PoolCapacity, hasPool, isTPU bool) (JobProfile, error) {
	var poolPtr *k8s.PoolCapacity
	if hasPool {
		poolCopy := matchedPool
		poolPtr = &poolCopy
	}
	if isTPU {
		chips := g.resolveK8sTPUChipsPerNode(job.MachineType, matchedPool, hasPool, g.resolveTargetSliceChips(job.NodeConstraint))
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
	return g.buildK8sFallbackJobProfile(job), nil
}

func (g *GKEOrchestrator) buildK8sFallbackJobProfile(job *orchestrator.JobDefinition) JobProfile {
	gpuKey := ""
	if k8s.IsGPUResourceName(job.MachineType) {
		gpuKey = strings.TrimSpace(job.MachineType)
	} else if k8s.IsGPUResourceName(job.ComputeType) {
		gpuKey = strings.TrimSpace(job.ComputeType)
	}
	if count, isGPU, defaulted := inferFallbackGPUCount(job.MachineType); isGPU {
		if defaulted {
			g.warnDefaultedGPUCount(cmp.Or(strings.TrimSpace(job.MachineType), strings.TrimSpace(job.ComputeType)), gpuKey)
		}
		return JobProfile{
			IsCPUMachine:    false,
			CapacityCount:   count,
			GPUResourceName: gpuKey,
		}
	}
	vCPUs := inferFallbackGCECPUCount(job.MachineType)
	if vCPUs == 0 && strings.TrimSpace(job.MachineType) != "" {
		logging.Warn("Unable to infer vCPU count for machine type %q without cluster node inventory; pod will omit CPU requests/limits (BestEffort QoS), which ResourceQuota or Kueue may reject.", job.MachineType)
	}
	return JobProfile{
		IsCPUMachine:  true,
		CapacityCount: vCPUs,
	}
}

func (g *GKEOrchestrator) warnDefaultedGPUCount(target, gpuKey string) {
	effectiveRes := cmp.Or(strings.TrimSpace(gpuKey), "nvidia.com/gpu")
	if g.inventory != nil && g.inventory.ExplicitMode {
		logging.Warn("Unable to infer GPU count for %q without cluster node inventory (explicit mode); requesting 1 %s per pod. Grant read access to cluster nodes or use --gke-custom-templates-path to customize resource limits.", target, effectiveRes)
		return
	}
	logging.Warn("No matching GPU pool found for %q in cluster node inventory; requesting 1 %s per pod. Specify a discovered GPU pool/product with --compute-type or use --gke-custom-templates-path to customize resource limits.", target, effectiveRes)
}
