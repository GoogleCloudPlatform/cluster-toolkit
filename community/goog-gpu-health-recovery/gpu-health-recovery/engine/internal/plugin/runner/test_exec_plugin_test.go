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

package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/plugin/api"

	"github.com/google/go-cmp/cmp"
	"github.com/santhosh-tekuri/jsonschema/v5"
)

// These tests cover the process runner, TestExecPlugin. They check its
// decoders directly, and its process handling with small shell script
// plugins, which need no test binary setup.

// writeScript writes an executable shell script and returns its path.
func writeScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "plugin.sh")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o700); err != nil {
		t.Fatalf("writing plugin script: %v", err)
	}
	return path
}

func TestRunScript(t *testing.T) {
	stdin := filepath.Join(t.TempDir(), "stdin")
	tests := []struct {
		name          string
		body          string
		want          *api.TestPluginResponse
		wantPluginErr *api.TestPluginError
		wantText      string
	}{
		{
			name: "response",
			body: `cat > '` + stdin + `'
printf '%s' '` + responseJSON(validMeasurement) + `'`,
			want: &api.TestPluginResponse{
				PluginVersion: "p 1",
				Measurements: []api.Measurement{{
					CheckID:  "c",
					Entity:   api.Entity{Node: &api.NodeRef{}},
					Values:   map[string]any{},
					Messages: []string{},
				}},
			},
		},
		{
			name:          "plugin_error",
			body:          `printf '%s' '` + errorJSON + `'; exit 1`,
			wantPluginErr: &api.TestPluginError{Reason: "tool failed", RawOutput: "partial"},
		},
		{
			name:     "exit_0_with_error_body",
			body:     `printf '%s' '` + errorJSON + `'`,
			wantText: "exit 0 with an error body",
		},
		{
			name:     "exit_1_with_response_body",
			body:     `printf '%s' '` + responseJSON(validMeasurement) + `'; exit 1`,
			wantText: "exit 1 with a response body",
		},
		{
			// A body with no envelope around it is not accepted.
			name:     "response_without_envelope",
			body:     `printf '%s' '` + responseBody(validMeasurement) + `'`,
			wantText: `unknown field "plugin_version"`,
		},
		{
			name:     "error_without_envelope",
			body:     `printf '%s' '{"reason":"tool failed","raw_output":"partial"}'; exit 1`,
			wantText: `unknown field "reason"`,
		},
		{
			name:     "exit_2",
			body:     `exit 2`,
			wantText: "exit status 2",
		},
		{
			name:     "exit_3_with_response",
			body:     `printf '%s' '` + responseJSON(validMeasurement) + `'; exit 3`,
			wantText: "exit status 3",
		},
		{
			name:     "killed_by_signal",
			body:     `kill -KILL $$`,
			wantText: "signal: killed",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Every start adds a line, so a retry would leave more than one.
			starts := filepath.Join(t.TempDir(), "starts")
			p := &TestExecPlugin{Path: writeScript(t, "echo start >> '"+starts+"'\n"+tc.body)}
			got, err := p.Run(t.Context(), nil, api.TestPluginRequest{TestID: "t"})
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("Run() response diff (-want +got):\n%s", diff)
			}
			switch {
			case tc.wantPluginErr != nil:
				// pluginErr stays nil when err is not a *api.TestPluginError.
				var pluginErr *api.TestPluginError
				errors.As(err, &pluginErr)
				if diff := cmp.Diff(tc.wantPluginErr, pluginErr); diff != "" {
					t.Errorf("Run() error = %v; as a *api.TestPluginError, diff (-want +got):\n%s", err, diff)
				}
			case tc.wantText != "":
				if err == nil || !strings.Contains(err.Error(), tc.wantText) || errors.As(err, new(*api.TestPluginError)) {
					t.Errorf("Run() error = %v, want one that says %q and is not a *api.TestPluginError", err, tc.wantText)
				}
			case err != nil:
				t.Errorf("Run() error = %v, want nil", err)
			}
			if data, _ := os.ReadFile(starts); string(data) != "start\n" {
				t.Errorf("Run() left the start log %q, want %q: one start and no retry", data, "start\n")
			}
		})
	}
	// Nil params still reach the plugin as {}.
	data, err := os.ReadFile(stdin)
	if err != nil {
		t.Fatalf("reading what the plugin got on stdin: %v", err)
	}
	if want := `{"schema_version":"v1","request":{"test_id":"t","params":{}}}`; string(data) != want {
		t.Errorf("plugin stdin = %s, want %s", data, want)
	}
}

// TestRunKillsGroupThatIgnoresSIGTERM checks that a plugin and its child that
// both ignore SIGTERM get SIGKILL 2 seconds later, and that Run returns only
// once both are gone.
func TestRunKillsGroupThatIgnoresSIGTERM(t *testing.T) {
	pids := filepath.Join(t.TempDir(), "pids")
	// The rename makes the pid file appear whole, so the test never reads it
	// half written.
	p := &TestExecPlugin{Path: writeScript(t, `trap '' TERM
sleep 1000 &
echo $$ $! > '`+pids+`.tmp' && mv '`+pids+`.tmp' '`+pids+`'
wait
`)}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	type result struct {
		resp *api.TestPluginResponse
		err  error
	}
	done := make(chan result, 1)
	go func() {
		resp, err := p.Run(ctx, nil, api.TestPluginRequest{TestID: "t"})
		done <- result{resp, err}
	}()

	// Stop the plugin only once both processes exist, however slow the
	// machine. The limit only fails the test.
	limit := time.Now().Add(30 * time.Second)
	if d, ok := t.Deadline(); ok && d.Before(limit) {
		limit = d.Add(-time.Second)
	}
	var data []byte
	for {
		var err error
		if data, err = os.ReadFile(pids); err == nil {
			break
		}
		if time.Now().After(limit) {
			cancel()
			<-done
			t.Fatalf("the plugin never wrote its pids: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	stoppedAt := time.Now()
	cancel()
	got := <-done

	if got.resp != nil || !errors.Is(got.err, context.Canceled) {
		t.Errorf("Run() = (%+v, %v), want (nil, an error wrapping context.Canceled)", got.resp, got.err)
	}
	if took := time.Since(stoppedAt); took < stopGrace {
		t.Errorf("Run() returned %v after the cancel, want at least %v", took, stopGrace)
	}
	var parent, child int
	if _, err := fmt.Sscan(string(data), &parent, &child); err != nil {
		t.Fatalf("parsing plugin pids %q: %v", data, err)
	}
	for _, pid := range []int{parent, child} {
		if err := syscall.Kill(pid, 0); err != syscall.ESRCH {
			t.Errorf("kill(%d, 0) = %v after Run returned, want ESRCH", pid, err)
		}
	}
}

// TestRunStopsStdoutFlood checks that a plugin that writes too much and
// ignores SIGTERM is killed, and that Run reports the stdout limit.
func TestRunStopsStdoutFlood(t *testing.T) {
	p := &TestExecPlugin{Path: writeScript(t, "trap '' TERM\nexec yes flood\n")}
	start := time.Now()
	resp, err := p.Run(t.Context(), nil, api.TestPluginRequest{TestID: "t"})
	if resp != nil || !errors.Is(err, errStdoutLimit) {
		t.Errorf("Run() = (%+v, %v), want (nil, an error wrapping errStdoutLimit)", resp, err)
	}
	if took := time.Since(start); took < stopGrace {
		t.Errorf("Run() took %v, want at least %v", took, stopGrace)
	}
}

const validMeasurement = `{"check_id":"c","entity":{"node":{}},"values":{},"messages":[]}`

// TestRunGivesUpOnUnkillablePlugin checks that Run returns an error, still
// wrapping why it stopped the plugin, when the plugin hasn't exited reapWait
// after SIGKILL. No real process survives SIGKILL, so the test skips SIGKILL
// and shortens reapWait. It changes globals, so it must not run in parallel.
//
// The plugin is stopped by a context deadline, which has to pass after the
// script starts ignoring SIGTERM. No fixed deadline is sure to do that on a
// slow machine, so the test doubles it until the script got that far. A
// script stopped any earlier dies of SIGTERM before it makes its ready file.
func TestRunGivesUpOnUnkillablePlugin(t *testing.T) {
	oldKill, oldWait := killGroup, reapWait
	var pgid int
	killGroup = func(pg int) { pgid = pg }
	reapWait = 100 * time.Millisecond
	defer func() {
		killGroup, reapWait = oldKill, oldWait
		if pgid != 0 {
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
		}
	}()

	var resp *api.TestPluginResponse
	var err error
	ready := false
	for timeout := 100 * time.Millisecond; !ready && timeout <= 30*time.Second; timeout *= 2 {
		if pgid != 0 {
			// The last try was stopped too early. Leave nothing of it behind.
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
			pgid = 0
		}
		p := &TestExecPlugin{Path: writeScript(t, "trap '' TERM\n: > \"${0%/*}/ready\"\nexec sleep 1000\n")}
		ctx, cancel := context.WithTimeout(t.Context(), timeout)
		resp, err = p.Run(ctx, nil, api.TestPluginRequest{TestID: "t"})
		cancel()
		_, statErr := os.Stat(filepath.Join(filepath.Dir(p.Path), "ready"))
		ready = statErr == nil
	}
	if !ready {
		t.Fatalf("the plugin never got ready before its deadline; the last Run() = (%+v, %v)", resp, err)
	}
	if resp != nil || !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "did not exit") {
		t.Errorf("Run() = (%+v, %v), want (nil, an error that says it did not exit and wraps context.DeadlineExceeded)", resp, err)
	}
	if pgid == 0 {
		t.Fatal("Run() never tried to kill the plugin")
	}
	if err := syscall.Kill(-pgid, 0); err != nil {
		t.Errorf("kill(-%d, 0) = %v after Run returned, want the plugin still running", pgid, err)
	}
}

// TestRunWarnsOnLeftoverProcess checks that Run still returns the plugin's
// answer, with a warning in the log, when something in the plugin's group is
// still running reapWait after the kill. No real process survives SIGKILL, so
// the test skips SIGKILL and shortens reapWait. It changes globals, so it
// must not run in parallel.
func TestRunWarnsOnLeftoverProcess(t *testing.T) {
	oldKill, oldWait := killGroup, reapWait
	var pgid int
	killGroup = func(pg int) { pgid = pg }
	reapWait = 100 * time.Millisecond
	t.Cleanup(func() {
		killGroup, reapWait = oldKill, oldWait
		if pgid != 0 {
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
		}
	})

	var buf bytes.Buffer
	// The sleeper gives up the plugin's pipes, so only its place in the group
	// can hold Run back.
	p := &TestExecPlugin{
		Path: writeScript(t, `(exec sleep 1000 >/dev/null 2>&1 </dev/null) &
printf '%s' '`+responseJSON(validMeasurement)+`'
`),
		Logger: slog.New(slog.NewTextHandler(&buf, nil)),
	}
	resp, err := p.Run(t.Context(), nil, api.TestPluginRequest{TestID: "t"})
	if resp == nil || err != nil {
		t.Errorf("Run() = (%+v, %v), want (a response, nil)", resp, err)
	}
	if got, want := buf.String(), "left processes running"; !strings.Contains(got, "level=WARN") || !strings.Contains(got, want) {
		t.Errorf("Run() logged %q, want a level=WARN record containing %q", got, want)
	}
	if pgid == 0 {
		t.Fatal("Run() never tried to kill the plugin's group")
	}
	// The plugin has exited, so the only thing left in a group of its own is
	// the sleeper it started.
	if err := syscall.Kill(-pgid, 0); err != nil {
		t.Errorf("kill(-%d, 0) = %v after Run returned, want the sleeper still running in the plugin's group", pgid, err)
	}
}

// responseBody returns the response body of an envelope, with one measurement.
func responseBody(measurement string) string {
	return `{"plugin_version":"p 1","raw_output":"","measurements":[` + measurement + `]}`
}

// envelopeJSON returns a response envelope whose field ("response" or
// "error") holds body.
func envelopeJSON(field, body string) string {
	return `{"schema_version":"v1","` + field + `":` + body + `}`
}

// responseJSON returns what a plugin writes with exit 0: a response envelope
// with one measurement.
func responseJSON(measurement string) string {
	return envelopeJSON("response", responseBody(measurement))
}

// errorJSON is what a plugin writes with exit 1.
const errorJSON = `{"schema_version":"v1","error":{"reason":"tool failed","raw_output":"partial"}}`

func TestDecodeEnvelopeResponse(t *testing.T) {
	stdout := responseJSON(`{"check_id":"c","entity":{"gpu":{"uuid":"GPU-1"}},"error":"e","values":{"n":1,"s":"x","m":{"k":[true]}},"messages":["a"]}`)
	got, pluginErr, err := decodeEnvelope([]byte(stdout), 0)
	if err != nil || pluginErr != nil {
		t.Fatalf("decodeEnvelope(%s, 0) = (_, %+v, %v), want a response only", stdout, pluginErr, err)
	}
	want := &api.TestPluginResponse{
		PluginVersion: "p 1",
		Measurements: []api.Measurement{{
			CheckID:  "c",
			Entity:   api.Entity{GPU: &api.GPURef{UUID: "GPU-1"}},
			Error:    "e",
			Values:   map[string]any{"n": 1.0, "s": "x", "m": map[string]any{"k": []any{true}}},
			Messages: []string{"a"},
		}},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("decodeEnvelope(%s, 0) response diff (-want +got):\n%s", stdout, diff)
	}
}

func TestDecodeEnvelopeError(t *testing.T) {
	resp, got, err := decodeEnvelope([]byte(errorJSON), 1)
	if err != nil || resp != nil {
		t.Fatalf("decodeEnvelope(%s, 1) = (%+v, _, %v), want a plugin error only", errorJSON, resp, err)
	}
	if diff := cmp.Diff(&api.TestPluginError{Reason: "tool failed", RawOutput: "partial"}, got); diff != "" {
		t.Errorf("decodeEnvelope(%s, 1) plugin error diff (-want +got):\n%s", errorJSON, diff)
	}
}

// TestDecodeEnvelopeRejects checks that decodeEnvelope rejects every stdout
// the response schema does not allow, and that its error is for the first
// check that fails.
func TestDecodeEnvelopeRejects(t *testing.T) {
	const validError = `{"reason":"r","raw_output":"o"}`
	validResponse := responseBody(validMeasurement)
	for _, tc := range []struct {
		name     string
		stdout   string
		exitCode int
		// wantCheck is the envelope check that fails. It is nil when
		// stdout as a whole or the body is rejected instead.
		wantCheck error
	}{
		// Stdout as a whole.
		{name: "empty", stdout: ""},
		{name: "two_values", stdout: responseJSON(validMeasurement) + " {}"},
		{name: "trailing_bytes", stdout: responseJSON(validMeasurement) + "TRAILING"},
		{name: "not_an_object", stdout: `[]`},
		{name: "null", stdout: `null`, wantCheck: errSchemaVersion},
		{name: "envelope_unknown_field", stdout: `{"schema_version":"v1","response":` + validResponse + `,"surprise":1}`},
		{name: "response_without_envelope", stdout: validResponse},
		{name: "error_without_envelope", stdout: validError, exitCode: 1},

		// The schema version, which is checked before either body.
		{name: "no_schema_version", stdout: `{"response":` + validResponse + `}`, wantCheck: errSchemaVersion},
		{name: "null_schema_version", stdout: `{"schema_version":null,"response":` + validResponse + `}`, wantCheck: errSchemaVersion},
		{name: "number_schema_version", stdout: `{"schema_version":1,"response":` + validResponse + `}`},
		{name: "empty_schema_version", stdout: `{"schema_version":"","response":` + validResponse + `}`, wantCheck: errSchemaVersion},
		{name: "newer_schema_version", stdout: `{"schema_version":"v2","response":` + validResponse + `}`, wantCheck: errSchemaVersion},
		{name: "bare_number_schema_version", stdout: `{"schema_version":"1","response":` + validResponse + `}`, wantCheck: errSchemaVersion},
		{name: "protocol_version_key", stdout: `{"protocol_version":"1","response":` + validResponse + `}`},
		{name: "wrong_version_error", stdout: `{"schema_version":"v2","error":` + validError + `}`, exitCode: 1, wantCheck: errSchemaVersion},
		{name: "wrong_version_before_both_bodies", stdout: `{"schema_version":"v2","response":` + validResponse + `,"error":` + validError + `}`, wantCheck: errSchemaVersion},
		{name: "wrong_version_before_exit_code", stdout: `{"schema_version":"v2","error":` + validError + `}`, wantCheck: errSchemaVersion},
		{name: "wrong_version_before_bad_body", stdout: `{"schema_version":"v2","response":{"surprise":1}}`, wantCheck: errSchemaVersion},

		// Exactly one of response and error, which is checked before the exit code.
		{name: "response_and_error", stdout: `{"schema_version":"v1","response":` + validResponse + `,"error":` + validError + `}`, wantCheck: errBodyCount},
		{name: "response_and_error_exit_1", stdout: `{"schema_version":"v1","response":` + validResponse + `,"error":` + validError + `}`, exitCode: 1, wantCheck: errBodyCount},
		{name: "response_and_null_error", stdout: `{"schema_version":"v1","response":` + validResponse + `,"error":null}`, wantCheck: errBodyCount},
		{name: "null_response_and_error_exit_1", stdout: `{"schema_version":"v1","response":null,"error":` + validError + `}`, exitCode: 1, wantCheck: errBodyCount},
		{name: "no_body", stdout: `{"schema_version":"v1"}`, wantCheck: errBodyCount},
		{name: "no_body_exit_1", stdout: `{"schema_version":"v1"}`, exitCode: 1, wantCheck: errBodyCount},

		// The body goes with the exit code, which is checked before the body is read.
		{name: "exit_0_with_error", stdout: envelopeJSON("error", validError), wantCheck: errBodyForExitCode},
		{name: "exit_1_with_response", stdout: responseJSON(validMeasurement), exitCode: 1, wantCheck: errBodyForExitCode},
		{name: "exit_0_with_bad_error", stdout: envelopeJSON("error", `{"surprise":1}`), wantCheck: errBodyForExitCode},
		{name: "exit_1_with_bad_response", stdout: envelopeJSON("response", `{"surprise":1}`), exitCode: 1, wantCheck: errBodyForExitCode},

		// The response body.
		{name: "null_response", stdout: envelopeJSON("response", "null")},
		{name: "response_not_an_object", stdout: envelopeJSON("response", "[]")},
		{name: "response_unknown_field", stdout: envelopeJSON("response", `{"plugin_version":"p","raw_output":"","measurements":[],"surprise":1}`)},
		{name: "response_with_error_fields", stdout: envelopeJSON("response", validError)},
		{name: "no_plugin_version", stdout: envelopeJSON("response", `{"raw_output":"","measurements":[]}`)},
		{name: "empty_plugin_version", stdout: envelopeJSON("response", `{"plugin_version":"","raw_output":"","measurements":[]}`)},
		{name: "null_measurements", stdout: envelopeJSON("response", `{"plugin_version":"p","raw_output":"","measurements":null}`)},
		{name: "no_raw_output", stdout: envelopeJSON("response", `{"plugin_version":"p","measurements":[]}`)},
		{name: "no_messages", stdout: responseJSON(`{"check_id":"c","entity":{"node":{}},"values":{}}`)},
		{name: "null_values", stdout: responseJSON(`{"check_id":"c","entity":{"node":{}},"values":null,"messages":[]}`)},
		{name: "values_not_object", stdout: responseJSON(`{"check_id":"c","entity":{"node":{}},"values":[],"messages":[]}`)},
		{name: "no_entity", stdout: responseJSON(`{"check_id":"c","values":{},"messages":[]}`)},
		{name: "empty_entity", stdout: responseJSON(`{"check_id":"c","entity":{},"values":{},"messages":[]}`)},
		{name: "node_and_gpu", stdout: responseJSON(`{"check_id":"c","entity":{"node":{},"gpu":{"uuid":"u"}},"values":{},"messages":[]}`)},
		{name: "node_with_field", stdout: responseJSON(`{"check_id":"c","entity":{"node":{"name":"n"}},"values":{},"messages":[]}`)},
		{name: "gpu_with_no_fields", stdout: responseJSON(`{"check_id":"c","entity":{"gpu":{}},"values":{},"messages":[]}`)},
		{name: "gpu_empty_uuid", stdout: responseJSON(`{"check_id":"c","entity":{"gpu":{"uuid":""}},"values":{},"messages":[]}`)},
		{name: "gpu_bus_id_rejected", stdout: responseJSON(`{"check_id":"c","entity":{"gpu":{"uuid":"u","bus_id":"0008:06:00"}},"values":{},"messages":[]}`)},
		{name: "gpu_index_rejected", stdout: responseJSON(`{"check_id":"c","entity":{"gpu":{"uuid":"u","index":0}},"values":{},"messages":[]}`)},
		{name: "gpu_unknown_field", stdout: responseJSON(`{"check_id":"c","entity":{"gpu":{"uuid":"u","serial":"s"}},"values":{},"messages":[]}`)},
		{name: "entity_unknown_field", stdout: responseJSON(`{"check_id":"c","entity":{"node":{},"rack":{}},"values":{},"messages":[]}`)},
		{name: "measurement_unknown_field", stdout: responseJSON(`{"check_id":"c","entity":{"node":{}},"values":{},"messages":[],"x":1}`)},
		{name: "null_error", stdout: responseJSON(`{"check_id":"c","entity":{"node":{}},"error":null,"values":{},"messages":[]}`)},
		{name: "empty_error", stdout: responseJSON(`{"check_id":"c","entity":{"node":{}},"error":"","values":{},"messages":[]}`)},
		{name: "null_node_beside_gpu", stdout: responseJSON(`{"check_id":"c","entity":{"node":null,"gpu":{"uuid":"u"}},"values":{},"messages":[]}`)},
		{name: "null_gpu_beside_node", stdout: responseJSON(`{"check_id":"c","entity":{"node":{},"gpu":null},"values":{},"messages":[]}`)},
		{name: "null_gpu_uuid", stdout: responseJSON(`{"check_id":"c","entity":{"gpu":{"uuid":null}},"values":{},"messages":[]}`)},
		{name: "null_message", stdout: responseJSON(`{"check_id":"c","entity":{"node":{}},"values":{},"messages":["a",null]}`)},

		// The error body.
		{name: "null_error_body", stdout: envelopeJSON("error", "null"), exitCode: 1},
		{name: "error_not_an_object", stdout: envelopeJSON("error", `"tool failed"`), exitCode: 1},
		{name: "empty_reason", stdout: envelopeJSON("error", `{"reason":"","raw_output":""}`), exitCode: 1},
		{name: "no_reason", stdout: envelopeJSON("error", `{"raw_output":""}`), exitCode: 1},
		{name: "null_reason", stdout: envelopeJSON("error", `{"reason":null,"raw_output":""}`), exitCode: 1},
		{name: "error_no_raw_output", stdout: envelopeJSON("error", `{"reason":"r"}`), exitCode: 1},
		{name: "error_unknown_field", stdout: envelopeJSON("error", `{"reason":"r","raw_output":"","surprise":1}`), exitCode: 1},
		{name: "error_with_response_fields", stdout: envelopeJSON("error", validResponse), exitCode: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, pluginErr, err := decodeEnvelope([]byte(tc.stdout), tc.exitCode)
			var gotCheck error
			for _, check := range []error{errSchemaVersion, errBodyCount, errBodyForExitCode} {
				if errors.Is(err, check) {
					gotCheck = check
				}
			}
			if resp != nil || pluginErr != nil || err == nil || gotCheck != tc.wantCheck {
				t.Errorf("decodeEnvelope(%s, %d) = (%+v, %+v, %v), want (nil, nil, an error for the envelope check %v)", tc.stdout, tc.exitCode, resp, pluginErr, err, tc.wantCheck)
			}
		})
	}
}

// readSchemaFile returns a file from spec/schema, such as a schema or one of
// the published examples.
func readSchemaFile(t *testing.T, name string) []byte {
	t.Helper()
	dir := filepath.Join("..", "..", "..", "..", "spec", "schema")
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatalf("read spec/schema/%s: %v", name, err)
	}
	return data
}

// compileSchema compiles a schema file from spec/schema.
func compileSchema(t *testing.T, name string) *jsonschema.Schema {
	t.Helper()
	c := jsonschema.NewCompiler()
	c.Draft = jsonschema.Draft2020
	url := "file:///schemas/" + name
	if err := c.AddResource(url, bytes.NewReader(readSchemaFile(t, name))); err != nil {
		t.Fatalf("add %s: %v", name, err)
	}
	s, err := c.Compile(url)
	if err != nil {
		t.Fatalf("compile %s: %v", name, err)
	}
	return s
}

// validate returns why data does not validate against s, or nil.
func validate(t *testing.T, s *jsonschema.Schema, data []byte) error {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		t.Fatalf("%s is not JSON: %v", data, err)
	}
	return s.Validate(doc)
}

// TestEncodeRequest_MatchesSchema: what Run writes to a plugin's stdin
// validates against test_plugin_request.v1.schema.json, and for the published
// example's request it is the published example.
func TestEncodeRequest_MatchesSchema(t *testing.T) {
	s := compileSchema(t, "test_plugin_request.v1.schema.json")
	for _, req := range []api.TestPluginRequest{
		{TestID: "t"},
		{TestID: "t", Params: map[string]string{}},
		{TestID: "dsx-hv-passive-check", Params: map[string]string{"mode": "fast", "empty": ""}},
	} {
		data, err := encodeRequest(req)
		if err != nil {
			t.Fatalf("encodeRequest(%+v) = %v, want nil", req, err)
		}
		if err := validate(t, s, data); err != nil {
			t.Errorf("encodeRequest(%+v) = %s, which does not validate against the request schema: %v", req, data, err)
		}
	}

	// The example decodes into the envelope type with no unknown field, so
	// a schema field the Go types do not know fails here.
	var example api.TestPluginRequestEnvelope
	if err := decodeStrict(readSchemaFile(t, "examples/test_plugin_request.json"), &example); err != nil || example.Request == nil {
		t.Fatalf("decodeStrict(examples/test_plugin_request.json) = %v with envelope %+v, want nil and a request", err, example)
	}
	data, err := encodeRequest(*example.Request)
	if err != nil {
		t.Fatalf("encodeRequest(%+v) = %v, want nil", *example.Request, err)
	}
	var got api.TestPluginRequestEnvelope
	if err := decodeStrict(data, &got); err != nil {
		t.Fatalf("decodeStrict(%s) = %v, want nil", data, err)
	}
	if diff := cmp.Diff(example, got); diff != "" {
		t.Errorf("encodeRequest(%+v) = %s, want examples/test_plugin_request.json; diff (-want +got):\n%s", *example.Request, data, diff)
	}
}

// TestTestPluginExamples_DecodeStrictly: the published response and error
// examples decode through decodeEnvelope, the path Run uses, so an example
// field the Go types do not know fails here.
func TestTestPluginExamples_DecodeStrictly(t *testing.T) {
	resp, pluginErr, err := decodeEnvelope(readSchemaFile(t, "examples/test_plugin_response.json"), 0)
	if err != nil || pluginErr != nil || resp == nil || len(resp.Measurements) == 0 {
		t.Errorf("decodeEnvelope(examples/test_plugin_response.json, 0) = (%+v, %+v, %v), want only a response with measurements", resp, pluginErr, err)
	}
	resp, pluginErr, err = decodeEnvelope(readSchemaFile(t, "examples/test_plugin_error.json"), 1)
	if err != nil || resp != nil || pluginErr == nil || pluginErr.Reason == "" {
		t.Errorf("decodeEnvelope(examples/test_plugin_error.json, 1) = (%+v, %+v, %v), want only a plugin error with a reason", resp, pluginErr, err)
	}
}

// TestCannedOutput_MatchesSchema: the output the script plugins in this file
// print validates against test_plugin_response.v1.schema.json, so the tests
// of Run are tests of the published contract.
func TestCannedOutput_MatchesSchema(t *testing.T) {
	s := compileSchema(t, "test_plugin_response.v1.schema.json")
	for _, stdout := range []string{responseJSON(validMeasurement), errorJSON} {
		if err := validate(t, s, []byte(stdout)); err != nil {
			t.Errorf("canned plugin output %s does not validate against the response schema: %v", stdout, err)
		}
	}
}

func TestRunRejectsRelativePath(t *testing.T) {
	// The script is on $PATH, so a lookup there would find and start it.
	started := filepath.Join(t.TempDir(), "started")
	script := writeScript(t, ": > '"+started+"'\n")
	t.Setenv("PATH", filepath.Dir(script))
	p := &TestExecPlugin{Path: filepath.Base(script)}
	if resp, err := p.Run(t.Context(), nil, api.TestPluginRequest{}); resp != nil || err == nil {
		t.Errorf("Run() with relative path %q = (%+v, %v), want (nil, an error)", p.Path, resp, err)
	}
	if _, err := os.Stat(started); err == nil {
		t.Errorf("Run() with relative path %q started the script of that name on $PATH, want nothing started", p.Path)
	}
}

func TestLastBytes(t *testing.T) {
	for _, tc := range []struct {
		in   string
		n    int
		want string
	}{
		{in: "abc", n: 5, want: "abc"},
		{in: "abcdef", n: 3, want: "def"},
		// "é" is two bytes; a cut inside it starts after it.
		{in: "aébc", n: 3, want: "bc"},
	} {
		if got := lastBytes([]byte(tc.in), tc.n); got != tc.want {
			t.Errorf("lastBytes(%q, %d) = %q, want %q", tc.in, tc.n, got, tc.want)
		}
	}
}

func TestTailBuffer(t *testing.T) {
	tail := &tailBuffer{max: 4}
	for _, s := range []string{"ab", "cdefgh", "ij", "k"} {
		if _, err := tail.Write([]byte(s)); err != nil {
			t.Fatalf("tail.Write(%q) = %v", s, err)
		}
	}
	if got := tail.String(); got != "hijk" {
		t.Errorf("tailBuffer kept %q, want %q", got, "hijk")
	}
	if _, err := tail.Write([]byte(strings.Repeat("x", 9) + "end!")); err != nil {
		t.Fatalf("tail.Write() = %v", err)
	}
	if got := tail.String(); got != "end!" {
		t.Errorf("tailBuffer kept %q after a long write, want %q", got, "end!")
	}
}

func TestMeasurementMarshalRoundTrip(t *testing.T) {
	in := &api.TestPluginResponse{
		PluginVersion: "p 1",
		RawOutput:     "raw",
		Measurements: []api.Measurement{
			{CheckID: "node-c", Entity: api.Entity{Node: &api.NodeRef{}}},
			{CheckID: "gpu-c", Entity: api.Entity{GPU: &api.GPURef{UUID: "GPU-2"}}},
		},
	}
	raw, err := json.Marshal(api.TestPluginResponseEnvelope{SchemaVersion: api.TestPluginSchemaVersion, Response: in})
	if err != nil {
		t.Fatalf("json.Marshal() = %v", err)
	}
	if wantGPU := `"entity":{"gpu":{"uuid":"GPU-2"}}`; !strings.Contains(string(raw), wantGPU) {
		t.Errorf("json.Marshal() = %s, want %s", raw, wantGPU)
	}
	got, pluginErr, err := decodeEnvelope(raw, 0)
	if err != nil || pluginErr != nil {
		t.Fatalf("decodeEnvelope(%s, 0) = (_, %+v, %v), want a response only", raw, pluginErr, err)
	}
	want := &api.TestPluginResponse{
		PluginVersion: "p 1",
		RawOutput:     "raw",
		Measurements: []api.Measurement{
			{CheckID: "node-c", Entity: api.Entity{Node: &api.NodeRef{}}, Values: map[string]any{}, Messages: []string{}},
			{CheckID: "gpu-c", Entity: api.Entity{GPU: &api.GPURef{UUID: "GPU-2"}}, Values: map[string]any{}, Messages: []string{}},
		},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("round-trip diff (-want +got):\n%s", diff)
	}
}

// TestRunLogsStderrAtInfoOnSuccess checks that stderr is logged and never
// parsed: a complete plugin error on stderr does not change the answer.
func TestRunLogsStderrAtInfoOnSuccess(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	p := &TestExecPlugin{
		Path: writeScript(t, `echo '{"schema_version":"v1","error":{"reason":"stderr only","raw_output":""}}' >&2
printf '%s' '`+responseJSON(validMeasurement)+`'`),
		Logger: logger,
	}
	if resp, err := p.Run(t.Context(), nil, api.TestPluginRequest{TestID: "t"}); resp == nil || err != nil {
		t.Fatalf("Run() = (%+v, %v), want (a response, nil)", resp, err)
	}
	if !strings.Contains(buf.String(), "stderr only") || !strings.Contains(buf.String(), "level=INFO") {
		t.Errorf("Info log = %q, want level=INFO containing %q", buf.String(), "stderr only")
	}
}

// TestRunPassesArgsRequestAndEnvironment checks what the plugin is started
// with: the args as given, the caller's environment, and the request as one
// request envelope on stdin.
func TestRunPassesArgsRequestAndEnvironment(t *testing.T) {
	t.Setenv("GHR_TEST_MARK", "on")
	seen := filepath.Join(t.TempDir(), "seen")
	p := &TestExecPlugin{Path: writeScript(t, `{ printf '%s\n' "$#" "$@" "$GHR_TEST_MARK"; cat; } > '`+seen+`'
printf '%s' '`+responseJSON(validMeasurement)+`'`)}
	args := []string{"check", "two words", "", "$HOME", "-n"}
	req := api.TestPluginRequest{TestID: "t", Params: map[string]string{"mode": "fast"}}
	if _, err := p.Run(t.Context(), args, req); err != nil {
		t.Fatalf("Run(%q) = %v, want nil", args, err)
	}
	got, err := os.ReadFile(seen)
	if err != nil {
		t.Fatalf("reading what the plugin saw: %v", err)
	}
	want := "5\ncheck\ntwo words\n\n$HOME\n-n\non\n" + `{"schema_version":"v1","request":{"test_id":"t","params":{"mode":"fast"}}}`
	if diff := cmp.Diff(want, string(got)); diff != "" {
		t.Errorf("Run(%q): arg count, args, GHR_TEST_MARK and stdin the plugin saw (-want +got):\n%s", args, diff)
	}
}

// attrCapture records the raw stdout or stderr attribute without escaping.
type attrCapture struct {
	slog.Handler
	val string
}

func (h *attrCapture) Handle(_ context.Context, r slog.Record) error {
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == "stderr" || a.Key == "stdout" {
			h.val = a.Value.String()
		}
		return true
	})
	return nil
}

// TestRunLogsTheEndOfLongOutput checks that Run logs only the end of a long
// stderr, and of a long stdout it rejects.
func TestRunLogsTheEndOfLongOutput(t *testing.T) {
	// long prints 2 MiB between two marks.
	const long = `printf MARK-START; head -c 2097152 /dev/zero | tr '\0' x; printf MARK-END`
	// "é" is 2 bytes and maxLogged is even, so an odd suffix makes the cut land mid-rune.
	utf8File := filepath.Join(t.TempDir(), "utf8")
	if err := os.WriteFile(utf8File, []byte("MARK-START"+strings.Repeat("é", maxLogged/2+1)+"!MARK-END"), 0o600); err != nil {
		t.Fatalf("writing utf8 stderr fixture: %v", err)
	}
	for _, tc := range []struct {
		name    string
		body    string
		wantErr bool
	}{
		{name: "stdout_not_json", body: long, wantErr: true},
		{name: "stdout_not_json_exit_1", body: long + "; exit 1", wantErr: true},
		{name: "stderr", body: "{ " + long + "; } >&2; printf '%s' '" + responseJSON(validMeasurement) + "'"},
		{name: "stderr_utf8", body: "cat '" + utf8File + "' >&2; printf '%s' '" + responseJSON(validMeasurement) + "'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := &attrCapture{Handler: slog.NewTextHandler(io.Discard, nil)}
			p := &TestExecPlugin{Path: writeScript(t, tc.body), Logger: slog.New(logs)}
			resp, err := p.Run(t.Context(), nil, api.TestPluginRequest{TestID: "t"})
			if (resp != nil) == tc.wantErr || (err != nil) != tc.wantErr || errors.As(err, new(*api.TestPluginError)) {
				t.Errorf("Run() = (%+v, %v), want error %t and no *api.TestPluginError", resp, err, tc.wantErr)
			}
			if len(logs.val) > maxLogged || !utf8.ValidString(logs.val) {
				t.Errorf("Run() logged %d bytes (valid UTF-8 %t), want at most %d valid UTF-8 bytes", len(logs.val), utf8.ValidString(logs.val), maxLogged)
			}
			start, end := strings.Contains(logs.val, "MARK-START"), strings.HasSuffix(logs.val, "MARK-END")
			if start || !end {
				t.Errorf("Run() logged %d bytes, with MARK-START %t and trailing MARK-END %t, want only trailing MARK-END", len(logs.val), start, end)
			}
		})
	}
}

// TestRunStdoutLimit checks that stdout of exactly maxStdout bytes is read in
// full, and that one more byte is an error.
func TestRunStdoutLimit(t *testing.T) {
	const head, tail = `{"schema_version":"v1","response":{"plugin_version":"p 1","raw_output":"`, `","measurements":[]}}`
	for _, tc := range []struct {
		name         string
		size         int // bytes of stdout
		wantLimitErr bool
	}{
		{name: "at_limit", size: maxStdout},
		{name: "one_byte_over", size: maxStdout + 1, wantLimitErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pad := tc.size - len(head) - len(tail)
			p := &TestExecPlugin{Path: writeScript(t, fmt.Sprintf("printf '%%s' '%s'; head -c %d /dev/zero | tr '\\0' x; printf '%%s' '%s'\n", head, pad, tail))}
			resp, err := p.Run(t.Context(), nil, api.TestPluginRequest{TestID: "t"})
			// The response is too long to print.
			if (resp != nil) == tc.wantLimitErr || errors.Is(err, errStdoutLimit) != tc.wantLimitErr {
				t.Fatalf("Run() with %d bytes of stdout = (response %t, %v), want an error wrapping errStdoutLimit %t", tc.size, resp != nil, err, tc.wantLimitErr)
			}
			if resp != nil && resp.RawOutput != strings.Repeat("x", pad) {
				t.Errorf("Run() with %d bytes of stdout returned %d bytes of raw_output, want %d bytes of x", tc.size, len(resp.RawOutput), pad)
			}
		})
	}
}

// readPID returns the process ID a plugin script wrote to the file at path.
func readPID(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading the pid the plugin wrote: %v", err)
	}
	var pid int
	if _, err := fmt.Sscan(string(data), &pid); err != nil {
		t.Fatalf("parsing pid %q: %v", data, err)
	}
	return pid
}

// TestRunKillsChildLeftInGroup checks that a child the plugin leaves running
// in its process group is gone when Run returns the plugin's answer, and that
// Run logs no warning. The child gives up the plugin's pipes, so only the
// kill ends it.
func TestRunKillsChildLeftInGroup(t *testing.T) {
	var buf bytes.Buffer
	p := &TestExecPlugin{
		Path: writeScript(t, `(exec sleep 1000 >/dev/null 2>&1 </dev/null) &
echo $! > "${0%/*}/pid"
printf '%s' '`+responseJSON(validMeasurement)+`'
`),
		Logger: slog.New(slog.NewTextHandler(&buf, nil)),
	}
	resp, err := p.Run(t.Context(), nil, api.TestPluginRequest{TestID: "t"})
	if resp == nil || err != nil {
		t.Errorf("Run() = (%+v, %v), want (a response, nil)", resp, err)
	}
	if got := buf.String(); strings.Contains(got, "level=WARN") {
		t.Errorf("Run() logged %q, want no level=WARN record", got)
	}
	child := readPID(t, filepath.Join(filepath.Dir(p.Path), "pid"))
	if err := syscall.Kill(child, 0); err != syscall.ESRCH {
		t.Errorf("kill(%d, 0) = %v after Run returned, want ESRCH", child, err)
	}
}

// runResult is what one Run call returned.
type runResult struct {
	resp *api.TestPluginResponse
	err  error
}

// runThenCancel starts Run, cancels its context once the plugin has made the
// file at path, and returns what Run returned. Both 30 second limits only
// fail the test.
func runThenCancel(t *testing.T, p *TestExecPlugin, path string) runResult {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan runResult, 1)
	go func() {
		resp, err := p.Run(ctx, nil, api.TestPluginRequest{TestID: "t"})
		done <- runResult{resp, err}
	}()
	for limit := time.Now().Add(30 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(path); err == nil {
			break
		}
		select {
		case got := <-done:
			t.Fatalf("Run() = (%+v, %v) before the plugin made %s", got.resp, got.err, path)
		default:
		}
		if time.Now().After(limit) {
			t.Fatalf("the plugin never made %s", path)
		}
	}
	cancel()
	select {
	case got := <-done:
		return got
	case <-time.After(30 * time.Second):
		t.Fatalf("Run() had not returned 30 seconds after the cancel")
		return runResult{}
	}
}

// TestRunIgnoresAnswerOnceStopped checks that a complete answer on stdout
// does not count once the context has ended, that SIGTERM reaches the
// plugin's whole process group, and that the group is gone when Run returns.
// Each script makes the file "ready" when the test may cancel and "term"
// when it gets SIGTERM, and writes a process ID to "pid".
func TestRunIgnoresAnswerOnceStopped(t *testing.T) {
	answer := `printf '%s' '` + responseJSON(validMeasurement) + `'`
	for _, tc := range []struct {
		name string
		body string
	}{
		{
			// The plugin answers only during the grace period after SIGTERM.
			name: "answer_after_sigterm",
			body: `cd "${0%/*}"
late() { ` + answer + `; : > term; exit 0; }
trap late TERM
sleep 1000 &
echo $! > pid
: > ready
wait
`,
		},
		{
			// The plugin answers and exits, and its child keeps stdout open.
			// The child is ready once the plugin is gone, so Run has seen
			// the plugin exit by the time of the cancel.
			name: "child_holds_stdout",
			body: `cd "${0%/*}"
(trap ': > term; exit 0' TERM
while kill -0 $$ 2>/dev/null; do sleep 1; done
: > ready
while :; do sleep 1; done) &
echo $! > pid
` + answer + "\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &TestExecPlugin{Path: writeScript(t, tc.body)}
			dir := filepath.Dir(p.Path)
			got := runThenCancel(t, p, filepath.Join(dir, "ready"))
			if got.resp != nil || !errors.Is(got.err, context.Canceled) {
				t.Errorf("Run() = (%+v, %v), want (nil, an error wrapping context.Canceled)", got.resp, got.err)
			}
			if _, err := os.Stat(filepath.Join(dir, "term")); err != nil {
				t.Errorf("the script did not record SIGTERM: %v", err)
			}
			pid := readPID(t, filepath.Join(dir, "pid"))
			if err := syscall.Kill(pid, 0); err != syscall.ESRCH {
				t.Errorf("kill(%d, 0) = %v after Run returned, want ESRCH", pid, err)
			}
		})
	}
}
