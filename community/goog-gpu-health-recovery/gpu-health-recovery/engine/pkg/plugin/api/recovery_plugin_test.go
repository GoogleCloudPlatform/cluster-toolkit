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

package api

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// fullRequest is a request with every field set, as an escalation plugin
// with requireJourneyContext: true would receive it.
func fullRequest() *RecoveryPluginRequest {
	return &RecoveryPluginRequest{
		Context: RecoveryContext{
			Action:  "report-faulty-host",
			Node:    NodeIdentity{InstanceName: "a4x-node-01", Zone: "us-central1-a", ProjectNumber: "123456789", BootID: "boot-2"},
			Targets: []TargetEntity{{Kind: TargetNode}},
		},
		Journey: &JourneyContext{
			JourneyID: "550e8400-e29b-41d4-a716-446655440000",
			Attempt:   2,
			Failures: []FailedCheck{
				{
					CheckID:  "gpu_xid_79",
					Entity:   Entity{GPU: &GPURef{UUID: "GPU-3333"}},
					Values:   map[string]any{"xid": float64(79)},
					Messages: []string{"Xid 79: GPU has fallen off the bus"},
				},
				{CheckID: "node_check", Entity: Entity{Node: &NodeRef{}}},
			},
			Diagnosis: []DiagnosedEntity{
				{Entity: Entity{Node: &NodeRef{}}, Verdicts: []Verdict{{ID: "node_check"}}},
				{Entity: Entity{GPU: &GPURef{UUID: "GPU-3333"}}, Verdicts: []Verdict{{ID: "gpu_xid_79", Category: "UNRECOVERABLE_GPU_ERROR"}}},
			},
			ActionsTaken:  []ActionTaken{{Attempt: 1, Action: "reboot-os", Timestamp: "2026-10-22T01:15:12Z", BootID: "boot-1"}},
			JourneyLogDir: "/var/log/gpu-health-recovery/journey_logs/550e8400-e29b-41d4-a716-446655440000",
		},
		Parameters: map[string]string{"disruption_schedule": "IMMEDIATE"},
	}
}

func TestRequestJSONRoundTrip(t *testing.T) {
	want := fullRequest()
	b, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("Marshal() unexpected error: %v", err)
	}
	var got RecoveryPluginRequest
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatalf("Unmarshal() unexpected error: %v", err)
	}
	if diff := cmp.Diff(want, &got); diff != "" {
		t.Errorf("round trip diff (-want +got):\n%s", diff)
	}
	// Wire names are the contract plugins are written against.
	for _, key := range []string{
		`"context"`, `"action"`, `"node"`, `"instance_name"`, `"zone"`, `"project_number"`, `"boot_id"`, `"targets"`, `"kind":"NODE"`,
		`"journey"`, `"journey_id"`, `"attempt"`, `"failures"`, `"check_id"`, `"entity"`, `"gpu"`, `"uuid"`,
		`"diagnosis"`, `"verdicts"`, `"id"`, `"category"`, `"values"`, `"messages"`, `"actions_taken"`, `"timestamp"`, `"journey_log_dir"`, `"parameters"`,
	} {
		if !strings.Contains(string(b), key) {
			t.Errorf("JSON lacks %s:\n%s", key, b)
		}
	}
}

func TestGPURefJSON(t *testing.T) {
	in := GPURef{UUID: "GPU-1111"}
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("Marshal() unexpected error: %v", err)
	}
	const want = `{"uuid":"GPU-1111"}`
	if string(b) != want {
		t.Errorf("Marshal() = %s, want %s", b, want)
	}
	var got GPURef
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatalf("Unmarshal() unexpected error: %v", err)
	}
	if diff := cmp.Diff(in, got); diff != "" {
		t.Errorf("round trip diff (-want +got):\n%s", diff)
	}
}

func TestTargetEntityJSON(t *testing.T) {
	tests := []struct {
		name     string
		in       TargetEntity
		wantJSON string
	}{
		{name: "node", in: TargetEntity{Kind: TargetNode}, wantJSON: `{"kind":"NODE"}`},
		{name: "gpu", in: TargetEntity{Kind: TargetGPU, UUID: "GPU-1111"}, wantJSON: `{"kind":"GPU","uuid":"GPU-1111"}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b, err := json.Marshal(tc.in)
			if err != nil {
				t.Fatalf("json.Marshal(%+v) failed: %v", tc.in, err)
			}
			if string(b) != tc.wantJSON {
				t.Errorf("json.Marshal(%+v) = %s, want %s", tc.in, b, tc.wantJSON)
			}
			if strings.Contains(string(b), "gpu_index") {
				t.Errorf("json.Marshal(%+v) unexpectedly contains gpu_index: %s", tc.in, b)
			}
			var got TargetEntity
			if err := json.Unmarshal(b, &got); err != nil {
				t.Fatalf("json.Unmarshal(%s) failed: %v", b, err)
			}
			if diff := cmp.Diff(tc.in, got); diff != "" {
				t.Errorf("TargetEntity round trip diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestRequestJSONOptionalFields(t *testing.T) {
	// An action without requireJourneyContext and without parameters: journey is
	// absent (not null) and parameters is {} (not null), so plugins can tell
	// "no parameters" from a malformed request.
	req := &RecoveryPluginRequest{
		Context:    RecoveryContext{Action: "reboot-os", Targets: []TargetEntity{{Kind: TargetNode}}},
		Parameters: map[string]string{},
	}
	b, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("Marshal() unexpected error: %v", err)
	}
	s := string(b)
	if strings.Contains(s, `"journey"`) {
		t.Errorf("nil Journey must be omitted, got %s", s)
	}
	if !strings.Contains(s, `"parameters":{}`) {
		t.Errorf("empty Parameters must serialise as {}, got %s", s)
	}
	// A nil Parameters map is the engine's bug, and visible as null.
	b, _ = json.Marshal(&RecoveryPluginRequest{})
	if !strings.Contains(string(b), `"parameters":null`) {
		t.Errorf("nil Parameters should be visible as null, got %s", b)
	}
	// Journey slices are never null when Journey is present.
	b, _ = json.Marshal(&JourneyContext{Failures: []FailedCheck{}, Diagnosis: []DiagnosedEntity{}, ActionsTaken: []ActionTaken{}})
	for _, want := range []string{`"failures":[]`, `"diagnosis":[]`, `"actions_taken":[]`, `"journey_log_dir":""`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("JourneyContext JSON lacks %s: %s", want, b)
		}
	}
}

func TestRequestJSONIgnoresUnknownFields(t *testing.T) {
	// Plugins and the engine may be at different versions; adding fields does
	// not bump schema_version, so unknown fields decode without error.
	in := `{"context":{"action":"a","node":{},"future":1},"journey":{"journey_id":"j","attempt":1,"failures":[],"actions_taken":[],"journey_log_dir":"","extra":true},"parameters":{},"new_top_level":"x"}`
	var got RecoveryPluginRequest
	if err := json.Unmarshal([]byte(in), &got); err != nil {
		t.Fatalf("Unmarshal() unexpected error: %v", err)
	}
	if got.Context.Action != "a" || got.Journey == nil || got.Journey.JourneyID != "j" {
		t.Errorf("Unmarshal() = %+v, want action a and journey j", got)
	}
}

func TestResponseJSON(t *testing.T) {
	b, err := json.Marshal(&RecoveryPluginResponse{Command: "sudo systemctl reboot"})
	if err != nil {
		t.Fatalf("Marshal() unexpected error: %v", err)
	}
	if want := `{"command":"sudo systemctl reboot"}`; string(b) != want {
		t.Errorf("Marshal() = %s, want %s", b, want)
	}
}

func TestResponseJSONWithMessage(t *testing.T) {
	b, err := json.Marshal(&RecoveryPluginResponse{Command: "sudo systemctl reboot", Message: "The node reboots."})
	if err != nil {
		t.Fatalf("Marshal() unexpected error: %v", err)
	}
	if want := `{"command":"sudo systemctl reboot","message":"The node reboots."}`; string(b) != want {
		t.Errorf("Marshal() = %s, want %s", b, want)
	}
}
