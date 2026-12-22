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

// Exit codes, retries and fixed 5s backoff, schema version gate, and
// collection-failure retry tests. These black-box tests use real time, so
// retry cases take 5s or 10s each and run in parallel. The exact fixed 5s
// backoff and the full collection-failure matrix are covered by in-process
// unit tests in pkg/dsxhv/attempts_test.go, where a fake clock is used.

package runnertest

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"community/goog-gpu-health-recovery/gpu-health-recovery/spec/plugin/dsx_hv/e2etest/hvscenario"
)

const exhaustedReason = "health-validation produced no verdict after 3 attempts: last exit code 2"

func exit(code int) hvscenario.Behavior { return hvscenario.Behavior{ExitCode: code} }

// ---------------------------------------------------------------------------
// Exit-code semantics, retries and backoff.

// TestRetryExitCodes verifies exit-code semantics, retries, and fixed backoff.
func TestRetryExitCodes(t *testing.T) {
	skipIfShort(t)
	t.Parallel()
	tests := []struct {
		name string
		// seq builds the attempts.
		seq          func(t *testing.T, f *fakeHV) []hvscenario.Behavior
		wantAttempts int
		wantResponse bool
		wantCatalog  string
	}{
		{
			name: "exit 0",
			seq: func(t *testing.T, f *fakeHV) []hvscenario.Behavior {
				return []hvscenario.Behavior{f.out(readTestdata(t, cleanFixture), 0)}
			},
			wantAttempts: 1, wantResponse: true, wantCatalog: fixtureCatalogVersion,
		},
		{
			name: "exit 1 is a verdict",
			seq: func(t *testing.T, f *fakeHV) []hvscenario.Behavior {
				return []hvscenario.Behavior{f.out(readTestdata(t, allFailFixture), 1)}
			},
			wantAttempts: 1, wantResponse: true, wantCatalog: fixtureCatalogVersion,
		},
		{
			name: "exit 2,0",
			seq: func(t *testing.T, f *fakeHV) []hvscenario.Behavior {
				return []hvscenario.Behavior{exit(2), f.out(readTestdata(t, cleanFixture), 0)}
			},
			wantAttempts: 2, wantResponse: true, wantCatalog: fixtureCatalogVersion,
		},
		{
			name: "exit 2,2,0",
			seq: func(t *testing.T, f *fakeHV) []hvscenario.Behavior {
				return []hvscenario.Behavior{exit(2), exit(2), f.out(readTestdata(t, cleanFixture), 0)}
			},
			wantAttempts: 3, wantResponse: true, wantCatalog: fixtureCatalogVersion,
		},
		{
			name: "exit 2,2,2",
			seq: func(t *testing.T, f *fakeHV) []hvscenario.Behavior {
				return []hvscenario.Behavior{exit(2), exit(2), exit(2), exit(2)}
			},
			wantAttempts: 3,
		},
		{
			name: "exit 2,1",
			seq: func(t *testing.T, f *fakeHV) []hvscenario.Behavior {
				return []hvscenario.Behavior{exit(2), f.out(readTestdata(t, allFailFixture), 1)}
			},
			wantAttempts: 2, wantResponse: true, wantCatalog: fixtureCatalogVersion,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := installFakeHV(t, "")
			f.attempts(tc.seq(t, f)...)
			r := runPlugin(t, runOpts{stdin: request(), hv: f})
			f.wantRuns(t, tc.wantAttempts)
			f.wantBackoff(t)
			if minWait := time.Duration(tc.wantAttempts-1) * backoff; r.elapsed < minWait {
				t.Errorf("plugin took %v for %d attempts, want at least %v of backoff", r.elapsed, tc.wantAttempts, minWait)
			}
			if !tc.wantResponse {
				e := wantError(t, r)
				if e.Reason != exhaustedReason {
					t.Errorf("reason = %q, want %q", e.Reason, exhaustedReason)
				}
				return
			}
			wantResponse(t, r)
			if r.raw.ToolInfo.CatalogVersion != tc.wantCatalog {
				t.Errorf("catalog_version = %q, want %q", r.raw.ToolInfo.CatalogVersion, tc.wantCatalog)
			}
		})
	}
}

// TestRetryLogsEarlierAttempts verifies that each failed attempt's number,
// exit code and failure reason are logged on one stderr line (the wording of
// the reason is not checked).
func TestRetryLogsEarlierAttempts(t *testing.T) {
	skipIfShort(t)
	t.Parallel()
	clean := readTestdata(t, cleanFixture)
	// Exit codes 37 and 113 can't be mistaken for an attempt number or count
	// (e.g. "attempt 2 of 3") in the log line.
	t.Run("non-zero exit", func(t *testing.T) {
		t.Parallel()
		f := installFakeHV(t, "")
		f.attempts(exit(37), f.out(clean, 0))
		r := runPlugin(t, runOpts{stdin: request(), hv: f})
		wantResponse(t, r)
		wantAttemptLog(t, r, 1, 37)
	})
	t.Run("non-zero exit twice", func(t *testing.T) {
		t.Parallel()
		f := installFakeHV(t, "")
		f.attempts(exit(37), exit(113), f.out(clean, 0))
		r := runPlugin(t, runOpts{stdin: request(), hv: f})
		wantResponse(t, r)
		wantAttemptLog(t, r, 1, 37)
		wantAttemptLog(t, r, 2, 113)
	})
	t.Run("invalid JSON", func(t *testing.T) {
		t.Parallel()
		f := installFakeHV(t, "")
		f.attempts(f.out([]byte("not json"), 0), f.out(clean, 0))
		r := runPlugin(t, runOpts{stdin: request(), hv: f})
		wantResponse(t, r)
		wantAttemptLog(t, r, 1, 0)
	})
	t.Run("collection failure", func(t *testing.T) {
		t.Parallel()
		f := installFakeHV(t, "")
		f.attempts(f.out(t3bCollectionFailure(t, cleanVerdict(t)).json(t), 1), f.out(clean, 0))
		r := runPlugin(t, runOpts{stdin: request(), hv: f})
		wantResponse(t, r)
		wantAttemptLog(t, r, 1, 1)
		if stderrLine(r, "attempt", "gpu_sensor_throttle") == "" {
			t.Errorf("no retry log line names the failing check gpu_sensor_throttle:\n%s", r.stderr)
		}
	})
	// The retry log names each failing check and its reason. The wording is not
	// fixed, so the test only looks for the check ID and the missing value's
	// name.
	t.Run("collection failure names check and reason", func(t *testing.T) {
		t.Parallel()
		f := installFakeHV(t, "")
		f.attempts(f.out(t3cCollectionFailureGPUIDOnly(t).json(t), 1), f.out(clean, 0))
		r := runPlugin(t, runOpts{stdin: request(), hv: f})
		wantResponse(t, r)
		wantAttemptLog(t, r, 1, 1)
		if stderrLine(r, "attempt", "gpu_power_limit", "enforced_power_limit_w") == "" {
			t.Errorf("no retry log line names gpu_power_limit and its missing enforced_power_limit_w:\n%s", r.stderr)
		}
	})
}

// TestRetryOtherExitCodes verifies that other non-0/1 exit codes are retried
// like 2.
func TestRetryOtherExitCodes(t *testing.T) {
	skipIfShort(t)
	t.Parallel()
	for _, code := range []int{3, 127, 255} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			t.Parallel()
			f := installFakeHV(t, "")
			f.attempts(exit(code), f.out(readTestdata(t, cleanFixture), 0))
			wantResponse(t, runPlugin(t, runOpts{stdin: request(), hv: f}))
			f.wantRuns(t, 2)
		})
	}
	t.Run("exhausted", func(t *testing.T) {
		t.Parallel()
		f := installFakeHV(t, "")
		f.attempts(exit(3), exit(127), exit(255))
		e := wantError(t, runPlugin(t, runOpts{stdin: request(), hv: f}))
		f.wantRuns(t, 3)
		wantReasonContains(t, e, "after 3 attempts", "last exit code 255")
	})
}

// TestRetrySignals verifies that an attempt killed by a signal is retried, and
// the final reason mentions the signal.
func TestRetrySignals(t *testing.T) {
	skipIfShort(t)
	t.Parallel()
	for _, sig := range []string{"SIGSEGV", "SIGKILL"} {
		t.Run(sig, func(t *testing.T) {
			t.Parallel()
			f := installFakeHV(t, "")
			f.attempts(hvscenario.Behavior{Signal: sig})
			e := wantError(t, runPlugin(t, runOpts{stdin: request(), hv: f}))
			f.wantRuns(t, 3)
			reason := strings.ToLower(e.Reason)
			short := strings.ToLower(strings.TrimPrefix(sig, "SIG"))
			if !strings.Contains(reason, "signal") && !strings.Contains(reason, short) {
				t.Errorf("reason = %q, want it to mention the signal %s", e.Reason, sig)
			}
		})
	}
	t.Run("partial stdout then SIGKILL", func(t *testing.T) {
		t.Parallel()
		f := installFakeHV(t, "")
		partial := f.out(readTestdata(t, cleanFixture), 0)
		partial.PartialStdout = true
		f.attempts(partial, f.out(readTestdata(t, cleanFixture), 0))
		wantResponse(t, runPlugin(t, runOpts{stdin: request(), hv: f}))
		f.wantRuns(t, 2)
	})
}

// TestRetryNoVerdictOnExit0 verifies that exit 0 without a parsable JSON
// object verdict is retried.
func TestRetryNoVerdictOnExit0(t *testing.T) {
	skipIfShort(t)
	t.Parallel()
	clean := readTestdata(t, cleanFixture)
	for _, tc := range []struct {
		name   string
		stdout []byte
	}{
		{"invalid json", []byte("this is not json\n")},
		{"empty", nil},
		{"truncated", clean[:len(clean)/2]},
		{"json array", []byte("[]")},
		{"json null", []byte("null")},
		{"json number", []byte("123")},
		{"json string", []byte(`"str"`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := installFakeHV(t, "")
			f.attempts(f.out(tc.stdout, 0), f.out(clean, 0))
			wantResponse(t, runPlugin(t, runOpts{stdin: request(), hv: f}))
			f.wantRuns(t, 2)
		})
	}
}

// TestRetryExit2WithJSON verifies that exit 2 means no verdict even when
// stdout looks valid.
func TestRetryExit2WithJSON(t *testing.T) {
	skipIfShort(t)
	t.Parallel()
	f := installFakeHV(t, "")
	clean := readTestdata(t, cleanFixture)
	f.attempts(f.out(readTestdata(t, allFailFixture), 2), f.out(clean, 0))
	r := runPlugin(t, runOpts{stdin: request(), hv: f})
	wantResponse(t, r)
	f.wantRuns(t, 2)
	// The response is built from attempt 2, not from the exit-2 output. Both
	// fixtures have the same catalog_version, so compare the whole verdict.
	wantNodeVerdict(t, r, clean)
}

// TestRetryRawOutputIsLastAttempt verifies that after retries, node_verdict
// holds only the last attempt's stdout.
func TestRetryRawOutputIsLastAttempt(t *testing.T) {
	skipIfShort(t)
	t.Parallel()
	last := cleanVerdict(t).withMarker(3).json(t)
	f := installFakeHV(t, "")
	a1 := f.out([]byte("attempt-1 garbage"), 2)
	a2 := f.out(cleanVerdict(t).withMarker(2).json(t), 2)
	f.attempts(a1, a2, f.out(last, 0))
	r := runPlugin(t, runOpts{stdin: request(), hv: f})
	wantResponse(t, r)
	f.wantRuns(t, 3)
	wantNodeVerdict(t, r, last)
	if strings.Contains(r.resp.RawOutput, "attempt-1 garbage") {
		t.Errorf("raw_output contains attempt 1's stdout")
	}
}

// TestRetryExhaustedRawOutput verifies that after retry exhaustion,
// node_verdict is the last stdout as an escaped JSON string (even when stdout
// looks like valid JSON on exit 2, or contains non-UTF-8 bytes), or null when
// there was none; catalog_version is "".
func TestRetryExhaustedRawOutput(t *testing.T) {
	skipIfShort(t)
	t.Parallel()
	clean := string(readTestdata(t, cleanFixture))
	for _, tc := range []struct {
		name    string
		stdout  string
		nonUTF8 bool
	}{
		{"non-JSON stdout", "partial output \"quoted\" \\ back\nslash\t<&>", false},
		{"valid-looking JSON on exit 2", clean, false},
		{"non-UTF-8 bytes", "bad \xff\xfe bytes", true},
		{"no stdout", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := installFakeHV(t, "")
			// f.out writes the bytes to a file unchanged. Behavior.Stdout would
			// go through json.Marshal, which turns invalid UTF-8 into U+FFFD.
			b := f.out([]byte(tc.stdout), 2)
			if tc.nonUTF8 {
				if data, err := os.ReadFile(filepath.Join(f.dir, b.StdoutFile)); err != nil || utf8.Valid(data) {
					t.Fatalf("fake stdout file is not the intended non-UTF-8 bytes (err %v): %q", err, data)
				}
			}
			f.attempts(b)
			r := runPlugin(t, runOpts{stdin: request(), hv: f})
			e := wantError(t, r)
			f.wantRuns(t, 3)
			if e.Reason != exhaustedReason {
				t.Errorf("reason = %q, want %q", e.Reason, exhaustedReason)
			}
			if !utf8.Valid(r.stdout) {
				t.Errorf("plugin stdout is not valid UTF-8")
			}
			checkRetryExhaustedNodeVerdict(t, r, tc.stdout, tc.nonUTF8)
			if r.raw.ToolInfo.CatalogVersion != "" {
				t.Errorf("catalog_version = %q, want \"\"", r.raw.ToolInfo.CatalogVersion)
			}
			if r.raw.ToolInfo.BinaryVersion != fakeBinaryVersion {
				t.Errorf("binary_version = %q, want %q", r.raw.ToolInfo.BinaryVersion, fakeBinaryVersion)
			}
		})
	}
}

func checkRetryExhaustedNodeVerdict(t *testing.T, r *result, stdout string, nonUTF8 bool) {
	t.Helper()
	switch {
	case stdout == "":
		wantNodeVerdictNull(t, r)
	case nonUTF8:
		var got string
		if err := json.Unmarshal(r.raw.NodeVerdict, &got); err != nil {
			t.Fatalf("raw_output.node_verdict = %.200s, want a JSON string: %v", r.raw.NodeVerdict, err)
		}
		if !strings.HasPrefix(got, "bad ") || !strings.HasSuffix(got, " bytes") {
			t.Errorf("raw_output.node_verdict = %q, want prefix \"bad \" and suffix \" bytes\"", got)
		}
	default:
		wantNodeVerdictString(t, r, stdout)
	}
}

// ---------------------------------------------------------------------------
// Schema version gate.

// TestSchemaAccepted verifies that the supported schema_version is accepted.
func TestSchemaAccepted(t *testing.T) {
	t.Parallel()
	for _, fx := range []struct {
		name string
		exit int
	}{{cleanFixture, 0}, {allFailFixture, 1}} {
		t.Run(fx.name, func(t *testing.T) {
			t.Parallel()
			f := installFakeHV(t, "")
			f.attempts(f.out(readTestdata(t, fx.name), fx.exit))
			wantResponse(t, runPlugin(t, runOpts{stdin: request(), hv: f}))
		})
	}
}

// TestSchemaMismatch verifies that any unsupported schema_version fails fast
// with no retry.
func TestSchemaMismatch(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		val     any
		present bool
		exit    int
		// wantReason is the exact expected reason when specified.
		wantReason string
	}{
		{name: `"0.5"`, val: "0.5", present: true, wantReason: `unsupported schema_version "0.5" (plugin supports "0.7")`},
		{name: `"0.3"`, val: "0.3", present: true, wantReason: `unsupported schema_version "0.3" (plugin supports "0.7")`},
		{name: `"0.8"`, val: "0.8", present: true, wantReason: `unsupported schema_version "0.8" (plugin supports "0.7")`},
		{name: `"1.0"`, val: "1.0", present: true, wantReason: `unsupported schema_version "1.0" (plugin supports "0.7")`},
		{name: `"0.7.1"`, val: "0.7.1", present: true, wantReason: `unsupported schema_version "0.7.1" (plugin supports "0.7")`},
		{name: "number 0.7", val: num("0.7"), present: true, wantReason: `unsupported schema_version 0.7 (plugin supports "0.7")`}, // shown as written
		{name: "missing", present: false},
		{name: "null", val: nil, present: true},
		{name: `"0.5" on exit 1`, val: "0.5", present: true, exit: 1, wantReason: `unsupported schema_version "0.5" (plugin supports "0.7")`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stdout := withSchema(cleanVerdict(t), tc.val, tc.present).json(t)
			f := installFakeHV(t, "")
			f.attempts(f.out(stdout, tc.exit))
			r := runPlugin(t, runOpts{stdin: request(), hv: f})
			e := wantError(t, r)
			f.wantRuns(t, 1)
			if tc.wantReason != "" && e.Reason != tc.wantReason {
				t.Errorf("reason = %q, want %q", e.Reason, tc.wantReason)
			}
			if !strings.HasPrefix(e.Reason, "unsupported schema_version ") {
				t.Errorf("reason = %q, want prefix \"unsupported schema_version \"", e.Reason)
			}
			// The verdict is embedded unmodified with its catalog version.
			wantNodeVerdict(t, r, stdout)
			if r.raw.ToolInfo.CatalogVersion != fixtureCatalogVersion {
				t.Errorf("catalog_version = %q, want %q", r.raw.ToolInfo.CatalogVersion, fixtureCatalogVersion)
			}
		})
	}
}

// TestSchemaMismatchAfterRetry verifies that exit 2 followed by "0.5" fails
// fast on attempt 2 with no third attempt.
func TestSchemaMismatchAfterRetry(t *testing.T) {
	skipIfShort(t)
	t.Parallel()
	f := installFakeHV(t, "")
	f.attempts(exit(2), f.out(withSchema(cleanVerdict(t), "0.5", true).json(t), 0), f.out(readTestdata(t, cleanFixture), 0))
	e := wantError(t, runPlugin(t, runOpts{stdin: request(), hv: f}))
	f.wantRuns(t, 2)
	wantReasonContains(t, e, `unsupported schema_version "0.5"`)
}

// TestMalformedVerdictFailFast verifies end-to-end that a JSON object verdict
// with schema_version "0.7" but any listed field of the wrong type, or a
// missing or empty check_id, fails fast with exit 1, no retry, and embeds the
// verdict unmodified.
func TestMalformedVerdictFailFast(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		stdout     string
		wantReason string
		wantCat    string
	}{
		{
			name:       "check_results wrong type",
			stdout:     `{"schema_version":"0.7","catalog_version":"cat-malformed","check_results":"not-an-array"}`,
			wantReason: "malformed NodeVerdict:",
			wantCat:    "cat-malformed",
		},
		{
			name:       "check_results missing check_id",
			stdout:     `{"schema_version":"0.7","catalog_version":"cat-malformed","check_results":[{"skipped":false}]}`,
			wantReason: "malformed NodeVerdict: check_results[0] has no check_id",
			wantCat:    "cat-malformed",
		},
		{
			name:       "skipped_checks empty check_id",
			stdout:     `{"schema_version":"0.7","catalog_version":"cat-malformed","skipped_checks":[{"check_id":"","skip_reason":"SENSOR_MISSING"}]}`,
			wantReason: "malformed NodeVerdict: skipped_checks[0] has no check_id",
			wantCat:    "cat-malformed",
		},
		{
			name:       "messages wrong type",
			stdout:     `{"schema_version":"0.7","catalog_version":"cat-malformed","check_results":[{"check_id":"gpu_count","skipped":false,"messages":"not-an-array"}]}`,
			wantReason: "malformed NodeVerdict:",
			wantCat:    "cat-malformed",
		},
		{
			name:       "check_id not a string",
			stdout:     `{"schema_version":"0.7","catalog_version":"cat-malformed","check_results":[{"check_id":1}]}`,
			wantReason: "malformed NodeVerdict:",
			wantCat:    "cat-malformed",
		},
		{
			name:       "skipped not a boolean",
			stdout:     `{"schema_version":"0.7","catalog_version":"cat-malformed","check_results":[{"check_id":"gpu_count","skipped":"yes"}]}`,
			wantReason: "malformed NodeVerdict:",
			wantCat:    "cat-malformed",
		},
		{
			name:       "messages entry not a string",
			stdout:     `{"schema_version":"0.7","catalog_version":"cat-malformed","check_results":[{"check_id":"gpu_count","skipped":false,"messages":[1]}]}`,
			wantReason: "malformed NodeVerdict:",
			wantCat:    "cat-malformed",
		},
		{
			name:       "skipped_checks not an array",
			stdout:     `{"schema_version":"0.7","catalog_version":"cat-malformed","skipped_checks":{"check_id":"gpu_count"}}`,
			wantReason: "malformed NodeVerdict:",
			wantCat:    "cat-malformed",
		},
		{
			name:       "skip_reason not a string",
			stdout:     `{"schema_version":"0.7","catalog_version":"cat-malformed","skipped_checks":[{"check_id":"gpu_count","skip_reason":3}]}`,
			wantReason: "malformed NodeVerdict:",
			wantCat:    "cat-malformed",
		},
		{
			name:       "skip_detail not a string",
			stdout:     `{"schema_version":"0.7","catalog_version":"cat-malformed","skipped_checks":[{"check_id":"gpu_count","skip_reason":"SENSOR_MISSING","skip_detail":3}]}`,
			wantReason: "malformed NodeVerdict:",
			wantCat:    "cat-malformed",
		},
		{
			name:       "check_results empty check_id",
			stdout:     `{"schema_version":"0.7","catalog_version":"cat-malformed","check_results":[{"check_id":""}]}`,
			wantReason: "malformed NodeVerdict: check_results[0] has no check_id",
			wantCat:    "cat-malformed",
		},
		{
			name:       "skipped_checks missing check_id",
			stdout:     `{"schema_version":"0.7","catalog_version":"cat-malformed","skipped_checks":[{"skip_reason":"SENSOR_MISSING"}]}`,
			wantReason: "malformed NodeVerdict: skipped_checks[0] has no check_id",
			wantCat:    "cat-malformed",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := installFakeHV(t, "")
			f.attempts(f.out([]byte(tc.stdout), 0), f.out(readTestdata(t, cleanFixture), 0))
			r := runPlugin(t, runOpts{stdin: request(), hv: f})
			e := wantError(t, r)
			f.wantRuns(t, 1)
			wantReasonContains(t, e, tc.wantReason)
			wantNodeVerdict(t, r, []byte(tc.stdout))
			if r.raw.ToolInfo.CatalogVersion != tc.wantCat {
				t.Errorf("catalog_version = %q, want %q", r.raw.ToolInfo.CatalogVersion, tc.wantCat)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Collection failure and retry.

// TestCollectionFailurePersists verifies that a collection failure on all 3
// attempts is reported in Measurement.error with exit 0, attributed to the
// GPU that the failed result names in affected_entities.
func TestCollectionFailurePersists(t *testing.T) {
	skipIfShort(t)
	t.Parallel()
	f := installFakeHV(t, "")
	stdout := t3bCollectionFailure(t, cleanVerdict(t)).json(t)
	f.attempts(f.out(stdout, 1))
	r := runPlugin(t, runOpts{stdin: request(), hv: f})
	resp := wantResponse(t, r)
	f.wantRuns(t, 3)
	f.wantBackoff(t)
	if len(resp.Measurements) != cleanMeasurements {
		t.Fatalf("measurements = %d, want %d", len(resp.Measurements), cleanMeasurements)
	}
	var failed []measurement
	for _, m := range resp.Measurements {
		if collectionFailed(m) {
			failed = append(failed, m)
		}
	}
	if len(failed) != 1 || failed[0].CheckID != "gpu_sensor_throttle" {
		t.Fatalf("collection failures = %+v, want only one gpu_sensor_throttle", failed)
	}
	m := failed[0]
	if *m.Error != collectionFailureMsg {
		t.Errorf("error = %q, want %q", *m.Error, collectionFailureMsg)
	}
	wantValues(t, m, `{}`)
	if gpuUUID(m) != gpuUUIDs[0] || m.Entity.Node != nil {
		t.Errorf("entity = %+v, want gpu.uuid %q (from affected_entities)", m.Entity, gpuUUIDs[0])
	}
	if len(m.Messages) != 1 || m.Messages[0] != collectionFailureMsg {
		t.Errorf("messages = %q, want [%q]", m.Messages, collectionFailureMsg)
	}
	// The other measurements match the clean run's golden.
	if n := len(byCheck(resp, "gpu_sensor_throttle")); n != 4 {
		t.Errorf("gpu_sensor_throttle measurements = %d, want 4", n)
	}
	wantGoldenMeasurementsExcept(t, r, "v040_gb300_clean.measurements.json", collectionFailedJSON)
	wantNodeVerdict(t, r, stdout)
}

// TestCollectionFailureRecovers verifies end-to-end that a collection failure
// (omitted observed_values, a malformed xid_counts signal, a non-array
// outage_durations, or an absent XID map or outage_durations list) triggers a
// full-binary retry without a panic, and the response comes from the
// successful attempt. The full collection-failure matrix runs in-process
// (TestAttemptsCollectionFailureMatrix in pkg/dsxhv), where a fake clock
// avoids the real 5 s backoffs.
func TestCollectionFailureRecovers(t *testing.T) {
	skipIfShort(t)
	t.Parallel()
	for _, tc := range []struct {
		name  string
		first func(t testing.TB) verdict
	}{
		{"omitted observed_values", func(t testing.TB) verdict { return t3bCollectionFailure(t, cleanVerdict(t)) }},
		{"malformed xid_counts", t3cCollectionFailureMalformedXID},
		{"non-array outage_durations", t3cCollectionFailureMalformedRDMA},
		{"absent xid_counts", t3cCollectionFailureAbsentXIDMap},
		{"absent outage_durations", t3cCollectionFailureAbsentRDMA},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := installFakeHV(t, "")
			clean := readTestdata(t, cleanFixture)
			f.attempts(f.out(tc.first(t).json(t), 1), f.out(clean, 0))
			r := runPlugin(t, runOpts{stdin: request(), hv: f})
			resp := wantResponse(t, r)
			f.wantRuns(t, 2)
			for _, m := range resp.Measurements {
				if collectionFailed(m) {
					t.Errorf("%s has error %q, want no collection failure (attempt 2 is clean)", m.CheckID, *m.Error)
				}
			}
			wantNodeVerdict(t, r, clean)
		})
	}
}

// TestCollectionFailurePersistsVariants verifies end-to-end persistence when
// a collection failure never clears, for two variants: a GPU check whose
// observed_values holds only gpu_id (entity is that GPU), and cpu_count with a
// null possible_cpu_count input to the derived offline_cpu_count (entity is
// the node). Each fails on all 3 attempts; the failing check must report the
// plugin-detected reason ("measurement unavailable: <reason>") in error and
// values == {}, while messages passes through verbatim and every other check
// keeps its normal values. The full collection-failure matrix runs in-process
// (TestAttemptsCollectionFailureMatrix in pkg/dsxhv), where a fake clock
// avoids the real 5 s backoffs.
func TestCollectionFailurePersistsVariants(t *testing.T) {
	skipIfShort(t)
	t.Parallel()
	type persistCase struct {
		name    string
		v       func(t testing.TB) verdict
		checkID string
		// wantGPU is the expected entity.gpu.uuid, or "" for the node.
		wantGPU string
		wantErr string
	}
	tests := []persistCase{
		{
			name:    "gpu_id only",
			v:       t3cCollectionFailureGPUIDOnly,
			checkID: "gpu_power_limit",
			wantGPU: gpuUUIDs[0],
			wantErr: "measurement unavailable: observed_values is missing power_limit_w, enforced_power_limit_w",
		},
		{
			name: "cpu_count possible_cpu_count null",
			v: func(t testing.TB) verdict {
				return t3cCollectionFailureCPUInputs(t, map[string]any{"numa_node_count": num("34"), "online_cpu_count": num("144"), "possible_cpu_count": nil})
			},
			checkID: "cpu_count",
			wantErr: "measurement unavailable: observed_values is missing possible_cpu_count",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stdout := tc.v(t).json(t)
			f := installFakeHV(t, "")
			f.attempts(f.out(stdout, 1))
			r := runPlugin(t, runOpts{stdin: request(), hv: f})
			resp := wantResponse(t, r)
			f.wantRuns(t, 3)
			if len(resp.Measurements) != cleanMeasurements {
				t.Fatalf("measurements = %d, want %d", len(resp.Measurements), cleanMeasurements)
			}
			var failed []measurement
			for _, m := range resp.Measurements {
				if collectionFailed(m) {
					failed = append(failed, m)
				}
			}
			// The other measurements match the clean run's golden.
			wantGoldenMeasurementsExcept(t, r, "v040_gb300_clean.measurements.json", collectionFailedJSON)
			checkSingleCollectionFailure(t, failed, tc.checkID, tc.wantGPU, tc.wantErr)
			wantNodeVerdict(t, r, stdout)
		})
	}
}

func checkSingleCollectionFailure(t *testing.T, failed []measurement, checkID, wantGPU, wantErr string) {
	t.Helper()
	if len(failed) != 1 || failed[0].CheckID != checkID {
		var ids []string
		for _, m := range failed {
			ids = append(ids, m.CheckID)
		}
		t.Fatalf("collection failures = %q, want only %q", ids, checkID)
	}
	m := failed[0]
	if *m.Error != wantErr {
		t.Errorf("error = %q, want %q", *m.Error, wantErr)
	}
	if len(m.Messages) != 1 || m.Messages[0] != collectionFailureMsg {
		t.Errorf("messages = %q, want [%q]", m.Messages, collectionFailureMsg)
	}
	wantValues(t, m, `{}`)
	if wantGPU == "" {
		if !isNode(m) {
			t.Errorf("entity = %+v, want node (no gpu_id)", m.Entity)
		}
	} else if gpuUUID(m) != wantGPU || m.Entity.Node != nil {
		t.Errorf("entity = %+v, want gpu.uuid %q (valid gpu_id on a failed check)", m.Entity, wantGPU)
	}
}

// TestCollectionFailureDefaultReason verifies that when messages is absent,
// empty, or starts with an empty string, Measurement.error is the default
// reason.
func TestCollectionFailureDefaultReason(t *testing.T) {
	skipIfShort(t)
	t.Parallel()
	for _, mode := range []string{"absent", "empty", "blank_first"} {
		t.Run("messages_"+mode, func(t *testing.T) {
			t.Parallel()
			f := installFakeHV(t, "")
			f.attempts(f.out(t3dCollectionFailureNoMessages(t, mode).json(t), 1))
			resp := wantResponse(t, runPlugin(t, runOpts{stdin: request(), hv: f}))
			f.wantRuns(t, 3)
			m := byCheck(resp, "gpu_sensor_throttle")[0]
			if m.Error == nil || *m.Error != defaultCollectionError {
				t.Errorf("error = %s, want %q", errText(m), defaultCollectionError)
			}
			wantValues(t, m, `{}`)
			if mode == "blank_first" {
				if len(m.Messages) != 1 || m.Messages[0] != "" {
					t.Errorf("messages = %q, want [\"\"]", m.Messages)
				}
			} else if len(m.Messages) != 0 {
				t.Errorf("messages = %q, want []", m.Messages)
			}
		})
	}
}

// TestCollectionFailureComputeAppsIgnored verifies that collection failures on
// gpu_compute_apps are dropped and never trigger a retry.
func TestCollectionFailureComputeAppsIgnored(t *testing.T) {
	t.Parallel()
	f := installFakeHV(t, "")
	f.attempts(f.out(t3eCollectionFailureComputeAppsOnly(t).json(t), 1))
	resp := wantResponse(t, runPlugin(t, runOpts{stdin: request(), hv: f}))
	f.wantRuns(t, 1)
	if n := len(byCheck(resp, "gpu_compute_apps")); n != 0 {
		t.Errorf("gpu_compute_apps measurements = %d, want 0", n)
	}
	// The failing gpu_compute_apps result is dropped like the fixture's own,
	// and t3eCollectionFailureComputeAppsOnly removes the skipped checks.
	if want := cleanMeasurements - fixtureSkips; len(resp.Measurements) != want {
		t.Errorf("measurements = %d, want %d", len(resp.Measurements), want)
	}
}

// TestCollectionFailureUsesLastRun verifies that the response is built only
// from attempt 3, even if an earlier attempt had a different check fail.
func TestCollectionFailureUsesLastRun(t *testing.T) {
	skipIfShort(t)
	t.Parallel()
	const msgB = "measurement unavailable: pstate query failed"
	a1 := markCollectionFailure(t, cleanVerdict(t).withMarker(1), "gpu_sensor_throttle", 0, []any{collectionFailureMsg})
	a2 := markCollectionFailure(t, cleanVerdict(t).withMarker(2), "gpu_performance_state", 0, []any{msgB})
	a3 := markCollectionFailure(t, cleanVerdict(t).withMarker(3), "gpu_performance_state", 0, []any{msgB})
	last := a3.json(t)
	f := installFakeHV(t, "")
	f.attempts(f.out(a1.json(t), 1), f.out(a2.json(t), 1), f.out(last, 1))
	r := runPlugin(t, runOpts{stdin: request(), hv: f})
	resp := wantResponse(t, r)
	f.wantRuns(t, 3)
	for _, m := range byCheck(resp, "gpu_sensor_throttle") {
		if m.Error != nil {
			t.Errorf("check A gpu_sensor_throttle has error %q, want healthy (attempt 3)", *m.Error)
		}
	}
	ps := byCheck(resp, "gpu_performance_state")
	var errs int
	for _, m := range ps {
		if m.Error != nil {
			errs++
			if *m.Error != msgB {
				t.Errorf("check B error = %q, want %q", *m.Error, msgB)
			}
		}
	}
	if errs != 1 {
		t.Errorf("check B gpu_performance_state errors = %d, want 1", errs)
	}
	wantNodeVerdict(t, r, last)
}

// TestCollectionFailureThenNoVerdict verifies that the last run decides, so a
// collection failure followed by two exit-2 attempts returns an error
// envelope.
func TestCollectionFailureThenNoVerdict(t *testing.T) {
	skipIfShort(t)
	t.Parallel()
	f := installFakeHV(t, "")
	f.attempts(f.out(t3bCollectionFailure(t, cleanVerdict(t)).json(t), 1), exit(2), exit(2))
	r := runPlugin(t, runOpts{stdin: request(), hv: f})
	e := wantError(t, r)
	f.wantRuns(t, 3)
	if e.Reason != exhaustedReason {
		t.Errorf("reason = %q, want %q", e.Reason, exhaustedReason)
	}
}

// TestCollectionFailureThenTimeout verifies that when attempt 1 has a
// collection failure and attempt 2 hangs until the caller stops the plugin's
// process group (SIGTERM, then SIGKILL after 2 s), the plugin does not fall
// back to attempt 1's verdict and leaves no orphan health-validation
// processes. Any exit is accepted.
func TestCollectionFailureThenTimeout(t *testing.T) {
	skipIfShort(t)
	t.Parallel()
	f := installFakeHV(t, "")
	f.attempts(f.out(t3bCollectionFailure(t, cleanVerdict(t)).json(t), 1), hvscenario.Behavior{Hang: true})
	r := runPlugin(t, runOpts{
		stdin:      request(),
		hv:         f,
		terminated: true,
		limit:      25 * time.Second,
		onStart: func(cmd *exec.Cmd) {
			waitForCalls(t, f, hvscenario.KindRun, 2, 15*time.Second)
			engineTerminate(t, cmd.Process.Pid)
		},
	})
	f.wantRuns(t, 2)
	wantNoVerdictAfterTerm(t, r)
	wantNoOrphans(t, f, killGracePeriod)
	_ = syscall.Kill(-r.pid, syscall.SIGKILL)
}

// TestSkipsDoNotRetry verifies that skipped checks never trigger retries.
func TestSkipsDoNotRetry(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		v    func(t testing.TB) verdict
	}{
		{"clean run skip", cleanVerdict},
		{"runtime skips", t6RuntimeSkips},
		{"skipped check_results entry", t17SkipVariants},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := installFakeHV(t, "")
			f.attempts(f.out(tc.v(t).json(t), 0))
			resp := wantResponse(t, runPlugin(t, runOpts{stdin: request(), hv: f}))
			f.wantRuns(t, 1)
			if tc.name == "skipped check_results entry" {
				checkSkippedCheckResultsEntries(t, resp)
			}
		})
	}
}

func checkSkippedCheckResultsEntries(t *testing.T, resp *response) {
	t.Helper()
	const wantNoMsg = "skipped by health-validation"
	for _, e := range []struct {
		checkID  string
		label    string
		wantErr  string
		wantMsgs []string
	}{
		// Entry with messages: ["check disabled by policy"].
		{"nvlink_p2p", "with messages", "skipped by health-validation: check disabled by policy", []string{"check disabled by policy"}},
		// Entry with omitted messages.
		{"nvlink_active", "no messages", wantNoMsg, []string{}},
		// Entries with messages: [] and messages: [""]: also exactly
		// "skipped by health-validation"; messages pass through.
		{"nvlink_fabric", "messages []", wantNoMsg, []string{}},
		{"nvlink_capabilities", `messages [""]`, wantNoMsg, []string{""}},
	} {
		ms := byCheck(resp, e.checkID)
		m := ms[len(ms)-1]
		if m.Error == nil || *m.Error != e.wantErr {
			t.Errorf("skipped check_results entry (%s) error = %s, want %q", e.label, errText(m), e.wantErr)
		}
		wantValues(t, m, `{}`)
		if !slices.Equal(m.Messages, e.wantMsgs) {
			t.Errorf("skipped check_results entry (%s) messages = %q, want %q", e.label, m.Messages, e.wantMsgs)
		}
	}
}
