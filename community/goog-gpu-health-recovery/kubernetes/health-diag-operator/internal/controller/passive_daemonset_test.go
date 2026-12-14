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
	"testing"

	"github.com/google/go-cmp/cmp"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	accelhealthv1alpha1 "community/goog-gpu-health-recovery/kubernetes/apis/accelhealth/v1alpha1"
	"community/goog-gpu-health-recovery/kubernetes/health-diag-operator/internal/sidecar"
)

//gocyclo:ignore
func TestReconcilePassiveDaemonSetSpec(t *testing.T) {
	ctx := context.Background()

	node1 := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "a4x-node-1",
			Labels: map[string]string{"cloud.google.com/gke-accelerator": "nvidia-gb200"},
		},
	}
	node2 := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "a4x-node-2",
			Labels: map[string]string{"cloud.google.com/gke-accelerator": "nvidia-gb200"},
		},
	}
	diag := &accelhealthv1alpha1.Diagnostic{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu-health-tests"},
		Spec: accelhealthv1alpha1.DiagnosticSpec{
			Description:       "NV Health Validation passive checks",
			AcceleratorFamily: accelhealthv1alpha1.AcceleratorFamilyGPU,
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "health-validation", Image: "nv-hv:latest"},
					},
				},
			},
		},
	}
	baseJob := &accelhealthv1alpha1.DiagnosticJob{
		ObjectMeta: metav1.ObjectMeta{
			Name: "gpu-health-test-run",
			UID:  "djob-uid-1",
		},
		Spec: accelhealthv1alpha1.DiagnosticJobSpec{
			Type: accelhealthv1alpha1.DiagnosticJobTypePassive,
			Target: accelhealthv1alpha1.TargetSelector{
				LabelSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{"cloud.google.com/gke-accelerator": "nvidia-gb200"},
				},
			},
			Diagnostics: []accelhealthv1alpha1.DiagnosticReferenceSpec{
				{Name: "gpu-health-tests"},
			},
		},
	}

	tests := []struct {
		name             string
		sidecarImage     string
		initialObjects   []client.Object
		verifySpecUpdate bool
		wantErr          bool
		wantTotalTarget  int32
		wantIncomplete   int32
	}{
		{
			name:           "missing_passive_sidecar_image_returns_error",
			sidecarImage:   "",
			initialObjects: []client.Object{node1.DeepCopy(), diag.DeepCopy(), baseJob.DeepCopy()},
			wantErr:        true,
		},
		{
			name:            "creates_daemonset_and_marks_pending_nodes_incomplete",
			sidecarImage:    "test-sidecar:v1",
			initialObjects:  []client.Object{node1.DeepCopy(), node2.DeepCopy(), diag.DeepCopy(), baseJob.DeepCopy()},
			wantTotalTarget: 2,
			wantIncomplete:  2,
		},
		{
			name:         "zero_matching_nodes_creates_daemonset",
			sidecarImage: "test-sidecar:v1",
			initialObjects: []client.Object{
				diag.DeepCopy(),
				baseJob.DeepCopy(),
			},
			wantTotalTarget: 0,
			wantIncomplete:  0,
		},
		{
			name:             "updates_daemonset_in_place_when_template_or_selector_changes_and_noops_when_unchanged",
			sidecarImage:     "custom-sidecar:v2",
			initialObjects:   []client.Object{node1.DeepCopy(), diag.DeepCopy(), baseJob.DeepCopy()},
			verifySpecUpdate: true,
			wantTotalTarget:  1,
			wantIncomplete:   1,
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
				PassiveSidecarImage: tc.sidecarImage,
			}

			_, err := reconciler.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{Name: baseJob.Name},
			})
			if tc.wantErr {
				if err == nil {
					t.Fatalf("Reconcile() = nil, want error")
				}
				return
			}
			if err != nil {
				t.Fatalf("Reconcile() unexpected error: %v", err)
			}

			var ds appsv1.DaemonSet
			dsName := "gpu-health-test-run-gpu-health-tests"
			if err := c.Get(ctx, types.NamespacedName{Namespace: "kube-system", Name: dsName}, &ds); err != nil {
				t.Fatalf("Get(DaemonSet %q) unexpected error: %v", dsName, err)
			}
			if got := ds.Spec.Template.Spec.NodeSelector["cloud.google.com/gke-accelerator"]; got != "nvidia-gb200" {
				t.Errorf("DaemonSet NodeSelector = %q, want %q", got, "nvidia-gb200")
			}
			if ds.Spec.Template.Spec.ServiceAccountName != "accelhealth-node-agent" {
				t.Errorf("DaemonSet ServiceAccountName = %q, want %q", ds.Spec.Template.Spec.ServiceAccountName, "accelhealth-node-agent")
			}
			if ds.Spec.Template.Spec.AutomountServiceAccountToken == nil || *ds.Spec.Template.Spec.AutomountServiceAccountToken {
				t.Errorf("DaemonSet AutomountServiceAccountToken = %v, want false", ds.Spec.Template.Spec.AutomountServiceAccountToken)
			}

			// Verify controller OwnerReference and AnnotationSpecHash.
			origHash := ds.Annotations[AnnotationSpecHash]
			if origHash == "" {
				t.Errorf("DaemonSet AnnotationSpecHash is empty, want non-empty hash")
			}
			if len(ds.OwnerReferences) != 1 || ds.OwnerReferences[0].Name != baseJob.Name || ds.OwnerReferences[0].Controller == nil || !*ds.OwnerReferences[0].Controller {
				t.Errorf("DaemonSet OwnerReferences = %+v, want controller reference to %q", ds.OwnerReferences, baseJob.Name)
			}

			// Verify RollingUpdate strategy with MaxUnavailable 100%.
			if ds.Spec.UpdateStrategy.Type != appsv1.RollingUpdateDaemonSetStrategyType ||
				ds.Spec.UpdateStrategy.RollingUpdate == nil ||
				ds.Spec.UpdateStrategy.RollingUpdate.MaxUnavailable == nil ||
				ds.Spec.UpdateStrategy.RollingUpdate.MaxUnavailable.StrVal != "100%" {
				t.Errorf("DaemonSet UpdateStrategy = %+v, want RollingUpdate with MaxUnavailable=100%%", ds.Spec.UpdateStrategy)
			}

			// Verify default catch-all toleration and shared emptyDir volume.
			wantTolerations := []corev1.Toleration{{Operator: corev1.TolerationOpExists}}
			if diff := cmp.Diff(wantTolerations, ds.Spec.Template.Spec.Tolerations); diff != "" {
				t.Errorf("DaemonSet Tolerations mismatch (-want +got):\n%s", diff)
			}
			sizeLimit := resource.MustParse("4Mi")
			wantVolumes := []corev1.Volume{
				{
					Name: PassiveSharedVolumeName,
					VolumeSource: corev1.VolumeSource{
						EmptyDir: &corev1.EmptyDirVolumeSource{
							Medium:    corev1.StorageMediumMemory,
							SizeLimit: &sizeLimit,
						},
					},
				},
				{
					Name: passiveTokenVolumeName,
					VolumeSource: corev1.VolumeSource{
						Projected: &corev1.ProjectedVolumeSource{
							DefaultMode: ptr.To(corev1.ProjectedVolumeSourceDefaultMode),
							Sources: []corev1.VolumeProjection{
								{
									ServiceAccountToken: &corev1.ServiceAccountTokenProjection{
										Path:              "token",
										ExpirationSeconds: ptr.To[int64](3600),
									},
								},
								{
									ConfigMap: &corev1.ConfigMapProjection{
										LocalObjectReference: corev1.LocalObjectReference{Name: "kube-root-ca.crt"},
										Items:                []corev1.KeyToPath{{Key: "ca.crt", Path: "ca.crt"}},
									},
								},
							},
						},
					},
				},
			}
			if diff := cmp.Diff(wantVolumes, ds.Spec.Template.Spec.Volumes); diff != "" {
				t.Errorf("DaemonSet Volumes mismatch (-want +got):\n%s", diff)
			}

			// Verify diagnostic container and injected sidecar container mounts and NODE_NAME downward API env.
			if len(ds.Spec.Template.Spec.Containers) != 2 {
				t.Fatalf("len(DaemonSet Containers) = %d, want 2", len(ds.Spec.Template.Spec.Containers))
			}
			diagContainer := ds.Spec.Template.Spec.Containers[0]
			sidecarContainer := ds.Spec.Template.Spec.Containers[1]

			wantDiagMounts := []corev1.VolumeMount{
				{Name: PassiveSharedVolumeName, MountPath: sidecar.DefaultVerdictDir, ReadOnly: false},
			}
			if diff := cmp.Diff(wantDiagMounts, diagContainer.VolumeMounts); diff != "" {
				t.Errorf("diagnostic container VolumeMounts mismatch (-want +got):\n%s", diff)
			}
			wantNodeEnv := []corev1.EnvVar{
				{
					Name: "NODE_NAME",
					ValueFrom: &corev1.EnvVarSource{
						FieldRef: &corev1.ObjectFieldSelector{FieldPath: "spec.nodeName"},
					},
				},
			}
			if diff := cmp.Diff(wantNodeEnv, diagContainer.Env); diff != "" {
				t.Errorf("diagnostic container Env mismatch (-want +got):\n%s", diff)
			}

			if sidecarContainer.Name != PassiveSidecarContainerName || sidecarContainer.Image != tc.sidecarImage {
				t.Errorf("sidecar container Name=%q Image=%q, want Name=%q Image=%q",
					sidecarContainer.Name, sidecarContainer.Image, PassiveSidecarContainerName, tc.sidecarImage)
			}
			wantSidecarCmd := []string{
				"/sidecar",
				"--verdict-file=" + sidecar.DefaultVerdictFile,
				"--directive-file=" + sidecar.DefaultDirectiveFile,
				"--diagnostic-name=" + diag.Name,
			}
			if diff := cmp.Diff(wantSidecarCmd, sidecarContainer.Command); diff != "" {
				t.Errorf("sidecar container Command mismatch (-want +got):\n%s", diff)
			}
			wantSidecarMounts := []corev1.VolumeMount{
				{Name: PassiveSharedVolumeName, MountPath: sidecar.DefaultVerdictDir, ReadOnly: false},
				{Name: passiveTokenVolumeName, MountPath: serviceAccountTokenMountPath, ReadOnly: true},
			}
			if diff := cmp.Diff(wantSidecarMounts, sidecarContainer.VolumeMounts); diff != "" {
				t.Errorf("sidecar container VolumeMounts mismatch (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(wantNodeEnv, sidecarContainer.Env); diff != "" {
				t.Errorf("sidecar container Env mismatch (-want +got):\n%s", diff)
			}

			var updatedJob accelhealthv1alpha1.DiagnosticJob
			if err := c.Get(ctx, types.NamespacedName{Name: baseJob.Name}, &updatedJob); err != nil {
				t.Fatalf("Get(DiagnosticJob) unexpected error: %v", err)
			}
			if updatedJob.Status.TotalTargets != tc.wantTotalTarget {
				t.Errorf("Status.TotalTargets = %d, want %d", updatedJob.Status.TotalTargets, tc.wantTotalTarget)
			}
			if len(updatedJob.Status.DiagnosticSummary) != 1 || updatedJob.Status.DiagnosticSummary[0].Incomplete != tc.wantIncomplete {
				t.Errorf("DiagnosticSummary = %+v, want Incomplete=%d", updatedJob.Status.DiagnosticSummary, tc.wantIncomplete)
			}

			if tc.verifySpecUpdate {
				// 1. Reconcile again with identical spec and verify AnnotationSpecHash is unchanged.
				if _, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: baseJob.Name}}); err != nil {
					t.Fatalf("second Reconcile() unexpected error: %v", err)
				}
				var unchangedDS appsv1.DaemonSet
				if err := c.Get(ctx, types.NamespacedName{Namespace: "kube-system", Name: dsName}, &unchangedDS); err != nil {
					t.Fatalf("Get(DaemonSet) after no-op reconcile error: %v", err)
				}
				if unchangedDS.Annotations[AnnotationSpecHash] != origHash {
					t.Errorf("AnnotationSpecHash after no-op = %q, want %q", unchangedDS.Annotations[AnnotationSpecHash], origHash)
				}

				// 2. Mutate Diagnostic container image and DiagnosticJob target selector and verify in-place DaemonSet update.
				var currentDiag accelhealthv1alpha1.Diagnostic
				if err := c.Get(ctx, types.NamespacedName{Name: diag.Name}, &currentDiag); err != nil {
					t.Fatalf("Get(Diagnostic) error: %v", err)
				}
				currentDiag.Spec.Template.Spec.Containers[0].Image = "nv-hv:v2"
				if err := c.Update(ctx, &currentDiag); err != nil {
					t.Fatalf("Update(Diagnostic) error: %v", err)
				}

				var currentJob accelhealthv1alpha1.DiagnosticJob
				if err := c.Get(ctx, types.NamespacedName{Name: baseJob.Name}, &currentJob); err != nil {
					t.Fatalf("Get(DiagnosticJob) error: %v", err)
				}
				currentJob.Spec.Target.LabelSelector.MatchLabels["cloud.google.com/gke-accelerator"] = "nvidia-b200"
				if err := c.Update(ctx, &currentJob); err != nil {
					t.Fatalf("Update(DiagnosticJob) error: %v", err)
				}

				if _, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: baseJob.Name}}); err != nil {
					t.Fatalf("third Reconcile() after spec update error: %v", err)
				}
				var mutatedDS appsv1.DaemonSet
				if err := c.Get(ctx, types.NamespacedName{Namespace: "kube-system", Name: dsName}, &mutatedDS); err != nil {
					t.Fatalf("Get(DaemonSet) after mutation error: %v", err)
				}
				if mutatedDS.Annotations[AnnotationSpecHash] == origHash {
					t.Errorf("AnnotationSpecHash did not change after spec update: %q", mutatedDS.Annotations[AnnotationSpecHash])
				}
				if gotImg := mutatedDS.Spec.Template.Spec.Containers[0].Image; gotImg != "nv-hv:v2" {
					t.Errorf("updated DaemonSet container image = %q, want %q", gotImg, "nv-hv:v2")
				}
				if gotSel := mutatedDS.Spec.Template.Spec.NodeSelector["cloud.google.com/gke-accelerator"]; gotSel != "nvidia-b200" {
					t.Errorf("updated DaemonSet NodeSelector = %q, want %q", gotSel, "nvidia-b200")
				}
			}
		})
	}
}

//gocyclo:ignore
func TestInjectPassiveSidecarAndDefaults(t *testing.T) {
	downwardNodeEnv := corev1.EnvVar{
		Name: "NODE_NAME",
		ValueFrom: &corev1.EnvVarSource{
			FieldRef: &corev1.ObjectFieldSelector{FieldPath: "spec.nodeName"},
		},
	}

	tests := []struct {
		name               string
		initialPodSpec     corev1.PodSpec
		sidecarImage       string
		callTwice          bool
		wantVolumesCount   int
		wantContainerCount int
		wantSidecarImage   string
		wantDiagMounts     []corev1.VolumeMount
		wantSidecarMounts  []corev1.VolumeMount
		wantTolerations    []corev1.Toleration
		wantDiagEnv        []corev1.EnvVar
	}{
		{
			name: "idempotent_when_called_twice_does_not_duplicate_volumes_mounts_or_sidecar",
			initialPodSpec: corev1.PodSpec{
				Containers: []corev1.Container{
					{Name: "diag-main", Image: "nv-hv:latest"},
				},
			},
			sidecarImage:       "custom-sidecar:v1",
			callTwice:          true,
			wantVolumesCount:   2,
			wantContainerCount: 2,
			wantSidecarImage:   "custom-sidecar:v1",
			wantDiagMounts: []corev1.VolumeMount{
				{Name: PassiveSharedVolumeName, MountPath: sidecar.DefaultVerdictDir, ReadOnly: false},
			},
			wantSidecarMounts: []corev1.VolumeMount{
				{Name: PassiveSharedVolumeName, MountPath: sidecar.DefaultVerdictDir, ReadOnly: false},
				{Name: passiveTokenVolumeName, MountPath: serviceAccountTokenMountPath, ReadOnly: true},
			},
			wantTolerations: []corev1.Toleration{
				{Operator: corev1.TolerationOpExists},
			},
			wantDiagEnv: []corev1.EnvVar{downwardNodeEnv},
		},
		{
			name: "preserves_pre_existing_volume_mount_at_default_verdict_dir_and_sidecar_container",
			initialPodSpec: corev1.PodSpec{
				Volumes: []corev1.Volume{
					{Name: PassiveSharedVolumeName, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
				},
				Containers: []corev1.Container{
					{
						Name:  "diag-main",
						Image: "nv-hv:latest",
						VolumeMounts: []corev1.VolumeMount{
							{Name: "custom-vol", MountPath: sidecar.DefaultVerdictDir, ReadOnly: false},
						},
					},
					{
						Name:  PassiveSidecarContainerName,
						Image: "existing-sidecar:v0",
					},
				},
			},
			sidecarImage:       "ignored-sidecar:v2",
			wantVolumesCount:   2,
			wantContainerCount: 2,
			wantSidecarImage:   "existing-sidecar:v0",
			wantDiagMounts: []corev1.VolumeMount{
				{Name: "custom-vol", MountPath: sidecar.DefaultVerdictDir, ReadOnly: false},
			},
			wantSidecarMounts: nil,
			wantTolerations: []corev1.Toleration{
				{Operator: corev1.TolerationOpExists},
			},
			wantDiagEnv: []corev1.EnvVar{downwardNodeEnv},
		},
		{
			name: "overrides_automount_preserves_custom_tolerations_and_keeps_existing_node_name_env_var",
			initialPodSpec: corev1.PodSpec{
				AutomountServiceAccountToken: ptr.To(true),
				Tolerations: []corev1.Toleration{
					{Key: "nvidia.com/gpu", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
				},
				Containers: []corev1.Container{
					{
						Name:  "diag-main",
						Image: "nv-hv:latest",
						Env: []corev1.EnvVar{
							{Name: "NODE_NAME", Value: "static-node-override"},
						},
					},
				},
			},
			sidecarImage:       "default-sidecar:v1",
			callTwice:          true,
			wantVolumesCount:   2,
			wantContainerCount: 2,
			wantSidecarImage:   "default-sidecar:v1",
			wantDiagMounts: []corev1.VolumeMount{
				{Name: PassiveSharedVolumeName, MountPath: sidecar.DefaultVerdictDir, ReadOnly: false},
			},
			wantSidecarMounts: []corev1.VolumeMount{
				{Name: PassiveSharedVolumeName, MountPath: sidecar.DefaultVerdictDir, ReadOnly: false},
				{Name: passiveTokenVolumeName, MountPath: serviceAccountTokenMountPath, ReadOnly: true},
			},
			wantTolerations: []corev1.Toleration{
				{Key: "nvidia.com/gpu", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
				{Operator: corev1.TolerationOpExists},
			},
			wantDiagEnv: []corev1.EnvVar{
				{Name: "NODE_NAME", Value: "static-node-override"},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			podSpec := tc.initialPodSpec.DeepCopy()
			injectPassiveSidecar(podSpec, tc.sidecarImage, "gpu-health-tests")
			ensureDefaultTolerationsAndNodeEnv(podSpec)
			if tc.callTwice {
				injectPassiveSidecar(podSpec, tc.sidecarImage, "gpu-health-tests")
				ensureDefaultTolerationsAndNodeEnv(podSpec)
			}

			if podSpec.AutomountServiceAccountToken == nil || *podSpec.AutomountServiceAccountToken {
				t.Errorf("AutomountServiceAccountToken = %v, want false", podSpec.AutomountServiceAccountToken)
			}
			if len(podSpec.Volumes) != tc.wantVolumesCount {
				t.Errorf("len(Volumes) = %d, want %d", len(podSpec.Volumes), tc.wantVolumesCount)
			}
			if len(podSpec.Containers) != tc.wantContainerCount {
				t.Fatalf("len(Containers) = %d, want %d", len(podSpec.Containers), tc.wantContainerCount)
			}
			if diff := cmp.Diff(tc.wantDiagMounts, podSpec.Containers[0].VolumeMounts); diff != "" {
				t.Errorf("diagnostic container VolumeMounts mismatch (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantDiagEnv, podSpec.Containers[0].Env); diff != "" {
				t.Errorf("diagnostic container Env mismatch (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantTolerations, podSpec.Tolerations); diff != "" {
				t.Errorf("Tolerations mismatch (-want +got):\n%s", diff)
			}
			sidecarContainer := podSpec.Containers[1]
			if sidecarContainer.Name != PassiveSidecarContainerName || sidecarContainer.Image != tc.wantSidecarImage {
				t.Errorf("sidecar container = %s (%s), want %s (%s)",
					sidecarContainer.Name, sidecarContainer.Image, PassiveSidecarContainerName, tc.wantSidecarImage)
			}
			if diff := cmp.Diff(tc.wantSidecarMounts, sidecarContainer.VolumeMounts); diff != "" {
				t.Errorf("sidecar container VolumeMounts mismatch (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff([]corev1.EnvVar{downwardNodeEnv}, sidecarContainer.Env); diff != "" {
				t.Errorf("sidecar container Env mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestApplyTargetSelectorToPodSpec(t *testing.T) {
	tests := []struct {
		name             string
		initialPodSpec   corev1.PodSpec
		selector         *metav1.LabelSelector
		wantNodeSelector map[string]string
		wantAffinity     *corev1.Affinity
	}{
		{
			name:           "nil_selector_leaves_pod_spec_unchanged",
			initialPodSpec: corev1.PodSpec{},
			selector:       nil,
		},
		{
			name: "translates_in_notin_exists_doesnotexist_operators_and_skips_unrecognized_when_affinity_nil",
			initialPodSpec: corev1.PodSpec{
				NodeSelector: map[string]string{"existing-label": "true"},
			},
			selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"accel": "gb200"},
				MatchExpressions: []metav1.LabelSelectorRequirement{
					{Key: "k-in", Operator: metav1.LabelSelectorOpIn, Values: []string{"v1", "v2"}},
					{Key: "k-notin", Operator: metav1.LabelSelectorOpNotIn, Values: []string{"v3"}},
					{Key: "k-exists", Operator: metav1.LabelSelectorOpExists},
					{Key: "k-notexists", Operator: metav1.LabelSelectorOpDoesNotExist},
					{Key: "k-unknown", Operator: metav1.LabelSelectorOperator("UnsupportedOp")},
				},
			},
			wantNodeSelector: map[string]string{
				"existing-label": "true",
				"accel":          "gb200",
			},
			wantAffinity: &corev1.Affinity{
				NodeAffinity: &corev1.NodeAffinity{
					RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
						NodeSelectorTerms: []corev1.NodeSelectorTerm{
							{
								MatchExpressions: []corev1.NodeSelectorRequirement{
									{Key: "k-in", Operator: corev1.NodeSelectorOpIn, Values: []string{"v1", "v2"}},
									{Key: "k-notin", Operator: corev1.NodeSelectorOpNotIn, Values: []string{"v3"}},
									{Key: "k-exists", Operator: corev1.NodeSelectorOpExists},
									{Key: "k-notexists", Operator: corev1.NodeSelectorOpDoesNotExist},
								},
							},
						},
					},
				},
			},
		},
		{
			name:           "only_unrecognized_operator_does_not_initialize_affinity",
			initialPodSpec: corev1.PodSpec{},
			selector: &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{
					{Key: "k-unknown", Operator: metav1.LabelSelectorOperator("UnsupportedOp")},
				},
			},
			wantAffinity: nil,
		},
		{
			name: "appends_converted_requirements_to_all_existing_node_selector_terms",
			initialPodSpec: corev1.PodSpec{
				Affinity: &corev1.Affinity{
					NodeAffinity: &corev1.NodeAffinity{
						RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
							NodeSelectorTerms: []corev1.NodeSelectorTerm{
								{
									MatchExpressions: []corev1.NodeSelectorRequirement{
										{Key: "zone", Operator: corev1.NodeSelectorOpIn, Values: []string{"us-central1-a"}},
									},
								},
								{
									MatchExpressions: []corev1.NodeSelectorRequirement{
										{Key: "zone", Operator: corev1.NodeSelectorOpIn, Values: []string{"us-central1-b"}},
									},
								},
							},
						},
					},
				},
			},
			selector: &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{
					{Key: "gpu-healthy", Operator: metav1.LabelSelectorOpDoesNotExist},
				},
			},
			wantAffinity: &corev1.Affinity{
				NodeAffinity: &corev1.NodeAffinity{
					RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
						NodeSelectorTerms: []corev1.NodeSelectorTerm{
							{
								MatchExpressions: []corev1.NodeSelectorRequirement{
									{Key: "zone", Operator: corev1.NodeSelectorOpIn, Values: []string{"us-central1-a"}},
									{Key: "gpu-healthy", Operator: corev1.NodeSelectorOpDoesNotExist},
								},
							},
							{
								MatchExpressions: []corev1.NodeSelectorRequirement{
									{Key: "zone", Operator: corev1.NodeSelectorOpIn, Values: []string{"us-central1-b"}},
									{Key: "gpu-healthy", Operator: corev1.NodeSelectorOpDoesNotExist},
								},
							},
						},
					},
				},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			podSpec := tc.initialPodSpec.DeepCopy()
			applyTargetSelectorToPodSpec(podSpec, tc.selector)

			if diff := cmp.Diff(tc.wantNodeSelector, podSpec.NodeSelector); diff != "" {
				t.Errorf("NodeSelector mismatch (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantAffinity, podSpec.Affinity); diff != "" {
				t.Errorf("Affinity mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
