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

package config

import (
	"fmt"
	"hpc-toolkit/pkg/hardware"

	"github.com/zclconf/go-cty/cty"
)

// MachineMappings is an alias to hardware.MachineMappings for backward compatibility.
type MachineMappings = hardware.MachineMappings

// GetMachineMappings returns the embedded machine_mappings.json table from pkg/hardware.
func GetMachineMappings() *MachineMappings {
	return hardware.GetMachineMappings()
}

// ExpandClusterAutoscaling intercepts the cluster_autoscaling variable,
// parses machine_type in Go, and injects internal variables for maximum chips and accelerator type.
type cachedAcceleratorInfo struct {
	acceleratorCount int
	acceleratorType  string
}

func ExpandClusterAutoscaling(bp Blueprint, mod *Module) error {
	caMap, limitsVal, ok, err := validateAndGetLimits(bp, mod)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}

	// Inject the embedded JSON string directly
	mod.Settings = mod.Settings.With("machine_mappings_json", cty.StringVal(hardware.MachineMappingsJSON()))

	it := limitsVal.ElementIterator()
	var newLimits []cty.Value
	accCache := make(map[string]cachedAcceleratorInfo)

	for it.Next() {
		_, resVal := it.Element()
		processedLimit, ok, err := processAutoscalingLimit(resVal, bp, mod, accCache)
		if err != nil {
			return err
		}
		if ok {
			newLimits = append(newLimits, processedLimit)
		}
	}

	if len(newLimits) > 0 {
		caMap["limits"] = cty.ListVal(newLimits)
	} else {
		caMap["limits"] = cty.ListValEmpty(limitsVal.Type().ElementType())
	}
	mod.Settings = mod.Settings.With("cluster_autoscaling", cty.ObjectVal(caMap))

	return nil
}

func validateAndGetLimits(bp Blueprint, mod *Module) (map[string]cty.Value, cty.Value, bool, error) {
	if !mod.Settings.Has("cluster_autoscaling") {
		return nil, cty.Value{}, false, nil
	}

	caVal, err := bp.Eval(mod.Settings.Get("cluster_autoscaling"))
	if err != nil || !caVal.IsKnown() || caVal.IsNull() {
		return nil, cty.Value{}, false, err
	}

	if !caVal.Type().IsObjectType() {
		return nil, cty.Value{}, false, nil
	}

	caMap := caVal.AsValueMap()

	limitsVal, ok := caMap["limits"]
	if !ok || limitsVal.IsNull() || !limitsVal.IsKnown() {
		return nil, cty.Value{}, false, nil
	}

	return caMap, limitsVal, true, nil
}

func processAutoscalingLimit(resVal cty.Value, bp Blueprint, mod *Module, accCache map[string]cachedAcceleratorInfo) (cty.Value, bool, error) {
	if !resVal.Type().IsObjectType() {
		return cty.Value{}, false, nil
	}
	resMap := resVal.AsValueMap()

	if rtVal, ok := resMap["autoprovisioning_resource_type"]; ok && !rtVal.IsNull() && rtVal.IsKnown() {
		return cty.ObjectVal(resMap), true, nil
	}

	mtVal, ok := resMap["autoprovisioning_machine_type"]
	if !ok || mtVal.IsNull() || !mtVal.IsKnown() {
		return cty.Value{}, false, nil
	}
	machineType := mtVal.AsString()

	maxCount, maxCountPassed := extractMaxCount(resMap)
	var acceleratorsPerVM int
	var accType string

	if cached, exists := accCache[machineType]; exists {
		acceleratorsPerVM = cached.acceleratorCount
		accType = cached.acceleratorType
	} else {
		var err error
		acceleratorsPerVM, accType, err = getAcceleratorCountAndType(machineType, bp, mod)
		if err != nil {
			return cty.Value{}, false, err
		}
		accCache[machineType] = cachedAcceleratorInfo{acceleratorCount: acceleratorsPerVM, acceleratorType: accType}
	}

	if acceleratorsPerVM == 0 {
		return cty.Value{}, false, fmt.Errorf("machine type %s does not support accelerators and cannot be used in autoscaling limits", machineType)
	}

	var totalAccelerators int
	var err error
	if maxCountPassed {
		totalAccelerators, err = validateAndExtractTotalAccelerators(maxCount, acceleratorsPerVM, machineType)
		if err != nil {
			return cty.Value{}, false, err
		}
	} else {
		totalAccelerators = 1000
	}

	resMap["autoprovisioning_max_count"] = cty.NumberIntVal(int64(totalAccelerators))
	resMap["autoprovisioning_resource_type"] = cty.StringVal(accType)
	return cty.ObjectVal(resMap), true, nil
}

func extractMaxCount(resMap map[string]cty.Value) (int, bool) {
	if mcVal, ok := resMap["autoprovisioning_max_count"]; ok && !mcVal.IsNull() && mcVal.IsKnown() {
		if mcVal.Type() == cty.Number {
			f, _ := mcVal.AsBigFloat().Float64()
			return int(f), true
		}
	}
	return 0, false
}

func validateAndExtractTotalAccelerators(maxCount int, acceleratorsPerVM int, machineType string) (int, error) {
	if maxCount <= 0 {
		return 0, fmt.Errorf("autoprovisioning_max_count must be greater than 0 for machine type %s, got %d", machineType, maxCount)
	}
	if maxCount%acceleratorsPerVM != 0 {
		return 0, fmt.Errorf("autoprovisioning_max_count (%d) for machine type %s must be a multiple of its native capacity (%d)", maxCount, machineType, acceleratorsPerVM)
	}
	return maxCount, nil
}

func getAcceleratorCountAndType(machineType string, bp Blueprint, mod *Module) (int, string, error) {
	modCopy := *mod
	modCopy.Settings = mod.Settings.With("machine_type", cty.StringVal(machineType))

	data, err := GetOutputConfig(&modCopy, bp)
	if err != nil {
		return 0, "", err
	}

	if acc, ok := data.GPUs[machineType]; ok {
		return acc.Count, acc.Type, nil
	} else if acc, ok := data.TPUs[machineType]; ok {
		return acc.Count, machineType, nil
	}

	return 0, "", nil
}
