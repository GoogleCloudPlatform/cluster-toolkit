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
	"errors"
	"fmt"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator/internal/k8stest"
	"hpc-toolkit/pkg/shell"
	"os"
	"path/filepath"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

func TestGetCurrentNamespace(t *testing.T) {
	tests := []struct {
		name          string
		cached        string
		kubeClient    *k8stest.CountingKubeClient
		want          string
		wantErr       bool
		wantKubeCalls int
		wantCached    string
	}{
		{
			name:          "cached namespace (from --gke-namespace) short-circuits kubeconfig lookup",
			cached:        "explicit-ns",
			kubeClient:    &k8stest.CountingKubeClient{MockKubeClient: k8stest.MockKubeClient{Namespace: "kube-ns"}},
			want:          "explicit-ns",
			wantKubeCalls: 0,
			wantCached:    "explicit-ns",
		},
		{
			name:          "falls back to kubeconfig namespace and caches it",
			kubeClient:    &k8stest.CountingKubeClient{MockKubeClient: k8stest.MockKubeClient{Namespace: "current-ns"}},
			want:          "current-ns",
			wantKubeCalls: 1,
			wantCached:    "current-ns",
		},
		{
			name:          "kubeconfig lookup failure is propagated and not cached",
			kubeClient:    &k8stest.CountingKubeClient{MockKubeClient: k8stest.MockKubeClient{Err: fmt.Errorf("kubeclient error")}},
			wantErr:       true,
			wantKubeCalls: 1,
			wantCached:    "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := newTestClient(func(o *Client) {
				o.KubeClient = tt.kubeClient
				o.Namespace = tt.cached
			})
			got, err := g.CurrentNamespace("cluster", "us-central1", "project")
			if (err != nil) != tt.wantErr {
				t.Fatalf("getCurrentNamespace() error = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("getCurrentNamespace() = %q, want %q", got, tt.want)
			}
			if tt.kubeClient.Calls != tt.wantKubeCalls {
				t.Errorf("GetCurrentNamespace calls = %d, want %d", tt.kubeClient.Calls, tt.wantKubeCalls)
			}
			if g.Namespace != tt.wantCached {
				t.Errorf("cached g.namespace = %q, want %q", g.Namespace, tt.wantCached)
			}

			// A second call must be served from cache without another lookup.
			if !tt.wantErr {
				if _, err := g.CurrentNamespace("cluster", "us-central1", "project"); err != nil {
					t.Fatalf("second getCurrentNamespace() error = %v", err)
				}
				if tt.kubeClient.Calls != tt.wantKubeCalls {
					t.Errorf("second call triggered kubeconfig lookup: calls = %d, want %d", tt.kubeClient.Calls, tt.wantKubeCalls)
				}
			}
		})
	}
}

func TestValidateNamespaceExists(t *testing.T) {
	tests := []struct {
		name          string
		namespace     string
		kubeClient    KubeClient
		wantErr       bool
		wantErrSubstr string
	}{
		{
			name:          "kubeconfig namespace lookup failure is propagated",
			namespace:     "",
			kubeClient:    &k8stest.MockKubeClient{Err: fmt.Errorf("failed to initialize Kubernetes client")},
			wantErr:       true,
			wantErrSubstr: "failed to initialize Kubernetes client",
		},
		{
			name:      "namespace exists",
			namespace: "exists",
			kubeClient: &k8stest.MockKubeClient{
				Namespace: "exists",
				Objects:   map[string][]unstructured.Unstructured{"namespaces": {k8stest.NamespaceObject("exists")}},
			},
			wantErr: false,
		},
		{
			name:      "explicit --gke-namespace override wins over kubeconfig namespace",
			namespace: "custom-job-ns",
			kubeClient: &k8stest.MockKubeClient{
				Namespace: "default-kube-ns",
				GetFunc: func(_ schema.GroupVersionResource, _, name string) (*unstructured.Unstructured, error) {
					if name != "custom-job-ns" {
						return nil, fmt.Errorf("expected Get for custom-job-ns, got %s", name)
					}
					obj := k8stest.NamespaceObject(name)
					return &obj, nil
				},
			},
			wantErr: false,
		},
		{
			name:      "falls back to kubeconfig namespace when --gke-namespace unset",
			namespace: "",
			kubeClient: &k8stest.MockKubeClient{
				Namespace: "kube-ctx-ns",
				GetFunc: func(_ schema.GroupVersionResource, _, name string) (*unstructured.Unstructured, error) {
					if name != "kube-ctx-ns" {
						return nil, fmt.Errorf("expected Get for kube-ctx-ns, got %s", name)
					}
					obj := k8stest.NamespaceObject(name)
					return &obj, nil
				},
			},
			wantErr: false,
		},
		{
			name:          "namespace does not exist",
			namespace:     "nonexistent",
			kubeClient:    &k8stest.MockKubeClient{Namespace: "nonexistent"},
			wantErr:       true,
			wantErrSubstr: `target namespace "nonexistent" does not exist on Kubernetes cluster "test-cluster"`,
		},
		{
			name:          "empty namespace",
			namespace:     "",
			kubeClient:    &k8stest.MockKubeClient{ExplicitEmpty: true},
			wantErr:       true,
			wantErrSubstr: `target namespace cannot be empty for Kubernetes cluster "test-cluster". Please pass --gke-namespace, or set a default namespace in your kubeconfig context`,
		},
		{
			name:      "403 forbidden (RBAC restricted user proceeds with warning)",
			namespace: "restricted-ns",
			kubeClient: &k8stest.MockKubeClient{
				Namespace: "restricted-ns",
				GetErr:    apierrors.NewForbidden(NamespaceGVR.GroupResource(), "restricted-ns", fmt.Errorf("user cannot get resource")),
			},
			wantErr: false,
		},
		{
			name:      "403 forbidden string error (RBAC restricted user proceeds with warning)",
			namespace: "restricted-string-ns",
			kubeClient: &k8stest.MockKubeClient{
				Namespace: "restricted-string-ns",
				GetErr:    fmt.Errorf("Error from server (Forbidden): namespaces %q is forbidden", "restricted-string-ns"),
			},
			wantErr: false,
		},
		{
			name:      "other API error is wrapped",
			namespace: "some-ns",
			kubeClient: &k8stest.MockKubeClient{
				Namespace: "some-ns",
				GetErr:    fmt.Errorf("connection refused"),
			},
			wantErr:       true,
			wantErrSubstr: `failed to verify existence of namespace "some-ns" on cluster "test-cluster": connection refused`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Mirrors SubmitJob, which seeds c.Namespace from job.GKENamespace.
			orch := newTestClient(func(o *Client) {
				o.KubeClient = tt.kubeClient
				o.Namespace = tt.namespace
			})

			err := orch.ValidateTargetNamespaceExists("test-cluster", "us-central1-a", "test-project")

			if tt.wantErr {
				if err == nil {
					t.Errorf("expected an error, but got nil")
				} else if !strings.Contains(err.Error(), tt.wantErrSubstr) {
					t.Errorf("expected error to contain %q, but got: %v", tt.wantErrSubstr, err)
				}
			} else if err != nil {
				t.Errorf("expected no error, but got: %v", err)
			}
		})
	}

	t.Run("validateTargetNamespaceExists pins --context in remediation hint", func(t *testing.T) {
		orch := newTestClient(func(o *Client) {
			o.Namespace = "missing-ns"
			o.KubeContext = "gke_proj_us-central1_clus"
			o.KubeClient = &k8stest.MockKubeClient{
				GetFunc: func(gvr schema.GroupVersionResource, _, name string) (*unstructured.Unstructured, error) {
					return nil, apierrors.NewNotFound(gvr.GroupResource(), name)
				},
			}
		})
		err := orch.ValidateTargetNamespaceExists("clus", "us-central1", "proj")
		if err == nil || !strings.Contains(err.Error(), "kubectl --context gke_proj_us-central1_clus create namespace missing-ns") {
			t.Fatalf("ValidateTargetNamespaceExists() err = %v, want pinned kubectl create namespace hint", err)
		}
	})
}

// With a pinned context the namespace comes from that context, not from a cluster-name lookup.
func TestGetCurrentNamespace_PrefersPinnedContext(t *testing.T) {
	cfg := k8stest.KubeconfigWith("https://127.0.0.1:6443", nil, nil, "other") // TestContext has namespace team-ns
	orc := newMockedTestClient(k8stest.NewExactExecutor(nil))
	orc.KubeClient = &k8stest.MockKubeClient{Namespace: "from-kube-client"}
	orc.KubeconfigLoader = k8stest.StaticLoader(cfg)

	orc.KubeContext = k8stest.TestContext
	if ns, err := orc.CurrentNamespace("", "", ""); err != nil || ns != "team-ns" {
		t.Errorf("getCurrentNamespace() = %q, %v; want team-ns from pinned context", ns, err)
	}

	orc.Namespace, orc.KubeContext = "", "missing-context"
	if ns, err := orc.CurrentNamespace("my-cluster", "us-central1", "my-project"); err != nil || ns != "from-kube-client" {
		t.Errorf("getCurrentNamespace() = %q, %v; want fallback to kube client when the pinned context is absent", ns, err)
	}
}

func assertClientNamespaceLoaderPropagation(t *testing.T) {
	t.Helper()
	const ctxKey = "my-clus"
	orcCfg := clientcmdapi.NewConfig()
	orcCfg.Contexts[ctxKey] = &clientcmdapi.Context{
		Cluster:   ctxKey,
		Namespace: " loader-ns ",
	}
	pinnedOnlyCfg := clientcmdapi.NewConfig()
	pinnedOnlyCfg.Contexts["pinned-only-ctx"] = &clientcmdapi.Context{
		Cluster:   "unrelated-cluster",
		Namespace: " loader-ns ",
	}

	for _, tc := range []struct {
		name string
		orc  *Client
	}{
		{name: "pre-seeded DefaultKubeClient", orc: newTestClient(func(o *Client) {
			o.KubeClient = &DefaultKubeClient{}
			o.KubeconfigLoader = k8stest.StaticLoader(orcCfg)
		})},
		{name: "nil kubeClient", orc: newTestClient(func(o *Client) {
			o.KubeconfigLoader = k8stest.StaticLoader(orcCfg)
		})},
		{name: "pre-injected DefaultKubeClient loader preserved", orc: newTestClient(func(o *Client) {
			o.KubeClient = &DefaultKubeClient{KubeconfigLoader: k8stest.StaticLoader(orcCfg)}
		})},
		{name: "pinned context trims namespace", orc: newTestClient(func(o *Client) {
			o.KubeContext = "pinned-only-ctx"
			o.KubeClient = &k8stest.MockKubeClient{Namespace: "wrong-fallback"}
			o.KubeconfigLoader = k8stest.StaticLoader(pinnedOnlyCfg)
		})},
	} {
		if ns, err := tc.orc.CurrentNamespace("my-clus", "us-central1", "my-proj"); err != nil || ns != "loader-ns" {
			t.Fatalf("%s: getCurrentNamespace = (%q, %v), want (loader-ns, nil)", tc.name, ns, err)
		}
	}

	// pinnedContextNamespace returns ("", false) on nil config or loader error.
	if ns, ok := (newTestClient(func(o *Client) {
		o.KubeContext = "pinned"
		o.KubeconfigLoader = k8stest.StaticLoader(nil)
	})).pinnedContextNamespace(); ok || ns != "" {
		t.Fatalf("pinnedContextNamespace(nil cfg) = (%q, %v), want (\"\", false)", ns, ok)
	}
	if ns, ok := (newTestClient(func(o *Client) {
		o.KubeContext = "pinned"
		o.KubeconfigLoader = func() (*clientcmdapi.Config, error) { return nil, k8stest.ErrLoadKubeconfig }
	})).pinnedContextNamespace(); ok || ns != "" {
		t.Fatalf("pinnedContextNamespace(load err) = (%q, %v), want (\"\", false)", ns, ok)
	}
}

const burstableJobSetManifest = `apiVersion: jobset.x-io/v1alpha2
kind: JobSet
metadata:
  name: policy-test
spec:
  replicatedJobs:
  - name: pathways-head
    replicas: 1
    template:
      spec:
        template:
          spec:
            containers:
            - name: pathways-rm
              image: img:v1
              resources:
                requests:
                  cpu: "2"
                  memory: 8Gi
            - name: pathways-proxy
              image: img:v1
              resources:
                requests:
                  cpu: "8"
                  memory: 32Gi
`

const boundedJobSetManifest = `apiVersion: jobset.x-io/v1alpha2
kind: JobSet
metadata:
  name: bounded-test
spec:
  replicatedJobs:
  - name: main-job
    replicas: 1
    template:
      spec:
        template:
          spec:
            containers:
            - name: workload-container
              image: img:v1
              resources:
                requests:
                  cpu: "4"
                  memory: 16Gi
                limits:
                  cpu: "4"
                  memory: 16Gi
`

const partialLimitsJobSetManifest = `apiVersion: jobset.x-io/v1alpha2
kind: JobSet
metadata:
  name: partial-test
spec:
  replicatedJobs:
  - name: main-job
    replicas: 1
    template:
      spec:
        template:
          spec:
            containers:
            - name: workload-container
              image: img:v1
              resources:
                requests:
                  cpu: "4"
                  memory: 16Gi
                limits:
                  cpu: "4"
`

const initContainerUnboundedManifest = `apiVersion: jobset.x-io/v1alpha2
kind: JobSet
metadata:
  name: init-test
spec:
  replicatedJobs:
  - name: main-job
    replicas: 1
    template:
      spec:
        template:
          spec:
            initContainers:
            - name: native-sidecar
              image: img:v1
              resources:
                requests:
                  cpu: "1"
                  memory: 4Gi
            containers:
            - name: workload-container
              image: img:v1
              resources:
                limits:
                  cpu: "4"
                  memory: 16Gi
`

const standaloneBurstableJobManifest = `apiVersion: batch/v1
kind: Job
metadata:
  name: standalone-cpu
spec:
  template:
    spec:
      restartPolicy: Never
      containers:
      - name: workload-container
        image: img:v1
        resources:
          requests:
            cpu: "4"
            memory: 16Gi
`

const limitsOnlyJobSetManifest = `apiVersion: jobset.x-io/v1alpha2
kind: JobSet
metadata:
  name: gpu-test
spec:
  replicatedJobs:
  - name: main-job
    replicas: 1
    template:
      spec:
        template:
          spec:
            containers:
            - name: workload-container
              image: img:v1
              resources:
                limits:
                  nvidia.com/gpu: "8"
`

const partialMemLimitJobSetManifest = `apiVersion: jobset.x-io/v1alpha2
kind: JobSet
metadata:
  name: partial-mem-test
spec:
  replicatedJobs:
  - name: main-job
    replicas: 1
    template:
      spec:
        template:
          spec:
            containers:
            - name: workload-container
              image: img:v1
              resources:
                requests:
                  memory: 16Gi
                limits:
                  memory: 16Gi
`

const cpuOnlyRequestJobSetManifest = `apiVersion: jobset.x-io/v1alpha2
kind: JobSet
metadata:
  name: cpu-only-req
spec:
  replicatedJobs:
  - name: main-job
    replicas: 1
    template:
      spec:
        template:
          spec:
            containers:
            - name: workload-container
              image: img:v1
              resources:
                requests:
                  cpu: "4"
`

const fullNodeCPUJobSetManifest = `apiVersion: jobset.x-io/v1alpha2
kind: JobSet
metadata:
  name: full-node-cpu
spec:
  replicatedJobs:
  - name: main-job
    replicas: 1
    template:
      spec:
        template:
          spec:
            containers:
            - name: workload-container
              image: img:v1
              resources:
                limits:
                  cpu: 62770m
`

const terminatingJobSetManifest = `apiVersion: jobset.x-io/v1alpha2
kind: JobSet
metadata:
  name: term-job
spec:
  replicatedJobs:
  - name: main-job
    replicas: 1
    template:
      spec:
        template:
          spec:
            activeDeadlineSeconds: 300
            containers:
            - name: workload-container
              image: img:v1
              resources:
                requests:
                  cpu: "4"
                  memory: 16Gi
`

const dupContainerNameJobSetManifest = `apiVersion: jobset.x-io/v1alpha2
kind: JobSet
metadata:
  name: dup-names
spec:
  replicatedJobs:
  - name: group-a
    replicas: 1
    template:
      spec:
        template:
          spec:
            containers:
            - name: workload-container
              image: img:v1
              resources:
                requests:
                  cpu: "2"
  - name: group-b
    replicas: 1
    template:
      spec:
        template:
          spec:
            containers:
            - name: workload-container
              image: img:v1
              resources:
                requests:
                  cpu: "2"
`

const priorityClassBurstableJobSetManifest = `apiVersion: jobset.x-io/v1alpha2
kind: JobSet
metadata:
  name: pc-job
spec:
  replicatedJobs:
  - name: main-job
    replicas: 1
    template:
      spec:
        template:
          spec:
            priorityClassName: high
            containers:
            - name: workload-container
              image: img:v1
              resources:
                requests:
                  cpu: "4"
                  memory: 16Gi
`

const mixedHeadAndBestEffortWorkerManifest = `apiVersion: jobset.x-io/v1alpha2
kind: JobSet
metadata:
  name: pw-promote
spec:
  replicatedJobs:
  - name: pathways-head
    replicas: 1
    template:
      spec:
        template:
          spec:
            containers:
            - name: pathways-proxy
              image: img:v1
              resources:
                requests:
                  cpu: "2"
                  memory: 8Gi
                limits:
                  memory: 16Gi
  - name: worker
    replicas: 1
    template:
      spec:
        template:
          spec:
            containers:
            - name: pathways-worker
              image: img:v1
`

func TestCheckNamespaceResourcePolicies(t *testing.T) {
	emptyList := shell.CommandResult{ExitCode: 0, Stdout: `{"items":[]}`}
	forbidden := func(kind string) shell.CommandResult {
		return shell.CommandResult{ExitCode: 1, Stderr: fmt.Sprintf("Error from server (Forbidden): %s is forbidden", kind)}
	}

	for _, tc := range []struct {
		name           string
		namespace      string
		manifest       string
		lrRes          shell.CommandResult
		rqRes          shell.CommandResult
		wantWarns      []string
		forbidLog      string
		checkCallCount bool
		wantCalls      int
	}{
		{
			name:           "empty policies pass cleanly with no logs",
			namespace:      "ml-ns",
			manifest:       burstableJobSetManifest,
			lrRes:          emptyList,
			rqRes:          emptyList,
			checkCallCount: true,
			wantCalls:      2,
		},
		{
			name:      "LimitRange default.memory below request warns clearly without hard-blocking",
			namespace: "ml-ns",
			manifest:  burstableJobSetManifest,
			lrRes:     shell.CommandResult{Stdout: `{"items":[{"metadata":{"name":"mem-lr"},"spec":{"limits":[{"type":"Container","default":{"memory":"16Gi"}}]}}]}`},
			rqRes:     emptyList,
			wantWarns: []string{`Container "pathways-proxy" requests memory 32Gi, which exceeds LimitRange "mem-lr" default memory limit (16Gi) in namespace "ml-ns"`},
		},
		{
			name:      "LimitRange default.cpu below container request warns clearly",
			namespace: "ml-ns",
			manifest:  burstableJobSetManifest,
			lrRes:     shell.CommandResult{Stdout: `{"items":[{"metadata":{"name":"cpu-lr"},"spec":{"limits":[{"type":"Container","default":{"cpu":"4"}}]}}]}`},
			rqRes:     emptyList,
			wantWarns: []string{`Container "pathways-proxy" requests cpu 8, which exceeds LimitRange "cpu-lr" default cpu limit (4) in namespace "ml-ns"`},
		},
		{
			name:      "LimitRange default equal to container request warns on burst capping",
			namespace: "ml-ns",
			manifest:  burstableJobSetManifest,
			lrRes:     shell.CommandResult{Stdout: `{"items":[{"metadata":{"name":"mem-lr"},"spec":{"limits":[{"type":"Container","default":{"memory":"32768Mi","cpu":"8000m"}}]}}]}`},
			rqRes:     emptyList,
			wantWarns: []string{
				`LimitRange "mem-lr" in namespace "ml-ns" sets default cpu limit 8; containers without explicit cpu limits (pathways-rm, pathways-proxy) will have bursting capped at 8`,
				`LimitRange "mem-lr" in namespace "ml-ns" sets default memory limit 32Gi; containers without explicit memory limits (pathways-rm, pathways-proxy) will have bursting capped at 32Gi`,
			},
		},
		{
			name:      "multiple Container LimitRange items use last-wins semantics per LimitRange",
			namespace: "ml-ns",
			manifest:  burstableJobSetManifest,
			lrRes:     shell.CommandResult{Stdout: `{"items":[{"metadata":{"name":"lr-merge"},"spec":{"limits":[{"type":"Pod","default":{"memory":"1Gi"}},{"type":"Container","default":{"memory":"16Gi"}},{"type":"Container","default":{"memory":"64Gi"}}]}}]}`},
			rqRes:     emptyList,
			wantWarns: []string{`LimitRange "lr-merge" in namespace "ml-ns" sets default memory limit 64Gi`},
		},
		{
			name:      "non-Container LimitRange type is ignored",
			namespace: "ml-ns",
			manifest:  burstableJobSetManifest,
			lrRes:     shell.CommandResult{Stdout: `{"items":[{"metadata":{"name":"pod-lr"},"spec":{"limits":[{"type":"Pod","default":{"memory":"16Gi"}}]}}]}`},
			rqRes:     emptyList,
			forbidLog: "LimitRange",
		},
		{
			name:      "partial limits skip satisfied limits.cpu quota cleanly without LimitRange",
			namespace: "ml-ns",
			manifest:  partialLimitsJobSetManifest,
			lrRes:     emptyList,
			rqRes:     shell.CommandResult{Stdout: `{"items":[{"metadata":{"name":"cpu-q"},"spec":{"hard":{"limits.cpu":"100"}}}]}`},
		},
		{
			name:      "partial limits skip satisfied limits.cpu and still warn on limits.memory",
			namespace: "ml-ns",
			manifest:  partialLimitsJobSetManifest,
			lrRes:     emptyList,
			rqRes:     shell.CommandResult{Stdout: `{"items":[{"metadata":{"name":"both-q"},"spec":{"hard":{"limits.cpu":"100","limits.memory":"500Gi"}}}]}`},
			wantWarns: []string{`ResourceQuota "both-q" in namespace "ml-ns" requires explicit limits.memory, but container(s) (workload-container) omit it`},
			forbidLog: "limits.cpu",
		},
		{
			name:      "partial limits ignore LimitRange default.cpu when limits.cpu is already set",
			namespace: "ml-ns",
			manifest:  partialLimitsJobSetManifest,
			lrRes:     shell.CommandResult{Stdout: `{"items":[{"metadata":{"name":"cpu-lr"},"spec":{"limits":[{"type":"Container","default":{"cpu":"2"}}]}}]}`},
			rqRes:     emptyList,
		},
		{
			name:      "partial memory limit still warns on missing limits.cpu",
			namespace: "ml-ns",
			manifest:  partialMemLimitJobSetManifest,
			lrRes:     emptyList,
			rqRes:     shell.CommandResult{Stdout: `{"items":[{"metadata":{"name":"cpu-q"},"spec":{"hard":{"limits.cpu":"100"}}}]}`},
			wantWarns: []string{`ResourceQuota "cpu-q" in namespace "ml-ns" requires explicit limits.cpu, but container(s) (workload-container) omit it`},
		},
		{
			name:      "CPU-only request warns under requests.memory ResourceQuota without defaultRequest",
			namespace: "ml-ns",
			manifest:  cpuOnlyRequestJobSetManifest,
			lrRes:     emptyList,
			rqRes:     shell.CommandResult{Stdout: `{"items":[{"metadata":{"name":"req-q"},"spec":{"hard":{"requests.memory":"500Gi"}}}]}`},
			wantWarns: []string{`ResourceQuota "req-q" in namespace "ml-ns" requires explicit requests.memory, but container(s) (workload-container) omit it`},
		},
		{
			name:      "CPU-only request passes legacy memory ResourceQuota when LimitRange sets defaultRequest.memory",
			namespace: "ml-ns",
			manifest:  cpuOnlyRequestJobSetManifest,
			lrRes:     shell.CommandResult{Stdout: `{"items":[{"metadata":{"name":"req-lr"},"spec":{"limits":[{"type":"Container","defaultRequest":{"memory":"4Gi"}}]}}]}`},
			rqRes:     shell.CommandResult{Stdout: `{"items":[{"metadata":{"name":"req-q"},"spec":{"hard":{"memory":"500Gi"}}}]}`},
		},
		{
			name:      "full-node CPU manifest with limits.cpu passes requests.cpu but warns on limits.memory quota",
			namespace: "ml-ns",
			manifest:  fullNodeCPUJobSetManifest,
			lrRes:     emptyList,
			rqRes:     shell.CommandResult{Stdout: `{"items":[{"metadata":{"name":"fn-q"},"spec":{"hard":{"requests.cpu":"100","limits.memory":"500Gi"}}}]}`},
			wantWarns: []string{`ResourceQuota "fn-q" in namespace "ml-ns" requires explicit limits.memory, but container(s) (workload-container) omit it`},
			forbidLog: "requests.cpu",
		},
		{
			name:      "initContainers omitting limits are inspected",
			namespace: "ml-ns",
			manifest:  initContainerUnboundedManifest,
			lrRes:     emptyList,
			rqRes:     shell.CommandResult{Stdout: `{"items":[{"metadata":{"name":"mem-q"},"spec":{"hard":{"limits.memory":"100Gi"}}}]}`},
			wantWarns: []string{`container(s) (native-sidecar) omit it`},
		},
		{
			name:      "standalone batch/v1 Job manifest is inspected",
			namespace: "ml-ns",
			manifest:  standaloneBurstableJobManifest,
			lrRes:     shell.CommandResult{Stdout: `{"items":[{"metadata":{"name":"mem-lr"},"spec":{"limits":[{"type":"Container","default":{"memory":"8Gi"}}]}}]}`},
			rqRes:     emptyList,
			wantWarns: []string{`Container "workload-container" requests memory 16Gi, which exceeds LimitRange "mem-lr" default memory limit (8Gi) in namespace "ml-ns"`},
		},
		{
			name:      "duplicate container names across replicatedJobs are deduplicated",
			namespace: "ml-ns",
			manifest:  dupContainerNameJobSetManifest,
			lrRes:     emptyList,
			rqRes:     shell.CommandResult{Stdout: `{"items":[{"metadata":{"name":"dup-q"},"spec":{"hard":{"limits.cpu":"100"}}}]}`},
			wantWarns: []string{`container(s) (workload-container) omit it`},
		},
		{
			name:      "cross-resource LimitRange default.cpu does not satisfy limits.memory ResourceQuota",
			namespace: "ml-ns",
			manifest:  burstableJobSetManifest,
			lrRes:     shell.CommandResult{Stdout: `{"items":[{"metadata":{"name":"cpu-lr"},"spec":{"limits":[{"type":"Container","default":{"cpu":"16"}}]}}]}`},
			rqRes:     shell.CommandResult{Stdout: `{"items":[{"metadata":{"name":"ns-quota"},"spec":{"hard":{"limits.memory":"500Gi"}}}]}`},
			wantWarns: []string{`ResourceQuota "ns-quota" in namespace "ml-ns" requires explicit limits.memory`},
		},
		{
			name:      "ResourceQuota limits.memory satisfied when LimitRange sets default.memory",
			namespace: "ml-ns",
			manifest:  burstableJobSetManifest,
			lrRes:     shell.CommandResult{Stdout: `{"items":[{"metadata":{"name":"mem-lr"},"spec":{"limits":[{"type":"Container","default":{"memory":"64Gi"}}]}}]}`},
			rqRes:     shell.CommandResult{Stdout: `{"items":[{"metadata":{"name":"ns-quota"},"spec":{"hard":{"limits.memory":"500Gi"}}}]}`},
			wantWarns: []string{`will have bursting capped at 64Gi`},
			forbidLog: "ResourceQuota",
		},
		{
			name:      "ignored scoped ResourceQuotas (Terminating, BestEffort, mixed, PriorityClass) followed by unscoped still warn",
			namespace: "ml-ns",
			manifest:  burstableJobSetManifest,
			lrRes:     emptyList,
			rqRes: shell.CommandResult{Stdout: `{"items":[
				{"metadata":{"name":"term-q"},"spec":{"scopes":["Terminating"],"hard":{"limits.memory":"100Gi"}}},
				{"metadata":{"name":"be-q"},"spec":{"scopes":["BestEffort"],"hard":{"limits.memory":"100Gi"}}},
				{"metadata":{"name":"mixed-q"},"spec":{"scopes":["NotBestEffort","Terminating"],"hard":{"limits.memory":"100Gi"}}},
				{"metadata":{"name":"pc-q"},"spec":{"scopeSelector":{"matchExpressions":[{"scopeName":"PriorityClass","operator":"In","values":["high"]}]},"hard":{"limits.cpu":"10"}}},
				{"metadata":{"name":"all-q"},"spec":{"scopeSelector":{"matchExpressions":[]},"hard":{"limits.memory":"500Gi"}}}
			]}`},
			wantWarns: []string{`ResourceQuota "all-q" in namespace "ml-ns" requires explicit limits.memory`},
			forbidLog: `"term-q"`,
		},
		{
			name:      "ResourceQuota scopeSelector with Exists NotBestEffort and NotTerminating warns",
			namespace: "ml-ns",
			manifest:  burstableJobSetManifest,
			lrRes:     emptyList,
			rqRes:     shell.CommandResult{Stdout: `{"items":[{"metadata":{"name":"sel-q"},"spec":{"scopeSelector":{"matchExpressions":[{"scopeName":"NotBestEffort","operator":"Exists"},{"scopeName":"NotTerminating","operator":"Exists"}]},"hard":{"limits.cpu":"100"}}}]}`},
			wantWarns: []string{`ResourceQuota "sel-q" in namespace "ml-ns" requires explicit limits.cpu`},
		},
		{
			name:      "pod with activeDeadlineSeconds skips NotTerminating quota and warns on Terminating quota",
			namespace: "ml-ns",
			manifest:  terminatingJobSetManifest,
			lrRes:     emptyList,
			rqRes: shell.CommandResult{Stdout: `{"items":[
				{"metadata":{"name":"not-term-q"},"spec":{"scopes":["NotTerminating"],"hard":{"limits.cpu":"100"}}},
				{"metadata":{"name":"term-q"},"spec":{"scopes":["Terminating"],"hard":{"limits.memory":"100Gi"}}}
			]}`},
			wantWarns: []string{`ResourceQuota "term-q" in namespace "ml-ns" requires explicit limits.memory`},
			forbidLog: "not-term-q",
		},
		{
			name:      "PriorityClass scopeSelector matches In and Exists and skips NotIn and DoesNotExist on matching pod",
			namespace: "ml-ns",
			manifest:  priorityClassBurstableJobSetManifest,
			lrRes:     emptyList,
			rqRes: shell.CommandResult{Stdout: `{"items":[
				{"metadata":{"name":"pc-notin"},"spec":{"scopeSelector":{"matchExpressions":[{"scopeName":"PriorityClass","operator":"NotIn","values":["high"]}]},"hard":{"limits.cpu":"10"}}},
				{"metadata":{"name":"pc-dne"},"spec":{"scopeSelector":{"matchExpressions":[{"scopeName":"PriorityClass","operator":"DoesNotExist"}]},"hard":{"limits.cpu":"10"}}},
				{"metadata":{"name":"pc-in"},"spec":{"scopeSelector":{"matchExpressions":[{"scopeName":"PriorityClass","operator":"In","values":["high"]},{"scopeName":"PriorityClass","operator":"Exists"}]},"hard":{"limits.memory":"100Gi"}}}
			]}`},
			wantWarns: []string{`ResourceQuota "pc-in" in namespace "ml-ns" requires explicit limits.memory`},
			forbidLog: "pc-notin",
		},
		{
			name:      "PriorityClass DoesNotExist and BestEffort DoesNotExist warn on default-priority burstable pod",
			namespace: "ml-ns",
			manifest:  burstableJobSetManifest,
			lrRes:     emptyList,
			rqRes: shell.CommandResult{Stdout: `{"items":[
				{"metadata":{"name":"pc-exists"},"spec":{"scopeSelector":{"matchExpressions":[{"scopeName":"PriorityClass","operator":"Exists"}]},"hard":{"limits.cpu":"10"}}},
				{"metadata":{"name":"dne-q"},"spec":{"scopeSelector":{"matchExpressions":[{"scopeName":"PriorityClass","operator":"DoesNotExist"},{"scopeName":"BestEffort","operator":"DoesNotExist"}]},"hard":{"limits.memory":"100Gi"}}}
			]}`},
			wantWarns: []string{`ResourceQuota "dne-q" in namespace "ml-ns" requires explicit limits.memory`},
			forbidLog: "pc-exists",
		},
		{
			name:      "LimitRange default.cpu promotes BestEffort worker to NotBestEffort under NotBestEffort limits.memory quota",
			namespace: "ml-ns",
			manifest:  mixedHeadAndBestEffortWorkerManifest,
			lrRes:     shell.CommandResult{Stdout: `{"items":[{"metadata":{"name":"cpu-lr"},"spec":{"limits":[{"type":"Container","default":{"cpu":"16"}}]}}]}`},
			rqRes:     shell.CommandResult{Stdout: `{"items":[{"metadata":{"name":"nb-mem-q"},"spec":{"scopes":["NotBestEffort"],"hard":{"limits.memory":"500Gi"}}}]}`},
			wantWarns: []string{`ResourceQuota "nb-mem-q" in namespace "ml-ns" requires explicit limits.memory, but container(s) (pathways-worker) omit it`},
		},
		{
			name:           "RBAC 403 on both policies warns for both and proceeds",
			namespace:      "ml-ns",
			manifest:       burstableJobSetManifest,
			lrRes:          forbidden("limitranges"),
			rqRes:          forbidden("resourcequotas"),
			wantWarns:      []string{`Could not read limitrange in namespace "ml-ns" (403 Forbidden)`, `Could not read resourcequota in namespace "ml-ns" (403 Forbidden)`},
			checkCallCount: true,
			wantCalls:      2,
		},
		{
			name:      "RBAC 403 on LimitRange with multi-resource ResourceQuota warns for both resources",
			namespace: "ml-ns",
			manifest:  burstableJobSetManifest,
			lrRes:     forbidden("limitranges"),
			rqRes:     shell.CommandResult{Stdout: `{"items":[{"metadata":{"name":"ns-quota"},"spec":{"hard":{"limits.cpu":"100","limits.memory":"500Gi"}}}]}`},
			wantWarns: []string{
				`ResourceQuota "ns-quota" in namespace "ml-ns" requires explicit limits.cpu`,
				`ResourceQuota "ns-quota" in namespace "ml-ns" requires explicit limits.memory`,
			},
		},
		{
			name:      "non-403 API read failure warns",
			namespace: "ml-ns",
			manifest:  burstableJobSetManifest,
			lrRes:     shell.CommandResult{ExitCode: -1, Err: errors.New("exec timeout")},
			rqRes:     emptyList,
			wantWarns: []string{"exec timeout"},
		},
		{
			name:      "malformed LimitRange object degrades to warning even with enforced ResourceQuota",
			namespace: "ml-ns",
			manifest:  burstableJobSetManifest,
			lrRes:     shell.CommandResult{Stdout: `{"items":[{"metadata":{"name":"bad-lr"},"spec":{"limits":"not-a-list"}}]}`},
			rqRes:     shell.CommandResult{Stdout: `{"items":[{"metadata":{"name":"ns-quota"},"spec":{"hard":{"limits.memory":"500Gi"}}}]}`},
			wantWarns: []string{"Could not parse limitrange list", "LimitRange could not be inspected"},
		},
		{
			name:      "malformed ResourceQuota object degrades to warning",
			namespace: "ml-ns",
			manifest:  burstableJobSetManifest,
			lrRes:     emptyList,
			rqRes:     shell.CommandResult{Stdout: `{"items":[{"metadata":{"name":"bad-rq"},"spec":{"hard":"not-a-map"}}]}`},
			wantWarns: []string{"Could not parse resourcequota list"},
		},
		{
			name:      "unscoped quota omits globalDefault PriorityClass caveat and requests quota includes --cpu/--memory hint",
			namespace: "ml-ns",
			manifest:  cpuOnlyRequestJobSetManifest,
			lrRes:     emptyList,
			rqRes:     shell.CommandResult{Stdout: `{"items":[{"metadata":{"name":"req-q"},"spec":{"hard":{"requests.memory":"500Gi"}}}]}`},
			wantWarns: []string{"Pass both --cpu and --memory", "gcluster job gke-template-extract"},
			forbidLog: "globalDefault PriorityClass",
		},
		{
			name:      "PriorityClass DoesNotExist quota includes globalDefault PriorityClass caveat for empty priorityClassName",
			namespace: "ml-ns",
			manifest:  burstableJobSetManifest,
			lrRes:     emptyList,
			rqRes:     shell.CommandResult{Stdout: `{"items":[{"metadata":{"name":"pc-dne"},"spec":{"scopeSelector":{"matchExpressions":[{"scopeName":"PriorityClass","operator":"DoesNotExist"}]},"hard":{"limits.memory":"100Gi"}}}]}`},
			wantWarns: []string{"globalDefault PriorityClass excludes this quota"},
		},
		{
			name:      "whitespace-only namespace resolves context namespace and formats it explicitly",
			namespace: "  ",
			manifest:  burstableJobSetManifest,
			lrRes:     emptyList,
			rqRes:     shell.CommandResult{Stdout: `{"items":[{"metadata":{"name":"cur-q"},"spec":{"hard":{"limits.memory":"500Gi"}}}]}`},
			wantWarns: []string{`ResourceQuota "cur-q" in namespace "default" requires explicit limits.memory`},
			forbidLog: `namespace "current"`,
		},
		{
			name:           "containers with explicit CPU and memory limits skip kubectl queries",
			namespace:      "ml-ns",
			manifest:       boundedJobSetManifest,
			lrRes:          emptyList,
			rqRes:          emptyList,
			checkCallCount: true,
			wantCalls:      0,
		},
		{
			name:           "limits-only GPU manifest without CPU/memory skips kubectl queries",
			namespace:      "ml-ns",
			manifest:       limitsOnlyJobSetManifest,
			lrRes:          emptyList,
			rqRes:          emptyList,
			checkCallCount: true,
			wantCalls:      0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kc := &k8stest.MockKubeClient{
				Namespace:      "default",
				Objects:        map[string][]unstructured.Unstructured{},
				ListErrs:       map[string]error{},
				ListCounts:     map[string]int{},
				ListNamespaces: map[string]string{},
			}
			applyPolicyResult := func(resource string, gvr schema.GroupVersionResource, res shell.CommandResult) {
				if res.Err != nil {
					kc.ListErrs[resource] = res.Err
					return
				}
				if res.ExitCode != 0 {
					if strings.Contains(res.Stderr, "Forbidden") {
						kc.ListErrs[resource] = apierrors.NewForbidden(gvr.GroupResource(), "", errors.New("forbidden"))
					} else {
						kc.ListErrs[resource] = errors.New(res.Stderr)
					}
					return
				}
				if strings.TrimSpace(res.Stdout) != "" {
					kc.Objects[resource] = k8sTestUnstructuredListFromJSON(t, res.Stdout)
				}
			}
			applyPolicyResult("limitranges", limitRangeGVR, tc.lrRes)
			applyPolicyResult("resourcequotas", resourceQuotaGVR, tc.rqRes)

			orc := newTestK8sOrchestrator(k8stest.NewMockExecutor(nil))
			orc.client.KubeClient = kc
			orc.client.Namespace = tc.namespace
			snapshot, restore := logging.CaptureForTesting(t)
			defer restore()

			orc.client.checkNamespaceResourcePolicies(tc.manifest)
			restore()
			_, gotLogs := snapshot()

			totalCalls := kc.ListCounts["limitranges"] + kc.ListCounts["resourcequotas"]
			assertPolicyCheckOutcome(t, gotLogs, totalCalls, tc.wantWarns, tc.forbidLog, tc.checkCallCount, tc.wantCalls)
			if totalCalls > 0 {
				wantNS := strings.TrimSpace(tc.namespace)
				if wantNS == "" {
					wantNS = "default"
				}
				if kc.ListNamespaces["limitranges"] != wantNS || kc.ListNamespaces["resourcequotas"] != wantNS {
					t.Errorf("list namespaces = %v, want %q for both", kc.ListNamespaces, wantNS)
				}
			}
		})
	}
}

func assertPolicyCheckOutcome(t *testing.T, gotLogs string, gotCalls int, wantWarns []string, forbidLog string, checkCalls bool, wantCalls int) {
	t.Helper()
	if checkCalls && gotCalls != wantCalls {
		t.Errorf("policy API list calls = %d, want %d", gotCalls, wantCalls)
	}
	if forbidLog != "" && strings.Contains(gotLogs, forbidLog) {
		t.Errorf("unexpected %q in logs:\n%s", forbidLog, gotLogs)
	}
	if len(wantWarns) == 0 {
		if gotLogs != "" {
			t.Errorf("expected no warnings, got logs:\n%s", gotLogs)
		}
		return
	}
	for _, w := range wantWarns {
		if !strings.Contains(gotLogs, w) {
			t.Errorf("expected warning containing %q, got logs:\n%s", w, gotLogs)
		}
	}
}

func TestCheckNamespaceResourcePolicies_UnresolvedNamespaceSkipsWithoutClusterWideList(t *testing.T) {
	for _, tc := range []struct {
		name string
		kc   *k8stest.MockKubeClient
	}{
		{
			name: "GetCurrentNamespace returns error",
			kc:   &k8stest.MockKubeClient{ExplicitEmpty: true, Err: errors.New("kubeconfig unreadable"), ListCounts: map[string]int{}},
		},
		{
			name: "GetCurrentNamespace returns empty string",
			kc:   &k8stest.MockKubeClient{ExplicitEmpty: true, ListCounts: map[string]int{}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orc := newTestK8sOrchestrator(k8stest.NewMockExecutor(nil))
			orc.client.KubeClient = tc.kc
			orc.client.Namespace = ""
			snap, restore := logging.CaptureForTesting(t)
			defer restore()

			orc.client.checkNamespaceResourcePolicies(burstableJobSetManifest)
			restore()
			_, errLogs := snap()
			if tc.kc.ListCounts["limitranges"] != 0 || tc.kc.ListCounts["resourcequotas"] != 0 {
				t.Errorf("must never issue cluster-wide policy list when namespace is unresolved; got counts=%v", tc.kc.ListCounts)
			}
			if !strings.Contains(errLogs, "Could not resolve namespace") {
				t.Errorf("expected warning when namespace cannot be resolved, got: %q", errLogs)
			}
		})
	}
}

func TestPolicyPreflightTarget_PinnedContextHermeticityAndOrder(t *testing.T) {
	t.Run("missing pinned kubeContext never falls back to current-context of another cluster", func(t *testing.T) {
		cfg := clientcmdapi.NewConfig()
		cfg.CurrentContext = "ctx-b"
		cfg.Contexts["ctx-b"] = &clientcmdapi.Context{Cluster: "cluster-b", Namespace: "other-cluster-ns"}
		kc := &k8stest.MockKubeClient{Namespace: "other-cluster-ns", ListCounts: map[string]int{}}
		orc := newTestK8sOrchestrator(k8stest.NewMockExecutor(nil))
		orc.client.KubeClient = kc
		orc.client.KubeContext = "ctx-a"
		orc.client.KubeconfigLoader = k8stest.StaticLoader(cfg)

		snap, restore := logging.CaptureForTesting(t)
		defer restore()
		orc.client.checkNamespaceResourcePolicies(burstableJobSetManifest)
		restore()
		_, errLogs := snap()
		if len(kc.ListCounts) != 0 {
			t.Errorf("missing pinned context must not query another cluster's namespace; got lists=%v", kc.ListCounts)
		}
		if !strings.Contains(errLogs, `pinned context "ctx-a"`) {
			t.Errorf("expected pinned-context warning, got %q", errLogs)
		}
	})

	t.Run("SetDynamicClient without kubeContext or loader does not read host KUBECONFIG", func(t *testing.T) {
		hostKube := filepath.Join(t.TempDir(), "host-kubeconfig")
		content := "apiVersion: v1\nkind: Config\ncurrent-context: host-ctx\nclusters:\n- name: host-c\n  cluster:\n    server: https://127.0.0.1:6443\ncontexts:\n- name: host-ctx\n  context:\n    cluster: host-c\n    namespace: leaked-host-ns\nusers: []\n"
		if err := os.WriteFile(hostKube, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("KUBECONFIG", hostKube)

		listCalls := 0
		// Use NewGKEOrchestrator (nil kubeconfigLoader) so the d.kubeconfigLoader == nil guard actually executes.
		orc := NewOrchestrator()
		orc.client.SetDynamicClient(&k8stest.MockDynamicClient{
			ListFunc: func(_ context.Context, _ metav1.ListOptions) (*unstructured.UnstructuredList, error) {
				listCalls++
				return &unstructured.UnstructuredList{}, nil
			},
		})
		snap, restore := logging.CaptureForTesting(t)
		defer restore()
		orc.client.checkNamespaceResourcePolicies(burstableJobSetManifest)
		restore()
		_, errLogs := snap()
		if listCalls != 0 {
			t.Errorf("SetDynamicClient without loader leaked host KUBECONFIG and issued %d list calls", listCalls)
		}
		if !strings.Contains(errLogs, "no kubeconfig context configured") {
			t.Errorf("expected no-kubeconfig-context warning from guard, got %q", errLogs)
		}
	})

	t.Run("pinned context namespace takes precedence over MockKubeClient.Namespace", func(t *testing.T) {
		cfg := clientcmdapi.NewConfig()
		cfg.Contexts["ctx-a"] = &clientcmdapi.Context{Cluster: "cluster-a", Namespace: "pinned-ns"}
		kc := &k8stest.MockKubeClient{
			Namespace:      "fallback-ns",
			ListCounts:     map[string]int{},
			ListNamespaces: map[string]string{},
		}
		orc := newTestK8sOrchestrator(k8stest.NewMockExecutor(nil))
		orc.client.KubeClient = kc
		orc.client.KubeContext = "ctx-a"
		orc.client.KubeconfigLoader = k8stest.StaticLoader(cfg)
		orc.client.checkNamespaceResourcePolicies(burstableJobSetManifest)
		if kc.ListNamespaces["limitranges"] != "pinned-ns" || kc.ListNamespaces["resourcequotas"] != "pinned-ns" {
			t.Errorf("namespaces = %v, want pinned-ns", kc.ListNamespaces)
		}
	})

	t.Run("concurrent LimitRange and ResourceQuota errors log in deterministic order", func(t *testing.T) {
		rqDone := make(chan struct{})
		kc := &k8stest.MockKubeClient{
			Namespace: "ml-ns",
			ListFunc: func(gvr schema.GroupVersionResource, _, _, _ string) ([]unstructured.Unstructured, error) {
				if gvr.Resource == "resourcequotas" {
					defer close(rqDone)
					return nil, apierrors.NewForbidden(resourceQuotaGVR.GroupResource(), "", errors.New("denied"))
				}
				// Force LimitRange to complete strictly AFTER ResourceQuota to prove post-wait ordering.
				<-rqDone
				return nil, apierrors.NewForbidden(limitRangeGVR.GroupResource(), "", errors.New("denied"))
			},
		}
		orc := newTestK8sOrchestrator(k8stest.NewMockExecutor(nil))
		orc.client.KubeClient = kc
		orc.client.Namespace = "ml-ns"
		snap, restore := logging.CaptureForTesting(t)
		defer restore()
		orc.client.checkNamespaceResourcePolicies(burstableJobSetManifest)
		restore()
		_, errLogs := snap()
		lrIdx := strings.Index(errLogs, "Could not read limitrange")
		rqIdx := strings.Index(errLogs, "Could not read resourcequota")
		if lrIdx < 0 || rqIdx < 0 || lrIdx > rqIdx {
			t.Errorf("expected LimitRange warning before ResourceQuota warning even when ResourceQuota finishes first, got:\n%s", errLogs)
		}
	})
}

func k8sTestUnstructuredListFromJSON(t *testing.T, raw string) []unstructured.Unstructured {
	t.Helper()
	var list struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		t.Fatalf("unmarshal unstructured list: %v", err)
	}
	out := make([]unstructured.Unstructured, 0, len(list.Items))
	for _, item := range list.Items {
		out = append(out, unstructured.Unstructured{Object: item})
	}
	return out
}
