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
	"context"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/k8s"
	"hpc-toolkit/pkg/shell"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

func TestDefaultKubeClient_GetCurrentNamespace(t *testing.T) {
	tempDir := t.TempDir()
	kubeconfigPath := filepath.Join(tempDir, "kubeconfig")

	kubeconfigContent := `
apiVersion: v1
kind: Config
preferences: {}
current-context: ""
clusters:
- cluster:
    server: https://1.2.3.4
  name: gke_test-project_us-central1-a_test-cluster
- cluster:
    server: https://1.2.3.5
  name: gke_test-project_us-central1-a_test-cluster-no-ns
- cluster:
    server: https://1.2.3.6
  name: test-cluster
contexts:
- context:
    cluster: gke_test-project_us-central1-a_test-cluster
    namespace: custom-ns
  name: gke_test-project_us-central1-a_test-cluster
- context:
    cluster: gke_test-project_us-central1-a_test-cluster-no-ns
  name: gke_test-project_us-central1-a_test-cluster-no-ns
- context:
    cluster: test-cluster
    namespace: fallback-ns
  name: test-cluster
- context:
    cluster: test-cluster-fallback-cluster
    namespace: fallback-ns-by-cluster
  name: random-context-name
- context:
    cluster: other-cluster
    namespace: other-ns
  name: other-context
users: []
`
	if err := os.WriteFile(kubeconfigPath, []byte(kubeconfigContent), 0644); err != nil {
		t.Fatalf("Failed to write temp kubeconfig: %v", err)
	}

	t.Setenv("KUBECONFIG", kubeconfigPath)

	client := &DefaultKubeClient{}

	tests := []struct {
		desc       string
		cluster    string
		location   string
		project    string
		wantNS     string
		wantErr    bool
		wantErrStr string
	}{
		{
			desc:     "standard context exists with custom namespace",
			cluster:  "test-cluster",
			location: "us-central1-a",
			project:  "test-project",
			wantNS:   "custom-ns",
		},
		{
			desc:     "standard context exists without namespace (returns default)",
			cluster:  "test-cluster-no-ns",
			location: "us-central1-a",
			project:  "test-project",
			wantNS:   "default",
		},
		{
			desc:     "fallback by context name matching cluster name",
			cluster:  "test-cluster",
			location: "us-central1-b", // different location so standard doesn't match
			project:  "test-project",
			wantNS:   "fallback-ns",
		},
		{
			desc:     "fallback by cluster name matching",
			cluster:  "test-cluster-fallback-cluster",
			location: "us-central1-b",
			project:  "test-project",
			wantNS:   "fallback-ns-by-cluster",
		},
		{
			desc:       "no matching context",
			cluster:    "non-existent",
			location:   "us-central1-a",
			project:    "test-project",
			wantErr:    true,
			wantErrStr: "no matching context found",
		},
	}

	for _, tc := range tests {
		t.Run(tc.desc, func(t *testing.T) {
			ns, err := client.GetCurrentNamespace(tc.cluster, tc.location, tc.project)
			if tc.wantErr {
				if err == nil {
					t.Errorf("expected error, got nil")
				} else if !strings.Contains(err.Error(), tc.wantErrStr) {
					t.Errorf("expected error containing %q, got %q", tc.wantErrStr, err.Error())
				}
			} else {
				if err != nil {
					t.Errorf("unexpected error: %v", err)
				}
				if ns != tc.wantNS {
					t.Errorf("expected namespace %q, got %q", tc.wantNS, ns)
				}
			}
		})
	}
}

func seedClusterAPICachesForTest(orc *GKEOrchestrator) {
	orc.inventory = &k8s.Inventory{LabelScheme: k8s.SchemeTPUSlice}
	orc.kueueAPIVer = "v1beta1"
	orc.kueueTopologyAPIVer = "v1alpha1"
	orc.localQueueClusterQueues = map[string]string{"ns/lq": "cq"}
	orc.dynamicSlicingCache = map[string]bool{"tpu7x:2x2x2:default:q": true}
	orc.staticSlicingCache = map[string]bool{"ct6e-2x2": true}
	orc.topologyCache = map[string]cachedTopology{"tpu7x:2x2x2:tpu7x-standard-4t:default:q": {topology: "2x2x2", isDynamicSlicing: true}}
	orc.discoveredTopologiesCache = map[string]map[string]bool{"a:b": {"2x2": true}}
	orc.slicingTopologiesChecked = true
	orc.sliceAdmissionCheckChecked = true
	orc.sliceAdmissionCheckDetected = true
	orc.sliceAdmissionChecks = map[string]bool{"slice-ac": true}
	orc.resourceFlavorsCached = true
	orc.resourceFlavors = []unstructured.Unstructured{{Object: map[string]any{"metadata": map[string]any{"name": "pathways-flavor"}}}}
}

func assertClusterAPICachesCleared(t *testing.T, orc *GKEOrchestrator, step string) {
	t.Helper()
	cleared := []struct {
		name string
		ok   bool
	}{
		{"inventory", orc.inventory == nil},
		{"kueueAPIVer", orc.kueueAPIVer == ""},
		{"kueueTopologyAPIVer", orc.kueueTopologyAPIVer == ""},
		{"localQueueClusterQueues", len(orc.localQueueClusterQueues) == 0},
		{"discoveredTopologiesCache", len(orc.discoveredTopologiesCache) == 0},
		{"dynamicSlicingCache", len(orc.dynamicSlicingCache) == 0},
		{"staticSlicingCache", len(orc.staticSlicingCache) == 0},
		{"topologyCache", len(orc.topologyCache) == 0},
		{"slicingTopologiesChecked", !orc.slicingTopologiesChecked},
		{"sliceAdmissionCheckChecked", !orc.sliceAdmissionCheckChecked},
		{"sliceAdmissionCheckDetected", !orc.sliceAdmissionCheckDetected},
		{"sliceAdmissionChecks", len(orc.sliceAdmissionChecks) == 0},
		{"resourceFlavorsCached", !orc.resourceFlavorsCached},
		{"resourceFlavors", len(orc.resourceFlavors) == 0},
	}
	for _, c := range cleared {
		if !c.ok {
			t.Fatalf("%s did not clear cluster API cache %s", step, c.name)
		}
	}
}

func TestSetKubeClientAndSetDynamicClientSync(t *testing.T) {
	t.Parallel()
	orc := NewGKEOrchestrator()
	dynA := &stubDynClient{id: "a"}
	dynB := &stubDynClient{id: "b"}

	// Custom KubeClient while dynClientManaged == true must reset managed dynClient.
	orc.dynClient = dynA
	orc.dynClientManaged = true
	orc.dynClientContext = "ctx-a"
	seedClusterAPICachesForTest(orc)
	orc.SetKubeClient(&MockKubeClient{})
	if orc.dynClient != nil || orc.dynClientManaged || orc.dynClientContext != "" {
		t.Fatalf("SetKubeClient(custom) did not reset managed dynClient")
	}
	assertClusterAPICachesCleared(t, orc, "SetKubeClient(custom)")

	// *DefaultKubeClient syncs dynClient and marks unmanaged.
	seedClusterAPICachesForTest(orc)
	orc.SetKubeClient(&DefaultKubeClient{dynClient: dynB})
	if orc.dynClient != dynB || orc.dynClientManaged || orc.dynClientContext != "" {
		t.Fatalf("SetKubeClient(*DefaultKubeClient) did not sync dynClient/managed state")
	}
	assertClusterAPICachesCleared(t, orc, "SetKubeClient(*DefaultKubeClient)")

	// SetDynamicClient replaces custom KubeClient with *DefaultKubeClient and clears caches.
	orc.SetKubeClient(&MockKubeClient{})
	seedClusterAPICachesForTest(orc)
	orc.SetDynamicClient(dynA)
	if d, ok := orc.kubeClient.(*DefaultKubeClient); !ok || d == nil || d.dynClient != dynA {
		t.Fatalf("SetDynamicClient did not replace custom KubeClient with *DefaultKubeClient")
	}
	assertClusterAPICachesCleared(t, orc, "SetDynamicClient")

	// resetClusterContextCaches clears both cluster API caches and resourcePolicyCache.
	seedClusterAPICachesForTest(orc)
	orc.setResourcePolicyCache("pol", resourcePolicyCacheEntry{policy: &GCEWorkloadPolicy{Name: "pol"}})
	orc.resetClusterContextCaches()
	assertClusterAPICachesCleared(t, orc, "resetClusterContextCaches")
	if len(orc.resourcePolicyCache) != 0 {
		t.Fatalf("resetClusterContextCaches did not clear resourcePolicyCache: %v", orc.resourcePolicyCache)
	}
}

func TestSetKubeClientAndSetDynamicClient_NilClearsBoth(t *testing.T) {
	t.Parallel()
	dynA := &stubDynClient{id: "a"}
	orc := NewGKEOrchestrator()

	orc.SetDynamicClient(dynA)
	orc.SetKubeClient((*DefaultKubeClient)(nil))
	if orc.kubeClient != nil || orc.dynClient != nil {
		t.Fatalf("SetKubeClient(typed-nil) should clear both kubeClient and dynClient")
	}
	orc.SetDynamicClient(dynA)
	orc.SetKubeClient(nil)
	if orc.kubeClient != nil || orc.dynClient != nil {
		t.Fatalf("SetKubeClient(nil) should clear both kubeClient and dynClient")
	}
	orc.SetDynamicClient(dynA)
	orc.SetDynamicClient(nil)
	if orc.kubeClient != nil || orc.dynClient != nil {
		t.Fatalf("SetDynamicClient(nil) should clear both kubeClient and dynClient")
	}
}

func TestCheckGVRResourceExists(t *testing.T) {
	tests := []struct {
		name            string
		gvr             schema.GroupVersionResource
		kind, rname, ns string
		objects         map[string][]unstructured.Unstructured
		getErr          error
		wantExists      bool
		wantForbidden   bool
		wantErrContains string
	}{
		{
			name:  "cluster-scoped object found",
			gvr:   crdGVR,
			kind:  "crd",
			rname: "jobsets.jobset.x-k8s.io",
			objects: map[string][]unstructured.Unstructured{
				"customresourcedefinitions": {{Object: map[string]any{"metadata": map[string]any{"name": "jobsets.jobset.x-k8s.io"}}}},
			},
			wantExists: true,
		},
		{
			name:  "namespaced object absent",
			gvr:   serviceGVR,
			kind:  "service",
			rname: "jobset-webhook-service",
			ns:    "jobset-system",
		},
		{
			name:          "forbidden counts as existing",
			gvr:           serviceGVR,
			kind:          "service",
			rname:         "jobset-webhook-service",
			ns:            "jobset-system",
			getErr:        apierrors.NewForbidden(serviceGVR.GroupResource(), "jobset-webhook-service", errors.New("denied")),
			wantExists:    true,
			wantForbidden: true,
		},
		{
			name:            "other failure is an error",
			gvr:             crdGVR,
			kind:            "crd",
			rname:           "jobsets.jobset.x-k8s.io",
			getErr:          errors.New("Unable to connect to the server"),
			wantErrContains: "Unable to connect to the server",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var gotGVR schema.GroupVersionResource
			var gotNS, gotName string
			base := &MockKubeClient{Objects: tc.objects, GetErr: tc.getErr}
			kc := &MockKubeClient{
				GetFunc: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
					gotGVR, gotNS, gotName = gvr, ns, name
					return base.GetResource(gvr, ns, name)
				},
			}

			exists, forbidden, err := checkGVRResourceExists(kc, tc.gvr, tc.kind, tc.rname, tc.ns)
			if gotGVR != tc.gvr || gotNS != tc.ns || gotName != tc.rname {
				t.Errorf("GetResource(%v, %q, %q), want (%v, %q, %q)", gotGVR, gotNS, gotName, tc.gvr, tc.ns, tc.rname)
			}
			if tc.wantErrContains != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErrContains) {
					t.Fatalf("checkGVRResourceExists() error = %v, want error containing %q", err, tc.wantErrContains)
				}
				return
			}
			if err != nil {
				t.Fatalf("checkGVRResourceExists() error = %v, want nil", err)
			}
			if exists != tc.wantExists || forbidden != tc.wantForbidden {
				t.Errorf("checkGVRResourceExists() = (%v, %v), want (%v, %v)", exists, forbidden, tc.wantExists, tc.wantForbidden)
			}
		})
	}
}

func TestDefaultKubeClient_ListResourcesFieldSelectorAndLazySync(t *testing.T) {
	setupMockMachineConfig(t)
	var gotGVR schema.GroupVersionResource
	var gotNS, gotLabelSelector, gotFieldSelector string
	dyn := &versionTrackingDynamicClient{
		listByGVR: func(gvr schema.GroupVersionResource, ns string, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
			gotGVR, gotNS, gotLabelSelector, gotFieldSelector = gvr, ns, opts.LabelSelector, opts.FieldSelector
			return &unstructured.UnstructuredList{
				Items: []unstructured.Unstructured{makeDockerConfigSecret("dyn-sec", "registry.local")},
			}, nil
		},
	}

	if kc := (&GKEOrchestrator{}).usableKubeClient(); kc != nil {
		t.Fatalf("expected usableKubeClient()=nil when no client, dynamic client, or context is set, got %T", kc)
	}

	orc := newCachedTestOrchestrator()
	orc.kubeClient = &DefaultKubeClient{}
	orc.dynClient = dyn
	orc.namespace = "lazy-ns"

	kc := orc.usableKubeClient()
	if kc == nil {
		t.Fatalf("expected usableKubeClient() to sync d.dynClient from g.dynClient")
	}

	opts, err := orc.PrepareManifestOptions(orchestrator.JobDefinition{
		WorkloadName:    "lazy-sec-job",
		CommandToRun:    "echo hi",
		ComputeType:     "n2-standard-4",
		MachineType:     "n2-standard-4",
		ClusterLocation: "us-central1-a",
		NumSlices:       1,
		NodesPerSlice:   1,
	}, "registry.local/app:v1", JobProfile{IsCPUMachine: true, CapacityCount: 4}, false, false)
	if err != nil {
		t.Fatalf("PrepareManifestOptions failed: %v", err)
	}
	if gotGVR != k8s.SecretGVR || gotNS != "lazy-ns" || gotFieldSelector != "type="+string(corev1.SecretTypeDockerConfigJson) {
		t.Errorf("discovery List = (%v, %q, field=%q), want (SecretGVR, lazy-ns, dockerconfigjson)", gotGVR, gotNS, gotFieldSelector)
	}
	if !strings.Contains(opts.ImagePullSecrets, "dyn-sec") {
		t.Errorf("expected dyn-sec in ImagePullSecrets, got %q", opts.ImagePullSecrets)
	}
	if _, err := kc.ListResources(k8s.SecretGVR, "lazy-ns", "app=demo", ""); err != nil ||
		gotGVR != k8s.SecretGVR || gotNS != "lazy-ns" || gotLabelSelector != "app=demo" || gotFieldSelector != "" {
		t.Errorf("generic ListResources = (gvr=%v ns=%q label=%q field=%q err=%v)", gotGVR, gotNS, gotLabelSelector, gotFieldSelector, err)
	}
}

func TestDecodeUnstructured(t *testing.T) {
	t.Parallel()
	t.Run("decodes valid object", func(t *testing.T) {
		obj := testPVCObject("ml", "data-pvc", "pv-1", "fast-sc", "")
		pvc, err := decodeUnstructured[corev1.PersistentVolumeClaim](&obj)
		if err != nil {
			t.Fatalf("decodeUnstructured() unexpected err = %v", err)
		}
		if pvc.Name != "data-pvc" || pvc.Namespace != "ml" || pvc.Spec.VolumeName != "pv-1" {
			t.Errorf("decoded PVC = %+v, want data-pvc/ml/pv-1", pvc)
		}
	})

	t.Run("nil object returns error", func(t *testing.T) {
		if _, err := decodeUnstructured[corev1.PersistentVolumeClaim](nil); err == nil || !strings.Contains(err.Error(), "nil Kubernetes object") {
			t.Fatalf("decodeUnstructured(nil) err = %v, want nil Kubernetes object error", err)
		}
	})

	t.Run("type mismatch returns error", func(t *testing.T) {
		bad := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"accessModes": "not-a-slice"}}}
		if _, err := decodeUnstructured[corev1.PersistentVolumeClaim](bad); err == nil {
			t.Fatalf("decodeUnstructured(malformed) err = nil, want conversion error")
		}
	})
}

func TestIsAPIVersionMissing(t *testing.T) {
	t.Parallel()
	gr := kueueGVR(kueueAPIVersion, "localqueues").GroupResource()
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil error", err: nil, want: false},
		{name: "NoResourceMatchError", err: &apimeta.NoResourceMatchError{PartialResource: kueueGVR(kueueAPIVersion, "localqueues")}, want: true},
		{name: "NoKindMatchError", err: &apimeta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "kueue.x-k8s.io", Kind: "LocalQueue"}}, want: true},
		{name: "unnamed 404 (collection/API version absent)", err: apierrors.NewNotFound(gr, ""), want: true},
		{name: "nil-details 404 (apiserver route absent)", err: &apierrors.StatusError{ErrStatus: metav1.Status{Status: metav1.StatusFailure, Reason: metav1.StatusReasonNotFound, Code: 404, Message: "the server could not find the requested resource"}}, want: true},
		{name: "named-object 404 (API exists, object missing)", err: apierrors.NewNotFound(gr, "my-lq"), want: false},
		{name: "403 Forbidden", err: apierrors.NewForbidden(gr, "my-lq", errors.New("denied")), want: false},
		{name: "transport error", err: errors.New("connection refused"), want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isAPIVersionMissing(tc.err); got != tc.want {
				t.Errorf("isAPIVersionMissing(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestRequireAndUsableKubeClient_UninitializedAndContextSwitch(t *testing.T) {
	t.Parallel()

	bare := &GKEOrchestrator{}
	if kc, err := bare.requireKubeClient(); !errors.Is(err, errKubeClientUninitialized) || kc != nil {
		t.Fatalf("bare requireKubeClient() = (%v, %v), want (nil, errKubeClientUninitialized)", kc, err)
	}
	if kc := bare.usableKubeClient(); kc != nil {
		t.Fatalf("bare usableKubeClient() = %v, want nil", kc)
	}
	// getDynamicClient must refuse to fall back to ambient current-context when kubeContext is empty.
	if _, err := bare.getDynamicClient(); !errors.Is(err, errDynClientUninitialized) {
		t.Fatalf("bare getDynamicClient() err = %v, want errDynClientUninitialized", err)
	}

	initErr := errors.New("broken kubeconfig")
	broken := &GKEOrchestrator{
		kubeContext:      "ctx-a",
		kubeconfigLoader: func() (*clientcmdapi.Config, error) { return nil, initErr },
	}
	if _, err := broken.requireKubeClient(); !errors.Is(err, initErr) {
		t.Fatalf("broken requireKubeClient() err = %v, want wrapped %v", err, initErr)
	}
	if kc := broken.usableKubeClient(); kc != nil {
		t.Fatalf("broken usableKubeClient() = %v, want nil", kc)
	}
}

func TestRequireKubeClient_ContextSwitchPublishesFreshSnapshot(t *testing.T) {
	t.Parallel()
	initErr := errors.New("broken kubeconfig")
	staleDyn := &mockDynamicClient{}
	staleClient := &DefaultKubeClient{dynClient: staleDyn}
	stale := &GKEOrchestrator{
		dynClient:        staleDyn,
		kubeClient:       staleClient,
		dynClientManaged: true,
		dynClientContext: "ctx-a",
		kubeContext:      "ctx-b",
		kubeconfigLoader: func() (*clientcmdapi.Config, error) { return nil, initErr },
	}
	if _, err := stale.requireKubeClient(); !errors.Is(err, initErr) {
		t.Fatalf("context-switched requireKubeClient() err = %v, want wrapped %v", err, initErr)
	}
	updatedDefault, ok := stale.kubeClient.(*DefaultKubeClient)
	if !ok || stale.dynClient != nil || updatedDefault.dynClient != nil || updatedDefault == staleClient || stale.dynClientManaged || stale.dynClientContext != "" {
		t.Errorf("stale managed dynamic client was not replaced cleanly on context switch")
	}
	if staleClient.dynClient != staleDyn {
		t.Errorf("previous *DefaultKubeClient snapshot was mutated in place")
	}
}

func TestDefaultKubeClient_DeletePropagationAndResolveBatchOwnerUID(t *testing.T) {
	t.Parallel()
	var gotProp *metav1.DeletionPropagation
	var gotPre *metav1.Preconditions
	var sawJobSetGet bool
	dyn := &versionTrackingDynamicClient{
		getByGVR: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
			if gvr == jobSetGVR {
				sawJobSetGet = true
				return nil, apierrors.NewForbidden(gvr.GroupResource(), name, errors.New("denied"))
			}
			if gvr == jobGVR {
				return &unstructured.Unstructured{Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": name, "namespace": ns, "uid": "batch-uid-9", "labels": map[string]interface{}{workloadLabel: name}},
				}}, nil
			}
			return nil, apierrors.NewNotFound(gvr.GroupResource(), name)
		},
		deleteByGVR: func(gvr schema.GroupVersionResource, _, _ string, opts metav1.DeleteOptions) error {
			gotProp = opts.PropagationPolicy
			gotPre = opts.Preconditions
			return nil
		},
	}
	client := &DefaultKubeClient{dynClient: dyn, jobSetEnabled: func() bool { return false }}
	rv := "42"
	pre := &metav1.Preconditions{ResourceVersion: &rv}
	if err := client.DeleteResource(jobGVR, "ml", "t3-job", pre); err != nil {
		t.Fatalf("DeleteResource(jobGVR) err = %v", err)
	}
	if gotProp == nil || *gotProp != metav1.DeletePropagationBackground || gotPre != pre {
		t.Errorf("DeleteResource(jobGVR) = (prop=%v, pre=%v), want (Background, %v)", gotProp, gotPre, pre)
	}
	if err := client.DeleteResource(jobSetGVR, "ml", "js-1", pre); err != nil {
		t.Fatalf("DeleteResource(jobSetGVR) err = %v", err)
	}
	if gotProp != nil || gotPre != pre {
		t.Errorf("DeleteResource(jobSetGVR) = (prop=%v, pre=%v), want (nil, %v)", gotProp, gotPre, pre)
	}
	uid, err := client.resolveWorkloadOwnerUID("ml", "t3-job")
	if err != nil || uid != "batch-uid-9" || sawJobSetGet {
		t.Fatalf("resolveWorkloadOwnerUID(jobSetDisabled) = (%q, %v), sawJobSetGet=%v, want (batch-uid-9, nil, false)", uid, err, sawJobSetGet)
	}
}

func TestDefaultKubeClient_UninitializedReturnsSentinel(t *testing.T) {
	t.Parallel()
	empty := &DefaultKubeClient{}
	if _, err := empty.GetResource(jobSetGVR, "ml", "x"); !errors.Is(err, errDynClientUninitialized) {
		t.Errorf("empty GetResource err = %v, want errDynClientUninitialized", err)
	}
	if _, err := empty.ListResources(jobSetGVR, "ml", "", ""); !errors.Is(err, errDynClientUninitialized) {
		t.Errorf("empty ListResources err = %v, want errDynClientUninitialized", err)
	}
	if err := empty.DeleteResource(jobSetGVR, "ml", "x", nil); !errors.Is(err, errDynClientUninitialized) {
		t.Errorf("empty DeleteResource err = %v, want errDynClientUninitialized", err)
	}
	if _, err := empty.ListWorkloads("ml", "x"); !errors.Is(err, errDynClientUninitialized) {
		t.Errorf("empty ListWorkloads err = %v, want errDynClientUninitialized", err)
	}
}

func TestDefaultKubeClient_ResolveWorkloadOwnerUID_Branches(t *testing.T) {
	t.Parallel()
	t.Run("JobSet 403 does not fall back to batch Job", func(t *testing.T) {
		var sawJobGet bool
		dyn := &versionTrackingDynamicClient{
			getByGVR: func(gvr schema.GroupVersionResource, _, name string) (*unstructured.Unstructured, error) {
				if gvr == jobGVR {
					sawJobGet = true
				}
				return nil, apierrors.NewForbidden(gvr.GroupResource(), name, errors.New("denied"))
			},
		}
		client := &DefaultKubeClient{dynClient: dyn, jobSetEnabled: func() bool { return true }}
		if _, err := client.resolveWorkloadOwnerUID("ml", "w1"); !apierrors.IsForbidden(err) || sawJobGet {
			t.Fatalf("resolveWorkloadOwnerUID(403) = (%v, sawJobGet=%v), want Forbidden and false", err, sawJobGet)
		}
	})

	t.Run("JobSet 404 falls back to managed batch Job and rejects unmanaged Job", func(t *testing.T) {
		managed := &versionTrackingDynamicClient{
			getByGVR: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
				if gvr == jobSetGVR {
					return nil, apierrors.NewNotFound(gvr.GroupResource(), name)
				}
				return &unstructured.Unstructured{Object: map[string]interface{}{
					"metadata": map[string]interface{}{
						"name":      name,
						"namespace": ns,
						"uid":       "u-managed",
						"labels":    map[string]interface{}{workloadLabel: name},
					},
				}}, nil
			},
		}
		clientManaged := &DefaultKubeClient{dynClient: managed, jobSetEnabled: func() bool { return true }}
		if uid, err := clientManaged.resolveWorkloadOwnerUID("ml", "w1"); err != nil || uid != "u-managed" {
			t.Fatalf("resolveWorkloadOwnerUID(jobSetEnabled + managed) = (%q, %v), want (%q, nil)", uid, err, "u-managed")
		}

		unmanaged := &versionTrackingDynamicClient{
			getByGVR: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
				if gvr == jobSetGVR {
					return nil, apierrors.NewNotFound(gvr.GroupResource(), name)
				}
				return &unstructured.Unstructured{Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": name, "namespace": ns, "uid": "u-1"},
				}}, nil
			},
		}
		// When JobSet is enabled and returns 404, an unmanaged batch/v1 Job preserves the JobSet 404.
		clientEnabled := &DefaultKubeClient{dynClient: unmanaged, jobSetEnabled: func() bool { return true }}
		if _, err := clientEnabled.resolveWorkloadOwnerUID("ml", "w1"); !apierrors.IsNotFound(err) {
			t.Fatalf("resolveWorkloadOwnerUID(jobSetEnabled + unmanaged) err = %v, want JobSet NotFound", err)
		}
		// When JobSet is disabled, an unmanaged batch/v1 Job fails explicitly as unmanaged.
		clientDisabled := &DefaultKubeClient{dynClient: unmanaged, jobSetEnabled: func() bool { return false }}
		if _, err := clientDisabled.resolveWorkloadOwnerUID("ml", "w1"); err == nil || !strings.Contains(err.Error(), "not managed by gcluster") {
			t.Fatalf("resolveWorkloadOwnerUID(jobSetDisabled + unmanaged) err = %v, want unmanaged error", err)
		}
	})
}

func TestRestConfig_AppliesDefaultQPSAndBurst(t *testing.T) {
	t.Parallel()
	cfg := kubeconfigWith("https://127.0.0.1:6443", nil, nil, "other-ctx")
	orc := newTestGKEOrchestrator(NewMockExecutor(nil))
	orc.kubeContext = testContext
	orc.kubeconfigLoader = staticLoader(cfg)

	restCfg, err := orc.restConfigForContext(orc.kubeContext)
	if err != nil {
		t.Fatalf("restConfigForContext() err = %v", err)
	}
	if restCfg.Host != "https://127.0.0.1:6443" {
		t.Errorf("restConfigForContext() Host = %q, want %q", restCfg.Host, "https://127.0.0.1:6443")
	}
	if restCfg.QPS != defaultKubeClientQPS || restCfg.Burst != defaultKubeClientBurst {
		t.Errorf("restConfigForContext() QPS/Burst = (%v, %d), want (%v, %d)", restCfg.QPS, restCfg.Burst, defaultKubeClientQPS, defaultKubeClientBurst)
	}
}

func TestSyncKubeClient_PreservesInjectedJobSetEnabled(t *testing.T) {
	orc := newTestGKEOrchestrator(NewMockExecutor(nil))
	called := false
	injected := func() bool {
		called = true
		return false
	}
	orc.SetKubeClient(&DefaultKubeClient{jobSetEnabled: injected})
	orc.SetDynamicClient(&versionTrackingDynamicClient{})

	kc, err := orc.requireKubeClient()
	if err != nil {
		t.Fatalf("requireKubeClient() err = %v", err)
	}
	dc, ok := kc.(*DefaultKubeClient)
	if !ok {
		t.Fatalf("requireKubeClient() type = %T, want *DefaultKubeClient", kc)
	}
	if !dc.isJobSetDisabled() || !called {
		t.Fatalf("syncKubeClient lost injected jobSetEnabled hook (called=%v)", called)
	}
}

func TestResolveWorkloadOwnerUID_UnownedBatchJobGuard(t *testing.T) {
	t.Setenv(disableJobSetEnvVar, "1")
	dyn := &versionTrackingDynamicClient{
		getByGVR: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
			if gvr == jobGVR {
				return &unstructured.Unstructured{Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": name, "namespace": ns, "uid": "u-1", "labels": map[string]interface{}{"app": "other"}},
				}}, nil
			}
			return nil, apierrors.NewNotFound(gvr.GroupResource(), name)
		},
	}
	kc := &DefaultKubeClient{dynClient: dyn}
	if _, err := kc.resolveWorkloadOwnerUID("ml", "other-job"); err == nil || !strings.Contains(err.Error(), "not managed by gcluster") {
		t.Fatalf("resolveWorkloadOwnerUID(unowned Job) err = %v, want not managed by gcluster error", err)
	}
}

func writeFakeCountingExecPlugin(t *testing.T) (string, string) {
	t.Helper()
	tmpDir := t.TempDir()
	countFile := filepath.Join(tmpDir, "exec-count.txt")
	pluginPath := filepath.Join(tmpDir, "fake-auth-plugin.sh")
	script := "#!/bin/sh\necho x >> \"" + countFile + "\"\n" +
		`printf '{"apiVersion":"client.authentication.k8s.io/v1beta1","kind":"ExecCredential","status":{"token":"test-exec-token","expirationTimestamp":"2099-01-01T00:00:00Z"}}'` + "\n"
	if err := os.WriteFile(pluginPath, []byte(script), 0755); err != nil {
		t.Fatalf("write fake plugin: %v", err)
	}
	return pluginPath, countFile
}

func newTestKubeServerOrchestrator(t *testing.T, srvURL string) (*GKEOrchestrator, KubeClient) {
	t.Helper()
	cfg := clientcmdapi.NewConfig()
	cfg.Clusters[testContext] = &clientcmdapi.Cluster{Server: srvURL}
	cfg.Contexts[testContext] = &clientcmdapi.Context{Cluster: testContext, Namespace: "ml"}
	orc := newTestGKEOrchestrator(NewMockExecutor(nil))
	orc.kubeClient = nil
	orc.kubeContext = testContext
	orc.kubeconfigLoader = staticLoader(cfg)
	kc, err := orc.requireKubeClient()
	if err != nil {
		t.Fatalf("requireKubeClient() err = %v", err)
	}
	return orc, kc
}

func TestProbeContext_ReusesHTTPTransportAndExecPluginInGetDynamicClient(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell exec plugin counter test")
	}
	var versionHits, listHits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/version":
			versionHits.Add(1)
			_, _ = w.Write([]byte(`{"major":"1","minor":"32"}`))
		case "/apis/jobset.x-k8s.io/v1alpha2/namespaces/ml/jobsets":
			listHits.Add(1)
			if got := r.Header.Get("Authorization"); got != "Bearer test-exec-token" {
				t.Errorf("Authorization header = %q, want Bearer test-exec-token", got)
			}
			_, _ = w.Write([]byte(`{"apiVersion":"jobset.x-k8s.io/v1alpha2","kind":"JobSetList","items":[]}`))
		default:
			t.Errorf("unexpected request path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	pluginPath, countFile := writeFakeCountingExecPlugin(t)

	cfg := clientcmdapi.NewConfig()
	cfg.Clusters[testContext] = &clientcmdapi.Cluster{Server: srv.URL, CertificateAuthorityData: caPEM}
	cfg.AuthInfos["u"] = &clientcmdapi.AuthInfo{Exec: &clientcmdapi.ExecConfig{
		APIVersion:      "client.authentication.k8s.io/v1beta1",
		Command:         pluginPath,
		Args:            []string{"--reuse-check-" + t.Name()},
		InteractiveMode: clientcmdapi.NeverExecInteractiveMode,
	}}
	cfg.Contexts[testContext] = &clientcmdapi.Context{Cluster: testContext, AuthInfo: "u", Namespace: "ml"}

	orc := newTestGKEOrchestrator(newExactExecutor(nil))
	orc.kubeClient = nil
	orc.contextProber = nil
	orc.kubeconfigLoader = staticLoader(cfg)

	if outcome, detail := orc.probeContext(testContext); outcome != probeOK {
		t.Fatalf("probeContext() = (%v, %q), want probeOK", outcome, detail)
	}
	if orc.probedHTTPClient == nil {
		t.Fatal("probeContext() did not cache probedHTTPClient")
	}
	orc.kubeContext = testContext
	kc, err := orc.requireKubeClient()
	if err != nil {
		t.Fatalf("requireKubeClient() err = %v", err)
	}
	if _, err := kc.ListJobSets("ml", ""); err != nil {
		t.Fatalf("ListJobSets() err = %v", err)
	}
	if versionHits.Load() != 1 || listHits.Load() != 1 {
		t.Fatalf("hits = (version=%d, list=%d), want (1, 1)", versionHits.Load(), listHits.Load())
	}
	rawCount, err := os.ReadFile(countFile)
	if err != nil {
		t.Fatalf("read count file: %v", err)
	}
	if lines := strings.Count(string(rawCount), "\n"); lines != 1 {
		t.Errorf("exec plugin executed %d times across probeContext -> ListJobSets, want 1", lines)
	}
}

func newCountingVersionAndListServer(t *testing.T, hits *atomic.Int32) *httptest.Server {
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

func TestClearProbedClient_InvalidatesOnResetAndSetters(t *testing.T) {
	var hits atomic.Int32
	srv := newCountingVersionAndListServer(t, &hits)
	cfg := clientcmdapi.NewConfig()
	cfg.Clusters[testContext] = &clientcmdapi.Cluster{Server: srv.URL}
	cfg.Contexts[testContext] = &clientcmdapi.Context{Cluster: testContext, Namespace: "ml"}

	orc := newTestGKEOrchestrator(newExactExecutor(nil))
	orc.kubeClient = nil
	orc.contextProber = nil
	orc.kubeconfigLoader = staticLoader(cfg)

	if outcome, detail := orc.probeContext(testContext); outcome != probeOK {
		t.Fatalf("probeContext() = (%v, %q), want probeOK", outcome, detail)
	}
	if orc.dynClientManaged || orc.probedHTTPClient == nil {
		t.Fatalf("precondition failed: dynClientManaged=%v probedHTTPClient=%v", orc.dynClientManaged, orc.probedHTTPClient)
	}

	// resetManagedDynamicClient must still clear probedHTTPClient when dynClientManaged == false!
	orc.resetManagedDynamicClient()
	if orc.probedHTTPClient != nil || orc.probedContext != "" || orc.probedRestCfg != nil {
		t.Fatalf("resetManagedDynamicClient() leaked probed client while dynClientManaged=false")
	}

	orc.probedContext = testContext
	orc.probedHTTPClient = &http.Client{}
	orc.SetDynamicClient(&versionTrackingDynamicClient{})
	if orc.probedHTTPClient != nil {
		t.Errorf("SetDynamicClient() did not clear probedHTTPClient")
	}

	orc.probedContext = testContext
	orc.probedHTTPClient = &http.Client{}
	orc.SetKubeClient(&MockKubeClient{Namespace: "ml"})
	if orc.probedHTTPClient != nil {
		t.Errorf("SetKubeClient() did not clear probedHTTPClient")
	}
}

func TestClearProbedClient_RegenerateKubeContextSwitchesServer(t *testing.T) {
	var hitsA, hitsB atomic.Int32
	srvA := newCountingVersionAndListServer(t, &hitsA)
	srvB := newCountingVersionAndListServer(t, &hitsB)

	activeURL := srvA.URL
	cfgLoader := func() (*clientcmdapi.Config, error) {
		c := clientcmdapi.NewConfig()
		c.Clusters[testContext] = &clientcmdapi.Cluster{Server: activeURL}
		c.Contexts[testContext] = &clientcmdapi.Context{Cluster: testContext, Namespace: "ml"}
		return c, nil
	}

	exec := newExactExecutor(map[string][]shell.CommandResult{
		getCredsIP: {{ExitCode: 0}},
		"kubectl config set-context " + testContext + " --namespace=ml": {{ExitCode: 0}},
	})
	orc := newTestGKEOrchestrator(exec)
	orc.kubeClient = nil
	orc.contextProber = nil
	orc.clusterDesc = testClusterDesc(false, true)
	orc.kubeconfigLoader = cfgLoader

	if outcome, detail := orc.probeContext(testContext); outcome != probeOK {
		t.Fatalf("initial probeContext(srvA) = (%v, %q), want probeOK", outcome, detail)
	}
	activeURL = srvB.URL
	if err := orc.regenerateKubeContext(testCluster, testLocation, testProject, endpointModeUnknown); err != nil {
		t.Fatalf("regenerateKubeContext() err = %v", err)
	}
	kc, err := orc.requireKubeClient()
	if err != nil {
		t.Fatalf("requireKubeClient() err = %v", err)
	}
	if _, err := kc.ListJobSets("ml", ""); err != nil {
		t.Fatalf("ListJobSets() err = %v", err)
	}
	if hitsB.Load() != 2 {
		t.Errorf("srvB hits = %d, want 2 (1 /version probe + 1 ListJobSets after refresh); srvA hits = %d", hitsB.Load(), hitsA.Load())
	}
}

func TestDefaultKubeClient_ApplyResource_ServerSideApply(t *testing.T) {
	type capturedReq struct {
		method      string
		path        string
		query       string
		contentType string
	}
	var got capturedReq
	var respBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = capturedReq{
			method:      r.Method,
			path:        r.URL.Path,
			query:       r.URL.RawQuery,
			contentType: r.Header.Get("Content-Type"),
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(respBody))
	}))
	t.Cleanup(srv.Close)

	_, kc := newTestKubeServerOrchestrator(t, srv.URL)

	t.Run("namespaced SSA PATCH sets fieldManager=gcluster and force=true", func(t *testing.T) {
		respBody = `{"apiVersion":"jobset.x-k8s.io/v1alpha2","kind":"JobSet","metadata":{"name":"train-1","namespace":"ml"}}`
		obj := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "jobset.x-k8s.io/v1alpha2",
			"kind":       "JobSet",
			"metadata":   map[string]any{"name": "train-1", "namespace": "ml"},
		}}
		if err := kc.ApplyResource(jobSetGVR, "ml", obj); err != nil {
			t.Fatalf("ApplyResource(namespaced) err = %v", err)
		}
		if got.method != http.MethodPatch || got.path != "/apis/jobset.x-k8s.io/v1alpha2/namespaces/ml/jobsets/train-1" {
			t.Errorf("request = (%s %s), want PATCH namespaced jobsets URL", got.method, got.path)
		}
		if got.contentType != "application/apply-patch+yaml" {
			t.Errorf("Content-Type = %q, want application/apply-patch+yaml", got.contentType)
		}
		if !strings.Contains(got.query, "fieldManager=gcluster") || !strings.Contains(got.query, "force=true") {
			t.Errorf("query = %q, want fieldManager=gcluster and force=true", got.query)
		}
	})

	t.Run("cluster-scoped SSA PATCH omits namespace segment", func(t *testing.T) {
		got = capturedReq{}
		respBody = `{"apiVersion":"kueue.x-k8s.io/v1beta2","kind":"ResourceFlavor","metadata":{"name":"pathways-flavor"}}`
		obj := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "kueue.x-k8s.io/v1beta2",
			"kind":       "ResourceFlavor",
			"metadata":   map[string]any{"name": "pathways-flavor"},
		}}
		if err := kc.ApplyResource(kueueGVR("v1beta2", "resourceflavors"), "", obj); err != nil {
			t.Fatalf("ApplyResource(cluster-scoped) err = %v", err)
		}
		if got.method != http.MethodPatch || got.path != "/apis/kueue.x-k8s.io/v1beta2/resourceflavors/pathways-flavor" {
			t.Errorf("request = (%s %s), want PATCH cluster-scoped ResourceFlavor path", got.method, got.path)
		}
	})
}

func TestDefaultKubeClient_ApplyResource_ErrorsAndGuards(t *testing.T) {
	var statusToReturn int
	var respBody string
	var methods []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(statusToReturn)
		_, _ = w.Write([]byte(respBody))
	}))
	t.Cleanup(srv.Close)

	_, kc := newTestKubeServerOrchestrator(t, srv.URL)
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kueue.x-k8s.io/v1beta2",
		"kind":       "ResourceFlavor",
		"metadata":   map[string]any{"name": "rf-1"},
	}}

	statusToReturn = http.StatusNotFound
	respBody = `{"kind":"Status","apiVersion":"v1","status":"Failure","message":"the server could not find the requested resource","reason":"NotFound","code":404}`
	if err := kc.ApplyResource(kueueGVR("v1beta2", "resourceflavors"), "", obj); !k8s.IsNotFoundOrNoMatchError(err) {
		t.Fatalf("404 ApplyResource err = %v, want k8s.IsNotFoundOrNoMatchError=true", err)
	}
	if len(methods) != 1 || methods[0] != http.MethodPatch {
		t.Errorf("404 PATCH methods = %v, want single [PATCH] (no Create fallback)", methods)
	}

	methods = nil
	statusToReturn = http.StatusUnprocessableEntity
	respBody = `{"kind":"Status","apiVersion":"v1","status":"Failure","message":"admission webhook \"vjobset.kb.io\" denied the request: spec.replicatedJobs is required","reason":"Invalid","code":422}`
	if err := kc.ApplyResource(jobSetGVR, "ml", obj); err == nil || !strings.Contains(err.Error(), `admission webhook "vjobset.kb.io" denied the request`) {
		t.Fatalf("webhook ApplyResource err = %v, want verbatim webhook message", err)
	}
	if len(methods) != 1 || methods[0] != http.MethodPatch {
		t.Errorf("422 PATCH methods = %v, want single [PATCH] (no Create fallback)", methods)
	}

	emptyClient := &DefaultKubeClient{}
	if err := emptyClient.ApplyResource(jobSetGVR, "ml", nil); err == nil || !strings.Contains(err.Error(), "without metadata.name") {
		t.Errorf("ApplyResource(nil obj) = %v, want error containing %q", err, "without metadata.name")
	}
	if err := emptyClient.ApplyResource(jobSetGVR, "ml", &unstructured.Unstructured{}); err == nil || !strings.Contains(err.Error(), "without metadata.name") {
		t.Errorf("ApplyResource(blank name) = %v, want error containing %q", err, "without metadata.name")
	}
	if err := emptyClient.ApplyResource(jobSetGVR, "ml", obj); !errors.Is(err, errDynClientUninitialized) {
		t.Errorf("ApplyResource(nil dynClient) = %v, want errDynClientUninitialized", err)
	}
}

func TestDefaultKubeClient_ApplyResource_ProxyHTMLForbiddenSkipsCreate(t *testing.T) {
	var methods []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method)
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<!DOCTYPE html><html><body>Access denied by proxy</body></html>`))
	}))
	t.Cleanup(srv.Close)

	_, kc := newTestKubeServerOrchestrator(t, srv.URL)
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "jobset.x-k8s.io/v1alpha2",
		"kind":       "JobSet",
		"metadata":   map[string]any{"name": "train-1", "namespace": "ml"},
	}}
	if err := kc.ApplyResource(jobSetGVR, "ml", obj); err == nil {
		t.Fatal("proxy HTML 403 ApplyResource err = nil, want error")
	}
	if len(methods) != 1 || methods[0] != http.MethodPatch {
		t.Errorf("proxy HTML 403 methods = %v, want single [PATCH] (no Create fallback)", methods)
	}
}

func TestDefaultKubeClient_ApplyResource_CreateFallbackOnForbiddenPatch(t *testing.T) {
	cases := []struct {
		name          string
		gvr           schema.GroupVersionResource
		ns            string
		obj           *unstructured.Unstructured
		wantPatchPath string
		wantPostPath  string
		createdBody   string
	}{
		{
			name: "namespaced create-only RBAC succeeds via POST when SSA PATCH is 403",
			gvr:  jobSetGVR,
			ns:   "ml",
			obj: &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "jobset.x-k8s.io/v1alpha2",
				"kind":       "JobSet",
				"metadata":   map[string]any{"name": "train-1", "namespace": "ml"},
			}},
			wantPatchPath: "/apis/jobset.x-k8s.io/v1alpha2/namespaces/ml/jobsets/train-1",
			wantPostPath:  "/apis/jobset.x-k8s.io/v1alpha2/namespaces/ml/jobsets",
			createdBody:   `{"apiVersion":"jobset.x-k8s.io/v1alpha2","kind":"JobSet","metadata":{"name":"train-1","namespace":"ml"}}`,
		},
		{
			name: "cluster-scoped create-only RBAC succeeds via POST omitting namespace",
			gvr:  kueueGVR("v1beta2", "resourceflavors"),
			ns:   "",
			obj: &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "kueue.x-k8s.io/v1beta2",
				"kind":       "ResourceFlavor",
				"metadata":   map[string]any{"name": "rf-1"},
			}},
			wantPatchPath: "/apis/kueue.x-k8s.io/v1beta2/resourceflavors/rf-1",
			wantPostPath:  "/apis/kueue.x-k8s.io/v1beta2/resourceflavors",
			createdBody:   `{"apiVersion":"kueue.x-k8s.io/v1beta2","kind":"ResourceFlavor","metadata":{"name":"rf-1"}}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var methods, paths []string
			var createQuery string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				methods = append(methods, r.Method)
				paths = append(paths, r.URL.Path)
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodPatch {
					w.WriteHeader(http.StatusForbidden)
					_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","message":"cannot patch resource","reason":"Forbidden","code":403}`))
					return
				}
				createQuery = r.URL.RawQuery
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(tc.createdBody))
			}))
			t.Cleanup(srv.Close)

			_, kc := newTestKubeServerOrchestrator(t, srv.URL)
			if err := kc.ApplyResource(tc.gvr, tc.ns, tc.obj); err != nil {
				t.Fatalf("ApplyResource() err = %v", err)
			}
			if len(methods) != 2 || methods[0] != http.MethodPatch || methods[1] != http.MethodPost {
				t.Fatalf("HTTP methods = %v, want [PATCH POST]", methods)
			}
			if paths[0] != tc.wantPatchPath || paths[1] != tc.wantPostPath || !strings.Contains(createQuery, "fieldManager=gcluster") {
				t.Errorf("paths/query = (%v, %q), want [%s, %s] with fieldManager=gcluster", paths, createQuery, tc.wantPatchPath, tc.wantPostPath)
			}
		})
	}
}

func TestDefaultKubeClient_ApplyResource_CreateFallbackErrors(t *testing.T) {
	t.Parallel()
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "jobset.x-k8s.io/v1alpha2",
		"kind":       "JobSet",
		"metadata":   map[string]any{"name": "train-1", "namespace": "ml"},
	}}
	jsonResp := func(r *http.Request, code int, body string) *http.Response {
		return &http.Response{
			StatusCode: code,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    r,
		}
	}
	for _, tc := range []struct {
		name      string
		postCode  int
		postBody  string
		postErr   error
		checkErr  func(error) bool
		wantLabel string
	}{
		{
			name:     "409 AlreadyExists preserves original 403 Patch error",
			postCode: http.StatusConflict,
			postBody: `{"kind":"Status","apiVersion":"v1","status":"Failure","message":"already exists","reason":"AlreadyExists","code":409}`,
			checkErr: func(err error) bool {
				return apierrors.IsForbidden(err) && strings.Contains(err.Error(), "cannot patch resource")
			},
			wantLabel: "original 403 Patch error",
		},
		{
			name:     "422 Invalid on Create is surfaced directly",
			postCode: http.StatusUnprocessableEntity,
			postBody: `{"kind":"Status","apiVersion":"v1","status":"Failure","message":"spec.replicatedJobs is required","reason":"Invalid","code":422}`,
			checkErr: func(err error) bool {
				return apierrors.IsInvalid(err) && strings.Contains(err.Error(), "spec.replicatedJobs is required")
			},
			wantLabel: "Create 422 Invalid error",
		},
		{
			name:      "DeadlineExceeded on Create is surfaced directly",
			postErr:   context.DeadlineExceeded,
			checkErr:  func(err error) bool { return errors.Is(err, context.DeadlineExceeded) && !apierrors.IsForbidden(err) },
			wantLabel: "wrapped context.DeadlineExceeded",
		},
		{
			name:      "Canceled on Create is surfaced directly",
			postErr:   context.Canceled,
			checkErr:  func(err error) bool { return errors.Is(err, context.Canceled) && !apierrors.IsForbidden(err) },
			wantLabel: "wrapped context.Canceled",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var methods []string
			httpClient := &http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					methods = append(methods, r.Method)
					if r.Method == http.MethodPatch {
						return jsonResp(r, http.StatusForbidden, `{"kind":"Status","apiVersion":"v1","status":"Failure","message":"cannot patch resource \"jobsets\"","reason":"Forbidden","code":403}`), nil
					}
					if tc.postErr != nil {
						return nil, tc.postErr
					}
					return jsonResp(r, tc.postCode, tc.postBody), nil
				}),
			}
			dynClient, err := dynamic.NewForConfigAndClient(&rest.Config{Host: "http://127.0.0.1"}, httpClient)
			if err != nil {
				t.Fatalf("dynamic.NewForConfigAndClient() err = %v", err)
			}
			err = (&DefaultKubeClient{dynClient: dynClient}).ApplyResource(jobSetGVR, "ml", obj)
			if !tc.checkErr(err) {
				t.Fatalf("ApplyResource(%s) err = %v, want %s", tc.name, err, tc.wantLabel)
			}
			if len(methods) != 2 || methods[0] != http.MethodPatch || methods[1] != http.MethodPost {
				t.Errorf("HTTP methods = %v, want [PATCH POST]", methods)
			}
		})
	}
}

func newTestDiscoveryServer(t *testing.T, hits *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/apis/custom.example.com/v1alpha1":
			_, _ = w.Write([]byte(`{
				"kind":"APIResourceList",
				"groupVersion":"custom.example.com/v1alpha1",
				"resources":[
					{"name":"widgets","namespaced":true,"kind":"Widget"},
					{"name":"widgets/status","namespaced":true,"kind":"Widget"},
					{"name":"clusterwidgets","namespaced":false,"kind":"ClusterWidget"}
				]
			}`))
			return
		case "/api/v1":
			_, _ = w.Write([]byte(`{
				"kind":"APIResourceList",
				"groupVersion":"v1",
				"resources":[
					{"name":"endpoints","namespaced":true,"kind":"Endpoints"}
				]
			}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestDefaultKubeClient_ResolveGVR_SingleGVDiscoveryAndCache(t *testing.T) {
	var discoveryHits atomic.Int32
	srv := newTestDiscoveryServer(t, &discoveryHits)
	_, kc := newTestKubeServerOrchestrator(t, srv.URL)

	widgetGVK := schema.GroupVersionKind{Group: "custom.example.com", Version: "v1alpha1", Kind: "Widget"}
	gvr, ns, err := kc.ResolveGVR(widgetGVK)
	if err != nil || !ns || gvr.Resource != "widgets" {
		t.Fatalf("ResolveGVR(Widget) = (%v, ns=%v, err=%v), want (widgets, true, nil)", gvr, ns, err)
	}
	clusterWidgetGVK := schema.GroupVersionKind{Group: "custom.example.com", Version: "v1alpha1", Kind: "ClusterWidget"}
	gvr, ns, err = kc.ResolveGVR(clusterWidgetGVK)
	if err != nil || ns || gvr.Resource != "clusterwidgets" {
		t.Fatalf("ResolveGVR(ClusterWidget) = (%v, ns=%v, err=%v), want (clusterwidgets, false, nil)", gvr, ns, err)
	}
	missingGVK := schema.GroupVersionKind{Group: "custom.example.com", Version: "v1alpha1", Kind: "NoSuchKind"}
	_, _, err = kc.ResolveGVR(missingGVK)
	var noKind *apimeta.NoKindMatchError
	if !errors.As(err, &noKind) || !k8s.IsNotFoundOrNoMatchError(err) {
		t.Fatalf("ResolveGVR(NoSuchKind) err = %v, want *apimeta.NoKindMatchError", err)
	}
	if discoveryHits.Load() != 1 {
		t.Errorf("discovery HTTP hits = %d, want 1 (cached across same GV)", discoveryHits.Load())
	}
}

func TestDefaultKubeClient_ResolveGVR_ErrorsNotCachedAndFirstFetchMiss(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch hits.Add(1) {
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"ServiceUnavailable","code":503}`))
		case 2:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`))
		default:
			_, _ = w.Write([]byte(`{"kind":"APIResourceList","groupVersion":"custom.example.com/v1alpha1","resources":[{"name":"widgets","namespaced":true,"kind":"Widget"}]}`))
		}
	}))
	t.Cleanup(srv.Close)

	_, kc := newTestKubeServerOrchestrator(t, srv.URL)
	missingGVK := schema.GroupVersionKind{Group: "custom.example.com", Version: "v1alpha1", Kind: "NoSuchKind"}
	widgetGVK := schema.GroupVersionKind{Group: "custom.example.com", Version: "v1alpha1", Kind: "Widget"}

	if _, _, err := kc.ResolveGVR(widgetGVK); !apierrors.IsServiceUnavailable(err) {
		t.Fatalf("ResolveGVR(503) err = %v, want ServiceUnavailable", err)
	}
	if _, _, err := kc.ResolveGVR(widgetGVK); !apierrors.IsNotFound(err) {
		t.Fatalf("ResolveGVR(404) err = %v, want NotFound", err)
	}
	var noKind *apimeta.NoKindMatchError
	if _, _, err := kc.ResolveGVR(missingGVK); !errors.As(err, &noKind) {
		t.Fatalf("ResolveGVR(first-fetch NoSuchKind) err = %v, want *apimeta.NoKindMatchError", err)
	}
	gvr, ns, err := kc.ResolveGVR(widgetGVK)
	if err != nil || !ns || gvr.Resource != "widgets" {
		t.Fatalf("ResolveGVR(cached Widget) = (%v, ns=%v, err=%v), want (widgets, true, nil)", gvr, ns, err)
	}
	if got := hits.Load(); got != 3 {
		t.Errorf("discovery hits = %d, want 3 (503 and 404 uncached, 200 cached)", got)
	}
}

func TestDefaultKubeClient_ResolveGVR_CoreV1InvalidGVKAndNilCache(t *testing.T) {
	var discoveryHits atomic.Int32
	srv := newTestDiscoveryServer(t, &discoveryHits)
	_, kc := newTestKubeServerOrchestrator(t, srv.URL)

	// Core-group /api/v1 path for an unmapped built-in resource.
	endpointsGVK := schema.GroupVersionKind{Version: "v1", Kind: "Endpoints"}
	gvr, ns, err := kc.ResolveGVR(endpointsGVK)
	if err != nil || !ns || gvr != (schema.GroupVersionResource{Version: "v1", Resource: "endpoints"}) {
		t.Fatalf("ResolveGVR(core Endpoints) = (%v, ns=%v, err=%v), want (v1/endpoints, true, nil)", gvr, ns, err)
	}
	if discoveryHits.Load() != 1 {
		t.Errorf("discovery HTTP hits after core v1 = %d, want 1", discoveryHits.Load())
	}

	// Empty version/kind guard fails before any discovery call.
	if _, _, err := kc.ResolveGVR(schema.GroupVersionKind{Group: "custom.example.com"}); err == nil || !strings.Contains(err.Error(), "version and kind are required") {
		t.Fatalf("ResolveGVR(invalid GVK) err = %v, want version and kind required error", err)
	}
	if discoveryHits.Load() != 1 {
		t.Errorf("invalid GVK should not hit discovery server; hits = %d, want 1", discoveryHits.Load())
	}

	// Nil-cache DefaultKubeClient still resolves without panicking.
	dkc := kc.(*DefaultKubeClient)
	uncached := &DefaultKubeClient{discClient: dkc.discClient}
	gvr, ns, err = uncached.ResolveGVR(endpointsGVK)
	if err != nil || !ns || gvr.Resource != "endpoints" {
		t.Fatalf("uncached ResolveGVR(Endpoints) = (%v, ns=%v, err=%v), want (endpoints, true, nil)", gvr, ns, err)
	}
}

func TestDefaultKubeClient_ResolveGVR_CacheLifecycleAndNilGuard(t *testing.T) {
	var discoveryHits atomic.Int32
	srv := newTestDiscoveryServer(t, &discoveryHits)
	orc, kc := newTestKubeServerOrchestrator(t, srv.URL)
	widgetGVK := schema.GroupVersionKind{Group: "custom.example.com", Version: "v1alpha1", Kind: "Widget"}

	if _, _, err := kc.ResolveGVR(widgetGVK); err != nil {
		t.Fatalf("initial ResolveGVR err = %v", err)
	}
	orc.syncKubeClient()
	if _, _, err := orc.getKubeClient().ResolveGVR(widgetGVK); err != nil {
		t.Fatalf("ResolveGVR after syncKubeClient err = %v", err)
	}
	if discoveryHits.Load() != 1 {
		t.Errorf("syncKubeClient lost gvrCache; hits = %d, want 1", discoveryHits.Load())
	}
	orc.resetClusterAPICaches()
	if _, _, err := orc.getKubeClient().ResolveGVR(widgetGVK); err != nil {
		t.Fatalf("ResolveGVR after resetClusterAPICaches err = %v", err)
	}
	if discoveryHits.Load() != 2 {
		t.Errorf("resetClusterAPICaches did not clear gvrCache; hits = %d, want 2", discoveryHits.Load())
	}
	nilDisc := &DefaultKubeClient{}
	if _, _, err := nilDisc.ResolveGVR(widgetGVK); !errors.Is(err, errDiscClientUninitialized) {
		t.Errorf("ResolveGVR(nil discClient) err = %v, want errDiscClientUninitialized", err)
	}
}

func TestManagedDiscClient_NoCrossClusterResurrectionAndAcceptHeader(t *testing.T) {
	var hitsA atomic.Int32
	var gotAccept string
	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsA.Add(1)
		gotAccept = r.Header.Get("Accept")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"kind":"APIResourceList","groupVersion":"custom.example.com/v1alpha1","resources":[{"name":"widgets","namespaced":true,"kind":"Widget"}]}`))
	}))
	t.Cleanup(srvA.Close)

	orc, kcA := newTestKubeServerOrchestrator(t, srvA.URL)
	widgetGVK := schema.GroupVersionKind{Group: "custom.example.com", Version: "v1alpha1", Kind: "Widget"}
	if _, _, err := kcA.ResolveGVR(widgetGVK); err != nil {
		t.Fatalf("ResolveGVR on cluster A err = %v", err)
	}
	if !strings.Contains(gotAccept, "application/json") {
		t.Errorf("discovery Accept header = %q, want application/json", gotAccept)
	}

	// resetManagedDynamicClient must NOT resurrect cluster A's discClient.
	orc.resetManagedDynamicClient()
	orc.resetClusterAPICaches()
	if _, _, err := orc.getKubeClient().ResolveGVR(widgetGVK); !errors.Is(err, errDiscClientUninitialized) {
		t.Fatalf("ResolveGVR after resetManagedDynamicClient err = %v, want errDiscClientUninitialized", err)
	}
	if hitsA.Load() != 1 {
		t.Errorf("cluster A discovery hits after reset = %d, want 1", hitsA.Load())
	}

	// Re-init on cluster A, then SetDynamicClient must clear discClient cleanly too.
	if _, err := orc.requireKubeClient(); err != nil {
		t.Fatalf("re-init requireKubeClient err = %v", err)
	}
	orc.SetDynamicClient(&versionTrackingDynamicClient{})
	if _, _, err := orc.getKubeClient().ResolveGVR(widgetGVK); !errors.Is(err, errDiscClientUninitialized) {
		t.Fatalf("ResolveGVR after SetDynamicClient err = %v, want errDiscClientUninitialized", err)
	}
}

func TestGetDynamicClient_FailedContextSwitchDoesNotLeakPriorClient(t *testing.T) {
	var hitsA atomic.Int32
	srvA := newCountingVersionAndListServer(t, &hitsA)
	orc, _ := newTestKubeServerOrchestrator(t, srvA.URL)

	// Switch to a missing context and trigger a failed getDynamicClient().
	orc.kubeContext = "missing-ctx-b"
	if _, err := orc.getDynamicClient(); err == nil || !strings.Contains(err.Error(), "missing-ctx-b") {
		t.Fatalf("getDynamicClient(missing-ctx-b) err = %v, want error naming missing-ctx-b", err)
	}
	// Subsequent requireKubeClient must NOT silently return Cluster A's stale client!
	if kc, err := orc.requireKubeClient(); err == nil || !strings.Contains(err.Error(), "missing-ctx-b") {
		t.Fatalf("requireKubeClient() after failed context switch = (%T, %v), want error naming missing-ctx-b", kc, err)
	}
	if hitsA.Load() != 0 {
		t.Errorf("cluster A received %d hits after context switch failure, want 0", hitsA.Load())
	}
}
