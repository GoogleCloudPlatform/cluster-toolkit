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
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"hpc-toolkit/pkg/config"

	"github.com/hashicorp/hcl/v2"
	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"
)

func TestGKERLTPUSandboxExpand(t *testing.T) {
	setUpGKERLTPUTest(t)

	cases := []struct {
		name      string
		overrides map[string]cty.Value
		enabled   bool
	}{
		{name: "default_disabled", overrides: map[string]cty.Value{"user_namespace": cty.StringVal("rl")}, enabled: false},
		{name: "enabled", overrides: map[string]cty.Value{"user_namespace": cty.StringVal("rl"), "enable_agent_sandbox": cty.True}, enabled: true},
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

			primary, vars, blocks := writeGKERLTPUDeployment(t, bp)
			tolerations, poolNames := cty.EmptyTupleVal, cty.EmptyTupleVal
			if tc.enabled {
				_, tolerations = sandboxPoolPlacement(t, bp, "sandbox-controller-pool")
				poolNames = cty.TupleVal([]cty.Value{cty.StringVal("sandbox-controller")})
			}
			ctx := &hcl.EvalContext{Variables: map[string]cty.Value{
				"var": cty.ObjectVal(vars),
				"module": cty.ObjectVal(map[string]cty.Value{
					"gke-rl-cluster":          cty.ObjectVal(map[string]cty.Value{"k8s_service_account_name": cty.StringVal("workload-identity-k8s-sa")}),
					"gke-rl-net":              cty.ObjectVal(map[string]cty.Value{"subnetwork_address": cty.StringVal("192.168.0.0/18")}),
					"sandbox-controller-pool": cty.ObjectVal(map[string]cty.Value{"tolerations": tolerations, "node_pool_names": poolNames}),
					"trainer-pool":            cty.ObjectVal(map[string]cty.Value{"tpu_accelerator_type": cty.StringVal("tpu7x"), "total_static_node_count": cty.NumberIntVal(1), "tpu_chips_per_node": cty.NumberIntVal(4)}),
					"rollout-pool":            cty.ObjectVal(map[string]cty.Value{"tpu_accelerator_type": cty.StringVal("tpu7x"), "total_static_node_count": cty.NumberIntVal(2), "tpu_chips_per_node": cty.NumberIntVal(4)}),
				}),
			}}
			eval := func(setting string) cty.Value {
				return evalExpr(t, findBlockAttribute(t, blocks, "module", setting, "workload-manager-install"), ctx)
			}
			checkGKERLTPUSandboxWorkloadManager(t, bp, primary, eval, tc.enabled)
		})
	}
}

// sandboxPoolPlacement returns the labels of a node pool in the blueprint, and the Kubernetes
// tolerations that match its taints.
func sandboxPoolPlacement(t *testing.T, bp config.Blueprint, id config.ModuleID) (labels, tolerations cty.Value) {
	t.Helper()
	pool, err := bp.Module(id)
	if err != nil {
		t.Fatal(err)
	}
	effects := map[string]string{"NO_SCHEDULE": "NoSchedule", "PREFER_NO_SCHEDULE": "PreferNoSchedule", "NO_EXECUTE": "NoExecute"}
	var tols []cty.Value
	for _, taint := range pool.Settings.Get("taints").AsValueSlice() {
		tols = append(tols, cty.ObjectVal(map[string]cty.Value{
			"key": taint.GetAttr("key"), "operator": cty.StringVal("Equal"), "value": taint.GetAttr("value"),
			"effect": cty.StringVal(effects[taint.GetAttr("effect").AsString()]),
		}))
	}
	return pool.Settings.Get("kubernetes_labels"), cty.TupleVal(tols)
}

func checkGKERLTPUSandboxWorkloadManager(t *testing.T, bp config.Blueprint, primary string, eval func(string) cty.Value, enabled bool) {
	t.Helper()
	labels, _ := sandboxPoolPlacement(t, bp, "sandbox-controller-pool")
	sandbox := eval("agent_sandbox")
	assertRawEquals(t, "agent_sandbox.install", sandbox.GetAttr("install"), cty.BoolVal(enabled))
	assertRawEquals(t, "agent_sandbox.node_selector", sandbox.GetAttr("node_selector"), labels)
	ctx := &hcl.EvalContext{
		Functions: agentSandboxEvalFunctions(),
		Variables: map[string]cty.Value{"var": cty.ObjectVal(map[string]cty.Value{"agent_sandbox": sandbox})},
	}
	if errs := evalNvidiaDRAValidations(t, ctx, readKubectlApplyAgentSandboxHCL(t).validations); len(errs) > 0 {
		t.Errorf("agent_sandbox validation errors: %v", errs)
	}

	manifest := eval("apply_manifests").Index(cty.Zero)
	assertRawEquals(t, "apply_manifests[0].enable", manifest.GetAttr("enable"), cty.BoolVal(enabled))
	rbac, err := renderTemplateFile(filepath.Join(primary, manifest.GetAttr("source").AsString()), manifest.GetAttr("template_vars"))
	if err != nil {
		t.Fatalf("rendering staged sandbox-rbac template: %v", err)
	}
	checkGKERLTPUSandboxManifests(t, rbac.AsString())

	kueue := eval("kueue")
	kueueVars := kueue.GetAttr("helm_values_template_vars")
	assertRawEquals(t, "kueue.enable_agent_sandbox", kueueVars.GetAttr("enable_agent_sandbox"), cty.BoolVal(enabled))
	assertRawEquals(t, "kueue.sandbox_namespace", kueueVars.GetAttr("sandbox_namespace"), cty.StringVal("rl-sandboxes"))
	values, err := renderTemplateFile(filepath.Join(primary, kueue.GetAttr("helm_values_path").AsString()), kueueVars)
	if err != nil {
		t.Fatalf("rendering staged kueue helm values template: %v", err)
	}
	if got := strings.Contains(values.AsString(), "rl-sandboxes"); got != enabled {
		t.Errorf("Kueue values mention the sandbox namespace = %v, want %v:\n%s", got, enabled, values.AsString())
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
func checkGKERLTPUSandboxManifests(t *testing.T, rendered string) {
	t.Helper()
	docs := decodeYAMLDocs(t, rendered)
	for name, m := range docs {
		if ns := m["metadata"].(map[string]any)["namespace"]; m["kind"] != "Namespace" && ns != "rl-sandboxes" {
			t.Errorf("%s namespace = %v, want rl-sandboxes", name, ns)
		}
		if m["kind"] == "NetworkPolicy" && !reflect.DeepEqual(m["spec"].(map[string]any)["podSelector"], map[string]any{}) {
			t.Errorf("%s must apply to every pod in the namespace, got %#v", name, m["spec"])
		}
	}

	ns := docs["Namespace/rl-sandboxes"]
	if ns == nil {
		t.Fatal("the sandbox namespace is not created")
	}
	ingressSpec := docs["NetworkPolicy/sandbox-allow-rl-ingress"]["spec"].(map[string]any)
	egressSpec := docs["NetworkPolicy/sandbox-default-egress"]["spec"].(map[string]any)
	dnsRules := docs["NetworkPolicy/sandbox-allow-dns"]["spec"].(map[string]any)["egress"].([]any)
	readOnly := []any{"get", "list", "watch"}
	checks := map[string]struct{ got, want any }{
		"namespace labels": {ns["metadata"].(map[string]any)["labels"], map[string]any{"pod-security.kubernetes.io/enforce": "baseline"}},
		"role rules": {docs["Role/sandbox-workload-client"]["rules"], []any{
			map[string]any{"apiGroups": []any{"agents.x-k8s.io"}, "resources": []any{"sandboxes"}, "verbs": readOnly},
			map[string]any{"apiGroups": []any{"extensions.agents.x-k8s.io"}, "resources": []any{"sandboxclaims", "sandboxtemplates", "sandboxwarmpools"},
				"verbs": []any{"get", "list", "watch", "create", "update", "patch", "delete"}},
			map[string]any{"apiGroups": []any{""}, "resources": []any{"pods", "pods/log", "services"}, "verbs": readOnly},
			map[string]any{"apiGroups": []any{""}, "resources": []any{"pods/exec", "pods/portforward"}, "verbs": []any{"create", "get"}},
		}},
		"roleRef":       {docs["RoleBinding/sandbox-workload-binding"]["roleRef"], map[string]any{"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": "sandbox-workload-client"}},
		"subjects":      {docs["RoleBinding/sandbox-workload-binding"]["subjects"], []any{map[string]any{"kind": "ServiceAccount", "name": "workload-identity-k8s-sa", "namespace": "rl"}}},
		"sa automount":  {docs["ServiceAccount/sandbox-runner"]["automountServiceAccountToken"], false},
		"ingress types": {ingressSpec["policyTypes"], []any{"Ingress"}},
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
		"dns rule count": {len(dnsRules), 1},
		"dns ports": {dnsRules[0].(map[string]any)["ports"], []any{
			map[string]any{"protocol": "UDP", "port": 53}, map[string]any{"protocol": "TCP", "port": 53},
		}},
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

// The sample must run on the blueprint's sandbox worker pool with the default configuration.
func TestGKERLTPUSandboxSample(t *testing.T) {
	raw, err := os.ReadFile("../examples/gke-rl-tpu/sandbox-sample.yaml")
	if err != nil {
		t.Fatal(err)
	}
	bp, _, err := config.NewBlueprint("../examples/gke-rl-tpu/gke-rl-tpu.yaml")
	if err != nil {
		t.Fatal(err)
	}
	labels, tolerations := sandboxPoolPlacement(t, bp, "sandbox-worker-pool")

	docs := decodeYAMLDocs(t, string(raw))
	for name, m := range docs {
		if got, want := m["metadata"].(map[string]any)["namespace"], bp.Vars.Get("sandbox_namespace").AsString(); got != want {
			t.Errorf("%s namespace = %v, want %s", name, got, want)
		}
	}
	spec := func(name string) map[string]any {
		if docs[name] == nil {
			t.Fatalf("%s not found", name)
		}
		return docs[name]["spec"].(map[string]any)
	}
	tmplSpec := spec("SandboxTemplate/rl-sandbox")
	podSpec := tmplSpec["podTemplate"].(map[string]any)["spec"].(map[string]any)
	checks := map[string]struct{ got, want any }{
		"networkPolicyManagement": {tmplSpec["networkPolicyManagement"], "Unmanaged"},
		"serviceAccountName":      {podSpec["serviceAccountName"], "sandbox-runner"},
		"nodeSelector":            {podSpec["nodeSelector"], ctyToAny(t, labels)},
		"tolerations":             {podSpec["tolerations"], ctyToAny(t, tolerations)},
		"container ports":         {podSpec["containers"].([]any)[0].(map[string]any)["ports"], []any{map[string]any{"containerPort": 8000}}},
		"warm pool template":      {spec("SandboxWarmPool/rl-sandbox-pool")["sandboxTemplateRef"], map[string]any{"name": "rl-sandbox"}},
		"claim warm pool":         {spec("SandboxClaim/rollout-step-1")["warmPoolRef"], map[string]any{"name": "rl-sandbox-pool"}},
	}
	for name, tc := range checks {
		if !reflect.DeepEqual(tc.got, tc.want) {
			t.Errorf("%s = %#v, want %#v", name, tc.got, tc.want)
		}
	}
}

func ctyToAny(t *testing.T, v cty.Value) any {
	t.Helper()
	raw, err := ctyjson.Marshal(v, v.Type())
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}
