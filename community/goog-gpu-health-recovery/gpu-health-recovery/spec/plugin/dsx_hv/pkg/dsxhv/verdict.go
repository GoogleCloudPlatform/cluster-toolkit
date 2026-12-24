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
	"encoding/json"
	"fmt"
)

// nodeVerdictSchemaVersion is the NodeVerdict.schema_version the plugin
// understands: health-validation v0.4.0 (commit d2356c2). Any other
// value fails fast so renamed or restructured fields are never misread.
const nodeVerdictSchemaVersion = "0.7"

// nodeVerdict holds the parts of health-validation's NodeVerdict the plugin
// reads. Everything else, including the vendor evaluation fields, is only
// preserved in raw_output.
type nodeVerdict struct {
	// CatalogVersion stays raw so a non-string value does not fail the
	// verdict; it is informational only. Use catalogVersion.
	CatalogVersion json.RawMessage `json:"catalog_version"`
	CheckResults   []checkResult   `json:"check_results"`
	SkippedChecks  []skippedCheck  `json:"skipped_checks"`
}

// catalogVersion returns NodeVerdict.catalog_version, or "" when it is
// missing or not a string.
func (v *nodeVerdict) catalogVersion() string {
	var s string
	if json.Unmarshal(v.CatalogVersion, &s) != nil {
		return ""
	}
	return s
}

// checkResult is one NodeVerdict.check_results[] entry.
type checkResult struct {
	CheckID string `json:"check_id"`
	Skipped bool   `json:"skipped"`
	// ObservedValues stays raw: it may be omitted, null, or malformed, and its
	// numbers must keep their exact literals.
	ObservedValues json.RawMessage `json:"observed_values"`
	// AffectedEntities stays raw so an entry that is not a string does not
	// fail the verdict. It is only read to attribute a result that has no
	// observed_values.gpu_id; see entityFor.
	AffectedEntities json.RawMessage `json:"affected_entities"`
	// Messages is free text, only shown in the report. As for every field the
	// plugin reads, a null counts as omitted, so a null entry reads as "".
	Messages []string `json:"messages"`
}

// skippedCheck is one NodeVerdict.skipped_checks[] entry.
type skippedCheck struct {
	CheckID    string `json:"check_id"`
	SkipReason string `json:"skip_reason"`
	SkipDetail string `json:"skip_detail"`
}

// noVerdictError means health-validation's stdout is not a NodeVerdict: it is
// not a JSON object. The plugin retries.
type noVerdictError struct {
	detail string
}

func (e *noVerdictError) Error() string {
	return "no verdict: " + e.detail
}

// schemaVersionError means the NodeVerdict has an unsupported schema_version.
// The plugin does not retry; Error is the reason of the error envelope.
type schemaVersionError struct {
	// got is the schema_version as found: a quoted string, a short JSON
	// literal as written, a quoted object or array, or "(missing)".
	got string
}

// nonStringSchemaVersion formats a schema_version that is not a string. A
// short number, true, false or null is shown as written, so the number 0.7
// stays distinct from the string "0.7"; an object, an array, or anything long
// is quoted and cut like any other input value.
func nonStringSchemaVersion(raw json.RawMessage) string {
	if len(raw) == 0 || raw[0] == '{' || raw[0] == '[' || len(raw) > maxQuotedRaw {
		return quoteRaw(raw)
	}
	return string(raw)
}

func (e *schemaVersionError) Error() string {
	return fmt.Sprintf("unsupported schema_version %s (plugin supports %q)", e.got, nodeVerdictSchemaVersion)
}

// malformedVerdictError means the NodeVerdict has a supported schema_version
// but a field the plugin reads has the wrong type (for example check_results
// is not an array), or an entry has a missing or empty check_id.
// health-validation produced a verdict, so this is a contract break that a
// retry would only repeat: the plugin does not retry. Error is the reason of
// the error envelope.
type malformedVerdictError struct {
	detail string
}

func (e *malformedVerdictError) Error() string {
	return "malformed NodeVerdict: " + e.detail
}

// parseVerdict decodes health-validation's stdout from a run that exited 0 or
// 1. It returns a *noVerdictError when stdout is not a JSON object, a
// *schemaVersionError when schema_version is not nodeVerdictSchemaVersion,
// and a *malformedVerdictError when a field it reads has the wrong type or an
// entry has no check_id.
// schema_version is checked before the rest is decoded.
func parseVerdict(stdout []byte) (*nodeVerdict, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(stdout, &top); err != nil {
		return nil, &noVerdictError{detail: fmt.Sprintf("stdout is not a JSON object: %v", err)}
	}
	if top == nil {
		return nil, &noVerdictError{detail: "stdout is null, want a JSON object"}
	}
	raw, ok := top["schema_version"]
	if !ok {
		return nil, &schemaVersionError{got: "(missing)"}
	}
	// Only a JSON string is decoded: decoding anything else into any would fail
	// on a number too large for float64 (e.g. 1e309) and lose the real cause.
	if !isJSONString(raw) {
		return nil, &schemaVersionError{got: nonStringSchemaVersion(raw)}
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, &schemaVersionError{got: quoteRaw(raw)}
	}
	if s != nodeVerdictSchemaVersion {
		return nil, &schemaVersionError{got: quoteString(s)}
	}
	var v nodeVerdict
	if err := json.Unmarshal(stdout, &v); err != nil {
		return nil, &malformedVerdictError{detail: err.Error()}
	}
	// Every entry needs a check_id: the response schema requires a non-empty
	// one, so emitting "" would get the whole plugin output rejected.
	for i, r := range v.CheckResults {
		if r.CheckID == "" {
			return nil, &malformedVerdictError{detail: fmt.Sprintf("check_results[%d] has no check_id", i)}
		}
	}
	for i, s := range v.SkippedChecks {
		if s.CheckID == "" {
			return nil, &malformedVerdictError{detail: fmt.Sprintf("skipped_checks[%d] has no check_id", i)}
		}
	}
	return &v, nil
}

// verdictCatalogVersion returns NodeVerdict.catalog_version when stdout is a
// JSON object with a string catalog_version, and "" otherwise. It does not
// look at schema_version, so raw_output keeps the catalog version on a
// schema_version mismatch too.
func verdictCatalogVersion(stdout []byte) string {
	var top struct {
		CatalogVersion any `json:"catalog_version"`
	}
	if err := json.Unmarshal(stdout, &top); err != nil {
		return ""
	}
	s, _ := top.CatalogVersion.(string)
	return s
}
