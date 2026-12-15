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

// White-box tests for the orchestrator. The black-box contract tests in
// package engine_test cover the documented behaviour; these cover what the
// contract can't reach: engine results the contract never returns, panics,
// and the exact files left behind.
package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/internal/plugin/fake"
	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/internal/plugin/runner"
	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/plugin/api"

	"github.com/google/go-cmp/cmp"
)

// TestRun_Routing checks engine results the contract tests never return.
func TestRun_Routing(t *testing.T) {
	// As after a crash between saving the first step and saving its report: the
	// customer never saw the step, so loading drops it and resume has nothing to check.
	crashed := testJourney(1)
	crashed.Validation.Runs = nil
	badOutcome := testJourney(1)
	badOutcome.Recovery.Runs[0].Result.Outcome = "BOGUS"
	tests := []struct {
		name       string
		open       *Journey       // Saved as the open journey first.
		resume     bool           // Run with ResumeAfterRecovery.
		statuses   []HealthStatus // Detection results, in order.
		decisions  []Decision     // Validation decisions, in order.
		reportType ReportType     // ReportType on emitted reports.
		missing    string         // What Validation leaves out; see fakeEngines.
		wantCalls  []string
		wantErr    error // Nil means any error.
	}{
		{
			name:      "unknown_decision",
			statuses:  []HealthStatus{Healthy},
			decisions: []Decision{""},
			wantCalls: []string{"detect", "validate"},
		},
		{
			name:       "unknown_report_type",
			statuses:   []HealthStatus{Healthy},
			decisions:  []Decision{EmitReportAndExit},
			reportType: "BOGUS",
			wantCalls:  []string{"detect", "validate"},
		},
		{
			name:      "no_report",
			statuses:  []HealthStatus{Healthy},
			decisions: []Decision{EmitReportAndExit},
			missing:   "report",
			wantCalls: []string{"detect", "validate"},
		},
		{
			name:    "resume_after_crash",
			open:    crashed,
			resume:  true,
			wantErr: ErrNoOpenJourney,
		},
		{
			name:    "resume_unknown_outcome",
			open:    badOutcome,
			resume:  true,
			wantErr: ErrNoOpenJourney,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeEngines{statuses: tc.statuses, decisions: tc.decisions, reportType: tc.reportType, missing: tc.missing}
			_, err := newTestOrchestrator(t, Config{ResumeAfterRecovery: resumeAction(tc.resume)}, f, tc.open).Run(t.Context())
			if !failedWith(err, tc.wantErr) {
				t.Errorf("Run() error = %v, want %v", err, tc.wantErr)
			}
			if diff := cmp.Diff(tc.wantCalls, f.calls); diff != "" {
				t.Errorf("Run() engine calls diff (-want +got):\n%s", diff)
			}
		})
	}
}

type journeyStep struct {
	name        string
	resume      string // --resume-after-recovery action. Empty means a new run.
	bootID      string
	healthy     bool // Detection finds no fault, so Validation emits a pass.
	wantCalls   []string
	wantErr     error
	wantReprint bool // The run prints the last report again.
	wantOpen    bool // The journey is still open after the run.
}

// TestRun_Journey runs a multi-reboot journey across Run calls until it passes
// and closes. It's the only chain longer than two runs.
func TestRun_Journey(t *testing.T) {
	newRun := []string{"detect", "diagnose", "plan", "execute", "validate"}
	resumed := append([]string{"validate"}, newRun...)
	steps := []journeyStep{
		{name: "new run", bootID: "boot-1", wantCalls: newRun, wantOpen: true},
		// Not the recommended action, so the run reprints the last report.
		{name: "resume with another action", resume: "terminal-step", bootID: "boot-1", wantReprint: true, wantOpen: true},
		{name: "resume after the reboot", resume: testActionReboot, bootID: "boot-2", wantCalls: resumed, wantOpen: true},
		{name: "resume after the second reboot", resume: testActionReboot, bootID: "boot-3", wantCalls: resumed, wantOpen: true},
		{name: "resume after the third reboot", resume: testActionReboot, bootID: "boot-4", wantCalls: resumed, wantOpen: true},
		{name: "resume after the fix", resume: testActionReboot, bootID: "boot-5", healthy: true, wantCalls: []string{"validate", "detect", "validate"}},
		{name: "resume after the journey closed", resume: testActionReboot, bootID: "boot-5", wantErr: ErrNoOpenJourney},
	}
	dir := t.TempDir()
	bootFile := filepath.Join(t.TempDir(), "boot_id")
	var first, last *SummaryReport
	for _, s := range steps {
		report := runJourneyStep(t, dir, bootFile, s, first, last)
		if report != nil {
			if first == nil {
				first = report
			}
			last = report
		}
	}

	// Reprints and suite-selection Validation calls do not add history records.
	want := savedJourney{
		Attempts: map[string][]uint32{detectionFile: {1, 2, 3, 4, 5}, diagnosticFile: {1, 2, 3, 4}, recoveryFile: {1, 2, 3, 4}, validationFile: {1, 2, 3, 4, 5}},
		BootIDs:  []string{"boot-1", "boot-2", "boot-3", "boot-4"},
		// A new run checks every suite in the spec; a resume checks what Validation picked.
		Suites: [][]string{{"suite-a"}, {"retest-suite"}, {"retest-suite"}, {"retest-suite"}, {"retest-suite"}},
	}
	got := summarize(readJourney(t, filepath.Join(dir, "archive", first.JourneyID)))
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("archived journey diff (-want +got):\n%s", diff)
	}
}

func runJourneyStep(t *testing.T, dir, bootFile string, s journeyStep, first, last *SummaryReport) *SummaryReport {
	t.Helper()
	if err := os.WriteFile(bootFile, []byte(s.bootID+"\n"), 0o600); err != nil {
		t.Fatalf("os.WriteFile(%s) = %v", bootFile, err)
	}
	f := stepFakeEngines(s.healthy, s.resume)
	o := newTestOrchestrator(t, Config{StateDir: dir, ResumeAfterRecovery: s.resume, BootIDFile: bootFile}, f, nil)
	report, err := o.Run(t.Context())
	if !errors.Is(err, s.wantErr) {
		t.Fatalf("%s: Run() = %v, want %v", s.name, err, s.wantErr)
	}
	if diff := cmp.Diff(s.wantCalls, f.calls); diff != "" {
		t.Errorf("%s: Run() engine calls diff (-want +got):\n%s", s.name, diff)
	}
	if gotOpen := journeyOpen(dir); gotOpen != s.wantOpen {
		t.Errorf("%s: journey open after Run() = %t, want %t", s.name, gotOpen, s.wantOpen)
	}
	if err != nil {
		return nil
	}
	if first != nil && report.JourneyID != first.JourneyID {
		t.Errorf("%s: Run() report journey ID = %q, want %q", s.name, report.JourneyID, first.JourneyID)
	}
	if s.wantReprint {
		if diff := cmp.Diff(last, report); diff != "" {
			t.Errorf("%s: Run() report differs from the last one (-want +got):\n%s", s.name, diff)
		}
	}
	return report
}

func stepFakeEngines(healthy bool, resume string) *fakeEngines {
	f := &fakeEngines{statuses: []HealthStatus{Unhealthy}, decisions: []Decision{EmitReportAndExit}, reportType: RecoveryReport}
	if healthy {
		f.statuses, f.reportType = []HealthStatus{Healthy}, PassReport
	}
	if resume != "" {
		f.decisions = []Decision{TriggerRetest, EmitReportAndExit}
	}
	return f
}

// TestRun_TerminalEscalation checks that a terminal escalation leaves the
// journey open, that a resume with another action then reprints it, and that a
// resume with the terminal action archives the journey and starts a new one
// without warning that it archived an open journey.
func TestRun_TerminalEscalation(t *testing.T) {
	dir := t.TempDir()
	step := terminalStep()
	var logs bytes.Buffer
	run := func(resume string) (*SummaryReport, []string) {
		t.Helper()
		logs.Reset()
		f := &fakeEngines{statuses: []HealthStatus{Unhealthy}, decisions: []Decision{EmitReportAndExit}, reportType: RecoveryReport, step: &step}
		cfg := Config{StateDir: dir, ResumeAfterRecovery: resume, Logger: slog.New(slog.NewTextHandler(&logs, nil))}
		report, err := newTestOrchestrator(t, cfg, f, nil).Run(t.Context())
		if err != nil {
			t.Fatalf("Run(resume %q) = %v", resume, err)
		}
		return report, f.calls
	}

	first, _ := run("")
	if !journeyOpen(dir) {
		t.Fatal("journey isn't open after a terminal escalation")
	}
	reprint, calls := run(testActionReboot)
	if diff := cmp.Diff(first, reprint); diff != "" || len(calls) != 0 {
		t.Errorf("resume with another action called engines %q, want none and the last report (-want +got):\n%s", calls, diff)
	}
	second, calls := run(testActionTerminal)
	if diff := cmp.Diff([]string{"detect", "diagnose", "plan", "execute", "validate"}, calls); diff != "" {
		t.Errorf("resume with the terminal action: engine calls diff (-want +got):\n%s", diff)
	}
	if strings.Contains(logs.String(), "archiving previous journey") {
		t.Errorf("resume with the terminal action warned about archiving the previous journey, want an info log:\n%s", logs.String())
	}
	if second.JourneyID == first.JourneyID {
		t.Errorf("resume with the terminal action kept journey %q, want a new one", first.JourneyID)
	}
	// Each journey has the one attempt: the old one archived, the new one open.
	want := map[string][]uint32{detectionFile: {1}, diagnosticFile: {1}, recoveryFile: {1}, validationFile: {1}}
	for _, path := range []string{filepath.Join(dir, "archive", first.JourneyID), journeyPath(dir)} {
		if diff := cmp.Diff(want, summarize(readJourney(t, path)).Attempts); diff != "" {
			t.Errorf("saved attempts in %s diff (-want +got):\n%s", path, diff)
		}
	}
}

func TestRun_RejectsBadStep(t *testing.T) {
	dir := t.TempDir()
	step := RecoveryResult{Outcome: ResumeAfterAction, ActionType: testActionReboot} // No command.
	f := &fakeEngines{statuses: []HealthStatus{Unhealthy}, decisions: []Decision{TriggerRetest, EmitReportAndExit}, reportType: RecoveryReport, step: &step}
	if _, err := newTestOrchestrator(t, Config{StateDir: dir, ResumeAfterRecovery: testActionReboot}, f, testJourney(1)).Run(t.Context()); err == nil {
		t.Fatal("Run() = nil error, want an error")
	}
	if got := len(readJourney(t, journeyPath(dir)).Recovery.Runs); got != 1 {
		t.Errorf("Run() left %d saved steps, want 1", got)
	}
}

// TestRun_ArchivesOpenJourney covers the bad-history cases the contract tests
// don't: files that all lack a journey ID, and a missing file.
func TestRun_ArchivesOpenJourney(t *testing.T) {
	tests := []struct {
		name       string
		file       string // Journey file to replace before the run.
		contents   string // New contents of file. Empty means delete it.
		wantReason string // Substring expected in the resume error.
	}{
		{name: "no_journey_id", file: detectionFile, contents: `{"schema_version": 1, "runs": []}`, wantReason: "want a UUID"},
		{name: "missing_file", file: recoveryFile, wantReason: "reading " + recoveryFile},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeJourney(t, stateDir(dir), testJourney(1))
			path := filepath.Join(journeyPath(dir), tc.file)
			if err := os.Remove(path); err != nil {
				t.Fatalf("os.Remove(%s) = %v", path, err)
			}
			if tc.contents != "" {
				if err := os.WriteFile(path, []byte(tc.contents), 0o600); err != nil {
					t.Fatalf("os.WriteFile(%s) = %v", path, err)
				}
			}
			before := readFiles(t, journeyPath(dir))
			rf := &fakeEngines{}
			_, err := newTestOrchestrator(t, Config{StateDir: dir, ResumeAfterRecovery: testActionReboot}, rf, nil).Run(t.Context())
			if !errors.Is(err, ErrNoOpenJourney) || !strings.Contains(err.Error(), tc.wantReason) {
				t.Errorf("resume Run() = %v, want %v with %q", err, ErrNoOpenJourney, tc.wantReason)
			}
			if len(rf.calls) != 0 {
				t.Errorf("resume Run() called engines %q, want none", rf.calls)
			}
			if _, err := os.Stat(filepath.Join(dir, "archive")); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("resume Run() created archive: %v", err)
			}
			if diff := cmp.Diff(before, readFiles(t, journeyPath(dir))); diff != "" {
				t.Errorf("resume Run() modified journey/ (-before +after):\n%s", diff)
			}

			f := &fakeEngines{statuses: []HealthStatus{Healthy}, decisions: []Decision{EmitReportAndExit}}
			report, err := newTestOrchestrator(t, Config{StateDir: dir}, f, nil).Run(t.Context())
			if err != nil {
				t.Fatalf("Run() = %v", err)
			}
			if _, err := os.Stat(filepath.Join(dir, "archive", testJourneyID)); err != nil {
				t.Errorf("Run() didn't archive the open journey to %s: %v", testJourneyID, err)
			}
			if report.JourneyID == testJourneyID {
				t.Fatalf("Run() report journey ID = %q, want a new journey", report.JourneyID)
			}
		})
	}
}

// TestRun_EnginePanics checks that a panic in an engine becomes an error, and
// what the run saved before it.
func TestRun_EnginePanics(t *testing.T) {
	dir := t.TempDir()
	f := &fakeEngines{statuses: []HealthStatus{Unhealthy}, failAt: "validate", panics: true}
	if _, err := newTestOrchestrator(t, Config{StateDir: dir}, f, nil).Run(t.Context()); err == nil {
		t.Error("Run() = nil error, want an error")
	}
	if diff := cmp.Diff([]string{"detect", "diagnose", "plan", "execute", "validate"}, f.calls); diff != "" {
		t.Errorf("Run() engine calls diff (-want +got):\n%s", diff)
	}
	// The customer never saw the step, so it isn't saved.
	want := map[string][]uint32{detectionFile: {1}, diagnosticFile: {1}}
	if diff := cmp.Diff(want, summarize(readJourney(t, journeyPath(dir))).Attempts); diff != "" {
		t.Errorf("Run() saved attempts diff (-want +got):\n%s", diff)
	}
}

// TestRun_Cancelled checks that a cancelled run returns an error, not a report.
func TestRun_Cancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got, err := newTestOrchestrator(t, Config{}, &fakeEngines{}, nil).Run(ctx); err == nil {
		t.Errorf("Run(cancelled ctx) = %+v, want error", got)
	}
}

// TestRun_LeavesJourneyUntouched covers runs that must not write: they call no
// engine and leave every file under journey/ as it was.
func TestRun_LeavesJourneyUntouched(t *testing.T) {
	// As after a crash in attempt 2, before its report was saved.
	unfinished := testJourney(1)
	unfinished.Detection.Runs = append(unfinished.Detection.Runs, DetectionRun{Attempt: 2, Result: DetectionResult{Status: Unhealthy}})
	terminal := testJourney(1)
	terminal.Recovery.Runs[0].Result = terminalStep()
	tests := []struct {
		name      string
		open      *Journey
		resume    string
		cancelled bool  // Run with a cancelled context.
		noArchive bool  // archive is a file, so nothing can be archived.
		wantErr   error // Nil means the run reprints the last report.
	}{
		{name: "reprint_with_unfinished_attempt", open: unfinished, resume: testActionTerminal},
		{name: "cancelled_new_run", open: testJourney(1), cancelled: true, wantErr: context.Canceled},
		{name: "cancelled_reprint", open: testJourney(1), resume: testActionTerminal, cancelled: true, wantErr: context.Canceled},
		{name: "terminal_resume_archive_fails", open: terminal, resume: testActionTerminal, noArchive: true, wantErr: syscall.ENOTDIR},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.noArchive {
				if err := os.WriteFile(filepath.Join(dir, "archive"), nil, 0o600); err != nil {
					t.Fatalf("os.WriteFile(archive) = %v", err)
				}
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.cancelled {
				cancel()
			}
			f := &fakeEngines{}
			o := newTestOrchestrator(t, Config{StateDir: dir, ResumeAfterRecovery: tc.resume}, f, tc.open)
			before := readFiles(t, journeyPath(dir))
			got, err := o.Run(ctx)
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("Run() = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr == nil {
				want := tc.open.Validation.Runs[len(tc.open.Validation.Runs)-1].Result.SummaryReport
				if diff := cmp.Diff(want, got); diff != "" {
					t.Errorf("Run() report diff (-want +got):\n%s", diff)
				}
			}
			if len(f.calls) != 0 {
				t.Errorf("Run() called engines %q, want none", f.calls)
			}
			if diff := cmp.Diff(before, readFiles(t, journeyPath(dir))); diff != "" {
				t.Errorf("Run() modified journey/ (-before +after):\n%s", diff)
			}
		})
	}
}

// TestRun_UnreadableBootID checks that a resume doesn't warn about an unchanged
// boot ID when the boot ID couldn't be read then or now.
func TestRun_UnreadableBootID(t *testing.T) {
	open := testJourney(1)
	open.Recovery.Runs[0].BootID = ""
	var logs bytes.Buffer
	cfg := Config{
		ResumeAfterRecovery: testActionReboot,
		BootIDFile:          filepath.Join(t.TempDir(), "missing"),
		Logger:              slog.New(slog.NewTextHandler(&logs, nil)),
	}
	f := &fakeEngines{statuses: []HealthStatus{Healthy}, decisions: []Decision{TriggerRetest, EmitReportAndExit}}
	if _, err := newTestOrchestrator(t, cfg, f, open).Run(t.Context()); err != nil {
		t.Fatalf("Run() = %v", err)
	}
	if strings.Contains(logs.String(), "boot ID hasn't changed") {
		t.Errorf("Run() warned that the boot ID hasn't changed, but it was never readable:\n%s", logs.String())
	}
}

// testPluginDir populates a temp directory with executable stubs for every
// plugin name in spec's recoveryActionRegistry.
func testPluginDir(t *testing.T, spec *HealthRecoverySpec) string {
	t.Helper()
	dir := t.TempDir()
	for _, a := range spec.RecoveryActionRegistry {
		// Only bare names: a stub must never be written outside dir.
		if a.Plugin == "" || a.Plugin == "." || a.Plugin == ".." || filepath.Base(a.Plugin) != a.Plugin {
			continue
		}
		path := filepath.Join(dir, a.Plugin)
		if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
			t.Fatalf("writing %s: %v", path, err)
		}
	}
	return dir
}

func TestNew(t *testing.T) {
	bootFile := writeBootID(t, testBootID)
	spec := testSpec(t)
	pluginDir := testPluginDir(t, spec)

	assertDefaultNewOrchestrator(t, spec, bootFile, pluginDir)
	assertExplicitLogDirAndNode(t, spec, bootFile, pluginDir)
	assertPartialEnginesOverride(t, bootFile)
	assertNewConfigErrors(t, spec, bootFile, pluginDir)
}

func assertDefaultNewOrchestrator(t *testing.T, spec *HealthRecoverySpec, bootFile, pluginDir string) {
	t.Helper()
	o, err := New(Config{
		Spec:          spec,
		BootIDFile:    bootFile,
		Platform:      "gb200",
		TestPlugins:   fakeTestPlugins(t, "test-a-plugin"),
		PluginDir:     pluginDir,
		PluginTimeout: 7 * time.Second,
	})
	if err != nil {
		t.Fatalf("New() = %v", err)
	}
	// Every engine is the real one. Detection gets the platform, and the
	// others share the orchestrator's spec.
	if d, ok := o.detection.(*Detection); !ok || d.platform != "gb200" {
		t.Errorf("New() detection = %T, want *Detection for platform gb200", o.detection)
	}
	if d, ok := o.diagnostic.(*Diagnostic); !ok || d.spec != spec {
		t.Errorf("New() diagnostic = %T, want *Diagnostic with the orchestrator's spec", o.diagnostic)
	}
	assertDefaultRecoveryEngine(t, o.recovery, spec)
	if v, ok := o.validation.(*Validation); !ok || v.spec != spec {
		t.Errorf("New() validation = %T, want *Validation with the orchestrator's spec", o.validation)
	}
}

func assertDefaultRecoveryEngine(t *testing.T, eng RecoveryEngine, spec *HealthRecoverySpec) {
	t.Helper()
	r, ok := eng.(*Recovery)
	if !ok || r.spec != spec {
		t.Fatalf("New() recovery = %T, want *Recovery with the orchestrator's spec", eng)
	}
	if len(r.plugins) != len(spec.RecoveryActionRegistry) {
		t.Errorf("len(recovery.plugins) = %d, want %d", len(r.plugins), len(spec.RecoveryActionRegistry))
	}
	if r.logDir != DefaultLogDir {
		t.Errorf("recovery.logDir = %q, want DefaultLogDir %q", r.logDir, DefaultLogDir)
	}
	wantNode := api.NodeIdentity{BootID: testBootID}
	if diff := cmp.Diff(wantNode, r.node); diff != "" {
		t.Errorf("recovery.node mismatch (-want +got):\n%s", diff)
	}
}

func assertExplicitLogDirAndNode(t *testing.T, spec *HealthRecoverySpec, bootFile, pluginDir string) {
	t.Helper()
	// Explicit LogDir and Node (including BootID) are preserved without
	// overwriting BootID from BootIDFile.
	explicitLogDir := filepath.Join(t.TempDir(), "logs")
	explicitNode := api.NodeIdentity{InstanceName: "custom-node", Zone: "us-west1-b", ProjectNumber: "123456789", BootID: "explicit-boot"}
	oExplicit, err := New(Config{
		Spec:        spec,
		BootIDFile:  bootFile,
		Platform:    "gb200",
		TestPlugins: fakeTestPlugins(t, "test-a-plugin"),
		PluginDir:   pluginDir,
		LogDir:      explicitLogDir,
		Node:        explicitNode,
	})
	if err != nil {
		t.Fatalf("New(explicit LogDir/Node) = %v", err)
	}
	rExplicit := oExplicit.recovery.(*Recovery)
	if rExplicit.logDir != explicitLogDir {
		t.Errorf("explicit recovery.logDir = %q, want %q", rExplicit.logDir, explicitLogDir)
	}
	if diff := cmp.Diff(explicitNode, rExplicit.node); diff != "" {
		t.Errorf("explicit recovery.node mismatch (-want +got):\n%s", diff)
	}
}

func assertPartialEnginesOverride(t *testing.T, bootFile string) {
	t.Helper()
	// A partial Engines override leaves the other engines real.
	f := &fakeEngines{}
	o, err := New(Config{SpecPath: testdataPath(t, "partial_engines_spec.yaml"), BootIDFile: bootFile, Platform: "gb300", Engines: &Engines{Recovery: f}, TestPlugins: fakeTestPlugins(t, "test-a-plugin")})
	if err != nil {
		t.Fatalf("New(SpecPath) = %v", err)
	}
	if d, ok := o.detection.(*Detection); !ok || d.platform != "gb300" || o.recovery != f {
		t.Errorf("New() with only Engines.Recovery set gave detection %T and recovery %T, want *Detection (gb300) and the fake", o.detection, o.recovery)
	}
	if _, ok := o.diagnostic.(*Diagnostic); !ok {
		t.Errorf("New() with only Engines.Recovery set gave diagnostic %T, want *Diagnostic", o.diagnostic)
	}
	if got := o.spec.suiteIDs(); !cmp.Equal(got, []string{"passive-suite"}) {
		t.Errorf("New(SpecPath) suites = %q, want [\"passive-suite\"]", got)
	}
}

func assertNewConfigErrors(t *testing.T, spec *HealthRecoverySpec, bootFile, pluginDir string) {
	t.Helper()
	// PluginDir is required when New builds the Recovery engine: without it,
	// or with a directory that cannot resolve a registered action's plugin,
	// New fails before any run.
	if o, err := New(Config{Spec: spec, BootIDFile: bootFile, Platform: "gb200", TestPlugins: fakeTestPlugins(t, "test-a-plugin")}); !errors.Is(err, ErrPluginUnavailable) || o != nil {
		t.Errorf("New() without PluginDir = (%v, %v), want (nil, ErrPluginUnavailable)", o, err)
	}
	if o, err := New(Config{Spec: spec, BootIDFile: bootFile, Platform: "gb200", TestPlugins: fakeTestPlugins(t, "test-a-plugin"), PluginDir: t.TempDir()}); !errors.Is(err, ErrPluginUnavailable) || o != nil {
		t.Errorf("New() with an empty plugin dir = (%v, %v), want (nil, ErrPluginUnavailable)", o, err)
	}

	noSuites := testSpec(t)
	noSuites.TestSuites = nil
	for _, cfg := range []Config{
		{BootIDFile: bootFile},
		{BootIDFile: bootFile, SpecPath: filepath.Join(t.TempDir(), "missing.yaml")},
		{BootIDFile: bootFile, Spec: &HealthRecoverySpec{}},
		{BootIDFile: bootFile, Spec: noSuites, Platform: "gb200"},
		// Detection needs a resolver that has every test plugin in the spec.
		{BootIDFile: bootFile, Spec: spec, Platform: "gb200", PluginDir: pluginDir},
		{BootIDFile: bootFile, Spec: spec, Platform: "gb200", PluginDir: pluginDir, TestPlugins: fakeTestPlugins(t)},
	} {
		if _, err := New(cfg); err == nil {
			t.Errorf("New(%+v) = nil error, want an error", cfg)
		}
	}
	// A missing spec file is reported as such, so callers can tell it apart.
	if _, err := New(Config{BootIDFile: bootFile, SpecPath: filepath.Join(t.TempDir(), "missing.yaml")}); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("New(missing SpecPath) = %v, want %v", err, fs.ErrNotExist)
	}
}

// failedWith reports whether err is an error, and wraps want if want is set.
func failedWith(err, want error) bool {
	if err == nil {
		return false
	}
	return want == nil || errors.Is(err, want)
}

const (
	testBootID    = "boot-a"
	testJourneyID = "d290f1ee-6c54-4b01-90e6-d701748f0851"
)

var errFake = errors.New("fake engine failure")

// fakeEngines stands in for all four engines. It returns scripted results in
// order and records every call.
type fakeEngines struct {
	statuses   []HealthStatus  // What RunTestSuite returns, in order.
	decisions  []Decision      // What Validate decides, in order.
	reportType ReportType      // ReportType on the emitted report; defaults to PassReport.
	step       *RecoveryResult // Step that Execute returns instead of the default.
	failAt     string          // Call that fails with errFake, such as "plan".
	panics     bool            // The failAt call panics instead.
	missing    string          // "report" to emit no report, or "suites" to retest with no suites.

	calls []string // Calls in order: "detect", "diagnose", "plan", "execute", "validate".
}

func (f *fakeEngines) RunTestSuite(_ context.Context, req DetectionRequest) (*DetectionResult, error) {
	if err := f.call("detect"); err != nil {
		return nil, err
	}
	status, err := next(&f.statuses)
	if err != nil {
		return nil, err
	}
	return &DetectionResult{Status: status}, nil
}

func (f *fakeEngines) Attribute(_ context.Context, req DiagnosticRequest) (*DiagnosticResult, error) {
	if err := f.call("diagnose"); err != nil {
		return nil, err
	}
	return fakeDiagnosis(), nil
}

func (f *fakeEngines) Plan(_ context.Context, req RecoveryPlanRequest) (*RecoveryResult, error) {
	if err := f.call("plan"); err != nil {
		return nil, err
	}
	return fakePlan(), nil
}

func (f *fakeEngines) Execute(_ context.Context, req RecoveryExecuteRequest) (*RecoveryResult, error) {
	if err := f.call("execute"); err != nil {
		return nil, err
	}
	if f.step != nil {
		res := *f.step
		return &res, nil
	}
	res := req.Plan
	if res.ActionType != "" {
		res.Command = "run " + res.ActionType
	}
	return &res, nil
}

func (f *fakeEngines) Validate(_ context.Context, req ValidationRequest) (*ValidationResult, error) {
	if err := f.call("validate"); err != nil {
		return nil, err
	}
	d, err := next(&f.decisions)
	if err != nil {
		return nil, err
	}
	res := &ValidationResult{Decision: d}
	if d == TriggerRetest && f.missing != "suites" {
		res.ValidationSuiteIDs = []string{"retest-suite"}
	}
	if d == EmitReportAndExit && f.missing != "report" {
		rt := f.reportType
		if rt == "" {
			rt = PassReport
		}
		res.SummaryReport = &SummaryReport{ReportType: rt}
	}
	return res, nil
}

// call records a call. If it's the call set to fail, it returns errFake or
// panics.
func (f *fakeEngines) call(name string) error {
	f.calls = append(f.calls, name)
	if name == f.failAt && f.panics {
		panic(errFake)
	}
	if name == f.failAt {
		return errFake
	}
	return nil
}

// fakeDiagnosis is what the fake Diagnostic engine returns.
func fakeDiagnosis() *DiagnosticResult {
	return &DiagnosticResult{Verdicts: []DiagnosisVerdict{{
		Target:   Entity{GPU: &GPURef{UUID: "GPU-0806"}},
		Failures: []string{"gpu_xid_79"},
	}}}
}

// testActionReboot is a recovery action ID used only as fixture data. Real IDs
// are defined by the HealthRecoverySpec, never by the engine.
const testActionReboot = "reboot-os"

// resumeAction returns the --resume-after-recovery action for a resume run,
// or "" for a new run.
func resumeAction(resume bool) string {
	if resume {
		return testActionReboot
	}
	return ""
}

// fakePlan is the step the fake Recovery engine plans.
func fakePlan() *RecoveryResult {
	return &RecoveryResult{Outcome: ResumeAfterAction, ActionType: testActionReboot}
}

func fakeStep() RecoveryResult {
	return RecoveryResult{Outcome: ResumeAfterAction, ActionType: testActionReboot, Command: "run " + testActionReboot}
}

// testActionTerminal is the fixture action that hands the node off.
const testActionTerminal = "terminal-step"

func terminalStep() RecoveryResult {
	return RecoveryResult{Outcome: TerminalEscalation, ActionType: testActionTerminal, Command: "run " + testActionTerminal}
}

// next removes and returns the first scripted result.
func next[T any](results *[]T) (T, error) {
	var zero T
	if len(*results) == 0 {
		return zero, errors.New("no scripted result left")
	}
	r := (*results)[0]
	*results = (*results)[1:]
	return r, nil
}

// newTestOrchestrator returns an Orchestrator for cfg that uses f for every
// engine. Unless cfg sets them, it uses a new state directory, testBootID, and
// testSpec. If open isn't nil, it's saved as the open journey first.
func newTestOrchestrator(t *testing.T, cfg Config, f *fakeEngines, open *Journey) *Orchestrator {
	t.Helper()
	if cfg.StateDir == "" {
		cfg.StateDir = t.TempDir()
	}
	if cfg.BootIDFile == "" {
		cfg.BootIDFile = writeBootID(t, testBootID)
	}
	if cfg.Platform == "" {
		cfg.Platform = "gb200"
	}
	cfg.Engines = &Engines{Detection: f, Diagnostic: f, Recovery: f, Validation: f}
	if cfg.Spec == nil && cfg.SpecPath == "" {
		cfg.Spec = testSpec(t)
	}
	if open != nil {
		writeJourney(t, stateDir(cfg.StateDir), open)
	}
	o, err := New(cfg)
	if err != nil {
		t.Fatalf("New() = %v", err)
	}
	return o
}

// fakeTestPlugins returns a resolver that has the named test plugins. They
// are never run.
// testdataPath returns the path of testdata/name relative to the package
// directory.
func testdataPath(t *testing.T, name string) string {
	t.Helper()
	p := filepath.Join("testdata", name)
	if _, err := os.Stat(p); err == nil {
		return p
	}
	t.Fatalf("testdata file not found at %s", p)
	return ""
}

func fakeTestPlugins(t *testing.T, names ...string) api.TestPluginResolver {
	t.Helper()
	reg := fake.NewTestPluginRegistry()
	for _, name := range names {
		if err := reg.Register(name, &runner.TestExecPlugin{Path: "/bin/true"}); err != nil {
			t.Fatalf("Register(%q) = %v", name, err)
		}
	}
	return reg
}

func writeBootID(t *testing.T, id string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "boot_id")
	if err := os.WriteFile(path, []byte(id+"\n"), 0o600); err != nil {
		t.Fatalf("os.WriteFile(%s) = %v", path, err)
	}
	return path
}

const testSpecYAML = `
apiVersion: healthrecovery.cloud.google.com/v1alpha1
kind: HealthRecoverySpec
metadata: {name: test-spec, specVersion: 1, targetPlatform: [gb200, gb300]}
testSuites:
  - {id: suite-a, tests: [test-a]}
testRegistry:
  - id: test-a
    plugin: test-a-plugin
    intrusiveness: PASSIVE
    checks:
      - id: check-a
        emittedValues: [{name: ok, type: boolean}]
        criteria: [{id: crit-a, signal: ok, operator: EQUAL, value: true}]
recoveryActionRegistry:
  - {id: terminal-step, priority: 1, applicableEntity: NODE, plugin: terminal-step-plugin, lifecycle: TERMINAL_ESCALATION}
  - {id: reboot-os, priority: 2, applicableEntity: NODE, plugin: test-reboot, lifecycle: RESUME_AFTER_ACTION}
  - {id: in-place-step, priority: 3, applicableEntity: GPU, plugin: in-place-step-plugin, lifecycle: RESUME_AFTER_ACTION}
verdictMappings:
  - {verdict: gpu_xid_79, recoveryActions: [reboot-os, terminal-step], validationSuite: suite-a}
`

func testSpec(t *testing.T) *HealthRecoverySpec {
	t.Helper()
	s, err := ParseSpec([]byte(testSpecYAML))
	if err != nil {
		t.Fatalf("ParseSpec(testSpecYAML) = %v", err)
	}
	return s
}

// testJourney returns an open journey with n earlier attempts. Each one found
// the fake fault and recommended a reboot on an earlier boot.
func testJourney(n int) *Journey {
	j := newJourney(testJourneyID)
	const ts = "2026-10-28T00:00:00Z"
	for i := 1; i <= n; i++ {
		a := uint32(i)
		j.Detection.Runs = append(j.Detection.Runs, DetectionRun{Attempt: a, Timestamp: ts, Result: DetectionResult{Status: Unhealthy}})
		j.Diagnostic.Runs = append(j.Diagnostic.Runs, DiagnosticRun{Attempt: a, Timestamp: ts, Result: *fakeDiagnosis()})
		j.Recovery.Runs = append(j.Recovery.Runs, RecoveryRun{Attempt: a, Timestamp: ts, BootID: "boot-old", Result: fakeStep()})
		report := &SummaryReport{JourneyID: testJourneyID, ReportType: RecoveryReport}
		j.Validation.Runs = append(j.Validation.Runs, ValidationRun{Attempt: a, Timestamp: ts, Result: ValidationResult{Decision: EmitReportAndExit, SummaryReport: report}})
	}
	return j
}

// journeyPath is where the open journey's files live under a state directory.
func journeyPath(dir string) string {
	return filepath.Join(dir, "journey")
}

func journeyOpen(dir string) bool {
	_, err := os.Stat(journeyPath(dir))
	return err == nil
}

func writeJourney(t *testing.T, d stateDir, j *Journey) {
	t.Helper()
	if err := os.MkdirAll(d.journeyDir(), 0o700); err != nil {
		t.Fatalf("os.MkdirAll(%s) = %v", d.journeyDir(), err)
	}
	for _, f := range j.files() {
		if err := d.save(f.name, f.v); err != nil {
			t.Fatalf("save(%s) = %v", f.name, err)
		}
	}
}

func readJourney(t *testing.T, dir string) *Journey {
	t.Helper()
	j := newJourney("")
	for _, f := range j.files() {
		path := filepath.Join(dir, f.name)
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("os.ReadFile(%s) = %v", path, err)
		}
		if err := json.Unmarshal(b, f.v); err != nil {
			t.Fatalf("json.Unmarshal(%s) = %v", path, err)
		}
	}
	j.JourneyID = j.Detection.JourneyID
	return j
}

func readFiles(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("os.ReadDir(%s) = %v", dir, err)
	}
	files := make(map[string][]byte, len(entries))
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatalf("os.ReadFile(%s) = %v", e.Name(), err)
		}
		files[e.Name()] = b
	}
	return files
}

type savedJourney struct {
	Attempts      map[string][]uint32 // Attempts in each file that has records.
	BootIDs       []string            // Boot ID of each recovery record.
	Suites        [][]string          // Suite IDs of each detection record.
	BadTimestamps int                 // Records whose time isn't RFC 3339.
}

func summarize(j *Journey) savedJourney {
	s := savedJourney{Attempts: map[string][]uint32{}}
	add := func(file string, attempt uint32, timestamp string) {
		s.Attempts[file] = append(s.Attempts[file], attempt)
		if _, err := time.Parse(time.RFC3339, timestamp); err != nil {
			s.BadTimestamps++
		}
	}
	for _, r := range j.Detection.Runs {
		add(detectionFile, r.Attempt, r.Timestamp)
		s.Suites = append(s.Suites, r.SuiteIDs)
	}
	for _, r := range j.Diagnostic.Runs {
		add(diagnosticFile, r.Attempt, r.Timestamp)
	}
	for _, r := range j.Recovery.Runs {
		add(recoveryFile, r.Attempt, r.Timestamp)
		s.BootIDs = append(s.BootIDs, r.BootID)
	}
	for _, r := range j.Validation.Runs {
		add(validationFile, r.Attempt, r.Timestamp)
	}
	return s
}
