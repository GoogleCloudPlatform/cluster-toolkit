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

// Timeout and process-group signal tests for `check`.
//
// The per-request timeout tests wait out the real 5s per-request timeout.
//
// The plugin installs no signal handler. SIGTERM terminates it: it writes
// nothing further, and its exit status is the signal, not exit code 0 or 1.
// So these tests read the raw result and don't apply the output contract that
// runPlugin checks.

package e2etest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"syscall"
	"testing"
	"time"

	"community/goog-gpu-health-recovery/gpu-health-recovery/spec/plugin/gce_emergent_maintenance/e2etest/fakemds"
)

const (
	// A request that follows a timed-out attempt arrives one 5s per-request
	// timeout after it. The bounds leave room for a loaded test machine.
	minTimeoutGap = 4500 * time.Millisecond
	maxTimeoutGap = 8 * time.Second
)

// timeoutReasonRE matches a reason that identifies a timeout. The exact Go
// error text is not pinned, so this accepts the usual wordings.
var timeoutReasonRE = regexp.MustCompile(`(?i)timeout|timed out|deadline exceeded`)

// wantTimeoutGaps checks that each request to the fake MDS arrived about one
// per-request timeout after the previous one.
func wantTimeoutGaps(t *testing.T, mds *fakemds.Server) {
	t.Helper()
	reqs := mds.Requests()
	for i := 1; i < len(reqs); i++ {
		if gap := reqs[i].Time.Sub(reqs[i-1].Time); gap < minTimeoutGap || gap > maxTimeoutGap {
			t.Errorf("attempt %d arrived %v after attempt %d, want about 5s (between %v and %v)", i+1, gap, i, minTimeoutGap, maxTimeoutGap)
		}
	}
}

// wantEmptyOrValidResponse checks that stdout is either empty (the signal
// arrived before the plugin wrote its response) or a complete, schema-valid
// response envelope with the expected measurement values. A signal must never
// cause the plugin to emit a truncated document or a TestPluginError on
// stdout.
func wantEmptyOrValidResponse(t *testing.T, r *result, want map[string]any) {
	t.Helper()
	doc := bytes.TrimSpace(r.stdout)
	if len(doc) == 0 {
		return
	}
	if doc[0] != '{' || !json.Valid(doc) {
		t.Errorf("stdout is neither empty nor one complete JSON object\n%s", r)
		return
	}
	var v any
	if err := json.Unmarshal(doc, &v); err != nil {
		t.Fatalf("decode stdout: %v\n%s", err, r)
	}
	s := loadSchemas(t)
	if err := s.response.Validate(v); err != nil {
		t.Fatalf("stdout is not a valid response envelope: %v\n%s", err, r)
	}
	var env envelope
	if err := json.Unmarshal(doc, &env); err != nil {
		t.Fatalf("decode the envelope: %v\n%s", err, r)
	}
	if env.Response == nil || env.Error != nil {
		t.Fatalf("the envelope on stdout does not hold exactly a response\n%s", r)
	}
	r.resp = env.Response
	raw, err := parseRawOutput(r.resp.RawOutput)
	if err != nil {
		t.Fatalf("raw_output %q: %v\n%s", r.resp.RawOutput, err, r)
	}
	r.raw = raw
	wantValues(t, r, want)
}

// wantKilledBySIGTERM checks that SIGTERM terminated the plugin, which means
// the plugin neither handled the signal nor exited with a code of its own.
func wantKilledBySIGTERM(t *testing.T, r *result) {
	t.Helper()
	if r.signal != syscall.SIGTERM {
		t.Errorf("plugin was not terminated by SIGTERM: exit code = %d, signal = %d\n%s", r.exitCode, r.signal, r)
	}
}

// wantEmptyStdout checks that the plugin wrote nothing to stdout.
func wantEmptyStdout(t *testing.T, r *result) {
	t.Helper()
	if len(r.stdout) != 0 {
		t.Errorf("stdout is not empty\n%s", r)
	}
}

// TestPerRequestTimeoutTriggersRetry checks that an attempt that outlasts the
// 5s per-request timeout is aborted and retried.
//
// The slow_drip_body case checks that the timeout covers the body as well as
// the headers, and that the aborted attempt's partial body
// (t2ScheduledPending) is never parsed.
func TestPerRequestTimeoutTriggersRetry(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		slow fakemds.Step
	}{
		{name: "no_response", slow: fakemds.Step{Hang: true}},
		{name: "slow_drip_body", slow: fakemds.Step{Body: t2ScheduledPending, Drip: 100 * time.Millisecond}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mds := startMDS(t, tc.slow, fakemds.Step{Body: t1EmergentPending})

			r := runPlugin(t, checkMDS(mds, reqValidMDS))

			wantValues(t, r, t1Values)
			wantRequests(t, mds, 2)
			wantStderrContains(t, r, "querying upcoming-maintenance from mds:")
			wantTimeoutGaps(t, mds)
		})
	}
}

// TestPerRequestTimeoutExhaustsRetries checks that when every attempt outlasts
// the 5s per-request timeout, the plugin makes exactly three attempts and
// returns a TestPluginError whose reason identifies a timeout, with raw_output
// set to the empty "mds" wrapper.
//
// The run takes about 15s: three attempts at the real timeout.
func TestPerRequestTimeoutExhaustsRetries(t *testing.T) {
	t.Parallel()
	mds := startMDS(t, fakemds.Step{Hang: true})

	r := runPlugin(t, checkMDS(mds, reqValidMDS))

	wantReasonContains(t, r, "querying upcoming-maintenance from mds:")
	if e := wantError(t, r); !timeoutReasonRE.MatchString(e.Reason) {
		t.Errorf("reason = %q, want it to identify a timeout (a match for %s)", e.Reason, timeoutReasonRE)
	}
	wantRequests(t, mds, maxAttempts)
	wantTimeoutGaps(t, mds)
	wantRawOutput(t, r, "mds", "")
}

// TestSIGTERMDuringRequest checks that SIGTERM to the process group while the
// HTTP request is in flight terminates the plugin promptly, with no retry and
// nothing on stdout.
func TestSIGTERMDuringRequest(t *testing.T) {
	t.Parallel()
	mds := startMDS(t, fakemds.Step{Hang: true})
	p := startPlugin(t, checkMDS(mds, reqValidMDS))
	if !mds.WaitForRequests(1, runDeadline) {
		t.Fatalf("plugin sent no request within %v", runDeadline)
	}

	p.signal(syscall.SIGTERM)
	r := p.wait(termGrace)

	wantKilledBySIGTERM(t, r)
	wantEmptyStdout(t, r)
	wantRequests(t, mds, 1)
}

// TestStdinNeverClosed checks that the plugin reads stdin to EOF before it
// does anything, and SIGTERM while it waits terminates it promptly with empty
// stdout.
func TestStdinNeverClosed(t *testing.T) {
	t.Parallel()
	// How long the plugin is given to wrongly act on a request without EOF.
	const settle = time.Second
	mds := startMDS(t, fakemds.Step{Body: t1EmergentPending})
	inv := checkMDS(mds, reqValidMDS)
	inv.holdStdin = true
	p := startPlugin(t, inv)

	time.Sleep(settle)
	if !p.running() {
		t.Fatalf("plugin exited before stdin reached EOF\nstdout: %.2000s\nstderr: %.4000s", p.stdout.Bytes(), p.stderr.Bytes())
	}
	wantRequests(t, mds, 0)

	p.signal(syscall.SIGTERM)
	r := p.wait(termGrace)

	wantKilledBySIGTERM(t, r)
	wantEmptyStdout(t, r)
	wantRequests(t, mds, 0)
}

// TestStdoutClosed checks that when nobody reads stdout, the plugin still
// exits promptly, without retrying the query and without a stack trace.
func TestStdoutClosed(t *testing.T) {
	t.Parallel()
	mds := startMDS(t, fakemds.Step{Body: t1EmergentPending})
	inv := checkMDS(mds, reqValidMDS)
	inv.closedStdout = true

	r := startPlugin(t, inv).wait(termGrace)

	if r.signal != 0 && r.signal != syscall.SIGPIPE {
		t.Errorf("signal = %d, want 0 or SIGPIPE\n%s", r.signal, r)
	}
	if r.signal == 0 && r.exitCode != 0 && r.exitCode != 1 {
		t.Errorf("exit code = %d, want 0 or 1\n%s", r.exitCode, r)
	}
	wantRequests(t, mds, 1)
	wantNoStackTrace(t, "stderr", r.stderr)
}

// TestSIGTERMNeverLeavesPartialOutput checks that whenever SIGTERM arrives, it
// terminates the plugin, and stdout ends up empty or holding one complete
// TestPluginResponse.
//
// The guarantee is best-effort for a document larger than one pipe buffer,
// which a signal can interrupt mid-write. These cases use t1EmergentPending,
// which is far smaller.
func TestSIGTERMNeverLeavesPartialOutput(t *testing.T) {
	t.Parallel()

	t.Run("before_request_is_read", func(t *testing.T) {
		t.Parallel()
		mds := startMDS(t, fakemds.Step{Body: t1EmergentPending})
		inv := checkMDS(mds, `{"schema_version":"v1",`)
		inv.holdStdin = true
		p := startPlugin(t, inv)
		// Let the plugin start and block on stdin.
		time.Sleep(200 * time.Millisecond)

		p.signal(syscall.SIGTERM)
		r := p.wait(termGrace)

		wantKilledBySIGTERM(t, r)
		wantEmptyStdout(t, r)
		wantNoStackTrace(t, "stderr", r.stderr)
		wantRequests(t, mds, 0)
	})

	t.Run("request_in_flight", func(t *testing.T) {
		t.Parallel()
		mds := startMDS(t, fakemds.Step{Hang: true})
		p := startPlugin(t, checkMDS(mds, reqValidMDS))
		if !mds.WaitForRequests(1, runDeadline) {
			t.Fatalf("plugin sent no request within %v", runDeadline)
		}

		p.signal(syscall.SIGTERM)
		r := p.wait(termGrace)

		wantKilledBySIGTERM(t, r)
		wantEmptyStdout(t, r)
		wantNoStackTrace(t, "stderr", r.stderr)
	})

	// SIGTERM races the plugin writing its response. Each delay moves the
	// signal to a different point of that window. Either the signal
	// terminates the plugin, before or after it wrote the response, or the
	// plugin had already exited with the response.
	for _, delay := range []time.Duration{0, 200 * time.Microsecond, time.Millisecond, 5 * time.Millisecond} {
		t.Run(fmt.Sprintf("after_response_arrives_%dus", delay.Microseconds()), func(t *testing.T) {
			t.Parallel()
			mds := startMDS(t, fakemds.Step{Body: t1EmergentPending})
			p := startPlugin(t, checkMDS(mds, reqValidMDS))
			if !mds.WaitForResponses(1, runDeadline) {
				t.Fatalf("fake MDS answered no request within %v", runDeadline)
			}
			time.Sleep(delay)

			p.signal(syscall.SIGTERM)
			r := p.wait(termGrace)

			wantEmptyOrValidResponse(t, r, t1Values)
			wantNoStackTrace(t, "stderr", r.stderr)
			if r.signal != 0 {
				wantKilledBySIGTERM(t, r)
				return
			}
			if r.exitCode != 0 {
				t.Errorf("plugin exited before the signal with exit code %d, want 0\n%s", r.exitCode, r)
			}
		})
	}
}
