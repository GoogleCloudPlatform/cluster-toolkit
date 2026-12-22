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
	"maps"
	"slices"
	"strings"

	"hpc-toolkit/pkg/hardware"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/k8s"
	"hpc-toolkit/pkg/shell"

	"gopkg.in/yaml.v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	clusterQueueManifestFile = "cluster-queue.yaml"
	localQueueManifestFile   = "local-queue.yaml"

	pathwaysCPUNominalQuota    = "999999"
	pathwaysMemoryNominalQuota = "999999T"
)

func (g *GKEOrchestrator) configureClusterEnvironment(job *orchestrator.JobDefinition) error {
	ns, err := g.client.CurrentNamespace(job.ClusterName, job.ClusterLocation, job.ProjectID)
	if err != nil {
		return err
	}

	if g.client.ClearQueueIfKueueDisabled(job) {
		return nil
	}

	explicitQueue := job.KueueQueueName != ""
	localQueue, discovered, err := g.client.ResolveKueueQueue(job.KueueQueueName, ns)
	if err != nil {
		if job.DryRunManifest == "" || explicitQueue {
			return err
		}
		logging.Info("Warning: Failed to auto-discover Kueue Queue Name: %v. Falling back to %s for dry-run.", err, k8s.DefaultLocalQueue)
		localQueue = k8s.DefaultLocalQueue
	}
	job.KueueQueueName = localQueue

	if job.DryRunManifest != "" {
		return nil
	}
	return g.ensureLocalQueueExists(localQueue, ns, discovered, explicitQueue)
}

func (g *GKEOrchestrator) formatAvailableLocalQueues(ns string) string {
	availableQueues, listErr := g.client.ListLocalQueues(ns)
	if listErr != nil {
		if !k8s.IsNotFoundOrNoMatchError(listErr) {
			logging.Warn("Could not list available LocalQueues in namespace %q: %v", ns, listErr)
		}
		return ""
	}
	if len(availableQueues) == 0 {
		return ""
	}
	return fmt.Sprintf(" Available LocalQueues in namespace '%s': %s.", ns, strings.Join(availableQueues, ", "))
}

func canAutoCreateDefaultQueues(clusterQueues []string) bool {
	return len(clusterQueues) == 0 || (len(clusterQueues) == 1 && clusterQueues[0] == k8s.DefaultClusterQueue)
}

func (g *GKEOrchestrator) ensureLocalQueueNonInteractive(localQueue, ns string, explicitQueue bool, availableStr string) error {
	if explicitQueue {
		return fmt.Errorf("LocalQueue %q does not exist in namespace %q and cannot prompt to create default queues in non-interactive mode (stdin and stdout must both be terminals).%s Specify an existing queue with --queue <name>, create the LocalQueue manually, or set %s=1 to submit without Kueue (the job is then not queued and Kueue quotas are not enforced)", localQueue, ns, availableStr, k8s.DisableKueueEnvVar)
	}
	clusterQueues, err := g.client.ListClusterQueues()
	if err != nil {
		if k8s.IsForbiddenError(err) {
			return fmt.Errorf("no LocalQueues exist in namespace %q and cluster permissions are restricted when checking existing ClusterQueues (403 Forbidden) in non-interactive mode (stdin and stdout must both be terminals). Ask your cluster administrator to create a LocalQueue in namespace %q, switch to a namespace with an existing LocalQueue via --gke-namespace <ns> (and --queue <name>), or set %s=1 to submit without Kueue (the job is then not queued and Kueue quotas are not enforced)", ns, ns, k8s.DisableKueueEnvVar)
		}
		return fmt.Errorf("no LocalQueues exist in namespace %q and failed to inspect ClusterQueues in non-interactive mode: %w", ns, err)
	}
	if canAutoCreateDefaultQueues(clusterQueues) {
		if len(clusterQueues) == 0 {
			if detected, reason := g.checkDynamicSlicingViaGKE(); detected {
				return fmt.Errorf("no LocalQueues exist in namespace %q and no ClusterQueues were found, but automatic default ClusterQueue creation is blocked because the cluster is set up for Dynamic-Slicing (%s) and requires custom topology and admission check configuration. Create the Dynamic-Slicing ClusterQueue and a LocalQueue in namespace %q manually, or set %s=1 to submit without Kueue (the job is then not queued and Kueue quotas are not enforced)", ns, reason, ns, k8s.DisableKueueEnvVar)
			}
			logging.Info("No ClusterQueues found; automatically creating default ClusterQueue and LocalQueue '%s' in namespace '%s' (non-interactive mode).", localQueue, ns)
		} else {
			logging.Info("Only default ClusterQueue '%s' found; automatically creating LocalQueue '%s' in namespace '%s' (non-interactive mode).", k8s.DefaultClusterQueue, localQueue, ns)
		}
		return g.createDefaultQueues(localQueue, ns)
	}
	return fmt.Errorf("no LocalQueues exist in namespace %q and existing ClusterQueues (%s) were found, so default queues cannot be created automatically in non-interactive mode (stdin and stdout must both be terminals). Create a LocalQueue in namespace %q targeting one of those ClusterQueues, switch to a namespace with an existing LocalQueue via --gke-namespace <ns> (and --queue <name>), or set %s=1 to submit without Kueue (the job is then not queued and Kueue quotas are not enforced)", ns, strings.Join(clusterQueues, ", "), ns, k8s.DisableKueueEnvVar)
}

// ensureLocalQueueExists verifies that the specified LocalQueue exists in the namespace, prompting to create it if missing.
func (g *GKEOrchestrator) ensureLocalQueueExists(localQueue, ns string, discovered, explicitQueue bool) error {
	if discovered {
		return nil
	}
	if explicitQueue {
		exists, err := g.client.CheckLocalQueueExists(localQueue, ns)
		if err != nil {
			return fmt.Errorf("failed to check if LocalQueue exists: %w", err)
		}
		if exists {
			return nil
		}
	}
	var availableStr string
	if explicitQueue {
		availableStr = g.formatAvailableLocalQueues(ns)
	}
	if !g.client.IsInteractive() {
		return g.ensureLocalQueueNonInteractive(localQueue, ns, explicitQueue, availableStr)
	}
	promptMsg := fmt.Sprintf("LocalQueue '%s' does not exist in namespace '%s'.%s Do you want gcluster to create default Kueue resources (ClusterQueue and LocalQueue) with calculated cluster capacity?", localQueue, ns, availableStr)
	if !shell.PromptYesNo(promptMsg) {
		return fmt.Errorf("LocalQueue '%s' does not exist in namespace '%s' and user declined to create default queues.%s Please create one manually or specify an existing queue using --queue flag", localQueue, ns, availableStr)
	}
	return g.createDefaultQueues(localQueue, ns)
}

// createDefaultQueues creates a LocalQueue in the target namespace and, if absent, a corresponding ClusterQueue (DefaultClusterQueue) and ResourceFlavors.
func (g *GKEOrchestrator) createDefaultQueues(localQueueName, ns string) error {
	cqName := k8s.DefaultClusterQueue
	cqExists, err := g.client.CheckClusterQueueExists(cqName)
	if err != nil {
		if k8s.IsForbiddenError(err) {
			return fmt.Errorf("LocalQueue '%s' does not exist in namespace '%s' and cluster permissions are restricted (403 Forbidden). Please ask your cluster administrator to create a LocalQueue in namespace '%s'", localQueueName, ns, ns)
		}
		return fmt.Errorf("failed to check if ClusterQueue %s exists: %w", cqName, err)
	}

	if !cqExists {
		logging.Info("Creating default ClusterQueue and LocalQueue...")
		if err := g.ensureResourceFlavors(); err != nil {
			return err
		}
		// Render and apply ClusterQueue only if it does not already exist
		clusterQueueBytes, err := g.renderClusterQueue(cqName)
		if err != nil {
			return fmt.Errorf("failed to render clusterqueue: %w", err)
		}
		if err := g.client.ApplyManifests(clusterQueueBytes, clusterQueueManifestFile, ""); err != nil {
			return k8s.WrapKueueApplyError("clusterqueue", k8s.KueueAPIVersion, err)
		}
	} else {
		logging.Info("ClusterQueue '%s' already exists. Skipping ClusterQueue and ResourceFlavor creation.", cqName)
	}

	// Render and apply LocalQueue
	localQueueBytes, err := g.client.RenderLocalQueueInNamespace(localQueueName, cqName, ns)
	if err != nil {
		return err
	}

	if err := g.client.ApplyManifests(localQueueBytes, localQueueManifestFile, ""); err != nil {
		return k8s.WrapKueueApplyError("localqueue", k8s.KueueAPIVersion, err)
	}

	g.client.SetLocalQueueClusterQueue(ns, localQueueName, cqName)
	logging.Info("Default queues created successfully.")
	return nil
}

// ensureClusterQueueCoverage checks if the parent ClusterQueue covers the required CPU and/or Memory
// quotas, updating it if empty on GKE, and returns the resolved ClusterQueue name and object when read.
func (g *GKEOrchestrator) ensureClusterQueueCoverage(localQueueName, ns string, needCPU, needMem bool) (string, *unstructured.Unstructured, error) {
	cqName, err := g.client.GetClusterQueueName(localQueueName, ns)
	if err != nil || cqName == "" {
		return "", nil, err
	}

	missingCPU, missingMem, isEmpty, cqObj, err := g.client.CheckClusterQueueCoverage(cqName, needCPU, needMem)
	if err != nil {
		return "", nil, err
	}

	if !missingCPU && !missingMem {
		if cqObj == nil {
			return "", nil, nil
		}
		logging.Info("Kueue ClusterQueue '%s' covers required resources.", cqName)
		return cqName, cqObj, nil
	}

	if isEmpty {
		if err := g.populateEmptyClusterQueue(cqName, needCPU, needMem); err != nil {
			return "", nil, err
		}
		return cqName, nil, nil
	}

	missingDesc := k8s.RequiredResourceLabel(missingCPU, missingMem)
	inspectCmd := k8s.KubectlCommandLine(g.client.KubeContext, "get", "clusterqueue", cqName, "-o", "yaml")
	return "", nil, fmt.Errorf("ClusterQueue '%s' is missing required resource coverage for %s; inspect it with '%s' and add %s to spec.resourceGroups[].coveredResources with flavor quotas", cqName, missingDesc, inspectCmd, missingDesc)
}

func (g *GKEOrchestrator) populateEmptyClusterQueue(cqName string, needCPU, needMem bool) error {
	if err := g.ensureClusterCapacity(); err != nil {
		return err
	}
	covered := g.calculateCoveredResources()
	missCPU, missMem := needCPU && !covered["cpu"], needMem && !covered["memory"]
	if missCPU || missMem {
		missingDesc := k8s.RequiredResourceLabel(missCPU, missMem)
		inspectCmd := k8s.KubectlCommandLine(g.client.KubeContext, "get", "clusterqueue", cqName, "-o", "yaml")
		return fmt.Errorf("ClusterQueue '%s' is empty and no eligible CPU/memory node pools or NAP limits were discovered to cover %s; inspect it with '%s' and configure spec.resourceGroups[].coveredResources manually", cqName, missingDesc, inspectCmd)
	}
	logging.Info("ClusterQueue '%s' is empty. Applying calculated capacity...", cqName)
	if err := g.ensureResourceFlavors(); err != nil {
		return fmt.Errorf("failed to ensure resource flavors for clusterqueue '%s': %w", cqName, err)
	}
	clusterQueueBytes, err := g.renderClusterQueue(cqName)
	if err != nil {
		return fmt.Errorf("failed to render clusterqueue with new capacity: %w", err)
	}
	if err := g.client.ApplyManifests(clusterQueueBytes, clusterQueueManifestFile, ""); err != nil {
		return k8s.WrapKueueApplyError("clusterqueue with new capacity", k8s.KueueAPIVersion, err)
	}
	return nil
}

func (g *GKEOrchestrator) checkDynamicSlicingBlocksKueue(clusterName string) error {
	if detected, reason := g.checkDynamicSlicingViaGKE(); detected {
		return fmt.Errorf("automatic Kueue installation/modification blocked: cluster %s is set up for Dynamic-Slicing (%s). Automatic installation or modification of Kueue could conflict with custom topology configurations. Please install Kueue and required CRDs manually", clusterName, reason)
	}
	return nil
}

// ensureResourceFlavors ensures that Kueue ResourceFlavors exist for all GKE cluster capacity flavors.
func (g *GKEOrchestrator) ensureResourceFlavors() error {
	logging.Info("Ensuring Kueue ResourceFlavors exist...")
	if err := g.ensureClusterCapacity(); err != nil {
		return err
	}
	kc, err := g.client.RequireKubeClient()
	if err != nil {
		return fmt.Errorf("failed to list resource flavors: %w", err)
	}
	items, err := g.client.ListResourceFlavorsCached(kc)
	existingFlavors := make(map[string]bool)
	if err != nil {
		switch {
		case k8s.IsForbiddenError(err):
			logging.Warn("Insufficient RBAC permissions to list resource flavors (403 Forbidden). Skipping ResourceFlavor verification and creation.")
			return nil
		case k8s.IsNotFoundOrNoMatchError(err):
			logging.Info("No ResourceFlavors found.")
		default:
			return fmt.Errorf("failed to list resource flavors: %w", err)
		}
	}

	for i := range items {
		if name := strings.TrimSpace(items[i].GetName()); name != "" {
			existingFlavors[name] = true
		}
	}

	names := slices.Sorted(maps.Keys(g.capacity))
	for _, name := range names {
		fc := g.capacity[name]
		if existingFlavors[name] {
			continue
		}
		logging.Info("Ensuring ResourceFlavor '%s'...", name)
		rfBytes, err := g.renderResourceFlavor(name, fc.NodeLabels)
		if err != nil {
			return fmt.Errorf("failed to render ResourceFlavor %s: %w", name, err)
		}
		err = g.client.ApplyManifests(rfBytes, fmt.Sprintf("resource-flavor-%s.yaml", name), "")
		g.client.InvalidateResourceFlavorsCache()
		if err != nil {
			return k8s.WrapKueueApplyError(fmt.Sprintf("ResourceFlavor %s", name), g.client.ResolvedKueueAPIVersion(), err)
		}
	}
	return nil
}

func (g *GKEOrchestrator) renderResourceFlavor(name string, nodeLabels map[string]string) ([]byte, error) {
	rfMap := map[string]interface{}{
		"apiVersion": k8s.KueueAPIGroup + "/" + g.client.ResolvedKueueAPIVersion(),
		"kind":       "ResourceFlavor",
		"metadata": map[string]interface{}{
			"name": name,
		},
	}
	if len(nodeLabels) > 0 {
		filteredLabels := make(map[string]string)
		// Omit instance-specific slice and topology labels to keep ResourceFlavor generic across TPU node pools.
		for k, v := range nodeLabels {
			if k != k8s.GKETPUTopologyLabel &&
				!strings.HasPrefix(k, tpuSliceLabelPrefix) &&
				!strings.HasPrefix(k, tpuPartitionLabelPrefix) {
				filteredLabels[k] = v
			}
		}
		if len(filteredLabels) > 0 {
			rfMap["spec"] = map[string]interface{}{
				"nodeLabels": filteredLabels,
			}
		}
	}
	return yaml.Marshal(rfMap)
}

func (g *GKEOrchestrator) installKueueResources(cqName, lqName string) error {
	logging.Info("Installing Kueue resources (ClusterQueue, LocalQueue)...")

	if err := g.ensureResourceFlavors(); err != nil {
		return err
	}

	if err := g.client.EnsurePriorityClassesInstalled(); err != nil {
		return err
	}

	// Install ClusterQueue
	clusterQueueBytes, err := g.renderClusterQueue(cqName)
	if err != nil {
		return err
	}
	if err := g.client.ApplyManifests(clusterQueueBytes, clusterQueueManifestFile, ""); err != nil {
		return err
	}

	// Install LocalQueue in target namespace (falling back to "default").
	targetNS := cmp.Or(strings.TrimSpace(g.client.Namespace), corev1.NamespaceDefault)
	localQueueBytes, err := g.client.RenderLocalQueueInNamespace(lqName, cqName, targetNS)
	if err != nil {
		return err
	}
	if err := g.client.ApplyManifests(localQueueBytes, localQueueManifestFile, ""); err != nil {
		return err
	}
	g.client.SetLocalQueueClusterQueue(targetNS, lqName, cqName)

	logging.Info("Kueue resources installed successfully.")
	return nil
}

func (g *GKEOrchestrator) isResourceActive(staticAmount int, napLimitKey string) bool {
	return staticAmount > 0 || (g.napEnabled && g.napLimits[napLimitKey] > 0)
}

func (g *GKEOrchestrator) isAccelActive(staticAmount int, napLimitKey, lowerFname, flavorSub string) bool {
	if staticAmount > 0 {
		return true
	}
	if !g.napEnabled || g.napLimits[napLimitKey] <= 0 {
		return false
	}
	if flavorSub == "tpu" {
		return isTPUFlavor(lowerFname)
	}
	if flavorSub == "nvidia" {
		return isGPUFlavor(lowerFname)
	}
	return strings.Contains(lowerFname, flavorSub)
}

func (g *GKEOrchestrator) calculateCoveredResources() map[string]bool {
	coveredMap := make(map[string]bool)

	fnames := slices.Sorted(maps.Keys(g.capacity))
	for _, fname := range fnames {
		fc := g.capacity[fname]
		lowerFname := strings.ToLower(fname)
		if g.isResourceActive(fc.CPUs, "cpu") {
			coveredMap["cpu"] = true
		}
		if g.isResourceActive(fc.MemoryGi, "memory") {
			coveredMap["memory"] = true
		}
		if !isPathwaysFlavorName(fname) {
			if g.isAccelActive(fc.GPUs, k8s.ResourceNVIDIAGPU, lowerFname, "nvidia") {
				coveredMap[k8s.ResourceNVIDIAGPU] = true
			}
			if g.isAccelActive(fc.TPUs, k8s.ResourceGoogleTPU, lowerFname, "tpu") {
				coveredMap[k8s.ResourceGoogleTPU] = true
			}
		}
	}
	return coveredMap
}

func isTPUFlavor(fname string) bool {
	cleanName := strings.TrimPrefix(fname, "flavor-")
	if strings.EqualFold(cleanName, "ct") {
		return false
	}
	return hardware.IsTPU(cleanName) || strings.Contains(strings.ToLower(fname), "tpu")
}

func isGPUFlavor(fname string) bool {
	return strings.Contains(strings.ToLower(fname), "nvidia")
}

func (g *GKEOrchestrator) getNAPNominalQuota(resName, fname string) (interface{}, bool) {
	// GKE NAP cannot auto-provision nodes into a static node-pool-pinned Pathways head flavor.
	if !g.napEnabled || isPathwaysFlavorName(fname) {
		return nil, false
	}
	lookupKey := resName
	if isAcceleratorResourceName(resName) {
		specificKey := strings.TrimPrefix(fname, "flavor-")
		if _, ok := g.napLimits[specificKey]; ok {
			lookupKey = specificKey
		}
	}
	limit, ok := g.napLimits[lookupKey]
	if !ok {
		return nil, false
	}
	if resName == k8s.ResourceGoogleTPU && !isTPUFlavor(fname) {
		return 0, true
	}
	if resName == k8s.ResourceNVIDIAGPU && !isGPUFlavor(fname) {
		return 0, true
	}
	if resName == "memory" {
		return fmt.Sprintf("%dG", limit), true
	}
	return limit, true
}

func getStaticNominalQuota(resName string, fc flavorCapacity) interface{} {
	switch resName {
	case "cpu":
		return fc.CPUs
	case "memory":
		return fmt.Sprintf("%dGi", fc.MemoryGi)
	case k8s.ResourceNVIDIAGPU:
		return fc.GPUs
	case k8s.ResourceGoogleTPU:
		return fc.TPUs
	default:
		return 0
	}
}

func (g *GKEOrchestrator) getNominalQuota(resName string, fc flavorCapacity, fname string) interface{} {
	if val, ok := g.getNAPNominalQuota(resName, fname); ok {
		return val
	}
	return getStaticNominalQuota(resName, fc)
}

func compareKueueFlavors(a, b string) int {
	if a == b {
		return 0
	}
	aPathways, bPathways := isPathwaysFlavorName(a), isPathwaysFlavorName(b)
	if aPathways != bPathways {
		if aPathways {
			return -1
		}
		return 1
	}
	return strings.Compare(a, b)
}

func hasPathwaysFlavor(flavors map[string]flavorCapacity) bool {
	for name := range flavors {
		if isPathwaysFlavorName(name) {
			return true
		}
	}
	return false
}

func (g *GKEOrchestrator) renderClusterQueue(name string) ([]byte, error) {
	coveredResourcesMap := g.calculateCoveredResources()

	var mainFlavors []map[string]interface{}
	// Order pathways-flavor before accelerator flavors so CPU-only Pathways head pods
	// match pathways-flavor first instead of TPU flavors with unconstrained CPU/Memory quotas.
	fnames := slices.SortedFunc(maps.Keys(g.capacity), compareKueueFlavors)

	for _, fname := range fnames {
		fc := g.capacity[fname]
		resources := g.buildFlavorResources(coveredResourcesMap, fc, fname)
		if len(resources) > 0 {
			mainFlavors = append(mainFlavors, map[string]interface{}{
				"name":      fname,
				"resources": resources,
			})
		}
	}

	var resourceGroups []map[string]interface{}
	if rg := buildResourceGroup(coveredResourcesMap, mainFlavors); rg != nil {
		resourceGroups = append(resourceGroups, rg)
	}

	cqMap := map[string]interface{}{
		"apiVersion": k8s.KueueAPIGroup + "/" + k8s.KueueAPIVersion,
		"kind":       "ClusterQueue",
		"metadata": map[string]interface{}{
			"name": name,
		},
		"spec": map[string]interface{}{
			"namespaceSelector": map[string]interface{}{},
			"queueingStrategy":  "BestEffortFIFO",
			"resourceGroups":    resourceGroups,
		},
	}
	return yaml.Marshal(cqMap)
}

func (g *GKEOrchestrator) buildFlavorResources(coveredMap map[string]bool, fc flavorCapacity, fname string) []map[string]interface{} {
	resList := slices.Sorted(maps.Keys(coveredMap))

	var resources []map[string]interface{}
	hasPathways := hasPathwaysFlavor(g.capacity)
	for _, resName := range resList {
		quota := g.getNominalQuota(resName, fc, fname)
		// For Pathways TPU flavors, set CPU and Memory nominal quotas to unconstrained values (999999)
		// so secondary resource limits do not block Pathways helper containers from co-scheduling with TPUs.
		if hasPathways && isTPUFlavor(fname) {
			switch resName {
			case "cpu":
				quota = pathwaysCPUNominalQuota
			case "memory":
				quota = pathwaysMemoryNominalQuota
			}
		}
		resources = append(resources, map[string]interface{}{
			"name":         resName,
			"nominalQuota": quota,
		})
	}
	return resources
}

func buildResourceGroup(coveredMap map[string]bool, flavors []map[string]interface{}) map[string]interface{} {
	if len(flavors) == 0 {
		return nil
	}
	coveredResources := slices.Sorted(maps.Keys(coveredMap))

	return map[string]interface{}{
		"coveredResources": coveredResources,
		"flavors":          flavors,
	}
}
