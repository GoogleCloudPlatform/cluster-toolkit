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

package engine

import (
	"context"
	"fmt"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestValidationWhiteboxErrors(t *testing.T) {
	detFail := DetectionHistory{Runs: []DetectionRun{{
		Attempt: 1,
		Result: DetectionResult{
			Status: Unhealthy,
			Tests: []TestResult{{
				TestID: "test-a",
				Checks: []CheckResult{{Entity: Entity{GPU: &GPURef{UUID: "GPU-1"}}, CheckID: "gpu_xid_79", Result: CheckFail}},
			}},
		},
	}}}
	step := RecoveryResult{Outcome: ResumeAfterAction, ActionType: "reboot-os", Targets: []Entity{{Node: &NodeRef{}}}, Command: "sudo reboot"}
	diag := DiagnosticHistory{Runs: []DiagnosticRun{{Attempt: 1, Result: DiagnosticResult{Verdicts: []DiagnosisVerdict{{Target: Entity{GPU: &GPURef{UUID: "GPU-1"}}, Failures: []string{"gpu_xid_79"}}}}}}}
	rec := RecoveryHistory{Runs: []RecoveryRun{{Attempt: 1, Result: step}}}

	assertValidationUnvalidatedSpec(t, detFail, diag, rec, step)

	v := NewValidation(testSpec(t))

	var nilVal *Validation
	if res, err := nilVal.Validate(context.Background(), ValidationRequest{
		DetectionHistory:  detFail,
		DiagnosticHistory: diag,
		RecoveryHistory:   rec,
		RecoveryResult:    &step,
		Status:            Unhealthy,
	}); err == nil || res != nil {
		t.Errorf("nil Validation.Validate() = (%+v, %v), want (nil, error)", res, err)
	}

	diagEmpty := DiagnosticHistory{Runs: []DiagnosticRun{{Attempt: 1, Result: DiagnosticResult{}}}}
	if res, err := v.Validate(context.Background(), ValidationRequest{
		DetectionHistory:  detFail,
		DiagnosticHistory: diagEmpty,
		RecoveryHistory:   rec,
	}); err == nil || res != nil {
		t.Errorf("resume entry with empty diagnosis = (%+v, %v), want (nil, error)", res, err)
	}

	assertValidationUnknownCheckStatuses(t, v)
}

func assertValidationUnvalidatedSpec(t *testing.T, detFail DetectionHistory, diag DiagnosticHistory, rec RecoveryHistory, step RecoveryResult) {
	t.Helper()
	// Unvalidated spec struct exercises the VerdictMapping slice fallback.
	unvalidated := NewValidation(&HealthRecoverySpec{
		VerdictMappings: []VerdictMapping{{Verdict: "gpu_xid_79", RecoveryActions: []string{"reboot-os"}, ValidationSuite: "suite-a"}},
	})
	got, err := unvalidated.Validate(context.Background(), ValidationRequest{
		DetectionHistory:  detFail,
		DiagnosticHistory: diag,
		RecoveryHistory:   rec,
		RecoveryResult:    &step,
		Status:            Unhealthy,
	})
	if err != nil || got == nil || got.SummaryReport == nil || got.SummaryReport.RecoveryGuide == nil {
		t.Fatalf("Validate() unvalidated spec = (%+v, %v), want RecoveryReport with suite-a", got, err)
	}
	if diff := cmp.Diff([]string{"suite-a"}, got.SummaryReport.RecoveryGuide.NextValidationSuiteOnReturn); diff != "" {
		t.Fatalf("Validate() unvalidated spec suites diff (-want +got):\n%s", diff)
	}
}

func assertValidationUnknownCheckStatuses(t *testing.T, v *Validation) {
	t.Helper()
	for _, badResult := range []CheckStatus{"", CheckStatus("SKIP")} {
		detUnknown := DetectionHistory{Runs: []DetectionRun{{
			Attempt: 1,
			Result: DetectionResult{
				Status: Healthy,
				Tests: []TestResult{{
					TestID: "test-a",
					Checks: []CheckResult{{Entity: Entity{Node: &NodeRef{}}, CheckID: "check-a", Result: badResult}},
				}},
			},
		}}}
		// Assumption 3: Detection sets only PASS, FAIL and NO_RESULT, so
		// Validation does not reject another value; the check is counted in
		// no bucket and listed nowhere.
		res, err := v.Validate(t.Context(), ValidationRequest{
			DetectionHistory: detUnknown,
			Status:           Healthy,
		})
		if err != nil || res == nil || res.SummaryReport == nil || res.SummaryReport.LatestDetectionResult == nil {
			t.Fatalf("Validate(check result=%q) = (%+v, %v), want a report and no error", badResult, res, err)
		}
		got := res.SummaryReport.LatestDetectionResult
		if got.PassCount != 0 || got.FailCount != 0 || got.NoResultCount != 0 || len(got.FailedChecks) != 0 || len(got.NotRunChecks) != 0 {
			t.Errorf("Validate(check result=%q).LatestDetectionResult = %+v, want the check in no count and no list", badResult, got)
		}
	}
}

func TestValidationDiagnosticAndRecoveryHelpers(t *testing.T) {
	for _, tc := range []struct {
		name    string
		diag    DiagnosticResult
		wantErr bool
	}{
		{name: "empty_verdicts", diag: DiagnosticResult{}, wantErr: true},
		{name: "empty_failure_string", diag: DiagnosticResult{Verdicts: []DiagnosisVerdict{{Target: Entity{Node: &NodeRef{}}, Failures: []string{""}}}}, wantErr: true},
		{name: "empty_entity", diag: DiagnosticResult{Verdicts: []DiagnosisVerdict{{Target: Entity{}, Failures: []string{"xid"}}}}, wantErr: true},
		{name: "both_node_and_gpu", diag: DiagnosticResult{Verdicts: []DiagnosisVerdict{{Target: Entity{Node: &NodeRef{}, GPU: &GPURef{UUID: "u"}}, Failures: []string{"xid"}}}}, wantErr: true},
		{name: "empty_gpu_uuid", diag: DiagnosticResult{Verdicts: []DiagnosisVerdict{{Target: Entity{GPU: &GPURef{}}, Failures: []string{"xid"}}}}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateDiagnosticResult(tc.diag); (err != nil) != tc.wantErr {
				t.Errorf("validateDiagnosticResult(%+v) err = %v, wantErr %t", tc.diag, err, tc.wantErr)
			}
		})
	}

	if _, err := formatCustomerMessage("BAD", "reboot", DiagnosticResult{Verdicts: []DiagnosisVerdict{{Target: Entity{Node: &NodeRef{}}, Failures: []string{"xid"}}}}, ""); err == nil {
		t.Errorf("formatCustomerMessage(BAD) = nil error, want error")
	}
	if _, err := formatChecksAndTargets([]DiagnosisVerdict{{Target: Entity{}, Failures: []string{"xid"}}}); err == nil {
		t.Errorf("formatChecksAndTargets(empty target) = nil error, want error")
	}
	if got := joinWithAnd(nil); got != "" {
		t.Errorf("joinWithAnd(nil) = %q, want empty", got)
	}

	gpu1 := Entity{GPU: &GPURef{UUID: "GPU-1"}}

	// Verify nested slice/map cloning isolates mutations.
	orig := CheckResult{
		Entity:   gpu1,
		CheckID:  "c",
		Result:   CheckFail,
		Values:   map[string]any{"nested": map[string]any{"k": "v"}, "arr": []any{map[string]any{"x": 1}}, "strs": []string{"a"}},
		Messages: []string{"m"},
	}
	cloned := cloneCheckResult(orig)
	cloned.Values["nested"].(map[string]any)["k"] = "mutated"
	cloned.Values["arr"].([]any)[0].(map[string]any)["x"] = 2
	cloned.Values["strs"].([]string)[0] = "b"
	if orig.Values["nested"].(map[string]any)["k"] != "v" || orig.Values["arr"].([]any)[0].(map[string]any)["x"] != 1 || orig.Values["strs"].([]string)[0] != "a" {
		t.Errorf("cloneCheckResult aliased nested values: orig=%+v", orig.Values)
	}
	if got := cloneAny(([]any)(nil)); got != nil {
		t.Errorf("cloneAny(nil []any) = %#v, want nil", got)
	}
	if got := cloneDiagnosticResult(DiagnosticResult{}); got.Verdicts != nil {
		t.Errorf("cloneDiagnosticResult(empty).Verdicts = %#v, want nil", got.Verdicts)
	}
}

// The plugin's message reaches the customer as step (1) of CustomerMessage,
// with the template's steps renumbered after it. Without a message,
// CustomerMessage is the template as before.
func TestValidationRecoveryMessage(t *testing.T) {
	v := NewValidation(&HealthRecoverySpec{
		VerdictMappings: []VerdictMapping{{Verdict: "gpu_xid_79", RecoveryActions: []string{"reboot-os"}, ValidationSuite: "suite-a"}},
	})
	gpu := Entity{GPU: &GPURef{UUID: "GPU-1"}}
	node := Entity{Node: &NodeRef{}}
	det := DetectionHistory{Runs: []DetectionRun{{
		Attempt: 1,
		Result: DetectionResult{
			Status: Unhealthy,
			Tests: []TestResult{{
				TestID: "test-a",
				Checks: []CheckResult{{Entity: gpu, CheckID: "gpu_xid_79", Result: CheckFail}},
			}},
		},
	}}}
	diagResult := DiagnosticResult{Verdicts: []DiagnosisVerdict{{Target: gpu, Failures: []string{"gpu_xid_79"}}}}
	diag := DiagnosticHistory{Runs: []DiagnosticRun{{Attempt: 1, Result: diagResult}}}

	const checks = "gpu_xid_79 on GPU (GPU-1)"
	// reportHostAsFaultyMessage is the wording the report-host-as-faulty plugin
	// returns with its command. Validation treats it as opaque text, whatever
	// the outcome.
	const reportHostAsFaultyMessage = "The diagnostic log archive is saved on this node's local disk (path: /var/log/gpu-health-recovery/journey_logs/550e8400-e29b-41d4-a716-446655440000.tar.gz). Copy it to persistent storage before the host is repaired or replaced, and share it with Google Support for Root Cause Analysis (RCA)."

	for _, tc := range []struct {
		name       string
		outcome    RecoveryOutcome
		message    string
		wantSuites []string
		wantMsg    string
	}{
		{
			name:       "resume_with_message",
			outcome:    ResumeAfterAction,
			message:    reportHostAsFaultyMessage,
			wantSuites: []string{"suite-a"},
			wantMsg:    "Detected " + checks + ". Follow these steps: (1) " + reportHostAsFaultyMessage + " (2) Drain the node and stop running GPU workloads. (3) Run the command listed in 'recovery_command' field. (4) After the command completes and the instance is back up, run 'sudo gpu-health-recovery run' again with the same flags as this run, adding or updating --resume-after-recovery=reboot-os, to re-validate GPU health.",
		},
		{
			name:       "resume_without_message",
			outcome:    ResumeAfterAction,
			wantSuites: []string{"suite-a"},
			wantMsg:    fmt.Sprintf(ResumeCustomerMessageTemplate, checks, "reboot-os"),
		},
		{
			name:       "resume_blank_message",
			outcome:    ResumeAfterAction,
			message:    " \n",
			wantSuites: []string{"suite-a"},
			wantMsg:    fmt.Sprintf(ResumeCustomerMessageTemplate, checks, "reboot-os"),
		},
		{
			// Surrounding whitespace is trimmed.
			name:    "terminal_with_message",
			outcome: TerminalEscalation,
			message: "  " + reportHostAsFaultyMessage + "\n",
			wantMsg: "Unrecoverable fault detected (" + checks + "). Follow these steps: (1) " + reportHostAsFaultyMessage + " (2) Drain the node and move workloads off this instance. (3) Run the command listed in 'recovery_command' field. (4) After the issue is resolved, run 'sudo gpu-health-recovery run' again with the same flags as this run, without --resume-after-recovery.",
		},
		{
			// A synthetic message: a % in the plugin's text is not taken as
			// a format verb.
			name:    "terminal_message_with_percent",
			outcome: TerminalEscalation,
			message: "Keep 100% of the logs.",
			wantMsg: "Unrecoverable fault detected (" + checks + "). Follow these steps: (1) Keep 100% of the logs. (2) Drain the node and move workloads off this instance. (3) Run the command listed in 'recovery_command' field. (4) After the issue is resolved, run 'sudo gpu-health-recovery run' again with the same flags as this run, without --resume-after-recovery.",
		},
		{
			name:    "terminal_without_message",
			outcome: TerminalEscalation,
			wantMsg: fmt.Sprintf(TerminalCustomerMessageTemplate, checks),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			step := RecoveryResult{Outcome: tc.outcome, ActionType: "reboot-os", Targets: []Entity{node}, Command: "sudo reboot", Message: tc.message}
			got, err := v.Validate(t.Context(), ValidationRequest{
				DetectionHistory:  det,
				DiagnosticHistory: diag,
				RecoveryHistory:   RecoveryHistory{Runs: []RecoveryRun{{Attempt: 1, Result: step}}},
				RecoveryResult:    &step,
				Status:            Unhealthy,
			})
			if err != nil {
				t.Fatalf("Validate() unexpected error: %v", err)
			}
			if got.SummaryReport == nil {
				t.Fatalf("Validate().SummaryReport = nil, want a recovery report")
			}
			want := &RecoveryGuide{
				ActionID:                    "reboot-os",
				Targets:                     []Entity{node},
				RecoveryCommand:             "sudo reboot",
				NextValidationSuiteOnReturn: tc.wantSuites,
				CustomerMessage:             tc.wantMsg,
			}
			if diff := cmp.Diff(want, got.SummaryReport.RecoveryGuide); diff != "" {
				t.Errorf("Validate().SummaryReport.RecoveryGuide mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
