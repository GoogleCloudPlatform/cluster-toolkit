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
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/internal/k8stest"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// newTestClient builds a bare k8s.Client and applies setup to install fixtures.
func newTestClient(setup ...func(*Client)) *Client {
	c := NewClient(nil)
	c.Executor = nil
	for _, s := range setup {
		s(c)
	}
	return c
}

// newMockedTestClient builds a test Client that runs commands through executor, talks to an
// in-memory KubeClient, reads an empty kubeconfig, and treats every context as reachable.
func newMockedTestClient(executor Executor) *Client {
	return newTestClient(func(c *Client) {
		c.Executor = executor
		c.KubeClient = &k8stest.MockKubeClient{Namespace: "default"}
		// Never read the developer's real kubeconfig in unit tests.
		c.KubeconfigLoader = func() (*clientcmdapi.Config, error) { return clientcmdapi.NewConfig(), nil }
		c.ContextProber = func(string) (ProbeOutcome, string) { return ProbeOK, "" }
		c.LogsRetryInterval = time.Millisecond
	})
}

func TestNewClient(t *testing.T) {
	t.Parallel()
	c := NewClient(nil)
	if _, ok := c.Executor.(*defaultExecutor); !ok {
		t.Fatalf("NewClient().Executor = %T, want *defaultExecutor", c.Executor)
	}
	if c.ContextResolver == nil {
		t.Fatalf("NewClient(nil).ContextResolver = nil, want defaultContextResolver")
	}

	called := false
	custom := func(cfg *clientcmdapi.Config, clusterName, location, projectID string) (string, *clientcmdapi.Context, string, bool) {
		called = true
		return "custom-ctx", &clientcmdapi.Context{Namespace: "custom-ns"}, clusterName, true
	}
	c2 := NewClient(custom)
	c2.KubeconfigLoader = k8stest.StaticLoader(clientcmdapi.NewConfig())
	ns, err := c2.CurrentNamespace("c1", "us-central1", "proj")
	if err != nil || ns != "custom-ns" || !called {
		t.Fatalf("CurrentNamespace with custom ContextResolver = (%q, %v, called=%v), want (custom-ns, nil, true)", ns, err, called)
	}
}

func seedContextCaches(c *Client) {
	c.KubeContext = "ctx-a"
	c.Addons = AddonPlan{Resolved: true, JobSetEnabled: true}
	c.Inventory = &Inventory{LabelScheme: SchemeTPUSlice}
	c.inspectedPVCs = map[string]PVCInspectResult{"default/pvc": {VolumeName: "pv-1"}}
	c.nfsAuthChecked = true
	c.tpuSliceAPIChecked, c.tpuSliceAPIPresent, c.tpuSliceAPIContext = true, true, "ctx-a"
	c.probedContext = "ctx-a"
	c.DynClient = &k8stest.StubDynClient{ID: "managed"}
	c.dynClientManaged = true
	c.dynClientContext = "ctx-a"
}

func assertNonProbeCachesCleared(t *testing.T, c *Client) {
	t.Helper()
	if c.Addons.Resolved || c.Inventory != nil {
		t.Errorf("SetContext did not clear context caches: addons=%+v inv=%v", c.Addons, c.Inventory)
	}
	if len(c.inspectedPVCs) != 0 || c.nfsAuthChecked {
		t.Errorf("SetContext did not clear storage caches: pvcs=%v nfs=%v", c.inspectedPVCs, c.nfsAuthChecked)
	}
	if c.tpuSliceAPIChecked || c.tpuSliceAPIPresent || c.tpuSliceAPIContext != "" {
		t.Error("SetContext did not clear TPU Slice API cache")
	}
	if c.DynClient != nil || c.dynClientManaged || c.dynClientContext != "" {
		t.Errorf("SetContext did not clear managed dynamic client: dyn=%v managed=%v ctx=%q", c.DynClient, c.dynClientManaged, c.dynClientContext)
	}
}

func TestClient_SetContext(t *testing.T) {
	t.Parallel()
	c := newTestClient(seedContextCaches)
	c.SetContext("ctx-b")
	if c.KubeContext != "ctx-b" || c.probedContext != "" {
		t.Errorf("SetContext(ctx-b) = (ctx=%q, probed=%q), want (ctx-b, \"\")", c.KubeContext, c.probedContext)
	}
	assertNonProbeCachesCleared(t, c)
}

func TestClient_SetContext_ProbedClientPreservation(t *testing.T) {
	t.Parallel()
	c := newTestClient(seedContextCaches)
	c.SetContext("ctx-a")
	if c.KubeContext != "ctx-a" || c.probedContext != "ctx-a" {
		t.Errorf("SetContext(ctx-a) = (ctx=%q, probed=%q), want both ctx-a", c.KubeContext, c.probedContext)
	}
	assertNonProbeCachesCleared(t, c)

	c.SetContext("")
	if c.KubeContext != "" || c.probedContext != "" {
		t.Errorf("SetContext(\"\") = (ctx=%q, probed=%q), want both empty", c.KubeContext, c.probedContext)
	}
}

func TestClient_ResetSubmissionState(t *testing.T) {
	t.Parallel()
	c := newTestClient(func(c *Client) {
		c.Addons = AddonPlan{Resolved: true, JobSetEnabled: true, KueueEnabled: true}
		c.Inventory = &Inventory{LabelScheme: SchemeTPUSlice}
		c.tpuSliceAPIChecked, c.tpuSliceAPIPresent, c.tpuSliceAPIContext = true, true, "ctx-1"
		c.inspectedPVCs = map[string]PVCInspectResult{"default/pvc": {VolumeName: "pv-1"}}
		c.nfsAuthChecked = true
	})
	c.ResetSubmissionState()
	if c.Addons != (AddonPlan{}) || c.Inventory != nil {
		t.Errorf("after ResetSubmissionState Addons = %+v, Inventory = %v, want both cleared", c.Addons, c.Inventory)
	}
	if len(c.inspectedPVCs) != 0 || c.nfsAuthChecked {
		t.Errorf("after ResetSubmissionState inspectedPVCs = %v, nfsAuthChecked = %v, want both cleared", c.inspectedPVCs, c.nfsAuthChecked)
	}
	if c.tpuSliceAPIChecked || c.tpuSliceAPIPresent || c.tpuSliceAPIContext != "" {
		t.Error("ResetSubmissionState kept the TPU Slice API probe result")
	}
}

func TestClient_ResetAPICaches(t *testing.T) {
	t.Parallel()
	c := newTestClient(func(c *Client) {
		c.gvrCache = newGVRDiscoveryCache()
		c.tpuSliceAPIChecked, c.tpuSliceAPIPresent, c.tpuSliceAPIContext = true, true, "ctx-1"
		c.Inventory = &Inventory{LabelScheme: SchemeTPUSlice}
		c.Addons = AddonPlan{Resolved: true, JobSetEnabled: true}
	})
	c.resetAPICaches()
	if c.Inventory != nil {
		t.Error("resetAPICaches kept the cached inventory")
	}
	if c.tpuSliceAPIChecked || c.tpuSliceAPIPresent || c.tpuSliceAPIContext != "" {
		t.Error("resetAPICaches kept the TPU Slice API probe result")
	}
	if !c.Addons.Resolved {
		t.Error("resetAPICaches disturbed submission-wide add-on plan")
	}
}

func TestClient_LabelSchemeAndAddonFlags(t *testing.T) {
	t.Parallel()
	c := newTestClient(func(c *Client) {
		c.Connectivity = &ConnectivityChecker{
			Getenv: func(k string) string {
				if k == DisableKueueEnvVar {
					return "true"
				}
				return ""
			},
		}
	})
	if got := c.labelScheme(); got != SchemeAuto {
		t.Errorf("LabelScheme() without inventory = %v, want %v", got, SchemeAuto)
	}
	c.Inventory = &Inventory{LabelScheme: SchemeTPUSlice}
	if got := c.labelScheme(); got != SchemeTPUSlice {
		t.Errorf("LabelScheme() = %v, want %v", got, SchemeTPUSlice)
	}
	if c.KueueEnabled() || !c.JobSetEnabled() {
		t.Errorf("unresolved env check: KueueEnabled=%v JobSetEnabled=%v, want (false, true)", c.KueueEnabled(), c.JobSetEnabled())
	}
	c.Addons = AddonPlan{Resolved: true, KueueEnabled: true, JobSetEnabled: false}
	if !c.KueueEnabled() || c.JobSetEnabled() {
		t.Errorf("resolved plan check: KueueEnabled=%v JobSetEnabled=%v, want (true, false)", c.KueueEnabled(), c.JobSetEnabled())
	}
}

func TestConfigureK8sContext(t *testing.T) {
	t.Run("resolves current-context when cluster name is empty", func(t *testing.T) {
		c := newMockedTestClient(k8stest.NewMockExecutor(nil))
		c.KubeconfigLoader = func() (*clientcmdapi.Config, error) {
			return &clientcmdapi.Config{
				CurrentContext: "cur-ctx",
				Contexts:       map[string]*clientcmdapi.Context{"cur-ctx": {Cluster: "c1"}},
			}, nil
		}
		if err := c.configureK8sContext(""); err != nil || c.KubeContext != "cur-ctx" || c.KubeCluster != "c1" {
			t.Fatalf("configureK8sContext(\"\") = (ctx=%q, cluster=%q, err=%v), want (cur-ctx, c1, nil)", c.KubeContext, c.KubeCluster, err)
		}
	})

	t.Run("rejects missing cluster and clears stale kubeContext while allowing matching pinned context", func(t *testing.T) {
		c := newMockedTestClient(k8stest.NewMockExecutor(nil))
		c.KubeconfigLoader = func() (*clientcmdapi.Config, error) { return &clientcmdapi.Config{}, nil }
		c.KubeContext = "pinned-ctx"
		if err := c.configureK8sContext("missing"); err == nil || !strings.Contains(err.Error(), "missing") || c.KubeContext != "" {
			t.Fatalf("expected missing-cluster error and cleared kubeContext, got (%q, %v)", c.KubeContext, err)
		}

		c.KubeContext = "pinned-ctx"
		if err := c.configureK8sContext("pinned-ctx"); err != nil || c.KubeContext != "pinned-ctx" {
			t.Fatalf("expected matching pinned context reuse, got (%q, %v)", c.KubeContext, err)
		}
		if err := c.configureK8sContext(""); err != nil || c.KubeContext != "pinned-ctx" {
			t.Fatalf("expected empty cluster to reuse pinned context, got (%q, %v)", c.KubeContext, err)
		}
	})
}

func TestConfigureK8sContext_ErrorCases(t *testing.T) {
	t.Run("reports dangling current-context and missing current-context", func(t *testing.T) {
		c := newMockedTestClient(k8stest.NewMockExecutor(nil))
		c.KubeconfigLoader = func() (*clientcmdapi.Config, error) {
			return &clientcmdapi.Config{CurrentContext: "ghost-ctx"}, nil
		}
		if err := c.configureK8sContext(""); err == nil || !strings.Contains(err.Error(), "ghost-ctx") {
			t.Fatalf("expected dangling current-context error, got %v", err)
		}

		c.KubeconfigLoader = func() (*clientcmdapi.Config, error) { return &clientcmdapi.Config{}, nil }
		if err := c.configureK8sContext(""); err == nil || !strings.Contains(err.Error(), "no current-context") {
			t.Fatalf("expected missing current-context error, got %v", err)
		}
	})

	t.Run("propagates kubeconfig load errors", func(t *testing.T) {
		c := newMockedTestClient(k8stest.NewMockExecutor(nil))
		c.KubeconfigLoader = func() (*clientcmdapi.Config, error) { return nil, os.ErrPermission }
		if err := c.configureK8sContext("k8s-c"); err == nil || !strings.Contains(err.Error(), "failed to load kubeconfig") {
			t.Fatalf("expected kubeconfig load error to propagate, got %v", err)
		}
	})
}

func TestConfigureK8sContext_InventoryAndDynClientLifecycle(t *testing.T) {
	t.Parallel()
	for _, managed := range []bool{true, false} {
		c := newTestClient(func(c *Client) {
			c.KubeContext = "ctx-a"
			c.KubeCluster = "cluster-a"
			c.KubeconfigLoader = k8stest.StaticLoader(&clientcmdapi.Config{
				CurrentContext: "ctx-a",
				Clusters: map[string]*clientcmdapi.Cluster{
					"cluster-a": {Server: "https://10.0.0.1:6443"},
					"cluster-b": {Server: "https://10.0.0.2:6443"},
				},
				Contexts: map[string]*clientcmdapi.Context{
					"ctx-a": {Cluster: "cluster-a"},
					"ctx-b": {Cluster: "cluster-b"},
				},
			})
		})
		dyn := primeInventoryAndDynClient(t, c, "k8s", managed)
		if err := c.configureK8sContext("cluster-b"); err != nil {
			t.Fatalf("configureK8sContext(switch ctx-a->ctx-b, managed=%v) error = %v", managed, err)
		}
		if c.KubeContext != "ctx-b" || c.KubeCluster != "cluster-b" {
			t.Errorf("configureK8sContext(switch) = (ctx=%q, cluster=%q), want (ctx-b, cluster-b)", c.KubeContext, c.KubeCluster)
		}
		label := fmt.Sprintf("configureK8sContext(managed=%v)", managed)
		if c.Inventory != nil {
			t.Errorf("%s: must clear cached inventory", label)
		}
		if !managed && c.DynClient != dyn {
			t.Errorf("%s: must preserve externally injected dynClient", label)
		}
		if managed && (c.DynClient != nil || c.dynClientManaged || c.dynClientContext != "") {
			t.Errorf("%s: must invalidate managed dynClient (client=%v managed=%v ctx=%q)", label, c.DynClient, c.dynClientManaged, c.dynClientContext)
		}
	}
}

func primeInventoryAndDynClient(t *testing.T, c *Client, id string, managed bool) dynamic.Interface {
	t.Helper()
	var dyn dynamic.Interface = &k8stest.StubDynClient{ID: id}
	if managed {
		if _, err := c.RequireKubeClient(); err != nil {
			t.Fatalf("RequireKubeClient() error = %v", err)
		}
		dyn = c.DynClient
	} else {
		c.SetDynamicClient(dyn)
	}
	c.Inventory = &Inventory{LabelScheme: SchemeTPUSlice}
	return dyn
}

func assertStorageCachesReset(t *testing.T, c *Client, step string) {
	t.Helper()
	if len(c.inspectedPVCs) != 0 || c.nfsAuthChecked {
		t.Fatalf("after %s: inspectedPVCs=%v nfsAuthChecked=%v, want empty and false", step, c.inspectedPVCs, c.nfsAuthChecked)
	}
}

func TestConfigureK8sContext_ResetsStorageAndAddonCaches(t *testing.T) {
	cfg := clientcmdapi.NewConfig()
	cfg.Clusters["cluster-a"] = &clientcmdapi.Cluster{Server: "https://10.0.0.1:6443"}
	cfg.Clusters["cluster-b"] = &clientcmdapi.Cluster{Server: "https://10.0.0.2:6443"}
	cfg.Contexts["ctx-a"] = &clientcmdapi.Context{Cluster: "cluster-a", Namespace: "ns-a"}
	cfg.Contexts["ctx-b"] = &clientcmdapi.Context{Cluster: "cluster-b", Namespace: "ns-b"}

	c := newMockedTestClient(k8stest.NewMockExecutor(nil))
	c.KubeconfigLoader = k8stest.StaticLoader(cfg)
	c.KubeContext = "ctx-a"
	c.KubeCluster = "cluster-a"

	seedCaches := func() {
		c.inspectedPVCs = map[string]PVCInspectResult{"ns-a/stale": {VolumeName: "pv-old"}}
		c.nfsAuthChecked = true
		c.Addons = AddonPlan{Resolved: true, JobSetEnabled: false}
	}

	seedCaches()
	if err := c.configureK8sContext("cluster-b"); err != nil || c.KubeContext != "ctx-b" {
		t.Fatalf("configureK8sContext(cluster-b) = (%v, %q), want (nil, ctx-b)", err, c.KubeContext)
	}
	assertStorageCachesReset(t, c, "context switch")
	if c.Addons.Resolved {
		t.Fatal("configureK8sContext(context switch) did not reset Addons")
	}

	seedCaches()
	if err := c.configureK8sContext("cluster-b"); err != nil || c.KubeContext != "ctx-b" {
		t.Fatalf("configureK8sContext(same cluster-b) = (%v, %q), want (nil, ctx-b)", err, c.KubeContext)
	}
	assertStorageCachesReset(t, c, "same-context reuse")
	if c.Addons.Resolved {
		t.Fatal("configureK8sContext(same-context reuse) did not reset Addons")
	}

	seedCaches()
	if err := c.configureK8sContext("unknown-cluster"); err == nil || !strings.Contains(err.Error(), "was not found") {
		t.Fatalf("configureK8sContext(unknown-cluster) = %v, want error containing \"was not found\"", err)
	}
	assertStorageCachesReset(t, c, "failed lookup")

	c.KubeconfigLoader = func() (*clientcmdapi.Config, error) { return nil, errors.New("load fault") }
	seedCaches()
	if err := c.configureK8sContext("cluster-a"); err == nil || !strings.Contains(err.Error(), "load fault") {
		t.Fatalf("configureK8sContext(load fault) = %v, want load fault error", err)
	}
	assertStorageCachesReset(t, c, "kubeconfig load fault")
}

func TestClientGuidance_Defaults(t *testing.T) {
	t.Parallel()
	c := newTestClient(func(o *Client) { o.KubeContext = "dev-ctx" })
	opts := orchestrator.LogsOptions{ClusterName: "c1", GKENamespace: "ml"}
	if got := c.clusterKind(); got != "Kubernetes cluster" {
		t.Errorf("default ClusterKind() = %q, want Kubernetes cluster", got)
	}
	if got := c.FormatCancelCommand("j1", "", "ignored", "ignored", "ml"); got != "gcluster job cancel j1 --cluster dev-ctx --gke-namespace ml" {
		t.Errorf("default FormatCancelCommand() = %q", got)
	}
	if got := c.workloadConsoleURL("c1", "us-central1", "p1", "ml", "j1"); got != "" {
		t.Errorf("default WorkloadConsoleURL() = %q, want empty", got)
	}
	if got := c.mainOnlyLogsNotice("j1", "ml", opts, 6, 12, false); !strings.Contains(got, "6 pods") || !strings.Contains(got, "kubectl --context dev-ctx logs") {
		t.Errorf("default MainOnlyLogsNotice() = %q", got)
	}
	if err := c.tooManyLogStreamsError("j1", "ml", opts, 6, 20, false); err == nil || !strings.Contains(err.Error(), "exceeds the max fetch limit") {
		t.Errorf("default TooManyLogStreamsError() = %v", err)
	}
}

func TestClientGuidance_Overrides(t *testing.T) {
	t.Parallel()
	opts := orchestrator.LogsOptions{ClusterName: "c1", GKENamespace: "ml"}
	c := newTestClient(func(o *Client) {
		o.Guidance = Guidance{
			ClusterKind: "GKE",
			CancelCommand: func(name, cluster, loc, proj, ns string) string {
				return "custom cancel " + name + " " + cluster + " " + loc + " " + proj + " " + ns
			},
			WorkloadConsoleURL: func(cluster, loc, proj, ns, name string) string {
				return "https://console.test/" + proj + "/" + loc + "/" + cluster + "/" + ns + "/" + name
			},
			MainOnlyLogsNotice: func(name, ns string, _ orchestrator.LogsOptions, _, _ int, _ bool) string {
				return "custom main-only " + name + " " + ns
			},
			TooManyLogStreamsError: func(name, ns string, _ orchestrator.LogsOptions, _, _ int, _ bool) error {
				return errors.New("custom too many " + name + " " + ns)
			},
		}
	})
	if got := c.clusterKind(); got != "GKE" {
		t.Errorf("override ClusterKind() = %q, want GKE", got)
	}
	if got := c.FormatCancelCommand("j1", "c1", "us-central1", "p1", "ml"); got != "custom cancel j1 c1 us-central1 p1 ml" {
		t.Errorf("override FormatCancelCommand() = %q", got)
	}
	if got := c.workloadConsoleURL("c1", "us-central1", "p1", "ml", "j1"); got != "https://console.test/p1/us-central1/c1/ml/j1" {
		t.Errorf("override WorkloadConsoleURL() = %q", got)
	}
	if got := c.mainOnlyLogsNotice("j1", "ml", opts, 6, 12, false); got != "custom main-only j1 ml" {
		t.Errorf("override MainOnlyLogsNotice() = %q", got)
	}
	if err := c.tooManyLogStreamsError("j1", "ml", opts, 6, 20, false); err == nil || err.Error() != "custom too many j1 ml" {
		t.Errorf("override TooManyLogStreamsError() = %v", err)
	}
}

func TestConfigureK8sContextClearsProbedClientAndResetSubmissionClearsGVRCache(t *testing.T) {
	c := newMockedTestClient(k8stest.NewMockExecutor(nil))
	c.KubeContext = "ctx-a"
	c.KubeCluster = "clus-a"
	c.probedContext = "ctx-a"
	c.probedRestCfg = &rest.Config{Host: "https://stale.example"}
	c.probedHTTPClient = &http.Client{}
	if err := c.configureK8sContext("clus-a"); err != nil {
		t.Fatalf("configureK8sContext() err = %v", err)
	}
	if c.probedContext != "" || c.probedRestCfg != nil || c.probedHTTPClient != nil {
		t.Errorf("configureK8sContext left stale probed client: ctx=%q cfg=%v http=%v", c.probedContext, c.probedRestCfg, c.probedHTTPClient)
	}

	c.gvrCache = &gvrDiscoveryCache{}
	gv := schema.GroupVersion{Group: "jobset.x-k8s.io", Version: "v1alpha2"}
	gvk := gv.WithKind("JobSet")
	c.gvrCache.storeGV(gv, nil)
	if _, _, gvFetched := c.gvrCache.lookup(gvk); !gvFetched {
		t.Fatalf("expected cached negative GV lookup before reset")
	}
	c.ResetSubmissionState()
	if _, _, gvFetched := c.gvrCache.lookup(gvk); gvFetched {
		t.Errorf("ResetSubmissionState did not clear gvrCache")
	}
}

func TestClient_IsEnvTruthyWarnsOnInvalidValue(t *testing.T) {
	env := map[string]string{
		"VALID_TRUE":  "true",
		"VALID_FALSE": "0",
		"EMPTY":       "",
		"TYPO":        "tru",
	}
	c := newMockedTestClient(k8stest.NewMockExecutor(nil))
	c.Connectivity = &ConnectivityChecker{Getenv: func(k string) string { return env[k] }}

	snap, restore := logging.CaptureForTesting(t)
	defer restore()

	if !c.IsEnvTruthy("VALID_TRUE") {
		t.Errorf("IsEnvTruthy(VALID_TRUE) = false, want true")
	}
	if c.IsEnvTruthy("VALID_FALSE") || c.IsEnvTruthy("EMPTY") {
		t.Errorf("IsEnvTruthy(VALID_FALSE/EMPTY) = true, want false")
	}
	_, warnOut := snap()
	if warnOut != "" {
		t.Errorf("unexpected warning on valid/empty values: %q", warnOut)
	}

	if c.IsEnvTruthy("TYPO") {
		t.Errorf("IsEnvTruthy(TYPO) = true, want false")
	}
	if c.IsEnvTruthy("TYPO") {
		t.Errorf("second IsEnvTruthy(TYPO) = true, want false")
	}
	restore()
	_, warnOut = snap()
	const wantWarn = `unrecognized boolean value "tru" for TYPO`
	if got := strings.Count(warnOut, wantWarn); got != 1 {
		t.Errorf("expected %q to be logged once, got %d times in:\n%s", wantWarn, got, warnOut)
	}
}
