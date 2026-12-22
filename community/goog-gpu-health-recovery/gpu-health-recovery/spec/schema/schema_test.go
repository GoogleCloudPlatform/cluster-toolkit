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

// Package schema_test checks the schemas in this directory: each schema
// compiles, each example validates, known-bad documents are rejected, and
// property names follow the casing of their format (snake_case for the
// plugin wire contracts, camelCase for the HealthRecoverySpec YAML).
package schema_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v5"
	"gopkg.in/yaml.v3"
)

// schemaFiles maps each schema file to its example documents.
var schemaFiles = map[string][]string{
	"test_plugin_request.v1.schema.json":        {"test_plugin_request.json"},
	"test_plugin_response.v1.schema.json":       {"test_plugin_response.json", "test_plugin_error.json"},
	"recovery_plugin_request.v1.schema.json":    {"recovery_plugin_request.json"},
	"recovery_plugin_response.v1.schema.json":   {"recovery_plugin_response.json", "recovery_plugin_error.json"},
	"summary_report.v1.schema.json":             {"summary_report_pass.json", "summary_report_recovery.json"},
	"health_recovery_spec.v1alpha1.schema.json": {"health_recovery_spec.yaml"},
}

// specSchema is the HealthRecoverySpec schema. Its YAML keys are camelCase;
// all other schemas here describe snake_case JSON.
const specSchema = "health_recovery_spec.v1alpha1.schema.json"

func readFile(t *testing.T, rel string) []byte {
	t.Helper()
	data, err := os.ReadFile(rel)
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return data
}

func compile(t *testing.T, name string) *jsonschema.Schema {
	t.Helper()
	c := jsonschema.NewCompiler()
	c.Draft = jsonschema.Draft2020
	url := "file:///schemas/" + name
	if err := c.AddResource(url, bytes.NewReader(readFile(t, name))); err != nil {
		t.Fatalf("add %s: %v", name, err)
	}
	s, err := c.Compile(url)
	if err != nil {
		t.Fatalf("compile %s: %v", name, err)
	}
	return s
}

// decodeExample decodes a JSON example, or a YAML one (*.yaml) by converting
// it to JSON first so the validator sees JSON types.
func decodeExample(t *testing.T, name string, data []byte) any {
	t.Helper()
	if strings.HasSuffix(name, ".yaml") {
		var v any
		if err := yaml.Unmarshal(data, &v); err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		j, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("convert %s to JSON: %v", name, err)
		}
		data = j
	}
	return decode(t, data)
}

func decode(t *testing.T, data []byte) any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("decode: %v\n%s", err, data)
	}
	return v
}

// TestSchemaFilesListed checks that every *.schema.json file is covered here.
func TestSchemaFilesListed(t *testing.T) {
	matches, err := filepath.Glob("*.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, m := range matches {
		got = append(got, filepath.Base(m))
	}
	var want []string
	for f := range schemaFiles {
		want = append(want, f)
	}
	sort.Strings(got)
	sort.Strings(want)
	if len(got) != len(want) {
		t.Fatalf("schema files = %q, want %q (add new schemas to schemaFiles)", got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("schema files = %q, want %q (add new schemas to schemaFiles)", got, want)
		}
	}
}

// schemaIDPrefix is the common prefix of every schema's $id. The URI is an
// identifier only and does not resolve.
const schemaIDPrefix = "https://healthrecovery.cloud.google.com/schemas/"

// TestSchemaIDs checks that every schema has the absolute $id that follows
// from its file name: <message>.<version>.schema.json has the $id
// schemaIDPrefix + <message in kebab-case> + "/" + <version>.
func TestSchemaIDs(t *testing.T) {
	for name := range schemaFiles {
		message, rest, ok := strings.Cut(name, ".")
		version, suffix, ok2 := strings.Cut(rest, ".")
		if !ok || !ok2 || suffix != "schema.json" {
			t.Errorf("schema file name %q is not <message>.<version>.schema.json", name)
			continue
		}
		want := schemaIDPrefix + strings.ReplaceAll(message, "_", "-") + "/" + version
		var schema struct {
			ID string `json:"$id"`
		}
		if err := json.Unmarshal(readFile(t, name), &schema); err != nil {
			t.Errorf("decoding %s: %v", name, err)
			continue
		}
		if schema.ID != want {
			t.Errorf("%s: $id = %q, want %q", name, schema.ID, want)
		}
	}
}

func TestExamplesValidate(t *testing.T) {
	for name, examples := range schemaFiles {
		s := compile(t, name)
		for _, ex := range examples {
			if err := s.Validate(decodeExample(t, ex, readFile(t, filepath.Join("examples", ex)))); err != nil {
				t.Errorf("examples/%s does not validate against %s: %v", ex, name, err)
			}
		}
	}
}

func TestInvalidDocumentsRejected(t *testing.T) {
	for _, tc := range []struct {
		name, schema, doc string
	}{
		{"test request missing test_id", "test_plugin_request.v1.schema.json",
			`{"schema_version":"v1","request":{"params":{}}}`},
		{"test request with unsupported schema_version", "test_plugin_request.v1.schema.json",
			`{"schema_version":"v2","request":{"test_id":"t","params":{}}}`},
		{"test request without schema_version", "test_plugin_request.v1.schema.json",
			`{"request":{"test_id":"t","params":{}}}`},
		{"test request without the envelope", "test_plugin_request.v1.schema.json",
			`{"schema_version":"v1","test_id":"t","params":{}}`},
		{"response with a camelCase key", "test_plugin_response.v1.schema.json",
			`{"schema_version":"v1","response":{"plugin_version":"p","raw_output":"","measurements":[{"checkId":"c","entity":{"node":{}},"values":{},"messages":[]}]}}`},
		{"entity with both node and gpu", "test_plugin_response.v1.schema.json",
			`{"schema_version":"v1","response":{"plugin_version":"p","raw_output":"","measurements":[{"check_id":"c","entity":{"node":{},"gpu":{"uuid":"u"}},"values":{},"messages":[]}]}}`},
		{"gpu entity without uuid", "test_plugin_response.v1.schema.json",
			`{"schema_version":"v1","response":{"plugin_version":"p","raw_output":"","measurements":[{"check_id":"c","entity":{"gpu":{}},"values":{},"messages":[]}]}}`},
		{"gpu entity with empty uuid", "test_plugin_response.v1.schema.json",
			`{"schema_version":"v1","response":{"plugin_version":"p","raw_output":"","measurements":[{"check_id":"c","entity":{"gpu":{"uuid":""}},"values":{},"messages":[]}]}}`},
		{"gpu entity with bus_id", "test_plugin_response.v1.schema.json",
			`{"schema_version":"v1","response":{"plugin_version":"p","raw_output":"","measurements":[{"check_id":"c","entity":{"gpu":{"uuid":"u","bus_id":"0008:06:00"}},"values":{},"messages":[]}]}}`},
		{"measurement with empty error", "test_plugin_response.v1.schema.json",
			`{"schema_version":"v1","response":{"plugin_version":"p","raw_output":"","measurements":[{"check_id":"c","entity":{"node":{}},"error":"","values":{},"messages":[]}]}}`},
		{"test error without reason", "test_plugin_response.v1.schema.json",
			`{"schema_version":"v1","error":{"raw_output":""}}`},
		{"test error with empty reason", "test_plugin_response.v1.schema.json",
			`{"schema_version":"v1","error":{"reason":"","raw_output":""}}`},
		{"test error without raw_output", "test_plugin_response.v1.schema.json",
			`{"schema_version":"v1","error":{"reason":"r"}}`},
		{"test response with neither response nor error", "test_plugin_response.v1.schema.json",
			`{"schema_version":"v1"}`},
		{"test response with both response and error", "test_plugin_response.v1.schema.json",
			`{"schema_version":"v1","response":{"plugin_version":"p","raw_output":"","measurements":[]},"error":{"reason":"r","raw_output":""}}`},
		{"test response without schema_version", "test_plugin_response.v1.schema.json",
			`{"response":{"plugin_version":"p","raw_output":"","measurements":[]}}`},
		{"test response with unsupported schema_version", "test_plugin_response.v1.schema.json",
			`{"schema_version":"v2","response":{"plugin_version":"p","raw_output":"","measurements":[]}}`},
		{"test response without the envelope", "test_plugin_response.v1.schema.json",
			`{"schema_version":"v1","plugin_version":"p","raw_output":"","measurements":[]}`},
		{"test response with an unknown envelope field", "test_plugin_response.v1.schema.json",
			`{"schema_version":"v1","new_field":1,"response":{"plugin_version":"p","raw_output":"","measurements":[]}}`},
		{"test response with an unknown response field", "test_plugin_response.v1.schema.json",
			`{"schema_version":"v1","response":{"plugin_version":"p","raw_output":"","measurements":[],"new_field":1}}`},
		{"test error with an unknown error field", "test_plugin_response.v1.schema.json",
			`{"schema_version":"v1","error":{"reason":"r","raw_output":"","new_field":1}}`},
		{"recovery request without instance_name", "recovery_plugin_request.v1.schema.json",
			`{"schema_version":"v1","request":{"context":{"action":"a","node":{"zone":"z"}},"parameters":{}}}`},
		{"recovery request without zone", "recovery_plugin_request.v1.schema.json",
			`{"schema_version":"v1","request":{"context":{"action":"a","node":{"instance_name":"n"}},"parameters":{}}}`},
		{"recovery request with empty node", "recovery_plugin_request.v1.schema.json",
			`{"schema_version":"v1","request":{"context":{"action":"a","node":{}},"parameters":{}}}`},
		{"recovery request with empty instance_name", "recovery_plugin_request.v1.schema.json",
			`{"schema_version":"v1","request":{"context":{"action":"a","node":{"instance_name":"","zone":"z"}},"parameters":{}}}`},
		{"recovery request with empty zone", "recovery_plugin_request.v1.schema.json",
			`{"schema_version":"v1","request":{"context":{"action":"a","node":{"instance_name":"n","zone":""}},"parameters":{}}}`},
		{"recovery request with empty project_number", "recovery_plugin_request.v1.schema.json",
			`{"schema_version":"v1","request":{"context":{"action":"a","node":{"instance_name":"n","zone":"z","project_number":""}},"parameters":{}}}`},
		{"recovery request without schema_version", "recovery_plugin_request.v1.schema.json",
			`{"request":{"context":{"action":"a","node":{"instance_name":"n","zone":"z"}},"parameters":{}}}`},
		{"summary report without schema_version", "summary_report.v1.schema.json",
			`{"timestamp": "", "journey_id": "", "report_type": "PASS_REPORT", "journey_status": "CLOSED", "latest_detection_result": {"status": "HEALTHY", "pass_count": 1, "no_result_count": 0, "fail_count": 0}}`},
		{"summary report with unsupported schema_version", "summary_report.v1.schema.json",
			`{"schema_version": "v2", "timestamp": "", "journey_id": "", "report_type": "PASS_REPORT", "journey_status": "CLOSED", "latest_detection_result": {"status": "HEALTHY", "pass_count": 1, "no_result_count": 0, "fail_count": 0}}`},
		{"summary report with a numeric schema_version", "summary_report.v1.schema.json",
			`{"schema_version": 1, "timestamp": "", "journey_id": "", "report_type": "PASS_REPORT", "journey_status": "CLOSED", "latest_detection_result": {"status": "HEALTHY", "pass_count": 1, "no_result_count": 0, "fail_count": 0}}`},
		{"summary report without journey_id", "summary_report.v1.schema.json",
			`{"schema_version": "v1", "timestamp": "", "report_type": "PASS_REPORT", "journey_status": "CLOSED", "latest_detection_result": {"status": "HEALTHY", "pass_count": 1, "no_result_count": 0, "fail_count": 0}}`},
		{"pass report with a recovery guide", "summary_report.v1.schema.json",
			`{"schema_version": "v1", "timestamp": "", "journey_id": "", "report_type": "PASS_REPORT", "journey_status": "CLOSED", "latest_detection_result": {"status": "HEALTHY", "pass_count": 1, "no_result_count": 0, "fail_count": 0}, "recovery_guide": {"action_id": "reboot", "recovery_command": "cmd", "customer_message": "m"}}`},
		{"recovery report without a recovery guide", "summary_report.v1.schema.json",
			`{"schema_version": "v1", "timestamp": "", "journey_id": "", "report_type": "RECOVERY_REPORT", "journey_status": "OPEN", "latest_detection_result": {"status": "UNHEALTHY", "pass_count": 0, "no_result_count": 0, "fail_count": 1}, "latest_diagnostic_result": {"verdicts": []}}`},
		{"summary report gpu with empty uuid", "summary_report.v1.schema.json",
			`{"schema_version": "v1", "timestamp": "", "journey_id": "", "report_type": "RECOVERY_REPORT", "journey_status": "OPEN", "latest_detection_result": {"status": "UNHEALTHY", "pass_count": 0, "no_result_count": 0, "fail_count": 1, "failed_checks": [{"test_id": "t", "checks": [{"entity": {"gpu": {"uuid": ""}}, "check_id": "c", "result": "FAIL"}]}]}, "latest_diagnostic_result": {"verdicts": []}, "recovery_guide": {"action_id": "reboot", "recovery_command": "cmd", "customer_message": "m"}}`},
		{"summary report not_run_checks with a FAIL check", "summary_report.v1.schema.json",
			`{"schema_version": "v1", "timestamp": "", "journey_id": "", "report_type": "PASS_REPORT", "journey_status": "CLOSED", "latest_detection_result": {"status": "HEALTHY", "pass_count": 1, "no_result_count": 1, "fail_count": 0, "not_run_checks": [{"test_id": "t", "checks": [{"entity": {"node": {}}, "check_id": "c", "result": "FAIL"}]}]}}`},
		{"summary report not_run_checks check without error", "summary_report.v1.schema.json",
			`{"schema_version": "v1", "timestamp": "", "journey_id": "", "report_type": "PASS_REPORT", "journey_status": "CLOSED", "latest_detection_result": {"status": "HEALTHY", "pass_count": 1, "no_result_count": 1, "fail_count": 0, "not_run_checks": [{"test_id": "t", "checks": [{"entity": {"node": {}}, "check_id": "c", "result": "NO_RESULT"}]}]}}`},
		{"summary report failed_checks with a NO_RESULT check", "summary_report.v1.schema.json",
			`{"schema_version": "v1", "timestamp": "", "journey_id": "", "report_type": "RECOVERY_REPORT", "journey_status": "OPEN", "latest_detection_result": {"status": "UNHEALTHY", "pass_count": 0, "no_result_count": 0, "fail_count": 1, "failed_checks": [{"test_id": "t", "checks": [{"entity": {"node": {}}, "check_id": "c", "result": "NO_RESULT", "error": "e"}]}]}, "latest_diagnostic_result": {"verdicts": []}, "recovery_guide": {"action_id": "reboot", "recovery_command": "cmd", "customer_message": "m"}}`},
		{"summary report with a camelCase key", "summary_report.v1.schema.json",
			`{"schema_version": "v1", "timestamp": "", "journey_id": "", "reportType": "PASS_REPORT", "journey_status": "CLOSED"}`},
		{"recovery response with neither response nor error", "recovery_plugin_response.v1.schema.json",
			`{"schema_version":"v1"}`},
		{"spec without metadata.specVersion", specSchema,
			strings.Replace(specWithAction(validSpecAction), `"specVersion":1,`, ``, 1)},
		{"spec with metadata.specVersion 0", specSchema,
			strings.Replace(specWithAction(validSpecAction), `"specVersion":1,`, `"specVersion":0,`, 1)},
		{"spec with an unknown apiVersion", specSchema,
			strings.Replace(specWithAction(validSpecAction), `"apiVersion":"healthrecovery.cloud.google.com/v1alpha1"`, `"apiVersion":"healthrecovery.cloud.google.com/v1"`, 1)},
		{"spec with the apiVersion of another group", specSchema,
			strings.Replace(specWithAction(validSpecAction), `"apiVersion":"healthrecovery.cloud.google.com/v1alpha1"`, `"apiVersion":"gpu-health-recovery/v1alpha1"`, 1)},
		{"spec with an empty apiVersion", specSchema,
			strings.Replace(specWithAction(validSpecAction), `"apiVersion":"healthrecovery.cloud.google.com/v1alpha1"`, `"apiVersion":""`, 1)},
		{"spec criterion with a platform-keyed value map", specSchema,
			specWithCriterion(`{"id":"c","signal":"s","operator":"EQUAL","value":{"gb200":0}}`)},
		{"spec criterion with both value and valueByPlatform", specSchema,
			specWithCriterion(`{"id":"c","signal":"s","operator":"EQUAL","value":0,"valueByPlatform":[{"platform":"gb200","value":0}]}`)},
		{"spec criterion with neither value nor valueByPlatform", specSchema,
			specWithCriterion(`{"id":"c","signal":"s","operator":"EQUAL"}`)},
		{"spec platformValue without platform", specSchema,
			specWithCriterion(`{"id":"c","signal":"s","operator":"EQUAL","valueByPlatform":[{"value":0}]}`)},
		{"spec criterion with unsupported GREATER_THAN operator", specSchema,
			specWithCriterion(`{"id":"c","signal":"s","operator":"GREATER_THAN","value":0}`)},
		{"spec criterion with unknown operator", specSchema,
			specWithCriterion(`{"id":"c","signal":"s","operator":"GE","value":0}`)},
		{"spec check with removed parameters field", specSchema,
			`{"apiVersion":"healthrecovery.cloud.google.com/v1alpha1","kind":"HealthRecoverySpec","metadata":{"name":"n","specVersion":1,"targetPlatform":["gb200"]},` +
				`"testSuites":[{"id":"s","tests":["t"]}],` +
				`"testRegistry":[{"id":"t","plugin":"p","intrusiveness":"PASSIVE",` +
				`"checks":[{"id":"c","parameters":{"k":"v"},"emittedValues":[{"name":"s","type":"integer"}],"criteria":[{"id":"k","signal":"s","operator":"EQUAL","value":0}]}]}],` +
				`"attributionRules":[],"verdictMappings":[],` +
				`"recoveryActionRegistry":[{"id":"a","priority":1,"applicableEntity":"NODE","plugin":"p","lifecycle":"TERMINAL_ESCALATION"}]}`},
		{"spec action with lifeCycle instead of lifecycle", specSchema,
			specWithAction(`{"id":"a","priority":1,"applicableEntity":"NODE","plugin":"p","lifeCycle":"TERMINAL_ESCALATION"}`)},
		{"spec action with scope instead of applicableEntity", specSchema,
			specWithAction(`{"id":"a","priority":1,"scope":"NODE","plugin":"p","lifecycle":"TERMINAL_ESCALATION"}`)},
		{"spec action plugin with a path", specSchema,
			specWithAction(`{"id":"a","priority":1,"applicableEntity":"NODE","plugin":"bin/p","lifecycle":"TERMINAL_ESCALATION"}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := compile(t, tc.schema).Validate(decode(t, []byte(tc.doc))); err == nil {
				t.Errorf("%s accepted %s, want rejected", tc.schema, tc.doc)
			}
		})
	}
}

// TestForwardCompatibleFields checks the documented unknown-field policy:
// requests and recovery messages accept unknown fields.
// TestSummaryReportNotRunChecks: a PASS_REPORT may carry not_run_checks whose
// checks are NO_RESULT with an error, and that document validates.
func TestSummaryReportNotRunChecks(t *testing.T) {
	s := compile(t, "summary_report.v1.schema.json")
	doc := `{"schema_version": "v1", "timestamp": "", "journey_id": "", "report_type": "PASS_REPORT", "journey_status": "CLOSED",
		"latest_detection_result": {"status": "HEALTHY", "pass_count": 99, "no_result_count": 1, "fail_count": 0,
		"not_run_checks": [{"test_id": "dsx-hv-passive-check", "checks": [
			{"entity": {"node": {}}, "check_id": "em_probe", "result": "NO_RESULT", "error": "metadata server unreachable"}]}]}}`
	if err := s.Validate(decode(t, []byte(doc))); err != nil {
		t.Errorf("PASS_REPORT with not_run_checks does not validate: %v", err)
	}
}

func TestForwardCompatibleFields(t *testing.T) {
	for _, tc := range []struct {
		name, schema, doc string
	}{
		{"test request with new fields", "test_plugin_request.v1.schema.json",
			`{"schema_version":"v1","request":{"test_id":"t","params":{},"new":1},"new":1}`},
		{"recovery request with new fields", "recovery_plugin_request.v1.schema.json",
			`{"schema_version":"v1","request":{"context":{"action":"a","node":{"instance_name":"n","zone":"z","new":1},"new":1},"parameters":{},"new":1}}`},
		{"recovery response with a new field", "recovery_plugin_response.v1.schema.json",
			`{"schema_version":"v1","response":{"command":"c","new":1}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := compile(t, tc.schema).Validate(decode(t, []byte(tc.doc))); err != nil {
				t.Errorf("%s rejected %s: %v", tc.schema, tc.doc, err)
			}
		})
	}
}

// TestSpecCategoryIsOpen checks that verdictMappings[].category is any
// non-empty string: the schema does not fix the values, because the recovery
// plugins that read the category define which ones they support.
func TestSpecCategoryIsOpen(t *testing.T) {
	s := compile(t, specSchema)
	withCategory := func(category string) string {
		mapping := `{"verdict":"c",` + category + `"recoveryActions":["a"],"validationSuite":"s"}`
		return strings.Replace(specWithAction(validSpecAction), `"verdictMappings":[]`, `"verdictMappings":[`+mapping+`]`, 1)
	}
	for _, tc := range []struct {
		name     string
		category string // the "category" member with a trailing comma, or ""
		wantOK   bool
	}{
		{name: "omitted", category: ``, wantOK: true},
		{name: "known_value", category: `"category":"UNRECOVERABLE_GPU_ERROR",`, wantOK: true},
		{name: "other_value", category: `"category":"SOME_OTHER_CATEGORY",`, wantOK: true},
		{name: "empty", category: `"category":"",`, wantOK: false},
		{name: "not_a_string", category: `"category":1,`, wantOK: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := withCategory(tc.category)
			err := s.Validate(decode(t, []byte(doc)))
			if gotOK := err == nil; gotOK != tc.wantOK {
				t.Errorf("%s accepted %s = %t, want %t (validation error: %v)", specSchema, doc, gotOK, tc.wantOK, err)
			}
		})
	}
}

// specWithCriterion returns a minimal HealthRecoverySpec whose only check has
// the given criterion.
func specWithCriterion(criterion string) string {
	return `{"apiVersion":"healthrecovery.cloud.google.com/v1alpha1","kind":"HealthRecoverySpec","metadata":{"name":"n","specVersion":1,"targetPlatform":["gb200"]},` +
		`"testSuites":[{"id":"s","tests":["t"]}],` +
		`"testRegistry":[{"id":"t","plugin":"p","intrusiveness":"PASSIVE","timeoutSec":60,` +
		`"checks":[{"id":"c","emittedValues":[{"name":"s","type":"integer"}],"criteria":[` + criterion + `]}]}],` +
		`"attributionRules":[],"verdictMappings":[],` +
		`"recoveryActionRegistry":[{"id":"a","priority":1,"applicableEntity":"NODE","plugin":"p","lifecycle":"TERMINAL_ESCALATION"}]}`
}

// validSpecAction is a recovery action that the spec schema accepts.
const validSpecAction = `{"id":"a","priority":1,"applicableEntity":"NODE","plugin":"p","lifecycle":"TERMINAL_ESCALATION"}`

// specWithAction returns a minimal HealthRecoverySpec whose only recovery
// action is the given one.
func specWithAction(action string) string {
	return `{"apiVersion":"healthrecovery.cloud.google.com/v1alpha1","kind":"HealthRecoverySpec","metadata":{"name":"n","specVersion":1,"targetPlatform":["gb200"]},` +
		`"testSuites":[{"id":"s","tests":["t"]}],` +
		`"testRegistry":[{"id":"t","plugin":"p","intrusiveness":"PASSIVE","timeoutSec":60,` +
		`"checks":[{"id":"c","emittedValues":[{"name":"s","type":"integer"}],"criteria":[` +
		`{"id":"k","signal":"s","operator":"EQUAL","value":0}]}]}],` +
		`"attributionRules":[],"verdictMappings":[],"recoveryActionRegistry":[` + action + `]}`
}

// TestSpecHelpersValid checks that the minimal specs used above are valid
// when given a valid criterion and action, so each rejected case fails only
// because of the field it changes.
func TestSpecHelpersValid(t *testing.T) {
	s := compile(t, specSchema)
	for _, doc := range []string{
		specWithCriterion(`{"id":"c","signal":"s","operator":"EQUAL","value":0}`),
		specWithCriterion(`{"id":"c","signal":"s","operator":"EQUAL","valueByPlatform":[{"platform":"gb200","value":0}]}`),
		// Omitting timeoutSec is valid (defaults to 60s).
		`{"apiVersion":"healthrecovery.cloud.google.com/v1alpha1","kind":"HealthRecoverySpec","metadata":{"name":"n","specVersion":1,"targetPlatform":["gb200"]},` +
			`"testSuites":[{"id":"s","tests":["t"]}],` +
			`"testRegistry":[{"id":"t","plugin":"p","intrusiveness":"PASSIVE",` +
			`"checks":[{"id":"c","emittedValues":[{"name":"s","type":"integer"}],"criteria":[{"id":"k","signal":"s","operator":"EQUAL","value":0}]}]}],` +
			`"attributionRules":[],"verdictMappings":[],` +
			`"recoveryActionRegistry":[{"id":"a","priority":1,"applicableEntity":"NODE","plugin":"p","lifecycle":"TERMINAL_ESCALATION"}]}`,
		specWithAction(validSpecAction),
	} {
		if err := s.Validate(decode(t, []byte(doc))); err != nil {
			t.Errorf("minimal spec rejected: %v\n%s", err, doc)
		}
	}
}

var (
	snakeCase = regexp.MustCompile(`^[a-z][a-z0-9]*(_[a-z0-9]+)*$`)
	camelCase = regexp.MustCompile(`^[a-z][a-zA-Z0-9]*$`)
)

// TestPropertyNamesCasing checks every key under "properties",
// "dependentRequired" and "required" in every schema: snake_case for the
// plugin wire contracts, camelCase for the HealthRecoverySpec YAML.
func TestPropertyNamesCasing(t *testing.T) {
	for name := range schemaFiles {
		want, wantName := snakeCase, "snake_case"
		if name == specSchema {
			want, wantName = camelCase, "camelCase"
		}
		checkPropertyNamesCasing(t, name, "", decode(t, readFile(t, name)), want, wantName)
	}
}

func checkPropertyNamesCasing(t *testing.T, name, path string, v any, want *regexp.Regexp, wantName string) {
	t.Helper()
	switch v := v.(type) {
	case map[string]any:
		for k, child := range v {
			checkSchemaFieldCasing(t, name, path, k, child, want, wantName)
			checkPropertyNamesCasing(t, name, path+"."+k, child, want, wantName)
		}
	case []any:
		for _, child := range v {
			checkPropertyNamesCasing(t, name, path, child, want, wantName)
		}
	}
}

func checkSchemaFieldCasing(t *testing.T, name, path, key string, child any, want *regexp.Regexp, wantName string) {
	t.Helper()
	switch key {
	case "properties", "dependentRequired":
		if props, ok := child.(map[string]any); ok {
			for p := range props {
				if !want.MatchString(p) {
					t.Errorf("%s: %s.%s: property %q is not %s", name, path, key, p, wantName)
				}
			}
		}
	case "required":
		if req, ok := child.([]any); ok {
			for _, p := range req {
				if s, _ := p.(string); !want.MatchString(s) {
					t.Errorf("%s: %s.required: %q is not %s", name, path, s, wantName)
				}
			}
		}
	}
}
