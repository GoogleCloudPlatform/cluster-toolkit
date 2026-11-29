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

// GKE cluster node-pool metadata preparation, Pathways head pool detection,
// and lazy/concurrent cluster capacity calculation for Kueue ResourceFlavor/ClusterQueue sizing.

package gke

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"hpc-toolkit/pkg/config"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/k8s"
)

const maxMachineCapConcurrency = 8

func normalizeNodePoolSA(sa string) string {
	sa = strings.TrimSpace(sa)
	if sa == "default" {
		return ""
	}
	return sa
}

func isCPUOnlyNodePool(np gkeJobNodePool) bool {
	return len(np.Config.Accelerators) == 0 &&
		!config.IsTPU(np.Config.MachineType) &&
		!config.IsKnownAccelerator(np.Config.MachineType)
}

// prepareClusterMetadata populates pure in-memory cluster metadata (Pathways head pool,
// threads-per-core, node-pool service accounts, and known accelerator mappings) without making
// GCE Compute API calls. Full cluster capacity calculation runs lazily via ensureClusterCapacity
// only when Kueue queue/flavor sizing or unknown integrated accelerator resolution requires it.
func (g *GKEOrchestrator) prepareClusterMetadata(job *orchestrator.JobDefinition) error {
	g.resolvedHeadNodePool = ""
	g.capacity = ClusterCapacity{}
	g.capacityResolved = false
	g.capacityLocation = job.ClusterLocation
	g.machineTypeToThreadsPerCore = make(map[string]string)
	g.acceleratorToMachineType = make(map[string]string)
	g.nodePoolSAs = nil

	if job.IsPathwaysJob {
		if err := g.resolveAndValidatePathwaysHeadPool(job); err != nil {
			return err
		}
	}

	for _, np := range g.clusterDesc.NodePools {
		if isSystemPool(np) {
			continue
		}
		if np.Config.AdvancedMachineFeatures != nil {
			g.machineTypeToThreadsPerCore[np.Config.MachineType] = np.Config.AdvancedMachineFeatures.ThreadsPerCore
		}
		if sa := normalizeNodePoolSA(np.Config.ServiceAccount); sa != "" {
			g.nodePoolSAs = append(g.nodePoolSAs, sa)
		}
		if g.getNodeCount(np) > 0 && strings.TrimSpace(np.Config.MachineType) != "" {
			g.recordPoolAccelerators(np)
		}
	}
	return nil
}

func (g *GKEOrchestrator) recordPoolAccelerators(np gkeJobNodePool) {
	if len(np.Config.Accelerators) > 0 {
		for _, acc := range np.Config.Accelerators {
			g.acceleratorToMachineType[strings.ToLower(acc.AcceleratorType)] = np.Config.MachineType
		}
		return
	}
	if label := g.GenerateGKENodeSelectorLabel(np.Config.MachineType); label != "" && !strings.EqualFold(label, np.Config.MachineType) {
		g.acceleratorToMachineType[strings.ToLower(label)] = np.Config.MachineType
	}
}

func (g *GKEOrchestrator) resolveAndValidatePathwaysHeadPool(job *orchestrator.JobDefinition) error {
	if job.Pathways.HeadNodePool != "" {
		g.resolvedHeadNodePool = job.Pathways.HeadNodePool
	} else {
		g.resolvedHeadNodePool = g.autoDetectCPUNodePool()
	}
	if g.resolvedHeadNodePool == "" {
		return fmt.Errorf("failed to auto-detect a suitable CPU node pool (expected 'cpu-np' or 'pathways-np') for Pathways head job. You can explicitly specify your head node pool name using the --pathways-head-np flag")
	}
	if err := g.validatePathwaysHeadNodePool(g.resolvedHeadNodePool, job.ClusterName); err != nil {
		return err
	}
	job.Pathways.HeadNodePool = g.resolvedHeadNodePool
	return nil
}

// ensureClusterCapacity computes g.capacity lazily at most once per submission.
func (g *GKEOrchestrator) ensureClusterCapacity(location string) error {
	if g.capacityResolved {
		return nil
	}
	if len(g.capacity.Flavors) > 0 {
		g.capacityResolved = true
		return nil
	}
	if len(g.clusterDesc.NodePools) == 0 && !g.napEnabled {
		g.capacityResolved = true
		return nil
	}
	loc := cmp.Or(strings.TrimSpace(location), g.capacityLocation)
	capacity, nodePoolSAs, err := g.calculateClusterCapacity(g.clusterDesc, loc)
	if err != nil {
		return err
	}
	g.capacity = capacity
	g.nodePoolSAs = nodePoolSAs
	g.capacityResolved = true
	logging.Info("Calculated cluster capacity: %+v", g.capacity)
	return nil
}

func (g *GKEOrchestrator) autoDetectCPUNodePool() string {
	var fallback string
	for _, np := range g.clusterDesc.NodePools {
		if g.isCandidatePathwaysHeadPool(np) {
			if g.getNodeCount(np) > 0 {
				return np.Name
			}
			if fallback == "" {
				fallback = np.Name
			}
		}
	}
	return fallback
}

func (g *GKEOrchestrator) validatePathwaysHeadNodePool(poolName, clusterName string) error {
	if len(g.clusterDesc.NodePools) == 0 {
		return nil
	}
	var availablePools []string
	for _, np := range g.clusterDesc.NodePools {
		if isSystemPool(np) {
			if np.Name == poolName {
				return fmt.Errorf("the Pathways head node pool '%s' in cluster '%s' is a GKE system node pool. Specify a non-system CPU node pool using --pathways-head-np", poolName, clusterName)
			}
			continue
		}
		if isCPUOnlyNodePool(np) && g.getNodeCount(np) > 0 {
			availablePools = append(availablePools, np.Name)
		}
		if np.Name == poolName {
			return g.validateMatchedHeadPool(np, poolName, clusterName)
		}
	}
	if len(availablePools) > 0 {
		return fmt.Errorf("the Pathways head node pool '%s' not found in cluster '%s' (available node pools: %s). Specify an existing CPU node pool using --pathways-head-np", poolName, clusterName, strings.Join(availablePools, ", "))
	}
	return fmt.Errorf("the Pathways head node pool '%s' not found in cluster '%s'. Specify an existing CPU node pool using --pathways-head-np", poolName, clusterName)
}

func (g *GKEOrchestrator) validateMatchedHeadPool(np gkeJobNodePool, poolName, clusterName string) error {
	if !isCPUOnlyNodePool(np) {
		return fmt.Errorf("the Pathways head node pool '%s' in cluster '%s' is not a CPU node pool. The Pathways head pod must run on a CPU-only node pool", poolName, clusterName)
	}
	if g.getNodeCount(np) == 0 {
		return fmt.Errorf("the Pathways head node pool '%s' in cluster '%s' has 0 nodes and autoscaling is disabled (or max node count is 0), so the Pathways head pod cannot be scheduled. Enable autoscaling or resize node pool '%s', or specify a different node pool with --pathways-head-np", poolName, clusterName, poolName)
	}
	return nil
}

func isSystemPool(np gkeJobNodePool) bool {
	return slices.ContainsFunc(np.Config.Taints, func(t gkeTaint) bool {
		return t.Key == k8s.GKESystemTaintKey && t.Value == "true"
	})
}

func (g *GKEOrchestrator) prefetchPoolMachineCapabilities(clusterDesc gkeCluster, location string) map[string]error {
	seen := make(map[string]struct{})
	var unique []string
	for _, np := range clusterDesc.NodePools {
		if isSystemPool(np) || g.getNodeCount(np) == 0 {
			continue
		}
		mt := strings.TrimSpace(np.Config.MachineType)
		if mt == "" {
			continue
		}
		if _, ok := seen[mt]; !ok {
			seen[mt] = struct{}{}
			unique = append(unique, mt)
		}
	}
	if len(unique) <= 1 {
		return nil
	}
	discoveredZones := make([]string, len(unique))
	errs := make([]error, len(unique))
	sem := make(chan struct{}, maxMachineCapConcurrency)
	var wg sync.WaitGroup
	for i, mt := range unique {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			_, discoveredZones[i], errs[i] = g.fetchMachineCapabilitiesQuiet(mt, location)
		})
	}
	wg.Wait()

	var failed map[string]error
	for i, mt := range unique {
		if discoveredZones[i] != "" {
			logging.Info("Discovered machine capabilities for %s in zone %s", mt, discoveredZones[i])
		}
		if errs[i] != nil {
			if failed == nil {
				failed = make(map[string]error)
			}
			failed[mt] = errs[i]
		}
	}
	return failed
}

func (g *GKEOrchestrator) calculateClusterCapacity(clusterDesc gkeCluster, location string) (ClusterCapacity, []string, error) {
	prefetchErrs := g.prefetchPoolMachineCapabilities(clusterDesc, location)

	newTPC := make(map[string]string)
	newAccel := maps.Clone(g.acceleratorToMachineType)
	if newAccel == nil {
		newAccel = make(map[string]string)
	}

	var totalCPUs, totalMemoryMb, totalGPUs, totalTPUs int
	var nodePoolSAs []string
	flavors := make(map[string]FlavorCapacity)

	for _, np := range clusterDesc.NodePools {
		if isSystemPool(np) {
			continue
		}
		if np.Config.AdvancedMachineFeatures != nil {
			newTPC[np.Config.MachineType] = np.Config.AdvancedMachineFeatures.ThreadsPerCore
		}
		cpus, memMb, gpus, tpus, flavor, nodeLabels, sa, err := g.processNodePoolCapacity(np, location, prefetchErrs, newAccel)
		if err != nil {
			return ClusterCapacity{}, nil, fmt.Errorf("failed to determine capacity for node pool '%s': %w; this may cause job scheduling to fail due to inaccurate cluster capacity calculations—verify that the cluster is accessible and that you have correct permissions", np.Name, err)
		}
		totalCPUs += cpus
		totalMemoryMb += memMb
		totalGPUs += gpus
		totalTPUs += tpus
		if sa != "" {
			nodePoolSAs = append(nodePoolSAs, sa)
		}
		if cpus > 0 || memMb > 0 || gpus > 0 || tpus > 0 {
			accumulateFlavorCapacity(flavors, flavor, cpus, memMb, gpus, tpus, nodeLabels)
		}
	}

	if err := g.populateNAPFlavors(flavors); err != nil {
		return ClusterCapacity{}, nil, fmt.Errorf("failed to populate GKE Node Auto-Provisioning (NAP) flavors: %w", err)
	}

	g.machineTypeToThreadsPerCore = newTPC
	g.acceleratorToMachineType = newAccel
	return ClusterCapacity{
		CPUs:     totalCPUs,
		MemoryGi: totalMemoryMb / 1024,
		GPUs:     totalGPUs,
		TPUs:     totalTPUs,
		Flavors:  flavors,
	}, nodePoolSAs, nil
}

func accumulateFlavorCapacity(flavors map[string]FlavorCapacity, flavor string, cpus, memMb, gpus, tpus int, nodeLabels map[string]string) {
	fc := flavors[flavor]
	fc.CPUs += cpus
	fc.MemoryGi += memMb / 1024
	fc.GPUs += gpus
	fc.TPUs += tpus
	if len(nodeLabels) > 0 {
		fc.NodeLabels = nodeLabels
	}
	flavors[flavor] = fc
}

func (g *GKEOrchestrator) processNodePoolCapacity(np gkeJobNodePool, location string, prefetchErrs map[string]error, accelMap map[string]string) (cpus, memMb, gpus, tpus int, flavor string, nodeLabels map[string]string, sa string, err error) {
	sa = normalizeNodePoolSA(np.Config.ServiceAccount)

	nodeCount := g.getNodeCount(np)
	nodeLabels = make(map[string]string)
	mt := strings.TrimSpace(np.Config.MachineType)

	if nodeCount == 0 || mt == "" {
		return 0, 0, 0, 0, "flavor-default", nodeLabels, sa, nil
	}
	if prefetchErr := prefetchErrs[mt]; prefetchErr != nil {
		return 0, 0, 0, 0, "flavor-default", nodeLabels, sa, prefetchErr
	}

	cap, err := g.FetchMachineCapabilities(mt, location)
	if err != nil {
		return 0, 0, 0, 0, "flavor-default", nodeLabels, sa, err
	}

	poolTPC := ""
	if np.Config.AdvancedMachineFeatures != nil {
		poolTPC = np.Config.AdvancedMachineFeatures.ThreadsPerCore
	}
	cpus = g.getEffectiveCPUsForThreadsPerCore(mt, cap.GuestCpus, poolTPC) * nodeCount
	memMb = cap.MemoryMb * nodeCount

	flavor = "flavor-default"
	if np.Name == g.resolvedHeadNodePool {
		flavor = "pathways-flavor"
	}

	accGpus, accTpus, accFlavor, accLabels, err := resolveAccelerators(np, cap, nodeCount, accelMap)
	if err != nil {
		return 0, 0, 0, 0, "flavor-default", nodeLabels, sa, err
	}

	gpus = accGpus
	tpus = accTpus
	nodeLabels = accLabels
	if accFlavor != "flavor-default" {
		flavor = accFlavor
	}

	if flavor == "pathways-flavor" {
		nodeLabels[k8s.GKENodePoolLabel] = np.Name
	}

	return cpus, memMb, gpus, tpus, flavor, nodeLabels, sa, nil
}

func resolveAccelerators(np gkeJobNodePool, cap MachineTypeCap, nodeCount int, accelMap map[string]string) (gpus, tpus int, flavor string, nodeLabels map[string]string, err error) {
	if len(np.Config.Accelerators) > 0 {
		gpus, tpus, flavor, nodeLabels, err = processAccelerators(np.Config.Accelerators, nodeCount)
		if err != nil {
			return 0, 0, "flavor-default", nil, fmt.Errorf("in node pool %s: %w", np.Name, err)
		}
		for _, acc := range np.Config.Accelerators {
			if accelMap != nil {
				accelMap[strings.ToLower(acc.AcceleratorType)] = np.Config.MachineType
			}
		}
		return gpus, tpus, flavor, nodeLabels, nil
	}
	if len(cap.Accelerators) > 0 {
		acc := cap.Accelerators[0]
		nodeLabels = make(map[string]string)
		gpus, tpus, flavor = applyAcceleratorCapacity(acc.Type, acc.Count, nodeCount, nodeLabels, true)
		if accelMap != nil {
			accelMap[strings.ToLower(acc.Type)] = np.Config.MachineType
		}
		return gpus, tpus, flavor, nodeLabels, nil
	}
	return 0, 0, "flavor-default", make(map[string]string), nil
}

func applyAcceleratorCapacity(accType string, count, nodeCount int, nodeLabels map[string]string, defaultGPU bool) (gpus, tpus int, flavor string) {
	lower := strings.ToLower(accType)
	if strings.Contains(lower, "tpu") {
		nodeLabels[k8s.GKETPUAcceleratorLabel] = accType
		return 0, count * nodeCount, "flavor-" + lower
	}
	if defaultGPU || strings.Contains(lower, "nvidia") || strings.Contains(lower, "gpu") {
		nodeLabels[k8s.GKEAcceleratorLabel] = accType
		return count * nodeCount, 0, "flavor-" + lower
	}
	return 0, 0, "flavor-default"
}

func (g *GKEOrchestrator) getNodeCount(np gkeJobNodePool) int {
	locs := np.Locations
	if len(locs) == 0 {
		locs = g.clusterZones
	}
	numZones := max(len(locs), 1)

	nodeCount := np.InitialNodeCount * numZones
	if np.Autoscaling.Enabled {
		var maxNodes int
		if np.Autoscaling.TotalMaxNodeCount > 0 {
			maxNodes = np.Autoscaling.TotalMaxNodeCount
		} else {
			maxNodes = np.Autoscaling.MaxNodeCount * numZones
		}

		if maxNodes > nodeCount {
			nodeCount = maxNodes
		}
	}
	return nodeCount
}

func processAccelerators(accelerators []gkeAccelerator, nodeCount int) (gpus, tpus int, flavor string, nodeLabels map[string]string, err error) {
	nodeLabels = make(map[string]string)
	flavor = "flavor-default"

	for _, acc := range accelerators {
		count64, err := acc.AcceleratorCount.Int64()
		if err != nil {
			return 0, 0, "flavor-default", nodeLabels, fmt.Errorf("invalid acceleratorCount %q: %w", acc.AcceleratorCount, err)
		}
		accGpus, accTpus, accFlavor := applyAcceleratorCapacity(acc.AcceleratorType, int(count64), nodeCount, nodeLabels, false)
		gpus += accGpus
		tpus += accTpus
		if accFlavor != "flavor-default" {
			flavor = accFlavor
		}
	}
	return gpus, tpus, flavor, nodeLabels, nil
}
