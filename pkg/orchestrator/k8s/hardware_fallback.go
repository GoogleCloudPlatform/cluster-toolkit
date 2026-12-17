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
	"fmt"
	"hpc-toolkit/pkg/hardware"
	"slices"
	"strconv"
	"strings"
)

var defaultTPUHardwareResolver = gceTPUHardwareResolver{}

// gceTPUFamilies centralizes GCE/GKE/TPU-slice family tokens and observed cluster-label shorthands
// (such as ironwood, v7x, tpu7x-podslice, v5lite-*, and tpu-v*-slice) locally to gceTPUHardwareResolver
// without expanding user-facing hardware.GetMachineMappings().AcceleratorShorthandMap.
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
		return hardware.AcceleratorsPerVM(resolved)
	}
	return extraTPUShorthandChips(lower)
}

func resolveFallbackTPUChips(machineType string) int {
	if chips := defaultTPUHardwareResolver.ChipsPerNode(machineType); chips > 0 {
		return chips
	}
	return 4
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

// resolveGCETPUShorthand delegates official shorthands to hardware.ResolveMachineType
// and normalizes cluster-label family aliases (e.g. v5lite-*, tpu-v6e-*, tpu-v5-lite-*)
// via gceTPUFamilies before lookup.
func resolveGCETPUShorthand(lower string) string {
	candidate := lower
	if fam, chips, isChip, _ := parseGCETPUChipShorthand(lower); isChip {
		candidate = fam.canonical + "-" + chips
	}
	if resolved := hardware.ResolveMachineType(candidate); resolved != candidate && hardware.IsTPU(resolved) {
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
		return hardware.ResolveMachineType("tpu7x")
	case "v6e":
		return hardware.ResolveMachineType(fmt.Sprintf("v6e-%d", normalizeGCEChipCount(chipsPerNode)))
	case "v5p":
		return hardware.ResolveMachineType("v5p-8")
	case "v5e":
		return hardware.ResolveMachineType(fmt.Sprintf("v5e-%d", normalizeGCEChipCount(chipsPerNode)))
	case "v4":
		return hardware.ResolveMachineType("v4-8")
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
		case 6, 12, 24, 48:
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
	if _, ok := normalizeGPUResourceName(trimmed); ok {
		return 1, true, true
	}
	if strings.Contains(trimmed, "/") {
		return 0, false, false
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
	if !HasGCECPUPrefix(lower) {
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

var gceCPUMachinePrefixes = []string{
	"e2-", "f1-", "g1-",
	"n1-", "n2-", "n2d-", "n4-", "n4a-", "n4d-",
	"c2-", "c2d-", "c3-", "c3d-", "c4-", "c4a-", "c4d-",
	"t2a-", "t2d-",
	"m1-", "m2-", "m3-", "m4-",
	"h3-", "h4d-", "x4-", "z3-",
}

func HasGCECPUPrefix(lower string) bool {
	return slices.ContainsFunc(gceCPUMachinePrefixes, func(prefix string) bool {
		return strings.HasPrefix(lower, prefix)
	})
}
