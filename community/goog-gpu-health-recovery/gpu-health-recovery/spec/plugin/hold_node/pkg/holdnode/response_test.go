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
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/google/go-cmp/cmp"
)

func TestCapReason(t *testing.T) {
	tests := []struct {
		name   string
		reason string
		want   string
	}{
		{name: "empty", reason: "", want: ""},
		{name: "short", reason: "invalid request: request is missing", want: "invalid request: request is missing"},
		{name: "at_the_limit", reason: strings.Repeat("a", 4096), want: strings.Repeat("a", 4096)},
		{name: "one_byte_over", reason: strings.Repeat("a", 4097), want: strings.Repeat("a", 4096)},
		{name: "far_over", reason: strings.Repeat("a", 1<<20), want: strings.Repeat("a", 4096)},
		// The cut falls after the first byte of a 2-byte character.
		{name: "cut_splits_two_byte_character", reason: strings.Repeat("a", 4095) + "é", want: strings.Repeat("a", 4095)},
		// The cut falls after the second byte of a 3-byte character.
		{name: "cut_splits_three_byte_character", reason: strings.Repeat("a", 4094) + "€", want: strings.Repeat("a", 4094)},
		// The cut falls after the third byte of a 4-byte character.
		{name: "cut_splits_four_byte_character", reason: strings.Repeat("a", 4093) + "😀", want: strings.Repeat("a", 4093)},
		{name: "character_ends_at_the_limit", reason: strings.Repeat("a", 4093) + "€" + "b", want: strings.Repeat("a", 4093) + "€"},
		{name: "multibyte_at_the_limit", reason: strings.Repeat("é", 2048), want: strings.Repeat("é", 2048)},
		{name: "multibyte_over_the_limit", reason: strings.Repeat("€", 2000), want: strings.Repeat("€", 1365)},
		{name: "invalid_byte_replaced", reason: "a\xffb", want: "a\uFFFDb"},
		{name: "run_of_invalid_bytes_replaced_once", reason: "a\xff\xfe\xfdb", want: "a\uFFFDb"},
		// A replacement is 3 bytes, so the reason grows from 4096 to 8192
		// bytes before it is cut.
		{name: "invalid_bytes_replaced_then_cut", reason: strings.Repeat("\xffa", 2048), want: strings.Repeat("\uFFFDa", 1024)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := capReason(tc.reason)

			if got != tc.want {
				t.Errorf("capReason(%d bytes) = %d bytes, want %d bytes:\ngot  %.80q...\nwant %.80q...", len(tc.reason), len(got), len(tc.want), got, tc.want)
			}
			if len(got) > maxReasonBytes {
				t.Errorf("capReason(%d bytes) = %d bytes, want at most %d", len(tc.reason), len(got), maxReasonBytes)
			}
			if !utf8.ValidString(got) {
				t.Errorf("capReason(%d bytes) is not valid UTF-8", len(tc.reason))
			}
		})
	}
}

func TestRun_CapsReason(t *testing.T) {
	tests := []struct {
		name string
		// action is the request's context.action, which the reason quotes.
		action string
		// wantReason is the capped reason.
		wantReason string
	}{
		{
			name:       "ascii",
			action:     strings.Repeat("a", 5000),
			wantReason: `unsupported action "` + strings.Repeat("a", 4096-len(`unsupported action "`)),
		},
		{
			// The quoted value starts at byte 20, so the limit falls inside
			// the 1359th 3-byte character.
			name:       "cut_back_to_character_boundary",
			action:     strings.Repeat("€", 5000),
			wantReason: `unsupported action "` + strings.Repeat("€", 1358),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			stdin := requestWithContext(`{"action":"` + tc.action + `","targets":[{"kind":"NODE"}]}`)

			got := runPlugin(nil, stdin)

			if got.code != 1 {
				t.Errorf("Run() with a %d-byte action = %d, want 1", len(tc.action), got.code)
			}
			envelope, err := decodeEnvelope(got.stdout)
			if err != nil {
				t.Fatalf("Run() with a %d-byte action wrote an unexpected envelope: %v", len(tc.action), err)
			}
			want := responseEnvelope{SchemaVersion: "v1", Error: &pluginError{Reason: tc.wantReason}}
			if diff := cmp.Diff(want, envelope); diff != "" {
				t.Errorf("Run() with a %d-byte action wrote an unexpected envelope (-want +got):\n%s", len(tc.action), diff)
			}
		})
	}
}

// TestRun_CapsDecodingReason checks that a decoding reason that quotes a large
// value is capped too.
func TestRun_CapsDecodingReason(t *testing.T) {
	stdin := requestWith(`"` + strings.Repeat("x", 1<<20) + `"`)

	got := runPlugin(nil, stdin)

	if got.code != 1 {
		t.Errorf("Run() with a 1 MiB request string = %d, want 1", got.code)
	}
	envelope, err := decodeEnvelope(got.stdout)
	if err != nil {
		t.Fatalf("Run() with a 1 MiB request string wrote an unexpected envelope: %v", err)
	}
	if envelope.Error == nil {
		t.Fatalf("Run() with a 1 MiB request string wrote %.200q, want an error envelope", got.stdout)
	}
	reason := envelope.Error.Reason
	if !strings.HasPrefix(reason, "decoding request: ") {
		t.Errorf("Run() with a 1 MiB request string wrote reason %.80q..., want the prefix %q", reason, "decoding request: ")
	}
	if len(reason) != maxReasonBytes {
		t.Errorf("Run() with a 1 MiB request string wrote a reason of %d bytes, want %d", len(reason), maxReasonBytes)
	}
}

func TestWriteEnvelope(t *testing.T) {
	tests := []struct {
		name     string
		envelope responseEnvelope
		want     string
	}{
		{
			name:     "response",
			envelope: responseEnvelope{SchemaVersion: "v1", Response: &pluginResponse{Command: "echo 'Hold this node.'", Message: "Hold this node."}},
			want:     `{"schema_version":"v1","response":{"command":"echo 'Hold this node.'","message":"Hold this node."}}` + "\n",
		},
		{
			name:     "response_without_message",
			envelope: responseEnvelope{SchemaVersion: "v1", Response: &pluginResponse{Command: "echo 'Hold this node.'"}},
			want:     `{"schema_version":"v1","response":{"command":"echo 'Hold this node.'"}}` + "\n",
		},
		{
			name:     "error",
			envelope: responseEnvelope{SchemaVersion: "v1", Error: &pluginError{Reason: "invalid request: request is missing"}},
			want:     `{"schema_version":"v1","error":{"reason":"invalid request: request is missing"}}` + "\n",
		},
		{
			name:     "html_characters_are_not_escaped",
			envelope: responseEnvelope{SchemaVersion: "v1", Error: &pluginError{Reason: `unsupported action "<a&b>"`}},
			want:     `{"schema_version":"v1","error":{"reason":"unsupported action \"<a&b>\""}}` + "\n",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer

			err := writeEnvelope(&buf, tc.envelope)

			if err != nil {
				t.Fatalf("writeEnvelope(%+v) failed: %v", tc.envelope, err)
			}
			if diff := cmp.Diff(tc.want, buf.String()); diff != "" {
				t.Errorf("writeEnvelope(%+v) mismatch (-want +got):\n%s", tc.envelope, diff)
			}
		})
	}
}
