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

//go:build linux

// Invocation and subcommand dispatch tests for `execute`.
//
// Every failure must produce a valid error envelope; the harness checks that
// in runExecute on every run rather than in a standalone test here.

package e2etest

import (
	"bytes"
	"encoding/json"
	"sort"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// TestExecuteValidEnvelope checks that `execute` with the canonical envelope
// writes a response envelope with the context.node command.
func TestExecuteValidEnvelope(t *testing.T) {
	t.Parallel()

	r := runExecute(t, execute(reqNode))

	wantCommand(t, r, ctxCommand)
	if r.env.SchemaVersion != "v1" {
		t.Errorf("schema_version = %q, want %q", r.env.SchemaVersion, "v1")
	}
}

// errorKeys returns the sorted keys of the error body of the envelope on r's
// stdout.
func errorKeys(t *testing.T, r *result) []string {
	t.Helper()
	var doc struct {
		Error map[string]json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(r.stdout), &doc); err != nil {
		t.Fatalf("decode stdout: %v\n%s", err, r)
	}
	keys := make([]string, 0, len(doc.Error))
	for key := range doc.Error {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// TestExecuteMissingSubcommand checks that invoking the binary with no CLI
// argument is a dispatch error. It is an error envelope a recovery caller can
// read (which runExecute checks), written by the dispatch shared with the
// `check` subcommand.
func TestExecuteMissingSubcommand(t *testing.T) {
	t.Parallel()
	inv := execute(reqNode)
	inv.args = nil

	r := runExecute(t, inv)

	wantReasonAround(t, r, "unsupported subcommand", `want "check" or "execute"`)
}

// TestExecuteUnsupportedSubcommand checks that an unrecognized first argument
// is a dispatch error, whatever follows it. For a single argument the reason
// quotes it. For `foo execute` only the prefix is checked: the exact text
// belongs to the dispatch shared with the `check` subcommand.
func TestExecuteUnsupportedSubcommand(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		args []string
		// wantReason is the exact reason; empty checks only the prefix.
		wantReason string
	}{
		{name: "foo", args: []string{"foo"}, wantReason: `unsupported subcommand "foo", want "check" or "execute"`},
		{name: "uppercase", args: []string{"EXECUTE"}, wantReason: `unsupported subcommand "EXECUTE", want "check" or "execute"`},
		{name: "abbreviated", args: []string{"exec"}, wantReason: `unsupported subcommand "exec", want "check" or "execute"`},
		{name: "flag_spelling", args: []string{"--execute"}, wantReason: `unsupported subcommand "--execute", want "check" or "execute"`},
		{name: "unrecognized_then_execute", args: []string{"foo", "execute"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			inv := execute(reqNode)
			inv.args = tc.args

			r := runExecute(t, inv)

			if tc.wantReason == "" {
				wantReasonPrefix(t, r, "unsupported subcommand")
				return
			}
			wantExecuteReason(t, r, tc.wantReason)
		})
	}
}

// TestExecuteWithExtraArgument checks that once the first argument is
// `execute`, the binary runs as the recovery plugin, so an extra argument is
// reported in the recovery plugin's own error envelope, whose error holds
// only reason. The reason quotes all arguments.
func TestExecuteWithExtraArgument(t *testing.T) {
	t.Parallel()
	inv := execute(reqNode)
	inv.args = []string{"execute", "extra"}

	r := runExecute(t, inv)

	wantExecuteReason(t, r, `unsupported subcommand "execute extra", want "check" or "execute"`)
	if diff := cmp.Diff([]string{"reason"}, errorKeys(t, r)); diff != "" {
		t.Errorf("keys of error mismatch (-want +got):\n%s\n%s", diff, r)
	}
}

// TestStdinNotAnEnvelope checks that decodable JSON that is not an envelope
// is rejected with an error envelope. The reason is about schema_version,
// because the version is checked first.
func TestStdinNotAnEnvelope(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		stdin string
	}{
		{
			name:  "bare_request",
			stdin: `{"context":{"action":"approve-emergent-maintenance","node":{"instance_name":"node-from-ctx","zone":"us-central1-a"},"targets":[{"kind":"NODE"}]},"parameters":{}}`,
		},
		{name: "unrelated_object", stdin: `{"foo":"bar"}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := runExecute(t, execute(tc.stdin))

			wantReasonAround(t, r, "unsupported schema_version ", `, want "v1"`)
		})
	}
}
