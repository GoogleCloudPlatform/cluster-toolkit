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
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

// This file holds the execute subcommand, the Customer-Triggered Maintenance
// (CTM) recovery plugin, and the recovery plugin wire contract: the JSON
// envelopes exchanged with the caller over stdin and stdout. The types are
// private copies, so the plugin depends on no engine package.
//
// The subcommand does no I/O other than reading stdin and writing stdout and
// stderr: it reads no file, including the plugin config, and opens no
// connection. Nothing is retried.

// recoverySchemaVersion is the schema_version of the recovery plugin
// envelopes. It is the only one the plugin accepts.
const recoverySchemaVersion = "v1"

// Values the execute subcommand requires in the request.
const (
	// recoveryAction is the only request.context.action the execute
	// subcommand accepts.
	recoveryAction = "approve-emergent-maintenance"
	// targetKindNode is the kind of the one target the request must name.
	targetKindNode = "NODE"
)

// maxExecuteRequestBytes is the largest request the execute subcommand reads
// from stdin, in bytes. The caller writes a small request and closes stdin, so
// the limit only keeps a caller that passes an oversized or endless stream
// from exhausting memory.
const maxExecuteRequestBytes = 16 << 20

// maxReasonBytes is the largest recoveryPluginError.Reason, in bytes. With the
// bounds the identity patterns put on the command, it keeps every envelope
// within one pipe buffer, so that a signal cannot leave the single write of
// the envelope partial.
const maxReasonBytes = 4096

// identifierPattern is the RFC 1035 label syntax of GCE resource names.
const identifierPattern = `[a-z]([-a-z0-9]{0,61}[a-z0-9])?`

var (
	// instanceNameRE matches a valid request.context.node.instance_name.
	instanceNameRE = regexp.MustCompile(`^` + identifierPattern + `$`)
	// zoneRE matches a valid request.context.node.zone: a bare zone name, or
	// the qualified path the metadata server reports,
	// projects/<project>/zones/<zone>. The project is a project number or a
	// plain project ID. Its length limit rejects no real project; it bounds
	// the length of the command.
	zoneRE = regexp.MustCompile(`^(projects/[a-z0-9-]{1,63}/zones/)?` + identifierPattern + `$`)
)

// recoveryEnvelope is the JSON object written to stdout. Exactly one of
// Response and Error is set.
type recoveryEnvelope struct {
	// SchemaVersion is recoverySchemaVersion.
	SchemaVersion string `json:"schema_version"`
	// Response is set when the plugin built the command; the exit code is
	// exitOK.
	Response *recoveryPluginResponse `json:"response,omitempty"`
	// Error is set when the plugin could not build the command; the exit
	// code is exitError.
	Error *recoveryPluginError `json:"error,omitempty"`
}

// recoveryPluginResponse is the body of a successful envelope.
type recoveryPluginResponse struct {
	// Command is the command for the customer to run. The plugin never runs
	// it.
	Command string `json:"command"`
}

// recoveryPluginError is the body of a failed envelope.
type recoveryPluginError struct {
	// Reason describes the failure. It is valid UTF-8 of at most
	// maxReasonBytes bytes.
	Reason string `json:"reason"`
}

// recoveryRequest is the part of the request envelope that the execute
// subcommand reads. A string field is "" when the request omits the field or
// sets it to null.
type recoveryRequest struct {
	// hasRequest and hasContext report whether request and request.context
	// are present, that is, neither omitted nor null.
	hasRequest bool
	hasContext bool
	// action is request.context.action.
	action string
	// targetKinds holds the kind of every element of request.context.targets,
	// in order.
	targetKinds []string
	// instanceName and zone are request.context.node.instance_name and
	// request.context.node.zone, exactly as the request spells them.
	instanceName string
	zone         string
	// paramKeys holds, sorted, every key of request.parameters. The plugin
	// reads no parameter; the keys are only logged.
	paramKeys []string
}

// runExecute implements the execute subcommand and returns the process exit
// code.
//
// It reads one request envelope from env.Stdin, to EOF or until the request is
// larger than maxExecuteRequestBytes, and writes exactly one envelope to
// env.Stdout, with a single Write:
//
//   - A response envelope, returning exitOK, with the gcloud command that
//     triggers the pending maintenance on the instance that
//     request.context.node names. The plugin only formats the command; it
//     never runs it.
//   - An error envelope, returning exitError, when the request is invalid.
//
// It writes the name of every request.parameters key to env.Stderr.
func runExecute(env Env) int {
	logf := func(format string, args ...any) {
		_, _ = fmt.Fprintf(env.Stderr, pluginName+": "+format+"\n", args...)
	}
	command, err := execute(env.Stdin, logf)
	if err != nil {
		return writeRecoveryError(env, err.Error())
	}
	envelope := recoveryEnvelope{
		SchemaVersion: recoverySchemaVersion,
		Response:      &recoveryPluginResponse{Command: command},
	}
	if err := writeEnvelope(env.Stdout, envelope); err != nil {
		logf("writing response to stdout: %v", err)
		return exitError
	}
	return exitOK
}

// writeRecoveryError writes an error envelope with reason to env.Stdout and
// returns exitError.
func writeRecoveryError(env Env, reason string) int {
	envelope := recoveryEnvelope{
		SchemaVersion: recoverySchemaVersion,
		Error:         &recoveryPluginError{Reason: capReason(reason)},
	}
	if err := writeEnvelope(env.Stdout, envelope); err != nil {
		_, _ = fmt.Fprintf(env.Stderr, "%s: writing error to stdout: %v\n", pluginName, err)
	}
	return exitError
}

// execute reads the request envelope from stdin and returns the command for
// the instance the request names. The text of an error is the reason of the
// error envelope, before capReason.
//
// At most maxExecuteRequestBytes+1 bytes are read from stdin. A longer request
// is an error.
func execute(stdin io.Reader, logf logFunc) (string, error) {
	data, err := io.ReadAll(io.LimitReader(stdin, maxExecuteRequestBytes+1))
	if err != nil {
		return "", fmt.Errorf("%sreading stdin: %v", decodeErrorPrefix, err)
	}
	if len(data) > maxExecuteRequestBytes {
		return "", fmt.Errorf("%srequest is larger than %d bytes", decodeErrorPrefix, maxExecuteRequestBytes)
	}
	req, err := decodeRecoveryRequest(data)
	if err != nil {
		return "", err
	}
	for _, key := range req.paramKeys {
		logf("ignoring parameters key %s", key)
	}
	if err := req.validate(); err != nil {
		return "", err
	}
	return formatCommand(req.instanceName, req.zone), nil
}

// formatCommand returns the gcloud command that triggers the pending
// maintenance on the instance. name and zone must be valid for instanceNameRE
// and zoneRE, which is what keeps whitespace, shell metacharacters, and extra
// flags out of the command. They are copied unchanged: a qualified zone is not
// shortened, because gcloud accepts it for --zone.
func formatCommand(name, zone string) string {
	return fmt.Sprintf("gcloud compute instances perform-maintenance %s --zone=%s", name, zone)
}

// decodeRecoveryRequest decodes data, the content of stdin, which must hold
// exactly one request envelope:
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
//   - schema_version must be a string, and must be recoverySchemaVersion:
//     `unsupported schema_version "v2", want "v1"`. This is checked before
//     request is looked at, so an envelope of another version reports the
//     version whatever its request holds.
//   - Every field of request that the plugin reads must have the right JSON
//     type: `request.context.action must be a string, got 5`. The fields are
//     request, request.context and its action, node, node.instance_name,
//     node.zone, targets, targets[i] and targets[i].kind, and
//     request.parameters.
//
// Field names match case-sensitively. Fields the plugin does not read are
// ignored whatever their JSON type: unknown fields, request.journey, the
// values of request.parameters, and every other field of node and of a target.
// A field set to null is treated as omitted. An omitted object has no fields,
// and an omitted string is "".
func decodeRecoveryRequest(data []byte) (*recoveryRequest, error) {
	fail := func(format string, args ...any) (*recoveryRequest, error) {
		return nil, errors.New(decodeErrorPrefix + fmt.Sprintf(format, args...))
	}

	// The JSON decoder would replace invalid UTF-8 inside a string rather
	// than reject it.
	if !utf8.Valid(data) {
		return fail("stdin is not valid UTF-8")
	}
	// Objects are decoded into maps rather than structs, whose fields
	// encoding/json would match ignoring case.
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(data, &envelope); err != nil {
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) {
			// The document is valid JSON, but not an object.
			return fail("envelope must be a JSON object, got %s", describe(data))
		}
		return fail("%v", err)
	}
	if envelope == nil {
		// json.Unmarshal accepts null for a map and leaves the map nil.
		return fail("envelope must be a JSON object, got null")
	}

	rawVersion := envelope["schema_version"]
	version, ok := optionalString(rawVersion)
	if !ok {
		return fail("schema_version must be a string, got %s", describe(rawVersion))
	}
	if version != recoverySchemaVersion {
		return nil, fmt.Errorf("unsupported schema_version %q, want %q", version, recoverySchemaVersion)
	}

	var d fieldDecoder
	req := &recoveryRequest{hasRequest: !isAbsent(envelope["request"])}
	request := d.object(envelope["request"], "request")
	req.hasContext = !isAbsent(request["context"])
	reqContext := d.object(request["context"], "request.context")
	req.action = d.str(reqContext["action"], "request.context.action")

	node := d.object(reqContext["node"], "request.context.node")
	req.instanceName = d.str(node["instance_name"], "request.context.node.instance_name")
	req.zone = d.str(node["zone"], "request.context.node.zone")

	for i, raw := range d.array(reqContext["targets"], "request.context.targets") {
		path := fmt.Sprintf("request.context.targets[%d]", i)
		target := d.object(raw, path)
		req.targetKinds = append(req.targetKinds, d.str(target["kind"], path+".kind"))
	}

	for key := range d.object(request["parameters"], "request.parameters") {
		req.paramKeys = append(req.paramKeys, key)
	}
	sort.Strings(req.paramKeys)

	if d.err != nil {
		return nil, d.err
	}
	return req, nil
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
		d.err = fmt.Errorf("%s%s must be %s, got %s", decodeErrorPrefix, path, want, describe(raw))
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

// validate checks the decoded request. The fields are checked in this order,
// and the error reports the first failure:
//
//   - request, and then request.context, must be present:
//     `invalid request: request is missing` or
//     `invalid request: context is missing`.
//   - action must be recoveryAction:
//     `unsupported action "reboot-os", want "approve-emergent-maintenance"`.
//   - targets must hold exactly one target, of kind targetKindNode:
//     `invalid targets: want exactly 1 NODE target`.
//   - node must set instance_name and zone: `invalid context.node:
//     instance_name is empty`, or the same for zone. Empty means exactly "",
//     so a whitespace-only value is not empty; it fails the next check.
//   - instance_name must match instanceNameRE and zone must match zoneRE. The
//     reason quotes the value as the request spells it:
//     `invalid context.node.instance_name "BAD_NAME"` or
//     `invalid context.node.zone "projects/invalid"`.
func (r *recoveryRequest) validate() error {
	switch {
	case !r.hasRequest:
		return errors.New("invalid request: request is missing")
	case !r.hasContext:
		return errors.New("invalid request: context is missing")
	case r.action != recoveryAction:
		return fmt.Errorf("unsupported action %q, want %q", r.action, recoveryAction)
	case len(r.targetKinds) != 1 || r.targetKinds[0] != targetKindNode:
		return fmt.Errorf("invalid targets: want exactly 1 %s target", targetKindNode)
	case r.instanceName == "":
		return errors.New("invalid context.node: instance_name is empty")
	case r.zone == "":
		return errors.New("invalid context.node: zone is empty")
	case !instanceNameRE.MatchString(r.instanceName):
		return fmt.Errorf("invalid context.node.instance_name %q", r.instanceName)
	case !zoneRE.MatchString(r.zone):
		return fmt.Errorf("invalid context.node.zone %q", r.zone)
	}
	return nil
}

// capReason returns reason as valid UTF-8 of at most maxReasonBytes bytes.
// Bytes that are not valid UTF-8 are replaced by U+FFFD. A longer reason is
// then cut to its first maxReasonBytes bytes, and back to the start of the
// character the cut would split.
func capReason(reason string) string {
	// Replace first: the JSON encoder would replace the bytes anyway, and a
	// replacement is longer than the byte it replaces.
	reason = strings.ToValidUTF8(reason, "\uFFFD")
	if len(reason) <= maxReasonBytes {
		return reason
	}
	cut := maxReasonBytes
	for cut > 0 && !utf8.RuneStart(reason[cut]) {
		cut--
	}
	return reason[:cut]
}

// writeEnvelope writes e to w as one compact JSON document followed by a
// newline, with a single Write.
func writeEnvelope(w io.Writer, e recoveryEnvelope) error {
	var buf bytes.Buffer
	if err := writeJSON(&buf, e); err != nil {
		return err
	}
	_, err := w.Write(buf.Bytes())
	return err
}
