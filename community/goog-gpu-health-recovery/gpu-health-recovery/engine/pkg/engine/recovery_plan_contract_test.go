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

package engine_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/engine"
)

// planCase is one test case: a request and the exact result.
type planCase struct {
	name string
	req  engine.RecoveryPlanRequest
	want engine.RecoveryResult
}

func runPlanCases(t *testing.T, cases []planCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := plan(t, newPlanner(t), tc.req)
			wantPlan(t, got, err, tc.want)
		})
	}
}

// S2: Outcome follows the chosen action's lifecycle. The engine derives Outcome
// solely from recoveryActionRegistry[ActionType].lifecycle.
func TestPlan_OutcomeFollowsLifecycle(t *testing.T) {
	runPlanCases(t, []planCase{
		{
			name: "action_with_lifecycle_RESUME_AFTER_ACTION",
			req:  request(diag(gpu(0, checkXidA)), history()),
			want: resume(actionReboot),
		},
		{
			name: "action_with_lifecycle_TERMINAL_ESCALATION_priority_0",
			req:  request(diag(node(checkNodeMaint)), history()),
			want: terminal(actionMaintenance),
		},
		{
			name: "action_with_lifecycle_TERMINAL_ESCALATION",
			req:  request(diag(gpu(0, checkXidC)), history()),
			want: terminal(actionEscalate),
		},
		{
			name: "terminal_lifecycle_reached_after_non_terminal_step_in_history",
			req:  request(diag(gpu(0, checkXidA)), history(actionReboot)),
			want: terminal(actionEscalate),
		},
	})
}

// R1: The first step is the head of the ladder.
func TestPlan_FirstStepIsLadderHead(t *testing.T) {
	runPlanCases(t, []planCase{
		{
			name: "two_step_ladder",
			req:  request(diag(gpu(0, checkXidA)), history()),
			want: resume(actionReboot),
		},
		{
			name: "ladder_ending_with_lower_priority_step",
			req:  request(diag(gpu(0, checkXidHold)), history()),
			want: resume(actionReboot),
		},
		{
			// Only the latest run counts: reading Runs[0] or merging runs
			// would pick maintenance from attempt 1.
			name: "latest_diagnosis_run_wins",
			req: request(diagHistory(
				[]engine.DiagnosisVerdict{node(checkNodeMaint)},
				[]engine.DiagnosisVerdict{gpu(0, checkXidA)},
			), history()),
			want: resume(actionReboot),
		},
	})
}

// R2: Within one entity, a weaker verdict never lowers the recommendation.
func TestPlan_WeakerCheckNeverLowers(t *testing.T) {
	runPlanCases(t, []planCase{
		{
			name: "two_checks_one_starts_stricter",
			req:  request(diag(gpu(0, checkXidA, checkXidC)), history()),
			want: terminal(actionEscalate),
		},
		{
			name: "two_checks_same_ladder",
			req:  request(diag(gpu(0, checkXidA, checkXidB)), history()),
			want: resume(actionReboot),
		},
		{
			// Both verdicts start with reboot; after reboot, escalate(1) beats
			// hold(3) even though xid_hold is listed first.
			name: "two_verdicts_diverge_after_history_order_independent",
			req:  request(diag(gpu(0, checkXidHold, checkXidA)), history(actionReboot)),
			want: terminal(actionEscalate),
		},
		{
			// History runs before within-entity merge: xid_c is exhausted after
			// escalate, so xid_warn's untried reboot is not pruned.
			name: "stricter_verdict_exhausted_does_not_prune_same_entity",
			req:  request(diag(gpu(0, checkXidC, checkXidWarn)), history(actionEscalate)),
			want: resume(actionReboot),
		},
	})
}

// R3: A step already taken in this journey is not repeated. A recorded
// ActionType that is not in the spec (for example an action renamed
// mid-journey) is ignored: it neither counts as taken nor fails Plan.
func TestPlan_TakenStepNotRepeated(t *testing.T) {
	runPlanCases(t, []planCase{
		{
			name: "advance_once",
			req:  request(diag(gpu(0, checkXidA)), history(actionReboot)),
			want: terminal(actionEscalate),
		},
		{
			// Lower-priority fallback step hold(3) is reached after reboot(2)
			// rather than pruned before history is checked.
			name: "advance_to_lower_priority_fallback",
			req:  request(diag(gpu(0, checkXidHold)), history(actionReboot)),
			want: terminal(actionHold),
		},
		{
			name: "taken_step_not_in_this_ladder",
			req:  request(diag(node(checkNodeMaint)), history(actionReboot)),
			want: terminal(actionMaintenance),
		},
		{
			name: "taken_step_applies_to_every_entity",
			req:  request(diag(gpu(0, checkXidA), gpu(1, checkXidB)), history(actionReboot)),
			want: terminal(actionEscalate),
		},
		{
			name: "same_step_recorded_twice",
			req:  request(diag(gpu(0, checkXidA)), history(actionReboot, actionReboot)),
			want: terminal(actionEscalate),
		},
		{
			name: "unknown_history_action_ignored",
			req:  request(diag(gpu(0, checkXidA)), history("renamed-away")),
			want: resume(actionReboot),
		},
	})
}

// R3: a recorded ActionType that is not in recoveryActionRegistry is ignored
// for ladder matching and logged at warning level.
func TestPlan_UnknownHistoryActionIsLogged(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
	rec := newRecovery(t, fixtureSpec(t), engine.WithLogger(logger))
	got, err := plan(t, rec, request(diag(gpu(0, checkXidA)), history("renamed-away")))
	wantPlan(t, got, err, resume(actionReboot))
	if out := logs.String(); !strings.Contains(out, "level=WARN") || !strings.Contains(out, "renamed-away") {
		t.Errorf("Plan() logs = %q, want a warning naming the unknown action %q", out, "renamed-away")
	}
}

// R4: Across entities, the strictest remaining step wins (lowest priority
// number among each entity's next untried step).
func TestPlan_StrictestAcrossEntities(t *testing.T) {
	runPlanCases(t, []planCase{
		{
			name: "node_maintenance_beats_gpu_faults",
			req:  request(diag(node(checkNodeMaint), gpu(0, checkXidA), gpu(2, checkXidC)), history()),
			want: terminal(actionMaintenance),
		},
		{
			name: "strictest_entity_wins",
			req:  request(diag(gpu(0, checkXidA), gpu(1, checkXidC)), history()),
			want: terminal(actionEscalate),
		},
		{
			name: "one_entity_exhausted_another_open",
			req:  request(diag(gpu(0, checkXidC), gpu(1, checkXidWarn)), history(actionEscalate)),
			want: resume(actionReboot),
		},
		{
			name: "stricter_remaining_step_beats_lower_priority_fallback",
			req:  request(diag(gpu(0, checkXidHold), gpu(1, checkXidA)), history(actionReboot)),
			want: terminal(actionEscalate),
		},
	})
	t.Run("reboot_beats_hold_across_entities", func(t *testing.T) {
		yamlWithHoldOnly := fixtureSpecYAML + `
  - verdict: xid_hold_only
    recoveryActions: [hold]
    validationSuite: passive-suite
`
		spec, err := engine.ParseSpec([]byte(yamlWithHoldOnly))
		if err != nil {
			t.Fatalf("ParseSpec() unexpected error: %v", err)
		}
		got, err := plan(t, newRecovery(t, spec), request(diag(gpu(0, "xid_hold_only"), gpu(1, checkXidA)), history()))
		wantPlan(t, got, err, resume(actionReboot))
	})
}

// S2: Exhausted ladders are rejected with ErrLadderExhausted, never reported as
// an outcome. The error text names the verdicts and the actions already taken.
func TestPlan_ExhaustedLadder(t *testing.T) {
	tests := []struct {
		name     string
		req      engine.RecoveryPlanRequest
		mentions []string
	}{
		{
			name:     "ladder_ending_with_terminal_step_all_taken",
			req:      request(diag(gpu(0, checkXidA)), history(actionReboot, actionEscalate)),
			mentions: []string{checkXidA, actionReboot, actionEscalate},
		},
		{
			name:     "ladder_ending_with_lower_priority_step_all_taken",
			req:      request(diag(gpu(0, checkXidHold)), history(actionReboot, actionHold)),
			mentions: []string{checkXidHold, actionReboot, actionHold},
		},
		{
			name:     "ladder_without_terminal_step_all_taken",
			req:      request(diag(gpu(0, checkXidWarn)), history(actionReboot)),
			mentions: []string{checkXidWarn, actionReboot},
		},
		{
			name:     "single_step_terminal_ladder_taken",
			req:      request(diag(node(checkNodeMaint)), history(actionMaintenance)),
			mentions: []string{checkNodeMaint, actionMaintenance},
		},
		{
			// The message names the entities and lists the taken actions in
			// sorted order; this is all oncall sees when a journey dies here.
			name:     "all_entities_exhausted",
			req:      request(diag(node(checkNodeMaint), gpu(0, checkXidWarn)), history(actionReboot, actionMaintenance)),
			mentions: []string{"node, GPU GPU-0000", checkNodeMaint, checkXidWarn, "actions already taken " + actionMaintenance + ", " + actionReboot},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := plan(t, newPlanner(t), tc.req)
			wantErr(t, got, err, engine.ErrLadderExhausted, tc.mentions...)
			if err != nil && errors.Is(err, engine.ErrInvalidSpec) {
				t.Errorf("Plan() error %v also matches ErrInvalidSpec; an exhausted ladder must not look like a spec defect", err)
			}
		})
	}
}

// R5: Invalid input is rejected with an error. Input is the runtime request
// (DiagnosticHistory and engine wiring), not the spec.
func TestPlan_InvalidInput(t *testing.T) {
	t.Run("zero_value_engine", func(t *testing.T) {
		got, err := (&engine.Recovery{}).Plan(context.Background(), request(diag(gpu(0, checkXidA)), history()))
		wantErr(t, got, err, engine.ErrInvalidSpec)
	})
	t.Run("no_diagnosis_runs", func(t *testing.T) {
		got, err := plan(t, newPlanner(t), request(engine.DiagnosticHistory{}, history()))
		wantErr(t, got, err, nil)
	})
	t.Run("diagnosis_with_no_verdicts", func(t *testing.T) {
		got, err := plan(t, newPlanner(t), request(diag(), history()))
		wantErr(t, got, err, nil)
	})
	t.Run("diagnosis_with_verdicts_but_no_failing_check", func(t *testing.T) {
		// Every verdict has an empty Failures list: Plan has nothing to act on,
		// which is a request error, not an exhausted ladder or a spec defect.
		got, err := plan(t, newPlanner(t), request(diag(gpu(0)), history()))
		wantErr(t, got, err, nil)
	})
	t.Run("nil_spec", func(t *testing.T) {
		// A nil spec is rejected at construction with the same sentinel as an
		// invalid one; there is no Recovery to Plan with.
		got, err := engine.NewRecovery(nil, stubPluginDir(t, fixtureSpec(t)))
		if !errors.Is(err, engine.ErrInvalidSpec) || got != nil {
			t.Errorf("NewRecovery(nil) = (%+v, %v), want (nil, ErrInvalidSpec)", got, err)
		}
	})
	t.Run("plugin_not_resolvable", func(t *testing.T) {
		// Recovery resolves every action's plugin against <plugin-dir> when built.
		dir := stubPluginDir(t, fixtureSpec(t))
		if err := os.Remove(filepath.Join(dir, pluginMaintenance)); err != nil {
			t.Fatal(err)
		}
		got, err := engine.NewRecovery(fixtureSpec(t), dir)
		if !errors.Is(err, engine.ErrPluginUnavailable) || got != nil {
			t.Fatalf("NewRecovery() with %q missing = (%+v, %v), want (nil, ErrPluginUnavailable)", pluginMaintenance, got, err)
		}
		for _, want := range []string{actionMaintenance, pluginMaintenance} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("NewRecovery() error = %v, want it to name %q", err, want)
			}
		}
	})
	t.Run("cancelled_context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		got, err := newPlanner(t).Plan(ctx, request(diag(gpu(0, checkXidA)), history()))
		wantErr(t, got, err, context.Canceled)
	})
}

// A failing check with no verdictMappings entry is invalid input: the spec
// must map every check Diagnosis can emit. Plan returns an error even when
// other, mapped checks are present in the same request.
func TestPlan_UnmappedCheckIsInvalidInput(t *testing.T) {
	tests := []struct {
		name string
		req  engine.RecoveryPlanRequest
	}{
		{name: "unmapped_check_alongside_mapped_check", req: request(diag(gpu(0, checkUnmapped, checkXidA)), history())},
		{name: "unmapped_check_on_other_entity", req: request(diag(gpu(0, checkUnmapped), gpu(1, checkXidC)), history())},
		{name: "unmapped_check_alone", req: request(diag(gpu(0, checkUnmapped)), history())},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := plan(t, newPlanner(t), tc.req)
			wantErr(t, got, err, nil, checkUnmapped)
		})
	}
}

// Layer 2 double-checks: Recovery defines and enforces the invariants of the
// spec sections it reads (ValidateRecoverySpec); it does not rely on
// ParseSpec having run. The specs below are built in memory and NewRecovery
// rejects each with ErrInvalidSpec.
func TestPlan_SpecDoubleCheck(t *testing.T) {
	validAction := func(id string, prio int, lc engine.ActionLifecycle) engine.RecoveryActionSpec {
		return engine.RecoveryActionSpec{ID: id, Priority: prio, ApplicableEntity: engine.ActionScopeNode, Plugin: "fake", Lifecycle: lc}
	}
	mapping := func(verdict string, actions ...string) engine.VerdictMapping {
		return engine.VerdictMapping{Verdict: verdict, RecoveryActions: actions, ValidationSuite: "passive-suite"}
	}
	base := func() engine.HealthRecoverySpec {
		return engine.HealthRecoverySpec{
			APIVersion: "healthrecovery.cloud.google.com/v1alpha1",
			Kind:       "HealthRecoverySpec",
			Metadata:   engine.SpecMetadata{Name: "in-memory", SpecVersion: 1},
		}
	}
	tests := []struct {
		name string
		spec engine.HealthRecoverySpec
		// mentions are substrings the error text must carry.
		mentions []string
	}{
		{
			name: "S1_ladder_names_unregistered_action",
			spec: func() engine.HealthRecoverySpec {
				s := base()
				s.RecoveryActionRegistry = []engine.RecoveryActionSpec{validAction(actionReboot, 2, engine.LifecycleResumeAfterAction)}
				s.VerdictMappings = []engine.VerdictMapping{mapping(checkXidA, "ghost")}
				return s
			}(),
			mentions: []string{checkXidA, "ghost"},
		},
		{
			name: "S6_plugin_is_a_path",
			spec: func() engine.HealthRecoverySpec {
				s := base()
				a := validAction(actionReboot, 2, engine.LifecycleResumeAfterAction)
				a.Plugin = "../../../../bin/sh"
				s.RecoveryActionRegistry = []engine.RecoveryActionSpec{a}
				s.VerdictMappings = []engine.VerdictMapping{mapping(checkXidA, actionReboot)}
				return s
			}(),
			mentions: []string{actionReboot, "../../../../bin/sh"},
		},
		{
			// S6: a missing plugin is a spec defect, not an unavailable plugin.
			name: "S6_plugin_missing",
			spec: func() engine.HealthRecoverySpec {
				s := base()
				a := validAction(actionReboot, 2, engine.LifecycleResumeAfterAction)
				a.Plugin = ""
				s.RecoveryActionRegistry = []engine.RecoveryActionSpec{a}
				s.VerdictMappings = []engine.VerdictMapping{mapping(checkXidA, actionReboot)}
				return s
			}(),
			mentions: []string{actionReboot, "plugin"},
		},
		{
			name: "S3_duplicate_priority",
			spec: func() engine.HealthRecoverySpec {
				s := base()
				s.RecoveryActionRegistry = []engine.RecoveryActionSpec{
					validAction(actionReboot, 1, engine.LifecycleResumeAfterAction),
					validAction(actionEscalate, 1, engine.LifecycleTerminalEscalation),
				}
				s.VerdictMappings = []engine.VerdictMapping{mapping(checkXidA, actionReboot, actionEscalate)}
				return s
			}(),
		},
		{
			name: "S3_duplicate_id",
			spec: func() engine.HealthRecoverySpec {
				s := base()
				s.RecoveryActionRegistry = []engine.RecoveryActionSpec{
					validAction(actionReboot, 1, engine.LifecycleResumeAfterAction),
					validAction(actionReboot, 2, engine.LifecycleTerminalEscalation),
				}
				s.VerdictMappings = []engine.VerdictMapping{mapping(checkXidA, actionReboot)}
				return s
			}(),
		},
		{
			name: "S4_empty_ladder",
			spec: func() engine.HealthRecoverySpec {
				s := base()
				s.RecoveryActionRegistry = []engine.RecoveryActionSpec{validAction(actionReboot, 2, engine.LifecycleResumeAfterAction)}
				s.VerdictMappings = []engine.VerdictMapping{mapping(checkXidA)}
				return s
			}(),
		},
		{
			name: "S5_duplicate_verdict",
			spec: func() engine.HealthRecoverySpec {
				s := base()
				s.RecoveryActionRegistry = []engine.RecoveryActionSpec{
					validAction(actionReboot, 2, engine.LifecycleResumeAfterAction),
					validAction(actionEscalate, 1, engine.LifecycleTerminalEscalation),
				}
				s.VerdictMappings = []engine.VerdictMapping{mapping(checkXidA, actionReboot), mapping(checkXidA, actionEscalate)}
				return s
			}(),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			spec := tc.spec
			got, err := engine.NewRecovery(&spec, stubPluginDir(t, &spec))
			if !errors.Is(err, engine.ErrInvalidSpec) || got != nil {
				t.Errorf("NewRecovery() = (%+v, %v), want (nil, ErrInvalidSpec)", got, err)
			}
			if err != nil && errors.Is(err, engine.ErrLadderExhausted) {
				t.Errorf("NewRecovery() error %v also matches ErrLadderExhausted; a spec defect must not look like an exhausted ladder", err)
			}
			// The spec is checked before any plugin is looked up, so a spec
			// defect is never reported as an unavailable plugin.
			if errors.Is(err, engine.ErrPluginUnavailable) {
				t.Errorf("NewRecovery() error %v also matches ErrPluginUnavailable; a spec defect must not look like an unavailable plugin", err)
			}
			for _, m := range tc.mentions {
				if err == nil || !strings.Contains(err.Error(), m) {
					t.Errorf("NewRecovery() error = %v, want it to name %q", err, m)
				}
			}
		})
	}
}
