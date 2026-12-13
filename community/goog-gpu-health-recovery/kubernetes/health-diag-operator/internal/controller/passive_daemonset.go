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
	"encoding/json"
	"fmt"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	accelhealthv1alpha1 "community/goog-gpu-health-recovery/kubernetes/apis/accelhealth/v1alpha1"
	"community/goog-gpu-health-recovery/kubernetes/health-diag-operator/internal/sidecar"
)

const (
	passiveTokenVolumeName               = "accelhealth-sa-token"
	serviceAccountTokenMountPath         = "/var/run/secrets/kubernetes.io/serviceaccount"
	serviceAccountTokenExpirationSeconds = int64(3600)
)

// ensurePassiveDaemonSet creates or updates the DaemonSet for a (DiagnosticJob, Diagnostic) pair.
func (r *DiagnosticJobReconciler) ensurePassiveDaemonSet(
	ctx context.Context,
	namespace string,
	djob *accelhealthv1alpha1.DiagnosticJob,
	diag *accelhealthv1alpha1.Diagnostic,
) error {
	dsName := truncateName(fmt.Sprintf("%s-%s", djob.Name, diag.Name))
	ds := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      dsName,
			Namespace: namespace,
		},
	}

	// Clone the PodTemplateSpec from the Diagnostic CR and attach controller tracking labels.
	jobLabel := truncateName(djob.Name)
	diagLabel := truncateName(diag.Name)
	podLabels := map[string]string{
		LabelDiagnosticJob: jobLabel,
		LabelDiagnostic:    diagLabel,
	}
	maxUnavailable := intstr.FromString("100%")
	tmpl := diag.Spec.Template.DeepCopy()
	if tmpl.Labels == nil {
		tmpl.Labels = make(map[string]string)
	}
	for k, v := range podLabels {
		tmpl.Labels[k] = v
	}
	tmpl.Spec.RestartPolicy = corev1.RestartPolicyAlways

	// Apply node scheduling constraints from DiagnosticJob.Spec.Target.LabelSelector.
	applyTargetSelectorToPodSpec(&tmpl.Spec, djob.Spec.Target.LabelSelector)

	// Inject the shared emptyDir volume, node-agent sidecar, default tolerations, and NODE_NAME env.
	sidecarImg := strings.TrimSpace(r.PassiveSidecarImage)
	if sidecarImg == "" {
		return fmt.Errorf("PassiveSidecarImage is required to reconcile Passive DaemonSet %s/%s", namespace, dsName)
	}
	injectPassiveSidecar(&tmpl.Spec, sidecarImg, diag.Name)
	ensureDefaultTolerationsAndNodeEnv(&tmpl.Spec)

	// Hash the desired DaemonSetSpec so we only overwrite ds.Spec when the template or selector changes.
	desiredSpec := appsv1.DaemonSetSpec{
		Selector: &metav1.LabelSelector{
			MatchLabels: podLabels,
		},
		UpdateStrategy: appsv1.DaemonSetUpdateStrategy{
			Type: appsv1.RollingUpdateDaemonSetStrategyType,
			RollingUpdate: &appsv1.RollingUpdateDaemonSet{
				MaxUnavailable: &maxUnavailable,
			},
		},
		Template: *tmpl,
	}
	specBytes, _ := json.Marshal(desiredSpec)
	specHash := fmt.Sprintf("%x", sha256.Sum256(specBytes))[:16]

	// Create or update the DaemonSet and bind its lifecycle to the parent DiagnosticJob.
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, ds, func() error {
		if ds.Labels == nil {
			ds.Labels = make(map[string]string)
		}
		ds.Labels[LabelDiagnosticJob] = jobLabel
		ds.Labels[LabelDiagnostic] = diagLabel

		if ds.Annotations == nil {
			ds.Annotations = make(map[string]string)
		}
		if ds.CreationTimestamp.IsZero() || ds.Annotations[AnnotationSpecHash] != specHash {
			ds.Annotations[AnnotationSpecHash] = specHash
			ds.Spec = *desiredSpec.DeepCopy()
		}
		return controllerutil.SetControllerReference(djob, ds, r.Scheme)
	})
	if err != nil {
		return fmt.Errorf("reconciling DaemonSet %s/%s: %w", namespace, dsName, err)
	}
	return nil
}

// ensureVolume appends desired to podSpec.Volumes if no volume with the same name exists.
func ensureVolume(podSpec *corev1.PodSpec, desired corev1.Volume) {
	for _, v := range podSpec.Volumes {
		if v.Name == desired.Name {
			return
		}
	}
	podSpec.Volumes = append(podSpec.Volumes, desired)
}

// projectedServiceAccountTokenVolume builds a bound, auto-rotating ServiceAccount token volume
// with token and kube-root-ca.crt for sidecar-only rest.InClusterConfig() authentication.
func projectedServiceAccountTokenVolume() corev1.Volume {
	return corev1.Volume{
		Name: passiveTokenVolumeName,
		VolumeSource: corev1.VolumeSource{
			Projected: &corev1.ProjectedVolumeSource{
				DefaultMode: ptr.To(corev1.ProjectedVolumeSourceDefaultMode),
				Sources: []corev1.VolumeProjection{
					{
						ServiceAccountToken: &corev1.ServiceAccountTokenProjection{
							Path:              "token",
							ExpirationSeconds: ptr.To(serviceAccountTokenExpirationSeconds),
						},
					},
					{
						ConfigMap: &corev1.ConfigMapProjection{
							LocalObjectReference: corev1.LocalObjectReference{
								Name: "kube-root-ca.crt",
							},
							Items: []corev1.KeyToPath{
								{
									Key:  "ca.crt",
									Path: "ca.crt",
								},
							},
						},
					},
				},
			},
		},
	}
}

// injectPassiveSidecar mounts the shared emptyDir volume (/var/run/accelhealth) into all
// diagnostic containers and injects the node-agent sidecar container with a sidecar-only
// projected ServiceAccount token volume into the DaemonSet PodSpec.
func injectPassiveSidecar(podSpec *corev1.PodSpec, sidecarImage, diagName string) {
	// Default to the least-privilege node-agent ServiceAccount and disable pod-wide token
	// automounting so diagnostic containers never receive the API token.
	if podSpec.ServiceAccountName == "" {
		podSpec.ServiceAccountName = "accelhealth-node-agent"
	}
	podSpec.AutomountServiceAccountToken = ptr.To(false)

	// 1. Add the shared memory-backed emptyDir and sidecar-only projected ServiceAccount token volumes if absent.
	// Using Medium: Memory (tmpfs) ensures ephemeral IPC files (/var/run/accelhealth)
	// are automatically wiped across in-place guest OS reboots.
	sizeLimit := resource.MustParse("4Mi")
	ensureVolume(podSpec, corev1.Volume{
		Name: PassiveSharedVolumeName,
		VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{
				Medium:    corev1.StorageMediumMemory,
				SizeLimit: &sizeLimit,
			},
		},
	})
	ensureVolume(podSpec, projectedServiceAccountTokenVolume())

	// 2. Mount the shared emptyDir read-write at /var/run/accelhealth in all diagnostic containers.
	hasSidecar := false
	for i := range podSpec.Containers {
		c := &podSpec.Containers[i]
		if c.Name == PassiveSidecarContainerName {
			hasSidecar = true
			continue
		}
		hasMount := false
		for _, vm := range c.VolumeMounts {
			if vm.Name == PassiveSharedVolumeName || vm.MountPath == sidecar.DefaultVerdictDir {
				hasMount = true
				break
			}
		}
		if !hasMount {
			c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{
				Name:      PassiveSharedVolumeName,
				MountPath: sidecar.DefaultVerdictDir,
				ReadOnly:  false,
			})
		}
	}

	// 3. Append the node-agent verdict sidecar container if not already present.
	if !hasSidecar {
		podSpec.Containers = append(podSpec.Containers, corev1.Container{
			Name:            PassiveSidecarContainerName,
			Image:           sidecarImage,
			ImagePullPolicy: corev1.PullAlways,
			Command: []string{
				"/sidecar",
				"--verdict-file=" + sidecar.DefaultVerdictFile,
				"--directive-file=" + sidecar.DefaultDirectiveFile,
				"--diagnostic-name=" + diagName,
			},
			VolumeMounts: []corev1.VolumeMount{
				{
					Name:      PassiveSharedVolumeName,
					MountPath: sidecar.DefaultVerdictDir,
					ReadOnly:  false,
				},
				{
					Name:      passiveTokenVolumeName,
					MountPath: serviceAccountTokenMountPath,
					ReadOnly:  true,
				},
			},
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("10m"),
					corev1.ResourceMemory: resource.MustParse("16Mi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("100m"),
					corev1.ResourceMemory: resource.MustParse("64Mi"),
				},
			},
		})
	}
}

// applyTargetSelectorToPodSpec translates DiagnosticJob.Spec.Target.LabelSelector into
// PodSpec.NodeSelector (for MatchLabels) and RequiredDuringScheduling NodeAffinity (for MatchExpressions).
//
//gocyclo:ignore
func applyTargetSelectorToPodSpec(podSpec *corev1.PodSpec, selector *metav1.LabelSelector) {
	if selector == nil {
		return
	}
	// Copy exact key=value label matches into PodSpec.NodeSelector.
	if len(selector.MatchLabels) > 0 {
		if podSpec.NodeSelector == nil {
			podSpec.NodeSelector = make(map[string]string)
		}
		for k, v := range selector.MatchLabels {
			podSpec.NodeSelector[k] = v
		}
	}
	// Convert set-based MatchExpressions into required NodeAffinity terms.
	if len(selector.MatchExpressions) > 0 {
		var reqs []corev1.NodeSelectorRequirement
		for _, expr := range selector.MatchExpressions {
			var op corev1.NodeSelectorOperator
			switch expr.Operator {
			case metav1.LabelSelectorOpIn:
				op = corev1.NodeSelectorOpIn
			case metav1.LabelSelectorOpNotIn:
				op = corev1.NodeSelectorOpNotIn
			case metav1.LabelSelectorOpExists:
				op = corev1.NodeSelectorOpExists
			case metav1.LabelSelectorOpDoesNotExist:
				op = corev1.NodeSelectorOpDoesNotExist
			default:
				continue
			}
			reqs = append(reqs, corev1.NodeSelectorRequirement{
				Key:      expr.Key,
				Operator: op,
				Values:   expr.Values,
			})
		}
		if len(reqs) > 0 {
			if podSpec.Affinity == nil {
				podSpec.Affinity = &corev1.Affinity{}
			}
			if podSpec.Affinity.NodeAffinity == nil {
				podSpec.Affinity.NodeAffinity = &corev1.NodeAffinity{}
			}
			reqAffinity := podSpec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
			if reqAffinity == nil || len(reqAffinity.NodeSelectorTerms) == 0 {
				podSpec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution = &corev1.NodeSelector{
					NodeSelectorTerms: []corev1.NodeSelectorTerm{
						{MatchExpressions: reqs},
					},
				}
			} else {
				for i := range reqAffinity.NodeSelectorTerms {
					reqAffinity.NodeSelectorTerms[i].MatchExpressions = append(reqAffinity.NodeSelectorTerms[i].MatchExpressions, reqs...)
				}
			}
		}
	}
}

// ensureDefaultTolerationsAndNodeEnv ensures a catch-all toleration is always present so passive
// health checks schedule onto all tainted nodes (even when Diagnostic.spec.template specifies other
// tolerations), and injects NODE_NAME into every container.
func ensureDefaultTolerationsAndNodeEnv(podSpec *corev1.PodSpec) {
	hasCatchAll := false
	for _, t := range podSpec.Tolerations {
		if t.Key == "" && t.Operator == corev1.TolerationOpExists && t.Effect == "" && t.TolerationSeconds == nil {
			hasCatchAll = true
			break
		}
	}
	if !hasCatchAll {
		podSpec.Tolerations = append(podSpec.Tolerations, corev1.Toleration{
			Operator: corev1.TolerationOpExists,
		})
	}
	for i := range podSpec.Containers {
		c := &podSpec.Containers[i]
		hasNodeName := false
		for _, env := range c.Env {
			if env.Name == "NODE_NAME" {
				hasNodeName = true
				break
			}
		}
		if !hasNodeName {
			c.Env = append(c.Env, corev1.EnvVar{
				Name: "NODE_NAME",
				ValueFrom: &corev1.EnvVarSource{
					FieldRef: &corev1.ObjectFieldSelector{
						FieldPath: "spec.nodeName",
					},
				},
			})
		}
	}
}
