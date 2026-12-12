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

// This file provides a test fixture harness that orchestrates temporary
// filesystem state, mock boot IDs, fake engine stages, and lifecycle
// assertions for orchestrator contract tests.

package engine_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"testing"
	"time"

	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/engine"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
)

// harness wires the fake engines, a temporary state directory, and a fake
// boot ID file into engine.Config.
type harness struct {
	t          *testing.T
	stateDir   string
	bootIDFile string
	bootID     string
	platform   string
	calls      *callLog
	detection  *fakeDetection
	diagnostic *fakeDiagnostic
	recovery   *fakeRecovery
	validation *fakeValidation
	logs       *logCapture

	// prior is the open journey's history as the next resume should see it:
	// what writeJourney saved, minus any unfinished records the test adds
	// (tests with unfinished records set it to the clean history).
	prior journeyState
	// resume is the ResumeAfterRecovery of the last run.
	resume string
	// resumeStartsNewJourney means the resume names the terminal escalation
	// the open journey last recommended. The run then archives that journey
	// and starts a new one, so engine inputs are checked as on a new run.
	resumeStartsNewJourney bool
	// externalLock means another process holds the state lock on purpose.
	externalLock bool
	// releaseLock makes that process exit.
	releaseLock func()
}

// newHarness starts from an empty state directory on platform gb200 with boot
// ID newBootID and the default fakes.
func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{
		t:          t,
		stateDir:   t.TempDir(),
		bootIDFile: filepath.Join(t.TempDir(), "boot_id"),
		platform:   orchFixturePlatform,
	}
	h.setBootID(newBootID)
	h.resetFakes()
	return h
}

func (h *harness) resetFakes() {
	h.calls = &callLog{}
	h.detection = &fakeDetection{log: h.calls}
	h.diagnostic = &fakeDiagnostic{log: h.calls}
	h.recovery = &fakeRecovery{log: h.calls}
	h.validation = &fakeValidation{log: h.calls}
	h.logs = &logCapture{}
}

// setBootID fakes the kernel boot ID. Like /proc/sys/kernel/random/boot_id,
// the file ends with a newline.
func (h *harness) setBootID(id string) {
	h.t.Helper()
	if err := os.WriteFile(h.bootIDFile, []byte(id+"\n"), 0o644); err != nil {
		h.t.Fatalf("writing boot ID file: %v", err)
	}
	h.bootID = id
}

// holdLock locks <state-dir>/lock from an external child process.
func (h *harness) holdLock() {
	h.t.Helper()
	h.releaseLock = holdLockExternally(h.t, h.stateDir)
	h.externalLock = true
	if got := probeLock(h.t, h.stateDir); got == lockProbeFree {
		h.t.Fatalf("test setup: lock probe reports %q while the lock is held", got)
	}
}

// lockHolderExits makes the external process holding <state-dir>/lock exit,
// so the OS releases the lock.
func (h *harness) lockHolderExits() {
	h.t.Helper()
	if h.releaseLock == nil {
		h.t.Fatalf("test setup: no external lock holder")
	}
	h.releaseLock()
	h.externalLock = false
	if got := probeLock(h.t, h.stateDir); got != lockProbeFree {
		h.t.Fatalf("test setup: lock still held after the holder exited: %s", got)
	}
}

// run builds a new Orchestrator, as a new process would, and runs it once.
// resume is the --resume-after-recovery action; empty means a new run.
//
// After every run it verifies that the state lock is released and every
// engine call received the expected inputs from the persisted history.
func (h *harness) run(resume string) (*engine.SummaryReport, error) {
	h.t.Helper()
	h.resume = resume
	o, err := engine.New(engine.Config{
		StateDir:            h.stateDir,
		ResumeAfterRecovery: resume,
		Logger:              slog.New(h.logs),
		Spec:                orchFixtureSpec(h.t),
		Engines: &engine.Engines{
			Detection:  h.detection,
			Diagnostic: h.diagnostic,
			Recovery:   h.recovery,
			Validation: h.validation,
		},
		BootIDFile: h.bootIDFile,
		Platform:   h.platform,
	})
	if err != nil {
		h.t.Fatalf("engine.New() error = %v", err)
	}
	report, err := o.Run(context.Background())
	if !h.externalLock {
		if got := probeLock(h.t, h.stateDir); got != lockProbeFree {
			h.t.Errorf("%s/lock after Run returned: %s, want released", h.stateDir, got)
		}
	}
	h.checkEngineInputs(report)
	return report, err
}

func (h *harness) journeyDir() string { return filepath.Join(h.stateDir, journeyDirName) }
func (h *harness) archiveDir() string { return filepath.Join(h.stateDir, archiveDirName) }

// wantCalls checks the engines called and their order.
func (h *harness) wantCalls(want ...string) {
	h.t.Helper()
	if diff := cmp.Diff(want, h.calls.get(), cmpOpts...); diff != "" {
		h.t.Errorf("engines called (-want +got):\n%s", diff)
	}
}

// archiveBlocker is the content of the regular file that makeArchiveUnwritable
// puts where archive/ should be.
const archiveBlocker = "not a directory\n"

// makeArchiveUnwritable makes archive/ unwritable by creating a regular file
// at its path, so creating or writing to the directory fails with ENOTDIR.
// Unlike directory permissions, this also works when the test runs as root.
func (h *harness) makeArchiveUnwritable() {
	h.t.Helper()
	if err := os.WriteFile(h.archiveDir(), []byte(archiveBlocker), 0o644); err != nil {
		h.t.Fatalf("creating file at archive path: %v", err)
	}
}

// wantArchiveStillBlocked checks that the file created by
// makeArchiveUnwritable is still a regular file with its original content.
func (h *harness) wantArchiveStillBlocked() {
	h.t.Helper()
	fi, err := os.Lstat(h.archiveDir())
	if err != nil {
		h.t.Fatalf("archive path: %v, want the regular file left by the test setup", err)
	}
	if !fi.Mode().IsRegular() {
		h.t.Fatalf("archive path mode = %v, want the regular file left by the test setup", fi.Mode())
	}
	b, err := os.ReadFile(h.archiveDir())
	if err != nil {
		h.t.Fatalf("reading archive path: %v", err)
	}
	if got := string(b); got != archiveBlocker {
		h.t.Errorf("archive file content = %q, want %q unchanged", got, archiveBlocker)
	}
}

// writeJourney writes the four history files into <stateDir>/journey/ and
// records them as the history the next resume should see.
func (h *harness) writeJourney(s journeyState) {
	h.t.Helper()
	h.prior = s
	dir := h.journeyDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		h.t.Fatalf("creating journey dir: %v", err)
	}
	writeJSON(h.t, filepath.Join(dir, detectionFile), s.Detection)
	writeJSON(h.t, filepath.Join(dir, diagnosticFile), s.Diagnostic)
	writeJSON(h.t, filepath.Join(dir, recoveryFile), s.Recovery)
	writeJSON(h.t, filepath.Join(dir, validationFile), s.Validation)
}

func (h *harness) snapshot() map[string]string { return snapshotFiles(h.t, h.stateDir) }

// wantUntouched checks that nothing in the state directory was added,
// modified, or deleted since before.
func (h *harness) wantUntouched(before map[string]string) {
	h.t.Helper()
	if diff := cmp.Diff(before, h.snapshot(), cmpOpts...); diff != "" {
		h.t.Errorf("state directory changed, want untouched (-before +after):\n%s", diff)
	}
}

// archiveEntries lists the names under archive/.
func (h *harness) archiveEntries() []string {
	h.t.Helper()
	entries, err := os.ReadDir(h.archiveDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		h.t.Fatalf("reading archive dir: %v", err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names
}

func wantJourneyIDs(t *testing.T, s journeyState, id string) {
	t.Helper()
	want := map[string]string{detectionFile: id, diagnosticFile: id, recoveryFile: id, validationFile: id}
	if diff := cmp.Diff(want, s.journeyIDs()); diff != "" {
		t.Errorf("history journey IDs (-want +got):\n%s", diff)
	}
}

// wantArchived checks that the journey is closed, all four history files are
// in archive/<journeyID>/, and journey/ is empty.
func (h *harness) wantArchived(journeyID string) journeyState {
	h.t.Helper()
	if journeyID == "" {
		h.t.Fatalf("can't check Archived: empty journey ID")
	}
	if left := snapshotFiles(h.t, h.journeyDir()); len(left) != 0 {
		h.t.Errorf("journey/ still has files %v, want empty (Archived)", keys(left))
	}
	dir := filepath.Join(h.archiveDir(), journeyID)
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		h.t.Fatalf("archive/%s is not a directory (err=%v); archive/ has %v", journeyID, err, h.archiveEntries())
	}
	s := readJourney(h.t, dir)
	wantJourneyIDs(h.t, s, journeyID)
	checkHistoryContent(h.t, "archive/"+journeyID, s)
	return s
}

// wantArchivedFilesUnchanged checks that archive/<journeyID>/ holds the
// given files byte for byte (moved, not rewritten).
func (h *harness) wantArchivedFilesUnchanged(journeyID string, journeyFiles map[string]string) {
	h.t.Helper()
	got := snapshotFiles(h.t, filepath.Join(h.archiveDir(), journeyID))
	if diff := cmp.Diff(journeyFiles, got, cmpOpts...); diff != "" {
		h.t.Errorf("archive/%s contents (-want +got):\n%s", journeyID, diff)
	}
}

// wantOpen checks that the history files in journey/ are updated through
// attempt n and the journey is not archived.
func (h *harness) wantOpen(journeyID string, n uint32) journeyState {
	h.t.Helper()
	if journeyID == "" {
		h.t.Fatalf("can't check Open(%d): empty journey ID", n)
	}
	s := readJourney(h.t, h.journeyDir())
	wantJourneyIDs(h.t, s, journeyID)
	checkHistoryContent(h.t, "journey", s)
	for _, f := range historyFiles {
		if got := maxAttempt(s.attempts()[f]); got != n {
			h.t.Errorf("journey/%s last attempt = %d, want %d (Open(%d))", f, got, n, n)
		}
	}
	if _, err := os.Stat(filepath.Join(h.archiveDir(), journeyID)); err == nil {
		h.t.Errorf("archive/%s exists, want journey still open", journeyID)
	}
	return s
}

// wantUnfinished checks that journey/ holds the four history files of one
// journey (with a UUID journey ID) containing exactly the prior history plus
// the engine results the orchestrator accepted before the error, for attempt
// n, and that the journey is not archived.
//
// Accepted results are this run's Detection result (saved before its status is
// checked) and this run's Diagnostic result if it names at least one failing
// entity. A Recovery step is saved only together with its report, and no
// report is saved for an unfinished attempt, so recovery_history.json and
// validation_history.json hold only the prior history.
func (h *harness) wantUnfinished(n uint32) {
	h.t.Helper()
	s := readJourney(h.t, h.journeyDir())
	id := s.Detection.JourneyID
	if !uuidRE.MatchString(id) {
		h.t.Errorf("journey ID = %q, want a UUID", id)
	}
	wantJourneyIDs(h.t, s, id)
	checkHistoryContent(h.t, "journey", s)

	var prior journeyState // a new run starts a new journey with no history
	if h.resume != "" {
		prior = h.prior
	}
	if got := maxAttempt(prior.attempts()[detectionFile]) + 1; got != n {
		h.t.Fatalf("test setup: unfinished attempt would be %d, want %d", got, n)
	}
	var nextDet, nextDiag *runView
	if k := len(h.detection.results); k > 0 {
		nextDet = &runView{Attempt: n, Result: h.detection.results[k-1]}
	}
	if k := len(h.diagnostic.results); k > 0 && len(h.diagnostic.results[k-1].Verdicts) > 0 {
		nextDiag = &runView{Attempt: n, Result: h.diagnostic.results[k-1]}
	}
	wantRuns(h.t, "journey/"+detectionFile, detRuns(s.Detection), detRuns(prior.Detection), nextDet)
	wantRuns(h.t, "journey/"+diagnosticFile, diagRuns(s.Diagnostic), diagRuns(prior.Diagnostic), nextDiag)
	wantRuns(h.t, "journey/"+recoveryFile, recRuns(s.Recovery), recRuns(prior.Recovery), nil)
	wantRuns(h.t, "journey/"+validationFile, valRuns(s.Validation), valRuns(prior.Validation), nil)

	if id != "" {
		if _, err := os.Stat(filepath.Join(h.archiveDir(), id)); err == nil {
			h.t.Errorf("archive/%s exists, want unfinished journey left in journey/", id)
		}
	}
}

// wantUnfinishedInvalidDetection checks the state directory after Detection
// returns an invalid result: journey/ holds the four history files for one
// journey with no report and no downstream engine runs for attempt 1, and the
// journey is not archived.
func (h *harness) wantUnfinishedInvalidDetection() {
	h.t.Helper()
	s := readJourney(h.t, h.journeyDir())
	id := s.Detection.JourneyID
	if !uuidRE.MatchString(id) {
		h.t.Errorf("journey ID = %q, want a UUID", id)
	}
	wantJourneyIDs(h.t, s, id)
	versions := []uint32{s.Detection.SchemaVersion, s.Diagnostic.SchemaVersion, s.Recovery.SchemaVersion, s.Validation.SchemaVersion}
	for _, v := range versions {
		if v != historySchemaVersion {
			h.t.Errorf("history schema_version = %d, want %d", v, historySchemaVersion)
		}
	}
	for _, a := range s.attempts()[detectionFile] {
		if a != 1 {
			h.t.Errorf("journey/%s has attempt %d, want only attempt 1", detectionFile, a)
		}
	}
	for _, f := range []string{diagnosticFile, recoveryFile, validationFile} {
		if as := s.attempts()[f]; len(as) != 0 {
			h.t.Errorf("journey/%s has attempts %v, want none", f, as)
		}
	}
	if got := h.archiveEntries(); len(got) != 0 {
		h.t.Errorf("archive/ has %v, want the unfinished journey left in journey/", got)
	}
}

// wantJourneyStartedEmpty checks that journey/ was initialized with all four
// empty history files (runs: []) and nothing else was written.
func (h *harness) wantJourneyStartedEmpty() {
	h.t.Helper()
	want := map[string]bool{}
	for _, f := range historyFiles {
		want[filepath.Join(journeyDirName, f)] = true
	}
	got := map[string]bool{}
	for f := range h.snapshot() {
		got[f] = true
	}
	if diff := cmp.Diff(want, got); diff != "" {
		h.t.Errorf("files in the state directory (-want +got):\n%s", diff)
	}
	s := readJourney(h.t, h.journeyDir())
	id := s.Detection.JourneyID
	if !uuidRE.MatchString(id) {
		h.t.Errorf("journey ID = %q, want a UUID", id)
	}
	wantJourneyIDs(h.t, s, id)
	checkHistoryContent(h.t, "journey", s)
	want0 := map[string][]uint32{}
	if diff := cmp.Diff(want0, s.attempts(), cmpOpts...); diff != "" {
		h.t.Errorf("history runs, want none (-want +got):\n%s", diff)
	}
}

// requireReport checks the run succeeded with a report of the given type
// stamped with a UUID journey ID and an RFC 3339 timestamp.
func requireReport(t *testing.T, report *engine.SummaryReport, err error, want engine.ReportType) *engine.SummaryReport {
	t.Helper()
	if err != nil {
		t.Fatalf("Run() error = %v, want %s", err, want)
	}
	if report == nil {
		t.Fatalf("Run() report = nil, want %s", want)
	}
	if report.ReportType != want {
		t.Errorf("report.ReportType = %q, want %q", report.ReportType, want)
	}
	if !uuidRE.MatchString(report.JourneyID) {
		t.Errorf("report.JourneyID = %q, want a UUID set by the orchestrator", report.JourneyID)
	}
	if _, err := time.Parse(time.RFC3339, report.Timestamp); err != nil {
		t.Errorf("report.Timestamp = %q, want an RFC 3339 timestamp set by the orchestrator: %v", report.Timestamp, err)
	}
	return report
}

// requireReport checks the report, and that it is:
//   - Validation's last report, except for JourneyID and Timestamp, which the
//     orchestrator sets, and
//   - the last report saved in validation_history.json of the journey named by
//     report.JourneyID, either closed in archive/<id>/ or open in journey/.
func (h *harness) requireReport(report *engine.SummaryReport, err error, want engine.ReportType) *engine.SummaryReport {
	h.t.Helper()
	report = requireReport(h.t, report, err, want)

	if n := len(h.validation.results); n == 0 || h.validation.results[n-1].SummaryReport == nil {
		h.t.Errorf("Validation returned no report, want the run's report to come from Validation")
	} else {
		ignore := cmpopts.IgnoreFields(engine.SummaryReport{}, "JourneyID", "Timestamp")
		if diff := cmp.Diff(h.validation.results[n-1].SummaryReport, report, slices.Concat(cmpOpts, []cmp.Option{ignore})...); diff != "" {
			h.t.Errorf("report, want Validation's report except JourneyID and Timestamp (-want +got):\n%s", diff)
		}
	}

	id := report.JourneyID
	dir := filepath.Join(h.archiveDir(), id)
	where := "archive/" + id
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		var det engine.DetectionHistory
		b, err := os.ReadFile(filepath.Join(h.journeyDir(), detectionFile))
		if err != nil || json.Unmarshal(b, &det) != nil || det.JourneyID != id {
			h.t.Errorf("report.JourneyID %q matches no journey on disk (neither archive/%s/ nor journey/)", id, id)
			return report
		}
		dir = h.journeyDir()
		where = journeyDirName
	}
	var val engine.ValidationHistory
	readJSON(h.t, filepath.Join(dir, validationFile), &val)
	if n := len(val.Runs); n == 0 || val.Runs[n-1].Result.SummaryReport == nil {
		h.t.Errorf("%s/%s has no saved report for its last run, want the run's report", where, validationFile)
	} else if diff := cmp.Diff(val.Runs[n-1].Result.SummaryReport, report, cmpOpts...); diff != "" {
		h.t.Errorf("report, want the last report saved in %s/%s (-want +got):\n%s", where, validationFile, diff)
	}
	return report
}

// savedLastReport reads the last SummaryReport stored in
// journey/validation_history.json.
func (h *harness) savedLastReport() *engine.SummaryReport {
	h.t.Helper()
	var val engine.ValidationHistory
	readJSON(h.t, filepath.Join(h.journeyDir(), validationFile), &val)
	for i := len(val.Runs) - 1; i >= 0; i-- {
		if r := val.Runs[i].Result.SummaryReport; r != nil {
			return r
		}
	}
	h.t.Fatalf("journey/%s has no saved SummaryReport", validationFile)
	return nil
}

// requireError checks the run failed without a report. If want is non-nil,
// the error must match it with errors.Is.
func requireError(t *testing.T, report *engine.SummaryReport, err, want error) {
	t.Helper()
	switch {
	case err == nil:
		t.Errorf("Run() error = nil, want %v", describeWant(want))
	case want != nil && !errors.Is(err, want):
		t.Errorf("Run() error = %v, want %v", err, want)
	}
	if report != nil {
		t.Errorf("Run() report = %+v, want nil on error", report)
	}
}

func describeWant(want error) string {
	if want == nil {
		return "a non-nil error"
	}
	return want.Error()
}

type engineInputExpectations struct {
	resume   bool
	prior    journeyState
	wantID   string
	thisDet  *engine.DetectionResult
	thisExec *engine.RecoveryResult
	nextDet  *runView
	nextDiag *runView
	nextRec  *runView
}

func lastSliceElemPtr[T any](s []T) *T {
	if len(s) == 0 {
		return nil
	}
	return &s[len(s)-1]
}

func (e *engineInputExpectations) checkID(t *testing.T, what, id string, runs int) {
	t.Helper()
	if runs == 0 {
		return
	}
	if e.wantID == "" {
		e.wantID = id
	}
	if id != e.wantID {
		t.Errorf("%s journey ID = %q, want %q", what, id, e.wantID)
	}
}

func (h *harness) buildEngineInputExpectations(report *engine.SummaryReport) *engineInputExpectations {
	exp := &engineInputExpectations{
		resume:   h.resume != "" && !h.resumeStartsNewJourney,
		thisDet:  lastSliceElemPtr(h.detection.results),
		thisExec: lastSliceElemPtr(h.recovery.executeResults),
	}
	if exp.resume {
		exp.prior = h.prior
	}
	attempt := maxAttempt(exp.prior.attempts()[detectionFile]) + 1

	// Every history passed to an engine belongs to one journey: the report's,
	// or on resume the open journey's.
	if report != nil {
		exp.wantID = report.JourneyID
	}
	if exp.resume && exp.prior.Detection.JourneyID != "" {
		exp.wantID = exp.prior.Detection.JourneyID
	}
	if exp.thisDet != nil {
		exp.nextDet = &runView{Attempt: attempt, Result: *exp.thisDet}
	}
	if thisDiag := lastSliceElemPtr(h.diagnostic.results); thisDiag != nil {
		exp.nextDiag = &runView{Attempt: attempt, Result: *thisDiag}
	}
	if exp.thisExec != nil {
		exp.nextRec = &runView{Attempt: attempt, BootID: h.bootID, Result: *exp.thisExec}
	}
	return exp
}

func (h *harness) checkDiagnosticInputs(exp *engineInputExpectations) {
	h.t.Helper()
	if exp.thisDet == nil {
		return
	}
	for i, req := range h.diagnostic.requests {
		if diff := cmp.Diff(*exp.thisDet, req.DetectionResult, cmpOpts...); diff != "" {
			h.t.Errorf("Diagnostic call %d DetectionResult (-want +got):\n%s", i, diff)
		}
	}
}

func (h *harness) checkRecoveryPlanInputs(exp *engineInputExpectations) {
	h.t.Helper()
	for i, req := range h.recovery.planRequests {
		what := fmt.Sprintf("Recovery.Plan call %d", i)
		exp.checkID(h.t, what+" DiagnosticHistory", req.DiagnosticHistory.JourneyID, len(req.DiagnosticHistory.Runs))
		exp.checkID(h.t, what+" RecoveryHistory", req.RecoveryHistory.JourneyID, len(req.RecoveryHistory.Runs))
		wantRuns(h.t, what+" DiagnosticHistory", diagRuns(req.DiagnosticHistory), diagRuns(exp.prior.Diagnostic), exp.nextDiag)
		wantRuns(h.t, what+" RecoveryHistory", recRuns(req.RecoveryHistory), recRuns(exp.prior.Recovery), nil)
	}
}

func (h *harness) checkRecoveryExecuteInputs(exp *engineInputExpectations) {
	h.t.Helper()
	for i, req := range h.recovery.executeRequests {
		what := fmt.Sprintf("Recovery.Execute call %d", i)
		if i < len(h.recovery.planResults) {
			if diff := cmp.Diff(h.recovery.planResults[i], req.Plan, cmpOpts...); diff != "" {
				h.t.Errorf("%s Plan, want Plan's output (-want +got):\n%s", what, diff)
			}
		}
		exp.checkID(h.t, what+" DetectionHistory", req.DetectionHistory.JourneyID, len(req.DetectionHistory.Runs))
		exp.checkID(h.t, what+" DiagnosticHistory", req.DiagnosticHistory.JourneyID, len(req.DiagnosticHistory.Runs))
		exp.checkID(h.t, what+" RecoveryHistory", req.RecoveryHistory.JourneyID, len(req.RecoveryHistory.Runs))
		exp.checkID(h.t, what+" ValidationHistory", req.ValidationHistory.JourneyID, len(req.ValidationHistory.Runs))
		wantRuns(h.t, what+" DetectionHistory", detRuns(req.DetectionHistory), detRuns(exp.prior.Detection), exp.nextDet)
		wantRuns(h.t, what+" DiagnosticHistory", diagRuns(req.DiagnosticHistory), diagRuns(exp.prior.Diagnostic), exp.nextDiag)
		wantRuns(h.t, what+" RecoveryHistory", recRuns(req.RecoveryHistory), recRuns(exp.prior.Recovery), nil)
		// Validation runs are saved only with a report at the end of a run,
		// and the retest decision at the start of a resume is never saved, so
		// Execute sees exactly the persisted validation history.
		wantRuns(h.t, what+" ValidationHistory", valRuns(req.ValidationHistory), valRuns(exp.prior.Validation), nil)
	}
}

func (h *harness) checkValidationResumeStart(what string, req engine.ValidationRequest, exp *engineInputExpectations) {
	h.t.Helper()
	// The call at the start of a resume, before Detection: the persisted
	// histories, no RecoveryResult, and an empty Status.
	what += " (start of resume)"
	wantRuns(h.t, what+" DetectionHistory", detRuns(req.DetectionHistory), detRuns(exp.prior.Detection), nil)
	wantRuns(h.t, what+" DiagnosticHistory", diagRuns(req.DiagnosticHistory), diagRuns(exp.prior.Diagnostic), nil)
	wantRuns(h.t, what+" RecoveryHistory", recRuns(req.RecoveryHistory), recRuns(exp.prior.Recovery), nil)
	if req.RecoveryResult != nil {
		h.t.Errorf("%s RecoveryResult = %+v, want nil (Recovery did not run)", what, req.RecoveryResult)
	}
	if req.Status != "" {
		h.t.Errorf("%s Status = %q, want empty (Detection has not run yet)", what, req.Status)
	}
}

func (h *harness) checkValidationEndOfRun(what string, req engine.ValidationRequest, exp *engineInputExpectations) {
	h.t.Helper()
	// The end-of-run call that builds the report.
	wantRuns(h.t, what+" DetectionHistory", detRuns(req.DetectionHistory), detRuns(exp.prior.Detection), exp.nextDet)
	wantRuns(h.t, what+" DiagnosticHistory", diagRuns(req.DiagnosticHistory), diagRuns(exp.prior.Diagnostic), exp.nextDiag)
	wantRuns(h.t, what+" RecoveryHistory", recRuns(req.RecoveryHistory), recRuns(exp.prior.Recovery), exp.nextRec)
	if diff := cmp.Diff(exp.thisExec, req.RecoveryResult, cmpOpts...); diff != "" {
		h.t.Errorf("%s RecoveryResult, want Execute's output or nil if Recovery did not run (-want +got):\n%s", what, diff)
	}
	if exp.thisDet != nil && req.Status != exp.thisDet.Status {
		h.t.Errorf("%s Status = %q, want this run's Detection status %q", what, req.Status, exp.thisDet.Status)
	}
}

func (h *harness) checkValidationInputs(exp *engineInputExpectations) {
	h.t.Helper()
	for i, req := range h.validation.requests {
		what := fmt.Sprintf("Validation call %d", i)
		exp.checkID(h.t, what+" DetectionHistory", req.DetectionHistory.JourneyID, len(req.DetectionHistory.Runs))
		exp.checkID(h.t, what+" DiagnosticHistory", req.DiagnosticHistory.JourneyID, len(req.DiagnosticHistory.Runs))
		exp.checkID(h.t, what+" RecoveryHistory", req.RecoveryHistory.JourneyID, len(req.RecoveryHistory.Runs))
		if exp.resume && i == 0 {
			h.checkValidationResumeStart(what, req, exp)
			continue
		}
		h.checkValidationEndOfRun(what, req, exp)
	}
}

// checkEngineInputs verifies that each engine call received the expected
// inputs built from the persisted history after unfinished records are wiped,
// all for one journey, with a nil RecoveryResult when Recovery did not run and
// an empty Status on the Validation call at the start of a resume.
func (h *harness) checkEngineInputs(report *engine.SummaryReport) {
	h.t.Helper()
	exp := h.buildEngineInputExpectations(report)
	h.checkDiagnosticInputs(exp)
	h.checkRecoveryPlanInputs(exp)
	h.checkRecoveryExecuteInputs(exp)
	h.checkValidationInputs(exp)
}
