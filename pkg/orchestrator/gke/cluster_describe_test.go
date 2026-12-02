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
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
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

	"golang.org/x/oauth2"
	"google.golang.org/api/option"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type fakeClusterDescriber struct {
	fn func(ctx context.Context, projectID, location, clusterName string) ([]byte, error)
}

func (f fakeClusterDescriber) DescribeCluster(ctx context.Context, projectID, location, clusterName string) ([]byte, error) {
	return f.fn(ctx, projectID, location, clusterName)
}

func newTestHTTPDescriber(t *testing.T, srv *httptest.Server, env map[string]string) *defaultGKEClusterDescriber {
	t.Helper()
	t.Setenv("GOOGLE_API_USE_CLIENT_CERTIFICATE", "false")
	t.Setenv("GOOGLE_API_USE_MTLS_ENDPOINT", "")
	t.Setenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN", "")
	emptyCfgDir := t.TempDir()
	return &defaultGKEClusterDescriber{googleRESTClient: googleRESTClient{
		getenv: func(k string) string {
			if env != nil {
				return env[k]
			}
			return ""
		},
		gcloudConfigDir: func() string { return emptyCfgDir },
		retrySleep:      func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
		extraOpts: []option.ClientOption{
			option.WithEndpoint(srv.URL),
			option.WithHTTPClient(srv.Client()),
			option.WithoutAuthentication(),
		},
	}}
}

func TestInitialize_InProcessContainerAPI_SuccessPreservesFields(t *testing.T) {
	const payload = `{
		"name": "my-cluster",
		"endpoint": "gke-abc.gke.goog",
		"locations": ["us-central1-a", "us-central1-b"],
		"controlPlaneEndpointsConfig": {
			"ipEndpointsConfig": {"enabled": false},
			"dnsEndpointConfig": {"allowExternalTraffic": true, "endpoint": "gke-abc.gke.goog"}
		},
		"autoscaling": {
			"enableNodeAutoprovisioning": true,
			"resourceLimits": [{"resourceType": "cpu", "maximum": "1000"}]
		},
		"nodePools": [{
			"name": "tpu-pool",
			"initialNodeCount": 4,
			"config": {"machineType": "ct6e-standard-4t"},
			"placementPolicy": {"type": "COMPACT", "tpuTopology": "2x4", "acceleratorTopologyMode": "PROVISION_ONLY"}
		}]
	}`

	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.RawPath
		if gotPath == "" {
			gotPath = r.URL.Path
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(payload))
	}))
	t.Cleanup(srv.Close)

	mockExec := NewMockExecutor(nil)
	orc := newTestGKEOrchestrator(mockExec)
	orc.clusterDescriber = newTestHTTPDescriber(t, srv, nil)

	loc, err := orc.Initialize("my-cluster", "us-central1-a", "my-project")
	if err != nil {
		t.Fatalf("Initialize() error = %v", err)
	}
	if loc != "us-central1-a" {
		t.Errorf("resolved location = %q, want %q", loc, "us-central1-a")
	}
	if gotPath != "/v1/projects/my-project/locations/us-central1-a/clusters/my-cluster" {
		t.Errorf("request path = %q, want Container v1 cluster path", gotPath)
	}
	if len(mockExec.calls) != 0 {
		t.Errorf("expected 0 gcloud subprocess calls, got %v", mockExec.calls)
	}
	if orc.clusterDesc.ipEndpointAvailable() {
		t.Errorf("ipEndpointAvailable() = true, want false (*bool enabled:false must be preserved)")
	}
	if !orc.clusterDesc.dnsEndpointAvailable() {
		t.Errorf("dnsEndpointAvailable() = false, want true")
	}
	if len(orc.clusterDesc.NodePools) != 1 || orc.clusterDesc.NodePools[0].PlacementPolicy == nil ||
		orc.clusterDesc.NodePools[0].PlacementPolicy.AcceleratorTopologyMode != "PROVISION_ONLY" {
		t.Errorf("AcceleratorTopologyMode not preserved: %+v", orc.clusterDesc.NodePools)
	}
	if !orc.napEnabled || orc.napLimits["cpu"] != 1000 {
		t.Errorf("NAP limits not parsed: enabled=%v limits=%v", orc.napEnabled, orc.napLimits)
	}
}

func TestInitialize_InProcessContainerAPI_RegionalFallbackAndClientReuse(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/v1/projects/my-project/locations/us-central1-a/clusters/my-cluster":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":404,"message":"Not found: projects/my-project/locations/us-central1-a/clusters/my-cluster"}}`))
		case "/v1/projects/my-project/locations/us-central1/clusters/my-cluster":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"locations":["us-central1-a","us-central1-b"],"nodePools":[{"name":"cpu-np"}]}`))
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(srv.Close)

	mockExec := NewMockExecutor(nil)
	orc := newTestGKEOrchestrator(mockExec)
	describer := newTestHTTPDescriber(t, srv, nil)
	orc.clusterDescriber = describer

	loc, err := orc.Initialize("my-cluster", "us-central1-a", "my-project")
	if err != nil {
		t.Fatalf("Initialize() error = %v", err)
	}
	if loc != "us-central1" {
		t.Errorf("resolved location = %q, want %q", loc, "us-central1")
	}
	if hits.Load() != 2 {
		t.Errorf("API hits = %d, want 2 (zone 404 + region 200)", hits.Load())
	}
	if len(mockExec.calls) != 0 {
		t.Errorf("expected 0 gcloud calls on in-process regional fallback, got %v", mockExec.calls)
	}
	if describer.httpClient == nil {
		t.Errorf("expected cached httpClient to remain initialized across regional fallback")
	}
}

func TestInitialize_InProcessContainerAPI_NotFoundDoesNotFallbackToGCloud(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":404,"message":"cluster does not exist"}}`))
	}))
	t.Cleanup(srv.Close)

	t.Run("zone and fallback region both 404", func(t *testing.T) {
		mockExec := NewMockExecutor(nil)
		orc := newTestGKEOrchestrator(mockExec)
		orc.clusterDescriber = newTestHTTPDescriber(t, srv, nil)

		_, err := orc.Initialize("missing-cluster", "us-central1-a", "my-project")
		if err == nil || !strings.Contains(err.Error(), "fallback region us-central1") || !strings.Contains(err.Error(), "cluster does not exist") {
			t.Fatalf("Initialize() err = %v, want zone+region 404 error", err)
		}
		if len(mockExec.calls) != 0 {
			t.Errorf("404 must not invoke gcloud fallback, got %v", mockExec.calls)
		}
	})

	t.Run("regional location 404", func(t *testing.T) {
		mockExec := NewMockExecutor(nil)
		orc := newTestGKEOrchestrator(mockExec)
		orc.clusterDescriber = newTestHTTPDescriber(t, srv, nil)

		_, err := orc.Initialize("missing-cluster", "us-central1", "my-project")
		if err == nil || !strings.Contains(err.Error(), "failed to describe GKE cluster missing-cluster") {
			t.Fatalf("Initialize() err = %v, want describe error", err)
		}
		if len(mockExec.calls) != 0 {
			t.Errorf("regional 404 must not invoke gcloud fallback, got %v", mockExec.calls)
		}
	})
}

func TestInitialize_InProcessContainerAPI_AuthDivergenceFallsBackToGCloud(t *testing.T) {
	for _, statusCode := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(http.StatusText(statusCode)+" falls back to gcloud success", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(statusCode)
				_, _ = w.Write([]byte(`{"error":{"message":"permission denied for ADC"}}`))
			}))
			t.Cleanup(srv.Close)

			mockExec := NewMockExecutor(map[string][]shell.CommandResult{
				"gcloud container clusters describe": {{ExitCode: 0, Stdout: `{"locations":["us-central1-a"]}`}},
			})
			orc := newTestGKEOrchestrator(mockExec)
			orc.clusterDescriber = newTestHTTPDescriber(t, srv, nil)

			loc, err := orc.Initialize("my-cluster", "us-central1-a", "my-project")
			if err != nil {
				t.Fatalf("Initialize() err = %v, want gcloud fallback success", err)
			}
			if loc != "us-central1-a" || len(mockExec.calls) != 1 {
				t.Errorf("loc=%q calls=%v, want us-central1-a and 1 gcloud call", loc, mockExec.calls)
			}
		})
	}

	t.Run("403 from both API and gcloud preserves roles/container.viewer guidance", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"message":"forbidden"}}`))
		}))
		t.Cleanup(srv.Close)

		mockExec := NewMockExecutor(map[string][]shell.CommandResult{
			"gcloud container clusters describe": {{ExitCode: 1, Stderr: "ERROR: (gcloud.container.clusters.describe) ResponseError: code=403, message=Permission denied"}},
		})
		orc := newTestGKEOrchestrator(mockExec)
		orc.clusterDescriber = newTestHTTPDescriber(t, srv, nil)

		_, err := orc.Initialize("my-cluster", "us-central1-a", "my-project")
		if err == nil || !strings.Contains(err.Error(), "roles/container.viewer") {
			t.Fatalf("Initialize() err = %v, want roles/container.viewer guidance", err)
		}
	})

	t.Run("regional fallback leg returning 403 falls back cleanly to gcloud", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, "/locations/us-central1-a/") {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":{"message":"not found in zone"}}`))
				return
			}
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"message":"IAM condition denied region"}}`))
		}))
		t.Cleanup(srv.Close)

		mockExec := NewMockExecutor(map[string][]shell.CommandResult{
			"gcloud container clusters describe my-cluster --location us-central1-a": {{ExitCode: 1, Stderr: "NOT_FOUND"}},
			"gcloud container clusters describe my-cluster --location us-central1 ":  {{ExitCode: 0, Stdout: `{"locations":["us-central1-a"]}`}},
		})
		orc := newTestGKEOrchestrator(mockExec)
		orc.clusterDescriber = newTestHTTPDescriber(t, srv, nil)

		loc, err := orc.Initialize("my-cluster", "us-central1-a", "my-project")
		if err != nil {
			t.Fatalf("Initialize() err = %v, want regional gcloud fallback success", err)
		}
		if loc != "us-central1" {
			t.Errorf("resolved location = %q, want us-central1", loc)
		}
	})

	t.Run("OAuth2 RetrieveError during HTTP request falls back to gcloud", func(t *testing.T) {
		t.Setenv("GOOGLE_API_USE_CLIENT_CERTIFICATE", "false")
		emptyCfgDir := t.TempDir()
		failingClient := &http.Client{
			Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				return nil, &oauth2.RetrieveError{ErrorCode: "invalid_grant", ErrorDescription: "Token has been expired or revoked."}
			}),
		}
		mockExec := NewMockExecutor(map[string][]shell.CommandResult{
			"gcloud container clusters describe": {{ExitCode: 0, Stdout: `{"locations":["us-central1-a"]}`}},
		})
		orc := newTestGKEOrchestrator(mockExec)
		orc.clusterDescriber = &defaultGKEClusterDescriber{googleRESTClient: googleRESTClient{
			httpClient:      failingClient,
			endpoint:        "https://container.googleapis.com",
			getenv:          func(string) string { return "" },
			gcloudConfigDir: func() string { return emptyCfgDir },
		}}

		loc, err := orc.Initialize("my-cluster", "us-central1-a", "my-project")
		if err != nil {
			t.Fatalf("Initialize() err = %v, want gcloud fallback on oauth2 RetrieveError", err)
		}
		if loc != "us-central1-a" || len(mockExec.calls) != 1 {
			t.Errorf("loc=%q calls=%v, want fallback to gcloud", loc, mockExec.calls)
		}
	})
}

func TestInitialize_InProcessContainerAPI_MissingADCAnd403FallbackGCloudFailures(t *testing.T) {
	t.Run("missing ADC during googlehttp.NewClient falls back to gcloud", func(t *testing.T) {
		t.Setenv("GOOGLE_API_USE_CLIENT_CERTIFICATE", "false")
		t.Setenv("GOOGLE_API_USE_MTLS_ENDPOINT", "")
		t.Setenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN", "")
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", filepath.Join(t.TempDir(), "missing-adc.json"))
		emptyCfgDir := t.TempDir()
		mockExec := NewMockExecutor(map[string][]shell.CommandResult{
			"gcloud container clusters describe": {{ExitCode: 0, Stdout: `{"locations":["us-central1-a"]}`}},
		})
		orc := newTestGKEOrchestrator(mockExec)
		orc.clusterDescriber = &defaultGKEClusterDescriber{googleRESTClient: googleRESTClient{
			getenv:          func(string) string { return "" },
			gcloudConfigDir: func() string { return emptyCfgDir },
		}}

		loc, err := orc.Initialize("my-cluster", "us-central1-a", "my-project")
		if err != nil {
			t.Fatalf("Initialize() err = %v, want gcloud fallback when ADC fails to initialize", err)
		}
		if loc != "us-central1-a" || len(mockExec.calls) != 1 {
			t.Errorf("loc=%q calls=%v, want us-central1-a and 1 gcloud call", loc, mockExec.calls)
		}
	})

	t.Run("403 from API preserves roles/container.viewer when gcloud binary is missing or unauthenticated", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"message":"Permission denied"}}`))
		}))
		t.Cleanup(srv.Close)

		cases := []struct {
			name string
			res  shell.CommandResult
		}{
			{
				name: "gcloud binary missing",
				res:  shell.CommandResult{ExitCode: -1, Err: errors.New(`exec: "gcloud": executable file not found in $PATH`)},
			},
			{
				name: "gcloud unauthenticated",
				res:  shell.CommandResult{ExitCode: 1, Stderr: "ERROR: (gcloud.container.clusters.describe) You do not currently have an active account selected."},
			},
			{
				name: "gcloud expired reauth token",
				res:  shell.CommandResult{ExitCode: 1, Stderr: "ERROR: (gcloud.container.clusters.describe) There was a problem refreshing your current auth tokens: invalid_grant"},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				mockExec := NewMockExecutor(map[string][]shell.CommandResult{
					"gcloud container clusters describe": {tc.res},
				})
				orc := newTestGKEOrchestrator(mockExec)
				orc.clusterDescriber = newTestHTTPDescriber(t, srv, nil)

				_, err := orc.Initialize("my-cluster", "us-central1-a", "my-project")
				if err == nil || !strings.Contains(err.Error(), "roles/container.viewer") {
					t.Fatalf("Initialize() err = %v, want roles/container.viewer guidance preserved", err)
				}
			})
		}
	})
}

func TestInitialize_InProcessContainerAPI_Fallback403RegionalAndNegativeControls(t *testing.T) {
	t.Run("regional fallback 403 preserves roles/container.viewer when gcloud region leg is unauthenticated", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, "/locations/us-central1-a/") {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":{"message":"not found in zone"}}`))
				return
			}
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"message":"IAM denied on region"}}`))
		}))
		t.Cleanup(srv.Close)

		mockExec := NewMockExecutor(map[string][]shell.CommandResult{
			"gcloud container clusters describe my-cluster --location us-central1-a": {{ExitCode: 1, Stderr: "NOT_FOUND"}},
			"gcloud container clusters describe my-cluster --location us-central1 ":  {{ExitCode: 1, Stderr: "ERROR: You are not logged in."}},
		})
		orc := newTestGKEOrchestrator(mockExec)
		orc.clusterDescriber = newTestHTTPDescriber(t, srv, nil)

		_, err := orc.Initialize("my-cluster", "us-central1-a", "my-project")
		if err == nil || !strings.Contains(err.Error(), "roles/container.viewer") {
			t.Fatalf("Initialize() err = %v, want roles/container.viewer guidance on regional fallback", err)
		}
	})

	t.Run("401 unauthorized fallback does not fabricate roles/container.viewer on missing gcloud", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"invalid credentials"}}`))
		}))
		t.Cleanup(srv.Close)

		mockExec := NewMockExecutor(map[string][]shell.CommandResult{
			"gcloud container clusters describe": {{ExitCode: -1, Err: errors.New(`exec: "gcloud": executable file not found in $PATH`)}},
		})
		orc := newTestGKEOrchestrator(mockExec)
		orc.clusterDescriber = newTestHTTPDescriber(t, srv, nil)

		_, err := orc.Initialize("my-cluster", "us-central1-a", "my-project")
		if err == nil || strings.Contains(err.Error(), "roles/container.viewer") || !strings.Contains(err.Error(), "failed to execute gcloud") {
			t.Fatalf("Initialize(401 + missing gcloud) err = %v, want gcloud exec error (not 403 viewer hint)", err)
		}
	})

	t.Run("403 fallback hitting gcloud timeout preserves context.DeadlineExceeded", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"message":"forbidden"}}`))
		}))
		t.Cleanup(srv.Close)

		mockExec := NewMockExecutor(map[string][]shell.CommandResult{
			"gcloud container clusters describe": {{ExitCode: -1, Err: context.DeadlineExceeded}},
		})
		orc := newTestGKEOrchestrator(mockExec)
		orc.clusterDescriber = newTestHTTPDescriber(t, srv, nil)

		_, err := orc.Initialize("my-cluster", "us-central1-a", "my-project")
		if !errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "roles/container.viewer") {
			t.Fatalf("Initialize(403 + gcloud timeout) err = %v, want wrapped context.DeadlineExceeded", err)
		}
	})
}

func TestDefaultGCloudConfigDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("APPDATA", "")

	got := defaultGCloudConfigDir()
	want := filepath.Join(home, ".config", "gcloud")
	if got != want {
		t.Errorf("defaultGCloudConfigDir() = %q, want %q", got, want)
	}
}

func TestInitialize_InProcessContainerAPI_TimeoutDoesNotRetryViaGCloud(t *testing.T) {
	t.Run("primary timeout", func(t *testing.T) {
		mockExec := NewMockExecutor(nil)
		orc := newTestGKEOrchestrator(mockExec)
		orc.clusterDescriber = fakeClusterDescriber{
			fn: func(_ context.Context, _, _, _ string) ([]byte, error) {
				return nil, context.DeadlineExceeded
			},
		}
		_, err := orc.Initialize("my-cluster", "us-central1-a", "my-project")
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "timed out after") || !strings.Contains(err.Error(), "my-cluster") {
			t.Fatalf("Initialize() err = %v, want wrapped context.DeadlineExceeded timeout message", err)
		}
		if len(mockExec.calls) != 0 {
			t.Errorf("timeout must not burn another timeout in gcloud, got %v", mockExec.calls)
		}
	})

	t.Run("regional fallback timeout", func(t *testing.T) {
		mockExec := NewMockExecutor(nil)
		orc := newTestGKEOrchestrator(mockExec)
		orc.clusterDescriber = fakeClusterDescriber{
			fn: func(_ context.Context, _, location, _ string) ([]byte, error) {
				if location == "us-central1-a" {
					return nil, &gkeAPIStatusError{StatusCode: http.StatusNotFound, Message: "not found"}
				}
				return nil, context.DeadlineExceeded
			},
		}
		_, err := orc.Initialize("my-cluster", "us-central1-a", "my-project")
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "fallback region 'us-central1'") {
			t.Fatalf("Initialize() err = %v, want wrapped context.DeadlineExceeded regional fallback timeout message", err)
		}
		if len(mockExec.calls) != 0 {
			t.Errorf("regional timeout must not invoke gcloud, got %v", mockExec.calls)
		}
	})
}

func TestClusterDescriber_BypassEnvVars(t *testing.T) {
	for _, key := range gcloudBypassEnvVars {
		t.Run(key, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				t.Errorf("in-process API must be bypassed when %s is set", key)
				w.WriteHeader(http.StatusInternalServerError)
			}))
			t.Cleanup(srv.Close)

			d := newTestHTTPDescriber(t, srv, map[string]string{key: "override-value"})
			_, err := d.DescribeCluster(context.Background(), "proj", "us-central1-a", "c")
			if !errors.Is(err, errGKEAPIFallbackToGCloud) {
				t.Fatalf("DescribeCluster with %s set: err = %v, want errGKEAPIFallbackToGCloud", key, err)
			}
		})
	}
	for _, key := range gcloudBypassBoolEnvVars {
		t.Run(key+"_true_bypasses", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				t.Errorf("in-process API must be bypassed when %s=true", key)
				w.WriteHeader(http.StatusInternalServerError)
			}))
			t.Cleanup(srv.Close)

			d := newTestHTTPDescriber(t, srv, map[string]string{key: "true"})
			_, err := d.DescribeCluster(context.Background(), "proj", "us-central1-a", "c")
			if !errors.Is(err, errGKEAPIFallbackToGCloud) {
				t.Fatalf("DescribeCluster with %s=true: err = %v, want errGKEAPIFallbackToGCloud", key, err)
			}
		})
		t.Run(key+"_false_does_not_bypass", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{}`))
			}))
			t.Cleanup(srv.Close)

			d := newTestHTTPDescriber(t, srv, map[string]string{key: "false"})
			if _, err := d.DescribeCluster(context.Background(), "proj", "us-central1-a", "c"); err != nil {
				t.Fatalf("DescribeCluster with %s=false: err = %v, want nil", key, err)
			}
		})
	}
}

func TestHasActiveGCloudConfigOverride(t *testing.T) {
	writeCfg := func(t *testing.T, activeName, cfgName, content string) string {
		t.Helper()
		dir := t.TempDir()
		if activeName != "" {
			if err := os.WriteFile(filepath.Join(dir, "active_config"), []byte(activeName), 0644); err != nil {
				t.Fatalf("write active_config: %v", err)
			}
		}
		if cfgName != "" {
			cfgDir := filepath.Join(dir, "configurations")
			if err := os.MkdirAll(cfgDir, 0755); err != nil {
				t.Fatalf("mkdir configurations: %v", err)
			}
			if err := os.WriteFile(filepath.Join(cfgDir, "config_"+cfgName), []byte(content), 0644); err != nil {
				t.Fatalf("write config_%s: %v", cfgName, err)
			}
		}
		return dir
	}

	tests := []struct {
		name       string
		activeName string
		cfgName    string
		content    string
		want       bool
	}{
		{name: "empty gcloud dir", want: false},
		{
			name:    "default project and standard universe domain",
			cfgName: "default",
			content: "# comment\n[core]\nproject = my-proj\nuniverse_domain = googleapis.com\n[context_aware]\nuse_client_certificate = false\n",
			want:    false,
		},
		{
			name:    "container api endpoint override",
			cfgName: "default",
			content: "[api_endpoint_overrides]\ncontainer = https://container-override.example.com/\n",
			want:    true,
		},
		{
			name:    "non-default universe domain",
			cfgName: "default",
			content: "[core]\nuniverse_domain = partner.goog\n",
			want:    true,
		},
		{
			name:    "service account impersonation",
			cfgName: "default",
			content: "[auth]\nimpersonate_service_account = bot@proj.iam.gserviceaccount.com\n",
			want:    true,
		},
		{
			name:    "credential file override",
			cfgName: "default",
			content: "[auth]\ncredential_file_override = /tmp/creds.json\n",
			want:    true,
		},
		{
			name:    "access token file override",
			cfgName: "default",
			content: "[auth]\naccess_token_file = /tmp/token.txt\n",
			want:    true,
		},
		{
			name:    "token host override",
			cfgName: "default",
			content: "[auth]\ntoken_host = https://psc-oauth.example.com/token\n",
			want:    true,
		},
		{
			name:    "disable ssl validation enabled",
			cfgName: "default",
			content: "[auth]\ndisable_ssl_validation = true\n",
			want:    true,
		},
		{
			name:    "disable ssl validation false ignored",
			cfgName: "default",
			content: "[auth]\ndisable_ssl_validation = false\n",
			want:    false,
		},
		{
			name:    "disable credentials enabled",
			cfgName: "default",
			content: "[auth]\ndisable_credentials = true\n",
			want:    true,
		},
		{
			name:    "custom ca certs file",
			cfgName: "default",
			content: "[core]\ncustom_ca_certs_file = /etc/ssl/custom-ca.pem\n",
			want:    true,
		},
		{
			name:    "proxy address",
			cfgName: "default",
			content: "[proxy]\naddress = 127.0.0.1\n",
			want:    true,
		},
		{
			name:    "proxy type",
			cfgName: "default",
			content: "[proxy]\ntype = http\n",
			want:    true,
		},
		{
			name:    "billing quota project",
			cfgName: "default",
			content: "[billing]\nquota_project = billing-proj\n",
			want:    true,
		},
		{
			name:    "context aware client certificate enabled",
			cfgName: "default",
			content: "[context_aware]\nuse_client_certificate = true\n",
			want:    true,
		},
		{
			name:       "non-default active configuration with override",
			activeName: "staging\n",
			cfgName:    "staging",
			content:    "[api_endpoint_overrides]\ncontainer = https://container-override.example.com/\n",
			want:       true,
		},
		{
			name:       "path traversal in active_config fails safe",
			activeName: "../escape",
			want:       true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeCfg(t, tc.activeName, tc.cfgName, tc.content)
			if got := hasActiveGCloudConfigOverride(dir, "container"); got != tc.want {
				t.Errorf("hasActiveGCloudConfigOverride() = %v, want %v", got, tc.want)
			}
		})
	}

	t.Run("unreadable config file fails safe", func(t *testing.T) {
		dir := t.TempDir()
		cfgAsDir := filepath.Join(dir, "configurations", "config_default")
		if err := os.MkdirAll(cfgAsDir, 0755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if !hasActiveGCloudConfigOverride(dir, "container") {
			t.Errorf("unreadable config_default must fail safe (return true)")
		}
	})
}

func TestClusterDescriber_EndpointOverridesUniverseAndCBA(t *testing.T) {
	t.Run("normalizeAPIEndpoint strips trailing slashes and /v1", func(t *testing.T) {
		cases := map[string]string{
			"https://container.googleapis.com/":         "https://container.googleapis.com",
			"https://container.googleapis.com/v1/":      "https://container.googleapis.com",
			"https://container-override.example.com/v1": "https://container-override.example.com",
		}
		for in, want := range cases {
			if got := normalizeAPIEndpoint(in, "/v1"); got != want {
				t.Errorf("normalizeAPIEndpoint(%q, \"/v1\") = %q, want %q", in, got, want)
			}
		}
	})

	t.Run("CLOUDSDK_API_ENDPOINT_OVERRIDES_CONTAINER with trailing /v1 does not double /v1", func(t *testing.T) {
		var gotPath string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			_, _ = w.Write([]byte(`{}`))
		}))
		t.Cleanup(srv.Close)

		t.Setenv("GOOGLE_API_USE_CLIENT_CERTIFICATE", "false")
		t.Setenv("GOOGLE_API_USE_MTLS_ENDPOINT", "")
		t.Setenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN", "")
		emptyCfgDir := t.TempDir()
		d := &defaultGKEClusterDescriber{googleRESTClient: googleRESTClient{
			getenv: func(k string) string {
				if k == "CLOUDSDK_API_ENDPOINT_OVERRIDES_CONTAINER" {
					return srv.URL + "/v1/"
				}
				return ""
			},
			gcloudConfigDir: func() string { return emptyCfgDir },
			extraOpts: []option.ClientOption{
				option.WithHTTPClient(srv.Client()),
				option.WithoutAuthentication(),
			},
		}}
		if _, err := d.DescribeCluster(context.Background(), "p", "us-central1-a", "c"); err != nil {
			t.Fatalf("DescribeCluster() err = %v", err)
		}
		if gotPath != "/v1/projects/p/locations/us-central1-a/clusters/c" {
			t.Errorf("request path = %q, want single /v1 prefix", gotPath)
		}
	})

	t.Run("path segments are URL-escaped", func(t *testing.T) {
		var gotEscaped string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotEscaped = r.URL.EscapedPath()
			_, _ = w.Write([]byte(`{}`))
		}))
		t.Cleanup(srv.Close)

		d := newTestHTTPDescriber(t, srv, nil)
		if _, err := d.DescribeCluster(context.Background(), "org:proj", "us-central1-a", "my cluster"); err != nil {
			t.Fatalf("DescribeCluster() err = %v", err)
		}
		if gotEscaped != "/v1/projects/org:proj/locations/us-central1-a/clusters/my%20cluster" {
			t.Errorf("EscapedPath() = %q, want escaped path", gotEscaped)
		}
	})
}

func TestClusterDescriber_UniverseDomainAndMTLSWiring(t *testing.T) {
	t.Run("CLOUDSDK_CORE_UNIVERSE_DOMAIN resolves templated endpoint", func(t *testing.T) {
		t.Setenv("GOOGLE_API_USE_CLIENT_CERTIFICATE", "false")
		t.Setenv("GOOGLE_API_USE_MTLS_ENDPOINT", "")
		t.Setenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN", "")
		d := &defaultGKEClusterDescriber{googleRESTClient: googleRESTClient{
			getenv: func(k string) string {
				if k == "CLOUDSDK_CORE_UNIVERSE_DOMAIN" {
					return "example-universe.goog"
				}
				return ""
			},
			gcloudConfigDir: func() string { return t.TempDir() },
			extraOpts: []option.ClientOption{
				option.WithHTTPClient(&http.Client{}),
				option.WithoutAuthentication(),
			},
		}}
		_, endpoint, err := d.clientAndEndpointFor(containerRESTSpec)
		if err != nil || endpoint != "https://container.example-universe.goog" {
			t.Fatalf("clientAndEndpointFor(containerRESTSpec) = (%q, %v), want https://container.example-universe.goog", endpoint, err)
		}
	})

	t.Run("GOOGLE_CLOUD_UNIVERSE_DOMAIN expands default endpoint template", func(t *testing.T) {
		t.Setenv("GOOGLE_API_USE_CLIENT_CERTIFICATE", "false")
		t.Setenv("GOOGLE_API_USE_MTLS_ENDPOINT", "")
		t.Setenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN", "env-universe.goog")
		d := &defaultGKEClusterDescriber{googleRESTClient: googleRESTClient{
			getenv:          func(string) string { return "" },
			gcloudConfigDir: func() string { return t.TempDir() },
			extraOpts: []option.ClientOption{
				option.WithHTTPClient(&http.Client{}),
				option.WithoutAuthentication(),
			},
		}}
		_, endpoint, err := d.clientAndEndpointFor(containerRESTSpec)
		if err != nil || endpoint != "https://container.env-universe.goog" {
			t.Fatalf("clientAndEndpointFor(containerRESTSpec) = (%q, %v), want https://container.env-universe.goog", endpoint, err)
		}
	})

	t.Run("GOOGLE_API_USE_MTLS_ENDPOINT=always resolves exact container mTLS endpoint", func(t *testing.T) {
		t.Setenv("GOOGLE_API_USE_CLIENT_CERTIFICATE", "false")
		t.Setenv("GOOGLE_API_USE_MTLS_ENDPOINT", "always")
		t.Setenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN", "")
		d := &defaultGKEClusterDescriber{googleRESTClient: googleRESTClient{
			getenv:          func(string) string { return "" },
			gcloudConfigDir: func() string { return t.TempDir() },
			extraOpts: []option.ClientOption{
				option.WithHTTPClient(&http.Client{}),
				option.WithoutAuthentication(),
			},
		}}
		_, endpoint, err := d.clientAndEndpointFor(containerRESTSpec)
		if err != nil || endpoint != "https://container.mtls.googleapis.com" {
			t.Fatalf("clientAndEndpointFor(containerRESTSpec) = (%q, %v), want https://container.mtls.googleapis.com", endpoint, err)
		}
	})

	t.Run("GOOGLE_API_USE_CLIENT_CERTIFICATE=true with synthetic cert source resolves exact mTLS endpoint hermetically", func(t *testing.T) {
		t.Setenv("GOOGLE_API_USE_CLIENT_CERTIFICATE", "true")
		t.Setenv("GOOGLE_API_USE_MTLS_ENDPOINT", "")
		t.Setenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN", "")
		d := &defaultGKEClusterDescriber{googleRESTClient: googleRESTClient{
			getenv:          func(string) string { return "" },
			gcloudConfigDir: func() string { return t.TempDir() },
			extraOpts: []option.ClientOption{
				option.WithClientCertSource(func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
					return &tls.Certificate{}, nil
				}),
				option.WithoutAuthentication(),
			},
		}}
		_, endpoint, err := d.clientAndEndpointFor(containerRESTSpec)
		if err != nil || endpoint != "https://container.mtls.googleapis.com" {
			t.Fatalf("clientAndEndpointFor(containerRESTSpec, synthetic cert) = (%q, %v), want https://container.mtls.googleapis.com", endpoint, err)
		}
	})
}

func TestIsGKEAPIAuthFallbackError_NewAuthLibAndCancel(t *testing.T) {
	t.Parallel()
	if !isGKEAPIAuthFallbackError(errors.New(`auth: "access_denied" "token exchange rejected"`)) {
		t.Errorf("expected cloud.google.com/go/auth error to trigger gcloud fallback")
	}
	if !isGKEAPIAuthFallbackError(errors.New("configured universe domain does not match the universe domain found in the credentials")) {
		t.Errorf("expected universe domain mismatch error to trigger gcloud fallback")
	}
	if isGKEAPIAuthFallbackError(context.Canceled) {
		t.Errorf("context.Canceled must not trigger gcloud fallback")
	}
}

func TestInitialize_RegionalFallbackErrorsAndLogging(t *testing.T) {
	t.Run("regional non-404 API error is surfaced instead of zone 404", func(t *testing.T) {
		orc := newTestGKEOrchestrator(NewMockExecutor(nil))
		orc.clusterDescriber = fakeClusterDescriber{
			fn: func(_ context.Context, _, location, _ string) ([]byte, error) {
				if location == "us-central1-a" {
					return nil, &gkeAPIStatusError{StatusCode: http.StatusNotFound, Message: "zone not found"}
				}
				return nil, &gkeAPIStatusError{StatusCode: http.StatusServiceUnavailable, Message: "backend overloaded"}
			},
		}
		_, err := orc.Initialize("my-cluster", "us-central1-a", "my-project")
		if err == nil || !strings.Contains(err.Error(), "backend overloaded") {
			t.Fatalf("Initialize() err = %v, want regional 503 error surfaced", err)
		}
	})

	t.Run("gcloud regional 403 preserves roles/container.viewer guidance and API fallback avoids duplicate zone log", func(t *testing.T) {
		mockExec := NewMockExecutor(map[string][]shell.CommandResult{
			"gcloud container clusters describe my-cluster --location us-central1-a ": {{ExitCode: 1, Stderr: "ERROR: (gcloud.container.clusters.describe) ResponseError: code=404, message=Not found"}},
			"gcloud container clusters describe my-cluster --location us-central1 ":   {{ExitCode: 1, Stderr: "ERROR: (gcloud.container.clusters.describe) ResponseError: code=403, message=Permission denied"}},
		})
		orc := newTestGKEOrchestrator(mockExec)
		orc.clusterDescriber = fakeClusterDescriber{
			fn: func(_ context.Context, _, location, _ string) ([]byte, error) {
				if location == "us-central1-a" {
					return nil, &gkeAPIStatusError{StatusCode: http.StatusNotFound, Message: "zone not found"}
				}
				return nil, errGKEAPIFallbackToGCloud
			},
		}
		snap, restore := logging.CaptureForTesting(t)
		defer restore()
		_, err := orc.Initialize("my-cluster", "us-central1-a", "my-project")
		restore()
		infoLogs, _ := snap()
		if err == nil || !strings.Contains(err.Error(), "roles/container.viewer") {
			t.Fatalf("Initialize() err = %v, want roles/container.viewer guidance from regional gcloud 403", err)
		}
		if len(mockExec.calls) != 2 {
			t.Fatalf("gcloud calls = %d (%v), want 2 (zone 404 then regional 403)", len(mockExec.calls), mockExec.calls)
		}
		if count := strings.Count(infoLogs, "Trying fallback to region us-central1"); count != 1 {
			t.Errorf("zone-to-region fallback logged %d times, want 1:\n%s", count, infoLogs)
		}
	})
}

func TestInitialize_SliceControllerAndGCloudNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{
			"name": "ds-cluster",
			"locations": ["us-central1-a"],
			"addonsConfig": {
				"highScaleCheckpointingConfig": {"enabled": false},
				"sliceControllerConfig": {"enabled": true}
			}
		}`))
	}))
	t.Cleanup(srv.Close)

	orc := newTestGKEOrchestrator(NewMockExecutor(nil))
	orc.clusterDescriber = newTestHTTPDescriber(t, srv, nil)
	if _, err := orc.Initialize("ds-cluster", "us-central1-a", "my-project"); err != nil {
		t.Fatalf("Initialize() err = %v", err)
	}
	if !orc.hasSliceControllerAddon() {
		t.Errorf("expected hasSliceControllerAddon() = true after unmarshaling addonsConfig.sliceControllerConfig.enabled")
	}

	for _, stderr := range []string{
		`Failed to retrieve http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token Status: 404 Response: "No service account scopes specified."`,
		`Failed to retrieve http://169.254.169.254:80/computeMetadata/v1/instance/service-accounts/default/token Status: 404`,
		`ERROR: 503 backend error for projects/my-proj-404/regions/us-central1/resourcePolicies/tpu7x-840412-pol`,
	} {
		if isGCloudNotFound(stderr) {
			t.Errorf("isGCloudNotFound(%q) = true, want false", stderr)
		}
	}
	if isGCloudUnauthenticated(`Failed to retrieve http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token Status: 503`) {
		t.Errorf("transient metadata 503 must not be classified as unauthenticated")
	}
}

func TestInitialize_GCloudFallbackMissingBinaryAndUnauth(t *testing.T) {
	t.Run("missing gcloud preserves 401 and expired-ADC causes without hiding bare bypass", func(t *testing.T) {
		execMissing := shell.CommandResult{ExitCode: -1, Err: errors.New(`exec: "gcloud": executable file not found in $PATH`)}
		cases := []struct {
			name      string
			apiErr    error
			wantSub   string
			forbidSub string
		}{
			{
				name:    "401 API status",
				apiErr:  errors.Join(errGKEAPIFallbackToGCloud, &gkeAPIStatusError{StatusCode: http.StatusUnauthorized, Message: "invalid credentials"}),
				wantSub: "HTTP 401: invalid credentials",
			},
			{
				name:      "expired ADC token",
				apiErr:    errors.Join(errGKEAPIFallbackToGCloud, errors.New("oauth2: cannot fetch token: invalid_grant")),
				wantSub:   "invalid_grant",
				forbidSub: errGKEAPIFallbackToGCloud.Error(),
			},
			{
				name:      "bare config bypass",
				apiErr:    errGKEAPIFallbackToGCloud,
				wantSub:   "executable file not found",
				forbidSub: "fallback is unavailable",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				mockExec := NewMockExecutor(map[string][]shell.CommandResult{
					"gcloud container clusters describe ": {execMissing},
				})
				orc := newTestGKEOrchestrator(mockExec)
				orc.clusterDescriber = fakeClusterDescriber{
					fn: func(_ context.Context, _, _, _ string) ([]byte, error) { return nil, tc.apiErr },
				}
				_, err := orc.Initialize("my-cluster", "us-central1-a", "my-project")
				if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
					t.Fatalf("Initialize() err = %v, want substring %q", err, tc.wantSub)
				}
				if tc.forbidSub != "" && strings.Contains(err.Error(), tc.forbidSub) {
					t.Errorf("Initialize() err = %v, must not contain %q", err, tc.forbidSub)
				}
			})
		}
	})

	t.Run("gcloud unauth on zonal location skips redundant regional retry", func(t *testing.T) {
		mockExec := NewMockExecutor(map[string][]shell.CommandResult{
			"gcloud container clusters describe ": {{ExitCode: 1, Stderr: "ERROR: (gcloud.container.clusters.describe) You do not currently have an active account selected."}},
		})
		orc := newTestGKEOrchestrator(mockExec)
		orc.clusterDescriber = fakeClusterDescriber{
			fn: func(_ context.Context, _, _, _ string) ([]byte, error) { return nil, errGKEAPIFallbackToGCloud },
		}
		_, err := orc.Initialize("my-cluster", "us-central1-a", "my-project")
		if err == nil || !strings.Contains(err.Error(), "active account") {
			t.Fatalf("Initialize() err = %v, want unauth error", err)
		}
		if len(mockExec.calls) != 1 {
			t.Errorf("gcloud calls = %d (%v), want 1 (no regional retry on unauth)", len(mockExec.calls), mockExec.calls)
		}
	})
}

func TestClusterDescriber_TransientRetries(t *testing.T) {
	t.Run("retries 503 and 429 and succeeds on third attempt", func(t *testing.T) {
		var attempts atomic.Int32
		var delays []time.Duration
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			switch attempts.Add(1) {
			case 1:
				w.WriteHeader(http.StatusServiceUnavailable)
			case 2:
				w.WriteHeader(http.StatusTooManyRequests)
			default:
				_, _ = w.Write([]byte(`{"name":"my-cluster"}`))
			}
		}))
		t.Cleanup(srv.Close)

		d := newTestHTTPDescriber(t, srv, nil)
		d.retrySleep = func(_ context.Context, delay time.Duration) error {
			delays = append(delays, delay)
			return nil
		}
		body, err := d.DescribeCluster(context.Background(), "proj", "us-central1", "my-cluster")
		if err != nil || string(body) != `{"name":"my-cluster"}` {
			t.Fatalf("DescribeCluster() = (%q, %v), want success after retries", string(body), err)
		}
		if attempts.Load() != 3 || len(delays) != 2 || delays[0] != 250*time.Millisecond || delays[1] != 500*time.Millisecond {
			t.Errorf("attempts=%d delays=%v, want 3 attempts with [250ms 500ms]", attempts.Load(), delays)
		}
	})
}

func TestClusterDescriber_RetryStopsAndCancels(t *testing.T) {
	t.Run("stops after max attempts on persistent 503 and does not retry auth errors", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			attempts.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"message":"temporarily unavailable"}}`))
		}))
		t.Cleanup(srv.Close)

		d := newTestHTTPDescriber(t, srv, nil)
		if _, err := d.DescribeCluster(context.Background(), "proj", "us-central1", "c"); !isGKEAPIStatus(err, http.StatusServiceUnavailable) {
			t.Fatalf("err = %v, want 503", err)
		}
		if attempts.Load() != googleRESTMaxAttempts {
			t.Errorf("attempts = %d, want %d", attempts.Load(), googleRESTMaxAttempts)
		}

		var transportAttempts atomic.Int32
		d2 := &defaultGKEClusterDescriber{googleRESTClient: googleRESTClient{
			httpClient: &http.Client{Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				if transportAttempts.Add(1) == 1 {
					return nil, io.ErrUnexpectedEOF
				}
				return nil, &oauth2.RetrieveError{ErrorCode: "invalid_grant"}
			})},
			endpoint:        "https://container.googleapis.com",
			getenv:          func(string) string { return "" },
			gcloudConfigDir: func() string { return t.TempDir() },
			retrySleep:      func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
		}}
		if _, err := d2.DescribeCluster(context.Background(), "proj", "us-central1", "c"); !errors.Is(err, errGKEAPIFallbackToGCloud) {
			t.Fatalf("err = %v, want fallback on RetrieveError", err)
		}
		if transportAttempts.Load() != 2 {
			t.Errorf("transportAttempts = %d, want 2 (retried UnexpectedEOF, stopped on RetrieveError)", transportAttempts.Load())
		}
	})

	t.Run("aborts backoff immediately when context is canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
			cancel()
		}))
		t.Cleanup(srv.Close)

		d := newTestHTTPDescriber(t, srv, nil)
		d.retrySleep = nil // exercise real sleepWithContext
		if _, err := d.DescribeCluster(ctx, "proj", "us-central1", "c"); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	})
}

func TestClusterDescriber_RetryErrorClassification(t *testing.T) {
	cases := []struct {
		name         string
		transportErr error
		wantAttempts int32
	}{
		{
			name:         "x509 UnknownAuthorityError stops after 1 attempt",
			transportErr: x509.UnknownAuthorityError{},
			wantAttempts: 1,
		},
		{
			name:         "proxyconnect wrapping x509 error stops after 1 attempt",
			transportErr: &net.OpError{Op: "proxyconnect", Net: "tcp", Err: &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}},
			wantAttempts: 1,
		},
		{
			name:         "TLS remote error alert inside OpError stops after 1 attempt",
			transportErr: &net.OpError{Op: "remote error", Net: "tcp", Err: errors.New("tls: bad certificate")},
			wantAttempts: 1,
		},
		{
			name:         "permanent DNS error inside OpError stops after 1 attempt",
			transportErr: &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "no such host", IsNotFound: true}},
			wantAttempts: 1,
		},
		{
			name:         "permanent non-network error stops after 1 attempt",
			transportErr: errors.New(`unsupported protocol scheme "ftp"`),
			wantAttempts: 1,
		},
		{
			name:         "temporary DNS error inside OpError retries and recovers",
			transportErr: &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "server misbehaving", IsTemporary: true}},
			wantAttempts: 2,
		},
		{
			name:         "DNS timeout inside OpError retries and recovers",
			transportErr: &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "i/o timeout", IsTimeout: true}},
			wantAttempts: 2,
		},
		{
			name:         "transient net.OpError retries and recovers",
			transportErr: &net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset by peer")},
			wantAttempts: 2,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			d := &defaultGKEClusterDescriber{googleRESTClient: googleRESTClient{
				httpClient: &http.Client{Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
					if attempts.Add(1) == 1 {
						return nil, tc.transportErr
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(`{"name":"ok"}`)),
					}, nil
				})},
				endpoint:        "https://container.googleapis.com",
				getenv:          func(string) string { return "" },
				gcloudConfigDir: func() string { return t.TempDir() },
				retrySleep:      func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
			}}
			_, err := d.DescribeCluster(context.Background(), "proj", "us-central1", "c")
			if tc.wantAttempts == 1 && (err == nil || errors.Is(err, errGKEAPIFallbackToGCloud)) {
				t.Fatalf("DescribeCluster() err = %v, want direct permanent error (not auth fallback)", err)
			}
			if tc.wantAttempts > 1 && err != nil {
				t.Fatalf("DescribeCluster() err = %v, want recovery on retry", err)
			}
			if got := attempts.Load(); got != tc.wantAttempts {
				t.Errorf("attempts = %d, want %d", got, tc.wantAttempts)
			}
		})
	}
}

func TestClusterDescriber_DoesNotFollowRedirects(t *testing.T) {
	var redirectTargetHits atomic.Int32
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirectTargetHits.Add(1)
		_, _ = w.Write([]byte(`{"name":"spoofed"}`))
	}))
	t.Cleanup(targetSrv.Close)

	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetSrv.URL+"/steal", http.StatusFound)
	}))
	t.Cleanup(redirectSrv.Close)

	origCheckRedirect := redirectSrv.Client().CheckRedirect
	d := newTestHTTPDescriber(t, redirectSrv, nil)
	_, err := d.DescribeCluster(context.Background(), "proj", "us-central1", "c")
	if !isGKEAPIStatus(err, http.StatusFound) {
		t.Fatalf("DescribeCluster() err = %v, want HTTP 302 status error", err)
	}
	if redirectTargetHits.Load() != 0 {
		t.Errorf("redirect target hits = %d, want 0", redirectTargetHits.Load())
	}
	if (origCheckRedirect == nil) != (redirectSrv.Client().CheckRedirect == nil) {
		t.Error("clientAndEndpointFor mutated injected *http.Client CheckRedirect in place")
	}
}

func TestInitialize_GCloudUnauthPreservesADCCause(t *testing.T) {
	mockExec := NewMockExecutor(map[string][]shell.CommandResult{
		"gcloud container clusters describe ": {{ExitCode: 1, Stderr: "ERROR: (gcloud.container.clusters.describe) You do not currently have an active account selected."}},
	})
	orc := newTestGKEOrchestrator(mockExec)
	orc.clusterDescriber = fakeClusterDescriber{
		fn: func(_ context.Context, _, _, _ string) ([]byte, error) {
			return nil, errors.Join(errGKEAPIFallbackToGCloud, &gkeAPIStatusError{StatusCode: http.StatusUnauthorized, Message: "invalid credentials"})
		},
	}
	_, err := orc.Initialize("my-cluster", "us-central1-a", "my-project")
	if err == nil || !strings.Contains(err.Error(), "HTTP 401: invalid credentials") || !strings.Contains(err.Error(), "active account") {
		t.Fatalf("Initialize() err = %v, want both ADC 401 cause and gcloud active account message", err)
	}
	if len(mockExec.calls) != 1 {
		t.Errorf("gcloud calls = %d, want 1", len(mockExec.calls))
	}
}

func TestInitialize_GCloudUnauthRegionalFallbackAndAuthenticated404(t *testing.T) {
	t.Run("regional fallback leg preserves ADC 401 when gcloud is unauthenticated", func(t *testing.T) {
		mockExec := NewMockExecutor(map[string][]shell.CommandResult{
			"gcloud container clusters describe my-cluster --location us-central1-a ": {{ExitCode: 1, Stderr: "ERROR: (gcloud.container.clusters.describe) ResponseError: code=404, message=Not found"}},
			"gcloud container clusters describe my-cluster --location us-central1 ":   {{ExitCode: 1, Stderr: "ERROR: (gcloud.container.clusters.describe) You do not currently have an active account selected."}},
		})
		orc := newTestGKEOrchestrator(mockExec)
		orc.clusterDescriber = fakeClusterDescriber{
			fn: func(_ context.Context, _, location, _ string) ([]byte, error) {
				if location == "us-central1-a" {
					return nil, &gkeAPIStatusError{StatusCode: http.StatusNotFound, Message: "zone not found"}
				}
				return nil, errors.Join(errGKEAPIFallbackToGCloud, &gkeAPIStatusError{StatusCode: http.StatusUnauthorized, Message: "invalid credentials"})
			},
		}
		_, err := orc.Initialize("my-cluster", "us-central1-a", "my-project")
		if err == nil || !strings.Contains(err.Error(), "HTTP 401: invalid credentials") || !strings.Contains(err.Error(), "active account") {
			t.Fatalf("Initialize() err = %v, want both ADC 401 and active account message", err)
		}
	})

	t.Run("authenticated gcloud 404 after ADC 401 does not prepend stale ADC cause", func(t *testing.T) {
		mockExec := NewMockExecutor(map[string][]shell.CommandResult{
			"gcloud container clusters describe ": {{ExitCode: 1, Stderr: "ERROR: (gcloud.container.clusters.describe) ResponseError: code=404, message=Not found"}},
		})
		orc := newTestGKEOrchestrator(mockExec)
		orc.clusterDescriber = fakeClusterDescriber{
			fn: func(_ context.Context, _, _, _ string) ([]byte, error) {
				return nil, errors.Join(errGKEAPIFallbackToGCloud, &gkeAPIStatusError{StatusCode: http.StatusUnauthorized, Message: "invalid credentials"})
			},
		}
		_, err := orc.Initialize("my-cluster", "us-central1", "my-project")
		if err == nil || !strings.Contains(err.Error(), "Not found") || strings.Contains(err.Error(), "HTTP 401") {
			t.Fatalf("Initialize() err = %v, want plain gcloud 404 without stale ADC 401", err)
		}
	})
}
