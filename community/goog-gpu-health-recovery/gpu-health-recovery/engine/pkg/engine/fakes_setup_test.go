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

// This file provides in-memory fake implementations of the four engine stages
// (Detection, Diagnostic, Recovery, Validation) and log capture for black-box
// testing of the Orchestrator lifecycle.

package engine_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/engine"
)

// Errors returned by the fake engines when configured to fail.
var (
	ErrDetectionFailed       = errors.New("fake detection engine failed")
	ErrDiagnosticFailed      = errors.New("fake diagnostic engine failed")
	ErrRecoveryPlanFailed    = errors.New("fake recovery plan failed")
	ErrRecoveryExecuteFailed = errors.New("fake recovery execute failed")
	ErrValidationFailed      = errors.New("fake validation engine failed")
)

// Names recorded in callLog, in call order.
const (
	callDetectAll     = "Detection(suite_passive,suite_active)"
	callDetectPassive = "Detection(suite_passive)"
	callDiagnostic    = "Diagnostic"
	callPlan          = "Recovery.Plan"
	callExecute       = "Recovery.Execute"
	callValidation    = "Validation"
)

// callLog records the order in which the orchestrator calls the fake engines.
type callLog struct {
	mu    sync.Mutex
	calls []string
}

func (c *callLog) add(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, name)
}

func (c *callLog) get() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.calls...)
}

// clone deep-copies v through JSON so recorded requests can't be changed by
// the orchestrator after the call returns.
func clone[T any](v T) T {
	b, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("clone: marshal: %v", err))
	}
	var out T
	if err := json.Unmarshal(b, &out); err != nil {
		panic(fmt.Sprintf("clone: unmarshal: %v", err))
	}
	return out
}

// Detection fake.

type detectionMode int

const (
	detectHealthy detectionMode = iota
	detectUnhealthyXID
)

type fakeDetection struct {
	log      *callLog
	mode     detectionMode
	err      error
	result   *engine.DetectionResult // overrides mode when non-nil
	requests []engine.DetectionRequest
	results  []engine.DetectionResult
}

func (f *fakeDetection) RunTestSuite(ctx context.Context, req engine.DetectionRequest) (*engine.DetectionResult, error) {
	f.log.add("Detection(" + strings.Join(req.SuiteIDs, ",") + ")")
	f.requests = append(f.requests, clone(req))
	if f.err != nil {
		return nil, f.err
	}
	var res engine.DetectionResult
	switch f.mode {
	case detectHealthy:
		res = orchHealthyDetection()
	case detectUnhealthyXID:
		res = orchUnhealthyXIDDetection()
	}
	if f.result != nil {
		res = clone(*f.result)
	}
	f.results = append(f.results, clone(res))
	return &res, nil
}

// Diagnostic fake.

type fakeDiagnostic struct {
	log      *callLog
	err      error
	result   *engine.DiagnosticResult // overrides pass-through result when non-nil
	requests []engine.DiagnosticRequest
	results  []engine.DiagnosticResult
}

func (f *fakeDiagnostic) Attribute(ctx context.Context, req engine.DiagnosticRequest) (*engine.DiagnosticResult, error) {
	f.log.add(callDiagnostic)
	f.requests = append(f.requests, clone(req))
	if f.err != nil {
		return nil, f.err
	}
	res := orchPassThroughDiagnosis(req.DetectionResult)
	if f.result != nil {
		res = clone(*f.result)
	}
	f.results = append(f.results, clone(res))
	return &res, nil
}

// Recovery fake.

type recoveryMode int

const (
	recoverResumeAfterAction recoveryMode = iota
	recoverTerminalEscalation
)

type fakeRecovery struct {
	log             *callLog
	mode            recoveryMode
	planErr         error
	executeErr      error
	planResult      *engine.RecoveryResult // overrides mode when non-nil
	planRequests    []engine.RecoveryPlanRequest
	planResults     []engine.RecoveryResult
	executeRequests []engine.RecoveryExecuteRequest
	executeResults  []engine.RecoveryResult
}

func (f *fakeRecovery) Plan(ctx context.Context, req engine.RecoveryPlanRequest) (*engine.RecoveryResult, error) {
	f.log.add(callPlan)
	f.planRequests = append(f.planRequests, clone(req))
	if f.planErr != nil {
		return nil, f.planErr
	}
	var res engine.RecoveryResult
	switch f.mode {
	case recoverResumeAfterAction:
		res = engine.RecoveryResult{Outcome: engine.ResumeAfterAction, ActionType: orchActionReboot, Targets: []engine.Entity{orchNodeEntity()}}
	case recoverTerminalEscalation:
		res = engine.RecoveryResult{Outcome: engine.TerminalEscalation, ActionType: orchActionReportHostAsFaulty, Targets: []engine.Entity{orchNodeEntity()}}
	}
	if f.planResult != nil {
		res = clone(*f.planResult)
	}
	f.planResults = append(f.planResults, clone(res))
	return &res, nil
}

func (f *fakeRecovery) Execute(ctx context.Context, req engine.RecoveryExecuteRequest) (*engine.RecoveryResult, error) {
	f.log.add(callExecute)
	f.executeRequests = append(f.executeRequests, clone(req))
	if f.executeErr != nil {
		return nil, f.executeErr
	}
	res := clone(req.Plan)
	switch res.Outcome {
	case engine.ResumeAfterAction:
		res.Command = orchRebootCommand
	case engine.TerminalEscalation:
		res.Command = orchReportHostAsFaultyCommand
	}
	f.executeResults = append(f.executeResults, clone(res))
	return &res, nil
}

// Validation fake.

type fakeValidation struct {
	log *callLog
	// retestFirst causes the first Validate call to return TRIGGER_RETEST;
	// subsequent calls return EMIT_REPORT_AND_EXIT.
	retestFirst bool
	// retestSuites, if non-nil, overrides the default ["suite_passive"] suite
	// list on retest.
	retestSuites []string
	err          error
	requests     []engine.ValidationRequest
	results      []engine.ValidationResult
}

func (f *fakeValidation) Validate(ctx context.Context, req engine.ValidationRequest) (*engine.ValidationResult, error) {
	f.log.add(callValidation)
	f.requests = append(f.requests, clone(req))
	if f.err != nil {
		return nil, f.err
	}
	var res engine.ValidationResult
	switch {
	case f.retestFirst && len(f.requests) == 1:
		suites := []string{orchSuitePassive}
		if f.retestSuites != nil {
			suites = append([]string{}, f.retestSuites...)
		}
		res = engine.ValidationResult{Decision: engine.TriggerRetest, ValidationSuiteIDs: suites}
	case req.Status == engine.Healthy:
		res = engine.ValidationResult{Decision: engine.EmitReportAndExit, SummaryReport: orchPassSummary(req.DetectionHistory)}
	default:
		var det *engine.DetectionResult
		if n := len(req.DetectionHistory.Runs); n > 0 {
			d := req.DetectionHistory.Runs[n-1].Result
			det = &d
		}
		var diag *engine.DiagnosticResult
		if n := len(req.DiagnosticHistory.Runs); n > 0 {
			d := req.DiagnosticHistory.Runs[n-1].Result
			diag = &d
		}
		res = engine.ValidationResult{Decision: engine.EmitReportAndExit, SummaryReport: orchRecoverySummary(det, diag, req.RecoveryResult)}
	}
	f.results = append(f.results, clone(res))
	return &res, nil
}

// logCapture is a slog.Handler that keeps every record.
type logCapture struct {
	mu      sync.Mutex
	records []slog.Record
}

func (c *logCapture) Enabled(context.Context, slog.Level) bool { return true }

func (c *logCapture) Handle(_ context.Context, r slog.Record) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.records = append(c.records, r.Clone())
	return nil
}

func (c *logCapture) WithAttrs([]slog.Attr) slog.Handler { return c }

func (c *logCapture) WithGroup(string) slog.Handler { return c }

// messagesAtOrAbove returns the messages of the records at level or above.
func (c *logCapture) messagesAtOrAbove(level slog.Level) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, r := range c.records {
		if r.Level >= level {
			out = append(out, r.Message)
		}
	}
	return out
}
