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

package api_test

import (
	"bytes"
	"encoding/json"
	"testing"

	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/plugin/api"
)

// This file pins the test plugin envelope types to their schemas under
// spec/schema, the same way recovery_plugin_schema_test.go pins the recovery
// plugin types: what the types encode validates against the schemas, and the
// published examples decode into the types with no unknown field. The
// adapter's own strict decoder is pinned to the same examples in
// engine/internal/plugin/runner.

const (
	testPluginRequestSchema  = "test_plugin_request.v1.schema.json"
	testPluginResponseSchema = "test_plugin_response.v1.schema.json"
)

// TestTestPluginRequestEnvelope_MatchesSchema: a TestPluginRequestEnvelope
// encodes to a document that validates against the request schema, with and
// without params.
func TestTestPluginRequestEnvelope_MatchesSchema(t *testing.T) {
	s := compileSchema(t, testPluginRequestSchema)
	for name, req := range map[string]*api.TestPluginRequest{
		"no_params": {TestID: "dsx-hv-passive-check", Params: map[string]string{}},
		"params":    {TestID: "gce-em-check", Params: map[string]string{"source": "mds"}},
	} {
		data, err := json.Marshal(api.TestPluginRequestEnvelope{SchemaVersion: api.TestPluginSchemaVersion, Request: req})
		if err != nil {
			t.Fatalf("marshal %s: %v", name, err)
		}
		validateJSON(t, s, "test plugin request envelope "+name, data)
	}
}

// TestTestPluginRequestExample_DecodesStrictly: the published example decodes
// into TestPluginRequestEnvelope with DisallowUnknownFields, so a schema field
// the types do not know fails here, and re-encodes to a document that still
// validates.
func TestTestPluginRequestExample_DecodesStrictly(t *testing.T) {
	const example = "examples/test_plugin_request.json"
	dec := json.NewDecoder(bytes.NewReader(schemaFile(t, example)))
	dec.DisallowUnknownFields()
	var env api.TestPluginRequestEnvelope
	if err := dec.Decode(&env); err != nil {
		t.Fatalf("%s does not decode into TestPluginRequestEnvelope: %v", example, err)
	}
	if env.SchemaVersion != api.TestPluginSchemaVersion || env.Request == nil || env.Request.TestID == "" {
		t.Fatalf("decoded %s = %+v, want schema_version %q and a request with a test_id", example, env, api.TestPluginSchemaVersion)
	}
	out, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("marshal the decoded %s: %v", example, err)
	}
	validateJSON(t, compileSchema(t, testPluginRequestSchema), "re-encoded "+example, out)
}

// TestTestPluginResponseEnvelopes_MatchSchema: the published response and
// error examples validate against the response schema, decode into
// TestPluginResponseEnvelope with DisallowUnknownFields with the body the
// example is for, and re-encode to a document that still validates. So do
// envelopes built from the Go types.
func TestTestPluginResponseEnvelopes_MatchSchema(t *testing.T) {
	s := compileSchema(t, testPluginResponseSchema)
	for _, tc := range []struct {
		example   string
		wantError bool // the example holds an error body
	}{
		{example: "examples/test_plugin_response.json"},
		{example: "examples/test_plugin_error.json", wantError: true},
	} {
		data := schemaFile(t, tc.example)
		validateJSON(t, s, tc.example, data)
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.DisallowUnknownFields()
		var env api.TestPluginResponseEnvelope
		if err := dec.Decode(&env); err != nil {
			t.Errorf("%s does not decode into TestPluginResponseEnvelope: %v", tc.example, err)
			continue
		}
		if env.SchemaVersion != api.TestPluginSchemaVersion || (env.Response != nil) == tc.wantError || (env.Error != nil) != tc.wantError {
			t.Errorf("decoded %s = %+v, want schema_version %q, response set %t and error set %t", tc.example, env, api.TestPluginSchemaVersion, !tc.wantError, tc.wantError)
		}
		out, err := json.Marshal(env)
		if err != nil {
			t.Fatalf("marshal the decoded %s: %v", tc.example, err)
		}
		validateJSON(t, s, "re-encoded "+tc.example, out)
	}

	for name, env := range map[string]api.TestPluginResponseEnvelope{
		"response": {
			SchemaVersion: api.TestPluginSchemaVersion,
			Response: &api.TestPluginResponse{
				PluginVersion: "dsx-hv-plugin v0.1.0 (commit 1a2b3c4)",
				RawOutput:     "raw",
				Measurements: []api.Measurement{
					{CheckID: "gpu_xid_79", Entity: api.Entity{Node: &api.NodeRef{}}, Values: map[string]any{"xid_counts": map[string]any{"79": 0}}, Messages: []string{"no Xid 79"}},
					// Nil Values and Messages encode as {} and [].
					{CheckID: "gpu_sensor_throttle", Entity: api.Entity{GPU: &api.GPURef{UUID: "GPU-1111"}}, Error: "nvml read failed"},
				},
			},
		},
		"no_measurements": {
			SchemaVersion: api.TestPluginSchemaVersion,
			Response:      &api.TestPluginResponse{PluginVersion: "p 1", Measurements: []api.Measurement{}},
		},
		"error": {
			SchemaVersion: api.TestPluginSchemaVersion,
			Error:         &api.TestPluginError{Reason: "tool failed", RawOutput: "partial"},
		},
		"error_without_raw_output": {
			SchemaVersion: api.TestPluginSchemaVersion,
			Error:         &api.TestPluginError{Reason: "tool not found"},
		},
	} {
		data, err := json.Marshal(env)
		if err != nil {
			t.Fatalf("marshal %s: %v", name, err)
		}
		validateJSON(t, s, "test plugin response envelope "+name, data)
	}
}
