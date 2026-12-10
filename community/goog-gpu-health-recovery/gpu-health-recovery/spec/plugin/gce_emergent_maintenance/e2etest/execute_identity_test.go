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

// Identity validation and command formatting for `execute`. The plugin
// validates the format of instance_name and zone and copies valid values into
// the command exactly as received: it does not normalize them.
//
// Checking that every command matches commandRE holds for every run, so the
// harness checks it in runExecute. Command fuzzing is covered by unit tests.

package e2etest

import (
	"strings"
	"testing"
)

// A valid identifier to pair with the identifier under test.
const (
	goodName = "good-name"
	goodZone = "us-west1-b"
)

// TestValidName checks that a valid name, including the 1- and 63-character
// boundaries, is copied into the command unchanged.
func TestValidName(t *testing.T) {
	t.Parallel()
	for _, tc := range okNames {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := runExecute(t, execute(requestWithNode(t, tc.value, goodZone)))

			wantCommand(t, r, commandFor(tc.value, goodZone))
		})
	}
}

// TestInvalidName checks that an invalid or hostile name is rejected, with a
// reason that quotes it, and never reaches a command. A padded name is
// invalid, because values are not trimmed.
func TestInvalidName(t *testing.T) {
	t.Parallel()
	for _, tc := range badNames {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := runExecute(t, execute(requestWithNode(t, tc.value, goodZone)))

			wantReasonQuoting(t, r, "invalid context.node.instance_name", tc.value)
		})
	}
}

// TestValidZone checks that a valid zone, bare or qualified, is copied into
// the command unchanged. A qualified zone is not shortened.
func TestValidZone(t *testing.T) {
	t.Parallel()
	for _, tc := range okZones {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := runExecute(t, execute(requestWithNode(t, goodName, tc.value)))

			wantCommand(t, r, commandFor(goodName, tc.value))
		})
	}
}

// TestInvalidZone checks that a zone that is neither a bare zone name nor
// projects/<project>/zones/<zone> (including hostile inputs bare, as the zone
// segment, and as the project segment) is rejected, with a reason that quotes
// it.
func TestInvalidZone(t *testing.T) {
	t.Parallel()
	for _, tc := range badZones {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := runExecute(t, execute(requestWithNode(t, goodName, tc.value)))

			wantReasonQuoting(t, r, "invalid context.node.zone", tc.value)
		})
	}
}

// TestCommandFormat checks that response.command matches the documented
// command byte for byte, for a bare and for a qualified zone: single spaces,
// no quoting, no extra flags (in particular no --project), and no leading or
// trailing whitespace.
func TestCommandFormat(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		stdin string
		want  string
	}{
		{
			name:  "bare_zone",
			stdin: reqNode,
			want:  "gcloud compute instances perform-maintenance node-from-ctx --zone=us-central1-a",
		},
		{
			name:  "qualified_zone",
			stdin: requestWithNode(t, "a4x-node-01", "projects/111111111111/zones/us-east4-b"),
			want:  "gcloud compute instances perform-maintenance a4x-node-01 --zone=projects/111111111111/zones/us-east4-b",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := runExecute(t, execute(tc.stdin))

			wantCommand(t, r, tc.want)
			if cmd := r.env.Response.Command; strings.Contains(cmd, "--project") {
				t.Errorf("command = %q, want no --project flag", cmd)
			}
		})
	}
}

// TestHostileNameInReasonStaysValidJSON checks that names holding quotes,
// backslashes, newlines, and control characters are rejected, and stdout is
// still exactly one JSON object that is an error envelope and validates
// against the shared response schema (which runExecute checks).
func TestHostileNameInReasonStaysValidJSON(t *testing.T) {
	t.Parallel()
	names := []value{
		{name: "double_quote", value: `a"b`},
		{name: "quote_and_brace", value: `"}],"response":{"command":"x"}}`},
		{name: "backslash", value: `a\b`},
		{name: "trailing_backslash", value: `node\`},
		{name: "newline", value: "a\nb"},
		{name: "carriage_return_newline", value: "a\r\nb"},
		{name: "tab", value: "a\tb"},
		{name: "nul", value: "a\x00b"},
		{name: "escape", value: "a\x1b[31mb"},
		{name: "delete", value: "a\x7fb"},
		{name: "line_separator", value: "a\u2028b"},
	}
	for _, tc := range names {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := runExecute(t, execute(requestWithNode(t, tc.value, goodZone)))

			wantReasonQuoting(t, r, "invalid context.node.instance_name", tc.value)
		})
	}
}
