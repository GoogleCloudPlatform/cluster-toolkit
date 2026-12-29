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
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"hpc-toolkit/pkg/config"
	"hpc-toolkit/pkg/modulewriter"
	"hpc-toolkit/pkg/sourcereader"

	"github.com/hashicorp/hcl/v2"
	"github.com/zclconf/go-cty/cty"
	"gopkg.in/yaml.v3"
)

func TestGKERLTPUSandboxExpand(t *testing.T) {
	origFS := sourcereader.ModuleFS
	sourcereader.ModuleFS = repoModuleFS{os.DirFS("..").(sourcereader.BaseFS)}
	t.Cleanup(func() { sourcereader.ModuleFS = origFS })
	t.Setenv("GHPC_MOCK_MACHINE_CONFIG", `{"tpus":{"tpu7x-standard-4t":{"count":4}},"cpus":{"tpu7x-standard-4t":{"count":192}}}`)
	t.Setenv("GCLUSTER_AIR_GAPPED", "true")

	cases := []struct {
		name      string
		overrides map[string]cty.Value
		enabled   bool
	}{
		{name: "default_disabled", overrides: nil, enabled: false},
		{name: "enabled", overrides: map[string]cty.Value{"enable_agent_sandbox": cty.True}, enabled: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bp, err := expandGKERLTPU(t, tc.overrides)
			if err != nil {
				t.Fatalf("expandGKERLTPU: %v", err)
			}

			wantPools := int64(0)
			if tc.enabled {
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
				if got := mod.Settings.Get("threads_per_core"); !got.IsNull() {
					t.Errorf("%s.threads_per_core = %#v, want null", id, got)
				}
			}

			dir := filepath.Join(t.TempDir(), "gke-rl-tpu")
			if err := modulewriter.WriteDeployment(bp, dir); err != nil {
				t.Fatalf("WriteDeployment: %v", err)
			}
			primary := filepath.Join(dir, "primary")
			vars := map[string]cty.Value{}
			for name, attr := range parseHCLFile(t, filepath.Join(primary, "terraform.tfvars")).Attributes {
				vars[name] = evalExpr(t, attr.Expr, nil)
			}
			ctx := &hcl.EvalContext{Variables: map[string]cty.Value{
				"var": cty.ObjectVal(vars),
				"module": cty.ObjectVal(map[string]cty.Value{
					"gke-rl-cluster":          cty.ObjectVal(map[string]cty.Value{"k8s_service_account_name": cty.StringVal("workload-identity-k8s-sa")}),
					"gke-rl-net":              cty.ObjectVal(map[string]cty.Value{"subnetwork_address": cty.StringVal("192.168.0.0/18")}),
					"sandbox-controller-pool": cty.ObjectVal(map[string]cty.Value{"tolerations": cty.EmptyTupleVal, "node_pool_names": cty.EmptyTupleVal}),
					"trainer-pool":            cty.ObjectVal(map[string]cty.Value{"tpu_accelerator_type": cty.StringVal("tpu7x"), "total_static_node_count": cty.NumberIntVal(1), "tpu_chips_per_node": cty.NumberIntVal(4)}),
					"rollout-pool":            cty.ObjectVal(map[string]cty.Value{"tpu_accelerator_type": cty.StringVal("tpu7x"), "total_static_node_count": cty.NumberIntVal(2), "tpu_chips_per_node": cty.NumberIntVal(4)}),
				}),
			}}
			blocks := parseHCLFile(t, filepath.Join(primary, "main.tf")).Blocks
			eval := func(setting string) cty.Value {
				return evalExpr(t, findBlockAttribute(t, blocks, "module", setting, "workload-manager-install"), ctx)
			}
			checkGKERLTPUSandboxWorkloadManager(t, bp, primary, eval, tc.enabled)
		})
	}
}

func checkGKERLTPUSandboxWorkloadManager(t *testing.T, bp config.Blueprint, primary string, eval func(string) cty.Value, enabled bool) {
	t.Helper()
	ctrlPool, err := bp.Module("sandbox-controller-pool")
	if err != nil {
		t.Fatal(err)
	}
	assertRawEquals(t, "agent_sandbox.install", eval("agent_sandbox").GetAttr("install"), cty.BoolVal(enabled))
	assertRawEquals(t, "agent_sandbox.node_selector", eval("agent_sandbox").GetAttr("node_selector"), ctrlPool.Settings.Get("kubernetes_labels"))
	manifest := eval("apply_manifests").Index(cty.Zero)
	assertRawEquals(t, "apply_manifests[0].enable", manifest.GetAttr("enable"), cty.BoolVal(enabled))
	if _, err := renderTemplateFile(filepath.Join(primary, manifest.GetAttr("source").AsString()), manifest.GetAttr("template_vars")); err != nil {
		t.Fatalf("rendering staged sandbox-rbac template: %v", err)
	}
	kueue := eval("kueue")
	kueueVars := kueue.GetAttr("helm_values_template_vars")
	assertRawEquals(t, "kueue.enable_agent_sandbox", kueueVars.GetAttr("enable_agent_sandbox"), cty.BoolVal(enabled))
	assertRawEquals(t, "kueue.sandbox_namespace", kueueVars.GetAttr("sandbox_namespace"), cty.StringVal("rl-sandboxes"))
	if _, err := renderTemplateFile(filepath.Join(primary, kueue.GetAttr("helm_values_path").AsString()), kueueVars); err != nil {
		t.Fatalf("rendering staged kueue helm values template: %v", err)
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
	for dec := yaml.NewDecoder(strings.NewReader(rendered.AsString())); ; {
		var m map[string]any
		if err := dec.Decode(&m); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatalf("invalid YAML: %v", err)
		}
		if len(m) == 0 {
			continue
		}
		kind, meta := m["kind"].(string), m["metadata"].(map[string]any)
		docs[kind+"/"+meta["name"].(string)] = m
		if kind != "Namespace" && meta["namespace"] != "rl-sandboxes" {
			t.Errorf("%s %s namespace = %v, want rl-sandboxes", kind, meta["name"], meta["namespace"])
		}
		if kind == "NetworkPolicy" && !reflect.DeepEqual(m["spec"].(map[string]any)["podSelector"], map[string]any{}) {
			t.Errorf("%s must apply to every pod in the namespace, got %#v", meta["name"], m["spec"])
		}
	}

	ns := docs["Namespace/rl-sandboxes"]
	if ns == nil {
		t.Fatal("the sandbox namespace is not created")
	}
	ingressSpec := docs["NetworkPolicy/sandbox-allow-rl-ingress"]["spec"].(map[string]any)
	egressSpec := docs["NetworkPolicy/sandbox-default-egress"]["spec"].(map[string]any)
	checks := map[string]struct{ got, want any }{
		"namespace labels": {ns["metadata"].(map[string]any)["labels"], map[string]any{"pod-security.kubernetes.io/enforce": "baseline"}},
		"role exists":      {docs["Role/sandbox-workload-client"] != nil, true},
		"roleRef":          {docs["RoleBinding/sandbox-workload-binding"]["roleRef"], map[string]any{"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": "sandbox-workload-client"}},
		"subjects":         {docs["RoleBinding/sandbox-workload-binding"]["subjects"], []any{map[string]any{"kind": "ServiceAccount", "name": "workload-identity-k8s-sa", "namespace": "rl"}}},
		"sa automount":     {docs["ServiceAccount/sandbox-runner"]["automountServiceAccountToken"], false},
		"ingress types":    {ingressSpec["policyTypes"], []any{"Ingress"}},
		"ingress rules": {ingressSpec["ingress"], []any{map[string]any{
			"from": []any{
				map[string]any{"ipBlock": map[string]any{"cidr": "192.168.0.0/18"}},
				map[string]any{"namespaceSelector": map[string]any{"matchLabels": map[string]any{"kubernetes.io/metadata.name": "rl"}}},
			},
			"ports": []any{map[string]any{"protocol": "TCP", "port": 8000}},
		}}},
		"egress types": {egressSpec["policyTypes"], []any{"Egress"}},
		"egress rules": {egressSpec["egress"], []any{map[string]any{"to": []any{
			map[string]any{"ipBlock": map[string]any{"cidr": "0.0.0.0/0", "except": []any{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "169.254.0.0/16"}}},
			map[string]any{"ipBlock": map[string]any{"cidr": "::/0", "except": []any{"fc00::/7", "fe80::/10"}}},
		}}}},
		"dns policy exists": {docs["NetworkPolicy/sandbox-allow-dns"] != nil, true},
	}
	for name, tc := range checks {
		if !reflect.DeepEqual(tc.got, tc.want) {
			t.Errorf("%s = %#v, want %#v", name, tc.got, tc.want)
		}
	}
}

func TestGKERLTPUKueueIgnoresSandboxNamespace(t *testing.T) {
	path := "../examples/gke-rl-tpu/kueue-helm-values.yaml.tftpl"
	parsed := readKubectlApplyKueueHCL(t)

	t.Run("enabled", func(t *testing.T) {
		layers, errs := evalKueueHCL(t, parsed, kueueEvalInput{
			install: true, enablePathways: true, helmValuesPath: &path,
			helmValuesTemplateVar: map[string]cty.Value{
				"enable_agent_sandbox": cty.True,
				"sandbox_namespace":    cty.StringVal("rl-sandboxes"),
			},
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
	})

	t.Run("disabled_is_noop", func(t *testing.T) {
		baseLayers, errs := evalKueueHCL(t, parsed, kueueEvalInput{install: true, enablePathways: true})
		if len(errs) > 0 {
			t.Fatalf("base eval errors: %v", errs)
		}
		layers, errs := evalKueueHCL(t, parsed, kueueEvalInput{
			install: true, enablePathways: true, helmValuesPath: &path,
			helmValuesTemplateVar: map[string]cty.Value{
				"enable_agent_sandbox": cty.False,
				"sandbox_namespace":    cty.StringVal("rl-sandboxes"),
			},
		})
		if len(errs) > 0 {
			t.Fatalf("disabled eval errors: %v", errs)
		}
		if !reflect.DeepEqual(layers, baseLayers) {
			t.Errorf("disabled kueue-helm-values changed Helm values:\ngot:  %#v\nwant: %#v", layers, baseLayers)
		}
	})
}

func TestGKERLTPUSandboxSample(t *testing.T) {
	raw, err := os.ReadFile("../examples/gke-rl-tpu/sandbox-sample.yaml")
	if err != nil {
		t.Fatal(err)
	}
	docs := map[string]map[string]any{}
	for dec := yaml.NewDecoder(strings.NewReader(string(raw))); ; {
		var m map[string]any
		if err := dec.Decode(&m); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatalf("invalid YAML: %v", err)
		}
		if len(m) == 0 {
			continue
		}
		kind, meta := m["kind"].(string), m["metadata"].(map[string]any)
		if meta["namespace"] != "rl-sandboxes" {
			t.Errorf("%s namespace = %v, want rl-sandboxes", kind, meta["namespace"])
		}
		docs[kind] = m
	}
	tmplSpec := docs["SandboxTemplate"]["spec"].(map[string]any)
	podSpec := tmplSpec["podTemplate"].(map[string]any)["spec"].(map[string]any)
	checks := map[string]struct{ got, want any }{
		"networkPolicyManagement": {tmplSpec["networkPolicyManagement"], "Unmanaged"},
		"serviceAccountName":      {podSpec["serviceAccountName"], "sandbox-runner"},
		"nodeSelector":            {podSpec["nodeSelector"], map[string]any{"workload": "sandbox"}},
		"warmPool exists":         {docs["SandboxWarmPool"] != nil, true},
		"claim exists":            {docs["SandboxClaim"] != nil, true},
	}
	for name, tc := range checks {
		if !reflect.DeepEqual(tc.got, tc.want) {
			t.Errorf("%s = %#v, want %#v", name, tc.got, tc.want)
		}
	}
}
