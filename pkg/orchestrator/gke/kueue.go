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
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"hpc-toolkit/pkg/config"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/k8s"
	"hpc-toolkit/pkg/shell"

	"gopkg.in/yaml.v2"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
)

// -----------------------------------------------------------------------------
// 1. Kueue Package Constants
// -----------------------------------------------------------------------------

// defaultKueueVersion is the fallback version of Kueue to install and the minimum
// version checked by needsKueueUpgrade in GKE mode.
//
// ATTENTION: Cluster creation defaults to a newer Kueue version in
// modules/management/kubectl-apply/variables.tf (via Helm). This constant is
// intentionally pinned at v0.15.2 (the existing v1beta2-compatible floor prior
// to Kueue's v0.18.0 DRA defaults) for two reasons:
//  1. prepareKueueManifest applies raw upstream manifests.yaml without the Helm
//     DRA configuration in modules/management/kubectl-apply/kueue.tf. Kueue >=
//     v0.18.0 enables DRA integration by default, which rejects DRANET and
//     NVIDIA ComputeDomain workloads unless DRA gates are disabled (v0.18–v0.20)
//     or KueueDRAExcludeDeviceClasses + resources.excludeDeviceClassNames are
//     configured (v0.21+, see PR #6809 / kubernetes-sigs/kueue#18632).
//  2. Raising defaultKueueVersion raises the needsKueueUpgrade floor, forcing
//     destructive DeleteAllKueueResources() reinstalls (or non-interactive
//     failures) on existing clusters running v0.15.2+.
const defaultKueueVersion = "v0.15.2"

const (
	defaultLocalQueue    = "default"
	defaultClusterQueue  = "default"
	multisliceLocalQueue = "multislice-queue"

	kueueNamespace            = "kueue-system"
	kueueCRDName              = "clusterqueues.kueue.x-k8s.io"
	kueueControllerDeployment = "kueue-controller-manager"
	kueueWebhookService       = "kueue-webhook-service"

	// kueueAPIVersion is the primary GVR version used for Kueue resources (Kueue v0.15+).
	kueueAPIVersion = "v1beta2"
	// kueueFallbackAPIVersion is the fallback GVR version for older pre-installed Kueue clusters (e.g. v0.10.x).
	kueueFallbackAPIVersion = "v1beta1"
	// kueueTopologyAlphaAPIVersion is the legacy Topology API version used by Kueue v0.10–v0.14.
	kueueTopologyAlphaAPIVersion = "v1alpha1"

	clusterQueueManifestFile = "cluster-queue.yaml"
	localQueueManifestFile   = "local-queue.yaml"
	localQueueTemplateFile   = "local_queue.tmpl"

	pathwaysCPUNominalQuota       = "999999"
	pathwaysMemoryNominalQuota    = "999999T"
	kueueControllerRolloutTimeout = "--timeout=600s"
)

var kueueCRDs = []string{
	"admissionchecks.kueue.x-k8s.io",
	"clusterqueues.kueue.x-k8s.io",
	"cohorts.kueue.x-k8s.io",
	"localqueues.kueue.x-k8s.io",
	"multikueueclusters.kueue.x-k8s.io",
	"multikueueconfigs.kueue.x-k8s.io",
	"provisioningrequestconfigs.kueue.x-k8s.io",
	"resourceflavors.kueue.x-k8s.io",
	"topologies.kueue.x-k8s.io",
	"workloadpriorityclasses.kueue.x-k8s.io",
	"workloads.kueue.x-k8s.io",
}

// kueueVersionsFor returns the ordered Kueue API versions to try for resource, putting any
// session-cached working version first to avoid repeated 404 fallback probes on older clusters.
func (g *GKEOrchestrator) kueueVersionsFor(resource string) []string {
	defaults := []string{kueueAPIVersion, kueueFallbackAPIVersion}
	if resource == "topologies" {
		defaults = []string{kueueAPIVersion, kueueFallbackAPIVersion, kueueTopologyAlphaAPIVersion}
	}
	g.kueueVersionMu.Lock()
	cached := g.kueueAPIVer
	if resource == "topologies" {
		cached = g.kueueTopologyAPIVer
	}
	g.kueueVersionMu.Unlock()
	if cached == "" || cached == defaults[0] {
		return defaults
	}
	ordered := make([]string, 0, len(defaults))
	ordered = append(ordered, cached)
	for _, v := range defaults {
		if v != cached {
			ordered = append(ordered, v)
		}
	}
	return ordered
}

func (g *GKEOrchestrator) recordKueueVersion(resource, version string) {
	if version == "" {
		return
	}
	g.kueueVersionMu.Lock()
	if resource == "topologies" {
		g.kueueTopologyAPIVer = version
	} else {
		g.kueueAPIVer = version
	}
	g.kueueVersionMu.Unlock()
}

func (g *GKEOrchestrator) resolvedKueueAPIVersion() string {
	g.kueueVersionMu.Lock()
	ver := g.kueueAPIVer
	g.kueueVersionMu.Unlock()
	return cmp.Or(ver, kueueAPIVersion)
}

func (g *GKEOrchestrator) invalidateResourceFlavorsCache() {
	g.kueueVersionMu.Lock()
	g.resourceFlavorsCached = false
	g.resourceFlavors = nil
	g.kueueVersionMu.Unlock()
}

// listResourceFlavorsCached returns cluster-wide Kueue ResourceFlavors, caching successful
// responses for the submission session (errors are never cached).
func (g *GKEOrchestrator) listResourceFlavorsCached(kc KubeClient) ([]unstructured.Unstructured, error) {
	g.kueueVersionMu.Lock()
	if g.resourceFlavorsCached {
		cached := slices.Clone(g.resourceFlavors)
		g.kueueVersionMu.Unlock()
		return cached, nil
	}
	g.kueueVersionMu.Unlock()

	items, err := g.listKueueResource(kc, "resourceflavors", "", "")
	if err != nil {
		return nil, err
	}

	g.kueueVersionMu.Lock()
	g.resourceFlavorsCached = true
	g.resourceFlavors = slices.Clone(items)
	g.kueueVersionMu.Unlock()
	return items, nil
}

func validateKueueNamespace(resource, namespace string) (string, error) {
	ns := strings.TrimSpace(namespace)
	switch resource {
	case "localqueues", "workloads":
		if ns == "" {
			return "", fmt.Errorf("kueue %s namespace cannot be empty", resource)
		}
		return ns, nil
	default:
		if ns != "" {
			return "", fmt.Errorf("kueue %s is cluster-scoped and cannot be queried with namespace %q", resource, ns)
		}
		return "", nil
	}
}

// listKueueResource lists Kueue resources via KubeClient, falling back across API versions
// strictly on NotFound/NoMatch (API version absent).
func (g *GKEOrchestrator) listKueueResource(kc KubeClient, resource, namespace, labelSelector string) ([]unstructured.Unstructured, error) {
	ns, err := validateKueueNamespace(resource, namespace)
	if err != nil {
		return nil, err
	}
	var lastErr error
	for _, ver := range g.kueueVersionsFor(resource) {
		items, err := kc.ListResources(kueueGVR(ver, resource), ns, labelSelector, "")
		if err == nil {
			g.recordKueueVersion(resource, ver)
			return items, nil
		}
		lastErr = err
		if !k8s.IsNotFoundOrNoMatchError(err) {
			return nil, err
		}
	}
	return nil, lastErr
}

// getKueueResource gets a named Kueue resource via KubeClient, falling back across API versions
// strictly when the API version itself is absent (never on named-object 404 or 403 Forbidden).
func (g *GKEOrchestrator) getKueueResource(kc KubeClient, resource, namespace, name string) (*unstructured.Unstructured, error) {
	if strings.TrimSpace(name) == "" {
		return nil, fmt.Errorf("kueue %s name cannot be empty", resource)
	}
	ns, err := validateKueueNamespace(resource, namespace)
	if err != nil {
		return nil, err
	}
	var lastErr error
	for _, ver := range g.kueueVersionsFor(resource) {
		obj, err := kc.GetResource(kueueGVR(ver, resource), ns, name)
		if err == nil {
			g.recordKueueVersion(resource, ver)
			return obj, nil
		}
		lastErr = err
		if isAPIVersionMissing(err) {
			continue
		}
		if apierrors.IsNotFound(err) {
			g.recordKueueVersion(resource, ver)
		}
		return nil, err
	}
	return nil, lastErr
}

func (g *GKEOrchestrator) setLocalQueueClusterQueue(ns, lqName, cqName string) {
	lqName = strings.TrimSpace(lqName)
	if lqName == "" {
		return
	}
	g.kueueVersionMu.Lock()
	defer g.kueueVersionMu.Unlock()
	if g.localQueueClusterQueues == nil {
		g.localQueueClusterQueues = make(map[string]string)
	}
	g.localQueueClusterQueues[ns+"/"+lqName] = cmp.Or(strings.TrimSpace(cqName), lqName)
}

func (g *GKEOrchestrator) cacheLocalQueueClusterQueue(ns string, obj *unstructured.Unstructured) {
	if obj == nil {
		return
	}
	specCQ, _, _ := unstructured.NestedString(obj.Object, "spec", "clusterQueue")
	g.setLocalQueueClusterQueue(ns, obj.GetName(), specCQ)
}

func (g *GKEOrchestrator) clearQueueIfKueueDisabled(job *orchestrator.JobDefinition) bool {
	if g.kueueEnabled() {
		return false
	}
	if job.KueueQueueName != "" {
		logging.Warn("--queue %q was specified, but Kueue is not installed or is disabled; omitting kueue.x-k8s.io/queue-name.", job.KueueQueueName)
		job.KueueQueueName = ""
	}
	return true
}

func (g *GKEOrchestrator) configureClusterEnvironment(job *orchestrator.JobDefinition) error {
	ns, err := g.getCurrentNamespace(job.ClusterName, job.ClusterLocation, job.ProjectID)
	if err != nil {
		return err
	}

	if g.clearQueueIfKueueDisabled(job) {
		return nil
	}

	if g.mode == orchestrator.TypeK8s {
		return g.configureK8sKueueEnvironment(job, ns)
	}

	explicitQueue := job.KueueQueueName != ""
	localQueue, discovered, err := g.resolveKueueQueue(job.KueueQueueName, ns)
	if err != nil {
		if job.DryRunManifest == "" || explicitQueue {
			return err
		}
		logging.Info("Warning: Failed to auto-discover Kueue Queue Name: %v. Falling back to %s for dry-run.", err, defaultLocalQueue)
		localQueue = defaultLocalQueue
	}
	job.KueueQueueName = localQueue

	if job.DryRunManifest != "" {
		return nil
	}
	return g.ensureLocalQueueExists(localQueue, ns, discovered, explicitQueue)
}

// configureK8sKueueEnvironment resolves Kueue queueing on TypeK8s clusters where Kueue is installed,
// without creating or mutating ClusterQueues/LocalQueues (ensureJobQueueCoverage later performs
// read-only coverage checks for queued CPU jobs).
func (g *GKEOrchestrator) configureK8sKueueEnvironment(job *orchestrator.JobDefinition, ns string) error {
	if job.KueueQueueName != "" {
		return g.resolveExplicitK8sLocalQueue(job, ns)
	}

	queues, err := g.listLocalQueues(ns)
	if err != nil {
		if k8s.IsNotFoundOrNoMatchError(err) {
			logging.Info("Kueue LocalQueue API is not available in namespace %q; omitting kueue.x-k8s.io/queue-name and submitting unqueued.", ns)
			job.KueueQueueName = ""
			return nil
		}
		if k8s.IsForbiddenError(err) || job.DryRunManifest != "" {
			logging.Warn("Unable to list Kueue LocalQueues in namespace %q (%s); omitting kueue.x-k8s.io/queue-name.", ns, firstLine(err.Error()))
			job.KueueQueueName = ""
			return nil
		}
		return fmt.Errorf("failed to query LocalQueues in namespace %s: %w", ns, err)
	}
	if len(queues) == 0 {
		logging.Info("No Kueue LocalQueues found in namespace %q; omitting kueue.x-k8s.io/queue-name and submitting unqueued.", ns)
		job.KueueQueueName = ""
		return nil
	}
	selected, err := selectDiscoveredLocalQueue(queues)
	if err != nil {
		return err
	}
	job.KueueQueueName = selected
	return nil
}

func (g *GKEOrchestrator) collectAndCacheLocalQueues(ns string, items []unstructured.Unstructured) []string {
	queues := make([]string, 0, len(items))
	for i := range items {
		name := strings.TrimSpace(items[i].GetName())
		if name == "" {
			continue
		}
		queues = append(queues, name)
		g.cacheLocalQueueClusterQueue(ns, &items[i])
	}
	return queues
}

func (g *GKEOrchestrator) resolveExplicitK8sLocalQueue(job *orchestrator.JobDefinition, ns string) error {
	cleanName, err := parseKueueQueueName(job.KueueQueueName)
	if err != nil {
		return err
	}
	if job.DryRunManifest == "" {
		if err := g.verifyExplicitK8sLocalQueueExists(cleanName, ns); err != nil {
			return err
		}
	}
	logging.Info("Using provided Kueue LocalQueue: %s", cleanName)
	job.KueueQueueName = cleanName
	return nil
}

func (g *GKEOrchestrator) verifyExplicitK8sLocalQueueExists(cleanName, ns string) error {
	kc, err := g.requireKubeClient()
	if err != nil {
		return fmt.Errorf("failed to check if LocalQueue %q exists in namespace %q: %w", cleanName, ns, err)
	}
	obj, err := g.getKueueResource(kc, "localqueues", ns, cleanName)
	switch {
	case err == nil:
		g.cacheLocalQueueClusterQueue(ns, obj)
		return nil
	case k8s.IsForbiddenError(err):
		logging.Warn("Insufficient RBAC permissions to read localqueue %s (403 Forbidden). Assuming it exists.", cleanName)
		return nil
	case !k8s.IsNotFoundOrNoMatchError(err):
		return fmt.Errorf("failed to check if LocalQueue %q exists in namespace %q: %w", cleanName, ns, err)
	}
	available, listErr := g.listLocalQueues(ns)
	if listErr != nil && !k8s.IsNotFoundOrNoMatchError(listErr) {
		logging.Warn("Could not list available LocalQueues in namespace %q: %v", ns, listErr)
	}
	if len(available) > 0 {
		return fmt.Errorf("LocalQueue %q does not exist in namespace %q (available: %s); specify an existing LocalQueue with --queue or ask your cluster administrator to create it", cleanName, ns, strings.Join(available, ", "))
	}
	return fmt.Errorf("LocalQueue %q does not exist in namespace %q; ask your cluster administrator to create it or omit --queue to submit unqueued", cleanName, ns)
}

func (g *GKEOrchestrator) formatAvailableLocalQueues(ns string) string {
	availableQueues, listErr := g.listLocalQueues(ns)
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

// ensureLocalQueueExists verifies that the specified LocalQueue exists in the namespace, prompting to create it if missing.
func (g *GKEOrchestrator) ensureLocalQueueExists(localQueue, ns string, discovered, explicitQueue bool) error {
	if discovered {
		return nil
	}
	if explicitQueue {
		exists, err := g.checkLocalQueueExists(localQueue, ns)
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
	if !g.isInteractive() {
		return fmt.Errorf("LocalQueue %q does not exist in namespace %q and cannot prompt to create default queues in non-interactive mode.%s Specify an existing queue with --queue <name>, create the LocalQueue manually, or set %s=1 to submit without Kueue", localQueue, ns, availableStr, disableKueueEnvVar)
	}
	promptMsg := fmt.Sprintf("LocalQueue '%s' does not exist in namespace '%s'.%s Do you want gcluster to create default Kueue resources (ClusterQueue and LocalQueue) with calculated cluster capacity?", localQueue, ns, availableStr)
	if !shell.PromptYesNo(promptMsg) {
		return fmt.Errorf("LocalQueue '%s' does not exist in namespace '%s' and user declined to create default queues.%s Please create one manually or specify an existing queue using --queue flag", localQueue, ns, availableStr)
	}
	return g.createDefaultQueues(localQueue, ns)
}

// parseKueueQueueName extracts and validates the Kueue LocalQueue name.
// Supports bare names ("my-queue") and resource paths ("namespaces/default/localQueues/my-queue").
func parseKueueQueueName(raw string) (string, error) {
	queueName := strings.TrimSuffix(strings.TrimSpace(raw), "/")
	if strings.Contains(queueName, "/") {
		queueName = extractURIPart(queueName, "localQueues")
		if queueName == "" || strings.Contains(queueName, "/") {
			return "", fmt.Errorf("invalid queue name %q: must not contain slashes", raw)
		}
	}

	if queueName == "" {
		return "", fmt.Errorf("queue name cannot be empty")
	}

	if errs := validation.IsDNS1123Subdomain(queueName); len(errs) > 0 {
		return "", fmt.Errorf("invalid queue name %q: %s", queueName, strings.Join(errs, ", "))
	}

	return queueName, nil
}

// resolveKueueQueue resolves which Kueue LocalQueue to use for job submission.
// The returned bool is true when the queue name was auto-discovered from an
// existing LocalQueue list in the namespace (so callers don't need to re-fetch it).
// Precedence rules:
// 1. If requestedQueueName is specified explicitly by the user, validate and return it directly.
// 2. If 0 LocalQueues are found in the namespace, fall back to defaultLocalQueue ("default").
// 3. If exactly 1 LocalQueue is found, auto-discover and return it.
// 4. If multiple LocalQueues exist, check for standard "default", then "multislice-queue".
// 5. If multiple non-standard LocalQueues exist, return an error asking the user to specify --queue.
func (g *GKEOrchestrator) resolveKueueQueue(requestedQueueName, ns string) (string, bool, error) {
	if requestedQueueName != "" {
		cleanName, err := parseKueueQueueName(requestedQueueName)
		if err != nil {
			return "", false, err
		}
		logging.Info("Using provided Kueue LocalQueue: %s", cleanName)
		return cleanName, false, nil
	}

	queues, err := g.listLocalQueues(ns)
	if err != nil {
		return "", false, fmt.Errorf("failed to query LocalQueues in namespace %s: %w", ns, err)
	}
	if len(queues) == 0 {
		logging.Info("No LocalQueues found. Defaulting to '%s'.", defaultLocalQueue)
		return defaultLocalQueue, false, nil
	}

	selected, err := selectDiscoveredLocalQueue(queues)
	if err != nil {
		return "", false, err
	}
	return selected, true, nil
}

func selectDiscoveredLocalQueue(queues []string) (string, error) {
	if len(queues) == 1 {
		logging.Info("Auto-discovered Kueue LocalQueue: %s", queues[0])
		return queues[0], nil
	}
	if slices.Contains(queues, defaultLocalQueue) {
		logging.Info("Multiple LocalQueues found %v. Defaulting to standard LocalQueue '%s'.", queues, defaultLocalQueue)
		return defaultLocalQueue, nil
	}
	if slices.Contains(queues, multisliceLocalQueue) {
		logging.Info("Multiple LocalQueues found %v. Defaulting to '%s'.", queues, multisliceLocalQueue)
		return multisliceLocalQueue, nil
	}
	return "", fmt.Errorf("multiple LocalQueues found (%v) and no standard '%s' or '%s' present. Please specify which one to use using --queue flag", queues, defaultLocalQueue, multisliceLocalQueue)
}

// listLocalQueues returns a slice of existing LocalQueue names in the given namespace.
func (g *GKEOrchestrator) listLocalQueues(ns string) ([]string, error) {
	kc, err := g.requireKubeClient()
	if err != nil {
		return nil, err
	}
	items, err := g.listKueueResource(kc, "localqueues", ns, "")
	if err != nil {
		return nil, err
	}
	return g.collectAndCacheLocalQueues(ns, items), nil
}

// checkLocalQueueExists checks if a LocalQueue with the given name exists in the namespace.
// 403 Forbidden propagates as an error (callers rely on it to surface RBAC restrictions).
func (g *GKEOrchestrator) checkLocalQueueExists(name, ns string) (bool, error) {
	kc, err := g.requireKubeClient()
	if err != nil {
		return false, fmt.Errorf("failed to check localqueue status: %w", err)
	}
	obj, err := g.getKueueResource(kc, "localqueues", ns, name)
	if err == nil {
		g.cacheLocalQueueClusterQueue(ns, obj)
		return true, nil
	}
	if k8s.IsNotFoundOrNoMatchError(err) {
		return false, nil
	}
	return false, fmt.Errorf("failed to check localqueue status: %w", err)
}

// checkClusterQueueExists checks if a ClusterQueue with the given name exists in the cluster.
// 403 Forbidden propagates as an error so createDefaultQueues can emit an actionable RBAC message.
func (g *GKEOrchestrator) checkClusterQueueExists(name string) (bool, error) {
	kc, err := g.requireKubeClient()
	if err != nil {
		return false, fmt.Errorf("failed to check clusterqueue status: %w", err)
	}
	_, err = g.getKueueResource(kc, "clusterqueues", "", name)
	if err == nil {
		return true, nil
	}
	if k8s.IsNotFoundOrNoMatchError(err) {
		return false, nil
	}
	if k8s.IsForbiddenError(err) {
		return false, fmt.Errorf("insufficient RBAC permissions to read ClusterQueue %q (403 Forbidden): %w", name, err)
	}
	return false, fmt.Errorf("failed to check clusterqueue status: %w", err)
}

// createDefaultQueues creates a LocalQueue in the target namespace and a corresponding ClusterQueue (defaultClusterQueue).
func (g *GKEOrchestrator) createDefaultQueues(localQueueName, ns string) error {
	logging.Info("Creating default ClusterQueue and LocalQueue...")

	if err := g.EnsureResourceFlavors(); err != nil {
		return err
	}

	cqName := defaultClusterQueue
	cqExists, err := g.checkClusterQueueExists(cqName)
	if err != nil {
		if k8s.IsForbiddenError(err) {
			return fmt.Errorf("LocalQueue '%s' does not exist in namespace '%s' and cluster permissions are restricted (403 Forbidden). Please ask your cluster administrator to create a LocalQueue in namespace '%s'", localQueueName, ns, ns)
		}
		return fmt.Errorf("failed to check if ClusterQueue %s exists: %w", cqName, err)
	}

	if !cqExists {
		// Render and apply ClusterQueue only if it does not already exist
		clusterQueueBytes, err := g.renderClusterQueue(cqName)
		if err != nil {
			return fmt.Errorf("failed to render clusterqueue: %w", err)
		}
		if err := g.applyManifests(clusterQueueBytes, clusterQueueManifestFile, ""); err != nil {
			return wrapKueueV1Beta2ApplyError("clusterqueue", err)
		}
	} else {
		logging.Info("ClusterQueue '%s' already exists. Skipping ClusterQueue creation.", cqName)
	}

	// Render and apply LocalQueue
	localQueueBytes, err := g.renderLocalQueueInNamespace(localQueueName, cqName, ns)
	if err != nil {
		return err
	}

	if err := g.applyManifests(localQueueBytes, localQueueManifestFile, ""); err != nil {
		return wrapKueueV1Beta2ApplyError("localqueue", err)
	}

	g.setLocalQueueClusterQueue(ns, localQueueName, cqName)
	logging.Info("Default queues created successfully.")
	return nil
}

// ensureClusterQueueCoverage checks if the parent ClusterQueue covers the required CPU and/or Memory
// quotas, updating it if empty, and returns the resolved ClusterQueue name and object when read.
func (g *GKEOrchestrator) ensureClusterQueueCoverage(localQueueName, ns string, needCPU, needMem bool) (string, *unstructured.Unstructured, error) {
	cqName, err := g.getClusterQueueName(localQueueName, ns)
	if err != nil || cqName == "" {
		return "", nil, err
	}

	missingCPU, missingMem, isEmpty, cqObj, err := g.checkClusterQueueCoverage(cqName, needCPU, needMem)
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

	if isEmpty && g.mode != orchestrator.TypeK8s {
		if err := g.populateEmptyClusterQueue(cqName, needCPU, needMem); err != nil {
			return "", nil, err
		}
		return cqName, nil, nil
	}

	missingDesc := requiredResourceLabel(missingCPU, missingMem)
	inspectCmd := kubectlCommandLine(g.kubeContext, "get", "clusterqueue", cqName, "-o", "yaml")
	return "", nil, fmt.Errorf("ClusterQueue '%s' is missing required resource coverage for %s; inspect it with '%s' and add %s to spec.resourceGroups[].coveredResources with flavor quotas", cqName, missingDesc, inspectCmd, missingDesc)
}

func (g *GKEOrchestrator) populateEmptyClusterQueue(cqName string, needCPU, needMem bool) error {
	if err := g.ensureClusterCapacity(); err != nil {
		return err
	}
	covered := g.calculateCoveredResources()
	missCPU, missMem := needCPU && !covered["cpu"], needMem && !covered["memory"]
	if missCPU || missMem {
		missingDesc := requiredResourceLabel(missCPU, missMem)
		inspectCmd := kubectlCommandLine(g.kubeContext, "get", "clusterqueue", cqName, "-o", "yaml")
		return fmt.Errorf("ClusterQueue '%s' is empty and no eligible CPU/memory node pools or NAP limits were discovered to cover %s; inspect it with '%s' and configure spec.resourceGroups[].coveredResources manually", cqName, missingDesc, inspectCmd)
	}
	logging.Info("ClusterQueue '%s' is empty. Applying calculated capacity...", cqName)
	if err := g.EnsureResourceFlavors(); err != nil {
		return fmt.Errorf("failed to ensure resource flavors for clusterqueue '%s': %w", cqName, err)
	}
	clusterQueueBytes, err := g.renderClusterQueue(cqName)
	if err != nil {
		return fmt.Errorf("failed to render clusterqueue with new capacity: %w", err)
	}
	if err := g.applyManifests(clusterQueueBytes, clusterQueueManifestFile, ""); err != nil {
		return wrapKueueV1Beta2ApplyError("clusterqueue with new capacity", err)
	}
	return nil
}

func requiredResourceLabel(needCPU, needMem bool) string {
	switch {
	case needCPU && needMem:
		return "'cpu' and 'memory'"
	case needCPU:
		return "'cpu'"
	case needMem:
		return "'memory'"
	default:
		return ""
	}
}

// lookupLocalQueueClusterQueue resolves localQueueName in ns to its bound ClusterQueue name,
// reusing the kueueVersionMu-guarded session cache when populated and returning raw client errors
// so callers can apply their own 403/404 handling.
func (g *GKEOrchestrator) lookupLocalQueueClusterQueue(localQueueName, ns string) (string, error) {
	g.kueueVersionMu.Lock()
	cached, ok := g.localQueueClusterQueues[ns+"/"+localQueueName]
	g.kueueVersionMu.Unlock()
	if ok && cached != "" {
		return cached, nil
	}
	kc, err := g.requireKubeClient()
	if err != nil {
		return "", err
	}
	obj, err := g.getKueueResource(kc, "localqueues", ns, localQueueName)
	if err != nil {
		return "", err
	}
	var specCQ string
	if obj != nil {
		specCQ, _, _ = unstructured.NestedString(obj.Object, "spec", "clusterQueue")
	}
	resolved := cmp.Or(strings.TrimSpace(specCQ), localQueueName)
	g.setLocalQueueClusterQueue(ns, localQueueName, resolved)
	return resolved, nil
}

// getClusterQueueName inspects a LocalQueue to retrieve the name of its bound ClusterQueue,
// reusing the per-submission cache populated during LocalQueue discovery when available.
func (g *GKEOrchestrator) getClusterQueueName(localQueueName, ns string) (string, error) {
	resolved, err := g.lookupLocalQueueClusterQueue(localQueueName, ns)
	if err != nil {
		if k8s.IsForbiddenError(err) {
			logging.Warn("Insufficient RBAC permissions to read LocalQueue %q in namespace %q (403 Forbidden). Skipping ClusterQueue resource coverage validation.", localQueueName, ns)
			return "", nil
		}
		return "", fmt.Errorf("failed to find clusterqueue for %s in namespace %s: %w", localQueueName, ns, err)
	}
	return resolved, nil
}

// checkClusterQueueCoverage inspects a ClusterQueue and reports which required resources are missing,
// returning the fetched ClusterQueue object so callers can reuse it without a second API read.
func (g *GKEOrchestrator) checkClusterQueueCoverage(cqName string, needCPU, needMem bool) (missingCPU, missingMem, isEmpty bool, cqObj *unstructured.Unstructured, err error) {
	kc, err := g.requireKubeClient()
	if err != nil {
		return false, false, false, nil, fmt.Errorf("failed to get clusterqueue %s: %w", cqName, err)
	}
	obj, err := g.getKueueResource(kc, "clusterqueues", "", cqName)
	if err != nil {
		if k8s.IsForbiddenError(err) {
			logging.Warn("Insufficient RBAC permissions to read ClusterQueue %q (403 Forbidden). Skipping resource coverage validation.", cqName)
			return false, false, false, nil, nil
		}
		return false, false, false, nil, fmt.Errorf("failed to get clusterqueue %s: %w", cqName, err)
	}
	if obj == nil || (obj.GetKind() != "" && obj.GetKind() != "ClusterQueue") {
		return false, false, false, nil, fmt.Errorf("unexpected payload for clusterqueue %s", cqName)
	}
	rgs, found, err := unstructured.NestedSlice(obj.Object, "spec", "resourceGroups")
	if err != nil {
		return false, false, false, nil, fmt.Errorf("failed to parse clusterqueue %s spec.resourceGroups: %w", cqName, err)
	}
	if !found || len(rgs) == 0 {
		return needCPU, needMem, true, obj, nil
	}

	hasCPU, hasMem := clusterQueueCoversCPUMem(rgs)
	return needCPU && !hasCPU, needMem && !hasMem, false, obj, nil
}

func clusterQueueCoversCPUMem(rgs []any) (hasCPU, hasMem bool) {
	for _, raw := range rgs {
		rg, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		covered, _, _ := unstructured.NestedStringSlice(rg, "coveredResources")
		hasCPU = hasCPU || slices.Contains(covered, "cpu")
		hasMem = hasMem || slices.Contains(covered, "memory")
	}
	return hasCPU, hasMem
}

// -----------------------------------------------------------------------------
// 3. Kueue Installation & Cluster Lifecycle Management (Cluster-Level)
// -----------------------------------------------------------------------------

// hasFailedDeploymentCondition checks if any of the deployment conditions indicate a failure.
func hasFailedDeploymentCondition(dep *appsv1.Deployment) bool {
	for _, cond := range dep.Status.Conditions {
		if cond.Type == appsv1.DeploymentProgressing && (cond.Reason == "ProgressDeadlineExceeded" || cond.Status == corev1.ConditionFalse) {
			return true
		}
		if cond.Type == appsv1.DeploymentAvailable && cond.Status == corev1.ConditionFalse {
			return true
		}
	}
	return false
}

// isKueueDeploymentRolledOut checks if the Kueue deployment has been fully rolled out and is healthy.
func isKueueDeploymentRolledOut(dep *appsv1.Deployment) bool {
	if dep == nil || dep.Spec.Paused || hasFailedDeploymentCondition(dep) {
		return false
	}
	desired := int32(1)
	if dep.Spec.Replicas != nil {
		desired = *dep.Spec.Replicas
	}
	return desired > 0 &&
		dep.Generation <= dep.Status.ObservedGeneration &&
		dep.Status.UpdatedReplicas >= desired &&
		dep.Status.Replicas <= dep.Status.UpdatedReplicas &&
		dep.Status.AvailableReplicas >= dep.Status.UpdatedReplicas
}

func kueueManifestFile(kubeContext string) string {
	return scopedManifestFile("kueue", kubeContext)
}

func (g *GKEOrchestrator) injectKueueControllerTolerations(data map[interface{}]interface{}) {
	podSpec, _, ok := matchDeploymentPodSpec(data, kueueControllerDeployment)
	if !ok {
		return
	}
	g.appendControllerTolerations(podSpec)
}

func (g *GKEOrchestrator) prepareKueueManifest(targetVersion string) (string, error) {
	kueueManifestsURL := fmt.Sprintf("https://github.com/kubernetes-sigs/kueue/releases/download/%s/manifests.yaml", targetVersion)
	manifestBytes, err := g.downloadManifests(kueueManifestsURL)
	if err != nil {
		return "", err
	}
	cleanedManifests, err := g.cleanAndProcessManifests(manifestBytes, g.injectKueueControllerTolerations)
	if err != nil {
		return "", err
	}
	return writeGeneratedManifest(cleanedManifests, kueueManifestFile(g.kubeContext))
}

func (g *GKEOrchestrator) applyAndWaitKueueManifest(manifestPath, targetVersion, verb string) error {
	logging.Info("Installing Kueue version %s...", targetVersion)
	if err := g.applyManifestFile(manifestPath); err != nil {
		return fmt.Errorf("%w\nTo finish %s Kueue %s from the saved manifest, run:\n  %s",
			err, verb, targetVersion, kubectlCommandLine(g.kubeContext, "apply", "-f", manifestPath))
	}
	logging.Info("Kueue components applied successfully.")
	return g.waitForKueueWebhook()
}

func formatKueueReinstallPrompt(targetVersion, reason string, kueueInstalled bool) string {
	if kueueInstalled {
		return fmt.Sprintf("%s\nKueue requires re-installation using %s.\nWARNING: This deletes all Kueue CRDs and custom resources across all namespaces (including ClusterQueues, LocalQueues, ResourceFlavors, Topologies, and all queued/suspended workloads) as well as the kueue-controller-manager deployment before proceeding.\nReplying 'no' (or pressing Enter) will cause an immediate exit and you will have to do the re-installation manually. Proceed?", reason, targetVersion)
	}
	return fmt.Sprintf("%s\nKueue requires installation using %s.\nReplying 'no' will cause an immediate exit and you will have to do the installation manually. Proceed?", reason, targetVersion)
}

func nonInteractiveKueueReinstallError(targetVersion, reason string, kueueInstalled bool) error {
	if kueueInstalled {
		return fmt.Errorf("%s Re-installing Kueue to %s requires an interactive terminal because it deletes all Kueue CRDs and resources cluster-wide. Upgrade or re-install Kueue manually, or set %s=1 to submit without Kueue", reason, targetVersion, disableKueueEnvVar)
	}
	return fmt.Errorf("%s Installing Kueue %s requires an interactive terminal. Install Kueue manually, or set %s=1 to submit without Kueue", reason, targetVersion, disableKueueEnvVar)
}

func (g *GKEOrchestrator) handleKueueReinstallation(targetVersion, reason string, kueueInstalled bool) error {
	if !g.isInteractive() {
		return nonInteractiveKueueReinstallError(targetVersion, reason, kueueInstalled)
	}
	promptMsg := formatKueueReinstallPrompt(targetVersion, reason, kueueInstalled)
	promptFn := shell.PromptYesNo
	if kueueInstalled {
		promptFn = shell.PromptYesNoDefaultNo
	}
	if !promptFn(promptMsg) {
		if kueueInstalled {
			return fmt.Errorf("user declined to re-install Kueue")
		}
		return fmt.Errorf("user declined to install Kueue")
	}

	manifestPath, err := g.prepareKueueManifest(targetVersion)
	if err != nil {
		return err
	}

	verb := "installing"
	if kueueInstalled {
		verb = "reinstalling"
		logging.Info("Proceeding with clean re-installation of Kueue...")
		if err := g.DeleteAllKueueResources(); err != nil {
			return fmt.Errorf("failed to delete Kueue resources: %w", err)
		}
	}

	if err := g.applyAndWaitKueueManifest(manifestPath, targetVersion, verb); err != nil {
		return err
	}
	return g.installKueueResources(defaultClusterQueue, defaultLocalQueue)
}

func (g *GKEOrchestrator) checkKueuePermissions(action, version string) error {
	logging.Info("Verifying cluster permissions for Kueue installation...")
	if missing := g.missingPermissions(addonInstallPermissionChecks); len(missing) > 0 {
		return fmt.Errorf("unable to %s Kueue to version %s: missing required RBAC permissions: [%s]. Please contact your cluster administrator, or set %s=1 to submit without Kueue", action, version, strings.Join(missing, ", "), disableKueueEnvVar)
	}
	return nil
}

func normalizeKueueVersion(version string) string {
	if version == "" {
		return defaultKueueVersion
	}
	if !strings.HasPrefix(version, "v") {
		return "v" + version
	}
	return version
}

func (g *GKEOrchestrator) installKueueOnFreshCluster(targetVersion, clusterName string) error {
	targetVersion = normalizeKueueVersion(targetVersion)
	if err := g.checkDynamicSlicingBlocksKueue(clusterName); err != nil {
		return err
	}
	if g.isOfflineForAddons() {
		return fmt.Errorf("Kueue is not installed and cannot be downloaded %s; pre-install Kueue %s on the cluster first", g.airGapReason(), targetVersion)
	}
	manifestPath, err := g.prepareKueueManifest(targetVersion)
	if err != nil {
		return err
	}
	if err := g.applyAndWaitKueueManifest(manifestPath, targetVersion, "installing"); err != nil {
		return err
	}
	if g.mode != orchestrator.TypeK8s {
		return g.installKueueResources(defaultClusterQueue, defaultLocalQueue)
	}
	logging.Info("Skipping default GKE Kueue ClusterQueue/LocalQueue creation in Kubernetes mode; pass --queue with an admin-created LocalQueue to submit queued jobs.")
	return nil
}

// partialKueueInstallError reports an incomplete Kueue installation without modifying cluster state.
func (g *GKEOrchestrator) partialKueueInstallError(crdInstalled bool) error {
	kubectl := func(args ...string) string { return kubectlCommandLine(g.kubeContext, args...) }
	present, missing := "Deployment kueue-system/kueue-controller-manager", "CRD clusterqueues.kueue.x-k8s.io"
	if crdInstalled {
		present, missing = missing, present
	}
	return fmt.Errorf("Kueue is only partly installed: %s exists (or could not be read), but %s was not found. gcluster made no changes.\n"+
		"Verify your Kueue installation ('%s' / '%s'), ask your cluster administrator to restore or remove the partial install, or set %s=1 to submit without Kueue",
		present, missing,
		kubectl("get", "deployments", "-n", kueueNamespace),
		kubectl("get", "crd", kueueCRDName),
		disableKueueEnvVar)
}

// listKueueWorkloads queries Kueue Workload objects using v1beta2 first and transparently falls back
// to v1beta1 strictly on NotFound/NoMatch errors for compatibility with older Kueue clusters.
func listKueueWorkloads(client dynamic.Interface, ns, uid string) (*unstructured.UnstructuredList, error) {
	listOpts := metav1.ListOptions{
		LabelSelector: fmt.Sprintf("kueue.x-k8s.io/job-uid=%s", uid),
	}
	list := func(ver string) (*unstructured.UnstructuredList, error) {
		ctx, cancel := context.WithTimeout(context.Background(), defaultKubeListTimeout)
		defer cancel()
		return client.Resource(kueueGVR(ver, "workloads")).Namespace(ns).List(ctx, listOpts)
	}
	wlList, err := list(kueueAPIVersion)
	if err == nil || !k8s.IsNotFoundOrNoMatchError(err) {
		return wlList, err
	}
	return list(kueueFallbackAPIVersion)
}

func (g *GKEOrchestrator) classifyKueueRaw(kc KubeClient) (kueueRawProbe, error) {
	var raw kueueRawProbe
	var crdErr, depErr error
	var wg sync.WaitGroup
	wg.Go(func() {
		raw.crdInstalled, raw.crdForbidden, crdErr = probeGVRResourceExists(kc, crdGVR, "Kueue CRD", kueueCRDName, "")
	})
	wg.Go(func() {
		raw.dep, raw.depInstalled, raw.depForbidden, depErr = probeKueueDeploymentWithClient(kc)
	})
	wg.Wait()

	if crdErr != nil {
		return kueueRawProbe{}, fmt.Errorf("failed to verify Kueue CRD status: %w", crdErr)
	}
	if depErr != nil {
		return kueueRawProbe{}, fmt.Errorf("failed to verify Kueue deployment status: %w", depErr)
	}
	return raw, nil
}

func (g *GKEOrchestrator) finalizeKueueProbe(raw kueueRawProbe) kueueAddonProbe {
	crdInstalled, depInstalled := raw.crdInstalled, raw.depInstalled
	confirmedAbsent := false
	if raw.crdForbidden || raw.depForbidden {
		if present, checked := g.probeAPIGroupOnForbidden("kueue.x-k8s.io"); checked {
			confirmedAbsent = !present
			crdInstalled, depInstalled = resolveForbiddenAddonPresence(present, crdInstalled, raw.crdForbidden, depInstalled, raw.depForbidden)
		}
	}
	switch {
	case raw.crdForbidden && !confirmedAbsent:
		logging.Warn("Insufficient RBAC permissions to read Kueue CRD (403 Forbidden). Assuming Kueue is installed in shared cluster.")
	case raw.crdForbidden:
		logging.Info("Kueue API group not registered on this cluster.")
	case raw.crdInstalled:
		logging.Info("Kueue CRD found.")
	default:
		logging.Info("Kueue CRD not found.")
	}
	switch {
	case raw.depForbidden && !confirmedAbsent:
		logging.Warn("Insufficient RBAC permissions to read Kueue deployment in kueue-system (403 Forbidden). Assuming Kueue deployment is installed in shared cluster.")
	case !raw.depInstalled:
		logging.Info("Kueue deployment not found.")
	}
	return g.buildKueueAddonProbe(crdInstalled, depInstalled, raw.depForbidden, raw.dep)
}

func (g *GKEOrchestrator) buildKueueAddonProbe(crdInstalled, depInstalled, depForbidden bool, dep *appsv1.Deployment) kueueAddonProbe {
	switch {
	case crdInstalled && depInstalled:
		var ver string
		if dep != nil {
			logging.Info("Kueue deployment found.")
			if v, errVer := g.getKueueVersion(dep); errVer == nil {
				ver = v
				if g.mode != orchestrator.TypeK8s && ver != "" {
					if _, _, _, ok := parseVersion(ver); !ok {
						logging.Info("Installed Kueue tag %q is not a semantic version; skipping automatic version upgrade check.", ver)
					}
				}
			} else {
				logging.Info("Warning: Unable to determine installed Kueue version: %v", errVer)
			}
		}
		return kueueAddonProbe{
			state:          addonStateInstalled,
			crdExists:      true,
			dep:            dep,
			depForbidden:   depForbidden,
			currentVersion: ver,
		}
	case !crdInstalled && !depInstalled:
		return kueueAddonProbe{state: addonStateMissing}
	default:
		return kueueAddonProbe{
			state:        addonStatePartial,
			crdExists:    crdInstalled,
			dep:          dep,
			depForbidden: depForbidden,
		}
	}
}

func (p kueueAddonProbe) isPresent() bool {
	return p.state == addonStateInstalled || p.state == addonStatePartial || p.crdExists || p.dep != nil
}

func (g *GKEOrchestrator) needsKueueUpgrade(probe kueueAddonProbe) bool {
	return g.mode != orchestrator.TypeK8s && probe.currentVersion != "" && g.isVersionBelow(probe.currentVersion, defaultKueueVersion)
}

func (g *GKEOrchestrator) checkDynamicSlicingBlocksKueue(clusterName string) error {
	if g.mode != orchestrator.TypeK8s {
		if detected, reason := g.checkDynamicSlicingViaGKE(); detected {
			return fmt.Errorf("automatic Kueue installation/modification blocked: cluster %s is set up for Dynamic-Slicing (%s). Automatic installation or modification of Kueue could conflict with custom topology configurations. Please install Kueue and required CRDs manually", clusterName, reason)
		}
	}
	return nil
}

func (g *GKEOrchestrator) verifyKueueWebhookReady(dep *appsv1.Deployment, depForbidden bool) error {
	var err error
	if depForbidden {
		err = g.waitForKueueEndpoints()
	} else {
		err = g.waitForKueueWebhookFast(dep)
	}
	if err != nil {
		cmd := kubectlCommandLine(g.kubeContext, "get", "deployment", kueueControllerDeployment, "-n", kueueNamespace)
		if depForbidden {
			return fmt.Errorf("kueue is installed but currently unhealthy. Ask a cluster administrator to check deployment health with '%s': %w", cmd, err)
		}
		return fmt.Errorf("kueue is installed but currently unhealthy. Please check deployment health with '%s': %w", cmd, err)
	}
	logging.Info("Kueue is already installed.")
	return nil
}

func probeKueueDeploymentWithClient(kc KubeClient) (*appsv1.Deployment, bool, bool, error) {
	obj, err := kc.GetResource(deploymentGVR, kueueNamespace, kueueControllerDeployment)
	switch {
	case err == nil:
		dep, decErr := decodeUnstructured[appsv1.Deployment](obj)
		if decErr != nil {
			return nil, true, false, fmt.Errorf("failed to decode kueue deployment: %w", decErr)
		}
		return dep, true, false, nil
	case k8s.IsNotFoundOrNoMatchError(err):
		return nil, false, false, nil
	case k8s.IsForbiddenError(err):
		return nil, true, true, nil
	default:
		return nil, false, false, fmt.Errorf("failed to check for Kueue deployment: %w", err)
	}
}

// getKueueVersion extracts the deployed version of the Kueue controller from its Deployment object.
func (g *GKEOrchestrator) getKueueVersion(dep *appsv1.Deployment) (string, error) {
	if dep == nil {
		return "", fmt.Errorf("kueue deployment object is nil")
	}
	containers := dep.Spec.Template.Spec.Containers
	if len(containers) == 0 {
		return "", fmt.Errorf("no containers found in Kueue deployment")
	}
	image := strings.TrimSpace(containers[0].Image)
	for _, c := range containers {
		if c.Name == "manager" {
			image = strings.TrimSpace(c.Image)
			break
		}
		if strings.Contains(c.Image, "kueue") {
			image = strings.TrimSpace(c.Image)
		}
	}
	parsed, ok := k8s.ParseImageRef(image)
	if !ok || parsed.Tag == "" {
		return "", fmt.Errorf("no tag found in Kueue image: %s", image)
	}
	return parsed.Tag, nil
}

func (g *GKEOrchestrator) isVersionBelow(current, target string) bool {
	curMajor, curMinor, curPatch, curOK := parseVersion(current)
	defMajor, defMinor, defPatch, defOK := parseVersion(target)
	if !curOK || !defOK {
		return false
	}

	return curMajor < defMajor || (curMajor == defMajor && curMinor < defMinor) || (curMajor == defMajor && curMinor == defMinor && curPatch < defPatch)
}

func parseVersion(v string) (int, int, int, bool) {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(v, "v")
	if v == "" {
		return 0, 0, 0, false
	}
	parts := strings.Split(v, ".")
	if len(parts) < 2 {
		return 0, 0, 0, false
	}
	major, err := strconv.Atoi(parts[0])
	if err != nil {
		return 0, 0, 0, false
	}
	minor, err := strconv.Atoi(parts[1])
	if err != nil {
		return 0, 0, 0, false
	}
	patch := 0
	if len(parts) > 2 {
		patchStr, _, _ := strings.Cut(parts[2], "-")
		patchStr, _, _ = strings.Cut(patchStr, "+")
		p, err := strconv.Atoi(patchStr)
		if err != nil {
			return 0, 0, 0, false
		}
		patch = p
	}
	return major, minor, patch, true
}

// DeleteKueueDeployment deletes the kueue-controller-manager deployment from the cluster.
func (g *GKEOrchestrator) DeleteKueueDeployment() error {
	logging.Info("Deleting Kueue deployment...")
	res := g.kubectl("delete", "deployment", kueueControllerDeployment, "-n", kueueNamespace, "--ignore-not-found")
	if res.ExitCode != 0 {
		return fmt.Errorf("failed to delete Kueue deployment: %s\n%s", res.Stderr, res.Stdout)
	}
	return nil
}

// DeleteAllKueueResources deletes all Kueue custom resources and CRDs from the cluster.
func (g *GKEOrchestrator) DeleteAllKueueResources() error {
	defer g.resetClusterAPICaches()
	resourceList := strings.Join(kueueCRDs, ",")
	logging.Info("Deleting all Kueue custom resources...")
	res := g.kubectl("delete", resourceList, "--all", "--all-namespaces", "--ignore-not-found", "--timeout=60s")
	if res.ExitCode != 0 {
		logging.Info("Warning: Non-zero exit code while deleting Kueue custom resources: %s", res.Stderr)
	}

	logging.Info("Deleting Kueue CRDs...")
	args := append([]string{"delete", "crd", "--ignore-not-found", "--timeout=60s"}, kueueCRDs...)
	res = g.kubectl(args...)
	if res.ExitCode != 0 {
		return fmt.Errorf("failed to delete Kueue CRDs: %s\n%s", res.Stderr, res.Stdout)
	}

	return g.DeleteKueueDeployment()
}

func (g *GKEOrchestrator) waitForKueueWebhookFast(dep *appsv1.Deployment) error {
	if !isKueueDeploymentRolledOut(dep) {
		logging.Info("Waiting up to 10 minutes for the Kueue controller to roll out...")
		res := g.kubectl("rollout", "status", "deployment/"+kueueControllerDeployment, "-n", kueueNamespace, kueueControllerRolloutTimeout)
		if res.ExitCode != 0 {
			if rawErr := kubectlOutputError(res); rawErr != nil && k8s.IsForbiddenError(rawErr) {
				logging.Warn("Insufficient RBAC permissions to check Kueue deployment rollout status in kueue-system (403 Forbidden). Skipping rollout status check.")
				return g.waitForKueueEndpoints()
			}
			podDetails := g.getKueuePodDetails()
			return fmt.Errorf("%w%s", kubectlCommandError("kueue controller manager failed to become ready", res), podDetails)
		}
	}
	return g.waitForKueueEndpoints()
}

func (g *GKEOrchestrator) waitForKueueWebhook() error {
	if err := g.waitForKueueWebhookFast(nil); err != nil {
		return err
	}
	return g.probeKueueWebhookReadiness()
}

const (
	kueueEndpointWaitTimeout  = 2 * time.Minute
	kueueEndpointPollInterval = 3 * time.Second
)

func (g *GKEOrchestrator) waitForKueueEndpoints() error {
	start := time.Now()
	var lastErr error
	for i := 0; i < 40; i++ {
		if i > 0 {
			if time.Since(start)+kueueEndpointPollInterval >= kueueEndpointWaitTimeout {
				break
			}
			time.Sleep(kueueEndpointPollInterval)
		}
		ready, _, err := g.checkServiceEndpointsReady(kueueNamespace, kueueWebhookService)
		if err != nil && !errors.Is(err, errEndpointsUnreadable) {
			return err
		}
		if ready {
			logging.Info("Kueue webhook service endpoints are available.")
			return nil
		}
		if i == 0 {
			logging.Info("Waiting up to 2 minutes for Kueue webhook service endpoints to become ready...")
		}
		lastErr = err
	}
	if lastErr != nil {
		return fmt.Errorf("timed out waiting for kueue-webhook-service endpoints to be available (last error: %w)", lastErr)
	}
	return fmt.Errorf("timed out waiting for kueue-webhook-service endpoints to be available")
}

func (g *GKEOrchestrator) probeKueueWebhookReadiness() error {
	logging.Info("Probing Kueue webhook readiness...")
	probeName := fmt.Sprintf("gcluster-webhook-probe-%d", time.Now().UnixNano())
	probeManifest := fmt.Sprintf("apiVersion: kueue.x-k8s.io/%s\nkind: ResourceFlavor\nmetadata:\n  name: %s\n", kueueAPIVersion, probeName)
	f, err := os.CreateTemp("", "gcluster-webhook-probe-*.yaml")
	if err != nil {
		return fmt.Errorf("failed to create probe manifest file: %w", err)
	}
	probeFile := f.Name()
	defer func() {
		_ = f.Close()
		_ = g.kubectl("delete", "-f", probeFile, "--ignore-not-found")
		_ = os.Remove(probeFile)
	}()

	if _, err := f.Write([]byte(probeManifest)); err != nil {
		return fmt.Errorf("failed to write probe manifest: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("failed to close probe manifest file: %w", err)
	}

	for i := 0; i < 20; i++ {
		res := g.kubectl("apply", "-f", probeFile)
		if res.ExitCode == 0 {
			logging.Info("Kueue webhook is fully operational.")
			return nil
		}
		time.Sleep(5 * time.Second)
	}

	return fmt.Errorf("timed out waiting for Kueue webhook to become operational")
}

func (g *GKEOrchestrator) getKueuePodDetails() string {
	podRes := g.kubectl("get", "pods", "-n", kueueNamespace, "-l", "control-plane=controller-manager", "-o", "json", kubectlReadTimeout)
	if podRes.ExitCode != 0 {
		return ""
	}
	var podList corev1.PodList
	if err := json.Unmarshal([]byte(podRes.Stdout), &podList); err != nil {
		return ""
	}
	var b strings.Builder
	for _, pod := range podList.Items {
		if msg := podProblem(pod); msg != "" {
			fmt.Fprintf(&b, "\n  - Pod %s: %s", pod.Name, msg)
		}
	}
	return b.String()
}

// -----------------------------------------------------------------------------
// 4. Kueue Priority Classes
// -----------------------------------------------------------------------------

func (g *GKEOrchestrator) validatePriorityClassForMode(requested string) error {
	if requested == "" {
		return nil
	}
	if g.mode == orchestrator.TypeK8s {
		return g.validateK8sPriorityClass(requested)
	}
	return g.ensureAndValidatePriorityClass(requested)
}

// validateK8sPriorityClass validates --priority in TypeK8s mode using a read-only check
// without installing default PriorityClasses. 403 Forbidden warns and proceeds; missing fails fast.
func (g *GKEOrchestrator) validateK8sPriorityClass(requested string) error {
	if errs := validation.IsDNS1123Subdomain(requested); len(errs) > 0 {
		return fmt.Errorf("invalid priority class name %q: %s", requested, strings.Join(errs, "; "))
	}
	kc, err := g.requireKubeClient()
	if err != nil {
		return fmt.Errorf("failed to verify PriorityClass %q: %w", requested, err)
	}
	exists, _, err := checkGVRResourceExists(kc, priorityClassGVR, "priorityclass", requested, "")
	if err != nil {
		return fmt.Errorf("failed to verify PriorityClass %q: %w", requested, err)
	}
	if !exists {
		return fmt.Errorf("priority class %q does not exist in the cluster; run '%s' to view available priority classes", requested, kubectlCommandLine(g.kubeContext, "get", "priorityclasses"))
	}
	return nil
}

func (g *GKEOrchestrator) getClusterPriorityClasses() ([]string, error) {
	kc, err := g.requireKubeClient()
	if err != nil {
		return nil, fmt.Errorf("failed to list priority classes: %w", err)
	}
	items, err := kc.ListResources(priorityClassGVR, "", "", "")
	if err != nil {
		return nil, fmt.Errorf("failed to list priority classes: %w", err)
	}
	names := make([]string, 0, len(items))
	for i := range items {
		if name := strings.TrimSpace(items[i].GetName()); name != "" {
			names = append(names, name)
		}
	}
	return names, nil
}

func hasUserPriorityClasses(existing []string) bool {
	for _, name := range existing {
		if strings.HasPrefix(name, "system-") || strings.HasPrefix(name, "gke-") {
			continue
		}
		logging.Info("Pre-existing PriorityClass '%s' found. Skipping default PriorityClass installation.", name)
		return true
	}
	return false
}

func (g *GKEOrchestrator) installPriorityClasses() error {
	logging.Info("Installing Kueue PriorityClasses...")
	tmpl, err := k8s.ParseYAMLTemplate(g.gkeCustomTemplatesPath, "priority_classes.tmpl")
	if err != nil {
		return err
	}

	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, nil); err != nil {
		return fmt.Errorf("failed to execute priority_classes template: %w", err)
	}

	logging.Info("Applying Kueue priority classes...")
	if err := g.applyManifests(buf.Bytes(), "kueue_priority_classes.yaml", ""); err != nil {
		return fmt.Errorf("failed to apply Kueue priority classes: %w", err)
	}

	return nil
}

// EnsurePriorityClassesInstalled ensures default priority classes are applied if no custom ones exist.
func (g *GKEOrchestrator) EnsurePriorityClassesInstalled() error {
	existing, err := g.getClusterPriorityClasses()
	if err != nil {
		if k8s.IsForbiddenError(err) {
			logging.Warn("Insufficient RBAC permissions to list priority classes (403 Forbidden). Skipping default PriorityClass installation.")
			return nil
		}
		return err
	}
	if hasUserPriorityClasses(existing) {
		return nil
	}
	logging.Info("No user-defined PriorityClasses found. Installing defaults...")
	return g.installPriorityClasses()
}

func (g *GKEOrchestrator) ensureAndValidatePriorityClass(requested string) error {
	if requested == "" {
		return nil
	}
	existing, err := g.getClusterPriorityClasses()
	if err != nil {
		if k8s.IsForbiddenError(err) {
			logging.Warn("Insufficient RBAC permissions to list priority classes (403 Forbidden). Skipping PriorityClass install/validation for %q.", requested)
			return nil
		}
		return err
	}
	if !hasUserPriorityClasses(existing) {
		logging.Info("No user-defined PriorityClasses found. Installing defaults...")
		if err := g.installPriorityClasses(); err != nil {
			return err
		}
		if existing, err = g.getClusterPriorityClasses(); err != nil {
			return err
		}
	}
	if !slices.Contains(existing, requested) {
		return fmt.Errorf("priority class %q does not exist in the cluster. Available priority classes are: %v", requested, existing)
	}
	return nil
}

// -----------------------------------------------------------------------------
// 5. Kueue ResourceFlavors & Capacity Calculations
// -----------------------------------------------------------------------------

// EnsureResourceFlavors ensures that Kueue ResourceFlavors exist for all cluster capacity flavors.
func (g *GKEOrchestrator) EnsureResourceFlavors() error {
	logging.Info("Ensuring Kueue ResourceFlavors exist...")
	if err := g.ensureClusterCapacity(); err != nil {
		return err
	}
	kc, err := g.requireKubeClient()
	if err != nil {
		return fmt.Errorf("failed to list resource flavors: %w", err)
	}
	items, err := g.listResourceFlavorsCached(kc)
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

	names := slices.Sorted(maps.Keys(g.capacity.Flavors))
	for _, name := range names {
		fc := g.capacity.Flavors[name]
		if existingFlavors[name] {
			continue
		}
		logging.Info("Ensuring ResourceFlavor '%s'...", name)
		rfBytes, err := g.renderResourceFlavor(name, fc.NodeLabels)
		if err != nil {
			return fmt.Errorf("failed to render ResourceFlavor %s: %w", name, err)
		}
		err = g.applyManifests(rfBytes, fmt.Sprintf("resource-flavor-%s.yaml", name), "")
		g.invalidateResourceFlavorsCache()
		if err != nil {
			return wrapKueueApplyError(fmt.Sprintf("ResourceFlavor %s", name), g.resolvedKueueAPIVersion(), err)
		}
	}
	return nil
}

func wrapKueueV1Beta2ApplyError(resource string, err error) error {
	return wrapKueueApplyError(resource, kueueAPIVersion, err)
}

func wrapKueueApplyError(resource, apiVer string, err error) error {
	if isAPIVersionMissing(err) {
		return fmt.Errorf("failed to apply %s (kueue.x-k8s.io/%s): the installed Kueue version does not serve API %s; pass --queue with an existing LocalQueue, upgrade Kueue to %s+, or set %s=1: %w",
			resource, apiVer, apiVer, defaultKueueVersion, disableKueueEnvVar, err)
	}
	return fmt.Errorf("failed to apply %s: %w", resource, err)
}

func (g *GKEOrchestrator) renderResourceFlavor(name string, nodeLabels map[string]string) ([]byte, error) {
	rfMap := map[string]interface{}{
		"apiVersion": "kueue.x-k8s.io/" + g.resolvedKueueAPIVersion(),
		"kind":       "ResourceFlavor",
		"metadata": map[string]interface{}{
			"name": name,
		},
	}
	if len(nodeLabels) > 0 {
		filteredLabels := make(map[string]string)
		// Omit instance-specific slice and topology labels to keep ResourceFlavor generic across TPU node pools.
		for k, v := range nodeLabels {
			if k != tpuTopologyLabel &&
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

func (g *GKEOrchestrator) installKueueResources(cqName string, lqName string) error {
	logging.Info("Installing Kueue resources (ClusterQueue, LocalQueue)...")

	if err := g.EnsureResourceFlavors(); err != nil {
		return err
	}

	if err := g.EnsurePriorityClassesInstalled(); err != nil {
		return err
	}

	// Install ClusterQueue
	clusterQueueBytes, err := g.renderClusterQueue(cqName)
	if err != nil {
		return err
	}
	if err := g.applyManifests(clusterQueueBytes, clusterQueueManifestFile, ""); err != nil {
		return err
	}

	// Install LocalQueue in target namespace (falling back to "default").
	targetNS := cmp.Or(strings.TrimSpace(g.namespace), "default")
	localQueueBytes, err := g.renderLocalQueueInNamespace(lqName, cqName, targetNS)
	if err != nil {
		return err
	}
	if err := g.applyManifests(localQueueBytes, localQueueManifestFile, ""); err != nil {
		return err
	}
	g.setLocalQueueClusterQueue(targetNS, lqName, cqName)

	logging.Info("Kueue resources installed successfully.")
	return nil
}

func (g *GKEOrchestrator) renderLocalQueueInNamespace(lqName, cqName, ns string) ([]byte, error) {
	localQueueTmpl, err := k8s.ParseYAMLTemplate(g.gkeCustomTemplatesPath, localQueueTemplateFile)
	if err != nil {
		return nil, fmt.Errorf("failed to parse %s: %w", localQueueTemplateFile, err)
	}
	var localQueueBuf bytes.Buffer
	if err := localQueueTmpl.Execute(&localQueueBuf, struct {
		Namespace        string
		LocalQueueName   string
		ClusterQueueName string
	}{ns, lqName, cqName}); err != nil {
		return nil, fmt.Errorf("failed to execute %s template: %w", localQueueTemplateFile, err)
	}
	return localQueueBuf.Bytes(), nil
}

func (g *GKEOrchestrator) isResourceActive(staticAmount int, napLimitKey string) bool {
	return staticAmount > 0 || (g.napEnabled && g.napLimits[napLimitKey] > 0)
}

func (g *GKEOrchestrator) isAccelActive(staticAmount int, napLimitKey string, lowerFname string, flavorSub string) bool {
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

	fnames := slices.Sorted(maps.Keys(g.capacity.Flavors))
	for _, fname := range fnames {
		fc := g.capacity.Flavors[fname]
		lowerFname := strings.ToLower(fname)
		if g.isResourceActive(fc.CPUs, "cpu") {
			coveredMap["cpu"] = true
		}
		if g.isResourceActive(fc.MemoryGi, "memory") {
			coveredMap["memory"] = true
		}
		if !isPathwaysFlavorName(fname) {
			if g.isAccelActive(fc.GPUs, "nvidia.com/gpu", lowerFname, "nvidia") {
				coveredMap["nvidia.com/gpu"] = true
			}
			if g.isAccelActive(fc.TPUs, "google.com/tpu", lowerFname, "tpu") {
				coveredMap["google.com/tpu"] = true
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
	return config.IsTPU(cleanName) || strings.Contains(strings.ToLower(fname), "tpu")
}

func isGPUFlavor(fname string) bool {
	return strings.Contains(strings.ToLower(fname), "nvidia")
}

func (g *GKEOrchestrator) getNAPNominalQuota(resName string, fname string) (interface{}, bool) {
	// GKE NAP cannot auto-provision nodes into a static node-pool-pinned Pathways head flavor.
	if !g.napEnabled || isPathwaysFlavorName(fname) {
		return nil, false
	}
	lookupKey := resName
	if resName == "nvidia.com/gpu" || resName == "google.com/tpu" {
		specificKey := strings.TrimPrefix(fname, "flavor-")
		if _, ok := g.napLimits[specificKey]; ok {
			lookupKey = specificKey
		}
	}
	limit, ok := g.napLimits[lookupKey]
	if !ok {
		return nil, false
	}
	if resName == "google.com/tpu" && !isTPUFlavor(fname) {
		return 0, true
	}
	if resName == "nvidia.com/gpu" && !isGPUFlavor(fname) {
		return 0, true
	}
	if resName == "memory" {
		return fmt.Sprintf("%dG", limit), true
	}
	return limit, true
}

func getStaticNominalQuota(resName string, fc FlavorCapacity) interface{} {
	switch resName {
	case "cpu":
		return fc.CPUs
	case "memory":
		return fmt.Sprintf("%dGi", fc.MemoryGi)
	case "nvidia.com/gpu":
		return fc.GPUs
	case "google.com/tpu":
		return fc.TPUs
	default:
		return 0
	}
}

func (g *GKEOrchestrator) getNominalQuota(resName string, fc FlavorCapacity, fname string) interface{} {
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

func hasPathwaysFlavor(flavors map[string]FlavorCapacity) bool {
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
	fnames := slices.SortedFunc(maps.Keys(g.capacity.Flavors), compareKueueFlavors)

	for _, fname := range fnames {
		fc := g.capacity.Flavors[fname]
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
		"apiVersion": "kueue.x-k8s.io/" + kueueAPIVersion,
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

func (g *GKEOrchestrator) buildFlavorResources(coveredMap map[string]bool, fc FlavorCapacity, fname string) []map[string]interface{} {
	resList := slices.Sorted(maps.Keys(coveredMap))

	var resources []map[string]interface{}
	hasPathways := hasPathwaysFlavor(g.capacity.Flavors)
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
