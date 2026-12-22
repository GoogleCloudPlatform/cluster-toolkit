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

package gcereportfaulty

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
)

// This file holds the request side of the recovery plugin wire contract: the
// envelope read from stdin and its validation. The types are private copies of
// the fields the plugin reads, so the plugin depends on no engine package and
// ignores every field it does not name. Object keys are matched
// case-sensitively rather than with encoding/json's case-insensitive struct
// matching, so wrong-case keys neither satisfy required fields nor collide
// with known fields.
//
// Typing rule: a field that feeds the command or a validation rule must have
// its JSON type (a wrong type is a "decoding request: " error); null counts
// as omitted. The fields that are only logged (journey_id, attempt, verdict
// ids) and parameters are kept raw, so their type can never fail a request.

// actionReportFaultyHost is the only context.action the plugin formats.
const actionReportFaultyHost = "report-faulty-host"

// targetKindNode is the context.targets[].kind of the node.
const targetKindNode = "NODE"

var (
	// nameRE is the RFC 1035 syntax of a GCE instance name and of a bare zone
	// name.
	nameRE = regexp.MustCompile(`^[a-z]([-a-z0-9]{0,61}[a-z0-9])?$`)
	// zonePathRE is the qualified zone path the GCE Metadata Server reports.
	zonePathRE = regexp.MustCompile(`^projects/[a-z0-9-]+/zones/[a-z]([-a-z0-9]{0,61}[a-z0-9])?$`)
)

// request is the RecoveryPluginRequest.
type request struct {
	Context requestContext
	// Journey is nil when the request omits it or sets it to null.
	Journey *journey
	// Parameters are ignored; they are decoded only to name the ignored keys.
	Parameters json.RawMessage
}

// requestContext is the runtime input every action gets.
type requestContext struct {
	Action  string
	Node    nodeIdentity
	Targets []target
}

// nodeIdentity identifies the instance to report.
type nodeIdentity struct {
	InstanceName string
	Zone         string
}

// target is one entity the action applies to.
type target struct {
	Kind string
}

// journey is the JourneyContext.
type journey struct {
	// JourneyID and Attempt are only logged.
	JourneyID json.RawMessage
	Attempt   json.RawMessage
	// Failures are the failing checks of the latest detection run.
	Failures []failedCheck
	// Diagnosis is read only for the verdict categories.
	Diagnosis []diagnosedEntity
	// ActionsTaken are the recovery steps already recommended in the journey.
	ActionsTaken []actionTaken
	// JourneyLogDir is "" when the engine could not write the journey log.
	JourneyLogDir string
}

// failedCheck is one failing check on one entity.
type failedCheck struct {
	CheckID  string
	Entity   entity
	Messages []string
}

// entity is a failedCheck's entity. It keeps the JSON value as received,
// because the value is copied verbatim into the description, and records what
// validation needs to know about it.
type entity struct {
	// raw is the entity as received with insignificant whitespace removed:
	// every field in the order received, numbers spelled as received. It is
	// nil when the entity is omitted or null.
	raw []byte
	// hasNode and hasGPU report whether node and gpu are set, that is present
	// and not null.
	hasNode, hasGPU bool
	// gpuUUID is gpu.uuid, or "" when it is omitted or null.
	gpuUUID string
}

// diagnosedEntity is one entity of the diagnosis with its verdicts.
type diagnosedEntity struct {
	Verdicts []verdict
}

// verdict is one verdict with the category the spec assigns to it.
type verdict struct {
	// ID is only logged.
	ID       json.RawMessage
	Category string
}

// actionTaken is one recovery step already recorded in the journey.
type actionTaken struct {
	Action    string `json:"action"`
	Timestamp string `json:"timestamp"`
}

// jsonObject is a JSON object whose keys are looked up case-sensitively.
type jsonObject map[string]json.RawMessage

// decodeObject decodes data as a JSON object. A JSON null returns nil, nil.
func decodeObject(data []byte) (jsonObject, error) {
	var obj jsonObject
	if err := json.Unmarshal(data, &obj); err != nil {
		return nil, err
	}
	return obj, nil
}

// isJSONNull reports whether raw is the JSON literal null.
func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

// stringField decodes o[key] as a JSON string. An omitted or null field
// returns "", nil.
func (o jsonObject) stringField(key string) (string, error) {
	raw, ok := o[key]
	if !ok {
		return "", nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", fmt.Errorf("%s: %w", key, err)
	}
	return s, nil
}

// stringSliceField decodes o[key] as a JSON array of strings. An omitted or
// null field returns nil, nil.
func (o jsonObject) stringSliceField(key string) ([]string, error) {
	raw, ok := o[key]
	if !ok {
		return nil, nil
	}
	var s []string
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, fmt.Errorf("%s: %w", key, err)
	}
	return s, nil
}

// objectField decodes o[key] as a JSON object. An omitted or null field
// returns nil, nil.
func (o jsonObject) objectField(key string) (jsonObject, error) {
	raw, ok := o[key]
	if !ok {
		return nil, nil
	}
	child, err := decodeObject(raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", key, err)
	}
	return child, nil
}

// decodeSliceField decodes o[key] as a JSON array whose elements are decoded
// with decodeElem. An omitted or null field returns nil, nil.
func decodeSliceField[T any](o jsonObject, key string, decodeElem func(json.RawMessage) (T, error)) ([]T, error) {
	raw, ok := o[key]
	if !ok {
		return nil, nil
	}
	var elems []json.RawMessage
	if err := json.Unmarshal(raw, &elems); err != nil {
		return nil, fmt.Errorf("%s: %w", key, err)
	}
	if elems == nil {
		return nil, nil
	}
	out := make([]T, len(elems))
	for i, elem := range elems {
		v, err := decodeElem(elem)
		if err != nil {
			return nil, fmt.Errorf("%s[%d]: %w", key, i, err)
		}
		out[i] = v
	}
	return out, nil
}

// decodeRequest decodes the request envelope in data, which must be exactly
// one JSON object. It runs the first three validation checks: the envelope
// decodes, schema_version is supported, and request is present. A request
// body of an unsupported schema_version is never decoded.
func decodeRequest(data []byte) (*request, error) {
	envelope, err := decodeObject(data)
	if err != nil {
		return nil, fmt.Errorf("decoding request: %w", err)
	}
	if envelope == nil {
		return nil, errors.New("decoding request: the envelope is not a JSON object")
	}
	version, err := envelope.stringField("schema_version")
	if err != nil {
		return nil, fmt.Errorf("decoding request: %w", err)
	}
	if version != schemaVersion {
		return nil, fmt.Errorf("unsupported schema_version %q, want %q", version, schemaVersion)
	}
	rawReq, ok := envelope["request"]
	if !ok || isJSONNull(rawReq) {
		return nil, errors.New("missing request")
	}
	reqObj, err := decodeObject(rawReq)
	if err != nil {
		return nil, fmt.Errorf("decoding request: request: %w", err)
	}
	req, err := decodeRequestBody(reqObj)
	if err != nil {
		return nil, fmt.Errorf("decoding request: %w", err)
	}
	return req, nil
}

// decodeRequestBody decodes the RecoveryPluginRequest object o.
func decodeRequestBody(o jsonObject) (*request, error) {
	ctxObj, err := o.objectField("context")
	if err != nil {
		return nil, err
	}
	ctx, err := decodeContext(ctxObj)
	if err != nil {
		return nil, fmt.Errorf("context: %w", err)
	}
	journeyObj, err := o.objectField("journey")
	if err != nil {
		return nil, err
	}
	var j *journey
	if journeyObj != nil {
		j, err = decodeJourney(journeyObj)
		if err != nil {
			return nil, fmt.Errorf("journey: %w", err)
		}
	}
	return &request{
		Context:    ctx,
		Journey:    j,
		Parameters: o["parameters"],
	}, nil
}

// decodeContext decodes the context object o.
func decodeContext(o jsonObject) (requestContext, error) {
	if o == nil {
		return requestContext{}, nil
	}
	action, err := o.stringField("action")
	if err != nil {
		return requestContext{}, err
	}
	nodeObj, err := o.objectField("node")
	if err != nil {
		return requestContext{}, err
	}
	node, err := decodeNodeIdentity(nodeObj)
	if err != nil {
		return requestContext{}, fmt.Errorf("node: %w", err)
	}
	targets, err := decodeSliceField(o, "targets", decodeTarget)
	if err != nil {
		return requestContext{}, err
	}
	return requestContext{Action: action, Node: node, Targets: targets}, nil
}

// decodeNodeIdentity decodes the context.node object o.
func decodeNodeIdentity(o jsonObject) (nodeIdentity, error) {
	if o == nil {
		return nodeIdentity{}, nil
	}
	instanceName, err := o.stringField("instance_name")
	if err != nil {
		return nodeIdentity{}, err
	}
	zone, err := o.stringField("zone")
	if err != nil {
		return nodeIdentity{}, err
	}
	return nodeIdentity{InstanceName: instanceName, Zone: zone}, nil
}

// decodeTarget decodes one context.targets entry.
func decodeTarget(raw json.RawMessage) (target, error) {
	o, err := decodeObject(raw)
	if err != nil {
		return target{}, err
	}
	kind, err := o.stringField("kind")
	if err != nil {
		return target{}, err
	}
	return target{Kind: kind}, nil
}

// decodeJourney decodes the non-nil journey object o.
func decodeJourney(o jsonObject) (*journey, error) {
	failures, err := decodeSliceField(o, "failures", decodeFailedCheck)
	if err != nil {
		return nil, err
	}
	diagnosis, err := decodeSliceField(o, "diagnosis", decodeDiagnosedEntity)
	if err != nil {
		return nil, err
	}
	actionsTaken, err := decodeSliceField(o, "actions_taken", decodeActionTaken)
	if err != nil {
		return nil, err
	}
	logDir, err := o.stringField("journey_log_dir")
	if err != nil {
		return nil, err
	}
	return &journey{
		JourneyID:     o["journey_id"],
		Attempt:       o["attempt"],
		Failures:      failures,
		Diagnosis:     diagnosis,
		ActionsTaken:  actionsTaken,
		JourneyLogDir: logDir,
	}, nil
}

// decodeFailedCheck decodes one journey.failures entry.
func decodeFailedCheck(raw json.RawMessage) (failedCheck, error) {
	o, err := decodeObject(raw)
	if err != nil {
		return failedCheck{}, err
	}
	checkID, err := o.stringField("check_id")
	if err != nil {
		return failedCheck{}, err
	}
	var ent entity
	if entRaw, ok := o["entity"]; ok {
		ent, err = decodeEntity(entRaw)
		if err != nil {
			return failedCheck{}, err
		}
	}
	messages, err := o.stringSliceField("messages")
	if err != nil {
		return failedCheck{}, err
	}
	return failedCheck{CheckID: checkID, Entity: ent, Messages: messages}, nil
}

// decodeEntity decodes one failedCheck.entity value while keeping its JSON
// bytes verbatim (without insignificant whitespace).
func decodeEntity(data []byte) (entity, error) {
	if isJSONNull(data) {
		return entity{}, nil
	}
	o, err := decodeObject(data)
	if err != nil {
		return entity{}, fmt.Errorf("entity: %w", err)
	}
	nodeObj, err := o.objectField("node")
	if err != nil {
		return entity{}, fmt.Errorf("entity: %w", err)
	}
	gpuObj, err := o.objectField("gpu")
	if err != nil {
		return entity{}, fmt.Errorf("entity: %w", err)
	}
	var gpuUUID string
	if gpuObj != nil {
		gpuUUID, err = gpuObj.stringField("uuid")
		if err != nil {
			return entity{}, fmt.Errorf("entity: gpu: %w", err)
		}
	}
	var raw bytes.Buffer
	if err := json.Compact(&raw, data); err != nil {
		return entity{}, fmt.Errorf("entity: %w", err)
	}
	return entity{
		raw:     raw.Bytes(),
		hasNode: nodeObj != nil,
		hasGPU:  gpuObj != nil,
		gpuUUID: gpuUUID,
	}, nil
}

// decodeDiagnosedEntity decodes one journey.diagnosis entry.
func decodeDiagnosedEntity(raw json.RawMessage) (diagnosedEntity, error) {
	o, err := decodeObject(raw)
	if err != nil {
		return diagnosedEntity{}, err
	}
	verdicts, err := decodeSliceField(o, "verdicts", decodeVerdict)
	if err != nil {
		return diagnosedEntity{}, err
	}
	return diagnosedEntity{Verdicts: verdicts}, nil
}

// decodeVerdict decodes one journey.diagnosis[].verdicts entry.
func decodeVerdict(raw json.RawMessage) (verdict, error) {
	o, err := decodeObject(raw)
	if err != nil {
		return verdict{}, err
	}
	category, err := o.stringField("category")
	if err != nil {
		return verdict{}, err
	}
	return verdict{ID: o["id"], Category: category}, nil
}

// decodeActionTaken decodes one journey.actions_taken entry.
func decodeActionTaken(raw json.RawMessage) (actionTaken, error) {
	o, err := decodeObject(raw)
	if err != nil {
		return actionTaken{}, err
	}
	action, err := o.stringField("action")
	if err != nil {
		return actionTaken{}, err
	}
	timestamp, err := o.stringField("timestamp")
	if err != nil {
		return actionTaken{}, err
	}
	return actionTaken{Action: action, Timestamp: timestamp}, nil
}

// validateRequest runs the remaining request validation checks in order and
// returns the reason of the first one that fails. It does no I/O. After it
// returns nil, req.Journey is non-nil and holds at least one failure.
func validateRequest(req *request) error {
	if action := req.Context.Action; action != actionReportFaultyHost {
		return fmt.Errorf("unsupported action %q, want %q", action, actionReportFaultyHost)
	}
	if targets := req.Context.Targets; len(targets) != 1 || targets[0].Kind != targetKindNode {
		return errors.New("invalid targets: want exactly 1 NODE target")
	}
	if err := validateNodeIdentity(req.Context.Node); err != nil {
		return err
	}
	return validateJourney(req.Journey)
}

// validateNodeIdentity checks instance_name and zone.
func validateNodeIdentity(node nodeIdentity) error {
	if node.InstanceName == "" {
		return errors.New("invalid context.node: instance_name is empty")
	}
	if node.Zone == "" {
		return errors.New("invalid context.node: zone is empty")
	}
	if !nameRE.MatchString(node.InstanceName) {
		return fmt.Errorf("invalid context.node.instance_name %q", node.InstanceName)
	}
	if !nameRE.MatchString(node.Zone) && !zonePathRE.MatchString(node.Zone) {
		return fmt.Errorf("invalid context.node.zone %q", node.Zone)
	}
	return nil
}

// validateJourney checks journey presence, failures, actions_taken, and
// journey_log_dir.
func validateJourney(j *journey) error {
	if j == nil {
		return errors.New("missing journey: the action must set requireJourneyContext: true")
	}
	if err := validateFailures(j.Failures); err != nil {
		return err
	}
	if err := validateActionsTaken(j.ActionsTaken); err != nil {
		return err
	}
	if dir := j.JourneyLogDir; dir != "" && !filepath.IsAbs(dir) {
		return fmt.Errorf("journey.journey_log_dir %q is not an absolute path", dir)
	}
	return nil
}

// validateFailures checks that failures is non-empty and each entry has a
// check_id and a valid target entity.
func validateFailures(failures []failedCheck) error {
	if len(failures) == 0 {
		return errors.New("journey.failures is empty: nothing to report")
	}
	for i, f := range failures {
		if f.CheckID == "" {
			return fmt.Errorf("journey.failures[%d]: check_id is empty", i)
		}
		if f.Entity.hasNode == f.Entity.hasGPU {
			return fmt.Errorf("journey.failures[%d]: entity must set exactly one of node and gpu", i)
		}
		if f.Entity.hasGPU && f.Entity.gpuUUID == "" {
			return fmt.Errorf("journey.failures[%d]: entity.gpu.uuid is empty", i)
		}
	}
	return nil
}

// validateActionsTaken checks that every actions_taken entry has both an
// action and a timestamp.
func validateActionsTaken(actions []actionTaken) error {
	for i, a := range actions {
		if a.Action == "" {
			return fmt.Errorf("journey.actions_taken[%d]: action is empty", i)
		}
		if a.Timestamp == "" {
			return fmt.Errorf("journey.actions_taken[%d]: timestamp is empty", i)
		}
	}
	return nil
}

// logIgnored logs the journey the request belongs to and names every
// parameters key, none of which the plugin reads. req must be valid.
func logIgnored(req *request, log *logger) {
	log.logf("formatting %s for journey %s, attempt %s", actionReportFaultyHost, rawOrNone(req.Journey.JourneyID), rawOrNone(req.Journey.Attempt))

	if len(req.Parameters) == 0 || string(req.Parameters) == "null" {
		return
	}
	var parameters map[string]json.RawMessage
	if err := json.Unmarshal(req.Parameters, &parameters); err != nil {
		log.logf("ignoring parameters: not a JSON object")
		return
	}
	keys := make([]string, 0, len(parameters))
	for k := range parameters {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		log.logf("ignoring parameter %q: the plugin defines no parameters", k)
	}
}

// rawOrNone returns raw for logging, or "(none)" when it is empty.
func rawOrNone(raw json.RawMessage) string {
	if len(raw) == 0 {
		return "(none)"
	}
	return string(raw)
}
