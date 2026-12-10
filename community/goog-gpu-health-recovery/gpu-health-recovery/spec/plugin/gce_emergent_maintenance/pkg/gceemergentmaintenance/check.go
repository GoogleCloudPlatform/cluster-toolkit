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
	"sort"
)

// IDs that the check subcommand serves, as the HealthRecoverySpec defines them.
const (
	// testID is the only testPluginRequest.TestID the check subcommand accepts.
	testID = "emergent-maintenance-check"
	// checkID is the measurement.CheckID of the one measurement in the response.
	checkID = "emergent_maintenance_pending"
)

// paramSource is the testPluginRequest.Params key that selects the metadata
// ingestion mode: sourceMDS or sourceFile. Omitted or empty means sourceMDS.
const paramSource = "source"

// Keys of measurement.Values in the check response.
const (
	// valueMaintenanceStatus holds statusPending, statusOngoing or statusNone.
	valueMaintenanceStatus = "maintenance_status"
	// valueMaintenanceType holds typeScheduled or typeUnscheduled, or "" when
	// the status is statusNone.
	valueMaintenanceType = "maintenance_type"
	// valueCanReschedule holds a bool: whether CTM can be triggered now.
	valueCanReschedule = "can_reschedule"
	// valueEmergentMaintenancePending holds a bool: the signal the suggested
	// emergent_maintenance_pending criterion evaluates.
	valueEmergentMaintenancePending = "emergent_maintenance_pending"
)

// decodeErrorPrefix starts the reason of every request that can't be decoded.
const decodeErrorPrefix = "decoding request: "

// maxRequestBytes is the largest request the plugin reads from stdin. The
// engine writes a small request and closes stdin, so the limit only keeps a
// caller that passes an oversized or endless stream from exhausting memory.
const maxRequestBytes = 1 << 20

// runCheck implements the check subcommand and returns the process exit code.
//
// It reads one request envelope from env.Stdin and writes exactly one
// testPluginEnvelope to env.Stdout:
//
//   - A response envelope, returning exitOK, when it collects the maintenance
//     state. That includes PENDING and ONGOING maintenance.
//   - An error envelope, returning exitError, when the request is invalid, the
//     plugin config is invalid, the source is misconfigured, collection
//     still fails after the retries, or ctx is cancelled.
//
// The error's raw_output names sourceFile only when a valid request selected
// sourceFile. It names sourceMDS otherwise, including for every request that
// fails decoding or validation, whatever its params["source"] says.
func runCheck(ctx context.Context, env Env) int {
	logf := func(format string, args ...any) {
		_, _ = fmt.Fprintf(env.Stderr, pluginName+": "+format+"\n", args...)
	}

	req, err := decodeRequest(env.Stdin)
	if err != nil {
		return writeError(env, newError(err.Error(), sourceMDS, ""))
	}
	mode, err := validateRequest(req, logf)
	if err != nil {
		return writeError(env, newError(err.Error(), sourceMDS, ""))
	}
	// From here on the request is valid, and mode is the source it selected.
	// Only now is the plugin config read, so that an invalid request is
	// reported as such even when the config is invalid too.
	cfg, err := loadPluginConfig(env)
	if err != nil {
		return writeError(env, newError(err.Error(), mode, ""))
	}
	src, err := newSource(mode, cfg)
	if err != nil {
		return writeError(env, newError(err.Error(), mode, ""))
	}

	a := collect(ctx, src, logf)
	if a.err != nil {
		return writeError(env, newError(a.err.Error(), src.label(), a.raw))
	}
	envelope := testPluginEnvelope{
		SchemaVersion: testSchemaVersion,
		Response:      newResponse(src.label(), a),
	}
	if err := writeJSON(env.Stdout, envelope); err != nil {
		logf("writing response to stdout: %v", err)
		return exitError
	}
	return exitOK
}

// decodeRequest reads exactly one request envelope from r:
//
//	{"schema_version": "v1", "request": {"test_id": "...", "params": {...}}}
//
// It returns the request the envelope holds. An error is never retried. Its
// text starts with decodeErrorPrefix, except for an unsupported
// schema_version.
//
// At most maxRequestBytes+1 bytes are read from r. A longer request is an
// error, `request is larger than 1048576 bytes`, and is not parsed.
//
// Malformed JSON is an error, as is anything but whitespace after the object;
// the text after the prefix is the JSON decoder's. Unknown fields are ignored,
// in the envelope and in request.
//
// A value of the wrong JSON type is an error that names the field and shows
// the value as compact JSON. The envelope is checked in this order, and the
// error reports the first failure:
//
//   - The envelope must be an object: `envelope must be a JSON object, got
//     []`. A null envelope is not an object.
//   - schema_version must be a string: `schema_version must be a string,
//     got 1`. Omitted or null decodes as "".
//   - schema_version must be testSchemaVersion: `unsupported
//     schema_version "v2", want "v1"`. This is checked before request is
//     looked at, so an envelope of another version reports the version
//     whatever its request holds.
//   - request is required and must be an object. Omitted or null is `request
//     is required and must be an object`; any other JSON type is `request
//     must be an object, got []`.
//   - request.test_id must be a string: `request.test_id must be a string,
//     got 123`. Omitted or null decodes as "".
//   - request.params is required and must be an object, which may be empty.
//     Omitted or null is `request.params is required and must be an object`;
//     any other JSON type is `request.params must be an object, got []`.
//   - Every value in request.params must be a string, whether or not the
//     plugin reads its key: `request.params["source"] must be a string, got
//     1`. null is not a string. When several values are invalid, the error
//     names the first key in sorted order.
func decodeRequest(r io.Reader) (*testPluginRequest, error) {
	rawReq, err := decodeRequestEnvelope(r)
	if err != nil {
		return nil, err
	}

	var wire struct {
		TestID json.RawMessage `json:"test_id"`
		Params json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(rawReq, &wire); err != nil {
		return nil, decodeErrorf("request must be an object, got %s", describe(rawReq))
	}

	var req testPluginRequest
	var ok bool
	if req.TestID, ok = optionalString(wire.TestID); !ok {
		return nil, decodeErrorf("request.test_id must be a string, got %s", describe(wire.TestID))
	}
	req.Params, req.source, err = decodeRequestParams(wire.Params)
	if err != nil {
		return nil, err
	}
	return &req, nil
}

// decodeErrorf formats a decoding error with decodeErrorPrefix.
func decodeErrorf(format string, args ...any) error {
	return errors.New(decodeErrorPrefix + fmt.Sprintf(format, args...))
}

// decodeRequestEnvelope reads and validates the outer request envelope and
// returns its raw "request" object.
func decodeRequestEnvelope(r io.Reader) (json.RawMessage, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxRequestBytes+1))
	if err != nil {
		return nil, decodeErrorf("reading stdin: %v", err)
	}
	if len(data) > maxRequestBytes {
		return nil, decodeErrorf("request is larger than %d bytes", maxRequestBytes)
	}
	// Every field is kept raw, so that a value of the wrong type is reported
	// in the plugin's own words rather than the JSON decoder's.
	var envelope testRequestEnvelope
	if err := json.Unmarshal(data, &envelope); err != nil {
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) {
			// The document is valid JSON, but not an object.
			return nil, decodeErrorf("envelope must be a JSON object, got %s", describe(data))
		}
		return nil, decodeErrorf("%v", err)
	}
	if isAbsent(data) {
		// json.Unmarshal accepts null for a struct and leaves it empty.
		return nil, decodeErrorf("envelope must be a JSON object, got null")
	}

	version, ok := optionalString(envelope.SchemaVersion)
	if !ok {
		return nil, decodeErrorf("schema_version must be a string, got %s", describe(envelope.SchemaVersion))
	}
	if version != testSchemaVersion {
		return nil, fmt.Errorf("unsupported schema_version %q, want %q", version, testSchemaVersion)
	}
	if isAbsent(envelope.Request) {
		return nil, decodeErrorf("request is required and must be an object")
	}
	return envelope.Request, nil
}

// decodeRequestParams decodes request.params, verifying every value is a JSON
// string, and returns the map along with params["source"] if set.
func decodeRequestParams(rawParams json.RawMessage) (map[string]json.RawMessage, string, error) {
	if isAbsent(rawParams) {
		return nil, "", decodeErrorf("request.params is required and must be an object")
	}
	var params map[string]json.RawMessage
	if err := json.Unmarshal(rawParams, &params); err != nil {
		return nil, "", decodeErrorf("request.params must be an object, got %s", describe(rawParams))
	}
	keys := make([]string, 0, len(params))
	for key := range params {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var source string
	for _, key := range keys {
		raw := params[key]
		value, ok := asString(raw)
		if !ok {
			return nil, "", decodeErrorf("request.params[%q] must be a string, got %s", key, describe(raw))
		}
		if key == paramSource {
			source = value
		}
	}
	return params, source, nil
}

// isAbsent reports whether raw is the value of a field that the request
// omits or sets to null.
func isAbsent(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || string(trimmed) == "null"
}

// optionalString returns the value of raw, a JSON string, or "" when the
// field is absent. ok is false for any other JSON type.
func optionalString(raw json.RawMessage) (value string, ok bool) {
	if isAbsent(raw) {
		return "", true
	}
	return asString(raw)
}

// validateRequest checks the request fields the check subcommand understands
// and returns the ingestion mode, sourceMDS or sourceFile. A failure is never
// retried. decodeRequest has already checked the envelope's schema_version.
//
//   - test_id must be testID. Otherwise the reason is
//     `unsupported test_id "foo", want "emergent-maintenance-check"`.
//   - params["source"] must be sourceMDS or sourceFile, or omitted or empty,
//     which means sourceMDS. Every other value is rejected, including
//     "gke-k8s-api", which is not currently supported. The reason is
//     `unsupported params["source"] "gke-k8s-api", want "mds" or "file"`.
//   - Any other params key is ignored, and its name is logged.
func validateRequest(req *testPluginRequest, logf logFunc) (string, error) {
	if req.TestID != testID {
		return "", fmt.Errorf("unsupported test_id %q, want %q", req.TestID, testID)
	}
	mode := req.source
	switch mode {
	case "":
		mode = sourceMDS
	case sourceMDS, sourceFile:
	default:
		return "", fmt.Errorf("unsupported params[%q] %q, want %q or %q", paramSource, req.source, sourceMDS, sourceFile)
	}

	var ignored []string
	for key := range req.Params {
		if key != paramSource {
			ignored = append(ignored, key)
		}
	}
	sort.Strings(ignored)
	for _, key := range ignored {
		logf("ignoring unsupported params key %s", key)
	}
	return mode, nil
}
