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

// Package journey_test runs hermetic end-to-end journey tests of
// gpu-health-recovery: they run the engine on the shipped
// health_recovery_spec.yaml with script plugins.
package journey_test

// The harness the journey tests share. Each test gets its own state, log, and
// plugin directories and a fake boot ID file. Every plugin is a /bin/sh script
// that saves its stdin next to itself and prints a canned response, so a test
// can swap responses between runs and see which plugins a run started.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"community/goog-gpu-health-recovery/gpu-health-recovery/e2etest/internal/testutil"
	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/engine"
	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/plugin/api"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
)

const (
	testNodeName = "test-gb300-node"
	testZone     = "us-central1-a"
	testPlatform = "gb300"

	pluginReboot = "linux-os-reboot-plugin"
	pluginRnR    = "gce-report-faulty-plugin"

	cmdEM     = "gcloud compute instances perform-maintenance " + testNodeName
	cmdReboot = "sudo reboot"
	cmdRnR    = "gcloud compute instances report-host-as-faulty " + testNodeName

	// hvPluginErrorReason and hvPluginErrorRawOutput are the reason and the
	// raw output hvPluginErrorScript gives.
	hvPluginErrorReason    = "health-validation not found"
	hvPluginErrorRawOutput = "health-validation: command not found"

	// emLifecycleScript dispatches detection ("check") and recovery ("execute")
	// calls from the shared gce-emergent-maintenance-plugin binary.
	emLifecycleScript = `#!/bin/sh
cat > "$0.stdin"
if [ "$1" = "execute" ]; then
  cat "$0.recovery"
else
  cat "$0.response"
fi
`
	recoveryScript = `#!/bin/sh
cat > "$0.stdin"
cat "$0.recovery"
`
	// hvPluginErrorScript prints a response envelope with an error body and
	// exits 1, as dsx-hv-plugin does when it can't run its test
	// (spec/schema/test_plugin_response.v1.schema.json).
	hvPluginErrorScript = `#!/bin/sh
cat > "$0.stdin"
printf '%s\n' '{"schema_version":"v1","error":{"reason":"` + hvPluginErrorReason + `","raw_output":"` + hvPluginErrorRawOutput + `"}}'
exit 1
`

	// recoveryRequestSchema is the schema of the envelope the Recovery engine
	// writes to a recovery plugin's stdin.
	recoveryRequestSchema = "spec/schema/recovery_plugin_request.v1.schema.json"

	// resumeMessage is the customer_message template for a
	// RESUME_AFTER_ACTION guide, with its placeholders.
	resumeMessage = "Detected <checks and targets>. Follow these steps: " +
		"(1) Drain the node and stop running GPU workloads. " +
		"(2) Run the command listed in 'recovery_command' field. " +
		"(3) After the command completes and the instance is back up, " +
		"run 'sudo gpu-health-recovery run' again with the same flags as this run, " +
		"adding or updating --resume-after-recovery=<action_id>, to re-validate GPU health."

	// noMeasurementReason stands in for the reason Detection gives a listed
	// check that no measurement reported. No doc words that reason, and
	// reports compare check errors only by whether they are set.
	noMeasurementReason = "no measurement"
)

// stagedCommands are the commands the harness's recovery plugins print, by
// plugin name. Any other recovery plugin prints "echo <plugin>".
var stagedCommands = map[string]string{
	shippedEM:    cmdEM,
	pluginReboot: cmdReboot,
	pluginRnR:    cmdRnR,
}

// stagedCommand is the command the harness's recovery plugin name prints.
func stagedCommand(name string) string {
	if cmd, ok := stagedCommands[name]; ok {
		return cmd
	}
	return "echo " + name
}

// lifecycleHarness builds an Orchestrator with engine.New, as the CLI does,
// on directories that belong to one test.
type lifecycleHarness struct {
	// spec is Config.Spec. When it's nil, New loads specPath instead.
	spec       *engine.HealthRecoverySpec
	specPath   string
	stateDir   string
	logDir     string
	pluginDir  string
	bootIDFile string
}

// newLifecycleHarness stages emResp and hvResp as the responses of the two
// test plugins, and for every action in spec a recovery plugin that prints
// the action's command. A nil spec means the shipped spec. The boot ID starts
// as boot-1.
func newLifecycleHarness(t *testing.T, spec *engine.HealthRecoverySpec, emResp, hvResp []byte) *lifecycleHarness {
	t.Helper()
	if spec == nil {
		spec = shippedLoadSpec(t)
	}
	h := &lifecycleHarness{
		spec:       spec,
		stateDir:   t.TempDir(),
		logDir:     t.TempDir(),
		pluginDir:  t.TempDir(),
		bootIDFile: filepath.Join(t.TempDir(), "boot_id"),
	}
	h.setBootID(t, "boot-1")
	shippedWritePlugin(t, h.pluginDir, shippedEM, emLifecycleScript, emResp)
	shippedWritePlugin(t, h.pluginDir, shippedHV, shippedReplayScript, hvResp)

	for _, a := range spec.RecoveryActionRegistry {
		payload, err := json.Marshal(api.ResponseEnvelope{
			SchemaVersion: api.RecoveryPluginSchemaVersion,
			Response:      &api.RecoveryPluginResponse{Command: stagedCommand(a.Plugin)},
		})
		if err != nil {
			t.Fatalf("marshal recovery response for %q: %v", a.Plugin, err)
		}
		if err := os.WriteFile(filepath.Join(h.pluginDir, a.Plugin+".recovery"), payload, 0o600); err != nil {
			t.Fatalf("write recovery response for %q: %v", a.Plugin, err)
		}
		if a.Plugin != shippedEM {
			shippedWritePlugin(t, h.pluginDir, a.Plugin, recoveryScript, nil)
		}
	}
	return h
}

func (h *lifecycleHarness) setResponses(t *testing.T, emResp, hvResp []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(h.pluginDir, shippedEM+".response"), emResp, 0o600); err != nil {
		t.Fatalf("write %s response: %v", shippedEM, err)
	}
	if err := os.WriteFile(filepath.Join(h.pluginDir, shippedHV+".response"), hvResp, 0o600); err != nil {
		t.Fatalf("write %s response: %v", shippedHV, err)
	}
}

func (h *lifecycleHarness) setBootID(t *testing.T, id string) {
	t.Helper()
	if err := os.WriteFile(h.bootIDFile, []byte(id+"\n"), 0o600); err != nil {
		t.Fatalf("write boot ID %q: %v", id, err)
	}
}

// config returns the Config the CLI builds for a run with
// --resume-after-recovery=resumeAction. It drops the engine's logs. A test
// that reads them uses configLogged or runLogged.
func (h *lifecycleHarness) config(resumeAction string) engine.Config {
	return h.configLogged(resumeAction, slog.NewTextHandler(io.Discard, nil))
}

// configLogged is config with the engine and the test plugin resolver
// logging to handler.
func (h *lifecycleHarness) configLogged(resumeAction string, handler slog.Handler) engine.Config {
	logger := slog.New(handler)
	return engine.Config{
		StateDir:            h.stateDir,
		LogDir:              h.logDir,
		BootIDFile:          h.bootIDFile,
		Platform:            testPlatform,
		Spec:                h.spec,
		SpecPath:            h.specPath,
		Logger:              logger,
		TestPlugins:         engine.NewTestPluginDirResolver(h.pluginDir, logger),
		PluginDir:           h.pluginDir,
		ResumeAfterRecovery: resumeAction,
		Node:                api.NodeIdentity{InstanceName: testNodeName, Zone: testZone},
	}
}

// run builds an Orchestrator from h.config and runs it once.
func (h *lifecycleHarness) run(ctx context.Context, resumeAction string) (*engine.SummaryReport, error) {
	return h.runLogged(ctx, resumeAction, slog.NewTextHandler(io.Discard, nil))
}

// runLogged is run with the engine's logs sent to handler.
func (h *lifecycleHarness) runLogged(ctx context.Context, resumeAction string, handler slog.Handler) (*engine.SummaryReport, error) {
	o, err := engine.New(h.configLogged(resumeAction, handler))
	if err != nil {
		return nil, err
	}
	return o.Run(ctx)
}

// runSpec is the spec the engine runs: Config.Spec, or the file at
// Config.SpecPath when Spec is nil.
func (h *lifecycleHarness) runSpec(t *testing.T) *engine.HealthRecoverySpec {
	t.Helper()
	if h.spec != nil {
		return h.spec
	}
	raw, err := os.ReadFile(h.specPath)
	if err != nil {
		t.Fatalf("read %s: %v", h.specPath, err)
	}
	spec, err := engine.ParseSpec(raw)
	if err != nil {
		t.Fatalf("engine.ParseSpec(%s) unexpected error: %v", h.specPath, err)
	}
	return spec
}

// actionCommand is the command the harness's recovery plugin for action
// prints.
func (h *lifecycleHarness) actionCommand(t *testing.T, action string) string {
	t.Helper()
	spec := h.runSpec(t)
	i := slices.IndexFunc(spec.RecoveryActionRegistry, func(a engine.RecoveryActionSpec) bool { return a.ID == action })
	if i < 0 {
		t.Fatalf("spec has no recovery action %s", action)
	}
	return stagedCommand(spec.RecoveryActionRegistry[i].Plugin)
}

// stagedResponse is the response the script plugin name prints for a test.
func (h *lifecycleHarness) stagedResponse(t *testing.T, name string) api.TestPluginResponse {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(h.pluginDir, name+".response"))
	if err != nil {
		t.Fatalf("read the response staged for %s: %v", name, err)
	}
	return parseResponse(t, raw)
}

// clearPluginCalls removes what the script plugins recorded, so the calls of a
// later run can be told apart.
func (h *lifecycleHarness) clearPluginCalls(t *testing.T) {
	t.Helper()
	for _, pattern := range []string{"*.stdin", "*.args"} {
		recorded, err := filepath.Glob(filepath.Join(h.pluginDir, pattern))
		if err != nil {
			t.Fatalf("filepath.Glob(%q) unexpected error: %v", pattern, err)
		}
		for _, f := range recorded {
			if err := os.Remove(f); err != nil {
				t.Fatalf("remove %s: %v", f, err)
			}
		}
	}
}

// pluginsRan lists, sorted, the script plugins started since the harness was
// built or since the last clearPluginCalls. gce-emergent-maintenance-plugin is
// listed once, whether it ran its check, its execute, or both.
func (h *lifecycleHarness) pluginsRan(t *testing.T) []string {
	t.Helper()
	recorded, err := filepath.Glob(filepath.Join(h.pluginDir, "*.stdin"))
	if err != nil {
		t.Fatalf("filepath.Glob(*.stdin) unexpected error: %v", err)
	}
	var names []string
	for _, f := range recorded {
		names = append(names, strings.TrimSuffix(filepath.Base(f), ".stdin"))
	}
	slices.Sort(names)
	return names
}

// journeyDir is where the open journey's history files are.
func (h *lifecycleHarness) journeyDir() string {
	return filepath.Join(h.stateDir, "journey")
}

// archiveDir is where a closed or replaced journey's history files are.
func (h *lifecycleHarness) archiveDir(journeyID string) string {
	return filepath.Join(h.stateDir, "archive", journeyID)
}

// archived lists the journey IDs under <state-dir>/archive, sorted.
func (h *lifecycleHarness) archived(t *testing.T) []string {
	t.Helper()
	return testutil.ListDir(t, filepath.Join(h.stateDir, "archive"))
}

// dirContents returns the contents of each file in dir, by name. It is empty
// if dir doesn't exist.
func dirContents(t *testing.T, dir string) map[string]string {
	t.Helper()
	contents := make(map[string]string)
	for _, name := range testutil.ListDir(t, dir) {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		contents[name] = string(b)
	}
	return contents
}

// hvClean returns the response dsx-hv-plugin prints on a healthy node.
func hvClean(t *testing.T) api.TestPluginResponse {
	t.Helper()
	return parseResponse(t, shippedHVResponse(t, shippedHVClean))
}

// hvWithFault returns the clean dsx-hv-plugin response with checkID failing
// on the first n entities that report it. Their values become values, with a
// message.
func hvWithFault(t *testing.T, checkID string, n int, values map[string]any) []byte {
	t.Helper()
	resp := hvClean(t)
	failed := 0
	for i := range resp.Measurements {
		if failed < n && resp.Measurements[i].CheckID == checkID {
			resp.Measurements[i].Values = values
			resp.Measurements[i].Messages = []string{checkID + " failed"}
			failed++
		}
	}
	if failed < n {
		t.Fatalf("clean HV golden reports %q on %d entities, want at least %d", checkID, failed, n)
	}
	return marshalResponse(t, resp)
}

// hvWithErrors is hvWithFault for NO_RESULT: it sets Error on every
// measurement of the given checks (all entities) and clears their values.
func hvWithErrors(t *testing.T, checkIDs ...string) []byte {
	t.Helper()
	resp := hvClean(t)
	for _, id := range checkIDs {
		found := false
		for i := range resp.Measurements {
			if resp.Measurements[i].CheckID == id {
				setMeasurementError(&resp.Measurements[i])
				found = true
			}
		}
		if !found {
			t.Fatalf("clean HV golden has no check %q", id)
		}
	}
	return marshalResponse(t, resp)
}

// withAllErrors returns resp, a test plugin response, with Error set and the
// values cleared on every measurement, so none of its checks passes or fails.
func withAllErrors(t *testing.T, resp []byte) []byte {
	t.Helper()
	r := parseResponse(t, resp)
	for i := range r.Measurements {
		setMeasurementError(&r.Measurements[i])
	}
	return marshalResponse(t, r)
}

// hvGPUs lists the GPU UUIDs in the clean dsx-hv-plugin response, each once,
// in response order.
func hvGPUs(t *testing.T) []string {
	t.Helper()
	var uuids []string
	for _, m := range hvClean(t).Measurements {
		if m.Entity.GPU != nil && !slices.Contains(uuids, m.Entity.GPU.UUID) {
			uuids = append(uuids, m.Entity.GPU.UUID)
		}
	}
	return uuids
}

// hvGPUChecks lists the checks the clean dsx-hv-plugin response reports per
// GPU, each once, in response order.
func hvGPUChecks(t *testing.T) []string {
	t.Helper()
	var ids []string
	for _, m := range hvClean(t).Measurements {
		if m.Entity.GPU != nil && !slices.Contains(ids, m.CheckID) {
			ids = append(ids, m.CheckID)
		}
	}
	return ids
}

// setMeasurementError gives m an error and no values. The error spells the
// check ID with spaces for underscores, so it holds no ID that has one and only
// the engine can name the check in a log record. The closing period keeps one
// check's error from holding another's.
func setMeasurementError(m *api.Measurement) {
	m.Error = "the tool could not read " + strings.ReplaceAll(m.CheckID, "_", " ") + "."
	m.Values = nil
}

// marshalResponse returns what a test plugin prints for resp: resp as the
// response body of a response envelope
// (spec/schema/test_plugin_response.v1.schema.json).
func marshalResponse(t *testing.T, resp api.TestPluginResponse) []byte {
	t.Helper()
	out, err := json.Marshal(api.TestPluginResponseEnvelope{SchemaVersion: api.TestPluginSchemaVersion, Response: &resp})
	if err != nil {
		t.Fatalf("marshal test plugin response envelope: %v", err)
	}
	return out
}

// parseResponse returns the response body of raw, a response envelope a test
// plugin prints.
func parseResponse(t *testing.T, raw []byte) api.TestPluginResponse {
	t.Helper()
	var env api.TestPluginResponseEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("unmarshal test plugin response envelope: %v\nraw: %s", err, raw)
	}
	if env.SchemaVersion != api.TestPluginSchemaVersion || env.Response == nil {
		t.Fatalf("test plugin response envelope has schema_version %q and response %v, want %q and a response body\nraw: %s", env.SchemaVersion, env.Response, api.TestPluginSchemaVersion, raw)
	}
	return *env.Response
}

// readRecoveryRequest returns the request the named recovery plugin got on
// its last call, after checking the envelope it read against
// recovery_plugin_request.v1.schema.json.
func readRecoveryRequest(t *testing.T, pluginDir, name string) *api.RecoveryPluginRequest {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(pluginDir, name+".stdin"))
	if err != nil {
		t.Fatalf("read stdin recorded by %q: %v", name, err)
	}
	// The schema is that of the envelope the Recovery engine writes to a
	// recovery plugin's stdin.
	if err := shippedValidateJSON(t, testutil.CompileSchema(t, recoveryRequestSchema), raw); err != nil {
		t.Errorf("stdin recorded by %q fails %s: %v\nraw: %s", name, recoveryRequestSchema, err, raw)
	}
	var env api.RequestEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("unmarshal stdin recorded by %q: %v\nraw: %s", name, err, raw)
	}
	if env.Request == nil {
		t.Fatalf("stdin recorded by %q had nil request: %s", name, raw)
	}
	return env.Request
}

// checkReport checks got, the report call returned, against wantReport. It
// also checks the JourneyID and the RFC 3339 Timestamp the orchestrator
// stamps, and that the report as printed passes summary_report.v1.schema.json.
func checkReport(t *testing.T, h *lifecycleHarness, call string, got *engine.SummaryReport, wantAction, wantCommand string) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s report = nil, want a report", call)
	}
	if got.JourneyID == "" || got.Timestamp == "" {
		t.Errorf("%s JourneyID = %q, Timestamp = %q, want both set", call, got.JourneyID, got.Timestamp)
	}
	// summary_report.v1.schema.json describes timestamp as RFC 3339 but has no
	// format keyword, so the schema check below does not parse it.
	if got.Timestamp != "" {
		if _, err := time.Parse(time.RFC3339, got.Timestamp); err != nil {
			t.Errorf("%s Timestamp = %q, want RFC 3339: %v", call, got.Timestamp, err)
		}
	}
	// The CLI prints the report as JSON, so the
	// checks below read that form. Decoding it also gives the numbers in
	// Values the type the staged responses decode to.
	printed, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("%s json.Marshal(report) unexpected error: %v", call, err)
	}
	if err := shippedValidateJSON(t, testutil.CompileSchema(t, testutil.ReportSchema), printed); err != nil {
		t.Errorf("%s report fails %s: %v\njson: %s", call, testutil.ReportSchema, err, printed)
	}
	var decoded engine.SummaryReport
	if err := json.Unmarshal(printed, &decoded); err != nil {
		t.Fatalf("%s json.Unmarshal(printed report) unexpected error: %v\njson: %s", call, err, printed)
	}
	want := h.wantReport(t, wantAction, wantCommand)
	opts := []cmp.Option{
		cmpopts.IgnoreFields(engine.SummaryReport{}, "Timestamp", "JourneyID"),
		cmpopts.EquateEmpty(),
		checkErrorSet,
	}
	if diff := cmp.Diff(want, &decoded, opts...); diff != "" {
		t.Errorf("%s report (-want +got):\n%s", call, diff)
	}
}

// checkErrorSet compares a check's error only by whether it is set. A
// NO_RESULT check carries its reason, and its exact wording is not pinned.
var checkErrorSet = cmp.FilterPath(func(p cmp.Path) bool {
	f, ok := p.Last().(cmp.StructField)
	return ok && f.Name() == "Error"
}, cmp.Comparer(func(a, b string) bool { return (a == "") == (b == "") }))

// wantReport is the expected SummaryReport after a run on the
// responses staged in h: a PASS_REPORT when wantAction is empty, or else a
// RECOVERY_REPORT for wantAction whose plugin printed wantCommand. Timestamp
// and JourneyID stay empty, as Validation leaves them.
func (h *lifecycleHarness) wantReport(t *testing.T, wantAction, wantCommand string) *engine.SummaryReport {
	t.Helper()
	spec := h.runSpec(t)
	tests := h.wantTests(t, spec)
	summary := wantSummary(tests)
	if wantAction == "" {
		if summary.Status != engine.Healthy {
			t.Fatalf("staged responses give detection status %q, want %q for a %s", summary.Status, engine.Healthy, engine.PassReport)
		}
		return &engine.SummaryReport{
			SchemaVersion:         "v1",
			ReportType:            engine.PassReport,
			JourneyStatus:         engine.JourneyClosed,
			LatestDetectionResult: summary,
		}
	}
	if summary.Status != engine.Unhealthy {
		t.Fatalf("staged responses give detection status %q, want %q for a %s", summary.Status, engine.Unhealthy, engine.RecoveryReport)
	}
	diagnosis := wantDiagnosis(t, spec, tests)
	return &engine.SummaryReport{
		SchemaVersion:          "v1",
		ReportType:             engine.RecoveryReport,
		JourneyStatus:          engine.JourneyOpen,
		LatestDetectionResult:  summary,
		LatestDiagnosticResult: diagnosis,
		RecoveryGuide:          wantGuide(t, spec, diagnosis, wantAction, wantCommand),
	}
}

// wantTests lists, test by test, the check results Detection should give for
// the responses the script plugins print now: for each
// test in the suite, the measurements of the checks it lists, in response
// order, then a NO_RESULT on the node for each listed check no measurement
// reported. The staged responses start from the healthy goldens, on which
// every listed check passes on gb300, and a test makes a check fail by
// changing its values. So a measurement with an error is NO_RESULT, one whose
// values differ from the healthy golden's is FAIL, and any other is PASS.
func (h *lifecycleHarness) wantTests(t *testing.T, spec *engine.HealthRecoverySpec) []engine.TestResult {
	t.Helper()
	// A plain run runs every suite, and a resume retests the validationSuite
	// of each failing verdict, so with one suite every run checks its tests.
	if len(spec.TestSuites) != 1 {
		t.Fatalf("spec has %d test suites, want 1", len(spec.TestSuites))
	}
	healthy := map[string][]byte{
		shippedEM: shippedRead(t, shippedEMClean),
		shippedHV: shippedHVResponse(t, shippedHVClean),
	}
	var tests []engine.TestResult
	for _, id := range spec.TestSuites[0].Tests {
		i := slices.IndexFunc(spec.TestRegistry, func(ts engine.TestSpec) bool { return ts.ID == id })
		if i < 0 {
			t.Fatalf("spec has no testRegistry entry for %s", id)
		}
		test := spec.TestRegistry[i]
		raw, ok := healthy[test.Plugin]
		if !ok {
			t.Fatalf("no healthy golden for plugin %s", test.Plugin)
		}
		tests = append(tests, h.wantTestResult(t, test, raw))
	}
	return tests
}

// wantTestResult builds the expected TestResult for one test in the suite by
// comparing its plugin's staged measurements against healthyRaw.
func (h *lifecycleHarness) wantTestResult(t *testing.T, test engine.TestSpec, healthyRaw []byte) engine.TestResult {
	t.Helper()
	healthyValues := make(map[string]map[string]any)
	for _, m := range parseResponse(t, healthyRaw).Measurements {
		healthyValues[m.CheckID+" "+entityName(m.Entity)] = m.Values
	}
	listed := make(map[string]bool)
	for _, c := range test.Checks {
		listed[c.ID] = true
	}
	result := engine.TestResult{TestID: test.ID}
	reported := make(map[string]bool)
	for _, m := range h.stagedResponse(t, test.Plugin).Measurements {
		if !listed[m.CheckID] {
			continue // Detection ignores checks its test does not list.
		}
		reported[m.CheckID] = true
		c := engine.CheckResult{
			Entity:   engineEntity(m.Entity),
			CheckID:  m.CheckID,
			Values:   m.Values,
			Error:    m.Error,
			Messages: m.Messages,
		}
		base, ok := healthyValuesFor(healthyValues, m)
		switch {
		case m.Error != "":
			c.Result = engine.CheckNoResult
		case !ok:
			t.Fatalf("healthy golden of %s has no %s on %s to compare with", test.Plugin, m.CheckID, entityName(m.Entity))
		case cmp.Equal(base, m.Values, cmpopts.EquateEmpty()):
			c.Result = engine.CheckPass
		default:
			c.Result = engine.CheckFail
		}
		result.Checks = append(result.Checks, c)
	}
	for _, c := range test.Checks {
		if !reported[c.ID] {
			result.Checks = append(result.Checks, engine.CheckResult{
				Entity:  engine.Entity{Node: &engine.NodeRef{}},
				CheckID: c.ID,
				Result:  engine.CheckNoResult,
				Error:   noMeasurementReason,
			})
		}
	}
	return result
}

// healthyValuesFor returns the clean golden's values to compare against m.
// On a clean node, XID checks are reported on the node because no GPU logged
// one; when a GPU logs an XID, the measurement sits on that GPU, so a GPU
// measurement with no per-GPU baseline falls back to the check's node entry.
func healthyValuesFor(healthy map[string]map[string]any, m api.Measurement) (map[string]any, bool) {
	if v, ok := healthy[m.CheckID+" "+entityName(m.Entity)]; ok {
		return v, true
	}
	if m.Entity.GPU != nil {
		v, ok := healthy[m.CheckID+" node"]
		return v, ok
	}
	return nil, false
}

// wantSummary is the expected LatestDetectionResult built from tests:
// the status, the count of each result, and the
// FAIL and NO_RESULT checks, each grouped by test in order.
func wantSummary(tests []engine.TestResult) *engine.DetectionReportSummary {
	s := &engine.DetectionReportSummary{}
	for _, test := range tests {
		var failed, notRun []engine.CheckResult
		for _, c := range test.Checks {
			switch c.Result {
			case engine.CheckPass:
				s.PassCount++
			case engine.CheckFail:
				failed = append(failed, c)
			case engine.CheckNoResult:
				notRun = append(notRun, c)
			}
		}
		s.FailCount += len(failed)
		s.NoResultCount += len(notRun)
		if len(failed) > 0 {
			s.FailedChecks = append(s.FailedChecks, engine.TestCheckDetail{TestID: test.TestID, Checks: failed})
		}
		if len(notRun) > 0 {
			s.NotRunChecks = append(s.NotRunChecks, engine.TestCheckDetail{TestID: test.TestID, Checks: notRun})
		}
	}
	// Detection result status: with no PASS and no FAIL the
	// run fails, so there is no status.
	switch {
	case s.FailCount > 0:
		s.Status = engine.Unhealthy
	case s.PassCount > 0:
		s.Status = engine.Healthy
	}
	return s
}

// wantDiagnosis is the expected DiagnosticResult for the FAIL
// checks in tests: one verdict per entity with a failing check, the node first
// and then each GPU in the order it first fails, each listing the unique
// verdicts its checks map to through attributionRules, sorted.
func wantDiagnosis(t *testing.T, spec *engine.HealthRecoverySpec, tests []engine.TestResult) *engine.DiagnosticResult {
	t.Helper()
	verdictOf := make(map[string]string)
	for _, r := range spec.AttributionRules {
		verdictOf[r.CheckID] = r.Verdict
	}
	var node, gpus []string
	byGPU := make(map[string][]string)
	for _, test := range tests {
		for _, c := range test.Checks {
			if c.Result != engine.CheckFail {
				continue
			}
			verdict, ok := verdictOf[c.CheckID]
			if !ok {
				t.Fatalf("spec has no attributionRules entry for failing check %s", c.CheckID)
			}
			if c.Entity.GPU == nil {
				node = append(node, verdict)
				continue
			}
			uuid := c.Entity.GPU.UUID
			if _, seen := byGPU[uuid]; !seen {
				gpus = append(gpus, uuid)
			}
			byGPU[uuid] = append(byGPU[uuid], verdict)
		}
	}
	sorted := func(verdicts []string) []string {
		verdicts = slices.Clone(verdicts)
		slices.Sort(verdicts)
		return slices.Compact(verdicts)
	}
	d := &engine.DiagnosticResult{}
	if len(node) > 0 {
		d.Verdicts = append(d.Verdicts, engine.DiagnosisVerdict{Target: engine.Entity{Node: &engine.NodeRef{}}, Failures: sorted(node)})
	}
	for _, uuid := range gpus {
		d.Verdicts = append(d.Verdicts, engine.DiagnosisVerdict{Target: engine.Entity{GPU: &engine.GPURef{UUID: uuid}}, Failures: sorted(byGPU[uuid])})
	}
	return d
}

// wantGuide is the expected RecoveryGuide built when Recovery returns
// action, with the command its plugin printed,
// after diagnosis d.
func wantGuide(t *testing.T, spec *engine.HealthRecoverySpec, d *engine.DiagnosticResult, action, command string) *engine.RecoveryGuide {
	t.Helper()
	i := slices.IndexFunc(spec.RecoveryActionRegistry, func(a engine.RecoveryActionSpec) bool { return a.ID == action })
	if i < 0 {
		t.Fatalf("spec has no recovery action %s", action)
	}
	a := spec.RecoveryActionRegistry[i]
	// Plan sets Targets from applicableEntity, and a NODE action targets the
	// node.
	if a.ApplicableEntity != engine.ActionScopeNode {
		t.Fatalf("recovery action %s applies to %s, want %s", action, a.ApplicableEntity, engine.ActionScopeNode)
	}
	g := &engine.RecoveryGuide{
		ActionID:        action,
		Targets:         []engine.Entity{{Node: &engine.NodeRef{}}},
		RecoveryCommand: command,
	}
	fill := strings.NewReplacer("<checks and targets>", checksAndTargets(d), "<action_id>", action)
	// The outcome follows the action's lifecycle: TERMINAL_ESCALATION stays
	// terminal, and any other lifecycle resumes.
	if a.Lifecycle == engine.LifecycleTerminalEscalation {
		g.CustomerMessage = fill.Replace(testutil.TerminalMessage)
		return g
	}
	g.NextValidationSuiteOnReturn = retestSuites(t, spec, d)
	g.CustomerMessage = fill.Replace(resumeMessage)
	return g
}

// retestSuites maps each verdict in d to its validationSuite, deduplicated and
// sorted.
func retestSuites(t *testing.T, spec *engine.HealthRecoverySpec, d *engine.DiagnosticResult) []string {
	t.Helper()
	var suites []string
	for _, v := range d.Verdicts {
		for _, f := range v.Failures {
			i := slices.IndexFunc(spec.VerdictMappings, func(m engine.VerdictMapping) bool { return m.Verdict == f })
			if i < 0 {
				t.Fatalf("spec has no verdictMappings entry for %s", f)
			}
			suites = append(suites, spec.VerdictMappings[i].ValidationSuite)
		}
	}
	slices.Sort(suites)
	return slices.Compact(suites)
}

// checksAndTargets formats <checks and targets>: one
// clause per verdict, in diagnosis order and joined with "; ", naming the
// verdict's failures and then its target.
func checksAndTargets(d *engine.DiagnosticResult) string {
	var clauses []string
	for _, v := range d.Verdicts {
		target := "the node"
		if v.Target.GPU != nil {
			target = "GPU (" + v.Target.GPU.UUID + ")"
		}
		clauses = append(clauses, joinNames(v.Failures)+" on "+target)
	}
	return strings.Join(clauses, "; ")
}

// joinNames joins verdict names: two with " and ", and
// three or more as a comma list with ", and " before the last.
func joinNames(names []string) string {
	switch n := len(names); {
	case n <= 1:
		return strings.Join(names, "")
	case n == 2:
		return names[0] + " and " + names[1]
	default:
		return strings.Join(names[:n-1], ", ") + ", and " + names[n-1]
	}
}

// engineEntity is e as the engine records it.
func engineEntity(e api.Entity) engine.Entity {
	if e.GPU != nil {
		return engine.Entity{GPU: &engine.GPURef{UUID: e.GPU.UUID}}
	}
	return engine.Entity{Node: &engine.NodeRef{}}
}

// entityName is "node" for the node and the UUID for a GPU.
func entityName(e api.Entity) string {
	if e.GPU != nil {
		return e.GPU.UUID
	}
	return "node"
}

// checkPluginsRan checks that exactly the named script plugins ran since the
// harness was built or since the last clearPluginCalls.
func checkPluginsRan(t *testing.T, h *lifecycleHarness, call string, want ...string) {
	t.Helper()
	if diff := cmp.Diff(slices.Sorted(slices.Values(want)), h.pluginsRan(t), cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("%s ran plugins (-want +got):\n%s", call, diff)
	}
}

// checkOpenJourney checks whether <state-dir>/journey exists after call.
func checkOpenJourney(t *testing.T, h *lifecycleHarness, call string, wantOpen bool) {
	t.Helper()
	_, err := os.Stat(h.journeyDir())
	switch {
	case wantOpen && err != nil:
		t.Errorf("after %s, os.Stat(journey) unexpected error: %v (want an open journey)", call, err)
	case !wantOpen && !errors.Is(err, os.ErrNotExist):
		t.Errorf("after %s, os.Stat(journey) error = %v, want %v", call, err, os.ErrNotExist)
	}
}

// attemptsOf returns the attempt number of each detection run in j.
func attemptsOf(j *engine.Journey) []uint32 {
	var attempts []uint32
	for _, r := range j.Detection.Runs {
		attempts = append(attempts, r.Attempt)
	}
	return attempts
}

// mustRecommend runs h with resume and stops the test unless the run returns
// a RECOVERY_REPORT for wantAction. Tests use it to reach a journey state. It
// checks the rest of the report as checkReport does.
func mustRecommend(t *testing.T, h *lifecycleHarness, resume, wantAction string) *engine.SummaryReport {
	t.Helper()
	call := fmt.Sprintf("Orchestrator.Run(resume=%q)", resume)
	report, err := h.run(t.Context(), resume)
	if err != nil {
		t.Fatalf("%s unexpected error: %v", call, err)
	}
	if report == nil {
		t.Fatalf("%s report = nil, want a %s for %q", call, engine.RecoveryReport, wantAction)
	}
	if report.ReportType != engine.RecoveryReport || report.RecoveryGuide == nil || report.RecoveryGuide.ActionID != wantAction {
		t.Fatalf("%s ReportType = %q, RecoveryGuide = %+v, want a %s for %q", call, report.ReportType, report.RecoveryGuide, engine.RecoveryReport, wantAction)
	}
	checkReport(t, h, call, report, wantAction, h.actionCommand(t, wantAction))
	return report
}

// readTestRequest returns the test plugin request the named script plugin got
// on its last call, out of the request envelope on its stdin
// (spec/schema/test_plugin_request.v1.schema.json). A recovery call leaves
// TestID empty.
func readTestRequest(t *testing.T, pluginDir, name string) api.TestPluginRequest {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(pluginDir, name+".stdin"))
	if err != nil {
		t.Fatalf("read stdin recorded by %q: %v", name, err)
	}
	var env api.TestPluginRequestEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("unmarshal stdin recorded by %q: %v\nraw: %s", name, err, raw)
	}
	if env.Request == nil {
		t.Fatalf("stdin recorded by %q has no request: %s", name, raw)
	}
	return *env.Request
}

// xidCountSignal returns the single count signal (xid_counts or
// fatal_xid_counts) of an XID check measurement from the clean golden.
func xidCountSignal(t *testing.T, m api.Measurement) string {
	t.Helper()
	signals := slices.Sorted(maps.Keys(m.Values))
	if len(signals) != 1 {
		t.Fatalf("clean HV golden reports %s with signals %q, want one XID count signal", m.CheckID, signals)
	}
	return signals[0]
}

// hvWithXID returns the clean dsx-hv-plugin response with one node-scoped
// event of the given XID (as when no single GPU UUID is attributed), under
// the one count signal the clean response gives it (xid_counts or
// fatal_xid_counts). For per-GPU XID attribution, use hvWithGPUXIDs.
func hvWithXID(t *testing.T, xid string) []byte {
	t.Helper()
	checkID := "gpu_xid_" + xid
	clean := hvClean(t)
	i := slices.IndexFunc(clean.Measurements, func(m api.Measurement) bool { return m.CheckID == checkID })
	if i < 0 {
		t.Fatalf("clean HV golden has no check %q", checkID)
	}
	signal := xidCountSignal(t, clean.Measurements[i])
	return hvWithFault(t, checkID, 1, map[string]any{signal: map[string]any{xid: 1}})
}

// gpuXIDFault is an XID fault to report on each GPU in gpus.
type gpuXIDFault struct {
	xid  string
	gpus []string
}

// indexGPUXIDFaults validates faults and indexes them by check ID.
func indexGPUXIDFaults(t *testing.T, faults []gpuXIDFault) map[string]gpuXIDFault {
	t.Helper()
	if len(faults) == 0 {
		t.Fatal("hvWithGPUXIDs requires at least one fault")
	}
	byCheck := make(map[string]gpuXIDFault, len(faults))
	for _, f := range faults {
		if f.xid == "" || len(f.gpus) == 0 {
			t.Fatalf("gpuXIDFault %+v must set xid and at least one GPU UUID", f)
		}
		checkID := "gpu_xid_" + f.xid
		if _, dup := byCheck[checkID]; dup {
			t.Fatalf("hvWithGPUXIDs got duplicate check %q", checkID)
		}
		for _, uuid := range f.gpus {
			if uuid == "" {
				t.Fatalf("gpuXIDFault for %s has empty GPU UUID", checkID)
			}
		}
		byCheck[checkID] = f
	}
	return byCheck
}

// hvWithGPUXIDs returns the clean dsx-hv-plugin response with each fault's XID
// reported on its GPUs instead of the clean node-wide zero count, matching how
// health-validation v0.4.0 attributes logged XIDs to the GPUs that logged them.
// Each fault replaces the clean node measurement for gpu_xid_<xid> with one
// failing GPU measurement per UUID in fault.gpus, in order.
func hvWithGPUXIDs(t *testing.T, faults ...gpuXIDFault) []byte {
	t.Helper()
	byCheck := indexGPUXIDFaults(t, faults)
	resp := hvClean(t)
	out := make([]api.Measurement, 0, len(resp.Measurements)+len(faults))
	replaced := make(map[string]bool, len(byCheck))
	for _, m := range resp.Measurements {
		f, ok := byCheck[m.CheckID]
		if !ok {
			out = append(out, m)
			continue
		}
		if replaced[m.CheckID] {
			t.Fatalf("clean HV golden reports %q more than once", m.CheckID)
		}
		signal := xidCountSignal(t, m)
		for _, uuid := range f.gpus {
			out = append(out, api.Measurement{
				CheckID:  m.CheckID,
				Entity:   api.Entity{GPU: &api.GPURef{UUID: uuid}},
				Values:   map[string]any{signal: map[string]any{f.xid: 1}},
				Messages: []string{m.CheckID + " failed"},
			})
		}
		replaced[m.CheckID] = true
	}
	for checkID := range byCheck {
		if !replaced[checkID] {
			t.Fatalf("clean HV golden has no check %q", checkID)
		}
	}
	resp.Measurements = out
	return marshalResponse(t, resp)
}
