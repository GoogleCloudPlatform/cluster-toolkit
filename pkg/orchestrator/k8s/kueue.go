// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package k8s

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/shell"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
)

// DefaultKueueVersion is the fallback version of Kueue to install and the minimum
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
//     configured (v0.21+, see PR #6889 / kubernetes-sigs/kueue#18632).
//  2. Raising DefaultKueueVersion raises the needsKueueUpgrade floor, forcing
//     destructive deleteAllKueueResources() reinstalls (or non-interactive
//     failures) on existing clusters running v0.15.2+.
const DefaultKueueVersion = "v0.15.2"

const (
	DefaultLocalQueue    = "default"
	DefaultClusterQueue  = "default"
	multisliceLocalQueue = "multislice-queue"

	kueueNamespace            = "kueue-system"
	KueueCRDName              = "clusterqueues.kueue.x-k8s.io"
	kueueControllerDeployment = "kueue-controller-manager"
	kueueWebhookService       = "kueue-webhook-service"

	// kueueTopologyAlphaAPIVersion is the legacy Topology API version used by Kueue v0.10-v0.14.
	kueueTopologyAlphaAPIVersion = "v1alpha1"

	localQueueTemplateFile        = "local_queue.tmpl"
	kueueControllerRolloutTimeout = "--timeout=600s"

	kueueEndpointWaitTimeout  = 2 * time.Minute
	kueueEndpointPollInterval = 3 * time.Second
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
func (c *Client) kueueVersionsFor(resource string) []string {
	defaults := []string{KueueAPIVersion, kueueFallbackAPIVersion}
	if resource == "topologies" {
		defaults = []string{KueueAPIVersion, kueueFallbackAPIVersion, kueueTopologyAlphaAPIVersion}
	}
	c.kueueMu.Lock()
	cached := c.kueueAPIVer
	if resource == "topologies" {
		cached = c.kueueTopologyAPIVer
	}
	c.kueueMu.Unlock()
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

func (c *Client) recordKueueVersion(resource, version string) {
	if version == "" {
		return
	}
	c.kueueMu.Lock()
	if resource == "topologies" {
		c.kueueTopologyAPIVer = version
	} else {
		c.kueueAPIVer = version
	}
	c.kueueMu.Unlock()
}

// ResolvedKueueAPIVersion returns the cached Kueue API version or KueueAPIVersion when none is pinned.
func (c *Client) ResolvedKueueAPIVersion() string {
	c.kueueMu.Lock()
	ver := c.kueueAPIVer
	c.kueueMu.Unlock()
	return cmp.Or(ver, KueueAPIVersion)
}

// InvalidateResourceFlavorsCache clears the session-cached ResourceFlavor list.
func (c *Client) InvalidateResourceFlavorsCache() {
	c.kueueMu.Lock()
	c.resourceFlavorsCached = false
	c.resourceFlavors = nil
	c.kueueMu.Unlock()
}

// CachedResourceFlavorObject returns a deep copy of a cached ResourceFlavor object by name, or nil if absent.
func (c *Client) CachedResourceFlavorObject(flavorName string) map[string]any {
	c.kueueMu.Lock()
	defer c.kueueMu.Unlock()
	for i := range c.resourceFlavors {
		if c.resourceFlavors[i].GetName() == flavorName && c.resourceFlavors[i].Object != nil {
			return c.resourceFlavors[i].DeepCopy().Object
		}
	}
	return nil
}

// ListResourceFlavorsCached returns cluster-wide Kueue ResourceFlavors, caching successful
// responses for the submission session (errors are never cached).
func (c *Client) ListResourceFlavorsCached(kc KubeClient) ([]unstructured.Unstructured, error) {
	c.kueueMu.Lock()
	if c.resourceFlavorsCached {
		cached := slices.Clone(c.resourceFlavors)
		c.kueueMu.Unlock()
		return cached, nil
	}
	c.kueueMu.Unlock()

	items, err := c.ListKueueResource(kc, "resourceflavors", "", "")
	if err != nil {
		return nil, err
	}

	c.kueueMu.Lock()
	c.resourceFlavorsCached = true
	c.resourceFlavors = slices.Clone(items)
	c.kueueMu.Unlock()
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

// ListKueueResource lists Kueue resources via KubeClient, falling back across API versions
// strictly on NotFound/NoMatch (API version absent).
func (c *Client) ListKueueResource(kc KubeClient, resource, namespace, labelSelector string) ([]unstructured.Unstructured, error) {
	ns, err := validateKueueNamespace(resource, namespace)
	if err != nil {
		return nil, err
	}
	var lastErr error
	for _, ver := range c.kueueVersionsFor(resource) {
		items, err := kc.ListResources(KueueGVR(ver, resource), ns, labelSelector, "")
		if err == nil {
			c.recordKueueVersion(resource, ver)
			return items, nil
		}
		lastErr = err
		if !IsNotFoundOrNoMatchError(err) {
			return nil, err
		}
	}
	return nil, lastErr
}

// GetKueueResource gets a named Kueue resource via KubeClient, falling back across API versions
// strictly when the API version itself is absent (never on named-object 404 or 403 Forbidden).
func (c *Client) GetKueueResource(kc KubeClient, resource, namespace, name string) (*unstructured.Unstructured, error) {
	if strings.TrimSpace(name) == "" {
		return nil, fmt.Errorf("kueue %s name cannot be empty", resource)
	}
	ns, err := validateKueueNamespace(resource, namespace)
	if err != nil {
		return nil, err
	}
	var lastErr error
	for _, ver := range c.kueueVersionsFor(resource) {
		obj, err := kc.GetResource(KueueGVR(ver, resource), ns, name)
		if err == nil {
			c.recordKueueVersion(resource, ver)
			return obj, nil
		}
		lastErr = err
		if IsAPIVersionMissing(err) {
			continue
		}
		if apierrors.IsNotFound(err) {
			c.recordKueueVersion(resource, ver)
		}
		return nil, err
	}
	return nil, lastErr
}

// SetLocalQueueClusterQueue caches the ClusterQueue bound to a LocalQueue in ns.
func (c *Client) SetLocalQueueClusterQueue(ns, lqName, cqName string) {
	lqName = strings.TrimSpace(lqName)
	if lqName == "" {
		return
	}
	c.kueueMu.Lock()
	defer c.kueueMu.Unlock()
	if c.localQueueClusterQueues == nil {
		c.localQueueClusterQueues = make(map[string]string)
	}
	c.localQueueClusterQueues[ns+"/"+lqName] = cmp.Or(strings.TrimSpace(cqName), lqName)
}

func (c *Client) cacheLocalQueueClusterQueue(ns string, obj *unstructured.Unstructured) {
	if obj == nil {
		return
	}
	specCQ, _, _ := unstructured.NestedString(obj.Object, "spec", "clusterQueue")
	c.SetLocalQueueClusterQueue(ns, obj.GetName(), specCQ)
}

// ClearQueueIfKueueDisabled clears job.KueueQueueName with a warning when Kueue is disabled or absent.
func (c *Client) ClearQueueIfKueueDisabled(job *orchestrator.JobDefinition) bool {
	if c.KueueEnabled() {
		return false
	}
	if job.KueueQueueName != "" {
		logging.Warn("--queue %q was specified, but Kueue is not installed or is disabled; omitting kueue.x-k8s.io/queue-name.", job.KueueQueueName)
		job.KueueQueueName = ""
	}
	return true
}

// configureK8sKueueEnvironment resolves Kueue queueing on generic Kubernetes clusters where Kueue is installed,
// without creating or mutating ClusterQueues/LocalQueues.
func (c *Client) configureK8sKueueEnvironment(job *orchestrator.JobDefinition, ns string) error {
	if job.KueueQueueName != "" {
		return c.resolveExplicitK8sLocalQueue(job, ns)
	}

	queues, err := c.ListLocalQueues(ns)
	if err != nil {
		if IsNotFoundOrNoMatchError(err) {
			logging.Info("Kueue LocalQueue API is not available in namespace %q; omitting kueue.x-k8s.io/queue-name and submitting unqueued.", ns)
			job.KueueQueueName = ""
			return nil
		}
		if IsForbiddenError(err) || job.DryRunManifest != "" {
			logging.Warn("Unable to list Kueue LocalQueues in namespace %q (%s); omitting kueue.x-k8s.io/queue-name.", ns, FirstLine(err.Error()))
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

func (c *Client) collectAndCacheLocalQueues(ns string, items []unstructured.Unstructured) []string {
	queues := make([]string, 0, len(items))
	for i := range items {
		name := strings.TrimSpace(items[i].GetName())
		if name == "" {
			continue
		}
		queues = append(queues, name)
		c.cacheLocalQueueClusterQueue(ns, &items[i])
	}
	return queues
}

func (c *Client) resolveExplicitK8sLocalQueue(job *orchestrator.JobDefinition, ns string) error {
	cleanName, err := parseKueueQueueName(job.KueueQueueName)
	if err != nil {
		return err
	}
	if job.DryRunManifest == "" {
		if err := c.verifyExplicitK8sLocalQueueExists(cleanName, ns); err != nil {
			return err
		}
	}
	logging.Info("Using provided Kueue LocalQueue: %s", cleanName)
	job.KueueQueueName = cleanName
	return nil
}

func (c *Client) verifyExplicitK8sLocalQueueExists(cleanName, ns string) error {
	kc, err := c.RequireKubeClient()
	if err != nil {
		return fmt.Errorf("failed to check if LocalQueue %q exists in namespace %q: %w", cleanName, ns, err)
	}
	obj, err := c.GetKueueResource(kc, "localqueues", ns, cleanName)
	switch {
	case err == nil:
		c.cacheLocalQueueClusterQueue(ns, obj)
		return nil
	case IsForbiddenError(err):
		logging.Warn("Insufficient RBAC permissions to read localqueue %s (403 Forbidden). Assuming it exists.", cleanName)
		return nil
	case !IsNotFoundOrNoMatchError(err):
		return fmt.Errorf("failed to check if LocalQueue %q exists in namespace %q: %w", cleanName, ns, err)
	}
	available, listErr := c.ListLocalQueues(ns)
	if listErr != nil && !IsNotFoundOrNoMatchError(listErr) {
		logging.Warn("Could not list available LocalQueues in namespace %q: %v", ns, listErr)
	}
	if len(available) > 0 {
		return fmt.Errorf("LocalQueue %q does not exist in namespace %q (available: %s); specify an existing LocalQueue with --queue or ask your cluster administrator to create it", cleanName, ns, strings.Join(available, ", "))
	}
	return fmt.Errorf("LocalQueue %q does not exist in namespace %q; ask your cluster administrator to create it or omit --queue to submit unqueued", cleanName, ns)
}

// ExtractURIPart returns the path segment immediately following key in a slash-delimited URI or URL.
// Comparison is case-insensitive.
// E.g., ExtractURIPart("projects/p/regions/r/resourcePolicies/name", "regions") -> "r".
func ExtractURIPart(uri, key string) string {
	uri = strings.TrimSuffix(strings.TrimSpace(uri), "/")
	for {
		part, rest, found := strings.Cut(uri, "/")
		if strings.EqualFold(part, key) {
			val, _, _ := strings.Cut(rest, "/")
			return val
		}
		if !found {
			break
		}
		uri = rest
	}
	return ""
}

// parseKueueQueueName extracts and validates the Kueue LocalQueue name.
// Supports bare names ("my-queue") and resource paths ("namespaces/default/localQueues/my-queue").
func parseKueueQueueName(raw string) (string, error) {
	queueName := strings.TrimSuffix(strings.TrimSpace(raw), "/")
	if strings.Contains(queueName, "/") {
		queueName = ExtractURIPart(queueName, "localQueues")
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

// ResolveKueueQueue resolves which Kueue LocalQueue to use for job submission.
// The returned bool is true when the queue name was auto-discovered from an
// existing LocalQueue list in the namespace (so callers don't need to re-fetch it).
func (c *Client) ResolveKueueQueue(requestedQueueName, ns string) (string, bool, error) {
	if requestedQueueName != "" {
		cleanName, err := parseKueueQueueName(requestedQueueName)
		if err != nil {
			return "", false, err
		}
		logging.Info("Using provided Kueue LocalQueue: %s", cleanName)
		return cleanName, false, nil
	}

	queues, err := c.ListLocalQueues(ns)
	if err != nil {
		return "", false, fmt.Errorf("failed to query LocalQueues in namespace %s: %w", ns, err)
	}
	if len(queues) == 0 {
		logging.Info("No LocalQueues found. Defaulting to '%s'.", DefaultLocalQueue)
		return DefaultLocalQueue, false, nil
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
	if slices.Contains(queues, DefaultLocalQueue) {
		logging.Info("Multiple LocalQueues found %v. Defaulting to standard LocalQueue '%s'.", queues, DefaultLocalQueue)
		return DefaultLocalQueue, nil
	}
	if slices.Contains(queues, multisliceLocalQueue) {
		logging.Info("Multiple LocalQueues found %v. Defaulting to '%s'.", queues, multisliceLocalQueue)
		return multisliceLocalQueue, nil
	}
	return "", fmt.Errorf("multiple LocalQueues found (%v) and no standard '%s' or '%s' present. Please specify which one to use using --queue flag", queues, DefaultLocalQueue, multisliceLocalQueue)
}

// ListLocalQueues returns a slice of existing LocalQueue names in the given namespace.
func (c *Client) ListLocalQueues(ns string) ([]string, error) {
	kc, err := c.RequireKubeClient()
	if err != nil {
		return nil, err
	}
	items, err := c.ListKueueResource(kc, "localqueues", ns, "")
	if err != nil {
		return nil, err
	}
	return c.collectAndCacheLocalQueues(ns, items), nil
}

// CheckLocalQueueExists checks if a LocalQueue with the given name exists in the namespace.
// 403 Forbidden propagates as an error (callers rely on it to surface RBAC restrictions).
func (c *Client) CheckLocalQueueExists(name, ns string) (bool, error) {
	kc, err := c.RequireKubeClient()
	if err != nil {
		return false, fmt.Errorf("failed to check localqueue status: %w", err)
	}
	obj, err := c.GetKueueResource(kc, "localqueues", ns, name)
	if err == nil {
		c.cacheLocalQueueClusterQueue(ns, obj)
		return true, nil
	}
	if IsNotFoundOrNoMatchError(err) {
		return false, nil
	}
	return false, fmt.Errorf("failed to check localqueue status: %w", err)
}

// CheckClusterQueueExists checks if a ClusterQueue with the given name exists in the cluster.
// 403 Forbidden propagates as an error so callers can emit an actionable RBAC message.
func (c *Client) CheckClusterQueueExists(name string) (bool, error) {
	kc, err := c.RequireKubeClient()
	if err != nil {
		return false, fmt.Errorf("failed to check clusterqueue status: %w", err)
	}
	_, err = c.GetKueueResource(kc, "clusterqueues", "", name)
	if err == nil {
		return true, nil
	}
	if IsNotFoundOrNoMatchError(err) {
		return false, nil
	}
	if IsForbiddenError(err) {
		return false, fmt.Errorf("insufficient RBAC permissions to read ClusterQueue %q (403 Forbidden): %w", name, err)
	}
	return false, fmt.Errorf("failed to check clusterqueue status: %w", err)
}

func RequiredResourceLabel(needCPU, needMem bool) string {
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

// LookupLocalQueueClusterQueue resolves localQueueName in ns to its bound ClusterQueue name,
// reusing the kueueMu-guarded session cache when populated and returning raw client errors
// so callers can apply their own 403/404 handling.
func (c *Client) LookupLocalQueueClusterQueue(localQueueName, ns string) (string, error) {
	c.kueueMu.Lock()
	cached, ok := c.localQueueClusterQueues[ns+"/"+localQueueName]
	c.kueueMu.Unlock()
	if ok && cached != "" {
		return cached, nil
	}
	kc, err := c.RequireKubeClient()
	if err != nil {
		return "", err
	}
	obj, err := c.GetKueueResource(kc, "localqueues", ns, localQueueName)
	if err != nil {
		return "", err
	}
	var specCQ string
	if obj != nil {
		specCQ, _, _ = unstructured.NestedString(obj.Object, "spec", "clusterQueue")
	}
	resolved := cmp.Or(strings.TrimSpace(specCQ), localQueueName)
	c.SetLocalQueueClusterQueue(ns, localQueueName, resolved)
	return resolved, nil
}

// GetClusterQueueName inspects a LocalQueue to retrieve the name of its bound ClusterQueue,
// reusing the per-submission cache populated during LocalQueue discovery when available.
func (c *Client) GetClusterQueueName(localQueueName, ns string) (string, error) {
	resolved, err := c.LookupLocalQueueClusterQueue(localQueueName, ns)
	if err != nil {
		if IsForbiddenError(err) {
			logging.Warn("Insufficient RBAC permissions to read LocalQueue %q in namespace %q (403 Forbidden). Skipping ClusterQueue resource coverage validation.", localQueueName, ns)
			return "", nil
		}
		return "", fmt.Errorf("failed to find clusterqueue for %s in namespace %s: %w", localQueueName, ns, err)
	}
	return resolved, nil
}

// CheckClusterQueueCoverage inspects a ClusterQueue and reports which required resources are missing,
// returning the fetched ClusterQueue object so callers can reuse it without a second API read.
func (c *Client) CheckClusterQueueCoverage(cqName string, needCPU, needMem bool) (missingCPU, missingMem, isEmpty bool, cqObj *unstructured.Unstructured, err error) {
	kc, err := c.RequireKubeClient()
	if err != nil {
		return false, false, false, nil, fmt.Errorf("failed to get clusterqueue %s: %w", cqName, err)
	}
	obj, err := c.GetKueueResource(kc, "clusterqueues", "", cqName)
	if err != nil {
		if IsForbiddenError(err) {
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

// RenderLocalQueueInNamespace renders local_queue.tmpl for lqName targeting cqName in ns.
func (c *Client) RenderLocalQueueInNamespace(lqName, cqName, ns string) ([]byte, error) {
	localQueueTmpl, err := parseYAMLTemplate(c.CustomTemplatesPath, localQueueTemplateFile, false)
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

// WrapKueueApplyError wraps a Kueue resource apply error with version-mismatch guidance when the API version is absent.
func WrapKueueApplyError(resource, apiVer string, err error) error {
	if IsAPIVersionMissing(err) {
		return fmt.Errorf("failed to apply %s (kueue.x-k8s.io/%s): the installed Kueue version does not serve API %s; pass --queue with an existing LocalQueue, upgrade Kueue to %s+, or set %s=1: %w",
			resource, apiVer, apiVer, DefaultKueueVersion, DisableKueueEnvVar, err)
	}
	return fmt.Errorf("failed to apply %s: %w", resource, err)
}

// --- Kueue installation, upgrade, readiness, and cleanup ---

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

func (c *Client) injectKueueControllerTolerations(data map[interface{}]interface{}) {
	podSpec, _, ok := matchDeploymentPodSpec(data, kueueControllerDeployment)
	if !ok {
		return
	}
	c.appendControllerTolerations(podSpec)
}

func (c *Client) prepareKueueManifest(targetVersion string) (string, error) {
	kueueManifestsURL := fmt.Sprintf("https://github.com/kubernetes-sigs/kueue/releases/download/%s/manifests.yaml", targetVersion)
	manifestBytes, err := c.downloadManifests(kueueManifestsURL)
	if err != nil {
		return "", err
	}
	cleanedManifests, err := c.cleanAndProcessManifests(manifestBytes, c.injectKueueControllerTolerations)
	if err != nil {
		return "", err
	}
	return writeGeneratedManifest(cleanedManifests, scopedManifestFile("kueue", c.KubeContext))
}

func (c *Client) applyAndWaitKueueManifest(manifestPath, targetVersion, verb string) error {
	logging.Info("Installing Kueue version %s...", targetVersion)
	if err := c.applyManifestFile(manifestPath); err != nil {
		return fmt.Errorf("%w\nTo finish %s Kueue %s from the saved manifest, run:\n  %s",
			err, verb, targetVersion, KubectlCommandLine(c.KubeContext, "apply", "-f", manifestPath))
	}
	logging.Info("Kueue components applied successfully.")
	return c.waitForKueueWebhook()
}

func formatKueueReinstallPrompt(targetVersion, reason string, kueueInstalled bool) string {
	if kueueInstalled {
		return fmt.Sprintf("%s\nKueue requires re-installation using %s.\nWARNING: This deletes all Kueue CRDs and custom resources across all namespaces (including ClusterQueues, LocalQueues, ResourceFlavors, Topologies, and all queued/suspended workloads) as well as the kueue-controller-manager deployment before proceeding.\nReplying 'no' (or pressing Enter) will cause an immediate exit and you will have to do the re-installation manually. Proceed?", reason, targetVersion)
	}
	return fmt.Sprintf("%s\nKueue requires installation using %s.\nReplying 'no' will cause an immediate exit and you will have to do the installation manually. Proceed?", reason, targetVersion)
}

func nonInteractiveKueueReinstallError(targetVersion, reason string, kueueInstalled bool) error {
	if kueueInstalled {
		return fmt.Errorf("%s Re-installing Kueue to %s requires an interactive terminal because it deletes all Kueue CRDs and resources cluster-wide. Upgrade or re-install Kueue manually, or set %s=1 to submit without Kueue", reason, targetVersion, DisableKueueEnvVar)
	}
	return fmt.Errorf("%s Installing Kueue %s requires an interactive terminal. Install Kueue manually, or set %s=1 to submit without Kueue", reason, targetVersion, DisableKueueEnvVar)
}

// reinstallKueue prompts for confirmation, downloads targetVersion, removes existing Kueue resources when
// kueueInstalled is true, and applies/waits for the Kueue controller webhook.
func (c *Client) reinstallKueue(targetVersion, reason string, kueueInstalled bool) error {
	if !c.IsInteractive() {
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

	manifestPath, err := c.prepareKueueManifest(targetVersion)
	if err != nil {
		return err
	}

	verb := "installing"
	if kueueInstalled {
		verb = "reinstalling"
		logging.Info("Proceeding with clean re-installation of Kueue...")
		if err := c.deleteAllKueueResources(); err != nil {
			return fmt.Errorf("failed to delete Kueue resources: %w", err)
		}
	}

	return c.applyAndWaitKueueManifest(manifestPath, targetVersion, verb)
}

// UpgradeKueue executes a planned Kueue upgrade from decision.
func (c *Client) UpgradeKueue(decision AddonDecision) error {
	reason := fmt.Sprintf("Current Kueue version %s is below target %s.", decision.kueueProbe.currentVersion, DefaultKueueVersion)
	return c.reinstallKueue(DefaultKueueVersion, reason, decision.kueueProbe.isPresent())
}

// InstallKueue downloads, cleans, applies, and waits for Kueue controller manifests on a fresh cluster.
func (c *Client) InstallKueue(targetVersion string) error {
	targetVersion = normalizeKueueVersion(targetVersion)
	if c.isOfflineForAddons() {
		return fmt.Errorf("Kueue is not installed and cannot be downloaded %s; pre-install Kueue %s on the cluster first", c.airGapReason(), targetVersion) //nolint:staticcheck // Kueue is a proper noun
	}
	manifestPath, err := c.prepareKueueManifest(targetVersion)
	if err != nil {
		return err
	}
	return c.applyAndWaitKueueManifest(manifestPath, targetVersion, "installing")
}

func (c *Client) checkKueuePermissions(action, version string) error {
	logging.Info("Verifying cluster permissions for Kueue installation...")
	if missing := c.missingPermissions(addonInstallPermissionChecks); len(missing) > 0 {
		return fmt.Errorf("unable to %s Kueue to version %s: missing required RBAC permissions: [%s]. Please contact your cluster administrator, or set %s=1 to submit without Kueue", action, version, strings.Join(missing, ", "), DisableKueueEnvVar)
	}
	return nil
}

func normalizeKueueVersion(version string) string {
	if version == "" {
		return DefaultKueueVersion
	}
	if !strings.HasPrefix(version, "v") {
		return "v" + version
	}
	return version
}

// partialKueueInstallError reports an incomplete Kueue installation without modifying cluster state.
func (c *Client) partialKueueInstallError(crdInstalled bool) error {
	kubectl := func(args ...string) string { return KubectlCommandLine(c.KubeContext, args...) }
	present, missing := "Deployment kueue-system/kueue-controller-manager", "CRD clusterqueues.kueue.x-k8s.io"
	if crdInstalled {
		present, missing = missing, present
	}
	return fmt.Errorf("Kueue is only partly installed: %s exists (or could not be read), but %s was not found. gcluster made no changes.\n"+ //nolint:staticcheck // Kueue is a proper noun
		"Verify your Kueue installation ('%s' / '%s'), ask your cluster administrator to restore or remove the partial install, or set %s=1 to submit without Kueue",
		present, missing,
		kubectl("get", "deployments", "-n", kueueNamespace),
		kubectl("get", "crd", KueueCRDName),
		DisableKueueEnvVar)
}

func (c *Client) classifyKueueRaw(kc KubeClient) (kueueRawProbe, error) {
	var raw kueueRawProbe
	var crdErr, depErr error
	var wg sync.WaitGroup
	wg.Go(func() {
		raw.crdInstalled, raw.crdForbidden, crdErr = ProbeGVRResourceExists(kc, CRDGVR, "Kueue CRD", KueueCRDName, "")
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

func (c *Client) finalizeKueueProbe(raw kueueRawProbe, policy AddonPolicy) kueueAddonProbe {
	crdInstalled, depInstalled := raw.crdInstalled, raw.depInstalled
	confirmedAbsent := false
	if raw.crdForbidden || raw.depForbidden {
		if present, checked := c.ProbeAPIGroupOnForbidden(KueueAPIGroup); checked {
			confirmedAbsent = !present
			crdInstalled, depInstalled = resolveForbiddenAddonPresence(forbiddenAddonCheck{
				apiGroupPresent: present,
				crdPresent:      crdInstalled,
				crdForbidden:    raw.crdForbidden,
				compPresent:     depInstalled,
				compForbidden:   raw.depForbidden,
			})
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
	return c.buildKueueAddonProbe(crdInstalled, depInstalled, raw.depForbidden, raw.dep, policy)
}

func (c *Client) buildKueueAddonProbe(crdInstalled, depInstalled, depForbidden bool, dep *appsv1.Deployment, policy AddonPolicy) kueueAddonProbe {
	switch {
	case crdInstalled && depInstalled:
		var ver string
		if dep != nil {
			logging.Info("Kueue deployment found.")
			if v, errVer := getKueueVersion(dep); errVer == nil {
				ver = v
				if policy.UpgradeOutdatedKueue && ver != "" {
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

func (c *Client) needsKueueUpgrade(probe kueueAddonProbe, policy AddonPolicy) bool {
	return policy.UpgradeOutdatedKueue && probe.currentVersion != "" && isVersionBelow(probe.currentVersion, DefaultKueueVersion)
}

func (c *Client) verifyKueueWebhookReady(dep *appsv1.Deployment, depForbidden bool) error {
	var err error
	if depForbidden {
		err = c.waitForKueueEndpoints()
	} else {
		err = c.waitForKueueWebhookFast(dep)
	}
	if err != nil {
		cmd := KubectlCommandLine(c.KubeContext, "get", "deployment", kueueControllerDeployment, "-n", kueueNamespace)
		if depForbidden {
			return fmt.Errorf("kueue is installed but currently unhealthy. Ask a cluster administrator to check deployment health with '%s': %w", cmd, err)
		}
		return fmt.Errorf("kueue is installed but currently unhealthy. Please check deployment health with '%s': %w", cmd, err)
	}
	logging.Info("Kueue is already installed.")
	return nil
}

func probeKueueDeploymentWithClient(kc KubeClient) (*appsv1.Deployment, bool, bool, error) {
	obj, err := kc.GetResource(DeploymentGVR, kueueNamespace, kueueControllerDeployment)
	switch {
	case err == nil:
		dep, decErr := DecodeUnstructured[appsv1.Deployment](obj)
		if decErr != nil {
			return nil, true, false, fmt.Errorf("failed to decode kueue deployment: %w", decErr)
		}
		return dep, true, false, nil
	case IsNotFoundOrNoMatchError(err):
		return nil, false, false, nil
	case IsForbiddenError(err):
		return nil, true, true, nil
	default:
		return nil, false, false, fmt.Errorf("failed to check for Kueue deployment: %w", err)
	}
}

// getKueueVersion extracts the deployed version of the Kueue controller from its Deployment object.
func getKueueVersion(dep *appsv1.Deployment) (string, error) {
	if dep == nil {
		return "", fmt.Errorf("kueue deployment object is nil")
	}
	containers := dep.Spec.Template.Spec.Containers
	if len(containers) == 0 {
		return "", fmt.Errorf("no containers found in Kueue deployment")
	}
	image := strings.TrimSpace(containers[0].Image)
	for _, ct := range containers {
		if ct.Name == "manager" {
			image = strings.TrimSpace(ct.Image)
			break
		}
		if strings.Contains(ct.Image, "kueue") {
			image = strings.TrimSpace(ct.Image)
		}
	}
	parsed, ok := ParseImageRef(image)
	if !ok || parsed.Tag == "" {
		return "", fmt.Errorf("no tag found in Kueue image: %s", image)
	}
	return parsed.Tag, nil
}

func isVersionBelow(current, target string) bool {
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

// deleteKueueDeployment deletes the kueue-controller-manager deployment from the cluster.
func (c *Client) deleteKueueDeployment() error {
	logging.Info("Deleting Kueue deployment...")
	res := c.Kubectl("delete", "deployment", kueueControllerDeployment, "-n", kueueNamespace, "--ignore-not-found")
	if res.ExitCode != 0 {
		return fmt.Errorf("failed to delete Kueue deployment: %s\n%s", res.Stderr, res.Stdout)
	}
	return nil
}

// deleteAllKueueResources deletes all Kueue custom resources and CRDs from the cluster.
func (c *Client) deleteAllKueueResources() error {
	defer c.resetAPICaches()
	resourceList := strings.Join(kueueCRDs, ",")
	logging.Info("Deleting all Kueue custom resources...")
	res := c.Kubectl("delete", resourceList, "--all", "--all-namespaces", "--ignore-not-found", "--timeout=60s")
	if res.ExitCode != 0 {
		logging.Info("Warning: Non-zero exit code while deleting Kueue custom resources: %s", res.Stderr)
	}

	logging.Info("Deleting Kueue CRDs...")
	args := append([]string{"delete", "crd", "--ignore-not-found", "--timeout=60s"}, kueueCRDs...)
	res = c.Kubectl(args...)
	if res.ExitCode != 0 {
		return fmt.Errorf("failed to delete Kueue CRDs: %s\n%s", res.Stderr, res.Stdout)
	}

	return c.deleteKueueDeployment()
}

func (c *Client) waitForKueueWebhookFast(dep *appsv1.Deployment) error {
	if !isKueueDeploymentRolledOut(dep) {
		logging.Info("Waiting up to 10 minutes for the Kueue controller to roll out...")
		res := c.Kubectl("rollout", "status", "deployment/"+kueueControllerDeployment, "-n", kueueNamespace, kueueControllerRolloutTimeout)
		if res.ExitCode != 0 {
			if rawErr := KubectlOutputError(res); rawErr != nil && IsForbiddenError(rawErr) {
				logging.Warn("Insufficient RBAC permissions to check Kueue deployment rollout status in kueue-system (403 Forbidden). Skipping rollout status check.")
				return c.waitForKueueEndpoints()
			}
			podDetails := c.getKueuePodDetails()
			return fmt.Errorf("%w%s", kubectlCommandError("kueue controller manager failed to become ready", res), podDetails)
		}
	}
	return c.waitForKueueEndpoints()
}

func (c *Client) waitForKueueWebhook() error {
	if err := c.waitForKueueWebhookFast(nil); err != nil {
		return err
	}
	return c.probeKueueWebhookReadiness()
}

func (c *Client) waitForKueueEndpoints() error {
	start := time.Now()
	var lastErr error
	for i := 0; i < 40; i++ {
		if i > 0 {
			if time.Since(start)+kueueEndpointPollInterval >= kueueEndpointWaitTimeout {
				break
			}
			c.Sleep(kueueEndpointPollInterval)
		}
		ready, _, err := c.checkServiceEndpointsReady(kueueNamespace, kueueWebhookService)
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

func (c *Client) probeKueueWebhookReadiness() error {
	logging.Info("Probing Kueue webhook readiness...")
	probeName := fmt.Sprintf("gcluster-webhook-probe-%d", time.Now().UnixNano())
	probeManifest := fmt.Sprintf("apiVersion: %s/%s\nkind: ResourceFlavor\nmetadata:\n  name: %s\n", KueueAPIGroup, KueueAPIVersion, probeName)
	f, err := os.CreateTemp("", "gcluster-webhook-probe-*.yaml")
	if err != nil {
		return fmt.Errorf("failed to create probe manifest file: %w", err)
	}
	probeFile := f.Name()
	applied := false
	defer func() {
		_ = f.Close()
		if applied {
			_ = c.KubectlWithTimeout(30*time.Second, "delete", "-f", probeFile, "--ignore-not-found", "--request-timeout=20s")
		}
		_ = os.Remove(probeFile)
	}()

	if _, err := f.Write([]byte(probeManifest)); err != nil {
		return fmt.Errorf("failed to write probe manifest: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("failed to close probe manifest file: %w", err)
	}

	const maxWebhookProbes = 20
	var lastErr string
	for i := range maxWebhookProbes {
		if i > 0 {
			c.Sleep(5 * time.Second)
		}
		applied = true
		res := c.KubectlWithTimeout(30*time.Second, "apply", "-f", probeFile, "--request-timeout=20s")
		if res.ExitCode == 0 {
			logging.Info("Kueue webhook is fully operational.")
			return nil
		}
		lastErr = strings.TrimSpace(shell.SanitizeErrorText(shell.CmdErrorText(res)))
	}

	if lastErr != "" {
		return fmt.Errorf("timed out waiting for Kueue webhook to become operational (last error: %s)", lastErr)
	}
	return fmt.Errorf("timed out waiting for Kueue webhook to become operational")
}

func (c *Client) getKueuePodDetails() string {
	podRes := c.Kubectl("get", "pods", "-n", kueueNamespace, "-l", "control-plane=controller-manager", "-o", "json", KubectlReadTimeout)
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

// --- PriorityClasses ---

// validateK8sPriorityClass validates --priority in generic Kubernetes mode using a read-only check
// without installing default PriorityClasses. 403 Forbidden warns and proceeds; missing fails fast.
func (c *Client) validateK8sPriorityClass(requested string) error {
	if errs := validation.IsDNS1123Subdomain(requested); len(errs) > 0 {
		return fmt.Errorf("invalid priority class name %q: %s", requested, strings.Join(errs, "; "))
	}
	kc, err := c.RequireKubeClient()
	if err != nil {
		return fmt.Errorf("failed to verify PriorityClass %q: %w", requested, err)
	}
	exists, _, err := checkGVRResourceExists(kc, priorityClassGVR, "priorityclass", requested, "")
	if err != nil {
		return fmt.Errorf("failed to verify PriorityClass %q: %w", requested, err)
	}
	if !exists {
		return fmt.Errorf("priority class %q does not exist in the cluster; run '%s' to view available priority classes", requested, KubectlCommandLine(c.KubeContext, "get", "priorityclasses"))
	}
	return nil
}

func (c *Client) getClusterPriorityClasses() ([]string, error) {
	kc, err := c.RequireKubeClient()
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

func (c *Client) installPriorityClasses() error {
	logging.Info("Installing Kueue PriorityClasses...")
	tmpl, err := parseYAMLTemplate(c.CustomTemplatesPath, "priority_classes.tmpl", false)
	if err != nil {
		return err
	}

	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, nil); err != nil {
		return fmt.Errorf("failed to execute priority_classes template: %w", err)
	}

	logging.Info("Applying Kueue priority classes...")
	if err := c.ApplyManifests(buf.Bytes(), "kueue_priority_classes.yaml", ""); err != nil {
		return fmt.Errorf("failed to apply Kueue priority classes: %w", err)
	}

	return nil
}

// EnsurePriorityClassesInstalled ensures default priority classes are applied if no custom ones exist.
func (c *Client) EnsurePriorityClassesInstalled() error {
	existing, err := c.getClusterPriorityClasses()
	if err != nil {
		if IsForbiddenError(err) {
			logging.Warn("Insufficient RBAC permissions to list priority classes (403 Forbidden). Skipping default PriorityClass installation.")
			return nil
		}
		return err
	}
	if hasUserPriorityClasses(existing) {
		return nil
	}
	logging.Info("No user-defined PriorityClasses found. Installing defaults...")
	return c.installPriorityClasses()
}

// EnsureAndValidatePriorityClass installs default PriorityClasses when none exist and verifies requested exists.
func (c *Client) EnsureAndValidatePriorityClass(requested string) error {
	if requested == "" {
		return nil
	}
	existing, err := c.getClusterPriorityClasses()
	if err != nil {
		if IsForbiddenError(err) {
			logging.Warn("Insufficient RBAC permissions to list priority classes (403 Forbidden). Skipping PriorityClass install/validation for %q.", requested)
			return nil
		}
		return err
	}
	if !hasUserPriorityClasses(existing) {
		logging.Info("No user-defined PriorityClasses found. Installing defaults...")
		if err := c.installPriorityClasses(); err != nil {
			return err
		}
		if existing, err = c.getClusterPriorityClasses(); err != nil {
			return err
		}
	}
	if !slices.Contains(existing, requested) {
		return fmt.Errorf("priority class %q does not exist in the cluster. Available priority classes are: %v", requested, existing)
	}
	return nil
}

// --- Kueue Workload status, discovery, and wait helpers ---

func getKueueWorkloadStatus(client dynamic.Interface, ns, uid string) (string, error) {
	wlList, err := listKueueWorkloads(client, ns, uid)
	if err != nil {
		return "", err
	}
	if len(wlList.Items) > 0 {
		wlObj := wlList.Items[0]
		return parseKueueWorkloadStatus(wlObj.Object), nil
	}
	return "", nil
}

func parseKueueWorkloadStatus(obj map[string]interface{}) string {
	status, ok := obj["status"].(map[string]interface{})
	if !ok {
		return "Unknown"
	}
	conditions, ok := status["conditions"].([]interface{})
	if !ok || len(conditions) == 0 {
		return "Unknown"
	}

	var latestCondition map[string]interface{}
	var latestTime string

	for _, c := range conditions {
		cond, ok := c.(map[string]interface{})
		if !ok {
			continue
		}
		condStatus, _ := cond["status"].(string)
		if condStatus != "True" {
			continue
		}
		transitionTime, _ := cond["lastTransitionTime"].(string)
		if latestTime == "" || transitionTime > latestTime {
			latestTime = transitionTime
			latestCondition = cond
		}
	}

	if latestCondition != nil {
		cType, _ := latestCondition["type"].(string)
		return cType
	}

	return "Unknown"
}

func (c *Client) findTargetWorkloadForKind(ns, workloadName string, timeout time.Duration, isBatchJob bool) (string, error) {
	if _, err := c.RequireKubeClient(); err != nil {
		return "", fmt.Errorf("kubernetes client is not initialized: %w", err)
	}

	kindLower, kindTitle := "jobset", "JobSet"
	if isBatchJob {
		kindLower, kindTitle = "job", "Job"
	}
	logging.Info("Discovering Kueue workload for %s '%s'...", kindLower, workloadName)
	pollInterval := calculatePollInterval(timeout)
	deadline := time.Now().Add(timeout)

	var lastErr error
	for {
		matchedWorkloads, err := c.listKueueWorkloadsForKind(ns, workloadName, isBatchJob)
		lastErr = err
		if err == nil && len(matchedWorkloads) > 0 {
			targetWorkloadName := matchedWorkloads[len(matchedWorkloads)-1]
			if targetWorkloadName != "" {
				return targetWorkloadName, nil
			}
		}
		if err != nil && (IsForbiddenError(err) || apierrors.IsUnauthorized(err)) {
			break
		}

		if timeout <= 0 || time.Now().After(deadline) {
			break
		}
		c.Sleep(pollInterval)
	}

	warnEvents := c.CheckWorkloadWarningEvents(ns, workloadName, isBatchJob)
	return "", formatMissingKueueWorkloadError(kindLower, kindTitle, workloadName, warnEvents, timeout, lastErr)
}

func formatMissingKueueWorkloadError(kindLower, kindTitle, workloadName, warnEvents string, timeout time.Duration, lastErr error) error {
	var warnSuffix string
	if warnEvents != "" {
		warnSuffix = fmt.Sprintf("\n%s warning events:\n%s", kindTitle, warnEvents)
	}
	if lastErr != nil {
		return fmt.Errorf("failed to find Kueue workload for %s %s: %w%s", kindLower, workloadName, lastErr, warnSuffix)
	}
	if timeout <= 0 {
		return fmt.Errorf("failed to find Kueue workload for %s %s%s", kindLower, workloadName, warnSuffix)
	}
	return fmt.Errorf("failed to find Kueue workload for %s %s (timed out waiting for Kueue to create workload)%s", kindLower, workloadName, warnSuffix)
}

func (c *Client) listKueueWorkloadsForKind(ns, workloadName string, isBatchJob bool) ([]string, error) {
	if isBatchJob {
		if d, ok := c.KubeClient.(*DefaultKubeClient); ok {
			return d.listWorkloadsForBatchJob(ns, workloadName)
		}
	}
	return c.KubeClient.ListWorkloads(ns, workloadName)
}

func (c *Client) waitWorkloadFinished(targetWorkloadName, clusterName, ns, timeout, jobConsoleLink, workloadName string) error {
	logging.Info("Waiting for Kueue workload '%s' to be Finished...", targetWorkloadName)
	waitRes := c.Kubectl("wait", "--for=condition=Finished",
		"workloads."+KueueAPIGroup, targetWorkloadName, "-n", ns, "--timeout="+timeout)

	if waitRes.ExitCode != 0 {
		isBatchJob := !c.JobSetEnabled()
		warnEvents := c.CheckWorkloadWarningEvents(ns, workloadName, isBatchJob)
		var warnSuffix string
		if warnEvents != "" {
			kind := workloadKindLabel(isBatchJob)
			logging.Error("%s '%s' reported warning events:\n%s", kind, workloadName, warnEvents)
			warnSuffix = fmt.Sprintf("\n%s warning events:\n%s", kind, warnEvents)
		}
		if strings.Contains(waitRes.Stderr, "timed out waiting") || strings.Contains(waitRes.Stdout, "timed out waiting") {
			if jobConsoleLink != "" {
				logging.Error("Timed out waiting for job '%s' to finish. Check its status in the Cloud Console: %s", workloadName, jobConsoleLink)
			} else {
				logging.Error("Timed out waiting for job '%s' to finish. Run 'gcluster job inspect --name %s%s' for details.", workloadName, workloadName, c.jobCLIFlags(clusterName, ns))
			}
			return fmt.Errorf("job timed out%s", warnSuffix)
		}
		return fmt.Errorf("error waiting for job completion: %s\n%s%s", waitRes.Stderr, waitRes.Stdout, warnSuffix)
	}
	return nil
}
