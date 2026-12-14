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
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	accelhealthv1alpha1 "community/goog-gpu-health-recovery/kubernetes/apis/accelhealth/v1alpha1"
	"community/goog-gpu-health-recovery/kubernetes/health-diag-operator/internal/sidecar"
)

func newTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatalf("adding client-go scheme: %v", err)
	}
	if err := accelhealthv1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("adding accelhealth scheme: %v", err)
	}
	return s
}

//gocyclo:ignore
func TestBuildCacheOptions(t *testing.T) {
	tests := []struct {
		name          string
		diagNamespace string
		wantNamespace string
	}{
		{
			name:          "explicit_namespace_scopes_daemonset_watches",
			diagNamespace: "custom-ns",
			wantNamespace: "custom-ns",
		},
		{
			name:          "empty_namespace_defaults_to_accelhealth_system",
			diagNamespace: "",
			wantNamespace: DefaultDiagNamespace,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			opts, err := BuildCacheOptions(tc.diagNamespace)
			if err != nil {
				t.Fatalf("BuildCacheOptions(%q) unexpected error: %v", tc.diagNamespace, err)
			}

			var dsCfgFound, nodeCfgFound bool
			for obj, byObj := range opts.ByObject {
				switch obj.(type) {
				case *appsv1.DaemonSet:
					dsCfgFound = true
					if _, ok := byObj.Namespaces[tc.wantNamespace]; !ok || len(byObj.Namespaces) != 1 {
						t.Errorf("DaemonSet cache namespaces = %v, want only %q", byObj.Namespaces, tc.wantNamespace)
					}
					if byObj.Label == nil || !byObj.Label.Matches(labels.Set{LabelDiagnosticJob: "job-1"}) {
						t.Errorf("DaemonSet label selector failed to match %s=job-1", LabelDiagnosticJob)
					}
					if byObj.Label.Matches(labels.Set{"other-label": "val"}) {
						t.Errorf("DaemonSet label selector matched unlabeled object")
					}
				case *corev1.Node:
					nodeCfgFound = true
					if byObj.Transform == nil {
						t.Fatalf("Node cache Transform is nil")
					}
					rawNode := &corev1.Node{
						ObjectMeta: metav1.ObjectMeta{
							Name:          "gpu-node-1",
							UID:           "uid-123",
							Labels:        map[string]string{"cloud.google.com/gke-accelerator": "nvidia-gb200"},
							Annotations:   map[string]string{AnnotationRecoveryPerformed: "RebootOS"},
							ManagedFields: []metav1.ManagedFieldsEntry{{Manager: "kubelet"}},
						},
						Spec: corev1.NodeSpec{
							PodCIDR: "10.0.0.0/24",
							Taints: []corev1.Taint{
								{Key: "nvidia.com/gpu", Value: "present", Effect: corev1.TaintEffectNoSchedule},
							},
						},
						Status: corev1.NodeStatus{
							NodeInfo: corev1.NodeSystemInfo{
								BootID:         "boot-abc-123",
								KubeletVersion: "v1.33.1",
							},
						},
					}
					transformed, err := byObj.Transform(rawNode)
					if err != nil {
						t.Fatalf("Node Transform() unexpected error: %v", err)
					}
					gotNode := transformed.(*corev1.Node)
					if gotNode.Name != "gpu-node-1" ||
						gotNode.Labels["cloud.google.com/gke-accelerator"] != "nvidia-gb200" ||
						gotNode.Annotations[AnnotationRecoveryPerformed] != "RebootOS" ||
						gotNode.Status.NodeInfo.BootID != "boot-abc-123" {
						t.Errorf("Node Transform() metadata/bootID = %+v / %+v, want preserved", gotNode.ObjectMeta, gotNode.Status.NodeInfo)
					}
					wantTaints := []corev1.Taint{{Key: "nvidia.com/gpu", Value: "present", Effect: corev1.TaintEffectNoSchedule}}
					if diff := cmp.Diff(wantTaints, gotNode.Spec.Taints); diff != "" {
						t.Errorf("Node Transform() Spec.Taints mismatch (-want +got):\n%s", diff)
					}
					if len(gotNode.ManagedFields) != 0 || gotNode.Spec.PodCIDR != "" || gotNode.Status.NodeInfo.KubeletVersion != "" {
						t.Errorf("Node Transform() did not strip ManagedFields/Spec/Status: %+v", gotNode)
					}
					nonNode := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "non-node"}}
					gotNonNode, err := byObj.Transform(nonNode)
					if err != nil || gotNonNode != nonNode {
						t.Errorf("Node Transform(non-Node) = (%v, %v), want (%v, nil)", gotNonNode, err, nonNode)
					}
				}
			}
			if !dsCfgFound || !nodeCfgFound {
				t.Errorf("ByObject entries found: ds=%v node=%v, want all true", dsCfgFound, nodeCfgFound)
			}
		})
	}
}

//gocyclo:ignore
func TestReconcileWorkloadLifecycle(t *testing.T) {
	ctx := context.Background()
	now := metav1.NewTime(time.Date(2026, 10, 16, 21, 0, 0, 0, time.UTC))
	int32Ptr := func(v int32) *int32 { return &v }

	node1 := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "node-1",
			Labels: map[string]string{"accel": "gb200"},
		},
	}
	diagA := &accelhealthv1alpha1.Diagnostic{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "diag-a",
			Labels: map[string]string{"suite": "gpu", "tier": "core"},
		},
		Spec: accelhealthv1alpha1.DiagnosticSpec{
			AcceleratorFamily: accelhealthv1alpha1.AcceleratorFamilyGPU,
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Affinity: &corev1.Affinity{
						NodeAffinity: &corev1.NodeAffinity{
							RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
								NodeSelectorTerms: []corev1.NodeSelectorTerm{
									{
										MatchExpressions: []corev1.NodeSelectorRequirement{
											{Key: "existing-key", Operator: corev1.NodeSelectorOpExists},
										},
									},
								},
							},
						},
					},
					Containers: []corev1.Container{{Name: "c", Image: "img"}},
				},
			},
		},
	}
	diagB := &accelhealthv1alpha1.Diagnostic{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "diag-b",
			Labels: map[string]string{"suite": "gpu"},
		},
		Spec: accelhealthv1alpha1.DiagnosticSpec{
			AcceleratorFamily: accelhealthv1alpha1.AcceleratorFamilyGPU,
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "c", Image: "img"}},
				},
			},
		},
	}
	diagNoTemplate := &accelhealthv1alpha1.Diagnostic{
		ObjectMeta: metav1.ObjectMeta{Name: "diag-no-template"},
		Spec: accelhealthv1alpha1.DiagnosticSpec{
			AcceleratorFamily: accelhealthv1alpha1.AcceleratorFamilyGPU,
		},
	}

	orphanedDS := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-job-diag-b",
			Namespace: "kube-system",
			Labels: map[string]string{
				LabelDiagnosticJob: "test-job",
				LabelDiagnostic:    "diag-b",
			},
		},
	}
	noTemplateDS := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-job-diag-no-template",
			Namespace: "kube-system",
			Labels: map[string]string{
				LabelDiagnosticJob: "test-job",
				LabelDiagnostic:    "diag-no-template",
			},
		},
	}
	otherJobDS := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "job-b-diag-b",
			Namespace: "kube-system",
			Labels: map[string]string{
				LabelDiagnosticJob: "job-b",
				LabelDiagnostic:    "diag-b",
			},
		},
		Spec: appsv1.DaemonSetSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyAlways,
				},
			},
		},
	}

	tests := []struct {
		name               string
		initialObjects     []client.Object
		reconcileJobName   string
		wantDaemonSets     []string
		wantDeletedDS      []string
		wantSummaryNames   []string
		wantTotalTargets   *int32
		wantMatchExprCount int
	}{
		{
			name:             "non_existent_diagnostic_job_returns_cleanly",
			initialObjects:   nil,
			reconcileJobName: "missing-job",
		},
		{
			name: "deleting_diagnostic_job_with_deletion_timestamp_exits_early_without_creating_workloads",
			initialObjects: []client.Object{
				node1.DeepCopy(),
				diagA.DeepCopy(),
				&accelhealthv1alpha1.DiagnosticJob{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "test-job",
						DeletionTimestamp: &now,
						Finalizers:        []string{"accelhealth.google.com/test"},
					},
					Spec: accelhealthv1alpha1.DiagnosticJobSpec{
						Type: accelhealthv1alpha1.DiagnosticJobTypePassive,
						Target: accelhealthv1alpha1.TargetSelector{
							LabelSelector: &metav1.LabelSelector{
								MatchLabels: map[string]string{"accel": "gb200"},
							},
						},
						Diagnostics: []accelhealthv1alpha1.DiagnosticReferenceSpec{
							{Name: "diag-a"},
						},
					},
				},
			},
			reconcileJobName: "test-job",
			wantDeletedDS:    []string{"test-job-diag-a"},
		},
		{
			name: "creates_daemonsets_for_label_selector_diagnostics_and_combines_node_affinity_terms",
			initialObjects: []client.Object{
				node1.DeepCopy(),
				diagA.DeepCopy(),
				diagB.DeepCopy(),
				&accelhealthv1alpha1.DiagnosticJob{
					ObjectMeta: metav1.ObjectMeta{Name: "test-job"},
					Spec: accelhealthv1alpha1.DiagnosticJobSpec{
						Type: accelhealthv1alpha1.DiagnosticJobTypePassive,
						Target: accelhealthv1alpha1.TargetSelector{
							LabelSelector: &metav1.LabelSelector{
								MatchExpressions: []metav1.LabelSelectorRequirement{
									{Key: "accel", Operator: metav1.LabelSelectorOpIn, Values: []string{"gb200"}},
								},
							},
						},
						Diagnostics: []accelhealthv1alpha1.DiagnosticReferenceSpec{
							{
								Selector: &metav1.LabelSelector{
									MatchLabels: map[string]string{"suite": "gpu"},
								},
							},
						},
					},
				},
			},
			reconcileJobName:   "test-job",
			wantDaemonSets:     []string{"test-job-diag-a", "test-job-diag-b"},
			wantSummaryNames:   []string{"diag-a", "diag-b"},
			wantMatchExprCount: 2,
		},
		{
			name: "deduplicates_diagnostics_referenced_by_both_name_and_overlapping_selectors_and_sorts_selector_results",
			initialObjects: []client.Object{
				node1.DeepCopy(),
				diagB.DeepCopy(),
				diagA.DeepCopy(),
				&accelhealthv1alpha1.DiagnosticJob{
					ObjectMeta: metav1.ObjectMeta{Name: "test-job"},
					Spec: accelhealthv1alpha1.DiagnosticJobSpec{
						Type: accelhealthv1alpha1.DiagnosticJobTypePassive,
						Target: accelhealthv1alpha1.TargetSelector{
							LabelSelector: &metav1.LabelSelector{
								MatchLabels: map[string]string{"accel": "gb200"},
							},
						},
						Diagnostics: []accelhealthv1alpha1.DiagnosticReferenceSpec{
							{
								Selector: &metav1.LabelSelector{
									MatchLabels: map[string]string{"suite": "gpu"},
								},
							},
							{Name: "diag-a"},
							{
								Selector: &metav1.LabelSelector{
									MatchLabels: map[string]string{"tier": "core"},
								},
							},
						},
					},
				},
			},
			reconcileJobName: "test-job",
			wantDaemonSets:   []string{"test-job-diag-a", "test-job-diag-b"},
			wantSummaryNames: []string{"diag-a", "diag-b"},
		},
		{
			name: "nil_target_label_selector_resolves_zero_target_nodes",
			initialObjects: []client.Object{
				node1.DeepCopy(),
				diagA.DeepCopy(),
				&accelhealthv1alpha1.DiagnosticJob{
					ObjectMeta: metav1.ObjectMeta{Name: "test-job"},
					Spec: accelhealthv1alpha1.DiagnosticJobSpec{
						Type: accelhealthv1alpha1.DiagnosticJobTypePassive,
						Target: accelhealthv1alpha1.TargetSelector{
							LabelSelector: nil,
						},
						Diagnostics: []accelhealthv1alpha1.DiagnosticReferenceSpec{
							{Name: "diag-a"},
						},
					},
				},
			},
			reconcileJobName: "test-job",
			wantDaemonSets:   []string{"test-job-diag-a"},
			wantSummaryNames: []string{"diag-a"},
			wantTotalTargets: int32Ptr(0),
		},
		{
			name: "deletes_orphaned_daemonset_when_diagnostic_removed_from_spec_and_preserves_other_job_daemonset",
			initialObjects: []client.Object{
				node1.DeepCopy(),
				diagA.DeepCopy(),
				diagB.DeepCopy(),
				orphanedDS.DeepCopy(),
				otherJobDS.DeepCopy(),
				&accelhealthv1alpha1.DiagnosticJob{
					ObjectMeta: metav1.ObjectMeta{Name: "test-job"},
					Spec: accelhealthv1alpha1.DiagnosticJobSpec{
						Type: accelhealthv1alpha1.DiagnosticJobTypePassive,
						Target: accelhealthv1alpha1.TargetSelector{
							LabelSelector: &metav1.LabelSelector{
								MatchLabels: map[string]string{"accel": "gb200"},
							},
						},
						Diagnostics: []accelhealthv1alpha1.DiagnosticReferenceSpec{
							{Name: "diag-a"},
						},
					},
				},
			},
			reconcileJobName: "test-job",
			wantDaemonSets:   []string{"test-job-diag-a", "job-b-diag-b"},
			wantDeletedDS:    []string{"test-job-diag-b"},
			wantSummaryNames: []string{"diag-a"},
		},
		{
			name: "deletes_existing_daemonsets_when_job_type_is_unsupported_non_passive_and_preserves_other_job_daemonset",
			initialObjects: []client.Object{
				node1.DeepCopy(),
				diagB.DeepCopy(),
				orphanedDS.DeepCopy(),
				otherJobDS.DeepCopy(),
				&accelhealthv1alpha1.DiagnosticJob{
					ObjectMeta: metav1.ObjectMeta{Name: "test-job"},
					Spec: accelhealthv1alpha1.DiagnosticJobSpec{
						Type: accelhealthv1alpha1.DiagnosticJobTypeOnDemand,
						Target: accelhealthv1alpha1.TargetSelector{
							LabelSelector: &metav1.LabelSelector{
								MatchLabels: map[string]string{"accel": "gb200"},
							},
						},
						Diagnostics: []accelhealthv1alpha1.DiagnosticReferenceSpec{
							{Name: "diag-b"},
						},
					},
				},
			},
			reconcileJobName: "test-job",
			wantDaemonSets:   []string{"job-b-diag-b"},
			wantDeletedDS:    []string{"test-job-diag-b"},
		},
		{
			name: "skips_daemonset_creation_and_cleans_up_pre_existing_daemonset_for_diagnostic_without_pod_template",
			initialObjects: []client.Object{
				node1.DeepCopy(),
				diagNoTemplate.DeepCopy(),
				noTemplateDS.DeepCopy(),
				otherJobDS.DeepCopy(),
				&accelhealthv1alpha1.DiagnosticJob{
					ObjectMeta: metav1.ObjectMeta{Name: "test-job"},
					Spec: accelhealthv1alpha1.DiagnosticJobSpec{
						Type: accelhealthv1alpha1.DiagnosticJobTypePassive,
						Target: accelhealthv1alpha1.TargetSelector{
							LabelSelector: &metav1.LabelSelector{
								MatchLabels: map[string]string{"accel": "gb200"},
							},
						},
						Diagnostics: []accelhealthv1alpha1.DiagnosticReferenceSpec{
							{Name: "diag-no-template"},
						},
					},
				},
			},
			reconcileJobName: "test-job",
			wantDaemonSets:   []string{"job-b-diag-b"},
			wantDeletedDS:    []string{"test-job-diag-no-template"},
			wantSummaryNames: []string{"diag-no-template"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			scheme := newTestScheme(t)
			c := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(tc.initialObjects...).
				WithStatusSubresource(&accelhealthv1alpha1.DiagnosticJob{}, &accelhealthv1alpha1.DiagnosticReport{}).
				Build()

			reconciler := &DiagnosticJobReconciler{
				Client:              c,
				Scheme:              scheme,
				DiagNamespace:       "kube-system",
				PassiveSidecarImage: "test-sidecar:v1",
			}

			if _, err := reconciler.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{Name: tc.reconcileJobName},
			}); err != nil {
				t.Fatalf("Reconcile(%q) unexpected error: %v", tc.reconcileJobName, err)
			}

			for _, dsName := range tc.wantDaemonSets {
				var ds appsv1.DaemonSet
				if err := c.Get(ctx, types.NamespacedName{Namespace: "kube-system", Name: dsName}, &ds); err != nil {
					t.Fatalf("Get(DaemonSet %q) unexpected error: %v", dsName, err)
				}
				if ds.Spec.Template.Spec.RestartPolicy != corev1.RestartPolicyAlways {
					t.Errorf("DaemonSet %q RestartPolicy = %q, want %q", dsName, ds.Spec.Template.Spec.RestartPolicy, corev1.RestartPolicyAlways)
				}
				if tc.wantMatchExprCount > 0 && dsName == "test-job-diag-a" {
					terms := ds.Spec.Template.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
					if len(terms) != 1 || len(terms[0].MatchExpressions) != tc.wantMatchExprCount {
						t.Errorf("DaemonSet %q NodeSelectorTerms = %+v, want 1 term with %d MatchExpressions", dsName, terms, tc.wantMatchExprCount)
					}
				}
			}

			for _, dsName := range tc.wantDeletedDS {
				var ds appsv1.DaemonSet
				if err := c.Get(ctx, types.NamespacedName{Namespace: "kube-system", Name: dsName}, &ds); !apierrors.IsNotFound(err) {
					t.Errorf("Get(DaemonSet %q) err = %v, want IsNotFound", dsName, err)
				}
			}

			if len(tc.wantSummaryNames) > 0 || tc.wantTotalTargets != nil {
				var updatedJob accelhealthv1alpha1.DiagnosticJob
				if err := c.Get(ctx, types.NamespacedName{Name: tc.reconcileJobName}, &updatedJob); err != nil {
					t.Fatalf("Get(DiagnosticJob %q) unexpected error: %v", tc.reconcileJobName, err)
				}
				if len(tc.wantSummaryNames) > 0 {
					gotNames := make([]string, 0, len(updatedJob.Status.DiagnosticSummary))
					for _, s := range updatedJob.Status.DiagnosticSummary {
						gotNames = append(gotNames, s.Name)
					}
					if diff := cmp.Diff(tc.wantSummaryNames, gotNames); diff != "" {
						t.Errorf("DiagnosticSummary names mismatch (-want +got):\n%s", diff)
					}
				}
				if tc.wantTotalTargets != nil && updatedJob.Status.TotalTargets != *tc.wantTotalTargets {
					t.Errorf("TotalTargets = %d, want %d", updatedJob.Status.TotalTargets, *tc.wantTotalTargets)
				}
			}
		})
	}
}

func TestReconcileResolutionFailures(t *testing.T) {
	ctx := context.Background()
	scheme := newTestScheme(t)

	tests := []struct {
		name               string
		diagRef            accelhealthv1alpha1.DiagnosticReferenceSpec
		nodeSelector       *metav1.LabelSelector
		wantProgressReason string
	}{
		{
			name:               "missing_referenced_diagnostic_sets_progressing_false",
			diagRef:            accelhealthv1alpha1.DiagnosticReferenceSpec{Name: "non-existent-diag"},
			nodeSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{"cloud.google.com/gke-accelerator": "nvidia-gb200"}},
			wantProgressReason: "DiagnosticResolutionFailed",
		},
		{
			name: "invalid_diagnostic_label_selector_sets_progressing_false",
			diagRef: accelhealthv1alpha1.DiagnosticReferenceSpec{
				Selector: &metav1.LabelSelector{
					MatchExpressions: []metav1.LabelSelectorRequirement{
						{Key: "k", Operator: "InvalidOp", Values: []string{"v"}},
					},
				},
			},
			nodeSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{"cloud.google.com/gke-accelerator": "nvidia-gb200"}},
			wantProgressReason: "DiagnosticResolutionFailed",
		},
		{
			name:    "invalid_target_node_selector_sets_progressing_false",
			diagRef: accelhealthv1alpha1.DiagnosticReferenceSpec{Name: "gpu-health-tests"},
			nodeSelector: &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{
					{Key: "k", Operator: "InvalidOp", Values: []string{"v"}},
				},
			},
			wantProgressReason: "TargetResolutionFailed",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			diag := &accelhealthv1alpha1.Diagnostic{
				ObjectMeta: metav1.ObjectMeta{Name: "gpu-health-tests"},
				Spec: accelhealthv1alpha1.DiagnosticSpec{
					AcceleratorFamily: accelhealthv1alpha1.AcceleratorFamilyGPU,
					Template: &corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "c", Image: "img"}},
						},
					},
				},
			}
			djob := &accelhealthv1alpha1.DiagnosticJob{
				ObjectMeta: metav1.ObjectMeta{Name: "passive-resolution-test"},
				Spec: accelhealthv1alpha1.DiagnosticJobSpec{
					Type: accelhealthv1alpha1.DiagnosticJobTypePassive,
					Target: accelhealthv1alpha1.TargetSelector{
						LabelSelector: tc.nodeSelector,
					},
					Diagnostics: []accelhealthv1alpha1.DiagnosticReferenceSpec{tc.diagRef},
				},
			}

			c := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(diag, djob).
				WithStatusSubresource(djob).
				Build()

			reconciler := &DiagnosticJobReconciler{
				Client:        c,
				Scheme:        scheme,
				DiagNamespace: "kube-system",
			}

			if _, err := reconciler.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{Name: djob.Name},
			}); err == nil {
				t.Fatalf("Reconcile() = nil, want error")
			}

			var updatedDJob accelhealthv1alpha1.DiagnosticJob
			if err := c.Get(ctx, types.NamespacedName{Name: djob.Name}, &updatedDJob); err != nil {
				t.Fatalf("Get(DiagnosticJob) unexpected error: %v", err)
			}
			progCond := meta.FindStatusCondition(updatedDJob.Status.Conditions, accelhealthv1alpha1.JobConditionProgressing)
			if progCond == nil || progCond.Status != metav1.ConditionFalse || progCond.Reason != tc.wantProgressReason {
				t.Errorf("Progressing condition = %+v, want Status=False Reason=%q", progCond, tc.wantProgressReason)
			}
		})
	}
}

func TestEnqueueFromOldAndNew(t *testing.T) {
	ctx := context.Background()
	scheme := newTestScheme(t)

	djob := &accelhealthv1alpha1.DiagnosticJob{
		ObjectMeta: metav1.ObjectMeta{Name: "djob-watch-test"},
		Spec: accelhealthv1alpha1.DiagnosticJobSpec{
			Type: accelhealthv1alpha1.DiagnosticJobTypePassive,
			Target: accelhealthv1alpha1.TargetSelector{
				LabelSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{"accel": "gb200"},
				},
			},
			Diagnostics: []accelhealthv1alpha1.DiagnosticReferenceSpec{
				{Name: "named-diag"},
				{
					Selector: &metav1.LabelSelector{
						MatchLabels: map[string]string{"suite": "gpu"},
					},
				},
			},
		},
	}

	matchingNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "node-1",
			Labels: map[string]string{"accel": "gb200"},
		},
	}
	unlabeledNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-1"},
	}
	matchingDiag := &accelhealthv1alpha1.Diagnostic{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "diag-1",
			Labels: map[string]string{"suite": "gpu"},
		},
	}
	namedDiag := &accelhealthv1alpha1.Diagnostic{
		ObjectMeta: metav1.ObjectMeta{Name: "named-diag"},
	}

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(djob, matchingNode).
		Build()

	reconciler := &DiagnosticJobReconciler{
		Client:              c,
		Scheme:              scheme,
		DiagNamespace:       "kube-system",
		PassiveSidecarImage: "test-sidecar:v1",
	}

	tests := []struct {
		name     string
		trigger  func(q workqueue.TypedRateLimitingInterface[reconcile.Request])
		wantJobs []string
	}{
		{
			name: "node_update_removing_matching_label_enqueues_job",
			trigger: func(q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
				h := enqueueFromOldAndNew(reconciler.findDiagnosticJobsForNode)
				h.Update(ctx, event.TypedUpdateEvent[client.Object]{
					ObjectOld: matchingNode,
					ObjectNew: unlabeledNode,
				}, q)
			},
			wantJobs: []string{"djob-watch-test"},
		},
		{
			name: "node_create_matching_label_enqueues_job",
			trigger: func(q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
				h := enqueueFromOldAndNew(reconciler.findDiagnosticJobsForNode)
				h.Create(ctx, event.TypedCreateEvent[client.Object]{Object: matchingNode}, q)
			},
			wantJobs: []string{"djob-watch-test"},
		},
		{
			name: "diagnostic_update_matching_both_old_and_new_deduplicates_job",
			trigger: func(q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
				h := enqueueFromOldAndNew(reconciler.findJobsForDiagnostic)
				newDiag := matchingDiag.DeepCopy()
				newDiag.Labels["extra"] = "true"
				h.Update(ctx, event.TypedUpdateEvent[client.Object]{
					ObjectOld: matchingDiag,
					ObjectNew: newDiag,
				}, q)
			},
			wantJobs: []string{"djob-watch-test"},
		},
		{
			name: "diagnostic_delete_matching_by_name_enqueues_job",
			trigger: func(q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
				h := enqueueFromOldAndNew(reconciler.findJobsForDiagnostic)
				h.Delete(ctx, event.TypedDeleteEvent[client.Object]{Object: namedDiag}, q)
			},
			wantJobs: []string{"djob-watch-test"},
		},
		{
			name: "diagnostic_generic_event_matching_selector_enqueues_job",
			trigger: func(q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
				h := enqueueFromOldAndNew(reconciler.findJobsForDiagnostic)
				h.Generic(ctx, event.TypedGenericEvent[client.Object]{Object: matchingDiag}, q)
			},
			wantJobs: []string{"djob-watch-test"},
		},
		{
			name: "diagnostic_report_event_for_matching_node_enqueues_job",
			trigger: func(q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
				h := handler.EnqueueRequestsFromMapFunc(reconciler.findDiagnosticJobsForReport)
				rep := &accelhealthv1alpha1.DiagnosticReport{
					ObjectMeta: metav1.ObjectMeta{Name: "node-1"},
					Spec: accelhealthv1alpha1.DiagnosticReportSpec{
						Target: accelhealthv1alpha1.ReportTarget{NodeName: "node-1"},
					},
				}
				h.Create(ctx, event.TypedCreateEvent[client.Object]{Object: rep}, q)
			},
			wantJobs: []string{"djob-watch-test"},
		},
		{
			name: "diagnostic_report_event_for_tpu_partition_enqueues_nothing",
			trigger: func(q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
				h := handler.EnqueueRequestsFromMapFunc(reconciler.findDiagnosticJobsForReport)
				rep := &accelhealthv1alpha1.DiagnosticReport{
					ObjectMeta: metav1.ObjectMeta{Name: "node-1"},
					Spec: accelhealthv1alpha1.DiagnosticReportSpec{
						Target: accelhealthv1alpha1.ReportTarget{PartitionID: "partition-1"},
					},
				}
				h.Create(ctx, event.TypedCreateEvent[client.Object]{Object: rep}, q)
			},
			wantJobs: nil,
		},
		{
			name: "unexpected_object_types_in_map_funcs_enqueue_nothing",
			trigger: func(q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
				unexpectedPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "some-pod"}}
				hDiag := enqueueFromOldAndNew(reconciler.findJobsForDiagnostic)
				hDiag.Create(ctx, event.TypedCreateEvent[client.Object]{Object: unexpectedPod}, q)
				hNode := enqueueFromOldAndNew(reconciler.findDiagnosticJobsForNode)
				hNode.Create(ctx, event.TypedCreateEvent[client.Object]{Object: unexpectedPod}, q)
				hRep := handler.EnqueueRequestsFromMapFunc(reconciler.findDiagnosticJobsForReport)
				hRep.Create(ctx, event.TypedCreateEvent[client.Object]{Object: unexpectedPod}, q)
			},
			wantJobs: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
			t.Cleanup(func() { q.ShutDown() })

			tc.trigger(q)

			if q.Len() != len(tc.wantJobs) {
				t.Fatalf("queue length = %d, want %d", q.Len(), len(tc.wantJobs))
			}
			var got []string
			for q.Len() > 0 {
				item, _ := q.Get()
				q.Done(item)
				got = append(got, item.Name)
			}
			if diff := cmp.Diff(tc.wantJobs, got); diff != "" {
				t.Errorf("enqueued jobs mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestNodePredicate(t *testing.T) {
	pred := nodePredicate()

	baseNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "node-1",
			ResourceVersion: "1",
			Labels:          map[string]string{"accel": "gb200"},
		},
	}
	heartbeatNode := baseNode.DeepCopy()
	heartbeatNode.ResourceVersion = "2"

	relabeledValNode := baseNode.DeepCopy()
	relabeledValNode.Labels = map[string]string{"accel": "b200"}

	addedKeyNode := baseNode.DeepCopy()
	addedKeyNode.Labels = map[string]string{"accel": "gb200", "zone": "us-central1-a"}

	nilLabelsNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-nil", Labels: nil},
	}
	emptyLabelsNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-empty", Labels: map[string]string{}},
	}

	testCases := []struct {
		name string
		eval func() bool
		want bool
	}{
		{
			name: "create_event_returns_true",
			eval: func() bool { return pred.Create(event.CreateEvent{Object: baseNode}) },
			want: true,
		},
		{
			name: "delete_event_returns_true",
			eval: func() bool { return pred.Delete(event.DeleteEvent{Object: baseNode}) },
			want: true,
		},
		{
			name: "generic_event_returns_false",
			eval: func() bool { return pred.Generic(event.GenericEvent{Object: baseNode}) },
			want: false,
		},
		{
			name: "update_event_with_unchanged_labels_heartbeat_returns_false",
			eval: func() bool { return pred.Update(event.UpdateEvent{ObjectOld: baseNode, ObjectNew: heartbeatNode}) },
			want: false,
		},
		{
			name: "update_event_with_nil_vs_empty_label_map_returns_false",
			eval: func() bool {
				return pred.Update(event.UpdateEvent{ObjectOld: nilLabelsNode, ObjectNew: emptyLabelsNode})
			},
			want: false,
		},
		{
			name: "update_event_with_nil_object_old_returns_false",
			eval: func() bool { return pred.Update(event.UpdateEvent{ObjectOld: nil, ObjectNew: baseNode}) },
			want: false,
		},
		{
			name: "update_event_with_nil_object_new_returns_false",
			eval: func() bool { return pred.Update(event.UpdateEvent{ObjectOld: baseNode, ObjectNew: nil}) },
			want: false,
		},
		{
			name: "update_event_with_modified_label_value_returns_true",
			eval: func() bool {
				return pred.Update(event.UpdateEvent{ObjectOld: baseNode, ObjectNew: relabeledValNode})
			},
			want: true,
		},
		{
			name: "update_event_with_added_label_key_returns_true",
			eval: func() bool { return pred.Update(event.UpdateEvent{ObjectOld: baseNode, ObjectNew: addedKeyNode}) },
			want: true,
		},
		{
			name: "update_event_with_recovery_performed_annotation_change_returns_true",
			eval: func() bool {
				annotatedNode := baseNode.DeepCopy()
				annotatedNode.Annotations = map[string]string{AnnotationRecoveryPerformed: "RebootOS"}
				return pred.Update(event.UpdateEvent{ObjectOld: baseNode, ObjectNew: annotatedNode})
			},
			want: true,
		},
		{
			name: "update_event_with_empty_string_recovery_performed_annotation_returns_true",
			eval: func() bool {
				emptyAnnotatedNode := baseNode.DeepCopy()
				emptyAnnotatedNode.Annotations = map[string]string{AnnotationRecoveryPerformed: ""}
				return pred.Update(event.UpdateEvent{ObjectOld: baseNode, ObjectNew: emptyAnnotatedNode})
			},
			want: true,
		},
		{
			name: "update_event_with_boot_id_change_returns_true",
			eval: func() bool {
				rebootedNode := baseNode.DeepCopy()
				rebootedNode.Status.NodeInfo.BootID = "boot-new"
				return pred.Update(event.UpdateEvent{ObjectOld: baseNode, ObjectNew: rebootedNode})
			},
			want: true,
		},
		{
			name: "update_event_with_unrelated_annotation_change_returns_false",
			eval: func() bool {
				unrelatedNode := baseNode.DeepCopy()
				unrelatedNode.Annotations = map[string]string{"other.io/annotation": "true"}
				return pred.Update(event.UpdateEvent{ObjectOld: baseNode, ObjectNew: unrelatedNode})
			},
			want: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.eval(); got != tc.want {
				t.Errorf("nodePredicate() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestTruncateName(t *testing.T) {
	exact63 := strings.Repeat("a", 63)
	over63 := strings.Repeat("b", 70)
	over63Sum := sha256.Sum256([]byte(over63))
	wantOver63 := fmt.Sprintf("%s-%s", over63[:54], hex.EncodeToString(over63Sum[:])[:8])

	dotAtBoundary := strings.Repeat("c", 53) + "." + strings.Repeat("d", 20)
	dotAtBoundarySum := sha256.Sum256([]byte(dotAtBoundary))
	wantDotAtBoundary := fmt.Sprintf("%s-%s", strings.Repeat("c", 53), hex.EncodeToString(dotAtBoundarySum[:])[:8])

	sharedPrefixA := strings.Repeat("x", 60) + "-suffix-1"
	sharedPrefixB := strings.Repeat("x", 60) + "-suffix-2"

	tests := []struct {
		name      string
		input     string
		wantExact string
		wantLen   int
	}{
		{
			name:      "short_name_unchanged",
			input:     "gpu-health-test-run-gpu-health-tests",
			wantExact: "gpu-health-test-run-gpu-health-tests",
			wantLen:   len("gpu-health-test-run-gpu-health-tests"),
		},
		{
			name:      "exact_63_chars_unchanged",
			input:     exact63,
			wantExact: exact63,
			wantLen:   63,
		},
		{
			name:      "over_63_chars_truncated_with_hash_suffix",
			input:     over63,
			wantExact: wantOver63,
			wantLen:   63,
		},
		{
			name:      "over_63_chars_trims_trailing_dot_before_hash_separator",
			input:     dotAtBoundary,
			wantExact: wantDotAtBoundary,
			wantLen:   62,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := truncateName(tc.input)
			if len(got) != tc.wantLen {
				t.Errorf("len(truncateName(%q)) = %d, want %d", tc.input, len(got), tc.wantLen)
			}
			if got != tc.wantExact {
				t.Errorf("truncateName(%q) = %q, want %q", tc.input, got, tc.wantExact)
			}
		})
	}

	t.Run("shared_54_char_prefix_produces_distinct_truncated_names", func(t *testing.T) {
		gotA := truncateName(sharedPrefixA)
		gotB := truncateName(sharedPrefixB)
		if len(gotA) != 63 || len(gotB) != 63 {
			t.Fatalf("len(gotA)=%d len(gotB)=%d, want both 63", len(gotA), len(gotB))
		}
		if gotA == gotB {
			t.Errorf("truncateName(%q) == truncateName(%q) == %q, want distinct hash suffixes", sharedPrefixA, sharedPrefixB, gotA)
		}
	})
}

func TestReconcileSummaryAggregationAndConflictHandling(t *testing.T) {
	ctx := context.Background()

	node1 := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "node-1",
			UID:    "node-1-uid",
			Labels: map[string]string{"accel": "gb200"},
		},
	}
	diagA := &accelhealthv1alpha1.Diagnostic{
		ObjectMeta: metav1.ObjectMeta{Name: "diag-a"},
		Spec: accelhealthv1alpha1.DiagnosticSpec{
			AcceleratorFamily: accelhealthv1alpha1.AcceleratorFamilyGPU,
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "c", Image: "img"}},
				},
			},
		},
	}
	diagB := &accelhealthv1alpha1.Diagnostic{
		ObjectMeta: metav1.ObjectMeta{Name: "diag-b"},
		Spec: accelhealthv1alpha1.DiagnosticSpec{
			AcceleratorFamily: accelhealthv1alpha1.AcceleratorFamilyGPU,
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "c", Image: "img"}},
				},
			},
		},
	}
	reportA := &accelhealthv1alpha1.DiagnosticReport{
		ObjectMeta: metav1.ObjectMeta{Name: "node-1"},
		Spec: accelhealthv1alpha1.DiagnosticReportSpec{
			Target: accelhealthv1alpha1.ReportTarget{NodeName: "node-1"},
		},
		Status: accelhealthv1alpha1.DiagnosticReportStatus{
			Results: []accelhealthv1alpha1.DiagnosticResultRecord{
				{
					DiagnosticName: "diag-a",
					Outcome:        accelhealthv1alpha1.OutcomePassed,
				},
			},
		},
	}

	tests := []struct {
		name           string
		diagRefs       []accelhealthv1alpha1.DiagnosticReferenceSpec
		extraObjects   []client.Object
		interceptors   interceptor.Funcs
		wantRequeue    time.Duration
		wantSummaryLen int
	}{
		{
			name: "multiple_diagnostics_aggregate_passed_and_incomplete_summaries",
			diagRefs: []accelhealthv1alpha1.DiagnosticReferenceSpec{
				{Name: "diag-a"},
				{Name: "diag-b"},
			},
			extraObjects:   []client.Object{node1.DeepCopy(), reportA.DeepCopy()},
			wantRequeue:    0,
			wantSummaryLen: 2,
		},
		{
			name: "conflict_409_on_diagnostic_job_status_update_returns_100ms_requeue_without_error",
			diagRefs: []accelhealthv1alpha1.DiagnosticReferenceSpec{
				{Name: "diag-a"},
			},
			extraObjects: []client.Object{node1.DeepCopy(), reportA.DeepCopy()},
			interceptors: interceptor.Funcs{
				SubResourceUpdate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					if _, ok := obj.(*accelhealthv1alpha1.DiagnosticJob); ok {
						return apierrors.NewConflict(
							accelhealthv1alpha1.GroupVersion.WithResource("diagnosticjobs").GroupResource(),
							obj.GetName(),
							fmt.Errorf("optimistic concurrency conflict"),
						)
					}
					return c.Status().Update(ctx, obj, opts...)
				},
			},
			wantRequeue: 100 * time.Millisecond,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			scheme := newTestScheme(t)
			djob := &accelhealthv1alpha1.DiagnosticJob{
				ObjectMeta: metav1.ObjectMeta{Name: "test-job"},
				Spec: accelhealthv1alpha1.DiagnosticJobSpec{
					Type: accelhealthv1alpha1.DiagnosticJobTypePassive,
					Target: accelhealthv1alpha1.TargetSelector{
						LabelSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"accel": "gb200"},
						},
					},
					Diagnostics: tc.diagRefs,
				},
			}

			objs := []client.Object{diagA.DeepCopy(), diagB.DeepCopy(), djob}
			objs = append(objs, tc.extraObjects...)

			c := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(objs...).
				WithInterceptorFuncs(tc.interceptors).
				WithStatusSubresource(&accelhealthv1alpha1.DiagnosticJob{}, &accelhealthv1alpha1.DiagnosticReport{}).
				Build()

			reconciler := &DiagnosticJobReconciler{
				Client:              c,
				Scheme:              scheme,
				DiagNamespace:       "kube-system",
				PassiveSidecarImage: "test-sidecar:v1",
			}

			res, err := reconciler.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{Name: djob.Name},
			})
			if err != nil {
				t.Fatalf("Reconcile() unexpected error: %v", err)
			}
			if res.RequeueAfter != tc.wantRequeue {
				t.Errorf("RequeueAfter = %v, want %v", res.RequeueAfter, tc.wantRequeue)
			}

			if tc.wantSummaryLen > 0 {
				var updatedJob accelhealthv1alpha1.DiagnosticJob
				if err := c.Get(ctx, types.NamespacedName{Name: djob.Name}, &updatedJob); err != nil {
					t.Fatalf("Get(DiagnosticJob) unexpected error: %v", err)
				}
				if len(updatedJob.Status.DiagnosticSummary) != tc.wantSummaryLen {
					t.Errorf("len(DiagnosticSummary) = %d, want %d", len(updatedJob.Status.DiagnosticSummary), tc.wantSummaryLen)
				}
			}
		})
	}
}

//gocyclo:ignore
func TestReconcileMultiNodeReportErrorContinuation(t *testing.T) {
	ctx := context.Background()

	node1 := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "node-1",
			UID:         "node-1-uid",
			Labels:      map[string]string{"accel": "gb200"},
			Annotations: map[string]string{AnnotationRecoveryPerformed: "RebootOS"},
		},
		Status: corev1.NodeStatus{
			NodeInfo: corev1.NodeSystemInfo{BootID: "boot-2"},
		},
	}
	node2 := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "node-2",
			UID:    "node-2-uid",
			Labels: map[string]string{"accel": "gb200"},
		},
	}
	diagA := &accelhealthv1alpha1.Diagnostic{
		ObjectMeta: metav1.ObjectMeta{Name: "diag-a"},
		Spec: accelhealthv1alpha1.DiagnosticSpec{
			AcceleratorFamily: accelhealthv1alpha1.AcceleratorFamilyGPU,
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "c", Image: "img"}},
				},
			},
		},
	}
	rep1 := &accelhealthv1alpha1.DiagnosticReport{
		ObjectMeta: metav1.ObjectMeta{
			Name: "node-1",
			Annotations: map[string]string{
				sidecar.AnnotationRecoveryState: `{"baselineBootID":"boot-1"}`,
			},
		},
		Spec: accelhealthv1alpha1.DiagnosticReportSpec{
			Target: accelhealthv1alpha1.ReportTarget{NodeName: "node-1"},
		},
		Status: accelhealthv1alpha1.DiagnosticReportStatus{
			Results: []accelhealthv1alpha1.DiagnosticResultRecord{
				{
					DiagnosticName: "diag-a",
					Outcome:        accelhealthv1alpha1.OutcomePassed,
				},
			},
			Conditions: []metav1.Condition{
				{
					Type:   accelhealthv1alpha1.ReportConditionRecoveryRecommended,
					Status: metav1.ConditionTrue,
					Reason: string(accelhealthv1alpha1.ActionRebootOS),
				},
			},
		},
	}
	rep2Init := &accelhealthv1alpha1.DiagnosticReport{
		ObjectMeta: metav1.ObjectMeta{Name: "node-2"},
		Spec: accelhealthv1alpha1.DiagnosticReportSpec{
			Target: accelhealthv1alpha1.ReportTarget{NodeName: "node-2"},
		},
		Status: accelhealthv1alpha1.DiagnosticReportStatus{
			Results: []accelhealthv1alpha1.DiagnosticResultRecord{
				{
					DiagnosticName: "diag-a",
					Outcome:        accelhealthv1alpha1.OutcomePassed,
				},
			},
		},
	}

	tests := []struct {
		name              string
		interceptors      interceptor.Funcs
		wantErr           bool
		wantRequeue       time.Duration
		wantNode1RecState string
	}{
		{
			name: "non_conflict_error_on_node1_still_updates_node2_report_and_job_status",
			interceptors: interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if rep, ok := obj.(*accelhealthv1alpha1.DiagnosticReport); ok && rep.Name == "node-1" {
						return fmt.Errorf("simulated apiserver error on node-1")
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			},
			wantErr: true,
		},
		{
			name: "conflict_409_on_node1_still_updates_node2_report_and_job_status_then_requeues_100ms",
			interceptors: interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if rep, ok := obj.(*accelhealthv1alpha1.DiagnosticReport); ok && rep.Name == "node-1" {
						return apierrors.NewConflict(
							accelhealthv1alpha1.GroupVersion.WithResource("diagnosticreports").GroupResource(),
							rep.Name,
							fmt.Errorf("optimistic concurrency conflict on node-1"),
						)
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			},
			wantErr:     false,
			wantRequeue: 100 * time.Millisecond,
		},
		{
			name: "conflict_409_on_node1_metadata_patch_keeps_report_updated_and_requeues_100ms",
			interceptors: interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if n, ok := obj.(*corev1.Node); ok && n.Name == "node-1" {
						return apierrors.NewConflict(
							corev1.SchemeGroupVersion.WithResource("nodes").GroupResource(),
							n.Name,
							fmt.Errorf("optimistic concurrency conflict on node-1 metadata patch"),
						)
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			},
			wantErr:           false,
			wantRequeue:       100 * time.Millisecond,
			wantNode1RecState: `{"baselineBootID":"boot-2","performedAction":"RebootOS"}`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			scheme := newTestScheme(t)
			djob := &accelhealthv1alpha1.DiagnosticJob{
				ObjectMeta: metav1.ObjectMeta{Name: "test-job"},
				Spec: accelhealthv1alpha1.DiagnosticJobSpec{
					Type: accelhealthv1alpha1.DiagnosticJobTypePassive,
					Target: accelhealthv1alpha1.TargetSelector{
						LabelSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"accel": "gb200"},
						},
					},
					Diagnostics: []accelhealthv1alpha1.DiagnosticReferenceSpec{
						{Name: "diag-a"},
					},
				},
			}

			c := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(diagA.DeepCopy(), djob, node1.DeepCopy(), node2.DeepCopy(), rep1.DeepCopy(), rep2Init.DeepCopy()).
				WithInterceptorFuncs(tc.interceptors).
				WithStatusSubresource(&accelhealthv1alpha1.DiagnosticJob{}, &accelhealthv1alpha1.DiagnosticReport{}).
				Build()

			reconciler := &DiagnosticJobReconciler{
				Client:              c,
				Scheme:              scheme,
				DiagNamespace:       DefaultDiagNamespace,
				PassiveSidecarImage: "test-sidecar:v1",
			}

			res, err := reconciler.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{Name: djob.Name},
			})
			if tc.wantErr && err == nil {
				t.Fatalf("Reconcile() error = nil, want non-nil")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("Reconcile() unexpected error: %v", err)
			}
			if res.RequeueAfter != tc.wantRequeue {
				t.Errorf("RequeueAfter = %v, want %v", res.RequeueAfter, tc.wantRequeue)
			}

			if tc.wantNode1RecState != "" {
				var updatedRep1 accelhealthv1alpha1.DiagnosticReport
				if err := c.Get(ctx, types.NamespacedName{Name: "node-1"}, &updatedRep1); err != nil {
					t.Fatalf("Get(DiagnosticReport node-1) unexpected error: %v", err)
				}
				if got := updatedRep1.Annotations[sidecar.AnnotationRecoveryState]; got != tc.wantNode1RecState {
					t.Errorf("node-1 DiagnosticReport recovery-state = %q, want %q", got, tc.wantNode1RecState)
				}
			}

			// Verify node-2 DiagnosticReport was still reconciled with ownerRef.
			var rep2 accelhealthv1alpha1.DiagnosticReport
			if err := c.Get(ctx, types.NamespacedName{Name: "node-2"}, &rep2); err != nil {
				t.Fatalf("Get(DiagnosticReport node-2) unexpected error: %v", err)
			}
			if len(rep2.OwnerReferences) != 1 {
				t.Errorf("node-2 DiagnosticReport OwnerReferences=%+v, want Node owner reference", rep2.OwnerReferences)
			}

			// Verify DiagnosticJob status summary was still updated.
			var updatedJob accelhealthv1alpha1.DiagnosticJob
			if err := c.Get(ctx, types.NamespacedName{Name: djob.Name}, &updatedJob); err != nil {
				t.Fatalf("Get(DiagnosticJob) unexpected error: %v", err)
			}
			if updatedJob.Status.TotalTargets != 2 {
				t.Errorf("TotalTargets = %d, want 2", updatedJob.Status.TotalTargets)
			}
			if len(updatedJob.Status.DiagnosticSummary) != 1 || updatedJob.Status.DiagnosticSummary[0].Passed != 2 {
				t.Errorf("DiagnosticSummary = %+v, want 1 summary with Passed=2", updatedJob.Status.DiagnosticSummary)
			}
		})
	}
}

//gocyclo:ignore
func TestReconcileOver63CharNamesTruncatesLabels(t *testing.T) {
	ctx := context.Background()

	longJobName := strings.Repeat("j", 70)
	longDiagAName := strings.Repeat("d", 70) + "-a"
	longDiagBName := strings.Repeat("d", 70) + "-b"
	longNodeName := strings.Repeat("n", 70) + ".internal"

	wantJobLabel := truncateName(longJobName)
	wantDiagALabel := truncateName(longDiagAName)
	wantDiagBLabel := truncateName(longDiagBName)

	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   longNodeName,
			UID:    "long-node-uid",
			Labels: map[string]string{"accel": "gb200"},
		},
	}
	diagA := &accelhealthv1alpha1.Diagnostic{
		ObjectMeta: metav1.ObjectMeta{Name: longDiagAName},
		Spec: accelhealthv1alpha1.DiagnosticSpec{
			AcceleratorFamily: accelhealthv1alpha1.AcceleratorFamilyGPU,
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "c", Image: "img"}},
				},
			},
		},
	}
	diagB := &accelhealthv1alpha1.Diagnostic{
		ObjectMeta: metav1.ObjectMeta{Name: longDiagBName},
		Spec: accelhealthv1alpha1.DiagnosticSpec{
			AcceleratorFamily: accelhealthv1alpha1.AcceleratorFamilyGPU,
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "c", Image: "img"}},
				},
			},
		},
	}
	orphanedDSB := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      truncateName(fmt.Sprintf("%s-%s", longJobName, longDiagBName)),
			Namespace: DefaultDiagNamespace,
			Labels: map[string]string{
				LabelDiagnosticJob: wantJobLabel,
				LabelDiagnostic:    wantDiagBLabel,
			},
		},
	}
	reportLongNode := &accelhealthv1alpha1.DiagnosticReport{
		ObjectMeta: metav1.ObjectMeta{Name: longNodeName},
		Spec: accelhealthv1alpha1.DiagnosticReportSpec{
			Target: accelhealthv1alpha1.ReportTarget{NodeName: longNodeName},
		},
		Status: accelhealthv1alpha1.DiagnosticReportStatus{
			Results: []accelhealthv1alpha1.DiagnosticResultRecord{
				{
					DiagnosticName: longDiagAName,
					Outcome:        accelhealthv1alpha1.OutcomePassed,
				},
			},
		},
	}
	djob := &accelhealthv1alpha1.DiagnosticJob{
		ObjectMeta: metav1.ObjectMeta{Name: longJobName},
		Spec: accelhealthv1alpha1.DiagnosticJobSpec{
			Type: accelhealthv1alpha1.DiagnosticJobTypePassive,
			Target: accelhealthv1alpha1.TargetSelector{
				LabelSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{"accel": "gb200"},
				},
			},
			Diagnostics: []accelhealthv1alpha1.DiagnosticReferenceSpec{
				{Name: longDiagAName},
			},
		},
	}

	scheme := newTestScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(node, diagA, diagB, orphanedDSB, reportLongNode, djob).
		WithStatusSubresource(&accelhealthv1alpha1.DiagnosticJob{}, &accelhealthv1alpha1.DiagnosticReport{}).
		Build()

	reconciler := &DiagnosticJobReconciler{
		Client:              c,
		Scheme:              scheme,
		DiagNamespace:       DefaultDiagNamespace,
		PassiveSidecarImage: "test-sidecar:v1",
	}

	if _, err := reconciler.Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: longJobName},
	}); err != nil {
		t.Fatalf("Reconcile() unexpected error: %v", err)
	}

	// 1. Orphaned >63-char DaemonSet for diagB must be cleaned up.
	var deletedDS appsv1.DaemonSet
	if err := c.Get(ctx, types.NamespacedName{Namespace: DefaultDiagNamespace, Name: orphanedDSB.Name}, &deletedDS); !apierrors.IsNotFound(err) {
		t.Errorf("Get(orphaned DaemonSet) err = %v, want IsNotFound", err)
	}

	// 2. Active DaemonSet for diagA must use <=63-char truncated labels.
	dsAName := truncateName(fmt.Sprintf("%s-%s", longJobName, longDiagAName))
	var dsA appsv1.DaemonSet
	if err := c.Get(ctx, types.NamespacedName{Namespace: DefaultDiagNamespace, Name: dsAName}, &dsA); err != nil {
		t.Fatalf("Get(DaemonSet %q) unexpected error: %v", dsAName, err)
	}
	for _, lblMap := range []map[string]string{dsA.Labels, dsA.Spec.Selector.MatchLabels, dsA.Spec.Template.Labels} {
		if lblMap[LabelDiagnosticJob] != wantJobLabel || len(lblMap[LabelDiagnosticJob]) > 63 {
			t.Errorf("LabelDiagnosticJob = %q (len %d), want %q (<=63)", lblMap[LabelDiagnosticJob], len(lblMap[LabelDiagnosticJob]), wantJobLabel)
		}
		if lblMap[LabelDiagnostic] != wantDiagALabel || len(lblMap[LabelDiagnostic]) > 63 {
			t.Errorf("LabelDiagnostic = %q (len %d), want %q (<=63)", lblMap[LabelDiagnostic], len(lblMap[LabelDiagnostic]), wantDiagALabel)
		}
	}

	// 3. DiagnosticReport must keep full Node and Diagnostic names in Spec and Status.
	var rep accelhealthv1alpha1.DiagnosticReport
	if err := c.Get(ctx, types.NamespacedName{Name: longNodeName}, &rep); err != nil {
		t.Fatalf("Get(DiagnosticReport %q) unexpected error: %v", longNodeName, err)
	}
	if rep.Spec.Target.NodeName != longNodeName {
		t.Errorf("Spec.Target.NodeName = %q, want %q", rep.Spec.Target.NodeName, longNodeName)
	}
	if len(rep.Status.Results) != 1 || rep.Status.Results[0].DiagnosticName != longDiagAName || rep.Status.Results[0].Outcome != accelhealthv1alpha1.OutcomePassed {
		t.Errorf("DiagnosticReport Results = %+v, want Passed result with full DiagnosticName %q", rep.Status.Results, longDiagAName)
	}
}
