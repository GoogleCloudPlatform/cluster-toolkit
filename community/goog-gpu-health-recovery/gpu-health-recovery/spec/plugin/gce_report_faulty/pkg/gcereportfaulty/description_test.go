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

package gcereportfaulty

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/google/go-cmp/cmp"
)

// description mirrors the description payload, for decoding it in tests.
type description struct {
	Version       string            `json:"version"`
	PluginVersion string            `json:"plugin_version"`
	HealthChecks  []json.RawMessage `json:"health_checks"`
	ActionsTaken  []actionTaken     `json:"recovery_actions_taken"`
	LogPath       *string           `json:"log_path"`
}

// healthCheckEntry mirrors one health_checks entry.
type healthCheckEntry struct {
	Name         string          `json:"name"`
	Target       json.RawMessage `json:"target"`
	ErrorMessage *string         `json:"error_message"`
}

// decodeDescription decodes the description payload got.
func decodeDescription(t *testing.T, got string) (description, []healthCheckEntry) {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(got))
	dec.DisallowUnknownFields()
	var d description
	if err := dec.Decode(&d); err != nil {
		t.Fatalf("decoding description %s failed: %v", got, err)
	}
	checks := make([]healthCheckEntry, len(d.HealthChecks))
	for i, raw := range d.HealthChecks {
		dec := json.NewDecoder(strings.NewReader(string(raw)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&checks[i]); err != nil {
			t.Fatalf("decoding health check %s failed: %v", raw, err)
		}
	}
	return d, checks
}

// assertCommandSafe reports an error unless s is made of printable ASCII
// without the two characters that have a meaning in the command.
func assertCommandSafe(t *testing.T, s string) {
	t.Helper()
	for i := 0; i < len(s); i++ {
		if c := s[i]; c < 0x20 || c > 0x7e || c == '|' || c == '\'' {
			t.Errorf("%q holds the byte %#x at offset %d, want printable ASCII without | and '", s, c, i)
			return
		}
	}
}

func TestAppendString(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "empty", in: "", want: `""`},
		{name: "plain", in: "Xid 79: GPU has fallen off the bus", want: `"Xid 79: GPU has fallen off the bus"`},
		{name: "quote_and_backslash", in: `a"b\c`, want: `"a\"b\\c"`},
		{name: "pipe", in: "a|b", want: `"a\u007cb"`},
		{name: "single_quote", in: "it's", want: `"it\u0027s"`},
		{name: "printable_punctuation_unchanged", in: "<>&$`;(){}[]*?!#~=,^/", want: "\"<>&$`;(){}[]*?!#~=,^/\""},
		{name: "space_and_tilde_are_the_bounds", in: " ~", want: `" ~"`},
		{name: "control_characters", in: "a\nb\tc\rd\x00e\x1bf\x1f", want: `"a\u000ab\u0009c\u000dd\u0000e\u001bf\u001f"`},
		{name: "delete", in: "a\x7fb", want: `"a\u007fb"`},
		{name: "latin", in: "température", want: `"temp\u00e9rature"`},
		{name: "cjk", in: "温度", want: `"\u6e29\u5ea6"`},
		{name: "surrogate_pair", in: "🔥", want: `"\ud83d\udd25"`},
		{name: "highest_code_point", in: "\U0010ffff", want: `"\udbff\udfff"`},
		{name: "bidi_override", in: "a\u202eb", want: `"a\u202eb"`},
		{name: "zero_width_and_line_separator", in: "\u200b\u2028\ufeff", want: `"\u200b\u2028\ufeff"`},
		{name: "invalid_utf8", in: "a\xffb", want: `"a\ufffdb"`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := string(appendString(nil, tc.in))

			if got != tc.want {
				t.Errorf("appendString(nil, %q) = %s, want %s", tc.in, got, tc.want)
			}
			assertCommandSafe(t, got)
			var decoded string
			if err := json.Unmarshal([]byte(got), &decoded); err != nil {
				t.Fatalf("json.Unmarshal(%s) failed: %v", got, err)
			}
			if want := strings.ToValidUTF8(tc.in, "\ufffd"); decoded != want {
				t.Errorf("appendString(nil, %q) decodes to %q, want %q", tc.in, decoded, want)
			}
		})
	}
}

func TestAppendString_EveryCodePointBelow0x3000(t *testing.T) {
	var in strings.Builder
	for r := rune(0); r < 0x3000; r++ {
		in.WriteRune(r)
	}

	got := string(appendString(nil, in.String()))

	assertCommandSafe(t, got)
	var decoded string
	if err := json.Unmarshal([]byte(got), &decoded); err != nil {
		t.Fatalf("json.Unmarshal of the escaped string failed: %v", err)
	}
	if decoded != in.String() {
		t.Errorf("appendString of all code points below U+3000 does not decode to its input")
	}
}

func TestAppendEscapedJSON(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{name: "node", raw: `{"node":{}}`, want: `{"node":{}}`},
		{name: "gpu", raw: `{"gpu":{"uuid":"GPU-3333"}}`, want: `{"gpu":{"uuid":"GPU-3333"}}`},
		{name: "numbers_and_literals_unchanged", raw: `{"node":{"a":1.0,"b":1e2,"c":-0,"d":true,"e":null,"f":[1,2]}}`, want: `{"node":{"a":1.0,"b":1e2,"c":-0,"d":true,"e":null,"f":[1,2]}}`},
		{name: "pipe_and_quote_in_value", raw: `{"gpu":{"uuid":"a|b'c"}}`, want: `{"gpu":{"uuid":"a\u007cb\u0027c"}}`},
		{name: "pipe_and_quote_in_key", raw: `{"node":{"a|b'c":1}}`, want: `{"node":{"a\u007cb\u0027c":1}}`},
		{name: "non_ascii", raw: `{"gpu":{"uuid":"é温🔥"}}`, want: `{"gpu":{"uuid":"\u00e9\u6e29\ud83d\udd25"}}`},
		{name: "delete", raw: "{\"gpu\":{\"uuid\":\"a\x7fb\"}}", want: `{"gpu":{"uuid":"a\u007fb"}}`},
		{name: "invalid_utf8", raw: "{\"gpu\":{\"uuid\":\"a\xffb\"}}", want: `{"gpu":{"uuid":"a\ufffdb"}}`},
		{name: "escape_sequences_as_received", raw: `{"gpu":{"uuid":"a\n\t\/\u00E9\ud83d\udd25\\"}}`, want: `{"gpu":{"uuid":"a\n\t\/\u00E9\ud83d\udd25\\"}}`},
		{name: "escaped_quote_does_not_end_the_string", raw: `{"gpu":{"uuid":"a\"|\"b"}}`, want: `{"gpu":{"uuid":"a\"\u007c\"b"}}`},
		{name: "escaped_backslash_ends_before_the_quote", raw: `{"gpu":{"uuid":"a\\","x":"|"}}`, want: `{"gpu":{"uuid":"a\\","x":"\u007c"}}`},
		{name: "braces_and_commas_inside_strings", raw: `{"gpu":{"uuid":"{,}[:]"}}`, want: `{"gpu":{"uuid":"{,}[:]"}}`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := string(appendEscapedJSON(nil, []byte(tc.raw)))

			if got != tc.want {
				t.Errorf("appendEscapedJSON(nil, %s) = %s, want %s", tc.raw, got, tc.want)
			}
			assertCommandSafe(t, got)
			var gotValue, wantValue any
			if err := json.Unmarshal([]byte(got), &gotValue); err != nil {
				t.Fatalf("json.Unmarshal(%s) failed: %v", got, err)
			}
			if err := json.Unmarshal([]byte(tc.raw), &wantValue); err != nil {
				t.Fatalf("json.Unmarshal(%s) failed: %v", tc.raw, err)
			}
			if diff := cmp.Diff(wantValue, gotValue); diff != "" {
				t.Errorf("appendEscapedJSON(nil, %s) changed the value (-want +got):\n%s", tc.raw, diff)
			}
		})
	}
}

func TestErrorMessage(t *testing.T) {
	const limit = maxErrorMessageBytes
	keep := limit - len(truncationSuffix) // bytes kept in front of the suffix
	tests := []struct {
		name          string
		messages      []string
		want          string
		wantTruncated bool
	}{
		{name: "nil", messages: nil, want: ""},
		{name: "empty", messages: []string{}, want: ""},
		{name: "one", messages: []string{"Xid 79"}, want: "Xid 79"},
		{name: "joined", messages: []string{"a", "b", "c"}, want: "a; b; c"},
		{name: "empty_messages_are_joined_too", messages: []string{"", "a", ""}, want: "; a; "},
		{name: "at_the_limit", messages: []string{strings.Repeat("a", limit)}, want: strings.Repeat("a", limit)},
		{name: "one_byte_over", messages: []string{strings.Repeat("a", limit+1)}, want: strings.Repeat("a", keep) + truncationSuffix, wantTruncated: true},
		{
			name:          "over_only_after_joining",
			messages:      []string{strings.Repeat("a", limit/2), strings.Repeat("b", limit/2)},
			want:          strings.Repeat("a", limit/2) + "; " + strings.Repeat("b", keep-limit/2-2) + truncationSuffix,
			wantTruncated: true,
		},
		{
			// The cut would fall inside the 2-byte rune, so the rune is
			// dropped and the result is one byte short of the limit.
			name:          "cut_inside_a_two_byte_rune",
			messages:      []string{strings.Repeat("a", keep-1) + "é" + strings.Repeat("a", 100)},
			want:          strings.Repeat("a", keep-1) + truncationSuffix,
			wantTruncated: true,
		},
		{
			name:          "cut_after_a_two_byte_rune",
			messages:      []string{strings.Repeat("a", keep-2) + "é" + strings.Repeat("a", 100)},
			want:          strings.Repeat("a", keep-2) + "é" + truncationSuffix,
			wantTruncated: true,
		},
		{
			name:          "cut_inside_a_four_byte_rune",
			messages:      []string{strings.Repeat("a", keep-3) + "🔥" + strings.Repeat("a", 100)},
			want:          strings.Repeat("a", keep-3) + truncationSuffix,
			wantTruncated: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, gotTruncated := errorMessage(tc.messages)

			if got != tc.want || gotTruncated != tc.wantTruncated {
				t.Errorf("errorMessage(%q) = %q, %t, want %q, %t", tc.messages, got, gotTruncated, tc.want, tc.wantTruncated)
			}
			if len(got) > limit {
				t.Errorf("errorMessage(%q) is %d bytes, want at most %d", tc.messages, len(got), limit)
			}
			if !utf8.ValidString(got) {
				t.Errorf("errorMessage(%q) = %q is not valid UTF-8", tc.messages, got)
			}
		})
	}
}

func TestFaultBehaviors(t *testing.T) {
	diagnosed := func(categories ...string) diagnosedEntity {
		var d diagnosedEntity
		for i, c := range categories {
			d.Verdicts = append(d.Verdicts, verdict{ID: json.RawMessage(fmt.Sprintf(`"v%d"`, i)), Category: c})
		}
		return d
	}
	tests := []struct {
		name         string
		diagnosis    []diagnosedEntity
		want         []string
		wantWarnings int
	}{
		{name: "no_diagnosis", diagnosis: nil, want: []string{"BEHAVIOR_UNSPECIFIED"}, wantWarnings: 1},
		{name: "entity_without_verdicts", diagnosis: []diagnosedEntity{diagnosed()}, want: []string{"BEHAVIOR_UNSPECIFIED"}, wantWarnings: 1},
		{name: "no_category", diagnosis: []diagnosedEntity{diagnosed("", "")}, want: []string{"BEHAVIOR_UNSPECIFIED"}, wantWarnings: 1},
		{name: "performance", diagnosis: []diagnosedEntity{diagnosed("PERFORMANCE")}, want: []string{"PERFORMANCE"}},
		{name: "silent_data_corruption", diagnosis: []diagnosedEntity{diagnosed("SILENT_DATA_CORRUPTION")}, want: []string{"SILENT_DATA_CORRUPTION"}},
		{name: "unrecoverable_gpu_error", diagnosis: []diagnosedEntity{diagnosed("UNRECOVERABLE_GPU_ERROR")}, want: []string{"UNRECOVERABLE_GPU_ERROR"}},
		{name: "explicit_unspecified_does_not_warn", diagnosis: []diagnosedEntity{diagnosed("BEHAVIOR_UNSPECIFIED")}, want: []string{"BEHAVIOR_UNSPECIFIED"}},
		{
			name:      "request_order_across_entities_not_sorted",
			diagnosis: []diagnosedEntity{diagnosed("UNRECOVERABLE_GPU_ERROR"), diagnosed("SILENT_DATA_CORRUPTION", "PERFORMANCE")},
			want:      []string{"UNRECOVERABLE_GPU_ERROR", "SILENT_DATA_CORRUPTION", "PERFORMANCE"},
		},
		{
			name:      "duplicates_keep_the_first_position",
			diagnosis: []diagnosedEntity{diagnosed("PERFORMANCE", "UNRECOVERABLE_GPU_ERROR"), diagnosed("PERFORMANCE"), diagnosed("UNRECOVERABLE_GPU_ERROR")},
			want:      []string{"PERFORMANCE", "UNRECOVERABLE_GPU_ERROR"},
		},
		{name: "empty_category_ignored_next_to_a_behavior", diagnosis: []diagnosedEntity{diagnosed("", "PERFORMANCE", "")}, want: []string{"PERFORMANCE"}},
		{name: "unsupported_category", diagnosis: []diagnosedEntity{diagnosed("THERMAL")}, want: []string{"BEHAVIOR_UNSPECIFIED"}, wantWarnings: 1},
		{name: "category_is_case_sensitive", diagnosis: []diagnosedEntity{diagnosed("performance")}, want: []string{"BEHAVIOR_UNSPECIFIED"}, wantWarnings: 1},
		{
			name:         "unsupported_category_keeps_its_position",
			diagnosis:    []diagnosedEntity{diagnosed("PERFORMANCE", "THERMAL", "SILENT_DATA_CORRUPTION")},
			want:         []string{"PERFORMANCE", "BEHAVIOR_UNSPECIFIED", "SILENT_DATA_CORRUPTION"},
			wantWarnings: 1,
		},
		{
			name:         "every_unsupported_category_warns_once_reported",
			diagnosis:    []diagnosedEntity{diagnosed("THERMAL", "POWER", "BEHAVIOR_UNSPECIFIED")},
			want:         []string{"BEHAVIOR_UNSPECIFIED"},
			wantWarnings: 2,
		},
		{
			// The id is only logged, so a verdict without one counts like
			// any other.
			name: "verdicts_without_id",
			diagnosis: []diagnosedEntity{
				{Verdicts: []verdict{{Category: "PERFORMANCE"}, {ID: json.RawMessage(`""`), Category: "SILENT_DATA_CORRUPTION"}}},
				{Verdicts: []verdict{{Category: "HARDWARE_FAULT"}, {}, {ID: json.RawMessage(`""`)}}},
			},
			want:         []string{"PERFORMANCE", "SILENT_DATA_CORRUPTION", "BEHAVIOR_UNSPECIFIED"},
			wantWarnings: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var w warnings

			got := faultBehaviors(tc.diagnosis, w.warnf)

			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("faultBehaviors(%+v) mismatch (-want +got):\n%s", tc.diagnosis, diff)
			}
			if len(w.lines) != tc.wantWarnings {
				t.Errorf("faultBehaviors(%+v) logged %d warnings %q, want %d", tc.diagnosis, len(w.lines), w.lines, tc.wantWarnings)
			}
		})
	}
}

func TestBuildDescription_Canonical(t *testing.T) {
	req := mustDecode(t, canonicalRequest)
	var w warnings

	got, err := buildDescription(req.Journey, canonicalLogDir+".tar.gz", w.warnf)

	if err != nil {
		t.Fatalf("buildDescription() failed: %v", err)
	}
	want := `{"version":"1.1","plugin_version":"0.1.0","health_checks":[` +
		`{"name":"gpu_xid_79","target":{"node":{}},"error_message":"Xid 79: GPU has fallen off the bus"},` +
		`{"name":"gpu_sensor_throttle","target":{"gpu":{"uuid":"GPU-3333"}},"error_message":"Thermal slowdown active"}],` +
		`"recovery_actions_taken":[{"action":"reboot-os","timestamp":"2026-10-22T01:15:12Z"}],` +
		`"log_path":"/var/log/gpu-health-recovery/journey_logs/550e8400-e29b-41d4-a716-446655440000.tar.gz"}`
	if got != want {
		t.Errorf("buildDescription() =\n%s\nwant\n%s", got, want)
	}
	if len(w.lines) != 0 {
		t.Errorf("buildDescription() logged warnings %q, want none", w.lines)
	}
}

func TestBuildDescription_Shape(t *testing.T) {
	tests := []struct {
		name    string
		journey *journey
		logPath string
		want    string
	}{
		{
			name:    "no_actions_and_no_log_path_leave_the_keys_out",
			journey: &journey{Failures: []failedCheck{nodeFailure("c", "m")}},
			want:    `{"version":"1.1","plugin_version":"0.1.0","health_checks":[{"name":"c","target":{"node":{}},"error_message":"m"}]}`,
		},
		{
			name:    "no_messages_is_an_empty_error_message",
			journey: &journey{Failures: []failedCheck{{CheckID: "c", Entity: nodeEntity()}}},
			want:    `{"version":"1.1","plugin_version":"0.1.0","health_checks":[{"name":"c","target":{"node":{}},"error_message":""}]}`,
		},
		{
			name:    "messages_are_joined",
			journey: &journey{Failures: []failedCheck{{CheckID: "c", Entity: nodeEntity(), Messages: []string{"a", "b"}}}},
			want:    `{"version":"1.1","plugin_version":"0.1.0","health_checks":[{"name":"c","target":{"node":{}},"error_message":"a; b"}]}`,
		},
		{
			name: "one_check_on_two_gpus_is_two_entries_in_request_order",
			journey: &journey{Failures: []failedCheck{
				{CheckID: "gpu_ecc", Entity: entity{raw: []byte(`{"gpu":{"uuid":"GPU-2"}}`), hasGPU: true, gpuUUID: "GPU-2"}},
				{CheckID: "gpu_ecc", Entity: entity{raw: []byte(`{"gpu":{"uuid":"GPU-1"}}`), hasGPU: true, gpuUUID: "GPU-1"}},
			}},
			want: `{"version":"1.1","plugin_version":"0.1.0","health_checks":[` +
				`{"name":"gpu_ecc","target":{"gpu":{"uuid":"GPU-2"}},"error_message":""},` +
				`{"name":"gpu_ecc","target":{"gpu":{"uuid":"GPU-1"}},"error_message":""}]}`,
		},
		{
			name: "actions_in_request_order_with_only_action_and_timestamp",
			journey: &journey{
				Failures: []failedCheck{nodeFailure("c", "m")},
				ActionsTaken: []actionTaken{
					{Action: "reboot-os", Timestamp: "2026-10-22T01:15:12Z"},
					{Action: "hold-node", Timestamp: "not a timestamp"},
				},
			},
			want: `{"version":"1.1","plugin_version":"0.1.0","health_checks":[{"name":"c","target":{"node":{}},"error_message":"m"}],` +
				`"recovery_actions_taken":[{"action":"reboot-os","timestamp":"2026-10-22T01:15:12Z"},{"action":"hold-node","timestamp":"not a timestamp"}]}`,
		},
		{
			name:    "log_path_without_actions",
			journey: &journey{Failures: []failedCheck{nodeFailure("c", "m")}},
			logPath: "/logs/id.tar.gz",
			want:    `{"version":"1.1","plugin_version":"0.1.0","health_checks":[{"name":"c","target":{"node":{}},"error_message":"m"}],"log_path":"/logs/id.tar.gz"}`,
		},
		{
			name: "every_string_is_escaped",
			journey: &journey{
				Failures: []failedCheck{{
					CheckID:  "c|'é",
					Entity:   entity{raw: []byte(`{"gpu":{"uuid":"G|'é"}}`), hasGPU: true, gpuUUID: "G|'é"},
					Messages: []string{"m|'é\n"},
				}},
				ActionsTaken: []actionTaken{{Action: "a|'é", Timestamp: "t|'é"}},
			},
			logPath: "/l|'é.tar.gz",
			want: `{"version":"1.1","plugin_version":"0.1.0","health_checks":[` +
				`{"name":"c\u007c\u0027\u00e9","target":{"gpu":{"uuid":"G\u007c\u0027\u00e9"}},"error_message":"m\u007c\u0027\u00e9\u000a"}],` +
				`"recovery_actions_taken":[{"action":"a\u007c\u0027\u00e9","timestamp":"t\u007c\u0027\u00e9"}],` +
				`"log_path":"/l\u007c\u0027\u00e9.tar.gz"}`,
		},
		{
			name:    "a_check_named_truncated_keeps_its_target",
			journey: &journey{Failures: []failedCheck{nodeFailure("truncated", "m")}},
			want:    `{"version":"1.1","plugin_version":"0.1.0","health_checks":[{"name":"truncated","target":{"node":{}},"error_message":"m"}]}`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var w warnings

			got, err := buildDescription(tc.journey, tc.logPath, w.warnf)

			if err != nil {
				t.Fatalf("buildDescription() failed: %v", err)
			}
			if got != tc.want {
				t.Errorf("buildDescription() =\n%s\nwant\n%s", got, tc.want)
			}
			assertCommandSafe(t, got)
			if len(w.lines) != 0 {
				t.Errorf("buildDescription() logged warnings %q, want none", w.lines)
			}
		})
	}
}

func TestBuildDescription_TruncatesLongErrorMessage(t *testing.T) {
	// Every character of the message takes six bytes once escaped, so the
	// cap is shown to apply before escaping.
	long := strings.Repeat("|", maxErrorMessageBytes+1)
	j := &journey{Failures: []failedCheck{nodeFailure("short", "m"), nodeFailure("long", long)}}
	var w warnings

	got, err := buildDescription(j, "", w.warnf)

	if err != nil {
		t.Fatalf("buildDescription() failed: %v", err)
	}
	_, checks := decodeDescription(t, got)
	if len(checks) != 2 {
		t.Fatalf("buildDescription() has %d health checks, want 2", len(checks))
	}
	want := strings.Repeat("|", maxErrorMessageBytes-len(truncationSuffix)) + truncationSuffix
	if gotMessage := *checks[1].ErrorMessage; gotMessage != want {
		t.Errorf("buildDescription() error_message is %d bytes %q, want %d bytes ending in %q", len(gotMessage), gotMessage, len(want), truncationSuffix)
	}
	if len(w.lines) != 1 || !strings.Contains(w.lines[0], "journey.failures[1]") {
		t.Errorf("buildDescription() logged warnings %q, want one that names journey.failures[1]", w.lines)
	}
}

// sizedJourney returns a journey with n node failures, and no actions or
// log path, whose description is exactly size bytes long when it is not
// truncated.
func sizedJourney(t *testing.T, n, size int) *journey {
	t.Helper()
	j := &journey{}
	for i := 0; i < n; i++ {
		j.Failures = append(j.Failures, failedCheck{CheckID: "c", Entity: nodeEntity(), Messages: []string{""}})
	}
	// With empty messages the description is far below the cap.
	base, err := buildDescription(j, "", func(string, ...any) {})
	if err != nil {
		t.Fatalf("buildDescription() of %d empty checks failed: %v", n, err)
	}
	padding := size - len(base)
	if padding < 0 || padding > n*maxErrorMessageBytes {
		t.Fatalf("cannot reach %d bytes with %d checks", size, n)
	}
	for i := range j.Failures {
		share := padding / (n - i)
		j.Failures[i].Messages = []string{strings.Repeat("a", share)}
		padding -= share
	}
	return j
}

func TestBuildDescription_SizeCap(t *testing.T) {
	const n = 40

	t.Run("exactly_at_the_cap_is_not_truncated", func(t *testing.T) {
		testBuildDescriptionAtCap(t, n)
	})
	t.Run("one_byte_over_the_cap_replaces_the_tail_with_the_marker", func(t *testing.T) {
		testBuildDescriptionOneByteOverCap(t, n)
	})
	t.Run("keeps_as_many_leading_checks_as_fit", testBuildDescriptionLeadingChecksFit)
	t.Run("no_check_fits_leaves_only_the_marker_counting_every_check", testBuildDescriptionMarkerOnly)
	t.Run("fixed_fields_over_the_cap_is_an_error", testBuildDescriptionFixedOverCap)
}

func testBuildDescriptionAtCap(t *testing.T, n int) {
	t.Helper()
	j := sizedJourney(t, n, maxDescriptionBytes)
	var w warnings

	got, err := buildDescription(j, "", w.warnf)

	if err != nil {
		t.Fatalf("buildDescription() failed: %v", err)
	}
	if len(got) != maxDescriptionBytes {
		t.Errorf("buildDescription() is %d bytes, want %d", len(got), maxDescriptionBytes)
	}
	_, checks := decodeDescription(t, got)
	if len(checks) != n {
		t.Errorf("buildDescription() has %d health checks, want %d", len(checks), n)
	}
	for i, c := range checks {
		if c.Target == nil {
			t.Errorf("buildDescription() health check %d has no target: it is a marker", i)
		}
	}
	if len(w.lines) != 0 {
		t.Errorf("buildDescription() logged warnings %q, want none", w.lines)
	}
}

func testBuildDescriptionOneByteOverCap(t *testing.T, n int) {
	t.Helper()
	j := sizedJourney(t, n, maxDescriptionBytes+1)
	var w warnings

	got, err := buildDescription(j, "", w.warnf)

	if err != nil {
		t.Fatalf("buildDescription() failed: %v", err)
	}
	if len(got) > maxDescriptionBytes {
		t.Errorf("buildDescription() is %d bytes, want at most %d", len(got), maxDescriptionBytes)
	}
	_, checks := decodeDescription(t, got)
	// The marker is shorter than the check it replaces, so only the last
	// check is omitted.
	if len(checks) != n {
		t.Fatalf("buildDescription() has %d health check entries, want %d: %d checks and the marker", len(checks), n, n-1)
	}
	for i, c := range checks[:n-1] {
		if c.Name != "c" || c.Target == nil {
			t.Errorf("buildDescription() health check %d = %+v, want the check as received", i, c)
		}
	}
	marker := checks[n-1]
	if marker.Name != "truncated" || marker.Target != nil || marker.ErrorMessage == nil || *marker.ErrorMessage != "1 additional health checks omitted; see journey log" {
		t.Errorf("buildDescription() last health check = %s, want the marker for 1 omitted check, without target", got[strings.LastIndex(got, `{"name"`):])
	}
	if len(w.lines) != 1 {
		t.Errorf("buildDescription() logged warnings %q, want one", w.lines)
	}
}

func testBuildDescriptionLeadingChecksFit(t *testing.T) {
	t.Helper()
	// 100 checks of about 1 KiB each: about 31 fit.
	j := &journey{}
	for i := 0; i < 100; i++ {
		j.Failures = append(j.Failures, nodeFailure(fmt.Sprintf("check_%03d", i), strings.Repeat("a", 1000)))
	}
	var w warnings

	got, err := buildDescription(j, "", w.warnf)

	if err != nil {
		t.Fatalf("buildDescription() failed: %v", err)
	}
	if len(got) > maxDescriptionBytes {
		t.Fatalf("buildDescription() is %d bytes, want at most %d", len(got), maxDescriptionBytes)
	}
	d, checks := decodeDescription(t, got)
	kept := len(checks) - 1
	for i, c := range checks[:kept] {
		if want := fmt.Sprintf("check_%03d", i); c.Name != want || c.Target == nil {
			t.Errorf("buildDescription() health check %d = %+v, want %s with its target", i, c, want)
		}
	}
	wantMarker := fmt.Sprintf(`{"name":"truncated","error_message":"%d additional health checks omitted; see journey log"}`, 100-kept)
	if gotMarker := string(d.HealthChecks[kept]); gotMarker != wantMarker {
		t.Errorf("buildDescription() last health check = %s, want the marker %s", gotMarker, wantMarker)
	}
	// One more check would not have fit: the kept checks, the next one
	// and a marker are over the cap.
	next := healthCheck(kept, j.Failures[kept], func(string, ...any) {})
	withNext := len(got) + len(next) + 1
	if withNext <= maxDescriptionBytes {
		t.Errorf("buildDescription() kept %d checks in %d bytes, but check %d (%d bytes) would also fit", kept, len(got), kept, len(next))
	}
}

func testBuildDescriptionMarkerOnly(t *testing.T) {
	t.Helper()
	// One action pads the fixed fields to 300 bytes below the cap.
	j := &journey{
		Failures:     []failedCheck{nodeFailure("a", strings.Repeat("a", 500)), nodeFailure("b", "m"), nodeFailure("c", "m")},
		ActionsTaken: []actionTaken{{Action: strings.Repeat("x", maxDescriptionBytes-400), Timestamp: "t"}},
	}
	var w warnings

	got, err := buildDescription(j, "", w.warnf)

	if err != nil {
		t.Fatalf("buildDescription() failed: %v", err)
	}
	if len(got) > maxDescriptionBytes {
		t.Errorf("buildDescription() is %d bytes, want at most %d", len(got), maxDescriptionBytes)
	}
	d, checks := decodeDescription(t, got)
	if len(checks) != 1 || checks[0].Name != "truncated" || checks[0].Target != nil || *checks[0].ErrorMessage != "3 additional health checks omitted; see journey log" {
		t.Errorf("buildDescription() health_checks = %s, want only the marker for 3 omitted checks", d.HealthChecks)
	}
	if len(d.ActionsTaken) != 1 {
		t.Errorf("buildDescription() has %d recovery_actions_taken, want 1: they are never truncated", len(d.ActionsTaken))
	}
}

func testBuildDescriptionFixedOverCap(t *testing.T) {
	t.Helper()
	j := &journey{Failures: []failedCheck{nodeFailure("a", "m"), nodeFailure("b", "m")}}
	for i := 0; i < 700; i++ {
		j.ActionsTaken = append(j.ActionsTaken, actionTaken{Action: "reboot-os", Timestamp: "2026-10-22T01:15:12Z"})
	}
	// The description with health_checks reduced to the marker, built
	// independently. Every string in it is plain ASCII.
	markerOnly := encode(t, object{
		"version":                "1.1",
		"plugin_version":         "0.1.0",
		"health_checks":          []any{object{"name": "truncated", "error_message": "2 additional health checks omitted; see journey log"}},
		"recovery_actions_taken": j.ActionsTaken,
		"log_path":               "/logs/id.tar.gz",
	})
	want := fmt.Sprintf("description too large: %d bytes without health checks, want at most 32768", len(markerOnly))

	got, err := buildDescription(j, "/logs/id.tar.gz", func(string, ...any) {})

	if err == nil || err.Error() != want {
		t.Errorf("buildDescription() = %d bytes, %v, want error %q", len(got), err, want)
	}
}
