// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/plugin/api"
)

func TestNewMDSClient_Defaults(t *testing.T) {
	c := newMDSClient(defaultMetadataHost)
	if c.httpClient.Timeout != 5*time.Second || c.totalTimeout != 20*time.Second || c.maxAttempts != 3 {
		t.Fatalf("unexpected defaults: timeout=%v total=%v attempts=%d", c.httpClient.Timeout, c.totalTimeout, c.maxAttempts)
	}
	tr, ok := c.httpClient.Transport.(*http.Transport)
	if !ok || tr.Proxy != nil || !tr.DisableKeepAlives || tr.MaxResponseHeaderBytes != 16<<10 {
		t.Fatalf("unexpected Transport: %+v", c.httpClient.Transport)
	}
	if got := c.attributeURL("instance/name"); got != "http://169.254.169.254/computeMetadata/v1/instance/name" {
		t.Errorf("attributeURL(instance/name) = %q", got)
	}
	if got := c.attributeURL("instance/zone"); got != "http://169.254.169.254/computeMetadata/v1/instance/zone" {
		t.Errorf("attributeURL(instance/zone) = %q", got)
	}
	if got := c.attributeURL("instance/machine-type"); got != "http://169.254.169.254/computeMetadata/v1/instance/machine-type" {
		t.Errorf("attributeURL(instance/machine-type) = %q", got)
	}
}

type recordedMDSRequest struct {
	method string
	path   string
	flavor string
}

type testMDSServer struct {
	srv      *httptest.Server
	mu       sync.Mutex
	requests []recordedMDSRequest
	conns    int
}

func startTestMDS(t *testing.T, handler http.HandlerFunc) *testMDSServer {
	t.Helper()
	m := &testMDSServer{}
	m.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		m.requests = append(m.requests, recordedMDSRequest{
			method: r.Method,
			path:   r.URL.Path,
			flavor: r.Header.Get("Metadata-Flavor"),
		})
		m.mu.Unlock()
		handler(w, r)
	}))
	m.srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			m.mu.Lock()
			m.conns++
			m.mu.Unlock()
		}
	}
	m.srv.Start()
	t.Cleanup(m.srv.Close)
	return m
}

func (m *testMDSServer) host() string { return strings.TrimPrefix(m.srv.URL, "http://") }

func (m *testMDSServer) recorded() []recordedMDSRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]recordedMDSRequest(nil), m.requests...)
}

func (m *testMDSServer) connCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.conns
}

func startIdentityMDS(t *testing.T, nameBody, zoneBody string) *testMDSServer {
	t.Helper()
	return startTestMDS(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Metadata-Flavor", "Google")
		switch r.URL.Path {
		case "/computeMetadata/v1/instance/name":
			_, _ = io.WriteString(w, nameBody)
		case "/computeMetadata/v1/instance/zone":
			_, _ = io.WriteString(w, zoneBody)
		default:
			http.NotFound(w, r)
		}
	})
}

// The metadata server paths of the lookup attributes.
const (
	testMachineTypePath = "/computeMetadata/v1/instance/machine-type"
	testNamePath        = "/computeMetadata/v1/instance/name"
	testZonePath        = "/computeMetadata/v1/instance/zone"
)

// The lookup flags a test leaves to resolve: all three, or only the identity
// flags, with --platform given.
var (
	unresolvedAll      = []string{"--platform", "--instance-name", "--zone"}
	unresolvedIdentity = []string{"--instance-name", "--zone"}
)

// testMachineTypePlatforms is the machine_type_platforms of the cloud configs
// the tests build, the same map the shipped cloud config sets.
var testMachineTypePlatforms = map[string]string{"a4x-highgpu-4g": "gb200", "a4x-maxgpu-4g-metal": "gb300"}

// testPlatform is the --platform the identity tests give, so that only the
// instance name and zone come from the metadata server.
const testPlatform = "gb200"

// testLookupConfigPath is the file the cloud configs of lookupConfig name.
const testLookupConfigPath = "/etc/test/cloud_config.json"

// lookupConfig returns a cloud config loaded from testLookupConfigPath for
// the metadata server at host, which maps exact machine types by platforms,
// or by testMachineTypePlatforms when platforms is nil.
func lookupConfig(host string, platforms map[string]string) cloudConfig {
	if platforms == nil {
		platforms = testMachineTypePlatforms
	}
	return cloudConfig{path: testLookupConfigPath, metadataHost: host, machineTypePlatforms: platforms}
}

// resolveIdentity calls resolveNodeIdentity with --platform given as
// testPlatform and the metadata server at host, checks that a lookup that
// succeeds keeps that platform, and returns the node identity.
func resolveIdentity(t *testing.T, ctx context.Context, logger *slog.Logger, host string, node api.NodeIdentity) (api.NodeIdentity, error) {
	t.Helper()
	platform, got, err := resolveNodeIdentity(ctx, logger, cloudConfig{metadataHost: host}, testPlatform, node)
	if err == nil && platform != testPlatform {
		t.Errorf("resolveNodeIdentity() platform = %q, want the given %q", platform, testPlatform)
	}
	return got, err
}

// resolveIdentityWithClient is resolveIdentity with client and no logger.
func resolveIdentityWithClient(t *testing.T, ctx context.Context, client *mdsClient, node api.NodeIdentity) (api.NodeIdentity, error) {
	t.Helper()
	platform, got, err := resolveNodeIdentityWithClient(ctx, nil, client, cloudConfig{metadataHost: client.host}, testPlatform, node)
	if err == nil && platform != testPlatform {
		t.Errorf("resolveNodeIdentityWithClient() platform = %q, want the given %q", platform, testPlatform)
	}
	return got, err
}

// startAttrMDS starts a metadata server that answers each path in bodies
// with its body and Metadata-Flavor: Google, and any other path with a 404.
func startAttrMDS(t *testing.T, bodies map[string]string) *testMDSServer {
	t.Helper()
	return startTestMDS(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Metadata-Flavor", "Google")
		body, ok := bodies[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, body)
	})
}

// goodLookupBodies returns the metadata server bodies of the a4x-highgpu-4g
// instance gpu-node-01 in us-central1-a, each ending in a newline.
func goodLookupBodies() map[string]string {
	return map[string]string{
		testMachineTypePath: "projects/123456789/machineTypes/a4x-highgpu-4g\n",
		testNamePath:        "gpu-node-01\n",
		testZonePath:        "projects/123456789/zones/us-central1-a\n",
	}
}

func assertMDSRequests(t *testing.T, reqs []recordedMDSRequest, wantPaths []string) {
	t.Helper()
	if len(reqs) != len(wantPaths) {
		t.Fatalf("sent %d requests %+v, want %d paths %q", len(reqs), reqs, len(wantPaths), wantPaths)
	}
	for i, req := range reqs {
		if req.method != http.MethodGet || req.path != wantPaths[i] || req.flavor != "Google" {
			t.Errorf("request[%d] = %+v, want GET %s with Metadata-Flavor: Google", i, req, wantPaths[i])
		}
	}
}

func TestResolveNodeIdentity_Success(t *testing.T) {
	tests := []struct {
		name         string
		node         api.NodeIdentity
		nameBody     string
		zoneBody     string
		want         api.NodeIdentity
		wantPaths    []string
		wantLogCount int
	}{
		{
			name:         "both_from_mds",
			node:         api.NodeIdentity{ProjectNumber: "987654321"},
			nameBody:     "gpu-node-01\n",
			zoneBody:     "projects/987654321/zones/us-central1-a\n",
			want:         api.NodeIdentity{InstanceName: "gpu-node-01", Zone: "us-central1-a", ProjectNumber: "987654321"},
			wantPaths:    []string{"/computeMetadata/v1/instance/name", "/computeMetadata/v1/instance/zone"},
			wantLogCount: 1,
		},
		{
			name:         "whitespace_trimmed_and_project_id_zone_path",
			nameBody:     "  gpu-node-02\r\n ",
			zoneBody:     "\tprojects/my-gcp-project/zones/europe-west4-b\n",
			want:         api.NodeIdentity{InstanceName: "gpu-node-02", Zone: "europe-west4-b"},
			wantPaths:    []string{"/computeMetadata/v1/instance/name", "/computeMetadata/v1/instance/zone"},
			wantLogCount: 1,
		},
		{
			name:         "body_of_exact_1024_bytes",
			nameBody:     "gpu-node-03" + strings.Repeat(" ", maxMetadataResponseBytes-len("gpu-node-03")),
			zoneBody:     "projects/123/zones/us-west1-a" + strings.Repeat(" ", maxMetadataResponseBytes-len("projects/123/zones/us-west1-a")),
			want:         api.NodeIdentity{InstanceName: "gpu-node-03", Zone: "us-west1-a"},
			wantPaths:    []string{"/computeMetadata/v1/instance/name", "/computeMetadata/v1/instance/zone"},
			wantLogCount: 1,
		},
		{
			name:         "only_instance_name_from_mds",
			node:         api.NodeIdentity{Zone: "us-east1-b"},
			nameBody:     "gpu-node-04",
			want:         api.NodeIdentity{InstanceName: "gpu-node-04", Zone: "us-east1-b"},
			wantPaths:    []string{"/computeMetadata/v1/instance/name"},
			wantLogCount: 1,
		},
		{
			name:         "only_zone_from_mds",
			node:         api.NodeIdentity{InstanceName: "flag-node"},
			zoneBody:     "projects/123/zones/us-west4-a",
			want:         api.NodeIdentity{InstanceName: "flag-node", Zone: "us-west4-a"},
			wantPaths:    []string{"/computeMetadata/v1/instance/zone"},
			wantLogCount: 1,
		},
		{
			name:         "both_provided_skips_mds",
			node:         api.NodeIdentity{InstanceName: "flag-node", Zone: "us-central1-a"},
			want:         api.NodeIdentity{InstanceName: "flag-node", Zone: "us-central1-a"},
			wantLogCount: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mds := startIdentityMDS(t, tc.nameBody, tc.zoneBody)
			var logBuf bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
			got, err := resolveIdentity(t, t.Context(), logger, mds.host(), tc.node)
			if err != nil {
				t.Fatalf("resolveNodeIdentity() error = %v", err)
			}
			if got != tc.want {
				t.Errorf("resolveNodeIdentity() = %+v, want %+v", got, tc.want)
			}
			assertMDSRequests(t, mds.recorded(), tc.wantPaths)

			var lines []string
			if trimmed := strings.TrimSpace(logBuf.String()); trimmed != "" {
				lines = strings.Split(trimmed, "\n")
			}
			if len(lines) != tc.wantLogCount {
				t.Errorf("logged %d lines (%q), want %d", len(lines), logBuf.String(), tc.wantLogCount)
			}
		})
	}
}

// TestUnresolvedLookupFlags checks which lookup flags a run still has to
// resolve, in lookup order.
func TestUnresolvedLookupFlags(t *testing.T) {
	const name, zone = "node-1", "us-central1-a"
	tests := []struct {
		platform string
		node     api.NodeIdentity
		want     []string
	}{
		{node: api.NodeIdentity{}, want: unresolvedAll},
		{node: api.NodeIdentity{ProjectNumber: "123456789"}, want: unresolvedAll},
		{platform: "gb200", want: unresolvedIdentity},
		{node: api.NodeIdentity{InstanceName: name, Zone: zone}, want: []string{"--platform"}},
		{node: api.NodeIdentity{Zone: zone}, want: []string{"--platform", "--instance-name"}},
		{node: api.NodeIdentity{InstanceName: name}, want: []string{"--platform", "--zone"}},
		{platform: "gb200", node: api.NodeIdentity{Zone: zone}, want: []string{"--instance-name"}},
		{platform: "gb200", node: api.NodeIdentity{InstanceName: name}, want: []string{"--zone"}},
		{platform: "gb200", node: api.NodeIdentity{InstanceName: name, Zone: zone}, want: nil},
	}
	for _, tc := range tests {
		if got := unresolvedLookupFlags(tc.platform, tc.node); !slices.Equal(got, tc.want) {
			t.Errorf("unresolvedLookupFlags(%q, %+v) = %q, want %q", tc.platform, tc.node, got, tc.want)
		}
	}
}

// TestJoinFlags checks the phrasing errors use to name the flags to pass.
func TestJoinFlags(t *testing.T) {
	tests := []struct {
		flags []string
		want  string
	}{
		{flags: nil, want: ""},
		{flags: []string{"--zone"}, want: "--zone"},
		{flags: []string{"--platform"}, want: "--platform"},
		{flags: []string{"--instance-name", "--zone"}, want: "--instance-name and --zone"},
		{flags: []string{"--platform", "--zone"}, want: "--platform and --zone"},
		{flags: []string{"--platform", "--instance-name", "--zone"}, want: "--platform, --instance-name, and --zone"},
	}
	for _, tc := range tests {
		if got := joinFlags(tc.flags); got != tc.want {
			t.Errorf("joinFlags(%q) = %q, want %q", tc.flags, got, tc.want)
		}
	}
}

// TestResolveNodeIdentity_IgnoresMetadataHostEnv checks that GCE_METADATA_HOST
// changes neither the metadata server the cloud config defaults to nor the one
// resolveNodeIdentity queries; Transport.Proxy == nil is checked directly in
// TestNewMDSClient_Defaults (net/http never proxies loopback).
func TestResolveNodeIdentity_IgnoresMetadataHostEnv(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var decoyConns atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			decoyConns.Add(1)
			_ = c.Close()
		}
	}()

	t.Setenv("GCE_METADATA_HOST", ln.Addr().String())
	missing := filepath.Join(t.TempDir(), "cloud_config.json")
	if cfg, err := loadCloudConfig(missing, false, unresolvedIdentity); err != nil || cfg.metadataHost != defaultMetadataHost {
		t.Fatalf("loadCloudConfig(%q) with GCE_METADATA_HOST set = (%+v, %v), want metadata_host %q", missing, cfg, err, defaultMetadataHost)
	}

	mds := startIdentityMDS(t, "node-1", "projects/123/zones/us-central1-a")
	got, err := resolveIdentity(t, t.Context(), nil, mds.host(), api.NodeIdentity{})
	if err != nil {
		t.Fatalf("resolveNodeIdentity() error = %v", err)
	}
	if got.InstanceName != "node-1" || got.Zone != "us-central1-a" {
		t.Errorf("got %+v, want node-1 in us-central1-a", got)
	}
	if decoyConns.Load() != 0 {
		t.Errorf("GCE_METADATA_HOST listener got %d connections, want 0", decoyConns.Load())
	}
}

// TestResolveNodeIdentity_HeaderStatusAndRedirectErrors checks that a response
// without Metadata-Flavor: Google, a status other than 200, or a redirect fails
// the attempt. Every failed attempt is retried, so instance/name gets all 3
// attempts, the redirect is never followed, and instance/zone is not queried.
func TestResolveNodeIdentity_HeaderStatusAndRedirectErrors(t *testing.T) {
	tests := []struct {
		name     string
		handler  http.HandlerFunc
		wantErrs []string
	}{
		{
			name: "missing_metadata_flavor_header",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, "gpu-node-01")
			},
			wantErrs: []string{"Metadata-Flavor: Google", "not the Compute Engine metadata server", "--instance-name", "--zone"},
		},
		{
			name: "wrong_metadata_flavor_header",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Metadata-Flavor", "OtherCloud")
				_, _ = io.WriteString(w, "gpu-node-01")
			},
			wantErrs: []string{"Metadata-Flavor: Google", "not the Compute Engine metadata server"},
		},
		{
			name: "not_found_404",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Metadata-Flavor", "Google")
				http.NotFound(w, r)
			},
			wantErrs: []string{"HTTP 404", "--instance-name", "--zone"},
		},
		{
			name: "forbidden_403",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Metadata-Flavor", "Google")
				http.Error(w, "forbidden", http.StatusForbidden)
			},
			wantErrs: []string{"HTTP 403", "--instance-name", "--zone"},
		},
		{
			name: "redirect_302_not_followed",
			handler: func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/redirected" {
					w.Header().Set("Metadata-Flavor", "Google")
					_, _ = io.WriteString(w, "gpu-node-01")
					return
				}
				http.Redirect(w, r, "/redirected", http.StatusFound)
			},
			wantErrs: []string{"HTTP 302", "--instance-name"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mds := startTestMDS(t, tc.handler)
			_, err := resolveIdentity(t, t.Context(), nil, mds.host(), api.NodeIdentity{})
			if err == nil {
				t.Fatalf("resolveNodeIdentity() succeeded, want error")
			}
			for _, sub := range tc.wantErrs {
				if !strings.Contains(err.Error(), sub) {
					t.Errorf("error = %q, want it to contain %q", err, sub)
				}
			}
			assertMDSRequests(t, mds.recorded(), slices.Repeat([]string{"/computeMetadata/v1/instance/name"}, 3))
		})
	}
}

// startOversizedHeaderMDS starts a metadata server that answers
// instance/name and instance/zone with valid values, but adds an X-Pad
// header longer than the client's 16 KiB response header cap.
func startOversizedHeaderMDS(t *testing.T) *testMDSServer {
	t.Helper()
	pad := strings.Repeat("a", 16<<10+1)
	return startTestMDS(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Metadata-Flavor", "Google")
		w.Header().Set("X-Pad", pad)
		switch r.URL.Path {
		case "/computeMetadata/v1/instance/name":
			_, _ = io.WriteString(w, "gpu-node-01")
		case "/computeMetadata/v1/instance/zone":
			_, _ = io.WriteString(w, "projects/123/zones/us-central1-a")
		default:
			http.NotFound(w, r)
		}
	})
}

// TestResolveNodeIdentity_ResponseHeadersOverCap checks that response headers
// over the 16 KiB cap fail every attempt, so the lookup gives up after 3
// attempts, and that the error names the flags still unresolved.
func TestResolveNodeIdentity_ResponseHeadersOverCap(t *testing.T) {
	tests := []struct {
		name        string
		node        api.NodeIdentity
		wantErrs    []string
		notWantErrs []string
	}{
		{name: "both_omitted", wantErrs: []string{"--instance-name and --zone"}},
		{name: "zone_given", node: api.NodeIdentity{Zone: "us-central1-a"}, wantErrs: []string{"--instance-name"}, notWantErrs: []string{"--zone"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mds := startOversizedHeaderMDS(t)
			_, err := resolveIdentity(t, t.Context(), nil, mds.host(), tc.node)
			if err == nil {
				t.Fatalf("resolveNodeIdentity() succeeded, want error for response headers over 16 KiB")
			}
			for _, sub := range tc.wantErrs {
				if !strings.Contains(err.Error(), sub) {
					t.Errorf("error = %q, want it to contain %q", err, sub)
				}
			}
			for _, sub := range tc.notWantErrs {
				if strings.Contains(err.Error(), sub) {
					t.Errorf("error = %q, want it NOT to contain %q", err, sub)
				}
			}
			// Three GETs for instance/name: the failed attempts are retried, and
			// instance/zone is not queried after instance/name fails.
			assertMDSRequests(t, mds.recorded(), slices.Repeat([]string{"/computeMetadata/v1/instance/name"}, 3))
		})
	}
}

func injectCleanClose(w http.ResponseWriter) {
	conn, _, err := w.(http.Hijacker).Hijack()
	if err != nil {
		return
	}
	_ = conn.Close()
}

func injectTCPReset(w http.ResponseWriter) {
	conn, _, err := w.(http.Hijacker).Hijack()
	if err != nil {
		return
	}
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetLinger(0)
	}
	_ = conn.Close()
}

func injectTruncatedBody(w http.ResponseWriter) {
	conn, _, err := w.(http.Hijacker).Hijack()
	if err != nil {
		return
	}
	_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nMetadata-Flavor: Google\r\nContent-Length: 100\r\n\r\ngpu-")
	_ = conn.Close()
}

func failAttemptsStep(failures int, fail func(http.ResponseWriter)) func(int, http.ResponseWriter) {
	return func(attempt int, w http.ResponseWriter) {
		if attempt <= failures {
			fail(w)
			return
		}
		w.Header().Set("Metadata-Flavor", "Google")
		_, _ = io.WriteString(w, "gpu-node-01")
	}
}

// TestResolveNodeIdentity_RetriesAndConnectionDrops checks that every failed
// attempt is retried on a fresh connection, up to 3 attempts: server and client
// errors, a response without Metadata-Flavor: Google, and dropped connections
// alike.
func TestResolveNodeIdentity_RetriesAndConnectionDrops(t *testing.T) {
	tests := []struct {
		name      string
		step      func(attempt int, w http.ResponseWriter)
		wantErr   bool
		wantReqs  int
		wantConns int
	}{
		{name: "500_then_200", step: failAttemptsStep(1, func(w http.ResponseWriter) { w.WriteHeader(http.StatusInternalServerError) }), wantReqs: 2, wantConns: 2},
		{name: "500_twice_then_200", step: failAttemptsStep(2, func(w http.ResponseWriter) { w.WriteHeader(http.StatusInternalServerError) }), wantReqs: 3, wantConns: 3},
		{name: "503_then_200", step: failAttemptsStep(1, func(w http.ResponseWriter) { w.WriteHeader(http.StatusServiceUnavailable) }), wantReqs: 2, wantConns: 2},
		{name: "429_then_200", step: failAttemptsStep(1, func(w http.ResponseWriter) { w.WriteHeader(http.StatusTooManyRequests) }), wantReqs: 2, wantConns: 2},
		{name: "404_then_200", step: failAttemptsStep(1, func(w http.ResponseWriter) { w.WriteHeader(http.StatusNotFound) }), wantReqs: 2, wantConns: 2},
		{name: "403_twice_then_200", step: failAttemptsStep(2, func(w http.ResponseWriter) { w.WriteHeader(http.StatusForbidden) }), wantReqs: 3, wantConns: 3},
		{name: "missing_flavor_then_200", step: failAttemptsStep(1, func(w http.ResponseWriter) { _, _ = io.WriteString(w, "gpu-node-01") }), wantReqs: 2, wantConns: 2},
		{name: "eof_before_headers_then_200", step: failAttemptsStep(1, injectCleanClose), wantReqs: 2, wantConns: 2},
		{name: "conn_reset_then_200", step: failAttemptsStep(1, injectTCPReset), wantReqs: 2, wantConns: 2},
		{name: "truncated_body_then_200", step: failAttemptsStep(1, injectTruncatedBody), wantReqs: 2, wantConns: 2},
		{name: "500_three_times", step: func(_ int, w http.ResponseWriter) { w.WriteHeader(http.StatusInternalServerError) }, wantErr: true, wantReqs: 3, wantConns: 3},
		{name: "429_three_times", step: func(_ int, w http.ResponseWriter) { w.WriteHeader(http.StatusTooManyRequests) }, wantErr: true, wantReqs: 3, wantConns: 3},
		{name: "404_three_times", step: func(_ int, w http.ResponseWriter) { w.WriteHeader(http.StatusNotFound) }, wantErr: true, wantReqs: 3, wantConns: 3},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var attempt atomic.Int32
			mds := startTestMDS(t, func(w http.ResponseWriter, _ *http.Request) {
				tc.step(int(attempt.Add(1)), w)
			})
			client := newMDSClient(mds.host())

			got, err := resolveIdentityWithClient(t, t.Context(), client, api.NodeIdentity{Zone: "us-central1-a"})
			if (err != nil) != tc.wantErr {
				t.Fatalf("resolveNodeIdentityWithClient() err = %v, wantErr %t", err, tc.wantErr)
			}
			if !tc.wantErr && got.InstanceName != "gpu-node-01" {
				t.Errorf("InstanceName = %q, want gpu-node-01", got.InstanceName)
			}
			if tc.wantErr && !strings.Contains(err.Error(), "--instance-name") {
				t.Errorf("error = %q, want it to name --instance-name", err)
			}
			if n, conns := len(mds.recorded()), mds.connCount(); n != tc.wantReqs || conns != tc.wantConns {
				t.Errorf("requests=%d conns=%d, want %d, %d", n, conns, tc.wantReqs, tc.wantConns)
			}
		})
	}
}

// TestResolveNodeIdentity_RetriesImmediately checks that a failed attempt is
// retried at once, with no backoff, and that cancelling ctx stops the retries
// before the next attempt.
func TestResolveNodeIdentity_RetriesImmediately(t *testing.T) {
	t.Run("no_backoff", func(t *testing.T) {
		mds := startTestMDS(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		})
		start := time.Now()
		_, err := resolveIdentity(t, t.Context(), nil, mds.host(), api.NodeIdentity{Zone: "us-central1-a"})
		elapsed := time.Since(start)
		if err == nil || !strings.Contains(err.Error(), "HTTP 503") {
			t.Fatalf("resolveNodeIdentity() error = %v, want HTTP 503", err)
		}
		if n := len(mds.recorded()); n != 3 {
			t.Errorf("sent %d requests, want 3", n)
		}
		// Three loopback round trips take a few milliseconds, so a backoff of
		// a quarter second or more between the attempts would show.
		if elapsed > 500*time.Millisecond {
			t.Errorf("3 attempts took %v, want them back to back with no backoff", elapsed)
		}
	})

	t.Run("cancel_stops_retries", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		mds := startTestMDS(t, func(w http.ResponseWriter, _ *http.Request) {
			cancel()
			w.WriteHeader(http.StatusServiceUnavailable)
		})
		_, err := resolveIdentity(t, ctx, nil, mds.host(), api.NodeIdentity{Zone: "us-central1-a"})
		if err != context.Canceled {
			t.Errorf("resolveNodeIdentity() error = %v, want context.Canceled", err)
		}
		if n := len(mds.recorded()); n != 1 {
			t.Errorf("sent %d requests, want 1 (no attempt after the cancel)", n)
		}
	})
}

// closedAddr returns a loopback address that refuses connections: a port that
// was just listened on and closed. Start every server the test needs first, so
// that none of them can reuse the port.
func closedAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

// TestResolveNodeIdentity_ConnRefusedRetried checks that a refused connection
// fails the attempt like any other failure: it is retried, up to 3 attempts,
// and a later attempt that connects succeeds.
func TestResolveNodeIdentity_ConnRefusedRetried(t *testing.T) {
	tests := []struct {
		name     string
		refusals int32 // Dials sent to a closed port instead of the server.
		wantErr  bool
		wantReqs int
	}{
		{name: "refused_every_attempt", refusals: 3, wantErr: true},
		{name: "refused_twice_then_connects", refusals: 2, wantReqs: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mds := startIdentityMDS(t, "gpu-node-01", "")
			closed := closedAddr(t)
			client := newMDSClient(mds.host())
			var dials atomic.Int32
			var dialer net.Dialer
			client.httpClient.Transport.(*http.Transport).DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				if dials.Add(1) <= tc.refusals {
					addr = closed
				}
				return dialer.DialContext(ctx, network, addr)
			}

			got, err := resolveIdentityWithClient(t, t.Context(), client, api.NodeIdentity{Zone: "us-central1-a"})
			switch {
			case tc.wantErr && (err == nil || !strings.Contains(err.Error(), "connection refused") || !strings.Contains(err.Error(), "--instance-name")):
				t.Errorf("resolveNodeIdentityWithClient() error = %v, want connection refused naming --instance-name", err)
			case !tc.wantErr && (err != nil || got.InstanceName != "gpu-node-01"):
				t.Errorf("resolveNodeIdentityWithClient() = (%+v, %v), want instance name gpu-node-01", got, err)
			}
			if n := dials.Load(); n != 3 {
				t.Errorf("dialed %d times, want 3", n)
			}
			if n := len(mds.recorded()); n != tc.wantReqs {
				t.Errorf("server got %d requests, want %d", n, tc.wantReqs)
			}
		})
	}
}

func TestResolveNodeIdentity_ZoneFailsAfterNameSucceeds(t *testing.T) {
	mds := startTestMDS(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Metadata-Flavor", "Google")
		if r.URL.Path == "/computeMetadata/v1/instance/name" {
			_, _ = io.WriteString(w, "gpu-node-01")
			return
		}
		http.NotFound(w, r)
	})

	_, err := resolveIdentity(t, t.Context(), nil, mds.host(), api.NodeIdentity{})
	if err == nil {
		t.Fatalf("resolveNodeIdentity() succeeded, want error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "HTTP 404") || !strings.Contains(msg, "--zone") || strings.Contains(msg, "--instance-name") {
		t.Errorf("error = %q, want HTTP 404 and --zone without --instance-name", msg)
	}
	// The 404 is retried, so instance/zone gets all 3 attempts.
	assertMDSRequests(t, mds.recorded(), []string{
		"/computeMetadata/v1/instance/name",
		"/computeMetadata/v1/instance/zone",
		"/computeMetadata/v1/instance/zone",
		"/computeMetadata/v1/instance/zone",
	})
}

// startStallingMDS starts a metadata server that stalls its first stalls
// requests until the client gives up, after sending the headers and part of
// the body when drip is true, and answers later requests with a valid
// instance name. The channel closes when the first request arrives.
func startStallingMDS(t *testing.T, drip bool, stalls int32) (*testMDSServer, <-chan struct{}) {
	t.Helper()
	arrived := make(chan struct{})
	var once sync.Once
	var served atomic.Int32
	mds := startTestMDS(t, func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(arrived) })
		w.Header().Set("Metadata-Flavor", "Google")
		if served.Add(1) > stalls {
			_, _ = io.WriteString(w, "gpu-node-01")
			return
		}
		if drip {
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "gpu-")
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}
		<-r.Context().Done()
	})
	return mds, arrived
}

// TestResolveNodeIdentity_TimeoutPerAttempt checks that an attempt the
// metadata server stalls, before or after it sends the headers, fails at the
// per-attempt timeout and is retried: a later attempt that answers in time
// succeeds, and 3 stalled attempts fail the lookup.
func TestResolveNodeIdentity_TimeoutPerAttempt(t *testing.T) {
	tests := []struct {
		name     string
		drip     bool
		stalls   int32
		wantErr  bool
		wantReqs int
	}{
		{name: "hang_every_attempt", stalls: 3, wantErr: true, wantReqs: 3},
		{name: "drip_every_attempt", drip: true, stalls: 3, wantErr: true, wantReqs: 3},
		{name: "hang_then_answer", stalls: 1, wantReqs: 2},
		{name: "drip_twice_then_answer", drip: true, stalls: 2, wantReqs: 3},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mds, _ := startStallingMDS(t, tc.drip, tc.stalls)
			client := newMDSClient(mds.host())
			client.httpClient.Timeout = 200 * time.Millisecond
			client.totalTimeout = 5 * time.Second

			got, err := resolveIdentityWithClient(t, t.Context(), client, api.NodeIdentity{Zone: "us-central1-a"})
			switch {
			case tc.wantErr && (err == nil || !strings.Contains(err.Error(), "Client.Timeout") || !strings.Contains(err.Error(), "--instance-name")):
				t.Errorf("resolveNodeIdentityWithClient() error = %v, want Client.Timeout naming --instance-name", err)
			case !tc.wantErr && (err != nil || got.InstanceName != "gpu-node-01"):
				t.Errorf("resolveNodeIdentityWithClient() = (%+v, %v), want instance name gpu-node-01", got, err)
			}
			if n := len(mds.recorded()); n != tc.wantReqs {
				t.Errorf("sent %d requests, want %d", n, tc.wantReqs)
			}
		})
	}
}

func TestResolveNodeIdentity_TimeoutOverallCap(t *testing.T) {
	mds := startTestMDS(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(70 * time.Millisecond):
			w.WriteHeader(http.StatusInternalServerError)
		case <-r.Context().Done():
		}
	})

	client := newMDSClient(mds.host())
	client.httpClient.Timeout = 500 * time.Millisecond
	client.totalTimeout = 110 * time.Millisecond

	start := time.Now()
	_, err := resolveIdentityWithClient(t, t.Context(), client, api.NodeIdentity{})
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want context.DeadlineExceeded", err)
	}
	if !strings.Contains(err.Error(), "--instance-name") || !strings.Contains(err.Error(), "--zone") {
		t.Errorf("error = %q, want flag hints", err)
	}
	if elapsed > time.Second {
		t.Errorf("overall cap took %v, want well under 1s", elapsed)
	}
}

// TestResolveNodeIdentity_BodyAndValueValidation checks the response body and
// the value it holds. A body over 1024 bytes or not valid UTF-8 fails the
// attempt, which is retried like any failed attempt. A value of the wrong
// syntax is not retried, since every attempt would get the same value.
func TestResolveNodeIdentity_BodyAndValueValidation(t *testing.T) {
	tests := []struct {
		name        string
		node        api.NodeIdentity
		nameBody    string
		zoneBody    string
		wantErrs    []string
		notWantErrs []string
		wantReqs    int // Requests for the attribute that fails.
	}{
		{name: "body_over_1024_bytes", node: api.NodeIdentity{Zone: "us-central1-a"}, nameBody: "gpu-node" + strings.Repeat(" ", maxMetadataResponseBytes), wantErrs: []string{"larger than 1024 bytes", "--instance-name"}, wantReqs: 3},
		{name: "non_utf8_body", node: api.NodeIdentity{Zone: "us-central1-a"}, nameBody: "gpu-\xff\xfe", wantErrs: []string{"not valid UTF-8", "--instance-name"}, wantReqs: 3},
		{name: "bad_name_uppercase", node: api.NodeIdentity{Zone: "us-central1-a"}, nameBody: "BadName", wantErrs: []string{"not a GCE instance name", "--instance-name"}, wantReqs: 1},
		{name: "bad_name_both_omitted", node: api.NodeIdentity{}, nameBody: "BadName", zoneBody: "projects/123/zones/us-central1-a", wantErrs: []string{"not a GCE instance name", "--instance-name"}, notWantErrs: []string{"--zone"}, wantReqs: 1},
		{name: "bad_name_empty", node: api.NodeIdentity{Zone: "us-central1-a"}, nameBody: "   \n", wantErrs: []string{"not a GCE instance name", "--instance-name"}, wantReqs: 1},
		{name: "bare_zone_from_mds_rejected", node: api.NodeIdentity{InstanceName: "gpu-node-01"}, zoneBody: "us-central1-a", wantErrs: []string{"not a GCE zone path", "--zone"}, wantReqs: 1},
		{name: "malformed_zone_path", node: api.NodeIdentity{InstanceName: "gpu-node-01"}, zoneBody: "projects/123/zones/Bad_Zone", wantErrs: []string{"not a GCE zone path", "--zone"}, wantReqs: 1},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mds := startIdentityMDS(t, tc.nameBody, tc.zoneBody)
			_, err := resolveIdentity(t, t.Context(), nil, mds.host(), tc.node)
			if err == nil {
				t.Fatalf("resolveNodeIdentity() succeeded, want error")
			}
			for _, sub := range tc.wantErrs {
				if !strings.Contains(err.Error(), sub) {
					t.Errorf("error = %q, want it to contain %q", err, sub)
				}
			}
			for _, sub := range tc.notWantErrs {
				if strings.Contains(err.Error(), sub) {
					t.Errorf("error = %q, want it NOT to contain %q", err, sub)
				}
			}
			wantPath := "/computeMetadata/v1/instance/name"
			if tc.node.InstanceName != "" {
				wantPath = "/computeMetadata/v1/instance/zone"
			}
			assertMDSRequests(t, mds.recorded(), slices.Repeat([]string{wantPath}, tc.wantReqs))
		})
	}
}

func TestResolveNodeIdentity_HostileErrorOutputSanitizedAndBounded(t *testing.T) {
	// Untrusted values echoed in errors are quoted, escaping control
	// characters and newlines, and truncated at 128 runes.
	const maxEchoedRunes = 128
	hostile := "Bad\n\x1b[31mName" + strings.Repeat("é", 400)
	mds := startIdentityMDS(t, hostile, "")
	_, err := resolveIdentity(t, t.Context(), nil, mds.host(), api.NodeIdentity{Zone: "us-central1-a"})
	if err == nil {
		t.Fatalf("resolveNodeIdentity() succeeded, want error")
	}
	msg := err.Error()
	if strings.ContainsAny(msg, "\n\r\x1b") || !utf8.ValidString(msg) {
		t.Fatalf("unsanitized error: %q", msg)
	}
	if len(msg) >= len(hostile) {
		t.Errorf("error is %d bytes, want fewer than the %d-byte metadata server value", len(msg), len(hostile))
	}
	// Bound the echoed value rather than the whole message, so rewording the
	// message cannot break this check.
	echoed, err := quotedValue(msg, `"Bad`)
	if err != nil {
		t.Fatalf("quotedValue(%q) error = %v, want the metadata server value echoed as a quoted string", msg, err)
	}
	kept, ok := strings.CutSuffix(echoed, "...")
	if !ok {
		t.Errorf("echoed value %q does not end with the ... truncation marker", echoed)
	}
	if n := utf8.RuneCountInString(kept); n > maxEchoedRunes {
		t.Errorf("echoed value keeps %d runes, want at most %d", n, maxEchoedRunes)
	}
	if !strings.HasPrefix(hostile, kept) {
		t.Errorf("echoed value %q is not the start of the metadata server value", kept)
	}
}

// quotedValue returns the unquoted Go string literal that starts at the first
// occurrence of start in msg.
func quotedValue(msg, start string) (string, error) {
	i := strings.Index(msg, start)
	if i < 0 {
		return "", errors.New("no " + start + " in message")
	}
	quoted, err := strconv.QuotedPrefix(msg[i:])
	if err != nil {
		return "", err
	}
	return strconv.Unquote(quoted)
}

func TestResolveNodeIdentity_ContextCancelled(t *testing.T) {
	t.Run("before_request", func(t *testing.T) {
		mds := startIdentityMDS(t, "gpu-node-01", "")
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		_, err := resolveIdentity(t, ctx, nil, mds.host(), api.NodeIdentity{})
		if err != context.Canceled {
			t.Errorf("error = %v, want context.Canceled", err)
		}
		if n := len(mds.recorded()); n != 0 {
			t.Errorf("sent %d requests, want 0", n)
		}
	})

	t.Run("mid_request", func(t *testing.T) {
		mds, arrived := startStallingMDS(t, false, mdsMaxAttempts)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() {
			select {
			case <-arrived:
				cancel()
			case <-ctx.Done():
			}
		}()

		start := time.Now()
		_, err := resolveIdentity(t, ctx, nil, mds.host(), api.NodeIdentity{})
		if err != context.Canceled {
			t.Errorf("error = %v, want context.Canceled", err)
		}
		// Keep strictly below the default 5s per-attempt timeout so a broken-cancel
		// path cannot pass after Client.Timeout fires.
		if elapsed := time.Since(start); elapsed >= time.Second {
			t.Errorf("cancellation took %v, want < 1s", elapsed)
		}
	})
}

// TestResolveNodeIdentity_PlatformFromMachineType omits --platform, alone or
// with identity flags. The CLI reads instance/machine-type first, takes the
// bare machine type from projects/<project>/machineTypes/<machine-type>, maps
// it by exact match through machine_type_platforms, and then reads only the
// identity attributes still missing.
func TestResolveNodeIdentity_PlatformFromMachineType(t *testing.T) {
	flagNode := api.NodeIdentity{InstanceName: "flag-node", Zone: "us-east1-b", ProjectNumber: "987654321"}
	tests := []struct {
		name            string
		node            api.NodeIdentity
		machineTypeBody string            // "" keeps the a4x-highgpu-4g of goodLookupBodies.
		platforms       map[string]string // nil means testMachineTypePlatforms.
		wantPlatform    string
		wantMachineType string
		wantNode        api.NodeIdentity
		wantPaths       []string
	}{
		{
			name:            "all_from_mds",
			wantPlatform:    "gb200",
			wantMachineType: "a4x-highgpu-4g",
			wantNode:        api.NodeIdentity{InstanceName: "gpu-node-01", Zone: "us-central1-a"},
			wantPaths:       []string{testMachineTypePath, testNamePath, testZonePath},
		},
		{
			name:            "only_platform_from_mds",
			node:            flagNode,
			machineTypeBody: "projects/123456789/machineTypes/a4x-maxgpu-4g-metal\n",
			wantPlatform:    "gb300",
			wantMachineType: "a4x-maxgpu-4g-metal",
			wantNode:        flagNode,
			wantPaths:       []string{testMachineTypePath},
		},
		{
			name:            "platform_and_instance_name_from_mds",
			node:            api.NodeIdentity{Zone: "us-east1-b"},
			wantPlatform:    "gb200",
			wantMachineType: "a4x-highgpu-4g",
			wantNode:        api.NodeIdentity{InstanceName: "gpu-node-01", Zone: "us-east1-b"},
			wantPaths:       []string{testMachineTypePath, testNamePath},
		},
		{
			name:            "platform_and_zone_from_mds",
			node:            api.NodeIdentity{InstanceName: "flag-node"},
			wantPlatform:    "gb200",
			wantMachineType: "a4x-highgpu-4g",
			wantNode:        api.NodeIdentity{InstanceName: "flag-node", Zone: "us-central1-a"},
			wantPaths:       []string{testMachineTypePath, testZonePath},
		},
		{
			name:            "project_id_path_and_whitespace_trimmed",
			node:            flagNode,
			machineTypeBody: " \tprojects/my-project-1/machineTypes/a4x-highgpu-4g\r\n ",
			wantPlatform:    "gb200",
			wantMachineType: "a4x-highgpu-4g",
			wantNode:        flagNode,
			wantPaths:       []string{testMachineTypePath},
		},
		{
			name:            "body_of_exact_1024_bytes",
			node:            flagNode,
			machineTypeBody: "projects/1/machineTypes/a4x-maxgpu-4g-metal" + strings.Repeat(" ", maxMetadataResponseBytes-len("projects/1/machineTypes/a4x-maxgpu-4g-metal")),
			wantPlatform:    "gb300",
			wantMachineType: "a4x-maxgpu-4g-metal",
			wantNode:        flagNode,
			wantPaths:       []string{testMachineTypePath},
		},
		{
			name:            "custom_exact_mapping",
			node:            flagNode,
			machineTypeBody: "projects/1/machineTypes/a3-highgpu-8g",
			platforms:       map[string]string{"a3-highgpu-8g": "h100"},
			wantPlatform:    "h100",
			wantMachineType: "a3-highgpu-8g",
			wantNode:        flagNode,
			wantPaths:       []string{testMachineTypePath},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			bodies := goodLookupBodies()
			if tc.machineTypeBody != "" {
				bodies[testMachineTypePath] = tc.machineTypeBody
			}
			mds := startAttrMDS(t, bodies)
			var logBuf bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logBuf, nil))
			platform, node, err := resolveNodeIdentity(t.Context(), logger, lookupConfig(mds.host(), tc.platforms), "", tc.node)
			if err != nil || platform != tc.wantPlatform || node != tc.wantNode {
				t.Fatalf("resolveNodeIdentity() = (%q, %+v, %v), want (%q, %+v, nil)", platform, node, err, tc.wantPlatform, tc.wantNode)
			}
			assertMDSRequests(t, mds.recorded(), tc.wantPaths)
			for _, want := range []string{"resolved node identity from metadata server", "machine_type=" + tc.wantMachineType, "platform=" + tc.wantPlatform} {
				if !strings.Contains(logBuf.String(), want) {
					t.Errorf("log = %q, want it to contain %q", logBuf.String(), want)
				}
			}
		})
	}
}

// TestResolveNodeIdentity_MachineTypeErrors makes the platform lookup fail.
// It stops at the first failure. A transport, HTTP, flavor, size or UTF-8
// failure is retried like any failed attempt, then names every lookup flag
// still unresolved. A machine type that is not
// projects/<project>/machineTypes/<machine-type> names --platform alone, and a
// machine type that is not in machine_type_platforms fails with a resolving
// platform error naming it, the cloud config, and --platform; neither is
// retried, since every attempt would get the same value. Failures after the
// platform resolves no longer name --platform.
func TestResolveNodeIdentity_MachineTypeErrors(t *testing.T) {
	const notReachable = " if the Compute Engine metadata server is not reachable"
	const identityPrefix, platformPrefix = "reading node identity: ", "resolving platform: "
	given := api.NodeIdentity{InstanceName: "flag-node", Zone: "us-east1-b"}
	mtOnly := []string{testMachineTypePath}
	mtRetried := slices.Repeat(mtOnly, 3)
	tests := []struct {
		name        string
		node        api.NodeIdentity
		bodies      map[string]string // Replaces goodLookupBodies entries; "" removes one, for a 404.
		wantPrefix  string
		wantSuffix  string
		wantErrs    []string
		notWantErrs []string
		wantPaths   []string
	}{
		// The machine type has the wrong syntax: only --platform is named.
		{name: "bare_machine_type", bodies: map[string]string{testMachineTypePath: "a4x-highgpu-4g\n"}, wantPrefix: identityPrefix, wantSuffix: "; pass --platform", wantErrs: []string{`machine type "a4x-highgpu-4g"`, "not a GCE machine type path"}, notWantErrs: []string{"--instance-name", "--zone"}, wantPaths: mtOnly},
		{name: "zone_path", bodies: map[string]string{testMachineTypePath: "projects/123/zones/us-central1-a"}, wantPrefix: identityPrefix, wantSuffix: "; pass --platform", wantErrs: []string{`machine type "projects/123/zones/us-central1-a"`}, wantPaths: mtOnly},
		{name: "uppercase_machine_type", bodies: map[string]string{testMachineTypePath: "projects/123/machineTypes/A4X-HIGHGPU-4G"}, wantPrefix: identityPrefix, wantSuffix: "; pass --platform", wantPaths: mtOnly},
		{name: "trailing_slash", bodies: map[string]string{testMachineTypePath: "projects/123/machineTypes/a4x-highgpu-4g/"}, wantPrefix: identityPrefix, wantSuffix: "; pass --platform", wantPaths: mtOnly},
		{name: "machine_type_64_chars", bodies: map[string]string{testMachineTypePath: "projects/123/machineTypes/a" + strings.Repeat("0", 63)}, wantPrefix: identityPrefix, wantSuffix: "; pass --platform", wantPaths: mtOnly},
		{name: "project_64_chars", bodies: map[string]string{testMachineTypePath: "projects/" + strings.Repeat("p", 64) + "/machineTypes/a4x-highgpu-4g"}, wantPrefix: identityPrefix, wantSuffix: "; pass --platform", wantPaths: mtOnly},
		{name: "empty_body", bodies: map[string]string{testMachineTypePath: " \n"}, wantPrefix: identityPrefix, wantSuffix: "; pass --platform", wantErrs: []string{`machine type ""`}, wantPaths: mtOnly},
		{name: "syntax_with_identity_given", node: given, bodies: map[string]string{testMachineTypePath: "a4x-highgpu-4g"}, wantPrefix: identityPrefix, wantSuffix: "; pass --platform", wantPaths: mtOnly},
		// The machine type is not mapped (exact match only).
		{name: "unmapped_machine_type", bodies: map[string]string{testMachineTypePath: "projects/123/machineTypes/a3-highgpu-8g\n"}, wantPrefix: platformPrefix, wantSuffix: "; pass --platform", wantErrs: []string{`machine type "a3-highgpu-8g"`, "is not mapped in machine_type_platforms", `"` + testLookupConfigPath + `"`}, notWantErrs: []string{"--instance-name", "--zone", "prefix"}, wantPaths: mtOnly},
		{name: "unmapped_variant", bodies: map[string]string{testMachineTypePath: "projects/123/machineTypes/a4x-highgpu-4g-other\n"}, wantPrefix: platformPrefix, wantSuffix: "; pass --platform", wantErrs: []string{`machine type "a4x-highgpu-4g-other"`, "is not mapped in machine_type_platforms"}, notWantErrs: []string{"--instance-name", "--zone", "prefix"}, wantPaths: mtOnly},
		{name: "unmapped_with_identity_given", node: given, bodies: map[string]string{testMachineTypePath: "projects/123/machineTypes/a4x-ultragpu-8g"}, wantPrefix: platformPrefix, wantSuffix: "; pass --platform", wantErrs: []string{`machine type "a4x-ultragpu-8g"`}, notWantErrs: []string{"prefix"}, wantPaths: mtOnly},
		// The machine type lookup fails: every unresolved flag is named.
		{name: "machine_type_404", bodies: map[string]string{testMachineTypePath: ""}, wantPrefix: identityPrefix, wantSuffix: "; pass --platform, --instance-name, and --zone" + notReachable, wantErrs: []string{"HTTP 404"}, wantPaths: mtRetried},
		{name: "machine_type_404_identity_given", node: given, bodies: map[string]string{testMachineTypePath: ""}, wantPrefix: identityPrefix, wantSuffix: "; pass --platform" + notReachable, wantPaths: mtRetried},
		{name: "machine_type_404_zone_given", node: api.NodeIdentity{Zone: "us-east1-b"}, bodies: map[string]string{testMachineTypePath: ""}, wantPrefix: identityPrefix, wantSuffix: "; pass --platform and --instance-name" + notReachable, wantPaths: mtRetried},
		{name: "machine_type_not_utf8", bodies: map[string]string{testMachineTypePath: "projects/1/machineTypes/a4x-\xff"}, wantPrefix: identityPrefix, wantSuffix: "; pass --platform, --instance-name, and --zone" + notReachable, wantErrs: []string{"not valid UTF-8"}, wantPaths: mtRetried},
		{name: "machine_type_over_1024_bytes", bodies: map[string]string{testMachineTypePath: "projects/1/machineTypes/a4x-highgpu-4g" + strings.Repeat(" ", maxMetadataResponseBytes)}, wantPrefix: identityPrefix, wantSuffix: "; pass --platform, --instance-name, and --zone" + notReachable, wantErrs: []string{"larger than 1024 bytes"}, wantPaths: mtRetried},
		// The platform resolves, then an identity lookup fails.
		{name: "name_404_after_platform", bodies: map[string]string{testNamePath: ""}, wantPrefix: identityPrefix, wantSuffix: "; pass --instance-name and --zone" + notReachable, wantErrs: []string{"HTTP 404"}, notWantErrs: []string{"--platform"}, wantPaths: []string{testMachineTypePath, testNamePath, testNamePath, testNamePath}},
		{name: "zone_404_after_platform_and_name", bodies: map[string]string{testZonePath: ""}, wantPrefix: identityPrefix, wantSuffix: "; pass --zone" + notReachable, notWantErrs: []string{"--platform", "--instance-name"}, wantPaths: []string{testMachineTypePath, testNamePath, testZonePath, testZonePath, testZonePath}},
		{name: "bad_name_after_platform", bodies: map[string]string{testNamePath: "Bad_Name\n"}, wantPrefix: identityPrefix, wantSuffix: "; pass --instance-name", notWantErrs: []string{"--platform", "--zone"}, wantPaths: []string{testMachineTypePath, testNamePath}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			bodies := goodLookupBodies()
			for path, body := range tc.bodies {
				if body == "" {
					delete(bodies, path)
					continue
				}
				bodies[path] = body
			}
			mds := startAttrMDS(t, bodies)
			_, _, err := resolveNodeIdentity(t.Context(), nil, lookupConfig(mds.host(), nil), "", tc.node)
			if err == nil {
				t.Fatal("resolveNodeIdentity() succeeded, want error")
			}
			msg := err.Error()
			if !strings.HasPrefix(msg, tc.wantPrefix) || !strings.HasSuffix(msg, tc.wantSuffix) {
				t.Errorf("error = %q, want it to start with %q and end with %q", msg, tc.wantPrefix, tc.wantSuffix)
			}
			for _, sub := range tc.wantErrs {
				if !strings.Contains(msg, sub) {
					t.Errorf("error = %q, want it to contain %q", msg, sub)
				}
			}
			for _, sub := range tc.notWantErrs {
				if strings.Contains(msg, sub) {
					t.Errorf("error = %q, want it NOT to contain %q", msg, sub)
				}
			}
			assertMDSRequests(t, mds.recorded(), tc.wantPaths)
		})
	}
}

// TestResolveNodeIdentity_MachineTypeRetries checks that instance/machine-type
// gets the same retries as the identity attributes: HTTP 503 answers are
// retried up to 3 attempts, each on a fresh connection, and running out of
// attempts names every lookup flag.
func TestResolveNodeIdentity_MachineTypeRetries(t *testing.T) {
	mt := testMachineTypePath
	tests := []struct {
		name      string
		failures  int // How many machine type requests get HTTP 503 first.
		wantErr   bool
		wantPaths []string
	}{
		{name: "503_then_200", failures: 1, wantPaths: []string{mt, mt, testNamePath, testZonePath}},
		{name: "503_twice_then_200", failures: 2, wantPaths: []string{mt, mt, mt, testNamePath, testZonePath}},
		{name: "503_three_times", failures: 3, wantErr: true, wantPaths: []string{mt, mt, mt}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			bodies := goodLookupBodies()
			var served atomic.Int32
			mds := startTestMDS(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == mt && int(served.Add(1)) <= tc.failures {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				w.Header().Set("Metadata-Flavor", "Google")
				_, _ = io.WriteString(w, bodies[r.URL.Path])
			})
			client := newMDSClient(mds.host())
			platform, _, err := resolveNodeIdentityWithClient(t.Context(), nil, client, lookupConfig(mds.host(), nil), "", api.NodeIdentity{})
			if (err != nil) != tc.wantErr {
				t.Fatalf("resolveNodeIdentityWithClient() = (%q, %v), wantErr %t", platform, err, tc.wantErr)
			}
			if tc.wantErr && !strings.Contains(err.Error(), "HTTP 503; pass --platform, --instance-name, and --zone if") {
				t.Errorf("error = %q, want HTTP 503 naming every lookup flag", err)
			}
			if !tc.wantErr && platform != "gb200" {
				t.Errorf("platform = %q, want gb200", platform)
			}
			assertMDSRequests(t, mds.recorded(), tc.wantPaths)
			if conns := mds.connCount(); conns != len(tc.wantPaths) {
				t.Errorf("used %d connections for %d requests, want a fresh connection per attempt", conns, len(tc.wantPaths))
			}
		})
	}
}

// TestResolveNodeIdentity_TimeoutSharedAcrossLookups checks that one total
// timeout covers the machine type, instance name and zone lookups together:
// the machine type comes back at once and each identity answer within the
// timeout, but the three together do not.
func TestResolveNodeIdentity_TimeoutSharedAcrossLookups(t *testing.T) {
	bodies := goodLookupBodies()
	mds := startTestMDS(t, func(w http.ResponseWriter, r *http.Request) {
		// Answering the machine type at once leaves the whole timeout as
		// margin for it, so a slow machine cannot time it out.
		if r.URL.Path != testMachineTypePath {
			select {
			case <-time.After(200 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Metadata-Flavor", "Google")
		_, _ = io.WriteString(w, bodies[r.URL.Path])
	})
	client := newMDSClient(mds.host())
	client.httpClient.Timeout = 5 * time.Second
	client.totalTimeout = 300 * time.Millisecond

	start := time.Now()
	_, _, err := resolveNodeIdentityWithClient(t.Context(), nil, client, lookupConfig(mds.host(), nil), "", api.NodeIdentity{})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want context.DeadlineExceeded from the shared total timeout", err)
	}
	if !strings.HasSuffix(err.Error(), " if the Compute Engine metadata server is not reachable") {
		t.Errorf("error = %q, want it to name the flags still unresolved", err)
	}
	if n := len(mds.recorded()); n < 2 {
		t.Errorf("sent %d requests, want the machine type lookup to finish before the timeout", n)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("took %v, want the shared timeout to stop the lookups well under 1s", elapsed)
	}
}

// TestResolveNodeIdentity_ContextCancelledDuringMachineType cancels the run
// while it waits for instance/machine-type. The error is the bare
// context.Canceled, with no flag hint.
func TestResolveNodeIdentity_ContextCancelledDuringMachineType(t *testing.T) {
	mds, arrived := startStallingMDS(t, false, mdsMaxAttempts)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		select {
		case <-arrived:
			cancel()
		case <-ctx.Done():
		}
	}()
	_, _, err := resolveNodeIdentity(ctx, nil, lookupConfig(mds.host(), nil), "", api.NodeIdentity{})
	if err != context.Canceled {
		t.Errorf("error = %v, want context.Canceled", err)
	}
	assertMDSRequests(t, mds.recorded(), []string{testMachineTypePath})
}

// TestResolveNodeIdentity_HostileMachineTypeSanitized checks that a bad
// machine type is echoed quoted, with control characters escaped, and
// truncated at 128 runes.
func TestResolveNodeIdentity_HostileMachineTypeSanitized(t *testing.T) {
	const maxEchoedRunes = 128
	hostile := "projects/1/machineTypes/\n\x1b[31m" + strings.Repeat("é", 400)
	bodies := goodLookupBodies()
	bodies[testMachineTypePath] = hostile
	mds := startAttrMDS(t, bodies)
	_, _, err := resolveNodeIdentity(t.Context(), nil, lookupConfig(mds.host(), nil), "", api.NodeIdentity{})
	if err == nil {
		t.Fatal("resolveNodeIdentity() succeeded, want error")
	}
	msg := err.Error()
	if strings.ContainsAny(msg, "\n\r\x1b") || !utf8.ValidString(msg) {
		t.Fatalf("unsanitized error: %q", msg)
	}
	echoed, err := quotedValue(msg, `"projects/1/machineTypes/`)
	if err != nil {
		t.Fatalf("quotedValue(%q) error = %v, want the machine type echoed as a quoted string", msg, err)
	}
	kept, ok := strings.CutSuffix(echoed, "...")
	if !ok || utf8.RuneCountInString(kept) > maxEchoedRunes || !strings.HasPrefix(hostile, kept) {
		t.Errorf("echoed value %q, want the start of the metadata server value, at most %d runes, then ...", echoed, maxEchoedRunes)
	}
}
