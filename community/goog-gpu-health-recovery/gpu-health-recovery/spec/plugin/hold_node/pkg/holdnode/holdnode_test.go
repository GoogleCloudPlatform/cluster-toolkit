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

package holdnode

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/google/go-cmp/cmp"
)

const (
	// canonicalRequest is a request the plugin accepts, and which is valid
	// against the request schema.
	canonicalRequest = `{"schema_version":"v1","request":{"context":{"action":"hold-node","node":{"instance_name":"a4x-node-01","zone":"us-central1-a"},"targets":[{"kind":"NODE"}]},"parameters":{}}}`
	// responseStdout is the stdout of every run that accepts its request.
	responseStdout = `{"schema_version":"v1","response":{"command":"echo 'Continue to monitor this node: keep it drained and do not repair or report it on its own yet. Once a threshold number of other nodes in the same NVLink domain have also reached this state (recommended: 3), have the whole domain repaired together by reporting the sub-block as faulty (https://docs.cloud.google.com/ai-hypercomputer/docs/manage/report-faulty-sub-block) or opening a support ticket.'","message":"Continue to monitor this node: keep it drained and do not repair or report it on its own yet. Once a threshold number of other nodes in the same NVLink domain have also reached this state (recommended: 3), have the whole domain repaired together by reporting the sub-block as faulty (https://docs.cloud.google.com/ai-hypercomputer/docs/manage/report-faulty-sub-block) or opening a support ticket."}}` + "\n"
)

// requestWith returns a request envelope of schema version v1 whose request
// is the JSON value request.
func requestWith(request string) string {
	return `{"schema_version":"v1","request":` + request + `}`
}

// requestWithContext returns the canonical request envelope with context
// replaced by the JSON value reqContext.
func requestWithContext(reqContext string) string {
	return requestWith(`{"context":` + reqContext + `,"parameters":{}}`)
}

// requestWithTargets returns the canonical request envelope with
// context.targets replaced by the JSON value targets.
func requestWithTargets(targets string) string {
	return requestWithContext(`{"action":"hold-node","node":{"instance_name":"a4x-node-01","zone":"us-central1-a"},"targets":` + targets + `}`)
}

// requestWithParameters returns the canonical request envelope with parameters
// replaced by the JSON value parameters.
func requestWithParameters(parameters string) string {
	return requestWith(`{"context":{"action":"hold-node","node":{"instance_name":"a4x-node-01","zone":"us-central1-a"},"targets":[{"kind":"NODE"}]},"parameters":` + parameters + `}`)
}

// pluginRun is the outcome of one in-process run of the plugin.
type pluginRun struct {
	code   int
	stdout string
	stderr string
}

// runPlugin runs the plugin in-process with the CLI arguments and stdin
// content.
func runPlugin(args []string, stdin string) pluginRun {
	var stdout, stderr bytes.Buffer
	code := Run(args, Env{
		Stdin:  strings.NewReader(stdin),
		Stdout: &stdout,
		Stderr: &stderr,
	})
	return pluginRun{code: code, stdout: stdout.String(), stderr: stderr.String()}
}

// decodeEnvelope decodes stdout, which must hold exactly one JSON document, on
// one line, with no field that responseEnvelope lacks.
func decodeEnvelope(stdout string) (responseEnvelope, error) {
	var envelope responseEnvelope
	if !strings.HasSuffix(stdout, "\n") || strings.Count(stdout, "\n") != 1 {
		return envelope, fmt.Errorf("stdout %q is not exactly one line", stdout)
	}
	dec := json.NewDecoder(strings.NewReader(stdout))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&envelope); err != nil {
		return envelope, fmt.Errorf("decoding stdout %q: %v", stdout, err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return envelope, fmt.Errorf("stdout %q holds more than one JSON document", stdout)
	}
	return envelope, nil
}

// TestHoldCommandIsShellSafe checks what makes the command safe to paste into
// a shell: it is echo with one single-quoted argument, the instruction, which
// is printable ASCII without a single quote, so the shell expands nothing in
// it and running the command only prints the instruction.
func TestHoldCommandIsShellSafe(t *testing.T) {
	if want := "echo '" + holdInstruction + "'"; holdCommand != want {
		t.Errorf("holdCommand = %q, want %q", holdCommand, want)
	}
	if holdInstruction == "" {
		t.Error("holdInstruction is empty, want an instruction")
	}
	for i, c := range []byte(holdInstruction) {
		if c < ' ' || c > '~' || c == '\'' {
			t.Errorf("holdInstruction %q has byte %#x at offset %d, want printable ASCII without a single quote", holdInstruction, c, i)
		}
	}
}

func TestRun_ValidRequestReturnsFixedResponse(t *testing.T) {
	tests := []struct {
		name  string
		stdin string
	}{
		{name: "canonical", stdin: canonicalRequest},
		{
			name: "pretty_printed",
			stdin: `{
  "schema_version": "v1",
  "request": {
    "context": {
      "action": "hold-node",
      "node": {
        "instance_name": "a4x-node-01",
        "zone": "us-central1-a",
        "boot_id": "0f8e7d6c-0000-0000-0000-000000000000"
      },
      "targets": [
        { "kind": "NODE" }
      ]
    },
    "parameters": {}
  }
}`,
		},
		{name: "surrounding_whitespace", stdin: " \t\r\n" + canonicalRequest + " \t\r\n"},
		{name: "parameters_missing", stdin: requestWith(`{"context":{"action":"hold-node","targets":[{"kind":"NODE"}]}}`)},
		{name: "parameters_null", stdin: requestWithParameters(`null`)},
		{name: "parameters_with_keys", stdin: requestWithParameters(`{"source":"mds","count":3,"nested":{"a":[1]},"nothing":null}`)},
		{name: "node_missing", stdin: requestWithContext(`{"action":"hold-node","targets":[{"kind":"NODE"}]}`)},
		{name: "node_null", stdin: requestWithContext(`{"action":"hold-node","node":null,"targets":[{"kind":"NODE"}]}`)},
		{name: "node_string", stdin: requestWithContext(`{"action":"hold-node","node":"a4x-node-01","targets":[{"kind":"NODE"}]}`)},
		{name: "node_array", stdin: requestWithContext(`{"action":"hold-node","node":[],"targets":[{"kind":"NODE"}]}`)},
		{name: "node_fields_of_wrong_type", stdin: requestWithContext(`{"action":"hold-node","node":{"instance_name":5,"zone":[],"boot_id":{}},"targets":[{"kind":"NODE"}]}`)},
		{name: "node_with_shell_metacharacters", stdin: requestWithContext(`{"action":"hold-node","node":{"instance_name":"x; rm -rf /","zone":"$(id)"},"targets":[{"kind":"NODE"}]}`)},
		{name: "journey_object", stdin: requestWith(`{"context":{"action":"hold-node","targets":[{"kind":"NODE"}]},"journey":{"journey_id":"j","attempt":2},"parameters":{}}`)},
		{name: "journey_null", stdin: requestWith(`{"context":{"action":"hold-node","targets":[{"kind":"NODE"}]},"journey":null,"parameters":{}}`)},
		{name: "journey_number", stdin: requestWith(`{"context":{"action":"hold-node","targets":[{"kind":"NODE"}]},"journey":5,"parameters":{}}`)},
		{name: "target_uuid_string", stdin: requestWithTargets(`[{"kind":"NODE","uuid":"GPU-1111"}]`)},
		{name: "target_uuid_number", stdin: requestWithTargets(`[{"kind":"NODE","uuid":5}]`)},
		{name: "target_unknown_field", stdin: requestWithTargets(`[{"kind":"NODE","future":{"a":1}}]`)},
		{name: "unknown_envelope_field", stdin: `{"schema_version":"v1","future":[1,2],"request":{"context":{"action":"hold-node","targets":[{"kind":"NODE"}]}}}`},
		{name: "unknown_request_field", stdin: requestWith(`{"context":{"action":"hold-node","targets":[{"kind":"NODE"}]},"future":true}`)},
		{name: "unknown_context_field", stdin: requestWithContext(`{"action":"hold-node","targets":[{"kind":"NODE"}],"future":"x"}`)},
		{name: "fields_differing_in_case_are_unknown", stdin: requestWithContext(`{"action":"hold-node","Action":"report-faulty-host","targets":[{"kind":"NODE","Kind":"GPU"}],"Targets":[]}`)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := runPlugin(nil, tc.stdin)

			if got.code != 0 {
				t.Errorf("Run() with stdin %q = %d, want 0 (stderr %q)", tc.stdin, got.code, got.stderr)
			}
			if diff := cmp.Diff(responseStdout, got.stdout); diff != "" {
				t.Errorf("Run() with stdin %q wrote unexpected stdout (-want +got):\n%s", tc.stdin, diff)
			}
		})
	}
}

func TestRun_IgnoresArguments(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{name: "subcommand", args: []string{"execute"}},
		{name: "flags", args: []string{"--dry_run", "-v"}},
		{name: "empty_argument", args: []string{""}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := runPlugin(tc.args, canonicalRequest)

			if got.code != 0 {
				t.Errorf("Run(%q) = %d, want 0 (stderr %q)", tc.args, got.code, got.stderr)
			}
			if diff := cmp.Diff(responseStdout, got.stdout); diff != "" {
				t.Errorf("Run(%q) wrote unexpected stdout (-want +got):\n%s", tc.args, diff)
			}
			if got.stderr == "" {
				t.Errorf("Run(%q) wrote nothing to stderr, want a note about the ignored arguments", tc.args)
			}
		})
	}
}

func TestRun_ArgumentsDoNotChangeErrors(t *testing.T) {
	stdin := requestWithContext(`{"action":"report-faulty-host","targets":[{"kind":"NODE"}]}`)

	got := runPlugin([]string{"execute", "extra"}, stdin)

	if got.code != 1 {
		t.Errorf("Run() with stdin %q = %d, want 1", stdin, got.code)
	}
	want := `{"schema_version":"v1","error":{"reason":"unsupported action \"report-faulty-host\", want \"hold-node\""}}` + "\n"
	if diff := cmp.Diff(want, got.stdout); diff != "" {
		t.Errorf("Run() with stdin %q wrote unexpected stdout (-want +got):\n%s", stdin, diff)
	}
}

func TestRun_NoArgumentsAndNoParametersLogNothing(t *testing.T) {
	got := runPlugin(nil, canonicalRequest)

	if got.stderr != "" {
		t.Errorf("Run() with stdin %q wrote stderr %q, want none", canonicalRequest, got.stderr)
	}
}

func TestRun_LogsEveryParametersKey(t *testing.T) {
	stdin := requestWithParameters(`{"zeta":"1","alpha":null,"count":3,"nested":{"inner":true},"with space":"x","quo\"te":"y","":"empty"}`)

	got := runPlugin(nil, stdin)

	if got.code != 0 {
		t.Errorf("Run() with stdin %q = %d, want 0 (stderr %q)", stdin, got.code, got.stderr)
	}
	if diff := cmp.Diff(responseStdout, got.stdout); diff != "" {
		t.Errorf("Run() with stdin %q wrote unexpected stdout (-want +got):\n%s", stdin, diff)
	}
	lines := strings.Split(strings.TrimSuffix(got.stderr, "\n"), "\n")
	// One line per key, including the empty key.
	if len(lines) != 7 {
		t.Errorf("Run() with stdin %q wrote %d stderr lines, want 7:\n%s", stdin, len(lines), got.stderr)
	}
	for _, key := range []string{"zeta", "alpha", "count", "nested", "with space", `quo"te`} {
		found := false
		for _, line := range lines {
			if strings.Contains(line, key) {
				found = true
			}
		}
		if !found {
			t.Errorf("Run() with stdin %q wrote no stderr line with the parameters key %q:\n%s", stdin, key, got.stderr)
		}
	}
	// The key of a nested object is not a parameters key.
	if strings.Contains(got.stderr, "inner") {
		t.Errorf("Run() with stdin %q logged the nested key %q:\n%s", stdin, "inner", got.stderr)
	}
}

// countingWriter counts the calls of Write.
type countingWriter struct {
	bytes.Buffer
	writes int
}

func (w *countingWriter) Write(p []byte) (int, error) {
	w.writes++
	return w.Buffer.Write(p)
}

func TestRun_WritesEnvelopeWithOneWrite(t *testing.T) {
	tests := []struct {
		name  string
		stdin string
	}{
		{name: "response", stdin: canonicalRequest},
		{name: "error", stdin: `{`},
		{name: "long_error", stdin: requestWithContext(`{"action":"` + strings.Repeat("a", 3*maxReasonBytes) + `"}`)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var stdout countingWriter

			Run(nil, Env{Stdin: strings.NewReader(tc.stdin), Stdout: &stdout, Stderr: io.Discard})

			if stdout.writes != 1 {
				t.Errorf("Run() wrote to stdout %d times, want 1 (stdout %q)", stdout.writes, stdout.String())
			}
			if _, err := decodeEnvelope(stdout.String()); err != nil {
				t.Errorf("Run() wrote an unexpected envelope: %v", err)
			}
		})
	}
}

// failingWriter fails every Write.
type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) {
	return 0, errors.New("broken pipe")
}

func TestRun_StdoutWriteFails(t *testing.T) {
	tests := []struct {
		name  string
		stdin string
	}{
		{name: "response", stdin: canonicalRequest},
		{name: "error", stdin: `{`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer

			got := Run(nil, Env{Stdin: strings.NewReader(tc.stdin), Stdout: failingWriter{}, Stderr: &stderr})

			if got != 1 {
				t.Errorf("Run() with a failing stdout = %d, want 1", got)
			}
			if !strings.Contains(stderr.String(), "broken pipe") {
				t.Errorf("Run() with a failing stdout wrote stderr %q, want the write error", stderr.String())
			}
		})
	}
}

func TestRun_StdinReadFails(t *testing.T) {
	var stdout bytes.Buffer

	got := Run(nil, Env{Stdin: iotest.ErrReader(errors.New("input/output error")), Stdout: &stdout, Stderr: io.Discard})

	if got != 1 {
		t.Errorf("Run() with a failing stdin = %d, want 1", got)
	}
	want := `{"schema_version":"v1","error":{"reason":"decoding request: reading stdin: input/output error"}}` + "\n"
	if diff := cmp.Diff(want, stdout.String()); diff != "" {
		t.Errorf("Run() with a failing stdin wrote unexpected stdout (-want +got):\n%s", diff)
	}
}

func TestRun_AcceptsRequestAtTheSizeLimit(t *testing.T) {
	// Whitespace around the envelope counts toward the size.
	stdin := canonicalRequest + strings.Repeat(" ", maxRequestBytes-len(canonicalRequest))

	got := runPlugin(nil, stdin)

	if got.code != 0 {
		t.Errorf("Run() with a %d-byte request = %d, want 0 (stdout %.200q)", len(stdin), got.code, got.stdout)
	}
	if diff := cmp.Diff(responseStdout, got.stdout); diff != "" {
		t.Errorf("Run() with a %d-byte request wrote unexpected stdout (-want +got):\n%s", len(stdin), diff)
	}
}

func TestRun_RejectsRequestOverTheSizeLimit(t *testing.T) {
	tests := []struct {
		name  string
		stdin string
	}{
		{name: "valid_envelope_one_byte_over", stdin: canonicalRequest + strings.Repeat(" ", maxRequestBytes+1-len(canonicalRequest))},
		{name: "valid_envelope_far_over", stdin: canonicalRequest + strings.Repeat("\n", 2*maxRequestBytes)},
		{name: "large_ignored_field", stdin: requestWithParameters(`{"blob":"` + strings.Repeat("x", maxRequestBytes) + `"}`)},
		// The size is checked before anything else about the content.
		{name: "malformed", stdin: strings.Repeat("}", maxRequestBytes+1)},
		{name: "invalid_utf8", stdin: strings.Repeat("\xff", maxRequestBytes+1)},
		{name: "other_schema_version", stdin: `{"schema_version":"v2"}` + strings.Repeat(" ", maxRequestBytes)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := runPlugin(nil, tc.stdin)

			if got.code != 1 {
				t.Errorf("Run() with a %d-byte request = %d, want 1", len(tc.stdin), got.code)
			}
			want := `{"schema_version":"v1","error":{"reason":"decoding request: request is larger than 16777216 bytes"}}` + "\n"
			if diff := cmp.Diff(want, got.stdout); diff != "" {
				t.Errorf("Run() with a %d-byte request wrote unexpected stdout (-want +got):\n%s", len(tc.stdin), diff)
			}
		})
	}
}

// endlessReader never reaches EOF. It counts the bytes it has returned.
type endlessReader struct {
	read int
}

func (r *endlessReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = ' '
	}
	r.read += len(p)
	return len(p), nil
}

// TestRun_StopsReadingOverTheSizeLimit checks that the plugin does not wait
// for the EOF of a stdin that is larger than the limit.
func TestRun_StopsReadingOverTheSizeLimit(t *testing.T) {
	var stdin endlessReader
	var stdout bytes.Buffer

	got := Run(nil, Env{Stdin: &stdin, Stdout: &stdout, Stderr: io.Discard})

	if got != 1 {
		t.Errorf("Run() with an endless stdin = %d, want 1", got)
	}
	want := `{"schema_version":"v1","error":{"reason":"decoding request: request is larger than 16777216 bytes"}}` + "\n"
	if diff := cmp.Diff(want, stdout.String()); diff != "" {
		t.Errorf("Run() with an endless stdin wrote unexpected stdout (-want +got):\n%s", diff)
	}
	if stdin.read != maxRequestBytes+1 {
		t.Errorf("Run() with an endless stdin read %d bytes, want %d", stdin.read, maxRequestBytes+1)
	}
}

// TestRun_ReadsStdinToEOF checks that the plugin reads a request that arrives
// in small pieces.
func TestRun_ReadsStdinToEOF(t *testing.T) {
	var stdout bytes.Buffer

	got := Run(nil, Env{Stdin: iotest.OneByteReader(strings.NewReader(canonicalRequest)), Stdout: &stdout, Stderr: io.Discard})

	if got != 0 {
		t.Errorf("Run() with a one-byte reader = %d, want 0", got)
	}
	if diff := cmp.Diff(responseStdout, stdout.String()); diff != "" {
		t.Errorf("Run() with a one-byte reader wrote unexpected stdout (-want +got):\n%s", diff)
	}
}
