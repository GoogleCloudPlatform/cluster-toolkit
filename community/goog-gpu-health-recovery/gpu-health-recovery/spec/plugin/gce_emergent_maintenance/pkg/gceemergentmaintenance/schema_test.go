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

package gceemergentmaintenance

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/santhosh-tekuri/jsonschema/v5"
)

// This file checks the plugin against the shared JSON Schemas of the
// engine/plugin wire contracts in spec/schema, which are the source of truth
// for the JSON the engines and plugins exchange.

// The schema files under spec/schema.
const (
	schemaTestPluginRequest = "test_plugin_request.v1.schema.json"
	// schemaTestPluginResponse is the envelope the check subcommand writes,
	// with a response or an error body.
	schemaTestPluginResponse     = "test_plugin_response.v1.schema.json"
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

// compileSchema compiles the schema file name from spec/schema.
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
	dec := json.NewDecoder(bytes.NewReader([]byte(document)))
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

// assertMatchesSchema reports an error if document is not valid against the
// schema file name.
func assertMatchesSchema(t *testing.T, name, document string) {
	t.Helper()
	if err := validateAgainstSchema(t, name, document); err != nil {
		t.Errorf("%s does not match %s: %v", document, name, err)
	}
}

func TestSchema_CanonicalRequestsAreValid(t *testing.T) {
	tests := []struct {
		name    string
		request string
	}{
		{name: "mds", request: requestMDS},
		{name: "file", request: requestFile},
		{name: "no_params", request: checkEnvelope(`{"test_id":"emergent-maintenance-check","params":{}}`)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assertMatchesSchema(t, schemaTestPluginRequest, tc.request)
		})
	}
}

// TestSchema_RequestsTheSchemaRejects checks that the plugin never accepts a
// request that the request schema rejects.
func TestSchema_RequestsTheSchemaRejects(t *testing.T) {
	tests := []struct {
		name    string
		request string
	}{
		{name: "not_an_object", request: `[]`},
		{name: "empty_object", request: `{}`},
		{name: "request_without_envelope", request: `{"test_id":"emergent-maintenance-check","params":{}}`},
		{name: "schema_version_missing", request: `{"request":{"test_id":"emergent-maintenance-check","params":{}}}`},
		{name: "schema_version_null", request: `{"schema_version":null,"request":{"test_id":"emergent-maintenance-check","params":{}}}`},
		{name: "schema_version_number", request: `{"schema_version":1,"request":{"test_id":"emergent-maintenance-check","params":{}}}`},
		{name: "schema_version_newer", request: `{"schema_version":"v2","request":{"test_id":"emergent-maintenance-check","params":{}}}`},
		{name: "request_missing", request: `{"schema_version":"v1"}`},
		{name: "request_null", request: `{"schema_version":"v1","request":null}`},
		{name: "request_array", request: checkEnvelope(`[]`)},
		{name: "test_id_missing", request: checkEnvelope(`{"params":{}}`)},
		{name: "test_id_null", request: checkEnvelope(`{"test_id":null,"params":{}}`)},
		{name: "test_id_empty", request: checkEnvelope(`{"test_id":"","params":{}}`)},
		{name: "test_id_number", request: checkEnvelope(`{"test_id":123,"params":{}}`)},
		{name: "params_missing", request: checkEnvelope(`{"test_id":"emergent-maintenance-check"}`)},
		{name: "params_null", request: checkEnvelope(`{"test_id":"emergent-maintenance-check","params":null}`)},
		{name: "params_array", request: checkEnvelope(`{"test_id":"emergent-maintenance-check","params":[]}`)},
		{name: "params_source_number", request: checkEnvelope(`{"test_id":"emergent-maintenance-check","params":{"source":1}}`)},
		{name: "params_source_null", request: checkEnvelope(`{"test_id":"emergent-maintenance-check","params":{"source":null}}`)},
		{name: "params_other_key_number", request: checkEnvelope(`{"test_id":"emergent-maintenance-check","params":{"source":"mds","count":3}}`)},
		{name: "params_other_key_null", request: checkEnvelope(`{"test_id":"emergent-maintenance-check","params":{"future":null}}`)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateAgainstSchema(t, schemaTestPluginRequest, tc.request); err == nil {
				t.Fatalf("%s is valid against %s, want the schema to reject it", tc.request, schemaTestPluginRequest)
			}
			mds := startFakeMDS(t, respond(http.StatusOK, payloadEmergentPending))
			cfg := writeConfig(t, map[string]string{"metadata_host": mds.host()})

			got := runPlugin(context.Background(), []string{"check"}, tc.request, cfg)

			if got.code != 1 {
				t.Errorf("check exit code = %d, want 1 (stdout %q)", got.code, got.stdout)
			}
			assertMatchesSchema(t, schemaTestPluginResponse, got.stdout)
			if n := mds.requestCount(); n != 0 {
				t.Errorf("check sent %d metadata requests, want 0", n)
			}
		})
	}
}

// TestSchema_UnknownRequestFieldsAreIgnored checks the request schema's rule
// that plugins ignore fields they don't know, at every level.
func TestSchema_UnknownRequestFieldsAreIgnored(t *testing.T) {
	tests := []struct {
		name    string
		request string
	}{
		{name: "in_the_envelope", request: `{"schema_version":"v1","request":{"test_id":"emergent-maintenance-check","params":{"source":"mds"}},"future_field":{"a":1}}`},
		{name: "in_the_request", request: checkEnvelope(`{"test_id":"emergent-maintenance-check","params":{"source":"mds"},"future_field":{"a":1}}`)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assertMatchesSchema(t, schemaTestPluginRequest, tc.request)
			mds := startFakeMDS(t, respond(http.StatusOK, payloadEmergentPending))
			cfg := writeConfig(t, map[string]string{"metadata_host": mds.host()})

			got := runPlugin(context.Background(), []string{"check"}, tc.request, cfg)

			if got.code != 0 {
				t.Errorf("check(%s) exit code = %d, want 0 (stdout %q)", tc.request, got.code, got.stdout)
			}
			assertMatchesSchema(t, schemaTestPluginResponse, got.stdout)
		})
	}
}

func TestSchema_CheckResponses(t *testing.T) {
	tests := []struct {
		name string
		// request is the stdin content.
		request string
		// handler answers the metadata requests.
		handler http.HandlerFunc
		// file is the content of the em_file_path file.
		file string
	}{
		{name: "mds_emergent_pending", request: requestMDS, handler: respond(http.StatusOK, payloadEmergentPending)},
		{name: "mds_scheduled_ongoing", request: requestMDS, handler: respond(http.StatusOK, `{"maintenance_status":"ONGOING","type":"SCHEDULED","can_reschedule":false}`)},
		{name: "mds_none", request: requestMDS, handler: respond(http.StatusOK, `"NONE"`)},
		{name: "mds_no_notifications_503", request: requestMDS, handler: respond(http.StatusServiceUnavailable, payloadNoNotifications)},
		{name: "file_object", request: requestFile, file: `{"upcoming_maintenance":{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":true}}`},
		{name: "file_string", request: requestFile, file: `{"upcoming_maintenance":"NONE"}`},
		{name: "file_key_omitted", request: requestFile, file: `{}`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			handler := tc.handler
			if handler == nil {
				handler = respond(http.StatusInternalServerError, "")
			}
			mds := startFakeMDS(t, handler)
			cfg := writeConfig(t, map[string]string{
				"metadata_host": mds.host(),
				"em_file_path":  writeTempFile(t, tc.file),
			})

			got := runPlugin(context.Background(), []string{"check"}, tc.request, cfg)

			if got.code != 0 {
				t.Errorf("check exit code = %d, want 0 (stdout %q, stderr %q)", got.code, got.stdout, got.stderr)
			}
			assertMatchesSchema(t, schemaTestPluginResponse, got.stdout)
		})
	}
}

func TestSchema_CheckErrors(t *testing.T) {
	tests := []struct {
		name string
		// args are the CLI arguments.
		args []string
		// request is the stdin content.
		request string
		// handler answers the metadata requests.
		handler http.HandlerFunc
		// config overrides the plugin config, which otherwise points at the
		// fake metadata server and a valid file.
		config map[string]string
	}{
		{name: "no_arguments", args: nil, request: requestMDS},
		{name: "unknown_subcommand", args: []string{"foo"}, request: requestMDS},
		{name: "extra_argument", args: []string{"check", "extra"}, request: requestMDS},
		{name: "empty_stdin", args: []string{"check"}, request: ``},
		{name: "malformed_request", args: []string{"check"}, request: `}`},
		{name: "unknown_test_id", args: []string{"check"}, request: checkEnvelope(`{"test_id":"dsx-hv-passive-check","params":{}}`)},
		{name: "unsupported_source", args: []string{"check"}, request: checkEnvelope(`{"test_id":"emergent-maintenance-check","params":{"source":"gke-k8s-api"}}`)},
		{name: "invalid_metadata_host", args: []string{"check"}, request: requestMDS, config: map[string]string{"metadata_host": "https://169.254.169.254"}},
		{name: "invalid_plugin_config", args: []string{"check"}, request: requestMDS, config: map[string]string{"extra": "1"}},
		{name: "file_path_unset", args: []string{"check"}, request: requestFile, config: map[string]string{}},
		{name: "file_missing", args: []string{"check"}, request: requestFile, config: map[string]string{"em_file_path": filepath.Join(t.TempDir(), "missing.json")}},
		{name: "file_unparseable", args: []string{"check"}, request: requestFile, config: map[string]string{"em_file_path": writeTempFile(t, `{"upcoming_maintenance":5}`)}},
		{name: "mds_persistent_404", args: []string{"check"}, request: requestMDS, handler: respond(http.StatusNotFound, "")},
		{name: "mds_error_with_body", args: []string{"check"}, request: requestMDS, handler: respond(http.StatusInternalServerError, "<html>\"oops\"</html>")},
		{name: "mds_unparseable_payload", args: []string{"check"}, request: requestMDS, handler: respond(http.StatusOK, `{"maintenance_status":"UNKNOWN"}`)},
		{name: "mds_empty_body", args: []string{"check"}, request: requestMDS, handler: respond(http.StatusOK, "")},
		{name: "mds_invalid_utf8_body", args: []string{"check"}, request: requestMDS, handler: respond(http.StatusOK, "\xff\xfe")},
		{name: "mds_connection_closed", args: []string{"check"}, request: requestMDS, handler: closeConnection},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			handler := tc.handler
			if handler == nil {
				handler = respond(http.StatusOK, payloadEmergentPending)
			}
			mds := startFakeMDS(t, handler)
			config := tc.config
			if config == nil {
				config = map[string]string{
					"metadata_host": mds.host(),
					"em_file_path":  writeTempFile(t, `{"upcoming_maintenance":"NONE"}`),
				}
			}
			cfg := writeConfig(t, config)

			got := runPlugin(context.Background(), tc.args, tc.request, cfg)

			if got.code != 1 {
				t.Errorf("exit code = %d, want 1 (stdout %q, stderr %q)", got.code, got.stdout, got.stderr)
			}
			assertMatchesSchema(t, schemaTestPluginResponse, got.stdout)
		})
	}
}

func TestSchema_ExecuteOutput(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		stdin    string
		wantCode int
	}{
		{name: "response", args: []string{"execute"}, stdin: recoveryRequestNode, wantCode: 0},
		{name: "invalid_request", args: []string{"execute"}, stdin: recoveryRequestWithNode(`{}`), wantCode: 1},
		{name: "malformed_request", args: []string{"execute"}, stdin: `{`, wantCode: 1},
		{name: "hostile_value_in_reason", args: []string{"execute"}, stdin: recoveryRequestWithNode(`{"instance_name":"a\"b\\c\n\u0000<d>","zone":"us-central1-a"}`), wantCode: 1},
		{name: "extra_argument", args: []string{"execute", "extra"}, stdin: recoveryRequestNode, wantCode: 1},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := runPlugin(context.Background(), tc.args, tc.stdin, noConfig(t))

			if got.code != tc.wantCode {
				t.Errorf("Run(%q) = %d, want %d (stdout %q)", tc.args, got.code, tc.wantCode, got.stdout)
			}
			assertMatchesSchema(t, schemaRecoveryPluginResponse, got.stdout)
		})
	}
}

// The tests below check the Go wire types themselves, field by field, rather
// than documents the plugin happened to write.

// jsonField describes how encoding/json treats one exported struct field.
type jsonField struct {
	// omitEmpty reports whether the field's tag has the omitempty option.
	omitEmpty bool
	// jsonType is the JSON Schema type the field is written as.
	jsonType string
}

// jsonFields returns the JSON keys of the struct type typ. Unexported fields
// have no key.
func jsonFields(t *testing.T, typ reflect.Type) map[string]jsonField {
	t.Helper()
	fields := map[string]jsonField{}
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		if !f.IsExported() {
			continue
		}
		tag, ok := f.Tag.Lookup("json")
		if !ok {
			t.Fatalf("%s.%s has no json tag", typ.Name(), f.Name)
		}
		name, options, _ := strings.Cut(tag, ",")
		fieldType := f.Type
		if fieldType.Kind() == reflect.Pointer {
			fieldType = fieldType.Elem()
		}
		var jsonType string
		switch fieldType.Kind() {
		case reflect.String:
			jsonType = "string"
		case reflect.Slice:
			jsonType = "array"
		case reflect.Map, reflect.Struct:
			jsonType = "object"
		default:
			t.Fatalf("%s.%s has kind %s, which this test does not map to a JSON type", typ.Name(), f.Name, fieldType.Kind())
		}
		fields[name] = jsonField{omitEmpty: options == "omitempty", jsonType: jsonType}
	}
	return fields
}

// objectSchema is the part of a JSON Schema object definition that the type
// tests read.
type objectSchema struct {
	Required   []string `json:"required"`
	Properties map[string]struct {
		Type string `json:"type"`
	} `json:"properties"`
}

// loadObjectSchema returns the object definition at path, a sequence of keys
// from the root of the schema file name.
func loadObjectSchema(t *testing.T, name string, path ...string) objectSchema {
	t.Helper()
	raw := json.RawMessage(readSchemaFile(t, name))
	for _, key := range path {
		var object map[string]json.RawMessage
		if err := json.Unmarshal(raw, &object); err != nil {
			t.Fatalf("%s: decoding the object before %q failed: %v", name, key, err)
		}
		next, ok := object[key]
		if !ok {
			t.Fatalf("%s has no %q under %v", name, key, path)
		}
		raw = next
	}
	var schema objectSchema
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatalf("%s: decoding the definition at %v failed: %v", name, path, err)
	}
	return schema
}

func TestSchema_WireTypeFields(t *testing.T) {
	tests := []struct {
		name string
		// typ is the Go wire type.
		typ reflect.Type
		// schema and path locate the object definition typ implements.
		schema string
		path   []string
		// notImplemented lists the schema properties typ leaves out on
		// purpose.
		notImplemented []string
	}{
		{name: "testRequestEnvelope", typ: reflect.TypeOf(testRequestEnvelope{}), schema: schemaTestPluginRequest},
		{name: "testPluginRequest", typ: reflect.TypeOf(testPluginRequest{}), schema: schemaTestPluginRequest, path: []string{"$defs", "request"}},
		{name: "testPluginEnvelope", typ: reflect.TypeOf(testPluginEnvelope{}), schema: schemaTestPluginResponse},
		{name: "testPluginResponse", typ: reflect.TypeOf(testPluginResponse{}), schema: schemaTestPluginResponse, path: []string{"$defs", "response"}},
		{name: "measurement", typ: reflect.TypeOf(measurement{}), schema: schemaTestPluginResponse, path: []string{"$defs", "measurement"}},
		{
			name: "entity", typ: reflect.TypeOf(entity{}), schema: schemaTestPluginResponse, path: []string{"$defs", "entity"},
			// The plugin only reports on the node.
			notImplemented: []string{"gpu"},
		},
		{name: "nodeRef", typ: reflect.TypeOf(nodeRef{}), schema: schemaTestPluginResponse, path: []string{"$defs", "entity", "properties", "node"}},
		{name: "testPluginError", typ: reflect.TypeOf(testPluginError{}), schema: schemaTestPluginResponse, path: []string{"$defs", "error"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			schema := loadObjectSchema(t, tc.schema, tc.path...)
			fields := jsonFields(t, tc.typ)
			assertWireTypeKeys(t, tc.name, fields, schema, tc.notImplemented)
			assertWireTypeFieldAttrs(t, tc.name, fields, schema)
		})
	}
}

// assertWireTypeKeys checks that a Go wire type's JSON keys (plus intentional
// omissions) match the schema's properties.
func assertWireTypeKeys(t *testing.T, name string, fields map[string]jsonField, schema objectSchema, notImplemented []string) {
	t.Helper()
	var gotKeys []string
	for key := range fields {
		gotKeys = append(gotKeys, key)
	}
	gotKeys = append(gotKeys, notImplemented...)
	sort.Strings(gotKeys)
	var wantKeys []string
	for key := range schema.Properties {
		wantKeys = append(wantKeys, key)
	}
	sort.Strings(wantKeys)
	if diff := cmp.Diff(wantKeys, gotKeys); diff != "" {
		t.Errorf("JSON keys of %s, with the properties it leaves out, differ from the schema's properties (-schema +type):\n%s", name, diff)
	}
}

// assertWireTypeFieldAttrs checks requiredness, omitempty tags, and JSON types
// of a Go wire type's fields against the schema.
func assertWireTypeFieldAttrs(t *testing.T, name string, fields map[string]jsonField, schema objectSchema) {
	t.Helper()
	required := map[string]bool{}
	for _, key := range schema.Required {
		required[key] = true
		if _, ok := fields[key]; !ok {
			t.Errorf("%s has no field for the required property %q", name, key)
		}
	}
	for key, field := range fields {
		if required[key] && field.omitEmpty {
			t.Errorf("%s omits the required property %q when it is empty", name, key)
		}
		if !required[key] && !field.omitEmpty {
			t.Errorf("%s always writes the optional property %q, want omitempty", name, key)
		}
		// A property without "type" (a const) accepts any Go type.
		if want := schema.Properties[key].Type; want != "" && field.jsonType != want {
			t.Errorf("%s writes %q as JSON type %q, the schema wants %q", name, key, field.jsonType, want)
		}
	}
}

func TestSchema_WireTypesMarshalToValidDocuments(t *testing.T) {
	nodeMeasurement := measurement{
		CheckID:  "emergent_maintenance_pending",
		Entity:   entity{Node: &nodeRef{}},
		Values:   map[string]any{"maintenance_status": "NONE", "can_reschedule": false},
		Messages: []string{},
	}
	failedMeasurement := measurement{
		CheckID:  "emergent_maintenance_pending",
		Entity:   entity{Node: &nodeRef{}},
		Error:    "could not read",
		Values:   map[string]any{},
		Messages: []string{"could not read"},
	}
	tests := []struct {
		name   string
		schema string
		value  any
	}{
		{
			name:   "response_with_one_measurement",
			schema: schemaTestPluginResponse,
			value: testPluginEnvelope{
				SchemaVersion: "v1",
				Response:      &testPluginResponse{PluginVersion: "gce-emergent-maintenance-plugin v0.1.0 (commit 1a2b3c4)", Measurements: []measurement{nodeMeasurement}, RawOutput: "{}"},
			},
		},
		{
			name:   "response_with_a_measurement_error",
			schema: schemaTestPluginResponse,
			value: testPluginEnvelope{
				SchemaVersion: "v1",
				Response:      &testPluginResponse{PluginVersion: "gce-emergent-maintenance-plugin v0.1.0 (commit 1a2b3c4)", Measurements: []measurement{failedMeasurement}, RawOutput: ""},
			},
		},
		{
			name:   "response_without_measurements",
			schema: schemaTestPluginResponse,
			value: testPluginEnvelope{
				SchemaVersion: "v1",
				Response:      &testPluginResponse{PluginVersion: "gce-emergent-maintenance-plugin v0.1.0 (commit 1a2b3c4)", Measurements: []measurement{}},
			},
		},
		{
			name:   "error",
			schema: schemaTestPluginResponse,
			value:  testPluginEnvelope{SchemaVersion: "v1", Error: &testPluginError{Reason: "reason", RawOutput: ""}},
		},
		{
			name:   "new_response",
			schema: schemaTestPluginResponse,
			value: testPluginEnvelope{
				SchemaVersion: testSchemaVersion,
				Response:      newResponse("mds", attempt{raw: "NONE", state: maintenanceState{status: "NONE"}}),
			},
		},
		{
			name:   "new_error",
			schema: schemaTestPluginResponse,
			value:  testPluginEnvelope{SchemaVersion: testSchemaVersion, Error: newError("reason", "file", "")},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			if err := writeJSON(&buf, tc.value); err != nil {
				t.Fatalf("writeJSON(%+v) failed: %v", tc.value, err)
			}

			assertMatchesSchema(t, tc.schema, buf.String())
		})
	}
}

// TestSchema_WireTypesTheSchemaRejects checks that the response schema rejects
// the envelopes the plugin must never write.
func TestSchema_WireTypesTheSchemaRejects(t *testing.T) {
	response := &testPluginResponse{PluginVersion: "gce-emergent-maintenance-plugin v0.1.0 (commit 1a2b3c4)", Measurements: []measurement{}}
	pluginErr := &testPluginError{Reason: "reason"}
	tests := []struct {
		name  string
		value any
	}{
		{name: "no_body", value: testPluginEnvelope{SchemaVersion: "v1"}},
		{name: "both_bodies", value: testPluginEnvelope{SchemaVersion: "v1", Response: response, Error: pluginErr}},
		{name: "other_schema_version", value: testPluginEnvelope{SchemaVersion: "v2", Error: pluginErr}},
		{name: "no_schema_version", value: testPluginEnvelope{Error: pluginErr}},
		{name: "empty_reason", value: testPluginEnvelope{SchemaVersion: "v1", Error: &testPluginError{}}},
		{name: "response_body_without_envelope", value: response},
		{name: "error_body_without_envelope", value: pluginErr},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			if err := writeJSON(&buf, tc.value); err != nil {
				t.Fatalf("writeJSON(%+v) failed: %v", tc.value, err)
			}

			if err := validateAgainstSchema(t, schemaTestPluginResponse, buf.String()); err == nil {
				t.Errorf("%s is valid against %s, want the schema to reject it", buf.String(), schemaTestPluginResponse)
			}
		})
	}
}

// TestSchema_ExamplesDecode decodes the shared example documents with the
// plugin's own types. The response example is left out: it reports on GPUs,
// which the plugin's entity type does not model.
func TestSchema_ExamplesDecode(t *testing.T) {
	t.Run("request", func(t *testing.T) {
		example := readSchemaFile(t, "examples/test_plugin_request.json")

		got, err := decodeRequest(bytes.NewReader(example))

		if err != nil {
			t.Fatalf("decodeRequest(%s) failed: %v", example, err)
		}
		want := &testPluginRequest{TestID: "dsx-hv-passive-check", Params: map[string]json.RawMessage{}}
		if diff := cmp.Diff(want, got, cmp.AllowUnexported(testPluginRequest{})); diff != "" {
			t.Errorf("decodeRequest(%s) mismatch (-want +got):\n%s", example, diff)
		}
	})

	t.Run("error", func(t *testing.T) {
		example := readSchemaFile(t, "examples/test_plugin_error.json")
		dec := json.NewDecoder(bytes.NewReader(example))
		dec.DisallowUnknownFields()

		var got testPluginEnvelope
		err := dec.Decode(&got)

		if err != nil {
			t.Fatalf("decoding %s as testPluginEnvelope failed: %v", example, err)
		}
		if got.SchemaVersion != "v1" || got.Response != nil || got.Error == nil {
			t.Fatalf("decoding %s = %+v, want schema_version %q and only an error", example, got, "v1")
		}
		if got.Error.Reason == "" || got.Error.RawOutput == "" {
			t.Errorf("decoding %s: error = %+v, want every field set", example, *got.Error)
		}
	})
}
