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
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"testing"
	"unicode/utf8"

	"github.com/google/go-cmp/cmp"
)

// tokens returns the JSON tokens of data, numbers as json.Number, so two
// documents compare equal exactly when they are the same JSON value with the
// same key order and number literals.
func tokens(t *testing.T, data []byte) []json.Token {
	t.Helper()
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	var ts []json.Token
	for {
		tok, err := d.Token()
		if errors.Is(err, io.EOF) {
			return ts
		}
		if err != nil {
			t.Fatalf("tokens(%.200s): %v", data, err)
		}
		ts = append(ts, tok)
	}
}

// decodedRawOutput is a decoded raw_output, with node_verdict kept raw.
type decodedRawOutput struct {
	ToolInfo    toolInfo        `json:"tool_info"`
	NodeVerdict json.RawMessage `json:"node_verdict"`
}

// decodeRawOutput decodes a raw_output string, rejecting unknown keys.
func decodeRawOutput(t *testing.T, s string) decodedRawOutput {
	t.Helper()
	d := json.NewDecoder(bytes.NewReader([]byte(s)))
	d.DisallowUnknownFields()
	var w decodedRawOutput
	if err := d.Decode(&w); err != nil {
		t.Fatalf("raw_output %.200s: %v", s, err)
	}
	return w
}

func TestBuildRawOutputVerdict(t *testing.T) {
	// The checked-in outputs are embedded unmodified: same key order, exact
	// number literals, all vendor evaluation fields and gpu_compute_apps.
	for _, name := range []string{"v040_gb300_clean", "v040_gb300_all_fail", "v040_vr_clean"} {
		t.Run(name, func(t *testing.T) {
			stdout := readRepoFile(t, testdataDir+"/"+name+".json")
			s, err := buildRawOutput(stdout, true, verdictCatalogVersion(stdout), "v0.4.0")
			if err != nil {
				t.Fatalf("buildRawOutput() error = %v", err)
			}
			w := decodeRawOutput(t, s)
			if diff := cmp.Diff(tokens(t, stdout), tokens(t, w.NodeVerdict)); diff != "" {
				t.Errorf("node_verdict differs from stdout (-stdout +node_verdict):\n%s", diff)
			}
			if w.ToolInfo.CatalogVersion == "" || w.ToolInfo.BinaryVersion != "v0.4.0" {
				t.Errorf("tool_info = %+v, want the catalog version and binary_version v0.4.0", w.ToolInfo)
			}
		})
	}
}

func TestBuildRawOutputExactLiterals(t *testing.T) {
	// Key order, large integers, precise floats and HTML characters survive.
	stdout := []byte("{\n  \"z\": 1,\n  \"a\": 123456789012345678901234567890,\n  \"f\": 242.38600000000000001,\n  \"s\": \"<a&b>\"\n}\n")
	s, err := buildRawOutput(stdout, true, "dev", "")
	if err != nil {
		t.Fatalf("buildRawOutput() error = %v", err)
	}
	want := `{"tool_info":{"catalog_version":"dev","binary_version":""},"node_verdict":{"z":1,"a":123456789012345678901234567890,"f":242.38600000000000001,"s":"<a&b>"}}`
	if s != want {
		t.Errorf("buildRawOutput() = %s, want %s", s, want)
	}
}

func TestBuildRawOutputNoVerdict(t *testing.T) {
	for _, tc := range []struct {
		name    string
		stdout  string
		verdict bool
		// want is node_verdict as a Go value: a string, or nil for null.
		want any
	}{
		// No verdict keeps stdout as a JSON string, even when it is valid JSON.
		{name: "exit 2 with valid-looking JSON", stdout: `{"schema_version":"0.7"}`, want: `{"schema_version":"0.7"}`},
		{name: "invalid JSON", stdout: "not json\n", want: "not json\n"},
		{name: "invalid JSON flagged as verdict", stdout: `{"truncated"`, verdict: true, want: `{"truncated"`},
		// Empty stdout encodes as null.
		{name: "empty", stdout: "", want: nil},
		{name: "empty flagged as verdict", stdout: "", verdict: true, want: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := buildRawOutput([]byte(tc.stdout), tc.verdict, "dev", "v0.4.0")
			if err != nil {
				t.Fatalf("buildRawOutput() error = %v", err)
			}
			w := decodeRawOutput(t, s)
			var got any
			if err := json.Unmarshal(w.NodeVerdict, &got); err != nil {
				t.Fatalf("node_verdict %s: %v", w.NodeVerdict, err)
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("node_verdict diff (-want +got):\n%s", diff)
			}
			if w.ToolInfo != (toolInfo{BinaryVersion: "v0.4.0"}) {
				t.Errorf("tool_info = %+v, want empty catalog_version and binary_version v0.4.0", w.ToolInfo)
			}
		})
	}
}

func TestBuildRawOutputNoVerdictKeepsHTMLCharacters(t *testing.T) {
	// <, > and & stay as written in the string form too.
	s, err := buildRawOutput([]byte("<a&b>"), false, "", "")
	if err != nil {
		t.Fatalf("buildRawOutput() error = %v", err)
	}
	if want := `{"tool_info":{"catalog_version":"","binary_version":""},"node_verdict":"<a&b>"}`; s != want {
		t.Errorf("buildRawOutput() = %s, want %s", s, want)
	}
}

func TestBuildRawOutputInvalidUTF8(t *testing.T) {
	// Arbitrary bytes become a valid UTF-8 JSON string.
	s, err := buildRawOutput([]byte("bad \xff\xfe bytes"), false, "", "")
	if err != nil {
		t.Fatalf("buildRawOutput() error = %v", err)
	}
	if !utf8.ValidString(s) || !json.Valid([]byte(s)) {
		t.Fatalf("buildRawOutput() = %q, want valid UTF-8 JSON", s)
	}
	var got string
	if err := json.Unmarshal(decodeRawOutput(t, s).NodeVerdict, &got); err != nil {
		t.Errorf("node_verdict is not a JSON string: %v", err)
	}
}
