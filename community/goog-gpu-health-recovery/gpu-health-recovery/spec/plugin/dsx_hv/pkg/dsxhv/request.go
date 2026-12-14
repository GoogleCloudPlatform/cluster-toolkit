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
	"errors"
	"fmt"
	"sort"
)

const (
	// envelopeSchemaVersion is the only schema_version the plugin supports in
	// a request envelope. Every response envelope carries it too, including
	// errors for requests that could not be read. It is unrelated to
	// nodeVerdictSchemaVersion, the version of health-validation's output.
	envelopeSchemaVersion = "v1"

	// testID is the only testRegistry[].id the plugin runs.
	testID = "dsx-hv-passive-check"

	// maxRequestBytes is the largest request the plugin accepts on stdin.
	maxRequestBytes = 1 << 20
)

// parseRequest checks a request envelope read from stdin before anything
// else runs. It returns the envelope's request and the sorted params keys,
// which the plugin ignores. The error text is the reason of the error
// envelope; no request error is retried.
//
// The envelope's schema_version is checked before anything inside request is
// interpreted, so a version mismatch is reported whatever request holds.
// Unknown fields are ignored in the envelope and in request so newer engines
// can add fields.
func parseRequest(data []byte) (*Request, []string, error) {
	fields, err := parseRequestEnvelope(data)
	if err != nil {
		return nil, nil, err
	}

	id, err := requiredString(fields, "test_id")
	if err != nil {
		return nil, nil, fmt.Errorf("invalid request: %v", err)
	}
	if id == "" {
		return nil, nil, errors.New("invalid request: test_id is empty")
	}

	params, err := parseRequestParams(fields)
	if err != nil {
		return nil, nil, err
	}

	if id != testID {
		return nil, nil, fmt.Errorf("unsupported test_id %s", quoteString(id))
	}

	ignored := sortedKeys(params)
	return &Request{
		TestID: id,
		Params: RequestParams(params),
	}, ignored, nil
}

func parseRequestEnvelope(data []byte) (map[string]json.RawMessage, error) {
	if len(data) > maxRequestBytes {
		return nil, errors.New("invalid request: request larger than 1 MiB")
	}
	// Decoding into a map rejects non-objects, trailing data and a UTF-8 BOM.
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(data, &envelope); err != nil {
		return nil, fmt.Errorf("invalid request: %v", err)
	}
	if envelope == nil {
		return nil, errors.New("invalid request: request is null, want a JSON object")
	}

	version, err := requiredString(envelope, "schema_version")
	if err != nil {
		return nil, fmt.Errorf("invalid request: %v", err)
	}
	if version != envelopeSchemaVersion {
		return nil, fmt.Errorf("invalid request: unsupported schema_version %s", quoteString(version))
	}

	rawRequest, ok := envelope["request"]
	if !ok {
		return nil, errors.New("invalid request: missing request")
	}
	if isNull(rawRequest) {
		return nil, errors.New("invalid request: request is null, want an object")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(rawRequest, &fields); err != nil {
		return nil, fmt.Errorf("invalid request: request must be an object: %v", err)
	}
	return fields, nil
}

func parseRequestParams(fields map[string]json.RawMessage) (map[string]string, error) {
	rawParams, ok := fields["params"]
	if !ok {
		return nil, errors.New("invalid request: missing params")
	}
	if isNull(rawParams) {
		return nil, errors.New("invalid request: params is null, want an object")
	}
	var rawValues map[string]json.RawMessage
	if err := json.Unmarshal(rawParams, &rawValues); err != nil {
		return nil, fmt.Errorf("invalid request: params must be an object of strings: %v", err)
	}
	// Each value must be a JSON string, as in the request schema; decoding
	// into map[string]string would quietly turn null into "".
	params := make(map[string]string, len(rawValues))
	for _, k := range sortedKeys(rawValues) {
		s, err := jsonString(rawValues[k])
		if err != nil {
			return nil, fmt.Errorf("invalid request: params[%s] %v", quoteString(k), err)
		}
		params[k] = s
	}
	return params, nil
}

// requiredString returns fields[name], which must be present and a JSON
// string.
func requiredString(fields map[string]json.RawMessage, name string) (string, error) {
	raw, ok := fields[name]
	if !ok {
		return "", fmt.Errorf("missing %s", name)
	}
	s, err := jsonString(raw)
	if err != nil {
		return "", fmt.Errorf("%s %v", name, err)
	}
	return s, nil
}

// jsonString returns the value of raw, which must be a JSON string (not
// null). The error reads as a predicate: "must be a string, got ...".
func jsonString(raw json.RawMessage) (string, error) {
	// Only a JSON string is decoded: decoding anything else into any would
	// fail on a number too large for float64 (e.g. 1e309).
	var s string
	if !isJSONString(raw) || json.Unmarshal(raw, &s) != nil {
		return "", fmt.Errorf("must be a string, got %s", quoteRaw(raw))
	}
	return s, nil
}

// isJSONString reports whether raw, a valid JSON value, is a string.
func isJSONString(raw json.RawMessage) bool {
	return len(raw) > 0 && raw[0] == '"'
}

// sortedKeys returns the keys of m in order.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// isNull reports whether raw is the JSON literal null.
func isNull(raw json.RawMessage) bool {
	return string(raw) == "null"
}
