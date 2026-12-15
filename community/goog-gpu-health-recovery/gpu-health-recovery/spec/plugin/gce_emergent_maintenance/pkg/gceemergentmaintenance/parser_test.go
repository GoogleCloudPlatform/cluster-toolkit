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
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestEmergentMaintenancePending(t *testing.T) {
	tests := []struct {
		name  string
		state maintenanceState
		want  bool
	}{
		{name: "pending_unscheduled_reschedulable", state: maintenanceState{status: "PENDING", maintenanceType: "UNSCHEDULED", canReschedule: true}, want: true},
		{name: "pending_unscheduled_not_reschedulable", state: maintenanceState{status: "PENDING", maintenanceType: "UNSCHEDULED", canReschedule: false}, want: false},
		{name: "pending_scheduled_reschedulable", state: maintenanceState{status: "PENDING", maintenanceType: "SCHEDULED", canReschedule: true}, want: false},
		{name: "pending_scheduled_not_reschedulable", state: maintenanceState{status: "PENDING", maintenanceType: "SCHEDULED", canReschedule: false}, want: false},
		{name: "ongoing_unscheduled_reschedulable", state: maintenanceState{status: "ONGOING", maintenanceType: "UNSCHEDULED", canReschedule: true}, want: false},
		{name: "ongoing_unscheduled_not_reschedulable", state: maintenanceState{status: "ONGOING", maintenanceType: "UNSCHEDULED", canReschedule: false}, want: false},
		{name: "ongoing_scheduled_reschedulable", state: maintenanceState{status: "ONGOING", maintenanceType: "SCHEDULED", canReschedule: true}, want: false},
		{name: "ongoing_scheduled_not_reschedulable", state: maintenanceState{status: "ONGOING", maintenanceType: "SCHEDULED", canReschedule: false}, want: false},
		{name: "none", state: maintenanceState{status: "NONE"}, want: false},
		{name: "zero_value", state: maintenanceState{}, want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.state.emergentMaintenancePending(); got != tc.want {
				t.Errorf("%+v.emergentMaintenancePending() = %t, want %t", tc.state, got, tc.want)
			}
		})
	}
}

func TestParsePayload_Success(t *testing.T) {
	none := maintenanceState{status: "NONE"}
	pendingEmergent := maintenanceState{status: "PENDING", maintenanceType: "UNSCHEDULED", canReschedule: true}

	tests := []struct {
		name    string
		payload string
		want    maintenanceState
	}{
		// Maintenance states.
		{
			name:    "pending_unscheduled_reschedulable",
			payload: payloadEmergentPending,
			want:    pendingEmergent,
		},
		{
			name:    "pending_scheduled_reschedulable",
			payload: `{"can_reschedule":"true","maintenance_status":"PENDING","type":"SCHEDULED","window_start_time":"2026-11-05T02:00:00Z"}`,
			want:    maintenanceState{status: "PENDING", maintenanceType: "SCHEDULED", canReschedule: true},
		},
		{
			name:    "pending_unscheduled_not_reschedulable",
			payload: `{"can_reschedule":"false","maintenance_status":"PENDING","type":"UNSCHEDULED"}`,
			want:    maintenanceState{status: "PENDING", maintenanceType: "UNSCHEDULED", canReschedule: false},
		},
		{
			name:    "pending_scheduled_not_reschedulable",
			payload: `{"can_reschedule":"false","maintenance_status":"PENDING","type":"SCHEDULED"}`,
			want:    maintenanceState{status: "PENDING", maintenanceType: "SCHEDULED", canReschedule: false},
		},
		{
			name:    "ongoing_unscheduled",
			payload: `{"can_reschedule":"false","maintenance_status":"ONGOING","type":"UNSCHEDULED"}`,
			want:    maintenanceState{status: "ONGOING", maintenanceType: "UNSCHEDULED", canReschedule: false},
		},
		{
			name:    "ongoing_scheduled",
			payload: `{"can_reschedule":"false","maintenance_status":"ONGOING","type":"SCHEDULED"}`,
			want:    maintenanceState{status: "ONGOING", maintenanceType: "SCHEDULED", canReschedule: false},
		},
		{
			name:    "ongoing_passes_can_reschedule_through",
			payload: `{"can_reschedule":"true","maintenance_status":"ONGOING","type":"UNSCHEDULED"}`,
			want:    maintenanceState{status: "ONGOING", maintenanceType: "UNSCHEDULED", canReschedule: true},
		},

		// NONE.
		{name: "none_literal", payload: `NONE`, want: none},
		{name: "none_literal_lowercase", payload: `none`, want: none},
		{name: "none_literal_padded", payload: "  NONE\n", want: none},
		{name: "none_json_string", payload: `"NONE"`, want: none},
		{name: "none_json_string_lowercase", payload: `"none"`, want: none},
		{name: "none_json_string_padded", payload: " \"None\"\r\n", want: none},
		{name: "no_notifications", payload: payloadNoNotifications, want: none},
		{name: "no_notifications_uppercase", payload: `{"error":"NO NOTIFICATIONS"}`, want: none},
		{name: "no_notifications_mixed_case", payload: `{"error":"No Notifications have been received yet"}`, want: none},
		{name: "no_notifications_substring", payload: `{"error":"permission denied: no notifications API"}`, want: none},
		{name: "no_notifications_with_unknown_key", payload: `{"error":"no notifications","window_start_time":"2026-11-05T02:00:00Z"}`, want: none},

		// Field names.
		{
			name:    "camel_case_names",
			payload: `{"maintenanceStatus":"PENDING","maintenanceType":"UNSCHEDULED","canReschedule":true}`,
			want:    pendingEmergent,
		},
		{
			name:    "camel_case_names_not_reschedulable",
			payload: `{"maintenanceStatus":"PENDING","maintenanceType":"UNSCHEDULED","canReschedule":false}`,
			want:    maintenanceState{status: "PENDING", maintenanceType: "UNSCHEDULED", canReschedule: false},
		},
		{
			name:    "snake_and_camel_case_names_of_different_fields",
			payload: `{"maintenanceStatus":"PENDING","type":"UNSCHEDULED","canReschedule":"true"}`,
			want:    pendingEmergent,
		},
		{
			name:    "unknown_keys_ignored",
			payload: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":"true","future_mds_field":{"nested":[1,2]}}`,
			want:    pendingEmergent,
		},
		{
			name:    "unaccepted_spellings_ignored",
			payload: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":"true","CanReschedule":false,"TYPE":"SCHEDULED","maintenance_type":"SCHEDULED","Maintenance_Status":"ONGOING"}`,
			want:    pendingEmergent,
		},
		{
			name:    "duplicate_key_inside_ignored_value",
			payload: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":"true","extra":{"a":1,"a":2}}`,
			want:    pendingEmergent,
		},

		// Value normalization.
		{
			name:    "lowercase_values",
			payload: `{"maintenance_status":"pending","type":"unscheduled","can_reschedule":"True"}`,
			want:    pendingEmergent,
		},
		{
			name:    "mixed_case_values",
			payload: `{"maintenance_status":"Ongoing","type":"Scheduled","can_reschedule":"False"}`,
			want:    maintenanceState{status: "ONGOING", maintenanceType: "SCHEDULED", canReschedule: false},
		},
		{
			name:    "uppercase_boolean_string",
			payload: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":"TRUE"}`,
			want:    pendingEmergent,
		},
		{
			name:    "json_boolean_true",
			payload: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":true}`,
			want:    pendingEmergent,
		},
		{
			name:    "json_boolean_false",
			payload: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":false}`,
			want:    maintenanceState{status: "PENDING", maintenanceType: "UNSCHEDULED", canReschedule: false},
		},

		// Whitespace.
		{
			name:    "trailing_newline",
			payload: payloadEmergentPending + "\n",
			want:    pendingEmergent,
		},
		{
			name:    "pretty_printed",
			payload: "\n{\n  \"maintenance_status\" : \"PENDING\",\n  \"type\" : \"UNSCHEDULED\",\n  \"can_reschedule\" : true\n}\n",
			want:    pendingEmergent,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parsePayload([]byte(tc.payload))

			if err != nil {
				t.Fatalf("parsePayload(%q) failed: %v", tc.payload, err)
			}
			if got != tc.want {
				t.Errorf("parsePayload(%q) = %+v, want %+v", tc.payload, got, tc.want)
			}
		})
	}
}

func TestParsePayload_Errors(t *testing.T) {
	tests := []struct {
		name    string
		payload string
		// want is the error text after "parsing upcoming-maintenance payload: ".
		want string
	}{
		// Not one JSON object.
		{name: "empty", payload: ``, want: `empty payload`},
		{name: "whitespace_only", payload: " \t\r\n", want: `empty payload`},
		{name: "json_null", payload: `null`, want: `not a JSON object`},
		{name: "json_array", payload: `[]`, want: `not a JSON object`},
		{name: "json_number", payload: `123`, want: `not a JSON object`},
		{name: "json_boolean", payload: `true`, want: `not a JSON object`},
		{name: "json_string_other_than_none", payload: `"PENDING"`, want: `not a JSON object`},
		{name: "object_then_object", payload: payloadEmergentPending + `{}`, want: `unexpected data after the JSON object`},
		{name: "object_then_junk", payload: payloadEmergentPending + `junk`, want: `unexpected data after the JSON object`},
		{name: "truncated_after_open_brace", payload: `{`, want: `unexpected end of JSON input`},
		{name: "truncated_in_key", payload: `{"maintenance_st`, want: `unexpected end of JSON input`},
		{name: "truncated_after_key", payload: `{"maintenance_status"`, want: `unexpected end of JSON input`},
		{name: "truncated_after_colon", payload: `{"maintenance_status":`, want: `unexpected end of JSON input`},
		{name: "truncated_in_value", payload: `{"maintenance_status":"PEND`, want: `unexpected end of JSON input`},
		{name: "truncated_before_close_brace", payload: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":"true"`, want: `unexpected end of JSON input`},

		// Missing fields, named in snake_case and checked in order.
		{name: "empty_object", payload: `{}`, want: `missing maintenance_status`},
		{name: "missing_status", payload: `{"type":"UNSCHEDULED","can_reschedule":"true"}`, want: `missing maintenance_status`},
		{name: "missing_status_camel_case", payload: `{"maintenanceType":"UNSCHEDULED","canReschedule":true}`, want: `missing maintenance_status`},
		{name: "missing_status_reported_before_invalid_type", payload: `{"type":"BOGUS","can_reschedule":"maybe"}`, want: `missing maintenance_status`},
		{name: "missing_type_pending", payload: `{"maintenance_status":"PENDING","can_reschedule":"true"}`, want: `missing type`},
		{name: "missing_type_ongoing", payload: `{"maintenance_status":"ONGOING","can_reschedule":"false"}`, want: `missing type`},
		{name: "missing_type_camel_case", payload: `{"maintenanceStatus":"PENDING","canReschedule":true}`, want: `missing type`},
		{name: "missing_type_reported_before_invalid_can_reschedule", payload: `{"maintenance_status":"PENDING","can_reschedule":"maybe"}`, want: `missing type`},
		{name: "missing_can_reschedule_pending", payload: `{"maintenance_status":"PENDING","type":"UNSCHEDULED"}`, want: `missing can_reschedule`},
		{name: "missing_can_reschedule_ongoing", payload: `{"maintenance_status":"ONGOING","type":"UNSCHEDULED"}`, want: `missing can_reschedule`},
		{name: "missing_can_reschedule_camel_case", payload: `{"maintenanceStatus":"PENDING","maintenanceType":"UNSCHEDULED"}`, want: `missing can_reschedule`},
		{name: "output_key_is_not_a_type_spelling", payload: `{"maintenance_status":"PENDING","maintenance_type":"UNSCHEDULED","can_reschedule":"true"}`, want: `missing type`},
		{name: "uppercase_key_is_not_a_type_spelling", payload: `{"maintenance_status":"PENDING","TYPE":"UNSCHEDULED","can_reschedule":"true"}`, want: `missing type`},
		{name: "capitalized_key_is_not_a_status_spelling", payload: `{"Maintenance_Status":"PENDING","type":"UNSCHEDULED","can_reschedule":"true"}`, want: `missing maintenance_status`},
		{name: "pascal_case_key_is_not_a_can_reschedule_spelling", payload: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","CanReschedule":"true"}`, want: `missing can_reschedule`},
		{name: "kebab_case_key_is_not_a_can_reschedule_spelling", payload: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can-reschedule":"true"}`, want: `missing can_reschedule`},

		// Unusable maintenance_status.
		{name: "status_unknown", payload: `{"maintenance_status":"UNKNOWN","type":"UNSCHEDULED","can_reschedule":"true"}`, want: `unrecognized maintenance_status "UNKNOWN"`},
		{name: "status_proto_zero_value", payload: `{"maintenance_status":"UNKNOWN_STATUS","type":"UNSCHEDULED","can_reschedule":"true"}`, want: `unrecognized maintenance_status "UNKNOWN_STATUS"`},
		{name: "status_completed", payload: `{"maintenance_status":"COMPLETED","type":"UNSCHEDULED","can_reschedule":"true"}`, want: `unrecognized maintenance_status "COMPLETED"`},
		{name: "status_none", payload: `{"maintenance_status":"NONE","type":"UNSCHEDULED","can_reschedule":"true"}`, want: `unrecognized maintenance_status "NONE"`},
		{name: "status_none_lowercase", payload: `{"maintenance_status":"none"}`, want: `unrecognized maintenance_status "none"`},
		{name: "status_none_with_type_none", payload: `{"maintenance_status":"NONE","type":"NONE"}`, want: `unrecognized maintenance_status "NONE"`},
		{name: "status_empty", payload: `{"maintenance_status":"","type":"UNSCHEDULED","can_reschedule":"true"}`, want: `unrecognized maintenance_status ""`},
		{name: "status_padded", payload: `{"maintenance_status":" PENDING","type":"UNSCHEDULED","can_reschedule":"true"}`, want: `unrecognized maintenance_status " PENDING"`},
		{name: "status_null", payload: `{"maintenance_status":null,"type":"UNSCHEDULED","can_reschedule":"true"}`, want: `unrecognized maintenance_status null`},
		{name: "status_number", payload: `{"maintenance_status":1,"type":"UNSCHEDULED","can_reschedule":"true"}`, want: `unrecognized maintenance_status 1`},
		{name: "status_camel_case_named_in_snake_case", payload: `{"maintenanceStatus":"BOGUS","maintenanceType":"UNSCHEDULED","canReschedule":true}`, want: `unrecognized maintenance_status "BOGUS"`},
		{name: "status_reported_before_missing_type", payload: `{"maintenance_status":"BOGUS"}`, want: `unrecognized maintenance_status "BOGUS"`},

		// Unusable type.
		{name: "type_none_pending", payload: `{"type":"NONE","maintenance_status":"PENDING","can_reschedule":"true"}`, want: `unrecognized type "NONE"`},
		{name: "type_none_ongoing", payload: `{"type":"NONE","maintenance_status":"ONGOING","can_reschedule":"true"}`, want: `unrecognized type "NONE"`},
		{name: "type_emergency", payload: `{"maintenance_status":"PENDING","type":"EMERGENCY","can_reschedule":"true"}`, want: `unrecognized type "EMERGENCY"`},
		{name: "type_proto_zero_value", payload: `{"maintenance_status":"PENDING","type":"UNKNOWN_DISRUPTION_TYPE","can_reschedule":"true"}`, want: `unrecognized type "UNKNOWN_DISRUPTION_TYPE"`},
		{name: "type_multiple", payload: `{"maintenance_status":"PENDING","type":"MULTIPLE_TYPES","can_reschedule":"true"}`, want: `unrecognized type "MULTIPLE_TYPES"`},
		{name: "type_number", payload: `{"maintenance_status":"PENDING","type":123,"can_reschedule":"true"}`, want: `unrecognized type 123`},
		{name: "type_empty", payload: `{"maintenance_status":"PENDING","type":"","can_reschedule":"true"}`, want: `unrecognized type ""`},
		{name: "type_null", payload: `{"maintenance_status":"PENDING","type":null,"can_reschedule":"true"}`, want: `unrecognized type null`},
		{name: "type_camel_case_named_in_snake_case", payload: `{"maintenanceStatus":"PENDING","maintenanceType":"BOGUS","canReschedule":true}`, want: `unrecognized type "BOGUS"`},

		// Unusable can_reschedule.
		{name: "can_reschedule_maybe", payload: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":"maybe"}`, want: `invalid can_reschedule value "maybe"`},
		{name: "can_reschedule_one_string", payload: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":"1"}`, want: `invalid can_reschedule value "1"`},
		{name: "can_reschedule_yes", payload: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":"yes"}`, want: `invalid can_reschedule value "yes"`},
		{name: "can_reschedule_empty", payload: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":""}`, want: `invalid can_reschedule value ""`},
		{name: "can_reschedule_number", payload: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":123}`, want: `invalid can_reschedule value 123`},
		{name: "can_reschedule_array", payload: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":[]}`, want: `invalid can_reschedule value []`},
		{name: "can_reschedule_object", payload: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":{}}`, want: `invalid can_reschedule value {}`},
		{name: "can_reschedule_null", payload: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":null}`, want: `invalid can_reschedule value null`},
		{name: "can_reschedule_padded", payload: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":" true "}`, want: `invalid can_reschedule value " true "`},
		{name: "can_reschedule_trailing_newline", payload: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":"true\n"}`, want: `invalid can_reschedule value "true\n"`},
		{name: "can_reschedule_invalid_on_ongoing", payload: `{"maintenance_status":"ONGOING","type":"UNSCHEDULED","can_reschedule":"maybe"}`, want: `invalid can_reschedule value "maybe"`},
		{name: "can_reschedule_camel_case_named_in_snake_case", payload: `{"maintenanceStatus":"PENDING","maintenanceType":"UNSCHEDULED","canReschedule":"maybe"}`, want: `invalid can_reschedule value "maybe"`},

		// "error" values other than a "no notifications" string.
		{name: "error_permission_denied", payload: `{"error":"permission denied"}`, want: `unrecognized error value "permission denied"`},
		{name: "error_internal", payload: `{"error":"internal server error"}`, want: `unrecognized error value "internal server error"`},
		{name: "error_empty", payload: `{"error":""}`, want: `unrecognized error value ""`},
		{name: "error_null", payload: `{"error":null}`, want: `unrecognized error value null`},
		{name: "error_number", payload: `{"error":123}`, want: `unrecognized error value 123`},
		{name: "error_boolean", payload: `{"error":true}`, want: `unrecognized error value true`},
		{name: "error_object", payload: `{"error":{"code":503}}`, want: `unrecognized error value {"code":503}`},
		{name: "error_array_holding_marker", payload: `{"error":["no notifications"]}`, want: `unrecognized error value ["no notifications"]`},
		{name: "error_empty_next_to_valid_fields", payload: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":"true","error":""}`, want: `unrecognized error value ""`},
		{name: "error_null_next_to_valid_fields", payload: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":"true","error":null}`, want: `unrecognized error value null`},

		// Ambiguous payloads.
		{name: "no_notifications_with_all_fields", payload: `{"error":"no notifications have been received yet, try again later","maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":"true"}`, want: `ambiguous payload: "no notifications" error is set together with maintenance_status`},
		{name: "no_notifications_with_status", payload: `{"error":"no notifications","maintenance_status":"PENDING"}`, want: `ambiguous payload: "no notifications" error is set together with maintenance_status`},
		{name: "no_notifications_with_type", payload: `{"error":"no notifications","type":"UNSCHEDULED"}`, want: `ambiguous payload: "no notifications" error is set together with type`},
		{name: "no_notifications_with_can_reschedule", payload: `{"error":"no notifications","can_reschedule":"true"}`, want: `ambiguous payload: "no notifications" error is set together with can_reschedule`},
		{name: "no_notifications_with_camel_case_can_reschedule", payload: `{"error":"no notifications","canReschedule":true}`, want: `ambiguous payload: "no notifications" error is set together with can_reschedule`},
		{name: "both_status_names_disagreeing", payload: `{"maintenance_status":"PENDING","maintenanceStatus":"ONGOING","type":"UNSCHEDULED","can_reschedule":"true"}`, want: `ambiguous maintenance_status: both "maintenance_status" and "maintenanceStatus" are set`},
		{name: "both_status_names_agreeing", payload: `{"maintenance_status":"PENDING","maintenanceStatus":"PENDING","type":"UNSCHEDULED","can_reschedule":"true"}`, want: `ambiguous maintenance_status: both "maintenance_status" and "maintenanceStatus" are set`},
		{name: "both_type_names", payload: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","maintenanceType":"SCHEDULED","can_reschedule":"true"}`, want: `ambiguous type: both "type" and "maintenanceType" are set`},
		{name: "both_can_reschedule_names", payload: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":"true","canReschedule":false}`, want: `ambiguous can_reschedule: both "can_reschedule" and "canReschedule" are set`},
		{name: "both_names_reported_before_invalid_value", payload: `{"maintenance_status":"BOGUS","type":"UNSCHEDULED","can_reschedule":"true","canReschedule":false}`, want: `ambiguous can_reschedule: both "can_reschedule" and "canReschedule" are set`},
		{name: "both_names_reported_before_error_field", payload: `{"error":"permission denied","type":"UNSCHEDULED","maintenanceType":"SCHEDULED"}`, want: `ambiguous type: both "type" and "maintenanceType" are set`},
		{name: "duplicate_key_disagreeing", payload: `{"maintenance_status":"PENDING","maintenance_status":"ONGOING","type":"UNSCHEDULED","can_reschedule":"true"}`, want: `duplicate key "maintenance_status"`},
		{name: "duplicate_key_disagreeing_reversed", payload: `{"maintenance_status":"ONGOING","maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":"true"}`, want: `duplicate key "maintenance_status"`},
		{name: "duplicate_key_agreeing", payload: `{"maintenance_status":"PENDING","maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":"true"}`, want: `duplicate key "maintenance_status"`},
		{name: "duplicate_unknown_key", payload: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":"true","extra":1,"extra":2}`, want: `duplicate key "extra"`},
		{name: "duplicate_error_key", payload: `{"error":"no notifications","error":"no notifications"}`, want: `duplicate key "error"`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parsePayload([]byte(tc.payload))

			if err == nil {
				t.Fatalf("parsePayload(%q) = %+v, want an error", tc.payload, got)
			}
			if want := "parsing upcoming-maintenance payload: " + tc.want; err.Error() != want {
				t.Errorf("parsePayload(%q) error = %q, want %q", tc.payload, err, want)
			}
			if got != (maintenanceState{}) {
				t.Errorf("parsePayload(%q) = %+v with an error, want the zero state", tc.payload, got)
			}
		})
	}
}

// TestParsePayload_MalformedJSON covers payloads whose error text comes from
// encoding/json, so only its prefix is checked.
func TestParsePayload_MalformedJSON(t *testing.T) {
	tests := []struct {
		name    string
		payload string
	}{
		{name: "bare_word_key", payload: `{bad`},
		{name: "html", payload: `<html>502</html>`},
		{name: "none_then_junk", payload: `NONE junk`},
		{name: "utf8_bom_prefix", payload: "\xef\xbb\xbf" + payloadEmergentPending},
		{name: "trailing_comma", payload: `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":"true",}`},
		{name: "missing_colon", payload: `{"maintenance_status" "PENDING"}`},
		{name: "missing_comma", payload: `{"maintenance_status":"PENDING" "type":"UNSCHEDULED"}`},
		{name: "single_quoted", payload: `{'maintenance_status':'PENDING'}`},
		{name: "unterminated_then_close", payload: `{"maintenance_status":PENDING}`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parsePayload([]byte(tc.payload))

			if err == nil {
				t.Fatalf("parsePayload(%q) = %+v, want an error", tc.payload, got)
			}
			if !strings.HasPrefix(err.Error(), "parsing upcoming-maintenance payload: ") {
				t.Errorf("parsePayload(%q) error = %q, want the prefix %q", tc.payload, err, "parsing upcoming-maintenance payload: ")
			}
			if got != (maintenanceState{}) {
				t.Errorf("parsePayload(%q) = %+v with an error, want the zero state", tc.payload, got)
			}
		})
	}
}

// TestParse_NoNotifications checks the flag that lets an HTTP 503 succeed: it
// is set only when the payload is NONE through a "no notifications" error.
func TestParse_NoNotifications(t *testing.T) {
	tests := []struct {
		name    string
		payload string
		want    bool
	}{
		{name: "no_notifications_error", payload: payloadNoNotifications, want: true},
		{name: "no_notifications_error_uppercase", payload: `{"error":"NO NOTIFICATIONS"}`, want: true},
		{name: "none_literal", payload: `NONE`, want: false},
		{name: "none_json_string", payload: `"NONE"`, want: false},
		{name: "pending_maintenance", payload: payloadEmergentPending, want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, got, err := parse([]byte(tc.payload))

			if err != nil {
				t.Fatalf("parse(%q) failed: %v", tc.payload, err)
			}
			if got != tc.want {
				t.Errorf("parse(%q) noNotifications = %t, want %t", tc.payload, got, tc.want)
			}
		})
	}
}

func TestParse_ErrorClearsNoNotifications(t *testing.T) {
	payload := `{"error":"no notifications","type":"UNSCHEDULED"}`

	state, noNotifications, err := parse([]byte(payload))

	if err == nil {
		t.Fatalf("parse(%q) = %+v, want an error", payload, state)
	}
	if noNotifications {
		t.Errorf("parse(%q) noNotifications = true with an error, want false", payload)
	}
}

func TestParseBool_Success(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want bool
	}{
		{name: "json_true", raw: `true`, want: true},
		{name: "json_false", raw: `false`, want: false},
		{name: "json_true_padded", raw: " true\n", want: true},
		{name: "string_true", raw: `"true"`, want: true},
		{name: "string_false", raw: `"false"`, want: false},
		{name: "string_true_uppercase", raw: `"TRUE"`, want: true},
		{name: "string_false_mixed_case", raw: `"False"`, want: false},
		{name: "string_true_escaped", raw: `"\u0074rue"`, want: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseBool(json.RawMessage(tc.raw))

			if err != nil {
				t.Fatalf("parseBool(%s) failed: %v", tc.raw, err)
			}
			if got != tc.want {
				t.Errorf("parseBool(%s) = %t, want %t", tc.raw, got, tc.want)
			}
		})
	}
}

func TestParseBool_Errors(t *testing.T) {
	tests := []struct {
		name string
		raw  string
	}{
		{name: "empty", raw: ``},
		{name: "null", raw: `null`},
		{name: "number_one", raw: `1`},
		{name: "number_zero", raw: `0`},
		{name: "uppercase_literal", raw: `TRUE`},
		{name: "string_yes", raw: `"yes"`},
		{name: "string_one", raw: `"1"`},
		{name: "string_empty", raw: `""`},
		{name: "string_padded", raw: `" true"`},
		{name: "array", raw: `[true]`},
		{name: "object", raw: `{"value":true}`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseBool(json.RawMessage(tc.raw))

			if err == nil {
				t.Errorf("parseBool(%s) = %t, want an error", tc.raw, got)
			}
		})
	}
}

func TestParseEnum_Success(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{name: "exact", raw: `"PENDING"`, want: "PENDING"},
		{name: "lowercase", raw: `"ongoing"`, want: "ONGOING"},
		{name: "mixed_case", raw: `"PenDing"`, want: "PENDING"},
		{name: "padded_json", raw: ` "ONGOING" `, want: "ONGOING"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseEnum(json.RawMessage(tc.raw), "PENDING", "ONGOING")

			if err != nil {
				t.Fatalf("parseEnum(%s, PENDING, ONGOING) failed: %v", tc.raw, err)
			}
			if got != tc.want {
				t.Errorf("parseEnum(%s, PENDING, ONGOING) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestParseEnum_Errors(t *testing.T) {
	tests := []struct {
		name string
		raw  string
	}{
		{name: "not_a_member", raw: `"NONE"`},
		{name: "member_prefix", raw: `"PEND"`},
		{name: "padded_string", raw: `"PENDING "`},
		{name: "empty_string", raw: `""`},
		{name: "null", raw: `null`},
		{name: "number", raw: `1`},
		{name: "bare_word", raw: `PENDING`},
		{name: "array", raw: `["PENDING"]`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseEnum(json.RawMessage(tc.raw), "PENDING", "ONGOING")

			if err == nil {
				t.Errorf("parseEnum(%s, PENDING, ONGOING) = %q, want an error", tc.raw, got)
			}
		})
	}
}

func TestDescribe(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{name: "string", raw: `"UNKNOWN"`, want: `"UNKNOWN"`},
		{name: "empty_string", raw: `""`, want: `""`},
		{name: "string_with_escapes", raw: `"a\"b\nc"`, want: `"a\"b\nc"`},
		{name: "string_with_unicode_escape", raw: `"\u0041"`, want: `"A"`},
		{name: "null", raw: `null`, want: `null`},
		{name: "number", raw: `123`, want: `123`},
		{name: "boolean", raw: `true`, want: `true`},
		{name: "object_compacted", raw: "{ \"code\" : 503,\n \"list\" : [ 1, 2 ] }", want: `{"code":503,"list":[1,2]}`},
		{name: "array_compacted", raw: `[ "a" , "b" ]`, want: `["a","b"]`},
		{name: "invalid_json_verbatim", raw: `{bad`, want: `{bad`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := describe(json.RawMessage(tc.raw)); got != tc.want {
				t.Errorf("describe(%s) = %s, want %s", tc.raw, got, tc.want)
			}
		})
	}
}

func TestAsString(t *testing.T) {
	tests := []struct {
		name   string
		raw    string
		want   string
		wantOK bool
	}{
		{name: "string", raw: `"PENDING"`, want: "PENDING", wantOK: true},
		{name: "empty_string", raw: `""`, want: "", wantOK: true},
		{name: "string_with_escapes", raw: `"a\"b\u0041"`, want: `a"bA`, wantOK: true},
		{name: "surrounding_whitespace", raw: " \"x\"\n", want: "x", wantOK: true},
		{name: "empty", raw: ``, wantOK: false},
		{name: "null", raw: `null`, wantOK: false},
		{name: "number", raw: `1`, wantOK: false},
		{name: "boolean", raw: `true`, wantOK: false},
		{name: "object", raw: `{"a":"b"}`, wantOK: false},
		{name: "unterminated_string", raw: `"PENDING`, wantOK: false},
		{name: "string_with_trailing_data", raw: `"a" "b"`, wantOK: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := asString(json.RawMessage(tc.raw))

			if got != tc.want || ok != tc.wantOK {
				t.Errorf("asString(%s) = %q, %t, want %q, %t", tc.raw, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestJSONObjectField(t *testing.T) {
	field := payloadField{snake: "can_reschedule", camel: "canReschedule"}

	tests := []struct {
		name    string
		obj     jsonObject
		wantRaw string
		wantOK  bool
	}{
		{name: "snake_case", obj: jsonObject{"can_reschedule": json.RawMessage(`"true"`)}, wantRaw: `"true"`, wantOK: true},
		{name: "camel_case", obj: jsonObject{"canReschedule": json.RawMessage(`false`)}, wantRaw: `false`, wantOK: true},
		{name: "null_value_is_present", obj: jsonObject{"can_reschedule": json.RawMessage(`null`)}, wantRaw: `null`, wantOK: true},
		{name: "absent", obj: jsonObject{"type": json.RawMessage(`"SCHEDULED"`)}, wantRaw: ``, wantOK: false},
		{name: "other_spelling_is_absent", obj: jsonObject{"CanReschedule": json.RawMessage(`true`)}, wantRaw: ``, wantOK: false},
		{name: "empty_object", obj: jsonObject{}, wantRaw: ``, wantOK: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			raw, ok, err := tc.obj.field(field)

			if err != nil {
				t.Fatalf("%v.field(can_reschedule) failed: %v", tc.obj, err)
			}
			if string(raw) != tc.wantRaw || ok != tc.wantOK {
				t.Errorf("%v.field(can_reschedule) = %q, %t, want %q, %t", tc.obj, raw, ok, tc.wantRaw, tc.wantOK)
			}
		})
	}
}

func TestJSONObjectField_BothNames(t *testing.T) {
	field := payloadField{snake: "can_reschedule", camel: "canReschedule"}
	obj := jsonObject{
		"can_reschedule": json.RawMessage(`true`),
		"canReschedule":  json.RawMessage(`true`),
	}

	raw, ok, err := obj.field(field)

	if err == nil {
		t.Fatalf("%v.field(can_reschedule) = %q, %t, want an error", obj, raw, ok)
	}
	if want := `ambiguous can_reschedule: both "can_reschedule" and "canReschedule" are set`; err.Error() != want {
		t.Errorf("%v.field(can_reschedule) error = %q, want %q", obj, err, want)
	}
	if raw != nil || ok {
		t.Errorf("%v.field(can_reschedule) = %q, %t with an error, want nil, false", obj, raw, ok)
	}
}

func TestDecodeObject_Success(t *testing.T) {
	tests := []struct {
		name string
		data string
		want jsonObject
	}{
		{name: "empty_object", data: `{}`, want: jsonObject{}},
		{name: "empty_object_padded", data: " {\n} \n", want: jsonObject{}},
		{
			name: "values_kept_raw",
			data: `{"s":"a\u0041","n":1.50,"b":true,"z":null,"o":{"k": [1, 2]},"a":[ ]}`,
			want: jsonObject{
				"s": json.RawMessage(`"a\u0041"`),
				"n": json.RawMessage(`1.50`),
				"b": json.RawMessage(`true`),
				"z": json.RawMessage(`null`),
				"o": json.RawMessage(`{"k": [1, 2]}`),
				"a": json.RawMessage(`[ ]`),
			},
		},
		{
			name: "keys_are_case_sensitive",
			data: `{"type":1,"Type":2,"TYPE":3}`,
			want: jsonObject{
				"type": json.RawMessage(`1`),
				"Type": json.RawMessage(`2`),
				"TYPE": json.RawMessage(`3`),
			},
		},
		{
			name: "escaped_key_is_unescaped",
			data: `{"\u0074ype":1}`,
			want: jsonObject{"type": json.RawMessage(`1`)},
		},
		{
			name: "duplicate_key_in_nested_object",
			data: `{"outer":{"k":1,"k":2}}`,
			want: jsonObject{"outer": json.RawMessage(`{"k":1,"k":2}`)},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := decodeObject([]byte(tc.data))

			if err != nil {
				t.Fatalf("decodeObject(%q) failed: %v", tc.data, err)
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("decodeObject(%q) mismatch (-want +got):\n%s", tc.data, diff)
			}
		})
	}
}

func TestDecodeObject_Errors(t *testing.T) {
	tests := []struct {
		name string
		data string
		want string
	}{
		{name: "empty", data: ``, want: `unexpected end of JSON input`},
		{name: "whitespace_only", data: `  `, want: `unexpected end of JSON input`},
		{name: "null", data: `null`, want: `not a JSON object`},
		{name: "array", data: `[{}]`, want: `not a JSON object`},
		{name: "string", data: `"{}"`, want: `not a JSON object`},
		{name: "number", data: `0`, want: `not a JSON object`},
		{name: "duplicate_key", data: `{"k":1,"k":1}`, want: `duplicate key "k"`},
		{name: "duplicate_key_through_escape", data: `{"type":1,"\u0074ype":2}`, want: `duplicate key "type"`},
		{name: "truncated", data: `{"k":1`, want: `unexpected end of JSON input`},
		{name: "truncated_nested", data: `{"k":{"j":1}`, want: `unexpected end of JSON input`},
		{name: "closed_with_bracket", data: `{"k":1]`, want: `invalid character ']' after object key:value pair`},
		{name: "second_object", data: `{}{}`, want: `unexpected data after the JSON object`},
		{name: "trailing_junk", data: `{} x`, want: `unexpected data after the JSON object`},
		{name: "trailing_close_brace", data: `{}}`, want: `unexpected data after the JSON object`},
		{name: "trailing_null", data: `{} null`, want: `unexpected data after the JSON object`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := decodeObject([]byte(tc.data))

			if err == nil {
				t.Fatalf("decodeObject(%q) = %v, want an error", tc.data, got)
			}
			if err.Error() != tc.want {
				t.Errorf("decodeObject(%q) error = %q, want %q", tc.data, err, tc.want)
			}
			if got != nil {
				t.Errorf("decodeObject(%q) = %v with an error, want nil", tc.data, got)
			}
		})
	}
}
