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

// Signal handling tests.
//
// The plugin installs no signal handler. A signal terminates it: it writes
// nothing further, and its exit status is the signal, not exit code 0 or 1.
// So these tests read the raw result and don't apply the output contract that
// runPlugin checks.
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

// signals holds the two signals a caller is most likely to send: SIGKILL and
// SIGTERM.
var signals = []struct {
	name string
	sig  syscall.Signal
}{
	{name: "SIGKILL", sig: syscall.SIGKILL},
	{name: "SIGTERM", sig: syscall.SIGTERM},
}

// TestSignalWhileRunning checks that sending SIGKILL or SIGTERM to the process
// group while the plugin is running terminates the plugin promptly by that
// signal, with empty stdout and no surviving process.
func TestSignalWhileRunning(t *testing.T) {
	t.Parallel()
	for _, tc := range signals {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// Half an envelope on a stdin that stays open blocks the plugin.
			inv := run(reqCanonical[:len(reqCanonical)/2])
			inv.holdStdin = true
			p := startPlugin(t, inv)
			<-p.written
			time.Sleep(200 * time.Millisecond)
			if !p.running() {
				t.Fatalf("plugin exited before stdin reached EOF\nstdout: %.2000s\nstderr: %.4000s", p.stdout.Bytes(), p.stderr.Bytes())
			}

			p.signal(tc.sig)
			r := p.wait(termGrace)

			if r.signal != tc.sig {
				t.Errorf("plugin was not terminated by signal %d: exit code = %d, signal = %d\n%s", tc.sig, r.exitCode, r.signal, r)
			}
			if len(r.stdout) != 0 {
				t.Errorf("stdout is not empty after signal %d\n%s", tc.sig, r)
			}
			deadline := time.Now().Add(termGrace)
			for !p.groupGone() {
				if time.Now().After(deadline) {
					t.Errorf("a process of the plugin's process group is still alive %v after signal %d", termGrace, tc.sig)
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
		})
	}
}

// TestSignalNeverLeavesPartialOutput checks that whenever a signal arrives,
// stdout ends up either empty or holding exactly one complete response
// envelope. A signal must never leave a truncated document or an error
// envelope there.
//
// This test is best-effort: the signal races the whole run of the plugin, and
// the test does not control where it lands. Each delay is repeated, and the
// test logs how many runs the signal killed before the envelope was written,
// how many it killed after, and how many had already exited, so a pass shows
// which of the three were exercised. None of them is required to occur.
// Unit tests check that the envelope is written in a single Write call, which
// is what the guarantee rests on.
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
					t.Run(fmt.Sprintf("after_%dus_run_%d", delay.Microseconds(), i), func(t *testing.T) {
						p := startPlugin(t, run(reqCanonical))
						time.Sleep(delay)

						// No signal is sent if the plugin has already exited
						// (see process.signal); the run then counts as
						// exitedFirst.
						p.signal(tc.sig)
						r := p.wait(termGrace)

						empty := len(bytes.TrimSpace(r.stdout)) == 0
						if !empty {
							if _, err := decodeEnvelope(r.stdout, 0, loadSchemas(t)); err != nil {
								t.Fatalf("stdout after signal %d is neither empty nor one complete response envelope: %v\n%s", tc.sig, err, r)
							}
						}
						switch {
						case r.signal == 0:
							exitedFirst++
							if r.exitCode != 0 || empty {
								t.Errorf("plugin exited before signal %d with exit code %d and empty stdout = %t, want exit code 0 and a response envelope\n%s", tc.sig, r.exitCode, empty, r)
							}
						case r.signal != tc.sig:
							t.Errorf("plugin was terminated by signal %d, want signal %d\n%s", r.signal, tc.sig, r)
						case empty:
							killedEmpty++
						default:
							killedComplete++
						}
					})
				}
			}
			t.Logf("killed before the envelope: %d, killed after the envelope: %d, exited before the signal: %d", killedEmpty, killedComplete, exitedFirst)
		})
	}
}
