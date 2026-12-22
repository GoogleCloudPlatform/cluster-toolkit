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
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

// RoundTripFunc adapts a function to http.RoundTripper.
type RoundTripFunc func(*http.Request) (*http.Response, error)

func (f RoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// NewCountingVersionAndListServer serves /version and an empty list for every request, counting hits.
func NewCountingVersionAndListServer(t *testing.T, hits *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/version" {
			_, _ = w.Write([]byte(`{"major":"1"}`))
			return
		}
		_, _ = w.Write([]byte(`{"apiVersion":"jobset.x-k8s.io/v1alpha2","kind":"JobSetList","items":[]}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// MockNamespaceableResource fakes a dynamic resource client with optional Get and List hooks.
type MockNamespaceableResource struct {
	dynamic.NamespaceableResourceInterface
	GetFunc  func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error)
	ListFunc func(ctx context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error)
}

func (m *MockNamespaceableResource) Get(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
	if m.GetFunc != nil {
		return m.GetFunc(ctx, name, options, subresources...)
	}
	return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, name)
}

func (m *MockNamespaceableResource) Namespace(ns string) dynamic.ResourceInterface {
	return m
}

func (m *MockNamespaceableResource) List(ctx context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
	if m.ListFunc != nil {
		return m.ListFunc(ctx, opts)
	}
	return &unstructured.UnstructuredList{Items: []unstructured.Unstructured{}}, nil
}

func (m *MockNamespaceableResource) Delete(ctx context.Context, name string, options metav1.DeleteOptions, subresources ...string) error {
	return nil
}

// MockDynamicClient is a dynamic.Interface whose Resource calls use the Get and List hooks.
type MockDynamicClient struct {
	dynamic.Interface
	GetFunc  func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error)
	ListFunc func(ctx context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error)
}

func (m *MockDynamicClient) Resource(resource schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	return &MockNamespaceableResource{
		GetFunc:  m.GetFunc,
		ListFunc: m.ListFunc,
	}
}

// VersionTrackingDynamicClient is a dynamic.Interface that routes calls to per-GVR hooks.
type VersionTrackingDynamicClient struct {
	dynamic.Interface
	ListByGVR   func(gvr schema.GroupVersionResource, ns string, opts metav1.ListOptions) (*unstructured.UnstructuredList, error)
	GetByGVR    func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error)
	PatchByGVR  func(gvr schema.GroupVersionResource, ns, name string, pt types.PatchType, data []byte) (*unstructured.Unstructured, error)
	DeleteByGVR func(gvr schema.GroupVersionResource, ns, name string, opts metav1.DeleteOptions) error
}

func (c *VersionTrackingDynamicClient) Resource(gvr schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	return &versionTrackingNSResource{client: c, gvr: gvr}
}

type versionTrackingNSResource struct {
	dynamic.NamespaceableResourceInterface
	client *VersionTrackingDynamicClient
	gvr    schema.GroupVersionResource
	ns     string
}

func (r *versionTrackingNSResource) Namespace(ns string) dynamic.ResourceInterface {
	return &versionTrackingNSResource{client: r.client, gvr: r.gvr, ns: ns}
}

func (r *versionTrackingNSResource) List(_ context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
	if r.client.ListByGVR != nil {
		return r.client.ListByGVR(r.gvr, r.ns, opts)
	}
	return &unstructured.UnstructuredList{}, nil
}

func (r *versionTrackingNSResource) Get(_ context.Context, name string, _ metav1.GetOptions, _ ...string) (*unstructured.Unstructured, error) {
	if r.client.GetByGVR != nil {
		return r.client.GetByGVR(r.gvr, r.ns, name)
	}
	return nil, apierrors.NewNotFound(r.gvr.GroupResource(), name)
}

func (r *versionTrackingNSResource) Patch(_ context.Context, name string, pt types.PatchType, data []byte, _ metav1.PatchOptions, _ ...string) (*unstructured.Unstructured, error) {
	if r.client.PatchByGVR != nil {
		return r.client.PatchByGVR(r.gvr, r.ns, name, pt, data)
	}
	return &unstructured.Unstructured{}, nil
}

func (r *versionTrackingNSResource) Delete(_ context.Context, name string, opts metav1.DeleteOptions, _ ...string) error {
	if r.client.DeleteByGVR != nil {
		return r.client.DeleteByGVR(r.gvr, r.ns, name, opts)
	}
	return nil
}

// StubDynClient is an otherwise unimplemented dynamic.Interface identified by ID, for client-swap assertions.
type StubDynClient struct {
	dynamic.Interface
	ID string
}
