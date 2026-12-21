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
	"strings"
	"testing"

	"github.com/zclconf/go-cty/cty"
)

func TestExtractTopology(t *testing.T) {
	bp := Blueprint{}

	mod1 := &Module{
		Settings: Dict{}.With("tpu_topology", cty.StringVal("4x4x4")),
	}
	if topo, ok := ExtractTopology(bp, mod1); !ok || topo != "4x4x4" {
		t.Errorf("expected 4x4x4, got %v (ok=%v)", topo, ok)
	}

	// Test placement_policy with 3D topology
	pp3D := cty.ObjectVal(map[string]cty.Value{"tpu_topology": cty.StringVal("2x2x2")})
	mod2 := &Module{
		Settings: Dict{}.With("placement_policy", pp3D),
	}
	if topo, ok := ExtractTopology(bp, mod2); !ok || topo != "2x2x2" {
		t.Errorf("expected 2x2x2, got %v (ok=%v)", topo, ok)
	}

	// Test placement_policy with 2D topology
	pp2D := cty.ObjectVal(map[string]cty.Value{"tpu_topology": cty.StringVal("4x4")})
	mod4 := &Module{
		Settings: Dict{}.With("placement_policy", pp2D),
	}
	if topo, ok := ExtractTopology(bp, mod4); !ok || topo != "4x4" {
		t.Errorf("expected 4x4 from placement_policy, got %v (ok=%v)", topo, ok)
	}

	mod3 := &Module{
		Settings: Dict{},
	}
	if topo, ok := ExtractTopology(bp, mod3); ok {
		t.Errorf("expected false, got %v", topo)
	}
}

func TestExtractTopologyFromWorkloadPolicy(t *testing.T) {
	// Test check used modules for workload_policy (2D topology)
	wpMod2D := Module{
		ID:       "wp2d",
		Settings: Dict{}.With("workload_policy", cty.ObjectVal(map[string]cty.Value{"accelerator_topology": cty.StringVal("4x4")})),
	}
	bpTest2D := Blueprint{
		Groups: []Group{
			{
				Modules: []Module{wpMod2D},
			},
		},
	}
	modUse2D := &Module{
		Use:      []ModuleID{"wp2d"},
		Settings: Dict{},
	}
	if topo, ok := extractTopologyFromWorkloadPolicy(bpTest2D, modUse2D); !ok || topo != "4x4" {
		t.Errorf("expected 4x4 from workload_policy, got %v (ok=%v)", topo, ok)
	}

	// Test check used modules for workload_policy (3D topology)
	wpMod3D := Module{
		ID:       "wp3d",
		Settings: Dict{}.With("workload_policy", cty.ObjectVal(map[string]cty.Value{"accelerator_topology": cty.StringVal("2x2x1")})),
	}
	bpTest := Blueprint{
		Groups: []Group{
			{
				Modules: []Module{wpMod3D},
			},
		},
	}

	modUse3D := &Module{
		Use:      []ModuleID{"wp3d"},
		Settings: Dict{},
	}
	if topo, ok := extractTopologyFromWorkloadPolicy(bpTest, modUse3D); !ok || topo != "2x2x1" {
		t.Errorf("expected 2x2x1 from workload_policy, got %v (ok=%v)", topo, ok)
	}

	// Test check used modules for workload_policy without topology
	wpModNoTopo := Module{
		ID:       "wp_no_topo",
		Settings: Dict{}.With("workload_policy", cty.ObjectVal(map[string]cty.Value{"type": cty.StringVal("HIGH_THROUGHPUT")})),
	}
	bpTestNoTopo := Blueprint{
		Groups: []Group{
			{
				Modules: []Module{wpModNoTopo},
			},
		},
	}
	modUseNoTopo := &Module{
		Use:      []ModuleID{"wp_no_topo"},
		Settings: Dict{},
	}
	if topo, ok := extractTopologyFromWorkloadPolicy(bpTestNoTopo, modUseNoTopo); ok {
		t.Errorf("expected false when workload_policy lacks topology, got %v", topo)
	}

}

func TestExpandHardwareSettings(t *testing.T) {
	bp := Blueprint{}

	mod1 := &Module{
		Settings: Dict{}.
			With("static_node_count", cty.NumberIntVal(10)).
			With("machine_type", cty.StringVal("ct6e-standard-4t")).
			With("tpu_topology", cty.StringVal("2x2")),
	}
	err := expandHardwareSettings(bp, mod1)
	if err != nil {
		t.Errorf("expected no error, got %v", err)
	}
	count, _ := mod1.Settings.Get("static_node_count").AsBigFloat().Int64()
	if count != 10 {
		t.Errorf("expected static_node_count 10, got %d", count)
	}

	mod2 := &Module{
		Settings: Dict{}.
			With("machine_type", cty.StringVal("ct6e-standard-4t")).
			With("tpu_topology", cty.StringVal("2x2")),
	}
	err = expandHardwareSettings(bp, mod2)
	if err != nil {
		t.Errorf("expected no error, got %v", err)
	}
	count2, _ := mod2.Settings.Get("static_node_count").AsBigFloat().Int64()
	if count2 != 1 {
		t.Errorf("expected static_node_count 1, got %d", count2)
	}

	mod3 := &Module{
		Settings: Dict{}.
			With("machine_type", cty.StringVal("ct5lp-hightpu-8t")).
			With("tpu_topology", cty.StringVal("8x16")),
	}
	err = expandHardwareSettings(bp, mod3)
	if err != nil {
		t.Errorf("expected no error, got %v", err)
	}
	count3, _ := mod3.Settings.Get("static_node_count").AsBigFloat().Int64()
	if count3 != 16 {
		t.Errorf("expected static_node_count 16, got %d", count3)
	}

	// Test that it skips non-TPU machine types
	mod4 := &Module{
		Settings: Dict{}.
			With("machine_type", cty.StringVal("n2-standard-2")).
			With("tpu_topology", cty.StringVal("2x2")),
	}
	err = expandHardwareSettings(bp, mod4)
	if err != nil {
		t.Errorf("expected no error, got %v", err)
	}
	if mod4.Settings.Has("static_node_count") {
		t.Errorf("expected static_node_count NOT to be set for non-TPU machine type")
	}

	// Test that it skips Flex Start pools
	mod5 := &Module{
		Settings: Dict{}.
			With("machine_type", cty.StringVal("ct6e-standard-4t")).
			With("tpu_topology", cty.StringVal("2x2")).
			With("enable_flex_start", cty.BoolVal(true)),
	}
	err = expandHardwareSettings(bp, mod5)
	if err != nil {
		t.Errorf("expected no error, got %v", err)
	}
	if mod5.Settings.Has("static_node_count") {
		t.Errorf("expected static_node_count NOT to be set when enable_flex_start is true")
	}
}

func TestExpandHardwareSettings_RejectsTwistedOnDeploy(t *testing.T) {
	wpMod := Module{
		ID: "tpu-workload-policy",
		Settings: Dict{}.With("workload_policy", cty.ObjectVal(map[string]cty.Value{
			"accelerator_topology": cty.StringVal("4x4x8_twisted"),
		})),
	}

	tests := []struct {
		name         string
		bp           Blueprint
		mod          *Module
		wantContains string
		wantAbsent   string
	}{
		{
			name: "direct_tpu_topology",
			mod: &Module{
				ID: "tpu-pool",
				Settings: Dict{}.
					With("machine_type", cty.StringVal("tpu7x-standard-4t")).
					With("tpu_topology", cty.StringVal("4x4x8_twisted")).
					With("static_node_count", cty.NumberIntVal(32)),
			},
			wantContains: "gcluster job submit --topology=4x4x8_twisted",
		},
		{
			name: "placement_policy_tpu_topology",
			mod: &Module{
				ID: "tpu-pool",
				Settings: Dict{}.
					With("machine_type", cty.StringVal("tpu7x-standard-4t")).
					With("placement_policy", cty.ObjectVal(map[string]cty.Value{
						"tpu_topology": cty.StringVal("4x4x8_twisted"),
					})),
			},
			wantContains: "cannot be configured on cluster module",
		},
		{
			name: "workload_policy_via_use",
			bp:   Blueprint{Groups: []Group{{Modules: []Module{wpMod}}}},
			mod: &Module{
				ID:       "tpu-pool",
				Use:      []ModuleID{"tpu-workload-policy"},
				Settings: Dict{}.With("machine_type", cty.StringVal("tpu7x-standard-4t")),
			},
			wantContains: "cannot be configured on cluster module",
		},
		{
			name: "workload_policy_direct_on_module",
			mod: &Module{
				ID: "tpu-resource-policy",
				Settings: Dict{}.With("workload_policy", cty.ObjectVal(map[string]cty.Value{
					"accelerator_topology": cty.StringVal("4x4x8_twisted"),
				})),
			},
			wantContains: "cannot be configured on module",
			wantAbsent:   "gcluster job submit",
		},
		{
			name: "placement_policy_with_sibling_module_ref",
			mod: &Module{
				ID: "tpu-pool",
				Settings: Dict{}.
					With("machine_type", cty.StringVal("tpu7x-standard-4t")).
					With("placement_policy", cty.ObjectVal(map[string]cty.Value{
						"name":         ModuleRef("rp", "name").AsValue(),
						"tpu_topology": cty.StringVal("4x4x8_twisted"),
					})),
			},
			wantContains: "cannot be configured on cluster module",
		},
		{
			name: "workload_policy_with_global_ref",
			bp: Blueprint{
				Vars: Dict{}.With("twisted_topo", cty.StringVal("4x4x8_twisted")),
			},
			mod: &Module{
				ID: "tpu-pool",
				Settings: Dict{}.
					With("machine_type", cty.StringVal("tpu7x-standard-4t")).
					With("workload_policy", cty.ObjectVal(map[string]cty.Value{
						"name":                 ModuleRef("rp", "name").AsValue(),
						"accelerator_topology": GlobalRef("twisted_topo").AsValue(),
					})),
			},
			wantContains: "cannot be configured on cluster module",
		},
		{
			name: "untwisted_tpu_topology_does_not_mask_twisted_placement_policy",
			mod: &Module{
				ID: "tpu-pool",
				Settings: Dict{}.
					With("machine_type", cty.StringVal("tpu7x-standard-4t")).
					With("tpu_topology", cty.StringVal("4x4x4")).
					With("placement_policy", cty.ObjectVal(map[string]cty.Value{
						"tpu_topology": cty.StringVal("4x4x8_twisted"),
					})),
			},
			wantContains: "cannot be configured on cluster module",
		},
		{
			name: "slurm_accelerator_topology_direct",
			mod: &Module{
				ID: "tpu-nodeset",
				Settings: Dict{}.
					With("machine_type", cty.StringVal("tpu7x-standard-4t")).
					With("accelerator_topology", cty.StringVal("4x4x8_twisted")),
			},
			wantContains: "require GKE TPU 7x dynamic slicing",
			wantAbsent:   "gcluster job submit",
		},
		{
			name: "single_chip_tpu7x_1t_returns_4chip_error",
			mod: &Module{
				ID: "tpu-pool",
				Settings: Dict{}.
					With("machine_type", cty.StringVal("tpu7x-standard-1t")).
					With("tpu_topology", cty.StringVal("4x4x8_twisted")),
			},
			wantContains: "TPU 7x 4-chip machine types",
			wantAbsent:   "gcluster job submit",
		},
		{
			name: "invalid_shape_returns_validation_error_not_broken_cli_hint",
			mod: &Module{
				ID: "tpu-pool",
				Settings: Dict{}.
					With("machine_type", cty.StringVal("tpu7x-standard-4t")).
					With("tpu_topology", cty.StringVal("4x4x4_twisted")),
			},
			wantContains: "not a supported twisted torus shape",
			wantAbsent:   "gcluster job submit",
		},
		{
			name: "wrong_machine_type_returns_tpu7x_only_error",
			mod: &Module{
				ID: "v6e-pool",
				Settings: Dict{}.
					With("machine_type", cty.StringVal("ct6e-standard-4t")).
					With("tpu_topology", cty.StringVal("4x8_twisted")),
			},
			wantContains: "only supported on TPU 7x",
			wantAbsent:   "gcluster job submit",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := expandHardwareSettings(tc.bp, tc.mod)
			if err == nil || !strings.Contains(err.Error(), tc.wantContains) {
				t.Fatalf("expandHardwareSettings() err = %v, want substring %q", err, tc.wantContains)
			}
			if tc.wantAbsent != "" && strings.Contains(err.Error(), tc.wantAbsent) {
				t.Errorf("expandHardwareSettings() err unexpectedly contains %q: %v", tc.wantAbsent, err)
			}
		})
	}
}

func TestExpandHardwareSettings_UntwistedSlurmAcceleratorTopologyNoStaticNodeCount(t *testing.T) {
	untwistedMod := &Module{
		ID: "tpu-nodeset",
		Settings: Dict{}.
			With("machine_type", cty.StringVal("tpu7x-standard-4t")).
			With("accelerator_topology", cty.StringVal("2x4x4")),
	}
	if err := expandHardwareSettings(Blueprint{}, untwistedMod); err != nil {
		t.Fatalf("unexpected error for untwisted Slurm accelerator_topology: %v", err)
	}
	if untwistedMod.Settings.Has("static_node_count") {
		t.Errorf("expandHardwareSettings should not inject static_node_count for accelerator_topology-only modules")
	}
}

func TestExpandHardwareSettings_TypedNullPoliciesDoNotPanic(t *testing.T) {
	nullPP := cty.NullVal(cty.Object(map[string]cty.Type{"tpu_topology": cty.String}))
	nullWP := cty.NullVal(cty.Object(map[string]cty.Type{"accelerator_topology": cty.String}))
	mod := &Module{
		ID: "tpu-pool",
		Settings: Dict{}.
			With("machine_type", cty.StringVal("tpu7x-standard-4t")).
			With("placement_policy", nullPP).
			With("workload_policy", nullWP),
	}
	if err := expandHardwareSettings(Blueprint{}, mod); err != nil {
		t.Fatalf("expandHardwareSettings() with typed-null policies returned error: %v", err)
	}
	if topo, ok := ExtractTopology(Blueprint{}, mod); ok || topo != "" {
		t.Errorf("ExtractTopology() with typed-null policies = (%q, %v), want (\"\", false)", topo, ok)
	}
}
