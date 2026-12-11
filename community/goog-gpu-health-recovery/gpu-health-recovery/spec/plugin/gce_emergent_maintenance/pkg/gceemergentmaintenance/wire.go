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
	"encoding/json"
	"fmt"
	"io"
)

// This file holds the test plugin wire contract of the check subcommand: the
// JSON envelopes exchanged with the Detection Engine over stdin and stdout.
// The types are private copies, so the plugin depends on no engine package.
//
// The JSON keys are snake_case, as in the Detection Engine's test plugin
// types (engine/pkg/plugin/api). The struct tags below are the only place the keys are
// spelled.

// testSchemaVersion is the schema_version of the test plugin envelopes.
// It is the only one the plugin accepts, and every envelope it writes carries
// it.
const testSchemaVersion = "v1"

// Exit codes of the plugin process. A plugin terminated by a signal exits with
// neither.
const (
	// exitOK means stdout holds one response envelope. It says the plugin
	// collected its data, not that the node is healthy.
	exitOK = 0
	// exitError means stdout holds one error envelope.
	exitError = 1
)

// testRequestEnvelope is the JSON object the engine writes to stdin.
type testRequestEnvelope struct {
	// SchemaVersion is required and must be testSchemaVersion.
	// decodeRequest checks it before it looks at Request.
	SchemaVersion json.RawMessage `json:"schema_version"`
	// Request is required and holds a testPluginRequest.
	Request json.RawMessage `json:"request"`
}

// testPluginRequest is the body of the request envelope.
type testPluginRequest struct {
	// TestID is required and must be testID. It is "" when the request omits
	// it or sets it to null.
	TestID string `json:"test_id"`
	// Params are testRegistry[].parameters. It is required and non-nil, and
	// every value is a JSON string; decodeRequest rejects anything else. Only
	// paramSource is read.
	Params map[string]json.RawMessage `json:"params"`

	// source is Params[paramSource], or "" when the key is omitted.
	// decodeRequest sets it.
	source string
}

// testPluginEnvelope is the JSON object written to stdout. Exactly one of
// Response and Error is set.
type testPluginEnvelope struct {
	// SchemaVersion is testSchemaVersion.
	SchemaVersion string `json:"schema_version"`
	// Response is set when the plugin collected the maintenance state; the
	// exit code is exitOK.
	Response *testPluginResponse `json:"response,omitempty"`
	// Error is set when the plugin could not; the exit code is exitError.
	Error *testPluginError `json:"error,omitempty"`
}

// testPluginResponse is the body of a successful envelope.
type testPluginResponse struct {
	// PluginVersion is pluginVersion().
	PluginVersion string `json:"plugin_version"`
	// Measurements holds exactly one element, for checkID on the node.
	Measurements []measurement `json:"measurements"`
	// RawOutput is rawOutput().
	RawOutput string `json:"raw_output"`
}

// measurement holds the values collected for one check on one entity.
type measurement struct {
	// CheckID is checkID.
	CheckID string `json:"check_id"`
	// Entity is the node.
	Entity entity `json:"entity"`
	// Error is always empty: a collection failure is a testPluginError.
	Error string `json:"error,omitempty"`
	// Values maps the value* keys to the normalized maintenance state.
	Values map[string]any `json:"values"`
	// Messages is always empty. It must be non-nil, so that it is written as
	// [] and never as null.
	Messages []string `json:"messages"`
}

// entity identifies the target of a measurement. The plugin only reports on
// the node.
type entity struct {
	// Node is always set, and written as {}.
	Node *nodeRef `json:"node,omitempty"`
}

// nodeRef identifies the node itself.
type nodeRef struct{}

// testPluginError is the body of a failed envelope.
type testPluginError struct {
	// Reason describes the failure.
	Reason string `json:"reason"`
	// RawOutput is rawOutput(), with any payload captured on the final
	// attempt.
	RawOutput string `json:"raw_output"`
}

// writeJSON writes v to w as one compact JSON document followed by a newline,
// without HTML escaping.
func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

// writeError writes an error envelope with the body e to env.Stdout and
// returns exitError.
func writeError(env Env, e *testPluginError) int {
	envelope := testPluginEnvelope{SchemaVersion: testSchemaVersion, Error: e}
	if err := writeJSON(env.Stdout, envelope); err != nil {
		_, _ = fmt.Fprintf(env.Stderr, "%s: writing error to stdout: %v\n", pluginName, err)
	}
	return exitError
}
