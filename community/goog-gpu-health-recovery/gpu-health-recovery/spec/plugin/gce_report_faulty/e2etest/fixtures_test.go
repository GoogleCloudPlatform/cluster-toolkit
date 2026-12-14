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

//go:build linux

// Request fixtures shared across tests. Requests are built as Go values and
// changed in place by each test, so a test shows only what it changes.
//
// Every field name of the request is spelled in this file only, following
// spec/schema/recovery_plugin_request.v1.schema.json.

package e2etest

import (
	"encoding/json"
	"testing"
)

// obj and arr are a JSON object and a JSON array.
type (
	obj = map[string]any
	arr = []any
)

const (
	journeyID    = "550e8400-e29b-41d4-a716-446655440000"
	actionID     = "report-faulty-host"
	instanceName = "a4x-node-01"
	zoneName     = "us-central1-a"

	// Request field names that tests set directly.
	fieldAction        = "action"
	fieldNode          = "node"
	fieldInstanceName  = "instance_name"
	fieldZone          = "zone"
	fieldTargets       = "targets"
	fieldFailures      = "failures"
	fieldDiagnosis     = "diagnosis"
	fieldActionsTaken  = "actions_taken"
	fieldJourneyLogDir = "journey_log_dir"
)

// Entities, as JSON.
const (
	nodeTarget = `{"node":{}}`
	gpu3333    = `{"gpu":{"uuid":"GPU-3333"}}`
)

// canonicalRequest returns a canonical report-faulty-host request with
// logDir as journey_log_dir. canonicalChecks, canonicalBehaviors and
// canonicalActions are what it maps to.
func canonicalRequest(logDir string) obj {
	xid := failure("gpu_xid_79", nodeTarget, "Xid 79: GPU has fallen off the bus")
	xid["values"] = obj{"xid_counts": obj{"79": 1}}
	return obj{
		"context": obj{
			fieldAction:  actionID,
			fieldNode:    obj{fieldInstanceName: instanceName, fieldZone: zoneName},
			fieldTargets: arr{obj{"kind": "NODE"}},
		},
		"journey": obj{
			"journey_id": journeyID,
			"attempt":    2,
			fieldFailures: arr{
				xid,
				failure("gpu_sensor_throttle", gpu3333, "Thermal slowdown active"),
			},
			fieldDiagnosis: arr{
				diagnosed(nodeTarget, verdict("gpu_xid_79", "UNRECOVERABLE_GPU_ERROR")),
				diagnosed(gpu3333, verdict("gpu_sensor_throttle", "PERFORMANCE")),
			},
			fieldActionsTaken: arr{
				obj{"attempt": 1, "action": "reboot-os", "timestamp": "2026-10-22T01:15:12Z", "boot_id": "8f3b1a2c-1111-4000-8000-000000000001"},
			},
			fieldJourneyLogDir: logDir,
		},
		"parameters": obj{},
	}
}

var (
	canonicalBehaviors = []string{"UNRECOVERABLE_GPU_ERROR", "PERFORMANCE"}
	canonicalActions   = []Action{{Action: "reboot-os", Timestamp: "2026-10-22T01:15:12Z"}}
)

func canonicalChecks() []Check {
	return []Check{
		{Name: "gpu_xid_79", Target: nodeTarget, ErrorMessage: "Xid 79: GPU has fallen off the bus"},
		{Name: "gpu_sensor_throttle", Target: gpu3333, ErrorMessage: "Thermal slowdown active"},
	}
}

// requestWithoutLog is the canonical request with an empty journey_log_dir,
// for tests that are not about the journey log. The plugin then writes no
// file at all.
func requestWithoutLog() obj {
	return canonicalRequest("")
}

// contextOf, nodeOf and journeyOf return the parts of req.
func contextOf(req obj) obj { return req["context"].(obj) }
func nodeOf(req obj) obj    { return contextOf(req)[fieldNode].(obj) }
func journeyOf(req obj) obj { return req["journey"].(obj) }

// failure returns a journey.failures[] entry. entity is JSON; its key order
// and number literals reach the plugin as written (encoding/json only
// removes its insignificant whitespace).
func failure(checkID, entity string, messages ...string) obj {
	f := obj{"check_id": checkID, "entity": rawJSON(entity)}
	if messages != nil {
		f["messages"] = messages
	}
	return f
}

// diagnosed returns a journey.diagnosis[] entry.
func diagnosed(entity string, verdicts ...obj) obj {
	vs := arr{}
	for _, v := range verdicts {
		vs = append(vs, v)
	}
	return obj{"entity": rawJSON(entity), "verdicts": vs}
}

// verdict returns a journey.diagnosis[].verdicts[] entry. An empty category
// is sent as "".
func verdict(id, category string) obj {
	return obj{"id": id, "category": category}
}

// verdictWithoutCategory returns a verdict whose category is omitted.
func verdictWithoutCategory(id string) obj {
	return obj{"id": id}
}

// setCategories replaces journey.diagnosis with one node entry that has one
// verdict per category.
func setCategories(req obj, categories ...string) {
	var verdicts []obj
	for _, c := range categories {
		verdicts = append(verdicts, verdict("verdict_"+c, c))
	}
	journeyOf(req)[fieldDiagnosis] = arr{diagnosed(nodeTarget, verdicts...)}
}

// rawJSON returns doc as a value that is sent as written.
func rawJSON(doc string) json.RawMessage {
	return json.RawMessage(doc)
}

// mustJSON returns v as JSON.
func mustJSON(t testing.TB, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal %v: %v", v, err)
	}
	return string(data)
}

// envelope returns the request envelope for req.
func envelope(t testing.TB, req any) string {
	t.Helper()
	return envelopeFields(t, obj{"schema_version": "v1", "request": req})
}

// envelopeFields returns fields as JSON.
func envelopeFields(t testing.TB, fields obj) string {
	t.Helper()
	return mustJSON(t, fields)
}

// Action is one expected recovery_actions_taken[] entry.
type Action struct {
	Action, Timestamp string
}

// actionsOf returns the description's recovery_actions_taken, or nil if the
// key is left out.
func actionsOf(c *parsedCommand) []Action {
	if c.Description.RecoveryActionsTaken == nil {
		return nil
	}
	actions := []Action{}
	for _, a := range *c.Description.RecoveryActionsTaken {
		actions = append(actions, Action{Action: *a.Action, Timestamp: *a.Timestamp})
	}
	return actions
}
