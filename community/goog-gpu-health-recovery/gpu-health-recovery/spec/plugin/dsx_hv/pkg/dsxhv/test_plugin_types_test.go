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

package dsxhv

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// TestCheckedInTypesMatchSchemas fails when test_plugin_types.go diverges from
// what go-jsonschema generates from the current spec/schema/ test-plugin
// schemas (i.e. a schema changed without regenerating, or the file was
// hand-edited).
func TestCheckedInTypesMatchSchemas(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping codegen drift check in -short mode")
	}

	outPath := filepath.Join(t.TempDir(), "test_plugin_types.go")
	schemaDir := filepath.Join("..", "..", "..", "..", "schema")

	cmd := exec.Command(
		"go", "tool", "github.com/atombender/go-jsonschema",
		"--struct-name-from-title",
		"--tags=json",
		"--only-models",
		"--disable-omitempty",
		"--capitalization=ID",
		"--capitalization=UUID",
		"--capitalization=GPU",
		"--package=dsxhv",
		"--output="+outPath,
		filepath.Join(schemaDir, "test_plugin_request.v1.schema.json"),
		filepath.Join(schemaDir, "test_plugin_response.v1.schema.json"),
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("run go-jsonschema: %v\n%s", err, out)
	}

	gotBytes, err := os.ReadFile("test_plugin_types.go")
	if err != nil {
		t.Fatalf("read checked-in test_plugin_types.go: %v", err)
	}
	wantBytes, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read generated test_plugin_types.go: %v", err)
	}

	// Ignore any leading license header before "// Code generated " so the
	// Apache 2.0 header on test_plugin_types.go does not trigger a false diff.
	got := stripBeforeGeneratedMarker(string(gotBytes))
	want := string(wantBytes)

	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("test_plugin_types.go is out of date with spec/schema/ (-generated +checked-in):\n%s\n"+
			"Regenerate it:\n"+
			"  go generate ./spec/plugin/dsx_hv/pkg/dsxhv", diff)
	}
}

func stripBeforeGeneratedMarker(s string) string {
	const marker = "// Code generated "
	if idx := strings.Index(s, marker); idx >= 0 {
		return s[idx:]
	}
	return s
}
