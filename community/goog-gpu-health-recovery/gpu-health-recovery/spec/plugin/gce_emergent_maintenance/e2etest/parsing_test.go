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

// Payload parsing, normalization, and emergent_maintenance_pending derivation
// tests.
//
// A payload the plugin can't parse is retried like any other failure, so in
// mds mode every rejected payload must show exactly three requests before the
// TestPluginError.

package e2etest

import (
	"strconv"
	"strings"
	"testing"
)

// acceptCase is an mds response the plugin must turn into a measurement on
// the first attempt.
type acceptCase struct {
	name string
	// status is the HTTP status. Zero means 200.
	status int
	body   string
	want   map[string]any
}

func runAcceptCases(t *testing.T, tests []acceptCase) {
	t.Helper()
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r, mds := runMDSBody(t, tc.status, tc.body)

			wantValues(t, r, tc.want)
			wantRequests(t, mds, 1)
		})
	}
}

// rejectCase is an mds response the plugin must treat as a failure on every
// attempt: it retries twice and then returns a TestPluginError.
type rejectCase struct {
	name string
	// status is the HTTP status. Zero means 200.
	status int
	body   string
	// wantReason is a substring the reason must contain. Empty skips checking
	// specific reason text.
	wantReason string
}

func runRejectCases(t *testing.T, tests []rejectCase) {
	t.Helper()
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r, mds := runMDSBody(t, tc.status, tc.body)

			wantReasonContains(t, r, tc.wantReason)
			wantRequests(t, mds, maxAttempts)
		})
	}
}

// TestDerivation checks the derived measurement values across maintenance
// states. emergent_maintenance_pending is true only for PENDING, UNSCHEDULED,
// and can_reschedule true together, and can_reschedule is passed through
// whatever the status. Both modes share one parser, so each payload runs in
// mds mode and in file mode.
func TestDerivation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		payload string
		want    map[string]any
	}{
		{name: "pending_unscheduled_reschedulable", payload: t1EmergentPending, want: emValues("PENDING", "UNSCHEDULED", true, true)},
		{name: "pending_scheduled_reschedulable", payload: t2ScheduledPending, want: emValues("PENDING", "SCHEDULED", true, false)},
		{name: "pending_unscheduled_not_reschedulable", payload: t3UnscheduledNotReschedulable, want: emValues("PENDING", "UNSCHEDULED", false, false)},
		{name: "pending_scheduled_not_reschedulable", payload: t4ScheduledNotReschedulable, want: emValues("PENDING", "SCHEDULED", false, false)},
		{name: "ongoing_unscheduled", payload: t5OngoingUnscheduled, want: emValues("ONGOING", "UNSCHEDULED", false, false)},
		{name: "ongoing_scheduled", payload: t6OngoingScheduled, want: emValues("ONGOING", "SCHEDULED", false, false)},
		{name: "ongoing_can_reschedule_true", payload: t7OngoingReschedulable, want: emValues("ONGOING", "UNSCHEDULED", true, false)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			t.Run("mds", func(t *testing.T) {
				t.Parallel()

				r, mds := runMDSBody(t, 200, tc.payload)

				wantValues(t, r, tc.want)
				wantSource(t, r, "mds")
				wantRequests(t, mds, 1)
			})
			t.Run("file", func(t *testing.T) {
				t.Parallel()

				r := runFileContent(t, fileWrapper(tc.payload))

				wantValues(t, r, tc.want)
				wantSource(t, r, "file")
			})
		})
	}
}

// TestNoneLiteral checks that a body that trims to NONE or "NONE", in any
// letter case, means no maintenance in both mds mode and file mode.
func TestNoneLiteral(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		body string
	}{
		{name: "bare", body: `NONE`},
		{name: "bare_padded", body: "  NONE\n"},
		{name: "json_string", body: `"NONE"`},
		{name: "bare_lowercase", body: `none`},
		{name: "json_string_lowercase", body: `"none"`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			t.Run("mds", func(t *testing.T) {
				t.Parallel()

				r, mds := runMDSBody(t, 200, tc.body)

				wantValues(t, r, noneValues)
				wantRawOutput(t, r, "mds", tc.body)
				wantRequests(t, mds, 1)
			})
			t.Run("file", func(t *testing.T) {
				t.Parallel()

				r := runFileContent(t, fileWrapper(strconv.Quote(tc.body)))

				wantValues(t, r, noneValues)
				wantRawOutput(t, r, "file", tc.body)
			})
		})
	}
}

// TestNoNotificationsIsNone checks that error JSON whose error string
// contains "no notifications", in any letter case, means no maintenance on
// HTTP 200 and on HTTP 503 in mds mode (without retrying the 503), and in
// file mode.
func TestNoNotificationsIsNone(t *testing.T) {
	t.Parallel()
	const mixedCase = `{"error":"No Notifications have been received yet, try again later"}`
	runAcceptCases(t, []acceptCase{
		{name: "http_200", status: 200, body: t8cNoNotifications, want: noneValues},
		{name: "http_503", status: 503, body: t8cNoNotifications, want: noneValues},
		{name: "mixed_case_http_200", status: 200, body: mixedCase, want: noneValues},
		{name: "mixed_case_http_503", status: 503, body: mixedCase, want: noneValues},
		{name: "uppercase_only_phrase", status: 200, body: `{"error":"NO NOTIFICATIONS"}`, want: noneValues},
		{name: "phrase_inside_longer_message", status: 200, body: `{"error":"permission denied: no notifications API"}`, want: noneValues},
	})
	fileCases := []struct {
		name    string
		content string
	}{
		{name: "file_object", content: fileWrapper(t8cNoNotifications)},
		{name: "file_stringified_json", content: fileWrapper(strconv.Quote(t8cNoNotifications))},
		{name: "file_mixed_case", content: fileWrapper(mixedCase)},
	}
	for _, tc := range fileCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := runFileContent(t, tc.content)

			wantValues(t, r, noneValues)
			wantSource(t, r, "file")
		})
	}
}

// TestNoneFieldValueRejected checks that "NONE" as a field value in a JSON
// object is not a valid MDS payload, alone or next to active maintenance
// fields.
func TestNoneFieldValueRejected(t *testing.T) {
	t.Parallel()
	runRejectCases(t, []rejectCase{
		// Standalone "NONE" field values.
		{name: "type_NONE", body: `{"type":"NONE"}`, wantReason: "parsing upcoming-maintenance payload: "},
		{name: "type_none", body: `{"type":"none"}`, wantReason: "parsing upcoming-maintenance payload: "},
		{name: "status_NONE", body: `{"maintenance_status":"NONE"}`, wantReason: "unrecognized maintenance_status"},
		{name: "status_none", body: `{"maintenance_status":"none"}`, wantReason: "unrecognized maintenance_status"},
		{name: "status_and_type_NONE", body: `{"maintenance_status":"NONE","type":"NONE"}`, wantReason: "unrecognized maintenance_status"},
		// "NONE" next to active maintenance fields.
		{name: "type_NONE_with_pending", body: `{"type":"NONE","maintenance_status":"PENDING","can_reschedule":"true"}`, wantReason: "unrecognized type"},
		{name: "type_NONE_with_ongoing", body: `{"type":"NONE","maintenance_status":"ONGOING","can_reschedule":"true"}`, wantReason: "unrecognized type"},
		{name: "status_NONE_with_type", body: `{"maintenance_status":"NONE","type":"UNSCHEDULED","can_reschedule":"true"}`, wantReason: "unrecognized maintenance_status"},
	})
}

// TestFileModeAbsentMaintenanceIsNone checks that in file mode an omitted,
// null, empty, or whitespace-only upcoming_maintenance means no maintenance.
func TestFileModeAbsentMaintenanceIsNone(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		content string
		wantRaw string
	}{
		{name: "omitted", content: `{}`, wantRaw: ""},
		{name: "null", content: `{"upcoming_maintenance":null}`, wantRaw: ""},
		{name: "empty_string", content: `{"upcoming_maintenance":""}`, wantRaw: ""},
		{name: "whitespace_string", content: `{"upcoming_maintenance":" \t\n "}`, wantRaw: " \t\n "},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := runFileContent(t, tc.content)

			wantValues(t, r, noneValues)
			wantRawOutput(t, r, "file", tc.wantRaw)
		})
	}
}

// TestEmptyBodyRejectedInMDSMode checks that unlike file mode, an empty or
// whitespace-only HTTP 200 body is unparsable.
func TestEmptyBodyRejectedInMDSMode(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		body string
	}{
		{name: "empty", body: ""},
		{name: "whitespace", body: "   \n "},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r, mds := runMDSBody(t, 200, tc.body)

			wantReason(t, r, "parsing upcoming-maintenance payload: empty response body from mds")
			wantRequests(t, mds, maxAttempts)
		})
	}
}

// TestCamelCaseFields checks that camelCase field names and JSON booleans
// parse like snake_case names and boolean strings, and may be mixed.
func TestCamelCaseFields(t *testing.T) {
	t.Parallel()
	runAcceptCases(t, []acceptCase{
		{
			name: "can_reschedule_true",
			body: `{"maintenanceStatus":"PENDING","maintenanceType":"UNSCHEDULED","canReschedule":true}`,
			want: emValues("PENDING", "UNSCHEDULED", true, true),
		},
		{
			name: "can_reschedule_false",
			body: `{"maintenanceStatus":"PENDING","maintenanceType":"UNSCHEDULED","canReschedule":false}`,
			want: emValues("PENDING", "UNSCHEDULED", false, false),
		},
		{
			name: "camel_case_string_bool",
			body: `{"maintenanceStatus":"PENDING","maintenanceType":"UNSCHEDULED","canReschedule":"true"}`,
			want: emValues("PENDING", "UNSCHEDULED", true, true),
		},
		{
			name: "snake_case_json_bool",
			body: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":true}`,
			want: emValues("PENDING", "UNSCHEDULED", true, true),
		},
	})
}

// TestCaseInsensitiveValues checks that enum values and boolean strings match
// in any letter case and are normalized.
func TestCaseInsensitiveValues(t *testing.T) {
	t.Parallel()
	runAcceptCases(t, []acceptCase{
		{
			name: "lowercase_enums_titlecase_true",
			body: `{"maintenance_status":"pending","type":"unscheduled","can_reschedule":"True"}`,
			want: emValues("PENDING", "UNSCHEDULED", true, true),
		},
		{
			name: "titlecase_enums_titlecase_false",
			body: `{"maintenance_status":"Ongoing","type":"Scheduled","can_reschedule":"False"}`,
			want: emValues("ONGOING", "SCHEDULED", false, false),
		},
		{
			name: "uppercase_true",
			body: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":"TRUE"}`,
			want: emValues("PENDING", "UNSCHEDULED", true, true),
		},
	})
}

// TestFileModeStringifiedJSON checks that in file mode upcoming_maintenance
// may be a string that holds the JSON object, and raw_output preserves that
// string as-is.
func TestFileModeStringifiedJSON(t *testing.T) {
	t.Parallel()
	const inner = `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":"true"}`

	r := runFileContent(t, fileWrapper(strconv.Quote(inner)))

	wantValues(t, r, emValues("PENDING", "UNSCHEDULED", true, true))
	wantRawOutput(t, r, "file", inner)
}

// TestMissingRequiredField checks that maintenance_status is always required,
// and type and can_reschedule are required whenever the status is PENDING or
// ONGOING. An omitted key is reported as "missing <field>".
func TestMissingRequiredField(t *testing.T) {
	t.Parallel()
	runRejectCases(t, []rejectCase{
		{name: "pending_without_can_reschedule", body: `{"maintenance_status":"PENDING","type":"UNSCHEDULED"}`, wantReason: "missing can_reschedule"},
		{name: "ongoing_without_can_reschedule", body: `{"maintenance_status":"ONGOING","type":"UNSCHEDULED"}`, wantReason: "missing can_reschedule"},
		{name: "pending_without_type", body: `{"maintenance_status":"PENDING","can_reschedule":"true"}`, wantReason: "missing type"},
		{name: "ongoing_without_type", body: `{"maintenance_status":"ONGOING","can_reschedule":"false"}`, wantReason: "missing type"},
		{name: "without_maintenance_status", body: `{"type":"UNSCHEDULED","can_reschedule":"true"}`, wantReason: "missing maintenance_status"},
	})
}

// TestReasonNamesSnakeCaseField checks that a parse reason names the field by
// its snake_case name even when the payload spells it in camelCase.
func TestReasonNamesSnakeCaseField(t *testing.T) {
	t.Parallel()
	runRejectCases(t, []rejectCase{
		{name: "status_omitted", body: `{"maintenanceType":"UNSCHEDULED","canReschedule":true}`, wantReason: "missing maintenance_status"},
		{name: "type_omitted", body: `{"maintenanceStatus":"PENDING","canReschedule":true}`, wantReason: "missing type"},
		{name: "can_reschedule_omitted", body: `{"maintenanceStatus":"PENDING","maintenanceType":"UNSCHEDULED"}`, wantReason: "missing can_reschedule"},
		{name: "status_unusable", body: `{"maintenanceStatus":"BOGUS","maintenanceType":"UNSCHEDULED","canReschedule":true}`, wantReason: "unrecognized maintenance_status"},
		{name: "type_unusable", body: `{"maintenanceStatus":"PENDING","maintenanceType":"BOGUS","canReschedule":true}`, wantReason: "unrecognized type"},
		{name: "can_reschedule_unusable", body: `{"maintenanceStatus":"PENDING","maintenanceType":"UNSCHEDULED","canReschedule":"maybe"}`, wantReason: "invalid can_reschedule value"},
	})
}

// TestUnrecognizedMaintenanceStatus checks that only PENDING and ONGOING are
// accepted maintenance statuses. A key that is present with any other value
// is reported as "unrecognized maintenance_status".
func TestUnrecognizedMaintenanceStatus(t *testing.T) {
	t.Parallel()
	const want = "unrecognized maintenance_status"
	runRejectCases(t, []rejectCase{
		{name: "UNKNOWN", body: t10bUnknownStatus, wantReason: want},
		{name: "COMPLETED", body: `{"maintenance_status":"COMPLETED","type":"UNSCHEDULED","can_reschedule":"true"}`, wantReason: want},
		{name: "null", body: `{"maintenance_status":null,"type":"UNSCHEDULED","can_reschedule":"true"}`, wantReason: want},
		{name: "empty", body: `{"maintenance_status":"","type":"UNSCHEDULED","can_reschedule":"true"}`, wantReason: want},
		// Proto zero value.
		{name: "UNKNOWN_STATUS", body: `{"maintenance_status":"UNKNOWN_STATUS","type":"UNSCHEDULED","can_reschedule":"true"}`, wantReason: want},
	})
}

// TestUnrecognizedType checks that type must be the string SCHEDULED or
// UNSCHEDULED.
func TestUnrecognizedType(t *testing.T) {
	t.Parallel()
	const want = "unrecognized type"
	runRejectCases(t, []rejectCase{
		{name: "EMERGENCY", body: `{"maintenance_status":"PENDING","type":"EMERGENCY","can_reschedule":"true"}`, wantReason: want},
		{name: "UNKNOWN_DISRUPTION_TYPE", body: `{"maintenance_status":"PENDING","type":"UNKNOWN_DISRUPTION_TYPE","can_reschedule":"true"}`, wantReason: want},
		{name: "MULTIPLE_TYPES", body: `{"maintenance_status":"PENDING","type":"MULTIPLE_TYPES","can_reschedule":"true"}`, wantReason: want},
		{name: "number", body: `{"maintenance_status":"PENDING","type":123,"can_reschedule":"true"}`, wantReason: want},
		{name: "empty", body: `{"maintenance_status":"PENDING","type":"","can_reschedule":"true"}`, wantReason: want},
		{name: "null", body: `{"maintenance_status":"PENDING","type":null,"can_reschedule":"true"}`, wantReason: want},
	})
}

// TestInvalidCanReschedule checks that can_reschedule must be a JSON boolean
// or exactly "true" or "false" in any letter case.
func TestInvalidCanReschedule(t *testing.T) {
	t.Parallel()
	const want = "invalid can_reschedule value"
	runRejectCases(t, []rejectCase{
		{name: "maybe", body: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":"maybe"}`, wantReason: want},
		{name: "empty", body: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":""}`, wantReason: want},
		{name: "string_1", body: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":"1"}`, wantReason: want},
		{name: "string_0", body: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":"0"}`, wantReason: want},
		{name: "yes", body: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":"yes"}`, wantReason: want},
		{name: "no", body: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":"no"}`, wantReason: want},
		{name: "number", body: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":123}`, wantReason: want},
		{name: "array", body: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":[]}`, wantReason: want},
		{name: "object", body: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":{}}`, wantReason: want},
		{name: "null", body: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":null}`, wantReason: want},
		{name: "padded_true", body: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":" true "}`, wantReason: want},
		{name: "true_with_newline", body: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":"true\n"}`, wantReason: want},
	})
}

// TestErrorFieldRejected checks that an error field is accepted only as a
// "no notifications" string with no maintenance field beside it. Every other
// error value fails, on HTTP 200 and on HTTP 503.
func TestErrorFieldRejected(t *testing.T) {
	t.Parallel()
	const (
		parseReason = "parsing upcoming-maintenance payload: "
		http503     = "returned HTTP 503"
	)
	runRejectCases(t, []rejectCase{
		// Unrecognized or empty error strings.
		{name: "permission_denied_http_200", status: 200, body: `{"error":"permission denied"}`, wantReason: parseReason},
		{name: "permission_denied_http_503", status: 503, body: `{"error":"permission denied"}`, wantReason: http503},
		{name: "internal_server_error_http_200", status: 200, body: `{"error":"internal server error"}`, wantReason: parseReason},
		{name: "internal_server_error_http_503", status: 503, body: `{"error":"internal server error"}`, wantReason: http503},
		{name: "empty_error_http_200", status: 200, body: `{"error":""}`, wantReason: parseReason},
		{name: "empty_error_http_503", status: 503, body: `{"error":""}`, wantReason: http503},
		// "no notifications" paired with maintenance fields.
		{name: "no_notifications_with_all_fields", body: `{"error":"no notifications have been received yet, try again later","maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":"true"}`, wantReason: parseReason},
		{name: "no_notifications_with_status", body: `{"error":"no notifications have been received yet, try again later","maintenance_status":"PENDING"}`, wantReason: parseReason},
		{name: "no_notifications_with_type", body: `{"error":"no notifications have been received yet, try again later","type":"UNSCHEDULED"}`, wantReason: parseReason},
		{name: "no_notifications_with_can_reschedule", body: `{"error":"no notifications have been received yet, try again later","can_reschedule":"true"}`, wantReason: parseReason},
		{name: "no_notifications_with_camel_case", body: `{"error":"no notifications have been received yet, try again later","maintenanceStatus":"PENDING","maintenanceType":"UNSCHEDULED","canReschedule":true}`, wantReason: parseReason},
		// Non-string error values.
		{name: "error_number", body: `{"error":123}`, wantReason: parseReason},
		{name: "error_bool", body: `{"error":true}`, wantReason: parseReason},
		{name: "error_object", body: `{"error":{"code":503}}`, wantReason: parseReason},
		{name: "error_array", body: `{"error":["no notifications"]}`, wantReason: parseReason},
		// Empty or null error paired with valid maintenance fields.
		{name: "empty_error_with_valid_fields", body: `{"error":"","can_reschedule":"true","maintenance_status":"PENDING","type":"UNSCHEDULED"}`, wantReason: parseReason},
		{name: "null_error_with_valid_fields", body: `{"error":null,"can_reschedule":"true","maintenance_status":"PENDING","type":"UNSCHEDULED"}`, wantReason: parseReason},
	})
}

// TestNoNotificationsOnOtherStatusRejected checks that the "no notifications"
// body means no maintenance only on HTTP 200 and 503. On any other status it
// is a retried HTTP error.
func TestNoNotificationsOnOtherStatusRejected(t *testing.T) {
	t.Parallel()
	runRejectCases(t, []rejectCase{
		{name: "http_500", status: 500, body: t8cNoNotifications, wantReason: "returned HTTP 500"},
		{name: "http_404", status: 404, body: t8cNoNotifications, wantReason: "returned HTTP 404"},
		{name: "http_403", status: 403, body: t8cNoNotifications, wantReason: "returned HTTP 403"},
	})
}

// TestFileWrapperRejected checks that the file-mode wrapper must be a JSON
// object whose only key is upcoming_maintenance, holding an object or a
// string. An empty maintenance object goes to the shared parser and fails
// there; it never means no maintenance.
func TestFileWrapperRejected(t *testing.T) {
	t.Parallel()
	const parseReason = "parsing upcoming-maintenance payload: "
	tests := []struct {
		name       string
		content    string
		wantReason string
	}{
		// Invalid wrapper shape or value type.
		{name: "empty_file", content: ``, wantReason: parseReason},
		{name: "top_level_string", content: `"NONE"`, wantReason: parseReason},
		{name: "top_level_array", content: `[]`, wantReason: parseReason},
		{name: "maintenance_number", content: `{"upcoming_maintenance":123}`, wantReason: parseReason},
		{name: "maintenance_array", content: `{"upcoming_maintenance":[]}`, wantReason: parseReason},
		{name: "maintenance_bool", content: `{"upcoming_maintenance":true}`, wantReason: parseReason},
		{name: "unparseable_maintenance_string", content: `{"upcoming_maintenance":"BOGUS"}`, wantReason: parseReason},
		{name: "stringified_invalid_status", content: fileWrapper(strconv.Quote(t10bUnknownStatus)), wantReason: "unrecognized maintenance_status"},
		// Wrong key spelling or extra keys.
		{name: "misspelled_key", content: `{"upcoming_maintenence":` + t1EmergentPending + `}`, wantReason: parseReason},
		{name: "capitalized_key", content: `{"Upcoming_Maintenance":` + t1EmergentPending + `}`, wantReason: parseReason},
		{name: "camel_case_key", content: `{"upcomingMaintenance":` + t1EmergentPending + `}`, wantReason: parseReason},
		{name: "extra_key", content: `{"upcoming_maintenance":` + t1EmergentPending + `,"extra":1}`, wantReason: parseReason},
		// Empty maintenance object.
		{name: "empty_maintenance_object", content: `{"upcoming_maintenance":{}}`, wantReason: "missing maintenance_status"},
		{name: "stringified_empty_object", content: `{"upcoming_maintenance":"{}"}`, wantReason: "missing maintenance_status"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := runFileContent(t, tc.content)

			wantReasonContains(t, r, tc.wantReason)
			wantSource(t, r, "file")
			wantFileRetries(t, r)
		})
	}
}

// TestExtraFieldsIgnored checks that fields the plugin doesn't extract never
// reach the measurement values, and raw_output keeps them verbatim.
func TestExtraFieldsIgnored(t *testing.T) {
	t.Parallel()
	const body = `{"can_reschedule":"true","future_mds_field":"x","latest_window_start_time":"2026-11-05T02:00:00Z","maintenance_status":"PENDING","type":"UNSCHEDULED","window_end_time":"2026-11-05T04:00:00Z","window_start_time":"2026-11-05T02:00:00Z"}`

	r, _ := runMDSBody(t, 200, body)

	wantValues(t, r, emValues("PENDING", "UNSCHEDULED", true, true))
	wantRawOutput(t, r, "mds", body)
}

// TestAmbiguousKeysRejected checks that two spellings of one field, or one
// key twice, is ambiguous whether or not the values agree.
func TestAmbiguousKeysRejected(t *testing.T) {
	t.Parallel()
	const want = "parsing upcoming-maintenance payload: "
	runRejectCases(t, []rejectCase{
		// Both snake_case and camelCase spellings.
		{name: "status_both_spellings", body: `{"maintenance_status":"PENDING","maintenanceStatus":"ONGOING","type":"UNSCHEDULED","can_reschedule":"true"}`, wantReason: want},
		{name: "type_both_spellings", body: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","maintenanceType":"SCHEDULED","can_reschedule":"true"}`, wantReason: want},
		{name: "can_reschedule_both_spellings", body: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":"true","canReschedule":false}`, wantReason: want},
		{name: "status_both_spellings_same_value", body: `{"maintenance_status":"PENDING","maintenanceStatus":"PENDING","type":"UNSCHEDULED","can_reschedule":"true"}`, wantReason: want},
		{name: "type_both_spellings_same_value", body: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","maintenanceType":"UNSCHEDULED","can_reschedule":"true"}`, wantReason: want},
		{name: "can_reschedule_both_spellings_same_value", body: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":"true","canReschedule":true}`, wantReason: want},
		// Duplicate JSON keys.
		{name: "duplicate_key_pending_then_ongoing", body: `{"maintenance_status":"PENDING","maintenance_status":"ONGOING","type":"UNSCHEDULED","can_reschedule":"true"}`, wantReason: want},
		{name: "duplicate_key_ongoing_then_pending", body: `{"maintenance_status":"ONGOING","maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":"true"}`, wantReason: want},
		{name: "duplicate_key_same_value", body: `{"maintenance_status":"PENDING","maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":"true"}`, wantReason: want},
		{name: "duplicate_type", body: `{"maintenance_status":"PENDING","type":"SCHEDULED","type":"UNSCHEDULED","can_reschedule":"true"}`, wantReason: want},
		{name: "duplicate_can_reschedule", body: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":"false","can_reschedule":"true"}`, wantReason: want},
		{name: "duplicate_error", body: `{"error":"no notifications","error":"no notifications"}`, wantReason: want},
	})
	t.Run("file_duplicate_upcoming_maintenance", func(t *testing.T) {
		t.Parallel()

		r := runFileContent(t, `{"upcoming_maintenance":null,"upcoming_maintenance":`+t1EmergentPending+`}`)

		wantReasonContains(t, r, want)
		wantSource(t, r, "file")
		wantFileRetries(t, r)
	})
}

// TestKeySpelling checks that field names match case-sensitively. A spelling
// outside the accepted set is an unknown key: used in place of a required
// field it leaves that field missing, and next to valid fields it is ignored.
func TestKeySpelling(t *testing.T) {
	t.Parallel()
	runRejectCases(t, []rejectCase{
		{name: "maintenance_type_for_type", body: `{"maintenance_status":"PENDING","maintenance_type":"UNSCHEDULED","can_reschedule":"true"}`, wantReason: "missing type"},
		{name: "uppercase_TYPE_for_type", body: `{"maintenance_status":"PENDING","TYPE":"UNSCHEDULED","can_reschedule":"true"}`, wantReason: "missing type"},
		{name: "Maintenance_Status_for_maintenance_status", body: `{"Maintenance_Status":"PENDING","type":"UNSCHEDULED","can_reschedule":"true"}`, wantReason: "missing maintenance_status"},
		{name: "CanReschedule_for_can_reschedule", body: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","CanReschedule":"true"}`, wantReason: "missing can_reschedule"},
		{name: "hyphenated_can_reschedule", body: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can-reschedule":"true"}`, wantReason: "missing can_reschedule"},
	})
	runAcceptCases(t, []acceptCase{
		{
			name: "CanReschedule_next_to_can_reschedule",
			body: `{"can_reschedule":"true","CanReschedule":false,"maintenance_status":"PENDING","type":"UNSCHEDULED"}`,
			want: emValues("PENDING", "UNSCHEDULED", true, true),
		},
	})
}

// TestTrailingData checks that anything but whitespace after the payload, or
// a UTF-8 BOM before it, makes the payload unparsable.
func TestTrailingData(t *testing.T) {
	t.Parallel()
	const want = "parsing upcoming-maintenance payload: "
	runRejectCases(t, []rejectCase{
		{name: "second_object", body: t1EmergentPending + `{}`, wantReason: want},
		{name: "junk_after_object", body: t1EmergentPending + `junk`, wantReason: want},
		{name: "junk_after_NONE", body: `NONE junk`, wantReason: want},
		{name: "utf8_bom", body: "\xef\xbb\xbf" + t1EmergentPending, wantReason: want},
	})
	runAcceptCases(t, []acceptCase{
		{name: "trailing_newline", body: t1EmergentPending + "\n", want: t1Values},
	})
}

// TestMalformedJSONRejected checks that a body that isn't a JSON object is
// unparsable, and raw_output carries the final attempt's body.
func TestMalformedJSONRejected(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		body string
	}{
		{name: "bad_token", body: `{bad`},
		{name: "truncated", body: t1EmergentPending[:len(t1EmergentPending)/2]},
		{name: "html", body: `<html>502</html>`},
		{name: "null", body: `null`},
		{name: "array", body: `[]`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r, mds := runMDSBody(t, 200, tc.body)

			const prefix = "parsing upcoming-maintenance payload: "
			if e := wantError(t, r); !strings.HasPrefix(e.Reason, prefix) {
				t.Errorf("reason = %q, want prefix %q", e.Reason, prefix)
			}
			wantRequests(t, mds, maxAttempts)
			wantRawOutput(t, r, "mds", tc.body)
		})
	}
}
