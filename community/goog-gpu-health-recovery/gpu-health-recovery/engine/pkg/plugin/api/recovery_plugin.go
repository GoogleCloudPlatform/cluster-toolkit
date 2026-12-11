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

// Package api defines the plugin contracts of the engines. There are two
// plugin families: recovery plugins, which the Recovery engine calls to
// format a remediation command, and test plugins, which the Detection engine
// calls to collect measurements. Every type that belongs to one family carries
// its name as a prefix (RecoveryPlugin, RecoveryPluginRequest,
// RecoveryPluginResolver, ...; TestPlugin, TestPluginRequest,
// TestPluginResolver, ...), so nothing here is shared between families unless
// it is unprefixed.
//
// This file holds the recovery plugin contract: the request the Recovery
// engine hands to a plugin, the response it expects back, and the targets it
// carries.
//
// The types here are the payload of the wire protocol, not the whole
// message. In production every recovery plugin is a separate binary; the
// adapter wraps a RecoveryPluginRequest as {"schema_version": "v1",
// "request": ...} on the plugin's stdin and expects {"schema_version": "v1",
// "response": ...} or {..., "error": {"reason": ...}} on its stdout
// (RequestEnvelope and ResponseEnvelope). A plugin binary never receives a
// bare RecoveryPluginRequest. Test plugins use envelopes of the same shape
// with their own types and TestPluginSchemaVersion; see test_plugin.go.
// This package does not import engine, so it carries its own entity types
// with the same JSON shape.
package api

import "context"

// RecoveryPlugin builds the recovery command for a planned remediation action.
// Recovery plugins return a command for the customer and never execute it.
// A plugin that is missing required context or rejects its Parameters returns
// an error; the engine returns that error to the orchestrator wrapped (so
// errors.Is and errors.As still see it) with a nil result.
type RecoveryPlugin interface {
	Execute(ctx context.Context, req *RecoveryPluginRequest) (*RecoveryPluginResponse, error)
}

// RecoveryPluginRequest is what the Recovery engine hands to a plugin. It has
// the same shape for every action: Context is always set, Journey only when
// the action's spec entry has requireJourneyContext: true, Parameters verbatim from
// the spec. The engine never shapes data for a particular plugin.
type RecoveryPluginRequest struct {
	// Context is the runtime input every plugin gets.
	Context RecoveryContext `json:"context"`
	// Journey is set iff the action requests it (requireJourneyContext: true).
	Journey *JourneyContext `json:"journey,omitempty"`
	// Parameters are recoveryActionRegistry[].parameters, copied verbatim.
	// Opaque to the engine: no key is reserved or interpreted. The engine
	// always sends a non-nil map, so an action without parameters serialises
	// as {} rather than null.
	Parameters map[string]string `json:"parameters"`
}

// RecoveryPluginResponse holds the command formatted by a RecoveryPlugin for
// the customer to run.
type RecoveryPluginResponse struct {
	Command string `json:"command"`
	// Message is optional free text for the customer that accompanies Command.
	Message string `json:"message,omitempty"`
}

// RecoveryContext is the part of the request that every action gets.
type RecoveryContext struct {
	// Action is the recoveryActionRegistry id being executed.
	Action string `json:"action"`
	// Node identifies the node the engine runs on.
	Node NodeIdentity `json:"node"`
	// Targets are the entities the action applies to, as planned (currently the
	// node).
	Targets []TargetEntity `json:"targets,omitempty"`
}

// NodeIdentity identifies the node the engine runs on. InstanceName and Zone
// are required. The engine passes them as given without checking them, so
// plugins never look them up themselves.
type NodeIdentity struct {
	InstanceName string `json:"instance_name"`
	Zone         string `json:"zone"`
	// ProjectNumber is the number of the node's project. Empty when the caller
	// gives none.
	ProjectNumber string `json:"project_number,omitempty"`
	// BootID is the boot the command is recommended on.
	BootID string `json:"boot_id,omitempty"`
}

// TargetKind is the kind of entity a target refers to.
type TargetKind string

// TargetKind values.
const (
	TargetNode TargetKind = "NODE"
	TargetGPU  TargetKind = "GPU"
)

// TargetEntity identifies a node or one of its GPUs.
type TargetEntity struct {
	Kind TargetKind `json:"kind"`
	// UUID is the GPU UUID; unused for TargetNode.
	UUID string `json:"uuid,omitempty"`
}

// JourneyContext is the journey information for plugins that request it with
// requireJourneyContext: true. All fields are filled when present. New fields may be
// added without a schema_version bump; plugins ignore unknown fields.
type JourneyContext struct {
	// JourneyID is the journey_id of the history files.
	JourneyID string `json:"journey_id"`
	// Attempt is the attempt number of the latest Detection run.
	Attempt uint32 `json:"attempt"`
	// Failures is every check with result FAIL in the latest Detection run,
	// in test then check order, copied as is. Evidence only: no category, no
	// grouping, no lookup in the diagnosis or the spec. Never empty: the
	// engine fails the request before calling the plugin when the latest
	// run has no FAIL check.
	Failures []FailedCheck `json:"failures"`
	// Diagnosis is what Diagnosis concluded, in the shape of
	// DiagnosticResult.verdicts: one entry per entity, in diagnosis order
	// (node first, then GPUs), each listing the verdicts attributed to that
	// entity with the category the spec assigns, when it defines one. Not
	// grouped or sorted by the engine. A verdict's evidence is the Failures
	// entry with the same Entity and CheckID.
	Diagnosis []DiagnosedEntity `json:"diagnosis"`
	// ActionsTaken are the recovery steps already recommended in this
	// journey, in chronological order. A journey only continues through
	// --resume-after-recovery, so the customer ran every earlier step.
	ActionsTaken []ActionTaken `json:"actions_taken"`
	// JourneyLogDir is <log-dir>/journey_logs/<journey_id>/, containing
	// history_journey.json with the request's four histories serialised
	// in one file for plugins that package logs. "" if the engine could not
	// write it.
	JourneyLogDir string `json:"journey_log_dir"`
}

// FailedCheck is one FAIL check of the latest Detection run, copied as is.
type FailedCheck struct {
	// CheckID is the detection check ID (currently equal to the verdict ID).
	CheckID string `json:"check_id"`
	// Entity is the full entity the check failed on.
	Entity Entity `json:"entity"`
	// Values and Messages are copied from the detection check; omitted when
	// it has none.
	Values   map[string]any `json:"values,omitempty"`
	Messages []string       `json:"messages,omitempty"`
}

// DiagnosedEntity is one diagnosed entity and the verdicts attributed to it
// (one DiagnosisVerdict of the diagnostic history).
type DiagnosedEntity struct {
	Entity Entity `json:"entity"`
	// Verdicts for this entity, in diagnosis order; at least one.
	Verdicts []Verdict `json:"verdicts"`
}

// Verdict is one verdict with its category.
type Verdict struct {
	// ID is the verdict ID (currently equal to the check_id of the failed check
	// it was derived from).
	ID string `json:"id"`
	// Category is the category the spec assigns to this verdict
	// (verdictMappings[].category); omitted when it has none.
	Category string `json:"category,omitempty"`
}

// Entity identifies a hardware target. Exactly one of Node or GPU is set. It
// mirrors the engine's Entity JSON shape.
type Entity struct {
	Node *NodeRef `json:"node,omitempty"`
	GPU  *GPURef  `json:"gpu,omitempty"`
}

// NodeRef is a marker: the entity is the node itself. It carries no fields
// because the node's identity lives in RecoveryContext.Node (NodeIdentity),
// which every request carries.
type NodeRef struct{}

// GPURef identifies a single GPU on the host by its UUID.
type GPURef struct {
	UUID string `json:"uuid"`
}

// ActionTaken is one recovery step already recorded in the journey.
type ActionTaken struct {
	Attempt   uint32 `json:"attempt"`
	Action    string `json:"action"`
	Timestamp string `json:"timestamp"`
	BootID    string `json:"boot_id,omitempty"`
}
