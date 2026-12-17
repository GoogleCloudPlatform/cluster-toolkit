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

package gke

import (
	"cmp"
	"fmt"
	"hpc-toolkit/pkg/config"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/k8s"
	"path"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v2"
	corev1 "k8s.io/api/core/v1"
	k8syaml "sigs.k8s.io/yaml"
)

// gpuWorkloadPolicyTopologies maps GPU machine-type prefixes that require a GCE
// HIGH_THROUGHPUT workload policy to the accelerator topology that policy must carry.
// 1x72 (one full NVLink domain) is assumed for every a4x-* shape; revisit if GKE adds
// other A4X topologies or a --topology override for GPUs.
var gpuWorkloadPolicyTopologies = map[string]string{
	"a4x-": "1x72",
}

// gpuWorkloadPolicyTopology returns the required workload policy topology for GPU
// machine types that cannot be scheduled without one, or "" for all other machines.
func gpuWorkloadPolicyTopology(machineType string) string {
	lower := strings.ToLower(machineType)
	for prefix, topology := range gpuWorkloadPolicyTopologies {
		if strings.HasPrefix(lower, prefix) {
			return topology
		}
	}
	return ""
}

// requiresWorkloadPolicy reports whether the machine type is only schedulable through a
// GCE workload policy. GCE rejects dynamic compact placement groups for these machines.
func requiresWorkloadPolicy(machineType string) bool {
	return strings.Contains(strings.ToLower(machineType), "tpu7x") || gpuWorkloadPolicyTopology(machineType) != ""
}

func getNodeSelector(opts SchedulingOptions) (map[string]string, error) {
	nodeSelector := make(map[string]string)

	if opts.PlacementPolicy != "" {
		// GKE labels nodes with "cloud.google.com/placement-policy-name=<policy>" for every node pool
		// created from a pre-existing GCE resource policy, whether it is a compact placement policy or
		// a workload policy, and NAP attaches an existing policy by that same selector. So the policy
		// name always goes there. "cloud.google.com/gke-placement-group" is a GKE-managed compact group
		// identifier: on existing nodes it holds the node pool name, and under NAP it asks GKE to create
		// a group named after it. It is only added for NAP on machines that accept group placement.
		// Slashes from full URIs/paths are stripped so the label value conforms to Kubernetes RFC 1123 format.
		policyName := path.Base(strings.TrimSuffix(strings.TrimSpace(opts.PlacementPolicy), "/"))
		nodeSelector[placementPolicyNameLabel] = policyName
		if opts.IsNAP && !opts.IsTPU && !requiresWorkloadPolicy(opts.MachineType) {
			nodeSelector[placementGroupLabel] = policyName
		}
	}

	for k, v := range opts.NodeAffinityLabels {
		// Skip if it has a pipe (will go to affinity)
		if strings.Contains(v, "|") {
			continue
		}
		// Validate topology format
		if k == tpuTopologyLabel {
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
		addCPUMachineSelectors(nodeSelector, opts.NodeAffinityLabels, opts.IsNAP || opts.ClusterNAPEnabled, opts.MachineType)
	}

	if len(nodeSelector) == 0 {
		return nil, nil
	}
	return nodeSelector, nil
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

func GetAffinity(opts SchedulingOptions) (*corev1.Affinity, error) {
	term := corev1.NodeSelectorTerm{}
	if !opts.OmitGKENodePool {
		term.MatchExpressions = append(term.MatchExpressions, corev1.NodeSelectorRequirement{
			Key:      nodePoolLabel,
			Operator: corev1.NodeSelectorOpNotIn,
			Values:   excludedNodePoolValues(opts.ExcludedNodePools),
		})
	}
	if opts.ExcludeAccelerators {
		appendAcceleratorExclusions(&term, opts.NodeAffinityLabels)
	}
	// Collect and sort keys of NodeAffinityLabels to ensure deterministic output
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

func parseAffinityValues(k string, v string) ([]string, error) {
	if v == "" {
		return nil, nil
	}

	if k == tpuTopologyLabel && strings.Contains(v, "|") {
		return nil, fmt.Errorf("multiple topologies in node constraints are not supported for key %s: got %q. GKE Warden validation rejects templates targeting multiple topologies", k, v)
	}

	var values []string
	for _, val := range strings.Split(v, "|") {
		trimmed := strings.TrimSpace(val)
		if trimmed == "" {
			return nil, fmt.Errorf("invalid node constraint for key %s: empty element in %q", k, v)
		}
		if !slices.Contains(values, trimmed) {
			values = append(values, trimmed)
		}
	}

	return values, nil
}

// GetTopologyAnnotation returns the GKE and Kueue topology annotations for the given topology and slice count.
// It dynamically selects the appropriate Kueue annotation key based on whether it is a single-slice or multi-slice job.
func GetTopologyAnnotation(topology string, machineType string, numSlices int, nodesPerSlice int) map[string]string {
	if topology == "" {
		return nil
	}

	annotationKey := "kueue.x-k8s.io/podset-required-topology"
	annotations := map[string]string{
		"cloud.google.com/gke-tpu-slice-topology": topology,
	}
	partitionValue := fmt.Sprintf("%s%s-id", tpuSliceLabelPrefix, topology)
	if strings.Contains(strings.ToLower(machineType), "tpu7x") {
		partitionValue = fmt.Sprintf("%s%s-id", tpuPartitionLabelPrefix, topology)
	}
	if numSlices > 1 {
		annotationKey = "kueue.x-k8s.io/podset-slice-required-topology"
		annotations["kueue.x-k8s.io/podset-slice-size"] = strconv.Itoa(nodesPerSlice)
	}
	annotations[annotationKey] = partitionValue
	return annotations
}

func arm64ArchToleration() corev1.Toleration {
	return corev1.Toleration{
		Key:      k8s.ArchLabel,
		Operator: corev1.TolerationOpEqual,
		Value:    "arm64",
		Effect:   corev1.TaintEffectNoSchedule,
	}
}

func isArchTolerationCovered(existing []corev1.Toleration, candidate corev1.Toleration) bool {
	if candidate.Key != k8s.ArchLabel {
		return false
	}
	for _, t := range existing {
		if t.Key != k8s.ArchLabel {
			continue
		}
		if t.Effect != "" && t.Effect != candidate.Effect {
			continue
		}
		if t.Operator == corev1.TolerationOpExists || (t.Operator == candidate.Operator && t.Value == candidate.Value) {
			return true
		}
	}
	return false
}

func appendUniqueTolerations(dst []corev1.Toleration, extras ...corev1.Toleration) []corev1.Toleration {
	for _, tol := range extras {
		if slices.Contains(dst, tol) || isArchTolerationCovered(dst, tol) {
			continue
		}
		dst = append(dst, tol)
	}
	return dst
}

func GetTolerations(acceleratorType string) []corev1.Toleration {
	if acceleratorType == "" {
		return nil
	}
	if config.IsTPU(acceleratorType) {
		return []corev1.Toleration{
			{
				Key:      "google.com/tpu",
				Operator: corev1.TolerationOpExists,
				Effect:   corev1.TaintEffectNoSchedule,
			},
		}
	}
	if isKnownARM64MachineType(acceleratorType) {
		return []corev1.Toleration{arm64ArchToleration()}
	}
	return nil
}

func appendAcceleratorExclusions(term *corev1.NodeSelectorTerm, userConstraints map[string]string) {
	for _, key := range []string{k8s.GKEAcceleratorLabel, k8s.GKETPUAcceleratorLabel} {
		if strings.TrimSpace(userConstraints[key]) == "" {
			term.MatchExpressions = append(term.MatchExpressions, corev1.NodeSelectorRequirement{
				Key:      key,
				Operator: corev1.NodeSelectorOpDoesNotExist,
			})
		}
	}
}

func hasUserCPUPoolConstraint(constraints map[string]string) bool {
	for _, key := range []string{corev1.LabelInstanceTypeStable, nodePoolLabel, machineFamilyLabel, computeClassLabel} {
		if strings.TrimSpace(constraints[key]) != "" {
			return true
		}
	}
	return false
}

func isCustomMachineType(lower string) bool {
	return strings.HasPrefix(lower, "custom-") || strings.Contains(lower, "-custom-")
}

func predefinedMachineFamily(machineType string) string {
	lower := strings.ToLower(strings.TrimSpace(machineType))
	switch lower {
	case "", "custom":
		return ""
	case "f1-micro", "g1-small":
		return "n1"
	}
	if isCustomMachineType(lower) {
		return ""
	}
	family, _, ok := strings.Cut(lower, "-")
	if !ok || family == "" {
		return ""
	}
	return family
}

func addCPUMachineSelectors(nodeSelector, userConstraints map[string]string, napEnabled bool, machineType string) {
	normalized := strings.ToLower(strings.TrimSpace(machineType))
	if normalized == "" || hasUserCPUPoolConstraint(userConstraints) {
		return
	}
	nodeSelector[corev1.LabelInstanceTypeStable] = normalized
	if napEnabled {
		if family := predefinedMachineFamily(normalized); family != "" {
			nodeSelector[machineFamilyLabel] = family
		}
	}
}

func (g *GKEOrchestrator) hasStaticNodePoolForMachineType(machineType, provisioning, reservationName string) bool {
	if strings.TrimSpace(machineType) == "" {
		return false
	}
	prov := strings.ToLower(strings.TrimSpace(provisioning))
	return slices.ContainsFunc(g.clusterDesc.NodePools, func(np gkeJobNodePool) bool {
		return g.isEligibleStaticCPUPool(np, machineType, prov, reservationName)
	})
}

func (g *GKEOrchestrator) isEligibleStaticCPUPool(np gkeJobNodePool, machineType, prov, reservationName string) bool {
	if np.Name == "default-pool" || isSystemPool(np) || len(np.Config.Accelerators) > 0 ||
		g.getNodeCount(np) == 0 || !strings.EqualFold(np.Config.MachineType, machineType) {
		return false
	}
	if provisioningMismatchesPool(prov, reservationName, np) {
		return false
	}
	copiesAllTaints := prov == "reservation" && poolMatchesReservation(np.Config, reservationName)
	toleratesARM64 := g.cachedMachineArchitecture(machineType, "") == "arm64" || isKnownARM64MachineType(machineType)
	return !hasBlockingTaint(np.Config.Taints, prov, reservationName, copiesAllTaints, toleratesARM64)
}

func (g *GKEOrchestrator) shouldPinCPUMachine(isCPUMachine bool, cpuReq, memReq, napProvisioning, napReservation, machineType string) bool {
	if !isCPUMachine {
		return false
	}
	if cpuReq != "" || memReq != "" || strings.TrimSpace(napProvisioning) != "" {
		return true
	}
	return g.napEnabled && !g.hasStaticNodePoolForMachineType(machineType, napProvisioning, napReservation)
}

func pipeConstraintContains(constraintVal, target string) bool {
	for part := range strings.SplitSeq(constraintVal, "|") {
		if strings.EqualFold(strings.TrimSpace(part), target) {
			return true
		}
	}
	return false
}

func headPoolMatchesUserMachine(headMachine, targetMachine string, constraints map[string]string) bool {
	if strings.TrimSpace(headMachine) == "" {
		return false
	}
	if inst := strings.TrimSpace(constraints[corev1.LabelInstanceTypeStable]); inst != "" {
		return pipeConstraintContains(inst, headMachine)
	}
	if fam := strings.TrimSpace(constraints[machineFamilyLabel]); fam != "" {
		headFamily := predefinedMachineFamily(headMachine)
		return headFamily != "" && pipeConstraintContains(fam, headFamily)
	}
	return strings.EqualFold(headMachine, targetMachine)
}

// normalizeGKETaintEffect maps GKE Container API NodeTaint.Effect enum values
// (NO_SCHEDULE, NO_EXECUTE, PREFER_NO_SCHEDULE) and case-insensitive Kubernetes
// taint effect names to canonical corev1.TaintEffect values.
func normalizeGKETaintEffect(effect string) corev1.TaintEffect {
	trimmed := strings.TrimSpace(effect)
	switch strings.ToUpper(trimmed) {
	case "NO_SCHEDULE", "NOSCHEDULE":
		return corev1.TaintEffectNoSchedule
	case "PREFER_NO_SCHEDULE", "PREFERNOSCHEDULE":
		return corev1.TaintEffectPreferNoSchedule
	case "NO_EXECUTE", "NOEXECUTE":
		return corev1.TaintEffectNoExecute
	default:
		return corev1.TaintEffect(trimmed)
	}
}

func isToleratedProvisioningTaint(t gkeTaint, effect corev1.TaintEffect, prov, reservationName string) bool {
	if effect != corev1.TaintEffectNoSchedule {
		return false
	}
	if prov == "spot" && t.Key == "cloud.google.com/gke-provisioning" && t.Value == "spot" {
		return true
	}
	if prov == "reservation" && t.Key == "cloud.google.com/reservation-name" {
		reqRes := parseReservationURI(reservationName)
		taintRes := parseReservationURI(t.Value)
		return reqRes.Name != "" && taintRes.Name == reqRes.Name
	}
	return false
}

func isToleratedArchTaint(t gkeTaint, effect corev1.TaintEffect, toleratesARM64 bool) bool {
	return toleratesARM64 &&
		effect == corev1.TaintEffectNoSchedule &&
		t.Key == k8s.ArchLabel &&
		strings.EqualFold(strings.TrimSpace(t.Value), "arm64")
}

func hasBlockingTaint(taints []gkeTaint, prov, reservationName string, copiesAllPoolTaints, toleratesARM64 bool) bool {
	if copiesAllPoolTaints {
		return false
	}
	return slices.ContainsFunc(taints, func(t gkeTaint) bool {
		effect := normalizeGKETaintEffect(t.Effect)
		if isToleratedProvisioningTaint(t, effect, prov, reservationName) || isToleratedArchTaint(t, effect, toleratesARM64) {
			return false
		}
		return effect == corev1.TaintEffectNoSchedule || effect == corev1.TaintEffectNoExecute
	})
}

func matchParsedReservation(poolRes parsedReservation, poolLabels map[string]string, reqRes parsedReservation) bool {
	if poolRes.Name == "" || !strings.EqualFold(poolRes.Name, reqRes.Name) {
		return false
	}
	if reqRes.Project != "" {
		poolProject := cmp.Or(poolRes.Project, strings.TrimSpace(poolLabels["cloud.google.com/reservation-project"]))
		if !strings.EqualFold(poolProject, reqRes.Project) {
			return false
		}
	}
	if reqRes.Block != "" {
		poolBlock := cmp.Or(poolRes.Block, strings.TrimSpace(poolLabels["cloud.google.com/reservation-blocks"]))
		if !strings.EqualFold(poolBlock, reqRes.Block) {
			return false
		}
	}
	if reqRes.Subblock != "" {
		poolSubblock := cmp.Or(poolRes.Subblock, strings.TrimSpace(poolLabels["cloud.google.com/reservation-subblocks"]))
		if !strings.EqualFold(poolSubblock, reqRes.Subblock) {
			return false
		}
	}
	return true
}

func poolMatchesReservation(cfg gkeNodePoolConfig, reservationName string) bool {
	reqRes := parseReservationURI(reservationName)
	if reqRes.Name == "" {
		return false
	}
	if lblVal := strings.TrimSpace(cfg.Labels["cloud.google.com/reservation-name"]); lblVal != "" {
		if matchParsedReservation(parseReservationURI(lblVal), cfg.Labels, reqRes) {
			return true
		}
	}
	if ra := cfg.ReservationAffinity; ra != nil &&
		strings.EqualFold(ra.ConsumeReservationType, "SPECIFIC_RESERVATION") &&
		ra.Key == "compute.googleapis.com/reservation-name" {
		for _, v := range ra.Values {
			if matchParsedReservation(parseReservationURI(v), cfg.Labels, reqRes) {
				return true
			}
		}
	}
	return false
}

func provisioningMismatchesPool(prov, reservationName string, np gkeJobNodePool) bool {
	switch prov {
	case "reservation":
		return !poolMatchesReservation(np.Config, reservationName)
	case "spot":
		return !np.Config.Spot
	case "on-demand":
		return np.Config.Spot
	default:
		return false
	}
}

func (g *GKEOrchestrator) shouldExcludeHeadPool(headNP gkeJobNodePool, schedOpts *SchedulingOptions, prov, reservationName string) bool {
	if g.getNodeCount(headNP) == 0 ||
		!headPoolMatchesUserMachine(headNP.Config.MachineType, schedOpts.MachineType, schedOpts.NodeAffinityLabels) ||
		provisioningMismatchesPool(prov, reservationName, headNP) {
		return true
	}
	// resolveReservationTolerations only copies extra pool taints when the pool's machine type matches schedOpts.MachineType.
	copiesAllPoolTaints := prov == "reservation" && strings.EqualFold(headNP.Config.MachineType, schedOpts.MachineType)
	toleratesARM64 := g.cachedMachineArchitecture(schedOpts.MachineType, "") == "arm64" || isKnownARM64MachineType(schedOpts.MachineType)
	return hasBlockingTaint(headNP.Config.Taints, prov, reservationName, copiesAllPoolTaints, toleratesARM64)
}

func (g *GKEOrchestrator) shouldSkipCPUHeadPoolAvoidance(schedOpts *SchedulingOptions) bool {
	return schedOpts == nil ||
		!g.kueueEnabled() ||
		!schedOpts.PinCPUMachine ||
		len(g.clusterDesc.NodePools) == 0 ||
		strings.TrimSpace(schedOpts.NodeAffinityLabels[nodePoolLabel]) != "" ||
		strings.TrimSpace(schedOpts.NodeAffinityLabels[computeClassLabel]) != ""
}

// applyCPUHeadPoolAvoidance excludes incompatible or deleted Pathways head pools via NotIn so
// Kueue skips pathways-flavor* and falls through to flavor-default on static and NAP clusters.
func (g *GKEOrchestrator) applyCPUHeadPoolAvoidance(schedOpts *SchedulingOptions, provisioning, reservationName string, dryRun bool) {
	if g.shouldSkipCPUHeadPoolAvoidance(schedOpts) {
		return
	}
	var customHeadPools map[string]bool
	if !dryRun {
		customHeadPools = g.pathwaysFlavorNodePools()
	}
	prov := strings.ToLower(strings.TrimSpace(provisioning))
	existingPools := make(map[string]bool, len(g.clusterDesc.NodePools))
	for _, headNP := range g.clusterDesc.NodePools {
		existingPools[headNP.Name] = true
		if !isCPUOnlyNodePool(headNP) || isSystemPool(headNP) {
			continue
		}
		isHeadPool := isCandidatePathwaysHeadPool(headNP) || customHeadPools[headNP.Name]
		if isHeadPool && g.shouldExcludeHeadPool(headNP, schedOpts, prov, reservationName) {
			schedOpts.ExcludedNodePools = append(schedOpts.ExcludedNodePools, headNP.Name)
		}
	}
	schedOpts.ExcludedNodePools = append(schedOpts.ExcludedNodePools, missingExcludedHeadPools(customHeadPools, existingPools)...)
}

func missingExcludedHeadPools(customHeadPools, existingPools map[string]bool) []string {
	var missing []string
	for pool := range customHeadPools {
		if !existingPools[pool] {
			missing = append(missing, pool)
		}
	}
	slices.Sort(missing)
	return missing
}

func (g *GKEOrchestrator) addTopologyLabel(nodeSelector map[string]string, schedOpts SchedulingOptions, isGPU bool, isCPUMachine bool) error {
	if schedOpts.Topology != "" {
		if isGPU || isCPUMachine {
			return fmt.Errorf("topology is not allowed for GPU and CPU jobs")
		}
		if !schedOpts.IsDynamicSlicing && !schedOpts.IsStaticSlicing {
			_, hasFallback := schedOpts.NodeAffinityLabels[tpuTopologyLabel]
			if !hasFallback {
				nodeSelector[tpuTopologyLabel] = schedOpts.Topology
			}
		}
	}
	return nil
}

func injectProvisioningLabels(nodeSelector map[string]string, provisioning string, reservation string) {
	switch strings.ToLower(provisioning) {
	case "spot":
		nodeSelector["cloud.google.com/gke-provisioning"] = "spot"
	case "on-demand":
		nodeSelector["cloud.google.com/gke-provisioning"] = "standard"
	case "reservation":
		res := parseReservationURI(reservation)
		if res.Name != "" {
			nodeSelector["cloud.google.com/reservation-name"] = res.Name
			nodeSelector["cloud.google.com/reservation-affinity"] = "specific"
		}
		if res.Project != "" {
			nodeSelector["cloud.google.com/reservation-project"] = res.Project
		}
		if res.Block != "" {
			nodeSelector["cloud.google.com/reservation-blocks"] = res.Block
		}
		if res.Subblock != "" {
			nodeSelector["cloud.google.com/reservation-subblocks"] = res.Subblock
		}
	}
}

func (g *GKEOrchestrator) buildNodeSelectorWithProfile(schedOpts SchedulingOptions, job orchestrator.JobDefinition, profile JobProfile) (string, error) {
	nodeSelector := make(map[string]string)
	existing, err := getNodeSelector(schedOpts)
	if err != nil {
		return "", err
	}
	for k, v := range existing {
		nodeSelector[k] = v
	}

	// Inject unified consumption options
	injectProvisioningLabels(nodeSelector, job.GKENAPProvisioning, job.GKENAPReservation)

	accelLabel, isTPU, isGPU, err := g.resolveNodeSelectorAccelerator(job, profile)
	if err != nil {
		return "", err
	}
	if err := g.applyPlatformNodeSelectorLabels(nodeSelector, schedOpts, profile, accelLabel, job.ComputeType, job.MachineType, isTPU, isGPU, profile.IsCPUMachine); err != nil {
		return "", err
	}

	if len(nodeSelector) == 0 {
		return "", nil
	}
	b, err := yaml.Marshal(nodeSelector)
	if err != nil {
		return "", fmt.Errorf("failed to marshal nodeSelector: %w", err)
	}
	return indentYaml(string(b), 16), nil
}

func isK8sTPUTarget(computeType, machineType string, profile JobProfile) bool {
	if profile.IsTPU {
		return true
	}
	if profile.K8sPool != nil {
		return profile.K8sPool.IsTPU
	}
	if profile.IsCPUMachine {
		return false
	}
	return defaultTPUHardwareResolver.IsTPUMachine(machineType) || defaultTPUHardwareResolver.IsTPUMachine(computeType)
}

func (g *GKEOrchestrator) resolveNodeSelectorAccelerator(job orchestrator.JobDefinition, profile JobProfile) (accelLabel string, isTPU, isGPU bool, err error) {
	if g.mode == orchestrator.TypeK8s {
		target := cmp.Or(strings.TrimSpace(job.MachineType), strings.TrimSpace(job.ComputeType))
		isTPU = isK8sTPUTarget(job.ComputeType, job.MachineType, profile)
		isGPU = !profile.IsCPUMachine && !isTPU
		if !profile.IsCPUMachine {
			accelLabel = g.resolveK8sGKEAcceleratorLabel(target, profile, isTPU)
		}
		return accelLabel, isTPU, isGPU, nil
	}
	cap, err := g.FetchMachineCapabilities(job.MachineType, job.ClusterLocation)
	if err != nil {
		return "", false, false, fmt.Errorf("failed to fetch machine capabilities: %w", err)
	}
	if len(cap.Accelerators) > 0 {
		accelLabel = cap.Accelerators[0].Type
	}
	isTPU = !profile.IsCPUMachine && config.IsTPU(job.MachineType)
	isGPU = !profile.IsCPUMachine && !isTPU
	return accelLabel, isTPU, isGPU, nil
}

func (g *GKEOrchestrator) resolveK8sGKEAcceleratorLabel(machineType string, profile JobProfile, isTPU bool) string {
	if isTPU {
		return g.resolveK8sGKETPUAcceleratorLabel(machineType, profile)
	}
	if profile.K8sPool != nil && profile.K8sPool.IsGPU {
		return strings.TrimSpace(profile.K8sPool.GKEAcceleratorLabel)
	}
	mapped := g.GenerateGKENodeSelectorLabel(machineType)
	if mapped == "" || strings.Contains(mapped, "/") {
		return ""
	}
	if config.ValidGPUAccelerators[strings.ToLower(mapped)] || !strings.EqualFold(mapped, strings.TrimSpace(machineType)) {
		return mapped
	}
	return ""
}

// resolveK8sGKETPUAcceleratorLabel prefers the observed pool label and falls back to the static machine map only
// when no pool matched. GenerateGKENodeSelectorLabel echoes unmapped input (e.g. "ct5l-hightpu-8t", "bm-host"),
// so a raw machine type is never emitted as the accelerator label.
func (g *GKEOrchestrator) resolveK8sGKETPUAcceleratorLabel(machineType string, profile JobProfile) string {
	if profile.K8sPool != nil && profile.K8sPool.IsTPU {
		if obs := strings.TrimSpace(profile.K8sPool.GKETPUAcceleratorLabel); obs != "" && !strings.Contains(obs, "/") {
			return obs
		}
		return ""
	}
	mapped := g.GenerateGKENodeSelectorLabel(machineType)
	if mapped == "" || strings.Contains(mapped, "/") || strings.EqualFold(mapped, strings.TrimSpace(machineType)) {
		return ""
	}
	return mapped
}

func (g *GKEOrchestrator) applyPlatformNodeSelectorLabels(nodeSelector map[string]string, schedOpts SchedulingOptions, profile JobProfile, accelLabel, computeType, machineType string, isTPU, isGPU, isCPUMachine bool) error {
	if g.mode != orchestrator.TypeK8s || g.labelScheme() == k8s.SchemeGKE {
		return g.applyGKEPlatformNodeSelectorLabels(nodeSelector, schedOpts, profile, accelLabel, computeType, machineType, isTPU, isGPU, isCPUMachine)
	}
	if schedOpts.Topology != "" && (isGPU || isCPUMachine) {
		return fmt.Errorf("topology is not allowed for GPU and CPU jobs")
	}
	if g.labelScheme() == k8s.SchemeGeneric || isGPU || isCPUMachine {
		g.applyGenericObservedNodeSelector(nodeSelector, schedOpts.NodeAffinityLabels, profile, computeType, machineType, isGPU)
	}
	return nil
}

func (g *GKEOrchestrator) applyGKEPlatformNodeSelectorLabels(nodeSelector map[string]string, schedOpts SchedulingOptions, profile JobProfile, accelLabel, computeType, machineType string, isTPU, isGPU, isCPUMachine bool) error {
	if accelLabel != "" && !isCPUMachine {
		if isTPU {
			nodeSelector[k8s.GKETPUAcceleratorLabel] = accelLabel
		} else {
			nodeSelector[k8s.GKEAcceleratorLabel] = accelLabel
		}
	} else if g.mode == orchestrator.TypeK8s && (isGPU || isTPU) {
		g.applyGenericObservedNodeSelector(nodeSelector, schedOpts.NodeAffinityLabels, profile, computeType, machineType, isGPU)
	}
	return g.addTopologyLabel(nodeSelector, schedOpts, isGPU, isCPUMachine)
}

func hasNodeLabelConstraint(nodeSelector, affinityLabels map[string]string, keys ...string) bool {
	for _, key := range keys {
		if _, inSel := nodeSelector[key]; inSel {
			return true
		}
		if _, inAff := affinityLabels[key]; inAff {
			return true
		}
	}
	return false
}

func gpuProductLabelConstraintKeys(prodKey string) []string {
	if prodKey == k8s.AMDGPUProductLabel || prodKey == k8s.BetaAMDGPUProductLabel {
		return []string{k8s.AMDGPUProductLabel, k8s.BetaAMDGPUProductLabel}
	}
	return []string{prodKey}
}

func resolveVendorGPUResourceName(poolGPURes, profileGPURes, computeType, machineType string) string {
	if res := cmp.Or(strings.TrimSpace(poolGPURes), strings.TrimSpace(profileGPURes)); res != "" {
		return res
	}
	for _, q := range []string{computeType, machineType} {
		if res, ok := k8s.NormalizeGPUResourceName(q); ok {
			return res
		}
	}
	return ""
}

func (g *GKEOrchestrator) applyGenericObservedNodeSelector(nodeSelector, affinityLabels map[string]string, profile JobProfile, computeType, machineType string, isGPU bool) {
	if nodeSelector == nil {
		return
	}
	var pool k8s.PoolCapacity
	if profile.K8sPool != nil {
		pool = *profile.K8sPool
	} else if strings.TrimSpace(computeType) != "" || strings.TrimSpace(machineType) != "" {
		foundPool, ok := g.findK8sPoolForRequest(computeType, machineType)
		if !ok {
			return
		}
		pool = foundPool
	} else {
		return
	}
	if pool.InstanceTypeLabel != "" && !hasNodeLabelConstraint(nodeSelector, affinityLabels, k8s.InstanceTypeLabel) {
		nodeSelector[k8s.InstanceTypeLabel] = pool.InstanceTypeLabel
	}
	if isGPU && pool.GPUProductLabel != "" {
		vendorRes := resolveVendorGPUResourceName(pool.GPUResourceName, profile.GPUResourceName, computeType, machineType)
		prodKey := cmp.Or(strings.TrimSpace(pool.GPUProductLabelKey), k8s.DefaultGPUProductLabelKey(vendorRes))
		if prodKey != "" && !hasNodeLabelConstraint(nodeSelector, affinityLabels, gpuProductLabelConstraintKeys(prodKey)...) {
			nodeSelector[prodKey] = pool.GPUProductLabel
		}
	}
}

func (g *GKEOrchestrator) buildAffinity(schedOpts SchedulingOptions) (string, error) {
	affinity, err := GetAffinity(schedOpts)
	if err != nil {
		return "", err
	}
	if affinity != nil {
		b, err := k8syaml.Marshal(affinity)
		if err != nil {
			return "", fmt.Errorf("failed to marshal affinity: %w", err)
		}
		return indentYaml(string(b), 16), nil
	}
	return "", nil
}

func (g *GKEOrchestrator) buildTopologyAnnotation(opts ManifestOptions) string {
	var topologyAnnotation map[string]string
	if g.mode == orchestrator.TypeK8s && g.labelScheme() != k8s.SchemeGKE {
		topologyAnnotation = buildTPUSliceGangAnnotations(opts.WorkloadName, opts.NumSlices, opts.DynamicTPUSlice)
	} else if opts.IsDynamicSlicing || opts.IsStaticSlicing {
		topologyAnnotation = GetTopologyAnnotation(opts.Topology, opts.MachineType, opts.NumSlices, opts.NodesPerSlice)
	} else if opts.Topology != "" {
		topologyAnnotation = map[string]string{
			"cloud.google.com/gke-tpu-slice-topology": opts.Topology,
		}
	}
	if len(topologyAnnotation) > 0 {
		b, err := yaml.Marshal(topologyAnnotation)
		if err == nil {
			return indentYaml(string(b), 16)
		}
	}
	return ""
}
