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

// Package engine_test holds black-box contract tests for pkg/engine. It uses
// only the exported API, so the tests describe behaviour, not implementation.
package engine_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/engine"

	"github.com/google/go-cmp/cmp"
)

// Fixture action IDs. They exist only in fixtureSpecYAML; the engine never
// hard-codes action IDs.
const (
	actionMaintenance = "maintenance" // priority 0, TERMINAL_ESCALATION, maintenance-approver, requireJourneyContext: false (explicit)
	actionEscalate    = "escalate"    // priority 1, TERMINAL_ESCALATION, escalation-formatter, requireJourneyContext: true, four parameters
	actionReboot      = "reboot"      // priority 2, RESUME_AFTER_ACTION, os-reboot, requireJourneyContext omitted, parameters {timeout: "60"}
	actionHold        = "hold"        // priority 3, TERMINAL_ESCALATION, hold-plugin, lower priority than reboot
)

// Fixture plugin names, one per action.
const (
	pluginMaintenance = "maintenance-approver"
	pluginEscalation  = "escalation-formatter"
	pluginReboot      = "os-reboot"
	pluginHold        = "hold-plugin"
)

// Fixture categories (verdictMappings[].category).
const (
	categoryA = "UNRECOVERABLE_GPU_ERROR"
	categoryB = "PERFORMANCE"
)

// Fixture check (verdict) IDs and their ladders.
const (
	checkNodeMaint = "node_maint" // [maintenance]
	checkXidA      = "xid_a"      // [reboot, escalate], category UNRECOVERABLE_GPU_ERROR
	checkXidB      = "xid_b"      // [reboot, escalate], category PERFORMANCE
	checkXidC      = "xid_c"      // [escalate], category UNRECOVERABLE_GPU_ERROR
	checkXidWarn   = "xid_warn"   // [reboot], no category
	checkXidHold   = "xid_hold"   // [reboot, hold], lower-priority fallback step
	checkUnmapped  = "not_in_spec"
)

// escalateParameters are escalate's static parameters: deliberately odd keys
// and values, because Parameters are opaque to the engine (a key named
// "journey" is not special, an empty value and non-ASCII pass through).
func escalateParameters() map[string]string {
	return map[string]string{"disruption_schedule": "IMMEDIATE", "journey": "not-a-journey", "empty": "", "note": "ünïcode"}
}

// fixtureSpecYAML is the shared spec used by the Recovery contract tests.
const fixtureSpecYAML = `
apiVersion: healthrecovery.cloud.google.com/v1alpha1
kind: HealthRecoverySpec
metadata:
  name: enginetest-fixture
  specVersion: 1
recoveryActionRegistry:
  - id: maintenance
    priority: 0
    applicableEntity: NODE
    plugin: maintenance-approver
    args: ["execute"]
    lifecycle: TERMINAL_ESCALATION
    requireJourneyContext: false
  - id: escalate
    priority: 1
    applicableEntity: NODE
    plugin: escalation-formatter
    lifecycle: TERMINAL_ESCALATION
    requireJourneyContext: true
    parameters:
      disruption_schedule: "IMMEDIATE"
      journey: "not-a-journey"
      empty: ""
      note: "ünïcode"
  - id: reboot
    priority: 2
    applicableEntity: NODE
    plugin: os-reboot
    lifecycle: RESUME_AFTER_ACTION
    parameters:
      timeout: "60"
  - id: hold
    priority: 3
    applicableEntity: NODE
    plugin: hold-plugin
    lifecycle: TERMINAL_ESCALATION
verdictMappings:
  - verdict: node_maint
    recoveryActions: [maintenance]
    validationSuite: passive-suite
  - verdict: xid_a
    category: UNRECOVERABLE_GPU_ERROR
    recoveryActions: [reboot, escalate]
    validationSuite: passive-suite
  - verdict: xid_b
    category: PERFORMANCE
    recoveryActions: [reboot, escalate]
    validationSuite: passive-suite
  - verdict: xid_c
    category: UNRECOVERABLE_GPU_ERROR
    recoveryActions: [escalate]
    validationSuite: passive-suite
  - verdict: xid_warn
    recoveryActions: [reboot]
    validationSuite: passive-suite
  - verdict: xid_hold
    recoveryActions: [reboot, hold]
    validationSuite: passive-suite
`

// fixtureSpec parses fixtureSpecYAML.
func fixtureSpec(t *testing.T) *engine.HealthRecoverySpec {
	t.Helper()
	spec, err := engine.ParseSpec([]byte(fixtureSpecYAML))
	if err != nil {
		t.Fatalf("ParseSpec(fixture) unexpected error: %v", err)
	}
	return spec
}

// stubPluginDir returns a temp plugin directory holding an executable stub
// for every plugin name in spec's recoveryActionRegistry. NewRecovery requires
// a plugin directory that resolves every action; Plan never runs a plugin.
func stubPluginDir(t *testing.T, spec *engine.HealthRecoverySpec) string {
	t.Helper()
	dir := t.TempDir()
	for _, a := range spec.RecoveryActionRegistry {
		// Only bare names: a spec under test may carry a path as its plugin
		// (S6), and a stub must never be written outside dir.
		if a.Plugin == "" || a.Plugin == "." || a.Plugin == ".." || filepath.Base(a.Plugin) != a.Plugin || strings.ContainsAny(a.Plugin, `/\`) {
			continue
		}
		path := filepath.Join(dir, a.Plugin)
		if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
			t.Fatalf("writing stub plugin %s: %v", path, err)
		}
	}
	return dir
}

// newRecovery builds a Recovery over spec with a stub plugin directory,
// failing the test if construction fails. Plan never runs plugins.
func newRecovery(t *testing.T, spec *engine.HealthRecoverySpec, opts ...engine.RecoveryOption) *engine.Recovery {
	t.Helper()
	r, err := engine.NewRecovery(spec, stubPluginDir(t, spec), opts...)
	if err != nil {
		t.Fatalf("NewRecovery() = %v", err)
	}
	return r
}

// newPlanner returns a Recovery engine built from the fixture spec.
func newPlanner(t *testing.T) *engine.Recovery {
	t.Helper()
	return newRecovery(t, fixtureSpec(t))
}

// nodeEntity returns the node target entity.
func nodeEntity() engine.Entity { return engine.Entity{Node: &engine.NodeRef{}} }

// node builds the node's verdict with the given failing checks.
func node(checks ...string) engine.DiagnosisVerdict {
	return engine.DiagnosisVerdict{Target: nodeEntity(), Failures: checks}
}

// gpu builds GPU i's verdict with the given failing checks.
func gpu(i uint32, checks ...string) engine.DiagnosisVerdict {
	return engine.DiagnosisVerdict{
		Target:   engine.Entity{GPU: &engine.GPURef{UUID: fmt.Sprintf("GPU-%04d", i)}},
		Failures: checks,
	}
}

// diag builds a DiagnosticHistory with a single run holding the given verdicts.
func diag(verdicts ...engine.DiagnosisVerdict) engine.DiagnosticHistory {
	return diagHistory(verdicts)
}

// diagHistory builds a DiagnosticHistory with one run per argument, attempts
// numbered from 1 in order; the last argument is the latest run.
func diagHistory(runs ...[]engine.DiagnosisVerdict) engine.DiagnosticHistory {
	h := engine.DiagnosticHistory{SchemaVersion: 1, JourneyID: "d290f1ee-6c54-4b01-90e6-d701748f0851"}
	for i, v := range runs {
		h.Runs = append(h.Runs, engine.DiagnosticRun{Attempt: uint32(i + 1), Result: engine.DiagnosticResult{Verdicts: v}})
	}
	return h
}

// history builds a RecoveryHistory with one run per action already taken, in
// order.
func history(actions ...string) engine.RecoveryHistory {
	h := engine.RecoveryHistory{SchemaVersion: 1, JourneyID: "d290f1ee-6c54-4b01-90e6-d701748f0851"}
	for i, a := range actions {
		h.Runs = append(h.Runs, engine.RecoveryRun{
			Attempt:   uint32(i + 1),
			Timestamp: fixtureTimestamp(i + 1),
			BootID:    fmt.Sprintf("boot-%d", i+1),
			Result:    engine.RecoveryResult{ActionType: a, Targets: []engine.Entity{nodeEntity()}},
		})
	}
	return h
}

// fixtureTimestamp is the timestamp recorded for attempt n.
func fixtureTimestamp(n int) string { return fmt.Sprintf("2026-01-%02dT00:00:00Z", n) }

// request pairs a diagnosis with a history into a Plan request.
func request(d engine.DiagnosticHistory, h engine.RecoveryHistory) engine.RecoveryPlanRequest {
	return engine.RecoveryPlanRequest{DiagnosticHistory: d, RecoveryHistory: h}
}

// resume builds the expected ResumeAfterAction result Plan must return for a
// non-terminal action. Command is empty and the node is the only target.
func resume(action string) engine.RecoveryResult {
	return engine.RecoveryResult{
		Outcome:    engine.ResumeAfterAction,
		ActionType: action,
		Targets:    []engine.Entity{nodeEntity()},
	}
}

// terminal builds the expected TerminalEscalation result.
func terminal(action string) engine.RecoveryResult {
	return engine.RecoveryResult{
		Outcome:    engine.TerminalEscalation,
		ActionType: action,
		Targets:    []engine.Entity{nodeEntity()},
	}
}

// wantPlan asserts a successful Plan: no error and a result equal to want in
// every field (cmp.Diff on the full struct).
func wantPlan(t *testing.T, got *engine.RecoveryResult, err error, want engine.RecoveryResult) {
	t.Helper()
	if err != nil {
		t.Fatalf("Plan() unexpected error: %v", err)
	}
	if got == nil {
		t.Fatal("Plan() = nil result with nil error")
	}
	if diff := cmp.Diff(want, *got); diff != "" {
		t.Errorf("Plan() result diff (-want +got):\n%s", diff)
	}
}

// wantErr asserts a failed Plan: nil result, non-nil error that matches
// sentinel and mentions every name in mentions. A nil sentinel means a plain
// request error: the error must then match neither ErrLadderExhausted nor
// ErrInvalidSpec, so an implementation cannot satisfy a bad-request row by
// returning the wrong sentinel.
func wantErr(t *testing.T, got *engine.RecoveryResult, err error, sentinel error, mentions ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("Plan() = %+v, want error", got)
	}
	if got != nil {
		t.Errorf("Plan() returned result %+v alongside error %v, want nil result", got, err)
	}
	if sentinel != nil && !errors.Is(err, sentinel) {
		t.Errorf("Plan() error = %v, want errors.Is(err, %v)", err, sentinel)
	}
	if sentinel == nil {
		for _, s := range []error{engine.ErrLadderExhausted, engine.ErrInvalidSpec} {
			if errors.Is(err, s) {
				t.Errorf("Plan() error = %v matches %v, want a plain request error", err, s)
			}
		}
	}
	for _, m := range mentions {
		if !strings.Contains(err.Error(), m) {
			t.Errorf("Plan() error %q does not mention %q", err.Error(), m)
		}
	}
}

// plan runs Plan with a background context.
func plan(t *testing.T, r *engine.Recovery, req engine.RecoveryPlanRequest) (*engine.RecoveryResult, error) {
	t.Helper()
	return r.Plan(context.Background(), req)
}

// TestFixtureSpecParses guards the fixture itself: every table above assumes
// fixtureSpecYAML is a valid HealthRecoverySpec.
func TestFixtureSpecParses(t *testing.T) {
	spec := fixtureSpec(t)
	for _, id := range []string{actionMaintenance, actionEscalate, actionReboot, actionHold} {
		if _, ok := spec.RecoveryAction(id); !ok {
			t.Errorf("fixture spec lacks recoveryActionRegistry entry %q", id)
		}
	}
	for _, v := range []string{checkNodeMaint, checkXidA, checkXidB, checkXidC, checkXidWarn} {
		if _, ok := spec.VerdictMapping(v); !ok {
			t.Errorf("fixture spec lacks verdictMappings entry %q", v)
		}
	}
}
