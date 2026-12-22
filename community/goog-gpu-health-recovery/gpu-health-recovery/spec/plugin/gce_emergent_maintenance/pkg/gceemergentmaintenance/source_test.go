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

package gceemergentmaintenance

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
)

// shortRequestTimeout replaces requestTimeout in the tests that wait out the
// per-request timeout.
const shortRequestTimeout = 200 * time.Millisecond

// pendingEmergentState is the state payloadEmergentPending parses to.
var pendingEmergentState = maintenanceState{status: "PENDING", maintenanceType: "UNSCHEDULED", canReschedule: true}

// noneState is the state every NONE payload parses to.
var noneState = maintenanceState{status: "NONE"}

func TestMetadataHost_Success(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  string
	}{
		{name: "unset_defaults", value: "", want: "169.254.169.254"},
		{name: "ipv4", value: "169.254.169.254", want: "169.254.169.254"},
		{name: "ipv4_with_port", value: "127.0.0.1:8080", want: "127.0.0.1:8080"},
		{name: "http_prefix_stripped", value: "http://127.0.0.1:8080", want: "127.0.0.1:8080"},
		{name: "http_prefix_stripped_without_port", value: "http://metadata.google.internal", want: "metadata.google.internal"},
		{name: "host_name", value: "metadata.google.internal", want: "metadata.google.internal"},
		{name: "host_name_with_underscore_and_hyphen", value: "my_host-1.example:65535", want: "my_host-1.example:65535"},
		{name: "lowest_port", value: "localhost:1", want: "localhost:1"},
		{name: "ipv6", value: "[::1]", want: "[::1]"},
		{name: "ipv6_with_port", value: "[::1]:8080", want: "[::1]:8080"},
		{name: "ipv6_with_http_prefix", value: "http://[::1]:8080", want: "[::1]:8080"},
		{name: "ipv6_full", value: "[2001:db8::1]:80", want: "[2001:db8::1]:80"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := metadataHost(tc.value)

			if err != nil {
				t.Fatalf("metadataHost(%q) failed: %v", tc.value, err)
			}
			if got != tc.want {
				t.Errorf("metadataHost(%q) = %q, want %q", tc.value, got, tc.want)
			}
		})
	}
}

func TestMetadataHost_Errors(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  string
	}{
		// Schemes.
		{name: "https_scheme", value: "https://169.254.169.254", want: `invalid metadata_host "https://169.254.169.254": scheme "https" is not supported`},
		{name: "ftp_scheme", value: "ftp://169.254.169.254", want: `invalid metadata_host "ftp://169.254.169.254": scheme "ftp" is not supported`},
		{name: "uppercase_http_scheme", value: "HTTP://127.0.0.1:8080", want: `invalid metadata_host "HTTP://127.0.0.1:8080": scheme "HTTP" is not supported`},
		{name: "http_scheme_twice", value: "http://http://127.0.0.1", want: `invalid metadata_host "http://http://127.0.0.1": scheme "http" is not supported`},
		{name: "scheme_reported_before_path", value: "https://169.254.169.254/path", want: `invalid metadata_host "https://169.254.169.254/path": scheme "https" is not supported`},

		// Empty hosts.
		{name: "http_prefix_only", value: "http://", want: `invalid metadata_host "http://": host is empty`},
		{name: "port_only", value: ":8080", want: `invalid metadata_host ":8080": host is empty`},

		// Whitespace and control characters.
		{name: "space_before_port", value: "127.0.0.1 :8080", want: `invalid metadata_host "127.0.0.1 :8080": whitespace and control characters are not allowed`},
		{name: "whitespace_only", value: "   ", want: `invalid metadata_host "   ": whitespace and control characters are not allowed`},
		{name: "leading_space", value: " 127.0.0.1", want: `invalid metadata_host " 127.0.0.1": whitespace and control characters are not allowed`},
		{name: "trailing_newline", value: "127.0.0.1\n", want: `invalid metadata_host "127.0.0.1\n": whitespace and control characters are not allowed`},
		{name: "tab", value: "127.0.0.1\t", want: `invalid metadata_host "127.0.0.1\t": whitespace and control characters are not allowed`},
		{name: "nul_byte", value: "127.0.0.1\x00", want: `invalid metadata_host "127.0.0.1\x00": whitespace and control characters are not allowed`},

		// Anything after the host and port.
		{name: "path", value: "127.0.0.1:8080/computeMetadata", want: `invalid metadata_host "127.0.0.1:8080/computeMetadata": a path is not allowed`},
		{name: "trailing_slash", value: "http://127.0.0.1:8080/", want: `invalid metadata_host "http://127.0.0.1:8080/": a path is not allowed`},
		{name: "backslash", value: `127.0.0.1\computeMetadata`, want: `invalid metadata_host "127.0.0.1\\computeMetadata": a path is not allowed`},
		{name: "query", value: "127.0.0.1:8080?alt=json", want: `invalid metadata_host "127.0.0.1:8080?alt=json": a query is not allowed`},
		{name: "fragment", value: "127.0.0.1:8080#frag", want: `invalid metadata_host "127.0.0.1:8080#frag": a fragment is not allowed`},
		{name: "userinfo", value: "user@127.0.0.1:8080", want: `invalid metadata_host "user@127.0.0.1:8080": userinfo is not allowed`},

		// Ports.
		{name: "port_too_large", value: "127.0.0.1:99999", want: `invalid metadata_host "127.0.0.1:99999": invalid port "99999"`},
		{name: "port_just_too_large", value: "127.0.0.1:65536", want: `invalid metadata_host "127.0.0.1:65536": invalid port "65536"`},
		{name: "port_zero", value: "127.0.0.1:0", want: `invalid metadata_host "127.0.0.1:0": invalid port "0"`},
		{name: "port_not_a_number", value: "127.0.0.1:abc", want: `invalid metadata_host "127.0.0.1:abc": invalid port "abc"`},
		{name: "port_empty", value: "127.0.0.1:", want: `invalid metadata_host "127.0.0.1:": invalid port ""`},
		{name: "port_negative", value: "127.0.0.1:-1", want: `invalid metadata_host "127.0.0.1:-1": invalid port "-1"`},
		{name: "port_with_sign", value: "127.0.0.1:+80", want: `invalid metadata_host "127.0.0.1:+80": invalid port "+80"`},
		{name: "ipv6_port_empty", value: "[::1]:", want: `invalid metadata_host "[::1]:": invalid port ""`},
		{name: "ipv6_port_zero", value: "[::1]:0", want: `invalid metadata_host "[::1]:0": invalid port "0"`},

		// Hosts.
		{name: "unbracketed_ipv6", value: "::1", want: `invalid metadata_host "::1": invalid host ":"`},
		{name: "two_colons", value: "host:80:80", want: `invalid metadata_host "host:80:80": invalid host "host:80"`},
		{name: "non_ascii_host", value: "exämple.com", want: `invalid metadata_host "exämple.com": invalid host "exämple.com"`},
		{name: "percent_encoded_host", value: "127.0.0.1%2e", want: `invalid metadata_host "127.0.0.1%2e": invalid host "127.0.0.1%2e"`},
		{name: "ipv6_missing_close_bracket", value: "[::1", want: `invalid metadata_host "[::1": missing ']' after the IPv6 address`},
		{name: "ipv6_empty", value: "[]", want: `invalid metadata_host "[]": invalid IPv6 address ""`},
		{name: "ipv4_in_brackets", value: "[127.0.0.1]:80", want: `invalid metadata_host "[127.0.0.1]:80": invalid IPv6 address "127.0.0.1"`},
		{name: "ipv6_with_zone", value: "[fe80::1%eth0]", want: `invalid metadata_host "[fe80::1%eth0]": invalid IPv6 address "fe80::1%eth0"`},
		{name: "ipv6_not_an_address", value: "[host]", want: `invalid metadata_host "[host]": invalid IPv6 address "host"`},
		{name: "ipv6_text_after_bracket", value: "[::1]8080", want: `invalid metadata_host "[::1]8080": unexpected text after the IPv6 address`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := metadataHost(tc.value)

			if err == nil {
				t.Fatalf("metadataHost(%q) = %q, want an error", tc.value, got)
			}
			if err.Error() != tc.want {
				t.Errorf("metadataHost(%q) error = %q, want %q", tc.value, err, tc.want)
			}
			if got != "" {
				t.Errorf("metadataHost(%q) = %q with an error, want \"\"", tc.value, got)
			}
		})
	}
}

func TestNewSource_MDS(t *testing.T) {
	tests := []struct {
		name    string
		cfg     pluginConfig
		wantURL string
	}{
		{
			name:    "default_host",
			cfg:     pluginConfig{},
			wantURL: "http://169.254.169.254/computeMetadata/v1/instance/upcoming-maintenance?alt=json",
		},
		{
			name:    "host_override",
			cfg:     pluginConfig{metadataHost: "127.0.0.1:8080"},
			wantURL: "http://127.0.0.1:8080/computeMetadata/v1/instance/upcoming-maintenance?alt=json",
		},
		{
			name:    "host_override_with_http_prefix",
			cfg:     pluginConfig{metadataHost: "http://127.0.0.1:8080"},
			wantURL: "http://127.0.0.1:8080/computeMetadata/v1/instance/upcoming-maintenance?alt=json",
		},
		{
			name:    "ipv6_host_override",
			cfg:     pluginConfig{metadataHost: "[::1]:8080"},
			wantURL: "http://[::1]:8080/computeMetadata/v1/instance/upcoming-maintenance?alt=json",
		},
		{
			name:    "file_path_ignored",
			cfg:     pluginConfig{emFilePath: "/nonexistent/em.json"},
			wantURL: "http://169.254.169.254/computeMetadata/v1/instance/upcoming-maintenance?alt=json",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			src, err := newSource("mds", tc.cfg)

			if err != nil {
				t.Fatalf("newSource(mds, %+v) failed: %v", tc.cfg, err)
			}
			mds, ok := src.(*mdsSource)
			if !ok {
				t.Fatalf("newSource(mds, %+v) = %T, want *mdsSource", tc.cfg, src)
			}
			if mds.url != tc.wantURL {
				t.Errorf("newSource(mds, %+v) url = %q, want %q", tc.cfg, mds.url, tc.wantURL)
			}
			if got := src.label(); got != "mds" {
				t.Errorf("newSource(mds, %+v).label() = %q, want %q", tc.cfg, got, "mds")
			}
		})
	}
}

func TestNewSource_MDSInvalidHost(t *testing.T) {
	cfg := pluginConfig{metadataHost: "https://169.254.169.254"}

	src, err := newSource("mds", cfg)

	if err == nil {
		t.Fatalf("newSource(mds, %+v) = %v, want an error", cfg, src)
	}
	if want := `invalid metadata_host "https://169.254.169.254": scheme "https" is not supported`; err.Error() != want {
		t.Errorf("newSource(mds, %+v) error = %q, want %q", cfg, err, want)
	}
	if src != nil {
		t.Errorf("newSource(mds, %+v) = %v with an error, want nil", cfg, src)
	}
}

func TestNewSource_File(t *testing.T) {
	cfg := pluginConfig{
		emFilePath: "/tmp/em.json",
		// An invalid host must not matter in file mode.
		metadataHost: "https://169.254.169.254",
	}

	src, err := newSource("file", cfg)

	if err != nil {
		t.Fatalf("newSource(file, %+v) failed: %v", cfg, err)
	}
	file, ok := src.(*fileSource)
	if !ok {
		t.Fatalf("newSource(file, %+v) = %T, want *fileSource", cfg, src)
	}
	if file.path != "/tmp/em.json" {
		t.Errorf("newSource(file, %+v) path = %q, want %q", cfg, file.path, "/tmp/em.json")
	}
	if got := src.label(); got != "file" {
		t.Errorf("newSource(file, %+v).label() = %q, want %q", cfg, got, "file")
	}
}

func TestNewSource_FileWithoutPath(t *testing.T) {
	// A metadata host must not stand in for the missing path.
	cfg := pluginConfig{metadataHost: "127.0.0.1:8080"}

	src, err := newSource("file", cfg)

	if err == nil {
		t.Fatalf("newSource(file, %+v) = %v, want an error", cfg, src)
	}
	if want := `em_file_path must be set when params["source"] is "file"`; err.Error() != want {
		t.Errorf("newSource(file, %+v) error = %q, want %q", cfg, err, want)
	}
	if src != nil {
		t.Errorf("newSource(file, %+v) = %v with an error, want nil", cfg, src)
	}
}

func TestNewSource_UnknownMode(t *testing.T) {
	src, err := newSource("gke-k8s-api", pluginConfig{})

	if err == nil || src != nil {
		t.Errorf("newSource(gke-k8s-api) = %v, %v, want nil and an error", src, err)
	}
}

func TestMDSSourceRead_SendsMetadataRequest(t *testing.T) {
	mds := startFakeMDS(t, respond(http.StatusOK, payloadEmergentPending))
	src := newMDSSource(mds.host())

	a := src.read(context.Background())

	if a.err != nil {
		t.Fatalf("read() failed: %v", a.err)
	}
	want := []recordedRequest{{
		Method:         "GET",
		RequestURI:     wantRequestURI,
		MetadataFlavor: "Google",
	}}
	if diff := cmp.Diff(want, mds.recorded()); diff != "" {
		t.Errorf("read() sent requests mismatch (-want +got):\n%s", diff)
	}
}

// roundTripFunc is an http.RoundTripper that calls itself.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestMDSSourceRead_DefaultHost checks the request to the real metadata
// address, which no test may dial, through a fake transport.
func TestMDSSourceRead_DefaultHost(t *testing.T) {
	src, err := newSource("mds", pluginConfig{})
	if err != nil {
		t.Fatalf("newSource(mds) failed: %v", err)
	}
	mds, ok := src.(*mdsSource)
	if !ok {
		t.Fatalf("newSource(mds) = %T, want *mdsSource", src)
	}
	var gotMethod, gotURL, gotFlavor string
	mds.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		gotMethod, gotURL, gotFlavor = r.Method, r.URL.String(), r.Header.Get("Metadata-Flavor")
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader(payloadEmergentPending)),
			Request:    r,
		}, nil
	})

	a := src.read(context.Background())

	if a.err != nil {
		t.Fatalf("read() failed: %v", a.err)
	}
	if a.state != pendingEmergentState {
		t.Errorf("read() state = %+v, want %+v", a.state, pendingEmergentState)
	}
	if gotMethod != "GET" {
		t.Errorf("read() sent method %q, want GET", gotMethod)
	}
	if want := "http://169.254.169.254/computeMetadata/v1/instance/upcoming-maintenance?alt=json"; gotURL != want {
		t.Errorf("read() requested %q, want %q", gotURL, want)
	}
	if gotFlavor != "Google" {
		t.Errorf("read() sent Metadata-Flavor %q, want %q", gotFlavor, "Google")
	}
}

func TestMDSSourceRead_IgnoresProxyEnvironment(t *testing.T) {
	for _, key := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy"} {
		t.Setenv(key, "http://proxy.invalid:3128")
	}
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	src := newMDSSource("metadata.invalid:8080")
	transport, ok := src.client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("mdsSource transport = %T, want *http.Transport", src.client.Transport)
	}
	var dialed []string
	transport.DialContext = func(_ context.Context, _, addr string) (net.Conn, error) {
		dialed = append(dialed, addr)
		return nil, errors.New("dialing is disabled in this test")
	}

	a := src.read(context.Background())

	if a.err == nil {
		t.Fatalf("read() = %+v, want the dial error", a)
	}
	if diff := cmp.Diff([]string{"metadata.invalid:8080"}, dialed); diff != "" {
		t.Errorf("read() dialed addresses mismatch (-want +got):\n%s", diff)
	}
}

func TestMDSSourceRead_UsesOneConnectionPerAttempt(t *testing.T) {
	mds := startFakeMDS(t, respond(http.StatusOK, payloadEmergentPending))
	src := newMDSSource(mds.host())

	for i := 0; i < 3; i++ {
		if a := src.read(context.Background()); a.err != nil {
			t.Fatalf("read() #%d failed: %v", i+1, a.err)
		}
	}

	if got := mds.connCount(); got != 3 {
		t.Errorf("3 reads opened %d connections, want 3", got)
	}
}

func TestMDSSourceRead_Success(t *testing.T) {
	prettyPrinted := "{\n  \"maintenance_status\": \"PENDING\",\n  \"type\": \"UNSCHEDULED\",\n  \"can_reschedule\": true,\n  \"window_start_time\": \"2026-11-05T02:00:00Z\"\n}\n"

	tests := []struct {
		name      string
		code      int
		body      string
		wantState maintenanceState
	}{
		{name: "ok_pending", code: http.StatusOK, body: payloadEmergentPending, wantState: pendingEmergentState},
		{name: "ok_pretty_printed_kept_verbatim", code: http.StatusOK, body: prettyPrinted, wantState: pendingEmergentState},
		{name: "ok_ongoing", code: http.StatusOK, body: `{"can_reschedule":"false","maintenance_status":"ONGOING","type":"SCHEDULED"}`, wantState: maintenanceState{status: "ONGOING", maintenanceType: "SCHEDULED"}},
		{name: "ok_none_literal", code: http.StatusOK, body: `NONE`, wantState: noneState},
		{name: "ok_none_json_string", code: http.StatusOK, body: `"NONE"`, wantState: noneState},
		{name: "ok_none_padded", code: http.StatusOK, body: "  none\n", wantState: noneState},
		{name: "ok_no_notifications", code: http.StatusOK, body: payloadNoNotifications, wantState: noneState},
		{name: "unavailable_no_notifications", code: http.StatusServiceUnavailable, body: payloadNoNotifications, wantState: noneState},
		{name: "unavailable_no_notifications_mixed_case", code: http.StatusServiceUnavailable, body: `{"error":"No Notifications have been received yet"}`, wantState: noneState},
		{name: "unavailable_no_notifications_padded", code: http.StatusServiceUnavailable, body: " " + payloadNoNotifications + "\n", wantState: noneState},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mds := startFakeMDS(t, respond(tc.code, tc.body))
			src := newMDSSource(mds.host())

			a := src.read(context.Background())

			if a.err != nil {
				t.Fatalf("read() of HTTP %d %q failed: %v", tc.code, tc.body, a.err)
			}
			if a.state != tc.wantState {
				t.Errorf("read() of HTTP %d %q state = %+v, want %+v", tc.code, tc.body, a.state, tc.wantState)
			}
			if a.raw != tc.body {
				t.Errorf("read() of HTTP %d %q raw = %q, want the body verbatim", tc.code, tc.body, a.raw)
			}
			if n := mds.requestCount(); n != 1 {
				t.Errorf("read() sent %d requests, want 1", n)
			}
		})
	}
}

func TestMDSSourceRead_UnparseableOKBody(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		wantErr string
		wantRaw string
	}{
		{
			name:    "empty",
			body:    "",
			wantErr: "parsing upcoming-maintenance payload: empty response body from mds",
			wantRaw: "",
		},
		{
			name:    "whitespace_only",
			body:    "   \n ",
			wantErr: "parsing upcoming-maintenance payload: empty response body from mds",
			wantRaw: "   \n ",
		},
		{
			name:    "unrecognized_status",
			body:    `{"maintenance_status":"UNKNOWN","type":"UNSCHEDULED","can_reschedule":"true"}`,
			wantErr: `parsing upcoming-maintenance payload: unrecognized maintenance_status "UNKNOWN"`,
			wantRaw: `{"maintenance_status":"UNKNOWN","type":"UNSCHEDULED","can_reschedule":"true"}`,
		},
		{
			name:    "json_null",
			body:    `null`,
			wantErr: "parsing upcoming-maintenance payload: not a JSON object",
			wantRaw: `null`,
		},
		{
			name:    "error_other_than_no_notifications",
			body:    `{"error":"permission denied"}`,
			wantErr: `parsing upcoming-maintenance payload: unrecognized error value "permission denied"`,
			wantRaw: `{"error":"permission denied"}`,
		},
		{
			name:    "invalid_utf8_not_kept",
			body:    "{\"maintenance_status\":\"\xff\xfe\"}",
			wantErr: "parsing upcoming-maintenance payload: response body from mds is not valid UTF-8",
			wantRaw: "",
		},
		{
			name:    "larger_than_one_mib_not_kept",
			body:    payloadEmergentPending + strings.Repeat(" ", oneMiB+1-len(payloadEmergentPending)),
			wantErr: "parsing upcoming-maintenance payload: response body from mds is larger than 1048576 bytes",
			wantRaw: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mds := startFakeMDS(t, respond(http.StatusOK, tc.body))
			src := newMDSSource(mds.host())

			a := src.read(context.Background())

			if a.err == nil {
				t.Fatalf("read() = %+v, want an error", a.state)
			}
			if a.err.Error() != tc.wantErr {
				t.Errorf("read() error = %q, want %q", a.err, tc.wantErr)
			}
			if a.raw != tc.wantRaw {
				t.Errorf("read() raw has %d bytes %.80q, want %q", len(a.raw), a.raw, tc.wantRaw)
			}
			if n := mds.requestCount(); n != 1 {
				t.Errorf("read() sent %d requests, want 1: read must not retry", n)
			}
		})
	}
}

func TestMDSSourceRead_OKBodyOfExactlyOneMiB(t *testing.T) {
	body := payloadEmergentPending + strings.Repeat(" ", oneMiB-len(payloadEmergentPending))
	mds := startFakeMDS(t, respond(http.StatusOK, body))
	src := newMDSSource(mds.host())

	a := src.read(context.Background())

	if a.err != nil {
		t.Fatalf("read() of a %d-byte body failed: %v", len(body), a.err)
	}
	if a.state != pendingEmergentState {
		t.Errorf("read() state = %+v, want %+v", a.state, pendingEmergentState)
	}
	if a.raw != body {
		t.Errorf("read() raw has %d bytes, want the %d-byte body verbatim", len(a.raw), len(body))
	}
}

func TestMDSSourceRead_StatusErrors(t *testing.T) {
	tests := []struct {
		name    string
		code    int
		body    string
		wantRaw string
	}{
		{name: "not_found", code: http.StatusNotFound, body: "not found", wantRaw: "not found"},
		{name: "not_found_empty_body", code: http.StatusNotFound, body: "", wantRaw: ""},
		{name: "internal_server_error", code: http.StatusInternalServerError, body: "err1", wantRaw: "err1"},
		{name: "bad_gateway_html", code: http.StatusBadGateway, body: "<html>502</html>", wantRaw: "<html>502</html>"},
		{name: "forbidden", code: http.StatusForbidden, body: "forbidden", wantRaw: "forbidden"},
		{name: "created_is_not_ok", code: http.StatusCreated, body: payloadEmergentPending, wantRaw: payloadEmergentPending},
		{name: "no_notifications_on_500", code: http.StatusInternalServerError, body: payloadNoNotifications, wantRaw: payloadNoNotifications},
		{name: "no_notifications_on_404", code: http.StatusNotFound, body: payloadNoNotifications, wantRaw: payloadNoNotifications},
		{name: "no_notifications_on_403", code: http.StatusForbidden, body: payloadNoNotifications, wantRaw: payloadNoNotifications},
		{name: "unavailable_empty_body", code: http.StatusServiceUnavailable, body: "", wantRaw: ""},
		{name: "unavailable_plain_text", code: http.StatusServiceUnavailable, body: "Service Unavailable", wantRaw: "Service Unavailable"},
		{name: "unavailable_other_error", code: http.StatusServiceUnavailable, body: `{"error":"backend unavailable"}`, wantRaw: `{"error":"backend unavailable"}`},
		{name: "unavailable_empty_error", code: http.StatusServiceUnavailable, body: `{"error":""}`, wantRaw: `{"error":""}`},
		{name: "unavailable_none_literal", code: http.StatusServiceUnavailable, body: "NONE", wantRaw: "NONE"},
		{name: "unavailable_none_json_string", code: http.StatusServiceUnavailable, body: `"NONE"`, wantRaw: `"NONE"`},
		{name: "unavailable_pending_payload", code: http.StatusServiceUnavailable, body: payloadEmergentPending, wantRaw: payloadEmergentPending},
		{name: "unavailable_ambiguous_no_notifications", code: http.StatusServiceUnavailable, body: `{"error":"no notifications","type":"UNSCHEDULED"}`, wantRaw: `{"error":"no notifications","type":"UNSCHEDULED"}`},
		{name: "not_found_invalid_utf8_not_kept", code: http.StatusNotFound, body: "\xff\xfe", wantRaw: ""},
		{name: "unavailable_invalid_utf8_not_kept", code: http.StatusServiceUnavailable, body: "\xff\xfe", wantRaw: ""},
		{name: "unavailable_larger_than_one_mib_not_kept", code: http.StatusServiceUnavailable, body: payloadNoNotifications + strings.Repeat(" ", oneMiB), wantRaw: ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mds := startFakeMDS(t, respond(tc.code, tc.body))
			src := newMDSSource(mds.host())

			a := src.read(context.Background())

			if a.err == nil {
				t.Fatalf("read() of HTTP %d = %+v, want an error", tc.code, a.state)
			}
			if want := mds.statusReason(tc.code); a.err.Error() != want {
				t.Errorf("read() of HTTP %d error = %q, want %q", tc.code, a.err, want)
			}
			if a.raw != tc.wantRaw {
				t.Errorf("read() of HTTP %d raw has %d bytes %.80q, want %q", tc.code, len(a.raw), a.raw, tc.wantRaw)
			}
			if n := mds.requestCount(); n != 1 {
				t.Errorf("read() sent %d requests, want 1: read must not retry", n)
			}
		})
	}
}

func TestMDSSourceRead_DoesNotFollowRedirects(t *testing.T) {
	for _, code := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusTemporaryRedirect} {
		t.Run(fmt.Sprintf("http_%d", code), func(t *testing.T) {
			mds := startFakeMDS(t,
				func(w http.ResponseWriter, r *http.Request) {
					http.Redirect(w, r, "/redirected", code)
				},
				respond(http.StatusOK, payloadEmergentPending),
			)
			src := newMDSSource(mds.host())

			a := src.read(context.Background())

			if a.err == nil {
				t.Fatalf("read() of HTTP %d = %+v, want an error", code, a.state)
			}
			if want := mds.statusReason(code); a.err.Error() != want {
				t.Errorf("read() of HTTP %d error = %q, want %q", code, a.err, want)
			}
			if n := mds.requestCount(); n != 1 {
				t.Errorf("read() sent %d requests, want 1: the redirect must not be followed", n)
			}
		})
	}
}

func TestMDSSourceRead_NetworkErrors(t *testing.T) {
	tests := []struct {
		name    string
		handler http.HandlerFunc
	}{
		{name: "connection_closed_before_response", handler: closeConnection},
		{name: "connection_closed_mid_body", handler: truncateBody},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mds := startFakeMDS(t, tc.handler)
			src := newMDSSource(mds.host())

			a := src.read(context.Background())

			if a.err == nil {
				t.Fatalf("read() = %+v, want an error", a.state)
			}
			if !strings.HasPrefix(a.err.Error(), "querying upcoming-maintenance from mds: ") {
				t.Errorf("read() error = %q, want the prefix %q", a.err, "querying upcoming-maintenance from mds: ")
			}
			if strings.Contains(a.err.Error(), `Get "`) {
				t.Errorf("read() error = %q, want the HTTP client's `Get \"<url>\": ` dropped", a.err)
			}
			if a.raw != "" {
				t.Errorf("read() raw = %q, want \"\": a partial body must not be kept", a.raw)
			}
		})
	}
}

func TestMDSSourceRead_RequestCannotBeBuilt(t *testing.T) {
	// metadataHost rejects control characters, so newMDSSource never builds a
	// URL like this one.
	requests := 0
	src := &mdsSource{
		url: "http://metadata\x7f/computeMetadata/v1/instance/upcoming-maintenance?alt=json",
		client: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			requests++
			return nil, errors.New("no request expected")
		})},
	}

	a := src.read(context.Background())

	if a.err == nil {
		t.Fatalf("read() = %+v, want an error", a.state)
	}
	if !strings.HasPrefix(a.err.Error(), "querying upcoming-maintenance from mds: ") {
		t.Errorf("read() error = %q, want the prefix %q", a.err, "querying upcoming-maintenance from mds: ")
	}
	if a.raw != "" {
		t.Errorf("read() raw = %q, want \"\"", a.raw)
	}
	if requests != 0 {
		t.Errorf("read() sent %d requests, want 0", requests)
	}
}

func TestMDSSourceRead_ConnectionRefused(t *testing.T) {
	// Reserve a port and free it, so that nothing listens on it.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen failed: %v", err)
	}
	host := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatalf("listener.Close failed: %v", err)
	}
	src := newMDSSource(host)

	a := src.read(context.Background())

	if a.err == nil {
		t.Fatalf("read() = %+v, want an error", a.state)
	}
	if !strings.HasPrefix(a.err.Error(), "querying upcoming-maintenance from mds: ") {
		t.Errorf("read() error = %q, want the prefix %q", a.err, "querying upcoming-maintenance from mds: ")
	}
	if !strings.Contains(a.err.Error(), "connection refused") {
		t.Errorf("read() error = %q, want it to say %q", a.err, "connection refused")
	}
	if a.raw != "" {
		t.Errorf("read() raw = %q, want \"\"", a.raw)
	}
}

func TestMDSSourceRead_RequestTimeout(t *testing.T) {
	tests := []struct {
		name string
		// handler returns the handler of the request that times out.
		handler func(release <-chan struct{}) http.HandlerFunc
	}{
		{
			name:    "no_response_headers",
			handler: hangUntil,
		},
		{
			name: "body_stalls_after_headers",
			handler: func(release <-chan struct{}) http.HandlerFunc {
				return dripThenHang(`{"maintenance_status":"PENDING",`, release)
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			release := make(chan struct{})
			mds := startFakeMDS(t, tc.handler(release))
			t.Cleanup(func() { close(release) })
			src := newMDSSource(mds.host())
			src.client.Timeout = shortRequestTimeout

			a := src.read(context.Background())

			if a.err == nil {
				t.Fatalf("read() = %+v, want a timeout", a.state)
			}
			if !strings.HasPrefix(a.err.Error(), "querying upcoming-maintenance from mds: ") {
				t.Errorf("read() error = %q, want the prefix %q", a.err, "querying upcoming-maintenance from mds: ")
			}
			if !strings.Contains(a.err.Error(), "Client.Timeout") {
				t.Errorf("read() error = %q, want it to name the client timeout", a.err)
			}
			if a.raw != "" {
				t.Errorf("read() raw = %q, want \"\": a partial body must not be kept", a.raw)
			}
		})
	}
}

func TestMDSSourceRead_DefaultRequestTimeout(t *testing.T) {
	src := newMDSSource("169.254.169.254")

	if got, want := src.client.Timeout, 5*time.Second; got != want {
		t.Errorf("newMDSSource client timeout = %v, want %v", got, want)
	}
}

func TestMDSSourceRead_CancelledContext(t *testing.T) {
	t.Run("before_the_request", func(t *testing.T) {
		mds := startFakeMDS(t, respond(http.StatusOK, payloadEmergentPending))
		src := newMDSSource(mds.host())
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		a := src.read(ctx)

		if a.err != context.Canceled {
			t.Errorf("read() error = %v, want context.Canceled itself", a.err)
		}
		if n := mds.requestCount(); n != 0 {
			t.Errorf("read() sent %d requests, want 0", n)
		}
	})

	t.Run("during_the_request", func(t *testing.T) {
		release := make(chan struct{})
		arrived := make(chan struct{})
		var once sync.Once
		mds := startFakeMDS(t, func(w http.ResponseWriter, r *http.Request) {
			once.Do(func() { close(arrived) })
			hangUntil(release)(w, r)
		})
		t.Cleanup(func() { close(release) })
		src := newMDSSource(mds.host())
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			select {
			case <-arrived:
				cancel()
			case <-ctx.Done():
			}
		}()

		a := src.read(ctx)

		if a.err != context.Canceled {
			t.Errorf("read() error = %v, want context.Canceled itself", a.err)
		}
		if a.raw != "" {
			t.Errorf("read() raw = %q, want \"\"", a.raw)
		}
	})

	t.Run("deadline_during_the_request", func(t *testing.T) {
		release := make(chan struct{})
		mds := startFakeMDS(t, hangUntil(release))
		t.Cleanup(func() { close(release) })
		src := newMDSSource(mds.host())
		ctx, cancel := context.WithTimeout(context.Background(), shortRequestTimeout)
		defer cancel()

		a := src.read(ctx)

		if a.err != context.DeadlineExceeded {
			t.Errorf("read() error = %v, want context.DeadlineExceeded itself", a.err)
		}
	})
}

func TestQueryError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{
			name: "plain_error",
			err:  errors.New("unexpected EOF"),
			want: "querying upcoming-maintenance from mds: unexpected EOF",
		},
		{
			name: "url_error_unwrapped",
			err:  &url.Error{Op: "Get", URL: "http://169.254.169.254/x", Err: errors.New("connection refused")},
			want: "querying upcoming-maintenance from mds: connection refused",
		},
		{
			name: "wrapped_url_error_unwrapped",
			err:  fmt.Errorf("outer: %w", &url.Error{Op: "Get", URL: "http://169.254.169.254/x", Err: errors.New("connection reset")}),
			want: "querying upcoming-maintenance from mds: connection reset",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := queryError(context.Background(), tc.err)

			if got.Error() != tc.want {
				t.Errorf("queryError(live ctx, %q) = %q, want %q", tc.err, got, tc.want)
			}
		})
	}
}

func TestQueryError_CancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := &url.Error{Op: "Get", URL: "http://169.254.169.254/x", Err: errors.New("connection refused")}

	got := queryError(ctx, err)

	if got != context.Canceled {
		t.Errorf("queryError(cancelled ctx, %q) = %v, want context.Canceled itself", err, got)
	}
}

func TestFileSourceRead_Success(t *testing.T) {
	tests := []struct {
		name      string
		content   string
		wantRaw   string
		wantState maintenanceState
	}{
		{
			name:      "object",
			content:   `{"upcoming_maintenance":{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":true}}`,
			wantRaw:   `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":true}`,
			wantState: pendingEmergentState,
		},
		{
			name:      "pretty_printed_object_compacted",
			content:   "{\n  \"upcoming_maintenance\": {\n    \"maintenance_status\": \"PENDING\",\n    \"type\": \"UNSCHEDULED\",\n    \"can_reschedule\": true\n  }\n}\n",
			wantRaw:   `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":true}`,
			wantState: pendingEmergentState,
		},
		{
			name:      "object_with_unknown_keys",
			content:   `{"upcoming_maintenance":` + payloadEmergentPending + `}`,
			wantRaw:   payloadEmergentPending,
			wantState: pendingEmergentState,
		},
		{
			name:      "object_no_notifications",
			content:   `{"upcoming_maintenance":` + payloadNoNotifications + `}`,
			wantRaw:   payloadNoNotifications,
			wantState: noneState,
		},
		{
			name:      "string_none",
			content:   `{"upcoming_maintenance":"NONE"}`,
			wantRaw:   `NONE`,
			wantState: noneState,
		},
		{
			name:      "string_none_json_string",
			content:   `{"upcoming_maintenance":"\"NONE\""}`,
			wantRaw:   `"NONE"`,
			wantState: noneState,
		},
		{
			name:      "stringified_object",
			content:   `{"upcoming_maintenance":"{\"maintenance_status\":\"PENDING\",\"type\":\"UNSCHEDULED\",\"can_reschedule\":\"true\"}"}`,
			wantRaw:   `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":"true"}`,
			wantState: pendingEmergentState,
		},
		{
			name:      "stringified_object_kept_verbatim",
			content:   `{"upcoming_maintenance":"{ \"maintenance_status\": \"ONGOING\", \"type\": \"SCHEDULED\", \"can_reschedule\": false }\n"}`,
			wantRaw:   "{ \"maintenance_status\": \"ONGOING\", \"type\": \"SCHEDULED\", \"can_reschedule\": false }\n",
			wantState: maintenanceState{status: "ONGOING", maintenanceType: "SCHEDULED"},
		},
		{
			name:      "key_omitted",
			content:   `{}`,
			wantRaw:   ``,
			wantState: noneState,
		},
		{
			name:      "null",
			content:   `{"upcoming_maintenance":null}`,
			wantRaw:   ``,
			wantState: noneState,
		},
		{
			name:      "empty_string",
			content:   `{"upcoming_maintenance":""}`,
			wantRaw:   ``,
			wantState: noneState,
		},
		{
			name:      "whitespace_only_string",
			content:   `{"upcoming_maintenance":"  \t\n "}`,
			wantRaw:   "  \t\n ",
			wantState: noneState,
		},
		{
			name:      "whitespace_around_wrapper",
			content:   "\n {\"upcoming_maintenance\":\"NONE\"} \n",
			wantRaw:   `NONE`,
			wantState: noneState,
		},
		{
			name:      "file_of_exactly_one_mib",
			content:   `{"upcoming_maintenance":"NONE"}` + strings.Repeat(" ", oneMiB-len(`{"upcoming_maintenance":"NONE"}`)),
			wantRaw:   `NONE`,
			wantState: noneState,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			src := &fileSource{path: writeTempFile(t, tc.content)}

			a := src.read(context.Background())

			if a.err != nil {
				t.Fatalf("read() of %.200q failed: %v", tc.content, a.err)
			}
			if a.state != tc.wantState {
				t.Errorf("read() of %.200q state = %+v, want %+v", tc.content, a.state, tc.wantState)
			}
			if a.raw != tc.wantRaw {
				t.Errorf("read() of %.200q raw = %q, want %q", tc.content, a.raw, tc.wantRaw)
			}
		})
	}
}

func TestFileSourceRead_InvalidContent(t *testing.T) {
	tests := []struct {
		name    string
		content string
		wantErr string
		wantRaw string
	}{
		// The wrapper.
		{
			name:    "empty_file",
			content: ``,
			wantErr: `parsing upcoming-maintenance payload: decoding em_file_path file: unexpected end of JSON input`,
		},
		{
			name:    "top_level_string",
			content: `"NONE"`,
			wantErr: `parsing upcoming-maintenance payload: decoding em_file_path file: not a JSON object`,
		},
		{
			name:    "top_level_array",
			content: `[]`,
			wantErr: `parsing upcoming-maintenance payload: decoding em_file_path file: not a JSON object`,
		},
		{
			name:    "top_level_payload_without_wrapper",
			content: `{"maintenance_status":"PENDING"}`,
			wantErr: `parsing upcoming-maintenance payload: unsupported top-level key "maintenance_status" in em_file_path file, want only "upcoming_maintenance"`,
		},
		{
			name:    "truncated_wrapper",
			content: `{"upcoming_maintenance":"NONE"`,
			wantErr: `parsing upcoming-maintenance payload: decoding em_file_path file: unexpected end of JSON input`,
		},
		{
			name:    "trailing_junk",
			content: `{"upcoming_maintenance":"NONE"} junk`,
			wantErr: `parsing upcoming-maintenance payload: decoding em_file_path file: unexpected data after the JSON object`,
		},
		{
			name:    "duplicate_key",
			content: `{"upcoming_maintenance":"NONE","upcoming_maintenance":"NONE"}`,
			wantErr: `parsing upcoming-maintenance payload: decoding em_file_path file: duplicate key "upcoming_maintenance"`,
		},
		{
			name:    "misspelled_key",
			content: `{"upcoming_maintenence":"NONE"}`,
			wantErr: `parsing upcoming-maintenance payload: unsupported top-level key "upcoming_maintenence" in em_file_path file, want only "upcoming_maintenance"`,
		},
		{
			name:    "capitalized_key",
			content: `{"Upcoming_Maintenance":"NONE"}`,
			wantErr: `parsing upcoming-maintenance payload: unsupported top-level key "Upcoming_Maintenance" in em_file_path file, want only "upcoming_maintenance"`,
		},
		{
			name:    "camel_case_key",
			content: `{"upcomingMaintenance":"NONE"}`,
			wantErr: `parsing upcoming-maintenance payload: unsupported top-level key "upcomingMaintenance" in em_file_path file, want only "upcoming_maintenance"`,
		},
		{
			name:    "extra_key",
			content: `{"upcoming_maintenance":` + payloadEmergentPending + `,"extra":1}`,
			wantErr: `parsing upcoming-maintenance payload: unsupported top-level key "extra" in em_file_path file, want only "upcoming_maintenance"`,
		},
		{
			name:    "invalid_utf8_not_kept",
			content: "{\"upcoming_maintenance\":\"\xff\xfe\"}",
			wantErr: `parsing upcoming-maintenance payload: em_file_path file is not valid UTF-8`,
		},
		{
			name:    "larger_than_one_mib_not_kept",
			content: `{"upcoming_maintenance":"NONE"}` + strings.Repeat(" ", oneMiB),
			wantErr: `parsing upcoming-maintenance payload: em_file_path file is larger than 1048576 bytes`,
		},

		// The upcoming_maintenance value.
		{
			name:    "value_number",
			content: `{"upcoming_maintenance":123}`,
			wantErr: `parsing upcoming-maintenance payload: upcoming_maintenance must be a JSON object or string, got 123`,
		},
		{
			name:    "value_array",
			content: `{"upcoming_maintenance":[]}`,
			wantErr: `parsing upcoming-maintenance payload: upcoming_maintenance must be a JSON object or string, got []`,
		},
		{
			name:    "value_boolean",
			content: `{"upcoming_maintenance":true}`,
			wantErr: `parsing upcoming-maintenance payload: upcoming_maintenance must be a JSON object or string, got true`,
		},
		{
			name:    "value_empty_object",
			content: `{"upcoming_maintenance":{}}`,
			wantErr: `parsing upcoming-maintenance payload: missing maintenance_status`,
			wantRaw: `{}`,
		},
		{
			name:    "value_stringified_empty_object",
			content: `{"upcoming_maintenance":"{}"}`,
			wantErr: `parsing upcoming-maintenance payload: missing maintenance_status`,
			wantRaw: `{}`,
		},
		{
			name:    "value_object_with_unrecognized_status",
			content: `{"upcoming_maintenance": {"maintenance_status": "UNKNOWN", "type": "UNSCHEDULED", "can_reschedule": true}}`,
			wantErr: `parsing upcoming-maintenance payload: unrecognized maintenance_status "UNKNOWN"`,
			wantRaw: `{"maintenance_status":"UNKNOWN","type":"UNSCHEDULED","can_reschedule":true}`,
		},
		{
			name:    "value_object_with_duplicate_key",
			content: `{"upcoming_maintenance":{"type":"SCHEDULED","type":"UNSCHEDULED"}}`,
			wantErr: `parsing upcoming-maintenance payload: duplicate key "type"`,
			wantRaw: `{"type":"SCHEDULED","type":"UNSCHEDULED"}`,
		},
		{
			name:    "value_stringified_array",
			content: `{"upcoming_maintenance":"[]"}`,
			wantErr: `parsing upcoming-maintenance payload: not a JSON object`,
			wantRaw: `[]`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			src := &fileSource{path: writeTempFile(t, tc.content)}

			a := src.read(context.Background())

			if a.err == nil {
				t.Fatalf("read() of %.200q = %+v, want an error", tc.content, a.state)
			}
			if a.err.Error() != tc.wantErr {
				t.Errorf("read() of %.200q error = %q, want %q", tc.content, a.err, tc.wantErr)
			}
			if a.raw != tc.wantRaw {
				t.Errorf("read() of %.200q raw = %.200q, want %q", tc.content, a.raw, tc.wantRaw)
			}
		})
	}
}

func TestFileSourceRead_UnreadablePaths(t *testing.T) {
	tests := []struct {
		name string
		// path prepares the file system and returns the path to read.
		path func(t *testing.T) string
		// wantCause ends the error, after `reading em_file_path "<path>": `.
		wantCause string
	}{
		{
			name: "missing_file",
			path: func(t *testing.T) string {
				return filepath.Join(t.TempDir(), "missing.json")
			},
			wantCause: "no such file or directory",
		},
		{
			name: "missing_directory",
			path: func(t *testing.T) string {
				return filepath.Join(t.TempDir(), "missing", "em.json")
			},
			wantCause: "no such file or directory",
		},
		{
			name: "directory",
			path: func(t *testing.T) string {
				return t.TempDir()
			},
			wantCause: "not a regular file",
		},
		{
			name: "broken_symlink",
			path: func(t *testing.T) string {
				dir := t.TempDir()
				link := filepath.Join(dir, "em.json")
				if err := os.Symlink(filepath.Join(dir, "missing.json"), link); err != nil {
					t.Fatalf("os.Symlink failed: %v", err)
				}
				return link
			},
			wantCause: "no such file or directory",
		},
		{
			name: "fifo_without_writer",
			path: func(t *testing.T) string {
				fifo := filepath.Join(t.TempDir(), "em.fifo")
				if err := syscall.Mkfifo(fifo, 0o600); err != nil {
					t.Fatalf("syscall.Mkfifo failed: %v", err)
				}
				return fifo
			},
			wantCause: "not a regular file",
		},
		{
			name: "character_device",
			path: func(t *testing.T) string {
				return "/dev/zero"
			},
			wantCause: "not a regular file",
		},
		{
			name: "no_read_permission",
			path: func(t *testing.T) string {
				if os.Getuid() == 0 {
					t.Skip("root can read a file whatever its permissions")
				}
				path := writeTempFile(t, `{"upcoming_maintenance":"NONE"}`)
				if err := os.Chmod(path, 0); err != nil {
					t.Fatalf("os.Chmod failed: %v", err)
				}
				return path
			},
			wantCause: "permission denied",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := tc.path(t)
			src := &fileSource{path: path}

			a := src.read(context.Background())

			if a.err == nil {
				t.Fatalf("read() of %s = %+v, want an error", path, a.state)
			}
			wantPrefix := fmt.Sprintf("reading em_file_path %q: ", path)
			if got := a.err.Error(); !strings.HasPrefix(got, wantPrefix) || !strings.HasSuffix(got, tc.wantCause) {
				t.Errorf("read() of %s error = %q, want %q ... %q", path, got, wantPrefix, tc.wantCause)
			}
			if a.raw != "" {
				t.Errorf("read() of %s raw = %q, want \"\"", path, a.raw)
			}
		})
	}
}

func TestFileSourceRead_ReadsTheFileAgainOnEveryAttempt(t *testing.T) {
	path := writeTempFile(t, `{"upcoming_maintenance":"NONE"}`)
	src := &fileSource{path: path}

	first := src.read(context.Background())
	if err := os.WriteFile(path, []byte(`{"upcoming_maintenance":`+payloadEmergentPending+`}`), 0o600); err != nil {
		t.Fatalf("os.WriteFile(%q) failed: %v", path, err)
	}
	second := src.read(context.Background())

	if first.err != nil || first.state != noneState {
		t.Errorf("first read() = %+v, %v, want %+v", first.state, first.err, noneState)
	}
	if second.err != nil || second.state != pendingEmergentState {
		t.Errorf("second read() = %+v, %v, want %+v", second.state, second.err, pendingEmergentState)
	}
}

// scriptedSource is a source whose n-th read returns attempts[n-1]. A read
// past the end of the script fails.
type scriptedSource struct {
	attempts []attempt
	// onRead, if set, runs at the start of every read with the read's number.
	onRead func(n int)
	// reads counts the reads so far.
	reads int
}

func (s *scriptedSource) label() string { return "scripted" }

func (s *scriptedSource) read(context.Context) attempt {
	s.reads++
	if s.onRead != nil {
		s.onRead(s.reads)
	}
	if s.reads > len(s.attempts) {
		return attempt{err: fmt.Errorf("scriptedSource: unscripted read #%d", s.reads)}
	}
	return s.attempts[s.reads-1]
}

// logRecorder records the lines written through its logf.
type logRecorder struct {
	lines []string
}

func (r *logRecorder) logf(format string, args ...any) {
	r.lines = append(r.lines, fmt.Sprintf(format, args...))
}

// assertOneLinePerReason checks that lines holds one line for each reason, in
// order, and that each line contains its reason.
func assertOneLinePerReason(t *testing.T, lines, reasons []string) {
	t.Helper()
	if len(lines) != len(reasons) {
		t.Fatalf("logged %d lines %q, want %d, one for each of %q", len(lines), lines, len(reasons), reasons)
	}
	for i, reason := range reasons {
		if !strings.Contains(lines[i], reason) {
			t.Errorf("log line %d = %q, want it to contain %q", i+1, lines[i], reason)
		}
	}
}

func TestCollect_Retries(t *testing.T) {
	success := attempt{raw: "raw-success", state: pendingEmergentState}
	failure1 := attempt{raw: "raw-1", err: errors.New("reason-1")}
	failure2 := attempt{raw: "raw-2", err: errors.New("reason-2")}
	failure3 := attempt{raw: "raw-3", err: errors.New("reason-3")}
	failure4 := attempt{raw: "raw-4", err: errors.New("reason-4")}

	tests := []struct {
		name      string
		attempts  []attempt
		want      attempt
		wantReads int
		wantLogs  []string
	}{
		{
			name:      "first_attempt_succeeds",
			attempts:  []attempt{success, failure2},
			want:      success,
			wantReads: 1,
			wantLogs:  nil,
		},
		{
			name:      "second_attempt_succeeds",
			attempts:  []attempt{failure1, success, failure3},
			want:      success,
			wantReads: 2,
			wantLogs:  []string{"reason-1"},
		},
		{
			name:      "third_attempt_succeeds",
			attempts:  []attempt{failure1, failure2, success, failure4},
			want:      success,
			wantReads: 3,
			wantLogs:  []string{"reason-1", "reason-2"},
		},
		{
			name:      "all_attempts_fail_and_the_last_is_returned",
			attempts:  []attempt{failure1, failure2, failure3, success},
			want:      failure3,
			wantReads: 3,
			wantLogs:  []string{"reason-1", "reason-2", "reason-3"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			src := &scriptedSource{attempts: tc.attempts}
			var logs logRecorder

			got := collect(context.Background(), src, logs.logf)

			if got.raw != tc.want.raw || got.state != tc.want.state || got.err != tc.want.err {
				t.Errorf("collect() = %+v, want %+v", got, tc.want)
			}
			if src.reads != tc.wantReads {
				t.Errorf("collect() read the source %d times, want %d", src.reads, tc.wantReads)
			}
			assertOneLinePerReason(t, logs.lines, tc.wantLogs)
		})
	}
}

func TestCollect_RetriesWithoutBackoff(t *testing.T) {
	src := &scriptedSource{attempts: []attempt{
		{err: errors.New("reason-1")},
		{err: errors.New("reason-2")},
		{err: errors.New("reason-3")},
	}}
	var logs logRecorder
	start := time.Now()

	collect(context.Background(), src, logs.logf)

	// Three in-memory reads take microseconds; any backoff worth the name
	// would not fit in this bound.
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("collect() took %v for 3 immediate failures, want no delay between attempts", elapsed)
	}
	if src.reads != 3 {
		t.Errorf("collect() read the source %d times, want 3", src.reads)
	}
}

func TestCollect_CancelledBeforeTheFirstAttempt(t *testing.T) {
	tests := []struct {
		name    string
		ctx     func() (context.Context, context.CancelFunc)
		wantErr error
	}{
		{
			name: "cancelled",
			ctx: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx, cancel
			},
			wantErr: context.Canceled,
		},
		{
			name: "deadline_exceeded",
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithDeadline(context.Background(), time.Unix(0, 0))
			},
			wantErr: context.DeadlineExceeded,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := tc.ctx()
			defer cancel()
			src := &scriptedSource{attempts: []attempt{{raw: "raw-success", state: pendingEmergentState}}}
			var logs logRecorder

			got := collect(ctx, src, logs.logf)

			if got.err != tc.wantErr {
				t.Errorf("collect() error = %v, want %v itself", got.err, tc.wantErr)
			}
			if got.raw != "" {
				t.Errorf("collect() raw = %q, want \"\"", got.raw)
			}
			if src.reads != 0 {
				t.Errorf("collect() read the source %d times, want 0", src.reads)
			}
		})
	}
}

func TestCollect_CancelledDuringAFailingAttempt(t *testing.T) {
	tests := []struct {
		name string
		// cancelOnRead is the number of the read during which ctx is cancelled.
		cancelOnRead int
		wantRaw      string
	}{
		{name: "first_attempt", cancelOnRead: 1, wantRaw: "raw-1"},
		{name: "second_attempt", cancelOnRead: 2, wantRaw: "raw-2"},
		{name: "third_attempt", cancelOnRead: 3, wantRaw: "raw-3"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			src := &scriptedSource{
				attempts: []attempt{
					{raw: "raw-1", err: errors.New("reason-1")},
					{raw: "raw-2", err: errors.New("reason-2")},
					{raw: "raw-3", err: errors.New("reason-3")},
				},
				onRead: func(n int) {
					if n == tc.cancelOnRead {
						cancel()
					}
				},
			}
			var logs logRecorder

			got := collect(ctx, src, logs.logf)

			if got.err != context.Canceled {
				t.Errorf("collect() error = %v, want context.Canceled itself", got.err)
			}
			if got.raw != tc.wantRaw {
				t.Errorf("collect() raw = %q, want %q, the payload of the attempt that was cancelled", got.raw, tc.wantRaw)
			}
			if src.reads != tc.cancelOnRead {
				t.Errorf("collect() read the source %d times, want %d: cancellation must stop the retries", src.reads, tc.cancelOnRead)
			}
		})
	}
}

// TestCollect_MDSRecoversAfterRequestTimeout runs the retry loop against a
// server whose first answer stalls after the headers, with the per-request
// timeout shortened.
func TestCollect_MDSRecoversAfterRequestTimeout(t *testing.T) {
	release := make(chan struct{})
	mds := startFakeMDS(t,
		dripThenHang(`{"maintenance_status":"ONGOING","type":"SCHEDULED",`, release),
		respond(http.StatusOK, payloadEmergentPending),
	)
	t.Cleanup(func() { close(release) })
	src := newMDSSource(mds.host())
	src.client.Timeout = shortRequestTimeout
	var logs logRecorder

	got := collect(context.Background(), src, logs.logf)

	if got.err != nil {
		t.Fatalf("collect() failed: %v", got.err)
	}
	if got.state != pendingEmergentState {
		t.Errorf("collect() state = %+v, want %+v from the second attempt", got.state, pendingEmergentState)
	}
	if got.raw != payloadEmergentPending {
		t.Errorf("collect() raw = %q, want the second attempt's body", got.raw)
	}
	if n := mds.requestCount(); n != 2 {
		t.Errorf("collect() sent %d requests, want 2", n)
	}
	assertOneLinePerReason(t, logs.lines, []string{"querying upcoming-maintenance from mds: "})
}

func TestCollect_MDSRequestTimeoutOnEveryAttempt(t *testing.T) {
	release := make(chan struct{})
	mds := startFakeMDS(t, hangUntil(release))
	t.Cleanup(func() { close(release) })
	src := newMDSSource(mds.host())
	src.client.Timeout = shortRequestTimeout
	var logs logRecorder

	got := collect(context.Background(), src, logs.logf)

	if got.err == nil {
		t.Fatalf("collect() = %+v, want a timeout", got.state)
	}
	if !strings.HasPrefix(got.err.Error(), "querying upcoming-maintenance from mds: ") || !strings.Contains(got.err.Error(), "Client.Timeout") {
		t.Errorf("collect() error = %q, want a query error that names the client timeout", got.err)
	}
	if got.raw != "" {
		t.Errorf("collect() raw = %q, want \"\"", got.raw)
	}
	if n := mds.requestCount(); n != 3 {
		t.Errorf("collect() sent %d requests, want 3", n)
	}
}

func TestCollect_MDSCancelledDuringTheRequest(t *testing.T) {
	release := make(chan struct{})
	arrived := make(chan struct{})
	var once sync.Once
	mds := startFakeMDS(t, func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(arrived) })
		hangUntil(release)(w, r)
	})
	t.Cleanup(func() { close(release) })
	src := newMDSSource(mds.host())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-arrived:
			cancel()
		case <-ctx.Done():
		}
	}()
	var logs logRecorder

	got := collect(ctx, src, logs.logf)

	if got.err != context.Canceled {
		t.Errorf("collect() error = %v, want context.Canceled itself", got.err)
	}
	if n := mds.requestCount(); n != 1 {
		t.Errorf("collect() sent %d requests, want 1: cancellation must stop the retries", n)
	}
}

func TestCollect_FileRetriesEveryAttempt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.json")
	src := &fileSource{path: path}
	var logs logRecorder

	got := collect(context.Background(), src, logs.logf)

	wantPrefix := fmt.Sprintf("reading em_file_path %q: ", path)
	if got.err == nil || !strings.HasPrefix(got.err.Error(), wantPrefix) {
		t.Fatalf("collect() error = %v, want the prefix %q", got.err, wantPrefix)
	}
	reason := got.err.Error()
	assertOneLinePerReason(t, logs.lines, []string{reason, reason, reason})
}
