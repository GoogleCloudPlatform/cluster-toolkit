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

// Black-box contract tests for Recovery.Execute and NewRecovery. Every row
// that reaches a plugin is black-box (plugin process): it runs the
// fakeplugin binary as a process. The spec rows of TestNewRecovery_FailsClosed
// need no plugin and are black-box (in-memory). Rules:
//
//   - X1 The plugin request is the same for every action: Context from the
//     plan, Parameters verbatim from the spec, Journey only when the spec asks
//     for it. Execute never shapes data for a plugin and never mutates its
//     inputs.
//   - X2 Execute returns the plan unchanged and only adds the plugin's Command
//     and, when the plugin returns one, its Message, copied as is.
//   - X3 Invalid input fails closed before any plugin is called; a plugin
//     failure is Execute's failure (nil result, the error wrapped, no retry).
//     The one soft failure is a journey-log write failure: warn, pass an empty
//     JourneyLogDir, still call the plugin.
//   - X4 Journey logs are written only on request, only under the log dir, as
//     a verbatim copy of the histories; overwritten on re-run, never deleted;
//     the state dir is never touched.
//
// Mock boundary: temp <plugin-dir> holding executable wrappers around the
// fakeplugin binary passed as pluginDir to engine.NewRecovery; no internal Go
// plugin/resolver interfaces are used.

package engine_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/engine"
	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/plugin/api"

	"github.com/google/go-cmp/cmp"
)

// 3.1 X1: an action without requireJourneyContext gets Context and Parameters only.
func TestExecute_RequestWithoutJourneyContext(t *testing.T) {
	h := newExecHarness(t)
	plan := resume(actionReboot)
	_, preq, err := h.executeEcho(context.Background(), planOnly(plan))
	if err != nil {
		t.Fatalf("Execute() unexpected error: %v", err)
	}
	wantCalls(t, h, 1)
	want := &api.RecoveryPluginRequest{
		Context:    wantContext(actionReboot, plan.Targets),
		Journey:    nil,
		Parameters: map[string]string{"timeout": "60"},
	}
	if diff := cmp.Diff(want, preq); diff != "" {
		t.Errorf("plugin request diff (-want +got):\n%s", diff)
	}
}

// 3.2 X1: an action with requireJourneyContext: true gets the full JourneyContext:
// Failures are the latest detection run's FAIL checks in detection order
// (Values and Messages copied), Diagnosis is the latest diagnosis projected
// one-to-one with each verdict's category, and the static parameters ride
// alongside.
func TestExecute_RequestWithJourneyContext(t *testing.T) {
	h := newExecHarness(t)
	req := escalationJourney()
	_, preq, err := h.executeEcho(context.Background(), req)
	if err != nil {
		t.Fatalf("Execute() unexpected error: %v", err)
	}
	wantCalls(t, h, 1)
	g0, g1, g2 := gpu(0).Target, gpu(1).Target, gpu(2).Target
	want := &api.RecoveryPluginRequest{
		Context: wantContext(actionEscalate, req.Plan.Targets),
		Journey: &api.JourneyContext{
			JourneyID: fixtureJourneyID,
			Attempt:   2,
			Failures: []api.FailedCheck{
				failure(checkXidA, g0),
				failure(checkXidC, g1),
				failure(checkXidB, g2),
			},
			Diagnosis: []api.DiagnosedEntity{
				entityVerdicts(g0, checkXidA, categoryA),
				entityVerdicts(g1, checkXidC, categoryA),
			},
			ActionsTaken:  []api.ActionTaken{taken(1, actionReboot)},
			JourneyLogDir: h.journeyLogDir(fixtureJourneyID),
		},
		Parameters: escalateParameters(),
	}
	if diff := cmp.Diff(want, preq); diff != "" {
		t.Errorf("plugin request diff (-want +got):\n%s", diff)
	}
	wantLog := engine.JourneyLog{
		Detection:  req.DetectionHistory,
		Diagnostic: req.DiagnosticHistory,
		Recovery:   req.RecoveryHistory,
		Validation: req.ValidationHistory,
	}
	if diff := cmp.Diff(wantLog, readJourneyLog(t, h.journeyLogPath(fixtureJourneyID))); diff != "" {
		t.Errorf("journey log diff (-want +got):\n%s", diff)
	}
}

// 3.3 X2: Execute does not corrupt what Plan decided. It adds the plugin's
// command and, when the plugin returns one, its message.
func TestExecute_ResultIsPlanPlusCommand(t *testing.T) {
	gpu1 := gpu(1).Target
	escalation := func(plan engine.RecoveryResult) engine.RecoveryExecuteRequest {
		r := escalationJourney()
		r.Plan = plan
		return r
	}
	tests := []struct {
		name    string
		plan    engine.RecoveryResult
		req     func(plan engine.RecoveryResult) engine.RecoveryExecuteRequest
		command string
		// message is what the fake returns as its message; "" means the
		// response has no message, and the result must have none either.
		message string
	}{
		{
			name:    "planning_fields_pass_through_command_copied",
			plan:    resume(actionReboot),
			req:     planOnly,
			command: "sudo systemctl reboot",
		},
		{
			// An implementation that recomputes Outcome from the lifecycle or
			// resets it to RESUME_AFTER_ACTION fails this row.
			name:    "terminal_plan_passes_through_unchanged",
			plan:    terminal(actionEscalate),
			req:     escalation,
			command: "gcloud compute instances report-host-as-faulty a4x-node-01 --zone=us-central1-a",
		},
		{
			// The plugin's message is copied next to its command; the
			// planning fields still pass through.
			name:    "plugin_message_copied",
			plan:    terminal(actionEscalate),
			req:     escalation,
			command: "gcloud compute instances report-host-as-faulty a4x-node-01 --zone=us-central1-a",
			message: fixtureMessage,
		},
		{
			// Execute does not trim or otherwise edit the message, and the
			// copy does not depend on the action or its lifecycle.
			name:    "plugin_message_copied_as_is",
			plan:    resume(actionReboot),
			req:     planOnly,
			command: "sudo systemctl reboot",
			message: "  padded message  ",
		},
		{
			// Targets come from req.Plan, not from the diagnosis: the latest
			// diagnosis blames GPU 0 only, the plan targets GPU 1.
			name: "targets_come_from_plan_not_diagnosis",
			plan: engine.RecoveryResult{Outcome: engine.ResumeAfterAction, ActionType: actionReboot, Targets: []engine.Entity{gpu1}},
			req: func(plan engine.RecoveryResult) engine.RecoveryExecuteRequest {
				return execReq(plan, detHistory(detRun(detCheck(gpu(0).Target, checkXidA))), diag(gpu(0, checkXidA)), history())
			},
			command: "sudo systemctl reboot",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newExecHarness(t)
			h.command = tc.command
			h.message = tc.message
			got, err := h.execute(tc.req(tc.plan))
			wantExecOKWithMessage(t, got, err, tc.plan, tc.command, tc.message)
			_, preq, echoErr := h.executeEcho(context.Background(), tc.req(tc.plan))
			if echoErr != nil {
				t.Fatalf("executeEcho() unexpected error: %v", echoErr)
			}
			if diff := cmp.Diff(pluginTargets(tc.plan.Targets), preq.Context.Targets); diff != "" {
				t.Errorf("Context.Targets diff (-want +got):\n%s", diff)
			}
		})
	}
}

// 3.4 X3: a plugin failure is Execute's failure, once, with no retry. The
// error carries the plugin's reason and names the action and the plugin.
func TestExecute_PluginError(t *testing.T) {
	tests := []struct {
		name     string
		mode     string
		mentions []string
	}{
		{name: "plugin_returns_error", mode: "error", mentions: []string{"bad params"}},
		{name: "plugin_returns_empty_envelope", mode: "emptyenvelope", mentions: []string{"neither response nor error"}},
		{name: "plugin_rejects_parameters", mode: "rejectparam", mentions: []string{"timeout 60 rejected"}},
		{name: "plugin_requires_journey", mode: "requirejourney", mentions: []string{"journey required"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newExecHarness(t)
			got, err := h.executeMode(context.Background(), tc.mode, planOnly(resume(actionReboot)))
			wantExecErr(t, got, err, append(tc.mentions, actionReboot, pluginReboot)...)
			wantCalls(t, h, 1)
		})
	}
}

// 3.4 X3: a plugin that outlives WithPluginTimeout is killed; Execute returns
// the deadline error, naming the action and the plugin, without a retry.
func TestExecute_PluginTimeout(t *testing.T) {
	h := newExecHarness(t)
	h.timeout = 200 * time.Millisecond
	h.pidFile = filepath.Join(t.TempDir(), "pid")
	start := time.Now()
	got, err := h.executeMode(context.Background(), "hang", escalationJourney())
	elapsed := time.Since(start)
	wantExecErr(t, got, err, actionEscalate, pluginEscalation)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Execute() error = %v, want errors.Is(err, context.DeadlineExceeded)", err)
	}
	// Well under the 30s default: the 200ms option is what ended the run.
	if elapsed > 5*time.Second {
		t.Errorf("Execute() took %s, want about the 200ms plugin timeout", elapsed)
	}
	wantCalls(t, h, 1)
	b, readErr := os.ReadFile(h.pidFile)
	if readErr != nil {
		t.Fatalf("hanging plugin did not record its pid: %v", readErr)
	}
	pid, convErr := strconv.Atoi(strings.TrimSpace(string(b)))
	if convErr != nil {
		t.Fatalf("pid file holds %q, want a pid: %v", b, convErr)
	}
	// After Execute returns the plugin's process group has been killed and
	// reaped, so signal 0 must fail with ESRCH.
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Errorf("plugin process %d still exists after the timeout (kill 0 = %v)", pid, err)
	}
}

func assertSoftLogWriteFailure(t *testing.T, logDir string) {
	t.Helper()
	h := newExecHarness(t)
	req := escalationJourney()
	got, preq, err := h.executeEcho(context.Background(), req, engine.WithLogDir(logDir))
	if err != nil {
		t.Fatalf("Execute() unexpected error: %v", err)
	}
	wantCalls(t, h, 1)
	wantExecOK(t, got, err, req.Plan, got.Command)
	j := preq.Journey
	if j == nil {
		t.Fatal("Journey == nil, want it filled despite the log failure")
	}
	if j.JourneyLogDir != "" {
		t.Errorf("JourneyLogDir = %q, want \"\"", j.JourneyLogDir)
	}
	if j.JourneyID != fixtureJourneyID || j.Attempt != 2 || len(j.Failures) != 3 || len(j.Diagnosis) != 2 || len(j.ActionsTaken) != 1 {
		t.Errorf("Journey = %+v, want JourneyID, Attempt, Failures, Diagnosis and ActionsTaken filled", j)
	}
	if len(h.logs.warnings()) == 0 {
		t.Error("no warning logged for the failed journey log write")
	}
}

func readOnlyDir(t *testing.T) string {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Errorf("restoring permissions on %s: %v", dir, err)
		}
	})
	return dir
}

func regularFile(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// 3.4 X3 soft failure: a journey log that cannot be written never blocks the
// customer. JourneyLogDir is "", the rest of the Journey is filled, a warning
// is logged, and the plugin is still called.
func TestExecute_JourneyLogWriteFailureIsSoft(t *testing.T) {
	tests := []struct {
		name   string
		logDir func(t *testing.T) string
	}{
		{
			name:   "log_dir_read_only",
			logDir: readOnlyDir,
		},
		{
			// (b) log-dir does not exist and its parent is not writable, so
			// Execute cannot create log-dir.
			name: "log_dir_parent_read_only",
			logDir: func(t *testing.T) string {
				return filepath.Join(readOnlyDir(t), "logs")
			},
		},
		{
			// (c) log-dir's parent is a regular file, so Execute cannot create
			// log-dir.
			name: "log_dir_parent_is_a_file",
			logDir: func(t *testing.T) string {
				return filepath.Join(regularFile(t, "not-a-dir"), "logs")
			},
		},
		{
			// (d) log-dir is a regular file where the directory should be.
			name: "log_dir_is_a_file",
			logDir: func(t *testing.T) string {
				return regularFile(t, "not-a-dir")
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assertSoftLogWriteFailure(t, tc.logDir(t))
		})
	}
}

// 3.5 X1: Failures comes from the latest DetectionResult alone and Diagnosis
// from the latest DiagnosticResult alone; neither list filters or joins with
// the other.
func TestExecute_FailuresComeFromDetectionOnly(t *testing.T) {
	g0, g1, g2 := gpu(0).Target, gpu(1).Target, gpu(2).Target
	tests := []struct {
		name          string
		req           engine.RecoveryExecuteRequest
		wantFailures  []api.FailedCheck
		wantDiagnosis []api.DiagnosedEntity
	}{
		{
			name: "fail_check_with_no_verdict_mappings_entry",
			req: execReq(terminal(actionEscalate),
				detHistory(detRun(detCheck(g0, checkUnmapped, checkXidA))),
				diag(gpu(0, checkXidA)),
				history()),
			wantFailures:  []api.FailedCheck{failure(checkUnmapped, g0), failure(checkXidA, g0)},
			wantDiagnosis: []api.DiagnosedEntity{entityVerdicts(g0, checkXidA, categoryA)},
		},
		{
			name: "detection_fail_check_absent_from_diagnosis",
			req: execReq(terminal(actionEscalate),
				detHistory(detRun(detCheck(g0, checkXidA), detCheck(g2, checkXidB))),
				diag(gpu(0, checkXidA)),
				history()),
			wantFailures:  []api.FailedCheck{failure(checkXidA, g0), failure(checkXidB, g2)},
			wantDiagnosis: []api.DiagnosedEntity{entityVerdicts(g0, checkXidA, categoryA)},
		},
		{
			name: "diagnosis_verdict_absent_from_detection",
			req: execReq(terminal(actionEscalate),
				detHistory(detRun(detCheck(g0, checkXidA), detCheckWithResult(g1, checkXidC, engine.CheckPass))),
				diag(gpu(1, checkXidC)),
				history()),
			wantFailures:  []api.FailedCheck{failure(checkXidA, g0)},
			wantDiagnosis: []api.DiagnosedEntity{entityVerdicts(g1, checkXidC, categoryA)},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newExecHarness(t)
			_, preq, err := h.executeEcho(context.Background(), tc.req)
			if err != nil {
				t.Fatalf("Execute() unexpected error: %v", err)
			}
			wantCalls(t, h, 1)
			j := preq.Journey
			if diff := cmp.Diff(tc.wantFailures, j.Failures); diff != "" {
				t.Errorf("Failures diff (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantDiagnosis, j.Diagnosis); diff != "" {
				t.Errorf("Diagnosis diff (-want +got):\n%s", diff)
			}
			if warnings := h.logs.warnings(); len(warnings) != 0 {
				t.Errorf("unexpected warnings logged: %v", warnings)
			}
		})
	}
}

func assertEscalationJourneyFilled(t *testing.T, prefix string, h *execHarness, j *api.JourneyContext) {
	t.Helper()
	if j == nil || j.JourneyID != fixtureJourneyID || j.Attempt != 2 || len(j.Failures) != 3 || len(j.Diagnosis) != 2 || len(j.ActionsTaken) != 1 || j.JourneyLogDir != h.journeyLogDir(fixtureJourneyID) {
		t.Errorf("%sJourney = %+v, want fully filled", prefix, j)
	}
}

func testExecNoParametersGivesEmptyMap(t *testing.T) {
	t.Helper()
	h := newExecHarness(t)
	_, got, err := h.executeEcho(context.Background(), planOnly(terminal(actionMaintenance)))
	if err != nil {
		t.Fatal(err)
	}
	if got.Parameters == nil || len(got.Parameters) != 0 {
		t.Errorf("Parameters = %#v, want non-nil empty map", got.Parameters)
	}
	if got.Journey != nil {
		t.Errorf("Journey = %+v, want nil", got.Journey)
	}
}

func testExecRequireJourneyContextFalse(t *testing.T) {
	t.Helper()
	h := newExecHarness(t)
	for _, plan := range []engine.RecoveryResult{terminal(actionMaintenance), resume(actionReboot)} {
		_, got, err := h.executeEcho(context.Background(), planOnly(plan))
		if err != nil {
			t.Fatal(err)
		}
		if j := got.Journey; j != nil {
			t.Errorf("%s: Journey = %+v, want nil", plan.ActionType, j)
		}
	}
}

func testExecJourneyFollowsFlagNotLifecycle(t *testing.T) {
	t.Helper()
	// Two TERMINAL actions, one with and one without requireJourneyContext: an
	// implementation keyed on lifecycle fails this row.
	h := newExecHarness(t)
	_, got, err := h.executeEcho(context.Background(), planOnly(terminal(actionMaintenance)))
	if err != nil {
		t.Fatal(err)
	}
	if j := got.Journey; j != nil {
		t.Errorf("maintenance: Journey = %+v, want nil", j)
	}
	_, got, err = h.executeEcho(context.Background(), escalationJourney())
	if err != nil {
		t.Fatal(err)
	}
	assertEscalationJourneyFilled(t, "escalate: ", h, got.Journey)
	wantCalls(t, h, 2)
}

func testExecNonTerminalWithJourneyContext(t *testing.T) {
	t.Helper()
	// Fixture variant: reboot.requireJourneyContext: true. reboot stays
	// RESUME_AFTER_ACTION with its own parameters, and now gets a Journey.
	h := newExecHarness(t).withSpec(rebootRequiresJourneySpec(t))
	h.command = "sudo systemctl reboot"
	req := escalationJourney()
	req.Plan = resume(actionReboot)
	got, err := h.execute(req)
	wantExecOK(t, got, err, req.Plan, "sudo systemctl reboot")
	_, preq, echoErr := h.executeEcho(context.Background(), req)
	if echoErr != nil {
		t.Fatalf("executeEcho() unexpected error: %v", echoErr)
	}
	if diff := cmp.Diff(map[string]string{"timeout": "60"}, preq.Parameters); diff != "" {
		t.Errorf("Parameters diff (-want +got):\n%s", diff)
	}
	assertEscalationJourneyFilled(t, "", h, preq.Journey)
	if _, err := os.Stat(h.journeyLogPath(fixtureJourneyID)); err != nil {
		t.Errorf("journey log file: %v, want it written for a RESUME action with requireJourneyContext", err)
	}
}

func testExecParametersAreOpaque(t *testing.T) {
	t.Helper()
	h := newExecHarness(t)
	_, preq, err := h.executeEcho(context.Background(), escalationJourney())
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(escalateParameters(), preq.Parameters); diff != "" {
		t.Errorf("Parameters diff (-want +got):\n%s", diff)
	}
	// The key named "journey" is a parameter, not the Journey.
	if j := preq.Journey; j == nil || j.JourneyID != fixtureJourneyID {
		t.Errorf("Journey = %+v, want the real JourneyContext", j)
	}
}

func testExecInputsAreNotMutated(t *testing.T) {
	t.Helper()
	h := newExecHarness(t)
	values := func() map[string]any {
		return map[string]any{
			"xid_counts":  map[string]any{"79": 1},
			"nested_list": []any{"orig"},
		}
	}
	req := escalationJourney()
	req.DetectionHistory.Runs[1].Result.Tests[0].Checks[0].Values = values()
	before := escalationJourney()
	before.DetectionHistory.Runs[1].Result.Tests[0].Checks[0].Values = values()
	specBefore := fixtureSpec(t)
	if _, err := h.execute(req); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(before, req); diff != "" {
		t.Errorf("request mutated by Execute (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(specBefore.RecoveryActionRegistry, h.spec.RecoveryActionRegistry); diff != "" {
		t.Errorf("spec mutated by Execute (-want +got):\n%s", diff)
	}
}

func testExecCallerCtxDeadline(t *testing.T) {
	t.Helper()
	h := newExecHarness(t)
	h.timeout = 10 * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	got, err := h.executeMode(ctx, "hang", planOnly(resume(actionReboot)))
	elapsed := time.Since(start)
	wantExecErr(t, got, err)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Execute() error = %v, want errors.Is(err, context.DeadlineExceeded)", err)
	}
	// The caller's deadline, not the 10s plugin timeout, must end the run.
	if elapsed >= 2*time.Second {
		t.Errorf("Execute() returned after %v, want well under the 10s plugin timeout (< 2s)", elapsed)
	}
}

func testExecPluginEnvOnlyPATH(t *testing.T) {
	t.Helper()
	// The engine has no public setting for the plugin environment, so only
	// NewRecovery decides it: nothing from the engine's own environment
	// (here the test process) may reach the plugin.
	t.Setenv("SECRET", "leak")
	h := newExecHarness(t)
	got, err := h.executeMode(context.Background(), "env", escalationJourney())
	if err != nil {
		t.Fatalf("Execute() unexpected error: %v", err)
	}
	// Set by the wrapper script or /bin/sh itself, not inherited.
	allowed := map[string]bool{"PATH": true, "PWD": true, "OLDPWD": true, "SHLVL": true, "_": true}
	sawPath := false
	for _, kv := range strings.Split(got.Command, "\n") {
		key, _, _ := strings.Cut(kv, "=")
		if key == "PATH" {
			sawPath = true
		}
		if strings.HasPrefix(key, "FAKE_") || allowed[key] {
			continue
		}
		if _, inherited := os.LookupEnv(key); inherited {
			t.Errorf("plugin environment has %q from the engine's environment, want PATH only", kv)
		}
	}
	if !sawPath {
		t.Errorf("plugin environment has no PATH:\n%s", got.Command)
	}
}

// 3.6 X1: Parameters, ctx and lifecycle independence.
func TestExecute_ParametersCtxAndLifecycleIndependence(t *testing.T) {
	t.Run("no_parameters_gives_empty_map_not_nil", testExecNoParametersGivesEmptyMap)
	t.Run("requireJourneyContext_false_explicit_vs_omitted", testExecRequireJourneyContextFalse)
	t.Run("journey_follows_flag_not_lifecycle", testExecJourneyFollowsFlagNotLifecycle)
	t.Run("non_terminal_action_with_requireJourneyContext_gets_journey", testExecNonTerminalWithJourneyContext)
	t.Run("parameters_are_opaque", testExecParametersAreOpaque)
	t.Run("inputs_are_not_mutated", testExecInputsAreNotMutated)
	t.Run("caller_ctx_deadline_cuts_off_running_plugin", testExecCallerCtxDeadline)
	t.Run("plugin_gets_only_PATH_from_the_engine", testExecPluginEnvOnlyPATH)
}

func checkGPURefUUIDOnly(wantUUID string) func(j *api.JourneyContext) string {
	return func(j *api.JourneyContext) string {
		if len(j.Failures) == 0 || len(j.Diagnosis) == 0 {
			return "missing failures or diagnosis"
		}
		wantGPU := &api.GPURef{UUID: wantUUID}
		if diff := cmp.Diff(wantGPU, j.Failures[0].Entity.GPU); diff != "" {
			return diff
		}
		if diff := cmp.Diff(wantGPU, j.Diagnosis[0].Entity.GPU); diff != "" {
			return diff
		}
		b, err := json.Marshal(j)
		if err != nil {
			return err.Error()
		}
		if strings.Contains(string(b), `"bus_id"`) || strings.Contains(string(b), `"index"`) {
			return fmt.Sprintf("GPURef serialized bus_id or index: %s", b)
		}
		return ""
	}
}

func checkVerdictWithoutCategory(g3 engine.Entity) func(j *api.JourneyContext) string {
	return func(j *api.JourneyContext) string {
		if diff := cmp.Diff([]api.FailedCheck{failure(checkXidWarn, g3)}, j.Failures); diff != "" {
			return diff
		}
		if diff := cmp.Diff([]api.DiagnosedEntity{entityVerdicts(g3, checkXidWarn, "")}, j.Diagnosis); diff != "" {
			return diff
		}
		b, err := json.Marshal(j.Diagnosis)
		if err != nil {
			return err.Error()
		}
		if strings.Contains(string(b), `"category"`) {
			return fmt.Sprintf("verdict without category serialized \"category\": %s", b)
		}
		return ""
	}
}

func checkUnmappedVerdict(g0 engine.Entity) func(j *api.JourneyContext) string {
	return func(j *api.JourneyContext) string {
		if diff := cmp.Diff([]api.FailedCheck{failure(checkUnmapped, g0)}, j.Failures); diff != "" {
			return diff
		}
		return cmp.Diff([]api.DiagnosedEntity{entityVerdicts(g0, checkUnmapped, "")}, j.Diagnosis)
	}
}

func checkEmptyDiagnosisWithFailure(g0 engine.Entity) func(j *api.JourneyContext) string {
	return func(j *api.JourneyContext) string {
		if j.Diagnosis == nil || len(j.Diagnosis) != 0 {
			return fmt.Sprintf("Diagnosis = %#v, want non-nil empty slice", j.Diagnosis)
		}
		return cmp.Diff([]api.FailedCheck{failure(checkXidA, g0)}, j.Failures)
	}
}

func checkEmptyActionsTaken(j *api.JourneyContext) string {
	if j.ActionsTaken == nil || len(j.ActionsTaken) != 0 {
		return "ActionsTaken should be a non-nil empty slice"
	}
	return ""
}

func runJourneyContextFieldCase(t *testing.T, req engine.RecoveryExecuteRequest, noWarnings bool, want func(*api.JourneyContext) string) {
	t.Helper()
	h := newExecHarness(t)
	_, preq, err := h.executeEcho(context.Background(), req)
	if err != nil {
		t.Fatalf("Execute() unexpected error: %v", err)
	}
	j := preq.Journey
	if j == nil {
		t.Fatal("Journey == nil")
	}
	if diff := want(j); diff != "" {
		t.Errorf("JourneyContext mismatch (-want +got):\n%s", diff)
	}
	if noWarnings && len(h.logs.warnings()) != 0 {
		t.Errorf("unexpected warnings logged: %v", h.logs.warnings())
	}
}

func testExecJourneyIDPrecedence(t *testing.T) {
	t.Helper()
	const (
		j1 = "11111111-1111-4111-8111-111111111111"
		j2 = "22222222-2222-4222-8222-222222222222"
		j3 = "33333333-3333-4333-8333-333333333333"
		j4 = "44444444-4444-4444-8444-444444444444"
	)
	for _, tc := range []struct {
		det, diag, rec, val string
		want                string
	}{
		{j1, j2, j3, j4, j1},
		{"", j2, j3, j4, j2},
		{"", "", "", j4, j4},
	} {
		h := newExecHarness(t)
		req := escalationJourney()
		req.DetectionHistory.JourneyID = tc.det
		req.DiagnosticHistory.JourneyID = tc.diag
		req.RecoveryHistory.JourneyID = tc.rec
		req.ValidationHistory.JourneyID = tc.val
		_, preq, err := h.executeEcho(context.Background(), req)
		if err != nil {
			t.Fatalf("(%q,%q,%q,%q): Execute() unexpected error: %v", tc.det, tc.diag, tc.rec, tc.val, err)
		}
		j := preq.Journey
		if j.JourneyID != tc.want {
			t.Errorf("(%q,%q,%q,%q): JourneyID = %q, want %q", tc.det, tc.diag, tc.rec, tc.val, j.JourneyID, tc.want)
		}
		if j.JourneyLogDir != h.journeyLogDir(tc.want) {
			t.Errorf("(%q,%q,%q,%q): JourneyLogDir = %q, want %q", tc.det, tc.diag, tc.rec, tc.val, j.JourneyLogDir, h.journeyLogDir(tc.want))
		}
	}
}

// 3.7 X1: JourneyContext field rules.
func TestExecute_JourneyContextFields(t *testing.T) {
	// The request reaches the plugin as JSON, so numeric Values in the
	// expected requests below are float64, as a real plugin would decode them.
	g0, g1, g2, g3 := gpu(0).Target, gpu(1).Target, gpu(2).Target, gpu(3).Target
	tests := []struct {
		name       string
		req        engine.RecoveryExecuteRequest
		noWarnings bool
		want       func(j *api.JourneyContext) string // "" when the row holds
	}{
		{
			name: "attempt_is_the_latest_detection_run",
			req: execReq(terminal(actionEscalate),
				detHistory(detRun(detCheck(g0, checkXidA)), detRun(detCheck(g0, checkXidA)), detRun(detCheck(g0, checkXidA))),
				diag(gpu(0, checkXidA)), history()),
			want: func(j *api.JourneyContext) string {
				return cmp.Diff(uint32(3), j.Attempt)
			},
		},
		{
			name: "only_the_latest_detection_run_is_used",
			req: execReq(terminal(actionEscalate),
				detHistory(detRun(detCheck(g2, checkXidB)), detRun(detCheck(g0, checkXidA), detCheck(g1, checkXidC))),
				diag(gpu(0, checkXidA)),
				history()),
			want: func(j *api.JourneyContext) string {
				return cmp.Diff([]api.FailedCheck{failure(checkXidA, g0), failure(checkXidC, g1)}, j.Failures)
			},
		},
		{
			name: "detection_order_kept_flat",
			req: execReq(terminal(actionEscalate),
				detHistory(detRun(
					engine.TestResult{
						TestID: "t1",
						Checks: []engine.CheckResult{
							{Entity: g1, CheckID: checkXidC, Result: engine.CheckFail, Messages: []string{measurement(checkXidC, g1)}},
							{Entity: g0, CheckID: checkXidA, Result: engine.CheckFail, Messages: []string{measurement(checkXidA, g0)}},
						},
					},
					engine.TestResult{
						TestID: "t2",
						Checks: []engine.CheckResult{
							{Entity: g2, CheckID: checkXidB, Result: engine.CheckFail, Messages: []string{measurement(checkXidB, g2)}},
						},
					},
				)),
				diag(gpu(0, checkXidA), gpu(1, checkXidC), gpu(2, checkXidB)), history()),
			want: func(j *api.JourneyContext) string {
				return cmp.Diff([]api.FailedCheck{failure(checkXidC, g1), failure(checkXidA, g0), failure(checkXidB, g2)}, j.Failures)
			},
		},
		{
			name: "same_check_on_two_entities_stays_two_entries",
			req: execReq(terminal(actionEscalate),
				detHistory(detRun(engine.TestResult{
					TestID: "t1",
					Checks: []engine.CheckResult{
						{Entity: g0, CheckID: checkXidA, Result: engine.CheckFail, Values: map[string]any{"count": 1}, Messages: []string{"m0"}},
						{Entity: g1, CheckID: checkXidA, Result: engine.CheckFail, Values: map[string]any{"count": 2}, Messages: []string{"m1"}},
					},
				})),
				diag(gpu(0, checkXidA), gpu(1, checkXidA)), history()),
			want: func(j *api.JourneyContext) string {
				want := []api.FailedCheck{
					{CheckID: checkXidA, Entity: pluginEntity(g0), Values: map[string]any{"count": float64(1)}, Messages: []string{"m0"}},
					{CheckID: checkXidA, Entity: pluginEntity(g1), Values: map[string]any{"count": float64(2)}, Messages: []string{"m1"}},
				}
				return cmp.Diff(want, j.Failures)
			},
		},
		{
			name: "gpu_ref_carries_uuid_only",
			req:  escalationJourney(),
			want: checkGPURefUUIDOnly(g0.GPU.UUID),
		},
		{
			name: "values_and_messages_copied_as_is",
			req: execReq(terminal(actionEscalate),
				detHistory(detRun(engine.TestResult{
					TestID: "t1",
					Checks: []engine.CheckResult{
						{Entity: g0, CheckID: checkXidA, Result: engine.CheckFail, Values: map[string]any{"count": 3}, Messages: []string{"first", "second"}},
					},
				})),
				diag(gpu(0, checkXidA)), history()),
			want: func(j *api.JourneyContext) string {
				want := []api.FailedCheck{
					{CheckID: checkXidA, Entity: pluginEntity(g0), Values: map[string]any{"count": float64(3)}, Messages: []string{"first", "second"}},
				}
				return cmp.Diff(want, j.Failures)
			},
		},
		{
			name: "diagnosis_preserves_per_entity_shape_and_order",
			req: execReq(terminal(actionEscalate),
				detHistory(detRun(detCheck(g0, checkXidA))),
				diag(node(checkNodeMaint), gpu(0, checkXidA, checkXidB), gpu(1, checkXidC)),
				history()),
			want: func(j *api.JourneyContext) string {
				want := []api.DiagnosedEntity{
					entityVerdicts(nodeEntity(), checkNodeMaint, ""),
					entityVerdicts(g0, checkXidA, categoryA, checkXidB, categoryB),
					entityVerdicts(g1, checkXidC, categoryA),
				}
				return cmp.Diff(want, j.Diagnosis)
			},
		},
		{
			name: "verdict_without_category",
			req: execReq(terminal(actionEscalate),
				detHistory(detRun(detCheck(g3, checkXidWarn))), diag(gpu(3, checkXidWarn)), history()),
			want: checkVerdictWithoutCategory(g3),
		},
		{
			name:       "verdict_not_in_verdict_mappings",
			noWarnings: true,
			req: execReq(terminal(actionEscalate),
				detHistory(detRun(detCheck(g0, checkUnmapped))), diag(gpu(0, checkUnmapped)), history()),
			want: checkUnmappedVerdict(g0),
		},
		{
			name: "category_comes_from_verdict_mappings",
			req: execReq(terminal(actionEscalate),
				detHistory(detRun(detCheck(g0, checkXidA), detCheck(g2, checkXidB))),
				diag(gpu(0, checkXidA), gpu(2, checkXidB)), history()),
			want: func(j *api.JourneyContext) string {
				want := []api.DiagnosedEntity{
					entityVerdicts(g0, checkXidA, categoryA),
					entityVerdicts(g2, checkXidB, categoryB),
				}
				return cmp.Diff(want, j.Diagnosis)
			},
		},
		{
			name: "diagnosis_uses_latest_diagnosis_run_only",
			req: execReq(terminal(actionEscalate),
				detHistory(detRun(detCheck(g0, checkXidA))),
				diagHistory([]engine.DiagnosisVerdict{gpu(2, checkXidB)}, []engine.DiagnosisVerdict{gpu(0, checkXidA)}),
				history()),
			want: func(j *api.JourneyContext) string {
				return cmp.Diff([]api.DiagnosedEntity{entityVerdicts(g0, checkXidA, categoryA)}, j.Diagnosis)
			},
		},
		{
			name: "no_diagnostic_run_gives_non_nil_empty_diagnosis",
			req: execReq(terminal(actionEscalate),
				detHistory(detRun(detCheck(g0, checkXidA))), diagHistory(), history()),
			want: checkEmptyDiagnosisWithFailure(g0),
		},
		{
			name: "diagnostic_run_with_empty_verdicts_gives_non_nil_empty_diagnosis",
			req: execReq(terminal(actionEscalate),
				detHistory(detRun(detCheck(g0, checkXidA))), diag(), history()),
			want: checkEmptyDiagnosisWithFailure(g0),
		},
		{
			name: "diagnosis_with_no_failing_verdicts_gives_non_nil_empty_diagnosis",
			req: execReq(terminal(actionEscalate),
				detHistory(detRun(detCheck(g0, checkXidA))), diag(gpu(1)), history()),
			want: checkEmptyDiagnosisWithFailure(g0),
		},
		{
			name: "pass_and_no_result_checks_excluded",
			req: execReq(terminal(actionEscalate),
				detHistory(detRun(
					detCheck(g0, checkXidA),
					detCheckWithResult(g0, checkXidB, engine.CheckPass),
					detCheckWithResult(nodeEntity(), "em_probe", engine.CheckNoResult),
				)),
				diag(gpu(0, checkXidA)), history()),
			want: func(j *api.JourneyContext) string {
				return cmp.Diff([]api.FailedCheck{failure(checkXidA, g0)}, j.Failures)
			},
		},
		{
			name: "actions_taken_chronological_with_metadata",
			req: execReq(terminal(actionEscalate),
				detHistory(detRun(detCheck(g0, checkXidA))), diag(gpu(0, checkXidA)), history(actionReboot, actionEscalate)),
			want: func(j *api.JourneyContext) string {
				return cmp.Diff([]api.ActionTaken{taken(1, actionReboot), taken(2, actionEscalate)}, j.ActionsTaken)
			},
		},
		{
			name: "empty_recovery_history_gives_empty_slice_not_nil",
			req: execReq(terminal(actionEscalate),
				detHistory(detRun(detCheck(g0, checkXidA))), diag(gpu(0, checkXidA)), history()),
			want: checkEmptyActionsTaken,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runJourneyContextFieldCase(t, tc.req, tc.noWarnings, tc.want)
		})
	}
	t.Run("journey_id_precedence_first_non_empty_history", testExecJourneyIDPrecedence)
}

func cloneRecoverySpec(src *engine.HealthRecoverySpec) *engine.HealthRecoverySpec {
	s := *src
	s.RecoveryActionRegistry = append([]engine.RecoveryActionSpec(nil), src.RecoveryActionRegistry...)
	s.VerdictMappings = append([]engine.VerdictMapping(nil), src.VerdictMappings...)
	for i := range s.VerdictMappings {
		s.VerdictMappings[i].RecoveryActions = append([]string(nil), s.VerdictMappings[i].RecoveryActions...)
	}
	return &s
}

func withVerdictMapping(src *engine.HealthRecoverySpec, verdict string, mutate func(*engine.VerdictMapping)) *engine.HealthRecoverySpec {
	s := cloneRecoverySpec(src)
	for i := range s.VerdictMappings {
		if s.VerdictMappings[i].Verdict == verdict {
			mutate(&s.VerdictMappings[i])
		}
	}
	return s
}

func withRecoveryAction(src *engine.HealthRecoverySpec, actionID string, mutate func(*engine.RecoveryActionSpec)) *engine.HealthRecoverySpec {
	s := cloneRecoverySpec(src)
	for i := range s.RecoveryActionRegistry {
		if s.RecoveryActionRegistry[i].ID == actionID {
			mutate(&s.RecoveryActionRegistry[i])
		}
	}
	return s
}

func makeUnresolvablePluginDir(h *execHarness) string {
	h.t.Helper()
	dir := pluginDirWith(h.t, pluginMaintenance, pluginHold)
	if err := os.WriteFile(filepath.Join(dir, pluginEscalation), []byte("#!/bin/sh\nexit 0\n"), 0o644); err != nil {
		h.t.Fatal(err)
	}
	return dir
}

type newRecoveryFailCase struct {
	name      string
	spec      func(h *execHarness) *engine.HealthRecoverySpec
	pluginDir func(h *execHarness) string
	sentinel  error
	mentions  []string
	ordered   bool // require mentions to appear in slice order in err.Error()
}

func assertErrorMentions(t *testing.T, err error, mentions []string, ordered bool) {
	t.Helper()
	lastIdx := -1
	for _, m := range mentions {
		idx := strings.Index(err.Error(), m)
		if idx < 0 {
			t.Errorf("NewRecovery() error = %v, want it to mention %q", err, m)
			continue
		}
		if ordered && idx < lastIdx {
			t.Errorf("NewRecovery() error = %v, want %q in registry order after earlier mentions", err, m)
		}
		lastIdx = idx
	}
}

func runNewRecoveryFailsClosedCase(t *testing.T, tc newRecoveryFailCase) {
	t.Helper()
	h := newExecHarness(t)
	h.syncPluginDir()
	spec := h.spec
	if tc.spec != nil {
		spec = tc.spec(h)
	}
	dir := h.pluginDir
	if tc.pluginDir != nil {
		dir = tc.pluginDir(h)
	}
	got, err := engine.NewRecovery(spec, dir, h.options()...)
	if err == nil || got != nil {
		t.Fatalf("NewRecovery() = (%+v, %v), want (nil, error)", got, err)
	}
	if !errors.Is(err, tc.sentinel) {
		t.Errorf("NewRecovery() error = %v, want errors.Is(err, %v)", err, tc.sentinel)
	}
	if errors.Is(tc.sentinel, engine.ErrInvalidSpec) && errors.Is(err, engine.ErrLadderExhausted) {
		t.Errorf("NewRecovery() error %v also matches ErrLadderExhausted", err)
	}
	assertErrorMentions(t, err, tc.mentions, tc.ordered)
	wantCalls(t, h, 0)
}

// 2.7 / 3.8 X3 (construction): Recovery checks its own spec sections and
// resolves every registered action's plugin against pluginDir when it is built,
// so a defect is reported by NewRecovery and no plugin is ever called.
func TestNewRecovery_FailsClosed(t *testing.T) {
	tests := []newRecoveryFailCase{
		{
			name:     "nil_spec",
			spec:     func(*execHarness) *engine.HealthRecoverySpec { return nil },
			sentinel: engine.ErrInvalidSpec,
		},
		{
			name: "empty_recovery_action_registry",
			spec: func(*execHarness) *engine.HealthRecoverySpec {
				return &engine.HealthRecoverySpec{APIVersion: engine.SpecAPIVersion, Kind: engine.SpecKind, Metadata: engine.SpecMetadata{Name: "empty", SpecVersion: engine.SupportedSpecVersion}}
			},
			sentinel: engine.ErrInvalidSpec,
		},
		{
			name: "S1_ladder_names_unregistered_action",
			spec: func(h *execHarness) *engine.HealthRecoverySpec {
				return withVerdictMapping(h.spec, checkXidA, func(vm *engine.VerdictMapping) { vm.RecoveryActions = []string{"ghost"} })
			},
			sentinel: engine.ErrInvalidSpec,
			mentions: []string{checkXidA, "ghost"},
		},
		{
			name: "S3_duplicate_priority",
			spec: func(h *execHarness) *engine.HealthRecoverySpec {
				return withRecoveryAction(h.spec, actionReboot, func(a *engine.RecoveryActionSpec) { a.Priority = 1 })
			},
			sentinel: engine.ErrInvalidSpec,
			mentions: []string{"1", actionEscalate, actionReboot},
		},
		{
			name: "S3_duplicate_id",
			spec: func(h *execHarness) *engine.HealthRecoverySpec {
				return withRecoveryAction(h.spec, actionEscalate, func(a *engine.RecoveryActionSpec) { a.ID = actionReboot })
			},
			sentinel: engine.ErrInvalidSpec,
			mentions: []string{actionReboot},
		},
		{
			name: "S4_empty_ladder",
			spec: func(h *execHarness) *engine.HealthRecoverySpec {
				return withVerdictMapping(h.spec, checkXidA, func(vm *engine.VerdictMapping) { vm.RecoveryActions = []string{} })
			},
			sentinel: engine.ErrInvalidSpec,
			mentions: []string{checkXidA},
		},
		{
			name: "S5_duplicate_verdict",
			spec: func(h *execHarness) *engine.HealthRecoverySpec {
				// xid_c's ladder [escalate] differs from xid_a's [reboot,
				// escalate], so the duplicate cannot be resolved by picking
				// either mapping.
				return withVerdictMapping(h.spec, checkXidC, func(vm *engine.VerdictMapping) { vm.Verdict = checkXidA })
			},
			sentinel: engine.ErrInvalidSpec,
			mentions: []string{checkXidA},
		},
		{
			name: "S6_plugin_is_a_path",
			spec: func(h *execHarness) *engine.HealthRecoverySpec {
				return withRecoveryAction(h.spec, actionReboot, func(a *engine.RecoveryActionSpec) { a.Plugin = "../../../../bin/sh" })
			},
			sentinel: engine.ErrInvalidSpec,
			mentions: []string{actionReboot, "../../../../bin/sh"},
		},
		{
			name: "S6_plugin_with_backslash",
			spec: func(h *execHarness) *engine.HealthRecoverySpec {
				return withRecoveryAction(h.spec, actionReboot, func(a *engine.RecoveryActionSpec) { a.Plugin = `sub\os-reboot` })
			},
			sentinel: engine.ErrInvalidSpec,
			mentions: []string{actionReboot, `"sub\\os-reboot"`},
		},
		{
			name: "S6_plugin_is_dot",
			spec: func(h *execHarness) *engine.HealthRecoverySpec {
				return withRecoveryAction(h.spec, actionReboot, func(a *engine.RecoveryActionSpec) { a.Plugin = "." })
			},
			sentinel: engine.ErrInvalidSpec,
			mentions: []string{actionReboot, `"."`},
		},
		{
			name: "S6_plugin_is_dotdot",
			spec: func(h *execHarness) *engine.HealthRecoverySpec {
				return withRecoveryAction(h.spec, actionReboot, func(a *engine.RecoveryActionSpec) { a.Plugin = ".." })
			},
			sentinel: engine.ErrInvalidSpec,
			mentions: []string{actionReboot, `".."`},
		},
		{
			// pluginDir is required: empty is rejected like a directory with
			// no plugins, naming every action in registry order.
			name:      "empty_plugin_dir",
			pluginDir: func(*execHarness) string { return "" },
			sentinel:  engine.ErrPluginUnavailable,
			mentions:  []string{actionMaintenance, pluginMaintenance, actionEscalate, pluginEscalation, actionReboot, pluginReboot, actionHold, pluginHold},
			ordered:   true,
		},
		{
			// maintenance-approver and hold-plugin are working executables,
			// escalation-formatter is present but mode 0644, and os-reboot is
			// missing: both a non-executable and a missing binary are
			// reported, in registry order.
			name:      "several_actions_unresolvable",
			pluginDir: makeUnresolvablePluginDir,
			sentinel:  engine.ErrPluginUnavailable,
			// Registry order in the fixture spec is maintenance, escalate, reboot, hold.
			mentions: []string{actionEscalate, pluginEscalation, actionReboot, pluginReboot},
			ordered:  true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runNewRecoveryFailsClosedCase(t, tc)
		})
	}
}

// 2.7 (construction): two actions sharing one plugin binary with different args
// resolve separately, so each executes with its own Args from the spec.
func TestNewRecovery_ResolvesPerAction(t *testing.T) {
	h := newExecHarness(t)
	spec := &engine.HealthRecoverySpec{
		APIVersion: engine.SpecAPIVersion,
		Kind:       engine.SpecKind,
		Metadata:   engine.SpecMetadata{Name: "shared-plugin", SpecVersion: engine.SupportedSpecVersion},
		TestSuites: []engine.TestSuite{{ID: "passive-suite", Tests: []string{"em-check"}}},
		RecoveryActionRegistry: []engine.RecoveryActionSpec{
			{
				ID:               "em-approve",
				Priority:         0,
				ApplicableEntity: engine.ActionScopeNode,
				Plugin:           "gce-emergent-maintenance-plugin",
				Args:             []string{"execute"},
				Lifecycle:        engine.LifecycleTerminalEscalation,
			},
			{
				ID:               "em-status",
				Priority:         1,
				ApplicableEntity: engine.ActionScopeNode,
				Plugin:           "gce-emergent-maintenance-plugin",
				Args:             []string{"status", "--json"},
				Lifecycle:        engine.LifecycleResumeAfterAction,
			},
		},
		VerdictMappings: []engine.VerdictMapping{
			{Verdict: checkXidA, RecoveryActions: []string{"em-approve"}, ValidationSuite: "passive-suite"},
		},
	}
	dir := t.TempDir()
	writePlugins(t, dir, map[string]string{"FAKE_MODE": "argv"}, "gce-emergent-maintenance-plugin")
	eng, err := engine.NewRecovery(spec, dir, h.options()...)
	if err != nil || eng == nil {
		t.Fatalf("NewRecovery() = (%+v, %v), want constructed engine", eng, err)
	}
	for _, tc := range []struct {
		plan     engine.RecoveryResult
		wantArgs []string
	}{
		{plan: terminal("em-approve"), wantArgs: []string{"execute"}},
		{plan: resume("em-status"), wantArgs: []string{"status", "--json"}},
	} {
		got, err := eng.Execute(context.Background(), planOnly(tc.plan))
		if err != nil {
			t.Fatalf("%s: Execute() unexpected error: %v", tc.plan.ActionType, err)
		}
		var gotArgs []string
		if err := json.Unmarshal([]byte(got.Command), &gotArgs); err != nil {
			t.Fatalf("%s: Command = %q, want JSON argv: %v", tc.plan.ActionType, got.Command, err)
		}
		if diff := cmp.Diff(tc.wantArgs, gotArgs); diff != "" {
			t.Errorf("%s: argv diff (-want +got):\n%s", tc.plan.ActionType, diff)
		}
	}
}

// 3.8 X3: Execute fails closed before calling a plugin.
func TestExecute_FailsClosedBeforePlugin(t *testing.T) {
	g0 := gpu(0).Target
	tests := []struct {
		name     string
		engine   func(h *execHarness) *engine.Recovery
		plan     engine.RecoveryResult
		req      func(plan engine.RecoveryResult) engine.RecoveryExecuteRequest // default planOnly
		ctx      func() context.Context
		sentinel error
		// plain: the error must match none of the engine's sentinels.
		plain    bool
		mentions []string
	}{
		{
			name:     "action_not_in_registry",
			plan:     resume("ghost"),
			mentions: []string{"ghost"},
		},
		{
			name: "empty_action_type",
			plan: engine.RecoveryResult{Outcome: engine.ResumeAfterAction, Targets: []engine.Entity{nodeEntity()}},
		},
		{
			name: "ctx_already_cancelled",
			plan: resume(actionReboot),
			ctx: func() context.Context {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx
			},
			sentinel: context.Canceled,
		},
		{
			name:   "nil_engine",
			engine: func(*execHarness) *engine.Recovery { return nil },
			plan:   resume(actionReboot),
		},
		{
			name:     "zero_value_engine",
			engine:   func(*execHarness) *engine.Recovery { return &engine.Recovery{} },
			plan:     resume(actionReboot),
			sentinel: engine.ErrInvalidSpec,
		},
		{
			// Journey context requested but the latest detection run has no
			// FAIL check: nothing to report, so a request error before the
			// plugin is called (and before any journey log is written).
			name: "journey_requested_but_latest_detection_run_has_no_fail_check",
			plan: terminal(actionEscalate),
			req: func(plan engine.RecoveryResult) engine.RecoveryExecuteRequest {
				return execReq(plan,
					detHistory(detRun(detCheck(g0, checkXidA)), detRun(detCheckWithResult(g0, checkXidA, engine.CheckPass), detCheckWithResult(g0, checkXidB, engine.CheckNoResult))),
					diag(gpu(0, checkXidA)), history(actionReboot))
			},
			mentions: []string{actionEscalate, "no failing check in the latest detection run"},
			plain:    true,
		},
		{
			name: "journey_requested_but_no_detection_run",
			plan: terminal(actionEscalate),
			req: func(plan engine.RecoveryResult) engine.RecoveryExecuteRequest {
				return execReq(plan, detHistory(), diag(gpu(0, checkXidA)), history())
			},
			mentions: []string{actionEscalate, "no failing check in the latest detection run"},
			plain:    true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newExecHarness(t)
			eng := h.engine()
			if tc.engine != nil {
				eng = tc.engine(h)
			}
			ctx := context.Background()
			if tc.ctx != nil {
				ctx = tc.ctx()
			}
			req := planOnly(tc.plan)
			if tc.req != nil {
				req = tc.req(tc.plan)
			}
			got, err := eng.Execute(ctx, req)
			wantExecErr(t, got, err, tc.mentions...)
			if tc.sentinel != nil && !errors.Is(err, tc.sentinel) {
				t.Errorf("Execute() error = %v, want errors.Is(err, %v)", err, tc.sentinel)
			}
			if tc.plain {
				for _, s := range []error{engine.ErrInvalidSpec, engine.ErrPluginUnavailable, engine.ErrLadderExhausted} {
					if errors.Is(err, s) {
						t.Errorf("Execute() error = %v also matches %v, want a plain request error", err, s)
					}
				}
			}
			wantCalls(t, h, 0)
			// Nothing is written under <log-dir>: no journey_logs/ directory,
			// so no <journey_id>/ or history_journey.json either.
			if _, err := os.Stat(filepath.Join(h.logDir, "journey_logs")); !os.IsNotExist(err) {
				t.Errorf("journey_logs stat = %v, want nothing created under <log-dir> when Execute fails closed", err)
			}
		})
	}

	t.Run("action_without_requireJourneyContext_succeeds_with_no_fail_check", func(t *testing.T) {
		h := newExecHarness(t)
		h.command = "sudo systemctl reboot"
		plan := resume(actionReboot)
		req := execReq(plan,
			detHistory(detRun(detCheck(g0, checkXidA)), detRun(detCheckWithResult(g0, checkXidA, engine.CheckPass), detCheckWithResult(g0, checkXidB, engine.CheckNoResult))),
			diag(gpu(0, checkXidA)), history(actionReboot))
		got, err := h.execute(req)
		wantExecOK(t, got, err, plan, "sudo systemctl reboot")
	})
}

func assertDirsMode(t *testing.T, dirs []string, wantMode os.FileMode, suffix string) {
	t.Helper()
	for _, dir := range dirs {
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("stat %s: %v", dir, err)
		}
		if got := info.Mode().Perm(); got != wantMode {
			t.Errorf("%s mode = %04o, want %04o%s", dir, got, wantMode, suffix)
		}
	}
}

func assertLogDirOnlyContainsJourneyLogs(t *testing.T, logDir string) {
	t.Helper()
	entries, err := os.ReadDir(logDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "journey_logs" {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("logDir entries = %q, want only journey_logs", names)
	}
}

func testJourneyLogFileContents(t *testing.T) {
	t.Helper()
	h := newExecHarness(t)
	req := escalationJourney()
	if _, err := h.execute(req); err != nil {
		t.Fatal(err)
	}
	got := readJourneyLog(t, h.journeyLogPath(fixtureJourneyID))
	want := engine.JourneyLog{
		Detection:  req.DetectionHistory,
		Diagnostic: req.DiagnosticHistory,
		Recovery:   req.RecoveryHistory,
		Validation: req.ValidationHistory,
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("journey log on disk differs from the input (-want +got):\n%s", diff)
	}
}

func testJourneyLogRerunOverwrites(t *testing.T) {
	t.Helper()
	h := newExecHarness(t)
	path := h.journeyLogPath(fixtureJourneyID)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"stale":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	req := escalationJourney()
	if _, err := h.execute(req); err != nil {
		t.Fatal(err)
	}
	want := engine.JourneyLog{
		Detection:  req.DetectionHistory,
		Diagnostic: req.DiagnosticHistory,
		Recovery:   req.RecoveryHistory,
		Validation: req.ValidationHistory,
	}
	if diff := cmp.Diff(want, readJourneyLog(t, path)); diff != "" {
		t.Errorf("journey log after re-run differs from the new histories (-want +got):\n%s", diff)
	}
	b, _ := os.ReadFile(path)
	if strings.Contains(string(b), `"stale"`) {
		t.Errorf("journey log still holds stale content")
	}
}

func testJourneyLogNotWrittenWithoutFlag(t *testing.T) {
	t.Helper()
	h := newExecHarness(t)
	if _, err := h.execute(planOnly(resume(actionReboot))); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(h.logDir, "journey_logs")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("journey_logs/ exists after a reboot action (err=%v), want no directory or file", err)
	}
}

func testJourneyLogNonUUIDNotWritten(t *testing.T) {
	t.Helper()
	for _, id := range []string{"", "..", "../escape", `..\escape`, "not-a-uuid"} {
		h := newExecHarness(t)
		_, preq, err := h.executeEcho(context.Background(), withJourneyID(escalationJourney(), id))
		if err != nil {
			t.Fatalf("journey_id %q: Execute() error %v, want nil (a bad id is a soft write failure)", id, err)
		}
		wantCalls(t, h, 1)
		if got := preq.Journey; got == nil || got.JourneyLogDir != "" {
			t.Errorf("journey_id %q: Journey = %+v, want non-nil with empty JourneyLogDir", id, got)
		}
		entries, _ := os.ReadDir(h.logDir)
		if len(entries) != 0 {
			t.Errorf("journey_id %q: log dir not empty after Execute: %v", id, entries)
		}
	}
}

func testJourneyLogNeverDeleted(t *testing.T) {
	t.Helper()
	h := newExecHarness(t)
	if _, err := h.execute(escalationJourney()); err != nil {
		t.Fatal(err)
	}
	if _, err := h.execute(withJourneyID(escalationJourney(), otherJourneyID)); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{fixtureJourneyID, otherJourneyID} {
		if _, err := os.Stat(h.journeyLogPath(id)); err != nil {
			t.Errorf("journey log for %s missing: %v", id, err)
		}
	}
}

func testJourneyLogDirsMode0700(t *testing.T) {
	t.Helper()
	oldUmask := syscall.Umask(0o022)
	defer syscall.Umask(oldUmask)
	h := newExecHarness(t)
	if err := os.Chmod(h.logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := h.execute(escalationJourney()); err != nil {
		t.Fatal(err)
	}
	assertDirsMode(t, []string{filepath.Join(h.logDir, "journey_logs"), h.journeyLogDir(fixtureJourneyID)}, 0o700, "")
	if info, err := os.Stat(h.logDir); err != nil {
		t.Fatal(err)
	} else if got := info.Mode().Perm(); got != 0o755 {
		t.Errorf("logDir mode = %04o, want 0755 unchanged", got)
	}
}

func testJourneyLogExistingDirsUnchanged(t *testing.T) {
	t.Helper()
	h := newExecHarness(t)
	logsDir := filepath.Join(h.logDir, "journey_logs")
	jDir := h.journeyLogDir(fixtureJourneyID)
	for _, dir := range []string{logsDir, jDir} {
		if err := os.Mkdir(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	logInfo, err := os.Stat(h.logDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.execute(escalationJourney()); err != nil {
		t.Fatal(err)
	}
	// <log-dir> itself is unchanged: same mode, and journey_logs/ is
	// still its only entry.
	if info, err := os.Stat(h.logDir); err != nil {
		t.Fatal(err)
	} else if info.Mode() != logInfo.Mode() {
		t.Errorf("logDir mode = %v, want %v unchanged", info.Mode(), logInfo.Mode())
	}
	assertLogDirOnlyContainsJourneyLogs(t, h.logDir)
	if _, err := os.Stat(h.journeyLogPath(fixtureJourneyID)); err != nil {
		t.Fatalf("journey log missing: %v", err)
	}
	assertDirsMode(t, []string{logsDir, jDir}, 0o750, " unchanged")
}

// 3.9 X4: journey-log side effects on disk.
func TestExecute_JourneyLogOnDisk(t *testing.T) {
	t.Run("file_contents_match_the_inputs", testJourneyLogFileContents)
	t.Run("rerun_overwrites", testJourneyLogRerunOverwrites)
	t.Run("nothing_written_without_requireJourneyContext", testJourneyLogNotWrittenWithoutFlag)
	t.Run("journey_id_that_is_not_a_uuid_is_not_written", testJourneyLogNonUUIDNotWritten)
	t.Run("logs_are_never_deleted", testJourneyLogNeverDeleted)
	t.Run("directories_created_with_mode_0700", testJourneyLogDirsMode0700)
	t.Run("existing_directories_used_as_is", testJourneyLogExistingDirsUnchanged)
}

// 3.9 X4: Execute creates a missing <log-dir> (and any missing parents) with
// mode 0700 only when an action with requireJourneyContext: true writes a
// journey log.
func TestExecute_JourneyLogAutoCreatesLogDir(t *testing.T) {
	t.Run("creates_missing_log_dir_and_parents_with_mode_0700", func(t *testing.T) {
		oldUmask := syscall.Umask(0o022)
		defer syscall.Umask(oldUmask)

		h := newExecHarness(t)
		parent := filepath.Join(t.TempDir(), "missing-parent")
		logDir := filepath.Join(parent, "logs")
		req := escalationJourney()

		_, preq, err := h.executeEcho(context.Background(), req, engine.WithLogDir(logDir))
		if err != nil {
			t.Fatalf("Execute() unexpected error: %v", err)
		}
		wantDir := filepath.Join(logDir, "journey_logs", fixtureJourneyID)
		if preq.Journey == nil || preq.Journey.JourneyLogDir != wantDir {
			t.Fatalf("JourneyLogDir = %v, want %q", preq.Journey, wantDir)
		}
		wantLog := engine.JourneyLog{
			Detection:  req.DetectionHistory,
			Diagnostic: req.DiagnosticHistory,
			Recovery:   req.RecoveryHistory,
			Validation: req.ValidationHistory,
		}
		if diff := cmp.Diff(wantLog, readJourneyLog(t, filepath.Join(wantDir, "history_journey.json"))); diff != "" {
			t.Errorf("journey log differs (-want +got):\n%s", diff)
		}
		assertDirsMode(t, []string{parent, logDir, filepath.Join(logDir, "journey_logs"), wantDir}, 0o700, "")
	})
	t.Run("missing_log_dir_not_created_without_requireJourneyContext", func(t *testing.T) {
		h := newExecHarness(t)
		parent := filepath.Join(t.TempDir(), "missing-parent")
		logDir := filepath.Join(parent, "logs")
		if _, _, err := h.executeEcho(context.Background(), planOnly(resume(actionReboot)), engine.WithLogDir(logDir)); err != nil {
			t.Fatalf("Execute() unexpected error: %v", err)
		}
		if _, err := os.Stat(parent); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("stat(%s) err = %v, want os.ErrNotExist", parent, err)
		}
	})
	t.Run("missing_log_dir_not_created_for_invalid_journey_id", func(t *testing.T) {
		h := newExecHarness(t)
		parent := filepath.Join(t.TempDir(), "missing-parent")
		logDir := filepath.Join(parent, "logs")
		_, preq, err := h.executeEcho(context.Background(), withJourneyID(escalationJourney(), "not-a-uuid"), engine.WithLogDir(logDir))
		if err != nil {
			t.Fatalf("Execute() unexpected error: %v", err)
		}
		if preq.Journey == nil || preq.Journey.JourneyLogDir != "" {
			t.Errorf("Journey = %+v, want non-nil with empty JourneyLogDir", preq.Journey)
		}
		if _, err := os.Stat(parent); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("stat(%s) err = %v, want os.ErrNotExist", parent, err)
		}
	})
}
