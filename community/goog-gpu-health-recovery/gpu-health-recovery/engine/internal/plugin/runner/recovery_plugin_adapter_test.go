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

package runner_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/internal/plugin/runner"
	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/plugin/api"

	"github.com/google/go-cmp/cmp"
)

// Adapter tests (A1-A3). They construct a
// RecoveryExecPlugin by hand and run it against the fakeplugin binary;
// Recovery.Execute is not involved. These are white-box tests
// (internal seams): they drive a type below the engine's public API directly,
// although only that type's exported API is used.
//
//   - A1 Framing: the request goes out as one versioned JSON envelope on stdin
//     and the response comes back from one on stdout; unknown fields are
//     ignored.
//   - A2 Failure mapping: anything other than a well-formed success response
//     is an error, no retry, with the checks applied in fixed order
//     (process outcome, parse, schema_version, error body, exit code,
//     response body); a timeout kills the whole process group.
//   - A3 Isolation: argv is [path] + Args and nothing from the request; no
//     shell; exactly the given environment (PATH only when nil); stdout capped
//     at MaxStdoutBytes; stderr kept as a StderrTailBytes tail, logged and
//     never parsed.

// fullRequest is a complete RecoveryPluginRequest (every field set) used as
// the payload of the adapter rows.
func fullRequest() *api.RecoveryPluginRequest {
	return &api.RecoveryPluginRequest{
		Context: api.RecoveryContext{
			Action:  "report-faulty-host",
			Node:    api.NodeIdentity{InstanceName: "a4x-node-01", Zone: "us-central1-a", BootID: "boot-2"},
			Targets: []api.TargetEntity{{Kind: api.TargetNode}},
		},
		Journey: &api.JourneyContext{
			JourneyID: "550e8400-e29b-41d4-a716-446655440000",
			Attempt:   2,
			Failures: []api.FailedCheck{
				{
					CheckID:  "gpu_xid_79",
					Entity:   api.Entity{GPU: &api.GPURef{UUID: "GPU-3333"}},
					Values:   map[string]any{"xid": float64(79)},
					Messages: []string{"Xid 79: GPU has fallen off the bus"},
				},
				{CheckID: "node_check", Entity: api.Entity{Node: &api.NodeRef{}}},
				{CheckID: "gpu_xid_48", Entity: api.Entity{GPU: &api.GPURef{UUID: "GPU-1111"}}},
			},
			Diagnosis: []api.DiagnosedEntity{
				{Entity: api.Entity{Node: &api.NodeRef{}}, Verdicts: []api.Verdict{{ID: "node_check"}}},
				{Entity: api.Entity{GPU: &api.GPURef{UUID: "GPU-3333"}}, Verdicts: []api.Verdict{{ID: "gpu_xid_79", Category: "UNRECOVERABLE_GPU_ERROR"}}},
			},
			ActionsTaken:  []api.ActionTaken{{Attempt: 1, Action: "reboot-os", Timestamp: "2026-10-22T01:15:12Z", BootID: "boot-1"}},
			JourneyLogDir: "/var/log/gpu-health-recovery/journey_logs/550e8400-e29b-41d4-a716-446655440000",
		},
		Parameters: map[string]string{"disruption_schedule": "IMMEDIATE"},
	}
}

var builtFakeBinary struct {
	once sync.Once
	dir  string
	path string
	err  error
}

func TestMain(m *testing.M) {
	code := m.Run()
	if builtFakeBinary.dir != "" {
		_ = os.RemoveAll(builtFakeBinary.dir)
	}
	os.Exit(code)
}

// fakeBinary builds the fakeplugin binary once on demand for tests.
func fakeBinary(t *testing.T) string {
	t.Helper()
	builtFakeBinary.once.Do(func() {
		dir, err := os.MkdirTemp("", "ghr-runner-fakeplugin-*")
		if err != nil {
			builtFakeBinary.err = err
			return
		}
		builtFakeBinary.dir = dir
		dst := filepath.Join(dir, "fakeplugin")
		out, err := exec.Command("go", "build", "-o", dst, "../fake/fakeplugin").CombinedOutput()
		if err != nil {
			builtFakeBinary.err = fmt.Errorf("go build fakeplugin: %v\n%s", err, out)
			return
		}
		builtFakeBinary.path = dst
	})
	if builtFakeBinary.err != nil {
		t.Fatalf("%v", builtFakeBinary.err)
	}
	return builtFakeBinary.path
}

// fakeExec returns an RecoveryExecPlugin on the fake binary in the given mode, with
// a short timeout and a log capture.
func fakeExec(t *testing.T, mode string, extraEnv ...string) (*runner.RecoveryExecPlugin, *logCapture) {
	t.Helper()
	logs := &logCapture{}
	env := append([]string{"PATH=/usr/bin:/bin", "FAKE_MODE=" + mode}, extraEnv...)
	return &runner.RecoveryExecPlugin{Path: fakeBinary(t), Timeout: 5 * time.Second, Env: env, Logger: slog.New(logs)}, logs
}

// logCapture collects slog records.
type logCapture struct{ lines []string }

func (c *logCapture) Enabled(context.Context, slog.Level) bool { return true }
func (c *logCapture) Handle(_ context.Context, r slog.Record) error {
	var b strings.Builder
	b.WriteString(r.Message)
	r.Attrs(func(a slog.Attr) bool { b.WriteString(" " + a.Key + "=" + a.Value.String()); return true })
	c.lines = append(c.lines, b.String())
	return nil
}
func (c *logCapture) WithAttrs([]slog.Attr) slog.Handler { return c }
func (c *logCapture) WithGroup(string) slog.Handler      { return c }
func (c *logCapture) all() string                        { return strings.Join(c.lines, "\n") }

func TestExecPlugin_RoundTrip(t *testing.T) {
	// W1: the request goes out as a versioned envelope and the response
	// comes back from one.
	p, logs := fakeExec(t, "echo")
	req := fullRequest()
	resp, err := p.Execute(context.Background(), req)
	if err != nil {
		t.Fatalf("Execute() unexpected error: %v", err)
	}
	var echoed api.RecoveryPluginRequest
	if err := json.Unmarshal([]byte(resp.Command), &echoed); err != nil {
		t.Fatalf("echoed request is not JSON: %v\n%s", err, resp.Command)
	}
	if diff := cmp.Diff(req, &echoed); diff != "" {
		t.Errorf("request as received by the plugin differs (-want +got):\n%s", diff)
	}
	// On the wire a GPU is identified by uuid alone (no bus_id or index).
	for _, uuid := range []string{"GPU-1111", "GPU-3333"} {
		want := `{"uuid":"` + uuid + `"}`
		if !strings.Contains(resp.Command, want) {
			t.Errorf("gpu entity %s missing from wire payload:\n%s", want, resp.Command)
		}
	}
	if strings.Contains(resp.Command, `"bus_id"`) || strings.Contains(resp.Command, `"index"`) {
		t.Errorf("unexpected bus_id or index in wire payload:\n%s", resp.Command)
	}
	if logs.all() != "" {
		t.Errorf("unexpected log output for a quiet plugin: %q", logs.all())
	}

	// Plain success path.
	p, _ = fakeExec(t, "ok")
	resp, err = p.Execute(context.Background(), req)
	if err != nil || resp == nil || resp.Command != "fake-plugin-command" {
		t.Errorf("Execute(ok) = (%+v, %v), want the canned command", resp, err)
	}
}

func TestExecPlugin_ResponseMessage(t *testing.T) {
	// A1: an optional message in the response body comes back as is; a
	// response without one gives an empty Message.
	const message = "  The diagnostic log archive is saved on this node's local disk.\nCopy it to persistent storage.  "
	p, _ := fakeExec(t, "ok", "FAKE_MESSAGE="+message)
	resp, err := p.Execute(context.Background(), fullRequest())
	if err != nil {
		t.Fatalf("Execute() unexpected error: %v", err)
	}
	want := &api.RecoveryPluginResponse{Command: "fake-plugin-command", Message: message}
	if diff := cmp.Diff(want, resp); diff != "" {
		t.Errorf("Execute() response with a message (-want +got):\n%s", diff)
	}

	p, _ = fakeExec(t, "ok")
	resp, err = p.Execute(context.Background(), fullRequest())
	if err != nil {
		t.Fatalf("Execute() unexpected error: %v", err)
	}
	want = &api.RecoveryPluginResponse{Command: "fake-plugin-command"}
	if diff := cmp.Diff(want, resp); diff != "" {
		t.Errorf("Execute() response without a message (-want +got):\n%s", diff)
	}
}

func TestExecPlugin_ErrorReasonPropagates(t *testing.T) {
	// W2: the plugin's reason reaches the caller; binary is run once (no retry).
	countFile := filepath.Join(t.TempDir(), "runs")
	p, _ := fakeExec(t, "error", "FAKE_COUNT_FILE="+countFile)
	resp, err := p.Execute(context.Background(), fullRequest())
	if resp != nil || err == nil || !strings.Contains(err.Error(), "bad params") {
		t.Errorf("Execute(error) = (%+v, %v), want nil and an error naming \"bad params\"", resp, err)
	}
	if b, readErr := os.ReadFile(countFile); readErr != nil {
		t.Fatalf("reading count file: %v", readErr)
	} else if string(b) != "1\n" {
		t.Errorf("binary run log = %q, want \"1\\n\" (single execution, no retry)", b)
	}
}

func TestExecPlugin_Failures(t *testing.T) {
	// W2: crash, unparsable stdout, version mismatch (wrong or missing),
	// error body with exit 0, exit != 0 with a success body, empty envelope,
	// missing binary and non-executable binary are all errors.
	tests := []struct {
		name    string
		plugin  func(t *testing.T) *runner.RecoveryExecPlugin
		mention string
		also    string // second substring the error must carry, if set
	}{
		{name: "crash_exit_1_no_json", plugin: func(t *testing.T) *runner.RecoveryExecPlugin { p, _ := fakeExec(t, "crash"); return p }, mention: "exit status 1"},
		{name: "unparsable_stdout", plugin: func(t *testing.T) *runner.RecoveryExecPlugin { p, _ := fakeExec(t, "badjson"); return p }, mention: "unparsable"},
		{name: "schema_version_mismatch", plugin: func(t *testing.T) *runner.RecoveryExecPlugin { p, _ := fakeExec(t, "version"); return p }, mention: `schema_version "v2"`},
		{name: "exit_0_with_error_body", plugin: func(t *testing.T) *runner.RecoveryExecPlugin { p, _ := fakeExec(t, "okerror"); return p }, mention: "error body with exit 0"},
		{name: "exit_2_with_success_body", plugin: func(t *testing.T) *runner.RecoveryExecPlugin { p, _ := fakeExec(t, "okexit2"); return p }, mention: "exit status 2", also: "discarded"},
		{name: "missing_schema_version", plugin: func(t *testing.T) *runner.RecoveryExecPlugin { p, _ := fakeExec(t, "noversion"); return p }, mention: `schema_version ""`},
		{name: "empty_envelope", plugin: func(t *testing.T) *runner.RecoveryExecPlugin { p, _ := fakeExec(t, "emptyenvelope"); return p }, mention: "neither response nor error"},
		{name: "empty_response_command", plugin: func(t *testing.T) *runner.RecoveryExecPlugin { p, _ := fakeExec(t, "emptycmd"); return p }, mention: "empty command"},
		{name: "empty_error_reason", plugin: func(t *testing.T) *runner.RecoveryExecPlugin { p, _ := fakeExec(t, "emptyreason"); return p }, mention: "empty error reason"},
		{
			name: "binary_missing",
			plugin: func(t *testing.T) *runner.RecoveryExecPlugin {
				return &runner.RecoveryExecPlugin{Path: filepath.Join(t.TempDir(), "gone"), Timeout: time.Second}
			},
			mention: "gone",
		},
		{
			name: "binary_not_executable",
			plugin: func(t *testing.T) *runner.RecoveryExecPlugin {
				path := filepath.Join(t.TempDir(), "noexec")
				if err := os.WriteFile(path, []byte("#!/bin/sh\necho hi\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				return &runner.RecoveryExecPlugin{Path: path, Timeout: time.Second}
			},
			mention: "noexec",
		},
		{name: "empty_path", plugin: func(*testing.T) *runner.RecoveryExecPlugin { return &runner.RecoveryExecPlugin{} }, mention: "no binary path"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := tc.plugin(t).Execute(context.Background(), fullRequest())
			if resp != nil || err == nil {
				t.Fatalf("Execute() = (%+v, %v), want (nil, error)", resp, err)
			}
			if !strings.Contains(err.Error(), tc.mention) {
				t.Errorf("Execute() error %q does not mention %q", err, tc.mention)
			}
			if tc.also != "" && !strings.Contains(err.Error(), tc.also) {
				t.Errorf("Execute() error %q does not mention %q", err, tc.also)
			}
		})
	}
}

func TestExecPlugin_TimeoutKillsChild(t *testing.T) {
	// W2: a hanging plugin is killed at the timeout and leaves no process.
	pidFile := filepath.Join(t.TempDir(), "pid")
	p, _ := fakeExec(t, "hang", "FAKE_PID_FILE="+pidFile)
	p.Timeout = 300 * time.Millisecond
	start := time.Now()
	resp, err := p.Execute(context.Background(), fullRequest())
	if resp != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Execute(hang) = (%+v, %v), want (nil, DeadlineExceeded)", resp, err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("Execute(hang) took %s, want about the 300ms timeout", elapsed)
	}
	b, readErr := os.ReadFile(pidFile)
	if readErr != nil {
		t.Fatalf("hang mode did not record its pid: %v", readErr)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	// After Execute returns the child has been killed and reaped; signal 0
	// must fail with ESRCH.
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Errorf("child %d still exists after the timeout (kill 0 = %v)", pid, err)
	}
}

// A2: the caller's ctx ends a running plugin before the adapter's own
// Timeout does, and the whole process group is killed.
func TestExecPlugin_CallerContextCutsOffRunningPlugin(t *testing.T) {
	tests := []struct {
		name    string
		ctx     func(t *testing.T, pidFile string) context.Context
		wantErr error
	}{
		{
			name: "earlier_deadline",
			ctx: func(t *testing.T, _ string) context.Context {
				ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
				t.Cleanup(cancel)
				return ctx
			},
			wantErr: context.DeadlineExceeded,
		},
		{
			name: "cancelled_mid_run",
			ctx: func(t *testing.T, pidFile string) context.Context {
				ctx, cancel := context.WithCancel(context.Background())
				t.Cleanup(cancel)
				// Cancel once the plugin is running (it has recorded its pid).
				// The fake creates the pid file before it writes the pid, so
				// wait for the content, not just for the file.
				go func() {
					for ctx.Err() == nil {
						if b, err := os.ReadFile(pidFile); err == nil && strings.TrimSpace(string(b)) != "" {
							cancel()
							return
						}
						time.Sleep(10 * time.Millisecond)
					}
				}()
				return ctx
			},
			wantErr: context.Canceled,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pidFile := filepath.Join(t.TempDir(), "pid")
			p, _ := fakeExec(t, "hang", "FAKE_PID_FILE="+pidFile) // Timeout: 5s
			start := time.Now()
			resp, err := p.Execute(tc.ctx(t, pidFile), fullRequest())
			if resp != nil || !errors.Is(err, tc.wantErr) {
				t.Fatalf("Execute(hang) = (%+v, %v), want (nil, %v)", resp, err, tc.wantErr)
			}
			if elapsed := time.Since(start); elapsed > 2*time.Second {
				t.Errorf("Execute(hang) took %s, want well under the 5s Timeout", elapsed)
			}
			b, readErr := os.ReadFile(pidFile)
			if readErr != nil {
				t.Fatalf("hang mode did not record its pid: %v", readErr)
			}
			// Signal 0 to pid 0 probes this test's own process group and
			// always succeeds, so a pid that does not parse must fail here.
			pid, convErr := strconv.Atoi(strings.TrimSpace(string(b)))
			if convErr != nil || pid <= 0 {
				t.Fatalf("invalid pid %q in pid file: %v", b, convErr)
			}
			if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
				t.Errorf("child %d still exists after ctx ended (kill 0 = %v)", pid, err)
			}
		})
	}
}

func TestExecPlugin_CancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	p, _ := fakeExec(t, "ok")
	if resp, err := p.Execute(ctx, fullRequest()); resp != nil || !errors.Is(err, context.Canceled) {
		t.Errorf("Execute(cancelled) = (%+v, %v), want (nil, Canceled)", resp, err)
	}
}

func TestExecPlugin_OrphanKilledOnNormalExit(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "orphan.pid")
	p, _ := fakeExec(t, "orphan", "FAKE_PID_FILE="+pidFile)
	resp, err := p.Execute(context.Background(), fullRequest())
	if err != nil || resp == nil || resp.Command != "fake-plugin-command" {
		t.Fatalf("Execute(orphan) = (%+v, %v), want canned command", resp, err)
	}
	b, readErr := os.ReadFile(pidFile)
	if readErr != nil {
		t.Fatalf("orphan mode did not record child pid: %v", readErr)
	}
	pid, convErr := strconv.Atoi(strings.TrimSpace(string(b)))
	if convErr != nil || pid <= 0 {
		t.Fatalf("invalid child pid %q: %v", b, convErr)
	}
	// SIGKILL to the process group and subreaper reaping are asynchronous once
	// the direct child has exited, so poll briefly for ESRCH.
	deadline := time.Now().Add(2 * time.Second)
	for {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("background helper pid %d survived Execute exit (kill 0 = %v)", pid, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

type cancelOnLogHandler struct {
	cancel context.CancelFunc
	logCapture
}

func (h *cancelOnLogHandler) Handle(ctx context.Context, r slog.Record) error {
	h.cancel()
	return h.logCapture.Handle(ctx, r)
}

func TestExecPlugin_CancelAfterExitDoesNotDiscardResponse(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	handler := &cancelOnLogHandler{cancel: cancel}
	p := &runner.RecoveryExecPlugin{
		Path:    fakeBinary(t),
		Timeout: 5 * time.Second,
		Env:     []string{"PATH=/usr/bin:/bin", "FAKE_MODE=stderr"},
		Logger:  slog.New(handler),
	}
	resp, err := p.Execute(ctx, fullRequest())
	if err != nil || resp == nil || resp.Command != "fake-plugin-command" {
		t.Fatalf("Execute() = (%+v, %v), want completed response preserved when ctx cancels after cmd.Run()", resp, err)
	}
}

func TestExecPlugin_UnknownResponseFieldsIgnored(t *testing.T) {
	// W1: adding fields does not bump schema_version.
	p, _ := fakeExec(t, "extra")
	resp, err := p.Execute(context.Background(), fullRequest())
	if err != nil || resp == nil || resp.Command != "fake-plugin-command" {
		t.Errorf("Execute(extra) = (%+v, %v), want the canned command", resp, err)
	}
}

func TestExecPlugin_NoShell(t *testing.T) {
	// W3: a shell metacharacter in a parameter arrives literally and runs
	// nothing.
	marker := filepath.Join(t.TempDir(), "pwned")
	p, _ := fakeExec(t, "echo")
	req := fullRequest()
	req.Parameters["note"] = "; touch " + marker + " #"
	resp, err := p.Execute(context.Background(), req)
	if err != nil {
		t.Fatalf("Execute() unexpected error: %v", err)
	}
	var echoed api.RecoveryPluginRequest
	if err := json.Unmarshal([]byte(resp.Command), &echoed); err != nil {
		t.Fatal(err)
	}
	if echoed.Parameters["note"] != req.Parameters["note"] {
		t.Errorf("parameter arrived as %q, want %q", echoed.Parameters["note"], req.Parameters["note"])
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("marker file exists: a shell interpreted the parameter")
	}
}

func TestExecPlugin_MinimalEnvironment(t *testing.T) {
	// W3: when Env is nil, the child gets PATH only and does not inherit the
	// engine's environment.
	t.Setenv("SECRET", "x")
	t.Setenv("FAKE_MODE", "error")
	p := &runner.RecoveryExecPlugin{
		Path:    fakeBinary(t),
		Args:    []string{"--dump-env"},
		Timeout: 5 * time.Second,
	}
	resp, err := p.Execute(context.Background(), fullRequest())
	if err != nil {
		t.Fatalf("Execute(default env) error: %v", err)
	}
	if want := "PATH=/usr/sbin:/usr/bin:/sbin:/bin"; resp.Command != want {
		t.Errorf("default child env = %q, want %q", resp.Command, want)
	}
	p, _ = fakeExec(t, "env")
	resp, err = p.Execute(context.Background(), fullRequest())
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(resp.Command, "\n") {
		if strings.HasPrefix(line, "SECRET=") {
			t.Errorf("SECRET leaked into the plugin environment: %q", resp.Command)
		}
	}
	if !strings.Contains(resp.Command, "FAKE_MODE=env") {
		t.Errorf("explicit Env not passed through: %q", resp.Command)
	}
}

func TestExecPlugin_StderrLoggedNotParsed(t *testing.T) {
	// W3: stderr noise does not disturb the response and shows up in the
	// engine log.
	p, logs := fakeExec(t, "stderr")
	resp, err := p.Execute(context.Background(), fullRequest())
	if err != nil || resp.Command != "fake-plugin-command" {
		t.Fatalf("Execute(stderr) = (%+v, %v), want success", resp, err)
	}
	if !strings.Contains(logs.all(), "noise on stderr") {
		t.Errorf("plugin stderr not in the engine log: %q", logs.all())
	}
}

// A3: argv is exactly [path] + Args, where Args is the action's
// recoveryActionRegistry[].args as given to the adapter. Nothing is implied
// (no default subcommand) and nothing from the request reaches argv.
func TestExecPlugin_InvocationHygiene(t *testing.T) {
	argv := func(t *testing.T, args []string, req *api.RecoveryPluginRequest) []string {
		t.Helper()
		p, _ := fakeExec(t, "argv")
		p.Args = args
		resp, err := p.Execute(context.Background(), req)
		if err != nil || resp == nil {
			t.Fatalf("Execute(argv) = (%+v, %v), want the argv echo", resp, err)
		}
		var got []string
		if err := json.Unmarshal([]byte(resp.Command), &got); err != nil {
			t.Fatalf("argv echo %q is not a JSON array: %v", resp.Command, err)
		}
		return got
	}
	// Args are passed verbatim and in order.
	if diff := cmp.Diff([]string{"execute", "--verbose"}, argv(t, []string{"execute", "--verbose"}, fullRequest())); diff != "" {
		t.Errorf("argv with Args (-want +got):\n%s", diff)
	}
	// No args: argv == [path], no implicit subcommand.
	if got := argv(t, nil, fullRequest()); len(got) != 0 {
		t.Errorf("argv with nil Args = %q, want none", got)
	}
	// Args are static: request content never reaches the command line.
	req := fullRequest()
	req.Context.Action = "x y"
	req.Parameters = map[string]string{"flag": "--inject"}
	if diff := cmp.Diff([]string{"execute"}, argv(t, []string{"execute"}, req)); diff != "" {
		t.Errorf("argv must not include request data (-want +got):\n%s", diff)
	}
}

// RecoveryPluginDirResolver resolves a plugin name to an RecoveryExecPlugin on <Dir>/<name> and
// rejects anything that is not an executable regular file under Dir, so the
// Recovery engine finds a misconfigured plugin at construction.
// A3: stdout above the cap is an error even if it would parse; a stderr flood
// is kept as a bounded tail in the log and does not affect the result.
func TestExecPlugin_OutputCaps(t *testing.T) {
	p, _ := fakeExec(t, "bigstdout")
	if resp, err := p.Execute(context.Background(), fullRequest()); err == nil || resp != nil || !strings.Contains(err.Error(), "exceeds") {
		t.Errorf("Execute(bigstdout) = (%+v, %v), want (nil, error mentioning the cap)", resp, err)
	}
	p, logs := fakeExec(t, "bigstderr")
	resp, err := p.Execute(context.Background(), fullRequest())
	if err != nil || resp == nil || resp.Command != "fake-plugin-command" {
		t.Fatalf("Execute(bigstderr) = (%+v, %v), want the canned command", resp, err)
	}
	if got := len(logs.all()); got == 0 || got > 1<<20+4096 {
		t.Errorf("stderr log size = %d bytes, want a non-empty tail of at most 1 MiB", got)
	}
	if !strings.Contains(logs.all(), "tail-marker") {
		t.Errorf("stderr log does not end with the plugin's last output (tail-marker)")
	}
}

func setupResolverDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	write := func(name string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"), mode); err != nil {
			t.Fatal(err)
		}
	}
	write("good", 0o755)
	write("not-exec", 0o644)
	if err := os.Mkdir(filepath.Join(dir, "a-dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func checkResolverValidRefs(t *testing.T, d *runner.RecoveryPluginDirResolver, dir string, logger *slog.Logger) {
	t.Helper()
	specArgs := []string{"execute", "--verbose"}
	got, err := d.Resolve(api.RecoveryPluginRef{Name: "good", Args: specArgs})
	if err != nil {
		t.Fatalf("Resolve(good) = %v", err)
	}
	ep, ok := got.(*runner.RecoveryExecPlugin)
	if !ok {
		t.Fatalf("Resolve(good) = %T, want *runner.RecoveryExecPlugin", got)
	}
	specArgs[0] = "mutated"
	want := &runner.RecoveryExecPlugin{Path: filepath.Join(dir, "good"), Args: []string{"execute", "--verbose"}, Timeout: 7 * time.Second, Env: []string{"A=1"}, Logger: logger}
	if diff := cmp.Diff(want, ep, cmp.Comparer(func(a, b *slog.Logger) bool { return a == b })); diff != "" {
		t.Errorf("Resolve(good) mismatch (-want +got):\n%s", diff)
	}
	// Two refs with the same name and different args are two adapters on the
	// same file; the unit of resolution is the action, not the plugin name.
	other, err := d.Resolve(api.RecoveryPluginRef{Name: "good"})
	if err != nil {
		t.Fatalf("Resolve(good, no args) = %v", err)
	}
	if other == got {
		t.Error("Resolve() returned the same adapter for two refs; want one per ref")
	}
	if oep := other.(*runner.RecoveryExecPlugin); oep.Path != ep.Path || len(oep.Args) != 0 {
		t.Errorf("Resolve(good, no args) = {Path: %q, Args: %q}, want same path and no args", oep.Path, oep.Args)
	}
}

func checkResolverRelativeDir(t *testing.T, dir string) {
	t.Helper()
	t.Chdir(dir)
	rel, err := (&runner.RecoveryPluginDirResolver{Dir: "."}).Resolve(api.RecoveryPluginRef{Name: "good"})
	if err != nil {
		t.Fatalf("Resolve(good) with Dir \".\" = %v", err)
	}
	got := rel.(*runner.RecoveryExecPlugin).Path
	if !filepath.IsAbs(got) {
		t.Errorf("Path = %q, want an absolute path", got)
	}
	if want := filepath.Join(dir, "good"); !samePath(t, got, want) {
		t.Errorf("Path = %q, want %q", got, want)
	}
}

func checkResolverErrors(t *testing.T, d *runner.RecoveryPluginDirResolver) {
	t.Helper()
	bad := []struct{ name, mention string }{
		{"missing", "not found"},
		{"not-exec", "not executable"},
		{"a-dir", "not a regular file"},
		{"", "empty"},
		{"sub/good", "not a path"},
		{`sub\good`, "not a path"},
		{".", "not a path"},
		{"..", "not a path"},
	}
	for _, tc := range bad {
		if p, err := d.Resolve(api.RecoveryPluginRef{Name: tc.name}); err == nil || p != nil || !strings.Contains(err.Error(), tc.mention) {
			t.Errorf("Resolve(%q) = (%v, %v), want (nil, error containing %q)", tc.name, p, err, tc.mention)
		}
	}
	var nilRes *runner.RecoveryPluginDirResolver
	if _, err := nilRes.Resolve(api.RecoveryPluginRef{Name: "good"}); err == nil {
		t.Error("nil runner.RecoveryPluginDirResolver.Resolve() = nil error, want error")
	}
	if _, err := (&runner.RecoveryPluginDirResolver{}).Resolve(api.RecoveryPluginRef{Name: "good"}); err == nil {
		t.Error("runner.RecoveryPluginDirResolver{}.Resolve() = nil error, want error for an empty Dir")
	}
}

func checkResolverExecutesFake(t *testing.T) {
	t.Helper()
	// A resolved plugin really runs: the fake binary resolved by name behaves
	// like one addressed by path.
	fakeDir := filepath.Dir(fakeBinary(t))
	p, err := (&runner.RecoveryPluginDirResolver{Dir: fakeDir, Timeout: 5 * time.Second, Env: []string{"PATH=/usr/bin:/bin", "FAKE_MODE=ok"}}).Resolve(api.RecoveryPluginRef{Name: filepath.Base(fakeBinary(t))})
	if err != nil {
		t.Fatalf("Resolve(fakeplugin) = %v", err)
	}
	if resp, err := p.Execute(context.Background(), fullRequest()); err != nil || resp == nil || resp.Command == "" {
		t.Errorf("resolved plugin Execute() = (%+v, %v), want a command", resp, err)
	}
}

func TestRecoveryPluginDirResolver(t *testing.T) {
	dir := setupResolverDir(t)
	logs := &logCapture{}
	logger := slog.New(logs)
	d := &runner.RecoveryPluginDirResolver{Dir: dir, Timeout: 7 * time.Second, Env: []string{"A=1"}, Logger: logger}

	checkResolverValidRefs(t, d, dir, logger)

	// A relative Dir yields an absolute Path. With Dir "." a plain Join would
	// give the bare name, which runner.Command would look up on $PATH instead
	// of running the file that was just checked.
	t.Run("relative dir gives absolute path", func(t *testing.T) {
		checkResolverRelativeDir(t, dir)
	})

	checkResolverErrors(t, d)
	checkResolverExecutesFake(t)
}

// samePath reports whether a and b name the same file once symlinks are
// resolved (t.TempDir and os.Getwd may differ by a symlinked component).
func samePath(t *testing.T, a, b string) bool {
	t.Helper()
	ra, err := filepath.EvalSymlinks(a)
	if err != nil {
		t.Fatalf("EvalSymlinks(%q) = %v", a, err)
	}
	rb, err := filepath.EvalSymlinks(b)
	if err != nil {
		t.Fatalf("EvalSymlinks(%q) = %v", b, err)
	}
	return ra == rb
}
