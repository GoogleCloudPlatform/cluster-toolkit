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
	"os"
	"path/filepath"
	"testing"

	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/plugin/api"

	"github.com/santhosh-tekuri/jsonschema/v5"
)

// The JSON Schemas under spec/schema are the source of truth for the wire
// contract; the Go types in this package are a copy and must not drift. This
// file pins them to the schemas both ways: what the adapter encodes validates
// against the request schema, the published examples decode into the Go types
// with no unknown field, and the envelopes the fake plugin writes validate
// against the response schema.

func fullRequest() *api.RecoveryPluginRequest {
	return &api.RecoveryPluginRequest{
		Context: api.RecoveryContext{
			Action:  "report-faulty-host",
			Node:    api.NodeIdentity{InstanceName: "a4x-node-01", Zone: "us-central1-a", BootID: "boot-2"},
			Targets: []api.TargetEntity{{Kind: api.TargetNode}},
		},
		Journey: &api.JourneyContext{
			JourneyID: "550e8400-e29b-41d4-a716-446655440000",
			Attempt:   2,
			Failures: []api.FailedCheck{
				{
					CheckID:  "gpu_xid_79",
					Entity:   api.Entity{GPU: &api.GPURef{UUID: "GPU-3333"}},
					Values:   map[string]any{"xid": float64(79)},
					Messages: []string{"Xid 79: GPU has fallen off the bus"},
				},
				{CheckID: "node_check", Entity: api.Entity{Node: &api.NodeRef{}}},
			},
			Diagnosis: []api.DiagnosedEntity{
				{Entity: api.Entity{Node: &api.NodeRef{}}, Verdicts: []api.Verdict{{ID: "node_check"}}},
				{Entity: api.Entity{GPU: &api.GPURef{UUID: "GPU-3333"}}, Verdicts: []api.Verdict{{ID: "gpu_xid_79", Category: "UNRECOVERABLE_GPU_ERROR"}}},
			},
			ActionsTaken:  []api.ActionTaken{{Attempt: 1, Action: "reboot-os", Timestamp: "2026-10-22T01:15:12Z", BootID: "boot-1"}},
			JourneyLogDir: "/var/log/gpu-health-recovery/journey_logs/550e8400-e29b-41d4-a716-446655440000",
		},
		Parameters: map[string]string{"disruption_schedule": "IMMEDIATE"},
	}
}

func schemaFile(t *testing.T, rel string) []byte {
	t.Helper()
	path := filepath.Join("..", "..", "..", "..", "spec", "schema", rel)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return data
}

func compileSchema(t *testing.T, name string) *jsonschema.Schema {
	t.Helper()
	c := jsonschema.NewCompiler()
	c.Draft = jsonschema.Draft2020
	url := "file:///schemas/" + name
	if err := c.AddResource(url, bytes.NewReader(schemaFile(t, name))); err != nil {
		t.Fatalf("add %s: %v", name, err)
	}
	s, err := c.Compile(url)
	if err != nil {
		t.Fatalf("compile %s: %v", name, err)
	}
	return s
}

// validateJSON validates data against the schema, decoding with UseNumber so
// integers keep their exact value.
func validateJSON(t *testing.T, s *jsonschema.Schema, what string, data []byte) {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		t.Fatalf("%s is not JSON: %v\n%s", what, err, data)
	}
	if err := s.Validate(doc); err != nil {
		t.Errorf("%s does not validate against the schema: %v\n%s", what, err, data)
	}
}

// TestRequestEnvelope_MatchesSchema: the envelope the adapter writes to stdin
// for a fully populated request validates against
// recovery_plugin_request.v1.schema.json, and so does a request without a
// journey.
func TestRequestEnvelope_MatchesSchema(t *testing.T) {
	s := compileSchema(t, "recovery_plugin_request.v1.schema.json")
	for name, req := range map[string]*api.RecoveryPluginRequest{
		"full": fullRequest(),
		"minimal_journey": {
			Context: fullRequest().Context,
			Journey: &api.JourneyContext{
				JourneyID:     "550e8400-e29b-41d4-a716-446655440000",
				Attempt:       1,
				Failures:      []api.FailedCheck{{CheckID: "gpu_xid_48", Entity: api.Entity{GPU: &api.GPURef{UUID: "GPU-1111"}}}},
				Diagnosis:     []api.DiagnosedEntity{},
				ActionsTaken:  []api.ActionTaken{},
				JourneyLogDir: "",
			},
			Parameters: map[string]string{},
		},
		"no_journey": {Context: fullRequest().Context, Parameters: map[string]string{}},
		"gpu_target": {
			Context: api.RecoveryContext{
				Action:  "gpu-reset",
				Node:    api.NodeIdentity{InstanceName: "a4x-node-01", Zone: "us-central1-a"},
				Targets: []api.TargetEntity{{Kind: api.TargetGPU, UUID: "GPU-1111"}},
			},
			Parameters: map[string]string{},
		},
	} {
		data, err := json.Marshal(api.RequestEnvelope{SchemaVersion: api.RecoveryPluginSchemaVersion, Request: req})
		if err != nil {
			t.Fatalf("marshal %s: %v", name, err)
		}
		validateJSON(t, s, "request envelope "+name, data)
	}
}

// TestRequestExample_DecodesStrictly: the published example decodes into the
// Go types with DisallowUnknownFields, so a schema field the types do not
// know fails here, and re-encodes to a document that still validates.
func TestRequestExample_DecodesStrictly(t *testing.T) {
	data := schemaFile(t, "examples/recovery_plugin_request.json")
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var env api.RequestEnvelope
	if err := dec.Decode(&env); err != nil {
		t.Fatalf("examples/recovery_plugin_request.json does not decode into RequestEnvelope: %v", err)
	}
	if env.SchemaVersion != api.RecoveryPluginSchemaVersion || env.Request == nil || env.Request.Journey == nil {
		t.Fatalf("decoded example = %+v, want schema_version %q with a request and a journey", env, api.RecoveryPluginSchemaVersion)
	}
	if len(env.Request.Journey.Failures) == 0 || len(env.Request.Journey.Diagnosis) == 0 {
		t.Errorf("decoded example has %d failures and %d diagnosis entries, want both non-empty", len(env.Request.Journey.Failures), len(env.Request.Journey.Diagnosis))
	}
	out, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	validateJSON(t, compileSchema(t, "recovery_plugin_request.v1.schema.json"), "re-encoded example", out)
}

// TestResponseEnvelopes_MatchSchema: what the adapter parses on stdout — the
// published response and error examples and what the fake plugin actually
// writes in ok and error mode — validates against
// recovery_plugin_response.v1.schema.json and decodes strictly.
func TestResponseEnvelopes_MatchSchema(t *testing.T) {
	s := compileSchema(t, "recovery_plugin_response.v1.schema.json")
	for _, ex := range []string{"examples/recovery_plugin_response.json", "examples/recovery_plugin_error.json"} {
		data := schemaFile(t, ex)
		validateJSON(t, s, ex, data)
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.DisallowUnknownFields()
		var env api.ResponseEnvelope
		if err := dec.Decode(&env); err != nil {
			t.Errorf("%s does not decode into ResponseEnvelope: %v", ex, err)
		}
	}
	// What the adapter encodes back out for a success is schema-valid too.
	ok, err := json.Marshal(api.ResponseEnvelope{SchemaVersion: api.RecoveryPluginSchemaVersion, Response: &api.RecoveryPluginResponse{Command: "fake-plugin-command"}})
	if err != nil {
		t.Fatal(err)
	}
	validateJSON(t, s, "success envelope", ok)
	failed, err := json.Marshal(api.ResponseEnvelope{SchemaVersion: api.RecoveryPluginSchemaVersion, Error: &api.PluginError{Reason: "bad params"}})
	if err != nil {
		t.Fatal(err)
	}
	validateJSON(t, s, "error envelope", failed)
}
