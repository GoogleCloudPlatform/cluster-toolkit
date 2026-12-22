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
)

// toolInfo identifies the health-validation that produced node_verdict. It
// is informational and not used in any logic.
type toolInfo struct {
	// CatalogVersion is NodeVerdict.catalog_version, or "" without a verdict.
	CatalogVersion string `json:"catalog_version"`
	// BinaryVersion is the output of `health-validation version --short`, or
	// "" when that call failed or health-validation was never run.
	BinaryVersion string `json:"binary_version"`
}

// rawOutput is the NV-HV format of raw_output in both bodies of the response
// envelope (response and error).
type rawOutput struct {
	ToolInfo toolInfo `json:"tool_info"`
	// NodeVerdict is the last attempt's stdout: a json.RawMessage (embedded
	// as JSON) when it is a verdict, a string (encoded as a JSON string) when
	// it is not, or nil (null) when it is empty.
	NodeVerdict any `json:"node_verdict"`
}

// buildRawOutput returns the raw_output string for the last attempt's
// stdout. verdict says whether that attempt produced a verdict: it exited 0
// or 1 with a JSON object on stdout, including one later rejected for its
// schema_version. A verdict is embedded unmodified as JSON: the same JSON
// value, with key order, numbers and strings kept, but without
// health-validation's whitespace. Anything else is kept as a JSON string (or
// null when empty) and catalogVersion is dropped.
func buildRawOutput(stdout []byte, verdict bool, catalogVersion, binaryVersion string) (string, error) {
	w := rawOutput{ToolInfo: toolInfo{BinaryVersion: binaryVersion}}
	switch {
	case verdict && json.Valid(stdout):
		w.ToolInfo.CatalogVersion = catalogVersion
		w.NodeVerdict = json.RawMessage(stdout)
	case len(stdout) == 0:
		w.NodeVerdict = nil
	default:
		w.NodeVerdict = string(stdout)
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	// Keep <, > and & as health-validation wrote them, in both the embedded
	// verdict and the string form.
	enc.SetEscapeHTML(false)
	if err := enc.Encode(w); err != nil {
		return "", err
	}
	return string(bytes.TrimSuffix(b.Bytes(), []byte("\n"))), nil
}
