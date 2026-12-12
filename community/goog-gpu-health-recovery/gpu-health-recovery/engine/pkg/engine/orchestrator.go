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

// Package engine coordinates the GPU health check and recovery stages.
package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"slices"
	"time"
)

// Orchestrator calls the stage engines and decides which one runs next.
type Orchestrator struct {
	state        stateDir
	resumeAction string // From --resume-after-recovery. Empty on a new run.
	logger       *slog.Logger
	spec         *HealthRecoverySpec
	bootID       string // Boot this run is on. It changes on every reboot.

	detection  DetectionEngine
	diagnostic DiagnosticEngine
	recovery   RecoveryEngine
	validation ValidationEngine
}

// New returns an Orchestrator. It loads the spec, reads the boot ID, and
// creates the engines.
func New(cfg Config) (*Orchestrator, error) {
	o := &Orchestrator{
		state:        stateDir(cfg.StateDir),
		resumeAction: cfg.ResumeAfterRecovery,
		logger:       cfg.Logger,
	}
	if o.logger == nil {
		o.logger = slog.New(slog.DiscardHandler)
	}
	spec, err := loadAndValidateSpec(cfg, o.logger)
	if err != nil {
		return nil, err
	}
	o.spec = spec
	if o.bootID, err = readBootID(cmp.Or(cfg.BootIDFile, bootIDFile)); err != nil {
		o.logger.Warn("couldn't read boot ID", "err", err)
	}
	o.diagnostic = NewDiagnostic(o.spec)
	o.validation = NewValidation(o.spec)
	o.applyEngineOverrides(cfg.Engines)
	if err := o.initRecovery(cfg); err != nil {
		return nil, err
	}
	if o.detection == nil {
		// Detection checks its spec sections and resolves every test plugin,
		// so a bad spec or a missing plugin fails here, before any run.
		det, err := NewDetection(o.spec, cfg.Platform, cfg.TestPlugins, WithLogger(o.logger))
		if err != nil {
			return nil, err
		}
		o.detection = det
	}
	return o, nil
}

func loadAndValidateSpec(cfg Config, logger *slog.Logger) (*HealthRecoverySpec, error) {
	var spec *HealthRecoverySpec
	var err error
	switch {
	case cfg.Spec != nil:
		spec = cfg.Spec
		if err := spec.Validate(); err != nil {
			return nil, err
		}
	case cfg.SpecPath == "":
		return nil, errors.New("no spec: set Config.Spec or Config.SpecPath")
	default:
		if spec, err = LoadSpec(cfg.SpecPath); err != nil {
			return nil, fmt.Errorf("loading spec %s: %w", cfg.SpecPath, err)
		}
		logger.Info("using spec", "path", cfg.SpecPath)
	}
	if len(spec.TestSuites) == 0 {
		return nil, errors.New("spec has no testSuites")
	}
	if !slices.Contains(spec.Metadata.TargetPlatform, cfg.Platform) {
		return nil, fmt.Errorf("unsupported Config.Platform %q: the spec's metadata.targetPlatform lists %q", cfg.Platform, spec.Metadata.TargetPlatform)
	}
	return spec, nil
}

func (o *Orchestrator) applyEngineOverrides(e *Engines) {
	if e == nil {
		return
	}
	if e.Detection != nil {
		o.detection = e.Detection
	}
	if e.Diagnostic != nil {
		o.diagnostic = e.Diagnostic
	}
	if e.Recovery != nil {
		o.recovery = e.Recovery
	}
	if e.Validation != nil {
		o.validation = e.Validation
	}
}

func (o *Orchestrator) initRecovery(cfg Config) error {
	if o.recovery != nil {
		return nil
	}
	// Recovery checks its own spec sections and resolves every action's
	// plugin here; a defect fails the run before any engine runs.
	node := cfg.Node
	if node.BootID == "" {
		node.BootID = o.bootID
	}
	rec, err := NewRecovery(
		o.spec,
		cfg.PluginDir,
		WithPluginTimeout(cfg.PluginTimeout),
		WithLogDir(cmp.Or(cfg.LogDir, DefaultLogDir)),
		WithNodeIdentity(node),
		WithLogger(o.logger),
	)
	if err != nil {
		return fmt.Errorf("recovery: %w", err)
	}
	o.recovery = rec
	return nil
}

// Run does one health check and recovery pass and returns Validation's report.
// It saves the journey's history before it returns. If ResumeAfterRecovery
// isn't the last recommended action, it returns the last report again and runs
// no engine. If it is, and that action was a terminal escalation, it archives
// the journey and starts a new one, as a run without ResumeAfterRecovery does.
// It returns ErrLocked if another run holds the state lock,
// ErrNoOpenJourney if ResumeAfterRecovery is set but there's no usable open
// journey with a recovery step to check, and ErrAttemptCapReached if the
// journey already has AttemptCap attempts when Detection would run.
func (o *Orchestrator) Run(ctx context.Context) (report *SummaryReport, err error) {
	// A panic in an engine becomes an error, so the tool still prints JSON.
	defer func() {
		if r := recover(); r != nil {
			o.logger.Error("run panicked", "panic", r, "stack", string(debug.Stack()))
			report, err = nil, fmt.Errorf("panic: %v", r)
		}
	}()
	// Checked first, so a cancelled run leaves the state directory as it is.
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("stopped before opening the journey: %w", err)
	}
	unlock, err := o.state.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	o.logger.Debug("using state directory", "path", string(o.state))

	j, start, err := o.openJourney()
	if err != nil {
		return nil, err
	}
	if start == "" {
		return lastReport(j)
	}
	// A new journey checks every suite. On resume, Validation picks the suites.
	st := &runState{journey: j, attempt: j.lastAttempt(), suiteIDs: o.spec.suiteIDs()}
	report, err = o.runStages(ctx, start, st)
	if err != nil {
		return nil, err
	}
	// The report is already saved, so if archiving fails a later run retries it.
	_, _ = o.closeIfDone(j, false)
	o.logger.Info("health check finished", "report_type", string(report.ReportType))
	return report, nil
}

// openJourney returns the journey for this run and the stage it starts at. The
// stage is empty when the run only reprints the journey's last report.
func (o *Orchestrator) openJourney() (*Journey, stage, error) {
	j, err := o.state.loadJourney()
	if o.resumeAction != "" {
		return o.resumeJourney(j, err)
	}
	j, err = o.newJourney(j, err)
	return j, stageDetection, err
}

// resumeJourney applies the resume rules to the open journey. It leaves bad or
// incompatible history untouched and returns ErrNoOpenJourney, also when the
// journey has already ended or has no recovery step to check. If
// ResumeAfterRecovery isn't the last recommended action, it returns no stage
// and writes nothing.
func (o *Orchestrator) resumeJourney(j *Journey, err error) (*Journey, stage, error) {
	if err := checkResumeLoad(j, err); err != nil {
		return nil, "", err
	}
	unfinished := j.dropUnfinished()
	if closed, _ := o.closeIfDone(j, true); closed {
		return nil, "", ErrNoOpenJourney
	}
	if len(j.Recovery.Runs) == 0 {
		return nil, "", ErrNoOpenJourney
	}
	step := j.Recovery.Runs[len(j.Recovery.Runs)-1]
	if step.Result.ActionType != o.resumeAction {
		o.logger.Warn("not the last recommended action; reprinting last report", "journey_id", j.JourneyID, "action", o.resumeAction, "last_action", step.Result.ActionType)
		return j, "", nil
	}
	switch step.Result.Outcome {
	case TerminalEscalation:
		// The node was handed off, so there's nothing to retest. Archive the
		// files as found and start over like a new run.
		if err := o.state.archive(j.JourneyID); err != nil {
			return nil, "", err
		}
		o.logger.Info("archived journey after terminal escalation", "journey_id", j.JourneyID, "action", step.Result.ActionType)
		j, err = o.newJourney(nil, nil)
		return j, stageDetection, err
	case ResumeAfterAction:
	default:
		return nil, "", fmt.Errorf("%w: recovery step has unknown outcome %q", ErrNoOpenJourney, step.Result.Outcome)
	}
	// Wipe the unfinished attempt from disk too. A passing resume rewrites only
	// the Detection and Validation files, so stale Diagnostic and Recovery
	// records would otherwise survive.
	if unfinished {
		if err := o.state.saveAll(j); err != nil {
			return nil, "", err
		}
	}
	o.warnIfBootIDUnchanged(j.JourneyID, step)
	o.logger.Info("resuming journey", "journey_id", j.JourneyID)
	return j, stageValidation, nil
}

func checkResumeLoad(j *Journey, err error) error {
	var bad *badStateError
	switch {
	case errors.As(err, &bad):
		return fmt.Errorf("%w: %v", ErrNoOpenJourney, bad)
	case err != nil:
		return err
	case j == nil:
		return ErrNoOpenJourney
	default:
		return nil
	}
}

func (o *Orchestrator) warnIfBootIDUnchanged(journeyID string, step RecoveryRun) {
	// An unreadable boot ID is saved as "", so two of them don't mean no reboot.
	if a, _ := o.spec.RecoveryAction(step.Result.ActionType); a.Lifecycle == LifecycleResumeAfterAction && o.bootID != "" && step.BootID == o.bootID {
		o.logger.Warn("boot ID hasn't changed since the action was recommended", "journey_id", journeyID, "action", step.Result.ActionType, "boot_id", o.bootID)
	}
}

// newJourney archives any open journey, readable or not, and starts a new one.
func (o *Orchestrator) newJourney(j *Journey, err error) (*Journey, error) {
	var bad *badStateError
	switch {
	case errors.As(err, &bad):
		o.logger.Warn("archiving unreadable journey", "journey_id", bad.journeyID, "err", err)
		if err := o.state.archive(bad.journeyID); err != nil {
			return nil, err
		}
	case err != nil:
		return nil, err
	case j != nil:
		// The archive keeps the files as found, unfinished records included.
		closed, err := o.closeIfDone(j, true)
		if err != nil {
			return nil, err
		}
		if !closed {
			o.logger.Warn("archiving previous journey", "journey_id", j.JourneyID)
			if err := o.state.archive(j.JourneyID); err != nil {
				return nil, err
			}
		}
	}
	j, err = o.state.startJourney()
	if err != nil {
		return nil, err
	}
	o.logger.Info("journey started", "journey_id", j.JourneyID)
	return j, nil
}

// closeIfDone archives the journey if it has ended, and reports whether it had.
// leftover means the journey was found closed at the start of a run, so its
// earlier archive must have failed; that is logged as a warning. It returns the
// archive error, if any; the caller decides whether that's fatal.
func (o *Orchestrator) closeIfDone(j *Journey, leftover bool) (closed bool, err error) {
	reason := o.closedReason(j)
	if reason == "" {
		return false, nil
	}
	if err := o.state.archive(j.JourneyID); err != nil {
		o.logger.Warn("couldn't archive closed journey", "journey_id", j.JourneyID, "err", err)
		return true, err
	}
	if leftover {
		o.logger.Warn("archived closed journey left by an earlier run", "journey_id", j.JourneyID, "reason", reason)
	} else {
		o.logger.Info("journey closed", "journey_id", j.JourneyID, "reason", reason)
	}
	return true, nil
}

// lastReport returns the last saved report, for a resume that names another
// action.
func lastReport(j *Journey) (*SummaryReport, error) {
	n := len(j.Validation.Runs)
	if n == 0 {
		return nil, fmt.Errorf("%w: no report saved yet", ErrNoOpenJourney)
	}
	report := j.Validation.Runs[n-1].Result.SummaryReport
	if report == nil {
		return nil, fmt.Errorf("%w: last run saved no report", ErrNoOpenJourney)
	}
	return report, nil
}

// closedReason returns why the saved journey ended, or "". Only a pass ends
// it. A recommended action keeps it open, a terminal escalation included: the
// next run or a resume with that action archives it.
func (o *Orchestrator) closedReason(j *Journey) string {
	reports := j.Validation.Runs
	if len(reports) == 0 {
		return ""
	}
	if r := reports[len(reports)-1].Result.SummaryReport; r != nil && r.ReportType == PassReport {
		return "pass"
	}
	return ""
}

// completedAttempts returns how many attempts (Detection to Validation runs
// with a saved report) the journey has. Reprinting the last report adds none.
func completedAttempts(j *Journey) int {
	return len(j.Validation.Runs)
}

// stage is one step of a run.
type stage string

const (
	stageDetection  stage = "detection"
	stageDiagnostic stage = "diagnostic"
	stageRecovery   stage = "recovery"
	stageValidation stage = "validation"
)

// runState is what one run keeps in memory and passes between stages.
type runState struct {
	journey   *Journey
	attempt   uint32           // Number of this run in the journey, set when Detection runs.
	suiteIDs  []string         // Suites for Detection.
	detection *DetectionResult // Detection result of this run. Nil on resume until Detection runs.
	step      *RecoveryResult  // Recovery step of this run.
}

// runStages runs one stage at a time, beginning with the start stage, until
// Validation returns the final report. An engine error or a cancelled ctx stops
// the run.
func (o *Orchestrator) runStages(ctx context.Context, start stage, st *runState) (*SummaryReport, error) {
	current := start
	for {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("stopped before %s: %w", current, err)
		}
		var err error
		switch current {
		case stageDetection:
			current, err = o.runDetectionStage(ctx, st)
		case stageDiagnostic:
			current, err = o.runDiagnosticStage(ctx, st)
		case stageRecovery:
			current, err = o.runRecoveryStage(ctx, st)
		case stageValidation:
			var report *SummaryReport
			report, current, err = o.runValidationStage(ctx, st)
			if report != nil {
				return report, nil
			}
		default:
			return nil, fmt.Errorf("unknown stage %q", current)
		}
		if err != nil {
			return nil, err
		}
	}
}

func (o *Orchestrator) runDetectionStage(ctx context.Context, st *runState) (stage, error) {
	j := st.journey
	if n := completedAttempts(j); n >= AttemptCap {
		return "", fmt.Errorf("%w: journey has %d attempts", ErrAttemptCapReached, n)
	}
	st.attempt++
	o.logger.Info("running detection", "attempt", st.attempt, "suites", st.suiteIDs)
	res, err := o.detection.RunTestSuite(ctx, DetectionRequest{SuiteIDs: st.suiteIDs})
	if err != nil {
		return "", fmt.Errorf("detection: %w", err)
	}
	o.logger.Info("detection finished", "status", string(res.Status))
	st.detection = res
	j.Detection.Runs = append(j.Detection.Runs, DetectionRun{Attempt: st.attempt, Timestamp: timestamp(), SuiteIDs: st.suiteIDs, Result: *res})
	if err := o.state.save(detectionFile, j.Detection); err != nil {
		return "", err
	}
	switch res.Status {
	case Unhealthy:
		return stageDiagnostic, nil
	case Healthy:
		return stageValidation, nil
	default:
		return "", fmt.Errorf("detection returned unknown status %q", res.Status)
	}
}

func (o *Orchestrator) runDiagnosticStage(ctx context.Context, st *runState) (stage, error) {
	j := st.journey
	o.logger.Info("running diagnostic")
	res, err := o.diagnostic.Attribute(ctx, DiagnosticRequest{DetectionResult: *st.detection})
	if err != nil {
		return "", fmt.Errorf("diagnostic: %w", err)
	}
	o.logger.Info("diagnostic finished", "failing_entities", len(res.Verdicts))
	// Detection found a failure, so some entity must be at fault.
	if len(res.Verdicts) == 0 {
		return "", errors.New("diagnostic: no failing entity")
	}
	j.Diagnostic.Runs = append(j.Diagnostic.Runs, DiagnosticRun{Attempt: st.attempt, Timestamp: timestamp(), Result: *res})
	if err := o.state.save(diagnosticFile, j.Diagnostic); err != nil {
		return "", err
	}
	return stageRecovery, nil
}

func (o *Orchestrator) runRecoveryStage(ctx context.Context, st *runState) (stage, error) {
	j := st.journey
	o.logger.Info("running recovery")
	plan, err := o.recovery.Plan(ctx, RecoveryPlanRequest{DiagnosticHistory: *j.Diagnostic, RecoveryHistory: *j.Recovery})
	if err != nil {
		return "", fmt.Errorf("recovery: planning: %w", err)
	}
	o.logger.Debug("recovery planned", "action", plan.ActionType)
	// Check the plan before Execute turns it into a command.
	switch {
	case plan.Outcome != ResumeAfterAction && plan.Outcome != TerminalEscalation:
		return "", fmt.Errorf("recovery: unknown outcome %q", plan.Outcome)
	case plan.ActionType == "":
		return "", errors.New("recovery: plan has no action")
	}
	res, err := o.recovery.Execute(ctx, RecoveryExecuteRequest{
		Plan:              *plan,
		DetectionHistory:  *j.Detection,
		DiagnosticHistory: *j.Diagnostic,
		RecoveryHistory:   *j.Recovery,
		ValidationHistory: *j.Validation,
	})
	if err != nil {
		return "", fmt.Errorf("executing recovery step: %w", err)
	}
	if res.Command == "" {
		return "", fmt.Errorf("recovery: action %q has no command", res.ActionType)
	}
	// Saved with the report. If a crash comes in between, the next load drops it.
	j.Recovery.Runs = append(j.Recovery.Runs, RecoveryRun{Attempt: st.attempt, Timestamp: timestamp(), BootID: o.bootID, Result: *res})
	st.step = res
	o.logger.Info("recovery step recommended", "action", res.ActionType, "command", res.Command)
	return stageValidation, nil
}

func (o *Orchestrator) runValidationStage(ctx context.Context, st *runState) (*SummaryReport, stage, error) {
	j := st.journey
	o.logger.Info("running validation")
	var status HealthStatus // Empty on resume, before Detection runs.
	if st.detection != nil {
		status = st.detection.Status
	}
	res, err := o.validation.Validate(ctx, ValidationRequest{
		DetectionHistory:  *j.Detection,
		DiagnosticHistory: *j.Diagnostic,
		RecoveryHistory:   *j.Recovery,
		RecoveryResult:    st.step,
		Status:            status,
	})
	if err != nil {
		return nil, "", fmt.Errorf("validation: %w", err)
	}
	switch res.Decision {
	case EmitReportAndExit:
		report, err := o.emitReport(st, res)
		return report, "", err
	case TriggerRetest:
		// Retests only pick suites at the start of a resume run.
		if st.detection != nil {
			return nil, "", errors.New("validation asked for a retest after detection")
		}
		if len(res.ValidationSuiteIDs) == 0 {
			return nil, "", errors.New("validation asked for a retest but gave no suite IDs")
		}
		o.logger.Info("validation picked suites", "suites", res.ValidationSuiteIDs)
		st.suiteIDs = res.ValidationSuiteIDs
		return nil, stageDetection, nil
	default:
		return nil, "", fmt.Errorf("validation returned unknown decision %q", res.Decision)
	}
}

func (o *Orchestrator) emitReport(st *runState, res *ValidationResult) (*SummaryReport, error) {
	j := st.journey
	if st.detection == nil {
		return nil, errors.New("on resume, validation must ask for a retest, not return a report")
	}
	if res.SummaryReport == nil {
		return nil, errors.New("validation decided to emit a report but returned none")
	}
	switch res.SummaryReport.ReportType {
	case PassReport, RecoveryReport:
	default:
		return nil, fmt.Errorf("validation returned unknown report type %q", res.SummaryReport.ReportType)
	}
	// Stamp a copy, so the engine's own report doesn't change. The
	// report and its history record share one time.
	now := timestamp()
	report := *res.SummaryReport
	report.JourneyID = j.JourneyID
	report.Timestamp = now
	saved := *res
	saved.SummaryReport = &report
	// Save the step and its report back to back, before anything is printed.
	if st.step != nil {
		if err := o.state.save(recoveryFile, j.Recovery); err != nil {
			return nil, err
		}
	}
	j.Validation.Runs = append(j.Validation.Runs, ValidationRun{Attempt: st.attempt, Timestamp: now, Result: saved})
	if err := o.state.save(validationFile, j.Validation); err != nil {
		return nil, err
	}
	o.logger.Info("validation finished", "report_type", string(report.ReportType))
	return &report, nil
}

func timestamp() string {
	return time.Now().UTC().Format(time.RFC3339)
}
