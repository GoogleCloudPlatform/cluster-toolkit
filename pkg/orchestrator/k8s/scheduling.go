// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package k8s

import (
	"cmp"
	"fmt"
	"hpc-toolkit/pkg/config"
	"hpc-toolkit/pkg/orchestrator"
	"slices"
	"strings"

	"gopkg.in/yaml.v2"
	corev1 "k8s.io/api/core/v1"
	k8syaml "sigs.k8s.io/yaml"
)

// BuildBaseNodeSelector builds the generic Kubernetes nodeSelector map from node affinity labels
// (skipping OR/pipe constraints handled by GetAffinity) and optional CPU machine pinning.
func BuildBaseNodeSelector(opts SchedulingOptions) (map[string]string, error) {
	nodeSelector := make(map[string]string)

	for k, v := range opts.NodeAffinityLabels {
		if strings.Contains(v, "|") {
			continue
		}
		if k == GKETPUTopologyLabel {
			trimmed := strings.ToLower(strings.TrimSpace(v))
			if !config.TopologyRegex.MatchString(trimmed) {
				return nil, fmt.Errorf("invalid topology format %q for key %s", v, k)
			}
			nodeSelector[k] = trimmed
			continue
		}
		nodeSelector[k] = v
	}

	if opts.PinCPUMachine {
		normalized := strings.ToLower(strings.TrimSpace(opts.MachineType))
		if normalized != "" && !HasUserCPUPoolConstraint(opts.NodeAffinityLabels) {
			nodeSelector[corev1.LabelInstanceTypeStable] = normalized
		}
	}

	return nodeSelector, nil
}

// MarshalNodeSelectorYAML marshals a non-empty nodeSelector map and indents each line by indent spaces.
func MarshalNodeSelectorYAML(nodeSelector map[string]string, indent int) (string, error) {
	if len(nodeSelector) == 0 {
		return "", nil
	}
	b, err := yaml.Marshal(nodeSelector)
	if err != nil {
		return "", fmt.Errorf("failed to marshal nodeSelector: %w", err)
	}
	return IndentYAML(string(b), indent), nil
}

func excludedNodePoolValues(extra []string) []string {
	excluded := []string{"default-pool"}
	for _, pool := range extra {
		if pool != "" && !slices.Contains(excluded, pool) {
			excluded = append(excluded, pool)
		}
	}
	return excluded
}

func appendAcceleratorExclusions(term *corev1.NodeSelectorTerm, userConstraints map[string]string) {
	for _, key := range []string{GKEAcceleratorLabel, GKETPUAcceleratorLabel} {
		if strings.TrimSpace(userConstraints[key]) == "" {
			term.MatchExpressions = append(term.MatchExpressions, corev1.NodeSelectorRequirement{
				Key:      key,
				Operator: corev1.NodeSelectorOpDoesNotExist,
			})
		}
	}
}

// GetAffinity builds a Kubernetes NodeAffinity from excluded node pools, accelerator exclusions,
// and pipe-separated (OR) node constraint expressions.
func GetAffinity(opts SchedulingOptions) (*corev1.Affinity, error) {
	term := corev1.NodeSelectorTerm{}
	if !opts.OmitGKENodePool {
		term.MatchExpressions = append(term.MatchExpressions, corev1.NodeSelectorRequirement{
			Key:      GKENodePoolLabel,
			Operator: corev1.NodeSelectorOpNotIn,
			Values:   excludedNodePoolValues(opts.ExcludedNodePools),
		})
	}
	if opts.ExcludeAccelerators {
		appendAcceleratorExclusions(&term, opts.NodeAffinityLabels)
	}
	keys := make([]string, 0, len(opts.NodeAffinityLabels))
	for k := range opts.NodeAffinityLabels {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	for _, k := range keys {
		v := opts.NodeAffinityLabels[k]
		if !strings.Contains(v, "|") {
			continue
		}
		values, err := parseAffinityValues(k, v)
		if err != nil {
			return nil, err
		}
		if len(values) == 0 {
			continue
		}
		term.MatchExpressions = append(
			term.MatchExpressions,
			corev1.NodeSelectorRequirement{
				Key:      k,
				Operator: corev1.NodeSelectorOpIn,
				Values:   values,
			},
		)
	}

	if len(term.MatchExpressions) == 0 {
		return nil, nil
	}

	return &corev1.Affinity{
		NodeAffinity: &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{term},
			},
		},
	}, nil
}

// BuildAffinityYAML marshals the resolved NodeAffinity indented for pod template specs.
func BuildAffinityYAML(opts SchedulingOptions) (string, error) {
	affinity, err := GetAffinity(opts)
	if err != nil {
		return "", err
	}
	if affinity == nil {
		return "", nil
	}
	b, err := k8syaml.Marshal(affinity)
	if err != nil {
		return "", fmt.Errorf("failed to marshal affinity: %w", err)
	}
	return IndentYAML(string(b), 16), nil
}

// AddTopologyLabel validates topology compatibility and adds GKETPUTopologyLabel when static/dynamic slicing is off.
func AddTopologyLabel(nodeSelector map[string]string, schedOpts SchedulingOptions, isGPU, isCPUMachine bool) error {
	if schedOpts.Topology == "" {
		return nil
	}
	if isGPU || isCPUMachine {
		return fmt.Errorf("topology is not allowed for GPU and CPU jobs")
	}
	if !schedOpts.IsDynamicSlicing && !schedOpts.IsStaticSlicing {
		if _, hasFallback := schedOpts.NodeAffinityLabels[GKETPUTopologyLabel]; !hasFallback {
			nodeSelector[GKETPUTopologyLabel] = schedOpts.Topology
		}
	}
	return nil
}

// GetTolerations returns standard TPU tolerations when acceleratorType is a TPU type.
func GetTolerations(acceleratorType string) []corev1.Toleration {
	if acceleratorType == "" || !config.IsTPU(acceleratorType) {
		return nil
	}
	return []corev1.Toleration{
		{
			Key:      "google.com/tpu",
			Operator: corev1.TolerationOpExists,
			Effect:   corev1.TaintEffectNoSchedule,
		},
	}
}

// MarshalTolerationsYAML marshals tolerations and indents each line by indent spaces.
func MarshalTolerationsYAML(tolerations []corev1.Toleration, indent int) (string, error) {
	if len(tolerations) == 0 {
		return "", nil
	}
	b, err := k8syaml.Marshal(tolerations)
	if err != nil {
		return "", fmt.Errorf("failed to marshal tolerations: %w", err)
	}
	return IndentYAML(string(b), indent), nil
}

// HasUserCPUPoolConstraint reports whether user node constraints already pin a CPU pool/machine/family/class.
func HasUserCPUPoolConstraint(constraints map[string]string) bool {
	for _, key := range []string{corev1.LabelInstanceTypeStable, GKENodePoolLabel, MachineFamilyLabel, ComputeClassLabel} {
		if strings.TrimSpace(constraints[key]) != "" {
			return true
		}
	}
	return false
}

// IsCustomMachineType reports whether lower is a GCE custom machine type name.
func IsCustomMachineType(lower string) bool {
	return strings.HasPrefix(lower, "custom-") || strings.Contains(lower, "-custom-")
}

// PredefinedMachineFamily extracts the GCE predefined machine family prefix (e.g. "n2" from "n2-standard-8").
func PredefinedMachineFamily(machineType string) string {
	lower := strings.ToLower(strings.TrimSpace(machineType))
	switch lower {
	case "", "custom":
		return ""
	case "f1-micro", "g1-small":
		return "n1"
	}
	if IsCustomMachineType(lower) {
		return ""
	}
	family, _, ok := strings.Cut(lower, "-")
	if !ok || family == "" {
		return ""
	}
	return family
}

func (o *Orchestrator) hasGKENodePoolLabel(machineType string, pool *PoolCapacity) bool {
	if o.client.LabelScheme() != SchemeGKE {
		return false
	}
	if o.client.Inventory == nil || o.client.Inventory.ExplicitMode || len(o.client.Inventory.Pools) == 0 {
		return true
	}
	if pool != nil {
		return pool.NodePoolName != ""
	}
	if matched, ok := o.client.findK8sPoolForRequest("", machineType); ok {
		return matched.NodePoolName != ""
	}
	for _, p := range o.client.Inventory.Pools {
		if p.NodePoolName != "" {
			return true
		}
	}
	return false
}

func (o *Orchestrator) buildSchedulingOptions(job orchestrator.JobDefinition, profile JobProfile, originalAccelType string) SchedulingOptions {
	machineType := job.MachineType
	pinCPU := false
	if pinTarget := o.client.resolveK8sGKECPUPinMachine(job, profile); pinTarget != "" {
		pinCPU = true
		machineType = pinTarget
	}
	return SchedulingOptions{
		NodeAffinityLabels: job.NodeConstraint,
		Topology:           job.Topology,
		Scheduler:          job.GKEScheduler,
		MachineType:        machineType,
		IsTPU:              isK8sTPUTarget(originalAccelType, job.MachineType, profile),
		PinCPUMachine:      pinCPU,
		OmitGKENodePool:    !o.hasGKENodePoolLabel(job.MachineType, profile.K8sPool),
	}
}

func (o *Orchestrator) buildNodeSelector(schedOpts SchedulingOptions, job orchestrator.JobDefinition, profile JobProfile) (string, error) {
	nodeSelector, err := BuildBaseNodeSelector(schedOpts)
	if err != nil {
		return "", err
	}
	accelLabel, isTPU, isGPU := o.resolveNodeSelectorAccelerator(job, profile)
	if err := o.applyPlatformNodeSelectorLabels(nodeSelector, schedOpts, profile, accelLabel, job.ComputeType, job.MachineType, isTPU, isGPU, profile.IsCPUMachine); err != nil {
		return "", err
	}
	return MarshalNodeSelectorYAML(nodeSelector, 16)
}

func (o *Orchestrator) resolveNodeSelectorAccelerator(job orchestrator.JobDefinition, profile JobProfile) (accelLabel string, isTPU, isGPU bool) {
	target := cmp.Or(strings.TrimSpace(job.MachineType), strings.TrimSpace(job.ComputeType))
	isTPU = isK8sTPUTarget(job.ComputeType, job.MachineType, profile)
	isGPU = !profile.IsCPUMachine && !isTPU
	if !profile.IsCPUMachine {
		accelLabel = o.client.resolveK8sGKEAcceleratorLabel(target, profile, isTPU)
	}
	return accelLabel, isTPU, isGPU
}

func (o *Orchestrator) applyPlatformNodeSelectorLabels(nodeSelector map[string]string, schedOpts SchedulingOptions, profile JobProfile, accelLabel, computeType, machineType string, isTPU, isGPU, isCPUMachine bool) error {
	if o.client.LabelScheme() == SchemeGKE {
		return o.applyGKESchemeNodeSelectorLabels(nodeSelector, schedOpts, profile, accelLabel, computeType, machineType, isTPU, isGPU, isCPUMachine)
	}
	if schedOpts.Topology != "" && (isGPU || isCPUMachine) {
		return fmt.Errorf("topology is not allowed for GPU and CPU jobs")
	}
	if o.client.LabelScheme() == SchemeGeneric || isGPU || isCPUMachine {
		o.client.applyGenericObservedNodeSelector(nodeSelector, schedOpts.NodeAffinityLabels, profile, computeType, machineType, isGPU)
	}
	return nil
}

func (o *Orchestrator) applyGKESchemeNodeSelectorLabels(nodeSelector map[string]string, schedOpts SchedulingOptions, profile JobProfile, accelLabel, computeType, machineType string, isTPU, isGPU, isCPUMachine bool) error {
	if accelLabel != "" && !isCPUMachine {
		if isTPU {
			nodeSelector[GKETPUAcceleratorLabel] = accelLabel
		} else {
			nodeSelector[GKEAcceleratorLabel] = accelLabel
		}
	} else if isGPU || isTPU {
		o.client.applyGenericObservedNodeSelector(nodeSelector, schedOpts.NodeAffinityLabels, profile, computeType, machineType, isGPU)
	}
	return AddTopologyLabel(nodeSelector, schedOpts, isGPU, isCPUMachine)
}

func (o *Orchestrator) buildTopologyAnnotation(opts ManifestOptions) string {
	var topologyAnnotation map[string]string
	if o.client.LabelScheme() != SchemeGKE {
		topologyAnnotation = buildTPUSliceGangAnnotations(opts.WorkloadName, opts.NumSlices, opts.DynamicTPUSlice)
	} else if opts.Topology != "" {
		topologyAnnotation = map[string]string{
			"cloud.google.com/gke-tpu-slice-topology": opts.Topology,
		}
	}
	if len(topologyAnnotation) > 0 {
		if b, err := yaml.Marshal(topologyAnnotation); err == nil {
			return IndentYAML(string(b), 16)
		}
	}
	return ""
}

func (o *Orchestrator) resolveGPUWorkloadTolerationResource(computeType, machineType, cpuReq, memReq string, profile JobProfile, isTPU bool) string {
	if profile.IsCPUMachine || isTPU || strings.TrimSpace(cpuReq) != "" || strings.TrimSpace(memReq) != "" || !o.client.hasK8sGPUTarget(computeType, machineType, profile) {
		return ""
	}
	return o.client.resolveGPUResourceName(computeType, machineType, profile)
}

func (o *Orchestrator) resolveTolerationsForWorkload(job orchestrator.JobDefinition, profile JobProfile, isTPU bool, indent int) (string, error) {
	var tolerations []corev1.Toleration
	if isTPU {
		tolerations = append(tolerations, corev1.Toleration{
			Key:      "google.com/tpu",
			Operator: corev1.TolerationOpExists,
			Effect:   corev1.TaintEffectNoSchedule,
		})
	} else if gpuRes := o.resolveGPUWorkloadTolerationResource(job.ComputeType, job.MachineType, job.CPURequest, job.MemoryRequest, profile, isTPU); gpuRes != "" {
		tolerations = append(tolerations, k8sGPUTolerations(gpuRes)...)
	}
	return MarshalTolerationsYAML(tolerations, indent)
}
