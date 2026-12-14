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
	"encoding/json"
	"fmt"
	"hpc-toolkit/pkg/config"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/sourcereader"
	"hpc-toolkit/pkg/validators"
	"io"
	"os"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/ext/tryfunc"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"
	"github.com/zclconf/go-cty/cty/function/stdlib"
	"gopkg.in/yaml.v3"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"
)

const (
	defaultMLDiagnosticsDaemonImage = "us-central1-docker.pkg.dev/hypercomputediagon-release/daemon-docker/mldiagnostics-daemon:latest"
	pinnedMLDiagnosticsDaemonImage  = "us-central1-docker.pkg.dev/hypercomputediagon-release/daemon-docker/mldiagnostics-daemon:1.0.1"
	gkeClusterDir                   = "../modules/scheduler/gke-cluster"
	serviceAccountDir               = "../modules/project/service-account"
)

func exprReferencesVar(expr hclsyntax.Expression, varName string) bool {
	for _, variable := range expr.Variables() {
		if len(variable) < 2 || variable.RootName() != "var" {
			continue
		}
		if attr, ok := variable[1].(hcl.TraverseAttr); ok && attr.Name == varName {
			return true
		}
	}
	return false
}

func ctyStartsWithFunc() function.Function {
	return function.New(&function.Spec{
		Params: []function.Parameter{
			{Name: "str", Type: cty.String},
			{Name: "prefix", Type: cty.String},
		},
		Type: function.StaticReturnType(cty.Bool),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			return cty.BoolVal(strings.HasPrefix(args[0].AsString(), args[1].AsString())), nil
		},
	})
}

func ctyAllTrueFunc() function.Function {
	return function.New(&function.Spec{
		Params: []function.Parameter{
			{Name: "list", Type: cty.List(cty.Bool)},
		},
		Type: function.StaticReturnType(cty.Bool),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			result := true
			for it := args[0].ElementIterator(); it.Next(); {
				_, v := it.Element()
				if !v.IsKnown() {
					return cty.UnknownVal(cty.Bool), nil
				}
				if v.IsNull() {
					return cty.NilVal, fmt.Errorf("alltrue: element is null")
				}
				result = result && v.True()
			}
			return cty.BoolVal(result), nil
		},
	})
}

// ctyLengthFunc mirrors Terraform's length(), which (unlike stdlib.LengthFunc)
// also accepts objects such as the result of a `{ for ... }` expression.
func ctyLengthFunc() function.Function {
	return function.New(&function.Spec{
		Params: []function.Parameter{
			{Name: "value", Type: cty.DynamicPseudoType},
		},
		Type: function.StaticReturnType(cty.Number),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			v := args[0]
			switch {
			case v.Type() == cty.String:
				return stdlib.Strlen(v)
			case v.Type().IsObjectType():
				return cty.NumberIntVal(int64(len(v.Type().AttributeTypes()))), nil
			default:
				return stdlib.LengthFunc.Call(args)
			}
		},
	})
}

func hclEvalFunctions() map[string]function.Function {
	return map[string]function.Function{
		"alltrue":    ctyAllTrueFunc(),
		"can":        tryfunc.CanFunc,
		"concat":     stdlib.ConcatFunc,
		"contains":   stdlib.ContainsFunc,
		"distinct":   stdlib.DistinctFunc,
		"join":       stdlib.JoinFunc,
		"jsonencode": stdlib.JSONEncodeFunc,
		"length":     ctyLengthFunc(),
		"lower":      stdlib.LowerFunc,
		"merge":      stdlib.MergeFunc,
		"regex":      stdlib.RegexFunc,
		"replace":    stdlib.ReplaceFunc,
		"startswith": ctyStartsWithFunc(),
		"trimprefix": stdlib.TrimPrefixFunc,
		"trimspace":  stdlib.TrimSpaceFunc,
		"try":        tryfunc.TryFunc,
	}
}

// findLabeledBlock returns the single block matching kind and all labels.
func findLabeledBlock(t *testing.T, blocks []*hclsyntax.Block, kind string, labels ...string) *hclsyntax.Block {
	t.Helper()
	var match *hclsyntax.Block
	for _, b := range blocks {
		if b.Type != kind || !slices.Equal(b.Labels, labels) {
			continue
		}
		if match != nil {
			t.Fatalf("found multiple %s %v blocks, want 1", kind, labels)
		}
		match = b
	}
	if match == nil {
		t.Fatalf("missing %s %v block", kind, labels)
	}
	return match
}

// validationsPass evaluates every validation rule and reports whether all pass.
// Any evaluation error (e.g. a null value reaching trimspace) fails the test,
// because Terraform would show a raw error instead of the friendly message.
func validationsPass(t *testing.T, label string, rules []validationRule, ctx *hcl.EvalContext) bool {
	t.Helper()
	pass := true
	for i, rule := range rules {
		got, diags := rule.condition.Value(ctx)
		if diags.HasErrors() {
			t.Fatalf("%s: validation %d raised an error instead of returning false: %v", label, i, diags)
		}
		if !got.IsKnown() || got.IsNull() || got.Type() != cty.Bool {
			t.Fatalf("%s: validation %d = %#v, want known bool", label, i, got)
		}
		pass = pass && got.True()
	}
	return pass
}

func varCtx(vars map[string]cty.Value) *hcl.EvalContext {
	return &hcl.EvalContext{
		Functions: hclEvalFunctions(),
		Variables: map[string]cty.Value{"var": cty.ObjectVal(vars)},
	}
}

func TestMLDiagnosticsDaemonVariables(t *testing.T) {
	body := parseHCLFile(t, gkeClusterDir+"/variables.tf")

	for _, name := range []string{"enable_ml_diagnostics_daemon", "ml_diagnostics_daemon_image"} {
		assertRawEquals(t, name+".nullable", evalExpr(t, findBlockAttribute(t, body.Blocks, "variable", "nullable", name), nil), cty.False)
		for i, rule := range extractValidations(t, body, name) {
			assertNonEmptyStringExpr(t, fmt.Sprintf("%s validation %d error_message", name, i), rule.errorMessage)
		}
	}
	assertRawEquals(t, "enable_ml_diagnostics_daemon.default",
		evalExpr(t, findBlockAttribute(t, body.Blocks, "variable", "default", "enable_ml_diagnostics_daemon"), nil), cty.False)
	assertRawEquals(t, "ml_diagnostics_daemon_image.default",
		evalExpr(t, findBlockAttribute(t, body.Blocks, "variable", "default", "ml_diagnostics_daemon_image"), nil), cty.StringVal(defaultMLDiagnosticsDaemonImage))

	t.Run("enable_ml_diagnostics_daemon", func(t *testing.T) {
		rules := extractValidations(t, body, "enable_ml_diagnostics_daemon")
		if len(rules) != 2 {
			t.Fatalf("got %d validations, want 2", len(rules))
		}
		cases := []struct {
			name      string
			daemon    bool
			mlDiag    cty.Value
			namespace string
			want      bool
		}{
			{name: "disabled", daemon: false, mlDiag: cty.False, namespace: "default", want: true},
			{name: "disabled_with_diagon_namespace", daemon: false, mlDiag: cty.False, namespace: "diagon", want: true},
			{name: "enabled_with_ml_diagnostics", daemon: true, mlDiag: cty.True, namespace: "default", want: true},
			{name: "enabled_without_ml_diagnostics", daemon: true, mlDiag: cty.False, namespace: "default", want: false},
			{name: "enabled_with_null_ml_diagnostics", daemon: true, mlDiag: cty.NullVal(cty.Bool), namespace: "default", want: false},
			{name: "enabled_with_diagon_namespace", daemon: true, mlDiag: cty.True, namespace: "diagon", want: false},
		}
		for _, tc := range cases {
			ctx := varCtx(map[string]cty.Value{
				"enable_ml_diagnostics_daemon": cty.BoolVal(tc.daemon),
				"enable_ml_diagnostics":        tc.mlDiag,
				"namespace":                    cty.StringVal(tc.namespace),
			})
			if got := validationsPass(t, tc.name, rules, ctx); got != tc.want {
				t.Errorf("%s: validations pass = %t, want %t", tc.name, got, tc.want)
			}
		}
	})

	t.Run("ml_diagnostics_daemon_image", func(t *testing.T) {
		rules := extractValidations(t, body, "ml_diagnostics_daemon_image")
		cases := []struct {
			image string
			want  bool
		}{
			{image: defaultMLDiagnosticsDaemonImage, want: true},
			{image: pinnedMLDiagnosticsDaemonImage, want: true},
			{image: "us-central1-docker.pkg.dev/p/r/img@sha256:" + strings.Repeat("a1", 32), want: true},
			{image: "us-central1-docker.pkg.dev/p/r/img:1.0.2@sha256:" + strings.Repeat("a1", 32), want: true},
			{image: "us-central1-docker.pkg.dev/p/r/img:1.0.2@sha256:abc123", want: false},
			{image: "us-central1-docker.pkg.dev/p/r/img@sha256:abc123", want: false},
			{image: "1.0.1", want: false},
			{image: "mldiagnostics-daemon:latest", want: false},
			{image: "us-central1-docker.pkg.dev/p/r/img", want: false},
			{image: "https://us-central1-docker.pkg.dev/p/r/img:latest", want: false},
			{image: "", want: false},
			{image: "   ", want: false},
			{image: "  " + defaultMLDiagnosticsDaemonImage + "  ", want: false},
			{image: "repo/img :latest", want: false},
			{image: defaultMLDiagnosticsDaemonImage + "\n", want: false},
		}
		for _, tc := range cases {
			ctx := varCtx(map[string]cty.Value{"ml_diagnostics_daemon_image": cty.StringVal(tc.image)})
			if got := validationsPass(t, fmt.Sprintf("%q", tc.image), rules, ctx); got != tc.want {
				t.Errorf("image %q: validations pass = %t, want %t", tc.image, got, tc.want)
			}
		}
	})
}

func TestMLDiagnosticsDaemonMetadataValidator(t *testing.T) {
	data, err := os.ReadFile(gkeClusterDir + "/metadata.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var md struct {
		Ghpc struct {
			Validators []struct {
				Validator string         `yaml:"validator"`
				Inputs    map[string]any `yaml:"inputs"`
			} `yaml:"validators"`
		} `yaml:"ghpc"`
	}
	if err := yaml.Unmarshal(data, &md); err != nil {
		t.Fatal(err)
	}
	for _, v := range md.Ghpc.Validators {
		if v.Validator == "conditional" && v.Inputs["trigger"] == "enable_ml_diagnostics_daemon" {
			if v.Inputs["trigger_value"] != true || v.Inputs["dependent"] != "enable_ml_diagnostics" || v.Inputs["dependent_value"] != true {
				t.Fatalf("unexpected conditional validator inputs: %#v", v.Inputs)
			}
			return
		}
	}
	t.Fatal("missing conditional validator: enable_ml_diagnostics_daemon requires enable_ml_diagnostics")
}

func extractDaemonManifestArg(t *testing.T, mainBlocks []*hclsyntax.Block) hclsyntax.Expression {
	t.Helper()
	manifests := findBlockAttribute(t, mainBlocks, "module", "apply_manifests", "kubectl_apply")
	call, ok := manifests.(*hclsyntax.FunctionCallExpr)
	if !ok || call.Name != "concat" {
		t.Fatal("expected kubectl_apply.apply_manifests to call concat()")
	}
	var daemonArg hclsyntax.Expression
	for _, arg := range call.Args {
		if !exprReferencesVar(arg, "enable_ml_diagnostics_daemon") {
			continue
		}
		if daemonArg != nil {
			t.Fatal("expected single apply_manifests concat argument for enable_ml_diagnostics_daemon")
		}
		daemonArg = arg
	}
	if daemonArg == nil {
		t.Fatal("missing enable_ml_diagnostics_daemon entry in kubectl_apply.apply_manifests")
	}
	return daemonArg
}

func assertDaemonManifestValue(t *testing.T, gotManifests cty.Value, enabled bool, wantImage string) {
	t.Helper()
	if !enabled {
		if gotManifests.LengthInt() != 0 {
			t.Fatalf("got %d manifests when disabled, want 0", gotManifests.LengthInt())
		}
		return
	}
	if gotManifests.LengthInt() != 1 {
		t.Fatalf("got %d manifests when enabled, want 1", gotManifests.LengthInt())
	}
	item := gotManifests.Index(cty.NumberIntVal(0))
	if got := item.GetAttr("name").AsString(); got != "diagon-daemon" {
		t.Fatalf("manifest name = %q, want diagon-daemon", got)
	}
	if got := item.GetAttr("source").AsString(); got != "./templates/diagon-daemon.yaml.tftpl" {
		t.Fatalf("manifest source = %q, want ./templates/diagon-daemon.yaml.tftpl", got)
	}
	if item.GetAttr("wait_for_rollout").True() {
		t.Fatal("expected wait_for_rollout = false on diagon-daemon manifest")
	}
	if img := item.GetAttr("template_vars").GetAttr("image").AsString(); img != wantImage {
		t.Fatalf("template_vars.image = %q, want %q", img, wantImage)
	}
}

func TestMLDiagnosticsDaemonManifestsAndVersionCheck(t *testing.T) {
	mainBody := parseHCLFile(t, gkeClusterDir+"/main.tf")
	outBody := parseHCLFile(t, gkeClusterDir+"/outputs.tf")

	// The enable_ml_diagnostics requirement is a variable validation; an
	// unconditional terraform_data precondition would add a Day-2 diff to every
	// existing cluster.
	for _, b := range mainBody.Blocks {
		if b.Type == "resource" && slices.Equal(b.Labels, []string{"terraform_data", "validate_ml_diagnostics_daemon"}) {
			t.Fatal("terraform_data.validate_ml_diagnostics_daemon must not exist")
		}
	}

	minVer := evalExpr(t, findBlockAttribute(t, mainBody.Blocks, "locals", "mldiagnostics_daemon_wlm_minimum_version"), nil)
	assertRawEquals(t, "mldiagnostics_daemon_wlm_minimum_version", minVer, cty.StringVal("1.36.4-gke.1247000"))

	checkBlock := findLabeledBlock(t, mainBody.Blocks, "check", "ml_diagnostics_daemon_gke_version")
	exprs := map[string]hcl.Expression{
		"manifests": extractDaemonManifestArg(t, mainBody.Blocks),
		"check":     findBlockAttribute(t, checkBlock.Body.Blocks, "assert", "condition"),
		"outMsg":    findBlockAttribute(t, outBody.Blocks, "locals", "mldiagnostics_daemon_message"),
	}

	for _, image := range []string{defaultMLDiagnosticsDaemonImage, pinnedMLDiagnosticsDaemonImage} {
		for _, daemonEnabled := range []bool{false, true} {
			for _, versionOK := range []bool{false, true} {
				name := fmt.Sprintf("image_%s_daemon_%t_verOK_%t", image[strings.LastIndex(image, ":")+1:], daemonEnabled, versionOK)
				t.Run(name, func(t *testing.T) {
					ctx := &hcl.EvalContext{
						Functions: hclEvalFunctions(),
						Variables: map[string]cty.Value{
							"path":  cty.ObjectVal(map[string]cty.Value{"module": cty.StringVal(".")}),
							"local": cty.ObjectVal(map[string]cty.Value{"mldiagnostics_daemon_wlm_minimum_version": minVer}),
							"module": cty.ObjectVal(map[string]cty.Value{
								"mldiagnostics_daemon_version_check": cty.ObjectVal(map[string]cty.Value{
									"is_greater_than_or_equal": cty.BoolVal(versionOK),
								}),
							}),
							"var": cty.ObjectVal(map[string]cty.Value{
								"enable_ml_diagnostics_daemon": cty.BoolVal(daemonEnabled),
								"ml_diagnostics_daemon_image":  cty.StringVal(image),
							}),
						},
					}
					assertDaemonManifestValue(t, evalExpr(t, exprs["manifests"], ctx), daemonEnabled, image)
					if got := evalExpr(t, exprs["check"], ctx).True(); got != (!daemonEnabled || versionOK) {
						t.Fatalf("version check = %t, want %t", got, !daemonEnabled || versionOK)
					}
					msg := evalExpr(t, exprs["outMsg"], ctx).AsString()
					if (msg != "") != daemonEnabled {
						t.Fatalf("mldiagnostics_daemon_message non-empty = %t, want %t (%q)", msg != "", daemonEnabled, msg)
					}
					if daemonEnabled && !strings.Contains(msg, image) {
						t.Fatalf("mldiagnostics_daemon_message does not mention image %q: %q", image, msg)
					}
				})
			}
		}
	}
}

func TestMLDiagnosticsDaemonRegionCheckAndParity(t *testing.T) {
	mainBody := parseHCLFile(t, gkeClusterDir+"/main.tf")
	supportedVal := evalExpr(t, findBlockAttribute(t, mainBody.Blocks, "locals", "mldiagnostics_daemon_supported_regions"), nil)
	if got, want := ctyStringSlice(t, supportedVal), validators.MLDiagnosticsDaemonSupportedRegions(); !slices.Equal(got, want) {
		t.Fatalf("gke-cluster mldiagnostics_daemon_supported_regions = %v, want %v", got, want)
	}

	regionExpr := findBlockAttribute(t, mainBody.Blocks, "locals", "mldiagnostics_daemon_region")
	checkBlock := findLabeledBlock(t, mainBody.Blocks, "check", "ml_diagnostics_daemon_region")
	condExpr := findBlockAttribute(t, checkBlock.Body.Blocks, "assert", "condition")
	errMsgExpr := findBlockAttribute(t, checkBlock.Body.Blocks, "assert", "error_message")

	s, nullStr := cty.StringVal, cty.NullVal(cty.String)
	cases := []struct {
		name, avail, wantRegion string
		region, zone            cty.Value
		wantInList              bool
	}{
		{"regional_supported", "REGIONAL", "us-central1", s("us-central1"), nullStr, true},
		{"regional_unsupported", "REGIONAL", "europe-west4", s("europe-west4"), s("us-central1-a"), false},
		{"regional_null_region", "REGIONAL", "", nullStr, nullStr, false},
		{"zonal_supported", "ZONAL", "us-central1", s("europe-west4"), s("us-central1-a"), true},
		{"zonal_ai_zone", "ZONAL", "us-central1", s("europe-west4"), s("us-central1-ai1a"), true},
		{"zonal_unsupported", "ZONAL", "europe-west4", s("us-central1"), s("europe-west4-b"), false},
		{"zonal_null_zone", "ZONAL", "europe-west4", s("europe-west4"), nullStr, false},
		{"zonal_empty_zone", "ZONAL", "us-east5", s("us-east5"), s(""), true},
		{"zonal_plain_region_zone", "ZONAL", "us-east5", s("us-east5"), s("europe-west4"), true},
	}

	for _, tc := range cases {
		for _, daemonEnabled := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s_daemon_%t", tc.name, daemonEnabled), func(t *testing.T) {
				ctx := varCtx(map[string]cty.Value{
					"cluster_availability_type": s(tc.avail), "region": tc.region,
					"zone": tc.zone, "enable_ml_diagnostics_daemon": cty.BoolVal(daemonEnabled),
				})
				gotRegionVal := evalExpr(t, regionExpr, ctx)
				if got := gotRegionVal.AsString(); got != tc.wantRegion {
					t.Fatalf("mldiagnostics_daemon_region = %q, want %q", got, tc.wantRegion)
				}
				ctx.Variables["local"] = cty.ObjectVal(map[string]cty.Value{
					"mldiagnostics_daemon_supported_regions": supportedVal,
					"mldiagnostics_daemon_region":            gotRegionVal,
				})
				if got, want := evalExpr(t, condExpr, ctx).True(), !daemonEnabled || tc.wantInList; got != want {
					t.Fatalf("condition = %t, want %t", got, want)
				}
				errMsg := evalExpr(t, errMsgExpr, ctx).AsString()
				if !strings.Contains(errMsg, fmt.Sprintf("%q", tc.wantRegion)) || !strings.Contains(errMsg, "https://docs.cloud.google.com/tpu/docs/ml-diagnostics/overview") {
					t.Fatalf("unexpected error_message: %q", errMsg)
				}
			})
		}
	}
}

var saRoleType = cty.Object(map[string]cty.Type{
	"enable":      cty.Bool,
	"role":        cty.String,
	"title":       cty.String,
	"description": cty.String,
	"expression":  cty.String,
})

func saRole(enable bool, role, title, description, expression cty.Value) cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"enable":      cty.BoolVal(enable),
		"role":        role,
		"title":       title,
		"description": description,
		"expression":  expression,
	})
}

func saRoles(items ...cty.Value) cty.Value {
	if len(items) == 0 {
		return cty.ListValEmpty(saRoleType)
	}
	return cty.ListVal(items)
}

const diagonBucketExpr = `resource.name.startsWith("projects/_/buckets/diagon-{project_number}-")`

func TestServiceAccountConditionalProjectRolesValidation(t *testing.T) {
	body := parseHCLFile(t, serviceAccountDir+"/variables.tf")
	assertRawEquals(t, "conditional_project_roles.nullable",
		evalExpr(t, findBlockAttribute(t, body.Blocks, "variable", "nullable", "conditional_project_roles"), nil), cty.False)
	if got := evalExpr(t, findBlockAttribute(t, body.Blocks, "variable", "default", "conditional_project_roles"), nil); got.LengthInt() != 0 {
		t.Fatalf("conditional_project_roles default = %#v, want []", got)
	}
	rules := extractValidations(t, body, "conditional_project_roles")
	for i, rule := range rules {
		assertNonEmptyStringExpr(t, fmt.Sprintf("conditional_project_roles validation %d error_message", i), rule.errorMessage)
	}

	s := cty.StringVal
	null := cty.NullVal(cty.String)
	ok := func(role string) cty.Value { return saRole(true, s(role), s("t-"+role), s(""), s(diagonBucketExpr)) }
	cases := []struct {
		name  string
		roles cty.Value
		want  bool
	}{
		{name: "empty", roles: saRoles(), want: true},
		{name: "all_role_formats", roles: saRoles(
			ok("storage.objectUser"),
			ok("roles/storage.bucketViewer"),
			ok("projects/example-project/roles/diagonCustom"),
			ok("organizations/123456789/roles/diagonOrg"),
		), want: true},
		{name: "same_role_different_titles", roles: saRoles(
			saRole(true, s("storage.objectUser"), s("a"), s(""), s("true")),
			saRole(true, s("storage.objectUser"), s("b"), s(""), s("true")),
		), want: true},
		{name: "null_entry", roles: saRoles(cty.NullVal(saRoleType), ok("storage.objectUser")), want: false},
		{name: "null_role", roles: saRoles(saRole(true, null, s("t"), s(""), s("true"))), want: false},
		{name: "null_title", roles: saRoles(saRole(true, s("storage.objectUser"), null, s(""), s("true"))), want: false},
		{name: "null_expression", roles: saRoles(saRole(true, s("storage.objectUser"), s("t"), s(""), null)), want: false},
		{name: "basic_role_short", roles: saRoles(ok("editor")), want: false},
		{name: "basic_role_prefixed", roles: saRoles(ok("roles/Owner")), want: false},
		{name: "padded_role", roles: saRoles(ok(" storage.objectUser")), want: false},
		{name: "empty_roles_prefix", roles: saRoles(ok("roles/")), want: false},
		{name: "malformed_custom_role", roles: saRoles(ok("projects/foo")), want: false},
		{name: "padded_title", roles: saRoles(saRole(true, s("storage.objectUser"), s(" t "), s(""), s("true"))), want: false},
		{name: "blank_expression", roles: saRoles(saRole(true, s("storage.objectUser"), s("t"), s(""), s("  "))), want: false},
		{name: "duplicate_after_normalization", roles: saRoles(
			saRole(true, s("storage.objectUser"), s("t"), s(""), s("a")),
			saRole(false, s("roles/storage.objectUser"), s("t"), s(""), s("b")),
		), want: false},
	}
	for _, tc := range cases {
		ctx := varCtx(map[string]cty.Value{"conditional_project_roles": tc.roles})
		if got := validationsPass(t, tc.name, rules, ctx); got != tc.want {
			t.Errorf("%s: validations pass = %t, want %t", tc.name, got, tc.want)
		}
	}
}

type saExprs struct {
	normalized, enabled, count, role, description, expression hcl.Expression
}

func readServiceAccountExprs(t *testing.T) saExprs {
	t.Helper()
	body := parseHCLFile(t, serviceAccountDir+"/main.tf")
	iam := findLabeledBlock(t, body.Blocks, "resource", "google_project_iam_member", "conditional_project_roles")
	return saExprs{
		normalized:  findBlockAttribute(t, body.Blocks, "locals", "normalized_conditional_roles"),
		enabled:     findBlockAttribute(t, body.Blocks, "locals", "enabled_conditional_roles"),
		count:       findBlockAttribute(t, body.Blocks, "data", "count", "google_project", "project"),
		role:        findBlockAttribute(t, []*hclsyntax.Block{iam}, "resource", "role", "google_project_iam_member", "conditional_project_roles"),
		description: findBlockAttribute(t, iam.Body.Blocks, "condition", "description"),
		expression:  findBlockAttribute(t, iam.Body.Blocks, "condition", "expression"),
	}
}

// evalServiceAccountLocals evaluates the module locals in dependency order and
// returns (enabled_conditional_roles, data.google_project.project count).
func evalServiceAccountLocals(t *testing.T, e saExprs, roles cty.Value) (cty.Value, int64) {
	t.Helper()
	ctx := varCtx(map[string]cty.Value{"conditional_project_roles": roles})
	normalized := evalExpr(t, e.normalized, ctx)
	ctx.Variables["local"] = cty.ObjectVal(map[string]cty.Value{"normalized_conditional_roles": normalized})
	enabled := evalExpr(t, e.enabled, ctx)
	ctx.Variables["local"] = cty.ObjectVal(map[string]cty.Value{"normalized_conditional_roles": normalized, "enabled_conditional_roles": enabled})
	count, _ := evalExpr(t, e.count, ctx).AsBigFloat().Int64()
	return enabled, count
}

func objectKeys(v cty.Value) []string {
	var keys []string
	for k := range v.Type().AttributeTypes() {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func TestServiceAccountConditionalProjectRolesEvaluation(t *testing.T) {
	e := readServiceAccountExprs(t)
	s := cty.StringVal

	t.Run("no_project_lookup_when_nothing_enabled", func(t *testing.T) {
		for name, roles := range map[string]cty.Value{
			"empty":        saRoles(),
			"all_disabled": saRoles(saRole(false, s("storage.objectUser"), s("a"), s(""), s(diagonBucketExpr))),
		} {
			enabled, count := evalServiceAccountLocals(t, e, roles)
			if count != 0 || len(objectKeys(enabled)) != 0 {
				t.Errorf("%s: count = %d, enabled keys = %v; want 0 and none", name, count, objectKeys(enabled))
			}
		}
	})

	t.Run("normalized_roles_and_stable_keys", func(t *testing.T) {
		objUser := saRole(true, s("storage.objectUser"), s("diagon_bucket_object_user"), s(""), s(diagonBucketExpr))
		viewer := saRole(true, s("storage.bucketViewer"), s("diagon_bucket_viewer"), s("Bucket metadata read"), s(diagonBucketExpr))
		custom := saRole(true, s("projects/example-project/roles/diagonCustom"), s("custom"), s(""), s("true"))
		org := saRole(true, s("organizations/123456789/roles/diagonOrg"), s("org"), s(""), s("true"))
		disabled := saRole(false, s("storage.admin"), s("disabled"), s(""), s("true"))

		enabled, count := evalServiceAccountLocals(t, e, saRoles(objUser, disabled, viewer, custom, org))
		wantKeys := []string{
			"organizations/123456789/roles/diagonOrg::org",
			"projects/example-project/roles/diagonCustom::custom",
			"roles/storage.bucketViewer::diagon_bucket_viewer",
			"roles/storage.objectUser::diagon_bucket_object_user",
		}
		if got := objectKeys(enabled); !reflect.DeepEqual(got, wantKeys) || count != 1 {
			t.Fatalf("enabled keys = %v (count %d), want %v (count 1)", got, count, wantKeys)
		}

		// Removing or reordering entries, or spelling a role with its "roles/"
		// prefix, must not rename the remaining bindings (no Day-2 re-creation).
		viewerPrefixed := saRole(true, s("roles/storage.bucketViewer"), s("diagon_bucket_viewer"), s("Bucket metadata read"), s(diagonBucketExpr))
		reordered, reorderedCount := evalServiceAccountLocals(t, e, saRoles(org, viewerPrefixed, custom))
		wantReordered := []string{
			"organizations/123456789/roles/diagonOrg::org",
			"projects/example-project/roles/diagonCustom::custom",
			"roles/storage.bucketViewer::diagon_bucket_viewer",
		}
		if got := objectKeys(reordered); !reflect.DeepEqual(got, wantReordered) || reorderedCount != 1 {
			t.Fatalf("keys after removing/reordering = %v (count %d), want %v (count 1)", got, reorderedCount, wantReordered)
		}

		ctx := varCtx(map[string]cty.Value{})
		ctx.Variables["data"] = cty.ObjectVal(map[string]cty.Value{
			"google_project": cty.ObjectVal(map[string]cty.Value{
				"project": cty.TupleVal([]cty.Value{cty.ObjectVal(map[string]cty.Value{"number": s("123456789012")})}),
			}),
		})
		for _, k := range wantKeys {
			ctx.Variables["each"] = cty.ObjectVal(map[string]cty.Value{"value": enabled.GetAttr(k)})
			wantRole := k[:strings.Index(k, "::")]
			assertRawEquals(t, k+" role", evalExpr(t, e.role, ctx), s(wantRole))
		}

		ctx.Variables["each"] = cty.ObjectVal(map[string]cty.Value{"value": enabled.GetAttr("roles/storage.bucketViewer::diagon_bucket_viewer")})
		assertRawEquals(t, "substituted expression", evalExpr(t, e.expression, ctx),
			s(`resource.name.startsWith("projects/_/buckets/diagon-123456789012-")`))
		assertRawEquals(t, "non-blank description", evalExpr(t, e.description, ctx), s("Bucket metadata read"))
	})

	t.Run("blank_description_becomes_null", func(t *testing.T) {
		for _, desc := range []cty.Value{s(""), s("   "), cty.NullVal(cty.String)} {
			ctx := varCtx(map[string]cty.Value{})
			ctx.Variables["each"] = cty.ObjectVal(map[string]cty.Value{
				"value": cty.ObjectVal(map[string]cty.Value{"description": desc}),
			})
			if got := evalExpr(t, e.description, ctx); !got.IsNull() {
				t.Errorf("description %#v -> %#v, want null", desc, got)
			}
		}
	})
}

const daemonToggleRef = "$(vars.enable_ml_diagnostics_daemon)"

const (
	blueprintBucketTitle = "ml-diagnostics-default-bucket"
	blueprintBucketExpr  = `resource.name.startsWith("projects/_/buckets/diagon-{project_number}-$(vars.region)-")`
)

type blueprintModule struct {
	ID       string         `yaml:"id"`
	Source   string         `yaml:"source"`
	Use      []string       `yaml:"use"`
	Settings map[string]any `yaml:"settings"`
}

// loadBlueprintModules returns the blueprint vars and modules keyed by module ID.
func loadBlueprintModules(t *testing.T, path string) (map[string]any, map[string]blueprintModule) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var bp struct {
		Vars             map[string]any `yaml:"vars"`
		DeploymentGroups []struct {
			Modules []blueprintModule `yaml:"modules"`
		} `yaml:"deployment_groups"`
	}
	if err := yaml.Unmarshal(data, &bp); err != nil {
		t.Fatal(err)
	}
	modulesByID := map[string]blueprintModule{}
	for _, g := range bp.DeploymentGroups {
		for _, m := range g.Modules {
			modulesByID[m.ID] = m
		}
	}
	return bp.Vars, modulesByID
}

func assertDiagonConditionalRoles(t *testing.T, raw any) {
	t.Helper()
	condRoles, ok := raw.([]any)
	if !ok || len(condRoles) != 2 {
		t.Fatalf("conditional_project_roles = %#v, want 2 entries", raw)
	}
	var gotRoles []string
	for _, r := range condRoles {
		entry, _ := r.(map[string]any)
		if entry["enable"] != daemonToggleRef || entry["title"] != blueprintBucketTitle || entry["expression"] != blueprintBucketExpr {
			t.Fatalf("unexpected conditional role entry: %#v", entry)
		}
		role, _ := entry["role"].(string)
		gotRoles = append(gotRoles, role)
	}
	if want := []string{"storage.objectUser", "storage.bucketViewer"}; !reflect.DeepEqual(gotRoles, want) {
		t.Fatalf("conditional roles = %v, want %v", gotRoles, want)
	}
}

type gkeTPUBlueprintCase struct {
	dir, file           string
	versionPrefixViaVar bool
	regionGatedDefault  bool
	wantVersionPrefix   string
}

func assertRegionGatedDaemonDefault(t *testing.T, raw any) {
	t.Helper()
	s, ok := raw.(string)
	if !ok || strings.Contains(s, "\n") {
		t.Fatalf("vars.enable_ml_diagnostics_daemon = %#v, want single-line folded $(...) string", raw)
	}
	trimmed := strings.TrimSpace(s)
	if !strings.HasPrefix(trimmed, "$(") || !strings.HasSuffix(trimmed, ")") {
		t.Fatalf("vars.enable_ml_diagnostics_daemon = %q, missing $(...) wrapper", trimmed)
	}
	inner := trimmed[2 : len(trimmed)-1]
	supported := validators.MLDiagnosticsDaemonSupportedRegions()
	parts := make([]string, len(supported))
	for i, r := range supported {
		parts[i] = fmt.Sprintf("vars.region == %q", r)
	}
	if got, want := strings.Join(strings.Fields(inner), " "), strings.Join(parts, " || "); got != want {
		t.Fatalf("region-gated default = %q, want %q", got, want)
	}
	expr, err := config.BlueprintExpressionLiteralToExpression(inner)
	if err != nil {
		t.Fatalf("BlueprintExpressionLiteralToExpression(%q) failed: %v", inner, err)
	}
	assertRegionGateEval(t, expr, supported)
}

func assertRegionGateEval(t *testing.T, expr config.Expression, supported []string) {
	t.Helper()
	check := func(v cty.Value, want bool) {
		got, err := expr.Eval(&hcl.EvalContext{Variables: map[string]cty.Value{"var": cty.ObjectVal(map[string]cty.Value{"region": v})}})
		if err != nil || !got.RawEquals(cty.BoolVal(want)) {
			t.Errorf("eval(region=%#v) = (%#v, %v), want %t", v, got, err, want)
		}
	}
	for _, r := range supported {
		check(cty.StringVal(r), true)
	}
	for _, r := range []cty.Value{
		cty.StringVal("europe-west4"), cty.StringVal("us-south1"), cty.StringVal("us-west8"),
		cty.StringVal("asia-northeast1"), cty.StringVal("us-central2"), cty.StringVal(""),
		cty.NullVal(cty.String), cty.NullVal(cty.DynamicPseudoType),
	} {
		check(r, false)
	}
}

func assertGKETPUVersionPrefix(t *testing.T, clusterID string, viaVar bool, wantPrefix string, vars map[string]any, cluster blueprintModule) {
	t.Helper()
	wantCluster := wantPrefix
	if viaVar {
		if got := vars["version_prefix"]; got != wantPrefix {
			t.Fatalf("vars.version_prefix = %#v, want %q", got, wantPrefix)
		}
		wantCluster = "$(vars.version_prefix)"
	}
	if got := cluster.Settings["version_prefix"]; got != wantCluster {
		t.Fatalf("%s.version_prefix = %#v, want %q", clusterID, got, wantCluster)
	}
}

func assertGKETPUDeploymentFile(t *testing.T, deploymentPath string) {
	t.Helper()
	depBytes, err := os.ReadFile(deploymentPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(depBytes), "# enable_ml_diagnostics_daemon: false") {
		t.Fatalf("%s missing commented '# enable_ml_diagnostics_daemon: false' toggle", deploymentPath)
	}
	var dep struct {
		Vars map[string]any `yaml:"vars"`
	}
	if err := yaml.Unmarshal(depBytes, &dep); err != nil {
		t.Fatalf("failed to parse %s: %v", deploymentPath, err)
	}
	if val, ok := dep.Vars["enable_ml_diagnostics_daemon"]; ok {
		t.Fatalf("%s must not actively set vars.enable_ml_diagnostics_daemon (got %#v)", deploymentPath, val)
	}
}

func assertGKETPUWiring(t *testing.T, dir string, vars map[string]any, modulesByID map[string]blueprintModule) {
	t.Helper()
	clusterID := dir + "-cluster"
	if _, hasRegion := vars["region"]; !hasRegion {
		t.Fatalf("vars missing region key")
	}
	if got := vars["user_namespace"]; got != "default" {
		t.Fatalf("vars.user_namespace = %#v, want %q", got, "default")
	}
	cluster := modulesByID[clusterID]
	if cluster.Source != "modules/scheduler/gke-cluster" || !slices.Contains(cluster.Use, "workload_service_account") {
		t.Fatalf("%s source=%q use=%v, want modules/scheduler/gke-cluster using workload_service_account", clusterID, cluster.Source, cluster.Use)
	}
	if got, ok := cluster.Settings["configure_workload_identity_sa"].(bool); !ok || !got {
		t.Fatalf("%s.configure_workload_identity_sa = %#v, want true", clusterID, cluster.Settings["configure_workload_identity_sa"])
	}
	if got := cluster.Settings["namespace"]; got != "$(vars.user_namespace)" {
		t.Fatalf("%s.namespace = %#v, want %q", clusterID, got, "$(vars.user_namespace)")
	}
	assertGKETPUNodePoolWiring(t, dir, modulesByID)
}

func assertGKETPUNodePoolWiring(t *testing.T, dir string, modulesByID map[string]blueprintModule) {
	t.Helper()
	clusterID, poolID := dir+"-cluster", dir+"-pool"
	for _, saID := range []string{"node_pool_service_account", "workload_service_account"} {
		if got := modulesByID[saID].Source; got != "modules/project/service-account" {
			t.Fatalf("%s source = %q, want modules/project/service-account", saID, got)
		}
	}
	pool := modulesByID[poolID]
	if pool.Source != "modules/compute/gke-node-pool" || !slices.Contains(pool.Use, clusterID) || !slices.Contains(pool.Use, "node_pool_service_account") {
		t.Fatalf("%s source=%q use=%v, want modules/compute/gke-node-pool using %s and node_pool_service_account", poolID, pool.Source, pool.Use, clusterID)
	}
}

func assertGKETPUBlueprint(t *testing.T, tc gkeTPUBlueprintCase) {
	t.Helper()
	clusterID := tc.dir + "-cluster"
	vars, modulesByID := loadBlueprintModules(t, "../examples/"+tc.dir+"/"+tc.file)
	if tc.regionGatedDefault {
		assertRegionGatedDaemonDefault(t, vars["enable_ml_diagnostics_daemon"])
	} else if got, ok := vars["enable_ml_diagnostics_daemon"].(bool); !ok || got {
		t.Fatalf("vars.enable_ml_diagnostics_daemon = %#v, want false", vars["enable_ml_diagnostics_daemon"])
	}
	cluster := modulesByID[clusterID]
	if got, ok := cluster.Settings["enable_ml_diagnostics"].(bool); !ok || !got {
		t.Fatalf("%s.enable_ml_diagnostics = %#v, want true", clusterID, cluster.Settings["enable_ml_diagnostics"])
	}
	if got := cluster.Settings["enable_ml_diagnostics_daemon"]; got != daemonToggleRef {
		t.Fatalf("%s.enable_ml_diagnostics_daemon = %#v, want %q", clusterID, got, daemonToggleRef)
	}
	assertGKETPUVersionPrefix(t, clusterID, tc.versionPrefixViaVar, tc.wantVersionPrefix, vars, cluster)
	assertGKETPUWiring(t, tc.dir, vars, modulesByID)
	assertDiagonConditionalRoles(t, modulesByID["node_pool_service_account"].Settings["conditional_project_roles"])
	roles, _ := modulesByID["workload_service_account"].Settings["project_roles"].([]any)
	if !slices.Contains(roles, any("hypercomputecluster.editor")) {
		t.Fatalf("workload_service_account.project_roles = %#v, missing hypercomputecluster.editor", roles)
	}
	assertGKETPUDeploymentFile(t, "../examples/"+tc.dir+"/"+tc.dir+"-deployment.yaml")
}

func TestGKETPUBlueprintsDaemonDefaults(t *testing.T) {
	cases := []gkeTPUBlueprintCase{
		{dir: "gke-tpu-7x", file: "gke-tpu-7x.yaml", regionGatedDefault: true, wantVersionPrefix: "1.36."},
		{dir: "gke-tpu-7x", file: "gke-tpu-7x-advanced.yaml", regionGatedDefault: true, wantVersionPrefix: "1.36."},
		{dir: "gke-tpu-v6e", file: "gke-tpu-v6e.yaml", regionGatedDefault: true, wantVersionPrefix: "1.36."},
		{dir: "gke-tpu-v6e", file: "gke-tpu-v6e-advanced.yaml", versionPrefixViaVar: true, regionGatedDefault: true, wantVersionPrefix: "1.36."},
		{dir: "gke-tpu-v5p", file: "gke-tpu-v5p.yaml", regionGatedDefault: true, wantVersionPrefix: "1.36."},
		{dir: "gke-tpu-v5e", file: "gke-tpu-v5e.yaml", regionGatedDefault: true, wantVersionPrefix: "1.36."},
		{dir: "gke-tpu-v4", file: "gke-tpu-v4.yaml", regionGatedDefault: false, wantVersionPrefix: "1.35."},
	}
	for _, tc := range cases {
		t.Run(tc.file, func(t *testing.T) { assertGKETPUBlueprint(t, tc) })
	}

	t.Run("daily_tests_supported_regions_parity", func(t *testing.T) {
		const wantEnableExpr = "{{ (region | default('', true)) in ml_diagnostics_daemon_supported_regions }}"
		want := validators.MLDiagnosticsDaemonSupportedRegions()
		for _, tc := range []struct {
			path              string
			forbidCLIOverride bool
		}{
			{"../tools/cloud-build/daily-tests/tests/gke-tpu-7x.yml", true},
			{"../tools/cloud-build/daily-tests/tests/gke-tpu-v6e.yml", true},
			{"../tools/cloud-build/daily-tests/tests/ml-a3-ultragpu-onspot-jbvms.yml", false},
			{"../tools/cloud-build/daily-tests/tests/ml-tpu7x-onspot-slurm.yml", false},
		} {
			data, err := os.ReadFile(tc.path)
			if err != nil {
				t.Fatal(err)
			}
			var cfg struct {
				SupportedRegions  []string       `yaml:"ml_diagnostics_daemon_supported_regions"`
				EnableDaemon      string         `yaml:"enable_ml_diagnostics_daemon"`
				CLIDeploymentVars map[string]any `yaml:"cli_deployment_vars"`
			}
			if err := yaml.Unmarshal(data, &cfg); err != nil {
				t.Fatalf("parse %s: %v", tc.path, err)
			}
			if !slices.Equal(cfg.SupportedRegions, want) || cfg.EnableDaemon != wantEnableExpr {
				t.Errorf("%s regions=%v expr=%q, want %v / %q", tc.path, cfg.SupportedRegions, cfg.EnableDaemon, want, wantEnableExpr)
			}
			if tc.forbidCLIOverride {
				if v, ok := cfg.CLIDeploymentVars["enable_ml_diagnostics_daemon"]; ok {
					t.Errorf("%s cli_deployment_vars must not override enable_ml_diagnostics_daemon (got %#v)", tc.path, v)
				}
			}
		}
	})

	t.Run("gke_tpu_7x_expand_and_validate", testGKETPU7xExpandAndValidate)
}

func assertGKETPU7xDaemonSetting(t *testing.T, bp config.Blueprint, want bool) {
	t.Helper()
	foundCluster := false
	bp.WalkModulesSafe(func(_ config.ModulePath, m *config.Module) {
		if m.ID != "gke-tpu-7x-cluster" {
			return
		}
		foundCluster = true
		got, err := bp.Eval(m.Settings.Get("enable_ml_diagnostics_daemon"))
		if err != nil {
			t.Fatalf("Eval(enable_ml_diagnostics_daemon): %v", err)
		}
		if !got.RawEquals(cty.BoolVal(want)) {
			t.Errorf("gke-tpu-7x-cluster enable_ml_diagnostics_daemon = %#v, want %v", got, want)
		}
	})
	if !foundCluster {
		t.Fatal("gke-tpu-7x-cluster module not found after Expand")
	}
}

func assertCapturedOutput(t *testing.T, infoOut, errOut, wantInfo, wantWarn string) {
	t.Helper()
	if (wantInfo == "" && infoOut != "") || (wantInfo != "" && !strings.Contains(infoOut, wantInfo)) {
		t.Errorf("stdout=%q, wantInfo=%q", infoOut, wantInfo)
	}
	if (wantWarn == "" && errOut != "") || (wantWarn != "" && !strings.Contains(errOut, wantWarn)) {
		t.Errorf("stderr=%q, wantWarn=%q", errOut, wantWarn)
	}
}

func testGKETPU7xExpandAndValidate(t *testing.T) {
	origFS := sourcereader.ModuleFS
	sourcereader.ModuleFS = os.DirFS("..").(sourcereader.BaseFS)
	t.Cleanup(func() { sourcereader.ModuleFS = origFS })
	t.Setenv("GHPC_MOCK_MACHINE_CONFIG", `{"tpus":{"tpu7x-standard-4t":{"count":4}},"cpus":{"tpu7x-standard-4t":{"count":192}}}`)
	t.Setenv("GCLUSTER_AIR_GAPPED", "true")

	skipCloud := []string{
		"test_project_exists", "test_apis_enabled", "test_region_exists", "test_zone_exists",
		"test_zone_in_region", "test_machine_type_in_zone", "test_disk_type_in_zone", "test_reservation_exists",
	}
	for _, tc := range []struct {
		name, region, zone, wantInfo, wantWarn string
		overrideDaemon                         cty.Value
		wantDaemon                             bool
	}{
		{"supported_region_silent", "us-central1", "us-central1-a", "", "", cty.NilVal, true},
		{"unsupported_region_case1_info", "europe-west4", "europe-west4-a", `defaults to disabled in region "europe-west4"`, "", cty.NilVal, false},
		{"unsupported_region_explicit_false_silent", "europe-west4", "europe-west4-a", "", "", cty.False, false},
		{"unsupported_region_explicit_true_case2_warn", "europe-west4", "europe-west4-a", "", `Region "europe-west4"`, cty.True, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bp, _, err := config.NewBlueprint("../examples/gke-tpu-7x/gke-tpu-7x.yaml")
			if err != nil {
				t.Fatal(err)
			}
			for k, v := range map[string]cty.Value{
				"project_id": cty.StringVal("demo-proj"), "deployment_name": cty.StringVal("tpu7x-e2e"),
				"region": cty.StringVal(tc.region), "zone": cty.StringVal(tc.zone),
				"num_slices": cty.NumberIntVal(1), "tpu_topology": cty.StringVal("2x2x1"),
				"authorized_cidr": cty.StringVal("0.0.0.0/0"), "spot": cty.True,
			} {
				bp.Vars = bp.Vars.With(k, v)
			}
			if tc.overrideDaemon != cty.NilVal {
				bp.Vars = bp.Vars.With("enable_ml_diagnostics_daemon", tc.overrideDaemon)
			}
			for _, name := range skipCloud {
				bp.SkipValidator(name)
			}
			if err := bp.Expand(); err != nil {
				t.Fatalf("Expand: %v", err)
			}
			assertGKETPU7xDaemonSetting(t, bp, tc.wantDaemon)
			snapshot, restore := logging.CaptureForTesting(t)
			defer restore()
			if err := validators.Execute(bp); err != nil {
				t.Fatalf("validators.Execute: %v", err)
			}
			infoOut, errOut := snapshot()
			assertCapturedOutput(t, infoOut, errOut, tc.wantInfo, tc.wantWarn)
		})
	}
}

func evalBlueprintStringListExpr(t *testing.T, raw any, enableDaemon bool) []string {
	t.Helper()
	s, ok := raw.(string)
	if !ok {
		t.Fatalf("expected string expression, got %#v", raw)
	}
	trimmed := strings.TrimSpace(s)
	if !strings.HasPrefix(trimmed, "$(") || !strings.HasSuffix(trimmed, ")") {
		t.Fatalf("expression %q missing $(...) wrapper", trimmed)
	}
	inner := trimmed[2 : len(trimmed)-1]
	expr, diags := hclsyntax.ParseExpression([]byte(inner), "blueprint.yaml", hcl.InitialPos)
	if diags.HasErrors() {
		t.Fatalf("failed to parse blueprint expression %q: %v", inner, diags)
	}
	ctx := &hcl.EvalContext{
		Functions: hclEvalFunctions(),
		Variables: map[string]cty.Value{
			"vars": cty.ObjectVal(map[string]cty.Value{
				"enable_ml_diagnostics_daemon": cty.BoolVal(enableDaemon),
			}),
		},
	}
	val := evalExpr(t, expr, ctx)
	var out []string
	for _, elem := range val.AsValueSlice() {
		out = append(out, elem.AsString())
	}
	return out
}

func assertTPU7xSlurmServiceAccount(t *testing.T, sa blueprintModule) {
	t.Helper()
	if sa.Source != "modules/project/service-account" || sa.Settings["name"] != "tpu" {
		t.Fatalf("tpu_sa source=%q name=%#v, want modules/project/service-account and tpu", sa.Source, sa.Settings["name"])
	}
	wantDisabled := []string{"logging.logWriter", "monitoring.metricWriter"}
	if got := evalBlueprintStringListExpr(t, sa.Settings["project_roles"], false); !reflect.DeepEqual(got, wantDisabled) {
		t.Fatalf("tpu_sa.project_roles (disabled) = %v, want %v", got, wantDisabled)
	}
	wantEnabled := []string{"logging.logWriter", "monitoring.metricWriter", "hypercomputecluster.editor"}
	if got := evalBlueprintStringListExpr(t, sa.Settings["project_roles"], true); !reflect.DeepEqual(got, wantEnabled) {
		t.Fatalf("tpu_sa.project_roles (enabled) = %v, want %v", got, wantEnabled)
	}
	assertDiagonConditionalRoles(t, sa.Settings["conditional_project_roles"])
}

func assertTPU7xSlurmComputeWiring(t *testing.T, modulesByID map[string]blueprintModule) {
	t.Helper()
	startup := modulesByID["tpu_startup"]
	if startup.Source != "modules/scripts/startup-script" || startup.Settings["enable_ml_diagnostics_daemon"] != daemonToggleRef {
		t.Fatalf("tpu_startup source=%q enable=%#v, want modules/scripts/startup-script and %q",
			startup.Source, startup.Settings["enable_ml_diagnostics_daemon"], daemonToggleRef)
	}
	wantViewers := []any{"$(tpu_sa.service_account_iam_email)"}
	if !reflect.DeepEqual(startup.Settings["bucket_viewers"], wantViewers) {
		t.Fatalf("tpu_startup.bucket_viewers = %#v, want %#v", startup.Settings["bucket_viewers"], wantViewers)
	}
	for _, id := range []string{"tpu_nodeset", "tpu_dyn_nodeset"} {
		ns := modulesByID[id]
		if ns.Source != "community/modules/compute/schedmd-slurm-gcp-v6-nodeset" {
			t.Fatalf("%s source = %q, want community/modules/compute/schedmd-slurm-gcp-v6-nodeset", id, ns.Source)
		}
		if !slices.Contains(ns.Use, "tpu_sa") || !slices.Contains(ns.Use, "tpu_startup") {
			t.Fatalf("%s.use = %v, want both tpu_sa and tpu_startup", id, ns.Use)
		}
	}
	ctrl := modulesByID["slurm_controller"]
	if ctrl.Source != "community/modules/scheduler/schedmd-slurm-gcp-v6-controller" {
		t.Fatalf("slurm_controller source = %q, want community/modules/scheduler/schedmd-slurm-gcp-v6-controller", ctrl.Source)
	}
	if got, ok := ctrl.Settings["compute_startup_scripts_timeout"].(int); !ok || got != 600 {
		t.Fatalf("slurm_controller.compute_startup_scripts_timeout = %#v, want 600", ctrl.Settings["compute_startup_scripts_timeout"])
	}
}

func TestTPU7xSlurmBlueprintDaemonOptIn(t *testing.T) {
	vars, modulesByID := loadBlueprintModules(t, "../examples/machine-learning/tpu7x-standard-4t/tpu7x-slurm-blueprint.yaml")
	if got, ok := vars["enable_ml_diagnostics_daemon"].(bool); !ok || got {
		t.Fatalf("vars.enable_ml_diagnostics_daemon = %#v, want false", vars["enable_ml_diagnostics_daemon"])
	}
	assertTPU7xSlurmServiceAccount(t, modulesByID["tpu_sa"])
	assertTPU7xSlurmComputeWiring(t, modulesByID)
}

func ctyStringSlice(t *testing.T, val cty.Value) []string {
	t.Helper()
	var out []string
	for it := val.ElementIterator(); it.Next(); {
		_, elem := it.Element()
		out = append(out, elem.AsString())
	}
	return out
}

func assertStandaloneGPUVMBlueprint(t *testing.T, path, vmModuleID string) {
	t.Helper()
	vars, modulesByID := loadBlueprintModules(t, path)
	if got, ok := vars["enable_ml_diagnostics_daemon"].(bool); !ok || got {
		t.Fatalf("vars.enable_ml_diagnostics_daemon = %#v, want false", vars["enable_ml_diagnostics_daemon"])
	}

	vmSA := modulesByID["vm_sa"]
	if vmSA.Source != "modules/project/service-account" || vmSA.Settings["name"] != "vm" {
		t.Fatalf("vm_sa source/name = %q/%#v, want modules/project/service-account/vm", vmSA.Source, vmSA.Settings["name"])
	}
	if got := evalBlueprintStringListExpr(t, vmSA.Settings["project_roles"], false); !reflect.DeepEqual(got, []string{"logging.logWriter", "monitoring.metricWriter"}) {
		t.Fatalf("vm_sa.project_roles (disabled) = %v", got)
	}
	if got := evalBlueprintStringListExpr(t, vmSA.Settings["project_roles"], true); !reflect.DeepEqual(got, []string{"logging.logWriter", "monitoring.metricWriter", "hypercomputecluster.editor"}) {
		t.Fatalf("vm_sa.project_roles (enabled) = %v", got)
	}
	assertDiagonConditionalRoles(t, vmSA.Settings["conditional_project_roles"])

	startup := modulesByID["startup-script"]
	if startup.Source != "modules/scripts/startup-script" || startup.Settings["enable_ml_diagnostics_daemon"] != daemonToggleRef {
		t.Fatalf("startup-script source/toggle = %q/%#v", startup.Source, startup.Settings["enable_ml_diagnostics_daemon"])
	}
	if want := []any{"$(vm_sa.service_account_iam_email)"}; !reflect.DeepEqual(startup.Settings["bucket_viewers"], want) {
		t.Fatalf("startup-script.bucket_viewers = %#v, want %#v", startup.Settings["bucket_viewers"], want)
	}

	vmMod := modulesByID[vmModuleID]
	if vmMod.Source != "modules/compute/vm-instance" {
		t.Fatalf("%s source = %q, want modules/compute/vm-instance", vmModuleID, vmMod.Source)
	}
	for _, dep := range []string{"startup-script", "homefs", "vm_sa"} {
		if !slices.Contains(vmMod.Use, dep) {
			t.Fatalf("%s.use = %v, missing %q", vmModuleID, vmMod.Use, dep)
		}
	}
}

func TestStandaloneGPUVMBlueprintsDaemonOptIn(t *testing.T) {
	cases := []struct {
		name       string
		path       string
		vmModuleID string
	}{
		{name: "a3ultra-vm", path: "../examples/machine-learning/a3-ultragpu-8g/a3ultra-vm.yaml", vmModuleID: "a3ultra-vms"},
		{name: "a4high-vm", path: "../examples/machine-learning/a4-highgpu-8g/a4high-vm.yaml", vmModuleID: "a4high-vms"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertStandaloneGPUVMBlueprint(t, tc.path, tc.vmModuleID)
		})
	}
}

func evalStartupScriptBucketViewers(t *testing.T, body *hclsyntax.Body, sa, scriptPath cty.Value) []string {
	t.Helper()
	pathExpr := findBlockAttribute(t, body.Blocks, "locals", "startup_script_gcs_bucket_path")
	emailExpr := findBlockAttribute(t, body.Blocks, "locals", "startup_script_sa_email")
	viewersExpr := findBlockAttribute(t, body.Blocks, "locals", "startup_script_bucket_viewers")

	ctx := varCtx(map[string]cty.Value{"startup_script_path": scriptPath})
	ctx.Variables["local"] = cty.ObjectVal(map[string]cty.Value{
		"startup_script_service_account": sa,
	})
	gcsPath := evalExpr(t, pathExpr, ctx)
	saEmail := evalExpr(t, emailExpr, ctx)
	ctx.Variables["local"] = cty.ObjectVal(map[string]cty.Value{
		"startup_script_service_account": sa,
		"startup_script_gcs_bucket_path": gcsPath,
		"startup_script_sa_email":        saEmail,
	})
	return ctyStringSlice(t, evalExpr(t, viewersExpr, ctx))
}

func TestStartupScriptBucketViewersEvaluation(t *testing.T) {
	vmPath := "../modules/compute/vm-instance/startup_from_network_storage.tf"
	batchPath := "../modules/scheduler/batch-job-template/startup_from_network_storage.tf"
	vmBytes, err := os.ReadFile(vmPath)
	if err != nil {
		t.Fatal(err)
	}
	batchBytes, err := os.ReadFile(batchPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(vmBytes, batchBytes) {
		t.Fatalf("%s and %s must remain byte-identical", vmPath, batchPath)
	}

	body := parseHCLFile(t, vmPath)
	s := cty.StringVal
	nullStr := cty.NullVal(cty.String)
	const saAddr = "vm@proj.iam.gserviceaccount.com"

	t.Run("shared_startup_from_network_storage", func(t *testing.T) {
		cases := []struct {
			name       string
			sa         cty.Value
			scriptPath cty.Value
			want       []string
		}{
			{name: "null_sa", sa: nullStr, scriptPath: nullStr, want: nil},
			{name: "empty_sa", sa: s(""), scriptPath: nullStr, want: nil},
			{name: "whitespace_sa", sa: s("   "), scriptPath: nullStr, want: nil},
			{name: "default_sa", sa: s("default"), scriptPath: nullStr, want: nil},
			{name: "uppercase_default_sa", sa: s("DEFAULT"), scriptPath: nullStr, want: nil},
			{name: "prefixed_default_sa", sa: s("serviceAccount:default"), scriptPath: nullStr, want: nil},
			{name: "empty_prefixed_sa", sa: s("serviceAccount:"), scriptPath: nullStr, want: nil},
			{name: "custom_sa_auto_bucket", sa: s(saAddr), scriptPath: nullStr, want: []string{"serviceAccount:" + saAddr}},
			{name: "padded_custom_sa", sa: s("  " + saAddr + "  "), scriptPath: nullStr, want: []string{"serviceAccount:" + saAddr}},
			{name: "already_prefixed_custom_sa", sa: s("serviceAccount:" + saAddr), scriptPath: nullStr, want: []string{"serviceAccount:" + saAddr}},
			{name: "custom_sa_empty_script_path", sa: s(saAddr), scriptPath: s(""), want: []string{"serviceAccount:" + saAddr}},
			{name: "custom_sa_user_gs_bucket", sa: s(saAddr), scriptPath: s("gs://shared-bucket"), want: nil},
			{name: "custom_sa_user_bare_bucket", sa: s(saAddr), scriptPath: s("shared-bucket/scripts"), want: nil},
		}
		for _, tc := range cases {
			if got := evalStartupScriptBucketViewers(t, body, tc.sa, tc.scriptPath); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("%s: bucket_viewers = %v, want %v", tc.name, got, tc.want)
			}
		}
	})

	t.Run("batch_job_template_sa_normalization", func(t *testing.T) {
		batchMain := parseHCLFile(t, "../modules/scheduler/batch-job-template/main.tf")
		expr := findBlockAttribute(t, batchMain.Blocks, "locals", "startup_script_service_account")
		saObjType := cty.Object(map[string]cty.Type{"email": cty.String})
		cases := []struct {
			name string
			val  cty.Value
			want cty.Value
		}{
			{name: "null_object", val: cty.NullVal(saObjType), want: nullStr},
			{name: "null_email", val: cty.ObjectVal(map[string]cty.Value{"email": nullStr}), want: nullStr},
			{name: "empty_email", val: cty.ObjectVal(map[string]cty.Value{"email": s("")}), want: nullStr},
			{name: "whitespace_email", val: cty.ObjectVal(map[string]cty.Value{"email": s("  ")}), want: nullStr},
			{name: "trimmed_email", val: cty.ObjectVal(map[string]cty.Value{"email": s("  " + saAddr + "  ")}), want: s(saAddr)},
		}
		for _, tc := range cases {
			got := evalExpr(t, expr, varCtx(map[string]cty.Value{"service_account": tc.val}))
			if tc.want.IsNull() {
				if !got.IsNull() {
					t.Errorf("%s: got %#v, want null", tc.name, got)
				}
				continue
			}
			assertRawEquals(t, tc.name, got, tc.want)
		}
	})
}

func renderDiagonDaemonDocs(t *testing.T, expr hclsyntax.Expression, img string) []json.RawMessage {
	t.Helper()
	ctx := &hcl.EvalContext{
		Functions: hclEvalFunctions(),
		Variables: map[string]cty.Value{"image": cty.StringVal(img)},
	}
	val := evalExpr(t, expr, ctx)
	decoder := k8syaml.NewYAMLOrJSONDecoder(strings.NewReader(val.AsString()), 4096)
	var docs []json.RawMessage
	for {
		var raw json.RawMessage
		err := decoder.Decode(&raw)
		if err == io.EOF {
			return docs
		}
		if err != nil {
			t.Fatalf("failed to decode YAML document: %v", err)
		}
		docs = append(docs, raw)
	}
}

func decodeK8sDoc[T any](t *testing.T, raw json.RawMessage, wantKind string) T {
	t.Helper()
	var meta metav1.TypeMeta
	if err := json.Unmarshal(raw, &meta); err != nil || meta.Kind != wantKind {
		t.Fatalf("doc kind = %q (err=%v), want %s", meta.Kind, err, wantKind)
	}
	var obj T
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&obj); err != nil {
		t.Fatalf("strict decode of %s failed: %v", wantKind, err)
	}
	return obj
}

func assertDiagonNamespace(t *testing.T, raw json.RawMessage) {
	t.Helper()
	ns := decodeK8sDoc[corev1.Namespace](t, raw, "Namespace")
	if ns.Name != "diagon" {
		t.Fatalf("Namespace name = %q, want diagon", ns.Name)
	}
	if ns.Labels["pod-security.kubernetes.io/enforce"] != "privileged" {
		t.Fatalf("Namespace PSS label = %q, want privileged", ns.Labels["pod-security.kubernetes.io/enforce"])
	}
}

func assertDiagonResourceQuota(t *testing.T, raw json.RawMessage) {
	t.Helper()
	rq := decodeK8sDoc[corev1.ResourceQuota](t, raw, "ResourceQuota")
	if rq.Namespace != "diagon" {
		t.Fatalf("ResourceQuota namespace = %q, want diagon", rq.Namespace)
	}
	if pods, ok := rq.Spec.Hard[corev1.ResourcePods]; !ok || pods.Cmp(resource.MustParse("1000")) < 0 {
		t.Fatalf("ResourceQuota hard pods = %v, want a generous limit", rq.Spec.Hard)
	}
	want := []corev1.ScopedResourceSelectorRequirement{{
		ScopeName: corev1.ResourceQuotaScopePriorityClass,
		Operator:  corev1.ScopeSelectorOpIn,
		Values:    []string{"system-node-critical"},
	}}
	if rq.Spec.ScopeSelector == nil || !reflect.DeepEqual(rq.Spec.ScopeSelector.MatchExpressions, want) {
		t.Fatalf("ResourceQuota scopeSelector = %+v, want %+v", rq.Spec.ScopeSelector, want)
	}
}

func assertDiagonServiceAccount(t *testing.T, raw json.RawMessage) {
	t.Helper()
	sa := decodeK8sDoc[corev1.ServiceAccount](t, raw, "ServiceAccount")
	if sa.Name != "diagon-daemon-sa" || sa.Namespace != "diagon" {
		t.Fatalf("ServiceAccount = %s/%s, want diagon/diagon-daemon-sa", sa.Namespace, sa.Name)
	}
	if sa.AutomountServiceAccountToken == nil || *sa.AutomountServiceAccountToken {
		t.Fatal("expected automountServiceAccountToken=false on diagon-daemon-sa")
	}
}

func assertDiagonNodeAffinity(t *testing.T, affinity *corev1.Affinity) {
	t.Helper()
	if affinity == nil || affinity.NodeAffinity == nil ||
		affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		t.Fatal("missing requiredDuringSchedulingIgnoredDuringExecution nodeAffinity")
	}
	terms := affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	wantTerms := []corev1.NodeSelectorTerm{
		{
			MatchExpressions: []corev1.NodeSelectorRequirement{
				{Key: "kubernetes.io/arch", Operator: corev1.NodeSelectorOpIn, Values: []string{"amd64"}},
				{Key: "kubernetes.io/os", Operator: corev1.NodeSelectorOpIn, Values: []string{"linux"}},
				{Key: "cloud.google.com/gke-tpu-accelerator", Operator: corev1.NodeSelectorOpExists},
			},
		},
		{
			MatchExpressions: []corev1.NodeSelectorRequirement{
				{Key: "kubernetes.io/arch", Operator: corev1.NodeSelectorOpIn, Values: []string{"amd64"}},
				{Key: "kubernetes.io/os", Operator: corev1.NodeSelectorOpIn, Values: []string{"linux"}},
				{Key: "cloud.google.com/gke-accelerator", Operator: corev1.NodeSelectorOpExists},
			},
		},
	}
	if !reflect.DeepEqual(terms, wantTerms) {
		t.Fatalf("nodeSelectorTerms mismatch:\ngot:  %+v\nwant: %+v", terms, wantTerms)
	}
}

func assertDiagonTolerations(t *testing.T, tolerations []corev1.Toleration) {
	t.Helper()
	want := []corev1.Toleration{
		{Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
		{Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute},
	}
	if !reflect.DeepEqual(tolerations, want) {
		t.Fatalf("tolerations = %+v, want %+v", tolerations, want)
	}
}

func assertDiagonContainer(t *testing.T, containers []corev1.Container, wantImage string) {
	t.Helper()
	if len(containers) != 1 {
		t.Fatalf("expected 1 container, got %d", len(containers))
	}
	c := containers[0]
	if c.Name != "diagon-daemon" || c.Image != wantImage || c.ImagePullPolicy != "" {
		t.Fatalf("unexpected container metadata: name=%q image=%q pullPolicy=%q", c.Name, c.Image, c.ImagePullPolicy)
	}
	if c.SecurityContext == nil || c.SecurityContext.Privileged == nil || !*c.SecurityContext.Privileged {
		t.Fatal("expected container securityContext.privileged=true")
	}
	wantCmd := []string{
		"/mldiagnostics_extension_files/bin/mldiagnostics_extension",
		"-standalone=true",
		"-channel=hypercomputecluster.googleapis.com/diagnostics",
		"-alsologtostderr=true",
	}
	if !reflect.DeepEqual(c.Command, wantCmd) {
		t.Fatalf("container command mismatch: got %v, want %v", c.Command, wantCmd)
	}
	res := c.Resources
	if !res.Requests.Cpu().Equal(resource.MustParse("10m")) || !res.Requests.Memory().Equal(resource.MustParse("32Mi")) {
		t.Fatalf("requests = %v, want cpu 10m and memory 32Mi", res.Requests)
	}
	if !res.Limits.Memory().Equal(resource.MustParse("256Mi")) {
		t.Fatalf("memory limit = %s, want 256Mi", res.Limits.Memory().String())
	}
	if _, hasCPULimit := res.Limits[corev1.ResourceCPU]; hasCPULimit {
		t.Fatal("expected no CPU limit on diagon-daemon container")
	}
}

func assertDiagonDaemonSet(t *testing.T, raw json.RawMessage, wantImage string) {
	t.Helper()
	ds := decodeK8sDoc[appsv1.DaemonSet](t, raw, "DaemonSet")
	if ds.Name != "diagon-daemon" || ds.Namespace != "diagon" {
		t.Fatalf("DaemonSet = %s/%s, want diagon/diagon-daemon", ds.Namespace, ds.Name)
	}
	podSpec := ds.Spec.Template.Spec
	if !podSpec.HostNetwork || podSpec.DNSPolicy != corev1.DNSClusterFirstWithHostNet {
		t.Fatalf("expected hostNetwork=true and ClusterFirstWithHostNet, got hostNetwork=%t dnsPolicy=%s", podSpec.HostNetwork, podSpec.DNSPolicy)
	}
	if podSpec.ServiceAccountName != "diagon-daemon-sa" {
		t.Fatalf("serviceAccountName = %q, want diagon-daemon-sa", podSpec.ServiceAccountName)
	}
	if podSpec.PriorityClassName != "system-node-critical" {
		t.Fatalf("priorityClassName = %q, want system-node-critical", podSpec.PriorityClassName)
	}
	if podSpec.TerminationGracePeriodSeconds == nil || *podSpec.TerminationGracePeriodSeconds != 30 {
		t.Fatalf("terminationGracePeriodSeconds = %v, want 30", podSpec.TerminationGracePeriodSeconds)
	}
	assertDiagonTolerations(t, podSpec.Tolerations)
	assertDiagonDaemonSetRollout(t, ds)
	assertDiagonNodeAffinity(t, podSpec.Affinity)
	assertDiagonContainer(t, podSpec.Containers, wantImage)
}

// assertDiagonDaemonSetRollout checks the selector, rollout strategy, and token settings.
func assertDiagonDaemonSetRollout(t *testing.T, ds appsv1.DaemonSet) {
	t.Helper()
	if ds.Spec.Selector == nil || !reflect.DeepEqual(ds.Spec.Selector.MatchLabels, ds.Spec.Template.Labels) {
		t.Fatalf("selector %v does not match template labels %v", ds.Spec.Selector, ds.Spec.Template.Labels)
	}
	ru := ds.Spec.UpdateStrategy.RollingUpdate
	if ds.Spec.UpdateStrategy.Type != appsv1.RollingUpdateDaemonSetStrategyType || ru == nil || ru.MaxUnavailable == nil || ru.MaxUnavailable.String() != "25%" {
		t.Fatalf("updateStrategy = %+v, want RollingUpdate with maxUnavailable 25%%", ds.Spec.UpdateStrategy)
	}
	if tok := ds.Spec.Template.Spec.AutomountServiceAccountToken; tok == nil || *tok {
		t.Fatal("expected automountServiceAccountToken=false on the daemon pods")
	}
}

func TestDiagonDaemonTemplateYAML(t *testing.T) {
	tmplBytes, err := os.ReadFile(gkeClusterDir + "/templates/diagon-daemon.yaml.tftpl")
	if err != nil {
		t.Fatal(err)
	}
	expr, diags := hclsyntax.ParseTemplate(tmplBytes, "diagon-daemon.yaml.tftpl", hcl.InitialPos)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	for _, img := range []string{defaultMLDiagnosticsDaemonImage, pinnedMLDiagnosticsDaemonImage} {
		t.Run(img, func(t *testing.T) {
			docs := renderDiagonDaemonDocs(t, expr, img)
			if len(docs) != 4 {
				t.Fatalf("decoded %d Kubernetes documents, want 4", len(docs))
			}
			assertDiagonNamespace(t, docs[0])
			assertDiagonResourceQuota(t, docs[1])
			assertDiagonServiceAccount(t, docs[2])
			assertDiagonDaemonSet(t, docs[3], img)
		})
	}
}
