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

// Request validation end-to-end tests.

package runnertest

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const validRequest = `{"schema_version":"v1","request":{"test_id":"dsx-hv-passive-check","params":{}}}`

const (
	paramsExtraRequest          = `{"schema_version":"v1","request":{"test_id":"dsx-hv-passive-check","params":{"foo":"bar"}}}`
	unknownEnvelopeFieldRequest = `{"schema_version":"v1","request":{"test_id":"dsx-hv-passive-check","params":{}},"newField":1}`
	unknownRequestFieldRequest  = `{"schema_version":"v1","request":{"test_id":"dsx-hv-passive-check","params":{},"newField":1}}`
)

// healthyHV returns a fake that answers every attempt with the clean v0.4.0-rc.1
// verdict.
func healthyHV(t *testing.T) *fakeHV {
	f := installFakeHV(t, "")
	f.attempts(f.out(readTestdata(t, cleanFixture), 0))
	return f
}

// badRequestCase is a request that the plugin must reject before starting
// health-validation.
type badRequestCase struct {
	name  string
	stdin string
	// schemaValid is true when the request passes the request schema but is
	// still rejected by the plugin (e.g. unsupported test_id).
	schemaValid bool
	// wantReason are substrings of the expected reason.
	wantReason []string
}

func badRequests() []badRequestCase {
	var cs []badRequestCase
	// Each required field missing, in the envelope and in request.
	cs = append(cs,
		badRequestCase{
			name:       "missing schema_version",
			stdin:      `{"request":{"test_id":"dsx-hv-passive-check","params":{}}}`,
			wantReason: []string{"invalid request: missing schema_version"},
		},
		badRequestCase{
			name:       "missing request",
			stdin:      `{"schema_version":"v1"}`,
			wantReason: []string{"invalid request: missing request"},
		},
		badRequestCase{
			name:       "missing test_id",
			stdin:      requestEnvelope(`{"params":{}}`),
			wantReason: []string{"invalid request: missing test_id"},
		},
		badRequestCase{
			name:       "missing params",
			stdin:      requestEnvelope(`{"test_id":"dsx-hv-passive-check"}`),
			wantReason: []string{"invalid request: missing params"},
		},
		// The request fields next to schema_version instead of inside
		// request: request is missing.
		badRequestCase{
			name:       "request fields outside request",
			stdin:      `{"schema_version":"v1","test_id":"dsx-hv-passive-check","params":{}}`,
			wantReason: []string{"invalid request: missing request"},
		},
	)
	// Bad schema_version.
	for _, v := range []string{"v2", "1"} {
		cs = append(cs, badRequestCase{
			name:       fmt.Sprintf("schema_version %q", v),
			stdin:      fmt.Sprintf(`{"schema_version":%q,"request":{"test_id":"dsx-hv-passive-check","params":{}}}`, v),
			wantReason: []string{fmt.Sprintf("invalid request: unsupported schema_version %q", v)},
		})
	}
	for _, v := range []string{`""`, `1`, `null`} {
		cs = append(cs, badRequestCase{
			name:       "schema_version " + v,
			stdin:      fmt.Sprintf(`{"schema_version":%s,"request":{"test_id":"dsx-hv-passive-check","params":{}}}`, v),
			wantReason: []string{"invalid request", "schema_version"},
		})
	}
	// schema_version is checked before request is interpreted, so the reason
	// names the version whatever request holds.
	for _, v := range []string{`[]`, `{"test_id":42,"params":null}`} {
		cs = append(cs, badRequestCase{
			name:       `schema_version "v2" with request ` + v,
			stdin:      fmt.Sprintf(`{"schema_version":"v2","request":%s}`, v),
			wantReason: []string{`invalid request: unsupported schema_version "v2"`},
		})
	}
	cs = append(cs, badRequestCase{
		name:       `schema_version "v2" without request`,
		stdin:      `{"schema_version":"v2"}`,
		wantReason: []string{`invalid request: unsupported schema_version "v2"`},
	})
	// request is not an object.
	for _, v := range []string{`null`, `[]`, `"dsx-hv-passive-check"`, `1`} {
		cs = append(cs, badRequestCase{
			name:       "request " + v,
			stdin:      requestEnvelope(v),
			wantReason: []string{"invalid request: request "},
		})
	}
	// Bad test_id. Non-empty strings pass the schema and are rejected as
	// unsupported; "" fails minLength; a number fails the type.
	for _, v := range []string{"foo", "DSX-HV-PASSIVE-CHECK", " dsx-hv-passive-check"} {
		cs = append(cs, badRequestCase{
			name:        fmt.Sprintf("test_id %q", v),
			stdin:       requestEnvelope(fmt.Sprintf(`{"test_id":%q,"params":{}}`, v)),
			schemaValid: true,
			wantReason:  []string{fmt.Sprintf("unsupported test_id %q", v)},
		})
	}
	for _, v := range []string{`""`, `42`} {
		cs = append(cs, badRequestCase{
			name:       "test_id " + v,
			stdin:      requestEnvelope(fmt.Sprintf(`{"test_id":%s,"params":{}}`, v)),
			wantReason: []string{"invalid request", "test_id"},
		})
	}
	// Bad params.
	for _, v := range []string{`null`, `[]`, `{"k":1}`, `{"k":null}`} {
		cs = append(cs, badRequestCase{
			name:       "params " + v,
			stdin:      requestEnvelope(fmt.Sprintf(`{"test_id":"dsx-hv-passive-check","params":%s}`, v)),
			wantReason: []string{"invalid request", "params"},
		})
	}
	return cs
}

// malformedStdin returns malformed stdin inputs that must be rejected.
func malformedStdin() []badRequestCase {
	return []badRequestCase{
		{name: "empty", stdin: ""},
		{name: "not json", stdin: "not json"},
		{name: "truncated", stdin: `{"schema_version":"v1","request":{"test_id":"dsx-hv-passive-check"`},
		{name: "array", stdin: "[" + validRequest + "]"},
		{name: "two objects", stdin: validRequest + validRequest},
		{name: "object then junk", stdin: validRequest + " junk"},
		{name: "utf8 bom", stdin: "\xef\xbb\xbf" + validRequest},
	}
}

// TestRequestFixturesMatchSchema checks that the request fixtures are
// classified correctly against the request schema, so the request tests test
// what they claim to.
func TestRequestFixturesMatchSchema(t *testing.T) {
	s := loadSchemas(t)
	for _, req := range []string{validRequest, string(request()), paramsExtraRequest, unknownEnvelopeFieldRequest, unknownRequestFieldRequest} {
		v, err := decodeAny([]byte(req))
		if err != nil {
			t.Fatalf("decode %s: %v", req, err)
		}
		if err := s.request.Validate(v); err != nil {
			t.Errorf("valid request %s fails the request schema: %v", req, err)
		}
	}
	for _, c := range badRequests() {
		v, err := decodeAny([]byte(c.stdin))
		if err != nil {
			t.Fatalf("%s: decode: %v", c.name, err)
		}
		err = s.request.Validate(v)
		if c.schemaValid && err != nil {
			t.Errorf("%s: request schema rejected it (%v), want accepted", c.name, err)
		}
		if !c.schemaValid && err == nil {
			t.Errorf("%s: request schema accepted it, want rejected", c.name)
		}
	}
}

// TestRequestValid verifies that a valid request starts health-validation and
// exits 0.
func TestRequestValid(t *testing.T) {
	t.Parallel()
	f := healthyHV(t)
	r := runPlugin(t, runOpts{stdin: []byte(validRequest), hv: f})
	wantResponse(t, r)
	f.wantRuns(t, 1)
}

// TestRequestInvalid verifies that every invalid request produces an error
// envelope with exit 1 and an empty raw_output wrapper, and never starts
// health-validation. runPlugin also checks that the error envelope carries the
// supported schema_version, whatever version the request named.
func TestRequestInvalid(t *testing.T) {
	t.Parallel()
	for _, c := range badRequests() {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := healthyHV(t)
			r := runPlugin(t, runOpts{stdin: []byte(c.stdin), hv: f})
			e := wantError(t, r)
			wantReasonContains(t, e, c.wantReason...)
			wantEmptyRawOutput(t, r) // HV never invoked.
			if calls := f.calls(); len(calls) != 0 {
				t.Errorf("health-validation was called %d times (%v), want 0", len(calls), calls)
			}
			// No retry: a retry would add at least one 5s backoff.
			if r.elapsed >= backoff {
				t.Errorf("plugin took %v to reject the request, want no retry", r.elapsed)
			}
		})
	}
}

// TestRequestParamsIgnored verifies that params keys are ignored, the run
// proceeds, and stderr notes the ignored keys.
func TestRequestParamsIgnored(t *testing.T) {
	t.Parallel()
	f := healthyHV(t)
	r := runPlugin(t, runOpts{stdin: []byte(paramsExtraRequest), hv: f})
	wantResponse(t, r)
	f.wantRuns(t, 1)
	wantIgnoredNote(t, r, "ignored params note", "foo", "param")
}

// TestRequestUnknownField verifies that unknown fields are ignored at every
// level, in the envelope and in request.
func TestRequestUnknownField(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		stdin string
	}{
		{name: "envelope", stdin: unknownEnvelopeFieldRequest},
		{name: "request", stdin: unknownRequestFieldRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := healthyHV(t)
			r := runPlugin(t, runOpts{stdin: []byte(tc.stdin), hv: f})
			if got := len(wantResponse(t, r).Measurements); got != cleanMeasurements {
				t.Errorf("stdin %s: measurements = %d, want %d", tc.stdin, got, cleanMeasurements)
			}
			f.wantRuns(t, 1)
		})
	}
}

// maxRequestBytes is the plugin's stdin limit.
const maxRequestBytes = 1 << 20

// paddedRequest returns a valid request envelope of exactly n bytes, padded
// in an unknown envelope field.
func paddedRequest(t *testing.T, n int) []byte {
	t.Helper()
	const head = `{"schema_version":"v1","request":{"test_id":"dsx-hv-passive-check","params":{}},"pad":"`
	const tail = `"}`
	pad := n - len(head) - len(tail)
	if pad < 0 {
		t.Fatalf("request size %d is too small", n)
	}
	return []byte(head + strings.Repeat("x", pad) + tail)
}

// TestRequestSizeLimit verifies that a valid request of exactly 1 MiB is
// accepted (so a plugin reading stdin through a smaller buffer, such as
// bufio.Scanner's 64 KiB default, fails), and one byte more is rejected before
// health-validation is started.
func TestRequestSizeLimit(t *testing.T) {
	t.Parallel()
	t.Run("exactly 1 MiB", func(t *testing.T) {
		t.Parallel()
		f := healthyHV(t)
		r := runPlugin(t, runOpts{stdin: paddedRequest(t, maxRequestBytes), hv: f})
		if len(wantResponse(t, r).Measurements) != cleanMeasurements {
			t.Errorf("measurements = %d, want %d", len(r.resp.Measurements), cleanMeasurements)
		}
		f.wantRuns(t, 1)
	})
	t.Run("1 MiB plus 1 byte", func(t *testing.T) {
		t.Parallel()
		f := healthyHV(t)
		r := runPlugin(t, runOpts{stdin: paddedRequest(t, maxRequestBytes+1), hv: f})
		wantReasonContains(t, wantError(t, r), "invalid request")
		wantEmptyRawOutput(t, r) // HV never invoked.
		if n := len(f.calls()); n != 0 {
			t.Errorf("health-validation called %d times, want 0", n)
		}
	})
}

// TestRequestMalformedStdin verifies that malformed stdin produces an error
// envelope with exit 1, nothing else on stdout (checked by runPlugin), and an
// empty raw_output wrapper.
func TestRequestMalformedStdin(t *testing.T) {
	t.Parallel()
	for _, c := range malformedStdin() {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := healthyHV(t)
			r := runPlugin(t, runOpts{stdin: []byte(c.stdin), hv: f})
			wantError(t, r)
			wantEmptyRawOutput(t, r) // HV never invoked.
			if n := len(f.calls()); n != 0 {
				t.Errorf("health-validation called %d times, want 0", n)
			}
		})
	}
}

// TestRequestValidatedBeforeBinaryLookup verifies that with an invalid request
// and either a missing plugin config or a valid config naming a missing
// health-validation binary, the request error is reported.
func TestRequestValidatedBeforeBinaryLookup(t *testing.T) {
	t.Parallel()
	missing := filepath.Join(t.TempDir(), "no-such-dir", "health-validation")
	for _, tc := range []struct {
		name string
		o    runOpts
	}{
		{"missing plugin config", runOpts{omitConfig: true}},
		{"missing health-validation binary", runOpts{hvPath: missing}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			o := tc.o
			o.stdin = []byte(requestEnvelope(`{"params":{}}`))
			e := wantError(t, runPlugin(t, o))
			wantReasonContains(t, e, "invalid request")
			if strings.Contains(e.Reason, "not found") || strings.Contains(e.Reason, "plugin config") || strings.Contains(e.Reason, missing) {
				t.Errorf("reason = %q, want the request error, not the plugin config / binary lookup error", e.Reason)
			}
		})
	}
}

// TestStrayArgs verifies that stray arguments/flags are ignored with a note on
// stderr, and the run proceeds normally.
func TestStrayArgs(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"--foo", "bar"}, {"run"}, {"-h"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			t.Parallel()
			f := healthyHV(t)
			r := runPlugin(t, runOpts{stdin: []byte(validRequest), hv: f, args: args, limit: 60 * time.Second})
			wantResponse(t, r)
			f.wantRuns(t, 1)
			wantIgnoredNote(t, r, "ignored argv note", args[0], "arg")
		})
	}
}
