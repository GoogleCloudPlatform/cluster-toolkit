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

// Wire protocol. A plugin is a binary run as `<path> <args...>`, where args is
// the action's recoveryActionRegistry[].args (nothing is implied). It reads one
// RequestEnvelope as JSON on stdin and writes one ResponseEnvelope as JSON on
// stdout: {"schema_version": "v1", "response": {...}} with exit 0 on
// success, or {"schema_version": "v1", "error": {"reason": "..."}} with a
// non-zero exit on failure. stderr is plugin logging only. Adding fields
// does not bump RecoveryPluginSchemaVersion and unknown fields are ignored;
// renaming, removing or changing the meaning of a field bumps it.

// RecoveryPluginSchemaVersion is the schema_version of the recovery plugin
// envelopes. It is separate from TestPluginSchemaVersion and from the
// schema_version of the engine's history files.
const RecoveryPluginSchemaVersion = "v1"

// RequestEnvelope is what a recovery plugin reads on stdin.
type RequestEnvelope struct {
	SchemaVersion string                 `json:"schema_version"`
	Request       *RecoveryPluginRequest `json:"request"`
}

// ResponseEnvelope is what a recovery plugin writes on stdout. Exactly one of
// Response and Error is set.
type ResponseEnvelope struct {
	SchemaVersion string                  `json:"schema_version"`
	Response      *RecoveryPluginResponse `json:"response,omitempty"`
	Error         *PluginError            `json:"error,omitempty"`
}

// PluginError is the error body a recovery plugin returns.
type PluginError struct {
	Reason string `json:"reason"`
}
