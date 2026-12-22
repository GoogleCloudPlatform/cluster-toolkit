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
)

// version and commit identify the build. They are updated manually in source;
// build-time stamping is deferred until release packaging is wired up.
var (
	// version is the semantic version.
	version = "v0.1.0"
	// commit is the short commit SHA, for example "1a2b3c4". Until build-time
	// stamping is wired up, it is all zeros so that pluginVersion() keeps its
	// format.
	commit = "0000000"
)

// pluginVersion returns testPluginResponse.PluginVersion, formatted as
// "gce-emergent-maintenance-plugin v<semver> (commit <short sha>)".
func pluginVersion() string {
	return fmt.Sprintf("%s %s (commit %s)", pluginName, version, commit)
}

// rawOutputWrapper is the JSON object that rawOutput holds as a string.
type rawOutputWrapper struct {
	// Source is sourceMDS or sourceFile.
	Source string `json:"source"`
	// UpcomingMaintenance is the verbatim raw payload: attempt.raw.
	UpcomingMaintenance string `json:"upcoming_maintenance"`
}

// rawOutput returns the rawOutput of a response or error: the compact JSON
// `{"source":"mds","upcoming_maintenance":"..."}`. source is sourceMDS or
// sourceFile, and raw is the verbatim payload, or "" when none was captured.
func rawOutput(source, raw string) string {
	b, err := json.Marshal(rawOutputWrapper{Source: source, UpcomingMaintenance: raw})
	if err != nil {
		// Unreachable: the wrapper holds only strings.
		return ""
	}
	return string(b)
}

// newResponse builds the testPluginResponse for a successful attempt. source
// is the source's label. The response has exactly one measurement: checkID on
// the node, with the four value* keys from a.state, no error, and empty
// messages.
func newResponse(source string, a attempt) *testPluginResponse {
	return &testPluginResponse{
		PluginVersion: pluginVersion(),
		Measurements: []measurement{{
			CheckID: checkID,
			Entity:  entity{Node: &nodeRef{}},
			Values: map[string]any{
				valueMaintenanceStatus:          a.state.status,
				valueMaintenanceType:            a.state.maintenanceType,
				valueCanReschedule:              a.state.canReschedule,
				valueEmergentMaintenancePending: a.state.emergentMaintenancePending(),
			},
			Messages: []string{},
		}},
		RawOutput: rawOutput(source, a.raw),
	}
}

// newError builds a testPluginError. source and raw fill rawOutput; raw is the
// payload captured on the final attempt, or "" when there is none.
func newError(reason, source, raw string) *testPluginError {
	return &testPluginError{
		Reason:    reason,
		RawOutput: rawOutput(source, raw),
	}
}
