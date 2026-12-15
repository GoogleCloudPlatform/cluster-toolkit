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

package dsxhv

import (
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

const validRequest = `{"schema_version":"v1","request":{"test_id":"dsx-hv-passive-check","params":{}}}`

// envelope returns a request envelope with the supported schema_version
// around request, which is the JSON text of the request field.
func envelope(request string) string {
	return `{"schema_version":"v1","request":` + request + `}`
}

// paddedRequest returns a valid request envelope of exactly n bytes, padded
// in an unknown envelope field.
func paddedRequest(t *testing.T, n int) string {
	t.Helper()
	const head = `{"schema_version":"v1","request":{"test_id":"dsx-hv-passive-check","params":{}},"pad":"`
	const tail = `"}`
	return head + strings.Repeat("x", n-len(head)-len(tail)) + tail
}

func TestParseRequestValid(t *testing.T) {
	for _, tc := range []struct {
		name        string
		in          string
		wantParams  RequestParams
		wantIgnored []string
	}{
		{name: "valid", in: validRequest, wantParams: RequestParams{}, wantIgnored: []string{}},
		{name: "params ignored", in: envelope(`{"test_id":"dsx-hv-passive-check","params":{"zeta":"1","foo":"bar"}}`), wantParams: RequestParams{"zeta": "1", "foo": "bar"}, wantIgnored: []string{"foo", "zeta"}},
		{name: "unknown envelope field", in: `{"schema_version":"v1","request":{"test_id":"dsx-hv-passive-check","params":{}},"newField":1}`, wantParams: RequestParams{}, wantIgnored: []string{}},
		{name: "unknown request field", in: envelope(`{"test_id":"dsx-hv-passive-check","params":{},"newField":1}`), wantParams: RequestParams{}, wantIgnored: []string{}},
		{name: "exactly 1 MiB", in: paddedRequest(t, maxRequestBytes), wantParams: RequestParams{}, wantIgnored: []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, ignored, err := parseRequest([]byte(tc.in))
			if err != nil {
				t.Fatalf("parseRequest() error = %v, want nil", err)
			}
			want := &Request{TestID: testID, Params: tc.wantParams}
			if diff := cmp.Diff(want, req); diff != "" {
				t.Errorf("parseRequest() request diff (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantIgnored, ignored); diff != "" {
				t.Errorf("parseRequest() ignored params diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestParseRequestInvalid(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		// want is the exact reason when wantPrefix is false, else its start.
		want       string
		wantPrefix bool
	}{
		// Each required field missing, in the envelope and in request.
		{name: "missing schema_version", in: `{"request":{"test_id":"dsx-hv-passive-check","params":{}}}`, want: "invalid request: missing schema_version"},
		{name: "missing request", in: `{"schema_version":"v1"}`, want: "invalid request: missing request"},
		{name: "missing test_id", in: envelope(`{"params":{}}`), want: "invalid request: missing test_id"},
		{name: "missing params", in: envelope(`{"test_id":"dsx-hv-passive-check"}`), want: "invalid request: missing params"},
		// Request fields at the top level, outside an envelope, are not read.
		{name: "request fields without envelope", in: `{"test_id":"dsx-hv-passive-check","params":{}}`, want: "invalid request: missing schema_version"},
		// A version under another key is an unknown field: schema_version is missing.
		{name: "version under another key", in: `{"version":"v1","request":{"test_id":"dsx-hv-passive-check","params":{}}}`, want: "invalid request: missing schema_version"},
		// Bad schema_version.
		{name: "schema_version v2", in: `{"schema_version":"v2","request":{"test_id":"dsx-hv-passive-check","params":{}}}`, want: `invalid request: unsupported schema_version "v2"`},
		{name: "schema_version 1", in: `{"schema_version":"1","request":{"test_id":"dsx-hv-passive-check","params":{}}}`, want: `invalid request: unsupported schema_version "1"`},
		{name: "schema_version empty", in: `{"schema_version":"","request":{"test_id":"dsx-hv-passive-check","params":{}}}`, want: `invalid request: unsupported schema_version ""`},
		{name: "schema_version number", in: `{"schema_version":1,"request":{"test_id":"dsx-hv-passive-check","params":{}}}`, want: `invalid request: schema_version must be a string, got "1"`},
		{name: "schema_version null", in: `{"schema_version":null,"request":{"test_id":"dsx-hv-passive-check","params":{}}}`, want: `invalid request: schema_version must be a string, got "null"`},
		// schema_version is checked before request is interpreted.
		{name: "schema_version v2 without request", in: `{"schema_version":"v2"}`, want: `invalid request: unsupported schema_version "v2"`},
		{name: "schema_version v2 and request array", in: `{"schema_version":"v2","request":[]}`, want: `invalid request: unsupported schema_version "v2"`},
		{name: "schema_version v2 and bad test_id", in: `{"schema_version":"v2","request":{"test_id":42,"params":null}}`, want: `invalid request: unsupported schema_version "v2"`},
		{name: "missing schema_version and request null", in: `{"request":null}`, want: "invalid request: missing schema_version"},
		// request is not an object.
		{name: "request null", in: envelope(`null`), want: "invalid request: request is null, want an object"},
		{name: "request array", in: envelope(`[]`), want: "invalid request: request must be an object: ", wantPrefix: true},
		{name: "request string", in: envelope(`"dsx-hv-passive-check"`), want: "invalid request: request must be an object: ", wantPrefix: true},
		{name: "request number", in: envelope(`1`), want: "invalid request: request must be an object: ", wantPrefix: true},
		// Bad test_id. Non-empty strings are unsupported, not invalid.
		{name: "test_id foo", in: envelope(`{"test_id":"foo","params":{}}`), want: `unsupported test_id "foo"`},
		{name: "test_id upper case", in: envelope(`{"test_id":"DSX-HV-PASSIVE-CHECK","params":{}}`), want: `unsupported test_id "DSX-HV-PASSIVE-CHECK"`},
		{name: "test_id leading space", in: envelope(`{"test_id":" dsx-hv-passive-check","params":{}}`), want: `unsupported test_id " dsx-hv-passive-check"`},
		{name: "test_id empty", in: envelope(`{"test_id":"","params":{}}`), want: "invalid request: test_id is empty"},
		{name: "test_id number", in: envelope(`{"test_id":42,"params":{}}`), want: `invalid request: test_id must be a string, got "42"`},
		// The envelope's fields are not read as request fields.
		{name: "test_id and params in envelope only", in: `{"schema_version":"v1","test_id":"dsx-hv-passive-check","params":{},"request":{}}`, want: "invalid request: missing test_id"},
		// Bad params.
		{name: "params null", in: envelope(`{"test_id":"dsx-hv-passive-check","params":null}`), want: "invalid request: params is null, want an object"},
		{name: "params array", in: envelope(`{"test_id":"dsx-hv-passive-check","params":[]}`), want: "invalid request: params must be an object of strings", wantPrefix: true},
		{name: "params non-string value", in: envelope(`{"test_id":"dsx-hv-passive-check","params":{"k":1}}`), want: `invalid request: params["k"] must be a string, got "1"`},
		{name: "params null value", in: envelope(`{"test_id":"dsx-hv-passive-check","params":{"k":null}}`), want: `invalid request: params["k"] must be a string, got "null"`},
		{name: "params null value after a valid one", in: envelope(`{"test_id":"dsx-hv-passive-check","params":{"a":"x","k":null}}`), want: `invalid request: params["k"] must be a string, got "null"`},
		// A schema error wins over an unsupported test_id.
		{name: "unsupported test_id and bad params", in: envelope(`{"test_id":"foo","params":[]}`), want: "invalid request: params", wantPrefix: true},
		// Malformed stdin.
		{name: "empty", in: "", want: "invalid request: ", wantPrefix: true},
		{name: "not json", in: "not json", want: "invalid request: ", wantPrefix: true},
		{name: "truncated", in: `{"schema_version":"v1","request":{"test_id":"dsx-hv-passive-check"`, want: "invalid request: ", wantPrefix: true},
		{name: "array", in: "[" + validRequest + "]", want: "invalid request: ", wantPrefix: true},
		{name: "two objects", in: validRequest + validRequest, want: "invalid request: ", wantPrefix: true},
		{name: "object then junk", in: validRequest + " junk", want: "invalid request: ", wantPrefix: true},
		{name: "utf8 bom", in: "\xef\xbb\xbf" + validRequest, want: "invalid request: ", wantPrefix: true},
		{name: "null", in: "null", want: "invalid request: request is null, want a JSON object"},
		// One byte over the stdin limit.
		{name: "1 MiB plus 1 byte", in: paddedRequest(t, maxRequestBytes+1), want: "invalid request: request larger than 1 MiB"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, _, err := parseRequest([]byte(tc.in))
			if err == nil {
				t.Fatalf("parseRequest() = %+v, want error %q", req, tc.want)
			}
			got := err.Error()
			if tc.wantPrefix && !strings.HasPrefix(got, tc.want) || !tc.wantPrefix && got != tc.want {
				t.Errorf("parseRequest() error = %q, want %q (prefix: %v)", got, tc.want, tc.wantPrefix)
			}
		})
	}
}

// TestParseRequestReasonBounded verifies that values echoed in request error
// reasons are quoted and cut, so the reason stays one bounded line.
func TestParseRequestReasonBounded(t *testing.T) {
	long := strings.Repeat("x", 10000)
	for _, tc := range []struct {
		name string
		in   string
		// wantPrefix is the start of the reason, up to the repeated value.
		wantPrefix string
	}{
		{name: "long schema_version", in: `{"schema_version":"` + long + `","request":{"test_id":"dsx-hv-passive-check","params":{}}}`, wantPrefix: `invalid request: unsupported schema_version "xxx`},
		{name: "multi-line schema_version", in: `{"schema_version":"v1\nFAKE","request":{"test_id":"dsx-hv-passive-check","params":{}}}`, wantPrefix: `invalid request: unsupported schema_version "v1\nFAKE"`},
		{name: "long test_id", in: envelope(`{"test_id":"` + long + `","params":{}}`), wantPrefix: `unsupported test_id "xxx`},
		{name: "multi-line test_id", in: envelope(`{"test_id":"foo\nFAKE","params":{}}`), wantPrefix: `unsupported test_id "foo\nFAKE"`},
		{name: "long params key", in: envelope(`{"test_id":"dsx-hv-passive-check","params":{"` + long + `":1}}`), wantPrefix: `invalid request: params["xxx`},
		{name: "1000-digit schema_version", in: `{"schema_version":` + strings.Repeat("9", 1000) + `,"request":{"test_id":"dsx-hv-passive-check","params":{}}}`, wantPrefix: `invalid request: schema_version must be a string, got "999`},
		{name: "schema_version beyond float64", in: `{"schema_version":1e309,"request":{"test_id":"dsx-hv-passive-check","params":{}}}`, wantPrefix: `invalid request: schema_version must be a string, got "1e309"`},
		{name: "test_id beyond float64", in: envelope(`{"test_id":1e309,"params":{}}`), wantPrefix: `invalid request: test_id must be a string, got "1e309"`},
		{name: "params value beyond float64", in: envelope(`{"test_id":"dsx-hv-passive-check","params":{"k":1e309}}`), wantPrefix: `invalid request: params["k"] must be a string, got "1e309"`},
		{name: "long non-string schema_version", in: `{"schema_version":[` + strings.Repeat(`1,`, 5000) + `1],"request":{"test_id":"dsx-hv-passive-check","params":{}}}`, wantPrefix: `invalid request: schema_version must be a string, got "[1,1`},
		{name: "long non-object request", in: envelope(`[` + strings.Repeat(`1,`, 5000) + `1]`), wantPrefix: "invalid request: request must be an object: "},
		{name: "long string request", in: envelope(`"` + long + `"`), wantPrefix: "invalid request: request must be an object: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := parseRequest([]byte(tc.in))
			if err == nil {
				t.Fatal("parseRequest() error = nil, want an error")
			}
			if !strings.HasPrefix(err.Error(), tc.wantPrefix) {
				t.Errorf("parseRequest() error = %.120q, want prefix %q", err, tc.wantPrefix)
			}
			checkBounded(t, err.Error())
		})
	}
}
