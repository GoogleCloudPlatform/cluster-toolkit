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
	"sort"
	"strings"
)

// This file holds the Recovery.Plan algorithm in three stages:
// mergeWithHistory, mergeWithinEntity, selectCrossEntity.
//
// Priority: lower number = stricter = higher priority. The StartPriority of a
// verdict is the priority of the first remaining (untried) step in its ladder.
//
// The helpers read the spec through RecoveryAction and VerdictMapping and
// assume it passed Validate (NewRecovery guarantees this): every ladder step
// is registered, ids and priorities are unique. The only spec-shaped input
// they still check is request-scoped: a failing verdict with no
// verdictMappings entry.

// priorityOf returns the registry priority of a registered action.
func priorityOf(spec *HealthRecoverySpec, action string) int {
	a, _ := spec.RecoveryAction(action)
	return a.Priority
}

// latestDiagnosis returns the most recent diagnostic run's result. It rejects a
// history without runs, a latest run without verdicts, or verdicts without any
// failing check: in each case Plan has nothing to act on, which is a request
// error (the orchestrator should not have called Recovery), never an
// exhausted ladder.
func latestDiagnosis(h DiagnosticHistory) (DiagnosticResult, error) {
	if len(h.Runs) == 0 {
		return DiagnosticResult{}, errors.New("recovery: diagnostic history has no runs")
	}
	latest := h.Runs[len(h.Runs)-1].Result
	if len(latest.Verdicts) == 0 {
		return DiagnosticResult{}, errors.New("recovery: latest diagnostic run has no verdicts")
	}
	for _, v := range latest.Verdicts {
		if len(v.Failures) > 0 {
			return latest, nil
		}
	}
	return DiagnosticResult{}, errors.New("recovery: latest diagnostic run has no failing checks")
}

// entityLadders holds one failing entity's remaining untried ladders after
// history filtering, one ladder per failing verdict.
type entityLadders struct {
	target  Entity
	checks  []string   // failing verdict ids attributed to the entity, in input order
	ladders [][]string // remaining untried steps per verdict, in spec order
}

// entityPlan is one failing entity with its selected next action (empty when
// every verdict on the entity is exhausted).
type entityPlan struct {
	target     Entity
	checks     []string // failing verdict ids attributed to the entity, in input order
	nextAction string   // strictest remaining head action across the entity's verdicts; "" if exhausted
}

// takenActions returns the set of registered action ids already recorded in
// the journey. A recorded ActionType that is not in recoveryActionRegistry is
// ignored and logged at warning level: it neither counts as a taken step nor
// fails Plan, so an action rename mid-journey does not strand the journey.
func takenActions(h RecoveryHistory, spec *HealthRecoverySpec, logger *slog.Logger) map[string]bool {
	taken := make(map[string]bool, len(h.Runs))
	for _, run := range h.Runs {
		id := run.Result.ActionType
		if _, known := spec.RecoveryAction(id); !known {
			logger.Warn("ignoring recorded recovery action that is not in recoveryActionRegistry", "action", id, "attempt", run.Attempt)
			continue
		}
		taken[id] = true
	}
	return taken
}

// mergeWithHistory resolves each failing verdict's ladder from the spec and
// removes every step already taken in this journey, preserving spec order.
//
// Every failing verdict must have a verdictMappings entry; an unmapped verdict
// is invalid input and fails the whole request. A step counts as taken
// regardless of which entity it was taken for: currently supported actions are
// node-scoped, so one reboot covers every entity. Entities with no failing
// verdicts are skipped; entities whose ladders all become empty are kept so
// selectCrossEntity can report them on ErrLadderExhausted.
func mergeWithHistory(diag DiagnosticResult, taken map[string]bool, spec *HealthRecoverySpec) ([]entityLadders, error) {
	var out []entityLadders
	for _, v := range diag.Verdicts {
		if len(v.Failures) == 0 {
			continue
		}
		ladders := make([][]string, 0, len(v.Failures))
		for _, check := range v.Failures {
			vm, ok := spec.VerdictMapping(check)
			if !ok {
				return nil, fmt.Errorf("recovery: check %q on %s has no verdictMappings entry", check, describeEntity(v.Target))
			}
			remaining := make([]string, 0, len(vm.RecoveryActions))
			for _, step := range vm.RecoveryActions {
				if !taken[step] {
					remaining = append(remaining, step)
				}
			}
			ladders = append(ladders, remaining)
		}
		out = append(out, entityLadders{target: v.Target, checks: v.Failures, ladders: ladders})
	}
	return out, nil
}

// mergeWithinEntity selects one NextAction per failing entity: across all of
// the entity's verdicts that still have remaining untried actions, pick the
// first remaining action (StartPriority) with the lowest priority number.
// Entities whose verdicts are all exhausted get an empty nextAction.
func mergeWithinEntity(entities []entityLadders, spec *HealthRecoverySpec) []entityPlan {
	plans := make([]entityPlan, 0, len(entities))
	for _, e := range entities {
		next := ""
		for _, ladder := range e.ladders {
			if len(ladder) == 0 {
				continue
			}
			head := ladder[0]
			if next == "" || priorityOf(spec, head) < priorityOf(spec, next) {
				next = head
			}
		}
		plans = append(plans, entityPlan{target: e.target, checks: e.checks, nextAction: next})
	}
	return plans
}

// selectCrossEntity picks the strictest next step across entities: the
// entity's NextAction with the lowest priority number. When no entity has a
// step left (every step already taken), it returns ErrLadderExhausted naming
// the failing checks and the actions already taken.
func selectCrossEntity(plans []entityPlan, taken map[string]bool, spec *HealthRecoverySpec) (string, error) {
	winner := ""
	for _, p := range plans {
		if p.nextAction == "" {
			continue
		}
		if winner == "" || priorityOf(spec, p.nextAction) < priorityOf(spec, winner) {
			winner = p.nextAction
		}
	}
	if winner != "" {
		return winner, nil
	}
	// Lists the registered actions already taken; history entries not in the
	// spec were dropped by takenActions.
	var checks, entities []string
	for _, p := range plans {
		checks = append(checks, p.checks...)
		entities = append(entities, describeEntity(p.target))
	}
	return "", fmt.Errorf("%w: no untried step left for %s (checks %s; actions already taken %s)",
		ErrLadderExhausted, strings.Join(entities, ", "), strings.Join(checks, ", "), strings.Join(sortedKeys(taken), ", "))
}

// outcomeFor maps an action's lifecycle to its outcome: a terminal escalation
// hands the node off, every other lifecycle resumes after the action.
func outcomeFor(a RecoveryActionSpec) RecoveryOutcome {
	if a.Lifecycle == LifecycleTerminalEscalation {
		return TerminalEscalation
	}
	return ResumeAfterAction
}

// describeEntity renders an entity for error messages.
func describeEntity(e Entity) string {
	switch {
	case e.GPU != nil:
		return "GPU " + e.GPU.UUID
	case e.Node != nil:
		return "node"
	default:
		return "unknown entity"
	}
}

func sortedKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
