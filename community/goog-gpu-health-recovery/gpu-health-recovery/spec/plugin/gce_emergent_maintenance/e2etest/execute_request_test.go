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

// Request envelope validation tests for `execute`.
//
// The identifier corpus tests are in execute_identity_test.go.

package e2etest

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

const (
	// fullJourney is a fully populated JourneyContext.
	fullJourney = `{"journey_id":"j-123","attempt":2,"failures":[{"check_id":"emergent_maintenance_pending","entity":{"node":{}},"values":{"maintenance_status":"PENDING"},"messages":["emergent maintenance pending"]}],"diagnosis":[{"entity":{"node":{}},"verdicts":[{"id":"emergent_maintenance_pending"}]}],"actions_taken":[{"attempt":1,"action":"reboot-os","timestamp":"2026-11-05T02:00:00Z","boot_id":"b0"}],"journey_log_dir":"/var/log/gpu-health-recovery/journey_logs/j-123"}`
)

// TestExecuteUnsupportedSchemaVersion checks that a missing, null, or unknown
// schema_version is an error whose envelope itself carries schema_version
// "v1". The reason quotes the value the request carries.
func TestExecuteUnsupportedSchemaVersion(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// version is the raw JSON of schema_version; empty omits it.
		version string
		// quoted is the value as the reason quotes it; empty when the request
		// carries no value.
		quoted string
	}{
		{name: "omitted", version: ""},
		{name: "null", version: `null`},
		{name: "empty", version: `""`, quoted: `""`},
		{name: "v2", version: `"v2"`, quoted: `"v2"`},
		{name: "without_v_prefix", version: `"1"`, quoted: `"1"`},
		{name: "v1_dot_0", version: `"v1.0"`, quoted: `"v1.0"`},
		{name: "leading_space", version: `" v1"`, quoted: `" v1"`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := canonicalRequest()
			req.version = tc.version

			r := runExecute(t, execute(req.String()))

			if tc.quoted != "" {
				wantExecuteReason(t, r, "unsupported schema_version "+tc.quoted+`, want "v1"`)
			} else {
				wantReasonAround(t, r, "unsupported schema_version ", `, want "v1"`)
			}
			if r.env.SchemaVersion != "v1" {
				t.Errorf("error envelope schema_version = %q, want %q", r.env.SchemaVersion, "v1")
			}
		})
	}
}

// TestUnsupportedAction checks that context.action must be exactly
// "approve-emergent-maintenance".
func TestUnsupportedAction(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// action is the raw JSON of context.action; empty omits it.
		action string
		// quoted is the value as the reason quotes it; empty when the request
		// carries no value.
		quoted string
	}{
		{name: "omitted", action: ""},
		{name: "null", action: `null`},
		{name: "empty", action: `""`, quoted: `""`},
		{name: "other_action", action: `"reboot-os"`, quoted: `"reboot-os"`},
		{name: "hold_node", action: `"hold-node"`, quoted: `"hold-node"`},
		{name: "uppercase", action: `"APPROVE-EMERGENT-MAINTENANCE"`, quoted: `"APPROVE-EMERGENT-MAINTENANCE"`},
		{name: "leading_space", action: `" approve-emergent-maintenance"`, quoted: `" approve-emergent-maintenance"`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := canonicalRequest()
			req.action = tc.action

			r := runExecute(t, execute(req.String()))

			if tc.quoted != "" {
				wantExecuteReason(t, r, "unsupported action "+tc.quoted+`, want "approve-emergent-maintenance"`)
			} else {
				wantReasonAround(t, r, "unsupported action ", `, want "approve-emergent-maintenance"`)
			}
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
		{name: "no_kind", targets: `[{}]`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := canonicalRequest()
			req.targets = tc.targets

			r := runExecute(t, execute(req.String()))

			wantExecuteReason(t, r, "invalid targets: want exactly 1 NODE target")
		})
	}
}

// TestMissingOrEmptyNode checks that context.node and both of its identifiers
// are required. A missing or null node, and an omitted, null, or empty
// instance_name or zone, are errors; an empty instance_name is reported
// before an empty zone.
func TestMissingOrEmptyNode(t *testing.T) {
	t.Parallel()
	for _, tc := range noIdentityNodes {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := runExecute(t, execute(editRequest(func(r *request) { r.node = tc.node })))

			wantExecuteReason(t, r, tc.wantReason)
		})
	}
}

// TestParametersIgnored checks that the plugin reads no parameter. Whatever
// request.parameters holds, including a "source" of any value, stdout is the
// same byte for byte, and stderr names every key. The request without
// parameters shows that the unique key names are not in stderr for another
// reason.
func TestParametersIgnored(t *testing.T) {
	t.Parallel()
	baseline := runExecute(t, execute(reqNode))
	wantCommand(t, baseline, ctxCommand)
	wantStderrLacks(t, baseline, ignoredKey1, ignoredKey2)

	for _, tc := range ignoredParameters {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := runExecute(t, execute(editRequest(func(r *request) { r.parameters = tc.parameters })))

			if !bytes.Equal(r.stdout, baseline.stdout) {
				t.Errorf("stdout differs from the request with empty parameters\ngot:  %s\nwant: %s", r.stdout, baseline.stdout)
			}
			wantStderrContains(t, r, tc.keys...)
		})
	}
}

// TestExecuteMalformedStdin checks that stdin that is not exactly one
// decodable JSON document is a "decoding request" error. That includes stdin
// that is not valid UTF-8, wherever the invalid bytes are.
func TestExecuteMalformedStdin(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		stdin string
	}{
		{name: "empty", stdin: ""},
		{name: "whitespace_only", stdin: " \n\t "},
		{name: "truncated", stdin: reqNode[:len(reqNode)-10]},
		{name: "not_utf8", stdin: "\xff\xfe\xfd"},
		// Invalid bytes inside a JSON string, in a field the plugin reads and
		// in one it ignores.
		{name: "not_utf8_in_instance_name", stdin: strings.Replace(reqNode, "node-from-ctx", "node-\xff\xfe", 1)},
		{name: "not_utf8_in_unknown_field", stdin: strings.Replace(reqNode, `{"schema_version"`, "{\"note\":\"bad\xff\",\"schema_version\"", 1)},
		{name: "utf8_bom", stdin: "\xef\xbb\xbf" + reqNode},
		{name: "trailing_junk", stdin: reqNode + "x"},
		{name: "trailing_junk_after_newline", stdin: reqNode + "\nx"},
		{name: "second_envelope", stdin: reqNode + reqNode},
		{name: "second_envelope_on_next_line", stdin: reqNode + "\n" + reqNode + "\n"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := runExecute(t, execute(tc.stdin))

			wantReasonPrefix(t, r, "decoding request:")
		})
	}
}

// TestTrailingWhitespaceAccepted checks that an envelope surrounded only by
// whitespace is accepted.
func TestTrailingWhitespaceAccepted(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		stdin string
	}{
		{name: "newline", stdin: reqNode + "\n"},
		{name: "whitespace_and_newline", stdin: reqNode + " \t\r\n \n"},
		{name: "leading_whitespace", stdin: "\n  " + reqNode},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := runExecute(t, execute(tc.stdin))

			wantCommand(t, r, ctxCommand)
		})
	}
}

// TestJourneyIgnored checks that a journey, populated or null, does not
// change stdout by a single byte.
func TestJourneyIgnored(t *testing.T) {
	t.Parallel()
	baseline := runExecute(t, execute(reqNode))
	wantCommand(t, baseline, ctxCommand)

	tests := []struct {
		name    string
		journey string
	}{
		{name: "populated", journey: fullJourney},
		{name: "null", journey: `null`},
		{name: "empty_object", journey: `{}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := canonicalRequest()
			req.journey = tc.journey

			r := runExecute(t, execute(req.String()))

			if !bytes.Equal(r.stdout, baseline.stdout) {
				t.Errorf("stdout differs from the request without journey\ngot:  %s\nwant: %s", r.stdout, baseline.stdout)
			}
		})
	}
}

// TestBootIDIgnored checks that boot_id next to a full node changes nothing.
// (A node holding only boot_id has no identity and is tested in
// TestMissingOrEmptyNode.)
func TestBootIDIgnored(t *testing.T) {
	t.Parallel()

	r := runExecute(t, execute(editRequest(func(r *request) {
		r.node = `{"instance_name":"node-from-ctx","zone":"us-central1-a","boot_id":"b1"}`
	})))

	wantCommand(t, r, ctxCommand)
}

// TestUnknownFieldsIgnored checks that unknown keys at every level of the
// envelope, and uuid on the NODE target, are ignored.
func TestUnknownFieldsIgnored(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		stdin string
	}{
		{
			name:  "envelope_level",
			stdin: `{"schema_version":"v1","new_field":{"a":[1,2]},"request":{"context":{"action":"approve-emergent-maintenance","node":{"instance_name":"node-from-ctx","zone":"us-central1-a"},"targets":[{"kind":"NODE"}]},"parameters":{}}}`,
		},
		{
			name:  "request_level",
			stdin: `{"schema_version":"v1","request":{"new_field":123,"context":{"action":"approve-emergent-maintenance","node":{"instance_name":"node-from-ctx","zone":"us-central1-a"},"targets":[{"kind":"NODE"}]},"parameters":{}}}`,
		},
		{
			name:  "context_level",
			stdin: `{"schema_version":"v1","request":{"context":{"action":"approve-emergent-maintenance","new_field":"x","node":{"instance_name":"node-from-ctx","zone":"us-central1-a"},"targets":[{"kind":"NODE"}]},"parameters":{}}}`,
		},
		{
			name:  "node_level",
			stdin: `{"schema_version":"v1","request":{"context":{"action":"approve-emergent-maintenance","node":{"instance_name":"node-from-ctx","zone":"us-central1-a","project":"p","new_field":null},"targets":[{"kind":"NODE"}]},"parameters":{}}}`,
		},
		{
			name:  "target_level",
			stdin: `{"schema_version":"v1","request":{"context":{"action":"approve-emergent-maintenance","node":{"instance_name":"node-from-ctx","zone":"us-central1-a"},"targets":[{"kind":"NODE","new_field":true}]},"parameters":{}}}`,
		},
		{
			name:  "uuid_on_node_target",
			stdin: `{"schema_version":"v1","request":{"context":{"action":"approve-emergent-maintenance","node":{"instance_name":"node-from-ctx","zone":"us-central1-a"},"targets":[{"kind":"NODE","uuid":"GPU-1111"}]},"parameters":{}}}`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := runExecute(t, execute(tc.stdin))

			wantCommand(t, r, ctxCommand)
		})
	}
}

// wrongTypeRequests holds envelopes in which the document itself, or one
// field the plugin reads, has the wrong JSON type.
var wrongTypeRequests = []struct {
	name string
	edit func(*request)
	// stdin replaces the edited canonical request when edit is nil.
	stdin string
}{
	{name: "document_array", stdin: `[]`},
	{name: "document_string", stdin: `"x"`},
	{name: "document_number", stdin: `1`},
	{name: "document_null", stdin: `null`},
	{name: "schema_version_number", edit: func(r *request) { r.version = `1` }},
	{name: "request_array", stdin: `{"schema_version":"v1","request":[]}`},
	{name: "request_string", stdin: `{"schema_version":"v1","request":"x"}`},
	{name: "context_string", stdin: `{"schema_version":"v1","request":{"context":"x","parameters":{}}}`},
	{name: "action_number", edit: func(r *request) { r.action = `1` }},
	{name: "node_string", edit: func(r *request) { r.node = `"x"` }},
	{name: "instance_name_number", edit: func(r *request) { r.node = `{"instance_name":1,"zone":"us-central1-a"}` }},
	{name: "zone_number", edit: func(r *request) { r.node = `{"instance_name":"node-from-ctx","zone":1}` }},
	{name: "targets_object", edit: func(r *request) { r.targets = `{}` }},
	{name: "targets_string", edit: func(r *request) { r.targets = `"NODE"` }},
	{name: "target_string", edit: func(r *request) { r.targets = `["NODE"]` }},
	{name: "kind_number", edit: func(r *request) { r.targets = `[{"kind":1}]` }},
	{name: "parameters_array", edit: func(r *request) { r.parameters = `[]` }},
	{name: "parameters_string", edit: func(r *request) { r.parameters = `"x"` }},
}

// wrongTypeStdin returns the stdin of the wrongTypeRequests entry i.
func wrongTypeStdin(i int) string {
	tc := wrongTypeRequests[i]
	if tc.edit == nil {
		return tc.stdin
	}
	req := canonicalRequest()
	tc.edit(&req)
	return req.String()
}

// TestWrongJSONType checks that a document that is not a JSON object, or a
// field the plugin reads that has the wrong JSON type, is a "decoding
// request" error.
func TestWrongJSONType(t *testing.T) {
	t.Parallel()
	for i, tc := range wrongTypeRequests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := runExecute(t, execute(wrongTypeStdin(i)))

			wantReasonPrefix(t, r, "decoding request:")
		})
	}
}

// ignoredTypeRequests holds requests in which a field the plugin ignores has
// a JSON type that the shared request schema does not allow.
var ignoredTypeRequests = []struct {
	name string
	edit func(*request)
	// keys are the parameters keys the request holds.
	keys []string
}{
	{name: "boot_id_number", edit: func(r *request) {
		r.node = `{"instance_name":"node-from-ctx","zone":"us-central1-a","boot_id":5}`
	}},
	{name: "journey_string", edit: func(r *request) { r.journey = `"x"` }},
	{name: "journey_array", edit: func(r *request) { r.journey = `[]` }},
	{name: "uuid_number", edit: func(r *request) { r.targets = `[{"kind":"NODE","uuid":5}]` }},
	{name: "parameter_number", edit: func(r *request) { r.parameters = `{"zz_ignored_key_1":1}` }, keys: []string{ignoredKey1}},
	{name: "parameter_null", edit: func(r *request) { r.parameters = `{"zz_ignored_key_1":null}` }, keys: []string{ignoredKey1}},
	{name: "parameter_object", edit: func(r *request) { r.parameters = `{"zz_ignored_key_1":{"a":[]}}` }, keys: []string{ignoredKey1}},
}

// TestIgnoredFieldsNotTypeChecked checks that the plugin does not type-check
// a field it ignores, so any JSON value there leaves stdout the same byte for
// byte. A parameters key is still named in stderr, whatever its value.
func TestIgnoredFieldsNotTypeChecked(t *testing.T) {
	t.Parallel()
	baseline := runExecute(t, execute(reqNode))
	wantCommand(t, baseline, ctxCommand)
	wantStderrLacks(t, baseline, ignoredKey1)

	for _, tc := range ignoredTypeRequests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := runExecute(t, execute(editRequest(tc.edit)))

			if !bytes.Equal(r.stdout, baseline.stdout) {
				t.Errorf("stdout differs from the canonical request\ngot:  %s\nwant: %s", r.stdout, baseline.stdout)
			}
			wantStderrContains(t, r, tc.keys...)
		})
	}
}

// TestWhitespaceInNode checks that values in context.node are not trimmed,
// and empty means the exact empty string. So a padded value is invalid, and a
// whitespace-only value is not reported as empty: it fails format validation.
func TestWhitespaceInNode(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		node string
		// wantReason is the exact reason; empty checks wantPrefix instead.
		wantReason string
		wantPrefix string
	}{
		{name: "a_padded_values", node: `{"instance_name":" node-from-ctx\n","zone":"\tus-central1-a "}`, wantPrefix: "invalid context.node."},
		{name: "b_name_whitespace_zone_valid", node: `{"instance_name":"   ","zone":"us-central1-a"}`, wantPrefix: "invalid context.node.instance_name"},
		{name: "c_name_valid_zone_whitespace", node: `{"instance_name":"node-from-ctx","zone":" \t"}`, wantPrefix: "invalid context.node.zone"},
		{name: "d_name_whitespace_zone_empty", node: `{"instance_name":" \t","zone":""}`, wantReason: emptyZoneReason},
		{name: "e_both_whitespace", node: `{"instance_name":"  ","zone":"\n"}`, wantPrefix: "invalid context.node."},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := runExecute(t, execute(editRequest(func(r *request) { r.node = tc.node })))

			if tc.wantReason != "" {
				wantExecuteReason(t, r, tc.wantReason)
			} else {
				wantReasonPrefix(t, r, tc.wantPrefix)
			}
		})
	}
}

// TestValidationOrder checks that with two defects, the reason names the one
// checked first. An unknown schema_version is reported whatever request
// contains, including a value of the wrong JSON type. A schema_version of the
// wrong JSON type is a decoding error whatever request contains.
func TestValidationOrder(t *testing.T) {
	t.Parallel()
	const unsupportedVersion = `unsupported schema_version "v2", want "v1"`
	tests := []struct {
		name  string
		stdin string
		// wantReason is the exact reason; empty checks wantPrefix instead.
		wantReason string
		wantPrefix string
	}{
		{
			name: "a_unknown_version_and_unsupported_action",
			stdin: editRequest(func(r *request) {
				r.version = `"v2"`
				r.action = `"hold-node"`
			}),
			wantReason: unsupportedVersion,
		},
		{
			name:       "b_unknown_version_and_request_of_wrong_type",
			stdin:      `{"schema_version":"v2","request":"x"}`,
			wantReason: unsupportedVersion,
		},
		{
			name: "c_unknown_version_and_action_of_wrong_type",
			stdin: editRequest(func(r *request) {
				r.version = `"v2"`
				r.action = `1`
			}),
			wantReason: unsupportedVersion,
		},
		{
			name: "d_version_of_wrong_type_and_unsupported_action",
			stdin: editRequest(func(r *request) {
				r.version = `1`
				r.action = `"hold-node"`
			}),
			wantPrefix: "decoding request:",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := runExecute(t, execute(tc.stdin))

			if tc.wantReason != "" {
				wantExecuteReason(t, r, tc.wantReason)
			} else {
				wantReasonPrefix(t, r, tc.wantPrefix)
			}
		})
	}
}

// TestMissingRequestOrContext checks that a missing or null request, or
// request.context, is reported as such before any check of what it would
// contain. An empty context is present, so one of the checks of its contents
// reports it: the action check, the targets check, or the context.node check,
// whose order is unspecified.
func TestMissingRequestOrContext(t *testing.T) {
	t.Parallel()
	const (
		missingRequest = "invalid request: request is missing"
		missingContext = "invalid request: context is missing"
	)
	tests := []struct {
		name       string
		stdin      string
		wantReason string
	}{
		{name: "request_omitted", stdin: `{"schema_version":"v1"}`, wantReason: missingRequest},
		{name: "request_null", stdin: `{"schema_version":"v1","request":null}`, wantReason: missingRequest},
		{name: "request_empty", stdin: `{"schema_version":"v1","request":{}}`, wantReason: missingContext},
		{name: "context_null", stdin: `{"schema_version":"v1","request":{"context":null}}`, wantReason: missingContext},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := runExecute(t, execute(tc.stdin))

			wantExecuteReason(t, r, tc.wantReason)
		})
	}

	t.Run("context_empty", func(t *testing.T) {
		t.Parallel()

		r := runExecute(t, execute(`{"schema_version":"v1","request":{"context":{}}}`))

		reason := wantExecuteError(t, r)
		if !strings.HasPrefix(reason, "unsupported action ") && reason != "invalid targets: want exactly 1 NODE target" && reason != emptyNameReason {
			t.Errorf("reason = %q, want the unsupported action error, the invalid targets error or the empty instance_name error", reason)
		}
	})
}

// TestExecuteRequestFixturesMatchSchema checks the request fixtures against
// the shared recovery plugin request schema (spec/schema), which describes
// what a caller may send. It keeps the request tests above honest about which
// of their fixtures the schema allows:
//
//   - conformant fixtures satisfy the schema;
//   - lenient fixtures do not: the schema does not allow them, but the plugin
//     handles them leniently (missing or null parameters, a null or empty
//     journey, and an ignored field of an unexpected JSON type);
//   - no-identity and wrong-type fixtures do not either: the schema requires
//     context.node with a non-empty instance_name and zone.
//
// If the shared schema changes so that a lenient fixture becomes valid, move
// it to the conformant list.
func TestExecuteRequestFixturesMatchSchema(t *testing.T) {
	t.Parallel()
	schema := loadSchemas(t).recoveryRequest
	decode := func(t *testing.T, doc string) any {
		t.Helper()
		var v any
		if err := json.Unmarshal([]byte(doc), &v); err != nil {
			t.Fatalf("fixture %s is not JSON: %v", doc, err)
		}
		return v
	}
	conformant := map[string]string{
		"canonical_node":   reqNode,
		"canonicalRequest": canonicalRequest().String(),
		"journey":          editRequest(func(r *request) { r.journey = fullJourney }),
	}
	lenient := map[string]string{
		"journey_null":  editRequest(func(r *request) { r.journey = `null` }),
		"journey_empty": editRequest(func(r *request) { r.journey = `{}` }),
	}
	// lenientParameters names the ignoredParameters variants that the schema
	// does not allow: it requires parameters to be an object.
	lenientParameters := map[string]bool{"omitted": true, "null": true}
	for _, params := range ignoredParameters {
		stdin := editRequest(func(r *request) { r.parameters = params.parameters })
		if lenientParameters[params.name] {
			lenient["params_"+params.name] = stdin
		} else {
			conformant["params_"+params.name] = stdin
		}
	}
	for _, node := range noIdentityNodes {
		lenient["no_identity_"+node.name] = editRequest(func(r *request) { r.node = node.node })
	}
	lenient["reqNoNode"] = reqNoNode
	lenient["reqNameOnly"] = reqNameOnly
	for _, tc := range ignoredTypeRequests {
		lenient["ignored_type_"+tc.name] = editRequest(tc.edit)
	}
	for name, stdin := range conformant {
		t.Run("conformant/"+name, func(t *testing.T) {
			if err := schema.Validate(decode(t, stdin)); err != nil {
				t.Errorf("fixture %s violates the request schema: %v", stdin, err)
			}
		})
	}
	for name, stdin := range lenient {
		t.Run("lenient/"+name, func(t *testing.T) {
			if err := schema.Validate(decode(t, stdin)); err == nil {
				t.Errorf("fixture %s satisfies the request schema, want a violation (move it to the conformant fixtures)", stdin)
			}
		})
	}
	if got := canonicalRequest().String(); got != reqNode {
		t.Errorf("canonicalRequest() = %s, want reqNode %s", got, reqNode)
	}
	for i, tc := range wrongTypeRequests {
		t.Run("wrong_type_"+tc.name, func(t *testing.T) {
			stdin := wrongTypeStdin(i)
			if err := schema.Validate(decode(t, stdin)); err == nil {
				t.Errorf("fixture %s satisfies the request schema, want a violation", stdin)
			}
		})
	}
}
