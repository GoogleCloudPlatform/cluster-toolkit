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

// Measurement mapping, entity attribution, and XID / rdma_linkflap_fatal
// value-shaping end-to-end tests.

package runnertest

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"testing"
)

// runVerdict runs the plugin once with stdout as health-validation's output.
func runVerdict(t *testing.T, stdout []byte, exitCode int) (*result, *response) {
	t.Helper()
	r, resp, _ := runVerdictHV(t, stdout, exitCode)
	return r, resp
}

// runVerdictHV is runVerdict that also returns the fake, so tests can check
// how many times health-validation ran.
func runVerdictHV(t *testing.T, stdout []byte, exitCode int) (*result, *response, *fakeHV) {
	t.Helper()
	f := installFakeHV(t, "")
	f.attempts(f.out(stdout, exitCode))
	r := runPlugin(t, runOpts{stdin: request(), hv: f})
	return r, wantResponse(t, r), f
}

type baseline struct {
	name string
	exit int
	// measurements is the number of measurements.
	measurements int
	// gpus are the GPUs that each per-GPU check reports for.
	gpus []string
	// gpuEntities and nodeEntities count the measurements by entity.
	gpuEntities, nodeEntities int
	// xidGPU is the GPU that the XID checks report for, or "" when they
	// report for the node.
	xidGPU string
	// xidCount is the per-code XID count in the fixture.
	xidCount  int
	maxOutage int
	// failing means every evaluated check fails, with a message, except the
	// ones allFailPassingChecks lists.
	failing bool
}

var baselines = []baseline{
	{name: cleanFixture, exit: 0, measurements: cleanMeasurements, gpus: gpuUUIDs, gpuEntities: 40, nodeEntities: 105},
	{name: allFailFixture, exit: 1, measurements: allFailMeasurements, gpus: allFailGPUUUIDs, gpuEntities: 127, nodeEntities: 8,
		xidGPU: allFailXIDGPU, xidCount: 1, maxOutage: 33, failing: true},
}

// forBaselines runs fn once per v0.4.0-rc.1 baseline, in parallel.
func forBaselines(t *testing.T, fn func(t *testing.T, b baseline, r *result, resp *response, v verdict)) {
	t.Helper()
	for _, b := range baselines {
		t.Run(b.name, func(t *testing.T) {
			t.Parallel()
			stdout := readTestdata(t, b.name)
			r, resp := runVerdict(t, stdout, b.exit)
			fn(t, b, r, resp, loadVerdict(t, b.name))
		})
	}
}

// ---------------------------------------------------------------------------
// Measurement mapping.

// TestMinimalSyntheticSmoke exercises a compact 4-check hand-crafted fixture
// covering 1 GPU check, 1 host check, 1 critical XID check, and 1 skipped
// check for fast failure isolation.
func TestMinimalSyntheticSmoke(t *testing.T) {
	t.Parallel()
	stdout := t0MinimalSynthetic(t).json(t)
	r, resp := runVerdict(t, stdout, 0)
	if len(resp.Measurements) != 4 {
		t.Fatalf("measurements = %d, want 4", len(resp.Measurements))
	}
	pl := one(t, resp, "gpu_power_limit")
	if got := gpuUUID(pl); got != "GPU-00000000-0000-0000-0000-000000000001" {
		t.Errorf("gpu_power_limit entity.gpu.uuid = %q, want GPU-00000000-0000-0000-0000-000000000001", got)
	}
	wantValues(t, pl, `{"power_limit_w": 1400, "enforced_power_limit_w": 1400}`)

	cpu := one(t, resp, "cpu_count")
	if !isNode(cpu) {
		t.Errorf("cpu_count entity = %+v, want node", cpu.Entity)
	}
	wantValues(t, cpu, `{"offline_cpu_count": 0}`)

	xid := one(t, resp, "gpu_xid_79")
	if !isNode(xid) {
		t.Errorf("gpu_xid_79 entity = %+v, want node", xid.Entity)
	}
	wantValues(t, xid, `{"xid_counts": {"79": 2}}`)

	rdma := one(t, resp, "rdma_linkflap_fatal")
	if rdma.Error == nil || *rdma.Error != sensorMissingSkipError {
		t.Errorf("rdma_linkflap_fatal error = %s, want %q", errText(rdma), sensorMissingSkipError)
	}
	wantValues(t, rdma, `{}`)
	wantNodeVerdict(t, r, stdout)
}

// TestMappingCountAndOrder verifies measurement count, check_id ordering,
// dropping of gpu_compute_apps, and per-GPU check expansion.
func TestMappingCountAndOrder(t *testing.T) {
	t.Parallel()
	forBaselines(t, func(t *testing.T, b baseline, r *result, resp *response, v verdict) {
		if len(resp.Measurements) != b.measurements {
			t.Fatalf("measurements = %d, want %d", len(resp.Measurements), b.measurements)
		}
		// check_id matches byte for byte: check_results order without
		// gpu_compute_apps, then skipped_checks order.
		var want []string
		for _, cr := range v.measured() {
			want = append(want, cr["check_id"].(string))
		}
		for _, sc := range v["skipped_checks"].([]any) {
			want = append(want, sc.(map[string]any)["check_id"].(string))
		}
		var got []string
		distinct := map[string]bool{}
		for _, m := range resp.Measurements {
			got = append(got, m.CheckID)
			distinct[m.CheckID] = true
		}
		if !slices.Equal(got, want) {
			t.Errorf("checkIds = %q, want %q", got, want)
		}
		if len(distinct) != fixtureDistinctChecks {
			t.Errorf("distinct checkIds = %d, want %d", len(distinct), fixtureDistinctChecks)
		}
		// gpu_compute_apps is dropped from measurements but kept in raw_output.
		if n := len(byCheck(resp, "gpu_compute_apps")); n != 0 {
			t.Errorf("gpu_compute_apps measurements = %d, want 0", n)
		}
		if !strings.Contains(string(r.raw.NodeVerdict), `"gpu_compute_apps"`) {
			t.Errorf("gpu_compute_apps missing from raw_output.node_verdict")
		}
		// Each per-GPU check appears once per GPU of the fixture.
		for _, c := range gpuChecks {
			var uuids []string
			for _, m := range byCheck(resp, c) {
				uuids = append(uuids, gpuUUID(m))
			}
			sort.Strings(uuids)
			if !slices.Equal(uuids, b.gpus) {
				t.Errorf("%s GPUs = %q, want %q", c, uuids, b.gpus)
			}
		}
	})
}

// TestMappingComputeAppsInBoth verifies that gpu_compute_apps is dropped when
// present in both check_results and skipped_checks.
func TestMappingComputeAppsInBoth(t *testing.T) {
	t.Parallel()
	stdout := t3aComputeAppsInBoth(t).json(t)
	r, resp := runVerdict(t, stdout, 0)
	if n := len(byCheck(resp, "gpu_compute_apps")); n != 0 {
		t.Errorf("gpu_compute_apps measurements = %d, want 0", n)
	}
	if len(resp.Measurements) != cleanMeasurements {
		t.Errorf("measurements = %d, want %d", len(resp.Measurements), cleanMeasurements)
	}
	wantNodeVerdict(t, r, stdout)
}

// TestMappingComputeAppsDisabled verifies the deployed --config shape where
// gpu_compute_apps is absent from check_results and appears only in
// skipped_checks with CHECK_DISABLED: health-validation runs once with no
// retry, gpu_compute_apps is dropped from measurements while other
// CHECK_DISABLED entries remain skipped measurements, and raw_output preserves
// node_verdict verbatim with no compute_process_cmdlines.
func TestMappingComputeAppsDisabled(t *testing.T) {
	t.Parallel()
	stdout := t3aComputeAppsDisabled(t).json(t)
	r, resp, f := runVerdictHV(t, stdout, 0)
	f.wantRuns(t, 1)
	if n := len(byCheck(resp, "gpu_compute_apps")); n != 0 {
		t.Errorf("gpu_compute_apps measurements = %d, want 0", n)
	}
	if len(resp.Measurements) != cleanMeasurements {
		t.Errorf("measurements = %d, want %d", len(resp.Measurements), cleanMeasurements)
	}
	// Other CHECK_DISABLED entries (such as ib_port_state) still become
	// skipped measurements.
	checkSkippedMeasurement(t, one(t, resp, "ib_port_state"), "ib_port_state",
		"skipped by health-validation: CHECK_DISABLED (experimental check, off unless enabled)", true, true)
	wantNodeVerdict(t, r, stdout)
	if strings.Contains(string(r.raw.NodeVerdict), `"compute_process_cmdlines"`) {
		t.Errorf("raw_output.node_verdict unexpectedly contains compute_process_cmdlines")
	}
}

// TestMappingNullCheckResults verifies that null check_results maps to [],
// not null.
func TestMappingNullCheckResults(t *testing.T) {
	t.Parallel()
	r, resp := runVerdict(t, t5NullCheckResults(t).json(t), 0)
	if got := strings.TrimSpace(string(responseFields(t, r)["measurements"])); got != "[]" {
		t.Errorf("measurements = %s, want []", got)
	}
	if len(resp.Measurements) != 0 {
		t.Errorf("measurements = %d, want 0", len(resp.Measurements))
	}
}

// TestMappingRuntimeSkips verifies skipped_checks mapping (including
// non-empty, empty, and omitted skip_detail and skip_reason), empty values
// without injected XID or RDMA fields, and node entity attribution.
func TestMappingRuntimeSkips(t *testing.T) {
	t.Parallel()
	_, resp := runVerdict(t, t6RuntimeSkips(t).json(t), 0)
	var ids []string
	for _, m := range resp.Measurements {
		ids = append(ids, m.CheckID)
	}
	if want := []string{"rdma_linkflap_fatal", "gpu_xid_79", "numa_node_count", "cpu_count", "gpu_count", "nvlink_p2p", "nvlink_active", "nvlink_fabric"}; !slices.Equal(ids, want) {
		t.Fatalf("checkIds = %q, want %q (one per non-ignored skip)", ids, want)
	}
	// No max_outage_seconds injected.
	checkSkippedMeasurement(t, one(t, resp, "rdma_linkflap_fatal"), "rdma_linkflap_fatal", sensorMissingSkipError, true, true)
	// No narrowed map injected.
	checkSkippedMeasurement(t, one(t, resp, "gpu_xid_79"), "gpu_xid_79", "skipped by health-validation: SENSOR_MISSING (no measurement of category xid was supplied)", false, false)

	// Empty and omitted skip_detail must not emit trailing " ()".
	for _, checkID := range []string{"numa_node_count", "cpu_count"} {
		const wantNoDetail = "skipped by health-validation: NOT_APPLICABLE"
		checkSkippedMeasurement(t, one(t, resp, checkID), checkID, wantNoDetail, false, true)
	}

	// Empty or omitted skip_reason uses the detail alone, or no suffix at all
	// when both are empty or omitted.
	for _, c := range []struct{ checkID, want string }{
		{"gpu_count", "skipped by health-validation: sensor offline"},  // skip_reason ""
		{"nvlink_p2p", "skipped by health-validation: sensor offline"}, // skip_reason omitted
		{"nvlink_active", "skipped by health-validation"},              // both ""
		{"nvlink_fabric", "skipped by health-validation"},              // both omitted
	} {
		checkSkippedMeasurement(t, one(t, resp, c.checkID), c.checkID, c.want, true, true)
	}
}

func checkSkippedMeasurement(t *testing.T, m measurement, checkID, wantErr string, checkMessages, checkNode bool) {
	t.Helper()
	if m.Error == nil || *m.Error != wantErr {
		t.Errorf("%s error = %s, want %q", checkID, errText(m), wantErr)
	}
	wantValues(t, m, `{}`)
	if checkMessages && (len(m.Messages) != 0 || m.Messages == nil) {
		t.Errorf("%s messages = %#v, want []", checkID, m.Messages)
	}
	if checkNode && !isNode(m) {
		t.Errorf("%s entity = %+v, want node", checkID, m.Entity)
	}
}

// TestMappingOrderResultsThenSkips verifies that measurements appear in
// check_results order followed by skipped_checks order.
func TestMappingOrderResultsThenSkips(t *testing.T) {
	t.Parallel()
	v := synthetic(t,
		[]any{
			checkResult("gpu_count", map[string]any{"gpu_count": num("4")}),
			checkResult("cpu_count", map[string]any{"online_cpu_count": num("144"), "possible_cpu_count": num("144"), "numa_node_count": num("34")}),
		},
		[]any{
			skippedCheck("nvlink_p2p", "SENSOR_MISSING", "no nvlink"),
			skippedCheck("gpu_compute_apps", "SIGNAL_UNAVAILABLE_DEPLOYMENT_MODEL", "check requires [TENANT_GUEST], running in OPERATOR_INFRA"),
			skippedCheck("rdma_linkflap_fatal", "SENSOR_MISSING", "no measurement of category infiniband was supplied"),
		})
	_, resp := runVerdict(t, v.json(t), 0)
	var ids []string
	for _, m := range resp.Measurements {
		ids = append(ids, m.CheckID)
	}
	if want := []string{"gpu_count", "cpu_count", "nvlink_p2p", "rdma_linkflap_fatal"}; !slices.Equal(ids, want) {
		t.Errorf("checkIds = %q, want %q (check_results order, then skipped_checks order)", ids, want)
	}
}

// TestMappingEmittedValues verifies that for every check in the shipped spec
// (spec/config/health_recovery_spec.yaml), the values keys are exactly its
// emittedValues (with the spec's types); non-emitted observed_values keys stay
// only in raw_output.node_verdict.
func TestMappingEmittedValues(t *testing.T) {
	t.Parallel()
	specEmittedValues := loadSpecEmittedValues(t)
	if len(specEmittedValues) != 58 {
		t.Fatalf("%s: testRegistry[%s] has %d checks, want 58", specFile, testID, len(specEmittedValues))
	}
	forBaselines(t, func(t *testing.T, b baseline, r *result, resp *response, v verdict) {
		seen := map[string]bool{}
		for _, m := range resp.Measurements {
			ev, ok := specEmittedValues[m.CheckID]
			if !ok {
				continue
			}
			seen[m.CheckID] = true
			var want []string
			for _, e := range ev {
				want = append(want, e.name)
			}
			got := keys(m.Values)
			sort.Strings(got)
			sort.Strings(want)
			if !slices.Equal(got, want) {
				t.Errorf("%s (%s) values keys = %q, want emittedValues %q", m.CheckID, gpuUUID(m), got, want)
				continue
			}
			for _, e := range ev {
				if err := checkType(m.Values[e.name], e.typ); err != nil {
					t.Errorf("%s.%s: %v", m.CheckID, e.name, err)
				}
			}
			if _, ok := m.Values["gpu_id"]; ok {
				t.Errorf("%s values contain gpu_id", m.CheckID)
			}
		}
		for id := range specEmittedValues {
			if !seen[id] {
				t.Errorf("spec check %s has no measurement in %s", id, b.name)
			}
		}
		// Non-emitted keys survive in raw_output.
		for _, k := range []string{`"gpu_id"`, `"compute_process_cmdlines"`, `"outage_durations"`, `"events"`, `"pci_address"`, `"online_cpu_count"`, `"possible_cpu_count"`} {
			if !strings.Contains(string(r.raw.NodeVerdict), k) {
				t.Errorf("%s missing from raw_output.node_verdict", k)
			}
		}
	})
}

// checkType checks a decoded value against an emittedValues type.
func checkType(v any, typ string) error {
	switch typ {
	case "integer":
		n, ok := v.(json.Number)
		if !ok {
			return fmt.Errorf("value %v (%T) is not a number", v, v)
		}
		// Any integer literal is fine, including ones beyond int64.
		if strings.ContainsAny(string(n), ".eE") {
			return fmt.Errorf("value %s is not an integer literal", n)
		}
	case "float":
		if _, ok := v.(json.Number); !ok {
			return fmt.Errorf("value %v (%T) is not a number", v, v)
		}
	case "boolean":
		if _, ok := v.(bool); !ok {
			return fmt.Errorf("value %v (%T) is not a boolean", v, v)
		}
	case "map<string,integer>":
		m, ok := v.(map[string]any)
		if !ok {
			return fmt.Errorf("value %v (%T) is not a map", v, v)
		}
		for k, x := range m {
			if err := checkType(x, "integer"); err != nil {
				return fmt.Errorf("key %q: %v", k, err)
			}
		}
	default:
		return fmt.Errorf("unknown type %q", typ)
	}
	return nil
}

// TestCPUCountDerivation verifies the plugin-derived cpu_count value
// (offline_cpu_count = possible_cpu_count - online_cpu_count, for every
// input). online_cpu_count larger than possible_cpu_count gives a negative
// value (which fails the spec criterion), not a collection failure. The raw
// counts stay only in raw_output.node_verdict.
func TestCPUCountDerivation(t *testing.T) {
	t.Parallel()
	cases := []struct{ online, possible, want string }{
		{"144", "144", "0"},
		{"143", "144", "1"},
		{"0", "144", "144"},
		{"2", "4", "2"},
		{"145", "144", "-1"},
	}
	var rs []any
	for _, c := range cases {
		rs = append(rs, checkResult("cpu_count", map[string]any{"numa_node_count": num("34"), "online_cpu_count": num(c.online), "possible_cpu_count": num(c.possible)}))
	}
	stdout := synthetic(t, rs, nil).json(t)
	r, resp := runVerdict(t, stdout, 0)
	ms := byCheck(resp, "cpu_count")
	if len(ms) != len(cases) {
		t.Fatalf("cpu_count measurements = %d, want %d", len(ms), len(cases))
	}
	for i, c := range cases {
		wantValues(t, ms[i], fmt.Sprintf(`{"offline_cpu_count": %s}`, c.want))
		if n, ok := ms[i].Values["offline_cpu_count"].(json.Number); ok && strings.ContainsAny(string(n), ".eE") {
			t.Errorf("online=%s possible=%s: offline_cpu_count = %s, want an integer literal", c.online, c.possible, n)
		}
		if ms[i].Error != nil {
			t.Errorf("online=%s possible=%s: error = %q, want omitted", c.online, c.possible, *ms[i].Error)
		}
	}
	wantNodeVerdict(t, r, stdout)
}

// TestMappingValuesFidelity verifies that emitted numbers keep full precision,
// non-emitted keys are filtered out, and direct emitted values of an
// unexpected type pass through unchanged with no error or retry.
func TestMappingValuesFidelity(t *testing.T) {
	t.Parallel()
	stdout := t14ValuesFidelity(t).json(t)
	r, resp, f := runVerdictHV(t, stdout, 0)
	f.wantRuns(t, 1) // no retry
	wantValues(t, one(t, resp, "gpu_power_limit"), `{"power_limit_w": `+bigInt+`, "enforced_power_limit_w": `+negativeInt+`}`)
	wantValues(t, one(t, resp, "gpu_average_power_draw"), `{"average_power_draw_w": `+preciseFloat+`}`)
	wantValues(t, one(t, resp, "cpu_count"), `{"offline_cpu_count": 4}`)
	for _, w := range wrongTypedValues {
		m := one(t, resp, w.checkID)
		wantValues(t, m, w.want)
		if m.Error != nil {
			t.Errorf("%s error = %q, want omitted", w.checkID, *m.Error)
		}
	}
	// The raw stdout of the plugin must carry the exact literals too.
	for _, lit := range []string{bigInt, preciseFloat} {
		if !strings.Contains(string(r.stdout), lit) {
			t.Errorf("stdout does not contain the literal %s (precision lost?)", lit)
		}
	}
	wantNodeVerdict(t, r, stdout)
}

// TestMappingMessages verifies messages pass-through variants.
func TestMappingMessages(t *testing.T) {
	t.Parallel()
	_, resp := runVerdict(t, t15MessagesVariants(t).json(t), 0)
	cases := t15MessagesCases()
	if len(resp.Measurements) != len(cases) {
		t.Fatalf("measurements = %d, want %d", len(resp.Measurements), len(cases))
	}
	for i, c := range cases {
		got := resp.Measurements[i].Messages
		if got == nil || !slices.Equal(got, c.want) {
			t.Errorf("%s: messages = %#v, want %#v", c.name, got, c.want)
		}
	}
}

// TestMappingBaselineMessagesAndErrors verifies baseline message pass-through
// and errors: messages are [] when omitted and passed through verbatim
// otherwise; error is omitted on every measurement of a check result and set
// on every measurement of a skipped check.
func TestMappingBaselineMessagesAndErrors(t *testing.T) {
	t.Parallel()
	forBaselines(t, func(t *testing.T, b baseline, r *result, resp *response, v verdict) {
		measured := v.measured()
		if want := len(measured) + fixtureSkips; len(resp.Measurements) != want {
			t.Fatalf("measurements = %d, want %d", len(resp.Measurements), want)
		}
		passing := allFailPassingChecks()
		for i, m := range resp.Measurements {
			if i >= len(measured) {
				checkBaselineSkippedMeasurement(t, m)
				continue
			}
			checkBaselineMeasuredMessages(t, b, m, measured[i], passing)
		}
		// On the wire: an "error" key only in the measurements of the skipped
		// checks (and none in the envelope, which holds a response).
		if got := strings.Count(string(r.stdout), `"error"`); got != fixtureSkips {
			t.Errorf("stdout contains %d \"error\" keys, want %d", got, fixtureSkips)
		}
	})
}

func checkBaselineSkippedMeasurement(t *testing.T, m measurement) {
	t.Helper()
	if m.Error == nil || !strings.HasPrefix(*m.Error, "skipped by health-validation: ") {
		t.Errorf("%s error = %s, want a skip error", m.CheckID, errText(m))
	}
	if m.Messages == nil || len(m.Messages) != 0 {
		t.Errorf("%s messages = %#v, want []", m.CheckID, m.Messages)
	}
}

func checkBaselineMeasuredMessages(t *testing.T, b baseline, m measurement, raw map[string]any, passing map[string]bool) {
	t.Helper()
	if m.Error != nil {
		t.Errorf("%s error = %q, want omitted", m.CheckID, *m.Error)
	}
	want := wantRawMessages(raw)
	if m.Messages == nil || !slices.Equal(m.Messages, want) {
		t.Errorf("%s messages = %#v, want %#v", m.CheckID, m.Messages, want)
	}
	// In the failing fixture, health-validation writes a message on
	// every evaluated check that fails and on none that passes.
	if b.failing && len(m.Values) != 0 {
		switch {
		case passing[m.CheckID] && len(m.Messages) != 0:
			t.Errorf("%s has %d messages, want none (the check passes)", m.CheckID, len(m.Messages))
		case !passing[m.CheckID] && (len(m.Messages) < 1 || len(m.Messages) > 6):
			t.Errorf("%s has %d messages, want 1-6", m.CheckID, len(m.Messages))
		}
	}
}

func wantRawMessages(raw map[string]any) []string {
	var want []string
	if ms, ok := raw["messages"].([]any); ok {
		for _, s := range ms {
			want = append(want, s.(string))
		}
	}
	if want == nil {
		want = []string{}
	}
	return want
}

// TestMappingVendorFieldsIgnored verifies that vendor evaluation fields are
// never copied into a Measurement and stay in raw_output.node_verdict.
func TestMappingVendorFieldsIgnored(t *testing.T) {
	t.Parallel()
	stdout := readTestdata(t, allFailFixture)
	r, resp := runVerdict(t, stdout, 1)
	vendorFields := []string{"severity", "overall_severity", "severity_by_domain", "recommended_action", "affected_components",
		"affected_entities", "thresholds", "condition_scope", "maturity_level", "nvidia_endorsed", "span_id", "trace_id"}
	for _, m := range resp.Measurements {
		for _, k := range vendorFields {
			if _, ok := m.Values[k]; ok {
				t.Errorf("%s values contain vendor evaluation field %q", m.CheckID, k)
			}
		}
	}
	for _, k := range vendorFields {
		if strings.Contains(string(stdout), `"`+k+`"`) && !strings.Contains(string(r.raw.NodeVerdict), `"`+k+`"`) {
			t.Errorf("vendor evaluation field %q is missing from raw_output.node_verdict", k)
		}
	}
	wantNodeVerdict(t, r, stdout)
}

// TestMappingUnknownFields verifies forward compatibility with unknown fields
// and unknown checks (including checks whose observed_values is omitted or
// empty): no error and no retry.
func TestMappingUnknownFields(t *testing.T) {
	t.Parallel()
	stdout := t19UnknownFields(t).json(t)
	r, resp, f := runVerdictHV(t, stdout, 0)
	f.wantRuns(t, 1) // no retry
	if want := cleanMeasurements + 1 + len(unknownChecksWithoutValues); len(resp.Measurements) != want {
		t.Errorf("measurements = %d, want %d (the clean fixture + future_check + unknown checks without values)", len(resp.Measurements), want)
	}
	for _, id := range unknownChecksWithoutValues {
		m := one(t, resp, id)
		wantValues(t, m, `{}`)
		if m.Error != nil {
			t.Errorf("%s error = %q, want omitted", id, *m.Error)
		}
		if !isNode(m) {
			t.Errorf("%s entity = %+v, want node", id, m.Entity)
		}
	}
	m := one(t, resp, "future_check")
	wantValues(t, m, `{}`)
	// A check ID the plugin does not know still gets generic GPU attribution
	// from its gpu_id.
	const wantGPU = "GPU-dddddddd-0000-0000-0000-000000000004"
	if gpuUUID(m) != wantGPU || m.Entity.Node != nil {
		t.Errorf("future_check entity = %+v, want gpu.uuid %q", m.Entity, wantGPU)
	}
	if m.Error != nil {
		t.Errorf("future_check error = %q, want omitted", *m.Error)
	}
	if !strings.Contains(string(r.raw.NodeVerdict), `"future_signal"`) {
		t.Errorf("future_check observed_values missing from raw_output.node_verdict")
	}
	wantValues(t, one(t, resp, "cpu_count"), `{"offline_cpu_count": 0}`)
	wantNodeVerdict(t, r, stdout)
}

// ---------------------------------------------------------------------------
// Entity attribution.

// TestEntityBaselines verifies entity attribution on both baselines (GPU UUIDs
// from observed_values.gpu_id, node fallback, XID checks on the node or on
// the GPU that logged the XIDs, and no spurious gpu_id type warnings).
func TestEntityBaselines(t *testing.T) {
	t.Parallel()
	forBaselines(t, func(t *testing.T, b baseline, r *result, resp *response, v verdict) {
		measured := v.measured()
		if want := len(measured) + fixtureSkips; len(resp.Measurements) != want {
			t.Fatalf("measurements = %d, want %d", len(resp.Measurements), want)
		}
		var gpus, nodes int
		for i, m := range resp.Measurements {
			// A skipped check has no observed_values and goes to the node.
			var obs map[string]any
			if i < len(measured) {
				obs, _ = measured[i]["observed_values"].(map[string]any)
			}
			if checkBaselineMeasurementEntity(t, m, obs) {
				gpus++
			} else {
				nodes++
			}
		}
		if gpus != b.gpuEntities || nodes != b.nodeEntities {
			t.Errorf("entities: %d gpu + %d node, want %d + %d", gpus, nodes, b.gpuEntities, b.nodeEntities)
		}
		for _, c := range hostChecks {
			if !isNode(one(t, resp, c)) {
				t.Errorf("%s is not attributed to the node", c)
			}
		}
		checkBaselineXIDEntities(t, b, resp)
		// String gpu_ids and host checks without gpu_id never log a
		// gpu_id type warning.
		if line := gpuIDWarning(r); line != "" {
			t.Errorf("unexpected gpu_id warning on stderr: %q", line)
		}
	})
}

func checkBaselineMeasurementEntity(t *testing.T, m measurement, obs map[string]any) bool {
	t.Helper()
	// Exactly one of node or gpu (also enforced by the schema).
	if (m.Entity.Node == nil) == (m.Entity.GPU == nil) {
		t.Errorf("%s entity = %+v, want exactly one of node or gpu", m.CheckID, m.Entity)
	}
	wantUUID, _ := obs["gpu_id"].(string)
	if wantUUID != "" {
		g := m.Entity.GPU
		if g == nil || g.UUID == nil || *g.UUID != wantUUID {
			t.Errorf("%s entity = %+v, want gpu.uuid %q", m.CheckID, m.Entity, wantUUID)
		} else if g.BusID != nil || g.Index != nil {
			t.Errorf("%s gpu has bus_id or index set: %+v", m.CheckID, *g)
		}
		return true
	}
	if !isNode(m) {
		t.Errorf("%s entity = %+v, want node", m.CheckID, m.Entity)
	}
	if m.Entity.Node != nil && len(*m.Entity.Node) != 0 {
		t.Errorf("%s node = %v, want {}", m.CheckID, *m.Entity.Node)
	}
	return false
}

// checkBaselineXIDEntities checks that every XID check result is attributed
// to b.xidGPU, or to the node when the fixture names no GPU, and that the
// skipped XID checks are attributed to the node.
func checkBaselineXIDEntities(t *testing.T, b baseline, resp *response) {
	t.Helper()
	xids := 0
	for _, m := range resp.Measurements {
		if !strings.HasPrefix(m.CheckID, "gpu_xid_") {
			continue
		}
		xids++
		switch {
		case m.Error != nil || b.xidGPU == "":
			if !isNode(m) {
				t.Errorf("%s entity = %+v, want node", m.CheckID, m.Entity)
			}
		case gpuUUID(m) != b.xidGPU || m.Entity.Node != nil:
			t.Errorf("%s entity = %+v, want gpu.uuid %q", m.CheckID, m.Entity, b.xidGPU)
		}
	}
	if xids != fixtureXIDMeasurements {
		t.Errorf("XID measurements = %d, want %d", xids, fixtureXIDMeasurements)
	}
}

// gpuIDWarning returns the first stderr line that mentions gpu_id, which is
// how the tests recognize a non-string gpu_id warning without fixing its
// wording.
func gpuIDWarning(r *result) string {
	return stderrLine(r, "gpu_id")
}

// TestEntityVariants verifies entity attribution for each gpu_id variant
// (affected_entities names the GPU only when gpu_id is missing), that gpu_id
// is never emitted in values, and that a stderr warning is logged only when
// gpu_id is present but not a string.
func TestEntityVariants(t *testing.T) {
	t.Parallel()
	cases := t13EntityCases()
	_, resp := runVerdict(t, t13EntityVariants(t, cases).json(t), 0)
	if len(resp.Measurements) != len(cases) {
		t.Fatalf("measurements = %d, want %d", len(resp.Measurements), len(cases))
	}
	for i, c := range cases {
		m := resp.Measurements[i]
		if c.wantGPU == "" {
			if !isNode(m) {
				t.Errorf("%s: entity = %+v, want node", c.name, m.Entity)
			}
		} else if gpuUUID(m) != c.wantGPU || m.Entity.Node != nil {
			t.Errorf("%s: entity = %+v, want gpu.uuid %q", c.name, m.Entity, c.wantGPU)
		}
		if _, ok := m.Values["gpu_id"]; ok {
			t.Errorf("%s: values contain gpu_id", c.name)
		}
	}
	wantValues(t, resp.Measurements[2], `{"power_limit_w": 1400, "enforced_power_limit_w": 1400}`)
	wantValues(t, resp.Measurements[len(cases)-1], `{"xid_counts": {"79": 2}}`)

	// Warnings are checked one case per run, so a warning caused by one entry
	// can't hide a missing or extra warning for another.
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r, _ := runVerdict(t, t13EntityVariants(t, []entityCase{c}).json(t), 0)
			got := gpuIDWarning(r)
			switch {
			case c.wantWarn && got == "":
				t.Errorf("no stderr warning for gpu_id that is present but not a string:\n%s", r.stderr)
			case !c.wantWarn && got != "":
				t.Errorf("unexpected gpu_id warning on stderr: %q", got)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// XID and rdma_linkflap_fatal value shaping.

// TestXIDBaselines verifies XID and rdma_linkflap_fatal value shaping on both
// baselines.
func TestXIDBaselines(t *testing.T) {
	t.Parallel()
	forBaselines(t, func(t *testing.T, b baseline, r *result, resp *response, v verdict) {
		for _, c := range criticalXIDCodes {
			m := one(t, resp, fmt.Sprintf("gpu_xid_%d", c))
			wantValues(t, m, fmt.Sprintf(`{"xid_counts": {"%d": %d}}`, c, b.xidCount))
		}
		for _, c := range nvlink5XIDCodes {
			m := one(t, resp, fmt.Sprintf("gpu_xid_%d", c))
			wantValues(t, m, fmt.Sprintf(`{"fatal_xid_counts": {"%d": %d}}`, c, b.xidCount))
		}
		// Neither fixture logged these XIDs.
		for _, c := range quietCriticalXIDCodes {
			m := one(t, resp, fmt.Sprintf("gpu_xid_%d", c))
			wantValues(t, m, fmt.Sprintf(`{"xid_counts": {"%d": 0}}`, c))
		}
		// The failing fixture logged one fatal Xid 149 of one subtype, which
		// fails gpu_xid_149 above and that subtype's check here.
		for _, sub := range nvlink5SubXIDCodes {
			want := 0
			if b.failing && sub == allFailSubXIDCode {
				want = b.xidCount
			}
			m := one(t, resp, "gpu_xid_149_"+sub)
			wantValues(t, m, fmt.Sprintf(`{"sub_xid_code_counts": {"149.%s": %d}}`, strings.ToUpper(sub), want))
		}
		wantValues(t, one(t, resp, recoveryActionCheck), noRecoveryActionsJSON)
		checkBaselineUnmappedXIDChecks(t, resp)
		checkBaselineRDMAAndRaw(t, b, r, resp)
	})
}

// checkBaselineUnmappedXIDChecks checks that XID checks the spec does not
// evaluate get empty values and no error.
func checkBaselineUnmappedXIDChecks(t *testing.T, resp *response) {
	t.Helper()
	for _, id := range unmappedXIDChecks {
		m := one(t, resp, id)
		wantValues(t, m, `{}`)
		if m.Error != nil {
			t.Errorf("%s error = %q, want omitted", id, *m.Error)
		}
	}
}

func checkBaselineRDMAAndRaw(t *testing.T, b baseline, r *result, resp *response) {
	t.Helper()
	rd := one(t, resp, "rdma_linkflap_fatal")
	wantValues(t, rd, fmt.Sprintf(`{"max_outage_seconds": %d}`, b.maxOutage))
	if n, ok := rd.Values["max_outage_seconds"].(json.Number); ok && strings.ContainsAny(string(n), ".eE") {
		t.Errorf("max_outage_seconds = %s, want an integer literal", n)
	}
	for _, m := range resp.Measurements {
		if _, ok := m.Values["max_outage_seconds"]; ok && m.CheckID != "rdma_linkflap_fatal" {
			t.Errorf("%s values contain max_outage_seconds", m.CheckID)
		}
	}
	// Raw XID and rdma fields stay only in raw_output.node_verdict.
	for _, k := range []string{`"events"`, `"pci_address"`, `"xid_counts"`, `"fatal_xid_counts"`, `"sub_xid_code_counts"`, `"recovery_action_counts"`, `"outage_durations"`} {
		if !strings.Contains(string(r.raw.NodeVerdict), k) {
			t.Errorf("%s missing from raw_output.node_verdict", k)
		}
	}
	if b.name == allFailFixture && !strings.Contains(string(r.raw.NodeVerdict), `"0008:06:00"`) {
		t.Errorf("events[].pci_address missing from raw_output.node_verdict")
	}
}

// TestXIDNarrowing verifies that the narrowed map has exactly one key even
// when the raw map has 27.
func TestXIDNarrowing(t *testing.T) {
	t.Parallel()
	raw := map[string]any{}
	for code := 60; code < 87; code++ {
		raw[fmt.Sprint(code)] = num("1")
	}
	if len(raw) != 27 {
		t.Fatalf("xid_counts has %d keys, want 27", len(raw))
	}
	obs := xidObs(raw, map[string]any{"79": num("1")})
	_, resp := runVerdict(t, synthetic(t, []any{checkResult("gpu_xid_79", obs)}, nil).json(t), 1)
	m := one(t, resp, "gpu_xid_79")
	xc, ok := m.Values["xid_counts"].(map[string]any)
	if !ok || len(xc) != 1 || len(m.Values) != 1 {
		t.Errorf("gpu_xid_79 values = %v, want only xid_counts with one key", m.Values)
	}
	wantValues(t, m, `{"xid_counts": {"79": 1}}`)
	for _, k := range []string{"events", "gpu_id", "pci_address", "fatal_xid_counts"} {
		if _, ok := m.Values[k]; ok {
			t.Errorf("gpu_xid_79 values contain %q", k)
		}
	}
}

// TestXIDDistinctCountsAndNonFatalNVLink5 verifies XID narrowing when
// xid_counts and fatal_xid_counts have distinct per-code counts, some codes
// are absent from a non-null map (must emit 0), and NVLink5 checks have
// non-fatal WARNING events in xid_counts while fatal_xid_counts omits the code
// or has a smaller fatal count.
func TestXIDDistinctCountsAndNonFatalNVLink5(t *testing.T) {
	t.Parallel()
	xidCounts := map[string]any{
		"46":  num("2"),
		"79":  num("5"),
		"119": num("9"),
		"144": num("7"),
		"149": num("4"), // non-fatal WARNING: present in xid_counts, absent from fatal_xid_counts
		"150": num("6"),
	}
	fatalCounts := map[string]any{
		"144": num("3"),
		"150": num("1"),
	}
	var rs []any
	for _, c := range criticalXIDCodes {
		rs = append(rs, checkResult(fmt.Sprintf("gpu_xid_%d", c), xidObs(xidCounts, fatalCounts)))
	}
	for _, c := range nvlink5XIDCodes {
		rs = append(rs, checkResult(fmt.Sprintf("gpu_xid_%d", c), xidObs(xidCounts, fatalCounts)))
	}
	_, resp := runVerdict(t, synthetic(t, rs, nil).json(t), 1)

	wantCrit := map[int]int{46: 2, 79: 5, 119: 9}
	for _, c := range criticalXIDCodes {
		m := one(t, resp, fmt.Sprintf("gpu_xid_%d", c))
		wantValues(t, m, fmt.Sprintf(`{"xid_counts": {"%d": %d}}`, c, wantCrit[c]))
	}
	wantFatal := map[int]int{144: 3, 150: 1} // 145..149 must all be 0 (including 149 where xid_counts["149"]==4)
	for _, c := range nvlink5XIDCodes {
		m := one(t, resp, fmt.Sprintf("gpu_xid_%d", c))
		wantValues(t, m, fmt.Sprintf(`{"fatal_xid_counts": {"%d": %d}}`, c, wantFatal[c]))
	}
}

// TestXIDNonFatalNVLink5NullFatalMap verifies the non-fatal NVLink5 case with
// fatal_xid_counts null: NVLink5 codes seen only as non-fatal WARNING events
// in xid_counts must still emit {"fatal_xid_counts": {"<code>": 0}}.
func TestXIDNonFatalNVLink5NullFatalMap(t *testing.T) {
	t.Parallel()
	xidCounts := map[string]any{}
	for _, c := range nvlink5XIDCodes {
		xidCounts[fmt.Sprint(c)] = num(fmt.Sprint(c - 140)) // 4..10, all non-zero
	}
	var rs []any
	for _, c := range nvlink5XIDCodes {
		rs = append(rs, checkResult(fmt.Sprintf("gpu_xid_%d", c), xidObs(xidCounts, nil)))
	}
	_, resp := runVerdict(t, synthetic(t, rs, nil).json(t), 0)
	for _, c := range nvlink5XIDCodes {
		wantValues(t, one(t, resp, fmt.Sprintf("gpu_xid_%d", c)), fmt.Sprintf(`{"fatal_xid_counts": {"%d": 0}}`, c))
	}
}

// TestXIDLookalikes verifies that unevaluated and unknown XID check IDs emit
// empty values with no error or retry.
func TestXIDLookalikes(t *testing.T) {
	t.Parallel()
	f := installFakeHV(t, "")
	f.attempts(f.out(t11XIDLookalikes(t).json(t), 0))
	resp := wantResponse(t, runPlugin(t, runOpts{stdin: request(), hv: f}))
	f.wantRuns(t, 1)
	for _, id := range xidLookalikes {
		m := one(t, resp, id)
		wantValues(t, m, `{}`)
		if m.Error != nil {
			t.Errorf("%s error = %q, want omitted", id, *m.Error)
		}
	}
}

// TestXIDAndRDMACollectionFailure verifies that XID and RDMA collection
// failures emit no narrowed map or max_outage_seconds and set error.
func TestXIDAndRDMACollectionFailure(t *testing.T) {
	skipIfShort(t)
	t.Parallel()
	v := cleanVerdict(t)
	markCollectionFailure(t, v, "gpu_xid_79", 0, []any{"measurement unavailable: kmsg unreadable"})
	markCollectionFailure(t, v, "gpu_xid_149", 0, []any{"measurement unavailable: kmsg unreadable"})
	markCollectionFailure(t, v, "rdma_linkflap_fatal", 0, []any{"measurement unavailable: no ib counters"})
	f := installFakeHV(t, "")
	f.attempts(f.out(v.json(t), 1))
	resp := wantResponse(t, runPlugin(t, runOpts{stdin: request(), hv: f}))
	f.wantRuns(t, 3)
	for id, msg := range map[string]string{
		"gpu_xid_79":          "measurement unavailable: kmsg unreadable",
		"gpu_xid_149":         "measurement unavailable: kmsg unreadable",
		"rdma_linkflap_fatal": "measurement unavailable: no ib counters",
	} {
		m := one(t, resp, id)
		if m.Error == nil || *m.Error != msg {
			t.Errorf("%s error = %s, want %q", id, errText(m), msg)
		}
		wantValues(t, m, `{}`)
	}
}

// TestRDMAVariants verifies that max_outage_seconds is
// floor(max(outage_durations)) as an integer literal, so a fractional outage
// just under 30 s stays under the threshold.
func TestRDMAVariants(t *testing.T) {
	t.Parallel()
	_, resp := runVerdict(t, t12bRDMAVariants(t).json(t), 0)
	ms := byCheck(resp, "rdma_linkflap_fatal")
	if len(ms) != len(rdmaVariantWant) {
		t.Fatalf("rdma_linkflap_fatal measurements = %d, want %d", len(ms), len(rdmaVariantWant))
	}
	for i, want := range rdmaVariantWant {
		wantValues(t, ms[i], fmt.Sprintf(`{"max_outage_seconds": %d}`, want))
		if n, ok := ms[i].Values["max_outage_seconds"].(json.Number); ok && strings.ContainsAny(string(n), ".eE") {
			t.Errorf("variant %d: max_outage_seconds = %s, want an integer literal", i, n)
		}
	}
}
