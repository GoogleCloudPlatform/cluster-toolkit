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
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"

	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	_ "k8s.io/client-go/plugin/pkg/client/auth"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// KueueAPIVersion is the primary GVR version used for Kueue resources (Kueue v0.15+).
const KueueAPIVersion = "v1beta2"

// kueueFallbackAPIVersion is the fallback GVR version for older pre-installed Kueue clusters (e.g. v0.10.x).
const kueueFallbackAPIVersion = "v1beta1"

// listKueueWorkloads queries Kueue Workload objects using v1beta2 first and transparently falls back
// to v1beta1 strictly on NotFound/NoMatch errors for compatibility with older Kueue clusters.
func listKueueWorkloads(client dynamic.Interface, ns, uid string) (*unstructured.UnstructuredList, error) {
	listOpts := metav1.ListOptions{
		LabelSelector: fmt.Sprintf("kueue.x-k8s.io/job-uid=%s", uid),
	}
	list := func(ver string) (*unstructured.UnstructuredList, error) {
		ctx, cancel := context.WithTimeout(context.Background(), defaultKubeListTimeout)
		defer cancel()
		return client.Resource(KueueGVR(ver, "workloads")).Namespace(ns).List(ctx, listOpts)
	}
	wlList, err := list(KueueAPIVersion)
	if err == nil || !IsNotFoundOrNoMatchError(err) {
		return wlList, err
	}
	return list(kueueFallbackAPIVersion)
}

func parseJobStatus(obj map[string]interface{}) (statusStr, completionTime string) {
	statusStr = "Unknown"
	completionTime = ""

	// Determine base status from spec.suspend
	if specMap, ok := obj["spec"].(map[string]interface{}); ok {
		if suspend, ok := specMap["suspend"].(bool); ok {
			if suspend {
				statusStr = "Suspended"
			} else {
				statusStr = "Running"
			}
		}
	}

	statusMap, ok := obj["status"].(map[string]interface{})
	if !ok {
		return
	}

	if compTime, ok := statusMap["completionTime"].(string); ok && compTime != "" {
		completionTime = compTime
	}

	if conditions, ok := statusMap["conditions"].([]interface{}); ok {
		parseConditions(conditions, &statusStr, &completionTime)
	}

	return
}

func parseConditions(conditions []interface{}, statusStr *string, completionTime *string) {
	for _, c := range conditions {
		cond, ok := c.(map[string]interface{})
		if !ok {
			continue
		}
		condType, _ := cond["type"].(string)
		condStatus, _ := cond["status"].(string)
		if condStatus == "True" {
			switch condType {
			case "Completed", "JobSetCompleted", "Succeeded", "Complete":
				*statusStr = "Succeeded"
				if *completionTime == "" {
					if transitionTime, ok := cond["lastTransitionTime"].(string); ok {
						*completionTime = transitionTime
					}
				}
			case "Failed", "JobSetFailed":
				*statusStr = "Failed"
				if *completionTime == "" {
					if transitionTime, ok := cond["lastTransitionTime"].(string); ok {
						*completionTime = transitionTime
					}
				}
			case "Suspended", "JobSetSuspended":
				if *statusStr != "Succeeded" && *statusStr != "Failed" {
					*statusStr = "Suspended"
				}
			}
		}
	}
}

var kubeMetaCodecs = func() serializer.CodecFactory {
	s := runtime.NewScheme()
	metav1.AddToGroupVersion(s, schema.GroupVersion{Version: "v1"})
	return serializer.NewCodecFactory(s)
}()

const (
	defaultKubeClientTimeout = 15 * time.Second
	defaultKubeListTimeout   = 30 * time.Second
	defaultKubeWriteTimeout  = 30 * time.Second
	defaultKubeClientQPS     = 50
	defaultKubeClientBurst   = 100
	ssaFieldManager          = "gcluster"
)

var (
	errKubeClientUninitialized = errors.New("kubernetes API client is not initialized")
	errDynClientUninitialized  = errors.New("kubernetes dynamic client is not initialized")
	errDiscClientUninitialized = errors.New("kubernetes API discovery client is not initialized")
)

func newGVRDiscoveryCache() *gvrDiscoveryCache {
	return &gvrDiscoveryCache{
		entries:    make(map[schema.GroupVersionKind]staticGVREntry),
		fetchedGVs: make(map[string]bool),
	}
}

func (c *gvrDiscoveryCache) reset() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.entries = make(map[schema.GroupVersionKind]staticGVREntry)
	c.fetchedGVs = make(map[string]bool)
	c.mu.Unlock()
}

func (c *gvrDiscoveryCache) lookup(gvk schema.GroupVersionKind) (entry staticGVREntry, found, gvFetched bool) {
	if c == nil {
		return staticGVREntry{}, false, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.entries[gvk]; ok {
		return e, true, true
	}
	return staticGVREntry{}, false, c.fetchedGVs[gvk.GroupVersion().String()]
}

func apiResourceGVREntry(gv schema.GroupVersion, r metav1.APIResource) (schema.GroupVersionKind, staticGVREntry, bool) {
	if r.Name == "" || r.Kind == "" || strings.Contains(r.Name, "/") {
		return schema.GroupVersionKind{}, staticGVREntry{}, false
	}
	resGroup := cmp.Or(r.Group, gv.Group)
	resVersion := cmp.Or(r.Version, gv.Version)
	gvk := schema.GroupVersionKind{Group: resGroup, Version: resVersion, Kind: r.Kind}
	entry := staticGVREntry{
		gvr:        schema.GroupVersionResource{Group: resGroup, Version: resVersion, Resource: r.Name},
		namespaced: r.Namespaced,
	}
	return gvk, entry, true
}

func (c *gvrDiscoveryCache) storeGV(gv schema.GroupVersion, resources []metav1.APIResource) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[schema.GroupVersionKind]staticGVREntry)
	}
	if c.fetchedGVs == nil {
		c.fetchedGVs = make(map[string]bool)
	}
	for _, r := range resources {
		if gvk, entry, ok := apiResourceGVREntry(gv, r); ok {
			c.entries[gvk] = entry
		}
	}
	c.fetchedGVs[gv.String()] = true
}

func (r *restGVRDiscoverer) discoverGroupVersionResources(ctx context.Context, groupVersion string) (*metav1.APIResourceList, error) {
	if r == nil || r.restClient == nil {
		return nil, errDiscClientUninitialized
	}
	gv := strings.TrimSpace(groupVersion)
	if gv == "" {
		return nil, fmt.Errorf("groupVersion cannot be empty")
	}
	path := "/apis/" + gv
	if !strings.Contains(gv, "/") {
		path = "/api/" + gv
	}
	var list metav1.APIResourceList
	if err := r.restClient.Get().AbsPath(path).Do(ctx).Into(&list); err != nil {
		return nil, err
	}
	return &list, nil
}

func withDefaultKubeTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, defaultKubeClientTimeout)
}

func (r *restGVRDiscoverer) HasAPIGroupVersion(ctx context.Context, groupVersion string) (bool, error) {
	if r == nil || r.restClient == nil {
		return false, errDiscClientUninitialized
	}
	gv := trimAPIGroupVersion(groupVersion)
	if gv == "" {
		return false, nil
	}
	ctx, cancel := withDefaultKubeTimeout(ctx)
	defer cancel()
	raw, err := r.restClient.Get().AbsPath("/apis/" + gv).Do(ctx).Raw()
	if err == nil {
		if isJSONObject(string(raw)) {
			return true, nil
		}
		return false, fmt.Errorf("failed to query Kubernetes API group %q: unexpected non-JSON response", gv)
	}
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return false, fmt.Errorf("failed to query Kubernetes API group %q: timed out: %w", gv, err)
	}
	return false, fmt.Errorf("failed to query Kubernetes API group %q: %w", gv, err)
}

// SetDynamicClient injects a dynamic.Interface, marks it unmanaged so context switches preserve test
// doubles, synchronizes kubeClient, and clears cached cluster API discovery state.
func (c *Client) SetDynamicClient(dyn dynamic.Interface) {
	c.ClearProbedClient()
	c.DynClient = dyn
	c.discClient = nil
	c.dynClientManaged = false
	c.dynClientContext = ""
	if d, isDefault := c.KubeClient.(*DefaultKubeClient); !isDefault || d == nil {
		c.KubeClient = nil
	}
	if dyn == nil {
		c.KubeClient = nil
	} else {
		c.syncKubeClient()
	}
	c.resetAPICaches()
}

// SetKubeClient injects a KubeClient (clearing managed dynamic state and cached cluster API state).
func (c *Client) SetKubeClient(kc KubeClient) {
	c.ClearProbedClient()
	if d, ok := kc.(*DefaultKubeClient); ok && d == nil {
		kc = nil
	}
	switch v := kc.(type) {
	case nil:
		c.KubeClient = nil
		c.DynClient = nil
		c.discClient = nil
		c.dynClientManaged = false
		c.dynClientContext = ""
	case *DefaultKubeClient:
		c.DynClient = v.dynClient
		c.discClient = v.discClient
		if v.gvrCache != nil {
			c.gvrCache = v.gvrCache
		}
		c.dynClientManaged = false
		c.dynClientContext = ""
		c.KubeClient = v
	default:
		c.ResetManagedDynamicClient()
		c.KubeClient = kc
	}
	c.resetAPICaches()
}

// syncKubeClient publishes a fresh *DefaultKubeClient whenever kubeClient is unset or backed by
// *DefaultKubeClient so existing snapshots passed to concurrent read probes are never mutated in place.
func (c *Client) syncKubeClient() {
	var defaultClient *DefaultKubeClient
	if c.KubeClient != nil {
		var ok bool
		defaultClient, ok = c.KubeClient.(*DefaultKubeClient)
		if !ok {
			return
		}
	}
	if c.gvrCache == nil {
		if defaultClient != nil && defaultClient.gvrCache != nil {
			c.gvrCache = defaultClient.gvrCache
		} else {
			c.gvrCache = newGVRDiscoveryCache()
		}
	}
	loader := c.KubeconfigLoader
	if loader == nil && defaultClient != nil {
		loader = defaultClient.KubeconfigLoader
	}
	jobSetEnabled := c.JobSetEnabled
	if defaultClient != nil && defaultClient.jobSetEnabled != nil {
		jobSetEnabled = defaultClient.jobSetEnabled
	}
	resolveCtx := c.ContextResolver
	if resolveCtx == nil {
		resolveCtx = defaultContextResolver
	}
	c.KubeClient = &DefaultKubeClient{
		dynClient:        c.DynClient,
		discClient:       c.discClient,
		gvrCache:         c.gvrCache,
		KubeconfigLoader: loader,
		jobSetEnabled:    jobSetEnabled,
		resolveContext:   resolveCtx,
	}
}

func (c *Client) needsDynamicClientInit() bool {
	if c.KubeClient == nil {
		return true
	}
	if defaultClient, ok := c.KubeClient.(*DefaultKubeClient); ok {
		return defaultClient == nil || defaultClient.dynClient == nil || (c.dynClientManaged && c.dynClientContext != c.KubeContext)
	}
	return false
}

func (c *Client) ClearProbedClient() {
	c.probedClientCache = probedClientCache{}
}

func (c *Client) cacheProbedClient(contextName string, cfg *rest.Config, httpClient *http.Client) {
	c.probedContext = contextName
	c.probedRestCfg = cfg
	c.probedHTTPClient = httpClient
}

func (c *Client) clearManagedDynamicClient() {
	if !c.dynClientManaged {
		return
	}
	c.DynClient = nil
	c.discClient = nil
	c.dynClientManaged = false
	c.dynClientContext = ""
	c.syncKubeClient()
}

func (c *Client) ResetManagedDynamicClient() {
	c.ClearProbedClient()
	c.clearManagedDynamicClient()
}

// GetDynamicClient builds the client for the context set via SetContext or configureK8sContext and caches it,
// rebuilding automatically if a managed client's pinned kubeContext changes.
func (c *Client) GetDynamicClient() (dynamic.Interface, error) {
	if c.DynClient != nil && (!c.dynClientManaged || c.dynClientContext == c.KubeContext) {
		c.syncKubeClient()
		return c.DynClient, nil
	}
	cfg, httpClient, err := c.resolveClientConfigAndHTTP()
	if err != nil {
		return nil, err
	}
	dynClient, err := dynamic.NewForConfigAndClient(cfg, httpClient)
	if err != nil {
		return nil, fmt.Errorf("failed to create dynamic client: %w", err)
	}
	restClient, err := newUnversionedRESTClient(cfg, httpClient)
	if err != nil {
		return nil, fmt.Errorf("failed to create discovery client: %w", err)
	}
	c.DynClient = dynClient
	c.discClient = &restGVRDiscoverer{restClient: restClient}
	c.dynClientManaged = true
	c.dynClientContext = c.KubeContext
	c.syncKubeClient()
	return c.DynClient, nil
}

func (c *Client) resolveClientConfigAndHTTP() (*rest.Config, *http.Client, error) {
	c.clearManagedDynamicClient()
	if strings.TrimSpace(c.KubeContext) == "" {
		c.ClearProbedClient()
		return nil, nil, errDynClientUninitialized
	}
	if c.probedContext == c.KubeContext && c.probedRestCfg != nil && c.probedHTTPClient != nil {
		return c.probedRestCfg, c.probedHTTPClient, nil
	}
	c.ClearProbedClient()
	cfg, err := c.restConfigForContext(c.KubeContext)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get kubeconfig: %w", err)
	}
	httpClient, err := rest.HTTPClientFor(cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create kubernetes HTTP client: %w", err)
	}
	return cfg, httpClient, nil
}

// restConfigForContext builds a client-go config for contextName using the orchestrator's kubeconfig loader.
func (c *Client) restConfigForContext(contextName string) (*rest.Config, error) {
	cfg, err := c.LoadKubeconfig()
	if err != nil {
		return nil, err
	}
	var configAccess clientcmd.ConfigAccess
	if c.KubeconfigLoader == nil {
		configAccess = clientcmd.NewDefaultPathOptions()
	}
	restCfg, err := clientcmd.NewNonInteractiveClientConfig(*cfg, contextName, &clientcmd.ConfigOverrides{}, configAccess).ClientConfig()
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

// newUnversionedRESTClient creates an unversioned client-go RESTClient sharing httpClient
// that decodes metav1.Status and metav1.APIResourceList without pulling in kube-openapi.
func newUnversionedRESTClient(cfg *rest.Config, httpClient *http.Client) (*rest.RESTClient, error) {
	c := *cfg
	c.APIPath = ""
	c.GroupVersion = nil
	c.ContentType = runtime.ContentTypeJSON
	c.AcceptContentTypes = runtime.ContentTypeJSON
	codec := runtime.NoopEncoder{Decoder: kubeMetaCodecs.UniversalDecoder()}
	c.NegotiatedSerializer = serializer.NegotiatedSerializerWrapper(runtime.SerializerInfo{Serializer: codec})
	return rest.UnversionedRESTClientForConfigAndClient(&c, httpClient)
}

func (c *Client) RequireKubeClient() (KubeClient, error) {
	if c.needsDynamicClientInit() {
		if c.dynClientManaged && c.dynClientContext != c.KubeContext {
			c.clearManagedDynamicClient()
		}
		if c.probedContext != c.KubeContext {
			c.ClearProbedClient()
		}
		if c.DynClient == nil && strings.TrimSpace(c.KubeContext) == "" {
			return nil, errKubeClientUninitialized
		}
		if _, err := c.GetDynamicClient(); err != nil {
			return nil, err
		}
	}
	return c.KubeClient, nil
}

// UsableKubeClient returns the Kubernetes API client for best-effort discovery, or nil when none can be
// built yet (no pinned context, or an unreadable kubeconfig).
func (c *Client) UsableKubeClient() KubeClient {
	kc, err := c.RequireKubeClient()
	if err != nil {
		if !errors.Is(err, errKubeClientUninitialized) {
			logging.Warn("Kubernetes API client unavailable (context %q): %v", c.KubeContext, err)
		}
		return nil
	}
	return kc
}

// DecodeUnstructured converts a dynamic unstructured object into a standard typed Kubernetes API struct.
func DecodeUnstructured[T any](obj *unstructured.Unstructured) (*T, error) {
	if obj == nil {
		return nil, fmt.Errorf("nil Kubernetes object")
	}
	var out T
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// IsAPIVersionMissing reports whether err means the API group/version/resource itself is not served
// by the apiserver (as opposed to a named object returning 404 NotFound).
func IsAPIVersionMissing(err error) bool {
	if isNoMatchError(err) {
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

// ProbeGVRResourceExists reports whether a Kubernetes object exists via KubeClient without logging.
// A 403 Forbidden read returns exists=true, forbidden=true so non-admin users never trigger add-on installs.
func ProbeGVRResourceExists(kc KubeClient, gvr schema.GroupVersionResource, kindLabel, name, namespace string) (exists, forbidden bool, err error) {
	_, err = kc.GetResource(gvr, namespace, name)
	switch {
	case err == nil:
		return true, false, nil
	case IsNotFoundOrNoMatchError(err):
		return false, false, nil
	case IsForbiddenError(err):
		return true, true, nil
	default:
		return false, false, fmt.Errorf("failed to check %s %s: %w", kindLabel, name, err)
	}
}

// checkGVRResourceExists reports whether a Kubernetes object exists via KubeClient,
// logging a warning when 403 Forbidden causes it to assume existence.
func checkGVRResourceExists(kc KubeClient, gvr schema.GroupVersionResource, kindLabel, name, namespace string) (exists, forbidden bool, err error) {
	exists, forbidden, err = ProbeGVRResourceExists(kc, gvr, kindLabel, name, namespace)
	if forbidden {
		logging.Warn("Insufficient RBAC permissions to read %s %s (403 Forbidden). Assuming it exists.", kindLabel, name)
	}
	return exists, forbidden, err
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
	if gvr == JobGVR {
		bg := metav1.DeletePropagationBackground
		opts.PropagationPolicy = &bg
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultKubeClientTimeout)
	defer cancel()
	return r.Delete(ctx, name, opts)
}

// ApplyResource applies obj via Server-Side Apply (fieldManager="gcluster", force=true),
// falling back to Create on 403 Forbidden for create-only RBAC roles.
// An empty namespace applies a cluster-scoped resource.
func (d *DefaultKubeClient) ApplyResource(gvr schema.GroupVersionResource, namespace string, obj *unstructured.Unstructured) error {
	if obj == nil || strings.TrimSpace(obj.GetName()) == "" {
		return fmt.Errorf("cannot apply Kubernetes object without metadata.name")
	}
	r, err := d.resource(gvr, namespace)
	if err != nil {
		return err
	}
	data, err := obj.MarshalJSON()
	if err != nil {
		return fmt.Errorf("failed to serialize %s/%s for apply: %w", obj.GetKind(), obj.GetName(), err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultKubeWriteTimeout)
	defer cancel()
	_, err = r.Patch(ctx, obj.GetName(), k8stypes.ApplyPatchType, data, metav1.PatchOptions{
		FieldManager: ssaFieldManager,
		Force:        new(true),
	})
	if IsForbiddenError(err) && ctx.Err() == nil {
		// SSA requires the RBAC "patch" verb even for brand-new objects; fall back to Create
		// so least-privilege create-only roles (parity with client-side kubectl apply) still work.
		if _, createErr := r.Create(ctx, obj, metav1.CreateOptions{
			FieldManager: ssaFieldManager,
		}); createErr == nil {
			return nil
		} else if !apierrors.IsAlreadyExists(createErr) {
			return createErr
		}
	}
	return err
}

// ResolveGVR resolves an unknown GroupVersionKind via single-GV API discovery and caches results per GV.
func (d *DefaultKubeClient) ResolveGVR(gvk schema.GroupVersionKind) (schema.GroupVersionResource, bool, error) {
	if strings.TrimSpace(gvk.Version) == "" || strings.TrimSpace(gvk.Kind) == "" {
		return schema.GroupVersionResource{}, false, fmt.Errorf("invalid GroupVersionKind %s: version and kind are required", gvk)
	}
	if entry, found, fetched := d.gvrCache.lookup(gvk); found {
		return entry.gvr, entry.namespaced, nil
	} else if fetched {
		return schema.GroupVersionResource{}, false, &apimeta.NoKindMatchError{
			GroupKind:        gvk.GroupKind(),
			SearchedVersions: []string{gvk.Version},
		}
	}
	if d.discClient == nil {
		return schema.GroupVersionResource{}, false, fmt.Errorf("%w: cannot resolve resource mapping for %s", errDiscClientUninitialized, gvk)
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultKubeClientTimeout)
	defer cancel()
	gv := gvk.GroupVersion()
	list, err := d.discClient.discoverGroupVersionResources(ctx, gv.String())
	if err != nil {
		return schema.GroupVersionResource{}, false, err
	}
	if list != nil {
		if entry, ok := lookupOrStoreGVResources(d.gvrCache, gv, gvk, list.APIResources); ok {
			return entry.gvr, entry.namespaced, nil
		}
	}
	return schema.GroupVersionResource{}, false, &apimeta.NoKindMatchError{
		GroupKind:        gvk.GroupKind(),
		SearchedVersions: []string{gvk.Version},
	}
}

func trimAPIGroupVersion(groupVersion string) string {
	return strings.TrimFunc(groupVersion, func(r rune) bool {
		return r == '/' || unicode.IsSpace(r)
	})
}

func isJSONObject(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	return strings.HasPrefix(trimmed, "{") && json.Valid([]byte(trimmed))
}

// hasAPIGroupVersion checks whether the Kubernetes apiserver serves /apis/<groupVersion>
// via the non-privileged API discovery endpoint (implements k8s.apiGroupChecker).
func (c *Client) hasAPIGroupVersion(groupVersion string) (bool, error) {
	gv := trimAPIGroupVersion(groupVersion)
	if gv == "" {
		return false, nil
	}
	kc, err := c.RequireKubeClient()
	if err != nil {
		if errors.Is(err, errKubeClientUninitialized) {
			return false, fmt.Errorf("internal error: refusing to query Kubernetes API group %q without an explicit --context", gv)
		}
		return false, fmt.Errorf("failed to query Kubernetes API group %q: %w", gv, err)
	}
	return kc.HasAPIGroupVersion(context.Background(), gv)
}

// HasAPIGroupVersion probes /apis/<groupVersion> using discClient's shared *rest.RESTClient.
func (d *DefaultKubeClient) HasAPIGroupVersion(ctx context.Context, groupVersion string) (bool, error) {
	if d.discClient == nil {
		return false, errDiscClientUninitialized
	}
	return d.discClient.HasAPIGroupVersion(ctx, groupVersion)
}

// CheckAccess checks whether the current identity can perform verb on (group, resource)
// in namespace ("" checks cluster-wide permissions, matching kubectl auth can-i --all-namespaces).
func (d *DefaultKubeClient) CheckAccess(ctx context.Context, verb, group, resource, namespace string) (bool, error) {
	if d.dynClient == nil {
		return false, errDynClientUninitialized
	}
	ctx, cancel := withDefaultKubeTimeout(ctx)
	defer cancel()
	req := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "authorization.k8s.io/v1",
			"kind":       "SelfSubjectAccessReview",
			"spec": map[string]any{
				"resourceAttributes": map[string]any{
					"verb":      verb,
					"group":     group,
					"resource":  resource,
					"namespace": namespace,
				},
			},
		},
	}
	resp, err := d.dynClient.Resource(ssarGVR).Create(ctx, req, metav1.CreateOptions{})
	if err != nil {
		return false, err
	}
	ssar, err := DecodeUnstructured[authorizationv1.SelfSubjectAccessReview](resp)
	if err != nil {
		return false, fmt.Errorf("failed to decode SelfSubjectAccessReview response: %w", err)
	}
	if !ssar.Status.Allowed && strings.TrimSpace(ssar.Status.EvaluationError) != "" {
		return false, fmt.Errorf("access review evaluation error for %s %s: %s", verb, resource, ssar.Status.EvaluationError)
	}
	return ssar.Status.Allowed, nil
}

func lookupOrStoreGVResources(cache *gvrDiscoveryCache, gv schema.GroupVersion, target schema.GroupVersionKind, resources []metav1.APIResource) (staticGVREntry, bool) {
	if cache != nil {
		cache.storeGV(gv, resources)
		entry, found, _ := cache.lookup(target)
		return entry, found
	}
	for _, r := range resources {
		if gvk, entry, ok := apiResourceGVREntry(gv, r); ok && gvk == target {
			return entry, true
		}
	}
	return staticGVREntry{}, false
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

func (d *DefaultKubeClient) resolveWorkloadOwnerUID(namespace, workloadName string) (string, error) {
	if d.jobSetEnabled != nil && !d.jobSetEnabled() {
		return d.resolveBatchJobOwnerUID(namespace, workloadName, nil)
	}
	jobset, err := d.GetResource(JobSetGVR, namespace, workloadName)
	if err == nil {
		uid := string(jobset.GetUID())
		if uid == "" {
			return "", fmt.Errorf("jobset %s has no UID", workloadName)
		}
		return uid, nil
	}
	if !IsNotFoundOrNoMatchError(err) {
		return "", fmt.Errorf("failed to get jobset %s in namespace %s: %w", workloadName, namespace, err)
	}
	return d.resolveBatchJobOwnerUID(namespace, workloadName, err)
}

func (d *DefaultKubeClient) resolveBatchJobOwnerUID(namespace, workloadName string, jobSetErr error) (string, error) {
	jobObj, jobErr := d.GetResource(JobGVR, namespace, workloadName)
	if jobErr != nil {
		if jobSetErr != nil && IsNotFoundOrNoMatchError(jobErr) {
			return "", fmt.Errorf("failed to get jobset %s in namespace %s: %w", workloadName, namespace, jobSetErr)
		}
		return "", fmt.Errorf("failed to get batch/v1 job %s in namespace %s: %w", workloadName, namespace, jobErr)
	}
	if jobObj.GetLabels()[WorkloadLabel] != workloadName {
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
	items, err := d.ListResources(JobSetGVR, namespace, labelSelector, "")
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
	loader := d.KubeconfigLoader
	if loader == nil {
		loader = orchestrator.DefaultKubeconfigLoader
	}
	cfg, err := loader()
	if err != nil {
		return "", fmt.Errorf("failed to load kubeconfig: %w. You can explicitly specify the namespace using the --gke-namespace flag", err)
	}

	// Use the injected context resolver (e.g., gcloud context names with zone-to-region fallback on GKE),
	// defaulting to generic kubeconfig context/cluster/current-context resolution.
	resolveCtx := d.resolveContext
	if resolveCtx == nil {
		resolveCtx = defaultContextResolver
	}
	_, kubeCtx, _, ok := resolveCtx(cfg, clusterName, location, projectID)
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
	return orchestrator.ContextNamespace(kubeCtx), nil
}

var (
	// dnsGatewayRejectedMarkers identify GKE DNS control-plane gateway, IAM, and VPC-SC rejections
	// that arrive as HTTP 403 / "Error from server (Forbidden)" and must not be mistaken for K8s RBAC.
	dnsGatewayRejectedMarkers = []string{
		"allow_external_traffic is disabled",
		"container.clusters.connect",
		"container.googleapis.com/clusters.connect",
		"prohibited by organization's policy",
		"vpcservicecontrols",
	}
	// nonRBACHTMLMarkers identify HTML error pages that can arrive inside a typed 403 StatusError
	// from apierrors.NewGenericServerResponse when a proxy/WAF responds with text/html.
	nonRBACHTMLMarkers = []string{
		"<!doctype",
		"<html",
		"</html>",
		"<title>",
	}
	// nonRBACFallbackMarkers identify proxy, WAF, transport, and credential-plugin errors on the
	// unstructured string fallback path (checked after typed StatusReasonForbidden so K8s usernames
	// or resource names containing words like "cloudflare" or "oauth2:" are not misclassified).
	nonRBACFallbackMarkers = []string{
		"proxyconnect",
		"tunnel connection failed",
		"received unexpected response",
		"from the server (",
		"access denied by proxy",
		"cloudflare",
		"x-amzn-errortype",
		"unable to connect to the server",
		"getting credentials",
		"oauth2:",
	}
)

// isDNSGatewayRejectedText reports whether text indicates a GKE DNS gateway, IAM clusters.connect,
// or VPC Service Controls 403 rejection rather than a Kubernetes RBAC denial.
func isDNSGatewayRejectedText(text string) bool {
	return ContainsAnyMarker(strings.ToLower(text), dnsGatewayRejectedMarkers)
}

// IsForbiddenError reports whether err indicates a Kubernetes RBAC 403 Forbidden error,
// rejecting transport/credential-plugin errors (*url.Error), non-RBAC 403s from proxies/WAFs
// (unexpected server responses or HTML), GKE DNS gateways, IAM clusters.connect, and VPC Service Controls.
func IsForbiddenError(err error) bool {
	if err == nil {
		return false
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return false
	}
	if apierrors.IsUnexpectedServerError(err) {
		return false
	}
	msg := strings.ToLower(strings.TrimSpace(err.Error()))
	if isDNSGatewayRejectedText(msg) || ContainsAnyMarker(msg, nonRBACHTMLMarkers) {
		return false
	}
	var statusErr apierrors.APIStatus
	if errors.As(err, &statusErr) {
		return statusErr.Status().Reason == metav1.StatusReasonForbidden
	}
	if ContainsAnyMarker(msg, nonRBACFallbackMarkers) {
		return false
	}
	return strings.Contains(msg, "error from server (forbidden)") ||
		strings.Contains(msg, "403 forbidden") ||
		strings.Contains(msg, " is forbidden:") ||
		strings.HasSuffix(msg, " is forbidden")
}
