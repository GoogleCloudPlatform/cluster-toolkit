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

package gke

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator/internal/k8stest"
	"hpc-toolkit/pkg/shell"

	"google.golang.org/api/option"
)

type fakeResourcePolicyDescriber struct {
	fn func(ctx context.Context, projectID, region, policyName string) ([]byte, error)
}

func (f fakeResourcePolicyDescriber) DescribeResourcePolicy(ctx context.Context, projectID, region, policyName string) ([]byte, error) {
	return f.fn(ctx, projectID, region, policyName)
}

func newTestPolicyHTTPServer(t *testing.T, status int, body string, calls *atomic.Int32, gotPath *string) (*defaultGCEResourcePolicyDescriber, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls != nil {
			calls.Add(1)
		}
		if gotPath != nil {
			*gotPath = r.URL.EscapedPath()
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("GOOGLE_API_USE_CLIENT_CERTIFICATE", "false")
	t.Setenv("GOOGLE_API_USE_MTLS_ENDPOINT", "")
	t.Setenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN", "")
	cfgDir := t.TempDir()
	return &defaultGCEResourcePolicyDescriber{
		googleRESTClient: googleRESTClient{
			getenv:          func(string) string { return "" },
			gcloudConfigDir: func() string { return cfgDir },
			extraOpts:       []option.ClientOption{option.WithEndpoint(srv.URL), option.WithHTTPClient(srv.Client()), option.WithoutAuthentication()},
			retrySleep:      func(context.Context, time.Duration) error { return nil },
		},
	}, srv
}

func newPolicyDescriberWithEnv(env map[string]string, cfgDir string, client *http.Client) *defaultGCEResourcePolicyDescriber {
	return &defaultGCEResourcePolicyDescriber{
		googleRESTClient: googleRESTClient{
			getenv:          func(k string) string { return env[k] },
			gcloudConfigDir: func() string { return cfgDir },
			extraOpts:       []option.ClientOption{option.WithHTTPClient(client), option.WithoutAuthentication()},
		},
	}
}

func TestDescribeResourcePolicy_InProcessOutcomes(t *testing.T) {
	var calls atomic.Int32
	var gotPath string
	d, _ := newTestPolicyHTTPServer(t, http.StatusOK, `{"name":"tpu7x-ds","workloadPolicy":{"type":"HIGH_THROUGHPUT","acceleratorTopology":"8x8x8","acceleratorTopologyMode":"PROVISION_ONLY"}}`, &calls, &gotPath)
	mockExec := k8stest.NewMockExecutor(nil)
	orc := newTestGKEOrchestrator(mockExec)
	orc.resourcePolicyDescriber = d

	pol1, err := orc.describeResourcePolicyCached("projects/my-proj/regions/us-central1/resourcePolicies/tpu7x-ds/", "us-central1-a", "my-proj")
	if err != nil {
		t.Fatalf("200 OK err = %v", err)
	}
	pol2, err2 := orc.describeResourcePolicyCached("tpu7x-ds", "us-central1-b", "my-proj")
	if err2 != nil || pol1 == nil || pol1 != pol2 || pol1.AcceleratorTopologyMode != "PROVISION_ONLY" {
		t.Fatalf("200 OK cache: got (%+v, %+v, %v)", pol1, pol2, err2)
	}
	if want := "/compute/v1/projects/my-proj/regions/us-central1/resourcePolicies/tpu7x-ds"; gotPath != want || calls.Load() != 1 {
		t.Errorf("path=%q want=%q calls=%d", gotPath, want, calls.Load())
	}
	if len(mockExec.Calls) != 0 {
		t.Errorf("unexpected gcloud calls: %v", mockExec.Calls)
	}
}

func TestDescribeResourcePolicy_ParseNonWorkloadAndMalformedJSON(t *testing.T) {
	t.Run("absent workloadPolicy yields cached zero-value fields", func(t *testing.T) {
		var calls atomic.Int32
		d, _ := newTestPolicyHTTPServer(t, http.StatusOK, `{"name":"gp","region":"us-central1","groupPlacementPolicy":{"collocation":"COLLOCATED"}}`, &calls, nil)
		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
		orc.resourcePolicyDescriber = d

		pol, err := orc.describeResourcePolicyCached("gp", "us-central1-a", "my-proj")
		if err != nil || pol == nil || pol.Name != "gp" || pol.Type != "" || pol.AcceleratorTopology != "" || pol.AcceleratorTopologyMode != "" {
			t.Fatalf("got (%+v, %v), want zero-value workload fields", pol, err)
		}
		if _, err := orc.describeResourcePolicyCached("gp", "us-central1-a", "my-proj"); err != nil || calls.Load() != 1 {
			t.Fatalf("expected cached second lookup: err=%v calls=%d", err, calls.Load())
		}
	})

	t.Run("malformed JSON returns parse error without caching", func(t *testing.T) {
		d, _ := newTestPolicyHTTPServer(t, http.StatusOK, `{invalid-json`, nil, nil)
		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
		orc.resourcePolicyDescriber = d

		pol, err := orc.describeResourcePolicyCached("bad", "us-central1-a", "my-proj")
		if pol != nil || err == nil || !strings.Contains(err.Error(), "failed to parse resource policy json") {
			t.Fatalf("got (%+v, %v), want parse error", pol, err)
		}
		if len(orc.resourcePolicyCache) != 0 {
			t.Errorf("malformed JSON poisoned cache: %v", orc.resourcePolicyCache)
		}
	})
}

func TestDescribeResourcePolicy_NotFoundNegativeCache(t *testing.T) {
	var calls404 atomic.Int32
	d404, _ := newTestPolicyHTTPServer(t, http.StatusNotFound, `{"error":{"message":"not found"}}`, &calls404, nil)
	mockExec := k8stest.NewMockExecutor(nil)
	orc := newTestGKEOrchestrator(mockExec)
	orc.resourcePolicyDescriber = d404
	for range 2 {
		if pol, err := orc.describeResourcePolicyCached("missing-pol", "us-central1-a", "my-proj"); err != nil || pol != nil {
			t.Fatalf("404: got (%+v, %v), want (nil, nil)", pol, err)
		}
	}
	if calls404.Load() != 1 || len(mockExec.Calls) != 0 {
		t.Errorf("404: http=%d gcloud=%v, want 1 and empty", calls404.Load(), mockExec.Calls)
	}
}

func TestDescribeResourcePolicy_InvalidAndTransientUncached(t *testing.T) {
	d503, _ := newTestPolicyHTTPServer(t, http.StatusServiceUnavailable, `{"error":{"message":"busy"}}`, nil, nil)
	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	orc.resourcePolicyDescriber = d503
	for _, in := range [][3]string{
		{"", "us-central1-a", "p"}, {".", "us-central1-a", "p"}, {"..", "us-central1-a", "p"}, {"/", "us-central1-a", "p"},
		{"projects/p/regions/r/resourcePolicies/..", "us-central1-a", "p"},
		{"pol", "", "p"}, {"pol", "us-central1-a", ""},
	} {
		if pol, err := orc.describeResourcePolicyCached(in[0], in[1], in[2]); err == nil || pol != nil || !strings.Contains(err.Error(), "must all be non-empty") {
			t.Fatalf("%v: got (%+v, %v), want non-empty validation error", in, pol, err)
		}
	}
	if _, err := orc.describeResourcePolicyCached("pol", "us-central1", "p"); !isGKEAPIStatus(err, http.StatusServiceUnavailable) {
		t.Fatalf("503 err = %v, want HTTP 503 status error", err)
	}
	orc.resourcePolicyDescriber = fakeResourcePolicyDescriber{
		fn: func(context.Context, string, string, string) ([]byte, error) { return nil, context.DeadlineExceeded },
	}
	if _, err := orc.describeResourcePolicyCached("pol", "us-central1", "p"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout err = %v, want DeadlineExceeded", err)
	}
	if len(orc.resourcePolicyCache) != 0 {
		t.Errorf("invalid/transient errors poisoned cache: %v", orc.resourcePolicyCache)
	}
}

func TestDescribeResourcePolicy_AuthFallbackMatrix(t *testing.T) {
	metaHost := `Failed to retrieve http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token Status: 404 Response: "No service account scopes specified."`
	metaIP := `Failed to retrieve http://169.254.169.254/computeMetadata/v1/instance/service-accounts/default/token Status: 404`
	meta403 := `Failed to retrieve http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token Status: 403 Forbidden: Permission denied`
	noAcct := `You do not currently have an active account selected.`
	missingBin := shell.CommandResult{ExitCode: -1, Err: errors.New("executable file not found")}
	cmd := "gcloud compute resource-policies describe pol --region=us-central1 --project=my-proj --format=json"

	for _, tc := range []struct {
		name       string
		httpStatus int
		gcloudRes  shell.CommandResult
		wantMode   string
		wantErrIs  error
		wantErrSub string
		wantCached bool
	}{
		{"403 succeeds via gcloud", http.StatusForbidden, shell.CommandResult{ExitCode: 0, Stdout: `{"name":"pol","workloadPolicy":{"acceleratorTopologyMode":"PROVISION_ONLY"}}`}, "PROVISION_ONLY", nil, "", true},
		{"403 + missing gcloud -> cached 403 preserving HTTP 403", http.StatusForbidden, missingBin, "", ErrResourcePolicyPermissionDenied, "HTTP 403", true},
		{"403 + metadata host 404 -> cached 403 preserving HTTP 403", http.StatusForbidden, shell.CommandResult{ExitCode: 1, Stderr: metaHost}, "", ErrResourcePolicyPermissionDenied, "HTTP 403", true},
		{"403 + metadata IP 404 -> cached 403 preserving HTTP 403", http.StatusForbidden, shell.CommandResult{ExitCode: 1, Stderr: metaIP}, "", ErrResourcePolicyPermissionDenied, "HTTP 403", true},
		{"403 + metadata 403 -> cached 403 preserving Compute API HTTP 403", http.StatusForbidden, shell.CommandResult{ExitCode: 1, Stderr: meta403}, "", ErrResourcePolicyPermissionDenied, "HTTP 403: auth", true},
		{"403 + no active account -> cached 403 preserving HTTP 403", http.StatusForbidden, shell.CommandResult{ExitCode: 1, Stderr: noAcct}, "", ErrResourcePolicyPermissionDenied, "HTTP 403", true},
		{"403 + timeout -> uncached DeadlineExceeded", http.StatusForbidden, shell.CommandResult{ExitCode: 124, Err: context.DeadlineExceeded}, "", context.DeadlineExceeded, "", false},
		{"401 + missing gcloud -> preserves HTTP 401", http.StatusUnauthorized, missingBin, "", nil, "HTTP 401", false},
		{"401 + metadata host 404 -> uncached auth error preserving HTTP 401", http.StatusUnauthorized, shell.CommandResult{ExitCode: 1, Stderr: metaHost}, "", nil, "HTTP 401: auth (and gcloud fallback failed:", false},
		{"401 + metadata IP 404 -> uncached auth error", http.StatusUnauthorized, shell.CommandResult{ExitCode: 1, Stderr: metaIP}, "", nil, "failed to authenticate", false},
		{"401 + metadata 403 -> uncached auth error preserving HTTP 401", http.StatusUnauthorized, shell.CommandResult{ExitCode: 1, Stderr: meta403}, "", nil, "HTTP 401: auth (and gcloud fallback failed:", false},
		{"401 + no active account -> uncached auth error preserving HTTP 401", http.StatusUnauthorized, shell.CommandResult{ExitCode: 1, Stderr: noAcct}, "", nil, "HTTP 401: auth (and gcloud fallback failed:", false},
		{"401 + gcloud 403 -> cached permission denied", http.StatusUnauthorized, shell.CommandResult{ExitCode: 1, Stderr: "Required 'compute.resourcePolicies.get' permission"}, "", ErrResourcePolicyPermissionDenied, "compute.resourcePolicies.get", true},
		{"401 + gcloud 500 -> uncached generic remediation error", http.StatusUnauthorized, shell.CommandResult{ExitCode: 1, Stderr: "HTTPError 500: internal error"}, "", nil, "gcloud compute resource-policies describe failed", false},
		{"403 + signal-killed gcloud -> does not treat as missing binary", http.StatusForbidden, shell.CommandResult{ExitCode: -1, Err: &exec.ExitError{}}, "", nil, "failed to execute gcloud", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, _ := newTestPolicyHTTPServer(t, tc.httpStatus, `{"error":{"message":"auth"}}`, nil, nil)
			orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(map[string][]shell.CommandResult{cmd: {tc.gcloudRes}}))
			orc.resourcePolicyDescriber = d

			pol, err := orc.describeResourcePolicyCached("pol", "us-central1-a", "my-proj")
			assertPolicyAuthOutcome(t, tc.httpStatus, pol, err, tc.wantMode, tc.wantErrIs, tc.wantErrSub)
			if _, cached := orc.resourcePolicyCache["pol"]; cached != tc.wantCached {
				t.Errorf("cached = %v, want %v", cached, tc.wantCached)
			}
		})
	}

	t.Run("gcloud 404 populates negative cache", func(t *testing.T) {
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			cmd: {{ExitCode: 1, Stderr: "ERROR: (gcloud.compute.resource-policies.describe) Could not fetch resource: - The resource 'pol' was not found"}},
		})
		orc := newTestGKEOrchestrator(mockExec)
		for range 2 {
			if pol, err := orc.describeResourcePolicyCached("pol", "us-central1-a", "my-proj"); err != nil || pol != nil {
				t.Fatalf("got (%+v, %v), want (nil, nil)", pol, err)
			}
		}
		if len(mockExec.Calls) != 1 {
			t.Errorf("gcloud calls = %d, want 1 (negative cached)", len(mockExec.Calls))
		}
	})

	t.Run("bare bypass + missing gcloud returns raw HandleExecError", func(t *testing.T) {
		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(map[string][]shell.CommandResult{cmd: {missingBin}}))
		_, err := orc.describeResourcePolicyCached("pol", "us-central1-a", "my-proj")
		if err == nil || !strings.Contains(err.Error(), "failed to execute gcloud") || strings.Contains(err.Error(), "and gcloud fallback is unavailable") {
			t.Fatalf("err = %v, want raw HandleExecError without empty fallback cause", err)
		}
	})
}

func assertPolicyAuthOutcome(t *testing.T, status int, pol *GCEWorkloadPolicy, err error, wantMode string, wantErrIs error, wantErrSub string) {
	t.Helper()
	if (err != nil) != (wantErrIs != nil || wantErrSub != "") {
		t.Fatalf("err = %v, wantErrIs=%v wantErrSub=%q", err, wantErrIs, wantErrSub)
	}
	if wantErrIs != nil && !errors.Is(err, wantErrIs) {
		t.Fatalf("err = %v, want errors.Is %v", err, wantErrIs)
	}
	if wantErrSub != "" && !strings.Contains(err.Error(), wantErrSub) {
		t.Fatalf("err = %v, want substring %q", err, wantErrSub)
	}
	if wantErrIs != ErrResourcePolicyPermissionDenied && errors.Is(err, ErrResourcePolicyPermissionDenied) {
		t.Fatalf("status %d must not map to ErrResourcePolicyPermissionDenied: %v", status, err)
	}
	if wantMode != "" && (pol == nil || pol.AcceleratorTopologyMode != wantMode) {
		t.Fatalf("pol = %+v, want mode %q", pol, wantMode)
	}
}

func writeGCloudDefaultConfig(t *testing.T, cfgDir, content string) {
	t.Helper()
	cfgSub := filepath.Join(cfgDir, "configurations")
	if err := os.MkdirAll(cfgSub, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(cfgSub, "config_default"), []byte(content), 0644); err != nil {
		t.Fatalf("write config_default: %v", err)
	}
}

func TestDescribeResourcePolicy_ServiceIsolation(t *testing.T) {
	var gotPath string
	_, srv := newTestPolicyHTTPServer(t, http.StatusOK, `{"name":"p1"}`, nil, &gotPath)
	cfgDir := t.TempDir()
	writeGCloudDefaultConfig(t, cfgDir, "[api_endpoint_overrides]\ncontainer = https://container.example/\n")

	d := newPolicyDescriberWithEnv(map[string]string{"CLOUDSDK_API_ENDPOINT_OVERRIDES_COMPUTE": srv.URL + "/compute/v1/"}, cfgDir, srv.Client())
	if _, err := d.DescribeResourcePolicy(context.Background(), "proj", "us-central1", "p1"); err != nil || gotPath != "/compute/v1/projects/proj/regions/us-central1/resourcePolicies/p1" {
		t.Fatalf("override err=%v path=%q", err, gotPath)
	}

	writeGCloudDefaultConfig(t, cfgDir, "[api_endpoint_overrides]\ncompute = https://compute.example/compute/v1/\n")
	if _, err := d.DescribeResourcePolicy(context.Background(), "proj", "us-central1", "p1"); err != errGKEAPIFallbackToGCloud {
		t.Fatalf("want exact errGKEAPIFallbackToGCloud on compute INI override, got %v", err)
	}
}

func TestDescribeResourcePolicy_UniverseAndBypassOverrides(t *testing.T) {
	t.Setenv("GOOGLE_API_USE_CLIENT_CERTIFICATE", "false")
	t.Setenv("GOOGLE_API_USE_MTLS_ENDPOINT", "")
	t.Setenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN", "")

	var gotHost, gotUniversePath string
	rt := &http.Client{Transport: k8stest.RoundTripFunc(func(r *http.Request) (*http.Response, error) {
		gotHost = r.URL.Host
		gotUniversePath = r.URL.EscapedPath()
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Header: make(http.Header)}, nil
	})}
	ud := newPolicyDescriberWithEnv(map[string]string{"CLOUDSDK_CORE_UNIVERSE_DOMAIN": "my-universe.example"}, t.TempDir(), rt)
	wantPath := "/compute/v1/projects/proj/regions/us-central1/resourcePolicies/p1"
	if _, err := ud.DescribeResourcePolicy(context.Background(), "proj", "us-central1", "p1"); err != nil || gotHost != "compute.my-universe.example" || gotUniversePath != wantPath {
		t.Fatalf("universe err=%v host=%q path=%q", err, gotHost, gotUniversePath)
	}

	failClient := &http.Client{Transport: k8stest.RoundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Errorf("in-process Compute API must be bypassed")
		return nil, errors.New("unexpected HTTP call")
	})}
	for _, tc := range []struct {
		name string
		env  map[string]string
	}{
		{"impersonation", map[string]string{"CLOUDSDK_AUTH_IMPERSONATE_SERVICE_ACCOUNT": "sa@example"}},
		{"non-v1 compute track", map[string]string{"CLOUDSDK_API_ENDPOINT_OVERRIDES_COMPUTE": "https://compute.example/compute/beta/"}},
	} {
		d := newPolicyDescriberWithEnv(tc.env, t.TempDir(), failClient)
		if _, err := d.DescribeResourcePolicy(context.Background(), "proj", "us-central1", "p1"); err != errGKEAPIFallbackToGCloud {
			t.Fatalf("%s: want exact errGKEAPIFallbackToGCloud, got %v", tc.name, err)
		}
	}
}

func assertDedupPoolOutcome(t *testing.T, got bool, err error, apiCalls int32, gcloudCalls, wantGCloud int, want bool, wantErrSub, warnLogs string, wantWarns int) {
	t.Helper()
	wantErr := wantErrSub != ""
	if (err != nil) != wantErr || got != want || apiCalls != 1 || gcloudCalls != wantGCloud {
		t.Fatalf("got (%v, %v) api=%d gcloud=%d, want (%v, err=%v) api=1 gcloud=%d", got, err, apiCalls, gcloudCalls, want, wantErr, wantGCloud)
	}
	if wantErr && (!strings.Contains(err.Error(), wantErrSub) || errors.Is(err, ErrResourcePolicyPermissionDenied)) {
		t.Errorf("err = %v, want substring %q and not ErrResourcePolicyPermissionDenied", err, wantErrSub)
	}
	if warns := strings.Count(warnLogs, "Permission denied querying resource policy"); warns != wantWarns {
		t.Errorf("warns = %d, want %d; log=%q", warns, wantWarns, warnLogs)
	}
	if wantWarns > 0 && (!strings.Contains(warnLogs, "HTTP 403") || !strings.Contains(warnLogs, "--queue")) {
		t.Errorf("expected HTTP 403 cause and --queue hint in warning log; got %q", warnLogs)
	}
}

func TestCheckNodePoolsDynamicSlicing_Deduplicates141Pools(t *testing.T) {
	pools := make([]gkeJobNodePool, 141)
	for i := range pools {
		pools[i] = gkeJobNodePool{
			Name:            fmt.Sprintf("tpu7x-pool-%03d", i),
			Config:          gkeNodePoolConfig{MachineType: "tpu7x-standard-4t"},
			PlacementPolicy: &gkePlacementPolicy{PolicyName: "projects/12345/regions/us-central1/resourcePolicies/shared-ds-policy"},
		}
	}
	cmd := "gcloud compute resource-policies describe shared-ds-policy --region=us-central1 --project=my-proj --format=json"
	meta404 := shell.CommandResult{ExitCode: 1, Stderr: `Failed to retrieve http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token Status: 404 Response: "No service account scopes specified."`}

	for _, tc := range []struct {
		name       string
		apiFn      func(context.Context, string, string, string) ([]byte, error)
		gcloudRes  []shell.CommandResult
		loc, proj  string
		want       bool
		wantErrSub string
		wantWarns  int
	}{
		{"404 single call", func(context.Context, string, string, string) ([]byte, error) {
			return nil, &gkeAPIStatusError{StatusCode: http.StatusNotFound}
		}, nil, "us-central1-a", "my-proj", false, "", 0},
		{"200 PROVISION_ONLY via clusterDesc location fallback", func(_ context.Context, proj, reg, _ string) ([]byte, error) {
			if proj != "my-proj" || reg != "us-central1" {
				return nil, fmt.Errorf("bad proj/reg: %s/%s", proj, reg)
			}
			return []byte(`{"name":"shared-ds-policy","workloadPolicy":{"acceleratorTopologyMode":"PROVISION_ONLY"}}`), nil
		}, nil, "", "", true, "", 0},
		{"403 + metadata 404 warns once", func(context.Context, string, string, string) ([]byte, error) {
			return nil, errors.Join(errGKEAPIFallbackToGCloud, &gkeAPIStatusError{StatusCode: http.StatusForbidden})
		}, []shell.CommandResult{meta404}, "us-central1-a", "my-proj", false, "", 1},
		{"unauth metadata 404 fails fast on pool 1", func(context.Context, string, string, string) ([]byte, error) {
			return nil, errGKEAPIFallbackToGCloud
		}, []shell.CommandResult{meta404}, "us-central1-a", "my-proj", false, "failed to authenticate", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{cmd: tc.gcloudRes})
			orc := newTestGKEOrchestrator(mockExec)
			orc.projectID = "my-proj"
			orc.clusterDesc.Locations = []string{"us-central1-a"}
			orc.clusterDesc.NodePools = pools
			orc.resourcePolicyDescriber = fakeResourcePolicyDescriber{fn: func(ctx context.Context, p, r, n string) ([]byte, error) {
				calls.Add(1)
				return tc.apiFn(ctx, p, r, n)
			}}
			snap, restore := logging.CaptureForTesting(t)
			defer restore()
			got, err := orc.checkNodePoolsDynamicSlicing("tpu7x-standard-4t", "2x2x2", tc.loc, tc.proj)
			restore()
			_, warnLogs := snap()
			assertDedupPoolOutcome(t, got, err, calls.Load(), len(mockExec.Calls), len(tc.gcloudRes), tc.want, tc.wantErrSub, warnLogs, tc.wantWarns)
		})
	}
}
