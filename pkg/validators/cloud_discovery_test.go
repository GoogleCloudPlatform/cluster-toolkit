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

package validators

import (
	"errors"
	"strings"
	"testing"

	"hpc-toolkit/pkg/config"

	"github.com/zclconf/go-cty/cty"
)

func TestIsDisabledNodePool(t *testing.T) {
	zero, one := cty.NumberIntVal(0), cty.NumberIntVal(1)
	for name, tc := range map[string]struct {
		settings map[string]cty.Value
		want     bool
	}{
		"both zero":         {map[string]cty.Value{"num_node_pools": zero, "num_slices": zero}, true},
		"one node pool":     {map[string]cty.Value{"num_node_pools": one, "num_slices": zero}, false},
		"one slice":         {map[string]cty.Value{"num_node_pools": zero, "num_slices": one}, false},
		"num_slices unset":  {map[string]cty.Value{"num_node_pools": zero}, false}, // Defaults to 1.
		"num_slices null":   {map[string]cty.Value{"num_node_pools": zero, "num_slices": cty.NullVal(cty.Number)}, false},
		"unknown count":     {map[string]cty.Value{"num_node_pools": cty.UnknownVal(cty.Number), "num_slices": zero}, false},
		"not a node pool":   {map[string]cty.Value{"machine_type": cty.StringVal("n2-standard-2")}, false},
		"non-numeric count": {map[string]cty.Value{"num_node_pools": cty.StringVal("none"), "num_slices": zero}, false},
	} {
		t.Run(name, func(t *testing.T) {
			m := config.Module{Settings: config.NewDict(tc.settings)}
			if got := isDisabledNodePool(config.Blueprint{}, &m); got != tc.want {
				t.Errorf("isDisabledNodePool = %v, want %v", got, tc.want)
			}
		})
	}
}

// With Agent Sandbox off, its node pools must not fail a zone that has no N4 machines.
func TestZoneChecksSkipDisabledSandboxPools(t *testing.T) {
	for name, enabled := range map[string]bool{"disabled": false, "enabled": true} {
		t.Run(name, func(t *testing.T) {
			bp, _, err := config.NewBlueprint("../../examples/gke-rl-tpu/gke-rl-tpu.yaml")
			if err != nil {
				t.Fatal(err)
			}
			bp.Vars = bp.Vars.
				With("zone", cty.StringVal("zone-without-n4")).
				With("pathways_cpu_node_pool_machine_type", cty.StringVal("n2-highmem-80")).
				With("enable_agent_sandbox", cty.BoolVal(enabled))

			checked := map[string]bool{}
			err = validateSettingsInModules(bp, "zone-without-n4", "demo-proj", "machine_type", "machine type", "test_machine_type_in_zone",
				func(_, machineType, _ string) error {
					checked[machineType] = true
					if strings.HasPrefix(machineType, "n4-") {
						return errors.New("not available")
					}
					return nil
				})
			if !checked["tpu7x-standard-4t"] {
				t.Error("the TPU node pools were not checked")
			}
			if !enabled {
				if err != nil {
					t.Errorf("disabled sandbox pools were checked: %v", err)
				}
				return
			}
			for _, pool := range []string{"sandbox-controller-pool", "sandbox-worker-pool"} {
				if err == nil || !strings.Contains(err.Error(), pool) {
					t.Errorf("want an error for %s, got %v", pool, err)
				}
			}
		})
	}
}
