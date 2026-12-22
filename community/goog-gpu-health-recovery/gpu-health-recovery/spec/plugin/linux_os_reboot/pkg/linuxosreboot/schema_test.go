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
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/santhosh-tekuri/jsonschema/v5"
)

// This file checks the plugin against the shared JSON Schemas of the
// engine/plugin wire contracts in spec/schema, which are the source of truth
// for the JSON the engine and the plugins exchange. A schema change that the
// plugin's own copy of the wire types does not follow fails these tests.

// The schema files under spec/schema.
const (
	schemaRecoveryPluginRequest  = "recovery_plugin_request.v1.schema.json"
	schemaRecoveryPluginResponse = "recovery_plugin_response.v1.schema.json"
)

// readSchemaFile returns the content of the file rel under spec/schema.
func readSchemaFile(t *testing.T, rel string) []byte {
	t.Helper()
	path := filepath.Join("..", "..", "..", "..", "schema", rel)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("os.ReadFile(%q) failed: %v", path, err)
	}
	return data
}

// compileSchema compiles the schema file name from the module-relative
// spec/schema directory.
func compileSchema(t *testing.T, name string) *jsonschema.Schema {
	t.Helper()
	data := readSchemaFile(t, name)
	c := jsonschema.NewCompiler()
	c.Draft = jsonschema.Draft2020
	url := "file:///schemas/" + name
	if err := c.AddResource(url, bytes.NewReader(data)); err != nil {
		t.Fatalf("adding schema %s failed: %v", name, err)
	}
	schema, err := c.Compile(url)
	if err != nil {
		t.Fatalf("compiling schema %s failed: %v", name, err)
	}
	return schema
}

// validateAgainstSchema returns nil if document, which must be exactly one
// JSON document, is valid against the schema file name.
func validateAgainstSchema(t *testing.T, name, document string) error {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(document))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("%q is not a JSON document: %v", document, err)
	}
	if dec.More() {
		t.Fatalf("%q holds more than one JSON document", document)
	}
	return compileSchema(t, name).Validate(v)
}

// TestSchema_Output checks that every envelope the plugin writes is valid
// against the response schema.
func TestSchema_Output(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		stdin    string
		wantCode int
	}{
		{name: "response", stdin: canonicalRequest, wantCode: 0},
		{name: "response_with_arguments", args: []string{"execute"}, stdin: canonicalRequest, wantCode: 0},
		{name: "response_with_parameters", stdin: requestWithParameters(`{"source":"mds"}`), wantCode: 0},
		{name: "empty_stdin", stdin: ``, wantCode: 1},
		{name: "malformed_request", stdin: `{`, wantCode: 1},
		{name: "oversized_request", stdin: canonicalRequest + strings.Repeat(" ", maxRequestBytes), wantCode: 1},
		{name: "envelope_not_an_object", stdin: `[]`, wantCode: 1},
		{name: "wrong_type", stdin: requestWithContext(`[]`), wantCode: 1},
		{name: "unsupported_schema_version", stdin: `{"schema_version":"v2"}`, wantCode: 1},
		{name: "request_missing", stdin: `{"schema_version":"v1"}`, wantCode: 1},
		{name: "context_missing", stdin: requestWith(`{}`), wantCode: 1},
		{name: "unsupported_action", stdin: requestWithContext(`{"action":"report-faulty-host","targets":[{"kind":"NODE"}]}`), wantCode: 1},
		{name: "hostile_value_in_reason", stdin: requestWithContext(`{"action":"a\"b\\c\n\u0000<d>","targets":[{"kind":"NODE"}]}`), wantCode: 1},
		{name: "capped_reason", stdin: requestWithContext(`{"action":"` + strings.Repeat("€", 5000) + `"}`), wantCode: 1},
		{name: "invalid_targets", stdin: requestWithTargets(`[]`), wantCode: 1},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := runPlugin(tc.args, tc.stdin)

			if got.code != tc.wantCode {
				t.Errorf("Run(%q) with stdin %.200q = %d, want %d", tc.args, tc.stdin, got.code, tc.wantCode)
			}
			if err := validateAgainstSchema(t, schemaRecoveryPluginResponse, got.stdout); err != nil {
				t.Errorf("Run(%q) with stdin %.200q wrote %.200q, which does not match %s: %v", tc.args, tc.stdin, got.stdout, schemaRecoveryPluginResponse, err)
			}
		})
	}
}

// TestSchema_CanonicalRequestsAreValid checks that the requests the unit tests
// build on are requests the engine may send.
func TestSchema_CanonicalRequestsAreValid(t *testing.T) {
	tests := []struct {
		name    string
		request string
	}{
		{name: "canonical", request: canonicalRequest},
		{name: "with_parameters", request: requestWithParameters(`{"source":"mds"}`)},
		{name: "with_boot_id", request: requestWithContext(`{"action":"reboot-os","node":{"instance_name":"a4x-node-01","zone":"us-central1-a","boot_id":"0f8e7d6c-0000-0000-0000-000000000000"},"targets":[{"kind":"NODE"}]}`)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateAgainstSchema(t, schemaRecoveryPluginRequest, tc.request); err != nil {
				t.Errorf("%s does not match %s: %v", tc.request, schemaRecoveryPluginRequest, err)
			}
			got := runPlugin(nil, tc.request)
			if got.code != 0 {
				t.Errorf("Run() with stdin %s = %d, want 0 (stdout %q)", tc.request, got.code, got.stdout)
			}
		})
	}
}

// schemaProperty is the part of a JSON Schema property definition that
// TestSchema_RequestFieldsThePluginReads reads.
type schemaProperty struct {
	Type  string   `json:"type"`
	Const string   `json:"const"`
	Enum  []string `json:"enum"`
	Ref   string   `json:"$ref"`
}

// requestSchema is the part of the request schema that
// TestSchema_RequestFieldsThePluginReads reads.
type requestSchema struct {
	Properties map[string]schemaProperty `json:"properties"`
	Defs       map[string]struct {
		Properties map[string]schemaProperty `json:"properties"`
	} `json:"$defs"`
}

// TestSchema_RequestFieldsThePluginReads checks the plugin's copy of the
// request contract against the request schema: every field the plugin reads
// must be a property of the schema, with the JSON type the plugin decodes it
// as, and the values the plugin requires must be values the schema allows.
func TestSchema_RequestFieldsThePluginReads(t *testing.T) {
	var schema requestSchema
	if err := json.Unmarshal(readSchemaFile(t, schemaRecoveryPluginRequest), &schema); err != nil {
		t.Fatalf("decoding %s failed: %v", schemaRecoveryPluginRequest, err)
	}

	got := map[string]schemaProperty{
		"schema_version":                  schema.Properties[keySchemaVersion],
		"request":                         schema.Properties[keyRequest],
		"request.context":                 schema.Defs["request"].Properties[keyContext],
		"request.parameters":              schema.Defs["request"].Properties[keyParameters],
		"request.context.action":          schema.Defs["context"].Properties[keyAction],
		"request.context.targets":         schema.Defs["context"].Properties[keyTargets],
		"request.context.targets[].kind":  schema.Defs["target"].Properties[keyKind],
		"request.context.targets[].items": {Ref: targetsItemsRef(t)},
	}
	want := map[string]schemaProperty{
		"schema_version":                  {Const: schemaVersion},
		"request":                         {Ref: "#/$defs/request"},
		"request.context":                 {Ref: "#/$defs/context"},
		"request.parameters":              {Type: "object"},
		"request.context.action":          {Type: "string"},
		"request.context.targets":         {Type: "array"},
		"request.context.targets[].kind":  {Enum: []string{targetKindNode, "GPU"}},
		"request.context.targets[].items": {Ref: "#/$defs/target"},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("%s defines the fields the plugin reads differently than the plugin decodes them (-plugin +schema):\n%s", schemaRecoveryPluginRequest, diff)
	}
}

// targetsItemsRef returns the $ref of the items of context.targets in the
// request schema.
func targetsItemsRef(t *testing.T) string {
	t.Helper()
	var schema struct {
		Defs struct {
			Context struct {
				Properties struct {
					Targets struct {
						Items schemaProperty `json:"items"`
					} `json:"targets"`
				} `json:"properties"`
			} `json:"context"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(readSchemaFile(t, schemaRecoveryPluginRequest), &schema); err != nil {
		t.Fatalf("decoding %s failed: %v", schemaRecoveryPluginRequest, err)
	}
	return schema.Defs.Context.Properties.Targets.Items.Ref
}

// TestSchema_ExamplesDecode decodes the shared example documents with the
// plugin's own types.
func TestSchema_ExamplesDecode(t *testing.T) {
	t.Run("request", func(t *testing.T) {
		example := readSchemaFile(t, "examples/recovery_plugin_request.json")

		got, err := decodeRequest(example)

		if err != nil {
			t.Fatalf("decodeRequest(%s) failed: %v", example, err)
		}
		// The example is a request for another plugin's action.
		want := &request{hasRequest: true, hasContext: true, action: "report-faulty-host", targetKinds: []string{"NODE"}, paramKeys: []string{"source"}}
		if diff := cmp.Diff(want, got, cmp.AllowUnexported(request{})); diff != "" {
			t.Errorf("decodeRequest(%s) mismatch (-want +got):\n%s", example, diff)
		}
	})

	t.Run("response", func(t *testing.T) {
		example := readSchemaFile(t, "examples/recovery_plugin_response.json")
		dec := json.NewDecoder(bytes.NewReader(example))
		dec.DisallowUnknownFields()

		var got responseEnvelope
		err := dec.Decode(&got)

		if err != nil {
			t.Fatalf("decoding %s as responseEnvelope failed: %v", example, err)
		}
		if got.SchemaVersion != schemaVersion || got.Response == nil || got.Response.Command == "" || got.Error != nil {
			t.Errorf("decoding %s = %+v, want schema version %q and only a response with a command", example, got, schemaVersion)
		}
	})

	t.Run("error", func(t *testing.T) {
		example := readSchemaFile(t, "examples/recovery_plugin_error.json")
		dec := json.NewDecoder(bytes.NewReader(example))
		dec.DisallowUnknownFields()

		var got responseEnvelope
		err := dec.Decode(&got)

		if err != nil {
			t.Fatalf("decoding %s as responseEnvelope failed: %v", example, err)
		}
		if got.SchemaVersion != schemaVersion || got.Error == nil || got.Error.Reason == "" || got.Response != nil {
			t.Errorf("decoding %s = %+v, want schema version %q and only an error with a reason", example, got, schemaVersion)
		}
	})
}
