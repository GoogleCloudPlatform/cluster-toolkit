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

package fake

import (
	"context"
	"errors"
	"testing"

	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/plugin/api"

	"github.com/google/go-cmp/cmp"
)

func fullRequest() *api.RecoveryPluginRequest {
	return &api.RecoveryPluginRequest{
		Context: api.RecoveryContext{
			Action:  "report-faulty-host",
			Node:    api.NodeIdentity{InstanceName: "a4x-node-01", Zone: "us-central1-a", BootID: "boot-2"},
			Targets: []api.TargetEntity{{Kind: api.TargetNode}},
		},
		Journey: &api.JourneyContext{
			JourneyID: "550e8400-e29b-41d4-a716-446655440000",
			Attempt:   2,
			Failures: []api.FailedCheck{
				{
					CheckID:  "gpu_xid_79",
					Entity:   api.Entity{GPU: &api.GPURef{UUID: "GPU-3333"}},
					Values:   map[string]any{"xid": float64(79)},
					Messages: []string{"Xid 79: GPU has fallen off the bus"},
				},
				{CheckID: "node_check", Entity: api.Entity{Node: &api.NodeRef{}}},
			},
			Diagnosis: []api.DiagnosedEntity{
				{Entity: api.Entity{Node: &api.NodeRef{}}, Verdicts: []api.Verdict{{ID: "node_check"}}},
				{Entity: api.Entity{GPU: &api.GPURef{UUID: "GPU-3333"}}, Verdicts: []api.Verdict{{ID: "gpu_xid_79", Category: "UNRECOVERABLE_GPU_ERROR"}}},
			},
			ActionsTaken:  []api.ActionTaken{{Attempt: 1, Action: "reboot-os", Timestamp: "2026-10-22T01:15:12Z", BootID: "boot-1"}},
			JourneyLogDir: "/var/log/gpu-health-recovery/journey_logs/550e8400-e29b-41d4-a716-446655440000",
		},
		Parameters: map[string]string{"disruption_schedule": "IMMEDIATE"},
	}
}

func TestFakeReturnsCommandAndRecordsRequest(t *testing.T) {
	f := NewFakeRecoveryPlugin("sudo systemctl reboot")
	req := fullRequest()
	got, err := f.Execute(context.Background(), req)
	if err != nil || got == nil || got.Command != "sudo systemctl reboot" {
		t.Fatalf("Execute() = (%+v, %v), want command", got, err)
	}
	if f.Calls() != 1 {
		t.Errorf("Calls() = %d, want 1", f.Calls())
	}
	if diff := cmp.Diff(req, f.Requests()[0]); diff != "" {
		t.Errorf("recorded request diff (-want +got):\n%s", diff)
	}
}

func TestFakeReturnsConfiguredError(t *testing.T) {
	fakeErr := errors.New("bad params")
	f := &FakeRecoveryPlugin{Err: fakeErr}
	got, err := f.Execute(context.Background(), fullRequest())
	if got != nil || !errors.Is(err, fakeErr) {
		t.Errorf("Execute() = (%+v, %v), want (nil, fakeErr)", got, err)
	}
	if f.Calls() != 1 {
		t.Errorf("Calls() = %d, want 1 (errors still count as a call)", f.Calls())
	}
}

func TestFakeHonoursCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f := NewFakeRecoveryPlugin("x")
	if _, err := f.Execute(ctx, fullRequest()); !errors.Is(err, context.Canceled) {
		t.Errorf("Execute() error = %v, want context.Canceled", err)
	}
}

func TestFakeExecuteFuncSeesLiveRequestButRecordsCopy(t *testing.T) {
	var seen *api.RecoveryPluginRequest
	f := &FakeRecoveryPlugin{ExecuteFunc: func(_ context.Context, req *api.RecoveryPluginRequest) (*api.RecoveryPluginResponse, error) {
		seen = req
		// A misbehaving plugin mutates what it was handed.
		req.Parameters["disruption_schedule"] = "mutated"
		req.Journey.Failures[0].CheckID = "mutated"
		req.Context.Targets[0].Kind = "mutated"
		return &api.RecoveryPluginResponse{Command: "from func"}, nil
	}}
	req := fullRequest()
	got, err := f.Execute(context.Background(), req)
	if err != nil || got.Command != "from func" {
		t.Fatalf("Execute() = (%+v, %v), want command from ExecuteFunc", got, err)
	}
	if seen != req {
		t.Errorf("ExecuteFunc must receive the engine's request, not a copy")
	}
	// The record was taken before the callback ran.
	if diff := cmp.Diff(fullRequest(), f.Requests()[0]); diff != "" {
		t.Errorf("recorded request was affected by the callback (-want +got):\n%s", diff)
	}
}

func TestFakeRequestsAreIndependentCopies(t *testing.T) {
	f := NewFakeRecoveryPlugin("x")
	req := fullRequest()
	if _, err := f.Execute(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	// Mutating the caller's request or a returned copy must not change the
	// record.
	req.Parameters["disruption_schedule"] = "later"
	first := f.Requests()[0]
	first.Journey.ActionsTaken[0].Action = "later"
	if diff := cmp.Diff(fullRequest(), f.Requests()[0]); diff != "" {
		t.Errorf("record changed through aliasing (-want +got):\n%s", diff)
	}
	f.Reset()
	if f.Calls() != 0 {
		t.Errorf("Calls() after Reset() = %d, want 0", f.Calls())
	}
}

func TestCloneRequestPreservesNilVsEmpty(t *testing.T) {
	if CloneRequest(nil) != nil {
		t.Error("CloneRequest(nil) != nil")
	}
	empty := &api.RecoveryPluginRequest{Parameters: map[string]string{}, Journey: &api.JourneyContext{Failures: []api.FailedCheck{}, ActionsTaken: []api.ActionTaken{}}}
	got := CloneRequest(empty)
	if got.Parameters == nil || len(got.Parameters) != 0 {
		t.Errorf("empty Parameters cloned as %v, want non-nil empty", got.Parameters)
	}
	if got.Journey.Failures == nil || got.Journey.ActionsTaken == nil {
		t.Errorf("empty Journey slices cloned as nil: %+v", got.Journey)
	}
	nilReq := &api.RecoveryPluginRequest{}
	got = CloneRequest(nilReq)
	if got.Parameters != nil || got.Journey != nil || got.Context.Targets != nil {
		t.Errorf("nil fields cloned as non-nil: %+v", got)
	}
}

func TestCloneRequestDeepClonesDiagnosis(t *testing.T) {
	orig := fullRequest()
	snap := CloneRequest(orig)
	// Mutate every pointer/slice inside Diagnosis on orig and verify snap is untouched.
	orig.Journey.Diagnosis[1].Entity.GPU.UUID = "mutated"
	orig.Journey.Diagnosis[1].Verdicts[0].ID = "mutated"
	orig.Journey.Diagnosis[0].Entity.Node = nil
	if got := snap.Journey.Diagnosis[1].Entity.GPU.UUID; got != "GPU-3333" {
		t.Errorf("Diagnosis GPU pointer aliased: got %q, want GPU-3333", got)
	}
	if got := snap.Journey.Diagnosis[1].Verdicts[0].ID; got != "gpu_xid_79" {
		t.Errorf("Diagnosis Verdicts slice aliased: got %q, want gpu_xid_79", got)
	}
	if snap.Journey.Diagnosis[0].Entity.Node == nil {
		t.Error("Diagnosis Node pointer lost")
	}
}
