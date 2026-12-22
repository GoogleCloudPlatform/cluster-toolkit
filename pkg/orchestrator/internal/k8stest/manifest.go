// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package k8stest

import (
	"encoding/json"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8syaml "sigs.k8s.io/yaml"
)

// SplitManifestDocs parses a multi-document YAML manifest into one map per document.
func SplitManifestDocs(t testing.TB, manifest string) []map[string]interface{} {
	t.Helper()
	var docs []map[string]interface{}
	for _, raw := range strings.Split(manifest, "\n---\n") {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		var doc map[string]interface{}
		if err := k8syaml.Unmarshal([]byte(raw), &doc); err != nil {
			t.Fatalf("generated manifest is not valid YAML: %v\n---\n%s", err, raw)
		}
		docs = append(docs, doc)
	}
	return docs
}

// FindDoc returns the first document of the given kind.
func FindDoc(t testing.TB, docs []map[string]interface{}, kind string) map[string]interface{} {
	t.Helper()
	for _, d := range docs {
		if k, _ := d["kind"].(string); k == kind {
			return d
		}
	}
	t.Fatalf("no %s document found in manifest", kind)
	return nil
}

// Nested returns the value at path in doc, failing the test if any key is missing.
func Nested(t testing.TB, doc map[string]interface{}, path ...string) interface{} {
	t.Helper()
	var cur interface{} = doc
	for _, p := range path {
		m, ok := cur.(map[string]interface{})
		if !ok {
			t.Fatalf("path %v: %q is not a map", path, p)
		}
		cur, ok = m[p]
		if !ok {
			t.Fatalf("path %v: key %q not found", path, p)
		}
	}
	return cur
}

// NestedString returns the string at path in doc, failing the test if it is missing or not a string.
func NestedString(t testing.TB, doc map[string]interface{}, path ...string) string {
	t.Helper()
	v := Nested(t, doc, path...)
	s, ok := v.(string)
	if !ok {
		t.Fatalf("path %v is %T, want string", path, v)
	}
	return s
}

// UnstructuredFromJSON decodes a JSON object into an Unstructured.
func UnstructuredFromJSON(t testing.TB, raw string) unstructured.Unstructured {
	t.Helper()
	var obj map[string]any
	if err := json.Unmarshal([]byte(raw), &obj); err != nil {
		t.Fatalf("UnstructuredFromJSON: %v", err)
	}
	return unstructured.Unstructured{Object: obj}
}
