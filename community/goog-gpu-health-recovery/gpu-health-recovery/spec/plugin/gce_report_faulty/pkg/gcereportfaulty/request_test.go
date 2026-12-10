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
	"strings"
	"testing"
)

func TestDecodeRequest_EnvelopeErrors(t *testing.T) {
	const decoding = "decoding request: "
	tests := []struct {
		name  string
		input string
		// want is the whole reason, or its fixed prefix when it ends in
		// ": ".
		want string
	}{
		{name: "empty_stdin", input: "", want: decoding},
		{name: "not_json", input: "{", want: decoding},
		{name: "array", input: `[]`, want: decoding},
		{name: "string", input: `"request"`, want: decoding},
		{name: "null", input: ` null `, want: decoding},
		{name: "two_objects", input: canonicalRequest + canonicalRequest, want: decoding},
		{name: "trailing_text", input: canonicalRequest + " x", want: decoding},
		{name: "schema_version_number", input: `{"schema_version":1,"request":{}}`, want: decoding},
		{name: "schema_version_object", input: `{"schema_version":{},"request":{}}`, want: decoding},

		{name: "schema_version_missing", input: `{"request":{}}`, want: `unsupported schema_version "", want "v1"`},
		{name: "schema_version_null", input: `{"schema_version":null,"request":{}}`, want: `unsupported schema_version "", want "v1"`},
		{name: "schema_version_empty", input: `{"schema_version":"","request":{}}`, want: `unsupported schema_version "", want "v1"`},
		{name: "schema_version_v2", input: `{"schema_version":"v2","request":{}}`, want: `unsupported schema_version "v2", want "v1"`},
		{name: "schema_version_v1.0", input: `{"schema_version":"v1.0","request":{}}`, want: `unsupported schema_version "v1.0", want "v1"`},
		{name: "schema_version_1", input: `{"schema_version":"1","request":{}}`, want: `unsupported schema_version "1", want "v1"`},
		// The body of an unsupported version is never decoded.
		{name: "schema_version_v2_with_unreadable_request", input: `{"schema_version":"v2","request":7}`, want: `unsupported schema_version "v2", want "v1"`},

		{name: "request_missing", input: `{"schema_version":"v1"}`, want: "missing request"},
		{name: "request_null", input: `{"schema_version":"v1","request":null}`, want: "missing request"},

		{name: "request_not_an_object", input: `{"schema_version":"v1","request":7}`, want: decoding},
		{name: "action_not_a_string", input: `{"schema_version":"v1","request":{"context":{"action":7}}}`, want: decoding},
		{name: "failures_not_an_array", input: `{"schema_version":"v1","request":{"journey":{"failures":{}}}}`, want: decoding},
		{name: "entity_not_an_object", input: `{"schema_version":"v1","request":{"journey":{"failures":[{"entity":"node"}]}}}`, want: decoding},
		{name: "entity_node_not_an_object", input: `{"schema_version":"v1","request":{"journey":{"failures":[{"entity":{"node":true}}]}}}`, want: decoding},
		{name: "messages_not_strings", input: `{"schema_version":"v1","request":{"journey":{"failures":[{"messages":[1]}]}}}`, want: decoding},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := decodeRequest([]byte(tc.input))

			if err == nil {
				t.Fatalf("decodeRequest(%q) succeeded, want error %q", tc.input, tc.want)
			}
			got := err.Error()
			if strings.HasSuffix(tc.want, ": ") {
				if !strings.HasPrefix(got, tc.want) || got == tc.want {
					t.Errorf("decodeRequest(%q) error = %q, want prefix %q and a cause", tc.input, got, tc.want)
				}
			} else if got != tc.want {
				t.Errorf("decodeRequest(%q) error = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestDecodeRequest_LogOnlyFieldsOfAnyType(t *testing.T) {
	input := edited(t, func(e object) {
		journeyOf(e)["journey_id"] = 7
		journeyOf(e)["attempt"] = "two"
		journeyOf(e)["diagnosis"] = []any{object{"verdicts": []any{object{"id": 9, "category": "PERFORMANCE"}}}}
		requestOf(e)["parameters"] = []any{"not", "an", "object"}
	})

	if err := requestError(input); err != nil {
		t.Errorf("requestError(%s) = %v, want nil", input, err)
	}
}

func TestValidateRequest_Errors(t *testing.T) {
	longName := "a" + strings.Repeat("b", 63) // 64 characters
	tests := []struct {
		name string
		edit func(e object)
		want string
	}{
		{name: "action_other", edit: func(e object) { contextOf(e)["action"] = "reboot-os" }, want: `unsupported action "reboot-os", want "report-faulty-host"`},
		{name: "action_missing", edit: func(e object) { delete(contextOf(e), "action") }, want: `unsupported action "", want "report-faulty-host"`},
		{name: "action_null", edit: func(e object) { contextOf(e)["action"] = nil }, want: `unsupported action "", want "report-faulty-host"`},
		{name: "context_missing", edit: func(e object) { delete(requestOf(e), "context") }, want: `unsupported action "", want "report-faulty-host"`},
		{name: "context_null", edit: func(e object) { requestOf(e)["context"] = nil }, want: `unsupported action "", want "report-faulty-host"`},

		{name: "targets_missing", edit: func(e object) { delete(contextOf(e), "targets") }, want: "invalid targets: want exactly 1 NODE target"},
		{name: "targets_null", edit: func(e object) { contextOf(e)["targets"] = nil }, want: "invalid targets: want exactly 1 NODE target"},
		{name: "targets_empty", edit: func(e object) { contextOf(e)["targets"] = []any{} }, want: "invalid targets: want exactly 1 NODE target"},
		{name: "targets_gpu", edit: func(e object) { contextOf(e)["targets"] = []any{object{"kind": "GPU", "uuid": "GPU-1"}} }, want: "invalid targets: want exactly 1 NODE target"},
		{name: "targets_two_nodes", edit: func(e object) { contextOf(e)["targets"] = []any{object{"kind": "NODE"}, object{"kind": "NODE"}} }, want: "invalid targets: want exactly 1 NODE target"},
		{name: "targets_node_and_gpu", edit: func(e object) { contextOf(e)["targets"] = []any{object{"kind": "NODE"}, object{"kind": "GPU"}} }, want: "invalid targets: want exactly 1 NODE target"},
		{name: "targets_kind_lower_case", edit: func(e object) { contextOf(e)["targets"] = []any{object{"kind": "node"}} }, want: "invalid targets: want exactly 1 NODE target"},
		{name: "targets_without_kind", edit: func(e object) { contextOf(e)["targets"] = []any{object{}} }, want: "invalid targets: want exactly 1 NODE target"},

		{name: "node_missing", edit: func(e object) { delete(contextOf(e), "node") }, want: "invalid context.node: instance_name is empty"},
		{name: "node_null", edit: func(e object) { contextOf(e)["node"] = nil }, want: "invalid context.node: instance_name is empty"},
		{name: "instance_name_missing", edit: func(e object) { delete(nodeOf(e), "instance_name") }, want: "invalid context.node: instance_name is empty"},
		{name: "instance_name_null", edit: func(e object) { nodeOf(e)["instance_name"] = nil }, want: "invalid context.node: instance_name is empty"},
		{name: "instance_name_empty", edit: func(e object) { nodeOf(e)["instance_name"] = "" }, want: "invalid context.node: instance_name is empty"},
		{name: "zone_missing", edit: func(e object) { delete(nodeOf(e), "zone") }, want: "invalid context.node: zone is empty"},
		{name: "zone_null", edit: func(e object) { nodeOf(e)["zone"] = nil }, want: "invalid context.node: zone is empty"},
		{name: "zone_empty", edit: func(e object) { nodeOf(e)["zone"] = "" }, want: "invalid context.node: zone is empty"},

		{name: "instance_name_upper_case", edit: func(e object) { nodeOf(e)["instance_name"] = "BAD_NAME" }, want: `invalid context.node.instance_name "BAD_NAME"`},
		{name: "instance_name_leading_digit", edit: func(e object) { nodeOf(e)["instance_name"] = "1node" }, want: `invalid context.node.instance_name "1node"`},
		{name: "instance_name_trailing_hyphen", edit: func(e object) { nodeOf(e)["instance_name"] = "node-" }, want: `invalid context.node.instance_name "node-"`},
		{name: "instance_name_64_characters", edit: func(e object) { nodeOf(e)["instance_name"] = longName }, want: `invalid context.node.instance_name "` + longName + `"`},
		{name: "instance_name_leading_space", edit: func(e object) { nodeOf(e)["instance_name"] = " node" }, want: `invalid context.node.instance_name " node"`},
		{name: "instance_name_trailing_newline", edit: func(e object) { nodeOf(e)["instance_name"] = "node\n" }, want: `invalid context.node.instance_name "node\n"`},
		{name: "instance_name_shell_injection", edit: func(e object) { nodeOf(e)["instance_name"] = "node;reboot" }, want: `invalid context.node.instance_name "node;reboot"`},
		{name: "instance_name_extra_flag", edit: func(e object) { nodeOf(e)["instance_name"] = "node --project=p" }, want: `invalid context.node.instance_name "node --project=p"`},
		{name: "zone_incomplete_path", edit: func(e object) { nodeOf(e)["zone"] = "projects/invalid" }, want: `invalid context.node.zone "projects/invalid"`},
		{name: "zone_path_without_project", edit: func(e object) { nodeOf(e)["zone"] = "projects//zones/us-central1-a" }, want: `invalid context.node.zone "projects//zones/us-central1-a"`},
		{name: "zone_path_without_zone", edit: func(e object) { nodeOf(e)["zone"] = "projects/p/zones/" }, want: `invalid context.node.zone "projects/p/zones/"`},
		{name: "zone_path_without_projects", edit: func(e object) { nodeOf(e)["zone"] = "zones/us-central1-a" }, want: `invalid context.node.zone "zones/us-central1-a"`},
		{name: "zone_domain_scoped_project", edit: func(e object) { nodeOf(e)["zone"] = "projects/example.com:p/zones/us-central1-a" }, want: `invalid context.node.zone "projects/example.com:p/zones/us-central1-a"`},
		{name: "zone_url", edit: func(e object) {
			nodeOf(e)["zone"] = "https://www.googleapis.com/compute/v1/projects/p/zones/us-central1-a"
		}, want: `invalid context.node.zone "https://www.googleapis.com/compute/v1/projects/p/zones/us-central1-a"`},
		{name: "zone_trailing_space", edit: func(e object) { nodeOf(e)["zone"] = "us-central1-a " }, want: `invalid context.node.zone "us-central1-a "`},
		{name: "zone_upper_case", edit: func(e object) { nodeOf(e)["zone"] = "US-CENTRAL1-A" }, want: `invalid context.node.zone "US-CENTRAL1-A"`},

		{name: "journey_missing", edit: func(e object) { delete(requestOf(e), "journey") }, want: "missing journey: the action must set requireJourneyContext: true"},
		{name: "journey_null", edit: func(e object) { requestOf(e)["journey"] = nil }, want: "missing journey: the action must set requireJourneyContext: true"},

		{name: "failures_missing", edit: func(e object) { delete(journeyOf(e), "failures") }, want: "journey.failures is empty: nothing to report"},
		{name: "failures_null", edit: func(e object) { journeyOf(e)["failures"] = nil }, want: "journey.failures is empty: nothing to report"},
		{name: "failures_empty", edit: func(e object) { journeyOf(e)["failures"] = []any{} }, want: "journey.failures is empty: nothing to report"},

		{name: "check_id_missing", edit: func(e object) { delete(failureOf(e, 0), "check_id") }, want: "journey.failures[0]: check_id is empty"},
		{name: "check_id_null", edit: func(e object) { failureOf(e, 0)["check_id"] = nil }, want: "journey.failures[0]: check_id is empty"},
		{name: "check_id_empty_in_second_failure", edit: func(e object) { failureOf(e, 1)["check_id"] = "" }, want: "journey.failures[1]: check_id is empty"},
		{name: "entity_missing", edit: func(e object) { delete(failureOf(e, 0), "entity") }, want: "journey.failures[0]: entity must set exactly one of node and gpu"},
		{name: "entity_null", edit: func(e object) { failureOf(e, 0)["entity"] = nil }, want: "journey.failures[0]: entity must set exactly one of node and gpu"},
		{name: "entity_empty", edit: func(e object) { failureOf(e, 0)["entity"] = object{} }, want: "journey.failures[0]: entity must set exactly one of node and gpu"},
		{name: "entity_node_null", edit: func(e object) { failureOf(e, 0)["entity"] = object{"node": nil} }, want: "journey.failures[0]: entity must set exactly one of node and gpu"},
		{name: "entity_only_unknown_fields", edit: func(e object) { failureOf(e, 0)["entity"] = object{"nic": object{}} }, want: "journey.failures[0]: entity must set exactly one of node and gpu"},
		{name: "entity_node_and_gpu", edit: func(e object) {
			failureOf(e, 1)["entity"] = object{"node": object{}, "gpu": object{"uuid": "GPU-1"}}
		}, want: "journey.failures[1]: entity must set exactly one of node and gpu"},
		{name: "gpu_uuid_missing", edit: func(e object) { failureOf(e, 1)["entity"] = object{"gpu": object{}} }, want: "journey.failures[1]: entity.gpu.uuid is empty"},
		{name: "gpu_uuid_null", edit: func(e object) { failureOf(e, 1)["entity"] = object{"gpu": object{"uuid": nil}} }, want: "journey.failures[1]: entity.gpu.uuid is empty"},
		{name: "gpu_uuid_empty", edit: func(e object) { failureOf(e, 1)["entity"] = object{"gpu": object{"uuid": ""}} }, want: "journey.failures[1]: entity.gpu.uuid is empty"},

		{name: "action_taken_action_missing", edit: func(e object) { delete(actionOf(e, 0), "action") }, want: "journey.actions_taken[0]: action is empty"},
		{name: "action_taken_action_empty", edit: func(e object) { actionOf(e, 0)["action"] = "" }, want: "journey.actions_taken[0]: action is empty"},
		{name: "action_taken_timestamp_missing", edit: func(e object) { delete(actionOf(e, 0), "timestamp") }, want: "journey.actions_taken[0]: timestamp is empty"},
		{name: "action_taken_timestamp_null", edit: func(e object) { actionOf(e, 0)["timestamp"] = nil }, want: "journey.actions_taken[0]: timestamp is empty"},
		{name: "action_taken_second_entry", edit: func(e object) {
			j := journeyOf(e)
			j["actions_taken"] = append(j["actions_taken"].([]any), object{"action": "hold-node"})
		}, want: "journey.actions_taken[1]: timestamp is empty"},

		{name: "journey_log_dir_relative", edit: func(e object) { journeyOf(e)["journey_log_dir"] = "journey_logs/id" }, want: `journey.journey_log_dir "journey_logs/id" is not an absolute path`},
		{name: "journey_log_dir_dot", edit: func(e object) { journeyOf(e)["journey_log_dir"] = "." }, want: `journey.journey_log_dir "." is not an absolute path`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			input := edited(t, tc.edit)

			err := requestError(input)

			if err == nil || err.Error() != tc.want {
				t.Errorf("requestError(%s) = %v, want %q", input, err, tc.want)
			}
		})
	}
}

// TestValidateRequest_Order starts from a request that fails every check and
// repairs it one check at a time, so each step shows which of the remaining
// failures is reported first.
func TestValidateRequest_Order(t *testing.T) {
	journey := object{
		"failures":        []any{},
		"actions_taken":   []any{object{"action": "", "timestamp": ""}},
		"journey_log_dir": "journey_logs/id",
	}
	envelope := object{
		"schema_version": "v2",
		"request": object{
			"context": object{
				"action":  "reboot-os",
				"targets": []any{},
				"node":    object{"instance_name": "", "zone": ""},
			},
		},
	}
	brokenFailure := object{"check_id": "", "entity": object{}}
	steps := []struct {
		want   string
		repair func()
	}{
		{`unsupported schema_version "v2", want "v1"`, func() { envelope["schema_version"] = "v1" }},
		{`unsupported action "reboot-os", want "report-faulty-host"`, func() { contextOf(envelope)["action"] = "report-faulty-host" }},
		{"invalid targets: want exactly 1 NODE target", func() { contextOf(envelope)["targets"] = []any{object{"kind": "NODE"}} }},
		{"invalid context.node: instance_name is empty", func() { nodeOf(envelope)["instance_name"] = "BAD_NAME" }},
		// An empty zone is reported before an invalid instance name.
		{"invalid context.node: zone is empty", func() { nodeOf(envelope)["zone"] = "projects/invalid" }},
		{`invalid context.node.instance_name "BAD_NAME"`, func() { nodeOf(envelope)["instance_name"] = "a4x-node-01" }},
		{`invalid context.node.zone "projects/invalid"`, func() { nodeOf(envelope)["zone"] = "us-central1-a" }},
		{"missing journey: the action must set requireJourneyContext: true", func() { requestOf(envelope)["journey"] = journey }},
		{"journey.failures is empty: nothing to report", func() {
			journey["failures"] = []any{object{"check_id": "ok", "entity": object{"node": object{}}}, brokenFailure}
		}},
		{"journey.failures[1]: check_id is empty", func() { brokenFailure["check_id"] = "gpu_check" }},
		{"journey.failures[1]: entity must set exactly one of node and gpu", func() { brokenFailure["entity"] = object{"gpu": object{}} }},
		{"journey.failures[1]: entity.gpu.uuid is empty", func() { brokenFailure["entity"] = object{"gpu": object{"uuid": "GPU-1"}} }},
		{"journey.actions_taken[0]: action is empty", func() { actionOf(envelope, 0)["action"] = "hold-node" }},
		{"journey.actions_taken[0]: timestamp is empty", func() { actionOf(envelope, 0)["timestamp"] = "2026-10-22T01:15:12Z" }},
		{`journey.journey_log_dir "journey_logs/id" is not an absolute path`, func() { journey["journey_log_dir"] = "/abs/journey_logs/id" }},
	}

	for i, step := range steps {
		input := encode(t, envelope)
		err := requestError(input)
		if err == nil || err.Error() != step.want {
			t.Fatalf("step %d: requestError(%s) = %v, want %q", i, input, err, step.want)
		}
		step.repair()
	}

	input := encode(t, envelope)
	if err := requestError(input); err != nil {
		t.Errorf("after all repairs: requestError(%s) = %v, want nil", input, err)
	}
}

func TestValidateRequest_Accepts(t *testing.T) {
	tests := []struct {
		name string
		edit func(e object)
	}{
		{name: "canonical", edit: func(e object) {}},
		{name: "instance_name_one_character", edit: func(e object) { nodeOf(e)["instance_name"] = "a" }},
		{name: "instance_name_63_characters", edit: func(e object) { nodeOf(e)["instance_name"] = "a" + strings.Repeat("b", 62) }},
		{name: "zone_path_with_project_id", edit: func(e object) { nodeOf(e)["zone"] = "projects/my-project/zones/us-central1-a" }},
		{name: "zone_path_with_project_number", edit: func(e object) { nodeOf(e)["zone"] = "projects/123456789/zones/us-central1-a" }},
		{name: "node_boot_id", edit: func(e object) { nodeOf(e)["boot_id"] = "8f3b1a2c-1111-4000-8000-000000000001" }},
		{name: "target_with_unknown_fields", edit: func(e object) { contextOf(e)["targets"] = []any{object{"kind": "NODE", "uuid": "x", "new": 1}} }},
		{name: "journey_id_and_attempt_missing", edit: func(e object) {
			delete(journeyOf(e), "journey_id")
			delete(journeyOf(e), "attempt")
		}},
		{name: "diagnosis_missing", edit: func(e object) { delete(journeyOf(e), "diagnosis") }},
		{name: "diagnosis_null", edit: func(e object) { journeyOf(e)["diagnosis"] = nil }},
		{name: "verdicts_without_id", edit: func(e object) {
			journeyOf(e)["diagnosis"] = []any{object{"verdicts": []any{object{"category": "PERFORMANCE"}, object{"id": ""}, object{}}}}
		}},
		{name: "actions_taken_missing", edit: func(e object) { delete(journeyOf(e), "actions_taken") }},
		{name: "actions_taken_empty", edit: func(e object) { journeyOf(e)["actions_taken"] = []any{} }},
		{name: "journey_log_dir_missing", edit: func(e object) { delete(journeyOf(e), "journey_log_dir") }},
		{name: "journey_log_dir_empty", edit: func(e object) { journeyOf(e)["journey_log_dir"] = "" }},
		{name: "messages_missing", edit: func(e object) { delete(failureOf(e, 0), "messages") }},
		{name: "messages_null", edit: func(e object) { failureOf(e, 0)["messages"] = nil }},
		{name: "entity_with_unknown_fields", edit: func(e object) {
			failureOf(e, 1)["entity"] = object{"gpu": object{"uuid": "GPU-1", "bus_id": "0008:06:00", "index": 3}, "rack": "r1"}
		}},
		{name: "entity_node_with_fields", edit: func(e object) { failureOf(e, 0)["entity"] = object{"node": object{"hostname": "h"}} }},
		{name: "entity_gpu_with_null_node", edit: func(e object) {
			failureOf(e, 1)["entity"] = object{"node": nil, "gpu": object{"uuid": "GPU-1"}}
		}},
		{name: "parameters_missing", edit: func(e object) { delete(requestOf(e), "parameters") }},
		{name: "parameters_with_keys", edit: func(e object) { requestOf(e)["parameters"] = object{"disruption_schedule": "FUTURE"} }},
		{name: "unknown_fields_everywhere", edit: func(e object) {
			e["new"] = 1
			requestOf(e)["new"] = object{}
			contextOf(e)["new"] = []any{}
			nodeOf(e)["new"] = "x"
			journeyOf(e)["new"] = true
			failureOf(e, 0)["new"] = nil
			actionOf(e, 0)["new"] = 1.5
		}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			input := edited(t, tc.edit)

			if err := requestError(input); err != nil {
				t.Errorf("requestError(%s) = %v, want nil", input, err)
			}
		})
	}
}

func TestEntity_KeepsTheValueAsReceived(t *testing.T) {
	tests := []struct {
		name    string
		entity  string
		wantRaw string
	}{
		{name: "node", entity: `{ "node" : { } }`, wantRaw: `{"node":{}}`},
		{name: "gpu", entity: "{\n\t\"gpu\": {\"uuid\": \"GPU-3333\"}\r\n}", wantRaw: `{"gpu":{"uuid":"GPU-3333"}}`},
		{
			name:    "unknown_fields_in_received_order",
			entity:  `{"zeta": 1, "gpu": {"index": 3, "uuid": "GPU-1", "bus_id": "0008:06:00"}, "alpha": [1, 2]}`,
			wantRaw: `{"zeta":1,"gpu":{"index":3,"uuid":"GPU-1","bus_id":"0008:06:00"},"alpha":[1,2]}`,
		},
		{
			name:    "number_spelling",
			entity:  `{"node": {"a": 1.0, "b": 1e2, "c": -0, "d": 12345678901234567890, "e": 1.50E+3}}`,
			wantRaw: `{"node":{"a":1.0,"b":1e2,"c":-0,"d":12345678901234567890,"e":1.50E+3}}`,
		},
		{
			name:    "whitespace_and_escapes_inside_strings",
			entity:  `{"node": {"note": "a  b\t\u00e9\/"}}`,
			wantRaw: `{"node":{"note":"a  b\t\u00e9\/"}}`,
		},
		{name: "null_node_next_to_gpu", entity: `{"node": null, "gpu": {"uuid": "GPU-1"}}`, wantRaw: `{"node":null,"gpu":{"uuid":"GPU-1"}}`},
		{name: "node_with_uppercase_gpu_object", entity: `{"node": {}, "GPU": {}}`, wantRaw: `{"node":{},"GPU":{}}`},
		{name: "node_with_uppercase_gpu_string", entity: `{"node": {}, "GPU": "none"}`, wantRaw: `{"node":{},"GPU":"none"}`},
		{name: "gpu_with_uppercase_uuid", entity: `{"gpu": {"uuid": "GPU-1", "UUID": ""}}`, wantRaw: `{"gpu":{"uuid":"GPU-1","UUID":""}}`},
		{name: "gpu_with_uppercase_uuid_number", entity: `{"gpu": {"uuid": "GPU-1", "UUID": 123}}`, wantRaw: `{"gpu":{"uuid":"GPU-1","UUID":123}}`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			input := `{"schema_version":"v1","request":{"journey":{"failures":[{"check_id":"c","entity":` + tc.entity + `}]}}}`

			req, err := decodeRequest([]byte(input))

			if err != nil {
				t.Fatalf("decodeRequest(%s) failed: %v", input, err)
			}
			if got := string(req.Journey.Failures[0].Entity.raw); got != tc.wantRaw {
				t.Errorf("decodeRequest(%s) entity raw = %s, want %s", input, got, tc.wantRaw)
			}
		})
	}
}

func TestDecodeRequest_CaseSensitiveKeys(t *testing.T) {
	t.Run("rejects_wrong_case_keys", testDecodeRequestRejectsWrongCaseKeys)
	t.Run("ignores_wrong_case_optional_keys", testDecodeRequestIgnoresWrongCaseOptionalKeys)
	t.Run("ignores_unknown_keys_differing_only_by_case", testDecodeRequestIgnoresUnknownKeysDifferingOnlyByCase)
}

func renameKey(m object, from, to string) {
	m[to] = m[from]
	delete(m, from)
}

func testDecodeRequestRejectsWrongCaseKeys(t *testing.T) {
	t.Helper()
	tests := []struct {
		name string
		edit func(e object)
		want string
	}{
		{name: "schema_version", edit: func(e object) { renameKey(e, "schema_version", "SCHEMA_VERSION") }, want: `unsupported schema_version "", want "v1"`},
		{name: "request", edit: func(e object) { renameKey(e, "request", "REQUEST") }, want: "missing request"},
		{name: "context", edit: func(e object) { renameKey(requestOf(e), "context", "Context") }, want: `unsupported action "", want "report-faulty-host"`},
		{name: "action", edit: func(e object) { renameKey(contextOf(e), "action", "Action") }, want: `unsupported action "", want "report-faulty-host"`},
		{name: "targets", edit: func(e object) { renameKey(contextOf(e), "targets", "Targets") }, want: "invalid targets: want exactly 1 NODE target"},
		{name: "target_kind", edit: func(e object) { contextOf(e)["targets"] = []any{object{"Kind": "NODE"}} }, want: "invalid targets: want exactly 1 NODE target"},
		{name: "node", edit: func(e object) { renameKey(contextOf(e), "node", "Node") }, want: "invalid context.node: instance_name is empty"},
		{name: "instance_name", edit: func(e object) { renameKey(nodeOf(e), "instance_name", "Instance_Name") }, want: "invalid context.node: instance_name is empty"},
		{name: "zone", edit: func(e object) { renameKey(nodeOf(e), "zone", "Zone") }, want: "invalid context.node: zone is empty"},
		{name: "journey", edit: func(e object) { renameKey(requestOf(e), "journey", "Journey") }, want: "missing journey: the action must set requireJourneyContext: true"},
		{name: "failures", edit: func(e object) { renameKey(journeyOf(e), "failures", "Failures") }, want: "journey.failures is empty: nothing to report"},
		{name: "check_id", edit: func(e object) { renameKey(failureOf(e, 0), "check_id", "Check_ID") }, want: "journey.failures[0]: check_id is empty"},
		{name: "entity", edit: func(e object) { renameKey(failureOf(e, 0), "entity", "Entity") }, want: "journey.failures[0]: entity must set exactly one of node and gpu"},
		{name: "entity_node", edit: func(e object) { failureOf(e, 0)["entity"] = object{"NODE": object{}} }, want: "journey.failures[0]: entity must set exactly one of node and gpu"},
		{name: "entity_gpu", edit: func(e object) { failureOf(e, 1)["entity"] = object{"GPU": object{"UUID": "GPU-1"}} }, want: "journey.failures[1]: entity must set exactly one of node and gpu"},
		{name: "entity_gpu_uuid", edit: func(e object) { failureOf(e, 1)["entity"] = object{"gpu": object{"UUID": "GPU-1"}} }, want: "journey.failures[1]: entity.gpu.uuid is empty"},
		{name: "action_taken_action", edit: func(e object) { renameKey(actionOf(e, 0), "action", "Action") }, want: "journey.actions_taken[0]: action is empty"},
		{name: "action_taken_timestamp", edit: func(e object) { renameKey(actionOf(e, 0), "timestamp", "Timestamp") }, want: "journey.actions_taken[0]: timestamp is empty"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			input := edited(t, tc.edit)

			err := requestError(input)

			if err == nil || err.Error() != tc.want {
				t.Errorf("requestError(%s) = %v, want %q", input, err, tc.want)
			}
		})
	}
}

func testDecodeRequestIgnoresWrongCaseOptionalKeys(t *testing.T) {
	t.Helper()
	input := edited(t, func(e object) {
		delete(requestOf(e), "parameters")
		requestOf(e)["Parameters"] = object{"k": "v"}
		renameKey(journeyOf(e), "journey_id", "Journey_ID")
		renameKey(journeyOf(e), "attempt", "Attempt")
		renameKey(failureOf(e, 0), "messages", "Messages")
		renameKey(journeyOf(e), "actions_taken", "Actions_Taken")
		renameKey(journeyOf(e), "journey_log_dir", "Journey_Log_Dir")
		journeyOf(e)["diagnosis"] = []any{
			object{"Verdicts": []any{object{"category": "PERFORMANCE"}}},
			object{"verdicts": []any{object{"ID": "v1", "Category": "PERFORMANCE"}}},
		}
	})

	req := mustDecode(t, input)

	if len(req.Parameters) != 0 {
		t.Errorf("decodeRequest() Parameters = %s, want empty", req.Parameters)
	}
	if len(req.Journey.JourneyID) != 0 || len(req.Journey.Attempt) != 0 {
		t.Errorf("decodeRequest() JourneyID=%s Attempt=%s, want both empty", req.Journey.JourneyID, req.Journey.Attempt)
	}
	if len(req.Journey.Failures[0].Messages) != 0 {
		t.Errorf("decodeRequest() Failures[0].Messages = %q, want empty", req.Journey.Failures[0].Messages)
	}
	if len(req.Journey.ActionsTaken) != 0 {
		t.Errorf("decodeRequest() ActionsTaken = %+v, want empty", req.Journey.ActionsTaken)
	}
	if req.Journey.JourneyLogDir != "" {
		t.Errorf("decodeRequest() JourneyLogDir = %q, want empty", req.Journey.JourneyLogDir)
	}
	if len(req.Journey.Diagnosis[0].Verdicts) != 0 {
		t.Errorf("decodeRequest() Diagnosis[0].Verdicts = %+v, want empty", req.Journey.Diagnosis[0].Verdicts)
	}
	if v := req.Journey.Diagnosis[1].Verdicts[0]; len(v.ID) != 0 || v.Category != "" {
		t.Errorf("decodeRequest() Diagnosis[1].Verdicts[0] = %+v, want empty ID and Category", v)
	}

	diagInput := edited(t, func(e object) { renameKey(journeyOf(e), "diagnosis", "Diagnosis") })
	diagReq := mustDecode(t, diagInput)
	if len(diagReq.Journey.Diagnosis) != 0 {
		t.Errorf("decodeRequest() Diagnosis = %+v, want empty", diagReq.Journey.Diagnosis)
	}
}

func testDecodeRequestIgnoresUnknownKeysDifferingOnlyByCase(t *testing.T) {
	t.Helper()
	// Written as raw JSON so the uppercase keys come after the matching
	// lowercase keys, where case-insensitive struct decoding would
	// overwrite or collide with the lowercase fields.
	input := `{
		"schema_version": "v1",
		"SCHEMA_VERSION": "v2",
		"request": {
			"context": {
				"action": "report-faulty-host",
				"Action": "other",
				"node": {
					"instance_name": "a4x-node-01",
					"Instance_Name": "BAD_NAME",
					"zone": "us-central1-a",
					"Zone": "BAD ZONE"
				},
				"Node": 1,
				"targets": [{"kind": "NODE", "Kind": "GPU"}],
				"Targets": "bad"
			},
			"Context": "bad",
			"journey": {
				"failures": [
					{"check_id": "c1", "Check_ID": "", "entity": {"node": {}, "GPU": {}}, "Entity": "bad", "messages": ["m1"], "Messages": 1},
					{"check_id": "c2", "entity": {"node": {}, "GPU": "none"}},
					{"check_id": "c3", "entity": {"gpu": {"uuid": "GPU-1", "UUID": ""}}},
					{"check_id": "c4", "entity": {"gpu": {"uuid": "GPU-2", "UUID": 123}}}
				],
				"Failures": [],
				"diagnosis": [{"verdicts": [{"id": "v1", "ID": "v2", "category": "PERFORMANCE", "Category": "THERMAL"}], "Verdicts": "bad"}],
				"Diagnosis": "bad",
				"actions_taken": [{"action": "hold-node", "Action": "", "timestamp": "2026-10-22T01:15:12Z", "Timestamp": ""}],
				"Actions_Taken": "bad",
				"journey_log_dir": "",
				"Journey_Log_Dir": "relative"
			},
			"Journey": []
		},
		"REQUEST": 7
	}`

	req := mustDecode(t, input)

	wantEntities := []string{
		`{"node":{},"GPU":{}}`,
		`{"node":{},"GPU":"none"}`,
		`{"gpu":{"uuid":"GPU-1","UUID":""}}`,
		`{"gpu":{"uuid":"GPU-2","UUID":123}}`,
	}
	for i, want := range wantEntities {
		if got := string(req.Journey.Failures[i].Entity.raw); got != want {
			t.Errorf("decodeRequest() Failures[%d].Entity.raw = %s, want %s", i, got, want)
		}
	}
	if got := req.Journey.Diagnosis[0].Verdicts[0].Category; got != "PERFORMANCE" {
		t.Errorf("decodeRequest() Verdict.Category = %q, want %q", got, "PERFORMANCE")
	}
}
