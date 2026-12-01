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
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"hpc-toolkit/pkg/logging"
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
		getenv:          func(string) string { return "" },
		gcloudConfigDir: func() string { return cfgDir },
		extraOpts:       []option.ClientOption{option.WithEndpoint(srv.URL), option.WithHTTPClient(srv.Client()), option.WithoutAuthentication()},
		retrySleep:      func(context.Context, time.Duration) error { return nil },
	}, srv
}

func TestNormalizeAPIEndpoint(t *testing.T) {
	t.Parallel()
	for _, tc := range [][3]string{
		{"https://compute.googleapis.com/compute/v1/", "/compute/v1", "https://compute.googleapis.com"},
		{"https://compute.mtls.googleapis.com/compute/v1/", "/compute/v1", "https://compute.mtls.googleapis.com"},
		{"https://compute-override.example.com/", "/compute/v1", "https://compute-override.example.com"},
		{"https://proxy.example/p/compute/v1/", "/compute/v1", "https://proxy.example/p"},
		{"http://127.0.0.1:43210", "/compute/v1", "http://127.0.0.1:43210"},
	} {
		if got := normalizeAPIEndpoint(tc[0], tc[1]); got != tc[2] {
			t.Errorf("normalizeAPIEndpoint(%q, %q) = %q, want %q", tc[0], tc[1], got, tc[2])
		}
	}
}

func TestDescribeResourcePolicy_InProcessOutcomes(t *testing.T) {
	var calls atomic.Int32
	var gotPath string
	d, _ := newTestPolicyHTTPServer(t, http.StatusOK, `{"name":"tpu7x-ds","workloadPolicy":{"type":"HIGH_THROUGHPUT","acceleratorTopology":"8x8x8","acceleratorTopologyMode":"PROVISION_ONLY"}}`, &calls, &gotPath)
	mockExec := NewMockExecutor(nil)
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
	if len(mockExec.calls) != 0 {
		t.Errorf("unexpected gcloud calls: %v", mockExec.calls)
	}
}

func TestDescribeResourcePolicy_NotFoundNegativeCache(t *testing.T) {
	var calls404 atomic.Int32
	d404, _ := newTestPolicyHTTPServer(t, http.StatusNotFound, `{"error":{"message":"not found"}}`, &calls404, nil)
	mockExec := NewMockExecutor(nil)
	orc := newTestGKEOrchestrator(mockExec)
	orc.resourcePolicyDescriber = d404
	for range 2 {
		if pol, err := orc.describeResourcePolicyCached("missing-pol", "us-central1-a", "my-proj"); err != nil || pol != nil {
			t.Fatalf("404: got (%+v, %v), want (nil, nil)", pol, err)
		}
	}
	if calls404.Load() != 1 || len(mockExec.calls) != 0 {
		t.Errorf("404: http=%d gcloud=%v, want 1 and empty", calls404.Load(), mockExec.calls)
	}
}

func TestDescribeResourcePolicy_InvalidAndTransientUncached(t *testing.T) {
	d503, _ := newTestPolicyHTTPServer(t, http.StatusServiceUnavailable, `{"error":{"message":"busy"}}`, nil, nil)
	orc := newTestGKEOrchestrator(NewMockExecutor(nil))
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
		{"403 + missing gcloud -> cached 403", http.StatusForbidden, missingBin, "", ErrResourcePolicyPermissionDenied, "", true},
		{"403 + metadata host 404 -> cached 403", http.StatusForbidden, shell.CommandResult{ExitCode: 1, Stderr: metaHost}, "", ErrResourcePolicyPermissionDenied, "", true},
		{"403 + metadata IP 404 -> cached 403", http.StatusForbidden, shell.CommandResult{ExitCode: 1, Stderr: metaIP}, "", ErrResourcePolicyPermissionDenied, "", true},
		{"403 + no active account -> cached 403", http.StatusForbidden, shell.CommandResult{ExitCode: 1, Stderr: noAcct}, "", ErrResourcePolicyPermissionDenied, "", true},
		{"403 + timeout -> uncached DeadlineExceeded", http.StatusForbidden, shell.CommandResult{ExitCode: 124, Err: context.DeadlineExceeded}, "", context.DeadlineExceeded, "", false},
		{"401 + missing gcloud -> preserves HTTP 401", http.StatusUnauthorized, missingBin, "", nil, "HTTP 401", false},
		{"401 + metadata host 404 -> uncached auth error", http.StatusUnauthorized, shell.CommandResult{ExitCode: 1, Stderr: metaHost}, "", nil, "failed to authenticate", false},
		{"401 + metadata IP 404 -> uncached auth error", http.StatusUnauthorized, shell.CommandResult{ExitCode: 1, Stderr: metaIP}, "", nil, "failed to authenticate", false},
		{"401 + no active account -> uncached auth error", http.StatusUnauthorized, shell.CommandResult{ExitCode: 1, Stderr: noAcct}, "", nil, "failed to authenticate", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, _ := newTestPolicyHTTPServer(t, tc.httpStatus, `{"error":{"message":"auth"}}`, nil, nil)
			orc := newTestGKEOrchestrator(NewMockExecutor(map[string][]shell.CommandResult{cmd: {tc.gcloudRes}}))
			orc.resourcePolicyDescriber = d

			pol, err := orc.describeResourcePolicyCached("pol", "us-central1-a", "my-proj")
			assertPolicyAuthOutcome(t, tc.httpStatus, pol, err, tc.wantMode, tc.wantErrIs, tc.wantErrSub)
			if _, cached := orc.resourcePolicyCache["pol"]; cached != tc.wantCached {
				t.Errorf("cached = %v, want %v", cached, tc.wantCached)
			}
		})
	}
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
	if status == http.StatusUnauthorized && errors.Is(err, ErrResourcePolicyPermissionDenied) {
		t.Fatalf("401 must not map to ErrResourcePolicyPermissionDenied: %v", err)
	}
	if wantMode != "" && (pol == nil || pol.AcceleratorTopologyMode != wantMode) {
		t.Fatalf("pol = %+v, want mode %q", pol, wantMode)
	}
}

func TestDescribeResourcePolicy_OverridesAndServiceIsolation(t *testing.T) {
	var gotPath string
	_, srv := newTestPolicyHTTPServer(t, http.StatusOK, `{"name":"p1"}`, nil, &gotPath)
	cfgDir := t.TempDir()
	cfgSub := filepath.Join(cfgDir, "configurations")
	if err := os.MkdirAll(cfgSub, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	cfgFile := filepath.Join(cfgSub, "config_default")
	_ = os.WriteFile(cfgFile, []byte("[api_endpoint_overrides]\ncontainer = https://container.example/\n"), 0644)
	if !hasActiveGCloudConfigOverride(cfgDir, "container") || hasActiveGCloudConfigOverride(cfgDir, "compute") {
		t.Fatalf("container override must bypass container only")
	}

	d := &defaultGCEResourcePolicyDescriber{
		getenv: func(k string) string {
			return map[string]string{"CLOUDSDK_API_ENDPOINT_OVERRIDES_COMPUTE": srv.URL + "/compute/v1/"}[k]
		},
		gcloudConfigDir: func() string { return cfgDir },
		extraOpts:       []option.ClientOption{option.WithHTTPClient(srv.Client()), option.WithoutAuthentication()},
	}
	if _, err := d.DescribeResourcePolicy(context.Background(), "proj", "us-central1", "p1"); err != nil || gotPath != "/compute/v1/projects/proj/regions/us-central1/resourcePolicies/p1" {
		t.Fatalf("override err=%v path=%q", err, gotPath)
	}

	_ = os.WriteFile(cfgFile, []byte("[api_endpoint_overrides]\ncompute = https://compute.example/compute/v1/\n"), 0644)
	if !hasActiveGCloudConfigOverride(cfgDir, "compute") || hasActiveGCloudConfigOverride(cfgDir, "container") {
		t.Fatalf("compute override must bypass compute only")
	}
	if _, err := d.DescribeResourcePolicy(context.Background(), "proj", "us-central1", "p1"); err != errGKEAPIFallbackToGCloud {
		t.Fatalf("want exact errGKEAPIFallbackToGCloud on compute INI override, got %v", err)
	}

	var gotHost string
	rt := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		gotHost = r.URL.Host
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Header: make(http.Header)}, nil
	})}
	ud := &defaultGCEResourcePolicyDescriber{
		getenv: func(k string) string {
			return map[string]string{"CLOUDSDK_CORE_UNIVERSE_DOMAIN": "my-universe.example"}[k]
		},
		gcloudConfigDir: func() string { return t.TempDir() },
		extraOpts:       []option.ClientOption{option.WithHTTPClient(rt), option.WithoutAuthentication()},
	}
	if _, err := ud.DescribeResourcePolicy(context.Background(), "proj", "us-central1", "p1"); err != nil || gotHost != "compute.my-universe.example" {
		t.Fatalf("universe err=%v host=%q", err, gotHost)
	}
	failClient := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Errorf("in-process Compute API must be bypassed")
		return nil, errors.New("unexpected HTTP call")
	})}
	bypassed := &defaultGCEResourcePolicyDescriber{
		getenv: func(k string) string {
			return map[string]string{"CLOUDSDK_AUTH_IMPERSONATE_SERVICE_ACCOUNT": "sa@example"}[k]
		},
		gcloudConfigDir: func() string { return t.TempDir() },
		extraOpts:       []option.ClientOption{option.WithHTTPClient(failClient), option.WithoutAuthentication()},
	}
	if _, err := bypassed.DescribeResourcePolicy(context.Background(), "proj", "us-central1", "p1"); err != errGKEAPIFallbackToGCloud {
		t.Fatalf("want exact errGKEAPIFallbackToGCloud on CLOUDSDK impersonation, got %v", err)
	}
	betaTrack := &defaultGCEResourcePolicyDescriber{
		getenv: func(k string) string {
			return map[string]string{"CLOUDSDK_API_ENDPOINT_OVERRIDES_COMPUTE": "https://compute.example/compute/beta/"}[k]
		},
		gcloudConfigDir: func() string { return t.TempDir() },
		extraOpts:       []option.ClientOption{option.WithHTTPClient(failClient), option.WithoutAuthentication()},
	}
	if _, err := betaTrack.DescribeResourcePolicy(context.Background(), "proj", "us-central1", "p1"); err != errGKEAPIFallbackToGCloud {
		t.Fatalf("want exact errGKEAPIFallbackToGCloud on non-/compute/v1 override, got %v", err)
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
		name      string
		apiFn     func(context.Context, string, string, string) ([]byte, error)
		gcloudRes []shell.CommandResult
		loc, proj string
		want      bool
		wantErr   bool
		wantWarns int
	}{
		{"404 single call", func(context.Context, string, string, string) ([]byte, error) {
			return nil, &gkeAPIStatusError{StatusCode: http.StatusNotFound}
		}, nil, "us-central1-a", "my-proj", false, false, 0},
		{"200 PROVISION_ONLY via clusterDesc location fallback", func(_ context.Context, proj, reg, _ string) ([]byte, error) {
			if proj != "my-proj" || reg != "us-central1" {
				return nil, fmt.Errorf("bad proj/reg: %s/%s", proj, reg)
			}
			return []byte(`{"name":"shared-ds-policy","workloadPolicy":{"acceleratorTopologyMode":"PROVISION_ONLY"}}`), nil
		}, nil, "", "", true, false, 0},
		{"403 + metadata 404 warns once", func(context.Context, string, string, string) ([]byte, error) {
			return nil, errors.Join(errGKEAPIFallbackToGCloud, &gkeAPIStatusError{StatusCode: http.StatusForbidden})
		}, []shell.CommandResult{meta404}, "us-central1-a", "my-proj", false, false, 1},
		{"unauth metadata 404 fails fast on pool 1", func(context.Context, string, string, string) ([]byte, error) {
			return nil, errGKEAPIFallbackToGCloud
		}, []shell.CommandResult{meta404}, "us-central1-a", "my-proj", false, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			mockExec := NewMockExecutor(map[string][]shell.CommandResult{cmd: tc.gcloudRes})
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
			if (err != nil) != tc.wantErr || got != tc.want || calls.Load() != 1 || len(mockExec.calls) != len(tc.gcloudRes) {
				t.Fatalf("got (%v, %v) api=%d gcloud=%d, want (%v, err=%v) api=1 gcloud=%d", got, err, calls.Load(), len(mockExec.calls), tc.want, tc.wantErr, len(tc.gcloudRes))
			}
			if warns := strings.Count(warnLogs, "Permission denied querying resource policy"); warns != tc.wantWarns {
				t.Errorf("warns = %d, want %d; log=%q", warns, tc.wantWarns, warnLogs)
			}
		})
	}
}
