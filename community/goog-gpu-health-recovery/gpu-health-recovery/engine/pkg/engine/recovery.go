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
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/internal/plugin/runner"
	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/plugin/api"
)

// DefaultLogDir is where Execute writes journey logs for actions with
// requireJourneyContext: true, as
// <log-dir>/journey_logs/<journey_id>/history_journey.json. It is a log
// location, not state: the orchestrator never reads, archives or locks it, and
// the engine never deletes from it.
const DefaultLogDir = "/var/log/gpu-health-recovery"

// Recovery error sentinels. Callers test them with errors.Is; the wrapped
// error text carries the details (verdicts, actions already taken).
var (
	// ErrLadderExhausted means the spec and input are valid but every
	// applicable recovery step was already taken in this journey, so Plan has
	// nothing left to recommend. The Orchestrator exits with this error; it
	// never reaches Execute or Validation.
	ErrLadderExhausted = errors.New("recovery ladder exhausted")
	// ErrInvalidSpec means the spec given to NewRecovery is nil or its
	// recovery sections break an invariant Recovery relies on: an empty
	// recoveryActionRegistry, an action with an empty or duplicate id, an
	// empty plugin, a bad applicableEntity, lifecycle or priority, two actions sharing a
	// priority, an empty verdictMappings, a mapping with an empty or duplicate
	// verdict, or a ladder that is empty, repeats a step, or names an
	// unregistered action. Recovery defines and runs these checks itself (see
	// ValidateRecoverySpec); the spec loader reuses them so a shipped spec
	// fails at load, but Recovery does not depend on that. Execute also
	// returns it for a zero-value Recovery that was not built by NewRecovery.
	ErrInvalidSpec = errors.New("invalid recovery spec")
	// ErrPluginUnavailable means the plugin of a registered action is not
	// available: missing or unusable under pluginDir (no executable regular
	// file <plugin_dir>/<name>), or pluginDir is empty. NewRecovery returns
	// it when any registered action cannot be resolved, as one error naming
	// every such action and plugin in registry order.
	ErrPluginUnavailable = errors.New("recovery plugin unavailable")
)

// Recovery is the stage engine that plans and recommends recovery actions.
// It reads verdictMappings and recoveryActionRegistry from the spec and never
// hard-codes action IDs or plugin names.
type Recovery struct {
	spec *HealthRecoverySpec
	// pluginDir and pluginTimeout configure the directory resolver NewRecovery
	// builds to resolve recoveryActionRegistry entries (plugin name and args).
	pluginDir     string
	pluginTimeout time.Duration
	// plugins holds the resolved plugin of every action in
	// recoveryActionRegistry, keyed by action id: the unit of resolution is
	// the action (plugin name plus args), so two actions sharing a binary
	// with different args are two entries. NewRecovery fills it and fails if
	// any is missing, so Execute never resolves at run time.
	plugins map[string]api.RecoveryPlugin
	logDir  string
	node    api.NodeIdentity
	logger  *slog.Logger
}

// RecoveryOption configures a Recovery engine beyond the spec.
type RecoveryOption interface {
	applyRecovery(*Recovery)
}

type recoveryOptionFunc func(*Recovery)

func (f recoveryOptionFunc) applyRecovery(r *Recovery) { f(r) }

// LoggerOption configures the logger used by an engine. It implements
// RecoveryOption and allows future engines in this package to share WithLogger
// without a symbol collision.
type LoggerOption struct {
	logger *slog.Logger
}

func (o LoggerOption) applyRecovery(r *Recovery) {
	if o.logger != nil {
		r.logger = o.logger
	}
}

// WithLogDir overrides DefaultLogDir, for example with a temporary directory
// in tests. It must be separate from the orchestrator's state directory.
func WithLogDir(dir string) RecoveryOption {
	return recoveryOptionFunc(func(r *Recovery) { r.logDir = dir })
}

// WithNodeIdentity sets the node identity Execute puts in every plugin
// request's RecoveryContext.
func WithNodeIdentity(node api.NodeIdentity) RecoveryOption {
	return recoveryOptionFunc(func(r *Recovery) { r.node = node })
}

// WithPluginTimeout sets the timeout applied to each recovery plugin process
// execution. Zero uses runner.DefaultTimeout.
func WithPluginTimeout(d time.Duration) RecoveryOption {
	return recoveryOptionFunc(func(r *Recovery) { r.pluginTimeout = d })
}

// WithLogger sets the logger Execute uses for warnings, such as a journey
// log that could not be written. Nil discards them.
func WithLogger(logger *slog.Logger) LoggerOption {
	return LoggerOption{logger: logger}
}

// NewRecovery returns a Recovery engine that plans and executes from spec
// with the plugins found under pluginDir, or an error if it could not run:
// ErrInvalidSpec when spec is nil or fails ValidateRecoverySpec,
// ErrPluginUnavailable when the plugin of a registered action cannot be
// resolved. Recovery checks its own inputs here rather than relying on the
// spec loader or the caller, so a Recovery that was constructed can Plan and
// can Execute every registered action.
//
// pluginDir is required: the plugin check always runs, and there is no
// engine without plugins. NewRecovery resolves the plugin of every
// recoveryActionRegistry entry, in registry order, to an executable regular
// file <pluginDir>/<plugin> and keeps the results in a table keyed by action
// id. It does not stop at the first failure: it tries every entry and
// returns one ErrPluginUnavailable naming every action and plugin that did
// not resolve, so a misconfigured node is reported in full before a journey
// starts. An empty pluginDir fails the same way. No plugin is run.
func NewRecovery(spec *HealthRecoverySpec, pluginDir string, opts ...RecoveryOption) (*Recovery, error) {
	r := &Recovery{spec: spec, pluginDir: pluginDir, logDir: DefaultLogDir, logger: slog.New(slog.DiscardHandler)}
	for _, opt := range opts {
		if opt != nil {
			opt.applyRecovery(r)
		}
	}
	if spec == nil {
		return nil, fmt.Errorf("%w: spec is not set", ErrInvalidSpec)
	}
	if err := ValidateRecoverySpec(spec); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidSpec, err)
	}
	resolver := &runner.RecoveryPluginDirResolver{Dir: pluginDir, Timeout: r.pluginTimeout, Logger: r.logger}
	r.plugins = make(map[string]api.RecoveryPlugin, len(spec.RecoveryActionRegistry))
	var failed []string
	for _, a := range spec.RecoveryActionRegistry {
		p, err := resolver.Resolve(api.RecoveryPluginRef{Name: a.Plugin, Args: a.Args})
		if err != nil {
			failed = append(failed, fmt.Sprintf("action %q: plugin %q: %v", a.ID, a.Plugin, err))
			continue
		}
		r.plugins[a.ID] = p
	}
	if len(failed) > 0 {
		return nil, fmt.Errorf("%w: %s", ErrPluginUnavailable, strings.Join(failed, "; "))
	}
	return r, nil
}

// ValidateRecoverySpec checks the spec sections Recovery reads:
// recoveryActionRegistry (non-empty; every action has a non-empty id and
// plugin, a priority >= 0 unique in the registry, and a known applicableEntity and
// lifecycle) and verdictMappings (non-empty; every ladder is non-empty, lists
// each registered action at most once, and names only registered actions).
// It is Recovery's definition of a usable spec; NewRecovery runs it and the
// spec loader reuses it. It does not read or build anything on the spec.
func ValidateRecoverySpec(s *HealthRecoverySpec) error {
	if s == nil {
		return errors.New("spec is nil")
	}
	actions, err := validateRecoveryActions(s.RecoveryActionRegistry)
	if err != nil {
		return err
	}
	return validateVerdictMappings(s.VerdictMappings, actions)
}

func validateRecoveryActions(registry []RecoveryActionSpec) (map[string]bool, error) {
	if len(registry) == 0 {
		return nil, errors.New("recoveryActionRegistry must not be empty")
	}
	actions := make(map[string]bool, len(registry))
	priorities := make(map[int]string, len(registry))
	for i, a := range registry {
		if a.ID == "" {
			return nil, fmt.Errorf("recoveryActionRegistry[%d].id must not be empty", i)
		}
		if actions[a.ID] {
			return nil, fmt.Errorf("duplicate recoveryActionRegistry id %q", a.ID)
		}
		if a.Plugin == "" {
			return nil, fmt.Errorf("recoveryActionRegistry[%q].plugin must not be empty", a.ID)
		}
		if !isPluginName(a.Plugin) {
			return nil, fmt.Errorf("recoveryActionRegistry[%q].plugin %q must be a plugin name, not a path", a.ID, a.Plugin)
		}
		if a.Priority < 0 {
			return nil, fmt.Errorf("recoveryActionRegistry[%q].priority = %d, must be >= 0", a.ID, a.Priority)
		}
		if !isValidActionScope(a.ApplicableEntity) {
			return nil, fmt.Errorf("recoveryActionRegistry[%q] has invalid applicableEntity %q", a.ID, a.ApplicableEntity)
		}
		if !isValidActionLifecycle(a.Lifecycle) {
			return nil, fmt.Errorf("recoveryActionRegistry[%q] has invalid lifecycle %q", a.ID, a.Lifecycle)
		}
		if prev, dup := priorities[a.Priority]; dup {
			return nil, fmt.Errorf("duplicate recoveryActionRegistry priority %d (%q and %q)", a.Priority, prev, a.ID)
		}
		actions[a.ID] = true
		priorities[a.Priority] = a.ID
	}
	return actions, nil
}

func validateVerdictMappings(mappings []VerdictMapping, actions map[string]bool) error {
	if len(mappings) == 0 {
		return errors.New("verdictMappings must not be empty")
	}
	verdicts := make(map[string]bool, len(mappings))
	for i, m := range mappings {
		if m.Verdict == "" {
			return fmt.Errorf("verdictMappings[%d].verdict must not be empty", i)
		}
		if verdicts[m.Verdict] {
			return fmt.Errorf("duplicate verdictMappings verdict %q", m.Verdict)
		}
		verdicts[m.Verdict] = true
		if len(m.RecoveryActions) == 0 {
			return fmt.Errorf("verdictMappings[%q].recoveryActions must not be empty (omit the verdict instead)", m.Verdict)
		}
		seen := make(map[string]bool, len(m.RecoveryActions))
		for _, id := range m.RecoveryActions {
			if !actions[id] {
				return fmt.Errorf("verdictMappings[%q] references unknown recoveryAction %q", m.Verdict, id)
			}
			if seen[id] {
				return fmt.Errorf("verdictMappings[%q] lists duplicate recoveryAction %q", m.Verdict, id)
			}
			seen[id] = true
		}
	}
	return nil
}

// Plan selects the highest-priority untried recovery action across failing
// entities and reports the outcome implied by that action's lifecycle. It
// returns ErrLadderExhausted when no untried step remains and a plain error
// for an invalid request (no diagnosis, cancelled context). Plan never sets
// Command.
func (r *Recovery) Plan(ctx context.Context, req RecoveryPlanRequest) (*RecoveryResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r == nil {
		return nil, errors.New("recovery: engine is nil")
	}
	if r.spec == nil {
		return nil, ErrInvalidSpec
	}
	latest, err := latestDiagnosis(req.DiagnosticHistory)
	if err != nil {
		return nil, err
	}
	taken := takenActions(req.RecoveryHistory, r.spec, r.logger)
	entities, err := mergeWithHistory(latest, taken, r.spec)
	if err != nil {
		return nil, err
	}
	plans := mergeWithinEntity(entities, r.spec)
	action, err := selectCrossEntity(plans, taken, r.spec)
	if err != nil {
		return nil, err
	}
	chosen, _ := r.spec.RecoveryAction(action) // registered: ValidateRecoverySpec checked every ladder step.
	return &RecoveryResult{
		Outcome:    outcomeFor(chosen),
		ActionType: action,
		// Every currently supported action is node-scoped, so the node is the only
		// target even when the failing checks are attributed to GPUs.
		Targets: []Entity{{Node: &NodeRef{}}},
	}, nil
}

// isPluginName reports whether name is a bare plugin name: the resolver joins
// it under the plugin directory and the result is executed, so a path
// separator or a dot segment would escape that directory.
func isPluginName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, `/\`)
}
