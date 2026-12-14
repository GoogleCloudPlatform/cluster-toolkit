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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// Normalized maintenance_status values.
const (
	// statusPending means maintenance is scheduled and has not started.
	statusPending = "PENDING"
	// statusOngoing means maintenance is in progress.
	statusOngoing = "ONGOING"
	// statusNone means no maintenance notification is present.
	statusNone = "NONE"
)

// Normalized maintenance_type values. The type is "" when the status is
// statusNone.
const (
	// typeScheduled is routine planned infrastructure maintenance.
	typeScheduled = "SCHEDULED"
	// typeUnscheduled is emergent host maintenance, such as a hardware or GPU
	// repair, outside the regular maintenance cadence.
	typeUnscheduled = "UNSCHEDULED"
)

// parseErrorPrefix starts the reason of every unparsable payload.
const parseErrorPrefix = "parsing upcoming-maintenance payload: "

// noNotificationsMarker is the text, matched ignoring case, that marks an
// "error" field as the metadata server's "no notifications" answer.
const noNotificationsMarker = "no notifications"

// A payloadField is one field of the upcoming-maintenance JSON object.
type payloadField struct {
	// snake is the snake_case key. Parse errors name the field by it.
	snake string
	// camel is the camelCase key, accepted as an alternative.
	camel string
}

// Fields of the upcoming-maintenance JSON object that the parser reads.
var (
	fieldStatus        = payloadField{snake: "maintenance_status", camel: "maintenanceStatus"}
	fieldType          = payloadField{snake: "type", camel: "maintenanceType"}
	fieldCanReschedule = payloadField{snake: "can_reschedule", camel: "canReschedule"}
)

// fieldError is the key of the metadata server's error message.
const fieldError = "error"

// maintenanceState is the normalized upcoming-maintenance state of the
// instance. Its fields become measurement.Values in the check response.
type maintenanceState struct {
	// status is statusPending, statusOngoing or statusNone.
	status string
	// maintenanceType is typeScheduled or typeUnscheduled, or "" when status
	// is statusNone.
	maintenanceType string
	// canReschedule is the payload's can_reschedule, passed through whatever
	// the status, or false when status is statusNone.
	canReschedule bool
}

// noMaintenance is the state every "NONE" payload maps to.
var noMaintenance = maintenanceState{status: statusNone}

// emergentMaintenancePending reports whether emergent maintenance is pending
// and can be triggered now: status is statusPending, maintenanceType is
// typeUnscheduled, and canReschedule is true.
func (s maintenanceState) emergentMaintenancePending() bool {
	return s.status == statusPending && s.maintenanceType == typeUnscheduled && s.canReschedule
}

// parsePayload parses a non-empty upcoming-maintenance payload. Both sources
// share it, so a payload means the same wherever it comes from. An error means
// the payload is unparsable; its text starts with parseErrorPrefix.
//
// A payload maps to noMaintenance when either holds:
//
//   - Trimmed, it equals NONE or "NONE", ignoring case.
//   - It is a JSON object whose "error" field is a string containing
//     "no notifications", ignoring case, and that has no maintenance_status,
//     type or can_reschedule field.
//
// Otherwise the payload must be a JSON object:
//
//   - maintenance_status must be PENDING or ONGOING, ignoring case. It is
//     normalized to uppercase. NONE is not a valid value here.
//   - type must be SCHEDULED or UNSCHEDULED, ignoring case. It is normalized
//     to uppercase.
//   - can_reschedule must be a JSON boolean or the string "true" or "false",
//     ignoring case.
//   - Each field has a snake_case and a camelCase name: maintenance_status or
//     maintenanceStatus, type or maintenanceType, and can_reschedule or
//     canReschedule. Names match case-sensitively.
//   - Every other key is ignored.
//
// All three fields are required, and are checked in the order above. The
// error names a field by its snake_case name, whichever name the payload used:
//
//   - An absent key is `missing maintenance_status`, `missing type` or
//     `missing can_reschedule`.
//   - A key with an unusable value, including null, "" and a non-string, is
//     `unrecognized maintenance_status "UNKNOWN"`, `unrecognized type ...` or
//     `invalid can_reschedule value "maybe"`.
//
// Anything ambiguous is an error rather than resolved: a duplicate key, both
// names of one field, an "error" field next to maintenance_status, type or
// can_reschedule, or an "error" field with any value that is not a
// "no notifications" string.
func parsePayload(payload []byte) (maintenanceState, error) {
	state, _, err := parse(payload)
	return state, err
}

// resolvedPayloadFields holds the three known maintenance fields resolved from
// their snake_case or camelCase JSON keys.
type resolvedPayloadFields struct {
	status           json.RawMessage
	hasStatus        bool
	typ              json.RawMessage
	hasType          bool
	canReschedule    json.RawMessage
	hasCanReschedule bool
}

// resolvePayloadFields extracts the three known fields from obj, failing if
// any field appears under both its snake_case and camelCase names.
func resolvePayloadFields(obj jsonObject) (resolvedPayloadFields, error) {
	var f resolvedPayloadFields
	var err error
	if f.status, f.hasStatus, err = obj.field(fieldStatus); err != nil {
		return resolvedPayloadFields{}, err
	}
	if f.typ, f.hasType, err = obj.field(fieldType); err != nil {
		return resolvedPayloadFields{}, err
	}
	if f.canReschedule, f.hasCanReschedule, err = obj.field(fieldCanReschedule); err != nil {
		return resolvedPayloadFields{}, err
	}
	return f, nil
}

// validateNoNotificationsError checks that rawErr is a "no notifications"
// string and is not combined with any maintenance field.
func validateNoNotificationsError(rawErr json.RawMessage, f resolvedPayloadFields) error {
	msg, isString := asString(rawErr)
	if !isString || !strings.Contains(strings.ToLower(msg), noNotificationsMarker) {
		return fmt.Errorf("unrecognized error value %s", describe(rawErr))
	}
	for _, field := range []struct {
		name    string
		present bool
	}{
		{fieldStatus.snake, f.hasStatus},
		{fieldType.snake, f.hasType},
		{fieldCanReschedule.snake, f.hasCanReschedule},
	} {
		if field.present {
			return fmt.Errorf("ambiguous payload: %q error is set together with %s", noNotificationsMarker, field.name)
		}
	}
	return nil
}

// parseMaintenanceFields validates and decodes the three required maintenance
// fields in order.
func parseMaintenanceFields(f resolvedPayloadFields) (maintenanceState, error) {
	var state maintenanceState
	var err error
	if !f.hasStatus {
		return maintenanceState{}, fmt.Errorf("missing %s", fieldStatus.snake)
	}
	if state.status, err = parseEnum(f.status, statusPending, statusOngoing); err != nil {
		return maintenanceState{}, fmt.Errorf("unrecognized %s %s", fieldStatus.snake, describe(f.status))
	}

	if !f.hasType {
		return maintenanceState{}, fmt.Errorf("missing %s", fieldType.snake)
	}
	if state.maintenanceType, err = parseEnum(f.typ, typeScheduled, typeUnscheduled); err != nil {
		return maintenanceState{}, fmt.Errorf("unrecognized %s %s", fieldType.snake, describe(f.typ))
	}

	if !f.hasCanReschedule {
		return maintenanceState{}, fmt.Errorf("missing %s", fieldCanReschedule.snake)
	}
	if state.canReschedule, err = parseBool(f.canReschedule); err != nil {
		return maintenanceState{}, fmt.Errorf("invalid %s value %s", fieldCanReschedule.snake, describe(f.canReschedule))
	}
	return state, nil
}

// parse implements parsePayload. noNotifications reports whether the payload
// mapped to noMaintenance through a "no notifications" error field, which is
// the only payload the metadata server may send with HTTP 503.
func parse(payload []byte) (state maintenanceState, noNotifications bool, err error) {
	fail := func(format string, args ...any) (maintenanceState, bool, error) {
		return maintenanceState{}, false, errors.New(parseErrorPrefix + fmt.Sprintf(format, args...))
	}

	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 {
		return fail("empty payload")
	}
	if s := string(trimmed); strings.EqualFold(s, statusNone) || strings.EqualFold(s, `"`+statusNone+`"`) {
		return noMaintenance, false, nil
	}

	obj, err := decodeObject(trimmed)
	if err != nil {
		return fail("%v", err)
	}

	// Resolve the two names of each field before reading any value, so that
	// an ambiguous payload is rejected whatever its values are.
	fields, err := resolvePayloadFields(obj)
	if err != nil {
		return fail("%v", err)
	}

	if rawErr, ok := obj[fieldError]; ok {
		if err := validateNoNotificationsError(rawErr, fields); err != nil {
			return fail("%v", err)
		}
		return noMaintenance, true, nil
	}

	state, err = parseMaintenanceFields(fields)
	if err != nil {
		return fail("%v", err)
	}
	return state, false, nil
}

// errUnusable means a field's value is not one the parser accepts.
var errUnusable = errors.New("unusable value")

// parseEnum returns the member of allowed that raw, a JSON string, equals
// ignoring case.
func parseEnum(raw json.RawMessage, allowed ...string) (string, error) {
	s, ok := asString(raw)
	if !ok {
		return "", errUnusable
	}
	for _, a := range allowed {
		if strings.EqualFold(s, a) {
			return a, nil
		}
	}
	return "", errUnusable
}

// parseBool returns the value of raw, which must be a JSON boolean or the
// string "true" or "false", ignoring case.
func parseBool(raw json.RawMessage) (bool, error) {
	switch string(bytes.TrimSpace(raw)) {
	case "true":
		return true, nil
	case "false":
		return false, nil
	}
	s, ok := asString(raw)
	switch {
	case ok && strings.EqualFold(s, "true"):
		return true, nil
	case ok && strings.EqualFold(s, "false"):
		return false, nil
	}
	return false, errUnusable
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

// jsonObject holds the top-level keys of a JSON object with their raw values.
type jsonObject map[string]json.RawMessage

// field returns the raw value of f, under whichever of its two names the
// object uses. Using both names is an error.
func (o jsonObject) field(f payloadField) (raw json.RawMessage, ok bool, err error) {
	snake, hasSnake := o[f.snake]
	camel, hasCamel := o[f.camel]
	switch {
	case hasSnake && hasCamel:
		return nil, false, fmt.Errorf("ambiguous %s: both %q and %q are set", f.snake, f.snake, f.camel)
	case hasSnake:
		return snake, true, nil
	case hasCamel:
		return camel, true, nil
	}
	return nil, false, nil
}

// decodeObject decodes data, which must hold exactly one JSON object, into its
// top-level keys. A duplicate top-level key is an error, as is any other JSON
// type and anything but whitespace after the object.
func decodeObject(data []byte) (jsonObject, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	tok, err := dec.Token()
	if err != nil {
		return nil, jsonError(err)
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, errors.New("not a JSON object")
	}
	obj := jsonObject{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, jsonError(err)
		}
		key, ok := tok.(string)
		if !ok {
			// Unreachable: the decoder only yields string keys in an object.
			return nil, fmt.Errorf("unexpected object key %v", tok)
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, jsonError(err)
		}
		if _, dup := obj[key]; dup {
			return nil, fmt.Errorf("duplicate key %q", key)
		}
		obj[key] = value
	}
	if _, err := dec.Token(); err != nil { // the closing '}'
		return nil, jsonError(err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("unexpected data after the JSON object")
	}
	return obj, nil
}

// jsonError reports a truncated document the way json.Unmarshal does.
func jsonError(err error) error {
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		return errors.New("unexpected end of JSON input")
	}
	return err
}
