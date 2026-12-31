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
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/internal/k8stest"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

func TestDefaultKubeClient_NilDynClient(t *testing.T) {
	client := &DefaultKubeClient{}

	if _, err := client.ListWorkloads("default", "test-workload"); err == nil {
		t.Errorf("expected ListWorkloads to return error when dynClient is nil, got nil")
	}
	if err := client.DeleteResource(JobSetGVR, "default", "test-workload", nil); err == nil {
		t.Errorf("expected DeleteResource to return error when dynClient is nil, got nil")
	}
	if _, err := client.ListJobSets("default", ""); err == nil {
		t.Errorf("expected ListJobSets to return error when dynClient is nil, got nil")
	}
}

func TestDefaultKubeClient_GetCurrentNamespaceErrors(t *testing.T) {
	t.Parallel()
	loadSentinel := errors.New("simulated kubeconfig read error")
	danglingCfg := clientcmdapi.NewConfig()
	danglingCfg.CurrentContext = "deleted-ctx "
	whitespaceCurCfg := clientcmdapi.NewConfig()
	whitespaceCurCfg.CurrentContext = "   "

	for _, tc := range []struct {
		name        string
		loader      orchestrator.KubeconfigLoader
		cluster     string
		loc         string
		proj        string
		wantSubstr  string
		wantWrapped error
	}{
		{name: "nil cfg", loader: k8stest.StaticLoader(nil), wantSubstr: "no current-context set in kubeconfig"},
		{name: "load error", loader: func() (*clientcmdapi.Config, error) { return nil, loadSentinel }, cluster: "my-clus", loc: "us-central1", proj: "my-proj", wantSubstr: "--gke-namespace", wantWrapped: loadSentinel},
		{name: "empty current-context", loader: k8stest.StaticLoader(clientcmdapi.NewConfig()), wantSubstr: "no current-context set in kubeconfig"},
		{name: "missing explicit cluster", loader: k8stest.StaticLoader(clientcmdapi.NewConfig()), cluster: " missing-clus ", loc: "us-central1", proj: "my-proj", wantSubstr: `cluster "missing-clus"`},
		{name: "dangling current-context", loader: k8stest.StaticLoader(danglingCfg), wantSubstr: `current-context "deleted-ctx " was not found in kubeconfig`},
		{name: "whitespace current-context", loader: k8stest.StaticLoader(whitespaceCurCfg), wantSubstr: "no current-context set in kubeconfig"},
	} {
		kc := &DefaultKubeClient{KubeconfigLoader: tc.loader}
		_, err := kc.GetCurrentNamespace(tc.cluster, tc.loc, tc.proj)
		if err == nil || !strings.Contains(err.Error(), tc.wantSubstr) || (tc.wantWrapped != nil && !errors.Is(err, tc.wantWrapped)) {
			t.Fatalf("%s: GetCurrentNamespace() = %v, want substring %q (wrapped=%v)", tc.name, err, tc.wantSubstr, tc.wantWrapped)
		}
	}

	happyCurCfg := clientcmdapi.NewConfig()
	happyCurCfg.Contexts["active-ctx"] = &clientcmdapi.Context{Cluster: "active-clus", Namespace: " active-ns "}
	happyCurCfg.CurrentContext = "active-ctx"
	kcHappyCur := &DefaultKubeClient{KubeconfigLoader: k8stest.StaticLoader(happyCurCfg)}
	if ns, err := kcHappyCur.GetCurrentNamespace("", "", ""); err != nil || ns != "active-ns" {
		t.Fatalf("GetCurrentNamespace(happy current-context) = (%q, %v), want (active-ns, nil)", ns, err)
	}
	assertClientNamespaceLoaderPropagation(t)
}

func TestSetKubeClientAndSetDynamicClientSync(t *testing.T) {
	t.Parallel()
	orc := newTestClient()
	dynA := &k8stest.StubDynClient{ID: "a"}
	dynB := &k8stest.StubDynClient{ID: "b"}

	// Custom KubeClient while dynClientManaged == true must reset managed dynClient and clear API caches.
	orc.DynClient = dynA
	orc.dynClientManaged = true
	orc.dynClientContext = "ctx-a"
	orc.Inventory = &Inventory{LabelScheme: SchemeTPUSlice}
	orc.SetKubeClient(&k8stest.MockKubeClient{})
	if orc.DynClient != nil || orc.dynClientManaged || orc.dynClientContext != "" || orc.Inventory != nil {
		t.Fatalf("SetKubeClient(custom) did not reset managed dynClient and API caches")
	}

	// *DefaultKubeClient syncs dynClient and marks unmanaged.
	orc.Inventory = &Inventory{LabelScheme: SchemeTPUSlice}
	orc.SetKubeClient(&DefaultKubeClient{dynClient: dynB})
	if orc.DynClient != dynB || orc.dynClientManaged || orc.dynClientContext != "" || orc.Inventory != nil {
		t.Fatalf("SetKubeClient(*DefaultKubeClient) did not sync dynClient/managed state and reset API caches")
	}

	// SetDynamicClient replaces custom KubeClient with *DefaultKubeClient.
	orc.SetKubeClient(&k8stest.MockKubeClient{})
	orc.Inventory = &Inventory{LabelScheme: SchemeTPUSlice}
	orc.SetDynamicClient(dynA)
	if d, ok := orc.KubeClient.(*DefaultKubeClient); !ok || d == nil || d.dynClient != dynA || orc.Inventory != nil {
		t.Fatalf("SetDynamicClient did not replace custom KubeClient with *DefaultKubeClient and reset API caches")
	}
}

func TestSetKubeClientAndSetDynamicClient_NilClearsBoth(t *testing.T) {
	t.Parallel()
	dynA := &k8stest.StubDynClient{ID: "a"}
	orc := newTestClient()

	orc.SetDynamicClient(dynA)
	orc.SetKubeClient((*DefaultKubeClient)(nil))
	if orc.KubeClient != nil || orc.DynClient != nil {
		t.Fatalf("SetKubeClient(typed-nil) should clear both kubeClient and dynClient")
	}
	orc.SetDynamicClient(dynA)
	orc.SetKubeClient(nil)
	if orc.KubeClient != nil || orc.DynClient != nil {
		t.Fatalf("SetKubeClient(nil) should clear both kubeClient and dynClient")
	}
	orc.SetDynamicClient(dynA)
	orc.SetDynamicClient(nil)
	if orc.KubeClient != nil || orc.DynClient != nil {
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
			gvr:   CRDGVR,
			kind:  "crd",
			rname: "jobsets.jobset.x-k8s.io",
			objects: map[string][]unstructured.Unstructured{
				"customresourcedefinitions": {{Object: map[string]any{"metadata": map[string]any{"name": "jobsets.jobset.x-k8s.io"}}}},
			},
			wantExists: true,
		},
		{
			name:  "namespaced object absent",
			gvr:   ServiceGVR,
			kind:  "service",
			rname: "jobset-webhook-service",
			ns:    "jobset-system",
		},
		{
			name:          "forbidden counts as existing",
			gvr:           ServiceGVR,
			kind:          "service",
			rname:         "jobset-webhook-service",
			ns:            "jobset-system",
			getErr:        apierrors.NewForbidden(ServiceGVR.GroupResource(), "jobset-webhook-service", errors.New("denied")),
			wantExists:    true,
			wantForbidden: true,
		},
		{
			name:            "other failure is an error",
			gvr:             CRDGVR,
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
			base := &k8stest.MockKubeClient{Objects: tc.objects, GetErr: tc.getErr}
			kc := &k8stest.MockKubeClient{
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

func TestDecodeUnstructured(t *testing.T) {
	t.Parallel()
	t.Run("decodes valid object", func(t *testing.T) {
		obj := k8stest.PVCObject("ml", "data-pvc", "pv-1", "fast-sc", "")
		pvc, err := DecodeUnstructured[corev1.PersistentVolumeClaim](&obj)
		if err != nil {
			t.Fatalf("decodeUnstructured() unexpected err = %v", err)
		}
		if pvc.Name != "data-pvc" || pvc.Namespace != "ml" || pvc.Spec.VolumeName != "pv-1" {
			t.Errorf("decoded PVC = %+v, want data-pvc/ml/pv-1", pvc)
		}
	})

	t.Run("nil object returns error", func(t *testing.T) {
		if _, err := DecodeUnstructured[corev1.PersistentVolumeClaim](nil); err == nil || !strings.Contains(err.Error(), "nil Kubernetes object") {
			t.Fatalf("decodeUnstructured(nil) err = %v, want nil Kubernetes object error", err)
		}
	})

	t.Run("type mismatch returns error", func(t *testing.T) {
		bad := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"accessModes": "not-a-slice"}}}
		if _, err := DecodeUnstructured[corev1.PersistentVolumeClaim](bad); err == nil {
			t.Fatalf("decodeUnstructured(malformed) err = nil, want conversion error")
		}
	})
}

func TestRequireAndUsableKubeClient_UninitializedAndContextSwitch(t *testing.T) {
	t.Parallel()

	bare := newTestClient()
	if kc, err := bare.RequireKubeClient(); !errors.Is(err, errKubeClientUninitialized) || kc != nil {
		t.Fatalf("bare requireKubeClient() = (%v, %v), want (nil, errKubeClientUninitialized)", kc, err)
	}
	if kc := bare.UsableKubeClient(); kc != nil {
		t.Fatalf("bare usableKubeClient() = %v, want nil", kc)
	}
	// getDynamicClient must refuse to fall back to ambient current-context when kubeContext is empty.
	if _, err := bare.GetDynamicClient(); !errors.Is(err, errDynClientUninitialized) {
		t.Fatalf("bare getDynamicClient() err = %v, want errDynClientUninitialized", err)
	}

	initErr := errors.New("broken kubeconfig")
	broken := newTestClient(func(o *Client) {
		o.KubeContext = "ctx-a"
		o.KubeconfigLoader = func() (*clientcmdapi.Config, error) { return nil, initErr }
	})
	if _, err := broken.RequireKubeClient(); !errors.Is(err, initErr) {
		t.Fatalf("broken requireKubeClient() err = %v, want wrapped %v", err, initErr)
	}
	if kc := broken.UsableKubeClient(); kc != nil {
		t.Fatalf("broken usableKubeClient() = %v, want nil", kc)
	}
}

func TestRequireKubeClient_ContextSwitchPublishesFreshSnapshot(t *testing.T) {
	t.Parallel()
	initErr := errors.New("broken kubeconfig")
	staleDyn := &k8stest.MockDynamicClient{}
	staleClient := &DefaultKubeClient{dynClient: staleDyn}
	stale := newTestClient(func(o *Client) {
		o.DynClient = staleDyn
		o.KubeClient = staleClient
		o.dynClientManaged = true
		o.dynClientContext = "ctx-a"
		o.KubeContext = "ctx-b"
		o.KubeconfigLoader = func() (*clientcmdapi.Config, error) { return nil, initErr }
	})
	if _, err := stale.RequireKubeClient(); !errors.Is(err, initErr) {
		t.Fatalf("context-switched requireKubeClient() err = %v, want wrapped %v", err, initErr)
	}
	updatedDefault, ok := stale.KubeClient.(*DefaultKubeClient)
	if !ok || stale.DynClient != nil || updatedDefault.dynClient != nil || updatedDefault == staleClient || stale.dynClientManaged || stale.dynClientContext != "" {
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
	dyn := &k8stest.VersionTrackingDynamicClient{
		GetByGVR: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
			if gvr == JobSetGVR {
				sawJobSetGet = true
				return nil, apierrors.NewForbidden(gvr.GroupResource(), name, errors.New("denied"))
			}
			if gvr == JobGVR {
				return &unstructured.Unstructured{Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": name, "namespace": ns, "uid": "batch-uid-9", "labels": map[string]interface{}{WorkloadLabel: name}},
				}}, nil
			}
			return nil, apierrors.NewNotFound(gvr.GroupResource(), name)
		},
		DeleteByGVR: func(gvr schema.GroupVersionResource, _, _ string, opts metav1.DeleteOptions) error {
			gotProp = opts.PropagationPolicy
			gotPre = opts.Preconditions
			return nil
		},
	}
	client := &DefaultKubeClient{dynClient: dyn, jobSetEnabled: func() bool { return false }}
	rv := "42"
	pre := &metav1.Preconditions{ResourceVersion: &rv}
	if err := client.DeleteResource(JobGVR, "ml", "t3-job", pre); err != nil {
		t.Fatalf("DeleteResource(jobGVR) err = %v", err)
	}
	if gotProp == nil || *gotProp != metav1.DeletePropagationBackground || gotPre != pre {
		t.Errorf("DeleteResource(jobGVR) = (prop=%v, pre=%v), want (Background, %v)", gotProp, gotPre, pre)
	}
	if err := client.DeleteResource(JobSetGVR, "ml", "js-1", pre); err != nil {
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
	if _, err := empty.GetResource(JobSetGVR, "ml", "x"); !errors.Is(err, errDynClientUninitialized) {
		t.Errorf("empty GetResource err = %v, want errDynClientUninitialized", err)
	}
	if _, err := empty.ListResources(JobSetGVR, "ml", "", ""); !errors.Is(err, errDynClientUninitialized) {
		t.Errorf("empty ListResources err = %v, want errDynClientUninitialized", err)
	}
	if err := empty.DeleteResource(JobSetGVR, "ml", "x", nil); !errors.Is(err, errDynClientUninitialized) {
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
		dyn := &k8stest.VersionTrackingDynamicClient{
			GetByGVR: func(gvr schema.GroupVersionResource, _, name string) (*unstructured.Unstructured, error) {
				if gvr == JobGVR {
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
		managed := &k8stest.VersionTrackingDynamicClient{
			GetByGVR: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
				if gvr == JobSetGVR {
					return nil, apierrors.NewNotFound(gvr.GroupResource(), name)
				}
				return &unstructured.Unstructured{Object: map[string]interface{}{
					"metadata": map[string]interface{}{
						"name":      name,
						"namespace": ns,
						"uid":       "u-managed",
						"labels":    map[string]interface{}{WorkloadLabel: name},
					},
				}}, nil
			},
		}
		clientManaged := &DefaultKubeClient{dynClient: managed, jobSetEnabled: func() bool { return true }}
		if uid, err := clientManaged.resolveWorkloadOwnerUID("ml", "w1"); err != nil || uid != "u-managed" {
			t.Fatalf("resolveWorkloadOwnerUID(jobSetEnabled + managed) = (%q, %v), want (%q, nil)", uid, err, "u-managed")
		}

		unmanaged := &k8stest.VersionTrackingDynamicClient{
			GetByGVR: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
				if gvr == JobSetGVR {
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
	cfg := k8stest.KubeconfigWith("https://127.0.0.1:6443", nil, nil, "other-ctx")
	orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
	orc.KubeContext = k8stest.TestContext
	orc.KubeconfigLoader = k8stest.StaticLoader(cfg)

	restCfg, err := orc.restConfigForContext(orc.KubeContext)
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
	orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
	called := false
	injected := func() bool {
		called = true
		return false
	}
	orc.SetKubeClient(&DefaultKubeClient{jobSetEnabled: injected})
	orc.SetDynamicClient(&k8stest.VersionTrackingDynamicClient{})

	kc, err := orc.RequireKubeClient()
	if err != nil {
		t.Fatalf("requireKubeClient() err = %v", err)
	}
	dc, ok := kc.(*DefaultKubeClient)
	if !ok {
		t.Fatalf("requireKubeClient() type = %T, want *DefaultKubeClient", kc)
	}
	if dc.jobSetEnabled == nil || dc.jobSetEnabled() || !called {
		t.Fatalf("syncKubeClient lost injected jobSetEnabled hook (called=%v)", called)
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

func newTestKubeServerClient(t *testing.T, srvURL string) (*Client, KubeClient) {
	t.Helper()
	cfg := clientcmdapi.NewConfig()
	cfg.Clusters[k8stest.TestContext] = &clientcmdapi.Cluster{Server: srvURL}
	cfg.Contexts[k8stest.TestContext] = &clientcmdapi.Context{Cluster: k8stest.TestContext, Namespace: "ml"}
	orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
	orc.KubeClient = nil
	orc.KubeContext = k8stest.TestContext
	orc.KubeconfigLoader = k8stest.StaticLoader(cfg)
	kc, err := orc.RequireKubeClient()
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
	cfg.Clusters[k8stest.TestContext] = &clientcmdapi.Cluster{Server: srv.URL, CertificateAuthorityData: caPEM}
	cfg.AuthInfos["u"] = &clientcmdapi.AuthInfo{Exec: &clientcmdapi.ExecConfig{
		APIVersion:      "client.authentication.k8s.io/v1beta1",
		Command:         pluginPath,
		Args:            []string{"--reuse-check-" + t.Name()},
		InteractiveMode: clientcmdapi.NeverExecInteractiveMode,
	}}
	cfg.Contexts[k8stest.TestContext] = &clientcmdapi.Context{Cluster: k8stest.TestContext, AuthInfo: "u", Namespace: "ml"}

	orc := newMockedTestClient(k8stest.NewExactExecutor(nil))
	orc.KubeClient = nil
	orc.ContextProber = nil
	orc.KubeconfigLoader = k8stest.StaticLoader(cfg)

	if outcome, detail := orc.ProbeContext(k8stest.TestContext); outcome != ProbeOK {
		t.Fatalf("probeContext() = (%v, %q), want probeOK", outcome, detail)
	}
	if orc.probedHTTPClient == nil {
		t.Fatal("probeContext() did not cache probedHTTPClient")
	}
	orc.KubeContext = k8stest.TestContext
	kc, err := orc.RequireKubeClient()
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

func TestClearProbedClient_InvalidatesOnResetAndSetters(t *testing.T) {
	var hits atomic.Int32
	srv := k8stest.NewCountingVersionAndListServer(t, &hits)
	cfg := clientcmdapi.NewConfig()
	cfg.Clusters[k8stest.TestContext] = &clientcmdapi.Cluster{Server: srv.URL}
	cfg.Contexts[k8stest.TestContext] = &clientcmdapi.Context{Cluster: k8stest.TestContext, Namespace: "ml"}

	orc := newMockedTestClient(k8stest.NewExactExecutor(nil))
	orc.KubeClient = nil
	orc.ContextProber = nil
	orc.KubeconfigLoader = k8stest.StaticLoader(cfg)

	if outcome, detail := orc.ProbeContext(k8stest.TestContext); outcome != ProbeOK {
		t.Fatalf("probeContext() = (%v, %q), want probeOK", outcome, detail)
	}
	if orc.dynClientManaged || orc.probedHTTPClient == nil {
		t.Fatalf("precondition failed: dynClientManaged=%v probedHTTPClient=%v", orc.dynClientManaged, orc.probedHTTPClient)
	}

	// resetManagedDynamicClient must still clear probedHTTPClient when dynClientManaged == false!
	orc.ResetManagedDynamicClient()
	if orc.probedHTTPClient != nil || orc.probedContext != "" || orc.probedRestCfg != nil {
		t.Fatalf("resetManagedDynamicClient() leaked probed client while dynClientManaged=false")
	}

	orc.probedContext = k8stest.TestContext
	orc.probedHTTPClient = &http.Client{}
	orc.SetDynamicClient(&k8stest.VersionTrackingDynamicClient{})
	if orc.probedHTTPClient != nil {
		t.Errorf("SetDynamicClient() did not clear probedHTTPClient")
	}

	orc.probedContext = k8stest.TestContext
	orc.probedHTTPClient = &http.Client{}
	orc.SetKubeClient(&k8stest.MockKubeClient{Namespace: "ml"})
	if orc.probedHTTPClient != nil {
		t.Errorf("SetKubeClient() did not clear probedHTTPClient")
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

	_, kc := newTestKubeServerClient(t, srv.URL)

	t.Run("namespaced SSA PATCH sets fieldManager=gcluster and force=true", func(t *testing.T) {
		respBody = `{"apiVersion":"jobset.x-k8s.io/v1alpha2","kind":"JobSet","metadata":{"name":"train-1","namespace":"ml"}}`
		obj := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "jobset.x-k8s.io/v1alpha2",
			"kind":       "JobSet",
			"metadata":   map[string]any{"name": "train-1", "namespace": "ml"},
		}}
		if err := kc.ApplyResource(JobSetGVR, "ml", obj); err != nil {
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
		if err := kc.ApplyResource(KueueGVR("v1beta2", "resourceflavors"), "", obj); err != nil {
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

	_, kc := newTestKubeServerClient(t, srv.URL)
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kueue.x-k8s.io/v1beta2",
		"kind":       "ResourceFlavor",
		"metadata":   map[string]any{"name": "rf-1"},
	}}

	statusToReturn = http.StatusNotFound
	respBody = `{"kind":"Status","apiVersion":"v1","status":"Failure","message":"the server could not find the requested resource","reason":"NotFound","code":404}`
	if err := kc.ApplyResource(KueueGVR("v1beta2", "resourceflavors"), "", obj); !IsNotFoundOrNoMatchError(err) {
		t.Fatalf("404 ApplyResource err = %v, want k8s.IsNotFoundOrNoMatchError=true", err)
	}
	if len(methods) != 1 || methods[0] != http.MethodPatch {
		t.Errorf("404 PATCH methods = %v, want single [PATCH] (no Create fallback)", methods)
	}

	methods = nil
	statusToReturn = http.StatusUnprocessableEntity
	respBody = `{"kind":"Status","apiVersion":"v1","status":"Failure","message":"admission webhook \"vjobset.kb.io\" denied the request: spec.replicatedJobs is required","reason":"Invalid","code":422}`
	if err := kc.ApplyResource(JobSetGVR, "ml", obj); err == nil || !strings.Contains(err.Error(), `admission webhook "vjobset.kb.io" denied the request`) {
		t.Fatalf("webhook ApplyResource err = %v, want verbatim webhook message", err)
	}
	if len(methods) != 1 || methods[0] != http.MethodPatch {
		t.Errorf("422 PATCH methods = %v, want single [PATCH] (no Create fallback)", methods)
	}

	emptyClient := &DefaultKubeClient{}
	if err := emptyClient.ApplyResource(JobSetGVR, "ml", nil); err == nil || !strings.Contains(err.Error(), "without metadata.name") {
		t.Errorf("ApplyResource(nil obj) = %v, want error containing %q", err, "without metadata.name")
	}
	if err := emptyClient.ApplyResource(JobSetGVR, "ml", &unstructured.Unstructured{}); err == nil || !strings.Contains(err.Error(), "without metadata.name") {
		t.Errorf("ApplyResource(blank name) = %v, want error containing %q", err, "without metadata.name")
	}
	if err := emptyClient.ApplyResource(JobSetGVR, "ml", obj); !errors.Is(err, errDynClientUninitialized) {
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

	_, kc := newTestKubeServerClient(t, srv.URL)
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "jobset.x-k8s.io/v1alpha2",
		"kind":       "JobSet",
		"metadata":   map[string]any{"name": "train-1", "namespace": "ml"},
	}}
	if err := kc.ApplyResource(JobSetGVR, "ml", obj); err == nil {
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
			gvr:  JobSetGVR,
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
			gvr:  KueueGVR("v1beta2", "resourceflavors"),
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

			_, kc := newTestKubeServerClient(t, srv.URL)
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
				Transport: k8stest.RoundTripFunc(func(r *http.Request) (*http.Response, error) {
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
			err = (&DefaultKubeClient{dynClient: dynClient}).ApplyResource(JobSetGVR, "ml", obj)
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
	_, kc := newTestKubeServerClient(t, srv.URL)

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
	if !errors.As(err, &noKind) || !IsNotFoundOrNoMatchError(err) {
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

	_, kc := newTestKubeServerClient(t, srv.URL)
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
	_, kc := newTestKubeServerClient(t, srv.URL)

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
	orc, kc := newTestKubeServerClient(t, srv.URL)
	widgetGVK := schema.GroupVersionKind{Group: "custom.example.com", Version: "v1alpha1", Kind: "Widget"}

	if _, _, err := kc.ResolveGVR(widgetGVK); err != nil {
		t.Fatalf("initial ResolveGVR err = %v", err)
	}
	orc.syncKubeClient()
	if _, _, err := orc.KubeClient.ResolveGVR(widgetGVK); err != nil {
		t.Fatalf("ResolveGVR after syncKubeClient err = %v", err)
	}
	if discoveryHits.Load() != 1 {
		t.Errorf("syncKubeClient lost gvrCache; hits = %d, want 1", discoveryHits.Load())
	}
	orc.resetAPICaches()
	orc.syncKubeClient()
	if _, _, err := orc.KubeClient.ResolveGVR(widgetGVK); err != nil {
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

	orc, kcA := newTestKubeServerClient(t, srvA.URL)
	widgetGVK := schema.GroupVersionKind{Group: "custom.example.com", Version: "v1alpha1", Kind: "Widget"}
	if _, _, err := kcA.ResolveGVR(widgetGVK); err != nil {
		t.Fatalf("ResolveGVR on cluster A err = %v", err)
	}
	if !strings.Contains(gotAccept, "application/json") {
		t.Errorf("discovery Accept header = %q, want application/json", gotAccept)
	}

	// resetManagedDynamicClient must NOT resurrect cluster A's discClient.
	orc.ResetManagedDynamicClient()
	orc.resetAPICaches()
	orc.syncKubeClient()
	if _, _, err := orc.KubeClient.ResolveGVR(widgetGVK); !errors.Is(err, errDiscClientUninitialized) {
		t.Fatalf("ResolveGVR after resetManagedDynamicClient err = %v, want errDiscClientUninitialized", err)
	}
	if hitsA.Load() != 1 {
		t.Errorf("cluster A discovery hits after reset = %d, want 1", hitsA.Load())
	}

	// Re-init on cluster A, then SetDynamicClient must clear discClient cleanly too.
	if _, err := orc.RequireKubeClient(); err != nil {
		t.Fatalf("re-init requireKubeClient err = %v", err)
	}
	orc.SetDynamicClient(&k8stest.VersionTrackingDynamicClient{})
	orc.syncKubeClient()
	if _, _, err := orc.KubeClient.ResolveGVR(widgetGVK); !errors.Is(err, errDiscClientUninitialized) {
		t.Fatalf("ResolveGVR after SetDynamicClient err = %v, want errDiscClientUninitialized", err)
	}
}

func TestGetDynamicClient_FailedContextSwitchDoesNotLeakPriorClient(t *testing.T) {
	var hitsA atomic.Int32
	srvA := k8stest.NewCountingVersionAndListServer(t, &hitsA)
	orc, _ := newTestKubeServerClient(t, srvA.URL)

	// Switch to a missing context and trigger a failed getDynamicClient().
	orc.KubeContext = "missing-ctx-b"
	if _, err := orc.GetDynamicClient(); err == nil || !strings.Contains(err.Error(), "missing-ctx-b") {
		t.Fatalf("getDynamicClient(missing-ctx-b) err = %v, want error naming missing-ctx-b", err)
	}
	// Subsequent requireKubeClient must NOT silently return Cluster A's stale client!
	if kc, err := orc.RequireKubeClient(); err == nil || !strings.Contains(err.Error(), "missing-ctx-b") {
		t.Fatalf("requireKubeClient() after failed context switch = (%T, %v), want error naming missing-ctx-b", kc, err)
	}
	if hitsA.Load() != 0 {
		t.Errorf("cluster A received %d hits after context switch failure, want 0", hitsA.Load())
	}
}

func TestRequireKubeClient_LazyManagedClientInit(t *testing.T) {
	t.Parallel()
	orcLazy := newTestClient()
	orcLazy.KubeContext = k8stest.TestContext
	orcLazy.KubeconfigLoader = k8stest.StaticLoader(k8stest.KubeconfigWith("https://127.0.0.1:6443", nil, nil, k8stest.TestContext))
	kc, err := orcLazy.RequireKubeClient()
	if err != nil || kc == nil || orcLazy.DynClient == nil || !orcLazy.dynClientManaged || orcLazy.dynClientContext != k8stest.TestContext {
		t.Errorf("lazy managed client init = (kc=%v, err=%v, managed=%v, ctx=%q), want initialized managed client", kc != nil, err, orcLazy.dynClientManaged, orcLazy.dynClientContext)
	}
}

func TestIsAPIVersionMissing(t *testing.T) {
	t.Parallel()
	gr := KueueGVR(KueueAPIVersion, "localqueues").GroupResource()
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil error", err: nil, want: false},
		{name: "NoResourceMatchError", err: &apimeta.NoResourceMatchError{PartialResource: KueueGVR(KueueAPIVersion, "localqueues")}, want: true},
		{name: "NoKindMatchError", err: &apimeta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "kueue.x-k8s.io", Kind: "LocalQueue"}}, want: true},
		{name: "unnamed 404 (collection/API version absent)", err: apierrors.NewNotFound(gr, ""), want: true},
		{name: "nil-details 404 (apiserver route absent)", err: &apierrors.StatusError{ErrStatus: metav1.Status{Status: metav1.StatusFailure, Reason: metav1.StatusReasonNotFound, Code: 404, Message: "the server could not find the requested resource"}}, want: true},
		{name: "named-object 404 (API exists, object missing)", err: apierrors.NewNotFound(gr, "my-lq"), want: false},
		{name: "403 Forbidden", err: apierrors.NewForbidden(gr, "my-lq", errors.New("denied")), want: false},
		{name: "transport error", err: errors.New("connection refused"), want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsAPIVersionMissing(tc.err); got != tc.want {
				t.Errorf("IsAPIVersionMissing(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestOIDCAuthProviderRegistered(t *testing.T) {
	t.Parallel()
	cfg := clientcmdapi.NewConfig()
	cfg.Clusters["oidc-k8s"] = &clientcmdapi.Cluster{Server: "https://127.0.0.1:6443"}
	cfg.AuthInfos["oidc-user"] = &clientcmdapi.AuthInfo{
		AuthProvider: &clientcmdapi.AuthProviderConfig{
			Name: "oidc",
			Config: map[string]string{
				"idp-issuer-url": "https://dex.example.com",
				"client-id":      "k8s-cli",
				"id-token":       "header.payload.sig",
			},
		},
	}
	cfg.Contexts["oidc-ctx"] = &clientcmdapi.Context{Cluster: "oidc-k8s", AuthInfo: "oidc-user"}
	cfg.CurrentContext = "oidc-ctx"

	restCfg, err := clientcmd.NewNonInteractiveClientConfig(*cfg, "oidc-ctx", &clientcmd.ConfigOverrides{}, nil).ClientConfig()
	if err != nil {
		t.Fatalf("ClientConfig(oidc) error = %v", err)
	}
	if _, err := rest.TransportFor(restCfg); err != nil {
		t.Fatalf("rest.TransportFor(oidc) error = %v, want registered oidc auth-provider", err)
	}
}

func TestParseJobStatus_CompletionTime(t *testing.T) {
	t.Parallel()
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

func newAPIGroupTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/apis/kueue.x-k8s.io":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"kind":"APIGroup","apiVersion":"v1","name":"kueue.x-k8s.io"}`))
		case "/apis/slice.tpu.google.com/v1alpha1":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"kind":"APIResourceList","groupVersion":"slice.tpu.google.com/v1alpha1","resources":[]}`))
		case "/apis/html.example.com":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html>login</html>`))
		case "/apis/empty.example.com":
			w.WriteHeader(http.StatusOK)
		case "/apis/large-text.example.com":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte(strings.Repeat("x", maxProbeErrorBodyBytes) + "TAIL_TRUNCATED"))
		case "/apis/missing-status.example.com":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`))
		case "/apis/missing-plain.example.com":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("404 page not found\n"))
		case "/apis/forbidden.example.com":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden","code":403}`))
		case "/apis/slow.example.com":
			<-r.Context().Done()
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newAPIGroupTestClient(t *testing.T) (KubeClient, *atomic.Int32) {
	t.Helper()
	var kubeconfigLoads atomic.Int32
	srv := newAPIGroupTestServer(t)
	orc := newTestClient()
	orc.KubeContext = k8stest.TestContext
	cfg := k8stest.KubeconfigWith(srv.URL, nil, nil, k8stest.TestContext)
	orc.KubeconfigLoader = func() (*clientcmdapi.Config, error) {
		kubeconfigLoads.Add(1)
		return cfg, nil
	}
	kc, err := orc.RequireKubeClient()
	if err != nil {
		t.Fatalf("RequireKubeClient() err = %v", err)
	}
	return kc, &kubeconfigLoads
}

func TestDefaultKubeClient_HasAPIGroupVersion(t *testing.T) {
	t.Parallel()
	kc, kubeconfigLoads := newAPIGroupTestClient(t)
	loadsAfterInit := kubeconfigLoads.Load()

	for _, gv := range []string{"kueue.x-k8s.io", "/kueue.x-k8s.io/", "slice.tpu.google.com/v1alpha1"} {
		ok, err := kc.HasAPIGroupVersion(context.Background(), gv)
		if err != nil || !ok {
			t.Errorf("HasAPIGroupVersion(%q) = (%v, %v), want (true, nil)", gv, ok, err)
		}
	}
	for _, gv := range []string{"missing-status.example.com", "missing-plain.example.com", "  ", "///"} {
		ok, err := kc.HasAPIGroupVersion(context.Background(), gv)
		if err != nil || ok {
			t.Errorf("HasAPIGroupVersion(%q) = (%v, %v), want (false, nil)", gv, ok, err)
		}
	}
	if got := kubeconfigLoads.Load(); got != loadsAfterInit {
		t.Errorf("HasAPIGroupVersion reloaded kubeconfig: loads = %d, want %d", got, loadsAfterInit)
	}
}

func TestDefaultKubeClient_HasAPIGroupVersion_Errors(t *testing.T) {
	t.Parallel()
	kc, _ := newAPIGroupTestClient(t)

	nonJSONWith := func(sub string) func(error) bool {
		return func(err error) bool {
			return strings.Contains(err.Error(), "non-JSON") && strings.Contains(err.Error(), sub)
		}
	}
	for _, tc := range []struct {
		name  string
		gv    string
		check func(error) bool
	}{
		{name: "non-JSON 200", gv: "html.example.com", check: nonJSONWith("HTML response from proxy/gateway")},
		{name: "empty 200", gv: "empty.example.com", check: nonJSONWith("empty body")},
		{name: "oversized non-JSON 200", gv: "large-text.example.com", check: func(err error) bool {
			return strings.Contains(err.Error(), "non-JSON") && !strings.Contains(err.Error(), "TAIL_TRUNCATED")
		}},
		{name: "403", gv: "forbidden.example.com", check: apierrors.IsForbidden},
		{name: "503", gv: "unavailable.example.com", check: apierrors.IsServiceUnavailable},
	} {
		ok, err := kc.HasAPIGroupVersion(context.Background(), tc.gv)
		if err == nil || ok || !tc.check(err) {
			t.Errorf("HasAPIGroupVersion(%s) = (%v, %v), want matching error", tc.name, ok, err)
		}
	}

	timeoutCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if ok, err := kc.HasAPIGroupVersion(timeoutCtx, "slow.example.com"); !errors.Is(err, context.DeadlineExceeded) || ok {
		t.Errorf("HasAPIGroupVersion(timeout) = (%v, %v), want DeadlineExceeded", ok, err)
	}
	if ok, err := (&DefaultKubeClient{}).HasAPIGroupVersion(context.Background(), "kueue.x-k8s.io"); !errors.Is(err, errDiscClientUninitialized) || ok {
		t.Errorf("HasAPIGroupVersion(nil discClient) = (%v, %v), want errDiscClientUninitialized", ok, err)
	}
	if ok, err := (&DefaultKubeClient{discClient: &restGVRDiscoverer{}}).HasAPIGroupVersion(context.Background(), "kueue.x-k8s.io"); !errors.Is(err, errDiscClientUninitialized) || ok {
		t.Errorf("HasAPIGroupVersion(nil restClient) = (%v, %v), want errDiscClientUninitialized", ok, err)
	}
}

func TestDefaultKubeClient_HasAPIGroupVersion_ContextGuard(t *testing.T) {
	t.Parallel()
	var gotDeadline time.Time
	var hasDeadline bool
	rc, err := newUnversionedRESTClient(&rest.Config{Host: "https://example.invalid"}, &http.Client{
		Transport: k8stest.RoundTripFunc(func(r *http.Request) (*http.Response, error) {
			gotDeadline, hasDeadline = r.Context().Deadline()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{}`)),
			}, nil
		}),
	})
	if err != nil {
		t.Fatalf("newUnversionedRESTClient() err = %v", err)
	}
	kc := &DefaultKubeClient{discClient: &restGVRDiscoverer{restClient: rc}}

	for _, tc := range []struct {
		name  string
		ctxFn func() context.Context
	}{
		{name: "nil context", ctxFn: func() context.Context { return nil }},
		{name: "unbounded context", ctxFn: context.Background},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hasDeadline = false
			ok, err := kc.HasAPIGroupVersion(tc.ctxFn(), "kueue.x-k8s.io")
			if err != nil || !ok {
				t.Fatalf("HasAPIGroupVersion() = (%v, %v), want (true, nil)", ok, err)
			}
			if rem := time.Until(gotDeadline); !hasDeadline || rem <= 0 || rem > defaultKubeClientTimeout+time.Second {
				t.Errorf("deadline = (%v, ok=%v), want within (0, %v]", gotDeadline, hasDeadline, defaultKubeClientTimeout)
			}
		})
	}
}

func TestHasAPIGroupVersion(t *testing.T) {
	const testGroupVersion = "kueue.x-k8s.io"

	t.Run("present API group returns true with zero kubectl calls", func(t *testing.T) {
		mockExec := k8stest.NewMockExecutor(nil)
		var gotGV string
		kc := &k8stest.MockKubeClient{
			HasAPIGroupVersionFunc: func(_ context.Context, gv string) (bool, error) {
				gotGV = gv
				return true, nil
			},
		}
		orc := newMockedTestClient(mockExec)
		orc.KubeContext = "k8s-ctx"
		orc.SetKubeClient(kc)

		ok, err := orc.hasAPIGroupVersion("/" + testGroupVersion + "/")
		if err != nil || !ok {
			t.Fatalf("hasAPIGroupVersion = (%v, %v), want (true, nil)", ok, err)
		}
		if gotGV != testGroupVersion {
			t.Errorf("probed GV = %q, want %q", gotGV, testGroupVersion)
		}
		if len(mockExec.Calls) != 0 {
			t.Errorf("expected 0 kubectl calls, got %v", mockExec.Calls)
		}
	})

	t.Run("404 NotFound returns false without error", func(t *testing.T) {
		mockExec := k8stest.NewMockExecutor(nil)
		kc := &k8stest.MockKubeClient{APIGroups: map[string]bool{}}
		orc := newMockedTestClient(mockExec)
		orc.KubeContext = "generic-ctx"
		orc.SetKubeClient(kc)

		ok, err := orc.hasAPIGroupVersion(testGroupVersion)
		if err != nil || ok {
			t.Errorf("hasAPIGroupVersion = (%v, %v), want (false, nil)", ok, err)
		}
		if len(mockExec.Calls) != 0 {
			t.Errorf("expected 0 kubectl calls, got %v", mockExec.Calls)
		}
	})
}

func TestHasAPIGroupVersion_ErrorsAndBlankInputs(t *testing.T) {
	t.Parallel()
	const testGroupVersion = "kueue.x-k8s.io"
	errForbidden := apierrors.NewForbidden(schema.GroupResource{Group: testGroupVersion}, "", errors.New("denied"))

	for _, tc := range []struct {
		name          string
		probeErr      error
		wantErrSubstr string
		wantWrapped   error
	}{
		{name: "deadline exceeded", probeErr: fmt.Errorf("failed to query Kubernetes API group %q: timed out: %w", testGroupVersion, context.DeadlineExceeded), wantErrSubstr: "timed out", wantWrapped: context.DeadlineExceeded},
		{name: "forbidden error", probeErr: errForbidden, wantErrSubstr: "denied", wantWrapped: errForbidden},
		{name: "connection refused", probeErr: errors.New("dial tcp 127.0.0.1:4040: connect: connection refused"), wantErrSubstr: "connection refused"},
	} {
		mockExec := k8stest.NewMockExecutor(nil)
		orc := newMockedTestClient(mockExec)
		orc.KubeContext = "err-ctx"
		orc.SetKubeClient(&k8stest.MockKubeClient{
			APIGroupErrs: map[string]error{testGroupVersion: tc.probeErr},
		})
		ok, err := orc.hasAPIGroupVersion(testGroupVersion)
		if err == nil || ok {
			t.Errorf("%s: expected error from hasAPIGroupVersion, got (%v, %v)", tc.name, ok, err)
			continue
		}
		if tc.wantWrapped != nil && !errors.Is(err, tc.wantWrapped) {
			t.Errorf("%s: expected wrapped %v, got %v", tc.name, tc.wantWrapped, err)
		}
		if !strings.Contains(err.Error(), tc.wantErrSubstr) {
			t.Errorf("%s: err = %q, want substring %q", tc.name, err.Error(), tc.wantErrSubstr)
		}
		if len(mockExec.Calls) != 0 {
			t.Errorf("%s: expected 0 kubectl calls, got %v", tc.name, mockExec.Calls)
		}
	}
	orcInitErr := newMockedTestClient(k8stest.NewMockExecutor(nil))
	orcInitErr.SetKubeClient(nil)
	orcInitErr.KubeContext = "missing-ctx"
	if ok, err := orcInitErr.hasAPIGroupVersion(testGroupVersion); err == nil || ok || !strings.Contains(err.Error(), `failed to query Kubernetes API group "kueue.x-k8s.io"`) {
		t.Errorf("init-error hasAPIGroupVersion = (%v, %v), want wrapped client init error", ok, err)
	}
	assertHasAPIGroupVersionBlankGuards(t, testGroupVersion)
	assertHasAPIGroupVersionClearsStaleClients(t, testGroupVersion)
}

func assertHasAPIGroupVersionBlankGuards(t *testing.T, nonBlankGV string) {
	t.Helper()
	blankExec := k8stest.NewMockExecutor(nil)
	orcBlank := newMockedTestClient(blankExec)
	orcBlank.KubeClient = nil
	for _, blank := range []string{"  ", "/ /", "/ / /", "///"} {
		if ok, err := orcBlank.hasAPIGroupVersion(blank); err != nil || ok {
			t.Fatalf("hasAPIGroupVersion(%q) = (%v, %v), want (false, nil)", blank, ok, err)
		}
	}
	if ok, err := orcBlank.hasAPIGroupVersion(nonBlankGV); err == nil || ok || !strings.Contains(err.Error(), "--context") {
		t.Fatalf("blank kubeContext hasAPIGroupVersion(%q) = (%v, %v), want explicit --context error", nonBlankGV, ok, err)
	}
	if len(blankExec.Calls) != 0 {
		t.Fatalf("expected 0 kubectl calls on blank kubeContext, got %v", blankExec.Calls)
	}
}

func assertHasAPIGroupVersionClearsStaleClients(t *testing.T, nonBlankGV string) {
	t.Helper()
	srv := newAPIGroupTestServer(t)
	orc := newTestClient()
	orc.KubeContext = k8stest.TestContext
	cfg := k8stest.KubeconfigWith(srv.URL, nil, nil, k8stest.TestContext)
	orc.KubeconfigLoader = func() (*clientcmdapi.Config, error) { return cfg, nil }
	if _, err := orc.RequireKubeClient(); err != nil {
		t.Fatalf("RequireKubeClient() err = %v", err)
	}
	orc.cacheProbedClient(k8stest.TestContext, &rest.Config{Host: srv.URL}, &http.Client{})
	orc.KubeContext = ""

	if ok, err := orc.hasAPIGroupVersion(nonBlankGV); err == nil || ok || !strings.Contains(err.Error(), "--context") {
		t.Fatalf("cleared KubeContext hasAPIGroupVersion(%q) = (%v, %v), want explicit --context error", nonBlankGV, ok, err)
	}
	if orc.DynClient != nil || orc.discClient != nil || orc.dynClientManaged || orc.probedContext != "" {
		t.Errorf("stale clients not cleared: dyn=%v disc=%v managed=%v probed=%q", orc.DynClient != nil, orc.discClient != nil, orc.dynClientManaged, orc.probedContext)
	}
}

func newSSARTestClient(t *testing.T, handler func(w http.ResponseWriter, r *http.Request, req authorizationv1.SelfSubjectAccessReview)) KubeClient {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/apis/authorization.k8s.io/v1/selfsubjectaccessreviews" {
			t.Errorf("unexpected SSAR request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var req authorizationv1.SelfSubjectAccessReview
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode SSAR request err = %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		handler(w, r, req)
	}))
	t.Cleanup(srv.Close)
	_, kc := newTestKubeServerClient(t, srv.URL)
	return kc
}

func TestDefaultKubeClient_CheckAccess(t *testing.T) {
	t.Parallel()

	t.Run("cluster-wide allowed", func(t *testing.T) {
		var gotAttrs authorizationv1.ResourceAttributes
		kc := newSSARTestClient(t, func(w http.ResponseWriter, _ *http.Request, req authorizationv1.SelfSubjectAccessReview) {
			if req.Spec.ResourceAttributes != nil {
				gotAttrs = *req.Spec.ResourceAttributes
			}
			req.Status.Allowed = true
			_ = json.NewEncoder(w).Encode(req)
		})
		allowed, err := kc.CheckAccess(context.Background(), "create", "apiextensions.k8s.io", "customresourcedefinitions", "")
		if err != nil || !allowed {
			t.Fatalf("CheckAccess() = (%v, %v), want (true, nil)", allowed, err)
		}
		wantAttrs := authorizationv1.ResourceAttributes{
			Verb:     "create",
			Group:    "apiextensions.k8s.io",
			Resource: "customresourcedefinitions",
		}
		if gotAttrs != wantAttrs {
			t.Errorf("SSAR attrs = %+v, want %+v", gotAttrs, wantAttrs)
		}
	})

	t.Run("namespaced denied", func(t *testing.T) {
		var gotNS string
		kc := newSSARTestClient(t, func(w http.ResponseWriter, _ *http.Request, req authorizationv1.SelfSubjectAccessReview) {
			if req.Spec.ResourceAttributes != nil {
				gotNS = req.Spec.ResourceAttributes.Namespace
			}
			req.Status.Allowed = false
			_ = json.NewEncoder(w).Encode(req)
		})
		allowed, err := kc.CheckAccess(context.Background(), "create", "", "pods", "ml-team")
		if err != nil || allowed {
			t.Fatalf("CheckAccess() = (%v, %v), want (false, nil)", allowed, err)
		}
		if gotNS != "ml-team" {
			t.Errorf("SSAR namespace = %q, want %q", gotNS, "ml-team")
		}
	})

	t.Run("allowed with evaluation error succeeds", func(t *testing.T) {
		kc := newSSARTestClient(t, func(w http.ResponseWriter, _ *http.Request, req authorizationv1.SelfSubjectAccessReview) {
			req.Status.Allowed = true
			req.Status.EvaluationError = "webhook unavailable"
			_ = json.NewEncoder(w).Encode(req)
		})
		allowed, err := kc.CheckAccess(context.Background(), "create", "", "persistentvolumes", "")
		if err != nil || !allowed {
			t.Fatalf("CheckAccess(allowed with evalErr) = (%v, %v), want (true, nil)", allowed, err)
		}
	})
}

func TestDefaultKubeClient_CheckAccess_ContextGuard(t *testing.T) {
	t.Parallel()
	var gotDeadline time.Time
	var hasDeadline bool
	dyn, err := dynamic.NewForConfigAndClient(&rest.Config{Host: "https://example.invalid"}, &http.Client{
		Transport: k8stest.RoundTripFunc(func(r *http.Request) (*http.Response, error) {
			gotDeadline, hasDeadline = r.Context().Deadline()
			return &http.Response{
				StatusCode: http.StatusCreated,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"apiVersion":"authorization.k8s.io/v1","kind":"SelfSubjectAccessReview","status":{"allowed":true}}`)),
			}, nil
		}),
	})
	if err != nil {
		t.Fatalf("dynamic.NewForConfigAndClient() err = %v", err)
	}
	kc := &DefaultKubeClient{dynClient: dyn}

	for _, tc := range []struct {
		name  string
		ctxFn func() context.Context
	}{
		{name: "nil context", ctxFn: func() context.Context { return nil }},
		{name: "unbounded context", ctxFn: context.Background},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hasDeadline = false
			allowed, err := kc.CheckAccess(tc.ctxFn(), "create", "", "persistentvolumes", "")
			if err != nil || !allowed {
				t.Fatalf("CheckAccess() = (%v, %v), want (true, nil)", allowed, err)
			}
			if rem := time.Until(gotDeadline); !hasDeadline || rem <= 0 || rem > defaultKubeClientTimeout+time.Second {
				t.Errorf("deadline = (%v, ok=%v), want within (0, %v]", gotDeadline, hasDeadline, defaultKubeClientTimeout)
			}
		})
	}
}

func TestDefaultKubeClient_CheckAccess_Errors(t *testing.T) {
	t.Parallel()

	t.Run("evaluation error returns error", func(t *testing.T) {
		kc := newSSARTestClient(t, func(w http.ResponseWriter, _ *http.Request, req authorizationv1.SelfSubjectAccessReview) {
			req.Status.Allowed = false
			req.Status.EvaluationError = "webhook unavailable"
			_ = json.NewEncoder(w).Encode(req)
		})
		if allowed, err := kc.CheckAccess(context.Background(), "create", "", "persistentvolumes", ""); err == nil || allowed || !strings.Contains(err.Error(), "webhook unavailable") {
			t.Errorf("CheckAccess(evalErr) = (%v, %v), want evaluation error", allowed, err)
		}
	})

	t.Run("API error and nil dynClient propagate error", func(t *testing.T) {
		kc := newSSARTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ authorizationv1.SelfSubjectAccessReview) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"ServiceUnavailable","code":503}`))
		})
		if allowed, err := kc.CheckAccess(context.Background(), "create", "", "namespaces", ""); !apierrors.IsServiceUnavailable(err) || allowed {
			t.Errorf("CheckAccess(apiErr) = (%v, %v), want ServiceUnavailable", allowed, err)
		}
		if allowed, err := (&DefaultKubeClient{}).CheckAccess(context.Background(), "create", "", "namespaces", ""); !errors.Is(err, errDynClientUninitialized) || allowed {
			t.Errorf("CheckAccess(nil dynClient) = (%v, %v), want errDynClientUninitialized", allowed, err)
		}
	})
}
