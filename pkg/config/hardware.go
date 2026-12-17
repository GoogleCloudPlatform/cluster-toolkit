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
	"hpc-toolkit/pkg/hardware"

	"github.com/zclconf/go-cty/cty"
)

// Re-exports of static hardware/topology tables and helpers from pkg/hardware for
// existing callers in pkg/config, pkg/orchestrator/gke, and cmd/.
var (
	TopologyRegex        = hardware.TopologyRegex
	ValidGPUAccelerators = hardware.ValidGPUAccelerators
)

func StripTwistedTopology(topology string) (string, bool) {
	return hardware.StripTwistedTopology(topology)
}

func ValidateTPU7xTwistedTopology(topology, machineType string) (string, error) {
	return hardware.ValidateTPU7xTwistedTopology(topology, machineType)
}

func AcceleratorsPerVM(machineType string) int {
	return hardware.AcceleratorsPerVM(machineType)
}

func CalculateAcceleratorNodes(machineType, topology string, acceleratorsPerVM int) (int, error) {
	return hardware.CalculateAcceleratorNodes(machineType, topology, acceleratorsPerVM)
}

func ResolveMachineType(acceleratorType string) string {
	return hardware.ResolveMachineType(acceleratorType)
}

func IsTPU(acceleratorType string) bool {
	return hardware.IsTPU(acceleratorType)
}

func GetCandidatesForShorthand(shorthand string) []string {
	return hardware.GetCandidatesForShorthand(shorthand)
}

func ResolveTopologyForChips(computeType string, machineType string) (string, error) {
	return hardware.ResolveTopologyForChips(computeType, machineType)
}

func DefaultTopologyForChips(machineType string, totalChips int) (string, bool) {
	return hardware.DefaultTopologyForChips(machineType, totalChips)
}

func ValidateHardwareRequest(machineType, topology string) error {
	return hardware.ValidateHardwareRequest(machineType, topology)
}

func Validate3DTopology(topology string, machineType string, dynamicSlicingCheck bool) error {
	return hardware.Validate3DTopology(topology, machineType, dynamicSlicingCheck)
}

func CheckTopologyContainment(requested, container string, accelType string) (bool, error) {
	return hardware.CheckTopologyContainment(requested, container, accelType)
}

func Is3DTorusTPU(machineType string) bool {
	return hardware.Is3DTorusTPU(machineType)
}

func IsKnownAccelerator(computeType string) bool {
	return hardware.IsKnownAccelerator(computeType)
}

func evalString(bp Blueprint, val cty.Value) (string, bool) {
	ev, err := bp.Eval(val)
	if err != nil || ev == cty.NilVal || ev.IsNull() || !ev.IsKnown() {
		return "", false
	}
	ev, _ = ev.Unmark()
	if ev.Type() == cty.String {
		return ev.AsString(), true
	}
	return "", false
}

func getStringSetting(bp Blueprint, d Dict, path string) (string, bool) {
	if val, ok := getNestedSetting(d, bp, path); ok {
		return evalString(bp, val)
	}
	return "", false
}

// ExtractTopology extracts the TPU topology string from the given module settings or placement policy.
func ExtractTopology(bp Blueprint, mod *Module) (string, bool) {
	if str, ok := getStringSetting(bp, mod.Settings, "tpu_topology"); ok {
		return str, true
	}
	if str, ok := getStringSetting(bp, mod.Settings, "placement_policy.tpu_topology"); ok {
		return str, true
	}
	return extractTopologyFromWorkloadPolicy(bp, mod)
}

func extractTopologyFromWorkloadPolicy(bp Blueprint, mod *Module) (string, bool) {
	if topo, ok := getStringSetting(bp, mod.Settings, "workload_policy.accelerator_topology"); ok {
		return topo, true
	}
	for _, u := range mod.Use {
		usedMod, err := bp.Module(u)
		if err != nil {
			continue
		}
		if topo, ok := getStringSetting(bp, usedMod.Settings, "workload_policy.accelerator_topology"); ok {
			return topo, true
		}
	}
	return "", false
}

func rejectTwistedDeployTopology(modID ModuleID, topology, machineType string, hasMachineType, useNeutralMsg bool) error {
	base, isTwisted := hardware.StripTwistedTopology(topology)
	if !isTwisted {
		return nil
	}
	if hasMachineType {
		if _, err := hardware.ValidateTPU7xTwistedTopology(topology, machineType); err != nil {
			return err
		}
	} else if err := hardware.ValidateTPU7xTwistedBaseShape(topology, base); err != nil {
		return err
	}
	if useNeutralMsg {
		return fmt.Errorf("twisted topology %q cannot be configured on module %q during deployment; configure an untwisted base topology (twisted torus topologies require GKE TPU 7x dynamic slicing at job submission time)", topology, modID)
	}
	normTopo := base + hardware.TwistedTopologySuffix
	return fmt.Errorf("twisted topology %q cannot be configured on cluster module %q during deployment; deploy untwisted 4x4x4 TPU 7x cubes with dynamic slicing enabled and request %q via 'gcluster job submit --topology=%s'", topology, modID, normTopo, normTopo)
}

func evalBoolTrue(bp Blueprint, mod *Module, key string) bool {
	if !mod.Settings.Has(key) {
		return false
	}
	val, err := bp.Eval(mod.Settings.Get(key))
	if err != nil || val == cty.NilVal || val.IsNull() || !val.IsKnown() {
		return false
	}
	val, _ = val.Unmark()
	return val.Type() == cty.Bool && val.True()
}

func validateNoTwistedDeployTopology(bp Blueprint, mod *Module, mtStr string, hasMachineType bool) error {
	directChecks := []struct {
		path    string
		neutral bool
	}{
		{path: "tpu_topology", neutral: false},
		{path: "placement_policy.tpu_topology", neutral: false},
		{path: "workload_policy.accelerator_topology", neutral: !hasMachineType},
		{path: "accelerator_topology", neutral: true},
	}
	for _, chk := range directChecks {
		if topo, ok := getStringSetting(bp, mod.Settings, chk.path); ok {
			if err := rejectTwistedDeployTopology(mod.ID, topo, mtStr, hasMachineType, chk.neutral); err != nil {
				return err
			}
		}
	}
	for _, u := range mod.Use {
		usedMod, err := bp.Module(u)
		if err != nil {
			continue
		}
		if topo, ok := getStringSetting(bp, usedMod.Settings, "workload_policy.accelerator_topology"); ok {
			if err := rejectTwistedDeployTopology(mod.ID, topo, mtStr, hasMachineType, false); err != nil {
				return err
			}
		}
	}
	return nil
}

// expandHardwareSettings automatically infers missing hardware settings
// such as static_node_count for TPUs based on machine_type and tpu_topology.
func expandHardwareSettings(bp Blueprint, mod *Module) error {
	mtStr, hasMachineType := getStringSetting(bp, mod.Settings, "machine_type")
	if err := validateNoTwistedDeployTopology(bp, mod, mtStr, hasMachineType); err != nil {
		return err
	}

	tpuTopologyStr, hasTopology := ExtractTopology(bp, mod)
	// Only auto-calculate if static_node_count is missing.
	if mod.Settings.Has("static_node_count") || !hasTopology || !hasMachineType {
		return nil
	}

	if !hardware.IsTPU(mtStr) || evalBoolTrue(bp, mod, "enable_flex_start") {
		return nil
	}

	nodes, err := hardware.CalculateAcceleratorNodes(mtStr, tpuTopologyStr, 0)
	if err != nil {
		return fmt.Errorf("failed to automatically calculate static_node_count for module %q: %w", mod.ID, err)
	}

	mod.Settings = mod.Settings.With("static_node_count", cty.NumberIntVal(int64(nodes)))

	return nil
}
