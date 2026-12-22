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

// This file builds the canned NodeVerdict fixtures. The two checked-in
// health-validation toolkit/v0.3.2 outputs are the baselines; the remaining
// test fixtures are derived from them in code so each mutation is visible
// next to the test that uses it.

package runnertest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const (
	cleanFixture = "v032_clean_default_run.json"
	kmsgFixture  = "v032_kmsg_all_fail.json"

	cleanCatalogVersion = "dev+70d8418343e6"
	kmsgCatalogVersion  = "dev"

	// collectionFailureMsg is a sample upstream ErroredVerdict message.
	collectionFailureMsg = "measurement unavailable: nvml query failed for test"
	// defaultCollectionError is the default collection-failure reason when
	// messages is empty.
	defaultCollectionError = "measurement unavailable"

	sensorMissingSkipError = "skipped by health-validation: SENSOR_MISSING (no measurement of category infiniband was supplied)"
)

// criticalXIDCodes are the 16 critical per-code XID checks.
var criticalXIDCodes = []int{46, 48, 62, 64, 79, 95, 109, 110, 119, 120, 140, 142, 143, 155, 156, 158}

// nvlink5XIDCodes are the NVLink5 XID checks gpu_xid_144–150.
var nvlink5XIDCodes = []int{144, 145, 146, 147, 148, 149, 150}

// noEmittedValuesChecks have no emittedValues and always emit values == {}.
var noEmittedValuesChecks = []string{"gpu_xid_154", "gpu_xid_159", "gpu_xid_warning"}

// gpuChecks are the 10 per-GPU checks, each reported once per GPU in the
// v0.3.2 fixtures.
var gpuChecks = []string{
	"gpu_average_power_draw", "gpu_power_limit", "gpu_power_state", "gpu_sensor_throttle",
	"nvlink_active", "nvlink_bandwidth_count_speed", "nvlink_capabilities", "nvlink_fabric",
	"nvlink_fabric_health", "nvlink_p2p",
}

// hostChecks are node-wide checks that carry no gpu_id.
var hostChecks = []string{"cpu_count", "numa_node_count", "gpu_count", "rdma_linkflap_fatal"}

// gpuUUIDs are the four GPUs in both v0.3.2 fixtures.
var gpuUUIDs = []string{
	"GPU-00000000-0000-4000-8000-000000000001",
	"GPU-00000000-0000-4000-8000-000000000002",
	"GPU-00000000-0000-4000-8000-000000000003",
	"GPU-00000000-0000-4000-8000-000000000004",
}

// emittedValue is one testRegistry[].checks[].emittedValues entry.
type emittedValue struct {
	name, typ string
}

// specFile is the shipped HealthRecoverySpec, whose
// testRegistry[dsx-hv-passive-check] entry is the contract the Detection Engine
// evaluates the plugin's values against.
const specFile = "spec/config/health_recovery_spec.yaml"

// healthRecoverySpec is the part of a HealthRecoverySpec the tests read.
type healthRecoverySpec struct {
	TestRegistry []struct {
		ID     string `yaml:"id"`
		Plugin string `yaml:"plugin"`
		Checks []struct {
			ID            string `yaml:"id"`
			EmittedValues []struct {
				Name string `yaml:"name"`
				Type string `yaml:"type"`
			} `yaml:"emittedValues"`
		} `yaml:"checks"`
	} `yaml:"testRegistry"`
}

// loadSpecEmittedValues returns testRegistry[testID].checks[].emittedValues
// from the shipped spec, keyed by check ID. The mapping tests compare the
// plugin's emitted values against it, so a change on either side fails the
// test. It also checks the entry is registered for this plugin and that the
// decimal XID checks are exactly the 23-code allowlist the tests use.
func loadSpecEmittedValues(t testing.TB) map[string][]emittedValue {
	t.Helper()
	var spec healthRecoverySpec
	data, err := os.ReadFile(repoFile(t, specFile))
	if err != nil {
		t.Fatalf("read %s: %v", specFile, err)
	}
	if err := yaml.Unmarshal(data, &spec); err != nil {
		t.Fatalf("parse %s: %v", specFile, err)
	}
	for _, e := range spec.TestRegistry {
		if e.ID != testID {
			continue
		}
		if e.Plugin != "dsx-hv-plugin" {
			t.Errorf("%s: testRegistry[%s].plugin = %q, want \"dsx-hv-plugin\"", specFile, testID, e.Plugin)
		}
		m := map[string][]emittedValue{}
		for _, c := range e.Checks {
			if _, dup := m[c.ID]; dup {
				t.Fatalf("%s: check %s is listed twice", specFile, c.ID)
			}
			var ev []emittedValue
			for _, v := range c.EmittedValues {
				ev = append(ev, emittedValue{v.Name, v.Type})
			}
			if len(ev) == 0 {
				t.Fatalf("%s: check %s has no emittedValues", specFile, c.ID)
			}
			m[c.ID] = ev
		}
		checkSpecXIDAllowlist(t, m)
		return m
	}
	t.Fatalf("%s has no testRegistry entry %q", specFile, testID)
	return nil
}

func checkSpecXIDAllowlist(t testing.TB, emitted map[string][]emittedValue) {
	t.Helper()
	var wantXIDs, gotXIDs []string
	for _, c := range append(append([]int{}, criticalXIDCodes...), nvlink5XIDCodes...) {
		wantXIDs = append(wantXIDs, fmt.Sprintf("gpu_xid_%d", c))
	}
	for id := range emitted {
		if strings.HasPrefix(id, "gpu_xid_") {
			gotXIDs = append(gotXIDs, id)
		}
	}
	sort.Strings(wantXIDs)
	sort.Strings(gotXIDs)
	if !slices.Equal(gotXIDs, wantXIDs) {
		t.Errorf("%s: XID checks = %q, want the 23-code allowlist %q", specFile, gotXIDs, wantXIDs)
	}
}

// verdict is a decoded NodeVerdict (numbers kept as json.Number).
type verdict map[string]any

func loadVerdict(t testing.TB, name string) verdict {
	t.Helper()
	v, err := decodeAny(readTestdata(t, name))
	if err != nil {
		t.Fatalf("decode %s: %v", name, err)
	}
	return verdict(v.(map[string]any))
}

func cleanVerdict(t testing.TB) verdict { return loadVerdict(t, cleanFixture) }
func kmsgVerdict(t testing.TB) verdict  { return loadVerdict(t, kmsgFixture) }

func (v verdict) json(t testing.TB) []byte {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(map[string]any(v)); err != nil {
		t.Fatalf("encode verdict: %v", err)
	}
	return buf.Bytes()
}

func (v verdict) results() []any {
	rs, _ := v["check_results"].([]any)
	return rs
}

// result returns the nth (0-based) check_results entry for checkID.
func (v verdict) result(t testing.TB, checkID string, n int) map[string]any {
	t.Helper()
	i := 0
	for _, r := range v.results() {
		m := r.(map[string]any)
		if m["check_id"] == checkID {
			if i == n {
				return m
			}
			i++
		}
	}
	t.Fatalf("verdict has no check_results[%q] #%d", checkID, n)
	return nil
}

// withMarker sets the timestamp so two otherwise equal verdicts differ, which
// lets tests tell which attempt raw_output came from.
func (v verdict) withMarker(n int) verdict {
	v["timestamp"] = fmt.Sprintf("2026-11-10T00:00:%02d.000000000Z", n)
	return v
}

// checkResult builds a synthetic check_results entry.
func checkResult(checkID string, obs map[string]any) map[string]any {
	r := map[string]any{
		"timestamp":       "2026-11-10T00:58:57.532050976Z",
		"check_id":        checkID,
		"span_id":         "00000000-0000-0000-0000-000000000000",
		"trace_id":        "00000000-0000-0000-0000-000000000000",
		"severity":        "PASS",
		"category":        "gpu",
		"condition_scope": "NODE",
		"maturity_level":  "stable",
		"skipped":         false,
		"nvidia_endorsed": true,
	}
	if obs != nil {
		r["observed_values"] = obs
	}
	return r
}

// skippedCheck builds a skipped_checks entry.
func skippedCheck(checkID, reason, detail string) map[string]any {
	return map[string]any{
		"timestamp":       "2026-11-10T00:58:57.532050976Z",
		"check_id":        checkID,
		"span_id":         "00000000-0000-0000-0000-000000000000",
		"trace_id":        "00000000-0000-0000-0000-000000000000",
		"skip_reason":     reason,
		"skip_detail":     detail,
		"severity":        "PASS",
		"category":        "gpu",
		"condition_scope": "NODE",
		"maturity_level":  "stable",
		"skipped":         true,
		"nvidia_endorsed": true,
	}
}

// synthetic returns the clean verdict envelope with the given results and
// skips.
func synthetic(t testing.TB, results []any, skips []any) verdict {
	t.Helper()
	v := cleanVerdict(t)
	v["check_results"] = results
	if skips == nil {
		skips = []any{}
	}
	v["skipped_checks"] = skips
	return v
}

func num(s string) json.Number { return json.Number(s) }

// xidObs builds XID observed_values with the given count maps (nil = null).
func xidObs(xidCounts, fatalCounts map[string]any) map[string]any {
	obs := map[string]any{"event_count": num("0"), "events": nil, "since": "boot", "xid_counts": nil, "fatal_xid_counts": nil}
	if xidCounts != nil {
		obs["xid_counts"] = xidCounts
	}
	if fatalCounts != nil {
		obs["fatal_xid_counts"] = fatalCounts
	}
	return obs
}

func powerObs(gpuID any) map[string]any {
	obs := map[string]any{
		"average_power_draw_w":     num("242.386"),
		"compute_process_cmdlines": "",
		"compute_process_count":    num("0"),
		"enforced_power_limit_w":   num("1400"),
		"gpu_pstate":               num("0"),
		"hw_power_brake_slowdown":  false,
		"hw_slowdown":              false,
		"hw_thermal_slowdown":      false,
		"power_limit_w":            num("1400"),
	}
	if gpuID != nil {
		obs["gpu_id"] = gpuID
	}
	return obs
}

// t0MinimalSynthetic builds a compact 4-check hand-crafted NodeVerdict for
// fast end-to-end failure-isolation smoke testing: 1 GPU check with gpu_id
// (gpu_power_limit), 1 host check (cpu_count), 1 critical XID check
// (gpu_xid_79), and 1 skipped check (rdma_linkflap_fatal).
func t0MinimalSynthetic(t testing.TB) verdict {
	return synthetic(t,
		[]any{
			checkResult("gpu_power_limit", powerObs("GPU-00000000-0000-0000-0000-000000000001")),
			checkResult("cpu_count", map[string]any{"online_cpu_count": num("144"), "possible_cpu_count": num("144"), "numa_node_count": num("34")}),
			checkResult("gpu_xid_79", xidObs(map[string]any{"79": num("2")}, nil)),
		},
		[]any{
			skippedCheck("rdma_linkflap_fatal", "SENSOR_MISSING", "no measurement of category infiniband was supplied"),
		},
	)
}

// ---------------------------------------------------------------------------
// Ignored check and collection failures.

// t3aComputeAppsInBoth adds gpu_compute_apps to check_results; it is already
// in skipped_checks.
func t3aComputeAppsInBoth(t testing.TB) verdict {
	v := cleanVerdict(t)
	v["check_results"] = append(v.results(), checkResult("gpu_compute_apps", map[string]any{
		"compute_process_count":    num("0"),
		"compute_process_cmdlines": "",
	}))
	return v
}

// markCollectionFailure turns the nth checkID result into the upstream
// ErroredVerdict shape: skipped false, CRITICAL, observed_values omitted.
func markCollectionFailure(t testing.TB, v verdict, checkID string, n int, messages []any) verdict {
	t.Helper()
	r := v.result(t, checkID, n)
	delete(r, "observed_values")
	r["skipped"] = false
	r["severity"] = "CRITICAL"
	if messages == nil {
		delete(r, "messages")
	} else {
		r["messages"] = messages
	}
	return v
}

// t3bCollectionFailure: the first gpu_sensor_throttle result failed collection.
func t3bCollectionFailure(t testing.TB, base verdict) verdict {
	return markCollectionFailure(t, base, "gpu_sensor_throttle", 0, []any{collectionFailureMsg})
}

// t3cCollectionFailureGPUIDOnly: observed_values is non-empty ({"gpu_id": ...})
// but all emittedValues keys are missing.
func t3cCollectionFailureGPUIDOnly(t testing.TB) verdict {
	v := cleanVerdict(t)
	r := v.result(t, "gpu_power_limit", 0)
	r["observed_values"] = map[string]any{"gpu_id": gpuUUIDs[0]}
	r["severity"] = "CRITICAL"
	r["messages"] = []any{collectionFailureMsg}
	return v
}

// t3cCollectionFailureMalformedXID: observed_values has a malformed signal type
// (non-map xid_counts).
func t3cCollectionFailureMalformedXID(t testing.TB) verdict {
	v := cleanVerdict(t)
	r := v.result(t, "gpu_xid_79", 0)
	r["observed_values"] = map[string]any{"xid_counts": "not-a-map"}
	r["severity"] = "CRITICAL"
	r["messages"] = []any{collectionFailureMsg}
	return v
}

// t3cCollectionFailureMalformedRDMA: rdma_linkflap_fatal whose
// outage_durations, the input to the derived max_outage_seconds, is not an
// array.
func t3cCollectionFailureMalformedRDMA(t testing.TB) verdict {
	v := cleanVerdict(t)
	r := v.result(t, "rdma_linkflap_fatal", 0)
	r["observed_values"] = map[string]any{"outage_durations": "not-an-array"}
	r["severity"] = "CRITICAL"
	r["messages"] = []any{collectionFailureMsg}
	return v
}

// t3cCollectionFailureAbsentXIDMap: gpu_xid_79 whose observed_values is not
// empty but has no xid_counts map; a null map would count as 0.
func t3cCollectionFailureAbsentXIDMap(t testing.TB) verdict {
	v := cleanVerdict(t)
	r := v.result(t, "gpu_xid_79", 0)
	r["observed_values"] = map[string]any{"fatal_xid_counts": nil, "since": "boot"}
	r["severity"] = "CRITICAL"
	r["messages"] = []any{collectionFailureMsg}
	return v
}

// t3cCollectionFailureAbsentRDMA: rdma_linkflap_fatal whose observed_values is
// not empty but has no outage_durations list; a null list would count as 0.
func t3cCollectionFailureAbsentRDMA(t testing.TB) verdict {
	v := cleanVerdict(t)
	r := v.result(t, "rdma_linkflap_fatal", 0)
	r["observed_values"] = map[string]any{"flap_events": nil, "since": "2026-11-09 23:58:57"}
	r["severity"] = "CRITICAL"
	r["messages"] = []any{collectionFailureMsg}
	return v
}

// t3cCollectionFailureCPUInputs: cpu_count whose inputs to the derived
// offline_cpu_count are missing, null, or not an integer; obs replaces
// observed_values.
func t3cCollectionFailureCPUInputs(t testing.TB, obs map[string]any) verdict {
	v := cleanVerdict(t)
	r := v.result(t, "cpu_count", 0)
	r["observed_values"] = obs
	r["severity"] = "CRITICAL"
	r["messages"] = []any{collectionFailureMsg}
	return v
}

// t3dCollectionFailureNoMessages: observed_values omitted and messages absent,
// empty ([]), or containing an empty first string ([""]).
func t3dCollectionFailureNoMessages(t testing.TB, mode string) verdict {
	var msgs []any
	switch mode {
	case "absent":
		msgs = nil
	case "empty":
		msgs = []any{}
	case "blank_first":
		msgs = []any{""}
	default:
		t.Fatalf("unknown no-messages mode %q", mode)
	}
	return markCollectionFailure(t, cleanVerdict(t), "gpu_sensor_throttle", 0, msgs)
}

// t3eCollectionFailureComputeAppsOnly: only gpu_compute_apps has omitted
// observed_values.
func t3eCollectionFailureComputeAppsOnly(t testing.TB) verdict {
	v := cleanVerdict(t)
	r := checkResult("gpu_compute_apps", nil)
	r["severity"] = "CRITICAL"
	r["messages"] = []any{"measurement unavailable: compute apps not readable"}
	v["check_results"] = append(v.results(), r)
	v["skipped_checks"] = []any{}
	return v
}

// ---------------------------------------------------------------------------
// Schema gate and envelope shapes.

// withSchema sets schema_version (present=false removes it).
func withSchema(v verdict, val any, present bool) verdict {
	if present {
		v["schema_version"] = val
	} else {
		delete(v, "schema_version")
	}
	return v
}

// t5NullCheckResults: check_results null, no skips.
func t5NullCheckResults(t testing.TB) verdict {
	v := cleanVerdict(t)
	v["check_results"] = nil
	v["skipped_checks"] = []any{}
	return v
}

// t6RuntimeSkips: no results, non-ignored skipped_checks entries covering
// (a) non-empty skip_detail, (b) empty or omitted skip_detail, (c) empty or
// omitted skip_reason with a non-empty skip_detail, and (d) both empty or
// omitted, plus gpu_compute_apps (dropped).
func t6RuntimeSkips(t testing.TB) verdict {
	omittedDetail := skippedCheck("cpu_count", "NOT_APPLICABLE", "")
	delete(omittedDetail, "skip_detail")
	omittedReason := skippedCheck("nvlink_p2p", "", "sensor offline")
	delete(omittedReason, "skip_reason")
	bothOmitted := skippedCheck("nvlink_fabric", "", "")
	delete(bothOmitted, "skip_reason")
	delete(bothOmitted, "skip_detail")
	return synthetic(t, []any{}, []any{
		skippedCheck("rdma_linkflap_fatal", "SENSOR_MISSING", "no measurement of category infiniband was supplied"),
		skippedCheck("gpu_compute_apps", "SIGNAL_UNAVAILABLE_DEPLOYMENT_MODEL", "check requires [TENANT_GUEST], running in OPERATOR_INFRA"),
		skippedCheck("gpu_xid_79", "SENSOR_MISSING", "no measurement of category xid was supplied"),
		skippedCheck("numa_node_count", "NOT_APPLICABLE", ""),
		omittedDetail,
		skippedCheck("gpu_count", "", "sensor offline"),
		omittedReason,
		skippedCheck("nvlink_active", "", ""),
		bothOmitted,
	})
}

// ---------------------------------------------------------------------------
// Value shaping, entities, messages, forward compatibility.

// xidLookalikes lists un-evaluated and unknown XID check IDs outside the
// 23-check allowlist, including sub-code shapes.
var xidLookalikes = []string{"gpu_xid_warning", "gpu_xid_999", "gpu_xid_", "gpu_xid_abc", "gpu_xid_149_2a", "gpu_xid_149_ZZ"}

func t11XIDLookalikes(t testing.TB) verdict {
	var rs []any
	for _, id := range xidLookalikes {
		obs := xidObs(map[string]any{"149": num("2"), "79": num("1")}, map[string]any{"149": num("2")})
		rs = append(rs, checkResult(id, obs))
	}
	return synthetic(t, rs, nil)
}

// rdmaVariantWant holds the expected max_outage_seconds for six
// rdma_linkflap_fatal results in order: [12, 45, 7] -> 45, [] -> 0, [0] -> 0,
// null -> 0, and fractional cases [29.9, 30.5] -> 30 and [29.9] -> 29 (floor
// of the longest outage). An omitted list is a collection failure
// (t3cCollectionFailureAbsentRDMA).
var rdmaVariantWant = []int{45, 0, 0, 0, 30, 29}

func t12bRDMAVariants(t testing.TB) verdict {
	mk := func(d any, present bool) any {
		obs := map[string]any{"flap_events": nil, "since": "2026-11-09 23:58:57"}
		if present {
			obs["outage_durations"] = d
		}
		return checkResult("rdma_linkflap_fatal", obs)
	}
	return synthetic(t, []any{
		mk([]any{num("12"), num("45"), num("7")}, true),
		mk([]any{}, true),
		mk([]any{num("0")}, true),
		mk(nil, true),
		mk([]any{num("29.9"), num("30.5")}, true),
		mk([]any{num("29.9")}, true),
	}, nil)
}

// entityCase describes an entity attribution test case. wantGPU is the
// expected entity.gpu.uuid, or "" for {"node": {}}. wantWarn is true when
// gpu_id is present but not a string, which must log a warning to stderr; an
// empty or missing gpu_id must not. extra holds top-level fields added to the
// result.
type entityCase struct {
	name     string
	checkID  string
	obs      map[string]any
	wantGPU  string
	wantWarn bool
	extra    map[string]any
}

func t13EntityCases() []entityCase {
	missing := powerObs(nil)
	// affected_entities names a GPU that is in no gpu_id.
	affected := map[string]any{"affected_entities": []any{"GPU-cccccccc-0000-0000-0000-000000000003"}}
	return []entityCase{
		{"gpu_id present", "gpu_power_limit", powerObs("GPU-aaaaaaaa-0000-0000-0000-000000000001"), "GPU-aaaaaaaa-0000-0000-0000-000000000001", false, nil},
		{"gpu_id empty", "gpu_power_limit", powerObs(""), "", false, nil},
		{"gpu_id missing", "gpu_power_limit", missing, "", false, nil},
		{"gpu_id null", "gpu_power_limit", func() map[string]any { o := powerObs(nil); o["gpu_id"] = nil; return o }(), "", true, nil},
		{"gpu_id number", "gpu_power_limit", powerObs(num("7")), "", true, nil},
		{"gpu_id object", "gpu_power_limit", powerObs(map[string]any{"uuid": "GPU-x"}), "", true, nil},
		{"affected_entities without gpu_id", "gpu_power_limit", powerObs(nil), "", false, affected},
		{"affected_entities with other gpu_id", "gpu_power_limit", powerObs("GPU-aaaaaaaa-0000-0000-0000-000000000001"), "GPU-aaaaaaaa-0000-0000-0000-000000000001", false, affected},
		{"xid with gpu_id", "gpu_xid_79", func() map[string]any {
			o := xidObs(map[string]any{"79": num("2")}, nil)
			o["gpu_id"] = "GPU-bbbbbbbb-0000-0000-0000-000000000002"
			return o
		}(), "GPU-bbbbbbbb-0000-0000-0000-000000000002", false, nil},
	}
}

// t13EntityVariants builds a verdict with the given entity cases, in order.
func t13EntityVariants(t testing.TB, cases []entityCase) verdict {
	var rs []any
	for _, c := range cases {
		r := checkResult(c.checkID, c.obs)
		for k, v := range c.extra {
			r[k] = v
		}
		rs = append(rs, r)
	}
	return synthetic(t, rs, nil)
}

// Edge-case numbers in emitted values, used by t14ValuesFidelity alongside
// non-emitted keys (filtered out of values) and direct emitted keys with an
// unexpected type (passed through unchanged).
const (
	bigInt = "9007199254740993" // 2^53 + 1, not representable as float64
	// preciseFloat is not representable as float64: a float64 round trip
	// gives 242.386.
	preciseFloat = "242.38600000000000001"
	negativeInt  = "-1400"
)

// wrongTypedValues are checks with a direct emitted value of an unexpected
// type, and the values the plugin must emit for them.
var wrongTypedValues = []struct {
	checkID string
	obs     map[string]any
	want    string
}{
	{"gpu_count", map[string]any{"gpu_count": "4"}, `{"gpu_count": "4"}`},
	{"gpu_power_state", map[string]any{"gpu_id": "GPU-cccccccc-0000-0000-0000-000000000003", "gpu_pstate": true}, `{"gpu_pstate": true}`},
	{"numa_node_count", map[string]any{"numa_node_count": map[string]any{"n": num("34")}}, `{"numa_node_count": {"n": 34}}`},
	{"nvlink_active", map[string]any{"gpu_id": "GPU-cccccccc-0000-0000-0000-000000000003", "inactive_count": []any{num("0")}}, `{"inactive_count": [0]}`},
}

func t14ValuesFidelity(t testing.TB) verdict {
	extra := func(o map[string]any) map[string]any {
		o["nested_extra"] = map[string]any{"a": []any{num("1"), num("2"), map[string]any{"b": true}}}
		o["bool_extra"] = true
		o["unicode_extra"] = "温度 ✓ <&>"
		o["array_extra"] = []any{"x", "y"}
		return o
	}
	pl := extra(powerObs("GPU-cccccccc-0000-0000-0000-000000000003"))
	pl["power_limit_w"] = num(bigInt)
	pl["enforced_power_limit_w"] = num(negativeInt)
	pd := extra(powerObs("GPU-cccccccc-0000-0000-0000-000000000003"))
	pd["average_power_draw_w"] = num(preciseFloat)
	cpu := extra(map[string]any{"numa_node_count": num("34"), "online_cpu_count": num("140"), "possible_cpu_count": num("144")})
	rs := []any{
		checkResult("gpu_power_limit", pl),
		checkResult("gpu_average_power_draw", pd),
		checkResult("cpu_count", cpu),
	}
	for _, w := range wrongTypedValues {
		rs = append(rs, checkResult(w.checkID, w.obs))
	}
	return synthetic(t, rs, nil)
}

// messagesCase describes a messages pass-through case with its expected
// Measurement.messages.
type messagesCase struct {
	name     string
	messages any // nil with present=false means absent
	present  bool
	want     []string
}

func t15MessagesCases() []messagesCase {
	six := []string{"m1", "m2", "m3", "m4", "m5", "m6"}
	var sixAny []any
	for _, s := range six {
		sixAny = append(sixAny, s)
	}
	return []messagesCase{
		{"null", nil, true, []string{}},
		{"absent", nil, false, []string{}},
		{"six entries", sixAny, true, six},
		{"unicode", []any{"GPU 温度过高 ✓ — <&>"}, true, []string{"GPU 温度过高 ✓ — <&>"}},
		{"embedded newlines", []any{"line one\nline two\n\ttabbed", "second"}, true, []string{"line one\nline two\n\ttabbed", "second"}},
	}
}

func t15MessagesVariants(t testing.TB) verdict {
	var rs []any
	for _, c := range t15MessagesCases() {
		r := checkResult("cpu_count", map[string]any{"numa_node_count": num("34"), "online_cpu_count": num("144"), "possible_cpu_count": num("144")})
		if c.present {
			r["messages"] = c.messages
		}
		rs = append(rs, r)
	}
	return synthetic(t, rs, nil)
}

// t17SkipVariants: check_results entries with skipped: true and empty
// observed_values (where skip_reason and skip_detail are absent on
// check_results[]):
// (a) with non-empty messages[0] -> "skipped by health-validation: <messages[0]>"
// (b) with empty/omitted messages -> "skipped by health-validation"
func t17SkipVariants(t testing.TB) verdict {
	v := cleanVerdict(t)
	withMsg := checkResult("nvlink_p2p", map[string]any{})
	withMsg["skipped"] = true
	withMsg["messages"] = []any{"check disabled by policy"}

	noMsg := checkResult("nvlink_active", map[string]any{})
	noMsg["skipped"] = true

	emptyMsgs := checkResult("nvlink_fabric", map[string]any{})
	emptyMsgs["skipped"] = true
	emptyMsgs["messages"] = []any{}

	emptyFirst := checkResult("nvlink_capabilities", map[string]any{})
	emptyFirst["skipped"] = true
	emptyFirst["messages"] = []any{""}

	v["check_results"] = append(v.results(), withMsg, noMsg, emptyMsgs, emptyFirst)
	return v
}

// unknownChecksWithoutValues lists unknown or sub-code check IDs whose
// observed_values is omitted or empty (no error, no retry).
var unknownChecksWithoutValues = []string{"future_check_omitted", "gpu_xid_149_2a"}

// t19UnknownFields adds unknown top-level and per-check fields, a check ID the
// plugin does not know, and unknown or sub-code check IDs whose
// observed_values is omitted or empty.

func t19UnknownFields(t testing.TB) verdict {
	v := cleanVerdict(t)
	v["future_top_level"] = map[string]any{"k": []any{num("1"), "two"}}
	v["tool_version"] = "toolkit/v0.4.0"
	r := v.result(t, "cpu_count", 0)
	r["future_per_check"] = num("1")
	r["future_object"] = map[string]any{"nested": true}
	v["check_results"] = append(v.results(),
		checkResult("future_check", map[string]any{"future_signal": num("42"), "gpu_id": "GPU-dddddddd-0000-0000-0000-000000000004"}),
		checkResult(unknownChecksWithoutValues[0], nil),              // observed_values omitted
		checkResult(unknownChecksWithoutValues[1], map[string]any{}), // observed_values empty
	)
	return v
}
