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
	"io/fs"
	"math"
	"path/filepath"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestLoadSpec_MissingFile(t *testing.T) {
	_, err := LoadSpec(filepath.Join(t.TempDir(), "missing.yaml"))
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("LoadSpec(missing) error = %v, want fs.ErrNotExist", err)
	}
}

func TestNilAndStructLiteralSpecLookups(t *testing.T) {
	var nilSpec *HealthRecoverySpec
	if got, ok := nilSpec.RecoveryAction("reboot-os"); ok {
		t.Errorf("nilSpec.RecoveryAction() = (%+v, true), want (_, false)", got)
	}
	if got, ok := nilSpec.VerdictMapping("gpu_xid_79"); ok {
		t.Errorf("nilSpec.VerdictMapping() = (%+v, true), want (_, false)", got)
	}
	if got, ok := nilSpec.AttributionRule("gpu_xid_79"); ok {
		t.Errorf("nilSpec.AttributionRule() = (%+v, true), want (_, false)", got)
	}

	wantAction := RecoveryActionSpec{
		ID:               "reboot-os",
		Priority:         2,
		ApplicableEntity: ActionScopeNode,
		Plugin:           "linux-os-reboot-plugin",
		Lifecycle:        LifecycleResumeAfterAction,
	}
	wantVerdict := VerdictMapping{
		Verdict:         "gpu_xid_79",
		RecoveryActions: []string{"reboot-os"},
		ValidationSuite: "passive-suite",
	}
	literalSpec := &HealthRecoverySpec{
		RecoveryActionRegistry: []RecoveryActionSpec{wantAction},
		VerdictMappings:        []VerdictMapping{wantVerdict},
	}

	gotAction, ok := literalSpec.RecoveryAction("reboot-os")
	if !ok {
		t.Fatalf("literalSpec.RecoveryAction(%q) = (_, false), want (_, true)", "reboot-os")
	}
	if diff := cmp.Diff(wantAction, gotAction); diff != "" {
		t.Errorf("literalSpec.RecoveryAction(%q) diff (-want +got):\n%s", "reboot-os", diff)
	}
	if got, ok := literalSpec.RecoveryAction("unknown"); ok {
		t.Errorf("literalSpec.RecoveryAction(\"unknown\") = (%+v, true), want (_, false)", got)
	}

	gotVerdict, ok := literalSpec.VerdictMapping("gpu_xid_79")
	if !ok {
		t.Fatalf("literalSpec.VerdictMapping(\"gpu_xid_79\") = (_, false), want (_, true)")
	}
	if diff := cmp.Diff(wantVerdict, gotVerdict); diff != "" {
		t.Errorf("literalSpec.VerdictMapping(\"gpu_xid_79\") diff (-want +got):\n%s", diff)
	}
	if got, ok := literalSpec.VerdictMapping("unknown"); ok {
		t.Errorf("literalSpec.VerdictMapping(\"unknown\") = (%+v, true), want (_, false)", got)
	}
}

// TestShippedSpec_Checks checks the shipped testRegistry and attributionRules:
// their sizes, that every check has an attribution rule whose verdict has a
// verdict mapping, and that Detection accepts them on both platforms.
func TestParseSpecAllSectionsAndOpenFields(t *testing.T) {
	yamlWithAllSections := `
apiVersion: healthrecovery.cloud.google.com/v1alpha1
kind: HealthRecoverySpec
metadata:
  name: scoped-loader-test
  specVersion: 1
  targetPlatform: [gb200]
testRegistry:
  - id: dsx-hv-passive-check
    plugin: nvhv-check-runner
    args: [check]
    intrusiveness: PASSIVE
    timeoutSec: 30
    checks:
      - id: gpu_xid_79
        emittedValues: [{name: xid_counts, type: "map<string,integer>"}]
        criteria:
          - id: crit_gpu_xid_79
            signal: xid_counts
            key: "79"
            operator: EQUAL
            valueByPlatform:
              - {platform: gb200, value: 0}
testSuites:
  - id: passive-suite
    tests: [dsx-hv-passive-check]
attributionRules:
  - checkId: gpu_xid_79
    verdict: gpu_xid_79
  - checkId: gpu_xid_13_count
    verdict: gpu_xid_13
  - checkId: gpu_xid_79_fatal
    verdict: gpu_xid_79
  - checkId: cpu_count
    verdict: cpu_count
recoveryActionRegistry:
  - id: reboot-os
    priority: 2
    applicableEntity: NODE
    plugin: linux-os-reboot-plugin
    lifecycle: RESUME_AFTER_ACTION
    parameters:
      reboot_mode: graceful
  - id: in-place-gpu-reset
    priority: 3
    applicableEntity: GPU
    plugin: in-place-gpu-reset-plugin
    lifecycle: RESUME_AFTER_ACTION
  - id: escalate-to-support
    priority: 1
    applicableEntity: NODE
    plugin: escalation-formatter
    args: ["format", "--verbose"]
    lifecycle: TERMINAL_ESCALATION
    requireJourneyContext: true
verdictMappings:
  - verdict: gpu_xid_79
    category: SILENT_DATA_CORRUPTION
    recoveryActions: [reboot-os]
    validationSuite: passive-suite
  - verdict: gpu_xid_13
    recoveryActions: [in-place-gpu-reset]
    validationSuite: passive-suite
`
	spec, err := ParseSpec([]byte(yamlWithAllSections))
	if err != nil {
		t.Fatalf("ParseSpec() with every section unexpected error: %v", err)
	}
	if spec.Metadata.SpecVersion != 1 {
		t.Errorf("ParseSpec().Metadata.SpecVersion = %d, want 1", spec.Metadata.SpecVersion)
	}
	wantTests := []TestSpec{{
		ID:            "dsx-hv-passive-check",
		Plugin:        "nvhv-check-runner",
		Args:          []string{"check"},
		Intrusiveness: "PASSIVE",
		TimeoutSec:    intPtr(30),
		Checks: []CheckSpec{{
			ID:            "gpu_xid_79",
			EmittedValues: []SignalSpec{{Name: "xid_counts", Type: "map<string,integer>"}},
			Criteria: []CriterionSpec{{
				ID:              "crit_gpu_xid_79",
				Signal:          "xid_counts",
				Key:             "79",
				Operator:        OpEqual,
				ValueByPlatform: []PlatformValue{{Platform: "gb200", Value: 0}},
			}},
		}},
	}}
	if diff := cmp.Diff(wantTests, spec.TestRegistry); diff != "" {
		t.Errorf("ParseSpec().TestRegistry diff (-want +got):\n%s", diff)
	}
	assertParsedAttributionRules(t, spec)
	assertParsedRecoveryActions(t, spec)
	assertParsedVerdictMappings(t, spec)
}

func assertParsedAttributionRules(t *testing.T, spec *HealthRecoverySpec) {
	t.Helper()
	wantRules := []AttributionRule{
		{CheckID: "gpu_xid_79", Verdict: "gpu_xid_79"},
		{CheckID: "gpu_xid_13_count", Verdict: "gpu_xid_13"},
		{CheckID: "gpu_xid_79_fatal", Verdict: "gpu_xid_79"}, // Shares a verdict.
		{CheckID: "cpu_count", Verdict: "cpu_count"},         // Verdict not in verdictMappings.
	}
	if diff := cmp.Diff(wantRules, spec.AttributionRules); diff != "" {
		t.Errorf("ParseSpec().AttributionRules diff (-want +got):\n%s", diff)
	}
	for _, want := range wantRules {
		got, ok := spec.AttributionRule(want.CheckID)
		if !ok || got != want {
			t.Errorf("spec.AttributionRule(%q) = (%+v, %t), want (%+v, true)", want.CheckID, got, ok, want)
		}
	}
	// The lookup is by check ID, never by verdict name.
	for _, unmapped := range []string{"gpu_xid_13", "unknown", ""} {
		if got, ok := spec.AttributionRule(unmapped); ok {
			t.Errorf("spec.AttributionRule(%q) = (%+v, true), want (_, false)", unmapped, got)
		}
	}
}

func assertParsedRecoveryActions(t *testing.T, spec *HealthRecoverySpec) {
	t.Helper()
	act, ok := spec.RecoveryAction("reboot-os")
	if !ok {
		t.Fatalf("spec.RecoveryAction(\"reboot-os\") = (_, false), want (_, true)")
	}
	if got := act.Parameters["reboot_mode"]; got != "graceful" {
		t.Errorf("act.Parameters[\"reboot_mode\"] = %q, want \"graceful\"", got)
	}
	gpuAct, ok := spec.RecoveryAction("in-place-gpu-reset")
	if !ok {
		t.Fatalf("spec.RecoveryAction(\"in-place-gpu-reset\") = (_, false), want (_, true)")
	}
	if gpuAct.ApplicableEntity != ActionScopeGPU {
		t.Errorf("gpuAct.ApplicableEntity = %q, want %q", gpuAct.ApplicableEntity, ActionScopeGPU)
	}
	if gpuAct.Lifecycle != LifecycleResumeAfterAction {
		t.Errorf("gpuAct.Lifecycle = %q, want %q", gpuAct.Lifecycle, LifecycleResumeAfterAction)
	}
	if gpuAct.RequireJourneyContext {
		t.Errorf("gpuAct.RequireJourneyContext = true, want false when requireJourneyContext is omitted")
	}
	if len(gpuAct.Args) != 0 {
		t.Errorf("gpuAct.Args = %q, want none when args is omitted", gpuAct.Args)
	}
	escAct, ok := spec.RecoveryAction("escalate-to-support")
	if !ok {
		t.Fatalf("spec.RecoveryAction(\"escalate-to-support\") = (_, false), want (_, true)")
	}
	if !escAct.RequireJourneyContext {
		t.Errorf("escAct.RequireJourneyContext = false, want true")
	}
	if diff := cmp.Diff([]string{"format", "--verbose"}, escAct.Args); diff != "" {
		t.Errorf("escAct.Args diff (-want +got):\n%s", diff)
	}
}

func assertParsedVerdictMappings(t *testing.T, spec *HealthRecoverySpec) {
	t.Helper()
	vm, ok := spec.VerdictMapping("gpu_xid_79")
	if !ok {
		t.Fatalf("spec.VerdictMapping(\"gpu_xid_79\") = (_, false), want (_, true)")
	}
	if vm.Category != "SILENT_DATA_CORRUPTION" {
		t.Errorf("vm.Category = %q, want \"SILENT_DATA_CORRUPTION\"", vm.Category)
	}
	// A verdict without a category is still a complete mapping: ladder and
	// validationSuite are required, category is not.
	noCategory, ok := spec.VerdictMapping("gpu_xid_13")
	if !ok {
		t.Fatalf("spec.VerdictMapping(\"gpu_xid_13\") = (_, false), want (_, true)")
	}
	if noCategory.Category != "" {
		t.Errorf("noCategory.Category = %q, want empty", noCategory.Category)
	}
	if got := noCategory.RecoveryActions; len(got) != 1 || got[0] != "in-place-gpu-reset" {
		t.Errorf("noCategory.RecoveryActions = %v, want [in-place-gpu-reset]", got)
	}
}

// TestParseSpecAcceptsLaterSpecVersions checks that a spec release can raise
// metadata.specVersion without an engine change.
func TestParseSpecAcceptsLaterSpecVersions(t *testing.T) {
	const specFormat = `
apiVersion: healthrecovery.cloud.google.com/v1alpha1
kind: HealthRecoverySpec
metadata:
  name: test-spec
  specVersion: %d
recoveryActionRegistry:
  - id: reboot-os
    priority: 2
    applicableEntity: NODE
    plugin: reboot-os-plugin
    lifecycle: RESUME_AFTER_ACTION
verdictMappings:
  - verdict: gpu_xid_79
    recoveryActions: [reboot-os]
    validationSuite: passive-suite
`
	for _, version := range []uint32{SupportedSpecVersion, 2, 3, math.MaxUint32} {
		spec, err := ParseSpec([]byte(fmt.Sprintf(specFormat, version)))
		if err != nil {
			t.Errorf("ParseSpec(specVersion %d) = %v, want no error", version, err)
			continue
		}
		if got := spec.Metadata.SpecVersion; got != version {
			t.Errorf("ParseSpec(specVersion %d).Metadata.SpecVersion = %d, want %d", version, got, version)
		}
	}
}

func TestParseSpecValidationErrors(t *testing.T) {
	baseHeader := `
apiVersion: healthrecovery.cloud.google.com/v1alpha1
kind: HealthRecoverySpec
metadata:
  name: test-spec
  specVersion: 1
`
	validActions := `
recoveryActionRegistry:
  - id: reboot-os
    priority: 2
    applicableEntity: NODE
    plugin: reboot-os-plugin
    lifecycle: RESUME_AFTER_ACTION
`
	validVerdicts := `
verdictMappings:
  - verdict: gpu_xid_79
    recoveryActions: [reboot-os]
    validationSuite: passive-suite
`
	if _, err := ParseSpec([]byte(baseHeader + validActions + validVerdicts)); err != nil {
		t.Fatalf("ParseSpec(baseline valid spec) unexpected error: %v", err)
	}

	tests := []struct {
		name string
		yaml string
	}{
		{
			name: "empty_input",
			yaml: "   \n\t  ",
		},
		{
			name: "multiple_yaml_documents",
			yaml: baseHeader + validActions + validVerdicts + "---\napiVersion: v2\n",
		},
		{
			name: "invalid_api_version",
			yaml: "apiVersion: wrong/v1\nkind: HealthRecoverySpec\nmetadata:\n  name: s\n  specVersion: 1\n" + validActions + validVerdicts,
		},
		{
			name: "invalid_kind",
			yaml: "apiVersion: healthrecovery.cloud.google.com/v1alpha1\nkind: WrongKind\nmetadata:\n  name: s\n  specVersion: 1\n" + validActions + validVerdicts,
		},
		{
			name: "missing_metadata_name",
			yaml: "apiVersion: healthrecovery.cloud.google.com/v1alpha1\nkind: HealthRecoverySpec\nmetadata:\n  specVersion: 1\n" + validActions + validVerdicts,
		},
		{
			name: "missing_spec_version",
			yaml: "apiVersion: healthrecovery.cloud.google.com/v1alpha1\nkind: HealthRecoverySpec\nmetadata:\n  name: s\n" + validActions + validVerdicts,
		},
		{
			name: "spec_version_zero",
			yaml: "apiVersion: healthrecovery.cloud.google.com/v1alpha1\nkind: HealthRecoverySpec\nmetadata:\n  name: s\n  specVersion: 0\n" + validActions + validVerdicts,
		},
		{
			name: "unknown_top_level_field",
			yaml: baseHeader + "verdictMapping: []\n" + validActions + validVerdicts,
		},
		{
			// The old placeholder section; criteria now live under each check.
			name: "test_criteria_section",
			yaml: baseHeader + "testCriteria: []\n" + validActions + validVerdicts,
		},
		{
			name: "unknown_nested_field_in_test_registry",
			yaml: baseHeader + `
testRegistry:
  - id: t
    plugin: p
    timeout: 5
` + validActions + validVerdicts,
		},
		{
			name: "attribution_rules_not_a_list",
			yaml: baseHeader + "attributionRules:\n  actionOrder: [reboot-os]\n" + validActions + validVerdicts,
		},
		{
			name: "empty_attribution_rule_check_id",
			yaml: baseHeader + `
attributionRules:
  - checkId: ""
    verdict: gpu_xid_79
` + validActions + validVerdicts,
		},
		{
			name: "empty_attribution_rule_verdict",
			yaml: baseHeader + `
attributionRules:
  - checkId: gpu_xid_79
    verdict: ""
` + validActions + validVerdicts,
		},
		{
			name: "duplicate_attribution_rule_check_id",
			yaml: baseHeader + `
attributionRules:
  - checkId: gpu_xid_79
    verdict: gpu_xid_79
  - checkId: gpu_xid_79
    verdict: gpu_xid_79
` + validActions + validVerdicts,
		},
		{
			name: "unknown_nested_field_in_attribution_rule",
			yaml: baseHeader + `
attributionRules:
  - checkId: gpu_xid_79
    verdict: gpu_xid_79
    priority: 1
` + validActions + validVerdicts,
		},
		{
			name: "empty_action_registry",
			yaml: baseHeader + validVerdicts,
		},
		{
			name: "empty_action_id",
			yaml: baseHeader + `
recoveryActionRegistry:
  - id: ""
    priority: 1
    applicableEntity: NODE
    plugin: some-plugin
    lifecycle: RESUME_AFTER_ACTION
` + validVerdicts,
		},
		{
			name: "missing_action_plugin",
			yaml: baseHeader + `
recoveryActionRegistry:
  - id: reboot-os
    priority: 2
    applicableEntity: NODE
    lifecycle: RESUME_AFTER_ACTION
` + validVerdicts,
		},
		{
			name: "duplicate_action_id",
			yaml: baseHeader + validActions + `
  - id: reboot-os
    priority: 3
    applicableEntity: NODE
    plugin: reboot-os-plugin
    lifecycle: RESUME_AFTER_ACTION
` + validVerdicts,
		},
		{
			name: "duplicate_action_priority",
			yaml: baseHeader + validActions + `
  - id: report-faulty-host
    priority: 2
    applicableEntity: NODE
    plugin: report-faulty-host-plugin
    lifecycle: TERMINAL_ESCALATION
` + validVerdicts,
		},
		{
			name: "negative_priority",
			yaml: baseHeader + `
recoveryActionRegistry:
  - id: reboot-os
    priority: -1
    applicableEntity: NODE
    plugin: reboot-os-plugin
    lifecycle: RESUME_AFTER_ACTION
` + validVerdicts,
		},
		{
			name: "invalid_action_scope",
			yaml: baseHeader + `
recoveryActionRegistry:
  - id: reboot-os
    priority: 1
    applicableEntity: HOST
    plugin: reboot-os-plugin
    lifecycle: RESUME_AFTER_ACTION
` + validVerdicts,
		},
		{
			name: "invalid_action_lifecycle",
			yaml: baseHeader + `
recoveryActionRegistry:
  - id: reboot-os
    priority: 1
    applicableEntity: NODE
    plugin: reboot-os-plugin
    lifecycle: UNKNOWN_LIFECYCLE
` + validVerdicts,
		},
		{
			name: "empty_verdict_mappings",
			yaml: baseHeader + validActions,
		},
		{
			name: "empty_verdict_id",
			yaml: baseHeader + validActions + `
verdictMappings:
  - verdict: ""
    recoveryActions: []
`,
		},
		{
			name: "duplicate_verdict",
			yaml: baseHeader + validActions + validVerdicts + `
  - verdict: gpu_xid_79
    recoveryActions: []
`,
		},
		{
			name: "empty_recovery_actions_ladder",
			yaml: baseHeader + validActions + `
verdictMappings:
  - verdict: gpu_xid_79
    recoveryActions: []
    validationSuite: passive-suite
`,
		},
		{
			name: "unknown_recovery_action_reference",
			yaml: baseHeader + validActions + `
verdictMappings:
  - verdict: gpu_xid_79
    recoveryActions: [nonexistent-action]
    validationSuite: passive-suite
`,
		},
		{
			name: "duplicate_recovery_action_in_ladder",
			yaml: baseHeader + validActions + `
verdictMappings:
  - verdict: gpu_xid_79
    recoveryActions: [reboot-os, reboot-os]
    validationSuite: passive-suite
`,
		},
		{
			name: "missing_validation_suite_for_actionable_verdict",
			yaml: baseHeader + validActions + `
verdictMappings:
  - verdict: gpu_xid_79
    recoveryActions: [reboot-os]
`,
		},
		{
			name: "validation_suite_not_in_test_suites",
			yaml: baseHeader + `
testSuites:
  - id: passive-suite
    tests: [dsx-hv-passive-check]
` + validActions + `
verdictMappings:
  - verdict: gpu_xid_79
    recoveryActions: [reboot-os]
    validationSuite: pasive-suite
`,
		},
		{
			name: "unknown_nested_field_in_verdict_mapping",
			yaml: baseHeader + validActions + `
verdictMappings:
  - verdict: gpu_xid_79
    recoveryAction: [reboot-os]
    validationSuite: passive-suite
`,
		},
		{
			name: "unknown_nested_field_in_metadata",
			yaml: `
apiVersion: healthrecovery.cloud.google.com/v1alpha1
kind: HealthRecoverySpec
metadata:
  name: test-spec
  specVersion: 1
  unknownField: foo
` + validActions + validVerdicts,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseSpec([]byte(tc.yaml))
			if err == nil {
				t.Fatalf("ParseSpec() = %+v, want error", got)
			}
			t.Logf("ParseSpec() returned expected error: %v", err)
		})
	}
}
