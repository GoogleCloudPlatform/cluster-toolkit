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
	"errors"
	"hpc-toolkit/pkg/orchestrator/internal/k8stest"
	"hpc-toolkit/pkg/shell"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

func TestKnownApplyResourceMappings_Scopes(t *testing.T) {
	t.Parallel()
	clusterScoped := []schema.GroupVersionKind{
		{Group: "", Version: "v1", Kind: "PersistentVolume"},
		{Group: "", Version: "v1", Kind: "Namespace"},
		{Group: "kueue.x-k8s.io", Version: "v1beta2", Kind: "ResourceFlavor"},
		{Group: "kueue.x-k8s.io", Version: "v1beta2", Kind: "ClusterQueue"},
		{Group: "kueue.x-k8s.io", Version: "v1beta2", Kind: "WorkloadPriorityClass"},
		{Group: "kueue.x-k8s.io", Version: "v1beta2", Kind: "Topology"},
		{Group: "kueue.x-k8s.io", Version: "v1alpha1", Kind: "Topology"},
		{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"},
		{Group: "scheduling.k8s.io", Version: "v1", Kind: "PriorityClass"},
		{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "ClusterRole"},
		{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "ClusterRoleBinding"},
		{Group: "storage.k8s.io", Version: "v1", Kind: "StorageClass"},
	}
	for _, gvk := range clusterScoped {
		entry, ok := knownApplyResourceMappings[gvk]
		if !ok || entry.namespaced || entry.gvr.Resource == "" {
			t.Errorf("knownApplyResourceMappings[%v] = (%v, ns=%v, ok=%v), want cluster-scoped static entry", gvk, entry.gvr, entry.namespaced, ok)
		}
	}

	namespacedKinds := []schema.GroupVersionKind{
		{Group: "", Version: "v1", Kind: "PersistentVolumeClaim"},
		{Group: "", Version: "v1", Kind: "Service"},
		{Group: "", Version: "v1", Kind: "ConfigMap"},
		{Group: "", Version: "v1", Kind: "Secret"},
		{Group: "batch", Version: "v1", Kind: "Job"},
		{Group: "jobset.x-k8s.io", Version: "v1alpha2", Kind: "JobSet"},
		{Group: "kueue.x-k8s.io", Version: "v1beta2", Kind: "LocalQueue"},
		{Group: "kueue.x-k8s.io", Version: "v1beta1", Kind: "LocalQueue"},
	}
	for _, gvk := range namespacedKinds {
		entry, ok := knownApplyResourceMappings[gvk]
		if !ok || !entry.namespaced || entry.gvr.Resource == "" {
			t.Errorf("knownApplyResourceMappings[%v] = (%v, ns=%v, ok=%v), want namespaced static entry", gvk, entry.gvr, entry.namespaced, ok)
		}
	}
}

func TestDecodeManifestObjects_ValidAndList(t *testing.T) {
	t.Parallel()
	t.Run("skips comments and empty docs and preserves order and int64", func(t *testing.T) {
		raw := `
# leading comment
---
---
null
---
apiVersion: v1
kind: PersistentVolume
metadata:
  name: gw-pv
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: gw-pvc
---
apiVersion: v1
kind: Service
metadata:
  name: my-job
---
apiVersion: batch/v1
kind: Job
metadata:
  name: my-job
spec:
  completions: 4
`
		objs, err := decodeManifestObjects([]byte(raw))
		if err != nil {
			t.Fatalf("decodeManifestObjects() err = %v", err)
		}
		var gotKinds []string
		for _, o := range objs {
			gotKinds = append(gotKinds, o.GetKind()+"/"+o.GetName())
		}
		wantKinds := []string{"PersistentVolume/gw-pv", "PersistentVolumeClaim/gw-pvc", "Service/my-job", "Job/my-job"}
		if !slices.Equal(gotKinds, wantKinds) {
			t.Fatalf("decoded order = %v, want %v", gotKinds, wantKinds)
		}
		completions, found, err := unstructured.NestedInt64(objs[3].Object, "spec", "completions")
		if err != nil || !found || completions != 4 {
			t.Errorf("spec.completions = (%d, found=%v, err=%v), want int64(4)", completions, found, err)
		}
	})

	t.Run("expands kind List including empty and nested Lists without requiring List metadata.name", func(t *testing.T) {
		raw := `
apiVersion: v1
kind: List
items: null
---
apiVersion: v1
kind: List
---
apiVersion: v1
kind: List
items:
- apiVersion: v1
  kind: ConfigMap
  metadata:
    name: cm-1
- apiVersion: v1
  kind: List
  items:
  - apiVersion: v1
    kind: Service
    metadata:
      name: svc-1
`
		objs, err := decodeManifestObjects([]byte(raw))
		if err != nil {
			t.Fatalf("decodeManifestObjects(List) err = %v", err)
		}
		if len(objs) != 2 || objs[0].GetName() != "cm-1" || objs[1].GetName() != "svc-1" {
			t.Fatalf("decoded List items = %+v, want [cm-1, svc-1]", objs)
		}
	})
}

func TestDecodeManifestObjects_RejectsInvalidOrEmpty(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		raw     string
		wantErr string
	}{
		{name: "empty", raw: "   \n---\n# only comment\n", wantErr: "no Kubernetes objects"},
		{name: "missing apiVersion", raw: "kind: Service\nmetadata:\n  name: s1\n", wantErr: "apiVersion"},
		{name: "missing kind", raw: "apiVersion: v1\nmetadata:\n  name: s1\n", wantErr: "kind"},
		{name: "malformed apiVersion extra slash", raw: "apiVersion: a/b/c\nkind: Job\nmetadata:\n  name: j1\n", wantErr: "failed to decode Kubernetes object"},
		{name: "malformed apiVersion empty version", raw: "apiVersion: kueue.x-k8s.io/\nkind: ResourceFlavor\nmetadata:\n  name: rf1\n", wantErr: "invalid apiVersion"},
		{name: "malformed apiVersion path traversal", raw: "apiVersion: ../version\nkind: Job\nmetadata:\n  name: j1\n", wantErr: "invalid apiVersion"},
		{name: "missing metadata.name", raw: "apiVersion: v1\nkind: Service\nmetadata:\n  generateName: s-\n", wantErr: "metadata.name"},
		{name: "List with invalid item", raw: "apiVersion: v1\nkind: List\nitems:\n- not-an-object\n", wantErr: "not a Kubernetes object"},
		{name: "List with leaf missing name", raw: "apiVersion: v1\nkind: List\nitems:\n- apiVersion: v1\n  kind: ConfigMap\n  metadata: {}\n", wantErr: "metadata.name"},
		{name: "malformed YAML", raw: "apiVersion: [unclosed", wantErr: "failed to parse manifest YAML"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := decodeManifestObjects([]byte(tc.raw)); err == nil || !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.wantErr)) {
				t.Fatalf("decodeManifestObjects(%s) err = %v, want substring %q", tc.name, err, tc.wantErr)
			}
		})
	}
}

func TestApplyManifestYAML_MultiDocOrderingAndScopes(t *testing.T) {
	kc := &k8stest.MockKubeClient{Namespace: "default"}
	orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
	orc.KubeClient = kc

	manifest := `
apiVersion: v1
kind: PersistentVolume
metadata:
  name: gw-pv
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: gw-pvc
---
apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: train-1
  namespace: team-a
`
	attempted, err := orc.applyManifestYAML([]byte(manifest), "team-a")
	if err != nil || !attempted {
		t.Fatalf("applyManifestYAML() = (attempted=%v, err=%v), want (true, nil)", attempted, err)
	}
	if len(kc.Applied) != 3 {
		t.Fatalf("applied count = %d, want 3", len(kc.Applied))
	}
	if kc.Applied[0].GVR != PVGVR || kc.Applied[0].Namespace != "" || kc.Applied[0].Object.GetNamespace() != "" {
		t.Errorf("doc[0] PV = (gvr=%v, ns=%q, objNS=%q), want cluster-scoped", kc.Applied[0].GVR, kc.Applied[0].Namespace, kc.Applied[0].Object.GetNamespace())
	}
	if kc.Applied[1].GVR != PVCGVR || kc.Applied[1].Namespace != "team-a" || kc.Applied[1].Object.GetNamespace() != "team-a" {
		t.Errorf("doc[1] PVC = (gvr=%v, ns=%q, objNS=%q), want namespace team-a", kc.Applied[1].GVR, kc.Applied[1].Namespace, kc.Applied[1].Object.GetNamespace())
	}
	if kc.Applied[2].GVR != JobSetGVR || kc.Applied[2].Namespace != "team-a" {
		t.Errorf("doc[2] JobSet = (gvr=%v, ns=%q), want namespace team-a", kc.Applied[2].GVR, kc.Applied[2].Namespace)
	}
}

func TestApplyManifestYAML_PreValidationZeroAPICalls(t *testing.T) {
	cases := []struct {
		name      string
		namespace string
		manifest  string
		resolveFn func(schema.GroupVersionKind) (schema.GroupVersionResource, bool, error)
		wantErr   string
	}{
		{
			name:      "doc #2 namespace mismatch",
			namespace: "team-a",
			manifest:  "apiVersion: v1\nkind: Service\nmetadata:\n  name: svc-1\n---\napiVersion: batch/v1\nkind: Job\nmetadata:\n  name: job-1\n  namespace: team-b\n",
			wantErr:   `does not match the namespace "team-a"`,
		},
		{
			name:      "cluster-scoped object with metadata.namespace",
			namespace: "",
			manifest:  "apiVersion: kueue.x-k8s.io/v1beta2\nkind: ResourceFlavor\nmetadata:\n  name: bad-rf\n  namespace: team-a\n",
			wantErr:   "cluster-scoped",
		},
		{
			name:      "doc #2 unknown CRD discovery failure",
			namespace: "team-a",
			manifest:  "apiVersion: v1\nkind: Service\nmetadata:\n  name: svc-1\n---\napiVersion: custom.example.com/v1\nkind: Widget\nmetadata:\n  name: w-1\n",
			resolveFn: func(gvk schema.GroupVersionKind) (schema.GroupVersionResource, bool, error) {
				return schema.GroupVersionResource{}, false, apierrors.NewNotFound(schema.GroupResource{Group: gvk.Group}, "")
			},
			wantErr: "ensure the required CRD or operator is installed",
		},
		{
			name:      "CR appearing before its CRD is rejected before any write",
			namespace: "team-a",
			manifest:  "apiVersion: ml.example.com/v1alpha1\nkind: Widget\nmetadata:\n  name: w-1\n---\napiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\nmetadata:\n  name: widgets.ml.example.com\nspec:\n  group: ml.example.com\n",
			resolveFn: func(gvk schema.GroupVersionKind) (schema.GroupVersionResource, bool, error) {
				return schema.GroupVersionResource{}, false, apierrors.NewNotFound(schema.GroupResource{Group: gvk.Group}, "")
			},
			wantErr: "ensure the required CRD or operator is installed",
		},
		{
			name:      "non-NotFound discovery error with prior CRD fails fast with 0 writes",
			namespace: "team-a",
			manifest:  "apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\nmetadata:\n  name: widgets.ml.example.com\nspec:\n  group: ml.example.com\n---\napiVersion: ml.example.com/v1alpha1\nkind: Widget\nmetadata:\n  name: w-1\n",
			resolveFn: func(schema.GroupVersionKind) (schema.GroupVersionResource, bool, error) {
				return schema.GroupVersionResource{}, false, apierrors.NewInternalError(errors.New("apiserver overloaded"))
			},
			wantErr: "failed to discover Kubernetes API",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kc := &k8stest.MockKubeClient{Namespace: "default", ResolveGVRFunc: tc.resolveFn}
			orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
			orc.KubeClient = kc

			attempted, err := orc.applyManifestYAML([]byte(tc.manifest), tc.namespace)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("applyManifestYAML() err = %v, want substring %q", err, tc.wantErr)
			}
			if attempted || len(kc.Applied) != 0 {
				t.Errorf("pre-validation failure must make 0 API calls (attempted=%v, applied=%d)", attempted, len(kc.Applied))
			}
		})
	}
}

func TestApplyManifestYAML_PinnedContextNamespaceFallback(t *testing.T) {
	kc := &k8stest.MockKubeClient{Namespace: "default"}
	orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
	orc.KubeClient = kc
	orc.KubeContext = k8stest.TestContext
	cfg := clientcmdapi.NewConfig()
	cfg.Contexts[k8stest.TestContext] = &clientcmdapi.Context{Cluster: k8stest.TestContext, Namespace: "ctx-ns"}
	orc.KubeconfigLoader = k8stest.StaticLoader(cfg)

	manifest := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm-ctx\n"
	if _, err := orc.applyManifestYAML([]byte(manifest), ""); err != nil {
		t.Fatalf("applyManifestYAML() err = %v", err)
	}
	if len(kc.Applied) != 1 || kc.Applied[0].Namespace != "ctx-ns" || kc.Applied[0].Object.GetNamespace() != "ctx-ns" {
		t.Fatalf("applied = %+v, want namespace ctx-ns from pinned context", kc.Applied)
	}
}

func TestApplyManifestYAML_CustomCRDLazyDiscovery(t *testing.T) {
	customGVR := schema.GroupVersionResource{Group: "ml.example.com", Version: "v1alpha1", Resource: "trainingruns"}
	kc := &k8stest.MockKubeClient{
		Namespace: "default",
		ResolveGVRFunc: func(gvk schema.GroupVersionKind) (schema.GroupVersionResource, bool, error) {
			if gvk.Group == "ml.example.com" && gvk.Kind == "TrainingRun" {
				return customGVR, true, nil
			}
			return schema.GroupVersionResource{}, false, errors.New("unexpected gvk")
		},
	}
	orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
	orc.KubeClient = kc

	manifest := "apiVersion: ml.example.com/v1alpha1\nkind: TrainingRun\nmetadata:\n  name: run-1\n"
	if _, err := orc.applyManifestYAML([]byte(manifest), "ml"); err != nil {
		t.Fatalf("applyManifestYAML(custom CRD) err = %v", err)
	}
	if len(kc.Applied) != 1 || kc.Applied[0].GVR != customGVR || kc.Applied[0].Namespace != "ml" {
		t.Fatalf("applied = %+v, want custom GVR in namespace ml", kc.Applied)
	}
}

func TestApplyManifestYAML_PartialApplyFailureRollbackTracking(t *testing.T) {
	notFoundErr := apierrors.NewNotFound(JobGVR.GroupResource(), "job-1")
	kc := &k8stest.MockKubeClient{
		Namespace: "default",
		ApplyErrs: map[string]error{"jobs": notFoundErr},
	}
	orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
	orc.KubeClient = kc

	manifest := "apiVersion: v1\nkind: Service\nmetadata:\n  name: job-1\n---\napiVersion: batch/v1\nkind: Job\nmetadata:\n  name: job-1\n"
	attempted, err := orc.applyManifestYAML([]byte(manifest), "ml")
	if !attempted {
		t.Fatalf("attempted = false, want true after Service succeeded and Job failed")
	}
	if err == nil || !strings.Contains(err.Error(), `Job "job-1" in namespace "ml"`) {
		t.Fatalf("err = %v, want actionable Job/namespace message", err)
	}
	if !IsNotFoundOrNoMatchError(err) {
		t.Errorf("wrapped error lost NotFound status for k8s.IsNotFoundOrNoMatchError: %v", err)
	}

	// Cluster-scoped apply error omits "in namespace".
	rfKC := &k8stest.MockKubeClient{
		Namespace: "default",
		ApplyErrs: map[string]error{"resourceflavors": apierrors.NewForbidden(schema.GroupResource{Group: "kueue.x-k8s.io", Resource: "resourceflavors"}, "rf-1", errors.New("denied"))},
	}
	orc.KubeClient = rfKC
	attempted, err = orc.applyManifestYAML([]byte("apiVersion: kueue.x-k8s.io/v1beta2\nkind: ResourceFlavor\nmetadata:\n  name: rf-1\n"), "")
	if !attempted || err == nil || !strings.Contains(err.Error(), `failed to apply ResourceFlavor "rf-1":`) || strings.Contains(err.Error(), "in namespace") {
		t.Fatalf("cluster-scoped applyManifestYAML() = (attempted=%v, err=%v), want cluster-scoped format without namespace", attempted, err)
	}
}

func TestApplyManifestFile_ResetsGVRCache(t *testing.T) {
	var discoveryHits atomic.Int32
	srv := newTestDiscoveryServer(t, &discoveryHits)
	orc, kc := newTestKubeServerClient(t, srv.URL)
	widgetGVK := schema.GroupVersionKind{Group: "custom.example.com", Version: "v1alpha1", Kind: "Widget"}

	if _, _, err := kc.ResolveGVR(widgetGVK); err != nil {
		t.Fatalf("ResolveGVR(Widget) err = %v", err)
	}
	orc.Executor = k8stest.NewMockExecutor(map[string][]shell.CommandResult{"kubectl apply -f": {{ExitCode: 0}}})
	if err := orc.applyManifestFile("/tmp/addon.yaml"); err != nil {
		t.Fatalf("applyManifestFile() err = %v", err)
	}
	if _, found, fetched := orc.gvrCache.lookup(widgetGVK); found || fetched {
		t.Errorf("gvrCache.lookup after applyManifestFile = (found=%v, fetched=%v), want (false, false)", found, fetched)
	}
}

func TestApplyManifestYAML_LazyPinnedContextReadAndTrimmedNamespace(t *testing.T) {
	t.Run("skips kubeconfig load when explicit namespace or cluster-scoped object", func(t *testing.T) {
		loadCalls := 0
		orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
		orc.KubeClient = &k8stest.MockKubeClient{Namespace: "default"}
		orc.KubeContext = k8stest.TestContext
		orc.KubeconfigLoader = func() (*clientcmdapi.Config, error) {
			loadCalls++
			return clientcmdapi.NewConfig(), nil
		}

		namespacedDoc := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm-1\n"
		if _, err := orc.applyManifestYAML([]byte(namespacedDoc), "team-a"); err != nil {
			t.Fatalf("applyManifestYAML(explicit ns) err = %v", err)
		}
		clusterScopedDoc := "apiVersion: kueue.x-k8s.io/v1beta2\nkind: ResourceFlavor\nmetadata:\n  name: rf-1\n"
		if _, err := orc.applyManifestYAML([]byte(clusterScopedDoc), ""); err != nil {
			t.Fatalf("applyManifestYAML(cluster-scoped) err = %v", err)
		}
		if loadCalls != 0 {
			t.Errorf("kubeconfigLoader called %d times, want 0 when fallback context namespace is unneeded", loadCalls)
		}
	})

	t.Run("normalizes whitespace-padded metadata.namespace on object body", func(t *testing.T) {
		kc := &k8stest.MockKubeClient{Namespace: "default"}
		orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
		orc.KubeClient = kc

		doc := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm-trim\n  namespace: ' team-a '\n"
		if _, err := orc.applyManifestYAML([]byte(doc), "team-a"); err != nil {
			t.Fatalf("applyManifestYAML(padded ns) err = %v", err)
		}
		if len(kc.Applied) != 1 || kc.Applied[0].Namespace != "team-a" || kc.Applied[0].Object.GetNamespace() != "team-a" {
			t.Fatalf("applied = %+v, want trimmed namespace 'team-a' on URL and object", kc.Applied)
		}
	})

	t.Run("clears whitespace-only metadata.namespace on cluster-scoped object", func(t *testing.T) {
		kc := &k8stest.MockKubeClient{Namespace: "default"}
		orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
		orc.KubeClient = kc

		doc := "apiVersion: kueue.x-k8s.io/v1beta2\nkind: ResourceFlavor\nmetadata:\n  name: rf-blank-ns\n  namespace: '  '\n"
		if _, err := orc.applyManifestYAML([]byte(doc), "team-a"); err != nil {
			t.Fatalf("applyManifestYAML(cluster-scoped blank ns) err = %v", err)
		}
		if len(kc.Applied) != 1 || kc.Applied[0].Namespace != "" {
			t.Fatalf("applied = %+v, want empty target namespace", kc.Applied)
		}
		if _, exists, _ := unstructured.NestedFieldNoCopy(kc.Applied[0].Object.Object, "metadata", "namespace"); exists {
			t.Errorf("cluster-scoped object retained metadata.namespace: %#v", kc.Applied[0].Object.Object["metadata"])
		}
	})
}

func TestValidateWorkloadName(t *testing.T) {
	t.Parallel()
	for _, valid := range []string{"", "a", "my-job-1"} {
		if err := ValidateWorkloadName(valid); err != nil {
			t.Errorf("ValidateWorkloadName(%q) err = %v, want nil", valid, err)
		}
	}
	for _, invalid := range []string{"123", "1job", "Upper", "bad_name", "-start", "end-", "bad\"quote", "line\nbreak"} {
		err := ValidateWorkloadName(invalid)
		if err == nil || !strings.Contains(err.Error(), "DNS-1035") {
			t.Errorf("ValidateWorkloadName(%q) err = %v, want DNS-1035 error", invalid, err)
		}
	}
}

func TestApplyWorkloadManifestWithTracking_DryRunOutPermissions(t *testing.T) {
	t.Parallel()
	outPath := filepath.Join(t.TempDir(), "dry-run.yaml")
	orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
	manifest := "apiVersion: batch/v1\nkind: Job\nmetadata:\n  name: demo\nspec:\n  template:\n    spec:\n      restartPolicy: Never\n      containers:\n      - name: main\n        image: busybox\n"
	attempted, err := orc.ApplyWorkloadManifestWithTracking(manifest, outPath, "demo", "Kubernetes", nil)
	if err != nil || attempted {
		t.Fatalf("ApplyWorkloadManifestWithTracking(dry-run) = (%v, %v), want (false, nil)", attempted, err)
	}
	if runtime.GOOS == "windows" {
		return
	}
	info, err := os.Stat(outPath)
	if err != nil {
		t.Fatalf("Stat(%s): %v", outPath, err)
	}
	if got := info.Mode().Perm(); got != 0600 {
		t.Errorf("dry-run manifest mode = %04o, want 0600", got)
	}

	// Overwriting an existing 0644 regular file must tighten permissions to 0600.
	if err := os.Chmod(outPath, 0644); err != nil {
		t.Fatalf("Chmod(%s): %v", outPath, err)
	}
	attempted, err = orc.ApplyWorkloadManifestWithTracking(manifest, outPath, "demo", "Kubernetes", nil)
	if err != nil || attempted {
		t.Fatalf("ApplyWorkloadManifestWithTracking(dry-run overwrite) = (%v, %v), want (false, nil)", attempted, err)
	}
	info, err = os.Stat(outPath)
	if err != nil {
		t.Fatalf("Stat(%s): %v", outPath, err)
	}
	if got := info.Mode().Perm(); got != 0600 {
		t.Errorf("overwritten dry-run manifest mode = %04o, want 0600", got)
	}
}
