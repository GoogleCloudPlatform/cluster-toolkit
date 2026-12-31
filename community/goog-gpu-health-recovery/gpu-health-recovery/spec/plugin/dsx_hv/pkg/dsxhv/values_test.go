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
	"encoding/json"
	"strings"
	"testing"
)

// observed decodes an observed_values object.
func observed(t *testing.T, s string) map[string]json.RawMessage {
	t.Helper()
	if s == "" {
		return nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatalf("observed(%s): %v", s, err)
	}
	return m
}

// encode returns the JSON encoding of v.
func encode(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal(%v): %v", v, err)
	}
	return string(b)
}

func TestShapeValues(t *testing.T) {
	const bigInt = "123456789012345678901234567890"
	for _, tc := range []struct {
		name     string
		checkID  string
		observed string
		want     string
	}{
		// Direct values: only emittedValues, preserving exact literals.
		{name: "power limit drops gpu_id and extra keys", checkID: "gpu_power_limit",
			observed: `{"gpu_id":"GPU-1","power_limit_w":1400,"enforced_power_limit_w":1400,"gpu_pstate":0,"nested":{"a":[1]},"flag":true,"s":"ü"}`,
			want:     `{"enforced_power_limit_w":1400,"power_limit_w":1400}`},
		{name: "exact float and big ints", checkID: "gpu_power_limit",
			observed: `{"power_limit_w":` + bigInt + `,"enforced_power_limit_w":-9223372036854775809}`,
			want:     `{"enforced_power_limit_w":-9223372036854775809,"power_limit_w":` + bigInt + `}`},
		{name: "float not representable as float64", checkID: "gpu_average_power_draw",
			observed: `{"average_power_draw_w":242.38600000000000001}`,
			want:     `{"average_power_draw_w":242.38600000000000001}`},
		{name: "booleans", checkID: "gpu_sensor_throttle",
			observed: `{"hw_slowdown":false,"hw_thermal_slowdown":true,"hw_power_brake_slowdown":false}`,
			want:     `{"hw_power_brake_slowdown":false,"hw_slowdown":false,"hw_thermal_slowdown":true}`},
		// Direct values of an unexpected type pass through unchanged.
		{name: "wrong-typed direct values", checkID: "gpu_power_limit",
			observed: `{"power_limit_w":"1400","enforced_power_limit_w":true}`,
			want:     `{"enforced_power_limit_w":true,"power_limit_w":"1400"}`},
		{name: "object and array direct values", checkID: "nvlink_bandwidth_count_speed",
			observed: `{"link_count":{"n":18},"speed_mbytes_per_sec":[1]}`,
			want:     `{"link_count":{"n":18},"speed_mbytes_per_sec":[1]}`},
		// cpu_count derived values.
		{name: "cpu all online", checkID: "cpu_count", observed: `{"numa_node_count":34,"online_cpu_count":144,"possible_cpu_count":144}`, want: `{"offline_cpu_count":0}`},
		{name: "cpu one offline", checkID: "cpu_count", observed: `{"online_cpu_count":143,"possible_cpu_count":144}`, want: `{"offline_cpu_count":1}`},
		{name: "cpu more online than possible", checkID: "cpu_count", observed: `{"online_cpu_count":145,"possible_cpu_count":144}`, want: `{"offline_cpu_count":-1}`},
		{name: "cpu beyond int64", checkID: "cpu_count", observed: `{"online_cpu_count":1,"possible_cpu_count":` + bigInt + `}`, want: `{"offline_cpu_count":123456789012345678901234567889}`},
		// rdma_linkflap_fatal derived values.
		{name: "rdma null", checkID: "rdma_linkflap_fatal", observed: `{"outage_durations":null,"flap_events":null,"since":"x"}`, want: `{"max_outage_seconds":0}`},
		{name: "rdma empty", checkID: "rdma_linkflap_fatal", observed: `{"outage_durations":[]}`, want: `{"max_outage_seconds":0}`},
		{name: "rdma zero", checkID: "rdma_linkflap_fatal", observed: `{"outage_durations":[0]}`, want: `{"max_outage_seconds":0}`},
		{name: "rdma max", checkID: "rdma_linkflap_fatal", observed: `{"outage_durations":[12,45,7]}`, want: `{"max_outage_seconds":45}`},
		{name: "rdma repeated", checkID: "rdma_linkflap_fatal", observed: `{"outage_durations":[33,33]}`, want: `{"max_outage_seconds":33}`},
		{name: "rdma fraction floors", checkID: "rdma_linkflap_fatal", observed: `{"outage_durations":[29.9,30.5]}`, want: `{"max_outage_seconds":30}`},
		{name: "rdma fraction just under the threshold floors", checkID: "rdma_linkflap_fatal", observed: `{"outage_durations":[29.9]}`, want: `{"max_outage_seconds":29}`},
		// Critical XID checks.
		{name: "xid unobserved null map", checkID: "gpu_xid_79", observed: `{"xid_counts":null,"fatal_xid_counts":null,"events":[],"event_count":0,"since":"boot"}`, want: `{"xid_counts":{"79":0}}`},
		{name: "xid unobserved key", checkID: "gpu_xid_79", observed: `{"xid_counts":{"13":2},"since":"boot"}`, want: `{"xid_counts":{"79":0}}`},
		{name: "xid observed", checkID: "gpu_xid_79", observed: `{"xid_counts":{"13":1,"79":1,"999":1},"fatal_xid_counts":{"144":1},"event_count":3}`, want: `{"xid_counts":{"79":1}}`},
		{name: "xid 151 observed", checkID: "gpu_xid_151", observed: `{"gpu_id":"GPU-1","pci_address":"0008:06:00","xid_counts":{"151":2}}`, want: `{"xid_counts":{"151":2}}`},
		{name: "xid 159 unobserved null map", checkID: "gpu_xid_159", observed: `{"gpu_id":"","pci_address":"","xid_counts":null}`, want: `{"xid_counts":{"159":0}}`},
		// NVLink5 XID checks read only fatal_xid_counts.
		{name: "nvlink5 fatal", checkID: "gpu_xid_149", observed: `{"xid_counts":{"149":1},"fatal_xid_counts":{"149":1}}`, want: `{"fatal_xid_counts":{"149":1}}`},
		{name: "nvlink5 non-fatal", checkID: "gpu_xid_149", observed: `{"xid_counts":{"149":1},"fatal_xid_counts":null}`, want: `{"fatal_xid_counts":{"149":0}}`},
		{name: "nvlink5 unobserved", checkID: "gpu_xid_144", observed: `{"fatal_xid_counts":{"145":2}}`, want: `{"fatal_xid_counts":{"144":0}}`},
		// NVLink5 subtype checks read sub_xid_code_counts under uppercase hex "149.<SUBCODE>".
		{name: "subtype observed", checkID: "gpu_xid_149_4", observed: `{"gpu_id":"GPU-1","sub_xid_code_counts":{"149.4":1,"149.2A":2}}`, want: `{"sub_xid_code_counts":{"149.4":1}}`},
		{name: "subtype two-digit subcode", checkID: "gpu_xid_149_2a", observed: `{"sub_xid_code_counts":{"149.4":1,"149.2A":2}}`, want: `{"sub_xid_code_counts":{"149.2A":2}}`},
		{name: "subtype unobserved null map", checkID: "gpu_xid_149_2b", observed: `{"gpu_id":"","sub_xid_code_counts":null}`, want: `{"sub_xid_code_counts":{"149.2B":0}}`},
		{name: "subtype unobserved key", checkID: "gpu_xid_149_1", observed: `{"sub_xid_code_counts":{"149.10":1,"149.11":1}}`, want: `{"sub_xid_code_counts":{"149.1":0}}`},
		{name: "subtype of another code is not counted", checkID: "gpu_xid_149_4", observed: `{"sub_xid_code_counts":{"150.4":1,"4":1}}`, want: `{"sub_xid_code_counts":{"149.4":0}}`},
		{name: "subtype key in lower case is not counted", checkID: "gpu_xid_149_2a", observed: `{"sub_xid_code_counts":{"149.2a":3}}`, want: `{"sub_xid_code_counts":{"149.2A":0}}`},
		{name: "subtype ignores xid_counts", checkID: "gpu_xid_149_4", observed: `{"xid_counts":{"149":1},"fatal_xid_counts":{"149":1},"sub_xid_code_counts":{}}`, want: `{"sub_xid_code_counts":{"149.4":0}}`},
		// gpu_xid_154 reads the disruptive actions in recovery_action_counts.
		{name: "recovery actions none", checkID: "gpu_xid_154", observed: `{"gpu_id":"","recovery_action_counts":{}}`,
			want: `{"recovery_action_counts":{"0x1":0,"0x2":0,"0x3":0,"0x4":0,"0x6":0,"0x7":0}}`},
		{name: "recovery actions null map", checkID: "gpu_xid_154", observed: `{"recovery_action_counts":null}`,
			want: `{"recovery_action_counts":{"0x1":0,"0x2":0,"0x3":0,"0x4":0,"0x6":0,"0x7":0}}`},
		{name: "recovery actions observed", checkID: "gpu_xid_154", observed: `{"recovery_action_counts":{"0x1":2,"0x7":1}}`,
			want: `{"recovery_action_counts":{"0x1":2,"0x2":0,"0x3":0,"0x4":0,"0x6":0,"0x7":1}}`},
		{name: "recovery actions that are not evaluated are dropped", checkID: "gpu_xid_154",
			observed: `{"recovery_action_counts":{"0x0":5,"0x5":1,"0x9":1,"unreadable":3,"0X1":4,"0x01":4}}`,
			want:     `{"recovery_action_counts":{"0x1":0,"0x2":0,"0x3":0,"0x4":0,"0x6":0,"0x7":0}}`},
		{name: "a malformed count of an action that is not evaluated is ignored", checkID: "gpu_xid_154",
			observed: `{"recovery_action_counts":{"0x5":"many","0x0":-1,"0x3":1}}`,
			want:     `{"recovery_action_counts":{"0x1":0,"0x2":0,"0x3":1,"0x4":0,"0x6":0,"0x7":0}}`},
		{name: "recovery actions ignore xid_counts", checkID: "gpu_xid_154", observed: `{"xid_counts":{"154":1},"recovery_action_counts":{}}`,
			want: `{"recovery_action_counts":{"0x1":0,"0x2":0,"0x3":0,"0x4":0,"0x6":0,"0x7":0}}`},
		// Not evaluated: empty values, never a collection failure.
		{name: "warning xid", checkID: "gpu_xid_78", observed: `{"xid_counts":{"78":1}}`, want: `{}`},
		{name: "warning subtype", checkID: "gpu_xid_149_26", observed: `{"sub_xid_code_counts":{"149.26":1}}`, want: `{}`},
		{name: "gpu_xid_informational", checkID: "gpu_xid_informational", observed: `{"informational_xid_counts":{"43":1}}`, want: `{}`},
		{name: "gpu_xid_999", checkID: "gpu_xid_999", observed: `{"xid_counts":{"999":1}}`, want: `{}`},
		{name: "gpu_xid_", checkID: "gpu_xid_", observed: `{"xid_counts":{}}`, want: `{}`},
		{name: "gpu_xid_abc", checkID: "gpu_xid_abc", observed: `{"xid_counts":{}}`, want: `{}`},
		{name: "unknown subtype with sub_xid_code_counts", checkID: "gpu_xid_149_ff", observed: `{"sub_xid_code_counts":{"149.FF":3}}`, want: `{}`},
		{name: "unknown subtype without observed_values", checkID: "gpu_xid_149_ff", observed: ``, want: `{}`},
		{name: "upper case subtype", checkID: "gpu_xid_149_2A", observed: `{"sub_xid_code_counts":{"149.2A":1}}`, want: `{}`},
		{name: "subtype of another code", checkID: "gpu_xid_150_4", observed: `{"sub_xid_code_counts":{"150.4":1}}`, want: `{}`},
		{name: "unknown check", checkID: "brand_new_check", observed: `{"anything":1}`, want: `{}`},
		{name: "unknown check without observed_values", checkID: "brand_new_check", observed: ``, want: `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := shapeValues(tc.checkID, observed(t, tc.observed))
			if err != nil {
				t.Fatalf("shapeValues(%s, %s) error = %v, want nil", tc.checkID, tc.observed, err)
			}
			if g := encode(t, got); g != tc.want {
				t.Errorf("shapeValues(%s, %s) = %s, want %s", tc.checkID, tc.observed, g, tc.want)
			}
		})
	}
}

func TestShapeValuesCollectionFailure(t *testing.T) {
	// Missing, null, or malformed emitted values trigger a collection failure.
	for _, tc := range []struct {
		name     string
		checkID  string
		observed string
	}{
		{name: "omitted observed_values", checkID: "gpu_sensor_throttle", observed: ``},
		{name: "empty observed_values", checkID: "gpu_power_limit", observed: `{}`},
		{name: "only gpu_id", checkID: "gpu_power_limit", observed: `{"gpu_id":"GPU-00000001"}`},
		{name: "partial", checkID: "gpu_power_limit", observed: `{"gpu_id":"GPU-00000001","power_limit_w":1400}`},
		{name: "null value", checkID: "gpu_power_limit", observed: `{"power_limit_w":1400,"enforced_power_limit_w":null}`},
		{name: "cpu possible missing", checkID: "cpu_count", observed: `{"online_cpu_count":144}`},
		{name: "cpu possible null", checkID: "cpu_count", observed: `{"online_cpu_count":144,"possible_cpu_count":null}`},
		{name: "cpu online missing", checkID: "cpu_count", observed: `{"possible_cpu_count":144}`},
		{name: "cpu not an integer", checkID: "cpu_count", observed: `{"online_cpu_count":143.5,"possible_cpu_count":144}`},
		{name: "cpu string", checkID: "cpu_count", observed: `{"online_cpu_count":"143","possible_cpu_count":144}`},
		{name: "cpu empty", checkID: "cpu_count", observed: `{}`},
		{name: "xid map not a map", checkID: "gpu_xid_79", observed: `{"xid_counts":[79]}`},
		{name: "xid map string", checkID: "gpu_xid_79", observed: `{"xid_counts":"79"}`},
		{name: "xid count not an integer", checkID: "gpu_xid_79", observed: `{"xid_counts":{"79":"one"}}`},
		{name: "xid empty", checkID: "gpu_xid_79", observed: `{}`},
		{name: "nvlink5 map not a map", checkID: "gpu_xid_149", observed: `{"fatal_xid_counts":1}`},
		{name: "rdma not an array", checkID: "rdma_linkflap_fatal", observed: `{"outage_durations":33}`},
		{name: "rdma negative", checkID: "rdma_linkflap_fatal", observed: `{"outage_durations":[12,-1]}`},
		{name: "rdma string entry", checkID: "rdma_linkflap_fatal", observed: `{"outage_durations":["33"]}`},
		{name: "rdma null entry", checkID: "rdma_linkflap_fatal", observed: `{"outage_durations":[null]}`},
		{name: "rdma empty", checkID: "rdma_linkflap_fatal", observed: `{}`},
		// An absent map or list on a non-empty observed_values (null still
		// means 0).
		{name: "xid map absent", checkID: "gpu_xid_46", observed: `{"since":"boot"}`},
		{name: "nvlink5 map absent", checkID: "gpu_xid_149", observed: `{"xid_counts":{"149":1}}`},
		{name: "subtype map absent", checkID: "gpu_xid_149_4", observed: `{"xid_counts":{"149":1},"fatal_xid_counts":{"149":1}}`},
		{name: "subtype without observed_values", checkID: "gpu_xid_149_2a", observed: ``},
		{name: "subtype map not a map", checkID: "gpu_xid_149_4", observed: `{"sub_xid_code_counts":["149.4"]}`},
		{name: "subtype count not an integer", checkID: "gpu_xid_149_4", observed: `{"sub_xid_code_counts":{"149.4":1.5}}`},
		{name: "recovery action map absent", checkID: "gpu_xid_154", observed: `{"xid_counts":{"154":1}}`},
		{name: "recovery actions without observed_values", checkID: "gpu_xid_154", observed: ``},
		{name: "recovery action map not a map", checkID: "gpu_xid_154", observed: `{"recovery_action_counts":3}`},
		{name: "recovery action count not an integer", checkID: "gpu_xid_154", observed: `{"recovery_action_counts":{"0x1":1,"0x6":"one"}}`},
		{name: "rdma list absent", checkID: "rdma_linkflap_fatal", observed: `{"since":"x"}`},
		// Negative counts (a negative offline_cpu_count result is still valid).
		{name: "negative xid count", checkID: "gpu_xid_79", observed: `{"xid_counts":{"79":-1}}`},
		{name: "negative fatal xid count", checkID: "gpu_xid_149", observed: `{"fatal_xid_counts":{"149":-2}}`},
		{name: "negative subtype count", checkID: "gpu_xid_149_4", observed: `{"sub_xid_code_counts":{"149.4":-1}}`},
		{name: "negative recovery action count", checkID: "gpu_xid_154", observed: `{"recovery_action_counts":{"0x2":-1}}`},
		{name: "negative possible_cpu_count", checkID: "cpu_count", observed: `{"online_cpu_count":1,"possible_cpu_count":-1}`},
		{name: "negative online_cpu_count", checkID: "cpu_count", observed: `{"online_cpu_count":-1,"possible_cpu_count":144}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := shapeValues(tc.checkID, observed(t, tc.observed))
			if err == nil {
				t.Errorf("shapeValues(%s, %s) = %s, want a collection failure", tc.checkID, tc.observed, encode(t, got))
			}
		})
	}
}

// TestShapeValuesReasonBounded checks that a collection-failure reason echoes
// a malformed value on one line and with a bounded length.
func TestShapeValuesReasonBounded(t *testing.T) {
	long := `[` + strings.Repeat(`1,`, 5000) + `1]`
	multiLine := "{\n  \"a\": 1,\n  \"b\": 2\n}"
	multiLineArray := "[\n  1,\n  2\n]"
	for _, tc := range []struct {
		name     string
		checkID  string
		observed string
	}{
		{name: "long xid_counts", checkID: "gpu_xid_79", observed: `{"xid_counts":` + long + `}`},
		{name: "multi-line xid_counts", checkID: "gpu_xid_79", observed: `{"xid_counts":` + multiLineArray + `}`},
		{name: "long outage_durations", checkID: "rdma_linkflap_fatal", observed: `{"outage_durations":{"x":` + long + `}}`},
		{name: "multi-line outage_durations", checkID: "rdma_linkflap_fatal", observed: `{"outage_durations":` + multiLine + `}`},
		{name: "long outage entry", checkID: "rdma_linkflap_fatal", observed: `{"outage_durations":[` + multiLine + `]}`},
		{name: "long cpu count", checkID: "cpu_count", observed: `{"online_cpu_count":` + long + `,"possible_cpu_count":1}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := shapeValues(tc.checkID, observed(t, tc.observed))
			if err == nil {
				t.Fatal("shapeValues() error = nil, want a collection failure")
			}
			checkBounded(t, err.Error())
		})
	}
}

// checkBounded fails when s spans several lines or is longer than a few
// hundred characters.
func checkBounded(t *testing.T, s string) {
	t.Helper()
	if strings.ContainsAny(s, "\n\r") {
		t.Errorf("%q spans several lines", s)
	}
	if len(s) > 2*maxQuotedRaw+200 {
		t.Errorf("%q is %d bytes, want at most %d", s[:100], len(s), 2*maxQuotedRaw+200)
	}
}

func TestQuoteRaw(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{raw: `1`, want: `"1"`},
		{raw: `null`, want: `"null"`},
		{raw: "{\n\"a\":1}", want: `"{\n\"a\":1}"`},
		{raw: strings.Repeat("x", maxQuotedRaw), want: `"` + strings.Repeat("x", maxQuotedRaw) + `"`},
		{raw: strings.Repeat("x", maxQuotedRaw+1), want: `"` + strings.Repeat("x", maxQuotedRaw) + `"...`},
		// The cut counts characters, not bytes.
		{raw: strings.Repeat("é", maxQuotedRaw+1), want: `"` + strings.Repeat("é", maxQuotedRaw) + `"...`},
	} {
		if got := quoteRaw([]byte(tc.raw)); got != tc.want {
			t.Errorf("quoteRaw(%.20q) = %.40q, want %.40q", tc.raw, got, tc.want)
		}
	}
}
