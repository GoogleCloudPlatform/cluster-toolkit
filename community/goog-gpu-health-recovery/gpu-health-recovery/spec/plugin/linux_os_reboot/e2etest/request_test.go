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

// Request validation and error reason tests.

package e2etest

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestUnsupportedSchemaVersion checks that a missing, null, or unknown
// schema_version returns an error whose reason quotes the value (with missing
// or null quoted as "").
func TestUnsupportedSchemaVersion(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// version is the raw JSON of schema_version; empty omits it.
		version string
		// quoted is the value the reason quotes.
		quoted string
	}{
		{name: "omitted", version: "", quoted: ""},
		{name: "null", version: `null`, quoted: ""},
		{name: "empty", version: `""`, quoted: ""},
		{name: "v2", version: `"v2"`, quoted: "v2"},
		{name: "v1_dot_0", version: `"v1.0"`, quoted: "v1.0"},
		{name: "without_v", version: `"1"`, quoted: "1"},
		{name: "leading_space", version: `" v1"`, quoted: " v1"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := runPlugin(t, run(editRequest(func(r *request) { r.version = tc.version })))

			wantReason(t, r, unsupportedVersionReason(tc.quoted))
		})
	}
}

// TestUnsupportedAction checks that context.action must be exactly "reboot-os".
// The reason quotes the value; a missing or null value is quoted as "".
func TestUnsupportedAction(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// action is the raw JSON of context.action; empty omits it.
		action string
		// quoted is the value the reason quotes.
		quoted string
	}{
		{name: "omitted", action: "", quoted: ""},
		{name: "null", action: `null`, quoted: ""},
		{name: "empty", action: `""`, quoted: ""},
		{name: "report_faulty_host", action: `"report-faulty-host"`, quoted: "report-faulty-host"},
		{name: "approve_emergent_maintenance", action: `"approve-emergent-maintenance"`, quoted: "approve-emergent-maintenance"},
		{name: "hold_node", action: `"hold-node"`, quoted: "hold-node"},
		{name: "plugin_name", action: `"linux-os-reboot-plugin"`, quoted: "linux-os-reboot-plugin"},
		{name: "uppercase", action: `"REBOOT-OS"`, quoted: "REBOOT-OS"},
		{name: "leading_space", action: `" reboot-os"`, quoted: " reboot-os"},
		{name: "trailing_newline", action: `"reboot-os\n"`, quoted: "reboot-os\n"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := runPlugin(t, run(editRequest(func(r *request) { r.action = tc.action })))

			wantReason(t, r, unsupportedActionReason(tc.quoted))
		})
	}
}

// TestInvalidTargets checks that context.targets must be exactly one NODE
// target.
func TestInvalidTargets(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// targets is the raw JSON of context.targets; empty omits it.
		targets string
	}{
		{name: "omitted", targets: ""},
		{name: "null", targets: `null`},
		{name: "empty", targets: `[]`},
		{name: "gpu", targets: `[{"kind":"GPU","uuid":"GPU-1111"}]`},
		{name: "two_nodes", targets: `[{"kind":"NODE"},{"kind":"NODE"}]`},
		{name: "node_and_gpu", targets: `[{"kind":"NODE"},{"kind":"GPU","uuid":"GPU-1111"}]`},
		{name: "lowercase_kind", targets: `[{"kind":"node"}]`},
		{name: "empty_kind", targets: `[{"kind":""}]`},
		{name: "null_kind", targets: `[{"kind":null}]`},
		{name: "no_kind", targets: `[{}]`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := runPlugin(t, run(editRequest(func(r *request) { r.targets = tc.targets })))

			wantReason(t, r, invalidTargetsReason)
		})
	}
}

// TestMissingRequestOrContext checks that a missing or null request or
// request.context is reported as such. An empty context is present, so the
// first check of its contents (the action check) reports it.
func TestMissingRequestOrContext(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		stdin      string
		wantReason string
	}{
		{name: "request_omitted", stdin: `{"schema_version":"v1"}`, wantReason: missingRequestReason},
		{name: "request_null", stdin: `{"schema_version":"v1","request":null}`, wantReason: missingRequestReason},
		{name: "request_empty", stdin: `{"schema_version":"v1","request":{}}`, wantReason: missingContextReason},
		{name: "context_omitted", stdin: `{"schema_version":"v1","request":{"parameters":{}}}`, wantReason: missingContextReason},
		{name: "context_null", stdin: `{"schema_version":"v1","request":{"context":null,"parameters":{}}}`, wantReason: missingContextReason},
		{name: "context_empty", stdin: `{"schema_version":"v1","request":{"context":{},"parameters":{}}}`, wantReason: unsupportedActionReason("")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := runPlugin(t, run(tc.stdin))

			wantReason(t, r, tc.wantReason)
		})
	}
}

// TestMalformedStdin checks that stdin that is not exactly one decodable JSON
// document returns a "decoding request" error. That includes stdin that is not
// valid UTF-8, wherever the invalid bytes are.
func TestMalformedStdin(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		stdin string
	}{
		{name: "empty", stdin: ""},
		{name: "whitespace_only", stdin: " \n\t "},
		{name: "truncated", stdin: reqCanonical[:len(reqCanonical)-10]},
		{name: "not_json", stdin: "action=reboot-os"},
		{name: "not_utf8", stdin: "\xff\xfe\xfd"},
		// Invalid bytes inside a JSON string, in a field the plugin reads and
		// in fields it ignores.
		{name: "not_utf8_in_action", stdin: strings.Replace(reqCanonical, "reboot-os", "reboot-\xff\xfe", 1)},
		{name: "not_utf8_in_instance_name", stdin: strings.Replace(reqCanonical, "a4x-node-01", "a4x-\xff\xfe", 1)},
		{name: "not_utf8_in_unknown_field", stdin: strings.Replace(reqCanonical, `{"schema_version"`, "{\"note\":\"bad\xe9\",\"schema_version\"", 1)},
		{name: "utf8_bom", stdin: "\xef\xbb\xbf" + reqCanonical},
		{name: "trailing_junk", stdin: reqCanonical + "x"},
		{name: "trailing_junk_after_newline", stdin: reqCanonical + "\nx"},
		{name: "second_envelope", stdin: reqCanonical + reqCanonical},
		{name: "second_envelope_on_next_line", stdin: reqCanonical + "\n" + reqCanonical + "\n"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := runPlugin(t, run(tc.stdin))

			wantReasonPrefix(t, r, decodingPrefix)
		})
	}
}

// TestSurroundingWhitespaceAccepted checks that an envelope with only
// whitespace before or after it is accepted.
func TestSurroundingWhitespaceAccepted(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		stdin string
	}{
		{name: "trailing_newline", stdin: reqCanonical + "\n"},
		{name: "trailing_whitespace", stdin: reqCanonical + " \t\r\n \n"},
		{name: "leading_whitespace", stdin: "\n  " + reqCanonical},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := runPlugin(t, run(tc.stdin))

			wantResponse(t, r)
		})
	}
}

// wrongTypeRequests holds envelopes in which the document itself, or a field
// the plugin reads, has the wrong JSON type.
var wrongTypeRequests = []struct {
	name  string
	stdin string
}{
	{name: "document_array", stdin: `[]`},
	{name: "document_string", stdin: `"x"`},
	{name: "document_number", stdin: `1`},
	{name: "document_null", stdin: `null`},
	{name: "schema_version_number", stdin: editRequest(func(r *request) { r.version = `1` })},
	{name: "schema_version_object", stdin: editRequest(func(r *request) { r.version = `{}` })},
	{name: "request_array", stdin: `{"schema_version":"v1","request":[]}`},
	{name: "request_string", stdin: `{"schema_version":"v1","request":"x"}`},
	{name: "context_string", stdin: `{"schema_version":"v1","request":{"context":"x","parameters":{}}}`},
	{name: "context_array", stdin: `{"schema_version":"v1","request":{"context":[],"parameters":{}}}`},
	{name: "action_number", stdin: editRequest(func(r *request) { r.action = `1` })},
	{name: "action_object", stdin: editRequest(func(r *request) { r.action = `{}` })},
	{name: "targets_object", stdin: editRequest(func(r *request) { r.targets = `{}` })},
	{name: "targets_string", stdin: editRequest(func(r *request) { r.targets = `"NODE"` })},
	{name: "target_string", stdin: editRequest(func(r *request) { r.targets = `["NODE"]` })},
	{name: "kind_number", stdin: editRequest(func(r *request) { r.targets = `[{"kind":1}]` })},
	{name: "parameters_array", stdin: editRequest(func(r *request) { r.parameters = `[]` })},
	{name: "parameters_string", stdin: editRequest(func(r *request) { r.parameters = `"x"` })},
}

// TestWrongJSONType checks that a document that is not a JSON object, or a
// field the plugin reads that has the wrong JSON type, returns a "decoding
// request" error.
func TestWrongJSONType(t *testing.T) {
	t.Parallel()
	for _, tc := range wrongTypeRequests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := runPlugin(t, run(tc.stdin))

			wantReasonPrefix(t, r, decodingPrefix)
		})
	}
}

// fixture is one request envelope for stdin.
type fixture struct {
	name  string
	stdin string
}

// ignoredNodes holds context.node values, all of which the plugin ignores
// regardless of their JSON type. The command names no instance.
var ignoredNodes = []fixture{
	{name: "node_omitted", stdin: editRequest(func(r *request) { r.node = "" })},
	{name: "node_null", stdin: editRequest(func(r *request) { r.node = `null` })},
	{name: "node_empty", stdin: editRequest(func(r *request) { r.node = `{}` })},
	{name: "node_string", stdin: editRequest(func(r *request) { r.node = `"x"` })},
	{name: "node_array", stdin: editRequest(func(r *request) { r.node = `[1]` })},
	{name: "node_name_only", stdin: editRequest(func(r *request) { r.node = `{"instance_name":"a4x-node-01"}` })},
	{name: "node_empty_identifiers", stdin: editRequest(func(r *request) { r.node = `{"instance_name":"","zone":""}` })},
	{name: "node_other_instance", stdin: editRequest(func(r *request) {
		r.node = `{"instance_name":"other-node","zone":"projects/123456789/zones/europe-west4-b","boot_id":"b1"}`
	})},
	{name: "node_identifiers_of_wrong_type", stdin: editRequest(func(r *request) { r.node = `{"instance_name":1,"zone":[],"boot_id":5}` })},
	{name: "node_shell_metacharacters", stdin: editRequest(func(r *request) {
		r.node = `{"instance_name":"a;halt","zone":"$(halt) && halt #"}`
	})},
	{name: "node_option_injection", stdin: editRequest(func(r *request) {
		r.node = `{"instance_name":"--force --force","zone":"-ff"}`
	})},
	{name: "node_newline", stdin: editRequest(func(r *request) { r.node = `{"instance_name":"a\nhalt","zone":"us-central1-a"}` })},
}

// ignoredJourneys holds request.journey values, all of which the plugin
// ignores regardless of their JSON type. The action does not request a
// journey.
var ignoredJourneys = []fixture{
	{name: "journey_populated", stdin: editRequest(func(r *request) { r.journey = fullJourney })},
	{name: "journey_null", stdin: editRequest(func(r *request) { r.journey = `null` })},
	{name: "journey_empty", stdin: editRequest(func(r *request) { r.journey = `{}` })},
	{name: "journey_string", stdin: editRequest(func(r *request) { r.journey = `"x"` })},
	{name: "journey_array", stdin: editRequest(func(r *request) { r.journey = `[]` })},
}

// ignoredAdditions holds requests with a uuid on the NODE target or unknown
// fields at every level of the envelope.
var ignoredAdditions = []fixture{
	{name: "uuid_on_node_target", stdin: editRequest(func(r *request) { r.targets = `[{"kind":"NODE","uuid":"GPU-1111"}]` })},
	{name: "uuid_number", stdin: editRequest(func(r *request) { r.targets = `[{"kind":"NODE","uuid":5}]` })},
	{name: "unknown_field_in_envelope", stdin: `{"schema_version":"v1","new_field":{"a":[1,2]},"request":{"context":{"action":"reboot-os","targets":[{"kind":"NODE"}]},"parameters":{}}}`},
	{name: "unknown_field_in_request", stdin: `{"schema_version":"v1","request":{"new_field":123,"context":{"action":"reboot-os","targets":[{"kind":"NODE"}]},"parameters":{}}}`},
	{name: "unknown_field_in_context", stdin: `{"schema_version":"v1","request":{"context":{"action":"reboot-os","command":"halt","targets":[{"kind":"NODE"}]},"parameters":{}}}`},
	{name: "unknown_field_in_target", stdin: `{"schema_version":"v1","request":{"context":{"action":"reboot-os","targets":[{"kind":"NODE","new_field":true}]},"parameters":{}}}`},
	{name: "response_in_request", stdin: `{"schema_version":"v1","response":{"command":"halt"},"error":{"reason":"x"},"request":{"context":{"action":"reboot-os","targets":[{"kind":"NODE"}]},"parameters":{}}}`},
}

// TestNodeIgnored checks that context.node does not change stdout by a single
// byte, so every valid request gets the same command and no value from the
// request reaches it.
func TestNodeIgnored(t *testing.T) {
	t.Parallel()
	baseline := runPlugin(t, run(reqCanonical))
	wantResponse(t, baseline)

	for _, tc := range ignoredNodes {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := runPlugin(t, run(tc.stdin))

			wantSameStdout(t, r, baseline, tc.name)
		})
	}
}

// TestJourneyIgnored checks that a journey, whatever it holds, does not change
// stdout by a single byte.
func TestJourneyIgnored(t *testing.T) {
	t.Parallel()
	baseline := runPlugin(t, run(reqCanonical))
	wantResponse(t, baseline)

	for _, tc := range ignoredJourneys {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := runPlugin(t, run(tc.stdin))

			wantSameStdout(t, r, baseline, tc.name)
		})
	}
}

// TestUnknownFieldsIgnored checks that unknown keys at every level of the
// envelope, as well as uuid on the NODE target, do not change stdout by a
// single byte.
func TestUnknownFieldsIgnored(t *testing.T) {
	t.Parallel()
	baseline := runPlugin(t, run(reqCanonical))
	wantResponse(t, baseline)

	for _, tc := range ignoredAdditions {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := runPlugin(t, run(tc.stdin))

			wantSameStdout(t, r, baseline, tc.name)
		})
	}
}

// ignoredParameters holds request.parameters values, all of which the plugin
// ignores. keys lists the parameter keys present in each value.
var ignoredParameters = []struct {
	name string
	// parameters is the raw JSON of request.parameters; empty omits it.
	parameters string
	keys       []string
}{
	{name: "omitted", parameters: ""},
	{name: "null", parameters: `null`},
	{name: "empty_object", parameters: `{}`},
	{name: "one_key", parameters: `{"zz_ignored_key_1":"x"}`, keys: []string{ignoredKey1}},
	{name: "two_keys", parameters: `{"zz_ignored_key_1":"x","zz_ignored_key_2":"y"}`, keys: []string{ignoredKey1, ignoredKey2}},
	{name: "command_key", parameters: `{"command":"halt","zz_ignored_key_1":"x"}`, keys: []string{"command", ignoredKey1}},
	{name: "empty_value", parameters: `{"zz_ignored_key_1":""}`, keys: []string{ignoredKey1}},
	// Values are not type-checked.
	{name: "number_value", parameters: `{"zz_ignored_key_1":1}`, keys: []string{ignoredKey1}},
	{name: "null_value", parameters: `{"zz_ignored_key_1":null}`, keys: []string{ignoredKey1}},
	{name: "object_value", parameters: `{"zz_ignored_key_1":{"a":[]}}`, keys: []string{ignoredKey1}},
}

// TestParametersIgnored checks that the plugin reads no parameters. Whatever
// request.parameters holds, stdout is identical byte for byte, and stderr
// names every key. The canonical request shows that the unique key names do
// not appear in stderr for another reason.
func TestParametersIgnored(t *testing.T) {
	t.Parallel()
	baseline := runPlugin(t, run(reqCanonical))
	wantResponse(t, baseline)
	wantStderrLacks(t, baseline, ignoredKey1, ignoredKey2)

	for _, tc := range ignoredParameters {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := runPlugin(t, run(editRequest(func(r *request) { r.parameters = tc.parameters })))

			wantSameStdout(t, r, baseline, "parameters "+tc.parameters)
			wantStderrContains(t, r, tc.keys...)
		})
	}
}

// TestValidationOrder checks that when a request has two defects, the error
// reason reports the one checked earlier in the validation order.
func TestValidationOrder(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		stdin      string
		wantReason string
	}{
		// An unknown schema_version is reported whatever request contains.
		{
			name: "unknown_version_and_unsupported_action",
			stdin: editRequest(func(r *request) {
				r.version = `"v2"`
				r.action = `"hold-node"`
			}),
			wantReason: unsupportedVersionReason("v2"),
		},
		{
			name:       "unknown_version_and_request_of_wrong_type",
			stdin:      `{"schema_version":"v2","request":"x"}`,
			wantReason: unsupportedVersionReason("v2"),
		},
		{
			name: "unknown_version_and_action_of_wrong_type",
			stdin: editRequest(func(r *request) {
				r.version = `"v2"`
				r.action = `1`
			}),
			wantReason: unsupportedVersionReason("v2"),
		},
		{
			name:       "unknown_version_and_missing_request",
			stdin:      `{"schema_version":"v2"}`,
			wantReason: unsupportedVersionReason("v2"),
		},
		// The action is checked before the targets.
		{
			name: "unsupported_action_and_no_targets",
			stdin: editRequest(func(r *request) {
				r.action = `"hold-node"`
				r.targets = `[]`
			}),
			wantReason: unsupportedActionReason("hold-node"),
		},
		{
			name: "missing_action_and_gpu_target",
			stdin: editRequest(func(r *request) {
				r.action = ""
				r.targets = `[{"kind":"GPU","uuid":"GPU-1111"}]`
			}),
			wantReason: unsupportedActionReason(""),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := runPlugin(t, run(tc.stdin))

			wantReason(t, r, tc.wantReason)
		})
	}
}

// TestDecodingErrorsComeFirst checks that a value of the wrong JSON type
// produces a decoding error even when the request also has a defect that a
// later check would report: a wrong type for schema_version takes precedence
// over the version check, and a wrong type inside request takes precedence
// over checks of request's contents.
func TestDecodingErrorsComeFirst(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		stdin string
	}{
		{
			name: "version_of_wrong_type_and_unsupported_action",
			stdin: editRequest(func(r *request) {
				r.version = `1`
				r.action = `"hold-node"`
			}),
		},
		{
			name:  "version_of_wrong_type_and_missing_request",
			stdin: `{"schema_version":1}`,
		},
		{
			name:  "parameters_of_wrong_type_and_missing_context",
			stdin: `{"schema_version":"v1","request":{"parameters":[]}}`,
		},
		{
			name: "targets_of_wrong_type_and_unsupported_action",
			stdin: editRequest(func(r *request) {
				r.action = `"hold-node"`
				r.targets = `{}`
			}),
		},
		{
			name: "parameters_of_wrong_type_and_no_targets",
			stdin: editRequest(func(r *request) {
				r.targets = `[]`
				r.parameters = `"x"`
			}),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := runPlugin(t, run(tc.stdin))

			wantReasonPrefix(t, r, decodingPrefix)
		})
	}
}

// TestOversizedStdin checks that stdin larger than 16 MiB is rejected for its
// size regardless of its content, because the size is checked first. The
// subtests do not run in parallel with each other so that only one request of
// this size is in memory at a time.
func TestOversizedStdin(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// stdin builds the request, which is too large to keep in a table.
		stdin func(t *testing.T) string
	}{
		{name: "canonical_one_byte_over", stdin: func(t *testing.T) string {
			return padTo(t, reqCanonical, maxRequestBytes+1)
		}},
		{name: "canonical_twice_the_limit", stdin: func(t *testing.T) string {
			return padTo(t, reqCanonical, 2*maxRequestBytes)
		}},
		// The size counts the fields the plugin ignores.
		{name: "large_parameter_value", stdin: func(t *testing.T) string {
			return editRequest(func(r *request) {
				r.parameters = `{"zz_ignored_key_1":"` + strings.Repeat("x", maxRequestBytes) + `"}`
			})
		}},
		// Each of the following has a second defect, which a later check
		// would report.
		{name: "not_json", stdin: func(t *testing.T) string {
			return strings.Repeat("x", maxRequestBytes+1)
		}},
		{name: "not_utf8", stdin: func(t *testing.T) string {
			return strings.Repeat("\xff", maxRequestBytes+1)
		}},
		{name: "unknown_version", stdin: func(t *testing.T) string {
			return padTo(t, editRequest(func(r *request) { r.version = `"v2"` }), maxRequestBytes+1)
		}},
		{name: "unsupported_action", stdin: func(t *testing.T) string {
			return padTo(t, editRequest(func(r *request) { r.action = `"hold-node"` }), maxRequestBytes+1)
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := runPlugin(t, run(tc.stdin(t)))

			wantReason(t, r, oversizedReason)
		})
	}
}

// TestStdinAtSizeLimitAccepted checks that stdin of exactly 16 MiB is within
// the limit, so the canonical envelope padded to that size is accepted.
func TestStdinAtSizeLimitAccepted(t *testing.T) {
	t.Parallel()
	baseline := runPlugin(t, run(reqCanonical))
	wantResponse(t, baseline)

	r := runPlugin(t, run(padTo(t, reqCanonical, maxRequestBytes)))

	wantSameStdout(t, r, baseline, "padding to 16 MiB")
}

// TestOversizedStdinNotReadToEOF checks that the plugin stops reading stdin
// once it exceeds the size limit. With an oversized request on a stdin that
// stays open, it answers without waiting for EOF; a plugin that waited would
// still be running at the run deadline, which fails the test.
func TestOversizedStdinNotReadToEOF(t *testing.T) {
	t.Parallel()
	inv := run(padTo(t, reqCanonical, maxRequestBytes+1))
	inv.holdStdin = true

	r := runPlugin(t, inv)

	wantReason(t, r, oversizedReason)
}

// TestRequestFixturesMatchSchema checks the request fixtures against the
// shared recovery plugin request schema (spec/schema), which describes what a
// caller may send. The canonical requests must satisfy it so that the tests
// above start from a request a real caller can send, and the wrong-type
// requests must violate it.
func TestRequestFixturesMatchSchema(t *testing.T) {
	t.Parallel()
	schema := loadSchemas(t).request
	conformant := []struct {
		name  string
		stdin string
	}{
		{name: "reqCanonical", stdin: reqCanonical},
		{name: "journey_populated", stdin: editRequest(func(r *request) { r.journey = fullJourney })},
		{name: "one_parameter", stdin: editRequest(func(r *request) { r.parameters = `{"zz_ignored_key_1":"x"}` })},
	}
	for _, tc := range conformant {
		t.Run("conformant_"+tc.name, func(t *testing.T) {
			var v any
			if err := json.Unmarshal([]byte(tc.stdin), &v); err != nil {
				t.Fatalf("fixture %s is not JSON: %v", tc.stdin, err)
			}
			if err := schema.Validate(v); err != nil {
				t.Errorf("fixture %s violates the request schema: %v", tc.stdin, err)
			}
		})
	}
	for _, tc := range wrongTypeRequests {
		t.Run("wrong_type_"+tc.name, func(t *testing.T) {
			var v any
			if err := json.Unmarshal([]byte(tc.stdin), &v); err != nil {
				t.Fatalf("fixture %s is not JSON: %v", tc.stdin, err)
			}
			if err := schema.Validate(v); err == nil {
				t.Errorf("fixture %s satisfies the request schema, want a violation", tc.stdin)
			}
		})
	}
	if got := canonicalRequest().String(); got != reqCanonical {
		t.Errorf("canonicalRequest() = %s, want reqCanonical %s", got, reqCanonical)
	}
}
