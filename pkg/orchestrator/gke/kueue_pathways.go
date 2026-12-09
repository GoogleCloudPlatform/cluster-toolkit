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
	"fmt"
	"slices"
	"strings"

	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator/k8s"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8syaml "sigs.k8s.io/yaml"
)

const (
	pathwaysFlavorName               = "pathways-flavor"
	pathwaysFlavorDefaultCPUQuota    = 480
	pathwaysFlavorDefaultMemoryQuota = "2000G"
	pathwaysCQReplaceMaxAttempts     = 3
)

func isPathwaysFlavorName(name string) bool {
	return name == pathwaysFlavorName || strings.HasPrefix(name, pathwaysFlavorName+"-")
}

// ensurePathwaysFlavorAlignment ensures that the ClusterQueue bound to localQueueName has a
// non-accelerator ResourceFlavor before any TPU/GPU flavor that matches g.resolvedHeadNodePool.
func (g *GKEOrchestrator) ensurePathwaysFlavorAlignment(localQueueName, ns string) error {
	if g.resolvedHeadNodePool == "" {
		return nil
	}
	cqName, err := g.getClusterQueueName(localQueueName, ns)
	if err != nil || cqName == "" {
		return err
	}
	return g.ensurePathwaysFlavorAlignmentForCQ(cqName, nil)
}

func (g *GKEOrchestrator) ensurePathwaysFlavorAlignmentForCQ(cqName string, cqObj *unstructured.Unstructured) error {
	if g.resolvedHeadNodePool == "" || cqName == "" {
		return nil
	}
	var lastErr error
	for attempt := range pathwaysCQReplaceMaxAttempts {
		var obj *unstructured.Unstructured
		if attempt == 0 {
			obj = cqObj
		} else {
			// Refresh cached ResourceFlavors and fetch the latest ClusterQueue resourceVersion on 409 retry.
			g.invalidateResourceFlavorsCache()
		}
		err := g.alignPathwaysFlavorOnce(cqName, obj)
		if err == nil {
			return nil
		}
		lastErr = err
		if !k8s.IsKubectlConflictError(err) {
			return err
		}
		logging.Info("ClusterQueue %q changed concurrently (attempt %d/%d); retrying Pathways flavor alignment...", cqName, attempt+1, pathwaysCQReplaceMaxAttempts)
	}
	return lastErr
}

func (g *GKEOrchestrator) alignPathwaysFlavorOnce(cqName string, cqObj *unstructured.Unstructured) error {
	cq, cqFound, err := g.loadKueueClusterQueue(cqName, cqObj)
	if err != nil || !cqFound {
		return err
	}

	kc, err := g.client.RequireKubeClient()
	if err != nil {
		return fmt.Errorf("failed to list resourceflavors: %w", err)
	}
	rfLabels, forbidden, err := g.fetchResourceFlavorLabels(kc)
	if err != nil {
		return err
	}
	if forbidden {
		logging.Warn("Insufficient RBAC permissions to list ResourceFlavors (403 Forbidden). Skipping Pathways flavor alignment.")
		return nil
	}

	cpuGroups := findCPUResourceGroups(cq, rfLabels)
	if len(cpuGroups) == 0 {
		return nil
	}

	hasUnaligned := slices.ContainsFunc(cpuGroups, func(grp cpuResourceGroupMatch) bool {
		return !hasMatchingPreAcceleratorFlavor(grp, rfLabels, g.resolvedHeadNodePool)
	})
	if !hasUnaligned {
		return nil
	}
	// Kueue rejects a flavor name that appears in more than one resourceGroup.
	if len(cpuGroups) > 1 {
		inspectCmd := k8s.KubectlCommandLine(g.client.KubeContext, "get", "clusterqueue", cqName, "-o", "yaml")
		return fmt.Errorf("ClusterQueue %q splits cpu and memory across separate resourceGroups, so gcluster cannot add a single flavor for Pathways head node pool %q; inspect it with '%s' and either combine cpu and memory into one resourceGroup with a ResourceFlavor matching %s=%s or add distinct ResourceFlavors to each resourceGroup before any accelerator flavor", cqName, g.resolvedHeadNodePool, inspectCmd, nodePoolLabel, g.resolvedHeadNodePool)
	}

	targetFlavor, err := g.resolveTargetPathwaysFlavor(rfLabels)
	if err != nil {
		return err
	}
	return g.applyPathwaysFlavorToClusterQueue(cqName, cq, cpuGroups[0], targetFlavor)
}

func (g *GKEOrchestrator) loadKueueClusterQueue(cqName string, cqObj *unstructured.Unstructured) (map[string]any, bool, error) {
	if cqObj != nil && cqObj.Object != nil {
		return cqObj.DeepCopy().Object, true, nil
	}
	kc, err := g.client.RequireKubeClient()
	if err != nil {
		return nil, false, fmt.Errorf("failed to get clusterqueue %s: %w", cqName, err)
	}
	obj, err := g.getKueueResource(kc, "clusterqueues", "", cqName)
	if err != nil {
		if k8s.IsForbiddenError(err) {
			logging.Warn("Insufficient RBAC permissions to read ClusterQueue %q (403 Forbidden). Skipping Pathways flavor alignment.", cqName)
			return nil, false, nil
		}
		if k8s.IsNotFoundOrNoMatchError(err) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("failed to get clusterqueue %s: %w", cqName, err)
	}
	if obj == nil || obj.Object == nil {
		return nil, false, nil
	}
	return obj.DeepCopy().Object, true, nil
}

// fetchResourceFlavorLabels returns each ResourceFlavor's spec.nodeLabels map via the session-cached
// ResourceFlavor list. Callers own warning behavior on RBAC 403 (forbidden == true).
func (g *GKEOrchestrator) fetchResourceFlavorLabels(kc k8s.KubeClient) (map[string]map[string]string, bool, error) {
	items, err := g.listResourceFlavorsCached(kc)
	if err != nil {
		if k8s.IsForbiddenError(err) {
			return nil, true, nil
		}
		return nil, false, fmt.Errorf("failed to list resourceflavors: %w", err)
	}

	labelsByFlavor := make(map[string]map[string]string, len(items))
	for _, item := range items {
		name := item.GetName()
		if name == "" {
			continue
		}
		labels, _, _ := unstructured.NestedStringMap(item.Object, "spec", "nodeLabels")
		if labels == nil {
			labels = map[string]string{}
		}
		labelsByFlavor[name] = labels
	}
	return labelsByFlavor, false, nil
}

// pathwaysFlavorNodePools returns CPU node pools pinned by pathways-flavor* ResourceFlavors.
// Best-effort and backed by the session ResourceFlavor cache so non-Pathways CPU jobs avoid
// incompatible or deleted custom head pools without adding redundant API calls.
func (g *GKEOrchestrator) pathwaysFlavorNodePools() map[string]bool {
	kc := g.client.UsableKubeClient()
	if kc == nil {
		return nil
	}
	rfLabels, forbidden, err := g.fetchResourceFlavorLabels(kc)
	if forbidden {
		return nil
	}
	if err != nil {
		if !k8s.IsNotFoundOrNoMatchError(err) {
			logging.Warn("Unable to list Kueue ResourceFlavors for CPU head-pool avoidance: %v", err)
		}
		return nil
	}
	pools := make(map[string]bool)
	for fname, labels := range rfLabels {
		if !isPathwaysFlavorName(fname) {
			continue
		}
		if pool := strings.TrimSpace(labels[nodePoolLabel]); pool != "" {
			pools[pool] = true
		}
	}
	return pools
}

func findCPUResourceGroups(cq map[string]any, rfLabels map[string]map[string]string) []cpuResourceGroupMatch {
	spec, _ := cq["spec"].(map[string]any)
	rgList, _ := spec["resourceGroups"].([]any)
	var matches []cpuResourceGroupMatch
	for _, rgItem := range rgList {
		rg, ok := rgItem.(map[string]any)
		if !ok || !coversCPUOrMemory(rg) {
			continue
		}
		flavors, _ := rg["flavors"].([]any)
		if len(flavors) == 0 {
			continue
		}
		firstAccelIdx := len(flavors)
		for i, fItem := range flavors {
			fMap, ok := fItem.(map[string]any)
			if !ok {
				continue
			}
			fname, _ := fMap["name"].(string)
			if isAcceleratorFlavorEntry(fname, fMap, rfLabels[fname]) {
				firstAccelIdx = i
				break
			}
		}
		matches = append(matches, cpuResourceGroupMatch{
			rg:            rg,
			flavors:       flavors,
			firstAccelIdx: firstAccelIdx,
		})
	}
	return matches
}

func coversCPUOrMemory(rg map[string]any) bool {
	covered, _, _ := unstructured.NestedStringSlice(rg, "coveredResources")
	return slices.Contains(covered, "cpu") || slices.Contains(covered, "memory")
}

func isAcceleratorResourceName(resName string) bool {
	return resName == "google.com/tpu" || resName == "nvidia.com/gpu"
}

func isNonZeroQuota(quota any) bool {
	if quota == nil {
		return false
	}
	s := strings.TrimSpace(fmt.Sprint(quota))
	if s == "" {
		return false
	}
	if q, err := resource.ParseQuantity(s); err == nil {
		return !q.IsZero()
	}
	return s != "0"
}

func isAcceleratorFlavorEntry(fname string, fMap map[string]any, nodeLabels map[string]string) bool {
	if _, ok := nodeLabels[k8s.GKETPUAcceleratorLabel]; ok {
		return true
	}
	if _, ok := nodeLabels[k8s.GKEAcceleratorLabel]; ok {
		return true
	}
	resources, _ := fMap["resources"].([]any)
	for _, rItem := range resources {
		rMap, ok := rItem.(map[string]any)
		if !ok {
			continue
		}
		rName, _ := rMap["name"].(string)
		if isAcceleratorResourceName(rName) && isNonZeroQuota(rMap["nominalQuota"]) {
			return true
		}
	}
	if isPathwaysFlavorName(fname) {
		return false
	}
	return isTPUFlavor(fname) || isGPUFlavor(fname)
}

func groupHasNodePoolLabelKey(flavors []any, rfLabels map[string]map[string]string) bool {
	return slices.ContainsFunc(flavors, func(fItem any) bool {
		fMap, ok := fItem.(map[string]any)
		if !ok {
			return false
		}
		fname, _ := fMap["name"].(string)
		_, has := rfLabels[fname][nodePoolLabel]
		return has
	})
}

func hasMatchingPreAcceleratorFlavor(group cpuResourceGroupMatch, rfLabels map[string]map[string]string, targetPool string) bool {
	groupHasNodePoolKey := groupHasNodePoolLabelKey(group.flavors, rfLabels)
	for _, fItem := range group.flavors[:group.firstAccelIdx] {
		fMap, ok := fItem.(map[string]any)
		if !ok {
			continue
		}
		fname, _ := fMap["name"].(string)
		labels, exists := rfLabels[fname]
		if !exists {
			continue
		}
		if labels[nodePoolLabel] == targetPool || (len(labels) == 0 && !groupHasNodePoolKey) {
			return true
		}
	}
	return false
}

func (g *GKEOrchestrator) resolveTargetPathwaysFlavor(rfLabels map[string]map[string]string) (string, error) {
	existingLabels, exists := rfLabels[pathwaysFlavorName]
	if !exists {
		logging.Info("Creating Kueue ResourceFlavor '%s' for node pool %q...", pathwaysFlavorName, g.resolvedHeadNodePool)
		if err := g.ensureNodePoolResourceFlavor(pathwaysFlavorName, "", g.resolvedHeadNodePool, false); err != nil {
			return "", err
		}
		return pathwaysFlavorName, nil
	}

	existingPool := existingLabels[nodePoolLabel]
	if existingPool == g.resolvedHeadNodePool {
		return pathwaysFlavorName, nil
	}

	// Only overwrite 'pathways-flavor' in place when node pool inventory is populated and confirms existingPool is gone.
	poolGone := existingPool != "" && len(g.clusterDesc.NodePools) > 0 &&
		!slices.ContainsFunc(g.clusterDesc.NodePools, func(np gkeJobNodePool) bool { return np.Name == existingPool })
	if poolGone {
		logging.Info("Updating Kueue ResourceFlavor '%s' from stale node pool %q to %q...", pathwaysFlavorName, existingPool, g.resolvedHeadNodePool)
		if err := g.ensureNodePoolResourceFlavor(pathwaysFlavorName, existingPool, g.resolvedHeadNodePool, hasExtraResourceFlavorLabels(existingLabels)); err != nil {
			return "", err
		}
		return pathwaysFlavorName, nil
	}

	targetFlavor := pathwaysFlavorName + "-" + g.resolvedHeadNodePool
	if currentLabels, ok := rfLabels[targetFlavor]; !ok || len(currentLabels) != 1 || currentLabels[nodePoolLabel] != g.resolvedHeadNodePool {
		if existingPool != "" {
			logging.Info("Ensuring Kueue ResourceFlavor %q for Pathways head node pool %q (preserving existing '%s' for %q)...", targetFlavor, g.resolvedHeadNodePool, pathwaysFlavorName, existingPool)
		} else {
			logging.Info("Ensuring Kueue ResourceFlavor %q for Pathways head node pool %q (preserving label-less '%s')...", targetFlavor, g.resolvedHeadNodePool, pathwaysFlavorName)
		}
		if err := g.ensureNodePoolResourceFlavor(targetFlavor, currentLabels[nodePoolLabel], g.resolvedHeadNodePool, hasExtraResourceFlavorLabels(currentLabels)); err != nil {
			return "", err
		}
	}
	return targetFlavor, nil
}

func hasExtraResourceFlavorLabels(labels map[string]string) bool {
	for k := range labels {
		if k != nodePoolLabel {
			return true
		}
	}
	return false
}

func (g *GKEOrchestrator) cachedResourceFlavorObject(flavorName string) map[string]any {
	g.kueueVersionMu.Lock()
	defer g.kueueVersionMu.Unlock()
	for i := range g.resourceFlavors {
		if g.resourceFlavors[i].GetName() == flavorName && g.resourceFlavors[i].Object != nil {
			return g.resourceFlavors[i].DeepCopy().Object
		}
	}
	return nil
}

func (g *GKEOrchestrator) replaceNodePoolResourceFlavor(rf map[string]any, flavorName, targetPool, filename string) error {
	if v, _ := rf["apiVersion"].(string); strings.TrimSpace(v) == "" {
		rf["apiVersion"] = "kueue.x-k8s.io/" + g.resolvedKueueAPIVersion()
	}
	if k, _ := rf["kind"].(string); strings.TrimSpace(k) == "" {
		rf["kind"] = "ResourceFlavor"
	}
	if err := unstructured.SetNestedStringMap(rf, map[string]string{nodePoolLabel: targetPool}, "spec", "nodeLabels"); err != nil {
		return fmt.Errorf("failed to update ResourceFlavor %s labels: %w", flavorName, err)
	}
	stripServerManagedCQFields(rf)
	rfBytes, err := k8syaml.Marshal(rf)
	if err != nil {
		return fmt.Errorf("failed to marshal ResourceFlavor %s: %w", flavorName, err)
	}
	return g.replaceManifests(rfBytes, filename)
}

func (g *GKEOrchestrator) ensureNodePoolResourceFlavor(flavorName, existingPool, targetPool string, pruneForeignLabels bool) error {
	filename := fmt.Sprintf("resource-flavor-%s.yaml", flavorName)
	var err error
	if pruneForeignLabels {
		// SSA only removes map keys owned by "gcluster"; replace the fetched object to prune foreign-owned labels.
		if rf := g.cachedResourceFlavorObject(flavorName); rf != nil {
			err = g.replaceNodePoolResourceFlavor(rf, flavorName, targetPool, filename)
		} else {
			pruneForeignLabels = false
		}
	}
	if !pruneForeignLabels {
		rfBytes, renderErr := g.renderResourceFlavor(flavorName, map[string]string{
			nodePoolLabel: targetPool,
		})
		if renderErr != nil {
			return fmt.Errorf("failed to render ResourceFlavor %s: %w", flavorName, renderErr)
		}
		err = g.applyManifests(rfBytes, filename, "")
	}
	g.invalidateResourceFlavorsCache()
	if err != nil {
		if k8s.IsAPIVersionMissing(err) {
			apiVer := g.resolvedKueueAPIVersion()
			return fmt.Errorf("failed to apply ResourceFlavor %s for node pool %q (kueue.x-k8s.io/%s): the installed Kueue version does not serve API %s; upgrade Kueue to %s+, pre-create the matching ResourceFlavor and ClusterQueue entry, or set %s=1: %w",
				flavorName, targetPool, apiVer, apiVer, defaultKueueVersion, k8s.DisableKueueEnvVar, err)
		}
		if existingPool != "" {
			return fmt.Errorf("failed to update ResourceFlavor %s from node pool %q to %q (pathways-head will stay Pending if Kueue falls through to a TPU flavor): %w", flavorName, existingPool, targetPool, err)
		}
		return fmt.Errorf("failed to create ResourceFlavor %s for node pool %q: %w", flavorName, targetPool, err)
	}
	return nil
}

func (g *GKEOrchestrator) applyPathwaysFlavorToClusterQueue(cqName string, cq map[string]any, cpuGroup cpuResourceGroupMatch, targetFlavor string) error {
	if !g.prependFlavorToResourceGroup(cpuGroup, targetFlavor) {
		return nil
	}

	stripServerManagedCQFields(cq)

	cqBytes, err := k8syaml.Marshal(cq)
	if err != nil {
		return fmt.Errorf("failed to marshal updated ClusterQueue %s: %w", cqName, err)
	}
	// Use kubectl replace with the fetched resourceVersion instead of kubectl apply so the API server
	// rejects concurrent ClusterQueue edits with 409 Conflict instead of silently dropping flavors via
	// last-writer-wins patching.
	if err := g.replaceManifests(cqBytes, clusterQueueManifestFile); err != nil {
		if k8s.IsKubectlConflictError(err) {
			return fmt.Errorf("ClusterQueue %q was modified concurrently while adding Pathways flavor %q for node pool %q; re-run the command: %w", cqName, targetFlavor, g.resolvedHeadNodePool, err)
		}
		return fmt.Errorf("failed to update ClusterQueue %s with Pathways flavor %q for node pool %q: %w", cqName, targetFlavor, g.resolvedHeadNodePool, err)
	}
	return nil
}

func (g *GKEOrchestrator) prependFlavorToResourceGroup(group cpuResourceGroupMatch, targetFlavor string) bool {
	targetIdx := -1
	for i, fItem := range group.flavors {
		fMap, ok := fItem.(map[string]any)
		if ok && fMap["name"] == targetFlavor {
			targetIdx = i
			break
		}
	}

	if targetIdx >= 0 && targetIdx < group.firstAccelIdx {
		return false
	}

	var targetEntry map[string]any
	var updatedFlavors []any
	if targetIdx >= 0 {
		targetEntry = group.flavors[targetIdx].(map[string]any)
		for i, fItem := range group.flavors {
			if i != targetIdx {
				updatedFlavors = append(updatedFlavors, fItem)
			}
		}
	} else {
		targetEntry = g.buildPathwaysFlavorEntry(group.rg, group.flavors, targetFlavor)
		updatedFlavors = append(updatedFlavors, group.flavors...)
	}

	// Prepend the Pathways head flavor so CPU-only head pods match it before any TPU/GPU flavor.
	group.rg["flavors"] = append([]any{targetEntry}, updatedFlavors...)
	return true
}

func (g *GKEOrchestrator) buildPathwaysFlavorEntry(rg map[string]any, existingFlavors []any, targetFlavor string) map[string]any {
	covered, _, _ := unstructured.NestedStringSlice(rg, "coveredResources")
	existingQuotas := extractFlavorQuotas(existingFlavors, pathwaysFlavorName)
	preferCapacity := targetFlavor != pathwaysFlavorName
	fc, hasCapacity := g.resolveHeadPoolCapacityForEntry(covered, existingQuotas, preferCapacity, targetFlavor)

	var resources []map[string]any
	for _, resName := range covered {
		resources = append(resources, map[string]any{
			"name":         resName,
			"nominalQuota": resolvePathwaysResourceQuota(resName, existingQuotas, fc, hasCapacity, preferCapacity),
		})
	}
	return map[string]any{
		"name":      targetFlavor,
		"resources": resources,
	}
}

func (g *GKEOrchestrator) resolveHeadPoolCapacityForEntry(covered []string, existingQuotas map[string]any, preferCapacity bool, targetFlavor string) (FlavorCapacity, bool) {
	needCPU := slices.Contains(covered, "cpu")
	needMem := slices.Contains(covered, "memory")
	fc, hasCapacity := g.capacity.Flavors[pathwaysFlavorName]
	if hasCapacity || (!needCPU && !needMem) {
		return fc, hasCapacity
	}
	needLookup := preferCapacity || (needCPU && existingQuotas["cpu"] == nil) || (needMem && existingQuotas["memory"] == nil)
	if !needLookup {
		return FlavorCapacity{}, false
	}
	if err := g.ensureClusterCapacity(); err != nil {
		logging.Warn("Unable to calculate cluster capacity for Pathways flavor %q; falling back to existing/default quotas: %v", targetFlavor, err)
		return FlavorCapacity{}, false
	}
	fc, hasCapacity = g.capacity.Flavors[pathwaysFlavorName]
	return fc, hasCapacity
}

func extractFlavorQuotas(flavors []any, flavorName string) map[string]any {
	quotas := make(map[string]any)
	for _, fItem := range flavors {
		fMap, ok := fItem.(map[string]any)
		if !ok || fMap["name"] != flavorName {
			continue
		}
		resources, _ := fMap["resources"].([]any)
		for _, rItem := range resources {
			rMap, ok := rItem.(map[string]any)
			if !ok {
				continue
			}
			if rName, ok := rMap["name"].(string); ok {
				if q := rMap["nominalQuota"]; q != nil {
					quotas[rName] = q
				}
			}
		}
	}
	return quotas
}

func hasPositiveStaticQuota(resName string, fc FlavorCapacity, hasCapacity bool) bool {
	if !hasCapacity {
		return false
	}
	return (resName == "cpu" && fc.CPUs > 0) || (resName == "memory" && fc.MemoryGi > 0)
}

func resolvePathwaysResourceQuota(resName string, existingQuotas map[string]any, fc FlavorCapacity, hasCapacity, preferCapacity bool) any {
	if isAcceleratorResourceName(resName) {
		return "0"
	}
	if preferCapacity && hasPositiveStaticQuota(resName, fc, hasCapacity) {
		return getStaticNominalQuota(resName, fc)
	}
	if q, ok := existingQuotas[resName]; ok && q != nil {
		return q
	}
	if resName != "cpu" && resName != "memory" {
		return "0"
	}
	if hasPositiveStaticQuota(resName, fc, hasCapacity) {
		return getStaticNominalQuota(resName, fc)
	}
	if resName == "cpu" {
		return pathwaysFlavorDefaultCPUQuota
	}
	return pathwaysFlavorDefaultMemoryQuota
}

func stripServerManagedCQFields(cq map[string]any) {
	delete(cq, "status")
	if meta, ok := cq["metadata"].(map[string]any); ok {
		for _, field := range []string{"uid", "generation", "creationTimestamp", "managedFields", "selfLink"} {
			delete(meta, field)
		}
	}
}
