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

package gcereportfaulty

import (
	"archive/tar"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// canonicalRequestWithLogDir returns canonicalRequest with dir as its
// journey_log_dir.
func canonicalRequestWithLogDir(dir string) string {
	return strings.ReplaceAll(canonicalRequest, canonicalLogDir, dir)
}

func TestRun_Canonical(t *testing.T) {
	dir := newJourneyLogDir(t, map[string]string{"history_journey.json": `{"detection_history":{}}`})

	got := runPlugin(canonicalRequestWithLogDir(dir))

	if got.code != 0 {
		t.Fatalf("Run() = %d, want 0; stdout %q, stderr %q", got.code, got.stdout, got.stderr)
	}
	envelope := decodeEnvelope(t, got.stdout)
	wantMessage := "The diagnostic log archive is saved on this node's local disk (path: " + dir + ".tar.gz). Copy it to persistent storage before the host is repaired or replaced, and share it with Google Support for Root Cause Analysis (RCA)."
	want := responseEnvelope{SchemaVersion: "v1", Response: &responseBody{Command: canonicalCommand(dir + ".tar.gz"), Message: wantMessage}}
	if diff := cmp.Diff(want, envelope); diff != "" {
		t.Errorf("Run() envelope mismatch (-want +got):\n%s", diff)
	}
	// The envelope is one compact line that holds only the two keys of a
	// response, whose body holds the command and the message.
	if wantStdout := `{"schema_version":"v1","response":{"command":` + encode(t, canonicalCommand(dir+".tar.gz")) + `,"message":` + encode(t, wantMessage) + "}}\n"; got.stdout != wantStdout {
		t.Errorf("Run() stdout = %q, want %q", got.stdout, wantStdout)
	}
	entries, _ := readTarball(t, dir+".tar.gz")
	wantEntries := map[string]tarEntry{
		journeyID + "/":                     {Type: tar.TypeDir},
		journeyID + "/history_journey.json": {Type: tar.TypeReg, Content: `{"detection_history":{}}`},
	}
	if diff := cmp.Diff(wantEntries, entries); diff != "" {
		t.Errorf("Run() tarball mismatch (-want +got):\n%s", diff)
	}
	if strings.Contains(got.stderr, "warning") {
		t.Errorf("Run() stderr = %q, want no warning", got.stderr)
	}
}

func TestRun_SameRequestSameCommand(t *testing.T) {
	dir := newJourneyLogDir(t, map[string]string{"history_journey.json": "{}"})
	input := canonicalRequestWithLogDir(dir)

	first := runPlugin(input)
	second := runPlugin(input)

	if first.code != 0 || first.stdout != second.stdout || first.code != second.code {
		t.Errorf("Run() twice = %d %q, then %d %q, want the same response with exit code 0", first.code, first.stdout, second.code, second.stdout)
	}
}

func TestRun_EmptyJourneyLogDir(t *testing.T) {
	input := edited(t, func(e object) { journeyOf(e)["journey_log_dir"] = "" })

	got := runPlugin(input)

	if got.code != 0 {
		t.Fatalf("Run() = %d, want 0; stdout %q, stderr %q", got.code, got.stdout, got.stderr)
	}
	response := decodeEnvelope(t, got.stdout).Response
	command := response.Command
	if strings.Contains(command, "log_path") {
		t.Errorf("Run() command = %s, want no log_path", command)
	}
	// Without a tarball there is nothing to copy, so the message key is
	// left out.
	if response.Message != "" || strings.Contains(got.stdout, `"message"`) {
		t.Errorf("Run() stdout = %q, want no message", got.stdout)
	}
	parsed := parseCommand(t, command)
	if d, _ := decodeDescription(t, parsed.FaultReasons[0]["description"]); d.LogPath != nil {
		t.Errorf("Run() description log_path = %q, want none", *d.LogPath)
	}
	if !strings.Contains(got.stderr, "warning: journey.journey_log_dir is empty") {
		t.Errorf("Run() stderr = %q, want a warning about the empty journey_log_dir", got.stderr)
	}
}

func TestRun_FirstStepOfALadder(t *testing.T) {
	dir := newJourneyLogDir(t, map[string]string{"history_journey.json": "{}"})
	input := edited(t, func(e object) {
		journeyOf(e)["actions_taken"] = []any{}
		journeyOf(e)["diagnosis"] = []any{}
		journeyOf(e)["journey_log_dir"] = dir
	})

	got := runPlugin(input)

	if got.code != 0 {
		t.Fatalf("Run() = %d, want 0; stdout %q, stderr %q", got.code, got.stdout, got.stderr)
	}
	command := decodeEnvelope(t, got.stdout).Response.Command
	if strings.Contains(command, "recovery_actions_taken") {
		t.Errorf("Run() command = %s, want no recovery_actions_taken", command)
	}
	parsed := parseCommand(t, command)
	if len(parsed.FaultReasons) != 1 || parsed.FaultReasons[0]["behavior"] != "BEHAVIOR_UNSPECIFIED" {
		t.Errorf("Run() fault reasons = %v, want one with behavior BEHAVIOR_UNSPECIFIED", parsed.FaultReasons)
	}
	if !strings.Contains(got.stderr, "warning: journey.diagnosis has no verdict with a category") {
		t.Errorf("Run() stderr = %q, want a warning about the missing category", got.stderr)
	}
}

func TestRun_IgnoresArgumentsAndParameters(t *testing.T) {
	dir := newJourneyLogDir(t, map[string]string{"history_journey.json": "{}"})
	input := edited(t, func(e object) {
		journeyOf(e)["journey_log_dir"] = dir
		requestOf(e)["parameters"] = object{"disruption_schedule": "FUTURE", "customer_notes": "x"}
	})

	got := runPlugin(input, "execute", "--verbose")

	if got.code != 0 {
		t.Fatalf("Run() = %d, want 0; stdout %q, stderr %q", got.code, got.stdout, got.stderr)
	}
	if command := decodeEnvelope(t, got.stdout).Response.Command; command != canonicalCommand(dir+".tar.gz") {
		t.Errorf("Run() command =\n%s\nwant the command of the request without arguments and parameters\n%s", command, canonicalCommand(dir+".tar.gz"))
	}
	for _, want := range []string{`"execute"`, `"--verbose"`, `"disruption_schedule"`, `"customer_notes"`} {
		if !strings.Contains(got.stderr, want) {
			t.Errorf("Run() stderr = %q, want a note that names %s", got.stderr, want)
		}
	}
}

func TestRun_Errors(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "journey_logs", journeyID)
	tests := []struct {
		name  string
		input string
		// want is the whole reason, or its fixed prefix when it ends in
		// ": ".
		want string
	}{
		{name: "empty_stdin", input: "", want: "decoding request: "},
		{name: "unsupported_schema_version", input: `{"schema_version":"v2","request":{}}`, want: `unsupported schema_version "v2", want "v1"`},
		{name: "missing_request", input: `{"schema_version":"v1"}`, want: "missing request"},
		{name: "empty_failures", input: edited(t, func(e object) { journeyOf(e)["failures"] = []any{} }), want: "journey.failures is empty: nothing to report"},
		{name: "missing_journey_log_dir", input: canonicalRequestWithLogDir(missing), want: `reading journey log dir "` + missing + `": `},
		{name: "description_too_large", input: edited(t, func(e object) {
			var actions []any
			for i := 0; i < 700; i++ {
				actions = append(actions, object{"action": "reboot-os", "timestamp": "2026-10-22T01:15:12Z"})
			}
			journeyOf(e)["actions_taken"] = actions
			journeyOf(e)["journey_log_dir"] = ""
		}), want: "description too large: 40778 bytes without health checks, want at most 32768"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := runPlugin(tc.input)

			if got.code != 1 {
				t.Errorf("Run() = %d, want 1", got.code)
			}
			envelope := decodeEnvelope(t, got.stdout)
			if envelope.SchemaVersion != "v1" || envelope.Response != nil || envelope.Error == nil {
				t.Fatalf("Run() stdout = %q, want an error envelope of schema_version v1 without response", got.stdout)
			}
			reason := envelope.Error.Reason
			if strings.HasSuffix(tc.want, ": ") {
				if !strings.HasPrefix(reason, tc.want) || reason == tc.want {
					t.Errorf("Run() reason = %q, want prefix %q and a cause", reason, tc.want)
				}
			} else if reason != tc.want {
				t.Errorf("Run() reason = %q, want %q", reason, tc.want)
			}
			if !strings.Contains(got.stderr, reason) {
				t.Errorf("Run() stderr = %q, want it to log the reason %q", got.stderr, reason)
			}
		})
	}
}

// TestRun_NoIOBeforeValidation shows that a request whose last check fails
// leaves the journey log directory unpackaged.
func TestRun_NoIOBeforeValidation(t *testing.T) {
	dir := newJourneyLogDir(t, map[string]string{"history_journey.json": "{}"})
	input := edited(t, func(e object) {
		journeyOf(e)["journey_log_dir"] = dir
		actionOf(e, 0)["timestamp"] = ""
	})

	got := runPlugin(input)

	if got.code != 1 {
		t.Errorf("Run() = %d, want 1", got.code)
	}
	if reason := decodeEnvelope(t, got.stdout).Error.Reason; reason != "journey.actions_taken[0]: timestamp is empty" {
		t.Errorf("Run() reason = %q, want the actions_taken error", reason)
	}
	assertNoTarball(t, dir)
}

// TestRun_TarballIsWrittenBeforeTheDescriptionIsSized pins the processing
// order: the journey log is packaged before the description is built, so a
// description that is too large still leaves the tarball behind.
func TestRun_TarballIsWrittenBeforeTheDescriptionIsSized(t *testing.T) {
	dir := newJourneyLogDir(t, map[string]string{"history_journey.json": "{}"})
	input := edited(t, func(e object) {
		var actions []any
		for i := 0; i < 700; i++ {
			actions = append(actions, object{"action": "reboot-os", "timestamp": "2026-10-22T01:15:12Z"})
		}
		journeyOf(e)["actions_taken"] = actions
		journeyOf(e)["journey_log_dir"] = dir
	})

	got := runPlugin(input)

	if got.code != 1 || !strings.HasPrefix(decodeEnvelope(t, got.stdout).Error.Reason, "description too large: ") {
		t.Fatalf("Run() = %d with stdout %q, want 1 and a description too large error", got.code, got.stdout)
	}
	if _, err := os.Stat(dir + ".tar.gz"); err != nil {
		t.Errorf("os.Stat(%q) failed: %v, want the tarball to exist", dir+".tar.gz", err)
	}
}

// failingWriter is a writer that always fails.
type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

// TestRun_EnvelopeIsNotHTMLEscaped shows that <, > and & reach stdout as they
// are: they are printable ASCII and safe inside the single-quoted word.
func TestRun_EnvelopeIsNotHTMLEscaped(t *testing.T) {
	input := edited(t, func(e object) {
		journeyOf(e)["journey_log_dir"] = ""
		failureOf(e, 0)["messages"] = []any{"temp <90C> & rising"}
	})

	got := runPlugin(input)

	if got.code != 0 {
		t.Fatalf("Run() = %d, want 0; stdout %q, stderr %q", got.code, got.stdout, got.stderr)
	}
	if !strings.Contains(got.stdout, "temp <90C> & rising") {
		t.Errorf("Run() stdout = %q, want the message with <, > and & unescaped", got.stdout)
	}
}

func TestRun_StdoutWriteFailure(t *testing.T) {
	input := edited(t, func(e object) { journeyOf(e)["journey_log_dir"] = "" })
	var stderr strings.Builder

	code := Run(nil, Env{Stdin: strings.NewReader(input), Stdout: failingWriter{}, Stderr: &stderr})

	if code != 1 {
		t.Errorf("Run() with a failing stdout = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "broken pipe") {
		t.Errorf("Run() stderr = %q, want it to log the write error", stderr.String())
	}
}
