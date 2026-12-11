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

package gceemergentmaintenance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/google/go-cmp/cmp"
)

func TestDecodeRequest_Success(t *testing.T) {
	tests := []struct {
		name  string
		stdin string
		want  *testPluginRequest
	}{
		{
			name:  "mds_request",
			stdin: requestMDS,
			want: &testPluginRequest{
				TestID: "emergent-maintenance-check",
				Params: map[string]json.RawMessage{"source": json.RawMessage(`"mds"`)},
				source: "mds",
			},
		},
		{
			name:  "file_request",
			stdin: requestFile,
			want: &testPluginRequest{
				TestID: "emergent-maintenance-check",
				Params: map[string]json.RawMessage{"source": json.RawMessage(`"file"`)},
				source: "file",
			},
		},
		{
			name:  "surrounding_whitespace",
			stdin: "\n  " + requestMDS + " \n",
			want: &testPluginRequest{
				TestID: "emergent-maintenance-check",
				Params: map[string]json.RawMessage{"source": json.RawMessage(`"mds"`)},
				source: "mds",
			},
		},
		{
			name:  "empty_params",
			stdin: checkEnvelope(`{"test_id":"emergent-maintenance-check","params":{}}`),
			want: &testPluginRequest{
				TestID: "emergent-maintenance-check",
				Params: map[string]json.RawMessage{},
			},
		},
		{
			name:  "empty_source",
			stdin: checkEnvelope(`{"test_id":"emergent-maintenance-check","params":{"source":""}}`),
			want: &testPluginRequest{
				TestID: "emergent-maintenance-check",
				Params: map[string]json.RawMessage{"source": json.RawMessage(`""`)},
			},
		},
		{
			name:  "null_test_id_decodes_as_empty",
			stdin: checkEnvelope(`{"test_id":null,"params":{"source":"mds"}}`),
			want: &testPluginRequest{
				Params: map[string]json.RawMessage{"source": json.RawMessage(`"mds"`)},
				source: "mds",
			},
		},
		{
			name:  "omitted_test_id_decodes_as_empty",
			stdin: checkEnvelope(`{"params":{}}`),
			want:  &testPluginRequest{Params: map[string]json.RawMessage{}},
		},
		{
			name:  "other_string_params_kept",
			stdin: checkEnvelope(`{"test_id":"emergent-maintenance-check","params":{"source":"file","futureParam":"val","count":"3","empty":""}}`),
			want: &testPluginRequest{
				TestID: "emergent-maintenance-check",
				Params: map[string]json.RawMessage{
					"source":      json.RawMessage(`"file"`),
					"futureParam": json.RawMessage(`"val"`),
					"count":       json.RawMessage(`"3"`),
					"empty":       json.RawMessage(`""`),
				},
				source: "file",
			},
		},
		{
			name:  "unknown_envelope_field_ignored",
			stdin: `{"schema_version":"v1","request":{"test_id":"emergent-maintenance-check","params":{"source":"mds"}},"newField":123}`,
			want: &testPluginRequest{
				TestID: "emergent-maintenance-check",
				Params: map[string]json.RawMessage{"source": json.RawMessage(`"mds"`)},
				source: "mds",
			},
		},
		{
			name:  "unknown_request_field_ignored",
			stdin: checkEnvelope(`{"test_id":"emergent-maintenance-check","params":{"source":"mds"},"newField":{"a":1}}`),
			want: &testPluginRequest{
				TestID: "emergent-maintenance-check",
				Params: map[string]json.RawMessage{"source": json.RawMessage(`"mds"`)},
				source: "mds",
			},
		},
		{
			name:  "unvalidated_values_decoded_verbatim",
			stdin: checkEnvelope(`{"test_id":" foo ","params":{"source":"gke-k8s-api"}}`),
			want: &testPluginRequest{
				TestID: " foo ",
				Params: map[string]json.RawMessage{"source": json.RawMessage(`"gke-k8s-api"`)},
				source: "gke-k8s-api",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := decodeRequest(strings.NewReader(tc.stdin))

			if err != nil {
				t.Fatalf("decodeRequest(%q) failed: %v", tc.stdin, err)
			}
			if diff := cmp.Diff(tc.want, got, cmp.AllowUnexported(testPluginRequest{})); diff != "" {
				t.Errorf("decodeRequest(%q) mismatch (-want +got):\n%s", tc.stdin, diff)
			}
		})
	}
}

func TestDecodeRequest_WrongJSONTypes(t *testing.T) {
	tests := []struct {
		name  string
		stdin string
		want  string
	}{
		// The envelope itself.
		{name: "envelope_array", stdin: `[]`, want: `decoding request: envelope must be a JSON object, got []`},
		{name: "envelope_string", stdin: `"check"`, want: `decoding request: envelope must be a JSON object, got "check"`},
		{name: "envelope_number", stdin: `1`, want: `decoding request: envelope must be a JSON object, got 1`},
		{name: "envelope_boolean", stdin: `true`, want: `decoding request: envelope must be a JSON object, got true`},
		{name: "envelope_null", stdin: `null`, want: `decoding request: envelope must be a JSON object, got null`},
		{name: "envelope_null_padded", stdin: " null\n", want: `decoding request: envelope must be a JSON object, got null`},

		// schema_version.
		{name: "schema_version_number", stdin: `{"schema_version":1,"request":{"test_id":"emergent-maintenance-check","params":{}}}`, want: `decoding request: schema_version must be a string, got 1`},
		{name: "schema_version_boolean", stdin: `{"schema_version":true,"request":{"params":{}}}`, want: `decoding request: schema_version must be a string, got true`},
		{name: "schema_version_array", stdin: `{"schema_version":[ "v1" ],"request":{"params":{}}}`, want: `decoding request: schema_version must be a string, got ["v1"]`},
		{name: "schema_version_object", stdin: `{"schema_version":{"v": 1},"request":{"params":{}}}`, want: `decoding request: schema_version must be a string, got {"v":1}`},

		// request.
		{name: "request_array", stdin: checkEnvelope(`[]`), want: `decoding request: request must be an object, got []`},
		{name: "request_string", stdin: checkEnvelope(`"check"`), want: `decoding request: request must be an object, got "check"`},
		{name: "request_number", stdin: checkEnvelope(`1`), want: `decoding request: request must be an object, got 1`},
		{name: "request_boolean", stdin: checkEnvelope(`false`), want: `decoding request: request must be an object, got false`},

		// request.test_id.
		{name: "test_id_number", stdin: checkEnvelope(`{"test_id":123,"params":{}}`), want: `decoding request: request.test_id must be a string, got 123`},
		{name: "test_id_boolean", stdin: checkEnvelope(`{"test_id":false,"params":{}}`), want: `decoding request: request.test_id must be a string, got false`},
		{name: "test_id_array", stdin: checkEnvelope(`{"test_id":[],"params":{}}`), want: `decoding request: request.test_id must be a string, got []`},

		// request.params.
		{name: "params_array", stdin: checkEnvelope(`{"test_id":"emergent-maintenance-check","params":[]}`), want: `decoding request: request.params must be an object, got []`},
		{name: "params_string", stdin: checkEnvelope(`{"test_id":"emergent-maintenance-check","params":"mds"}`), want: `decoding request: request.params must be an object, got "mds"`},
		{name: "params_number", stdin: checkEnvelope(`{"test_id":"emergent-maintenance-check","params":123}`), want: `decoding request: request.params must be an object, got 123`},
		{name: "params_boolean", stdin: checkEnvelope(`{"params":true}`), want: `decoding request: request.params must be an object, got true`},

		// The first failure is reported: schema_version, request,
		// request.test_id, request.params, then the values in request.params.
		{name: "schema_version_before_request", stdin: `{"schema_version":1,"request":[]}`, want: `decoding request: schema_version must be a string, got 1`},
		{name: "schema_version_before_missing_request", stdin: `{"schema_version":1}`, want: `decoding request: schema_version must be a string, got 1`},
		{name: "schema_version_before_test_id", stdin: `{"schema_version":1,"request":{"test_id":2,"params":[]}}`, want: `decoding request: schema_version must be a string, got 1`},
		{name: "test_id_before_params", stdin: checkEnvelope(`{"test_id":2,"params":[]}`), want: `decoding request: request.test_id must be a string, got 2`},
		{name: "test_id_before_missing_params", stdin: checkEnvelope(`{"test_id":2}`), want: `decoding request: request.test_id must be a string, got 2`},
		{name: "test_id_before_params_value", stdin: checkEnvelope(`{"test_id":2,"params":{"source":3}}`), want: `decoding request: request.test_id must be a string, got 2`},
		{name: "wrong_type_next_to_file_source", stdin: `{"schema_version":1,"request":{"test_id":"emergent-maintenance-check","params":{"source":"file"}}}`, want: `decoding request: schema_version must be a string, got 1`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := decodeRequest(strings.NewReader(tc.stdin))

			if err == nil {
				t.Fatalf("decodeRequest(%q) = %+v, want an error", tc.stdin, got)
			}
			if err.Error() != tc.want {
				t.Errorf("decodeRequest(%q) error = %q, want %q", tc.stdin, err, tc.want)
			}
			if got != nil {
				t.Errorf("decodeRequest(%q) = %+v with an error, want nil", tc.stdin, got)
			}
		})
	}
}

// TestDecodeRequest_UnsupportedSchemaVersion checks that the version is
// reported before anything inside request is looked at.
func TestDecodeRequest_UnsupportedSchemaVersion(t *testing.T) {
	tests := []struct {
		name  string
		stdin string
		want  string
	}{
		{name: "omitted", stdin: `{"request":{"test_id":"emergent-maintenance-check","params":{"source":"mds"}}}`, want: `unsupported schema_version "", want "v1"`},
		{name: "null", stdin: `{"schema_version":null,"request":{"test_id":"emergent-maintenance-check","params":{"source":"mds"}}}`, want: `unsupported schema_version "", want "v1"`},
		{name: "empty", stdin: `{"schema_version":"","request":{"test_id":"emergent-maintenance-check","params":{"source":"mds"}}}`, want: `unsupported schema_version "", want "v1"`},
		{name: "newer", stdin: `{"schema_version":"v2","request":{"test_id":"emergent-maintenance-check","params":{"source":"mds"}}}`, want: `unsupported schema_version "v2", want "v1"`},
		{name: "without_v_prefix", stdin: `{"schema_version":"1","request":{"test_id":"emergent-maintenance-check","params":{"source":"mds"}}}`, want: `unsupported schema_version "1", want "v1"`},
		{name: "padded", stdin: `{"schema_version":"v1 ","request":{"test_id":"emergent-maintenance-check","params":{"source":"mds"}}}`, want: `unsupported schema_version "v1 ", want "v1"`},
		// The version under another key is an unknown field: there is no
		// schema_version.
		{name: "version_under_another_key", stdin: `{"protocol_version":"1","request":{"test_id":"emergent-maintenance-check","params":{"source":"mds"}}}`, want: `unsupported schema_version "", want "v1"`},
		{name: "empty_envelope", stdin: `{}`, want: `unsupported schema_version "", want "v1"`},
		// Request fields outside an envelope: there is no schema_version.
		{name: "request_without_envelope", stdin: `{"test_id":"emergent-maintenance-check","params":{"source":"mds"}}`, want: `unsupported schema_version "", want "v1"`},

		// The version is reported whatever request holds.
		{name: "before_missing_request", stdin: `{"schema_version":"v2"}`, want: `unsupported schema_version "v2", want "v1"`},
		{name: "before_request_of_wrong_type", stdin: `{"schema_version":"v2","request":[]}`, want: `unsupported schema_version "v2", want "v1"`},
		{name: "before_test_id_of_wrong_type", stdin: `{"schema_version":"v2","request":{"test_id":123,"params":{}}}`, want: `unsupported schema_version "v2", want "v1"`},
		{name: "before_missing_params", stdin: `{"schema_version":"v2","request":{"test_id":"emergent-maintenance-check"}}`, want: `unsupported schema_version "v2", want "v1"`},
		{name: "before_params_value_of_wrong_type", stdin: `{"schema_version":"v2","request":{"test_id":"foo","params":{"source":"mds","count":3}}}`, want: `unsupported schema_version "v2", want "v1"`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := decodeRequest(strings.NewReader(tc.stdin))

			if err == nil {
				t.Fatalf("decodeRequest(%q) = %+v, want an error", tc.stdin, got)
			}
			if err.Error() != tc.want {
				t.Errorf("decodeRequest(%q) error = %q, want %q", tc.stdin, err, tc.want)
			}
			if got != nil {
				t.Errorf("decodeRequest(%q) = %+v with an error, want nil", tc.stdin, got)
			}
		})
	}
}

func TestDecodeRequest_InvalidRequestAndParams(t *testing.T) {
	tests := []struct {
		name  string
		stdin string
		want  string
	}{
		// request itself.
		{name: "request_omitted", stdin: `{"schema_version":"v1"}`, want: `decoding request: request is required and must be an object`},
		{name: "request_null", stdin: `{"schema_version":"v1","request":null}`, want: `decoding request: request is required and must be an object`},

		// request.params itself.
		{name: "params_omitted", stdin: checkEnvelope(`{"test_id":"emergent-maintenance-check"}`), want: `decoding request: request.params is required and must be an object`},
		{name: "params_null", stdin: checkEnvelope(`{"test_id":"emergent-maintenance-check","params":null}`), want: `decoding request: request.params is required and must be an object`},
		{name: "empty_request_object", stdin: checkEnvelope(`{}`), want: `decoding request: request.params is required and must be an object`},

		// request.params["source"].
		{name: "source_null", stdin: checkEnvelope(`{"params":{"source":null}}`), want: `decoding request: request.params["source"] must be a string, got null`},
		{name: "source_number", stdin: checkEnvelope(`{"params":{"source":1}}`), want: `decoding request: request.params["source"] must be a string, got 1`},
		{name: "source_boolean", stdin: checkEnvelope(`{"params":{"source":true}}`), want: `decoding request: request.params["source"] must be a string, got true`},
		{name: "source_array", stdin: checkEnvelope(`{"params":{"source":["mds"]}}`), want: `decoding request: request.params["source"] must be a string, got ["mds"]`},
		{name: "source_object", stdin: checkEnvelope(`{"params":{"source":{ "mode": "mds" }}}`), want: `decoding request: request.params["source"] must be a string, got {"mode":"mds"}`},

		// Keys the plugin does not read.
		{name: "other_key_null", stdin: checkEnvelope(`{"params":{"source":"mds","futureParam":null}}`), want: `decoding request: request.params["futureParam"] must be a string, got null`},
		{name: "other_key_number", stdin: checkEnvelope(`{"params":{"source":"mds","count":3}}`), want: `decoding request: request.params["count"] must be a string, got 3`},
		{name: "other_key_boolean", stdin: checkEnvelope(`{"params":{"source":"file","enabled":false}}`), want: `decoding request: request.params["enabled"] must be a string, got false`},
		{name: "other_key_object", stdin: checkEnvelope(`{"params":{"futureParam":{"nested": true}}}`), want: `decoding request: request.params["futureParam"] must be a string, got {"nested":true}`},
		{name: "other_key_array", stdin: checkEnvelope(`{"params":{"futureParam":[]}}`), want: `decoding request: request.params["futureParam"] must be a string, got []`},
		{name: "first_invalid_key_in_sorted_order", stdin: checkEnvelope(`{"params":{"zeta":1,"source":2,"alpha":3}}`), want: `decoding request: request.params["alpha"] must be a string, got 3`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := decodeRequest(strings.NewReader(tc.stdin))

			if err == nil {
				t.Fatalf("decodeRequest(%q) = %+v, want an error", tc.stdin, got)
			}
			if err.Error() != tc.want {
				t.Errorf("decodeRequest(%q) error = %q, want %q", tc.stdin, err, tc.want)
			}
			if got != nil {
				t.Errorf("decodeRequest(%q) = %+v with an error, want nil", tc.stdin, got)
			}
		})
	}
}

// undecodableRequests are stdin contents that decodeRequest must reject. For
// malformed JSON the error text comes from encoding/json, so the tests that
// range over this list only check its prefix; TestDecodeRequest_WrongJSONTypes
// pins the text for values of the wrong type.
var undecodableRequests = []struct {
	name  string
	stdin string
}{
	{name: "empty", stdin: ``},
	{name: "whitespace_only", stdin: " \n\t"},
	{name: "truncated", stdin: `{"schema_version":"v1"`},
	{name: "truncated_request", stdin: `{"schema_version":"v1","request":{"test_id":"emergent-maintenance-check"`},
	{name: "array", stdin: `[]`},
	{name: "null", stdin: `null`},
	{name: "string", stdin: `"check"`},
	{name: "number", stdin: `1`},
	{name: "two_objects", stdin: `{}{}`},
	{name: "request_then_junk", stdin: requestMDS + ` junk`},
	{name: "request_twice", stdin: requestMDS + requestMDS},
	{name: "utf8_bom_prefix", stdin: "\xef\xbb\xbf" + requestMDS},
	{name: "numeric_schema_version", stdin: `{"schema_version":1,"request":{"test_id":"emergent-maintenance-check","params":{"source":"mds"}}}`},
	{name: "missing_request", stdin: `{"schema_version":"v1"}`},
	{name: "array_request", stdin: checkEnvelope(`[]`)},
	{name: "numeric_test_id", stdin: checkEnvelope(`{"test_id":123,"params":{"source":"mds"}}`)},
	{name: "array_params", stdin: checkEnvelope(`{"test_id":"emergent-maintenance-check","params":[]}`)},
	{name: "string_params", stdin: checkEnvelope(`{"test_id":"emergent-maintenance-check","params":"mds"}`)},
	{name: "numeric_params", stdin: checkEnvelope(`{"test_id":"emergent-maintenance-check","params":123}`)},
	{name: "wrong_type_next_to_file_source", stdin: checkEnvelope(`{"test_id":123,"params":{"source":"file"}}`)},
}

func TestDecodeRequest_Undecodable(t *testing.T) {
	for _, tc := range undecodableRequests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := decodeRequest(strings.NewReader(tc.stdin))

			if err == nil {
				t.Fatalf("decodeRequest(%q) = %+v, want an error", tc.stdin, got)
			}
			if !strings.HasPrefix(err.Error(), "decoding request: ") {
				t.Errorf("decodeRequest(%q) error = %q, want the prefix %q", tc.stdin, err, "decoding request: ")
			}
			if got != nil {
				t.Errorf("decodeRequest(%q) = %+v with an error, want nil", tc.stdin, got)
			}
		})
	}
}

func TestDecodeRequest_ReadError(t *testing.T) {
	got, err := decodeRequest(iotest.ErrReader(errors.New("stdin is broken")))

	if err == nil {
		t.Fatalf("decodeRequest(failing reader) = %+v, want an error", got)
	}
	if want := "decoding request: reading stdin: stdin is broken"; err.Error() != want {
		t.Errorf("decodeRequest(failing reader) error = %q, want %q", err, want)
	}
}

func TestDecodeRequest_RequestOfExactlyOneMiB(t *testing.T) {
	stdin := requestMDS + strings.Repeat(" ", oneMiB-len(requestMDS))

	got, err := decodeRequest(strings.NewReader(stdin))

	if err != nil {
		t.Fatalf("decodeRequest(%d-byte request) failed: %v", len(stdin), err)
	}
	if got.source != "mds" {
		t.Errorf("decodeRequest(%d-byte request) source = %q, want %q", len(stdin), got.source, "mds")
	}
}

// endlessReader is an io.Reader that yields b forever. It counts the bytes it
// has handed out.
type endlessReader struct {
	b    byte
	read int
}

func (r *endlessReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = r.b
	}
	r.read += len(p)
	return len(p), nil
}

func TestDecodeRequest_TooLarge(t *testing.T) {
	tests := []struct {
		name  string
		stdin io.Reader
	}{
		{
			// The request would be valid if the plugin read all of it.
			name:  "one_byte_over_the_limit",
			stdin: strings.NewReader(requestMDS + strings.Repeat(" ", oneMiB+1-len(requestMDS))),
		},
		{
			name:  "valid_request_then_endless_whitespace",
			stdin: io.MultiReader(strings.NewReader(requestMDS), &endlessReader{b: ' '}),
		},
		{
			name:  "endless_garbage",
			stdin: &endlessReader{b: 'x'},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := decodeRequest(tc.stdin)

			if err == nil {
				t.Fatalf("decodeRequest(oversized request) = %+v, want an error", got)
			}
			if want := "decoding request: request is larger than 1048576 bytes"; err.Error() != want {
				t.Errorf("decodeRequest(oversized request) error = %q, want %q", err, want)
			}
			if got != nil {
				t.Errorf("decodeRequest(oversized request) = %+v with an error, want nil", got)
			}
		})
	}
}

func TestDecodeRequest_StopsReadingAtTheLimit(t *testing.T) {
	stdin := &endlessReader{b: ' '}

	if _, err := decodeRequest(stdin); err == nil {
		t.Fatal("decodeRequest(endless request) succeeded, want an error")
	}

	if stdin.read > oneMiB+1 {
		t.Errorf("decodeRequest(endless request) read %d bytes, want at most %d", stdin.read, oneMiB+1)
	}
}

func TestValidateRequest_Success(t *testing.T) {
	tests := []struct {
		name     string
		req      *testPluginRequest
		wantMode string
		// wantLogs holds the ignored params keys, one per log line, in order.
		wantLogs []string
	}{
		{
			name:     "source_omitted_defaults_to_mds",
			req:      &testPluginRequest{TestID: "emergent-maintenance-check"},
			wantMode: "mds",
		},
		{
			name:     "source_mds",
			req:      &testPluginRequest{TestID: "emergent-maintenance-check", source: "mds"},
			wantMode: "mds",
		},
		{
			name:     "source_file",
			req:      &testPluginRequest{TestID: "emergent-maintenance-check", source: "file"},
			wantMode: "file",
		},
		{
			name: "source_key_is_not_logged",
			req: &testPluginRequest{
				TestID: "emergent-maintenance-check",
				Params: map[string]json.RawMessage{"source": json.RawMessage(`"file"`)},
				source: "file",
			},
			wantMode: "file",
		},
		{
			name: "other_params_keys_are_logged_in_sorted_order",
			req: &testPluginRequest{
				TestID: "emergent-maintenance-check",
				Params: map[string]json.RawMessage{
					"zeta":        json.RawMessage(`"1"`),
					"source":      json.RawMessage(`"mds"`),
					"futureParam": json.RawMessage(`"val"`),
					"Source":      json.RawMessage(`"file"`),
					"alpha":       json.RawMessage(`""`),
				},
				source: "mds",
			},
			wantMode: "mds",
			wantLogs: []string{"Source", "alpha", "futureParam", "zeta"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var logs logRecorder

			got, err := validateRequest(tc.req, logs.logf)

			if err != nil {
				t.Fatalf("validateRequest(%+v) failed: %v", tc.req, err)
			}
			if got != tc.wantMode {
				t.Errorf("validateRequest(%+v) = %q, want %q", tc.req, got, tc.wantMode)
			}
			assertOneLinePerReason(t, logs.lines, tc.wantLogs)
		})
	}
}

func TestValidateRequest_Errors(t *testing.T) {
	tests := []struct {
		name string
		req  *testPluginRequest
		want string
	}{
		// test_id.
		{
			name: "test_id_missing",
			req:  &testPluginRequest{source: "mds"},
			want: `unsupported test_id "", want "emergent-maintenance-check"`,
		},
		{
			name: "test_id_unknown",
			req:  &testPluginRequest{TestID: "foo", source: "mds"},
			want: `unsupported test_id "foo", want "emergent-maintenance-check"`,
		},
		{
			name: "test_id_of_another_plugin",
			req:  &testPluginRequest{TestID: "dsx-hv-passive-check", source: "mds"},
			want: `unsupported test_id "dsx-hv-passive-check", want "emergent-maintenance-check"`,
		},
		{
			name: "test_id_uppercase",
			req:  &testPluginRequest{TestID: "EMERGENT-MAINTENANCE-CHECK", source: "mds"},
			want: `unsupported test_id "EMERGENT-MAINTENANCE-CHECK", want "emergent-maintenance-check"`,
		},
		{
			name: "test_id_padded",
			req:  &testPluginRequest{TestID: " emergent-maintenance-check", source: "mds"},
			want: `unsupported test_id " emergent-maintenance-check", want "emergent-maintenance-check"`,
		},
		{
			name: "test_id_reported_before_source",
			req:  &testPluginRequest{TestID: "foo", source: "gke-k8s-api"},
			want: `unsupported test_id "foo", want "emergent-maintenance-check"`,
		},

		// params["source"].
		{
			name: "source_gke_k8s_api",
			req:  &testPluginRequest{TestID: "emergent-maintenance-check", source: "gke-k8s-api"},
			want: `unsupported params["source"] "gke-k8s-api", want "mds" or "file"`,
		},
		{
			name: "source_auto",
			req:  &testPluginRequest{TestID: "emergent-maintenance-check", source: "auto"},
			want: `unsupported params["source"] "auto", want "mds" or "file"`,
		},
		{
			name: "source_http",
			req:  &testPluginRequest{TestID: "emergent-maintenance-check", source: "http"},
			want: `unsupported params["source"] "http", want "mds" or "file"`,
		},
		{
			name: "source_uppercase_mds",
			req:  &testPluginRequest{TestID: "emergent-maintenance-check", source: "MDS"},
			want: `unsupported params["source"] "MDS", want "mds" or "file"`,
		},
		{
			name: "source_uppercase_file",
			req:  &testPluginRequest{TestID: "emergent-maintenance-check", source: "FILE"},
			want: `unsupported params["source"] "FILE", want "mds" or "file"`,
		},
		{
			name: "source_whitespace_only",
			req:  &testPluginRequest{TestID: "emergent-maintenance-check", source: "   "},
			want: `unsupported params["source"] "   ", want "mds" or "file"`,
		},
		{
			name: "source_padded_file",
			req:  &testPluginRequest{TestID: "emergent-maintenance-check", source: " file "},
			want: `unsupported params["source"] " file ", want "mds" or "file"`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var logs logRecorder

			got, err := validateRequest(tc.req, logs.logf)

			if err == nil {
				t.Fatalf("validateRequest(%+v) = %q, want an error", tc.req, got)
			}
			if err.Error() != tc.want {
				t.Errorf("validateRequest(%+v) error = %q, want %q", tc.req, err, tc.want)
			}
			if got != "" {
				t.Errorf("validateRequest(%+v) = %q with an error, want \"\"", tc.req, got)
			}
		})
	}
}

func TestRunCheck_MDSResponses(t *testing.T) {
	tests := []struct {
		name       string
		stdin      string
		code       int
		body       string
		wantValues map[string]any
	}{
		{
			name:       "emergent_maintenance_pending",
			stdin:      requestMDS,
			code:       http.StatusOK,
			body:       payloadEmergentPending,
			wantValues: maintenanceValues("PENDING", "UNSCHEDULED", true, true),
		},
		{
			name:       "empty_params_default_to_mds",
			stdin:      checkEnvelope(`{"test_id":"emergent-maintenance-check","params":{}}`),
			code:       http.StatusOK,
			body:       payloadEmergentPending,
			wantValues: maintenanceValues("PENDING", "UNSCHEDULED", true, true),
		},
		{
			name:       "empty_source_defaults_to_mds",
			stdin:      checkEnvelope(`{"test_id":"emergent-maintenance-check","params":{"source":""}}`),
			code:       http.StatusOK,
			body:       payloadEmergentPending,
			wantValues: maintenanceValues("PENDING", "UNSCHEDULED", true, true),
		},
		{
			name:       "unknown_top_level_field_ignored",
			stdin:      checkEnvelope(`{"test_id":"emergent-maintenance-check","params":{"source":"mds"},"newField":123}`),
			code:       http.StatusOK,
			body:       payloadEmergentPending,
			wantValues: maintenanceValues("PENDING", "UNSCHEDULED", true, true),
		},
		{
			name:       "scheduled_maintenance_pending",
			stdin:      requestMDS,
			code:       http.StatusOK,
			body:       `{"can_reschedule":"true","maintenance_status":"PENDING","type":"SCHEDULED"}`,
			wantValues: maintenanceValues("PENDING", "SCHEDULED", true, false),
		},
		{
			name:       "pending_not_reschedulable",
			stdin:      requestMDS,
			code:       http.StatusOK,
			body:       `{"can_reschedule":"false","maintenance_status":"PENDING","type":"UNSCHEDULED"}`,
			wantValues: maintenanceValues("PENDING", "UNSCHEDULED", false, false),
		},
		{
			name:       "ongoing_passes_can_reschedule_through",
			stdin:      requestMDS,
			code:       http.StatusOK,
			body:       `{"can_reschedule":"true","maintenance_status":"ONGOING","type":"UNSCHEDULED"}`,
			wantValues: maintenanceValues("ONGOING", "UNSCHEDULED", true, false),
		},
		{
			name:       "none_literal",
			stdin:      requestMDS,
			code:       http.StatusOK,
			body:       `NONE`,
			wantValues: maintenanceValues("NONE", "", false, false),
		},
		{
			name:       "none_json_string",
			stdin:      requestMDS,
			code:       http.StatusOK,
			body:       `"NONE"`,
			wantValues: maintenanceValues("NONE", "", false, false),
		},
		{
			name:       "no_notifications_with_http_503",
			stdin:      requestMDS,
			code:       http.StatusServiceUnavailable,
			body:       payloadNoNotifications,
			wantValues: maintenanceValues("NONE", "", false, false),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pinBuildInfo(t)
			mds := startFakeMDS(t, respond(tc.code, tc.body))
			cfg := writeConfig(t, map[string]string{
				"metadata_host": mds.host(),
				// The file path must be ignored in mds mode.
				"em_file_path": filepath.Join(t.TempDir(), "missing.json"),
			})

			got := runPlugin(context.Background(), []string{"check"}, tc.stdin, cfg)

			assertResponse(t, got, tc.wantValues, rawOutputWrapper{Source: "mds", UpcomingMaintenance: tc.body})
			if n := mds.requestCount(); n != 1 {
				t.Errorf("check sent %d metadata requests, want 1", n)
			}
			if got.stderr != "" {
				t.Errorf("check wrote %q to stderr, want nothing", got.stderr)
			}
		})
	}
}

func TestRunCheck_FileResponses(t *testing.T) {
	tests := []struct {
		name       string
		content    string
		wantValues map[string]any
		// wantRaw is upcoming_maintenance in raw_output.
		wantRaw string
	}{
		{
			name:       "object",
			content:    "{\n  \"upcoming_maintenance\": {\n    \"maintenance_status\": \"PENDING\",\n    \"type\": \"UNSCHEDULED\",\n    \"can_reschedule\": true\n  }\n}\n",
			wantValues: maintenanceValues("PENDING", "UNSCHEDULED", true, true),
			wantRaw:    `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":true}`,
		},
		{
			name:       "stringified_object",
			content:    `{"upcoming_maintenance":"{\"maintenance_status\":\"ONGOING\",\"type\":\"SCHEDULED\",\"can_reschedule\":\"false\"}"}`,
			wantValues: maintenanceValues("ONGOING", "SCHEDULED", false, false),
			wantRaw:    `{"maintenance_status":"ONGOING","type":"SCHEDULED","can_reschedule":"false"}`,
		},
		{
			name:       "string_none",
			content:    `{"upcoming_maintenance":"NONE"}`,
			wantValues: maintenanceValues("NONE", "", false, false),
			wantRaw:    `NONE`,
		},
		{
			name:       "null",
			content:    `{"upcoming_maintenance":null}`,
			wantValues: maintenanceValues("NONE", "", false, false),
			wantRaw:    ``,
		},
		{
			name:       "key_omitted",
			content:    `{}`,
			wantValues: maintenanceValues("NONE", "", false, false),
			wantRaw:    ``,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pinBuildInfo(t)
			mds := startFakeMDS(t, respond(http.StatusOK, payloadEmergentPending))
			cfg := writeConfig(t, map[string]string{
				"em_file_path":  writeTempFile(t, tc.content),
				"metadata_host": mds.host(),
			})

			got := runPlugin(context.Background(), []string{"check"}, requestFile, cfg)

			assertResponse(t, got, tc.wantValues, rawOutputWrapper{Source: "file", UpcomingMaintenance: tc.wantRaw})
			if n := mds.requestCount(); n != 0 {
				t.Errorf("check sent %d metadata requests in file mode, want 0", n)
			}
			if got.stderr != "" {
				t.Errorf("check wrote %q to stderr, want nothing", got.stderr)
			}
		})
	}
}

func TestRunCheck_FileModeIgnoresInvalidMetadataHost(t *testing.T) {
	pinBuildInfo(t)
	cfg := writeConfig(t, map[string]string{
		"em_file_path":  writeTempFile(t, `{"upcoming_maintenance":"NONE"}`),
		"metadata_host": "https://169.254.169.254",
	})

	got := runPlugin(context.Background(), []string{"check"}, requestFile, cfg)

	assertResponse(t, got, maintenanceValues("NONE", "", false, false), rawOutputWrapper{Source: "file", UpcomingMaintenance: "NONE"})
}

// TestRunCheck_ResponseBytes pins the exact bytes of a response: the key
// names and their order, "entity":{"node":{}}, "messages":[], no "error" key,
// and one trailing newline.
func TestRunCheck_ResponseBytes(t *testing.T) {
	pinBuildInfo(t)
	cfg := writeConfig(t, map[string]string{
		"em_file_path": writeTempFile(t, `{"upcoming_maintenance":{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":true}}`),
	})

	got := runPlugin(context.Background(), []string{"check"}, requestFile, cfg)

	want := `{"schema_version":"v1","response":{"plugin_version":"gce-emergent-maintenance-plugin v1.2.3 (commit 1a2b3c4)","measurements":[{"check_id":"emergent_maintenance_pending","entity":{"node":{}},"values":{"can_reschedule":true,"emergent_maintenance_pending":true,"maintenance_status":"PENDING","maintenance_type":"UNSCHEDULED"},"messages":[]}],"raw_output":"{\"source\":\"file\",\"upcoming_maintenance\":\"{\\\"maintenance_status\\\":\\\"PENDING\\\",\\\"type\\\":\\\"UNSCHEDULED\\\",\\\"can_reschedule\\\":true}\"}"}}` + "\n"
	if diff := cmp.Diff(want, got.stdout); diff != "" {
		t.Errorf("check stdout mismatch (-want +got):\n%s", diff)
	}
	if got.code != 0 {
		t.Errorf("check exit code = %d, want 0", got.code)
	}
}

// TestRunCheck_ErrorBytes pins the exact bytes of an error.
func TestRunCheck_ErrorBytes(t *testing.T) {
	stdin := checkEnvelope(`{"test_id":"foo","params":{"source":"mds"}}`)

	got := runPlugin(context.Background(), []string{"check"}, stdin, noConfig(t))

	want := `{"schema_version":"v1","error":{"reason":"unsupported test_id \"foo\", want \"emergent-maintenance-check\"","raw_output":"{\"source\":\"mds\",\"upcoming_maintenance\":\"\"}"}}` + "\n"
	if diff := cmp.Diff(want, got.stdout); diff != "" {
		t.Errorf("check stdout mismatch (-want +got):\n%s", diff)
	}
	if got.code != 1 {
		t.Errorf("check exit code = %d, want 1", got.code)
	}
}

func TestRunCheck_InvalidRequests(t *testing.T) {
	tests := []struct {
		name       string
		stdin      string
		wantReason string
	}{
		// schema_version.
		{
			name:       "schema_version_omitted",
			stdin:      `{"request":{"test_id":"emergent-maintenance-check","params":{"source":"mds"}}}`,
			wantReason: `unsupported schema_version "", want "v1"`,
		},
		{
			name:       "schema_version_null",
			stdin:      `{"schema_version":null,"request":{"test_id":"emergent-maintenance-check","params":{"source":"mds"}}}`,
			wantReason: `unsupported schema_version "", want "v1"`,
		},
		{
			name:       "schema_version_empty",
			stdin:      `{"schema_version":"","request":{"test_id":"emergent-maintenance-check","params":{"source":"mds"}}}`,
			wantReason: `unsupported schema_version "", want "v1"`,
		},
		{
			name:       "schema_version_newer",
			stdin:      `{"schema_version":"v2","request":{"test_id":"emergent-maintenance-check","params":{"source":"mds"}}}`,
			wantReason: `unsupported schema_version "v2", want "v1"`,
		},
		{
			name:       "schema_version_without_v_prefix",
			stdin:      `{"schema_version":"1","request":{"test_id":"emergent-maintenance-check","params":{"source":"mds"}}}`,
			wantReason: `unsupported schema_version "1", want "v1"`,
		},
		{
			name:       "schema_version_reported_before_test_id",
			stdin:      `{"schema_version":"v2","request":{"test_id":"foo","params":{"source":"mds"}}}`,
			wantReason: `unsupported schema_version "v2", want "v1"`,
		},
		{
			name:       "schema_version_reported_before_request_decoding",
			stdin:      `{"schema_version":"v2","request":{"test_id":"foo","params":{"source":"mds","count":3}}}`,
			wantReason: `unsupported schema_version "v2", want "v1"`,
		},
		{
			name:       "request_without_envelope",
			stdin:      `{"test_id":"emergent-maintenance-check","params":{"source":"mds"}}`,
			wantReason: `unsupported schema_version "", want "v1"`,
		},
		{
			name:       "json_null_envelope",
			stdin:      `null`,
			wantReason: `decoding request: envelope must be a JSON object, got null`,
		},

		// test_id.
		{
			name:       "test_id_omitted",
			stdin:      checkEnvelope(`{"params":{"source":"mds"}}`),
			wantReason: `unsupported test_id "", want "emergent-maintenance-check"`,
		},
		{
			name:       "test_id_null",
			stdin:      checkEnvelope(`{"test_id":null,"params":{"source":"mds"}}`),
			wantReason: `unsupported test_id "", want "emergent-maintenance-check"`,
		},
		{
			name:       "test_id_unknown",
			stdin:      checkEnvelope(`{"test_id":"foo","params":{"source":"mds"}}`),
			wantReason: `unsupported test_id "foo", want "emergent-maintenance-check"`,
		},
		{
			name:       "test_id_uppercase",
			stdin:      checkEnvelope(`{"test_id":"EMERGENT-MAINTENANCE-CHECK","params":{"source":"mds"}}`),
			wantReason: `unsupported test_id "EMERGENT-MAINTENANCE-CHECK", want "emergent-maintenance-check"`,
		},
		{
			name:       "test_id_reported_before_source",
			stdin:      checkEnvelope(`{"test_id":"foo","params":{"source":"gke-k8s-api"}}`),
			wantReason: `unsupported test_id "foo", want "emergent-maintenance-check"`,
		},

		// A request that fails validation reports the "mds" source, even when
		// it names the file source.
		{
			name:       "schema_version_newer_with_file_source",
			stdin:      `{"schema_version":"v2","request":{"test_id":"emergent-maintenance-check","params":{"source":"file"}}}`,
			wantReason: `unsupported schema_version "v2", want "v1"`,
		},
		{
			name:       "test_id_unknown_with_file_source",
			stdin:      checkEnvelope(`{"test_id":"foo","params":{"source":"file"}}`),
			wantReason: `unsupported test_id "foo", want "emergent-maintenance-check"`,
		},

		// params["source"]. The file path in the plugin config must not turn
		// the raw_output source into "file".
		{
			name:       "source_gke_k8s_api",
			stdin:      checkEnvelope(`{"test_id":"emergent-maintenance-check","params":{"source":"gke-k8s-api"}}`),
			wantReason: `unsupported params["source"] "gke-k8s-api", want "mds" or "file"`,
		},
		{
			name:       "source_uppercase_file",
			stdin:      checkEnvelope(`{"test_id":"emergent-maintenance-check","params":{"source":"FILE"}}`),
			wantReason: `unsupported params["source"] "FILE", want "mds" or "file"`,
		},
		{
			name:       "source_uppercase_mds",
			stdin:      checkEnvelope(`{"test_id":"emergent-maintenance-check","params":{"source":"MDS"}}`),
			wantReason: `unsupported params["source"] "MDS", want "mds" or "file"`,
		},
		{
			name:       "source_padded_file",
			stdin:      checkEnvelope(`{"test_id":"emergent-maintenance-check","params":{"source":" file "}}`),
			wantReason: `unsupported params["source"] " file ", want "mds" or "file"`,
		},
		{
			name:       "source_whitespace_only",
			stdin:      checkEnvelope(`{"test_id":"emergent-maintenance-check","params":{"source":"   "}}`),
			wantReason: `unsupported params["source"] "   ", want "mds" or "file"`,
		},
		{
			name:       "source_number",
			stdin:      checkEnvelope(`{"test_id":"emergent-maintenance-check","params":{"source":1}}`),
			wantReason: `decoding request: request.params["source"] must be a string, got 1`,
		},
		{
			name:       "source_boolean",
			stdin:      checkEnvelope(`{"test_id":"emergent-maintenance-check","params":{"source":true}}`),
			wantReason: `decoding request: request.params["source"] must be a string, got true`,
		},
		{
			name:       "source_null",
			stdin:      checkEnvelope(`{"test_id":"emergent-maintenance-check","params":{"source":null}}`),
			wantReason: `decoding request: request.params["source"] must be a string, got null`,
		},

		// params. A request that cannot be decoded reports the "mds" source,
		// even when it names the file source.
		{
			name:       "params_omitted",
			stdin:      checkEnvelope(`{"test_id":"emergent-maintenance-check"}`),
			wantReason: `decoding request: request.params is required and must be an object`,
		},
		{
			name:       "params_null",
			stdin:      checkEnvelope(`{"test_id":"emergent-maintenance-check","params":null}`),
			wantReason: `decoding request: request.params is required and must be an object`,
		},
		{
			name:       "request_omitted",
			stdin:      `{"schema_version":"v1"}`,
			wantReason: `decoding request: request is required and must be an object`,
		},
		{
			name:       "request_null",
			stdin:      `{"schema_version":"v1","request":null}`,
			wantReason: `decoding request: request is required and must be an object`,
		},
		{
			name:       "array_request",
			stdin:      `{"schema_version":"v1","request":[]}`,
			wantReason: `decoding request: request must be an object, got []`,
		},
		{
			name:       "other_params_value_number",
			stdin:      checkEnvelope(`{"test_id":"emergent-maintenance-check","params":{"source":"mds","count":3}}`),
			wantReason: `decoding request: request.params["count"] must be a string, got 3`,
		},
		{
			name:       "other_params_value_null_next_to_file_source",
			stdin:      checkEnvelope(`{"test_id":"emergent-maintenance-check","params":{"source":"file","futureParam":null}}`),
			wantReason: `decoding request: request.params["futureParam"] must be a string, got null`,
		},
		{
			name:       "numeric_schema_version",
			stdin:      `{"schema_version":1,"request":{"test_id":"emergent-maintenance-check","params":{"source":"mds"}}}`,
			wantReason: `decoding request: schema_version must be a string, got 1`,
		},
		{
			name:       "numeric_test_id_next_to_file_source",
			stdin:      checkEnvelope(`{"test_id":123,"params":{"source":"file"}}`),
			wantReason: `decoding request: request.test_id must be a string, got 123`,
		},
		{
			name:       "array_params",
			stdin:      checkEnvelope(`{"test_id":"emergent-maintenance-check","params":[]}`),
			wantReason: `decoding request: request.params must be an object, got []`,
		},
		{
			name:       "array_envelope",
			stdin:      `[]`,
			wantReason: `decoding request: envelope must be a JSON object, got []`,
		},
		{
			name:       "params_checked_before_test_id",
			stdin:      checkEnvelope(`{"test_id":"foo","params":{"source":"mds","count":3}}`),
			wantReason: `decoding request: request.params["count"] must be a string, got 3`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mds := startFakeMDS(t, respond(http.StatusOK, payloadEmergentPending))
			cfg := writeConfig(t, map[string]string{
				"metadata_host": mds.host(),
				"em_file_path":  writeTempFile(t, `{"upcoming_maintenance":"NONE"}`),
			})

			got := runPlugin(context.Background(), []string{"check"}, tc.stdin, cfg)

			assertError(t, got, testPluginError{
				Reason:    tc.wantReason,
				RawOutput: rawOutputEmptyMDS,
			})
			if n := mds.requestCount(); n != 0 {
				t.Errorf("check sent %d metadata requests, want 0", n)
			}
		})
	}
}

func TestRunCheck_UndecodableRequests(t *testing.T) {
	for _, tc := range undecodableRequests {
		t.Run(tc.name, func(t *testing.T) {
			mds := startFakeMDS(t, respond(http.StatusOK, payloadEmergentPending))
			cfg := writeConfig(t, map[string]string{
				"metadata_host": mds.host(),
				"em_file_path":  writeTempFile(t, `{"upcoming_maintenance":"NONE"}`),
			})

			got := runPlugin(context.Background(), []string{"check"}, tc.stdin, cfg)

			if got.code != 1 {
				t.Errorf("check exit code = %d, want 1", got.code)
			}
			gotEnvelope := decodeStdout[testPluginEnvelope](t, got.stdout)
			if gotEnvelope.SchemaVersion != "v1" || gotEnvelope.Response != nil || gotEnvelope.Error == nil {
				t.Fatalf("check wrote %s, want an error envelope with schema_version %q", got.stdout, "v1")
			}
			gotErr := gotEnvelope.Error
			if !strings.HasPrefix(gotErr.Reason, "decoding request: ") {
				t.Errorf("check wrote reason %q, want the prefix %q", gotErr.Reason, "decoding request: ")
			}
			if gotErr.RawOutput != rawOutputEmptyMDS {
				t.Errorf("check wrote raw_output %q, want %q", gotErr.RawOutput, rawOutputEmptyMDS)
			}
			if n := mds.requestCount(); n != 0 {
				t.Errorf("check sent %d metadata requests, want 0", n)
			}
		})
	}
}

func TestRunCheck_StdinReadError(t *testing.T) {
	var stdout, stderr bytes.Buffer

	code := Run(context.Background(), []string{"check"}, Env{
		Stdin:  iotest.ErrReader(errors.New("stdin is broken")),
		Stdout: &stdout,
		Stderr: &stderr,
	})

	assertError(t, pluginRun{code: code, stdout: stdout.String(), stderr: stderr.String()}, testPluginError{
		Reason:    "decoding request: reading stdin: stdin is broken",
		RawOutput: rawOutputEmptyMDS,
	})
}

func TestRunCheck_OversizedStdin(t *testing.T) {
	var stdout, stderr bytes.Buffer

	code := Run(context.Background(), []string{"check"}, Env{
		Stdin:      &endlessReader{b: ' '},
		Stdout:     &stdout,
		Stderr:     &stderr,
		ConfigPath: noConfig(t),
	})

	assertError(t, pluginRun{code: code, stdout: stdout.String(), stderr: stderr.String()}, testPluginError{
		Reason:    "decoding request: request is larger than 1048576 bytes",
		RawOutput: rawOutputEmptyMDS,
	})
}

func TestRunCheck_SourceConfigurationErrors(t *testing.T) {
	tests := []struct {
		name  string
		stdin string
		// config is the content of the plugin config.
		config map[string]string
		want   testPluginError
	}{
		{
			name:   "invalid_metadata_host",
			stdin:  requestMDS,
			config: map[string]string{"metadata_host": "https://169.254.169.254"},
			want: testPluginError{
				Reason:    `invalid metadata_host "https://169.254.169.254": scheme "https" is not supported`,
				RawOutput: rawOutputEmptyMDS,
			},
		},
		{
			name:   "invalid_metadata_host_with_default_source",
			stdin:  checkEnvelope(`{"test_id":"emergent-maintenance-check","params":{}}`),
			config: map[string]string{"metadata_host": "127.0.0.1:8080/"},
			want: testPluginError{
				Reason:    `invalid metadata_host "127.0.0.1:8080/": a path is not allowed`,
				RawOutput: rawOutputEmptyMDS,
			},
		},
		{
			name:   "whitespace_only_metadata_host_is_not_the_default",
			stdin:  requestMDS,
			config: map[string]string{"metadata_host": "   "},
			want: testPluginError{
				Reason:    `invalid metadata_host "   ": whitespace and control characters are not allowed`,
				RawOutput: rawOutputEmptyMDS,
			},
		},
		{
			name:   "file_path_unset",
			stdin:  requestFile,
			config: map[string]string{},
			want: testPluginError{
				Reason:    `em_file_path must be set when params["source"] is "file"`,
				RawOutput: rawOutputEmptyFile,
			},
		},
		{
			name:   "file_path_empty",
			stdin:  requestFile,
			config: map[string]string{"em_file_path": ""},
			want: testPluginError{
				Reason:    `em_file_path must be set when params["source"] is "file"`,
				RawOutput: rawOutputEmptyFile,
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := runPlugin(context.Background(), []string{"check"}, tc.stdin, writeConfig(t, tc.config))

			assertError(t, got, tc.want)
			if got.stderr != "" {
				t.Errorf("check wrote %q to stderr, want nothing: a configuration error is not retried", got.stderr)
			}
		})
	}
}

func TestRunCheck_LogsIgnoredParamsKeys(t *testing.T) {
	pinBuildInfo(t)
	mds := startFakeMDS(t, respond(http.StatusOK, payloadEmergentPending))
	cfg := writeConfig(t, map[string]string{"metadata_host": mds.host()})
	stdin := checkEnvelope(`{"test_id":"emergent-maintenance-check","params":{"source":"mds","futureParam":"val","anotherParam":"other"}}`)

	got := runPlugin(context.Background(), []string{"check"}, stdin, cfg)

	assertResponse(t, got, maintenanceValues("PENDING", "UNSCHEDULED", true, true), rawOutputWrapper{Source: "mds", UpcomingMaintenance: payloadEmergentPending})
	for _, key := range []string{"futureParam", "anotherParam"} {
		if !strings.Contains(got.stderr, key) {
			t.Errorf("check wrote %q to stderr, want it to name the ignored params key %q", got.stderr, key)
		}
	}
}

func TestRunCheck_RecoversOnTheThirdAttempt(t *testing.T) {
	pinBuildInfo(t)
	mds := startFakeMDS(t,
		respond(http.StatusServiceUnavailable, ""),
		respond(http.StatusOK, `{"maintenance_status":"UNKNOWN","type":"UNSCHEDULED","can_reschedule":"true"}`),
		respond(http.StatusOK, payloadEmergentPending),
	)
	cfg := writeConfig(t, map[string]string{"metadata_host": mds.host()})

	got := runPlugin(context.Background(), []string{"check"}, requestMDS, cfg)

	assertResponse(t, got, maintenanceValues("PENDING", "UNSCHEDULED", true, true), rawOutputWrapper{Source: "mds", UpcomingMaintenance: payloadEmergentPending})
	if n := mds.requestCount(); n != 3 {
		t.Errorf("check sent %d metadata requests, want 3", n)
	}
	for _, reason := range []string{
		mds.statusReason(http.StatusServiceUnavailable),
		`parsing upcoming-maintenance payload: unrecognized maintenance_status "UNKNOWN"`,
	} {
		if !strings.Contains(got.stderr, reason) {
			t.Errorf("check wrote %q to stderr, want it to contain the retried attempt's reason %q", got.stderr, reason)
		}
	}
}

func TestRunCheck_ReportsTheFinalAttemptAfterRetries(t *testing.T) {
	mds := startFakeMDS(t,
		respond(http.StatusInternalServerError, "err1"),
		respond(http.StatusOK, `{"maintenance_status":"UNKNOWN","type":"UNSCHEDULED","can_reschedule":"true"}`),
		respond(http.StatusNotFound, `"not_found"`),
		respond(http.StatusOK, payloadEmergentPending),
	)
	cfg := writeConfig(t, map[string]string{"metadata_host": mds.host()})

	got := runPlugin(context.Background(), []string{"check"}, requestMDS, cfg)

	assertError(t, got, testPluginError{
		Reason:    mds.statusReason(http.StatusNotFound),
		RawOutput: `{"source":"mds","upcoming_maintenance":"\"not_found\""}`,
	})
	if n := mds.requestCount(); n != 3 {
		t.Errorf("check sent %d metadata requests, want 3: the first attempt and 2 retries", n)
	}
	for _, reason := range []string{
		mds.statusReason(http.StatusInternalServerError),
		`parsing upcoming-maintenance payload: unrecognized maintenance_status "UNKNOWN"`,
		mds.statusReason(http.StatusNotFound),
	} {
		if !strings.Contains(got.stderr, reason) {
			t.Errorf("check wrote %q to stderr, want it to contain the failed attempt's reason %q", got.stderr, reason)
		}
	}
}

func TestRunCheck_UnparseablePayloadIsKeptInRawOutput(t *testing.T) {
	body := `{"maintenance_status":"PENDING","type":"UNSCHEDULED","can_reschedule":"maybe"}`
	mds := startFakeMDS(t, respond(http.StatusOK, body))
	cfg := writeConfig(t, map[string]string{"metadata_host": mds.host()})

	got := runPlugin(context.Background(), []string{"check"}, requestMDS, cfg)

	assertError(t, got, testPluginError{
		Reason:    `parsing upcoming-maintenance payload: invalid can_reschedule value "maybe"`,
		RawOutput: `{"source":"mds","upcoming_maintenance":"{\"maintenance_status\":\"PENDING\",\"type\":\"UNSCHEDULED\",\"can_reschedule\":\"maybe\"}"}`,
	})
	if n := mds.requestCount(); n != 3 {
		t.Errorf("check sent %d metadata requests, want 3", n)
	}
}

func TestRunCheck_MissingFileIsRetriedAndReported(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.json")
	cfg := writeConfig(t, map[string]string{"em_file_path": path})

	got := runPlugin(context.Background(), []string{"check"}, requestFile, cfg)

	if got.code != 1 {
		t.Errorf("check exit code = %d, want 1", got.code)
	}
	gotEnvelope := decodeStdout[testPluginEnvelope](t, got.stdout)
	if gotEnvelope.Error == nil {
		t.Fatalf("check wrote %s, want an error envelope", got.stdout)
	}
	gotErr := gotEnvelope.Error
	wantPrefix := fmt.Sprintf("reading em_file_path %q: ", path)
	if !strings.HasPrefix(gotErr.Reason, wantPrefix) || !strings.HasSuffix(gotErr.Reason, "no such file or directory") {
		t.Errorf("check wrote reason %q, want %q ... %q", gotErr.Reason, wantPrefix, "no such file or directory")
	}
	if gotErr.RawOutput != rawOutputEmptyFile {
		t.Errorf("check wrote raw_output %q, want %q", gotErr.RawOutput, rawOutputEmptyFile)
	}
	if n := strings.Count(got.stderr, gotErr.Reason); n != 3 {
		t.Errorf("check logged the reason %d times in %q, want 3, once per attempt", n, got.stderr)
	}
}

func TestRunCheck_CancelledBeforeCollection(t *testing.T) {
	tests := []struct {
		name          string
		stdin         string
		ctx           func() (context.Context, context.CancelFunc)
		wantReason    string
		wantRawOutput string
	}{
		{
			name:  "mds_cancelled",
			stdin: requestMDS,
			ctx: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx, cancel
			},
			wantReason:    "context canceled",
			wantRawOutput: rawOutputEmptyMDS,
		},
		{
			name:  "mds_deadline_exceeded",
			stdin: requestMDS,
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithDeadline(context.Background(), time.Unix(0, 0))
			},
			wantReason:    "context deadline exceeded",
			wantRawOutput: rawOutputEmptyMDS,
		},
		{
			name:  "file_cancelled",
			stdin: requestFile,
			ctx: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx, cancel
			},
			wantReason:    "context canceled",
			wantRawOutput: rawOutputEmptyFile,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := tc.ctx()
			defer cancel()
			mds := startFakeMDS(t, respond(http.StatusOK, payloadEmergentPending))
			cfg := writeConfig(t, map[string]string{
				"metadata_host": mds.host(),
				"em_file_path":  writeTempFile(t, `{"upcoming_maintenance":"NONE"}`),
			})

			got := runPlugin(ctx, []string{"check"}, tc.stdin, cfg)

			assertError(t, got, testPluginError{
				Reason:    tc.wantReason,
				RawOutput: tc.wantRawOutput,
			})
			if n := mds.requestCount(); n != 0 {
				t.Errorf("check sent %d metadata requests, want 0", n)
			}
		})
	}
}

func TestRunCheck_CancelledDuringCollection(t *testing.T) {
	release := make(chan struct{})
	arrived := make(chan struct{})
	var once sync.Once
	mds := startFakeMDS(t, func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(arrived) })
		hangUntil(release)(w, r)
	})
	t.Cleanup(func() { close(release) })
	cfg := writeConfig(t, map[string]string{"metadata_host": mds.host()})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-arrived:
			cancel()
		case <-ctx.Done():
		}
	}()

	got := runPlugin(ctx, []string{"check"}, requestMDS, cfg)

	assertError(t, got, testPluginError{
		Reason:    "context canceled",
		RawOutput: rawOutputEmptyMDS,
	})
	if n := mds.requestCount(); n != 1 {
		t.Errorf("check sent %d metadata requests, want 1: cancellation must stop the retries", n)
	}
}

// failingWriter is an io.Writer whose every Write fails with err.
type failingWriter struct {
	err error
}

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

func TestRunCheck_StdoutWriteFailure(t *testing.T) {
	tests := []struct {
		name string
		// body is the metadata server's HTTP 200 answer.
		body string
		// wantRequests is how many metadata requests the run makes.
		wantRequests int
	}{
		{name: "writing_a_response", body: payloadEmergentPending, wantRequests: 1},
		{name: "writing_an_error", body: `{bad`, wantRequests: 3},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mds := startFakeMDS(t, respond(http.StatusOK, tc.body))
			cfg := writeConfig(t, map[string]string{"metadata_host": mds.host()})
			var stderr bytes.Buffer

			code := Run(context.Background(), []string{"check"}, Env{
				Stdin:      strings.NewReader(requestMDS),
				Stdout:     failingWriter{err: errors.New("stdout is closed")},
				Stderr:     &stderr,
				ConfigPath: cfg,
			})

			if code != 1 {
				t.Errorf("check exit code = %d, want 1", code)
			}
			if !strings.Contains(stderr.String(), "stdout is closed") {
				t.Errorf("check wrote %q to stderr, want it to report the write error %q", stderr.String(), "stdout is closed")
			}
			if n := mds.requestCount(); n != tc.wantRequests {
				t.Errorf("check sent %d metadata requests, want %d: a failed write must not restart collection", n, tc.wantRequests)
			}
		})
	}
}
