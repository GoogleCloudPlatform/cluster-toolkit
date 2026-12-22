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

// Tests for the output contract, process behavior and cross-cutting
// invariants.
//
// The core envelope and exit-code invariants hold for every run, so the
// harness checks them rather than a test here: runPlugin checks that stdout
// is exactly one envelope satisfying the response schema, and that a
// response comes with exit code 0 and an error with exit code 1.

package e2etest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestStderrDiagnostics checks that diagnostic notes and warnings all go to
// stderr, while stdout stays one envelope.
func TestStderrDiagnostics(t *testing.T) {
	t.Parallel()
	req := requestWithoutLog()
	req["parameters"] = obj{"futureParam": "val"}
	journeyOf(req)[fieldDiagnosis] = arr{diagnosed(nodeTarget, verdict("my_odd_verdict", "HARDWARE_FAULT"))}
	journeyOf(req)[fieldFailures] = arr{failure("some_check", nodeTarget, strings.Repeat("x", 2000))}

	r := runPlugin(t, invocation{stdin: envelope(t, req), args: []string{"stray-argument"}})

	wantBehaviors(t, r, unspecified)
	wantStderrContains(t, r, "stray-argument", "futureParam", "HARDWARE_FAULT", "my_odd_verdict")
	wantTruncationWarning(t, r)
	if !journeyLogWarningRE.Match(r.stderr) {
		t.Errorf("stderr has no warning about the journey log (no match for %s)\nstderr: %.4000s", journeyLogWarningRE, r.stderr)
	}
}

// nested returns open repeated depth times, then leaf, then closing repeated
// depth times.
func nested(open, leaf, closing string, depth int) string {
	return strings.Repeat(open, depth) + leaf + strings.Repeat(closing, depth)
}

// TestHostileInputNeverPanics checks that null fields, values of unexpected
// types and deeply nested values end in one envelope, never in a panic or a
// stack trace. A panic would also break the output contract that runPlugin
// checks.
func TestHostileInputNeverPanics(t *testing.T) {
	t.Parallel()
	const depth = 100_000
	deepObject := nested(`{"a":`, `1`, `}`, depth)
	deepArray := nested(`[`, ``, `]`, depth)
	// The fixtures are built as text, because encoding/json refuses to
	// marshal the deeply nested ones.
	const placeholder = `"@@VALUE@@"`
	withJourneyField := func(field, value string) string {
		req := requestWithoutLog()
		journeyOf(req)[field] = rawJSON(placeholder)
		return strings.Replace(envelope(t, req), placeholder, value, 1)
	}
	withRequestField := func(field, value string) string {
		req := requestWithoutLog()
		req[field] = rawJSON(placeholder)
		return strings.Replace(envelope(t, req), placeholder, value, 1)
	}

	// A wrong type in a field the plugin uses is an error.
	rejected := []struct {
		name  string
		stdin string
	}{
		{name: "all_fields_null", stdin: `{"schema_version":null,"request":{"context":null,"journey":null,"parameters":null}}`},
		{name: "context_fields_null", stdin: `{"schema_version":"v1","request":{"context":{"action":null,"node":null,"targets":null},"journey":{"failures":null,"diagnosis":null,"actions_taken":null,"journey_log_dir":null},"parameters":null}}`},
		{name: "request_is_array", stdin: `{"schema_version":"v1","request":[]}`},
		{name: "context_is_string", stdin: withRequestField("context", `"report-faulty-host"`)},
		{name: "journey_is_array", stdin: withRequestField("journey", `[]`)},
		{name: "failures_is_object", stdin: withJourneyField(fieldFailures, `{"check_id":"x","entity":{"node":{}}}`)},
		{name: "failures_is_string", stdin: withJourneyField(fieldFailures, `"gpu_xid_79"`)},
		{name: "failure_is_null", stdin: withJourneyField(fieldFailures, `[null]`)},
		{name: "failure_is_string", stdin: withJourneyField(fieldFailures, `["gpu_xid_79"]`)},
		{name: "check_id_is_number", stdin: withJourneyField(fieldFailures, `[{"check_id":79,"entity":{"node":{}}}]`)},
		{name: "entity_is_string", stdin: withJourneyField(fieldFailures, `[{"check_id":"x","entity":"node"}]`)},
		{name: "gpu_is_string", stdin: withJourneyField(fieldFailures, `[{"check_id":"x","entity":{"gpu":"GPU-3333"}}]`)},
		{name: "uuid_is_number", stdin: withJourneyField(fieldFailures, `[{"check_id":"x","entity":{"gpu":{"uuid":3333}}}]`)},
		{name: "actions_taken_is_object", stdin: withJourneyField(fieldActionsTaken, `{"action":"a","timestamp":"t"}`)},
		{name: "action_taken_is_null", stdin: withJourneyField(fieldActionsTaken, `[null]`)},
		{name: "timestamp_is_number", stdin: withJourneyField(fieldActionsTaken, `[{"action":"a","timestamp":1761095712}]`)},
		{name: "deeply_nested_request", stdin: `{"schema_version":"v1","request":` + deepObject + `}`},
		{name: "deeply_nested_failures", stdin: withJourneyField(fieldFailures, deepArray)},
		{name: "deeply_nested_array", stdin: deepArray},
	}
	for _, tc := range rejected {
		t.Run("rejected/"+tc.name, func(t *testing.T) {
			t.Parallel()

			r := runPlugin(t, invocation{stdin: tc.stdin})

			wantError(t, r)
			wantNoStackTrace(t, "stderr", r.stderr)
		})
	}

	// Whether a wrong type in an unused or optional field is rejected is left
	// unspecified. Either way the output is one envelope and no stack trace.
	unspecifiedOutcome := []struct {
		name  string
		stdin string
	}{
		{name: "attempt_is_string", stdin: withJourneyField("attempt", `"2"`)},
		{name: "journey_id_is_number", stdin: withJourneyField("journey_id", `7`)},
		{name: "values_is_array", stdin: withJourneyField(fieldFailures, `[{"check_id":"x","entity":{"node":{}},"values":[1,2]}]`)},
		{name: "deeply_nested_values", stdin: withJourneyField(fieldFailures, `[{"check_id":"x","entity":{"node":{}},"values":`+deepObject+`}]`)},
		{name: "messages_is_string", stdin: withJourneyField(fieldFailures, `[{"check_id":"x","entity":{"node":{}},"messages":"one message"}]`)},
		{name: "message_is_number", stdin: withJourneyField(fieldFailures, `[{"check_id":"x","entity":{"node":{}},"messages":[79]}]`)},
		{name: "node_is_not_empty", stdin: withJourneyField(fieldFailures, `[{"check_id":"x","entity":{"node":{"name":"n"}}}]`)},
		{name: "gpu_index_is_string", stdin: withJourneyField(fieldFailures, `[{"check_id":"x","entity":{"gpu":{"uuid":"GPU-1","index":"1"}}}]`)},
		{name: "diagnosis_is_object", stdin: withJourneyField(fieldDiagnosis, `{"entity":{"node":{}},"verdicts":[]}`)},
		{name: "diagnosed_entity_is_null", stdin: withJourneyField(fieldDiagnosis, `[null]`)},
		{name: "diagnosis_without_entity", stdin: withJourneyField(fieldDiagnosis, `[{"verdicts":[{"id":"x","category":"PERFORMANCE"}]}]`)},
		{name: "verdicts_is_object", stdin: withJourneyField(fieldDiagnosis, `[{"entity":{"node":{}},"verdicts":{"id":"x"}}]`)},
		{name: "category_is_number", stdin: withJourneyField(fieldDiagnosis, `[{"entity":{"node":{}},"verdicts":[{"id":"x","category":3}]}]`)},
		{name: "journey_log_dir_is_number", stdin: withJourneyField(fieldJourneyLogDir, `7`)},
		{name: "parameters_is_array", stdin: withRequestField("parameters", `[]`)},
		{name: "parameter_is_number", stdin: withRequestField("parameters", `{"retries":3}`)},
		{name: "duplicate_keys", stdin: `{"schema_version":"v2","schema_version":"v1","request":{},"request":` + mustJSON(t, requestWithoutLog()) + `}`},
	}
	for _, tc := range unspecifiedOutcome {
		t.Run("unspecified/"+tc.name, func(t *testing.T) {
			t.Parallel()

			r := runPlugin(t, invocation{stdin: tc.stdin})

			wantNoStackTrace(t, "stderr", r.stderr)
		})
	}
}

// TestLargeRequest checks that a request of several megabytes is read whole
// and answered within the engine's timeout.
func TestLargeRequest(t *testing.T) {
	t.Parallel()
	failures, want := numberedFailures(4000, 1000, "a")
	req := requestWithoutLog()
	journeyOf(req)[fieldFailures] = failures
	var verdicts []obj
	for i := 0; i < 20000; i++ {
		verdicts = append(verdicts, verdict("v", "PERFORMANCE"))
	}
	journeyOf(req)[fieldDiagnosis] = arr{diagnosed(nodeTarget, verdicts...)}

	r := run(t, req)

	wantTailOmitted(t, r, want)
	wantBehaviors(t, r, "PERFORMANCE")
}

// TestDeterministicOutput checks that the same request gives byte-identical
// stdout on every run, for responses and for errors.
func TestDeterministicOutput(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		wantErr bool
		request func(t *testing.T) obj
	}{
		{name: "response_without_log", request: func(*testing.T) obj { return requestWithoutLog() }},
		{name: "response_with_log", request: func(t *testing.T) obj { return canonicalRequest(defaultJourneyLog(t).dir) }},
		{name: "response_with_truncation", request: func(t *testing.T) obj {
			req := requestWithoutLog()
			journeyOf(req)[fieldFailures], _ = numberedFailures(60, 2000, "'")
			return req
		}},
		{name: "validation_error", wantErr: true, request: func(*testing.T) obj {
			req := requestWithoutLog()
			nodeOf(req)[fieldZone] = "BAD ZONE"
			return req
		}},
		{name: "journey_log_error", wantErr: true, request: func(t *testing.T) obj {
			return canonicalRequest(filepath.Join(t.TempDir(), "missing"))
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			inv := invocation{stdin: envelope(t, tc.request(t))}

			first := runPlugin(t, inv)
			second := runPlugin(t, inv)
			third := runPlugin(t, inv)

			if tc.wantErr {
				wantError(t, first)
			} else {
				wantCommand(t, first)
			}
			wantSameStdout(t, second, first)
			wantSameStdout(t, third, first)
		})
	}
}

// TestWritesOnlyTheTarball checks that the journey log tarball is the one
// file the plugin writes. It creates and modifies nothing in its working
// directory, its temporary and home directories or its plugin directory,
// and with no journey log it writes nothing at all. One run doesn't affect
// the next.
func TestWritesOnlyTheTarball(t *testing.T) {
	t.Parallel()
	cwd, tmpDir, homeDir := t.TempDir(), t.TempDir(), t.TempDir()
	bin := stagePlugin(t)
	log := defaultJourneyLog(t)
	watched := []string{cwd, tmpDir, homeDir, filepath.Dir(bin)}
	before := make(map[string]map[string]string)
	for _, dir := range watched {
		before[dir] = snapshotTree(t, dir)
	}
	runIn := func(req obj) *result {
		return runPlugin(t, invocation{
			stdin: envelope(t, req),
			env:   []string{"TMPDIR=" + tmpDir, "HOME=" + homeDir},
			dir:   cwd,
			bin:   bin,
		})
	}
	invalid := canonicalRequest(log.dir)
	contextOf(invalid)[fieldAction] = "reboot-os"

	withoutLog := runIn(requestWithoutLog())
	rejected := runIn(invalid)
	log.wantUntouched(t)
	withLog := runIn(canonicalRequest(log.dir))
	missingLog := runIn(canonicalRequest(filepath.Join(log.parent, "missing")))
	withoutLogAgain := runIn(requestWithoutLog())

	// Each run reports what its own request says, whatever ran before it.
	wantLogPath(t, withoutLog, "")
	wantError(t, rejected)
	wantLogPath(t, withLog, log.tarball)
	wantError(t, missingLog)
	wantSameStdout(t, withoutLogAgain, withoutLog)
	log.wantPackaged(t)
	for _, dir := range watched {
		if diff := cmpSnapshots(before[dir], snapshotTree(t, dir)); diff != "" {
			t.Errorf("plugin changed files under %s (-before +after):\n%s", dir, diff)
		}
	}
}

// TestWorkingDirectoryIndependence checks that the output doesn't depend on
// the working directory, including one the plugin can't write to and one
// that no longer exists. The tests run as whatever user runs them; nothing
// here needs root.
func TestWorkingDirectoryIndependence(t *testing.T) {
	t.Parallel()
	log := defaultJourneyLog(t)
	stdin := envelope(t, canonicalRequest(log.dir))
	baseline := runPlugin(t, invocation{stdin: stdin})
	wantLogPath(t, baseline, log.tarball)

	t.Run("root_directory", func(t *testing.T) {
		t.Parallel()

		r := runPlugin(t, invocation{stdin: stdin, dir: "/"})

		wantSameStdout(t, r, baseline)
	})

	t.Run("unwritable_directory", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		if err := os.Chmod(dir, 0o555); err != nil {
			t.Fatalf("chmod %s: %v", dir, err)
		}

		r := runPlugin(t, invocation{stdin: stdin, dir: dir})

		wantSameStdout(t, r, baseline)
	})

	t.Run("deleted_directory", func(t *testing.T) {
		t.Parallel()
		// A shell starts in dir, removes it, and then becomes the plugin, so
		// the plugin's working directory no longer exists.
		dir := filepath.Join(t.TempDir(), "gone")
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
		bin := stagePlugin(t)

		r := runPlugin(t, invocation{
			stdin: stdin,
			dir:   dir,
			bin:   "/bin/sh",
			args:  []string{"-c", `rmdir "$1" && shift && exec "$@"`, "sh", dir, bin},
		})

		wantSameStdout(t, r, baseline)
	})
}

// TestEnvironmentIndependence checks that the plugin reads no environment
// variable. The output is the same with no environment at all and with
// variables that gcloud, the Go runtime's locale handling or a sibling
// plugin would react to.
func TestEnvironmentIndependence(t *testing.T) {
	t.Parallel()
	log := defaultJourneyLog(t)
	stdin := envelope(t, canonicalRequest(log.dir))
	baseline := runPlugin(t, invocation{stdin: stdin})
	wantLogPath(t, baseline, log.tarball)
	tests := []struct {
		name string
		env  []string
	}{
		{name: "empty_environment", env: nil},
		{name: "gcloud_configuration", env: []string{
			"CLOUDSDK_CORE_PROJECT=other-project",
			"CLOUDSDK_COMPUTE_ZONE=europe-west4-b",
			"CLOUDSDK_COMPUTE_INSTANCE=other-instance",
			"GOOGLE_CLOUD_PROJECT=other-project",
		}},
		{name: "sibling_plugin_and_proxy", env: []string{
			"GCE_METADATA_HOST=127.0.0.1:1",
			"HTTP_PROXY=http://127.0.0.1:1",
			"HTTPS_PROXY=http://127.0.0.1:1",
			"JOURNEY_LOG_DIR=/nonexistent",
			"DISRUPTION_SCHEDULE=FUTURE",
		}},
		{name: "locale_and_time_zone", env: []string{"LANG=tr_TR.UTF-8", "LC_ALL=tr_TR.UTF-8", "TZ=Asia/Kolkata"}},
		{name: "unusable_home_and_tmpdir", env: []string{"HOME=/nonexistent", "TMPDIR=/nonexistent", "XDG_CONFIG_HOME=/nonexistent"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := runPlugin(t, invocation{stdin: stdin, env: tc.env, exactEnv: true})

			wantSameStdout(t, r, baseline)
		})
	}
}
