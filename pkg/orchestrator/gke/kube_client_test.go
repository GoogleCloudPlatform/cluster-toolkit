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
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/k8s"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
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
	orc.discoveredTopologiesCache = map[string]map[string]bool{"a:b": {"2x2": true}}
	orc.slicingTopologiesChecked = true
	orc.sliceAdmissionCheckChecked = true
	orc.resourceFlavorsCached = true
	orc.resourceFlavors = []unstructured.Unstructured{{Object: map[string]any{"metadata": map[string]any{"name": "pathways-flavor"}}}}
}

func assertClusterAPICachesCleared(t *testing.T, orc *GKEOrchestrator, step string) {
	t.Helper()
	if orc.inventory != nil || orc.kueueAPIVer != "" || orc.kueueTopologyAPIVer != "" ||
		len(orc.localQueueClusterQueues) != 0 || len(orc.discoveredTopologiesCache) != 0 ||
		orc.slicingTopologiesChecked || orc.sliceAdmissionCheckChecked ||
		orc.resourceFlavorsCached || len(orc.resourceFlavors) != 0 {
		t.Fatalf("%s did not clear cluster API caches", step)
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

	restCfg, err := orc.restConfig()
	if err != nil {
		t.Fatalf("restConfig() err = %v", err)
	}
	if restCfg.Host != "https://127.0.0.1:6443" {
		t.Errorf("restConfig() Host = %q, want %q", restCfg.Host, "https://127.0.0.1:6443")
	}
	if restCfg.QPS != defaultKubeClientQPS || restCfg.Burst != defaultKubeClientBurst {
		t.Errorf("restConfig() QPS/Burst = (%v, %d), want (%v, %d)", restCfg.QPS, restCfg.Burst, defaultKubeClientQPS, defaultKubeClientBurst)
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
