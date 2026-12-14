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

package engine_test

import (
	"maps"
	"slices"
	"testing"

	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/engine"

	"github.com/google/go-cmp/cmp"
)

// Fixture check IDs. Each maps to the verdict of the same name
// unless noted.
const (
	gceEMPending              = "emergent_maintenance_pending"
	gceEMInProgress           = "GCE_EM_IN_PROGRESS"
	gpuXid13                  = "gpu_xid_13"
	gpuXid79                  = "gpu_xid_79"
	gpuXid95                  = "gpu_xid_95"
	gpuPowerLimit             = "gpu_power_limit"
	nvlinkBandwidthCountSpeed = "nvlink_bandwidth_count_speed"
	checkA                    = "check_a"        // maps to verdictZ
	checkB                    = "check_b"        // maps to verdictY
	checkC                    = "check_c"        // maps to verdictY
	unmappedCheck             = "unmapped_check" // no entry in the fixture spec
)

// Verdict names that differ from the check IDs that map to them.
const (
	verdictY = "verdict_y"
	verdictZ = "verdict_z"
)

// diagnosticSpecYAML is the fixture spec. attributionRules holds the mapped
// check/verdict pairs; the other sections are only there so the spec parses.
const diagnosticSpecYAML = `
apiVersion: healthrecovery.cloud.google.com/v1alpha1
kind: HealthRecoverySpec
metadata:
  name: diagnostic-fixture
  specVersion: 1
attributionRules:
  - checkId: emergent_maintenance_pending
    verdict: emergent_maintenance_pending
  - checkId: GCE_EM_IN_PROGRESS
    verdict: GCE_EM_IN_PROGRESS
  - checkId: gpu_xid_13
    verdict: gpu_xid_13
  - checkId: gpu_xid_79
    verdict: gpu_xid_79
  - checkId: gpu_xid_95
    verdict: gpu_xid_95
  - checkId: gpu_power_limit
    verdict: gpu_power_limit
  - checkId: nvlink_bandwidth_count_speed
    verdict: nvlink_bandwidth_count_speed
  - checkId: check_a
    verdict: verdict_z
  - checkId: check_b
    verdict: verdict_y
  - checkId: check_c
    verdict: verdict_y
recoveryActionRegistry:
  - id: reboot
    priority: 0
    applicableEntity: NODE
    plugin: os-reboot
    lifecycle: RESUME_AFTER_ACTION
verdictMappings:
  - verdict: gpu_xid_79
    recoveryActions: [reboot]
    validationSuite: passive-suite
`

// diagFixtureSpec parses diagnosticSpecYAML.
func diagFixtureSpec(t *testing.T) *engine.HealthRecoverySpec {
	t.Helper()
	parsed, err := engine.ParseSpec([]byte(diagnosticSpecYAML))
	if err != nil {
		t.Fatalf("ParseSpec(diagnosticSpecYAML) unexpected error: %v", err)
	}
	return parsed
}

// diagEntity identifies a fixture entity. entity() builds a fresh
// engine.Entity each time, so nothing shares a pointer.
type diagEntity int

const (
	diagNode diagEntity = iota // Node entity (no GPU).
	g0                         // GPU with UUID u0.
	g1                         // GPU with UUID u1.
	eNone                      // Malformed entity: neither Node nor GPU set.
)

func (e diagEntity) entity() engine.Entity {
	switch e {
	case diagNode:
		return engine.Entity{Node: &engine.NodeRef{}}
	case g0:
		return engine.Entity{GPU: &engine.GPURef{UUID: "u0"}}
	case g1:
		return engine.Entity{GPU: &engine.GPURef{UUID: "u1"}}
	case eNone:
		return engine.Entity{}
	}
	panic("unknown diagEntity")
}

// fail is a check on e with Result FAIL and the given check ID.
func fail(e diagEntity, id string) engine.CheckResult {
	return engine.CheckResult{Entity: e.entity(), CheckID: id, Result: engine.CheckFail}
}

// pass is a check on e with Result PASS.
func pass(e diagEntity, id string) engine.CheckResult {
	return engine.CheckResult{Entity: e.entity(), CheckID: id, Result: engine.CheckPass}
}

// noresult is a check on e with Result NO_RESULT and a non-empty Error.
func noresult(e diagEntity, id string) engine.CheckResult {
	return engine.CheckResult{Entity: e.entity(), CheckID: id, Result: engine.CheckNoResult, Error: "could not be read"}
}

// test is a TestResult with no Error and the listed checks.
func test(checks ...engine.CheckResult) engine.TestResult {
	return engine.TestResult{TestID: "dsx-hv-passive-check", Checks: checks}
}

// testErr is a TestResult with Error "timeout" and the listed checks.
func testErr(checks ...engine.CheckResult) engine.TestResult {
	return engine.TestResult{Error: "timeout", Checks: checks}
}

// result is a DetectionResult with Status UNHEALTHY and the listed tests.
func result(tests ...engine.TestResult) engine.DetectionResult {
	return engine.DetectionResult{Status: engine.Unhealthy, Tests: tests}
}

// resultHealthy is a DetectionResult with Status HEALTHY and the listed tests.
func resultHealthy(tests ...engine.TestResult) engine.DetectionResult {
	return engine.DetectionResult{Status: engine.Healthy, Tests: tests}
}

// diagnosticWant is a row's expected output: the exact verdicts or an error.
type diagnosticWant struct {
	verdicts []engine.DiagnosisVerdict
	isError  bool
}

// wantNode expects node-level verdicts ("Node -> [verdicts]").
func wantNode(verdicts ...string) engine.DiagnosisVerdict {
	return engine.DiagnosisVerdict{Target: diagNode.entity(), Failures: verdicts}
}

// wantGPU expects GPU-level verdicts ("g0 -> [verdicts]").
func wantGPU(e diagEntity, verdicts ...string) engine.DiagnosisVerdict {
	return engine.DiagnosisVerdict{Target: e.entity(), Failures: verdicts}
}

// wantVerdicts expects exactly these verdicts, in order, and no error.
func wantVerdicts(verdicts ...engine.DiagnosisVerdict) diagnosticWant {
	return diagnosticWant{verdicts: verdicts}
}

// wantDiagError expects an error (a nil result and a non-nil error).
func wantDiagError() diagnosticWant {
	return diagnosticWant{isError: true}
}

// cloneDetectionResult returns a deep copy of in; nil stays nil.
func cloneDetectionResult(in engine.DetectionResult) engine.DetectionResult {
	out := in
	out.Tests = slices.Clone(in.Tests)
	for i := range out.Tests {
		checks := slices.Clone(out.Tests[i].Checks)
		for j := range checks {
			c := &checks[j]
			if c.Entity.Node != nil {
				n := *c.Entity.Node
				c.Entity.Node = &n
			}
			if c.Entity.GPU != nil {
				g := *c.Entity.GPU
				c.Entity.GPU = &g
			}
			c.Values = maps.Clone(c.Values)
			c.Messages = slices.Clone(c.Messages)
		}
		out.Tests[i].Checks = checks
	}
	return out
}

// TestDiagnosticFixtureSpec checks the fixture: attributionRules holds all
// expected check/verdict pairs, with no entry for unmappedCheck.
func TestDiagnosticFixtureSpec(t *testing.T) {
	want := []engine.AttributionRule{
		{CheckID: gceEMPending, Verdict: gceEMPending},
		{CheckID: gceEMInProgress, Verdict: gceEMInProgress},
		{CheckID: gpuXid13, Verdict: gpuXid13},
		{CheckID: gpuXid79, Verdict: gpuXid79},
		{CheckID: gpuXid95, Verdict: gpuXid95},
		{CheckID: gpuPowerLimit, Verdict: gpuPowerLimit},
		{CheckID: nvlinkBandwidthCountSpeed, Verdict: nvlinkBandwidthCountSpeed},
		{CheckID: checkA, Verdict: verdictZ},
		{CheckID: checkB, Verdict: verdictY},
		{CheckID: checkC, Verdict: verdictY},
	}
	got := diagFixtureSpec(t).AttributionRules
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("fixture attributionRules diff (-want +got):\n%s", diff)
	}
}
