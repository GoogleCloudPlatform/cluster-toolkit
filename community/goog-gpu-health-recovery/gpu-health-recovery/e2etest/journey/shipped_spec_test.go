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

package journey_test

// End-to-end tests of the shipped spec (spec/config/health_recovery_spec.yaml).
// Detection runs it through the production plugin resolver and process
// adapter. The two plugins are /bin/sh scripts that replay the measurements
// the real plugins reported in their owners' end-to-end tests (the goldens
// under spec/plugin/).

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"community/goog-gpu-health-recovery/gpu-health-recovery/e2etest/internal/testutil"
	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/engine"
	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/plugin/api"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/santhosh-tekuri/jsonschema/v5"
	"gopkg.in/yaml.v3"
)

const (
	shippedRequestSchema  = "spec/schema/test_plugin_request.v1.schema.json"
	shippedResponseSchema = "spec/schema/test_plugin_response.v1.schema.json"
	shippedSpecSchema     = "spec/schema/health_recovery_spec.v1alpha1.schema.json"
	shippedSuite          = "passive-suite"
	shippedTestEM         = "emergent-maintenance-check"
	shippedTestHV         = "dsx-hv-passive-check"
	shippedEM             = "gce-emergent-maintenance-plugin"
	shippedHV             = "dsx-hv-plugin"

	// The goldens: each plugin on a healthy node, and with faults.
	shippedEMClean   = "spec/plugin/gce_emergent_maintenance/testdata/golden/e2e03_no_notifications_mds.response.json"
	shippedEMPending = "spec/plugin/gce_emergent_maintenance/testdata/golden/e2e01_emergent_pending_mds.response.json"
	shippedHVClean   = "spec/plugin/dsx_hv/testdata/golden/v040_gb300_clean.measurements.json"
	shippedHVVRClean = "spec/plugin/dsx_hv/testdata/golden/v040_vr_clean.measurements.json"
	shippedHVAllFail = "spec/plugin/dsx_hv/testdata/golden/v040_gb300_all_fail.measurements.json"

	// shippedReplayScript saves its args and stdin next to itself, then prints
	// the response file staged next to it.
	shippedReplayScript = `#!/bin/sh
for arg in "$@"; do printf '%s\n' "$arg"; done > "$0.args"
cat > "$0.stdin"
cat "$0.response"
`
	// shippedHangScript reads its request and then waits. It leaves a marker
	// file when it gets SIGTERM.
	shippedHangScript = `#!/bin/sh
trap 'echo TERM > "$0.signal"; exit 143' TERM
cat > /dev/null
sleep 60 &
wait $!
`
)

// shippedRead reads a file given relative to the module root.
func shippedRead(t *testing.T, rel string) []byte {
	t.Helper()
	data, err := os.ReadFile(testutil.RootPath(rel))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return data
}

func shippedValidateJSON(t *testing.T, schema *jsonschema.Schema, data []byte) error {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return err
	}
	return schema.Validate(v)
}

func shippedStubRecoveryDir(t *testing.T, spec *engine.HealthRecoverySpec) string {
	t.Helper()
	dir := t.TempDir()
	for _, a := range spec.RecoveryActionRegistry {
		if a.Plugin == "" || a.Plugin == "." || a.Plugin == ".." || filepath.Base(a.Plugin) != a.Plugin || strings.ContainsAny(a.Plugin, `/\`) {
			continue
		}
		path := filepath.Join(dir, a.Plugin)
		if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
			t.Fatalf("writing stub plugin %s: %v", path, err)
		}
	}
	return dir
}

func shippedLoadSpec(t *testing.T) *engine.HealthRecoverySpec {
	t.Helper()
	spec, err := engine.ParseSpec(shippedRead(t, testutil.SpecFile))
	if err != nil {
		t.Fatalf("ParseSpec(shipped spec) = %v", err)
	}
	return spec
}

func shippedHVTest(t *testing.T, spec *engine.HealthRecoverySpec) *engine.TestSpec {
	t.Helper()
	i := slices.IndexFunc(spec.TestRegistry, func(ts engine.TestSpec) bool { return ts.ID == shippedTestHV })
	if i < 0 {
		t.Fatalf("the shipped spec has no test %s", shippedTestHV)
	}
	return &spec.TestRegistry[i]
}

// shippedHVResponse returns the response envelope dsx-hv-plugin prints for a
// golden. The golden holds only the measurements, which are passed on byte
// for byte.
func shippedHVResponse(t *testing.T, golden string) []byte {
	t.Helper()
	var doc struct {
		Measurements json.RawMessage `json:"measurements"`
	}
	if err := json.Unmarshal(shippedRead(t, golden), &doc); err != nil {
		t.Fatalf("parse %s: %v", golden, err)
	}
	resp, err := json.Marshal(map[string]any{
		"schema_version": "v1",
		"response": map[string]any{
			"plugin_version": "dsx-hv-plugin-v0.3.2",
			"raw_output":     "",
			"measurements":   doc.Measurements,
		},
	})
	if err != nil {
		t.Fatalf("wrap %s: %v", golden, err)
	}
	return resp
}

// shippedWritePlugin puts an executable script named name in dir, and the
// response it prints, if any, next to it.
func shippedWritePlugin(t *testing.T, dir, name, script string, response []byte) {
	t.Helper()
	path := filepath.Join(dir, name)
	if response != nil {
		if err := os.WriteFile(path+".response", response, 0o600); err != nil {
			t.Fatalf("write the response of %s: %v", name, err)
		}
	}
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write plugin %s: %v", name, err)
	}
}

// shippedRun stages the two responses as script plugins, builds Detection for
// platform with the production resolver, and runs the passive suite. It
// returns the plugin directory and the result.
func shippedRun(t *testing.T, spec *engine.HealthRecoverySpec, platform string, emResp, hvResp []byte) (string, *engine.DetectionResult) {
	t.Helper()
	dir := t.TempDir()
	shippedWritePlugin(t, dir, shippedEM, shippedReplayScript, emResp)
	shippedWritePlugin(t, dir, shippedHV, shippedReplayScript, hvResp)
	det, err := engine.NewDetection(spec, platform, engine.NewTestPluginDirResolver(dir, nil))
	if err != nil {
		t.Fatalf("NewDetection(shipped spec, %q) = %v", platform, err)
	}
	res, err := det.RunTestSuite(t.Context(), engine.DetectionRequest{SuiteIDs: []string{shippedSuite}})
	if err != nil {
		t.Fatalf("RunTestSuite(%s) on %s = %v", shippedSuite, platform, err)
	}
	return dir, res
}

// shippedOutcomes lists every check result as "check entity status", sorted,
// and counts the failing ones. The entity is "node" or the GPU's UUID.
func shippedOutcomes(res *engine.DetectionResult) (outcomes []string, failing int) {
	for _, test := range res.Tests {
		for _, c := range test.Checks {
			entity := "node"
			if c.Entity.GPU != nil {
				entity = c.Entity.GPU.UUID
			}
			outcomes = append(outcomes, c.CheckID+" "+entity+" "+string(c.Result))
			if c.Result == engine.CheckFail {
				failing++
			}
		}
	}
	slices.Sort(outcomes)
	return outcomes, failing
}

// shippedWant lists the outcome to expect for each measurement in responses,
// in the form shippedOutcomes returns: FAIL for a check in failing, and PASS
// otherwise. flagged is the same list, but with FAIL for the measurements that
// carry a message. Measurements of checks the spec does not list are left
// out, since Detection ignores them.
func shippedWant(t *testing.T, spec *engine.HealthRecoverySpec, failing []string, responses ...[]byte) (want, flagged []string) {
	t.Helper()
	listed := make(map[string]bool)
	for _, test := range spec.TestRegistry {
		for _, c := range test.Checks {
			listed[c.ID] = true
		}
	}
	status := map[bool]string{false: string(engine.CheckPass), true: string(engine.CheckFail)}
	for _, raw := range responses {
		for _, m := range parseResponse(t, raw).Measurements {
			if !listed[m.CheckID] {
				continue
			}
			entity := "node"
			if m.Entity.GPU != nil {
				entity = m.Entity.GPU.UUID
			}
			want = append(want, m.CheckID+" "+entity+" "+status[slices.Contains(failing, m.CheckID)])
			flagged = append(flagged, m.CheckID+" "+entity+" "+status[len(m.Messages) > 0])
		}
	}
	slices.Sort(want)
	slices.Sort(flagged)
	return want, flagged
}

// shippedPlannedAction returns the action Recovery plans first for an
// unhealthy result. Diagnostic and Recovery.Plan accept the result only if
// every failing check has an attribution rule and a verdict mapping.
func shippedPlannedAction(t *testing.T, spec *engine.HealthRecoverySpec, res *engine.DetectionResult) string {
	t.Helper()
	diag, err := engine.NewDiagnostic(spec).Attribute(t.Context(), engine.DiagnosticRequest{DetectionResult: *res})
	if err != nil {
		t.Fatalf("Attribute(detection result) = %v", err)
	}
	rec, err := engine.NewRecovery(spec, shippedStubRecoveryDir(t, spec))
	if err != nil {
		t.Fatalf("NewRecovery(shipped spec) = %v", err)
	}
	plan, err := rec.Plan(t.Context(), engine.RecoveryPlanRequest{
		DiagnosticHistory: engine.DiagnosticHistory{Runs: []engine.DiagnosticRun{{Attempt: 1, Result: *diag}}},
	})
	if err != nil {
		t.Fatalf("Plan(%+v) = %v", diag.Verdicts, err)
	}
	return plan.ActionType
}

func TestShippedE2E_GoldensThroughDetectionToRecoveryPlan(t *testing.T) {
	spec := shippedLoadSpec(t)
	var hvChecks []string
	for _, c := range shippedHVTest(t, spec).Checks {
		hvChecks = append(hvChecks, c.ID)
	}
	// The spec lists 58 NV-HV checks: 4 node checks, 10 per-GPU checks and 44
	// XID checks. Each golden also holds measurements of checks the spec does
	// not list, which Detection ignores.
	//
	// The clean golden has 4 GPUs and reports each XID check once for the
	// node: 4 + 10*4 + 44 = 88 results, plus 1 from
	// gce-emergent-maintenance-plugin.
	const wantCleanResults = 89
	// The all-fail golden has 3 GPUs and reports each XID check once, for the
	// GPU that logged the XIDs: 4 + 10*3 + 44 = 78 results, plus 1 from
	// gce-emergent-maintenance-plugin.
	const wantAllFailResults = 79
	// The all-fail golden logged no Xid 151, 154 or 159, and of the Xid 149
	// subtypes only 149.4, so 20 of the 44 XID checks pass in it. Every
	// other NV-HV check fails.
	hvAllFailPassing := []string{"gpu_xid_151", "gpu_xid_154", "gpu_xid_159"}
	for _, sub := range []string{"1", "2", "a", "f", "10", "11", "12", "15", "16", "20", "21", "22", "23", "24", "25", "2a", "2b"} {
		hvAllFailPassing = append(hvAllFailPassing, "gpu_xid_149_"+sub)
	}
	hvAllFailFailing := slices.DeleteFunc(slices.Clone(hvChecks), func(c string) bool { return slices.Contains(hvAllFailPassing, c) })
	if listed := len(hvChecks) - len(hvAllFailFailing); listed != len(hvAllFailPassing) {
		t.Fatalf("the shipped spec lists %d of the %d checks that pass in the all-fail golden, want all of them", listed, len(hvAllFailPassing))
	}
	tests := []struct {
		name     string
		platform string
		emGolden string
		hvGolden string
		// failing lists the checks that fail, on every entity that reports
		// them. Every other check passes.
		failing     []string
		wantResults int
		wantFailing int
		// toolFlagged means the tool's own rules flagged every failure: it
		// writes a message only on a measurement it finds unhealthy, and
		// Detection never reads messages, so the failing results must be
		// exactly the measurements that carry one.
		toolFlagged bool
		wantStatus  engine.HealthStatus
		wantAction  string // what Recovery plans, or empty on a healthy node
	}{
		{
			name:        "healthy_node",
			platform:    "gb300",
			emGolden:    shippedEMClean,
			hvGolden:    shippedHVClean,
			wantResults: wantCleanResults,
			wantStatus:  engine.Healthy,
		},
		{
			name:        "healthy_vr_node",
			platform:    "vr",
			emGolden:    shippedEMClean,
			hvGolden:    shippedHVVRClean,
			wantResults: wantCleanResults,
			wantStatus:  engine.Healthy,
		},
		{
			// The node reports the gb300 power limit of 1400 W, and the
			// gb200 limit is 1200 W.
			name:        "power_limit_of_another_platform",
			platform:    "gb200",
			emGolden:    shippedEMClean,
			hvGolden:    shippedHVClean,
			failing:     []string{"gpu_power_limit"},
			wantResults: wantCleanResults,
			wantFailing: 4,
			wantStatus:  engine.Unhealthy,
			wantAction:  "reboot-os",
		},
		{
			// The node is a gb300. vr expects 36 NUMA nodes where it has 34,
			// a 2300 W power limit where it has 1400 W, and 36 NVLinks where it
			// has 18: one node check and two checks on each of the 4 GPUs fail.
			// The vr limits on power draw, P-state and NVLink speed (at least
			// 41000 MB/s, where it has 53125 MB/s) are wider than gb300's, so
			// those criteria pass.
			name:        "thresholds_of_vr_on_a_gb300_node",
			platform:    "vr",
			emGolden:    shippedEMClean,
			hvGolden:    shippedHVClean,
			failing:     []string{"numa_node_count", "gpu_power_limit", "nvlink_bandwidth_count_speed"},
			wantResults: wantCleanResults,
			wantFailing: 9,
			wantStatus:  engine.Unhealthy,
			wantAction:  "reboot-os",
		},
		{
			name:        "every_nvhv_check_with_a_logged_fault_fails",
			platform:    "gb300",
			emGolden:    shippedEMClean,
			hvGolden:    shippedHVAllFail,
			failing:     hvAllFailFailing,
			wantResults: wantAllFailResults,
			wantFailing: 58,
			toolFlagged: true,
			wantStatus:  engine.Unhealthy,
			wantAction:  "report-faulty-host",
		},
		{
			name:        "emergent_maintenance_pending",
			platform:    "gb300",
			emGolden:    shippedEMPending,
			hvGolden:    shippedHVClean,
			failing:     []string{"emergent_maintenance_pending"},
			wantResults: wantCleanResults,
			wantFailing: 1,
			wantStatus:  engine.Unhealthy,
			wantAction:  "approve-emergent-maintenance",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			emResp, hvResp := shippedRead(t, tc.emGolden), shippedHVResponse(t, tc.hvGolden)
			_, res := shippedRun(t, spec, tc.platform, emResp, hvResp)
			got, gotFailing := shippedOutcomes(res)
			want, flagged := shippedWant(t, spec, tc.failing, emResp, hvResp)
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("RunTestSuite(%s) on %s check results (-want +got):\n%s", shippedSuite, tc.platform, diff)
			}
			if len(got) != tc.wantResults || gotFailing != tc.wantFailing {
				t.Errorf("RunTestSuite(%s) on %s gave %d check results with %d failing, want %d with %d failing", shippedSuite, tc.platform, len(got), gotFailing, tc.wantResults, tc.wantFailing)
			}
			if res.Status != tc.wantStatus {
				t.Errorf("RunTestSuite(%s) on %s status = %s, want %s", shippedSuite, tc.platform, res.Status, tc.wantStatus)
			}
			if tc.toolFlagged {
				if diff := cmp.Diff(flagged, got); diff != "" {
					t.Errorf("RunTestSuite(%s) on %s check results vs measurements with a message (-want +got):\n%s", shippedSuite, tc.platform, diff)
				}
			}
			if tc.wantAction != "" {
				if action := shippedPlannedAction(t, spec, res); action != tc.wantAction {
					t.Errorf("Plan(%s result) action = %q, want %q", tc.name, action, tc.wantAction)
				}
			}
		})
	}
}

// shippedCall is what one script plugin was started with.
type shippedCall struct {
	Args    []string
	Request api.TestPluginRequest
}

// TestShippedE2E_PluginCallsPassWireSchemas checks what crosses the plugin
// boundary in a run of the shipped spec: the args and request each plugin
// got, and that the requests and the responses pass their schemas.
func TestShippedE2E_PluginCallsPassWireSchemas(t *testing.T) {
	emResp, hvResp := shippedRead(t, shippedEMClean), shippedHVResponse(t, shippedHVClean)
	dir, _ := shippedRun(t, shippedLoadSpec(t), "gb300", emResp, hvResp)

	reqSchema := testutil.CompileSchema(t, shippedRequestSchema)
	want := map[string]shippedCall{
		shippedEM: {
			Args:    []string{"check"},
			Request: api.TestPluginRequest{TestID: shippedTestEM, Params: map[string]string{"source": "mds"}},
		},
		shippedHV: {
			Request: api.TestPluginRequest{TestID: shippedTestHV, Params: map[string]string{}},
		},
	}
	got := make(map[string]shippedCall)
	for name := range want {
		args, err := os.ReadFile(filepath.Join(dir, name+".args"))
		if err != nil {
			t.Fatalf("read the args %s got: %v", name, err)
		}
		stdin, err := os.ReadFile(filepath.Join(dir, name+".stdin"))
		if err != nil {
			t.Fatalf("read the stdin %s got: %v", name, err)
		}
		if err := shippedValidateJSON(t, reqSchema, stdin); err != nil {
			t.Errorf("the request %s got fails the request schema: %v\nstdin: %s", name, err, stdin)
		}
		// The request schema, checked above, pins the envelope and its
		// schema_version.
		var env api.TestPluginRequestEnvelope
		if err := json.Unmarshal(stdin, &env); err != nil || env.Request == nil {
			t.Fatalf("parse the request envelope %s got: %v with request %v\nstdin: %s", name, err, env.Request, stdin)
		}
		got[name] = shippedCall{Args: strings.Fields(string(args)), Request: *env.Request}
	}
	if diff := cmp.Diff(want, got, cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("RunTestSuite(%s) plugin args and requests (-want +got):\n%s", shippedSuite, diff)
	}

	respSchema := testutil.CompileSchema(t, shippedResponseSchema)
	responses := map[string][]byte{
		shippedEMClean:   emResp,
		shippedEMPending: shippedRead(t, shippedEMPending),
		shippedHVClean:   hvResp,
		shippedHVAllFail: shippedHVResponse(t, shippedHVAllFail),
	}
	for golden, resp := range responses {
		if err := shippedValidateJSON(t, respSchema, resp); err != nil {
			t.Errorf("the response from %s fails the response schema: %v", golden, err)
		}
	}
}

func TestShippedE2E_SpecPassesItsSchema(t *testing.T) {
	var spec map[string]any
	if err := yaml.Unmarshal(shippedRead(t, testutil.SpecFile), &spec); err != nil {
		t.Fatalf("parse the shipped spec: %v", err)
	}
	specJSON, err := json.Marshal(spec)
	if err != nil {
		t.Fatalf("shipped spec as JSON: %v", err)
	}
	if err := shippedValidateJSON(t, testutil.CompileSchema(t, shippedSpecSchema), specJSON); err != nil {
		t.Errorf("the shipped spec fails the spec schema: %v", err)
	}
}

// TestShippedE2E_SpecLoadsInEngine checks that the engine accepts the shipped
// spec: ParseSpec passes its validation, and Detection builds for every target
// platform with the production plugin resolver. The spec's content is checked
// in spec/config/shipped_spec_test.go.
func TestShippedE2E_SpecLoadsInEngine(t *testing.T) {
	spec := shippedLoadSpec(t)
	if len(spec.Metadata.TargetPlatform) == 0 {
		t.Fatal("the shipped spec has no target platform")
	}
	dir := t.TempDir()
	shippedWritePlugin(t, dir, shippedEM, shippedReplayScript, nil)
	shippedWritePlugin(t, dir, shippedHV, shippedReplayScript, nil)
	for _, platform := range spec.Metadata.TargetPlatform {
		if _, err := engine.NewDetection(spec, platform, engine.NewTestPluginDirResolver(dir, nil)); err != nil {
			t.Errorf("NewDetection(shipped spec, %q) = %v, want no error", platform, err)
		}
	}
}

// TestShippedE2E_TimeoutStopsThePlugin checks that a test's timeoutSec ends a
// plugin that hangs: the run fails and the plugin gets SIGTERM.
func TestShippedE2E_TimeoutStopsThePlugin(t *testing.T) {
	spec := shippedLoadSpec(t)
	timeoutSec := 1
	shippedHVTest(t, spec).TimeoutSec = &timeoutSec

	dir := t.TempDir()
	shippedWritePlugin(t, dir, shippedEM, shippedReplayScript, shippedRead(t, shippedEMClean))
	shippedWritePlugin(t, dir, shippedHV, shippedHangScript, nil)
	det, err := engine.NewDetection(spec, "gb300", engine.NewTestPluginDirResolver(dir, nil))
	if err != nil {
		t.Fatalf("NewDetection(shipped spec) = %v", err)
	}
	res, err := det.RunTestSuite(t.Context(), engine.DetectionRequest{SuiteIDs: []string{shippedSuite}})
	if res != nil || err == nil {
		t.Errorf("RunTestSuite(%s) with a hung %s = (%+v, %v), want no result and an error", shippedSuite, shippedHV, res, err)
	}
	marker, _ := os.ReadFile(filepath.Join(dir, shippedHV+".signal"))
	if got := strings.TrimSpace(string(marker)); got != "TERM" {
		t.Errorf("signal marker of %s = %q, want %q", shippedHV, got, "TERM")
	}
}
