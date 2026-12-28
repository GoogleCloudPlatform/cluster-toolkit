// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package tests

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"hpc-toolkit/pkg/config"
	"hpc-toolkit/pkg/modulewriter"
	"hpc-toolkit/pkg/sourcereader"
	"hpc-toolkit/pkg/validators"

	"github.com/hashicorp/hcl/v2"
	"github.com/zclconf/go-cty/cty"
)

func TestGKERLTPUExpand(t *testing.T) {
	origFS := sourcereader.ModuleFS
	sourcereader.ModuleFS = os.DirFS("..").(sourcereader.BaseFS)
	t.Cleanup(func() { sourcereader.ModuleFS = origFS })
	t.Setenv("GHPC_MOCK_MACHINE_CONFIG", `{"tpus":{"tpu7x-standard-4t":{"count":4}},"cpus":{"tpu7x-standard-4t":{"count":192}}}`)
	t.Setenv("GCLUSTER_AIR_GAPPED", "true")

	for topology, wantNodes := range map[string]int64{"2x2x1": 1, "2x2x2": 2} {
		wantPolicy := "trainer-policy-id"
		if topology != "2x2x1" {
			wantPolicy = "rollout-policy-id"
		}
		t.Run(topology, func(t *testing.T) {
			bp, _, err := config.NewBlueprint("../examples/gke-rl-tpu/gke-rl-tpu.yaml")
			if err != nil {
				t.Fatal(err)
			}
			for k, v := range map[string]string{
				"project_id": "demo-proj", "region": "us-central1", "zone": "us-central1-c",
				"authorized_cidr": "10.0.0.0/32", "rollout_tpu_topology": topology,
			} {
				bp.Vars = bp.Vars.With(k, cty.StringVal(v))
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
			rollout, err := bp.Module("rollout-pool")
			if err != nil {
				t.Fatal(err)
			}
			if got := rollout.Settings.Get("static_node_count"); !got.RawEquals(cty.NumberIntVal(wantNodes)) {
				t.Errorf("rollout-pool static_node_count = %#v, want %d", got, wantNodes)
			}
			checkGKERLTPUDeployment(t, bp, wantNodes, wantPolicy)
		})
	}
}

// checkGKERLTPUDeployment writes the deployment folder and evaluates the generated Terraform,
// which covers staged files and the expressions that use module outputs.
func checkGKERLTPUDeployment(t *testing.T, bp config.Blueprint, wantNodes int64, wantPolicy string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "gke-rl-tpu")
	if err := modulewriter.WriteDeployment(bp, dir); err != nil {
		t.Fatalf("WriteDeployment: %v", err)
	}
	primary := filepath.Join(dir, "primary")
	vars := map[string]cty.Value{}
	for name, attr := range parseHCLFile(t, filepath.Join(primary, "terraform.tfvars")).Attributes {
		vars[name] = evalExpr(t, attr.Expr, nil)
	}
	vars["trainer_spot"] = cty.True // Differs from rollout_spot, to check that each pool uses its own.
	vars["rollout_reservation_affinity"] = cty.StringVal("rollout-reservation")
	policy := func(name string) cty.Value {
		return cty.ObjectVal(map[string]cty.Value{"placement_policy": cty.ObjectVal(map[string]cty.Value{"name": cty.StringVal(name)})})
	}
	pool := func(nodes int64) cty.Value {
		return cty.ObjectVal(map[string]cty.Value{
			"tpu_accelerator_type": cty.StringVal("tpu7x"), "total_static_node_count": cty.NumberIntVal(nodes), "tpu_chips_per_node": cty.NumberIntVal(4),
		})
	}
	ctx := &hcl.EvalContext{Variables: map[string]cty.Value{
		"var": cty.ObjectVal(vars),
		"module": cty.ObjectVal(map[string]cty.Value{
			"trainer_policy": policy("trainer-policy-id"), "rollout_policy": policy("rollout-policy-id"),
			"trainer-pool": pool(1), "rollout-pool": pool(2 * wantNodes),
		}),
	}}
	blocks := parseHCLFile(t, filepath.Join(primary, "main.tf")).Blocks
	eval := func(module, setting string) cty.Value {
		return evalExpr(t, findBlockAttribute(t, blocks, "module", setting, module), ctx)
	}

	assertRawEquals(t, "rollout placement policy", eval("rollout-pool", "placement_policy").GetAttr("name"), cty.StringVal(wantPolicy))
	for _, role := range []string{"trainer", "rollout"} {
		for _, setting := range []string{"spot", "reservation_affinity"} {
			assertRawEquals(t, role+" "+setting, eval(role+"-pool", setting), vars[role+"_"+setting])
		}
		assertRawEquals(t, role+" rl-role label", eval(role+"-pool", "kubernetes_labels").AsValueMap()["rl-role"], cty.StringVal(role))
	}
	kueue := eval("workload-manager-install", "kueue")
	templateVars := kueue.GetAttr("config_template_vars")
	assertRawEquals(t, "trainer_quota", templateVars.GetAttr("trainer_quota"), cty.NumberIntVal(4))
	assertRawEquals(t, "rollout_quota", templateVars.GetAttr("rollout_quota"), cty.NumberIntVal(8*wantNodes))
	if _, err := renderTemplateFile(filepath.Join(primary, kueue.GetAttr("config_path").AsString()), templateVars); err != nil {
		t.Errorf("rendering the staged Kueue template: %v", err)
	}
}

func TestGKERLTPUKueueTemplate(t *testing.T) {
	rendered, err := renderTemplateFile("../examples/gke-rl-tpu/kueue-configuration.yaml.tftpl", cty.ObjectVal(map[string]cty.Value{
		"namespace": cty.StringVal("default"), "pathways_cpu_quota": cty.StringVal("256"), "pathways_memory_quota": cty.StringVal("1Ti"),
		"trainer_accelerator": cty.StringVal("tpu-v5p-slice"), "trainer_topology": cty.StringVal("4x4x4"), "trainer_quota": cty.NumberIntVal(64),
		"rollout_accelerator": cty.StringVal("tpu-v6e-slice"), "rollout_topology": cty.StringVal("2x4"), "rollout_quota": cty.NumberIntVal(16),
	}))
	if err != nil {
		t.Fatal(err)
	}
	quotas, flavorLabels := map[string]string{}, map[string]map[string]cty.Value{}
	for _, doc := range strings.Split(rendered.AsString(), "\n---") {
		obj, err := yamlDecodeCtyFunc().Call([]cty.Value{cty.StringVal(doc)})
		if err != nil {
			t.Fatalf("invalid YAML: %v\n%s", err, doc)
		}
		switch obj.GetAttr("kind").AsString() {
		case "ResourceFlavor":
			flavorLabels[obj.GetAttr("metadata").GetAttr("name").AsString()] = obj.GetAttr("spec").GetAttr("nodeLabels").AsValueMap()
			continue
		case "ClusterQueue":
		default:
			continue
		}
		group := obj.GetAttr("spec").GetAttr("resourceGroups").Index(cty.NumberIntVal(0))
		for _, flavor := range group.GetAttr("flavors").AsValueSlice() {
			tpu := flavor.GetAttr("resources").Index(cty.NumberIntVal(0))
			quotas[flavor.GetAttr("name").AsString()] = tpu.GetAttr("nominalQuota").AsString()
		}
	}
	for flavor, want := range map[string]string{"pathways-flavor": "0", "trainer-flavor": "64", "rollout-flavor": "16"} {
		if quotas[flavor] != want {
			t.Errorf("%s TPU quota = %q, want %q", flavor, quotas[flavor], want)
		}
	}
	for role, accelerator := range map[string]string{"trainer": "tpu-v5p-slice", "rollout": "tpu-v6e-slice"} {
		labels := flavorLabels[role+"-flavor"]
		assertRawEquals(t, role+" accelerator", labels["cloud.google.com/gke-tpu-accelerator"], cty.StringVal(accelerator))
		assertRawEquals(t, role+" rl-role", labels["rl-role"], cty.StringVal(role))
	}
}
