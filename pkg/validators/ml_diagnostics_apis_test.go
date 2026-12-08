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
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zclconf/go-cty/cty"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
	serviceusage "google.golang.org/api/serviceusage/v1"
)

type serviceUsageRequest struct {
	path  string
	names []string
}

type mockServiceUsageEnv struct {
	mu           sync.Mutex
	initProjects []string
	requests     []serviceUsageRequest
}

func (e *mockServiceUsageEnv) recordInit(projectID string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.initProjects = append(e.initProjects, projectID)
}

func (e *mockServiceUsageEnv) recordRequest(r *http.Request) {
	e.mu.Lock()
	defer e.mu.Unlock()
	names := append([]string(nil), r.URL.Query()["names"]...)
	e.requests = append(e.requests, serviceUsageRequest{
		path:  r.URL.Path,
		names: names,
	})
}

func (e *mockServiceUsageEnv) snapshot() ([]string, []serviceUsageRequest) {
	e.mu.Lock()
	defer e.mu.Unlock()
	projs := append([]string(nil), e.initProjects...)
	reqs := append([]serviceUsageRequest(nil), e.requests...)
	return projs, reqs
}

func setupMockServiceUsage(t *testing.T, handler http.HandlerFunc) *mockServiceUsageEnv {
	t.Helper()
	t.Setenv(shell.AirGappedEnvVar, "")
	shell.SetDefaultAirGapped(false)
	t.Cleanup(func() { shell.SetDefaultAirGapped(false) })

	env := &mockServiceUsageEnv{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		env.recordRequest(r)
		handler(w, r)
	}))
	t.Cleanup(ts.Close)

	prev := newServiceUsageService
	t.Cleanup(func() { newServiceUsageService = prev })
	newServiceUsageService = func(ctx context.Context, projectID string) (*serviceusage.Service, error) {
		env.recordInit(projectID)
		return serviceusage.NewService(ctx, option.WithEndpoint(ts.URL), option.WithHTTPClient(ts.Client()))
	}
	return env
}

func batchGetJSONHandler(services []*serviceusage.GoogleApiServiceusageV1Service) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"services": services})
	}
}

func projectAwareBatchGetHandler(disabledAPIs map[string]bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		proj := strings.TrimPrefix(r.URL.Path, "/v1/projects/")
		proj = strings.TrimSuffix(proj, "/services:batchGet")
		reqNames := r.URL.Query()["names"]
		svcs := make([]*serviceusage.GoogleApiServiceusageV1Service, 0, len(reqNames))
		for _, fullName := range reqNames {
			_, api, ok := strings.Cut(fullName, "/services/")
			if !ok {
				api = fullName
			}
			state := "ENABLED"
			if disabledAPIs[api] {
				state = "DISABLED"
			}
			svcs = append(svcs, makeServiceEntry(proj, api, state, true))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"services": svcs})
	}
}

func makeServiceEntry(project, api, state string, withConfig bool) *serviceusage.GoogleApiServiceusageV1Service {
	svc := &serviceusage.GoogleApiServiceusageV1Service{
		Name:  "projects/" + project + "/services/" + api,
		State: state,
	}
	if withConfig {
		svc.Config = &serviceusage.GoogleApiServiceusageV1ServiceConfig{Name: api}
	}
	return svc
}

func expectedServiceNames(project string, apis []string) []string {
	out := make([]string, len(apis))
	for i, api := range apis {
		out[i] = "projects/" + project + "/services/" + api
	}
	return out
}

func assertWarningContains(t *testing.T, errOut string, want ...string) {
	t.Helper()
	if strings.Contains(errOut, "WARNING: WARNING:") {
		t.Errorf("warning output has duplicated prefix:\n%s", errOut)
	}
	for _, substr := range want {
		if !strings.Contains(errOut, substr) {
			t.Errorf("warning output missing %q\nGot: %s", substr, errOut)
		}
	}
}

func assertWarningExcludes(t *testing.T, errOut string, forbidden ...string) {
	t.Helper()
	for _, substr := range forbidden {
		if strings.Contains(errOut, substr) {
			t.Errorf("warning output should not contain %q\nGot: %s", substr, errOut)
		}
	}
}

func assertNoServiceUsageCalls(t *testing.T, env *mockServiceUsageEnv) {
	t.Helper()
	inits, reqs := env.snapshot()
	if len(inits) != 0 || len(reqs) != 0 {
		t.Errorf("expected 0 client inits and 0 HTTP requests, got inits=%v reqs=%v", inits, reqs)
	}
}

func validatorNames(vs []config.Validator) []string {
	out := make([]string, len(vs))
	for i, v := range vs {
		out[i] = v.Validator
	}
	return out
}

func findValidators(vs []config.Validator, name string) []config.Validator {
	var matched []config.Validator
	for _, v := range vs {
		if v.Validator == name {
			matched = append(matched, v)
		}
	}
	return matched
}

func TestDefaultsMLDiagnosticsAttachment(t *testing.T) {
	baseVars := map[string]cty.Value{"project_id": cty.StringVal("test-project")}
	unsupportedFn := config.MustParseExpression(`concat(["a"], ["b"])`).AsValue()
	compoundExpr := config.MustParseExpression("var.a && var.b").AsValue()
	managedRef := config.GlobalRef(mlDiagnosticsSetting).AsValue()
	daemonRef := config.GlobalRef(mlDiagnosticsDaemonSetting).AsValue()

	cases := []struct {
		name           string
		bp             config.Blueprint
		wantAttached   bool
		wantProjectInp bool
	}{
		{
			name:         "absent setting leaves defaults unchanged",
			bp:           testBP(baseVars, testMod("m1", map[string]cty.Value{})),
			wantAttached: false,
		},
		{
			name:         "daemon false literal",
			bp:           testBP(baseVars, testMod("m1", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.False})),
			wantAttached: false,
		},
		{
			name:         "managed false literal",
			bp:           testBP(baseVars, testMod("m1", map[string]cty.Value{mlDiagnosticsSetting: cty.False})),
			wantAttached: false,
		},
		{
			name: "managed var ref false",
			bp: testBP(
				map[string]cty.Value{"project_id": cty.StringVal("test-project"), mlDiagnosticsSetting: cty.False},
				testMod("m1", map[string]cty.Value{mlDiagnosticsSetting: managedRef}),
			),
			wantAttached: false,
		},
		{
			name: "managed var ref true",
			bp: testBP(
				map[string]cty.Value{"project_id": cty.StringVal("test-project"), mlDiagnosticsSetting: cty.True},
				testMod("m1", map[string]cty.Value{mlDiagnosticsSetting: managedRef}),
			),
			wantAttached:   true,
			wantProjectInp: true,
		},
		{
			name:           "managed literal true",
			bp:             testBP(baseVars, testMod("m1", map[string]cty.Value{mlDiagnosticsSetting: cty.True})),
			wantAttached:   true,
			wantProjectInp: true,
		},
		{
			name:           "managed string true coerced",
			bp:             testBP(baseVars, testMod("m1", map[string]cty.Value{mlDiagnosticsSetting: cty.StringVal("true")})),
			wantAttached:   true,
			wantProjectInp: true,
		},
		{
			name:         "managed string false coerced",
			bp:           testBP(baseVars, testMod("m1", map[string]cty.Value{mlDiagnosticsSetting: cty.StringVal("false")})),
			wantAttached: false,
		},
		{
			name: "managed module project_id without top-level vars.project_id",
			bp: testBP(
				nil,
				testMod("m1", map[string]cty.Value{
					mlDiagnosticsSetting: cty.True,
					"project_id":         cty.StringVal("mod-project"),
				}),
			),
			wantAttached:   true,
			wantProjectInp: false,
		},
		{
			name:         "managed enabled without top-level or module project_id",
			bp:           testBP(nil, testMod("m1", map[string]cty.Value{mlDiagnosticsSetting: cty.True})),
			wantAttached: false,
		},
		{
			name: "both managed and daemon enabled attaches single validator",
			bp: testBP(
				baseVars,
				testMod("m1", map[string]cty.Value{
					mlDiagnosticsSetting:       cty.True,
					mlDiagnosticsDaemonSetting: cty.True,
				}),
			),
			wantAttached:   true,
			wantProjectInp: true,
		},
		{
			name: "daemon var ref false",
			bp: testBP(
				map[string]cty.Value{"project_id": cty.StringVal("test-project"), mlDiagnosticsDaemonSetting: cty.False},
				testMod("m1", map[string]cty.Value{mlDiagnosticsDaemonSetting: daemonRef}),
			),
			wantAttached: false,
		},
		{
			name: "daemon var ref true",
			bp: testBP(
				map[string]cty.Value{"project_id": cty.StringVal("test-project"), mlDiagnosticsDaemonSetting: cty.True},
				testMod("m1", map[string]cty.Value{mlDiagnosticsDaemonSetting: daemonRef}),
			),
			wantAttached:   true,
			wantProjectInp: true,
		},
		{
			name:           "daemon literal true",
			bp:             testBP(baseVars, testMod("m1", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.True})),
			wantAttached:   true,
			wantProjectInp: true,
		},
		{
			name:           "daemon string true coerced",
			bp:             testBP(baseVars, testMod("m1", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.StringVal("true")})),
			wantAttached:   true,
			wantProjectInp: true,
		},
		{
			name:         "daemon string false coerced",
			bp:           testBP(baseVars, testMod("m1", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.StringVal("false")})),
			wantAttached: false,
		},
		{
			name:         "uppercase TRUE string fails open",
			bp:           testBP(baseVars, testMod("m1", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.StringVal("TRUE")})),
			wantAttached: false,
		},
		{
			name:           "numeric string 1 coerced like Terraform",
			bp:             testBP(baseVars, testMod("m1", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.StringVal("1")})),
			wantAttached:   true,
			wantProjectInp: true,
		},
		{
			name:         "numeric string 0 coerced to false",
			bp:           testBP(baseVars, testMod("m1", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.StringVal("0")})),
			wantAttached: false,
		},
		{
			name:         "non-bool string yes fails open",
			bp:           testBP(baseVars, testMod("m1", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.StringVal("yes")})),
			wantAttached: false,
		},
		{
			name:         "number fails open",
			bp:           testBP(baseVars, testMod("m1", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.NumberIntVal(1)})),
			wantAttached: false,
		},
		{
			name: "compound HCL true",
			bp: testBP(
				map[string]cty.Value{"project_id": cty.StringVal("test-project"), "a": cty.True, "b": cty.True},
				testMod("m1", map[string]cty.Value{mlDiagnosticsDaemonSetting: compoundExpr}),
			),
			wantAttached:   true,
			wantProjectInp: true,
		},
		{
			name: "compound HCL false",
			bp: testBP(
				map[string]cty.Value{"project_id": cty.StringVal("test-project"), "a": cty.True, "b": cty.False},
				testMod("m1", map[string]cty.Value{mlDiagnosticsDaemonSetting: compoundExpr}),
			),
			wantAttached: false,
		},
		{
			name: "unrelated unsupported HCL var falls back to direct global ref",
			bp: testBP(
				map[string]cty.Value{
					"project_id":               cty.StringVal("test-project"),
					"other":                    unsupportedFn,
					mlDiagnosticsDaemonSetting: cty.True,
				},
				testMod("m1", map[string]cty.Value{mlDiagnosticsDaemonSetting: daemonRef}),
			),
			wantAttached:   true,
			wantProjectInp: true,
		},
		{
			name:         "unsupported HCL function directly on setting fails open",
			bp:           testBP(baseVars, testMod("m1", map[string]cty.Value{mlDiagnosticsDaemonSetting: unsupportedFn})),
			wantAttached: false,
		},
		{
			name:         "module output ref fails open",
			bp:           testBP(baseVars, testMod("m1", map[string]cty.Value{mlDiagnosticsDaemonSetting: config.ModuleRef("other", "enabled").AsValue()})),
			wantAttached: false,
		},
		{
			name:         "unknown bool fails open",
			bp:           testBP(baseVars, testMod("m1", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.UnknownVal(cty.Bool)})),
			wantAttached: false,
		},
		{
			name:         "null bool fails open",
			bp:           testBP(baseVars, testMod("m1", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.NullVal(cty.Bool)})),
			wantAttached: false,
		},
		{
			name:         "dynamic null fails open",
			bp:           testBP(baseVars, testMod("m1", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.NullVal(cty.DynamicPseudoType)})),
			wantAttached: false,
		},
		{
			name:           "marked true unmarks safely",
			bp:             testBP(baseVars, testMod("m1", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.True.Mark("sensitive")})),
			wantAttached:   true,
			wantProjectInp: true,
		},
		{
			name:         "marked unknown and null fail open without panic",
			bp:           testBP(baseVars, testMod("m1", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.UnknownVal(cty.Bool).Mark("m")}), testMod("m2", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.NullVal(cty.Bool).Mark("m")})),
			wantAttached: false,
		},
		{
			name: "daemon module project_id without top-level vars.project_id",
			bp: testBP(
				nil,
				testMod("m1", map[string]cty.Value{
					mlDiagnosticsDaemonSetting: cty.True,
					"project_id":               cty.StringVal("mod-project"),
				}),
			),
			wantAttached:   true,
			wantProjectInp: false,
		},
		{
			name:         "daemon enabled without top-level or module project_id",
			bp:           testBP(nil, testMod("m1", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.True})),
			wantAttached: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := defaults(tc.bp)
			matched := findValidators(got, testMLDiagnosticsApisName)
			wantCount := 0
			if tc.wantAttached {
				wantCount = 1
			}
			if len(matched) != wantCount {
				t.Fatalf("defaults() matched %d %q validator(s), want %d (validators=%v)", len(matched), testMLDiagnosticsApisName, wantCount, validatorNames(got))
			}
			if wantCount == 0 {
				return
			}
			if gotHas := matched[0].Inputs.Has("project_id"); gotHas != tc.wantProjectInp {
				t.Errorf("validator Inputs.Has(project_id)=%v, want %v", gotHas, tc.wantProjectInp)
			}
		})
	}
}

func TestDefaultsMLDiagnosticsOrdering(t *testing.T) {
	bp := testBP(
		map[string]cty.Value{
			"project_id": cty.StringVal("test-project"),
			"region":     cty.StringVal("us-central1"),
		},
		testMod("m1", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.True}),
	)
	got := validatorNames(defaults(bp))
	want := []string{
		testModuleNotUsedName,
		testDeploymentVariableNotUsedName,
		testProjectExistsName,
		testApisEnabledName,
		testMLDiagnosticsApisName,
		testRegionExistsName,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("defaults() order = %v, want %v", got, want)
	}
}

func TestMLDiagnosticsAPIs_DaemonDisabledNoCalls(t *testing.T) {
	env := setupMockServiceUsage(t, func(w http.ResponseWriter, _ *http.Request) {
		t.Error("unexpected HTTP call when ML Diagnostics settings are disabled")
		w.WriteHeader(http.StatusInternalServerError)
	})
	snapshot, restore := logging.CaptureForTesting(t)
	defer restore()

	bp := testBP(
		map[string]cty.Value{"project_id": cty.StringVal("test-project")},
		testMod("m1", map[string]cty.Value{
			mlDiagnosticsSetting:       cty.False,
			mlDiagnosticsDaemonSetting: cty.False,
		}),
	)
	inputs := config.Dict{}.With("project_id", cty.StringVal("test-project"))

	if err := testMLDiagnosticsApis(bp, inputs); err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}
	assertNoServiceUsageCalls(t, env)
	if _, errOut := snapshot(); errOut != "" {
		t.Errorf("expected no warnings, got %q", errOut)
	}
}

func TestMLDiagnosticsAPIs_AllEnabled(t *testing.T) {
	env := setupMockServiceUsage(t, projectAwareBatchGetHandler(nil))
	snapshot, restore := logging.CaptureForTesting(t)
	defer restore()

	bp := testBP(
		map[string]cty.Value{"project_id": cty.StringVal("test-project")},
		testMod("m1", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.True}),
	)
	inputs := config.Dict{}.With("project_id", cty.StringVal("test-project"))

	if err := testMLDiagnosticsApis(bp, inputs); err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}
	inits, reqs := env.snapshot()
	if !reflect.DeepEqual(inits, []string{"test-project"}) || len(reqs) != 1 {
		t.Fatalf("expected init [test-project] and 1 BatchGet request, got inits=%v reqs=%d", inits, len(reqs))
	}
	wantNames := expectedServiceNames("test-project", mlDiagnosticsDaemonAPIs)
	if !reflect.DeepEqual(reqs[0].names, wantNames) {
		t.Errorf("BatchGet names = %v, want %v", reqs[0].names, wantNames)
	}
	if _, errOut := snapshot(); errOut != "" {
		t.Errorf("expected no warnings when all APIs enabled, got %q", errOut)
	}
}

func TestMLDiagnosticsAPIs_ManagedOnly(t *testing.T) {
	bp := testBP(
		map[string]cty.Value{"project_id": cty.StringVal("proj-a")},
		testMod("m1", map[string]cty.Value{
			mlDiagnosticsSetting:       cty.True,
			mlDiagnosticsDaemonSetting: cty.False,
		}),
	)
	inputs := config.Dict{}.With("project_id", cty.StringVal("proj-a"))
	wantNames := expectedServiceNames("proj-a", mlDiagnosticsManagedAPIs)

	t.Run("enabled produces no warning and checks only hypercomputecluster", func(t *testing.T) {
		env := setupMockServiceUsage(t, projectAwareBatchGetHandler(map[string]bool{
			"logging.googleapis.com":    true,
			"monitoring.googleapis.com": true,
		}))
		snapshot, restore := logging.CaptureForTesting(t)
		defer restore()

		if err := testMLDiagnosticsApis(bp, inputs); err != nil {
			t.Fatalf("expected nil error, got %v", err)
		}
		_, reqs := env.snapshot()
		if len(reqs) != 1 || !reflect.DeepEqual(reqs[0].names, wantNames) {
			t.Fatalf("expected 1 BatchGet for %v, got %v", wantNames, reqs)
		}
		if _, errOut := snapshot(); errOut != "" {
			t.Errorf("expected no warnings when hypercomputecluster is enabled, got %q", errOut)
		}
	})

	t.Run("disabled warns with managed subject and opt-out", func(t *testing.T) {
		env := setupMockServiceUsage(t, projectAwareBatchGetHandler(map[string]bool{
			hypercomputeClusterAPI:      true,
			"logging.googleapis.com":    true,
			"monitoring.googleapis.com": true,
		}))
		snapshot, restore := logging.CaptureForTesting(t)
		defer restore()

		if err := testMLDiagnosticsApis(bp, inputs); err != nil {
			t.Fatalf("expected nil error, got %v", err)
		}
		_, reqs := env.snapshot()
		if len(reqs) != 1 || !reflect.DeepEqual(reqs[0].names, wantNames) {
			t.Fatalf("expected 1 BatchGet for %v, got %v", wantNames, reqs)
		}
		_, errOut := snapshot()
		assertWarningContains(
			t, errOut,
			"WARNING:",
			"required API(s) for Google Cloud ML Diagnostics are not enabled",
			"gcloud services enable hypercomputecluster.googleapis.com --project=proj-a",
			"To disable ML Diagnostics instead, set enable_ml_diagnostics: false in your blueprint.",
		)
		assertWarningExcludes(
			t, errOut,
			"the Google Cloud ML Diagnostics daemon",
			"enable_ml_diagnostics_daemon: false",
			"logging.googleapis.com",
			"monitoring.googleapis.com",
		)
	})
}

func TestMLDiagnosticsAPIs_BothModesEnabled(t *testing.T) {
	singleModBP := testBP(
		map[string]cty.Value{"project_id": cty.StringVal("proj-a")},
		testMod("m1", map[string]cty.Value{
			mlDiagnosticsSetting:       cty.True,
			mlDiagnosticsDaemonSetting: cty.True,
		}),
	)
	mergedModBP := testBP(
		map[string]cty.Value{"project_id": cty.StringVal("proj-a")},
		testMod("m1", map[string]cty.Value{mlDiagnosticsSetting: cty.True}),
		testMod("m2", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.True}),
	)
	reverseMergedModBP := testBP(
		map[string]cty.Value{"project_id": cty.StringVal("proj-a")},
		testMod("m1", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.True}),
		testMod("m2", map[string]cty.Value{mlDiagnosticsSetting: cty.True, mlDiagnosticsDaemonSetting: cty.False}),
	)
	inputs := config.Dict{}.With("project_id", cty.StringVal("proj-a"))
	wantNames := expectedServiceNames("proj-a", mlDiagnosticsDaemonAPIs)

	cases := []struct {
		name        string
		bp          config.Blueprint
		disabled    map[string]bool
		wantSubject string
		wantCmd     string
		wantHint    string
		forbidden   []string
	}{
		{
			name:        "single module hypercomputecluster disabled mentions both opt-outs",
			bp:          singleModBP,
			disabled:    map[string]bool{hypercomputeClusterAPI: true},
			wantSubject: "required API(s) for Google Cloud ML Diagnostics are not enabled",
			wantCmd:     "gcloud services enable hypercomputecluster.googleapis.com --project=proj-a",
			wantHint:    "To disable ML Diagnostics instead, set enable_ml_diagnostics_daemon: false and enable_ml_diagnostics: false in your blueprint.",
			forbidden: []string{
				"the Google Cloud ML Diagnostics daemon",
				"logging.googleapis.com",
				"monitoring.googleapis.com",
			},
		},
		{
			name:        "merged modules hypercomputecluster and logging disabled mentions both opt-outs",
			bp:          mergedModBP,
			disabled:    map[string]bool{hypercomputeClusterAPI: true, "logging.googleapis.com": true},
			wantSubject: "required API(s) for Google Cloud ML Diagnostics are not enabled",
			wantCmd:     "gcloud services enable hypercomputecluster.googleapis.com logging.googleapis.com --project=proj-a",
			wantHint:    "To disable ML Diagnostics instead, set enable_ml_diagnostics_daemon: false and enable_ml_diagnostics: false in your blueprint.",
			forbidden: []string{
				"the Google Cloud ML Diagnostics daemon",
				"monitoring.googleapis.com",
			},
		},
		{
			name:        "reverse merged modules daemon then managed with hypercomputecluster disabled mentions both opt-outs",
			bp:          reverseMergedModBP,
			disabled:    map[string]bool{hypercomputeClusterAPI: true},
			wantSubject: "required API(s) for Google Cloud ML Diagnostics are not enabled",
			wantCmd:     "gcloud services enable hypercomputecluster.googleapis.com --project=proj-a",
			wantHint:    "To disable ML Diagnostics instead, set enable_ml_diagnostics_daemon: false and enable_ml_diagnostics: false in your blueprint.",
			forbidden: []string{
				"the Google Cloud ML Diagnostics daemon",
				"logging.googleapis.com",
				"monitoring.googleapis.com",
			},
		},
		{
			name:        "single module only logging disabled uses daemon subject and opt-out",
			bp:          singleModBP,
			disabled:    map[string]bool{"logging.googleapis.com": true},
			wantSubject: "required API(s) for the Google Cloud ML Diagnostics daemon are not enabled",
			wantCmd:     "gcloud services enable logging.googleapis.com --project=proj-a",
			wantHint:    "To disable the daemon instead, set enable_ml_diagnostics_daemon: false in your blueprint.",
			forbidden: []string{
				"enable_ml_diagnostics: false",
				hypercomputeClusterAPI,
				"monitoring.googleapis.com",
			},
		},
		{
			name:        "merged modules only logging and monitoring disabled uses daemon subject and opt-out",
			bp:          mergedModBP,
			disabled:    map[string]bool{"logging.googleapis.com": true, "monitoring.googleapis.com": true},
			wantSubject: "required API(s) for the Google Cloud ML Diagnostics daemon are not enabled",
			wantCmd:     "gcloud services enable logging.googleapis.com monitoring.googleapis.com --project=proj-a",
			wantHint:    "To disable the daemon instead, set enable_ml_diagnostics_daemon: false in your blueprint.",
			forbidden: []string{
				"enable_ml_diagnostics: false",
				hypercomputeClusterAPI,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := setupMockServiceUsage(t, projectAwareBatchGetHandler(tc.disabled))
			snapshot, restore := logging.CaptureForTesting(t)
			defer restore()

			if err := testMLDiagnosticsApis(tc.bp, inputs); err != nil {
				t.Fatalf("expected nil error, got %v", err)
			}
			_, reqs := env.snapshot()
			if len(reqs) != 1 || !reflect.DeepEqual(reqs[0].names, wantNames) {
				t.Fatalf("expected 1 BatchGet for %v, got %v", wantNames, reqs)
			}
			_, errOut := snapshot()
			assertWarningContains(
				t, errOut,
				"WARNING:",
				tc.wantSubject,
				tc.wantCmd,
				tc.wantHint,
			)
			assertWarningExcludes(t, errOut, tc.forbidden...)
		})
	}
}

func TestMLDiagnosticsAPIs_DisabledWarningsAndOrder(t *testing.T) {
	cases := []struct {
		name         string
		services     []*serviceusage.GoogleApiServiceusageV1Service
		wantCmd      string
		notInWarning []string
	}{
		{
			name: "single disabled hypercomputecluster API",
			services: []*serviceusage.GoogleApiServiceusageV1Service{
				makeServiceEntry("proj-a", hypercomputeClusterAPI, "DISABLED", true),
				makeServiceEntry("proj-a", "logging.googleapis.com", "ENABLED", true),
				makeServiceEntry("proj-a", "monitoring.googleapis.com", "ENABLED", true),
			},
			wantCmd:      "gcloud services enable hypercomputecluster.googleapis.com --project=proj-a",
			notInWarning: []string{"logging.googleapis.com", "monitoring.googleapis.com", "enable_ml_diagnostics: false"},
		},
		{
			name: "multiple disabled returned out of order uses deterministic order",
			services: []*serviceusage.GoogleApiServiceusageV1Service{
				makeServiceEntry("proj-a", "monitoring.googleapis.com", "DISABLED", true),
				makeServiceEntry("proj-a", "logging.googleapis.com", "ENABLED", true),
				makeServiceEntry("proj-a", hypercomputeClusterAPI, "DISABLED", true),
			},
			wantCmd:      "gcloud services enable hypercomputecluster.googleapis.com monitoring.googleapis.com --project=proj-a",
			notInWarning: []string{"logging.googleapis.com", "enable_ml_diagnostics: false"},
		},
		{
			name: "nil Config fallback with numeric project number and STATE_UNSPECIFIED",
			services: []*serviceusage.GoogleApiServiceusageV1Service{
				makeServiceEntry("123456789", hypercomputeClusterAPI, "STATE_UNSPECIFIED", false),
				makeServiceEntry("123456789", "logging.googleapis.com", "ENABLED", false),
				makeServiceEntry("123456789", "monitoring.googleapis.com", "ENABLED", false),
			},
			wantCmd:      "gcloud services enable hypercomputecluster.googleapis.com --project=proj-a",
			notInWarning: []string{"logging.googleapis.com", "monitoring.googleapis.com"},
		},
		{
			name: "empty state proto3 omitted STATE_UNSPECIFIED treated as disabled",
			services: []*serviceusage.GoogleApiServiceusageV1Service{
				makeServiceEntry("proj-a", hypercomputeClusterAPI, "", true),
				makeServiceEntry("proj-a", "logging.googleapis.com", "ENABLED", true),
				makeServiceEntry("proj-a", "monitoring.googleapis.com", "ENABLED", true),
			},
			wantCmd:      "gcloud services enable hypercomputecluster.googleapis.com --project=proj-a",
			notInWarning: []string{"logging.googleapis.com", "monitoring.googleapis.com"},
		},
		{
			name: "partial BatchGet response warns only for returned disabled APIs",
			services: []*serviceusage.GoogleApiServiceusageV1Service{
				makeServiceEntry("proj-a", "logging.googleapis.com", "DISABLED", true),
				makeServiceEntry("proj-a", "monitoring.googleapis.com", "ENABLED", true),
			},
			wantCmd:      "gcloud services enable logging.googleapis.com --project=proj-a",
			notInWarning: []string{hypercomputeClusterAPI, "monitoring.googleapis.com"},
		},
		{
			name: "nil service entry in response is ignored safely",
			services: []*serviceusage.GoogleApiServiceusageV1Service{
				nil,
				makeServiceEntry("proj-a", hypercomputeClusterAPI, "DISABLED", true),
				makeServiceEntry("proj-a", "logging.googleapis.com", "ENABLED", true),
			},
			wantCmd:      "gcloud services enable hypercomputecluster.googleapis.com --project=proj-a",
			notInWarning: []string{"logging.googleapis.com", "monitoring.googleapis.com"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setupMockServiceUsage(t, batchGetJSONHandler(tc.services))
			snapshot, restore := logging.CaptureForTesting(t)
			defer restore()

			bp := testBP(
				map[string]cty.Value{"project_id": cty.StringVal("proj-a")},
				testMod("m1", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.True}),
			)
			inputs := config.Dict{}.With("project_id", cty.StringVal("proj-a"))

			if err := testMLDiagnosticsApis(bp, inputs); err != nil {
				t.Fatalf("expected non-blocking nil error, got %v", err)
			}
			_, errOut := snapshot()
			assertWarningContains(
				t, errOut,
				"WARNING:",
				"required API(s) for the Google Cloud ML Diagnostics daemon are not enabled",
				tc.wantCmd,
				"To disable the daemon instead, set enable_ml_diagnostics_daemon: false in your blueprint.",
				"Deployment will continue",
			)
			assertWarningExcludes(t, errOut, tc.notInWarning...)
		})
	}
}

func TestMLDiagnosticsAPIs_EmptyResponseAndServiceHelpers(t *testing.T) {
	setupMockServiceUsage(t, batchGetJSONHandler([]*serviceusage.GoogleApiServiceusageV1Service{}))
	snapshot, restore := logging.CaptureForTesting(t)
	defer restore()

	bp := testBP(
		map[string]cty.Value{"project_id": cty.StringVal("proj-a")},
		testMod("m1", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.True}),
	)
	inputs := config.Dict{}.With("project_id", cty.StringVal("proj-a"))
	if err := testMLDiagnosticsApis(bp, inputs); err != nil {
		t.Fatalf("expected nil error on empty services slice, got %v", err)
	}
	if _, errOut := snapshot(); errOut != "" {
		t.Errorf("expected no warnings for empty services response, got %q", errOut)
	}

	if got := serviceAPIName(nil); got != "" {
		t.Errorf("serviceAPIName(nil) = %q, want empty", got)
	}
	if got := serviceAPIName(&serviceusage.GoogleApiServiceusageV1Service{Name: "custom.googleapis.com"}); got != "custom.googleapis.com" {
		t.Errorf("serviceAPIName(raw) = %q, want custom.googleapis.com", got)
	}
	disabled := disabledMLDiagnosticsAPIs([]*serviceusage.GoogleApiServiceusageV1Service{
		nil,
		{Name: "projects/123/services/monitoring.googleapis.com", State: ""},
	}, mlDiagnosticsDaemonAPIs)
	if !reflect.DeepEqual(disabled, []string{"monitoring.googleapis.com"}) {
		t.Errorf("disabledMLDiagnosticsAPIs() = %v, want [monitoring.googleapis.com]", disabled)
	}

	managedDisabled := disabledMLDiagnosticsAPIs([]*serviceusage.GoogleApiServiceusageV1Service{
		makeServiceEntry("proj-a", hypercomputeClusterAPI, "ENABLED", true),
		makeServiceEntry("proj-a", "logging.googleapis.com", "DISABLED", true),
		makeServiceEntry("proj-a", "monitoring.googleapis.com", "DISABLED", true),
	}, mlDiagnosticsManagedAPIs)
	if len(managedDisabled) != 0 {
		t.Errorf("disabledMLDiagnosticsAPIs(managed) = %v, want empty", managedDisabled)
	}
}

func TestMLDiagnosticsAPIs_AirGappedModeSkips(t *testing.T) {
	runCheck := func(t *testing.T) {
		t.Helper()
		bp := testBP(
			map[string]cty.Value{"project_id": cty.StringVal("proj-a")},
			testMod("m1", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.True}),
		)
		inputs := config.Dict{}.With("project_id", cty.StringVal("proj-a"))
		if err := testMLDiagnosticsApis(bp, inputs); err != nil {
			t.Fatalf("expected nil error in air-gapped mode, got %v", err)
		}
	}

	t.Run("env var true", func(t *testing.T) {
		env := setupMockServiceUsage(t, func(w http.ResponseWriter, _ *http.Request) {
			t.Error("unexpected HTTP call in air-gapped mode")
		})
		t.Setenv(shell.AirGappedEnvVar, "true")
		snapshot, restore := logging.CaptureForTesting(t)
		defer restore()

		runCheck(t)
		assertNoServiceUsageCalls(t, env)
		if _, errOut := snapshot(); errOut != "" {
			t.Errorf("expected 0 warnings in air-gapped mode, got %q", errOut)
		}
	})

	t.Run("process default true", func(t *testing.T) {
		env := setupMockServiceUsage(t, func(w http.ResponseWriter, _ *http.Request) {
			t.Error("unexpected HTTP call in air-gapped mode")
		})
		shell.SetDefaultAirGapped(true)
		snapshot, restore := logging.CaptureForTesting(t)
		defer restore()

		runCheck(t)
		assertNoServiceUsageCalls(t, env)
		if _, errOut := snapshot(); errOut != "" {
			t.Errorf("expected 0 warnings in air-gapped mode, got %q", errOut)
		}
	})
}

func TestMLDiagnosticsAPIs_NonBlockingHTTPErrors(t *testing.T) {
	httpErrorHandler := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}
	}

	cases := []struct {
		name       string
		status     int
		body       string
		wantSubstr []string
	}{
		{
			name:       "generic 403",
			status:     http.StatusForbidden,
			body:       `{"error":{"code":403,"message":"Caller does not have permission"}}`,
			wantSubstr: []string{"WARNING:", "HTTP 403", "Service Usage API", "serviceusage.services.get", "serviceusage.services.use", "proj-a"},
		},
		{
			name:       "403 SERVICE_CONFIG_NOT_FOUND_OR_PERMISSION_DENIED with metadata",
			status:     http.StatusForbidden,
			body:       `{"error":{"code":403,"message":"Permission denied","details":[{"reason":"SERVICE_CONFIG_NOT_FOUND_OR_PERMISSION_DENIED","metadata":{"services":"hypercomputecluster.googleapis.com"}}]}}`,
			wantSubstr: []string{"WARNING:", "HTTP 403", hypercomputeClusterAPI, "serviceusage.services.get", "proj-a"},
		},
		{
			name:       "403 SERVICE_CONFIG_NOT_FOUND_OR_PERMISSION_DENIED without metadata",
			status:     http.StatusForbidden,
			body:       `{"error":{"code":403,"message":"Permission denied","details":[{"reason":"SERVICE_CONFIG_NOT_FOUND_OR_PERMISSION_DENIED"}]}}`,
			wantSubstr: []string{"WARNING:", "HTTP 403", "serviceusage.services.get", "proj-a"},
		},
		{
			name:       "403 SERVICE_DISABLED",
			status:     http.StatusForbidden,
			body:       `{"error":{"code":403,"message":"Service Usage API has not been used in project","details":[{"reason":"SERVICE_DISABLED"}]}}`,
			wantSubstr: []string{"WARNING:", "HTTP 403", "Service Usage API is disabled", "proj-a"},
		},
		{
			name:       "403 USER_PROJECT_DENIED",
			status:     http.StatusForbidden,
			body:       `{"error":{"code":403,"message":"User project denied","details":[{"reason":"USER_PROJECT_DENIED"}]}}`,
			wantSubstr: []string{"WARNING:", "HTTP 403", "serviceusage.services.use", "roles/serviceusage.serviceUsageConsumer", "quota project", "proj-a"},
		},
		{
			name:       "400 API not enabled",
			status:     http.StatusBadRequest,
			body:       `{"error":{"code":400,"message":"Service Usage API is not enabled for project proj-a"}}`,
			wantSubstr: []string{"WARNING:", "HTTP 400", "Service Usage API", "serviceusage.services.get", "serviceusage.services.use", "proj-a"},
		},
		{
			name:       "400 API not been used",
			status:     http.StatusBadRequest,
			body:       `{"error":{"code":400,"message":"Service Usage API has not been used in project proj-a"}}`,
			wantSubstr: []string{"WARNING:", "HTTP 400", "Service Usage API", "serviceusage.services.get", "serviceusage.services.use", "proj-a"},
		},
		{
			name:       "500 transient error",
			status:     http.StatusInternalServerError,
			body:       `{"error":{"code":500,"message":"Internal error encountered"}}`,
			wantSubstr: []string{"WARNING:", "Skipping ML Diagnostics API check", "proj-a"},
		},
	}

	bp := testBP(
		map[string]cty.Value{"project_id": cty.StringVal("proj-a")},
		testMod("m1", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.True}),
	)
	inputs := config.Dict{}.With("project_id", cty.StringVal("proj-a"))

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setupMockServiceUsage(t, httpErrorHandler(tc.status, tc.body))
			snapshot, restore := logging.CaptureForTesting(t)
			defer restore()

			if err := testMLDiagnosticsApis(bp, inputs); err != nil {
				t.Fatalf("expected nil error on %s, got %v", tc.name, err)
			}
			_, errOut := snapshot()
			assertWarningContains(t, errOut, tc.wantSubstr...)
		})
	}
}

func TestMLDiagnosticsAPIs_NonBlockingClientAndTimeoutErrors(t *testing.T) {
	bp := testBP(
		map[string]cty.Value{"project_id": cty.StringVal("proj-a")},
		testMod("m1", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.True}),
	)
	inputs := config.Dict{}.With("project_id", cty.StringVal("proj-a"))

	t.Run("client init error missing ADC", func(t *testing.T) {
		t.Setenv(shell.AirGappedEnvVar, "")
		shell.SetDefaultAirGapped(false)
		t.Cleanup(func() { shell.SetDefaultAirGapped(false) })
		prev := newServiceUsageService
		t.Cleanup(func() { newServiceUsageService = prev })
		newServiceUsageService = func(_ context.Context, _ string) (*serviceusage.Service, error) {
			return nil, errors.New("google: could not find default credentials")
		}
		snapshot, restore := logging.CaptureForTesting(t)
		defer restore()

		if err := testMLDiagnosticsApis(bp, inputs); err != nil {
			t.Fatalf("expected nil error on missing ADC, got %v", err)
		}
		_, errOut := snapshot()
		assertWarningContains(t, errOut, "WARNING:", "unable to initialize Service Usage client", "could not find default credentials", "proj-a")
	})

	t.Run("request timeout is non-blocking", func(t *testing.T) {
		prevTimeout := mlDiagnosticsAPITimeout
		mlDiagnosticsAPITimeout = 50 * time.Millisecond
		t.Cleanup(func() { mlDiagnosticsAPITimeout = prevTimeout })

		setupMockServiceUsage(t, func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
			w.WriteHeader(http.StatusGatewayTimeout)
		})
		snapshot, restore := logging.CaptureForTesting(t)
		defer restore()

		if err := testMLDiagnosticsApis(bp, inputs); err != nil {
			t.Fatalf("expected nil error on timeout, got %v", err)
		}
		_, errOut := snapshot()
		assertWarningContains(t, errOut, "WARNING:", context.DeadlineExceeded.Error(), "proj-a")
	})
}

func TestMLDiagnosticsAPIs_MultiProjectMixedModesAndUnknownProject(t *testing.T) {
	t.Run("deduplicates projects and checks per-mode API sets in deterministic order", func(t *testing.T) {
		env := setupMockServiceUsage(t, projectAwareBatchGetHandler(nil))

		bp := testBP(
			map[string]cty.Value{"project_id": cty.StringVal("proj-managed")},
			testMod("m1", map[string]cty.Value{mlDiagnosticsSetting: cty.True}),
			testMod("m2", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.True, "project_id": cty.StringVal("proj-daemon")}),
			testMod("m3", map[string]cty.Value{mlDiagnosticsSetting: cty.True, "project_id": cty.StringVal("proj-merged")}),
			testMod("m4", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.True, "project_id": cty.StringVal("proj-merged")}),
			testMod("m5", map[string]cty.Value{mlDiagnosticsSetting: cty.True, "project_id": cty.StringVal("proj-managed")}),
			testMod("m6", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.False, "project_id": cty.StringVal("proj-ignored")}),
			testMod("m7", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.True, "project_id": config.ModuleRef("other", "project_id").AsValue()}),
		)
		inputs := config.Dict{}.With("project_id", cty.StringVal("proj-managed"))

		if err := testMLDiagnosticsApis(bp, inputs); err != nil {
			t.Fatalf("expected nil error, got %v", err)
		}
		inits, reqs := env.snapshot()
		wantProjs := []string{"proj-managed", "proj-daemon", "proj-merged"}
		if !reflect.DeepEqual(inits, wantProjs) {
			t.Errorf("initProjects = %v, want %v", inits, wantProjs)
		}
		wantReqs := []serviceUsageRequest{
			{path: "/v1/projects/proj-managed/services:batchGet", names: expectedServiceNames("proj-managed", mlDiagnosticsManagedAPIs)},
			{path: "/v1/projects/proj-daemon/services:batchGet", names: expectedServiceNames("proj-daemon", mlDiagnosticsDaemonAPIs)},
			{path: "/v1/projects/proj-merged/services:batchGet", names: expectedServiceNames("proj-merged", mlDiagnosticsDaemonAPIs)},
		}
		if !reflect.DeepEqual(reqs, wantReqs) {
			t.Errorf("requests = %+v\nwant %+v", reqs, wantReqs)
		}
	})

	t.Run("unknown or empty project makes zero calls", func(t *testing.T) {
		env := setupMockServiceUsage(t, func(w http.ResponseWriter, _ *http.Request) {
			t.Error("unexpected HTTP call for unknown/empty project")
		})
		bp := testBP(
			map[string]cty.Value{"project_id": cty.UnknownVal(cty.String)},
			testMod("m1", map[string]cty.Value{mlDiagnosticsSetting: cty.True}),
			testMod("m2", map[string]cty.Value{mlDiagnosticsDaemonSetting: cty.True, "project_id": cty.StringVal("   ")}),
		)
		if err := testMLDiagnosticsApis(bp, config.Dict{}); err != nil {
			t.Fatalf("expected nil error, got %v", err)
		}
		assertNoServiceUsageCalls(t, env)
	})
}

func TestMLDiagnosticsAPIs_ExecuteImplicit(t *testing.T) {
	cases := []struct {
		name        string
		projectID   string
		settingKey  string
		wantAPIs    []string
		wantSubject string
		wantHint    string
		forbidden   []string
	}{
		{
			name:        "managed mode implicit via defaults",
			projectID:   "implicit-managed-proj",
			settingKey:  mlDiagnosticsSetting,
			wantAPIs:    mlDiagnosticsManagedAPIs,
			wantSubject: "required API(s) for Google Cloud ML Diagnostics are not enabled",
			wantHint:    "To disable ML Diagnostics instead, set enable_ml_diagnostics: false in your blueprint.",
			forbidden:   []string{"the Google Cloud ML Diagnostics daemon", "enable_ml_diagnostics_daemon: false"},
		},
		{
			name:        "daemon mode implicit via defaults",
			projectID:   "implicit-daemon-proj",
			settingKey:  mlDiagnosticsDaemonSetting,
			wantAPIs:    mlDiagnosticsDaemonAPIs,
			wantSubject: "required API(s) for the Google Cloud ML Diagnostics daemon are not enabled",
			wantHint:    "To disable the daemon instead, set enable_ml_diagnostics_daemon: false in your blueprint.",
			forbidden:   []string{"enable_ml_diagnostics: false"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := setupMockServiceUsage(t, projectAwareBatchGetHandler(map[string]bool{
				hypercomputeClusterAPI: true,
			}))
			snapshot, restore := logging.CaptureForTesting(t)
			defer restore()

			bp := config.Blueprint{
				Vars: config.Dict{}.With("project_id", cty.StringVal(tc.projectID)),
				Groups: []config.Group{{Modules: []config.Module{
					testMod("m1", map[string]cty.Value{
						"project_id":  config.GlobalRef("project_id").AsValue(),
						tc.settingKey: cty.True,
					}),
				}}},
			}
			bp.SkipValidator(testProjectExistsName)
			bp.SkipValidator(testApisEnabledName)

			if err := Execute(bp); err != nil {
				t.Fatalf("Execute() returned error: %v", err)
			}
			inits, reqs := env.snapshot()
			if !reflect.DeepEqual(inits, []string{tc.projectID}) {
				t.Errorf("initProjects = %v, want [%s]", inits, tc.projectID)
			}
			wantNames := expectedServiceNames(tc.projectID, tc.wantAPIs)
			if len(reqs) != 1 || reqs[0].path != "/v1/projects/"+tc.projectID+"/services:batchGet" || !reflect.DeepEqual(reqs[0].names, wantNames) {
				t.Fatalf("unexpected requests: %+v, want names %v", reqs, wantNames)
			}
			_, errOut := snapshot()
			assertWarningContains(
				t, errOut,
				"WARNING:",
				tc.wantSubject,
				"gcloud services enable hypercomputecluster.googleapis.com --project="+tc.projectID,
				tc.wantHint,
			)
			assertWarningExcludes(t, errOut, tc.forbidden...)
		})
	}
}

func TestMLDiagnosticsAPIs_ExecuteExplicit(t *testing.T) {
	disabledHandler := projectAwareBatchGetHandler(map[string]bool{
		hypercomputeClusterAPI: true,
	})

	t.Run("explicit validator via Execute checks all 3 APIs with skip hint", func(t *testing.T) {
		env := setupMockServiceUsage(t, disabledHandler)
		snapshot, restore := logging.CaptureForTesting(t)
		defer restore()

		bp := config.Blueprint{
			Validators: []config.Validator{{
				Validator: testMLDiagnosticsApisName,
				Inputs:    config.Dict{}.With("project_id", cty.StringVal("explicit-proj")),
			}},
		}
		if err := Execute(bp); err != nil {
			t.Fatalf("Execute() returned error: %v", err)
		}
		inits, reqs := env.snapshot()
		wantNames := expectedServiceNames("explicit-proj", mlDiagnosticsDaemonAPIs)
		if !reflect.DeepEqual(inits, []string{"explicit-proj"}) || len(reqs) != 1 || reqs[0].path != "/v1/projects/explicit-proj/services:batchGet" || !reflect.DeepEqual(reqs[0].names, wantNames) {
			t.Fatalf("unexpected calls: inits=%v reqs=%+v", inits, reqs)
		}
		_, errOut := snapshot()
		assertWarningContains(
			t, errOut,
			"WARNING:",
			"required API(s) for Google Cloud ML Diagnostics are not enabled",
			"gcloud services enable hypercomputecluster.googleapis.com --project=explicit-proj",
			"To skip this check, pass --skip-validators=test_ml_diagnostics_apis.",
		)
		assertWarningExcludes(
			t, errOut,
			"the Google Cloud ML Diagnostics daemon",
			"enable_ml_diagnostics_daemon: false",
			"enable_ml_diagnostics: false",
		)
	})

	t.Run("explicit validator without inputs falls back to vars.project_id", func(t *testing.T) {
		env := setupMockServiceUsage(t, disabledHandler)
		snapshot, restore := logging.CaptureForTesting(t)
		defer restore()

		bp := config.Blueprint{
			Vars: config.Dict{}.With("project_id", cty.StringVal("fallback-proj")),
			Groups: []config.Group{{Modules: []config.Module{
				testMod("m1", map[string]cty.Value{"project_id": config.GlobalRef("project_id").AsValue()}),
			}}},
			Validators: []config.Validator{{Validator: testMLDiagnosticsApisName}},
		}
		bp.SkipValidator(testProjectExistsName)
		bp.SkipValidator(testApisEnabledName)

		if err := Execute(bp); err != nil {
			t.Fatalf("Execute() returned error: %v", err)
		}
		inits, reqs := env.snapshot()
		wantNames := expectedServiceNames("fallback-proj", mlDiagnosticsDaemonAPIs)
		if !reflect.DeepEqual(inits, []string{"fallback-proj"}) || len(reqs) != 1 || reqs[0].path != "/v1/projects/fallback-proj/services:batchGet" || !reflect.DeepEqual(reqs[0].names, wantNames) {
			t.Fatalf("unexpected calls: inits=%v reqs=%+v", inits, reqs)
		}
		_, errOut := snapshot()
		assertWarningContains(
			t, errOut,
			"WARNING:",
			"gcloud services enable hypercomputecluster.googleapis.com --project=fallback-proj",
			"To skip this check, pass --skip-validators=test_ml_diagnostics_apis.",
		)
	})
}

func TestMLDiagnosticsAPIs_ExplicitMisconfiguredInputs(t *testing.T) {
	cases := []struct {
		name       string
		bp         config.Blueprint
		wantCalls  int
		wantSubstr []string
	}{
		{
			name: "unexpected input key with valid project_id warns and still checks",
			bp: config.Blueprint{
				Validators: []config.Validator{{
					Validator: testMLDiagnosticsApisName,
					Inputs: config.NewDict(map[string]cty.Value{
						"project_id": cty.StringVal("explicit-proj"),
						"extra_key":  cty.StringVal("ignored"),
					}),
				}},
			},
			wantCalls:  1,
			wantSubstr: []string{"WARNING:", "unexpected input(s)", "extra_key"},
		},
		{
			name: "unexpected input key without project_id warns and skips API call",
			bp: config.Blueprint{
				Validators: []config.Validator{{
					Validator: testMLDiagnosticsApisName,
					Inputs:    config.Dict{}.With("proj", cty.StringVal("typo-proj")),
				}},
			},
			wantCalls:  0,
			wantSubstr: []string{"WARNING:", "unexpected input(s)", "proj", "could not resolve a non-empty \"project_id\""},
		},
		{
			name: "non-string project_id warns and skips API call",
			bp: config.Blueprint{
				Validators: []config.Validator{{
					Validator: testMLDiagnosticsApisName,
					Inputs:    config.Dict{}.With("project_id", cty.NumberIntVal(123)),
				}},
			},
			wantCalls:  0,
			wantSubstr: []string{"WARNING:", "must be a string, got number"},
		},
		{
			name: "missing project_id and missing vars.project_id warns and skips API call",
			bp: config.Blueprint{
				Validators: []config.Validator{{Validator: testMLDiagnosticsApisName}},
			},
			wantCalls:  0,
			wantSubstr: []string{"WARNING:", "could not resolve a non-empty \"project_id\""},
		},
		{
			name: "explicit empty project_id warns and skips API call",
			bp: config.Blueprint{
				Vars: config.Dict{}.With("project_id", cty.StringVal("ignored-fallback")),
				Groups: []config.Group{{Modules: []config.Module{
					testMod("m1", map[string]cty.Value{"project_id": config.GlobalRef("project_id").AsValue()}),
				}}},
				Validators: []config.Validator{{
					Validator: testMLDiagnosticsApisName,
					Inputs:    config.Dict{}.With("project_id", cty.StringVal("   ")),
				}},
			},
			wantCalls:  0,
			wantSubstr: []string{"WARNING:", "could not resolve a non-empty \"project_id\""},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := setupMockServiceUsage(t, projectAwareBatchGetHandler(nil))
			snapshot, restore := logging.CaptureForTesting(t)
			defer restore()

			tc.bp.SkipValidator(testProjectExistsName)
			tc.bp.SkipValidator(testApisEnabledName)
			if err := Execute(tc.bp); err != nil {
				t.Fatalf("Execute() returned error: %v", err)
			}
			inits, reqs := env.snapshot()
			if len(inits) != tc.wantCalls || len(reqs) != tc.wantCalls {
				t.Errorf("got inits=%d reqs=%d, want %d", len(inits), len(reqs), tc.wantCalls)
			}
			_, errOut := snapshot()
			assertWarningContains(t, errOut, tc.wantSubstr...)
		})
	}
}

func TestMLDiagnosticsAPIs_ExecuteSkipAndIgnore(t *testing.T) {
	t.Run("skip-validators suppresses implicit check", func(t *testing.T) {
		env := setupMockServiceUsage(t, func(w http.ResponseWriter, _ *http.Request) {
			t.Error("unexpected HTTP call when validator is skipped")
		})
		bp := testBP(nil, testMod("m1", map[string]cty.Value{
			mlDiagnosticsDaemonSetting: cty.True,
			"project_id":               cty.StringVal("mod-proj"),
		}))
		bp.SkipValidator(testMLDiagnosticsApisName)

		if err := Execute(bp); err != nil {
			t.Fatalf("Execute() returned error: %v", err)
		}
		assertNoServiceUsageCalls(t, env)
	})

	t.Run("ValidationIgnore suppresses check", func(t *testing.T) {
		env := setupMockServiceUsage(t, func(w http.ResponseWriter, _ *http.Request) {
			t.Error("unexpected HTTP call under ValidationIgnore")
		})
		bp := testBP(nil, testMod("m1", map[string]cty.Value{
			mlDiagnosticsSetting: cty.True,
			"project_id":         cty.StringVal("mod-proj"),
		}))
		bp.ValidationLevel = config.ValidationIgnore

		if err := Execute(bp); err != nil {
			t.Fatalf("Execute() returned error: %v", err)
		}
		assertNoServiceUsageCalls(t, env)
	})
}

func TestIsSoftWarningAPIError(t *testing.T) {
	var typedNil *googleapi.Error
	cases := []struct {
		name     string
		err      error
		wantCode int
		wantSoft bool
	}{
		{name: "403 forbidden", err: &googleapi.Error{Code: 403, Message: "denied"}, wantCode: 403, wantSoft: true},
		{name: "400 not enabled", err: &googleapi.Error{Code: 400, Message: "API is Not Enabled"}, wantCode: 400, wantSoft: true},
		{name: "400 not been used", err: &googleapi.Error{Code: 400, Message: "API has not been used"}, wantCode: 400, wantSoft: true},
		{name: "400 invalid value is hard error", err: &googleapi.Error{Code: 400, Message: "invalid machine type"}, wantCode: 0, wantSoft: false},
		{name: "500 server error", err: &googleapi.Error{Code: 500, Message: "internal"}, wantCode: 0, wantSoft: false},
		{name: "typed nil googleapi error", err: typedNil, wantCode: 0, wantSoft: false},
		{name: "non-googleapi error", err: errors.New("boom"), wantCode: 0, wantSoft: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, soft := isSoftWarningAPIError(tc.err)
			if code != tc.wantCode || soft != tc.wantSoft {
				t.Errorf("isSoftWarningAPIError() = (%d, %v), want (%d, %v)", code, soft, tc.wantCode, tc.wantSoft)
			}
		})
	}
}

func TestGetErrorReason_MissingMetadataSafe(t *testing.T) {
	cases := []struct {
		name       string
		details    []any
		wantReason string
	}{
		{
			name:       "missing metadata key",
			details:    []any{map[string]any{"reason": "SERVICE_DISABLED"}},
			wantReason: "SERVICE_DISABLED",
		},
		{
			name:       "non-map metadata value",
			details:    []any{map[string]any{"reason": "USER_PROJECT_DENIED", "metadata": "not-a-map"}},
			wantReason: "USER_PROJECT_DENIED",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reason, meta := getErrorReason(googleapi.Error{Details: tc.details})
			if reason != tc.wantReason {
				t.Errorf("reason = %q, want %q", reason, tc.wantReason)
			}
			if meta != nil {
				t.Errorf("meta = %v, want nil", meta)
			}
		})
	}
}
