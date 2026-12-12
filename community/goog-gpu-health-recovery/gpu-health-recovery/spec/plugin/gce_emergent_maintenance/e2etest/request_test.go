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

// CLI subcommand and request validation tests for `check`.
//
// Every rejected request must fail before collection: the fake MDS gets no
// request and raw_output is the empty "mds" wrapper.

package e2etest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"community/goog-gpu-health-recovery/gpu-health-recovery/spec/plugin/gce_emergent_maintenance/e2etest/fakemds"
)

// TestCheckValidRequest checks that `check` with the canonical request queries
// the MDS once and writes a TestPluginResponse.
func TestCheckValidRequest(t *testing.T) {
	t.Parallel()
	mds := startMDS(t, fakemds.Step{Body: t1EmergentPending})

	r := runPlugin(t, checkMDS(mds, reqValidMDS))

	wantValues(t, r, t1Values)
	wantRequests(t, mds, 1)
}

// TestMissingSubcommand checks that no CLI argument produces a TestPluginError,
// in an error envelope like every other error.
func TestMissingSubcommand(t *testing.T) {
	t.Parallel()
	mds := startMDS(t, fakemds.Step{Body: t1EmergentPending})
	inv := checkMDS(mds, reqValidMDS)
	inv.args = nil

	r := runPlugin(t, inv)

	wantReason(t, r, `unsupported subcommand "", want "check" or "execute"`)
	wantRejectedWithoutQuery(t, r, mds)
}

// TestUnsupportedSubcommand checks that an unrecognized subcommand, or extra
// arguments after `check`, produces a TestPluginError. The reason quotes all
// the arguments joined by single spaces.
func TestUnsupportedSubcommand(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		args       []string
		wantReason string
	}{
		{name: "foo", args: []string{"foo"}, wantReason: `unsupported subcommand "foo", want "check" or "execute"`},
		{name: "flag_spelling", args: []string{"--check"}, wantReason: `unsupported subcommand "--check", want "check" or "execute"`},
		{name: "check_with_extra_arg", args: []string{"check", "extra"}, wantReason: `unsupported subcommand "check extra", want "check" or "execute"`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mds := startMDS(t, fakemds.Step{Body: t1EmergentPending})
			inv := checkMDS(mds, reqValidMDS)
			inv.args = tc.args

			r := runPlugin(t, inv)

			wantReason(t, r, tc.wantReason)
			wantRejectedWithoutQuery(t, r, mds)
		})
	}
}

// TestExecuteSubcommandIsolated checks that `execute` is routed to the CTM
// handler, which rejects a test plugin request with exit code 1 and never
// queries upcoming-maintenance. The execute output format is tested in
// execute_*_test.go, so this test doesn't parse stdout.
func TestExecuteSubcommandIsolated(t *testing.T) {
	t.Parallel()
	mds := startMDS(t, fakemds.Step{Body: t1EmergentPending})
	inv := checkMDS(mds, reqValidMDS)
	inv.args = []string{"execute"}

	r := startPlugin(t, inv).wait(runDeadline)

	if r.exitCode != 1 {
		t.Errorf("exit code = %d, want 1\n%s", r.exitCode, r)
	}
	if bytes.Contains(r.stdout, []byte("unsupported subcommand")) {
		t.Errorf("execute was rejected as an unsupported subcommand, want it routed to the execute handler\n%s", r)
	}
	wantRequests(t, mds, 0)
}

// TestUnsupportedSchemaVersion checks that a missing or unsupported
// schema_version is a TestPluginError. The reason quotes the value, and an
// omitted or null value as "". The version is checked before anything inside
// request, so the last cases report the version although their request is
// invalid too. The harness checks that the error envelope itself carries
// schema_version "v1". A schema_version of another JSON type is in
// TestSchemaInvalidRequest.
func TestUnsupportedSchemaVersion(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		stdin string
		// quoted is the value as the reason quotes it.
		quoted string
	}{
		{name: "missing", stdin: `{"request":{"test_id":"emergent-maintenance-check","params":{"source":"mds"}}}`, quoted: `""`},
		{name: "empty", stdin: `{"schema_version":"","request":{"test_id":"emergent-maintenance-check","params":{"source":"mds"}}}`, quoted: `""`},
		{name: "v2", stdin: `{"schema_version":"v2","request":{"test_id":"emergent-maintenance-check","params":{"source":"mds"}}}`, quoted: `"v2"`},
		{name: "1", stdin: `{"schema_version":"1","request":{"test_id":"emergent-maintenance-check","params":{"source":"mds"}}}`, quoted: `"1"`},
		{name: "null", stdin: `{"schema_version":null,"request":{"test_id":"emergent-maintenance-check","params":{"source":"mds"}}}`, quoted: `""`},
		{name: "request_fields_without_envelope", stdin: `{"test_id":"emergent-maintenance-check","params":{"source":"mds"}}`, quoted: `""`},
		{name: "v2_without_request", stdin: `{"schema_version":"v2"}`, quoted: `"v2"`},
		{name: "v2_with_array_request", stdin: `{"schema_version":"v2","request":[]}`, quoted: `"v2"`},
		{name: "v2_with_invalid_request_fields", stdin: `{"schema_version":"v2","request":{"test_id":123,"params":{"source":1}}}`, quoted: `"v2"`},
		{name: "v2_with_unsupported_test_id", stdin: `{"schema_version":"v2","request":{"test_id":"foo","params":{}}}`, quoted: `"v2"`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mds := startMDS(t, fakemds.Step{Body: t1EmergentPending})

			r := runPlugin(t, checkMDS(mds, tc.stdin))

			wantReason(t, r, "unsupported schema_version "+tc.quoted+`, want "v1"`)
			wantRejectedWithoutQuery(t, r, mds)
		})
	}
}

// TestUnsupportedTestID checks that test_id must be exactly
// "emergent-maintenance-check". The reason quotes the value, and an omitted
// or null value as "". A test_id of another JSON type is in
// TestSchemaInvalidRequest.
func TestUnsupportedTestID(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		stdin string
		// quoted is the value as the reason quotes it.
		quoted string
	}{
		{name: "missing", stdin: requestEnvelope(`{"params":{"source":"mds"}}`), quoted: `""`},
		{name: "empty", stdin: requestEnvelope(`{"test_id":"","params":{"source":"mds"}}`), quoted: `""`},
		{name: "foo", stdin: requestEnvelope(`{"test_id":"foo","params":{"source":"mds"}}`), quoted: `"foo"`},
		{name: "other_plugin_test_id", stdin: requestEnvelope(`{"test_id":"dsx-hv-passive-check","params":{"source":"mds"}}`), quoted: `"dsx-hv-passive-check"`},
		{name: "uppercase", stdin: requestEnvelope(`{"test_id":"EMERGENT-MAINTENANCE-CHECK","params":{"source":"mds"}}`), quoted: `"EMERGENT-MAINTENANCE-CHECK"`},
		{name: "leading_space", stdin: requestEnvelope(`{"test_id":" emergent-maintenance-check","params":{"source":"mds"}}`), quoted: `" emergent-maintenance-check"`},
		{name: "null", stdin: requestEnvelope(`{"test_id":null,"params":{"source":"mds"}}`), quoted: `""`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mds := startMDS(t, fakemds.Step{Body: t1EmergentPending})

			r := runPlugin(t, checkMDS(mds, tc.stdin))

			wantReason(t, r, "unsupported test_id "+tc.quoted+`, want "emergent-maintenance-check"`)
			wantRejectedWithoutQuery(t, r, mds)
		})
	}
}

// TestDefaultSource checks that an omitted or empty params["source"] means
// "mds".
func TestDefaultSource(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		stdin string
	}{
		{name: "empty_params", stdin: reqNoSource},
		{name: "empty_source", stdin: reqEmptySource},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mds := startMDS(t, fakemds.Step{Body: t1EmergentPending})

			r := runPlugin(t, checkMDS(mds, tc.stdin))

			wantValues(t, r, t1Values)
			wantSource(t, r, "mds")
			wantRequests(t, mds, 1)
		})
	}
}

// TestUnsupportedSource checks that params["source"] other than "mds" or
// "file" is a TestPluginError. Matching is exact: no case folding and no
// trimming.
func TestUnsupportedSource(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		source string
	}{
		{name: "gke_k8s_api", source: "gke-k8s-api"},
		{name: "auto", source: "auto"},
		{name: "uppercase_mds", source: "MDS"},
		{name: "uppercase_file", source: "FILE"},
		{name: "http", source: "http"},
		{name: "whitespace_only", source: "   "},
		{name: "padded_file", source: " file "},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mds := startMDS(t, fakemds.Step{Body: t1EmergentPending})

			r := runPlugin(t, checkMDS(mds, requestWithSource(t, tc.source)))

			wantReason(t, r, fmt.Sprintf(`unsupported params["source"] %q, want "mds" or "file"`, tc.source))
			wantRejectedWithoutQuery(t, r, mds)
		})
	}
}

// TestExtraParamIgnored checks that each unknown params key is ignored and
// noted on stderr.
func TestExtraParamIgnored(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		stdin    string
		wantKeys []string
	}{
		{
			name:     "single_extra_key",
			stdin:    reqExtraParam,
			wantKeys: []string{"futureParam"},
		},
		{
			name:     "multiple_extra_keys",
			stdin:    requestEnvelope(`{"test_id":"emergent-maintenance-check","params":{"source":"mds","futureParam":"val","secondParam":"other"}}`),
			wantKeys: []string{"futureParam", "secondParam"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mds := startMDS(t, fakemds.Step{Body: t1EmergentPending})

			r := runPlugin(t, checkMDS(mds, tc.stdin))

			wantValues(t, r, t1Values)
			wantRequests(t, mds, 1)
			wantStderrContains(t, r, tc.wantKeys...)
		})
	}
}

// TestUnknownFieldIgnored checks that an unknown field is ignored, in the
// envelope and in request.
func TestUnknownFieldIgnored(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		stdin string
	}{
		{name: "in_envelope", stdin: reqUnknownEnvelopeField},
		{name: "in_request", stdin: reqUnknownRequestField},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mds := startMDS(t, fakemds.Step{Body: t1EmergentPending})

			r := runPlugin(t, checkMDS(mds, tc.stdin))

			wantValues(t, r, t1Values)
			wantRequests(t, mds, 1)
		})
	}
}

// schemaInvalidRequests holds envelopes that violate the
// test-plugin-request/v1 schema with a field of the wrong JSON type, with no
// request, or with no params. Every params value must be a string, including
// the values of keys the plugin ignores.
var schemaInvalidRequests = []struct {
	name  string
	stdin string
	// wantReason is the TestPluginError reason, which ends with the rejected
	// value as compact JSON.
	wantReason string
}{
	{name: "schema_version_number", stdin: `{"schema_version":1,"request":{"test_id":"emergent-maintenance-check","params":{"source":"mds"}}}`, wantReason: `decoding request: schema_version must be a string, got 1`},
	{name: "request_omitted", stdin: `{"schema_version":"v1"}`, wantReason: `decoding request: request is required and must be an object`},
	{name: "request_null", stdin: `{"schema_version":"v1","request":null}`, wantReason: `decoding request: request is required and must be an object`},
	{name: "request_array", stdin: requestEnvelope(`[]`), wantReason: `decoding request: request must be an object, got []`},
	{name: "request_string", stdin: requestEnvelope(`"check"`), wantReason: `decoding request: request must be an object, got "check"`},
	{name: "test_id_number", stdin: requestEnvelope(`{"test_id":123,"params":{"source":"mds"}}`), wantReason: `decoding request: request.test_id must be a string, got 123`},
	{name: "params_omitted", stdin: requestEnvelope(`{"test_id":"emergent-maintenance-check"}`), wantReason: `decoding request: request.params is required and must be an object`},
	{name: "params_null", stdin: requestEnvelope(`{"test_id":"emergent-maintenance-check","params":null}`), wantReason: `decoding request: request.params is required and must be an object`},
	{name: "params_array", stdin: requestEnvelope(`{"test_id":"emergent-maintenance-check","params":[]}`), wantReason: `decoding request: request.params must be an object, got []`},
	{name: "params_string", stdin: requestEnvelope(`{"test_id":"emergent-maintenance-check","params":"mds"}`), wantReason: `decoding request: request.params must be an object, got "mds"`},
	{name: "params_number", stdin: requestEnvelope(`{"test_id":"emergent-maintenance-check","params":123}`), wantReason: `decoding request: request.params must be an object, got 123`},
	{name: "source_number", stdin: requestEnvelope(`{"test_id":"emergent-maintenance-check","params":{"source":1}}`), wantReason: `decoding request: request.params["source"] must be a string, got 1`},
	{name: "source_bool", stdin: requestEnvelope(`{"test_id":"emergent-maintenance-check","params":{"source":true}}`), wantReason: `decoding request: request.params["source"] must be a string, got true`},
	{name: "source_null", stdin: requestEnvelope(`{"test_id":"emergent-maintenance-check","params":{"source":null}}`), wantReason: `decoding request: request.params["source"] must be a string, got null`},
	{name: "ignored_param_number", stdin: requestEnvelope(`{"test_id":"emergent-maintenance-check","params":{"source":"mds","futureParam":1}}`), wantReason: `decoding request: request.params["futureParam"] must be a string, got 1`},
	{name: "ignored_param_null", stdin: requestEnvelope(`{"test_id":"emergent-maintenance-check","params":{"source":"mds","futureParam":null}}`), wantReason: `decoding request: request.params["futureParam"] must be a string, got null`},
	{name: "ignored_param_object", stdin: requestEnvelope(`{"test_id":"emergent-maintenance-check","params":{"source":"mds","futureParam":{"nested":true}}}`), wantReason: `decoding request: request.params["futureParam"] must be a string, got {"nested":true}`},
}

// TestSchemaInvalidRequest checks that an envelope or request field of the
// wrong JSON type, a null or non-string value of any params key, or an
// envelope without request or a request without params, is a TestPluginError.
// The reason names the field and ends with the rejected value.
func TestSchemaInvalidRequest(t *testing.T) {
	t.Parallel()
	for _, tc := range schemaInvalidRequests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mds := startMDS(t, fakemds.Step{Body: t1EmergentPending})

			r := runPlugin(t, checkMDS(mds, tc.stdin))

			wantReason(t, r, tc.wantReason)
			wantRejectedWithoutQuery(t, r, mds)
		})
	}
}

// TestMalformedStdin checks that stdin that is not exactly one JSON object is
// a "decoding request" TestPluginError.
func TestMalformedStdin(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		stdin string
	}{
		{name: "empty", stdin: ""},
		{name: "whitespace_only", stdin: " \n\t "},
		{name: "null", stdin: "null"},
		{name: "truncated", stdin: `{"schema_version":"v1"`},
		{name: "array", stdin: "[]"},
		{name: "two_objects", stdin: "{}{}"},
		{name: "trailing_junk", stdin: reqValidMDS + "junk"},
		{name: "utf8_bom", stdin: "\xef\xbb\xbf" + reqValidMDS},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mds := startMDS(t, fakemds.Step{Body: t1EmergentPending})

			r := runPlugin(t, checkMDS(mds, tc.stdin))

			if e := wantError(t, r); !strings.HasPrefix(e.Reason, "decoding request: ") {
				t.Errorf("reason = %q, want prefix %q", e.Reason, "decoding request: ")
			}
			wantRejectedWithoutQuery(t, r, mds)
		})
	}
}

// TestRequestValidatedBeforePluginConfig checks that an invalid request fails
// with the request validation error even when the plugin config is unusable
// too, and raw_output names source "mds". A config file that is itself
// invalid is covered by TestRequestValidatedBeforeInvalidPluginConfig.
func TestRequestValidatedBeforePluginConfig(t *testing.T) {
	t.Parallel()
	const (
		badTestIDMDS  = `{"schema_version":"v1","request":{"test_id":"foo","params":{"source":"mds"}}}`
		badTestIDFile = `{"schema_version":"v1","request":{"test_id":"foo","params":{"source":"file"}}}`
	)
	tests := []struct {
		name   string
		stdin  string
		config func(t *testing.T) map[string]string
	}{
		{
			name:  "mds_mode_unreachable_host",
			stdin: badTestIDMDS,
			config: func(t *testing.T) map[string]string {
				return map[string]string{metadataHostKey: refusingAddr(t)}
			},
		},
		{
			name:  "mds_mode_invalid_host",
			stdin: badTestIDMDS,
			config: func(*testing.T) map[string]string {
				return map[string]string{metadataHostKey: "https://169.254.169.254"}
			},
		},
		{
			name:  "file_mode_omitted_path",
			stdin: badTestIDFile,
			config: func(t *testing.T) map[string]string {
				return map[string]string{metadataHostKey: refusingAddr(t)}
			},
		},
		{
			name:  "file_mode_missing_file",
			stdin: badTestIDFile,
			config: func(t *testing.T) map[string]string {
				return map[string]string{metadataHostKey: refusingAddr(t), emFilePathKey: t.TempDir() + "/missing.json"}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := runPlugin(t, invocation{args: []string{"check"}, stdin: tc.stdin, config: tc.config(t)})

			wantReasonContains(t, r, "unsupported test_id")
			wantRawOutput(t, r, "mds", "")
		})
	}
}

// maxRequestBytes is the largest request the plugin reads from stdin.
const maxRequestBytes = 1 << 20

// paddedRequest returns the canonical mds request followed by spaces to a
// total of size bytes.
func paddedRequest(size int) string {
	return reqValidMDS + strings.Repeat(" ", size-len(reqValidMDS))
}

// TestStdinSizeLimit checks that the plugin accepts a request of exactly
// 1 MiB and rejects one that is a byte larger without parsing it.
func TestStdinSizeLimit(t *testing.T) {
	t.Parallel()
	t.Run("at_limit", func(t *testing.T) {
		t.Parallel()
		mds := startMDS(t, fakemds.Step{Body: t1EmergentPending})

		r := runPlugin(t, checkMDS(mds, paddedRequest(maxRequestBytes)))

		wantValues(t, r, t1Values)
		wantRequests(t, mds, 1)
	})
	t.Run("one_byte_over", func(t *testing.T) {
		t.Parallel()
		mds := startMDS(t, fakemds.Step{Body: t1EmergentPending})

		r := runPlugin(t, checkMDS(mds, paddedRequest(maxRequestBytes+1)))

		wantReason(t, r, fmt.Sprintf("decoding request: request is larger than %d bytes", maxRequestBytes))
		wantRejectedWithoutQuery(t, r, mds)
	})
}

// TestRequestFixturesMatchSchema checks the request fixtures against the
// test-plugin-request/v1 schema, so the request tests above exercise what
// they claim: the valid request fixtures are schema-valid and
// schemaInvalidRequests are not.
func TestRequestFixturesMatchSchema(t *testing.T) {
	t.Parallel()
	schema := loadSchemas(t).request
	decode := func(t *testing.T, doc string) any {
		t.Helper()
		var v any
		if err := json.Unmarshal([]byte(doc), &v); err != nil {
			t.Fatalf("fixture %s is not JSON: %v", doc, err)
		}
		return v
	}
	valid := []struct {
		name  string
		stdin string
	}{
		{name: "valid_mds", stdin: reqValidMDS},
		{name: "empty_params", stdin: reqNoSource},
		{name: "empty_source", stdin: reqEmptySource},
		{name: "extra_param", stdin: reqExtraParam},
		{name: "unknown_envelope_field", stdin: reqUnknownEnvelopeField},
		{name: "unknown_request_field", stdin: reqUnknownRequestField},
		{name: "valid_file", stdin: reqValidFile},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			if err := schema.Validate(decode(t, tc.stdin)); err != nil {
				t.Errorf("fixture %s violates the request schema: %v", tc.stdin, err)
			}
		})
	}
	for _, tc := range schemaInvalidRequests {
		t.Run("invalid_"+tc.name, func(t *testing.T) {
			if err := schema.Validate(decode(t, tc.stdin)); err == nil {
				t.Errorf("fixture %s satisfies the request schema, want a violation", tc.stdin)
			}
		})
	}
}
