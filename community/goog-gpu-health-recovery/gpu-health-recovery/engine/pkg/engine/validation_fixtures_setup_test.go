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

// Fixture vocabulary for the Validation engine's black-box contract tests.
// One Go helper per shorthand used in the test tables, prefixed
// with "val" to keep the engine_test namespace free of collisions with the
// Diagnostic, Recovery and Orchestrator fixtures.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/engine"

	"github.com/google/go-cmp/cmp"
	"github.com/santhosh-tekuri/jsonschema/v5"
)

// Verdicts and suites of the fixture spec.
const (
	valVerdictNodeMaint = "node_maint"
	valVerdictXidA      = "xid_a"
	valVerdictXidB      = "xid_b"
	valVerdictXidC      = "xid_c"
	// valVerdictGPUDFault is the verdict of check xid_d: the one attribution
	// rule whose verdict is not named after its check.
	valVerdictGPUDFault = "gpu_d_fault"

	valSuiteMaint   = "suite_maint"
	valSuitePassive = "suite_passive"
	valSuiteActive  = "suite_active"

	valTestNVHV       = "dsx-hv-passive-check"
	valTestEM         = "emergent-maintenance-check"
	valTestActive     = "active-check"
	valCheckEMProbe   = "em_probe"
	valCheckXidD      = "xid_d"
	valCheckNotInSpec = "not_in_spec"
)

// valSpecYAML is the HealthRecoverySpec fixture for the Validation contract tests.
const valSpecYAML = `
apiVersion: healthrecovery.cloud.google.com/v1alpha1
kind: HealthRecoverySpec
metadata:
  name: validation-fixture
  specVersion: 1
  targetPlatform: [gb200]
testSuites:
  - id: suite_active
    tests: [active-check]
  - id: suite_maint
    tests: [emergent-maintenance-check]
  - id: suite_passive
    tests: [dsx-hv-passive-check]
testRegistry:
  - id: active-check
    plugin: fake-active
    args: ["check"]
    intrusiveness: PASSIVE
    checks:
      - id: xid_c
        emittedValues:
          - { name: count, type: integer, unit: "count" }
        criteria:
          - { id: crit-xid-c, signal: count, operator: EQUAL, value: 0 }
  - id: emergent-maintenance-check
    plugin: fake-maint
    args: ["check"]
    intrusiveness: PASSIVE
    checks:
      - id: node_maint
        emittedValues:
          - { name: maintenance_pending, type: boolean }
        criteria:
          - { id: crit-node-maint, signal: maintenance_pending, operator: EQUAL, value: false }
      - id: em_probe
        emittedValues:
          - { name: probe_ok, type: boolean }
        criteria:
          - { id: crit-em-probe, signal: probe_ok, operator: EQUAL, value: true }
  - id: dsx-hv-passive-check
    plugin: fake-passive
    args: ["check"]
    intrusiveness: PASSIVE
    checks:
      - id: xid_a
        emittedValues:
          - { name: count, type: integer, unit: "count" }
        criteria:
          - { id: crit-xid-a, signal: count, operator: EQUAL, value: 0 }
      - id: xid_b
        emittedValues:
          - { name: count, type: integer, unit: "count" }
        criteria:
          - { id: crit-xid-b, signal: count, operator: EQUAL, value: 0 }
      - id: xid_d
        emittedValues:
          - { name: count, type: integer, unit: "count" }
        criteria:
          - { id: crit-xid-d, signal: count, operator: EQUAL, value: 0 }
attributionRules:
  - { checkId: node_maint, verdict: node_maint }
  - { checkId: em_probe, verdict: em_probe }
  - { checkId: xid_a, verdict: xid_a }
  - { checkId: xid_b, verdict: xid_b }
  - { checkId: xid_c, verdict: xid_c }
  - { checkId: xid_d, verdict: gpu_d_fault }
verdictMappings:
  - verdict: node_maint
    recoveryActions: [maintenance]
    validationSuite: suite_maint
  - verdict: xid_a
    recoveryActions: [reboot, escalate]
    validationSuite: suite_passive
  - verdict: xid_b
    recoveryActions: [reboot, escalate]
    validationSuite: suite_passive
  - verdict: xid_c
    recoveryActions: [escalate]
    validationSuite: suite_active
  - verdict: gpu_d_fault
    recoveryActions: [escalate]
    validationSuite: suite_active
recoveryActionRegistry:
  - { id: maintenance, priority: 0, applicableEntity: NODE, plugin: maintenance-approver, lifecycle: TERMINAL_ESCALATION }
  - { id: escalate, priority: 1, applicableEntity: NODE, plugin: escalation-formatter, lifecycle: TERMINAL_ESCALATION }
  - { id: reboot, priority: 2, applicableEntity: NODE, plugin: os-reboot, lifecycle: RESUME_AFTER_ACTION }
`

// valSpec parses the fixture spec.
func valSpec(t *testing.T) *engine.HealthRecoverySpec {
	t.Helper()
	spec, err := engine.ParseSpec([]byte(valSpecYAML))
	if err != nil {
		t.Fatalf("ParseSpec(valSpecYAML) failed: %v", err)
	}
	return spec
}

// newValidation builds the engine under test from the fixture spec.
func newValidation(t *testing.T) *engine.Validation {
	t.Helper()
	return engine.NewValidation(valSpec(t))
}

func valSchemaPath(t *testing.T, name string) string {
	t.Helper()
	p := filepath.Join("..", "..", "..", "spec", "schema", name)
	if _, err := os.Stat(p); err == nil {
		return p
	}
	t.Fatalf("schema file %s not found at %s", name, p)
	return ""
}

func valCompileSchema(t *testing.T, schemaName string) *jsonschema.Schema {
	t.Helper()
	b, err := os.ReadFile(valSchemaPath(t, schemaName))
	if err != nil {
		t.Fatalf("read %s: %v", schemaName, err)
	}
	c := jsonschema.NewCompiler()
	c.Draft = jsonschema.Draft2020
	url := "file:///schemas/" + schemaName
	if err := c.AddResource(url, bytes.NewReader(b)); err != nil {
		t.Fatalf("add schema %s: %v", schemaName, err)
	}
	s, err := c.Compile(url)
	if err != nil {
		t.Fatalf("compile schema %s: %v", schemaName, err)
	}
	return s
}

func valValidateSummaryReportSchema(t *testing.T, r *engine.SummaryReport) {
	t.Helper()
	rawJSON, err := json.Marshal(r)
	if err != nil {
		t.Fatalf("json.Marshal(SummaryReport): %v", err)
	}
	dec := json.NewDecoder(bytes.NewReader(rawJSON))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		t.Fatalf("decode SummaryReport JSON: %v", err)
	}
	if err := valCompileSchema(t, "summary_report.v1.schema.json").Validate(doc); err != nil {
		t.Errorf("SummaryReport fails summary_report.v1.schema.json: %v\nJSON: %s", err, rawJSON)
	}
}

// Entities.
func valNode() engine.Entity { return engine.Entity{Node: &engine.NodeRef{}} }
func valGPU0() engine.Entity {
	return engine.Entity{GPU: &engine.GPURef{UUID: "GPU-0008-0000-0000-0000"}}
}
func valGPU1() engine.Entity {
	return engine.Entity{GPU: &engine.GPURef{UUID: "GPU-0009-0000-0000-0000"}}
}

// Check builders.
func valPassCheck(e engine.Entity, id string) engine.CheckResult {
	return engine.CheckResult{Entity: e, CheckID: id, Result: engine.CheckPass}
}

// valFailCheck is a FAIL check carrying the value the fixture spec declares
// for it: count for the xid checks (and
// for not_in_spec, which has no spec entry), maintenance_pending for
// node_maint and probe_ok for em_probe.
func valFailCheck(e engine.Entity, id string) engine.CheckResult {
	values := map[string]any{"count": float64(1)}
	switch id {
	case valVerdictNodeMaint:
		values = map[string]any{"maintenance_pending": true}
	case valCheckEMProbe:
		values = map[string]any{"probe_ok": false}
	}
	return engine.CheckResult{
		Entity:   e,
		CheckID:  id,
		Result:   engine.CheckFail,
		Values:   values,
		Messages: []string{id + " detected"},
	}
}

func valNoResultCheck(e engine.Entity, id string) engine.CheckResult {
	return engine.CheckResult{
		Entity:   e,
		CheckID:  id,
		Result:   engine.CheckNoResult,
		Values:   map[string]any{"probe": map[string]any{"source": "cache"}},
		Error:    "measurement unavailable",
		Messages: []string{id + " measurement unavailable"},
	}
}

// valPassChecks returns n passing checks named pass_check_<i>, alternating
// between GPU0 and GPU1.
func valPassChecks(n int) []engine.CheckResult {
	checks := make([]engine.CheckResult, 0, n)
	for i := 1; i <= n; i++ {
		e := valGPU0()
		if i%2 == 0 {
			e = valGPU1()
		}
		checks = append(checks, valPassCheck(e, fmt.Sprintf("pass_check_%d", i)))
	}
	return checks
}

// Detection runs.

// valDetHealthy is attempt n, HEALTHY, 100 passing, 0 failing, 0 no-result.
func valDetHealthy(n uint32) engine.DetectionRun {
	return engine.DetectionRun{Attempt: n, Result: engine.DetectionResult{
		Status: engine.Healthy,
		Tests:  []engine.TestResult{{TestID: valTestNVHV, Checks: valPassChecks(100)}},
	}}
}

// valDetHealthyNR is attempt n, HEALTHY, 99 passing, 0 failing, 1 no-result:
// em_probe NO_RESULT on Node under emergent-maintenance-check. A check that
// could not be read does not make the node unhealthy (3.1 "Pass report with a
// not-run check").
func valDetHealthyNR(n uint32) engine.DetectionRun {
	return engine.DetectionRun{Attempt: n, Result: engine.DetectionResult{
		Status: engine.Healthy,
		Tests: []engine.TestResult{
			{TestID: valTestNVHV, Checks: valPassChecks(99)},
			{TestID: valTestEM, Checks: []engine.CheckResult{valNoResultCheck(valNode(), valCheckEMProbe)}},
		},
	}}
}

// valDetXidA is attempt n, UNHEALTHY, 98 passing, 2 failing: xid_a FAIL on
// GPU0 and on GPU1, all under dsx-hv-passive-check.
func valDetXidA(n uint32) engine.DetectionRun {
	checks := append([]engine.CheckResult{
		valFailCheck(valGPU0(), valVerdictXidA),
		valFailCheck(valGPU1(), valVerdictXidA),
	}, valPassChecks(98)...)
	return engine.DetectionRun{Attempt: n, Result: engine.DetectionResult{
		Status: engine.Unhealthy,
		Tests:  []engine.TestResult{{TestID: valTestNVHV, Checks: checks}},
	}}
}

// valDetMulti is attempt n, UNHEALTHY, 100 checks across two tests:
// dsx-hv-passive-check holds xid_a FAIL on GPU0, xid_a FAIL on GPU1, xid_b PASS
// on GPU0 and 95 further PASS checks; emergent-maintenance-check holds
// node_maint FAIL on Node and em_probe NO_RESULT on Node. Totals: 96 pass,
// 3 fail, 1 no-result.
func valDetMulti(n uint32) engine.DetectionRun {
	nvhv := append([]engine.CheckResult{
		valFailCheck(valGPU0(), valVerdictXidA),
		valFailCheck(valGPU1(), valVerdictXidA),
		valPassCheck(valGPU0(), valVerdictXidB),
	}, valPassChecks(95)...)
	em := []engine.CheckResult{
		valFailCheck(valNode(), valVerdictNodeMaint),
		valNoResultCheck(valNode(), valCheckEMProbe),
	}
	return engine.DetectionRun{Attempt: n, Result: engine.DetectionResult{
		Status: engine.Unhealthy,
		Tests: []engine.TestResult{
			{TestID: valTestNVHV, Checks: nvhv},
			{TestID: valTestEM, Checks: em},
		},
	}}
}

// valDetMaint is attempt n, UNHEALTHY, 99 passing, 1 failing: node_maint FAIL
// on Node under emergent-maintenance-check; 0 no-result.
func valDetMaint(n uint32) engine.DetectionRun {
	return engine.DetectionRun{Attempt: n, Result: engine.DetectionResult{
		Status: engine.Unhealthy,
		Tests: []engine.TestResult{
			{TestID: valTestNVHV, Checks: valPassChecks(99)},
			{TestID: valTestEM, Checks: []engine.CheckResult{valFailCheck(valNode(), valVerdictNodeMaint)}},
		},
	}}
}

// valDetMixed is attempt n, UNHEALTHY, 96 passing, 4 failing: node_maint FAIL
// on Node under emergent-maintenance-check, xid_a FAIL on GPU0 and xid_b FAIL
// on GPU1 under dsx-hv-passive-check, and xid_c FAIL on GPU0 under active-check.
func valDetMixed(n uint32) engine.DetectionRun {
	return engine.DetectionRun{Attempt: n, Result: engine.DetectionResult{
		Status: engine.Unhealthy,
		Tests: []engine.TestResult{
			{TestID: valTestEM, Checks: []engine.CheckResult{valFailCheck(valNode(), valVerdictNodeMaint)}},
			{TestID: valTestNVHV, Checks: append([]engine.CheckResult{
				valFailCheck(valGPU0(), valVerdictXidA),
				valFailCheck(valGPU1(), valVerdictXidB),
			}, valPassChecks(96)...)},
			{TestID: valTestActive, Checks: []engine.CheckResult{valFailCheck(valGPU0(), valVerdictXidC)}},
		},
	}}
}

// valDetNotInSpec is attempt n, UNHEALTHY, 98 passing, 2 failing: not_in_spec
// FAIL and xid_a FAIL on GPU0 under dsx-hv-passive-check.
func valDetNotInSpec(n uint32) engine.DetectionRun {
	checks := append([]engine.CheckResult{
		valFailCheck(valGPU0(), valCheckNotInSpec),
		valFailCheck(valGPU0(), valVerdictXidA),
	}, valPassChecks(98)...)
	return engine.DetectionRun{Attempt: n, Result: engine.DetectionResult{
		Status: engine.Unhealthy,
		Tests:  []engine.TestResult{{TestID: valTestNVHV, Checks: checks}},
	}}
}

// valDetXidD is attempt n, UNHEALTHY, 99 passing, 1 failing: xid_d FAIL on
// GPU0 under dsx-hv-passive-check. xid_d is attributed to gpu_d_fault, whose
// suite is suite_active (2.2 "Check and verdict names differ").
func valDetXidD(n uint32) engine.DetectionRun {
	checks := append([]engine.CheckResult{valFailCheck(valGPU0(), valCheckXidD)}, valPassChecks(99)...)
	return engine.DetectionRun{Attempt: n, Result: engine.DetectionResult{
		Status: engine.Unhealthy,
		Tests:  []engine.TestResult{{TestID: valTestNVHV, Checks: checks}},
	}}
}

// valDetProbe is attempt n, UNHEALTHY, 98 passing, 2 failing: xid_a FAIL on
// GPU0 under dsx-hv-passive-check and em_probe FAIL on Node under
// emergent-maintenance-check. em_probe has an attribution rule and no
// verdictMappings entry (2.3 "Verdict without a mapping").
func valDetProbe(n uint32) engine.DetectionRun {
	nvhv := append([]engine.CheckResult{valFailCheck(valGPU0(), valVerdictXidA)}, valPassChecks(98)...)
	return engine.DetectionRun{Attempt: n, Result: engine.DetectionResult{
		Status: engine.Unhealthy,
		Tests: []engine.TestResult{
			{TestID: valTestNVHV, Checks: nvhv},
			{TestID: valTestEM, Checks: []engine.CheckResult{valFailCheck(valNode(), valCheckEMProbe)}},
		},
	}}
}

// valDet is Det[runs...]: a DetectionHistory holding the runs in order.
func valDet(runs ...engine.DetectionRun) engine.DetectionHistory {
	return engine.DetectionHistory{SchemaVersion: 1, JourneyID: "val-journey", Runs: runs}
}

// Diagnostic runs.

func valVerdict(target engine.Entity, failures ...string) engine.DiagnosisVerdict {
	return engine.DiagnosisVerdict{Target: target, Failures: failures}
}

// valDiagXidA is attempt n, verdicts GPU0 [xid_a], GPU1 [xid_a].
func valDiagXidA(n uint32) engine.DiagnosticRun {
	return engine.DiagnosticRun{Attempt: n, Result: engine.DiagnosticResult{Verdicts: []engine.DiagnosisVerdict{
		valVerdict(valGPU0(), valVerdictXidA),
		valVerdict(valGPU1(), valVerdictXidA),
	}}}
}

// valDiagMixed is attempt n, verdicts Node [node_maint], GPU0 [xid_a, xid_c],
// GPU1 [xid_b].
func valDiagMixed(n uint32) engine.DiagnosticRun {
	return engine.DiagnosticRun{Attempt: n, Result: engine.DiagnosticResult{Verdicts: []engine.DiagnosisVerdict{
		valVerdict(valNode(), valVerdictNodeMaint),
		valVerdict(valGPU0(), valVerdictXidA, valVerdictXidC),
		valVerdict(valGPU1(), valVerdictXidB),
	}}}
}

// valDiagEmpty is attempt n, zero verdicts.
func valDiagEmpty(n uint32) engine.DiagnosticRun {
	return engine.DiagnosticRun{Attempt: n, Result: engine.DiagnosticResult{Verdicts: []engine.DiagnosisVerdict{}}}
}

// valDiagEmptyFailures is attempt n, verdicts GPU0 [xid_a], GPU1 []: one
// verdict with an empty Failures list next to a valid one (2.4 "Verdict with
// no failures").
func valDiagEmptyFailures(n uint32) engine.DiagnosticRun {
	return engine.DiagnosticRun{Attempt: n, Result: engine.DiagnosticResult{Verdicts: []engine.DiagnosisVerdict{
		valVerdict(valGPU0(), valVerdictXidA),
		{Target: valGPU1(), Failures: []string{}},
	}}}
}

// valDiagNotInSpec is attempt n, single verdict GPU0 [not_in_spec, xid_a]:
// one verdict the fixture spec has no verdictMappings entry for next to one
// that does (Suite selection 2; 2.3 rows).
func valDiagNotInSpec(n uint32) engine.DiagnosticRun {
	return engine.DiagnosticRun{Attempt: n, Result: engine.DiagnosticResult{Verdicts: []engine.DiagnosisVerdict{
		valVerdict(valGPU0(), "not_in_spec", valVerdictXidA),
	}}}
}

// valDiagMaint is attempt n, single verdict Node [node_maint].
func valDiagMaint(n uint32) engine.DiagnosticRun {
	return engine.DiagnosticRun{Attempt: n, Result: engine.DiagnosticResult{Verdicts: []engine.DiagnosisVerdict{
		valVerdict(valNode(), valVerdictNodeMaint),
	}}}
}

// valDiagXidD is attempt n, single verdict GPU0 [gpu_d_fault], the verdict
// xid_d is attributed to.
func valDiagXidD(n uint32) engine.DiagnosticRun {
	return engine.DiagnosticRun{Attempt: n, Result: engine.DiagnosticResult{Verdicts: []engine.DiagnosisVerdict{
		valVerdict(valGPU0(), valVerdictGPUDFault),
	}}}
}

// valDiagProbe is attempt n, verdicts Node [em_probe], GPU0 [xid_a].
func valDiagProbe(n uint32) engine.DiagnosticRun {
	return engine.DiagnosticRun{Attempt: n, Result: engine.DiagnosticResult{Verdicts: []engine.DiagnosisVerdict{
		valVerdict(valNode(), valCheckEMProbe),
		valVerdict(valGPU0(), valVerdictXidA),
	}}}
}

// valDiag is Diag[runs...].
func valDiag(runs ...engine.DiagnosticRun) engine.DiagnosticHistory {
	return engine.DiagnosticHistory{SchemaVersion: 1, JourneyID: "val-journey", Runs: runs}
}

// Recovery results and runs.

// valResume is RESUME(x): Execute's output for a RESUME_AFTER_ACTION step.
func valResume(x string) engine.RecoveryResult {
	return engine.RecoveryResult{Outcome: engine.ResumeAfterAction, ActionType: x, Targets: []engine.Entity{valNode()}, Command: "cmd-" + x}
}

// valTerminal is TERMINAL(x).
func valTerminal(x string) engine.RecoveryResult {
	return engine.RecoveryResult{Outcome: engine.TerminalEscalation, ActionType: x, Targets: []engine.Entity{valNode()}, Command: "cmd-" + x}
}

// valPluginMessage is M: the message a recovery plugin returned with its
// command, in the wording of the report-host-as-faulty plugin. Validation
// treats it as opaque text.
const valPluginMessage = "The diagnostic log archive is saved on this node's local disk (path: /var/log/gpu-health-recovery/journey_logs/550e8400-e29b-41d4-a716-446655440000.tar.gz). Copy it to persistent storage before the host is repaired or replaced, and share it with Google Support for Root Cause Analysis (RCA)."

// valWithMessage turns RESUME(x) or TERMINAL(x) into RESUME(x, m) or
// TERMINAL(x, m): the same result with Message m.
func valWithMessage(rr engine.RecoveryResult, m string) engine.RecoveryResult {
	rr.Message = m
	return rr
}

// valRecRun is RecRun(n, r).
func valRecRun(n uint32, r engine.RecoveryResult) engine.RecoveryRun {
	return engine.RecoveryRun{Attempt: n, Result: r}
}

// valRec is Rec[runs...].
func valRec(runs ...engine.RecoveryRun) engine.RecoveryHistory {
	return engine.RecoveryHistory{SchemaVersion: 1, JourneyID: "val-journey", Runs: runs}
}

// Status. The schema carries Status as a HealthStatus value.
const (
	valStatusH     = engine.Healthy
	valStatusU     = engine.Unhealthy
	valStatusEmpty = engine.HealthStatus("")
)

// Request shapes.

// valRequest assembles a ValidationRequest. RecoveryResult is copied so the
// request owns its pointer.
func valRequest(det engine.DetectionHistory, diag engine.DiagnosticHistory, rec engine.RecoveryHistory, rr *engine.RecoveryResult, status engine.HealthStatus) engine.ValidationRequest {
	req := engine.ValidationRequest{DetectionHistory: det, DiagnosticHistory: diag, RecoveryHistory: rec, Status: status}
	if rr != nil {
		c := *rr
		req.RecoveryResult = &c
	}
	return req
}

// valResumeEntry is the "resume entry" shape: Status "", RecoveryResult nil,
// Det[DetXidA(1)], Rec[RecRun(1, RESUME(reboot))].
func valResumeEntry(diag engine.DiagnosticHistory) engine.ValidationRequest {
	return valResumeEntryWith(valDet(valDetXidA(1)), diag, valRec(valRecRun(1, valResume("reboot"))))
}

func valResumeEntryWith(det engine.DetectionHistory, diag engine.DiagnosticHistory, rec engine.RecoveryHistory) engine.ValidationRequest {
	return valRequest(det, diag, rec, nil, valStatusEmpty)
}

// valFinalCall is the "final call" shape: Status U, RecoveryResult equal to
// Rec[last].Result, Det[DetXidA(1)] unless overridden.
func valFinalCall(diag engine.DiagnosticHistory, rr engine.RecoveryResult) engine.ValidationRequest {
	return valFinalCallWith(valDet(valDetXidA(1)), diag, valRec(valRecRun(1, rr)))
}

func valFinalCallWith(det engine.DetectionHistory, diag engine.DiagnosticHistory, rec engine.RecoveryHistory) engine.ValidationRequest {
	last := rec.Runs[len(rec.Runs)-1].Result
	return valRequest(det, diag, rec, &last, valStatusU)
}

// Expected output labels.

// valSummary is summary(det): DetectionReportSummary with Status, PassCount,
// FailCount, NoResultCount, FailedChecks holding the FAIL checks and
// NotRunChecks holding the NO_RESULT checks (with their Error), each grouped
// by TestID in input order; PASS checks appear in no list.
func valSummary(det engine.DetectionRun) *engine.DetectionReportSummary {
	s := &engine.DetectionReportSummary{Status: det.Result.Status}
	for _, tr := range det.Result.Tests {
		var failing, notRun []engine.CheckResult
		for _, c := range tr.Checks {
			switch c.Result {
			case engine.CheckPass:
				s.PassCount++
			case engine.CheckFail:
				s.FailCount++
				failing = append(failing, c)
			case engine.CheckNoResult:
				s.NoResultCount++
				notRun = append(notRun, c)
			}
		}
		if len(failing) > 0 {
			s.FailedChecks = append(s.FailedChecks, engine.TestCheckDetail{TestID: tr.TestID, Checks: failing})
		}
		if len(notRun) > 0 {
			s.NotRunChecks = append(s.NotRunChecks, engine.TestCheckDetail{TestID: tr.TestID, Checks: notRun})
		}
	}
	return s
}

// valLatestDiag is latestDiag: Diag[last].Result on a RECOVERY report (its
// attempt equals Det[last].Attempt by Validity of input), nil on a PASS.
func valLatestDiag(req engine.ValidationRequest) *engine.DiagnosticResult {
	if req.Status == valStatusH || len(req.DiagnosticHistory.Runs) == 0 {
		return nil
	}
	r := req.DiagnosticHistory.Runs[len(req.DiagnosticHistory.Runs)-1].Result
	return &r
}

// valSuites is suites(diag): the validationSuite of every failing verdict in
// diag (mapped via verdictMappings), deduplicated and sorted ascending.
func valSuites(diag engine.DiagnosticRun) []string {
	suiteOf := map[string]string{
		valVerdictNodeMaint: valSuiteMaint,
		valVerdictXidA:      valSuitePassive,
		valVerdictXidB:      valSuitePassive,
		valVerdictXidC:      valSuiteActive,
		valVerdictGPUDFault: valSuiteActive,
	}
	var out []string
	for _, v := range diag.Result.Verdicts {
		for _, f := range v.Failures {
			if s, ok := suiteOf[f]; ok && !slices.Contains(out, s) {
				out = append(out, s)
			}
		}
	}
	slices.Sort(out)
	return out
}

// valJoinWithAnd formats verdict names as an English list: 1 item -> "a";
// 2 -> "a and b"; 3+ -> "a, b, and c".
func valJoinWithAnd(items []string) string {
	switch len(items) {
	case 0:
		return ""
	case 1:
		return items[0]
	case 2:
		return items[0] + " and " + items[1]
	default:
		return strings.Join(items[:len(items)-1], ", ") + ", and " + items[len(items)-1]
	}
}

// valChecksAndTargets renders <checks and targets> from a diagnosis:
// one clause per verdict in diagnosis order,
// joined with "; ". Within each entity, 2 failures join with " and " and 3+
// use a comma list with ", and " before the last; a GPU is "GPU (<uuid>)" and
// the node is "the node".
func valChecksAndTargets(diag engine.DiagnosticResult) string {
	clauses := make([]string, 0, len(diag.Verdicts))
	for _, v := range diag.Verdicts {
		entity := "the node"
		if g := v.Target.GPU; g != nil {
			entity = fmt.Sprintf("GPU (%s)", g.UUID)
		}
		clauses = append(clauses, valJoinWithAnd(v.Failures)+" on "+entity)
	}
	return strings.Join(clauses, "; ")
}

// valMsg is msg(outcome, x, diag): the Validation Engine CustomerMessage
// template for the outcome, byte for byte, with <checks and targets> rendered from
// diag and <action_id> = x. The command itself is not inlined: the template
// points the customer at the recovery_command field. The tests use the
// generic RESUME_AFTER_ACTION template for every resumable action (including
// the maintenance fixture); a per-action template selector would change only
// this function.
func valMsg(outcome engine.RecoveryOutcome, x string, diag engine.DiagnosticResult) string {
	return valMsgWith(outcome, x, diag, "")
}

// valMsgWith is msg(outcome, x, diag, m): msg(outcome, x, diag) with the
// recovery plugin's message m as step (1) and the template's own steps
// renumbered (2) to (4). m is trimmed of surrounding whitespace; a blank m
// gives msg(outcome, x, diag) unchanged.
func valMsgWith(outcome engine.RecoveryOutcome, x string, diag engine.DiagnosticResult, m string) string {
	ct := valChecksAndTargets(diag)
	var tmpl string
	var args []any
	switch outcome {
	case engine.ResumeAfterAction:
		tmpl, args = engine.ResumeCustomerMessageTemplate, []any{ct, x}
	case engine.TerminalEscalation:
		tmpl, args = engine.TerminalCustomerMessageTemplate, []any{ct}
	default:
		return ""
	}
	if m = strings.TrimSpace(m); m != "" {
		// Renumber from the last step down, then put m in as the new step
		// (1). The step markers are replaced in the template, before the
		// placeholders are filled, so text in diag, x or m is never touched.
		const steps = "Follow these steps:"
		for _, r := range [][2]string{{" (3) ", " (4) "}, {" (2) ", " (3) "}, {steps + " (1) ", steps + " (1) %s (2) "}} {
			if strings.Count(tmpl, r[0]) != 1 {
				panic(fmt.Sprintf("valMsgWith: template %q does not hold %q exactly once", tmpl, r[0]))
			}
			tmpl = strings.Replace(tmpl, r[0], r[1], 1)
		}
		// m is the placeholder after <checks and targets>.
		args = append([]any{ct, m}, args[1:]...)
	}
	return fmt.Sprintf(tmpl, args...)
}

// valWantRetest is RETEST(suites) for diag.
func valWantRetest(diag engine.DiagnosticRun) *engine.ValidationResult {
	return &engine.ValidationResult{
		Decision:           engine.TriggerRetest,
		ValidationSuiteIDs: valSuites(diag),
	}
}

// valWantPass is PASS for req.
func valWantPass(req engine.ValidationRequest) *engine.ValidationResult {
	det := req.DetectionHistory.Runs[len(req.DetectionHistory.Runs)-1]
	return &engine.ValidationResult{
		Decision: engine.EmitReportAndExit,
		SummaryReport: &engine.SummaryReport{
			SchemaVersion:         "v1",
			ReportType:            engine.PassReport,
			JourneyStatus:         engine.JourneyClosed,
			LatestDetectionResult: valSummary(det),
		},
	}
}

// valWantRecovery is RECOVERY(guide, RESUME|TERMINAL) for req, with guide
// derived from req.RecoveryResult and Diag[last] as the label defines. The
// report is OPEN for both outcomes; only a resumable action lists suites.
func valWantRecovery(req engine.ValidationRequest) *engine.ValidationResult {
	det := req.DetectionHistory.Runs[len(req.DetectionHistory.Runs)-1]
	diagRun := req.DiagnosticHistory.Runs[len(req.DiagnosticHistory.Runs)-1]
	diag := diagRun.Result
	rr := req.RecoveryResult
	guide := &engine.RecoveryGuide{
		ActionID:        rr.ActionType,
		Targets:         slices.Clone(rr.Targets),
		RecoveryCommand: rr.Command,
		CustomerMessage: valMsgWith(rr.Outcome, rr.ActionType, diag, rr.Message),
	}
	if rr.Outcome == engine.ResumeAfterAction {
		guide.NextValidationSuiteOnReturn = valSuites(diagRun)
	}
	return &engine.ValidationResult{
		Decision: engine.EmitReportAndExit,
		SummaryReport: &engine.SummaryReport{
			SchemaVersion:          "v1",
			ReportType:             engine.RecoveryReport,
			JourneyStatus:          engine.JourneyOpen,
			LatestDetectionResult:  valSummary(det),
			LatestDiagnosticResult: valLatestDiag(req),
			RecoveryGuide:          guide,
		},
	}
}

// valRow is one table row: a request and the result it must produce. wantErr
// rows set want to nil and, optionally, the sentinel and/or error substring
// the error must match.
type valRow struct {
	name      string
	req       engine.ValidationRequest
	want      *engine.ValidationResult
	sentinel  error
	errSubstr string
}

// valClone deep-copies a JSON-tagged value through encoding/json so that
// before/after comparisons never see aliasing.
func valClone[T any](t *testing.T, v T) T {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var out T
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return out
}

func valKnownSuiteIDs(spec *engine.HealthRecoverySpec) []string {
	known := make([]string, 0, len(spec.TestSuites))
	for _, s := range spec.TestSuites {
		known = append(known, s.ID)
	}
	return known
}

func valCheckCanonicalSuites(t *testing.T, known []string, field string, ids []string) {
	t.Helper()
	if !slices.IsSorted(ids) {
		t.Errorf("%s = %v is not sorted", field, ids)
	}
	if len(slices.Compact(slices.Clone(ids))) != len(ids) {
		t.Errorf("%s = %v has duplicates", field, ids)
	}
	for _, id := range ids {
		if !slices.Contains(known, id) {
			t.Errorf("%s = %v names %q, not a testSuites id", field, ids, id)
		}
	}
}

func valCheckRecoveryReportShape(t *testing.T, known []string, req engine.ValidationRequest, r *engine.SummaryReport) {
	t.Helper()
	if r.RecoveryGuide == nil {
		t.Fatalf("RECOVERY_REPORT without RecoveryGuide")
	}
	if r.JourneyStatus != engine.JourneyOpen {
		t.Errorf("RECOVERY_REPORT with JourneyStatus %q, want OPEN", r.JourneyStatus)
	}
	resumable := req.RecoveryResult != nil && req.RecoveryResult.Outcome == engine.ResumeAfterAction
	if resumable != (len(r.RecoveryGuide.NextValidationSuiteOnReturn) > 0) {
		t.Errorf("resumable action = %t but NextValidationSuiteOnReturn %v: non-empty iff RESUME_AFTER_ACTION", resumable, r.RecoveryGuide.NextValidationSuiteOnReturn)
	}
	valCheckCanonicalSuites(t, known, "NextValidationSuiteOnReturn", r.RecoveryGuide.NextValidationSuiteOnReturn)
}

func valCheckEmitReportShape(t *testing.T, known []string, req engine.ValidationRequest, got *engine.ValidationResult) {
	t.Helper()
	if got.ValidationSuiteIDs != nil {
		t.Errorf("EMIT_REPORT_AND_EXIT with ValidationSuiteIDs %v, want nil", got.ValidationSuiteIDs)
	}
	r := got.SummaryReport
	if r == nil {
		t.Fatalf("EMIT_REPORT_AND_EXIT with nil SummaryReport")
	}
	if r.JourneyID != "" || r.Timestamp != "" {
		t.Errorf("SummaryReport stamped JourneyID %q / Timestamp %q, want both empty (orchestrator stamps them)", r.JourneyID, r.Timestamp)
	}
	switch r.ReportType {
	case engine.PassReport:
		if r.RecoveryGuide != nil || r.JourneyStatus != engine.JourneyClosed || r.LatestDiagnosticResult != nil {
			t.Errorf("PASS_REPORT shape: guide %+v, status %q, diag %+v; want nil guide, CLOSED, nil diag", r.RecoveryGuide, r.JourneyStatus, r.LatestDiagnosticResult)
		}
	case engine.RecoveryReport:
		valCheckRecoveryReportShape(t, known, req, r)
	default:
		t.Errorf("unknown ReportType %q", r.ReportType)
	}
}

// valCheckShape enforces the shape rules every result must satisfy regardless
// of the row: decision ⇒ fields, report type ⇒ guide and journey status,
// recovery outcome of req ⇒ return suites, suite lists canonical (sorted,
// unique, known to the spec), JourneyID and Timestamp empty.
func valCheckShape(t *testing.T, spec *engine.HealthRecoverySpec, req engine.ValidationRequest, got *engine.ValidationResult) {
	t.Helper()
	known := valKnownSuiteIDs(spec)
	switch got.Decision {
	case engine.TriggerRetest:
		if len(got.ValidationSuiteIDs) == 0 {
			t.Errorf("TRIGGER_RETEST with empty ValidationSuiteIDs")
		}
		if got.SummaryReport != nil {
			t.Errorf("TRIGGER_RETEST with non-nil SummaryReport %+v", got.SummaryReport)
		}
		valCheckCanonicalSuites(t, known, "ValidationSuiteIDs", got.ValidationSuiteIDs)
	case engine.EmitReportAndExit:
		valCheckEmitReportShape(t, known, req, got)
	default:
		t.Errorf("unknown Decision %q", got.Decision)
	}
}

// valWantErr asserts an error row: nil result, non-nil error, errors.Is on
// the sentinel and substring match when named.
func valWantErr(t *testing.T, got *engine.ValidationResult, err error, sentinel error, errSubstr string) {
	t.Helper()
	if err == nil {
		t.Fatalf("Validate() = %+v, want error", got)
	}
	if got != nil {
		t.Errorf("Validate() returned result %+v alongside error %v, want nil result", got, err)
	}
	if sentinel != nil && !errors.Is(err, sentinel) {
		t.Errorf("Validate() error = %v, want errors.Is(err, %v)", err, sentinel)
	}
	if errSubstr != "" && !strings.Contains(err.Error(), errSubstr) {
		t.Errorf("Validate() error = %q, want it to contain %q", err.Error(), errSubstr)
	}
}

// valRunChecked executes req against v and applies per-call invariant
// checks: non-mutation, determinism on the same and a fresh
// engine, and cancelled-context rejection. When wantErr is false it also checks
// shape, SummaryReport JSON Schema, and no-aliasing.
func valRunChecked(t *testing.T, v *engine.Validation, req engine.ValidationRequest) (*engine.ValidationResult, error) {
	t.Helper()
	spec := valSpec(t)
	before := valClone(t, req)

	got, err := v.Validate(context.Background(), req)
	if (got == nil) == (err == nil) {
		t.Fatalf("Validate() = (%+v, %v): exactly one of result and error must be nil", got, err)
	}
	if diff := cmp.Diff(before, valClone(t, req)); diff != "" {
		t.Errorf("Validate() mutated its request (-before +after):\n%s", diff)
	}
	if err == nil {
		valCheckShape(t, spec, req, got)
		if got.Decision == engine.EmitReportAndExit {
			valValidateSummaryReportSchema(t, got.SummaryReport)
		}
		// The aliasing check runs its own Validate calls on cloned requests so
		// req and got stay untouched for the reruns below and the reverse pass.
		valCheckNoAliasing(t, v, req)
	}

	// Deterministic: same engine again, then a fresh engine.
	again, errAgain := v.Validate(context.Background(), req)
	fresh, errFresh := engine.NewValidation(spec).Validate(context.Background(), req)
	for name, rerun := range map[string]struct {
		got *engine.ValidationResult
		err error
	}{"same engine": {again, errAgain}, "fresh engine": {fresh, errFresh}} {
		if (err == nil) != (rerun.err == nil) || (err != nil && err.Error() != rerun.err.Error()) {
			t.Errorf("Validate() on %s returned error %v, first call returned %v", name, rerun.err, err)
		}
		if diff := cmp.Diff(got, rerun.got); diff != "" {
			t.Errorf("Validate() on %s differs from the first call (-first +rerun):\n%s", name, diff)
		}
	}

	// Context: cancelled at entry → context.Canceled, nil result.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cgot, cerr := v.Validate(ctx, req)
	if cgot != nil || !errors.Is(cerr, context.Canceled) {
		t.Errorf("Validate(cancelled ctx) = (%+v, %v), want (nil, context.Canceled)", cgot, cerr)
	}
	return got, err
}

// valRunRow runs one row against v and asserts it matches row.want (or
// row.sentinel/errSubstr when row.want is nil).
func valRunRow(t *testing.T, v *engine.Validation, row valRow) {
	t.Helper()
	got, err := valRunChecked(t, v, row.req)
	if row.want == nil {
		valWantErr(t, got, err, row.sentinel, row.errSubstr)
		return
	}
	if err != nil {
		t.Fatalf("Validate() error = %v, want %+v", err, row.want)
	}
	if diff := cmp.Diff(row.want, got); diff != "" {
		t.Errorf("Validate() result mismatch (-want +got):\n%s", diff)
	}
}

func valMutateValues(m map[string]any) {
	if m == nil {
		return
	}
	m["alias_probe"] = true
	for _, v := range m {
		valMutateAny(v)
	}
}

func valMutateAny(v any) {
	switch x := v.(type) {
	case map[string]any:
		valMutateValues(x)
	case []any:
		if len(x) > 0 {
			x[0] = "alias_probe"
		}
	case []string:
		if len(x) > 0 {
			x[0] = "alias_probe"
		}
	}
}

func valMutateEntities(targets []engine.Entity) []engine.Entity {
	for i := range targets {
		if targets[i].GPU != nil {
			targets[i].GPU.UUID = "alias_probe"
		}
		targets[i] = valGPU1()
	}
	return append(targets, valGPU1())
}

func valMutateCheckResults(checks []engine.CheckResult) []engine.CheckResult {
	for i := range checks {
		if checks[i].Entity.GPU != nil {
			checks[i].Entity.GPU.UUID = "alias_probe"
		}
		checks[i].CheckID = "alias_probe"
		valMutateValues(checks[i].Values)
		if len(checks[i].Messages) > 0 {
			checks[i].Messages[0] = "alias_probe"
		}
		checks[i].Messages = append(checks[i].Messages, "alias_probe")
	}
	return append(checks, engine.CheckResult{CheckID: "alias_probe"})
}

func valMutateCheckDetails(details []engine.TestCheckDetail) []engine.TestCheckDetail {
	for i := range details {
		details[i].Checks = valMutateCheckResults(details[i].Checks)
		details[i].TestID = "alias_probe"
	}
	return append(details, engine.TestCheckDetail{TestID: "alias_probe"})
}

func valMutateVerdicts(verdicts []engine.DiagnosisVerdict) []engine.DiagnosisVerdict {
	for i := range verdicts {
		if verdicts[i].Target.GPU != nil {
			verdicts[i].Target.GPU.UUID = "alias_probe"
		}
		if len(verdicts[i].Failures) > 0 {
			verdicts[i].Failures[0] = "alias_probe"
		}
		verdicts[i].Failures = append(verdicts[i].Failures, "alias_probe")
		verdicts[i].Target = valGPU1()
	}
	return append(verdicts, valVerdict(valNode(), "alias_probe"))
}

func valCheckNoAliasingMutateResult(t *testing.T, v *engine.Validation, req engine.ValidationRequest) {
	t.Helper()
	req1 := valClone(t, req)
	reqBefore := valClone(t, req1)
	got1, err := v.Validate(t.Context(), req1)
	if err != nil {
		t.Errorf("Validate() on a copy of the request returned error %v, want nil", err)
		return
	}
	if len(got1.ValidationSuiteIDs) > 0 {
		got1.ValidationSuiteIDs[0] = "alias_probe"
	}
	got1.ValidationSuiteIDs = append(got1.ValidationSuiteIDs, "alias_probe")
	if r := got1.SummaryReport; r != nil {
		if r.RecoveryGuide != nil {
			if len(r.RecoveryGuide.NextValidationSuiteOnReturn) > 0 {
				r.RecoveryGuide.NextValidationSuiteOnReturn[0] = "alias_probe"
			}
			r.RecoveryGuide.NextValidationSuiteOnReturn = append(r.RecoveryGuide.NextValidationSuiteOnReturn, "alias_probe")
			r.RecoveryGuide.Targets = valMutateEntities(r.RecoveryGuide.Targets)
		}
		if r.LatestDetectionResult != nil {
			r.LatestDetectionResult.FailedChecks = valMutateCheckDetails(r.LatestDetectionResult.FailedChecks)
			r.LatestDetectionResult.NotRunChecks = valMutateCheckDetails(r.LatestDetectionResult.NotRunChecks)
		}
		if r.LatestDiagnosticResult != nil {
			r.LatestDiagnosticResult.Verdicts = valMutateVerdicts(r.LatestDiagnosticResult.Verdicts)
		}
	}
	if diff := cmp.Diff(reqBefore, valClone(t, req1)); diff != "" {
		t.Errorf("mutating the result changed the request (-before +after):\n%s", diff)
	}
}

func valCheckNoAliasingMutateRequest(t *testing.T, v *engine.Validation, req engine.ValidationRequest) {
	t.Helper()
	req2 := valClone(t, req)
	got2, err := v.Validate(t.Context(), req2)
	if err != nil {
		t.Errorf("Validate() on a second copy of the request returned error %v, want nil", err)
		return
	}
	gotBefore := valClone(t, got2)
	if n := len(req2.DetectionHistory.Runs); n > 0 {
		tests := req2.DetectionHistory.Runs[n-1].Result.Tests
		for i := range tests {
			tests[i].Checks = valMutateCheckResults(tests[i].Checks)
			tests[i].TestID = "alias_probe"
		}
		req2.DetectionHistory.Runs[n-1].Result.Tests = append(tests, engine.TestResult{TestID: "alias_probe"})
	}
	if n := len(req2.DiagnosticHistory.Runs); n > 0 {
		req2.DiagnosticHistory.Runs[n-1].Result.Verdicts = valMutateVerdicts(req2.DiagnosticHistory.Runs[n-1].Result.Verdicts)
	}
	if req2.RecoveryResult != nil {
		req2.RecoveryResult.Targets = valMutateEntities(req2.RecoveryResult.Targets)
	}
	if n := len(req2.RecoveryHistory.Runs); n > 0 {
		req2.RecoveryHistory.Runs[n-1].Result.Targets = valMutateEntities(req2.RecoveryHistory.Runs[n-1].Result.Targets)
	}
	if diff := cmp.Diff(gotBefore, valClone(t, got2)); diff != "" {
		t.Errorf("mutating the request changed the result (-before +after):\n%s", diff)
	}
}

// valCheckNoAliasing checks both directions on independent Validate calls over
// cloned copies of req: first it mutates the result's slices, pointers, and
// nested Values maps in place and checks req is unchanged; then on a fresh
// Validate call it mutates req's histories and RecoveryResult in place and checks
// the result is unchanged.
func valCheckNoAliasing(t *testing.T, v *engine.Validation, req engine.ValidationRequest) {
	t.Helper()
	valCheckNoAliasingMutateResult(t, v, req)
	valCheckNoAliasingMutateRequest(t, v, req)
}

// valCheckPurity runs fn with TMPDIR/HOME pointed at a fresh temp directory and
// fails if fn writes any files under it.
func valCheckPurity(t *testing.T, fn func()) {
	t.Helper()
	tmpDir := t.TempDir()
	t.Setenv("TMPDIR", tmpDir)
	t.Setenv("HOME", tmpDir)
	beforeEntries, err := os.ReadDir(tmpDir)
	if err != nil {
		t.Fatalf("os.ReadDir(%q): %v", tmpDir, err)
	}
	fn()
	afterEntries, err := os.ReadDir(tmpDir)
	if err != nil {
		t.Fatalf("os.ReadDir(%q) after run: %v", tmpDir, err)
	}
	if len(beforeEntries) != len(afterEntries) {
		t.Errorf("Validate() wrote files under %q: before=%d entries, after=%d entries", tmpDir, len(beforeEntries), len(afterEntries))
	}
}

// valRunTable runs every row forward and then in reverse order on one shared
// engine (statelessness check: A,B,A for free) and checks
// purity (no files written to TMPDIR/HOME).
func valRunTable(t *testing.T, rows []valRow) {
	t.Helper()
	valCheckPurity(t, func() {
		v := newValidation(t)
		for _, row := range rows {
			t.Run(row.name, func(t *testing.T) { valRunRow(t, v, row) })
		}
		for i := len(rows) - 1; i >= 0; i-- {
			row := rows[i]
			t.Run(row.name+"/reverse", func(t *testing.T) { valRunRow(t, v, row) })
		}
	})
}
