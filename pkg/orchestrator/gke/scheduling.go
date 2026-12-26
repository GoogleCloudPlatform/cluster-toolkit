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
	"hpc-toolkit/pkg/hardware"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/k8s"
	"path"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v2"
	corev1 "k8s.io/api/core/v1"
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

// isCustomMachineType reports whether lower is a GCE custom machine type name.
func isCustomMachineType(lower string) bool {
	return strings.HasPrefix(lower, "custom-") || strings.Contains(lower, "-custom-")
}

// predefinedMachineFamily extracts the GCE predefined machine family prefix (e.g. "n2" from "n2-standard-8").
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

func setSelectorIfAbsent(nodeSelector map[string]string, key, value string) {
	if _, exists := nodeSelector[key]; !exists {
		nodeSelector[key] = value
	}
}

func getNodeSelector(opts gkeSchedulingOptions) (map[string]string, error) {
	nodeSelector, err := k8s.BuildBaseNodeSelector(opts.SchedulingOptions)
	if err != nil {
		return nil, err
	}

	if opts.PlacementPolicy != "" {
		// GKE labels nodes with "cloud.google.com/placement-policy-name=<policy>" for every node pool
		// created from a pre-existing GCE resource policy, whether it is a compact placement policy or
		// a workload policy, and NAP attaches an existing policy by that same selector. So the policy
		// name always goes there. "cloud.google.com/gke-placement-group" is a GKE-managed compact group
		// identifier: on existing nodes it holds the node pool name, and under NAP it asks GKE to create
		// a group named after it. It is only added for NAP on machines that accept group placement.
		// Slashes from full URIs/paths are stripped so the label value conforms to Kubernetes RFC 1123 format.
		policyName := path.Base(strings.TrimSuffix(strings.TrimSpace(opts.PlacementPolicy), "/"))
		setSelectorIfAbsent(nodeSelector, placementPolicyNameLabel, policyName)
		if opts.IsNAP && !opts.IsTPU && !requiresWorkloadPolicy(opts.MachineType) {
			setSelectorIfAbsent(nodeSelector, placementGroupLabel, policyName)
		}
	}

	if opts.PinCPUMachine && (opts.IsNAP || opts.ClusterNAPEnabled) && !k8s.HasUserCPUPoolConstraint(opts.NodeAffinityLabels) {
		if family := predefinedMachineFamily(opts.MachineType); family != "" {
			nodeSelector[k8s.MachineFamilyLabel] = family
		}
	}

	if len(nodeSelector) == 0 {
		return nil, nil
	}
	return nodeSelector, nil
}

// getTopologyAnnotation returns the GKE and Kueue topology annotations for the given topology and slice count.
// It dynamically selects the appropriate Kueue annotation key based on whether it is a single-slice or multi-slice job.
func getTopologyAnnotation(topology string, machineType string, numSlices int, nodesPerSlice int) map[string]string {
	topology = strings.ToLower(strings.TrimSpace(topology))
	if topology == "" {
		return nil
	}

	annotations := map[string]string{
		k8s.GKETPUSliceTopologyLabel: topology,
	}
	isTPU7x := strings.Contains(strings.ToLower(machineType), "tpu7x")
	_, isTwisted := hardware.StripTwistedTopology(topology)
	// TPU 7x super-slices (> 1 cube / > 64 chips) and twisted topologies do not have a
	// cloud.google.com/gke-tpu-partition-<topology>-id node label. Leave Kueue TAS
	// annotations to the Kueue slice controller's mutating webhook (mjobset.kb.io) so
	// dry-run manifests do not contain non-existent partition labels or wrong slice sizes.
	if isTwisted || (isTPU7x && calculateChipsFromTopology(topology) > 64) {
		return annotations
	}

	annotationKey := "kueue.x-k8s.io/podset-required-topology"
	partitionValue := fmt.Sprintf("%s%s-id", tpuSliceLabelPrefix, topology)
	if isTPU7x {
		partitionValue = fmt.Sprintf("%s%s-id", tpuPartitionLabelPrefix, topology)
	}
	if numSlices > 1 {
		annotationKey = "kueue.x-k8s.io/podset-slice-required-topology"
		annotations["kueue.x-k8s.io/podset-slice-size"] = strconv.Itoa(nodesPerSlice)
	}
	annotations[annotationKey] = partitionValue
	return annotations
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
	return !hasBlockingTaint(np.Config.Taints, prov, reservationName, copiesAllTaints)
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
	if fam := strings.TrimSpace(constraints[k8s.MachineFamilyLabel]); fam != "" {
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

func hasBlockingTaint(taints []gkeTaint, prov, reservationName string, copiesAllPoolTaints bool) bool {
	if copiesAllPoolTaints {
		return false
	}
	return slices.ContainsFunc(taints, func(t gkeTaint) bool {
		effect := normalizeGKETaintEffect(t.Effect)
		if isToleratedProvisioningTaint(t, effect, prov, reservationName) {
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

func (g *GKEOrchestrator) shouldExcludeHeadPool(headNP gkeJobNodePool, schedOpts *k8s.SchedulingOptions, prov, reservationName string) bool {
	if g.getNodeCount(headNP) == 0 ||
		!headPoolMatchesUserMachine(headNP.Config.MachineType, schedOpts.MachineType, schedOpts.NodeAffinityLabels) ||
		provisioningMismatchesPool(prov, reservationName, headNP) {
		return true
	}
	// resolveReservationTolerations only copies extra pool taints when the pool's machine type matches schedOpts.MachineType.
	copiesAllPoolTaints := prov == "reservation" && strings.EqualFold(headNP.Config.MachineType, schedOpts.MachineType)
	return hasBlockingTaint(headNP.Config.Taints, prov, reservationName, copiesAllPoolTaints)
}

func (g *GKEOrchestrator) shouldSkipCPUHeadPoolAvoidance(schedOpts *k8s.SchedulingOptions) bool {
	return schedOpts == nil ||
		!g.client.KueueEnabled() ||
		!schedOpts.PinCPUMachine ||
		len(g.clusterDesc.NodePools) == 0 ||
		strings.TrimSpace(schedOpts.NodeAffinityLabels[k8s.GKENodePoolLabel]) != "" ||
		strings.TrimSpace(schedOpts.NodeAffinityLabels[k8s.ComputeClassLabel]) != ""
}

// applyCPUHeadPoolAvoidance excludes incompatible or deleted Pathways head pools via NotIn so
// Kueue skips pathways-flavor* and falls through to flavor-default on static and NAP clusters.
func (g *GKEOrchestrator) applyCPUHeadPoolAvoidance(schedOpts *k8s.SchedulingOptions, provisioning, reservationName string, dryRun bool) {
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

func (g *GKEOrchestrator) buildNodeSelectorWithProfile(schedOpts gkeSchedulingOptions, job orchestrator.JobDefinition, profile k8s.JobProfile) (string, error) {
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
	if accelLabel != "" && !profile.IsCPUMachine {
		if isTPU {
			nodeSelector[k8s.GKETPUAcceleratorLabel] = accelLabel
		} else {
			nodeSelector[k8s.GKEAcceleratorLabel] = accelLabel
		}
	}
	if err := k8s.AddTopologyLabel(nodeSelector, schedOpts.SchedulingOptions, isGPU, profile.IsCPUMachine); err != nil {
		return "", err
	}
	return k8s.MarshalNodeSelectorYAML(nodeSelector, 16)
}

func (g *GKEOrchestrator) resolveNodeSelectorAccelerator(job orchestrator.JobDefinition, profile k8s.JobProfile) (accelLabel string, isTPU, isGPU bool, err error) {
	if profile.IsCPUMachine {
		return "", false, false, nil
	}
	cap, err := g.fetchMachineCapabilities(job.MachineType, job.ClusterLocation)
	if err != nil {
		return "", false, false, fmt.Errorf("failed to fetch machine capabilities: %w", err)
	}
	if len(cap.Accelerators) > 0 {
		accelLabel = cap.Accelerators[0].Type
	} else if attachedType, _, _, ok := g.attachedPoolAccelerator(job.ComputeType, job.MachineType, pinnedNodePools(job.NodeConstraint)); ok {
		accelLabel = attachedType
	}
	isTPU = hardware.IsTPU(job.MachineType)
	isGPU = !isTPU
	return accelLabel, isTPU, isGPU, nil
}

func (g *GKEOrchestrator) buildTopologyAnnotation(opts k8s.ManifestOptions) string {
	var topologyAnnotation map[string]string
	if opts.IsDynamicSlicing || opts.IsStaticSlicing {
		topologyAnnotation = getTopologyAnnotation(opts.Topology, opts.MachineType, opts.NumSlices, opts.NodesPerSlice)
	} else if opts.Topology != "" {
		topologyAnnotation = map[string]string{
			k8s.GKETPUSliceTopologyLabel: opts.Topology,
		}
	}
	if len(topologyAnnotation) > 0 {
		if b, err := yaml.Marshal(topologyAnnotation); err == nil {
			return k8s.IndentYAML(string(b), 16)
		}
	}
	return ""
}
