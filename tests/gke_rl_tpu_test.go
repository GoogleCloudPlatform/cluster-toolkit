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
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"hpc-toolkit/pkg/config"
	"hpc-toolkit/pkg/modulewriter"
	"hpc-toolkit/pkg/sourcereader"
	"hpc-toolkit/pkg/validators"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/convert"
)

// repoModuleFS hides dot files, as go:embed does. Otherwise WriteDeployment copies the providers
// that "terraform init" leaves in .terraform, which takes longer than the test timeout in CI.
type repoModuleFS struct{ sourcereader.BaseFS }

func (f repoModuleFS) ReadDir(name string) ([]fs.DirEntry, error) {
	entries, err := f.BaseFS.ReadDir(name)
	return slices.DeleteFunc(entries, func(e fs.DirEntry) bool { return strings.HasPrefix(e.Name(), ".") }), err
}

var specificReservation = cty.ObjectVal(map[string]cty.Value{
	"consume_reservation_type": cty.StringVal("SPECIFIC_RESERVATION"),
	"specific_reservations":    cty.TupleVal([]cty.Value{cty.ObjectVal(map[string]cty.Value{"name": cty.StringVal("my-reservation")})}),
})

// expandGKERLTPU loads the blueprint with its deployment file and the given overrides, and
// expands it. The returned error comes from the validators.
func expandGKERLTPU(t *testing.T, overrides map[string]cty.Value) (config.Blueprint, error) {
	t.Helper()
	bp, _, err := config.NewBlueprint("../examples/gke-rl-tpu/gke-rl-tpu.yaml")
	if err != nil {
		t.Fatal(err)
	}
	ds, _, err := config.NewDeploymentSettings("../examples/gke-rl-tpu/gke-rl-tpu-deployment.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, vars := range []map[string]cty.Value{ds.Vars.Items(), {
		"project_id": cty.StringVal("demo-proj"), "region": cty.StringVal("us-central1"), "zone": cty.StringVal("us-central1-c"),
		"authorized_cidr": cty.StringVal("10.0.0.0/32"),
	}, overrides} {
		for k, v := range vars {
			bp.Vars = bp.Vars.With(k, v)
		}
	}
	for _, v := range []string{
		"test_project_exists", "test_apis_enabled", "test_region_exists", "test_zone_exists", "test_zone_in_region",
		"test_machine_type_in_zone", "test_disk_type_in_zone", "test_reservation_exists", "test_quota_availability",
	} {
		bp.SkipValidator(v)
	}
	if err := bp.Expand(); err != nil {
		return bp, err
	}
	return bp, validators.Execute(bp)
}

func setUpGKERLTPUTest(t *testing.T) {
	t.Helper()
	origFS := sourcereader.ModuleFS
	sourcereader.ModuleFS = repoModuleFS{os.DirFS("..").(sourcereader.BaseFS)}
	t.Cleanup(func() { sourcereader.ModuleFS = origFS })
	t.Setenv("GHPC_MOCK_MACHINE_CONFIG", `{"tpus":{"tpu7x-standard-4t":{"count":4}},"cpus":{"tpu7x-standard-4t":{"count":192}}}`)
	t.Setenv("GCLUSTER_AIR_GAPPED", "true")
}

// writeGKERLTPUDeployment writes the deployment folder and returns the path, variables and
// blocks of its Terraform root module.
func writeGKERLTPUDeployment(t *testing.T, bp config.Blueprint) (string, map[string]cty.Value, hclsyntax.Blocks) {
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
	return primary, vars, parseHCLFile(t, filepath.Join(primary, "main.tf")).Blocks
}

func TestGKERLTPUExpand(t *testing.T) {
	setUpGKERLTPUTest(t)

	for topology, wantNodes := range map[string]int64{"2x2x1": 1, "2x2x2": 2} {
		wantPolicy := "trainer-policy-id"
		if topology != "2x2x1" {
			wantPolicy = "rollout-policy-id"
		}
		t.Run(topology, func(t *testing.T) {
			bp, err := expandGKERLTPU(t, map[string]cty.Value{
				"rollout_tpu_topology": cty.StringVal(topology), "trainer_spot": cty.True, "rollout_reservation_affinity": specificReservation,
			})
			if err != nil {
				t.Fatal(err)
			}
			for pool, want := range map[config.ModuleID]int64{"trainer-pool": 1, "rollout-pool": wantNodes} {
				mod, err := bp.Module(pool)
				if err != nil {
					t.Fatal(err)
				}
				assertRawEquals(t, string(pool)+" static_node_count", mod.Settings.Get("static_node_count"), cty.NumberIntVal(want))
			}
			checkGKERLTPUDeployment(t, bp, wantNodes, wantPolicy)
		})
	}

	for _, role := range []string{"trainer", "rollout"} {
		_, err := expandGKERLTPU(t, map[string]cty.Value{role + "_spot": cty.True, role + "_reservation_affinity": specificReservation})
		if err == nil || !strings.Contains(err.Error(), "Spot consumption option") {
			t.Errorf("%s: want an error for Spot with a reservation, got %v", role, err)
		}
	}
}

// checkGKERLTPUDeployment writes the deployment folder and evaluates the generated Terraform,
// which covers staged files and the expressions that use module outputs.
func checkGKERLTPUDeployment(t *testing.T, bp config.Blueprint, wantNodes int64, wantPolicy string) {
	t.Helper()
	primary, vars, blocks := writeGKERLTPUDeployment(t, bp)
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
	rendered, err := renderTemplateFile(filepath.Join(primary, kueue.GetAttr("config_path").AsString()), templateVars)
	if err != nil {
		t.Fatalf("rendering the staged Kueue template: %v", err)
	}
	checkGKERLTPUKueue(t, rendered.AsString(), templateVars.AsValueMap())
}

func TestGKERLTPUKueueTemplate(t *testing.T) {
	vars := map[string]cty.Value{
		"namespace": cty.StringVal("rl"), "pathways_cpu_quota": cty.StringVal("256"), "pathways_memory_quota": cty.StringVal("1Ti"),
		"trainer_accelerator": cty.StringVal("tpu-v5p-slice"), "trainer_topology": cty.StringVal("4x4x4"), "trainer_quota": cty.NumberIntVal(64),
		"rollout_accelerator": cty.StringVal("tpu-v6e-slice"), "rollout_topology": cty.StringVal("2x4"), "rollout_quota": cty.NumberIntVal(16),
	}
	rendered, err := renderTemplateFile("../examples/gke-rl-tpu/kueue-configuration.yaml.tftpl", cty.ObjectVal(vars))
	if err != nil {
		t.Fatal(err)
	}
	checkGKERLTPUKueue(t, rendered.AsString(), vars)
}

// checkGKERLTPUKueue checks the rendered Kueue objects against the template variables.
func checkGKERLTPUKueue(t *testing.T, rendered string, vars map[string]cty.Value) {
	t.Helper()
	docs := map[string]cty.Value{}
	for _, doc := range strings.Split(rendered, "\n---") {
		obj, err := yamlDecodeCtyFunc().Call([]cty.Value{cty.StringVal(doc)})
		if err != nil {
			t.Fatalf("invalid YAML: %v\n%s", err, doc)
		}
		docs[obj.GetAttr("kind").AsString()+"/"+obj.GetAttr("metadata").GetAttr("name").AsString()] = obj
	}
	str := func(name string) string {
		v, err := convert.Convert(vars[name], cty.String)
		if err != nil {
			t.Fatal(err)
		}
		return v.AsString()
	}
	spec := func(name string) cty.Value {
		if _, ok := docs[name]; !ok {
			t.Fatalf("%s not found", name)
		}
		return docs[name].GetAttr("spec")
	}
	toleration := cty.TupleVal([]cty.Value{cty.ObjectVal(map[string]cty.Value{
		"effect": cty.StringVal("NoSchedule"), "key": cty.StringVal("google.com/tpu"), "value": cty.StringVal("present"),
	})})

	assertRawEquals(t, "pathways-flavor labels", spec("ResourceFlavor/pathways-flavor").GetAttr("nodeLabels"),
		cty.ObjectVal(map[string]cty.Value{"cloud.google.com/gke-nodepool": cty.StringVal("cpu-np")}))
	for _, role := range []string{"trainer", "rollout"} {
		flavor := spec("ResourceFlavor/" + role + "-flavor")
		assertRawEquals(t, role+" labels", flavor.GetAttr("nodeLabels"), cty.ObjectVal(map[string]cty.Value{
			"cloud.google.com/gke-tpu-accelerator": vars[role+"_accelerator"], "cloud.google.com/gke-tpu-topology": vars[role+"_topology"],
			"rl-role": cty.StringVal(role),
		}))
		assertRawEquals(t, role+" tolerations", flavor.GetAttr("tolerations"), toleration)
	}

	queue := spec("ClusterQueue/cluster-queue")
	assertRawEquals(t, "namespaceSelector", queue.GetAttr("namespaceSelector"), cty.EmptyObjectVal)
	var got []string // The order matters: an unconstrained TPU job uses the first flavor that fits.
	for _, flavor := range queue.GetAttr("resourceGroups").Index(cty.Zero).GetAttr("flavors").AsValueSlice() {
		row := flavor.GetAttr("name").AsString()
		for _, res := range flavor.GetAttr("resources").AsValueSlice() {
			row += " " + res.GetAttr("name").AsString() + "=" + res.GetAttr("nominalQuota").AsString()
		}
		got = append(got, row)
	}
	want := []string{
		"pathways-flavor google.com/tpu=0 cpu=" + str("pathways_cpu_quota") + " memory=" + str("pathways_memory_quota"),
		"trainer-flavor google.com/tpu=" + str("trainer_quota") + " cpu=999999 memory=999999T",
		"rollout-flavor google.com/tpu=" + str("rollout_quota") + " cpu=999999 memory=999999T",
	}
	if !slices.Equal(got, want) {
		t.Errorf("ClusterQueue flavors = %q, want %q", got, want)
	}
	assertRawEquals(t, "LocalQueue namespace", docs["LocalQueue/user-queue"].GetAttr("metadata").GetAttr("namespace"), vars["namespace"])
	assertRawEquals(t, "LocalQueue clusterQueue", spec("LocalQueue/user-queue").GetAttr("clusterQueue"), cty.StringVal("cluster-queue"))
}

// The sample jobs must match a flavor of the example's default configuration.
func TestGKERLTPUJobSample(t *testing.T) {
	raw, err := os.ReadFile("../examples/gke-rl-tpu/kueue-job-sample.yaml")
	if err != nil {
		t.Fatal(err)
	}
	bp, _, err := config.NewBlueprint("../examples/gke-rl-tpu/gke-rl-tpu.yaml")
	if err != nil {
		t.Fatal(err)
	}
	docs := strings.Split(string(raw), "\n---")
	for i, role := range []string{"trainer", "rollout"} {
		job, err := yamlDecodeCtyFunc().Call([]cty.Value{cty.StringVal(docs[i])})
		if err != nil {
			t.Fatal(err)
		}
		assertRawEquals(t, role+" queue", job.GetAttr("metadata").GetAttr("labels").AsValueMap()["kueue.x-k8s.io/queue-name"], cty.StringVal("user-queue"))
		pod := job.GetAttr("spec").GetAttr("replicatedJobs").Index(cty.Zero).GetAttr("template").GetAttr("spec").GetAttr("template").GetAttr("spec")
		assertRawEquals(t, role+" nodeSelector", pod.GetAttr("nodeSelector"), cty.ObjectVal(map[string]cty.Value{
			"rl-role": cty.StringVal(role), "cloud.google.com/gke-tpu-accelerator": cty.StringVal("tpu7x"),
			"cloud.google.com/gke-tpu-topology": bp.Vars.Get(role + "_tpu_topology"),
		}))
	}
}
