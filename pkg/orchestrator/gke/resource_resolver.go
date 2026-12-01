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
	"errors"
	"fmt"
	"hpc-toolkit/pkg/config"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/k8s"
	"hpc-toolkit/pkg/shell"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"

	compute "google.golang.org/api/compute/v1"
	"google.golang.org/api/googleapi"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func (g *GKEOrchestrator) FetchMachineCapacity(machineType, zone string) (int, error) {
	cap, err := g.FetchMachineCapabilities(machineType, zone)
	if err != nil {
		return 0, err
	}

	if len(cap.Accelerators) > 0 {
		return cap.Accelerators[0].Count, nil
	}
	if cap.GuestCpus > 0 {
		return g.getEffectiveCPUs(machineType, cap.GuestCpus), nil
	}
	return 0, fmt.Errorf("no accelerators or guestCpus found for machine type %s in zone %s", machineType, zone)
}

// getZonesForMachineType finds all candidate zones hosting the specified machineType in the cluster's node pools.
func (g *GKEOrchestrator) getZonesForMachineType(machineType string) []string {
	if strings.TrimSpace(machineType) == "" {
		return nil
	}
	seen := make(map[string]struct{})
	for _, np := range g.clusterDesc.NodePools {
		if !strings.EqualFold(np.Config.MachineType, machineType) {
			continue
		}
		locs := np.Locations
		if len(locs) == 0 {
			locs = g.clusterZones
		}
		for _, loc := range locs {
			if trimmed := strings.TrimSpace(loc); trimmed != "" {
				seen[trimmed] = struct{}{}
			}
		}
	}

	return slices.Sorted(maps.Keys(seen))
}

func (g *GKEOrchestrator) napCandidateZones() []string {
	var zones []string
	for _, loc := range slices.Concat(g.clusterZones, g.clusterDesc.Autoscaling.AutoprovisioningLocations) {
		if trimmed := strings.TrimSpace(loc); trimmed != "" && !slices.Contains(zones, trimmed) {
			zones = append(zones, trimmed)
		}
	}
	return zones
}

func (g *GKEOrchestrator) resolveCandidateZonesForMachineType(machineType, zone string) ([]string, bool, error) {
	isRegion := strings.Count(zone, "-") < 2
	if !isRegion {
		zones := []string{zone}
		for _, npZone := range g.getZonesForMachineType(machineType) {
			if !slices.Contains(zones, npZone) {
				zones = append(zones, npZone)
			}
		}
		return zones, false, nil
	}
	if npZones := g.getZonesForMachineType(machineType); len(npZones) > 0 {
		return npZones, true, nil
	}
	if !g.napEnabled && !g.clusterDesc.Autoscaling.EnableNodeAutoprovisioning {
		return nil, true, fmt.Errorf("failed to fetch machine capabilities for %s: no node pool matching machine type found and GKE Node Auto-Provisioning is disabled", machineType)
	}
	if candidates := g.napCandidateZones(); len(candidates) > 0 {
		return candidates, true, nil
	}
	return nil, true, fmt.Errorf("failed to fetch machine capabilities for %s: regional cluster %q reported no candidate zones", machineType, zone)
}

func (g *GKEOrchestrator) FetchMachineCapabilities(machineType, zone string) (MachineTypeCap, error) {
	cap, discoveredZone, err := g.fetchMachineCapabilitiesQuiet(machineType, zone)
	if err != nil {
		return MachineTypeCap{}, err
	}
	if discoveredZone != "" {
		logging.Info("Discovered machine capabilities for %s in zone %s", machineType, discoveredZone)
	}
	return cap, nil
}

func (g *GKEOrchestrator) buildMachineTypeCap(mt *compute.MachineType, machineType string) MachineTypeCap {
	cap := MachineTypeCap{
		GuestCpus: int(mt.GuestCpus),
		MemoryMb:  int(mt.MemoryMb),
	}
	count, accelType, isTPU := config.ResolveAcceleratorInfo(mt, machineType)
	if count > 0 {
		if isTPU {
			mapped := g.GenerateGKENodeSelectorLabel(machineType)
			if accelType == "" || (mapped != "" && !strings.EqualFold(mapped, machineType)) {
				accelType = mapped
			}
		}
		cap.Accelerators = append(cap.Accelerators, MachineAcceleratorCap{Count: count, Type: accelType})
	}
	return cap
}

func (g *GKEOrchestrator) fetchMachineCapabilitiesQuiet(machineType, zone string) (MachineTypeCap, string, error) {
	cacheKey := machineType + ":" + zone
	g.machineCapMu.RLock()
	if g.machineCapCache != nil {
		if cap, ok := g.machineCapCache[cacheKey]; ok {
			g.machineCapMu.RUnlock()
			return cap, "", nil
		}
	}
	g.machineCapMu.RUnlock()

	zonesToTry, isRegion, err := g.resolveCandidateZonesForMachineType(machineType, zone)
	if err != nil {
		return MachineTypeCap{}, "", err
	}

	if g.machineTypeClient == nil {
		return MachineTypeCap{}, "", fmt.Errorf("failed to fetch machine capabilities for %s: machine type client is not initialized", machineType)
	}

	var lastErr error
	for _, z := range zonesToTry {
		mt, err := g.machineTypeClient.GetMachineType(g.projectID, z, machineType)
		if err != nil {
			lastErr = selectCandidateZoneErr(lastErr, err)
			continue
		}
		if mt == nil {
			lastErr = selectCandidateZoneErr(lastErr, fmt.Errorf("empty machine type response in zone %s", z))
			continue
		}

		cap := g.buildMachineTypeCap(mt, machineType)
		g.machineCapMu.Lock()
		if g.machineCapCache == nil {
			g.machineCapCache = make(map[string]MachineTypeCap)
		}
		g.machineCapCache[cacheKey] = cap
		// Also cache for the specific zone that succeeded
		g.machineCapCache[machineType+":"+z] = cap
		g.machineCapMu.Unlock()
		return cap, z, nil
	}

	if isRegion || len(zonesToTry) > 1 {
		return MachineTypeCap{}, "", fmt.Errorf("failed to fetch machine capabilities for %s across candidate zones %v: %w", machineType, zonesToTry, lastErr)
	}
	return MachineTypeCap{}, "", fmt.Errorf("failed to fetch machine capabilities for %s in zone %s: %w", machineType, zone, lastErr)
}

func isMachineTypeNotFoundErr(err error) bool {
	if err == nil {
		return false
	}
	var gerr *googleapi.Error
	if errors.As(err, &gerr) {
		return gerr.Code == http.StatusNotFound
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "not found") || strings.Contains(lower, "404")
}

// selectCandidateZoneErr keeps the first non-404 error so a trailing 404 in another
// candidate zone does not mask an auth, quota, or transport failure.
func selectCandidateZoneErr(prev, next error) error {
	if prev != nil && !isMachineTypeNotFoundErr(prev) {
		return prev
	}
	return next
}

const sliceAdmissionCheckController = "accelerator.gke.io/slice"

func dynamicSlicingCacheKey(computeType, topology, namespace, queueName string) string {
	return computeType + ":" + topology + ":" + namespace + ":" + queueName
}

func (g *GKEOrchestrator) verifyDynamicSlicingActive(computeType, machineType, topology, location, projectID, queueName string) (bool, error) {
	if g.mode == orchestrator.TypeK8s || !config.IsTPU(computeType) {
		return false, nil
	}

	if g.dynamicSlicingCache == nil {
		g.dynamicSlicingCache = make(map[string]bool)
	}

	ns := cmp.Or(strings.TrimSpace(g.namespace), "default")
	queue := strings.TrimSpace(queueName)
	cacheKey := dynamicSlicingCacheKey(computeType, topology, ns, queue)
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
			if err := validateTPU7xTopology(topology, requestedMachineName); err != nil {
				return true, err
			}
			logging.Info("Dynamic-slicing validated via ClusterQueue AdmissionCheck for %s with topology %s.", requestedMachineName, topology)
		}
		return active, nil
	}
	return g.checkNodePoolsDynamicSlicing(requestedMachineName, topology, location, projectID)
}

func (g *GKEOrchestrator) checkDynamicSlicingPreconditions(requestedMachineName string) (bool, error) {
	if !strings.Contains(strings.ToLower(requestedMachineName), "tpu7x") {
		return false, nil
	}
	hasTopos, err := g.hasSlicingTopologies()
	if err != nil || !hasTopos {
		return false, err
	}
	return g.hasSliceAdmissionCheck()
}

func (g *GKEOrchestrator) verifyStaticSlicingActive(machineType, topology string) (bool, error) {
	if g.mode == orchestrator.TypeK8s {
		return false, nil
	}
	if !config.IsTPU(machineType) {
		return false, nil
	}

	// Static sub-slicing (logical partitioning) is strictly unsupported for 3D Torus TPUs (v4 and v5p)
	if config.Is3DTorusTPU(machineType) {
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

	accelLabel := g.GenerateGKENodeSelectorLabel(machineType)
	discoveredTopologies, err := g.queryDiscoveredTopologies(accelLabel, machineType)
	if err != nil {
		return false, fmt.Errorf("failed to discover topologies for static sub-slicing check: %w", err)
	}

	for t := range discoveredTopologies {
		fits, err := config.CheckTopologyContainment(topology, t, machineType)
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

func (g *GKEOrchestrator) checkQueueDynamicSlicing(queueName, ns, requestedMachineName string) (active, decided bool, err error) {
	if queueName == "" || len(g.sliceAdmissionChecks) == 0 {
		return false, false, nil
	}
	cqName, err := g.lookupLocalQueueClusterQueue(queueName, ns)
	if err != nil {
		return false, false, classifyQueueSlicingReadErr(err, fmt.Sprintf("LocalQueue %q in namespace %q", queueName, ns))
	}
	kc, err := g.requireKubeClient()
	if err != nil {
		return false, false, fmt.Errorf("failed to query ClusterQueue %q for dynamic slicing check: %w", cqName, err)
	}
	cqObj, err := g.getKueueResource(kc, "clusterqueues", "", cqName)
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

func (g *GKEOrchestrator) evaluateClusterQueueDynamicSlicing(kc KubeClient, cqObj *unstructured.Unstructured, requestedMachineName string) (active, decided bool, err error) {
	entries := clusterQueueACEntries(cqObj)
	tpuFlavors, hasRGs := clusterQueueTPUFlavors(cqObj)
	accelLabel := g.GenerateGKENodeSelectorLabel(requestedMachineName)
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
		sawInactiveMatch = true
	}

	if sawInactiveMatch || sawUndecided {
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
		if !slices.Contains(covered, "google.com/tpu") {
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
		if rName, _ := rMap["name"].(string); rName != "google.com/tpu" {
			continue
		}
		if isNonZeroQuota(rMap["nominalQuota"]) {
			return true
		}
		if !hasCohort || isPathwaysFlavorName(fname) {
			return false
		}
		limit, exists := rMap["borrowingLimit"]
		return !exists || limit == nil || isNonZeroQuota(limit)
	}
	return false
}

func (g *GKEOrchestrator) sliceACEntryCoversTPU(kc KubeClient, onFlavors []string, tpuFlavors map[string]bool, hasRGs bool, accelLabel string) (covers, decided bool, err error) {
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
			if err := validateTPU7xTopology(topology, requestedMachineName); err != nil {
				return true, err
			}
			logging.Info("Dynamic-slicing PROVISION_ONLY mode validated for TPU7x node pool %s with topology %s.", np.Name, topology)
			return true, nil
		}
	}

	logging.Info("Node pool does not have dynamic topology subset requirement. Dynamic-slicing not active.")
	return false, nil
}

func (g *GKEOrchestrator) nodePoolDynamicTopologyMode(np gkeJobNodePool, region, projID string, seenPolicies map[string]bool) (string, error) {
	if np.PlacementPolicy.AcceleratorTopologyMode != "" || np.PlacementPolicy.PolicyName == "" {
		return np.PlacementPolicy.AcceleratorTopologyMode, nil
	}
	shortName := parseResourcePolicyURI(np.PlacementPolicy.PolicyName).Name
	if shortName != "" {
		if seenPolicies[shortName] {
			return "", nil
		}
		seenPolicies[shortName] = true
	}
	policy, err := g.describeResourcePolicyCached(np.PlacementPolicy.PolicyName, region, projID)
	if err != nil {
		if errors.Is(err, ErrResourcePolicyPermissionDenied) {
			logging.Warn("Permission denied querying resource policy %q for node pool %q: %v. Assuming non-dynamic slicing.", np.PlacementPolicy.PolicyName, np.Name, err)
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
	if topology == "" {
		return fmt.Errorf("topology must be specified explicitly via --topology flag for TPU 7x dynamic slicing")
	}
	if !config.TopologyRegex.MatchString(topology) {
		return fmt.Errorf("invalid topology format %s", topology)
	}
	return config.Validate3DTopology(topology, machineType, true)
}

func (g *GKEOrchestrator) hasMatchingKueueResource(resource, label, crdName, noMatchMsg string, checked, detected *bool, match func(unstructured.Unstructured) bool) (bool, error) {
	if !g.kueueEnabled() {
		return false, nil
	}
	if *checked {
		return *detected, nil
	}

	kc, err := g.requireKubeClient()
	if err != nil {
		return false, fmt.Errorf("failed to query %s: %w", label, err)
	}
	items, err := g.listKueueResource(kc, resource, "", "")
	if err != nil {
		switch {
		case k8s.IsNotFoundOrNoMatchError(err):
			logging.Info("%s CRD not found; slicing not active.", crdName)
			*checked = true
			return false, nil
		case k8s.IsForbiddenError(err):
			logging.Warn("Insufficient RBAC permissions to query %s (403 Forbidden). Assuming slicing not active.", label)
			*checked = true
			return false, nil
		default:
			return false, fmt.Errorf("failed to query %s: %w", label, err)
		}
	}

	*checked = true
	// Visit every item without short-circuiting so match callbacks can collect all matches.
	matched := false
	for _, item := range items {
		if match(item) {
			matched = true
		}
	}
	if matched {
		*detected = true
		return true, nil
	}
	if noMatchMsg != "" {
		logging.Info("%s", noMatchMsg)
	}
	return false, nil
}

func (g *GKEOrchestrator) hasSliceAdmissionCheck() (bool, error) {
	wasChecked := g.sliceAdmissionCheckChecked
	var checks map[string]bool
	ok, err := g.hasMatchingKueueResource(
		"admissionchecks",
		"Kueue AdmissionChecks",
		"Kueue AdmissionCheck",
		"No AdmissionCheck with controller 'accelerator.gke.io/slice' found. Dynamic-slicing not active.",
		&g.sliceAdmissionCheckChecked,
		&g.sliceAdmissionCheckDetected,
		func(item unstructured.Unstructured) bool {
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
	)
	if err == nil && !wasChecked && g.sliceAdmissionCheckChecked {
		g.sliceAdmissionChecks = checks
	}
	return ok, err
}

func (g *GKEOrchestrator) hasSlicingTopologies() (bool, error) {
	return g.hasMatchingKueueResource(
		"topologies",
		"Kueue topologies",
		"Kueue Topology",
		"No Kueue slicing topologies with slice/partition labels found. Dynamic-slicing not active.",
		&g.slicingTopologiesChecked,
		&g.slicingTopologiesDetected,
		func(item unstructured.Unstructured) bool {
			return topologyHasSlicingLevel(item.Object)
		},
	)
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

func (g *GKEOrchestrator) calculateResourceLimits(opts ManifestOptions, profile JobProfile) (cpu, mem, gpu, tpu string, err error) {
	if profile.IsCPUMachine {
		if g.mode == orchestrator.TypeK8s {
			return calculateK8sCPUResourceLimit(profile, opts.GCSFuseEnabled), "", "", "", nil
		}
		machineType := opts.MachineType
		if machineType == "" {
			machineType = opts.ComputeType
		}
		vCPUs := g.getEffectiveCPUs(machineType, profile.CapacityCount)
		logging.Info("Using cached capacity for CPU machine %s during limits calculation: %d", opts.ComputeType, vCPUs)
		cpuMilli := calculateFullNodeCPURequestMilli(vCPUs, opts.GCSFuseEnabled)
		return fmt.Sprintf("%dm", cpuMilli), "", "", "", nil
	}

	var cpuLim, memLim, gpuLim, tpuLim string
	if g.mode == orchestrator.TypeK8s {
		cpuLim, memLim, gpuLim, tpuLim, err = g.calculateK8sMachineResourceLimits(opts, profile)
	} else {
		mapped := g.GenerateGKENodeSelectorLabel(opts.ComputeType)
		cpuLim, memLim, gpuLim, tpuLim, err = g.calculateGCPMachineResourceLimits(opts, mapped)
	}
	if err != nil {
		return "", "", "", "", fmt.Errorf("cluster resolution failed for %s: %w", opts.ComputeType, err)
	}
	if opts.ParallelContainers > 1 && tpuLim != "" {
		tpuInt, err := strconv.Atoi(tpuLim)
		if err != nil {
			return "", "", "", "", fmt.Errorf("failed to parse tpu limit %q: %w", tpuLim, err)
		}
		if tpuInt < opts.ParallelContainers || tpuInt%opts.ParallelContainers != 0 {
			return "", "", "", "", fmt.Errorf("TPU chip count %d cannot be evenly split across %d parallel containers", tpuInt, opts.ParallelContainers)
		}
		tpuLim = strconv.Itoa(tpuInt / opts.ParallelContainers)
	}
	return cpuLim, memLim, gpuLim, tpuLim, nil
}

func (g *GKEOrchestrator) calculateGCPMachineResourceLimits(opts ManifestOptions, mapped string) (cpu, mem, gpu, tpu string, err error) {
	machineName := opts.MachineType

	count, err := g.FetchMachineCapacity(machineName, opts.ClusterLocation)
	if err != nil {
		return "", "", "", "", fmt.Errorf("failed to resolve machine type %s: %w", machineName, err)
	}

	if count > 0 {
		logging.Info("Dynamically determined capacity for %s: %d", machineName, count)

		if strings.Contains(strings.ToLower(mapped), "nvidia") {
			return "", "", fmt.Sprintf("%d", count), "", nil
		}
		if strings.Contains(strings.ToLower(mapped), "tpu") {
			return "", "", "", fmt.Sprintf("%d", count), nil
		}
		return "", "", "", "", fmt.Errorf("machine type %s resolved to %d capacity but could not be classified as GPU or TPU (mapped label: %s)", machineName, count, mapped)
	}
	return "", "", "", "", fmt.Errorf("failed to determine capacity for machine type %s", machineName)
}

func (g *GKEOrchestrator) resolveMachineName(acceleratorType string) (string, error) {
	// Check if shorthand (key) existis in the static mao
	if fullType, exists := config.AcceleratorShorthandMap[strings.ToLower(acceleratorType)]; exists {
		return fullType, nil
	}
	// Check if the passed value is a full machine type (value) in the static map
	for _, v := range config.AcceleratorShorthandMap {
		if strings.EqualFold(v, acceleratorType) {
			return v, nil
		}
	}

	// Check cluster state [Dynamic accelerator to machine type mapping from the cluster]
	if g.acceleratorToMachineType != nil {
		if machineType, exists := g.acceleratorToMachineType[strings.ToLower(acceleratorType)]; exists {
			return machineType, nil
		}
	}

	// Check if the input is a full machine type and present in the cluster (required for CPUs).
	clusterMachineTypes := g.queryAllMachineTypes()
	if idx := slices.IndexFunc(clusterMachineTypes, func(cmt string) bool { return strings.EqualFold(acceleratorType, cmt) }); idx >= 0 {
		return clusterMachineTypes[idx], nil
	}

	// 3. Fail fast
	return "", fmt.Errorf("machine type %q could not be resolved from static maps or cluster state", acceleratorType)
}

func isNAPUnsupportedMachineType(lower string, hasComputeClass bool) bool {
	if lower == "f1-micro" || lower == "g1-small" {
		return true
	}
	return !hasComputeClass && isCustomMachineType(lower)
}

func napUnsupportedMachineTypeError(computeType string) error {
	return fmt.Errorf("machine type %q is not present in any eligible static node pool and cannot be auto-provisioned directly by GKE Node Auto-Provisioning; specify a predefined non-legacy GCE machine type with --compute-type (for example, n2-standard-32) or create a static node pool for %s", computeType, computeType)
}

// resolveJobMachineType maps --compute-type to a machine type, preferring the host shape used by the cluster's node pools for TPU shorthands.
func (g *GKEOrchestrator) resolveJobMachineType(computeType, napProvisioning, napReservation string, hasComputeClass bool) (string, error) {
	if mapped, isShorthand := config.AcceleratorShorthandMap[strings.ToLower(computeType)]; isShorthand {
		if config.IsTPU(mapped) {
			return g.resolveShorthandFromCluster(computeType, mapped)
		}
		return mapped, nil
	}

	machineName, err := g.resolveMachineName(computeType)
	if err != nil {
		return g.resolveUnmatchedComputeType(computeType, hasComputeClass)
	}
	if g.napEnabled && !config.IsKnownAccelerator(computeType) &&
		isNAPUnsupportedMachineType(strings.ToLower(strings.TrimSpace(machineName)), hasComputeClass) &&
		!g.hasStaticNodePoolForMachineType(machineName, napProvisioning, napReservation) {
		return "", napUnsupportedMachineTypeError(computeType)
	}
	return machineName, nil
}

// GenerateGKENodeSelectorLabel maps a GCE machine type or shorthand to its GKE accelerator node-selector label,
// returning acceleratorType unchanged when no mapping applies.
func (g *GKEOrchestrator) GenerateGKENodeSelectorLabel(acceleratorType string) string {
	resolvedLower := strings.ToLower(acceleratorType)

	parts := strings.Split(resolvedLower, "-")

	// Try matching first two parts (e.g., "g2-standard").
	if len(parts) >= 2 {
		family := parts[0] + "-" + parts[1]
		if label, ok := config.GetMachineMappings().MachineFamilyToLabelMap[family]; ok {
			return label
		}
	}

	// Try matching first part (e.g., "v6e").
	if len(parts) >= 1 {
		if label, ok := config.GetMachineMappings().MachineFamilyToLabelMap[parts[0]]; ok {
			return label
		}
	}

	return acceleratorType
}

var gceCPUMachinePrefixes = []string{
	"e2-", "f1-", "g1-",
	"n1-", "n2-", "n2d-", "n4-", "n4a-", "n4d-",
	"c2-", "c2d-", "c3-", "c3d-", "c4-", "c4a-", "c4d-",
	"t2a-", "t2d-",
	"m1-", "m2-", "m3-", "m4-",
	"h3-", "h4d-", "x4-", "z3-",
}

func hasGCECPUPrefix(lower string) bool {
	return slices.ContainsFunc(gceCPUMachinePrefixes, func(prefix string) bool {
		return strings.HasPrefix(lower, prefix)
	})
}

func isKnownGCECPUMachineSeries(lower string) bool {
	return strings.HasPrefix(lower, "custom-") || hasGCECPUPrefix(lower)
}

func (g *GKEOrchestrator) resolveUnmatchedComputeType(computeType string, hasComputeClass bool) (string, error) {
	resolved, shortErr := g.resolveShorthandFromCluster(computeType, "")
	if shortErr == nil {
		return resolved, nil
	}
	lower := strings.ToLower(strings.TrimSpace(computeType))
	napPassthrough := g.napEnabled && !config.IsKnownAccelerator(computeType) && strings.Contains(computeType, "-")
	if !isKnownGCECPUMachineSeries(lower) {
		lazyResolved, ok, capErr := g.resolveMachineTypeViaLazyCapacity(computeType)
		if capErr != nil {
			return "", fmt.Errorf("%w (failed to inspect cluster node pool machine capabilities: %w)", shortErr, capErr)
		}
		if ok {
			return lazyResolved, nil
		}
	}
	if napPassthrough {
		if isNAPUnsupportedMachineType(lower, hasComputeClass) {
			return "", napUnsupportedMachineTypeError(computeType)
		}
		return lower, nil
	}
	return resolved, shortErr
}

func (g *GKEOrchestrator) resolveMachineTypeViaLazyCapacity(computeType string) (string, bool, error) {
	if g.capacityResolved || g.capacityLocation == "" || len(g.clusterDesc.NodePools) == 0 {
		return "", false, nil
	}
	if err := g.ensureClusterCapacity(); err != nil {
		return "", false, err
	}
	mt, ok := g.acceleratorToMachineType[strings.ToLower(computeType)]
	return mt, ok && mt != "", nil
}

func (g *GKEOrchestrator) resolveTPURequirements(job *orchestrator.JobDefinition) (isDynamicSlicing bool, isStaticSlicing bool, err error) {
	isTPU7x := strings.Contains(strings.ToLower(job.MachineType), "tpu7x")
	if isTPU7x && job.Topology == "" {
		return false, false, fmt.Errorf("topology must be specified explicitly via --topology flag for TPU 7x machine type %s", job.MachineType)
	}

	// Validate topology shape before resolving/discovering
	if job.Topology != "" {
		if err := config.ValidateHardwareRequest(job.MachineType, job.Topology); err != nil {
			return false, false, err
		}
	}

	var topology string
	topology, isDynamicSlicing, err = g.resolveTopology(job)
	if err != nil {
		return false, false, err
	}
	job.Topology = topology

	if !isDynamicSlicing && job.Topology != "" {
		isStaticSlicing, err = g.verifyStaticSlicingActive(job.MachineType, job.Topology)
		if err != nil {
			return false, false, err
		}
	}

	if err = g.dynamicallyCalculateNodesPerSlice(job); err != nil {
		return false, false, err
	}

	if err = g.resolveTPUPlacementPolicy(job, isTPU7x, isDynamicSlicing); err != nil {
		return false, false, err
	}

	return isDynamicSlicing, isStaticSlicing, nil
}

func (g *GKEOrchestrator) resolveTPUPlacementPolicy(job *orchestrator.JobDefinition, isTPU7x, isDynamicSlicing bool) error {
	if job.PlacementPolicy != "" {
		return g.resolveWorkloadPlacementPolicy(job, isTPU7x, isDynamicSlicing)
	}
	if isTPU7x && !isDynamicSlicing && job.NodesPerSlice > 1 {
		policy, err := g.resolveWorkloadPolicy(job.MachineType, job.Topology, job.ClusterLocation, job.ProjectID, job.DryRunManifest != "")
		if err != nil {
			return err
		}
		job.PlacementPolicy = policy
	}
	return nil
}

// parseResourcePolicyURI parses a GCE resource policy URI, URL, or plain name into its components.
// E.g.:
// - "my-policy" -> Name: "my-policy"
// - "projects/my-proj/regions/us-central1/resourcePolicies/my-policy" -> Project: "my-proj", Region: "us-central1", Name: "my-policy"
// - "https://www.googleapis.com/compute/v1/projects/my-proj/regions/us-central1/resourcePolicies/my-policy" -> Project: "my-proj", Region: "us-central1", Name: "my-policy"
func parseResourcePolicyURI(policyStr string) parsedResourcePolicy {
	policyStr = strings.TrimRight(strings.TrimSpace(policyStr), "/")
	if !strings.Contains(policyStr, "/") {
		if policyStr == "." || policyStr == ".." {
			return parsedResourcePolicy{}
		}
		return parsedResourcePolicy{Name: policyStr}
	}

	name := extractURIPart(policyStr, "resourcepolicies")
	if name == "." || name == ".." {
		name = ""
	}
	return parsedResourcePolicy{
		Project: extractURIPart(policyStr, "projects"),
		Region:  extractURIPart(policyStr, "regions"),
		Name:    name,
	}
}

// resolveWorkloadPlacementPolicy sanitizes user-specified placement policy URIs into bare resource names
// and validates their existence, project/region locality, topology, and static mode for TPU 7x workloads.
func (g *GKEOrchestrator) resolveWorkloadPlacementPolicy(job *orchestrator.JobDefinition, isTPU7x, isDynamicSlicing bool) error {
	if job.PlacementPolicy == "" {
		return nil
	}

	parsed := parseResourcePolicyURI(job.PlacementPolicy)
	if parsed.Name == "" {
		return fmt.Errorf("invalid placement policy %q: unable to determine policy name", job.PlacementPolicy)
	}
	job.PlacementPolicy = parsed.Name

	if err := validateResourcePolicyLocality(parsed, job.ProjectID, job.ClusterLocation); err != nil {
		return err
	}

	// GCE workload policies are queried and validated only where the hardware requires one:
	// static multi-host TPU 7x and GPU families listed in gpuWorkloadPolicyTopologies.
	// Other GPUs/CPUs may use either a compact placement or a workload policy, so only locality is checked.
	expectedTopology := ""
	if isTPU7x && !isDynamicSlicing && job.NodesPerSlice > 1 {
		expectedTopology = job.Topology
	} else if !isTPU7x {
		expectedTopology = gpuWorkloadPolicyTopology(job.MachineType)
	}
	if expectedTopology != "" && job.DryRunManifest == "" {
		clusterRegion := shell.ExtractRegion(job.ClusterLocation)
		return g.validateWorkloadPlacementPolicy(parsed.Name, clusterRegion, job.ProjectID, expectedTopology)
	}

	return nil
}

// resolveGPUPlacementPolicy validates a user-specified placement policy for GPU/CPU jobs and,
// for GPU families that cannot schedule without a GCE workload policy (e.g. A4X), discovers one
// when none was given: from the matching node pool on static clusters, or from GCE (creating the
// canonical policy if missing) under NAP. A policy is never created for a static cluster because
// nodes only carry the policy their node pool was built with.
func (g *GKEOrchestrator) resolveGPUPlacementPolicy(job *orchestrator.JobDefinition) error {
	if job.PlacementPolicy != "" {
		return g.resolveWorkloadPlacementPolicy(job, false, false)
	}
	topology := gpuWorkloadPolicyTopology(job.MachineType)
	if topology == "" {
		return nil
	}
	if job.GKENAPProvisioning != "" {
		policy, err := g.resolveWorkloadPolicy(job.MachineType, topology, job.ClusterLocation, job.ProjectID, job.DryRunManifest != "")
		if err != nil {
			return err
		}
		job.PlacementPolicy = policy
		return nil
	}
	policy, err := g.findPolicyInClusterNodePools(job.MachineType, topology, job.ClusterLocation, job.ProjectID, job.DryRunManifest != "")
	if err != nil {
		return err
	}
	if policy != "" {
		job.PlacementPolicy = policy
		return nil
	}
	logging.Warn("No node pool for %s carries a placement policy. %s requires a HIGH_THROUGHPUT workload policy with topology %s attached to its node pool; pods may fail to schedule or run with degraded performance. Create a node pool with the workload policy attached (it will then be discovered automatically), or use --gke-nap-provisioning.", job.MachineType, job.MachineType, topology)
	return nil
}

func validateResourcePolicyLocality(parsed parsedResourcePolicy, projectID, clusterLocation string) error {
	if parsed.Project != "" && projectID != "" && !strings.EqualFold(parsed.Project, projectID) {
		return fmt.Errorf("placement policy %q belongs to project %q, but cluster is in project %q", parsed.Name, parsed.Project, projectID)
	}
	clusterRegion := shell.ExtractRegion(clusterLocation)
	if parsed.Region != "" && clusterRegion != "" && !strings.EqualFold(parsed.Region, clusterRegion) {
		return fmt.Errorf("placement policy %q belongs to region %q, but cluster is in region %q", parsed.Name, parsed.Region, clusterRegion)
	}
	return nil
}

func (g *GKEOrchestrator) validateWorkloadPlacementPolicy(name, region, projectID, expectedTopology string) error {
	policy, err := g.describeResourcePolicyCached(name, region, projectID)
	if err != nil {
		if errors.Is(err, ErrResourcePolicyPermissionDenied) {
			logging.Warn("Permission denied querying placement policy %q: %v. Proceeding without policy validation.", name, err)
			return nil
		}
		return fmt.Errorf("failed to describe placement policy %q: %w", name, err)
	}
	if policy == nil {
		return fmt.Errorf("placement policy %q does not exist in region %s (project %s)", name, region, projectID)
	}
	if policy.Type != "" && !strings.EqualFold(policy.Type, "HIGH_THROUGHPUT") {
		return fmt.Errorf("placement policy %q has type %q; expected %q", name, policy.Type, "HIGH_THROUGHPUT")
	}
	if !isStaticWorkloadPolicyMode(policy.AcceleratorTopologyMode) {
		return fmt.Errorf("placement policy %q has mode %q, which is incompatible with static multi-host workloads (expected AUTO_CONNECT or default static placement)", name, policy.AcceleratorTopologyMode)
	}
	if expectedTopology != "" && policy.AcceleratorTopology != "" && !strings.EqualFold(policy.AcceleratorTopology, expectedTopology) {
		return fmt.Errorf("placement policy %q has topology %q; expected %q", name, policy.AcceleratorTopology, expectedTopology)
	}
	return nil
}

func (g *GKEOrchestrator) resolveK8sHardwareWithCPUValidation(job *orchestrator.JobDefinition) (JobProfile, bool, bool, error) {
	profile, isDynamicSlicing, isStaticSlicing, err := g.resolveK8sHardwareRequirements(job)
	if err != nil {
		return JobProfile{}, false, false, err
	}
	if err := validateK8sCPUJobResources(cmp.Or(job.MachineType, job.ComputeType), job.CPURequest, job.MemoryRequest, profile); err != nil {
		return JobProfile{}, false, false, err
	}
	return profile, isDynamicSlicing, isStaticSlicing, nil
}

func (g *GKEOrchestrator) resolveHardwareRequirements(job *orchestrator.JobDefinition) (profile JobProfile, isDynamicSlicing bool, isStaticSlicing bool, err error) {
	if g.mode == orchestrator.TypeK8s {
		return g.resolveK8sHardwareWithCPUValidation(job)
	}
	if job.ComputeType == "" {
		return JobProfile{}, false, false, nil
	}

	hasComputeClass := strings.TrimSpace(job.NodeConstraint[computeClassLabel]) != ""
	machineName, err := g.resolveJobMachineType(job.ComputeType, job.GKENAPProvisioning, job.GKENAPReservation, hasComputeClass)
	if err != nil {
		return JobProfile{}, false, false, err
	}
	job.MachineType = machineName
	if config.IsTPU(machineName) {
		isDynamicSlicing, isStaticSlicing, err = g.resolveGKETPUHardware(job)
		if err != nil {
			return JobProfile{}, false, false, err
		}
	} else {
		if err := g.resolveGPUPlacementPolicy(job); err != nil {
			return JobProfile{}, isDynamicSlicing, isStaticSlicing, err
		}
	}
	profile, err = g.determineIfCPUMachine(job.ComputeType, job.MachineType, job.ClusterLocation)
	if err != nil {
		return JobProfile{}, isDynamicSlicing, isStaticSlicing, err
	}
	profile.IsTPU = !profile.IsCPUMachine && config.IsTPU(machineName)
	if err := validateCPUJobResources(job.MachineType, job.CPURequest, job.MemoryRequest, profile); err != nil {
		return JobProfile{}, isDynamicSlicing, isStaticSlicing, err
	}
	if !profile.IsCPUMachine {
		if err := g.checkStaticAttachedGPUMachineError(job.ComputeType, job.MachineType); err != nil {
			return JobProfile{}, isDynamicSlicing, isStaticSlicing, err
		}
	}

	if err := g.validateConsumptionForStaticCluster(job); err != nil {
		return JobProfile{}, isDynamicSlicing, isStaticSlicing, err
	}

	return profile, isDynamicSlicing, isStaticSlicing, nil
}

// isSharedCoreMachineType returns true for GCE shared-core shapes (e.g., e2-micro, f1-micro)
// that expose 1 allocatable vCPU in GKE even when guestCpus is 2.
func isSharedCoreMachineType(machineType string) bool {
	trimmed := strings.TrimSpace(machineType)
	return trimmed != "" && strings.Count(trimmed, "-") <= 1
}

var singleThreadPerCorePrefixes = []string{"t2a-", "t2d-", "c4a-", "n4a-", "h3-", "h4d-"}

func isSingleThreadPerCoreFamily(machineType string) bool {
	lower := strings.ToLower(strings.TrimSpace(machineType))
	return slices.ContainsFunc(singleThreadPerCorePrefixes, func(prefix string) bool {
		return strings.HasPrefix(lower, prefix)
	})
}

func (g *GKEOrchestrator) getThreadsPerCore(machineType string) string {
	if tpc, ok := g.machineTypeToThreadsPerCore[machineType]; ok {
		return tpc
	}
	for _, np := range g.clusterDesc.NodePools {
		if isSystemPool(np) {
			continue
		}
		if strings.EqualFold(np.Config.MachineType, machineType) && np.Config.AdvancedMachineFeatures != nil {
			return np.Config.AdvancedMachineFeatures.ThreadsPerCore
		}
	}
	return ""
}

func (g *GKEOrchestrator) isCachedHalvedCPUs(machineType string, guestCpus int) bool {
	g.machineCapMu.RLock()
	defer g.machineCapMu.RUnlock()
	for k, cap := range g.machineCapCache {
		if strings.HasPrefix(k, machineType+":") && cap.GuestCpus > 0 && guestCpus == cap.GuestCpus/2 && cap.GuestCpus != guestCpus {
			return true
		}
	}
	return false
}

func (g *GKEOrchestrator) getEffectiveCPUs(machineType string, guestCpus int) int {
	return g.getEffectiveCPUsForThreadsPerCore(machineType, guestCpus, g.getThreadsPerCore(machineType))
}

func (g *GKEOrchestrator) getEffectiveCPUsForThreadsPerCore(machineType string, guestCpus int, threadsPerCore string) int {
	if guestCpus <= 0 {
		return 0
	}
	if isSharedCoreMachineType(machineType) {
		return 1
	}
	if threadsPerCore == "1" && !isSingleThreadPerCoreFamily(machineType) {
		if g.isCachedHalvedCPUs(machineType, guestCpus) {
			return guestCpus
		}
		return guestCpus / 2
	}
	return guestCpus
}

func appendPoolAcceleratorTypes(accels []string, poolAccels []gkeAccelerator) []string {
	for _, a := range poolAccels {
		if t := strings.TrimSpace(a.AcceleratorType); t != "" && !slices.Contains(accels, t) {
			accels = append(accels, t)
		}
	}
	return accels
}

// staticAttachedGPUAccelerators returns the unique attached GPU types when static non-system pools
// for machineType only provide attached GPUs (no active CPU-only pool exists).
func (g *GKEOrchestrator) staticAttachedGPUAccelerators(machineType string) []string {
	if g.napEnabled || strings.TrimSpace(machineType) == "" {
		return nil
	}
	var accels []string
	for _, np := range g.clusterDesc.NodePools {
		if np.Name == "default-pool" || isSystemPool(np) || !strings.EqualFold(np.Config.MachineType, machineType) {
			continue
		}
		if len(np.Config.Accelerators) == 0 {
			if g.getNodeCount(np) > 0 {
				return nil
			}
			continue
		}
		accels = appendPoolAcceleratorTypes(accels, np.Config.Accelerators)
	}
	slices.Sort(accels)
	return accels
}

func (g *GKEOrchestrator) checkStaticAttachedGPUMachineError(computeType, machineType string) error {
	if config.IsKnownAccelerator(computeType) {
		return nil
	}
	if _, isAttachedAccel := g.acceleratorToMachineType[strings.ToLower(strings.TrimSpace(computeType))]; isAttachedAccel {
		return nil
	}
	if accels := g.staticAttachedGPUAccelerators(machineType); len(accels) > 0 {
		return fmt.Errorf("static node pools for machine type %s only provide attached GPUs (%s); pass the accelerator label (e.g., --compute-type %s) or add a CPU-only node pool", machineType, strings.Join(accels, ", "), accels[0])
	}
	return nil
}

func (g *GKEOrchestrator) determineIfCPUMachine(computeType, machineType, clusterLocation string) (JobProfile, error) {
	if config.IsKnownAccelerator(computeType) || config.IsKnownAccelerator(machineType) {
		return JobProfile{}, nil
	}
	if _, isAttachedAccel := g.acceleratorToMachineType[strings.ToLower(strings.TrimSpace(computeType))]; isAttachedAccel {
		return JobProfile{}, nil
	}
	if len(g.staticAttachedGPUAccelerators(machineType)) > 0 {
		return JobProfile{}, nil
	}

	cap, err := g.FetchMachineCapabilities(machineType, clusterLocation)
	if err != nil {
		return JobProfile{}, fmt.Errorf("failed to fetch machine capabilities for %s: %w", machineType, err)
	}

	if len(cap.Accelerators) > 0 {
		return JobProfile{}, nil
	}

	logging.Info("Dynamically determined %s is a CPU-only machine during manifest preparation", machineType)
	return JobProfile{
		IsCPUMachine:  true,
		CapacityCount: g.getEffectiveCPUs(machineType, cap.GuestCpus),
		MemoryMb:      cap.MemoryMb,
	}, nil
}

// errTPUNumNodes is shared by the GKE preflight and the k8s post-discovery TPU --num-nodes checks.
var errTPUNumNodes = errors.New("--num-nodes cannot be used with TPU jobs (it is calculated automatically from topology)")

// validateGKETPUNumNodes rejects --num-nodes on GKE TPU jobs before any cluster access or add-on prompts. In k8s
// mode the equivalent check runs after node discovery, since custom TPU pools are only identifiable from inventory.
func validateGKETPUNumNodes(job orchestrator.JobDefinition) error {
	if !job.NumNodesSpecified {
		return nil
	}
	if config.IsTPU(job.ComputeType) {
		return errTPUNumNodes
	}
	return nil
}

func (g *GKEOrchestrator) resolveGKETPUHardware(job *orchestrator.JobDefinition) (isDynamicSlicing, isStaticSlicing bool, err error) {
	isDynamicSlicing, isStaticSlicing, err = g.resolveTPURequirements(job)
	if err != nil {
		return false, false, err
	}
	if job.GKENAPProvisioning != "" {
		if isDynamicSlicing {
			return false, false, fmt.Errorf("TPU Dynamic Slicing is not supported on GKE Node Auto-Provisioning (NAP) workloads")
		}
		if isStaticSlicing {
			return false, false, fmt.Errorf("TPU Static Sub-slicing is not supported on GKE Node Auto-Provisioning (NAP) workloads")
		}
		if job.GKEScheduler == "gke.io/tpu-provisioning-request" {
			return false, false, fmt.Errorf("TPU ProvisioningRequest (DWS Flex) is not supported on GKE Node Auto-Provisioning (NAP) workloads")
		}
	}
	return isDynamicSlicing, isStaticSlicing, nil
}

func isCandidateCompatibleForComputeType(computeType, candidate string) bool {
	if !config.IsTPU(candidate) {
		return true
	}
	topo, err := config.ResolveTopologyForChips(strings.ToLower(computeType), candidate)
	if err != nil {
		return true
	}
	nodes, err := config.CalculateAcceleratorNodes(candidate, topo, 0)
	if err != nil {
		return false
	}
	hostChips := config.AcceleratorsPerVM(candidate)
	return nodes == 1 || hostChips == 4
}

func (g *GKEOrchestrator) resolveShorthandFromCluster(computeType, defaultMachineType string) (string, error) {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(computeType)), "tpu-") {
		return "", fmt.Errorf("compute type %q is an accelerator label, not a shorthand", computeType)
	}
	prefix := strings.Split(computeType, "-")[0]
	candidates := config.GetCandidatesForShorthand(prefix)
	if len(candidates) == 0 {
		return "", fmt.Errorf("compute type %q is not a known shorthand and could not be resolved", computeType)
	}

	clusterMachineTypes := g.queryAllMachineTypes()

	var inCluster []string
	for _, c := range candidates {
		if !isCandidateCompatibleForComputeType(computeType, c) {
			continue
		}
		if slices.ContainsFunc(clusterMachineTypes, func(cmt string) bool { return strings.EqualFold(cmt, c) }) {
			inCluster = append(inCluster, c)
		}
	}

	if defaultMachineType != "" && (len(inCluster) == 0 || slices.Contains(inCluster, defaultMachineType)) {
		// Present, or absent along with the rest of its family: node auto-provisioning
		// may still create it, and otherwise the capacity lookup reports the gap.
		return defaultMachineType, nil
	}

	switch len(inCluster) {
	case 1:
		logging.Info("Disambiguated %q to %q based on cluster state.", prefix, inCluster[0])
		return inCluster[0], nil
	case 0:
		return "", fmt.Errorf("no matching machine types found in cluster for shorthand %q. Available candidates: %v", prefix, candidates)
	default:
		return "", fmt.Errorf("multiple matching machine types found in cluster for shorthand %q: %v. Please pass the required machine type with --compute-type to disambiguate", prefix, inCluster)
	}
}

func (g *GKEOrchestrator) dynamicallyCalculateNodesPerSlice(job *orchestrator.JobDefinition) error {
	if !config.IsTPU(job.MachineType) {
		if job.NodesPerSlice <= 0 {
			job.NodesPerSlice = 1 // default to 1 for non-TPU jobs if not provided
		}
		return nil
	}
	if job.Topology == "" {
		return fmt.Errorf("could not resolve TPU topology for the provided machine type: %q", job.MachineType)
	}
	machineType := job.MachineType
	accelsPerVM, err := g.FetchMachineCapacity(machineType, job.ClusterLocation)
	if err != nil {
		logging.Warn("Failed to fetch machine capacity for %s: %v. Falling back to static defaults.", machineType, err)
		accelsPerVM = 0 // Fallback to static logic in CalculateAcceleratorNodes
	}
	nodes, err := config.CalculateAcceleratorNodes(machineType, job.Topology, accelsPerVM)
	if err != nil {
		return fmt.Errorf("failed to calculate nodes from topology: %w", err)
	}
	job.NodesPerSlice = nodes
	if job.NodesPerSlice <= 0 {
		return fmt.Errorf("invalid nodes_per_slice (%d) for topology %s", job.NodesPerSlice, job.Topology)
	}
	logging.Info("Dynamically determined nodes_per_slice for %s: %d", job.Topology, job.NodesPerSlice)
	return nil
}

func (g *GKEOrchestrator) queryAllMachineTypes() []string {
	uniqueMap := make(map[string]struct{})
	for _, np := range g.clusterDesc.NodePools {
		if np.Config.MachineType != "" {
			uniqueMap[np.Config.MachineType] = struct{}{}
		}
	}
	return slices.Collect(maps.Keys(uniqueMap))
}

func (g *GKEOrchestrator) resolveTopology(job *orchestrator.JobDefinition) (string, bool, error) {
	if g.topologyCache == nil {
		g.topologyCache = make(map[string]cachedTopology)
	}

	ns := cmp.Or(strings.TrimSpace(g.namespace), "default")
	cacheKey := job.ComputeType + ":" + job.Topology + ":" + job.MachineType + ":" + ns + ":" + strings.TrimSpace(job.KueueQueueName)
	if val, ok := g.topologyCache[cacheKey]; ok {
		return val.topology, val.isDynamicSlicing, nil
	}

	top, dynSlicing, err := g.resolveDynamicSlicingTopology(job)
	if err != nil {
		return "", dynSlicing, err
	}
	if dynSlicing {
		g.topologyCache[cacheKey] = cachedTopology{topology: top, isDynamicSlicing: true}
		return top, true, nil
	}

	if job.Topology == "" {
		topo, err := config.ResolveTopologyForChips(job.ComputeType, job.MachineType)
		if err == nil {
			logging.Info("Auto-resolved topology %s for shorthand %s", topo, job.ComputeType)
			job.Topology = topo
		} else {
			if !strings.Contains(err.Error(), "invalid accelerator type format") {
				return "", false, err
			}
		}
	}

	logging.Info("Auto-discovering Topology for %s...", job.MachineType)
	accelLabel := g.GenerateGKENodeSelectorLabel(job.MachineType)
	topologies, err := g.queryDiscoveredTopologies(accelLabel, job.MachineType)
	if err != nil {
		return "", false, err
	}

	parts := strings.Split(job.ComputeType, "-")
	var requestedChips int
	if len(parts) == 2 {
		// If parts[1] is not a valid integer, Atoi returns 0.
		// We ignore the error and fall back to resolving without size restriction.
		requestedChips, _ = strconv.Atoi(parts[1])
	}
	res, err := g.selectTopology(job.Topology, topologies, job.MachineType, requestedChips)
	if err == nil {
		g.topologyCache[cacheKey] = cachedTopology{topology: res, isDynamicSlicing: false}
	}
	return res, false, err
}

func calculateChipsFromTopology(topology string) int {
	parts := strings.Split(topology, "x")
	chips := 1
	for _, p := range parts {
		n, _ := strconv.Atoi(p)
		if n > 0 {
			chips *= n
		}
	}
	return chips
}

func (g *GKEOrchestrator) selectTopology(requested string, topologies map[string]bool, accelType string, requestedChips int) (string, error) {
	if len(topologies) == 0 {
		if requested != "" {
			logging.Info("Warning: No active topologies discovered from Kueue or Nodes. Fast-tracking provided topology: %s", requested)
			return requested, nil
		}
		return "", nil
	}

	if requested != "" {
		if err := g.validateRequestedTopology(requested, topologies, accelType); err != nil {
			return "", err
		}
		return requested, nil
	}

	if requestedChips > 0 {
		for t := range topologies {
			chips := calculateChipsFromTopology(t)
			if chips == requestedChips {
				logging.Info("Auto-discovered Topology matching requested size (%d chips): %s", requestedChips, t)
				return t, nil
			}
		}
		return "", fmt.Errorf("no discovered topologies match the requested size of %d chips", requestedChips)
	}

	uniqueTops := slices.Sorted(maps.Keys(topologies))

	if len(uniqueTops) == 1 {
		logging.Info("Auto-discovered Topology: %s", uniqueTops[0])
		return uniqueTops[0], nil
	}

	logging.Info("Warning: Multiple Topologies found (%v). Defaulting to the first one: %s", uniqueTops, uniqueTops[0])
	return uniqueTops[0], nil
}

func (g *GKEOrchestrator) validateRequestedTopology(requested string, topologies map[string]bool, accelType string) error {
	if topologies[requested] {
		logging.Info("Validated provided Topology: %s", requested)
		return nil
	}

	if g.napEnabled {
		logging.Info("NAP is enabled. Allowing requested topology %s which differs from currently discovered limits (may trigger new node pool creation).", requested)
		return nil
	}

	for t := range topologies {
		fit, err := config.CheckTopologyContainment(requested, t, accelType)
		if err != nil {
			return fmt.Errorf("failed to check topology containment: %w", err)
		}
		if fit {
			hasSlicing, err := g.hasSlicingTopologies()
			if err != nil {
				return err
			}
			if !hasSlicing {
				valid := slices.Sorted(maps.Keys(topologies))
				return fmt.Errorf("requested topology %s fits inside discovered limits but no slicing labels found. It must match discovered limits exactly: %v", requested, valid)
			}
			logging.Info("Validated provided Topology: %s", requested)
			return nil
		}
	}

	valid := slices.Sorted(maps.Keys(topologies))
	return fmt.Errorf("requested topology %s is not valid for cluster. It must match or fit inside discovered limits: %v", requested, valid)
}

func (g *GKEOrchestrator) resolveDynamicSlicingTopology(job *orchestrator.JobDefinition) (string, bool, error) {
	active, err := g.verifyDynamicSlicingActive(job.ComputeType, job.MachineType, job.Topology, job.ClusterLocation, job.ProjectID, job.KueueQueueName)
	if err != nil {
		return "", active, err
	}
	if active {
		logging.Info("Dynamic-slicing detected. Skipping strict physical state queries for topology.")
		if job.Topology != "" {
			if err := config.Validate3DTopology(job.Topology, job.MachineType, true); err != nil {
				return "", true, err
			}
			logging.Info("Validated provided Topology (Dynamic-Slicing): %s", job.Topology)
			return job.Topology, true, nil
		}
		return "", true, nil
	}
	return "", false, nil
}

func (g *GKEOrchestrator) nodePoolTopologiesForMachine(machineType string) []string {
	var topologies []string
	for _, np := range g.clusterDesc.NodePools {
		if !strings.EqualFold(np.Config.MachineType, machineType) {
			continue
		}
		if topo := nodePoolTopology(np); topo != "" {
			topologies = append(topologies, topo)
		}
	}
	return topologies
}

func (g *GKEOrchestrator) queryResourceFlavorTopologies(kc KubeClient, accelLabel string) ([]string, bool, error) {
	// ResourceFlavors store accelerator selectors under spec.nodeLabels (not metadata.labels),
	// so server-side metadata labelSelector misses standard Kueue flavors; filter client-side.
	items, err := g.listResourceFlavorsCached(kc)
	if err != nil {
		switch {
		case k8s.IsNotFoundOrNoMatchError(err):
			return nil, false, nil
		case k8s.IsForbiddenError(err):
			logging.Warn("Could not query Kueue ResourceFlavors for topology (%v); falling back to Nodes.", err)
			return nil, false, nil
		default:
			return nil, false, fmt.Errorf("failed to query Kueue ResourceFlavors for topology: %w", err)
		}
	}
	var topos []string
	hasUnpinned := false
	for _, item := range items {
		rfAccel, _, _ := unstructured.NestedString(item.Object, "spec", "nodeLabels", k8s.GKETPUAcceleratorLabel)
		if rfAccel == "" {
			rfAccel = item.GetLabels()[k8s.GKETPUAcceleratorLabel]
		}
		if accelLabel != "" && !strings.EqualFold(strings.TrimSpace(rfAccel), accelLabel) {
			continue
		}
		if topo, _, _ := unstructured.NestedString(item.Object, "spec", "nodeLabels", tpuTopologyLabel); strings.TrimSpace(topo) != "" {
			topos = append(topos, strings.TrimSpace(topo))
		} else {
			hasUnpinned = true
		}
	}
	return topos, hasUnpinned, nil
}

func toTopologySet(values ...[]string) map[string]bool {
	set := make(map[string]bool)
	for _, slice := range values {
		for _, v := range slice {
			if trimmed := strings.TrimSpace(v); trimmed != "" {
				set[trimmed] = true
			}
		}
	}
	return set
}

func (g *GKEOrchestrator) queryDiscoveredTopologies(accelLabel string, machineType string) (map[string]bool, error) {
	cacheKey := accelLabel + ":" + machineType
	if g.discoveredTopologiesCache != nil {
		if cached, ok := g.discoveredTopologiesCache[cacheKey]; ok {
			return maps.Clone(cached), nil
		}
	}

	nodePoolTopologies := g.nodePoolTopologiesForMachine(machineType)

	kc, err := g.requireKubeClient()
	if err != nil {
		return nil, fmt.Errorf("failed to initialize Kubernetes client for topology discovery: %w", err)
	}

	var discovered []string
	hasUnpinned := false
	if g.kueueEnabled() {
		discovered, hasUnpinned, err = g.queryResourceFlavorTopologies(kc, accelLabel)
		if err != nil {
			return nil, err
		}
	}

	if len(discovered) == 0 || hasUnpinned {
		selector := fmt.Sprintf("%s=%s", k8s.GKETPUAcceleratorLabel, accelLabel)
		nodes, err := kc.ListResources(k8s.NodeGVR, "", selector, "")
		if err != nil {
			if !k8s.IsForbiddenError(err) {
				return nil, fmt.Errorf("failed to query Nodes for topology: %w", err)
			}
			logging.Warn("Insufficient RBAC permissions to query Nodes for topology (403 Forbidden); falling back to node pool metadata topologies.")
		} else {
			for _, n := range nodes {
				if topo := strings.TrimSpace(n.GetLabels()[tpuTopologyLabel]); topo != "" {
					discovered = append(discovered, topo)
				}
			}
		}
	}

	result := toTopologySet(nodePoolTopologies, discovered)
	if g.discoveredTopologiesCache == nil {
		g.discoveredTopologiesCache = make(map[string]map[string]bool)
	}
	g.discoveredTopologiesCache[cacheKey] = result
	return maps.Clone(result), nil
}

const (
	mibBytes             int64 = 1024 * 1024
	gkeEvictionMemoryMiB int64 = 100
	gcsFuseCPUMilli      int64 = 250
	gcsFuseMemoryMiB     int64 = 256
	gcsFuseMemoryBytes   int64 = gcsFuseMemoryMiB * mibBytes
)

// formatAllocatableMemory floors bytes to MiB (~GiB when >= 1 GiB) so remediation hints never exceed allocatable.
func formatAllocatableMemory(bytes int64) string {
	if bytes < mibBytes {
		return fmt.Sprintf("%d bytes", bytes)
	}
	mib := bytes / mibBytes
	if mib >= 1024 {
		return fmt.Sprintf("%dMi (~%dGi)", mib, mib/1024)
	}
	return fmt.Sprintf("%dMi", mib)
}

func warnFractionalCPUOptions(machineType, cpuReq, memReq string, gcsFuseEnabled bool, effectiveCPUs, memoryMb int) {
	if cpuReq == "" {
		logging.Warn("--memory is set without --cpu; pods on shared CPU nodes receive minimal CPU share when sibling pods are busy; consider setting --cpu as well")
	} else if memReq == "" {
		logging.Warn("--cpu is set without --memory; pods on shared CPU nodes have no memory reservation and are prioritized for OOM eviction; consider setting --memory as well")
	}
	if !gcsFuseEnabled {
		return
	}
	warnGCSFuseCPUHeadroom(machineType, cpuReq, effectiveCPUs)
	warnGCSFuseMemoryHeadroom(machineType, memReq, memoryMb)
}

func warnGCSFuseCPUHeadroom(machineType, cpuReq string, effectiveCPUs int) {
	if cpuReq == "" || effectiveCPUs <= 0 {
		return
	}
	qty, err := k8s.ParseCPURequest(cpuReq)
	if err != nil {
		return
	}
	allocMilli := calculateAllocatableCPUMilli(effectiveCPUs)
	allocQty := resource.NewMilliQuantity(allocMilli, resource.DecimalSI)
	headroomMilli := max(0, allocMilli-gcsFuseCPUMilli)
	headroomQty := resource.NewMilliQuantity(headroomMilli, resource.DecimalSI)
	if qty.Cmp(*headroomQty) > 0 {
		logging.Warn("--cpu %s leaves less than %dm headroom on machine type %s for the GKE GCS FUSE CSI sidecar (pre-GKE 1.37.2 tiered allocatable CPU estimate: %s); pods may stay Pending unless you lower --cpu to at most %s or add the gke-gcsfuse/cpu-request pod annotation under pod_template in a custom base.tmpl (--gke-custom-templates-path)", cpuReq, gcsFuseCPUMilli, machineType, allocQty.String(), headroomQty.String())
	}
}

func warnGCSFuseMemoryHeadroom(machineType, memReq string, memoryMb int) {
	if memReq == "" || memoryMb <= 0 {
		return
	}
	qty, err := k8s.ParseMemoryRequest(memReq)
	if err != nil {
		return
	}
	allocBytes := calculateAllocatableMemoryBytes(memoryMb)
	if allocBytes <= gcsFuseMemoryBytes {
		logging.Warn("--memory %s on machine type %s (pre-GKE 1.37.2 tiered allocatable memory estimate %s) leaves less than %dMi for the GKE GCS FUSE CSI sidecar; pods may stay Pending unless you use a larger --compute-type or add the gke-gcsfuse/memory-request pod annotation under pod_template in a custom base.tmpl (--gke-custom-templates-path)", memReq, machineType, formatAllocatableMemory(allocBytes), gcsFuseMemoryMiB)
		return
	}
	headroomBytes := allocBytes - gcsFuseMemoryBytes
	headroomQty := resource.NewQuantity(headroomBytes, resource.BinarySI)
	if qty.Cmp(*headroomQty) > 0 {
		logging.Warn("--memory %s leaves less than %dMi headroom on machine type %s for the GKE GCS FUSE CSI sidecar (pre-GKE 1.37.2 tiered allocatable memory estimate: %s); pods may stay Pending on clusters older than GKE 1.37.2 unless you lower --memory to at most %s or add the gke-gcsfuse/memory-request pod annotation under pod_template in a custom base.tmpl (--gke-custom-templates-path)", memReq, gcsFuseMemoryMiB, machineType, formatAllocatableMemory(allocBytes), formatAllocatableMemory(headroomBytes))
	}
}

// calculateAllocatableMemoryBytes estimates GKE allocatable memory using tiered system reservations plus 100 MiB eviction headroom.
func calculateAllocatableMemoryBytes(memoryMb int) int64 {
	if memoryMb <= 0 {
		return 0
	}
	totalBytes := int64(memoryMb) * mibBytes
	evictionBytes := gkeEvictionMemoryMiB * mibBytes
	if memoryMb < 1024 {
		return max(0, totalBytes-255*mibBytes-evictionBytes)
	}
	var reserveBytes int64
	tiers := []struct {
		spanMiB int64
		pct     int64
	}{
		{4096, 25},   // first 4 GiB: 25%
		{4096, 20},   // next 4 GiB (4..8 GiB): 20%
		{8192, 10},   // next 8 GiB (8..16 GiB): 10%
		{114688, 6},  // next 112 GiB (16..128 GiB): 6%
		{1 << 60, 2}, // above 128 GiB: 2%
	}
	remaining := int64(memoryMb)
	for _, tier := range tiers {
		if remaining <= 0 {
			break
		}
		chunk := min(remaining, tier.spanMiB)
		reserveBytes += (chunk * mibBytes * tier.pct) / 100
		remaining -= chunk
	}
	return max(0, totalBytes-reserveBytes-evictionBytes)
}

// calculateMaxAllocatableMemoryBytes returns the GKE 1.37.2+ upper-bound allocatable memory.
func calculateMaxAllocatableMemoryBytes(memoryMb int) int64 {
	legacy := calculateAllocatableMemoryBytes(memoryMb)
	if memoryMb < 1024 {
		return legacy
	}
	// Min GKE 1.37.2+ reserve: 15Mi*8 (min max-pods) + 500Mi (COS) + 100Mi eviction.
	const minGKE137ReserveMiB = 15*8 + 500 + gkeEvictionMemoryMiB
	totalBytes := int64(memoryMb) * mibBytes
	return max(legacy, totalBytes-minGKE137ReserveMiB*mibBytes)
}

// calculateMaxAllocatableCPUMilli returns the GKE 1.37.2+ upper-bound allocatable CPU (1000m reserve cap).
func calculateMaxAllocatableCPUMilli(vCPUs int) int64 {
	if vCPUs <= 0 {
		return 0
	}
	legacy := calculateAllocatableCPUMilli(vCPUs)
	if vCPUs <= 1 {
		return legacy
	}
	return max(legacy, int64(vCPUs)*1000-1000)
}

func validateCPUJobResources(machineType, cpuReq, memReq string, profile JobProfile) error {
	cpuReq = strings.TrimSpace(cpuReq)
	memReq = strings.TrimSpace(memReq)
	if cpuReq == "" && memReq == "" {
		return nil
	}
	if !profile.IsCPUMachine {
		return fmt.Errorf("--cpu and --memory are only supported for CPU workloads, not accelerator machine type %q", machineType)
	}
	if err := validateCPURequestBound(machineType, cpuReq, profile.CapacityCount); err != nil {
		return err
	}
	return validateMemoryRequestBound(machineType, memReq, profile.MemoryMb)
}

func validateK8sCPUJobResources(machineType, cpuReq, memReq string, profile JobProfile) error {
	cpuReq = strings.TrimSpace(cpuReq)
	memReq = strings.TrimSpace(memReq)
	if cpuReq == "" && memReq == "" {
		return nil
	}
	if !profile.IsCPUMachine {
		return fmt.Errorf("--cpu and --memory are only supported for CPU workloads, not accelerator machine type %q", machineType)
	}
	target := cmp.Or(machineType, "discovered CPU node pool")
	if err := validateK8sCPURequestBound(target, cpuReq, profile.AllocatableCPUMilli); err != nil {
		return err
	}
	memMiB := 0
	if profile.K8sPool != nil {
		memMiB = profile.K8sPool.MemMiBPerNode
	}
	return validateK8sMemoryRequestBound(target, memReq, memMiB)
}

func validateK8sCPURequestBound(target, cpuReq string, allocatableMilli int64) error {
	if cpuReq == "" {
		return nil
	}
	qty, err := k8s.ParseCPURequest(cpuReq)
	if err != nil {
		return err
	}
	if allocatableMilli <= 0 {
		return nil
	}
	allocQty := resource.NewMilliQuantity(allocatableMilli, resource.DecimalSI)
	if qty.Cmp(*allocQty) > 0 {
		return fmt.Errorf("requested --cpu %s exceeds node allocatable CPU (%s) for %s; lower --cpu to at most %s, choose a larger --compute-type, or omit --cpu/--memory for full-node sizing", cpuReq, allocQty.String(), target, allocQty.String())
	}
	return nil
}

func validateK8sMemoryRequestBound(target, memReq string, memMiB int) error {
	if memReq == "" {
		return nil
	}
	qty, err := k8s.ParseMemoryRequest(memReq)
	if err != nil {
		return err
	}
	if memMiB <= 0 {
		return nil
	}
	allocBytes := int64(memMiB) * mibBytes
	allocQty := resource.NewQuantity(allocBytes, resource.BinarySI)
	if qty.Cmp(*allocQty) > 0 {
		allocDesc := formatAllocatableMemory(allocBytes)
		return fmt.Errorf("requested --memory %s exceeds node allocatable memory (%s) for %s; lower --memory to at most %s, choose a larger --compute-type, or omit --cpu/--memory for full-node sizing", memReq, allocDesc, target, allocDesc)
	}
	return nil
}

func validateCPURequestBound(machineType, cpuReq string, effectiveCPUs int) error {
	if cpuReq == "" {
		return nil
	}
	qty, err := k8s.ParseCPURequest(cpuReq)
	if err != nil {
		return err
	}
	if effectiveCPUs <= 0 {
		return nil
	}
	legacyMilli := calculateAllocatableCPUMilli(effectiveCPUs)
	maxMilli := calculateMaxAllocatableCPUMilli(effectiveCPUs)
	maxQty := resource.NewMilliQuantity(maxMilli, resource.DecimalSI)
	unit := "effective vCPUs"
	if effectiveCPUs == 1 {
		unit = "effective vCPU"
	}
	if qty.Cmp(*maxQty) > 0 {
		boundLabel := "estimated allocatable CPU"
		if maxMilli > legacyMilli {
			boundLabel = "estimated GKE 1.37.2+ upper-bound allocatable CPU"
		}
		return fmt.Errorf("requested --cpu %s exceeds %s (%s from %d %s) for machine type %s; lower --cpu to at most %s, choose a larger --compute-type, or omit --cpu/--memory for full-node sizing", cpuReq, boundLabel, maxQty.String(), effectiveCPUs, unit, machineType, maxQty.String())
	}
	legacyQty := resource.NewMilliQuantity(legacyMilli, resource.DecimalSI)
	if qty.Cmp(*legacyQty) > 0 {
		logging.Warn("Requested --cpu %s exceeds the pre-GKE 1.37.2 tiered allocatable estimate (%s from %d %s) for %s; pods may remain Pending on clusters older than GKE 1.37.2.", cpuReq, legacyQty.String(), effectiveCPUs, unit, machineType)
	}
	return nil
}

func validateMemoryRequestBound(machineType, memReq string, memoryMb int) error {
	if memReq == "" {
		return nil
	}
	qty, err := k8s.ParseMemoryRequest(memReq)
	if err != nil {
		return err
	}
	if memoryMb <= 0 {
		return nil
	}
	legacyBytes := calculateAllocatableMemoryBytes(memoryMb)
	maxBytes := calculateMaxAllocatableMemoryBytes(memoryMb)
	maxQty := resource.NewQuantity(maxBytes, resource.BinarySI)
	if qty.Cmp(*maxQty) > 0 {
		allocDesc := formatAllocatableMemory(maxBytes)
		boundLabel := "estimated allocatable memory"
		if maxBytes > legacyBytes {
			boundLabel = "estimated GKE 1.37.2+ upper-bound allocatable memory"
		}
		return fmt.Errorf("requested --memory %s exceeds %s (%s) for machine type %s; lower --memory to at most %s, choose a larger --compute-type, or omit --cpu/--memory for full-node sizing", memReq, boundLabel, allocDesc, machineType, allocDesc)
	}
	legacyQty := resource.NewQuantity(legacyBytes, resource.BinarySI)
	if qty.Cmp(*legacyQty) > 0 {
		const defaultMaxPodsReserveMiB = 15*110 + 500 + gkeEvictionMemoryMiB
		defaultPodsBytes := max(legacyBytes, int64(memoryMb)*mibBytes-defaultMaxPodsReserveMiB*mibBytes)
		podDensityHint := "higher max-pods-per-node"
		if qty.Cmp(*resource.NewQuantity(defaultPodsBytes, resource.BinarySI)) > 0 {
			podDensityHint = "default or higher max-pods-per-node"
		}
		logging.Warn("Requested --memory %s exceeds the pre-GKE 1.37.2 tiered allocatable estimate (%s) for %s; pods may remain Pending on clusters older than GKE 1.37.2 or with %s.", memReq, formatAllocatableMemory(legacyBytes), machineType, podDensityHint)
	}
	return nil
}

func (g *GKEOrchestrator) resolveParallelContainerCount(job orchestrator.JobDefinition) int {
	mt := strings.ToLower(strings.TrimSpace(job.MachineType))
	if g.mode == orchestrator.TypeK8s || !job.UseParallelContainers || job.IsPathwaysJob || !strings.Contains(mt, "tpu7x") {
		return 1
	}
	if chips := config.AcceleratorsPerVM(mt); chips >= 2 && chips%2 == 0 {
		return 2
	}
	return 1
}

// calculateAllocatableCPUMilli mirrors modules/compute/gke-node-pool/outputs.tf
func calculateAllocatableCPUMilli(vCPUs int) int64 {
	if vCPUs <= 0 {
		return 0
	}
	// GKE CPU reservations: 60m (1st core), 10m (2nd), 10m (3rd & 4th), 2.5m/core (>4)
	var reserveMilli int64 = 60
	if vCPUs > 1 {
		reserveMilli += 10
	}
	if vCPUs > 2 {
		thirdFourth := min(vCPUs-2, 2)
		reserveMilli += int64(thirdFourth) * 5
	}
	if vCPUs > 4 {
		reserveMilli += int64(vCPUs-4) * 5 / 2 // 2.5m per core
	}
	return int64(vCPUs)*1000 - reserveMilli
}

func calculateK8sCPUResourceLimit(profile JobProfile, hasGCSFuse bool) string {
	if profile.AllocatableCPUMilli > 0 {
		return fmt.Sprintf("%dm", calculateFullNodeCPURequestFromAllocatableMilli(profile.AllocatableCPUMilli, hasGCSFuse))
	}
	if profile.CapacityCount <= 0 {
		return ""
	}
	return fmt.Sprintf("%dm", calculateFullNodeCPURequestMilli(profile.CapacityCount, hasGCSFuse))
}

func calculateFullNodeCPURequestFromAllocatableMilli(allocatable int64, hasGCSFuse bool) int64 {
	var request int64
	if allocatable > 2000 {
		// Leave headroom for 1 CPU of system DaemonSets
		request = allocatable - 1000
	} else {
		// On small nodes, take just over half to guarantee scheduling
		request = allocatable/2 + 100
	}
	if hasGCSFuse {
		request -= gcsFuseCPUMilli
	}
	return max(100, request)
}

// calculateFullNodeCPURequestMilli mirrors modules/compute/gke-job-template/main.tf
func calculateFullNodeCPURequestMilli(vCPUs int, hasGCSFuse bool) int64 {
	return calculateFullNodeCPURequestFromAllocatableMilli(calculateAllocatableCPUMilli(vCPUs), hasGCSFuse)
}
