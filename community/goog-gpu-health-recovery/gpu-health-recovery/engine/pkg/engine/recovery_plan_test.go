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
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// White-box tests for the Plan helpers. The behavioural contract is covered
// by the black-box tests in package engine_test; these pin the merge rules
// at the stage boundaries so a regression points at the stage, not just at
// Plan.

func planTestSpec(t *testing.T) *HealthRecoverySpec {
	t.Helper()
	spec := &HealthRecoverySpec{
		APIVersion: SpecAPIVersion,
		Kind:       SpecKind,
		Metadata:   SpecMetadata{Name: "plan-whitebox", SpecVersion: SupportedSpecVersion},
		RecoveryActionRegistry: []RecoveryActionSpec{
			{ID: "maintenance", Priority: 0, ApplicableEntity: ActionScopeNode, Plugin: "maintenance-plugin", Lifecycle: LifecycleTerminalEscalation},
			{ID: "escalate", Priority: 1, ApplicableEntity: ActionScopeNode, Plugin: "escalate-plugin", Lifecycle: LifecycleTerminalEscalation},
			{ID: "reboot", Priority: 2, ApplicableEntity: ActionScopeNode, Plugin: "reboot-plugin", Lifecycle: LifecycleResumeAfterAction},
			{ID: "reset", Priority: 3, ApplicableEntity: ActionScopeGPU, Plugin: "reset-plugin", Lifecycle: LifecycleResumeAfterAction},
			{ID: "hold", Priority: 4, ApplicableEntity: ActionScopeNode, Plugin: "hold-plugin", Lifecycle: LifecycleTerminalEscalation},
		},
		VerdictMappings: []VerdictMapping{
			{Verdict: "node_maint", RecoveryActions: []string{"maintenance"}, ValidationSuite: "suite"},
			{Verdict: "xid_a", RecoveryActions: []string{"reset", "reboot", "escalate"}, ValidationSuite: "suite"},
			{Verdict: "xid_b", RecoveryActions: []string{"reboot", "escalate"}, ValidationSuite: "suite"},
			{Verdict: "xid_c", RecoveryActions: []string{"escalate"}, ValidationSuite: "suite"},
			{Verdict: "xid_hold", RecoveryActions: []string{"reboot", "hold"}, ValidationSuite: "suite"},
		},
	}
	if err := spec.Validate(); err != nil {
		t.Fatalf("Validate() unexpected error: %v", err)
	}
	return spec
}

// gpuEntity builds GPU i's entity.
func gpuEntity(i uint32) Entity {
	return Entity{GPU: &GPURef{UUID: fmt.Sprintf("GPU-%04d", i)}}
}

func gpuVerdict(i uint32, checks ...string) DiagnosisVerdict {
	return DiagnosisVerdict{Target: gpuEntity(i), Failures: checks}
}

func TestMergeWithHistory(t *testing.T) {
	spec := planTestSpec(t)
	tests := []struct {
		name        string
		checks      []string
		taken       map[string]bool
		wantLadders [][]string
	}{
		{
			name:        "no_history_keeps_spec_order",
			checks:      []string{"xid_hold"},
			wantLadders: [][]string{{"reboot", "hold"}},
		},
		{
			// Lower-priority fallback step hold(4) survives after reboot(2).
			name:        "preserves_lower_priority_fallback_after_taken_head",
			checks:      []string{"xid_hold"},
			taken:       map[string]bool{"reboot": true},
			wantLadders: [][]string{{"hold"}},
		},
		{
			name:        "filters_each_verdict_independently",
			checks:      []string{"xid_hold", "xid_b", "xid_c"},
			taken:       map[string]bool{"reboot": true},
			wantLadders: [][]string{{"hold"}, {"escalate"}, {"escalate"}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := mergeWithHistory(DiagnosticResult{Verdicts: []DiagnosisVerdict{gpuVerdict(0, tc.checks...)}}, tc.taken, spec)
			if err != nil {
				t.Fatalf("mergeWithHistory() unexpected error: %v", err)
			}
			if len(got) != 1 {
				t.Fatalf("mergeWithHistory() returned %d entities, want 1", len(got))
			}
			if diff := cmp.Diff(tc.wantLadders, got[0].ladders); diff != "" {
				t.Errorf("remaining ladders diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestMergeWithHistory_UnmappedCheck(t *testing.T) {
	spec := planTestSpec(t)
	_, err := mergeWithHistory(DiagnosticResult{Verdicts: []DiagnosisVerdict{gpuVerdict(0, "xid_a", "ghost")}}, nil, spec)
	if err == nil {
		t.Fatal("mergeWithHistory() = nil error for unmapped check, want error")
	}
	if errors.Is(err, ErrInvalidSpec) || errors.Is(err, ErrLadderExhausted) {
		t.Errorf("mergeWithHistory() error = %v, want a plain request error", err)
	}
}

func TestMergeWithinEntity(t *testing.T) {
	spec := planTestSpec(t)
	tests := []struct {
		name     string
		ladders  [][]string
		wantNext string
	}{
		{name: "single_ladder", ladders: [][]string{{"reset", "reboot", "escalate"}}, wantNext: "reset"},
		{name: "strictest_remaining_head_wins", ladders: [][]string{{"reset", "reboot"}, {"reboot", "escalate"}}, wantNext: "reboot"},
		{name: "order_independent", ladders: [][]string{{"hold"}, {"escalate"}}, wantNext: "escalate"},
		{name: "skips_exhausted_verdict", ladders: [][]string{{}, {"reboot"}}, wantNext: "reboot"},
		{name: "all_verdicts_exhausted", ladders: [][]string{{}, {}}, wantNext: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			plans := mergeWithinEntity([]entityLadders{{target: gpuEntity(0), ladders: tc.ladders}}, spec)
			if len(plans) != 1 {
				t.Fatalf("mergeWithinEntity() returned %d plans, want 1", len(plans))
			}
			if plans[0].nextAction != tc.wantNext {
				t.Errorf("mergeWithinEntity() nextAction = %q, want %q", plans[0].nextAction, tc.wantNext)
			}
		})
	}
}

func TestNewRecoveryRejectsInvalidSpec(t *testing.T) {
	tests := []struct {
		name   string
		defect VerdictMapping
	}{
		{name: "unregistered_step", defect: VerdictMapping{Verdict: "v", RecoveryActions: []string{"ghost"}, ValidationSuite: "suite"}},
		// S4: an empty ladder is a spec defect, not an advice-only verdict.
		{name: "empty_ladder", defect: VerdictMapping{Verdict: "v", RecoveryActions: []string{}, ValidationSuite: "suite"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			spec := planTestSpec(t)
			spec.VerdictMappings = append(spec.VerdictMappings, tc.defect)
			rec, err := NewRecovery(spec, testPluginDir(t, spec))
			if !errors.Is(err, ErrInvalidSpec) || rec != nil {
				t.Errorf("NewRecovery(invalid spec) = (%+v, %v), want (nil, ErrInvalidSpec)", rec, err)
			}
			if errors.Is(err, ErrLadderExhausted) {
				t.Errorf("NewRecovery() error = %v also matches ErrLadderExhausted; a spec defect must not look like an exhausted ladder", err)
			}
		})
	}
}

func TestSelectCrossEntity(t *testing.T) {
	spec := planTestSpec(t)
	t.Run("strictest_head_across_entities", func(t *testing.T) {
		plans := []entityPlan{
			{target: gpuEntity(0), checks: []string{"xid_a"}, nextAction: "reboot"},
			{target: gpuEntity(1), checks: []string{"xid_c"}, nextAction: "escalate"},
		}
		got, err := selectCrossEntity(plans, nil, spec)
		if err != nil || got != "escalate" {
			t.Errorf("selectCrossEntity() = (%q, %v), want (\"escalate\", nil)", got, err)
		}
	})
	t.Run("exhausted_names_checks_and_actions", func(t *testing.T) {
		plans := []entityPlan{{target: Entity{Node: &NodeRef{}}, checks: []string{"node_maint"}, nextAction: ""}}
		_, err := selectCrossEntity(plans, map[string]bool{"maintenance": true}, spec)
		if !errors.Is(err, ErrLadderExhausted) {
			t.Fatalf("selectCrossEntity() error = %v, want ErrLadderExhausted", err)
		}
		for _, want := range []string{"for node (", "checks node_maint", "actions already taken maintenance"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q does not mention %q", err, want)
			}
		}
	})
}

func TestLatestDiagnosisRejectsNothingToPlan(t *testing.T) {
	tests := []struct {
		name string
		hist DiagnosticHistory
	}{
		{name: "no_runs", hist: DiagnosticHistory{}},
		{name: "no_verdicts", hist: DiagnosticHistory{Runs: []DiagnosticRun{{Attempt: 1}}}},
		{name: "verdicts_without_failures", hist: DiagnosticHistory{Runs: []DiagnosticRun{{Attempt: 1, Result: DiagnosticResult{Verdicts: []DiagnosisVerdict{gpuVerdict(0), gpuVerdict(1)}}}}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := latestDiagnosis(tc.hist)
			if err == nil {
				t.Fatal("latestDiagnosis() = nil error, want a request error")
			}
			if errors.Is(err, ErrLadderExhausted) || errors.Is(err, ErrInvalidSpec) {
				t.Errorf("latestDiagnosis() error = %v, want a plain request error", err)
			}
		})
	}
}

func TestTakenActionsIgnoresUnknownIDs(t *testing.T) {
	spec := planTestSpec(t)
	h := RecoveryHistory{Runs: []RecoveryRun{
		{Attempt: 1, Result: RecoveryResult{ActionType: "reboot"}},
		{Attempt: 2, Result: RecoveryResult{ActionType: "renamed-away"}},
	}}
	got := takenActions(h, spec, slog.New(slog.DiscardHandler))
	if diff := cmp.Diff(map[string]bool{"reboot": true}, got); diff != "" {
		t.Errorf("takenActions() diff (-want +got):\n%s", diff)
	}
	// An unknown entry must not strand the journey: the ladder still advances
	// past the known step only.
	entities, err := mergeWithHistory(DiagnosticResult{Verdicts: []DiagnosisVerdict{gpuVerdict(0, "xid_b")}}, got, spec)
	if err != nil {
		t.Fatalf("mergeWithHistory() unexpected error: %v", err)
	}
	if diff := cmp.Diff([][]string{{"escalate"}}, entities[0].ladders); diff != "" {
		t.Errorf("remaining ladders diff (-want +got):\n%s", diff)
	}
}
