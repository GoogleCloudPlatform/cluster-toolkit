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

func runRegionCheck(t *testing.T, bp config.Blueprint, inputs config.Dict, wantWarn []string) string {
	t.Helper()
	infoOut, errOut, err := captureLogs(t, func() error { return testMLDiagnosticsRegion(bp, inputs) })
	if err != nil {
		t.Fatalf("testMLDiagnosticsRegion returned unexpected error: %v", err)
	}
	assertLogs(t, infoOut, errOut, wantWarn)
	return errOut
}

func assertLogs(t *testing.T, infoOut, errOut string, wantWarn []string) {
	t.Helper()
	if infoOut != "" {
		t.Errorf("stdout = %q, want empty", infoOut)
	}
	if len(wantWarn) == 0 {
		if errOut != "" {
			t.Errorf("stderr = %q, want empty", errOut)
		}
		return
	}
	for _, sub := range wantWarn {
		if !strings.Contains(errOut, sub) {
			t.Errorf("stderr missing %q\ngot: %q", sub, errOut)
		}
	}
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

	makeBP := func(withProject, skip bool, level int) config.Blueprint {
		vars := ctyMap{"region": cty.StringVal("europe-west4"), enableMLDiagnosticsDaemonSetting: cty.True}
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

	for _, tc := range []struct {
		name     string
		bp       config.Blueprint
		wantErr  bool
		wantWarn []string
	}{
		{"runs_before_failing_project_exists_and_air_gapped", makeBP(true, false, config.ValidationError), true, []string{`Region "europe-west4"`, "--skip-validators=test_ml_diagnostics_region"}},
		{"runs_without_project_id", makeBP(false, false, config.ValidationError), false, []string{`Region "europe-west4"`, mlDiagnosticsDocsURL}},
		{"skip_validators_silences", makeBP(false, true, config.ValidationError), false, nil},
		{"validation_ignore_silences", makeBP(false, false, config.ValidationIgnore), false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			infoOut, errOut, err := captureLogs(t, func() error { return Execute(tc.bp) })
			if (err != nil) != tc.wantErr {
				t.Fatalf("Execute error = %v, wantErr %t", err, tc.wantErr)
			}
			assertLogs(t, infoOut, errOut, tc.wantWarn)
		})
	}
}

func TestMLDiagnosticsRegionImplicitAndResolution(t *testing.T) {
	s := cty.StringVal
	daemonRef := config.GlobalRef(enableMLDiagnosticsDaemonSetting).AsValue()
	fullWarn := func(r string) []string {
		return []string{`Region "` + r + `"`, "Workload Monitoring and telemetry", mlDiagnosticsDocsURL, "enable_ml_diagnostics_daemon: false", "--skip-validators=test_ml_diagnostics_region"}
	}

	for _, region := range MLDiagnosticsDaemonSupportedRegions() {
		bp := testBP(ctyMap{"region": s(region)}, daemonMod("gke", gkeClusterSrc, ctyMap{enableMLDiagnosticsDaemonSetting: cty.True}))
		runRegionCheck(t, bp, config.Dict{}, nil)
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
		t.Run(tc.name, func(t *testing.T) { runRegionCheck(t, tc.bp, config.Dict{}, tc.wantWarn) })
	}

	t.Run("deduplication_and_sorted_order", func(t *testing.T) {
		bp := testBP(nil,
			daemonMod("m1", gkeClusterSrc, ctyMap{"region": s("europe-west4"), enableMLDiagnosticsDaemonSetting: cty.True}),
			daemonMod("m2", gkeClusterSrc, ctyMap{"region": s("europe-west4"), enableMLDiagnosticsDaemonSetting: cty.True}),
			daemonMod("m3", gkeClusterSrc, ctyMap{"region": s("asia-east1"), enableMLDiagnosticsDaemonSetting: cty.True}),
		)
		errOut := runRegionCheck(t, bp, config.Dict{}, []string{`"asia-east1"`, `"europe-west4"`})
		if strings.Count(errOut, `"europe-west4"`) != 1 || strings.Index(errOut, `"asia-east1"`) >= strings.Index(errOut, `"europe-west4"`) {
			t.Fatalf("expected deduplicated alphabetical warnings, got %q", errOut)
		}
	})
}

func TestMLDiagnosticsRegionExplicitInvocation(t *testing.T) {
	s := cty.StringVal
	explicitBP := func(vars ctyMap) config.Blueprint {
		bp := testBP(vars)
		bp.Validators = []config.Validator{{Validator: testMLDiagnosticsRegionName}}
		return bp
	}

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
	} {
		t.Run(tc.name, func(t *testing.T) { runRegionCheck(t, tc.bp, tc.inputs, tc.wantWarn) })
	}
}
