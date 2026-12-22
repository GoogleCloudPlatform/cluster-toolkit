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

//go:build linux

// Shared test fixtures: request envelopes and canned upcoming-maintenance
// payloads with their expected measurement values. They are short strings
// defined here or inline in the tests, so a failure shows the exact bytes
// the plugin was given.

package e2etest

import (
	"encoding/json"
	"fmt"
	"testing"
)

// Request envelopes for stdin.
const (
	// reqValidMDS is the canonical mds-mode request.
	reqValidMDS = `{"schema_version":"v1","request":{"test_id":"emergent-maintenance-check","params":{"source":"mds"}}}`
	// reqNoSource and reqEmptySource exercise defaulting source to "mds".
	reqNoSource    = `{"schema_version":"v1","request":{"test_id":"emergent-maintenance-check","params":{}}}`
	reqEmptySource = `{"schema_version":"v1","request":{"test_id":"emergent-maintenance-check","params":{"source":""}}}`
	// reqExtraParam carries an unknown params key.
	reqExtraParam = `{"schema_version":"v1","request":{"test_id":"emergent-maintenance-check","params":{"source":"mds","futureParam":"val"}}}`
	// reqUnknownEnvelopeField and reqUnknownRequestField carry an unknown
	// field in the envelope and in request, respectively.
	reqUnknownEnvelopeField = `{"schema_version":"v1","request":{"test_id":"emergent-maintenance-check","params":{"source":"mds"}},"newField":123}`
	reqUnknownRequestField  = `{"schema_version":"v1","request":{"test_id":"emergent-maintenance-check","params":{"source":"mds"},"newField":123}}`
	// reqValidFile is the canonical file-mode request.
	reqValidFile = `{"schema_version":"v1","request":{"test_id":"emergent-maintenance-check","params":{"source":"file"}}}`
)

// requestEnvelope returns the request envelope that holds request, a JSON
// value, with the schema_version the plugin supports.
func requestEnvelope(request string) string {
	return `{"schema_version":"v1","request":` + request + `}`
}

// requestWithSource returns an otherwise valid request whose params["source"]
// is source.
func requestWithSource(t *testing.T, source string) string {
	t.Helper()
	quoted, err := json.Marshal(source)
	if err != nil {
		t.Fatalf("marshal source %q: %v", source, err)
	}
	return requestEnvelope(fmt.Sprintf(`{"test_id":"emergent-maintenance-check","params":{"source":%s}}`, quoted))
}

// Upcoming-maintenance payloads, as the HTTP body in mds mode or as the
// upcoming_maintenance value in file mode.
const (
	// Active emergent maintenance; all three conditions hold.
	t1EmergentPending = `{"can_reschedule":"true","latest_window_start_time":"2026-11-05T02:00:00Z","maintenance_status":"PENDING","type":"UNSCHEDULED","window_end_time":"2026-11-05T04:00:00Z","window_start_time":"2026-11-05T02:00:00Z"}`
	// Routine scheduled maintenance.
	t2ScheduledPending = `{"can_reschedule":"true","maintenance_status":"PENDING","type":"SCHEDULED","window_start_time":"2026-11-05T02:00:00Z"}`
	// Unscheduled maintenance that can't be triggered on demand.
	t3UnscheduledNotReschedulable = `{"can_reschedule":"false","maintenance_status":"PENDING","type":"UNSCHEDULED"}`
	// Scheduled maintenance, not reschedulable.
	t4ScheduledNotReschedulable = `{"can_reschedule":"false","maintenance_status":"PENDING","type":"SCHEDULED"}`
	// Emergent maintenance already in progress.
	t5OngoingUnscheduled = `{"can_reschedule":"false","maintenance_status":"ONGOING","type":"UNSCHEDULED"}`
	// Scheduled maintenance already in progress.
	t6OngoingScheduled = `{"can_reschedule":"false","maintenance_status":"ONGOING","type":"SCHEDULED"}`
	// ONGOING with can_reschedule "true" on the wire.
	t7OngoingReschedulable = `{"can_reschedule":"true","maintenance_status":"ONGOING","type":"UNSCHEDULED"}`
	// MDS "no notifications" error JSON.
	t8cNoNotifications = `{"error":"no notifications have been received yet, try again later"}`
	// Payload with an unrecognized maintenance_status.
	t10bUnknownStatus = `{"maintenance_status":"UNKNOWN","type":"UNSCHEDULED","can_reschedule":"true"}`
)

// emValues returns the four values of a emergent_maintenance_pending measurement.
func emValues(status, maintenanceType string, canReschedule, emergentPending bool) map[string]any {
	return map[string]any{
		"maintenance_status":           status,
		"maintenance_type":             maintenanceType,
		"can_reschedule":               canReschedule,
		"emergent_maintenance_pending": emergentPending,
	}
}

// Expected values for the fixtures above.
var (
	t1Values   = emValues("PENDING", "UNSCHEDULED", true, true)
	t2Values   = emValues("PENDING", "SCHEDULED", true, false)
	noneValues = emValues("NONE", "", false, false)
)

// fileWrapper returns em_file_path file content whose upcoming_maintenance is
// the JSON value payload (used in file mode).
func fileWrapper(payload string) string {
	return `{"upcoming_maintenance":` + payload + `}`
}
