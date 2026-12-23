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

// Black-box contract tests for the Validation engine. One Test function per
// scenario table, one subtest per row; cross-cutting invariants run on every
// row through valRunRow (see validation_fixtures_setup_test.go).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/engine"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
)

// 2.1 Decision follows Status (Decision 1–3).
func TestValidate_DecisionFollowsStatus(t *testing.T) {
	healthyNew := valRequest(valDet(valDetHealthy(1)), valDiag(), valRec(), nil, valStatusH)
	healthyAfterRetest := valRequest(valDet(valDetXidA(1), valDetHealthy(2)), valDiag(valDiagXidA(1)), valRec(valRecRun(1, valResume("reboot"))), nil, valStatusH)
	resume := valResumeEntry(valDiag(valDiagXidA(1)))
	unhealthyResumable := valFinalCall(valDiag(valDiagXidA(1)), valResume("reboot"))
	unhealthyTerminal := valFinalCall(valDiag(valDiagXidA(1)), valTerminal("escalate"))

	wantResumable := valWantRecovery(unhealthyResumable)
	if diff := cmp.Diff(&engine.RecoveryGuide{
		ActionID: "reboot", Targets: []engine.Entity{valNode()}, RecoveryCommand: "cmd-reboot",
		NextValidationSuiteOnReturn: []string{valSuitePassive},
		CustomerMessage:             valMsg(engine.ResumeAfterAction, "reboot", valDiagXidA(1).Result),
	}, wantResumable.SummaryReport.RecoveryGuide); diff != "" {
		t.Fatalf("fixture guide for the resumable row (-want +got):\n%s", diff)
	}
	wantTerminal := valWantRecovery(unhealthyTerminal)
	if diff := cmp.Diff(&engine.RecoveryGuide{
		ActionID: "escalate", Targets: []engine.Entity{valNode()}, RecoveryCommand: "cmd-escalate",
		CustomerMessage: valMsg(engine.TerminalEscalation, "escalate", valDiagXidA(1).Result),
	}, wantTerminal.SummaryReport.RecoveryGuide); diff != "" {
		t.Fatalf("fixture guide for the terminal row (-want +got):\n%s", diff)
	}

	valRunTable(t, []valRow{
		{name: "healthy_final_call_new_run", req: healthyNew, want: valWantPass(healthyNew)},
		// LatestDetectionResult from attempt 2; LatestDiagnosticResult nil, as
		// on every PASS.
		{name: "healthy_final_call_after_retest", req: healthyAfterRetest, want: valWantPass(healthyAfterRetest)},
		{name: "resume_entry_after_resumable_recovery", req: resume, want: valWantRetest(valDiagXidA(1))},
		{name: "unhealthy_final_call_resumable_action", req: unhealthyResumable, want: wantResumable},
		{name: "unhealthy_final_call_terminal_action", req: unhealthyTerminal, want: wantTerminal},
	})
}

// 2.2 Suite selection reads the latest Diagnostic run, dedupes and sorts (Suite selection 1).
func TestValidate_SuiteSelection(t *testing.T) {
	mixed := valResumeEntryWith(valDet(valDetMixed(1)), valDiag(valDiagMixed(1)), valRec(valRecRun(1, valResume("reboot"))))
	nodeMaint := valResumeEntryWith(valDet(valDetMaint(1)), valDiag(valDiagMaint(1)), valRec(valRecRun(1, valResume("reboot"))))
	// Two full attempts, so the histories stay attempt-consistent (Assumption 1).
	latestWins := valResumeEntryWith(
		valDet(valDetMixed(1), valDetXidA(2)),
		valDiag(valDiagMixed(1), valDiagXidA(2)),
		valRec(valRecRun(1, valResume("reboot")), valRecRun(2, valResume("reboot"))))
	// Same diagnosis verdicts, different action: the suite list depends on
	// Diag[last] only.
	independentReboot := valFinalCallWith(valDet(valDetMixed(1)), valDiag(valDiagMixed(1)), valRec(valRecRun(1, valResume("reboot"))))
	independentReset := valFinalCallWith(valDet(valDetMixed(1)), valDiag(valDiagMixed(1)), valRec(valRecRun(1, valResume("reset"))))
	namesDiffer := valResumeEntryWith(valDet(valDetXidD(1)), valDiag(valDiagXidD(1)), valRec(valRecRun(1, valResume("reboot"))))
	noDetFallback := valResumeEntryWith(valDet(valDetMulti(1)), valDiag(valDiagXidA(1)), valRec(valRecRun(1, valResume("reboot"))))

	all := []string{valSuiteActive, valSuiteMaint, valSuitePassive}
	wantMixed := valWantRetest(valDiagMixed(1))
	if got := wantMixed.ValidationSuiteIDs; !cmp.Equal(all, got) {
		t.Fatalf("fixture ValidationSuiteIDs = %v, want %v", got, all)
	}

	valRunTable(t, []valRow{
		// Sorted; xid_a and xid_b both map to suite_passive once.
		{name: "several_verdicts_several_suites_duplicates_collapse", req: mixed, want: wantMixed},
		// suite_maint is the only suite; an implementation defaulting to
		// suite_passive fails.
		{name: "node_only_failure_selects_suite_maint", req: nodeMaint, want: valWantRetest(valDiagMaint(1))},
		// Older runs are ignored; an implementation merging runs would also
		// return suite_active and suite_maint.
		{name: "latest_diagnostic_run_wins", req: latestWins, want: valWantRetest(valDiagXidA(2))},
		{name: "selection_is_independent_of_the_recovery_action/reboot", req: independentReboot, want: valWantRecovery(independentReboot)},
		{name: "selection_is_independent_of_the_recovery_action/reset", req: independentReset, want: valWantRecovery(independentReset)},
		// DiagXidD carries verdict gpu_d_fault, whose suite is suite_active;
		// reading check xid_d from DetXidD errors in verdictMappings or returns
		// the check's suite suite_passive.
		{name: "check_and_verdict_names_differ", req: namesDiffer, want: valWantRetest(valDiagXidD(1))},
		// DetMulti also fails node_maint and has em_probe NO_RESULT; falling
		// back to DetectionHistory adds suite_maint or errors on em_probe.
		{name: "no_fallback_to_detection_history", req: noDetFallback, want: valWantRetest(valDiagXidA(1))},
	})
}

// 2.3: after an unhealthy run in this pass, an unmapped verdict is a spec
// defect, not a spec change, so its error is not ErrVerdictNotInSpec.
func TestValidate_UnmappedVerdictAfterActionIsNotNamed(t *testing.T) {
	req := valFinalCallWith(valDet(valDetNotInSpec(1)), valDiag(valDiagNotInSpec(1)), valRec(valRecRun(1, valResume("reboot"))))
	got, err := engine.NewValidation(valSpec(t)).Validate(context.Background(), req)
	if err == nil {
		t.Fatalf("Validate() = %+v, want error", got)
	}
	if errors.Is(err, engine.ErrVerdictNotInSpec) {
		t.Errorf("Validate() error = %v, want an error other than %v", err, engine.ErrVerdictNotInSpec)
	}
}

// 2.3 Unmapped verdicts and suite selection errors (Suite selection 2).
func TestValidate_UnmappedChecks(t *testing.T) {
	terminalUnmapped := valFinalCallWith(valDet(valDetNotInSpec(1)), valDiag(valDiagNotInSpec(1)), valRec(valRecRun(1, valTerminal("escalate"))))
	valRunTable(t, []valRow{
		// An unmapped verdict fails closed even when other verdicts are mapped.
		{
			name:      "verdict_not_in_spec_resume_entry",
			req:       valResumeEntryWith(valDet(valDetNotInSpec(1)), valDiag(valDiagNotInSpec(1)), valRec(valRecRun(1, valResume("reboot")))),
			want:      nil,
			sentinel:  engine.ErrVerdictNotInSpec,
			errSubstr: valCheckNotInSpec,
		},
		{
			name:      "verdict_not_in_spec_resume_after_action",
			req:       valFinalCallWith(valDet(valDetNotInSpec(1)), valDiag(valDiagNotInSpec(1)), valRec(valRecRun(1, valResume("reboot")))),
			want:      nil,
			errSubstr: valCheckNotInSpec,
		},
		// em_probe has no verdictMappings entry; the mapped xid_a does not
		// rescue it.
		{
			name:      "verdict_without_a_mapping",
			req:       valResumeEntryWith(valDet(valDetProbe(1)), valDiag(valDiagProbe(1)), valRec(valRecRun(1, valResume("reboot")))),
			want:      nil,
			sentinel:  engine.ErrVerdictNotInSpec,
			errSubstr: valCheckEMProbe,
		},
		// Empty diagnosis returns an error and does not fall back to
		// DetectionHistory (even though DetXidA has failing checks).
		{
			name: "nothing_to_retest_empty_diagnosis",
			req:  valResumeEntry(valDiag(valDiagEmpty(1))),
			want: nil,
		},
		// Terminal escalation does not select return suites, so unmapped verdicts
		// do not block the report.
		{
			name: "unmapped_verdict_ignored_on_terminal_escalation",
			req:  terminalUnmapped,
			want: valWantRecovery(terminalUnmapped),
		},
	})
}

// Invalid input is rejected: every row below is a request that is
// inconsistent with itself; Validation
// fails closed with a nil result and an error rather than trusting the
// orchestrator. Each request is otherwise valid so only the named rule can
// fire.
func TestValidate_InvalidInput(t *testing.T) {
	reboot := valResume("reboot")
	// final is the valid final call every "then:" row in 2.4 starts from.
	final := func(mutate func(req *engine.ValidationRequest)) engine.ValidationRequest {
		req := valFinalCall(valDiag(valDiagXidA(1)), reboot)
		mutate(&req)
		return req
	}
	valRunTable(t, []valRow{
		{name: "no_detection_runs/healthy", req: valRequest(valDet(), valDiag(), valRec(), nil, valStatusH)},
		{name: "no_detection_runs/resume_entry", req: valResumeEntryWith(valDet(), valDiag(valDiagXidA(1)), valRec(valRecRun(1, reboot)))},
		// Each is valid but for the Status: a healthy request (no RecoveryResult,
		// no Diagnostic or Recovery run) over an UNHEALTHY latest run, and a
		// terminal final call (which needs no return suites) over a HEALTHY one.
		{name: "status_contradicts_latest_detection_h_over_u", req: valRequest(valDet(valDetXidA(1)), valDiag(), valRec(), nil, valStatusH)},
		{name: "status_contradicts_latest_detection_u_over_h", req: valFinalCallWith(valDet(valDetHealthy(1)), valDiag(valDiagXidA(1)), valRec(valRecRun(1, valTerminal("escalate"))))},
		{name: "unhealthy_without_recovery_result", req: final(func(r *engine.ValidationRequest) { r.RecoveryResult = nil })},
		// Resume entry (Status "") must have nil RecoveryResult.
		{name: "resume_entry_with_recovery_result", req: valRequest(valDet(valDetXidA(1)), valDiag(valDiagXidA(1)), valRec(valRecRun(1, reboot)), &reboot, valStatusEmpty)},
		// Resume entry with no Diagnostic run: cannot select retest suites.
		{name: "resume_entry_without_diagnostic_run", req: valResumeEntry(valDiag())},
		// UNHEALTHY final call with no Diagnostic run (Validity of input).
		{name: "unhealthy_without_diagnostic_run", req: final(func(r *engine.ValidationRequest) { r.DiagnosticHistory = valDiag() })},
		// Latest diagnosis has no verdict, or a verdict with no failures.
		{name: "unhealthy_with_empty_diagnosis", req: final(func(r *engine.ValidationRequest) { r.DiagnosticHistory = valDiag(valDiagEmpty(1)) })},
		{name: "verdict_with_no_failures/unhealthy", req: final(func(r *engine.ValidationRequest) { r.DiagnosticHistory = valDiag(valDiagEmptyFailures(1)) })},
		{name: "verdict_with_no_failures/resume_entry", req: valResumeEntry(valDiag(valDiagEmptyFailures(1)))},
		{name: "unknown_status_value", req: final(func(r *engine.ValidationRequest) { r.Status = engine.HealthStatus("DEGRADED") })},
		{name: "unknown_recovery_result_outcome", req: func() engine.ValidationRequest {
			retry := reboot
			retry.Outcome = engine.RecoveryOutcome("RETRY")
			return valFinalCall(valDiag(valDiagXidA(1)), retry)
		}()},
	})
	t.Run("nil_spec", func(t *testing.T) {
		got, err := engine.NewValidation(nil).Validate(context.Background(), valFinalCall(valDiag(valDiagXidA(1)), valResume("reboot")))
		valWantErr(t, got, err, nil, "")
	})
	t.Run("cancelled_context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		got, err := newValidation(t).Validate(ctx, valFinalCall(valDiag(valDiagXidA(1)), valResume("reboot")))
		valWantErr(t, got, err, context.Canceled, "")
	})
}

var valGuideOnlyOpt = cmpopts.IgnoreFields(engine.RecoveryGuide{}, "NextValidationSuiteOnReturn", "CustomerMessage")

func valRequireReport(t *testing.T, v *engine.Validation, req engine.ValidationRequest) *engine.SummaryReport {
	t.Helper()
	got, err := valRunChecked(t, v, req)
	if err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
	if got.SummaryReport == nil {
		t.Fatalf("Validate() = %+v, want a SummaryReport", got)
	}
	return got.SummaryReport
}

func valRequireSummaryCounts(t *testing.T, label string, s *engine.DetectionReportSummary, status engine.HealthStatus, pass, fail, nr, failedLen, notRunLen int) {
	t.Helper()
	if s.Status != status || s.PassCount != pass || s.FailCount != fail || s.NoResultCount != nr || len(s.FailedChecks) != failedLen || len(s.NotRunChecks) != notRunLen {
		t.Fatalf("fixture %s = %+v", label, s)
	}
}

func valTestPassReport(t *testing.T, v *engine.Validation) {
	t.Helper()
	r := valRequireReport(t, v, valRequest(valDet(valDetHealthy(1)), valDiag(), valRec(), nil, valStatusH))
	if r.ReportType != engine.PassReport || r.JourneyStatus != engine.JourneyClosed || r.RecoveryGuide != nil ||
		r.LatestDetectionResult == nil || r.LatestDetectionResult.Status != engine.Healthy ||
		r.LatestDiagnosticResult != nil || r.JourneyID != "" || r.Timestamp != "" {
		t.Errorf("pass report = %+v; want PASS_REPORT, CLOSED, nil guide, HEALTHY detection, nil diagnostic, empty JourneyID/Timestamp", r)
	}
}

func valTestResumableRecoveryReport(t *testing.T, v *engine.Validation) {
	t.Helper()
	req := valFinalCall(valDiag(valDiagXidA(1)), valResume("reboot"))
	r := valRequireReport(t, v, req)
	if r.ReportType != engine.RecoveryReport || r.JourneyStatus != engine.JourneyOpen {
		t.Errorf("report type/status = %q/%q, want RECOVERY_REPORT/OPEN", r.ReportType, r.JourneyStatus)
	}
	want := &engine.RecoveryGuide{ActionID: "reboot", Targets: []engine.Entity{valNode()}, RecoveryCommand: "cmd-reboot"}
	if diff := cmp.Diff(want, r.RecoveryGuide, valGuideOnlyOpt); diff != "" {
		t.Errorf("RecoveryGuide not byte-equal to RecoveryResult (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]string{valSuitePassive}, r.RecoveryGuide.NextValidationSuiteOnReturn); diff != "" {
		t.Errorf("NextValidationSuiteOnReturn (-want +got):\n%s", diff)
	}
	wantMsg := valMsg(engine.ResumeAfterAction, "reboot", valDiagXidA(1).Result)
	if diff := cmp.Diff(wantMsg, r.RecoveryGuide.CustomerMessage); diff != "" {
		t.Errorf("CustomerMessage (-want +got):\n%s", diff)
	}
}

func valTestNodeScopedMaintenanceReport(t *testing.T, v *engine.Validation) {
	t.Helper()
	req := valFinalCallWith(valDet(valDetMaint(1)), valDiag(valDiagMaint(1)), valRec(valRecRun(1, valTerminal("maintenance"))))
	r := valRequireReport(t, v, req)
	if r.ReportType != engine.RecoveryReport || r.JourneyStatus != engine.JourneyOpen {
		t.Errorf("report type/status = %q/%q, want RECOVERY_REPORT/OPEN (the journey stays open after a terminal escalation)", r.ReportType, r.JourneyStatus)
	}
	if diff := cmp.Diff(valSummary(valDetMaint(1)), r.LatestDetectionResult); diff != "" {
		t.Errorf("LatestDetectionResult (-want +got):\n%s", diff)
	}
	wantDiag := valDiagMaint(1).Result
	if diff := cmp.Diff(&wantDiag, r.LatestDiagnosticResult); diff != "" {
		t.Errorf("LatestDiagnosticResult (-want +got):\n%s", diff)
	}
	want := &engine.RecoveryGuide{ActionID: "maintenance", Targets: []engine.Entity{valNode()}, RecoveryCommand: "cmd-maintenance"}
	if diff := cmp.Diff(want, r.RecoveryGuide, valGuideOnlyOpt); diff != "" {
		t.Errorf("RecoveryGuide (-want +got):\n%s", diff)
	}
	if len(r.RecoveryGuide.NextValidationSuiteOnReturn) != 0 {
		t.Errorf("NextValidationSuiteOnReturn = %v, want empty on TERMINAL_ESCALATION", r.RecoveryGuide.NextValidationSuiteOnReturn)
	}
	// <checks and targets> renders as "node_maint on the node" with no
	// GPU or uuid, using the terminal template.
	wantMsg := valMsg(engine.TerminalEscalation, "maintenance", wantDiag)
	if diff := cmp.Diff(wantMsg, r.RecoveryGuide.CustomerMessage); diff != "" {
		t.Errorf("CustomerMessage (-want +got):\n%s", diff)
	}
	if !strings.Contains(wantMsg, "node_maint on the node") || strings.Contains(wantMsg, "GPU") || strings.Contains(wantMsg, "--resume-after-recovery=") {
		t.Fatalf("fixture msg() for the node verdict renders %q", wantMsg)
	}
}

func valTestTerminalRecoveryReport(t *testing.T, v *engine.Validation) {
	t.Helper()
	r := valRequireReport(t, v, valFinalCall(valDiag(valDiagXidA(1)), valTerminal("escalate")))
	if r.JourneyStatus != engine.JourneyOpen {
		t.Errorf("JourneyStatus = %q, want OPEN (the journey stays open after a terminal escalation)", r.JourneyStatus)
	}
	if len(r.RecoveryGuide.NextValidationSuiteOnReturn) != 0 {
		t.Errorf("NextValidationSuiteOnReturn = %v, want empty", r.RecoveryGuide.NextValidationSuiteOnReturn)
	}
	msg := r.RecoveryGuide.CustomerMessage
	wantMsg := valMsg(engine.TerminalEscalation, "escalate", valDiagXidA(1).Result)
	if diff := cmp.Diff(wantMsg, msg); diff != "" {
		t.Errorf("CustomerMessage (-want +got):\n%s", diff)
	}
	if strings.Contains(msg, "--resume-after-recovery=") {
		t.Errorf("CustomerMessage %q must not contain --resume-after-recovery=", msg)
	}
}

func valTestLatestAttemptOnly(t *testing.T, v *engine.Validation) {
	t.Helper()
	// Attempt 1 and attempt 2 differ in content, so an implementation
	// reading Runs[0] returns summary(DetXidA(1)), DiagXidA(1).Result,
	// "reboot" and the RESUME template, and fails on every field.
	req := valFinalCallWith(
		valDet(valDetXidA(1), valDetMulti(2)),
		valDiag(valDiagXidA(1), valDiagMixed(2)),
		valRec(valRecRun(1, valResume("reboot")), valRecRun(2, valTerminal("escalate"))))
	r := valRequireReport(t, v, req)
	if diff := cmp.Diff(valSummary(valDetMulti(2)), r.LatestDetectionResult); diff != "" {
		t.Errorf("LatestDetectionResult (-want +got):\n%s", diff)
	}
	wantDiag := valDiagMixed(2).Result
	if diff := cmp.Diff(&wantDiag, r.LatestDiagnosticResult); diff != "" {
		t.Errorf("LatestDiagnosticResult (-want +got):\n%s", diff)
	}
	if r.RecoveryGuide.ActionID != "escalate" || r.RecoveryGuide.RecoveryCommand != "cmd-escalate" {
		t.Errorf("RecoveryGuide = %+v, want escalate / cmd-escalate", r.RecoveryGuide)
	}
	if diff := cmp.Diff(valMsg(engine.TerminalEscalation, "escalate", wantDiag), r.RecoveryGuide.CustomerMessage); diff != "" {
		t.Errorf("CustomerMessage (-want +got):\n%s", diff)
	}
}

func valTestResumeInstructionNamesAction(t *testing.T, v *engine.Validation) {
	t.Helper()
	r := valRequireReport(t, v, valFinalCall(valDiag(valDiagXidA(1)), valResume("reset")))
	if r.RecoveryGuide.ActionID != "reset" || r.RecoveryGuide.RecoveryCommand != "cmd-reset" {
		t.Errorf("RecoveryGuide = %+v, want reset / cmd-reset", r.RecoveryGuide)
	}
	msg := r.RecoveryGuide.CustomerMessage
	if diff := cmp.Diff(valMsg(engine.ResumeAfterAction, "reset", valDiagXidA(1).Result), msg); diff != "" {
		t.Errorf("CustomerMessage (-want +got):\n%s", diff)
	}
	// The template is filled from RecoveryResult, not hard-coded per action.
	if !strings.Contains(msg, "--resume-after-recovery=reset") || strings.Contains(msg, "reboot") {
		t.Errorf("CustomerMessage %q must name reset and not reboot", msg)
	}
}

func valTestChecksAndTargetsRendering(t *testing.T, v *engine.Validation) {
	t.Helper()
	r := valRequireReport(t, v, valFinalCallWith(valDet(valDetMixed(1)), valDiag(valDiagMixed(1)), valRec(valRecRun(1, valResume("reboot")))))
	want := valMsg(engine.ResumeAfterAction, "reboot", valDiagMixed(1).Result)
	if diff := cmp.Diff(want, r.RecoveryGuide.CustomerMessage); diff != "" {
		t.Errorf("CustomerMessage (-want +got):\n%s", diff)
	}
	// Pin the expected CustomerMessage rendering, in verdict order, with no
	// fabricated index and no empty parentheses.
	const rendered = "node_maint on the node; xid_a and xid_c on GPU (GPU-0008-0000-0000-0000); xid_b on GPU (GPU-0009-0000-0000-0000)"
	if !strings.Contains(want, rendered) {
		t.Fatalf("fixture msg() renders %q, want it to contain %q", want, rendered)
	}
	if strings.Contains(r.RecoveryGuide.CustomerMessage, "GPU 0") || strings.Contains(r.RecoveryGuide.CustomerMessage, "()") {
		t.Errorf("CustomerMessage %q must not fabricate GPU 0 or emit empty parentheses", r.RecoveryGuide.CustomerMessage)
	}
	// TERMINAL variant: one clause per verdict; two GPUs with the same
	// check are not merged.
	rt := valRequireReport(t, v, valFinalCall(valDiag(valDiagXidA(1)), valTerminal("escalate")))
	if !strings.Contains(rt.RecoveryGuide.CustomerMessage, "xid_a on GPU (GPU-0008-0000-0000-0000); xid_a on GPU (GPU-0009-0000-0000-0000)") {
		t.Errorf("TERMINAL CustomerMessage %q does not render one clause per verdict", rt.RecoveryGuide.CustomerMessage)
	}
	// Three or more failures on one entity use a comma list with
	// ", and " before the last.
	diagThree := engine.DiagnosticRun{Attempt: 1, Result: engine.DiagnosticResult{Verdicts: []engine.DiagnosisVerdict{
		{Target: valGPU0(), Failures: []string{valVerdictXidA, valVerdictXidB, valVerdictXidC}},
	}}}
	r3 := valRequireReport(t, v, valFinalCall(valDiag(diagThree), valResume("reboot")))
	if !strings.Contains(r3.RecoveryGuide.CustomerMessage, "xid_a, xid_b, and xid_c on GPU (GPU-0008-0000-0000-0000)") {
		t.Errorf("CustomerMessage %q does not format 3+ failures with an Oxford comma", r3.RecoveryGuide.CustomerMessage)
	}
}

func valTestPluginMessageIsStep1(t *testing.T, v *engine.Validation) {
	t.Helper()
	const checks = "xid_a on GPU (GPU-0008-0000-0000-0000); xid_a on GPU (GPU-0009-0000-0000-0000)"
	for _, tc := range []struct {
		name string
		rr   engine.RecoveryResult
		// want is the whole message, spelled out so the row does not
		// depend on the msg() fixture alone.
		want string
	}{
		{
			name: "terminal",
			rr:   valWithMessage(valTerminal("escalate"), valPluginMessage),
			want: "Unrecoverable fault detected (" + checks + "). Follow these steps: (1) " + valPluginMessage + " (2) Drain the node and move workloads off this instance. (3) Run the command listed in 'recovery_command' field. (4) After the issue is resolved, run 'sudo gpu-health-recovery run' again with the same flags as this run, without --resume-after-recovery.",
		},
		{
			name: "resume",
			rr:   valWithMessage(valResume("reboot"), valPluginMessage),
			want: "Detected " + checks + ". Follow these steps: (1) " + valPluginMessage + " (2) Drain the node and stop running GPU workloads. (3) Run the command listed in 'recovery_command' field. (4) After the command completes and the instance is back up, run 'sudo gpu-health-recovery run' again with the same flags as this run, adding or updating --resume-after-recovery=reboot, to re-validate GPU health.",
		},
		{
			// Surrounding whitespace is trimmed; the rest is as is.
			name: "surrounding_whitespace_trimmed",
			rr:   valWithMessage(valTerminal("escalate"), "  "+valPluginMessage+"\n"),
			want: "Unrecoverable fault detected (" + checks + "). Follow these steps: (1) " + valPluginMessage + " (2) Drain the node and move workloads off this instance. (3) Run the command listed in 'recovery_command' field. (4) After the issue is resolved, run 'sudo gpu-health-recovery run' again with the same flags as this run, without --resume-after-recovery.",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := valRequireReport(t, v, valFinalCall(valDiag(valDiagXidA(1)), tc.rr))
			if diff := cmp.Diff(tc.want, r.RecoveryGuide.CustomerMessage); diff != "" {
				t.Errorf("CustomerMessage (-want +got):\n%s", diff)
			}
			if fixture := valMsgWith(tc.rr.Outcome, tc.rr.ActionType, valDiagXidA(1).Result, tc.rr.Message); fixture != tc.want {
				t.Fatalf("fixture msg() with a plugin message renders %q, want %q", fixture, tc.want)
			}
			// The message changes nothing else in the guide.
			want := &engine.RecoveryGuide{ActionID: tc.rr.ActionType, Targets: []engine.Entity{valNode()}, RecoveryCommand: tc.rr.Command}
			if diff := cmp.Diff(want, r.RecoveryGuide, valGuideOnlyOpt); diff != "" {
				t.Errorf("RecoveryGuide (-want +got):\n%s", diff)
			}
		})
	}
}

func valTestBlankPluginMessageLeavesTemplate(t *testing.T, v *engine.Validation) {
	t.Helper()
	for _, m := range []string{"", " ", " \n\t"} {
		r := valRequireReport(t, v, valFinalCall(valDiag(valDiagXidA(1)), valWithMessage(valResume("reboot"), m)))
		if diff := cmp.Diff(valMsg(engine.ResumeAfterAction, "reboot", valDiagXidA(1).Result), r.RecoveryGuide.CustomerMessage); diff != "" {
			t.Errorf("CustomerMessage with plugin message %q (-want +got):\n%s", m, diff)
		}
	}
}

func valTestLatestDetectionResultContent(t *testing.T, v *engine.Validation) {
	t.Helper()
	r := valRequireReport(t, v, valFinalCallWith(valDet(valDetMulti(1)), valDiag(valDiagMixed(1)), valRec(valRecRun(1, valResume("reboot")))))
	want := valSummary(valDetMulti(1))
	valRequireSummaryCounts(t, "summary(DetMulti)", want, engine.Unhealthy, 96, 3, 1, 2, 1)
	// FailedChecks holds only the three FAIL checks and NotRunChecks the one
	// NO_RESULT check (em_probe@Node, with its Error), each grouped under
	// their TestIDs in input order; PASS checks are in neither list.
	if nr := want.NotRunChecks[0]; len(nr.Checks) != 1 || nr.Checks[0].CheckID != "em_probe" || nr.Checks[0].Error == "" {
		t.Fatalf("fixture summary(DetMulti).NotRunChecks = %+v, want em_probe with an Error", want.NotRunChecks)
	}
	if diff := cmp.Diff(want, r.LatestDetectionResult); diff != "" {
		t.Errorf("LatestDetectionResult (-want +got):\n%s", diff)
	}
}

func valTestPassReportWithNotRunCheck(t *testing.T, v *engine.Validation) {
	t.Helper()
	r := valRequireReport(t, v, valRequest(valDet(valDetHealthyNR(1)), valDiag(), valRec(), nil, valStatusH))
	if r.ReportType != engine.PassReport || r.JourneyStatus != engine.JourneyClosed || r.RecoveryGuide != nil || r.LatestDiagnosticResult != nil {
		t.Errorf("report = %+v; want PASS_REPORT, CLOSED, nil guide, nil diagnostic", r)
	}
	want := valSummary(valDetHealthyNR(1))
	valRequireSummaryCounts(t, "summary(DetHealthyNR)", want, engine.Healthy, 99, 0, 1, 0, 1)
	if nr := want.NotRunChecks[0]; nr.TestID != valTestEM || len(nr.Checks) != 1 || nr.Checks[0].CheckID != valCheckEMProbe || nr.Checks[0].Error == "" {
		t.Fatalf("fixture summary(DetHealthyNR).NotRunChecks = %+v, want em_probe with an Error", want.NotRunChecks)
	}
	if diff := cmp.Diff(want, r.LatestDetectionResult); diff != "" {
		t.Errorf("LatestDetectionResult (-want +got):\n%s", diff)
	}
}

// 3.1 Report invariants 1–4. These rows pin only the fields the
// orchestrator and the customer act on; everything else is ignored so a
// presentation-field change never fails them.
func TestValidate_ReportInvariants(t *testing.T) {
	v := newValidation(t)
	cases := []struct {
		name string
		run  func(*testing.T, *engine.Validation)
	}{
		{name: "pass_report", run: valTestPassReport},
		{name: "resumable_recovery_report", run: valTestResumableRecoveryReport},
		{name: "node_scoped_verdict_maintenance_action", run: valTestNodeScopedMaintenanceReport},
		{name: "terminal_recovery_report", run: valTestTerminalRecoveryReport},
		{name: "latest_attempt_only", run: valTestLatestAttemptOnly},
		{name: "resume_instruction_names_the_action", run: valTestResumeInstructionNamesAction},
		{name: "checks_and_targets_rendering", run: valTestChecksAndTargetsRendering},
		// The recovery plugin's message becomes step (1) of the one customer
		// message; the template's own steps follow as (2) to (4).
		{name: "plugin_message_is_step_1", run: valTestPluginMessageIsStep1},
		// Without a plugin message, or with a blank one, the customer message
		// is the template unchanged.
		{name: "blank_plugin_message_leaves_the_template", run: valTestBlankPluginMessageLeavesTemplate},
		{name: "latest_detection_result_content", run: valTestLatestDetectionResultContent},
		// A not-run check is reported on a pass report too, not only on a
		// recovery report.
		{name: "pass_report_with_a_not_run_check", run: valTestPassReportWithNotRunCheck},
	}
	valCheckPurity(t, func() {
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) { tc.run(t, v) })
		}
	})
}

// TestValidate_GoldenReports enforces the two SummaryReport layouts
// as golden JSON files, byte for byte. The goldens are the schema's own
// examples, spec/schema/examples/summary_report_{pass,recovery}.json, so the
// schema and this test share one file per report. They are checked-in source:
// there is no regeneration flag; a change to a golden is a reviewed diff in a
// PR.
func TestValidate_GoldenReports(t *testing.T) {
	cases := map[string]struct {
		golden string // file under spec/schema/examples
		req    engine.ValidationRequest
	}{
		"summary_report_pass":     {"summary_report_pass.json", valRequest(valDet(valDetHealthy(1)), valDiag(), valRec(), nil, valStatusH)},
		"summary_report_recovery": {"summary_report_recovery.json", valFinalCall(valDiag(valDiagXidA(1)), valResume("reboot"))},
	}
	valCheckPurity(t, func() {
		v := newValidation(t)
		for name, tc := range cases {
			req := tc.req
			t.Run(name, func(t *testing.T) {
				got, err := valRunChecked(t, v, req)
				if err != nil {
					t.Fatalf("Validate() error = %v", err)
				}
				b, err := json.MarshalIndent(got.SummaryReport, "", "  ")
				if err != nil {
					t.Fatalf("marshal: %v", err)
				}
				b = append(b, '\n')
				path := goldenPath(t, tc.golden)
				want, err := os.ReadFile(path)
				if err != nil {
					t.Fatalf("read golden %s: %v (goldens are checked in under spec/schema/examples)", path, err)
				}
				if !bytes.Equal(want, b) {
					t.Errorf("%s differs from the golden file (-want +got):\n%s", name, cmp.Diff(string(want), string(b)))
				}
			})
		}
	})
}

// goldenPath returns the path of a golden file under spec/schema/examples.
func goldenPath(t *testing.T, name string) string {
	t.Helper()
	p := filepath.Join("..", "..", "..", "spec", "schema", "examples", name)
	if _, err := os.Stat(p); err == nil {
		return p
	}
	t.Fatalf("golden %s not found at %s", name, p)
	return ""
}
