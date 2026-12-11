/*
Copyright 2026 Google LLC.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package sidecar

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	accelhealthv1alpha1 "community/goog-gpu-health-recovery/kubernetes/apis/accelhealth/v1alpha1"
)

func TestReadBootID(t *testing.T) {
	tests := []struct {
		name        string
		fileContent string
		missingFile bool
		useEmpty    bool
		wantBootID  string
		wantErr     bool
	}{
		{
			name:        "valid_boot_id_file_with_whitespace_and_newline",
			fileContent: "  6f1c2e3a-1111-2222-3333-444455556666\n",
			wantBootID:  "6f1c2e3a-1111-2222-3333-444455556666",
		},
		{
			name:        "whitespace_only_boot_id_file_returns_error",
			fileContent: "   \n\t ",
			wantErr:     true,
		},
		{
			name:        "missing_boot_id_file_returns_error",
			missingFile: true,
			wantErr:     true,
		},
		{
			name:     "empty_path_defaults_to_proc_boot_id",
			useEmpty: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var path string
			if tc.useEmpty {
				if _, err := os.Stat(DefaultBootIDFile); err != nil {
					t.Skipf("skipping default procfs boot_id check: %v", err)
				}
			} else {
				path = filepath.Join(t.TempDir(), "boot_id")
				if !tc.missingFile {
					if err := os.WriteFile(path, []byte(tc.fileContent), 0644); err != nil {
						t.Fatalf("os.WriteFile() unexpected error: %v", err)
					}
				}
			}

			got, err := ReadBootID(path)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ReadBootID(%q) = %q, want error", path, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ReadBootID(%q) unexpected error: %v", path, err)
			}
			if tc.useEmpty {
				if got == "" {
					t.Errorf("ReadBootID(%q) = empty string, want non-empty kernel UUID", path)
				}
				return
			}
			if got != tc.wantBootID {
				t.Errorf("ReadBootID(%q) = %q, want %q", path, got, tc.wantBootID)
			}
		})
	}
}

// newClientBuilder returns a builder of a fake client that knows the core and the accelhealth types.
func newClientBuilder(t *testing.T) *fake.ClientBuilder {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	if err := accelhealthv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&accelhealthv1alpha1.DiagnosticReport{})
}

// onNodeRead returns client interceptors that call fn before each read of a Node.
func onNodeRead(fn func()) interceptor.Funcs {
	return interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.Node); ok {
				fn()
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}
}

// newTestAgent returns the Agent of cfg, by default for the diagnostic gpu-health on node-1 at boot-1.
func newTestAgent(t *testing.T, cfg Config) *Agent {
	t.Helper()
	cfg.NodeName = cmp.Or(cfg.NodeName, "node-1")
	cfg.DiagnosticName = cmp.Or(cfg.DiagnosticName, "gpu-health")
	cfg.CurrentBootID = cmp.Or(cfg.CurrentBootID, "boot-1")
	agent, err := NewAgent(cfg)
	if err != nil {
		t.Fatalf("NewAgent() unexpected error: %v", err)
	}
	return agent
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("WriteFile() error: %v", err)
	}
}

// getReport returns the DiagnosticReport named name and its RecoveryRecommended condition.
func getReport(t *testing.T, c client.Client, name string) (accelhealthv1alpha1.DiagnosticReport, *metav1.Condition) {
	t.Helper()
	var report accelhealthv1alpha1.DiagnosticReport
	if err := c.Get(context.Background(), types.NamespacedName{Name: name}, &report); err != nil {
		t.Fatalf("Get(DiagnosticReport) unexpected error: %v", err)
	}
	return report, meta.FindStatusCondition(report.Status.Conditions, accelhealthv1alpha1.ReportConditionRecoveryRecommended)
}

//gocyclo:ignore
func TestParseVerdictToResult(t *testing.T) {
	t.Parallel()
	var twelve []string
	for i := 1; i <= 12; i++ {
		twelve = append(twelve, fmt.Sprintf(`{"check_id": "check_%d"}`, i))
	}
	// Two-byte runes from offset 0: the cut, three bytes before the even limit, lands inside one.
	long := strings.Repeat("é", maxConditionMessageBytes)
	capped := strings.Repeat("é", maxConditionMessageBytes/2-2) + "..."
	const errorPrefix = "GPU health check did not complete: "

	testCases := []struct {
		name string
		// nodeName and diagName default to a4x-node-01 and gpu-health-tests-3m.
		nodeName            string
		diagName            string
		rawJSON             string
		wantErr             bool
		wantOutcome         accelhealthv1alpha1.TestExecutionOutcome
		wantErrorCode       string
		wantMessage         string
		wantRecoveryStatus  metav1.ConditionStatus
		wantRecoveryReason  string
		wantRecoveryMessage string
		wantNoCondition     bool
		// wantTimestampISO is empty when LastRunTime must be the time of the call.
		wantTimestampISO string
	}{
		{
			name:                "pass_report_with_a_count_of_checks_without_a_result_but_no_list",
			rawJSON:             `{"timestamp": "2026-11-05T22:00:00Z", "report_type": "PASS_REPORT", "latest_detection_result": {"no_result_count": 3}}`,
			wantOutcome:         accelhealthv1alpha1.OutcomePassed,
			wantMessage:         "No GPU health check failed; 3 had no result",
			wantRecoveryStatus:  metav1.ConditionFalse,
			wantRecoveryReason:  ReasonNoRecoveryNeeded,
			wantRecoveryMessage: "All passive health checks passed",
			wantTimestampISO:    "2026-11-05T22:00:00Z",
		},
		{
			name:                "pass_report_with_more_checks_without_a_result_than_the_message_lists",
			rawJSON:             `{"report_type": "PASS_REPORT", "latest_detection_result": {"no_result_count": 12, "not_run_checks": [{"checks": [` + strings.Join(twelve, ",") + `]}]}}`,
			wantOutcome:         accelhealthv1alpha1.OutcomePassed,
			wantMessage:         "No GPU health check failed; 12 had no result: check_1,check_2,check_3,check_4,check_5,check_6,check_7,check_8,check_9,check_10 and 2 more",
			wantRecoveryStatus:  metav1.ConditionFalse,
			wantRecoveryReason:  ReasonNoRecoveryNeeded,
			wantRecoveryMessage: "All passive health checks passed",
		},
		{
			// A document that has both members is a report.
			name:                "report_with_an_error_member_is_a_report",
			rawJSON:             `{"report_type": "PASS_REPORT", "error": "ignored"}`,
			wantOutcome:         accelhealthv1alpha1.OutcomePassed,
			wantMessage:         "All GPU health checks passed",
			wantRecoveryStatus:  metav1.ConditionFalse,
			wantRecoveryReason:  ReasonNoRecoveryNeeded,
			wantRecoveryMessage: "All passive health checks passed",
		},
		{
			name: "recovery_report_approve_emergent_maintenance_falls_back_to_diagnostic_message_when_customer_message_empty",
			rawJSON: `{
				"timestamp": "2026-11-05T22:06:00Z",
				"report_type": "RECOVERY_REPORT",
				"latest_detection_result": {"failed_checks": [{"checks": [{"messages": ["Emergent maintenance pending on host"]}]}]},
				"latest_diagnostic_result": {"verdicts": [{"failures": ["emergent_maintenance_pending"]}]},
				"recovery_guide": {"action_id": "approve-emergent-maintenance"}
			}`,
			wantOutcome:         accelhealthv1alpha1.OutcomeFailed,
			wantErrorCode:       "emergent_maintenance_pending",
			wantMessage:         "Emergent maintenance pending on host",
			wantRecoveryStatus:  metav1.ConditionTrue,
			wantRecoveryReason:  string(accelhealthv1alpha1.ActionTriggerMaintenance),
			wantRecoveryMessage: "Emergent maintenance pending on host. On GKE, run 'kubectl label node a4x-node-01 cloud.google.com/perform-maintenance=true'.",
			wantTimestampISO:    "2026-11-05T22:06:00Z",
		},
		{
			name: "recovery_report_report_faulty_host_parses_recovery_command_and_deduplicates_verdicts",
			rawJSON: `{
				"timestamp": "2026-11-05T22:10:00Z",
				"report_type": "RECOVERY_REPORT",
				"latest_detection_result": {
					"failed_checks": [
						{
							"checks": [
								{"messages": ["Xid 119 on GPU 0", "Xid 79 on GPU 1"]},
								{"messages": ["Xid 119 on GPU 0"]}
							]
						}
					]
				},
				"latest_diagnostic_result": {
					"verdicts": [
						{"failures": ["gpu_xid_119", "gpu_xid_79"]},
						{"failures": ["gpu_xid_119"]}
					]
				},
				"recovery_guide": {
					"action_id": "report-faulty-host",
					"recovery_command": "gcloud compute instances report-host-as-faulty a4x-node-01 --zone=us-central1-a --disruption-schedule=IMMEDIATE --fault-reasons='^|^behavior=UNRECOVERABLE_GPU_ERROR|description={\"version\":\"1.1\",\"health_checks\":[{\"name\":\"gpu_count\",\"error_message\":\"Detected 3 GPUs, expected 4 GPUs.\"}]}'",
					"customer_message": "Unrecoverable hardware fault detected (gpu_xid_119 on GPU 0)."
				}
			}`,
			wantOutcome:         accelhealthv1alpha1.OutcomeFailed,
			wantErrorCode:       "gpu_xid_119,gpu_xid_79",
			wantMessage:         "Xid 119 on GPU 0,Xid 79 on GPU 1",
			wantRecoveryStatus:  metav1.ConditionTrue,
			wantRecoveryReason:  string(accelhealthv1alpha1.ActionReportAndRepair),
			wantRecoveryMessage: `For GKE clusters, run 'kubectl patch node a4x-node-01 --type=merge -p '{"metadata":{"labels":{"cloud.google.com/fault-behavior":"unrecoverable_gpu_error"},"annotations":{"cloud.google.com/fault-description":"{\"version\":\"1.1\",\"health_checks\":[{\"name\":\"gpu_count\",\"error_message\":\"Detected 3 GPUs, expected 4 GPUs.\"}]}"}}}''; for non-GKE clusters, run 'gcloud compute instances report-host-as-faulty a4x-node-01 --zone=us-central1-a --disruption-schedule=IMMEDIATE --fault-reasons='^|^behavior=UNRECOVERABLE_GPU_ERROR|description={"version":"1.1","health_checks":[{"name":"gpu_count","error_message":"Detected 3 GPUs, expected 4 GPUs."}]}''.`,
			wantTimestampISO:    "2026-11-05T22:10:00Z",
		},
		{
			name:                "recovery_report_restart_workload_with_empty_details_falls_back_to_default_message",
			rawJSON:             `{"timestamp": "2026-11-05T22:15:00Z", "report_type": "RECOVERY_REPORT", "recovery_guide": {"action_id": "restart-workload"}}`,
			wantOutcome:         accelhealthv1alpha1.OutcomeFailed,
			wantMessage:         "GPU health check failed",
			wantRecoveryStatus:  metav1.ConditionTrue,
			wantRecoveryReason:  string(accelhealthv1alpha1.ActionRestartWorkload),
			wantRecoveryMessage: "GPU health check failed. After the recovery, run 'kubectl annotate node a4x-node-01 accelhealth.google.com/recovery-performed=RestartWorkload' so the health check runs again.",
			wantTimestampISO:    "2026-11-05T22:15:00Z",
		},
		{
			name:                "recovery_report_with_unknown_action_and_invalid_timestamp_fails_closed_and_falls_back_to_now",
			rawJSON:             `{"timestamp": "invalid-timestamp", "report_type": "RECOVERY_REPORT", "recovery_guide": {"action_id": "advice-only", "customer_message": "Inspect workload logs manually"}}`,
			wantOutcome:         accelhealthv1alpha1.OutcomeFailed,
			wantMessage:         "Inspect workload logs manually",
			wantRecoveryStatus:  metav1.ConditionTrue,
			wantRecoveryReason:  ReasonUnrecognizedAction,
			wantRecoveryMessage: `The health check recommends the action "advice-only", which this version cannot map to a GKE recovery action. Its guidance for a standalone VM: Inspect workload logs manually`,
		},
		{
			name:                "recovery_report_without_an_action_recommends_no_recovery",
			rawJSON:             `{"timestamp": "2026-11-05T22:16:00Z", "report_type": "RECOVERY_REPORT", "recovery_guide": {"customer_message": "Inspect workload logs manually"}}`,
			wantOutcome:         accelhealthv1alpha1.OutcomeFailed,
			wantMessage:         "Inspect workload logs manually",
			wantRecoveryStatus:  metav1.ConditionFalse,
			wantRecoveryReason:  ReasonNoRecoveryNeeded,
			wantRecoveryMessage: "Inspect workload logs manually",
			wantTimestampISO:    "2026-11-05T22:16:00Z",
		},
		{
			name: "recovery_report_with_long_messages_caps_them_at_a_rune_boundary",
			rawJSON: `{"report_type": "RECOVERY_REPORT", "latest_detection_result": {"failed_checks": [{"checks": [{"check_id": "c", "messages": ["` + long + `"]}]}]},` +
				`"recovery_guide": {"action_id": "reboot-os", "customer_message": "` + long + `"}}`,
			wantOutcome:         accelhealthv1alpha1.OutcomeFailed,
			wantMessage:         capped,
			wantRecoveryStatus:  metav1.ConditionTrue,
			wantRecoveryReason:  string(accelhealthv1alpha1.ActionRebootOS),
			wantRecoveryMessage: capped,
		},
		{
			name: "error_document_is_an_unknown_result_that_leaves_the_recovery_condition_alone",
			rawJSON: `{
				"timestamp": "2026-11-05T22:20:00Z",
				"error": "detection: test \"emergent-maintenance-check\": plugin \"gce-emergent-maintenance-plugin\": querying upcoming-maintenance from mds: returned HTTP 404"
			}`,
			wantOutcome:      accelhealthv1alpha1.OutcomeUnknown,
			wantErrorCode:    ErrorCodeCheckError,
			wantMessage:      errorPrefix + `detection: test "emergent-maintenance-check": plugin "gce-emergent-maintenance-plugin": querying upcoming-maintenance from mds: returned HTTP 404`,
			wantNoCondition:  true,
			wantTimestampISO: "2026-11-05T22:20:00Z",
		},
		{
			name:            "error_document_with_a_long_error_caps_the_message",
			rawJSON:         `{"error": "` + strings.Repeat("e", 3*maxResultMessageBytes) + `"}`,
			wantOutcome:     accelhealthv1alpha1.OutcomeUnknown,
			wantErrorCode:   ErrorCodeCheckError,
			wantMessage:     errorPrefix + strings.Repeat("e", maxResultMessageBytes-len(errorPrefix)-3) + "...",
			wantNoCondition: true,
		},
		{name: "report_without_report_type_or_error_returns_error", rawJSON: `{"timestamp": "2026-11-05T22:00:00Z"}`, wantErr: true},
		{name: "unknown_report_type_returns_error", rawJSON: `{"timestamp": "2026-11-05T22:00:00Z", "report_type": "UNKNOWN_REPORT"}`, wantErr: true},
		{name: "empty_node_name_returns_error", nodeName: "   ", rawJSON: `{"report_type": "PASS_REPORT"}`, wantErr: true},
		{name: "empty_diagnostic_name_returns_error", diagName: "   ", rawJSON: `{"report_type": "PASS_REPORT"}`, wantErr: true},
		{name: "malformed_json_returns_error", rawJSON: `{"report_type": broken`, wantErr: true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			nodeName, diagName := cmp.Or(tc.nodeName, "a4x-node-01"), cmp.Or(tc.diagName, "gpu-health-tests-3m")
			rec, cond, err := ParseVerdictToResult(nodeName, diagName, []byte(tc.rawJSON))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ParseVerdictToResult() = %+v, want error", rec)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseVerdictToResult() unexpected error: %v", err)
			}
			// The messages can be 32 KiB long, so only their start is printed.
			if rec.DiagnosticName != diagName || rec.Outcome != tc.wantOutcome || rec.ErrorCode != tc.wantErrorCode || rec.Metrics != nil {
				t.Errorf("result = DiagnosticName %q Outcome %q ErrorCode %q Metrics %v, want %q %q %q and no Metrics",
					rec.DiagnosticName, rec.Outcome, rec.ErrorCode, rec.Metrics, diagName, tc.wantOutcome, tc.wantErrorCode)
			}
			if rec.Message != tc.wantMessage {
				t.Errorf("result Message = %.300q (%d bytes), want %.300q (%d bytes)", rec.Message, len(rec.Message), tc.wantMessage, len(tc.wantMessage))
			}
			switch {
			case tc.wantNoCondition:
				if cond != nil {
					t.Errorf("Condition = %+v, want none", cond)
				}
			case cond == nil || cond.Status != tc.wantRecoveryStatus || cond.Reason != tc.wantRecoveryReason:
				t.Errorf("Condition = %.300v, want Status=%q Reason=%q", cond, tc.wantRecoveryStatus, tc.wantRecoveryReason)
			case cond.Message != tc.wantRecoveryMessage:
				t.Errorf("Condition Message = %.300q (%d bytes), want %.300q (%d bytes)", cond.Message, len(cond.Message), tc.wantRecoveryMessage, len(tc.wantRecoveryMessage))
			}
			if tc.wantTimestampISO != "" {
				if gotISO := rec.LastRunTime.UTC().Format(time.RFC3339); gotISO != tc.wantTimestampISO {
					t.Errorf("LastRunTime = %q, want %q", gotISO, tc.wantTimestampISO)
				}
			} else if age := time.Since(rec.LastRunTime.Time); age < -time.Second || age > time.Minute {
				t.Errorf("LastRunTime = %s, which is %s ago, want the current time", rec.LastRunTime.UTC().Format(time.RFC3339), age)
			}
		})
	}
}

func TestBuildCustomerRnRPatchCommand(t *testing.T) {
	t.Parallel()
	const rnr = "gcloud compute instances report-host-as-faulty n1 --zone=us-central1-b --disruption-schedule=IMMEDIATE "
	// patch returns the command that sets the fault-behavior label and, unless description is empty, the
	// fault-description annotation. description is written the way it is inside the patch: as a JSON string.
	patch := func(behavior, description string) string {
		annotations := ""
		if description != "" {
			annotations = `,"annotations":{"cloud.google.com/fault-description":` + description + `}`
		}
		return `kubectl patch node n1 --type=merge -p '{"metadata":{"labels":{"cloud.google.com/fault-behavior":"` + behavior + `"}` + annotations + `}}'`
	}
	tests := []struct {
		name string
		cmd  string
		want string
	}{
		{
			name: "first_flag_carries_the_description_and_the_highest_severity_of_all_flags_wins",
			cmd: rnr + `--fault-reasons='^|^behavior=PERFORMANCE|description={"version":"1.1","health_checks":[{"name":"gpu_power_limit","target":{"gpu":{"uuid":"GPU-1"}},"error_message":"limit 1200 W"}]}'` +
				" --fault-reasons=behavior=BEHAVIOR_UNSPECIFIED --fault-reasons=behavior=UNRECOVERABLE_GPU_ERROR --fault-reasons=behavior=SILENT_DATA_CORRUPTION",
			want: patch("unrecoverable_gpu_error", `"{\"version\":\"1.1\",\"health_checks\":[{\"name\":\"gpu_power_limit\",\"target\":{\"gpu\":{\"uuid\":\"GPU-1\"}},\"error_message\":\"limit 1200 W\"}]}"`),
		},
		{
			name: "unrecoverable_error_maps_to_unrecoverable_gpu_error",
			cmd:  rnr + "--fault-reasons=behavior=UNRECOVERABLE_ERROR",
			want: patch("unrecoverable_gpu_error", ""),
		},
		{
			name: "chip_error_maps_to_unrecoverable_gpu_error_because_gke_webhook_rejects_chip_error",
			cmd:  rnr + "--fault-reasons=behavior=CHIP_ERROR",
			want: patch("unrecoverable_gpu_error", ""),
		},
		{
			name: "silent_data_corruption_outranks_performance_and_maps_to_sdc",
			cmd:  rnr + "--fault-reasons=behavior=PERFORMANCE --fault-reasons=behavior=SILENT_DATA_CORRUPTION",
			want: patch("sdc", ""),
		},
		{
			name: "single_unspecified_behavior_keeps_the_description",
			cmd:  rnr + `--fault-reasons='^|^behavior=BEHAVIOR_UNSPECIFIED|description={"health_checks":[{"name":"cpu_count","target":{"node":{}},"error_message":""}]}'`,
			want: patch("unspecified", `"{\"health_checks\":[{\"name\":\"cpu_count\",\"target\":{\"node\":{}},\"error_message\":\"\"}]}"`),
		},
		{
			name: "descriptions_of_several_flags_are_joined",
			cmd:  rnr + `--fault-reasons='^|^behavior=PERFORMANCE|description={"a":1}' --fault-reasons='^|^behavior=UNRECOVERABLE_GPU_ERROR|description={"b":2}'`,
			want: patch("unrecoverable_gpu_error", `"{\"a\":1}; {\"b\":2}"`),
		},
		{
			// The patch is JSON for kubectl, not HTML: & and > stay as they are.
			name: "description_is_forwarded_without_html_escaping",
			cmd:  rnr + `--fault-reasons='^|^behavior=PERFORMANCE|description={"msg":"GPU 0 & GPU > 1"}'`,
			want: patch("performance", `"{\"msg\":\"GPU 0 & GPU > 1\"}"`),
		},
		{
			// gpu-health-recovery writes a quote and a pipe inside the description as \u0027 and \u007c.
			name: "description_keeps_the_unicode_escapes_of_quote_and_pipe",
			cmd:  rnr + `--fault-reasons='^|^behavior=UNRECOVERABLE_GPU_ERROR|description={"msg":"GPU \u00270\u0027 \u007c GPU 1"}'`,
			want: patch("unrecoverable_gpu_error", `"{\"msg\":\"GPU \\u00270\\u0027 \\u007c GPU 1\"}"`),
		},
		{
			// gpu-health-recovery caps the description at 32768 bytes, and quoting it inside the patch makes it longer.
			name: "description_that_does_not_fit_in_a_condition_message_is_left_out",
			cmd:  rnr + `--fault-reasons='^|^behavior=PERFORMANCE|description={"msg":"` + strings.Repeat("m", maxConditionMessageBytes) + `"}'`,
			want: patch("performance", ""),
		},
		{
			name: "flag_that_cannot_be_parsed_fails_closed_to_unspecified_even_next_to_a_valid_flag",
			cmd:  rnr + `--fault-reasons='^|^behavior=PERFORMANCE|description=not-json' --fault-reasons=behavior=UNRECOVERABLE_GPU_ERROR`,
			want: patch("unspecified", ""),
		},
		{
			name: "empty_recovery_command_defaults_to_unspecified_without_annotations",
			cmd:  "",
			want: patch("unspecified", ""),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := buildCustomerRnRPatchCommand("n1", &RecoveryGuide{ActionID: "report-faulty-host", RecoveryCommand: tc.cmd})
			if got != tc.want {
				t.Errorf("buildCustomerRnRPatchCommand() =\n  %.600s (%d bytes)\nwant:\n  %s", got, len(got), tc.want)
			}
		})
	}
}

//gocyclo:ignore
func TestAgentSyncVerdict(t *testing.T) {
	ctx := context.Background()
	c := newClientBuilder(t).Build()

	valid := Config{Client: c, NodeName: "node-1", DiagnosticName: "gpu-health-tests", CurrentBootID: "boot-1"}
	for missing, clear := range map[string]func(*Config){
		"client":         func(cfg *Config) { cfg.Client = nil },
		"nodeName":       func(cfg *Config) { cfg.NodeName = " " },
		"diagnosticName": func(cfg *Config) { cfg.DiagnosticName = "" },
		"currentBootID":  func(cfg *Config) { cfg.CurrentBootID = "" },
	} {
		cfg := valid
		clear(&cfg)
		if _, err := NewAgent(cfg); err == nil {
			t.Errorf("NewAgent(no %s) = nil, want error", missing)
		}
	}

	verdictFile := filepath.Join(t.TempDir(), "verdict.json")
	longNodeName := strings.Repeat("n", 70)
	agent := newTestAgent(t, Config{
		Client:        c,
		NodeName:      longNodeName,
		VerdictFile:   verdictFile,
		DirectiveFile: filepath.Join(t.TempDir(), "directive.env"),
		PollInterval:  10 * time.Millisecond,
	})

	// 1. Missing verdict file is a no-op.
	if err := agent.SyncVerdict(ctx); err != nil {
		t.Fatalf("SyncVerdict(missing file) unexpected error: %v", err)
	}

	// 2. Valid RECOVERY_REPORT creates DiagnosticReport and populates status.results and RecoveryRecommended.
	writeFile(t, verdictFile, `{
		"timestamp": "2026-11-05T21:05:00.123456Z",
		"report_type": "RECOVERY_REPORT",
		"latest_detection_result": {"failed_checks": [{"checks": [{"messages": ["Xid 119"]}]}]},
		"latest_diagnostic_result": {"verdicts": [{"failures": ["gpu_xid_119"]}]},
		"recovery_guide": {"action_id": "reboot-os", "recovery_command": "sudo systemctl reboot", "customer_message": "Reboot node to recover from gpu_xid_119"}
	}`)
	if err := agent.SyncVerdict(ctx); err != nil {
		t.Fatalf("SyncVerdict(failVerdict) unexpected error: %v", err)
	}
	report, cond := getReport(t, c, longNodeName)
	if report.Spec.Target.NodeName != longNodeName {
		t.Errorf("DiagnosticReport Spec = %+v, want NodeName=%q", report.Spec, longNodeName)
	}
	if len(report.Status.Results) != 1 || report.Status.Results[0].Outcome != accelhealthv1alpha1.OutcomeFailed {
		t.Errorf("DiagnosticReport Status.Results = %+v", report.Status.Results)
	}
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != string(accelhealthv1alpha1.ActionRebootOS) {
		t.Errorf("RecoveryRecommended condition = %+v, want Status=True Reason=RebootOS", cond)
	}

	// 3. Subsequent sync with unchanged file is a no-op, and deleting the DiagnosticReport while
	//    verdict.json is unchanged recreates it.
	if err := agent.SyncVerdict(ctx); err != nil {
		t.Fatalf("SyncVerdict(unchanged) unexpected error: %v", err)
	}
	if err := c.Delete(ctx, &report); err != nil {
		t.Fatalf("Delete(DiagnosticReport) unexpected error: %v", err)
	}
	if err := agent.SyncVerdict(ctx); err != nil {
		t.Fatalf("SyncVerdict(after delete) unexpected error: %v", err)
	}
	if report, _ = getReport(t, c, longNodeName); len(report.Status.Results) != 1 || report.Status.Results[0].Outcome != accelhealthv1alpha1.OutcomeFailed {
		t.Errorf("DiagnosticReport Status.Results after recreate = %+v, want the Failed result", report.Status.Results)
	}

	// 4. Run loop updates report when newer PASS_REPORT verdict is written and exits on context cancel.
	writeFile(t, verdictFile, `{"timestamp":"2026-11-05T21:10:00Z","report_type":"PASS_REPORT"}`)
	runCtx, cancel := context.WithTimeout(ctx, 25*time.Millisecond)
	defer cancel()
	if err := agent.Run(runCtx); err != nil {
		t.Fatalf("Run() unexpected error: %v", err)
	}
	report, cond = getReport(t, c, longNodeName)
	if report.Status.Results[0].Outcome != accelhealthv1alpha1.OutcomePassed {
		t.Errorf("Outcome after passing verdict = %q, want Passed", report.Status.Results[0].Outcome)
	}
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != ReasonNoRecoveryNeeded {
		t.Errorf("RecoveryRecommended condition after pass = %+v, want Status=False Reason=NoRecoveryNeeded", cond)
	}
}

// TestRecoveryCommands checks the two commands an admin may be told to run for an action: the one that
// asks GKE to perform it, and the one that records that it was performed outside GKE.
func TestRecoveryCommands(t *testing.T) {
	t.Parallel()
	tests := []struct {
		action accelhealthv1alpha1.RemediationAction
		want   string
	}{
		{action: accelhealthv1alpha1.ActionRebootOS, want: "kubectl label node n1 cloud.google.com/perform-reboot=true"},
		{action: accelhealthv1alpha1.ActionTriggerMaintenance, want: "kubectl label node n1 cloud.google.com/perform-maintenance=true"},
		{action: accelhealthv1alpha1.ActionReportAndRepair, want: ""},
		{action: accelhealthv1alpha1.ActionRestartWorkload, want: ""},
		{action: accelhealthv1alpha1.ActionHold, want: ""},
		{action: "Unknown", want: ""},
	}
	for _, tc := range tests {
		t.Run(string(tc.action), func(t *testing.T) {
			t.Parallel()
			if got := GKERecoveryCommand("n1", tc.action); got != tc.want {
				t.Errorf("GKERecoveryCommand(n1, %s) = %q, want %q", tc.action, got, tc.want)
			}
			wantPerformed := "kubectl annotate node n1 accelhealth.google.com/recovery-performed=" + string(tc.action)
			if got := RecoveryPerformedCommand("n1", tc.action); got != wantPerformed {
				t.Errorf("RecoveryPerformedCommand(n1, %s) = %q, want %q", tc.action, got, wantPerformed)
			}
		})
	}
}

func TestGKECustomerMessage(t *testing.T) {
	t.Parallel()
	const (
		reboot          = "kubectl label node n1 cloud.google.com/perform-reboot=true"
		rebootPerformed = "kubectl annotate node n1 accelhealth.google.com/recovery-performed=RebootOS"
		maintenance     = "kubectl label node n1 cloud.google.com/perform-maintenance=true"
		held            = "kubectl annotate node n1 accelhealth.google.com/recovery-performed=Hold"
		rerunByHand     = "run 'sudo gpu-health-recovery run' again with the same flags as this run, without --resume-after-recovery."
		rerunOnK8s      = "run '" + held + "' so the health check runs again."
	)
	tests := []struct {
		name       string
		msg        string
		command    string
		ghrCommand string
		performed  string
		want       string
	}{
		{
			name:    "resume_template_gets_the_gke_command_and_automatic_revalidation",
			msg:     "Detected gpu_xid_119 on the node. Follow these steps: (1) Drain the node and stop running GPU workloads. (2) Run the command listed in 'recovery_command' field. (3) After the command completes and the instance is back up, run 'sudo gpu-health-recovery run' again with the same flags as this run, adding or updating --resume-after-recovery=reboot-os, to re-validate GPU health.",
			command: reboot,
			want:    "Detected gpu_xid_119 on the node. Follow these steps: (1) Drain the node and stop running GPU workloads. (2) Run '" + reboot + "'. (3) After the command completes and the instance is back up, GKE runs the health check again automatically to re-validate GPU health.",
		},
		{
			name:    "terminal_template_gets_the_gke_command_and_automatic_restart",
			msg:     "Unrecoverable fault detected (emergent_maintenance_pending on the node). Follow these steps: (1) Drain the node and move workloads off this instance. (2) Run the command listed in 'recovery_command' field. (3) After the issue is resolved, " + rerunByHand,
			command: maintenance,
			want:    "Unrecoverable fault detected (emergent_maintenance_pending on the node). Follow these steps: (1) Drain the node and move workloads off this instance. (2) Run '" + maintenance + "'. (3) After the issue is resolved, GKE runs the health check again automatically.",
		},
		{
			name:      "action_without_a_gke_command_drops_the_recovery_command_step_and_reruns_once_recorded",
			msg:       "Unrecoverable fault detected (nvlink_fabric_health on GPU (GPU-1111)). Follow these steps: (1) Hold this node: keep it drained and do not repair or report it on its own yet (recommended: 3). (2) Drain the node and move workloads off this instance. (3) Run the command listed in 'recovery_command' field. (4) After the issue is resolved, " + rerunByHand,
			performed: held,
			want:      "Unrecoverable fault detected (nvlink_fabric_health on GPU (GPU-1111)). Follow these steps: (1) Hold this node: keep it drained and do not repair or report it on its own yet (recommended: 3). (2) Drain the node and move workloads off this instance. (3) After the issue is resolved, " + rerunOnK8s,
		},
		{
			name:    "resume_template_before_cl_1029152583",
			msg:     "Detected gpu_xid_119 on GPU 0 (0000:01:00). Follow these steps: (1) Drain the node and stop running GPU workloads. (2) Run the command listed in 'recovery_command' field. (3) After the command completes and the instance is back up, run 'sudo gpu-health-recovery run --resume-after-recovery=reboot-os' to re-validate GPU health.",
			command: reboot,
			want:    "Detected gpu_xid_119 on GPU 0 (0000:01:00). Follow these steps: (1) Drain the node and stop running GPU workloads. (2) Run '" + reboot + "'. (3) After the command completes and the instance is back up, GKE runs the health check again automatically to re-validate GPU health.",
		},
		{
			name:    "terminal_template_before_cl_1029152583",
			msg:     "Unrecoverable fault detected (gpu_xid_79 on GPU 3). Follow these steps: (1) Drain the node and move workloads off this instance. (2) Run the command listed in 'recovery_command' field. (3) This recovery journey is complete. After the issue is resolved, run 'sudo gpu-health-recovery run' to start a new health check journey.",
			command: maintenance,
			want:    "Unrecoverable fault detected (gpu_xid_79 on GPU 3). Follow these steps: (1) Drain the node and move workloads off this instance. (2) Run '" + maintenance + "'. (3) This recovery journey is complete. After the issue is resolved, GKE runs the health check again automatically to start a new health check journey.",
		},
		{
			name:    "number_in_the_intro_is_not_a_step",
			msg:     "Detected link_down on port (7) of the node. Follow these steps: (1) Drain the node. (2) Run the command listed in 'recovery_command' field. (3) Wait.",
			command: reboot,
			want:    "Detected link_down on port (7) of the node. Follow these steps: (1) Drain the node. (2) Run '" + reboot + "'. (3) Wait.",
		},
		{
			name:      "number_inside_a_step_is_not_a_step_and_is_not_renumbered",
			msg:       "Fault. Follow these steps: (1) Hold this node until (3) or more nodes of the domain are held, then wait (30) seconds. (2) Run the command listed in 'recovery_command' field. (3) After the issue is resolved, " + rerunByHand,
			performed: held,
			want:      "Fault. Follow these steps: (1) Hold this node until (3) or more nodes of the domain are held, then wait (30) seconds. (2) After the issue is resolved, " + rerunOnK8s,
		},
		{
			name:      "step_that_says_more_than_to_run_recovery_command_is_kept_without_a_gke_command",
			msg:       "Fault. Follow these steps: (1) Drain the node, then run the command listed in 'recovery_command' field. (2) After the issue is resolved, " + rerunByHand,
			performed: held,
			want:      "Fault. Follow these steps: (1) Drain the node, then run the command listed in 'recovery_command' field. (2) After the issue is resolved, " + rerunOnK8s,
		},
		{
			name:    "reworded_message_gets_the_gke_command_appended",
			msg:     "Reboot the node.",
			command: reboot,
			want:    "Reboot the node. On GKE, run '" + reboot + "'.",
		},
		{
			name:      "reworded_message_gets_the_command_that_records_the_action_appended",
			msg:       "Hold the node",
			performed: held,
			want:      "Hold the node. After the recovery, " + rerunOnK8s,
		},
		{
			name:       "dual_cluster_command_rewrites_step_and_rerun_for_gke_and_non_gke",
			msg:        "Detected gpu_xid_119 on the node. Follow these steps: (1) Drain the node. (2) Run the command listed in 'recovery_command' field. (3) After the command completes, run 'sudo gpu-health-recovery run' again with the same flags as this run, adding or updating --resume-after-recovery=reboot-os, to re-validate GPU health.",
			command:    reboot,
			ghrCommand: "sudo systemctl reboot",
			performed:  rebootPerformed,
			want:       "Detected gpu_xid_119 on the node. Follow these steps: (1) Drain the node. (2) For GKE clusters, run '" + reboot + "'; for non-GKE clusters, run 'sudo systemctl reboot'. (3) After the command completes, on GKE the health check runs again automatically; on non-GKE clusters, run '" + rebootPerformed + "' so the health check runs again to re-validate GPU health.",
		},
		{
			name:       "dual_cluster_command_appends_both_when_template_has_no_placeholders",
			msg:        "Reboot the node.",
			command:    reboot,
			ghrCommand: "sudo systemctl reboot",
			performed:  rebootPerformed,
			want:       "Reboot the node. For GKE clusters, run '" + reboot + "'; for non-GKE clusters, run 'sudo systemctl reboot'. After the recovery, on GKE the health check runs again automatically; on non-GKE clusters, run '" + rebootPerformed + "' so the health check runs again.",
		},
		{
			name: "message_that_is_only_the_recovery_command_reference_is_kept_without_a_gke_command",
			msg:  "Run the command listed in 'recovery_command' field.",
			want: "Run the command listed in 'recovery_command' field.",
		},
		{
			name: "message_with_only_the_recovery_command_step_is_kept_without_a_gke_command",
			msg:  " (1) Run the command listed in 'recovery_command' field.",
			want: " (1) Run the command listed in 'recovery_command' field.",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := gkeCustomerMessage(tc.msg, tc.command, tc.ghrCommand, tc.performed); got != tc.want {
				t.Errorf("gkeCustomerMessage() =\n%q\nwant\n%q", got, tc.want)
			}
		})
	}
}

func TestAgentSyncDirective(t *testing.T) {
	t.Parallel()
	makeReport := func(recStatus metav1.ConditionStatus, recoveryStateJSON string) *accelhealthv1alpha1.DiagnosticReport {
		rep := &accelhealthv1alpha1.DiagnosticReport{
			ObjectMeta: metav1.ObjectMeta{Name: "node-1"},
			Spec:       accelhealthv1alpha1.DiagnosticReportSpec{Target: accelhealthv1alpha1.ReportTarget{NodeName: "node-1"}},
		}
		if recoveryStateJSON != "" {
			rep.Annotations = map[string]string{AnnotationRecoveryState: recoveryStateJSON}
		}
		rep.Status.Conditions = []metav1.Condition{{
			Type:   accelhealthv1alpha1.ReportConditionRecoveryRecommended,
			Status: recStatus,
			Reason: string(accelhealthv1alpha1.ActionRebootOS),
		}}
		return rep
	}

	tests := []struct {
		name          string
		report        *accelhealthv1alpha1.DiagnosticReport
		currentBootID string
		node          *corev1.Node
		// identity is what the agent holds before the sync, when it is not read from node.
		identity    NodeIdentity
		wantErr     bool
		wantGated   bool
		wantContent string
	}{
		{
			name:          "missing_diagnostic_report_writes_empty_resume_action",
			report:        nil,
			currentBootID: "boot-1",
			wantContent:   "RESUME_ACTION=\n",
		},
		{
			name:          "recovery_recommended_false_ignores_stale_recovery_state_and_writes_empty_resume_action",
			report:        makeReport(metav1.ConditionFalse, `{"baselineBootID":"boot-old","performedAction":"RebootOS"}`),
			currentBootID: "boot-new",
			wantContent:   "RESUME_ACTION=\n",
		},
		{
			name:          "post_reboot_startup_gate_holds_off_when_baseline_boot_id_mismatches_current_boot_id",
			report:        makeReport(metav1.ConditionTrue, `{"baselineBootID":"boot-old"}`),
			currentBootID: "boot-new",
			wantGated:     true,
		},
		{
			name:          "matching_boot_id_maps_reboot_os_to_guest_os_reboot",
			report:        makeReport(metav1.ConditionTrue, `{"baselineBootID":"boot-new","performedAction":"RebootOS"}`),
			currentBootID: "boot-new",
			wantContent:   "RESUME_ACTION=reboot-os\n",
		},
		{
			name:          "matching_boot_id_maps_trigger_maintenance_to_empty_resume_action_after_terminal_escalation",
			report:        makeReport(metav1.ConditionTrue, `{"baselineBootID":"boot-1","performedAction":"TriggerMaintenance"}`),
			currentBootID: "boot-1",
			wantContent:   "RESUME_ACTION=\n",
		},
		{
			name:          "matching_boot_id_maps_report_and_repair_to_empty_resume_action_after_terminal_escalation",
			report:        makeReport(metav1.ConditionTrue, `{"baselineBootID":"boot-1","performedAction":"ReportAndRepair"}`),
			currentBootID: "boot-1",
			wantContent:   "RESUME_ACTION=\n",
		},
		{
			name:          "matching_boot_id_maps_restart_workload_to_restart_workload",
			report:        makeReport(metav1.ConditionTrue, `{"baselineBootID":"boot-1","performedAction":"RestartWorkload"}`),
			currentBootID: "boot-1",
			wantContent:   "RESUME_ACTION=restart-workload\n",
		},
		{
			name:          "matching_boot_id_maps_hold_to_empty_resume_action_after_terminal_action",
			report:        makeReport(metav1.ConditionTrue, `{"baselineBootID":"boot-1","performedAction":"Hold"}`),
			currentBootID: "boot-1",
			wantContent:   "RESUME_ACTION=\n",
		},
		{
			name:          "node_identity_follows_the_resume_action",
			report:        makeReport(metav1.ConditionTrue, `{"baselineBootID":"boot-1","performedAction":"RebootOS"}`),
			currentBootID: "boot-1",
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "node-1", Labels: map[string]string{labelAccelerator: "nvidia-gb200"}},
				Spec:       corev1.NodeSpec{ProviderID: "gce://p/us-central1-b/node-1"},
			},
			wantContent: "RESUME_ACTION=reboot-os\nPLATFORM=gb200\nINSTANCE_NAME=node-1\nZONE=us-central1-b\n",
		},
		{
			// The last guard of directive.env, which the check container sources: whatever the identity
			// holds, only Compute Engine resource names are written.
			name:          "identity_values_with_a_meaning_to_a_shell_are_left_out",
			currentBootID: "boot-1",
			identity:      NodeIdentity{Platform: "gb200; reboot", InstanceName: "$(hostname)", Zone: "us-central1-b"},
			wantContent:   "RESUME_ACTION=\nZONE=us-central1-b\n",
		},
		{
			name:          "empty_or_unknown_performed_action_writes_empty_resume_action",
			report:        makeReport(metav1.ConditionTrue, `{"baselineBootID":"boot-1","performedAction":"UnknownAction"}`),
			currentBootID: "boot-1",
			wantContent:   "RESUME_ACTION=\n",
		},
		{
			name:          "corrupt_recovery_state_json_returns_error_without_writing_directive",
			report:        makeReport(metav1.ConditionTrue, `{"baselineBootID": broken`),
			currentBootID: "boot-1",
			wantErr:       true,
			wantGated:     true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			builder := newClientBuilder(t)
			if tc.report != nil {
				builder = builder.WithObjects(tc.report)
			}
			if tc.node != nil {
				builder = builder.WithObjects(tc.node)
			}
			directiveFile := filepath.Join(t.TempDir(), "directive.env")
			agent := newTestAgent(t, Config{Client: builder.Build(), DirectiveFile: directiveFile, CurrentBootID: tc.currentBootID})
			agent.identity = tc.identity

			err := agent.SyncDirective(ctx)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("SyncDirective() = nil, want error")
				}
			} else if err != nil {
				t.Fatalf("SyncDirective() unexpected error: %v", err)
			}

			raw, readErr := os.ReadFile(directiveFile)
			if tc.wantGated {
				if !os.IsNotExist(readErr) {
					t.Fatalf("expected %q to not exist when gated, got content=%q err=%v", directiveFile, string(raw), readErr)
				}
				return
			}
			if readErr != nil {
				t.Fatalf("ReadFile(%q) unexpected error: %v", directiveFile, readErr)
			}
			if string(raw) != tc.wantContent {
				t.Errorf("directiveFile content = %q, want %q", string(raw), tc.wantContent)
			}

			// Verify second SyncDirective call is an idempotent no-op.
			if err := agent.SyncDirective(ctx); err != nil {
				t.Fatalf("second SyncDirective() unexpected error: %v", err)
			}
		})
	}
}

// decodeRnRPatch returns the fault-behavior label and the decoded fault-description annotation of the
// kubectl patch command the sidecar builds for ReportAndRepair on node.
func decodeRnRPatch(t *testing.T, node, cmd string) (string, map[string]any) {
	t.Helper()
	patch, ok := strings.CutPrefix(cmd, "kubectl patch node "+node+" --type=merge -p '")
	if !ok || !strings.HasSuffix(patch, "'") {
		t.Fatalf("command = %q, want kubectl patch node %s --type=merge -p '<patch>'", cmd, node)
	}
	patch = strings.TrimSuffix(patch, "'")
	if strings.Contains(patch, "'") {
		t.Fatalf("patch %q has a single quote, so it is not one shell word", patch)
	}
	var decoded struct {
		Metadata struct {
			Labels      map[string]string `json:"labels"`
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal([]byte(patch), &decoded); err != nil {
		t.Fatalf("patch %q is not JSON: %v", patch, err)
	}
	var description map[string]any
	if raw := decoded.Metadata.Annotations[annotationFaultDescription]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &description); err != nil {
			t.Fatalf("fault description %q is not a JSON object: %v", raw, err)
		}
	}
	return decoded.Metadata.Labels[labelFaultBehavior], description
}

// TestParseVerdictToResultOnRealReports parses what the real gpu-health-recovery binary prints: the
// captures in testdata/ghr (see its README.md) and, written here because they are short, a plain pass
// and the error document of a run that produced no report.
//
//gocyclo:ignore
func TestParseVerdictToResultOnRealReports(t *testing.T) {
	t.Parallel()
	const (
		node = "gke-a4x-pool-node-1"
		gpu  = "GPU GPU-dc4673cd-733a-653c-d8d3-c0b406b93e91: "
	)
	tests := []struct {
		// name is the file in testdata/ghr, unless doc is set.
		name          string
		doc           string
		wantOutcome   accelhealthv1alpha1.TestExecutionOutcome
		wantErrorCode string
		wantMessage   string
		// wantStatus is empty when the report must not touch RecoveryRecommended.
		wantStatus metav1.ConditionStatus
		wantReason string
		// wantCondMessage is empty for ReportAndRepair, where wantBehavior and wantChecks describe the
		// patch command that is the message.
		wantCondMessage string
		wantBehavior    string
		wantChecks      int
	}{
		{
			name:            "pass",
			doc:             `{"schema_version": "v1", "timestamp": "2026-12-04T17:59:03Z", "report_type": "PASS_REPORT", "journey_status": "CLOSED", "latest_detection_result": {"status": "HEALTHY", "pass_count": 68, "no_result_count": 0, "fail_count": 0}}`,
			wantOutcome:     accelhealthv1alpha1.OutcomePassed,
			wantMessage:     "All GPU health checks passed",
			wantStatus:      metav1.ConditionFalse,
			wantReason:      ReasonNoRecoveryNeeded,
			wantCondMessage: "All passive health checks passed",
		},
		{
			name:            "pass_no_result.json",
			wantOutcome:     accelhealthv1alpha1.OutcomePassed,
			wantMessage:     "No GPU health check failed; 2 had no result: rdma_linkflap_fatal,gpu_xid_79",
			wantStatus:      metav1.ConditionFalse,
			wantReason:      ReasonNoRecoveryNeeded,
			wantCondMessage: "All passive health checks passed",
		},
		{
			name:            "reboot.json",
			wantOutcome:     accelhealthv1alpha1.OutcomeFailed,
			wantErrorCode:   "gpu_xid_119",
			wantMessage:     "GPU Xid 119 detected: GSP RPC timeout.",
			wantStatus:      metav1.ConditionTrue,
			wantReason:      string(accelhealthv1alpha1.ActionRebootOS),
			wantCondMessage: "Detected gpu_xid_119 on the node. Follow these steps: (1) Drain the node and stop running GPU workloads. (2) For GKE clusters, run 'kubectl label node " + node + " cloud.google.com/perform-reboot=true'; for non-GKE clusters, run 'sudo systemctl reboot'. (3) After the command completes and the instance is back up, on GKE the health check runs again automatically; on non-GKE clusters, run 'kubectl annotate node " + node + " accelhealth.google.com/recovery-performed=RebootOS' so the health check runs again to re-validate GPU health.",
		},
		{
			// Three failed checks with three fault behaviors, of which the most severe is reported.
			name:          "report_faulty_host.json",
			wantOutcome:   accelhealthv1alpha1.OutcomeFailed,
			wantErrorCode: "gpu_xid_119,gpu_power_limit,nvlink_fabric_health",
			wantMessage: gpu + "current power limit 1200 W, expected 1400 W.," + gpu + "enforced power limit 1200 W, expected 1400 W.,GPU Xid 119 detected: GSP RPC timeout.," +
				gpu + "NVLink fabric bandwidth is not Full.," + gpu + "NVLink fabric route recovery is in progress.," + gpu + "NVLink fabric has an unhealthy route.," + gpu + "NVLink fabric access timeout recovery is active.",
			wantStatus:   metav1.ConditionTrue,
			wantReason:   string(accelhealthv1alpha1.ActionReportAndRepair),
			wantBehavior: "unrecoverable_gpu_error",
			wantChecks:   3,
		},
		{
			name:          "hold.json",
			wantOutcome:   accelhealthv1alpha1.OutcomeFailed,
			wantErrorCode: "nvlink_fabric_health",
			wantMessage:   gpu + "NVLink fabric bandwidth is not Full.," + gpu + "NVLink fabric route recovery is in progress.," + gpu + "NVLink fabric has an unhealthy route.," + gpu + "NVLink fabric access timeout recovery is active.",
			wantStatus:    metav1.ConditionTrue,
			wantReason:    string(accelhealthv1alpha1.ActionHold),
			wantCondMessage: "Unrecoverable fault detected (nvlink_fabric_health on GPU (GPU-dc4673cd-733a-653c-d8d3-c0b406b93e91)). Follow these steps: (1) Hold this node: keep it drained and do not repair or report it on its own yet. Once a threshold number of other nodes in the same NVLink domain have also reached hold (recommended: 3), have the whole domain repaired together by reporting the sub-block as faulty (https://docs.cloud.google.com/ai-hypercomputer/docs/manage/report-faulty-sub-block) or opening a support ticket. (2) Drain the node and move workloads off this instance. " +
				"(3) After the issue is resolved, run 'kubectl annotate node " + node + " accelhealth.google.com/recovery-performed=Hold' so the health check runs again.",
		},
		{
			name:            "emergent_maintenance.json",
			wantOutcome:     accelhealthv1alpha1.OutcomeFailed,
			wantErrorCode:   "emergent_maintenance_pending",
			wantMessage:     "emergent_maintenance_pending failed",
			wantStatus:      metav1.ConditionTrue,
			wantReason:      string(accelhealthv1alpha1.ActionTriggerMaintenance),
			wantCondMessage: "Unrecoverable fault detected (emergent_maintenance_pending on the node). Follow these steps: (1) Drain the node and move workloads off this instance. (2) For GKE clusters, run 'kubectl label node " + node + " cloud.google.com/perform-maintenance=true'; for non-GKE clusters, run 'gcloud compute instances perform-maintenance " + node + " --zone=us-central1-b'. (3) After the issue is resolved, on GKE the health check runs again automatically; on non-GKE clusters, run 'kubectl annotate node " + node + " accelhealth.google.com/recovery-performed=TriggerMaintenance' so the health check runs again.",
		},
		{
			// A resume with no journey to resume: exit status 1.
			name:          "error_no_open_journey",
			doc:           `{"error": "no open journey to resume; run without --resume-after-recovery to start a new check"}`,
			wantOutcome:   accelhealthv1alpha1.OutcomeUnknown,
			wantErrorCode: ErrorCodeCheckError,
			wantMessage:   "GPU health check did not complete: no open journey to resume; run without --resume-after-recovery to start a new check",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			raw := []byte(tc.doc)
			if tc.doc == "" {
				var err error
				if raw, err = os.ReadFile(filepath.Join("testdata", "ghr", tc.name)); err != nil {
					t.Fatalf("reading golden file: %v", err)
				}
			}
			rec, cond, err := ParseVerdictToResult(node, "gpu-health", raw)
			if err != nil {
				t.Fatalf("ParseVerdictToResult() unexpected error: %v", err)
			}
			if rec.Outcome != tc.wantOutcome || rec.ErrorCode != tc.wantErrorCode || rec.Message != tc.wantMessage || rec.LastRunTime.IsZero() {
				t.Errorf("result = %+v, want Outcome %q ErrorCode %q Message %q and a LastRunTime", rec, tc.wantOutcome, tc.wantErrorCode, tc.wantMessage)
			}
			if tc.wantStatus == "" {
				if cond != nil {
					t.Errorf("condition = %+v, want none", cond)
				}
				return
			}
			if cond == nil || cond.Status != tc.wantStatus || cond.Reason != tc.wantReason {
				t.Fatalf("condition = %+v, want Status=%q Reason=%q", cond, tc.wantStatus, tc.wantReason)
			}
			// Unrewritten standalone-VM placeholders must not reach Kubernetes users.
			for _, unrewritten := range []string{"gpu-health-recovery run", "'recovery_command'"} {
				if strings.Contains(cond.Message, unrewritten) {
					t.Errorf("condition Message %q contains %q", cond.Message, unrewritten)
				}
			}
			if tc.wantBehavior == "" {
				if cond.Message != tc.wantCondMessage {
					t.Errorf("condition Message =\n%q\nwant\n%q", cond.Message, tc.wantCondMessage)
				}
				return
			}
			rest, ok := strings.CutPrefix(cond.Message, DualClusterGKEPrefix)
			gkeCmd, nonGKECmd, sepOK := strings.Cut(rest, DualClusterNonGKESeparator)
			if !ok || !sepOK || !strings.HasSuffix(nonGKECmd, DualClusterSuffix) {
				t.Fatalf("condition Message = %q, want dual-cluster GKE + non-GKE commands", cond.Message)
			}
			nonGKECmd = strings.TrimSuffix(nonGKECmd, DualClusterSuffix)
			if !strings.HasPrefix(nonGKECmd, "gcloud compute instances report-host-as-faulty "+node+" ") {
				t.Errorf("non-GKE command = %q, want gcloud report-host-as-faulty for %s", nonGKECmd, node)
			}
			behavior, description := decodeRnRPatch(t, node, gkeCmd)
			if behavior != tc.wantBehavior {
				t.Errorf("fault behavior = %q, want %q", behavior, tc.wantBehavior)
			}
			checks, _ := description["health_checks"].([]any)
			if len(checks) != tc.wantChecks || description["version"] != "1.1" {
				t.Errorf("fault description = %v, want version 1.1 and %d health checks", description, tc.wantChecks)
			}
			if logPath, _ := description["log_path"].(string); !strings.HasPrefix(logPath, "/var/log/gpu-health-recovery/journey_logs/") {
				t.Errorf("fault description log_path = %q, want a path under /var/log/gpu-health-recovery/journey_logs/", logPath)
			}
			if taken, _ := description["recovery_actions_taken"].([]any); len(taken) != 1 {
				t.Errorf("fault description recovery_actions_taken = %v, want the one reboot", description["recovery_actions_taken"])
			}
		})
	}
}

// TestNodeIdentity checks the identity derived from a Node, both from the object (NodeIdentityFromNode)
// and read through a client (ResolveNodeIdentity).
func TestNodeIdentity(t *testing.T) {
	t.Parallel()
	node := func(providerID, accelerator string) *corev1.Node {
		n := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "node-1"},
			Spec:       corev1.NodeSpec{ProviderID: providerID},
		}
		if accelerator != "" {
			n.Labels = map[string]string{labelAccelerator: accelerator}
		}
		return n
	}
	tests := []struct {
		name string
		node *corev1.Node
		want NodeIdentity
	}{
		{
			name: "a4x_node",
			node: node("gce://my-project/us-central1-b/gke-c1-a4x-pool-8254c62a-109l", "nvidia-gb200"),
			want: NodeIdentity{Platform: "gb200", InstanceName: "gke-c1-a4x-pool-8254c62a-109l", Zone: "us-central1-b"},
		},
		{
			name: "a4x_max_node_in_a_domain_scoped_project",
			node: node("gce://example.com:my-project/europe-west4-a/instance-1", "nvidia-gb300"),
			want: NodeIdentity{Platform: "gb300", InstanceName: "instance-1", Zone: "europe-west4-a"},
		},
		{
			name: "node_the_cloud_controller_has_not_initialized_yet_has_no_instance_name_or_zone",
			node: node("", "nvidia-gb200"),
			want: NodeIdentity{Platform: "gb200"},
		},
		{
			name: "provider_id_of_another_cloud_is_ignored",
			node: node("aws:///us-west-2a/i-0123456789abcdef0", "nvidia-gb200"),
			want: NodeIdentity{Platform: "gb200"},
		},
		{
			name: "provider_id_with_another_number_of_parts_is_ignored",
			node: node("gce://p/us-central1-b/node-1/extra", "nvidia-gb200"),
			want: NodeIdentity{Platform: "gb200"},
		},
		{
			name: "node_without_an_accelerator_label_has_no_platform",
			node: node("gce://p/us-central1-b/node-1", ""),
			want: NodeIdentity{InstanceName: "node-1", Zone: "us-central1-b"},
		},
		{
			name: "accelerator_of_another_vendor_is_passed_on_for_the_health_check_to_reject",
			node: node("gce://p/us-central1-b/node-1", "tpu-v5-lite"),
			want: NodeIdentity{Platform: "tpu-v5-lite", InstanceName: "node-1", Zone: "us-central1-b"},
		},
		{
			name: "values_that_are_not_a_compute_engine_resource_name_are_left_empty",
			node: node("gce://p/us-central1-b;reboot/$(id)", "nvidia-GB200"),
			want: NodeIdentity{},
		},
		{
			name: "instance_name_that_starts_with_a_digit_is_left_empty",
			node: node("gce://p/us-central1-b/9node", "nvidia-gb200"),
			want: NodeIdentity{Platform: "gb200", Zone: "us-central1-b"},
		},
		{
			// Without a Node there is no identity, and reading it is an error.
			name: "nil_node",
			node: nil,
			want: NodeIdentity{},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := NodeIdentityFromNode(tc.node)
			if got != tc.want {
				t.Errorf("NodeIdentityFromNode() = %+v, want %+v", got, tc.want)
			}
			if wantComplete := tc.want.Platform != "" && tc.want.InstanceName != "" && tc.want.Zone != ""; got.Complete() != wantComplete {
				t.Errorf("Complete() = %t, want %t for %+v", got.Complete(), wantComplete, got)
			}

			builder := newClientBuilder(t)
			if tc.node != nil {
				builder = builder.WithObjects(tc.node)
			}
			got, err := ResolveNodeIdentity(context.Background(), builder.Build(), "node-1")
			if got != tc.want || (err != nil) != (tc.node == nil) {
				t.Errorf("ResolveNodeIdentity() = %+v, %v, want %+v and error=%t", got, err, tc.want, tc.node == nil)
			}
		})
	}
}

// TestAgentSyncVerdictOnCheckError checks that a run without a report shows up in the DiagnosticReport and
// neither clears nor invents a recovery recommendation.
//
//gocyclo:ignore
func TestAgentSyncVerdictOnCheckError(t *testing.T) {
	t.Parallel()
	c := newClientBuilder(t).Build()
	verdictFile := filepath.Join(t.TempDir(), "verdict.json")
	agent := newTestAgent(t, Config{Client: c, VerdictFile: verdictFile})
	// sync publishes verdict and returns the result and the RecoveryRecommended condition of the report.
	sync := func(verdict string) (accelhealthv1alpha1.DiagnosticResultRecord, *metav1.Condition) {
		t.Helper()
		writeFile(t, verdictFile, verdict)
		if err := agent.SyncVerdict(context.Background()); err != nil {
			t.Fatalf("SyncVerdict() unexpected error: %v", err)
		}
		report, cond := getReport(t, c, "node-1")
		if len(report.Status.Results) != 1 {
			t.Fatalf("Status.Results = %+v, want one result", report.Status.Results)
		}
		return report.Status.Results[0], cond
	}

	// 1. An error before any report: the result is Unknown and there is no recommendation.
	rec, cond := sync(`{"timestamp": "2026-11-05T21:00:00Z", "error": "gpu-health-recovery: --platform needs a value"}`)
	if rec.Outcome != accelhealthv1alpha1.OutcomeUnknown || rec.ErrorCode != ErrorCodeCheckError || cond != nil {
		t.Errorf("after an error with no report: result = %+v, condition = %+v, want Unknown/%s and no condition", rec, cond, ErrorCodeCheckError)
	}

	// 2. A failure, then an error: the recommendation of the failure stays.
	const failure = `{"timestamp": "2026-11-05T21:03:00Z", "report_type": "RECOVERY_REPORT", "recovery_guide": {"action_id": "reboot-os"}}`
	rec, cond = sync(failure)
	if rec.Outcome != accelhealthv1alpha1.OutcomeFailed || cond == nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("after a failure: result = %+v, condition = %+v, want Failed and RecoveryRecommended=True", rec, cond)
	}
	rec, cond = sync(`{"timestamp": "2026-11-05T21:06:00Z", "error": "another gpu-health-recovery instance is running"}`)
	if rec.Outcome != accelhealthv1alpha1.OutcomeUnknown || rec.Message != "GPU health check did not complete: another gpu-health-recovery instance is running" {
		t.Errorf("after an error: result = %+v, want Unknown with the error as Message", rec)
	}
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != string(accelhealthv1alpha1.ActionRebootOS) {
		t.Errorf("after an error: condition = %+v, want RecoveryRecommended=True/RebootOS unchanged", cond)
	}

	// 3. The tool prints the failure again, with the time of its own run: it replaces the error.
	rec, cond = sync(failure)
	if got := rec.LastRunTime.UTC().Format(time.RFC3339); rec.Outcome != accelhealthv1alpha1.OutcomeFailed || got != "2026-11-05T21:03:00Z" {
		t.Errorf("after the failure is printed again: result = %+v, want Failed with LastRunTime 2026-11-05T21:03:00Z", rec)
	}
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != string(accelhealthv1alpha1.ActionRebootOS) {
		t.Errorf("after the failure is printed again: condition = %+v, want RecoveryRecommended=True/RebootOS", cond)
	}

	// 4. A pass clears both.
	rec, cond = sync(`{"timestamp": "2026-11-05T21:09:00Z", "report_type": "PASS_REPORT"}`)
	if rec.Outcome != accelhealthv1alpha1.OutcomePassed || rec.ErrorCode != "" || cond == nil || cond.Status != metav1.ConditionFalse {
		t.Errorf("after a pass: result = %+v, condition = %+v, want Passed and RecoveryRecommended=False", rec, cond)
	}

	// 5. A report older than the stored report is still ignored.
	rec, cond = sync(failure)
	if rec.Outcome != accelhealthv1alpha1.OutcomePassed || cond == nil || cond.Status != metav1.ConditionFalse {
		t.Errorf("after an older report: result = %+v, condition = %+v, want Passed and RecoveryRecommended=False unchanged", rec, cond)
	}
}

// TestAgentSyncDirectiveCompletesTheNodeIdentity checks that the agent reads the Node again until the
// cloud controller has set spec.providerID, and never after that.
func TestAgentSyncDirectiveCompletesTheNodeIdentity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1", Labels: map[string]string{labelAccelerator: "nvidia-gb200"}}}
	nodeReads := 0
	c := newClientBuilder(t).WithObjects(node).WithInterceptorFuncs(onNodeRead(func() { nodeReads++ })).Build()

	directiveFile := filepath.Join(t.TempDir(), "directive.env")
	agent := newTestAgent(t, Config{Client: c, DirectiveFile: directiveFile})
	clock := time.Date(2026, 11, 5, 21, 0, 0, 0, time.UTC)
	agent.now = func() time.Time { return clock }
	// syncAfter moves the clock forward by wait and checks directive.env and the number of Node reads so far.
	syncAfter := func(wait time.Duration, wantReads int, wantContent string) {
		t.Helper()
		clock = clock.Add(wait)
		if err := agent.SyncDirective(ctx); err != nil {
			t.Fatalf("SyncDirective() unexpected error: %v", err)
		}
		raw, err := os.ReadFile(directiveFile)
		if err != nil {
			t.Fatalf("ReadFile() unexpected error: %v", err)
		}
		if string(raw) != wantContent || nodeReads != wantReads {
			t.Errorf("after %s: directive = %q with %d Node reads, want %q with %d", wait, raw, nodeReads, wantContent, wantReads)
		}
	}

	// 1. The Node has no providerID yet: the directive has the platform only.
	const incomplete = "RESUME_ACTION=\nPLATFORM=gb200\n"
	syncAfter(0, 1, incomplete)

	// 2. The cloud controller sets the providerID. The agent reads the Node again after its wait, not before.
	node.Spec.ProviderID = "gce://p/us-central1-b/node-1"
	if err := c.Update(ctx, node); err != nil {
		t.Fatalf("Update(Node) unexpected error: %v", err)
	}
	const complete = "RESUME_ACTION=\nPLATFORM=gb200\nINSTANCE_NAME=node-1\nZONE=us-central1-b\n"
	syncAfter(identityRetryMin-time.Second, 1, incomplete)
	syncAfter(time.Second, 2, complete)

	// 3. A complete identity is final: the Node is not read again.
	if err := c.Delete(ctx, node); err != nil {
		t.Fatalf("Delete(Node) unexpected error: %v", err)
	}
	syncAfter(time.Hour, 2, complete)
}

// TestAgentSyncDirectiveBacksOffReadingAnIncompleteNodeIdentity checks the wait between two reads of a
// Node whose identity stays incomplete: it doubles from identityRetryMin up to identityRetryMax, and it
// counts from the end of a read.
func TestAgentSyncDirectiveBacksOffReadingAnIncompleteNodeIdentity(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// readTakes is how long each read of the Node takes, and syncFor how long the agent is run.
		readTakes time.Duration
		syncFor   time.Duration
		// want is when each read starts, counted from the first.
		want []time.Duration
	}{
		{
			// Waits of 2s, 4s, ... 256s, then 5m each.
			name:    "wait_doubles_up_to_the_maximum",
			syncFor: 20 * time.Minute,
			want: []time.Duration{0, 2 * time.Second, 6 * time.Second, 14 * time.Second, 30 * time.Second, 62 * time.Second,
				126 * time.Second, 254 * time.Second, 510 * time.Second, 810 * time.Second, 1110 * time.Second},
		},
		{
			// Each read runs into its timeout. Were the wait counted from the start of the read, the
			// first waits of 2s, 4s and 8s would be over when the read returns.
			name:      "wait_counts_from_the_end_of_a_slow_read",
			readTakes: identityReadTimeout,
			syncFor:   2 * time.Minute,
			want:      []time.Duration{0, 12 * time.Second, 26 * time.Second, 44 * time.Second, 70 * time.Second, 112 * time.Second},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			start := time.Date(2026, 11, 5, 21, 0, 0, 0, time.UTC)
			clock := start
			var readsAt []time.Duration
			// There is no Node: every read fails, which leaves the identity incomplete like a Node without values.
			c := newClientBuilder(t).WithInterceptorFuncs(onNodeRead(func() {
				readsAt = append(readsAt, clock.Sub(start))
				clock = clock.Add(tc.readTakes)
			})).Build()
			agent := newTestAgent(t, Config{Client: c, DirectiveFile: filepath.Join(t.TempDir(), "directive.env")})
			agent.now = func() time.Time { return clock }

			for ; clock.Sub(start) <= tc.syncFor; clock = clock.Add(time.Second) {
				if err := agent.SyncDirective(context.Background()); err != nil {
					t.Fatalf("SyncDirective() unexpected error: %v", err)
				}
			}
			if !slices.Equal(readsAt, tc.want) {
				t.Errorf("Node reads at %v after the start, want %v", readsAt, tc.want)
			}
		})
	}
}

// TestParseFaultReasons checks the rules of parseFaultReasons itself: which command it reads, which forms
// of the --fault-reasons flag it knows, and that anything else yields no fault reason at all. What is a
// shell word is the business of shellWords, see TestShellWords.
func TestParseFaultReasons(t *testing.T) {
	t.Parallel()
	const rnr = "gcloud compute instances report-host-as-faulty n1 --zone=us-central1-b "
	tests := []struct {
		name string
		cmd  string
		want []faultReason
	}{
		{
			name: "first_flag_with_a_description_and_a_later_flag_with_only_a_behavior",
			cmd:  rnr + `--fault-reasons='^|^behavior=PERFORMANCE|description={"a":1}' --fault-reasons=behavior=SILENT_DATA_CORRUPTION`,
			want: []faultReason{{behavior: "PERFORMANCE", description: `{"a":1}`}, {behavior: "SILENT_DATA_CORRUPTION"}},
		},
		{
			name: "flag_text_inside_another_quoted_word_is_not_a_fault_reason",
			cmd: rnr + `--note='see --fault-reasons=behavior=UNRECOVERABLE_GPU_ERROR here' ` +
				`--fault-reasons='^|^behavior=PERFORMANCE|description={"msg":"see --fault-reasons=behavior=SILENT_DATA_CORRUPTION in the docs"}'`,
			want: []faultReason{{behavior: "PERFORMANCE", description: `{"msg":"see --fault-reasons=behavior=SILENT_DATA_CORRUPTION in the docs"}`}},
		},
		{
			name: "no_fault_reasons_flag",
			cmd:  rnr,
		},
		{
			name: "command_that_shell_words_rejects",
			cmd:  rnr + `--fault-reasons=behavior=PERFORMANCE --fault-reasons='^|^behavior=PERFORMANCE|description={"a":1}`,
		},
		{
			name: "another_gcloud_command",
			cmd:  "gcloud compute instances stop n1 --fault-reasons=behavior=UNRECOVERABLE_GPU_ERROR",
		},
		{
			// gcloud's default syntax, with a comma between the entries, is not read: gpu-health-recovery always writes the
			// ^|^ form for a flag with a description.
			name: "comma_separated_form_with_a_description",
			cmd:  rnr + `--fault-reasons=behavior=PERFORMANCE,description='{"a":1}'`,
		},
		{
			name: "value_in_a_word_of_its_own_fails_the_whole_command",
			cmd:  rnr + "--fault-reasons behavior=PERFORMANCE --fault-reasons=behavior=SILENT_DATA_CORRUPTION",
		},
		{
			name: "invalid_flag_after_a_valid_one_fails_the_whole_command",
			cmd:  rnr + "--fault-reasons=behavior=SILENT_DATA_CORRUPTION --fault-reasons=severity=HIGH",
		},
		{
			name: "behavior_that_is_not_an_enum_name",
			cmd:  rnr + "--fault-reasons=behavior=performance",
		},
		{
			name: "two_flags_glued_into_one_word",
			cmd:  rnr + `--fault-reasons=behavior=PERFORMANCE--fault-reasons='^|^behavior=UNRECOVERABLE_GPU_ERROR|description={}'`,
		},
		{
			name: "text_after_the_closing_quote",
			cmd:  rnr + `--fault-reasons='^|^behavior=PERFORMANCE|description={"a":1}'JUNK`,
		},
		{
			name: "flag_glued_to_the_word_before_it",
			cmd:  "gcloud compute instances report-host-as-faulty n1JUNK--fault-reasons=behavior=UNRECOVERABLE_GPU_ERROR",
		},
		{
			name: "split_form_without_a_description",
			cmd:  rnr + `--fault-reasons='^|^behavior=PERFORMANCE'`,
		},
		{
			name: "empty_description",
			cmd:  rnr + `--fault-reasons='^|^behavior=PERFORMANCE|description='`,
		},
		{
			name: "description_with_text_before_the_json_object",
			cmd:  rnr + `--fault-reasons='^|^behavior=PERFORMANCE|description= {"a":1}'`,
		},
		{
			name: "description_with_text_after_the_json_object",
			cmd:  rnr + `--fault-reasons='^|^behavior=PERFORMANCE|description={"a":1} '`,
		},
		{
			name: "description_in_braces_that_is_not_json",
			cmd:  rnr + `--fault-reasons='^|^behavior=PERFORMANCE|description={not json}'`,
		},
		{
			name: "description_with_a_pipe_that_gcloud_would_split_on",
			cmd:  rnr + `--fault-reasons='^|^behavior=PERFORMANCE|description={"a":"b|c"}'`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := parseFaultReasons(tc.cmd); !slices.Equal(got, tc.want) {
				t.Errorf("parseFaultReasons(%q) = %+v, want %+v", tc.cmd, got, tc.want)
			}
		})
	}
}

func TestShellWords(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		cmd     string
		want    []string
		wantErr bool
	}{
		{name: "plain_words", cmd: "  gcloud compute\tinstances --zone=projects/p/zones/us-central1-b ", want: []string{"gcloud", "compute", "instances", "--zone=projects/p/zones/us-central1-b"}},
		{name: "quoted_text_joins_the_word_around_it", cmd: `a='b c'd`, want: []string{"a=b cd"}},
		{name: "empty_quotes_are_an_empty_word", cmd: `a '' b`, want: []string{"a", "", "b"}},
		{name: "everything_in_quotes_is_literal", cmd: `'$(id) | "x" \ ; &'`, want: []string{`$(id) | "x" \ ; &`}},
		{name: "empty_command", cmd: ""},
		{name: "unterminated_quote", cmd: `a 'b`, wantErr: true},
		// A shell reads these two, but gpu-health-recovery never writes them.
		{name: "escaped_quote_between_quoted_parts", cmd: `'it'\''s'`, wantErr: true},
		{name: "backslash_at_the_end_of_a_line", cmd: "a \\\n  b", wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := shellWords(tc.cmd)
			if (err != nil) != tc.wantErr || !slices.Equal(got, tc.want) {
				t.Errorf("shellWords(%q) = %q, %v, want %q and error=%t", tc.cmd, got, err, tc.want, tc.wantErr)
			}
		})
	}

	// Outside quotes, only the bytes of plain are part of a word. Every other byte is an error: a newline,
	// a backslash, a double quote, anything else with a meaning to a shell (| ; & < > ( ) ` $ * ? [ ] { }
	// ~ # !), and a byte of a non-ASCII character.
	t.Run("byte_outside_quotes", func(t *testing.T) {
		t.Parallel()
		const plain = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_=.,/:@%+"
		for i := range 256 {
			c := byte(i)
			if c == ' ' || c == '\t' || c == '\'' {
				continue // The separators and the quote, which the rows above cover.
			}
			cmd := "a" + string([]byte{c}) + "b"
			var want []string
			if strings.IndexByte(plain, c) >= 0 {
				want = []string{cmd}
			}
			if got, err := shellWords(cmd); (err != nil) != (want == nil) || !slices.Equal(got, want) {
				t.Errorf("shellWords(%q) = %q, %v, want %q and error=%t", cmd, got, err, want, want == nil)
			}
		}
	})
}
