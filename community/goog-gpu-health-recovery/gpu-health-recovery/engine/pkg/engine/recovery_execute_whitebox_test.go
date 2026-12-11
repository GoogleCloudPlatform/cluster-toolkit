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

package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/internal/plugin/fake"
	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/plugin/api"

	"github.com/google/go-cmp/cmp"
)

// White-box tests for the Execute helpers; the contract lives in
// recovery_execute_contract_test.go (package engine_test).

func TestPluginConversions(t *testing.T) {
	g := Entity{GPU: &GPURef{UUID: "GPU-1"}}
	n := Entity{Node: &NodeRef{}}
	if diff := cmp.Diff([]api.TargetEntity{{Kind: api.TargetNode}, {Kind: api.TargetGPU, UUID: "GPU-1"}}, pluginTargets([]Entity{n, g})); diff != "" {
		t.Errorf("pluginTargets diff (-want +got):\n%s", diff)
	}
	if got := pluginTargets(nil); got == nil || len(got) != 0 {
		t.Errorf("pluginTargets(nil) = %#v, want non-nil empty", got)
	}
	if diff := cmp.Diff(api.Entity{GPU: &api.GPURef{UUID: "GPU-1"}}, pluginEntity(g)); diff != "" {
		t.Errorf("pluginEntity(gpu) diff (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(api.Entity{Node: &api.NodeRef{}}, pluginEntity(n)); diff != "" {
		t.Errorf("pluginEntity(node) diff (-want +got):\n%s", diff)
	}
}

func TestJourneyIDFallsBackAcrossHistories(t *testing.T) {
	req := RecoveryExecuteRequest{RecoveryHistory: RecoveryHistory{JourneyID: "from-recovery"}}
	if got := journeyID(req); got != "from-recovery" {
		t.Errorf("journeyID() = %q, want from-recovery", got)
	}
	if got := journeyID(RecoveryExecuteRequest{}); got != "" {
		t.Errorf("journeyID(empty) = %q, want \"\"", got)
	}
}

// writeJourneyLog must not follow a symlink planted at journey_logs/ or
// <journey_id>/: the log would land outside the log dir.
func TestWriteJourneyLogRejectsSymlinkedSubdirs(t *testing.T) {
	const journeyID = "550e8400-e29b-41d4-a716-446655440000"
	tests := []struct {
		name string
		// link returns the path to replace with a symlink, given the log dir.
		link func(logDir string) string
	}{
		{name: "journey_logs_is_a_symlink", link: func(logDir string) string { return filepath.Join(logDir, journeyLogsDir) }},
		{name: "journey_id_dir_is_a_symlink", link: func(logDir string) string { return filepath.Join(logDir, journeyLogsDir, journeyID) }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			logDir, outside := t.TempDir(), t.TempDir()
			link := tc.link(logDir)
			if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, link); err != nil {
				t.Fatal(err)
			}
			journeyDir := filepath.Join(logDir, journeyLogsDir, journeyID)
			if err := writeJourneyLog(journeyDir, RecoveryExecuteRequest{}); err == nil {
				t.Errorf("writeJourneyLog(%q) = nil, want an error for the symlink at %q", journeyDir, link)
			}
			entries, err := os.ReadDir(outside)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 0 {
				t.Errorf("writeJourneyLog() wrote %d entries through the symlink, want none", len(entries))
			}
		})
	}
}

// TestPluginEntityJSONShapeMatchesEngine pins the one deliberate duplication
// between the engine's history schema and the plugin wire contract:
// api.Entity / GPURef /
// NodeRef serialise byte-for-byte like their engine twins. If the wire shape
// is ever meant to diverge, update this test together with the wire schema.
func TestPluginEntityJSONShapeMatchesEngine(t *testing.T) {
	for _, e := range []Entity{
		{Node: &NodeRef{}},
		{GPU: &GPURef{UUID: "GPU-1"}},
	} {
		want, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		got, err := json.Marshal(pluginEntity(e))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != string(want) {
			t.Errorf("plugin entity JSON = %s, want the engine shape %s", got, want)
		}
		if e.GPU != nil && (strings.Contains(string(got), `"bus_id"`) || strings.Contains(string(got), `"index"`)) {
			t.Errorf("plugin entity JSON %s emits bus_id or index", got)
		}
		var back Entity
		if err := json.Unmarshal(got, &back); err != nil {
			t.Fatalf("engine Entity cannot decode the plugin JSON %s: %v", got, err)
		}
		if diff := cmp.Diff(e, back); diff != "" {
			t.Errorf("round trip through plugin JSON changed the entity (-want +got):\n%s", diff)
		}
	}
}

func whiteboxSpec() *HealthRecoverySpec {
	return &HealthRecoverySpec{
		APIVersion: SpecAPIVersion,
		Kind:       SpecKind,
		Metadata:   SpecMetadata{Name: "whitebox", SpecVersion: SupportedSpecVersion},
		TestSuites: []TestSuite{{ID: "passive-suite", Tests: []string{"t1"}}},
		RecoveryActionRegistry: []RecoveryActionSpec{
			{
				ID:               "maintenance",
				Priority:         0,
				ApplicableEntity: ActionScopeNode,
				Plugin:           "maintenance-approver",
				Lifecycle:        LifecycleTerminalEscalation,
			},
			{
				ID:                    "escalate",
				Priority:              1,
				ApplicableEntity:      ActionScopeNode,
				Plugin:                "escalation-formatter",
				Lifecycle:             LifecycleTerminalEscalation,
				RequireJourneyContext: true,
				Parameters:            map[string]string{"note": "orig"},
			},
			{
				ID:               "reboot",
				Priority:         2,
				ApplicableEntity: ActionScopeNode,
				Plugin:           "os-reboot",
				Args:             []string{"--force"},
				Lifecycle:        LifecycleResumeAfterAction,
			},
		},
		VerdictMappings: []VerdictMapping{
			{Verdict: "gpu_xid_a", RecoveryActions: []string{"reboot", "escalate"}, Category: "CAT_A", ValidationSuite: "passive-suite"},
		},
	}
}

func newWhiteboxRecoveryWithFake(t *testing.T, fn func(context.Context, *api.RecoveryPluginRequest) (*api.RecoveryPluginResponse, error)) (*Recovery, *HealthRecoverySpec, *fake.FakeRecoveryPlugin) {
	t.Helper()
	spec := whiteboxSpec()
	fp := fake.NewFakeRecoveryPlugin("ok")
	fp.ExecuteFunc = fn
	eng, err := NewRecovery(spec, testPluginDir(t, spec), WithLogDir(t.TempDir()), WithNodeIdentity(api.NodeIdentity{InstanceName: "n1", Zone: "z1"}))
	if err != nil {
		t.Fatalf("NewRecovery() = %v", err)
	}
	for id := range eng.plugins {
		eng.plugins[id] = fp
	}
	return eng, spec, fp
}

// White-box tests of Execute against an in-process plugin: the engine is built
// from a stub plugin directory and the resolved plugins are then swapped for a
// fake, which only a test inside the package can do.
func TestExecute_PluginSeam_Whitebox(t *testing.T) {
	t.Run("plugin_returns_error_wraps_sentinel", testExecutePluginReturnsError)
	t.Run("plugin_not_resolved_is_ErrPluginUnavailable", testExecutePluginNotResolved)
	t.Run("plugin_returns_nil_nil", testExecutePluginReturnsNilNil)
	t.Run("plugin_message_copied_to_result", testExecutePluginMessageCopied)
	t.Run("in_process_mutation_does_not_alias_caller_inputs", testExecuteMutationIsolation)
	t.Run("caller_ctx_value_and_deadline_forwarded", testExecuteContextForwarded)
}

func testExecutePluginReturnsError(t *testing.T) {
	t.Helper()
	fakeErr := errors.New("bad params")
	eng, _, fp := newWhiteboxRecoveryWithFake(t, func(context.Context, *api.RecoveryPluginRequest) (*api.RecoveryPluginResponse, error) {
		return nil, fakeErr
	})
	got, err := eng.Execute(context.Background(), RecoveryExecuteRequest{
		Plan: RecoveryResult{Outcome: ResumeAfterAction, ActionType: "reboot", Targets: []Entity{{Node: &NodeRef{}}}},
	})
	if got != nil || !errors.Is(err, fakeErr) {
		t.Fatalf("Execute() = (%+v, %v), want (nil, wrapping %v)", got, err, fakeErr)
	}
	if fp.Calls() != 1 {
		t.Errorf("Calls() = %d, want 1", fp.Calls())
	}
}

func testExecutePluginNotResolved(t *testing.T) {
	t.Helper()
	eng, spec, fp := newWhiteboxRecoveryWithFake(t, nil)
	delete(eng.plugins, "reboot")
	a, _ := spec.RecoveryAction("reboot")
	got, err := eng.Execute(context.Background(), RecoveryExecuteRequest{
		Plan: RecoveryResult{Outcome: ResumeAfterAction, ActionType: "reboot", Targets: []Entity{{Node: &NodeRef{}}}},
	})
	if got != nil || !errors.Is(err, ErrPluginUnavailable) {
		t.Fatalf("Execute() = (%+v, %v), want (nil, ErrPluginUnavailable)", got, err)
	}
	for _, m := range []string{"reboot", a.Plugin} {
		if !strings.Contains(err.Error(), m) {
			t.Errorf("Execute() error = %v, want it to name %q", err, m)
		}
	}
	if fp.Calls() != 0 {
		t.Errorf("Calls() = %d, want 0", fp.Calls())
	}
}

func testExecutePluginReturnsNilNil(t *testing.T) {
	t.Helper()
	eng, _, fp := newWhiteboxRecoveryWithFake(t, func(context.Context, *api.RecoveryPluginRequest) (*api.RecoveryPluginResponse, error) {
		return nil, nil
	})
	got, err := eng.Execute(context.Background(), RecoveryExecuteRequest{
		Plan: RecoveryResult{Outcome: ResumeAfterAction, ActionType: "reboot", Targets: []Entity{{Node: &NodeRef{}}}},
	})
	if got != nil || err == nil {
		t.Fatalf("Execute() = (%+v, %v), want (nil, error)", got, err)
	}
	if fp.Calls() != 1 {
		t.Errorf("Calls() = %d, want 1", fp.Calls())
	}
}

func testExecutePluginMessageCopied(t *testing.T) {
	t.Helper()
	for _, tc := range []struct {
		name string
		// planMessage is a message already on the plan; Execute must
		// replace it with the plugin's, as it does for Command.
		planMessage string
		resp        api.RecoveryPluginResponse
	}{
		// The message is the report-host-as-faulty plugin's wording; Execute
		// copies it as is for any action.
		{name: "with_message", resp: api.RecoveryPluginResponse{Command: "sudo systemctl reboot", Message: "The diagnostic log archive is saved on this node's local disk (path: /var/log/gpu-health-recovery/journey_logs/550e8400-e29b-41d4-a716-446655440000.tar.gz). Copy it to persistent storage before the host is repaired or replaced, and share it with Google Support for Root Cause Analysis (RCA)."}},
		{name: "without_message", resp: api.RecoveryPluginResponse{Command: "sudo systemctl reboot"}},
		{name: "plan_message_replaced", planMessage: "stale", resp: api.RecoveryPluginResponse{Command: "sudo systemctl reboot"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng, _, _ := newWhiteboxRecoveryWithFake(t, func(context.Context, *api.RecoveryPluginRequest) (*api.RecoveryPluginResponse, error) {
				resp := tc.resp
				return &resp, nil
			})
			plan := RecoveryResult{Outcome: ResumeAfterAction, ActionType: "reboot", Targets: []Entity{{Node: &NodeRef{}}}, Message: tc.planMessage}
			got, err := eng.Execute(context.Background(), RecoveryExecuteRequest{Plan: plan})
			if err != nil {
				t.Fatalf("Execute() unexpected error: %v", err)
			}
			want := plan
			want.Command = tc.resp.Command
			want.Message = tc.resp.Message
			if diff := cmp.Diff(&want, got); diff != "" {
				t.Errorf("Execute() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func testExecuteMutationIsolation(t *testing.T) {
	t.Helper()
	eng, spec, _ := newWhiteboxRecoveryWithFake(t, func(_ context.Context, req *api.RecoveryPluginRequest) (*api.RecoveryPluginResponse, error) {
		req.Parameters["note"] = "mutated"
		req.Parameters["added"] = "x"
		req.Context.Targets[0].Kind = "mutated"
		req.Journey.Failures[0].CheckID = "mutated"
		req.Journey.Failures[0].Messages[0] = "mutated"
		req.Journey.Failures[0].Values["added"] = 1
		req.Journey.Failures[0].Values["nested"].(map[string]any)["k"] = 999
		req.Journey.Failures[0].Values["list"].([]any)[0] = "mutated"
		req.Journey.Diagnosis[0].Verdicts[0].ID = "mutated"
		req.Journey.ActionsTaken[0].Action = "mutated"
		return &api.RecoveryPluginResponse{Command: "x"}, nil
	})
	makeReq := func() RecoveryExecuteRequest {
		g0 := Entity{GPU: &GPURef{UUID: "GPU-0"}}
		return RecoveryExecuteRequest{
			Plan: RecoveryResult{Outcome: TerminalEscalation, ActionType: "escalate", Targets: []Entity{{Node: &NodeRef{}}}},
			DetectionHistory: DetectionHistory{
				SchemaVersion: 1,
				JourneyID:     "d290f1ee-6c54-4b01-90e6-d701748f0851",
				Runs: []DetectionRun{{
					Attempt: 1,
					Result: DetectionResult{
						Status: Unhealthy,
						Tests: []TestResult{{
							TestID: "t1",
							Checks: []CheckResult{{
								Entity:   g0,
								CheckID:  "gpu_xid_a",
								Result:   CheckFail,
								Values:   map[string]any{"nested": map[string]any{"k": 1}, "list": []any{"orig"}},
								Messages: []string{"m1"},
							}},
						}},
					},
				}},
			},
			DiagnosticHistory: DiagnosticHistory{
				SchemaVersion: 1,
				JourneyID:     "d290f1ee-6c54-4b01-90e6-d701748f0851",
				Runs: []DiagnosticRun{{
					Attempt: 1,
					Result:  DiagnosticResult{Verdicts: []DiagnosisVerdict{{Target: g0, Failures: []string{"gpu_xid_a"}}}},
				}},
			},
			RecoveryHistory: RecoveryHistory{
				SchemaVersion: 1,
				JourneyID:     "d290f1ee-6c54-4b01-90e6-d701748f0851",
				Runs:          []RecoveryRun{{Attempt: 1, Result: RecoveryResult{Outcome: ResumeAfterAction, ActionType: "reboot"}}},
			},
			ValidationHistory: ValidationHistory{SchemaVersion: 1, JourneyID: "d290f1ee-6c54-4b01-90e6-d701748f0851"},
		}
	}
	req := makeReq()
	before := makeReq()
	if _, err := eng.Execute(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(before, req); diff != "" {
		t.Errorf("caller request mutated (-want +got):\n%s", diff)
	}
	if got := spec.RecoveryActionRegistry[1].Parameters["note"]; got != "orig" {
		t.Errorf("spec parameter mutated to %q, want \"orig\"", got)
	}
}

func testExecuteContextForwarded(t *testing.T) {
	t.Helper()
	type key struct{}
	var seen context.Context
	eng, _, _ := newWhiteboxRecoveryWithFake(t, func(ctx context.Context, _ *api.RecoveryPluginRequest) (*api.RecoveryPluginResponse, error) {
		seen = ctx
		return &api.RecoveryPluginResponse{Command: "x"}, nil
	})
	deadline := time.Now().Add(time.Minute)
	ctx, cancel := context.WithDeadline(context.WithValue(context.Background(), key{}, "v"), deadline)
	defer cancel()
	if _, err := eng.Execute(ctx, RecoveryExecuteRequest{
		Plan: RecoveryResult{Outcome: ResumeAfterAction, ActionType: "reboot", Targets: []Entity{{Node: &NodeRef{}}}},
	}); err != nil {
		t.Fatal(err)
	}
	if seen == nil || seen.Value(key{}) != "v" {
		t.Fatalf("plugin ctx missing value: %v", seen)
	}
	if d, ok := seen.Deadline(); !ok || d.After(deadline) {
		t.Errorf("plugin ctx deadline = (%v, %v), want <= %v", d, ok, deadline)
	}
}
