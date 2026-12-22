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

// Tests for invocation and request validation.
//
// Every rejected request must fail before any I/O. Most cases here send an
// empty journey_log_dir, so there is nothing to write;
// TestValidationPrecedesIO sends a usable one and checks that it stays
// untouched.

package e2etest

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// TestValidRequest checks that the canonical request, run with no arguments,
// gives a response whose command names the instance and the zone.
func TestValidRequest(t *testing.T) {
	t.Parallel()

	r := run(t, requestWithoutLog())

	c := wantCommand(t, r)
	if c.Instance != instanceName || c.Zone != zoneName {
		t.Errorf("command targets instance %q in zone %q, want %q in %q", c.Instance, c.Zone, instanceName, zoneName)
	}
}

// TestArgumentsIgnored checks that the binary takes no subcommand and no
// flags. Arguments are ignored, with a note on stderr, and the output is the
// same as without them.
func TestArgumentsIgnored(t *testing.T) {
	t.Parallel()
	stdin := envelope(t, requestWithoutLog())
	baseline := runPlugin(t, invocation{stdin: stdin})
	wantCommand(t, baseline)
	tests := []struct {
		name string
		args []string
	}{
		{name: "subcommand", args: []string{"execute"}},
		{name: "flags", args: []string{"--disruption-schedule=FUTURE", "-v"}},
		{name: "help", args: []string{"--help"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := runPlugin(t, invocation{stdin: stdin, args: tc.args})

			wantSameStdout(t, r, baseline)
			wantStderrContains(t, r, tc.args[0])
		})
	}
}

// TestMalformedStdin checks that stdin that is not exactly one JSON object is
// a "decoding request" error.
func TestMalformedStdin(t *testing.T) {
	t.Parallel()
	valid := envelope(t, requestWithoutLog())
	tests := []struct {
		name  string
		stdin string
	}{
		{name: "empty", stdin: ""},
		{name: "whitespace_only", stdin: " \n\t "},
		{name: "not_json", stdin: "not json"},
		{name: "truncated", stdin: valid[:len(valid)/2]},
		{name: "unbalanced", stdin: `{"schema_version":"v1","request":}`},
		{name: "array", stdin: "[" + valid + "]"},
		{name: "string", stdin: `"request"`},
		{name: "two_objects", stdin: valid + valid},
		{name: "trailing_junk", stdin: valid + "junk"},
		{name: "utf8_bom", stdin: "\xef\xbb\xbf" + valid},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := runPlugin(t, invocation{stdin: tc.stdin})

			wantReasonPrefix(t, r, "decoding request: ")
		})
	}
}

// TestUnsupportedSchemaVersion checks that schema_version must be exactly
// "v1". The reason quotes the value, and a missing or null value as "".
func TestUnsupportedSchemaVersion(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// fields are the envelope's fields besides request.
		fields obj
		// quoted is the value as the reason quotes it.
		quoted string
	}{
		{name: "missing", fields: obj{}, quoted: `""`},
		{name: "null", fields: obj{"schema_version": nil}, quoted: `""`},
		{name: "empty", fields: obj{"schema_version": ""}, quoted: `""`},
		{name: "v2", fields: obj{"schema_version": "v2"}, quoted: `"v2"`},
		{name: "v1.0", fields: obj{"schema_version": "v1.0"}, quoted: `"v1.0"`},
		{name: "1", fields: obj{"schema_version": "1"}, quoted: `"1"`},
		{name: "padded", fields: obj{"schema_version": " v1"}, quoted: `" v1"`},
		{name: "other_key", fields: obj{"version": "v1"}, quoted: `""`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tc.fields["request"] = requestWithoutLog()

			r := runPlugin(t, invocation{stdin: envelopeFields(t, tc.fields)})

			wantReason(t, r, "unsupported schema_version "+tc.quoted+`, want "v1"`)
		})
	}
	// A schema_version of another JSON type can't be decoded.
	t.Run("number", func(t *testing.T) {
		t.Parallel()

		r := runPlugin(t, invocation{stdin: envelopeFields(t, obj{"schema_version": 1, "request": requestWithoutLog()})})

		wantReasonPrefix(t, r, "decoding request: ")
	})
}

// TestMissingRequest checks that an envelope without a request body is
// "missing request". A request without a context, and so without an action,
// is reported as an unsupported action.
func TestMissingRequest(t *testing.T) {
	t.Parallel()
	const noAction = `unsupported action "", want "report-faulty-host"`
	tests := []struct {
		name   string
		fields obj
		want   string
	}{
		{name: "no_request", fields: obj{"schema_version": "v1"}, want: "missing request"},
		{name: "null_request", fields: obj{"schema_version": "v1", "request": nil}, want: "missing request"},
		{name: "empty_request", fields: obj{"schema_version": "v1", "request": obj{}}, want: noAction},
		{name: "empty_object", fields: obj{}, want: `unsupported schema_version "", want "v1"`},
		{name: "no_context", fields: obj{"schema_version": "v1", "request": obj{"journey": journeyOf(requestWithoutLog()), "parameters": obj{}}}, want: noAction},
		{name: "null_context", fields: obj{"schema_version": "v1", "request": obj{"context": nil, "journey": journeyOf(requestWithoutLog()), "parameters": obj{}}}, want: noAction},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := runPlugin(t, invocation{stdin: envelopeFields(t, tc.fields)})

			wantReason(t, r, tc.want)
			wantNoStackTrace(t, "stderr", r.stderr)
		})
	}
}

// TestUnsupportedAction checks that context.action must be exactly
// "report-faulty-host".
func TestUnsupportedAction(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// action is the value, or nil to leave the field out.
		action any
		quoted string
	}{
		{name: "missing", action: nil, quoted: `""`},
		{name: "empty", action: "", quoted: `""`},
		{name: "other_action", action: "reboot-os", quoted: `"reboot-os"`},
		{name: "gcloud_subcommand", action: "report-host-as-faulty", quoted: `"report-host-as-faulty"`},
		{name: "uppercase", action: "REPORT-FAULTY-HOST", quoted: `"REPORT-FAULTY-HOST"`},
		{name: "padded", action: " report-faulty-host", quoted: `" report-faulty-host"`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := requestWithoutLog()
			if tc.action == nil {
				delete(contextOf(req), fieldAction)
			} else {
				contextOf(req)[fieldAction] = tc.action
			}

			r := run(t, req)

			wantReason(t, r, "unsupported action "+tc.quoted+`, want "report-faulty-host"`)
		})
	}
}

// longName is a syntactically valid name of n characters.
func longName(n int) string {
	return "a" + strings.Repeat("0", n-1)
}

// TestInvalidNodeIdentity checks that instance_name must match
// ^[a-z]([-a-z0-9]{0,61}[a-z0-9])?$, and zone must be a bare zone name of
// that syntax or a qualified path projects/<project>/zones/<zone>. The check
// is what keeps whitespace, shell metacharacters and extra flags out of the
// command, since neither value is quoted. Values are never trimmed.
func TestInvalidNodeIdentity(t *testing.T) {
	t.Parallel()
	type badValue struct {
		name  string
		value string
	}
	invalid := []badValue{
		{name: "uppercase", value: "BAD_NAME"},
		{name: "underscore", value: "a4x_node_01"},
		{name: "leading_digit", value: "1node"},
		{name: "leading_dash", value: "-node"},
		{name: "trailing_dash", value: "node-"},
		{name: "64_characters", value: longName(64)},
		{name: "space", value: "a4x node"},
		{name: "leading_space", value: " a4x-node-01"},
		{name: "trailing_newline", value: "a4x-node-01\n"},
		{name: "extra_flag", value: "a4x-node-01 --project=other"},
		{name: "command_substitution", value: "$(id)"},
		{name: "semicolon", value: "a4x-node-01;id"},
		{name: "single_quote", value: "a4x'node"},
		{name: "dot", value: "a4x.node"},
		{name: "non_ascii", value: "nöde"},
		{name: "url", value: "https://www.googleapis.com/compute/v1/projects/p/zones/us-central1-a"},
		{name: "path_without_zone", value: "projects/invalid"},
		{name: "path_empty_zone", value: "projects/123456789/zones/"},
		{name: "path_empty_project", value: "projects//zones/us-central1-a"},
		{name: "path_domain_scoped_project", value: "projects/example.com:my-project/zones/us-central1-a"},
		{name: "path_uppercase_project", value: "projects/My-Project/zones/us-central1-a"},
		{name: "path_bad_zone", value: "projects/123456789/zones/US-CENTRAL1-A"},
		{name: "path_leading_slash", value: "/projects/123456789/zones/us-central1-a"},
		{name: "path_trailing_slash", value: "projects/123456789/zones/us-central1-a/"},
		{name: "path_without_projects", value: "zones/us-central1-a"},
		{name: "path_extra_segment", value: "projects/123456789/zones/us-central1-a/instances/a4x-node-01"},
		{name: "path_with_space", value: "projects/123456789/zones/us-central1-a --project=other"},
	}
	// A qualified zone path is a valid zone and never a valid instance name.
	invalidFor := map[string][]badValue{
		fieldInstanceName: append([]badValue{{name: "qualified_zone_path", value: "projects/123456789/zones/us-central1-a"}}, invalid...),
		fieldZone:         invalid,
	}
	for _, field := range []string{fieldInstanceName, fieldZone} {
		t.Run(field, func(t *testing.T) {
			t.Parallel()
			for _, tc := range invalidFor[field] {
				t.Run(tc.name, func(t *testing.T) {
					t.Parallel()
					req := requestWithoutLog()
					nodeOf(req)[field] = tc.value

					r := run(t, req)

					wantReason(t, r, fmt.Sprintf("invalid context.node.%s %q", field, tc.value))
				})
			}
			missing := []struct {
				name   string
				mutate func(node obj)
			}{
				{name: "omitted", mutate: func(node obj) { delete(node, field) }},
				{name: "null", mutate: func(node obj) { node[field] = nil }},
				{name: "empty", mutate: func(node obj) { node[field] = "" }},
			}
			for _, tc := range missing {
				t.Run(tc.name, func(t *testing.T) {
					t.Parallel()
					req := requestWithoutLog()
					tc.mutate(nodeOf(req))

					r := run(t, req)

					wantReason(t, r, "invalid context.node: "+field+" is empty")
				})
			}
		})
	}
	// With both values missing, instance_name is reported.
	for _, tc := range []struct {
		name string
		node any
	}{
		{name: "node_omitted", node: nil},
		{name: "node_empty", node: obj{}},
		{name: "node_only_boot_id", node: obj{"boot_id": "8f3b1a2c-1111-4000-8000-000000000001"}},
		{name: "node_both_empty", node: obj{fieldInstanceName: "", fieldZone: ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := requestWithoutLog()
			if tc.node == nil {
				delete(contextOf(req), fieldNode)
			} else {
				contextOf(req)[fieldNode] = tc.node
			}

			r := run(t, req)

			wantReason(t, r, "invalid context.node: instance_name is empty")
		})
	}
}

// TestInvalidTargets checks that because the command reports the whole host,
// targets must be exactly one NODE target.
func TestInvalidTargets(t *testing.T) {
	t.Parallel()
	node, gpu := obj{"kind": "NODE"}, obj{"kind": "GPU", "uuid": "GPU-3333"}
	tests := []struct {
		name string
		// targets is the value, or nil to leave the field out.
		targets any
	}{
		{name: "omitted", targets: nil},
		{name: "empty", targets: arr{}},
		{name: "gpu", targets: arr{gpu}},
		{name: "two_nodes", targets: arr{node, node}},
		{name: "node_and_gpu", targets: arr{node, gpu}},
		{name: "lowercase_kind", targets: arr{obj{"kind": "node"}}},
		{name: "unknown_kind", targets: arr{obj{"kind": "HOST"}}},
		{name: "no_kind", targets: arr{obj{}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := requestWithoutLog()
			if tc.targets == nil {
				delete(contextOf(req), fieldTargets)
			} else {
				contextOf(req)[fieldTargets] = tc.targets
			}

			r := run(t, req)

			wantReason(t, r, "invalid targets: want exactly 1 NODE target")
		})
	}
}

// TestMissingJourney checks that the plugin rejects requests missing the
// journey context, which the engine sends only for an action with
// requireJourneyContext: true.
func TestMissingJourney(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		mutate func(req obj)
	}{
		{name: "omitted", mutate: func(req obj) { delete(req, "journey") }},
		{name: "null", mutate: func(req obj) { req["journey"] = nil }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := requestWithoutLog()
			tc.mutate(req)

			r := run(t, req)

			wantReason(t, r, "missing journey: the action must set requireJourneyContext: true")
		})
	}
}

// TestEmptyFailures checks that without a failing check there is nothing to
// report.
func TestEmptyFailures(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		mutate func(journey obj)
	}{
		{name: "omitted", mutate: func(j obj) { delete(j, fieldFailures) }},
		{name: "null", mutate: func(j obj) { j[fieldFailures] = nil }},
		{name: "empty", mutate: func(j obj) { j[fieldFailures] = arr{} }},
		// Verdicts alone are not something to report.
		{name: "empty_with_diagnosis", mutate: func(j obj) {
			j[fieldFailures] = arr{}
			j[fieldDiagnosis] = arr{diagnosed(nodeTarget, verdict("gpu_xid_79", "UNRECOVERABLE_GPU_ERROR"))}
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := requestWithoutLog()
			tc.mutate(journeyOf(req))

			r := run(t, req)

			wantReason(t, r, "journey.failures is empty: nothing to report")
		})
	}
}

// TestInvalidFailure checks that every failure needs a non-empty check_id and
// an entity that is exactly one of node and gpu, the latter with a non-empty
// uuid. The reason names the index of the first invalid entry.
func TestInvalidFailure(t *testing.T) {
	t.Parallel()
	const (
		noCheckID = "check_id is empty"
		oneOf     = "entity must set exactly one of node and gpu"
		noUUID    = "entity.gpu.uuid is empty"
	)
	tests := []struct {
		name    string
		failure obj
		// wantDetail is the reason after the "journey.failures[<i>]: "
		// prefix.
		wantDetail string
	}{
		{name: "empty_check_id", failure: failure("", nodeTarget, "m"), wantDetail: noCheckID},
		{name: "no_check_id", failure: obj{"entity": obj{"node": obj{}}}, wantDetail: noCheckID},
		{name: "null_check_id", failure: obj{"check_id": nil, "entity": obj{"node": obj{}}}, wantDetail: noCheckID},
		// check_id is checked before entity.
		{name: "empty_check_id_and_entity", failure: failure("", `{}`), wantDetail: noCheckID},
		{name: "no_entity", failure: obj{"check_id": "gpu_xid_79"}, wantDetail: oneOf},
		{name: "null_entity", failure: obj{"check_id": "gpu_xid_79", "entity": nil}, wantDetail: oneOf},
		{name: "empty_entity", failure: failure("gpu_xid_79", `{}`), wantDetail: oneOf},
		{name: "entity_only_unknown_field", failure: failure("gpu_xid_79", `{"host":{}}`), wantDetail: oneOf},
		{name: "node_and_gpu", failure: failure("gpu_xid_79", `{"node":{},"gpu":{"uuid":"GPU-3333"}}`), wantDetail: oneOf},
		{name: "gpu_without_uuid", failure: failure("gpu_xid_79", `{"gpu":{}}`), wantDetail: noUUID},
		{name: "gpu_empty_uuid", failure: failure("gpu_xid_79", `{"gpu":{"uuid":""}}`), wantDetail: noUUID},
		{name: "gpu_only_bus_id_and_index", failure: failure("gpu_xid_79", `{"gpu":{"bus_id":"0008:06:00","index":3}}`), wantDetail: noUUID},
	}
	valid := failure("gpu_sensor_throttle", gpu3333, "Thermal slowdown active")
	for _, tc := range tests {
		for _, index := range []int{0, 2} {
			t.Run(fmt.Sprintf("%s_at_%d", tc.name, index), func(t *testing.T) {
				t.Parallel()
				req := requestWithoutLog()
				failures := arr{valid, valid, valid}
				failures[index] = tc.failure
				journeyOf(req)[fieldFailures] = failures

				r := run(t, req)

				wantReason(t, r, fmt.Sprintf("journey.failures[%d]: %s", index, tc.wantDetail))
			})
		}
	}
}

// TestInvalidActionTaken checks that every actions_taken entry needs a
// non-empty action and timestamp. The reason names the index of the first
// invalid entry.
func TestInvalidActionTaken(t *testing.T) {
	t.Parallel()
	valid := obj{"attempt": 1, "action": "reboot-os", "timestamp": "2026-10-22T01:15:12Z"}
	tests := []struct {
		name       string
		action     obj
		wantDetail string
	}{
		{name: "empty_timestamp", action: obj{"attempt": 2, "action": "gpu-reset", "timestamp": ""}, wantDetail: "timestamp is empty"},
		{name: "no_timestamp", action: obj{"attempt": 2, "action": "gpu-reset"}, wantDetail: "timestamp is empty"},
		{name: "empty_action", action: obj{"attempt": 2, "action": "", "timestamp": "2026-10-22T02:00:00Z"}, wantDetail: "action is empty"},
		{name: "no_action", action: obj{"attempt": 2, "timestamp": "2026-10-22T02:00:00Z"}, wantDetail: "action is empty"},
		// action is checked before timestamp.
		{name: "empty_entry", action: obj{}, wantDetail: "action is empty"},
	}
	for _, tc := range tests {
		for _, index := range []int{0, 1} {
			t.Run(fmt.Sprintf("%s_at_%d", tc.name, index), func(t *testing.T) {
				t.Parallel()
				req := requestWithoutLog()
				actions := arr{valid, valid}
				actions[index] = tc.action
				journeyOf(req)[fieldActionsTaken] = actions

				r := run(t, req)

				wantReason(t, r, fmt.Sprintf("journey.actions_taken[%d]: %s", index, tc.wantDetail))
			})
		}
	}
}

// TestValidationOrder checks that validation runs in a deterministic order
// and the first check that fails gives the reason. The request here is
// invalid in every way at once; each step repairs the field that was just
// reported.
func TestValidationOrder(t *testing.T) {
	t.Parallel()
	log := defaultJourneyLog(t)
	req := canonicalRequest("relative/journey_logs")
	contextOf(req)[fieldAction] = "reboot-os"
	contextOf(req)[fieldTargets] = arr{}
	nodeOf(req)[fieldInstanceName] = ""
	nodeOf(req)[fieldZone] = ""
	journey := journeyOf(req)
	delete(req, "journey")
	version := "v2"
	steps := []struct {
		want string
		// repair fixes what want reports.
		repair func()
	}{
		{want: `unsupported schema_version "v2", want "v1"`, repair: func() { version = "v1" }},
		{want: `unsupported action "reboot-os", want "report-faulty-host"`, repair: func() { contextOf(req)[fieldAction] = actionID }},
		{want: "invalid targets: want exactly 1 NODE target", repair: func() { contextOf(req)[fieldTargets] = arr{obj{"kind": "NODE"}} }},
		{want: "invalid context.node: instance_name is empty", repair: func() { nodeOf(req)[fieldInstanceName] = "BAD_NAME" }},
		{want: "invalid context.node: zone is empty", repair: func() { nodeOf(req)[fieldZone] = "BAD ZONE" }},
		{want: `invalid context.node.instance_name "BAD_NAME"`, repair: func() { nodeOf(req)[fieldInstanceName] = instanceName }},
		{want: `invalid context.node.zone "BAD ZONE"`, repair: func() { nodeOf(req)[fieldZone] = zoneName }},
		{want: "missing journey: the action must set requireJourneyContext: true", repair: func() {
			req["journey"] = journey
			journey[fieldFailures] = arr{}
			journey[fieldActionsTaken] = arr{obj{"action": "", "timestamp": ""}}
		}},
		{want: "journey.failures is empty: nothing to report", repair: func() {
			journey[fieldFailures] = arr{failure("ok", nodeTarget), failure("", `{}`)}
		}},
		{want: "journey.failures[1]: check_id is empty", repair: func() {
			journey[fieldFailures] = arr{failure("ok", nodeTarget), failure("ok", `{}`)}
		}},
		{want: "journey.failures[1]: entity must set exactly one of node and gpu", repair: func() {
			journey[fieldFailures] = arr{failure("ok", nodeTarget), failure("ok", `{"gpu":{}}`)}
		}},
		{want: "journey.failures[1]: entity.gpu.uuid is empty", repair: func() {
			journey[fieldFailures] = arr{failure("ok", nodeTarget)}
		}},
		{want: "journey.actions_taken[0]: action is empty", repair: func() {
			journey[fieldActionsTaken] = arr{obj{"action": "a", "timestamp": ""}}
		}},
		{want: "journey.actions_taken[0]: timestamp is empty", repair: func() { journey[fieldActionsTaken] = arr{} }},
		{want: `journey.journey_log_dir "relative/journey_logs" is not an absolute path`, repair: func() {
			journey[fieldJourneyLogDir] = log.dir
		}},
	}
	for _, step := range steps {
		r := runPlugin(t, invocation{stdin: envelopeFields(t, obj{"schema_version": version, "request": req})})
		wantReason(t, r, step.want)
		log.wantUntouched(t)
		step.repair()
	}

	// With everything repaired the request is valid.
	r := run(t, req)
	wantLogPath(t, r, log.tarball)
}

// TestRequestFixturesMatchSchema checks the canonical request against the
// recovery-plugin-request/v1 schema, so the tests start from a request the
// engine can send.
func TestRequestFixturesMatchSchema(t *testing.T) {
	t.Parallel()
	schema := loadRequestSchema(t)
	for _, tc := range []struct {
		name string
		req  obj
	}{
		{name: "canonical", req: canonicalRequest("/var/log/gpu-health-recovery/journey_logs/" + journeyID)},
		{name: "without_log", req: requestWithoutLog()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := envelope(t, tc.req)
			var v any
			if err := json.Unmarshal([]byte(doc), &v); err != nil {
				t.Fatalf("fixture %s is not JSON: %v", doc, err)
			}
			if err := schema.Validate(v); err != nil {
				t.Errorf("fixture %s violates the request schema: %v", doc, err)
			}
		})
	}
}

// TestParametersIgnored checks that because no parameter is currently
// defined, every key is ignored and named on stderr, including names
// reserved for future parameters, so the command stays the same.
func TestParametersIgnored(t *testing.T) {
	t.Parallel()
	baseline := run(t, requestWithoutLog())
	wantCommand(t, baseline)
	tests := []struct {
		name       string
		parameters obj
	}{
		{name: "unknown_key", parameters: obj{"futureParam": "val"}},
		{name: "reserved_future_keys", parameters: obj{"disruption_schedule": "FUTURE", "failure_phase": "RUNTIME", "customer_notes": "please hurry"}},
		{name: "hostile_value", parameters: obj{"note": "'; touch pwned; '"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := requestWithoutLog()
			req["parameters"] = tc.parameters

			r := run(t, req)

			wantSameStdout(t, r, baseline)
			for key := range tc.parameters {
				wantStderrContains(t, r, key)
			}
		})
	}
	t.Run("omitted", func(t *testing.T) {
		t.Parallel()
		req := requestWithoutLog()
		delete(req, "parameters")

		r := run(t, req)

		wantSameStdout(t, r, baseline)
	})
}

// TestUnknownFieldsIgnored checks that unknown fields anywhere in the request
// are ignored, so a newer engine works with this plugin.
func TestUnknownFieldsIgnored(t *testing.T) {
	t.Parallel()
	baseline := run(t, requestWithoutLog())
	wantCommand(t, baseline)
	req := requestWithoutLog()
	req["new_field"] = obj{"a": arr{1, 2}}
	contextOf(req)["new_field"] = "x"
	nodeOf(req)["project"] = "my-project"
	contextOf(req)[fieldTargets].(arr)[0].(obj)["new_field"] = true
	journey := journeyOf(req)
	journey["new_field"] = 1.5
	journey["verdicts"] = arr{obj{"verdict": "gpu_xid_79", "category": "SILENT_DATA_CORRUPTION"}}
	journey[fieldFailures].(arr)[0].(obj)["category"] = "SILENT_DATA_CORRUPTION"
	journey[fieldFailures].(arr)[0].(obj)["new_field"] = nil
	journey[fieldDiagnosis].(arr)[0].(obj)["new_field"] = "x"
	journey[fieldDiagnosis].(arr)[0].(obj)["verdicts"].(arr)[0].(obj)["new_field"] = "x"
	journey[fieldActionsTaken].(arr)[0].(obj)["new_field"] = "x"

	r := runPlugin(t, invocation{stdin: envelopeFields(t, obj{"schema_version": "v1", "request": req, "new_field": "x"})})

	wantSameStdout(t, r, baseline)
}

// TestUnusedFieldsDoNotAffectCommand checks that journey_id, attempt,
// node.boot_id, failures[].values and the attempt and boot_id of an action
// taken are optional and never reach the command.
func TestUnusedFieldsDoNotAffectCommand(t *testing.T) {
	t.Parallel()
	baseline := run(t, requestWithoutLog())
	wantCommand(t, baseline)
	tests := []struct {
		name   string
		mutate func(req obj)
	}{
		{name: "no_journey_id_or_attempt", mutate: func(req obj) {
			delete(journeyOf(req), "journey_id")
			delete(journeyOf(req), "attempt")
		}},
		{name: "other_journey_id_and_attempt", mutate: func(req obj) {
			journeyOf(req)["journey_id"] = "another-journey"
			journeyOf(req)["attempt"] = 7
		}},
		{name: "boot_id", mutate: func(req obj) { nodeOf(req)["boot_id"] = "0f8e7d6c-0000-4000-8000-000000000000" }},
		{name: "no_values", mutate: func(req obj) {
			delete(journeyOf(req)[fieldFailures].(arr)[0].(obj), "values")
		}},
		{name: "other_values", mutate: func(req obj) {
			journeyOf(req)[fieldFailures].(arr)[1].(obj)["values"] = obj{"temperature_c": 104.5, "nested": obj{"a": arr{1}}}
		}},
		{name: "action_without_attempt_or_boot_id", mutate: func(req obj) {
			action := journeyOf(req)[fieldActionsTaken].(arr)[0].(obj)
			delete(action, "attempt")
			delete(action, "boot_id")
		}},
		{name: "other_verdict_ids", mutate: func(req obj) {
			for _, d := range journeyOf(req)[fieldDiagnosis].(arr) {
				for _, v := range d.(obj)["verdicts"].(arr) {
					v.(obj)["id"] = "unrelated_verdict"
				}
			}
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := requestWithoutLog()
			tc.mutate(req)

			r := run(t, req)

			wantSameStdout(t, r, baseline)
		})
	}
}

// TestValidationPrecedesIO checks that the whole request is validated before
// any I/O, so a request that is invalid anywhere leaves a usable journey log
// directory untouched: no tarball and no temporary file.
func TestValidationPrecedesIO(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		mutate func(req obj)
	}{
		{name: "action", mutate: func(req obj) { contextOf(req)[fieldAction] = "reboot-os" }},
		{name: "instance_name", mutate: func(req obj) { nodeOf(req)[fieldInstanceName] = "BAD_NAME" }},
		{name: "zone", mutate: func(req obj) { nodeOf(req)[fieldZone] = "BAD ZONE" }},
		{name: "targets", mutate: func(req obj) { contextOf(req)[fieldTargets] = arr{} }},
		{name: "empty_failures", mutate: func(req obj) { journeyOf(req)[fieldFailures] = arr{} }},
		{name: "last_failure", mutate: func(req obj) {
			failures := journeyOf(req)[fieldFailures].(arr)
			journeyOf(req)[fieldFailures] = append(failures, failure("", nodeTarget))
		}},
		{name: "action_taken", mutate: func(req obj) {
			journeyOf(req)[fieldActionsTaken] = arr{obj{"action": "reboot-os", "timestamp": ""}}
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			log := defaultJourneyLog(t)
			req := canonicalRequest(log.dir)
			tc.mutate(req)

			r := run(t, req)

			wantError(t, r)
			log.wantUntouched(t)
		})
	}
	t.Run("schema_version", func(t *testing.T) {
		t.Parallel()
		log := defaultJourneyLog(t)

		r := runPlugin(t, invocation{stdin: envelopeFields(t, obj{"schema_version": "v2", "request": canonicalRequest(log.dir)})})

		wantError(t, r)
		log.wantUntouched(t)
	})
}
