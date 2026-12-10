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
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/internal/plugin/fake"
	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/internal/plugin/runner"
	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/plugin/api"

	"github.com/google/go-cmp/cmp"
)

func TestStubEngines(t *testing.T) {
	spec := testSpec(t)
	step := assertStubRecovery(t, spec)

	valSpec := *spec
	valSpec.AttributionRules = []AttributionRule{{CheckID: "gpu_xid_79", Verdict: "gpu_xid_79"}}
	if err := valSpec.Validate(); err != nil {
		t.Fatalf("valSpec.Validate() unexpected error: %v", err)
	}
	val := NewValidation(&valSpec)
	assertStubValidationHealthy(t, val)
	assertStubValidationUnhealthy(t, val, step)
}

func assertStubRecovery(t *testing.T, spec *HealthRecoverySpec) RecoveryResult {
	t.Helper()
	ctx := t.Context()
	// Recovery refuses to be built without a spec; with a spec, Plan refuses
	// rather than guesses when nothing was diagnosed. Execute refuses a plan
	// without an action and otherwise returns the plan with the plugin's
	// command.
	if rec, err := NewRecovery(nil, testPluginDir(t, spec)); !errors.Is(err, ErrInvalidSpec) || rec != nil {
		t.Errorf("NewRecovery(nil) = (%+v, %v), want (nil, ErrInvalidSpec)", rec, err)
	}
	rec := mustNewRecovery(t, spec)
	if plan, err := rec.Plan(ctx, RecoveryPlanRequest{}); err == nil || plan != nil {
		t.Errorf("Recovery.Plan() with no diagnosis = (%+v, %v), want (nil, error)", plan, err)
	}
	if execRes, err := rec.Execute(ctx, RecoveryExecuteRequest{}); err == nil || execRes != nil {
		t.Errorf("Recovery.Execute() with no action = (%+v, %v), want (nil, error)", execRes, err)
	}
	step, err := rec.Execute(ctx, RecoveryExecuteRequest{Plan: RecoveryResult{ActionType: testActionReboot}})
	if err != nil || step.ActionType != testActionReboot || step.Command == "" {
		t.Fatalf("Recovery.Execute(%q) = %+v, %v, want the action with a command", testActionReboot, step, err)
	}
	return *step
}

func assertStubValidationHealthy(t *testing.T, val *Validation) {
	t.Helper()
	ctx := t.Context()
	if res, err := val.Validate(ctx, ValidationRequest{Status: Healthy}); err == nil || res != nil {
		t.Errorf("Validation.Validate() with no detection runs = (%+v, %v), want (nil, error)", res, err)
	}
	healthyDet := DetectionHistory{Runs: []DetectionRun{{
		Attempt: 1,
		Result: DetectionResult{
			Status: Healthy,
			Tests: []TestResult{{
				TestID: "test-a",
				Checks: []CheckResult{{Entity: Entity{Node: &NodeRef{}}, CheckID: "check-a", Result: CheckPass}},
			}},
		},
	}}}
	valRes, err := val.Validate(ctx, ValidationRequest{DetectionHistory: healthyDet, Status: Healthy})
	if err != nil {
		t.Fatalf("Validation.Validate() unexpected error: %v", err)
	}
	if valRes.Decision != EmitReportAndExit {
		t.Errorf("Validation.Validate().Decision = %q, want %q", valRes.Decision, EmitReportAndExit)
	}
	if valRes.SummaryReport == nil || valRes.SummaryReport.ReportType != PassReport {
		t.Errorf("Validation.Validate().SummaryReport = %+v, want PassReport", valRes.SummaryReport)
	}
}

func assertStubValidationUnhealthy(t *testing.T, val *Validation, step RecoveryResult) {
	t.Helper()
	ctx := t.Context()
	unhealthyDet := DetectionHistory{Runs: []DetectionRun{{
		Attempt: 1,
		Result: DetectionResult{
			Status: Unhealthy,
			Tests: []TestResult{{
				TestID: "test-a",
				Checks: []CheckResult{{Entity: Entity{GPU: &GPURef{UUID: "GPU-0806"}}, CheckID: "gpu_xid_79", Result: CheckFail}},
			}},
		},
	}}}
	// On resume there's no Detection status yet, so Validation picks suites from Diagnosis.
	if got, err := val.Validate(ctx, ValidationRequest{
		DetectionHistory:  unhealthyDet,
		DiagnosticHistory: DiagnosticHistory{Runs: []DiagnosticRun{{Attempt: 1, Result: *fakeDiagnosis()}}},
	}); err != nil || got.Decision != TriggerRetest || len(got.ValidationSuiteIDs) == 0 {
		t.Errorf("Validation.Validate() on resume = (%+v, %v), want TRIGGER_RETEST with suites", got, err)
	}
	valStep := step
	valStep.Outcome = ResumeAfterAction
	unhealthyReq := ValidationRequest{
		DetectionHistory:  unhealthyDet,
		DiagnosticHistory: DiagnosticHistory{Runs: []DiagnosticRun{{Attempt: 1, Result: *fakeDiagnosis()}}},
		RecoveryHistory:   RecoveryHistory{Runs: []RecoveryRun{{Attempt: 1, Result: valStep}}},
		RecoveryResult:    &valStep,
		Status:            Unhealthy,
	}
	got, err := val.Validate(ctx, unhealthyReq)
	assertStubRecoveryReport(t, got, err, valStep)
}

func assertStubRecoveryReport(t *testing.T, got *ValidationResult, err error, step RecoveryResult) {
	t.Helper()
	if err != nil {
		t.Fatalf("Validation.Validate() when unhealthy = (%+v, %v), want RecoveryReport for step %+v", got, err, step)
	}
	if got.Decision != EmitReportAndExit {
		t.Errorf("Validation.Validate().Decision = %q, want %q", got.Decision, EmitReportAndExit)
	}
	if got.SummaryReport == nil || got.SummaryReport.ReportType != RecoveryReport {
		t.Fatalf("Validation.Validate().SummaryReport = %+v, want RecoveryReport", got.SummaryReport)
	}
	guide := got.SummaryReport.RecoveryGuide
	if guide == nil || guide.ActionID != step.ActionType || guide.RecoveryCommand != step.Command {
		t.Errorf("Validation.Validate().SummaryReport.RecoveryGuide = %+v, want action %q with command %q", guide, step.ActionType, step.Command)
	}
}

func TestSummaryReportJSONRoundTrip(t *testing.T) {
	nodeEntity := Entity{Node: &NodeRef{}}
	gpuEntity := Entity{
		GPU: &GPURef{
			UUID: "GPU-1234",
		},
	}
	tests := []struct {
		name   string
		report SummaryReport
	}{
		{
			name: "pass_report",
			report: SummaryReport{
				SchemaVersion: "v1",
				Timestamp:     "2026-10-23T21:12:30Z",
				ReportType:    PassReport,
				LatestDetectionResult: &DetectionReportSummary{
					Status: Healthy,
				},
				LatestDiagnosticResult: &DiagnosticResult{
					Verdicts: []DiagnosisVerdict{},
				},
			},
		},
		{
			name: "recovery_guide_report",
			report: SummaryReport{
				SchemaVersion: "v1",
				Timestamp:     "2026-10-23T21:10:00Z",
				ReportType:    RecoveryReport,
				LatestDetectionResult: &DetectionReportSummary{
					Status: Unhealthy,
				},
				LatestDiagnosticResult: &DiagnosticResult{
					Verdicts: []DiagnosisVerdict{{
						Target:   gpuEntity,
						Failures: []string{"gpu_xid_79"},
					}},
				},
				RecoveryGuide: &RecoveryGuide{
					ActionID:                    testActionReboot,
					Targets:                     []Entity{nodeEntity},
					RecoveryCommand:             "sudo systemctl reboot",
					NextValidationSuiteOnReturn: []string{"emergent-maintenance-check", "dsx-hv-passive-check"},
					CustomerMessage:             "Please reboot the VM and rerun with --resume-after-recovery.",
				},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			data, err := json.Marshal(tc.report)
			if err != nil {
				t.Fatalf("json.Marshal() unexpected error: %v", err)
			}
			var got SummaryReport
			if err := json.Unmarshal(data, &got); err != nil {
				t.Fatalf("json.Unmarshal() unexpected error: %v", err)
			}
			if diff := cmp.Diff(tc.report, got); diff != "" {
				t.Errorf("SummaryReport JSON round-trip diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestHistorySchemasJSON(t *testing.T) {
	const journeyID = "d290f1ee-6c54-4b01-90e6-d701748f0851"
	gpu0 := Entity{
		GPU: &GPURef{
			UUID: "GPU-1111",
		},
	}

	tests := []struct {
		name     string
		journey  Journey
		wantJSON string
	}{
		{
			name: "full_journey",
			journey: Journey{
				JourneyID: journeyID,
				Detection: &DetectionHistory{
					SchemaVersion: 1,
					JourneyID:     journeyID,
					Runs: []DetectionRun{{
						Attempt:   1,
						Timestamp: "2026-10-19T21:50:00Z",
						Result: DetectionResult{
							Status: Unhealthy,
							Tests: []TestResult{
								{
									TestID:        "dsx-hv-passive-check",
									PluginVersion: "nvhv-check-runner v0.1.0",
									RawOutput:     "{}",
									Checks: []CheckResult{
										{
											Entity:  gpu0,
											CheckID: "gpu_xid_79",
											Result:  CheckFail,
											// JSON numbers decode as float64.
											Values:   map[string]any{"count": float64(1)},
											Messages: []string{"Xid 79: GPU has fallen off the bus"},
										},
										{
											Entity:  Entity{Node: &NodeRef{}},
											CheckID: "cpu_count",
											Result:  CheckPass,
										},
										{
											Entity:  gpu0,
											CheckID: "gpu_power_limit",
											Result:  CheckNoResult,
											Error:   "sensor read failed",
										},
									},
								},
								{
									TestID: "emergent-maintenance-check",
									Error:  "plugin timed out",
								},
							},
						},
					}},
				},
				Diagnostic: &DiagnosticHistory{
					SchemaVersion: 1,
					JourneyID:     journeyID,
					Runs: []DiagnosticRun{{
						Attempt:   1,
						Timestamp: "2026-10-19T21:50:02Z",
						Result: DiagnosticResult{
							Verdicts: []DiagnosisVerdict{{
								Target:   gpu0,
								Failures: []string{"gpu_xid_79"},
							}},
						},
					}},
				},
				Recovery: &RecoveryHistory{
					SchemaVersion: 1,
					JourneyID:     journeyID,
					Runs: []RecoveryRun{{
						Attempt:   1,
						Timestamp: "2026-10-19T21:50:05Z",
						BootID:    "8f3b1a2c",
						Result: RecoveryResult{
							Outcome:    ResumeAfterAction,
							ActionType: testActionReboot,
							Targets:    []Entity{{Node: &NodeRef{}}},
							Command:    "sudo systemctl reboot",
						},
					}},
				},
				Validation: &ValidationHistory{
					SchemaVersion: 1,
					JourneyID:     journeyID,
					Runs: []ValidationRun{{
						Attempt:   1,
						Timestamp: "2026-10-19T21:50:06Z",
						Result: ValidationResult{
							Decision:           EmitReportAndExit,
							ValidationSuiteIDs: []string{"dsx-hv-passive-check"},
							SummaryReport: &SummaryReport{
								SchemaVersion: "v1",
								Timestamp:     "2026-10-19T21:50:06Z",
								JourneyID:     "d290f1ee-6c54-4b01-90e6-d701748f0851",
								ReportType:    RecoveryReport,
								JourneyStatus: JourneyOpen,
								RecoveryGuide: &RecoveryGuide{
									ActionID:                    testActionReboot,
									Targets:                     []Entity{{Node: &NodeRef{}}},
									RecoveryCommand:             "sudo systemctl reboot",
									NextValidationSuiteOnReturn: []string{"dsx-hv-passive-check"},
									CustomerMessage:             "Please reboot the VM and rerun with --resume-after-recovery.",
								},
							},
						},
					}},
				},
			},
			wantJSON: `{
  "journey_id": "d290f1ee-6c54-4b01-90e6-d701748f0851",
  "detection": {
    "schema_version": 1,
    "journey_id": "d290f1ee-6c54-4b01-90e6-d701748f0851",
    "runs": [
      {
        "attempt": 1,
        "timestamp": "2026-10-19T21:50:00Z",
        "result": {
          "status": "UNHEALTHY",
          "tests": [
            {
              "test_id": "dsx-hv-passive-check",
              "plugin_version": "nvhv-check-runner v0.1.0",
              "raw_output": "{}",
              "checks": [
                {
                  "entity": {
                    "gpu": {
                      "uuid": "GPU-1111"
                    }
                  },
                  "check_id": "gpu_xid_79",
                  "result": "FAIL",
                  "values": {
                    "count": 1
                  },
                  "messages": [
                    "Xid 79: GPU has fallen off the bus"
                  ]
                },
                {
                  "entity": {
                    "node": {}
                  },
                  "check_id": "cpu_count",
                  "result": "PASS"
                },
                {
                  "entity": {
                    "gpu": {
                      "uuid": "GPU-1111"
                    }
                  },
                  "check_id": "gpu_power_limit",
                  "result": "NO_RESULT",
                  "error": "sensor read failed"
                }
              ]
            },
            {
              "test_id": "emergent-maintenance-check",
              "error": "plugin timed out"
            }
          ]
        }
      }
    ]
  },
  "diagnostic": {
    "schema_version": 1,
    "journey_id": "d290f1ee-6c54-4b01-90e6-d701748f0851",
    "runs": [
      {
        "attempt": 1,
        "timestamp": "2026-10-19T21:50:02Z",
        "result": {
          "verdicts": [
            {
              "target": {
                "gpu": {
                  "uuid": "GPU-1111"
                }
              },
              "failures": [
                "gpu_xid_79"
              ]
            }
          ]
        }
      }
    ]
  },
  "recovery": {
    "schema_version": 1,
    "journey_id": "d290f1ee-6c54-4b01-90e6-d701748f0851",
    "runs": [
      {
        "attempt": 1,
        "timestamp": "2026-10-19T21:50:05Z",
        "boot_id": "8f3b1a2c",
        "result": {
          "outcome": "RESUME_AFTER_ACTION",
          "action_type": "reboot-os",
          "targets": [
            {
              "node": {}
            }
          ],
          "command": "sudo systemctl reboot"
        }
      }
    ]
  },
  "validation": {
    "schema_version": 1,
    "journey_id": "d290f1ee-6c54-4b01-90e6-d701748f0851",
    "runs": [
      {
        "attempt": 1,
        "timestamp": "2026-10-19T21:50:06Z",
        "result": {
          "decision": "EMIT_REPORT_AND_EXIT",
          "validation_suite_ids": [
            "dsx-hv-passive-check"
          ],
          "summary_report": {
            "schema_version": "v1",
            "timestamp": "2026-10-19T21:50:06Z",
            "journey_id": "d290f1ee-6c54-4b01-90e6-d701748f0851",
            "report_type": "RECOVERY_REPORT",
            "journey_status": "OPEN",
            "recovery_guide": {
              "action_id": "reboot-os",
              "targets": [
                {
                  "node": {}
                }
              ],
              "recovery_command": "sudo systemctl reboot",
              "next_validation_suite_on_return": [
                "dsx-hv-passive-check"
              ],
              "customer_message": "Please reboot the VM and rerun with --resume-after-recovery."
            }
          }
        }
      }
    ]
  }
}`,
		},
		{
			name: "healthy_journey_omits_skipped_stages",
			journey: Journey{
				JourneyID: journeyID,
				Detection: &DetectionHistory{
					SchemaVersion: 1,
					JourneyID:     journeyID,
					Runs: []DetectionRun{{
						Attempt:   1,
						Timestamp: "2026-10-19T21:50:00Z",
						Result: DetectionResult{
							Status: Healthy,
						},
					}},
				},
				Validation: &ValidationHistory{
					SchemaVersion: 1,
					JourneyID:     journeyID,
					Runs: []ValidationRun{{
						Attempt:   1,
						Timestamp: "2026-10-19T21:50:01Z",
						Result: ValidationResult{
							Decision: EmitReportAndExit,
							SummaryReport: &SummaryReport{
								SchemaVersion: "v1",
								Timestamp:     "2026-10-19T21:50:01Z",
								JourneyID:     "d290f1ee-6c54-4b01-90e6-d701748f0851",
								ReportType:    PassReport,
								JourneyStatus: JourneyClosed,
							},
						},
					}},
				},
			},
			wantJSON: `{
  "journey_id": "d290f1ee-6c54-4b01-90e6-d701748f0851",
  "detection": {
    "schema_version": 1,
    "journey_id": "d290f1ee-6c54-4b01-90e6-d701748f0851",
    "runs": [
      {
        "attempt": 1,
        "timestamp": "2026-10-19T21:50:00Z",
        "result": {
          "status": "HEALTHY"
        }
      }
    ]
  },
  "validation": {
    "schema_version": 1,
    "journey_id": "d290f1ee-6c54-4b01-90e6-d701748f0851",
    "runs": [
      {
        "attempt": 1,
        "timestamp": "2026-10-19T21:50:01Z",
        "result": {
          "decision": "EMIT_REPORT_AND_EXIT",
          "summary_report": {
            "schema_version": "v1",
            "timestamp": "2026-10-19T21:50:01Z",
            "journey_id": "d290f1ee-6c54-4b01-90e6-d701748f0851",
            "report_type": "PASS_REPORT",
            "journey_status": "CLOSED"
          }
        }
      }
    ]
  }
}`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotJSON, err := json.MarshalIndent(tc.journey, "", "  ")
			if err != nil {
				t.Fatalf("json.MarshalIndent() unexpected error: %v", err)
			}
			if diff := cmp.Diff(tc.wantJSON, string(gotJSON)); diff != "" {
				t.Errorf("Journey marshaled JSON diff (-want +got):\n%s", diff)
			}

			var got Journey
			if err := json.Unmarshal([]byte(tc.wantJSON), &got); err != nil {
				t.Fatalf("json.Unmarshal() unexpected error: %v", err)
			}
			if diff := cmp.Diff(tc.journey, got); diff != "" {
				t.Errorf("Journey unmarshaled struct diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestRecoveryErrorsAreDistinct(t *testing.T) {
	tests := []struct {
		name string
		err  error
		is   error
		want bool
	}{
		{name: "exhausted_is_exhausted", err: fmt.Errorf("plan: %w", ErrLadderExhausted), is: ErrLadderExhausted, want: true},
		{name: "invalid_spec_is_invalid_spec", err: fmt.Errorf("plan: %w", ErrInvalidSpec), is: ErrInvalidSpec, want: true},
		{name: "exhausted_is_not_invalid_spec", err: ErrLadderExhausted, is: ErrInvalidSpec, want: false},
		{name: "invalid_spec_is_not_exhausted", err: ErrInvalidSpec, is: ErrLadderExhausted, want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := errors.Is(tc.err, tc.is); got != tc.want {
				t.Errorf("errors.Is(%v, %v) = %t, want %t", tc.err, tc.is, got, tc.want)
			}
		})
	}
}

// mustNewRecovery builds a Recovery over spec with a stub plugin directory and
// then swaps every action's resolved plugin for an in-process fake, so
// white-box tests can call Execute without starting a process. It fails the
// test if construction fails.
func mustNewRecovery(t *testing.T, spec *HealthRecoverySpec, opts ...RecoveryOption) *Recovery {
	t.Helper()
	rec, err := NewRecovery(spec, testPluginDir(t, spec), opts...)
	if err != nil {
		t.Fatalf("NewRecovery() = %v", err)
	}
	for id := range rec.plugins {
		rec.plugins[id] = fake.NewFakeRecoveryPlugin("fake command")
	}
	return rec
}

func TestNewRecoveryFailsClosed(t *testing.T) {
	spec := testSpec(t)
	tests := []struct {
		name      string
		spec      *HealthRecoverySpec
		pluginDir string
		want      error
	}{
		{name: "nil_spec", spec: nil, pluginDir: testPluginDir(t, spec), want: ErrInvalidSpec},
		// The spec is checked before the plugin directory.
		{name: "nil_spec_and_empty_plugin_dir", spec: nil, pluginDir: "", want: ErrInvalidSpec},
		{name: "plugin_missing", spec: spec, pluginDir: t.TempDir(), want: ErrPluginUnavailable},
		{name: "empty_plugin_dir", spec: spec, pluginDir: "", want: ErrPluginUnavailable},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec, err := NewRecovery(tc.spec, tc.pluginDir)
			if !errors.Is(err, tc.want) || rec != nil {
				t.Errorf("NewRecovery() = (%+v, %v), want (nil, %v)", rec, err, tc.want)
			}
		})
	}
	// The error for a missing plugin names the action and the plugin.
	_, err := NewRecovery(spec, t.TempDir())
	for _, want := range []string{spec.RecoveryActionRegistry[0].ID, spec.RecoveryActionRegistry[0].Plugin} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("NewRecovery() error = %v, want it to mention %q", err, want)
		}
	}
}

func TestNewRecoveryOptions(t *testing.T) {
	spec := testSpec(t)
	dir := testPluginDir(t, spec)
	node := api.NodeIdentity{InstanceName: "n1", Zone: "z1", BootID: "b1"}
	rec, err := NewRecovery(spec, dir, WithPluginTimeout(7*time.Second), WithLogDir("/tmp/logs"), WithNodeIdentity(node), WithLogger(nil))
	if err != nil {
		t.Fatalf("NewRecovery() = %v", err)
	}
	if rec.pluginDir != dir || rec.pluginTimeout != 7*time.Second || rec.logDir != "/tmp/logs" || rec.node != node {
		t.Errorf("options not applied: pluginDir=%q pluginTimeout=%v logDir=%q node=%+v", rec.pluginDir, rec.pluginTimeout, rec.logDir, rec.node)
	}
	assertRecoveryPluginsWithTimeout(t, rec, spec.RecoveryActionRegistry, 7*time.Second)
	if rec.logger == nil {
		t.Error("WithLogger(nil) must keep the discarding default, not clear the logger")
	}
	def, err := NewRecovery(spec, dir)
	if err != nil {
		t.Fatalf("NewRecovery() with no options = %v", err)
	}
	if def.logDir != DefaultLogDir || def.logger == nil {
		t.Errorf("defaults: logDir=%q logger=%v, want DefaultLogDir and a logger", def.logDir, def.logger)
	}
}

func assertRecoveryPluginsWithTimeout(t *testing.T, rec *Recovery, actions []RecoveryActionSpec, wantTimeout time.Duration) {
	t.Helper()
	// Plugins are resolved and kept per action, keyed by action id, each an
	// adapter for <pluginDir>/<plugin> with the configured timeout.
	for _, a := range actions {
		ep, ok := rec.plugins[a.ID].(*runner.RecoveryExecPlugin)
		if !ok || filepath.Base(ep.Path) != a.Plugin || ep.Timeout != wantTimeout {
			t.Errorf("plugins[%q] = %#v, want a RecoveryExecPlugin for %q with a %v timeout", a.ID, rec.plugins[a.ID], a.Plugin, wantTimeout)
		}
	}
	if got, want := len(rec.plugins), len(actions); got != want {
		t.Errorf("len(plugins) = %d, want one per registered action (%d)", got, want)
	}
}

// NewRecovery resolves every registered action's plugin under pluginDir at
// construction: all present gives an engine with one table entry per action;
// anything missing or not executable gives one ErrPluginUnavailable naming
// every such action and plugin, in registry order.
func TestNewRecoveryResolvesPluginsAtConstruction(t *testing.T) {
	spec := testSpec(t)
	actions := spec.RecoveryActionRegistry
	if len(actions) < 2 {
		t.Fatalf("testSpec has %d actions, want at least 2", len(actions))
	}

	t.Run("all_present", func(t *testing.T) {
		assertAllRecoveryPluginsResolved(t, spec, actions)
	})
	// pluginDir is required: an empty one is rejected like any directory that
	// cannot provide the plugins, naming every action.
	t.Run("empty_plugin_dir_is_rejected", func(t *testing.T) {
		assertEmptyPluginDirRejected(t, spec, actions)
	})

	unavailable := []struct {
		name     string
		breakDir func(t *testing.T, dir string)
		want     []RecoveryActionSpec // actions the error must name, in registry order
	}{
		{
			name: "one_missing",
			breakDir: func(t *testing.T, dir string) {
				if err := os.Remove(filepath.Join(dir, actions[0].Plugin)); err != nil {
					t.Fatal(err)
				}
			},
			want: actions[:1],
		},
		{
			name: "one_not_executable",
			breakDir: func(t *testing.T, dir string) {
				if err := os.Chmod(filepath.Join(dir, actions[0].Plugin), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			want: actions[:1],
		},
		{
			name: "all_missing_reported_together_in_registry_order",
			breakDir: func(t *testing.T, dir string) {
				for _, a := range actions {
					if err := os.Remove(filepath.Join(dir, a.Plugin)); err != nil && !errors.Is(err, os.ErrNotExist) {
						t.Fatal(err)
					}
				}
			},
			want: actions,
		},
	}
	for _, tc := range unavailable {
		t.Run(tc.name, func(t *testing.T) {
			assertUnavailablePluginsReportedInOrder(t, spec, tc.breakDir, tc.want)
		})
	}

	// An invalid spec is rejected before any plugin is looked up: the
	// directory is empty, yet the error is ErrInvalidSpec, not
	// ErrPluginUnavailable.
	t.Run("invalid_spec_rejected_before_resolution", func(t *testing.T) {
		assertInvalidSpecRejectedBeforeResolution(t, spec, actions)
	})
}

func assertAllRecoveryPluginsResolved(t *testing.T, spec *HealthRecoverySpec, actions []RecoveryActionSpec) {
	t.Helper()
	rec, err := NewRecovery(spec, testPluginDir(t, spec))
	if err != nil {
		t.Fatalf("NewRecovery() = %v", err)
	}
	for _, a := range actions {
		ep, ok := rec.plugins[a.ID].(*runner.RecoveryExecPlugin)
		if !ok || filepath.Base(ep.Path) != a.Plugin || !slices.Equal(ep.Args, a.Args) {
			t.Errorf("plugins[%q] = %#v, want a RecoveryExecPlugin for %q with args %q", a.ID, rec.plugins[a.ID], a.Plugin, a.Args)
		}
	}
	if len(rec.plugins) != len(actions) {
		t.Errorf("len(plugins) = %d, want %d (one per action)", len(rec.plugins), len(actions))
	}
}

func assertEmptyPluginDirRejected(t *testing.T, spec *HealthRecoverySpec, actions []RecoveryActionSpec) {
	t.Helper()
	rec, err := NewRecovery(spec, "")
	if rec != nil || !errors.Is(err, ErrPluginUnavailable) {
		t.Fatalf("NewRecovery(spec, \"\") = (%+v, %v), want (nil, ErrPluginUnavailable)", rec, err)
	}
	for _, a := range actions {
		if want := fmt.Sprintf("action %q: plugin %q", a.ID, a.Plugin); !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %s", err, want)
		}
	}
}

func assertUnavailablePluginsReportedInOrder(t *testing.T, spec *HealthRecoverySpec, breakDir func(*testing.T, string), want []RecoveryActionSpec) {
	t.Helper()
	dir := testPluginDir(t, spec)
	breakDir(t, dir)
	rec, err := NewRecovery(spec, dir)
	if rec != nil || !errors.Is(err, ErrPluginUnavailable) {
		t.Fatalf("NewRecovery() = (%+v, %v), want (nil, ErrPluginUnavailable)", rec, err)
	}
	last := -1
	for _, a := range want {
		idx := strings.Index(err.Error(), fmt.Sprintf("action %q: plugin %q", a.ID, a.Plugin))
		if idx < 0 {
			t.Errorf("error %q does not name action %q and plugin %q", err, a.ID, a.Plugin)
			continue
		}
		if idx < last {
			t.Errorf("error %q names action %q out of registry order", err, a.ID)
		}
		last = idx
	}
}

func assertInvalidSpecRejectedBeforeResolution(t *testing.T, spec *HealthRecoverySpec, actions []RecoveryActionSpec) {
	t.Helper()
	bad := *spec
	bad.RecoveryActionRegistry = append(slices.Clone(actions), actions[0]) // duplicate id
	rec, err := NewRecovery(&bad, t.TempDir())
	if rec != nil || !errors.Is(err, ErrInvalidSpec) || errors.Is(err, ErrPluginUnavailable) {
		t.Errorf("NewRecovery(invalid spec) = (%+v, %v), want (nil, ErrInvalidSpec)", rec, err)
	}
}
