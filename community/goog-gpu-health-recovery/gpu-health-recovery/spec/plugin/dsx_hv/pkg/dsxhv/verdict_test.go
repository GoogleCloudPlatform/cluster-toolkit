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
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestParseVerdictAccepted(t *testing.T) {
	// Supported schema_version with unknown fields ignored.
	v, err := parseVerdict([]byte(`{"schema_version":"0.3","catalog_version":"dev","check_results":null,"new_field":{"x":1},"skipped_checks":[{"check_id":"a","skip_reason":"R","skip_detail":"D","extra":true}]}`))
	if err != nil {
		t.Fatalf("parseVerdict() error = %v, want nil", err)
	}
	if v.catalogVersion() != "dev" || v.CheckResults != nil || len(v.SkippedChecks) != 1 || v.SkippedChecks[0] != (skippedCheck{CheckID: "a", SkipReason: "R", SkipDetail: "D"}) {
		t.Errorf("parseVerdict() = %+v", v)
	}
}

func TestParseVerdictNullMessage(t *testing.T) {
	// A null in a field the plugin reads counts as omitted, so a null entry in
	// messages reads as "".
	v, err := parseVerdict([]byte(`{"schema_version":"0.3","check_results":[{"check_id":"a","messages":["x",null,"y"]}]}`))
	if err != nil {
		t.Fatalf("parseVerdict() error = %v, want nil", err)
	}
	if got, want := v.CheckResults[0].Messages, []string{"x", "", "y"}; !slices.Equal(got, want) {
		t.Errorf("messages = %q, want %q", got, want)
	}
}

func TestParseVerdictNonStringCatalogVersion(t *testing.T) {
	// catalog_version is informational: a non-string value does not
	// fail the verdict, it just reads as "".
	for _, cv := range []string{`7`, `null`, `{"x":1}`, `["dev"]`} {
		v, err := parseVerdict([]byte(`{"schema_version":"0.3","catalog_version":` + cv + `,"check_results":[]}`))
		if err != nil {
			t.Errorf("catalog_version %s: parseVerdict() error = %v, want nil", cv, err)
			continue
		}
		if got := v.catalogVersion(); got != "" {
			t.Errorf("catalog_version %s: catalogVersion() = %q, want \"\"", cv, got)
		}
	}
}

func TestParseVerdictSchemaVersion(t *testing.T) {
	// A schema_version mismatch is not retried.
	for _, tc := range []struct {
		field string
		want  string
	}{
		{field: `"schema_version":"0.5",`, want: `unsupported schema_version "0.5" (plugin supports "0.3")`},
		{field: `"schema_version":"0.2",`, want: `unsupported schema_version "0.2" (plugin supports "0.3")`},
		{field: `"schema_version":"0.4",`, want: `unsupported schema_version "0.4" (plugin supports "0.3")`},
		{field: `"schema_version":"1.0",`, want: `unsupported schema_version "1.0" (plugin supports "0.3")`},
		{field: `"schema_version":"0.3.1",`, want: `unsupported schema_version "0.3.1" (plugin supports "0.3")`},
		{field: `"schema_version":0.3,`, want: `unsupported schema_version 0.3 (plugin supports "0.3")`},
		{field: `"schema_version":null,`, want: `unsupported schema_version null (plugin supports "0.3")`},
		{field: ``, want: `unsupported schema_version (missing) (plugin supports "0.3")`},
		// Checked before the rest is decoded, so a restructured verdict still
		// fails fast.
		{field: `"schema_version":"0.5","check_results":"renamed",`, want: `unsupported schema_version "0.5" (plugin supports "0.3")`},
	} {
		t.Run(tc.want, func(t *testing.T) {
			_, err := parseVerdict([]byte(`{` + tc.field + `"catalog_version":"dev"}`))
			var sv *schemaVersionError
			if !errors.As(err, &sv) {
				t.Fatalf("parseVerdict() error = %v, want a *schemaVersionError", err)
			}
			if err.Error() != tc.want {
				t.Errorf("parseVerdict() error = %q, want %q", err, tc.want)
			}
		})
	}
}

func TestParseVerdictNoVerdict(t *testing.T) {
	// Non-object stdout is retried as no verdict.
	for _, stdout := range []string{
		"",
		"not json",
		`{"schema_version":"0.3"`,
		"null",
		"[]",
		"123",
		`"str"`,
	} {
		t.Run(stdout, func(t *testing.T) {
			_, err := parseVerdict([]byte(stdout))
			var nv *noVerdictError
			if !errors.As(err, &nv) {
				t.Errorf("parseVerdict() error = %v, want a *noVerdictError", err)
			}
		})
	}
}

func TestParseVerdictMalformed(t *testing.T) {
	// A verdict with schema_version "0.3" whose fields have the wrong type is
	// a contract break, not a missing verdict: not retried.
	for _, tc := range []struct {
		name   string
		fields string
		// want is the exact reason, when the test fixes it.
		want string
	}{
		{name: "check_results not an array", fields: `"check_results":"not an array"`},
		{name: "check_id not a string", fields: `"check_results":[{"check_id":1}]`},
		{name: "skipped not a boolean", fields: `"check_results":[{"check_id":"a","skipped":"yes"}]`},
		{name: "messages not an array", fields: `"check_results":[{"check_id":"a","messages":"m"}]`},
		{name: "messages not strings", fields: `"check_results":[{"check_id":"a","messages":[1]}]`},
		{name: "skipped_checks not an array", fields: `"skipped_checks":{"check_id":"a"}`},
		{name: "skip_reason not a string", fields: `"skipped_checks":[{"check_id":"a","skip_reason":3}]`},
		{name: "skip_detail not a string", fields: `"skipped_checks":[{"check_id":"a","skip_reason":"R","skip_detail":3}]`},
		// An entry without a non-empty check_id would make the response fail
		// its schema, so it is malformed too.
		{name: "check_results check_id missing", fields: `"check_results":[{"check_id":"a"},{"skipped":false}]`, want: "malformed NodeVerdict: check_results[1] has no check_id"},
		{name: "check_results check_id empty", fields: `"check_results":[{"check_id":""}]`, want: "malformed NodeVerdict: check_results[0] has no check_id"},
		{name: "skipped_checks check_id missing", fields: `"skipped_checks":[{"skip_reason":"R"}]`, want: "malformed NodeVerdict: skipped_checks[0] has no check_id"},
		{name: "skipped_checks check_id empty", fields: `"check_results":[{"check_id":"a"}],"skipped_checks":[{"check_id":"b"},{"check_id":""}]`, want: "malformed NodeVerdict: skipped_checks[1] has no check_id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseVerdict([]byte(`{"schema_version":"0.3",` + tc.fields + `}`))
			var mv *malformedVerdictError
			if !errors.As(err, &mv) {
				t.Fatalf("parseVerdict() error = %v, want a *malformedVerdictError", err)
			}
			if got := err.Error(); !strings.HasPrefix(got, "malformed NodeVerdict: ") {
				t.Errorf("parseVerdict() error = %q, want prefix %q", got, "malformed NodeVerdict: ")
			}
			if tc.want != "" && err.Error() != tc.want {
				t.Errorf("parseVerdict() error = %q, want %q", err, tc.want)
			}
		})
	}
}

func TestVerdictCatalogVersion(t *testing.T) {
	for _, tc := range []struct {
		stdout string
		want   string
	}{
		{stdout: `{"schema_version":"0.3","catalog_version":"dev+70d8418343e6"}`, want: "dev+70d8418343e6"},
		// Preserved on a schema_version mismatch too.
		{stdout: `{"schema_version":"0.5","catalog_version":"dev"}`, want: "dev"},
		{stdout: `{"catalog_version":7}`, want: ""},
		{stdout: `{}`, want: ""},
		{stdout: `not json`, want: ""},
		{stdout: ``, want: ""},
	} {
		if got := verdictCatalogVersion([]byte(tc.stdout)); got != tc.want {
			t.Errorf("verdictCatalogVersion(%s) = %q, want %q", tc.stdout, got, tc.want)
		}
	}
}

// TestParseVerdictSchemaVersionBounded verifies bounded formatting for
// schema_version: a short non-string literal is shown as written, and
// anything else is quoted and cut.
func TestParseVerdictSchemaVersionBounded(t *testing.T) {
	long := strings.Repeat("9", 300)
	for _, tc := range []struct {
		name       string
		value      string
		wantPrefix string
	}{
		{name: "long string", value: `"` + strings.Repeat("x", 10000) + `"`, wantPrefix: `unsupported schema_version "xxx`},
		{name: "multi-line string", value: `"0.3\nFAKE"`, wantPrefix: `unsupported schema_version "0.3\nFAKE" (plugin supports "0.3")`},
		{name: "multi-line object", value: "{\n\"major\": 0,\n\"minor\": 3\n}", wantPrefix: `unsupported schema_version "{\n\"major\": 0,\n\"minor\": 3\n}"`},
		{name: "long array", value: `[` + strings.Repeat(`1,`, 5000) + `1]`, wantPrefix: `unsupported schema_version "[1,1`},
		{name: "long number", value: long, wantPrefix: `unsupported schema_version "999`},
		{name: "short number", value: `0.3`, wantPrefix: `unsupported schema_version 0.3 (plugin supports "0.3")`},
		{name: "boolean", value: `true`, wantPrefix: `unsupported schema_version true (plugin supports "0.3")`},
		// Numbers beyond float64 are not retried and stay bounded.
		{name: "beyond float64", value: `1e309`, wantPrefix: `unsupported schema_version 1e309 (plugin supports "0.3")`},
		{name: "1000-digit number", value: strings.Repeat("9", 1000), wantPrefix: `unsupported schema_version "999`},
		{name: "array beyond float64", value: `[1e309]`, wantPrefix: `unsupported schema_version "[1e309]" (plugin supports "0.3")`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseVerdict([]byte(`{"schema_version":` + tc.value + `}`))
			var sv *schemaVersionError
			if !errors.As(err, &sv) {
				t.Fatalf("parseVerdict() error = %v, want a *schemaVersionError", err)
			}
			if !strings.HasPrefix(err.Error(), tc.wantPrefix) {
				t.Errorf("parseVerdict() error = %.120q, want prefix %q", err, tc.wantPrefix)
			}
			checkBounded(t, err.Error())
		})
	}
}
