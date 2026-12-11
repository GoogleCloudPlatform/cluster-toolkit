// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package k8s

import (
	"context"
	"errors"
	"fmt"
	"hpc-toolkit/pkg/orchestrator/internal/k8stest"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/client-go/rest"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

func TestClassifyProbeFailure(t *testing.T) {
	tests := []struct {
		stderr string
		want   ProbeOutcome
	}{
		{"Unable to connect to the server: dial tcp 203.0.113.10:443: i/o timeout", ProbeConnectivity},
		{"Unable to connect to the server: context deadline exceeded", ProbeConnectivity},
		{"The connection to the server 203.0.113.10:443 was refused - did you specify the right host or port?", ProbeConnectivity},
		{"connect: connection refused", ProbeConnectivity},
		{"Unable to connect to the server: dial tcp: lookup gke-abc.gke.goog: no such host", ProbeConnectivity},
		{"Unable to connect to the server: net/http: TLS handshake timeout", ProbeConnectivity},
		{"Unable to connect to the server: tls: failed to verify certificate: x509: certificate signed by unknown authority", ProbeConnectivity},
		{"Error from server: the server responded with the status code 431 but did not return more information", ProbeConnectivity},
		{"Request Header Fields Too Large", ProbeConnectivity},
		// Forward proxies and gateways answer for unreachable upstreams with HTTP 502/503/504 errors rather than a raw dial failure.
		{"Error from server (InternalError): an error on the server (\"<html><body>502 Bad Gateway</body></html>\") has prevented the request from succeeding", ProbeConnectivity},
		{"Error from server (ServiceUnavailable): the server is currently unable to handle the request", ProbeConnectivity},
		{"upstream service unavailable", ProbeConnectivity},
		{"Error from server (Timeout): the server was unable to return a response in the time allotted, but may still be processing the request", ProbeConnectivity},
		{"upstream gateway timeout", ProbeConnectivity},
		// Realistic multi-marker kubectl 401/exec outputs plus isolated single-marker cases so each probeAuthMarkers entry is pinned.
		{"error: You must be logged in to the server (Unauthorized)", ProbeAuth},
		{"error: You must be logged in to the server (the server has asked for the client to provide credentials)", ProbeAuth},
		{"Unable to connect to the server: getting credentials: exec: executable gke-gcloud-auth-plugin not found", ProbeAuth},
		{"Unable to connect to the server: getting credentials: exec: executable gke-gcloud-auth-plugin failed with exit code 1", ProbeAuth},
		{"Error from server: unauthorized", ProbeAuth},
		{"error: You must be logged in to the server", ProbeAuth},
		{"the server has asked for the client to provide credentials", ProbeAuth},
		{"getting credentials: exec: executable kubelogin failed with exit code 1", ProbeAuth},
		{"exec: executable gke-gcloud-auth-plugin failed with exit code 1", ProbeAuth},
		{"oauth2: cannot fetch token: 400 Bad Request", ProbeAuth},
		{`Unable to connect to the server: failed to refresh token: oauth2: "invalid_grant"`, ProbeAuth},
		{"Unable to connect to the server: No valid id-token, and cannot refresh without refresh-token", ProbeAuth},
		{"Unable to connect to the server: token response did not contain an id_token", ProbeAuth},
		{"Unable to connect to the server: could not persist new tokens: permission denied", ProbeAuth},
		{"error: The azure auth plugin has been removed.", ProbeAuth},
		{`error: No Auth Provider found for name "openstack"`, ProbeAuth},
		{`error: exec plugin: invalid apiVersion "client.authentication.k8s.io/v1alpha1"`, ProbeAuth},
		{"Unable to connect to the server: failed to refresh token: Post \"https://idp.example.com/token\": dial tcp 192.0.2.10:443: i/o timeout", ProbeConnectivity},
		{"could not get token from provider", ProbeAuth},
		{"google: could not find default credentials (application default credentials)", ProbeAuth},
		{"oauth2/google: status code 400: reauthentication required", ProbeAuth},
		{"error: unable to read certificate-authority /missing/ca.crt for local-k8s due to open /missing/ca.crt: no such file or directory", probeInvalid},
		{"error: unable to read client-cert /missing/client.crt for admin due to open /missing/client.crt: no such file or directory", probeInvalid},
		{"error: unable to read token file /missing/token: open /missing/token: no such file or directory", probeInvalid},
		{`error: error loading config file "/tmp/corrupt.yaml": yaml: line 2: did not find expected key`, probeInvalid},
		{"Error from server (Forbidden): forbidden: User cannot get path \"/version\"", ProbeForbidden},
		// GKE's DNS endpoint returns HTTP 403 when external traffic is disabled, IAM denies clusters.connect, or VPC-SC blocks access.
		{"Error from server (Forbidden): control_plane_endpoints_config.dns_endpoint_config.allow_external_traffic is disabled, external access via DNS endpoint is not allowed", ProbeConnectivity},
		{"Error from server (Forbidden): Permission 'container.googleapis.com/clusters.connect' denied on resource '//container.googleapis.com/projects/p/locations/l/clusters/c'", ProbeConnectivity},
		{"Error from server (Forbidden): Request is prohibited by organization's policy", ProbeConnectivity},
		{"Error from server (Forbidden): vpcServiceControlsUniqueIdentifier: abc123", ProbeConnectivity},
		// Forward proxy HTTP CONNECT rejection and TCP proxy dial failure are connectivity problems, not apiserver RBAC rejections.
		{"Unable to connect to the server: Forbidden", ProbeConnectivity},
		{"Unable to connect to the server: proxyconnect tcp: dial tcp 192.0.2.1:8080: i/o timeout", ProbeConnectivity},
		// Incidental substrings must not be misread as connectivity failures.
		{"mock error: unexpected command: kubectl --context c get --raw /version --request-timeout=5s", ProbeUnknown},
		{"Error from server (NotFound): pods \"worker-431-tls\" not found", ProbeUnknown},
		{"Error from server: admission webhook was refused", ProbeUnknown},
		{"something completely different", ProbeUnknown},
		{"", ProbeUnknown},
	}
	for _, tt := range tests {
		t.Run(tt.stderr, func(t *testing.T) {
			if got := classifyProbeFailure(tt.stderr); got != tt.want {
				t.Errorf("classifyProbeFailure(%q) = %v, want %v", tt.stderr, got, tt.want)
			}
		})
	}
}

func TestProbeContext_RefusesBlankContext(t *testing.T) {
	exec := k8stest.NewExactExecutor(nil)
	orc := newMockedTestClient(exec)

	outcome, stderr := orc.ProbeContext("   ")
	if outcome != probeInvalid || len(exec.Calls) != 0 || !strings.Contains(stderr, "without an explicit --context") {
		t.Fatalf("probeContext(whitespace) = (%v, %q), calls=%v; want (probeInvalid, refusal, 0 calls)", outcome, stderr, exec.Calls)
	}
}

func TestProbeContextInProcess_HTTPResponses(t *testing.T) {
	tests := []struct {
		name        string
		statusCode  int
		contentType string
		body        string
		want        ProbeOutcome
		wantCached  bool
		wantDetail  string
	}{
		{
			name:        "200 OK caches transport",
			statusCode:  http.StatusOK,
			contentType: "application/json",
			body:        `{"major":"1","minor":"32","gitVersion":"v1.32.2-gke.1"}`,
			want:        ProbeOK,
			wantCached:  true,
		},
		{
			name:        "200 OK large JSON >4KiB is not truncated into invalid JSON",
			statusCode:  http.StatusOK,
			contentType: "application/json",
			body:        `{"major":"1","minor":"32","pad":"` + strings.Repeat("a", maxProbeErrorBodyBytes+512) + `"}`,
			want:        ProbeOK,
			wantCached:  true,
		},
		{
			name:        "401 Unauthorized StatusError",
			statusCode:  http.StatusUnauthorized,
			contentType: "application/json",
			body:        `{"kind":"Status","apiVersion":"v1","status":"Failure","message":"Unauthorized","reason":"Unauthorized","code":401}`,
			want:        ProbeAuth,
		},
		{
			name:        "403 RBAC StatusError is reachable and caches transport",
			statusCode:  http.StatusForbidden,
			contentType: "application/json",
			body:        `{"kind":"Status","apiVersion":"v1","status":"Failure","message":"forbidden: User cannot get path \"/version\"","reason":"Forbidden","code":403}`,
			want:        ProbeForbidden,
			wantCached:  true,
		},
		{
			name:        "403 Google Cloud JSON clusters.connect denied is probeConnectivity via rawBody",
			statusCode:  http.StatusForbidden,
			contentType: "application/json",
			body:        `{"error":{"code":403,"message":"Permission 'container.googleapis.com/clusters.connect' denied on resource '//container.googleapis.com/projects/p/locations/l/clusters/c'"}}`,
			want:        ProbeConnectivity,
			wantDetail:  "clusters.connect",
		},
		{
			name:        "403 Google Cloud JSON external DNS traffic disabled is probeConnectivity",
			statusCode:  http.StatusForbidden,
			contentType: "application/json",
			body:        `{"error":{"code":403,"message":"control_plane_endpoints_config.dns_endpoint_config.allow_external_traffic is disabled"}}`,
			want:        ProbeConnectivity,
			wantDetail:  "allow_external_traffic",
		},
		{
			name:        "403 Google Cloud JSON VPC-SC is probeConnectivity",
			statusCode:  http.StatusForbidden,
			contentType: "application/json",
			body:        `{"error":{"code":403,"message":"Request is prohibited by organization's policy. vpcServiceControlsUniqueIdentifier: abc"}}`,
			want:        ProbeConnectivity,
			wantDetail:  "vpcServiceControlsUniqueIdentifier",
		},
		{
			name:        "403 pretty-printed multiline Google Cloud JSON preserves firstLine diagnostic",
			statusCode:  http.StatusForbidden,
			contentType: "application/json",
			body:        "{\n  \"error\": {\n    \"code\": 403,\n    \"message\": \"Permission 'container.googleapis.com/clusters.connect' denied\"\n  }\n}",
			want:        ProbeConnectivity,
			wantDetail:  "HTTP 403: Permission 'container.googleapis.com/clusters.connect' denied",
		},
		{
			name:        "403 WAF or proxy multiline HTML response summarizes HTTP status cleanly",
			statusCode:  http.StatusForbidden,
			contentType: "text/html",
			body:        "<!DOCTYPE html>\n<html>\n<body><h1>403 Forbidden</h1><p>Blocked by proxy</p></body>\n</html>",
			want:        ProbeConnectivity,
			wantDetail:  "HTTP 403 Forbidden (HTML response from proxy/gateway)",
		},
		{
			name:        "200 HTML captive portal page is rejected as probeConnectivity",
			statusCode:  http.StatusOK,
			contentType: "text/html",
			body:        "<!DOCTYPE html>\n<html><body>Sign in to SSO</body></html>",
			want:        ProbeConnectivity,
			wantDetail:  "unexpected non-JSON response from /version",
		},
		{
			name:        "200 large >4KiB non-JSON response is rejected and diagnostic capped",
			statusCode:  http.StatusOK,
			contentType: "text/plain",
			body:        strings.Repeat("x", maxProbeErrorBodyBytes+512),
			want:        ProbeConnectivity,
			wantDetail:  "unexpected non-JSON response from /version",
		},
		{
			name:        "431 Request Header Fields Too Large is probeConnectivity",
			statusCode:  http.StatusRequestHeaderFieldsTooLarge,
			contentType: "text/plain",
			body:        "Request Header Fields Too Large",
			want:        ProbeConnectivity,
		},
		{
			name:        "502 Bad Gateway is probeConnectivity",
			statusCode:  http.StatusBadGateway,
			contentType: "text/html",
			body:        "<html><body>502 Bad Gateway</body></html>",
			want:        ProbeConnectivity,
		},
		{
			name:        "503 Service Unavailable is probeConnectivity",
			statusCode:  http.StatusServiceUnavailable,
			contentType: "application/json",
			body:        `{"kind":"Status","apiVersion":"v1","status":"Failure","message":"the server is currently unable to handle the request","reason":"ServiceUnavailable","code":503}`,
			want:        ProbeConnectivity,
		},
		{
			name:        "504 Gateway Timeout is probeConnectivity",
			statusCode:  http.StatusGatewayTimeout,
			contentType: "text/plain",
			body:        "upstream gateway timeout",
			want:        ProbeConnectivity,
		},
		{
			name:        "404 NotFound maps to probeUnknown",
			statusCode:  http.StatusNotFound,
			contentType: "application/json",
			body:        `{"kind":"Status","apiVersion":"v1","status":"Failure","message":"not found","reason":"NotFound","code":404}`,
			want:        ProbeUnknown,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/version" {
					t.Errorf("unexpected probe path %q, want /version", r.URL.Path)
				}
				if tc.contentType != "" {
					w.Header().Set("Content-Type", tc.contentType)
				}
				w.WriteHeader(tc.statusCode)
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(srv.Close)

			cfg := clientcmdapi.NewConfig()
			cfg.Clusters[k8stest.TestContext] = &clientcmdapi.Cluster{Server: srv.URL}
			cfg.Contexts[k8stest.TestContext] = &clientcmdapi.Context{Cluster: k8stest.TestContext}

			orc := newMockedTestClient(k8stest.NewExactExecutor(nil))
			orc.ContextProber = nil // exercise real in-process probeContextInProcess
			orc.KubeconfigLoader = k8stest.StaticLoader(cfg)

			outcome, detail := orc.ProbeContext(k8stest.TestContext)
			if outcome != tc.want {
				t.Fatalf("probeContext() = (%v, %q), want %v", outcome, detail, tc.want)
			}
			if tc.wantDetail != "" && !strings.Contains(detail, tc.wantDetail) {
				t.Errorf("probeContext() detail = %q, want substring %q", detail, tc.wantDetail)
			}
			if len(detail) > maxProbeErrorBodyBytes+128 {
				t.Errorf("probeContext() detail length = %d, want bounded <= %d", len(detail), maxProbeErrorBodyBytes+128)
			}
			gotCached := orc.probedContext == k8stest.TestContext && orc.probedHTTPClient != nil && orc.probedRestCfg != nil
			if gotCached != tc.wantCached {
				t.Errorf("probed transport cached = %v, want %v", gotCached, tc.wantCached)
			}
		})
	}
}

func TestProbeContextInProcess_TransportProxyAndTLS(t *testing.T) {
	t.Run("TLS unknown CA returns probeConnectivity", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"gitVersion":"v1.32.0"}`))
		}))
		t.Cleanup(srv.Close)

		cfg := clientcmdapi.NewConfig()
		cfg.Clusters[k8stest.TestContext] = &clientcmdapi.Cluster{Server: srv.URL} // no CA -> x509 unknown authority
		cfg.Contexts[k8stest.TestContext] = &clientcmdapi.Context{Cluster: k8stest.TestContext}

		orc := newMockedTestClient(k8stest.NewExactExecutor(nil))
		orc.ContextProber = nil
		orc.KubeconfigLoader = k8stest.StaticLoader(cfg)

		outcome, detail := orc.ProbeContext(k8stest.TestContext)
		if outcome != ProbeConnectivity {
			t.Fatalf("TLS unknown CA probeContext() = (%v, %q), want probeConnectivity", outcome, detail)
		}
	})

	t.Run("forward proxy CONNECT 403 *url.Error returns probeConnectivity", func(t *testing.T) {
		proxyErr := &url.Error{Op: "Get", URL: "https://203.0.113.10/version", Err: errors.New("Forbidden")}
		outcome, detail := classifyProbeRequestError(proxyErr, nil)
		if outcome != ProbeConnectivity {
			t.Fatalf("classifyProbeRequestError(proxy 403) = (%v, %q), want probeConnectivity", outcome, detail)
		}
	})

	t.Run("request timeout distinguishes connectivity vs reauth", func(t *testing.T) {
		outcome, detail := classifyProbeRequestError(context.DeadlineExceeded, nil)
		if outcome != ProbeConnectivity || !strings.HasPrefix(detail, "timed out after 5s") {
			t.Fatalf("DeadlineExceeded = (%v, %q), want (probeConnectivity, timed out after 5s...)", outcome, detail)
		}
		reauthErr := fmt.Errorf("reauthentication prompt waiting: %w", context.DeadlineExceeded)
		outcome, detail = classifyProbeRequestError(reauthErr, nil)
		if outcome != ProbeAuth || !strings.HasPrefix(detail, "timed out after 5s") {
			t.Fatalf("reauth DeadlineExceeded = (%v, %q), want (probeAuth, timed out after 5s...)", outcome, detail)
		}
	})
}

func TestProbeContextInProcess_SetupAndExecErrors(t *testing.T) {
	t.Run("missing CA file and token file return probeInvalid", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			cfg  *clientcmdapi.Config
		}{
			{
				name: "missing CA file",
				cfg: &clientcmdapi.Config{
					Clusters: map[string]*clientcmdapi.Cluster{k8stest.TestContext: {Server: "https://127.0.0.1:6443", CertificateAuthority: filepath.Join(t.TempDir(), "missing-ca.crt")}},
					Contexts: map[string]*clientcmdapi.Context{k8stest.TestContext: {Cluster: k8stest.TestContext}},
				},
			},
			{
				name: "missing token file",
				cfg: &clientcmdapi.Config{
					Clusters:  map[string]*clientcmdapi.Cluster{k8stest.TestContext: {Server: "https://127.0.0.1:6443"}},
					AuthInfos: map[string]*clientcmdapi.AuthInfo{"u": {TokenFile: filepath.Join(t.TempDir(), "missing-token")}},
					Contexts:  map[string]*clientcmdapi.Context{k8stest.TestContext: {Cluster: k8stest.TestContext, AuthInfo: "u"}},
				},
			},
			{
				name: "missing context",
				cfg:  clientcmdapi.NewConfig(),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				orc := newMockedTestClient(k8stest.NewExactExecutor(nil))
				orc.ContextProber = nil
				orc.KubeconfigLoader = k8stest.StaticLoader(tc.cfg)

				outcome, detail := orc.ProbeContext(k8stest.TestContext)
				if outcome != probeInvalid {
					t.Fatalf("probeContext(%s) = (%v, %q), want probeInvalid", tc.name, outcome, detail)
				}
			})
		}
	})

	t.Run("invalid exec apiVersion returns probeAuth", func(t *testing.T) {
		cfg := k8stest.KubeconfigWith("https://127.0.0.1:6443", nil, &clientcmdapi.ExecConfig{
			APIVersion:      "client.authentication.k8s.io/v1alpha1",
			Command:         "gke-gcloud-auth-plugin",
			InteractiveMode: clientcmdapi.IfAvailableExecInteractiveMode,
		}, k8stest.TestContext)
		orc := newMockedTestClient(k8stest.NewExactExecutor(nil))
		orc.ContextProber = nil
		orc.KubeconfigLoader = k8stest.StaticLoader(cfg)

		outcome, detail := orc.ProbeContext(k8stest.TestContext)
		if outcome != ProbeAuth {
			t.Fatalf("invalid exec apiVersion probeContext() = (%v, %q), want probeAuth", outcome, detail)
		}
	})

	t.Run("hung exec plugin trips probeHardTimeout as probeAuth to avoid endpoint retry deadlock", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX shell exec plugin test")
		}
		scriptPath := filepath.Join(t.TempDir(), "hung-exec-plugin.sh")
		if err := os.WriteFile(scriptPath, []byte("#!/bin/sh\nsleep 1\n"), 0755); err != nil {
			t.Fatalf("write hung script: %v", err)
		}
		cfg := k8stest.KubeconfigWith("https://127.0.0.1:6443", nil, &clientcmdapi.ExecConfig{
			APIVersion:      "client.authentication.k8s.io/v1beta1",
			Command:         scriptPath,
			Args:            []string{"--hung-plugin-unique-" + t.Name()},
			InteractiveMode: clientcmdapi.NeverExecInteractiveMode,
		}, k8stest.TestContext)
		orc := newMockedTestClient(k8stest.NewExactExecutor(nil))
		orc.ContextProber = nil
		orc.probeHardTimeout = 80 * time.Millisecond
		orc.KubeconfigLoader = k8stest.StaticLoader(cfg)

		outcome, detail := orc.ProbeContext(k8stest.TestContext)
		if outcome != ProbeAuth || !strings.Contains(detail, "waiting for credential plugin") || !strings.Contains(detail, "hung-exec-plugin.sh") {
			t.Fatalf("hung exec plugin probeContext() = (%v, %q), want (probeAuth, plugin hard-timeout message)", outcome, detail)
		}
	})

	t.Run("hard timeout without exec or auth provider returns probeConnectivity", func(t *testing.T) {
		unblock := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			<-unblock
			_, _ = w.Write([]byte(`{"major":"1"}`))
		}))
		t.Cleanup(func() {
			close(unblock)
			srv.Close()
		})
		cfg := clientcmdapi.NewConfig()
		cfg.Clusters[k8stest.TestContext] = &clientcmdapi.Cluster{Server: srv.URL}
		cfg.Contexts[k8stest.TestContext] = &clientcmdapi.Context{Cluster: k8stest.TestContext}

		orc := newMockedTestClient(k8stest.NewExactExecutor(nil))
		orc.ContextProber = nil
		orc.probeHardTimeout = 60 * time.Millisecond
		orc.KubeconfigLoader = k8stest.StaticLoader(cfg)

		outcome, detail := orc.ProbeContext(k8stest.TestContext)
		if outcome != ProbeConnectivity || !strings.Contains(detail, "waiting for server response") {
			t.Fatalf("non-exec hard timeout probeContext() = (%v, %q), want (probeConnectivity, server hard-timeout)", outcome, detail)
		}
	})
}

func TestProbeAuthPluginName_WindowsPath(t *testing.T) {
	t.Parallel()
	gotBase := probeAuthPluginName(&rest.Config{
		ExecProvider: &clientcmdapi.ExecConfig{Command: `C:\Program Files\Google\Cloud SDK\bin\gke-gcloud-auth-plugin.exe`},
	})
	if gotBase != "gke-gcloud-auth-plugin" {
		t.Errorf("probeAuthPluginName(Windows path) = %q, want %q", gotBase, "gke-gcloud-auth-plugin")
	}
}

func TestProbeContextInProcess_DoesNotFollowRedirects(t *testing.T) {
	var targetHits atomic.Int32
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"major":"1","minor":"35"}`))
	}))
	t.Cleanup(targetSrv.Close)

	for _, tc := range []struct {
		name     string
		location string
	}{
		{name: "302 with Location does not follow redirect or forward bearer token", location: targetSrv.URL + "/login"},
		{name: "302 without Location is probeConnectivity", location: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.location != "" {
					w.Header().Set("Location", tc.location)
				}
				w.WriteHeader(http.StatusFound)
			}))
			t.Cleanup(redirectSrv.Close)

			cfg := clientcmdapi.NewConfig()
			cfg.Clusters[k8stest.TestContext] = &clientcmdapi.Cluster{Server: redirectSrv.URL}
			cfg.AuthInfos[k8stest.TestContext] = &clientcmdapi.AuthInfo{Token: "secret-bearer-token"}
			cfg.Contexts[k8stest.TestContext] = &clientcmdapi.Context{Cluster: k8stest.TestContext, AuthInfo: k8stest.TestContext}

			orc := newMockedTestClient(k8stest.NewExactExecutor(nil))
			orc.ContextProber = nil
			orc.KubeconfigLoader = k8stest.StaticLoader(cfg)

			outcome, _ := orc.ProbeContext(k8stest.TestContext)
			if outcome != ProbeConnectivity {
				t.Fatalf("probeContext(302) = %v, want probeConnectivity", outcome)
			}
			if orc.probedHTTPClient != nil {
				t.Error("probedHTTPClient must not be cached on 302 redirect")
			}
		})
	}
	if targetHits.Load() != 0 {
		t.Errorf("redirect target hits = %d, want 0", targetHits.Load())
	}
}
