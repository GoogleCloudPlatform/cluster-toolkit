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

package engine_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/engine"
)

// These tests keep the spec loader and spec/schema/ in agreement: the schema
// and ParseSpec must accept the same apiVersion, and the example spec that
// the schema documents must load.

const specExampleFile = "examples/health_recovery_spec.yaml"

// readSpecSchemaFile returns the content of a file under spec/schema/.
func readSpecSchemaFile(t *testing.T, rel string) []byte {
	t.Helper()
	p := filepath.Join("..", "..", "..", "spec", "schema", rel)
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("reading %s: %v", rel, err)
	}
	return data
}

// TestSpecSchema_APIVersionMatchesParseSpec checks that the spec schema pins
// apiVersion to the one value ParseSpec accepts.
func TestSpecSchema_APIVersionMatchesParseSpec(t *testing.T) {
	var schema struct {
		Properties struct {
			APIVersion struct {
				Const *string `json:"const"`
			} `json:"apiVersion"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(readSpecSchemaFile(t, detSpecSchemaFile), &schema); err != nil {
		t.Fatalf("decoding %s: %v", detSpecSchemaFile, err)
	}
	got := schema.Properties.APIVersion.Const
	if got == nil {
		t.Fatalf("%s: properties.apiVersion has no const, want const %q", detSpecSchemaFile, engine.SpecAPIVersion)
	}
	if *got != engine.SpecAPIVersion {
		t.Errorf("%s: properties.apiVersion.const = %q, want engine.SpecAPIVersion %q", detSpecSchemaFile, *got, engine.SpecAPIVersion)
	}
}

// TestSpecExample_ParseSpecAccepts checks that ParseSpec accepts the example
// spec. spec/schema/schema_test.go checks the same file against the schema.
func TestSpecExample_ParseSpecAccepts(t *testing.T) {
	data := readSpecSchemaFile(t, specExampleFile)

	spec, err := engine.ParseSpec(data)
	if err != nil {
		t.Fatalf("ParseSpec(%s) failed: %v", specExampleFile, err)
	}
	if spec.APIVersion != engine.SpecAPIVersion {
		t.Errorf("ParseSpec(%s).APIVersion = %q, want %q", specExampleFile, spec.APIVersion, engine.SpecAPIVersion)
	}
}
