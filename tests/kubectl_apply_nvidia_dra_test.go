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
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"
	"github.com/zclconf/go-cty/cty/function/stdlib"
	"gopkg.in/yaml.v3"
)

type nvidiaDRAToleration struct {
	key      *string
	operator *string
	value    *string
	effect   *string
}

type nvidiaDRAEvalInput struct {
	install         bool
	version         string
	acceleratorType string
	tolerations     []nvidiaDRAToleration
	nullTolerations bool
	nullVar         bool
}

type nvidiaDRAParsedHCL struct {
	locals      map[string]hcl.Expression
	validations []validationRule
	valuesYAML  hcl.Expression
}

func strPtr(s string) *string { return &s }

func readKubectlApplyNvidiaDRAHCL(t *testing.T) nvidiaDRAParsedHCL {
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
		if block.Type == "variable" && slices.Equal(block.Labels, []string{"nvidia_dra_driver"}) {
			validations = append(validations, collectValidationRules(block.Body, "validation")...)
		}
	}

	return nvidiaDRAParsedHCL{
		locals:      locals,
		validations: validations,
		valuesYAML:  findBlockAttribute(t, allBlocks, "module", "values_yaml", "install_nvidia_dra_driver"),
	}
}

func buildNvidiaDRAVarValue(in nvidiaDRAEvalInput) cty.Value {
	tolObjType := cty.Object(map[string]cty.Type{
		"key":      cty.String,
		"operator": cty.String,
		"value":    cty.String,
		"effect":   cty.String,
	})
	if in.nullVar {
		return cty.NullVal(cty.Object(map[string]cty.Type{
			"install":          cty.Bool,
			"version":          cty.String,
			"accelerator_type": cty.String,
			"tolerations":      cty.List(tolObjType),
		}))
	}
	ver := in.version
	if ver == "" {
		ver = "v25.3.0"
	}
	accel := in.acceleratorType
	if accel == "" {
		accel = "nvidia-gb200"
	}

	var tolsVal cty.Value
	if in.nullTolerations {
		tolsVal = cty.NullVal(cty.List(tolObjType))
	} else if len(in.tolerations) == 0 {
		tolsVal = cty.ListValEmpty(tolObjType)
	} else {
		elems := make([]cty.Value, len(in.tolerations))
		for i, tol := range in.tolerations {
			elems[i] = cty.ObjectVal(map[string]cty.Value{
				"key":      optStringVal(tol.key),
				"operator": optStringVal(tol.operator),
				"value":    optStringVal(tol.value),
				"effect":   optStringVal(tol.effect),
			})
		}
		tolsVal = cty.ListVal(elems)
	}

	return cty.ObjectVal(map[string]cty.Value{
		"install":          cty.BoolVal(in.install),
		"version":          cty.StringVal(ver),
		"accelerator_type": cty.StringVal(accel),
		"tolerations":      tolsVal,
	})
}

func evalNvidiaDRAValidations(t *testing.T, ctx *hcl.EvalContext, rules []validationRule) []string {
	t.Helper()
	var errs []string
	for _, r := range rules {
		cond, diags := r.condition.Value(ctx)
		if diags.HasErrors() {
			t.Fatalf("validation condition failed to evaluate: %v", diags)
		}
		if !cond.True() {
			msg, msgDiags := r.errorMessage.Value(ctx)
			if msgDiags.HasErrors() {
				t.Fatalf("validation error_message failed to evaluate: %v", msgDiags)
			}
			errs = append(errs, msg.AsString())
		}
	}
	return errs
}

func evalNvidiaDRAValuesYAML(t *testing.T, parsed nvidiaDRAParsedHCL, ctx *hcl.EvalContext, localMap map[string]cty.Value) []string {
	t.Helper()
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
		localMap[name] = evalExpr(expr)
		evaluated[name] = true
		ctx.Variables["local"] = cty.ObjectVal(maps.Clone(localMap))
	}

	valuesVal := evalExpr(parsed.valuesYAML)
	var docs []string
	for it := valuesVal.ElementIterator(); it.Next(); {
		_, v := it.Element()
		docs = append(docs, v.AsString())
	}
	return docs
}

func evalNvidiaDRAHCL(t *testing.T, parsed nvidiaDRAParsedHCL, in nvidiaDRAEvalInput) ([]string, []string) {
	t.Helper()
	funcs := kueuePureEvalFunctions()
	// Terraform's tomap() converts an object/map to a map with unified element type.
	funcs["tomap"] = function.New(&function.Spec{
		Params: []function.Parameter{{Name: "val", Type: cty.DynamicPseudoType}},
		Type: func(args []cty.Value) (cty.Type, error) {
			return cty.Map(cty.String), nil
		},
		Impl: func(args []cty.Value, retType cty.Type) (cty.Value, error) {
			return stdlib.MakeToFunc(cty.Map(cty.String)).Call(args)
		},
	})

	localMap := map[string]cty.Value{}
	ctx := &hcl.EvalContext{
		Functions: funcs,
		Variables: map[string]cty.Value{
			"var": cty.ObjectVal(map[string]cty.Value{
				"nvidia_dra_driver": buildNvidiaDRAVarValue(in),
			}),
			"local": cty.ObjectVal(localMap),
		},
	}

	if errs := evalNvidiaDRAValidations(t, ctx, parsed.validations); len(errs) > 0 {
		return nil, errs
	}
	return evalNvidiaDRAValuesYAML(t, parsed, ctx, localMap), nil
}

func parseNvidiaDRAHelmValues(t *testing.T, docs []string) map[string]any {
	t.Helper()
	if len(docs) != 1 {
		t.Fatalf("expected 1 values_yaml document, got %d", len(docs))
	}
	var out map[string]any
	if err := yaml.Unmarshal([]byte(docs[0]), &out); err != nil {
		t.Fatalf("unmarshaling nvidia_dra_driver values_yaml failed: %v\n%s", err, docs[0])
	}
	return out
}

func extractKubeletPluginTolerations(t *testing.T, vals map[string]any) []map[string]any {
	t.Helper()
	kp, ok := vals["kubeletPlugin"].(map[string]any)
	if !ok {
		t.Fatalf("missing kubeletPlugin map in values: %#v", vals)
	}
	rawList, ok := kp["tolerations"].([]any)
	if !ok {
		t.Fatalf("missing kubeletPlugin.tolerations list in values: %#v", kp)
	}
	res := make([]map[string]any, len(rawList))
	for i, elem := range rawList {
		m, ok := elem.(map[string]any)
		if !ok {
			t.Fatalf("toleration[%d] is not a map: %#v", i, elem)
		}
		res[i] = m
	}
	return res
}

func TestKubectlApplyNvidiaDRADriverDefaults(t *testing.T) {
	parsed := readKubectlApplyNvidiaDRAHCL(t)
	docs, errs := evalNvidiaDRAHCL(t, parsed, nvidiaDRAEvalInput{
		install:         true,
		version:         "25.12.0",
		acceleratorType: "nvidia-vr200",
	})
	if len(errs) > 0 {
		t.Fatalf("unexpected validation errors: %v", errs)
	}

	vals := parseNvidiaDRAHelmValues(t, docs)
	if vals["nvidiaDriverRoot"] != "/home/kubernetes/bin/nvidia" {
		t.Errorf("nvidiaDriverRoot = %v, want /home/kubernetes/bin/nvidia", vals["nvidiaDriverRoot"])
	}
	tols := extractKubeletPluginTolerations(t, vals)
	want := []map[string]any{
		{"key": "nvidia.com/gpu", "operator": "Equal", "value": "present", "effect": "NoSchedule"},
		{"key": "kubernetes.io/arch", "operator": "Equal", "value": "arm64", "effect": "NoSchedule"},
	}
	if !reflect.DeepEqual(tols, want) {
		t.Errorf("default tolerations =\n%#v\nwant:\n%#v", tols, want)
	}

	// Verify accelerator_type is plumbed into kubeletPlugin nodeAffinity.
	kp := vals["kubeletPlugin"].(map[string]any)
	terms := kp["affinity"].(map[string]any)["nodeAffinity"].(map[string]any)["requiredDuringSchedulingIgnoredDuringExecution"].(map[string]any)["nodeSelectorTerms"].([]any)
	exprs := terms[0].(map[string]any)["matchExpressions"].([]any)
	accelVals := exprs[0].(map[string]any)["values"].([]any)
	if !reflect.DeepEqual(accelVals, []any{"nvidia-vr200"}) {
		t.Errorf("kubeletPlugin accelerator_type values = %#v, want [nvidia-vr200]", accelVals)
	}
}

func TestKubectlApplyNvidiaDRADriverExtraTolerations(t *testing.T) {
	parsed := readKubectlApplyNvidiaDRAHCL(t)

	t.Run("appends canary toleration", func(t *testing.T) {
		docs, errs := evalNvidiaDRAHCL(t, parsed, nvidiaDRAEvalInput{
			install:         true,
			version:         "25.12.0",
			acceleratorType: "nvidia-vr200",
			tolerations: []nvidiaDRAToleration{
				{key: strPtr("workload-tier"), operator: strPtr("Equal"), value: strPtr("canary"), effect: strPtr("NoSchedule")},
			},
		})
		if len(errs) > 0 {
			t.Fatalf("unexpected validation errors: %v", errs)
		}
		tols := extractKubeletPluginTolerations(t, parseNvidiaDRAHelmValues(t, docs))
		want := []map[string]any{
			{"key": "nvidia.com/gpu", "operator": "Equal", "value": "present", "effect": "NoSchedule"},
			{"key": "kubernetes.io/arch", "operator": "Equal", "value": "arm64", "effect": "NoSchedule"},
			{"key": "workload-tier", "operator": "Equal", "value": "canary", "effect": "NoSchedule"},
		}
		if !reflect.DeepEqual(tols, want) {
			t.Errorf("tolerations =\n%#v\nwant:\n%#v", tols, want)
		}
	})

	t.Run("deduplicates node pool GPU toleration", func(t *testing.T) {
		docs, errs := evalNvidiaDRAHCL(t, parsed, nvidiaDRAEvalInput{
			install:         true,
			version:         "25.12.0",
			acceleratorType: "nvidia-vr200",
			tolerations: []nvidiaDRAToleration{
				{key: strPtr("nvidia.com/gpu"), operator: strPtr("Equal"), value: strPtr("present"), effect: strPtr("NoSchedule")},
				{key: strPtr("workload-tier"), operator: strPtr("Equal"), value: strPtr("canary"), effect: strPtr("NoSchedule")},
			},
		})
		if len(errs) > 0 {
			t.Fatalf("unexpected validation errors: %v", errs)
		}
		tols := extractKubeletPluginTolerations(t, parseNvidiaDRAHelmValues(t, docs))
		if len(tols) != 3 {
			t.Fatalf("expected 3 deduplicated tolerations, got %d: %#v", len(tols), tols)
		}
	})

	t.Run("omits null fields for operator Exists", func(t *testing.T) {
		docs, errs := evalNvidiaDRAHCL(t, parsed, nvidiaDRAEvalInput{
			install:         true,
			version:         "25.12.0",
			acceleratorType: "nvidia-vr200",
			tolerations: []nvidiaDRAToleration{
				{operator: strPtr("Exists")},
				{key: strPtr("workload-tier"), operator: strPtr("Exists"), effect: strPtr("NoSchedule")},
			},
		})
		if len(errs) > 0 {
			t.Fatalf("unexpected validation errors: %v", errs)
		}
		tols := extractKubeletPluginTolerations(t, parseNvidiaDRAHelmValues(t, docs))
		want := []map[string]any{
			{"key": "nvidia.com/gpu", "operator": "Equal", "value": "present", "effect": "NoSchedule"},
			{"key": "kubernetes.io/arch", "operator": "Equal", "value": "arm64", "effect": "NoSchedule"},
			{"operator": "Exists"},
			{"key": "workload-tier", "operator": "Exists", "effect": "NoSchedule"},
		}
		if !reflect.DeepEqual(tols, want) {
			t.Errorf("tolerations =\n%#v\nwant:\n%#v", tols, want)
		}
	})

	t.Run("null tolerations falls back to defaults", func(t *testing.T) {
		docs, errs := evalNvidiaDRAHCL(t, parsed, nvidiaDRAEvalInput{
			install:         true,
			version:         "25.12.0",
			acceleratorType: "nvidia-vr200",
			nullTolerations: true,
		})
		if len(errs) > 0 {
			t.Fatalf("unexpected validation errors: %v", errs)
		}
		tols := extractKubeletPluginTolerations(t, parseNvidiaDRAHelmValues(t, docs))
		if len(tols) != 2 {
			t.Fatalf("expected 2 default tolerations, got %d: %#v", len(tols), tols)
		}
	})

	t.Run("null nvidia_dra_driver variable passes validations and yields empty values", func(t *testing.T) {
		docs, errs := evalNvidiaDRAHCL(t, parsed, nvidiaDRAEvalInput{
			nullVar: true,
		})
		if len(errs) > 0 {
			t.Fatalf("unexpected validation errors for null nvidia_dra_driver: %v", errs)
		}
		if len(docs) != 1 || docs[0] != "" {
			t.Fatalf("expected single empty values_yaml when nvidia_dra_driver is null, got %#v", docs)
		}
	})
}

func TestKubectlApplyNvidiaDRADriverValidationErrors(t *testing.T) {
	parsed := readKubectlApplyNvidiaDRAHCL(t)

	cases := []struct {
		name       string
		toleration nvidiaDRAToleration
		wantSubstr string
	}{
		{
			name:       "rejects GKE taint effect spelling NO_SCHEDULE",
			toleration: nvidiaDRAToleration{key: strPtr("workload-tier"), operator: strPtr("Equal"), value: strPtr("canary"), effect: strPtr("NO_SCHEDULE")},
			wantSubstr: "Kubernetes effect",
		},
		{
			name:       "rejects invalid operator",
			toleration: nvidiaDRAToleration{key: strPtr("workload-tier"), operator: strPtr("In"), value: strPtr("canary"), effect: strPtr("NoSchedule")},
			wantSubstr: "operator 'Equal', 'Exists', or null",
		},
		{
			name:       "rejects non-empty value with operator Exists",
			toleration: nvidiaDRAToleration{key: strPtr("workload-tier"), operator: strPtr("Exists"), value: strPtr("canary"), effect: strPtr("NoSchedule")},
			wantSubstr: "operator 'Exists' must not set a non-empty value",
		},
		{
			name:       "rejects omitted key without operator Exists",
			toleration: nvidiaDRAToleration{operator: strPtr("Equal"), value: strPtr("canary"), effect: strPtr("NoSchedule")},
			wantSubstr: "empty or omitted key must set operator to 'Exists'",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, errs := evalNvidiaDRAHCL(t, parsed, nvidiaDRAEvalInput{
				install:         true,
				version:         "25.12.0",
				acceleratorType: "nvidia-vr200",
				tolerations:     []nvidiaDRAToleration{tc.toleration},
			})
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
