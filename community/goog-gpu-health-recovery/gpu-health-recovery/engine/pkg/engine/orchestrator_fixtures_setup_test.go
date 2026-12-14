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

// This file defines the HealthRecoverySpec YAML, fixture action and verdict
// constants, and hardware/verdict entity builders used exclusively in
// orchestrator black-box contract tests.

package engine_test

import (
	"encoding/json"
	"fmt"
	"testing"

	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/engine"
)

// Orchestrator fixture spec identifiers and commands.
const (
	orchSuitePassive             = "suite_passive"
	orchSuiteActive              = "suite_active"
	orchActionMaint              = "maint_action"
	orchActionReportHostAsFaulty = "report-host-as-faulty"
	orchActionReboot             = "reboot_action"
	orchVerdictXID               = "verdict_xid"

	orchRebootCommand             = "sudo reboot"
	orchReportHostAsFaultyCommand = "gcloud compute instances report-host-as-faulty fake-instance"
)

const (
	orchFixtureScope    = engine.ActionScopeNode
	orchFixturePlatform = "gb200"
)

// orchFixtureTestSuites is the testSuites value of the fixture spec.
const orchFixtureTestSuites = `
  - id: suite_passive
    tests: [check_xid]
  - id: suite_active
    tests: [check_stress]`

func orchFixtureSpecYAML() string { return orchSpecYAMLWithSuites(orchFixtureTestSuites) }

// orchSpecYAMLWithSuites returns the fixture spec with suites as its testSuites
// value.
func orchSpecYAMLWithSuites(suites string) string {
	return fmt.Sprintf(`apiVersion: %[1]s
kind: %[2]s
metadata:
  name: orchestrator-test-fixture
  specVersion: %[3]d
  targetPlatform:
    - gb200
    - gb300
testSuites: %[5]s
recoveryActionRegistry:
  - id: maint_action
    priority: 0
    applicableEntity: %[4]s
    plugin: maint_action-plugin
    lifecycle: TERMINAL_ESCALATION
  - id: report-host-as-faulty
    priority: 1
    applicableEntity: %[4]s
    plugin: report-host-as-faulty-plugin
    lifecycle: TERMINAL_ESCALATION
  - id: reboot_action
    priority: 2
    applicableEntity: %[4]s
    plugin: reboot_action-plugin
    lifecycle: RESUME_AFTER_ACTION
verdictMappings:
  - verdict: verdict_maint
    recoveryActions: [maint_action]
    validationSuite: suite_passive
  - verdict: verdict_xid
    recoveryActions: [reboot_action, report-host-as-faulty]
    validationSuite: suite_passive
`, engine.SpecAPIVersion, engine.SpecKind, engine.SupportedSpecVersion, orchFixtureScope, suites)
}

func orchFixtureSpec(t *testing.T) *engine.HealthRecoverySpec {
	t.Helper()
	spec, err := engine.ParseSpec([]byte(orchFixtureSpecYAML()))
	if err != nil {
		t.Fatalf("engine.ParseSpec(fixture spec) error = %v", err)
	}
	return spec
}

// Orchestrator fixture entities and results.

func orchNodeEntity() engine.Entity { return engine.Entity{Node: &engine.NodeRef{}} }

func orchGPU0Entity() engine.Entity {
	return engine.Entity{GPU: &engine.GPURef{UUID: "GPU-fixture-0"}}
}

// orchHealthyDetection returns a healthy DetectionResult with no failures.
func orchHealthyDetection() engine.DetectionResult {
	return engine.DetectionResult{Status: engine.Healthy}
}

// orchUnhealthyXIDDetection returns an unhealthy DetectionResult with verdict_xid
// on GPU 0.
func orchUnhealthyXIDDetection() engine.DetectionResult {
	return engine.DetectionResult{
		Status: engine.Unhealthy,
		Tests: []engine.TestResult{{
			TestID: "fake-checker",
			Checks: []engine.CheckResult{{
				Entity:   orchGPU0Entity(),
				CheckID:  orchVerdictXID,
				Result:   engine.CheckFail,
				Messages: []string{"xid 79 count=1"},
			}},
		}},
	}
}

// orchPassThroughDiagnosis groups failing checks from det by entity, in
// first-seen order.
func orchPassThroughDiagnosis(det engine.DetectionResult) engine.DiagnosticResult {
	var res engine.DiagnosticResult
	index := map[string]int{}
	for _, test := range det.Tests {
		for _, c := range test.Checks {
			if c.Result != engine.CheckFail {
				continue
			}
			key, err := json.Marshal(c.Entity)
			if err != nil {
				panic(err)
			}
			i, ok := index[string(key)]
			if !ok {
				i = len(res.Verdicts)
				index[string(key)] = i
				res.Verdicts = append(res.Verdicts, engine.DiagnosisVerdict{Target: c.Entity})
			}
			res.Verdicts[i].Failures = append(res.Verdicts[i].Failures, c.CheckID)
		}
	}
	return res
}

// orchPassSummary builds a PASS_REPORT summary.
func orchPassSummary(_ engine.DetectionHistory) *engine.SummaryReport {
	return &engine.SummaryReport{ReportType: engine.PassReport}
}

// orchRecoverySummary builds a RECOVERY_REPORT summary.
func orchRecoverySummary(_ *engine.DetectionResult, diag *engine.DiagnosticResult, rr *engine.RecoveryResult) *engine.SummaryReport {
	guide := &engine.RecoveryGuide{}
	if rr != nil {
		guide.ActionID = rr.ActionType
		guide.Targets = rr.Targets
		guide.RecoveryCommand = rr.Command
		guide.NextValidationSuiteOnReturn = []string{orchSuitePassive}
	}
	return &engine.SummaryReport{
		ReportType:             engine.RecoveryReport,
		LatestDiagnosticResult: diag,
		RecoveryGuide:          guide,
	}
}

// orchLadderExhaustedErr returns engine.ErrLadderExhausted wrapped with entity
// and step context.
func orchLadderExhaustedErr() error {
	return fmt.Errorf("GPU 0 check verdict_xid: steps already taken [reboot_action report-host-as-faulty]: %w", engine.ErrLadderExhausted)
}
