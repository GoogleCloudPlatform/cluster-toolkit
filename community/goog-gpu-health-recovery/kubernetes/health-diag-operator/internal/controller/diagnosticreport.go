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
	"fmt"
	"maps"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	accelhealthv1alpha1 "community/goog-gpu-health-recovery/kubernetes/apis/accelhealth/v1alpha1"
	"community/goog-gpu-health-recovery/kubernetes/health-diag-operator/internal/sidecar"
)

const (
	LabelFaultBehavior      = "cloud.google.com/fault-behavior"
	LabelPerformMaintenance = "cloud.google.com/perform-maintenance"
	LabelPerformReboot      = "cloud.google.com/perform-reboot"

	TriggerFaultBehavior      = "fault-behavior"
	TriggerPerformMaintenance = "perform-maintenance"
	TriggerPerformReboot      = "perform-reboot"
)

// isValidFaultBehavior reports whether val is a valid GKE cloud.google.com/fault-behavior label value.
func isValidFaultBehavior(val string) bool {
	switch strings.ToLower(strings.TrimSpace(val)) {
	case "behavior_unspecified", "performance", "sdc", "silent_data_corruption", "unrecoverable_gpu_error", "unspecified", "xid":
		return true
	default:
		return false
	}
}

// isValidPerformMaintenance reports whether val is a valid GKE cloud.google.com/perform-maintenance label value.
func isValidPerformMaintenance(val string) bool {
	switch strings.ToLower(strings.TrimSpace(val)) {
	case "true", "grouped", "independent":
		return true
	default:
		return false
	}
}

// reconcileNodeDiagnosticReport fetches the existing DiagnosticReport CR for node.Name,
// ensures its Node OwnerReference is set for garbage collection on node deletion, and
// reconciles the recovery-state annotation from the node's RecoveryRecommended condition,
// Rule 1 (one-shot recovery-performed trigger), and Rule 2 (GKE mitigation label + bootID transition).
// Returns (nil, nil) when the DiagnosticReport has not been created by the node-agent sidecar yet.
//
//gocyclo:ignore
func (r *DiagnosticJobReconciler) reconcileNodeDiagnosticReport(
	ctx context.Context,
	node *corev1.Node,
) (*accelhealthv1alpha1.DiagnosticReport, error) {
	logger := log.FromContext(ctx)

	// 1. Fetch the existing cluster-scoped DiagnosticReport CR created by the node-agent sidecar.
	var report accelhealthv1alpha1.DiagnosticReport
	if err := r.Get(ctx, types.NamespacedName{Name: node.Name}, &report); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}

	origReport := report.DeepCopy()

	// 2. Ensure the Node OwnerReference is set on the report for garbage collection on node deletion.
	if node.UID != "" {
		if err := controllerutil.SetOwnerReference(node, &report, r.Scheme); err != nil {
			return &report, err
		}
	}

	// 3. Reconcile recovery-state metadata from RecoveryRecommended, Rule 1 (recovery-performed),
	// and Rule 2 (GKE mitigation trigger label + bootID transition).
	cond := meta.FindStatusCondition(report.Status.Conditions, accelhealthv1alpha1.ReportConditionRecoveryRecommended)
	if cond == nil || cond.Status != metav1.ConditionTrue {
		// Healthy node: clear any stale recovery-state annotation on the report.
		delete(report.Annotations, sidecar.AnnotationRecoveryState)
	} else {
		// Unhealthy node: load or initialize recovery-state and apply Rule 1 and Rule 2.
		var state sidecar.RecoveryState
		if rawState := strings.TrimSpace(report.Annotations[sidecar.AnnotationRecoveryState]); rawState != "" {
			if err := json.Unmarshal([]byte(rawState), &state); err != nil {
				logger.Error(err, "corrupt recovery-state annotation on DiagnosticReport; re-initializing", "node", node.Name)
				state = sidecar.RecoveryState{}
			}
		}

		currentBootID := strings.TrimSpace(node.Status.NodeInfo.BootID)
		if state.BaselineBootID == "" {
			state.BaselineBootID = currentBootID
		}

		// Record any valid GKE mitigation trigger label observed while the node is unhealthy
		// before GKE deletes the label during disruption, ignoring lingering labels from an
		// action already recorded in PerformedAction.
		if isValidFaultBehavior(node.Labels[LabelFaultBehavior]) &&
			state.PerformedAction != string(accelhealthv1alpha1.ActionReportAndRepair) {
			state.SeenTrigger = TriggerFaultBehavior
		} else if isValidPerformMaintenance(node.Labels[LabelPerformMaintenance]) &&
			state.PerformedAction != string(accelhealthv1alpha1.ActionTriggerMaintenance) {
			state.SeenTrigger = TriggerPerformMaintenance
		} else if strings.EqualFold(strings.TrimSpace(node.Labels[LabelPerformReboot]), "true") &&
			state.PerformedAction != string(accelhealthv1alpha1.ActionRebootOS) {
			state.SeenTrigger = TriggerPerformReboot
		}

		// Rule 1: evaluate one-shot recovery-performed trigger on the Node.
		rule1Applied := false
		if rawAction, ok := node.Annotations[AnnotationRecoveryPerformed]; ok {
			switch action := accelhealthv1alpha1.RemediationAction(strings.TrimSpace(rawAction)); action {
			case accelhealthv1alpha1.ActionRebootOS,
				accelhealthv1alpha1.ActionTriggerMaintenance,
				accelhealthv1alpha1.ActionReportAndRepair,
				accelhealthv1alpha1.ActionRestartWorkload,
				accelhealthv1alpha1.ActionHold:
				state.BaselineBootID = currentBootID
				state.SeenTrigger = ""
				state.PerformedAction = string(action)
				rule1Applied = true
			default:
				logger.Info("ignoring unrecognized recovery-performed action", "node", node.Name, "action", rawAction)
			}
		}

		// Rule 2: if mitigation was requested through GKE labels and the node rebooted,
		// record the corresponding action and advance baselineBootID; otherwise wait for
		// the customer to annotate the Node via Rule 1.
		bootChanged := currentBootID != "" && state.BaselineBootID != "" && !strings.EqualFold(state.BaselineBootID, currentBootID)
		if !rule1Applied && bootChanged && state.SeenTrigger != "" {
			switch state.SeenTrigger {
			case TriggerFaultBehavior:
				state.PerformedAction = string(accelhealthv1alpha1.ActionReportAndRepair)
			case TriggerPerformMaintenance:
				state.PerformedAction = string(accelhealthv1alpha1.ActionTriggerMaintenance)
			case TriggerPerformReboot:
				state.PerformedAction = string(accelhealthv1alpha1.ActionRebootOS)
			}
			state.BaselineBootID = currentBootID
			state.SeenTrigger = ""
		}

		stateBytes, err := json.Marshal(state)
		if err != nil {
			return &report, fmt.Errorf("marshaling recovery-state for DiagnosticReport %s: %w", node.Name, err)
		}
		if report.Annotations == nil {
			report.Annotations = make(map[string]string, 1)
		}
		report.Annotations[sidecar.AnnotationRecoveryState] = string(stateBytes)
	}

	// 4. Patch DiagnosticReport metadata first with optimistic locking when OwnerReferences or Annotations changed.
	if !apiequality.Semantic.DeepEqual(origReport.OwnerReferences, report.OwnerReferences) ||
		!maps.Equal(origReport.Annotations, report.Annotations) {
		if err := r.Patch(ctx, &report, client.MergeFromWithOptions(origReport, client.MergeFromWithOptimisticLock{})); err != nil {
			if apierrors.IsNotFound(err) {
				return nil, nil
			}
			return &report, fmt.Errorf("patching DiagnosticReport %s metadata: %w", node.Name, err)
		}
	}

	// 5. Only after the DiagnosticReport patch succeeds, clear the one-shot recovery-performed annotation on the Node.
	if _, ok := node.Annotations[AnnotationRecoveryPerformed]; ok {
		origNode := node.DeepCopy()
		delete(node.Annotations, AnnotationRecoveryPerformed)
		if err := client.IgnoreNotFound(
			r.Patch(ctx, node, client.MergeFromWithOptions(origNode, client.MergeFromWithOptimisticLock{})),
		); err != nil {
			return &report, fmt.Errorf("clearing %s annotation on Node %s: %w", AnnotationRecoveryPerformed, node.Name, err)
		}
	}

	return &report, nil
}
