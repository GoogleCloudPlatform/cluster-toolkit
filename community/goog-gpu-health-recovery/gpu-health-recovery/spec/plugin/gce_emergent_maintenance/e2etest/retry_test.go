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

// Retry and error recovery tests for `check`.
//
// Related cases covered in other files:
//   - clean first attempt: TestCheckValidRequest;
//   - 503 "no notifications" is not retried:
//     TestNoNotificationsIsNone/http_503;
//   - unparsable 200 payload exhausts retries:
//     TestUnrecognizedMaintenanceStatus/UNKNOWN;
//   - slow-drip body timeout:
//     TestPerRequestTimeoutTriggersRetry/slow_drip_body.
//
// The plugin retries file reads in-process, so file-mode retry tests observe
// retries through the per-attempt failure reasons on stderr
// (wantFileRetries).

package e2etest

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"community/goog-gpu-health-recovery/gpu-health-recovery/spec/plugin/gce_emergent_maintenance/e2etest/fakemds"
)

// wantStderrContains checks that the plugin's stderr contains each of subs.
// stderr is free-form except for two required contents: the failure reason of
// every attempt that is retried, and the name of every ignored params key.
func wantStderrContains(t *testing.T, r *result, subs ...string) {
	t.Helper()
	for _, sub := range subs {
		if !bytes.Contains(r.stderr, []byte(sub)) {
			t.Errorf("stderr doesn't contain %q\nstderr: %.4000s", sub, r.stderr)
		}
	}
}

// TestRetryRecoversOnSecondAttempt checks that a transient HTTP 500 is retried
// and stderr contains its reason.
func TestRetryRecoversOnSecondAttempt(t *testing.T) {
	t.Parallel()
	mds := startMDS(t,
		fakemds.Step{Status: 500},
		fakemds.Step{Body: t1EmergentPending},
	)

	r := runPlugin(t, checkMDS(mds, reqValidMDS))

	wantValues(t, r, t1Values)
	wantRequests(t, mds, 2)
	wantStderrContains(t, r, "returned HTTP 500")
}

// TestRetryRecoversOnThirdAttempt checks that an HTTP error and then an
// unparsable payload are both retried, and stderr contains the reason of
// each failed attempt.
func TestRetryRecoversOnThirdAttempt(t *testing.T) {
	t.Parallel()
	mds := startMDS(t,
		fakemds.Step{Status: 503},
		fakemds.Step{Body: `{bad`},
		fakemds.Step{Body: t1EmergentPending},
	)

	r := runPlugin(t, checkMDS(mds, reqValidMDS))

	wantValues(t, r, t1Values)
	wantRequests(t, mds, 3)
	wantStderrContains(t, r, "returned HTTP 503", "parsing upcoming-maintenance payload: ")
}

// TestPersistentHTTPErrorExhaustsRetries checks that a non-200 response on
// every attempt ends in a TestPluginError after exactly three requests. That
// includes a 503 whose body is not the "no notifications" JSON.
func TestPersistentHTTPErrorExhaustsRetries(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		status int
		body   string
	}{
		{name: "http_404", status: 404},
		{name: "http_500", status: 500},
		{name: "http_503_plain_text", status: 503, body: "Service Unavailable"},
		{name: "http_503_other_error_json", status: 503, body: `{"error":"backend unavailable"}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r, mds := runMDSBody(t, tc.status, tc.body)

			wantReasonContains(t, r, fmt.Sprintf("returned HTTP %d", tc.status))
			wantRequests(t, mds, maxAttempts)
		})
	}
}

// TestNetworkErrorRecovers checks that a reset connection and a response cut
// off mid-body are retried, and the third attempt succeeds.
//
// A port can't refuse one connection and accept the next on cue from outside
// the process, so "connection refused" is not part of this sequence.
// TestNetworkErrorExhaustsRetries covers a port that refuses every attempt.
func TestNetworkErrorRecovers(t *testing.T) {
	t.Parallel()
	mds := startMDS(t,
		fakemds.Step{Fault: fakemds.Reset},
		fakemds.Step{Fault: fakemds.TruncateBody, Body: t1EmergentPending},
		fakemds.Step{Body: t1EmergentPending},
	)

	r := runPlugin(t, checkMDS(mds, reqValidMDS))

	wantValues(t, r, t1Values)
	wantRequests(t, mds, 3)
	const prefix = "querying upcoming-maintenance from mds:"
	if n := bytes.Count(r.stderr, []byte(prefix)); n < 2 {
		t.Errorf("stderr contains %q %d times, want at least 2 (one per retried network failure)\nstderr: %.4000s", prefix, n, r.stderr)
	}
}

// TestNetworkErrorExhaustsRetries checks that when all three attempts fail
// with a network error, the plugin returns a TestPluginError and raw_output
// is the empty "mds" wrapper when no attempt produced a body.
//
// Nothing listens on the refusing port, so the connection_refused case can't
// count the attempts.
func TestNetworkErrorExhaustsRetries(t *testing.T) {
	t.Parallel()
	t.Run("connection_reset", func(t *testing.T) {
		t.Parallel()
		mds := startMDS(t, fakemds.Step{Fault: fakemds.Reset})

		r := runPlugin(t, checkMDS(mds, reqValidMDS))

		wantReasonContains(t, r, "querying upcoming-maintenance from mds:")
		wantRequests(t, mds, maxAttempts)
		wantRawOutput(t, r, "mds", "")
	})
	t.Run("eof_mid_body", func(t *testing.T) {
		t.Parallel()
		mds := startMDS(t, fakemds.Step{Fault: fakemds.TruncateBody, Body: t1EmergentPending})

		r := runPlugin(t, checkMDS(mds, reqValidMDS))

		wantReasonContains(t, r, "querying upcoming-maintenance from mds:")
		wantRequests(t, mds, maxAttempts)
		wantRawOutput(t, r, "mds", "")
	})
	t.Run("connection_refused", func(t *testing.T) {
		t.Parallel()

		r := runPlugin(t, invocation{
			args:   []string{"check"},
			stdin:  reqValidMDS,
			config: map[string]string{metadataHostKey: refusingAddr(t)},
		})

		wantReasonContains(t, r, "querying upcoming-maintenance from mds:")
		wantRawOutput(t, r, "mds", "")
	})
}

// TestFinalAttemptIsReported checks that the TestPluginError describes the
// last attempt, raw_output carries the last attempt's body, and stderr carries
// the earlier retried attempts' reasons.
func TestFinalAttemptIsReported(t *testing.T) {
	t.Parallel()
	mds := startMDS(t,
		fakemds.Step{Status: 500, Body: "err1"},
		fakemds.Step{Status: 200, Body: "{bad_json}"},
		fakemds.Step{Status: 404, Body: "not_found"},
	)

	r := runPlugin(t, checkMDS(mds, reqValidMDS))

	e := wantError(t, r)
	wantReasonContains(t, r, "returned HTTP 404")
	for _, earlier := range []string{"HTTP 500", "parsing upcoming-maintenance payload"} {
		if strings.Contains(e.Reason, earlier) {
			t.Errorf("reason = %q, want final attempt only (not %q)", e.Reason, earlier)
		}
	}
	wantStderrContains(t, r, "returned HTTP 500", "parsing upcoming-maintenance payload: ")
	wantRawOutput(t, r, "mds", "not_found")
	wantRequests(t, mds, maxAttempts)
}

// TestRetriesAreImmediate checks that there is no backoff between attempts.
//
// The three requests must arrive within noBackoffWindow of each other, which
// leaves room for a loaded test machine and still catches any backoff of a
// second or more.
func TestRetriesAreImmediate(t *testing.T) {
	t.Parallel()
	const noBackoffWindow = 2 * time.Second
	mds := startMDS(t, fakemds.Step{Status: 500})

	r := runPlugin(t, checkMDS(mds, reqValidMDS))

	wantError(t, r)
	reqs := mds.Requests()
	if len(reqs) != maxAttempts {
		t.Fatalf("fake MDS received %d requests, want %d", len(reqs), maxAttempts)
	}
	if spread := reqs[maxAttempts-1].Time.Sub(reqs[0].Time); spread > noBackoffWindow {
		t.Errorf("attempts 1 to %d arrived over %v, want within %v (no backoff)", maxAttempts, spread, noBackoffWindow)
	}
}

// TestFileModeMissingFile checks that an em_file_path that doesn't exist is
// retried and ends in a TestPluginError that names the path and the OS error.
func TestFileModeMissingFile(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "missing.json")

	r := runFile(t, path)

	wantReasonContains(t, r, "reading em_file_path", path, "no such file or directory")
	wantRawOutput(t, r, "file", "")
	wantFileRetries(t, r)
}

// TestFileModeUnusableFile checks that an em_file_path that isn't a readable
// regular file of at most 1 MiB is retried and ends in a TestPluginError. A
// path that can't be read as a regular file is a read error; a regular file
// larger than 1 MiB was read, so it is unparsable, like an oversized mds
// response body. The plugin must not block on a FIFO or read without bound; if
// it does, runPlugin's deadline fails the test.
func TestFileModeUnusableFile(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		path func(t *testing.T) string
		// wantReason is text the TestPluginError reason must contain.
		wantReason string
	}{
		{
			name:       "directory",
			path:       func(t *testing.T) string { return t.TempDir() },
			wantReason: "reading em_file_path",
		},
		{
			name:       "unreadable",
			wantReason: "reading em_file_path",
			path: func(t *testing.T) string {
				if os.Geteuid() == 0 {
					t.Skip("root can read a mode 0000 file")
				}
				path := writeEMFile(t, fileWrapper(t1EmergentPending))
				if err := os.Chmod(path, 0o000); err != nil {
					t.Fatalf("chmod %s: %v", path, err)
				}
				return path
			},
		},
		{
			name:       "broken_symlink",
			wantReason: "reading em_file_path",
			path: func(t *testing.T) string {
				dir := t.TempDir()
				path := filepath.Join(dir, "em.json")
				if err := os.Symlink(filepath.Join(dir, "gone.json"), path); err != nil {
					t.Fatalf("symlink %s: %v", path, err)
				}
				return path
			},
		},
		{
			name:       "fifo_without_writer",
			wantReason: "reading em_file_path",
			path: func(t *testing.T) string {
				path := filepath.Join(t.TempDir(), "em.json")
				if err := syscall.Mkfifo(path, 0o644); err != nil {
					t.Fatalf("mkfifo %s: %v", path, err)
				}
				return path
			},
		},
		{
			name:       "dev_zero",
			path:       func(*testing.T) string { return "/dev/zero" },
			wantReason: "reading em_file_path",
		},
		{
			// Exact boundary: 1 MiB + 1 byte. A valid wrapper followed by
			// whitespace so a plugin with an off-by-one limit (e.g. > 1 MiB + 1)
			// or no size limit would parse it and report pending emergent
			// maintenance.
			name:       "larger_than_1MiB",
			wantReason: "parsing upcoming-maintenance payload: ",
			path: func(t *testing.T) string {
				wrapper := fileWrapper(t1EmergentPending)
				return writeEMFile(t, wrapper+strings.Repeat(" ", (1<<20)+1-len(wrapper)))
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := tc.path(t)

			r := runFile(t, path)

			wantReasonContains(t, r, tc.wantReason)
			wantRawOutput(t, r, "file", "")
			wantFileRetries(t, r)
		})
	}
}

// TestFileModeExact1MiBAccepted checks the inclusive lower side of the 1 MiB
// file size cap: a regular file of exactly 1 MiB is accepted.
func TestFileModeExact1MiBAccepted(t *testing.T) {
	t.Parallel()
	wrapper := fileWrapper(t1EmergentPending)
	content := wrapper + strings.Repeat(" ", (1<<20)-len(wrapper))

	r := runFileContent(t, content)

	wantValues(t, r, t1Values)
	wantSource(t, r, "file")
}
