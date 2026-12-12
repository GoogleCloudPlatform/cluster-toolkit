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

package journey_test

// Tests of runs with --resume-after-recovery that return a report: a resume
// after a reboot that clears or keeps the fault, a resume of a terminal
// escalation, a resume with an action that isn't the last one recommended,
// and the warning a resume logs when the boot ID shows the reboot never
// happened.

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"community/goog-gpu-health-recovery/gpu-health-recovery/e2etest/internal/testutil"
	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/engine"
	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/plugin/api"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
)

func TestRebootResumeClosesJourney(t *testing.T) {
	h := newLifecycleHarness(t, nil, shippedRead(t, shippedEMClean), hvWithXID(t, "79"))

	report1 := mustRecommend(t, h, "", testutil.ActionReboot)

	h.setBootID(t, "boot-2")
	h.setResponses(t, shippedRead(t, shippedEMClean), shippedHVResponse(t, shippedHVClean))
	h.clearPluginCalls(t)

	call := fmt.Sprintf("Orchestrator.Run(attempt=2, resume=%q)", testutil.ActionReboot)
	report2, err := h.run(t.Context(), testutil.ActionReboot)
	if err != nil {
		t.Fatalf("%s unexpected error: %v", call, err)
	}
	checkReport(t, h, call, report2, "", "")
	if report2.JourneyID != report1.JourneyID {
		t.Errorf("%s JourneyID = %q, want %q", call, report2.JourneyID, report1.JourneyID)
	}
	checkOpenJourney(t, h, call, false)
	if _, err := os.Stat(h.archiveDir(report1.JourneyID)); err != nil {
		t.Errorf("os.Stat(archive/%s) unexpected error: %v", report1.JourneyID, err)
	}
	// The resume retested the node in the same journey: both test plugins
	// ran again, no recovery plugin did, and the archive holds both attempts.
	checkPluginsRan(t, h, call, shippedEM, shippedHV)
	if diff := cmp.Diff([]uint32{1, 2}, attemptsOf(testutil.ReadJourney(t, h.archiveDir(report1.JourneyID)))); diff != "" {
		t.Errorf("%s archived detection attempts (-want +got):\n%s", call, diff)
	}
}

// checkRnREscalationRequest checks the recovery request sent to
// gce-report-faulty-plugin on attempt 2 after reboot-os and verifies that its
// journey log directory holds history_journey.json.
func checkRnREscalationRequest(t *testing.T, h *lifecycleHarness, journeyID string) {
	t.Helper()
	req := readRecoveryRequest(t, h.pluginDir, pluginRnR)
	if req.Context.Action != testutil.ActionRnR {
		t.Errorf("gce-report-faulty-plugin request Context.Action = %q, want %q", req.Context.Action, testutil.ActionRnR)
	}
	if req.Journey == nil {
		t.Fatalf("gce-report-faulty-plugin request Journey = nil, want non-nil")
	}
	if req.Journey.JourneyID != journeyID || req.Journey.Attempt != 2 {
		t.Errorf("gce-report-faulty-plugin request JourneyID=%q Attempt=%d, want JourneyID=%q Attempt=2", req.Journey.JourneyID, req.Journey.Attempt, journeyID)
	}
	wantTaken := []api.ActionTaken{{Attempt: 1, Action: testutil.ActionReboot, BootID: "boot-1"}}
	if diff := cmp.Diff(wantTaken, req.Journey.ActionsTaken, cmpopts.IgnoreFields(api.ActionTaken{}, "Timestamp")); diff != "" {
		t.Errorf("gce-report-faulty-plugin request Journey.ActionsTaken diff (-want +got):\n%s", diff)
	}
	if len(req.Journey.ActionsTaken) > 0 && req.Journey.ActionsTaken[0].Timestamp == "" {
		t.Errorf("gce-report-faulty-plugin request Journey.ActionsTaken[0].Timestamp = %q, want non-empty", req.Journey.ActionsTaken[0].Timestamp)
	}
	wantLogDir := filepath.Join(h.logDir, "journey_logs", journeyID)
	if req.Journey.JourneyLogDir != wantLogDir {
		t.Errorf("gce-report-faulty-plugin request Journey.JourneyLogDir = %q, want %q", req.Journey.JourneyLogDir, wantLogDir)
	}
	if _, err := os.Stat(filepath.Join(wantLogDir, "history_journey.json")); err != nil {
		t.Errorf("os.Stat(%s/history_journey.json) unexpected error: %v", wantLogDir, err)
	}
}

func TestPersistentFaultEscalatesToReportFaultyHost(t *testing.T) {
	h := newLifecycleHarness(t, nil, shippedRead(t, shippedEMClean), hvWithXID(t, "79"))

	report1 := mustRecommend(t, h, "", testutil.ActionReboot)

	h.setBootID(t, "boot-2")
	h.clearPluginCalls(t)

	call := fmt.Sprintf("Orchestrator.Run(attempt=2, resume=%q)", testutil.ActionReboot)
	report2, err := h.run(t.Context(), testutil.ActionReboot)
	if err != nil {
		t.Fatalf("%s unexpected error: %v", call, err)
	}
	checkReport(t, h, call, report2, testutil.ActionRnR, cmdRnR)
	if report2.JourneyID != report1.JourneyID {
		t.Errorf("%s JourneyID = %q, want %q", call, report2.JourneyID, report1.JourneyID)
	}
	// The resume goes to Validation, which picks passive-suite, then to
	// Detection, which runs every test in that suite:
	// emergent-maintenance-check on
	// gce-emergent-maintenance-plugin and dsx-hv-passive-check on dsx-hv-plugin
	// in the shipped spec. XID 79 persists and the reboot was taken, so
	// Recovery gives one action, the next gpu_xid_79 step report-faulty-host,
	// and Execute calls its plugin gce-report-faulty-plugin.
	// linux-os-reboot-plugin and hold-node-plugin must not
	// run, and gce-emergent-maintenance-plugin runs its check but not its
	// execute.
	checkPluginsRan(t, h, call, shippedEM, shippedHV, pluginRnR)
	if got := readTestRequest(t, h.pluginDir, shippedEM).TestID; got != shippedTestEM {
		t.Errorf("%s last %s request TestID = %q, want %q", call, shippedEM, got, shippedTestEM)
	}

	checkRnREscalationRequest(t, h, report1.JourneyID)
	// The terminal escalation keeps the journey open with both attempts.
	checkOpenJourney(t, h, call, true)
	if diff := cmp.Diff([]uint32{1, 2}, attemptsOf(testutil.ReadJourney(t, h.journeyDir()))); diff != "" {
		t.Errorf("%s open journey detection attempts (-want +got):\n%s", call, diff)
	}
}

// TestNVLinkFabricFaultEscalatesToHold reboots after nvlink_fabric_health
// fails and resumes while it still fails. The shipped ladder for the check is
// reboot-os and then hold-node, so the resume skips the reboot already taken
// and escalates to hold-node in the same journey, which stays open.
func TestNVLinkFabricFaultEscalatesToHold(t *testing.T) {
	// health_recovery_spec.yaml (recoveryActionRegistry) registers the hold-node
	// action with the hold-node-plugin plugin.
	const (
		actionHold = "hold-node"
		pluginHold = "hold-node-plugin"
	)
	// health_recovery_spec.yaml (testRegistry): nvlink_fabric_health passes
	// only while each of its four signals is not true, so one true signal
	// fails it. dsx-hv-plugin attributes NVLink checks to a GPU,
	// so the fault sits on the first GPU that reports the check.
	fault := hvWithFault(t, "nvlink_fabric_health", 1, map[string]any{
		"fabric_bandwidth_degraded":         false,
		"fabric_route_recovery_in_progress": false,
		"fabric_route_unhealthy":            true,
		"fabric_access_timeout_recovery":    false,
	})
	h := newLifecycleHarness(t, nil, shippedRead(t, shippedEMClean), fault)

	// health_recovery_spec.yaml (verdictMappings): the nvlink_fabric_health
	// ladder starts at reboot-os.
	report1 := mustRecommend(t, h, "", testutil.ActionReboot)

	h.setBootID(t, "boot-2")
	h.clearPluginCalls(t)

	call := fmt.Sprintf("Orchestrator.Run(attempt=2, resume=%q)", testutil.ActionReboot)
	report2, err := h.run(t.Context(), testutil.ActionReboot)
	if err != nil {
		t.Fatalf("%s unexpected error: %v", call, err)
	}
	// mergeWithHistory drops the reboot taken on attempt 1, so hold-node is
	// the next step. hold-node is a TERMINAL_ESCALATION on the node, so the
	// guide has no retest suite and gets the terminal message.
	checkReport(t, h, call, report2, actionHold, h.actionCommand(t, actionHold))
	// --resume-after-recovery continues the open journey.
	if report2.JourneyID != report1.JourneyID {
		t.Errorf("%s JourneyID = %q, want %q", call, report2.JourneyID, report1.JourneyID)
	}
	// The resume goes to Validation and then to Detection, which runs both
	// tests of passive-suite. Execute calls only the plugin registered for
	// hold-node, so linux-os-reboot-plugin and
	// gce-report-faulty-plugin must not run, and
	// gce-emergent-maintenance-plugin runs its check but not its execute.
	checkPluginsRan(t, h, call, shippedEM, shippedHV, pluginHold)
	if got := readTestRequest(t, h.pluginDir, shippedEM).TestID; got != shippedTestEM {
		t.Errorf("%s last %s request TestID = %q, want %q", call, shippedEM, got, shippedTestEM)
	}

	// Execute fills the request with the action, the node identity (with this
	// boot's ID added), and the node as the one target, and
	// parameters is {} because hold-node has none. hold-node leaves
	// requireJourneyContext unset, and
	// health_recovery_spec.v1alpha1.schema.json defaults it to false, so the
	// request carries no journey.
	if req := readRecoveryRequest(t, h.pluginDir, pluginHold); req.Journey != nil {
		t.Errorf("hold-node request Journey = %+v, want nil", req.Journey)
	}
	raw, err := os.ReadFile(filepath.Join(h.pluginDir, pluginHold+".stdin"))
	if err != nil {
		t.Fatalf("read stdin recorded by %q: %v", pluginHold, err)
	}
	var envelope struct {
		Request map[string]any `json:"request"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatalf("unmarshal stdin recorded by %q: %v\nraw: %s", pluginHold, err, raw)
	}
	wantRequest := map[string]any{
		"context": map[string]any{
			"action":  actionHold,
			"node":    map[string]any{"instance_name": testNodeName, "zone": testZone, "boot_id": "boot-2"},
			"targets": []any{map[string]any{"kind": "NODE"}},
		},
		"parameters": map[string]any{},
	}
	if diff := cmp.Diff(wantRequest, envelope.Request); diff != "" {
		t.Errorf("hold-node request (-want +got):\n%s", diff)
	}
	// Execute writes a journey log only for
	// an action that requests the journey context, and neither reboot-os
	// nor hold-node does.
	if got := testutil.ListDir(t, h.logDir); len(got) != 0 {
		t.Errorf("after %s, the log directory holds %q, want it untouched", call, got)
	}

	// A run that ends with a recommended action,
	// a terminal escalation included, keeps the journey open and archives
	// nothing. The journey holds both attempts, and the orchestrator saved
	// each recovery step with the boot it was recommended on.
	checkOpenJourney(t, h, call, true)
	if got := h.archived(t); len(got) != 0 {
		t.Errorf("after %s, archived journeys = %q, want none", call, got)
	}
	j := testutil.ReadJourney(t, h.journeyDir())
	if diff := cmp.Diff([]uint32{1, 2}, attemptsOf(j)); diff != "" {
		t.Errorf("%s open journey detection attempts (-want +got):\n%s", call, diff)
	}
	var steps []string
	for _, r := range j.Recovery.Runs {
		steps = append(steps, fmt.Sprintf("attempt %d: %s on %s", r.Attempt, r.Result.ActionType, r.BootID))
	}
	wantSteps := []string{"attempt 1: " + testutil.ActionReboot + " on boot-1", "attempt 2: " + actionHold + " on boot-2"}
	if diff := cmp.Diff(wantSteps, steps); diff != "" {
		t.Errorf("%s open journey recovery steps (-want +got):\n%s", call, diff)
	}
}

// TestTerminalEscalationResumeStartsNewJourney resumes each terminal
// escalation with its own action once the node is healthy again. A terminal
// step has no retest, so the resume archives the journey as it was left and
// checks the node from scratch in a new journey.
func TestTerminalEscalationResumeStartsNewJourney(t *testing.T) {
	tests := []struct {
		name   string
		emResp func(*testing.T) []byte
		hvResp func(*testing.T) []byte
		action string
	}{
		{
			name:   "approve_emergent_maintenance",
			emResp: func(t *testing.T) []byte { return shippedRead(t, shippedEMPending) },
			hvResp: func(t *testing.T) []byte { return shippedHVResponse(t, shippedHVClean) },
			action: testutil.ActionEM,
		},
		{
			name:   "report_faulty_host",
			emResp: func(t *testing.T) []byte { return shippedRead(t, shippedEMClean) },
			hvResp: func(t *testing.T) []byte { return hvWithXID(t, "142") },
			action: testutil.ActionRnR,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newLifecycleHarness(t, nil, tc.emResp(t), tc.hvResp(t))
			first := mustRecommend(t, h, "", tc.action)
			left := dirContents(t, h.journeyDir())
			if len(left) == 0 {
				t.Fatalf("no open journey after the run that recommended %s", tc.action)
			}

			h.setResponses(t, shippedRead(t, shippedEMClean), shippedHVResponse(t, shippedHVClean))
			h.clearPluginCalls(t)
			call := fmt.Sprintf("Orchestrator.Run(resume=%q)", tc.action)
			report, err := h.run(t.Context(), tc.action)
			if err != nil {
				t.Fatalf("%s unexpected error: %v", call, err)
			}
			checkReport(t, h, call, report, "", "")
			if report.JourneyID == first.JourneyID {
				t.Errorf("%s JourneyID = %q, want a new journey", call, report.JourneyID)
			}
			if diff := cmp.Diff(left, dirContents(t, h.archiveDir(first.JourneyID))); diff != "" {
				t.Errorf("%s archive/%s differs from the journey it closed (-want +got):\n%s", call, first.JourneyID, diff)
			}
			// Fresh detection ran both test plugins,
			// gce-emergent-maintenance-plugin only for its check, and no
			// recovery plugin ran on the healthy node.
			checkPluginsRan(t, h, call, shippedEM, shippedHV)
			if got := readTestRequest(t, h.pluginDir, shippedEM).TestID; got != shippedTestEM {
				t.Errorf("%s last %s request TestID = %q, want %q", call, shippedEM, got, shippedTestEM)
			}
			// The new journey passed at attempt 1 and sits in the archive next
			// to the old one.
			checkOpenJourney(t, h, call, false)
			if diff := cmp.Diff(slices.Sorted(slices.Values([]string{first.JourneyID, report.JourneyID})), h.archived(t)); diff != "" {
				t.Errorf("%s archived journeys (-want +got):\n%s", call, diff)
			}
			if diff := cmp.Diff([]uint32{1}, attemptsOf(testutil.ReadJourney(t, h.archiveDir(report.JourneyID)))); diff != "" {
				t.Errorf("%s new journey detection attempts (-want +got):\n%s", call, diff)
			}
		})
	}
}

// TestResumeWithWrongActionReprintsLastReport resumes an open journey with an
// action that is not the last one recommended. The run must reprint the last
// report without running a plugin or touching the journey, both for a
// resumable step and for a terminal escalation resumed with the step before
// it.
func TestResumeWithWrongActionReprintsLastReport(t *testing.T) {
	tests := []struct {
		name string
		// open leaves a journey open and returns the last report it printed.
		open        func(*testing.T, *lifecycleHarness) *engine.SummaryReport
		wrongAction string
	}{
		{
			// Jumping ahead to the escalation does not count as doing the
			// reboot.
			name: "reboot_resumed_with_report_faulty_host",
			open: func(t *testing.T, h *lifecycleHarness) *engine.SummaryReport {
				return mustRecommend(t, h, "", testutil.ActionReboot)
			},
			wrongAction: testutil.ActionRnR,
		},
		{
			// The reboot was recommended earlier in this journey, but it is no
			// longer the last step, so it must not start another retest.
			name: "report_faulty_host_resumed_with_earlier_reboot",
			open: func(t *testing.T, h *lifecycleHarness) *engine.SummaryReport {
				mustRecommend(t, h, "", testutil.ActionReboot)
				h.setBootID(t, "boot-2")
				return mustRecommend(t, h, testutil.ActionReboot, testutil.ActionRnR)
			},
			wrongAction: testutil.ActionReboot,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newLifecycleHarness(t, nil, shippedRead(t, shippedEMClean), hvWithXID(t, "79"))
			last := tc.open(t, h)
			journey := dirContents(t, h.journeyDir())
			if len(journey) == 0 {
				t.Fatalf("no open journey to resume after the setup runs")
			}
			archived := h.archived(t)
			h.clearPluginCalls(t)

			call := fmt.Sprintf("Orchestrator.Run(resume=%q)", tc.wrongAction)
			got, err := h.run(t.Context(), tc.wrongAction)
			if err != nil {
				t.Fatalf("%s unexpected error: %v", call, err)
			}
			if diff := cmp.Diff(last, got); diff != "" {
				t.Errorf("%s report differs from the last report (-want +got):\n%s", call, diff)
			}
			checkPluginsRan(t, h, call)
			if diff := cmp.Diff(journey, dirContents(t, h.journeyDir())); diff != "" {
				t.Errorf("%s changed the open journey (-before +after):\n%s", call, diff)
			}
			if diff := cmp.Diff(archived, h.archived(t)); diff != "" {
				t.Errorf("%s changed the archive (-before +after):\n%s", call, diff)
			}
		})
	}
}

// TestResumeWarnsWhenBootIDUnchanged resumes a reboot with the boot ID in
// Config.BootIDFile left as it was, and with a new one. A resume without a
// reboot still retests the node, but it must log a warning so the customer can
// tell the reboot never happened. The test checks the level only, since the
// wording is not part of the contract.
func TestResumeWarnsWhenBootIDUnchanged(t *testing.T) {
	tests := []struct {
		name        string
		bootID      string
		wantWarning bool
	}{
		{name: "boot_id_unchanged", bootID: "boot-1", wantWarning: true},
		{name: "boot_id_changed", bootID: "boot-2", wantWarning: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newLifecycleHarness(t, nil, shippedRead(t, shippedEMClean), hvWithXID(t, "79"))
			first := mustRecommend(t, h, "", testutil.ActionReboot)
			h.setBootID(t, tc.bootID)
			h.setResponses(t, shippedRead(t, shippedEMClean), shippedHVResponse(t, shippedHVClean))

			rec := newLogRecorder()
			// Only Config.Logger goes to rec. The test plugin resolver keeps the
			// discard logger from h.config.
			cfg := h.config(testutil.ActionReboot)
			cfg.Logger = slog.New(rec)
			call := fmt.Sprintf("Orchestrator.Run(resume=%q) with boot ID %q", testutil.ActionReboot, tc.bootID)
			o, err := engine.New(cfg)
			if err != nil {
				t.Fatalf("engine.New(resume=%q) unexpected error: %v", testutil.ActionReboot, err)
			}
			report, err := o.Run(t.Context())
			if err != nil {
				t.Fatalf("%s unexpected error: %v", call, err)
			}
			checkReport(t, h, call, report, "", "")
			if report.JourneyID != first.JourneyID {
				t.Errorf("%s JourneyID = %q, want %q", call, report.JourneyID, first.JourneyID)
			}
			var warnings []string
			for _, r := range rec.records() {
				if r.level == slog.LevelWarn {
					warnings = append(warnings, r.message)
				}
			}
			if (len(warnings) > 0) != tc.wantWarning {
				t.Errorf("%s logged warnings %q, want a warning: %t", call, warnings, tc.wantWarning)
			}
		})
	}
}
