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

// Execute (CTM recovery plugin) harness for gce-emergent-maintenance-plugin's
// `execute` subcommand.
//
// Process staging, startup, canary `gcloud` detection, panic checking, and
// schema loading are shared in harness_test.go. This file checks the execute
// output contract on every run:
//
//   - runExecute requires stdout to be exactly one JSON object that validates
//     against the shared recovery plugin response schema (spec/schema), with
//     only a response body and exit code 0, or only an error body and exit
//     code 1.
//   - runExecute requires every response.command to match commandRE.
//
// Command fuzzing and verifying that the envelope is written in a single write
// are covered by unit tests and are not repeated here.

package e2etest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"
)

const (
	// maxReasonBytes is the byte cap on error.reason.
	maxReasonBytes = 4096

	// maxStdoutBytes is one Linux pipe buffer. Every envelope fits in it.
	maxStdoutBytes = 64 << 10
)

// commandRE matches valid recovery commands: a valid instance name, and a
// zone that is a bare zone name or a qualified zone path whose project
// segment is at most 63 characters.
var commandRE = regexp.MustCompile(`^gcloud compute instances perform-maintenance [a-z]([-a-z0-9]{0,61}[a-z0-9])? --zone=(projects/[a-z0-9-]{1,63}/zones/)?[a-z]([-a-z0-9]{0,61}[a-z0-9])?$`)

// executeEnvelope is the JSON document the `execute` subcommand writes to stdout.
type executeEnvelope struct {
	SchemaVersion string `json:"schema_version"`
	Response      *struct {
		Command string `json:"command"`
	} `json:"response"`
	Error *struct {
		Reason string `json:"reason"`
	} `json:"error"`
}

// execute returns an `execute` invocation with stdin as the request envelope
// and no plugin config file.
func execute(stdin string) invocation {
	return invocation{args: []string{"execute"}, stdin: stdin}
}

// runExecute runs the plugin to completion and checks the `execute` output
// contract: stdout is exactly one JSON object that is valid under the shared
// response schema, either a response envelope with exit code 0 and a command
// that matches commandRE, or an error envelope with exit code 1.
func runExecute(t *testing.T, inv invocation) *result {
	t.Helper()
	r := startPlugin(t, inv).wait(runDeadline)
	if err := r.decodeExecuteOutput(loadSchemas(t)); err != nil {
		t.Fatalf("output contract: %v\n%s", err, r)
	}
	return r
}

// decodeExecuteOutput checks r against the `execute` output contract and fills
// in env.
func (r *result) decodeExecuteOutput(s schemas) error {
	if len(r.stdout) > maxStdoutBytes {
		return fmt.Errorf("stdout is %d bytes, want at most %d (one pipe buffer)", len(r.stdout), maxStdoutBytes)
	}
	env, err := decodeEnvelope(r.stdout, r.exitCode, s)
	if err != nil {
		if r.signal != 0 {
			return fmt.Errorf("plugin was killed by signal %d: %v", r.signal, err)
		}
		return err
	}
	r.env = env
	return nil
}

// decodeEnvelope checks that stdout is exactly one JSON object that is the
// envelope exitCode calls for: a response envelope for 0 and an error
// envelope for 1. The shared schema accepts an envelope with either body, or
// with both, so the pairing of body and exit code and the byte cap on
// error.reason are checked here.
func decodeEnvelope(stdout []byte, exitCode int, s schemas) (*executeEnvelope, error) {
	doc := bytes.TrimSpace(stdout)
	if len(doc) == 0 || doc[0] != '{' || !json.Valid(doc) {
		return nil, errors.New("stdout is not exactly one JSON object")
	}
	var v any
	if err := json.Unmarshal(doc, &v); err != nil {
		return nil, fmt.Errorf("decode stdout: %v", err)
	}
	env := new(executeEnvelope)
	if err := json.Unmarshal(doc, env); err != nil {
		return nil, fmt.Errorf("decode envelope: %v", err)
	}
	if err := s.recoveryResponse.Validate(v); err != nil {
		return nil, fmt.Errorf("stdout violates the recovery plugin response schema: %v", err)
	}
	switch exitCode {
	case 0:
		if err := validateExecuteSuccess(env); err != nil {
			return nil, err
		}
	case 1:
		if err := validateExecuteError(env, doc); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("exit code = %d, want 0 or 1", exitCode)
	}
	return env, nil
}

func validateExecuteSuccess(env *executeEnvelope) error {
	if env.Response == nil || env.Error != nil {
		return errors.New("exit code 0, but stdout is not an envelope with only a response body")
	}
	if cmd := env.Response.Command; !commandRE.MatchString(cmd) {
		return fmt.Errorf("response.command = %q, want a match for %s", cmd, commandRE)
	}
	return nil
}

func validateExecuteError(env *executeEnvelope, doc []byte) error {
	if env.Error == nil || env.Response != nil {
		return errors.New("exit code 1, but stdout is not an envelope with only an error body")
	}
	reason := env.Error.Reason
	if len(reason) > maxReasonBytes {
		return fmt.Errorf("error.reason is %d bytes, want at most %d", len(reason), maxReasonBytes)
	}
	if !utf8.Valid(doc) {
		return errors.New("stdout is not valid UTF-8 (error.reason truncated inside a character?)")
	}
	// A JSON encoder turns half a character into U+FFFD, so a reason
	// that was cut inside a character ends with one.
	if len(reason) > maxReasonBytes-utf8.UTFMax && strings.HasSuffix(reason, string(utf8.RuneError)) {
		return fmt.Errorf("error.reason ends with U+FFFD at the length cap, want it truncated on a character boundary: %q", reason[len(reason)-32:])
	}
	return nil
}

// ---------------------------------------------------------------------------
// Assertions.

// wantCommand checks that r is a response envelope whose command is exactly
// want.
func wantCommand(t *testing.T, r *result, want string) {
	t.Helper()
	if r.env.Response == nil {
		t.Fatalf("got an error envelope, want a response envelope\n%s", r)
	}
	if got := r.env.Response.Command; got != want {
		t.Errorf("response.command = %q, want %q", got, want)
	}
}

// wantExecuteError checks that r is an error envelope and returns its reason.
func wantExecuteError(t *testing.T, r *result) string {
	t.Helper()
	if r.env.Error == nil {
		t.Fatalf("got a response envelope, want an error envelope\n%s", r)
	}
	return r.env.Error.Reason
}

// wantExecuteReason checks that r is an error envelope with exactly the reason
// want.
func wantExecuteReason(t *testing.T, r *result, want string) {
	t.Helper()
	if got := wantExecuteError(t, r); got != want {
		t.Errorf("reason = %q, want %q", got, want)
	}
}

// wantReasonPrefix checks that r is an error envelope whose reason starts
// with prefix.
func wantReasonPrefix(t *testing.T, r *result, prefix string) {
	t.Helper()
	if got := wantExecuteError(t, r); !strings.HasPrefix(got, prefix) {
		t.Errorf("reason = %q, want prefix %q", got, prefix)
	}
}

// wantReasonAround checks that r is an error envelope whose reason starts
// with prefix and ends with suffix. It is for reasons that quote a value the
// request does not carry.
func wantReasonAround(t *testing.T, r *result, prefix, suffix string) {
	t.Helper()
	got := wantExecuteError(t, r)
	if !strings.HasPrefix(got, prefix) || !strings.HasSuffix(got, suffix) || len(got) < len(prefix)+len(suffix) {
		t.Errorf("reason = %q, want prefix %q and suffix %q", got, prefix, suffix)
	}
}

// wantReasonQuoting checks that r is an error envelope whose reason starts
// with prefix, a space, and value quoted with Go %q.
func wantReasonQuoting(t *testing.T, r *result, prefix, value string) {
	t.Helper()
	wantReasonPrefix(t, r, fmt.Sprintf("%s %q", prefix, value))
}

// wantStderrLacks checks that the plugin's stderr contains none of the
// substrings in subs. Tests apply it to a run whose request does not hold
// the parameters keys that wantStderrContains looks for in another run, to
// show that a match there cannot come from unrelated log text.
func wantStderrLacks(t *testing.T, r *result, subs ...string) {
	t.Helper()
	for _, sub := range subs {
		if bytes.Contains(r.stderr, []byte(sub)) {
			t.Errorf("stderr contains %q, which the request does not hold, so finding it in stderr proves nothing\nstderr: %.4000s", sub, r.stderr)
		}
	}
}
