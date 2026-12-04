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

package config

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/zclconf/go-cty/cty"
)

const defaultAcceleratorsPerVM = 4

var tpuFamilyDefaults = map[string]int{
	"ct5lp":     8, // Default for TPU v5litepod when suffix is missing
	"ct5l":      8, // Alias for TPU v5e/v5litepod when suffix is missing
	"v5litepod": 8, // Legacy string literal default
	"v5e":       8,
}

var tpuRegex = regexp.MustCompile(`^v[4-6][ep]?(-\d+)?$`)
var TopologyRegex = regexp.MustCompile("^[1-9][0-9]*x[1-9][0-9]*(x[1-9][0-9]*)?$")

type tpu3DConstraints struct {
	maxCubes int
}

var tpu3DConstraintsMap = map[string]tpu3DConstraints{
	"ct4":   {maxCubes: 64},
	"ct5p":  {maxCubes: 140},
	"tpu7x": {maxCubes: 144},
}

var valid2DTPUFamilies = []string{"ct6e", "ct5lp", "ct5l", "v5litepod", "v5-lite", "v5e", "v6e"}
var valid3DTPUFamilies = []string{"v4", "v5p", "ct4p", "ct5p", "tpu7"}

// AcceleratorShorthandMap maps shorthand names to full machine types.
// The shorthand notation generally follows the pattern <accelerator>-<suffix>.
// For TPU v4, the suffix represents the total number of CORES (e.g., "v4-8" has 8 cores = 4 chips).
// For TPU v5 and v6, the suffix represents the total number of CHIPS (e.g., "v5litepod-8" has 8 chips).
var AcceleratorShorthandMap = map[string]string{
	// GPU mappings
	"l4-1":             "g2-standard-12",
	"l4-2":             "g2-standard-24",
	"l4-4":             "g2-standard-48",
	"l4-8":             "g2-standard-96",
	"rtx-6000-1":       "g4-standard-48",
	"rtx-6000-2":       "g4-standard-96",
	"rtx-6000-4":       "g4-standard-192",
	"rtx-6000-8":       "g4-standard-384",
	"a100-40gb-1":      "a2-highgpu-1g",
	"a100-40gb-2":      "a2-highgpu-2g",
	"a100-40gb-4":      "a2-highgpu-4g",
	"a100-40gb-8":      "a2-highgpu-8g",
	"a2-megagpu-16g":   "a2-megagpu-16g",
	"a100-80gb-1":      "a2-ultragpu-1g",
	"a100-80gb-2":      "a2-ultragpu-2g",
	"a100-80gb-4":      "a2-ultragpu-4g",
	"a100-80gb-8":      "a2-ultragpu-8g",
	"h100-80gb-1":      "a3-highgpu-1g",
	"h100-80gb-2":      "a3-highgpu-2g",
	"h100-80gb-4":      "a3-highgpu-4g",
	"h100-80gb-8":      "a3-highgpu-8g",
	"h100-mega-80gb-8": "a3-megagpu-8g",
	"h200-141gb-8":     "a3-ultragpu-8g",
	"b200-8":           "a4-highgpu-8g",
	"gb200-4":          "a4x-highgpu-4g",

	// TPU mappings (slice shorthands to default host machine types)
	"v4-8":        "ct4p-hightpu-4t",
	"v5p-8":       "ct5p-hightpu-4t",
	"v5litepod-1": "ct5lp-hightpu-1t",
	"v5litepod-4": "ct5lp-hightpu-4t",
	"v5litepod-8": "ct5lp-hightpu-8t",
	"v5e-1":       "ct5lp-hightpu-1t",
	"v5e-4":       "ct5lp-hightpu-4t",
	"v5e-8":       "ct5lp-hightpu-8t",
	"v6e-1":       "ct6e-standard-1t",
	"v6e-4":       "ct6e-standard-4t",
	"v6e-8":       "ct6e-standard-8t",
	"tpu7x":       "tpu7x-standard-4t",
}

// ValidGPUAccelerators lists valid GPU accelerator types.
var ValidGPUAccelerators = map[string]bool{
	"nvidia-l4":             true,
	"nvidia-tesla-a100":     true,
	"nvidia-gb200":          true,
	"nvidia-b200":           true,
	"nvidia-h200-141gb":     true,
	"nvidia-h100-80gb":      true,
	"nvidia-h100-mega-80gb": true,
}

// 3D topologies for v4, v5p
var common3DTopologies = map[int]string{
	4:    "2x2x1",
	8:    "2x2x2",
	16:   "2x2x4",
	32:   "2x4x4",
	64:   "4x4x4",
	128:  "4x4x8",
	256:  "4x8x8",
	512:  "8x8x8",
	1024: "8x8x16",
	2048: "8x16x16",
}

// 2D topologies for v5litepod and v6e
var allowed2DTopologies = map[int]string{
	1:   "1x1",
	4:   "2x2",
	8:   "2x4",
	16:  "4x4",
	32:  "4x8",
	64:  "8x8",
	128: "8x16",
	256: "16x16",
}

const twistedTopologySuffix = "_twisted"

// supportedTPU7xTwistedBaseShapes lists the valid 3D asymmetric super-slice base shapes on TPU 7x
// (k x k x 2k and k x 2k x 2k within 144 cubes) that support twisted torus routing via "_twisted".
var supportedTPU7xTwistedBaseShapes = []string{
	"4x4x8",
	"4x8x8",
	"8x8x16",
	"8x16x16",
	"12x12x24",
	"12x24x24",
	"16x16x32",
}

var validTPU7xTwistedBaseShapes = make(map[string]bool, len(supportedTPU7xTwistedBaseShapes))
var supportedTPU7xTwistedShapeList string

var valid2DShapes = make(map[string]bool)
var valid3DShapes = make(map[string]bool)

func init() {
	for _, v := range allowed2DTopologies {
		valid2DShapes[v] = true
	}
	for _, v := range common3DTopologies {
		valid3DShapes[v] = true
	}
	twistedLabels := make([]string, len(supportedTPU7xTwistedBaseShapes))
	for i, v := range supportedTPU7xTwistedBaseShapes {
		validTPU7xTwistedBaseShapes[v] = true
		twistedLabels[i] = v + twistedTopologySuffix
	}
	supportedTPU7xTwistedShapeList = strings.Join(twistedLabels, ", ")
}

// StripTwistedTopology normalizes topology (trimmed and lowercased), removes the trailing
// "_twisted" suffix if present, and reports whether the topology requested a twisted torus.
func StripTwistedTopology(topology string) (string, bool) {
	norm := strings.ToLower(strings.TrimSpace(topology))
	if base, ok := strings.CutSuffix(norm, twistedTopologySuffix); ok {
		return base, true
	}
	return norm, false
}

// ValidateTPU7xTwistedTopology validates that a "_twisted" topology is requested on a TPU 7x
// machine type and uses one of the supported asymmetric 3D super-slice shapes, returning the
// normalized base AxBxC topology. For untwisted topologies, it returns the normalized topology.
func ValidateTPU7xTwistedTopology(topology, machineType string) (string, error) {
	base, isTwisted := StripTwistedTopology(topology)
	if !isTwisted {
		return base, nil
	}
	if !strings.Contains(strings.ToLower(machineType), "tpu7x") {
		return "", fmt.Errorf("twisted topology %q is only supported on TPU 7x machine types (got %q)", topology, machineType)
	}
	if !validTPU7xTwistedBaseShapes[base] {
		return "", fmt.Errorf("topology %q is not a supported twisted torus shape for TPU 7x; supported shapes are %s", topology, supportedTPU7xTwistedShapeList)
	}
	return base, nil
}

func evalString(bp Blueprint, val cty.Value) (string, bool) {
	ev, err := bp.Eval(val)
	if err == nil && ev.Type() == cty.String && !ev.IsNull() && ev.IsKnown() {
		return ev.AsString(), true
	}
	return "", false
}

// ExtractTopology extracts the TPU topology string from the given module settings or placement policy.
func ExtractTopology(bp Blueprint, mod *Module) (string, bool) {
	if mod.Settings.Has("tpu_topology") {
		if str, ok := evalString(bp, mod.Settings.Get("tpu_topology")); ok {
			return str, true
		}
	}
	if mod.Settings.Has("placement_policy") {
		ppVal, err := bp.Eval(mod.Settings.Get("placement_policy"))
		if err == nil && ppVal.Type().IsObjectType() && ppVal.IsKnown() {
			if ppVal.Type().HasAttribute("tpu_topology") {
				topoVal := ppVal.GetAttr("tpu_topology")
				if topoVal.Type() == cty.String && !topoVal.IsNull() && topoVal.IsKnown() {
					return topoVal.AsString(), true
				}
			}
		}
	}
	if topo, ok := extractTopologyFromWorkloadPolicy(bp, mod); ok {
		return topo, true
	}

	return "", false
}

func extractTopologyFromWorkloadPolicySetting(bp Blueprint, mod *Module) (string, bool) {
	if !mod.Settings.Has("workload_policy") {
		return "", false
	}
	wpVal, err := bp.Eval(mod.Settings.Get("workload_policy"))
	if err == nil && wpVal.Type().IsObjectType() && wpVal.IsKnown() {
		if wpVal.Type().HasAttribute("accelerator_topology") {
			topoVal := wpVal.GetAttr("accelerator_topology")
			if topoVal.Type() == cty.String && !topoVal.IsNull() && topoVal.IsKnown() {
				return topoVal.AsString(), true
			}
		}
	}
	return "", false
}

func extractTopologyFromWorkloadPolicy(bp Blueprint, mod *Module) (string, bool) {
	if topo, ok := extractTopologyFromWorkloadPolicySetting(bp, mod); ok {
		return topo, true
	}
	for _, u := range mod.Use {
		usedMod, err := bp.Module(u)
		if err != nil {
			continue
		}
		if topo, ok := extractTopologyFromWorkloadPolicySetting(bp, usedMod); ok {
			return topo, true
		}
	}
	return "", false
}

func rejectTwistedDeployTopology(modID ModuleID, topology, machineType string, hasMachineType, isDirectAccelTopology bool) error {
	base, isTwisted := StripTwistedTopology(topology)
	if !isTwisted {
		return nil
	}
	if hasMachineType {
		if _, err := ValidateTPU7xTwistedTopology(topology, machineType); err != nil {
			return err
		}
	} else if !validTPU7xTwistedBaseShapes[base] {
		return fmt.Errorf("topology %q is not a supported twisted torus shape for TPU 7x; supported shapes are %s", topology, supportedTPU7xTwistedShapeList)
	}
	if isDirectAccelTopology {
		return fmt.Errorf("twisted topology %q cannot be configured on module %q during deployment; configure an untwisted base topology (twisted torus topologies require TPU 7x dynamic slicing at job submission time)", topology, modID)
	}
	normTopo := base + twistedTopologySuffix
	return fmt.Errorf("twisted topology %q cannot be configured on cluster module %q during deployment; deploy untwisted 4x4x4 TPU 7x cubes with dynamic slicing enabled and request %q via 'gcluster job submit --topology=%s'", topology, modID, normTopo, normTopo)
}

func evalBoolTrue(bp Blueprint, mod *Module, key string) bool {
	if !mod.Settings.Has(key) {
		return false
	}
	val, err := bp.Eval(mod.Settings.Get(key))
	return err == nil && val.Type() == cty.Bool && !val.IsNull() && val.IsKnown() && val.True()
}

func validateNoTwistedDeployTopology(bp Blueprint, mod *Module, tpuTopologyStr string, hasTopology bool, mtStr string, hasMachineType bool) error {
	if hasTopology {
		if err := rejectTwistedDeployTopology(mod.ID, tpuTopologyStr, mtStr, hasMachineType, false); err != nil {
			return err
		}
	}
	if mod.Settings.Has("accelerator_topology") {
		if accelTopo, ok := evalString(bp, mod.Settings.Get("accelerator_topology")); ok {
			if err := rejectTwistedDeployTopology(mod.ID, accelTopo, mtStr, hasMachineType, true); err != nil {
				return err
			}
		}
	}
	return nil
}

// expandHardwareSettings automatically infers missing hardware settings
// such as static_node_count for TPUs based on machine_type and tpu_topology.
func expandHardwareSettings(bp Blueprint, mod *Module) error {
	mtStr, hasMachineType := "", false
	if mod.Settings.Has("machine_type") {
		mtStr, hasMachineType = evalString(bp, mod.Settings.Get("machine_type"))
	}

	tpuTopologyStr, hasTopology := ExtractTopology(bp, mod)
	if err := validateNoTwistedDeployTopology(bp, mod, tpuTopologyStr, hasTopology, mtStr, hasMachineType); err != nil {
		return err
	}

	// Only auto-calculate if static_node_count is missing.
	if mod.Settings.Has("static_node_count") || !hasTopology || !hasMachineType {
		return nil
	}

	if !IsTPU(mtStr) || evalBoolTrue(bp, mod, "enable_flex_start") {
		return nil
	}

	nodes, err := CalculateAcceleratorNodes(mtStr, tpuTopologyStr, 0)
	if err != nil {
		return fmt.Errorf("failed to automatically calculate static_node_count for module %q: %w", mod.ID, err)
	}

	mod.Settings = mod.Settings.With("static_node_count", cty.NumberIntVal(int64(nodes)))

	return nil
}

// AcceleratorsPerVM returns the number of accelerator chips/cores per VM for a machine type,
// parsed from the "-Nt" suffix (e.g. 4 for "ct5lp-hightpu-4t") or machine family defaults.
func AcceleratorsPerVM(machineType string) int {
	mt := strings.ToLower(strings.TrimSpace(machineType))
	// Check for explicit accelerators count in machine_type (e.g., "-4t")
	if idx := strings.LastIndex(mt, "-"); idx != -1 && strings.HasSuffix(mt, "t") {
		if val, err := strconv.Atoi(mt[idx+1 : len(mt)-1]); err == nil && val > 0 {
			return val
		}
	}
	// Fallback to known machine family defaults
	for family, defaultAccs := range tpuFamilyDefaults {
		if strings.Contains(mt, family) {
			return defaultAccs
		}
	}
	// Final fallback to global default
	return defaultAcceleratorsPerVM
}

// CalculateAcceleratorNodes derives the node count from topology and machine type.
// If acceleratorsPerVM is <= 0, it falls back to deriving it from machineType or defaults.
func CalculateAcceleratorNodes(machineType, topology string, acceleratorsPerVM int) (int, error) {
	baseTopology, err := ValidateTPU7xTwistedTopology(topology, machineType)
	if err != nil {
		return 0, err
	}

	// Validate topology format
	if !TopologyRegex.MatchString(baseTopology) {
		return 0, fmt.Errorf("provided topology has invalid format %q", topology)
	}

	// 1. Calculate Total Accelerators from topology
	totalAccelerators := 1
	for _, dim := range strings.Split(baseTopology, "x") {
		val, err := strconv.Atoi(dim)
		if err != nil {
			return 0, fmt.Errorf("invalid tpu_topology format %q: %w", topology, err)
		}
		totalAccelerators *= val
	}

	// 2. Identify Accelerators per VM if not provided
	if acceleratorsPerVM <= 0 {
		acceleratorsPerVM = AcceleratorsPerVM(machineType)
	}

	// 3. Calculate Nodes
	if totalAccelerators%acceleratorsPerVM != 0 {
		return 0, fmt.Errorf("topology %q (%d accelerators) is not divisible by machine_type %q capacity (%d accelerators/VM). "+
			"We assumed a default of %d accelerators/VM; if this is incorrect for a new machine type, please report a bug to the toolkit maintainers.",
			topology, totalAccelerators, machineType, acceleratorsPerVM, acceleratorsPerVM)
	}

	return totalAccelerators / acceleratorsPerVM, nil
}

// ResolveMachineType returns the full machine type for a given accelerator shorthand.
// If not found in map, it returns the input string.
func ResolveMachineType(acceleratorType string) string {
	if machineType, exists := AcceleratorShorthandMap[strings.ToLower(strings.TrimSpace(acceleratorType))]; exists {
		return machineType
	}
	return acceleratorType
}

// matchesTPUFamily returns true if the accelerator type matches any of the given families.
func matchesTPUFamily(machineType string, families []string) bool {
	mt := strings.ToLower(strings.TrimSpace(machineType))
	for _, f := range families {
		if strings.Contains(mt, f) {
			return true
		}
	}
	return false
}

// IsTPU returns true if the accelerator type is a TPU.
// It first resolves shorthand to machine type, then checks for 'ct' or 'tpu' prefixes.
func IsTPU(acceleratorType string) bool {
	resolved := ResolveMachineType(acceleratorType)
	resolvedLower := strings.ToLower(strings.TrimSpace(resolved))

	for k := range tpuFamilyDefaults {
		if strings.HasPrefix(resolvedLower, k) {
			return true
		}
	}

	if strings.HasPrefix(resolvedLower, "ct") || strings.Contains(resolvedLower, "tpu") {
		return true
	}
	// Fallback for shorthands not in map that match known TPU versions (v4, v5litepod, v5p, v6e).
	// We use a strict regex to avoid matching arbitrary machine types starting with 'v'.
	return tpuRegex.MatchString(resolvedLower)
}

// GetCandidatesForShorthand returns all unique full machine types that match the given shorthand prefix, sorted alphabetically.
func GetCandidatesForShorthand(shorthand string) []string {
	var candidates []string
	shorthandLower := strings.ToLower(shorthand)
	for k, v := range AcceleratorShorthandMap {
		if strings.HasPrefix(strings.ToLower(k), shorthandLower) {
			candidates = append(candidates, v)
		}
	}
	slices.Sort(candidates)
	return slices.Compact(candidates)
}

func parseShorthand(accelaratorType string) (size int, err error) {
	norm := strings.ToLower(strings.TrimSpace(accelaratorType))
	if strings.Count(norm, "-") != 1 {
		return 0, fmt.Errorf("invalid accelerator type format for topology resolution: %s (expected prefix-suffix)", accelaratorType)
	}
	if strings.HasPrefix(norm, "tpu7x") {
		return 0, fmt.Errorf("for TPU7x, topology should be passed explicitly via --topology flag. It cannot be passed as chip count via compute-type as a suffix (%q). Please use --topology=AxBxC", accelaratorType)
	}

	parts := strings.Split(norm, "-")
	suffix := parts[1]
	size, err = strconv.Atoi(suffix)
	if err != nil {
		if strings.Contains(suffix, "x") {
			return 0, fmt.Errorf("only total chip count can be passed via compute-type as a suffix (%q). Use --topology flag with full topology string instead", accelaratorType)
		}
		return 0, fmt.Errorf("invalid chips value for accelerator type %s: %w", accelaratorType, err)
	}

	// For TPU v4 and v5p, the shorthand suffix represents cores. We need to divide by 2 to get chips.
	if strings.HasPrefix(norm, "v4-") || strings.HasPrefix(norm, "v5p-") {
		if size%2 != 0 {
			return 0, fmt.Errorf("TPU v4 and v5p shorthand core count must be even, got %d", size)
		}
		size = size / 2
	}

	return size, nil
}

// ResolveTopologyForChips returns the default topology for a given accelerator and total chips.
func ResolveTopologyForChips(computeType string, machineType string) (string, error) {
	totalChips, err := parseShorthand(computeType)
	if err != nil {
		return "", err
	}

	// Validate size based on family
	isPowerOf2 := totalChips >= 1 && (totalChips&(totalChips-1)) == 0 && totalChips != 2
	if matchesTPUFamily(machineType, valid2DTPUFamilies) {
		if !(isPowerOf2) {
			return "", fmt.Errorf("invalid size %d in compute-type %q. Valid sizes are powers of 2, except 2", totalChips, computeType)
		}
		if shape, exists := allowed2DTopologies[totalChips]; exists {
			return shape, nil
		}
	} else if matchesTPUFamily(machineType, valid3DTPUFamilies) {
		isMultipleOf64 := totalChips >= 64 && totalChips%64 == 0
		if !isPowerOf2 && !isMultipleOf64 {
			return "", fmt.Errorf("invalid size %d in compute-type %q. Valid sizes are powers of 2, or multiples of 64", totalChips, computeType)
		}
		if shape, exists := common3DTopologies[totalChips]; exists {
			return shape, nil
		}
	}

	return "", fmt.Errorf("could not find a valid topology shape for %d chips with accelerator %s", totalChips, computeType)
}

// DefaultTopologyForChips returns the default 2D or 3D topology shape for a known TPU family
// and total chip count (not TensorCores). Returns ("", false) when the family or chip count has
// no standard default shape.
func DefaultTopologyForChips(machineType string, totalChips int) (string, bool) {
	mt := strings.ToLower(strings.TrimSpace(machineType))
	if totalChips <= 0 || mt == "" {
		return "", false
	}
	if matchesTPUFamily(mt, valid2DTPUFamilies) {
		shape, ok := allowed2DTopologies[totalChips]
		return shape, ok
	}
	if matchesTPUFamily(mt, valid3DTPUFamilies) {
		if totalChips == 1 && strings.Contains(mt, "tpu7") {
			return "1x1x1", true
		}
		shape, ok := common3DTopologies[totalChips]
		return shape, ok
	}
	return "", false
}

// ValidateHardwareRequest validates hardware requests for TPUs.
func ValidateHardwareRequest(machineType, topology string) error {
	if !IsTPU(machineType) {
		return nil // Skip for non-TPUs
	}

	if err := validateTopologyMeshFormat(topology, machineType); err != nil {
		return err
	}

	if matchesTPUFamily(machineType, valid2DTPUFamilies) {
		normTopology := strings.ToLower(strings.TrimSpace(topology))
		if !valid2DShapes[normTopology] {
			return fmt.Errorf("requested carve footprint layout %s is not an authorized topology subset layout for %s", topology, machineType)
		}
		return nil
	} else if matchesTPUFamily(machineType, valid3DTPUFamilies) {
		return Validate3DTopology(topology, machineType, false)
	} else {
		return fmt.Errorf("TPU type %q is recognized but its topology family is unknown; please report a bug to the toolkit maintainers.", machineType)
	}
}

func validateTopologyMeshFormat(requested string, accelType string) error {
	baseRequested, err := ValidateTPU7xTwistedTopology(requested, accelType)
	if err != nil {
		return err
	}
	if !TopologyRegex.MatchString(baseRequested) {
		return fmt.Errorf("provided topology has invalid format %q", requested)
	}
	dims := strings.Split(baseRequested, "x")
	if matchesTPUFamily(accelType, valid2DTPUFamilies) {
		if len(dims) != 2 {
			return fmt.Errorf("topology format invalid for %s: requested %s, expected AxB (2 dimensions)", accelType, requested)
		}
	} else {
		if len(dims) != 3 {
			return fmt.Errorf("topology format invalid for %s: requested %s, expected AxBxC (3 dimensions)", accelType, requested)
		}
	}
	for _, d := range dims {
		if _, err := strconv.Atoi(d); err != nil {
			return fmt.Errorf("invalid topology dimension footprint val: %s", d)
		}
	}
	return nil
}

func isValid3DDimension(x int) bool {
	return x >= 4 && x%4 == 0
}

// Validate3DTopology validates the 3D topology dimensions for a given machine type.
// If dynamicSlicingCheck is true, it validates that the topology is either a valid subslice
// (2x2x1, 2x2x2, 2x2x4, 2x4x4) or a valid superslice (dimensions are multiples of 4 and >= 4).
func Validate3DTopology(topology string, machineType string, dynamicSlicingCheck bool) error {
	baseTopology, err := ValidateTPU7xTwistedTopology(topology, machineType)
	if err != nil {
		return err
	}

	if !dynamicSlicingCheck && valid3DShapes[baseTopology] {
		return nil
	}

	dims := strings.Split(baseTopology, "x")
	if len(dims) != 3 {
		return fmt.Errorf("topology format invalid for 3D family: requested %s, expected AxBxC (3 dimensions)", topology)
	}
	a, _ := strconv.Atoi(dims[0])
	b, _ := strconv.Atoi(dims[1])
	c, _ := strconv.Atoi(dims[2])

	if err := validateDimensions(baseTopology, a, b, c, dynamicSlicingCheck); err != nil {
		return err
	}

	maxCubes, err := getMaxCubes(machineType)
	if err != nil {
		return err
	}

	cubes := (a / 4) * (b / 4) * (c / 4)
	if cubes > maxCubes {
		return fmt.Errorf("topology %s exceeds max cubes limit of %d (current: %d)", topology, maxCubes, cubes)
	}

	if (a > b || b > c) && baseTopology != "2x2x1" {
		return fmt.Errorf("topology %s dimensions must be in non-decreasing order (A <= B <= C)", topology)
	}

	return nil
}

func validateDimensions(topology string, a, b, c int, dynamicSlicingCheck bool) error {
	if dynamicSlicingCheck {
		isSubSlice := (topology == "2x2x1" || topology == "2x2x2" || topology == "2x2x4" || topology == "2x4x4")
		isSuperSlice := (isValid3DDimension(a) && isValid3DDimension(b) && isValid3DDimension(c))
		if !isSubSlice && !isSuperSlice {
			return fmt.Errorf("topology %s is not valid for dynamic slicing. It must be a valid subslice (2x2x1, 2x2x2, 2x2x4, 2x4x4) or superslice (dimensions >= 4 and multiples of 4)", topology)
		}
	} else {
		if !isValid3DDimension(a) || !isValid3DDimension(b) || !isValid3DDimension(c) {
			return fmt.Errorf("topology %s dimensions must be >= 4 and multiples of 4 (unless it is a common base topology)", topology)
		}
	}
	return nil
}

func getMaxCubes(machineType string) (int, error) {
	mt := strings.ToLower(strings.TrimSpace(machineType))
	for prefix, constraints := range tpu3DConstraintsMap {
		if strings.HasPrefix(mt, prefix) {
			return constraints.maxCubes, nil
		}
	}
	return 0, fmt.Errorf("unknown 3D TPU family for machine type %s", machineType)
}

// CheckTopologyContainment returns true if the requested topology fits within the container topology.
func CheckTopologyContainment(requested, container string, accelType string) (bool, error) {
	reqDims := strings.Split(requested, "x")
	conDims := strings.Split(container, "x")
	if len(reqDims) != len(conDims) {
		return false, nil
	}
	for i := 0; i < len(reqDims); i++ {
		r, err := strconv.Atoi(reqDims[i])
		if err != nil {
			return false, fmt.Errorf("invalid topology dimension val: %s", reqDims[i])
		}
		c, err := strconv.Atoi(conDims[i])
		if err != nil {
			return false, fmt.Errorf("invalid topology dimension val: %s", conDims[i])
		}
		if r > c {
			return false, nil
		}
	}

	return true, nil
}

// Is3DTorusTPU returns true if the machine type belongs to a 3D Torus TPU family (v4 or v5p)
// where static sub-slicing coordinate labeling is unsupported by GKE.
func Is3DTorusTPU(machineType string) bool {
	lower := strings.ToLower(machineType)
	// Filter out tpu7x (v7) which uses its own dynamic coordinates/partition scheme.
	if strings.Contains(lower, "tpu7") {
		return false
	}
	for _, family := range []string{"v4", "v5p", "ct4p", "ct5p"} {
		if strings.Contains(lower, family) {
			return true
		}
	}
	return false
}

var (
	// unmappedGPUMachinePrefixes lists GCE GPU series absent from machine_mappings.json.
	unmappedGPUMachinePrefixes = []string{"a5-", "a5x-"}
	// tpuAliasTokens mirrors extra TPU shorthand aliases recognized by pkg/orchestrator/gke's gceTPUFamilies.
	tpuAliasTokens = []string{"v5-lite", "v5lite", "v7x", "ironwood", "trillium"}
)

// IsKnownAccelerator reports whether computeType is a statically recognized TPU or GPU shorthand,
// accelerator label, or accelerator machine type.
func IsKnownAccelerator(computeType string) bool {
	lower := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(computeType)), "_", "-")
	if lower == "" {
		return false
	}
	return isDirectAcceleratorToken(lower) || isMappedAccelerator(lower)
}

func isDirectAcceleratorToken(lower string) bool {
	if IsTPU(lower) || strings.HasPrefix(lower, "nvidia-") {
		return true
	}
	for _, alias := range tpuAliasTokens {
		if lower == alias || strings.HasPrefix(lower, alias+"-") {
			return true
		}
	}
	for _, prefix := range unmappedGPUMachinePrefixes {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

func isMappedAccelerator(lower string) bool {
	mappings := GetMachineMappings()
	if _, ok := mappings.AcceleratorShorthandMap[lower]; ok {
		return true
	}
	base, _, hasDash := strings.Cut(lower, "-")
	basePrefix := base + "-"
	for k, mt := range mappings.AcceleratorShorthandMap {
		if strings.EqualFold(mt, lower) || strings.HasPrefix(strings.ToLower(k), basePrefix) {
			return true
		}
	}
	for family, label := range mappings.MachineFamilyToLabelMap {
		if matchesMappedFamily(lower, base, hasDash, family, label) {
			return true
		}
	}
	return false
}

func matchesMappedFamily(lower, base string, hasDash bool, family, label string) bool {
	familyLower := strings.ToLower(family)
	if lower == familyLower || strings.HasPrefix(lower, familyLower+"-") || strings.EqualFold(label, lower) {
		return true
	}
	familySeries, _, familyHasDash := strings.Cut(familyLower, "-")
	return hasDash && familyHasDash && base == familySeries
}
