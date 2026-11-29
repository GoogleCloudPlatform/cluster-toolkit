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

// In-process Kubernetes API client plumbing (client-go dynamic client lifecycle,
// DefaultKubeClient, and typed unstructured decoding helpers).

package gke

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/k8s"
	"hpc-toolkit/pkg/shell"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	defaultKubeClientTimeout = 15 * time.Second
	defaultKubeListTimeout   = 30 * time.Second
	defaultKubeClientQPS     = 50
	defaultKubeClientBurst   = 100
)

var (
	errKubeClientUninitialized = errors.New("kubernetes API client is not initialized")
	errDynClientUninitialized  = errors.New("kubernetes dynamic client is not initialized")
)

// SetDynamicClient injects a dynamic.Interface, marks it unmanaged so context switches preserve test
// doubles, synchronizes kubeClient, and clears cached cluster API discovery state.
func (g *GKEOrchestrator) SetDynamicClient(c dynamic.Interface) {
	g.kubeClientMu.Lock()
	g.dynClient = c
	g.dynClientManaged = false
	g.dynClientContext = ""
	if d, isDefault := g.kubeClient.(*DefaultKubeClient); !isDefault || d == nil {
		g.kubeClient = nil
	}
	if c == nil {
		g.kubeClient = nil
	} else {
		g.syncKubeClientLocked()
	}
	g.kubeClientMu.Unlock()
	g.resetClusterAPICaches()
}

// SetKubeClient injects a KubeClient (clearing managed dynamic state and cached cluster API state).
func (g *GKEOrchestrator) SetKubeClient(c KubeClient) {
	g.kubeClientMu.Lock()
	if d, ok := c.(*DefaultKubeClient); ok && d == nil {
		c = nil
	}
	switch v := c.(type) {
	case nil:
		g.kubeClient = nil
		g.dynClient = nil
		g.dynClientManaged = false
		g.dynClientContext = ""
	case *DefaultKubeClient:
		g.dynClient = v.dynClient
		g.dynClientManaged = false
		g.dynClientContext = ""
		g.kubeClient = v
	default:
		g.resetManagedDynamicClientLocked()
		g.kubeClient = c
	}
	g.kubeClientMu.Unlock()
	g.resetClusterAPICaches()
}

func (g *GKEOrchestrator) getKubeClient() KubeClient {
	g.kubeClientMu.Lock()
	defer g.kubeClientMu.Unlock()
	g.syncKubeClientLocked()
	return g.kubeClient
}

// syncKubeClientLocked publishes a fresh immutable *DefaultKubeClient whenever kubeClient is unset
// or backed by *DefaultKubeClient so concurrent readers never race with in-place field writes.
func (g *GKEOrchestrator) syncKubeClientLocked() {
	if g.kubeClient == nil {
		g.kubeClient = &DefaultKubeClient{
			dynClient:        g.dynClient,
			kubeconfigLoader: g.kubeconfigLoader,
			jobSetEnabled:    g.jobSetEnabled,
		}
		return
	}
	if defaultClient, ok := g.kubeClient.(*DefaultKubeClient); ok {
		loader := g.kubeconfigLoader
		if loader == nil && defaultClient != nil {
			loader = defaultClient.kubeconfigLoader
		}
		jobSetEnabled := g.jobSetEnabled
		if defaultClient != nil && defaultClient.jobSetEnabled != nil {
			jobSetEnabled = defaultClient.jobSetEnabled
		}
		g.kubeClient = &DefaultKubeClient{
			dynClient:        g.dynClient,
			kubeconfigLoader: loader,
			jobSetEnabled:    jobSetEnabled,
		}
	}
}

func (g *GKEOrchestrator) needsDynamicClientInitLocked() bool {
	if g.kubeClient == nil {
		return true
	}
	if defaultClient, ok := g.kubeClient.(*DefaultKubeClient); ok {
		return defaultClient == nil || defaultClient.dynClient == nil || (g.dynClientManaged && g.dynClientContext != g.kubeContext)
	}
	return false
}

func (g *GKEOrchestrator) resetManagedDynamicClient() {
	g.kubeClientMu.Lock()
	defer g.kubeClientMu.Unlock()
	g.resetManagedDynamicClientLocked()
}

func (g *GKEOrchestrator) resetManagedDynamicClientLocked() {
	if !g.dynClientManaged {
		return
	}
	g.dynClient = nil
	g.dynClientManaged = false
	g.dynClientContext = ""
	g.syncKubeClientLocked()
}

// getDynamicClient builds the client for the context set by configureKubectl and caches it,
// rebuilding automatically if a managed client's pinned kubeContext changes.
func (g *GKEOrchestrator) getDynamicClient() (dynamic.Interface, error) {
	g.kubeClientMu.Lock()
	defer g.kubeClientMu.Unlock()
	return g.getDynamicClientLocked()
}

func (g *GKEOrchestrator) getDynamicClientLocked() (dynamic.Interface, error) {
	if g.dynClient != nil && (!g.dynClientManaged || g.dynClientContext == g.kubeContext) {
		g.syncKubeClientLocked()
		return g.dynClient, nil
	}
	g.resetManagedDynamicClientLocked()
	if strings.TrimSpace(g.kubeContext) == "" {
		return nil, errDynClientUninitialized
	}
	cfg, err := g.restConfig()
	if err != nil {
		return nil, fmt.Errorf("failed to get kubeconfig: %w", err)
	}
	dynClient, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to create dynamic client: %w", err)
	}
	g.dynClient = dynClient
	g.dynClientManaged = true
	g.dynClientContext = g.kubeContext
	g.syncKubeClientLocked()
	return g.dynClient, nil
}

// restConfig builds a client-go config for the pinned context from the same kubeconfig
// loader the rest of the orchestrator uses; an empty context means current-context.
func (g *GKEOrchestrator) restConfig() (*rest.Config, error) {
	cfg, err := g.loadKubeconfig()
	if err != nil {
		return nil, err
	}
	var configAccess clientcmd.ConfigAccess
	if g.kubeconfigLoader == nil {
		configAccess = clientcmd.NewDefaultPathOptions()
	}
	restCfg, err := clientcmd.NewNonInteractiveClientConfig(*cfg, g.kubeContext, &clientcmd.ConfigOverrides{}, configAccess).ClientConfig()
	if err != nil {
		return nil, err
	}
	if restCfg.QPS == 0 {
		restCfg.QPS = defaultKubeClientQPS
	}
	if restCfg.Burst == 0 {
		restCfg.Burst = defaultKubeClientBurst
	}
	return restCfg, nil
}

func (g *GKEOrchestrator) requireKubeClient() (KubeClient, error) {
	g.kubeClientMu.Lock()
	defer g.kubeClientMu.Unlock()
	if g.needsDynamicClientInitLocked() {
		g.resetManagedDynamicClientLocked()
		if g.dynClient == nil && strings.TrimSpace(g.kubeContext) == "" {
			return nil, errKubeClientUninitialized
		}
		if _, err := g.getDynamicClientLocked(); err != nil {
			return nil, err
		}
	}
	return g.kubeClient, nil
}

// usableKubeClient returns the Kubernetes API client for best-effort discovery, or nil when none can be
// built yet (no pinned context, or an unreadable kubeconfig).
func (g *GKEOrchestrator) usableKubeClient() KubeClient {
	kc, err := g.requireKubeClient()
	if err != nil {
		if !errors.Is(err, errKubeClientUninitialized) {
			logging.Warn("Kubernetes API client unavailable (context %q): %v", g.kubeContext, err)
		}
		return nil
	}
	return kc
}

// decodeUnstructured converts a dynamic unstructured object into a standard typed Kubernetes API struct.
func decodeUnstructured[T any](obj *unstructured.Unstructured) (*T, error) {
	if obj == nil {
		return nil, fmt.Errorf("nil Kubernetes object")
	}
	raw, err := obj.MarshalJSON()
	if err != nil {
		return nil, err
	}
	var out T
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// isAPIVersionMissing reports whether err means the API group/version/resource itself is not served
// by the apiserver (as opposed to a named object returning 404 NotFound).
func isAPIVersionMissing(err error) bool {
	if k8s.IsNoMatchError(err) {
		return true
	}
	if !apierrors.IsNotFound(err) {
		return false
	}
	var status apierrors.APIStatus
	if errors.As(err, &status) {
		d := status.Status().Details
		return d == nil || d.Name == ""
	}
	return true
}

// probeGVRResourceExists reports whether a Kubernetes object exists via KubeClient without logging.
// A 403 Forbidden read returns exists=true, forbidden=true so non-admin users never trigger add-on installs.
func probeGVRResourceExists(kc KubeClient, gvr schema.GroupVersionResource, kindLabel, name, namespace string) (exists, forbidden bool, err error) {
	_, err = kc.GetResource(gvr, namespace, name)
	switch {
	case err == nil:
		return true, false, nil
	case k8s.IsNotFoundOrNoMatchError(err):
		return false, false, nil
	case k8s.IsForbiddenError(err):
		return true, true, nil
	default:
		return false, false, fmt.Errorf("failed to check %s %s: %w", kindLabel, name, err)
	}
}

// checkGVRResourceExists reports whether a Kubernetes object exists via KubeClient,
// logging a warning when 403 Forbidden causes it to assume existence.
func checkGVRResourceExists(kc KubeClient, gvr schema.GroupVersionResource, kindLabel, name, namespace string) (exists, forbidden bool, err error) {
	exists, forbidden, err = probeGVRResourceExists(kc, gvr, kindLabel, name, namespace)
	if forbidden {
		logging.Warn("Insufficient RBAC permissions to read %s %s (403 Forbidden). Assuming it exists.", kindLabel, name)
	}
	return exists, forbidden, err
}

// DeleteJobSet deletes a JobSet resource in the specified namespace.
func (d *DefaultKubeClient) DeleteJobSet(namespace string, name string) error {
	return d.DeleteResource(jobSetGVR, namespace, name, nil)
}

func (d *DefaultKubeClient) resource(gvr schema.GroupVersionResource, namespace string) (dynamic.ResourceInterface, error) {
	if d.dynClient == nil {
		return nil, errDynClientUninitialized
	}
	if namespace == "" {
		return d.dynClient.Resource(gvr), nil
	}
	return d.dynClient.Resource(gvr).Namespace(namespace), nil
}

// ListResources returns the raw objects of gvr in namespace matching labelSelector and fieldSelector.
func (d *DefaultKubeClient) ListResources(gvr schema.GroupVersionResource, namespace, labelSelector, fieldSelector string) ([]unstructured.Unstructured, error) {
	r, err := d.resource(gvr, namespace)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultKubeListTimeout)
	defer cancel()
	list, err := r.List(ctx, metav1.ListOptions{
		LabelSelector: labelSelector,
		FieldSelector: fieldSelector,
	})
	if err != nil {
		return nil, err
	}
	return list.Items, nil
}

// GetResource returns the raw object of gvr named name.
func (d *DefaultKubeClient) GetResource(gvr schema.GroupVersionResource, namespace, name string) (*unstructured.Unstructured, error) {
	r, err := d.resource(gvr, namespace)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultKubeClientTimeout)
	defer cancel()
	return r.Get(ctx, name, metav1.GetOptions{})
}

// DeleteResource deletes the object of gvr named name, only if it still matches pre.
func (d *DefaultKubeClient) DeleteResource(gvr schema.GroupVersionResource, namespace, name string, pre *metav1.Preconditions) error {
	r, err := d.resource(gvr, namespace)
	if err != nil {
		return err
	}
	opts := metav1.DeleteOptions{Preconditions: pre}
	if gvr == jobGVR {
		bg := metav1.DeletePropagationBackground
		opts.PropagationPolicy = &bg
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultKubeClientTimeout)
	defer cancel()
	return r.Delete(ctx, name, opts)
}

// ListWorkloads lists matching Kueue workloads in the specified namespace.
func (d *DefaultKubeClient) ListWorkloads(namespace string, workloadName string) ([]string, error) {
	return d.listWorkloadsWithUIDResolver(namespace, func() (string, error) {
		return d.resolveWorkloadOwnerUID(namespace, workloadName)
	})
}

func (d *DefaultKubeClient) listWorkloadsForBatchJob(namespace string, workloadName string) ([]string, error) {
	return d.listWorkloadsWithUIDResolver(namespace, func() (string, error) {
		return d.resolveBatchJobOwnerUID(namespace, workloadName, nil)
	})
}

func (d *DefaultKubeClient) listWorkloadsWithUIDResolver(namespace string, resolveUID func() (string, error)) ([]string, error) {
	if d.dynClient == nil {
		return nil, errDynClientUninitialized
	}
	uid, err := resolveUID()
	if err != nil {
		return nil, err
	}

	workloadList, err := listKueueWorkloads(d.dynClient, namespace, uid)
	if err != nil {
		return nil, fmt.Errorf("failed to list workloads in namespace %s: %w", namespace, err)
	}

	var matchedWorkloads []string
	for _, item := range workloadList.Items {
		matchedWorkloads = append(matchedWorkloads, item.GetName())
	}
	return matchedWorkloads, nil
}

func (d *DefaultKubeClient) isJobSetDisabled() bool {
	if d.jobSetEnabled != nil {
		return !d.jobSetEnabled()
	}
	v, _ := shell.ParseBoolEnv(os.Getenv(disableJobSetEnvVar))
	return v
}

func (d *DefaultKubeClient) resolveWorkloadOwnerUID(namespace, workloadName string) (string, error) {
	if d.isJobSetDisabled() {
		return d.resolveBatchJobOwnerUID(namespace, workloadName, nil)
	}
	jobset, err := d.GetResource(jobSetGVR, namespace, workloadName)
	if err == nil {
		uid := string(jobset.GetUID())
		if uid == "" {
			return "", fmt.Errorf("jobset %s has no UID", workloadName)
		}
		return uid, nil
	}
	if !k8s.IsNotFoundOrNoMatchError(err) {
		return "", fmt.Errorf("failed to get jobset %s in namespace %s: %w", workloadName, namespace, err)
	}
	return d.resolveBatchJobOwnerUID(namespace, workloadName, err)
}

func (d *DefaultKubeClient) resolveBatchJobOwnerUID(namespace, workloadName string, jobSetErr error) (string, error) {
	jobObj, jobErr := d.GetResource(jobGVR, namespace, workloadName)
	if jobErr != nil {
		if jobSetErr != nil && k8s.IsNotFoundOrNoMatchError(jobErr) {
			return "", fmt.Errorf("failed to get jobset %s in namespace %s: %w", workloadName, namespace, jobSetErr)
		}
		return "", fmt.Errorf("failed to get batch/v1 job %s in namespace %s: %w", workloadName, namespace, jobErr)
	}
	if jobObj.GetLabels()[workloadLabel] != workloadName {
		if jobSetErr != nil {
			return "", fmt.Errorf("failed to get jobset %s in namespace %s: %w", workloadName, namespace, jobSetErr)
		}
		return "", fmt.Errorf("batch/v1 job %s in namespace %s is not managed by gcluster", workloadName, namespace)
	}
	uid := string(jobObj.GetUID())
	if uid == "" {
		return "", fmt.Errorf("job %s has no UID", workloadName)
	}
	return uid, nil
}

// ListJobSets retrieves job statuses for JobSets matching the given label selector in the namespace.
func (d *DefaultKubeClient) ListJobSets(namespace string, labelSelector string) ([]orchestrator.JobStatus, error) {
	items, err := d.ListResources(jobSetGVR, namespace, labelSelector, "")
	if err != nil {
		return nil, err
	}

	var jobs []orchestrator.JobStatus
	for _, item := range items {
		statusStr, completionTime := parseJobStatus(item.Object)
		jobs = append(jobs, orchestrator.JobStatus{
			Name:           item.GetName(),
			Status:         statusStr,
			CreationTime:   item.GetCreationTimestamp().Format(time.RFC3339),
			CompletionTime: completionTime,
		})
	}
	return jobs, nil
}

// GetCurrentNamespace resolves the target Kubernetes namespace from kubeconfig for the specified cluster.
func (d *DefaultKubeClient) GetCurrentNamespace(clusterName, location, projectID string) (string, error) {
	loader := d.kubeconfigLoader
	if loader == nil {
		loader = k8s.DefaultKubeconfigLoader
	}
	cfg, err := loader()
	if err != nil {
		return "", fmt.Errorf("failed to load kubeconfig: %w. You can explicitly specify the namespace using the --gke-namespace flag", err)
	}

	// Standard GKE context naming convention (with zone-to-region fallback) first, then bare cluster name or current-context fallback.
	_, kubeCtx, _, ok := resolveGKEContext(cfg, clusterName, location, projectID)
	if !ok {
		trimmedCluster := strings.TrimSpace(clusterName)
		if trimmedCluster == "" {
			if cfg != nil && strings.TrimSpace(cfg.CurrentContext) != "" {
				return "", fmt.Errorf("current-context %q was not found in kubeconfig and no cluster specified. You can explicitly specify the namespace using the --gke-namespace flag", cfg.CurrentContext)
			}
			return "", fmt.Errorf("no current-context set in kubeconfig and no cluster specified. You can explicitly specify the namespace using the --gke-namespace flag")
		}
		return "", fmt.Errorf("no matching context found for cluster %q in kubeconfig. You can explicitly specify the namespace using the --gke-namespace flag", trimmedCluster)
	}
	return k8s.ContextNamespace(kubeCtx), nil
}
