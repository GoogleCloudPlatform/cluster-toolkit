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

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

// This file holds the test plugin contract: what the Detection engine sends a
// test plugin and what it expects back. Plugins only collect data; Detection
// decides pass or fail.
//
// TestPluginRequest, TestPluginResponse and TestPluginError are the payload
// of the wire protocol, not the whole message, and they are what Detection
// sees in process. A test plugin is a binary run as `<path> <args...>`, where
// args is the test's testRegistry[].args. It reads one
// TestPluginRequestEnvelope as JSON on stdin and writes one
// TestPluginResponseEnvelope as JSON on stdout:
// {"schema_version": "v1", "response": {...}} with exit 0 when it produced
// measurements, or {"schema_version": "v1", "error": {...}} with exit 1 when
// it could not. Only the adapter that runs the binary builds and parses the
// envelopes, so schema_version never reaches Detection. The schemas
// are spec/schema/test_plugin_request.v1.schema.json and
// spec/schema/test_plugin_response.v1.schema.json.

// TestPluginSchemaVersion is the schema_version of the test plugin
// envelopes. It is separate from RecoveryPluginSchemaVersion, so either
// plugin family can change without the other.
const TestPluginSchemaVersion = "v1"

// TestPluginRequestEnvelope is what a test plugin reads on stdin.
type TestPluginRequestEnvelope struct {
	SchemaVersion string             `json:"schema_version"`
	Request       *TestPluginRequest `json:"request"`
}

// TestPluginResponseEnvelope is what a test plugin writes on stdout. Exactly
// one of Response and Error is set.
type TestPluginResponseEnvelope struct {
	SchemaVersion string              `json:"schema_version"`
	Response      *TestPluginResponse `json:"response,omitempty"`
	Error         *TestPluginError    `json:"error,omitempty"`
}

// TestPlugin runs one health check test and returns its raw measurements.
type TestPlugin interface {
	// Run returns a *TestPluginError if the plugin ran but could not finish
	// the test, even after its own retries. args come from the spec and are
	// passed through unchanged. Run must stop when ctx is done.
	Run(ctx context.Context, args []string, req TestPluginRequest) (*TestPluginResponse, error)
}

// TestPluginRequest is what Detection sends a test plugin. It carries no
// timeout: the engine enforces timeoutSec itself.
type TestPluginRequest struct {
	TestID string `json:"test_id"` // e.g. "dsx-hv-passive-check"
	// Params are testRegistry[].parameters, sent as {} when there are none.
	Params map[string]string `json:"params"`
}

// TestPluginResponse is what a test plugin returns when its test ran.
type TestPluginResponse struct {
	Measurements []Measurement `json:"measurements"`
	// PluginVersion is stamped at build time, e.g.
	// "dsx-hv-plugin v0.1.0 (commit 1a2b3c4)". It must not be empty.
	PluginVersion string `json:"plugin_version"`
	// RawOutput is the tool's own output, kept unchanged for the report.
	RawOutput string `json:"raw_output"`
}

// Measurement is one check read on one entity.
type Measurement struct {
	CheckID string `json:"check_id"` // e.g. "gpu_xid_79"
	// Entity is the node, or a GPU with a non-empty UUID.
	Entity Entity `json:"entity"`
	// Error says why the check could not be read; omitted if OK, never empty when set.
	Error string `json:"error,omitempty"`
	// Values holds any JSON values the tool reported. Plugins normally send
	// {} when Error is set; any values sent with Error are kept unchanged
	// rather than evaluated.
	Values map[string]any `json:"values"`
	// Messages is the tool's own text for the report. Detection never reads
	// it to decide a result.
	Messages []string `json:"messages"`
}

// MarshalJSON encodes Measurement with nil Values and Messages as {} and [],
// which the test plugin response schema requires.
func (m Measurement) MarshalJSON() ([]byte, error) {
	if m.Values == nil {
		m.Values = map[string]any{}
	}
	if m.Messages == nil {
		m.Messages = []string{}
	}
	type plain Measurement
	return json.Marshal(plain(m))
}

// TestPluginError is what a plugin returns when it ran but could not finish
// its test.
type TestPluginError struct {
	Reason    string `json:"reason"` // e.g. "timeout", "unsupported schema_version"
	RawOutput string `json:"raw_output"`
}

func (e *TestPluginError) Error() string { return e.Reason }

// Validate checks what the response schema asks of r that Go types can't
// hold: a plugin version, and a check ID and valid entity on every
// measurement.
func (r *TestPluginResponse) Validate() error {
	if r.PluginVersion == "" {
		return errors.New("plugin_version is empty")
	}
	for i, m := range r.Measurements {
		if m.CheckID == "" {
			return fmt.Errorf("measurements[%d].check_id is empty", i)
		}
		if (m.Entity.Node == nil) == (m.Entity.GPU == nil) {
			return fmt.Errorf("measurements[%d] (%q): entity must be exactly one of node or gpu", i, m.CheckID)
		}
		if m.Entity.GPU != nil && m.Entity.GPU.UUID == "" {
			return fmt.Errorf("measurements[%d] (%q): entity.gpu.uuid is empty", i, m.CheckID)
		}
	}
	return nil
}
