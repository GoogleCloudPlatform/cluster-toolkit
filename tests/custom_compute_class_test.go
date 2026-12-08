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
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"
	"github.com/zclconf/go-cty/cty/function/stdlib"
	sigsyaml "sigs.k8s.io/yaml"
)

const customComputeClassModuleDir = "../modules/management/custom-compute-class"

type cccEvalInput struct {
	clusterID          string
	projectID          *string
	moduleID           string
	gkeClusterExists   bool
	computeClasses     cty.Value
	customManifestPath *string
	customTemplateVars cty.Value
}

type cccParsedHCL struct {
	locals          map[string]hcl.Expression
	validations     map[string][]validationRule
	preconditions   []validationRule
	applyManifests  hcl.Expression
	outputClassName hcl.Expression
}

type cccEvalResult struct {
	applyManifests []cty.Value
	classNames     []string
	validationErrs []string
	precondErrs    []string
}

func cccEvalFunctions() map[string]function.Function {
	funcs := kueueEvalFunctions()
	// Terraform replace(str, substr, repl) treats "/.../" as regex.
	terraformReplaceFn := function.New(&function.Spec{
		Params: []function.Parameter{
			{Name: "str", Type: cty.String},
			{Name: "substr", Type: cty.String},
			{Name: "replace", Type: cty.String},
		},
		Type: function.StaticReturnType(cty.String),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			s := args[0].AsString()
			pat := args[1].AsString()
			repl := args[2].AsString()
			if len(pat) >= 2 && strings.HasPrefix(pat, "/") && strings.HasSuffix(pat, "/") {
				re, err := regexp.Compile(pat[1 : len(pat)-1])
				if err != nil {
					return cty.NilVal, err
				}
				return cty.StringVal(re.ReplaceAllString(s, repl)), nil
			}
			return cty.StringVal(strings.ReplaceAll(s, pat, repl)), nil
		},
	})
	startswithFn := function.New(&function.Spec{
		Params: []function.Parameter{{Type: cty.String}, {Type: cty.String}},
		Type:   function.StaticReturnType(cty.Bool),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			return cty.BoolVal(strings.HasPrefix(args[0].AsString(), args[1].AsString())), nil
		},
	})
	sha1Fn := function.New(&function.Spec{
		Params: []function.Parameter{{Type: cty.String}},
		Type:   function.StaticReturnType(cty.String),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			sum := sha1.Sum([]byte(args[0].AsString()))
			return cty.StringVal(hex.EncodeToString(sum[:])), nil
		},
	})
	sha256Fn := function.New(&function.Spec{
		Params: []function.Parameter{{Type: cty.String}},
		Type:   function.StaticReturnType(cty.String),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			sum := sha256.Sum256([]byte(args[0].AsString()))
			return cty.StringVal(hex.EncodeToString(sum[:])), nil
		},
	})
	funcs["floor"] = stdlib.FloorFunc
	funcs["length"] = function.New(&function.Spec{
		Params: []function.Parameter{{Name: "val", Type: cty.DynamicPseudoType}},
		Type: func(args []cty.Value) (cty.Type, error) {
			return cty.Number, nil
		},
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			v := args[0]
			if !v.IsKnown() {
				return cty.UnknownVal(cty.Number), nil
			}
			if v.Type() == cty.String {
				return cty.NumberIntVal(int64(utf8.RuneCountInString(v.AsString()))), nil
			}
			if v.Type().IsObjectType() {
				return cty.NumberIntVal(int64(len(v.Type().AttributeTypes()))), nil
			}
			return stdlib.Length(v)
		},
	})
	funcs["alltrue"] = function.New(&function.Spec{
		Params: []function.Parameter{{Type: cty.List(cty.Bool)}},
		Type:   function.StaticReturnType(cty.Bool),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			hasUnknown := false
			for it := args[0].ElementIterator(); it.Next(); {
				_, v := it.Element()
				if !v.IsKnown() {
					hasUnknown = true
					continue
				}
				if v.IsNull() || !v.True() {
					return cty.False, nil
				}
			}
			if hasUnknown {
				return cty.UnknownVal(cty.Bool), nil
			}
			return cty.True, nil
		},
	})
	funcs["lower"] = stdlib.LowerFunc
	funcs["replace"] = terraformReplaceFn
	funcs["sha1"] = sha1Fn
	funcs["sha256"] = sha256Fn
	funcs["split"] = stdlib.SplitFunc
	funcs["startswith"] = startswithFn
	funcs["substr"] = stdlib.SubstrFunc
	funcs["trim"] = stdlib.TrimFunc
	funcs["yamlencode"] = function.New(&function.Spec{
		Params: []function.Parameter{{Name: "val", Type: cty.DynamicPseudoType, AllowNull: true}},
		Type:   function.StaticReturnType(cty.String),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			if !args[0].IsWhollyKnown() {
				return cty.UnknownVal(cty.String), nil
			}
			return kueueEvalFunctions()["yamlencode"].Call(args)
		},
	})
	return funcs
}

func readCustomComputeClassHCL(t *testing.T) cccParsedHCL {
	t.Helper()
	tfPaths, err := filepath.Glob(filepath.Join(customComputeClassModuleDir, "*.tf"))
	if err != nil || len(tfPaths) == 0 {
		t.Fatalf("globbing %s/*.tf failed: paths=%v err=%v", customComputeClassModuleDir, tfPaths, err)
	}
	slices.Sort(tfPaths)

	locals := make(map[string]hcl.Expression)
	validations := make(map[string][]validationRule)
	var preconditions []validationRule
	var allBlocks []*hclsyntax.Block

	for _, p := range tfPaths {
		body := parseHCLFile(t, p)
		allBlocks = append(allBlocks, flattenBlocks(body)...)
		for _, block := range body.Blocks {
			switch {
			case block.Type == "locals":
				for name, attr := range block.Body.Attributes {
					locals[name] = attr.Expr
				}
			case block.Type == "variable" && len(block.Labels) == 1:
				validations[block.Labels[0]] = collectValidationRules(block.Body, "validation")
			case block.Type == "resource" && slices.Equal(block.Labels, []string{"terraform_data", "validate_manifests"}):
				preconditions = append(preconditions, collectValidationRules(block.Body, "precondition")...)
			}
		}
	}

	return cccParsedHCL{
		locals:          locals,
		validations:     validations,
		preconditions:   preconditions,
		applyManifests:  findBlockAttribute(t, allBlocks, "module", "apply_manifests", "kubectl_apply"),
		outputClassName: findBlockAttribute(t, allBlocks, "output", "value", "compute_class_names"),
	}
}

func evalCustomComputeClassHCL(t *testing.T, parsed cccParsedHCL, in cccEvalInput, skipValidation bool) cccEvalResult {
	t.Helper()
	clusterID := in.clusterID
	if clusterID == "" {
		clusterID = "projects/test-proj/locations/us-central1/clusters/test-cluster"
	}
	moduleID := in.moduleID
	if moduleID == "" {
		moduleID = "custom-compute-class"
	}
	computeClasses := in.computeClasses
	if computeClasses == cty.NilVal {
		computeClasses = cty.ListValEmpty(cty.DynamicPseudoType)
	}
	tmplVars := in.customTemplateVars
	if tmplVars == cty.NilVal {
		tmplVars = cty.EmptyObjectVal
	}

	localMap := map[string]cty.Value{}
	ctx := &hcl.EvalContext{
		Functions: cccEvalFunctions(),
		Variables: map[string]cty.Value{
			"path": cty.ObjectVal(map[string]cty.Value{"module": cty.StringVal(customComputeClassModuleDir)}),
			"var": cty.ObjectVal(map[string]cty.Value{
				"project_id":             optStringVal(in.projectID),
				"cluster_id":             cty.StringVal(clusterID),
				"cluster_endpoint":       cty.NullVal(cty.String),
				"access_token":           cty.NullVal(cty.String),
				"cluster_ca_certificate": cty.NullVal(cty.String),
				"gke_cluster_exists":     cty.BoolVal(in.gkeClusterExists),
				"compute_classes":        computeClasses,
				"custom_manifest_path":   optStringVal(in.customManifestPath),
				"custom_template_vars":   tmplVars,
				"module_id":              cty.StringVal(moduleID),
			}),
			"local": cty.ObjectVal(localMap),
		},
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
			t.Fatalf("HCL evaluation failed: %v", diags)
		}
		return val
	}
	evalLocal = func(name string) {
		if evaluated[name] {
			return
		}
		expr, ok := parsed.locals[name]
		if !ok {
			t.Fatalf("missing local.%s in custom-compute-class", name)
		}
		evaluated[name] = true
		localMap[name] = evalExpr(expr)
		ctx.Variables["local"] = cty.ObjectVal(localMap)
	}

	evalCCCValidationRules := func(rules []validationRule) []string {
		var failed []string
		for _, r := range rules {
			v := evalExpr(r.condition)
			if !v.IsKnown() || v.IsNull() {
				continue
			}
			if !v.True() {
				failed = append(failed, evalExpr(r.errorMessage).AsString())
			}
		}
		return failed
	}

	var validationErrs []string
	for _, varName := range []string{"cluster_id", "compute_classes", "custom_template_vars", "module_id"} {
		validationErrs = append(validationErrs, evalCCCValidationRules(parsed.validations[varName])...)
	}
	if len(validationErrs) > 0 && !skipValidation {
		return cccEvalResult{validationErrs: validationErrs}
	}

	precondErrs := evalCCCValidationRules(parsed.preconditions)
	if len(precondErrs) > 0 && !skipValidation {
		return cccEvalResult{validationErrs: validationErrs, precondErrs: precondErrs}
	}

	var manifests []cty.Value
	applyVal := evalExpr(parsed.applyManifests)
	for it := applyVal.ElementIterator(); it.Next(); {
		_, elem := it.Element()
		manifests = append(manifests, elem)
	}

	var classNames []string
	outVal := evalExpr(parsed.outputClassName)
	for it := outVal.ElementIterator(); it.Next(); {
		_, elem := it.Element()
		classNames = append(classNames, elem.AsString())
	}

	return cccEvalResult{
		applyManifests: manifests,
		classNames:     classNames,
		validationErrs: validationErrs,
		precondErrs:    precondErrs,
	}
}

func makePriorityObj(overrides map[string]cty.Value) cty.Value {
	gpuType := cty.Object(map[string]cty.Type{
		"type":           cty.String,
		"count":          cty.Number,
		"driver_version": cty.String,
	})
	tpuType := cty.Object(map[string]cty.Type{
		"type":     cty.String,
		"count":    cty.Number,
		"topology": cty.String,
	})
	resSpecificType := cty.List(cty.Object(map[string]cty.Type{
		"name":    cty.String,
		"project": cty.String,
		"zones":   cty.List(cty.String),
	}))
	reservationsType := cty.Object(map[string]cty.Type{
		"affinity": cty.String,
		"specific": resSpecificType,
	})
	m := map[string]cty.Value{
		"machine_family":           cty.NullVal(cty.String),
		"machine_type":             cty.NullVal(cty.String),
		"spot":                     cty.NullVal(cty.Bool),
		"flex_start":               cty.False,
		"max_run_duration_seconds": cty.NullVal(cty.Number),
		"gpu":                      cty.NullVal(gpuType),
		"tpu":                      cty.NullVal(tpuType),
		"reservations":             cty.NullVal(reservationsType),
		"nodepools":                cty.ListValEmpty(cty.String),
		"min_cores":                cty.NullVal(cty.Number),
		"min_memory_gb":            cty.NullVal(cty.Number),
		"min_cpu_platform":         cty.NullVal(cty.String),
		"placement_policy_name":    cty.NullVal(cty.String),
		"zones":                    cty.ListValEmpty(cty.String),
	}
	maps.Copy(m, overrides)
	return cty.ObjectVal(m)
}

func makeComputeClassObj(name string, priorities []cty.Value, overrides map[string]cty.Value) cty.Value {
	m := map[string]cty.Value{
		"name":                    cty.StringVal(name),
		"description":             cty.StringVal(""),
		"node_pool_auto_creation": cty.NullVal(cty.Bool),
		"autopilot":               cty.False,
		"when_unsatisfiable":      cty.NullVal(cty.String),
		"active_migration":        cty.NullVal(cty.Bool),
		"priorities":              cty.TupleVal(priorities),
		"node_pool_config":        cty.NullVal(cty.DynamicPseudoType),
		"autoscaling_policy":      cty.NullVal(cty.DynamicPseudoType),
	}
	maps.Copy(m, overrides)
	return cty.ObjectVal(m)
}

func TestCustomComputeClassNullableDefaultsAndTPULadder(t *testing.T) {
	parsed := readCustomComputeClassHCL(t)

	// 1. Minimal ComputeClass omits optional defaults (nodePoolAutoCreation, nodePoolConfig, imageStreaming, gvnic, imageType).
	minimalCC := makeComputeClassObj("minimal-ccc", []cty.Value{
		makePriorityObj(map[string]cty.Value{"machine_family": cty.StringVal("c3")}),
	}, map[string]cty.Value{
		"node_pool_config": cty.ObjectVal(map[string]cty.Value{
			"image_type":      cty.NullVal(cty.String),
			"service_account": cty.NullVal(cty.String),
			"node_labels":     cty.MapValEmpty(cty.String),
			"taints":          cty.ListValEmpty(cty.DynamicPseudoType),
			"gvnic_enabled":   cty.NullVal(cty.Bool),
			"image_streaming": cty.NullVal(cty.Bool),
		}),
	})

	res := evalCustomComputeClassHCL(t, parsed, cccEvalInput{
		computeClasses: cty.TupleVal([]cty.Value{minimalCC}),
	}, false)
	if len(res.validationErrs) > 0 || len(res.precondErrs) > 0 {
		t.Fatalf("unexpected errors: val=%v pre=%v", res.validationErrs, res.precondErrs)
	}
	if len(res.applyManifests) != 1 || !slices.Equal(res.classNames, []string{"minimal-ccc"}) {
		t.Fatalf("unexpected manifests/names: manifests=%d names=%v", len(res.applyManifests), res.classNames)
	}
	var doc map[string]any
	if err := sigsyaml.Unmarshal([]byte(res.applyManifests[0].GetAttr("content").AsString()), &doc); err != nil {
		t.Fatal(err)
	}
	spec := doc["spec"].(map[string]any)
	for _, omitted := range []string{"nodePoolAutoCreation", "nodePoolConfig", "autoscalingPolicy", "autopilot", "whenUnsatisfiable", "activeMigration"} {
		if _, exists := spec[omitted]; exists {
			t.Fatalf("expected %s to be omitted when unset/null, got %#v", omitted, spec)
		}
	}

	// 2. TPU Reservations -> Spot -> Flex-Start ladder + valueless Exists taint + explicit lowercase imageType.
	tpuObj := cty.ObjectVal(map[string]cty.Value{
		"type":     cty.StringVal("tpu-v6e-slice"),
		"count":    cty.NumberIntVal(4),
		"topology": cty.StringVal("2x2"),
	})
	tpuCC := makeComputeClassObj("tpu-v6e-priority", []cty.Value{
		makePriorityObj(map[string]cty.Value{
			"tpu":  tpuObj,
			"spot": cty.False,
			"reservations": cty.ObjectVal(map[string]cty.Value{
				"affinity": cty.StringVal("Specific"),
				"specific": cty.ListVal([]cty.Value{cty.ObjectVal(map[string]cty.Value{
					"name":    cty.StringVal("my-res"),
					"project": cty.StringVal("my-proj"),
					"zones":   cty.ListVal([]cty.Value{cty.StringVal("us-east5-a")}),
				})}),
			}),
		}),
		makePriorityObj(map[string]cty.Value{
			"tpu":                      tpuObj,
			"flex_start":               cty.True,
			"max_run_duration_seconds": cty.NumberIntVal(604800),
		}),
	}, map[string]cty.Value{
		"node_pool_auto_creation": cty.True,
		"when_unsatisfiable":      cty.StringVal("DoNotScaleUp"),
		"node_pool_config": cty.ObjectVal(map[string]cty.Value{
			"image_type":      cty.StringVal("COS_CONTAINERD"),
			"service_account": cty.NullVal(cty.String),
			"node_labels":     cty.MapValEmpty(cty.String),
			"taints": cty.TupleVal([]cty.Value{cty.ObjectVal(map[string]cty.Value{
				"key":    cty.StringVal("dedicated"),
				"value":  cty.NullVal(cty.String),
				"effect": cty.StringVal("NoSchedule"),
			})}),
			"gvnic_enabled":   cty.NullVal(cty.Bool),
			"image_streaming": cty.NullVal(cty.Bool),
		}),
	})

	res = evalCustomComputeClassHCL(t, parsed, cccEvalInput{
		computeClasses: cty.TupleVal([]cty.Value{tpuCC}),
	}, false)
	if len(res.validationErrs) > 0 || len(res.precondErrs) > 0 {
		t.Fatalf("unexpected errors: val=%v pre=%v", res.validationErrs, res.precondErrs)
	}
	if err := sigsyaml.Unmarshal([]byte(res.applyManifests[0].GetAttr("content").AsString()), &doc); err != nil {
		t.Fatal(err)
	}
	spec = doc["spec"].(map[string]any)
	if spec["whenUnsatisfiable"] != "DoNotScaleUp" {
		t.Fatalf("expected whenUnsatisfiable=DoNotScaleUp, got %#v", spec["whenUnsatisfiable"])
	}
	npc := spec["nodePoolConfig"].(map[string]any)
	if npc["imageType"] != "cos_containerd" {
		t.Fatalf("expected lowercased imageType cos_containerd, got %#v", npc["imageType"])
	}
	taint := npc["taints"].([]any)[0].(map[string]any)
	if _, hasVal := taint["value"]; hasVal {
		t.Fatalf("expected null taint value to be omitted, got %#v", taint)
	}

	// 3. active_migration, explicit machine_type + gpu, and standalone nodepools fallback.
	gpuCC := makeComputeClassObj("gpu-a3-active", []cty.Value{
		makePriorityObj(map[string]cty.Value{
			"machine_type": cty.StringVal("a3-highgpu-8g"),
			"gpu": cty.ObjectVal(map[string]cty.Value{
				"type":           cty.StringVal("nvidia-h100-80gb"),
				"count":          cty.NumberIntVal(8),
				"driver_version": cty.StringVal("latest"),
			}),
			"reservations": cty.ObjectVal(map[string]cty.Value{
				"affinity": cty.StringVal("Specific"),
				"specific": cty.ListVal([]cty.Value{cty.ObjectVal(map[string]cty.Value{
					"name":    cty.StringVal("a3-res"),
					"project": cty.NullVal(cty.String),
					"zones":   cty.ListValEmpty(cty.String),
				})}),
			}),
		}),
		makePriorityObj(map[string]cty.Value{
			"nodepools": cty.ListVal([]cty.Value{cty.StringVal("fallback-gpu-pool")}),
		}),
	}, map[string]cty.Value{
		"active_migration": cty.True,
	})

	res = evalCustomComputeClassHCL(t, parsed, cccEvalInput{
		computeClasses: cty.TupleVal([]cty.Value{gpuCC}),
	}, false)
	if len(res.validationErrs) > 0 || len(res.precondErrs) > 0 {
		t.Fatalf("unexpected errors for gpu/machine_type/nodepools: val=%v pre=%v", res.validationErrs, res.precondErrs)
	}
	if err := sigsyaml.Unmarshal([]byte(res.applyManifests[0].GetAttr("content").AsString()), &doc); err != nil {
		t.Fatal(err)
	}
	spec = doc["spec"].(map[string]any)
	am, ok := spec["activeMigration"].(map[string]any)
	if !ok || am["optimizeRulePriority"] != true {
		t.Fatalf("expected activeMigration.optimizeRulePriority=true, got %#v", spec["activeMigration"])
	}
	prios := spec["priorities"].([]any)
	p0 := prios[0].(map[string]any)
	if p0["machineType"] != "a3-highgpu-8g" {
		t.Fatalf("expected machineType=a3-highgpu-8g, got %#v", p0["machineType"])
	}
	gpuMap := p0["gpu"].(map[string]any)
	if gpuMap["type"] != "nvidia-h100-80gb" || gpuMap["driverVersion"] != "latest" {
		t.Fatalf("unexpected gpu block: %#v", gpuMap)
	}
	p1 := prios[1].(map[string]any)
	if !slices.Equal([]string{"fallback-gpu-pool"}, []string{p1["nodepools"].([]any)[0].(string)}) {
		t.Fatalf("expected nodepools=[fallback-gpu-pool], got %#v", p1["nodepools"])
	}
}

func TestCustomComputeClassUnknownFieldsKeepPlanTimeKeysKnown(t *testing.T) {
	parsed := readCustomComputeClassHCL(t)

	unknownCC := makeComputeClassObj("known-name-ccc", []cty.Value{
		makePriorityObj(map[string]cty.Value{
			"machine_family":        cty.StringVal("c3"),
			"placement_policy_name": cty.UnknownVal(cty.String),
		}),
	}, map[string]cty.Value{
		"node_pool_config": cty.ObjectVal(map[string]cty.Value{
			"image_type":      cty.StringVal("cos_containerd"),
			"service_account": cty.UnknownVal(cty.String),
			"node_labels":     cty.MapValEmpty(cty.String),
			"taints":          cty.ListValEmpty(cty.DynamicPseudoType),
			"gvnic_enabled":   cty.NullVal(cty.Bool),
			"image_streaming": cty.NullVal(cty.Bool),
		}),
	})

	res := evalCustomComputeClassHCL(t, parsed, cccEvalInput{
		computeClasses: cty.TupleVal([]cty.Value{unknownCC}),
	}, true)
	if len(res.applyManifests) != 1 {
		t.Fatalf("expected 1 manifest, got %d", len(res.applyManifests))
	}
	nameVal := res.applyManifests[0].GetAttr("name")
	if !nameVal.IsKnown() || nameVal.IsNull() || !strings.HasPrefix(nameVal.AsString(), "known-name-ccc-") {
		t.Fatalf("expected known deterministic manifest name even when service_account/placement_policy_name are unknown, got %#v", nameVal)
	}
	if len(nameVal.AsString()) > 44 {
		t.Fatalf("manifest name %q exceeds 44 chars", nameVal.AsString())
	}
}

func TestCustomComputeClassHashedTemplateAndMultiDocSplit(t *testing.T) {
	parsed := readCustomComputeClassHCL(t)

	// Mimic ghpc_stage() hashed .tftpl filename and verify ---- / ---word inside block scalars + `...` end marker.
	tmplPath := filepath.Join(t.TempDir(), "custom-cc.yaml.tftpl_0123456789")
	tmplSrc := `# leading comment
--- # first doc
apiVersion: cloud.google.com/v1
kind: ComputeClass
metadata:
  name: ${class_name}
spec:
  description: |
    ----
    ---not-a-separator
  nodePoolAutoCreation:
    enabled: true
  priorities:
    - machineFamily: c3
...
# trailing comment-only block
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: helper-cm
data:
  key: val
`
	if err := os.WriteFile(tmplPath, []byte(strings.ReplaceAll(tmplSrc, "\n", "\r\n")), 0o600); err != nil {
		t.Fatal(err)
	}

	res := evalCustomComputeClassHCL(t, parsed, cccEvalInput{
		customManifestPath: &tmplPath,
		customTemplateVars: cty.ObjectVal(map[string]cty.Value{"class_name": cty.StringVal("staged-ccc")}),
	}, false)
	if len(res.validationErrs) > 0 || len(res.precondErrs) > 0 {
		t.Fatalf("unexpected errors: val=%v pre=%v", res.validationErrs, res.precondErrs)
	}
	if len(res.applyManifests) != 2 {
		t.Fatalf("expected 2 manifests, got %d", len(res.applyManifests))
	}
	if !slices.Equal(res.classNames, []string{"staged-ccc"}) {
		t.Fatalf("expected only ComputeClass name in compute_class_names, got %v", res.classNames)
	}
	var firstDoc map[string]any
	if err := sigsyaml.Unmarshal([]byte(res.applyManifests[0].GetAttr("content").AsString()), &firstDoc); err != nil {
		t.Fatal(err)
	}
	desc := firstDoc["spec"].(map[string]any)["description"].(string)
	if !strings.Contains(desc, "----\n---not-a-separator") {
		t.Fatalf("block scalar lines were corrupted by YAML splitting: %q", desc)
	}
}

func TestCustomComputeClassValidationGuardrails(t *testing.T) {
	parsed := readCustomComputeClassHCL(t)

	badYAMLPath := filepath.Join(t.TempDir(), "non-string-apiversion.yaml")
	if err := os.WriteFile(badYAMLPath, []byte("apiVersion: 1\nkind: ComputeClass\nmetadata:\n  name: bad-api\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	dupYAMLPath := filepath.Join(t.TempDir(), "dup-cc.yaml")
	if err := os.WriteFile(dupYAMLPath, []byte("apiVersion: cloud.google.com/v1\nkind: ComputeClass\nmetadata:\n  name: dup-name\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	basePrio := makePriorityObj(map[string]cty.Value{"machine_family": cty.StringVal("c3")})

	cases := []struct {
		name       string
		in         cccEvalInput
		wantSubstr string
	}{
		{
			name:       "invalid_cluster_id",
			in:         cccEvalInput{clusterID: "bad-cluster-id"},
			wantSubstr: "projects/PROJECT_ID/locations/LOCATION/clusters/CLUSTER_NAME",
		},
		{
			name:       "blank_module_id",
			in:         cccEvalInput{moduleID: " "},
			wantSubstr: "module_id must be a non-empty string",
		},
		{
			name:       "non_mapping_template_vars",
			in:         cccEvalInput{customTemplateVars: cty.TupleVal([]cty.Value{cty.StringVal("bad")})},
			wantSubstr: "custom_template_vars must be a mapping",
		},
		{
			name: "duplicate_inline_names",
			in: cccEvalInput{
				computeClasses: cty.TupleVal([]cty.Value{
					makeComputeClassObj("dup-cc", []cty.Value{basePrio}, nil),
					makeComputeClassObj("dup-cc", []cty.Value{basePrio}, nil),
				}),
			},
			wantSubstr: "unique name",
		},
		{
			name: "flex_start_with_spot",
			in: cccEvalInput{
				computeClasses: cty.TupleVal([]cty.Value{
					makeComputeClassObj("bad-combo", []cty.Value{
						makePriorityObj(map[string]cty.Value{
							"machine_family": cty.StringVal("a3"),
							"flex_start":     cty.True,
							"spot":           cty.True,
						}),
					}, nil),
				}),
			},
			wantSubstr: "flex_start cannot be combined with spot = true",
		},
		{
			name: "autopilot_with_nap_disabled",
			in: cccEvalInput{
				computeClasses: cty.TupleVal([]cty.Value{
					makeComputeClassObj("bad-autopilot", []cty.Value{basePrio}, map[string]cty.Value{
						"autopilot":               cty.True,
						"node_pool_auto_creation": cty.False,
					}),
				}),
			},
			wantSubstr: "node_pool_auto_creation cannot be disabled",
		},
		{
			name: "empty_taint_key",
			in: cccEvalInput{
				computeClasses: cty.TupleVal([]cty.Value{
					makeComputeClassObj("bad-taint", []cty.Value{basePrio}, map[string]cty.Value{
						"node_pool_config": cty.ObjectVal(map[string]cty.Value{
							"image_type":      cty.NullVal(cty.String),
							"service_account": cty.NullVal(cty.String),
							"node_labels":     cty.MapValEmpty(cty.String),
							"taints": cty.TupleVal([]cty.Value{cty.ObjectVal(map[string]cty.Value{
								"key":    cty.StringVal("  "),
								"value":  cty.NullVal(cty.String),
								"effect": cty.StringVal("NoSchedule"),
							})}),
							"gvnic_enabled":   cty.NullVal(cty.Bool),
							"image_streaming": cty.NullVal(cty.Bool),
						}),
					}),
				}),
			},
			wantSubstr: "taint's key and effect must be non-empty strings",
		},
		{
			name: "invalid_taint_effect",
			in: cccEvalInput{
				computeClasses: cty.TupleVal([]cty.Value{
					makeComputeClassObj("bad-taint-effect", []cty.Value{basePrio}, map[string]cty.Value{
						"node_pool_config": cty.ObjectVal(map[string]cty.Value{
							"image_type":      cty.NullVal(cty.String),
							"service_account": cty.NullVal(cty.String),
							"node_labels":     cty.MapValEmpty(cty.String),
							"taints": cty.TupleVal([]cty.Value{cty.ObjectVal(map[string]cty.Value{
								"key":    cty.StringVal("dedicated"),
								"value":  cty.NullVal(cty.String),
								"effect": cty.StringVal("InvalidEffect"),
							})}),
							"gvnic_enabled":   cty.NullVal(cty.Bool),
							"image_streaming": cty.NullVal(cty.Bool),
						}),
					}),
				}),
			},
			wantSubstr: "Each taint effect must be one of: NoSchedule, PreferNoSchedule, NoExecute.",
		},
		{
			name: "machine_family_and_machine_type_together",
			in: cccEvalInput{
				computeClasses: cty.TupleVal([]cty.Value{
					makeComputeClassObj("bad-mt-mf", []cty.Value{
						makePriorityObj(map[string]cty.Value{
							"machine_family": cty.StringVal("c3"),
							"machine_type":   cty.StringVal("c3-standard-4"),
						}),
					}, nil),
				}),
			},
			wantSubstr: "machine_type cannot be combined with machine_family",
		},
		{
			name: "machine_type_with_min_cores",
			in: cccEvalInput{
				computeClasses: cty.TupleVal([]cty.Value{
					makeComputeClassObj("bad-mt-cores", []cty.Value{
						makePriorityObj(map[string]cty.Value{
							"machine_type": cty.StringVal("c3-standard-4"),
							"min_cores":    cty.NumberIntVal(4),
						}),
					}, nil),
				}),
			},
			wantSubstr: "machine_type cannot be combined with machine_family, min_cores, or min_memory_gb",
		},
		{
			name: "ek_machine_type_prefix",
			in: cccEvalInput{
				computeClasses: cty.TupleVal([]cty.Value{
					makeComputeClassObj("bad-mt-ek", []cty.Value{
						makePriorityObj(map[string]cty.Value{
							"machine_type": cty.StringVal("ek-standard-4"),
						}),
					}, nil),
				}),
			},
			wantSubstr: "cannot start with \"ek\"",
		},
		{
			name: "invalid_gpu_driver_version",
			in: cccEvalInput{
				computeClasses: cty.TupleVal([]cty.Value{
					makeComputeClassObj("bad-gpu-driver", []cty.Value{
						makePriorityObj(map[string]cty.Value{
							"machine_type": cty.StringVal("a3-highgpu-8g"),
							"gpu": cty.ObjectVal(map[string]cty.Value{
								"type":           cty.StringVal("nvidia-h100-80gb"),
								"count":          cty.NumberIntVal(8),
								"driver_version": cty.StringVal("beta"),
							}),
						}),
					}, nil),
				}),
			},
			wantSubstr: "driver_version of \"default\" or \"latest\"",
		},
		{
			name: "nodepools_combined_with_other_fields",
			in: cccEvalInput{
				computeClasses: cty.TupleVal([]cty.Value{
					makeComputeClassObj("bad-nodepools", []cty.Value{
						makePriorityObj(map[string]cty.Value{
							"nodepools": cty.ListVal([]cty.Value{cty.StringVal("pool-a")}),
							"spot":      cty.True,
						}),
					}, nil),
				}),
			},
			wantSubstr: "cannot be combined with any other priority fields",
		},
		{
			name: "non_tpu_reservation_without_machine",
			in: cccEvalInput{
				computeClasses: cty.TupleVal([]cty.Value{
					makeComputeClassObj("bad-res-no-machine", []cty.Value{
						makePriorityObj(map[string]cty.Value{
							"reservations": cty.ObjectVal(map[string]cty.Value{
								"affinity": cty.StringVal("Specific"),
								"specific": cty.ListVal([]cty.Value{cty.ObjectVal(map[string]cty.Value{
									"name":    cty.StringVal("my-res"),
									"project": cty.NullVal(cty.String),
									"zones":   cty.ListValEmpty(cty.String),
								})}),
							}),
						}),
					}, nil),
				}),
			},
			wantSubstr: "Non-TPU priorities with reservations must specify either machine_family or machine_type",
		},
		{
			name:       "non_string_apiversion_in_custom_manifest",
			in:         cccEvalInput{customManifestPath: &badYAMLPath},
			wantSubstr: "non-empty string 'apiVersion' field",
		},
		{
			name: "duplicate_identity_across_inline_and_custom",
			in: cccEvalInput{
				computeClasses:     cty.TupleVal([]cty.Value{makeComputeClassObj("dup-name", []cty.Value{basePrio}, nil)}),
				customManifestPath: &dupYAMLPath,
			},
			wantSubstr: "Duplicate Kubernetes resource identities",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := evalCustomComputeClassHCL(t, parsed, tc.in, false)
			allErrs := append(res.validationErrs, res.precondErrs...)
			if len(allErrs) == 0 {
				t.Fatalf("expected validation error containing %q, got none", tc.wantSubstr)
			}
			joined := strings.Join(allErrs, "\n")
			if !strings.Contains(joined, tc.wantSubstr) {
				t.Fatalf("expected error containing %q, got:\n%s", tc.wantSubstr, joined)
			}
		})
	}
}
