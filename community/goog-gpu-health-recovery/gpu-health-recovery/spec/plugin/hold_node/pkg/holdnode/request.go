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

package holdnode

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"unicode/utf8"
)

// This file decodes and validates the request envelope. The plugin keeps its
// own copy of the part of the wire contract it reads, so it depends on no
// engine package.

// schemaVersion is the schema_version of the recovery plugin envelopes. It
// is the only one the plugin accepts.
const schemaVersion = "v1"

// maxRequestBytes is the largest request the plugin reads from stdin, in
// bytes: 16 MiB, as in gce-emergent-maintenance-plugin's execute subcommand. The caller writes a
// small request and closes stdin, so the limit only keeps a caller that passes
// an oversized or endless stream from exhausting memory.
const maxRequestBytes = 16 << 20

// Values the plugin requires in the request.
const (
	// recoveryAction is the only request.context.action the plugin accepts.
	recoveryAction = "hold-node"
	// targetKindNode is the kind of the one target the request must name: the
	// instruction is about the whole node.
	targetKindNode = "NODE"
)

// JSON keys of the request fields the plugin reads.
const (
	keySchemaVersion = "schema_version"
	keyRequest       = "request"
	keyContext       = "context"
	keyParameters    = "parameters"
	keyAction        = "action"
	keyTargets       = "targets"
	keyKind          = "kind"
)

// decodeErrorPrefix starts the reason of every error about a request that
// could not be decoded. Only the prefix is part of the contract.
const decodeErrorPrefix = "decoding request: "

// utf8BOM is the UTF-8 encoding of the byte order mark.
var utf8BOM = []byte("\xEF\xBB\xBF")

// decodeErrorf returns a decoding error: its text is decodeErrorPrefix
// followed by the formatted message.
func decodeErrorf(format string, args ...any) error {
	return errors.New(decodeErrorPrefix + fmt.Sprintf(format, args...))
}

// request is the part of the request envelope that the plugin reads. A string
// field is "" when the request omits the field or sets it to null.
type request struct {
	// hasRequest and hasContext report whether request and request.context
	// are present, that is, neither omitted nor null.
	hasRequest bool
	hasContext bool
	// action is request.context.action.
	action string
	// targetKinds holds the kind of every element of request.context.targets,
	// in order.
	targetKinds []string
	// paramKeys holds, sorted, every key of request.parameters. The plugin
	// reads no parameter; the keys are only logged.
	paramKeys []string
}

// decodeRequest decodes data, the content of stdin, which must hold exactly
// one request envelope:
//
//	{"schema_version": "v1", "request": {"context": {...}, "parameters": {...}}}
//
// The text of an error starts with decodeErrorPrefix, except for an
// unsupported schema_version.
//
// The envelope is checked in this order, and the error reports the first
// failure:
//
//   - data must be valid UTF-8 and one JSON document, with nothing but
//     whitespace before and after it. A UTF-8 byte order mark is not
//     whitespace. For malformed JSON, the text after the prefix is the JSON
//     decoder's.
//   - The envelope must be an object: `envelope must be a JSON object, got
//     []`. A null envelope is not an object.
//   - schema_version must be a string, and must be schemaVersion:
//     `unsupported schema_version "v2", want "v1"`. This is checked before
//     request is looked at, so an envelope of another version reports the
//     version whatever its request holds.
//   - Every field of request that the plugin reads must have the right JSON
//     type: `request.context.action must be a string, got 5`. The fields are
//     request, request.context and its action, targets, targets[i] and
//     targets[i].kind, and request.parameters.
//
// Field names match case-sensitively. Fields the plugin does not read are
// ignored whatever their JSON type: unknown fields, request.context.node,
// request.journey, the values of request.parameters, and every other field of
// a target. A field set to null is treated as omitted. An omitted object has
// no fields, and an omitted string is "".
func decodeRequest(data []byte) (*request, error) {
	// The JSON decoder would replace invalid UTF-8 inside a string rather
	// than reject it.
	if !utf8.Valid(data) {
		return nil, decodeErrorf("stdin is not valid UTF-8")
	}
	if bytes.HasPrefix(data, utf8BOM) {
		return nil, decodeErrorf("stdin starts with a UTF-8 byte order mark")
	}
	// Objects are decoded into maps rather than structs, whose fields
	// encoding/json would match ignoring case.
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(data, &envelope); err != nil {
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) {
			// The document is valid JSON, but not an object.
			return nil, decodeErrorf("envelope must be a JSON object, got %s", describe(data))
		}
		return nil, decodeErrorf("%v", err)
	}
	if envelope == nil {
		// json.Unmarshal accepts null for a map and leaves the map nil.
		return nil, decodeErrorf("envelope must be a JSON object, got null")
	}

	rawVersion := envelope[keySchemaVersion]
	version, ok := optionalString(rawVersion)
	if !ok {
		return nil, decodeErrorf("%s must be a string, got %s", keySchemaVersion, describe(rawVersion))
	}
	if version != schemaVersion {
		return nil, fmt.Errorf("unsupported schema_version %q, want %q", version, schemaVersion)
	}

	var d fieldDecoder
	req := &request{hasRequest: !isAbsent(envelope[keyRequest])}
	requestFields := d.object(envelope[keyRequest], "request")
	req.hasContext = !isAbsent(requestFields[keyContext])
	contextFields := d.object(requestFields[keyContext], "request.context")
	req.action = d.str(contextFields[keyAction], "request.context.action")

	for i, raw := range d.array(contextFields[keyTargets], "request.context.targets") {
		path := fmt.Sprintf("request.context.targets[%d]", i)
		target := d.object(raw, path)
		req.targetKinds = append(req.targetKinds, d.str(target[keyKind], path+".kind"))
	}

	for key := range d.object(requestFields[keyParameters], "request.parameters") {
		req.paramKeys = append(req.paramKeys, key)
	}
	sort.Strings(req.paramKeys)

	if d.err != nil {
		return nil, d.err
	}
	return req, nil
}

// validate checks the decoded request. The fields are checked in this order,
// and the error reports the first failure:
//
//   - request, and then request.context, must be present:
//     `invalid request: request is missing` or
//     `invalid request: context is missing`.
//   - action must be recoveryAction:
//     `unsupported action "report-faulty-host", want "hold-node"`.
//   - targets must hold exactly one target, of kind targetKindNode:
//     `invalid targets: want exactly 1 NODE target`.
func (r *request) validate() error {
	switch {
	case !r.hasRequest:
		return errors.New("invalid request: request is missing")
	case !r.hasContext:
		return errors.New("invalid request: context is missing")
	case r.action != recoveryAction:
		return fmt.Errorf("unsupported action %q, want %q", r.action, recoveryAction)
	case len(r.targetKinds) != 1 || r.targetKinds[0] != targetKindNode:
		return fmt.Errorf("invalid targets: want exactly 1 %s target", targetKindNode)
	}
	return nil
}

// A fieldDecoder decodes the fields of a request one at a time. It keeps the
// first field of the wrong JSON type in err, as a decoding error; every later
// call still returns a usable zero value, so the caller checks err once at the
// end.
type fieldDecoder struct {
	// err is the first failure, or nil. Its text starts with
	// decodeErrorPrefix and reads like `request.context must be an object,
	// got []`.
	err error
}

// fail records that the field at path holds raw, which is not want, such as
// "an object".
func (d *fieldDecoder) fail(path, want string, raw json.RawMessage) {
	if d.err == nil {
		d.err = decodeErrorf("%s must be %s, got %s", path, want, describe(raw))
	}
}

// object returns the fields of raw, the JSON object at path. An absent object
// has no fields.
func (d *fieldDecoder) object(raw json.RawMessage, path string) map[string]json.RawMessage {
	if isAbsent(raw) {
		return nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		d.fail(path, "an object", raw)
		return nil
	}
	return fields
}

// array returns the elements of raw, the JSON array at path. An absent array
// has no elements.
func (d *fieldDecoder) array(raw json.RawMessage, path string) []json.RawMessage {
	if isAbsent(raw) {
		return nil
	}
	var elems []json.RawMessage
	if err := json.Unmarshal(raw, &elems); err != nil {
		d.fail(path, "an array", raw)
		return nil
	}
	return elems
}

// str returns the value of raw, the JSON string at path. An absent string is
// "".
func (d *fieldDecoder) str(raw json.RawMessage, path string) string {
	value, ok := optionalString(raw)
	if !ok {
		d.fail(path, "a string", raw)
	}
	return value
}

// isAbsent reports whether raw is the value of a field that the request omits
// or sets to null.
func isAbsent(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || string(trimmed) == "null"
}

// optionalString returns the value of raw, a JSON string, or "" when the field
// is absent. ok is false for any other JSON type.
func optionalString(raw json.RawMessage) (value string, ok bool) {
	if isAbsent(raw) {
		return "", true
	}
	return asString(raw)
}

// asString returns the value of raw if it is a JSON string.
func asString(raw json.RawMessage) (string, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '"' {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

// describe formats raw for an error message: a JSON string as a quoted Go
// string, and any other value as compact JSON.
func describe(raw json.RawMessage) string {
	if s, ok := asString(raw); ok {
		return strconv.Quote(s)
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return string(raw)
	}
	return buf.String()
}
