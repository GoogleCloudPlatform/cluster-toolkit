/*
Copyright 2026 Google LLC.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package sidecar implements the passive diagnostic node-agent sidecar that watches
// gpu-health-recovery SummaryReport JSON files on a shared emptyDir volume and writes results directly
// to the node's DiagnosticReport CR.
package sidecar

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	accelhealthv1alpha1 "community/goog-gpu-health-recovery/kubernetes/apis/accelhealth/v1alpha1"
)

const (
	// DefaultVerdictDir is the shared memory-backed emptyDir mount path in passive DaemonSet pods.
	DefaultVerdictDir = "/var/run/accelhealth"
	// DefaultVerdictFile is the default path where the passive check container writes its verdict JSON.
	DefaultVerdictFile = "/var/run/accelhealth/verdict.json"
	// DefaultDirectiveFile is the default path where the sidecar writes the gpu-health-recovery resume directive env file.
	DefaultDirectiveFile = "/var/run/accelhealth/directive.env"
	// DefaultBootIDFile is the Linux procfs path exposing the current kernel boot UUID.
	DefaultBootIDFile = "/proc/sys/kernel/random/boot_id"
	// DefaultPollInterval is the default local file polling interval for the sidecar agent.
	DefaultPollInterval = 2 * time.Second

	// AnnotationRecoveryState is the DiagnosticReport annotation storing the operator's recovery tracking state.
	AnnotationRecoveryState = "accelhealth.google.com/recovery-state"
	// AnnotationRecoveryPerformed is the one-shot Node annotation that tells the operator a recovery action
	// was performed outside GKE. Its value is the RemediationAction.
	AnnotationRecoveryPerformed = "accelhealth.google.com/recovery-performed"
	// ReasonNoRecoveryNeeded is the condition reason when no recovery action is recommended.
	ReasonNoRecoveryNeeded = "NoRecoveryNeeded"
	// ReasonUnrecognizedAction is the RecoveryRecommended reason when the health check recommends an action
	// this version cannot map to a RemediationAction. The condition is True, so the node stays unhealthy.
	ReasonUnrecognizedAction = "UnrecognizedAction"
	// ErrorCodeCheckError is the result ErrorCode when the health check ran but produced no report.
	ErrorCodeCheckError = "HealthCheckError"

	// ReportTypePass is the gpu-health-recovery SummaryReport report_type emitted when all health checks pass.
	ReportTypePass = "PASS_REPORT"
	// ReportTypeRecovery is the gpu-health-recovery SummaryReport report_type emitted when a check fails and recovery is needed.
	ReportTypeRecovery = "RECOVERY_REPORT"

	labelFaultBehavior         = "cloud.google.com/fault-behavior"
	annotationFaultDescription = "cloud.google.com/fault-description"
	labelPerformReboot         = "cloud.google.com/perform-reboot"
	labelPerformMaintenance    = "cloud.google.com/perform-maintenance"

	// labelAccelerator is the Node label the platform of the node is read from.
	labelAccelerator = "cloud.google.com/gke-accelerator"

	// maxConditionMessageBytes is the API limit on a status condition message. The result message of a
	// failed run is capped at the same size.
	maxConditionMessageBytes = 32768
	// maxResultMessageBytes caps the result message of a run that passed or did not complete.
	maxResultMessageBytes = 2048
	// identityRetryMin and identityRetryMax bound the wait between two reads of an incomplete node identity,
	// and identityReadTimeout bounds one read.
	identityRetryMin    = 2 * time.Second
	identityRetryMax    = 5 * time.Minute
	identityReadTimeout = 10 * time.Second
	// maxListedChecks is how many check IDs a result message names before it only counts the rest.
	maxListedChecks = 10
)

// SummaryReport represents the JSON document in verdict.json: the gpu-health-recovery SummaryReport
// of a run, or {"error": "<reason>"} when a run produced no report.
type SummaryReport struct {
	Timestamp              string            `json:"timestamp,omitempty"`
	ReportType             string            `json:"report_type,omitempty"`
	Error                  string            `json:"error,omitempty"`
	LatestDetectionResult  *DetectionResult  `json:"latest_detection_result,omitempty"`
	LatestDiagnosticResult *DiagnosticResult `json:"latest_diagnostic_result,omitempty"`
	RecoveryGuide          *RecoveryGuide    `json:"recovery_guide,omitempty"`
}

// DetectionResult holds the checks of the gpu-health-recovery DetectionReportSummary that failed or had no result.
type DetectionResult struct {
	NoResultCount int          `json:"no_result_count,omitempty"`
	FailedChecks  []CheckGroup `json:"failed_checks,omitempty"`
	NotRunChecks  []CheckGroup `json:"not_run_checks,omitempty"`
}

// CheckGroup holds the checks of one test.
type CheckGroup struct {
	Checks []CheckResult `json:"checks,omitempty"`
}

// CheckResult holds the ID and the messages of a single check.
type CheckResult struct {
	CheckID  string   `json:"check_id,omitempty"`
	Messages []string `json:"messages,omitempty"`
}

// DiagnosticResult holds the primary failure verdicts from gpu-health-recovery Diagnosis.
type DiagnosticResult struct {
	Verdicts []DiagnosisVerdict `json:"verdicts,omitempty"`
}

// DiagnosisVerdict attributes failure check IDs to a target entity.
type DiagnosisVerdict struct {
	Failures []string `json:"failures,omitempty"`
}

// RecoveryGuide provides the recommended recovery action and command from gpu-health-recovery Validation/Recovery.
type RecoveryGuide struct {
	ActionID        string `json:"action_id,omitempty"`
	RecoveryCommand string `json:"recovery_command,omitempty"`
	CustomerMessage string `json:"customer_message,omitempty"`
}

// RecoveryState represents the recovery state stored in DiagnosticReport's recovery-state annotation.
type RecoveryState struct {
	BaselineBootID  string `json:"baselineBootID,omitempty"`
	SeenTrigger     string `json:"seenTrigger,omitempty"`
	PerformedAction string `json:"performedAction,omitempty"`
}

// ReadBootID reads and trims the kernel boot UUID from path (defaulting to DefaultBootIDFile).
func ReadBootID(path string) (string, error) {
	if path == "" {
		path = DefaultBootIDFile
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("reading boot ID file %q: %w", path, err)
	}
	bootID := strings.TrimSpace(string(raw))
	if bootID == "" {
		return "", fmt.Errorf("boot ID file %q is empty", path)
	}
	return bootID, nil
}

// ParseVerdictToResult converts a verdict.json payload into a DiagnosticResultRecord and a
// RecoveryRecommended status condition:
//   - On PASS_REPORT: Outcome=Passed, ErrorCode="", a Message that names the checks that had no result (if
//     any), and RecoveryRecommended=False (Reason=NoRecoveryNeeded).
//   - On RECOVERY_REPORT: Outcome=Failed, ErrorCode=deduplicated check IDs, Message=deduplicated
//     failure messages, and RecoveryRecommended mapped from recovery_guide.action_id. Its Message is
//     a ready-to-run GKE kubectl patch node command when Reason=ReportAndRepair, and otherwise gpu-health-recovery's
//     customer_message with its GCE commands replaced by the GKE ones (see gkeCustomerMessage).
//   - On {"error": ...}, a run that produced no report: Outcome=Unknown, ErrorCode=HealthCheckError,
//     Message=the error, and a nil condition, which leaves RecoveryRecommended as the last report set it.
func ParseVerdictToResult(nodeName, diagName string, raw []byte) (accelhealthv1alpha1.DiagnosticResultRecord, *metav1.Condition, error) {
	nodeName = strings.TrimSpace(nodeName)
	if nodeName == "" {
		return accelhealthv1alpha1.DiagnosticResultRecord{}, nil, errors.New("nodeName is required")
	}
	diagName = strings.TrimSpace(diagName)
	if diagName == "" {
		return accelhealthv1alpha1.DiagnosticResultRecord{}, nil, errors.New("diagnosticName is required")
	}

	// 1. Unmarshal the gpu-health-recovery SummaryReport JSON.
	var report SummaryReport
	if err := json.Unmarshal(raw, &report); err != nil {
		return accelhealthv1alpha1.DiagnosticResultRecord{}, nil, fmt.Errorf("unmarshaling SummaryReport: %w", err)
	}

	// 2. Parse the report timestamp (falling back to time.Now().UTC()) truncated to second precision.
	runTime := parseReportTime(report.Timestamp)

	// 3. Map PASS_REPORT, RECOVERY_REPORT or an error document into DiagnosticResultRecord and RecoveryRecommended.
	reportType := strings.ToUpper(strings.TrimSpace(report.ReportType))
	if errText := strings.TrimSpace(report.Error); reportType == "" && errText != "" {
		record := accelhealthv1alpha1.DiagnosticResultRecord{
			DiagnosticName: diagName,
			Outcome:        accelhealthv1alpha1.OutcomeUnknown,
			ErrorCode:      ErrorCodeCheckError,
			Message:        truncate("GPU health check did not complete: "+errText, maxResultMessageBytes),
			LastRunTime:    runTime,
		}
		return record, nil, nil
	}
	switch reportType {
	case ReportTypePass:
		record := accelhealthv1alpha1.DiagnosticResultRecord{
			DiagnosticName: diagName,
			Outcome:        accelhealthv1alpha1.OutcomePassed,
			ErrorCode:      "",
			Message:        truncate(passMessage(report.LatestDetectionResult), maxResultMessageBytes),
			LastRunTime:    runTime,
		}
		cond := &metav1.Condition{
			Type:    accelhealthv1alpha1.ReportConditionRecoveryRecommended,
			Status:  metav1.ConditionFalse,
			Reason:  ReasonNoRecoveryNeeded,
			Message: "All passive health checks passed",
		}
		return record, cond, nil

	case ReportTypeRecovery:
		errorCode, message := extractRecoveryFailureDetails(&report)
		record := accelhealthv1alpha1.DiagnosticResultRecord{
			DiagnosticName: diagName,
			Outcome:        accelhealthv1alpha1.OutcomeFailed,
			ErrorCode:      errorCode,
			Message:        truncate(message, maxConditionMessageBytes),
			LastRunTime:    runTime,
		}
		cond := buildRecoveryCondition(nodeName, report.RecoveryGuide, record.Message)
		return record, cond, nil

	default:
		return accelhealthv1alpha1.DiagnosticResultRecord{}, nil, fmt.Errorf("unsupported or missing report_type %q", report.ReportType)
	}
}

// parseReportTime parses an RFC3339 timestamp string (falling back to time.Now().UTC()
// when empty or invalid) and truncates to second precision to match metav1.Time serialization.
func parseReportTime(rawTimestamp string) metav1.Time {
	if ts := strings.TrimSpace(rawTimestamp); ts != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, ts); err == nil && !parsed.IsZero() {
			return metav1.NewTime(parsed.UTC()).Rfc3339Copy()
		}
	}
	return metav1.NewTime(time.Now().UTC()).Rfc3339Copy()
}

// passMessage returns the result message of a PASS_REPORT. gpu-health-recovery reports PASS when no check failed and at
// least one passed, so the message names the checks that had no result: they were not evaluated.
func passMessage(det *DetectionResult) string {
	const allPassed = "All GPU health checks passed"
	if det == nil || (det.NoResultCount == 0 && len(det.NotRunChecks) == 0) {
		return allPassed
	}
	var ids []string
	for _, group := range det.NotRunChecks {
		for _, c := range group.Checks {
			ids = appendUnique(ids, c.CheckID)
		}
	}
	count := max(det.NoResultCount, len(ids))
	msg := fmt.Sprintf("No GPU health check failed; %d had no result", count)
	if len(ids) == 0 {
		return msg
	}
	listed := ids[:min(len(ids), maxListedChecks)]
	msg += ": " + strings.Join(listed, ",")
	if rest := len(ids) - len(listed); rest > 0 {
		msg += fmt.Sprintf(" and %d more", rest)
	}
	return msg
}

// truncate cuts s to at most limit bytes at a rune boundary, ending a cut string with "...".
func truncate(s string, limit int) string {
	const ellipsis = "..."
	if len(s) <= limit {
		return s
	}
	cut := max(limit-len(ellipsis), 0)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + ellipsis
}

// extractRecoveryFailureDetails extracts the comma-separated deduplicated check IDs
// and failure messages from a gpu-health-recovery RECOVERY_REPORT SummaryReport.
func extractRecoveryFailureDetails(report *SummaryReport) (string, string) {
	// Collect failure check IDs from latest_diagnostic_result.verdicts[].failures.
	var codes []string
	if report.LatestDiagnosticResult != nil {
		for _, v := range report.LatestDiagnosticResult.Verdicts {
			for _, f := range v.Failures {
				codes = appendUnique(codes, f)
			}
		}
	}

	// Collect failure messages from latest_detection_result.failed_checks[].checks[].messages. A check
	// without messages (emergent_maintenance_pending never has one) is named by its ID.
	var messages []string
	if report.LatestDetectionResult != nil {
		for _, fc := range report.LatestDetectionResult.FailedChecks {
			for _, c := range fc.Checks {
				for _, m := range c.Messages {
					messages = appendUnique(messages, m)
				}
				if id := strings.TrimSpace(c.CheckID); len(c.Messages) == 0 && id != "" {
					messages = appendUnique(messages, id+" failed")
				}
			}
		}
	}

	// Fall back to customer_message or a default summary when detection messages are absent.
	msg := strings.Join(messages, ",")
	if msg == "" && report.RecoveryGuide != nil {
		msg = strings.TrimSpace(report.RecoveryGuide.CustomerMessage)
	}
	if msg == "" {
		msg = "GPU health check failed"
	}
	return strings.Join(codes, ","), msg
}

// buildRecoveryCondition constructs the RecoveryRecommended status condition from
// a gpu-health-recovery RecoveryGuide and the diagnostic failure message fallback. An action_id this version does not
// know gives a True condition with Reason=UnrecognizedAction, so the node is not treated as recovered.
func buildRecoveryCondition(nodeName string, guide *RecoveryGuide, fallbackMsg string) *metav1.Condition {
	if guide != nil {
		if action := mapRecoveryAction(guide.ActionID); action != "" {
			var msg string
			if action == accelhealthv1alpha1.ActionReportAndRepair {
				msg = formatReportAndRepairMessage(nodeName, guide)
			} else {
				msg = strings.TrimSpace(guide.CustomerMessage)
				if msg == "" {
					msg = fallbackMsg
				}
				// Expose both the GKE kubectl command and the non-GKE gpu-health-recovery command
				// when a GKE equivalent exists; actions without one (Hold, RestartWorkload) drop the
				// command step and instruct recording recovery via recovery-performed.
				gkeCommand := GKERecoveryCommand(nodeName, action)
				ghrCommand := ""
				if gkeCommand != "" {
					ghrCommand = strings.TrimSpace(guide.RecoveryCommand)
				}
				performedCommand := RecoveryPerformedCommand(nodeName, action)
				msg = gkeCustomerMessage(msg, gkeCommand, ghrCommand, performedCommand)
			}
			return &metav1.Condition{
				Type:    accelhealthv1alpha1.ReportConditionRecoveryRecommended,
				Status:  metav1.ConditionTrue,
				Reason:  string(action),
				Message: truncate(msg, maxConditionMessageBytes),
			}
		}
		if id := strings.TrimSpace(guide.ActionID); id != "" {
			msg := fmt.Sprintf("The health check recommends the action %q, which this version cannot map to a GKE recovery action.", id)
			if custom := strings.TrimSpace(guide.CustomerMessage); custom != "" {
				msg += " Its guidance for a standalone VM: " + custom
			}
			return &metav1.Condition{
				Type:    accelhealthv1alpha1.ReportConditionRecoveryRecommended,
				Status:  metav1.ConditionTrue,
				Reason:  ReasonUnrecognizedAction,
				Message: truncate(msg, maxConditionMessageBytes),
			}
		}
	}

	msg := "No recovery action recommended"
	if guide != nil {
		if custom := strings.TrimSpace(guide.CustomerMessage); custom != "" {
			msg = custom
		}
	}
	return &metav1.Condition{
		Type:    accelhealthv1alpha1.ReportConditionRecoveryRecommended,
		Status:  metav1.ConditionFalse,
		Reason:  ReasonNoRecoveryNeeded,
		Message: truncate(msg, maxConditionMessageBytes),
	}
}

// GKERecoveryCommand returns the kubectl command that asks GKE to perform action on the Node named
// nodeName, or "" when the action has no such command: ReportAndRepair needs gpu-health-recovery's fault details (see
// buildCustomerRnRPatchCommand), and RestartWorkload and Hold have no GKE equivalent.
func GKERecoveryCommand(nodeName string, action accelhealthv1alpha1.RemediationAction) string {
	switch action {
	case accelhealthv1alpha1.ActionRebootOS:
		return fmt.Sprintf("kubectl label node %s %s=true", nodeName, labelPerformReboot)
	case accelhealthv1alpha1.ActionTriggerMaintenance:
		return fmt.Sprintf("kubectl label node %s %s=true", nodeName, labelPerformMaintenance)
	default:
		return ""
	}
}

// RecoveryPerformedCommand returns the kubectl command with which an admin records that action was
// performed on the Node named nodeName outside GKE. The operator then has the node checked again.
func RecoveryPerformedCommand(nodeName string, action accelhealthv1alpha1.RemediationAction) string {
	return fmt.Sprintf("kubectl annotate node %s %s=%s", nodeName, AnnotationRecoveryPerformed, action)
}

// ghrCommandStep, ghrRerunPattern and ghrStepMarker match the parts of gpu-health-recovery's customer_message that are
// written for a standalone VM (see formatCustomerMessage in gpu-health-recovery's validation.go):
//
//	<intro> Follow these steps: (1) <step> (2) Run the command listed in 'recovery_command' field. (3) After
//	…, run 'sudo gpu-health-recovery run' again with the same flags as this run, adding or updating
//	--resume-after-recovery=<action>, to re-validate GPU health.
//
// A terminal action ends with "…, without --resume-after-recovery." instead, and a recovery plugin's own
// message, when it has one, is step (1). ghrRerunPattern also matches the earlier wording
// ("run 'sudo gpu-health-recovery run --resume-after-recovery=<action>'"). The wording is not a stable
// interface: if GCE changes it, gkeCustomerMessage appends the GKE commands instead of replacing the GCE ones.
const (
	ghrCommandRef  = "the command listed in 'recovery_command' field"
	ghrCommandStep = "Run " + ghrCommandRef + "."

	// DualClusterGKEPrefix, DualClusterNonGKESeparator, and DualClusterSuffix delimit the GKE
	// and non-GKE commands formatted into RecoveryRecommended.message when both are available.
	DualClusterGKEPrefix       = "For GKE clusters, run '"
	DualClusterNonGKESeparator = "'; for non-GKE clusters, run '"
	DualClusterSuffix          = "'."
)

var (
	ghrRerunPattern = regexp.MustCompile(`run '(?:sudo )?gpu-health-recovery run[^']*'` +
		`(?: again with the same flags as this run(?:, (?:adding or updating|without) --resume-after-recovery(?:=[A-Za-z0-9_-]+)?,?)?)?`)
	ghrStepMarker = regexp.MustCompile(` \((\d+)\) `)
)

// gkeRerun replaces the instruction to rerun gpu-health-recovery by hand after an action that GKE
// performs: the node agent reruns it.
const gkeRerun = "GKE runs the health check again automatically"

// formatDualClusterCommand formats the command sentence for both GKE and non-GKE clusters when
// ghrCommand is present, or GKE-only when ghrCommand is empty.
func formatDualClusterCommand(gkeCommand, ghrCommand string) string {
	ghrCommand = strings.TrimSpace(ghrCommand)
	if ghrCommand == "" {
		return "Run '" + gkeCommand + "'."
	}
	return DualClusterGKEPrefix + gkeCommand + DualClusterNonGKESeparator + ghrCommand + DualClusterSuffix
}

// replaceCommandRef rewrites the recovery_command placeholder in part using gkeCommand and,
// when present, the non-GKE ghrCommand.
func replaceCommandRef(part, gkeCommand, ghrCommand string) (string, bool) {
	if gkeCommand == "" || !strings.Contains(part, ghrCommandRef) {
		return part, false
	}
	if strings.Contains(part, ghrCommandStep) {
		return strings.ReplaceAll(part, ghrCommandStep, formatDualClusterCommand(gkeCommand, ghrCommand)), true
	}
	replacement := "'" + gkeCommand + "'"
	if ghrCommand != "" {
		replacement = "'" + gkeCommand + "' (for GKE) or '" + ghrCommand + "' (for non-GKE)"
	}
	return strings.ReplaceAll(part, ghrCommandRef, replacement), true
}

// formatRerunInstruction returns the post-recovery re-validation text for GKE and non-GKE clusters.
func formatRerunInstruction(gkeCommand, ghrCommand, performedCommand string) string {
	if gkeCommand == "" {
		if performedCommand != "" {
			return "run '" + performedCommand + "' so the health check runs again"
		}
		return gkeRerun
	}
	if ghrCommand != "" && performedCommand != "" {
		return "on GKE the health check runs again automatically; on non-GKE clusters, run '" + performedCommand + "' so the health check runs again"
	}
	return gkeRerun
}

// fallbackCommandSentence returns the recovery-command sentence appended when customer_message
// did not contain a recovery_command placeholder.
func fallbackCommandSentence(gkeCommand, ghrCommand string) string {
	if ghrCommand != "" {
		return formatDualClusterCommand(gkeCommand, ghrCommand)
	}
	return "On GKE, run '" + gkeCommand + "'."
}

// gkeCustomerMessage returns gpu-health-recovery's customer message msg rewritten for Kubernetes:
//   - The reference to recovery_command becomes gkeCommand and, when ghrCommand is non-empty,
//     the non-GKE command copied from gpu-health-recovery. With an empty gkeCommand (Hold,
//     RestartWorkload) the step that only points to recovery_command is dropped and later steps
//     are renumbered.
//   - The instruction to rerun gpu-health-recovery by hand becomes automatic on GKE and, for
//     non-GKE clusters or actions without a GKE command, instructs running performedCommand.
//
// A message that has no place for the command or rerun instruction gets it appended.
func gkeCustomerMessage(msg, gkeCommand, ghrCommand, performedCommand string) string {
	ghrCommand = strings.TrimSpace(ghrCommand)
	rerun := formatRerunInstruction(gkeCommand, ghrCommand, performedCommand)

	// 1. Rewrite the intro and each step, dropping the step that has nothing left to say without a GKE command.
	hasCommand, hasRerun := false, false
	rewrite := func(part string) string {
		if updated, replaced := replaceCommandRef(part, gkeCommand, ghrCommand); replaced {
			part = updated
			hasCommand = true
		}
		if ghrRerunPattern.MatchString(part) {
			part = ghrRerunPattern.ReplaceAllLiteralString(part, rerun)
			hasRerun = true
		}
		return part
	}
	intro, steps := splitSteps(msg)
	var b strings.Builder
	b.WriteString(rewrite(intro))
	n := 0
	for _, step := range steps {
		if gkeCommand == "" && strings.TrimSpace(step) == ghrCommandStep {
			continue
		}
		n++
		fmt.Fprintf(&b, " (%d) %s", n, rewrite(step))
	}
	out := strings.TrimSpace(b.String())

	// 2. Never lose a recovery command or rerun instruction when gpu-health-recovery's wording had no place for it.
	if gkeCommand != "" && !hasCommand {
		out = appendSentence(out, fallbackCommandSentence(gkeCommand, ghrCommand))
	}
	if performedCommand != "" && !hasRerun && (gkeCommand == "" || ghrCommand != "") {
		out = appendSentence(out, "After the recovery, "+rerun+".")
	}
	if out == "" {
		// The message was nothing but the recovery_command step: keep it rather than say nothing.
		return msg
	}
	return out
}

// splitSteps splits "<intro> (1) <step> (2) <step> …" into the intro and its steps. Only the markers that
// count up from 1 start a step: any other " (N) " is part of the text around it.
func splitSteps(msg string) (string, []string) {
	var marks [][]int
	for _, m := range ghrStepMarker.FindAllStringSubmatchIndex(msg, -1) {
		if msg[m[2]:m[3]] == strconv.Itoa(len(marks)+1) {
			marks = append(marks, m)
		}
	}
	if len(marks) == 0 {
		return msg, nil
	}
	steps := make([]string, 0, len(marks))
	for i, m := range marks {
		end := len(msg)
		if i+1 < len(marks) {
			end = marks[i+1][0]
		}
		steps = append(steps, msg[m[1]:end])
	}
	return msg[:marks[0][0]], steps
}

// appendSentence returns s followed by sentence as a sentence of its own.
func appendSentence(s, sentence string) string {
	if s = strings.TrimRight(s, ". "); s == "" {
		return sentence
	}
	return s + ". " + sentence
}

type faultReason struct {
	behavior    string
	description string
}

// formatReportAndRepairMessage formats the RecoveryRecommended message for ReportAndRepair with
// both the GKE kubectl patch command and, when present, the non-GKE command copied directly from
// gpu-health-recovery. buildRecoveryCondition caps the final message at maxConditionMessageBytes.
func formatReportAndRepairMessage(nodeName string, guide *RecoveryGuide) string {
	gkeCmd := buildCustomerRnRPatchCommand(nodeName, guide)
	if guide == nil {
		return gkeCmd
	}
	ghrCmd := strings.TrimSpace(guide.RecoveryCommand)
	if ghrCmd == "" {
		return gkeCmd
	}
	return formatDualClusterCommand(gkeCmd, ghrCmd)
}

// buildCustomerRnRPatchCommand formats a ready-to-run GKE kubectl patch node merge-patch
// command by parsing behavior and the exact description string from recovery_guide.recovery_command.
// The description annotation is left out when the command would not fit in a condition message; the
// fault-behavior label, which is what triggers the repair, is always there.
func buildCustomerRnRPatchCommand(nodeName string, guide *RecoveryGuide) string {
	// 1. Extract --fault-reasons flags from recovery_command and resolve the winning behavior + description.
	var cmd string
	if guide != nil {
		cmd = guide.RecoveryCommand
	}
	reasons := parseFaultReasons(cmd)
	behavior, desc := resolveRnRReasonAndDescription(reasons)

	// 2. Marshal the merge patch without HTML-escaping and escape any single quotes for POSIX shell.
	out := rnrPatchCommand(nodeName, behavior, desc)
	if desc != "" && len(out) > maxConditionMessageBytes {
		out = rnrPatchCommand(nodeName, behavior, "")
	}
	return out
}

// rnrPatchCommand returns the kubectl command that sets the GKE fault-behavior label, and the
// fault-description annotation when desc is not empty, on the Node named nodeName.
func rnrPatchCommand(nodeName, behavior, desc string) string {
	type patchMetadata struct {
		Labels      map[string]string `json:"labels"`
		Annotations map[string]string `json:"annotations,omitempty"`
	}
	type nodeMergePatch struct {
		Metadata patchMetadata `json:"metadata"`
	}

	patch := nodeMergePatch{
		Metadata: patchMetadata{
			Labels: map[string]string{
				labelFaultBehavior: behavior,
			},
		},
	}
	if desc != "" {
		patch.Metadata.Annotations = map[string]string{
			annotationFaultDescription: desc,
		}
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(patch)
	patchJSON := strings.TrimSuffix(buf.String(), "\n")
	escapedPatch := strings.ReplaceAll(patchJSON, "'", `'\''`)
	return fmt.Sprintf("kubectl patch node %s --type=merge -p '%s'", nodeName, escapedPatch)
}

// The --fault-reasons flags of a `gcloud compute instances report-host-as-faulty` command.
//
// gpu-health-recovery's gce-report-faulty-plugin writes one flag per fault behavior (see formatCommand in its command.go). Only
// the first carries the description. Its value is one single-quoted shell word that starts with "^|^",
// gcloud's syntax for splitting the entries on "|" instead of ",", and the description JSON contains
// neither "|" nor "'":
//
//	--fault-reasons='^|^behavior=<ENUM>|description=<JSON>' --fault-reasons=behavior=<ENUM> …
const faultReasonsFlag = "--fault-reasons"

var (
	// rnrCommandWords are the words a report-host-as-faulty command starts with.
	rnrCommandWords = []string{"gcloud", "compute", "instances", "report-host-as-faulty"}
	// faultBehaviorEnum matches the name of a fault behavior, such as UNRECOVERABLE_GPU_ERROR.
	faultBehaviorEnum = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)
)

// parseFaultReasons extracts the behaviors and the exact description JSON from all --fault-reasons flags
// in cmd, in command order. It splits cmd into words the way a shell does (see shellWords), so text that
// only looks like a flag, inside another word, is not taken for one. It fails closed, returning nil, if
// cmd is not a report-host-as-faulty command, if a --fault-reasons flag has another form than the two
// above, or if a description is not a JSON object.
func parseFaultReasons(cmd string) []faultReason {
	words, err := shellWords(cmd)
	if err != nil || len(words) < len(rnrCommandWords) || !slices.Equal(words[:len(rnrCommandWords)], rnrCommandWords) {
		return nil
	}
	var reasons []faultReason
	for _, word := range words[len(rnrCommandWords):] {
		if !strings.HasPrefix(word, faultReasonsFlag) {
			continue
		}
		value, ok := strings.CutPrefix(word, faultReasonsFlag+"=")
		if !ok {
			return nil
		}
		reason, ok := parseFaultReason(value)
		if !ok {
			return nil
		}
		reasons = append(reasons, reason)
	}
	return reasons
}

// parseFaultReason parses the value of one --fault-reasons flag.
func parseFaultReason(value string) (faultReason, bool) {
	behavior, description := value, ""
	if entries, ok := strings.CutPrefix(value, "^|^"); ok {
		var hasDescription bool
		behavior, description, hasDescription = strings.Cut(entries, "|description=")
		if !hasDescription || strings.Contains(description, "|") || !isJSONObject(description) {
			return faultReason{}, false
		}
	}
	enum, ok := strings.CutPrefix(behavior, "behavior=")
	if !ok || !faultBehaviorEnum.MatchString(enum) {
		return faultReason{}, false
	}
	return faultReason{behavior: enum, description: description}, true
}

// isJSONObject reports whether s is one JSON object with nothing around it.
func isJSONObject(s string) bool {
	return strings.HasPrefix(s, "{") && strings.HasSuffix(s, "}") && json.Valid([]byte(s))
}

// shellWords splits cmd into words the way a POSIX shell does, for the part of the shell syntax that the
// command above uses: plain words and single-quoted text. Anything else that means something to a shell,
// such as a backslash, a double quote, a pipe or a command substitution, is an error: the caller must not
// guess what such a command does.
func shellWords(cmd string) ([]string, error) {
	var words []string
	var word strings.Builder
	inWord := false
	for i := 0; i < len(cmd); i++ {
		switch c := cmd[i]; {
		case c == ' ' || c == '\t':
			if inWord {
				words = append(words, word.String())
				word.Reset()
				inWord = false
			}
		case c == '\'':
			n := strings.IndexByte(cmd[i+1:], '\'')
			if n < 0 {
				return nil, errors.New("unterminated single quote")
			}
			word.WriteString(cmd[i+1 : i+1+n])
			inWord = true
			i += n + 1
		case isPlainShellByte(c):
			word.WriteByte(c)
			inWord = true
		default:
			return nil, fmt.Errorf("unsupported character %q at offset %d", c, i)
		}
	}
	if inWord {
		words = append(words, word.String())
	}
	return words, nil
}

// isPlainShellByte reports whether c stands for itself in an unquoted shell word.
func isPlainShellByte(c byte) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return true
	default:
		return strings.IndexByte("-_=.,/:@%+", c) >= 0
	}
}

// resolveRnRReasonAndDescription picks the highest-severity GKE fault-behavior label
// and joins exact description strings verbatim across one or more --fault-reasons flags.
func resolveRnRReasonAndDescription(reasons []faultReason) (string, string) {
	if len(reasons) == 0 {
		return "unspecified", ""
	}

	bestLabel := "unspecified"
	bestRank := -1
	descs := make([]string, 0, len(reasons))
	for _, r := range reasons {
		label := mapRnRBehaviorToGKELabel(r.behavior)
		if rank := behaviorSeverityRank(label); rank > bestRank {
			bestRank = rank
			bestLabel = label
		}
		if r.description != "" {
			descs = append(descs, r.description)
		}
	}
	return bestLabel, strings.Join(descs, "; ")
}

func behaviorSeverityRank(gkeBehavior string) int {
	switch gkeBehavior {
	case "unrecoverable_gpu_error":
		return 3
	case "sdc":
		return 2
	case "performance":
		return 1
	default:
		return 0
	}
}

// mapRnRBehaviorToGKELabel maps a GCE report-host-as-faulty behavior enum value
// to a GKE-accepted cloud.google.com/fault-behavior node label value.
func mapRnRBehaviorToGKELabel(behavior string) string {
	switch strings.ToUpper(strings.TrimSpace(behavior)) {
	case "UNRECOVERABLE_GPU_ERROR", "UNRECOVERABLE_ERROR", "CHIP_ERROR":
		// GKE's protect-node-rr-fault-behavior admission webhook rejects chip_error today.
		return "unrecoverable_gpu_error"
	case "PERFORMANCE":
		return "performance"
	case "SILENT_DATA_CORRUPTION":
		return "sdc"
	default:
		return "unspecified"
	}
}

// mapRecoveryAction translates a gpu-health-recovery recovery_guide.action_id value
// into the corresponding Kubernetes RemediationAction enum value. gpu-health-recovery's shipped spec recommends
// reboot-os, approve-emergent-maintenance, report-faulty-host and hold-node; it has no restart-workload
// action yet.
func mapRecoveryAction(actionID string) accelhealthv1alpha1.RemediationAction {
	switch strings.ToLower(strings.TrimSpace(actionID)) {
	case "reboot-os":
		return accelhealthv1alpha1.ActionRebootOS
	case "approve-emergent-maintenance":
		return accelhealthv1alpha1.ActionTriggerMaintenance
	case "report-faulty-host":
		return accelhealthv1alpha1.ActionReportAndRepair
	case "hold-node":
		return accelhealthv1alpha1.ActionHold
	case "restart-workload":
		return accelhealthv1alpha1.ActionRestartWorkload
	default:
		return ""
	}
}

// mapActionToGHR translates a Kubernetes RemediationAction value from recovery-state
// into the corresponding gpu-health-recovery --resume-after-recovery=<action> identifier.
// Note: ActionTriggerMaintenance, ActionReportAndRepair, and ActionHold are gpu-health-recovery's
// terminal actions (approve-emergent-maintenance, report-faulty-host, hold-node, marked
// TERMINAL_ESCALATION in health_recovery_spec.yaml): the recovery journey ends with them, and
// nothing is left to resume. Once the action is recorded as performed, the node runs plain
// gpu-health-recovery run (RESUME_ACTION=""), which starts a new journey.
func mapActionToGHR(action string) string {
	switch accelhealthv1alpha1.RemediationAction(strings.TrimSpace(action)) {
	case accelhealthv1alpha1.ActionRebootOS:
		return "reboot-os"
	case accelhealthv1alpha1.ActionRestartWorkload:
		return "restart-workload"
	default:
		return ""
	}
}

// appendUnique appends the trimmed val to dst if it is non-empty and not already present.
func appendUnique(dst []string, val string) []string {
	if v := strings.TrimSpace(val); v != "" && !slices.Contains(dst, v) {
		return append(dst, v)
	}
	return dst
}

// NodeIdentity is what gpu-health-recovery must be told about the node it runs on: it does not look
// anything up itself. The sidecar reads it from the Node and hands it to the check container in
// directive.env.
type NodeIdentity struct {
	// Platform is the gpu-health-recovery --platform value, such as "gb200".
	Platform string
	// InstanceName is the Compute Engine instance name of the node.
	InstanceName string
	// Zone is the Compute Engine zone of the node, such as "us-central1-b".
	Zone string
}

// Complete reports whether every value of the identity is known.
func (id NodeIdentity) Complete() bool {
	return id.Platform != "" && id.InstanceName != "" && id.Zone != ""
}

// identityValue matches the values NodeIdentity may hold: a Compute Engine resource name, which is a
// lowercase letter followed by lowercase letters, digits and hyphens. Platform names, instance names and
// zones all are one, and it keeps directive.env, which a shell sources, free of characters with a meaning
// to the shell.
var identityValue = regexp.MustCompile(`^[a-z]([-a-z0-9]{0,61}[a-z0-9])?$`)

// NodeIdentityFromNode derives the NodeIdentity of node:
//   - Platform is the cloud.google.com/gke-accelerator label without its "nvidia-" prefix, so
//     "nvidia-gb200" is "gb200";
//   - Zone and InstanceName come from spec.providerID, "gce://<project>/<zone>/<instance>".
//
// A value that is missing or is not a Compute Engine resource name is left empty. The cloud controller
// sets spec.providerID after the kubelet registers the Node, so a new Node can lack it for a moment.
func NodeIdentityFromNode(node *corev1.Node) NodeIdentity {
	if node == nil {
		return NodeIdentity{}
	}
	valid := func(value string) string {
		if identityValue.MatchString(value) {
			return value
		}
		return ""
	}
	var id NodeIdentity
	if accelerator := node.Labels[labelAccelerator]; accelerator != "" {
		id.Platform = valid(strings.TrimPrefix(accelerator, "nvidia-"))
	}
	if rest, ok := strings.CutPrefix(node.Spec.ProviderID, "gce://"); ok {
		if parts := strings.Split(rest, "/"); len(parts) == 3 {
			id.Zone, id.InstanceName = valid(parts[1]), valid(parts[2])
		}
	}
	return id
}

// ResolveNodeIdentity reads the Node named nodeName with reader and returns its NodeIdentity.
func ResolveNodeIdentity(ctx context.Context, reader client.Reader, nodeName string) (NodeIdentity, error) {
	var node corev1.Node
	if err := reader.Get(ctx, types.NamespacedName{Name: nodeName}, &node); err != nil {
		return NodeIdentity{}, fmt.Errorf("getting Node %q: %w", nodeName, err)
	}
	return NodeIdentityFromNode(&node), nil
}

// Config configures the Kubernetes Node Agent sidecar.
type Config struct {
	// Client reads and writes DiagnosticReport/<NodeName> and reads Node/<NodeName>.
	Client         client.Client
	NodeName       string
	DiagnosticName string
	VerdictFile    string
	DirectiveFile  string
	CurrentBootID  string
	PollInterval   time.Duration
}

// Agent watches the local verdict file and updates the node's DiagnosticReport CR,
// and syncs the node's recovery-state downlink and the node identity to directive.env.
type Agent struct {
	client         client.Client
	nodeName       string
	diagnosticName string
	verdictFile    string
	directiveFile  string
	currentBootID  string
	pollInterval   time.Duration
	lastVerdictRaw []byte

	// identity is read from the Node until it is complete; see resolveIdentity.
	identity         NodeIdentity
	identityRetry    time.Duration
	nextIdentityRead time.Time
	now              func() time.Time
}

// NewAgent validates cfg and returns a configured sidecar Agent.
func NewAgent(cfg Config) (*Agent, error) {
	if cfg.Client == nil {
		return nil, errors.New("k8s client is required")
	}
	nodeName := strings.TrimSpace(cfg.NodeName)
	if nodeName == "" {
		return nil, errors.New("nodeName is required")
	}
	diagName := strings.TrimSpace(cfg.DiagnosticName)
	if diagName == "" {
		return nil, errors.New("diagnosticName is required")
	}
	currentBootID := strings.TrimSpace(cfg.CurrentBootID)
	if currentBootID == "" {
		return nil, errors.New("currentBootID is required")
	}
	verdictFile := strings.TrimSpace(cfg.VerdictFile)
	if verdictFile == "" {
		verdictFile = DefaultVerdictFile
	}
	directiveFile := strings.TrimSpace(cfg.DirectiveFile)
	if directiveFile == "" {
		directiveFile = DefaultDirectiveFile
	}
	pollInterval := cfg.PollInterval
	if pollInterval <= 0 {
		pollInterval = DefaultPollInterval
	}
	return &Agent{
		client:         cfg.Client,
		nodeName:       nodeName,
		diagnosticName: diagName,
		verdictFile:    verdictFile,
		directiveFile:  directiveFile,
		currentBootID:  currentBootID,
		pollInterval:   pollInterval,
		now:            time.Now,
	}, nil
}

// Run periodically syncs directive.env and the local verdict file with DiagnosticReport/<nodeName>
// until ctx is canceled.
func (a *Agent) Run(ctx context.Context) error {
	if err := a.SyncDirective(ctx); err != nil {
		log.Printf("initial directive sync failed: %v", err)
	}
	if err := a.SyncVerdict(ctx); err != nil {
		log.Printf("initial verdict sync failed: %v", err)
	}
	ticker := time.NewTicker(a.pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := a.SyncVerdict(ctx); err != nil {
				log.Printf("verdict sync failed: %v", err)
			}
			if err := a.SyncDirective(ctx); err != nil {
				log.Printf("directive sync failed: %v", err)
			}
		}
	}
}

// SyncDirective evaluates DiagnosticReport/<nodeName> and writes directiveFile, the shell env file the check
// container sources before each run: RESUME_ACTION=<action>, then PLATFORM, INSTANCE_NAME and ZONE for
// the node identity values that are known (see resolveIdentity).
// When RecoveryRecommended=True and recovery-state's baselineBootID does not match currentBootID,
// SyncDirective holds off writing directiveFile so the diagnostic container waits after a reboot
// until the operator advances baselineBootID and records performedAction.
//
//gocyclo:ignore
func (a *Agent) SyncDirective(ctx context.Context) error {
	a.resolveIdentity(ctx)

	// 1. Fetch DiagnosticReport/<nodeName>; if missing or RecoveryRecommended != True, write empty RESUME_ACTION.
	var report accelhealthv1alpha1.DiagnosticReport
	err := a.client.Get(ctx, types.NamespacedName{Name: a.nodeName}, &report)
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("getting DiagnosticReport %q: %w", a.nodeName, err)
	}

	resumeAction := ""
	if err == nil {
		cond := meta.FindStatusCondition(report.Status.Conditions, accelhealthv1alpha1.ReportConditionRecoveryRecommended)
		if cond != nil && cond.Status == metav1.ConditionTrue {
			// 2. Enforce the post-reboot startup gate when recovery-state has a pre-reboot baselineBootID.
			if rawState := strings.TrimSpace(report.Annotations[AnnotationRecoveryState]); rawState != "" {
				var state RecoveryState
				if err := json.Unmarshal([]byte(rawState), &state); err != nil {
					return fmt.Errorf("unmarshaling %s annotation: %w", AnnotationRecoveryState, err)
				}
				if baseline := strings.TrimSpace(state.BaselineBootID); baseline != "" && !strings.EqualFold(baseline, a.currentBootID) {
					return nil
				}
				resumeAction = mapActionToGHR(state.PerformedAction)
			}
		}
	}

	// 3. Atomically write the directive to directiveFile, skipping disk writes when unchanged.
	desired := []byte(a.directive(resumeAction))
	if existing, readErr := os.ReadFile(a.directiveFile); readErr == nil && bytes.Equal(existing, desired) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(a.directiveFile), 0755); err != nil {
		return fmt.Errorf("creating directive directory for %q: %w", a.directiveFile, err)
	}
	tmpFile := a.directiveFile + ".tmp"
	if err := os.WriteFile(tmpFile, desired, 0644); err != nil {
		return fmt.Errorf("writing temporary directive file %q: %w", tmpFile, err)
	}
	if err := os.Rename(tmpFile, a.directiveFile); err != nil {
		return fmt.Errorf("renaming directive file %q to %q: %w", tmpFile, a.directiveFile, err)
	}
	return nil
}

// resolveIdentity reads the node identity from the Node until it is complete, waiting longer after each
// read that leaves it incomplete. A complete identity is final: none of its values changes while the Node
// exists. Until then directive.env has the values that are known, and the health check reports an error
// for a missing one.
func (a *Agent) resolveIdentity(ctx context.Context) {
	if a.identity.Complete() || a.now().Before(a.nextIdentityRead) {
		return
	}
	a.identityRetry = min(max(2*a.identityRetry, identityRetryMin), identityRetryMax)

	readCtx, cancel := context.WithTimeout(ctx, identityReadTimeout)
	defer cancel()
	identity, err := ResolveNodeIdentity(readCtx, a.client, a.nodeName)
	// The wait counts from the end of the read: a read that runs into identityReadTimeout would otherwise
	// use up the first waits, and the next read would follow it at once.
	a.nextIdentityRead = a.now().Add(a.identityRetry)
	if err != nil {
		log.Printf("reading the node identity failed, next attempt in %s: %v", a.identityRetry, err)
		return
	}
	a.identity = identity
	if !identity.Complete() {
		log.Printf("node identity %+v is incomplete, reading it again in %s", identity, a.identityRetry)
		return
	}
	log.Printf("node identity: %+v", identity)
}

// directive returns the content of directiveFile for resumeAction and the node identity. Every value is
// a gpu-health-recovery action ID from mapActionToGHR or a Compute Engine resource name, so the file is safe for a shell
// to source.
func (a *Agent) directive(resumeAction string) string {
	var b strings.Builder
	b.WriteString("RESUME_ACTION=" + resumeAction + "\n")
	for _, kv := range [][2]string{
		{"PLATFORM", a.identity.Platform},
		{"INSTANCE_NAME", a.identity.InstanceName},
		{"ZONE", a.identity.Zone},
	} {
		if identityValue.MatchString(kv[1]) {
			b.WriteString(kv[0] + "=" + kv[1] + "\n")
		}
	}
	return b.String()
}

// SyncVerdict reads the local verdict file and upserts the parsed result and RecoveryRecommended
// condition into DiagnosticReport/<nodeName>.
//
//gocyclo:ignore
func (a *Agent) SyncVerdict(ctx context.Context) error {
	// 1. Read the local verdict file and short-circuit when the payload on disk is unchanged
	//    and the node's DiagnosticReport still exists in the cache.
	raw, err := os.ReadFile(a.verdictFile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("reading verdict file %q: %w", a.verdictFile, err)
	}

	var report accelhealthv1alpha1.DiagnosticReport
	getErr := a.client.Get(ctx, types.NamespacedName{Name: a.nodeName}, &report)
	if getErr != nil && !apierrors.IsNotFound(getErr) {
		return fmt.Errorf("getting DiagnosticReport %q: %w", a.nodeName, getErr)
	}
	if a.lastVerdictRaw != nil && bytes.Equal(raw, a.lastVerdictRaw) && getErr == nil {
		return nil
	}

	record, cond, err := ParseVerdictToResult(a.nodeName, a.diagnosticName, raw)
	if err != nil {
		return err
	}

	// 2. Create the cluster-scoped DiagnosticReport CR for this node if it does not exist yet.
	if apierrors.IsNotFound(getErr) {
		report = accelhealthv1alpha1.DiagnosticReport{
			ObjectMeta: metav1.ObjectMeta{
				Name: a.nodeName,
			},
			Spec: accelhealthv1alpha1.DiagnosticReportSpec{
				Target: accelhealthv1alpha1.ReportTarget{
					NodeName: a.nodeName,
				},
			},
		}
		if err := a.client.Create(ctx, &report); err != nil {
			if !apierrors.IsAlreadyExists(err) {
				return fmt.Errorf("creating DiagnosticReport %q: %w", a.nodeName, err)
			}
			if err := a.client.Get(ctx, types.NamespacedName{Name: a.nodeName}, &report); err != nil {
				return fmt.Errorf("getting existing DiagnosticReport %q: %w", a.nodeName, err)
			}
		}
	}

	// 3. Upsert the DiagnosticResultRecord by DiagnosticName and update the RecoveryRecommended condition.
	//    A record older than the stored one is ignored, unless the stored one is the error of a run that
	//    produced no report: the report the tool prints again afterwards keeps the time of its own run,
	//    and it is the current verdict again.
	origStatus := report.Status.DeepCopy()
	found := false
	for i := range report.Status.Results {
		rec := &report.Status.Results[i]
		if rec.DiagnosticName == record.DiagnosticName {
			found = true
			older := !rec.LastRunTime.IsZero() && record.LastRunTime.Before(&rec.LastRunTime)
			replacesError := rec.ErrorCode == ErrorCodeCheckError && record.ErrorCode != ErrorCodeCheckError
			if older && !replacesError {
				a.lastVerdictRaw = raw
				return nil
			}
			*rec = record
			break
		}
	}
	if !found {
		report.Status.Results = append(report.Status.Results, record)
	}
	if cond != nil {
		c := *cond
		c.ObservedGeneration = report.Generation
		meta.SetStatusCondition(&report.Status.Conditions, c)
	}

	// 4. Persist status only when results or conditions changed.
	if !apiequality.Semantic.DeepEqual(origStatus, &report.Status) {
		if err := a.client.Status().Update(ctx, &report); err != nil {
			return fmt.Errorf("updating DiagnosticReport %q status: %w", a.nodeName, err)
		}
	}
	a.lastVerdictRaw = raw
	return nil
}
