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

// This file provides on-disk journey history structures, builders for open
// and completed journeys, filesystem serialization helpers, and state
// verification assertions.

package engine_test

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"testing"
	"time"

	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/engine"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
)

// On-disk state directory layout.
const (
	historySchemaVersion = 1
	journeyDirName       = "journey"
	archiveDirName       = "archive"
	lockFileName         = "lock"
	detectionFile        = "detection_history.json"
	diagnosticFile       = "diagnostic_history.json"
	recoveryFile         = "recovery_history.json"
	validationFile       = "validation_history.json"
)

var historyFiles = []string{detectionFile, diagnosticFile, recoveryFile, validationFile}

const (
	openJourneyID = "d290f1ee-6c54-4b01-90e6-d701748f0851"
	setupBootID   = "boot-123"
	newBootID     = "boot-456"
)

var uuidRE = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// cmpOpts treats nil and empty slices and maps as equal.
var cmpOpts = []cmp.Option{cmpopts.EquateEmpty()}

// journeyState holds the four history files of one journey.
type journeyState struct {
	Detection  engine.DetectionHistory
	Diagnostic engine.DiagnosticHistory
	Recovery   engine.RecoveryHistory
	Validation engine.ValidationHistory
}

func fixtureTime(attempt int) string {
	return time.Date(2026, 11, 1, 10, attempt, 0, 0, time.UTC).Format(time.RFC3339)
}

func emptyJourney(id string) journeyState {
	return journeyState{
		Detection:  engine.DetectionHistory{SchemaVersion: historySchemaVersion, JourneyID: id, Runs: []engine.DetectionRun{}},
		Diagnostic: engine.DiagnosticHistory{SchemaVersion: historySchemaVersion, JourneyID: id, Runs: []engine.DiagnosticRun{}},
		Recovery:   engine.RecoveryHistory{SchemaVersion: historySchemaVersion, JourneyID: id, Runs: []engine.RecoveryRun{}},
		Validation: engine.ValidationHistory{SchemaVersion: historySchemaVersion, JourneyID: id, Runs: []engine.ValidationRun{}},
	}
}

// openRebootJourney builds an open journey with n finished attempts where
// every attempt found verdict_xid on GPU 0, recommended reboot_action on
// bootID, and saved a RECOVERY_REPORT.
func openRebootJourney(id string, n int, bootID string) journeyState {
	s := emptyJourney(id)
	for a := 1; a <= n; a++ {
		ts := fixtureTime(a)
		det := orchUnhealthyXIDDetection()
		diag := orchPassThroughDiagnosis(det)
		rr := engine.RecoveryResult{
			Outcome:    engine.ResumeAfterAction,
			ActionType: orchActionReboot,
			Targets:    []engine.Entity{orchNodeEntity()},
			Command:    orchRebootCommand,
		}
		report := orchRecoverySummary(&det, &diag, &rr)
		report.JourneyID = id
		report.Timestamp = ts
		s.Detection.Runs = append(s.Detection.Runs, engine.DetectionRun{Attempt: uint32(a), Timestamp: ts, Result: det})
		s.Diagnostic.Runs = append(s.Diagnostic.Runs, engine.DiagnosticRun{Attempt: uint32(a), Timestamp: ts, Result: diag})
		s.Recovery.Runs = append(s.Recovery.Runs, engine.RecoveryRun{Attempt: uint32(a), Timestamp: ts, BootID: bootID, Result: rr})
		s.Validation.Runs = append(s.Validation.Runs, engine.ValidationRun{Attempt: uint32(a), Timestamp: ts, Result: engine.ValidationResult{
			Decision:      engine.EmitReportAndExit,
			SummaryReport: report,
		}})
	}
	return s
}

// openNoActionJourney builds an open journey where detection, diagnostic, and
// validation runs exist, but recovery_history.json has 0 runs.
func openNoActionJourney(id string) journeyState {
	s := emptyJourney(id)
	ts := fixtureTime(1)
	det := orchUnhealthyXIDDetection()
	diag := orchPassThroughDiagnosis(det)
	report := orchRecoverySummary(&det, &diag, nil)
	report.JourneyID = id
	report.Timestamp = ts
	s.Detection.Runs = []engine.DetectionRun{{Attempt: 1, Timestamp: ts, Result: det}}
	s.Diagnostic.Runs = []engine.DiagnosticRun{{Attempt: 1, Timestamp: ts, Result: diag}}
	s.Validation.Runs = []engine.ValidationRun{{Attempt: 1, Timestamp: ts, Result: engine.ValidationResult{
		Decision:      engine.EmitReportAndExit,
		SummaryReport: report,
	}}}
	return s
}

// completedPassJourney builds a finished journey (healthy node, PASS_REPORT
// saved) that a previous run failed to archive.
func completedPassJourney(id string) journeyState {
	s := emptyJourney(id)
	ts := fixtureTime(1)
	det := orchHealthyDetection()
	report := orchPassSummary(engine.DetectionHistory{Runs: []engine.DetectionRun{{Result: det}}})
	report.JourneyID = id
	report.Timestamp = ts
	s.Detection.Runs = []engine.DetectionRun{{Attempt: 1, Timestamp: ts, Result: det}}
	s.Validation.Runs = []engine.ValidationRun{{Attempt: 1, Timestamp: ts, Result: engine.ValidationResult{
		Decision:      engine.EmitReportAndExit,
		SummaryReport: report,
	}}}
	return s
}

// openTerminalJourney builds an open journey with two finished attempts that
// both found verdict_xid on GPU 0 on bootID. Attempt 1 recommended
// reboot_action and attempt 2 recommended report-host-as-faulty (TERMINAL_ESCALATION).
// Both saved a RECOVERY_REPORT, so report-host-as-faulty is the last recommended action.
func openTerminalJourney(id string, bootID string) journeyState {
	s := openRebootJourney(id, 1, bootID)
	ts := fixtureTime(2)
	det := orchUnhealthyXIDDetection()
	diag := orchPassThroughDiagnosis(det)
	rr := engine.RecoveryResult{
		Outcome:    engine.TerminalEscalation,
		ActionType: orchActionReportHostAsFaulty,
		Targets:    []engine.Entity{orchNodeEntity()},
		Command:    orchReportHostAsFaultyCommand,
	}
	report := orchRecoverySummary(&det, &diag, &rr)
	report.JourneyID = id
	report.Timestamp = ts
	s.Detection.Runs = append(s.Detection.Runs, engine.DetectionRun{Attempt: 2, Timestamp: ts, Result: det})
	s.Diagnostic.Runs = append(s.Diagnostic.Runs, engine.DiagnosticRun{Attempt: 2, Timestamp: ts, Result: diag})
	s.Recovery.Runs = append(s.Recovery.Runs, engine.RecoveryRun{Attempt: 2, Timestamp: ts, BootID: bootID, Result: rr})
	s.Validation.Runs = append(s.Validation.Runs, engine.ValidationRun{Attempt: 2, Timestamp: ts, Result: engine.ValidationResult{
		Decision:      engine.EmitReportAndExit,
		SummaryReport: report,
	}})
	return s
}

func (s journeyState) attempts() map[string][]uint32 {
	m := map[string][]uint32{}
	for _, r := range s.Detection.Runs {
		m[detectionFile] = append(m[detectionFile], r.Attempt)
	}
	for _, r := range s.Diagnostic.Runs {
		m[diagnosticFile] = append(m[diagnosticFile], r.Attempt)
	}
	for _, r := range s.Recovery.Runs {
		m[recoveryFile] = append(m[recoveryFile], r.Attempt)
	}
	for _, r := range s.Validation.Runs {
		m[validationFile] = append(m[validationFile], r.Attempt)
	}
	return m
}

func (s journeyState) journeyIDs() map[string]string {
	return map[string]string{
		detectionFile:  s.Detection.JourneyID,
		diagnosticFile: s.Diagnostic.JourneyID,
		recoveryFile:   s.Recovery.JourneyID,
		validationFile: s.Validation.JourneyID,
	}
}

func writeJSON(t *testing.T, path string, v any) {
	t.Helper()
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatalf("marshal %s: %v", path, err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func readJSON(t *testing.T, path string, v any) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatalf("parsing %s: %v", path, err)
	}
}

// readJourney reads all four history files from dir. Each must exist.
func readJourney(t *testing.T, dir string) journeyState {
	t.Helper()
	var s journeyState
	readJSON(t, filepath.Join(dir, detectionFile), &s.Detection)
	readJSON(t, filepath.Join(dir, diagnosticFile), &s.Diagnostic)
	readJSON(t, filepath.Join(dir, recoveryFile), &s.Recovery)
	readJSON(t, filepath.Join(dir, validationFile), &s.Validation)
	return s
}

// snapshotFiles maps every regular file under root (relative path) to its
// contents, except the lock file in the state directory.
func snapshotFiles(t *testing.T, root string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if rel == lockFileName {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		files[rel] = string(b)
		return nil
	})
	if err != nil {
		t.Fatalf("snapshot of %s: %v", root, err)
	}
	return files
}

// checkHistoryContent checks every written history file for a valid
// schema_version and non-empty run fields (attempt, RFC 3339 timestamp,
// result, and boot_id for recovery runs).
func checkHistoryContent(t *testing.T, where string, s journeyState) {
	t.Helper()
	versions := map[string]uint32{
		detectionFile:  s.Detection.SchemaVersion,
		diagnosticFile: s.Diagnostic.SchemaVersion,
		recoveryFile:   s.Recovery.SchemaVersion,
		validationFile: s.Validation.SchemaVersion,
	}
	for f, v := range versions {
		if v != historySchemaVersion {
			t.Errorf("%s/%s schema_version = %d, want %d", where, f, v, historySchemaVersion)
		}
	}
	checkRun := func(f string, attempt uint32, ts string, resultSet bool) {
		t.Helper()
		if attempt == 0 {
			t.Errorf("%s/%s has a run with attempt 0", where, f)
		}
		if _, err := time.Parse(time.RFC3339, ts); err != nil {
			t.Errorf("%s/%s attempt %d timestamp %q is not RFC 3339: %v", where, f, attempt, ts, err)
		}
		if !resultSet {
			t.Errorf("%s/%s attempt %d has an empty result", where, f, attempt)
		}
	}
	for _, r := range s.Detection.Runs {
		checkRun(detectionFile, r.Attempt, r.Timestamp, r.Result.Status != "")
	}
	for _, r := range s.Diagnostic.Runs {
		checkRun(diagnosticFile, r.Attempt, r.Timestamp, len(r.Result.Verdicts) > 0)
	}
	for _, r := range s.Recovery.Runs {
		checkRun(recoveryFile, r.Attempt, r.Timestamp, r.Result.Outcome != "")
		if r.BootID == "" {
			t.Errorf("%s/%s attempt %d has no boot_id", where, recoveryFile, r.Attempt)
		}
	}
	for _, r := range s.Validation.Runs {
		checkRun(validationFile, r.Attempt, r.Timestamp, r.Result.Decision != "")
	}
}

func maxAttempt(as []uint32) uint32 {
	var m uint32
	for _, a := range as {
		if a > m {
			m = a
		}
	}
	return m
}

func keys(m map[string]string) []string {
	var ks []string
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

// runView is one history run in a form that every history type shares.
type runView struct {
	Attempt   uint32
	Timestamp string
	BootID    string
	Result    any
}

func detRuns(h engine.DetectionHistory) []runView {
	var out []runView
	for _, r := range h.Runs {
		out = append(out, runView{Attempt: r.Attempt, Timestamp: r.Timestamp, Result: r.Result})
	}
	return out
}

func diagRuns(h engine.DiagnosticHistory) []runView {
	var out []runView
	for _, r := range h.Runs {
		out = append(out, runView{Attempt: r.Attempt, Timestamp: r.Timestamp, Result: r.Result})
	}
	return out
}

func recRuns(h engine.RecoveryHistory) []runView {
	var out []runView
	for _, r := range h.Runs {
		out = append(out, runView{Attempt: r.Attempt, Timestamp: r.Timestamp, BootID: r.BootID, Result: r.Result})
	}
	return out
}

func valRuns(h engine.ValidationHistory) []runView {
	var out []runView
	for _, r := range h.Runs {
		out = append(out, runView{Attempt: r.Attempt, Timestamp: r.Timestamp, Result: r.Result})
	}
	return out
}

// wantRuns checks got is exactly prior, followed by next if it's non-nil.
// next's timestamp is set by the orchestrator, so it must only be RFC 3339.
func wantRuns(t *testing.T, what string, got, prior []runView, next *runView) {
	t.Helper()
	want := len(prior)
	if next != nil {
		want++
	}
	if len(got) != want {
		t.Errorf("%s has %d runs, want %d (got %+v)", what, len(got), want, got)
		return
	}
	if diff := cmp.Diff(prior, got[:len(prior)], cmpOpts...); diff != "" {
		t.Errorf("%s prior runs (-want +got):\n%s", what, diff)
	}
	if next == nil {
		return
	}
	last := got[len(got)-1]
	if diff := cmp.Diff(*next, last, slices.Concat(cmpOpts, []cmp.Option{cmpopts.IgnoreFields(runView{}, "Timestamp")})...); diff != "" {
		t.Errorf("%s run for this attempt (-want +got):\n%s", what, diff)
	}
	if _, err := time.Parse(time.RFC3339, last.Timestamp); err != nil {
		t.Errorf("%s attempt %d timestamp %q is not RFC 3339", what, last.Attempt, last.Timestamp)
	}
}
