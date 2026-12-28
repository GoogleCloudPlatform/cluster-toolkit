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

// Sandboxes live in their own namespace, and only RL jobs in the workload namespace use them.
func TestGKERLTPUSandboxManifests(t *testing.T) {
	rendered, err := renderTemplateFile("../examples/gke-rl-tpu/sandbox-rbac.yaml.tftpl", cty.ObjectVal(map[string]cty.Value{
		"sandbox_namespace": cty.StringVal("rl-sandboxes"), "workload_namespace": cty.StringVal("rl"),
		"workload_identity_sa": cty.StringVal("workload-identity-k8s-sa"), "node_cidr": cty.StringVal("192.168.0.0/18"),
	}))
	if err != nil {
		t.Fatal(err)
	}
	docs := map[string]map[string]any{}
	for _, doc := range strings.Split(rendered.AsString(), "\n---") {
		var m map[string]any
		if err := yaml.Unmarshal([]byte(doc), &m); err != nil {
			t.Fatalf("invalid YAML: %v\n%s", err, doc)
		}
		kind, meta := m["kind"].(string), m["metadata"].(map[string]any)
		docs[kind+"/"+meta["name"].(string)] = m
		if kind != "Namespace" && kind != "ClusterRole" && meta["namespace"] != "rl-sandboxes" {
			t.Errorf("%s %s namespace = %v, want rl-sandboxes", kind, meta["name"], meta["namespace"])
		}
		if kind == "NetworkPolicy" && !reflect.DeepEqual(m["spec"].(map[string]any)["podSelector"], map[string]any{}) {
			t.Errorf("%s must apply to every pod in the namespace, got %#v", meta["name"], m["spec"])
		}
	}
	if docs["Namespace/rl-sandboxes"] == nil {
		t.Error("the sandbox namespace is not created")
	}

	wantSubjects := []any{map[string]any{"kind": "ServiceAccount", "name": "workload-identity-k8s-sa", "namespace": "rl"}}
	if got := docs["RoleBinding/sandbox-workload-binding"]["subjects"]; !reflect.DeepEqual(got, wantSubjects) {
		t.Errorf("RoleBinding subjects = %#v, want %#v", got, wantSubjects)
	}
	wantIngress := []any{map[string]any{
		"from": []any{
			map[string]any{"ipBlock": map[string]any{"cidr": "192.168.0.0/18"}},
			map[string]any{"namespaceSelector": map[string]any{"matchLabels": map[string]any{"kubernetes.io/metadata.name": "rl"}}},
		},
		"ports": []any{map[string]any{"protocol": "TCP", "port": 8000}},
	}}
	if got := docs["NetworkPolicy/sandbox-allow-rl-ingress"]["spec"].(map[string]any)["ingress"]; !reflect.DeepEqual(got, wantIngress) {
		t.Errorf("sandbox ingress = %#v, want %#v", got, wantIngress)
	}
}

func TestGKERLTPUKueueIgnoresSandboxNamespace(t *testing.T) {
	path := "../examples/gke-rl-tpu/kueue-helm-values.yaml.tftpl"
	layers, errs := evalKueueHCL(t, readKubectlApplyKueueHCL(t), kueueEvalInput{
		install: true, enablePathways: true, helmValuesPath: &path,
		helmValuesTemplateVar: map[string]cty.Value{"sandbox_namespace": cty.StringVal("rl-sandboxes")},
	})
	if len(errs) > 0 {
		t.Fatalf("unexpected validation errors: %v", errs)
	}
	cfg := decodeControllerManagerConfig(t, simulateHelmValuesMerge(t, layers))
	want := map[string]any{"matchExpressions": []any{map[string]any{
		"key": "kubernetes.io/metadata.name", "operator": "NotIn",
		"values": []any{"kube-system", "kueue-system", "rl-sandboxes"},
	}}}
	if got := cfg["managedJobsNamespaceSelector"]; !reflect.DeepEqual(got, want) {
		t.Errorf("managedJobsNamespaceSelector = %#v, want %#v", got, want)
	}
	if cfg["integrations"] == nil || cfg["waitForPodsReady"] == nil {
		t.Errorf("module defaults were lost: %#v", cfg)
	}
}
