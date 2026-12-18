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
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"hpc-toolkit/pkg/hardware"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/k8s"
	"hpc-toolkit/pkg/shell"

	"k8s.io/apimachinery/pkg/util/validation"
)

func (g *GKEOrchestrator) isNAPEnabledForMachineType(machineType, zone string) (bool, error) {
	if !g.napEnabled {
		return false, nil
	}

	resolvedType := hardware.ResolveMachineType(machineType)

	if hardware.IsTPU(resolvedType) {
		return g.validateTPUNAPLimit(resolvedType)
	}

	cap, err := g.fetchMachineCapabilities(resolvedType, zone)
	if err != nil {
		return false, err
	}
	if len(cap.Accelerators) > 0 {
		return g.validateGPUNAPLimit(resolvedType, cap)
	}

	return g.napLimits["cpu"] > 0, nil
}

func (g *GKEOrchestrator) validateTPUNAPLimit(resolvedType string) (bool, error) {
	key := strings.ToLower(k8s.GenerateGKENodeSelectorLabel(resolvedType))
	if limit, exists := g.napLimits[key]; exists {
		return limit > 0, nil
	}
	// Fallback to generic TPU limit ONLY if no specific TPU limits are configured.
	for k := range g.napLimits {
		if isSpecificTPUKey(k) {
			return false, nil
		}
	}
	return g.napLimits[k8s.ResourceGoogleTPU] > 0, nil
}

func (g *GKEOrchestrator) validateGPUNAPLimit(resolvedType string, cap machineTypeCap) (bool, error) {
	key := strings.ToLower(k8s.GenerateGKENodeSelectorLabel(resolvedType))
	if strings.EqualFold(key, resolvedType) {
		key = strings.ToLower(k8s.GenerateGKENodeSelectorLabel(cap.Accelerators[0].Type))
	}
	if !isKnownGKEAccelerator(key) && !isSpecificGPUKey(key) {
		return false, fmt.Errorf("unknown accelerator label: %q", cap.Accelerators[0].Type)
	}
	if limit, exists := g.napLimits[key]; exists {
		return limit > 0, nil
	}
	// Fallback to generic GPU limit ONLY if no specific GPU limits are configured.
	for k := range g.napLimits {
		if isSpecificGPUKey(k) {
			return false, nil
		}
	}
	return g.napLimits[k8s.ResourceNVIDIAGPU] > 0, nil
}

func (g *GKEOrchestrator) getConfiguredLimitsError(computeType string) error {
	var configuredLimits []string
	for k, v := range g.napLimits {
		if v > 0 {
			configuredLimits = append(configuredLimits, k)
		}
	}
	slices.Sort(configuredLimits)
	return fmt.Errorf("workload submission rejected. Compute type %q is not configured within your cluster's Node Auto-Provisioning (NAP) limits. Configured limits on cluster: %s", computeType, strings.Join(configuredLimits, ", "))
}

func (g *GKEOrchestrator) validateConsumptionForStaticCluster(job *orchestrator.JobDefinition) error {
	if job.GKENAPProvisioning == "" {
		return nil
	}

	if !g.napEnabled {
		return fmt.Errorf("GKE NAP provisioning options (--gke-nap-provisioning %q, --gke-nap-reservation %q) are only supported on GKE clusters with Node Auto-Provisioning (NAP) enabled. The current cluster does not have NAP enabled.\nRemediation: Enable Node Auto-Provisioning on your cluster to use these options, or submit your job without them", job.GKENAPProvisioning, job.GKENAPReservation)
	}

	// NAP flags were requested. Validate strictly against GKE NAP limits.
	isNAP, err := g.isNAPEnabledForMachineType(job.MachineType, job.ClusterLocation)
	if err != nil {
		return err
	}
	if !isNAP {
		return g.getConfiguredLimitsError(job.ComputeType)
	}

	return g.validateNAPReservation(job)
}

func validateReservationName(name string) error {
	if errs := validation.IsDNS1123Label(name); len(errs) > 0 {
		return fmt.Errorf("invalid reservation name %q: %s", name, strings.Join(errs, "; "))
	}
	return nil
}

// validateNAPReservation verifies that the requested GCE reservation exists and is compatible.
func (g *GKEOrchestrator) validateNAPReservation(job *orchestrator.JobDefinition) error {
	if job.GKENAPProvisioning != "reservation" || job.GKENAPReservation == "" {
		return nil
	}

	res := parseReservationURI(job.GKENAPReservation)
	if res.Name == "" {
		return fmt.Errorf("invalid reservation URI %q: unable to determine reservation name", job.GKENAPReservation)
	}
	if err := validateReservationName(res.Name); err != nil {
		return err
	}

	if job.DryRunManifest != "" {
		return nil
	}

	clusterRegion := shell.ExtractRegion(job.ClusterLocation)
	if res.Zone != "" && clusterRegion != "" {
		resRegion := shell.ExtractRegion(res.Zone)
		if resRegion != "" && !strings.EqualFold(resRegion, clusterRegion) {
			return fmt.Errorf("reservation %q belongs to zone %q (region %q), but cluster is in region %q", res.Name, res.Zone, resRegion, clusterRegion)
		}
	}

	projectID := cmp.Or(res.Project, job.ProjectID)
	zone := res.Zone
	if zone == "" && shell.IsZone(job.ClusterLocation) {
		zone = job.ClusterLocation
	}

	if zone != "" {
		return g.validateZonalReservation(res.Name, zone, projectID, job.MachineType)
	}

	return g.validateRegionalReservation(res.Name, job.ClusterLocation, projectID, job.MachineType)
}

func (g *GKEOrchestrator) validateZonalReservation(name, zone, projectID, expectedMachineType string) error {
	if err := validateReservationName(name); err != nil {
		return err
	}
	resCmd := g.client.Executor.ExecuteCommandWithTimeout(shell.DefaultCloudAPITimeout, "gcloud", "compute", "reservations", "describe", name, "--zone="+zone, "--project="+projectID, "--format=json")
	if resCmd.ExitCode != 0 || resCmd.Err != nil {
		stderr := shell.CmdErrorText(resCmd)
		if isGCloudNotFound(stderr) {
			return fmt.Errorf("reservation %q does not exist in zone %s (project %s)", name, zone, projectID)
		}
		if isPermissionDenied(stderr) {
			logging.Warn("Permission denied querying reservation %q in zone %s (project %s): %s. Proceeding without reservation validation.", name, zone, projectID, stderr)
			return nil
		}
		return fmt.Errorf("failed to describe reservation %q: %s", name, stderr)
	}

	var rData reservationListItem
	if err := json.Unmarshal([]byte(resCmd.Stdout), &rData); err != nil {
		return fmt.Errorf("failed to parse reservation describe json: %w", err)
	}
	var resMachineType string
	if rawMT := rData.SpecificReservation.InstanceProperties.MachineType; rawMT != "" {
		resMachineType = path.Base(rawMT)
	}
	var expected string
	if expectedMachineType != "" {
		expected = path.Base(expectedMachineType)
	}
	if resMachineType != "" && expected != "" && resMachineType != expected {
		return fmt.Errorf("reservation %q is configured for machine type %q, which does not match requested machine type %q", name, resMachineType, expectedMachineType)
	}
	return nil
}

func (g *GKEOrchestrator) validateRegionalReservation(name, clusterLocation, projectID, expectedMachineType string) error {
	if err := validateReservationName(name); err != nil {
		return err
	}
	filter := fmt.Sprintf("name=( '%s' )", name)
	listCmd := g.client.Executor.ExecuteCommandWithTimeout(shell.DefaultCloudAPITimeout, "gcloud", "compute", "reservations", "list", "--project="+projectID, "--filter="+filter, "--format=json")
	if listCmd.ExitCode != 0 || listCmd.Err != nil {
		stderr := shell.CmdErrorText(listCmd)
		if isPermissionDenied(stderr) {
			logging.Warn("Permission denied listing reservations for %q in project %s: %s. Proceeding without reservation validation.", name, projectID, stderr)
			return nil
		}
		return fmt.Errorf("failed to list reservations for %q: %s", name, stderr)
	}

	var listData []reservationListItem
	if err := json.Unmarshal([]byte(listCmd.Stdout), &listData); err != nil {
		return fmt.Errorf("failed to parse reservations list json: %w", err)
	}

	if len(listData) == 0 {
		return fmt.Errorf("reservation %q does not exist in project %s", name, projectID)
	}

	return checkRegionalReservationMatch(name, clusterLocation, expectedMachineType, listData)
}

func checkRegionalReservationMatch(name, clusterLocation, expectedMachineType string, listData []reservationListItem) error {
	clusterRegion := shell.ExtractRegion(clusterLocation)
	var expected string
	if expectedMachineType != "" {
		expected = path.Base(expectedMachineType)
	}

	foundInRegion, mismatched := findRegionalReservationMismatches(listData, clusterRegion, expected)
	if foundInRegion {
		if len(mismatched) == 0 {
			return nil
		}
		return fmt.Errorf("reservation %q is configured for machine type(s) %v, which does not match requested machine type %q", name, mismatched, expectedMachineType)
	}

	if clusterRegion != "" {
		return fmt.Errorf("reservation %q was found in zones %v, which do not match cluster region %q", name, collectItemZones(listData), clusterRegion)
	}
	return nil
}

func findRegionalReservationMismatches(listData []reservationListItem, clusterRegion, expected string) (bool, []string) {
	var foundInRegion bool
	var mismatched []string
	for _, item := range listData {
		if item.Zone == "" || (clusterRegion != "" && !strings.EqualFold(shell.ExtractRegion(path.Base(item.Zone)), clusterRegion)) {
			continue
		}
		foundInRegion = true
		var resMT string
		if rawMT := item.SpecificReservation.InstanceProperties.MachineType; rawMT != "" {
			resMT = path.Base(rawMT)
		}
		if resMT != "" && expected != "" && resMT == expected {
			return true, nil
		}
		if resMT != "" {
			mismatched = append(mismatched, resMT)
		}
	}
	return foundInRegion, mismatched
}

func collectItemZones(listData []reservationListItem) []string {
	var zones []string
	for _, item := range listData {
		if item.Zone != "" {
			zones = append(zones, path.Base(item.Zone))
		}
	}
	return zones
}

// resolveFallbackName returns a fallback reservation name from the URI parts.
func resolveFallbackName(parts []string) string {
	if len(parts) == 0 {
		return ""
	}
	// If it has reservationBlocks, the name is the one before it
	for i, part := range parts {
		if strings.EqualFold(part, "reservationBlocks") && i > 0 {
			return parts[i-1]
		}
	}
	// Fallback to last element, unless it's the collection name itself
	last := parts[len(parts)-1]
	if strings.EqualFold(last, "reservations") {
		return ""
	}
	return last
}

// parseReservationURI parses a GCE reservation resource URI or reservation path into its components.
// E.g.,
// - "my-res" -> Name: "my-res"
// - "projects/my-project/reservations/my-res" -> Project: "my-project", Name: "my-res"
// - "projects/my-project/zones/us-central1-a/reservations/my-res" -> Project: "my-project", Zone: "us-central1-a", Name: "my-res"
// - "https://www.googleapis.com/compute/v1/projects/my-project/zones/us-central1-a/reservations/my-res" -> Project: "my-project", Zone: "us-central1-a", Name: "my-res"
// - "projects/my-project/reservations/my-res/reservationBlocks/block-1/reservationSubBlocks/subblock-2" -> Project: "my-project", Name: "my-res", Block: "block-1", Subblock: "subblock-2"
func parseReservationURI(resName string) parsedReservation {
	resName = strings.TrimSuffix(strings.TrimSpace(resName), "/")
	if !strings.Contains(resName, "/") {
		return parsedReservation{Name: strings.ToLower(resName)}
	}

	name := k8s.ExtractURIPart(resName, "reservations")
	if name == "" {
		name = resolveFallbackName(strings.Split(resName, "/"))
	}
	subblock := k8s.ExtractURIPart(resName, "reservationsubblocks")
	if subblock == "" {
		subblock = k8s.ExtractURIPart(resName, "subblocks")
	}

	return parsedReservation{
		Project:  strings.ToLower(k8s.ExtractURIPart(resName, "projects")),
		Zone:     strings.ToLower(k8s.ExtractURIPart(resName, "zones")),
		Name:     strings.ToLower(name),
		Block:    strings.ToLower(k8s.ExtractURIPart(resName, "reservationblocks")),
		Subblock: strings.ToLower(subblock),
	}
}

func isSpecificGPUKey(key string) bool {
	return strings.HasPrefix(key, "nvidia-")
}

func isSpecificTPUKey(key string) bool {
	return strings.HasPrefix(key, "tpu-") || (len(key) > 3 && strings.HasPrefix(key, "tpu") && key[3] >= '0' && key[3] <= '9')
}

func isKnownGKEAccelerator(key string) bool {
	switch key {
	case "nvidia-tesla-t4", "nvidia-tesla-v100":
		return true
	}
	for _, val := range hardware.GetMachineMappings().MachineFamilyToLabelMap {
		if val == key {
			return true
		}
	}
	return false
}

func parseNAPLimits(autoscaling gkeClusterAutoscaling) map[string]int64 {
	limits := make(map[string]int64)
	for _, rl := range autoscaling.ResourceLimits {
		limits[rl.ResourceType] = rl.Maximum
	}

	for _, rl := range autoscaling.ResourceLimits {
		resName := rl.ResourceType
		maxVal := rl.Maximum
		if maxVal <= 0 {
			continue
		}
		if resName == "gpu" || strings.Contains(resName, "nvidia") {
			limits[k8s.ResourceNVIDIAGPU] = max(limits[k8s.ResourceNVIDIAGPU], maxVal)
		} else if strings.Contains(resName, "tpu") {
			limits[k8s.ResourceGoogleTPU] = max(limits[k8s.ResourceGoogleTPU], maxVal)
		}
	}
	return limits
}

func isNonAcceleratorResource(resName string) bool {
	switch resName {
	case "cpu", "memory", "gpu", "tpu", "pods", "storage", "ephemeral-storage":
		return true
	default:
		return false
	}
}

func resolveFlavorFromResource(resName string) (string, map[string]string, error) {
	var flavorName string
	var nodeLabels map[string]string

	switch {
	case resName == k8s.ResourceGoogleTPU:
		flavorName = "flavor-tpu-generic"
	case resName == k8s.ResourceNVIDIAGPU:
		flavorName = "flavor-nvidia-generic"
	case strings.HasPrefix(resName, "nvidia-"):
		flavorName = "flavor-" + resName
		nodeLabels = map[string]string{
			k8s.GKEAcceleratorLabel: resName,
		}
	case isSpecificTPUKey(resName):
		flavorName = "flavor-" + resName
		nodeLabels = map[string]string{
			k8s.GKETPUAcceleratorLabel: resName,
		}
	default:
		return "", nil, fmt.Errorf("unknown accelerator label %q", resName)
	}

	return flavorName, nodeLabels, nil
}

func (g *GKEOrchestrator) populateNAPFlavors(flavors map[string]flavorCapacity) error {
	if !g.napEnabled {
		return nil
	}
	if g.napLimits["cpu"] > 0 || g.napLimits["memory"] > 0 {
		if _, ok := flavors["flavor-default"]; !ok {
			flavors["flavor-default"] = flavorCapacity{}
		}
	}

	for resName, maxLimit := range g.napLimits {
		if maxLimit <= 0 {
			continue
		}
		if isNonAcceleratorResource(resName) {
			continue
		}

		flavorName, nodeLabels, err := resolveFlavorFromResource(resName)
		if err != nil {
			return err
		}

		if _, ok := flavors[flavorName]; !ok {
			flavors[flavorName] = flavorCapacity{
				NodeLabels: nodeLabels,
			}
		}
	}
	return nil
}

// resolveWorkloadPolicy resolves or auto-creates the GCE HIGH_THROUGHPUT workload policy
// required for multi-host TPU 7x and A4X Node Auto-Provisioning (NAP) to scale from 0.
// Resolution order:
//  1. Check existing node pools of the same machine type for an attached placement policy.
//  2. Check the regional resource policy cache or query GCE for a policy matching the topology.
//  3. If missing and not in dry-run mode, auto-create the canonical workload policy.
func (g *GKEOrchestrator) resolveWorkloadPolicy(machineType, topology, clusterLocation, projectID string, isDryRun bool) (string, error) {
	if topology == "" {
		return "", fmt.Errorf("cannot resolve workload policy for %s: topology is empty", machineType)
	}

	policy, err := g.findPolicyInClusterNodePools(machineType, topology, clusterLocation, projectID, isDryRun)
	if err != nil {
		return "", err
	}
	if policy != "" {
		return policy, nil
	}

	canonicalPolicyName := getCanonicalWorkloadPolicyName(machineType, topology)
	if policy := g.getCachedWorkloadPolicy(canonicalPolicyName, topology); policy != "" {
		return policy, nil
	}

	region, resolvedProjID := g.resolvePolicyRegionAndProject(clusterLocation, projectID)
	if region == "" || resolvedProjID == "" {
		if isDryRun {
			logging.Info("Dry-run: Could not determine cluster region or project. Assuming workload policy %q for topology %s. Ensure it exists in your target cluster's region.", canonicalPolicyName, topology)
		}
		return canonicalPolicyName, nil
	}

	if isDryRun {
		logging.Info("Dry-run: Assuming workload policy %q for topology %s. Ensure it exists before applying the manifest, or create it using:\n  gcloud compute resource-policies create workload-policy %s --region=%s --project=%s --type=HIGH_THROUGHPUT --accelerator-topology=%s", canonicalPolicyName, topology, canonicalPolicyName, region, resolvedProjID, topology)
		return canonicalPolicyName, nil
	}

	policy, err = g.discoverRegionalWorkloadPolicy(canonicalPolicyName, region, resolvedProjID, topology)
	if err != nil {
		if errors.Is(err, errResourcePolicyPermissionDenied) {
			logging.Warn("Permission denied reading workload policy %q in region %s. Assuming canonical policy name %q. If job fails to schedule, verify with an administrator that the policy exists in region %s.", canonicalPolicyName, region, canonicalPolicyName, region)
			return canonicalPolicyName, nil
		}
		return "", err
	}
	if policy != "" {
		return policy, nil
	}

	if err := g.createWorkloadPolicy(canonicalPolicyName, region, resolvedProjID, topology); err != nil {
		return "", err
	}

	return canonicalPolicyName, nil
}

// isStaticWorkloadPolicyMode checks whether the accelerator topology mode provides a
// static, pre-connected accelerator topology suitable for non-dynamic workloads.
// In GCE, standard static workload policies omit this field (defaulting to auto-connected)
// or explicitly specify "AUTO_CONNECT".
func isStaticWorkloadPolicyMode(mode string) bool {
	trimmed := strings.TrimSpace(mode)
	return trimmed == "" || strings.EqualFold(trimmed, "AUTO_CONNECT")
}

func isMatchingStaticWorkloadPolicy(p *gceWorkloadPolicy, topology string) bool {
	return p != nil && strings.EqualFold(p.Type, "HIGH_THROUGHPUT") && p.AcceleratorTopology == topology && isStaticWorkloadPolicyMode(p.AcceleratorTopologyMode)
}

func (g *GKEOrchestrator) getCachedWorkloadPolicy(canonicalPolicyName, topology string) string {
	if isMatchingStaticWorkloadPolicy(g.resourcePolicyCache[canonicalPolicyName].policy, topology) {
		return canonicalPolicyName
	}
	return ""
}

// findPolicyInClusterNodePools inspects the cluster's existing node pools for an active
// placement policy matching the requested machine type and topology. TPU node pools expose
// their topology directly; GPU node pools do not, so the node pool's attached policy is
// trusted since it is the only one its nodes can ever match.
// Non-static policies (such as dynamic slicing PROVISION_ONLY) and unverified policies on
// slicing-capable clusters are skipped for static workloads.
func (g *GKEOrchestrator) findPolicyInClusterNodePools(machineType, topology, clusterLocation, projectID string, isDryRun bool) (string, error) {
	isTPU := hardware.IsTPU(machineType)
	needModeCheck := isTPU && (g.hasSliceControllerAddon() || g.sliceAdmissionCheckDetected)
	region, resolvedProj := g.resolvePolicyRegionAndProject(clusterLocation, projectID)
	seenPolicies := make(map[string]bool)
	for _, np := range g.clusterDesc.NodePools {
		policy := candidateNodePoolPolicy(np, machineType, topology, isTPU)
		if policy == "" {
			continue
		}
		mode, verifiable, err := g.resolveNodePoolPolicyMode(nodePoolPolicyModeRequest{
			inlineMode:    np.PlacementPolicy.AcceleratorTopologyMode,
			policy:        policy,
			needModeCheck: needModeCheck,
			region:        region,
			projectID:     resolvedProj,
			isDryRun:      isDryRun,
			seenPolicies:  seenPolicies,
		})
		if err != nil {
			return "", err
		}
		if !verifiable || !isStaticWorkloadPolicyMode(mode) {
			continue // Skip non-static (e.g. PROVISION_ONLY) or unverified policies for static workloads
		}
		logging.Info("Discovered matching placement policy %q from existing node pool %q", policy, np.Name)
		return policy, nil
	}
	return "", nil
}

func candidateNodePoolPolicy(np gkeJobNodePool, machineType, topology string, isTPU bool) string {
	if !strings.EqualFold(np.Config.MachineType, machineType) || np.PlacementPolicy == nil || np.PlacementPolicy.PolicyName == "" {
		return ""
	}
	if isTPU && nodePoolTopology(np) != topology {
		return ""
	}
	return parseResourcePolicyURI(np.PlacementPolicy.PolicyName).Name
}

func nodePoolTopology(np gkeJobNodePool) string {
	if np.PlacementPolicy != nil {
		if topo := strings.TrimSpace(np.PlacementPolicy.TpuTopology); topo != "" {
			return topo
		}
	}
	if np.Config.Labels != nil {
		return strings.TrimSpace(np.Config.Labels[k8s.GKETPUTopologyLabel])
	}
	return ""
}

func logCachedUnverifiedPolicy(policy string, cachedErr error) {
	if cachedErr == nil {
		logging.Warn("Placement policy %q was not found; skipping it for static workload placement.", policy)
		return
	}
	logging.Warn("Skipping node pool placement policy %q for static workload because its topology mode could not be verified. Pass --placement-policy %s explicitly if this policy is for static workloads, or grant 'compute.resourcePolicies.get'.", policy, policy)
}

func (g *GKEOrchestrator) resolveNodePoolPolicyMode(req nodePoolPolicyModeRequest) (string, bool, error) {
	if req.inlineMode != "" {
		return req.inlineMode, true, nil
	}
	if entry, cached := g.resourcePolicyCache[req.policy]; cached {
		if entry.err == nil && entry.policy != nil {
			return entry.policy.AcceleratorTopologyMode, true, nil
		}
		if !req.seenPolicies[req.policy] {
			req.seenPolicies[req.policy] = true
			logCachedUnverifiedPolicy(req.policy, entry.err)
		}
		return "", false, nil
	}
	if !req.needModeCheck {
		return "", true, nil
	}
	if req.seenPolicies[req.policy] {
		return "", false, nil
	}
	req.seenPolicies[req.policy] = true
	return g.fetchNodePoolPolicyMode(req.policy, req.region, req.projectID, req.isDryRun)
}

func (g *GKEOrchestrator) fetchNodePoolPolicyMode(policy, region, projectID string, isDryRun bool) (string, bool, error) {
	if region == "" || projectID == "" {
		logging.Warn("Skipping node pool placement policy %q on slicing-capable cluster because region or project is unavailable to verify its topology mode.", policy)
		return "", false, nil
	}
	pol, err := g.describeResourcePolicyCached(policy, region, projectID)
	if err != nil {
		// Fail closed on live transient errors so we never attach an unverified policy; skip on 403/dry-run.
		if errors.Is(err, errResourcePolicyPermissionDenied) || isDryRun {
			logging.Warn("Could not verify placement policy %q topology mode on slicing-capable cluster (%v); skipping it for static workload placement. Pass --placement-policy %s explicitly if this policy is for static workloads, or grant 'compute.resourcePolicies.get'.", policy, err, policy)
			return "", false, nil
		}
		return "", false, fmt.Errorf("failed to verify compute resource policy %q for static workload placement: %w", policy, err)
	}
	if pol == nil {
		logging.Warn("Placement policy %q was not found in region %s; skipping it for static workload placement.", policy, region)
		return "", false, nil
	}
	return pol.AcceleratorTopologyMode, true, nil
}

// getCanonicalWorkloadPolicyName generates the deterministic GCE resource policy name for a
// machine type and topology. TPU 7x uses "tpu7x-<tensorcores>-<topology>-placement-policy";
// GPUs use "<shorthand>-<topology>-placement-policy" (e.g. "gb200-4-1x72-placement-policy").
func getCanonicalWorkloadPolicyName(machineType, topology string) string {
	if strings.Contains(strings.ToLower(machineType), "tpu7x") {
		chips := calculateChipsFromTopology(topology)
		tensorcores := chips * 2
		return fmt.Sprintf("tpu7x-%d-%s-placement-policy", tensorcores, topology)
	}
	// Sorted so the name is stable if several shorthands alias one machine type. Adding a
	// shorthand that sorts before an existing one (e.g. "a4x" before "gb200-4") renames the
	// canonical policy and makes NAP create a new one.
	shorthand := strings.ToLower(machineType)
	var matches []string
	for short, full := range hardware.GetMachineMappings().AcceleratorShorthandMap {
		if strings.EqualFold(full, machineType) {
			matches = append(matches, short)
		}
	}
	if len(matches) > 0 {
		slices.Sort(matches)
		shorthand = matches[0]
	}
	return fmt.Sprintf("%s-%s-placement-policy", shorthand, topology)
}

// resolvePolicyRegionAndProject determines the target GCP region and project ID
// from the cluster location, cluster description, or orchestrator state.
func (g *GKEOrchestrator) resolvePolicyRegionAndProject(clusterLocation, projectID string) (string, string) {
	region := ""
	if clusterLocation != "" {
		region = shell.ExtractRegion(clusterLocation)
	} else if len(g.clusterDesc.Locations) > 0 {
		region = shell.ExtractRegion(g.clusterDesc.Locations[0])
	} else if len(g.clusterZones) > 0 {
		region = shell.ExtractRegion(g.clusterZones[0])
	}
	if projectID == "" {
		projectID = g.projectID
	}
	return region, projectID
}

// discoverRegionalWorkloadPolicy searches for an existing HIGH_THROUGHPUT workload policy
// in the specified GCP region and project. It first checks for the canonical policy name,
// and if not found or incompatible, falls back to querying regional policies matching the topology.
// Only policies with static auto-connected topology modes (empty or AUTO_CONNECT) are matched.
func (g *GKEOrchestrator) discoverRegionalWorkloadPolicy(canonicalPolicyName, region, projectID, topology string) (string, error) {
	if errs := validation.IsDNS1123Label(region); len(errs) > 0 {
		return "", fmt.Errorf("invalid GCP region %q: %s", region, strings.Join(errs, "; "))
	}
	baseTopology := strings.TrimSuffix(topology, hardware.TwistedTopologySuffix)
	if !hardware.TopologyRegex.MatchString(baseTopology) {
		return "", fmt.Errorf("invalid accelerator topology %q", topology)
	}
	policy, err := g.describeResourcePolicyCached(canonicalPolicyName, region, projectID)
	if err != nil {
		return "", err
	}
	if policy != nil {
		if isMatchingStaticWorkloadPolicy(policy, topology) {
			logging.Info("Discovered existing workload policy %q in region %s", canonicalPolicyName, region)
			return canonicalPolicyName, nil
		}
		logging.Warn("Found policy %q in region %s, but its type (%q), mode (%q), or topology (%q) does not match expected (HIGH_THROUGHPUT, static auto-connected, %s). Skipping it.",
			canonicalPolicyName, region, policy.Type, policy.AcceleratorTopologyMode, policy.AcceleratorTopology, topology)
	}

	filter := fmt.Sprintf("region:( %s ) AND workloadPolicy.acceleratorTopology=%s AND workloadPolicy.type=HIGH_THROUGHPUT", region, topology)
	listRes := g.client.Executor.ExecuteCommandWithTimeout(shell.DefaultCloudAPITimeout, "gcloud", "compute", "resource-policies", "list", "--project="+projectID, "--filter="+filter, "--format=value(name,workloadPolicy.acceleratorTopologyMode)")
	if listRes.ExitCode != 0 || listRes.Err != nil {
		stderr := shell.CmdErrorText(listRes)
		if isPermissionDenied(stderr) {
			return "", fmt.Errorf("%w: %s", errResourcePolicyPermissionDenied, stderr)
		}
		return "", fmt.Errorf("failed to list workload policies in region %s: %s", region, strings.TrimSpace(stderr))
	}
	if name, mode, ok := firstStaticWorkloadPolicy(listRes.Stdout); ok {
		g.setResourcePolicyCache(name, resourcePolicyCacheEntry{policy: &gceWorkloadPolicy{
			AcceleratorTopology:     topology,
			AcceleratorTopologyMode: mode,
			Type:                    "HIGH_THROUGHPUT",
		}})
		logging.Info("Discovered matching workload policy %q for topology %s in region %s", name, topology, region)
		return name, nil
	}
	return "", nil
}

func firstStaticWorkloadPolicy(stdout string) (name, mode string, ok bool) {
	for line := range strings.SplitSeq(strings.TrimSpace(stdout), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		m := ""
		if len(fields) > 1 {
			m = fields[1]
		}
		if isStaticWorkloadPolicyMode(m) {
			return fields[0], m, true
		}
	}
	return "", "", false
}

// createWorkloadPolicy executes 'gcloud compute resource-policies create workload-policy'
// to provision a new HIGH_THROUGHPUT workload policy with the requested accelerator topology.
// Handles concurrent creation (HTTP 409 / already exists) gracefully.
func (g *GKEOrchestrator) createWorkloadPolicy(canonicalPolicyName, region, projectID, topology string) error {
	logging.Info("Workload policy for topology %s not found. Creating workload policy %q...", topology, canonicalPolicyName)
	createRes := g.client.Executor.ExecuteCommandWithTimeout(shell.DefaultCloudAPITimeout, "gcloud", "compute", "resource-policies", "create", "workload-policy", canonicalPolicyName, "--region="+region, "--project="+projectID, "--type=HIGH_THROUGHPUT", "--accelerator-topology="+topology)
	if createRes.ExitCode != 0 || createRes.Err != nil {
		stderr := shell.CmdErrorText(createRes)
		if isGCloudAlreadyExists(stderr) {
			if cached := g.resourcePolicyCache[canonicalPolicyName].policy; cached != nil && !isMatchingStaticWorkloadPolicy(cached, topology) {
				return fmt.Errorf("a resource policy named %q already exists in region %s with incompatible settings (type=%q, topology=%q, mode=%q); expected HIGH_THROUGHPUT, static auto-connected, and %s. Please remove or rename the existing policy, or specify an existing valid placement policy via --placement-policy",
					canonicalPolicyName, region, cached.Type, cached.AcceleratorTopology, cached.AcceleratorTopologyMode, topology)
			}
			logging.Info("Workload policy %q was concurrently created.", canonicalPolicyName)
		} else {
			return fmt.Errorf("failed to create required workload policy %q in region %s: %s\nRemediation: Ensure your GCP credentials have 'compute.resourcePolicies.create' permission (e.g. 'roles/compute.admin') or create the policy manually:\n  gcloud compute resource-policies create workload-policy %s --region=%s --project=%s --type=HIGH_THROUGHPUT --accelerator-topology=%s",
				canonicalPolicyName, region, stderr, canonicalPolicyName, region, projectID, topology)
		}
	} else {
		logging.Info("Successfully created workload policy %q in region %s", canonicalPolicyName, region)
	}

	g.setResourcePolicyCache(canonicalPolicyName, resourcePolicyCacheEntry{policy: &gceWorkloadPolicy{
		AcceleratorTopology: topology,
		Type:                "HIGH_THROUGHPUT",
	}})
	return nil
}
