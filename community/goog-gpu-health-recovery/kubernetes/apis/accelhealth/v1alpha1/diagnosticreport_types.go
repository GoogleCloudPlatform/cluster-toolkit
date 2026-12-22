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

// TestExecutionOutcome defines the result of a single diagnostic run.
// +kubebuilder:validation:Enum=Passed;Failed;Unknown;Preempted
type TestExecutionOutcome string

const (
	OutcomePassed    TestExecutionOutcome = "Passed"
	OutcomeFailed    TestExecutionOutcome = "Failed"
	OutcomeUnknown   TestExecutionOutcome = "Unknown"
	OutcomePreempted TestExecutionOutcome = "Preempted"
)

// Standard DiagnosticReport condition types and reasons, and the Node keys of quarantine.
const (
	// ReportConditionRecoveryRecommended is True while a recovery action is recommended for the target.
	// Its Reason is the recommended RemediationAction and its Message says how to perform it. For an
	// action the node agent cannot map to a RemediationAction, the Reason is UnrecognizedAction.
	ReportConditionRecoveryRecommended = "RecoveryRecommended"

	// ReportConditionQuarantined is True while the operator quarantines the target: the Node gets the
	// LabelUnhealthy label, plus the quarantine taint when the policy asks for one. Its Reason is the
	// QuarantineAction applied (Label, TaintPreferNoSchedule, or TaintNoSchedule), or ReasonTaintHeldBack.
	// It becomes False with Reason ReasonQuarantineReleased when the target is released, and is absent on
	// targets that were never quarantined.
	ReportConditionQuarantined = "Quarantined"

	// ReasonQuarantineReleased is the Reason of a False Quarantined condition.
	ReasonQuarantineReleased = "Released"

	// ReasonTaintHeldBack is the Reason of a True Quarantined condition when the quarantine policy asks for a
	// taint but the taint circuit breaker held it back, so only the label is applied for now.
	ReasonTaintHeldBack = "TaintHeldBack"

	// LabelUnhealthy is set to "true" on a quarantined Node. It is also the key of the quarantine taint.
	LabelUnhealthy = "accelhealth.google.com/unhealthy"

	// LabelRecommendedAction mirrors the recommended RemediationAction onto a quarantined Node.
	LabelRecommendedAction = "accelhealth.google.com/recommended-action"

	// AnnotationRecommendedCommand holds the command that performs the recommended RemediationAction on a
	// quarantined Node. The operator derives it from the RecoveryRecommended condition and omits it when it
	// is longer than 32 KiB.
	AnnotationRecommendedCommand = "accelhealth.google.com/recommended-command"
)

// DiagnosticResultRecord stores the latest result of a specific Diagnostic on this target.
type DiagnosticResultRecord struct {
	// DiagnosticName is the name of the Diagnostic CR that was evaluated.
	// +kubebuilder:validation:Required
	DiagnosticName string `json:"diagnosticName"`

	// Outcome is the latest result: Passed | Failed | Unknown | Preempted.
	// +kubebuilder:validation:Required
	Outcome TestExecutionOutcome `json:"outcome"`

	// ErrorCode is an optional machine-readable error code when Outcome is Failed (e.g. "XID_63", "INTER_PARTITION_ICI_LINK_FAULT").
	// +optional
	ErrorCode string `json:"errorCode,omitempty"`

	// Metrics holds optional key-value metrics emitted by the diagnostic container (used by passIf CEL evaluation).
	// +optional
	Metrics map[string]string `json:"metrics,omitempty"`

	// Message provides human-readable details on the diagnostic result.
	// +optional
	Message string `json:"message,omitempty"`

	// LastRunTime is the timestamp when this diagnostic run completed.
	// +kubebuilder:validation:Required
	LastRunTime metav1.Time `json:"lastRunTime"`
}

// ReportTarget identifies the single entity/resource (either a v1.Node or a TPU PartitionTree partitionID)
// that a DiagnosticReport describes. Exactly one of NodeName or PartitionID must be set (oneOf).
// +kubebuilder:validation:XValidation:rule="(has(self.nodeName) && size(self.nodeName) > 0) != (has(self.partitionID) && size(self.partitionID) > 0)",message="exactly one of nodeName or partitionID must be specified"
type ReportTarget struct {
	// NodeName is set when this report describes a single Kubernetes v1.Node (e.g. GPU node).
	// +optional
	NodeName string `json:"nodeName,omitempty"`

	// PartitionID is set when this report describes a TPU partition in PartitionTree
	// (partition.tpu.google.com/v1alpha1), e.g. "pod1-r10-2x2x1-14" or "pod1-r10-4x4x4-1".
	// +optional
	PartitionID string `json:"partitionID,omitempty"`
}

// DiagnosticReportSpec binds the report to its target entity/resource and is immutable once created.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="DiagnosticReportSpec is immutable once created"
type DiagnosticReportSpec struct {
	// Target identifies the specific node or TPU partition this report describes.
	// +kubebuilder:validation:Required
	Target ReportTarget `json:"target"`
}

// DiagnosticReportStatus holds the latest per-diagnostic results and status conditions for this target.
type DiagnosticReportStatus struct {
	// Results holds the latest outcome for each diagnostic evaluated on this target.
	// +listType=map
	// +listMapKey=diagnosticName
	// +optional
	Results []DiagnosticResultRecord `json:"results,omitempty"`

	// Conditions holds optional standard Kubernetes conditions for this target report.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=drep

// DiagnosticReport stores per-node or per-partition diagnostic evaluation outcomes.
type DiagnosticReport struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              DiagnosticReportSpec   `json:"spec"`
	Status            DiagnosticReportStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// DiagnosticReportList contains a list of DiagnosticReport.
type DiagnosticReportList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DiagnosticReport `json:"items"`
}

func init() {
	SchemeBuilder.Register(&DiagnosticReport{}, &DiagnosticReportList{})
}
