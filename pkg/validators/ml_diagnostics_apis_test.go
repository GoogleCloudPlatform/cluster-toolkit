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
	"context"
	"encoding/json"
	"errors"
	"hpc-toolkit/pkg/config"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/shell"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zclconf/go-cty/cty"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
	serviceusage "google.golang.org/api/serviceusage/v1"
)

type mockServiceUsage struct {
	mu           sync.Mutex
	initProjects []string
	queried      map[string][]string
}

func withMockServiceUsage(t *testing.T, handler http.HandlerFunc) *mockServiceUsage {
	t.Helper()
	t.Setenv(shell.AirGappedEnvVar, "")
	origAirGap := shell.IsKnownAirGapped()
	shell.SetDefaultAirGapped(false)
	t.Cleanup(func() { shell.SetDefaultAirGapped(origAirGap) })

	env := &mockServiceUsage{queried: map[string][]string{}}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		env.mu.Lock()
		proj := strings.TrimPrefix(strings.Split(r.URL.Path, "/services:batchGet")[0], "/v1/projects/")
		env.queried[proj] = append([]string(nil), r.URL.Query()["names"]...)
		env.mu.Unlock()
		handler(w, r)
	}))
	t.Cleanup(ts.Close)

	orig := newMLDiagServiceUsage
	newMLDiagServiceUsage = func(ctx context.Context, projectID string) (*serviceusage.Service, error) {
		env.mu.Lock()
		env.initProjects = append(env.initProjects, projectID)
		env.mu.Unlock()
		return serviceusage.NewService(ctx, option.WithEndpoint(ts.URL), option.WithHTTPClient(ts.Client()))
	}
	t.Cleanup(func() { newMLDiagServiceUsage = orig })
	return env
}

func batchGetHandler(disabled map[string]bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var svcs []*serviceusage.GoogleApiServiceusageV1Service
		for _, full := range r.URL.Query()["names"] {
			_, api, _ := strings.Cut(full, "/services/")
			state := "ENABLED"
			if disabled[api] {
				state = "DISABLED"
			}
			svcs = append(svcs, &serviceusage.GoogleApiServiceusageV1Service{
				Name:   full,
				State:  state,
				Config: &serviceusage.GoogleApiServiceusageV1ServiceConfig{Name: api},
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(&serviceusage.BatchGetServicesResponse{Services: svcs})
	}
}

func mustExpr(s string) cty.Value {
	return config.MustParseExpression(s).AsValue()
}

func assertWarn(t *testing.T, errOut string, want []string, forbid []string) {
	t.Helper()
	if strings.Contains(errOut, "WARNING: WARNING:") {
		t.Fatalf("duplicate WARNING prefix in %q", errOut)
	}
	for _, s := range want {
		if !strings.Contains(errOut, s) {
			t.Errorf("stderr missing %q\ngot: %s", s, errOut)
		}
	}
	for _, s := range forbid {
		if strings.Contains(errOut, s) {
			t.Errorf("stderr unexpectedly contained %q\ngot: %s", s, errOut)
		}
	}
}

func TestDefaultsMLDiagnosticsAttachment(t *testing.T) {
	baseVars := map[string]cty.Value{"project_id": cty.StringVal("p")}
	cases := []struct {
		name      string
		vars      map[string]cty.Value
		mods      []config.Module
		wantCount int
	}{
		{"absent", baseVars, []config.Module{testMod("m", nil)}, 0},
		{"daemon false", baseVars, []config.Module{testMod("m", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.False})}, 0},
		{"managed true", baseVars, []config.Module{testMod("m", map[string]cty.Value{mlDiagnosticsSetting: cty.True})}, 1},
		{"daemon true", baseVars, []config.Module{testMod("m", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.True})}, 1},
		{"both true single validator", baseVars, []config.Module{testMod("m", map[string]cty.Value{mlDiagnosticsSetting: cty.True, mlDiagnosticsDaemonSetting: cty.True})}, 1},
		{"var ref true", map[string]cty.Value{"project_id": cty.StringVal("p"), "flag": cty.True}, []config.Module{testMod("m", map[string]cty.Value{mlDiagnosticsDaemonSetting: mustExpr("var.flag")})}, 1},
		{"var ref fallback with unsupported unrelated var", map[string]cty.Value{"project_id": cty.StringVal("p"), "flag": cty.True, "bad": mustExpr(`concat(["a"], ["b"])`)}, []config.Module{testMod("m", map[string]cty.Value{mlDiagnosticsDaemonSetting: config.GlobalRef("flag").AsValue()})}, 1},
		{"compound expr true", map[string]cty.Value{"project_id": cty.StringVal("p"), "a": cty.True, "b": cty.True}, []config.Module{testMod("m", map[string]cty.Value{mlDiagnosticsDaemonSetting: mustExpr("var.a && var.b")})}, 1},
		{"string true", baseVars, []config.Module{testMod("m", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.StringVal("true")})}, 1},
		{"string 1", baseVars, []config.Module{testMod("m", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.StringVal("1")})}, 1},
		{"string 0", baseVars, []config.Module{testMod("m", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.StringVal("0")})}, 0},
		{"string TRUE rejected", baseVars, []config.Module{testMod("m", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.StringVal("TRUE")})}, 0},
		{"number ignored", baseVars, []config.Module{testMod("m", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.NumberIntVal(1)})}, 0},
		{"unknown ignored", baseVars, []config.Module{testMod("m", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.UnknownVal(cty.Bool)})}, 0},
		{"null dynamic ignored", baseVars, []config.Module{testMod("m", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.NullVal(cty.DynamicPseudoType)})}, 0},
		{"module ref ignored", baseVars, []config.Module{testMod("m", map[string]cty.Value{mlDiagnosticsDaemonSetting: mustExpr("module.other.flag")})}, 0},
		{"marked true", baseVars, []config.Module{testMod("m", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.True.Mark("sensitive")})}, 1},
		{"module project without global", nil, []config.Module{testMod("m", map[string]cty.Value{mlDiagnosticsSetting: cty.True, "project_id": cty.StringVal("mod-p")})}, 1},
		{"no project anywhere", nil, []config.Module{testMod("m", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.True})}, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			vs := defaults(testBP(tc.vars, tc.mods...))
			count, apisIdx, mlIdx := 0, -1, -1
			for i, v := range vs {
				if v.Validator == testApisEnabledName {
					apisIdx = i
				}
				if v.Validator == testMLDiagnosticsApisName {
					count++
					mlIdx = i
				}
			}
			if count != tc.wantCount {
				t.Fatalf("got %d %s validators, want %d", count, testMLDiagnosticsApisName, tc.wantCount)
			}
			if count == 1 && apisIdx >= 0 && mlIdx != apisIdx+1 {
				t.Fatalf("expected %s right after %s (%d), got %d", testMLDiagnosticsApisName, testApisEnabledName, apisIdx, mlIdx)
			}
		})
	}
}

func TestMLDiagnosticsAPIs_ModesAndWarnings(t *testing.T) {
	vars := map[string]cty.Value{"project_id": cty.StringVal("proj-a")}
	inputs := config.NewDict(vars)
	cases := []struct {
		name     string
		mods     []config.Module
		disabled map[string]bool
		wantAPIs []string
		wantWarn []string
		forbid   []string
	}{
		{
			name: "disabled makes no calls",
			mods: []config.Module{testMod("m", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.False})},
		},
		{
			name:     "all enabled silent",
			mods:     []config.Module{testMod("m", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.True})},
			wantAPIs: mlDiagnosticsDaemonAPIs,
		},
		{
			name:     "managed only queries hypercomputecluster",
			mods:     []config.Module{testMod("gke", map[string]cty.Value{mlDiagnosticsSetting: cty.True, mlDiagnosticsDaemonSetting: cty.False})},
			disabled: map[string]bool{hypercomputeClusterAPI: true, "logging.googleapis.com": true},
			wantAPIs: mlDiagnosticsManagedAPIs,
			wantWarn: []string{"for Google Cloud ML Diagnostics are not enabled", "gcloud services enable hypercomputecluster.googleapis.com --project=proj-a", "enable_ml_diagnostics: false"},
			forbid:   []string{"daemon", "logging.googleapis.com", "enable_ml_diagnostics_daemon: false"},
		},
		{
			name:     "daemon only deterministic order",
			mods:     []config.Module{testMod("vm", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.True})},
			disabled: map[string]bool{"monitoring.googleapis.com": true, hypercomputeClusterAPI: true},
			wantAPIs: mlDiagnosticsDaemonAPIs,
			wantWarn: []string{"the Google Cloud ML Diagnostics daemon", "gcloud services enable hypercomputecluster.googleapis.com monitoring.googleapis.com --project=proj-a", "enable_ml_diagnostics_daemon: false"},
			forbid:   []string{"logging.googleapis.com"},
		},
		{
			name:     "both enabled hypercomputecluster disabled",
			mods:     []config.Module{testMod("gke", map[string]cty.Value{mlDiagnosticsSetting: cty.True, mlDiagnosticsDaemonSetting: cty.True})},
			disabled: map[string]bool{hypercomputeClusterAPI: true},
			wantAPIs: mlDiagnosticsDaemonAPIs,
			wantWarn: []string{"for Google Cloud ML Diagnostics are not enabled", "enable_ml_diagnostics_daemon: false and enable_ml_diagnostics: false"},
		},
		{
			name:     "both enabled reverse merge logging only disabled uses daemon copy",
			mods:     []config.Module{testMod("vm", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.True}), testMod("gke", map[string]cty.Value{mlDiagnosticsSetting: cty.True, mlDiagnosticsDaemonSetting: cty.False})},
			disabled: map[string]bool{"logging.googleapis.com": true},
			wantAPIs: mlDiagnosticsDaemonAPIs,
			wantWarn: []string{"the Google Cloud ML Diagnostics daemon", "gcloud services enable logging.googleapis.com --project=proj-a", "enable_ml_diagnostics_daemon: false"},
			forbid:   []string{"enable_ml_diagnostics: false"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := withMockServiceUsage(t, batchGetHandler(tc.disabled))
			snap, restore := logging.CaptureForTesting(t)
			defer restore()
			if err := testMLDiagnosticsApis(testBP(vars, tc.mods...), inputs); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			_, errOut := snap()
			if len(tc.wantAPIs) == 0 {
				if len(env.initProjects) != 0 || errOut != "" {
					t.Fatalf("expected 0 calls and empty stderr, got inits=%v stderr=%q", env.initProjects, errOut)
				}
				return
			}
			var wantNames []string
			for _, api := range tc.wantAPIs {
				wantNames = append(wantNames, "projects/proj-a/services/"+api)
			}
			if !slices.Equal(env.queried["proj-a"], wantNames) || !slices.Equal(env.initProjects, []string{"proj-a"}) {
				t.Fatalf("got inits=%v names=%v, want [proj-a] %v", env.initProjects, env.queried["proj-a"], wantNames)
			}
			if len(tc.wantWarn) == 0 && errOut != "" {
				t.Fatalf("expected empty stderr, got %q", errOut)
			}
			assertWarn(t, errOut, tc.wantWarn, tc.forbid)
		})
	}
}

func TestMLDiagnosticsAPIs_ResponseHelpersAndMultiProject(t *testing.T) {
	got := disabledMLDiagnosticsAPIs([]*serviceusage.GoogleApiServiceusageV1Service{
		nil,
		{Name: "projects/123456/services/" + hypercomputeClusterAPI, State: ""},
		{Name: "projects/123456/services/logging.googleapis.com", State: "DISABLED"},
	}, mlDiagnosticsManagedAPIs)
	if !slices.Equal(got, []string{hypercomputeClusterAPI}) {
		t.Fatalf("got %v, want [%s]", got, hypercomputeClusterAPI)
	}

	env := withMockServiceUsage(t, batchGetHandler(map[string]bool{hypercomputeClusterAPI: true}))
	snap, restore := logging.CaptureForTesting(t)
	defer restore()
	bp := testBP(map[string]cty.Value{"project_id": cty.StringVal("p1")},
		testMod("m1", map[string]cty.Value{mlDiagnosticsSetting: cty.True}),
		testMod("m2", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.True, "project_id": cty.StringVal("p2")}),
		testMod("m3", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.True, "project_id": cty.UnknownVal(cty.String)}),
	)
	if err := testMLDiagnosticsApis(bp, config.NewDict(bp.Vars.Items())); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !slices.Equal(env.initProjects, []string{"p1", "p2"}) || len(env.queried["p1"]) != 1 || len(env.queried["p2"]) != 4 {
		t.Fatalf("unexpected multi-project calls: inits=%v queried=%v", env.initProjects, env.queried)
	}
	_, errOut := snap()
	assertWarn(t, errOut, []string{"--project=p1", "--project=p2"}, nil)
}

func TestMLDiagnosticsAPIs_AirGapAndErrors(t *testing.T) {
	bp := testBP(map[string]cty.Value{"project_id": cty.StringVal("p")}, testMod("m", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.True}))
	inputs := config.NewDict(bp.Vars.Items())

	for _, viaDefault := range []bool{false, true} {
		t.Run("air-gapped", func(t *testing.T) {
			env := withMockServiceUsage(t, batchGetHandler(map[string]bool{hypercomputeClusterAPI: true}))
			if viaDefault {
				shell.SetDefaultAirGapped(true)
			} else {
				t.Setenv(shell.AirGappedEnvVar, "true")
			}
			snap, restore := logging.CaptureForTesting(t)
			defer restore()
			err := testMLDiagnosticsApis(bp, inputs)
			_, errOut := snap()
			if err != nil || len(env.initProjects) != 0 || errOut != "" {
				t.Fatalf("air-gap (default=%v): err=%v inits=%v stderr=%q", viaDefault, err, env.initProjects, errOut)
			}
		})
	}

	httpCases := []struct {
		name string
		code int
		body string
		want []string
	}{
		{"403 generic", 403, `{"error":{"code":403,"message":"denied"}}`, []string{"HTTP 403", "serviceusage.services.get", "serviceusage.services.use"}},
		{"403 USER_PROJECT_DENIED", 403, `{"error":{"code":403,"message":"denied","details":[{"reason":"USER_PROJECT_DENIED"}]}}`, []string{"USER_PROJECT_DENIED", "serviceusage.services.use"}},
		{"403 SERVICE_CONFIG_NOT_FOUND", 403, `{"error":{"code":403,"message":"denied","details":[{"reason":"SERVICE_CONFIG_NOT_FOUND_OR_PERMISSION_DENIED","metadata":{"services":"hypercomputecluster.googleapis.com"}}]}}`, []string{"SERVICE_CONFIG_NOT_FOUND_OR_PERMISSION_DENIED", "hypercomputecluster.googleapis.com"}},
		{"400 not enabled", 400, `{"error":{"code":400,"message":"Service Usage API has not been used"}}`, []string{"HTTP 400"}},
		{"500 transient", 500, `{"error":{"code":500,"message":"boom"}}`, []string{"unable to query Service Usage API"}},
	}
	for _, tc := range httpCases {
		t.Run(tc.name, func(t *testing.T) {
			withMockServiceUsage(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.code)
				_, _ = w.Write([]byte(tc.body))
			})
			snap, restore := logging.CaptureForTesting(t)
			defer restore()
			if err := testMLDiagnosticsApis(bp, inputs); err != nil {
				t.Fatalf("expected nil error, got %v", err)
			}
			_, errOut := snap()
			assertWarn(t, errOut, tc.want, nil)
		})
	}

	t.Run("missing ADC and timeout", func(t *testing.T) {
		origFn, origTimeout := newMLDiagServiceUsage, mlDiagnosticsAPITimeout
		t.Cleanup(func() { newMLDiagServiceUsage, mlDiagnosticsAPITimeout = origFn, origTimeout })
		newMLDiagServiceUsage = func(context.Context, string) (*serviceusage.Service, error) {
			return nil, errors.New("could not find default credentials")
		}
		snap, restore := logging.CaptureForTesting(t)
		_ = testMLDiagnosticsApis(bp, inputs)
		_, errOut := snap()
		restore()
		assertWarn(t, errOut, []string{"unable to initialize Service Usage client", "could not find default credentials"}, nil)

		mlDiagnosticsAPITimeout = 30 * time.Millisecond
		withMockServiceUsage(t, func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
		snap, restore = logging.CaptureForTesting(t)
		_ = testMLDiagnosticsApis(bp, inputs)
		_, errOut = snap()
		restore()
		assertWarn(t, errOut, []string{context.DeadlineExceeded.Error()}, nil)
	})

	if got := safeAPIErrorDetail(&googleapi.Error{Details: []any{map[string]any{"reason": "NO_META"}}}); got != " (NO_META)" {
		t.Fatalf("safeAPIErrorDetail = %q, want \" (NO_META)\"", got)
	}
}

func TestMLDiagnosticsAPIs_Execute(t *testing.T) {
	t.Run("implicit via Execute", func(t *testing.T) {
		withMockServiceUsage(t, batchGetHandler(map[string]bool{hypercomputeClusterAPI: true}))
		bp := testBP(map[string]cty.Value{"project_id": cty.StringVal("imp")}, testMod("gke", map[string]cty.Value{mlDiagnosticsSetting: cty.True}))
		bp.SkipValidator(testProjectExistsName)
		bp.SkipValidator(testApisEnabledName)
		bp.SkipValidator(testModuleNotUsedName)
		bp.SkipValidator(testDeploymentVariableNotUsedName)
		snap, restore := logging.CaptureForTesting(t)
		defer restore()
		if err := Execute(bp); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		_, errOut := snap()
		assertWarn(t, errOut, []string{"--project=imp", "enable_ml_diagnostics: false"}, nil)
	})

	t.Run("explicit, skip, ignore, and bad inputs", func(t *testing.T) {
		env := withMockServiceUsage(t, batchGetHandler(map[string]bool{hypercomputeClusterAPI: true}))
		bp := testBP(map[string]cty.Value{"project_id": cty.StringVal("exp")})
		bp.Validators = []config.Validator{{Validator: testMLDiagnosticsApisName, Inputs: config.Dict{}.With("project_id", cty.StringVal("exp")).With("extra", cty.StringVal("x"))}}
		bp.SkipValidator(testProjectExistsName)
		bp.SkipValidator(testApisEnabledName)
		bp.SkipValidator(testModuleNotUsedName)
		bp.SkipValidator(testDeploymentVariableNotUsedName)
		snap, restore := logging.CaptureForTesting(t)
		_ = Execute(bp)
		_, errOut := snap()
		restore()
		assertWarn(t, errOut, []string{"unexpected input(s) [extra]", "--project=exp", "--skip-validators=test_ml_diagnostics_apis"}, nil)

		badBP := config.Blueprint{Validators: []config.Validator{{Validator: testMLDiagnosticsApisName, Inputs: config.Dict{}.With("project_id", cty.NumberIntVal(123))}}}
		snap, restore = logging.CaptureForTesting(t)
		_ = testMLDiagnosticsApis(badBP, badBP.Validators[0].Inputs)
		_, errOut = snap()
		restore()
		assertWarn(t, errOut, []string{"must be a string"}, nil)

		prevCalls := len(env.initProjects)
		bp.SkipValidator(testMLDiagnosticsApisName)
		_ = Execute(bp)
		bp.ValidationLevel = config.ValidationIgnore
		_ = Execute(bp)
		if len(env.initProjects) != prevCalls {
			t.Fatalf("expected skip/ignore to make no additional calls")
		}
	})
}
