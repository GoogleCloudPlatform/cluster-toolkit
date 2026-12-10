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
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/internal/plugin/fake"
	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/internal/plugin/runner"
	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/plugin/api"

	"github.com/google/go-cmp/cmp"
)

// The Detection contract tests cover the supported criteria. These cover
// value types that YAML and in-process plugins can produce but the contract
// fixtures don't.

func TestValidateCriterion(t *testing.T) {
	platforms := []string{"gb200", "gb300"}
	perPlatform := []PlatformValue{{Platform: "gb200", Value: 1}, {Platform: "gb300", Value: 2}}
	for _, tc := range []struct {
		name      string
		cr        CriterionSpec
		sigType   string
		platforms []string
		wantErr   bool
	}{
		{name: "int_limit", cr: CriterionSpec{Signal: "s", Operator: OpLessThan, Value: 3}, sigType: "integer"},
		{name: "float_limit", cr: CriterionSpec{Signal: "s", Operator: OpEqual, Value: 1200.5}, sigType: "float"},
		{name: "nan_limit", cr: CriterionSpec{Signal: "s", Operator: OpEqual, Value: math.NaN()}, sigType: "float", wantErr: true},
		{name: "inf_limit", cr: CriterionSpec{Signal: "s", Operator: OpLessThanOrEqual, Value: math.Inf(1)}, sigType: "float", wantErr: true},
		{name: "value_and_empty_value_by_platform", cr: CriterionSpec{Signal: "s", Operator: OpEqual, Value: 3, ValueByPlatform: []PlatformValue{}}, sigType: "integer", wantErr: true},
		{name: "per_platform_strings", cr: CriterionSpec{Signal: "s", Operator: OpEqual, ValueByPlatform: []PlatformValue{{Platform: "gb200", Value: "x"}, {Platform: "gb300", Value: "y"}}}, sigType: "string", platforms: platforms},
		{name: "list_limit", cr: CriterionSpec{Signal: "s", Operator: OpEqual, Value: []any{1}}, sigType: "integer", wantErr: true},
		{name: "value_by_platform_without_target_platforms", cr: CriterionSpec{Signal: "s", Operator: OpEqual, ValueByPlatform: []PlatformValue{{Platform: "gb200", Value: 1}}}, sigType: "integer", wantErr: true},
		{name: "value_by_platform_extra_platform", cr: CriterionSpec{Signal: "s", Operator: OpEqual, ValueByPlatform: []PlatformValue{{Platform: "gb200", Value: 1}, {Platform: "gb300", Value: 2}, {Platform: "h100", Value: 3}}}, sigType: "integer", platforms: platforms, wantErr: true},
		{name: "ordered_per_platform_text", cr: CriterionSpec{Signal: "s", Operator: OpLessThanOrEqual, ValueByPlatform: []PlatformValue{{Platform: "gb200", Value: "a"}, {Platform: "gb300", Value: "b"}}}, sigType: "string", platforms: platforms, wantErr: true},
		{name: "empty_operator", cr: CriterionSpec{Signal: "s", Value: 1}, sigType: "integer", wantErr: true},
		// metadata.targetPlatform is checked only when valueByPlatform reads it.
		{name: "value_ignores_bad_target_platforms", cr: CriterionSpec{Signal: "s", Operator: OpEqual, Value: 1}, sigType: "integer", platforms: []string{"gb200", "", "gb200"}},
		{name: "value_by_platform_empty_target_platform", cr: CriterionSpec{Signal: "s", Operator: OpEqual, ValueByPlatform: perPlatform}, sigType: "integer", platforms: []string{"gb200", "gb300", ""}, wantErr: true},
		{name: "value_by_platform_repeated_target_platform", cr: CriterionSpec{Signal: "s", Operator: OpEqual, ValueByPlatform: perPlatform}, sigType: "integer", platforms: []string{"gb200", "gb300", "gb200"}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateCriterion(tc.cr, tc.sigType, tc.platforms); (err != nil) != tc.wantErr {
				t.Errorf("validateCriterion(%+v, %q, %q) = %v, want error %t", tc.cr, tc.sigType, tc.platforms, err, tc.wantErr)
			}
		})
	}
}

func TestEvaluateCriterion(t *testing.T) {
	values := map[string]any{
		"int":    int64(5),
		"float":  5.0,
		"flag":   true,
		"counts": map[string]any{"79": 2.0},
		"list":   []any{1.0},
	}
	for _, tc := range []struct {
		name    string
		cr      CriterionSpec
		want    bool
		wantErr bool
	}{
		{name: "int_measured_float_limit", cr: CriterionSpec{Signal: "int", Operator: OpEqual, Value: 5.0}, want: true},
		{name: "float_measured_uint_limit", cr: CriterionSpec{Signal: "float", Operator: OpGreaterThanOrEqual, Value: uint64(5)}, want: true},
		{name: "list_signal", cr: CriterionSpec{Signal: "list", Operator: OpEqual, Value: 1}, wantErr: true},
		{name: "map_without_key", cr: CriterionSpec{Signal: "counts", Operator: OpEqual, Value: 0}, wantErr: true},
		{name: "map_key", cr: CriterionSpec{Signal: "counts", Key: "79", Operator: OpLessThanOrEqual, Value: 2}, want: true},
		{name: "missing_map_key", cr: CriterionSpec{Signal: "counts", Key: "31", Operator: OpEqual, Value: 0}, wantErr: true},
		{name: "empty_platform", cr: CriterionSpec{Signal: "float", Operator: OpEqual, ValueByPlatform: []PlatformValue{{Platform: "gb200", Value: 5}}}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := evaluateCriterion(tc.cr, values, "")
			if (err != nil) != tc.wantErr || (err == nil && got != tc.want) {
				t.Errorf("evaluateCriterion(%+v) = (%t, %v), want (%t, error %t)", tc.cr, got, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestResultEntity(t *testing.T) {
	gpu := api.Entity{GPU: &api.GPURef{UUID: "GPU-1"}}
	want := Entity{GPU: &GPURef{UUID: "GPU-1"}}
	if diff := cmp.Diff(want, resultEntity(gpu)); diff != "" {
		t.Errorf("resultEntity(%+v) diff (-want +got):\n%s", gpu, diff)
	}
	node := api.Entity{Node: &api.NodeRef{}}
	if diff := cmp.Diff(Entity{Node: &NodeRef{}}, resultEntity(node)); diff != "" {
		t.Errorf("resultEntity(%+v) diff (-want +got):\n%s", node, diff)
	}
}

func TestNewDetectionRejectsPluginNames(t *testing.T) {
	for _, name := range []string{".", ".."} {
		spec := &HealthRecoverySpec{
			TestRegistry: []TestSpec{{
				ID:            "t",
				Plugin:        name,
				Intrusiveness: "PASSIVE",
				Checks: []CheckSpec{{
					ID:            "c",
					EmittedValues: []SignalSpec{{Name: "s", Type: "integer"}},
					Criteria:      []CriterionSpec{{ID: "cr1", Signal: "s", Operator: OpEqual, Value: 0}},
				}},
			}},
		}
		reg := fake.NewTestPluginRegistry()
		if err := reg.Register(name, &runner.TestExecPlugin{}); err != nil {
			t.Fatalf("Register(%q) = %v", name, err)
		}
		if d, err := NewDetection(spec, "", reg); err == nil {
			t.Errorf("NewDetection(plugin %q) = %v, want an error", name, d)
		}
	}
}

// intPtr returns a pointer to v, for optional spec fields such as timeoutSec.
func intPtr(v int) *int { return &v }

// timeoutTestSpec returns a spec with one valid test, "t", whose plugin is
// "p" and whose timeoutSec is the one given.
func timeoutTestSpec(timeoutSec *int) *HealthRecoverySpec {
	return &HealthRecoverySpec{
		TestRegistry: []TestSpec{{
			ID:            "t",
			Plugin:        "p",
			Intrusiveness: "PASSIVE",
			TimeoutSec:    timeoutSec,
			Checks: []CheckSpec{{
				ID:            "c",
				EmittedValues: []SignalSpec{{Name: "s", Type: "integer"}},
				Criteria:      []CriterionSpec{{ID: "cr1", Signal: "s", Operator: OpEqual, Value: 0}},
			}},
		}},
	}
}

func TestNewDetectionTimeoutSec(t *testing.T) {
	for _, tc := range []struct {
		name       string
		timeoutSec *int
		want       time.Duration
		wantErr    bool
	}{
		{name: "unset", want: 60 * time.Second},
		{name: "30", timeoutSec: intPtr(30), want: 30 * time.Second},
		{name: "zero", timeoutSec: intPtr(0), wantErr: true},
		{name: "negative", timeoutSec: intPtr(-1), wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, err := NewDetection(timeoutTestSpec(tc.timeoutSec), "", fakeTestPlugins(t, "p"))
			if tc.wantErr {
				if d != nil || err == nil || !strings.Contains(err.Error(), "timeoutSec") {
					t.Errorf("NewDetection(timeoutSec %d) = (%v, %v), want no engine and an error about timeoutSec", *tc.timeoutSec, d, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("NewDetection(%s timeoutSec) = %v, want no error", tc.name, err)
			}
			if got := d.tests["t"].timeout; got != tc.want {
				t.Errorf("NewDetection(%s timeoutSec) set a timeout of %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

// TestTimeoutSecFromYAML checks timeoutSec the way a spec file sets it. The
// spec with timeoutSec 1 must load, so the only thing wrong with the other
// one is its timeoutSec of 0. ParseSpec or NewDetection may reject it.
func TestTimeoutSecFromYAML(t *testing.T) {
	const specYAML = `
apiVersion: healthrecovery.cloud.google.com/v1alpha1
kind: HealthRecoverySpec
metadata:
  name: timeout-test
  specVersion: 1
  targetPlatform: [gb200]
testRegistry:
  - id: t
    plugin: p
    intrusiveness: PASSIVE
    timeoutSec: %d
    checks:
      - id: c
        emittedValues: [{name: s, type: integer}]
        criteria: [{id: cr1, signal: s, operator: EQUAL, value: 0}]
testSuites:
  - id: passive-suite
    tests: [t]
recoveryActionRegistry:
  - id: reboot-os
    priority: 2
    applicableEntity: NODE
    plugin: linux-os-reboot-plugin
    lifecycle: RESUME_AFTER_ACTION
verdictMappings:
  - verdict: c
    recoveryActions: [reboot-os]
    validationSuite: passive-suite
`
	load := func(timeoutSec int) (*Detection, error) {
		spec, err := ParseSpec(fmt.Appendf(nil, specYAML, timeoutSec))
		if err != nil {
			return nil, err
		}
		return NewDetection(spec, "gb200", fakeTestPlugins(t, "p"))
	}
	d, err := load(1)
	if err != nil {
		t.Fatalf("ParseSpec and NewDetection with timeoutSec: 1 = %v, want no error", err)
	}
	if got := d.tests["t"].timeout; got != time.Second {
		t.Errorf("ParseSpec and NewDetection with timeoutSec: 1 set a timeout of %v, want %v", got, time.Second)
	}
	if d, err := load(0); d != nil || err == nil {
		t.Errorf("ParseSpec and NewDetection with timeoutSec: 0 = (%v, %v), want no engine and an error", d, err)
	}
}
