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
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v5"
)

// This file checks the plugin against the shared JSON Schemas of the
// engine/plugin wire contracts in spec/schema, which are the source of truth
// for the JSON the engine and the plugin exchange.

// The schema files under spec/schema.
const (
	schemaRecoveryPluginRequest  = "recovery_plugin_request.v1.schema.json"
	schemaRecoveryPluginResponse = "recovery_plugin_response.v1.schema.json"
	exampleRecoveryPluginRequest = "examples/recovery_plugin_request.json"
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

// assertMatchesSchema reports an error if document, which must be exactly one
// JSON document, is not valid against the schema file name.
func assertMatchesSchema(t *testing.T, name, document string) {
	t.Helper()
	c := jsonschema.NewCompiler()
	c.Draft = jsonschema.Draft2020
	url := "file:///schemas/" + name
	if err := c.AddResource(url, bytes.NewReader(readSchemaFile(t, name))); err != nil {
		t.Fatalf("adding schema %s failed: %v", name, err)
	}
	schema, err := c.Compile(url)
	if err != nil {
		t.Fatalf("compiling schema %s failed: %v", name, err)
	}
	dec := json.NewDecoder(bytes.NewReader([]byte(document)))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("%q is not a JSON document: %v", document, err)
	}
	if dec.More() {
		t.Fatalf("%q holds more than one JSON document", document)
	}
	if err := schema.Validate(v); err != nil {
		t.Errorf("%s is not valid against %s: %v", document, name, err)
	}
}

// TestSchema_CanonicalRequest keeps the canonical request fixture of these
// tests valid against the request schema.
func TestSchema_CanonicalRequest(t *testing.T) {
	assertMatchesSchema(t, schemaRecoveryPluginRequest, canonicalRequest)
}

// TestSchema_ExampleRequest runs the shared example request, which is a
// report-faulty-host request, through the plugin's own decoding and
// validation.
func TestSchema_ExampleRequest(t *testing.T) {
	example := readSchemaFile(t, exampleRecoveryPluginRequest)

	req := mustDecode(t, string(example))

	if got, want := len(req.Journey.Failures), 2; got != want {
		t.Errorf("decodeRequest(%s) has %d failures, want %d", example, got, want)
	}
	var w warnings
	got := faultBehaviors(req.Journey.Diagnosis, w.warnf)
	if len(got) != 2 || got[0] != "UNRECOVERABLE_GPU_ERROR" || got[1] != "PERFORMANCE" || len(w.lines) != 0 {
		t.Errorf("faultBehaviors() of the example = %q with warnings %q, want UNRECOVERABLE_GPU_ERROR then PERFORMANCE without warnings", got, w.lines)
	}
}

func TestSchema_Envelopes(t *testing.T) {
	t.Run("response", func(t *testing.T) {
		input := edited(t, func(e object) { journeyOf(e)["journey_log_dir"] = "" })

		got := runPlugin(input)

		if got.code != 0 {
			t.Fatalf("Run() = %d, want 0; stderr %q", got.code, got.stderr)
		}
		assertMatchesSchema(t, schemaRecoveryPluginResponse, got.stdout)
	})

	t.Run("error", func(t *testing.T) {
		got := runPlugin("{}")

		if got.code != 1 {
			t.Fatalf("Run() = %d, want 1; stderr %q", got.code, got.stderr)
		}
		assertMatchesSchema(t, schemaRecoveryPluginResponse, got.stdout)
	})
}
