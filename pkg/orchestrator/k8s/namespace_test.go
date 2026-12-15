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
	"fmt"
	"hpc-toolkit/pkg/orchestrator/internal/k8stest"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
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
	})).PinnedContextNamespace(); ok || ns != "" {
		t.Fatalf("pinnedContextNamespace(nil cfg) = (%q, %v), want (\"\", false)", ns, ok)
	}
	if ns, ok := (newTestClient(func(o *Client) {
		o.KubeContext = "pinned"
		o.KubeconfigLoader = func() (*clientcmdapi.Config, error) { return nil, k8stest.ErrLoadKubeconfig }
	})).PinnedContextNamespace(); ok || ns != "" {
		t.Fatalf("pinnedContextNamespace(load err) = (%q, %v), want (\"\", false)", ns, ok)
	}
}
