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

// Tests for signal handling and blocked pipes.
//
// The plugin installs no signal handler. A signal terminates it: it writes
// nothing further, and its exit status is the signal, not exit code 0 or 1.
// So these tests read the raw result and don't apply the output contract
// that runPlugin checks.
//
// Each case runs with SIGTERM, which an external caller sends, and with
// SIGKILL, which the engine sends to the process group when its timeout
// expires.

package e2etest

import (
	"bytes"
	"fmt"
	"os"
	"syscall"
	"testing"
	"time"
)

// terminatingSignals are the signals the tests stop the plugin with.
var terminatingSignals = []struct {
	name string
	sig  syscall.Signal
}{
	{name: "SIGTERM", sig: syscall.SIGTERM},
	{name: "SIGKILL", sig: syscall.SIGKILL},
}

// wantKilledBy checks that sig terminated the plugin, which means the plugin
// neither handled the signal nor exited with a code of its own.
func wantKilledBy(t *testing.T, r *result, sig syscall.Signal) {
	t.Helper()
	if r.signal != sig {
		t.Errorf("plugin was not terminated by signal %d: exit code = %d, signal = %d\n%s", sig, r.exitCode, r.signal, r)
	}
}

// wantEmptyStdout checks that the plugin wrote nothing to stdout.
func wantEmptyStdout(t *testing.T, r *result) {
	t.Helper()
	if len(r.stdout) != 0 {
		t.Errorf("stdout is not empty\n%s", r)
	}
}

// wantEmptyOrResponse checks stdout after a signal that raced the plugin's
// own exit: it is empty, or it holds the one complete response envelope the
// plugin had already written. A signal never makes the plugin write an error
// envelope or a truncated document. It reports whether stdout holds a
// response, which is then parsed into r.
func wantEmptyOrResponse(t *testing.T, r *result) bool {
	t.Helper()
	if len(bytes.TrimSpace(r.stdout)) == 0 {
		return false
	}
	command, _, _, isError, err := decodeEnvelope(r.stdout, loadResponseSchema(t))
	if err != nil {
		t.Errorf("stdout is neither empty nor one complete envelope: %v\n%s", err, r)
		return false
	}
	if isError {
		t.Errorf("stdout holds an error envelope, want nothing or the response\n%s", r)
		return false
	}
	r.command = command
	if r.cmd, err = parseCommand(command); err != nil {
		t.Errorf("command: %v\n%s", err, r)
		return false
	}
	return true
}

// TestStdinNeverClosed checks that the plugin reads stdin to EOF before it
// does anything, so with stdin held open it writes neither output nor a
// tarball. A signal then terminates it promptly with empty stdout.
func TestStdinNeverClosed(t *testing.T) {
	t.Parallel()
	// How long the plugin is given to wrongly act on a request without EOF.
	const settle = time.Second
	for _, tc := range terminatingSignals {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			log := defaultJourneyLog(t)
			p := startPlugin(t, invocation{stdin: envelope(t, canonicalRequest(log.dir)), holdStdin: true})

			time.Sleep(settle)
			if !p.running() {
				t.Fatalf("plugin exited before stdin reached EOF\nstdout: %.2000s\nstderr: %.4000s", p.stdout.Bytes(), p.stderr.Bytes())
			}
			log.wantUntouched(t)

			p.signal(tc.sig)
			r := p.wait(termGrace)

			wantKilledBy(t, r, tc.sig)
			wantEmptyStdout(t, r)
			wantNoStackTrace(t, "stderr", r.stderr)
			log.wantUntouched(t)
		})
	}
}

// TestStdoutClosed checks that when nobody reads stdout, the plugin still
// exits promptly and without a stack trace.
func TestStdoutClosed(t *testing.T) {
	t.Parallel()

	r := startPlugin(t, invocation{stdin: envelope(t, requestWithoutLog()), closedStdout: true}).wait(termGrace)

	if r.signal != 0 && r.signal != syscall.SIGPIPE {
		t.Errorf("signal = %d, want 0 or SIGPIPE\n%s", r.signal, r)
	}
	if r.signal == 0 && r.exitCode != 0 && r.exitCode != 1 {
		t.Errorf("exit code = %d, want 0 or 1\n%s", r.exitCode, r)
	}
	wantNoStackTrace(t, "stderr", r.stderr)
}

// TestSignalNeverLeavesPartialOutput checks that whenever SIGTERM or SIGKILL
// arrives, it terminates the plugin; stdout ends up empty or holding one
// complete response envelope, and the tarball path holds nothing or one
// complete tarball. The tarball is renamed into place, so a plugin killed
// while it packages a large journey log can leave its temporary file behind,
// but never a truncated <journey_log_dir>.tar.gz.
func TestSignalNeverLeavesPartialOutput(t *testing.T) {
	t.Parallel()

	// 24 MiB that gzip can't shrink to nothing, so packaging takes long
	// enough for the signal to land before, during and after it.
	files := make(map[string]string)
	chunk := bytes.Repeat([]byte("0123456789abcdef-journey-log-line\n"), 8<<20/34)
	for i := 0; i < 3; i++ {
		// Vary the content, so the files don't compress to the same bytes.
		files[fmt.Sprintf("history-%d.log", i)] = fmt.Sprintf("file %d\n", i) + string(chunk)
	}
	delays := []time.Duration{0, time.Millisecond, 5 * time.Millisecond, 20 * time.Millisecond, 50 * time.Millisecond, 150 * time.Millisecond}

	for _, tc := range terminatingSignals {
		t.Run(tc.name+"/before_request_is_read", func(t *testing.T) {
			t.Parallel()
			p := startPlugin(t, invocation{stdin: `{"schema_version":"v1",`, holdStdin: true})
			// Let the plugin start and block on stdin.
			time.Sleep(200 * time.Millisecond)

			p.signal(tc.sig)
			r := p.wait(termGrace)

			wantKilledBy(t, r, tc.sig)
			wantEmptyStdout(t, r)
			wantNoStackTrace(t, "stderr", r.stderr)
		})

		// The signal races the plugin. Either the signal terminates the
		// plugin, before or after it wrote the response, or the plugin had
		// already exited with the response.
		for _, delay := range delays {
			t.Run(fmt.Sprintf("%s/while_packaging_%dms", tc.name, delay.Milliseconds()), func(t *testing.T) {
				t.Parallel()
				log := newJourneyLog(t, files)
				p := startPlugin(t, invocation{stdin: envelope(t, canonicalRequest(log.dir))})
				time.Sleep(delay)

				p.signal(tc.sig)
				r := p.wait(termGrace)

				wantNoStackTrace(t, "stderr", r.stderr)
				hasResponse := wantEmptyOrResponse(t, r)
				if r.signal != 0 {
					wantKilledBy(t, r, tc.sig)
				} else if r.exitCode != 0 || !hasResponse {
					t.Errorf("plugin exited before the signal with exit code %d, want 0 and a response\n%s", r.exitCode, r)
				}
				if _, err := os.Lstat(log.tarball); err == nil {
					// The tarball exists, so it must be complete.
					log.wantTarballMatchesDir(t)
				} else if hasResponse {
					t.Errorf("plugin returned a command, but %s doesn't exist\n%s", log.tarball, r)
				}
				// The journey log directory itself is never changed.
				for path, desc := range snapshotTree(t, log.dir) {
					if log.before[path] != desc {
						t.Errorf("plugin changed %s: before %s, after %s", path, log.before[path], desc)
					}
				}
			})
		}
	}
}
