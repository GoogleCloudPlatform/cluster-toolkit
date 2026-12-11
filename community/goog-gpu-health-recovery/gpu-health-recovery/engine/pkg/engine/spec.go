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
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"

	"gopkg.in/yaml.v3"
)

const (
	// SpecAPIVersion is the apiVersion that ParseSpec accepts.
	SpecAPIVersion = "healthrecovery.cloud.google.com/v1alpha1"
	// SpecKind is the kind that ParseSpec accepts.
	SpecKind = "HealthRecoverySpec"
	// SupportedSpecVersion is the lowest metadata.specVersion that ParseSpec
	// accepts. specVersion versions the content of a spec and goes up with each
	// spec release, so any higher value is accepted too; apiVersion and kind
	// identify the format.
	SupportedSpecVersion = 1
)

// ActionScope is the entity kind a recovery action applies to (YAML key
// applicableEntity); it sets Plan.Targets.
type ActionScope string

// ActionScope values.
const (
	ActionScopeNode ActionScope = "NODE"
	ActionScopeGPU  ActionScope = "GPU"
)

// ActionLifecycle is the only recoveryActionRegistry field that decides the
// RecoveryOutcome of a planned action.
type ActionLifecycle string

// ActionLifecycle values.
const (
	// LifecycleResumeAfterAction: the customer runs the action, then runs
	// --resume-after-recovery; the journey stays open (RESUME_AFTER_ACTION).
	LifecycleResumeAfterAction ActionLifecycle = "RESUME_AFTER_ACTION"
	// LifecycleTerminalEscalation: the action hands the node to the cloud
	// provider and no retest follows (TERMINAL_ESCALATION).
	LifecycleTerminalEscalation ActionLifecycle = "TERMINAL_ESCALATION"
)

// SpecMetadata describes document metadata for a HealthRecoverySpec.
type SpecMetadata struct {
	Name           string   `yaml:"name"`
	SpecVersion    uint32   `yaml:"specVersion"`
	TargetPlatform []string `yaml:"targetPlatform,omitempty"`
}

// RecoveryActionSpec defines a remediation action in recoveryActionRegistry.
type RecoveryActionSpec struct {
	ID               string            `yaml:"id"`
	Priority         int               `yaml:"priority"`
	ApplicableEntity ActionScope       `yaml:"applicableEntity"`
	Plugin           string            `yaml:"plugin"`
	Lifecycle        ActionLifecycle   `yaml:"lifecycle"`
	Parameters       map[string]string `yaml:"parameters,omitempty"`
	// Args are the command-line arguments of the plugin binary, in order and
	// without the binary name. They select the plugin when one binary serves
	// several: gce-emergent-maintenance-plugin takes ["execute"] here. The engine never
	// interprets them.
	Args []string `yaml:"args,omitempty"`
	// RequireJourneyContext asks Execute to hand the plugin the journey
	// context (failures, actions taken, and the journey's histories written
	// to one file under the log directory). It is the only per-action switch
	// Execute reads; the engine never branches on plugin name or lifecycle.
	RequireJourneyContext bool `yaml:"requireJourneyContext,omitempty"`
}

// VerdictMapping maps a verdict to its fault category, ordered recovery action
// ladder, and post-recovery validation suite.
type VerdictMapping struct {
	Verdict         string   `yaml:"verdict"`
	Category        string   `yaml:"category,omitempty"`
	RecoveryActions []string `yaml:"recoveryActions"`
	ValidationSuite string   `yaml:"validationSuite,omitempty"`
}

// TestSuite is a named group of tests for Detection to run.
type TestSuite struct {
	ID    string   `yaml:"id"`
	Tests []string `yaml:"tests"` // testRegistry IDs, in run order
}

// TestSpec is one testRegistry entry: a plugin to run and the checks it is
// expected to report.
type TestSpec struct {
	ID string `yaml:"id"`
	// Plugin is the executable name under the plugin directory. It is never
	// a path, ".", or "..".
	Plugin string   `yaml:"plugin"`
	Args   []string `yaml:"args,omitempty"` // passed to the plugin as is
	// Intrusiveness is required; only "PASSIVE" is supported.
	Intrusiveness string `yaml:"intrusiveness"`
	// TimeoutSec is enforced by the engine and never sent to the plugin.
	// Unset means 60 seconds. A set value must be at least 1.
	TimeoutSec *int `yaml:"timeoutSec,omitempty"`
	// Parameters are sent as TestPluginRequest.Params.
	Parameters map[string]string `yaml:"parameters,omitempty"`
	Checks     []CheckSpec       `yaml:"checks"`
}

// CheckSpec is one check a test is expected to report, and the criteria that
// must all hold for it to pass.
type CheckSpec struct {
	ID            string          `yaml:"id"`            // unique across testRegistry
	EmittedValues []SignalSpec    `yaml:"emittedValues"` // required, non-empty
	Criteria      []CriterionSpec `yaml:"criteria"`
}

// SignalSpec describes one value a plugin reports for a check.
type SignalSpec struct {
	Name string `yaml:"name"`
	Type string `yaml:"type"`
	Unit string `yaml:"unit,omitempty"`
}

// CriterionOperator compares a measured value with its limit.
type CriterionOperator string

// CriterionOperator values.
const (
	OpEqual              CriterionOperator = "EQUAL"
	OpNotEqual           CriterionOperator = "NOT_EQUAL"
	OpLessThan           CriterionOperator = "LESS_THAN"
	OpLessThanOrEqual    CriterionOperator = "LESS_THAN_OR_EQUAL"
	OpGreaterThanOrEqual CriterionOperator = "GREATER_THAN_OR_EQUAL"
)

// PlatformValue pairs a target platform name with its threshold value.
type PlatformValue struct {
	Platform string `yaml:"platform"` // e.g., "gb200"
	Value    any    `yaml:"value"`    // number, bool, or string
}

// CriterionSpec is one healthy condition on a measured value: the value
// compared with its limit by Operator must hold.
type CriterionSpec struct {
	ID     string `yaml:"id"`     // required, unique within the check
	Signal string `yaml:"signal"` // an emittedValues[].name of the same check
	// Key is required for map signals and forbidden for other types. An absent
	// key at run time gives NO_RESULT.
	Key      string            `yaml:"key,omitempty"`
	Operator CriterionOperator `yaml:"operator"`
	// Exactly one of Value or ValueByPlatform is set. Value is a number, bool,
	// or string for every platform; ValueByPlatform has one entry per
	// metadata.targetPlatform.
	Value           any             `yaml:"value,omitempty"`
	ValueByPlatform []PlatformValue `yaml:"valueByPlatform,omitempty"`
}

// AttributionRule maps a Detection check ID to a verdict.
type AttributionRule struct {
	CheckID string `yaml:"checkId"` // e.g., "gpu_xid_79"
	Verdict string `yaml:"verdict"` // e.g., "gpu_xid_79"
}

// HealthRecoverySpec holds the parsed metadata, testRegistry, testSuites,
// attributionRules, recoveryActionRegistry, and verdictMappings sections of
// health_recovery_spec.yaml.
type HealthRecoverySpec struct {
	APIVersion             string               `yaml:"apiVersion"`
	Kind                   string               `yaml:"kind"`
	Metadata               SpecMetadata         `yaml:"metadata"`
	TestRegistry           []TestSpec           `yaml:"testRegistry,omitempty"`
	TestSuites             []TestSuite          `yaml:"testSuites,omitempty"`
	AttributionRules       []AttributionRule    `yaml:"attributionRules,omitempty"`
	RecoveryActionRegistry []RecoveryActionSpec `yaml:"recoveryActionRegistry"`
	VerdictMappings        []VerdictMapping     `yaml:"verdictMappings"`

	rulesByCheckID map[string]AttributionRule
	actionsByID    map[string]RecoveryActionSpec
	verdictsByID   map[string]VerdictMapping
}

// LoadSpec reads and parses a HealthRecoverySpec from the YAML file at path.
// The caller decides which file to load; the shipped default lives in
// spec/config/health_recovery_spec.yaml.
func LoadSpec(path string) (*HealthRecoverySpec, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading spec: %w", err)
	}
	return ParseSpec(data)
}

// ParseSpec parses and validates a HealthRecoverySpec from YAML bytes. Unknown
// top-level or nested fields are rejected. testRegistry and testSuites are
// only decoded here; NewDetection checks them.
func ParseSpec(data []byte) (*HealthRecoverySpec, error) {
	var spec HealthRecoverySpec
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&spec); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("spec is empty")
		}
		return nil, fmt.Errorf("decoding spec: %v", err)
	}
	if err := dec.Decode(new(yaml.Node)); !errors.Is(err, io.EOF) {
		if err != nil {
			return nil, fmt.Errorf("decoding trailing YAML document: %v", err)
		}
		return nil, errors.New("spec must contain a single YAML document")
	}
	if err := spec.Validate(); err != nil {
		return nil, err
	}
	return &spec, nil
}

// AttributionRule returns the rule for checkID (only populated after Validate).
func (s *HealthRecoverySpec) AttributionRule(checkID string) (AttributionRule, bool) {
	if s == nil {
		return AttributionRule{}, false
	}
	r, ok := s.rulesByCheckID[checkID]
	return r, ok
}

// RecoveryAction looks up a registered recovery action by ID.
func (s *HealthRecoverySpec) RecoveryAction(id string) (RecoveryActionSpec, bool) {
	if s == nil {
		return RecoveryActionSpec{}, false
	}
	if s.actionsByID != nil {
		a, ok := s.actionsByID[id]
		return a, ok
	}
	for _, a := range s.RecoveryActionRegistry {
		if a.ID == id {
			return a, true
		}
	}
	return RecoveryActionSpec{}, false
}

// VerdictMapping looks up a verdict mapping by verdict.
func (s *HealthRecoverySpec) VerdictMapping(verdict string) (VerdictMapping, bool) {
	if s == nil {
		return VerdictMapping{}, false
	}
	if s.verdictsByID != nil {
		m, ok := s.verdictsByID[verdict]
		return m, ok
	}
	for _, m := range s.VerdictMappings {
		if m.Verdict == verdict {
			return m, true
		}
	}
	return VerdictMapping{}, false
}

// suiteIDs returns the ID of every test suite in the spec.
func (s *HealthRecoverySpec) suiteIDs() []string {
	ids := make([]string, len(s.TestSuites))
	for i, suite := range s.TestSuites {
		ids[i] = suite.ID
	}
	return ids
}

// Validate checks the document-level invariants of a spec (header fields,
// attribution rules, non-empty and unique IDs in every section,
// validationSuite names a testSuite), delegates the recovery sections to
// ValidateRecoverySpec, which Recovery owns, and builds the lookup index used
// by AttributionRule, RecoveryAction and VerdictMapping. ParseSpec calls it on
// every loaded spec; the orchestrator's New calls it on a spec given in
// memory, and NewRecovery runs ValidateRecoverySpec again on its own. It is
// idempotent.
//
// Every verdictMappings entry must carry a non-empty recoveryActions ladder
// (S4): a verdict with no recovery step must be absent from verdictMappings,
// not listed with an empty ladder.
//
// attributionRules is optional; each rule needs a unique checkId and a verdict
// (not checked against verdictMappings).
func (s *HealthRecoverySpec) Validate() error {
	if err := validateSpecHeader(s); err != nil {
		return err
	}
	rulesByCheckID, err := indexAttributionRules(s.AttributionRules)
	if err != nil {
		return err
	}
	if err := ValidateRecoverySpec(s); err != nil {
		return err
	}
	actionsByID := make(map[string]RecoveryActionSpec, len(s.RecoveryActionRegistry))
	for _, a := range s.RecoveryActionRegistry {
		actionsByID[a.ID] = a
	}
	verdictsByID, err := indexVerdictMappings(s.VerdictMappings, s.suiteIDs())
	if err != nil {
		return err
	}
	s.rulesByCheckID = rulesByCheckID
	s.actionsByID = actionsByID
	s.verdictsByID = verdictsByID
	return nil
}

func validateSpecHeader(s *HealthRecoverySpec) error {
	if s == nil {
		return errors.New("spec is nil")
	}
	if s.APIVersion != SpecAPIVersion {
		return fmt.Errorf("unsupported apiVersion %q, want %q", s.APIVersion, SpecAPIVersion)
	}
	if s.Kind != SpecKind {
		return fmt.Errorf("unsupported kind %q, want %q", s.Kind, SpecKind)
	}
	if s.Metadata.Name == "" {
		return errors.New("metadata.name must not be empty")
	}
	if s.Metadata.SpecVersion < SupportedSpecVersion {
		return fmt.Errorf("unsupported metadata.specVersion %d, want %d or higher", s.Metadata.SpecVersion, SupportedSpecVersion)
	}
	return nil
}

func indexAttributionRules(rules []AttributionRule) (map[string]AttributionRule, error) {
	rulesByCheckID := make(map[string]AttributionRule, len(rules))
	for i, r := range rules {
		if r.CheckID == "" {
			return nil, fmt.Errorf("attributionRules[%d].checkId must not be empty", i)
		}
		if r.Verdict == "" {
			return nil, fmt.Errorf("attributionRules[%q].verdict must not be empty", r.CheckID)
		}
		if _, exists := rulesByCheckID[r.CheckID]; exists {
			return nil, fmt.Errorf("duplicate attributionRules checkId %q", r.CheckID)
		}
		rulesByCheckID[r.CheckID] = r
	}
	return rulesByCheckID, nil
}

func indexVerdictMappings(mappings []VerdictMapping, suiteIDs []string) (map[string]VerdictMapping, error) {
	verdictsByID := make(map[string]VerdictMapping, len(mappings))
	for _, m := range mappings {
		if m.ValidationSuite == "" {
			return nil, fmt.Errorf("verdictMappings[%q].validationSuite must not be empty", m.Verdict)
		}
		if len(suiteIDs) > 0 && !slices.Contains(suiteIDs, m.ValidationSuite) {
			return nil, fmt.Errorf("verdictMappings[%q].validationSuite %q is not in testSuites", m.Verdict, m.ValidationSuite)
		}
		verdictsByID[m.Verdict] = m
	}
	return verdictsByID, nil
}

func isValidActionScope(scope ActionScope) bool {
	switch scope {
	case ActionScopeNode, ActionScopeGPU:
		return true
	default:
		return false
	}
}

func isValidActionLifecycle(lifecycle ActionLifecycle) bool {
	switch lifecycle {
	case LifecycleResumeAfterAction, LifecycleTerminalEscalation:
		return true
	default:
		return false
	}
}
