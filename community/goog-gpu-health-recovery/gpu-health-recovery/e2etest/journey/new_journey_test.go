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

// Tests of plain runs, without --resume-after-recovery. Each run archives any
// journey left open, starts a new one, and returns a report: a pass, a pass
// with skipped GPU checks, or the first recovery step for a fault.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"community/goog-gpu-health-recovery/gpu-health-recovery/e2etest/internal/testutil"
	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/engine"
	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/plugin/api"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
)

// stagedMeasurement returns the first measurement of checkID in resp, a test
// plugin response that a script plugin prints.
func stagedMeasurement(t *testing.T, resp []byte, checkID string) api.Measurement {
	t.Helper()
	r := parseResponse(t, resp)
	i := slices.IndexFunc(r.Measurements, func(m api.Measurement) bool { return m.CheckID == checkID })
	if i < 0 {
		t.Fatalf("staged test plugin response has no %s measurement", checkID)
	}
	return r.Measurements[i]
}

// verdictCategory returns the category that the verdictMappings of spec give
// verdict.
func verdictCategory(t *testing.T, spec *engine.HealthRecoverySpec, verdict string) string {
	t.Helper()
	i := slices.IndexFunc(spec.VerdictMappings, func(m engine.VerdictMapping) bool { return m.Verdict == verdict })
	if i < 0 {
		t.Fatalf("spec has no verdictMappings entry for %s", verdict)
	}
	return spec.VerdictMappings[i].Category
}

// skippedGPUOutcomes lists, in the form shippedOutcomes returns, the result
// to expect for each staged measurement of a check the spec lists: NO_RESULT
// on a GPU and PASS on the node. It also returns how many of each it listed.
func skippedGPUOutcomes(t *testing.T, spec *engine.HealthRecoverySpec, responses ...[]byte) (want []string, gpu, node int) {
	t.Helper()
	listed := make(map[string]bool)
	for _, test := range spec.TestRegistry {
		for _, c := range test.Checks {
			listed[c.ID] = true
		}
	}
	for _, raw := range responses {
		for _, m := range parseResponse(t, raw).Measurements {
			switch {
			case !listed[m.CheckID]:
				// Detection drops measurements of checks the spec does not list.
			case m.Entity.GPU != nil:
				want = append(want, m.CheckID+" "+m.Entity.GPU.UUID+" "+string(engine.CheckNoResult))
				gpu++
			default:
				want = append(want, m.CheckID+" node "+string(engine.CheckPass))
				node++
			}
		}
	}
	slices.Sort(want)
	return want, gpu, node
}

// TestHealthyNodeArchivesEachRun runs twice on one state directory, as a
// customer checking a healthy node again would. Each run passes in a journey
// of its own and archives it. The log directory stays empty because only
// recovery steps that ask for the journey context write there.
func TestHealthyNodeArchivesEachRun(t *testing.T) {
	h := newLifecycleHarness(t, nil, shippedRead(t, shippedEMClean), shippedHVResponse(t, shippedHVClean))

	var ids []string
	for run := 1; run <= 2; run++ {
		call := fmt.Sprintf("Orchestrator.Run(resume=%q) #%d", "", run)
		h.clearPluginCalls(t)
		report, err := h.run(t.Context(), "")
		if err != nil {
			t.Fatalf("%s unexpected error: %v", call, err)
		}
		checkReport(t, h, call, report, "", "")
		checkPluginsRan(t, h, call, shippedEM, shippedHV)
		checkOpenJourney(t, h, call, false)
		archive := testutil.ReadJourney(t, h.archiveDir(report.JourneyID))
		if archive.JourneyID != report.JourneyID {
			t.Errorf("%s archive/%s holds journey %q, want %q", call, report.JourneyID, archive.JourneyID, report.JourneyID)
		}
		if diff := cmp.Diff([]uint32{1}, attemptsOf(archive)); diff != "" {
			t.Errorf("%s archived detection attempts (-want +got):\n%s", call, diff)
		}
		ids = append(ids, report.JourneyID)
	}
	if ids[0] == ids[1] {
		t.Errorf("Orchestrator.Run(resume=%q) gave JourneyID %q twice, want a new journey per run", "", ids[0])
	}
	if diff := cmp.Diff(slices.Sorted(slices.Values(ids)), h.archived(t)); diff != "" {
		t.Errorf("archived journeys after two healthy runs (-want +got):\n%s", diff)
	}
	if got := testutil.ListDir(t, h.logDir); len(got) != 0 {
		t.Errorf("log directory after two healthy runs holds %q, want it untouched", got)
	}
}

func TestEmergentMaintenancePreemptsGPUFault(t *testing.T) {
	const call = `Orchestrator.Run(resume="")`
	h := newLifecycleHarness(t, nil, shippedRead(t, shippedEMPending), hvWithXID(t, "79"))

	report, err := h.run(t.Context(), "")
	if err != nil {
		t.Fatalf("%s unexpected error: %v", call, err)
	}
	checkReport(t, h, call, report, testutil.ActionEM, cmdEM)
	checkOpenJourney(t, h, call, true)
	// Confirm both faults were attributed on the node, so maintenance won by
	// priority rather than because the GPU fault went unseen.
	j := testutil.ReadJourney(t, h.journeyDir())
	if len(j.Diagnostic.Runs) != 1 {
		t.Fatalf("%s diagnostic_history.json holds %d runs, want 1", call, len(j.Diagnostic.Runs))
	}
	wantVerdicts := []engine.DiagnosisVerdict{{
		Target:   engine.Entity{Node: &engine.NodeRef{}},
		Failures: []string{"emergent_maintenance_pending", "gpu_xid_79"},
	}}
	if diff := cmp.Diff(wantVerdicts, j.Diagnostic.Runs[0].Result.Verdicts); diff != "" {
		t.Errorf("%s diagnostic verdicts (-want +got):\n%s", call, diff)
	}
	// Maintenance outranks every GPU step, so neither GPU recovery plugin
	// (linux-os-reboot-plugin or gce-report-faulty-plugin) runs.
	// gce-emergent-maintenance-plugin ran its check and then printed the
	// maintenance command.
	checkPluginsRan(t, h, call, shippedEM, shippedHV)
}

// TestFatalFaultEscalatesImmediately covers XID 142, whose ladder in the
// shipped spec has report-faulty-host as its only step. The first run
// escalates without suggesting a reboot first, and hands
// gce-report-faulty-plugin the journey context it needs to report the host.
func TestFatalFaultEscalatesImmediately(t *testing.T) {
	const check = "gpu_xid_142"
	const call = `Orchestrator.Run(resume="")`
	hvResp := hvWithXID(t, "142")
	h := newLifecycleHarness(t, nil, shippedRead(t, shippedEMClean), hvResp)

	report, err := h.run(t.Context(), "")
	if err != nil {
		t.Fatalf("%s unexpected error: %v", call, err)
	}
	checkReport(t, h, call, report, testutil.ActionRnR, cmdRnR)
	checkPluginsRan(t, h, call, shippedEM, shippedHV, pluginRnR)

	req := readRecoveryRequest(t, h.pluginDir, pluginRnR)
	wantContext := api.RecoveryContext{
		Action:  testutil.ActionRnR,
		Node:    api.NodeIdentity{InstanceName: testNodeName, Zone: testZone, BootID: "boot-1"},
		Targets: []api.TargetEntity{{Kind: api.TargetNode}},
	}
	if diff := cmp.Diff(wantContext, req.Context); diff != "" {
		t.Errorf("%s request Context (-want +got):\n%s", pluginRnR, diff)
	}
	if req.Journey == nil {
		t.Fatalf("%s request Journey = nil, want the journey context report-faulty-host asks for", pluginRnR)
	}
	// Failures copy the failing check as the tool reported it, and Diagnosis
	// adds the category the spec gives its verdict. No step came before this
	// one, so ActionsTaken is empty.
	failed := stagedMeasurement(t, hvResp, check)
	logDir := filepath.Join(h.logDir, "journey_logs", report.JourneyID)
	wantJourney := &api.JourneyContext{
		JourneyID: report.JourneyID,
		Attempt:   1,
		Failures: []api.FailedCheck{{
			CheckID:  check,
			Entity:   failed.Entity,
			Values:   failed.Values,
			Messages: failed.Messages,
		}},
		Diagnosis: []api.DiagnosedEntity{{
			Entity:   failed.Entity,
			Verdicts: []api.Verdict{{ID: check, Category: verdictCategory(t, h.spec, check)}},
		}},
		JourneyLogDir: logDir,
	}
	if diff := cmp.Diff(wantJourney, req.Journey, cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("%s request Journey (-want +got):\n%s", pluginRnR, diff)
	}

	// Execute writes the histories it was given, which already hold this
	// attempt before the state directory does.
	journeyLog := readJourneyLog(t, logDir)
	if journeyLog.Detection.JourneyID != report.JourneyID {
		t.Errorf("history_journey.json detection journey_id = %q, want %q", journeyLog.Detection.JourneyID, report.JourneyID)
	}
	if got := len(journeyLog.Detection.Runs); got != 1 {
		t.Errorf("history_journey.json holds %d detection runs, want 1", got)
	}

	// The escalation keeps the journey open at attempt 1.
	checkOpenJourney(t, h, call, true)
	if diff := cmp.Diff([]uint32{1}, attemptsOf(testutil.ReadJourney(t, h.journeyDir()))); diff != "" {
		t.Errorf("%s open journey detection attempts (-want +got):\n%s", call, diff)
	}
}

// TestEscalationCreatesMissingLogDir escalates XID 142, as
// TestFatalFaultEscalatesImmediately does, on a host where neither --log-dir
// nor its parent exists yet. report-faulty-host asks for the journey context,
// so the run creates the log directory, any missing parents, journey_logs/,
// and <journey_id>/ with mode 0700 (the --log-dir flag in ../../../README.md)
// and writes history_journey.json there.
func TestEscalationCreatesMissingLogDir(t *testing.T) {
	const call = `Orchestrator.Run(resume="") with no log directory`
	h := newLifecycleHarness(t, nil, shippedRead(t, shippedEMClean), hvWithXID(t, "142"))
	// The harness makes its log directory, so point the run at one that
	// doesn't exist, under a parent that doesn't exist either.
	parent := filepath.Join(t.TempDir(), "missing-parent")
	h.logDir = filepath.Join(parent, "log")

	report, err := h.run(t.Context(), "")
	if err != nil {
		t.Fatalf("%s unexpected error: %v", call, err)
	}
	checkReport(t, h, call, report, testutil.ActionRnR, cmdRnR)
	checkPluginsRan(t, h, call, shippedEM, shippedHV, pluginRnR)

	journeyLogs := filepath.Join(h.logDir, "journey_logs")
	logDir := filepath.Join(journeyLogs, report.JourneyID)
	for _, dir := range []string{parent, h.logDir, journeyLogs, logDir} {
		checkDirMode(t, call, dir, 0o700)
	}
	// The log directory holds the one journey's log and nothing else.
	if diff := cmp.Diff([]string{"journey_logs"}, testutil.ListDir(t, h.logDir)); diff != "" {
		t.Errorf("after %s, log directory entries (-want +got):\n%s", call, diff)
	}
	if diff := cmp.Diff([]string{report.JourneyID}, testutil.ListDir(t, journeyLogs)); diff != "" {
		t.Errorf("after %s, journey_logs entries (-want +got):\n%s", call, diff)
	}

	// gce-report-faulty-plugin is told where the journey log is, and the log
	// holds this run's detection.
	req := readRecoveryRequest(t, h.pluginDir, pluginRnR)
	if req.Journey == nil {
		t.Fatalf("%s request Journey = nil, want the journey context report-faulty-host asks for", pluginRnR)
	}
	if req.Journey.JourneyLogDir != logDir {
		t.Errorf("%s request Journey.JourneyLogDir = %q, want %q", pluginRnR, req.Journey.JourneyLogDir, logDir)
	}
	journeyLog := readJourneyLog(t, logDir)
	if journeyLog.Detection.JourneyID != report.JourneyID {
		t.Errorf("history_journey.json detection journey_id = %q, want %q", journeyLog.Detection.JourneyID, report.JourneyID)
	}
	if got := len(journeyLog.Detection.Runs); got != 1 {
		t.Errorf("history_journey.json holds %d detection runs, want 1", got)
	}

	// The escalation keeps the journey open at attempt 1.
	checkOpenJourney(t, h, call, true)
	if diff := cmp.Diff([]uint32{1}, attemptsOf(testutil.ReadJourney(t, h.journeyDir()))); diff != "" {
		t.Errorf("%s open journey detection attempts (-want +got):\n%s", call, diff)
	}
}

// readJourneyLog returns the journey log in dir, a
// <log-dir>/journey_logs/<journey_id> directory.
func readJourneyLog(t *testing.T, dir string) engine.JourneyLog {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "history_journey.json"))
	if err != nil {
		t.Fatalf("read history_journey.json: %v", err)
	}
	var journeyLog engine.JourneyLog
	if err := json.Unmarshal(raw, &journeyLog); err != nil {
		t.Fatalf("unmarshal history_journey.json: %v\nraw: %s", err, raw)
	}
	return journeyLog
}

// checkDirMode checks that dir is a directory with permission bits want
// after call.
func checkDirMode(t *testing.T, call, dir string, want os.FileMode) {
	t.Helper()
	info, err := os.Lstat(dir)
	if err != nil {
		t.Errorf("after %s, os.Lstat(%s) unexpected error: %v", call, dir, err)
		return
	}
	if !info.IsDir() || info.Mode().Perm() != want {
		t.Errorf("after %s, %s has mode %v, want a directory with permissions %04o", call, dir, info.Mode(), want)
	}
}

// TestGPUFaultsMergeIntoOneNodeAction fails gpu_power_limit, a check the tool
// reports per GPU, on one GPU and then on two. Diagnosis keeps a verdict per
// GPU, but Recovery picks one step for the whole node, so the customer gets a
// single reboot rather than one per GPU.
func TestGPUFaultsMergeIntoOneNodeAction(t *testing.T) {
	const check = "gpu_power_limit"
	// The gb200 limit on a gb300 node fails both criteria of the check.
	fault := map[string]any{"power_limit_w": 1200, "enforced_power_limit_w": 1200}
	tests := []struct {
		name string
		gpus int
	}{
		{name: "one_gpu", gpus: 1},
		{name: "two_gpus", gpus: 2},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newLifecycleHarness(t, nil, shippedRead(t, shippedEMClean), hvWithFault(t, check, tc.gpus, fault))
			call := fmt.Sprintf("Orchestrator.Run(resume=%q) with %s failing on %d GPU(s)", "", check, tc.gpus)

			report, err := h.run(t.Context(), "")
			if err != nil {
				t.Fatalf("%s unexpected error: %v", call, err)
			}
			checkReport(t, h, call, report, testutil.ActionReboot, cmdReboot)
			checkPluginsRan(t, h, call, shippedEM, shippedHV, pluginReboot)

			// hvWithFault fails the first GPUs that report the check, and
			// Diagnosis lists GPUs in the order they first failed.
			var wantVerdicts []engine.DiagnosisVerdict
			for _, m := range hvClean(t).Measurements {
				if m.CheckID != check || len(wantVerdicts) == tc.gpus {
					continue
				}
				if m.Entity.GPU == nil {
					t.Fatalf("clean HV golden reports %s on the node, want it on GPUs only", check)
				}
				wantVerdicts = append(wantVerdicts, engine.DiagnosisVerdict{
					Target:   engine.Entity{GPU: &engine.GPURef{UUID: m.Entity.GPU.UUID}},
					Failures: []string{check},
				})
			}
			j := testutil.ReadJourney(t, h.journeyDir())
			if len(j.Diagnostic.Runs) != 1 {
				t.Fatalf("%s diagnostic_history.json holds %d runs, want 1", call, len(j.Diagnostic.Runs))
			}
			if diff := cmp.Diff(wantVerdicts, j.Diagnostic.Runs[0].Result.Verdicts); diff != "" {
				t.Errorf("%s diagnostic verdicts (-want +got):\n%s", call, diff)
			}

			// Recovery records one step aimed at the node, however many GPUs
			// failed, and the plugin gets the node as its only target.
			wantRuns := []engine.RecoveryRun{{
				Attempt: 1,
				BootID:  "boot-1",
				Result: engine.RecoveryResult{
					Outcome:    engine.ResumeAfterAction,
					ActionType: testutil.ActionReboot,
					Targets:    []engine.Entity{{Node: &engine.NodeRef{}}},
					Command:    cmdReboot,
				},
			}}
			if diff := cmp.Diff(wantRuns, j.Recovery.Runs, cmpopts.IgnoreFields(engine.RecoveryRun{}, "Timestamp")); diff != "" {
				t.Errorf("%s recovery runs (-want +got):\n%s", call, diff)
			}
			req := readRecoveryRequest(t, h.pluginDir, pluginReboot)
			if diff := cmp.Diff([]api.TargetEntity{{Kind: api.TargetNode}}, req.Context.Targets); diff != "" {
				t.Errorf("%s request Context.Targets (-want +got):\n%s", pluginReboot, diff)
			}
		})
	}
}

type perGPUXIDCase struct {
	name           string
	faults         []gpuXIDFault
	wantAction     string
	wantCommand    string
	wantPlugin     string
	terminal       bool
	wantVerdicts   []engine.DiagnosisVerdict
	wantChecksText string
}

// checkPerGPUXIDJourneyContext verifies that a recovery plugin whose action
// requires journey context receives each failing XID check and verdict with
// its GPU entity.
func checkPerGPUXIDJourneyContext(t *testing.T, h *lifecycleHarness, call string, req *api.RecoveryPluginRequest, wantVerdicts []engine.DiagnosisVerdict) {
	t.Helper()
	if req.Journey == nil {
		t.Fatalf("%s request Journey = nil, want journey context for %s", call, pluginRnR)
	}
	var wantDiagnosis []api.DiagnosedEntity
	var wantFailedChecks []string
	for _, v := range wantVerdicts {
		de := api.DiagnosedEntity{Entity: api.Entity{GPU: &api.GPURef{UUID: v.Target.GPU.UUID}}}
		for _, id := range v.Failures {
			de.Verdicts = append(de.Verdicts, api.Verdict{ID: id, Category: verdictCategory(t, h.spec, id)})
			wantFailedChecks = append(wantFailedChecks, id+" "+v.Target.GPU.UUID)
		}
		wantDiagnosis = append(wantDiagnosis, de)
	}
	if diff := cmp.Diff(wantDiagnosis, req.Journey.Diagnosis); diff != "" {
		t.Errorf("%s request Journey.Diagnosis (-want +got):\n%s", call, diff)
	}
	var gotFailedChecks []string
	for _, fc := range req.Journey.Failures {
		gotFailedChecks = append(gotFailedChecks, fc.CheckID+" "+entityName(fc.Entity))
	}
	if diff := cmp.Diff(wantFailedChecks, gotFailedChecks); diff != "" {
		t.Errorf("%s request Journey.Failures entities (-want +got):\n%s", call, diff)
	}
}

// checkPerGPUXIDCase runs one per-GPU XID scenario and checks the full report,
// the GPU verdicts, the customer_message text, the persisted diagnostic run,
// and the recovery plugin request.
func checkPerGPUXIDCase(t *testing.T, tc perGPUXIDCase) {
	t.Helper()
	hvResp := hvWithGPUXIDs(t, tc.faults...)
	if err := shippedValidateJSON(t, testutil.CompileSchema(t, shippedResponseSchema), hvResp); err != nil {
		t.Fatalf("staged per-GPU XID response fails %s: %v", shippedResponseSchema, err)
	}
	h := newLifecycleHarness(t, nil, shippedRead(t, shippedEMClean), hvResp)
	call := fmt.Sprintf("Orchestrator.Run(resume=%q) (%s)", "", tc.name)

	report, err := h.run(t.Context(), "")
	if err != nil {
		t.Fatalf("%s unexpected error: %v", call, err)
	}
	checkReport(t, h, call, report, tc.wantAction, tc.wantCommand)
	checkPluginsRan(t, h, call, shippedEM, shippedHV, tc.wantPlugin)
	checkOpenJourney(t, h, call, true)
	if report.LatestDiagnosticResult == nil || report.RecoveryGuide == nil {
		t.Fatalf("%s report missing diagnostic result or recovery guide: %+v", call, report)
	}

	if diff := cmp.Diff(tc.wantVerdicts, report.LatestDiagnosticResult.Verdicts); diff != "" {
		t.Errorf("%s report verdicts (-want +got):\n%s", call, diff)
	}
	wantMessage := strings.NewReplacer("<checks and targets>", tc.wantChecksText, "<action_id>", tc.wantAction).Replace(resumeMessage)
	if tc.terminal {
		wantMessage = strings.ReplaceAll(testutil.TerminalMessage, "<checks and targets>", tc.wantChecksText)
	}
	if diff := cmp.Diff(wantMessage, report.RecoveryGuide.CustomerMessage); diff != "" {
		t.Errorf("%s customer_message (-want +got):\n%s", call, diff)
	}

	j := testutil.ReadJourney(t, h.journeyDir())
	if len(j.Diagnostic.Runs) != 1 {
		t.Fatalf("%s diagnostic_history.json holds %d runs, want 1", call, len(j.Diagnostic.Runs))
	}
	if diff := cmp.Diff(tc.wantVerdicts, j.Diagnostic.Runs[0].Result.Verdicts); diff != "" {
		t.Errorf("%s persisted diagnostic verdicts (-want +got):\n%s", call, diff)
	}

	req := readRecoveryRequest(t, h.pluginDir, tc.wantPlugin)
	if diff := cmp.Diff([]api.TargetEntity{{Kind: api.TargetNode}}, req.Context.Targets); diff != "" {
		t.Errorf("%s request Context.Targets (-want +got):\n%s", tc.wantPlugin, diff)
	}
	if tc.wantPlugin == pluginRnR {
		checkPerGPUXIDJourneyContext(t, h, call, req, tc.wantVerdicts)
	}
}

// TestPerGPUXIDReportsVerdictsAndMessage covers XIDs reported on the GPU that
// logged them (as dsx-hv-plugin emits at health-validation v0.4.0): one GPU,
// two GPUs with the same XID, two XIDs (one xid_counts and one
// fatal_xid_counts) on one GPU, and two GPUs where a fatal XID (gpu_xid_142)
// preempts a rebootable XID (gpu_xid_79) by action priority
// (spec/config/health_recovery_spec.yaml, verdictMappings and
// recoveryActionRegistry). Diagnosis must keep per-GPU verdicts with no node
// verdict, Recovery must pick one NODE action, and customer_message must name
// each GPU UUID as in spec/schema/examples/summary_report_recovery.json.
func TestPerGPUXIDReportsVerdictsAndMessage(t *testing.T) {
	gpus := hvGPUs(t)
	if len(gpus) < 2 {
		t.Fatalf("clean HV golden reports %d GPUs, want at least 2", len(gpus))
	}
	gpu1, gpu2 := gpus[0], gpus[1]

	tests := []perGPUXIDCase{
		{
			name:        "one_gpu",
			faults:      []gpuXIDFault{{xid: "79", gpus: []string{gpu1}}},
			wantAction:  testutil.ActionReboot,
			wantCommand: cmdReboot,
			wantPlugin:  pluginReboot,
			wantVerdicts: []engine.DiagnosisVerdict{{
				Target:   engine.Entity{GPU: &engine.GPURef{UUID: gpu1}},
				Failures: []string{"gpu_xid_79"},
			}},
			wantChecksText: "gpu_xid_79 on GPU (" + gpu1 + ")",
		},
		{
			name:        "two_gpus_same_xid",
			faults:      []gpuXIDFault{{xid: "79", gpus: []string{gpu1, gpu2}}},
			wantAction:  testutil.ActionReboot,
			wantCommand: cmdReboot,
			wantPlugin:  pluginReboot,
			wantVerdicts: []engine.DiagnosisVerdict{
				{Target: engine.Entity{GPU: &engine.GPURef{UUID: gpu1}}, Failures: []string{"gpu_xid_79"}},
				{Target: engine.Entity{GPU: &engine.GPURef{UUID: gpu2}}, Failures: []string{"gpu_xid_79"}},
			},
			wantChecksText: "gpu_xid_79 on GPU (" + gpu1 + "); gpu_xid_79 on GPU (" + gpu2 + ")",
		},
		{
			// Exercises both xid_counts (79) and fatal_xid_counts (144) on one
			// GPU; Diagnosis sorts the verdict's failures alphabetically.
			name: "one_gpu_two_xids",
			faults: []gpuXIDFault{
				{xid: "79", gpus: []string{gpu1}},
				{xid: "144", gpus: []string{gpu1}},
			},
			wantAction:  testutil.ActionReboot,
			wantCommand: cmdReboot,
			wantPlugin:  pluginReboot,
			wantVerdicts: []engine.DiagnosisVerdict{{
				Target:   engine.Entity{GPU: &engine.GPURef{UUID: gpu1}},
				Failures: []string{"gpu_xid_144", "gpu_xid_79"},
			}},
			wantChecksText: "gpu_xid_144 and gpu_xid_79 on GPU (" + gpu1 + ")",
		},
		{
			// In the clean golden, gpu_xid_142 appears before gpu_xid_79, so
			// Diagnosis lists gpu1 before gpu2. gpu_xid_142 starts at
			// report-faulty-host (priority 2), which outranks reboot-os
			// (priority 3).
			name: "two_gpus_different_xids_escalates",
			faults: []gpuXIDFault{
				{xid: "142", gpus: []string{gpu1}},
				{xid: "79", gpus: []string{gpu2}},
			},
			wantAction:  testutil.ActionRnR,
			wantCommand: cmdRnR,
			wantPlugin:  pluginRnR,
			terminal:    true,
			wantVerdicts: []engine.DiagnosisVerdict{
				{Target: engine.Entity{GPU: &engine.GPURef{UUID: gpu1}}, Failures: []string{"gpu_xid_142"}},
				{Target: engine.Entity{GPU: &engine.GPURef{UUID: gpu2}}, Failures: []string{"gpu_xid_79"}},
			},
			wantChecksText: "gpu_xid_142 on GPU (" + gpu1 + "); gpu_xid_79 on GPU (" + gpu2 + ")",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			checkPerGPUXIDCase(t, tc)
		})
	}
}

// TestFreshRunArchivesOpenJourney runs without --resume-after-recovery while a
// reboot journey is open, as a customer starting over would. The run archives
// the open journey as it found it and starts a new one at attempt 1 with every
// suite, whether the node is healthy by then or still faulty.
func TestFreshRunArchivesOpenJourney(t *testing.T) {
	tests := []struct {
		name   string
		hvResp func(*testing.T) []byte
		// wantAction and wantCommand are what the new journey recommends,
		// empty for a pass.
		wantAction  string
		wantCommand string
	}{
		{
			name:   "node_healthy",
			hvResp: func(t *testing.T) []byte { return shippedHVResponse(t, shippedHVClean) },
		},
		{
			// The new journey has taken no step yet, so its ladder starts over
			// at the reboot instead of escalating.
			name:        "fault_persists",
			hvResp:      func(t *testing.T) []byte { return hvWithXID(t, "79") },
			wantAction:  testutil.ActionReboot,
			wantCommand: cmdReboot,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newLifecycleHarness(t, nil, shippedRead(t, shippedEMClean), hvWithXID(t, "79"))
			old := mustRecommend(t, h, "", testutil.ActionReboot)
			found := dirContents(t, h.journeyDir())
			if len(found) == 0 {
				t.Fatalf("no open journey after the run that recommended %s", testutil.ActionReboot)
			}
			h.setResponses(t, shippedRead(t, shippedEMClean), tc.hvResp(t))

			const call = `Orchestrator.Run(resume="") on an open journey`
			report, err := h.run(t.Context(), "")
			if err != nil {
				t.Fatalf("%s unexpected error: %v", call, err)
			}
			checkReport(t, h, call, report, tc.wantAction, tc.wantCommand)
			if report.JourneyID == old.JourneyID {
				t.Errorf("%s JourneyID = %q, want a new journey", call, report.JourneyID)
			}
			if diff := cmp.Diff(found, dirContents(t, h.archiveDir(old.JourneyID))); diff != "" {
				t.Errorf("%s archive/%s differs from the journey it replaced (-want +got):\n%s", call, old.JourneyID, diff)
			}

			// A pass closes the new journey as well. A new recommendation
			// keeps it open.
			newDir, wantArchived := h.journeyDir(), []string{old.JourneyID}
			if tc.wantAction == "" {
				newDir, wantArchived = h.archiveDir(report.JourneyID), append(wantArchived, report.JourneyID)
			}
			checkOpenJourney(t, h, call, tc.wantAction != "")
			if diff := cmp.Diff(slices.Sorted(slices.Values(wantArchived)), h.archived(t)); diff != "" {
				t.Errorf("%s archived journeys (-want +got):\n%s", call, diff)
			}
			newJourney := testutil.ReadJourney(t, newDir)
			if newJourney.JourneyID != report.JourneyID {
				t.Errorf("%s new journey files hold journey %q, want %q", call, newJourney.JourneyID, report.JourneyID)
			}
			if len(newJourney.Detection.Runs) != 1 {
				t.Fatalf("%s new journey holds %d detection runs, want 1", call, len(newJourney.Detection.Runs))
			}
			// A plain run starts at attempt 1 and runs every suite in the spec.
			var allSuites []string
			for _, s := range h.spec.TestSuites {
				allSuites = append(allSuites, s.ID)
			}
			run := newJourney.Detection.Runs[0]
			if run.Attempt != 1 {
				t.Errorf("%s new journey detection attempt = %d, want 1", call, run.Attempt)
			}
			if diff := cmp.Diff(allSuites, run.SuiteIDs); diff != "" {
				t.Errorf("%s new journey detection suites (-want +got):\n%s", call, diff)
			}
		})
	}
}

// checkNoResultChecksHaveReasons checks that every NO_RESULT check in tests
// records a non-empty error explaining why it produced no result.
func checkNoResultChecksHaveReasons(t *testing.T, call string, tests []engine.TestResult) {
	t.Helper()
	var noReason []string
	for _, test := range tests {
		for _, c := range test.Checks {
			if c.Result == engine.CheckNoResult && c.Error == "" {
				noReason = append(noReason, c.CheckID)
			}
		}
	}
	if len(noReason) != 0 {
		t.Errorf("%s archived NO_RESULT checks %q have no error, want each to give its reason", call, noReason)
	}
}

// TestSkippedGPUChecksStillPass has dsx-hv-plugin return an error on every
// per-GPU check while its node checks and gce-emergent-maintenance-plugin pass. A check with no
// result is not a failure, so the node passes, the report lists each GPU check
// in not_run_checks, and the archived detection history records each GPU
// check as NO_RESULT.
func TestSkippedGPUChecksStillPass(t *testing.T) {
	const call = `Orchestrator.Run(resume="")`
	emResp := shippedRead(t, shippedEMClean)
	hvResp := hvWithErrors(t, hvGPUChecks(t)...)
	h := newLifecycleHarness(t, nil, emResp, hvResp)

	report, err := h.run(t.Context(), "")
	if err != nil {
		t.Fatalf("%s unexpected error: %v", call, err)
	}
	// checkReport compares the whole report, not_run_checks included.
	checkReport(t, h, call, report, "", "")
	checkPluginsRan(t, h, call, shippedEM, shippedHV)
	checkOpenJourney(t, h, call, false)
	if diff := cmp.Diff([]string{report.JourneyID}, h.archived(t)); diff != "" {
		t.Errorf("%s archived journeys (-want +got):\n%s", call, diff)
	}

	archive := testutil.ReadJourney(t, h.archiveDir(report.JourneyID))
	if len(archive.Detection.Runs) != 1 {
		t.Fatalf("%s archived detection_history.json holds %d runs, want 1", call, len(archive.Detection.Runs))
	}
	result := archive.Detection.Runs[0].Result
	if result.Status != engine.Healthy {
		t.Errorf("%s archived detection status = %q, want %q", call, result.Status, engine.Healthy)
	}
	// Every listed check gets one result per entity that reported it, so the
	// expected results come from the staged responses, not fixed counts.
	want, gpu, node := skippedGPUOutcomes(t, h.spec, emResp, hvResp)
	if gpu == 0 || node == 0 {
		t.Fatalf("staged responses give %d GPU and %d node results, want some of each", gpu, node)
	}
	got, _ := shippedOutcomes(&result)
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("%s archived check results (-want +got):\n%s", call, diff)
	}
	checkNoResultChecksHaveReasons(t, call, result.Tests)
	// Nothing failed, so Diagnosis and Recovery never ran.
	if n := len(archive.Diagnostic.Runs) + len(archive.Recovery.Runs); n != 0 {
		t.Errorf("%s archived journey holds %d diagnostic and recovery runs, want 0", call, n)
	}
}
