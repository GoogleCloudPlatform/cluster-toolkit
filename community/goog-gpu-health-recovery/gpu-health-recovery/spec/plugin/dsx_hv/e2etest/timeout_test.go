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

//go:build linux

// Process group termination and hanging subprocess behavior tests.
// The plugin keeps no internal timeout; the Detection Engine enforces the run
// timeout by signaling the plugin's process group.

package runnertest

import (
	"os/exec"
	"syscall"
	"testing"
	"time"

	"community/goog-gpu-health-recovery/gpu-health-recovery/spec/plugin/dsx_hv/e2etest/hvscenario"
)

// killGracePeriod is the engine's grace period between SIGTERM and SIGKILL
// (Detection plugin contract), and bounds how long processes may take to exit after them.
const killGracePeriod = 2 * time.Second

// engineTerminate stops the plugin's process group the way the engine does on
// timeout (Detection plugin contract): SIGTERM, then SIGKILL after killGracePeriod. The
// SIGKILL timer is stopped when the test ends, so it never fires at a process
// group whose ID has been reused by then.
func engineTerminate(t testing.TB, pgid int) {
	_ = syscall.Kill(-pgid, syscall.SIGTERM)
	timer := time.AfterFunc(killGracePeriod, func() { _ = syscall.Kill(-pgid, syscall.SIGKILL) })
	t.Cleanup(func() { timer.Stop() })
}

// wantNoVerdictAfterTerm checks what a plugin stopped by engineTerminate may
// write. The engine ignores output written during the grace period (Detection
// plugin contract), so any exit is accepted, but stdout must not carry a verdict: it is
// either empty or an error envelope whose raw_output.node_verdict is null,
// never a response body, a partial verdict, or an earlier attempt's verdict.
func wantNoVerdictAfterTerm(t testing.TB, r *result) {
	t.Helper()
	if len(r.stdout) == 0 {
		return
	}
	v, err := decodeAny(r.stdout)
	if err == nil {
		err = loadSchemas(t).response.Validate(v)
	}
	if err != nil {
		t.Errorf("stdout after SIGTERM is neither empty nor a response envelope: %v\n%s", err, r)
		return
	}
	var env envelope
	if err := decodeStrict(r.stdout, &env); err != nil {
		t.Errorf("decode response envelope: %v\n%s", err, r)
		return
	}
	if env.Error == nil {
		t.Errorf("stdout after SIGTERM holds a response body, want empty stdout or an error body\n%s", r)
		return
	}
	if nv := parseRawOutput(t, env.Error.RawOutput).NodeVerdict; string(nv) != "null" {
		t.Errorf("error envelope after SIGTERM carries a node_verdict, want null (never an earlier attempt's verdict): %.500s", nv)
	}
}

// waitForCall waits until the fake has recorded at least minCalls of kind.
func waitForCall(t testing.TB, f *fakeHV, kind string, d time.Duration) hvscenario.Call {
	t.Helper()
	return waitForCalls(t, f, kind, 1, d)[0]
}

// waitForCalls waits until the fake has recorded at least minCalls of kind.
func waitForCalls(t testing.TB, f *fakeHV, kind string, minCalls int, d time.Duration) []hvscenario.Call {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cs := f.callsOf(kind); len(cs) >= minCalls {
			return cs
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("health-validation %s did not reach %d call(s) within %v", kind, minCalls, d)
	return nil
}

// TestProcessGroupTermination verifies that the plugin spawns
// health-validation in its inherited process group (never a separate child
// PGID). When the caller sends SIGTERM (then SIGKILL after 2 s) to the
// plugin's process group, the plugin, health-validation, and any grandchildren
// terminate, including a health-validation that ignores SIGTERM and only goes
// away on SIGKILL. Any exit is accepted; stdout carries no verdict.
func TestProcessGroupTermination(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		ignoreSIGTERM bool
	}{
		{"hv dies on SIGTERM", false},
		{"hv ignores SIGTERM", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := installFakeHV(t, "")
			f.attempts(hvscenario.Behavior{Hang: true, Grandchild: true, IgnoreSIGTERM: tc.ignoreSIGTERM})
			var runCall hvscenario.Call
			r := runPlugin(t, runOpts{
				stdin:      request(),
				hv:         f,
				terminated: true,
				limit:      20 * time.Second,
				onStart: func(cmd *exec.Cmd) {
					runCall = waitForCall(t, f, hvscenario.KindRun, 10*time.Second)
					engineTerminate(t, cmd.Process.Pid)
				},
			})
			// health-validation must inherit the plugin's PGID.
			if runCall.PGID != r.pid {
				t.Errorf("health-validation PGID = %d, want plugin PGID %d", runCall.PGID, r.pid)
			}
			wantNoVerdictAfterTerm(t, r)
			// No health-validation process or grandchild may survive the
			// process-group kill. The plugin may exit on SIGTERM before the
			// SIGKILL that stops a health-validation ignoring SIGTERM, so allow
			// for the whole grace period plus the time to exit.
			wantNoOrphans(t, f, 2*killGracePeriod)
			_ = syscall.Kill(-r.pid, syscall.SIGKILL)
		})
	}
}

// noInternalTimeoutDelay is how long health-validation takes in
// TestNoInternalTimeout. The test assumes a spec timeoutSec of 30 s and runs
// health-validation for just under it, so a plugin-side deadline that would
// fire before such an engine timeout is caught.
const noInternalTimeoutDelay = 25 * time.Second

// TestNoInternalTimeout verifies that the plugin keeps no internal timeout or
// time budget: a health-validation run that takes 25 s and then returns a
// clean verdict gives a normal response after one run, with no retry.
func TestNoInternalTimeout(t *testing.T) {
	skipIfShort(t)
	t.Parallel()
	f := installFakeHV(t, "")
	slow := f.out(readTestdata(t, cleanFixture), 0)
	slow.DelayMs = int(noInternalTimeoutDelay / time.Millisecond)
	f.attempts(slow)
	// The default limit (90 s) lets a plugin with an internal timeout finish
	// its retries, so it fails below rather than on the limit.
	r := runPlugin(t, runOpts{stdin: request(), hv: f})
	wantResponse(t, r)
	f.wantRuns(t, 1)
	if r.elapsed < noInternalTimeoutDelay {
		t.Errorf("plugin returned after %v, want at least %v (it must wait for health-validation)", r.elapsed, noInternalTimeoutDelay)
	}
}

// TestVersionCall verifies that `version --short` trims surrounding
// whitespace, and if `version --short` fails (exits non-zero or is killed by a
// signal) while `health-validation run` succeeds, the plugin returns a
// response with tool_info.binary_version == "" (exit 0).
func TestVersionCall(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		version hvscenario.Behavior
		want    string
	}{
		{"trailing newline trimmed", hvscenario.Behavior{Stdout: "health-validation v0.3.2\n"}, "health-validation v0.3.2"},
		{"no trailing newline", hvscenario.Behavior{Stdout: "v0.3.2"}, "v0.3.2"},
		{"surrounding whitespace trimmed", hvscenario.Behavior{Stdout: "  v0.3.2 \r\n"}, "v0.3.2"},
		{"non-zero exit", hvscenario.Behavior{Stdout: "v0.3.2\n", ExitCode: 3}, ""},
		{"empty output", hvscenario.Behavior{Stdout: ""}, ""},
		{"killed by signal", hvscenario.Behavior{Stdout: "v0.3.2\n", Signal: "SIGKILL"}, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := installFakeHV(t, "")
			f.setScenario(hvscenario.Scenario{Version: tc.version, Attempts: []hvscenario.Behavior{f.out(readTestdata(t, cleanFixture), 0)}})
			r := runPlugin(t, runOpts{stdin: request(), hv: f})
			wantResponse(t, r)
			f.wantRuns(t, 1)
			if r.raw.ToolInfo.BinaryVersion != tc.want {
				t.Errorf("binary_version = %q, want %q", r.raw.ToolInfo.BinaryVersion, tc.want)
			}
			wantNoOrphans(t, f, 500*time.Millisecond)
		})
	}
}

// TestContextCancellation documents that context cancellation inside the
// plugin's command runner is covered by in-process unit tests rather than
// these black-box binary tests. The externally visible process-group
// termination is covered by TestProcessGroupTermination.
func TestContextCancellation(t *testing.T) {
	t.Skip("context cancellation requires the in-process runner seam; process-group termination is covered end-to-end by TestProcessGroupTermination")
}
