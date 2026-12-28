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
	"bytes"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"text/template"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"
	"github.com/zclconf/go-cty/cty/function/stdlib"
	"gopkg.in/yaml.v3"
)

type agentSandboxEvalInput struct {
	nullVar          bool
	install          *bool
	version          *string
	extensions       *bool
	replicas         *float64
	controllerCPU    *string
	controllerMemory *string
	nodeSelector     map[string]string
	nullNodeSelector bool
	tolerations      []nvidiaDRAToleration
	nullTolerations  bool
	extraArgs        []string
	nullExtraArgs    bool
	manifestURL      *string
	dependencies     []string
	nullDependencies bool
	systemNodePoolID *string
	upstreamManifest string
}

type agentSandboxParsedHCL struct {
	locals       map[string]hcl.Expression
	validations  []validationRule
	httpCount    hcl.Expression
	httpURL      hcl.Expression
	modCount     hcl.Expression
	valuesYAML   hcl.Expression
	dependencies hcl.Expression
}

type agentSandboxEvalResult struct {
	httpCount    int64
	httpURL      string
	modCount     int64
	valuesYAML   []string
	dependencies []string
}

func boolPtr(b bool) *bool        { return &b }
func floatPtr(f float64) *float64 { return &f }

func readKubectlApplyAgentSandboxHCL(t *testing.T) agentSandboxParsedHCL {
	t.Helper()
	tfPaths, err := filepath.Glob(filepath.Join(kubectlApplyModuleDir, "*.tf"))
	if err != nil || len(tfPaths) == 0 {
		t.Fatalf("globbing %s/*.tf failed: paths=%v err=%v", kubectlApplyModuleDir, tfPaths, err)
	}
	slices.Sort(tfPaths)

	locals := make(map[string]hcl.Expression)
	var topBlocks []*hclsyntax.Block
	var allBlocks []*hclsyntax.Block
	for _, p := range tfPaths {
		body := parseHCLFile(t, p)
		topBlocks = append(topBlocks, body.Blocks...)
		allBlocks = append(allBlocks, flattenBlocks(body)...)
	}

	var validations []validationRule
	for _, block := range topBlocks {
		if block.Type == "locals" {
			for name, attr := range block.Body.Attributes {
				locals[name] = attr.Expr
			}
		}
		if block.Type == "variable" && slices.Equal(block.Labels, []string{"agent_sandbox"}) {
			validations = append(validations, collectValidationRules(block.Body, "validation")...)
		}
	}

	return agentSandboxParsedHCL{
		locals:       locals,
		validations:  validations,
		httpCount:    findBlockAttribute(t, allBlocks, "data", "count", "http", "agent_sandbox_manifest"),
		httpURL:      findBlockAttribute(t, allBlocks, "data", "url", "http", "agent_sandbox_manifest"),
		modCount:     findBlockAttribute(t, allBlocks, "module", "count", "install_agent_sandbox"),
		valuesYAML:   findBlockAttribute(t, allBlocks, "module", "values_yaml", "install_agent_sandbox"),
		dependencies: findBlockAttribute(t, allBlocks, "module", "dependencies", "install_agent_sandbox"),
	}
}

func buildStringMapCty(m map[string]string, isNull bool) cty.Value {
	if isNull {
		return cty.NullVal(cty.Map(cty.String))
	}
	if len(m) == 0 {
		return cty.MapValEmpty(cty.String)
	}
	vals := make(map[string]cty.Value, len(m))
	for k, v := range m {
		vals[k] = cty.StringVal(v)
	}
	return cty.MapVal(vals)
}

func buildStringListCty(s []string, isNull bool) cty.Value {
	if isNull {
		return cty.NullVal(cty.List(cty.String))
	}
	if len(s) == 0 {
		return cty.ListValEmpty(cty.String)
	}
	vals := make([]cty.Value, len(s))
	for i, item := range s {
		vals[i] = cty.StringVal(item)
	}
	return cty.ListVal(vals)
}

func buildTolerationsListCty(tols []nvidiaDRAToleration, isNull bool) cty.Value {
	tolObjType := cty.Object(map[string]cty.Type{
		"key":      cty.String,
		"operator": cty.String,
		"value":    cty.String,
		"effect":   cty.String,
	})
	if isNull {
		return cty.NullVal(cty.List(tolObjType))
	}
	if len(tols) == 0 {
		return cty.ListValEmpty(tolObjType)
	}
	elems := make([]cty.Value, len(tols))
	for i, tol := range tols {
		elems[i] = cty.ObjectVal(map[string]cty.Value{
			"key":      optStringVal(tol.key),
			"operator": optStringVal(tol.operator),
			"value":    optStringVal(tol.value),
			"effect":   optStringVal(tol.effect),
		})
	}
	return cty.ListVal(elems)
}

func buildAgentSandboxVarValue(in agentSandboxEvalInput) cty.Value {
	tolListType := cty.List(cty.Object(map[string]cty.Type{
		"key":      cty.String,
		"operator": cty.String,
		"value":    cty.String,
		"effect":   cty.String,
	}))
	objType := cty.Object(map[string]cty.Type{
		"install":             cty.Bool,
		"version":             cty.String,
		"extensions":          cty.Bool,
		"controller_replicas": cty.Number,
		"controller_cpu":      cty.String,
		"controller_memory":   cty.String,
		"node_selector":       cty.Map(cty.String),
		"tolerations":         tolListType,
		"extra_args":          cty.List(cty.String),
		"manifest_url":        cty.String,
		"dependencies":        cty.List(cty.String),
	})
	if in.nullVar {
		return cty.NullVal(objType)
	}

	installVal := cty.BoolVal(false)
	if in.install != nil {
		installVal = cty.BoolVal(*in.install)
	}
	verVal := cty.StringVal("v1.0.15")
	if in.version != nil {
		verVal = cty.StringVal(*in.version)
	}
	extVal := cty.BoolVal(true)
	if in.extensions != nil {
		extVal = cty.BoolVal(*in.extensions)
	}
	repVal := cty.NullVal(cty.Number)
	if in.replicas != nil {
		repVal = cty.NumberFloatVal(*in.replicas)
	}

	return cty.ObjectVal(map[string]cty.Value{
		"install":             installVal,
		"version":             verVal,
		"extensions":          extVal,
		"controller_replicas": repVal,
		"controller_cpu":      optStringVal(in.controllerCPU),
		"controller_memory":   optStringVal(in.controllerMemory),
		"node_selector":       buildStringMapCty(in.nodeSelector, in.nullNodeSelector),
		"tolerations":         buildTolerationsListCty(in.tolerations, in.nullTolerations),
		"extra_args":          buildStringListCty(in.extraArgs, in.nullExtraArgs),
		"manifest_url":        optStringVal(in.manifestURL),
		"dependencies":        buildStringListCty(in.dependencies, in.nullDependencies),
	})
}

func agentSandboxEvalFunctions() map[string]function.Function {
	funcs := kueuePureEvalFunctions()
	funcs["floor"] = stdlib.FloorFunc
	funcs["startswith"] = ctyStartsWithFunc()
	funcs["tomap"] = stdlib.MakeToFunc(cty.Map(cty.String))
	return funcs
}

func evalAgentSandboxHCL(t *testing.T, parsed agentSandboxParsedHCL, in agentSandboxEvalInput) (agentSandboxEvalResult, []string) {
	t.Helper()
	return evalAgentSandboxHCLWithVar(t, parsed, buildAgentSandboxVarValue(in), in.systemNodePoolID, in.upstreamManifest)
}

func evalAgentSandboxHCLWithVar(
	t *testing.T,
	parsed agentSandboxParsedHCL,
	agentSandboxVar cty.Value,
	systemNodePoolID *string,
	upstreamManifest string,
) (agentSandboxEvalResult, []string) {
	t.Helper()
	localMap := map[string]cty.Value{}
	ctx := &hcl.EvalContext{
		Functions: agentSandboxEvalFunctions(),
		Variables: map[string]cty.Value{
			"var": cty.ObjectVal(map[string]cty.Value{
				"agent_sandbox":       agentSandboxVar,
				"system_node_pool_id": optStringVal(systemNodePoolID),
			}),
			"data": cty.ObjectVal(map[string]cty.Value{
				"http": cty.ObjectVal(map[string]cty.Value{
					"agent_sandbox_manifest": cty.TupleVal([]cty.Value{
						cty.ObjectVal(map[string]cty.Value{
							"response_body": cty.StringVal(upstreamManifest),
						}),
					}),
				}),
			}),
			"local": cty.ObjectVal(localMap),
		},
	}

	if errs := evalNvidiaDRAValidations(t, ctx, parsed.validations); len(errs) > 0 {
		return agentSandboxEvalResult{}, errs
	}

	evaluated := map[string]bool{}
	var evalLocal func(string)
	evalExpr := func(expr hcl.Expression) cty.Value {
		for _, tr := range expr.Variables() {
			if tr.RootName() == "local" && len(tr) >= 2 {
				if attr, ok := tr[1].(hcl.TraverseAttr); ok {
					evalLocal(attr.Name)
				}
			}
		}
		val, diags := expr.Value(ctx)
		if diags.HasErrors() {
			t.Fatalf("evaluating HCL expression failed: %v", diags)
		}
		return val
	}
	evalLocal = func(name string) {
		if evaluated[name] {
			return
		}
		expr, ok := parsed.locals[name]
		if !ok {
			t.Fatalf("missing local.%s in kubectl-apply", name)
		}
		evaluated[name] = true
		localMap[name] = evalExpr(expr)
		ctx.Variables["local"] = cty.ObjectVal(maps.Clone(localMap))
	}

	httpCnt, _ := evalExpr(parsed.httpCount).AsBigFloat().Int64()
	modCnt, _ := evalExpr(parsed.modCount).AsBigFloat().Int64()
	return agentSandboxEvalResult{
		httpCount:    httpCnt,
		httpURL:      evalExpr(parsed.httpURL).AsString(),
		modCount:     modCnt,
		valuesYAML:   ctyListToStrings(evalExpr(parsed.valuesYAML)),
		dependencies: ctyListToStrings(evalExpr(parsed.dependencies)),
	}, nil
}

func ctyListToStrings(val cty.Value) []string {
	var out []string
	for it := val.ElementIterator(); it.Next(); {
		_, v := it.Element()
		out = append(out, v.AsString())
	}
	return out
}

func parseAgentSandboxConfigValues(t *testing.T, res agentSandboxEvalResult) map[string]any {
	t.Helper()
	if len(res.valuesYAML) != 2 {
		t.Fatalf("expected 2 values_yaml layers, got %d: %#v", len(res.valuesYAML), res.valuesYAML)
	}
	var cfg map[string]any
	if err := yaml.Unmarshal([]byte(res.valuesYAML[0]), &cfg); err != nil {
		t.Fatalf("unmarshaling config values_yaml[0] failed: %v\n%s", err, res.valuesYAML[0])
	}
	var upstream map[string]any
	if err := yaml.Unmarshal([]byte(res.valuesYAML[1]), &upstream); err != nil {
		t.Fatalf("unmarshaling upstreamManifest values_yaml[1] failed: %v\n%s", err, res.valuesYAML[1])
	}
	if _, ok := upstream["upstreamManifest"]; !ok {
		t.Fatalf("values_yaml[1] missing upstreamManifest key: %#v", upstream)
	}
	return cfg
}

func TestKubectlApplyAgentSandboxDefaults(t *testing.T) {
	parsed := readKubectlApplyAgentSandboxHCL(t)
	res, errs := evalAgentSandboxHCL(t, parsed, agentSandboxEvalInput{
		install:          boolPtr(true),
		upstreamManifest: "apiVersion: v1\nkind: ServiceAccount\nmetadata:\n  name: agent-sandbox-controller\n",
	})
	if len(errs) > 0 {
		t.Fatalf("unexpected validation errors: %v", errs)
	}
	if res.httpCount != 1 || res.modCount != 1 {
		t.Fatalf("counts = (http:%d, mod:%d), want (1, 1)", res.httpCount, res.modCount)
	}
	wantURL := "https://github.com/kubernetes-sigs/agent-sandbox/releases/download/v1.0.15/sandbox-with-extensions.yaml"
	if res.httpURL != wantURL {
		t.Errorf("httpURL = %q, want %q", res.httpURL, wantURL)
	}
	if len(res.dependencies) != 0 {
		t.Errorf("dependencies = %#v, want empty", res.dependencies)
	}

	cfg := parseAgentSandboxConfigValues(t, res)
	if cfg["replicas"] != nil {
		t.Errorf("replicas = %#v, want null to keep the upstream value", cfg["replicas"])
	}
	wantTols := []any{
		map[string]any{
			"key":      "components.gke.io/gke-managed-components",
			"operator": "Equal",
			"value":    "true",
			"effect":   "NoSchedule",
		},
	}
	if !reflect.DeepEqual(cfg["tolerations"], wantTols) {
		t.Errorf("tolerations = %#v, want %#v", cfg["tolerations"], wantTols)
	}
	if !reflect.DeepEqual(cfg["nodeSelector"], map[string]any{}) {
		t.Errorf("nodeSelector = %#v, want empty map", cfg["nodeSelector"])
	}
	if !reflect.DeepEqual(cfg["resources"], map[string]any{}) {
		t.Errorf("resources = %#v, want empty map", cfg["resources"])
	}
	if !reflect.DeepEqual(cfg["extraArgs"], []any{}) {
		t.Errorf("extraArgs = %#v, want empty list", cfg["extraArgs"])
	}
}

func TestKubectlApplyAgentSandboxManifestURL(t *testing.T) {
	parsed := readKubectlApplyAgentSandboxHCL(t)

	t.Run("extensions=false uses sandbox.yaml", func(t *testing.T) {
		res, errs := evalAgentSandboxHCL(t, parsed, agentSandboxEvalInput{
			install:    boolPtr(true),
			version:    strPtr("v1.0.15"),
			extensions: boolPtr(false),
		})
		if len(errs) > 0 {
			t.Fatalf("unexpected validation errors: %v", errs)
		}
		want := "https://github.com/kubernetes-sigs/agent-sandbox/releases/download/v1.0.15/sandbox.yaml"
		if res.httpURL != want {
			t.Errorf("httpURL = %q, want %q", res.httpURL, want)
		}
	})

	t.Run("custom manifest_url overrides version and extensions", func(t *testing.T) {
		custom := "https://example.com/custom-agent-sandbox.yaml"
		res, errs := evalAgentSandboxHCL(t, parsed, agentSandboxEvalInput{
			install:     boolPtr(true),
			version:     strPtr("v1.0.15"),
			extensions:  boolPtr(false),
			manifestURL: &custom,
		})
		if len(errs) > 0 {
			t.Fatalf("unexpected validation errors: %v", errs)
		}
		if res.httpURL != custom {
			t.Errorf("httpURL = %q, want %q", res.httpURL, custom)
		}
	})

	t.Run("whitespace manifest_url falls back to release URL", func(t *testing.T) {
		blank := "   "
		res, errs := evalAgentSandboxHCL(t, parsed, agentSandboxEvalInput{
			install:     boolPtr(true),
			version:     strPtr("v1.1.0"),
			extensions:  boolPtr(true),
			manifestURL: &blank,
		})
		if len(errs) > 0 {
			t.Fatalf("unexpected validation errors: %v", errs)
		}
		want := "https://github.com/kubernetes-sigs/agent-sandbox/releases/download/v1.1.0/sandbox-with-extensions.yaml"
		if res.httpURL != want {
			t.Errorf("httpURL = %q, want %q", res.httpURL, want)
		}
	})
}

func TestKubectlApplyAgentSandboxDedicatedPool(t *testing.T) {
	parsed := readKubectlApplyAgentSandboxHCL(t)

	t.Run("dedicated controller pool sets all overrides", func(t *testing.T) {
		res, errs := evalAgentSandboxHCL(t, parsed, agentSandboxEvalInput{
			install:          boolPtr(true),
			replicas:         floatPtr(2),
			controllerCPU:    strPtr("2"),
			controllerMemory: strPtr("4Gi"),
			nodeSelector:     map[string]string{"workload": "sandbox-controller"},
			tolerations: []nvidiaDRAToleration{
				{key: strPtr("workload"), operator: strPtr("Equal"), value: strPtr("sandbox-controller"), effect: strPtr("NoSchedule")},
			},
			extraArgs:        []string{"--leader-elect"},
			dependencies:     []string{"sandbox-controller-pool"},
			systemNodePoolID: strPtr("system-pool"),
		})
		if len(errs) > 0 {
			t.Fatalf("unexpected validation errors: %v", errs)
		}

		cfg := parseAgentSandboxConfigValues(t, res)
		if cfg["replicas"] != 2 {
			t.Errorf("replicas = %#v, want 2", cfg["replicas"])
		}
		if !reflect.DeepEqual(cfg["nodeSelector"], map[string]any{"workload": "sandbox-controller"}) {
			t.Errorf("nodeSelector = %#v", cfg["nodeSelector"])
		}
		wantTols := []any{
			map[string]any{"key": "workload", "operator": "Equal", "value": "sandbox-controller", "effect": "NoSchedule"},
		}
		if !reflect.DeepEqual(cfg["tolerations"], wantTols) {
			t.Errorf("tolerations = %#v, want %#v", cfg["tolerations"], wantTols)
		}
		wantRes := map[string]any{
			"requests": map[string]any{"cpu": "2", "memory": "4Gi"},
			"limits":   map[string]any{"cpu": "2", "memory": "4Gi"},
		}
		if !reflect.DeepEqual(cfg["resources"], wantRes) {
			t.Errorf("resources = %#v, want %#v", cfg["resources"], wantRes)
		}
		if !reflect.DeepEqual(cfg["extraArgs"], []any{"--leader-elect"}) {
			t.Errorf("extraArgs = %#v, want [--leader-elect]", cfg["extraArgs"])
		}
		wantDeps := []string{"system-pool", "sandbox-controller-pool"}
		if !reflect.DeepEqual(res.dependencies, wantDeps) {
			t.Errorf("dependencies = %#v, want %#v", res.dependencies, wantDeps)
		}
	})

	t.Run("node_selector without tolerations omits default GKE toleration", func(t *testing.T) {
		res, errs := evalAgentSandboxHCL(t, parsed, agentSandboxEvalInput{
			install:      boolPtr(true),
			nodeSelector: map[string]string{"workload": "sandbox-controller"},
		})
		if len(errs) > 0 {
			t.Fatalf("unexpected validation errors: %v", errs)
		}
		cfg := parseAgentSandboxConfigValues(t, res)
		if !reflect.DeepEqual(cfg["tolerations"], []any{}) {
			t.Errorf("tolerations = %#v, want empty list", cfg["tolerations"])
		}
	})

}

func TestKubectlApplyAgentSandboxResourceSizing(t *testing.T) {
	parsed := readKubectlApplyAgentSandboxHCL(t)
	cases := []struct {
		name string
		in   agentSandboxEvalInput
		want map[string]any
	}{
		{
			name: "cpu-only omits memory",
			in:   agentSandboxEvalInput{install: boolPtr(true), controllerCPU: strPtr("500m")},
			want: map[string]any{"requests": map[string]any{"cpu": "500m"}, "limits": map[string]any{"cpu": "500m"}},
		},
		{
			name: "memory-only omits cpu",
			in:   agentSandboxEvalInput{install: boolPtr(true), controllerMemory: strPtr("4Gi")},
			want: map[string]any{"requests": map[string]any{"memory": "4Gi"}, "limits": map[string]any{"memory": "4Gi"}},
		},
		{
			name: "blank cpu and memory produce empty resources",
			in:   agentSandboxEvalInput{install: boolPtr(true), controllerCPU: strPtr(" "), controllerMemory: strPtr("")},
			want: map[string]any{},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, errs := evalAgentSandboxHCL(t, parsed, tc.in)
			if len(errs) > 0 {
				t.Fatalf("unexpected validation errors: %v", errs)
			}
			cfg := parseAgentSandboxConfigValues(t, res)
			if !reflect.DeepEqual(cfg["resources"], tc.want) {
				t.Errorf("resources = %#v, want %#v", cfg["resources"], tc.want)
			}
		})
	}
}

func TestKubectlApplyAgentSandboxDisabledAndNull(t *testing.T) {
	parsed := readKubectlApplyAgentSandboxHCL(t)

	cases := []struct {
		name string
		in   agentSandboxEvalInput
	}{
		{name: "install=false default", in: agentSandboxEvalInput{install: boolPtr(false)}},
		{name: "null agent_sandbox var", in: agentSandboxEvalInput{nullVar: true}},
		{
			name: "null subfields with install=false",
			in: agentSandboxEvalInput{
				install:          nil,
				version:          nil,
				extensions:       nil,
				replicas:         nil,
				nullNodeSelector: true,
				nullTolerations:  true,
				nullExtraArgs:    true,
				nullDependencies: true,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var res agentSandboxEvalResult
			var errs []string
			if tc.name == "null subfields with install=false" {
				res, errs = evalAgentSandboxHCLWithVar(t, parsed, cty.ObjectVal(map[string]cty.Value{
					"install":             cty.NullVal(cty.Bool),
					"version":             cty.NullVal(cty.String),
					"extensions":          cty.NullVal(cty.Bool),
					"controller_replicas": cty.NullVal(cty.Number),
					"controller_cpu":      cty.NullVal(cty.String),
					"controller_memory":   cty.NullVal(cty.String),
					"node_selector":       cty.NullVal(cty.Map(cty.String)),
					"tolerations":         cty.NullVal(cty.List(cty.Object(map[string]cty.Type{"key": cty.String, "operator": cty.String, "value": cty.String, "effect": cty.String}))),
					"extra_args":          cty.NullVal(cty.List(cty.String)),
					"manifest_url":        cty.NullVal(cty.String),
					"dependencies":        cty.NullVal(cty.List(cty.String)),
				}), nil, "")
			} else {
				res, errs = evalAgentSandboxHCL(t, parsed, tc.in)
			}
			if len(errs) > 0 {
				t.Fatalf("unexpected validation errors: %v", errs)
			}
			if res.httpCount != 0 || res.modCount != 0 {
				t.Errorf("counts = (http:%d, mod:%d), want (0, 0)", res.httpCount, res.modCount)
			}
			if len(res.valuesYAML) != 0 {
				t.Errorf("valuesYAML = %#v, want empty", res.valuesYAML)
			}
		})
	}
}

func TestKubectlApplyAgentSandboxValidationErrors(t *testing.T) {
	parsed := readKubectlApplyAgentSandboxHCL(t)

	cases := []struct {
		name       string
		in         agentSandboxEvalInput
		wantSubstr string
	}{
		{
			name:       "version missing v prefix",
			in:         agentSandboxEvalInput{install: boolPtr(true), version: strPtr("1.0.15")},
			wantSubstr: "release tag of v1.0.0 or later",
		},
		{
			name:       "version invalid string",
			in:         agentSandboxEvalInput{install: boolPtr(true), version: strPtr("latest")},
			wantSubstr: "release tag of v1.0.0 or later",
		},
		{
			name:       "version before v1.0.0",
			in:         agentSandboxEvalInput{install: boolPtr(true), version: strPtr("v0.5.6")},
			wantSubstr: "release tag of v1.0.0 or later",
		},
		{
			name:       "replicas zero",
			in:         agentSandboxEvalInput{install: boolPtr(true), replicas: floatPtr(0)},
			wantSubstr: "positive integer (>= 1) or null",
		},
		{
			name:       "replicas negative",
			in:         agentSandboxEvalInput{install: boolPtr(true), replicas: floatPtr(-2)},
			wantSubstr: "positive integer (>= 1) or null",
		},
		{
			name:       "replicas fractional",
			in:         agentSandboxEvalInput{install: boolPtr(true), replicas: floatPtr(1.5)},
			wantSubstr: "positive integer (>= 1) or null",
		},
		{
			name:       "manifest_url http rejected",
			in:         agentSandboxEvalInput{install: boolPtr(true), manifestURL: strPtr("http://example.com/sandbox.yaml")},
			wantSubstr: "start with 'https://'",
		},
		{
			name:       "manifest_url non-url rejected",
			in:         agentSandboxEvalInput{install: boolPtr(true), manifestURL: strPtr("sandbox.yaml")},
			wantSubstr: "start with 'https://'",
		},
		{
			name: "toleration rejects GKE taint effect NO_SCHEDULE",
			in: agentSandboxEvalInput{
				install:     boolPtr(true),
				tolerations: []nvidiaDRAToleration{{key: strPtr("workload"), operator: strPtr("Equal"), value: strPtr("sandbox"), effect: strPtr("NO_SCHEDULE")}},
			},
			wantSubstr: "Kubernetes effect",
		},
		{
			name: "toleration rejects invalid operator",
			in: agentSandboxEvalInput{
				install:     boolPtr(true),
				tolerations: []nvidiaDRAToleration{{key: strPtr("workload"), operator: strPtr("In"), value: strPtr("sandbox"), effect: strPtr("NoSchedule")}},
			},
			wantSubstr: "operator 'Equal', 'Exists', or null",
		},
		{
			name: "toleration rejects non-empty value with Exists",
			in: agentSandboxEvalInput{
				install:     boolPtr(true),
				tolerations: []nvidiaDRAToleration{{key: strPtr("workload"), operator: strPtr("Exists"), value: strPtr("sandbox"), effect: strPtr("NoSchedule")}},
			},
			wantSubstr: "operator 'Exists' must not set a non-empty value",
		},
		{
			name: "toleration rejects omitted key without Exists",
			in: agentSandboxEvalInput{
				install:     boolPtr(true),
				tolerations: []nvidiaDRAToleration{{operator: strPtr("Equal"), value: strPtr("sandbox"), effect: strPtr("NoSchedule")}},
			},
			wantSubstr: "empty or omitted key must set operator to 'Exists'",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, errs := evalAgentSandboxHCL(t, parsed, tc.in)
			if len(errs) == 0 {
				t.Fatalf("expected validation error containing %q, got none", tc.wantSubstr)
			}
			joined := strings.Join(errs, "; ")
			if !strings.Contains(joined, tc.wantSubstr) {
				t.Errorf("validation errors %q do not contain %q", joined, tc.wantSubstr)
			}
		})
	}
}

func TestKubectlApplyAgentSandboxEnabledNullFields(t *testing.T) {
	parsed := readKubectlApplyAgentSandboxHCL(t)
	res, errs := evalAgentSandboxHCL(t, parsed, agentSandboxEvalInput{
		install:          boolPtr(true),
		nullNodeSelector: true,
		nullTolerations:  true,
		nullExtraArgs:    true,
		nullDependencies: true,
	})
	if len(errs) > 0 {
		t.Fatalf("unexpected validation errors: %v", errs)
	}
	cfg := parseAgentSandboxConfigValues(t, res)
	if !reflect.DeepEqual(cfg["nodeSelector"], map[string]any{}) || !reflect.DeepEqual(cfg["extraArgs"], []any{}) {
		t.Errorf("nodeSelector = %#v, extraArgs = %#v, want both empty", cfg["nodeSelector"], cfg["extraArgs"])
	}
	if len(res.dependencies) != 0 {
		t.Errorf("dependencies = %#v, want empty", res.dependencies)
	}

	res, errs = evalAgentSandboxHCL(t, parsed, agentSandboxEvalInput{
		install:     boolPtr(true),
		tolerations: []nvidiaDRAToleration{{operator: strPtr("Exists")}},
	})
	if len(errs) > 0 {
		t.Fatalf("unexpected validation errors: %v", errs)
	}
	want := []any{map[string]any{"operator": "Exists"}}
	if got := parseAgentSandboxConfigValues(t, res)["tolerations"]; !reflect.DeepEqual(got, want) {
		t.Errorf("tolerations = %#v, want %#v", got, want)
	}
}

// agentSandboxTemplateFuncs covers the Helm functions that the chart uses.
func agentSandboxTemplateFuncs() template.FuncMap {
	return template.FuncMap{
		"replace":    func(old, repl, src string) string { return strings.ReplaceAll(src, old, repl) },
		"regexSplit": func(re, s string, n int) []string { return regexp.MustCompile(re).Split(s, n) },
		"regexMatch": func(re, s string) bool { return regexp.MustCompile(re).MatchString(s) },
		"trim":       strings.TrimSpace,
		"kindIs":     func(kind string, v any) bool { return kind == "invalid" && v == nil },
		"int": func(v any) int {
			switch n := v.(type) {
			case int:
				return n
			case int64:
				return int(n)
			case float64:
				return int(n)
			default:
				panic("unsupported int conversion")
			}
		},
		"set":    func(m map[string]any, k string, v any) map[string]any { m[k] = v; return m },
		"list":   func(v ...any) []any { return v },
		"concat": func(lists ...[]any) []any { return slices.Concat(lists...) },
		"dict":   func() map[string]any { return map[string]any{} },
		"mergeOverwrite": func(dst, src map[string]any) map[string]any {
			deepMergeMaps(dst, src)
			return dst
		},
		"fail": func(msg string) (string, error) { return "", errors.New(msg) },
		"default": func(def, v any) any {
			if v == nil {
				return def
			}
			return v
		},
		"fromYaml": func(s string) (map[string]any, error) {
			var m map[string]any
			return m, yaml.Unmarshal([]byte(s), &m)
		},
		"toYaml": func(v any) (string, error) {
			b, err := yaml.Marshal(v)
			return string(b), err
		},
	}
}

func renderAgentSandboxChart(t *testing.T, overrides map[string]any) (map[string]map[string]any, error) {
	t.Helper()
	chartDir := filepath.Join(kubectlApplyModuleDir, "agent-sandbox-chart")
	raw, err := os.ReadFile(filepath.Join(chartDir, "values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	values := map[string]any{}
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatal(err)
	}
	maps.Copy(values, overrides)
	src, err := os.ReadFile(filepath.Join(chartDir, "templates", "manifests.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	tmpl := template.Must(template.New("manifests").Funcs(agentSandboxTemplateFuncs()).Parse(string(src)))
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, map[string]any{"Values": values}); err != nil {
		return nil, err
	}
	byKind := map[string]map[string]any{}
	for dec := yaml.NewDecoder(&buf); ; {
		var m map[string]any
		if err := dec.Decode(&m); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatalf("rendered invalid YAML: %v", err)
		}
		if kind, ok := m["kind"].(string); ok {
			byKind[kind] = m
		}
	}
	return byKind, nil
}

func findHelmDependencyAnchorBlock(t *testing.T) *hclsyntax.Block {
	t.Helper()
	for _, b := range parseHCLFile(t, filepath.Join(kubectlApplyModuleDir, "helm_install", "main.tf")).Blocks {
		if b.Type != "resource" || !slices.Equal(b.Labels, []string{"helm_release", "apply_chart"}) {
			continue
		}
		for _, dyn := range b.Body.Blocks {
			if dyn.Type == "dynamic" && slices.Equal(dyn.Labels, []string{"set"}) {
				if name, _ := dyn.Body.Blocks[0].Body.Attributes["name"].Expr.Value(nil); name.IsKnown() && name.RawEquals(cty.StringVal("tf_dependency_anchor")) {
					return dyn
				}
			}
		}
	}
	t.Fatal("tf_dependency_anchor not found")
	return nil
}

// Helm splits "set" values on commas, so a comma between two dependencies fails the install.
func TestHelmInstallDependencyAnchor(t *testing.T) {
	dyn := findHelmDependencyAnchorBlock(t)
	funcs := map[string]function.Function{"join": stdlib.JoinFunc, "length": stdlib.LengthFunc}
	evalWith := func(deps cty.Value, expr hcl.Expression) cty.Value {
		return evalExpr(t, expr, &hcl.EvalContext{
			Functions: funcs,
			Variables: map[string]cty.Value{"var": cty.ObjectVal(map[string]cty.Value{"dependencies": deps})},
		})
	}
	if got := evalWith(cty.ListValEmpty(cty.String), dyn.Body.Attributes["for_each"].Expr); got.LengthInt() != 0 {
		t.Errorf("empty for_each length = %d, want 0", got.LengthInt())
	}
	deps := cty.ListVal([]cty.Value{cty.StringVal("system"), cty.StringVal("sandbox-controller")})
	if got := evalWith(deps, dyn.Body.Attributes["for_each"].Expr); got.LengthInt() != 1 {
		t.Errorf("non-empty for_each length = %d, want 1", got.LengthInt())
	}
	assertRawEquals(t, "tf_dependency_anchor", evalWith(deps, dyn.Body.Blocks[0].Body.Attributes["value"].Expr), cty.StringVal("system;sandbox-controller"))
}

func TestAgentSandboxChartRender(t *testing.T) {
	const upstream = `apiVersion: v1
kind: Namespace
metadata:
  name: agent-sandbox-system
---
apiVersion: v1
kind: Service
metadata:
  name: agent-sandbox-controller
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: agent-sandbox-controller
spec:
  replicas: 1
  template:
    spec:
      nodeSelector:
        kubernetes.io/os: linux
      containers:
      - name: controller
        args: ["--extensions"]
        resources:
          requests: {cpu: "1", memory: 1Gi}
`
	replicas := 2.0
	hclRes, errs := evalAgentSandboxHCL(t, readKubectlApplyAgentSandboxHCL(t), agentSandboxEvalInput{
		install:          boolPtr(true),
		replicas:         &replicas,
		controllerCPU:    strPtr("2"),
		nodeSelector:     map[string]string{"workload": "sandbox-controller"},
		tolerations:      []nvidiaDRAToleration{{key: strPtr("workload"), operator: strPtr("Equal"), value: strPtr("sandbox-controller"), effect: strPtr("NoSchedule")}},
		extraArgs:        []string{"--test-arg"},
		upstreamManifest: strings.ReplaceAll(upstream, "\n", "\r\n"),
	})
	if len(errs) > 0 {
		t.Fatalf("unexpected HCL validation errors: %v", errs)
	}
	docs, err := renderAgentSandboxChart(t, simulateHelmValuesMerge(t, hclRes.valuesYAML))
	if err != nil {
		t.Fatal(err)
	}
	if docs["Namespace"] != nil || docs["Service"] == nil {
		t.Errorf("want Service kept and Namespace dropped, got %#v", docs)
	}
	spec := docs["Deployment"]["spec"].(map[string]any)
	pod := spec["template"].(map[string]any)["spec"].(map[string]any)
	container := pod["containers"].([]any)[0].(map[string]any)
	for name, tc := range map[string]struct{ got, want any }{
		"replicas":     {spec["replicas"], 2},
		"nodeSelector": {pod["nodeSelector"], map[string]any{"kubernetes.io/os": "linux", "workload": "sandbox-controller"}},
		"tolerations":  {pod["tolerations"], []any{map[string]any{"effect": "NoSchedule", "key": "workload", "operator": "Equal", "value": "sandbox-controller"}}},
		"resources":    {container["resources"], map[string]any{"requests": map[string]any{"cpu": "2", "memory": "1Gi"}, "limits": map[string]any{"cpu": "2"}}},
		"args":         {container["args"], []any{"--extensions", "--test-arg"}},
	} {
		if !reflect.DeepEqual(tc.got, tc.want) {
			t.Errorf("%s = %#v, want %#v", name, tc.got, tc.want)
		}
	}

	docs, err = renderAgentSandboxChart(t, map[string]any{"upstreamManifest": upstream})
	if err != nil {
		t.Fatal(err)
	}
	if got := docs["Deployment"]["spec"].(map[string]any)["replicas"]; got != 1 {
		t.Errorf("null replicas should keep the upstream value 1, got %#v", got)
	}

	if _, err := renderAgentSandboxChart(t, map[string]any{"upstreamManifest": "<html>Sign in</html>"}); err == nil || !strings.Contains(err.Error(), "contains no Deployment") {
		t.Errorf("want an error for a manifest without a Deployment, got %v", err)
	}
}
