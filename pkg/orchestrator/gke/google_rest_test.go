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
	"fmt"
	"hpc-toolkit/pkg/orchestrator/internal/k8stest"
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

	"golang.org/x/oauth2"
	"google.golang.org/api/option"
)

func newTestGoogleRESTClient(t *testing.T, srv *httptest.Server, env map[string]string) googleRESTClient {
	t.Helper()
	t.Setenv("GOOGLE_API_USE_CLIENT_CERTIFICATE", "false")
	t.Setenv("GOOGLE_API_USE_MTLS_ENDPOINT", "")
	t.Setenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN", "")
	emptyCfgDir := t.TempDir()
	return googleRESTClient{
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
	}
}

func TestNormalizeAPIEndpoint(t *testing.T) {
	t.Parallel()
	for _, tc := range [][3]string{
		{"https://container.googleapis.com/", "/v1", "https://container.googleapis.com"},
		{"https://container.googleapis.com/v1/", "/v1", "https://container.googleapis.com"},
		{"https://container-override.example.com/v1", "/v1", "https://container-override.example.com"},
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

func TestHasIncompatibleEndpointOverridePath(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		raw        string
		pathPrefix string
		want       bool
	}{
		{"", "/compute/v1", false},
		{"https://compute.example/", "/compute/v1", false},
		{"https://compute.example/compute/v1/", "/compute/v1", false},
		{"https://proxy.example/p/compute/v1/", "/compute/v1", false},
		{"https://compute.example/compute/beta/", "/compute/v1", true},
		{"https://compute.example/compute/v1/?a=1", "/compute/v1", true},
		{"https://compute.example/compute/v1/?", "/compute/v1", true},
		{"https://compute.example/compute/v1/#frag", "/compute/v1", true},
		{"https://compute.example/compute/v1/#", "/compute/v1", true},
		{"://bad", "/compute/v1", true},
		{"https://container.example/v1beta1/", "/v1", true},
		{"https://container.example/v1/", "/v1", false},
	} {
		if got := hasIncompatibleEndpointOverridePath(tc.raw, tc.pathPrefix); got != tc.want {
			t.Errorf("hasIncompatibleEndpointOverridePath(%q, %q) = %v, want %v", tc.raw, tc.pathPrefix, got, tc.want)
		}
	}
}

func TestIsGCloudNotFoundAndMetadataAuthError(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		stderr       string
		wantUnauth   bool
		wantNotFound bool
	}{
		{"http 404 colon", "HTTPError 404: resource missing", false, true},
		{"http 404 parens", "error (404) reading policy", false, true},
		{"http 404 equals", "ResponseError: status=404", false, true},
		{"not found text", "The resource 'projects/p/regions/r/resourcePolicies/x' was not found", false, true},
		{"NOT_FOUND code", "reason: NOT_FOUND", false, true},
		{"project number containing 404", "project 1240456 permission error", false, false},
		{"resource path containing 404 digits", "ERROR: 503 backend error for projects/my-proj-404/regions/us-central1/resourcePolicies/tpu7x-840412-pol", false, false},
		{"metadata 404 is unauth not not-found", "http://metadata.google.internal/computeMetadata/v1/token Status: 404", true, false},
		{"metadata 404 with scopes response", `Failed to retrieve http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token Status: 404 Response: "No service account scopes specified."`, true, false},
		{"metadata IP with port 80 404", "Failed to retrieve http://169.254.169.254:80/computeMetadata/v1/instance/service-accounts/default/token Status: 404", true, false},
		{"metadata 401 is unauth", "http://169.254.169.254/computeMetadata/v1/token Status: 401", true, false},
		{"metadata 403 is unauth", "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token Status: 403 Forbidden", true, false},
		{"metadata permission denied is unauth", "http://metadata.google.internal/computeMetadata/v1/token permission denied", true, false},
		{"metadata unauthorized text", "http://metadata.google.internal/computeMetadata/v1/token unauthorized", true, false},
		{"metadata no service account", "http://metadata.google.internal/computeMetadata/v1/token no service account", true, false},
		{"metadata 503 is neither", "http://metadata.google.internal/computeMetadata/v1/token Status: 503", false, false},
		{"metadata 503 with 401 digits is neither", "http://metadata.google.internal/computeMetadata/v1/token Status: 503 error_id=94012", false, false},
		{"compute API 403 is not unauth", "ERROR: HTTPError 403: Required 'compute.resourcePolicies.get' permission", false, false},
		{"unauth with not found phrase", "You do not currently have an active account selected. Token file not found.", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsGCloudUnauthenticated(tc.stderr); got != tc.wantUnauth {
				t.Errorf("IsGCloudUnauthenticated(%q) = %v, want %v", tc.stderr, got, tc.wantUnauth)
			}
			if got := isGCloudNotFound(tc.stderr); got != tc.wantNotFound {
				t.Errorf("isGCloudNotFound(%q) = %v, want %v", tc.stderr, got, tc.wantNotFound)
			}
		})
	}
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

func TestGoogleRESTClient_BypassEnvVars(t *testing.T) {
	for _, key := range gcloudBypassEnvVars {
		t.Run(key, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				t.Errorf("in-process API must be bypassed when %s is set", key)
				w.WriteHeader(http.StatusInternalServerError)
			}))
			t.Cleanup(srv.Close)

			c := newTestGoogleRESTClient(t, srv, map[string]string{key: "override-value"})
			_, err := c.getREST(context.Background(), containerRESTSpec, "/test")
			if !errors.Is(err, errGKEAPIFallbackToGCloud) {
				t.Fatalf("getREST with %s set: err = %v, want errGKEAPIFallbackToGCloud", key, err)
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

			c := newTestGoogleRESTClient(t, srv, map[string]string{key: "true"})
			_, err := c.getREST(context.Background(), containerRESTSpec, "/test")
			if !errors.Is(err, errGKEAPIFallbackToGCloud) {
				t.Fatalf("getREST with %s=true: err = %v, want errGKEAPIFallbackToGCloud", key, err)
			}
		})
		t.Run(key+"_false_does_not_bypass", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{}`))
			}))
			t.Cleanup(srv.Close)

			c := newTestGoogleRESTClient(t, srv, map[string]string{key: "false"})
			if _, err := c.getREST(context.Background(), containerRESTSpec, "/test"); err != nil {
				t.Fatalf("getREST with %s=false: err = %v, want nil", key, err)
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
		service    string
		want       bool
	}{
		{name: "empty gcloud dir", service: "container", want: false},
		{
			name:    "default project and standard universe domain",
			cfgName: "default",
			content: "# comment\n[core]\nproject = my-proj\nuniverse_domain = googleapis.com\n[context_aware]\nuse_client_certificate = false\n",
			service: "container",
			want:    false,
		},
		{
			name:    "container api endpoint override matches container",
			cfgName: "default",
			content: "[api_endpoint_overrides]\ncontainer = https://container-override.example.com/\n",
			service: "container",
			want:    true,
		},
		{
			name:    "container api endpoint override does not match compute",
			cfgName: "default",
			content: "[api_endpoint_overrides]\ncontainer = https://container-override.example.com/\n",
			service: "compute",
			want:    false,
		},
		{
			name:    "compute api endpoint override matches compute",
			cfgName: "default",
			content: "[api_endpoint_overrides]\ncompute = https://compute.example/compute/v1/\n",
			service: "compute",
			want:    true,
		},
		{
			name:    "compute api endpoint override does not match container",
			cfgName: "default",
			content: "[api_endpoint_overrides]\ncompute = https://compute.example/compute/v1/\n",
			service: "container",
			want:    false,
		},
		{
			name:    "non-default universe domain",
			cfgName: "default",
			content: "[core]\nuniverse_domain = partner.goog\n",
			service: "container",
			want:    true,
		},
		{
			name:    "service account impersonation",
			cfgName: "default",
			content: "[auth]\nimpersonate_service_account = bot@proj.iam.gserviceaccount.com\n",
			service: "container",
			want:    true,
		},
		{
			name:    "credential file override",
			cfgName: "default",
			content: "[auth]\ncredential_file_override = /tmp/creds.json\n",
			service: "container",
			want:    true,
		},
		{
			name:    "access token file override",
			cfgName: "default",
			content: "[auth]\naccess_token_file = /tmp/token.txt\n",
			service: "container",
			want:    true,
		},
		{
			name:    "token host override",
			cfgName: "default",
			content: "[auth]\ntoken_host = https://psc-oauth.example.com/token\n",
			service: "container",
			want:    true,
		},
		{
			name:    "disable ssl validation enabled",
			cfgName: "default",
			content: "[auth]\ndisable_ssl_validation = true\n",
			service: "container",
			want:    true,
		},
		{
			name:    "disable ssl validation false ignored",
			cfgName: "default",
			content: "[auth]\ndisable_ssl_validation = false\n",
			service: "container",
			want:    false,
		},
		{
			name:    "disable credentials enabled",
			cfgName: "default",
			content: "[auth]\ndisable_credentials = true\n",
			service: "container",
			want:    true,
		},
		{
			name:    "custom ca certs file",
			cfgName: "default",
			content: "[core]\ncustom_ca_certs_file = /etc/ssl/custom-ca.pem\n",
			service: "container",
			want:    true,
		},
		{
			name:    "proxy address",
			cfgName: "default",
			content: "[proxy]\naddress = 127.0.0.1\n",
			service: "container",
			want:    true,
		},
		{
			name:    "proxy type",
			cfgName: "default",
			content: "[proxy]\ntype = http\n",
			service: "container",
			want:    true,
		},
		{
			name:    "billing quota project",
			cfgName: "default",
			content: "[billing]\nquota_project = billing-proj\n",
			service: "container",
			want:    true,
		},
		{
			name:    "context aware client certificate enabled",
			cfgName: "default",
			content: "[context_aware]\nuse_client_certificate = true\n",
			service: "container",
			want:    true,
		},
		{
			name:       "non-default active configuration with override",
			activeName: "staging\n",
			cfgName:    "staging",
			content:    "[api_endpoint_overrides]\ncontainer = https://container-override.example.com/\n",
			service:    "container",
			want:       true,
		},
		{
			name:       "path traversal in active_config fails safe",
			activeName: "../escape",
			service:    "container",
			want:       true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeCfg(t, tc.activeName, tc.cfgName, tc.content)
			if got := hasActiveGCloudConfigOverride(dir, tc.service); got != tc.want {
				t.Errorf("hasActiveGCloudConfigOverride(dir, %q) = %v, want %v", tc.service, got, tc.want)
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

func TestGoogleRESTClient_UniverseDomainAndMTLSWiring(t *testing.T) {
	t.Run("CLOUDSDK_CORE_UNIVERSE_DOMAIN resolves templated endpoint", func(t *testing.T) {
		t.Setenv("GOOGLE_API_USE_CLIENT_CERTIFICATE", "false")
		t.Setenv("GOOGLE_API_USE_MTLS_ENDPOINT", "")
		t.Setenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN", "")
		c := &googleRESTClient{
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
		}
		_, endpoint, err := c.clientAndEndpointFor(containerRESTSpec)
		if err != nil || endpoint != "https://container.example-universe.goog" {
			t.Fatalf("clientAndEndpointFor(containerRESTSpec) = (%q, %v), want https://container.example-universe.goog", endpoint, err)
		}
	})

	t.Run("GOOGLE_CLOUD_UNIVERSE_DOMAIN expands default endpoint template", func(t *testing.T) {
		t.Setenv("GOOGLE_API_USE_CLIENT_CERTIFICATE", "false")
		t.Setenv("GOOGLE_API_USE_MTLS_ENDPOINT", "")
		t.Setenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN", "env-universe.goog")
		c := &googleRESTClient{
			getenv:          func(string) string { return "" },
			gcloudConfigDir: func() string { return t.TempDir() },
			extraOpts: []option.ClientOption{
				option.WithHTTPClient(&http.Client{}),
				option.WithoutAuthentication(),
			},
		}
		_, endpoint, err := c.clientAndEndpointFor(containerRESTSpec)
		if err != nil || endpoint != "https://container.env-universe.goog" {
			t.Fatalf("clientAndEndpointFor(containerRESTSpec) = (%q, %v), want https://container.env-universe.goog", endpoint, err)
		}
	})

	t.Run("GOOGLE_API_USE_MTLS_ENDPOINT=always resolves exact container mTLS endpoint", func(t *testing.T) {
		t.Setenv("GOOGLE_API_USE_CLIENT_CERTIFICATE", "false")
		t.Setenv("GOOGLE_API_USE_MTLS_ENDPOINT", "always")
		t.Setenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN", "")
		c := &googleRESTClient{
			getenv:          func(string) string { return "" },
			gcloudConfigDir: func() string { return t.TempDir() },
			extraOpts: []option.ClientOption{
				option.WithHTTPClient(&http.Client{}),
				option.WithoutAuthentication(),
			},
		}
		_, endpoint, err := c.clientAndEndpointFor(containerRESTSpec)
		if err != nil || endpoint != "https://container.mtls.googleapis.com" {
			t.Fatalf("clientAndEndpointFor(containerRESTSpec) = (%q, %v), want https://container.mtls.googleapis.com", endpoint, err)
		}
	})

	t.Run("GOOGLE_API_USE_CLIENT_CERTIFICATE=true with synthetic cert source resolves exact mTLS endpoint hermetically", func(t *testing.T) {
		t.Setenv("GOOGLE_API_USE_CLIENT_CERTIFICATE", "true")
		t.Setenv("GOOGLE_API_USE_MTLS_ENDPOINT", "")
		t.Setenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN", "")
		c := &googleRESTClient{
			getenv:          func(string) string { return "" },
			gcloudConfigDir: func() string { return t.TempDir() },
			extraOpts: []option.ClientOption{
				option.WithClientCertSource(func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
					return &tls.Certificate{}, nil
				}),
				option.WithoutAuthentication(),
			},
		}
		_, endpoint, err := c.clientAndEndpointFor(containerRESTSpec)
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

func TestGoogleRESTClient_TransientRetries(t *testing.T) {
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

		c := newTestGoogleRESTClient(t, srv, nil)
		c.retrySleep = func(_ context.Context, delay time.Duration) error {
			delays = append(delays, delay)
			return nil
		}
		body, err := c.getREST(context.Background(), containerRESTSpec, "/test")
		if err != nil || string(body) != `{"name":"my-cluster"}` {
			t.Fatalf("getREST() = (%q, %v), want success after retries", string(body), err)
		}
		if attempts.Load() != 3 || len(delays) != 2 || delays[0] != 250*time.Millisecond || delays[1] != 500*time.Millisecond {
			t.Errorf("attempts=%d delays=%v, want 3 attempts with [250ms 500ms]", attempts.Load(), delays)
		}
	})
}

func TestGoogleRESTClient_RetryStopsOnMaxAttemptsAndAuthError(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"message":"temporarily unavailable"}}`))
	}))
	t.Cleanup(srv.Close)

	c := newTestGoogleRESTClient(t, srv, nil)
	if _, err := c.getREST(context.Background(), containerRESTSpec, "/test"); !isGKEAPIStatus(err, http.StatusServiceUnavailable) {
		t.Fatalf("err = %v, want 503", err)
	}
	if attempts.Load() != googleRESTMaxAttempts {
		t.Errorf("attempts = %d, want %d", attempts.Load(), googleRESTMaxAttempts)
	}

	var transportAttempts atomic.Int32
	c2 := &googleRESTClient{
		httpClient: &http.Client{Transport: k8stest.RoundTripFunc(func(_ *http.Request) (*http.Response, error) {
			if transportAttempts.Add(1) == 1 {
				return nil, io.ErrUnexpectedEOF
			}
			return nil, &oauth2.RetrieveError{ErrorCode: "invalid_grant"}
		})},
		endpoint:        "https://container.googleapis.com",
		getenv:          func(string) string { return "" },
		gcloudConfigDir: func() string { return t.TempDir() },
		retrySleep:      func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
	}
	if _, err := c2.getREST(context.Background(), containerRESTSpec, "/test"); !errors.Is(err, errGKEAPIFallbackToGCloud) {
		t.Fatalf("err = %v, want fallback on RetrieveError", err)
	}
	if transportAttempts.Load() != 2 {
		t.Errorf("transportAttempts = %d, want 2 (retried UnexpectedEOF, stopped on RetrieveError)", transportAttempts.Load())
	}
}

func TestGoogleRESTClient_RetryCancelsCleanly(t *testing.T) {
	t.Run("returns context.Canceled when canceled right as retryable status completes", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var attempts atomic.Int32
		c := &googleRESTClient{
			httpClient: &http.Client{Transport: k8stest.RoundTripFunc(func(_ *http.Request) (*http.Response, error) {
				attempts.Add(1)
				cancel()
				return &http.Response{
					StatusCode: http.StatusBadGateway,
					Status:     "502 Bad Gateway",
					Body:       http.NoBody,
					Header:     make(http.Header),
				}, nil
			})},
			endpoint:        "https://container.googleapis.com",
			getenv:          func(string) string { return "" },
			gcloudConfigDir: func() string { return t.TempDir() },
			retrySleep: func(context.Context, time.Duration) error {
				t.Fatal("retrySleep must not be called after context cancellation")
				return nil
			},
		}
		if _, err := c.getREST(ctx, containerRESTSpec, "/test"); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if attempts.Load() != 1 {
			t.Errorf("attempts = %d, want 1", attempts.Load())
		}
	})

	t.Run("aborts backoff immediately when context is canceled during sleep", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
			go func() {
				time.Sleep(10 * time.Millisecond)
				cancel()
			}()
		}))
		t.Cleanup(srv.Close)

		c := newTestGoogleRESTClient(t, srv, nil)
		c.retrySleep = nil // exercise real sleepWithContext
		if _, err := c.getREST(ctx, containerRESTSpec, "/test"); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	})
}

func TestGoogleRESTClient_RetryErrorClassification(t *testing.T) {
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
			c := &googleRESTClient{
				httpClient: &http.Client{Transport: k8stest.RoundTripFunc(func(_ *http.Request) (*http.Response, error) {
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
			}
			_, err := c.getREST(context.Background(), containerRESTSpec, "/test")
			if tc.wantAttempts == 1 && (err == nil || errors.Is(err, errGKEAPIFallbackToGCloud)) {
				t.Fatalf("getREST() err = %v, want direct permanent error (not auth fallback)", err)
			}
			if tc.wantAttempts > 1 && err != nil {
				t.Fatalf("getREST() err = %v, want recovery on retry", err)
			}
			if got := attempts.Load(); got != tc.wantAttempts {
				t.Errorf("attempts = %d, want %d", got, tc.wantAttempts)
			}
		})
	}
}

func TestGoogleRESTClient_DoesNotFollowRedirects(t *testing.T) {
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
	c := newTestGoogleRESTClient(t, redirectSrv, nil)
	_, err := c.getREST(context.Background(), containerRESTSpec, "/test")
	if !isGKEAPIStatus(err, http.StatusFound) {
		t.Fatalf("getREST() err = %v, want HTTP 302 status error", err)
	}
	if redirectTargetHits.Load() != 0 {
		t.Errorf("redirect target hits = %d, want 0", redirectTargetHits.Load())
	}
	if (origCheckRedirect == nil) != (redirectSrv.Client().CheckRedirect == nil) {
		t.Error("clientAndEndpointFor mutated injected *http.Client CheckRedirect in place")
	}
}

func TestIsGCloudAlreadyExists(t *testing.T) {
	cases := []struct {
		name   string
		stderr string
		want   bool
	}{
		{"409 status", "ERROR: ResponseError: code=409, message=Conflict", true},
		{"already exists phrase", "ERROR: The resource 'projects/p/regions/r/resourcePolicies/pol' already exists", true},
		{"ALREADY_EXISTS code", "status: ALREADY_EXISTS", true},
		{"number containing 409", "ERROR: project-4090 failed", false},
		{"metadata server 409", "http://metadata.google.internal/computeMetadata/v1/token: 409", false},
		{"unauthenticated", "You do not currently have an active account selected. (409)", false},
		{"unrelated error", "ERROR: permission denied", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isGCloudAlreadyExists(tc.stderr); got != tc.want {
				t.Errorf("isGCloudAlreadyExists(%q) = %v, want %v", tc.stderr, got, tc.want)
			}
		})
	}
}

func TestFormatInProcessFallbackCause_TypedUnwrap(t *testing.T) {
	if got := formatInProcessFallbackCause(nil); got != "" {
		t.Errorf("nil = %q, want empty", got)
	}
	if got := formatInProcessFallbackCause(errGKEAPIFallbackToGCloud); got != "" {
		t.Errorf("bare sentinel = %q, want empty", got)
	}
	joined := errors.Join(errGKEAPIFallbackToGCloud, errors.New("oauth2: token expired"))
	if got := formatInProcessFallbackCause(joined); got != "oauth2: token expired" {
		t.Errorf("joined = %q, want %q", got, "oauth2: token expired")
	}
	wrapped := fmt.Errorf("outer: %w", joined)
	if got := formatInProcessFallbackCause(wrapped); got != "oauth2: token expired" {
		t.Errorf("wrapped joined = %q, want %q", got, "oauth2: token expired")
	}

	secretErr := &gkeAPIStatusError{StatusCode: http.StatusUnauthorized, Message: "Authorization: Bearer tok-super-secret-value-123456"}
	if got := formatInProcessFallbackCause(secretErr); strings.Contains(got, "tok-super-secret") || !strings.Contains(got, "[REDACTED]") {
		t.Errorf("formatInProcessFallbackCause(bearer) = %q, want redacted token", got)
	}

	hugeErr := errors.New(strings.Repeat("x", 8192))
	if got := formatInProcessFallbackCause(hugeErr); !strings.HasSuffix(got, "... (truncated)") || len(got) > 4200 {
		t.Errorf("formatInProcessFallbackCause(huge) len=%d suffix=%q, want truncated <= 4200 bytes", len(got), got[max(0, len(got)-20):])
	}
}

func TestValidateEndpointOverrideURL(t *testing.T) {
	t.Parallel()
	tests := []struct {
		raw           string
		wantErrSubstr string
	}{
		{"", ""},
		{"   ", ""},
		{"https://compute.googleapis.com/compute/v1/", ""},
		{"https://compute.googleapis.com/api@v1", ""},
		{"HTTPS://container.example.com/v1", ""},
		{"http://127.0.0.1:43210", ""},
		{"http://127.0.0.1:43210/compute/v1/", ""},
		{"http://127.0.0.2:8080/compute/v1/", ""},
		{"http://[::1]:8080/v1", ""},
		{"http://localhost:8080/compute/v1", ""},
		{"http://LOCALHOST:8080", ""},
		{"https://user:pass@compute.googleapis.com/compute/v1/", "userinfo is not allowed"},
		{"https://user:pass@:443/v1", "userinfo is not allowed"},
		{"//user:pass@compute.googleapis.com/v1", "userinfo is not allowed"},
		{"user:pass@compute.googleapis.com/v1", "userinfo is not allowed"},
		{"https:/user:pass@compute.googleapis.com/v1", "userinfo is not allowed"},
		{"https://?user:pass@compute.googleapis.com", "missing host"},
		{"https://user:pass@compute.googleapis.com:badport/v1", "malformed URL"},
		{"https://user@domain.com:pass@compute.googleapis.com/v1", "userinfo is not allowed"},
		{"http://user@127.0.0.1:8080/compute/v1/", "userinfo is not allowed"},
		{"http://compute.example.com/api@v1", "plaintext http is only allowed for loopback hosts"},
		{"http://compute.example.com/compute/v1/?key=secret-token", "plaintext http is only allowed for loopback hosts"},
		{"https://compute.googleapis.com:badport/v1?access_token=secret-token", "malformed URL"},
		{"http://compute.example.com/compute/v1/", "plaintext http is only allowed for loopback hosts"},
		{"http://169.254.169.254/", "plaintext http is only allowed for loopback hosts"},
		{"http://127.0.0.1.evil.com/", "plaintext http is only allowed for loopback hosts"},
		{"http://10.0.0.1:8080/", "plaintext http is only allowed for loopback hosts"},
		{"https://:443/v1", "missing host"},
		{"compute.googleapis.com/compute/v1/", "missing URL scheme (must use https)"},
		{"compute.googleapis.com:443/compute/v1/", "missing URL scheme (must use https)"},
		{"compute.googleapis.com/r?to=https://evil.com", "missing URL scheme (must use https)"},
		{"127.0.0.1:8080/v1", "missing URL scheme (must use https)"},
		{"ftp://compute.example.com/v1", `unsupported scheme "ftp"`},
		{"ftp://compute.example.com/api@v1", `unsupported scheme "ftp"`},
		{"://bad", "missing URL scheme (must use https)"},
		{"https://compute.googleapis.com:badport/v1", "invalid port"},
	}
	for _, tc := range tests {
		err := validateEndpointOverrideURL(tc.raw, "CLOUDSDK_API_ENDPOINT_OVERRIDES_COMPUTE")
		if tc.wantErrSubstr == "" {
			if err != nil {
				t.Errorf("validateEndpointOverrideURL(%q) err = %v, want nil", tc.raw, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.wantErrSubstr) {
			t.Errorf("validateEndpointOverrideURL(%q) err = %v, want substring %q", tc.raw, err, tc.wantErrSubstr)
			continue
		}
		assertEndpointOverrideErrFormat(t, tc.raw, err)
	}
}

func assertEndpointOverrideErrFormat(t *testing.T, raw string, err error) {
	t.Helper()
	msg := err.Error()
	if strings.ContainsAny(raw, "@?#") {
		if !strings.Contains(msg, "<redacted>") {
			t.Errorf("validateEndpointOverrideURL(%q) err = %v, want <redacted>", raw, err)
		}
		for _, sensitive := range []string{"pass", "user@", "secret-token", "evil.com"} {
			if strings.Contains(raw, sensitive) && strings.Contains(msg, sensitive) {
				t.Errorf("validateEndpointOverrideURL(%q) leaked %q in error: %v", raw, sensitive, err)
			}
		}
		return
	}
	if strings.Count(msg, raw) > 1 {
		t.Errorf("validateEndpointOverrideURL(%q) repeated URL in error: %v", raw, err)
	}
}

func TestGoogleRESTClient_RejectsNonLoopbackHTTPFailClosed(t *testing.T) {
	t.Parallel()
	cfgDir := t.TempDir()
	client := &googleRESTClient{
		getenv: func(k string) string {
			switch k {
			case "CLOUDSDK_API_ENDPOINT_OVERRIDES_COMPUTE":
				return "http://compute.example.com/compute/v1/"
			case "CLOUDSDK_CORE_ACCOUNT":
				// Even when a gcloud-fallback bypass env var is set, insecure HTTP must fail closed.
				return "user@example.com"
			default:
				return ""
			}
		},
		gcloudConfigDir: func() string { return cfgDir },
	}
	_, _, err := client.clientAndEndpointFor(computeRESTSpec)
	if err == nil {
		t.Fatal("clientAndEndpointFor(http://compute.example.com) err = nil, want error")
	}
	if errors.Is(err, errGKEAPIFallbackToGCloud) {
		t.Errorf("insecure HTTP endpoint override must fail closed, not fall back to gcloud: %v", err)
	}
}
