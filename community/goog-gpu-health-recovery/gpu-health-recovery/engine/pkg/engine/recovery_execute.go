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
	"fmt"
	"maps"
	"os"
	"path/filepath"

	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/plugin/api"
)

// This file holds Recovery.Execute.
// Execute has one code path for every action: it reads the action's registry
// entry, builds the plugin request, calls the plugin once and copies its
// command and optional message onto the plan. Per-action behaviour comes only
// from recoveryActionRegistry attributes (plugin, parameters,
// requireJourneyContext), never from the lifecycle, the plugin name or the
// action id.

// journeyLogsDir is the directory under the log dir that holds one
// <journey_id>/ directory per journey, each containing history_journey.json.
const (
	journeyLogsDir     = "journey_logs"
	historyJourneyFile = "history_journey.json"
)

// Execute returns the command for the customer to run for the planned recovery
// action. It fails closed before calling any plugin when the plan has no
// action, the action is not in recoveryActionRegistry, or no plugin is
// resolved for it (ErrPluginUnavailable). The spec and every
// registered action's plugin were checked by NewRecovery, so neither is
// re-validated here. The plugin is called once; its error is returned
// wrapped with a nil result. On success the result is req.Plan with Command
// and Message set from the plugin's response (Message is empty when the
// plugin returns none) and nothing else changed. Execute never runs the
// command, never inspects or edits the message, and never mutates req or the
// spec. See the plugin request rules on NewRecovery's options and
// api.RecoveryPluginRequest.
func (r *Recovery) Execute(ctx context.Context, req RecoveryExecuteRequest) (*RecoveryResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r == nil {
		return nil, errors.New("recovery: engine is nil")
	}
	if r.spec == nil {
		// Only a zero-value Recovery, never one from NewRecovery.
		return nil, fmt.Errorf("%w: engine was not built by NewRecovery", ErrInvalidSpec)
	}
	if req.Plan.ActionType == "" {
		return nil, errors.New("recovery: plan has no action")
	}
	action, ok := r.spec.RecoveryAction(req.Plan.ActionType)
	if !ok {
		return nil, fmt.Errorf("recovery: action %q is not in recoveryActionRegistry", req.Plan.ActionType)
	}
	p, ok := r.plugins[action.ID]
	if !ok {
		// Not reachable for an engine built by NewRecovery, which resolves
		// every registered action's plugin or fails. Kept as a fail-closed
		// guard for a Recovery assembled another way: same sentinel as an
		// unresolvable plugin at construction.
		return nil, fmt.Errorf("%w: action %q: plugin %q is not resolved", ErrPluginUnavailable, action.ID, action.Plugin)
	}

	preq := &api.RecoveryPluginRequest{
		Context: api.RecoveryContext{
			Action:  action.ID,
			Node:    r.node,
			Targets: pluginTargets(req.Plan.Targets),
		},
		Parameters: map[string]string{},
	}
	maps.Copy(preq.Parameters, action.Parameters)
	if action.RequireJourneyContext {
		// Fail closed before writing the journey log or calling the plugin:
		// a journey context with nothing to report is a request error.
		failures := latestFailedChecks(req.DetectionHistory)
		if len(failures) == 0 {
			return nil, fmt.Errorf("recovery: action %q requires journey context but there is no failing check in the latest detection run", action.ID)
		}
		preq.Journey = r.journeyContext(req, failures)
	}

	resp, err := p.Execute(ctx, preq)
	if err != nil {
		return nil, fmt.Errorf("recovery: plugin %q for action %q: %w", action.Plugin, action.ID, err)
	}
	if resp == nil {
		return nil, fmt.Errorf("recovery: plugin %q for action %q returned no response", action.Plugin, action.ID)
	}
	res := req.Plan
	res.Targets = append([]Entity(nil), req.Plan.Targets...)
	res.Command = resp.Command
	res.Message = resp.Message
	return &res, nil
}

// pluginTargets converts the planned targets to the plugin's TargetEntity.
func pluginTargets(targets []Entity) []api.TargetEntity {
	out := make([]api.TargetEntity, 0, len(targets))
	for _, e := range targets {
		if e.GPU != nil {
			out = append(out, api.TargetEntity{Kind: api.TargetGPU, UUID: e.GPU.UUID})
		} else {
			out = append(out, api.TargetEntity{Kind: api.TargetNode})
		}
	}
	return out
}

// pluginEntity converts an engine entity to the plugin's Entity.
func pluginEntity(e Entity) api.Entity {
	if e.GPU != nil {
		return api.Entity{GPU: &api.GPURef{UUID: e.GPU.UUID}}
	}
	return api.Entity{Node: &api.NodeRef{}}
}

// journeyContext builds the JourneyContext for an action with
// requireJourneyContext: true: Failures are the FAIL checks of the latest detection
// run in detection order (failures, computed by the caller, never empty),
// Diagnosis is the latest diagnostic run's verdicts projected one-to-one
// with each verdict's category from verdictMappings, ActionsTaken is the
// recovery history in order, and the four histories are written as
// history_journey.json in a per-journey directory under the log dir. Nothing is
// joined, grouped or sorted; every field is a copy. A failed write is logged
// and leaves JourneyLogDir empty.
func (r *Recovery) journeyContext(req RecoveryExecuteRequest, failures []api.FailedCheck) *api.JourneyContext {
	j := &api.JourneyContext{
		JourneyID:    journeyID(req),
		Failures:     failures,
		Diagnosis:    []api.DiagnosedEntity{},
		ActionsTaken: make([]api.ActionTaken, 0, len(req.RecoveryHistory.Runs)),
	}
	if runs := req.DetectionHistory.Runs; len(runs) > 0 {
		j.Attempt = runs[len(runs)-1].Attempt
	}
	if runs := req.DiagnosticHistory.Runs; len(runs) > 0 {
		j.Diagnosis = r.diagnosedEntities(runs[len(runs)-1].Result)
	}
	for _, run := range req.RecoveryHistory.Runs {
		j.ActionsTaken = append(j.ActionsTaken, api.ActionTaken{Attempt: run.Attempt, Action: run.Result.ActionType, Timestamp: run.Timestamp, BootID: run.BootID})
	}
	if !journeyIDPattern.MatchString(j.JourneyID) {
		// The id names the directory; anything but a UUID (empty, "..", a path
		// separator) could land the log outside journey_logs/. Treated as a
		// write failure: warn, no dir, plugin still called.
		r.logger.Warn("journey_id is not a UUID; journey log not written, plugin gets no journey_log_dir", "journey_id", j.JourneyID)
		return j
	}
	dir := filepath.Join(r.logDir, journeyLogsDir, j.JourneyID)
	if err := writeJourneyLog(dir, req); err != nil {
		r.logger.Warn("couldn't write journey log; plugin gets no journey_log_dir", "dir", dir, "err", err)
	} else {
		j.JourneyLogDir = dir
	}
	return j
}

// latestFailedChecks is failedChecks of the latest detection run, or empty
// when the history has no run.
func latestFailedChecks(h DetectionHistory) []api.FailedCheck {
	if len(h.Runs) == 0 {
		return []api.FailedCheck{}
	}
	return failedChecks(h.Runs[len(h.Runs)-1].Result)
}

// failedChecks projects a detection result to the plugin's FailedCheck list:
// every check with Result == FAIL, walking Tests in order and each test's
// Checks in order, copied (Entity, CheckID, Values, Messages). PASS and
// NO_RESULT checks are left out. Never nil.
func failedChecks(det DetectionResult) []api.FailedCheck {
	out := []api.FailedCheck{}
	for _, t := range det.Tests {
		for _, c := range t.Checks {
			if c.Result != CheckFail {
				continue
			}
			fc := api.FailedCheck{CheckID: c.CheckID, Entity: pluginEntity(c.Entity)}
			// Deep-copies containers so the plugin request never aliases caller histories.
			if c.Values != nil {
				fc.Values = cloneAnyMap(c.Values)
			}
			if c.Messages != nil {
				fc.Messages = append([]string(nil), c.Messages...)
			}
			out = append(out, fc)
		}
	}
	return out
}

// diagnosedEntities projects a diagnostic result to the plugin's Diagnosis
// list, one DiagnosedEntity per verdict in diagnosis order, each verdict id
// carrying verdictMappings[id].category when that mapping exists and sets
// one ("" otherwise). No lookup into the detection, no grouping. A verdict
// with no failing check (which Diagnostic never emits) is left out: the wire
// contract requires at least one verdict per entry.
func (r *Recovery) diagnosedEntities(diag DiagnosticResult) []api.DiagnosedEntity {
	out := make([]api.DiagnosedEntity, 0, len(diag.Verdicts))
	for _, v := range diag.Verdicts {
		if len(v.Failures) == 0 {
			continue
		}
		d := api.DiagnosedEntity{Entity: pluginEntity(v.Target), Verdicts: make([]api.Verdict, 0, len(v.Failures))}
		for _, id := range v.Failures {
			pv := api.Verdict{ID: id}
			if vm, ok := r.spec.VerdictMapping(id); ok {
				pv.Category = vm.Category
			}
			d.Verdicts = append(d.Verdicts, pv)
		}
		out = append(out, d)
	}
	return out
}

// journeyID is the journey_id of the request's histories: the first non-empty
// one, in stage order.
func journeyID(req RecoveryExecuteRequest) string {
	for _, id := range []string{req.DetectionHistory.JourneyID, req.DiagnosticHistory.JourneyID, req.RecoveryHistory.JourneyID, req.ValidationHistory.JourneyID} {
		if id != "" {
			return id
		}
	}
	return ""
}

// writeJourneyLog writes the request's four histories to
// <journeyDir>/history_journey.json as one JourneyLog document, overwriting
// what is there. It creates <log-dir> (and any missing parents),
// journey_logs/, and <journey_id>/ with mode 0700 as needed; existing
// directories are left with their permissions unchanged. A <log-dir> (or
// parent) that cannot be created or is not a directory, or an existing
// journey_logs/ or <journey_id>/ that is not a real directory (a symlink
// included), is a write failure. It never deletes anything and never touches
// the state dir.
func writeJourneyLog(journeyDir string, req RecoveryExecuteRequest) error {
	logsDir := filepath.Dir(journeyDir) // <log-dir>/journey_logs
	logDir := filepath.Dir(logsDir)     // <log-dir>
	if err := os.MkdirAll(logDir, 0o700); err != nil {
		return fmt.Errorf("log dir: %w", err)
	}
	for _, d := range []string{logsDir, journeyDir} {
		if err := os.Mkdir(d, 0o700); err != nil {
			if !os.IsExist(err) {
				return err
			}
			// Lstat, so a planted symlink can't send the journey log outside
			// the log dir.
			info, err := os.Lstat(d)
			if err != nil {
				return err
			}
			if !info.IsDir() {
				return fmt.Errorf("%s is not a directory", d)
			}
		}
	}
	b, err := json.MarshalIndent(JourneyLog{
		Detection:  req.DetectionHistory,
		Diagnostic: req.DiagnosticHistory,
		Recovery:   req.RecoveryHistory,
		Validation: req.ValidationHistory,
	}, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding journey log: %w", err)
	}
	return writeFileAtomic(filepath.Join(journeyDir, historyJourneyFile), append(b, '\n'))
}

func cloneAnyMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = cloneAnyValue(v)
	}
	return out
}

func cloneAnyValue(v any) any {
	switch tv := v.(type) {
	case map[string]any:
		return cloneAnyMap(tv)
	case []any:
		if tv == nil {
			return []any(nil)
		}
		out := make([]any, len(tv))
		for i, elem := range tv {
			out[i] = cloneAnyValue(elem)
		}
		return out
	default:
		return v
	}
}
