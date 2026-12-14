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

// Signal-handling tests for `execute`.
//
// The plugin installs no signal handler. A signal terminates it: it writes
// nothing further, and its exit status is the signal, not exit code 0 or 1.
// So these tests read the raw result and don't apply the output contract that
// runExecute checks.
//
// The plugin does no I/O and returns at once, so the only point at which a
// test can hold it is before stdin reaches EOF.

package e2etest

import (
	"bytes"
	"fmt"
	"syscall"
	"testing"
	"time"
)

// wantKilledBy checks that sig terminated the plugin, which means the plugin
// neither handled the signal nor exited with a code of its own.
func wantKilledBy(t *testing.T, r *result, sig syscall.Signal) {
	t.Helper()
	if r.signal != sig {
		t.Errorf("plugin was not terminated by signal %d: exit code = %d, signal = %d\n%s", sig, r.exitCode, r.signal, r)
	}
}

// wantGroupGone checks that no process of the plugin's process group
// survives.
func wantGroupGone(t *testing.T, p *process) {
	t.Helper()
	deadline := time.Now().Add(termGrace)
	for !p.groupGone() {
		if time.Now().After(deadline) {
			t.Errorf("a process of the plugin's process group is still alive %v after the signal", termGrace)
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// signals lists SIGKILL and SIGTERM, the two signals a caller is most likely
// to send.
var signals = []struct {
	name string
	sig  syscall.Signal
}{
	{name: "SIGKILL", sig: syscall.SIGKILL},
	{name: "SIGTERM", sig: syscall.SIGTERM},
}

// startBlockedOnStdin starts the plugin with half an envelope on stdin, which
// stays open, and waits until the plugin is blocked reading it.
func startBlockedOnStdin(t *testing.T) *process {
	t.Helper()
	inv := execute(reqNode[:len(reqNode)/2])
	inv.holdStdin = true
	p := startPlugin(t, inv)
	// Let the plugin start and block on stdin.
	time.Sleep(200 * time.Millisecond)
	if !p.running() {
		t.Fatalf("plugin exited before stdin reached EOF\nstdout: %.2000s\nstderr: %.4000s", p.stdout.Bytes(), p.stderr.Bytes())
	}
	return p
}

// TestSignalWhileRunning checks that SIGKILL or SIGTERM to the process group
// while the plugin is running ends the plugin by the signal, promptly, with
// empty stdout and no surviving process.
func TestSignalWhileRunning(t *testing.T) {
	t.Parallel()
	for _, tc := range signals {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := startBlockedOnStdin(t)

			p.signal(tc.sig)
			r := p.wait(termGrace)

			wantKilledBy(t, r, tc.sig)
			wantEmptyStdout(t, r)
			wantGroupGone(t, p)
		})
	}
}

// wantEmptyOrCompleteResponse checks that stdout is empty (the signal arrived
// before the plugin wrote its envelope) or holds exactly one complete
// response envelope with the command want. A signal must never leave a
// truncated document or an error envelope on stdout.
func wantEmptyOrCompleteResponse(t *testing.T, r *result, want string) {
	t.Helper()
	if len(bytes.TrimSpace(r.stdout)) == 0 {
		return
	}
	env, err := decodeEnvelope(r.stdout, 0, loadSchemas(t))
	if err != nil {
		t.Fatalf("stdout is neither empty nor one complete response envelope: %v\n%s", err, r)
	}
	if got := env.Response.Command; got != want {
		t.Errorf("response.command = %q, want %q", got, want)
	}
}

// TestSignalNeverLeavesPartialOutput checks that whenever a signal arrives,
// stdout ends up empty or holding exactly one complete envelope.
//
// The case is best-effort. The signal races the whole run of the plugin, and
// the test does not control where it lands. Each delay is repeated, and the
// test logs how many runs the signal killed before the envelope was written,
// how many it killed after, and how many had already exited, so a pass shows
// which of the three were exercised. None of them is required to occur.
// Unit tests separately verify that the envelope is written with a single
// write, which is what the guarantee rests on.
func TestSignalNeverLeavesPartialOutput(t *testing.T) {
	t.Parallel()
	const runsPerDelay = 25
	delays := []time.Duration{0, 200 * time.Microsecond, time.Millisecond, 2 * time.Millisecond, 5 * time.Millisecond, 20 * time.Millisecond}
	for _, tc := range signals {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// The runs of one signal are sequential, so the counters need no
			// lock.
			var killedEmpty, killedComplete, exitedFirst int
			for _, delay := range delays {
				for i := range runsPerDelay {
					// Each run is a subtest, so its plugin process is cleaned
					// up before the next run starts.
					t.Run(fmt.Sprintf("after_%dus/run_%d", delay.Microseconds(), i), func(t *testing.T) {
						p := startPlugin(t, execute(reqNode))
						time.Sleep(delay)

						p.signal(tc.sig)
						r := p.wait(termGrace)

						wantEmptyOrCompleteResponse(t, r, ctxCommand)
						switch {
						case r.signal == 0:
							exitedFirst++
							if r.exitCode != 0 {
								t.Errorf("plugin exited before the signal with exit code %d, want 0\n%s", r.exitCode, r)
							}
						case len(bytes.TrimSpace(r.stdout)) == 0:
							killedEmpty++
							wantKilledBy(t, r, tc.sig)
						default:
							killedComplete++
							wantKilledBy(t, r, tc.sig)
						}
					})
				}
			}
			t.Logf("killed before the envelope: %d, killed after the envelope: %d, exited before the signal: %d", killedEmpty, killedComplete, exitedFirst)
		})
	}
}
