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
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

const (
	pluginDir   = "spec/plugin/dsx_hv"
	testdataDir = pluginDir + "/testdata"
	goldenDir   = pluginDir + "/testdata/golden"
)

// readRepoFile returns the content of a data file, by its path from the
// repository root.
func readRepoFile(t *testing.T, rel string) []byte {
	t.Helper()
	path := filepath.Join("..", "..", "..", "..", "..", rel)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return data
}

// decodeExact decodes JSON keeping number literals (json.Number).
func decodeExact(t *testing.T, data []byte) any {
	t.Helper()
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		t.Fatalf("decode %.200s: %v", data, err)
	}
	return v
}

// mustParseVerdict parses a NodeVerdict that must be valid.
func mustParseVerdict(t *testing.T, stdout string) *nodeVerdict {
	t.Helper()
	v, err := parseVerdict([]byte(stdout))
	if err != nil {
		t.Fatalf("parseVerdict(%.200s) error = %v", stdout, err)
	}
	return v
}

// collectWarnings returns a warn func and the warnings it received.
func collectWarnings() (func(string), *[]string) {
	var ws []string
	return func(s string) { ws = append(ws, s) }, &ws
}

// TestBuildMeasurementsGolden runs the checked-in toolkit/v0.3.2 outputs
// through the mapping and compares with the checked-in measurement goldens.
func TestBuildMeasurementsGolden(t *testing.T) {
	for _, name := range []string{"v032_clean_default_run", "v032_kmsg_all_fail"} {
		t.Run(name, func(t *testing.T) {
			v := mustParseVerdict(t, string(readRepoFile(t, testdataDir+"/"+name+".json")))
			warn, warnings := collectWarnings()
			ms, failures := buildMeasurements(v, warn)
			if len(failures) != 0 {
				t.Errorf("buildMeasurements() collection failures = %v, want none", failures)
			}
			if len(*warnings) != 0 {
				t.Errorf("buildMeasurements() warnings = %q, want none", *warnings)
			}
			got := decodeExact(t, []byte(encode(t, map[string]any{"measurements": ms})))
			want := decodeExact(t, readRepoFile(t, goldenDir+"/"+name+".measurements.json"))
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("buildMeasurements() diff against golden (-want +got):\n%s", diff)
			}
		})
	}
}

func TestBuildMeasurements(t *testing.T) {
	for _, tc := range []struct {
		name         string
		verdict      string
		want         string
		wantFailures []string
		wantWarnings int
	}{
		{
			name:    "null check_results",
			verdict: `{"schema_version":"0.3","check_results":null,"skipped_checks":[]}`,
			want:    `[]`,
		},
		{
			name: "gpu_compute_apps dropped from both lists without retry",
			verdict: `{"schema_version":"0.3",
				"check_results":[{"check_id":"gpu_compute_apps","skipped":false,"messages":["measurement unavailable: x"]}],
				"skipped_checks":[{"check_id":"gpu_compute_apps","skip_reason":"SIGNAL_UNAVAILABLE_DEPLOYMENT_MODEL"}]}`,
			want: `[]`,
		},
		{
			name: "skipped_checks with and without skip_detail, after check_results",
			verdict: `{"schema_version":"0.3",
				"check_results":[{"check_id":"gpu_count","skipped":false,"observed_values":{"gpu_count":4}}],
				"skipped_checks":[
					{"check_id":"rdma_linkflap_fatal","skip_reason":"SENSOR_MISSING","skip_detail":"no measurement of category infiniband was supplied"},
					{"check_id":"nvlink_p2p","skip_reason":"NOT_APPLICABLE","skip_detail":""},
					{"check_id":"cpu_count","skip_reason":"NOT_APPLICABLE"},
					{"check_id":"gpu_count","skip_reason":"","skip_detail":"sensor offline"},
					{"check_id":"numa_node_count","skip_detail":"sensor offline"},
					{"check_id":"nvlink_active","skip_reason":"","skip_detail":""},
					{"check_id":"nvlink_fabric"}]}`,
			want: `[
				{"check_id":"gpu_count","entity":{"node":{}},"messages":[],"values":{"gpu_count":4}},
				{"check_id":"rdma_linkflap_fatal","entity":{"node":{}},"error":"skipped by health-validation: SENSOR_MISSING (no measurement of category infiniband was supplied)","messages":[],"values":{}},
				{"check_id":"nvlink_p2p","entity":{"node":{}},"error":"skipped by health-validation: NOT_APPLICABLE","messages":[],"values":{}},
				{"check_id":"cpu_count","entity":{"node":{}},"error":"skipped by health-validation: NOT_APPLICABLE","messages":[],"values":{}},
				{"check_id":"gpu_count","entity":{"node":{}},"error":"skipped by health-validation: sensor offline","messages":[],"values":{}},
				{"check_id":"numa_node_count","entity":{"node":{}},"error":"skipped by health-validation: sensor offline","messages":[],"values":{}},
				{"check_id":"nvlink_active","entity":{"node":{}},"error":"skipped by health-validation","messages":[],"values":{}},
				{"check_id":"nvlink_fabric","entity":{"node":{}},"error":"skipped by health-validation","messages":[],"values":{}}]`,
		},
		{
			name: "skipped check_results entries are skips, not collection failures",
			verdict: `{"schema_version":"0.3","check_results":[
				{"check_id":"gpu_power_limit","skipped":true,"observed_values":{},"messages":["not supported on this GPU"]},
				{"check_id":"gpu_power_limit","skipped":true},
				{"check_id":"gpu_power_limit","skipped":true,"messages":[""]}]}`,
			want: `[
				{"check_id":"gpu_power_limit","entity":{"node":{}},"error":"skipped by health-validation: not supported on this GPU","messages":["not supported on this GPU"],"values":{}},
				{"check_id":"gpu_power_limit","entity":{"node":{}},"error":"skipped by health-validation","messages":[],"values":{}},
				{"check_id":"gpu_power_limit","entity":{"node":{}},"error":"skipped by health-validation","messages":[""],"values":{}}]`,
		},
		{
			name: "collection failures: messages on empty/omitted, plugin reason when plugin-detected",
			verdict: `{"schema_version":"0.3","check_results":[
				{"check_id":"gpu_sensor_throttle","skipped":false,"severity":"CRITICAL","messages":["measurement unavailable: nvml timeout","second"]},
				{"check_id":"gpu_count","skipped":false,"observed_values":{},"messages":[]},
				{"check_id":"numa_node_count","skipped":false,"observed_values":null,"messages":[""]},
				{"check_id":"gpu_power_limit","skipped":false,"observed_values":{"gpu_id":"GPU-00000001"}},
				{"check_id":"cpu_count","skipped":false,"observed_values":{"online_cpu_count":1,"possible_cpu_count":null},"messages":["unrelated rule message"]},
				{"check_id":"gpu_xid_79","skipped":false,"observed_values":"not an object","messages":[]},
				{"check_id":"brand_new_check","skipped":false,"observed_values":"not an object"}]}`,
			want: `[
				{"check_id":"gpu_sensor_throttle","entity":{"node":{}},"error":"measurement unavailable: nvml timeout","messages":["measurement unavailable: nvml timeout","second"],"values":{}},
				{"check_id":"gpu_count","entity":{"node":{}},"error":"measurement unavailable","messages":[],"values":{}},
				{"check_id":"numa_node_count","entity":{"node":{}},"error":"measurement unavailable","messages":[""],"values":{}},
				{"check_id":"gpu_power_limit","entity":{"gpu":{"uuid":"GPU-00000001"}},"error":"measurement unavailable: observed_values is missing power_limit_w, enforced_power_limit_w","messages":[],"values":{}},
				{"check_id":"cpu_count","entity":{"node":{}},"error":"measurement unavailable: observed_values is missing possible_cpu_count","messages":["unrelated rule message"],"values":{}},
				{"check_id":"gpu_xid_79","entity":{"node":{}},"error":"measurement unavailable: observed_values is not an object: \"\\\"not an object\\\"\"","messages":[],"values":{}},
				{"check_id":"brand_new_check","entity":{"node":{}},"messages":[],"values":{}}]`,
			wantFailures: []string{"gpu_sensor_throttle", "gpu_count", "numa_node_count", "gpu_power_limit", "cpu_count", "gpu_xid_79"},
		},
		{
			name: "entity attribution",
			verdict: `{"schema_version":"0.3","check_results":[
				{"check_id":"nvlink_p2p","skipped":false,"observed_values":{"gpu_id":"GPU-a","unhealthy_p2p_peer_count":0},"affected_entities":[{"gpu_id":"GPU-b"}]},
				{"check_id":"nvlink_p2p","skipped":false,"observed_values":{"gpu_id":"","unhealthy_p2p_peer_count":0}},
				{"check_id":"nvlink_p2p","skipped":false,"observed_values":{"gpu_id":null,"unhealthy_p2p_peer_count":0}},
				{"check_id":"nvlink_p2p","skipped":false,"observed_values":{"gpu_id":7,"unhealthy_p2p_peer_count":0}},
				{"check_id":"nvlink_p2p","skipped":false,"observed_values":{"gpu_id":{"uuid":"GPU-a"},"unhealthy_p2p_peer_count":0}},
				{"check_id":"gpu_xid_79","skipped":false,"observed_values":{"gpu_id":"GPU-c","xid_counts":null,"events":[{"pci_address":"0008:06:00"}]}},
				{"check_id":"gpu_xid_79","skipped":false,"observed_values":{"xid_counts":null,"events":[{"pci_address":"0008:06:00"}]},"affected_entities":[{"gpu_id":"GPU-d"}]}]}`,
			want: `[
				{"check_id":"nvlink_p2p","entity":{"gpu":{"uuid":"GPU-a"}},"messages":[],"values":{"unhealthy_p2p_peer_count":0}},
				{"check_id":"nvlink_p2p","entity":{"node":{}},"messages":[],"values":{"unhealthy_p2p_peer_count":0}},
				{"check_id":"nvlink_p2p","entity":{"node":{}},"messages":[],"values":{"unhealthy_p2p_peer_count":0}},
				{"check_id":"nvlink_p2p","entity":{"node":{}},"messages":[],"values":{"unhealthy_p2p_peer_count":0}},
				{"check_id":"nvlink_p2p","entity":{"node":{}},"messages":[],"values":{"unhealthy_p2p_peer_count":0}},
				{"check_id":"gpu_xid_79","entity":{"gpu":{"uuid":"GPU-c"}},"messages":[],"values":{"xid_counts":{"79":0}}},
				{"check_id":"gpu_xid_79","entity":{"node":{}},"messages":[],"values":{"xid_counts":{"79":0}}}]`,
			wantWarnings: 3,
		},
		{
			name: "messages verbatim, unknown fields ignored",
			verdict: `{"schema_version":"0.3","new_top":1,"check_results":[
				{"check_id":"gpu_count","skipped":false,"observed_values":{"gpu_count":4},"messages":["a\nb","ünï","c"],"new_field":{"x":1}},
				{"check_id":"brand_new_check","skipped":false,"observed_values":{"x":1},"messages":null}]}`,
			want: `[
				{"check_id":"gpu_count","entity":{"node":{}},"messages":["a\nb","ünï","c"],"values":{"gpu_count":4}},
				{"check_id":"brand_new_check","entity":{"node":{}},"messages":[],"values":{}}]`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			warn, warnings := collectWarnings()
			ms, failures := buildMeasurements(mustParseVerdict(t, tc.verdict), warn)
			if diff := cmp.Diff(decodeExact(t, []byte(tc.want)), decodeExact(t, []byte(encode(t, ms)))); diff != "" {
				t.Errorf("buildMeasurements() diff (-want +got):\n%s", diff)
			}
			var gotFailures []string
			for _, f := range failures {
				gotFailures = append(gotFailures, f.CheckID)
				if f.Reason == "" {
					t.Errorf("collection failure for %s has no reason", f.CheckID)
				}
			}
			if diff := cmp.Diff(tc.wantFailures, gotFailures); diff != "" {
				t.Errorf("buildMeasurements() collection failures diff (-want +got):\n%s", diff)
			}
			if len(*warnings) != tc.wantWarnings {
				t.Errorf("buildMeasurements() warnings = %q, want %d", *warnings, tc.wantWarnings)
			}
			for _, w := range *warnings {
				if !strings.Contains(w, "gpu_id") {
					t.Errorf("warning %q does not mention gpu_id", w)
				}
			}
		})
	}
}

// TestEntityWarningBounded checks that the gpu_id warning keeps
// health-validation's text on one line and bounded: check_id is quoted and
// the raw gpu_id is quoted and cut.
func TestEntityWarningBounded(t *testing.T) {
	warn, warnings := collectWarnings()
	huge := "{\n" + strings.Repeat(`"k":1,`, 5000) + "\"k\":1\n}"
	entityFor("gpu_power_limit\nFAKE LOG LINE", observed(t, `{"gpu_id":`+huge+`}`), warn)
	if len(*warnings) != 1 {
		t.Fatalf("warnings = %q, want 1", *warnings)
	}
	w := (*warnings)[0]
	checkBounded(t, w)
	if !strings.Contains(w, `"gpu_power_limit\nFAKE LOG LINE"`) {
		t.Errorf("warning %q does not quote check_id", w)
	}
}

// TestEntityForNilWarn checks that a nil warn func is allowed.
func TestEntityForNilWarn(t *testing.T) {
	if e := entityFor("nvlink_p2p", observed(t, `{"gpu_id":7}`), nil); e.Node == nil || e.GPU != nil {
		t.Errorf("entityFor() = %+v, want the node", e)
	}
}

// TestEntityWarningLongCheckID checks that a very long check_id is cut in the
// gpu_id warning.
func TestEntityWarningLongCheckID(t *testing.T) {
	warn, warnings := collectWarnings()
	entityFor(strings.Repeat("c", 10000), observed(t, `{"gpu_id":7}`), warn)
	if len(*warnings) != 1 {
		t.Fatalf("warnings = %q, want 1", *warnings)
	}
	checkBounded(t, (*warnings)[0])
}

// TestBuildMeasurementsEntityInvariant verifies that every measurement has
// exactly one of node or gpu, and that messages and values are never null.
func TestBuildMeasurementsEntityInvariant(t *testing.T) {
	for _, name := range []string{"v032_clean_default_run", "v032_kmsg_all_fail"} {
		v := mustParseVerdict(t, string(readRepoFile(t, testdataDir+"/"+name+".json")))
		ms, _ := buildMeasurements(v, func(string) {})
		for _, m := range ms {
			if (m.Entity.GPU == nil) == (m.Entity.Node == nil) {
				t.Errorf("%s: %s entity = %+v, want exactly one of node or gpu", name, m.CheckID, m.Entity)
			}
			if m.Messages == nil || m.Values == nil {
				t.Errorf("%s: %s has nil messages or values", name, m.CheckID)
			}
		}
	}
}

// TestNonObjectObservedValuesBounded checks that a huge or multi-line
// non-object observed_values keeps both Measurement.error and
// collectionFailure.Reason on one line and bounded.
func TestNonObjectObservedValuesBounded(t *testing.T) {
	huge := "[" + strings.Repeat("1,", 5000) + "1]"
	v := mustParseVerdict(t, `{"schema_version":"0.3","check_results":[{"check_id":"gpu_xid_79","skipped":false,"observed_values":`+huge+`}]}`)
	ms, failures := buildMeasurements(v, nil)
	if len(ms) != 1 || ms[0].Error == nil {
		t.Fatalf("buildMeasurements() = %+v, want 1 failed measurement", ms)
	}
	if len(failures) != 1 {
		t.Fatalf("failures = %+v, want 1", failures)
	}
	checkBounded(t, *ms[0].Error)
	checkBounded(t, failures[0].Reason)
	if !strings.HasPrefix(*ms[0].Error, defaultCollectionError+": observed_values is not an object: ") {
		t.Errorf("error = %q, want prefix %q", *ms[0].Error, defaultCollectionError+": observed_values is not an object: ")
	}
}
