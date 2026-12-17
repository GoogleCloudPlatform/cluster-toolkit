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

// Dynamic and static TPU slicing verification, including queue-scoped Kueue
// ClusterQueue / AdmissionCheck / ResourceFlavor evaluation and node-pool fallback.

package gke

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"

	"hpc-toolkit/pkg/hardware"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator/k8s"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const sliceAdmissionCheckController = "accelerator.gke.io/slice"

func (g *GKEOrchestrator) verifyDynamicSlicingActive(computeType, machineType, topology, location, projectID, queueName string) (bool, error) {
	if !hardware.IsTPU(computeType) {
		return false, nil
	}

	if g.dynamicSlicingCache == nil {
		g.dynamicSlicingCache = make(map[string]bool)
	}

	ns := cmp.Or(strings.TrimSpace(g.client.Namespace), corev1.NamespaceDefault)
	queue := strings.TrimSpace(queueName)
	topology = strings.ToLower(strings.TrimSpace(topology))
	cacheKey := computeType + ":" + topology + ":" + ns + ":" + queue
	if val, ok := g.dynamicSlicingCache[cacheKey]; ok {
		return val, nil
	}

	requestedMachineName := machineType
	if requestedMachineName == "" {
		var err error
		requestedMachineName, err = g.resolveMachineName(computeType)
		if err != nil {
			return false, err
		}
	}

	active, err := g.evaluateDynamicSlicing(requestedMachineName, topology, location, projectID, queue, ns)
	if err != nil {
		return active, err
	}
	g.dynamicSlicingCache[cacheKey] = active
	return active, nil
}

func (g *GKEOrchestrator) evaluateDynamicSlicing(requestedMachineName, topology, location, projectID, queue, ns string) (bool, error) {
	ok, err := g.checkDynamicSlicingPreconditions(requestedMachineName)
	if err != nil || !ok {
		return false, err
	}
	active, decided, err := g.checkQueueDynamicSlicing(queue, ns, requestedMachineName)
	if err != nil {
		return false, err
	}
	if decided {
		if active {
			return confirmDynamicSlicingTopology(topology, requestedMachineName, "ClusterQueue AdmissionCheck")
		}
		return false, nil
	}
	return g.checkNodePoolsDynamicSlicing(requestedMachineName, topology, location, projectID)
}

// confirmDynamicSlicingTopology validates the TPU 7x topology while preserving active == true
// on error so callers do not fall back to static topology discovery.
func confirmDynamicSlicingTopology(topology, machineType, source string) (bool, error) {
	if err := validateTPU7xTopology(topology, machineType); err != nil {
		return true, err
	}
	logging.Info("Dynamic-slicing validated via %s for %s with topology %s.", source, machineType, topology)
	return true, nil
}

func (g *GKEOrchestrator) checkDynamicSlicingPreconditions(requestedMachineName string) (bool, error) {
	if !strings.Contains(strings.ToLower(requestedMachineName), "tpu7x") || hardware.AcceleratorsPerVM(requestedMachineName) != 4 {
		return false, nil
	}
	hasTopos, err := g.hasSlicingTopologies()
	if err != nil || !hasTopos {
		return false, err
	}
	return g.hasSliceAdmissionCheck()
}

func (g *GKEOrchestrator) verifyStaticSlicingActive(machineType, topology string) (bool, error) {
	if !hardware.IsTPU(machineType) {
		return false, nil
	}

	// Static sub-slicing (logical partitioning) is unsupported for 3D Torus TPUs (v4 and v5p)
	// and for TPU 7x (tpu7x), which uses dynamic slicing via the GKE Slice Controller.
	if hardware.Is3DTorusTPU(machineType) || strings.Contains(strings.ToLower(machineType), "tpu7x") {
		return false, nil
	}

	if g.staticSlicingCache == nil {
		g.staticSlicingCache = make(map[string]bool)
	}

	cacheKey := fmt.Sprintf("%s-%s", machineType, topology)
	if val, ok := g.staticSlicingCache[cacheKey]; ok {
		return val, nil
	}

	hasTopos, err := g.hasSlicingTopologies()
	if err != nil {
		return false, err
	}
	if !hasTopos {
		g.staticSlicingCache[cacheKey] = false
		return false, nil
	}

	accelLabel := k8s.GenerateGKENodeSelectorLabel(machineType)
	discoveredTopologies, err := g.queryDiscoveredTopologies(accelLabel, machineType)
	if err != nil {
		return false, fmt.Errorf("failed to discover topologies for static sub-slicing check: %w", err)
	}

	for t := range discoveredTopologies {
		fits, err := hardware.CheckTopologyContainment(topology, t)
		if err != nil {
			return false, err
		}
		if fits {
			logging.Info("Static sub-slicing/TAS active: requested topology %s fits inside discovered physical topology %s.", topology, t)
			g.staticSlicingCache[cacheKey] = true
			return true, nil
		}
	}

	g.staticSlicingCache[cacheKey] = false
	return false, nil
}

func (g *GKEOrchestrator) hasSliceControllerAddon() bool {
	return g.clusterDesc.AddonsConfig != nil &&
		g.clusterDesc.AddonsConfig.SliceControllerConfig != nil &&
		g.clusterDesc.AddonsConfig.SliceControllerConfig.Enabled
}

// checkQueueDynamicSlicing evaluates whether queueName's ClusterQueue binds a slice AdmissionCheck;
// decided == false signals callers to fall back to node-pool placement policy inspection.
func (g *GKEOrchestrator) checkQueueDynamicSlicing(queueName, ns, requestedMachineName string) (active, decided bool, err error) {
	if queueName == "" || len(g.sliceAdmissionChecks) == 0 {
		return false, false, nil
	}
	cqName, err := g.client.LookupLocalQueueClusterQueue(queueName, ns)
	if err != nil {
		return false, false, classifyQueueSlicingReadErr(err, fmt.Sprintf("LocalQueue %q in namespace %q", queueName, ns))
	}
	kc, err := g.client.RequireKubeClient()
	if err != nil {
		return false, false, fmt.Errorf("failed to query ClusterQueue %q for dynamic slicing check: %w", cqName, err)
	}
	cqObj, err := g.client.GetKueueResource(kc, "clusterqueues", "", cqName)
	if err != nil {
		return false, false, classifyQueueSlicingReadErr(err, fmt.Sprintf("ClusterQueue %q", cqName))
	}
	if cqObj == nil {
		return false, false, nil
	}
	return g.evaluateClusterQueueDynamicSlicing(kc, cqObj, requestedMachineName)
}

func classifyQueueSlicingReadErr(err error, target string) error {
	if k8s.IsNotFoundOrNoMatchError(err) {
		return nil
	}
	if k8s.IsForbiddenError(err) {
		logging.Warn("Insufficient RBAC permissions to read %s (403 Forbidden); falling back to node pool policy check for dynamic slicing.", target)
		return nil
	}
	return fmt.Errorf("failed to query %s for dynamic slicing check: %w", target, err)
}

func (g *GKEOrchestrator) evaluateClusterQueueDynamicSlicing(kc k8s.KubeClient, cqObj *unstructured.Unstructured, requestedMachineName string) (active, decided bool, err error) {
	entries := clusterQueueACEntries(cqObj)
	tpuFlavors, hasRGs := clusterQueueTPUFlavors(cqObj)
	accelLabel := k8s.GenerateGKENodeSelectorLabel(requestedMachineName)
	sawInactiveMatch := false
	sawUndecided := false

	for _, entry := range entries {
		isActive, ok := g.sliceAdmissionChecks[entry.name]
		if !ok {
			continue
		}
		covers, decided, err := g.sliceACEntryCoversTPU(kc, entry.onFlavors, tpuFlavors, hasRGs, accelLabel)
		if err != nil {
			return false, false, err
		}
		if !decided {
			sawUndecided = true
			continue
		}
		if !covers {
			continue
		}
		if g.hasSliceControllerAddon() || isActive {
			return true, true, nil
		}
		// An inactive AdmissionCheck without sliceControllerConfig may be reconciling transiently;
		// defer to node-pool policy inspection instead of assuming static slicing.
		sawInactiveMatch = true
	}

	if sawInactiveMatch {
		logging.Info("ClusterQueue %q binds a slice AdmissionCheck that is not Active and sliceControllerConfig is not enabled; falling back to node pool policy check.", cqObj.GetName())
		return false, false, nil
	}
	if sawUndecided {
		return false, false, nil
	}
	logging.Info("ClusterQueue %q does not bind a slice AdmissionCheck for %s. Dynamic-slicing not active.", cqObj.GetName(), requestedMachineName)
	return false, true, nil
}

func clusterQueueACEntries(cqObj *unstructured.Unstructured) []clusterQueueACEntry {
	var out []clusterQueueACEntry
	if names, _, _ := unstructured.NestedStringSlice(cqObj.Object, "spec", "admissionChecks"); len(names) > 0 {
		for _, name := range names {
			if trimmed := strings.TrimSpace(name); trimmed != "" {
				out = append(out, clusterQueueACEntry{name: trimmed})
			}
		}
	}
	stratChecks, _, _ := unstructured.NestedSlice(cqObj.Object, "spec", "admissionChecksStrategy", "admissionChecks")
	for _, raw := range stratChecks {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		name, _ := m["name"].(string)
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		onFlavors, _, _ := unstructured.NestedStringSlice(m, "onFlavors")
		out = append(out, clusterQueueACEntry{name: name, onFlavors: onFlavors})
	}
	return out
}

func clusterQueueTPUFlavors(cqObj *unstructured.Unstructured) (map[string]bool, bool) {
	rgs, _, _ := unstructured.NestedSlice(cqObj.Object, "spec", "resourceGroups")
	if len(rgs) == 0 {
		return nil, false
	}
	// Support both Kueue v1beta2 (spec.cohortName) and v1beta1 (spec.cohort).
	cohortName, _, _ := unstructured.NestedString(cqObj.Object, "spec", "cohortName")
	cohort, _, _ := unstructured.NestedString(cqObj.Object, "spec", "cohort")
	hasCohort := cmp.Or(strings.TrimSpace(cohortName), strings.TrimSpace(cohort)) != ""

	tpuFlavors := make(map[string]bool)
	for _, raw := range rgs {
		rg, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		covered, _, _ := unstructured.NestedStringSlice(rg, "coveredResources")
		if !slices.Contains(covered, k8s.ResourceGoogleTPU) {
			continue
		}
		collectEligibleTPUFlavors(rg, hasCohort, tpuFlavors)
	}
	return tpuFlavors, true
}

func collectEligibleTPUFlavors(rg map[string]any, hasCohort bool, out map[string]bool) {
	flavors, _ := rg["flavors"].([]any)
	for _, rawFlavor := range flavors {
		fMap, ok := rawFlavor.(map[string]any)
		if !ok {
			continue
		}
		fname, _ := fMap["name"].(string)
		fname = strings.TrimSpace(fname)
		if fname == "" {
			continue
		}
		if flavorEntryCoversTPU(fname, fMap, hasCohort) {
			out[fname] = true
		}
	}
}

func flavorEntryCoversTPU(fname string, fMap map[string]any, hasCohort bool) bool {
	resources, _ := fMap["resources"].([]any)
	for _, rawRes := range resources {
		rMap, ok := rawRes.(map[string]any)
		if !ok {
			continue
		}
		if rName, _ := rMap["name"].(string); rName != k8s.ResourceGoogleTPU {
			continue
		}
		if isNonZeroQuota(rMap["nominalQuota"]) {
			return true
		}
		// Zero-nominalQuota flavors can borrow TPU quota in a cohort (omitted/nil borrowingLimit is unlimited in Kueue);
		// Pathways CPU head and GPU flavors never represent borrowable TPU capacity.
		if !hasCohort || isPathwaysFlavorName(fname) || isGPUFlavor(fname) {
			return false
		}
		limit, exists := rMap["borrowingLimit"]
		return !exists || limit == nil || isNonZeroQuota(limit)
	}
	return false
}

func (g *GKEOrchestrator) sliceACEntryCoversTPU(kc k8s.KubeClient, onFlavors []string, tpuFlavors map[string]bool, hasRGs bool, accelLabel string) (covers, decided bool, err error) {
	if hasRGs && len(tpuFlavors) == 0 {
		return false, true, nil
	}
	if len(onFlavors) == 0 {
		return true, true, nil
	}
	candidates := onFlavors
	if hasRGs {
		candidates = intersectFlavors(onFlavors, tpuFlavors)
		if len(candidates) == 0 {
			return false, true, nil
		}
		// Every TPU-capable flavor in the ClusterQueue is covered, so listing ResourceFlavors is unnecessary.
		if len(candidates) == len(tpuFlavors) {
			return true, true, nil
		}
	}
	rfLabels, forbidden, err := g.fetchResourceFlavorLabels(kc)
	if err != nil {
		if k8s.IsNotFoundOrNoMatchError(err) {
			return false, false, nil
		}
		return false, false, fmt.Errorf("failed to query Kueue ResourceFlavors for dynamic slicing check: %w", err)
	}
	if forbidden {
		logging.Warn("Insufficient RBAC permissions to read Kueue ResourceFlavors (403 Forbidden); falling back to node pool policy check for dynamic slicing.")
		return false, false, nil
	}
	covers, decided = candidateFlavorsMatchAccelerator(candidates, rfLabels, accelLabel)
	return covers, decided, nil
}

func intersectFlavors(onFlavors []string, allowed map[string]bool) []string {
	var out []string
	seen := make(map[string]bool, len(onFlavors))
	for _, f := range onFlavors {
		if name := strings.TrimSpace(f); name != "" && allowed[name] && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	return out
}

func candidateFlavorsMatchAccelerator(candidates []string, rfLabels map[string]map[string]string, accelLabel string) (matches, decided bool) {
	ambiguous := false
	for _, rawName := range candidates {
		fname := strings.TrimSpace(rawName)
		labels, exists := rfLabels[fname]
		if !exists {
			continue
		}
		if rfAccel := strings.TrimSpace(labels[k8s.GKETPUAcceleratorLabel]); rfAccel != "" {
			if strings.EqualFold(rfAccel, accelLabel) {
				return true, true
			}
			continue
		}
		if isPathwaysFlavorName(fname) || isGPUFlavor(fname) || strings.TrimSpace(labels[k8s.GKEAcceleratorLabel]) != "" {
			continue
		}
		// Unlabeled flavors may be generic/catch-all; mark ambiguous so callers fall back to node-pool checks.
		ambiguous = true
	}
	return false, !ambiguous
}

func (g *GKEOrchestrator) checkNodePoolsDynamicSlicing(requestedMachineName, topology, location, projectID string) (bool, error) {
	region, projID := g.resolvePolicyRegionAndProject(location, projectID)
	seenPolicies := make(map[string]bool)

	for _, np := range g.clusterDesc.NodePools {
		if !strings.EqualFold(np.Config.MachineType, requestedMachineName) || np.PlacementPolicy == nil {
			continue
		}
		mode, err := g.nodePoolDynamicTopologyMode(np, region, projID, seenPolicies)
		if err != nil {
			return false, err
		}
		if strings.EqualFold(mode, "PROVISION_ONLY") {
			return confirmDynamicSlicingTopology(topology, requestedMachineName, fmt.Sprintf("PROVISION_ONLY node pool %s", np.Name))
		}
	}

	logging.Info("Node pool does not have dynamic topology subset requirement. Dynamic-slicing not active.")
	return false, nil
}

func (g *GKEOrchestrator) nodePoolDynamicTopologyMode(np gkeJobNodePool, region, projID string, seenPolicies map[string]bool) (string, error) {
	if np.PlacementPolicy.AcceleratorTopologyMode != "" || np.PlacementPolicy.PolicyName == "" {
		return np.PlacementPolicy.AcceleratorTopologyMode, nil
	}
	// Skip re-checking/re-logging policies already found non-PROVISION_ONLY (or 403/404) on an earlier pool;
	// PROVISION_ONLY returns immediately from the caller loop.
	shortName := parseResourcePolicyURI(np.PlacementPolicy.PolicyName).Name
	if shortName != "" {
		if seenPolicies[shortName] {
			return "", nil
		}
		seenPolicies[shortName] = true
	}
	policy, err := g.describeResourcePolicyCached(np.PlacementPolicy.PolicyName, region, projID)
	if err != nil {
		if errors.Is(err, errResourcePolicyPermissionDenied) {
			logging.Warn("Permission denied querying resource policy %q for node pool %q: %v. Assuming non-dynamic slicing. Pass --queue targeting a dynamic-slicing LocalQueue or grant 'compute.resourcePolicies.get'.", np.PlacementPolicy.PolicyName, np.Name, err)
			return "", nil
		}
		return "", fmt.Errorf("failed to fetch compute resource policy %q for node pool %q: %w", np.PlacementPolicy.PolicyName, np.Name, err)
	}
	if policy == nil {
		return "", nil
	}
	return policy.AcceleratorTopologyMode, nil
}

func (g *GKEOrchestrator) checkDynamicSlicingViaGKE() (bool, string) {
	if g.hasSliceControllerAddon() {
		return true, "addonsConfig.sliceControllerConfig.enabled is true"
	}
	for _, np := range g.clusterDesc.NodePools {
		if np.PlacementPolicy != nil && strings.EqualFold(np.PlacementPolicy.AcceleratorTopologyMode, "PROVISION_ONLY") {
			return true, "found 'PROVISION_ONLY' in node pool placementPolicy"
		}
	}
	return false, ""
}

func validateTPU7xTopology(topology string, machineType string) error {
	trimmed := strings.TrimSpace(topology)
	if trimmed == "" {
		return fmt.Errorf("topology must be specified explicitly via --topology flag for TPU 7x dynamic slicing")
	}
	baseTopology, err := hardware.ValidateTPU7xTwistedTopology(trimmed, machineType)
	if err != nil {
		return err
	}
	if !hardware.TopologyRegex.MatchString(baseTopology) {
		return fmt.Errorf("invalid topology format %s", trimmed)
	}
	return hardware.Validate3DTopology(trimmed, machineType, true)
}

func (g *GKEOrchestrator) queryKueueResourceMatch(spec kueueResourceMatchSpec) (checked, detected bool, err error) {
	kc, err := g.client.RequireKubeClient()
	if err != nil {
		return false, false, fmt.Errorf("failed to query %s: %w", spec.label, err)
	}
	items, err := g.client.ListKueueResource(kc, spec.resource, "", "")
	if err != nil {
		switch {
		case k8s.IsNotFoundOrNoMatchError(err):
			logging.Info("%s CRD not found; slicing not active.", spec.crdName)
			return true, false, nil
		case k8s.IsForbiddenError(err):
			logging.Warn("Insufficient RBAC permissions to query %s (403 Forbidden). Assuming slicing not active.", spec.label)
			return true, false, nil
		default:
			return false, false, fmt.Errorf("failed to query %s: %w", spec.label, err)
		}
	}

	// Visit every item without short-circuiting so match callbacks can collect all matches.
	matched := false
	for _, item := range items {
		if spec.match(item) {
			matched = true
		}
	}
	if matched {
		return true, true, nil
	}
	if spec.noMatchMsg != "" {
		logging.Info("%s", spec.noMatchMsg)
	}
	return true, false, nil
}

func (g *GKEOrchestrator) hasSliceAdmissionCheck() (bool, error) {
	if !g.client.KueueEnabled() {
		return false, nil
	}
	if g.sliceAdmissionCheckChecked {
		return g.sliceAdmissionCheckDetected, nil
	}
	var checks map[string]bool
	checked, detected, err := g.queryKueueResourceMatch(kueueResourceMatchSpec{
		resource:   "admissionchecks",
		label:      "Kueue AdmissionChecks",
		crdName:    "Kueue AdmissionCheck",
		noMatchMsg: "No AdmissionCheck with controller '" + sliceAdmissionCheckController + "' found. Dynamic-slicing not active.",
		match: func(item unstructured.Unstructured) bool {
			controllerName, _, _ := unstructured.NestedString(item.Object, "spec", "controllerName")
			if controllerName != sliceAdmissionCheckController {
				return false
			}
			if name := strings.TrimSpace(item.GetName()); name != "" {
				if checks == nil {
					checks = make(map[string]bool)
				}
				isActive, _, _, _ := k8s.FindCondition(item.Object, "Active")
				checks[name] = checks[name] || isActive
			}
			return true
		},
	})
	if err != nil {
		return false, err
	}
	if checked {
		g.sliceAdmissionCheckChecked = true
		g.sliceAdmissionCheckDetected = detected
		g.sliceAdmissionChecks = checks
	}
	return detected, nil
}

func (g *GKEOrchestrator) hasSlicingTopologies() (bool, error) {
	if !g.client.KueueEnabled() {
		return false, nil
	}
	if g.slicingTopologiesChecked {
		return g.slicingTopologiesDetected, nil
	}
	checked, detected, err := g.queryKueueResourceMatch(kueueResourceMatchSpec{
		resource:   "topologies",
		label:      "Kueue topologies",
		crdName:    "Kueue Topology",
		noMatchMsg: "No Kueue slicing topologies with slice/partition labels found. Dynamic-slicing not active.",
		match: func(item unstructured.Unstructured) bool {
			return topologyHasSlicingLevel(item.Object)
		},
	})
	if err != nil {
		return false, err
	}
	if checked {
		g.slicingTopologiesChecked = true
		g.slicingTopologiesDetected = detected
	}
	return detected, nil
}

func topologyHasSlicingLevel(obj map[string]any) bool {
	levels, _, _ := unstructured.NestedSlice(obj, "spec", "levels")
	for _, raw := range levels {
		level, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		nodeLabel, _, _ := unstructured.NestedString(level, "nodeLabel")
		if (strings.HasPrefix(nodeLabel, tpuSliceLabelPrefix) || strings.HasPrefix(nodeLabel, tpuPartitionLabelPrefix)) && strings.HasSuffix(nodeLabel, "-id") {
			return true
		}
	}
	return false
}
