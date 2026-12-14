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

package linuxosreboot

import (
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// TestRun_DecodingErrors covers the requests the plugin cannot decode. Only
// the prefix of their reason is part of the contract.
func TestRun_DecodingErrors(t *testing.T) {
	tests := []struct {
		name  string
		stdin string
	}{
		// stdin is not exactly one JSON document.
		{name: "empty_stdin", stdin: ``},
		{name: "whitespace_only", stdin: " \n\t"},
		{name: "unbalanced_close", stdin: `}`},
		{name: "truncated", stdin: `{"schema_version":"v1","request":{"context":`},
		{name: "not_json", stdin: `schema_version: 1`},
		{name: "bom", stdin: "\xEF\xBB\xBF" + canonicalRequest},
		{name: "invalid_utf8_in_ignored_field", stdin: requestWithContext(`{"action":"reboot-os","node":{"instance_name":"` + "\xff\xfe" + `"},"targets":[{"kind":"NODE"}]}`)},
		{name: "invalid_utf8_in_parameters_key", stdin: requestWithParameters(`{"` + "\xc3\x28" + `":"x"}`)},
		{name: "invalid_utf8_after_envelope", stdin: canonicalRequest + "\xff"},
		{name: "data_after_envelope", stdin: canonicalRequest + ` x`},
		{name: "second_envelope", stdin: canonicalRequest + "\n" + canonicalRequest},
		{name: "data_after_envelope_of_other_version", stdin: `{"schema_version":"v2"} x`},
		{name: "nul_after_envelope", stdin: canonicalRequest + "\x00"},

		// The document is not an object.
		{name: "envelope_null", stdin: `null`},
		{name: "envelope_array", stdin: `[` + canonicalRequest + `]`},
		{name: "envelope_string", stdin: `"reboot-os"`},
		{name: "envelope_number", stdin: `1`},
		{name: "envelope_bool", stdin: `true`},

		// schema_version is not a string.
		{name: "schema_version_number", stdin: `{"schema_version":1,"request":{"context":{"action":"reboot-os","targets":[{"kind":"NODE"}]}}}`},
		{name: "schema_version_bool", stdin: `{"schema_version":true}`},
		{name: "schema_version_object", stdin: `{"schema_version":{"major":"v1"}}`},
		{name: "schema_version_array", stdin: `{"schema_version":["v1"]}`},

		// A field the plugin reads has the wrong JSON type.
		{name: "request_array", stdin: requestWith(`[]`)},
		{name: "request_string", stdin: requestWith(`"reboot-os"`)},
		{name: "request_number", stdin: requestWith(`0`)},
		{name: "request_bool", stdin: requestWith(`false`)},
		{name: "context_array", stdin: requestWithContext(`[]`)},
		{name: "context_string", stdin: requestWithContext(`"reboot-os"`)},
		{name: "context_number", stdin: requestWithContext(`7`)},
		{name: "action_number", stdin: requestWithContext(`{"action":5,"targets":[{"kind":"NODE"}]}`)},
		{name: "action_bool", stdin: requestWithContext(`{"action":true,"targets":[{"kind":"NODE"}]}`)},
		{name: "action_array", stdin: requestWithContext(`{"action":["reboot-os"],"targets":[{"kind":"NODE"}]}`)},
		{name: "action_object", stdin: requestWithContext(`{"action":{},"targets":[{"kind":"NODE"}]}`)},
		{name: "targets_object", stdin: requestWithTargets(`{"kind":"NODE"}`)},
		{name: "targets_string", stdin: requestWithTargets(`"NODE"`)},
		{name: "targets_number", stdin: requestWithTargets(`1`)},
		{name: "target_string", stdin: requestWithTargets(`["NODE"]`)},
		{name: "target_number", stdin: requestWithTargets(`[1]`)},
		{name: "target_array", stdin: requestWithTargets(`[[{"kind":"NODE"}]]`)},
		{name: "second_target_string", stdin: requestWithTargets(`[{"kind":"NODE"},"NODE"]`)},
		{name: "target_kind_number", stdin: requestWithTargets(`[{"kind":1}]`)},
		{name: "target_kind_array", stdin: requestWithTargets(`[{"kind":["NODE"]}]`)},
		{name: "target_kind_object", stdin: requestWithTargets(`[{"kind":{}}]`)},
		{name: "parameters_array", stdin: requestWithParameters(`[]`)},
		{name: "parameters_string", stdin: requestWithParameters(`"source=mds"`)},
		{name: "parameters_number", stdin: requestWithParameters(`3`)},
		{name: "parameters_bool", stdin: requestWithParameters(`false`)},

		// Types are checked before presence and values.
		{name: "context_missing_and_parameters_array", stdin: requestWith(`{"parameters":[]}`)},
		{name: "unsupported_action_and_targets_object", stdin: requestWithContext(`{"action":"report-faulty-host","targets":{}}`)},
		{name: "unsupported_action_and_parameters_array", stdin: requestWith(`{"context":{"action":"report-faulty-host","targets":[{"kind":"NODE"}]},"parameters":[]}`)},
		{name: "invalid_targets_and_parameters_string", stdin: requestWith(`{"context":{"action":"reboot-os","targets":[]},"parameters":"x"}`)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := runPlugin(nil, tc.stdin)

			if got.code != 1 {
				t.Errorf("Run() with stdin %q = %d, want 1", tc.stdin, got.code)
			}
			envelope, err := decodeEnvelope(got.stdout)
			if err != nil {
				t.Fatalf("Run() with stdin %q wrote an unexpected envelope: %v", tc.stdin, err)
			}
			if envelope.SchemaVersion != "v1" || envelope.Response != nil || envelope.Error == nil {
				t.Fatalf("Run() with stdin %q wrote %s, want an error envelope of schema version v1", tc.stdin, got.stdout)
			}
			if reason := envelope.Error.Reason; !strings.HasPrefix(reason, "decoding request: ") || reason == "decoding request: " {
				t.Errorf("Run() with stdin %q wrote reason %q, want %q followed by a cause", tc.stdin, reason, "decoding request: ")
			}
		})
	}
}

// TestRun_InvalidRequests covers the requests the plugin decodes and then
// rejects. Their reasons are part of the contract.
func TestRun_InvalidRequests(t *testing.T) {
	tests := []struct {
		name       string
		stdin      string
		wantReason string
	}{
		// schema_version.
		{name: "schema_version_missing", stdin: `{"request":{"context":{"action":"reboot-os","targets":[{"kind":"NODE"}]}}}`, wantReason: `unsupported schema_version "", want "v1"`},
		{name: "schema_version_null", stdin: `{"schema_version":null,"request":{"context":{"action":"reboot-os","targets":[{"kind":"NODE"}]}}}`, wantReason: `unsupported schema_version "", want "v1"`},
		{name: "schema_version_empty", stdin: `{"schema_version":""}`, wantReason: `unsupported schema_version "", want "v1"`},
		{name: "schema_version_newer", stdin: `{"schema_version":"v2","request":{"context":{"action":"reboot-os","targets":[{"kind":"NODE"}]}}}`, wantReason: `unsupported schema_version "v2", want "v1"`},
		{name: "schema_version_padded", stdin: `{"schema_version":" v1"}`, wantReason: `unsupported schema_version " v1", want "v1"`},
		{name: "schema_version_without_v", stdin: `{"schema_version":"1"}`, wantReason: `unsupported schema_version "1", want "v1"`},
		{name: "schema_version_quoted_with_escapes", stdin: `{"schema_version":"a\"b\\c\n\u0000"}`, wantReason: `unsupported schema_version "a\"b\\c\n\x00", want "v1"`},
		{name: "schema_version_key_in_other_case", stdin: `{"Schema_Version":"v1","request":{"context":{"action":"reboot-os","targets":[{"kind":"NODE"}]}}}`, wantReason: `unsupported schema_version "", want "v1"`},
		{name: "empty_envelope", stdin: `{}`, wantReason: `unsupported schema_version "", want "v1"`},
		// The version is reported whatever request contains.
		{name: "schema_version_newer_and_request_array", stdin: `{"schema_version":"v2","request":[]}`, wantReason: `unsupported schema_version "v2", want "v1"`},
		{name: "schema_version_newer_and_request_missing", stdin: `{"schema_version":"v2"}`, wantReason: `unsupported schema_version "v2", want "v1"`},
		{name: "schema_version_missing_and_action_number", stdin: `{"request":{"context":{"action":5}}}`, wantReason: `unsupported schema_version "", want "v1"`},

		// request and request.context.
		{name: "request_missing", stdin: `{"schema_version":"v1"}`, wantReason: `invalid request: request is missing`},
		{name: "request_null", stdin: requestWith(`null`), wantReason: `invalid request: request is missing`},
		{name: "request_key_in_other_case", stdin: `{"schema_version":"v1","Request":{"context":{"action":"reboot-os","targets":[{"kind":"NODE"}]}}}`, wantReason: `invalid request: request is missing`},
		{name: "context_missing", stdin: requestWith(`{}`), wantReason: `invalid request: context is missing`},
		{name: "context_missing_with_parameters", stdin: requestWith(`{"parameters":{"source":"mds"}}`), wantReason: `invalid request: context is missing`},
		{name: "context_null", stdin: requestWithContext(`null`), wantReason: `invalid request: context is missing`},

		// context.action.
		{name: "action_other", stdin: requestWithContext(`{"action":"report-faulty-host","targets":[{"kind":"NODE"}]}`), wantReason: `unsupported action "report-faulty-host", want "reboot-os"`},
		{name: "action_missing", stdin: requestWithContext(`{"targets":[{"kind":"NODE"}]}`), wantReason: `unsupported action "", want "reboot-os"`},
		{name: "action_null", stdin: requestWithContext(`{"action":null,"targets":[{"kind":"NODE"}]}`), wantReason: `unsupported action "", want "reboot-os"`},
		{name: "action_empty", stdin: requestWithContext(`{"action":"","targets":[{"kind":"NODE"}]}`), wantReason: `unsupported action "", want "reboot-os"`},
		{name: "action_in_other_case", stdin: requestWithContext(`{"action":"Reboot-OS","targets":[{"kind":"NODE"}]}`), wantReason: `unsupported action "Reboot-OS", want "reboot-os"`},
		{name: "action_padded", stdin: requestWithContext(`{"action":"reboot-os ","targets":[{"kind":"NODE"}]}`), wantReason: `unsupported action "reboot-os ", want "reboot-os"`},
		{name: "action_quoted_with_escapes", stdin: requestWithContext(`{"action":"a\"b\\c\n<d>é","targets":[{"kind":"NODE"}]}`), wantReason: `unsupported action "a\"b\\c\n<d>é", want "reboot-os"`},
		{name: "empty_context", stdin: requestWithContext(`{}`), wantReason: `unsupported action "", want "reboot-os"`},
		// The action is checked before the targets.
		{name: "action_other_and_targets_empty", stdin: requestWithContext(`{"action":"report-faulty-host","targets":[]}`), wantReason: `unsupported action "report-faulty-host", want "reboot-os"`},
		{name: "action_other_and_gpu_target", stdin: requestWithContext(`{"action":"gpu-reset","targets":[{"kind":"GPU","uuid":"GPU-1111"}]}`), wantReason: `unsupported action "gpu-reset", want "reboot-os"`},

		// context.targets.
		{name: "targets_missing", stdin: requestWithContext(`{"action":"reboot-os"}`), wantReason: `invalid targets: want exactly 1 NODE target`},
		{name: "targets_null", stdin: requestWithTargets(`null`), wantReason: `invalid targets: want exactly 1 NODE target`},
		{name: "targets_empty", stdin: requestWithTargets(`[]`), wantReason: `invalid targets: want exactly 1 NODE target`},
		{name: "two_node_targets", stdin: requestWithTargets(`[{"kind":"NODE"},{"kind":"NODE"}]`), wantReason: `invalid targets: want exactly 1 NODE target`},
		{name: "node_and_gpu_targets", stdin: requestWithTargets(`[{"kind":"NODE"},{"kind":"GPU","uuid":"GPU-1111"}]`), wantReason: `invalid targets: want exactly 1 NODE target`},
		{name: "gpu_target", stdin: requestWithTargets(`[{"kind":"GPU","uuid":"GPU-1111"}]`), wantReason: `invalid targets: want exactly 1 NODE target`},
		{name: "unknown_target_kind", stdin: requestWithTargets(`[{"kind":"CLUSTER"}]`), wantReason: `invalid targets: want exactly 1 NODE target`},
		{name: "target_kind_in_other_case", stdin: requestWithTargets(`[{"kind":"node"}]`), wantReason: `invalid targets: want exactly 1 NODE target`},
		{name: "target_kind_missing", stdin: requestWithTargets(`[{}]`), wantReason: `invalid targets: want exactly 1 NODE target`},
		{name: "target_kind_null", stdin: requestWithTargets(`[{"kind":null}]`), wantReason: `invalid targets: want exactly 1 NODE target`},
		{name: "target_kind_empty", stdin: requestWithTargets(`[{"kind":""}]`), wantReason: `invalid targets: want exactly 1 NODE target`},
		{name: "target_null", stdin: requestWithTargets(`[null]`), wantReason: `invalid targets: want exactly 1 NODE target`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := runPlugin(nil, tc.stdin)

			if got.code != 1 {
				t.Errorf("Run() with stdin %q = %d, want 1", tc.stdin, got.code)
			}
			envelope, err := decodeEnvelope(got.stdout)
			if err != nil {
				t.Fatalf("Run() with stdin %q wrote an unexpected envelope: %v", tc.stdin, err)
			}
			want := responseEnvelope{SchemaVersion: "v1", Error: &pluginError{Reason: tc.wantReason}}
			if diff := cmp.Diff(want, envelope); diff != "" {
				t.Errorf("Run() with stdin %q wrote an unexpected envelope (-want +got):\n%s", tc.stdin, diff)
			}
		})
	}
}

func TestDecodeRequest(t *testing.T) {
	tests := []struct {
		name string
		data string
		want *request
	}{
		{
			name: "canonical",
			data: canonicalRequest,
			want: &request{hasRequest: true, hasContext: true, action: "reboot-os", targetKinds: []string{"NODE"}},
		},
		{
			name: "request_missing",
			data: `{"schema_version":"v1"}`,
			want: &request{},
		},
		{
			name: "context_null",
			data: requestWith(`{"context":null,"parameters":{"b":1,"a":2}}`),
			want: &request{hasRequest: true, paramKeys: []string{"a", "b"}},
		},
		{
			name: "targets_in_order",
			data: requestWithTargets(`[{"kind":"GPU"},{},{"kind":"NODE"},null]`),
			want: &request{hasRequest: true, hasContext: true, action: "reboot-os", targetKinds: []string{"GPU", "", "NODE", ""}},
		},
		{
			name: "parameters_keys_sorted",
			data: requestWithParameters(`{"zeta":"1","alpha":null,"Mid":[]}`),
			want: &request{hasRequest: true, hasContext: true, action: "reboot-os", targetKinds: []string{"NODE"}, paramKeys: []string{"Mid", "alpha", "zeta"}},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := decodeRequest([]byte(tc.data))

			if err != nil {
				t.Fatalf("decodeRequest(%s) failed: %v", tc.data, err)
			}
			if diff := cmp.Diff(tc.want, got, cmp.AllowUnexported(request{})); diff != "" {
				t.Errorf("decodeRequest(%s) mismatch (-want +got):\n%s", tc.data, diff)
			}
		})
	}
}
