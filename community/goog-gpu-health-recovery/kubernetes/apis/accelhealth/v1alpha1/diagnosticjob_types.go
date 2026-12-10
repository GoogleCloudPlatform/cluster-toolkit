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

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// DiagnosticJobType defines how and when the diagnostics are triggered.
// +kubebuilder:validation:Enum=Passive;Periodic;Preflight;Postflight;OnDemand
type DiagnosticJobType string

const (
	DiagnosticJobTypePassive    DiagnosticJobType = "Passive"
	DiagnosticJobTypePeriodic   DiagnosticJobType = "Periodic"
	DiagnosticJobTypePreflight  DiagnosticJobType = "Preflight"
	DiagnosticJobTypePostflight DiagnosticJobType = "Postflight"
	DiagnosticJobTypeOnDemand   DiagnosticJobType = "OnDemand"
)

// TargetSelector selects either Kubernetes v1.Nodes (via NodeSelector) or TPU PartitionTree partition IDs
// (via PartitionIDs). Exactly one of NodeSelector or PartitionIDs must be specified (oneOf).
// +kubebuilder:validation:XValidation:rule="(has(self.nodeSelector)) != (has(self.partitionIDs) && size(self.partitionIDs) > 0)",message="exactly one of nodeSelector or partitionIDs must be specified"
type TargetSelector struct {
	// LabelSelector matches v1.Nodes using standard Kubernetes matchLabels or matchExpressions (In, NotIn, Exists).
	// Can select node pools (e.g. cloud.google.com/gke-gpu-family: a3mega) or specific nodes
	// (via kubernetes.io/hostname).
	// +optional
	LabelSelector *metav1.LabelSelector `json:"nodeSelector,omitempty"`

	// PartitionIDs specifies one or more TPU partition IDs from PartitionTree
	// (partition.tpu.google.com/v1alpha1), e.g. "pod1-r10-4x4x4-1" or "pod1-r10-2x2x1-14".
	// +optional
	PartitionIDs []string `json:"partitionIDs,omitempty"`
}

// DiagnosticReferenceSpec selects one or more Diagnostics (by Name or Selector) and configures
// their execution cadence and timeout.
// +kubebuilder:validation:XValidation:rule="(has(self.name) && size(self.name) > 0) != (has(self.selector))",message="exactly one of name or selector must be specified"
type DiagnosticReferenceSpec struct {
	// Name is the name of a single Diagnostic CR to execute.
	// +optional
	Name string `json:"name,omitempty"`

	// Selector matches multiple Diagnostic CRs by label (e.g. accelhealth.google.com/tier: Tier1).
	// +optional
	Selector *metav1.LabelSelector `json:"selector,omitempty"`

	// Cadence sets the repeat interval (e.g. "24h", "168h") for the selected diagnostic(s) when Type is Periodic.
	// +optional
	Cadence string `json:"cadence,omitempty"`

	// TimeoutSeconds specifies the maximum allowable runtime before an active diagnostic run is terminated.
	// +kubebuilder:default=600
	// +optional
	TimeoutSeconds int64 `json:"timeoutSeconds,omitempty"`
}

// QuarantineAction enumerates standardized Kubernetes-level scheduling isolation actions.
// For GPU targets, quarantine actions (Label, TaintPreferNoSchedule, TaintNoSchedule) are applied to the v1.Node.
// For TPU targets, quarantine actions are applied directly to the target partition in PartitionTree (partitionID).
// Taint and label keys are standardized by the platform (accelhealth.google.com/unhealthy) so schedulers
// (slice-scheduler, Kueue TAS) and auto-cleanup on NextPass operate on a consistent contract.
// +kubebuilder:validation:Enum=Label;TaintPreferNoSchedule;TaintNoSchedule
type QuarantineAction string

const (
	// Standardized scheduling quarantine actions (applied to v1.Node for GPU, or PartitionTree partition for TPU):
	ActionLabel                 QuarantineAction = "Label"
	ActionTaintPreferNoSchedule QuarantineAction = "TaintPreferNoSchedule"
	ActionTaintNoSchedule       QuarantineAction = "TaintNoSchedule"
)

// RemediationAction enumerates hardware and workload recovery actions reflected on DiagnosticReport.
// +kubebuilder:validation:Enum=RebootOS;ReportAndRepair;TriggerMaintenance;RestartWorkload;Hold
type RemediationAction string

const (
	// Hardware and workload recovery actions (reflected on DiagnosticReport):
	ActionRebootOS           RemediationAction = "RebootOS"
	ActionReportAndRepair    RemediationAction = "ReportAndRepair"
	ActionTriggerMaintenance RemediationAction = "TriggerMaintenance"
	ActionRestartWorkload    RemediationAction = "RestartWorkload"
	// ActionHold keeps the node out of service without repairing it on its own: the fault (an NVLink
	// fabric fault, for example) is likely shared with other nodes of its NVLink domain, which is reported
	// and repaired as a whole once enough of its nodes are held. There is nothing to run on the node
	// itself. Like ReportAndRepair it ends the recovery: the node is checked again once the admin
	// records, with the recovery-performed annotation, that the repair is done.
	ActionHold RemediationAction = "Hold"
)

// RemediationPolicy defines whether quarantine and recovery actions are recommended or automatically actuated.
type RemediationPolicy struct {
	// Mode is "Recommend" (default) or "Auto". Both apply QuarantineActions; Auto also performs the recovery action (not implemented yet).
	// +kubebuilder:validation:Enum=Recommend;Auto
	// +kubebuilder:default=Recommend
	// +optional
	Mode string `json:"mode,omitempty"`

	// QuarantineActions lists the scheduling isolation actions applied on failure
	// (Label, TaintPreferNoSchedule, TaintNoSchedule) to the v1.Node (GPU) or PartitionTree partition (TPU).
	// +optional
	QuarantineActions []QuarantineAction `json:"quarantineActions,omitempty"`
}

// DiagnosticJobSpec defines the execution trigger, target scope, diagnostics, and remediation policy.
type DiagnosticJobSpec struct {
	// Type specifies the trigger mode: OnDemand | Periodic | Passive | Preflight | Postflight.
	// +kubebuilder:validation:Required
	Type DiagnosticJobType `json:"type"`

	// Target selects which nodes or TPU partitionIDs to evaluate (oneOf nodeSelector or partitionIDs).
	// +kubebuilder:validation:Required
	Target TargetSelector `json:"target"`

	// Diagnostics lists the Diagnostic CRs to run along with their per-entry cadence and timeoutSeconds.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinItems=1
	Diagnostics []DiagnosticReferenceSpec `json:"diagnostics"`

	// Remediation configures how failed targets are quarantined and recovered.
	// +optional
	Remediation RemediationPolicy `json:"remediation,omitempty"`
}

// Standard Condition Types for DiagnosticJobStatus.Conditions:
const (
	// JobConditionProgressing is True while diagnostic pods or bisection rounds are actively executing,
	// and False (with Reason="Idle" or "Completed") when no runs are in flight.
	JobConditionProgressing = "Progressing"

	// JobConditionComplete is True when a one-shot job (OnDemand or Postflight) has finished evaluating all targets.
	JobConditionComplete = "Complete"

	// JobConditionQuarantinePaused is True while the taint circuit breaker holds back the quarantine taint
	// on some targets; they still get the quarantine label.
	JobConditionQuarantinePaused = "QuarantinePaused"
)

// DiagnosticSummary aggregates pass/fail target counts for a single Diagnostic within a DiagnosticJob.
type DiagnosticSummary struct {
	// Name is the name of the Diagnostic CR.
	// +kubebuilder:validation:Required
	Name string `json:"name"`

	// Passed is the number of targets that passed this diagnostic.
	// +optional
	Passed int32 `json:"passed,omitempty"`

	// Failed is the number of targets that failed this diagnostic.
	// +optional
	Failed int32 `json:"failed,omitempty"`

	// Incomplete is the number of targets whose latest run was Preempted or Unknown (timed out).
	// +optional
	Incomplete int32 `json:"incomplete,omitempty"`
}

// DiagnosticJobStatus defines the observed state of DiagnosticJob.
type DiagnosticJobStatus struct {
	// TotalTargets is the total number of matched targets evaluated by this job.
	// +optional
	TotalTargets int32 `json:"totalTargets,omitempty"`

	// DiagnosticSummary holds per-diagnostic aggregated pass/fail counts across the matched targets.
	// +listType=map
	// +listMapKey=name
	// +optional
	DiagnosticSummary []DiagnosticSummary `json:"diagnosticSummary,omitempty"`

	// Conditions represents optional latest available observations of the DiagnosticJob's state
	// (Progressing, Complete, QuarantinePaused).
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=djob

// DiagnosticJob configures where, when, and how diagnostics execute and remediate failures.
type DiagnosticJob struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              DiagnosticJobSpec   `json:"spec"`
	Status            DiagnosticJobStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// DiagnosticJobList contains a list of DiagnosticJob.
type DiagnosticJobList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DiagnosticJob `json:"items"`
}

func init() {
	SchemeBuilder.Register(&DiagnosticJob{}, &DiagnosticJobList{})
}
