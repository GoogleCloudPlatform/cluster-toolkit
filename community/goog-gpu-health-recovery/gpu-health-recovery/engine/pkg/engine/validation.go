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
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Validation is the stage engine that decides whether to retest or emit the final report.
type Validation struct {
	spec *HealthRecoverySpec
}

// NewValidation returns a new Validation engine that follows spec.
func NewValidation(spec *HealthRecoverySpec) *Validation {
	return &Validation{spec: spec}
}

// Validate selects suites to retest on resume entry (Status == "") or builds
// the final customer-facing SummaryReport after Detection (and Recovery when
// UNHEALTHY).
func (v *Validation) Validate(ctx context.Context, req ValidationRequest) (*ValidationResult, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if v == nil || v.spec == nil {
		return nil, errors.New("validation spec is nil")
	}
	if len(req.DetectionHistory.Runs) == 0 {
		return nil, errors.New("detection history has no runs")
	}

	latestDetRun := req.DetectionHistory.Runs[len(req.DetectionHistory.Runs)-1]
	switch req.Status {
	case HealthStatus(""):
		return v.validateResumeEntry(req)
	case Healthy, Unhealthy:
	default:
		return nil, fmt.Errorf("unknown validation status %q", req.Status)
	}
	if req.Status != latestDetRun.Result.Status {
		return nil, fmt.Errorf("validation status %q does not match latest detection status %q", req.Status, latestDetRun.Result.Status)
	}

	report, err := v.buildSummaryReport(req, latestDetRun)
	if err != nil {
		return nil, err
	}
	return &ValidationResult{
		Decision:      EmitReportAndExit,
		SummaryReport: report,
	}, nil
}

func (v *Validation) validateResumeEntry(req ValidationRequest) (*ValidationResult, error) {
	if req.RecoveryResult != nil {
		return nil, errors.New("resume entry request must have nil recovery result")
	}
	latestDiagRun, err := latestValidDiagnosticRun(req.DiagnosticHistory)
	if err != nil {
		return nil, err
	}
	suites, err := v.selectValidationSuites(latestDiagRun.Result)
	if err != nil {
		// On resume entry the verdicts come from an earlier run, so one
		// the spec does not map means the spec changed since then. The
		// caller can act on that, unlike on the same failure for verdicts
		// of this pass, which means the spec contradicts itself.
		var unmapped *unmappedVerdictError
		if errors.As(err, &unmapped) {
			return nil, fmt.Errorf("%w: %q", ErrVerdictNotInSpec, unmapped.verdict)
		}
		return nil, err
	}
	return &ValidationResult{
		Decision:           TriggerRetest,
		ValidationSuiteIDs: suites,
	}, nil
}

func latestValidDiagnosticRun(diag DiagnosticHistory) (DiagnosticRun, error) {
	if len(diag.Runs) == 0 {
		return DiagnosticRun{}, errors.New("diagnostic history has no runs")
	}
	latest := diag.Runs[len(diag.Runs)-1]
	if err := validateDiagnosticResult(latest.Result); err != nil {
		return DiagnosticRun{}, err
	}
	return latest, nil
}

// unmappedVerdictError reports a failing verdict that has no verdictMappings
// entry, or one without a validationSuite.
type unmappedVerdictError struct {
	verdict string
}

func (e *unmappedVerdictError) Error() string {
	return fmt.Sprintf("verdict %q has no validationSuite mapping", e.verdict)
}

func (v *Validation) selectValidationSuites(diag DiagnosticResult) ([]string, error) {
	seen := make(map[string]struct{})
	var suites []string
	for _, verdict := range diag.Verdicts {
		for _, failure := range verdict.Failures {
			mapping, ok := v.spec.VerdictMapping(failure)
			if !ok || mapping.ValidationSuite == "" {
				return nil, &unmappedVerdictError{verdict: failure}
			}
			if _, exists := seen[mapping.ValidationSuite]; exists {
				continue
			}
			seen[mapping.ValidationSuite] = struct{}{}
			suites = append(suites, mapping.ValidationSuite)
		}
	}
	if len(suites) == 0 {
		return nil, errors.New("latest diagnostic result has no failing verdicts")
	}
	slices.Sort(suites)
	return suites, nil
}

func (v *Validation) buildSummaryReport(req ValidationRequest, latestDetRun DetectionRun) (*SummaryReport, error) {
	detSummary := buildDetectionReportSummary(latestDetRun.Result)
	if req.Status == Healthy {
		return &SummaryReport{
			SchemaVersion:         SummaryReportSchemaVersion,
			ReportType:            PassReport,
			JourneyStatus:         JourneyClosed,
			LatestDetectionResult: detSummary,
		}, nil
	}

	rr := req.RecoveryResult
	if rr == nil {
		return nil, errors.New("recovery result is required when status is UNHEALTHY")
	}
	latestDiagRun, err := latestValidDiagnosticRun(req.DiagnosticHistory)
	if err != nil {
		return nil, err
	}

	var nextSuites []string
	switch rr.Outcome {
	case ResumeAfterAction:
		nextSuites, err = v.selectValidationSuites(latestDiagRun.Result)
		if err != nil {
			return nil, err
		}
	case TerminalEscalation:
	default:
		return nil, fmt.Errorf("unknown recovery outcome %q", rr.Outcome)
	}

	diag := cloneDiagnosticResult(latestDiagRun.Result)
	msg, err := formatCustomerMessage(rr.Outcome, rr.ActionType, diag, rr.Message)
	if err != nil {
		return nil, err
	}

	return &SummaryReport{
		SchemaVersion:          SummaryReportSchemaVersion,
		ReportType:             RecoveryReport,
		JourneyStatus:          JourneyOpen,
		LatestDetectionResult:  detSummary,
		LatestDiagnosticResult: &diag,
		RecoveryGuide: &RecoveryGuide{
			ActionID:                    rr.ActionType,
			Targets:                     cloneEntities(rr.Targets),
			RecoveryCommand:             rr.Command,
			NextValidationSuiteOnReturn: nextSuites,
			CustomerMessage:             msg,
		},
	}, nil
}

// buildDetectionReportSummary counts and groups the checks of det by result.
// Detection sets only PASS, FAIL and NO_RESULT.
func buildDetectionReportSummary(det DetectionResult) *DetectionReportSummary {
	summary := &DetectionReportSummary{
		Status: det.Status,
	}
	failedIndex := make(map[string]int)
	notRunIndex := make(map[string]int)
	for _, test := range det.Tests {
		for _, c := range test.Checks {
			switch c.Result {
			case CheckPass:
				summary.PassCount++
			case CheckFail:
				summary.FailCount++
				summary.FailedChecks = appendGroupedCheck(summary.FailedChecks, failedIndex, test.TestID, cloneCheckResult(c))
			case CheckNoResult:
				summary.NoResultCount++
				summary.NotRunChecks = appendGroupedCheck(summary.NotRunChecks, notRunIndex, test.TestID, cloneCheckResult(c))
			}
		}
	}
	return summary
}

func appendGroupedCheck(groups []TestCheckDetail, index map[string]int, testID string, c CheckResult) []TestCheckDetail {
	if idx, ok := index[testID]; ok {
		groups[idx].Checks = append(groups[idx].Checks, c)
		return groups
	}
	index[testID] = len(groups)
	return append(groups, TestCheckDetail{
		TestID: testID,
		Checks: []CheckResult{c},
	})
}

func validateDiagnosticResult(diag DiagnosticResult) error {
	if len(diag.Verdicts) == 0 {
		return errors.New("latest diagnostic result has no verdicts")
	}
	for i, verdict := range diag.Verdicts {
		if len(verdict.Failures) == 0 {
			return fmt.Errorf("latest diagnostic verdict[%d] has no failures", i)
		}
		for j, f := range verdict.Failures {
			if f == "" {
				return fmt.Errorf("latest diagnostic verdict[%d].failures[%d] must not be empty", i, j)
			}
		}
		if _, err := formatTarget(verdict.Target); err != nil {
			return fmt.Errorf("latest diagnostic verdict[%d]: %v", i, err)
		}
	}
	return nil
}

// The parts of the customer message: an intro that names the failing checks,
// then numbered steps.
const (
	resumeIntro       = "Detected %s. Follow these steps:"
	resumeDrainStep   = "Drain the node and stop running GPU workloads."
	resumeRerunStep   = "After the command completes and the instance is back up, run 'sudo gpu-health-recovery run' again with the same flags as this run, adding or updating --resume-after-recovery=%s, to re-validate GPU health."
	terminalIntro     = "Unrecoverable fault detected (%s). Follow these steps:"
	terminalDrainStep = "Drain the node and move workloads off this instance."
	terminalRerunStep = "After the issue is resolved, run 'sudo gpu-health-recovery run' again with the same flags as this run, without --resume-after-recovery."
	runCommandStep    = "Run the command listed in 'recovery_command' field."
)

// The customer message when the recovery plugin returned no message. When it
// returned one, that message is step (1) and these steps follow as (2) to (4).
const (
	ResumeCustomerMessageTemplate   = resumeIntro + " (1) " + resumeDrainStep + " (2) " + runCommandStep + " (3) " + resumeRerunStep
	TerminalCustomerMessageTemplate = terminalIntro + " (1) " + terminalDrainStep + " (2) " + runCommandStep + " (3) " + terminalRerunStep
)

// formatCustomerMessage returns the one message of the recovery guide: the
// failing checks, then the numbered steps for outcome. pluginMessage is the
// recovery plugin's optional message; when it is not blank it becomes step
// (1), with surrounding whitespace trimmed and otherwise as is.
func formatCustomerMessage(outcome RecoveryOutcome, actionID string, diag DiagnosticResult, pluginMessage string) (string, error) {
	checksAndTargets, err := formatChecksAndTargets(diag.Verdicts)
	if err != nil {
		return "", err
	}
	var intro string
	var steps []string
	switch outcome {
	case ResumeAfterAction:
		intro = fmt.Sprintf(resumeIntro, checksAndTargets)
		steps = []string{resumeDrainStep, runCommandStep, fmt.Sprintf(resumeRerunStep, actionID)}
	case TerminalEscalation:
		intro = fmt.Sprintf(terminalIntro, checksAndTargets)
		steps = []string{terminalDrainStep, runCommandStep, terminalRerunStep}
	default:
		return "", fmt.Errorf("unknown recovery outcome %q", outcome)
	}
	if m := strings.TrimSpace(pluginMessage); m != "" {
		steps = append([]string{m}, steps...)
	}
	// The plugin's text is appended, never used as a format string.
	var b strings.Builder
	b.WriteString(intro)
	for i, step := range steps {
		fmt.Fprintf(&b, " (%d) ", i+1)
		b.WriteString(step)
	}
	return b.String(), nil
}

func formatChecksAndTargets(verdicts []DiagnosisVerdict) (string, error) {
	clauses := make([]string, 0, len(verdicts))
	for _, v := range verdicts {
		entity, err := formatTarget(v.Target)
		if err != nil {
			return "", err
		}
		clauses = append(clauses, fmt.Sprintf("%s on %s", joinWithAnd(v.Failures), entity))
	}
	return strings.Join(clauses, "; "), nil
}

func joinWithAnd(items []string) string {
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

func formatTarget(e Entity) (string, error) {
	switch {
	case e.Node != nil && e.GPU == nil:
		return "the node", nil
	case e.GPU != nil && e.Node == nil && e.GPU.UUID != "":
		return fmt.Sprintf("GPU (%s)", e.GPU.UUID), nil
	default:
		return "", errors.New("verdict target must be a node or a GPU with UUID")
	}
}

func cloneDiagnosticResult(d DiagnosticResult) DiagnosticResult {
	if d.Verdicts == nil {
		return DiagnosticResult{}
	}
	verdicts := make([]DiagnosisVerdict, len(d.Verdicts))
	for i, v := range d.Verdicts {
		verdicts[i] = DiagnosisVerdict{
			Target:   cloneEntity(v.Target),
			Failures: slices.Clone(v.Failures),
		}
	}
	return DiagnosticResult{Verdicts: verdicts}
}

func cloneEntities(src []Entity) []Entity {
	if src == nil {
		return nil
	}
	dst := make([]Entity, len(src))
	for i, e := range src {
		dst[i] = cloneEntity(e)
	}
	return dst
}

func cloneEntity(e Entity) Entity {
	var out Entity
	if e.Node != nil {
		node := *e.Node
		out.Node = &node
	}
	if e.GPU != nil {
		gpu := *e.GPU
		out.GPU = &gpu
	}
	return out
}

func cloneCheckResult(c CheckResult) CheckResult {
	return CheckResult{
		Entity:   cloneEntity(c.Entity),
		CheckID:  c.CheckID,
		Result:   c.Result,
		Values:   cloneValues(c.Values),
		Error:    c.Error,
		Messages: slices.Clone(c.Messages),
	}
}

func cloneValues(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	dst := make(map[string]any, len(src))
	for k, val := range src {
		dst[k] = cloneAny(val)
	}
	return dst
}

func cloneAny(v any) any {
	switch val := v.(type) {
	case map[string]any:
		return cloneValues(val)
	case []any:
		if val == nil {
			return nil
		}
		out := make([]any, len(val))
		for i, elem := range val {
			out[i] = cloneAny(elem)
		}
		return out
	case []string:
		return slices.Clone(val)
	default:
		return v
	}
}
