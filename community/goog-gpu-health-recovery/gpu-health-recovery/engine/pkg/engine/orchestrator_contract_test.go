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

// Package engine_test holds black-box contract tests of the engine
// orchestrator using only the exported engine API, fake stage engines, and a
// temporary state directory.
package engine_test

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/engine"

	"github.com/google/go-cmp/cmp"
)

// Area 1: New run outcomes.

func TestOrchestratorNewRunOutcomes(t *testing.T) {
	t.Run("1.1 New run on healthy node", func(t *testing.T) {
		h := newHarness(t)

		report, err := h.run("")

		report = h.requireReport(report, err, engine.PassReport)
		h.wantCalls(callDetectAll, callValidation)
		h.wantArchived(report.JourneyID)
	})

	t.Run("1.2 New run on unhealthy node reboot", func(t *testing.T) {
		h := newHarness(t)
		h.detection.mode = detectUnhealthyXID

		report, err := h.run("")

		report = h.requireReport(report, err, engine.RecoveryReport)
		h.wantCalls(callDetectAll, callDiagnostic, callPlan, callExecute, callValidation)
		h.wantOpen(report.JourneyID, 1)
	})

	t.Run("1.3 New run suite selection with multiple suites", func(t *testing.T) {
		h := newHarness(t)

		report, err := h.run("")

		report = h.requireReport(report, err, engine.PassReport)
		h.wantCalls(callDetectAll, callValidation)
		if len(h.detection.requests) != 1 {
			t.Fatalf("Detection called %d times, want 1", len(h.detection.requests))
		}
		if diff := cmp.Diff([]string{orchSuitePassive, orchSuiteActive}, h.detection.requests[0].SuiteIDs); diff != "" {
			t.Errorf("Detection SuiteIDs (-want +got):\n%s", diff)
		}
		h.wantArchived(report.JourneyID)
	})

	t.Run("1.4 Journey stays open after terminal escalation", func(t *testing.T) {
		h := newHarness(t)
		h.detection.mode = detectUnhealthyXID
		h.recovery.mode = recoverTerminalEscalation

		report, err := h.run("")

		report = h.requireReport(report, err, engine.RecoveryReport)
		h.wantCalls(callDetectAll, callDiagnostic, callPlan, callExecute, callValidation)
		h.wantOpen(report.JourneyID, 1)
	})
}

// Area 2: Resume rules.

func TestOrchestratorResumeRules(t *testing.T) {
	t.Run("2.1 Resume with matching action name", func(t *testing.T) {
		h := newHarness(t)
		h.writeJourney(openRebootJourney(openJourneyID, 1, setupBootID))
		h.validation.retestFirst = true

		report, err := h.run(orchActionReboot)

		report = h.requireReport(report, err, engine.PassReport)
		if report.JourneyID != openJourneyID {
			t.Errorf("report.JourneyID = %q, want the resumed journey %q", report.JourneyID, openJourneyID)
		}
		// newHarness always writes a boot ID file and the boot ID changed, so
		// no warning is expected (differential for 2.2).
		if warnings := h.logs.messagesAtOrAbove(slog.LevelWarn); len(warnings) != 0 {
			t.Errorf("warnings logged = %q, want none", warnings)
		}
		h.wantCalls(callValidation, callDetectPassive, callValidation)
		h.wantArchived(openJourneyID)
	})

	t.Run("2.2 Resume with matching action and unchanged boot ID", func(t *testing.T) {
		h := newHarness(t)
		h.writeJourney(openRebootJourney(openJourneyID, 1, setupBootID))
		h.setBootID(setupBootID) // reboot_action needs a reboot, but the boot ID didn't change.
		h.validation.retestFirst = true

		report, err := h.run(orchActionReboot)

		warnings := h.logs.messagesAtOrAbove(slog.LevelWarn)
		if !slices.ContainsFunc(warnings, func(w string) bool { return strings.Contains(w, "boot ID") }) {
			t.Errorf("warnings logged = %q, want a warning that the boot ID didn't change after %s", warnings, orchActionReboot)
		}
		h.requireReport(report, err, engine.PassReport)
		h.wantCalls(callValidation, callDetectPassive, callValidation)
		h.wantArchived(openJourneyID)
	})

	t.Run("2.3 Resume with mismatched action name", func(t *testing.T) {
		h := newHarness(t)
		state := openRebootJourney(openJourneyID, 1, setupBootID)
		h.writeJourney(state)
		before := h.snapshot()
		saved := h.savedLastReport()

		report, err := h.run(orchActionMaint)

		if err != nil {
			t.Fatalf("Run() error = %v, want the last SummaryReport reprinted", err)
		}
		if diff := cmp.Diff(saved, report, cmpOpts...); diff != "" {
			t.Errorf("Run() report is not the last SummaryReport (-want +got):\n%s", diff)
		}
		h.wantCalls()
		h.wantUntouched(before)
	})

	t.Run("2.4 Resume with no open journey on disk", func(t *testing.T) {
		h := newHarness(t)
		before := h.snapshot()

		report, err := h.run(orchActionReboot)

		requireError(t, report, err, engine.ErrNoOpenJourney)
		h.wantCalls()
		h.wantUntouched(before)
	})

	t.Run("2.5 Resume when open journey has no recovery action", func(t *testing.T) {
		h := newHarness(t)
		h.writeJourney(openNoActionJourney(openJourneyID))
		before := h.snapshot()

		report, err := h.run(orchActionReboot)

		requireError(t, report, err, engine.ErrNoOpenJourney)
		h.wantCalls()
		h.wantUntouched(before)
	})

	t.Run("2.6 Resume failing retest recommends next recovery action", func(t *testing.T) {
		h := newHarness(t)
		h.writeJourney(openRebootJourney(openJourneyID, 1, setupBootID))
		h.validation.retestFirst = true
		h.detection.mode = detectUnhealthyXID
		h.recovery.mode = recoverResumeAfterAction

		report, err := h.run(orchActionReboot)

		report = h.requireReport(report, err, engine.RecoveryReport)
		if report.JourneyID != openJourneyID {
			t.Errorf("report.JourneyID = %q, want the resumed journey %q", report.JourneyID, openJourneyID)
		}
		h.wantCalls(callValidation, callDetectPassive, callDiagnostic, callPlan, callExecute, callValidation)
		h.wantOpen(openJourneyID, 2)
	})

	t.Run("2.7 Resume with the terminal escalation action archives the journey and starts a new one", func(t *testing.T) {
		h := newHarness(t)
		h.writeJourney(openTerminalJourney(openJourneyID, setupBootID))
		// report-host-as-faulty is the terminal escalation the journey last recommended,
		// so this resume starts a new journey and the engines see no history.
		h.resumeStartsNewJourney = true
		oldFiles := snapshotFiles(t, h.journeyDir())

		report, err := h.run(orchActionReportHostAsFaulty)

		report = h.requireReport(report, err, engine.PassReport)
		h.wantCalls(callDetectAll, callValidation)
		h.wantArchivedFilesUnchanged(openJourneyID, oldFiles)
		if report.JourneyID == openJourneyID {
			t.Errorf("report.JourneyID = %q, want a new journey", report.JourneyID)
		}
		h.wantArchived(report.JourneyID)
	})

	t.Run("2.8 Resume with the action before a terminal escalation reprints the last report", func(t *testing.T) {
		h := newHarness(t)
		h.writeJourney(openTerminalJourney(openJourneyID, setupBootID))
		before := h.snapshot()
		saved := h.savedLastReport()

		// reboot_action was recommended before report-host-as-faulty, so it's not the
		// last recommended action.
		report, err := h.run(orchActionReboot)

		if err != nil {
			t.Fatalf("Run() error = %v, want the last SummaryReport reprinted", err)
		}
		if diff := cmp.Diff(saved, report, cmpOpts...); diff != "" {
			t.Errorf("Run() report is not the last SummaryReport (-want +got):\n%s", diff)
		}
		h.wantCalls()
		h.wantUntouched(before)
	})

	t.Run("2.9 Resume with the terminal escalation action on an unhealthy node leaves the new journey open", func(t *testing.T) {
		h := newHarness(t)
		h.writeJourney(openTerminalJourney(openJourneyID, setupBootID))
		h.resumeStartsNewJourney = true // same as 2.7
		h.detection.mode = detectUnhealthyXID
		oldFiles := snapshotFiles(t, h.journeyDir())

		report, err := h.run(orchActionReportHostAsFaulty)

		report = h.requireReport(report, err, engine.RecoveryReport)
		h.wantCalls(callDetectAll, callDiagnostic, callPlan, callExecute, callValidation)
		h.wantArchivedFilesUnchanged(openJourneyID, oldFiles)
		if report.JourneyID == openJourneyID {
			t.Errorf("report.JourneyID = %q, want a new journey", report.JourneyID)
		}
		h.wantOpen(report.JourneyID, 1)
	})

	t.Run("2.10 Resume when the open journey failed a verdict the spec no longer has", func(t *testing.T) {
		h := newHarness(t)
		h.writeJourney(openRebootJourney(openJourneyID, 1, setupBootID))
		h.validation.err = fmt.Errorf("%w: %q", engine.ErrVerdictNotInSpec, "old_verdict")
		before := h.snapshot()

		report, err := h.run(orchActionReboot)

		requireError(t, report, err, engine.ErrVerdictNotInSpec)
		h.wantCalls(callValidation)
		h.wantUntouched(before)
	})
}

// Area 4: History and attempt numbers.

func TestOrchestratorHistoryAndAttemptNumbers(t *testing.T) {
	t.Run("4.1 Attempt number on initial new run", func(t *testing.T) {
		h := newHarness(t)
		h.setBootID("boot-AAA")
		h.detection.mode = detectUnhealthyXID

		report, err := h.run("")

		report = h.requireReport(report, err, engine.RecoveryReport)
		h.wantCalls(callDetectAll, callDiagnostic, callPlan, callExecute, callValidation)
		s := h.wantOpen(report.JourneyID, 1)
		want := map[string][]uint32{detectionFile: {1}, diagnosticFile: {1}, recoveryFile: {1}, validationFile: {1}}
		if diff := cmp.Diff(want, s.attempts()); diff != "" {
			t.Errorf("history attempts (-want +got):\n%s", diff)
		}
		if len(s.Recovery.Runs) > 0 && s.Recovery.Runs[0].BootID != "boot-AAA" {
			t.Errorf("recovery_history.json boot_id = %q, want %q", s.Recovery.Runs[0].BootID, "boot-AAA")
		}
	})

	t.Run("4.2 Multi-stage resume increments to attempt 2", func(t *testing.T) {
		h := newHarness(t)
		h.writeJourney(openRebootJourney(openJourneyID, 1, setupBootID))
		h.setBootID("boot-BBB")
		h.validation.retestFirst = true
		h.detection.mode = detectUnhealthyXID
		h.recovery.mode = recoverTerminalEscalation

		report, err := h.run(orchActionReboot)

		h.requireReport(report, err, engine.RecoveryReport)
		h.wantCalls(callValidation, callDetectPassive, callDiagnostic, callPlan, callExecute, callValidation)
		s := h.wantOpen(openJourneyID, 2)
		want := map[string][]uint32{detectionFile: {1, 2}, diagnosticFile: {1, 2}, recoveryFile: {1, 2}, validationFile: {1, 2}}
		if diff := cmp.Diff(want, s.attempts()); diff != "" {
			t.Errorf("history attempts (-want +got):\n%s", diff)
		}
		found := false
		for _, r := range s.Recovery.Runs {
			if r.Attempt == 2 {
				found = true
				if r.BootID != "boot-BBB" {
					t.Errorf("recovery run 2 boot_id = %q, want %q", r.BootID, "boot-BBB")
				}
			}
		}
		if !found {
			t.Errorf("recovery_history.json has no attempt 2 run")
		}
	})

	t.Run("4.3 Resume passing retest appends attempt 2 to detection and validation only", func(t *testing.T) {
		h := newHarness(t)
		h.writeJourney(openRebootJourney(openJourneyID, 1, setupBootID))
		h.validation.retestFirst = true

		report, err := h.run(orchActionReboot)

		h.requireReport(report, err, engine.PassReport)
		h.wantCalls(callValidation, callDetectPassive, callValidation)
		s := h.wantArchived(openJourneyID)
		want := map[string][]uint32{detectionFile: {1, 2}, diagnosticFile: {1}, recoveryFile: {1}, validationFile: {1, 2}}
		if diff := cmp.Diff(want, s.attempts()); diff != "" {
			t.Errorf("history attempts (-want +got):\n%s", diff)
		}
	})
}

// Area 5: Unfinished runs and unusable history.

func testUnfinishedRunDropsNewerRecords(t *testing.T) {
	t.Helper()
	h := newHarness(t)
	state := openRebootJourney(openJourneyID, 1, setupBootID)
	stale := orchUnhealthyXIDDetection()
	stale.Tests[0].Checks[0].Messages = []string{"stale unfinished attempt 2"}
	clean := clone(state)
	state.Detection.Runs = append(state.Detection.Runs, engine.DetectionRun{Attempt: 2, Timestamp: fixtureTime(2), Result: stale})
	h.writeJourney(state)
	h.prior = clean // engines must see the history with the unfinished record dropped
	h.validation.retestFirst = true

	report, err := h.run(orchActionReboot)

	h.requireReport(report, err, engine.PassReport)
	h.wantCalls(callValidation, callDetectPassive, callValidation)
	s := h.wantArchived(openJourneyID)
	if diff := cmp.Diff([]uint32{1, 2}, s.attempts()[detectionFile]); diff != "" {
		t.Errorf("detection attempts (-want +got):\n%s", diff)
	}
	if len(s.Detection.Runs) == 2 {
		if diff := cmp.Diff(orchHealthyDetection(), s.Detection.Runs[1].Result, cmpOpts...); diff != "" {
			t.Errorf("detection attempt 2 is not this run's result; the unfinished record was kept (-want +got):\n%s", diff)
		}
	}
	if diff := cmp.Diff([]uint32{1, 2}, s.attempts()[validationFile]); diff != "" {
		t.Errorf("validation attempts (-want +got):\n%s", diff)
	}
}

func testUnusableHistoryOnResume(t *testing.T, setup func(t *testing.T, h *harness)) {
	t.Helper()
	h := newHarness(t)
	setup(t, h)
	before := h.snapshot()

	report, err := h.run(orchActionReboot)

	requireError(t, report, err, engine.ErrNoOpenJourney)
	h.wantCalls()
	h.wantUntouched(before)
}

func testUnusableHistoryOnNewRun(t *testing.T) {
	t.Helper()
	const oldID = "5b7a2c1e-9f3d-4e8a-b6c0-1d2e3f4a5b6c"
	tests := []struct {
		name    string
		corrupt func(t *testing.T, h *harness)
	}{
		{
			name: "CorruptedFile",
			corrupt: func(t *testing.T, h *harness) {
				if err := os.WriteFile(filepath.Join(h.journeyDir(), detectionFile), []byte("not json {"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "UnknownSchemaVersion",
			corrupt: func(t *testing.T, h *harness) {
				s := openRebootJourney(oldID, 1, setupBootID)
				s.Detection.SchemaVersion = 9999
				writeJSON(t, filepath.Join(h.journeyDir(), detectionFile), s.Detection)
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.writeJourney(openRebootJourney(oldID, 1, setupBootID))
			tc.corrupt(t, h)
			oldFiles := snapshotFiles(t, h.journeyDir())

			report, err := h.run("")

			report = h.requireReport(report, err, engine.PassReport)
			h.wantCalls(callDetectAll, callValidation)
			h.wantArchivedFilesUnchanged(oldID, oldFiles)
			if report.JourneyID == oldID {
				t.Errorf("report.JourneyID = %q, want a new journey", report.JourneyID)
			}
			h.wantArchived(report.JourneyID)
		})
	}
}

func testUnfinishedRunWipesPartialRecords(t *testing.T) {
	t.Helper()
	h := newHarness(t)
	clean := openRebootJourney(openJourneyID, 1, setupBootID)
	state := clone(clean)
	// Unfinished attempt 2: Detection, Diagnostic, and Recovery (report-host-as-faulty)
	// saved, but no attempt 2 report.
	ts := fixtureTime(2)
	partialDet := orchUnhealthyXIDDetection()
	partialDet.Tests[0].Checks[0].Messages = []string{"partial unfinished attempt 2"}
	state.Detection.Runs = append(state.Detection.Runs, engine.DetectionRun{Attempt: 2, Timestamp: ts, Result: partialDet})
	state.Diagnostic.Runs = append(state.Diagnostic.Runs, engine.DiagnosticRun{Attempt: 2, Timestamp: ts, Result: orchPassThroughDiagnosis(partialDet)})
	state.Recovery.Runs = append(state.Recovery.Runs, engine.RecoveryRun{Attempt: 2, Timestamp: ts, BootID: setupBootID, Result: engine.RecoveryResult{
		Outcome:    engine.TerminalEscalation,
		ActionType: orchActionReportHostAsFaulty,
		Targets:    []engine.Entity{orchNodeEntity()},
		Command:    orchReportHostAsFaultyCommand,
	}})
	h.writeJourney(state)
	h.prior = clean // wiped first, so engines see only attempt 1
	h.validation.retestFirst = true

	// reboot_action is the last recommended action once the unfinished
	// report-host-as-faulty is wiped.
	report, err := h.run(orchActionReboot)

	h.requireReport(report, err, engine.PassReport)
	h.wantCalls(callValidation, callDetectPassive, callValidation)
	s := h.wantArchived(openJourneyID)
	want := map[string][]uint32{detectionFile: {1, 2}, diagnosticFile: {1}, recoveryFile: {1}, validationFile: {1, 2}}
	if diff := cmp.Diff(want, s.attempts()); diff != "" {
		t.Errorf("history attempts (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(clean.Diagnostic.Runs, s.Diagnostic.Runs, cmpOpts...); diff != "" {
		t.Errorf("diagnostic_history.json, want only the finished attempt 1 (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(clean.Recovery.Runs, s.Recovery.Runs, cmpOpts...); diff != "" {
		t.Errorf("recovery_history.json, want only the finished attempt 1 (-want +got):\n%s", diff)
	}
	if len(s.Detection.Runs) == 2 {
		if diff := cmp.Diff(clean.Detection.Runs[0], s.Detection.Runs[0], cmpOpts...); diff != "" {
			t.Errorf("detection attempt 1 (-want +got):\n%s", diff)
		}
		if diff := cmp.Diff(orchHealthyDetection(), s.Detection.Runs[1].Result, cmpOpts...); diff != "" {
			t.Errorf("detection attempt 2, want this run's clean result (-want +got):\n%s", diff)
		}
	}
	if len(s.Validation.Runs) == 2 {
		if diff := cmp.Diff(clean.Validation.Runs[0], s.Validation.Runs[0], cmpOpts...); diff != "" {
			t.Errorf("validation attempt 1 (-want +got):\n%s", diff)
		}
	}
}

func TestOrchestratorUnfinishedRunsAndUnusableHistory(t *testing.T) {
	t.Run("5.1 Unfinished run on resume drops newer records and reuses attempt", testUnfinishedRunDropsNewerRecords)

	t.Run("5.2 DiagnosticHistory missing on resume", func(t *testing.T) {
		testUnusableHistoryOnResume(t, func(t *testing.T, h *harness) {
			h.writeJourney(openRebootJourney(openJourneyID, 1, setupBootID))
			if err := os.Remove(filepath.Join(h.journeyDir(), diagnosticFile)); err != nil {
				t.Fatal(err)
			}
		})
	})

	t.Run("5.3 DetectionHistory malformed JSON on resume", func(t *testing.T) {
		testUnusableHistoryOnResume(t, func(t *testing.T, h *harness) {
			h.writeJourney(openRebootJourney(openJourneyID, 1, setupBootID))
			if err := os.WriteFile(filepath.Join(h.journeyDir(), detectionFile), []byte(`{"schema_version": 1, "journey_id": `), 0o644); err != nil {
				t.Fatal(err)
			}
		})
	})

	t.Run("5.4 Unknown schema version on resume", func(t *testing.T) {
		testUnusableHistoryOnResume(t, func(t *testing.T, h *harness) {
			h.writeJourney(openRebootJourney(openJourneyID, 1, setupBootID))
			s := openRebootJourney(openJourneyID, 1, setupBootID)
			s.Detection.SchemaVersion = 9999
			writeJSON(t, filepath.Join(h.journeyDir(), detectionFile), s.Detection)
		})
	})

	t.Run("5.5 Journey ID mismatch on resume", func(t *testing.T) {
		testUnusableHistoryOnResume(t, func(t *testing.T, h *harness) {
			const otherID = "5b7a2c1e-9f3d-4e8a-b6c0-1d2e3f4a5b6c"
			// Both IDs are valid UUIDs, so the run fails on the mismatch, not on
			// a malformed journey_id.
			s := openRebootJourney(openJourneyID, 1, setupBootID)
			s.Diagnostic.JourneyID = otherID
			h.writeJourney(s)
		})
	})

	t.Run("5.7 Unusable history on new run archives and starts fresh", testUnusableHistoryOnNewRun)
	t.Run("5.8 Unfinished run wipes partial records across all history files", testUnfinishedRunWipesPartialRecords)
}

// Area 6: Archiving.

func TestOrchestratorArchiving(t *testing.T) {
	t.Run("6.1 New run archives existing open journey before starting fresh", func(t *testing.T) {
		const oldID = "7f9c24e8-3b1a-4d5e-9c6f-0a1b2c3d4e5f"
		h := newHarness(t)
		h.writeJourney(openRebootJourney(oldID, 1, setupBootID))
		oldFiles := snapshotFiles(t, h.journeyDir())

		report, err := h.run("")

		report = h.requireReport(report, err, engine.PassReport)
		h.wantCalls(callDetectAll, callValidation)
		h.wantArchivedFilesUnchanged(oldID, oldFiles)
		if report.JourneyID == oldID {
			t.Errorf("report.JourneyID = %q, want a new journey", report.JourneyID)
		}
		h.wantArchived(report.JourneyID)
	})

	t.Run("6.2 Archiving failure when journey ends still emits report", func(t *testing.T) {
		h := newHarness(t)
		h.makeArchiveUnwritable()

		report, err := h.run("")

		report = h.requireReport(report, err, engine.PassReport)
		h.wantCalls(callDetectAll, callValidation)
		s := readJourney(t, h.journeyDir())
		wantJourneyIDs(t, s, report.JourneyID)
		checkHistoryContent(t, "journey", s)
		h.wantArchiveStillBlocked()
	})

	t.Run("6.3 Next run archives old journey after prior archiving failure", func(t *testing.T) {
		const oldID = "0c1d2e3f-4a5b-4c6d-8e7f-9a0b1c2d3e4f"
		h := newHarness(t)
		h.writeJourney(completedPassJourney(oldID))
		oldFiles := snapshotFiles(t, h.journeyDir())

		report, err := h.run("")

		report = h.requireReport(report, err, engine.PassReport)
		h.wantCalls(callDetectAll, callValidation)
		h.wantArchivedFilesUnchanged(oldID, oldFiles)
		if report.JourneyID == oldID {
			t.Errorf("report.JourneyID = %q, want a new journey", report.JourneyID)
		}
		h.wantArchived(report.JourneyID)
	})

	t.Run("6.4 Next run errors if archiving old journey fails again", func(t *testing.T) {
		h := newHarness(t)
		h.writeJourney(completedPassJourney("0c1d2e3f-4a5b-4c6d-8e7f-9a0b1c2d3e4f"))
		h.makeArchiveUnwritable()
		before := h.snapshot()

		report, err := h.run("")

		requireError(t, report, err, nil) // an archiving error
		h.wantCalls()
		h.wantUntouched(before)
	})

	t.Run("6.5 Resume after failed archive does not resume closed journey", func(t *testing.T) {
		const oldID = "0c1d2e3f-4a5b-4c6d-8e7f-9a0b1c2d3e4f"
		h := newHarness(t)
		h.writeJourney(completedPassJourney(oldID)) // unarchived closed journey, archive writable
		oldFiles := snapshotFiles(t, h.journeyDir())

		report, err := h.run(orchActionReboot)

		requireError(t, report, err, engine.ErrNoOpenJourney)
		h.wantCalls()
		h.wantArchivedFilesUnchanged(oldID, oldFiles)
		if left := snapshotFiles(t, h.journeyDir()); len(left) != 0 {
			t.Errorf("journey/ still has files %v, want empty", keys(left))
		}
		if got := h.archiveEntries(); len(got) != 1 {
			t.Errorf("archive/ has %v, want only the old journey %s", got, oldID)
		}
	})

	t.Run("6.6 Resume with terminal escalation action returns error if archiving fails", func(t *testing.T) {
		h := newHarness(t)
		h.writeJourney(openTerminalJourney(openJourneyID, setupBootID))
		h.makeArchiveUnwritable()
		before := h.snapshot()

		report, err := h.run(orchActionReportHostAsFaulty)

		requireError(t, report, err, nil) // an archiving error
		h.wantCalls()
		h.wantUntouched(before)
	})
}

// Area 7: Concurrency Handling.

func TestOrchestratorConcurrencyHandling(t *testing.T) {
	t.Run("7.1 New run blocked by concurrent lock", func(t *testing.T) {
		h := newHarness(t)
		h.holdLock()
		before := h.snapshot()

		report, err := h.run("")

		requireError(t, report, err, engine.ErrLocked)
		h.wantCalls()
		h.wantUntouched(before)
	})

	t.Run("7.2 Resume run blocked by concurrent lock", func(t *testing.T) {
		h := newHarness(t)
		h.writeJourney(openRebootJourney(openJourneyID, 1, setupBootID))
		h.holdLock()
		before := h.snapshot()

		report, err := h.run(orchActionReboot)

		requireError(t, report, err, engine.ErrLocked)
		h.wantCalls()
		h.wantUntouched(before)
	})

	t.Run("7.3 Run succeeds after lock holder exits", func(t *testing.T) {
		h := newHarness(t)
		h.holdLock()
		before := h.snapshot()

		// First call: the lock is held.
		report, err := h.run("")

		requireError(t, report, err, engine.ErrLocked)
		h.wantCalls()
		h.wantUntouched(before)

		// The external holder exits, then run again.
		h.lockHolderExits()
		h.resetFakes()

		report, err = h.run("")

		report = h.requireReport(report, err, engine.PassReport)
		h.wantCalls(callDetectAll, callValidation)
		h.wantArchived(report.JourneyID)
	})
}

// Area 8: Errors.

// diskOutcome describes the expected state directory contents after a failed run.
type diskOutcome int

const (
	diskUnfinished1 diskOutcome = iota
	diskUntouched
	diskJourneyStartedEmpty
	// diskUnfinishedFromDetection is an unfinished attempt 1 where Detection's
	// own output was invalid.
	diskUnfinishedFromDetection
)

func TestOrchestratorErrors(t *testing.T) {
	tests := []struct {
		name      string
		resume    bool
		setup     func(h *harness)
		wantErr   error
		wantCalls []string
		disk      diskOutcome
	}{
		{
			name:      "8.1 Detection error",
			setup:     func(h *harness) { h.detection.err = ErrDetectionFailed },
			wantErr:   ErrDetectionFailed,
			wantCalls: []string{callDetectAll},
			disk:      diskJourneyStartedEmpty,
		},
		{
			name: "8.2 Diagnostic error",
			setup: func(h *harness) {
				h.detection.mode = detectUnhealthyXID
				h.diagnostic.err = ErrDiagnosticFailed
			},
			wantErr:   ErrDiagnosticFailed,
			wantCalls: []string{callDetectAll, callDiagnostic},
		},
		{
			name: "8.3 Recovery plan error",
			setup: func(h *harness) {
				h.detection.mode = detectUnhealthyXID
				h.recovery.planErr = ErrRecoveryPlanFailed
			},
			wantErr:   ErrRecoveryPlanFailed,
			wantCalls: []string{callDetectAll, callDiagnostic, callPlan},
		},
		{
			name: "8.3 Recovery plan ErrLadderExhausted",
			setup: func(h *harness) {
				h.detection.mode = detectUnhealthyXID
				h.recovery.planErr = orchLadderExhaustedErr()
			},
			wantErr:   engine.ErrLadderExhausted,
			wantCalls: []string{callDetectAll, callDiagnostic, callPlan},
		},
		{
			name: "8.4 Recovery execute error",
			setup: func(h *harness) {
				h.detection.mode = detectUnhealthyXID
				h.recovery.executeErr = ErrRecoveryExecuteFailed
			},
			wantErr:   ErrRecoveryExecuteFailed,
			wantCalls: []string{callDetectAll, callDiagnostic, callPlan, callExecute},
		},
		{
			name:      "8.5 Validation error",
			setup:     func(h *harness) { h.validation.err = ErrValidationFailed },
			wantErr:   ErrValidationFailed,
			wantCalls: []string{callDetectAll, callValidation},
		},
		{
			name:   "8.6 Validation error on resume",
			resume: true,
			setup: func(h *harness) {
				h.writeJourney(openRebootJourney(openJourneyID, 1, setupBootID))
				h.validation.err = ErrValidationFailed
			},
			wantErr:   ErrValidationFailed,
			wantCalls: []string{callValidation},
			disk:      diskUntouched,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			tc.setup(h)
			before := h.snapshot()
			resume := ""
			if tc.resume {
				resume = orchActionReboot
			}

			report, err := h.run(resume)

			requireError(t, report, err, tc.wantErr)
			h.wantCalls(tc.wantCalls...)
			switch tc.disk {
			case diskUntouched:
				h.wantUntouched(before)
			case diskJourneyStartedEmpty:
				h.wantJourneyStartedEmpty()
			default:
				h.wantUnfinished(1)
			}
		})
	}

	t.Run("8.7 Validation TRIGGER_RETEST at end of new run", func(t *testing.T) {
		h := newHarness(t)
		h.validation.retestFirst = true // the end-of-run call is the first Validation call

		report, err := h.run("")

		requireError(t, report, err, nil) // TRIGGER_RETEST outside the start of a resume
		h.wantCalls(callDetectAll, callValidation)
		h.wantUnfinished(1)
	})

	t.Run("8.8 Validation at start of resume returns no retest suite", func(t *testing.T) {
		h := newHarness(t)
		h.writeJourney(openRebootJourney(openJourneyID, 1, setupBootID))
		// Default Validation fake: EMIT_REPORT_AND_EXIT at the start of the resume.
		before := h.snapshot()

		report, err := h.run(orchActionReboot)

		requireError(t, report, err, nil) // a report at the start of a resume
		if len(h.validation.results) > 0 && h.validation.results[0].Decision != engine.EmitReportAndExit {
			t.Fatalf("test setup: first Validation decision = %q, want %q", h.validation.results[0].Decision, engine.EmitReportAndExit)
		}
		h.wantCalls(callValidation)
		h.wantUntouched(before)
	})

	emptyStatus := orchUnhealthyXIDDetection()
	emptyStatus.Status = ""
	unknownStatus := orchUnhealthyXIDDetection()
	unknownStatus.Status = "DEGRADED"
	incompleteTests := []struct {
		name      string
		resume    bool
		setup     func(h *harness)
		wantCalls []string
		disk      diskOutcome
	}{
		{
			name:      "8.9 Detection empty status",
			setup:     func(h *harness) { h.detection.result = &emptyStatus },
			wantCalls: []string{callDetectAll},
			disk:      diskUnfinishedFromDetection,
		},
		{
			name:      "8.9 Detection unknown status",
			setup:     func(h *harness) { h.detection.result = &unknownStatus },
			wantCalls: []string{callDetectAll},
			disk:      diskUnfinishedFromDetection,
		},
		{
			name: "8.10 Diagnostic empty verdicts",
			setup: func(h *harness) {
				h.detection.mode = detectUnhealthyXID
				h.diagnostic.result = &engine.DiagnosticResult{Verdicts: []engine.DiagnosisVerdict{}}
			},
			wantCalls: []string{callDetectAll, callDiagnostic},
			disk:      diskUnfinished1,
		},
		{
			name: "8.11 Recovery empty action type",
			setup: func(h *harness) {
				h.detection.mode = detectUnhealthyXID
				h.recovery.planResult = &engine.RecoveryResult{Outcome: engine.ResumeAfterAction, Targets: []engine.Entity{orchNodeEntity()}}
			},
			wantCalls: []string{callDetectAll, callDiagnostic, callPlan},
			disk:      diskUnfinished1,
		},
		{
			name: "8.11 Recovery unknown outcome",
			setup: func(h *harness) {
				h.detection.mode = detectUnhealthyXID
				h.recovery.planResult = &engine.RecoveryResult{Outcome: "MAYBE_LATER", ActionType: orchActionReboot, Targets: []engine.Entity{orchNodeEntity()}}
			},
			wantCalls: []string{callDetectAll, callDiagnostic, callPlan},
			disk:      diskUnfinished1,
		},
		{
			name:   "8.12 Resume retest with empty suite IDs",
			resume: true,
			setup: func(h *harness) {
				h.writeJourney(openRebootJourney(openJourneyID, 1, setupBootID))
				h.validation.retestFirst = true
				h.validation.retestSuites = []string{}
			},
			wantCalls: []string{callValidation},
			disk:      diskUntouched,
		},
	}
	for _, tc := range incompleteTests {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			tc.setup(h)
			before := h.snapshot()
			resume := ""
			if tc.resume {
				resume = orchActionReboot
			}

			report, err := h.run(resume)

			requireError(t, report, err, nil)
			h.wantCalls(tc.wantCalls...)
			switch tc.disk {
			case diskUntouched:
				h.wantUntouched(before)
			case diskUnfinishedFromDetection:
				h.wantUnfinishedInvalidDetection()
			default:
				h.wantUnfinished(1)
			}
		})
	}

	t.Run("8.13 Spec with no test suites fails before any run", func(t *testing.T) {
		h := newHarness(t)
		// The spec comes from --spec (Config.SpecPath), so engine.New both loads
		// and checks it; whichever step rejects testSuites: [], New must fail.
		specPath := filepath.Join(t.TempDir(), "health_recovery_spec.yaml")
		if err := os.WriteFile(specPath, []byte(orchSpecYAMLWithSuites("[]")), 0o644); err != nil {
			t.Fatal(err)
		}
		before := h.snapshot()

		o, err := engine.New(engine.Config{
			StateDir:   h.stateDir,
			Logger:     slog.New(h.logs),
			SpecPath:   specPath,
			BootIDFile: h.bootIDFile,
			Platform:   orchFixturePlatform,
			Engines: &engine.Engines{
				Detection:  h.detection,
				Diagnostic: h.diagnostic,
				Recovery:   h.recovery,
				Validation: h.validation,
			},
		})

		if err == nil {
			t.Errorf("engine.New() with testSuites: [] = %v, nil; want a non-nil error before any run", o)
		}
		h.wantCalls()
		h.wantUntouched(before)
	})
}

// Area 9: Engine inputs.

func checkValidationRecoveryRun(t *testing.T, what string, runs []engine.RecoveryRun, wantLen int, wantBootID string, wantResult engine.RecoveryResult) {
	t.Helper()
	if len(runs) != wantLen {
		return
	}
	r := runs[wantLen-1]
	if r.BootID != wantBootID {
		t.Errorf("%s boot_id = %q, want %q", what, r.BootID, wantBootID)
	}
	if diff := cmp.Diff(wantResult, r.Result, cmpOpts...); diff != "" {
		t.Errorf("%s result (-want +got):\n%s", what, diff)
	}
}

func testEngineInputsNewHealthy(t *testing.T) {
	t.Helper()
	h := newHarness(t)

	report, err := h.run("")

	report = h.requireReport(report, err, engine.PassReport)
	h.wantCalls(callDetectAll, callValidation)
	if len(h.detection.requests) == 1 {
		if diff := cmp.Diff([]string{orchSuitePassive, orchSuiteActive}, h.detection.requests[0].SuiteIDs); diff != "" {
			t.Errorf("Detection SuiteIDs (-want +got):\n%s", diff)
		}
	}
	if len(h.validation.requests) == 1 {
		req := h.validation.requests[0]
		if got := detectionAttempts(req.DetectionHistory); len(got) != 1 {
			t.Errorf("Validation DetectionHistory has %d runs, want 1", len(got))
		} else if req.DetectionHistory.Runs[0].Result.Status != engine.Healthy {
			t.Errorf("Validation DetectionHistory run status = %q, want HEALTHY", req.DetectionHistory.Runs[0].Result.Status)
		}
		if n := len(req.DiagnosticHistory.Runs); n != 0 {
			t.Errorf("Validation DiagnosticHistory has %d runs, want 0", n)
		}
		if n := len(req.RecoveryHistory.Runs); n != 0 {
			t.Errorf("Validation RecoveryHistory has %d runs, want 0", n)
		}
		if req.RecoveryResult != nil {
			t.Errorf("Validation RecoveryResult = %+v, want nil", req.RecoveryResult)
		}
	}
	h.wantArchived(report.JourneyID)
}

func testEngineInputsNewUnhealthy(t *testing.T) {
	t.Helper()
	h := newHarness(t)
	h.setBootID("boot-AAA")
	h.detection.mode = detectUnhealthyXID

	report, err := h.run("")

	report = h.requireReport(report, err, engine.RecoveryReport)
	h.wantCalls(callDetectAll, callDiagnostic, callPlan, callExecute, callValidation)
	if !onceEach(t, h) {
		return
	}
	id := report.JourneyID
	if diff := cmp.Diff([]string{orchSuitePassive, orchSuiteActive}, h.detection.requests[0].SuiteIDs); diff != "" {
		t.Errorf("Detection SuiteIDs (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(orchUnhealthyXIDDetection(), h.diagnostic.requests[0].DetectionResult, cmpOpts...); diff != "" {
		t.Errorf("Diagnostic DetectionResult (-want +got):\n%s", diff)
	}

	plan := h.recovery.planRequests[0]
	wantHistory(t, "Plan DiagnosticHistory", id, diagnosticAttempts(plan.DiagnosticHistory), []uint32{1}, plan.DiagnosticHistory.JourneyID)
	if len(plan.DiagnosticHistory.Runs) == 1 {
		if diff := cmp.Diff(h.diagnostic.results[0], plan.DiagnosticHistory.Runs[0].Result, cmpOpts...); diff != "" {
			t.Errorf("Plan DiagnosticHistory attempt 1 result (-want +got):\n%s", diff)
		}
	}

	exec := h.recovery.executeRequests[0]
	if diff := cmp.Diff(h.recovery.planResults[0], exec.Plan, cmpOpts...); diff != "" {
		t.Errorf("Execute Plan (-want +got):\n%s", diff)
	}
	wantHistory(t, "Execute DetectionHistory", id, detectionAttempts(exec.DetectionHistory), []uint32{1}, exec.DetectionHistory.JourneyID)
	wantHistory(t, "Execute DiagnosticHistory", id, diagnosticAttempts(exec.DiagnosticHistory), []uint32{1}, exec.DiagnosticHistory.JourneyID)

	val := h.validation.requests[0]
	wantHistory(t, "Validation DetectionHistory", id, detectionAttempts(val.DetectionHistory), []uint32{1}, val.DetectionHistory.JourneyID)
	wantHistory(t, "Validation DiagnosticHistory", id, diagnosticAttempts(val.DiagnosticHistory), []uint32{1}, val.DiagnosticHistory.JourneyID)
	wantHistory(t, "Validation RecoveryHistory", id, recoveryAttempts(val.RecoveryHistory), []uint32{1}, val.RecoveryHistory.JourneyID)
	checkValidationRecoveryRun(t, "Validation RecoveryHistory attempt 1", val.RecoveryHistory.Runs, 1, "boot-AAA", h.recovery.executeResults[0])
	if diff := cmp.Diff(&h.recovery.executeResults[0], val.RecoveryResult, cmpOpts...); diff != "" {
		t.Errorf("Validation RecoveryResult (-want +got):\n%s", diff)
	}
	if val.Status != engine.Unhealthy {
		t.Errorf("Validation Status = %q, want UNHEALTHY", val.Status)
	}
	h.wantOpen(id, 1)
}

func testEngineInputsResumePass(t *testing.T) {
	t.Helper()
	h := newHarness(t)
	prior := openRebootJourney(openJourneyID, 1, setupBootID)
	h.writeJourney(prior)
	h.setBootID("boot-BBB")
	h.validation.retestFirst = true

	report, err := h.run(orchActionReboot)

	h.requireReport(report, err, engine.PassReport)
	h.wantCalls(callValidation, callDetectPassive, callValidation)
	if len(h.validation.requests) != 2 || len(h.detection.requests) != 1 {
		t.Fatalf("got %d Validation and %d Detection calls, want 2 and 1", len(h.validation.requests), len(h.detection.requests))
	}

	retest := h.validation.requests[0]
	wantPriorHistories(t, "Validation (retest)", prior, retest)

	if diff := cmp.Diff([]string{orchSuitePassive}, h.detection.requests[0].SuiteIDs); diff != "" {
		t.Errorf("Detection SuiteIDs (-want +got):\n%s", diff)
	}

	final := h.validation.requests[1]
	wantHistory(t, "final Validation DetectionHistory", openJourneyID, detectionAttempts(final.DetectionHistory), []uint32{1, 2}, final.DetectionHistory.JourneyID)
	if len(final.DetectionHistory.Runs) == 2 {
		if diff := cmp.Diff(prior.Detection.Runs[0], final.DetectionHistory.Runs[0], cmpOpts...); diff != "" {
			t.Errorf("final Validation DetectionHistory attempt 1 (-want +got):\n%s", diff)
		}
		if diff := cmp.Diff(orchHealthyDetection(), final.DetectionHistory.Runs[1].Result, cmpOpts...); diff != "" {
			t.Errorf("final Validation DetectionHistory attempt 2 result (-want +got):\n%s", diff)
		}
	}
	if diff := cmp.Diff(prior.Diagnostic, final.DiagnosticHistory, cmpOpts...); diff != "" {
		t.Errorf("final Validation DiagnosticHistory, want prior history (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(prior.Recovery, final.RecoveryHistory, cmpOpts...); diff != "" {
		t.Errorf("final Validation RecoveryHistory, want prior history (-want +got):\n%s", diff)
	}
	if final.Status != engine.Healthy {
		t.Errorf("final Validation Status = %q, want HEALTHY", final.Status)
	}
	h.wantArchived(openJourneyID)
}

func checkResumeFailurePlanAndExecInputs(t *testing.T, h *harness, prior journeyState) {
	t.Helper()
	plan := h.recovery.planRequests[0]
	wantHistory(t, "Plan DiagnosticHistory", openJourneyID, diagnosticAttempts(plan.DiagnosticHistory), []uint32{1, 2}, plan.DiagnosticHistory.JourneyID)
	if len(plan.DiagnosticHistory.Runs) == 2 {
		if diff := cmp.Diff(h.diagnostic.results[0], plan.DiagnosticHistory.Runs[1].Result, cmpOpts...); diff != "" {
			t.Errorf("Plan DiagnosticHistory attempt 2 result (-want +got):\n%s", diff)
		}
	}
	if diff := cmp.Diff(prior.Recovery, plan.RecoveryHistory, cmpOpts...); diff != "" {
		t.Errorf("Plan RecoveryHistory, want prior history with attempt 1 (-want +got):\n%s", diff)
	}

	exec := h.recovery.executeRequests[0]
	if diff := cmp.Diff(h.recovery.planResults[0], exec.Plan, cmpOpts...); diff != "" {
		t.Errorf("Execute Plan (-want +got):\n%s", diff)
	}
	wantHistory(t, "Execute DetectionHistory", openJourneyID, detectionAttempts(exec.DetectionHistory), []uint32{1, 2}, exec.DetectionHistory.JourneyID)
	wantHistory(t, "Execute DiagnosticHistory", openJourneyID, diagnosticAttempts(exec.DiagnosticHistory), []uint32{1, 2}, exec.DiagnosticHistory.JourneyID)
	if diff := cmp.Diff(prior.Recovery, exec.RecoveryHistory, cmpOpts...); diff != "" {
		t.Errorf("Execute RecoveryHistory, want prior history (-want +got):\n%s", diff)
	}
	if exec.ValidationHistory.JourneyID != openJourneyID || len(exec.ValidationHistory.Runs) == 0 {
		t.Errorf("Execute ValidationHistory = %+v, want the journey's validation history", exec.ValidationHistory)
	} else if diff := cmp.Diff(prior.Validation.Runs[0], exec.ValidationHistory.Runs[0], cmpOpts...); diff != "" {
		t.Errorf("Execute ValidationHistory attempt 1 (-want +got):\n%s", diff)
	}
}

func testEngineInputsResumeFailure(t *testing.T) {
	t.Helper()
	h := newHarness(t)
	prior := openRebootJourney(openJourneyID, 1, setupBootID)
	h.writeJourney(prior)
	h.setBootID("boot-BBB")
	h.validation.retestFirst = true
	h.detection.mode = detectUnhealthyXID
	h.recovery.mode = recoverTerminalEscalation

	report, err := h.run(orchActionReboot)

	h.requireReport(report, err, engine.RecoveryReport)
	h.wantCalls(callValidation, callDetectPassive, callDiagnostic, callPlan, callExecute, callValidation)
	if len(h.validation.requests) != 2 || !onceEach(t, h) {
		t.Fatalf("got %d Validation calls, want 2", len(h.validation.requests))
	}

	wantPriorHistories(t, "Validation (retest)", prior, h.validation.requests[0])

	if diff := cmp.Diff([]string{orchSuitePassive}, h.detection.requests[0].SuiteIDs); diff != "" {
		t.Errorf("Detection SuiteIDs (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(orchUnhealthyXIDDetection(), h.diagnostic.requests[0].DetectionResult, cmpOpts...); diff != "" {
		t.Errorf("Diagnostic DetectionResult (-want +got):\n%s", diff)
	}

	checkResumeFailurePlanAndExecInputs(t, h, prior)

	final := h.validation.requests[1]
	wantHistory(t, "final Validation DetectionHistory", openJourneyID, detectionAttempts(final.DetectionHistory), []uint32{1, 2}, final.DetectionHistory.JourneyID)
	wantHistory(t, "final Validation DiagnosticHistory", openJourneyID, diagnosticAttempts(final.DiagnosticHistory), []uint32{1, 2}, final.DiagnosticHistory.JourneyID)
	wantHistory(t, "final Validation RecoveryHistory", openJourneyID, recoveryAttempts(final.RecoveryHistory), []uint32{1, 2}, final.RecoveryHistory.JourneyID)
	checkValidationRecoveryRun(t, "final Validation RecoveryHistory attempt 2", final.RecoveryHistory.Runs, 2, "boot-BBB", h.recovery.executeResults[0])
	if diff := cmp.Diff(&h.recovery.executeResults[0], final.RecoveryResult, cmpOpts...); diff != "" {
		t.Errorf("final Validation RecoveryResult (-want +got):\n%s", diff)
	}
	if final.Status != engine.Unhealthy {
		t.Errorf("final Validation Status = %q, want UNHEALTHY", final.Status)
	}
	h.wantOpen(openJourneyID, 2)
}

func TestOrchestratorEngineInputs(t *testing.T) {
	t.Run("9.1 Engine inputs on new run with healthy node", testEngineInputsNewHealthy)
	t.Run("9.2 Engine inputs on new run with unhealthy node", testEngineInputsNewUnhealthy)
	t.Run("9.3 Engine inputs on resume run with retest and pass", testEngineInputsResumePass)
	t.Run("9.4 Engine inputs on resume run with retest and failure", testEngineInputsResumeFailure)
}

// Area 10: Attempt Cap.

func TestOrchestratorAttemptCap(t *testing.T) {
	t.Run("10.1 Attempt cap reached halts before detection on resume", func(t *testing.T) {
		h := newHarness(t)
		h.writeJourney(openRebootJourney(openJourneyID, engine.AttemptCap, setupBootID))
		h.validation.retestFirst = true
		before := h.snapshot()

		report, err := h.run(orchActionReboot)

		requireError(t, report, err, engine.ErrAttemptCapReached)
		h.wantCalls(callValidation)
		h.wantUntouched(before)
	})

	t.Run("10.2 Report reprints do not count toward cap", func(t *testing.T) {
		h := newHarness(t)
		state := openRebootJourney(openJourneyID, engine.AttemptCap-1, setupBootID)
		h.writeJourney(state)
		before := h.snapshot()
		saved := h.savedLastReport()

		// First call: mismatched action reprints the last report.
		report, err := h.run(orchActionMaint)

		if err != nil {
			t.Fatalf("first Run(%s) error = %v, want the last SummaryReport reprinted", orchActionMaint, err)
		}
		if diff := cmp.Diff(saved, report, cmpOpts...); diff != "" {
			t.Errorf("first Run(%s) report is not the last SummaryReport (-want +got):\n%s", orchActionMaint, diff)
		}
		h.wantCalls()
		h.wantUntouched(before)

		// Second call: matching action proceeds to a RECOVERY_REPORT.
		h.resetFakes()
		h.validation.retestFirst = true
		h.detection.mode = detectUnhealthyXID

		report, err = h.run(orchActionReboot)

		h.requireReport(report, err, engine.RecoveryReport)
		h.wantCalls(callValidation, callDetectPassive, callDiagnostic, callPlan, callExecute, callValidation)
		s := h.wantOpen(openJourneyID, engine.AttemptCap)
		if got := len(s.Recovery.Runs); got != engine.AttemptCap {
			t.Errorf("recovery_history.json has %d runs, want %d", got, engine.AttemptCap)
		}
	})
}

// Area 11: Platform.

// TestOrchestratorPlatform checks that engine.New takes Config.Platform only if
// the spec lists it in metadata.targetPlatform.
func TestOrchestratorPlatform(t *testing.T) {
	for _, platform := range []string{"gb200", "gb300"} {
		t.Run("11.1 Listed platform "+platform+" runs", func(t *testing.T) {
			h := newHarness(t)
			h.platform = platform
			report, err := h.run("")
			report = h.requireReport(report, err, engine.PassReport)
			h.wantCalls(callDetectAll, callValidation)
			h.wantArchived(report.JourneyID)
		})
	}

	noPlatforms := orchFixtureSpec(t)
	noPlatforms.Metadata.TargetPlatform = nil
	tests := []struct {
		name     string
		spec     *engine.HealthRecoverySpec
		platform string
	}{
		{name: "11.2 Empty platform fails", spec: orchFixtureSpec(t), platform: ""},
		{name: "11.2 Uppercase platform GB200 fails", spec: orchFixtureSpec(t), platform: "GB200"},
		{name: "11.2 Unlisted platform h100 fails", spec: orchFixtureSpec(t), platform: "h100"},
		{name: "11.3 Spec with no targetPlatform fails", spec: noPlatforms, platform: orchFixturePlatform},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			before := h.snapshot()
			engines := &engine.Engines{Detection: h.detection, Diagnostic: h.diagnostic, Recovery: h.recovery, Validation: h.validation}
			_, err := engine.New(engine.Config{StateDir: h.stateDir, Spec: tc.spec, BootIDFile: h.bootIDFile, Platform: tc.platform, Engines: engines})
			if err == nil || !strings.Contains(err.Error(), "Config.Platform") {
				t.Errorf("engine.New(Platform: %q) error = %v, want an error naming Config.Platform", tc.platform, err)
			}
			h.wantCalls()
			h.wantUntouched(before)
		})
	}
}

// Helpers for engine-input checks.

// onceEach reports whether Detection, Diagnostic, Plan, Execute, and
// Validation each got at least one call, so their requests can be indexed.
func onceEach(t *testing.T, h *harness) bool {
	t.Helper()
	ok := len(h.detection.requests) >= 1 && len(h.diagnostic.requests) >= 1 && len(h.diagnostic.results) >= 1 &&
		len(h.recovery.planRequests) >= 1 && len(h.recovery.planResults) >= 1 &&
		len(h.recovery.executeRequests) >= 1 && len(h.recovery.executeResults) >= 1 &&
		len(h.validation.requests) >= 1
	if !ok {
		t.Errorf("not every engine was called; can't check engine inputs")
	}
	return ok
}

// wantPriorHistories checks that a ValidationRequest carries the journey's
// histories as saved on disk before the run.
func wantPriorHistories(t *testing.T, who string, prior journeyState, req engine.ValidationRequest) {
	t.Helper()
	if diff := cmp.Diff(prior.Detection, req.DetectionHistory, cmpOpts...); diff != "" {
		t.Errorf("%s DetectionHistory, want prior history (-want +got):\n%s", who, diff)
	}
	if diff := cmp.Diff(prior.Diagnostic, req.DiagnosticHistory, cmpOpts...); diff != "" {
		t.Errorf("%s DiagnosticHistory, want prior history (-want +got):\n%s", who, diff)
	}
	if diff := cmp.Diff(prior.Recovery, req.RecoveryHistory, cmpOpts...); diff != "" {
		t.Errorf("%s RecoveryHistory, want prior history (-want +got):\n%s", who, diff)
	}
}

func wantHistory(t *testing.T, what, wantID string, gotAttempts, wantAttempts []uint32, gotID string) {
	t.Helper()
	if gotID != wantID {
		t.Errorf("%s journey ID = %q, want %q", what, gotID, wantID)
	}
	if diff := cmp.Diff(wantAttempts, gotAttempts, cmpOpts...); diff != "" {
		t.Errorf("%s attempts (-want +got):\n%s", what, diff)
	}
}

func detectionAttempts(h engine.DetectionHistory) []uint32 {
	var as []uint32
	for _, r := range h.Runs {
		as = append(as, r.Attempt)
	}
	return as
}

func diagnosticAttempts(h engine.DiagnosticHistory) []uint32 {
	var as []uint32
	for _, r := range h.Runs {
		as = append(as, r.Attempt)
	}
	return as
}

func recoveryAttempts(h engine.RecoveryHistory) []uint32 {
	var as []uint32
	for _, r := range h.Runs {
		as = append(as, r.Attempt)
	}
	return as
}
