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

package controller

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	accelhealthv1alpha1 "community/goog-gpu-health-recovery/kubernetes/apis/accelhealth/v1alpha1"
	"community/goog-gpu-health-recovery/kubernetes/health-diag-operator/internal/sidecar"
)

//gocyclo:ignore
func TestReconcileNodeDiagnosticReport(t *testing.T) {
	ctx := context.Background()
	t1 := metav1.NewTime(time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC))

	makeNodeWithLabels := func(uid types.UID, bootID string, labels, annotations map[string]string) *corev1.Node {
		return &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "node-1",
				UID:         uid,
				Labels:      labels,
				Annotations: annotations,
			},
			Status: corev1.NodeStatus{
				NodeInfo: corev1.NodeSystemInfo{
					BootID: bootID,
				},
			},
		}
	}

	makeNode := func(uid types.UID, bootID string, annotations map[string]string) *corev1.Node {
		return makeNodeWithLabels(uid, bootID, nil, annotations)
	}

	makeReport := func(recStatus metav1.ConditionStatus, recReason accelhealthv1alpha1.RemediationAction, annotations map[string]string) *accelhealthv1alpha1.DiagnosticReport {
		rep := &accelhealthv1alpha1.DiagnosticReport{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "node-1",
				Annotations: annotations,
			},
			Spec: accelhealthv1alpha1.DiagnosticReportSpec{
				Target: accelhealthv1alpha1.ReportTarget{NodeName: "node-1"},
			},
			Status: accelhealthv1alpha1.DiagnosticReportStatus{
				Results: []accelhealthv1alpha1.DiagnosticResultRecord{
					{
						DiagnosticName: "diag-a",
						Outcome:        accelhealthv1alpha1.OutcomePassed,
						Message:        "All checks passed",
						LastRunTime:    t1,
					},
				},
			},
		}
		if recStatus != "" {
			rep.Status.Conditions = []metav1.Condition{
				{
					Type:   accelhealthv1alpha1.ReportConditionRecoveryRecommended,
					Status: recStatus,
					Reason: string(recReason),
				},
			}
		}
		return rep
	}

	tests := []struct {
		name               string
		targetNode         *corev1.Node
		initialReport      *accelhealthv1alpha1.DiagnosticReport
		interceptorFuncs   interceptor.Funcs
		wantErr            bool
		wantReport         bool
		wantNoOwnerRef     bool
		wantRecoveryState  *sidecar.RecoveryState
		wantNodeAnnotation string
		wantReportKeepAnn  bool
	}{
		{
			name:       "missing_report_returns_nil_without_creating_report",
			targetNode: makeNode("node-1-uid", "boot-1", nil),
			wantReport: false,
		},
		{
			name: "missing_report_preserves_recovery_performed_on_node_until_report_exists",
			targetNode: makeNode("node-1-uid", "boot-1", map[string]string{
				AnnotationRecoveryPerformed: "RebootOS",
			}),
			wantReport:         false,
			wantNodeAnnotation: "RebootOS",
		},
		{
			name:          "sets_owner_reference_on_existing_report",
			targetNode:    makeNode("node-1-uid", "boot-1", nil),
			initialReport: makeReport("", "", nil),
			wantReport:    true,
		},
		{
			name:           "node_with_empty_uid_returns_report_without_owner_reference",
			targetNode:     makeNode("", "boot-1", nil),
			initialReport:  makeReport("", "", nil),
			wantReport:     true,
			wantNoOwnerRef: true,
		},
		{
			name: "healthy_report_clears_recovery_state_and_node_recovery_performed",
			targetNode: makeNode("node-1-uid", "boot-2", map[string]string{
				AnnotationRecoveryPerformed: "RebootOS",
			}),
			initialReport: makeReport(metav1.ConditionFalse, sidecar.ReasonNoRecoveryNeeded, map[string]string{
				sidecar.AnnotationRecoveryState: `{"baselineBootID":"boot-1","performedAction":"RebootOS"}`,
				"other.io/keep":                 "true",
			}),
			wantReport:        true,
			wantRecoveryState: nil,
			wantReportKeepAnn: true,
		},
		{
			name:          "unhealthy_attempt_1_snapshots_baseline_boot_id",
			targetNode:    makeNode("node-1-uid", "boot-1", nil),
			initialReport: makeReport(metav1.ConditionTrue, accelhealthv1alpha1.ActionRebootOS, nil),
			wantReport:    true,
			wantRecoveryState: &sidecar.RecoveryState{
				BaselineBootID: "boot-1",
			},
		},
		{
			name: "rule_1_node_recovery_performed_reboot_os_advances_boot_id_and_records_performed_action",
			targetNode: makeNode("node-1-uid", "boot-2", map[string]string{
				AnnotationRecoveryPerformed: "RebootOS",
			}),
			initialReport: makeReport(metav1.ConditionTrue, accelhealthv1alpha1.ActionRebootOS, map[string]string{
				sidecar.AnnotationRecoveryState: `{"baselineBootID":"boot-1"}`,
			}),
			wantReport: true,
			wantRecoveryState: &sidecar.RecoveryState{
				BaselineBootID:  "boot-2",
				PerformedAction: "RebootOS",
			},
		},
		{
			name: "rule_1_node_recovery_performed_trigger_maintenance_records_performed_action",
			targetNode: makeNode("node-1-uid", "boot-2", map[string]string{
				AnnotationRecoveryPerformed: "TriggerMaintenance",
			}),
			initialReport: makeReport(metav1.ConditionTrue, accelhealthv1alpha1.ActionTriggerMaintenance, map[string]string{
				sidecar.AnnotationRecoveryState: `{"baselineBootID":"boot-1"}`,
			}),
			wantReport: true,
			wantRecoveryState: &sidecar.RecoveryState{
				BaselineBootID:  "boot-2",
				PerformedAction: "TriggerMaintenance",
			},
		},
		{
			name: "rule_1_node_recovery_performed_restart_workload_records_performed_action",
			targetNode: makeNode("node-1-uid", "boot-1", map[string]string{
				AnnotationRecoveryPerformed: "RestartWorkload",
			}),
			initialReport: makeReport(metav1.ConditionTrue, accelhealthv1alpha1.ActionRestartWorkload, map[string]string{
				sidecar.AnnotationRecoveryState: `{"baselineBootID":"boot-1"}`,
			}),
			wantReport: true,
			wantRecoveryState: &sidecar.RecoveryState{
				BaselineBootID:  "boot-1",
				PerformedAction: "RestartWorkload",
			},
		},
		{
			name: "rule_1_node_recovery_performed_hold_records_performed_action_and_advances_boot_id",
			targetNode: makeNode("node-1-uid", "boot-3", map[string]string{
				AnnotationRecoveryPerformed: "Hold",
			}),
			initialReport: makeReport(metav1.ConditionTrue, accelhealthv1alpha1.ActionHold, map[string]string{
				sidecar.AnnotationRecoveryState: `{"baselineBootID":"boot-2","performedAction":"RebootOS"}`,
			}),
			wantReport: true,
			wantRecoveryState: &sidecar.RecoveryState{
				BaselineBootID:  "boot-3",
				PerformedAction: "Hold",
			},
		},
		{
			name: "rule_1_node_recovery_performed_report_and_repair_records_performed_action_and_advances_boot_id",
			targetNode: makeNode("node-1-uid", "boot-3", map[string]string{
				AnnotationRecoveryPerformed: "ReportAndRepair",
			}),
			initialReport: makeReport(metav1.ConditionTrue, accelhealthv1alpha1.ActionReportAndRepair, map[string]string{
				sidecar.AnnotationRecoveryState: `{"baselineBootID":"boot-2","performedAction":"RebootOS"}`,
			}),
			wantReport: true,
			wantRecoveryState: &sidecar.RecoveryState{
				BaselineBootID:  "boot-3",
				PerformedAction: "ReportAndRepair",
			},
		},
		{
			name: "rule_1_unrecognized_action_is_cleared_without_corrupting_existing_performed_action",
			targetNode: makeNode("node-1-uid", "boot-1", map[string]string{
				AnnotationRecoveryPerformed: "InvalidAction",
			}),
			initialReport: makeReport(metav1.ConditionTrue, accelhealthv1alpha1.ActionRebootOS, map[string]string{
				sidecar.AnnotationRecoveryState: `{"baselineBootID":"boot-1","performedAction":"RebootOS"}`,
			}),
			wantReport: true,
			wantRecoveryState: &sidecar.RecoveryState{
				BaselineBootID:  "boot-1",
				PerformedAction: "RebootOS",
			},
		},
		{
			name:       "non_terminal_escalation_to_trigger_maintenance_preserves_existing_performed_action",
			targetNode: makeNode("node-1-uid", "boot-2", nil),
			initialReport: makeReport(metav1.ConditionTrue, accelhealthv1alpha1.ActionTriggerMaintenance, map[string]string{
				sidecar.AnnotationRecoveryState: `{"baselineBootID":"boot-2","performedAction":"RebootOS"}`,
			}),
			wantReport: true,
			wantRecoveryState: &sidecar.RecoveryState{
				BaselineBootID:  "boot-2",
				PerformedAction: "RebootOS",
			},
		},
		{
			name:       "terminal_escalation_to_report_and_repair_preserves_existing_performed_action",
			targetNode: makeNode("node-1-uid", "boot-2", nil),
			initialReport: makeReport(metav1.ConditionTrue, accelhealthv1alpha1.ActionReportAndRepair, map[string]string{
				sidecar.AnnotationRecoveryState: `{"baselineBootID":"boot-2","performedAction":"RebootOS"}`,
			}),
			wantReport: true,
			wantRecoveryState: &sidecar.RecoveryState{
				BaselineBootID:  "boot-2",
				PerformedAction: "RebootOS",
			},
		},
		{
			name: "terminal_escalation_with_non_rnr_trigger_records_reboot_os_without_demoting_to_attempt_1",
			targetNode: makeNode("node-1-uid", "boot-3", map[string]string{
				AnnotationRecoveryPerformed: "RebootOS",
			}),
			initialReport: makeReport(metav1.ConditionTrue, accelhealthv1alpha1.ActionReportAndRepair, map[string]string{
				sidecar.AnnotationRecoveryState: `{"baselineBootID":"boot-2","performedAction":"RebootOS"}`,
			}),
			wantReport: true,
			wantRecoveryState: &sidecar.RecoveryState{
				BaselineBootID:  "boot-3",
				PerformedAction: "RebootOS",
			},
		},
		{
			name:       "corrupt_recovery_state_json_reinitializes_cleanly_from_current_node_state",
			targetNode: makeNode("node-1-uid", "boot-2", nil),
			initialReport: makeReport(metav1.ConditionTrue, accelhealthv1alpha1.ActionRebootOS, map[string]string{
				sidecar.AnnotationRecoveryState: `{"baselineBootID": broken`,
			}),
			wantReport: true,
			wantRecoveryState: &sidecar.RecoveryState{
				BaselineBootID: "boot-2",
			},
		},
		{
			name: "failed_report_patch_preserves_node_recovery_performed_annotation",
			targetNode: makeNode("node-1-uid", "boot-2", map[string]string{
				AnnotationRecoveryPerformed: "RebootOS",
			}),
			initialReport: makeReport(metav1.ConditionTrue, accelhealthv1alpha1.ActionRebootOS, map[string]string{
				sidecar.AnnotationRecoveryState: `{"baselineBootID":"boot-1"}`,
			}),
			interceptorFuncs: interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if _, isReport := obj.(*accelhealthv1alpha1.DiagnosticReport); isReport {
						return apierrors.NewConflict(schema.GroupResource{Group: "accelhealth.google.com", Resource: "diagnosticreports"}, obj.GetName(), nil)
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			},
			wantErr:    true,
			wantReport: true,
			wantRecoveryState: &sidecar.RecoveryState{
				BaselineBootID: "boot-1",
			},
			wantNodeAnnotation: "RebootOS",
		},
		{
			name: "concurrent_report_not_found_during_patch_returns_nil_and_preserves_node_annotation",
			targetNode: makeNode("node-1-uid", "boot-2", map[string]string{
				AnnotationRecoveryPerformed: "RebootOS",
			}),
			initialReport: makeReport(metav1.ConditionTrue, accelhealthv1alpha1.ActionRebootOS, map[string]string{
				sidecar.AnnotationRecoveryState: `{"baselineBootID":"boot-1"}`,
			}),
			interceptorFuncs: interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if _, isReport := obj.(*accelhealthv1alpha1.DiagnosticReport); isReport {
						return apierrors.NewNotFound(schema.GroupResource{Group: "accelhealth.google.com", Resource: "diagnosticreports"}, obj.GetName())
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			},
			wantReport:         false,
			wantNodeAnnotation: "RebootOS",
		},
		{
			name: "concurrent_node_not_found_during_annotation_cleanup_is_ignored",
			targetNode: makeNode("node-1-uid", "boot-2", map[string]string{
				AnnotationRecoveryPerformed: "RebootOS",
			}),
			initialReport: makeReport(metav1.ConditionTrue, accelhealthv1alpha1.ActionRebootOS, map[string]string{
				sidecar.AnnotationRecoveryState: `{"baselineBootID":"boot-1"}`,
			}),
			interceptorFuncs: interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if _, isNode := obj.(*corev1.Node); isNode {
						return apierrors.NewNotFound(schema.GroupResource{Resource: "nodes"}, obj.GetName())
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			},
			wantReport: true,
			wantRecoveryState: &sidecar.RecoveryState{
				BaselineBootID:  "boot-2",
				PerformedAction: "RebootOS",
			},
			wantNodeAnnotation: "RebootOS",
		},
		{
			name: "unhealthy_attempt_1_with_gke_trigger_label_records_seen_trigger",
			targetNode: makeNodeWithLabels("node-1-uid", "boot-1", map[string]string{
				LabelPerformReboot: "true",
			}, nil),
			initialReport: makeReport(metav1.ConditionTrue, accelhealthv1alpha1.ActionRebootOS, nil),
			wantReport:    true,
			wantRecoveryState: &sidecar.RecoveryState{
				BaselineBootID: "boot-1",
				SeenTrigger:    TriggerPerformReboot,
			},
		},
		{
			name:       "unlabeled_boot_id_change_without_gke_trigger_waits_for_customer_node_annotation",
			targetNode: makeNode("node-1-uid", "boot-2", nil),
			initialReport: makeReport(metav1.ConditionTrue, accelhealthv1alpha1.ActionRebootOS, map[string]string{
				sidecar.AnnotationRecoveryState: `{"baselineBootID":"boot-1"}`,
			}),
			wantReport: true,
			wantRecoveryState: &sidecar.RecoveryState{
				BaselineBootID: "boot-1",
			},
		},
		{
			name: "rule_2_seen_trigger_perform_reboot_records_reboot_os_and_ignores_lingering_label",
			targetNode: makeNodeWithLabels("node-1-uid", "boot-2", map[string]string{
				LabelPerformReboot: "true",
			}, nil),
			initialReport: makeReport(metav1.ConditionTrue, accelhealthv1alpha1.ActionRebootOS, map[string]string{
				sidecar.AnnotationRecoveryState: `{"baselineBootID":"boot-1","seenTrigger":"perform-reboot"}`,
			}),
			wantReport: true,
			wantRecoveryState: &sidecar.RecoveryState{
				BaselineBootID:  "boot-2",
				PerformedAction: "RebootOS",
			},
		},
		{
			name: "rule_2_seen_trigger_perform_maintenance_records_trigger_maintenance_and_ignores_lingering_label",
			targetNode: makeNodeWithLabels("node-1-uid", "boot-2", map[string]string{
				LabelPerformMaintenance: "grouped",
			}, nil),
			initialReport: makeReport(metav1.ConditionTrue, accelhealthv1alpha1.ActionTriggerMaintenance, map[string]string{
				sidecar.AnnotationRecoveryState: `{"baselineBootID":"boot-1","seenTrigger":"perform-maintenance"}`,
			}),
			wantReport: true,
			wantRecoveryState: &sidecar.RecoveryState{
				BaselineBootID:  "boot-2",
				PerformedAction: "TriggerMaintenance",
			},
		},
		{
			name: "rule_2_seen_trigger_fault_behavior_records_report_and_repair_and_ignores_lingering_label",
			targetNode: makeNodeWithLabels("node-1-uid", "boot-3", map[string]string{
				LabelFaultBehavior: "xid",
			}, nil),
			initialReport: makeReport(metav1.ConditionTrue, accelhealthv1alpha1.ActionReportAndRepair, map[string]string{
				sidecar.AnnotationRecoveryState: `{"baselineBootID":"boot-2","seenTrigger":"fault-behavior","performedAction":"RebootOS"}`,
			}),
			wantReport: true,
			wantRecoveryState: &sidecar.RecoveryState{
				BaselineBootID:  "boot-3",
				PerformedAction: "ReportAndRepair",
			},
		},
		{
			name: "invalid_gke_trigger_labels_are_ignored",
			targetNode: makeNodeWithLabels("node-1-uid", "boot-1", map[string]string{
				LabelFaultBehavior:      "invalid-fault",
				LabelPerformMaintenance: "false",
				LabelPerformReboot:      "false",
			}, nil),
			initialReport: makeReport(metav1.ConditionTrue, accelhealthv1alpha1.ActionRebootOS, map[string]string{
				sidecar.AnnotationRecoveryState: `{"baselineBootID":"boot-1"}`,
			}),
			wantReport: true,
			wantRecoveryState: &sidecar.RecoveryState{
				BaselineBootID: "boot-1",
			},
		},
		{
			name: "rule_1_takes_precedence_over_rule_2_and_clears_seen_trigger",
			targetNode: makeNode("node-1-uid", "boot-2", map[string]string{
				AnnotationRecoveryPerformed: "RebootOS",
			}),
			initialReport: makeReport(metav1.ConditionTrue, accelhealthv1alpha1.ActionTriggerMaintenance, map[string]string{
				sidecar.AnnotationRecoveryState: `{"baselineBootID":"boot-1","seenTrigger":"perform-maintenance"}`,
			}),
			wantReport: true,
			wantRecoveryState: &sidecar.RecoveryState{
				BaselineBootID:  "boot-2",
				PerformedAction: "RebootOS",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			scheme := newTestScheme(t)
			objs := []client.Object{tc.targetNode.DeepCopy()}
			if tc.initialReport != nil {
				objs = append(objs, tc.initialReport.DeepCopy())
			}
			c := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(objs...).
				WithStatusSubresource(&accelhealthv1alpha1.DiagnosticReport{}).
				WithInterceptorFuncs(tc.interceptorFuncs).
				Build()

			reconciler := &DiagnosticJobReconciler{
				Client:        c,
				Scheme:        scheme,
				DiagNamespace: "kube-system",
			}

			var liveNode corev1.Node
			if err := c.Get(ctx, types.NamespacedName{Name: tc.targetNode.Name}, &liveNode); err != nil {
				t.Fatalf("Get(Node) unexpected error: %v", err)
			}

			got, err := reconciler.reconcileNodeDiagnosticReport(ctx, &liveNode)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("reconcileNodeDiagnosticReport() = nil, want error")
				}
			} else if err != nil {
				t.Fatalf("reconcileNodeDiagnosticReport() unexpected error: %v", err)
			}

			// Verify Node recovery-performed annotation state in API server.
			var updatedNode corev1.Node
			if err := c.Get(ctx, types.NamespacedName{Name: tc.targetNode.Name}, &updatedNode); err != nil {
				t.Fatalf("Get(updatedNode) unexpected error: %v", err)
			}
			if gotNodeAnn := updatedNode.Annotations[AnnotationRecoveryPerformed]; gotNodeAnn != tc.wantNodeAnnotation {
				t.Errorf("Node AnnotationRecoveryPerformed = %q, want %q", gotNodeAnn, tc.wantNodeAnnotation)
			}

			if !tc.wantReport {
				if got != nil {
					t.Fatalf("expected nil report, got %+v", got)
				}
				return
			}

			var report accelhealthv1alpha1.DiagnosticReport
			if err := c.Get(ctx, types.NamespacedName{Name: tc.targetNode.Name}, &report); err != nil {
				t.Fatalf("Get(DiagnosticReport) unexpected error: %v", err)
			}
			if !tc.wantErr {
				if tc.wantNoOwnerRef {
					if len(report.OwnerReferences) != 0 {
						t.Errorf("OwnerReferences = %+v, want empty when node.UID is empty", report.OwnerReferences)
					}
				} else if len(report.OwnerReferences) != 1 || report.OwnerReferences[0].UID != tc.targetNode.UID || report.OwnerReferences[0].Controller != nil {
					t.Errorf("OwnerReferences = %+v, want non-controller Node owner reference", report.OwnerReferences)
				}
				if tc.wantReportKeepAnn && report.Annotations["other.io/keep"] != "true" {
					t.Errorf("DiagnosticReport Annotations[\"other.io/keep\"] = %q, want \"true\"", report.Annotations["other.io/keep"])
				}
			}

			rawState, hasState := report.Annotations[sidecar.AnnotationRecoveryState]
			if tc.wantRecoveryState == nil {
				if hasState {
					t.Errorf("DiagnosticReport AnnotationRecoveryState = %q, want absent", rawState)
				}
			} else {
				if !hasState {
					t.Fatalf("DiagnosticReport AnnotationRecoveryState absent, want %+v", tc.wantRecoveryState)
				}
				var gotState sidecar.RecoveryState
				if err := json.Unmarshal([]byte(rawState), &gotState); err != nil {
					t.Fatalf("Unmarshal(AnnotationRecoveryState=%q) error: %v", rawState, err)
				}
				if diff := cmp.Diff(*tc.wantRecoveryState, gotState); diff != "" {
					t.Errorf("RecoveryState mismatch (-want +got):\n%s", diff)
				}
			}

			// Verify repeat reconcile is idempotent when no error was injected.
			if !tc.wantErr {
				secondReport, err := reconciler.reconcileNodeDiagnosticReport(ctx, &updatedNode)
				if err != nil {
					t.Fatalf("second reconcileNodeDiagnosticReport() unexpected error: %v", err)
				}
				if diff := cmp.Diff(report.Annotations, secondReport.Annotations); diff != "" {
					t.Errorf("second reconcile mutated DiagnosticReport Annotations (-first +second):\n%s", diff)
				}
			}
		})
	}
}
