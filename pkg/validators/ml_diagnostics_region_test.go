// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package validators

import (
	"hpc-toolkit/pkg/config"
	"hpc-toolkit/pkg/logging"
	"slices"
	"strings"
	"testing"

	"github.com/zclconf/go-cty/cty"
)

const (
	gkeClusterSrc    = "modules/scheduler/gke-cluster"
	startupScriptSrc = "modules/scripts/startup-script"
)

type ctyMap = map[string]cty.Value

func daemonMod(id, src string, settings ctyMap) config.Module {
	m := testMod(id, settings)
	m.Source = src
	return m
}

func captureLogs(t *testing.T, fn func() error) (string, string, error) {
	t.Helper()
	snapshot, restore := logging.CaptureForTesting(t)
	defer restore()
	err := fn()
	infoOut, errOut := snapshot()
	return infoOut, errOut, err
}

func assertStream(t *testing.T, stream, got string, want []string) {
	t.Helper()
	if len(want) == 0 {
		if got != "" {
			t.Errorf("%s = %q, want empty", stream, got)
		}
		return
	}
	for _, sub := range want {
		if !strings.Contains(got, sub) {
			t.Errorf("%s missing %q\ngot: %q", stream, sub, got)
		}
	}
}

func runRegionCheck(t *testing.T, bp config.Blueprint, inputs config.Dict, wantInfo, wantWarn []string) (string, string) {
	t.Helper()
	infoOut, errOut, err := captureLogs(t, func() error { return testMLDiagnosticsRegion(bp, inputs) })
	if err != nil {
		t.Fatalf("testMLDiagnosticsRegion returned unexpected error: %v", err)
	}
	assertStream(t, "stdout", infoOut, wantInfo)
	assertStream(t, "stderr", errOut, wantWarn)
	return infoOut, errOut
}

func regionGateExprVal() cty.Value {
	parts := make([]string, len(mlDiagnosticsDaemonSupportedRegions))
	for i, r := range mlDiagnosticsDaemonSupportedRegions {
		parts[i] = `var.region == "` + r + `"`
	}
	return config.MustParseExpression(strings.Join(parts, " || ")).AsValue()
}

func TestMLDiagnosticsDaemonSupportedRegions(t *testing.T) {
	want := []string{"asia-south1", "europe-west1", "us-central1", "us-east1", "us-east4", "us-east5", "us-west1"}
	got := MLDiagnosticsDaemonSupportedRegions()
	if !slices.Equal(got, want) || !slices.IsSorted(got) {
		t.Fatalf("MLDiagnosticsDaemonSupportedRegions() = %v, want sorted %v", got, want)
	}
	got[0] = "mutated"
	if fresh := MLDiagnosticsDaemonSupportedRegions(); fresh[0] != "asia-south1" {
		t.Fatalf("mutating returned slice affected canonical list: %v", fresh)
	}
}

func TestExtractRegionFromZone(t *testing.T) {
	for _, tc := range [][2]string{
		{"us-central1-a", "us-central1"}, {"  us-central1-ai1a  ", "us-central1"},
		{"europe-west12-c", "europe-west12"}, {"northamerica-northeast2-a", "northamerica-northeast2"},
		{"us-central1", ""}, {"europe-west4", ""}, {"us-central1-", ""},
		{"us-central1-1", ""}, {"us-central-a", ""}, {"US-CENTRAL1-A", ""}, {"", ""}, {"   ", ""},
	} {
		if got := extractRegionFromZone(tc[0]); got != tc[1] {
			t.Errorf("extractRegionFromZone(%q) = %q, want %q", tc[0], got, tc[1])
		}
	}
}

func TestDefaultsMLDiagnosticsRegionAttachmentAndOrder(t *testing.T) {
	s := cty.StringVal
	daemonRef := config.GlobalRef(enableMLDiagnosticsDaemonSetting).AsValue()
	gkeVal := func(v cty.Value) config.Module {
		return daemonMod("gke", gkeClusterSrc, ctyMap{enableMLDiagnosticsDaemonSetting: v})
	}
	base := ctyMap{"project_id": s("p"), "region": s("europe-west4")}

	cases := []struct {
		name       string
		bp         config.Blueprint
		wantAttach bool
	}{
		{"unrelated", testBP(base), false},
		{"true_with_project", testBP(base, gkeVal(cty.True)), true},
		{"string_true_no_project", testBP(ctyMap{"region": s("europe-west4")}, gkeVal(s("true"))), true},
		{"marked_true", testBP(base, gkeVal(cty.True.Mark("sensitive"))), true},
		{"broken_unrelated_var_fallback", testBP(ctyMap{
			"region": s("europe-west4"), enableMLDiagnosticsDaemonSetting: cty.True,
			"broken": config.GlobalRef("nonexistent").AsValue(),
		}, gkeVal(daemonRef)), true},
		{"literal_false", testBP(base, gkeVal(cty.False)), false},
		{"vars_literal_false", testBP(ctyMap{"project_id": s("p"), "region": s("europe-west4"), enableMLDiagnosticsDaemonSetting: cty.False}, gkeVal(daemonRef)), false},
		{"region_gated_expr_false", testBP(ctyMap{"project_id": s("p"), "region": s("europe-west4"), enableMLDiagnosticsDaemonSetting: regionGateExprVal()}, gkeVal(daemonRef)), true},
		{"region_gated_expr_true", testBP(ctyMap{"project_id": s("p"), "region": s("us-central1"), enableMLDiagnosticsDaemonSetting: regionGateExprVal()}, gkeVal(daemonRef)), true},
		{"non_region_expr_false", testBP(ctyMap{
			"project_id": s("p"), "region": s("europe-west4"), "other": cty.False,
			enableMLDiagnosticsDaemonSetting: config.MustParseExpression(`var.region == "us-central1" && var.other`).AsValue(),
		}, gkeVal(daemonRef)), false},
		{"no_ref_expr_false", testBP(ctyMap{
			"project_id": s("p"), "region": s("europe-west4"),
			enableMLDiagnosticsDaemonSetting: config.MustParseExpression("false").AsValue(),
		}, gkeVal(daemonRef)), false},
		{"cyclic_global_refs", testBP(ctyMap{
			"project_id": s("p"), "region": s("europe-west4"),
			enableMLDiagnosticsDaemonSetting: config.GlobalRef("alias").AsValue(),
			"alias":                          config.GlobalRef(enableMLDiagnosticsDaemonSetting).AsValue(),
		}, gkeVal(daemonRef)), false},
		{"string_false", testBP(base, gkeVal(s("false"))), false},
		{"number_one", testBP(base, gkeVal(cty.NumberIntVal(1))), false},
		{"invalid_string", testBP(base, gkeVal(s("yes"))), false},
		{"unknown_bool", testBP(base, gkeVal(cty.UnknownVal(cty.Bool))), false},
		{"null_dynamic", testBP(base, gkeVal(cty.NullVal(cty.DynamicPseudoType))), false},
		{"module_output_ref", testBP(base, gkeVal(config.ModuleRef("other", "flag").AsValue())), false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			defs := defaults(tc.bp)
			regIdx := slices.IndexFunc(defs, func(v config.Validator) bool { return v.Validator == testMLDiagnosticsRegionName })
			projIdx := slices.IndexFunc(defs, func(v config.Validator) bool { return v.Validator == testProjectExistsName })
			if (regIdx >= 0) != tc.wantAttach {
				t.Fatalf("attached = %t (idx=%d), want %t", regIdx >= 0, regIdx, tc.wantAttach)
			}
			if tc.wantAttach && projIdx >= 0 && regIdx > projIdx {
				t.Fatalf("%s (idx=%d) must precede %s (idx=%d)", testMLDiagnosticsRegionName, regIdx, testProjectExistsName, projIdx)
			}
		})
	}
}

func TestExecuteMLDiagnosticsRegionOfflineAndSkips(t *testing.T) {
	t.Setenv("GCLUSTER_AIR_GAPPED", "true")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "/nonexistent/ml-diagnostics-test-creds.json")

	makeBP := func(daemonVal cty.Value, withProject, skip bool, level int) config.Blueprint {
		vars := ctyMap{"region": cty.StringVal("europe-west4"), enableMLDiagnosticsDaemonSetting: daemonVal}
		if withProject {
			vars["project_id"] = cty.StringVal("nonexistent-project")
		}
		bp := testBP(vars, daemonMod("gke", gkeClusterSrc, ctyMap{
			"region":                         config.GlobalRef("region").AsValue(),
			enableMLDiagnosticsDaemonSetting: config.GlobalRef(enableMLDiagnosticsDaemonSetting).AsValue(),
		}))
		bp.ValidationLevel = level
		if skip {
			bp.SkipValidator(testMLDiagnosticsRegionName)
		}
		return bp
	}

	regionExpr := regionGateExprVal()
	for _, tc := range []struct {
		name               string
		bp                 config.Blueprint
		wantErr            bool
		wantInfo, wantWarn []string
	}{
		{"case2_runs_before_failing_project_exists_and_air_gapped", makeBP(cty.True, true, false, config.ValidationError), true, nil, []string{`Region "europe-west4"`, "--skip-validators=test_ml_diagnostics_region"}},
		{"case2_runs_without_project_id", makeBP(cty.True, false, false, config.ValidationError), false, nil, []string{`Region "europe-west4"`, mlDiagnosticsDocsURL}},
		{"case2_skip_validators_silences", makeBP(cty.True, false, true, config.ValidationError), false, nil, nil},
		{"case2_validation_ignore_silences", makeBP(cty.True, false, false, config.ValidationIgnore), false, nil, nil},
		{"case1_runs_before_failing_project_exists", makeBP(regionExpr, true, false, config.ValidationError), true, []string{`defaults to disabled in region "europe-west4"`, "enable_ml_diagnostics_daemon: true"}, nil},
		{"case1_runs_without_project_id", makeBP(regionExpr, false, false, config.ValidationError), false, []string{`defaults to disabled in region "europe-west4"`, mlDiagnosticsDocsURL}, nil},
		{"case1_skip_validators_silences", makeBP(regionExpr, false, true, config.ValidationError), false, nil, nil},
		{"case1_validation_ignore_silences", makeBP(regionExpr, false, false, config.ValidationIgnore), false, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			infoOut, errOut, err := captureLogs(t, func() error { return Execute(tc.bp) })
			if (err != nil) != tc.wantErr {
				t.Fatalf("Execute error = %v, wantErr %t", err, tc.wantErr)
			}
			assertStream(t, "stdout", infoOut, tc.wantInfo)
			assertStream(t, "stderr", errOut, tc.wantWarn)
		})
	}
}

func TestMLDiagnosticsRegionCase1DefaultDisabled(t *testing.T) {
	s := cty.StringVal
	daemonRef := config.GlobalRef(enableMLDiagnosticsDaemonSetting).AsValue()
	regionExpr := regionGateExprVal()
	gkeBP := func(vars ctyMap, daemonVal cty.Value) config.Blueprint {
		return testBP(vars, daemonMod("gke", gkeClusterSrc, ctyMap{enableMLDiagnosticsDaemonSetting: daemonVal}))
	}
	fullInfo := func(r string) []string {
		return []string{
			`Google Cloud ML Diagnostics daemon defaults to disabled in region "` + r + `"`,
			strings.Join(mlDiagnosticsDaemonSupportedRegions, ", "), mlDiagnosticsDocsURL, "enable_ml_diagnostics_daemon: true",
		}
	}

	for _, region := range MLDiagnosticsDaemonSupportedRegions() {
		runRegionCheck(t, gkeBP(ctyMap{"region": s(region), enableMLDiagnosticsDaemonSetting: regionExpr}, daemonRef), config.Dict{}, nil, nil)
	}

	cases := []struct {
		name               string
		bp                 config.Blueprint
		wantInfo, wantWarn []string
	}{
		{"vars_region_gated_unsupported", gkeBP(ctyMap{"region": s("europe-west4"), enableMLDiagnosticsDaemonSetting: regionExpr}, daemonRef), fullInfo("europe-west4"), nil},
		{"direct_module_region_expr", gkeBP(ctyMap{"region": s("us-south1")}, regionExpr), fullInfo("us-south1"), nil},
		{"zone_gated_expr_unsupported", gkeBP(ctyMap{"zone": s("europe-west4-a"), enableMLDiagnosticsDaemonSetting: config.MustParseExpression(`var.zone == "us-central1-a"`).AsValue()}, daemonRef), fullInfo("europe-west4"), nil},
		{"chained_global_ref", gkeBP(ctyMap{"region": s("asia-northeast1"), "alias": regionExpr, enableMLDiagnosticsDaemonSetting: config.GlobalRef("alias").AsValue()}, daemonRef), fullInfo("asia-northeast1"), nil},
		{"string_false_region_expr", gkeBP(ctyMap{"region": s("europe-west4"), enableMLDiagnosticsDaemonSetting: config.MustParseExpression(`var.region == "us-central1" ? "true" : "false"`).AsValue()}, daemonRef), fullInfo("europe-west4"), nil},
		{"broken_unrelated_var_case1_info", gkeBP(ctyMap{"region": s("europe-west4"), enableMLDiagnosticsDaemonSetting: regionExpr, "broken": config.GlobalRef("missing").AsValue()}, daemonRef), fullInfo("europe-west4"), nil},
		{"broken_unrelated_var_supported_region_zonal_case2_warn", testBP(
			ctyMap{"region": s("us-central1"), enableMLDiagnosticsDaemonSetting: regionExpr, "broken": config.GlobalRef("missing").AsValue()},
			daemonMod("gke", gkeClusterSrc, ctyMap{"cluster_availability_type": s("ZONAL"), "zone": s("europe-west4-a"), enableMLDiagnosticsDaemonSetting: daemonRef}),
		), nil, []string{`Region "europe-west4"`, "--skip-validators=test_ml_diagnostics_region"}},
		{"marked_expr_and_marked_region", gkeBP(ctyMap{"region": s("europe-west4").Mark("sensitive"), enableMLDiagnosticsDaemonSetting: regionExpr.Mark("sensitive")}, daemonRef), fullInfo("europe-west4"), nil},
		{"literal_false_silent", gkeBP(ctyMap{"region": s("us-central2"), enableMLDiagnosticsDaemonSetting: cty.False}, daemonRef), nil, nil},
		{"false_expr_in_supported_region_silent", gkeBP(ctyMap{"region": s("us-central1"), enableMLDiagnosticsDaemonSetting: config.MustParseExpression(`var.region == "us-east5"`).AsValue()}, daemonRef), nil, nil},
		{"unresolved_region_silent", gkeBP(ctyMap{"region": s(""), enableMLDiagnosticsDaemonSetting: regionExpr}, daemonRef), nil, nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			infoOut, _ := runRegionCheck(t, tc.bp, config.Dict{}, tc.wantInfo, tc.wantWarn)
			if infoOut != "" && strings.Contains(strings.ToLower(infoOut), "automatically disabled") {
				t.Errorf("stdout must use non-mutating phrasing, got: %q", infoOut)
			}
		})
	}

	t.Run("dedup_sorted_and_case2_takes_precedence_per_region", func(t *testing.T) {
		bp := testBP(
			ctyMap{"region": s("europe-west4"), enableMLDiagnosticsDaemonSetting: regionExpr},
			daemonMod("m1", gkeClusterSrc, ctyMap{"region": s("europe-west4"), enableMLDiagnosticsDaemonSetting: cty.True}),
			daemonMod("m2", gkeClusterSrc, ctyMap{"region": s("europe-west4"), enableMLDiagnosticsDaemonSetting: daemonRef}),
			daemonMod("m3", gkeClusterSrc, ctyMap{"region": s("us-south1"), enableMLDiagnosticsDaemonSetting: daemonRef}),
			daemonMod("m4", gkeClusterSrc, ctyMap{"region": s("asia-east1"), enableMLDiagnosticsDaemonSetting: daemonRef}),
			daemonMod("m5", gkeClusterSrc, ctyMap{"region": s("asia-east1"), enableMLDiagnosticsDaemonSetting: daemonRef}),
		)
		infoOut, errOut := runRegionCheck(t, bp, config.Dict{}, []string{`"asia-east1"`, `"us-south1"`}, []string{`Region "europe-west4"`})
		if strings.Contains(infoOut, `"europe-west4"`) || strings.Count(infoOut, `"asia-east1"`) != 1 || strings.Index(infoOut, `"asia-east1"`) >= strings.Index(infoOut, `"us-south1"`) {
			t.Fatalf("unexpected Case 1 stdout: %q", infoOut)
		}
		if strings.Count(errOut, `"europe-west4"`) != 1 {
			t.Fatalf("expected single Case 2 warning for europe-west4, got %q", errOut)
		}
	})
}

func TestMLDiagnosticsRegionImplicitAndResolution(t *testing.T) {
	s := cty.StringVal
	daemonRef := config.GlobalRef(enableMLDiagnosticsDaemonSetting).AsValue()
	fullWarn := func(r string) []string {
		return []string{`Region "` + r + `"`, "Workload Monitoring and telemetry", mlDiagnosticsDocsURL, "enable_ml_diagnostics_daemon: false", "--skip-validators=test_ml_diagnostics_region"}
	}

	for _, region := range MLDiagnosticsDaemonSupportedRegions() {
		bp := testBP(ctyMap{"region": s(region)}, daemonMod("gke", gkeClusterSrc, ctyMap{enableMLDiagnosticsDaemonSetting: cty.True}))
		runRegionCheck(t, bp, config.Dict{}, nil, nil)
	}

	cases := []struct {
		name     string
		bp       config.Blueprint
		wantWarn []string
	}{
		{"module_true", testBP(ctyMap{"region": s("europe-west4")}, daemonMod("gke", gkeClusterSrc, ctyMap{enableMLDiagnosticsDaemonSetting: cty.True})), fullWarn("europe-west4")},
		{"vars_true", testBP(ctyMap{"region": s("asia-northeast1"), enableMLDiagnosticsDaemonSetting: cty.True}, daemonMod("gke", gkeClusterSrc, ctyMap{enableMLDiagnosticsDaemonSetting: daemonRef})), fullWarn("asia-northeast1")},
		{"string_true", testBP(ctyMap{"region": s("us-west4")}, daemonMod("gke", gkeClusterSrc, ctyMap{enableMLDiagnosticsDaemonSetting: s("true")})), fullWarn("us-west4")},
		{"marked_true", testBP(ctyMap{"region": s("europe-west4")}, daemonMod("gke", gkeClusterSrc, ctyMap{enableMLDiagnosticsDaemonSetting: cty.True.Mark("sensitive")})), fullWarn("europe-west4")},
		{"broken_unrelated_var_fallback", testBP(ctyMap{
			"region": s("europe-west4"), enableMLDiagnosticsDaemonSetting: cty.True, "broken": config.GlobalRef("missing").AsValue(),
		}, daemonMod("gke", gkeClusterSrc, ctyMap{enableMLDiagnosticsDaemonSetting: daemonRef})), fullWarn("europe-west4")},
		{"ignored_non_truthy_values", testBP(ctyMap{"region": s("europe-west4")},
			daemonMod("m1", gkeClusterSrc, ctyMap{enableMLDiagnosticsDaemonSetting: cty.False}),
			daemonMod("m2", gkeClusterSrc, ctyMap{enableMLDiagnosticsDaemonSetting: s("false")}),
			daemonMod("m3", gkeClusterSrc, ctyMap{enableMLDiagnosticsDaemonSetting: cty.NumberIntVal(1)}),
			daemonMod("m4", gkeClusterSrc, ctyMap{enableMLDiagnosticsDaemonSetting: cty.UnknownVal(cty.Bool)}),
			daemonMod("m5", gkeClusterSrc, ctyMap{enableMLDiagnosticsDaemonSetting: cty.NullVal(cty.DynamicPseudoType)}),
			daemonMod("m6", gkeClusterSrc, ctyMap{enableMLDiagnosticsDaemonSetting: config.ModuleRef("other", "flag").AsValue()}),
		), nil},
		{"gke_zonal_module_zone", testBP(ctyMap{"region": s("us-central1")}, daemonMod("gke", gkeClusterSrc, ctyMap{
			"cluster_availability_type": s(" zonal "), "zone": s("europe-west4-b"), "region": s("us-central1"), enableMLDiagnosticsDaemonSetting: cty.True,
		})), fullWarn("europe-west4")},
		{"gke_zonal_vars_zone_overrides_region", testBP(ctyMap{"region": s("us-central1"), "zone": s("europe-west4-b")}, daemonMod("gke", gkeClusterSrc, ctyMap{
			"cluster_availability_type": s("ZONAL"), enableMLDiagnosticsDaemonSetting: cty.True,
		})), fullWarn("europe-west4")},
		{"gke_zonal_supported_ai_zone_github_src", testBP(ctyMap{"region": s("europe-west4")}, daemonMod("gke", "github.com/GoogleCloudPlatform/cluster-toolkit//modules/scheduler/gke-cluster?ref=main", ctyMap{
			"cluster_availability_type": s("ZONAL"), "zone": s("us-central1-ai1a"), "region": s("europe-west4"), enableMLDiagnosticsDaemonSetting: cty.True,
		})), nil},
		{"gke_zonal_fallback_to_region", testBP(ctyMap{"region": s("us-central1")}, daemonMod("gke", gkeClusterSrc, ctyMap{
			"cluster_availability_type": s("ZONAL"), "region": s("europe-west4"), enableMLDiagnosticsDaemonSetting: cty.True,
		})), fullWarn("europe-west4")},
		{"gke_regional_ignores_zone", testBP(ctyMap{"region": s("europe-west4")}, daemonMod("gke", gkeClusterSrc, ctyMap{
			"cluster_availability_type": s("REGIONAL"), "zone": s("europe-west4-a"), "region": s("us-central1"), enableMLDiagnosticsDaemonSetting: cty.True,
		})), nil},
		{"startup_prefers_vars_region", testBP(ctyMap{"region": s("europe-west4")}, daemonMod("st", startupScriptSrc, ctyMap{
			"region": s("us-central1"), enableMLDiagnosticsDaemonSetting: cty.True,
		})), fullWarn("europe-west4")},
		{"startup_prefers_vars_zone", testBP(ctyMap{"zone": s("us-central1-a")}, daemonMod("st", startupScriptSrc, ctyMap{
			"region": s("europe-west4"), enableMLDiagnosticsDaemonSetting: cty.True,
		})), nil},
		{"startup_falls_back_to_module_region", testBP(nil, daemonMod("st", startupScriptSrc, ctyMap{
			"region": s("asia-northeast1"), enableMLDiagnosticsDaemonSetting: cty.True,
		})), fullWarn("asia-northeast1")},
		{"other_module_zone", testBP(ctyMap{"region": s("us-central1")}, daemonMod("vm", "modules/compute/vm-instance", ctyMap{
			"zone": s("europe-west4-c"), enableMLDiagnosticsDaemonSetting: cty.True,
		})), fullWarn("europe-west4")},
		{"other_module_region", testBP(ctyMap{"region": s("us-central1")}, daemonMod("vm", "modules/compute/vm-instance", ctyMap{
			"region": s("us-west4"), enableMLDiagnosticsDaemonSetting: cty.True,
		})), fullWarn("us-west4")},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { runRegionCheck(t, tc.bp, config.Dict{}, nil, tc.wantWarn) })
	}

	t.Run("deduplication_and_sorted_order", func(t *testing.T) {
		bp := testBP(nil,
			daemonMod("m1", gkeClusterSrc, ctyMap{"region": s("europe-west4"), enableMLDiagnosticsDaemonSetting: cty.True}),
			daemonMod("m2", gkeClusterSrc, ctyMap{"region": s("europe-west4"), enableMLDiagnosticsDaemonSetting: cty.True}),
			daemonMod("m3", gkeClusterSrc, ctyMap{"region": s("asia-east1"), enableMLDiagnosticsDaemonSetting: cty.True}),
		)
		_, errOut := runRegionCheck(t, bp, config.Dict{}, nil, []string{`"asia-east1"`, `"europe-west4"`})
		if strings.Count(errOut, `"europe-west4"`) != 1 || strings.Index(errOut, `"asia-east1"`) >= strings.Index(errOut, `"europe-west4"`) {
			t.Fatalf("expected deduplicated alphabetical warnings, got %q", errOut)
		}
	})
}

func TestMLDiagnosticsRegionExplicitInvocation(t *testing.T) {
	s := cty.StringVal
	explicitBP := func(vars ctyMap, mods ...config.Module) config.Blueprint {
		bp := testBP(vars, mods...)
		bp.Validators = []config.Validator{{Validator: testMLDiagnosticsRegionName}}
		return bp
	}
	regionMod := daemonMod("gke", gkeClusterSrc, ctyMap{enableMLDiagnosticsDaemonSetting: config.GlobalRef(enableMLDiagnosticsDaemonSetting).AsValue()})

	for _, tc := range []struct {
		name     string
		bp       config.Blueprint
		inputs   config.Dict
		wantWarn []string
	}{
		{"supported_region", explicitBP(nil), config.NewDict(ctyMap{"region": s(" us-central1 ")}), nil},
		{"unsupported_region", explicitBP(nil), config.NewDict(ctyMap{"region": s("europe-west4")}), []string{`Region "europe-west4"`, "--skip-validators=test_ml_diagnostics_region"}},
		{"zone_in_region_input", explicitBP(nil), config.NewDict(ctyMap{"region": s("us-central1-a")}), []string{`Region "us-central1-a"`}},
		{"empty_region", explicitBP(nil), config.NewDict(ctyMap{"region": s("   ")}), []string{`input "region" must be a non-empty string`}},
		{"wrong_type_region", explicitBP(nil), config.NewDict(ctyMap{"region": cty.True}), []string{`input "region" must be a non-empty string`}},
		{"unexpected_input_and_warn", explicitBP(nil), config.NewDict(ctyMap{"region": s("europe-west4"), "extra": s("x")}), []string{"unexpected input(s) [extra]", `Region "europe-west4"`}},
		{"fallback_vars_region", explicitBP(ctyMap{"region": s("europe-west4")}), config.Dict{}, []string{`Region "europe-west4"`}},
		{"fallback_vars_zone_unsupported", explicitBP(ctyMap{"zone": s("asia-northeast1-a")}), config.Dict{}, []string{`Region "asia-northeast1"`}},
		{"fallback_vars_zone_supported", explicitBP(ctyMap{"zone": s("us-east5-a")}), config.Dict{}, nil},
		{"unresolved_region", explicitBP(nil), config.Dict{}, []string{"could not determine a region"}},
		{"explicit_takes_precedence_over_region_gated_module", explicitBP(ctyMap{"region": s("europe-west4"), enableMLDiagnosticsDaemonSetting: regionGateExprVal()}, regionMod), config.NewDict(ctyMap{"region": s("us-central1")}), nil},
	} {
		t.Run(tc.name, func(t *testing.T) { runRegionCheck(t, tc.bp, tc.inputs, nil, tc.wantWarn) })
	}
}
