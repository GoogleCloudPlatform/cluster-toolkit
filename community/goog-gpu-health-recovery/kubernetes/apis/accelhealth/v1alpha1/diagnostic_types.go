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
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// AcceleratorFamily indicates the hardware ecosystem target for the diagnostic.
// +kubebuilder:validation:Enum=GPU;TPU
type AcceleratorFamily string

const (
	AcceleratorFamilyGPU AcceleratorFamily = "GPU"
	AcceleratorFamilyTPU AcceleratorFamily = "TPU"
)

// DiagnosticSpec defines the pod template and passing criteria for a diagnostic.
// DiagnosticSpec is immutable once created so existing DiagnosticReports never refer to
// mutated test definitions; updating a test uses a new versioned Diagnostic CR (e.g. dcgm-tier2-deep-v2).
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="DiagnosticSpec is immutable once created; create a new versioned Diagnostic instead"
type DiagnosticSpec struct {
	// Description provides a human-readable explanation of what this diagnostic evaluates.
	// +optional
	Description string `json:"description,omitempty"`

	// AcceleratorFamily identifies whether this diagnostic targets GPUs or TPUs.
	// +kubebuilder:validation:Required
	AcceleratorFamily AcceleratorFamily `json:"acceleratorFamily"`

	// Template defines the standard Kubernetes PodTemplateSpec (spec.containers[], volumes[], etc.)
	// for the diagnostic workload. For Passive jobs, the controller deploys this template as a
	// DaemonSet on matching target nodes alongside the accelhealth verdict sidecar. For Active runs,
	// the controller dispatches it as a Job.
	// +optional
	Template *corev1.PodTemplateSpec `json:"template,omitempty"`

	// PassIf is an optional Common Expression Language (CEL) boolean expression evaluated against
	// JSON metrics emitted by the diagnostic (e.g. "double(metrics.allreduce_busbw_gbps) >= 400.0").
	// If omitted, standard container exit codes determine the outcome (0 = Passed, 1 = Failed, 2 = Unknown).
	// +optional
	PassIf string `json:"passIf,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,shortName=diag

// Diagnostic defines an immutable catalog entry for an accelerator health diagnostic.
type Diagnostic struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              DiagnosticSpec `json:"spec"`
}

// +kubebuilder:object:root=true

// DiagnosticList contains a list of Diagnostic.
type DiagnosticList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Diagnostic `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Diagnostic{}, &DiagnosticList{})
}
