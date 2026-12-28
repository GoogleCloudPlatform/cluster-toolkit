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

package k8stest

import (
	"context"
	"fmt"
	"hpc-toolkit/pkg/orchestrator"
	"slices"
	"sync"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// AppliedObject records one MockKubeClient.ApplyResource call.
type AppliedObject struct {
	GVR       schema.GroupVersionResource
	Namespace string
	Object    *unstructured.Unstructured
}

// AccessCheck records one MockKubeClient.CheckAccess call.
type AccessCheck struct {
	Verb      string
	Group     string
	Resource  string
	Namespace string
}

// MockKubeClient is an in-memory KubeClient whose fixtures and recorded calls are exported for assertions.
type MockKubeClient struct {
	mu                 sync.Mutex
	Namespace          string
	Workloads          []string
	WorkloadsResponses [][]string
	WorkloadCallCount  int
	Err                error
	ExplicitEmpty      bool

	JobSets []orchestrator.JobStatus

	// Fixtures keyed by gvr.Resource.
	Objects                map[string][]unstructured.Unstructured
	ListErrs               map[string]error
	ListNamespaces         map[string]string
	ListLabelSelectors     map[string]string
	ListCounts             map[string]int
	GetErr                 error
	GetErrs                map[string]error
	GetCounts              map[string]int
	DeleteErrs             map[string]error
	Deleted                map[string][]string
	DeletePre              map[string]*metav1.Preconditions
	Applied                []AppliedObject
	ApplyErr               error
	ApplyErrs              map[string]error
	ApplyFunc              func(gvr schema.GroupVersionResource, namespace string, obj *unstructured.Unstructured) error
	ResolveGVRFunc         func(gvk schema.GroupVersionKind) (schema.GroupVersionResource, bool, error)
	APIGroups              map[string]bool
	APIGroupErrs           map[string]error
	APIGroupCalls          []string
	HasAPIGroupVersionFunc func(ctx context.Context, groupVersion string) (bool, error)
	AccessChecks           []AccessCheck
	CheckAccessFunc        func(ctx context.Context, verb, group, resource, namespace string) (bool, error)
	FilterLabels           bool
	GetFunc                func(gvr schema.GroupVersionResource, namespace, name string) (*unstructured.Unstructured, error)
	ListFunc               func(gvr schema.GroupVersionResource, namespace, labelSelector, fieldSelector string) ([]unstructured.Unstructured, error)
}

func (m *MockKubeClient) ListWorkloads(namespace string, workloadName string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	idx := m.WorkloadCallCount
	m.WorkloadCallCount++
	if len(m.WorkloadsResponses) > 0 {
		if idx < len(m.WorkloadsResponses) {
			return m.WorkloadsResponses[idx], m.Err
		}
		return m.WorkloadsResponses[len(m.WorkloadsResponses)-1], m.Err
	}
	return m.Workloads, m.Err
}

func (m *MockKubeClient) ListJobSets(namespace string, labelSelector string) ([]orchestrator.JobStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.JobSets) > 0 {
		return append([]orchestrator.JobStatus(nil), m.JobSets...), m.Err
	}
	return []orchestrator.JobStatus{}, m.Err
}

func matchesMockLabels(obj unstructured.Unstructured, sel labels.Selector, strict bool) bool {
	if sel == nil {
		return true
	}
	objLabels := obj.GetLabels()
	if strict {
		return sel.Matches(labels.Set(objLabels))
	}
	if len(objLabels) == 0 {
		return true
	}
	reqs, selectable := sel.Requirements()
	if !selectable {
		return true
	}
	hasRelevantKey := false
	for _, r := range reqs {
		if _, ok := objLabels[r.Key()]; ok {
			hasRelevantKey = true
			break
		}
	}
	if !hasRelevantKey {
		return true
	}
	return sel.Matches(labels.Set(objLabels))
}

func (m *MockKubeClient) recordListMeta(resource, namespace, labelSelector string) {
	if m.ListNamespaces != nil {
		m.ListNamespaces[resource] = namespace
	}
	if m.ListLabelSelectors != nil {
		m.ListLabelSelectors[resource] = labelSelector
	}
	if m.ListCounts != nil {
		m.ListCounts[resource]++
	}
}

func (m *MockKubeClient) ListResources(gvr schema.GroupVersionResource, namespace, labelSelector, fieldSelector string) ([]unstructured.Unstructured, error) {
	m.mu.Lock()
	m.recordListMeta(gvr.Resource, namespace, labelSelector)
	listFn := m.ListFunc
	if listFn != nil {
		m.mu.Unlock()
		return listFn(gvr, namespace, labelSelector, fieldSelector)
	}
	defer m.mu.Unlock()
	if err := m.ListErrs[gvr.Resource]; err != nil {
		return nil, err
	}
	var sel labels.Selector
	if labelSelector != "" {
		var err error
		sel, err = labels.Parse(labelSelector)
		if err != nil {
			return nil, fmt.Errorf("invalid label selector %q: %w", labelSelector, err)
		}
	}
	var out []unstructured.Unstructured
	for _, obj := range m.Objects[gvr.Resource] {
		if namespace != "" && obj.GetNamespace() != "" && obj.GetNamespace() != namespace {
			continue
		}
		if !matchesMockLabels(obj, sel, m.FilterLabels) {
			continue
		}
		out = append(out, *obj.DeepCopy())
	}
	return out, nil
}

func validateClusterScopedNamespace(gvr schema.GroupVersionResource, op, namespace string) error {
	if gvr.Resource == "persistentvolumes" && namespace != "" {
		return fmt.Errorf("cluster-scoped %s %s must pass empty namespace, got %q", gvr.Resource, op, namespace)
	}
	return nil
}

func (m *MockKubeClient) GetResource(gvr schema.GroupVersionResource, namespace, name string) (*unstructured.Unstructured, error) {
	if err := validateClusterScopedNamespace(gvr, "lookup", namespace); err != nil {
		return nil, err
	}
	m.mu.Lock()
	if m.GetCounts != nil {
		m.GetCounts[gvr.Resource]++
	}
	getFn := m.GetFunc
	if getFn != nil {
		m.mu.Unlock()
		return getFn(gvr, namespace, name)
	}
	defer m.mu.Unlock()
	for _, key := range []string{
		gvr.Resource + "/" + namespace + "/" + name,
		gvr.Resource + "/" + name,
		gvr.Resource,
	} {
		if err := m.GetErrs[key]; err != nil {
			return nil, err
		}
	}
	if m.GetErr != nil {
		return nil, m.GetErr
	}
	if !slices.Contains(m.Deleted[gvr.Resource], name) {
		for i := range m.Objects[gvr.Resource] {
			obj := &m.Objects[gvr.Resource][i]
			if obj.GetName() != name {
				continue
			}
			if namespace != "" && obj.GetNamespace() != "" && obj.GetNamespace() != namespace {
				continue
			}
			return obj.DeepCopy(), nil
		}
	}
	return nil, apierrors.NewNotFound(gvr.GroupResource(), name)
}

func (m *MockKubeClient) DeleteResource(gvr schema.GroupVersionResource, namespace, name string, pre *metav1.Preconditions) error {
	if err := validateClusterScopedNamespace(gvr, "delete", namespace); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.DeleteErrs[gvr.Resource]; err != nil {
		return err
	}
	if m.Deleted == nil {
		m.Deleted = map[string][]string{}
	}
	if m.DeletePre == nil {
		m.DeletePre = map[string]*metav1.Preconditions{}
	}
	m.DeletePre[name] = pre
	m.Deleted[gvr.Resource] = append(m.Deleted[gvr.Resource], name)
	return nil
}

func (m *MockKubeClient) ApplyResource(gvr schema.GroupVersionResource, namespace string, obj *unstructured.Unstructured) error {
	m.mu.Lock()
	fn := m.ApplyFunc
	m.mu.Unlock()
	if fn != nil {
		return fn(gvr, namespace, obj)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.ApplyErrs[gvr.Resource]; err != nil {
		return err
	}
	if m.ApplyErr != nil {
		return m.ApplyErr
	}
	var copied *unstructured.Unstructured
	if obj != nil {
		copied = obj.DeepCopy()
	}
	m.Applied = append(m.Applied, AppliedObject{
		GVR:       gvr,
		Namespace: namespace,
		Object:    copied,
	})
	return nil
}

func (m *MockKubeClient) ResolveGVR(gvk schema.GroupVersionKind) (schema.GroupVersionResource, bool, error) {
	m.mu.Lock()
	fn := m.ResolveGVRFunc
	m.mu.Unlock()
	if fn != nil {
		return fn(gvk)
	}
	return schema.GroupVersionResource{}, false, &meta.NoKindMatchError{
		GroupKind:        gvk.GroupKind(),
		SearchedVersions: []string{gvk.Version},
	}
}

func (m *MockKubeClient) HasAPIGroupVersion(ctx context.Context, groupVersion string) (bool, error) {
	m.mu.Lock()
	m.APIGroupCalls = append(m.APIGroupCalls, groupVersion)
	fn := m.HasAPIGroupVersionFunc
	if fn != nil {
		m.mu.Unlock()
		return fn(ctx, groupVersion)
	}
	err := m.APIGroupErrs[groupVersion]
	present := m.APIGroups[groupVersion]
	m.mu.Unlock()
	if err != nil {
		return false, err
	}
	return present, nil
}

func (m *MockKubeClient) CheckAccess(ctx context.Context, verb, group, resource, namespace string) (bool, error) {
	m.mu.Lock()
	m.AccessChecks = append(m.AccessChecks, AccessCheck{
		Verb:      verb,
		Group:     group,
		Resource:  resource,
		Namespace: namespace,
	})
	fn := m.CheckAccessFunc
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, verb, group, resource, namespace)
	}
	return true, nil
}

func (m *MockKubeClient) GetCurrentNamespace(clusterName, location, projectID string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ExplicitEmpty {
		return "", m.Err
	}
	if m.Namespace != "" {
		return m.Namespace, nil
	}
	return "default", m.Err
}

// CountingKubeClient wraps MockKubeClient to count GetCurrentNamespace calls.
type CountingKubeClient struct {
	MockKubeClient
	Calls int
}

func (c *CountingKubeClient) GetCurrentNamespace(clusterName, location, projectID string) (string, error) {
	c.Calls++
	return c.MockKubeClient.GetCurrentNamespace(clusterName, location, projectID)
}
