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
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator/internal/k8stest"
	"hpc-toolkit/pkg/shell"

	"golang.org/x/oauth2"
	"google.golang.org/api/option"
)

type fakeClusterDescriber struct {
	fn func(ctx context.Context, projectID, location, clusterName string) ([]byte, error)
}

func (f fakeClusterDescriber) describeCluster(ctx context.Context, projectID, location, clusterName string) ([]byte, error) {
	return f.fn(ctx, projectID, location, clusterName)
}

func newTestHTTPDescriber(t *testing.T, srv *httptest.Server, env map[string]string) *defaultGKEClusterDescriber {
	t.Helper()
	return &defaultGKEClusterDescriber{googleRESTClient: newTestGoogleRESTClient(t, srv, env)}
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

	mockExec := k8stest.NewMockExecutor(nil)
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
	if len(mockExec.Calls) != 0 {
		t.Errorf("expected 0 gcloud subprocess calls, got %v", mockExec.Calls)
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

	mockExec := k8stest.NewMockExecutor(nil)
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
	if len(mockExec.Calls) != 0 {
		t.Errorf("expected 0 gcloud calls on in-process regional fallback, got %v", mockExec.Calls)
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
		mockExec := k8stest.NewMockExecutor(nil)
		orc := newTestGKEOrchestrator(mockExec)
		orc.clusterDescriber = newTestHTTPDescriber(t, srv, nil)

		_, err := orc.Initialize("missing-cluster", "us-central1-a", "my-project")
		if err == nil || !strings.Contains(err.Error(), "fallback region us-central1") || !strings.Contains(err.Error(), "cluster does not exist") {
			t.Fatalf("Initialize() err = %v, want zone+region 404 error", err)
		}
		if len(mockExec.Calls) != 0 {
			t.Errorf("404 must not invoke gcloud fallback, got %v", mockExec.Calls)
		}
	})

	t.Run("regional location 404", func(t *testing.T) {
		mockExec := k8stest.NewMockExecutor(nil)
		orc := newTestGKEOrchestrator(mockExec)
		orc.clusterDescriber = newTestHTTPDescriber(t, srv, nil)

		_, err := orc.Initialize("missing-cluster", "us-central1", "my-project")
		if err == nil || !strings.Contains(err.Error(), "failed to describe GKE cluster missing-cluster") {
			t.Fatalf("Initialize() err = %v, want describe error", err)
		}
		if len(mockExec.Calls) != 0 {
			t.Errorf("regional 404 must not invoke gcloud fallback, got %v", mockExec.Calls)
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

			mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
				"gcloud container clusters describe": {{ExitCode: 0, Stdout: `{"locations":["us-central1-a"]}`}},
			})
			orc := newTestGKEOrchestrator(mockExec)
			orc.clusterDescriber = newTestHTTPDescriber(t, srv, nil)

			loc, err := orc.Initialize("my-cluster", "us-central1-a", "my-project")
			if err != nil {
				t.Fatalf("Initialize() err = %v, want gcloud fallback success", err)
			}
			if loc != "us-central1-a" || len(mockExec.Calls) != 1 {
				t.Errorf("loc=%q calls=%v, want us-central1-a and 1 gcloud call", loc, mockExec.Calls)
			}
		})
	}

	t.Run("403 from both API and gcloud preserves roles/container.viewer guidance", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"message":"forbidden"}}`))
		}))
		t.Cleanup(srv.Close)

		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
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

		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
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
			Transport: k8stest.RoundTripFunc(func(_ *http.Request) (*http.Response, error) {
				return nil, &oauth2.RetrieveError{ErrorCode: "invalid_grant", ErrorDescription: "Token has been expired or revoked."}
			}),
		}
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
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
		if loc != "us-central1-a" || len(mockExec.Calls) != 1 {
			t.Errorf("loc=%q calls=%v, want fallback to gcloud", loc, mockExec.Calls)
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
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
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
		if loc != "us-central1-a" || len(mockExec.Calls) != 1 {
			t.Errorf("loc=%q calls=%v, want us-central1-a and 1 gcloud call", loc, mockExec.Calls)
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
				mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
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

		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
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

		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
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

		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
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

func TestInitialize_InProcessContainerAPI_TimeoutDoesNotRetryViaGCloud(t *testing.T) {
	t.Run("primary timeout", func(t *testing.T) {
		mockExec := k8stest.NewMockExecutor(nil)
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
		if len(mockExec.Calls) != 0 {
			t.Errorf("timeout must not burn another timeout in gcloud, got %v", mockExec.Calls)
		}
	})

	t.Run("regional fallback timeout", func(t *testing.T) {
		mockExec := k8stest.NewMockExecutor(nil)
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
		if len(mockExec.Calls) != 0 {
			t.Errorf("regional timeout must not invoke gcloud, got %v", mockExec.Calls)
		}
	})
}

func TestClusterDescriber_EndpointOverrideAndPathEscaping(t *testing.T) {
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
		if _, err := d.describeCluster(context.Background(), "p", "us-central1-a", "c"); err != nil {
			t.Fatalf("describeCluster() err = %v", err)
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
		if _, err := d.describeCluster(context.Background(), "org:proj", "us-central1-a", "my cluster"); err != nil {
			t.Fatalf("describeCluster() err = %v", err)
		}
		if gotEscaped != "/v1/projects/org:proj/locations/us-central1-a/clusters/my%20cluster" {
			t.Errorf("EscapedPath() = %q, want escaped path", gotEscaped)
		}
	})
}

func TestInitialize_RegionalFallbackErrorsAndLogging(t *testing.T) {
	t.Run("regional non-404 API error is surfaced instead of zone 404", func(t *testing.T) {
		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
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
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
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
		if len(mockExec.Calls) != 2 {
			t.Fatalf("gcloud calls = %d (%v), want 2 (zone 404 then regional 403)", len(mockExec.Calls), mockExec.Calls)
		}
		if count := strings.Count(infoLogs, "Trying fallback to region us-central1"); count != 1 {
			t.Errorf("zone-to-region fallback logged %d times, want 1:\n%s", count, infoLogs)
		}
	})
}

func TestInitialize_SliceControllerAddon(t *testing.T) {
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

	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	orc.clusterDescriber = newTestHTTPDescriber(t, srv, nil)
	if _, err := orc.Initialize("ds-cluster", "us-central1-a", "my-project"); err != nil {
		t.Fatalf("Initialize() err = %v", err)
	}
	if !orc.hasSliceControllerAddon() {
		t.Errorf("expected hasSliceControllerAddon() = true after unmarshaling addonsConfig.sliceControllerConfig.enabled")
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
				mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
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
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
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
		if len(mockExec.Calls) != 1 {
			t.Errorf("gcloud calls = %d (%v), want 1 (no regional retry on unauth)", len(mockExec.Calls), mockExec.Calls)
		}
	})
}

func TestInitialize_GCloudFallbackADCCause(t *testing.T) {
	adc401 := errors.Join(errGKEAPIFallbackToGCloud, &gkeAPIStatusError{StatusCode: http.StatusUnauthorized, Message: "invalid credentials"})
	gcloudUnauth := shell.CommandResult{ExitCode: 1, Stderr: "ERROR: (gcloud.container.clusters.describe) You do not currently have an active account selected."}
	gcloud404 := shell.CommandResult{ExitCode: 1, Stderr: "ERROR: (gcloud.container.clusters.describe) ResponseError: code=404, message=Not found"}

	for _, tc := range []struct {
		name         string
		location     string
		responses    map[string][]shell.CommandResult
		zone404First bool
		wantSubstrs  []string
		forbidSubstr string
		wantCalls    int
	}{
		{
			name:        "zonal unauth preserves ADC 401 cause",
			location:    "us-central1-a",
			responses:   map[string][]shell.CommandResult{"gcloud container clusters describe ": {gcloudUnauth}},
			wantSubstrs: []string{"HTTP 401: invalid credentials", "active account"},
			wantCalls:   1,
		},
		{
			name:         "regional fallback leg preserves ADC 401 when gcloud is unauthenticated",
			location:     "us-central1-a",
			zone404First: true,
			responses: map[string][]shell.CommandResult{
				"gcloud container clusters describe my-cluster --location us-central1-a ": {gcloud404},
				"gcloud container clusters describe my-cluster --location us-central1 ":   {gcloudUnauth},
			},
			wantSubstrs: []string{"HTTP 401: invalid credentials", "active account"},
		},
		{
			name:         "authenticated gcloud 404 after ADC 401 does not prepend stale ADC cause",
			location:     "us-central1",
			responses:    map[string][]shell.CommandResult{"gcloud container clusters describe ": {gcloud404}},
			wantSubstrs:  []string{"Not found"},
			forbidSubstr: "HTTP 401",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mockExec := k8stest.NewMockExecutor(tc.responses)
			orc := newTestGKEOrchestrator(mockExec)
			orc.clusterDescriber = fakeClusterDescriber{
				fn: func(_ context.Context, _, location, _ string) ([]byte, error) {
					if tc.zone404First && location == "us-central1-a" {
						return nil, &gkeAPIStatusError{StatusCode: http.StatusNotFound, Message: "zone not found"}
					}
					return nil, adc401
				},
			}
			_, err := orc.Initialize("my-cluster", tc.location, "my-project")
			if err == nil {
				t.Fatalf("Initialize() err = nil, want substrings %v", tc.wantSubstrs)
			}
			for _, want := range tc.wantSubstrs {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("Initialize() err = %v, want substring %q", err, want)
				}
			}
			if tc.forbidSubstr != "" && strings.Contains(err.Error(), tc.forbidSubstr) {
				t.Errorf("Initialize() err = %v, did not want substring %q", err, tc.forbidSubstr)
			}
			if tc.wantCalls > 0 && len(mockExec.Calls) != tc.wantCalls {
				t.Errorf("gcloud calls = %d, want %d", len(mockExec.Calls), tc.wantCalls)
			}
		})
	}
}

func TestHandleGCloudDescribeExecOrAuthErr_MetadataServer403(t *testing.T) {
	metadata403 := shell.CommandResult{
		ExitCode: 1,
		Stderr:   "ERROR: (gcloud.container.clusters.describe) Could not fetch URL http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token: 403 Forbidden",
	}

	t.Run("without in-process 403 reports unauth instead of roles/container.viewer", func(t *testing.T) {
		inProcessErr := errors.Join(errGKEAPIFallbackToGCloud, &gkeAPIStatusError{StatusCode: http.StatusUnauthorized, Message: "invalid credentials"})
		err := handleGCloudDescribeExecOrAuthErr(metadata403, "my-cluster", "'us-central1-a'", "my-project", inProcessErr)
		if err == nil {
			t.Fatalf("expected error, got nil")
		}
		if strings.Contains(err.Error(), "roles/container.viewer") {
			t.Errorf("metadata-server 403 misclassified as missing roles/container.viewer: %v", err)
		}
		if !strings.Contains(err.Error(), "computeMetadata") || !strings.Contains(err.Error(), "HTTP 401: invalid credentials") {
			t.Errorf("err = %v, want formatGCloudUnauthErr output with ADC cause and metadata stderr", err)
		}
	})

	t.Run("with in-process 403 preserves roles/container.viewer guidance", func(t *testing.T) {
		inProcessErr := errors.Join(errGKEAPIFallbackToGCloud, &gkeAPIStatusError{StatusCode: http.StatusForbidden, Message: "forbidden"})
		err := handleGCloudDescribeExecOrAuthErr(metadata403, "my-cluster", "'us-central1-a'", "my-project", inProcessErr)
		if err == nil || !strings.Contains(err.Error(), "roles/container.viewer") {
			t.Fatalf("err = %v, want roles/container.viewer permission error", err)
		}
	})

	t.Run("cluster or project named tpu-403 returning 404 is not misclassified as Permission Denied", func(t *testing.T) {
		notFound403Name := shell.CommandResult{
			ExitCode: 1,
			Stderr:   "ERROR: (gcloud.container.clusters.describe) ResponseError: code=404, message=Not found: projects/tpu-403/locations/us-central1-a/clusters/tpu-403.",
		}
		if err := handleGCloudDescribeExecOrAuthErr(notFound403Name, "tpu-403", "'us-central1-a'", "tpu-403", nil); err != nil {
			t.Fatalf("handleGCloudDescribeExecOrAuthErr(404 for tpu-403) = %v, want nil (not Permission Denied)", err)
		}
	})
}
