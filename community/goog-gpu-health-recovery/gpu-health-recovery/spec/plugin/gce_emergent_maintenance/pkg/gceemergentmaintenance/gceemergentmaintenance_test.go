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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// Fixtures shared by the tests of this package.
const (
	// payloadEmergentPending is an upcoming-maintenance payload for emergent
	// maintenance that is pending and can be triggered now.
	payloadEmergentPending = `{"can_reschedule":"true","latest_window_start_time":"2026-11-05T02:00:00Z","maintenance_status":"PENDING","type":"UNSCHEDULED","window_end_time":"2026-11-05T04:00:00Z","window_start_time":"2026-11-05T02:00:00Z"}`
	// payloadNoNotifications is the metadata server's "no notifications"
	// answer.
	payloadNoNotifications = `{"error":"no notifications have been received yet, try again later"}`

	// requestMDS and requestFile are the canonical valid request envelopes.
	requestMDS  = `{"schema_version":"v1","request":{"test_id":"emergent-maintenance-check","params":{"source":"mds"}}}`
	requestFile = `{"schema_version":"v1","request":{"test_id":"emergent-maintenance-check","params":{"source":"file"}}}`

	// wantRequestURI is the path and query every metadata request must use.
	wantRequestURI = "/computeMetadata/v1/instance/upcoming-maintenance?alt=json"

	// oneMiB is the largest payload the plugin accepts.
	oneMiB = 1 << 20

	// rawOutputEmptyMDS and rawOutputEmptyFile are the raw_output of an error
	// that captured no payload.
	rawOutputEmptyMDS  = `{"source":"mds","upcoming_maintenance":""}`
	rawOutputEmptyFile = `{"source":"file","upcoming_maintenance":""}`

	// testPluginVersion is pluginVersion() after pinBuildInfo.
	testPluginVersion = "gce-emergent-maintenance-plugin v1.2.3 (commit 1a2b3c4)"
)

// checkEnvelope returns the request envelope of the check subcommand that
// holds request, a JSON value.
func checkEnvelope(request string) string {
	return `{"schema_version":"v1","request":` + request + `}`
}

// pinBuildInfo sets the build's version and commit for the duration of the
// test, so that pluginVersion() returns testPluginVersion.
func pinBuildInfo(t *testing.T) {
	t.Helper()
	oldVersion, oldCommit := version, commit
	version, commit = "v1.2.3", "1a2b3c4"
	t.Cleanup(func() { version, commit = oldVersion, oldCommit })
}

// recordedRequest is what fakeMDS keeps of one request.
type recordedRequest struct {
	Method         string
	RequestURI     string
	MetadataFlavor string
}

// fakeMDS is a scripted metadata server on the loopback interface. The n-th
// request is served by the n-th handler; requests past the end of the script
// are served by the last handler.
type fakeMDS struct {
	srv      *httptest.Server
	handlers []http.HandlerFunc

	mu       sync.Mutex
	requests []recordedRequest
	conns    int
}

// startFakeMDS starts a fakeMDS that is closed when the test ends.
func startFakeMDS(t *testing.T, handlers ...http.HandlerFunc) *fakeMDS {
	t.Helper()
	m := &fakeMDS{handlers: handlers}
	m.srv = httptest.NewUnstartedServer(http.HandlerFunc(m.serve))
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

func (m *fakeMDS) serve(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	m.requests = append(m.requests, recordedRequest{
		Method:         r.Method,
		RequestURI:     r.RequestURI,
		MetadataFlavor: r.Header.Get("Metadata-Flavor"),
	})
	n := len(m.requests)
	m.mu.Unlock()

	if len(m.handlers) == 0 {
		http.Error(w, "fakeMDS: no handler scripted", http.StatusTeapot)
		return
	}
	if n > len(m.handlers) {
		n = len(m.handlers)
	}
	m.handlers[n-1](w, r)
}

// host returns the server's host:port, the value of metadata_host in the
// plugin config.
func (m *fakeMDS) host() string {
	return strings.TrimPrefix(m.srv.URL, "http://")
}

// requestCount returns how many requests the server has received.
func (m *fakeMDS) requestCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.requests)
}

// recorded returns the requests the server has received.
func (m *fakeMDS) recorded() []recordedRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]recordedRequest(nil), m.requests...)
}

// connCount returns how many connections the server has accepted.
func (m *fakeMDS) connCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.conns
}

// statusReason returns the reason of a request to m answered with HTTP code.
func (m *fakeMDS) statusReason(code int) string {
	return fmt.Sprintf("querying upcoming-maintenance from mds: GET http://%s/computeMetadata/v1/instance/upcoming-maintenance?alt=json returned HTTP %d", m.host(), code)
}

// respond returns a handler that answers with the status code and body.
func respond(code int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(code)
		_, _ = io.WriteString(w, body)
	}
}

// hangUntil returns a handler that sends nothing until release is closed or
// the client gives up.
func hangUntil(release <-chan struct{}) http.HandlerFunc {
	return func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}
}

// dripThenHang returns a handler that sends the HTTP 200 headers and partial
// immediately, and then nothing until release is closed or the client gives up.
func dripThenHang(partial string, release <-chan struct{}) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, partial)
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}
}

// closeConnection is a handler that closes the connection without answering.
func closeConnection(w http.ResponseWriter, _ *http.Request) {
	conn, _, err := w.(http.Hijacker).Hijack()
	if err != nil {
		return
	}
	_ = conn.Close()
}

// truncateBody is a handler that promises a 1000-byte body, sends the start of
// one, and closes the connection.
func truncateBody(w http.ResponseWriter, _ *http.Request) {
	conn, buf, err := w.(http.Hijacker).Hijack()
	if err != nil {
		return
	}
	_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 1000\r\n\r\n{\"maintenance_status\":")
	_ = buf.Flush()
	_ = conn.Close()
}

// writeTempFile writes content to a new file and returns its path.
func writeTempFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "em.json")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("os.WriteFile(%q) failed: %v", path, err)
	}
	return path
}

// writeConfig writes config as a plugin config file and returns the file's
// path, the value of Env.ConfigPath.
func writeConfig(t *testing.T, config map[string]string) string {
	t.Helper()
	data, err := json.Marshal(config)
	if err != nil {
		t.Fatalf("json.Marshal(%v) failed: %v", config, err)
	}
	return writeConfigFile(t, string(data))
}

// writeConfigFile writes content as a plugin config file and returns the
// file's path, the value of Env.ConfigPath.
func writeConfigFile(t *testing.T, content string) string {
	t.Helper()
	path := noConfig(t)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("os.WriteFile(%q) failed: %v", path, err)
	}
	return path
}

// noConfig returns a value of Env.ConfigPath at which no plugin config file
// exists.
func noConfig(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "gce-emergent-maintenance-plugin.config.json")
}

// pluginRun is the outcome of one in-process run of the plugin.
type pluginRun struct {
	code   int
	stdout string
	stderr string
}

// runPlugin runs the plugin in-process with the CLI arguments, stdin content
// and plugin config path.
func runPlugin(ctx context.Context, args []string, stdin, configPath string) pluginRun {
	var stdout, stderr bytes.Buffer
	code := Run(ctx, args, Env{
		Stdin:      strings.NewReader(stdin),
		Stdout:     &stdout,
		Stderr:     &stderr,
		ConfigPath: configPath,
	})
	return pluginRun{code: code, stdout: stdout.String(), stderr: stderr.String()}
}

// decodeStdout decodes stdout, which must hold exactly one JSON document with
// no field that T lacks.
func decodeStdout[T any](t *testing.T, stdout string) T {
	t.Helper()
	var v T
	dec := json.NewDecoder(strings.NewReader(stdout))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("stdout %q does not decode as %T: %v", stdout, v, err)
	}
	if dec.More() {
		t.Fatalf("stdout %q holds more than one JSON document", stdout)
	}
	return v
}

// assertError checks that got is a failed run that wrote an error envelope
// with the body want to stdout, and that stdout is valid against the shared
// test plugin response schema.
func assertError(t *testing.T, got pluginRun, want testPluginError) {
	t.Helper()
	if got.code != 1 {
		t.Errorf("exit code = %d, want 1 (stdout %q, stderr %q)", got.code, got.stdout, got.stderr)
	}
	gotEnvelope := decodeStdout[testPluginEnvelope](t, got.stdout)
	wantEnvelope := testPluginEnvelope{SchemaVersion: "v1", Error: &want}
	if diff := cmp.Diff(wantEnvelope, gotEnvelope); diff != "" {
		t.Errorf("error envelope on stdout mismatch (-want +got):\n%s", diff)
	}
	assertMatchesSchema(t, schemaTestPluginResponse, got.stdout)
}

// maintenanceValues returns the measurement values of a maintenance state.
func maintenanceValues(status, maintenanceType string, canReschedule, emergentPending bool) map[string]any {
	return map[string]any{
		"maintenance_status":           status,
		"maintenance_type":             maintenanceType,
		"can_reschedule":               canReschedule,
		"emergent_maintenance_pending": emergentPending,
	}
}

// assertResponse checks that got is a successful run that wrote a response
// envelope with the measurement values and raw_output content, and that stdout
// is valid against the shared test plugin response schema. The test must have
// called pinBuildInfo.
func assertResponse(t *testing.T, got pluginRun, wantValues map[string]any, wantRawOutput rawOutputWrapper) {
	t.Helper()
	if got.code != 0 {
		t.Errorf("exit code = %d, want 0 (stdout %q, stderr %q)", got.code, got.stdout, got.stderr)
	}
	gotEnvelope := decodeStdout[testPluginEnvelope](t, got.stdout)
	assertMatchesSchema(t, schemaTestPluginResponse, got.stdout)
	if gotEnvelope.Response == nil {
		t.Fatalf("stdout %q holds no response, want a response envelope", got.stdout)
	}

	var gotRawOutput rawOutputWrapper
	dec := json.NewDecoder(strings.NewReader(gotEnvelope.Response.RawOutput))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&gotRawOutput); err != nil {
		t.Fatalf("raw_output %q does not decode as the raw output wrapper: %v", gotEnvelope.Response.RawOutput, err)
	}
	if diff := cmp.Diff(wantRawOutput, gotRawOutput); diff != "" {
		t.Errorf("raw_output mismatch (-want +got):\n%s", diff)
	}

	gotEnvelope.Response.RawOutput = ""
	want := testPluginEnvelope{
		SchemaVersion: "v1",
		Response: &testPluginResponse{
			PluginVersion: testPluginVersion,
			Measurements: []measurement{{
				CheckID:  "emergent_maintenance_pending",
				Entity:   entity{Node: &nodeRef{}},
				Values:   wantValues,
				Messages: []string{},
			}},
		},
	}
	if diff := cmp.Diff(want, gotEnvelope); diff != "" {
		t.Errorf("response envelope on stdout mismatch, raw_output excluded (-want +got):\n%s", diff)
	}
}

func TestRun_UnsupportedArguments(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		wantReason string
	}{
		{name: "no_arguments", args: nil, wantReason: `unsupported subcommand "", want "check" or "execute"`},
		{name: "empty_argument", args: []string{""}, wantReason: `unsupported subcommand "", want "check" or "execute"`},
		{name: "unknown_subcommand", args: []string{"foo"}, wantReason: `unsupported subcommand "foo", want "check" or "execute"`},
		{name: "flag_spelling", args: []string{"--check"}, wantReason: `unsupported subcommand "--check", want "check" or "execute"`},
		{name: "uppercase_subcommand", args: []string{"CHECK"}, wantReason: `unsupported subcommand "CHECK", want "check" or "execute"`},
		{name: "extra_argument_after_check", args: []string{"check", "foo"}, wantReason: `unsupported subcommand "check foo", want "check" or "execute"`},
		{name: "both_subcommands_reversed", args: []string{"foo", "check"}, wantReason: `unsupported subcommand "foo check", want "check" or "execute"`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mds := startFakeMDS(t, respond(http.StatusOK, payloadEmergentPending))
			cfg := writeConfig(t, map[string]string{"metadata_host": mds.host()})

			got := runPlugin(context.Background(), tc.args, requestMDS, cfg)

			assertError(t, got, testPluginError{
				Reason:    tc.wantReason,
				RawOutput: rawOutputEmptyMDS,
			})
			if n := mds.requestCount(); n != 0 {
				t.Errorf("Run(%q) sent %d metadata requests, want 0", tc.args, n)
			}
		})
	}
}

// TestRun_UnsupportedArgumentsBytes pins the exact bytes of the error for
// arguments that select no plugin: an error envelope, which a caller of either
// plugin can read the reason from.
func TestRun_UnsupportedArgumentsBytes(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{
			name: "no_arguments",
			args: nil,
			want: `{"schema_version":"v1","error":{"reason":"unsupported subcommand \"\", want \"check\" or \"execute\"","raw_output":"{\"source\":\"mds\",\"upcoming_maintenance\":\"\"}"}}` + "\n",
		},
		{
			name: "unknown_subcommand",
			args: []string{"foo"},
			want: `{"schema_version":"v1","error":{"reason":"unsupported subcommand \"foo\", want \"check\" or \"execute\"","raw_output":"{\"source\":\"mds\",\"upcoming_maintenance\":\"\"}"}}` + "\n",
		},
		{
			name: "unknown_subcommand_before_execute",
			args: []string{"foo", "execute"},
			want: `{"schema_version":"v1","error":{"reason":"unsupported subcommand \"foo execute\", want \"check\" or \"execute\"","raw_output":"{\"source\":\"mds\",\"upcoming_maintenance\":\"\"}"}}` + "\n",
		},
		{
			// The first argument selected the recovery plugin, whose error
			// has no raw_output.
			name: "extra_argument_after_execute",
			args: []string{"execute", "extra"},
			want: `{"schema_version":"v1","error":{"reason":"unsupported subcommand \"execute extra\", want \"check\" or \"execute\""}}` + "\n",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := runPlugin(context.Background(), tc.args, requestMDS, noConfig(t))

			if diff := cmp.Diff(tc.want, got.stdout); diff != "" {
				t.Errorf("Run(%q) stdout mismatch (-want +got):\n%s", tc.args, diff)
			}
			if got.code != 1 {
				t.Errorf("Run(%q) = %d, want 1", tc.args, got.code)
			}
		})
	}
}

func TestRun_UnsupportedArgumentsDoNotReadStdin(t *testing.T) {
	stdin := strings.NewReader(requestMDS)
	var stdout, stderr bytes.Buffer

	Run(context.Background(), []string{"foo"}, Env{Stdin: stdin, Stdout: &stdout, Stderr: &stderr})

	if got, want := stdin.Len(), len(requestMDS); got != want {
		t.Errorf("Run([foo]) left %d unread bytes on stdin, want %d", got, want)
	}
}

func TestRun_ExecuteIsNotRoutedToCheck(t *testing.T) {
	mds := startFakeMDS(t, respond(http.StatusOK, payloadEmergentPending))
	cfg := writeConfig(t, map[string]string{"metadata_host": mds.host()})

	got := runPlugin(context.Background(), []string{"execute"}, requestMDS, cfg)

	if got.code != 1 {
		t.Errorf("Run([execute]) = %d, want 1", got.code)
	}
	type recoveryEnvelope struct {
		SchemaVersion string `json:"schema_version"`
		Error         struct {
			Reason string `json:"reason"`
		} `json:"error"`
	}
	envelope := decodeStdout[recoveryEnvelope](t, got.stdout)
	if envelope.SchemaVersion != "v1" {
		t.Errorf("Run([execute]) wrote schema_version %q, want %q", envelope.SchemaVersion, "v1")
	}
	if envelope.Error.Reason == "" {
		t.Errorf("Run([execute]) wrote %q, want an error envelope with a reason", got.stdout)
	}
	if n := mds.requestCount(); n != 0 {
		t.Errorf("Run([execute]) sent %d metadata requests, want 0", n)
	}
}

func TestRun_ExecuteStdoutWriteFailure(t *testing.T) {
	var stderr bytes.Buffer

	code := Run(context.Background(), []string{"execute"}, Env{
		Stdin:  strings.NewReader("{}"),
		Stdout: failingWriter{err: errors.New("stdout is closed")},
		Stderr: &stderr,
	})

	if code != 1 {
		t.Errorf("Run([execute]) = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "stdout is closed") {
		t.Errorf("Run([execute]) wrote %q to stderr, want it to report the write error %q", stderr.String(), "stdout is closed")
	}
}
