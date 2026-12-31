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
	"log/slog"
	"time"

	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/plugin/api"
)

// ErrLocked means another gpu-health-recovery process holds the state lock.
var ErrLocked = errors.New("another gpu-health-recovery instance is running")

// ErrNoOpenJourney means ResumeAfterRecovery is set, but there's no usable open
// journey with a recovery step to check.
var ErrNoOpenJourney = errors.New("no open journey to resume; run without --resume-after-recovery to start a new check")

// ErrVerdictNotInSpec means ResumeAfterRecovery is set, but the open journey
// failed a verdict that the current spec no longer has (for example after a
// check was renamed), so Validation cannot pick the tests to rerun. The error
// wraps the verdict ID.
var ErrVerdictNotInSpec = errors.New("the open journey has a verdict that is no longer in the spec (this can happen after a spec update); run without --resume-after-recovery to start a new check")

// ErrAttemptCapReached means the journey already has AttemptCap attempts, so
// the run stops before calling Detection.
var ErrAttemptCapReached = errors.New("journey reached the attempt cap")

// AttemptCap is the most attempts (completed Detection to Validation runs)
// one journey can have. It is a safety net against runaway loops; reprinting
// the last report doesn't count.
const AttemptCap = 10

// Config configures an Orchestrator.
type Config struct {
	// StateDir holds the lock file, the open journey, and closed journeys.
	StateDir string
	// ResumeAfterRecovery is the action name from
	// --resume-after-recovery=<action>, the action ID from the last report
	// (for example reboot-os). It's empty on a new run. If it's the
	// last recommended action, the run continues the open journey at
	// Validation, or starts a new journey if that action was a terminal
	// escalation; otherwise the run reprints the last report.
	ResumeAfterRecovery string
	// Logger gets all logs. Nil discards them.
	Logger *slog.Logger
	// Spec is the HealthRecoverySpec. If it's nil, New loads SpecPath.
	Spec *HealthRecoverySpec
	// SpecPath is the HealthRecoverySpec YAML file to load when Spec is nil.
	// One of the two is required; the engine has no spec of its own.
	SpecPath string
	// Engines replaces stage engines, as in tests. Nil, or a nil field, means
	// New builds the real engine.
	Engines *Engines
	// BootIDFile is where New reads the boot ID, which changes on every reboot.
	// Empty means /proc/sys/kernel/random/boot_id. Tests fake a reboot by
	// rewriting the file.
	BootIDFile string
	// Platform is the platform Detection gets. New fails unless the spec lists
	// it in metadata.targetPlatform. The caller passes it; the engine does not
	// inspect the host.
	Platform string
	// TestPlugins resolves testRegistry[].plugin names for Detection. It is
	// required unless Engines.Detection is set. main passes a
	// NewTestPluginDirResolver over --plugin-dir.
	TestPlugins api.TestPluginResolver
	// PluginDir is the directory holding the recovery plugin binaries named in
	// recoveryActionRegistry. It is required unless Engines.Recovery is set:
	// Recovery resolves every registered action at construction and New
	// fails with ErrPluginUnavailable, naming the action and the plugin, if
	// PluginDir is empty or any plugin cannot be resolved, so a misconfigured
	// node is reported before a journey starts.
	PluginDir string
	// PluginTimeout bounds one recovery plugin execution when PluginDir is set.
	// Zero uses the plugin runner's default timeout (30s).
	PluginTimeout time.Duration
	// LogDir is where Recovery.Execute writes journey logs
	// (<log-dir>/journey_logs/<journey_id>/history_journey.json) for actions
	// that request them. Empty means DefaultLogDir. It must be separate from
	// StateDir.
	LogDir string
	// Node identifies this node to recovery plugins. New fills an empty BootID
	// from BootIDFile and does not check the other fields: the caller must set
	// InstanceName and Zone, which the recovery plugin request requires.
	Node api.NodeIdentity
}

// Engines are the stage engines the orchestrator calls.
type Engines struct {
	Detection  DetectionEngine
	Diagnostic DiagnosticEngine
	Recovery   RecoveryEngine
	Validation ValidationEngine
}

// DetectionEngine runs the test suites and reports overall health.
type DetectionEngine interface {
	RunTestSuite(ctx context.Context, req DetectionRequest) (*DetectionResult, error)
}

// DiagnosticEngine works out which GPU or node each failure comes from.
type DiagnosticEngine interface {
	Attribute(ctx context.Context, req DiagnosticRequest) (*DiagnosticResult, error)
}

// RecoveryEngine picks the next recovery step (Plan), then builds the command
// for the customer to run (Execute).
type RecoveryEngine interface {
	Plan(ctx context.Context, req RecoveryPlanRequest) (*RecoveryResult, error)
	Execute(ctx context.Context, req RecoveryExecuteRequest) (*RecoveryResult, error)
}

// ValidationEngine picks the suites to check on resume, and builds the report
// at the end of each run.
type ValidationEngine interface {
	Validate(ctx context.Context, req ValidationRequest) (*ValidationResult, error)
}

// Entity identifies a hardware target on the host. Exactly one of Node or GPU is set.
type Entity struct {
	Node *NodeRef `json:"node,omitempty"`
	GPU  *GPURef  `json:"gpu,omitempty"`
}

// NodeRef identifies the node itself.
type NodeRef struct{}

// GPURef identifies a single GPU on the host by its UUID.
type GPURef struct {
	UUID string `json:"uuid"`
}

// HealthStatus is the overall health status from a Detection run.
type HealthStatus string

// HealthStatus values.
const (
	Healthy   HealthStatus = "HEALTHY"
	Unhealthy HealthStatus = "UNHEALTHY"
)

// DetectionRequest is the input to the Detection Engine.
type DetectionRequest struct {
	SuiteIDs []string `json:"suite_ids"` // From YAML testSuites (e.g., "passive-suite")
}

// DetectionResult is the output of the Detection Engine. Status is Unhealthy
// when at least one check failed, even if other checks have no result.
type DetectionResult struct {
	Status HealthStatus `json:"status"`          // HEALTHY | UNHEALTHY
	Tests  []TestResult `json:"tests,omitempty"` // One per test in the suites that ran.
}

// TestResult is what one test from testRegistry produced: the plugin's raw
// output and every check Detection evaluated from it.
type TestResult struct {
	TestID string `json:"test_id"` // e.g., "dsx-hv-passive-check"
	// PluginVersion is stamped at build time, e.g. "nvhv-check-runner v0.1.0 (commit 1a2b3c4)".
	PluginVersion string `json:"plugin_version,omitempty"`
	// Error explains why the test didn't finish.
	Error string `json:"error,omitempty"`
	// RawOutput holds unmodified plugin output for reports and escalations.
	RawOutput string `json:"raw_output,omitempty"`
	// Checks holds every check that ran, one per check ID and entity.
	Checks []CheckResult `json:"checks,omitempty"`
}

// CheckStatus is the result of evaluating one check on one entity.
type CheckStatus string

// CheckStatus values.
const (
	CheckPass CheckStatus = "PASS"
	CheckFail CheckStatus = "FAIL"
	// CheckNoResult means evaluation could not finish; see CheckResult.Error.
	CheckNoResult CheckStatus = "NO_RESULT"
)

// CheckResult is one check evaluated by Detection on one entity.
type CheckResult struct {
	Entity  Entity      `json:"entity"`
	CheckID string      `json:"check_id"` // e.g., "gpu_xid_79"
	Result  CheckStatus `json:"result"`   // PASS | FAIL | NO_RESULT
	// Values holds raw plugin metrics, e.g. {"count": 1}.
	Values map[string]any `json:"values,omitempty"`
	// Error is set when Result is NO_RESULT.
	Error string `json:"error,omitempty"`
	// Messages holds the tool's explanation for reports and escalations only;
	// never used to decide Result.
	Messages []string `json:"messages,omitempty"`
}

// DiagnosticRequest is the input to the Diagnostic Engine.
type DiagnosticRequest struct {
	DetectionResult DetectionResult `json:"detection_result"`
}

// DiagnosticResult is the output of the Diagnostic Engine: one verdict per
// entity with a failing check.
type DiagnosticResult struct {
	// Verdicts lists the node first, then each GPU in the order of its first
	// failing check in the DetectionResult.
	Verdicts []DiagnosisVerdict `json:"verdicts"`
}

// DiagnosisVerdict attributes failures to a target entity.
type DiagnosisVerdict struct {
	Target Entity `json:"target"`
	// Unique, sorted verdict names from attributionRules for this entity.
	Failures []string `json:"failures"` // e.g., ["gpu_xid_79", "gpu_xid_95"]
}

// RecoveryPlanRequest is the input to Recovery.Plan.
type RecoveryPlanRequest struct {
	DiagnosticHistory DiagnosticHistory `json:"diagnostic_history"`
	RecoveryHistory   RecoveryHistory   `json:"recovery_history"`
}

// RecoveryExecuteRequest is the input to Recovery.Execute.
type RecoveryExecuteRequest struct {
	Plan              RecoveryResult    `json:"plan"`
	DetectionHistory  DetectionHistory  `json:"detection_history"`
	DiagnosticHistory DiagnosticHistory `json:"diagnostic_history"`
	RecoveryHistory   RecoveryHistory   `json:"recovery_history"`
	ValidationHistory ValidationHistory `json:"validation_history"`
}

// RecoveryOutcome tells the Orchestrator what happens to the journey after the
// planned action. Recovery derives it from the chosen action's lifecycle in the
// recoveryActionRegistry: TERMINAL_ESCALATION maps to TerminalEscalation, every
// other lifecycle maps to ResumeAfterAction.
type RecoveryOutcome string

// RecoveryOutcome values.
const (
	// ResumeAfterAction keeps the journey open: the customer runs the command
	// and re-runs the tool afterwards to validate.
	ResumeAfterAction RecoveryOutcome = "RESUME_AFTER_ACTION"
	// TerminalEscalation hands the node off (for example to a repair or
	// maintenance workflow) and no retest follows. The journey stays open
	// until a plain run or a resume with that action archives it.
	TerminalEscalation RecoveryOutcome = "TERMINAL_ESCALATION"
)

// RecoveryResult is the output of Recovery.Plan and Recovery.Execute.
//
// Plan fills Outcome, ActionType and Targets and leaves Command and Message
// empty. Execute returns Plan's result unchanged except for Command and
// Message. A result never describes "no action": when no untried step remains,
// Plan returns ErrLadderExhausted instead of a result.
type RecoveryResult struct {
	Outcome    RecoveryOutcome `json:"outcome"`
	ActionType string          `json:"action_type"` // Action ID from recoveryActionRegistry, e.g., "reboot-os".
	// Targets lists the entities the action applies to. Only the node is a
	// target today, even when the failing checks are attributed to GPUs.
	Targets []Entity `json:"targets,omitempty"`
	// Command is the recovery command for the customer to run. It is always
	// empty from Plan() and set by Execute() from the action's plugin.
	Command string `json:"command,omitempty"`
	// Message is optional free text for the customer that accompanies
	// Command. It is always empty from Plan() and copied by Execute() from the
	// action's plugin, which may return none.
	Message string `json:"message,omitempty"`
}

// ValidationRequest is the input to the Validation Engine.
type ValidationRequest struct {
	DetectionHistory  DetectionHistory  `json:"detection_history"`
	DiagnosticHistory DiagnosticHistory `json:"diagnostic_history"`
	RecoveryHistory   RecoveryHistory   `json:"recovery_history"`
	RecoveryResult    *RecoveryResult   `json:"recovery_result,omitempty"` // Output from Recovery.Execute in this pass, if run
	Status            HealthStatus      `json:"status,omitempty"`          // Latest Detection status in this pass; empty on resume entry
}

// Decision is what the Validation Engine wants the Orchestrator to do next.
type Decision string

// Decision values.
const (
	TriggerRetest     Decision = "TRIGGER_RETEST"       // Orchestrator runs Detection next. Only allowed at the start of a resume.
	EmitReportAndExit Decision = "EMIT_REPORT_AND_EXIT" // Emits final SummaryReport and exits
)

// ValidationResult is the output of the Validation Engine.
type ValidationResult struct {
	Decision           Decision       `json:"decision"`
	ValidationSuiteIDs []string       `json:"validation_suite_ids,omitempty"` // Suites to run on retest (e.g., ["passive-suite"])
	SummaryReport      *SummaryReport `json:"summary_report,omitempty"`       // Populated when Decision != TRIGGER_RETEST
}

// ReportType classifies the final summary report.
type ReportType string

// ReportType values.
const (
	PassReport     ReportType = "PASS_REPORT"
	RecoveryReport ReportType = "RECOVERY_REPORT"
)

// JourneyStatus tells the customer whether the journey is still open. It
// follows the orchestrator's journey state and doesn't drive it: only a pass
// ends a journey, so it is OPEN after any recommended action, a terminal
// escalation included.
type JourneyStatus string

// JourneyStatus values.
const (
	// JourneyOpen means a recovery action was recommended, resumable or
	// terminal; the journey stays open until the next run.
	JourneyOpen JourneyStatus = "OPEN"
	// JourneyClosed means the node passed and the journey has ended.
	JourneyClosed JourneyStatus = "CLOSED"
)

// SummaryReportSchemaVersion is the schema_version of every SummaryReport. It
// names the major version of spec/schema/summary_report.v1.schema.json.
const SummaryReportSchemaVersion = "v1"

// SummaryReport is the customer-facing report emitted at the end of a run.
// RecoveryGuide is set only for a RECOVERY_REPORT. Validation sets
// SchemaVersion and leaves Timestamp and JourneyID empty; the orchestrator
// stamps those two.
type SummaryReport struct {
	// Serialization rule (spec/schema/summary_report.v1.schema.json): scalar
	// fields are always emitted, even when "" or 0; pointer and list fields
	// are omitted when nil or empty. Struct field order is the JSON key order
	// and is part of the golden files.
	SchemaVersion string        `json:"schema_version"` // Always SummaryReportSchemaVersion.
	Timestamp     string        `json:"timestamp"`      // Set by the orchestrator; "" in Validation's output.
	JourneyID     string        `json:"journey_id"`     // Set by the orchestrator; "" in Validation's output.
	ReportType    ReportType    `json:"report_type"`
	JourneyStatus JourneyStatus `json:"journey_status"` // OPEN | CLOSED, for the customer.
	// LatestDetectionResult summarizes this pass's Detection run: status,
	// counts, and the failing and not-run checks only.
	LatestDetectionResult  *DetectionReportSummary `json:"latest_detection_result,omitempty"`
	LatestDiagnosticResult *DiagnosticResult       `json:"latest_diagnostic_result,omitempty"`
	// RecoveryGuide has the recovery command for the customer to run.
	RecoveryGuide *RecoveryGuide `json:"recovery_guide,omitempty"`
}

// RecoveryGuide tells the customer how to run the recommended recovery action.
type RecoveryGuide struct {
	ActionID                    string   `json:"action_id"` // Action ID from recoveryActionRegistry, e.g., "reboot-os".
	Targets                     []Entity `json:"targets,omitempty"`
	RecoveryCommand             string   `json:"recovery_command"`                          // Always set (scalar: emitted even when "").
	NextValidationSuiteOnReturn []string `json:"next_validation_suite_on_return,omitempty"` // Only when Outcome is RESUME_AFTER_ACTION.
	CustomerMessage             string   `json:"customer_message"`                          // Always set (scalar: emitted even when "").
}

// DetectionReportSummary is the customer-facing summary of a Detection run.
// Field order is the JSON key order (see SummaryReport).
type DetectionReportSummary struct {
	Status        HealthStatus      `json:"status"`
	PassCount     int               `json:"pass_count"`
	NoResultCount int               `json:"no_result_count"`
	FailCount     int               `json:"fail_count"`
	FailedChecks  []TestCheckDetail `json:"failed_checks,omitempty"`  // Result == FAIL only; omitted when none.
	NotRunChecks  []TestCheckDetail `json:"not_run_checks,omitempty"` // Result == NO_RESULT only; omitted when none.
}

// TestCheckDetail groups the checks of one test that did not pass: the
// failing ones under FailedChecks, the NO_RESULT ones under NotRunChecks.
type TestCheckDetail struct {
	TestID string        `json:"test_id"` // e.g., "dsx-hv-passive-check"
	Checks []CheckResult `json:"checks"`  // Entity, CheckID, Result, Values, Messages, and Error for NO_RESULT.
}

// DetectionHistory holds the persisted detection_history.json state for a journey.
type DetectionHistory struct {
	SchemaVersion uint32         `json:"schema_version"`
	JourneyID     string         `json:"journey_id"`
	Runs          []DetectionRun `json:"runs"`
}

// DetectionRun records a single detection pass within a journey.
type DetectionRun struct {
	Attempt   uint32 `json:"attempt"`
	Timestamp string `json:"timestamp"`
	// SuiteIDs are the suites this pass ran: every suite in the spec on a new
	// run, or the ones Validation picked on a resume.
	SuiteIDs []string        `json:"suite_ids,omitempty"`
	Result   DetectionResult `json:"result"`
}

// DiagnosticHistory holds the persisted diagnostic_history.json state for a journey.
type DiagnosticHistory struct {
	SchemaVersion uint32          `json:"schema_version"`
	JourneyID     string          `json:"journey_id"`
	Runs          []DiagnosticRun `json:"runs"`
}

// DiagnosticRun records a single diagnostic pass within a journey.
type DiagnosticRun struct {
	Attempt   uint32           `json:"attempt"`
	Timestamp string           `json:"timestamp"`
	Result    DiagnosticResult `json:"result"`
}

// RecoveryHistory holds the persisted recovery_history.json state for a journey.
type RecoveryHistory struct {
	SchemaVersion uint32        `json:"schema_version"`
	JourneyID     string        `json:"journey_id"`
	Runs          []RecoveryRun `json:"runs"`
}

// RecoveryRun records a single recovery attempt within a journey.
type RecoveryRun struct {
	Attempt   uint32 `json:"attempt"`
	Timestamp string `json:"timestamp"`
	// BootID is the boot the action was recommended on, to tell whether a
	// recommended reboot happened.
	BootID string         `json:"boot_id"`
	Result RecoveryResult `json:"result"`
}

// ValidationHistory holds the persisted validation_history.json state for a journey.
type ValidationHistory struct {
	SchemaVersion uint32          `json:"schema_version"`
	JourneyID     string          `json:"journey_id"`
	Runs          []ValidationRun `json:"runs"`
}

// ValidationRun records a single validation pass within a journey.
type ValidationRun struct {
	Attempt   uint32           `json:"attempt"`
	Timestamp string           `json:"timestamp"`
	Result    ValidationResult `json:"result"`
}

// JourneyLog is the file Recovery.Execute writes to
// <log-dir>/journey_logs/<journey_id>/history_journey.json for an action with
// requireJourneyContext: true: the request's four histories in one document,
// for plugins that package logs. It is a log, not state: the orchestrator
// never reads it and the engine never deletes it.
type JourneyLog struct {
	Detection  DetectionHistory  `json:"detection_history"`
	Diagnostic DiagnosticHistory `json:"diagnostic_history"`
	Recovery   RecoveryHistory   `json:"recovery_history"`
	Validation ValidationHistory `json:"validation_history"`
}

// Journey aggregates all stage histories for a single node incident journey.
type Journey struct {
	JourneyID  string             `json:"journey_id"`
	Detection  *DetectionHistory  `json:"detection,omitempty"`
	Diagnostic *DiagnosticHistory `json:"diagnostic,omitempty"`
	Recovery   *RecoveryHistory   `json:"recovery,omitempty"`
	Validation *ValidationHistory `json:"validation,omitempty"`
}
