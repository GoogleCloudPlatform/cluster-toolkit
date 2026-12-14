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

// This file holds the fixtures for the Recovery.Execute contract tests in
// recovery_execute_contract_e2e_test.go: a temp <plugin-dir> holding wrappers around
// the fakeplugin binary, the injected node identity, log directory, a log
// capture, and builders for the histories an Execute request carries.

package engine_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/engine"
	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/plugin/api"

	"github.com/google/go-cmp/cmp"
)

// Injected at NewRecovery for every Execute test case.
const (
	fixtureInstanceName = "a4x-node-01"
	fixtureZone         = "us-central1-a"
	fixtureBootID       = "boot-2"
	fixtureJourneyID    = "d290f1ee-6c54-4b01-90e6-d701748f0851"
	otherJourneyID      = "0f1e2d3c-4b5a-4968-8776-655443322110"
)

// fixtureMessage is the message a fake returns with its command when
// configured to do so (matching report-host-as-faulty wording). Execute
// treats it as opaque text.
const fixtureMessage = "The diagnostic log archive is saved on this node's local disk (path: /var/log/gpu-health-recovery/journey_logs/" + fixtureJourneyID + ".tar.gz). Copy it to persistent storage before the host is repaired or replaced, and share it with Google Support for Root Cause Analysis (RCA)."

// fixtureNode is the node identity every plugin request must carry.
func fixtureNode() api.NodeIdentity {
	return api.NodeIdentity{InstanceName: fixtureInstanceName, Zone: fixtureZone, BootID: fixtureBootID}
}

// execLogs captures slog records so rows can assert on warnings.
type execLogs struct {
	mu      sync.Mutex
	records []slog.Record
}

func (l *execLogs) Enabled(context.Context, slog.Level) bool { return true }
func (l *execLogs) Handle(_ context.Context, r slog.Record) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.records = append(l.records, r.Clone())
	return nil
}
func (l *execLogs) WithAttrs([]slog.Attr) slog.Handler { return l }
func (l *execLogs) WithGroup(string) slog.Handler      { return l }

// warnings returns the messages (with attrs) logged at WARN or above.
func (l *execLogs) warnings() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, r := range l.records {
		if r.Level < slog.LevelWarn {
			continue
		}
		var b strings.Builder
		b.WriteString(r.Message)
		r.Attrs(func(a slog.Attr) bool {
			fmt.Fprintf(&b, " %s=%v", a.Key, a.Value)
			return true
		})
		out = append(out, b.String())
	}
	return out
}

// execHarness wires the fixture spec, a temp <plugin-dir> of fakeplugin
// binaries, a temp log dir, the fixture node identity and a log capture into a
// Recovery engine.
type execHarness struct {
	t           *testing.T
	spec        *engine.HealthRecoverySpec
	pluginDir   string
	mode        string
	command     string
	errorReason string
	countFile   string
	// message, when set, is the message the fake returns with its command.
	message string
	// pidFile, when set, is where the fake in hang mode records its pid.
	pidFile string
	timeout time.Duration
	logDir  string
	logs    *execLogs
}

func newExecHarness(t *testing.T) *execHarness {
	t.Helper()
	return &execHarness{
		t:         t,
		spec:      fixtureSpec(t),
		pluginDir: t.TempDir(),
		mode:      "ok",
		command:   "fake command",
		countFile: filepath.Join(t.TempDir(), "runs"),
		timeout:   5 * time.Second,
		// The log dir exists, as in production (created by packaging, not by
		// the engine): Execute creates only journey_logs/ underneath it.
		logDir: t.TempDir(),
		logs:   &execLogs{},
	}
}

var builtFakePlugin struct {
	once sync.Once
	dir  string
	path string
	err  error
}

func TestMain(m *testing.M) {
	code := m.Run()
	if builtFakePlugin.dir != "" {
		_ = os.RemoveAll(builtFakePlugin.dir)
	}
	os.Exit(code)
}

func fakePluginBinary(t *testing.T) string {
	t.Helper()
	builtFakePlugin.once.Do(func() {
		dir, err := os.MkdirTemp("", "ghr-engine-fakeplugin-*")
		if err != nil {
			builtFakePlugin.err = err
			return
		}
		builtFakePlugin.dir = dir
		dst := filepath.Join(dir, "fakeplugin")
		out, err := exec.Command("go", "build", "-o", dst, "../../internal/plugin/fake/fakeplugin").CombinedOutput()
		if err != nil {
			builtFakePlugin.err = fmt.Errorf("go build fakeplugin: %v\n%s", err, out)
			return
		}
		builtFakePlugin.path = dst
	})
	if builtFakePlugin.err != nil {
		t.Fatalf("%v", builtFakePlugin.err)
	}
	return builtFakePlugin.path
}

// writePlugins writes executable wrapper scripts for names under dir invoking
// fakeplugin with env and forwarding all argv ("$@").
func writePlugins(t *testing.T, dir string, env map[string]string, names ...string) {
	t.Helper()
	bin := fakePluginBinary(t)
	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	for k, v := range env {
		if v == "" {
			continue
		}
		fmt.Fprintf(&b, "%s=%q ", k, v)
	}
	fmt.Fprintf(&b, "exec %q \"$@\"\n", bin)
	script := []byte(b.String())
	for _, name := range names {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, script, 0o700); err != nil {
			t.Fatalf("writing fake plugin %s: %v", path, err)
		}
	}
}

// pluginDirWith returns a fresh temp plugin directory containing working
// fakeplugin wrappers for names only.
func pluginDirWith(t *testing.T, names ...string) string {
	t.Helper()
	dir := t.TempDir()
	writePlugins(t, dir, map[string]string{"FAKE_MODE": "ok"}, names...)
	return dir
}

func (h *execHarness) syncPluginDir() {
	h.t.Helper()
	env := map[string]string{
		"FAKE_MODE":         h.mode,
		"FAKE_COUNT_FILE":   h.countFile,
		"FAKE_COMMAND":      h.command,
		"FAKE_MESSAGE":      h.message,
		"FAKE_ERROR_REASON": h.errorReason,
		"FAKE_PID_FILE":     h.pidFile,
	}
	writePlugins(h.t, h.pluginDir, env, pluginMaintenance, pluginEscalation, pluginReboot, pluginHold)
}

// options is the harness wiring; later options win, so a row can override
// the log dir or timeout.
func (h *execHarness) options(opts ...engine.RecoveryOption) []engine.RecoveryOption {
	base := []engine.RecoveryOption{
		engine.WithPluginTimeout(h.timeout),
		engine.WithLogDir(h.logDir),
		engine.WithNodeIdentity(fixtureNode()),
		engine.WithLogger(slog.New(h.logs)),
	}
	return append(base, opts...)
}

// engine populates h.pluginDir with fakeplugin wrappers and builds the
// Recovery engine with the harness wiring plus opts.
func (h *execHarness) engine(opts ...engine.RecoveryOption) *engine.Recovery {
	h.t.Helper()
	h.syncPluginDir()
	r, err := engine.NewRecovery(h.spec, h.pluginDir, h.options(opts...)...)
	if err != nil {
		h.t.Fatalf("NewRecovery() = %v", err)
	}
	return r
}

// execute runs Execute with a background context on the default engine.
func (h *execHarness) execute(req engine.RecoveryExecuteRequest, opts ...engine.RecoveryOption) (*engine.RecoveryResult, error) {
	h.t.Helper()
	return h.engine(opts...).Execute(context.Background(), req)
}

// executeMode runs Execute with fakeplugin in the given FAKE_MODE.
func (h *execHarness) executeMode(ctx context.Context, mode string, req engine.RecoveryExecuteRequest, opts ...engine.RecoveryOption) (*engine.RecoveryResult, error) {
	h.t.Helper()
	copyH := *h
	copyH.mode = mode
	copyH.command = ""
	return copyH.engine(opts...).Execute(ctx, req)
}

// executeEcho runs Execute in FAKE_MODE=echo and decodes the echoed
// RecoveryPluginRequest from got.Command when Execute succeeds.
func (h *execHarness) executeEcho(ctx context.Context, req engine.RecoveryExecuteRequest, opts ...engine.RecoveryOption) (*engine.RecoveryResult, *api.RecoveryPluginRequest, error) {
	h.t.Helper()
	got, err := h.executeMode(ctx, "echo", req, opts...)
	if err != nil {
		return got, nil, err
	}
	var preq api.RecoveryPluginRequest
	if uErr := json.Unmarshal([]byte(got.Command), &preq); uErr != nil {
		h.t.Fatalf("echoed request is not JSON: %v\n%s", uErr, got.Command)
	}
	return got, &preq, nil
}

// journeyLogDir is the per-journey directory Execute must create for the journey's logs.
func (h *execHarness) journeyLogDir(journeyID string) string {
	return filepath.Join(h.logDir, "journey_logs", journeyID)
}

// journeyLogPath is the file Execute must write the journey's histories to.
func (h *execHarness) journeyLogPath(journeyID string) string {
	return filepath.Join(h.journeyLogDir(journeyID), "history_journey.json")
}

// withSpec returns a copy of the harness whose engine uses spec instead of
// the fixture spec (for the "fixture variant" rows).
func (h *execHarness) withSpec(spec *engine.HealthRecoverySpec) *execHarness {
	v := *h
	v.spec = spec
	return &v
}

// rebootRequiresJourneySpec is the fixture spec with reboot.requireJourneyContext:
// true, the 3.6 variant for a non-terminal action that gets a Journey.
func rebootRequiresJourneySpec(t *testing.T) *engine.HealthRecoverySpec {
	t.Helper()
	yaml := strings.Replace(fixtureSpecYAML, "    plugin: os-reboot\n", "    plugin: os-reboot\n    requireJourneyContext: true\n", 1)
	if yaml == fixtureSpecYAML {
		t.Fatal("fixture YAML has no os-reboot plugin line to patch")
	}
	spec, err := engine.ParseSpec([]byte(yaml))
	if err != nil {
		t.Fatalf("ParseSpec(variant) unexpected error: %v", err)
	}
	return spec
}

// readJourneyLog decodes the journey log file Execute wrote.
func readJourneyLog(t *testing.T, path string) engine.JourneyLog {
	t.Helper()
	var log engine.JourneyLog
	readJSONFile(t, path, &log)
	return log
}

// readJSONFile decodes path into v.
func readJSONFile(t *testing.T, path string, v any) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatalf("decoding %s: %v", path, err)
	}
}

// --- Request builders -------------------------------------------------------

// execReq assembles an Execute request. ValidationHistory is empty: Execute
// copies it to the journey log but reads nothing from it.
func execReq(plan engine.RecoveryResult, det engine.DetectionHistory, diag engine.DiagnosticHistory, rec engine.RecoveryHistory) engine.RecoveryExecuteRequest {
	return engine.RecoveryExecuteRequest{
		Plan:              plan,
		DetectionHistory:  det,
		DiagnosticHistory: diag,
		RecoveryHistory:   rec,
		ValidationHistory: engine.ValidationHistory{SchemaVersion: 1, JourneyID: diag.JourneyID, Runs: []engine.ValidationRun{}},
	}
}

// planOnly is an Execute request with the given plan and empty histories,
// for rows that only look at Context, Parameters and the returned result.
func planOnly(plan engine.RecoveryResult) engine.RecoveryExecuteRequest {
	return execReq(plan, detHistory(), diag(), history())
}

// measurement returns the detection measurement the fixture records for a
// check on an entity, so join rows can tell one GPU's payload from another's.
func measurement(check string, e engine.Entity) string {
	if e.GPU != nil {
		return fmt.Sprintf("%s on GPU %s: value 100", check, e.GPU.UUID)
	}
	return check + " on node"
}

// detectionPayload is how a detection check's data arrives in
// JourneyContext.Failures: Values and Messages are copied from the matching
// CheckResult. The fixture records each check's measurement as the one entry
// of CheckResult.Messages and sets no Values, so Execute surfaces Messages
// == [measurement] and Values == nil.
func detectionPayload(m string) (values map[string]any, messages []string) {
	return nil, []string{m}
}

// detCheck builds the detection test result for entity e failing the given
// checks, with the fixture measurement as each check's message.
func detCheck(e engine.Entity, checks ...string) engine.TestResult {
	t := engine.TestResult{TestID: "fixture"}
	for _, c := range checks {
		t.Checks = append(t.Checks, engine.CheckResult{Entity: e, CheckID: c, Result: engine.CheckFail, Messages: []string{measurement(c, e)}})
	}
	return t
}

// detCheckWithResult is detCheck for a single check with the given result
// (PASS / NO_RESULT rows), still carrying the fixture measurement.
func detCheckWithResult(e engine.Entity, check string, result engine.CheckStatus) engine.TestResult {
	return engine.TestResult{TestID: "fixture", Checks: []engine.CheckResult{{Entity: e, CheckID: check, Result: result, Messages: []string{measurement(check, e)}}}}
}

// detRun builds one UNHEALTHY detection run from test results.
func detRun(tests ...engine.TestResult) engine.DetectionResult {
	return engine.DetectionResult{Status: engine.Unhealthy, Tests: tests}
}

// detHistory builds a DetectionHistory with one run per argument, attempts
// numbered from 1; the last argument is the latest run.
func detHistory(runs ...engine.DetectionResult) engine.DetectionHistory {
	h := engine.DetectionHistory{SchemaVersion: 1, JourneyID: fixtureJourneyID, Runs: []engine.DetectionRun{}}
	for i, r := range runs {
		h.Runs = append(h.Runs, engine.DetectionRun{Attempt: uint32(i + 1), Timestamp: fixtureTimestamp(i + 1), SuiteIDs: []string{"passive-suite"}, Result: r})
	}
	return h
}

// withJourneyID rewrites the journey_id of every history in req.
func withJourneyID(req engine.RecoveryExecuteRequest, id string) engine.RecoveryExecuteRequest {
	req.DetectionHistory.JourneyID = id
	req.DiagnosticHistory.JourneyID = id
	req.RecoveryHistory.JourneyID = id
	req.ValidationHistory.JourneyID = id
	return req
}

// escalationJourney is the 3.2 fixture: detection attempt 2 with FAIL checks
// xid_a@GPU0, xid_c@GPU1, xid_b@GPU2 and a PASS check xid_b@GPU0; diagnosis
// GPU 0 [xid_a] and GPU 1 [xid_c] (deliberately narrower than detection);
// history [reboot @ attempt 1, boot-1].
func escalationJourney() engine.RecoveryExecuteRequest {
	g0, g1, g2 := gpu(0).Target, gpu(1).Target, gpu(2).Target
	det := detHistory(
		detRun(detCheck(g0, checkXidA)),
		detRun(
			detCheck(g0, checkXidA),
			detCheckWithResult(g0, checkXidB, engine.CheckPass),
			detCheck(g1, checkXidC),
			detCheck(g2, checkXidB),
		),
	)
	dg := diagHistory(
		[]engine.DiagnosisVerdict{gpu(0, checkXidA)},
		[]engine.DiagnosisVerdict{gpu(0, checkXidA), gpu(1, checkXidC)},
	)
	return execReq(terminal(actionEscalate), det, dg, history(actionReboot))
}

// --- Expected plugin-side values --------------------------------------------

// pluginEntity converts an engine entity to its plugin-side twin.
func pluginEntity(e engine.Entity) api.Entity {
	if e.GPU != nil {
		return api.Entity{GPU: &api.GPURef{UUID: e.GPU.UUID}}
	}
	return api.Entity{Node: &api.NodeRef{}}
}

// pluginTargets converts planned targets to plugin TargetEntity values.
func pluginTargets(targets []engine.Entity) []api.TargetEntity {
	out := make([]api.TargetEntity, 0, len(targets))
	for _, e := range targets {
		if e.GPU != nil {
			out = append(out, api.TargetEntity{Kind: api.TargetGPU, UUID: e.GPU.UUID})
		} else {
			out = append(out, api.TargetEntity{Kind: api.TargetNode})
		}
	}
	return out
}

// failure is the FailedCheck Execute must build for a FAIL check on entity e
// in the latest detection run: the check copied as is (Entity, CheckID,
// Values, Messages), no category (per
// spec/schema/recovery_plugin_request.v1.schema.json the category rides on
// Diagnosis, see entityVerdicts).
func failure(check string, e engine.Entity) api.FailedCheck {
	values, messages := detectionPayload(measurement(check, e))
	return api.FailedCheck{CheckID: check, Entity: pluginEntity(e), Values: values, Messages: messages}
}

// entityVerdicts is the Verdicts entry Execute must build for entity e with
// the given (verdict id, category) pairs, category being the fixture spec's
// verdictMappings[].category ("" when none).
func entityVerdicts(e engine.Entity, idCategory ...string) api.DiagnosedEntity {
	out := api.DiagnosedEntity{Entity: pluginEntity(e)}
	for i := 0; i+1 < len(idCategory); i += 2 {
		out.Verdicts = append(out.Verdicts, api.Verdict{ID: idCategory[i], Category: idCategory[i+1]})
	}
	return out
}

// taken is the ActionTaken for attempt n of history(...).
func taken(n int, action string) api.ActionTaken {
	return api.ActionTaken{Attempt: uint32(n), Action: action, Timestamp: fixtureTimestamp(n), BootID: fmt.Sprintf("boot-%d", n)}
}

// wantContext is the RecoveryContext every request for action with the given
// planned targets must carry.
func wantContext(action string, targets []engine.Entity) api.RecoveryContext {
	return api.RecoveryContext{Action: action, Node: fixtureNode(), Targets: pluginTargets(targets)}
}

// --- Assertions ---------------------------------------------------------------

// wantExecOK asserts a successful Execute whose result is the plan plus the
// given command and nothing else: in particular, no message.
func wantExecOK(t *testing.T, got *engine.RecoveryResult, err error, plan engine.RecoveryResult, command string) {
	t.Helper()
	wantExecOKWithMessage(t, got, err, plan, command, "")
}

// wantExecOKWithMessage asserts a successful Execute whose result is the plan
// plus the given command and message and nothing else.
func wantExecOKWithMessage(t *testing.T, got *engine.RecoveryResult, err error, plan engine.RecoveryResult, command, message string) {
	t.Helper()
	if err != nil {
		t.Fatalf("Execute() unexpected error: %v", err)
	}
	if got == nil {
		t.Fatal("Execute() = nil result with nil error")
	}
	want := plan
	want.Command = command
	want.Message = message
	if diff := cmp.Diff(want, *got); diff != "" {
		t.Errorf("Execute() result diff (-want +got):\n%s", diff)
	}
}

// wantExecErr asserts a failed Execute: nil result, non-nil error mentioning
// every name in mentions.
func wantExecErr(t *testing.T, got *engine.RecoveryResult, err error, mentions ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("Execute() = %+v, want error", got)
	}
	if got != nil {
		t.Errorf("Execute() returned result %+v alongside error %v, want nil result", got, err)
	}
	for _, m := range mentions {
		if !strings.Contains(err.Error(), m) {
			t.Errorf("Execute() error %q does not mention %q", err.Error(), m)
		}
	}
}

// wantCalls asserts how often fakeplugin ran against h.countFile.
func wantCalls(t *testing.T, h *execHarness, want int) {
	t.Helper()
	b, err := os.ReadFile(h.countFile)
	if errors.Is(err, os.ErrNotExist) {
		if want != 0 {
			t.Errorf("plugin called 0 times, want %d", want)
		}
		return
	}
	if err != nil {
		t.Fatalf("reading count file: %v", err)
	}
	got := strings.Count(string(b), "\n")
	if got != want {
		t.Errorf("plugin called %d times, want %d", got, want)
	}
}
