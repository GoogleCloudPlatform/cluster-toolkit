// Copyright 2026 "Google LLC"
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

package gke

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"hpc-toolkit/pkg/config"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/k8s"
	"hpc-toolkit/pkg/shell"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"k8s.io/client-go/util/jsonpath"
	k8syaml "sigs.k8s.io/yaml"
)

func setupMockMachineConfig(t *testing.T) {
	mockJSON := `{
	  "cpus": {
	    "custom-c2-60": {"count": 60, "memoryMb": 240000},
	    "t2a-custom-16": {"count": 16, "memoryMb": 64000},
	    "c2-standard-60": {"count": 60, "memoryMb": 240000},
	    "nvidia-tesla-a100": {"count": 12, "memoryMb": 48000},
	    "nvidia-h100-mega-80gb": {"count": 80, "memoryMb": 320000},
	    "nvidia-gb200": {"count": 96, "memoryMb": 384000},
	    "nvidia-l4": {"count": 12, "memoryMb": 48000},
	    "tpu-v6e-slice": {"count": 8, "memoryMb": 32768},
	    "nvidia-unknown-new-gpu": {"count": 8, "memoryMb": 32000},
	    "n2-standard-2": {"count": 2, "memoryMb": 8000},
	    "n2-standard-4": {"count": 4, "memoryMb": 16000},
	    "g2-standard-48": {"count": 48, "memoryMb": 192000},
	    "ct6e-standard-8t": {"count": 8, "memoryMb": 32768}
	  },
	  "gpus": {
	    "nvidia-tesla-a100": {"count": 1, "type": "nvidia-tesla-a100"},
	    "nvidia-h100-mega-80gb": {"count": 1, "type": "nvidia-h100-mega-80gb"},
	    "nvidia-gb200": {"count": 1, "type": "nvidia-gb200"},
	    "nvidia-l4": {"count": 1, "type": "nvidia-l4"},
	    "nvidia-unknown-new-gpu": {"count": 1, "type": "nvidia-unknown-new-gpu"},
	    "g2-standard-48": {"count": 4, "type": "nvidia-l4"}
	  },
	  "tpus": {
	    "tpu-v6e-slice": {"count": 4},
	    "ct6e-standard-8t": {"count": 8}
	  }
	}`
	config.ClearMachineTypeCache()
	t.Setenv("GHPC_MOCK_MACHINE_CONFIG", mockJSON)
	t.Setenv("GCLUSTER_TELEMETRY_IMAGE", "")
	t.Setenv("GCLUSTER_LABEL_SCHEME", "")
	t.Cleanup(config.ClearMachineTypeCache)
}

type MockExecutor struct {
	mu          sync.Mutex
	responses   map[string][]shell.CommandResult
	callCount   map[string]int
	calls       []string        // every command passed to ExecuteCommand, in order
	streamCalls []string        // commands passed to ExecuteCommandStream
	contexts    []string        // --context values stripped from kubectl calls, in order
	timeouts    []time.Duration // timeouts passed to ExecuteCommandWithTimeout, in order
}

func NewMockExecutor(responses map[string][]shell.CommandResult) *MockExecutor {
	return &MockExecutor{
		responses: responses,
		callCount: make(map[string]int),
	}
}

// gcloudFallbackClusterDescriber always delegates to the gcloud CLI fallback in unit tests.
type gcloudFallbackClusterDescriber struct{}

func (gcloudFallbackClusterDescriber) DescribeCluster(_ context.Context, _, _, _ string) ([]byte, error) {
	return nil, errGKEAPIFallbackToGCloud
}

// gcloudFallbackResourcePolicyDescriber always delegates to the gcloud CLI fallback in unit tests.
type gcloudFallbackResourcePolicyDescriber struct{}

func (gcloudFallbackResourcePolicyDescriber) DescribeResourcePolicy(_ context.Context, _, _, _ string) ([]byte, error) {
	return nil, errGKEAPIFallbackToGCloud
}

func newTestGKEOrchestrator(executor Executor) *GKEOrchestrator {
	return &GKEOrchestrator{
		executor:          executor,
		kubeClient:        &MockKubeClient{Namespace: "default"},
		machineTypeClient: &MockMachineTypeClient{Executor: executor},
		machineCapCache:   make(map[string]MachineTypeCap),
		submissionSession: newSubmissionSession(),
		// Never read the developer's real kubeconfig in unit tests.
		kubeconfigLoader:        func() (*clientcmdapi.Config, error) { return clientcmdapi.NewConfig(), nil },
		preflightClient:         &fakePreflightClient{},
		clusterDescriber:        gcloudFallbackClusterDescriber{},
		resourcePolicyDescriber: gcloudFallbackResourcePolicyDescriber{},
		contextProber:           func(string) (probeOutcome, string) { return probeOK, "" },
	}
}

func (m *MockExecutor) ExecuteCommand(name string, args ...string) shell.CommandResult {
	m.mu.Lock()
	defer m.mu.Unlock()
	// Match keys without the pinned --context; the stripped value is recorded for assertions.
	args = m.stripContext(name, args)
	cmdKey := name + " " + strings.Join(args, " ")
	m.calls = append(m.calls, cmdKey)

	for key, results := range m.responses {
		if strings.HasPrefix(cmdKey, key) {
			count := m.callCount[key]
			if count < len(results) {
				m.callCount[key]++
				return results[count]
			}
		}
	}

	return shell.CommandResult{
		ExitCode: 1,
		Stderr:   fmt.Sprintf("mock error: unexpected command: %s", cmdKey),
	}
}

func (m *MockExecutor) ExecuteCommandWithTimeout(timeout time.Duration, name string, args ...string) shell.CommandResult {
	m.mu.Lock()
	m.timeouts = append(m.timeouts, timeout)
	m.mu.Unlock()
	return m.ExecuteCommand(name, args...)
}

func (m *MockExecutor) ExecuteCommandStream(name string, args ...string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	args = m.stripContext(name, args)
	m.streamCalls = append(m.streamCalls, name+" "+strings.Join(args, " "))
	return nil
}

func (m *MockExecutor) stripContext(name string, args []string) []string {
	if name != "kubectl" {
		return args
	}
	if len(args) > 2 && args[0] == "--context" {
		m.contexts = append(m.contexts, args[1])
		return args[2:]
	}
	if len(args) == 0 || args[0] != "config" {
		m.contexts = append(m.contexts, "")
	}
	return args
}

// assertAllKubectlPinned fails unless every kubectl call carried --context ctx.
func (m *MockExecutor) assertAllKubectlPinned(t *testing.T, ctx string) {
	t.Helper()
	if len(m.contexts) == 0 {
		t.Fatalf("no kubectl call carried --context; expected %q", ctx)
	}
	for _, got := range m.contexts {
		if got != ctx {
			t.Errorf("kubectl pinned to %q, want %q", got, ctx)
		}
	}
}

type appliedObject struct {
	GVR       schema.GroupVersionResource
	Namespace string
	Object    *unstructured.Unstructured
}

type MockKubeClient struct {
	mu                 sync.Mutex
	Namespace          string
	Workloads          []string
	WorkloadsResponses [][]string
	WorkloadCallCount  int
	Err                error
	ExplicitEmpty      bool

	DeleteJobSetErr error
	DeletedJobSets  []string
	JobSets         []orchestrator.JobStatus

	// Fixtures keyed by gvr.Resource.
	Objects            map[string][]unstructured.Unstructured
	ListErrs           map[string]error
	ListNamespaces     map[string]string
	ListFieldSelectors map[string]string
	ListLabelSelectors map[string]string
	ListCounts         map[string]int
	GetErr             error
	GetErrs            map[string]error
	GetCounts          map[string]int
	DeleteErrs         map[string]error
	Deleted            map[string][]string
	DeletePre          map[string]*metav1.Preconditions
	Applied            []appliedObject
	ApplyErr           error
	ApplyErrs          map[string]error
	ApplyFunc          func(gvr schema.GroupVersionResource, namespace string, obj *unstructured.Unstructured) error
	ResolveGVRFunc     func(gvk schema.GroupVersionKind) (schema.GroupVersionResource, bool, error)
	FilterLabels       bool
	GetFunc            func(gvr schema.GroupVersionResource, namespace, name string) (*unstructured.Unstructured, error)
	ListFunc           func(gvr schema.GroupVersionResource, namespace, labelSelector, fieldSelector string) ([]unstructured.Unstructured, error)
}

func managedStorageObject(kind, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"kind": kind,
		"metadata": map[string]interface{}{
			"name": name,
			"labels": map[string]interface{}{
				managedByLabel:                     managedByValue,
				"gcluster.google.com/storage-type": "gcsfuse",
			},
		},
	}}
}

func unmanagedStorageObject(kind, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"kind":     kind,
		"metadata": map[string]interface{}{"name": name},
	}}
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

func (m *MockKubeClient) DeleteJobSet(namespace string, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.DeletedJobSets = append(m.DeletedJobSets, name)
	if m.DeleteJobSetErr != nil {
		return m.DeleteJobSetErr
	}
	return m.Err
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

func (m *MockKubeClient) recordListMeta(resource, namespace, labelSelector, fieldSelector string) {
	if m.ListNamespaces != nil {
		m.ListNamespaces[resource] = namespace
	}
	if m.ListFieldSelectors != nil {
		m.ListFieldSelectors[resource] = fieldSelector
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
	m.recordListMeta(gvr.Resource, namespace, labelSelector, fieldSelector)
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

func (m *MockKubeClient) GetResource(gvr schema.GroupVersionResource, namespace, name string) (*unstructured.Unstructured, error) {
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
	m.Applied = append(m.Applied, appliedObject{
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

func testPVCObject(ns, name, volumeName, storageClass, provisioner string) unstructured.Unstructured {
	spec := map[string]any{}
	if volumeName != "" {
		spec["volumeName"] = volumeName
	}
	if storageClass != "" {
		spec["storageClassName"] = storageClass
	}
	meta := map[string]any{"name": name}
	if ns != "" {
		meta["namespace"] = ns
	}
	if provisioner != "" {
		meta["annotations"] = map[string]any{
			"volume.kubernetes.io/storage-provisioner": provisioner,
		}
	}
	return unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "PersistentVolumeClaim",
		"metadata":   meta,
		"spec":       spec,
	}}
}

func testPVObject(name, csiDriver string) unstructured.Unstructured {
	spec := map[string]any{}
	if csiDriver != "" {
		spec["csi"] = map[string]any{"driver": csiDriver}
	}
	return unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "PersistentVolume",
		"metadata":   map[string]any{"name": name},
		"spec":       spec,
	}}
}

func testStorageClassObject(name, provisioner string) unstructured.Unstructured {
	return unstructured.Unstructured{Object: map[string]any{
		"apiVersion":  "storage.k8s.io/v1",
		"kind":        "StorageClass",
		"metadata":    map[string]any{"name": name},
		"provisioner": provisioner,
	}}
}

func testNamespaceObject(name string) unstructured.Unstructured {
	return unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Namespace",
		"metadata":   map[string]any{"name": name},
	}}
}

func testCRDObject(name string) unstructured.Unstructured {
	return unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apiextensions.k8s.io/v1",
		"kind":       "CustomResourceDefinition",
		"metadata":   map[string]any{"name": name},
	}}
}

func testServiceObject(ns, name string) unstructured.Unstructured {
	return unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Service",
		"metadata":   map[string]any{"name": name, "namespace": ns},
	}}
}

func testEndpointSliceObject(ns, serviceName string, ready bool, addresses ...string) unstructured.Unstructured {
	addrs := make([]any, 0, len(addresses))
	for _, a := range addresses {
		addrs = append(addrs, a)
	}
	ep := map[string]any{
		"conditions": map[string]any{"ready": ready},
	}
	if len(addrs) > 0 {
		ep["addresses"] = addrs
	}
	return unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "discovery.k8s.io/v1",
		"kind":       "EndpointSlice",
		"metadata": map[string]any{
			"name":      serviceName + "-slice",
			"namespace": ns,
			"labels":    map[string]any{"kubernetes.io/service-name": serviceName},
		},
		"endpoints": []any{ep},
	}}
}

func testKueueDeploymentObject(version string, replicas, available int64) unstructured.Unstructured {
	return unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata": map[string]any{
			"name":       "kueue-controller-manager",
			"namespace":  "kueue-system",
			"generation": int64(1),
		},
		"spec": map[string]any{
			"replicas": replicas,
			"template": map[string]any{
				"spec": map[string]any{
					"containers": []any{
						map[string]any{
							"name":  "manager",
							"image": "registry.k8s.io/kueue/kueue:" + version,
						},
					},
				},
			},
		},
		"status": map[string]any{
			"observedGeneration": int64(1),
			"replicas":           replicas,
			"updatedReplicas":    replicas,
			"availableReplicas":  available,
		},
	}}
}

func testLocalQueueObject(ns, name, clusterQueue string) unstructured.Unstructured {
	spec := map[string]any{}
	if clusterQueue != "" {
		spec["clusterQueue"] = clusterQueue
	}
	return unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kueue.x-k8s.io/v1beta2",
		"kind":       "LocalQueue",
		"metadata":   map[string]any{"name": name, "namespace": ns},
		"spec":       spec,
	}}
}

func testClusterQueueObject(name string, coveredResources ...string) unstructured.Unstructured {
	cov := make([]any, 0, len(coveredResources))
	for _, r := range coveredResources {
		cov = append(cov, r)
	}
	spec := map[string]any{}
	if len(cov) > 0 {
		spec["resourceGroups"] = []any{
			map[string]any{"coveredResources": cov},
		}
	}
	return unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kueue.x-k8s.io/v1beta2",
		"kind":       "ClusterQueue",
		"metadata":   map[string]any{"name": name},
		"spec":       spec,
	}}
}

func testResourceFlavorObject(name, accelLabel, topology string) unstructured.Unstructured {
	nodeLabels := map[string]any{}
	metaLabels := map[string]any{}
	if accelLabel != "" {
		metaLabels["cloud.google.com/gke-tpu-accelerator"] = accelLabel
		nodeLabels["cloud.google.com/gke-tpu-accelerator"] = accelLabel
	}
	if topology != "" {
		nodeLabels[tpuTopologyLabel] = topology
	}
	return unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kueue.x-k8s.io/v1beta2",
		"kind":       "ResourceFlavor",
		"metadata":   map[string]any{"name": name, "labels": metaLabels},
		"spec":       map[string]any{"nodeLabels": nodeLabels},
	}}
}

func testTPUNodeObject(name, accelLabel, topology string) unstructured.Unstructured {
	lbls := map[string]any{}
	if accelLabel != "" {
		lbls["cloud.google.com/gke-tpu-accelerator"] = accelLabel
	}
	if topology != "" {
		lbls[tpuTopologyLabel] = topology
	}
	return unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Node",
		"metadata":   map[string]any{"name": name, "labels": lbls},
	}}
}

func testTopologyObject(name string, nodeLabels ...string) unstructured.Unstructured {
	levels := make([]any, 0, len(nodeLabels))
	for _, lbl := range nodeLabels {
		levels = append(levels, map[string]any{"nodeLabel": lbl})
	}
	return unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kueue.x-k8s.io/v1beta2",
		"kind":       "Topology",
		"metadata":   map[string]any{"name": name},
		"spec":       map[string]any{"levels": levels},
	}}
}

func testAdmissionCheckObject(name, controllerName string) unstructured.Unstructured {
	return unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kueue.x-k8s.io/v1beta2",
		"kind":       "AdmissionCheck",
		"metadata":   map[string]any{"name": name},
		"spec":       map[string]any{"controllerName": controllerName},
	}}
}

func testPriorityClassObject(name string) unstructured.Unstructured {
	return unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "scheduling.k8s.io/v1",
		"kind":       "PriorityClass",
		"metadata":   map[string]any{"name": name},
	}}
}

func testCSIDriverObject(name string) unstructured.Unstructured {
	return unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "storage.k8s.io/v1",
		"kind":       "CSIDriver",
		"metadata":   map[string]any{"name": name},
	}}
}

func testUnstructuredFromJSON(t *testing.T, raw string) unstructured.Unstructured {
	t.Helper()
	var obj map[string]any
	if err := json.Unmarshal([]byte(raw), &obj); err != nil {
		t.Fatalf("testUnstructuredFromJSON: %v", err)
	}
	return unstructured.Unstructured{Object: obj}
}

func testUnstructuredListFromJSON(t *testing.T, raw string) []unstructured.Unstructured {
	t.Helper()
	var list struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		t.Fatalf("testUnstructuredListFromJSON: %v", err)
	}
	out := make([]unstructured.Unstructured, 0, len(list.Items))
	for _, item := range list.Items {
		out = append(out, unstructured.Unstructured{Object: item})
	}
	return out
}

// testHealthyAddonsKubeClient returns a MockKubeClient populated with healthy JobSet + Kueue
// add-ons, target namespace ns, and a default LocalQueue/ClusterQueue.
func testHealthyAddonsKubeClient(ns string) *MockKubeClient {
	if ns == "" {
		ns = "default"
	}
	return &MockKubeClient{
		Namespace: ns,
		Objects: map[string][]unstructured.Unstructured{
			"namespaces": {testNamespaceObject(ns)},
			"customresourcedefinitions": {
				testCRDObject("jobsets.jobset.x-k8s.io"),
				testCRDObject("clusterqueues.kueue.x-k8s.io"),
			},
			"services": {
				testServiceObject("jobset-system", "jobset-webhook-service"),
			},
			"endpointslices": {
				testEndpointSliceObject("jobset-system", "jobset-webhook-service", true, "10.0.0.1"),
				testEndpointSliceObject("kueue-system", "kueue-webhook-service", true, "10.0.0.2"),
			},
			"deployments": {
				testKueueDeploymentObject("v0.16.1", 1, 1),
			},
			"localqueues": {
				testLocalQueueObject(ns, "default", "default"),
			},
			"clusterqueues": {
				testClusterQueueObject("default", "cpu", "memory", "google.com/tpu", "nvidia.com/gpu"),
			},
		},
	}
}

func TestGenerateGKEManifest_Accelerators(t *testing.T) {
	setupMockMachineConfig(t)

	tests := []struct {
		name            string
		acceleratorType string
		cpuLimit        string
		memoryLimit     string
		gpuLimit        string
		tpuLimit        string
		wantLabels      []string
		wantLimits      []string
		dontWantLimits  []string
		wantErr         bool
	}{
		{
			name:            "A3 Mega (H100)",
			acceleratorType: "nvidia-h100-mega-80gb",
			cpuLimit:        "",
			memoryLimit:     "",
			gpuLimit:        "1",
			wantLabels:      []string{"cloud.google.com/gke-accelerator: nvidia-h100-mega-80gb"},
			wantLimits:      []string{`nvidia.com/gpu: "1"`},
			dontWantLimits:  []string{"google.com/tpu", "cpu:", "memory:"},
		},
		{
			name:            "A4X Max (GB200)",
			acceleratorType: "nvidia-gb200",
			cpuLimit:        "",
			memoryLimit:     "",
			gpuLimit:        "1",
			wantLabels:      []string{"cloud.google.com/gke-accelerator: nvidia-gb200"},
			wantLimits:      []string{`nvidia.com/gpu: "1"`},
			dontWantLimits:  []string{"google.com/tpu", "cpu:", "memory:"},
		},
		{
			name:            "G2 (L4)",
			acceleratorType: "nvidia-l4",
			cpuLimit:        "",
			memoryLimit:     "",
			gpuLimit:        "1",
			wantLabels:      []string{"cloud.google.com/gke-accelerator: nvidia-l4"},
			wantLimits:      []string{`nvidia.com/gpu: "1"`},
			dontWantLimits:  []string{"google.com/tpu", "cpu:", "memory:"},
		},
		{
			name:            "TPU v6e slice",
			acceleratorType: "tpu-v6e-slice",
			cpuLimit:        "",
			memoryLimit:     "",
			tpuLimit:        "4",
			wantLabels:      []string{"cloud.google.com/gke-tpu-accelerator: tpu-v6e-slice"},
			wantLimits:      []string{`google.com/tpu: "4"`},
			dontWantLimits:  []string{"nvidia.com/gpu", "cpu:", "memory:"},
		},
		{
			name:            "CPU Only (Default)",
			acceleratorType: "",
			wantErr:         true,
		},
		{
			name:            "Fallback NVIDIA",
			acceleratorType: "nvidia-unknown-new-gpu",
			cpuLimit:        "",
			memoryLimit:     "",
			gpuLimit:        "1",
			wantLabels:      []string{"cloud.google.com/gke-accelerator: nvidia-unknown-new-gpu"},
			wantLimits:      []string{`nvidia.com/gpu: "1"`},
			dontWantLimits:  []string{"google.com/tpu", "cpu:", "memory:"},
		},
		{
			name:            "Uniform CPU Machine via Accelerator Flag",
			acceleratorType: "n2-standard-2",
			cpuLimit:        "",
			memoryLimit:     "",
			wantLabels:      []string{},
			wantLimits:      []string{"cpu: 1065m"},
			dontWantLimits:  []string{"nvidia.com/gpu", "google.com/tpu"},
			wantErr:         false,
		},
		{
			name:            "Shared-Core CPU Machine (e2-medium)",
			acceleratorType: "e2-medium",
			cpuLimit:        "",
			memoryLimit:     "",
			wantLabels:      []string{},
			wantLimits:      []string{"cpu: 570m"},
			dontWantLimits:  []string{"nvidia.com/gpu", "google.com/tpu"},
			wantErr:         false,
		},
		{
			name:            "CPU Machine with SMT Disabled (threads_per_core=1)",
			acceleratorType: "n2-standard-4",
			cpuLimit:        "",
			memoryLimit:     "",
			wantLabels:      []string{},
			wantLimits:      []string{"cpu: 1065m"},
			dontWantLimits:  []string{"nvidia.com/gpu", "google.com/tpu"},
			wantErr:         false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			job := orchestrator.JobDefinition{
				WorkloadName:    "test-workload",
				CommandToRun:    "echo hello",
				ComputeType:     tt.acceleratorType,
				ClusterLocation: "us-central1-a",
			}

			mockResponses := map[string][]shell.CommandResult{
				"gcloud compute machine-types describe n2-standard-2 --zone=us-central1-a --format=json":          {{ExitCode: 0, Stdout: `{"guestCpus": 2}`}},
				"gcloud compute machine-types describe e2-medium --zone=us-central1-a --format=json":              {{ExitCode: 0, Stdout: `{"guestCpus": 2}`}},
				"gcloud compute machine-types describe n2-standard-4 --zone=us-central1-a --format=json":          {{ExitCode: 0, Stdout: `{"guestCpus": 4}`}},
				"gcloud compute machine-types describe nvidia-h100-mega-80gb --zone=us-central1-a --format=json":  {{ExitCode: 0, Stdout: `{"accelerators": [{"guestAcceleratorCount": 1, "guestAcceleratorType": "nvidia-h100-mega-80gb"}]}`}},
				"gcloud compute machine-types describe nvidia-gb200 --zone=us-central1-a --format=json":           {{ExitCode: 0, Stdout: `{"accelerators": [{"guestAcceleratorCount": 1, "guestAcceleratorType": "nvidia-gb200"}]}`}},
				"gcloud compute machine-types describe nvidia-l4 --zone=us-central1-a --format=json":              {{ExitCode: 0, Stdout: `{"accelerators": [{"guestAcceleratorCount": 1, "guestAcceleratorType": "nvidia-l4"}]}`}},
				"gcloud compute machine-types describe tpu-v6e-slice --zone=us-central1-a --format=json":          {{ExitCode: 0, Stdout: `{"accelerators": [{"guestAcceleratorCount": 4, "guestAcceleratorType": "tpu-v6e-slice"}]}`}},
				"gcloud compute machine-types describe nvidia-unknown-new-gpu --zone=us-central1-a --format=json": {{ExitCode: 0, Stdout: `{"accelerators": [{"guestAcceleratorCount": 1, "guestAcceleratorType": "nvidia-unknown-new-gpu"}]}`}},
			}
			mockExec := NewMockExecutor(mockResponses)
			orc := newTestGKEOrchestrator(mockExec)
			orc.projectID = "mock-project"
			orc.kubeClient = &MockKubeClient{
				Namespace: "default",
				Objects: map[string][]unstructured.Unstructured{
					"nodes": {testTPUNodeObject("tpu-node-0", "tpu-v6e-slice", "16x16")},
				},
			}
			orc.clusterDesc.NodePools = []gkeJobNodePool{
				{Config: gkeNodePoolConfig{MachineType: "nvidia-h100-mega-80gb"}},
				{Config: gkeNodePoolConfig{MachineType: "nvidia-gb200"}},
				{Config: gkeNodePoolConfig{MachineType: "nvidia-l4"}},
				{Config: gkeNodePoolConfig{MachineType: "tpu-v6e-slice"}},
				{Config: gkeNodePoolConfig{MachineType: "nvidia-unknown-new-gpu"}},
				{Config: gkeNodePoolConfig{MachineType: "n2-standard-2"}},
				{Config: gkeNodePoolConfig{MachineType: "e2-medium"}},
				{Config: gkeNodePoolConfig{MachineType: "n2-standard-4", AdvancedMachineFeatures: &gkeAdvancedMachineFeatures{ThreadsPerCore: "1"}}},
			}

			profile, isDynamicSlicing, isStaticSlicing, err := orc.resolveHardwareRequirements(&job)
			var manifest string
			if err == nil {
				var opts ManifestOptions
				opts, err = orc.PrepareManifestOptions(job, "test-image:latest", profile, isDynamicSlicing, isStaticSlicing)
				if err == nil {
					manifest, err = orc.GenerateGKEManifest(opts, profile)
				}
			}

			if (err != nil) != tt.wantErr {
				t.Fatalf("Manifest generation failed with error %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}

			for _, want := range tt.wantLabels {
				if !strings.Contains(manifest, want) {
					t.Errorf("manifest missing expected label %q\nManifest: %s", want, manifest)
				}
			}

			for _, want := range tt.wantLimits {
				if !strings.Contains(manifest, want) {
					t.Errorf("manifest missing expected limit %q\nManifest: %s", want, manifest)
				}
			}

			for _, dontWant := range tt.dontWantLimits {
				if strings.Contains(manifest, dontWant) {
					t.Errorf("manifest contains unexpected limit %q", dontWant)
				}
			}
		})
	}
}

func TestGenerateGKEManifest_Volumes(t *testing.T) {
	setupMockMachineConfig(t)
	orc := NewGKEOrchestrator()
	orc.projectID = "mock-project"
	mockExec := NewMockExecutor(map[string][]shell.CommandResult{
		"gcloud compute machine-types describe n2-standard-4 --zone=us-central1-a --format=json": {
			{ExitCode: 0, Stdout: `{"guestCpus": 4, "memoryMb": 16384}`},
		},
	})
	orc.SetExecutor(mockExec)
	orc.machineTypeClient = &MockMachineTypeClient{Executor: mockExec}
	orc.clusterDesc.NodePools = []gkeJobNodePool{
		{Config: gkeNodePoolConfig{MachineType: "n2-standard-4"}},
	}
	job := orchestrator.JobDefinition{
		WorkloadName:    "volume-test",
		CommandToRun:    "echo hello",
		ClusterLocation: "us-central1-a",
		ComputeType:     "n2-standard-4",
		RawMounts: []string{
			"gs://my-bucket;/data",
			"/host/path;/host",
			"my-pvc;/pvc",
		},
	}

	profile, isDynamicSlicing, isStaticSlicing, err := orc.resolveHardwareRequirements(&job)
	if err != nil {
		t.Fatalf("resolveHardwareRequirements failed: %v", err)
	}
	opts, err := orc.PrepareManifestOptions(job, "test-image:latest", profile, isDynamicSlicing, isStaticSlicing)
	if err != nil {
		t.Fatalf("prepareManifestOptions failed: %v", err)
	}

	opts.ComputeType = "n2-standard-4"
	manifest, err := orc.GenerateGKEManifest(opts, profile)

	if err != nil {
		t.Fatalf("GenerateGKEManifest failed: %v", err)
	}

	expectedSubStrs := []string{
		"gke-gcsfuse/volumes: \"true\"",
		"name: vol-0",
		"mountPath: /data",
		"name: vol-1",
		"mountPath: /host",
		"name: vol-2",
		"mountPath: /pvc",
		"csi:",
		"driver: gcsfuse.csi.storage.gke.io",
		"bucketName: my-bucket",
		"hostPath:",
		"path: /host/path",
		"persistentVolumeClaim:",
		"claimName: my-pvc",
	}

	for _, want := range expectedSubStrs {
		if !strings.Contains(manifest, want) {
			t.Errorf("manifest missing expected substring %q\nManifest: %s", want, manifest)
		}
	}
}

func TestGenerateGKEManifest_CommandEscaping(t *testing.T) {
	setupMockMachineConfig(t)
	mockResponses := map[string][]shell.CommandResult{
		"gcloud compute machine-types describe nvidia-l4 --zone=us-central1-a --format=json": {
			{ExitCode: 0, Stdout: `{"accelerators": [{"guestAcceleratorCount": 1}]}`},
		},
	}
	mockExec := NewMockExecutor(mockResponses)
	orc := newTestGKEOrchestrator(mockExec)
	orc.projectID = "mock-project"
	orc.clusterDesc.NodePools = []gkeJobNodePool{
		{Config: gkeNodePoolConfig{MachineType: "nvidia-l4"}},
	}
	opts := ManifestOptions{
		WorkloadName:    "test-workload",
		FullImageName:   "test-image:latest",
		CommandToRun:    `python -c "print('hello')"` + " && echo \"world\"",
		ComputeType:     "nvidia-l4",
		MachineType:     "nvidia-l4",
		ClusterLocation: "us-central1-a",
	}

	manifest, err := orc.GenerateGKEManifest(opts, JobProfile{})

	if err != nil {
		t.Fatalf("GenerateGKEManifest failed: %v", err)
	}

	// We expect the command to be properly rendered as a YAML list including the wrapper
	expectedSubStrs := []string{
		`command:`,
		`- "/bin/bash"`,
		`- "-c"`,
		`- "gcluster"`,
		`- "python -c \"print('hello')\" && echo \"world\""`,
	}
	for _, expected := range expectedSubStrs {
		if !strings.Contains(manifest, expected) {
			t.Errorf("manifest command string missing expected substring %q.\nActual manifest:\n%s", expected, manifest)
		}
	}
}

func TestInjectTolerations(t *testing.T) {
	orc := NewGKEOrchestrator()

	// Sample Deployment YAML
	inputYAML := `
apiVersion: apps/v1
kind: Deployment
metadata:
  name: jobset-controller-manager
  namespace: jobset-system
spec:
  template:
    metadata:
      labels:
        foo: bar
    spec:
      containers:
      - name: manager
        image: jobset:v0.1.0
`
	// Convert to byte array
	manifestBytes := []byte(inputYAML)

	// Clean and inject
	cleanedBytes, err := orc.cleanJobSetManifests(manifestBytes)
	if err != nil {
		t.Fatalf("cleanJobSetManifests failed: %v", err)
	}

	cleanedString := string(cleanedBytes)

	// Check for tolerations
	if !strings.Contains(cleanedString, "key: nvidia.com/gpu") {
		t.Errorf("Resulting manifest should contain nvidia.com/gpu toleration.\nGot:\n%s", cleanedString)
	}
	if !strings.Contains(cleanedString, "key: components.gke.io/gke-managed-components") {
		t.Errorf("Resulting manifest should contain components.gke.io/gke-managed-components toleration.\nGot:\n%s", cleanedString)
	}
	if !strings.Contains(cleanedString, "control-plane: controller-manager") {
		t.Errorf("Resulting manifest should contain control-plane: controller-manager label.\nGot:\n%s", cleanedString)
	}
}

func TestAwaitJobCompletion(t *testing.T) {
	workloadName := "test-workload"
	clusterName := "test-cluster"
	clusterLocation := "us-central1-a"
	projectID := "test-project"

	tests := []struct {
		name                   string
		mockNamespace          string
		mockWorkloads          []string
		mockWorkloadsResponses [][]string
		mockResponses          map[string][]shell.CommandResult
		expectedError          string
	}{
		{
			name:          "Successful completion",
			mockNamespace: "default",
			mockWorkloads: []string{"jobset-test-workload-abc"},
			mockResponses: map[string][]shell.CommandResult{
				"kubectl wait --for=condition=Finished workloads.kueue.x-k8s.io jobset-test-workload-abc -n default --timeout=1h": {
					{ExitCode: 0, Stdout: "workload condition met"},
				},
				"kubectl get jobset test-workload -n default -o json": {
					{ExitCode: 0, Stdout: `{"status": {"conditions": [{"type": "Completed", "status": "True", "lastTransitionTime": "2026-04-12T12:00:00Z"}]}}`},
				},
			},
			expectedError: "",
		},
		{
			name:          "Successful completion with JobSetCompleted condition",
			mockNamespace: "default",
			mockWorkloads: []string{"jobset-test-workload-abc"},
			mockResponses: map[string][]shell.CommandResult{
				"kubectl wait --for=condition=Finished workloads.kueue.x-k8s.io jobset-test-workload-abc -n default --timeout=1h": {
					{ExitCode: 0, Stdout: "workload condition met"},
				},
				"kubectl get jobset test-workload -n default -o json": {
					{ExitCode: 0, Stdout: `{"status": {"conditions": [{"type": "JobSetCompleted", "status": "True", "lastTransitionTime": "2026-04-12T12:00:00Z"}]}}`},
				},
			},
			expectedError: "",
		},
		{
			name:          "Successful completion with newer inactive Suspended condition",
			mockNamespace: "default",
			mockWorkloads: []string{"jobset-test-workload-abc"},
			mockResponses: map[string][]shell.CommandResult{
				"kubectl wait --for=condition=Finished workloads.kueue.x-k8s.io jobset-test-workload-abc -n default --timeout=1h": {
					{ExitCode: 0, Stdout: "workload condition met"},
				},
				"kubectl get jobset test-workload -n default -o json": {
					{ExitCode: 0, Stdout: `{"status": {"conditions": [{"type": "Completed", "status": "True", "lastTransitionTime": "2026-04-12T12:00:00Z"}, {"type": "Suspended", "status": "False", "lastTransitionTime": "2026-04-12T12:05:00Z"}]}}`},
				},
			},
			expectedError: "",
		},
		{
			name:                   "Successful completion with delayed Kueue workload discovery (retry)",
			mockNamespace:          "default",
			mockWorkloadsResponses: [][]string{{}, {"jobset-test-workload-abc"}},
			mockResponses: map[string][]shell.CommandResult{
				"kubectl wait --for=condition=Finished workloads.kueue.x-k8s.io jobset-test-workload-abc -n default --timeout=1h": {
					{ExitCode: 0, Stdout: "workload condition met"},
				},
				"kubectl get jobset test-workload -n default -o json": {
					{ExitCode: 0, Stdout: `{"status": {"conditions": [{"type": "Completed", "status": "True", "lastTransitionTime": "2026-04-12T12:00:00Z"}]}}`},
				},
			},
			expectedError: "",
		},
		{
			name:          "Job timeout",
			mockNamespace: "default",
			mockWorkloads: []string{"jobset-test-workload-abc"},
			mockResponses: map[string][]shell.CommandResult{
				"kubectl wait --for=condition=Finished workloads.kueue.x-k8s.io jobset-test-workload-abc -n default --timeout=1h": {
					{ExitCode: 1, Stderr: "timed out waiting for conditions to be met"},
				},
			},
			expectedError: "job timed out",
		},
		{
			name:          "Job finished but not completed",
			mockNamespace: "default",
			mockWorkloads: []string{"jobset-test-workload-abc"},
			mockResponses: map[string][]shell.CommandResult{
				"kubectl wait --for=condition=Finished workloads.kueue.x-k8s.io jobset-test-workload-abc -n default --timeout=1h": {
					{ExitCode: 0, Stdout: "workload condition met"},
				},
				"kubectl get jobset test-workload -n default -o json": {
					{ExitCode: 0, Stdout: `{"status": {"conditions": [{"type": "Failed", "status": "True", "lastTransitionTime": "2026-04-12T12:00:00Z"}]}}`},
				},
			},
			expectedError: "job completed unsuccessfully with status: Failed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockExecutor := &MockExecutor{responses: tt.mockResponses, callCount: make(map[string]int)}
			mockKube := &MockKubeClient{
				Namespace:          tt.mockNamespace,
				Workloads:          tt.mockWorkloads,
				WorkloadsResponses: tt.mockWorkloadsResponses,
			}
			orc := newTestGKEOrchestrator(mockExecutor)
			orc.kubeClient = mockKube
			orc.dynClient = &mockDynamicClient{} // Avoid loading real kubeconfig

			err := orc.awaitJobCompletion(workloadName, clusterName, clusterLocation, projectID, "1h", true)

			if tt.expectedError == "" {
				if err != nil {
					t.Errorf("Expected no error, but got: %v", err)
				}
			} else {
				if err == nil || !strings.Contains(err.Error(), tt.expectedError) {
					t.Errorf("Expected error containing %q, but got: %v", tt.expectedError, err)
				}
			}
		})
	}
}

func TestFindTargetWorkload(t *testing.T) {
	tests := []struct {
		name                   string
		timeout                time.Duration
		mockWorkloads          []string
		mockWorkloadsResponses [][]string
		mockErr                error
		wantWorkload           string
		expectedError          string
	}{
		{
			name:          "Immediate discovery",
			timeout:       50 * time.Millisecond,
			mockWorkloads: []string{"jobset-workload-1"},
			wantWorkload:  "jobset-workload-1",
		},
		{
			name:                   "Delayed discovery retry",
			timeout:                1 * time.Second,
			mockWorkloadsResponses: [][]string{{}, {"jobset-workload-delayed"}},
			wantWorkload:           "jobset-workload-delayed",
		},
		{
			name:          "Discovery timeout",
			timeout:       100 * time.Millisecond,
			mockWorkloads: []string{},
			expectedError: "failed to find Kueue workload for jobset test-workload (timed out waiting for Kueue to create workload)",
		},
		{
			name:          "Immediate discovery with timeout <= 0",
			timeout:       0,
			mockWorkloads: []string{"jobset-workload-instant"},
			wantWorkload:  "jobset-workload-instant",
		},
		{
			name:          "Discovery failure with timeout <= 0",
			timeout:       0,
			mockWorkloads: []string{},
			expectedError: "failed to find Kueue workload for jobset test-workload",
		},
		{
			name:          "KubeClient is nil",
			timeout:       50 * time.Millisecond,
			mockWorkloads: []string{"jobset-workload-1"},
			expectedError: "kubernetes client is not initialized",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "nonexistent"))
			mockKube := &MockKubeClient{
				Workloads:          tt.mockWorkloads,
				WorkloadsResponses: tt.mockWorkloadsResponses,
				Err:                tt.mockErr,
			}
			orc := newTestGKEOrchestrator(NewMockExecutor(nil))
			if tt.name == "KubeClient is nil" {
				orc.kubeClient = nil
			} else {
				orc.kubeClient = mockKube
			}

			got, err := orc.findTargetWorkload("default", "test-workload", tt.timeout)
			if tt.expectedError == "" {
				if err != nil {
					t.Fatalf("findTargetWorkload unexpected error: %v", err)
				}
				if got != tt.wantWorkload {
					t.Errorf("findTargetWorkload = %q, want %q", got, tt.wantWorkload)
				}
			} else {
				if err == nil || !strings.Contains(err.Error(), tt.expectedError) {
					t.Errorf("findTargetWorkload error = %v, want containing %q", err, tt.expectedError)
				}
			}
		})
	}

	t.Run("Lazy initialization when kubeClient is nil or has nil dynClient", func(t *testing.T) {
		mockDyn := &mockDynamicClient{
			getFunc: func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
				obj := &unstructured.Unstructured{}
				obj.SetUID(types.UID("jobset-uid-lazy"))
				return obj, nil
			},
			listFunc: func(ctx context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
				wl := unstructured.Unstructured{}
				wl.SetName("jobset-workload-lazy")
				return &unstructured.UnstructuredList{Items: []unstructured.Unstructured{wl}}, nil
			},
		}

		// Case 1: kubeClient is nil, dynClient is set on orchestrator
		orc1 := newTestGKEOrchestrator(NewMockExecutor(nil))
		orc1.kubeClient = nil
		orc1.dynClient = mockDyn
		got1, err1 := orc1.findTargetWorkload("default", "test-workload", 50*time.Millisecond)
		if err1 != nil || got1 != "jobset-workload-lazy" {
			t.Errorf("findTargetWorkload with nil kubeClient = (%q, %v), want (%q, nil)", got1, err1, "jobset-workload-lazy")
		}

		// Case 2: kubeClient is DefaultKubeClient with nil dynClient, dynClient is set on orchestrator
		orc2 := newTestGKEOrchestrator(NewMockExecutor(nil))
		orc2.kubeClient = &DefaultKubeClient{dynClient: nil}
		orc2.dynClient = mockDyn
		got2, err2 := orc2.findTargetWorkload("default", "test-workload", 50*time.Millisecond)
		if err2 != nil || got2 != "jobset-workload-lazy" {
			t.Errorf("findTargetWorkload with nil DefaultKubeClient.dynClient = (%q, %v), want (%q, nil)", got2, err2, "jobset-workload-lazy")
		}
	})
}

func TestGetJobSetStatus(t *testing.T) {
	tests := []struct {
		name          string
		stdout        string
		exitCode      int
		wantStatus    string
		expectedError string
	}{
		{
			name:       "Active Completed condition",
			stdout:     `{"status": {"conditions": [{"type": "Completed", "status": "True", "lastTransitionTime": "2026-04-12T12:00:00Z"}]}}`,
			wantStatus: "Completed",
		},
		{
			name:       "Active JobSetCompleted condition",
			stdout:     `{"status": {"conditions": [{"type": "JobSetCompleted", "status": "True", "lastTransitionTime": "2026-04-12T12:00:00Z"}]}}`,
			wantStatus: "Completed",
		},
		{
			name:       "Active JobSetFailed condition",
			stdout:     `{"status": {"conditions": [{"type": "JobSetFailed", "status": "True", "lastTransitionTime": "2026-04-12T12:00:00Z"}]}}`,
			wantStatus: "Failed",
		},
		{
			name:       "Inactive Suspended with newer timestamp does not override Completed",
			stdout:     `{"status": {"conditions": [{"type": "Completed", "status": "True", "lastTransitionTime": "2026-04-12T12:00:00Z"}, {"type": "Suspended", "status": "False", "lastTransitionTime": "2026-04-12T12:05:00Z"}]}}`,
			wantStatus: "Completed",
		},
		{
			name:       "Active Suspended condition",
			stdout:     `{"status": {"conditions": [{"type": "Suspended", "status": "True", "lastTransitionTime": "2026-04-12T12:05:00Z"}]}}`,
			wantStatus: "Suspended",
		},
		{
			name:       "No conditions, spec not suspended -> Running",
			stdout:     `{"spec": {"suspend": false}, "status": {}}`,
			wantStatus: "Running",
		},
		{
			name:       "No conditions, spec suspended -> Suspended",
			stdout:     `{"spec": {"suspend": true}, "status": {}}`,
			wantStatus: "Suspended",
		},
		{
			name:          "Kubectl execution failure",
			exitCode:      1,
			stdout:        "",
			expectedError: "failed to get final job status",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := "kubectl get jobset test-jobset -n default -o json"
			responses := map[string][]shell.CommandResult{
				cmd: {{ExitCode: tt.exitCode, Stdout: tt.stdout, Stderr: "error details"}},
			}
			orc := newTestGKEOrchestrator(NewMockExecutor(responses))

			gotStatus, err := orc.getJobSetStatus("test-jobset", "default")
			if tt.expectedError == "" {
				if err != nil {
					t.Fatalf("getJobSetStatus unexpected error: %v", err)
				}
				if gotStatus != tt.wantStatus {
					t.Errorf("getJobSetStatus = %q, want %q", gotStatus, tt.wantStatus)
				}
			} else {
				if err == nil || !strings.Contains(err.Error(), tt.expectedError) {
					t.Errorf("getJobSetStatus error = %v, want containing %q", err, tt.expectedError)
				}
			}
		})
	}
}

func TestDetermineIfCPUMachine_Hyperthreading(t *testing.T) {
	setupMockMachineConfig(t)

	tests := []struct {
		name           string
		job            orchestrator.JobDefinition
		threadsPerCore string
		mockResponses  map[string][]shell.CommandResult
		wantIsCPU      bool
		wantCapacity   int
		wantErr        bool
	}{
		{
			name: "x86 with hyperthreading disabled in map",
			job: orchestrator.JobDefinition{
				ComputeType:     "c2-standard-60",
				MachineType:     "c2-standard-60",
				ClusterLocation: "us-central1-a",
			},
			threadsPerCore: "1",
			mockResponses: map[string][]shell.CommandResult{
				"gcloud compute machine-types describe c2-standard-60 --zone=us-central1-a --format=json": {
					{ExitCode: 0, Stdout: `{"guestCpus": 60, "memoryMb": 240000}`},
				},
			},
			wantIsCPU:    true,
			wantCapacity: 30, // Halved!
			wantErr:      false,
		},
		{
			name: "Fallback to Compute API when not in map",
			job: orchestrator.JobDefinition{
				ComputeType:     "c2-standard-60",
				MachineType:     "c2-standard-60",
				ClusterLocation: "us-central1-a",
			},
			threadsPerCore: "",
			mockResponses: map[string][]shell.CommandResult{
				"gcloud compute machine-types describe c2-standard-60 --zone=us-central1-a --format=json": {
					{ExitCode: 0, Stdout: `{"guestCpus": 60, "memoryMb": 240000}`},
				},
			},
			wantIsCPU:    true,
			wantCapacity: 60, // Not halved!
			wantErr:      false,
		},
		{
			name: "Shared-core machine (e2-medium) treated as 1 vCPU",
			job: orchestrator.JobDefinition{
				ComputeType:     "e2-medium",
				MachineType:     "e2-medium",
				ClusterLocation: "us-central1-a",
			},
			threadsPerCore: "",
			mockResponses: map[string][]shell.CommandResult{
				"gcloud compute machine-types describe e2-medium --zone=us-central1-a --format=json": {
					{ExitCode: 0, Stdout: `{"guestCpus": 2, "memoryMb": 4096}`},
				},
			},
			wantIsCPU:    true,
			wantCapacity: 1, // Treated as 1 vCPU!
			wantErr:      false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockExecutor := NewMockExecutor(tt.mockResponses)
			orc := newTestGKEOrchestrator(mockExecutor)

			orc.machineTypeToThreadsPerCore = make(map[string]string)
			if tt.threadsPerCore != "" {
				orc.machineTypeToThreadsPerCore[tt.job.ComputeType] = tt.threadsPerCore
			}
			orc.machineCapCache = make(map[string]MachineTypeCap)

			profile, err := orc.determineIfCPUMachine(tt.job.ComputeType, tt.job.MachineType, tt.job.ClusterLocation)

			if tt.wantErr {
				if err == nil {
					t.Errorf("Expected error, but got nil")
				}
			} else {
				if err != nil {
					t.Errorf("Unexpected error: %v", err)
				}
				if profile.IsCPUMachine != tt.wantIsCPU {
					t.Errorf("Expected isCPU %t, got %t", tt.wantIsCPU, profile.IsCPUMachine)
				}
				if profile.CapacityCount != tt.wantCapacity {
					t.Errorf("Expected capacity %d, got %d", tt.wantCapacity, profile.CapacityCount)
				}
			}
		})
	}
}

func TestGenerateGKEManifest_Verbose_GPU(t *testing.T) {
	setupMockMachineConfig(t)

	mockResponses := map[string][]shell.CommandResult{
		"gcloud compute machine-types describe nvidia-l4 --zone=us-central1-a --format=json": {
			{ExitCode: 0, Stdout: `{"accelerators": [{"guestAcceleratorCount": 1}]}`},
		},
	}
	orc := newTestGKEOrchestrator(NewMockExecutor(mockResponses))
	orc.clusterDesc.NodePools = []gkeJobNodePool{
		{Config: gkeNodePoolConfig{MachineType: "nvidia-l4"}},
	}
	opts := ManifestOptions{
		WorkloadName:    "test-workload",
		FullImageName:   "test-image:latest",
		CommandToRun:    "python app.py",
		ComputeType:     "nvidia-l4",
		MachineType:     "nvidia-l4",
		ClusterLocation: "us-central1-a",
		Verbose:         true,
	}

	manifest, err := orc.GenerateGKEManifest(opts, JobProfile{})
	if err != nil {
		t.Fatalf("GenerateGKEManifest failed: %v", err)
	}

	if !strings.Contains(manifest, "name: NCCL_DEBUG") || !strings.Contains(manifest, "value: \"INFO\"") {
		t.Errorf("manifest missing expected GPU verbose env var.\nManifest: %s", manifest)
	}
}

func TestGenerateGKEManifest_Verbose_TPU(t *testing.T) {
	setupMockMachineConfig(t)

	mockResponses := map[string][]shell.CommandResult{
		"gcloud compute machine-types describe tpu-v6e-slice --zone=us-central1-a --format=json": {
			{ExitCode: 0, Stdout: `{"accelerators": [{"guestAcceleratorCount": 4}]}`},
		},
	}
	orc := newTestGKEOrchestrator(NewMockExecutor(mockResponses))
	orc.clusterDesc.NodePools = []gkeJobNodePool{
		{Config: gkeNodePoolConfig{MachineType: "tpu-v6e-slice"}},
	}
	opts := ManifestOptions{
		WorkloadName:    "test-workload",
		FullImageName:   "test-image:latest",
		CommandToRun:    "python app.py",
		ComputeType:     "tpu-v6e-slice",
		MachineType:     "tpu-v6e-slice",
		ClusterLocation: "us-central1-a",
		Verbose:         true,
	}

	manifest, err := orc.GenerateGKEManifest(opts, JobProfile{})
	if err != nil {
		t.Fatalf("GenerateGKEManifest failed: %v", err)
	}

	if !strings.Contains(manifest, "name: TPU_STDERR_LOG_LEVEL") || !strings.Contains(manifest, "value: \"0\"") {
		t.Errorf("manifest missing expected TPU verbose env var.\nManifest: %s", manifest)
	}
}

func TestParseJobStatus_CompletionTime(t *testing.T) {
	tests := []struct {
		name               string
		obj                map[string]interface{}
		wantStatus         string
		wantCompletionTime string
	}{
		{
			name: "Top-level completionTime",
			obj: map[string]interface{}{
				"status": map[string]interface{}{
					"completionTime": "2026-04-03T12:00:00Z",
				},
			},
			wantStatus:         "Unknown",
			wantCompletionTime: "2026-04-03T12:00:00Z",
		},
		{
			name: "TransitionTime in Succeeded condition",
			obj: map[string]interface{}{
				"status": map[string]interface{}{
					"conditions": []interface{}{
						map[string]interface{}{
							"type":               "Succeeded",
							"status":             "True",
							"lastTransitionTime": "2026-04-03T12:15:00Z",
						},
					},
				},
			},
			wantStatus:         "Succeeded",
			wantCompletionTime: "2026-04-03T12:15:00Z",
		},
		{
			name: "TransitionTime in Failed condition",
			obj: map[string]interface{}{
				"status": map[string]interface{}{
					"conditions": []interface{}{
						map[string]interface{}{
							"type":               "Failed",
							"status":             "True",
							"lastTransitionTime": "2026-04-03T12:30:00Z",
						},
					},
				},
			},
			wantStatus:         "Failed",
			wantCompletionTime: "2026-04-03T12:30:00Z",
		},
		{
			name: "Top-level completionTime wins over condition",
			obj: map[string]interface{}{
				"status": map[string]interface{}{
					"completionTime": "2026-04-03T12:00:00Z",
					"conditions": []interface{}{
						map[string]interface{}{
							"type":               "Succeeded",
							"status":             "True",
							"lastTransitionTime": "2026-04-03T12:15:00Z",
						},
					},
				},
			},
			wantStatus:         "Succeeded",
			wantCompletionTime: "2026-04-03T12:00:00Z",
		},
		{
			name: "Running (no completion time)",
			obj: map[string]interface{}{
				"spec": map[string]interface{}{
					"suspend": false,
				},
				"status": map[string]interface{}{
					"conditions": []interface{}{
						map[string]interface{}{
							"type":   "Active",
							"status": "True",
						},
					},
				},
			},
			wantStatus:         "Running",
			wantCompletionTime: "",
		},
		{
			name: "JobSetCompleted condition",
			obj: map[string]interface{}{
				"status": map[string]interface{}{
					"conditions": []interface{}{
						map[string]interface{}{
							"type":               "JobSetCompleted",
							"status":             "True",
							"lastTransitionTime": "2026-04-03T12:15:00Z",
						},
					},
				},
			},
			wantStatus:         "Succeeded",
			wantCompletionTime: "2026-04-03T12:15:00Z",
		},
		{
			name: "JobSetFailed condition",
			obj: map[string]interface{}{
				"status": map[string]interface{}{
					"conditions": []interface{}{
						map[string]interface{}{
							"type":               "JobSetFailed",
							"status":             "True",
							"lastTransitionTime": "2026-04-03T12:30:00Z",
						},
					},
				},
			},
			wantStatus:         "Failed",
			wantCompletionTime: "2026-04-03T12:30:00Z",
		},
		{
			name: "JobSetSuspended condition",
			obj: map[string]interface{}{
				"status": map[string]interface{}{
					"conditions": []interface{}{
						map[string]interface{}{
							"type":   "JobSetSuspended",
							"status": "True",
						},
					},
				},
			},
			wantStatus:         "Suspended",
			wantCompletionTime: "",
		},
		{
			name: "Malformed non-map condition element",
			obj: map[string]interface{}{
				"status": map[string]interface{}{
					"conditions": []interface{}{
						"invalid-string-element",
						map[string]interface{}{
							"type":               "Completed",
							"status":             "True",
							"lastTransitionTime": "2026-04-03T12:00:00Z",
						},
					},
				},
			},
			wantStatus:         "Succeeded",
			wantCompletionTime: "2026-04-03T12:00:00Z",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotStatus, gotCompletionTime := parseJobStatus(tt.obj)
			if gotStatus != tt.wantStatus {
				t.Errorf("parseJobStatus() gotStatus = %v, want %v", gotStatus, tt.wantStatus)
			}
			if gotCompletionTime != tt.wantCompletionTime {
				t.Errorf("parseJobStatus() gotCompletionTime = %v, want %v", gotCompletionTime, tt.wantCompletionTime)
			}
		})
	}
}

func TestGenerateGKEManifest_DynamicVmsPerSlice(t *testing.T) {
	setupMockMachineConfig(t)

	mockExec := NewMockExecutor(map[string][]shell.CommandResult{
		"gcloud compute machine-types describe ct6e-standard-8t --zone=us-central1-a --format=json": {
			{ExitCode: 0, Stdout: `{"accelerators": [{"guestAcceleratorCount": 8, "guestAcceleratorType": "tpu-v6e-slice"}]}`},
			{ExitCode: 0, Stdout: `{"accelerators": [{"guestAcceleratorCount": 8, "guestAcceleratorType": "tpu-v6e-slice"}]}`},
		},
	})
	orc := newTestGKEOrchestrator(mockExec)
	orc.projectID = "mock-project"

	job := orchestrator.JobDefinition{
		WorkloadName:    "dynamic-vms-test",
		CommandToRun:    "echo hello",
		ClusterLocation: "us-central1-a",
		ComputeType:     "v6e-8",
		Topology:        "16x16",
		NodesPerSlice:   0,
	}

	profile, isDynamicSlicing, isStaticSlicing, err := orc.resolveHardwareRequirements(&job)
	if err != nil {
		t.Fatalf("resolveHardwareRequirements failed: %v", err)
	}

	opts, err := orc.PrepareManifestOptions(job, "test-image:latest", profile, isDynamicSlicing, isStaticSlicing)
	if err != nil {
		t.Fatalf("prepareManifestOptions failed: %v", err)
	}

	manifest, err := orc.GenerateGKEManifest(opts, profile)

	if err != nil {
		t.Fatalf("GenerateGKEManifest failed: %v", err)
	}

	expectedParallelism := "parallelism: 32"
	expectedCompletions := "completions: 32"

	if !strings.Contains(manifest, expectedParallelism) {
		t.Errorf("manifest missing expected parallelism %q\nManifest: %s", expectedParallelism, manifest)
	}
	if !strings.Contains(manifest, expectedCompletions) {
		t.Errorf("manifest missing expected completions %q\nManifest: %s", expectedCompletions, manifest)
	}
}

func TestGenerateGKEManifest_RespectUserNumNodes(t *testing.T) {
	setupMockMachineConfig(t)

	mockExec := NewMockExecutor(map[string][]shell.CommandResult{
		"gcloud compute machine-types describe g2-standard-12 --zone=us-central1-a --format=json": {
			{ExitCode: 0, Stdout: `{"accelerators": [{"guestAcceleratorCount": 1, "guestAcceleratorType": "nvidia-l4"}]}`},
			{ExitCode: 0, Stdout: `{"accelerators": [{"guestAcceleratorCount": 1, "guestAcceleratorType": "nvidia-l4"}]}`},
		},
	})
	orc := newTestGKEOrchestrator(mockExec)
	orc.projectID = "mock-project"

	job := orchestrator.JobDefinition{
		WorkloadName:    "user-nodes-test",
		CommandToRun:    "echo hello",
		ClusterLocation: "us-central1-a",
		ComputeType:     "l4-1", // Non-TPU job (resolves to g2-standard-12)
		NodesPerSlice:   32,     // Explicitly set to 32 (representing --num-nodes)
	}

	profile, isDynamicSlicing, isStaticSlicing, err := orc.resolveHardwareRequirements(&job)
	if err != nil {
		t.Fatalf("resolveHardwareRequirements failed: %v", err)
	}

	opts, err := orc.PrepareManifestOptions(job, "test-image:latest", profile, isDynamicSlicing, isStaticSlicing)
	if err != nil {
		t.Fatalf("PrepareManifestOptions failed: %v", err)
	}

	manifest, err := orc.GenerateGKEManifest(opts, profile)
	if err != nil {
		t.Fatalf("GenerateGKEManifest failed: %v", err)
	}

	expectedParallelism := "parallelism: 32"
	expectedCompletions := "completions: 32"

	if !strings.Contains(manifest, expectedParallelism) {
		t.Errorf("manifest missing expected parallelism %q\nManifest: %s", expectedParallelism, manifest)
	}
	if !strings.Contains(manifest, expectedCompletions) {
		t.Errorf("manifest missing expected completions %q\nManifest: %s", expectedCompletions, manifest)
	}
}

func TestGenerateGKEManifest_ParallelContainers(t *testing.T) {
	setupMockMachineConfig(t)

	mockExec := NewMockExecutor(map[string][]shell.CommandResult{
		"gcloud compute machine-types describe tpu7x-standard-4t --zone=us-central1-a --format=json": {
			{ExitCode: 0, Stdout: `{"accelerators": [{"guestAcceleratorCount": 4, "guestAcceleratorType": "tpu-v7x-slice"}]}`},
		},
	})
	orc := newTestGKEOrchestrator(mockExec)
	orc.projectID = "mock-project"

	job := orchestrator.JobDefinition{
		WorkloadName:          "parallel-container-test",
		CommandToRun:          "echo hello",
		ClusterLocation:       "us-central1-a",
		ComputeType:           "tpu7x", // Resolves to tpu7x-standard-4t
		Topology:              "2x2x1", // 4 chips
		UseParallelContainers: true,    // Enable parallel containers
	}

	profile, isDynamicSlicing, isStaticSlicing, err := orc.resolveHardwareRequirements(&job)
	if err != nil {
		t.Fatalf("resolveHardwareRequirements failed: %v", err)
	}

	opts, err := orc.PrepareManifestOptions(job, "test-image:latest", profile, isDynamicSlicing, isStaticSlicing)
	if err != nil {
		t.Fatalf("PrepareManifestOptions failed: %v", err)
	}

	manifest, err := orc.GenerateGKEManifest(opts, profile)
	if err != nil {
		t.Fatalf("GenerateGKEManifest failed: %v", err)
	}

	// Verify that we have two containers!
	if !strings.Contains(manifest, "name: workload-container-1") {
		t.Errorf("manifest missing expected container name %q\nManifest: %s", "workload-container-1", manifest)
	}
	if !strings.Contains(manifest, "name: workload-container-2") {
		t.Errorf("manifest missing expected container name %q\nManifest: %s", "workload-container-2", manifest)
	}
	// Verify that resources are split!
	// Total chips = 4. Parallel containers = 2. So each should get 2 chips!
	expectedResources := "google.com/tpu: \"2\""
	if strings.Count(manifest, expectedResources) != 2 {
		t.Errorf("expected %d occurrences of %q, got %d\nManifest: %s", 2, expectedResources, strings.Count(manifest, expectedResources), manifest)
	}
}

func TestGPUTopologyAwareScheduling(t *testing.T) {
	setupMockMachineConfig(t)

	job := orchestrator.JobDefinition{
		WorkloadName:    "gpu-test-job",
		ComputeType:     "nvidia-tesla-a100",
		GKEScheduler:    "gke.io/topology-aware-auto",
		NumSlices:       1,
		NodesPerSlice:   1,
		ClusterLocation: "us-central1-a",
	}

	mockResponses := map[string][]shell.CommandResult{
		"gcloud compute machine-types describe nvidia-tesla-a100 --zone=us-central1-a --format=json": {
			{ExitCode: 0, Stdout: `{"accelerators": [{"guestAcceleratorCount": 1}]}`},
		},
	}
	orc := newTestGKEOrchestrator(NewMockExecutor(mockResponses))
	orc.projectID = "mock-project"
	orc.clusterDesc.NodePools = []gkeJobNodePool{
		{Name: "default-pool", Config: gkeNodePoolConfig{MachineType: "nvidia-tesla-a100"}},
	}

	profile, isDynamicSlicing, isStaticSlicing, err := orc.resolveHardwareRequirements(&job)
	if err != nil {
		t.Fatalf("resolveHardwareRequirements failed: %v", err)
	}
	opts, err := orc.PrepareManifestOptions(job, "test-image:latest", profile, isDynamicSlicing, isStaticSlicing)
	if err != nil {
		t.Fatalf("PrepareManifestOptions failed: %v", err)
	}

	if opts.SchedulingGates == "" {
		t.Errorf("Expected SchedulingGates to be populated, got empty string")
	}

	if opts.SchedulerName != "" {
		t.Errorf("Expected SchedulerName to be empty, got %v", opts.SchedulerName)
	}

	manifest, err := orc.GenerateGKEManifest(opts, profile)
	if err != nil {
		t.Fatalf("GenerateGKEManifest failed: %v", err)
	}

	if !strings.Contains(manifest, "schedulingGates:") {
		t.Errorf("Rendered manifest does not contain schedulingGates")
	}
	if !strings.Contains(manifest, "gke.io/topology-aware-auto-gpu-test-job") {
		t.Errorf("Rendered manifest does not contain correct gate name")
	}
	if strings.Contains(manifest, "schedulerName: gke.io/topology-aware-auto") {
		t.Errorf("Rendered manifest unexpectedly contains schedulerName")
	}
}

func TestGenerateGKEManifest_DynamicSlicingActive_TPU7x(t *testing.T) {
	setupMockMachineConfig(t)

	job := orchestrator.JobDefinition{
		WorkloadName:    "test-tas-tpu7x-job",
		CommandToRun:    "echo hello",
		ComputeType:     "tpu7x-standard-4t",
		Topology:        "4x4x4",
		ClusterLocation: "us-central1-a",
	}

	mockResponses := map[string][]shell.CommandResult{
		"gcloud compute machine-types describe tpu7x-standard-4t --zone=us-central1-a --format=json": {{ExitCode: 0, Stdout: `{"guestCpus": 8, "memoryMb": 32768, "accelerators": [{"guestAcceleratorCount": 4, "guestAcceleratorType": "tpu7x-standard-4t"}]}`}},
	}

	mockExec := NewMockExecutor(mockResponses)
	orc := newTestGKEOrchestrator(mockExec)
	orc.projectID = "mock-project"
	orc.kubeClient = &MockKubeClient{
		Namespace: "default",
		Objects: map[string][]unstructured.Unstructured{
			"topologies":      {testTopologyObject("tpu-topology", "cloud.google.com/gke-tpu-partition-4x4x4-id")},
			"admissionchecks": {testAdmissionCheckObject("slice-check", "accelerator.gke.io/slice")},
			"nodes":           {testTPUNodeObject("tpu-node-0", "tpu7x", "8x8x8")},
		},
	}
	orc.clusterDesc.NodePools = []gkeJobNodePool{
		{
			Name: "tpu-pool",
			Config: gkeNodePoolConfig{
				MachineType: "tpu7x-standard-4t",
			},
			PlacementPolicy: &gkePlacementPolicy{
				AcceleratorTopologyMode: "PROVISION_ONLY",
			},
		},
	}

	profile, isDynamicSlicing, isStaticSlicing, err := orc.resolveHardwareRequirements(&job)
	if err != nil {
		t.Fatalf("resolveHardwareRequirements failed: %v", err)
	}

	// Crucial check: The CLI resolved it as dynamic slicing because it's a 4x4x4 subset of 8x8x8
	if !isDynamicSlicing {
		t.Fatalf("Expected resolveHardwareRequirements to flag isDynamicSlicing as true")
	}

	opts, err := orc.PrepareManifestOptions(job, "test-image:latest", profile, isDynamicSlicing, isStaticSlicing)
	if err != nil {
		t.Fatalf("PrepareManifestOptions failed: %v", err)
	}

	manifest, err := orc.GenerateGKEManifest(opts, profile)
	if err != nil {
		t.Fatalf("GenerateGKEManifest failed: %v", err)
	}

	// Because dynamic slicing is true:
	// 1. NodeSelector MUST NOT include the topology strictly (Fix A)
	if strings.Contains(manifest, "cloud.google.com/gke-tpu-topology: 4x4x4") {
		t.Errorf("Expected manifest to NOT contain strict nodeSelector topology, but it was found\nManifest: %s", manifest)
	}

	// 2. Kueue TAS annotations MUST be injected (Fix B)
	if !strings.Contains(manifest, "kueue.x-k8s.io/podset-required-topology: cloud.google.com/gke-tpu-partition-4x4x4-id") {
		t.Errorf("Expected manifest to contain kueue TAS annotation, but it was missing or incorrect\nManifest: %s", manifest)
	}
	if !strings.Contains(manifest, "cloud.google.com/gke-tpu-slice-topology: 4x4x4") {
		t.Errorf("Expected manifest to contain gke-tpu-slice-topology annotation, but it was missing\nManifest: %s", manifest)
	}

	// 3. Exclusive-topology annotation MUST NOT be set for dynamic slicing
	if strings.Contains(manifest, "alpha.jobset.sigs.k8s.io/exclusive-topology") {
		t.Errorf("Expected manifest to NOT contain exclusive-topology annotation for dynamic slicing, but it was found\nManifest: %s", manifest)
	}
}

func TestGenerateGKEManifest_DynamicSlicingTwisted_tpu7x(t *testing.T) {
	setupMockMachineConfig(t)

	job := orchestrator.JobDefinition{
		WorkloadName:    "test-twisted-job",
		CommandToRun:    "echo hello",
		ComputeType:     "tpu7x",
		Topology:        "4x4x8_twisted",
		NumSlices:       1,
		ClusterLocation: "us-central1-a",
	}

	mockResponses := map[string][]shell.CommandResult{
		"gcloud compute machine-types describe tpu7x-standard-4t --zone=us-central1-a --format=json": {{ExitCode: 0, Stdout: `{"guestCpus": 8, "memoryMb": 32768, "accelerators": [{"guestAcceleratorCount": 4, "guestAcceleratorType": "tpu7x"}]}`}},
	}

	mockExec := NewMockExecutor(mockResponses)
	orc := newTestGKEOrchestrator(mockExec)
	orc.projectID = "mock-project"
	orc.kubeClient = &MockKubeClient{
		Namespace: "default",
		Objects: map[string][]unstructured.Unstructured{
			"topologies":      {testTopologyObject("tpu-topology", "cloud.google.com/gke-tpu-partition-4x4x4-id")},
			"admissionchecks": {testAdmissionCheckObject("slice-check", "accelerator.gke.io/slice")},
		},
	}
	orc.clusterDesc.NodePools = []gkeJobNodePool{
		{
			Name:   "tpu-pool",
			Config: gkeNodePoolConfig{MachineType: "tpu7x-standard-4t"},
			PlacementPolicy: &gkePlacementPolicy{
				AcceleratorTopologyMode: "PROVISION_ONLY",
			},
		},
	}

	profile, isDynamicSlicing, isStaticSlicing, err := orc.resolveHardwareRequirements(&job)
	if err != nil {
		t.Fatalf("resolveHardwareRequirements failed: %v", err)
	}
	if !isDynamicSlicing {
		t.Fatalf("Expected isDynamicSlicing to be true")
	}
	if job.NodesPerSlice != 32 {
		t.Fatalf("NodesPerSlice = %d, want 32", job.NodesPerSlice)
	}

	opts, err := orc.PrepareManifestOptions(job, "test-image:latest", profile, isDynamicSlicing, isStaticSlicing)
	if err != nil {
		t.Fatalf("PrepareManifestOptions failed: %v", err)
	}
	if opts.PathwaysInstanceType != "tpu7x:4x4x8_twisted" {
		t.Errorf("PathwaysInstanceType = %q, want %q", opts.PathwaysInstanceType, "tpu7x:4x4x8_twisted")
	}

	manifest, err := orc.GenerateGKEManifest(opts, profile)
	if err != nil {
		t.Fatalf("GenerateGKEManifest failed: %v", err)
	}
	for _, want := range []string{
		"parallelism: 32",
		"completions: 32",
		"cloud.google.com/gke-tpu-slice-topology: 4x4x8_twisted",
	} {
		if !strings.Contains(manifest, want) {
			t.Errorf("manifest missing %q\nManifest:\n%s", want, manifest)
		}
	}
	if strings.Contains(manifest, "cloud.google.com/gke-tpu-topology: 4x4x8_twisted") {
		t.Errorf("Expected manifest to NOT contain strict nodeSelector topology, but it was found\nManifest:\n%s", manifest)
	}
	for _, forbidden := range []string{
		"gke-tpu-partition-4x4x8_twisted-id",
		"kueue.x-k8s.io/podset-required-topology",
		"kueue.x-k8s.io/podset-slice-required-topology",
		"kueue.x-k8s.io/podset-slice-size",
	} {
		if strings.Contains(manifest, forbidden) {
			t.Errorf("manifest unexpectedly contains %q\nManifest:\n%s", forbidden, manifest)
		}
	}
}

func TestGenerateGKEManifest_DynamicSlicingTwisted_MultiSlice(t *testing.T) {
	setupMockMachineConfig(t)

	job := orchestrator.JobDefinition{
		WorkloadName:    "test-twisted-multislice",
		CommandToRun:    "echo hello",
		ComputeType:     "tpu7x",
		Topology:        " 4X4X8_TWISTED ",
		NumSlices:       2,
		ClusterLocation: "us-central1-a",
	}

	mockResponses := map[string][]shell.CommandResult{
		"gcloud compute machine-types describe tpu7x-standard-4t --zone=us-central1-a --format=json": {{ExitCode: 0, Stdout: `{"guestCpus": 8, "memoryMb": 32768, "accelerators": [{"guestAcceleratorCount": 4, "guestAcceleratorType": "tpu7x"}]}`}},
	}

	orc := newTestGKEOrchestrator(NewMockExecutor(mockResponses))
	orc.projectID = "mock-project"
	orc.kubeClient = &MockKubeClient{
		Namespace: "default",
		Objects: map[string][]unstructured.Unstructured{
			"topologies":      {testTopologyObject("tpu-topology", "cloud.google.com/gke-tpu-partition-4x4x4-id")},
			"admissionchecks": {testAdmissionCheckObject("slice-check", "accelerator.gke.io/slice")},
		},
	}
	orc.clusterDesc.NodePools = []gkeJobNodePool{
		{
			Name:   "tpu-pool",
			Config: gkeNodePoolConfig{MachineType: "tpu7x-standard-4t"},
			PlacementPolicy: &gkePlacementPolicy{
				AcceleratorTopologyMode: "PROVISION_ONLY",
			},
		},
	}

	profile, isDynamicSlicing, isStaticSlicing, err := orc.resolveHardwareRequirements(&job)
	if err != nil {
		t.Fatalf("resolveHardwareRequirements failed: %v", err)
	}
	if !isDynamicSlicing {
		t.Fatalf("Expected isDynamicSlicing to be true")
	}
	if job.Topology != "4x4x8_twisted" {
		t.Fatalf("job.Topology = %q, want normalized %q", job.Topology, "4x4x8_twisted")
	}
	if job.NodesPerSlice != 32 {
		t.Fatalf("NodesPerSlice = %d, want 32", job.NodesPerSlice)
	}

	opts, err := orc.PrepareManifestOptions(job, "test-image:latest", profile, isDynamicSlicing, isStaticSlicing)
	if err != nil {
		t.Fatalf("PrepareManifestOptions failed: %v", err)
	}
	if opts.PathwaysInstanceType != "tpu7x:4x4x8_twisted" {
		t.Errorf("PathwaysInstanceType = %q, want %q", opts.PathwaysInstanceType, "tpu7x:4x4x8_twisted")
	}

	manifest, err := orc.GenerateGKEManifest(opts, profile)
	if err != nil {
		t.Fatalf("GenerateGKEManifest failed: %v", err)
	}
	for _, want := range []string{
		"replicas: 2",
		"parallelism: 32",
		"completions: 32",
		"cloud.google.com/gke-tpu-slice-topology: 4x4x8_twisted",
	} {
		if !strings.Contains(manifest, want) {
			t.Errorf("manifest missing %q\nManifest:\n%s", want, manifest)
		}
	}
	for _, forbidden := range []string{
		"4X4X8_TWISTED",
		"cloud.google.com/gke-tpu-topology",
		"gke-tpu-partition-4x4x8_twisted-id",
		"kueue.x-k8s.io/podset-required-topology",
		"kueue.x-k8s.io/podset-slice-required-topology",
		"kueue.x-k8s.io/podset-slice-size",
		"alpha.jobset.sigs.k8s.io/exclusive-topology",
	} {
		if strings.Contains(manifest, forbidden) {
			t.Errorf("manifest unexpectedly contains %q\nManifest:\n%s", forbidden, manifest)
		}
	}
}

func TestGeneratePathwaysManifest_DynamicSlicingTwisted_tpu7x(t *testing.T) {
	setupMockMachineConfig(t)

	job := orchestrator.JobDefinition{
		WorkloadName:    "pathways-twisted-test",
		CommandToRun:    "echo hello",
		ComputeType:     "tpu7x-standard-4t",
		Topology:        "4x4x8_twisted",
		NumSlices:       1,
		ClusterLocation: "us-central1-a",
		IsPathwaysJob:   true,
		Pathways: orchestrator.PathwaysJobDefinition{
			ProxyServerImage: "proxy:latest",
			ServerImage:      "server:latest",
			WorkerImage:      "worker:latest",
			GCSLocation:      "gs://my-bucket",
			HeadNodePool:     "pathways-np",
		},
	}

	mockResponses := map[string][]shell.CommandResult{
		"gcloud compute machine-types describe tpu7x-standard-4t --zone=us-central1-a --format=json": {{ExitCode: 0, Stdout: `{"guestCpus": 8, "memoryMb": 32768, "accelerators": [{"guestAcceleratorCount": 4, "guestAcceleratorType": "tpu7x-standard-4t"}]}`}},
	}

	orc := newTestGKEOrchestrator(NewMockExecutor(mockResponses))
	orc.projectID = "mock-project"
	orc.kubeClient = &MockKubeClient{
		Namespace: "default",
		Objects: map[string][]unstructured.Unstructured{
			"topologies":      {testTopologyObject("tpu-topology", "cloud.google.com/gke-tpu-partition-4x4x4-id")},
			"admissionchecks": {testAdmissionCheckObject("slice-ac", "accelerator.gke.io/slice")},
		},
	}
	orc.clusterDesc.NodePools = []gkeJobNodePool{
		{
			Name:   "tpu-pool",
			Config: gkeNodePoolConfig{MachineType: "tpu7x-standard-4t"},
			PlacementPolicy: &gkePlacementPolicy{
				AcceleratorTopologyMode: "PROVISION_ONLY",
			},
		},
	}

	profile, isDynamicSlicing, isStaticSlicing, err := orc.resolveHardwareRequirements(&job)
	if err != nil {
		t.Fatalf("resolveHardwareRequirements failed: %v", err)
	}
	if !isDynamicSlicing {
		t.Fatalf("Expected isDynamicSlicing to be true")
	}

	manifest, err := orc.GeneratePathwaysManifest(job, "test-image:latest", profile, isDynamicSlicing, isStaticSlicing)
	if err != nil {
		t.Fatalf("GeneratePathwaysManifest failed: %v", err)
	}
	for _, want := range []string{
		"--instance_type=tpu7x:4x4x8_twisted",
		"cloud.google.com/gke-tpu-slice-topology: 4x4x8_twisted",
		"parallelism: 32",
		"completions: 32",
	} {
		if !strings.Contains(manifest, want) {
			t.Errorf("pathways manifest missing %q\nManifest:\n%s", want, manifest)
		}
	}
	for _, forbidden := range []string{
		"cloud.google.com/gke-tpu-topology: 4x4x8_twisted",
		"gke-tpu-partition-4x4x8_twisted-id",
		"kueue.x-k8s.io/podset-required-topology",
		"kueue.x-k8s.io/podset-slice-required-topology",
		"kueue.x-k8s.io/podset-slice-size",
	} {
		if strings.Contains(manifest, forbidden) {
			t.Errorf("pathways manifest unexpectedly contains %q\nManifest:\n%s", forbidden, manifest)
		}
	}
}

func TestResolveHardwareRequirements_TwistedRejectedWithoutDynamicSlicing(t *testing.T) {
	setupMockMachineConfig(t)

	job := orchestrator.JobDefinition{
		WorkloadName:    "test-static-twisted-job",
		CommandToRun:    "echo hello",
		ComputeType:     "tpu7x",
		Topology:        "4x4x8_twisted",
		NumSlices:       1,
		ClusterLocation: "us-central1-a",
	}

	mockResponses := map[string][]shell.CommandResult{
		"gcloud compute machine-types describe tpu7x-standard-4t --zone=us-central1-a --format=json": {{ExitCode: 0, Stdout: `{"guestCpus": 8, "memoryMb": 32768, "accelerators": [{"guestAcceleratorCount": 4, "guestAcceleratorType": "tpu7x"}]}`}},
	}

	mockExec := NewMockExecutor(mockResponses)
	orc := newTestGKEOrchestrator(mockExec)
	orc.projectID = "mock-project"
	orc.kubeClient = &MockKubeClient{Namespace: "default"}
	orc.clusterDesc.NodePools = []gkeJobNodePool{
		{
			Name:   "tpu-pool",
			Config: gkeNodePoolConfig{MachineType: "tpu7x-standard-4t"},
			PlacementPolicy: &gkePlacementPolicy{
				AcceleratorTopologyMode: "AUTO_CONNECT",
				TpuTopology:             "4x4x8",
			},
		},
	}

	_, _, _, err := orc.resolveHardwareRequirements(&job)
	if err == nil || !strings.Contains(err.Error(), "requires TPU 7x dynamic slicing") {
		t.Fatalf("expected dynamic slicing requirement error for _twisted on static cluster, got: %v", err)
	}
}

func TestResolveHardwareRequirements_TwistedRejectedWithoutSliceAdmissionCheck(t *testing.T) {
	setupMockMachineConfig(t)

	job := orchestrator.JobDefinition{
		WorkloadName:    "test-twisted-missing-ac",
		CommandToRun:    "echo hello",
		ComputeType:     "tpu7x",
		Topology:        "4x4x8_twisted",
		NumSlices:       1,
		ClusterLocation: "us-central1-a",
	}

	mockResponses := map[string][]shell.CommandResult{
		"gcloud compute machine-types describe tpu7x-standard-4t --zone=us-central1-a --format=json": {{ExitCode: 0, Stdout: `{"guestCpus": 8, "memoryMb": 32768, "accelerators": [{"guestAcceleratorCount": 4, "guestAcceleratorType": "tpu7x"}]}`}},
	}

	orc := newTestGKEOrchestrator(NewMockExecutor(mockResponses))
	orc.projectID = "mock-project"
	// PROVISION_ONLY node pool is present, but Kueue has no accelerator.gke.io/slice AdmissionCheck.
	orc.kubeClient = &MockKubeClient{
		Namespace: "default",
		Objects: map[string][]unstructured.Unstructured{
			"topologies": {testTopologyObject("tpu-topology", "cloud.google.com/gke-tpu-partition-4x4x4-id")},
		},
	}
	orc.clusterDesc.NodePools = []gkeJobNodePool{
		{
			Name:   "tpu-pool",
			Config: gkeNodePoolConfig{MachineType: "tpu7x-standard-4t"},
			PlacementPolicy: &gkePlacementPolicy{
				AcceleratorTopologyMode: "PROVISION_ONLY",
			},
		},
	}

	_, _, _, err := orc.resolveHardwareRequirements(&job)
	if err == nil || !strings.Contains(err.Error(), "requires TPU 7x dynamic slicing") {
		t.Fatalf("expected dynamic slicing requirement error when slice AdmissionCheck is missing, got: %v", err)
	}
}

func TestResolveHardwareRequirements_TwistedRejectedOnTPU7x1t(t *testing.T) {
	setupMockMachineConfig(t)

	job := orchestrator.JobDefinition{
		WorkloadName:    "test-twisted-1t",
		CommandToRun:    "echo hello",
		ComputeType:     "tpu7x-standard-1t",
		Topology:        "4x4x8_twisted",
		NumSlices:       1,
		ClusterLocation: "us-central1-a",
		KueueQueueName:  "dyn-lq",
	}

	mockResponses := map[string][]shell.CommandResult{
		"gcloud compute machine-types describe tpu7x-standard-1t --zone=us-central1-a --format=json": {{ExitCode: 0, Stdout: `{"guestCpus": 4, "memoryMb": 16384, "accelerators": [{"guestAcceleratorCount": 1, "guestAcceleratorType": "tpu7x"}]}`}},
	}

	orc := newTestGKEOrchestrator(NewMockExecutor(mockResponses))
	orc.projectID = "mock-project"
	orc.clusterDesc.NodePools = []gkeJobNodePool{
		{
			Name:   "tpu-1t-pool",
			Config: gkeNodePoolConfig{MachineType: "tpu7x-standard-1t"},
		},
	}
	orc.kubeClient = &MockKubeClient{
		Namespace: "default",
		Objects: map[string][]unstructured.Unstructured{
			"topologies":      {testTopologyObject("tpu-topology", "cloud.google.com/gke-tpu-partition-4x4x4-id")},
			"admissionchecks": {testAdmissionCheckWithActive("slice-ac", sliceAdmissionCheckController, "True")},
			"localqueues":     {testLocalQueueObject("default", "dyn-lq", "dyn-cq")},
			"clusterqueues":   {testCQSpec("dyn-cq", map[string]any{"admissionChecks": []any{"slice-ac"}})},
		},
	}

	_, _, _, err := orc.resolveHardwareRequirements(&job)
	if err == nil || !strings.Contains(err.Error(), "TPU 7x 4-chip machine types") {
		t.Fatalf("expected TPU 7x 4-chip rejection on tpu7x-standard-1t, got: %v", err)
	}
}

func TestCalculateChipsFromTopology(t *testing.T) {
	tests := []struct {
		topology string
		want     int
	}{
		{"4x4x8_twisted", 128},
		{"4X4X8_TWISTED", 128},
		{" 16X16X32_Twisted ", 8192},
		{"4x4x4", 64},
		{"2X4", 8},
		{"", 0},
		{"_twisted", 0},
		{"foo", 0},
		{"4x0x8", 0},
		{"4x4x8_other", 0},
	}
	for _, tt := range tests {
		if got := calculateChipsFromTopology(tt.topology); got != tt.want {
			t.Errorf("calculateChipsFromTopology(%q) = %d, want %d", tt.topology, got, tt.want)
		}
	}
}

func TestGenerateGKEManifest_StaticSlicingActive_v6e(t *testing.T) {
	setupMockMachineConfig(t)

	job := orchestrator.JobDefinition{
		WorkloadName:    "test-tas-v6e-job",
		CommandToRun:    "echo hello",
		ComputeType:     "v6e-8",
		Topology:        "2x2",
		ClusterLocation: "us-central1-a",
	}

	mockResponses := map[string][]shell.CommandResult{
		"gcloud compute machine-types describe ct6e-standard-8t --zone=us-central1-a --format=json": {{ExitCode: 0, Stdout: `{"guestCpus": 8, "memoryMb": 32768, "accelerators": [{"guestAcceleratorCount": 4, "guestAcceleratorType": "tpu-v6e-slice"}]}`}},
	}

	mockExec := NewMockExecutor(mockResponses)
	orc := newTestGKEOrchestrator(mockExec)
	orc.projectID = "mock-project"
	orc.kubeClient = &MockKubeClient{
		Namespace: "default",
		Objects: map[string][]unstructured.Unstructured{
			"topologies": {testTopologyObject("tpu-topology", "cloud.google.com/gke-tpu-slice-2x2-id")},
			"nodes":      {testTPUNodeObject("tpu-node-0", "tpu-v6e-slice", "4x4")},
		},
	}
	orc.clusterDesc.NodePools = []gkeJobNodePool{
		{
			Name: "tpu-pool",
			Config: gkeNodePoolConfig{
				MachineType: "tpu-v6e-slice",
			},
		},
	}

	profile, isDynamicSlicing, isStaticSlicing, err := orc.resolveHardwareRequirements(&job)
	if err != nil {
		t.Fatalf("resolveHardwareRequirements failed: %v", err)
	}

	if isDynamicSlicing {
		t.Fatalf("Expected isDynamicSlicing to be false for v6e")
	}
	if !isStaticSlicing {
		t.Fatalf("Expected resolveHardwareRequirements to flag isStaticSlicing as true")
	}

	opts, err := orc.PrepareManifestOptions(job, "test-image:latest", profile, isDynamicSlicing, isStaticSlicing)
	if err != nil {
		t.Fatalf("PrepareManifestOptions failed: %v", err)
	}

	manifest, err := orc.GenerateGKEManifest(opts, profile)
	if err != nil {
		t.Fatalf("GenerateGKEManifest failed: %v", err)
	}

	// Because static sub-slicing is true:
	// 1. NodeSelector MUST NOT include the topology strictly (Fix A)
	if strings.Contains(manifest, "cloud.google.com/gke-tpu-topology: 2x2") {
		t.Errorf("Expected manifest to NOT contain strict nodeSelector topology, but it was found\nManifest: %s", manifest)
	}

	// 2. Kueue TAS annotations MUST be injected with slice-based format (Fix B)
	if !strings.Contains(manifest, "kueue.x-k8s.io/podset-required-topology: cloud.google.com/gke-tpu-slice-2x2-id") {
		t.Errorf("Expected manifest to contain kueue TAS slice-based annotation, but it was missing or incorrect\nManifest: %s", manifest)
	}
	if !strings.Contains(manifest, "cloud.google.com/gke-tpu-slice-topology: 2x2") {
		t.Errorf("Expected manifest to contain gke-tpu-slice-topology annotation, but it was missing\nManifest: %s", manifest)
	}
}

func TestGenerateGKEManifest_CustomEnv(t *testing.T) {
	setupMockMachineConfig(t)
	job := orchestrator.JobDefinition{
		WorkloadName:    "env-test-job",
		CommandToRun:    "echo hello",
		ComputeType:     "n2-standard-2",
		ClusterLocation: "us-central1-a",
		Env: map[string]string{
			"MY_CUSTOM_VAR": "some-value",
			"ANOTHER_VAR":   "another=value",
		},
	}

	mockResponses := map[string][]shell.CommandResult{
		"gcloud compute machine-types describe n2-standard-2 --zone=us-central1-a --format=json": {{ExitCode: 0, Stdout: `{"guestCpus": 2}`}},
	}
	mockExec := NewMockExecutor(mockResponses)
	orc := newTestGKEOrchestrator(mockExec)
	orc.projectID = "mock-project"
	orc.clusterDesc.NodePools = []gkeJobNodePool{
		{Config: gkeNodePoolConfig{MachineType: "n2-standard-2"}},
	}

	profile, isDynamicSlicing, isStaticSlicing, err := orc.resolveHardwareRequirements(&job)
	if err != nil {
		t.Fatalf("resolveHardwareRequirements failed: %v", err)
	}

	opts, err := orc.PrepareManifestOptions(job, "test-image:latest", profile, isDynamicSlicing, isStaticSlicing)
	if err != nil {
		t.Fatalf("PrepareManifestOptions failed: %v", err)
	}

	manifest, err := orc.GenerateGKEManifest(opts, profile)
	if err != nil {
		t.Fatalf("GenerateGKEManifest failed: %v", err)
	}

	expectedLines := []string{
		`- name: MY_CUSTOM_VAR`,
		`  value: "some-value"`,
		`- name: ANOTHER_VAR`,
		`  value: "another=value"`,
	}
	for _, line := range expectedLines {
		if !strings.Contains(manifest, line) {
			t.Errorf("manifest does not contain expected line %q. Got manifest:\n%s", line, manifest)
		}
	}
}

func TestPrepareManifestOptions_PathwaysPlatform(t *testing.T) {
	setupMockMachineConfig(t)
	tests := []struct {
		computeType  string
		machineType  string // resolved machine type for aliases; defaults to computeType
		topology     string
		wantPlatform string
	}{
		{
			computeType:  "tpu-v5-lite-podslice",
			topology:     "16x16",
			wantPlatform: "tpuv5e:16x16",
		},
		{
			computeType:  "v5litepod",
			topology:     "8x8",
			wantPlatform: "tpuv5e:8x8",
		},
		{
			computeType:  "tpu-v6e-slice",
			topology:     "4x4",
			wantPlatform: "tpuv6e:4x4",
		},
		{
			computeType:  "v6e",
			topology:     "4x4",
			wantPlatform: "tpuv6e:4x4",
		},
		{
			computeType:  "tpu-v5p-slice",
			topology:     "2x2x2",
			wantPlatform: "tpuv5:2x2x2",
		},
		{
			computeType:  "v5p",
			topology:     "2x2x2",
			wantPlatform: "tpuv5:2x2x2",
		},
		{
			computeType:  "ct6e-standard-4t",
			topology:     "2x4",
			wantPlatform: "tpuv6e:2x4",
		},
		{
			computeType:  "ct6e-standard-8t",
			topology:     "2x4",
			wantPlatform: "tpuv6e1t:2x4",
		},
		{
			computeType:  "v6e-8",
			machineType:  "ct6e-standard-8t",
			topology:     "2x4",
			wantPlatform: "tpuv6e1t:2x4",
		},
		{
			// On a cluster with 4-chip node pools, v6e-8 resolves to two
			// ct6e-standard-4t VMs and keeps the plain tpuv6e platform.
			computeType:  "v6e-8",
			machineType:  "ct6e-standard-4t",
			topology:     "2x4",
			wantPlatform: "tpuv6e:2x4",
		},
		{
			computeType:  "ct5lp-hightpu-8t",
			topology:     "2x4",
			wantPlatform: "tpuv5e1t:2x4",
		},
		{
			computeType:  "v5e-8",
			machineType:  "ct5lp-hightpu-8t",
			topology:     "2x4",
			wantPlatform: "tpuv5e1t:2x4",
		},
	}

	for _, tc := range tests {
		t.Run(tc.computeType, func(t *testing.T) {
			job := orchestrator.JobDefinition{
				WorkloadName:    "pathways-test-job",
				CommandToRun:    "echo hello",
				ComputeType:     tc.computeType,
				ClusterLocation: "us-central1-a",
				IsPathwaysJob:   true,
				Topology:        tc.topology,
			}

			mockResponses := map[string][]shell.CommandResult{
				"gcloud compute machine-types describe " + tc.computeType + " --zone=us-central1-a --format=json": {{ExitCode: 0, Stdout: `{"accelerators": [{"guestAcceleratorCount": 4, "guestAcceleratorType": "` + tc.computeType + `"}]}`}},
			}
			machineType := tc.machineType
			if machineType == "" {
				machineType = tc.computeType
			}
			if machineType != tc.computeType {
				chips := 4
				if strings.HasSuffix(machineType, "-8t") {
					chips = 8
				}
				mockResponses["gcloud compute machine-types describe "+machineType+" --zone=us-central1-a --format=json"] = []shell.CommandResult{{ExitCode: 0, Stdout: fmt.Sprintf(`{"accelerators": [{"guestAcceleratorCount": %d, "guestAcceleratorType": "%s"}]}`, chips, tc.computeType)}}
			}

			mockExec := NewMockExecutor(mockResponses)
			orc := newTestGKEOrchestrator(mockExec)
			orc.projectID = "mock-project"
			orc.clusterDesc.NodePools = []gkeJobNodePool{
				{Config: gkeNodePoolConfig{MachineType: machineType}},
			}

			profile, isDynamicSlicing, isStaticSlicing, err := orc.resolveHardwareRequirements(&job)
			if err != nil {
				t.Fatalf("resolveHardwareRequirements failed: %v", err)
			}

			opts, err := orc.PrepareManifestOptions(job, "test-image:latest", profile, isDynamicSlicing, isStaticSlicing)
			if err != nil {
				t.Fatalf("PrepareManifestOptions failed: %v", err)
			}

			if opts.PathwaysInstanceType != tc.wantPlatform {
				t.Errorf("PathwaysInstanceType = %q, want %q", opts.PathwaysInstanceType, tc.wantPlatform)
			}
		})
	}
}

func TestSharedReservationManifestGeneration(t *testing.T) {
	orc := NewGKEOrchestrator()
	orc.projectID = "my-consumer-project"
	orc.clusterDesc = gkeCluster{
		Locations: []string{"us-central1-a"},
	}
	orc.napEnabled = true
	orc.napLimits = map[string]int64{
		"nvidia.com/gpu": 100,
	}
	mockResponses := map[string][]shell.CommandResult{
		"gcloud compute reservations describe my-shared-res --zone=us-central1-a --project=my-owner-project --format=json": {
			{ExitCode: 0, Stdout: `{"name":"my-shared-res","specificReservation":{"instanceProperties":{"machineType":"a3-highgpu-8g"}}}`},
		},
	}
	orc.executor = NewMockExecutor(mockResponses)
	// Mock machine capabilities fetcher to avoid actual API calls
	orc.machineCapCache = map[string]MachineTypeCap{
		"a3-highgpu-8g:us-central1-a": {
			GuestCpus:    208,
			MemoryMb:     1884160,
			Accelerators: []MachineAcceleratorCap{{Count: 8, Type: "nvidia-h100-80gb"}},
		},
	}

	job := orchestrator.JobDefinition{
		WorkloadName:       "shared-res-job",
		MachineType:        "a3-highgpu-8g",
		ComputeType:        "a3-highgpu-8g",
		ClusterLocation:    "us-central1-a",
		GKENAPProvisioning: "reservation",
		GKENAPReservation:  "projects/my-owner-project/reservations/my-shared-res",
	}

	profile, isDynamicSlicing, isStaticSlicing, err := orc.resolveHardwareRequirements(&job)
	if err != nil {
		t.Fatalf("resolveHardwareRequirements failed: %v", err)
	}

	opts, err := orc.PrepareManifestOptions(job, "test-image:latest", profile, isDynamicSlicing, isStaticSlicing)
	if err != nil {
		t.Fatalf("PrepareManifestOptions failed: %v", err)
	}

	manifest, err := orc.GenerateGKEManifest(opts, profile)
	if err != nil {
		t.Fatalf("GenerateGKEManifest failed: %v", err)
	}

	// Verify that the manifest contains the correct node selector labels
	expectedLabels := []string{
		"cloud.google.com/reservation-name: my-shared-res",
		"cloud.google.com/reservation-project: my-owner-project",
		"cloud.google.com/reservation-affinity: specific",
	}

	for _, label := range expectedLabels {
		if !strings.Contains(manifest, label) {
			t.Errorf("Expected manifest to contain nodeSelector label %q, but it was missing.\nManifest:\n%s", label, manifest)
		}
	}
}

func TestSharedReservationSubblockManifestGeneration(t *testing.T) {
	orc := NewGKEOrchestrator()
	orc.projectID = "my-consumer-project"
	orc.clusterDesc = gkeCluster{
		Locations: []string{"us-central1-a"},
	}
	orc.napEnabled = true
	orc.napLimits = map[string]int64{
		"nvidia.com/gpu": 100,
	}
	mockResponses := map[string][]shell.CommandResult{
		"gcloud compute reservations describe my-shared-res --zone=us-central1-a --project=my-owner-project --format=json": {
			{ExitCode: 0, Stdout: `{"name":"my-shared-res","specificReservation":{"instanceProperties":{"machineType":"a3-highgpu-8g"}}}`},
		},
	}
	orc.executor = NewMockExecutor(mockResponses)
	// Mock machine capabilities fetcher to avoid actual API calls
	orc.machineCapCache = map[string]MachineTypeCap{
		"a3-highgpu-8g:us-central1-a": {
			GuestCpus:    208,
			MemoryMb:     1884160,
			Accelerators: []MachineAcceleratorCap{{Count: 8, Type: "nvidia-h100-80gb"}},
		},
	}

	job := orchestrator.JobDefinition{
		WorkloadName:       "shared-res-subblock-job",
		MachineType:        "a3-highgpu-8g",
		ComputeType:        "a3-highgpu-8g",
		ClusterLocation:    "us-central1-a",
		GKENAPProvisioning: "reservation",
		GKENAPReservation:  "projects/my-owner-project/reservations/my-shared-res/reservationBlocks/block-1/reservationSubBlocks/subblock-2",
	}

	profile, isDynamicSlicing, isStaticSlicing, err := orc.resolveHardwareRequirements(&job)
	if err != nil {
		t.Fatalf("resolveHardwareRequirements failed: %v", err)
	}

	opts, err := orc.PrepareManifestOptions(job, "test-image:latest", profile, isDynamicSlicing, isStaticSlicing)
	if err != nil {
		t.Fatalf("PrepareManifestOptions failed: %v", err)
	}

	manifest, err := orc.GenerateGKEManifest(opts, profile)
	if err != nil {
		t.Fatalf("GenerateGKEManifest failed: %v", err)
	}

	// Verify that the manifest contains the correct node selector labels, including subblock
	expectedLabels := []string{
		"cloud.google.com/reservation-name: my-shared-res",
		"cloud.google.com/reservation-project: my-owner-project",
		"cloud.google.com/reservation-blocks: block-1",
		"cloud.google.com/reservation-subblocks: subblock-2",
		"cloud.google.com/reservation-affinity: specific",
	}

	for _, label := range expectedLabels {
		if !strings.Contains(manifest, label) {
			t.Errorf("Expected manifest to contain nodeSelector label %q, but it was missing.\nManifest:\n%s", label, manifest)
		}
	}
}
func TestGetJobLogs(t *testing.T) {
	oldInterval := logsRetryInterval
	logsRetryInterval = time.Millisecond
	defer func() { logsRetryInterval = oldInterval }()

	jobName := "test-job"
	trueVal := true
	falseVal := false
	const (
		mainJobRank0Logs = "kubectl logs -n default -l jobset.sigs.k8s.io/jobset-name=test-job,jobset.sigs.k8s.io/replicatedjob-name=main-job,jobset.sigs.k8s.io/job-index=0,batch.kubernetes.io/job-completion-index=0 --max-log-requests=10 --tail=-1"
		allPodsLogs      = "kubectl logs -n default -l jobset.sigs.k8s.io/jobset-name=test-job --all-containers --max-log-requests=10 --tail=-1"
		noLiveLogs       = "Job exists but has no live logs available (it may have finished or failed to start pods)"
	)
	mainJob := shell.CommandResult{ExitCode: 0, Stdout: "\t\tmain-job\n1 1\n"}

	tests := []struct {
		desc               string
		mainOnly           *bool
		follow             bool
		podCount           int // pods returned by the pod-count query (defaults to 1)
		containersPerPod   int // containers per pod (defaults to 1)
		mockJobSet         shell.CommandResult
		emptyLogs          bool // the logs command prints nothing
		expectedCmdLogsKey string
		expectErrorContain string
	}{
		{
			desc:               "explicit MainOnly=true reads rank-0 of the first replicated job, container left to kubectl",
			mainOnly:           &trueVal,
			mockJobSet:         mainJob,
			expectedCmdLogsKey: mainJobRank0Logs,
		},
		{
			desc:               "explicit MainOnly=true on a Pathways JobSet targets pathways-head, not the workers",
			mainOnly:           &trueVal,
			mockJobSet:         shell.CommandResult{ExitCode: 0, Stdout: "\t\tpathways-head\n1 1\n"},
			expectedCmdLogsKey: "kubectl logs -n default -l jobset.sigs.k8s.io/jobset-name=test-job,jobset.sigs.k8s.io/replicatedjob-name=pathways-head,jobset.sigs.k8s.io/job-index=0,batch.kubernetes.io/job-completion-index=0 --max-log-requests=10 --tail=-1",
		},
		{
			desc:               "explicit MainOnly=true on a custom-template JobSet with a renamed first replicated job",
			mainOnly:           &trueVal,
			mockJobSet:         shell.CommandResult{ExitCode: 0, Stdout: "\t\ttrainer\n1 1\n"},
			expectedCmdLogsKey: "kubectl logs -n default -l jobset.sigs.k8s.io/jobset-name=test-job,jobset.sigs.k8s.io/replicatedjob-name=trainer,jobset.sigs.k8s.io/job-index=0,batch.kubernetes.io/job-completion-index=0 --max-log-requests=10 --tail=-1",
		},
		{
			desc:               "explicit MainOnly=true when the JobSet cannot be inspected falls back to rank-0 of every replicated job",
			mainOnly:           &trueVal,
			mockJobSet:         shell.CommandResult{ExitCode: 1, Stderr: "Error from server (Forbidden)"},
			expectedCmdLogsKey: "kubectl logs -n default -l jobset.sigs.k8s.io/jobset-name=test-job,jobset.sigs.k8s.io/job-index=0,batch.kubernetes.io/job-completion-index=0 --max-log-requests=10 --tail=-1",
		},
		{
			desc:               "explicit MainOnly=true when the pod has printed nothing yet",
			mainOnly:           &trueVal,
			mockJobSet:         mainJob,
			emptyLogs:          true,
			expectedCmdLogsKey: mainJobRank0Logs,
		},
		{
			desc:               "explicit MainOnly=false with 10 pods (at the fetch limit) reads every container of every pod",
			mainOnly:           &falseVal,
			podCount:           10,
			expectedCmdLogsKey: allPodsLogs,
		},
		{
			desc:               "explicit MainOnly=false with 11 pods fails proactively with Console URL",
			mainOnly:           &falseVal,
			podCount:           11,
			expectErrorContain: "exceeds the max fetch limit (10). Please view logs directly in the Google Cloud Console",
		},
		{
			desc:               "implicit MainOnly (nil) with 5 pods defaults to all pods",
			podCount:           5,
			expectedCmdLogsKey: allPodsLogs,
		},
		{
			desc:               "implicit MainOnly (nil) with 6 pods defaults to main-only",
			podCount:           6,
			mockJobSet:         mainJob,
			expectedCmdLogsKey: mainJobRank0Logs,
		},
		{
			desc:               "implicit MainOnly (nil) with 11 pods defaults to main-only instead of hitting the fetch limit",
			podCount:           11,
			mockJobSet:         mainJob,
			expectedCmdLogsKey: mainJobRank0Logs,
		},
		{
			desc:               "follow with MainOnly=true streams the default container of the main pod",
			mainOnly:           &trueVal,
			follow:             true,
			mockJobSet:         mainJob,
			expectedCmdLogsKey: "kubectl logs -n default -l jobset.sigs.k8s.io/jobset-name=test-job,jobset.sigs.k8s.io/replicatedjob-name=main-job,jobset.sigs.k8s.io/job-index=0,batch.kubernetes.io/job-completion-index=0 -f --max-log-requests=10 --tail=-1",
		},
		{
			desc:               "follow with MainOnly=false streams every container of every pod",
			mainOnly:           &falseVal,
			follow:             true,
			podCount:           2,
			expectedCmdLogsKey: "kubectl logs -n default -l jobset.sigs.k8s.io/jobset-name=test-job --all-containers -f --max-log-requests=10 --tail=-1",
		},
		{
			desc:               "follow with MainOnly=false raises --max-log-requests to total container streams when > 10",
			mainOnly:           &falseVal,
			follow:             true,
			podCount:           6,
			containersPerPod:   2,
			expectedCmdLogsKey: "kubectl logs -n default -l jobset.sigs.k8s.io/jobset-name=test-job --all-containers -f --max-log-requests=12 --tail=-1",
		},
	}

	for _, tc := range tests {
		t.Run(tc.desc, func(t *testing.T) {
			logsOut, wantLogs := "mock-logs-content", "mock-logs-content"
			if tc.emptyLogs {
				logsOut, wantLogs = "", noLiveLogs
			}

			mockExec := NewMockExecutor(getJobLogsMocks(tc.podCount, tc.containersPerPod, tc.mockJobSet, tc.expectedCmdLogsKey, logsOut))
			orc := newTestGKEOrchestrator(mockExec)
			orc.kubeClient = &MockKubeClient{Namespace: "default"}

			opts := orchestrator.LogsOptions{
				ClusterName:     "test-cluster",
				ClusterLocation: "us-central1-a",
				ProjectID:       "test-project",
				Follow:          tc.follow,
				MainOnly:        tc.mainOnly,
			}

			logs, err := orc.GetJobLogs(jobName, opts)

			if tc.expectErrorContain != "" {
				if err == nil || !strings.Contains(err.Error(), tc.expectErrorContain) {
					t.Fatalf("GetJobLogs() error = %v, want it to contain %q", err, tc.expectErrorContain)
				}
				return
			}

			if err != nil {
				t.Fatalf("GetJobLogs failed: %v", err)
			}
			mockExec.assertAllKubectlPinned(t, "gke_test-project_us-central1-a_test-cluster")

			if tc.follow {
				if len(mockExec.streamCalls) != 1 || mockExec.streamCalls[0] != tc.expectedCmdLogsKey {
					t.Errorf("streamed %q, want [%q]", mockExec.streamCalls, tc.expectedCmdLogsKey)
				}
				return
			}

			if logs != wantLogs {
				t.Errorf("expected logs %q, got %q", wantLogs, logs)
			}

			if mockExec.callCount[tc.expectedCmdLogsKey] != 1 {
				t.Errorf("expected command %q to be called exactly once, call count: %d", tc.expectedCmdLogsKey, mockExec.callCount[tc.expectedCmdLogsKey])
			}
		})
	}
}

// getJobLogsMocks returns the command responses GetJobLogs needs for test-job: podCount pods, the JobSet lookup
// result, and logsKey printing logsOut.
func getJobLogsMocks(podCount, containersPerPod int, jobSet shell.CommandResult, logsKey, logsOut string) map[string][]shell.CommandResult {
	podCount = max(1, podCount)
	containersPerPod = max(1, containersPerPod)
	line := strings.TrimSpace(strings.Repeat("c ", containersPerPod)) + "\n"
	podList := strings.Repeat(line, podCount)
	responses := map[string][]shell.CommandResult{
		"gcloud container clusters get-credentials test-cluster --location us-central1-a --project test-project": {{ExitCode: 0}},
		"gcloud container clusters describe": {{ExitCode: 0, Stdout: "description"}},
		"kubectl get pods -n default -l jobset.sigs.k8s.io/jobset-name=test-job -o jsonpath=" + podContainersJSONPath: {
			{ExitCode: 0, Stdout: podList},
		},
		"kubectl get jobsets.jobset.x-k8s.io test-job -n default -o jsonpath=" + jobSetInfoJSONPath: {jobSet},
	}
	if logsKey != "" { // an empty key would prefix-match every command
		responses[logsKey] = []shell.CommandResult{{ExitCode: 0, Stdout: logsOut}}
		if strings.Contains(logsKey, " -f ") {
			probeKey := strings.Replace(logsKey, " -f ", " ", 1)
			probeKey = strings.Replace(probeKey, "--tail=-1", "--tail=1", 1)
			responses[probeKey] = []shell.CommandResult{{ExitCode: 0, Stdout: logsOut}}
		}
	}
	return responses
}

// Regression: --main-only used to match both pathways-head-0-0 and worker-0-0 (job-index/job-completion-index
// are per replicated job), so `kubectl logs -c workload-container` failed against the worker.
func TestResolveLogsSelector_MainOnlyTargetsMainReplicatedJob(t *testing.T) {
	trueVal := true
	pod := func(jobSet, replicatedJob, completionIndex string) labels.Set {
		return labels.Set{
			"jobset.sigs.k8s.io/jobset-name":           jobSet,
			"jobset.sigs.k8s.io/replicatedjob-name":    replicatedJob,
			"jobset.sigs.k8s.io/job-index":             "0",
			"batch.kubernetes.io/job-completion-index": completionIndex,
		}
	}

	tests := []struct {
		name        string
		firstJob    string
		wantMatch   []labels.Set
		wantNoMatch []labels.Set
	}{
		{
			name:        "Pathways JobSet: pathways-head matched, workers excluded",
			firstJob:    "pathways-head",
			wantMatch:   []labels.Set{pod("pw-job", "pathways-head", "0")},
			wantNoMatch: []labels.Set{pod("pw-job", "worker", "0"), pod("pw-job", "pathways-head", "1"), pod("other-job", "pathways-head", "0")},
		},
		{
			name:        "custom template with a renamed first replicated job",
			firstJob:    "trainer",
			wantMatch:   []labels.Set{pod("pw-job", "trainer", "0")},
			wantNoMatch: []labels.Set{pod("pw-job", "evaluator", "0"), pod("pw-job", "main-job", "0")},
		},
		{
			name:        "unreadable JobSet falls back to rank-0 of every replicated job",
			firstJob:    "",
			wantMatch:   []labels.Set{pod("pw-job", "pathways-head", "0"), pod("pw-job", "worker", "0")},
			wantNoMatch: []labels.Set{pod("pw-job", "worker", "1"), pod("other-job", "worker", "0")},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orc := newTestGKEOrchestrator(NewMockExecutor(nil))

			selector, mainOnly := orc.resolveLogsSelectorForWorkload("pw-job", &trueVal, 1, tt.firstJob, false)
			if !mainOnly {
				t.Fatalf("resolveLogsSelector() mainOnly = false, want true")
			}
			sel, err := labels.Parse(selector)
			if err != nil {
				t.Fatalf("selector %q is not a valid label selector: %v", selector, err)
			}
			for _, p := range tt.wantMatch {
				if !sel.Matches(p) {
					t.Errorf("selector %q must match pod %v", selector, p)
				}
			}
			for _, p := range tt.wantNoMatch {
				if sel.Matches(p) {
					t.Errorf("selector %q must not match pod %v", selector, p)
				}
			}
		})
	}
}

func TestFetchLogsWithRetry(t *testing.T) {
	oldInterval := logsRetryInterval
	logsRetryInterval = time.Millisecond
	defer func() { logsRetryInterval = oldInterval }()

	const logsCmd = "kubectl logs -n default -l jobset.sigs.k8s.io/jobset-name=test-job --max-log-requests=10 --tail=-1"
	const eventsCmd = "kubectl get events -n default --field-selector=involvedObject.name=test-job,involvedObject.kind=JobSet,type=Warning"
	waiting := shell.CommandResult{ExitCode: 1, Stderr: `container "workload-container" in pod "test-job-main-job-0-0" is waiting to start: ContainerCreating`}
	success := shell.CommandResult{ExitCode: 0, Stdout: "Successful Job Output Log"}
	timedOut := make([]shell.CommandResult, 12)
	for i := range timedOut {
		timedOut[i] = waiting
	}

	tests := []struct {
		name       string
		logs       []shell.CommandResult
		events     []shell.CommandResult
		wantStdout string
		wantCalls  int
		wantErr    []string
	}{
		{
			name:       "waits while containers are starting",
			logs:       []shell.CommandResult{waiting, success},
			wantStdout: "Successful Job Output Log",
			wantCalls:  2,
		},
		{
			name:       "waits while containers are starting, with Windows line endings",
			logs:       []shell.CommandResult{{ExitCode: 1, Stderr: waiting.Stderr + "\r\n"}, success},
			wantStdout: "Successful Job Output Log",
			wantCalls:  2,
		},
		{
			name:      "returns at once when no pod matches (kubectl exits 0)",
			logs:      []shell.CommandResult{{ExitCode: 0, Stderr: "No resources found in default namespace."}},
			wantCalls: 1,
		},
		{
			name:      "returns empty output from running pods without waiting",
			logs:      []shell.CommandResult{{ExitCode: 0}},
			wantCalls: 1,
		},
		{
			name:      "fails fast on other errors",
			logs:      []shell.CommandResult{{ExitCode: 1, Stderr: "Error from server (Forbidden)"}},
			wantCalls: 1,
			wantErr:   []string{"failed to get logs", "Forbidden"},
		},
		{
			name:      "times out after 12 attempts and reports JobSet warning events",
			logs:      timedOut,
			events:    []shell.CommandResult{{ExitCode: 0, Stdout: "Warning FailedCreate jobset/test-job quota exceeded"}},
			wantCalls: 12,
			wantErr:   []string{"timed out waiting for job to start", "quota exceeded", "is waiting to start"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			responses := map[string][]shell.CommandResult{logsCmd: tt.logs}
			if tt.events != nil {
				responses[eventsCmd] = tt.events
			}
			mockExec := NewMockExecutor(responses)
			g := newTestGKEOrchestrator(mockExec)

			res, err := g.fetchLogsWithRetryForWorkload("default", "test-job", "jobset.sigs.k8s.io/jobset-name=test-job", false, 0, -1, false)
			if len(tt.wantErr) == 0 && err != nil {
				t.Fatalf("fetchLogsWithRetry() error = %v", err)
			}
			for _, want := range tt.wantErr {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("fetchLogsWithRetry() error = %v, want it to contain %q", err, want)
				}
			}
			if res.Stdout != tt.wantStdout {
				t.Errorf("fetchLogsWithRetry() stdout = %q, want %q", res.Stdout, tt.wantStdout)
			}
			if got := mockExec.callCount[logsCmd]; got != tt.wantCalls {
				t.Errorf("kubectl logs called %d times, want %d", got, tt.wantCalls)
			}
		})
	}
}

func TestGetJobSetInfo(t *testing.T) {
	query := "kubectl get jobsets.jobset.x-k8s.io test-job -n default -o jsonpath=" + jobSetInfoJSONPath
	tests := []struct {
		name    string
		result  shell.CommandResult
		want    jobSetInfo
		wantErr string
	}{
		{
			name:   "standard JobSet",
			result: shell.CommandResult{ExitCode: 0, Stdout: "\t\tmain-job\n1 1\n"},
			want:   jobSetInfo{firstJob: "main-job", expectedPods: 1, queried: true},
		},
		{
			name:   "Pathways JobSet with replicas x parallelism summed",
			result: shell.CommandResult{ExitCode: 0, Stdout: "\tFalse\tpathways-head\n2 3\n1 1\n"},
			want:   jobSetInfo{firstJob: "pathways-head", expectedPods: 7, queried: true},
		},
		{
			name:   "suspended JobSet",
			result: shell.CommandResult{ExitCode: 0, Stdout: "\tTrue\tmain-job\n1 4\n"},
			want:   jobSetInfo{suspended: true, firstJob: "main-job", expectedPods: 4, queried: true},
		},
		{
			name:   "Windows line endings and Failed terminal state",
			result: shell.CommandResult{ExitCode: 0, Stdout: "Failed\tFalse\ttrainer\r\n2 3\r\n"},
			want:   jobSetInfo{terminalState: "Failed", firstJob: "trainer", expectedPods: 6, queried: true},
		},
		{
			name:   "missing replicas defaults to 1",
			result: shell.CommandResult{ExitCode: 0, Stdout: "\t\tmain-job\n 6\n"},
			want:   jobSetInfo{firstJob: "main-job", expectedPods: 6, queried: true},
		},
		{
			name:   "missing parallelism defaults to 1",
			result: shell.CommandResult{ExitCode: 0, Stdout: "\t\tmain-job\n1 \n"},
			want:   jobSetInfo{firstJob: "main-job", expectedPods: 1, queried: true},
		},
		{
			name:   "both fields missing still counts one pod",
			result: shell.CommandResult{ExitCode: 0, Stdout: "\t\tmain-job\n \n"},
			want:   jobSetInfo{firstJob: "main-job", expectedPods: 1, queried: true},
		},
		{
			name:   "leading or trailing job with both fields missing still counts one pod",
			result: shell.CommandResult{ExitCode: 0, Stdout: "\t\tmain-job\n \n1 6\n \n"},
			want:   jobSetInfo{firstJob: "main-job", expectedPods: 8, queried: true},
		},
		{
			name:   "explicit zero replicas or parallelism counts zero pods",
			result: shell.CommandResult{ExitCode: 0, Stdout: "\t\tmain-job\n0 3\n1 1\n2 0\n"},
			want:   jobSetInfo{firstJob: "main-job", expectedPods: 1, queried: true},
		},
		{
			name:   "empty output treated as unknown",
			result: shell.CommandResult{ExitCode: 0, Stdout: ""},
			want:   jobSetInfo{queried: true},
		},
		{
			name:    "NotFound error",
			result:  shell.CommandResult{ExitCode: 1, Stderr: `Error from server (NotFound): jobsets.jobset.x-k8s.io "test-job" not found`},
			wantErr: "job 'test-job' not found in namespace 'default'",
		},
		{
			name:    "Forbidden error",
			result:  shell.CommandResult{ExitCode: 1, Stderr: "Error from server (Forbidden)"},
			wantErr: "failed to read status of job 'test-job': Error from server (Forbidden)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			responses := map[string][]shell.CommandResult{
				query: {tt.result},
				"kubectl get job test-job -n default -o json": {
					{ExitCode: 1, Stderr: `Error from server (NotFound): jobs.batch "test-job" not found`},
				},
			}
			g := newTestGKEOrchestrator(NewMockExecutor(responses))

			got, err := g.getJobSetInfo("default", "test-job")
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("getJobSetInfo() error = %v, want substring %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("getJobSetInfo() unexpected error = %v", err)
			}
			if got != tt.want {
				t.Errorf("getJobSetInfo() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestGetJobPodStreams(t *testing.T) {
	query := "kubectl get pods -n default -l jobset.sigs.k8s.io/jobset-name=test-job -o jsonpath=" + podContainersJSONPath
	tests := []struct {
		name        string
		result      shell.CommandResult
		wantPods    int
		wantStreams int
		wantErr     bool
	}{
		{name: "one container per pod", result: shell.CommandResult{Stdout: " main \n main \n"}, wantPods: 2, wantStreams: 2},
		{name: "init and sidecar containers", result: shell.CommandResult{Stdout: "init-a main sidecar\n main \n"}, wantPods: 2, wantStreams: 4},
		{name: "Windows line endings", result: shell.CommandResult{Stdout: " main \r\n main sidecar \r\n"}, wantPods: 2, wantStreams: 3},
		{name: "blank lines are ignored", result: shell.CommandResult{Stdout: " main \n   \n main \n"}, wantPods: 2, wantStreams: 2},
		{name: "no pods (kubectl exits 0)", result: shell.CommandResult{Stdout: ""}, wantPods: 0, wantStreams: 0},
		{name: "query fails", result: shell.CommandResult{ExitCode: 1, Stderr: "Error from server (Forbidden)"}, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := newTestGKEOrchestrator(NewMockExecutor(map[string][]shell.CommandResult{query: {tt.result}}))

			gotPods, gotStreams, err := g.getJobPodStreams("default", "jobset.sigs.k8s.io/jobset-name=test-job")
			if (err != nil) != tt.wantErr {
				t.Fatalf("getJobPodStreams() error = %v, wantErr %v", err, tt.wantErr)
			}
			if gotPods != tt.wantPods || gotStreams != tt.wantStreams {
				t.Errorf("getJobPodStreams() = (%d, %d), want (%d, %d)", gotPods, gotStreams, tt.wantPods, tt.wantStreams)
			}
		})
	}
}

func TestWaitForJobPods(t *testing.T) {
	oldInterval := logsRetryInterval
	logsRetryInterval = time.Millisecond
	defer func() { logsRetryInterval = oldInterval }()

	podsQuery := "kubectl get pods -n default -l jobset.sigs.k8s.io/jobset-name=test-job -o jsonpath=" + podContainersJSONPath
	stateQuery := "kubectl get jobsets.jobset.x-k8s.io test-job -n default -o jsonpath=" + jobSetInfoJSONPath
	eventsQuery := "kubectl get events -n default --field-selector=involvedObject.name=test-job,involvedObject.kind=JobSet,type=Warning"
	noPods := shell.CommandResult{ExitCode: 0, Stdout: ""}
	activeState := shell.CommandResult{ExitCode: 0, Stdout: "\tFalse\tmain-job\n1 1\n"}
	suspendedState := shell.CommandResult{ExitCode: 0, Stdout: "\tTrue\tmain-job\n1 1\n"}
	twelveNoPods := make([]shell.CommandResult, 12)
	twelveActiveStates := make([]shell.CommandResult, 12)
	twelveSuspendedStates := make([]shell.CommandResult, 12)
	for i := range twelveNoPods {
		twelveNoPods[i] = noPods
		twelveActiveStates[i] = activeState
		twelveSuspendedStates[i] = suspendedState
	}

	tests := []struct {
		name        string
		pods        []shell.CommandResult
		states      []shell.CommandResult
		events      []shell.CommandResult
		wantPods    int
		wantStreams int
		wantErr     string
	}{
		{
			name:        "waits for suspended JobSet to create pods",
			pods:        []shell.CommandResult{noPods, noPods, {Stdout: " main \n main sidecar \n"}},
			states:      []shell.CommandResult{suspendedState, suspendedState},
			wantPods:    2,
			wantStreams: 3,
		},
		{
			name:     "returns 0 pods immediately when JobSet is Completed",
			pods:     []shell.CommandResult{noPods},
			states:   []shell.CommandResult{{Stdout: "Completed\tFalse\tmain-job\n1 1\n"}},
			wantPods: 0,
		},
		{
			name:     "returns 0 pods immediately when JobSet is Failed with CRLF",
			pods:     []shell.CommandResult{noPods},
			states:   []shell.CommandResult{{Stdout: "Failed\tFalse\tmain-job\r\n1 1\r\n"}},
			wantPods: 0,
		},
		{
			name:     "stops waiting when JobSet transitions to Failed mid-loop",
			pods:     []shell.CommandResult{noPods, noPods},
			states:   []shell.CommandResult{activeState, {Stdout: "Failed\tFalse\tmain-job\n1 1\n"}},
			wantPods: 0,
		},
		{
			name:    "fails immediately when JobSet does not exist",
			pods:    []shell.CommandResult{noPods},
			states:  []shell.CommandResult{{ExitCode: 1, Stderr: `Error from server (NotFound): jobsets.jobset.x-k8s.io "test-job" not found`}},
			wantErr: "job 'test-job' not found in namespace 'default' (run 'gcluster job list' or check --gke-namespace)",
		},
		{
			name:    "fails fast when pod query fails",
			pods:    []shell.CommandResult{{ExitCode: 1, Stderr: "Error from server (Forbidden)"}},
			wantErr: "failed to query pods",
		},
		{
			name:    "fails fast when JobSet query fails with a non-NotFound error",
			pods:    []shell.CommandResult{noPods},
			states:  []shell.CommandResult{{ExitCode: 1, Stderr: `Error from server (Forbidden): jobsets.jobset.x-k8s.io "test-job" is forbidden`}},
			wantErr: "failed to read status of job 'test-job': Error from server (Forbidden)",
		},
		{
			name:    "times out after 12 attempts and reports JobSet warning events",
			pods:    twelveNoPods,
			states:  twelveActiveStates,
			events:  []shell.CommandResult{{Stdout: "Warning FailedCreate jobset/test-job admission webhook denied"}},
			wantErr: "admission webhook denied",
		},
		{
			name:    "times out after 12 attempts when JobSet is suspended by Kueue",
			pods:    twelveNoPods,
			states:  twelveSuspendedStates,
			events:  []shell.CommandResult{{Stdout: ""}},
			wantErr: "job is still queued (JobSet suspended, waiting for Kueue admission); re-run once admitted or check gcluster job inspect",
		},
		{
			name:    "times out after 12 attempts with no warning events",
			pods:    twelveNoPods,
			states:  twelveActiveStates,
			events:  []shell.CommandResult{{Stdout: ""}},
			wantErr: "timed out waiting for job to start: no pods created for job 'test-job'",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			responses := map[string][]shell.CommandResult{
				podsQuery:  tt.pods,
				stateQuery: tt.states,
				"kubectl get job test-job -n default -o json": {
					{ExitCode: 1, Stderr: `Error from server (NotFound): jobs.batch "test-job" not found`},
				},
			}
			if tt.events != nil {
				responses[eventsQuery] = tt.events
			}
			g := newTestGKEOrchestrator(NewMockExecutor(responses))

			gotPods, gotStreams, _, err := g.waitForJobPods("default", "test-job")
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("waitForJobPods() error = %v, want substring %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("waitForJobPods() unexpected error = %v", err)
			}
			if gotPods != tt.wantPods || gotStreams != tt.wantStreams {
				t.Errorf("waitForJobPods() = (%d, %d), want (%d, %d)", gotPods, gotStreams, tt.wantPods, tt.wantStreams)
			}
		})
	}
}

func TestGetJobLogs_LatePodCreationAndTerminalJobSet(t *testing.T) {
	oldInterval := logsRetryInterval
	logsRetryInterval = time.Millisecond
	defer func() { logsRetryInterval = oldInterval }()

	podsQuery := "kubectl get pods -n default -l jobset.sigs.k8s.io/jobset-name=test-job -o jsonpath=" + podContainersJSONPath
	jobSetQuery := "kubectl get jobsets.jobset.x-k8s.io test-job -n default -o jsonpath=" + jobSetInfoJSONPath
	rank0Logs := "kubectl logs -n default -l jobset.sigs.k8s.io/jobset-name=test-job,jobset.sigs.k8s.io/replicatedjob-name=main-job,jobset.sigs.k8s.io/job-index=0,batch.kubernetes.io/job-completion-index=0 --max-log-requests=10 --tail=-1"

	t.Run("6-pod JobSet starting with 0 pods waits for pods, defaults to --main-only, and queries JobSet only once", func(t *testing.T) {
		responses := map[string][]shell.CommandResult{
			"gcloud container clusters get-credentials test-cluster --location us-central1-a --project test-project": {{ExitCode: 0}},
			"gcloud container clusters describe": {{ExitCode: 0, Stdout: "description"}},
			podsQuery:                            {{Stdout: ""}, {Stdout: strings.Repeat("main\n", 6)}},
			jobSetQuery:                          {{Stdout: "\tTrue\tmain-job\n1 6\n"}},
			rank0Logs:                            {{Stdout: "rank-0 log output"}},
		}
		mockExec := NewMockExecutor(responses)
		orc := newTestGKEOrchestrator(mockExec)
		logs, err := orc.GetJobLogs("test-job", orchestrator.LogsOptions{
			ClusterName: "test-cluster", ClusterLocation: "us-central1-a", ProjectID: "test-project",
		})
		if err != nil || logs != "rank-0 log output" {
			t.Fatalf("GetJobLogs() = (%q, %v), want (\"rank-0 log output\", nil)", logs, err)
		}
		if got := mockExec.callCount[jobSetQuery]; got != 1 {
			t.Errorf("JobSet queried %d times, want 1", got)
		}
		mockExec.assertAllKubectlPinned(t, "gke_test-project_us-central1-a_test-cluster")
	})

	t.Run("Completed JobSet with 0 pods returns no-live-logs message immediately", func(t *testing.T) {
		responses := map[string][]shell.CommandResult{
			"gcloud container clusters get-credentials test-cluster --location us-central1-a --project test-project": {{ExitCode: 0}},
			"gcloud container clusters describe": {{ExitCode: 0, Stdout: "description"}},
			podsQuery:                            {{Stdout: ""}},
			jobSetQuery:                          {{Stdout: "Completed\tFalse\tmain-job\n1 1\n"}},
		}
		mockExec := NewMockExecutor(responses)
		orc := newTestGKEOrchestrator(mockExec)
		logs, err := orc.GetJobLogs("test-job", orchestrator.LogsOptions{
			ClusterName: "test-cluster", ClusterLocation: "us-central1-a", ProjectID: "test-project",
		})
		if err != nil || !strings.Contains(logs, "no live logs available") {
			t.Fatalf("GetJobLogs() = (%q, %v), want no-live-logs message", logs, err)
		}
		mockExec.assertAllKubectlPinned(t, "gke_test-project_us-central1-a_test-cluster")
	})
}

func TestSubmitJob_PathwaysMountCollisionFailsBeforeClusterCalls(t *testing.T) {
	tests := []struct {
		name    string
		sidecar string
		mount   string
		want    string
	}{
		{name: "mount at /tmp", mount: "gs://bucket;/tmp", want: `conflicts with built-in Pathways mount "/tmp"`},
		{name: "mount at /tmp/sidecar with colocated sidecar", sidecar: "sidecar:latest", mount: "gs://bucket;/tmp/sidecar", want: `conflicts with built-in Pathways mount "/tmp/sidecar"`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mockExec := NewMockExecutor(nil)
			orc := newTestGKEOrchestrator(mockExec)
			err := orc.SubmitJob(orchestrator.JobDefinition{
				WorkloadName:    "pathways-job",
				ClusterName:     "test-cluster",
				ClusterLocation: "us-central1-a",
				ProjectID:       "test-project",
				IsPathwaysJob:   true,
				RawMounts:       []string{tc.mount},
				Pathways:        orchestrator.PathwaysJobDefinition{ColocatedPythonSidecarImage: tc.sidecar},
			})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("SubmitJob() error = %v, want error containing %q", err, tc.want)
			}
			if len(mockExec.calls) != 0 || len(mockExec.streamCalls) != 0 {
				t.Errorf("SubmitJob() ran commands before rejecting the mount: %v %v", mockExec.calls, mockExec.streamCalls)
			}
		})
	}
}

func TestSubmitJob_PathwaysHeadlessOrSPSMountsRequireSidecar(t *testing.T) {
	freshDir := t.TempDir()
	if err := k8s.ExtractDefaultTemplates(freshDir, true); err != nil {
		t.Fatalf("ExtractDefaultTemplates failed: %v", err)
	}
	legacyDir := writeLegacyPathwaysTemplate(t)
	noVolumesDir := writeCustomPathwaysTemplate(t, `apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: {{.WorkloadName}}
spec:
  replicatedJobs:
  - name: pathways-head
    template:
      spec:
        template:
          spec:
            containers:
            - name: workload-container
              image: workload:latest
  - name: worker
    template:
      spec:
        template:
          spec:
            containers:
            - name: pathways-worker
              image: worker:latest
`)
	missingDir := filepath.Join(t.TempDir(), "missing-templates")
	notADirFile := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(notADirFile, []byte("kind: JobSet\n"), 0644); err != nil {
		t.Fatal(err)
	}
	wantCustomNoPodErr := fmt.Sprintf("custom %s in %q attaches --mount volumes to no pod; render .VolumesYAML or re-extract with 'gcluster job gke-template-extract", k8s.PathwaysJobSetTemplate, noVolumesDir)

	tests := []struct {
		name      string
		headless  bool
		deploySPS bool
		runSPS    string
		image     string
		sidecar   string
		customDir string
		wantErr   string
	}{
		{
			name:     "headless without sidecar rejects mount before cluster calls",
			headless: true,
			wantErr:  "--mount requires --pathways-colocated-python-sidecar-image when used with --pathways-headless",
		},
		{
			name:     "headless with whitespace-only sidecar rejects mount before cluster calls",
			headless: true,
			sidecar:  "   ",
			wantErr:  "--mount requires --pathways-colocated-python-sidecar-image when used with --pathways-headless",
		},
		{
			name:      "deploy-sps without sidecar rejects mount before cluster calls",
			deploySPS: true,
			wantErr:   "--mount requires --pathways-colocated-python-sidecar-image when used with --pathways-deploy-sps",
		},
		{
			name:      "headless without sidecar and fresh custom template still rejects mount",
			headless:  true,
			customDir: freshDir,
			wantErr:   "--mount requires --pathways-colocated-python-sidecar-image when used with --pathways-headless",
		},
		{
			name:      "headless without sidecar and missing custom dir reports template access error",
			headless:  true,
			customDir: missingDir,
			wantErr:   "could not be accessed",
		},
		{
			name:      "headless without sidecar and file custom template path reports not a directory",
			headless:  true,
			customDir: notADirFile,
			wantErr:   "is not a directory",
		},
		{
			name:      "headless without sidecar but padded legacy custom template proceeds past local preflight",
			headless:  true,
			customDir: " " + legacyDir + " ",
		},
		{
			name:     "headless with sidecar proceeds past local preflight",
			headless: true,
			sidecar:  " sidecar:latest ",
		},
		{
			name:      "deploy-sps with sidecar proceeds past local preflight",
			deploySPS: true,
			sidecar:   "sidecar:latest",
		},
		{
			name:      "standard with custom template attaching no volumes reports custom template error",
			customDir: noVolumesDir,
			wantErr:   wantCustomNoPodErr,
		},
		{
			name:      "headless with sidecar and custom template attaching no volumes reports custom template error",
			headless:  true,
			sidecar:   "sidecar:latest",
			customDir: noVolumesDir,
			wantErr:   wantCustomNoPodErr,
		},
		{
			name:      "deploy-sps with sidecar and custom template attaching no volumes reports custom template error",
			deploySPS: true,
			sidecar:   "sidecar:latest",
			customDir: noVolumesDir,
			wantErr:   wantCustomNoPodErr,
		},
		{
			name:      "in-cluster run-sps-workload with custom template attaching no volumes fails before cluster calls",
			runSPS:    "my-sps",
			image:     "workload:latest",
			customDir: noVolumesDir,
			wantErr:   wantCustomNoPodErr,
		},
		{
			name:      "in-cluster run-sps-workload with fresh custom template proceeds past local preflight",
			runSPS:    "my-sps",
			image:     "workload:latest",
			customDir: freshDir,
		},
		{
			name:      "terminal run-sps-workload remains delegated to runSPSWorkload",
			runSPS:    "my-sps",
			customDir: noVolumesDir,
			wantErr:   "--mount requires --image or --base-image when used with --pathways-run-sps-workload",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mockExec := NewMockExecutor(nil)
			orc := newTestGKEOrchestrator(mockExec)
			job := orchestrator.JobDefinition{
				WorkloadName:           "pw-mount-job",
				ClusterName:            "test-cluster",
				ClusterLocation:        "us-central1-a",
				ProjectID:              "test-project",
				IsPathwaysJob:          true,
				ImageName:              tc.image,
				RawMounts:              []string{"gs://bucket;/data"},
				GkeCustomTemplatesPath: tc.customDir,
				Pathways: orchestrator.PathwaysJobDefinition{
					Headless:                    tc.headless,
					DeploySPS:                   tc.deploySPS,
					RunSPSWorkload:              tc.runSPS,
					ColocatedPythonSidecarImage: tc.sidecar,
					GCSLocation:                 "gs://bucket/pathways",
				},
			}
			err := orc.SubmitJob(job)
			assertPathwaysMountPreflightOutcome(t, orc, mockExec, strings.TrimSpace(tc.customDir), tc.wantErr, err)
		})
	}
}

func assertPathwaysMountPreflightOutcome(t *testing.T, orc *GKEOrchestrator, mockExec *MockExecutor, wantCustomDir, wantErr string, err error) {
	t.Helper()
	if orc.gkeCustomTemplatesPath != wantCustomDir {
		t.Errorf("orc.gkeCustomTemplatesPath = %q, want %q", orc.gkeCustomTemplatesPath, wantCustomDir)
	}
	if wantErr == "" {
		reachedCluster := len(mockExec.calls) > 0 || len(mockExec.streamCalls) > 0
		reachedHeadPoolDetect := err != nil && strings.Contains(err.Error(), "auto-detect a suitable CPU node pool")
		if !reachedCluster && !reachedHeadPoolDetect {
			t.Fatalf("SubmitJob() stopped in local preflight before post-preflight initialization: err = %v", err)
		}
		return
	}
	if err == nil || !strings.Contains(err.Error(), wantErr) {
		t.Fatalf("SubmitJob() error = %v, want containing %q", err, wantErr)
	}
	if len(mockExec.calls) != 0 || len(mockExec.streamCalls) != 0 {
		t.Errorf("SubmitJob() ran commands before failing preflight: %v %v", mockExec.calls, mockExec.streamCalls)
	}
}

type mockNamespaceableResource struct {
	dynamic.NamespaceableResourceInterface
	getFunc  func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error)
	listFunc func(ctx context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error)
}

func (m *mockNamespaceableResource) Get(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
	if m.getFunc != nil {
		return m.getFunc(ctx, name, options, subresources...)
	}
	return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, name)
}

func (m *mockNamespaceableResource) Namespace(ns string) dynamic.ResourceInterface {
	return m
}

func (m *mockNamespaceableResource) List(ctx context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
	if m.listFunc != nil {
		return m.listFunc(ctx, opts)
	}
	return &unstructured.UnstructuredList{Items: []unstructured.Unstructured{}}, nil
}

func (m *mockNamespaceableResource) Delete(ctx context.Context, name string, options metav1.DeleteOptions, subresources ...string) error {
	return nil
}

type mockDynamicClient struct {
	dynamic.Interface
	getFunc  func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error)
	listFunc func(ctx context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error)
}

func (m *mockDynamicClient) Resource(resource schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	return &mockNamespaceableResource{
		getFunc:  m.getFunc,
		listFunc: m.listFunc,
	}
}

func TestCheckJobSetWarningEvents(t *testing.T) {
	tests := []struct {
		name          string
		workloadName  string
		mockResponses map[string][]shell.CommandResult
		expected      string
	}{
		{
			name:         "warning event found",
			workloadName: "my-job",
			mockResponses: map[string][]shell.CommandResult{
				"kubectl get events -n default --field-selector=involvedObject.name=my-job,involvedObject.kind=JobSet,type=Warning --request-timeout=10s --no-headers": {
					{
						ExitCode: 0,
						Stdout:   "Warning FailedCreate jobset/my-job error creating job: Job.batch \"my-job-worker-0\" is invalid",
					},
				},
			},
			expected: "Warning FailedCreate jobset/my-job error creating job: Job.batch \"my-job-worker-0\" is invalid",
		},
		{
			name:         "no events found",
			workloadName: "my-job",
			mockResponses: map[string][]shell.CommandResult{
				"kubectl get events -n default --field-selector=involvedObject.name=my-job,involvedObject.kind=JobSet,type=Warning --request-timeout=10s --no-headers": {
					{
						ExitCode: 0,
						Stdout:   "",
					},
				},
			},
			expected: "",
		},
		{
			name:         "kubectl error (e.g. 403 forbidden)",
			workloadName: "my-job",
			mockResponses: map[string][]shell.CommandResult{
				"kubectl get events -n default --field-selector=involvedObject.name=my-job,involvedObject.kind=JobSet,type=Warning --request-timeout=10s --no-headers": {
					{
						ExitCode: 1,
						Stderr:   "Error from server (Forbidden): events is forbidden",
					},
				},
			},
			expected: "",
		},
		{
			name:         "empty workload name",
			workloadName: "",
			expected:     "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mockExec := NewMockExecutor(tc.mockResponses)
			orc := newTestGKEOrchestrator(mockExec)

			got := orc.checkJobSetWarningEvents("default", tc.workloadName)
			if got != tc.expected {
				t.Errorf("checkJobSetWarningEvents() = %q, want %q", got, tc.expected)
			}
		})
	}
}

func TestJobSetInfoJSONPath(t *testing.T) {
	replicatedJob := func(name string, replicas, parallelism any) map[string]any {
		spec := map[string]any{}
		if parallelism != nil {
			spec["parallelism"] = parallelism
		}
		rj := map[string]any{
			"name":     name,
			"template": map[string]any{"spec": spec},
		}
		if replicas != nil {
			rj["replicas"] = replicas
		}
		return rj
	}
	tests := []struct {
		name string
		obj  map[string]any
		want jobSetInfo
	}{
		{
			name: "suspended Pathways JobSet",
			obj: map[string]any{
				"spec": map[string]any{
					"replicatedJobs": []any{
						replicatedJob("pathways-head", 1, 1),
						replicatedJob("worker", 1, 6),
					},
				},
				"status": map[string]any{
					"conditions": []any{
						map[string]any{"type": "Suspended", "status": "True"},
					},
				},
			},
			want: jobSetInfo{suspended: true, firstJob: "pathways-head", expectedPods: 7},
		},
		{
			name: "Completed JobSet with missing replicas and parallelism defaults",
			obj: map[string]any{
				"spec": map[string]any{
					"replicatedJobs": []any{
						replicatedJob("main-job", nil, nil),
					},
				},
				"status": map[string]any{
					"terminalState": "Completed",
					"conditions": []any{
						map[string]any{"type": "Suspended", "status": "False"},
						map[string]any{"type": "Completed", "status": "True"},
					},
				},
			},
			want: jobSetInfo{terminalState: "Completed", firstJob: "main-job", expectedPods: 1},
		},
		{
			name: "JobSet with no status yet",
			obj: map[string]any{
				"spec": map[string]any{
					"replicatedJobs": []any{
						replicatedJob("trainer", 2, 4),
					},
				},
			},
			want: jobSetInfo{firstJob: "trainer", expectedPods: 8},
		},
		{
			name: "heterogeneous replicatedJobs count init and app container streams",
			obj: map[string]any{
				"spec": map[string]any{
					"replicatedJobs": []any{
						map[string]any{
							"name":     "pathways-head",
							"replicas": 1,
							"template": map[string]any{"spec": map[string]any{
								"parallelism": 1,
								"template": map[string]any{"spec": map[string]any{
									"containers": []any{map[string]any{"name": "proxy"}, map[string]any{"name": "rm"}},
								}},
							}},
						},
						map[string]any{
							"name":     "worker",
							"replicas": 2,
							"template": map[string]any{"spec": map[string]any{
								"parallelism": 4,
								"template": map[string]any{"spec": map[string]any{
									"initContainers": []any{map[string]any{"name": "sidecar"}},
									"containers":     []any{map[string]any{"name": "worker"}, map[string]any{"name": "metrics"}},
								}},
							}},
						},
					},
				},
			},
			want: jobSetInfo{firstJob: "pathways-head", expectedPods: 9, expectedStreams: 26},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			jp := jsonpath.New("jobset").AllowMissingKeys(true)
			if err := jp.Parse(jobSetInfoJSONPath); err != nil {
				t.Fatalf("jobSetInfoJSONPath failed to parse: %v", err)
			}
			var buf strings.Builder
			if err := jp.Execute(&buf, tt.obj); err != nil {
				t.Fatalf("jsonpath Execute() error = %v", err)
			}
			if got := parseJobSetInfo(buf.String()); got != tt.want {
				t.Errorf("parseJobSetInfo(%q) = %+v, want %+v", buf.String(), got, tt.want)
			}
		})
	}
}

func TestGetJobLogs_InOrderStartupUsesExpectedPodCount(t *testing.T) {
	oldInterval := logsRetryInterval
	logsRetryInterval = time.Millisecond
	defer func() { logsRetryInterval = oldInterval }()
	podsQuery := "kubectl get pods -n default -l jobset.sigs.k8s.io/jobset-name=test-job -o jsonpath=" + podContainersJSONPath
	jobSetQuery := "kubectl get jobsets.jobset.x-k8s.io test-job -n default -o jsonpath=" + jobSetInfoJSONPath
	rank0Logs := "kubectl logs -n default -l jobset.sigs.k8s.io/jobset-name=test-job,jobset.sigs.k8s.io/replicatedjob-name=pathways-head,jobset.sigs.k8s.io/job-index=0,batch.kubernetes.io/job-completion-index=0 --max-log-requests=10 --tail=-1"
	responses := map[string][]shell.CommandResult{
		"gcloud container clusters get-credentials test-cluster --location us-central1-a --project test-project": {{ExitCode: 0}},
		"gcloud container clusters describe": {{ExitCode: 0, Stdout: "description"}},
		podsQuery:                            {{Stdout: "head-init head-main\n"}},              // only the leader exists so far
		jobSetQuery:                          {{Stdout: "\tFalse\tpathways-head\n1 1\n1 6\n"}}, // 1 head + 6 workers
		rank0Logs:                            {{Stdout: "head log output"}},
	}
	mockExec := NewMockExecutor(responses)
	orc := newTestGKEOrchestrator(mockExec)
	logs, err := orc.GetJobLogs("test-job", orchestrator.LogsOptions{
		ClusterName: "test-cluster", ClusterLocation: "us-central1-a", ProjectID: "test-project",
	})
	if err != nil || logs != "head log output" {
		t.Fatalf("GetJobLogs() = (%q, %v), want main-only rank-0 logs", logs, err)
	}
	if got := mockExec.callCount[jobSetQuery]; got != 1 {
		t.Errorf("JobSet queried %d times, want 1", got)
	}
	mockExec.assertAllKubectlPinned(t, "gke_test-project_us-central1-a_test-cluster")
}

func TestGetJobLogs_FollowRecountsStreamsAfterProbe(t *testing.T) {
	oldInterval := logsRetryInterval
	logsRetryInterval = time.Millisecond
	defer func() { logsRetryInterval = oldInterval }()
	falseVal := false
	podsQuery := "kubectl get pods -n default -l jobset.sigs.k8s.io/jobset-name=test-job -o jsonpath=" + podContainersJSONPath
	jobSetQuery := "kubectl get jobsets.jobset.x-k8s.io test-job -n default -o jsonpath=" + jobSetInfoJSONPath
	probe := "kubectl logs -n default -l jobset.sigs.k8s.io/jobset-name=test-job --all-containers --max-log-requests=10 --tail=1"
	responses := map[string][]shell.CommandResult{
		"gcloud container clusters get-credentials test-cluster --location us-central1-a --project test-project": {{ExitCode: 0}},
		"gcloud container clusters describe": {{ExitCode: 0, Stdout: "description"}},
		// First count sees 1 pod; by the time the probe passes all 7 pods (14 streams) exist.
		podsQuery:   {{Stdout: "head-init head-main\n"}, {Stdout: "head-init head-main\n" + strings.Repeat("main side\n", 6)}},
		jobSetQuery: {{Stdout: "\tFalse\tpathways-head\n1 1\thead-main\n1 6\tmain\n"}},
		probe:       {{ExitCode: 0, Stdout: "x"}},
	}
	mockExec := NewMockExecutor(responses)
	orc := newTestGKEOrchestrator(mockExec)
	if _, err := orc.GetJobLogs("test-job", orchestrator.LogsOptions{
		ClusterName: "test-cluster", ClusterLocation: "us-central1-a", ProjectID: "test-project",
		Follow: true, MainOnly: &falseVal,
	}); err != nil {
		t.Fatalf("GetJobLogs() error = %v", err)
	}
	want := "kubectl logs -n default -l jobset.sigs.k8s.io/jobset-name=test-job --all-containers -f --max-log-requests=14 --tail=-1"
	if len(mockExec.streamCalls) != 1 || mockExec.streamCalls[0] != want {
		t.Fatalf("stream calls = %q, want [%q]", mockExec.streamCalls, want)
	}
	mockExec.assertAllKubectlPinned(t, "gke_test-project_us-central1-a_test-cluster")
}

func TestGetJobLogs_BatchedMultiContainerUsesSpecStreams(t *testing.T) {
	oldInterval := logsRetryInterval
	logsRetryInterval = time.Millisecond
	defer func() { logsRetryInterval = oldInterval }()

	falseVal := false
	podsQuery := "kubectl get pods -n default -l jobset.sigs.k8s.io/jobset-name=test-job -o jsonpath=" + podContainersJSONPath
	jobSetQuery := "kubectl get jobsets.jobset.x-k8s.io test-job -n default -o jsonpath=" + jobSetInfoJSONPath
	twoLivePods := "workload sidecar\nworkload sidecar\n"
	eightPodSpec := "\tFalse\tmain-job\n1 8\tworkload sidecar\n"
	waiting := shell.CommandResult{ExitCode: 1, Stderr: `container "workload" in pod "p-0" is waiting to start: ContainerCreating`}

	t.Run("snapshot_retries_with_spec_max_log_requests", func(t *testing.T) {
		snapCmd := "kubectl logs -n default -l jobset.sigs.k8s.io/jobset-name=test-job --all-containers --max-log-requests=16 --tail=-1"
		mockExec := NewMockExecutor(map[string][]shell.CommandResult{
			"gcloud container clusters get-credentials test-cluster --location us-central1-a --project test-project": {{ExitCode: 0}},
			"gcloud container clusters describe": {{ExitCode: 0, Stdout: "description"}},
			podsQuery:                            {{Stdout: twoLivePods}},
			jobSetQuery:                          {{Stdout: eightPodSpec}},
			snapCmd:                              {waiting, {ExitCode: 0, Stdout: "all 16 streams\n"}},
		})
		orc := newTestGKEOrchestrator(mockExec)
		out, err := orc.GetJobLogs("test-job", orchestrator.LogsOptions{
			ClusterName: "test-cluster", ClusterLocation: "us-central1-a", ProjectID: "test-project",
			MainOnly: &falseVal,
		})
		if err != nil || out != "all 16 streams\n" {
			t.Fatalf("GetJobLogs(snapshot) = (%q, %v), want (\"all 16 streams\\n\", nil)", out, err)
		}
		if got := mockExec.callCount[snapCmd]; got != 2 {
			t.Errorf("snapshot logs call count = %d, want 2", got)
		}
	})

	t.Run("follow_probes_and_streams_with_spec_max_log_requests", func(t *testing.T) {
		probeCmd := "kubectl logs -n default -l jobset.sigs.k8s.io/jobset-name=test-job --all-containers --max-log-requests=16 --tail=1"
		streamCmd := "kubectl logs -n default -l jobset.sigs.k8s.io/jobset-name=test-job --all-containers -f --max-log-requests=16 --tail=-1"
		mockExec := NewMockExecutor(map[string][]shell.CommandResult{
			"gcloud container clusters get-credentials test-cluster --location us-central1-a --project test-project": {{ExitCode: 0}},
			"gcloud container clusters describe": {{ExitCode: 0, Stdout: "description"}},
			podsQuery:                            {{Stdout: twoLivePods}, {Stdout: twoLivePods}},
			jobSetQuery:                          {{Stdout: eightPodSpec}},
			probeCmd:                             {{ExitCode: 0, Stdout: "ready\n"}},
		})
		orc := newTestGKEOrchestrator(mockExec)
		if _, err := orc.GetJobLogs("test-job", orchestrator.LogsOptions{
			ClusterName: "test-cluster", ClusterLocation: "us-central1-a", ProjectID: "test-project",
			Follow: true, MainOnly: &falseVal,
		}); err != nil {
			t.Fatalf("GetJobLogs(follow) error = %v", err)
		}
		if len(mockExec.streamCalls) != 1 || mockExec.streamCalls[0] != streamCmd {
			t.Fatalf("stream calls = %q, want [%q]", mockExec.streamCalls, streamCmd)
		}
	})
}

func TestGetJobLogs_FollowProbesContainersBeforeStreaming(t *testing.T) {
	oldInterval := logsRetryInterval
	logsRetryInterval = time.Millisecond
	defer func() { logsRetryInterval = oldInterval }()
	podsQuery := "kubectl get pods -n default -l jobset.sigs.k8s.io/jobset-name=test-job -o jsonpath=" + podContainersJSONPath
	jobSetQuery := "kubectl get jobsets.jobset.x-k8s.io test-job -n default -o jsonpath=" + jobSetInfoJSONPath
	probe := "kubectl logs -n default -l jobset.sigs.k8s.io/jobset-name=test-job --all-containers --max-log-requests=10 --tail=1"
	waiting := shell.CommandResult{ExitCode: 1, Stderr: `container "main" in pod "p" is waiting to start: ContainerCreating`}
	neverStarts := make([]shell.CommandResult, logsMaxAttempts)
	for i := range neverStarts {
		neverStarts[i] = waiting
	}
	tests := []struct {
		name        string
		probes      []shell.CommandResult
		wantErr     bool
		wantStreams int
	}{
		{name: "streams once containers have started", probes: []shell.CommandResult{waiting, {ExitCode: 0}}, wantStreams: 1},
		{name: "never streams if containers never start", probes: neverStarts, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockExec := NewMockExecutor(map[string][]shell.CommandResult{
				"gcloud container clusters get-credentials test-cluster --location us-central1-a --project test-project": {{ExitCode: 0}},
				"gcloud container clusters describe": {{ExitCode: 0, Stdout: "description"}},
				podsQuery:                            {{Stdout: " main \n"}},
				jobSetQuery:                          {{Stdout: "\tFalse\tmain-job\n1 1\n"}},
				probe:                                tt.probes,
			})
			orc := newTestGKEOrchestrator(mockExec)
			_, err := orc.GetJobLogs("test-job", orchestrator.LogsOptions{
				ClusterName: "test-cluster", ClusterLocation: "us-central1-a", ProjectID: "test-project", Follow: true,
			})
			if (err != nil) != tt.wantErr {
				t.Fatalf("GetJobLogs() error = %v, wantErr %v", err, tt.wantErr)
			}
			probes := 0
			for _, c := range mockExec.calls {
				if c == probe {
					probes++
				}
			}
			if probes != len(tt.probes) {
				t.Errorf("probe %q ran %d times, want %d", probe, probes, len(tt.probes))
			}
			if len(mockExec.streamCalls) != tt.wantStreams {
				t.Errorf("stream calls = %q, want %d", mockExec.streamCalls, tt.wantStreams)
			}
			mockExec.assertAllKubectlPinned(t, "gke_test-project_us-central1-a_test-cluster")
		})
	}
}

func TestSubmitJob_SkipsConflictCheckOnDryRun(t *testing.T) {
	setupMockMachineConfig(t)

	existingJobSet := unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "jobset.x-k8s.io/v1alpha2",
			"kind":       "JobSet",
			"metadata": map[string]interface{}{
				"name":      "existing-job",
				"namespace": "default",
				"uid":       "uid-123",
			},
			"status": map[string]interface{}{
				"conditions": []interface{}{
					map[string]interface{}{
						"type":               "Failed",
						"status":             "True",
						"lastTransitionTime": "2026-10-19T00:00:00Z",
					},
				},
			},
		},
	}

	newOrchestratorWithExistingJob := func(t *testing.T) *GKEOrchestrator {
		t.Helper()
		mockResponses := map[string][]shell.CommandResult{
			"gcloud container clusters describe": {
				{ExitCode: 0, Stdout: `{"locations":["us-central1-a"],"nodePools":[{"name":"gpu-pool","initialNodeCount":1,"config":{"machineType":"g2-standard-48","accelerators":[{"acceleratorCount":4,"acceleratorType":"nvidia-l4"}]}}]}`},
			},
			"gcloud container clusters get-credentials": {
				{ExitCode: 0},
			},
			"gcloud compute machine-types describe g2-standard-48": {
				{ExitCode: 0, Stdout: `{"guestCpus": 48, "memoryMb": 192000, "accelerators": [{"guestAcceleratorCount": 4, "guestAcceleratorType": "nvidia-l4"}]}`},
			},
		}
		orc := newTestGKEOrchestrator(NewMockExecutor(mockResponses))
		kc := testHealthyAddonsKubeClient("default")
		kc.Objects["clusterqueues"] = []unstructured.Unstructured{testClusterQueueObject("cluster-queue", "cpu", "memory")}
		kc.Objects["localqueues"] = []unstructured.Unstructured{testLocalQueueObject("default", "multislice-queue", "cluster-queue")}
		orc.kubeClient = kc
		orc.dynClient = &mockDynamicClient{
			listFunc: func(ctx context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
				if strings.Contains(opts.FieldSelector, "metadata.name=existing-job") {
					return &unstructured.UnstructuredList{Items: []unstructured.Unstructured{existingJobSet}}, nil
				}
				return &unstructured.UnstructuredList{}, nil
			},
		}
		return orc
	}

	t.Run("dry-run succeeds when job with same name already exists", func(t *testing.T) {
		orc := newOrchestratorWithExistingJob(t)
		dryRunPath := filepath.Join(t.TempDir(), "manifest.yaml")
		job := orchestrator.JobDefinition{
			WorkloadName:    "existing-job",
			ClusterName:     "test-cluster",
			ClusterLocation: "us-central1-a",
			ProjectID:       "test-project",
			GKENamespace:    "default",
			ComputeType:     "g2-standard-48",
			ImageName:       "gcr.io/test-project/test-image:latest",
			CommandToRun:    "echo hello",
			KueueQueueName:  "multislice-queue",
			DryRunManifest:  dryRunPath,
		}

		if err := orc.SubmitJob(job); err != nil {
			t.Fatalf("SubmitJob() with DryRunManifest failed unexpectedly: %v", err)
		}
		content, err := os.ReadFile(dryRunPath)
		if err != nil {
			t.Fatalf("failed to read generated dry-run manifest: %v", err)
		}
		if !strings.Contains(string(content), "name: existing-job") {
			t.Errorf("dry-run manifest missing workload name; got:\n%s", string(content))
		}
	})

	t.Run("normal submit fails when job with same name already exists", func(t *testing.T) {
		orc := newOrchestratorWithExistingJob(t)
		job := orchestrator.JobDefinition{
			WorkloadName:    "existing-job",
			ClusterName:     "test-cluster",
			ClusterLocation: "us-central1-a",
			ProjectID:       "test-project",
			GKENamespace:    "default",
			ComputeType:     "g2-standard-48",
			ImageName:       "gcr.io/test-project/test-image:latest",
			CommandToRun:    "echo hello",
			KueueQueueName:  "multislice-queue",
		}

		err := orc.SubmitJob(job)
		if err == nil || !strings.Contains(err.Error(), "job with name 'existing-job' already exists in state 'Failed'") {
			t.Fatalf("SubmitJob() without DryRunManifest error = %v, want job conflict error", err)
		}
	})
}

func TestSubmitJob_MTCFastFailBeforeClusterCalls(t *testing.T) {
	tests := []struct {
		name    string
		job     orchestrator.JobDefinition
		wantErr string
	}{
		{
			name: "ramdisk dir without mtc enabled",
			job: orchestrator.JobDefinition{
				WorkloadName:           "mtc-fast-fail",
				GKEMTCEnabled:          false,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
			},
			wantErr: "--gke-mtc-ramdisk-dir requires --gke-mtc-enabled",
		},
		{
			name: "mtc enabled with empty ramdisk dir",
			job: orchestrator.JobDefinition{
				WorkloadName:  "mtc-fast-fail",
				GKEMTCEnabled: true,
			},
			wantErr: "ramdisk directory path (--gke-mtc-ramdisk-dir) cannot be empty",
		},
		{
			name: "mtc enabled with relative ramdisk dir",
			job: orchestrator.JobDefinition{
				WorkloadName:           "mtc-fast-fail",
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "relative/ramdisk",
			},
			wantErr: "--gke-mtc-ramdisk-dir must be an absolute path",
		},
		{
			name: "mtc ramdisk conflicts with pathways /tmp mount",
			job: orchestrator.JobDefinition{
				WorkloadName:           "mtc-fast-fail",
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/tmp",
				IsPathwaysJob:          true,
			},
			wantErr: "conflicts with built-in Pathways mount \"/tmp\"",
		},
		{
			name: "mtc ramdisk under pathways /tmp/sidecar mount with colocated sidecar",
			job: orchestrator.JobDefinition{
				WorkloadName:           "mtc-fast-fail",
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/tmp/sidecar/ckpt",
				IsPathwaysJob:          true,
				Pathways:               orchestrator.PathwaysJobDefinition{ColocatedPythonSidecarImage: "sidecar:latest"},
			},
			wantErr: "conflicts with built-in Pathways mount \"/tmp/sidecar\"",
		},
		{
			name: "mtc ramdisk conflicts with user mount",
			job: orchestrator.JobDefinition{
				WorkloadName:           "mtc-fast-fail",
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/mnt/data",
				RawMounts:              []string{"gs://my-bucket;/mnt/data;rw"},
			},
			wantErr: "conflicts with duplicate mount destination in --mount flag",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockExec := NewMockExecutor(map[string][]shell.CommandResult{})
			orc := newTestGKEOrchestrator(mockExec)
			err := orc.SubmitJob(tt.job)
			if err == nil {
				t.Fatalf("SubmitJob() expected error containing %q, got nil", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("SubmitJob() error = %v, want substring %q", err, tt.wantErr)
			}
			if len(mockExec.calls) > 0 {
				t.Errorf("SubmitJob() executed external commands before failing fast: %v", mockExec.calls)
			}
		})
	}
}

func TestCheckJobSetWarningEvents_IncludesPodSchedulingEvents(t *testing.T) {
	const jobSetEventsCmd = "kubectl get events -n default --field-selector=involvedObject.name=pw-job,involvedObject.kind=JobSet,type=Warning --request-timeout=10s --no-headers"
	const jobPodsCmd = "kubectl get pods -n default -l jobset.sigs.k8s.io/jobset-name=pw-job -o name"
	const podEventsCmd = "kubectl get events -n default --field-selector=involvedObject.kind=Pod --request-timeout=10s --no-headers"

	podEventsOutput := strings.Join([]string{
		"2m          Normal    Scheduled           pod/pw-job-worker-0-0-abc   Successfully assigned default/pw-job-worker-0-0-abc to node-1",
		"70s         Normal    Pulled              pod/pw-job-worker-0-0-abc   Pulled container image with no Warning reported",
		"90s         Warning   FailedScheduling    pod/pw-job-pathways-head-0-0-xyz   0/5 nodes are available: 5 Insufficient cpu.",
		"85s         Normal    NotTriggerScaleUp   pod/pw-job-pathways-head-0-0-xyz   pod didn't trigger scale-up: 1 max node group size reached",
		"80s         Warning   FailedScheduling    pod/other-pw-job-0-0-def   0/5 nodes are available",
		"75s         Warning   FailedScheduling    pod/pw-job-2-worker-0-0-abc   0/5 nodes are available",
	}, "\n")

	mockExec := NewMockExecutor(map[string][]shell.CommandResult{
		jobSetEventsCmd: {{ExitCode: 0, Stdout: ""}},
		jobPodsCmd:      {{ExitCode: 0, Stdout: "pod/pw-job-worker-0-0-abc\npod/pw-job-pathways-head-0-0-xyz\n"}},
		podEventsCmd:    {{ExitCode: 0, Stdout: podEventsOutput}},
	})
	orc := newTestGKEOrchestrator(mockExec)

	got := orc.checkJobSetWarningEvents("default", "pw-job")
	if !strings.Contains(got, "FailedScheduling") || !strings.Contains(got, "pw-job-pathways-head-0-0-xyz") {
		t.Errorf("expected FailedScheduling event for pw-job head pod, got:\n%s", got)
	}
	if !strings.Contains(got, "NotTriggerScaleUp") {
		t.Errorf("expected NotTriggerScaleUp event for pw-job head pod, got:\n%s", got)
	}
	if strings.Contains(got, "Successfully assigned") {
		t.Errorf("did not expect Normal Scheduled event in warning output, got:\n%s", got)
	}
	if strings.Contains(got, "Pulled container image") {
		t.Errorf("did not expect Normal event mentioning 'Warning' in message, got:\n%s", got)
	}
	if strings.Contains(got, "other-pw-job") {
		t.Errorf("did not expect events from unrelated job with matching suffix, got:\n%s", got)
	}
	if strings.Contains(got, "pw-job-2") {
		t.Errorf("did not expect events from unrelated job with matching prefix, got:\n%s", got)
	}
}

func TestFetchLogsWithRetry_SurfacesUnscheduledPodsAndEvents(t *testing.T) {
	oldInterval := logsRetryInterval
	logsRetryInterval = time.Millisecond
	defer func() { logsRetryInterval = oldInterval }()

	const selector = "jobset.sigs.k8s.io/jobset-name=pw-job"
	const logsCmd = "kubectl logs -n default -l " + selector + " --max-log-requests=10 --tail=-1"
	const unschedCmd = "kubectl get pods -n default -l " + selector + " -o jsonpath=" + unscheduledPodsJSONPath
	const podEventsCmd = "kubectl get events -n default --field-selector=involvedObject.kind=Pod --request-timeout=10s --no-headers"

	waiting := shell.CommandResult{ExitCode: 1, Stderr: `container "worker" in pod "pw-job-worker-0-0-abc" is waiting to start: PodInitializing`}
	timedOut := make([]shell.CommandResult, 12)
	for i := range timedOut {
		timedOut[i] = waiting
	}
	unschedResult := shell.CommandResult{
		ExitCode: 0,
		Stdout: "pw-job-worker-0-0-abc\tPending\tTrue\t\t\n" +
			"pw-job-pathways-head-0-0-xyz\tPending\tFalse\tUnschedulable\t0/4 nodes are available: 4 node(s) didn't match Pod's node affinity/selector.\n",
	}
	podEventResult := shell.CommandResult{
		ExitCode: 0,
		Stdout:   "60s Normal NotTriggerScaleUp pod/pw-job-pathways-head-0-0-xyz pod didn't trigger scale-up: 2 node(s) didn't match Pod's node affinity/selector\n",
	}

	mockExec := NewMockExecutor(map[string][]shell.CommandResult{
		logsCmd:      timedOut,
		unschedCmd:   {unschedResult, unschedResult},
		podEventsCmd: {podEventResult, podEventResult, podEventResult},
	})
	orc := newTestGKEOrchestrator(mockExec)

	_, err := orc.fetchLogsWithRetryForWorkload("default", "pw-job", selector, false, 0, -1, false)
	if err == nil {
		t.Fatal("expected fetchLogsWithRetry to return timeout error, got nil")
	}
	for _, want := range []string{
		"unscheduled pods:",
		"pw-job-pathways-head-0-0-xyz (Unschedulable: 0/4 nodes are available",
		"NotTriggerScaleUp",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("expected error to contain %q, got:\n%v", want, err)
		}
	}
	if n := strings.Count(err.Error(), "NotTriggerScaleUp"); n != 1 {
		t.Errorf("want NotTriggerScaleUp once in the timeout error, got %d:\n%v", n, err)
	}
}

func TestGetJobLogs_EmptyLogsSurfacesUnscheduledPods(t *testing.T) {
	const selector = "jobset.sigs.k8s.io/jobset-name=stuck-pod-test"
	podsQuery := "kubectl get pods -n default -l " + selector + " -o jsonpath=" + podContainersJSONPath
	jobSetQuery := "kubectl get jobsets.jobset.x-k8s.io stuck-pod-test -n default -o jsonpath=" + jobSetInfoJSONPath
	logsCmd := "kubectl logs -n default -l " + selector + " --all-containers --max-log-requests=10 --tail=-1"
	unschedCmd := "kubectl get pods -n default -l " + selector + " -o jsonpath=" + unscheduledPodsJSONPath
	podEventsCmd := "kubectl get events -n default --field-selector=involvedObject.kind=Pod --request-timeout=10s --no-headers"

	mockExec := NewMockExecutor(map[string][]shell.CommandResult{
		"gcloud container clusters get-credentials test-cluster --location us-central1-a --project test-project": {{ExitCode: 0}},
		"gcloud container clusters describe": {{ExitCode: 0, Stdout: "description"}},
		podsQuery:                            {{ExitCode: 0, Stdout: "main\n"}},
		jobSetQuery:                          {{ExitCode: 0, Stdout: "\tFalse\tmain-job\n1 1\n"}},
		logsCmd:                              {{ExitCode: 0, Stdout: ""}},
		unschedCmd: {
			{
				ExitCode: 0,
				Stdout:   "stuck-pod-test-main-job-0-0-f9lv8\tPending\tFalse\tUnschedulable\t0/1 nodes are available: 1 node(s) didn't match Pod's node affinity/selector.\n",
			},
		},
		podEventsCmd: {
			{
				ExitCode: 0,
				Stdout:   "2m51s Warning FailedScheduling pod/stuck-pod-test-main-job-0-0-f9lv8 0/1 nodes are available\n3m9s Normal NotTriggerScaleUp pod/stuck-pod-test-main-job-0-0-f9lv8 Pod didn't trigger scale-up\n",
			},
		},
	})
	orc := newTestGKEOrchestrator(mockExec)

	got, err := orc.GetJobLogs("stuck-pod-test", orchestrator.LogsOptions{
		ClusterName:     "test-cluster",
		ClusterLocation: "us-central1-a",
		ProjectID:       "test-project",
	})
	if err != nil {
		t.Fatalf("GetJobLogs() unexpected error: %v", err)
	}
	for _, want := range []string{
		"Job pods are waiting to be scheduled (no container logs available yet):",
		"stuck-pod-test-main-job-0-0-f9lv8 (Unschedulable: 0/1 nodes are available",
		"FailedScheduling",
		"NotTriggerScaleUp",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("GetJobLogs() = %q, want substring %q", got, want)
		}
	}
}

func TestGetJobLogs_MainOnlySurfacesUnscheduledWorkerPods(t *testing.T) {
	const jobsetSel = "jobset.sigs.k8s.io/jobset-name=pw-job"
	const headSel = jobsetSel + ",jobset.sigs.k8s.io/replicatedjob-name=pathways-head,jobset.sigs.k8s.io/job-index=0,batch.kubernetes.io/job-completion-index=0"
	podsQuery := "kubectl get pods -n default -l " + jobsetSel + " -o jsonpath=" + podContainersJSONPath
	jobSetQuery := "kubectl get jobsets.jobset.x-k8s.io pw-job -n default -o jsonpath=" + jobSetInfoJSONPath
	logsCmd := "kubectl logs -n default -l " + headSel + " --max-log-requests=10 --tail=-1"
	unschedCmd := "kubectl get pods -n default -l " + jobsetSel + " -o jsonpath=" + unscheduledPodsJSONPath
	podEventsCmd := "kubectl get events -n default --field-selector=involvedObject.kind=Pod --request-timeout=10s --no-headers"

	mockExec := NewMockExecutor(map[string][]shell.CommandResult{
		"gcloud container clusters get-credentials test-cluster --location us-central1-a --project test-project": {{ExitCode: 0}},
		"gcloud container clusters describe": {{ExitCode: 0, Stdout: "description"}},
		// >5 pods automatically narrows log selector to pathways-head rank 0.
		podsQuery:   {{ExitCode: 0, Stdout: "pathways-head\n" + strings.Repeat("worker\n", 5)}},
		jobSetQuery: {{ExitCode: 0, Stdout: "\tFalse\tpathways-head\n1 1\n1 5\n"}},
		logsCmd:     {{ExitCode: 0, Stdout: ""}},
		unschedCmd: {
			{
				ExitCode: 0,
				Stdout: "pw-job-pathways-head-0-0-abc\tRunning\tTrue\t\t\n" +
					"pw-job-worker-0-0-xyz\tPending\tFalse\tUnschedulable\t0/2 nodes are available: 2 Insufficient google.com/tpu.\n",
			},
		},
		podEventsCmd: {
			{
				ExitCode: 0,
				Stdout:   "30s Warning FailedScheduling pod/pw-job-worker-0-0-xyz 0/2 nodes are available: 2 Insufficient google.com/tpu.\n",
			},
		},
	})
	orc := newTestGKEOrchestrator(mockExec)

	got, err := orc.GetJobLogs("pw-job", orchestrator.LogsOptions{
		ClusterName:     "test-cluster",
		ClusterLocation: "us-central1-a",
		ProjectID:       "test-project",
	})
	if err != nil {
		t.Fatalf("GetJobLogs() unexpected error: %v", err)
	}
	for _, want := range []string{
		"Job pods are waiting to be scheduled (no container logs available yet):",
		"pw-job-worker-0-0-xyz (Unschedulable: 0/2 nodes are available",
		"FailedScheduling",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("GetJobLogs() = %q, want substring %q", got, want)
		}
	}
	if strings.Contains(got, "pw-job-pathways-head-0-0-abc") {
		t.Errorf("did not expect scheduled head pod in unscheduled output, got: %q", got)
	}
	mockExec.assertAllKubectlPinned(t, "gke_test-project_us-central1-a_test-cluster")
}

func TestGetJobLogs_FollowEmptyProbeChecksUnscheduledPods(t *testing.T) {
	const selector = "jobset.sigs.k8s.io/jobset-name=stuck-pod-test"
	podsQuery := "kubectl get pods -n default -l " + selector + " -o jsonpath=" + podContainersJSONPath
	jobSetQuery := "kubectl get jobsets.jobset.x-k8s.io stuck-pod-test -n default -o jsonpath=" + jobSetInfoJSONPath
	probeCmd := "kubectl logs -n default -l " + selector + " --all-containers --max-log-requests=10 --tail=1"
	streamCmd := "kubectl logs -n default -l " + selector + " --all-containers -f --max-log-requests=10 --tail=-1"
	unschedCmd := "kubectl get pods -n default -l " + selector + " -o jsonpath=" + unscheduledPodsJSONPath
	podEventsCmd := "kubectl get events -n default --field-selector=involvedObject.kind=Pod --request-timeout=10s --no-headers"

	mockExec := NewMockExecutor(map[string][]shell.CommandResult{
		"gcloud container clusters get-credentials test-cluster --location us-central1-a --project test-project": {{ExitCode: 0}},
		"gcloud container clusters describe": {{ExitCode: 0, Stdout: "description"}},
		podsQuery:                            {{ExitCode: 0, Stdout: "main\n"}, {ExitCode: 0, Stdout: "main\n"}},
		jobSetQuery:                          {{ExitCode: 0, Stdout: "\tFalse\tmain-job\n1 1\n"}},
		probeCmd:                             {{ExitCode: 0, Stdout: ""}},
		unschedCmd: {
			{
				ExitCode: 0,
				Stdout:   "stuck-pod-test-main-job-0-0-f9lv8\tPending\tFalse\tUnschedulable\t0/1 nodes are available.\n",
			},
		},
		podEventsCmd: {
			{
				ExitCode: 0,
				Stdout:   "30s Warning FailedScheduling pod/stuck-pod-test-main-job-0-0-f9lv8 0/1 nodes are available\n",
			},
		},
	})
	orc := newTestGKEOrchestrator(mockExec)

	if _, err := orc.GetJobLogs("stuck-pod-test", orchestrator.LogsOptions{
		ClusterName:     "test-cluster",
		ClusterLocation: "us-central1-a",
		ProjectID:       "test-project",
		Follow:          true,
	}); err != nil {
		t.Fatalf("GetJobLogs() unexpected error: %v", err)
	}
	if mockExec.callCount[unschedCmd] != 1 {
		t.Errorf("expected unscheduled pods query to run once, got %d", mockExec.callCount[unschedCmd])
	}
	if mockExec.callCount[podEventsCmd] != 1 {
		t.Errorf("expected pod events query to run once for unscheduled pod, got %d", mockExec.callCount[podEventsCmd])
	}
	if len(mockExec.streamCalls) != 1 || mockExec.streamCalls[0] != streamCmd {
		t.Errorf("streamCalls = %q, want [%q]", mockExec.streamCalls, streamCmd)
	}
	mockExec.assertAllKubectlPinned(t, "gke_test-project_us-central1-a_test-cluster")
}

func TestSubmitJob_TelemetryAndTemplateFastFailBeforeImageBuild(t *testing.T) {
	setupMockMachineConfig(t)
	badSyntaxDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(badSyntaxDir, "jobset.tmpl"), []byte("{{ .Unclosed"), 0644); err != nil {
		t.Fatal(err)
	}
	badPathwaysDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(badPathwaysDir, "pathways_jobset.tmpl"), []byte("{{ .Unclosed"), 0644); err != nil {
		t.Fatal(err)
	}
	// Only base.tmpl is overridden, so preflight passes and the flow proceeds to the first external command.
	validBaseDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(validBaseDir, "base.tmpl"), []byte("{{- define \"workload_labels\" -}}\nteam: platform\n{{- end -}}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	// ImageName (not BaseImage) so no image build is attempted; the mock executor stops the flow after preflight.
	newJob := func(name, customDir string, pathways bool) orchestrator.JobDefinition {
		job := orchestrator.JobDefinition{
			WorkloadName:           name,
			ProjectID:              "proj",
			ImageName:              "img",
			GkeCustomTemplatesPath: customDir,
			IsPathwaysJob:          pathways,
		}
		if pathways {
			job.Pathways = orchestrator.PathwaysJobDefinition{GCSLocation: "gs://bkt", HeadNodePool: "head-np"}
		}
		return job
	}

	for _, tc := range []struct {
		name          string
		job           orchestrator.JobDefinition
		wantErr       string
		wantPastLocal bool
	}{
		{
			name:    "missing custom template directory",
			job:     newJob("tmpl-missing", filepath.Join(badSyntaxDir, "missing-dir"), false),
			wantErr: "--gke-custom-templates-path",
		},
		{
			name:    "malformed custom jobset template",
			job:     newJob("tmpl-syntax", badSyntaxDir, false),
			wantErr: "unclosed action",
		},
		{
			name:    "malformed custom pathways template reaches the Pathways preflight",
			job:     newJob("tmpl-pw-syntax", badPathwaysDir, true),
			wantErr: "unclosed action",
		},
		{
			name:          "malformed jobset template is not parsed for Pathways jobs",
			job:           newJob("tmpl-pw-ok", badSyntaxDir, true),
			wantPastLocal: true,
		},
		{
			name:          "valid base.tmpl-only override proceeds past preflight",
			job:           newJob("tmpl-valid", validBaseDir, false),
			wantPastLocal: true,
		},
		{
			name: "custom telemetry port on GKE without collector image",
			job: func() orchestrator.JobDefinition {
				job := newJob("port-without-sidecar", "", false)
				job.ComputeType = "v6e-4"
				job.MLDiagnosticsEnabled = true
				job.MLDiagnosticsTelemetryPort = 9095
				return job
			}(),
			wantErr: "--ml-diagnostics-telemetry-port is only supported when injecting",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GCLUSTER_TELEMETRY_IMAGE", "")
			mockExec := NewMockExecutor(map[string][]shell.CommandResult{})
			orc := newTestGKEOrchestrator(mockExec)
			err := orc.SubmitJob(tc.job)
			if err == nil {
				t.Fatal("SubmitJob() succeeded against an empty mock executor, want error")
			}
			if tc.wantPastLocal {
				if len(mockExec.calls) == 0 {
					t.Fatalf("SubmitJob() failed before reaching any external command: %v", err)
				}
				return
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("got err = %v, want substring %q", err, tc.wantErr)
			}
			if len(mockExec.calls) > 0 {
				t.Errorf("SubmitJob() executed external commands before local fast-fail: %v", mockExec.calls)
			}
		})
	}

	t.Run("rejects telemetry sidecar on GPU before Crane image build", func(t *testing.T) {
		mockExec := NewMockExecutor(map[string][]shell.CommandResult{
			"gcloud container clusters describe": {
				{ExitCode: 0, Stdout: `{"locations":["us-central1-a"],"nodePools":[{"name":"gpu-pool","initialNodeCount":1,"config":{"machineType":"g2-standard-48","accelerators":[{"acceleratorCount":4,"acceleratorType":"nvidia-l4"}]}}]}`},
			},
			"gcloud container clusters get-credentials": {
				{ExitCode: 0},
			},
			"gcloud compute machine-types describe": {
				{ExitCode: 0, Stdout: `{"guestCpus": 48, "memoryMb": 196608, "accelerators": [{"guestAcceleratorCount": 4, "guestAcceleratorType": "nvidia-l4"}]}`},
			},
		})
		orc := newTestGKEOrchestrator(mockExec)
		orc.kubeClient = testHealthyAddonsKubeClient("default")
		err := orc.SubmitJob(orchestrator.JobDefinition{
			WorkloadName:         "gpu-telem-fast-fail",
			ProjectID:            "test-project",
			ClusterName:          "test-cluster",
			ClusterLocation:      "us-central1-a",
			GKENamespace:         "default",
			ComputeType:          "g2-standard-48",
			BaseImage:            "python:3.11-slim",
			BuildContext:         filepath.Join(t.TempDir(), "missing-build-ctx"),
			CommandToRun:         "python3 train.py",
			DryRunManifest:       filepath.Join(t.TempDir(), "out.yaml"),
			MLDiagnosticsEnabled: true,
			MLDiagnosticsImage:   "registry.local/ai-telemetry-collector:v1",
		})
		if err == nil || !strings.Contains(err.Error(), "only supported for TPU workloads") {
			t.Fatalf("got err = %v, want non-TPU telemetry error before Crane build", err)
		}
	})
}

func TestSubmitJob_ClusterMountsResetCacheAndFailFastBeforePinTelemetry(t *testing.T) {
	setupMockMachineConfig(t)
	tpuCap := `{"guestCpus": 112, "memoryMb": 196608, "accelerators": [{"guestAcceleratorCount": 4, "guestAcceleratorType": "tpu-v6e-slice"}]}`
	mockExec := NewMockExecutor(map[string][]shell.CommandResult{
		"gcloud container clusters describe": {
			{ExitCode: 0, Stdout: `{"locations":["us-central1-a"],"nodePools":[{"name":"tpu-pool","initialNodeCount":2,"config":{"machineType":"ct6e-standard-4t"}}]}`},
		},
		"gcloud container clusters get-credentials": {{ExitCode: 0}},
		"gcloud compute machine-types list":         {{ExitCode: 0, Stdout: `[{"name":"ct6e-standard-4t"}]`}},
		"gcloud compute machine-types describe":     {{ExitCode: 0, Stdout: tpuCap}, {ExitCode: 0, Stdout: tpuCap}, {ExitCode: 0, Stdout: tpuCap}},
	})
	orc := newTestGKEOrchestrator(mockExec)
	kc := testHealthyAddonsKubeClient("default")
	kc.Objects["localqueues"] = []unstructured.Unstructured{testLocalQueueObject("default", "lq-default", "cq-default")}
	kc.Objects["nodes"] = []unstructured.Unstructured{testTPUNodeObject("tpu-node-0", "tpu-v6e-slice", "2x4")}
	kc.Objects["persistentvolumeclaims"] = []unstructured.Unstructured{
		testUnstructuredFromJSON(t, `{"metadata":{"name":"train-pvc","namespace":"default"},"spec":{"volumeName":"pv-rwo","accessModes":["ReadWriteOnce"]},"status":{"accessModes":["ReadWriteOnce"]}}`),
	}
	orc.kubeClient = kc
	var dynListCalls int
	orc.dynClient = &mockDynamicClient{
		listFunc: func(_ context.Context, _ metav1.ListOptions) (*unstructured.UnstructuredList, error) {
			dynListCalls++
			return &unstructured.UnstructuredList{}, nil
		},
	}
	orc.inspectedPVCs = map[string]pvcInspectResult{"default/stale": {volumeName: "old"}}
	orc.nfsAuthChecked = true

	// NodesPerSlice starts at 1; resolveHardwareRequirements derives NodesPerSlice=2
	// for v6e-8/2x4 on ct6e-standard-4t before ValidateClusterMounts rejects RWO.
	err := orc.SubmitJob(orchestrator.JobDefinition{
		WorkloadName:    "rwo-fast-fail",
		ProjectID:       "test-project",
		ClusterName:     "test-cluster",
		ClusterLocation: "us-central1-a",
		GKENamespace:    " default ",
		ComputeType:     "v6e-8",
		Topology:        "2x4",
		NumSlices:       1,
		NodesPerSlice:   1,
		BaseImage:       "python:3.11-slim",
		BuildContext:    filepath.Join(t.TempDir(), "missing-build-ctx"),
		CommandToRun:    "python3 train.py",
		RawMounts:       []string{"train-pvc;/data"},
	})
	if err == nil || !strings.Contains(err.Error(), "Multi-Attach") {
		t.Fatalf("SubmitJob() = %v, want Multi-Attach error after resolveHardwareRequirements and before pinTelemetryAndValidate", err)
	}
	if orc.namespace != "default" {
		t.Errorf("SubmitJob() stored untrimmed namespace %q, want %q", orc.namespace, "default")
	}
	if dynListCalls != 0 {
		t.Errorf("pinTelemetryAndValidate called dynamic List %d times before ValidateClusterMounts failed", dynListCalls)
	}
	if orc.nfsAuthChecked {
		t.Errorf("SubmitJob() did not reset nfsAuthChecked")
	}
	if _, stale := orc.inspectedPVCs["default/stale"]; stale {
		t.Errorf("SubmitJob() did not clear stale inspectedPVCs entry")
	}
	if got := orc.inspectedPVCs["default/train-pvc"].volumeName; got != "pv-rwo" {
		t.Errorf("inspectedPVCs[default/train-pvc].volumeName = %q, want pv-rwo", got)
	}
}

func TestSubmitJob_TPUTelemetryNodeCachePinning(t *testing.T) {
	newTPUSubmitOrc := func(t *testing.T, kc *MockKubeClient) *GKEOrchestrator {
		t.Helper()
		setupMockMachineConfig(t)
		t.Setenv("GCLUSTER_TELEMETRY_IMAGE", "")
		tpuCap := `{"guestCpus": 112, "memoryMb": 196608, "accelerators": [{"guestAcceleratorCount": 4, "guestAcceleratorType": "tpu-v6e-slice"}]}`
		mockExec := NewMockExecutor(map[string][]shell.CommandResult{
			"gcloud container clusters describe": {
				{ExitCode: 0, Stdout: `{"locations":["us-central1-a"],"nodePools":[{"name":"tpu-pool","initialNodeCount":1,"config":{"machineType":"tpu-v6e-slice"}}]}`},
			},
			"gcloud container clusters get-credentials": {{ExitCode: 0}},
			"gcloud compute machine-types list":         {{ExitCode: 0, Stdout: `[{"name":"tpu-v6e-slice"}]`}},
			"gcloud compute machine-types describe":     {{ExitCode: 0, Stdout: tpuCap}, {ExitCode: 0, Stdout: tpuCap}, {ExitCode: 0, Stdout: tpuCap}},
		})
		healthy := testHealthyAddonsKubeClient("default")
		if kc.Objects == nil {
			kc.Objects = map[string][]unstructured.Unstructured{}
		}
		for k, v := range healthy.Objects {
			if _, exists := kc.Objects[k]; !exists {
				kc.Objects[k] = v
			}
		}
		kc.Objects["resourceflavors"] = []unstructured.Unstructured{testResourceFlavorObject("rf-v6e-2x2", "tpu-v6e-slice", "2x2")}
		kc.FilterLabels = true
		orc := newTestGKEOrchestrator(mockExec)
		orc.kubeClient = kc
		return orc
	}

	t.Run("rejects missing TPU node collector cache before Crane image build", func(t *testing.T) {
		orc := newTPUSubmitOrc(t, &MockKubeClient{Namespace: "default"})
		err := orc.SubmitJob(orchestrator.JobDefinition{
			WorkloadName:         "tpu-telem-fast-fail",
			ClusterName:          "test-cluster",
			ClusterLocation:      "us-central1-a",
			GKENamespace:         "default",
			ComputeType:          "v6e-4",
			Topology:             "2x2",
			NumSlices:            1,
			BaseImage:            "python:3.11-slim",
			BuildContext:         filepath.Join(t.TempDir(), "missing-build-ctx"),
			CommandToRun:         "python3 train.py",
			DryRunManifest:       filepath.Join(t.TempDir(), "out.yaml"),
			MLDiagnosticsEnabled: true,
		})
		if err == nil || !strings.Contains(err.Error(), "no running TPU nodes") {
			t.Fatalf("got err = %v, want missing TPU node cache error before Crane build", err)
		}
	})

	t.Run("pins discovered TPU collector image once across SubmitJob", func(t *testing.T) {
		kc := &MockKubeClient{
			Namespace:  "default",
			ListCounts: map[string]int{},
			Objects: map[string][]unstructured.Unstructured{
				"nodes": {makeNodeWithImages("tpu-0", "4", []string{"registry.local/ai-telemetry-collector:v1.2.3"})},
			},
		}
		orc := newTPUSubmitOrc(t, kc)
		outPath := filepath.Join(t.TempDir(), "tpu-jobset.yaml")
		err := orc.SubmitJob(orchestrator.JobDefinition{
			WorkloadName:         "tpu-telem-pin",
			ClusterName:          "test-cluster",
			ClusterLocation:      "us-central1-a",
			GKENamespace:         "default",
			ComputeType:          "v6e-4",
			Topology:             "2x2",
			NumSlices:            1,
			ImageName:            "registry.local/jax:v1",
			CommandToRun:         "python3 train.py",
			DryRunManifest:       outPath,
			MLDiagnosticsEnabled: true,
		})
		if err != nil {
			t.Fatalf("SubmitJob() failed: %v", err)
		}
		if kc.ListCounts["nodes"] != 1 {
			t.Fatalf("nodes listed %d times across SubmitJob, want 1 (pinTelemetryAndValidate must pin MLDiagnosticsImage)", kc.ListCounts["nodes"])
		}
		raw, err := os.ReadFile(outPath)
		if err != nil {
			t.Fatal(err)
		}
		_, templates := parseStrictJobSetTemplates(t, string(raw))
		assertTelemetrySidecarSpec(t, "JobSet", templates["main-job"].Spec.Template.Spec.InitContainers, 8889, nil)
	})
}

type recordingNamespaceKubeClient struct {
	KubeClient
	t           *testing.T
	forbidCalls bool
	ns          string
	err         error
	gotCluster  string
	gotLocation string
	gotProject  string
}

func (r *recordingNamespaceKubeClient) GetCurrentNamespace(cluster, location, project string) (string, error) {
	if r.forbidCalls {
		r.t.Fatalf("GetCurrentNamespace must not be invoked")
	}
	r.gotCluster = cluster
	r.gotLocation = location
	r.gotProject = project
	return r.ns, r.err
}

func TestBuildContainerImage_NamespacePrecedenceAndPrebuiltHermeticity(t *testing.T) {
	t.Run("prebuilt ImageName never touches kubeconfig namespace resolution", func(t *testing.T) {
		orc := newTestGKEOrchestrator(NewMockExecutor(nil))
		orc.kubeClient = &recordingNamespaceKubeClient{t: t, forbidCalls: true}

		got, err := orc.BuildContainerImage(orchestrator.JobDefinition{
			WorkloadName: "prebuilt-job",
			ImageName:    "10.128.0.68:5000/ml/jax:v5p",
		})
		if err != nil || got != "10.128.0.68:5000/ml/jax:v5p" {
			t.Fatalf("BuildContainerImage(prebuilt) = (%q, %v), want prebuilt URI", got, err)
		}
	})

	t.Run("job.GKENamespace takes precedence without mutating g.namespace", func(t *testing.T) {
		t.Setenv("GCLUSTER_IMAGE_REPO", "")
		orc := newTestGKEOrchestrator(NewMockExecutor(nil))
		orc.namespace = "unchanged-orch-ns"
		orc.kubeClient = &recordingNamespaceKubeClient{t: t, forbidCalls: true}

		got, err := orc.BuildContainerImage(orchestrator.JobDefinition{
			WorkloadName:   "train-v5p",
			GKENamespace:   "explicit-flag-ns",
			BaseImage:      "10.128.0.68:5000/ml/jax:v5p",
			DryRunManifest: "/tmp/dry-run.yaml",
		})
		if err != nil || !strings.HasPrefix(got, "10.128.0.68:5000/library/gcluster/explicit-flag-ns/train-v5p:") {
			t.Fatalf("BuildContainerImage(explicit GKENamespace) = (%q, %v)", got, err)
		}
		if orc.namespace != "unchanged-orch-ns" {
			t.Fatalf("BuildContainerImage mutated orc.namespace = %q, want unchanged-orch-ns", orc.namespace)
		}
	})

	t.Run("dry-run falls back to default offline while live build fails fast on broken kubeconfig", func(t *testing.T) {
		t.Setenv("GCLUSTER_IMAGE_REPO", "")
		orc := newTestGKEOrchestrator(NewMockExecutor(nil))
		spy := &recordingNamespaceKubeClient{t: t, ns: "ctx-ns"}
		orc.kubeClient = spy

		got, err := orc.BuildContainerImage(orchestrator.JobDefinition{
			WorkloadName:    "train-v5p",
			ClusterName:     "clus-a",
			ClusterLocation: "us-central1-a",
			ProjectID:       "proj-a",
			BaseImage:       "10.128.0.68:5000/ml/jax:v5p",
			DryRunManifest:  "/tmp/dry-run.yaml",
		})
		if err != nil || !strings.HasPrefix(got, "10.128.0.68:5000/library/gcluster/ctx-ns/train-v5p:") {
			t.Fatalf("BuildContainerImage(ctx-ns) = (%q, %v)", got, err)
		}
		if spy.gotCluster != "clus-a" || spy.gotLocation != "us-central1-a" || spy.gotProject != "proj-a" {
			t.Fatalf("GetCurrentNamespace args = (%q, %q, %q), want (clus-a, us-central1-a, proj-a)", spy.gotCluster, spy.gotLocation, spy.gotProject)
		}
	})
}

func TestBuildContainerImage_OfflineDryRunFallbackAndLiveError(t *testing.T) {
	t.Setenv("GCLUSTER_IMAGE_REPO", "")

	orcDryOffline := newTestGKEOrchestrator(NewMockExecutor(nil))
	orcDryOffline.kubeClient = &recordingNamespaceKubeClient{t: t, err: fmt.Errorf("no kubeconfig")}
	got, err := orcDryOffline.BuildContainerImage(orchestrator.JobDefinition{
		WorkloadName:   "train-v5p",
		BaseImage:      "10.128.0.68:5000/ml/jax:v5p",
		DryRunManifest: "/tmp/dry-run.yaml",
	})
	if err != nil || !strings.HasPrefix(got, "10.128.0.68:5000/library/gcluster/default/train-v5p:") {
		t.Fatalf("BuildContainerImage(dry-run offline fallback) = (%q, %v), want default namespace URI", got, err)
	}

	orcLiveBroken := newTestGKEOrchestrator(NewMockExecutor(nil))
	orcLiveBroken.kubeClient = &recordingNamespaceKubeClient{t: t, err: fmt.Errorf("broken kubeconfig")}
	_, err = orcLiveBroken.BuildContainerImage(orchestrator.JobDefinition{
		WorkloadName: "train-v5p",
		BaseImage:    "10.128.0.68:5000/ml/jax:v5p",
		BuildContext: t.TempDir(),
	})
	if err == nil || !strings.Contains(err.Error(), "broken kubeconfig") {
		t.Fatalf("expected live Crane build to fail fast on broken kubeconfig, got: %v", err)
	}
}

type stubDynClient struct {
	dynamic.Interface
	id string
}

func makeTPUSliceK8sSubmitOrchestrator(t *testing.T, disableJobSet bool) (*GKEOrchestrator, *MockExecutor) {
	t.Helper()
	t.Cleanup(func() { shell.SetDefaultAirGapped(false) })
	responses := map[string][]shell.CommandResult{
		"kubectl get --raw /apis/" + k8s.TPUSliceAPIGroupVersion: {{ExitCode: 0, Stdout: "{}"}},
	}
	mockExec := NewMockExecutor(responses)
	orc := newTestGKEOrchestrator(mockExec)
	orc.mode = orchestrator.TypeK8s
	orc.kubeContext = "tpu-slice-ctx"
	orc.k8sCluster = "tpu-slice-cluster"
	orc.connectivity = &connectivityChecker{
		getenv: func(k string) string {
			if disableJobSet && k == disableJobSetEnvVar {
				return "1"
			}
			return ""
		},
	}
	orc.kubeClient = &MockKubeClient{
		Namespace: "ml-ns",
		Objects: map[string][]unstructured.Unstructured{
			"namespaces":                {testNamespaceObject("ml-ns")},
			"customresourcedefinitions": {testCRDObject("jobsets.jobset.x-k8s.io")},
			"endpointslices":            {testEndpointSliceObject("jobset-system", "jobset-webhook-service", true, "10.0.0.2")},
			"nodes": {
				{Object: map[string]interface{}{
					"metadata": map[string]interface{}{
						"name": "tpu-worker-0",
						"labels": map[string]interface{}{
							k8s.TPUSliceTypeLabel:     "tpu7x",
							k8s.TPUSliceTopologyLabel: "2x2x2",
							k8s.TPUSliceNameLabel:     "ready-2x2x2",
						},
					},
					"status": map[string]interface{}{
						"allocatable": map[string]interface{}{"cpu": "240", "memory": "1024Gi", "google.com/tpu": "4"},
						"conditions":  []interface{}{map[string]interface{}{"type": "Ready", "status": "True"}},
					},
				}},
				{Object: map[string]interface{}{
					"metadata": map[string]interface{}{
						"name": "tpu-worker-1",
						"labels": map[string]interface{}{
							k8s.TPUSliceTypeLabel:     "tpu7x",
							k8s.TPUSliceTopologyLabel: "2x2x2",
							k8s.TPUSliceNameLabel:     "ready-2x2x2",
						},
					},
					"status": map[string]interface{}{
						"allocatable": map[string]interface{}{"cpu": "240", "memory": "1024Gi", "google.com/tpu": "4"},
						"conditions":  []interface{}{map[string]interface{}{"type": "Ready", "status": "True"}},
					},
				}},
			},
			"slices": {
				{Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": "ready-2x2x2"},
					"spec":     map[string]interface{}{"type": "tpu7x", "topology": "2x2x2"},
					"status": map[string]interface{}{
						"conditions": []interface{}{
							map[string]interface{}{"type": "Ready", "status": "True", "reason": "SliceReady"},
						},
					},
				}},
			},
		},
	}
	return orc, mockExec
}

func assertZeroGCloudOrKueueSlicingCalls(t *testing.T, calls []string) {
	t.Helper()
	for _, call := range calls {
		if strings.HasPrefix(call, "gcloud") {
			t.Errorf("unexpected gcloud call in TypeK8s mode: %q", call)
		}
		if strings.Contains(call, "topologies.kueue.x-k8s.io") || strings.Contains(call, "resourceflavors.kueue.x-k8s.io") {
			t.Errorf("unexpected Kueue slicing lookup when Kueue is absent: %q", call)
		}
	}
}

func TestSubmitJob_TypeK8sTier2AndTier3DryRun(t *testing.T) {
	t.Run("tier2_jobset_static_reuse_without_kueue_or_gke_labels", func(t *testing.T) {
		orc, mockExec := makeTPUSliceK8sSubmitOrchestrator(t, false)
		outPath := filepath.Join(t.TempDir(), "tier2-static.yaml")
		err := orc.SubmitJob(orchestrator.JobDefinition{
			WorkloadName:   "tpu-tier2-static",
			ClusterName:    "tpu-slice-cluster",
			GKENamespace:   "ml-ns",
			Topology:       "2x2x2",
			ImageName:      "registry.local/jax:v1",
			CommandToRun:   "python3 train.py",
			NumSlices:      1,
			NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "ready-2x2x2"},
			DryRunManifest: outPath,
		})
		if err != nil {
			t.Fatalf("SubmitJob(TypeK8s Tier 2 static) err = %v", err)
		}
		assertZeroGCloudOrKueueSlicingCalls(t, mockExec.calls)
		assertTier2StaticTPUDryRunYAML(t, outPath)
	})

	t.Run("tier2_jobset_dynamic_slice_provisioning", func(t *testing.T) {
		orc, mockExec := makeTPUSliceK8sSubmitOrchestrator(t, false)
		outPath := filepath.Join(t.TempDir(), "tier2-dynamic.yaml")
		err := orc.SubmitJob(orchestrator.JobDefinition{
			WorkloadName:   "tpu-tier2",
			ClusterName:    "tpu-slice-cluster",
			GKENamespace:   "ml-ns",
			ComputeType:    "tpu7x",
			Topology:       "2x2x2",
			ImageName:      "registry.local/jax:v1",
			CommandToRun:   "python3 train.py",
			NumSlices:      1,
			DryRunManifest: outPath,
		})
		if err != nil {
			t.Fatalf("SubmitJob(TypeK8s Tier 2 dynamic) err = %v", err)
		}
		assertZeroGCloudOrKueueSlicingCalls(t, mockExec.calls)
		assertTier2TPUDryRunYAML(t, outPath)
	})

	t.Run("tier3_batch_job_reuses_ready_slice_and_renders_service_plus_job", func(t *testing.T) {
		orc, mockExec := makeTPUSliceK8sSubmitOrchestrator(t, true)
		outPath := filepath.Join(t.TempDir(), "tier3.yaml")
		err := orc.SubmitJob(orchestrator.JobDefinition{
			WorkloadName:   "tpu-tier3",
			ClusterName:    "tpu-slice-cluster",
			GKENamespace:   "ml-ns",
			ImageName:      "registry.local/jax:v1",
			CommandToRun:   "python3 train.py",
			NumSlices:      1,
			NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "ready-2x2x2"},
			DryRunManifest: outPath,
		})
		if err != nil {
			t.Fatalf("SubmitJob(TypeK8s Tier 3) err = %v", err)
		}
		assertZeroGCloudOrKueueSlicingCalls(t, mockExec.calls)
		assertTier3TPUDryRunYAML(t, outPath)
	})
}

func assertTier2StaticTPUDryRunYAML(t *testing.T, path string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	js := parseRenderedJobSet(t, string(raw))
	if js.Name != "tpu-tier2-static" {
		t.Fatalf("Tier 2 static JobSet name = %q, want tpu-tier2-static", js.Name)
	}
	if _, hasPrefix := js.Labels[k8s.TPUSlicePrefixLabel]; hasPrefix {
		t.Errorf("Tier 2 static reuse must omit %s: %v", k8s.TPUSlicePrefixLabel, js.Labels)
	}
	if got := js.Annotations["alpha.jobset.sigs.k8s.io/exclusive-topology"]; got != k8s.TPUSliceNameLabel {
		t.Errorf("Tier 2 multi-host static reuse exclusive-topology = %q, want %q", got, k8s.TPUSliceNameLabel)
	}
	podTmpl := js.Spec.ReplicatedJobs[0].Template.Spec.Template
	if podTmpl.Spec.NodeSelector[k8s.TPUSliceNameLabel] != "ready-2x2x2" {
		t.Errorf("Tier 2 static reuse nodeSelector = %v, want %s=ready-2x2x2", podTmpl.Spec.NodeSelector, k8s.TPUSliceNameLabel)
	}
	if podTmpl.Spec.SchedulerName != "" {
		t.Errorf("Tier 2 static reuse schedulerName = %q, want empty", podTmpl.Spec.SchedulerName)
	}
	if podTmpl.Labels[k8s.TPUSliceTypeLabel] != "tpu7x" || podTmpl.Labels[k8s.TPUSliceTopologyLabel] != "2x2x2" {
		t.Errorf("Tier 2 static reuse pod labels = %v, want type=tpu7x topology=2x2x2", podTmpl.Labels)
	}
	if len(podTmpl.Spec.Containers[0].Ports) == 0 || podTmpl.Spec.Containers[0].Ports[0].ContainerPort != 8471 {
		t.Errorf("Tier 2 static reuse missing containerPort 8471: %+v", podTmpl.Spec.Containers[0].Ports)
	}
}

func assertTier2TPUDryRunYAML(t *testing.T, path string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	docs, err := splitYAMLDocuments(string(raw))
	if err != nil || len(docs) != 1 {
		t.Fatalf("Tier 2 splitYAMLDocuments len=%d err=%v, want 1 JobSet", len(docs), err)
	}
	js := parseRenderedJobSet(t, docs[0])
	if js.Kind != "JobSet" || js.Name != "tpu-tier2" {
		t.Fatalf("Tier 2 object = (%s/%s), want JobSet/tpu-tier2", js.Kind, js.Name)
	}
	if _, hasQueue := js.Labels["kueue.x-k8s.io/queue-name"]; hasQueue {
		t.Errorf("Tier 2 JobSet must omit queue label: %v", js.Labels)
	}
	if js.Labels[k8s.TPUSlicePrefixLabel] != "tpu-tier2" {
		t.Errorf("Tier 2 dynamic JobSet metadata.labels = %v, want %s=tpu-tier2", js.Labels, k8s.TPUSlicePrefixLabel)
	}
	podTmpl := js.Spec.ReplicatedJobs[0].Template.Spec.Template
	if podTmpl.Spec.SchedulerName != k8s.TPUSliceSchedulerName {
		t.Errorf("Tier 2 dynamic schedulerName = %q, want %q", podTmpl.Spec.SchedulerName, k8s.TPUSliceSchedulerName)
	}
	manifest := string(raw)
	for _, want := range []string{
		"google.com/tpu: \"4\"",
		"parallelism: 2",
		"completions: 2",
		"tpu.google.com/slice-prefix: tpu-tier2",
		"tpu.google.com/type: tpu7x",
		"tpu.google.com/topology: 2x2x2",
		"schedulerName: slice-scheduler",
		"containerPort: 8471",
	} {
		if !strings.Contains(manifest, want) {
			t.Errorf("Tier 2 manifest missing %q:\n%s", want, manifest)
		}
	}
	for _, forbid := range []string{
		"cloud.google.com/gke-nodepool",
		"cloud.google.com/gke-tpu-accelerator",
		"cloud.google.com/gke-tpu-topology",
		"tpu.google.com/slice-name",
		"ready-2x2x2",
	} {
		if strings.Contains(manifest, forbid) {
			t.Errorf("Tier 2 manifest must omit %q:\n%s", forbid, manifest)
		}
	}
}

func assertTier3TPUDryRunYAML(t *testing.T, path string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	docs, err := splitYAMLDocuments(string(raw))
	if err != nil || len(docs) != 2 {
		t.Fatalf("Tier 3 splitYAMLDocuments len=%d err=%v, want 2 (Service + Job)", len(docs), err)
	}
	assertHeadlessServiceYAML(t, docs[0], "tpu-tier3")
	var job batchv1.Job
	if err := k8syaml.Unmarshal([]byte(docs[1]), &job); err != nil {
		t.Fatalf("unmarshal Tier 3 Job: %v", err)
	}
	if job.Kind != "Job" || job.Name != "tpu-tier3" || job.Spec.Template.Spec.Subdomain != "tpu-tier3" {
		t.Errorf("unexpected Tier 3 Job: %+v", job)
	}
	if job.Spec.Template.Spec.NodeSelector[k8s.TPUSliceNameLabel] != "ready-2x2x2" {
		t.Errorf("Tier 3 Job nodeSelector = %v, want %s=ready-2x2x2", job.Spec.Template.Spec.NodeSelector, k8s.TPUSliceNameLabel)
	}
	assertTier3TPUPodLabelsAndPort(t, job)
	tpuQty := job.Spec.Template.Spec.Containers[0].Resources.Limits[corev1.ResourceName("google.com/tpu")]
	if tpuQty.String() != "4" {
		t.Errorf("Tier 3 Job TPU limit = %q, want 4", tpuQty.String())
	}
}

func assertTier3TPUPodLabelsAndPort(t *testing.T, job batchv1.Job) {
	t.Helper()
	labels := job.Spec.Template.Labels
	if labels[k8s.TPUSliceTypeLabel] != "tpu7x" || labels[k8s.TPUSliceTopologyLabel] != "2x2x2" {
		t.Errorf("Tier 3 Job pod labels = %v, want type=tpu7x topology=2x2x2", labels)
	}
	if _, hasName := labels[k8s.TPUSliceNameLabel]; hasName {
		t.Errorf("Tier 3 static reuse Job pod labels must omit %s: %v", k8s.TPUSliceNameLabel, labels)
	}
	ports := job.Spec.Template.Spec.Containers[0].Ports
	if len(ports) == 0 || ports[0].ContainerPort != 8471 {
		t.Errorf("Tier 3 Job container ports = %+v, want containerPort 8471", ports)
	}
}

func TestSubmitJob_TypeK8sExplicitModeRBACRequirements(t *testing.T) {
	t.Cleanup(func() { shell.SetDefaultAirGapped(false) })
	newExplicitOrc := func() (*GKEOrchestrator, *MockExecutor) {
		mockExec := NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get --raw /apis/" + k8s.TPUSliceAPIGroupVersion: {{ExitCode: 0, Stdout: "{}"}},
		})
		orc := newTestGKEOrchestrator(mockExec)
		orc.mode = orchestrator.TypeK8s
		orc.kubeContext = "explicit-ctx"
		orc.k8sCluster = "explicit-cluster"
		orc.kubeClient = &MockKubeClient{
			Namespace: "ml-ns",
			Objects: map[string][]unstructured.Unstructured{
				"namespaces":                {testNamespaceObject("ml-ns")},
				"customresourcedefinitions": {testCRDObject(jobSetCRDName)},
				"endpointslices":            {testEndpointSliceObject(jobSetNamespace, jobSetWebhookServiceName, true, "10.0.0.2")},
			},
			FilterLabels: true,
			ListErrs: map[string]error{
				"nodes":          apierrors.NewForbidden(schema.GroupResource{Resource: "nodes"}, "", errors.New("denied")),
				"slices":         apierrors.NewForbidden(schema.GroupResource{Resource: "slices"}, "", errors.New("denied")),
				"partitiontrees": apierrors.NewForbidden(schema.GroupResource{Resource: "partitiontrees"}, "", errors.New("denied")),
			},
		}
		return orc, mockExec
	}

	t.Run("missing_compute_type_names_rbac_cause", func(t *testing.T) {
		orc, _ := newExplicitOrc()
		err := orc.SubmitJob(orchestrator.JobDefinition{
			WorkloadName:   "explicit-no-ct",
			ClusterName:    "explicit-cluster",
			GKENamespace:   "ml-ns",
			ImageName:      "registry.local/jax:v1",
			CommandToRun:   "echo hi",
			NumSlices:      1,
			DryRunManifest: filepath.Join(t.TempDir(), "out.yaml"),
		})
		if err == nil || !strings.Contains(err.Error(), "--compute-type") || !strings.Contains(err.Error(), "403 Forbidden") {
			t.Fatalf("SubmitJob(ExplicitMode no compute-type) err = %v, want RBAC --compute-type error", err)
		}
	})

	t.Run("tpu_missing_topology_names_rbac_cause", func(t *testing.T) {
		orc, _ := newExplicitOrc()
		err := orc.SubmitJob(orchestrator.JobDefinition{
			WorkloadName:   "explicit-no-topo",
			ClusterName:    "explicit-cluster",
			GKENamespace:   "ml-ns",
			ComputeType:    "tpu7x",
			NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "precreated-slice"},
			ImageName:      "registry.local/jax:v1",
			CommandToRun:   "echo hi",
			NumSlices:      1,
			DryRunManifest: filepath.Join(t.TempDir(), "out.yaml"),
		})
		if err == nil || !strings.Contains(err.Error(), "--topology") || !strings.Contains(err.Error(), "403 Forbidden") {
			t.Fatalf("SubmitJob(ExplicitMode no topology) err = %v, want RBAC --topology error", err)
		}
	})

	t.Run("explicit_flags_succeed_with_zero_gcloud_and_dry_run_skips_priority_probe", func(t *testing.T) {
		orc, mockExec := newExplicitOrc()
		outPath := filepath.Join(t.TempDir(), "explicit.yaml")
		err := orc.SubmitJob(orchestrator.JobDefinition{
			WorkloadName:      "explicit-ok",
			ClusterName:       "explicit-cluster",
			GKENamespace:      "ml-ns",
			ComputeType:       "tpu7x",
			Topology:          "2x2x2",
			PriorityClassName: "custom-priority",
			NodeConstraint:    map[string]string{k8s.TPUSliceNameLabel: "precreated-slice"},
			ImageName:         "registry.local/jax:v1",
			CommandToRun:      "echo hi",
			NumSlices:         1,
			DryRunManifest:    outPath,
		})
		if err != nil {
			t.Fatalf("SubmitJob(ExplicitMode with flags) err = %v", err)
		}
		assertZeroGCloudOrKueueSlicingCalls(t, mockExec.calls)
		for _, call := range mockExec.calls {
			if strings.Contains(call, "get priorityclass") {
				t.Errorf("--dry-run-out must not probe PriorityClass via kubectl; got call %q", call)
			}
		}
	})

	t.Run("explicit_mode_unnamed_tpu_slice_provisions_dynamically", func(t *testing.T) {
		orc, _ := newExplicitOrc()
		outPath := filepath.Join(t.TempDir(), "explicit-unnamed.yaml")
		err := orc.SubmitJob(orchestrator.JobDefinition{
			WorkloadName:   "explicit-unnamed",
			ClusterName:    "explicit-cluster",
			GKENamespace:   "ml-ns",
			ComputeType:    "tpu7x",
			Topology:       "2x2x2",
			ImageName:      "registry.local/jax:v1",
			CommandToRun:   "echo hi",
			NumSlices:      1,
			DryRunManifest: outPath,
		})
		if err != nil {
			t.Fatalf("SubmitJob(ExplicitMode unnamed tpu-slice) err = %v, want nil", err)
		}
		assertExplicitDynamicTPUSliceYAML(t, outPath)
	})
}

func assertExplicitDynamicTPUSliceYAML(t *testing.T, outPath string) {
	t.Helper()
	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	js := parseRenderedJobSet(t, string(raw))
	if js.Labels[k8s.TPUSlicePrefixLabel] != "explicit-unnamed" {
		t.Errorf("ExplicitMode dynamic JobSet labels = %v, want %s=explicit-unnamed", js.Labels, k8s.TPUSlicePrefixLabel)
	}
	podTmpl := js.Spec.ReplicatedJobs[0].Template.Spec.Template
	if podTmpl.Spec.SchedulerName != k8s.TPUSliceSchedulerName {
		t.Errorf("ExplicitMode dynamic schedulerName = %q, want %q", podTmpl.Spec.SchedulerName, k8s.TPUSliceSchedulerName)
	}
	if podTmpl.Labels[k8s.TPUSliceTypeLabel] != "tpu7x" || podTmpl.Labels[k8s.TPUSliceTopologyLabel] != "2x2x2" {
		t.Errorf("ExplicitMode dynamic pod labels = %v, want type=tpu7x topology=2x2x2", podTmpl.Labels)
	}
}

type versionTrackingDynamicClient struct {
	dynamic.Interface
	listByGVR   func(gvr schema.GroupVersionResource, ns string, opts metav1.ListOptions) (*unstructured.UnstructuredList, error)
	getByGVR    func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error)
	patchByGVR  func(gvr schema.GroupVersionResource, ns, name string, pt types.PatchType, data []byte) (*unstructured.Unstructured, error)
	deleteByGVR func(gvr schema.GroupVersionResource, ns, name string, opts metav1.DeleteOptions) error
}

func (c *versionTrackingDynamicClient) Resource(gvr schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	return &versionTrackingNSResource{client: c, gvr: gvr}
}

type versionTrackingNSResource struct {
	dynamic.NamespaceableResourceInterface
	client *versionTrackingDynamicClient
	gvr    schema.GroupVersionResource
	ns     string
}

func (r *versionTrackingNSResource) Namespace(ns string) dynamic.ResourceInterface {
	return &versionTrackingNSResource{client: r.client, gvr: r.gvr, ns: ns}
}

func (r *versionTrackingNSResource) List(_ context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
	if r.client.listByGVR != nil {
		return r.client.listByGVR(r.gvr, r.ns, opts)
	}
	return &unstructured.UnstructuredList{}, nil
}

func (r *versionTrackingNSResource) Get(_ context.Context, name string, _ metav1.GetOptions, _ ...string) (*unstructured.Unstructured, error) {
	if r.client.getByGVR != nil {
		return r.client.getByGVR(r.gvr, r.ns, name)
	}
	return nil, apierrors.NewNotFound(r.gvr.GroupResource(), name)
}

func (r *versionTrackingNSResource) Patch(_ context.Context, name string, pt types.PatchType, data []byte, _ metav1.PatchOptions, _ ...string) (*unstructured.Unstructured, error) {
	if r.client.patchByGVR != nil {
		return r.client.patchByGVR(r.gvr, r.ns, name, pt, data)
	}
	return &unstructured.Unstructured{}, nil
}

func (r *versionTrackingNSResource) Delete(_ context.Context, name string, opts metav1.DeleteOptions, _ ...string) error {
	if r.client.deleteByGVR != nil {
		return r.client.deleteByGVR(r.gvr, r.ns, name, opts)
	}
	return nil
}

func TestListJobs_FallbackAnd403Propagation(t *testing.T) {
	noMatchErr := errors.New("the server could not find the requested resource")
	forbiddenErr := apierrors.NewForbidden(jobSetGVR.GroupResource(), "jobsets", errors.New("denied"))

	standaloneJob := unstructured.Unstructured{Object: map[string]interface{}{
		"metadata": map[string]interface{}{
			"name":              "tier3-job",
			"creationTimestamp": "2026-10-01T00:00:00Z",
			"labels":            map[string]interface{}{workloadLabel: "tier3-job"},
		},
		"status": map[string]interface{}{"active": int64(1)},
	}}
	childJob := unstructured.Unstructured{Object: map[string]interface{}{
		"metadata": map[string]interface{}{
			"name":              "js-child",
			"creationTimestamp": "2026-10-01T00:00:00Z",
			"labels":            map[string]interface{}{workloadLabel: "parent-js", "jobset.sigs.k8s.io/jobset-name": "parent-js"},
		},
		"status": map[string]interface{}{"active": int64(1)},
	}}

	t.Run("NoMatch_falls_back_to_standalone_batch_jobs_and_skips_jobset_children", func(t *testing.T) {
		orc := newTestGKEOrchestrator(NewMockExecutor(nil))
		orc.mode = orchestrator.TypeK8s
		orc.kubeContext = "k8s-ctx"
		orc.dynClient = &versionTrackingDynamicClient{}
		orc.kubeClient = &MockKubeClient{
			Namespace: "default",
			Err:       noMatchErr,
			Objects:   map[string][]unstructured.Unstructured{"jobs": {standaloneJob, childJob}},
		}
		jobs, err := orc.ListJobs(orchestrator.ListOptions{GKENamespace: "default"})
		if err != nil {
			t.Fatalf("ListJobs(NoMatch) err = %v", err)
		}
		if len(jobs) != 1 || jobs[0].Name != "tier3-job" || jobs[0].Status != "Running" {
			t.Fatalf("ListJobs(NoMatch) = %+v, want [tier3-job/Running]", jobs)
		}
	})

	t.Run("403_Forbidden_propagates_without_fallback", func(t *testing.T) {
		orc := newTestGKEOrchestrator(NewMockExecutor(nil))
		orc.mode = orchestrator.TypeK8s
		orc.kubeContext = "k8s-ctx"
		orc.dynClient = &versionTrackingDynamicClient{}
		orc.kubeClient = &MockKubeClient{
			Namespace: "default",
			Err:       forbiddenErr,
			Objects:   map[string][]unstructured.Unstructured{"jobs": {standaloneJob}},
		}
		if _, err := orc.ListJobs(orchestrator.ListOptions{GKENamespace: "default"}); !apierrors.IsForbidden(err) {
			t.Fatalf("ListJobs(403) err = %v, want Forbidden", err)
		}
	})
}

func TestGetJobLogs_FallbackBatchJobAndMainOnlyRank0(t *testing.T) {
	mainOnlyTrue := true
	t.Run("NoMatch_falls_back_to_batch_job_with_rank0_main_only_selector", func(t *testing.T) {
		jobJSON := `{"metadata":{"name":"tier3-job","labels":{"gcluster.google.com/workload":"tier3-job"}},"spec":{"parallelism":2,"completions":2,"template":{"spec":{"containers":[{"name":"workload-container"}]}}}}`
		mockExec := NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get pods -n default -l jobset.sigs.k8s.io/jobset-name=tier3-job":                                      {{ExitCode: 0, Stdout: ""}},
			"kubectl get jobsets.jobset.x-k8s.io tier3-job -n default":                                                     {{ExitCode: 1, Stderr: `error: the server doesn't have a resource type "jobsets"`}},
			"kubectl get job tier3-job -n default -o json":                                                                 {{ExitCode: 0, Stdout: jobJSON}},
			"kubectl get pods -n default -l gcluster.google.com/workload=tier3-job,batch.kubernetes.io/job-name=tier3-job": {{ExitCode: 0, Stdout: "workload-container\nworkload-container\n"}},
			"kubectl logs -n default -l gcluster.google.com/workload=tier3-job,batch.kubernetes.io/job-name=tier3-job,batch.kubernetes.io/job-completion-index=0 --max-log-requests=10 --tail=-1": {{ExitCode: 0, Stdout: "rank-0 batch logs"}},
		})
		orc := newTestGKEOrchestrator(mockExec)
		orc.mode = orchestrator.TypeK8s
		orc.kubeContext = "k8s-ctx"
		out, err := orc.GetJobLogs("tier3-job", orchestrator.LogsOptions{GKENamespace: "default", MainOnly: &mainOnlyTrue})
		if err != nil || out != "rank-0 batch logs" {
			t.Fatalf("GetJobLogs(batch fallback) = (%q, %v), want (\"rank-0 batch logs\", nil)", out, err)
		}
	})

	t.Run("403_on_jobset_propagates_without_batch_job_fallback", func(t *testing.T) {
		mockExec := NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get pods -n default -l jobset.sigs.k8s.io/jobset-name=tier3-job": {{ExitCode: 0, Stdout: ""}},
			"kubectl get jobsets.jobset.x-k8s.io tier3-job -n default":                {{ExitCode: 1, Stderr: `Error from server (Forbidden): jobsets.jobset.x-k8s.io "tier3-job" is forbidden`}},
		})
		orc := newTestGKEOrchestrator(mockExec)
		orc.mode = orchestrator.TypeK8s
		orc.kubeContext = "k8s-ctx"
		_, err := orc.GetJobLogs("tier3-job", orchestrator.LogsOptions{GKENamespace: "default"})
		if err == nil || !strings.Contains(err.Error(), "Forbidden") {
			t.Fatalf("GetJobLogs(403) err = %v, want Forbidden", err)
		}
		for _, c := range mockExec.calls {
			if strings.Contains(c, "kubectl get job ") {
				t.Errorf("must not fall back to batch/v1 Job on 403; calls=%v", mockExec.calls)
			}
		}
	})
}

func TestGetJobStatus_FallbackAnd403Propagation(t *testing.T) {
	t.Parallel()
	t.Run("NoMatch_falls_back_to_owned_batch_job", func(t *testing.T) {
		jobSetListHits := 0
		dyn := &versionTrackingDynamicClient{
			listByGVR: func(gvr schema.GroupVersionResource, _ string, _ metav1.ListOptions) (*unstructured.UnstructuredList, error) {
				if gvr == jobSetGVR {
					jobSetListHits++
					return nil, apierrors.NewNotFound(gvr.GroupResource(), "jobsets")
				}
				return &unstructured.UnstructuredList{}, nil
			},
			getByGVR: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
				if gvr == jobGVR && ns == "ml-ns" && name == "tier3-job" {
					return &unstructured.Unstructured{Object: map[string]interface{}{
						"metadata": map[string]interface{}{"name": name, "namespace": ns, "uid": "u1", "labels": map[string]interface{}{workloadLabel: name}},
						"status":   map[string]interface{}{"conditions": []interface{}{map[string]interface{}{"type": "Complete", "status": "True"}}},
					}}, nil
				}
				return nil, apierrors.NewNotFound(gvr.GroupResource(), name)
			},
		}
		orc := &GKEOrchestrator{
			mode:              orchestrator.TypeGKE,
			namespace:         "ml-ns",
			dynClient:         dyn,
			submissionSession: submissionSession{addons: addonPlan{resolved: true, jobSetEnabled: true, kueueEnabled: false}},
		}
		status, err := orc.getJobStatus("tier3-job")
		if err != nil || status != "Succeeded" || jobSetListHits != 1 {
			t.Fatalf("getJobStatus(NoMatch fallback) = (%q, %v, hits=%d), want (\"Succeeded\", nil, 1)", status, err, jobSetListHits)
		}
	})

	t.Run("403_on_jobset_propagates_without_fallback", func(t *testing.T) {
		dyn := &versionTrackingDynamicClient{
			getByGVR: func(gvr schema.GroupVersionResource, _, _ string) (*unstructured.Unstructured, error) {
				return nil, apierrors.NewForbidden(gvr.GroupResource(), "tier3-job", errors.New("denied"))
			},
			listByGVR: func(gvr schema.GroupVersionResource, _ string, _ metav1.ListOptions) (*unstructured.UnstructuredList, error) {
				return nil, apierrors.NewForbidden(gvr.GroupResource(), "jobsets", errors.New("denied"))
			},
		}
		orc := &GKEOrchestrator{mode: orchestrator.TypeK8s, namespace: "ml-ns", dynClient: dyn}
		if _, err := orc.getJobStatus("tier3-job"); !apierrors.IsForbidden(err) {
			t.Fatalf("getJobStatus(403) err = %v, want Forbidden", err)
		}
	})
}

func TestAwaitWorkloadDirect_Tier2AndTier3(t *testing.T) {
	t.Run("tier3_batch_job_completes", func(t *testing.T) {
		jobJSON := `{"metadata":{"name":"t3","labels":{"gcluster.google.com/workload":"t3"}},"spec":{"parallelism":1,"template":{"spec":{"containers":[{"name":"w"}]}}},"status":{"conditions":[{"type":"Complete","status":"True"}]}}`
		mockExec := NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get jobsets.jobset.x-k8s.io t3 -n default": {{ExitCode: 1, Stderr: `the server doesn't have a resource type "jobsets"`}},
			"kubectl get job t3 -n default -o json":             {{ExitCode: 0, Stdout: jobJSON}},
		})
		orc := newTestGKEOrchestrator(mockExec)
		orc.mode = orchestrator.TypeK8s
		orc.addons = addonPlan{resolved: true, jobSetEnabled: false, kueueEnabled: false}
		if err := orc.awaitWorkloadDirect("t3", "k8s-clus", "default", "5s", ""); err != nil {
			t.Fatalf("awaitWorkloadDirect(Complete) err = %v, want nil", err)
		}
	})

	t.Run("tier2_jobset_failed_returns_error", func(t *testing.T) {
		mockExec := NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get jobsets.jobset.x-k8s.io t2 -n default": {{ExitCode: 0, Stdout: "Failed\t\tmain\n1 1\tw"}},
		})
		orc := newTestGKEOrchestrator(mockExec)
		orc.mode = orchestrator.TypeK8s
		orc.addons = addonPlan{resolved: true, jobSetEnabled: true, kueueEnabled: false}
		err := orc.awaitWorkloadDirect("t2", "k8s-clus", "default", "5s", "")
		if err == nil || !strings.Contains(err.Error(), "job completed unsuccessfully with status: Failed") {
			t.Fatalf("awaitWorkloadDirect(Failed) err = %v, want Failed error", err)
		}
	})
}

func TestListJobs_MergesStandaloneBatchJobsAndDisableJobSetSkipsJobSets(t *testing.T) {
	standaloneJob := unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "batch/v1",
		"kind":       "Job",
		"metadata": map[string]interface{}{
			"name":              "t3-only",
			"namespace":         "default",
			"creationTimestamp": "2026-04-20T00:00:00Z",
			"labels":            map[string]interface{}{workloadLabel: "t3-only"},
		},
		"status": map[string]interface{}{"active": int64(1)},
	}}
	duplicateJob := unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "batch/v1",
		"kind":       "Job",
		"metadata": map[string]interface{}{
			"name":      "js-1",
			"namespace": "default",
			"labels":    map[string]interface{}{workloadLabel: "js-1"},
		},
		"status": map[string]interface{}{"succeeded": int64(1)},
	}}
	mock := &MockKubeClient{
		Namespace: "default",
		JobSets:   []orchestrator.JobStatus{{Name: "js-1", Status: "Running"}},
		Objects:   map[string][]unstructured.Unstructured{"jobs": {standaloneJob, duplicateJob}},
	}
	orc := newTestGKEOrchestrator(NewMockExecutor(nil))
	orc.kubeClient = mock
	jobs, err := orc.listWorkloadsWithFallback("default")
	if err != nil {
		t.Fatalf("listWorkloadsWithFallback(JobSet enabled) err = %v", err)
	}
	if len(jobs) != 2 || jobs[0].Name != "js-1" || jobs[1].Name != "t3-only" || jobs[1].Status != "Running" {
		t.Errorf("jobs = %+v, want [js-1(Running), t3-only(Running)]", jobs)
	}

	// When GCLUSTER_DISABLE_JOBSET=1, ListJobs must skip ListJobSets entirely (even if JobSet errors with 500/403).
	mockDisabled := &MockKubeClient{
		Namespace: "default",
		Err:       errors.New("must not call ListJobSets when disabled"),
		Objects:   map[string][]unstructured.Unstructured{"jobs": {standaloneJob}},
	}
	orc.kubeClient = mockDisabled
	orc.connectivity = &connectivityChecker{
		getenv: func(k string) string {
			if k == disableJobSetEnvVar {
				return "1"
			}
			return ""
		},
	}
	disabledJobs, err := orc.listWorkloadsWithFallback("default")
	if err != nil || len(disabledJobs) != 1 || disabledJobs[0].Name != "t3-only" {
		t.Fatalf("listWorkloadsWithFallback(GCLUSTER_DISABLE_JOBSET=1) = (%+v, %v), want [t3-only]", disabledJobs, err)
	}
}

func TestResolveK8sHardwareRequirements_GPUCPUAndExplicitSlice(t *testing.T) {
	t.Run("gpu_only_inventory_autodiscovers_gpu", func(t *testing.T) {
		orc := &GKEOrchestrator{
			mode: orchestrator.TypeK8s,
			submissionSession: submissionSession{
				inventory: &k8s.Inventory{
					LabelScheme: k8s.SchemeGeneric,
					PoolNames:   []string{"gpu-pool"},
					Pools: map[string]k8s.PoolCapacity{
						"gpu-pool": {MachineType: "a3-highgpu-8g", IsGPU: true, GPUsPerNode: 8, GPUType: "nvidia-h100-80gb", AllocatableCPUMilli: 208000, MemMiBPerNode: 1800000, ReadyNodes: 2},
					},
				},
			},
		}
		job := orchestrator.JobDefinition{NumSlices: 1}
		profile, _, _, err := orc.resolveK8sHardwareRequirements(&job)
		if err != nil {
			t.Fatalf("resolveK8sHardwareRequirements(GPU) err = %v", err)
		}
		if job.MachineType != "a3-highgpu-8g" || profile.IsCPUMachine || profile.CapacityCount != 8 {
			t.Errorf("got machine=%q profile=%+v, want a3-highgpu-8g GPU count=8", job.MachineType, profile)
		}
	})

	t.Run("cpu_only_inventory_autodiscovers_cpu", func(t *testing.T) {
		orc := &GKEOrchestrator{
			mode: orchestrator.TypeK8s,
			submissionSession: submissionSession{
				inventory: &k8s.Inventory{
					LabelScheme: k8s.SchemeGeneric,
					PoolNames:   []string{"cpu-pool"},
					Pools: map[string]k8s.PoolCapacity{
						"cpu-pool": {MachineType: "n2-standard-16", AllocatableCPUMilli: 16000, MemMiBPerNode: 65536, ReadyNodes: 1},
					},
					CPUPoolCap: &k8s.PoolCapacity{MachineType: "n2-standard-16", AllocatableCPUMilli: 16000, MemMiBPerNode: 65536, ReadyNodes: 1},
				},
			},
		}
		job := orchestrator.JobDefinition{NumSlices: 1}
		profile, _, _, err := orc.resolveK8sHardwareRequirements(&job)
		if err != nil {
			t.Fatalf("resolveK8sHardwareRequirements(CPU) err = %v", err)
		}
		if !profile.IsCPUMachine || profile.CapacityCount != 16 {
			t.Errorf("got profile=%+v, want CPU CapacityCount=16", profile)
		}
	})

	t.Run("explicit_mode_g2_l4_gpu_resolves_without_nodes", func(t *testing.T) {
		orc := &GKEOrchestrator{
			mode:              orchestrator.TypeK8s,
			submissionSession: submissionSession{inventory: &k8s.Inventory{LabelScheme: k8s.SchemeGeneric, ExplicitMode: true}},
		}
		job := orchestrator.JobDefinition{ComputeType: "g2-standard-4", NumSlices: 1}
		profile, _, _, err := orc.resolveK8sHardwareRequirements(&job)
		if err != nil {
			t.Fatalf("resolveK8sHardwareRequirements(g2-standard-4) err = %v", err)
		}
		if profile.IsCPUMachine || profile.CapacityCount != 1 {
			t.Errorf("got profile=%+v, want GPU CapacityCount=1", profile)
		}
	})

	t.Run("explicit_mode_cpu_machine_not_misclassified_as_gpu", func(t *testing.T) {
		orc := &GKEOrchestrator{
			mode:              orchestrator.TypeK8s,
			submissionSession: submissionSession{inventory: &k8s.Inventory{LabelScheme: k8s.SchemeGeneric, ExplicitMode: true}},
		}
		job := orchestrator.JobDefinition{ComputeType: "n2-standard-8", NumSlices: 1}
		profile, _, _, err := orc.resolveK8sHardwareRequirements(&job)
		if err != nil {
			t.Fatalf("resolveK8sHardwareRequirements(n2-standard-8) err = %v", err)
		}
		if !profile.IsCPUMachine {
			t.Errorf("got profile=%+v, want IsCPUMachine=true", profile)
		}
	})
}

func TestK8sCPUSizing_NoSharedCoreClampingOrTruncation(t *testing.T) {
	orc := &GKEOrchestrator{
		mode: orchestrator.TypeK8s,
		submissionSession: submissionSession{
			inventory: &k8s.Inventory{
				LabelScheme: k8s.SchemeGeneric,
				PoolNames:   []string{"aws-cpu", "small-cpu"},
				Pools: map[string]k8s.PoolCapacity{
					"aws-cpu":   {MachineType: "m5.16xlarge", AllocatableCPUMilli: 63800, MemMiBPerNode: 256000, ReadyNodes: 1},
					"small-cpu": {MachineType: "kind-worker", AllocatableCPUMilli: 940, MemMiBPerNode: 2048, ReadyNodes: 1},
				},
			},
		},
	}
	bigJob := orchestrator.JobDefinition{ComputeType: "m5.16xlarge", NumSlices: 1}
	bigProf, _, _, err := orc.resolveK8sHardwareRequirements(&bigJob)
	if err != nil {
		t.Fatalf("resolveK8sHardwareRequirements(m5.16xlarge) err = %v", err)
	}
	cpuLim, _, _, _, err := orc.calculateResourceLimits(ManifestOptions{MachineType: "m5.16xlarge"}, bigProf)
	if err != nil || cpuLim != "62800m" {
		t.Errorf("m5.16xlarge CPU limit = (%q, %v), want 62800m (not clamped to 570m)", cpuLim, err)
	}

	smallJob := orchestrator.JobDefinition{ComputeType: "kind-worker", NumSlices: 1}
	smallProf, _, _, err := orc.resolveK8sHardwareRequirements(&smallJob)
	if err != nil {
		t.Fatalf("resolveK8sHardwareRequirements(kind-worker) err = %v", err)
	}
	smallLim, _, _, _, err := orc.calculateResourceLimits(ManifestOptions{MachineType: "kind-worker"}, smallProf)
	if err != nil || smallLim != "570m" {
		t.Errorf("kind-worker(940m) CPU limit = (%q, %v), want 570m (not truncated to 0)", smallLim, err)
	}
}

func TestK8sGPUAndTPUFallbackResolution(t *testing.T) {
	orc := &GKEOrchestrator{
		mode: orchestrator.TypeK8s,
		submissionSession: submissionSession{
			inventory: &k8s.Inventory{
				LabelScheme: k8s.SchemeGeneric,
				PoolNames:   []string{"bm-gpu"},
				Pools: map[string]k8s.PoolCapacity{
					"bm-gpu": {IsGPU: true, GPUsPerNode: 8, GPUType: "NVIDIA-H100-80GB-HBM3", ReadyNodes: 1},
				},
			},
		},
	}
	job := orchestrator.JobDefinition{NumSlices: 1}
	prof, _, _, err := orc.resolveK8sHardwareRequirements(&job)
	if err != nil || prof.IsCPUMachine || prof.CapacityCount != 8 {
		t.Fatalf("baremetal GPU pool = (prof=%+v, err=%v), want 8 GPUs", prof, err)
	}

	explicitOrc := &GKEOrchestrator{
		mode:              orchestrator.TypeK8s,
		submissionSession: submissionSession{inventory: &k8s.Inventory{LabelScheme: k8s.SchemeGKE, ExplicitMode: true}},
	}
	if lbl := explicitOrc.resolveK8sGKEAcceleratorLabel("a3-highgpu-8g", JobProfile{}, false); lbl != "nvidia-h100-80gb" {
		t.Errorf("explicit SchemeGKE a3-highgpu-8g label = %q, want nvidia-h100-80gb", lbl)
	}
	if prof, err := explicitOrc.buildK8sJobProfile(&orchestrator.JobDefinition{MachineType: "g4-standard-192"}, k8s.PoolCapacity{}, false, false); err != nil || prof.IsCPUMachine || prof.CapacityCount != 4 {
		t.Errorf("explicit g4-standard-192 profile = (%+v, %v), want 4 GPUs", prof, err)
	}
	if prof, err := explicitOrc.buildK8sJobProfile(&orchestrator.JobDefinition{MachineType: "custom-mem-64g"}, k8s.PoolCapacity{}, false, false); err != nil || !prof.IsCPUMachine {
		t.Errorf("custom-mem-64g profile = (%+v, %v), want CPU profile", prof, err)
	}
}

func TestK8sTPUPoolChipCountAndExplicitSliceTopologyMismatch(t *testing.T) {
	orc := &GKEOrchestrator{
		mode: orchestrator.TypeK8s,
		submissionSession: submissionSession{
			inventory: &k8s.Inventory{
				LabelScheme: k8s.SchemeTPUSlice,
				PoolNames:   []string{"v6e-4t"},
				Pools: map[string]k8s.PoolCapacity{
					"v6e-4t": {MachineType: "ct6e-standard-4t", IsTPU: true, TPUType: "v6e", TPUsPerNode: 4, ReadyNodes: 2},
				},
				Slices: []k8s.SliceInfo{{Name: "s-2x4", TPUType: "v6e", Topology: "2x4", Ready: true, NodesPerSlice: 2}},
			},
		},
	}
	if got := orc.resolveK8sMachineType("v6e-1", nil); got != "ct6e-standard-1t" {
		t.Errorf("resolveK8sMachineType(v6e-1) = %q, want ct6e-standard-1t (not 4t pool)", got)
	}
	mismatchJob := orchestrator.JobDefinition{
		ComputeType:    "v6e-4",
		Topology:       "4x4",
		NumSlices:      1,
		NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "s-2x4"},
	}
	if _, _, _, err := orc.resolveK8sHardwareRequirements(&mismatchJob); err == nil || !strings.Contains(err.Error(), "does not match slice") {
		t.Errorf("explicit slice topology mismatch err = %v, want mismatch error", err)
	}
}

func TestTier3ConflictAndRollback(t *testing.T) {
	unownedJobDyn := &versionTrackingDynamicClient{
		getByGVR: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
			if gvr == jobGVR {
				return &unstructured.Unstructured{Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": name, "namespace": ns, "labels": map[string]interface{}{"app": "other"}},
				}}, nil
			}
			return nil, apierrors.NewNotFound(gvr.GroupResource(), name)
		},
	}
	orc := &GKEOrchestrator{
		mode:              orchestrator.TypeK8s,
		namespace:         "team-a",
		submissionSession: submissionSession{addons: addonPlan{resolved: true, jobSetEnabled: false}},
		dynClient:         unownedJobDyn,
	}
	if _, err := orc.getJobStatus("taken"); err == nil || !strings.Contains(err.Error(), "not managed by gcluster") {
		t.Fatalf("getJobStatus(unowned Job) err = %v, want unowned conflict error", err)
	}

	unownedSvcDyn := &versionTrackingDynamicClient{
		getByGVR: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
			if gvr == serviceGVR {
				return &unstructured.Unstructured{Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": name, "namespace": ns, "labels": map[string]interface{}{"app": "other"}},
				}}, nil
			}
			return nil, apierrors.NewNotFound(gvr.GroupResource(), name)
		},
	}
	orc.dynClient = unownedSvcDyn
	if _, err := orc.getJobStatus("taken-svc"); err == nil || !strings.Contains(err.Error(), "Kubernetes Service named") {
		t.Fatalf("getJobStatus(unowned Service) err = %v, want unowned service conflict error", err)
	}

	rbJob := makeTestOwnedBatchJob("rb-job", "1")
	rbJob.SetNamespace("ml")
	rbSvc := makeTestOwnedService("rb-job", "1")
	rbSvc.SetNamespace("ml")
	mock := &MockKubeClient{
		Namespace: "ml",
		Objects: map[string][]unstructured.Unstructured{
			"jobs":     {rbJob},
			"services": {rbSvc},
		},
	}
	rbOrc := &GKEOrchestrator{
		mode:              orchestrator.TypeK8s,
		kubeClient:        mock,
		submissionSession: submissionSession{addons: addonPlan{resolved: true, jobSetEnabled: false}},
	}
	if err := rbOrc.rollBackJob("ml", "rb-job", errors.New("gateway broken")); err == nil || !strings.Contains(err.Error(), "was not started") {
		t.Fatalf("rollBackJob(Tier-3) err = %v, want was not started", err)
	}
	if !slices.Equal(mock.Deleted["jobs"], []string{"rb-job"}) || !slices.Equal(mock.Deleted["services"], []string{"rb-job"}) {
		t.Errorf("rollBackJob(Tier-3) Deleted = %v, want jobs+services=[rb-job]", mock.Deleted)
	}
}

func TestAwaitUnqueuedKueueClusterAndTypeK8sPreflight(t *testing.T) {
	mockExec := NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl get jobsets.jobset.x-k8s.io uq-job -n ml": {
			{ExitCode: 1, Stderr: "Unable to connect to the server: temporary network blip"},
			{ExitCode: 0, Stdout: "Completed\t\tmain\n1 1\tw"},
		},
	})
	origSleep := directAwaitSleep
	directAwaitSleep = func(time.Duration) {}
	t.Cleanup(func() { directAwaitSleep = origSleep })

	orc := newTestGKEOrchestrator(mockExec)
	orc.mode = orchestrator.TypeK8s
	orc.namespace = "ml"
	orc.dynClient = &mockDynamicClient{}
	orc.addons = addonPlan{resolved: true, jobSetEnabled: true, kueueEnabled: true}
	if err := orc.awaitJobCompletion("uq-job", "clus", "", "", "5s", false); err != nil {
		t.Fatalf("awaitJobCompletion(unqueued with transient blip) err = %v, want nil", err)
	}
	if dur, err := parseDirectAwaitTimeout("-1s"); err != nil || dur != maxDirectAwaitTimeout {
		t.Errorf("parseDirectAwaitTimeout(-1s) = (%v, %v), want (%v, nil)", dur, err, maxDirectAwaitTimeout)
	}
}

func TestTypeK8sLocalPreflight_RejectsGKEOnlyFlagsAndCloudMounts(t *testing.T) {
	orc := newTestGKEOrchestrator(NewMockExecutor(nil))
	orc.mode = orchestrator.TypeK8s
	sm := &StorageManager{orchestrator: orc}
	cases := []struct {
		name    string
		job     orchestrator.JobDefinition
		wantErr string
	}{
		{"pathways", orchestrator.JobDefinition{IsPathwaysJob: true}, "Pathways"},
		{"placement_policy", orchestrator.JobDefinition{PlacementPolicy: "compact"}, "--placement-policy"},
		{"nap_provisioning", orchestrator.JobDefinition{GKENAPProvisioning: "spot"}, "--gke-nap-provisioning"},
		{"dry_run_gcs", orchestrator.JobDefinition{RawMounts: []string{"gs://my-bucket;/data"}, DryRunManifest: "/tmp/out.yaml"}, "GCS mounts"},
		{"dry_run_filestore", orchestrator.JobDefinition{RawMounts: []string{"filestore://10.0.0.1/share;/data"}, DryRunManifest: "/tmp/out.yaml"}, "Filestore mounts"},
	}
	for _, tc := range cases {
		if err := orc.validateSubmitLocalPreflight(sm, tc.job); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("%s: preflight err = %v, want %q", tc.name, err, tc.wantErr)
		}
	}
}

func TestParseBatchJobStatus_DefaultSuspendFalseAndPartialIndexed(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		obj  map[string]interface{}
		want string
	}{
		{
			name: "api_defaulted_suspend_false_no_pods_is_pending",
			obj: map[string]interface{}{
				"spec":   map[string]interface{}{"suspend": false, "completions": int64(2)},
				"status": map[string]interface{}{},
			},
			want: "Pending",
		},
		{
			name: "partial_indexed_completion_stays_running",
			obj: map[string]interface{}{
				"spec":   map[string]interface{}{"suspend": false, "completions": int64(4)},
				"status": map[string]interface{}{"succeeded": int64(1)},
			},
			want: "Running",
		},
		{
			name: "all_indexed_completions_succeeded",
			obj: map[string]interface{}{
				"spec":   map[string]interface{}{"suspend": false, "completions": int64(4)},
				"status": map[string]interface{}{"succeeded": int64(4)},
			},
			want: "Succeeded",
		},
		{
			name: "partial_indexed_with_failed_reports_failed",
			obj: map[string]interface{}{
				"spec":   map[string]interface{}{"suspend": false, "completions": int64(2)},
				"status": map[string]interface{}{"succeeded": int64(1), "failed": int64(1)},
			},
			want: "Failed",
		},
		{
			name: "retried_full_completions_with_prior_failure_reports_succeeded",
			obj: map[string]interface{}{
				"spec":   map[string]interface{}{"suspend": false, "completions": int64(2)},
				"status": map[string]interface{}{"succeeded": int64(2), "failed": int64(1)},
			},
			want: "Succeeded",
		},
		{
			name: "suspended_condition_does_not_overwrite_terminal_condition",
			obj: map[string]interface{}{
				"status": map[string]interface{}{
					"conditions": []interface{}{
						map[string]interface{}{"type": "Complete", "status": "True"},
						map[string]interface{}{"type": "Suspended", "status": "True"},
					},
				},
			},
			want: "Succeeded",
		},
		{
			name: "suspended_spec_reports_suspended",
			obj: map[string]interface{}{
				"spec":   map[string]interface{}{"suspend": true},
				"status": map[string]interface{}{},
			},
			want: "Suspended",
		},
	}
	for _, tc := range cases {
		got, _ := parseBatchJobStatus(tc.obj)
		if got != tc.want {
			t.Errorf("%s: parseBatchJobStatus() = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestAttachBatchJobServiceOwnerRef_PatchesAndWarnsWithValidCancelCmd(t *testing.T) {
	var patched []byte
	var patchErr error
	dyn := &versionTrackingDynamicClient{
		getByGVR: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
			metaMap := map[string]interface{}{
				"name": name, "namespace": ns, "uid": "job-uid-123",
				"labels": map[string]interface{}{workloadLabel: name},
			}
			if gvr == jobGVR || gvr == serviceGVR {
				return &unstructured.Unstructured{Object: map[string]interface{}{"metadata": metaMap}}, nil
			}
			return nil, apierrors.NewNotFound(gvr.GroupResource(), name)
		},
		patchByGVR: func(gvr schema.GroupVersionResource, _, _ string, pt types.PatchType, data []byte) (*unstructured.Unstructured, error) {
			if patchErr != nil {
				return nil, patchErr
			}
			if gvr == serviceGVR && pt == types.JSONPatchType {
				patched = data
			}
			return &unstructured.Unstructured{}, nil
		},
	}
	orc := &GKEOrchestrator{namespace: "ml", dynClient: dyn}
	_ = orc.getKubeClient()
	orc.attachBatchJobServiceOwnerRefWithTarget("t3-job", "", "", "")
	patchStr := string(patched)
	if !strings.Contains(patchStr, `"uid":"job-uid-123"`) || !strings.Contains(patchStr, `"controller":true`) || strings.Contains(patchStr, "blockOwnerDeletion") {
		t.Fatalf("unexpected Service ownerRef patch: %s", patchStr)
	}

	// Patch failure warning must suggest positional `gcluster job cancel t3-job` (not `--name`).
	patchErr = errors.New("403 forbidden")
	snap, restore := logging.CaptureForTesting(t)
	defer restore()
	orc.attachBatchJobServiceOwnerRefWithTarget("t3-job", "", "", "")
	_, errLogs := snap()
	if !strings.Contains(errLogs, "gcluster job cancel t3-job") || strings.Contains(errLogs, "cancel --name") {
		t.Errorf("ownerRef patch warning has invalid cancel syntax:\n%s", errLogs)
	}
}

func TestSchemeGenericNodeSelectorAndCrossTierCollisions(t *testing.T) {
	genOrc := &GKEOrchestrator{
		mode: orchestrator.TypeK8s,
		submissionSession: submissionSession{
			inventory: &k8s.Inventory{
				LabelScheme: k8s.SchemeGeneric,
				PoolNames:   []string{"h100", "l4"},
				Pools: map[string]k8s.PoolCapacity{
					"h100": {MachineType: "a3-highgpu-8g", IsGPU: true, GPUsPerNode: 8, GPUResourceName: "nvidia.com/gpu", InstanceTypeLabel: "a3-highgpu-8g", GPUProductLabel: "NVIDIA-H100-80GB-HBM3"},
					"l4":   {MachineType: "g2-standard-96", IsGPU: true, GPUsPerNode: 8, GPUResourceName: "nvidia.com/gpu", InstanceTypeLabel: "g2-standard-96", GPUProductLabel: "NVIDIA-L4"},
				},
			},
		},
	}
	sel := map[string]string{}
	if err := genOrc.applyPlatformNodeSelectorLabels(sel, SchedulingOptions{}, JobProfile{}, "nvidia-h100-80gb", "", "a3-highgpu-8g", false, true, false); err != nil {
		t.Fatalf("applyPlatformNodeSelectorLabels(SchemeGeneric) err = %v", err)
	}
	if sel[k8s.InstanceTypeLabel] != "a3-highgpu-8g" || sel[k8s.NvidiaGPUProductLabel] != "NVIDIA-H100-80GB-HBM3" {
		t.Errorf("SchemeGeneric nodeSelector = %v, want observed H100 labels", sel)
	}

	crossDyn := &versionTrackingDynamicClient{
		getByGVR: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
			if gvr == jobGVR && name == "active-t3" {
				return &unstructured.Unstructured{Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": name, "namespace": ns, "uid": "u1", "labels": map[string]interface{}{workloadLabel: name}},
					"status":   map[string]interface{}{"active": int64(1)},
				}}, nil
			}
			if gvr == jobSetGVR && name == "active-js" {
				return &unstructured.Unstructured{Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": name, "namespace": ns, "uid": "u2"},
					"spec":     map[string]interface{}{"suspend": false},
				}}, nil
			}
			return nil, apierrors.NewNotFound(gvr.GroupResource(), name)
		},
	}
	jsOrc := &GKEOrchestrator{mode: orchestrator.TypeK8s, namespace: "ml", dynClient: crossDyn, submissionSession: submissionSession{addons: addonPlan{resolved: true, jobSetEnabled: true}}}
	if st, err := jsOrc.getJobStatus("active-t3"); err != nil || st == "" {
		t.Errorf("JobSet submit checking active Tier-3 job = (%q, %v), want non-empty active status", st, err)
	}
	t3Orc := &GKEOrchestrator{mode: orchestrator.TypeK8s, namespace: "ml", dynClient: crossDyn, submissionSession: submissionSession{addons: addonPlan{resolved: true, jobSetEnabled: false}}}
	if st, err := t3Orc.getJobStatus("active-js"); err != nil || st == "" {
		t.Errorf("Tier-3 submit checking active JobSet = (%q, %v), want non-empty active status", st, err)
	}
}

func TestAwaitTimeoutZeroAndQueuedTier3KueueAwait(t *testing.T) {
	if dur, err := parseDirectAwaitTimeout("0s"); err != nil || dur != 0 {
		t.Fatalf("parseDirectAwaitTimeout(0s) = (%v, %v), want (0, nil)", dur, err)
	}
	pendingJob := `{"metadata":{"name":"t3-zero","labels":{"gcluster.google.com/workload":"t3-zero"}},"spec":{"parallelism":1},"status":{}}`
	zeroExec := NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl get job t3-zero -n ml -o json": {{ExitCode: 0, Stdout: pendingJob}},
		"kubectl get events -n ml":              {{ExitCode: 0, Stdout: ""}},
		"kubectl get pods -n ml":                {{ExitCode: 0, Stdout: ""}},
	})
	zeroOrc := newTestGKEOrchestrator(zeroExec)
	zeroOrc.addons = addonPlan{resolved: true, jobSetEnabled: false}
	if err := zeroOrc.awaitWorkloadDirect("t3-zero", "clus", "ml", "0s", ""); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("awaitWorkloadDirect(0s pending) err = %v, want immediate timeout", err)
	}
	if got := zeroExec.callCount["kubectl get job t3-zero -n ml -o json"]; got != 1 {
		t.Errorf("awaitWorkloadDirect(0s) poll count = %d, want 1", got)
	}

	completeJob := `{"metadata":{"name":"t3-q","labels":{"gcluster.google.com/workload":"t3-q"}},"spec":{"parallelism":1},"status":{"conditions":[{"type":"Complete","status":"True"}]}}`
	qExec := NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl wait --for=condition=Finished workloads.kueue.x-k8s.io wl-t3-q -n ml --timeout=5s": {{ExitCode: 0}},
		"kubectl get job t3-q -n ml -o json": {{ExitCode: 0, Stdout: completeJob}},
	})
	qOrc := newTestGKEOrchestrator(qExec)
	qOrc.mode = orchestrator.TypeK8s
	qOrc.namespace = "ml"
	qOrc.dynClient = &mockDynamicClient{}
	qOrc.kubeClient = &MockKubeClient{Namespace: "ml", Workloads: []string{"wl-t3-q"}}
	qOrc.addons = addonPlan{resolved: true, jobSetEnabled: false, kueueEnabled: true}
	if err := qOrc.awaitJobCompletion("t3-q", "k8s-clus", "", "", "5s", true); err != nil {
		t.Fatalf("awaitJobCompletion(queued Tier-3) err = %v, want nil", err)
	}
}

func TestRunSPSWorkload_GuardsAndQueueWarning(t *testing.T) {
	spsOrc := newTestGKEOrchestrator(NewMockExecutor(nil))
	spsOrc.addons = addonPlan{resolved: true, jobSetEnabled: false}
	if err := spsOrc.runSPSWorkload(orchestrator.JobDefinition{Pathways: orchestrator.PathwaysJobDefinition{RunSPSWorkload: "   "}}); err == nil || !strings.Contains(err.Error(), "require JobSet") {
		t.Fatalf("runSPSWorkload(whitespace + jobSetDisabled) err = %v, want require JobSet", err)
	}
	spsOrc.addons = addonPlan{resolved: true, jobSetEnabled: true, kueueEnabled: false}
	snap, restore := logging.CaptureForTesting(t)
	defer restore()
	spsJob := orchestrator.JobDefinition{KueueQueueName: "team-q"}
	spsOrc.applySPSKueueAndHeadDefaults(&spsJob, &spsInstance{KueueQueueName: "inst-q"})
	_, errLogs := snap()
	if spsJob.KueueQueueName != "" || !strings.Contains(errLogs, "--queue \"team-q\"") {
		t.Errorf("applySPSKueueAndHeadDefaults(kueueDisabled) = (queue=%q, logs=%q), want cleared + warning", spsJob.KueueQueueName, errLogs)
	}
}

func TestTier3PreflightAndOwnerRefGKEHint(t *testing.T) {
	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, "jobset.tmpl"), []byte("{{ invalid"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "job.tmpl"), []byte("apiVersion: batch/v1\nkind: Job\n"), 0644); err != nil {
		t.Fatal(err)
	}
	orc := newTestGKEOrchestrator(NewMockExecutor(nil))
	orc.gkeCustomTemplatesPath = tmpDir
	orc.connectivity = &connectivityChecker{
		getenv: func(k string) string {
			if k == disableJobSetEnvVar {
				return "1"
			}
			return ""
		},
	}
	sm := &StorageManager{orchestrator: orc}
	if err := orc.validateSubmitLocalPreflight(sm, orchestrator.JobDefinition{NumSlices: 2}); err == nil || !strings.Contains(err.Error(), "require JobSet") {
		t.Fatalf("validateSubmitLocalPreflight(disableJobSet + NumSlices=2) err = %v, want require JobSet", err)
	}
	if err := orc.validateSubmitLocalPreflight(sm, orchestrator.JobDefinition{NumSlices: 1}); err != nil {
		t.Fatalf("validateSubmitLocalPreflight(disableJobSet with valid job.tmpl & broken jobset.tmpl) err = %v, want nil", err)
	}

	gkeOrc := &GKEOrchestrator{mode: orchestrator.TypeGKE, namespace: "ml", projectID: "proj-1", kubeContext: "gke_proj-1_us-central1_clus-1"}
	hint := gkeOrc.formatCancelHintInNamespace("t3-job", "clus-1", "us-central1", gkeOrc.projectID, gkeOrc.namespace)
	want := "gcluster job cancel t3-job --cluster clus-1 --location us-central1 --project proj-1 --gke-namespace ml"
	if hint != want {
		t.Errorf("formatCancelHintInNamespace(GKE) = %q, want %q", hint, want)
	}
}

func TestCloudStoragePreflight_NotDisabledByGitHubProbeAirGap(t *testing.T) {
	t.Cleanup(func() { shell.SetDefaultAirGapped(false) })
	shell.SetDefaultAirGapped(false)
	t.Setenv(shell.AirGappedEnvVar, "")

	orc := newTestGKEOrchestrator(NewMockExecutor(nil))
	orc.connectivity = &connectivityChecker{
		getenv: func(string) string { return "" },
		probe:  func(context.Context) bool { return false },
	}
	if orc.isConnected() {
		t.Fatalf("expected offline GitHub probe")
	}
	if shell.IsKnownAirGapped() {
		t.Fatalf("failed GitHub probe must not mutate global shell.defaultAirGap")
	}
	orc.preflightClient = &fakePreflightClient{
		locations: map[string]bucketLocation{
			"flat-bkt": {Location: "US-CENTRAL1", LocationType: "region", HierarchicalNamespace: false},
		},
	}
	sm := &StorageManager{orchestrator: orc}
	snap, restore := logging.CaptureForTesting(t)
	err := sm.runCloudStoragePreflight("proj-1", "us-central1-a", nil, []string{"flat-bkt"}, false)
	_, errLogs := snap()
	restore()
	if err != nil || !strings.Contains(errLogs, "flat-bkt") {
		t.Fatalf("runCloudStoragePreflight after failed GitHub probe = (err=%v, logs=%q), want preflight to execute", err, errLogs)
	}

	// Explicit GCLUSTER_AIR_GAPPED=true via orchestrator getenv skips preflight, and nil orchestrator must not panic.
	orc.connectivity.getenv = func(k string) string {
		if k == shell.AirGappedEnvVar {
			return "true"
		}
		return ""
	}
	snap2, restore2 := logging.CaptureForTesting(t)
	if err := sm.runCloudStoragePreflight("proj-1", "us-central1-a", nil, []string{"flat-bkt"}, false); err != nil {
		restore2()
		t.Fatalf("runCloudStoragePreflight(explicit GCLUSTER_AIR_GAPPED=true) err = %v", err)
	}
	_, errLogs2 := snap2()
	restore2()
	if strings.Contains(errLogs2, "flat-bkt") {
		t.Errorf("explicit GCLUSTER_AIR_GAPPED=true must skip runCloudStoragePreflight, got logs:\n%s", errLogs2)
	}
	t.Setenv(shell.AirGappedEnvVar, "true")
	nilOrcSM := &StorageManager{}
	if err := nilOrcSM.runCloudStoragePreflight("proj-1", "us-central1-a", nil, []string{"flat-bkt"}, false); err != nil {
		t.Fatalf("runCloudStoragePreflight(nil orchestrator) err = %v, want nil without panic", err)
	}
}

func TestGenerateAndApplyJobManifest_DryRunLiveOwnerRefAndPartialRollback(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	opts := ManifestOptions{
		WorkloadName: "t3-apply", FullImageName: "img:v1", CommandToRun: "echo hi",
		ComputeType: "g2-standard-48", MachineType: "g2-standard-48", ClusterLocation: "us-central1-a",
		NumSlices: 1, NodesPerSlice: 1, ParallelContainers: 1, TtlSecondsAfterFinished: 3600, TerminationGracePeriodSeconds: 30,
	}
	profile := JobProfile{CapacityCount: 4}

	t.Run("dry_run_saves_manifest", func(t *testing.T) {
		orc := newGPUDerivationTestOrc(t)
		orc.namespace = "ml"
		outPath := filepath.Join(t.TempDir(), "t3.yaml")
		if err := orc.generateAndApplyJobManifest(opts, profile, outPath, "clus-1", "proj-1"); err != nil {
			t.Fatalf("generateAndApplyJobManifest(dry-run) err = %v", err)
		}
		if _, err := os.Stat(outPath); err != nil {
			t.Fatalf("expected dry-run manifest at %s: %v", outPath, err)
		}
	})

	t.Run("live_apply_patches_service_owner_ref", func(t *testing.T) {
		var patched bool
		dyn := &versionTrackingDynamicClient{
			getByGVR: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
				return &unstructured.Unstructured{Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": name, "namespace": ns, "uid": "job-uid-live", "labels": map[string]interface{}{workloadLabel: name}},
				}}, nil
			},
			patchByGVR: func(gvr schema.GroupVersionResource, _, _ string, pt types.PatchType, data []byte) (*unstructured.Unstructured, error) {
				if gvr == serviceGVR && pt == types.JSONPatchType && strings.Contains(string(data), "job-uid-live") && strings.Contains(string(data), `"/metadata/ownerReferences"`) {
					patched = true
				}
				return &unstructured.Unstructured{}, nil
			},
		}
		mockExec := NewMockExecutor(map[string][]shell.CommandResult{
			"gcloud compute machine-types describe g2-standard-48 --zone=us-central1-a --format=json": {
				{ExitCode: 0, Stdout: `{"guestCpus": 48, "memoryMb": 196608, "accelerators": [{"guestAcceleratorCount": 4, "guestAcceleratorType": "nvidia-l4"}]}`},
			},
		})
		orc := newTestGKEOrchestrator(mockExec)
		orc.namespace = "ml"
		orc.SetDynamicClient(dyn)
		if err := orc.generateAndApplyJobManifest(opts, profile, "", "clus-1", "proj-1"); err != nil {
			t.Fatalf("generateAndApplyJobManifest(live) err = %v", err)
		}
		if !patched {
			t.Errorf("expected live Tier-3 apply to patch Service ownerReference")
		}
	})

	t.Run("partial_apply_failure_rolls_back_unowned_service", func(t *testing.T) {
		mockClient := &MockKubeClient{
			Namespace: "ml",
			ApplyErrs: map[string]error{
				"jobs": apierrors.NewForbidden(jobGVR.GroupResource(), "t3-apply", errors.New("jobs.batch is forbidden")),
			},
			Objects: map[string][]unstructured.Unstructured{
				"services": {{Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": "t3-apply", "namespace": "ml", "labels": map[string]interface{}{workloadLabel: "t3-apply"}},
				}}},
			},
		}
		mockExec := NewMockExecutor(map[string][]shell.CommandResult{
			"gcloud compute machine-types describe g2-standard-48 --zone=us-central1-a --format=json": {
				{ExitCode: 0, Stdout: `{"guestCpus": 48, "memoryMb": 196608, "accelerators": [{"guestAcceleratorCount": 4, "guestAcceleratorType": "nvidia-l4"}]}`},
			},
		})
		orc := newTestGKEOrchestrator(mockExec)
		orc.namespace = "ml"
		orc.kubeClient = mockClient
		err := orc.generateAndApplyJobManifest(opts, profile, "", "clus-1", "proj-1")
		if err == nil || !strings.Contains(err.Error(), "jobs.batch is forbidden") {
			t.Fatalf("expected original apply error, got %v", err)
		}
		if len(mockClient.Deleted["services"]) != 1 || mockClient.Deleted["services"][0] != "t3-apply" {
			t.Errorf("expected partial apply to roll back owned Service t3-apply, deleted=%v", mockClient.Deleted)
		}
	})
}

func TestOrphanedTier3ServiceConflictAndBatchJobWorkloadLookup(t *testing.T) {
	t.Run("jobset_submit_flags_owned_orphaned_tier3_service_and_surfaces_unexpected_err", func(t *testing.T) {
		var jobGets, svcGets int
		dyn := &versionTrackingDynamicClient{
			getByGVR: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
				if gvr == jobGVR {
					jobGets++
				}
				if gvr == serviceGVR {
					svcGets++
					if name == "orphan-svc" {
						return &unstructured.Unstructured{Object: map[string]interface{}{
							"metadata": map[string]interface{}{"name": name, "namespace": ns, "labels": map[string]interface{}{workloadLabel: name}},
						}}, nil
					}
					if name == "err-svc" {
						return nil, errors.New("apiserver timeout")
					}
				}
				return nil, apierrors.NewNotFound(gvr.GroupResource(), name)
			},
		}
		orc := newTestGKEOrchestrator(NewMockExecutor(nil))
		orc.mode = orchestrator.TypeK8s
		orc.namespace = "ml"
		orc.SetDynamicClient(dyn)
		err := orc.validateJobConflicts(orchestrator.JobDefinition{WorkloadName: "orphan-svc", ClusterName: "c"})
		if err == nil || !strings.Contains(err.Error(), "leftover headless Service") || strings.Contains(err.Error(), "OrphanedService") {
			t.Fatalf("validateJobConflicts(orphaned Tier-3 Service) err = %v, want clear leftover Service error", err)
		}
		if jobGets != 1 || svcGets != 1 {
			t.Errorf("expected at most 1 query per GVR, got jobGets=%d svcGets=%d", jobGets, svcGets)
		}
		if _, err := orc.getJobStatus("err-svc"); err == nil || !strings.Contains(err.Error(), "apiserver timeout") {
			t.Fatalf("getJobStatus(unexpected Service error) err = %v, want apiserver timeout", err)
		}
	})
}

func TestFindTargetWorkloadForBatchJobAndCustomTemplate(t *testing.T) {
	t.Run("findTargetWorkloadForKind_batch_job_skips_jobset_get_and_uses_job_wording", func(t *testing.T) {
		sawJobSetGet := false
		dyn := &versionTrackingDynamicClient{
			getByGVR: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
				if gvr == jobSetGVR {
					sawJobSetGet = true
				}
				return nil, apierrors.NewNotFound(gvr.GroupResource(), name)
			},
		}
		orc := newTestGKEOrchestrator(NewMockExecutor(nil))
		orc.SetDynamicClient(dyn)
		_, err := orc.findTargetWorkloadForKind("ml", "t3-job", 0, true)
		if sawJobSetGet {
			t.Errorf("findTargetWorkloadForKind(isBatchJob=true) must not query jobSetGVR")
		}
		if err == nil || !strings.Contains(err.Error(), "failed to find Kueue workload for job t3-job") {
			t.Errorf("findTargetWorkloadForKind(isBatchJob=true) err = %v, want 'for job t3-job'", err)
		}
	})

	t.Run("validateResolvedCustomTemplate_checks_job_tmpl_on_auto_fallback", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "job.tmpl"), []byte("{{ invalid"), 0600); err != nil {
			t.Fatal(err)
		}
		orc := &GKEOrchestrator{
			gkeCustomTemplatesPath: dir,
			submissionSession:      submissionSession{addons: addonPlan{resolved: true, jobSetEnabled: false}},
		}
		if err := orc.validateResolvedCustomTemplate(orchestrator.JobDefinition{}); err == nil {
			t.Fatalf("expected invalid custom job.tmpl to fail validateResolvedCustomTemplate")
		}
		if got := orc.resolveWorkloadTemplateName(orchestrator.JobDefinition{
			Pathways: orchestrator.PathwaysJobDefinition{RunSPSWorkload: "sps-1"},
		}); got != k8s.PathwaysJobSetTemplate {
			t.Errorf("resolveWorkloadTemplateName(RunSPSWorkload) = %q, want %q", got, k8s.PathwaysJobSetTemplate)
		}
	})
}

func TestBuildOwnerRefJSONPatchAndRollbackGuards(t *testing.T) {
	t.Run("json_patch_preserves_existing_non_controller_owner_and_skips_conflicts", func(t *testing.T) {
		isCtrl := true
		patch, conflict := buildOwnerRefJSONPatch([]metav1.OwnerReference{{UID: "webhook-uid", Kind: "ConfigMap"}}, "t3-job", "job-uid")
		if conflict != "" || !strings.Contains(string(patch), `"/metadata/ownerReferences/-"`) {
			t.Fatalf("expected JSONPatch append to /metadata/ownerReferences/-, got (%s, %q)", string(patch), conflict)
		}
		if p, c := buildOwnerRefJSONPatch([]metav1.OwnerReference{{UID: "job-uid"}}, "t3-job", "job-uid"); len(p) != 0 || c != "" {
			t.Errorf("expected quiet no-op when jobUID is already present, got (%s, %q)", string(p), c)
		}
		if p, c := buildOwnerRefJSONPatch([]metav1.OwnerReference{{Kind: "Job", Name: "old-job", UID: "other-ctrl", Controller: &isCtrl}}, "t3-job", "job-uid"); len(p) != 0 || !strings.Contains(c, "old-job") {
			t.Errorf("expected conflict owner when another controller ownerRef already exists, got (%s, %q)", string(p), c)
		}
	})

	t.Run("rollback_skips_silently_when_job_exists_and_warns_on_403", func(t *testing.T) {
		mockLive := &MockKubeClient{
			Namespace: "ml",
			Objects: map[string][]unstructured.Unstructured{
				"jobs":     {makeTestOwnedBatchJob("live-job", "1")},
				"services": {makeTestOwnedService("live-job", "1")},
			},
		}
		orcLive := &GKEOrchestrator{namespace: "ml", kubeClient: mockLive}
		snapLive, restoreLive := logging.CaptureForTesting(t)
		orcLive.rollbackPartialBatchJobService("live-job", "c", "l", "p")
		_, warnLive := snapLive()
		restoreLive()
		if len(mockLive.Deleted["services"]) != 0 || warnLive != "" {
			t.Errorf("live job rollback must not delete or warn: deleted=%v warn=%q", mockLive.Deleted, warnLive)
		}

		mockForb := &MockKubeClient{
			Namespace: "ml",
			GetErr:    apierrors.NewForbidden(jobGVR.GroupResource(), "forb-job", errors.New("denied")),
			Objects:   map[string][]unstructured.Unstructured{"services": {makeTestOwnedService("forb-job", "1")}},
		}
		orcForb := &GKEOrchestrator{namespace: "ml", kubeClient: mockForb}
		snapForb, restoreForb := logging.CaptureForTesting(t)
		orcForb.rollbackPartialBatchJobService("forb-job", "c", "l", "p")
		_, warnForb := snapForb()
		restoreForb()
		if len(mockForb.Deleted["services"]) != 0 || !strings.Contains(warnForb, "gcluster job cancel forb-job") {
			t.Errorf("403 rollback must preserve service and warn with cancel hint: deleted=%v warn=%q", mockForb.Deleted, warnForb)
		}
	})
}

func TestAttachOwnerRefConflictWarnsAndBatchList403IsInfo(t *testing.T) {
	dyn := &versionTrackingDynamicClient{
		getByGVR: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
			if gvr == jobGVR {
				return &unstructured.Unstructured{Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": name, "namespace": ns, "uid": "new-job-uid", "labels": map[string]interface{}{workloadLabel: name}},
				}}, nil
			}
			return &unstructured.Unstructured{Object: map[string]interface{}{
				"metadata": map[string]interface{}{
					"name": name, "namespace": ns, "uid": "svc-uid",
					"labels": map[string]interface{}{workloadLabel: name},
					"ownerReferences": []interface{}{
						map[string]interface{}{"kind": "Job", "name": "stale-job", "uid": "old-uid", "controller": true},
					},
				},
			}}, nil
		},
	}
	orc := &GKEOrchestrator{namespace: "ml", dynClient: dyn}
	_ = orc.getKubeClient()
	snap, restore := logging.CaptureForTesting(t)
	orc.attachBatchJobServiceOwnerRefWithTarget("t3-job", "", "", "")
	_, warnLogs := snap()
	restore()
	if !strings.Contains(warnLogs, "already controlled by Job/stale-job") || !strings.Contains(warnLogs, "gcluster job cancel t3-job") {
		t.Errorf("expected conflicting controller warning with cancel hint, got:\n%s", warnLogs)
	}

	listMock := &MockKubeClient{
		Namespace: "ml",
		ListErrs:  map[string]error{"jobs": apierrors.NewForbidden(jobGVR.GroupResource(), "", errors.New("denied"))},
	}
	listOrc := &GKEOrchestrator{kubeClient: listMock}
	snapList, restoreList := logging.CaptureForTesting(t)
	_, err := listOrc.listWorkloadsWithFallback("ml")
	_, listWarn := snapList()
	restoreList()
	if err != nil {
		t.Fatalf("listWorkloadsWithFallback(403 jobs) err = %v, want nil", err)
	}
	if listWarn != "" {
		t.Errorf("403 on secondary batch/v1 Job list should log Info, not Warn; got:\n%s", listWarn)
	}
}

func TestLookupJobSetConflict_GKEForbiddenFallbackAndNoKindMatch(t *testing.T) {
	t.Run("gke_cluster_list_403_falls_back_to_namespaced_get", func(t *testing.T) {
		dyn := &versionTrackingDynamicClient{
			listByGVR: func(gvr schema.GroupVersionResource, _ string, _ metav1.ListOptions) (*unstructured.UnstructuredList, error) {
				if gvr == jobSetGVR {
					return nil, apierrors.NewForbidden(jobSetGVR.GroupResource(), "", errors.New("cluster list denied"))
				}
				return &unstructured.UnstructuredList{}, nil
			},
			getByGVR: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
				if gvr == jobSetGVR && ns == "ml" && name == "gke-js" {
					return &unstructured.Unstructured{Object: map[string]interface{}{
						"metadata": map[string]interface{}{"name": name, "namespace": ns, "uid": "js-1"},
						"spec":     map[string]interface{}{"suspend": false},
					}}, nil
				}
				return nil, apierrors.NewNotFound(gvr.GroupResource(), name)
			},
		}
		orc := &GKEOrchestrator{mode: orchestrator.TypeGKE, namespace: "ml", dynClient: dyn}
		status, err := orc.getJobStatus("gke-js")
		if err != nil || status != "Pending" {
			t.Fatalf("getJobStatus(GKE 403 list -> namespaced get) = (%q, %v), want (Pending, nil)", status, err)
		}
	})

	t.Run("gke_no_kind_match_triggers_strict_tier3_collision_check", func(t *testing.T) {
		noKindErr := &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "jobset.x-k8s.io", Kind: "JobSet"}}
		dyn := &versionTrackingDynamicClient{
			listByGVR: func(gvr schema.GroupVersionResource, _ string, _ metav1.ListOptions) (*unstructured.UnstructuredList, error) {
				if gvr == jobSetGVR {
					return nil, noKindErr
				}
				return &unstructured.UnstructuredList{}, nil
			},
			getByGVR: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
				if gvr == jobGVR && ns == "ml" && name == "collide" {
					return &unstructured.Unstructured{Object: map[string]interface{}{
						"metadata": map[string]interface{}{"name": name, "namespace": ns, "labels": map[string]interface{}{"app": "other"}},
					}}, nil
				}
				return nil, apierrors.NewNotFound(gvr.GroupResource(), name)
			},
		}
		orc := &GKEOrchestrator{mode: orchestrator.TypeGKE, namespace: "ml", dynClient: dyn}
		if _, err := orc.getJobStatus("collide"); err == nil || !strings.Contains(err.Error(), "not managed by gcluster") {
			t.Fatalf("getJobStatus(NoKindMatch + unowned batch Job) err = %v, want collision error", err)
		}
	})
}

func TestAttachOwnerRef_SkipsJobSetOwnerRefService(t *testing.T) {
	patchCalls := 0
	dyn := &versionTrackingDynamicClient{
		getByGVR: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
			if gvr == jobGVR {
				return &unstructured.Unstructured{Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": name, "namespace": ns, "uid": "job-uid", "labels": map[string]interface{}{workloadLabel: name}},
				}}, nil
			}
			return &unstructured.Unstructured{Object: map[string]interface{}{
				"metadata": map[string]interface{}{
					"name": name, "namespace": ns, "uid": "svc-uid",
					"labels": map[string]interface{}{workloadLabel: name},
					"ownerReferences": []interface{}{
						map[string]interface{}{"apiVersion": "jobset.x-k8s.io/v1alpha2", "kind": "JobSet", "name": name, "uid": "js-uid"},
					},
				},
			}}, nil
		},
		patchByGVR: func(schema.GroupVersionResource, string, string, types.PatchType, []byte) (*unstructured.Unstructured, error) {
			patchCalls++
			return &unstructured.Unstructured{}, nil
		},
	}
	orc := &GKEOrchestrator{namespace: "ml", dynClient: dyn}
	_ = orc.getKubeClient()
	orc.attachBatchJobServiceOwnerRefWithTarget("t3-job", "", "", "")
	if patchCalls != 0 {
		t.Errorf("expected 0 Patch calls on JobSet-ownerRef Service, got %d", patchCalls)
	}
}

func TestAwaitDirectPermanentFailFastAndParseBatchJobInfo(t *testing.T) {
	origSleep := directAwaitSleep
	sleepCalls := 0
	directAwaitSleep = func(time.Duration) { sleepCalls++ }
	t.Cleanup(func() { directAwaitSleep = origSleep })

	mockExec := NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl get job forbidden-job -n ml -o json --request-timeout=10s": {{ExitCode: 1, Stderr: `Error from server (Forbidden): jobs.batch "forbidden-job" is forbidden`}},
		"kubectl get job empty-job -n ml -o json --request-timeout=10s":     {{ExitCode: 0, Stdout: ""}},
		"kubectl get job bad-json -n ml -o json --request-timeout=10s":      {{ExitCode: 0, Stdout: "{bad"}},
	})
	orc := newTestGKEOrchestrator(mockExec)
	orc.submissionSession = submissionSession{addons: addonPlan{resolved: true, jobSetEnabled: false}}
	if err := orc.awaitWorkloadDirect("forbidden-job", "c", "ml", "1m", ""); err == nil || !k8s.IsForbiddenError(err) {
		t.Fatalf("awaitWorkloadDirect(403) err = %v, want Forbidden", err)
	}
	if sleepCalls != 0 {
		t.Errorf("permanent 403 await error must fail fast without sleeping, got %d sleeps", sleepCalls)
	}
	if _, err := orc.getBatchJobInfo("ml", "empty-job"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("getBatchJobInfo(empty stdout) err = %v, want not found", err)
	}
	if _, err := orc.getBatchJobInfo("ml", "bad-json"); err == nil || !strings.Contains(err.Error(), "failed to parse") {
		t.Errorf("getBatchJobInfo(malformed JSON) err = %v, want parse error", err)
	}

	info := parseBatchJobInfo(batchv1.Job{
		Status: batchv1.JobStatus{
			Conditions: []batchv1.JobCondition{
				{Type: batchv1.JobComplete, Status: corev1.ConditionFalse},
				{Type: batchv1.JobFailed, Status: corev1.ConditionTrue},
				{Type: batchv1.JobSuspended, Status: corev1.ConditionTrue},
			},
		},
	})
	if info.terminalState != "Failed" || !info.suspended {
		t.Errorf("parseBatchJobInfo = %+v, want terminalState=Failed and suspended=true", info)
	}
}

func TestStrictTier3ConflictAgainstJobSetOwnedObjects(t *testing.T) {
	dyn := &versionTrackingDynamicClient{
		getByGVR: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
			if gvr == jobGVR && name == "train-main-0" {
				return &unstructured.Unstructured{Object: map[string]interface{}{
					"metadata": map[string]interface{}{
						"name": name, "namespace": ns,
						"labels": map[string]interface{}{"jobset.sigs.k8s.io/jobset-name": "train"},
					},
				}}, nil
			}
			if gvr == serviceGVR && name == "train-svc" {
				return &unstructured.Unstructured{Object: map[string]interface{}{
					"metadata": map[string]interface{}{
						"name": name, "namespace": ns,
						"labels": map[string]interface{}{"jobset.sigs.k8s.io/jobset-name": "train"},
					},
				}}, nil
			}
			return nil, apierrors.NewNotFound(gvr.GroupResource(), name)
		},
	}
	orc := newTestGKEOrchestrator(NewMockExecutor(nil))
	orc.namespace = "ml"
	orc.addons = addonPlan{resolved: true, jobSetEnabled: false}
	orc.SetDynamicClient(dyn)
	if _, err := orc.getJobStatus("train-main-0"); err == nil || !strings.Contains(err.Error(), "not managed by gcluster") {
		t.Errorf("strict Tier-3 must reject colliding JobSet-owned child Job, got %v", err)
	}
	if _, err := orc.getJobStatus("train-svc"); err == nil || !strings.Contains(err.Error(), "Kubernetes Service named") {
		t.Errorf("strict Tier-3 must reject colliding JobSet-owned Service, got %v", err)
	}
}

func TestNamespacedMissingCRD404TriggersStrictBatchJobCheck(t *testing.T) {
	dyn := &versionTrackingDynamicClient{
		getByGVR: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
			if gvr == jobSetGVR {
				return nil, &apierrors.StatusError{ErrStatus: metav1.Status{
					Status:  metav1.StatusFailure,
					Reason:  metav1.StatusReasonNotFound,
					Message: "the server could not find the requested resource (get jobsets.jobset.x-k8s.io taken)",
				}}
			}
			if gvr == jobGVR && name == "taken" {
				return &unstructured.Unstructured{Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": name, "namespace": ns},
				}}, nil
			}
			return nil, apierrors.NewNotFound(gvr.GroupResource(), name)
		},
	}
	orc := newTestGKEOrchestrator(NewMockExecutor(nil))
	orc.mode = orchestrator.TypeK8s
	orc.namespace = "ml"
	orc.SetDynamicClient(dyn)
	if _, err := orc.getJobStatus("taken"); err == nil || !strings.Contains(err.Error(), "not managed by gcluster") {
		t.Errorf("namespaced missing-CRD 404 must run strict batch Job conflict check, got %v", err)
	}
}

func TestResolveHostNetwork_TypeK8sPreservesHostNetworkWithServiceAccount(t *testing.T) {
	if !resolveHostNetwork(ManifestOptions{ServiceAccountName: "my-sa"}, true, false, false) {
		t.Errorf("TypeK8s TPU job with --service-account must keep hostNetwork=true")
	}
	if resolveHostNetwork(ManifestOptions{ServiceAccountName: "my-sa"}, true, false, true) {
		t.Errorf("GKE TPU job with --service-account must disable hostNetwork for Workload Identity")
	}
	if !resolveHostNetwork(ManifestOptions{}, true, false, true) {
		t.Errorf("GKE TPU job without --service-account must keep hostNetwork=true")
	}
}

func TestStorageManager_TypeK8sSkipsGCSFuseSidecar(t *testing.T) {
	mockExec := NewMockExecutor(nil)
	k8sKC := &MockKubeClient{
		Namespace: "default",
		GetCounts: map[string]int{},
		Objects: map[string][]unstructured.Unstructured{
			"persistentvolumeclaims": {testPVCObject("default", "shared-pvc", "pv-shared", "standard", gcsFuseCSIDriver)},
		},
	}
	k8sOrc := newTestGKEOrchestrator(mockExec)
	k8sOrc.mode = orchestrator.TypeK8s
	k8sOrc.kubeClient = k8sKC
	k8sSM := &StorageManager{orchestrator: k8sOrc}
	if k8sSM.pvcNeedsGCSFuseSidecar("shared-pvc", orchestrator.JobDefinition{}, &mountBuildState{}) {
		t.Errorf("TypeK8s must never inject GCSFuse sidecar for PVCs")
	}
	if len(k8sKC.GetCounts) != 0 || len(mockExec.calls) != 0 {
		t.Errorf("TypeK8s pvcNeedsGCSFuseSidecar made unexpected calls: kube=%v exec=%v", k8sKC.GetCounts, mockExec.calls)
	}

	// GKE dry-run must still inspect PVCs so gke-gcsfuse/volumes is preserved in dry-run manifests.
	gkeOrc := newTestGKEOrchestrator(NewMockExecutor(nil))
	gkeOrc.mode = orchestrator.TypeGKE
	gkeOrc.kubeClient = &MockKubeClient{
		Namespace: "default",
		Objects: map[string][]unstructured.Unstructured{
			"persistentvolumeclaims": {testPVCObject("default", "my-gcs-pvc", "pv-gcs", "standard", gcsFuseCSIDriver)},
		},
	}
	gkeSM := &StorageManager{orchestrator: gkeOrc}
	if !gkeSM.pvcNeedsGCSFuseSidecar("my-gcs-pvc", orchestrator.JobDefinition{DryRunManifest: "/tmp/out.yaml"}, &mountBuildState{}) {
		t.Errorf("GKE dry-run must still emit gke-gcsfuse/volumes for GCSFuse-backed PVC")
	}
}

func TestSchemeGKETPUNodeSelector_PrefersObservedLabel(t *testing.T) {
	tpuPool := k8s.PoolCapacity{
		MachineType:            "ct5l-hightpu-8t",
		IsTPU:                  true,
		TPUType:                "v5e",
		TPUsPerNode:            8,
		GKETPUAcceleratorLabel: "tpu-v5-lite-device",
		InstanceTypeLabel:      "ct5l-hightpu-8t",
		NodePoolName:           "v5e-pool",
		ReadyNodes:             1,
	}
	orc := &GKEOrchestrator{
		mode: orchestrator.TypeK8s,
		submissionSession: submissionSession{
			inventory: &k8s.Inventory{
				LabelScheme: k8s.SchemeGKE,
				PoolNames:   []string{"v5e-pool"},
				Pools:       map[string]k8s.PoolCapacity{"v5e-pool": tpuPool},
			},
		},
	}
	selYAML, err := orc.buildNodeSelectorWithProfile(SchedulingOptions{Topology: "2x4", IsTPU: true}, orchestrator.JobDefinition{MachineType: "ct5l-hightpu-8t"}, JobProfile{IsTPU: true, K8sPool: &tpuPool, CapacityCount: 8})
	if err != nil {
		t.Fatalf("buildNodeSelectorWithProfile(ct5l-hightpu-8t on SchemeGKE) err = %v", err)
	}
	if !strings.Contains(selYAML, "cloud.google.com/gke-tpu-accelerator: tpu-v5-lite-device") {
		t.Errorf("expected observed gke-tpu-accelerator label tpu-v5-lite-device, got:\n%s", selYAML)
	}
	if strings.Contains(selYAML, "cloud.google.com/gke-tpu-accelerator: ct5l-hightpu-8t") {
		t.Errorf("must not emit raw ct5l-hightpu-8t into gke-tpu-accelerator:\n%s", selYAML)
	}

	// ExplicitMode (no matched pool) falls back to static machine map.
	explicitOrc := &GKEOrchestrator{
		mode:              orchestrator.TypeK8s,
		submissionSession: submissionSession{inventory: &k8s.Inventory{LabelScheme: k8s.SchemeGKE, ExplicitMode: true}},
	}
	explicitYAML, err := explicitOrc.buildNodeSelectorWithProfile(SchedulingOptions{Topology: "2x2", IsTPU: true}, orchestrator.JobDefinition{MachineType: "ct6e-standard-4t"}, JobProfile{IsTPU: true, CapacityCount: 4})
	if err != nil {
		t.Fatalf("buildNodeSelectorWithProfile(explicit SchemeGKE TPU) err = %v", err)
	}
	if !strings.Contains(explicitYAML, "cloud.google.com/gke-tpu-accelerator: tpu-v6e-slice") {
		t.Errorf("expected static map fallback tpu-v6e-slice when no pool matched, got:\n%s", explicitYAML)
	}

	// Matched SchemeGKE TPU pool without gke-tpu-accelerator label falls back to observed instance-type label.
	unlabeledTPUPool := k8s.PoolCapacity{
		MachineType:       "ct5l-hightpu-8t",
		IsTPU:             true,
		TPUType:           "v5e",
		TPUsPerNode:       8,
		InstanceTypeLabel: "ct5l-hightpu-8t",
		ReadyNodes:        1,
	}
	fallbackYAML, err := orc.buildNodeSelectorWithProfile(SchedulingOptions{Topology: "2x4", IsTPU: true}, orchestrator.JobDefinition{MachineType: "ct5l-hightpu-8t"}, JobProfile{IsTPU: true, K8sPool: &unlabeledTPUPool, CapacityCount: 8})
	if err != nil {
		t.Fatalf("buildNodeSelectorWithProfile(unlabeled SchemeGKE TPU pool) err = %v", err)
	}
	if strings.Contains(fallbackYAML, "cloud.google.com/gke-tpu-accelerator") || !strings.Contains(fallbackYAML, "node.kubernetes.io/instance-type: ct5l-hightpu-8t") {
		t.Errorf("unlabeled SchemeGKE TPU pool should fall back to observed instance-type, got:\n%s", fallbackYAML)
	}
}

func TestObservedNodeSelector_PreservesPipeAffinityAndEmitsForCPUGPUOnTPUSlice(t *testing.T) {
	tpuSliceOrc := &GKEOrchestrator{
		mode: orchestrator.TypeK8s,
		submissionSession: submissionSession{
			inventory: &k8s.Inventory{
				LabelScheme: k8s.SchemeTPUSlice,
				PoolNames:   []string{"gpu-a100", "cpu-pool"},
				Pools: map[string]k8s.PoolCapacity{
					"gpu-a100": {MachineType: "a2-highgpu-8g", IsGPU: true, GPUsPerNode: 8, GPUResourceName: "nvidia.com/gpu", InstanceTypeLabel: "a2-highgpu-8g", GPUProductLabel: "NVIDIA-A100-SXM4-80GB", ReadyNodes: 2},
					"cpu-pool": {MachineType: "n2-standard-16", InstanceTypeLabel: "n2-standard-16", ReadyNodes: 2},
				},
			},
		},
	}

	// GPU job on a SchemeTPUSlice cluster with pipe-delimited affinity on instance-type:
	// must NOT overwrite instance-type in nodeSelector, while still emitting observed GPU product label.
	gpuPool := tpuSliceOrc.inventory.Pools["gpu-a100"]
	sel := map[string]string{}
	schedOpts := SchedulingOptions{
		NodeAffinityLabels: map[string]string{k8s.InstanceTypeLabel: "a2-highgpu-8g|a2-ultragpu-8g"},
	}
	err := tpuSliceOrc.applyPlatformNodeSelectorLabels(sel, schedOpts, JobProfile{K8sPool: &gpuPool}, "nvidia-a100-80gb", "", "a2-highgpu-8g", false, true, false)
	if err != nil {
		t.Fatalf("applyPlatformNodeSelectorLabels(GPU on SchemeTPUSlice) err = %v", err)
	}
	if _, leaked := sel[k8s.InstanceTypeLabel]; leaked {
		t.Errorf("nodeSelector leaked pipe-affinity key %s: %v", k8s.InstanceTypeLabel, sel)
	}
	if sel[k8s.NvidiaGPUProductLabel] != "NVIDIA-A100-SXM4-80GB" {
		t.Errorf("GPU on SchemeTPUSlice missing observed product label: %v", sel)
	}

	// CPU job on SchemeTPUSlice cluster emits observed instance-type selector.
	cpuPool := tpuSliceOrc.inventory.Pools["cpu-pool"]
	cpuSel := map[string]string{}
	if err := tpuSliceOrc.applyPlatformNodeSelectorLabels(cpuSel, SchedulingOptions{}, JobProfile{IsCPUMachine: true, K8sPool: &cpuPool}, "", "", "n2-standard-16", false, false, true); err != nil {
		t.Fatalf("applyPlatformNodeSelectorLabels(CPU on SchemeTPUSlice) err = %v", err)
	}
	if cpuSel[k8s.InstanceTypeLabel] != "n2-standard-16" {
		t.Errorf("CPU on SchemeTPUSlice nodeSelector = %v, want %s=n2-standard-16", cpuSel, k8s.InstanceTypeLabel)
	}
}

func TestSchemeGKEGPUNodeSelector_NoSyntheticOrSlashLabels(t *testing.T) {
	migPool := k8s.PoolCapacity{
		MachineType:       "a2-highgpu-1g",
		NodePoolName:      "mig-pool",
		IsGPU:             true,
		GPUsPerNode:       7,
		GPUType:           "nvidia.com/mig-1g.5gb",
		GPUResourceName:   "nvidia.com/mig-1g.5gb",
		InstanceTypeLabel: "a2-highgpu-1g",
		GPUProductLabel:   "NVIDIA-A100-SXM4-40GB",
		ReadyNodes:        2,
	}
	orc := &GKEOrchestrator{
		mode: orchestrator.TypeK8s,
		submissionSession: submissionSession{
			inventory: &k8s.Inventory{
				LabelScheme: k8s.SchemeGKE,
				PoolNames:   []string{"mig"},
				Pools:       map[string]k8s.PoolCapacity{"mig": migPool},
			},
		},
	}
	selYAML, err := orc.buildNodeSelectorWithProfile(SchedulingOptions{}, orchestrator.JobDefinition{MachineType: "a2-highgpu-1g"}, JobProfile{K8sPool: &migPool, CapacityCount: 7, GPUResourceName: "nvidia.com/mig-1g.5gb"})
	if err != nil {
		t.Fatalf("buildNodeSelectorWithProfile(MIG on SchemeGKE) err = %v", err)
	}
	if strings.Contains(selYAML, "cloud.google.com/gke-accelerator") {
		t.Errorf("MIG pool without gke-accelerator label must not emit cloud.google.com/gke-accelerator:\n%s", selYAML)
	}
	if !strings.Contains(selYAML, "nvidia.com/gpu.product: NVIDIA-A100-SXM4-40GB") {
		t.Errorf("MIG pool on SchemeGKE should fall back to observed product label:\n%s", selYAML)
	}

	// ExplicitMode with nvidia.com/mig-1g.5gb must never emit '/' in cloud.google.com/gke-accelerator.
	explicitOrc := &GKEOrchestrator{
		mode: orchestrator.TypeK8s,
		submissionSession: submissionSession{
			inventory: &k8s.Inventory{LabelScheme: k8s.SchemeGKE, ExplicitMode: true},
		},
	}
	explicitYAML, err := explicitOrc.buildNodeSelectorWithProfile(SchedulingOptions{}, orchestrator.JobDefinition{MachineType: "nvidia.com/mig-1g.5gb"}, JobProfile{CapacityCount: 1, GPUResourceName: "nvidia.com/mig-1g.5gb"})
	if err != nil || strings.Contains(explicitYAML, "cloud.google.com/gke-accelerator") {
		t.Errorf("ExplicitMode nvidia.com/mig-1g.5gb emitted invalid selector: %q (err=%v)", explicitYAML, err)
	}
}

func TestMultiSliceTPUSliceJobSet_ExclusiveTopologyCardinalityAndTypoFailFast(t *testing.T) {
	orc, _ := makeTPUSliceK8sSubmitOrchestrator(t, false)
	// Add second identical READY 2x2x2 slice to test pipe-delimited multi-slice JobSet.
	mk := orc.kubeClient.(*MockKubeClient)
	mk.Objects["slices"] = append(mk.Objects["slices"], unstructured.Unstructured{Object: map[string]interface{}{
		"metadata": map[string]interface{}{"name": "ready-2x2x2-b"},
		"spec":     map[string]interface{}{"type": "tpu7x", "topology": "2x2x2"},
		"status": map[string]interface{}{
			"conditions": []interface{}{
				map[string]interface{}{"type": "Ready", "status": "True", "reason": "SliceReady"},
			},
		},
	}})

	outPath := filepath.Join(t.TempDir(), "multi-slice.yaml")
	if err := orc.SubmitJob(orchestrator.JobDefinition{
		WorkloadName:   "tpu-multi",
		ClusterName:    "tpu-slice-cluster",
		GKENamespace:   "ml-ns",
		ImageName:      "registry.local/jax:v1",
		CommandToRun:   "python3 train.py",
		NumSlices:      2,
		NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "ready-2x2x2|ready-2x2x2-b"},
		DryRunManifest: outPath,
	}); err != nil {
		t.Fatalf("multi-slice JobSet SubmitJob err = %v", err)
	}
	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "alpha.jobset.sigs.k8s.io/exclusive-topology: "+k8s.TPUSliceNameLabel) {
		t.Errorf("multi-slice SchemeTPUSlice JobSet missing exclusive-topology annotation:\n%s", string(raw))
	}

	// Cardinality guard: --num-slices=2 with single slice (or duplicate) fails fast.
	orc2, _ := makeTPUSliceK8sSubmitOrchestrator(t, false)
	if err := orc2.SubmitJob(orchestrator.JobDefinition{
		WorkloadName:   "tpu-short",
		ClusterName:    "tpu-slice-cluster",
		GKENamespace:   "ml-ns",
		ImageName:      "registry.local/jax:v1",
		CommandToRun:   "python3 train.py",
		NumSlices:      2,
		NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "ready-2x2x2|ready-2x2x2"},
		DryRunManifest: filepath.Join(t.TempDir(), "short.yaml"),
	}); err == nil || !strings.Contains(err.Error(), "requires at least 2 distinct READY slices") {
		t.Errorf("--num-slices=2 with duplicate slice err = %v, want distinct slice count error", err)
	}

	// Typo slice without --topology fails with "does not exist", NOT "--topology is required".
	orc3, _ := makeTPUSliceK8sSubmitOrchestrator(t, false)
	if err := orc3.SubmitJob(orchestrator.JobDefinition{
		WorkloadName:   "tpu-typo",
		ClusterName:    "tpu-slice-cluster",
		GKENamespace:   "ml-ns",
		ComputeType:    "tpu7x",
		ImageName:      "registry.local/jax:v1",
		CommandToRun:   "python3 train.py",
		NumSlices:      1,
		NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "typo-slice"},
		DryRunManifest: filepath.Join(t.TempDir(), "typo.yaml"),
	}); err == nil || !strings.Contains(err.Error(), `TPU slice "typo-slice" does not exist`) {
		t.Errorf("typo slice without --topology err = %v, want 'does not exist'", err)
	}
}

func TestInitializeK8sJobSubmission_ValidatesResolvedCustomTemplate(t *testing.T) {
	tplDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tplDir, "job.tmpl"), []byte("{{ .InvalidUnclosed"), 0600); err != nil {
		t.Fatal(err)
	}
	// Simulate JobSet and Kueue absent at runtime (GCLUSTER_DISABLE_JOBSET unset).
	mockExec := NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl get --raw /apis/" + k8s.TPUSliceAPIGroupVersion: {{ExitCode: 0, Stdout: "{}"}},
	})
	orc := newTestGKEOrchestrator(mockExec)
	orc.mode = orchestrator.TypeK8s
	orc.kubeContext = "tier3-tpl-ctx"
	orc.k8sCluster = "tpu-slice-cluster"
	orc.gkeCustomTemplatesPath = tplDir
	orc.kubeClient = &MockKubeClient{
		Namespace: "ml-ns",
		Objects:   map[string][]unstructured.Unstructured{"namespaces": {testNamespaceObject("ml-ns")}},
	}
	job := orchestrator.JobDefinition{
		WorkloadName:   "bad-tpl",
		ClusterName:    "tpu-slice-cluster",
		GKENamespace:   "ml-ns",
		DryRunManifest: filepath.Join(t.TempDir(), "out.yaml"),
	}
	if err := orc.initializeK8sJobSubmission(&job); err == nil || !strings.Contains(err.Error(), "job.tmpl") {
		t.Fatalf("initializeK8sJobSubmission(broken custom job.tmpl) err = %v, want job.tmpl validation error", err)
	}
}

func TestGKELocalPreflight_RejectsTPUNumNodesBeforeClusterAccess(t *testing.T) {
	mockExec := NewMockExecutor(nil)
	orc := newTestGKEOrchestrator(mockExec)
	orc.mode = orchestrator.TypeGKE
	sm := &StorageManager{orchestrator: orc}
	for _, ct := range []string{"v6e-8", "ct6e-standard-4t", "tpu7x"} {
		err := orc.validateSubmitLocalPreflight(sm, orchestrator.JobDefinition{ComputeType: ct, NumNodesSpecified: true, NumSlices: 1})
		if !errors.Is(err, errTPUNumNodes) {
			t.Errorf("GKE preflight(%q, --num-nodes) err = %v, want errTPUNumNodes", ct, err)
		}
	}
	if len(mockExec.calls) != 0 || len(mockExec.timeouts) != 0 {
		t.Errorf("GKE preflight executed commands %v, want none before rejecting --num-nodes", mockExec.calls)
	}

	for _, job := range []orchestrator.JobDefinition{
		{ComputeType: "v6e-8", NumSlices: 1},
		{ComputeType: "n2-standard-32", NumNodesSpecified: true, NumSlices: 1},
		{ComputeType: "nvidia-l4", NumNodesSpecified: true, NumSlices: 1},
	} {
		if err := validateGKETPUNumNodes(job); err != nil {
			t.Errorf("validateGKETPUNumNodes(%+v) err = %v, want nil", job, err)
		}
	}

	k8sOrc := newTestGKEOrchestrator(NewMockExecutor(nil))
	k8sOrc.mode = orchestrator.TypeK8s
	err := k8sOrc.validateSubmitLocalPreflight(&StorageManager{orchestrator: k8sOrc}, orchestrator.JobDefinition{ComputeType: "v6e-8", NumNodesSpecified: true, NumSlices: 1})
	if errors.Is(err, errTPUNumNodes) {
		t.Errorf("k8s preflight err = %v; TPU --num-nodes must be checked after node discovery in k8s mode", err)
	}
}

func TestValidateSubmitLocalPreflight_CPURequests(t *testing.T) {
	if (ManifestOptions{IsCPUMachine: true, IsPathwaysJob: true, CPURequest: "4"}).isFractionalCPU() {
		t.Errorf("isFractionalCPU() = true for Pathways job, want false")
	}

	for _, tc := range []struct {
		name    string
		job     orchestrator.JobDefinition
		wantErr string
	}{
		{
			name:    "invalid --cpu quantity fails before cluster calls",
			job:     orchestrator.JobDefinition{ComputeType: "n2d-standard-64", CPURequest: "bogus"},
			wantErr: "invalid --cpu quantity",
		},
		{
			name:    "invalid --memory quantity fails before cluster calls",
			job:     orchestrator.JobDefinition{ComputeType: "n2d-standard-64", MemoryRequest: "-1Gi"},
			wantErr: "--memory must be a positive Kubernetes quantity",
		},
		{
			name:    "Pathways job with --cpu fails before cluster calls",
			job:     orchestrator.JobDefinition{ComputeType: "v6e-8", CPURequest: "4", IsPathwaysJob: true},
			wantErr: "non-Pathways CPU workloads",
		},
		{
			name:    "SPS Pathways job with --memory fails before SPS calls",
			job:     orchestrator.JobDefinition{ComputeType: "v6e-8", MemoryRequest: "16Gi", Pathways: orchestrator.PathwaysJobDefinition{RunSPSWorkload: "sps-1"}},
			wantErr: "non-Pathways CPU workloads",
		},
		{
			name:    "v5lite-8 TPU shorthand with --cpu fails locally",
			job:     orchestrator.JobDefinition{ComputeType: "v5lite-8", CPURequest: "4"},
			wantErr: "not accelerator compute type \"v5lite-8\"",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mockExec := NewMockExecutor(nil)
			orc := newTestGKEOrchestrator(mockExec)
			sm := &StorageManager{orchestrator: orc}
			err := orc.validateSubmitLocalPreflight(sm, tc.job)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("validateSubmitLocalPreflight() err = %v, want substring %q", err, tc.wantErr)
			}
			if len(mockExec.calls) != 0 {
				t.Errorf("expected 0 shell calls during local preflight, got %v", mockExec.calls)
			}
		})
	}
}

func TestGenerateAndApplyJobManifest_PreApplyValidationAndPolicyWarning(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	t.Run("pre-apply manifest validation failure skips rollback", func(t *testing.T) {
		tmplDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(tmplDir, "job.tmpl"), []byte("{{- /* .RenderBlock */ -}}\napiVersion: batch/v1\nkind: Job\nmetadata: [invalid\n"), 0644); err != nil {
			t.Fatalf("write invalid custom job.tmpl: %v", err)
		}
		mockExec := NewMockExecutor(nil)
		mockClient := &MockKubeClient{
			Namespace: "ml",
			Objects: map[string][]unstructured.Unstructured{
				"services": {makeTestOwnedService("t3-cpu", "1")},
			},
		}
		orc := newTestGKEOrchestrator(mockExec)
		orc.namespace = "ml"
		orc.kubeClient = mockClient
		orc.gkeCustomTemplatesPath = tmplDir
		orc.machineCapCache["n2d-standard-64:us-central1-a"] = MachineTypeCap{GuestCpus: 64, MemoryMb: 262144}

		opts := ManifestOptions{
			WorkloadName: "t3-cpu", FullImageName: "img:v1", CommandToRun: "python3 app.py",
			ComputeType: "n2d-standard-64", MachineType: "n2d-standard-64", ClusterLocation: "us-central1-a",
			NumSlices: 1, NodesPerSlice: 1, ParallelContainers: 1,
			CPURequest: "4", MemoryRequest: "16Gi",
			TtlSecondsAfterFinished: 3600, TerminationGracePeriodSeconds: 30,
		}
		profile := JobProfile{IsCPUMachine: true, CapacityCount: 64, MemoryMb: 262144}

		snap, restore := logging.CaptureForTesting(t)
		defer restore()
		err := orc.generateAndApplyJobManifest(opts, profile, "", "clus-1", "proj-1")
		restore()
		_, warnLogs := snap()

		if err == nil {
			t.Fatalf("generateAndApplyJobManifest() expected manifest validation error, got nil")
		}
		if applied := commandsWithPrefix(mockExec, "kubectl apply"); len(applied) != 0 {
			t.Errorf("expected 0 kubectl apply calls on pre-apply validation failure, got %v", applied)
		}
		if len(mockClient.Applied) != 0 {
			t.Errorf("expected 0 in-process ApplyResource calls on pre-apply validation failure, got %+v", mockClient.Applied)
		}
		if len(mockClient.Deleted["services"]) != 0 {
			t.Errorf("pre-apply validation failure must not roll back pre-existing Service, deleted=%v", mockClient.Deleted)
		}
		if warnLogs != "" {
			t.Errorf("expected no rollback warning on pre-apply validation failure, got:\n%s", warnLogs)
		}
	})

	t.Run("tight LimitRange logs warning and proceeds to in-process apply", func(t *testing.T) {
		mockExec := NewMockExecutor(nil)
		orc := newTestGKEOrchestrator(mockExec)
		orc.namespace = "ml"
		kc := &MockKubeClient{
			Namespace: "ml",
			Objects: map[string][]unstructured.Unstructured{
				"limitranges": {testUnstructuredFromJSON(t, `{"metadata":{"name":"tight-lr","namespace":"ml"},"spec":{"limits":[{"type":"Container","default":{"memory":"8Gi"}}]}}`)},
			},
		}
		orc.kubeClient = kc
		orc.machineCapCache["n2d-standard-64:us-central1-a"] = MachineTypeCap{GuestCpus: 64, MemoryMb: 262144}

		opts := ManifestOptions{
			WorkloadName: "t3-cpu", FullImageName: "img:v1", CommandToRun: "python3 app.py",
			ComputeType: "n2d-standard-64", MachineType: "n2d-standard-64", ClusterLocation: "us-central1-a",
			NumSlices: 1, NodesPerSlice: 1, ParallelContainers: 1,
			CPURequest: "4", MemoryRequest: "16Gi",
			TtlSecondsAfterFinished: 3600, TerminationGracePeriodSeconds: 30,
		}
		profile := JobProfile{IsCPUMachine: true, CapacityCount: 64, MemoryMb: 262144}

		snap, restore := logging.CaptureForTesting(t)
		defer restore()
		err := orc.generateAndApplyJobManifest(opts, profile, "", "clus-1", "proj-1")
		restore()
		_, warnLogs := snap()

		if err != nil {
			t.Fatalf("generateAndApplyJobManifest() unexpected err = %v", err)
		}
		if !strings.Contains(warnLogs, `LimitRange "tight-lr" default memory limit (8Gi)`) {
			t.Errorf("expected LimitRange warning in logs, got:\n%s", warnLogs)
		}
		if len(kc.Applied) != 2 || kc.Applied[0].GVR != serviceGVR || kc.Applied[1].GVR != jobGVR {
			t.Errorf("expected Service then Job in-process apply after warning-only policy preflight, got %+v", kc.Applied)
		}
		if applied := commandsWithPrefix(mockExec, "kubectl apply"); len(applied) != 0 {
			t.Errorf("expected 0 kubectl apply subprocesses, got %v", applied)
		}
	})
}

func TestGenerateAndApplyJobManifest_LocalWriteFailureSkipsRollback(t *testing.T) {
	badHome := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(badHome, []byte("blocker"), 0644); err != nil {
		t.Fatalf("write blocker file: %v", err)
	}
	t.Setenv("HOME", badHome)
	t.Setenv("USERPROFILE", badHome)

	mockExec := NewMockExecutor(nil)
	mockClient := &MockKubeClient{
		Namespace: "ml",
		Objects: map[string][]unstructured.Unstructured{
			"services": {makeTestOwnedService("t3-cpu", "1")},
		},
	}
	orc := newTestGKEOrchestrator(mockExec)
	orc.namespace = "ml"
	orc.kubeClient = mockClient
	orc.machineCapCache["n2d-standard-64:us-central1-a"] = MachineTypeCap{GuestCpus: 64, MemoryMb: 262144}

	opts := ManifestOptions{
		WorkloadName: "t3-cpu", FullImageName: "img:v1", CommandToRun: "python3 app.py",
		ComputeType: "n2d-standard-64", MachineType: "n2d-standard-64", ClusterLocation: "us-central1-a",
		NumSlices: 1, NodesPerSlice: 1, ParallelContainers: 1,
		CPURequest: "4", MemoryRequest: "16Gi",
		TtlSecondsAfterFinished: 3600, TerminationGracePeriodSeconds: 30,
	}
	profile := JobProfile{IsCPUMachine: true, CapacityCount: 64, MemoryMb: 262144}
	if err := orc.generateAndApplyJobManifest(opts, profile, "", "clus-1", "proj-1"); err == nil || !strings.Contains(err.Error(), "failed to create directory for generated manifests") {
		t.Fatalf("generateAndApplyJobManifest() err = %v, want local write directory error", err)
	}
	if len(mockClient.Applied) != 0 {
		t.Errorf("local write failure must make 0 apply calls, got %d", len(mockClient.Applied))
	}
	if len(mockClient.Deleted["services"]) != 0 {
		t.Errorf("local write failure before apply must not roll back Service, deleted=%v", mockClient.Deleted)
	}
}

func TestSubmissionSessionReset_ClearsAllSessionCaches(t *testing.T) {
	t.Parallel()
	orc := newTestGKEOrchestrator(NewMockExecutor(nil))
	orc.capacity = ClusterCapacity{Flavors: map[string]FlavorCapacity{"f": {CPUs: 4}}}
	orc.addons = addonPlan{resolved: true, jobSetEnabled: true, kueueEnabled: true}
	orc.inventory = &k8s.Inventory{LabelScheme: k8s.SchemeGKE}
	orc.jobSetAPIProbed = true
	orc.jobSetAPIPresent = true
	orc.jobSetAPIContext = "ctx-1"
	orc.tpuSliceAPIChecked = true
	orc.tpuSliceAPIPresent = true
	orc.tpuSliceAPIContext = "ctx-1"
	orc.dynamicSlicingCache = map[string]bool{"tpu7x:2x2x1": true}
	orc.staticSlicingCache = map[string]bool{"ct6e-2x2": true}
	orc.topologyCache = map[string]cachedTopology{"v6e-8::ct6e-standard-4t": {topology: "2x2", isDynamicSlicing: true}}
	orc.resourcePolicyCache = map[string]resourcePolicyCacheEntry{"pol": {policy: &GCEWorkloadPolicy{Name: "pol"}}}
	orc.acceleratorToMachineType = map[string]string{"nvidia-l4": "g2-standard-12"}
	orc.resolvedHeadNodePool = "head-np"
	orc.machineTypeToThreadsPerCore = map[string]string{"n2-standard-16": "1"}
	orc.inspectedPVCs = map[string]pvcInspectResult{"default/pvc": {volumeName: "pv-1"}}
	orc.nfsAuthChecked = true
	orc.capacityResolved = true
	orc.capacityLocation = "us-central1-a"
	orc.kueueAPIVer = kueueFallbackAPIVersion
	orc.kueueTopologyAPIVer = kueueTopologyAlphaAPIVersion
	orc.localQueueClusterQueues["default/lq-1"] = "cq-1"
	orc.discoveredTopologiesCache["tpu-v6e-slice:ct6e-standard-4t"] = map[string]bool{"2x2": true}
	orc.sliceAdmissionCheckChecked = true
	orc.sliceAdmissionCheckDetected = true
	orc.sliceAdmissionChecks = map[string]bool{"dynamic-slicing-ac": true}
	orc.slicingTopologiesChecked = true
	orc.slicingTopologiesDetected = true

	orc.resetSubmissionSession()

	assertSubmissionSessionCleared(t, orc)
}

func assertSubmissionSessionCleared(t *testing.T, orc *GKEOrchestrator) {
	t.Helper()
	if !reflect.DeepEqual(orc.submissionSession, newSubmissionSession()) {
		t.Errorf("submissionSession not reset to fresh state:\ngot:  %+v\nwant: %+v", orc.submissionSession, newSubmissionSession())
	}
}

func TestResetStorageCaches_PreservesClusterAPICaches(t *testing.T) {
	t.Parallel()
	orc := newTestGKEOrchestrator(NewMockExecutor(nil))
	orc.inspectedPVCs = map[string]pvcInspectResult{"default/pvc": {volumeName: "pv-1"}}
	orc.nfsAuthChecked = true
	orc.jobSetAPIProbed = true
	orc.jobSetAPIPresent = true
	orc.jobSetAPIContext = "ctx-a"
	orc.tpuSliceAPIChecked = true
	orc.tpuSliceAPIPresent = false
	orc.tpuSliceAPIContext = "ctx-a"

	orc.resetStorageCaches()

	if len(orc.inspectedPVCs) != 0 || orc.nfsAuthChecked {
		t.Errorf("resetStorageCaches did not clear storage caches: pvcs=%v nfs=%v", orc.inspectedPVCs, orc.nfsAuthChecked)
	}
	if !orc.jobSetAPIProbed || !orc.jobSetAPIPresent || orc.jobSetAPIContext != "ctx-a" {
		t.Errorf("resetStorageCaches must preserve jobSetAPI cache, got (%v,%v,%q)", orc.jobSetAPIProbed, orc.jobSetAPIPresent, orc.jobSetAPIContext)
	}
	if !orc.tpuSliceAPIChecked || orc.tpuSliceAPIContext != "ctx-a" {
		t.Errorf("resetStorageCaches must preserve tpuSliceAPI cache, got (%v,%q)", orc.tpuSliceAPIChecked, orc.tpuSliceAPIContext)
	}
}

func TestFindTargetWorkloadForKind_FailFastOnAuthErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "403 Forbidden", err: apierrors.NewForbidden(kueueGVR(kueueAPIVersion, "workloads").GroupResource(), "", errors.New("denied"))},
		{name: "401 Unauthorized", err: apierrors.NewUnauthorized("token expired")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origSleep := directAwaitSleep
			directAwaitSleep = func(time.Duration) {
				t.Fatalf("unexpected sleep on fail-fast auth error (%s)", tc.name)
			}
			t.Cleanup(func() { directAwaitSleep = origSleep })

			kc := &MockKubeClient{
				Namespace: "ml",
				Err:       tc.err,
			}
			orc := newTestGKEOrchestrator(NewMockExecutor(nil))
			orc.kubeClient = kc
			_, err := orc.findTargetWorkloadForKind("ml", "my-job", 5*time.Second, false)
			if !errors.Is(err, tc.err) {
				t.Fatalf("findTargetWorkloadForKind(%s) err = %v, want wrapped %v", tc.name, err, tc.err)
			}
			if kc.WorkloadCallCount != 1 {
				t.Errorf("findTargetWorkloadForKind(%s) ListWorkloads calls = %d, want 1", tc.name, kc.WorkloadCallCount)
			}
		})
	}
}

func TestGenericObservedNodeSelector_AMDAndVendorFallback(t *testing.T) {
	amdPool := k8s.PoolCapacity{
		MachineType:        "mi300x-bm",
		IsGPU:              true,
		GPUType:            "AMD_INSTINCT_MI300X",
		GPUResourceName:    "amd.com/gpu",
		InstanceTypeLabel:  "mi300x-bm",
		GPUProductLabelKey: k8s.AMDGPUProductLabel,
		GPUProductLabel:    "AMD_INSTINCT_MI300X",
		GPUsPerNode:        8,
		ReadyNodes:         2,
	}
	orc := &GKEOrchestrator{
		mode: orchestrator.TypeK8s,
		submissionSession: submissionSession{
			inventory: &k8s.Inventory{
				LabelScheme: k8s.SchemeGeneric,
				PoolNames:   []string{"amd-pool"},
				Pools:       map[string]k8s.PoolCapacity{"amd-pool": amdPool},
			},
		},
	}

	// Emits amd.com/gpu.product-name and finds pool via job.ComputeType when K8sPool is nil.
	selYAML, err := orc.buildNodeSelectorWithProfile(SchedulingOptions{}, orchestrator.JobDefinition{ComputeType: "AMD_INSTINCT_MI300X"}, JobProfile{CapacityCount: 8, GPUResourceName: "amd.com/gpu"})
	if err != nil {
		t.Fatalf("buildNodeSelectorWithProfile(AMD) err = %v", err)
	}
	if !strings.Contains(selYAML, "amd.com/gpu.product-name: AMD_INSTINCT_MI300X") || strings.Contains(selYAML, "nvidia.com/gpu.product") {
		t.Errorf("AMD nodeSelector = %q, want amd.com/gpu.product-name and no nvidia label", selYAML)
	}

	// Empty GPUProductLabelKey falls back by vendor: AMD -> amd.com/gpu.product-name, Intel -> gpu.intel.com/product, unknown -> none.
	amdNoKey := amdPool
	amdNoKey.GPUProductLabelKey = ""
	amdNoRes := amdNoKey
	amdNoRes.GPUResourceName = ""
	intelPool := k8s.PoolCapacity{IsGPU: true, GPUResourceName: "gpu.intel.com/xe", GPUProductLabel: "Max_1550"}
	customPool := k8s.PoolCapacity{IsGPU: true, GPUResourceName: "example.com/gpu", GPUProductLabel: "Custom-X1"}

	for _, tc := range []struct {
		name        string
		profile     JobProfile
		computeType string
		want        map[string]string
	}{
		{
			name:    "amd_pool_resource_fallback",
			profile: JobProfile{K8sPool: &amdNoKey},
			want:    map[string]string{k8s.InstanceTypeLabel: "mi300x-bm", k8s.AMDGPUProductLabel: "AMD_INSTINCT_MI300X"},
		},
		{
			name:    "amd_profile_resource_fallback",
			profile: JobProfile{K8sPool: &amdNoRes, GPUResourceName: "amd.com/gpu"},
			want:    map[string]string{k8s.InstanceTypeLabel: "mi300x-bm", k8s.AMDGPUProductLabel: "AMD_INSTINCT_MI300X"},
		},
		{
			name:        "amd_uppercase_computetype_fallback",
			profile:     JobProfile{K8sPool: &amdNoRes},
			computeType: "AMD.COM/GPU",
			want:        map[string]string{k8s.InstanceTypeLabel: "mi300x-bm", k8s.AMDGPUProductLabel: "AMD_INSTINCT_MI300X"},
		},
		{
			name:    "unknown_vendor_fails_closed",
			profile: JobProfile{K8sPool: &amdNoRes},
			want:    map[string]string{k8s.InstanceTypeLabel: "mi300x-bm"},
		},
		{
			name:    "intel_pool_resource_fallback",
			profile: JobProfile{K8sPool: &intelPool},
			want:    map[string]string{k8s.IntelGPUProductLabel: "Max_1550"},
		},
		{
			name:    "unrecognized_vendor_omits_product_label",
			profile: JobProfile{K8sPool: &customPool},
			want:    map[string]string{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sel := map[string]string{}
			orc.applyGenericObservedNodeSelector(sel, nil, tc.profile, tc.computeType, "", true)
			if !maps.Equal(sel, tc.want) {
				t.Errorf("selector = %v, want %v", sel, tc.want)
			}
		})
	}
}

func TestGenericObservedNodeSelector_AMDSiblingConstraintSuppression(t *testing.T) {
	amdPool := k8s.PoolCapacity{
		MachineType:        "mi300x-bm",
		IsGPU:              true,
		GPUType:            "AMD_INSTINCT_MI300X",
		GPUResourceName:    "amd.com/gpu",
		GPUProductLabelKey: k8s.AMDGPUProductLabel,
		GPUProductLabel:    "AMD_INSTINCT_MI300X",
		GPUsPerNode:        8,
		ReadyNodes:         2,
	}
	amdBetaPool := amdPool
	amdBetaPool.GPUProductLabelKey = k8s.BetaAMDGPUProductLabel
	orc := &GKEOrchestrator{mode: orchestrator.TypeK8s}

	// Constraining beta.amd.com/gpu.product-name suppresses GA sibling, and GA constrains beta sibling symmetrically.
	for _, tc := range []struct {
		name      string
		pool      k8s.PoolCapacity
		sel       map[string]string
		aff       map[string]string
		forbidKey string
	}{
		{"beta_aff_suppresses_ga", amdPool, map[string]string{}, map[string]string{k8s.BetaAMDGPUProductLabel: "AMD_INSTINCT_MI300X|AMD_INSTINCT_MI325X"}, k8s.AMDGPUProductLabel},
		{"beta_sel_suppresses_ga", amdPool, map[string]string{k8s.BetaAMDGPUProductLabel: "AMD_INSTINCT_MI300X"}, nil, k8s.AMDGPUProductLabel},
		{"ga_aff_suppresses_beta", amdBetaPool, map[string]string{}, map[string]string{k8s.AMDGPUProductLabel: "AMD_INSTINCT_MI300X|AMD_INSTINCT_MI325X"}, k8s.BetaAMDGPUProductLabel},
		{"ga_sel_suppresses_beta", amdBetaPool, map[string]string{k8s.AMDGPUProductLabel: "AMD_INSTINCT_MI300X"}, nil, k8s.BetaAMDGPUProductLabel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := tc.pool
			orc.applyGenericObservedNodeSelector(tc.sel, tc.aff, JobProfile{K8sPool: &p}, "", "", true)
			if _, leaked := tc.sel[tc.forbidKey]; leaked {
				t.Errorf("%s leaked despite sibling constraint: %v", tc.forbidKey, tc.sel)
			}
		})
	}
}

func TestResolveNodeSelectorAccelerator_K8sComputeTypeFallback(t *testing.T) {
	orc := &GKEOrchestrator{mode: orchestrator.TypeK8s}
	for _, tc := range []struct {
		name      string
		compute   string
		wantLabel string
		wantTPU   bool
		wantGPU   bool
	}{
		{"tpu_shorthand_only", "v6e-4", "tpu-v6e-slice", true, false},
		{"gke_gpu_label_only", "nvidia-h100-80gb", "nvidia-h100-80gb", false, true},
		{"non_gke_gpu_resource_ignored", "amd.com/gpu", "", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotLabel, gotTPU, gotGPU, err := orc.resolveNodeSelectorAccelerator(orchestrator.JobDefinition{ComputeType: tc.compute}, JobProfile{})
			if err != nil {
				t.Fatalf("resolveNodeSelectorAccelerator(%q) err = %v", tc.compute, err)
			}
			if gotLabel != tc.wantLabel || gotTPU != tc.wantTPU || gotGPU != tc.wantGPU {
				t.Errorf("resolveNodeSelectorAccelerator(%q) = (%q, tpu=%v, gpu=%v), want (%q, tpu=%v, gpu=%v)",
					tc.compute, gotLabel, gotTPU, gotGPU, tc.wantLabel, tc.wantTPU, tc.wantGPU)
			}
		})
	}
}
