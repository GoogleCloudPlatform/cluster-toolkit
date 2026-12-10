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
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestPluginVersion(t *testing.T) {
	pinBuildInfo(t)

	if got, want := pluginVersion(), "gce-emergent-maintenance-plugin v1.2.3 (commit 1a2b3c4)"; got != want {
		t.Errorf("pluginVersion() = %q, want %q", got, want)
	}
}

func TestRawOutput(t *testing.T) {
	tests := []struct {
		name   string
		source string
		raw    string
		want   string
	}{
		{
			name:   "mds_without_payload",
			source: "mds",
			raw:    "",
			want:   `{"source":"mds","upcoming_maintenance":""}`,
		},
		{
			name:   "file_without_payload",
			source: "file",
			raw:    "",
			want:   `{"source":"file","upcoming_maintenance":""}`,
		},
		{
			name:   "none_literal",
			source: "mds",
			raw:    "NONE",
			want:   `{"source":"mds","upcoming_maintenance":"NONE"}`,
		},
		{
			name:   "none_json_string",
			source: "mds",
			raw:    `"NONE"`,
			want:   `{"source":"mds","upcoming_maintenance":"\"NONE\""}`,
		},
		{
			name:   "json_object",
			source: "file",
			raw:    `{"maintenance_status":"PENDING","can_reschedule":true}`,
			want:   `{"source":"file","upcoming_maintenance":"{\"maintenance_status\":\"PENDING\",\"can_reschedule\":true}"}`,
		},
		{
			name:   "whitespace_and_backslash",
			source: "mds",
			raw:    "{\n\t\"a\": \"b\\c\"\r\n}",
			want:   `{"source":"mds","upcoming_maintenance":"{\n\t\"a\": \"b\\c\"\r\n}"}`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := rawOutput(tc.source, tc.raw); got != tc.want {
				t.Errorf("rawOutput(%q, %q) = %s, want %s", tc.source, tc.raw, got, tc.want)
			}
		})
	}
}

// TestRawOutput_RoundTrips checks that decoding rawOutput returns the payload
// verbatim, whatever characters it holds.
func TestRawOutput_RoundTrips(t *testing.T) {
	tests := []struct {
		name string
		raw  string
	}{
		{name: "html", raw: `<html>502 & more</html>`},
		{name: "control_characters", raw: "a\x00b\x1fc\x7f"},
		{name: "non_ascii", raw: "wartung geplant: jährlich ✓"},
		{name: "line_separators", raw: "a\u2028b\u2029c"},
		{name: "quotes_and_backslashes", raw: `"\"\\"`},
		{name: "pretty_printed_json", raw: "{\n  \"maintenance_status\": \"PENDING\"\n}\n"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := rawOutput("mds", tc.raw)

			var wrapper map[string]string
			if err := json.Unmarshal([]byte(got), &wrapper); err != nil {
				t.Fatalf("rawOutput(mds, %q) = %s, which is not a JSON object of strings: %v", tc.raw, got, err)
			}
			want := map[string]string{"source": "mds", "upcoming_maintenance": tc.raw}
			if diff := cmp.Diff(want, wrapper); diff != "" {
				t.Errorf("rawOutput(mds, %q) decoded mismatch (-want +got):\n%s", tc.raw, diff)
			}
			if strings.ContainsAny(got, "\n\r") {
				t.Errorf("rawOutput(mds, %q) = %q, want compact JSON on one line", tc.raw, got)
			}
		})
	}
}

func TestNewResponse(t *testing.T) {
	tests := []struct {
		name       string
		source     string
		attempt    attempt
		wantValues map[string]any
		wantRaw    string
	}{
		{
			name:       "emergent_maintenance_pending",
			source:     "mds",
			attempt:    attempt{raw: "NONE", state: maintenanceState{status: "PENDING", maintenanceType: "UNSCHEDULED", canReschedule: true}},
			wantValues: maintenanceValues("PENDING", "UNSCHEDULED", true, true),
			wantRaw:    `{"source":"mds","upcoming_maintenance":"NONE"}`,
		},
		{
			name:       "scheduled_maintenance_pending",
			source:     "mds",
			attempt:    attempt{state: maintenanceState{status: "PENDING", maintenanceType: "SCHEDULED", canReschedule: true}},
			wantValues: maintenanceValues("PENDING", "SCHEDULED", true, false),
			wantRaw:    `{"source":"mds","upcoming_maintenance":""}`,
		},
		{
			name:       "ongoing_reschedulable",
			source:     "file",
			attempt:    attempt{state: maintenanceState{status: "ONGOING", maintenanceType: "UNSCHEDULED", canReschedule: true}},
			wantValues: maintenanceValues("ONGOING", "UNSCHEDULED", true, false),
			wantRaw:    `{"source":"file","upcoming_maintenance":""}`,
		},
		{
			name:       "none",
			source:     "file",
			attempt:    attempt{raw: "NONE", state: maintenanceState{status: "NONE"}},
			wantValues: maintenanceValues("NONE", "", false, false),
			wantRaw:    `{"source":"file","upcoming_maintenance":"NONE"}`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pinBuildInfo(t)

			got := newResponse(tc.source, tc.attempt)

			want := &testPluginResponse{
				PluginVersion: "gce-emergent-maintenance-plugin v1.2.3 (commit 1a2b3c4)",
				Measurements: []measurement{{
					CheckID:  "emergent_maintenance_pending",
					Entity:   entity{Node: &nodeRef{}},
					Values:   tc.wantValues,
					Messages: []string{},
				}},
				RawOutput: tc.wantRaw,
			}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("newResponse(%q, %+v) mismatch (-want +got):\n%s", tc.source, tc.attempt, diff)
			}
		})
	}
}

func TestNewError(t *testing.T) {
	tests := []struct {
		name   string
		reason string
		source string
		raw    string
		want   *testPluginError
	}{
		{
			name:   "without_payload",
			reason: "context canceled",
			source: "mds",
			raw:    "",
			want: &testPluginError{
				Reason:    "context canceled",
				RawOutput: `{"source":"mds","upcoming_maintenance":""}`,
			},
		},
		{
			name:   "with_payload",
			reason: `parsing upcoming-maintenance payload: unrecognized maintenance_status "UNKNOWN"`,
			source: "file",
			raw:    `{"maintenance_status":"UNKNOWN"}`,
			want: &testPluginError{
				Reason:    `parsing upcoming-maintenance payload: unrecognized maintenance_status "UNKNOWN"`,
				RawOutput: `{"source":"file","upcoming_maintenance":"{\"maintenance_status\":\"UNKNOWN\"}"}`,
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := newError(tc.reason, tc.source, tc.raw)

			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("newError(%q, %q, %q) mismatch (-want +got):\n%s", tc.reason, tc.source, tc.raw, diff)
			}
		})
	}
}

func TestWriteJSON(t *testing.T) {
	tests := []struct {
		name  string
		value any
		want  string
	}{
		{
			name:  "error_keys_in_snake_case",
			value: &testPluginError{Reason: "reason", RawOutput: "raw"},
			want:  `{"reason":"reason","raw_output":"raw"}` + "\n",
		},
		{
			name:  "html_characters_not_escaped",
			value: &testPluginError{Reason: `GET http://h/p?a=1&b=<2> returned HTTP 500`},
			want:  `{"reason":"GET http://h/p?a=1&b=<2> returned HTTP 500","raw_output":""}` + "\n",
		},
		{
			name:  "quotes_and_newlines_escaped",
			value: &testPluginError{Reason: "unsupported test_id \"a\nb\""},
			want:  `{"reason":"unsupported test_id \"a\nb\"","raw_output":""}` + "\n",
		},
		{
			name: "response_keys_in_snake_case",
			value: &testPluginResponse{
				PluginVersion: "gce-emergent-maintenance-plugin v1.2.3 (commit 1a2b3c4)",
				Measurements: []measurement{{
					CheckID:  "emergent_maintenance_pending",
					Entity:   entity{Node: &nodeRef{}},
					Values:   maintenanceValues("NONE", "", false, false),
					Messages: []string{},
				}},
				RawOutput: "raw",
			},
			want: `{"plugin_version":"gce-emergent-maintenance-plugin v1.2.3 (commit 1a2b3c4)","measurements":[{"check_id":"emergent_maintenance_pending","entity":{"node":{}},"values":{"can_reschedule":false,"emergent_maintenance_pending":false,"maintenance_status":"NONE","maintenance_type":""},"messages":[]}],"raw_output":"raw"}` + "\n",
		},
		{
			name: "response_envelope",
			value: testPluginEnvelope{
				SchemaVersion: "v1",
				Response:      &testPluginResponse{PluginVersion: "gce-emergent-maintenance-plugin v1.2.3 (commit 1a2b3c4)", Measurements: []measurement{}, RawOutput: "raw"},
			},
			want: `{"schema_version":"v1","response":{"plugin_version":"gce-emergent-maintenance-plugin v1.2.3 (commit 1a2b3c4)","measurements":[],"raw_output":"raw"}}` + "\n",
		},
		{
			name:  "error_envelope",
			value: testPluginEnvelope{SchemaVersion: "v1", Error: &testPluginError{Reason: "reason", RawOutput: "raw"}},
			want:  `{"schema_version":"v1","error":{"reason":"reason","raw_output":"raw"}}` + "\n",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer

			err := writeJSON(&buf, tc.value)

			if err != nil {
				t.Fatalf("writeJSON(%+v) failed: %v", tc.value, err)
			}
			if diff := cmp.Diff(tc.want, buf.String()); diff != "" {
				t.Errorf("writeJSON(%+v) wrote mismatch (-want +got):\n%s", tc.value, diff)
			}
		})
	}
}

func TestWriteJSON_WriteError(t *testing.T) {
	wantErr := errors.New("stdout is closed")

	err := writeJSON(failingWriter{err: wantErr}, &testPluginError{})

	if !errors.Is(err, wantErr) {
		t.Errorf("writeJSON(failing writer) = %v, want %v", err, wantErr)
	}
}

func TestWriteError(t *testing.T) {
	var stdout, stderr bytes.Buffer
	env := Env{Stdout: &stdout, Stderr: &stderr}

	code := writeError(env, &testPluginError{Reason: "reason", RawOutput: "raw"})

	if code != 1 {
		t.Errorf("writeError() = %d, want 1", code)
	}
	if want := `{"schema_version":"v1","error":{"reason":"reason","raw_output":"raw"}}` + "\n"; stdout.String() != want {
		t.Errorf("writeError() wrote %q to stdout, want %q", stdout.String(), want)
	}
	if stderr.Len() != 0 {
		t.Errorf("writeError() wrote %q to stderr, want nothing", stderr.String())
	}
}

func TestWriteError_WriteError(t *testing.T) {
	var stderr bytes.Buffer
	env := Env{Stdout: failingWriter{err: errors.New("stdout is closed")}, Stderr: &stderr}

	code := writeError(env, &testPluginError{Reason: "reason"})

	if code != 1 {
		t.Errorf("writeError() = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "stdout is closed") {
		t.Errorf("writeError() wrote %q to stderr, want it to report the write error %q", stderr.String(), "stdout is closed")
	}
}
