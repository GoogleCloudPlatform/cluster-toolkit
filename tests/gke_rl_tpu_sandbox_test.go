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

package tests

import (
	"os"
	"reflect"
	"strings"
	"testing"

	"hpc-toolkit/pkg/config"
	"hpc-toolkit/pkg/sourcereader"
	"hpc-toolkit/pkg/validators"

	"github.com/hashicorp/hcl/v2"
	"github.com/zclconf/go-cty/cty"
	"gopkg.in/yaml.v3"
)

func TestGKERLTPUSandboxExpand(t *testing.T) {
	origFS := sourcereader.ModuleFS
	sourcereader.ModuleFS = os.DirFS("..").(sourcereader.BaseFS)
	t.Cleanup(func() { sourcereader.ModuleFS = origFS })
	t.Setenv("GHPC_MOCK_MACHINE_CONFIG", `{"tpus":{"tpu7x-standard-4t":{"count":4}},"cpus":{"tpu7x-standard-4t":{"count":192}}}`)
	t.Setenv("GCLUSTER_AIR_GAPPED", "true")

	for name, enabled := range map[string]bool{"disabled": false, "enabled": true} {
		t.Run(name, func(t *testing.T) {
			bp, _, err := config.NewBlueprint("../examples/gke-rl-tpu/gke-rl-tpu.yaml")
			if err != nil {
				t.Fatal(err)
			}
			for k, v := range map[string]cty.Value{
				"project_id": cty.StringVal("demo-proj"), "region": cty.StringVal("us-central1"),
				"zone": cty.StringVal("us-central1-c"), "authorized_cidr": cty.StringVal("10.0.0.0/32"),
				"enable_agent_sandbox": cty.BoolVal(enabled),
			} {
				bp.Vars = bp.Vars.With(k, v)
			}
			for _, v := range []string{
				"test_project_exists", "test_apis_enabled", "test_region_exists", "test_zone_exists",
				"test_zone_in_region", "test_machine_type_in_zone", "test_disk_type_in_zone",
			} {
				bp.SkipValidator(v)
			}
			if err := bp.Expand(); err != nil {
				t.Fatalf("Expand: %v", err)
			}
			if err := validators.Execute(bp); err != nil {
				t.Fatalf("validators.Execute: %v", err)
			}

			wantPools := int64(0)
			if enabled {
				wantPools = 1
			}
			for _, id := range []config.ModuleID{"sandbox-controller-pool", "sandbox-worker-pool"} {
				mod, err := bp.Module(id)
				if err != nil {
					t.Fatal(err)
				}
				for setting, want := range map[string]int64{"num_node_pools": wantPools, "num_slices": 0} {
					got, err := bp.Eval(mod.Settings.Get(setting))
					if err != nil {
						t.Fatalf("%s.%s: %v", id, setting, err)
					}
					if !got.RawEquals(cty.NumberIntVal(want)) {
						t.Errorf("%s.%s = %#v, want %d", id, setting, got, want)
					}
				}
			}
		})
	}
}

// The sandbox node pools are created with a count of 0 when Agent Sandbox is disabled.
func TestGKENodePoolTaintsWithNoPools(t *testing.T) {
	var expr hcl.Expression
	for _, block := range parseHCLFile(t, "../modules/compute/gke-node-pool/outputs.tf").Blocks {
		if attr, ok := block.Body.Attributes["taints"]; ok && block.Type == "locals" {
			expr = attr.Expr
		}
	}
	if expr == nil {
		t.Fatal("local.taints not found in gke-node-pool outputs.tf")
	}
	pool := cty.ObjectVal(map[string]cty.Value{"node_config": cty.TupleVal([]cty.Value{
		cty.ObjectVal(map[string]cty.Value{"taint": cty.TupleVal([]cty.Value{cty.StringVal("workload")})}),
	})})
	for want, pools := range []cty.Value{cty.EmptyTupleVal, cty.TupleVal([]cty.Value{pool})} {
		got, diags := expr.Value(&hcl.EvalContext{
			Functions: kueuePureEvalFunctions(),
			Variables: map[string]cty.Value{"local": cty.ObjectVal(map[string]cty.Value{"all_node_pools": pools})},
		})
		if diags.HasErrors() {
			t.Fatalf("evaluating local.taints with %d pools: %v", want, diags)
		}
		if got.LengthInt() != want {
			t.Errorf("local.taints with %d pools = %#v", want, got)
		}
	}
}

func TestGKERLTPUSandboxRBACSubjects(t *testing.T) {
	rendered, err := renderTemplateFile("../examples/gke-rl-tpu/sandbox-rbac.yaml.tftpl", cty.ObjectVal(map[string]cty.Value{
		"namespace": cty.StringVal("rl"), "workload_identity_sa": cty.StringVal("workload-identity-k8s-sa"),
	}))
	if err != nil {
		t.Fatal(err)
	}
	var subjects []any
	for _, doc := range strings.Split(rendered.AsString(), "\n---") {
		var m map[string]any
		if err := yaml.Unmarshal([]byte(doc), &m); err != nil {
			t.Fatalf("invalid YAML: %v\n%s", err, doc)
		}
		if m["kind"] == "RoleBinding" {
			subjects = m["subjects"].([]any)
		}
	}
	want := []any{map[string]any{"kind": "ServiceAccount", "name": "workload-identity-k8s-sa", "namespace": "rl"}}
	if !reflect.DeepEqual(subjects, want) {
		t.Errorf("RoleBinding subjects = %#v, want %#v", subjects, want)
	}
}
