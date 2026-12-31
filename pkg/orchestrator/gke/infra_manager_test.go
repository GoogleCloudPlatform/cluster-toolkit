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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hpc-toolkit/pkg/orchestrator/internal/k8stest"
	"hpc-toolkit/pkg/orchestrator/k8s"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/shell"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

func TestValidateClusterState_TargetNamespaceValidation(t *testing.T) {
	mockExec := &k8stest.FuncExecutor{
		ExecuteFunc: func(name string, args ...string) shell.CommandResult {
			return shell.CommandResult{ExitCode: 0}
		},
	}

	var validated []string
	// The kubeconfig namespace deliberately differs from --gke-namespace so the
	// test proves the seeded namespace (not the kubeconfig one) is validated.
	kube := &k8stest.CountingKubeClient{MockKubeClient: k8stest.MockKubeClient{
		Namespace: "kube-ctx-ns",
		GetFunc: func(gvr schema.GroupVersionResource, _, name string) (*unstructured.Unstructured, error) {
			if gvr == k8s.NamespaceGVR {
				validated = append(validated, name)
			}
			return nil, apierrors.NewNotFound(gvr.GroupResource(), name)
		},
	}}
	orc := newTestOrchestrator(func(o *GKEOrchestrator) {
		o.client.Executor = mockExec
		o.client.KubeClient = kube
		o.client.KubeconfigLoader = k8stest.StaticLoader(clientcmdapi.NewConfig())
	})

	job := &orchestrator.JobDefinition{
		ClusterName:     "test-cluster",
		ClusterLocation: "us-central1-a",
		ProjectID:       "test-project",
		GKENamespace:    "nonexistent-ns",
	}
	orc.client.Namespace = job.GKENamespace // as done at the top of SubmitJob

	err := orc.validateClusterState(job)
	if err == nil {
		t.Fatal("expected validateClusterState to fail when namespace validation fails, got nil")
	}

	expectedErr := `target namespace "nonexistent-ns" does not exist on GKE cluster "test-cluster"`
	if !strings.Contains(err.Error(), expectedErr) {
		t.Errorf("expected error to contain %q, got: %v", expectedErr, err)
	}
	if len(validated) != 1 || validated[0] != "nonexistent-ns" {
		t.Errorf("validated namespaces = %v, want [nonexistent-ns]", validated)
	}
	if kube.Calls != 0 {
		t.Errorf("kubeconfig namespace lookup should be skipped when --gke-namespace is set, got %d calls", kube.Calls)
	}
}

const jobSetTestKubeContext = "gke_test-project_us-central1_test-cluster"

func commandsWithPrefix(m *k8stest.MockExecutor, prefix string) []string {
	var cmds []string
	for _, c := range m.Calls {
		if strings.HasPrefix(c, prefix) {
			cmds = append(cmds, c)
		}
	}
	return cmds
}

func TestInitialize_LocationFallback(t *testing.T) {
	setupMockMachineConfig(t)

	mockDescribeOutput := `{
		"locations": ["us-central1-a", "us-central1-b"],
		"nodePools": [],
		"autoscaling": {}
	}`

	mockResponses := map[string][]shell.CommandResult{
		"gcloud container clusters describe my-cluster --location us-central1-a --project my-project --format=json": {
			{
				ExitCode: 1,
				Stderr:   "Resource my-cluster was not found in us-central1-a",
			},
		},
		"gcloud container clusters describe my-cluster --location us-central1 --project my-project --format=json": {
			{
				ExitCode: 0,
				Stdout:   mockDescribeOutput,
			},
		},
	}

	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(mockResponses))
	job := &orchestrator.JobDefinition{
		ProjectID:       "my-project",
		ClusterName:     "my-cluster",
		ClusterLocation: "us-central1-a",
	}

	loc, err := orc.Initialize(job.ClusterName, job.ClusterLocation, job.ProjectID)
	if err != nil {
		t.Fatalf("Initialize failed: %v", err)
	}
	job.ClusterLocation = loc

	if err := orc.prepareClusterMetadata(job); err != nil {
		t.Fatalf("prepareClusterMetadata failed: %v", err)
	}
	if err := orc.ensureClusterCapacity(); err != nil {
		t.Fatalf("ensureClusterCapacity failed: %v", err)
	}

	if job.ClusterLocation != "us-central1" {
		t.Errorf("Expected job.ClusterLocation to fall back to 'us-central1', got %q", job.ClusterLocation)
	}
}

func TestInitialize_TimeoutAndExecErrors(t *testing.T) {
	primaryCmd := "gcloud container clusters describe my-cluster --location us-central1-a --project my-project --format=json"
	fallbackCmd := "gcloud container clusters describe my-cluster --location us-central1 --project my-project --format=json"

	tests := []struct {
		name          string
		mockResponses map[string][]shell.CommandResult
		wantErrSubstr string
	}{
		{
			name: "Primary describe query times out",
			mockResponses: map[string][]shell.CommandResult{
				primaryCmd: {
					{
						ExitCode: 124,
						Err:      context.DeadlineExceeded,
					},
				},
			},
			wantErrSubstr: fmt.Sprintf("timed out after %v while trying to reach GKE cluster 'my-cluster' in 'us-central1-a'", shell.DefaultCloudAPITimeout),
		},
		{
			name: "Primary describe query fails to execute",
			mockResponses: map[string][]shell.CommandResult{
				primaryCmd: {
					{
						ExitCode: -1,
						Err:      fmt.Errorf("executable file not found in $PATH"),
					},
				},
			},
			wantErrSubstr: "failed to execute gcloud: executable file not found in $PATH",
		},
		{
			name: "Fallback regional describe query times out",
			mockResponses: map[string][]shell.CommandResult{
				primaryCmd: {
					{
						ExitCode: 1,
						Stderr:   "Resource my-cluster was not found in us-central1-a",
					},
				},
				fallbackCmd: {
					{
						ExitCode: 124,
						Err:      context.DeadlineExceeded,
					},
				},
			},
			wantErrSubstr: fmt.Sprintf("timed out after %v while trying to reach GKE cluster 'my-cluster' in fallback region 'us-central1'", shell.DefaultCloudAPITimeout),
		},
		{
			name: "Fallback regional describe query fails to execute",
			mockResponses: map[string][]shell.CommandResult{
				primaryCmd: {
					{
						ExitCode: 1,
						Stderr:   "Resource my-cluster was not found in us-central1-a",
					},
				},
				fallbackCmd: {
					{
						ExitCode: -1,
						Err:      fmt.Errorf("fork/exec gcloud: resource temporarily unavailable"),
					},
				},
			},
			wantErrSubstr: "failed to execute gcloud: fork/exec gcloud: resource temporarily unavailable",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(tt.mockResponses))
			_, err := orc.Initialize("my-cluster", "us-central1-a", "my-project")
			if err == nil {
				t.Fatalf("expected Initialize to fail, got nil")
			}
			if !strings.Contains(err.Error(), tt.wantErrSubstr) {
				t.Errorf("Initialize() error = %q, want substring %q", err.Error(), tt.wantErrSubstr)
			}
		})
	}
}

func TestValidateMTCConfig(t *testing.T) {
	var ksaGetCalled bool
	tests := []struct {
		name          string
		job           *orchestrator.JobDefinition
		clusterDesc   gkeCluster
		dynClient     dynamic.Interface
		kubeClient    k8s.KubeClient
		wantErr       bool
		wantErrSubstr string
	}{
		{
			name: "MTC Disabled - Pass",
			job:  &orchestrator.JobDefinition{GKEMTCEnabled: false},
		},
		{
			name:          "MTC Enabled without HighScaleCheckpointing Addon - Fail",
			job:           &orchestrator.JobDefinition{GKEMTCEnabled: true, GKEMTCRamdiskDirectory: "/tmp/ramdisk"},
			wantErr:       true,
			wantErrSubstr: "HighScaleCheckpointing addon",
		},
		{
			name: "MTC Enabled with DryRunManifest - Pass without k8s client",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/tmp/ramdisk",
				DryRunManifest:         "manifest.yaml",
			},
			clusterDesc: gkeCluster{
				AddonsConfig: &gkeAddonsConfig{
					HighScaleCheckpointingConfig: &gkeEnabledConfig{Enabled: true},
				},
			},
		},
		{
			name: "MTC Enabled with CheckpointConfiguration CR present - Pass",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/tmp/ramdisk",
				GKENamespace:           "custom-ns",
			},
			clusterDesc: gkeCluster{
				AddonsConfig: &gkeAddonsConfig{
					HighScaleCheckpointingConfig: &gkeEnabledConfig{Enabled: true},
				},
			},
			dynClient: &k8stest.MockDynamicClient{
				ListFunc: func(ctx context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
					return &unstructured.UnstructuredList{
						Items: []unstructured.Unstructured{
							{Object: map[string]interface{}{"kind": "CheckpointConfiguration"}},
						},
					}, nil
				},
			},
		},
		{
			name: "MTC Enabled with CheckpointConfiguration CR missing - Fail",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/tmp/ramdisk",
				GKENamespace:           "custom-ns",
			},
			clusterDesc: gkeCluster{
				AddonsConfig: &gkeAddonsConfig{
					HighScaleCheckpointingConfig: &gkeEnabledConfig{Enabled: true},
				},
			},
			dynClient: &k8stest.MockDynamicClient{
				ListFunc: func(ctx context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
					return &unstructured.UnstructuredList{Items: []unstructured.Unstructured{}}, nil
				},
			},
			wantErr:       true,
			wantErrSubstr: "requires a CheckpointConfiguration resource",
		},
		{
			name: "MTC Enabled with 403 Forbidden - Pass with warning",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/tmp/ramdisk",
				GKENamespace:           "restricted-ns",
			},
			clusterDesc: gkeCluster{
				AddonsConfig: &gkeAddonsConfig{
					HighScaleCheckpointingConfig: &gkeEnabledConfig{Enabled: true},
				},
			},
			dynClient: &k8stest.MockDynamicClient{
				ListFunc: func(ctx context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
					return nil, apierrors.NewForbidden(schema.GroupResource{Resource: "checkpointconfigurations"}, "test", fmt.Errorf("forbidden"))
				},
			},
		},
		{
			name: "MTC Enabled with CheckpointConfiguration CRD Unregistered - Fail",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/tmp/ramdisk",
				GKENamespace:           "custom-ns",
			},
			clusterDesc: gkeCluster{
				AddonsConfig: &gkeAddonsConfig{
					HighScaleCheckpointingConfig: &gkeEnabledConfig{Enabled: true},
				},
			},
			dynClient: &k8stest.MockDynamicClient{
				ListFunc: func(ctx context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
					return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "checkpointconfigurations"}, "")
				},
			},
			wantErr:       true,
			wantErrSubstr: "is not registered on the cluster",
		},
		{
			name: "MTC Enabled with generic k8s client error - Fail",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/tmp/ramdisk",
				GKENamespace:           "custom-ns",
			},
			clusterDesc: gkeCluster{
				AddonsConfig: &gkeAddonsConfig{
					HighScaleCheckpointingConfig: &gkeEnabledConfig{Enabled: true},
				},
			},
			dynClient: &k8stest.MockDynamicClient{
				ListFunc: func(ctx context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
					return nil, fmt.Errorf("internal server error")
				},
			},
			wantErr:       true,
			wantErrSubstr: "failed to verify CheckpointConfiguration resource",
		},
		{
			name: "Dry-run without HighScaleCheckpointing addon - Fail",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/tmp/ramdisk",
				DryRunManifest:         "manifest.yaml",
			},
			wantErr:       true,
			wantErrSubstr: "enable_multi_tier_checkpointing: true",
		},
		{
			name: "CheckpointConfiguration present and legacy KSA annotation - Pass and checks KSA",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/tmp/ramdisk",
			},
			clusterDesc: gkeCluster{
				AddonsConfig: &gkeAddonsConfig{
					HighScaleCheckpointingConfig: &gkeEnabledConfig{Enabled: true},
				},
			},
			dynClient: &k8stest.MockDynamicClient{
				ListFunc: func(ctx context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
					return &unstructured.UnstructuredList{
						Items: []unstructured.Unstructured{
							{Object: map[string]interface{}{"kind": "CheckpointConfiguration"}},
						},
					}, nil
				},
				GetFunc: func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
					ksaGetCalled = true
					if name != mtcDriverKSA {
						t.Errorf("unexpected Get(%q), want %q", name, mtcDriverKSA)
					}
					ksa := &unstructured.Unstructured{Object: map[string]interface{}{}}
					ksa.SetAnnotations(map[string]string{"iam.gke.io/gcp-service-account": "node-sa@test-project.iam.gserviceaccount.com"})
					return ksa, nil
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orc := newTestOrchestrator(func(o *GKEOrchestrator) {
				o.clusterDesc = tt.clusterDesc
				o.client.DynClient = tt.dynClient
				o.client.KubeClient = tt.kubeClient
				o.client.KubeconfigLoader = k8stest.StaticLoader(clientcmdapi.NewConfig())
			})
			err := orc.validateMTCConfig(tt.job)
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
	if !ksaGetCalled {
		t.Errorf("expected Get(%q) to be called", mtcDriverKSA)
	}
}

// recordingDynamicClient is a MockDynamicClient that records the resource and
// namespace of the last request.
type recordingDynamicClient struct {
	k8stest.MockDynamicClient
	resource  schema.GroupVersionResource
	namespace string
}

func (r *recordingDynamicClient) Resource(gvr schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	r.resource = gvr
	return &recordingResource{k8stest.MockNamespaceableResource{GetFunc: r.GetFunc, ListFunc: r.ListFunc}, r}
}

type recordingResource struct {
	k8stest.MockNamespaceableResource
	client *recordingDynamicClient
}

func (r *recordingResource) Namespace(ns string) dynamic.ResourceInterface {
	r.client.namespace = ns
	return &r.MockNamespaceableResource
}

func TestLegacyMTCDriverGSA(t *testing.T) {
	const ksaNamespace, ksaName = "gke-managed-checkpointing", "gke-checkpointing-multitier-node"
	ksaGVR := schema.GroupVersionResource{Version: "v1", Resource: "serviceaccounts"}
	ksaWith := func(annotations map[string]string) *unstructured.Unstructured {
		ksa := &unstructured.Unstructured{Object: map[string]interface{}{}}
		ksa.SetAnnotations(annotations)
		return ksa
	}

	tests := []struct {
		name     string
		noClient bool
		ksa      *unstructured.Unstructured
		getErr   error
		want     string
	}{
		{
			name: "Annotated KSA returns the GSA",
			ksa:  ksaWith(map[string]string{"iam.gke.io/gcp-service-account": "node-sa@test-project.iam.gserviceaccount.com"}),
			want: "node-sa@test-project.iam.gserviceaccount.com",
		},
		{
			name: "KSA without the annotation returns empty",
			ksa:  ksaWith(map[string]string{"unrelated": "value"}),
		},
		{
			name:   "Missing KSA returns empty",
			getErr: apierrors.NewNotFound(schema.GroupResource{Resource: "serviceaccounts"}, ksaName),
		},
		{
			name:   "Forbidden returns empty",
			getErr: apierrors.NewForbidden(schema.GroupResource{Resource: "serviceaccounts"}, ksaName, fmt.Errorf("forbidden")),
		},
		{
			name:     "No usable kubeconfig returns empty",
			noClient: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orc := newTestOrchestrator(func(o *GKEOrchestrator) {
				o.client.KubeconfigLoader = k8stest.StaticLoader(clientcmdapi.NewConfig())
			})
			var gotName string
			client := &recordingDynamicClient{MockDynamicClient: k8stest.MockDynamicClient{
				GetFunc: func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
					gotName = name
					return tt.ksa, tt.getErr
				},
			}}
			if !tt.noClient {
				orc.client.DynClient = client
			}

			if got := orc.legacyMTCDriverGSA(); got != tt.want {
				t.Errorf("legacyMTCDriverGSA() = %q, want %q", got, tt.want)
			}
			if tt.noClient {
				return
			}
			if client.resource != ksaGVR || client.namespace != ksaNamespace || gotName != ksaName {
				t.Errorf("Get() targeted %v %s/%s, want %v %s/%s", client.resource, client.namespace, gotName, ksaGVR, ksaNamespace, ksaName)
			}
		})
	}
}

func TestVerifyCheckpointConfigurationCR(t *testing.T) {
	const docRemediation = "Please follow the documentation."

	tests := []struct {
		name          string
		dynClient     dynamic.Interface
		wantErr       bool
		wantErrSubstr string
	}{
		{
			name: "Success - CR exists",
			dynClient: &k8stest.MockDynamicClient{
				ListFunc: func(ctx context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
					return &unstructured.UnstructuredList{
						Items: []unstructured.Unstructured{
							{
								Object: map[string]interface{}{
									"metadata": map[string]interface{}{"name": "default"},
								},
							},
						},
					}, nil
				},
			},
			wantErr: false,
		},
		{
			name: "CRD Not Found - returns error",
			dynClient: &k8stest.MockDynamicClient{
				ListFunc: func(ctx context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
					return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "checkpointconfigurations"}, "")
				},
			},
			wantErr:       true,
			wantErrSubstr: "the CheckpointConfiguration CustomResourceDefinition (CRD) is not registered on the cluster",
		},
		{
			name: "403 Forbidden typed error - proceeds without error",
			dynClient: &k8stest.MockDynamicClient{
				ListFunc: func(ctx context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
					return nil, apierrors.NewForbidden(schema.GroupResource{Resource: "checkpointconfigurations"}, "", fmt.Errorf("user cannot list resource"))
				},
			},
			wantErr: false,
		},
		{
			name: "403 Forbidden string error - proceeds without error",
			dynClient: &k8stest.MockDynamicClient{
				ListFunc: func(ctx context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
					return nil, fmt.Errorf("Error from server (Forbidden): checkpointconfigurations.checkpointing.gke.io is forbidden")
				},
			},
			wantErr: false,
		},
		{
			name: "0 CR items - returns error",
			dynClient: &k8stest.MockDynamicClient{
				ListFunc: func(ctx context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
					return &unstructured.UnstructuredList{Items: []unstructured.Unstructured{}}, nil
				},
			},
			wantErr:       true,
			wantErrSubstr: "Multi-Tier Checkpointing (MTC) requires a CheckpointConfiguration resource to be deployed on the cluster",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orc := newTestOrchestrator(func(o *GKEOrchestrator) {
				o.client.DynClient = tt.dynClient
			})
			err := orc.verifyCheckpointConfigurationCR(&orchestrator.JobDefinition{}, docRemediation)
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
}

func TestValidateClusterState_DedupesReadinessReads(t *testing.T) {
	versionProbeCalls := 0
	rolloutCalls := 0

	mock := &k8stest.FuncExecutor{
		ExecuteFunc: func(name string, args ...string) shell.CommandResult {
			fullCmd := name + " " + strings.Join(args, " ")
			if strings.Contains(fullCmd, "/version") {
				versionProbeCalls++
			}
			if strings.Contains(fullCmd, "kubectl rollout status") {
				rolloutCalls++
			}
			return shell.CommandResult{ExitCode: 0}
		},
	}

	kc := testHealthyAddonsKubeClient("default")
	kc.GetCounts = map[string]int{}
	kc.ListCounts = map[string]int{}
	kc.Objects["priorityclasses"] = []unstructured.Unstructured{
		testPriorityClassObject("system-node-critical"),
		testPriorityClassObject("high"),
		testPriorityClassObject("medium"),
	}
	orc := newTestGKEOrchestrator(mock)
	orc.client.Namespace = "default"
	orc.client.KubeClient = kc
	job := &orchestrator.JobDefinition{
		ClusterName:       "test-cluster",
		ClusterLocation:   "us-central1-a",
		ProjectID:         "test-project",
		PriorityClassName: "high",
	}
	if err := orc.validateClusterState(job); err != nil {
		t.Fatalf("validateClusterState failed: %v", err)
	}
	if versionProbeCalls != 0 {
		t.Errorf("validateClusterState /version probe calls = %d, want 0 (already probed in ConfigureKubectl)", versionProbeCalls)
	}
	if got := kc.GetCounts["deployments"]; got != 2 {
		t.Errorf("validateClusterState deployment get calls = %d, want 2 (1 JobSet + 1 Kueue)", got)
	}
	if rolloutCalls != 0 {
		t.Errorf("validateClusterState kueue rollout status calls = %d, want 0 when healthy", rolloutCalls)
	}
	if got := kc.ListCounts["priorityclasses"]; got != 1 {
		t.Errorf("validateClusterState priorityclass list calls = %d, want 1", got)
	}
	if got := kc.GetCounts["services"]; got != 0 {
		t.Errorf("validateClusterState services get calls = %d, want 0 (healthy JobSet uses EndpointSlices directly)", got)
	}
	if got := kc.ListCounts["endpointslices"]; got != 2 {
		t.Errorf("validateClusterState endpointslices list calls = %d, want 2 (1 JobSet + 1 Kueue)", got)
	}
}

func TestValidateCheckpointConfigurationCompatibility(t *testing.T) {
	oldInterval := mtcDaemonSetPollInterval
	oldTimeout := mtcDaemonSetPollTimeout
	mtcDaemonSetPollInterval = time.Millisecond
	mtcDaemonSetPollTimeout = 200 * time.Millisecond
	defer func() {
		mtcDaemonSetPollInterval = oldInterval
		mtcDaemonSetPollTimeout = oldTimeout
	}()

	tpuToleration := map[string]interface{}{
		"key":      "google.com/tpu",
		"operator": "Exists",
		"effect":   "NoSchedule",
	}
	gpuToleration := map[string]interface{}{
		"key":      "nvidia.com/gpu",
		"operator": "Equal",
		"value":    "present",
		"effect":   "NoSchedule",
	}
	gpuPool := gkeJobNodePool{
		Name: "gpu-np",
		Config: gkeNodePoolConfig{
			MachineType:  "a3-highgpu-8g",
			Accelerators: []gkeAccelerator{{AcceleratorType: "nvidia-h100-80gb", AcceleratorCount: "8"}},
		},
	}
	a3Caps := machineTypeCap{Accelerators: []machineAcceleratorCap{{Count: 8, Type: "nvidia-h100-80gb"}}}
	readyDaemonSet := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"metadata": map[string]interface{}{"name": "multitier-driver-uid-123"},
			"status": map[string]interface{}{
				"desiredNumberScheduled": int64(4),
				"numberReady":            int64(4),
				"updatedNumberScheduled": int64(4),
			},
		},
	}

	var transientCallCount int
	var transientAPICallCount int
	var obsGenCallCount int
	var unauthorizedCallCount int
	var noStatusCallCount int

	tests := []struct {
		name          string
		job           *orchestrator.JobDefinition
		clusterDesc   gkeCluster
		machineCaps   map[string]machineTypeCap
		cr            *unstructured.Unstructured
		getDS         func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error)
		checkCalls    func(t *testing.T)
		wantErr       bool
		wantErrSubstr string
	}{
		{
			name: "nodeSelector instance-type mismatch fails",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "ct6e-standard-4t",
			},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": "default"},
					"spec": map[string]interface{}{
						"nodeSelector": map[string]interface{}{
							"node.kubernetes.io/instance-type": "ct5lp-hightpu-4t",
						},
						"tolerations": []interface{}{tpuToleration},
					},
				},
			},
			wantErr:       true,
			wantErrSubstr: `targets node.kubernetes.io/instance-type="ct5lp-hightpu-4t" in spec.nodeSelector, which does not match the job's machine type "ct6e-standard-4t"`,
		},
		{
			name: "nodeSelector gke-nodepool mismatch fails",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "ct6e-standard-4t",
			},
			clusterDesc: gkeCluster{
				NodePools: []gkeJobNodePool{
					{
						Name:   "tpu-np-0",
						Config: gkeNodePoolConfig{MachineType: "ct6e-standard-4t"},
					},
				},
			},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": "default"},
					"spec": map[string]interface{}{
						"nodeSelector": map[string]interface{}{
							"cloud.google.com/gke-nodepool": "other-pool",
						},
						"tolerations": []interface{}{tpuToleration},
					},
				},
			},
			wantErr:       true,
			wantErrSubstr: `targets cloud.google.com/gke-nodepool="other-pool" in spec.nodeSelector, which does not match the job's node pool "tpu-np-0"`,
		},
		{
			name: "missing TPU toleration fails",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "ct6e-standard-4t",
			},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": "default"},
					"spec":     map[string]interface{}{},
				},
			},
			wantErr:       true,
			wantErrSubstr: `is missing a toleration for taint "google.com/tpu=present:NoSchedule"`,
		},
		{
			name: "missing GPU toleration on a GPU node pool fails",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "a3-highgpu-8g",
			},
			clusterDesc: gkeCluster{NodePools: []gkeJobNodePool{gpuPool}},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": "default"},
					"spec": map[string]interface{}{
						"tolerations": []interface{}{tpuToleration},
					},
				},
			},
			wantErr:       true,
			wantErrSubstr: `is missing a toleration for taint "nvidia.com/gpu=present:NoSchedule"`,
		},
		{
			name: "missing GPU toleration for a machine type with accelerators and no node pool fails",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "a3-highgpu-8g",
			},
			machineCaps: map[string]machineTypeCap{"a3-highgpu-8g:": a3Caps},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": "default"},
					"spec":     map[string]interface{}{},
				},
			},
			wantErr:       true,
			wantErrSubstr: `is missing a toleration for taint "nvidia.com/gpu=present:NoSchedule"`,
		},
		{
			name: "missing custom node pool taint toleration fails",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "ct6e-standard-4t",
			},
			clusterDesc: gkeCluster{
				NodePools: []gkeJobNodePool{
					{
						Name: "tpu-np-0",
						Config: gkeNodePoolConfig{
							MachineType: "ct6e-standard-4t",
							Taints: []gkeTaint{
								{Key: "dedicated", Value: "ml-team", Effect: "NoSchedule"},
							},
						},
					},
				},
			},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": "default"},
					"spec": map[string]interface{}{
						"tolerations": []interface{}{tpuToleration},
					},
				},
			},
			wantErr:       true,
			wantErrSubstr: `is missing a toleration for taint "dedicated=ml-team:NoSchedule"`,
		},
		{
			name: "multitier-driver DaemonSet not found fails after polling timeout",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "ct6e-standard-4t",
			},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{
						"name": "default",
						"uid":  "uid-123",
					},
					"spec": map[string]interface{}{
						"tolerations": []interface{}{tpuToleration},
					},
				},
			},
			getDS: func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
				return nil, apierrors.NewNotFound(schema.GroupResource{Group: "apps", Resource: "daemonsets"}, name)
			},
			wantErr:       true,
			wantErrSubstr: `the MTC CSI driver DaemonSet "multitier-driver-uid-123" was not found`,
		},
		{
			name: "multitier-driver DaemonSet desired=0 on static pool fails after polling timeout",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "ct6e-standard-4t",
			},
			clusterDesc: gkeCluster{
				NodePools: []gkeJobNodePool{
					{
						Name:             "tpu-np-0",
						InitialNodeCount: 4,
						Config:           gkeNodePoolConfig{MachineType: "ct6e-standard-4t"},
					},
				},
			},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{
						"name": "default",
						"uid":  "uid-123",
					},
					"spec": map[string]interface{}{
						"tolerations": []interface{}{tpuToleration},
					},
				},
			},
			getDS: func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
				return &unstructured.Unstructured{
					Object: map[string]interface{}{
						"metadata": map[string]interface{}{"name": name},
						"status": map[string]interface{}{
							"desiredNumberScheduled": int64(0),
							"numberReady":            int64(0),
						},
					},
				}, nil
			},
			wantErr:       true,
			wantErrSubstr: "has 0 desired pods (desiredNumberScheduled=0)",
		},
		{
			name: "multitier-driver DaemonSet desired>0 and ready=0 fails after polling timeout",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "ct6e-standard-4t",
			},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{
						"name": "default",
						"uid":  "uid-123",
					},
					"spec": map[string]interface{}{
						"tolerations": []interface{}{tpuToleration},
					},
				},
			},
			getDS: func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
				return &unstructured.Unstructured{
					Object: map[string]interface{}{
						"metadata": map[string]interface{}{"name": name},
						"status": map[string]interface{}{
							"desiredNumberScheduled": int64(4),
							"updatedNumberScheduled": int64(4),
							"numberReady":            int64(0),
						},
					},
				}, nil
			},
			wantErr:       true,
			wantErrSubstr: "has 0 of 4 pods ready",
		},
		{
			name: "multitier-driver DaemonSet with 3 of 4 pods ready fails after polling timeout",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "ct6e-standard-4t",
			},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": "default", "uid": "uid-123"},
					"spec":     map[string]interface{}{"tolerations": []interface{}{tpuToleration}},
				},
			},
			getDS: func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
				return &unstructured.Unstructured{
					Object: map[string]interface{}{
						"metadata": map[string]interface{}{"name": name},
						"status":   map[string]interface{}{"desiredNumberScheduled": int64(4), "updatedNumberScheduled": int64(4), "numberReady": int64(3)},
					},
				}, nil
			},
			wantErr:       true,
			wantErrSubstr: "has 3 of 4 pods ready",
		},
		{
			name: "multitier-driver DaemonSet desired=0 on autoscaling pool scaled to zero passes",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "ct6e-standard-4t",
			},
			clusterDesc: gkeCluster{
				NodePools: []gkeJobNodePool{{
					Name:             "tpu-np-0",
					InitialNodeCount: 1,
					Autoscaling:      gkeAutoscaling{Enabled: true, MinNodeCount: 0, MaxNodeCount: 4},
					Config:           gkeNodePoolConfig{MachineType: "ct6e-standard-4t"},
				}},
			},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": "default", "uid": "uid-123"},
					"spec":     map[string]interface{}{"tolerations": []interface{}{tpuToleration}},
				},
			},
			getDS: func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
				return &unstructured.Unstructured{
					Object: map[string]interface{}{
						"metadata": map[string]interface{}{"name": name},
						"status":   map[string]interface{}{"desiredNumberScheduled": int64(0), "numberReady": int64(0)},
					},
				}, nil
			},
			wantErr: false,
		},
		{
			name: "multitier-driver DaemonSet whose status is never populated fails after polling timeout",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "ct6e-standard-4t",
			},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": "default", "uid": "uid-123"},
					"spec":     map[string]interface{}{"tolerations": []interface{}{tpuToleration}},
				},
			},
			getDS: func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
				noStatusCallCount++
				return &unstructured.Unstructured{
					Object: map[string]interface{}{"metadata": map[string]interface{}{"name": name, "generation": int64(1)}},
				}, nil
			},
			checkCalls: func(t *testing.T) {
				if noStatusCallCount < 2 {
					t.Errorf("expected polling while the DaemonSet status is missing, got %d calls", noStatusCallCount)
				}
			},
			wantErr:       true,
			wantErrSubstr: "is still reconciling generation 1 (observedGeneration=0)",
		},
		{
			name: "multitier-driver DaemonSet becomes ready during polling passes",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "ct6e-standard-4t",
			},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{
						"name": "default",
						"uid":  "uid-123",
					},
					"spec": map[string]interface{}{
						"tolerations": []interface{}{tpuToleration},
					},
				},
			},
			getDS: func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
				transientCallCount++
				if transientCallCount == 1 {
					return &unstructured.Unstructured{
						Object: map[string]interface{}{
							"metadata": map[string]interface{}{"name": name},
							"status": map[string]interface{}{
								"desiredNumberScheduled": int64(4),
								"numberReady":            int64(0),
							},
						},
					}, nil
				}
				return readyDaemonSet, nil
			},
			wantErr: false,
		},
		{
			name: "non-NotFound error on DaemonSet Get is retried and returned after the polling timeout",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "ct6e-standard-4t",
			},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{
						"name": "default",
						"uid":  "uid-123",
					},
					"spec": map[string]interface{}{
						"tolerations": []interface{}{tpuToleration},
					},
				},
			},
			getDS: func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
				unauthorizedCallCount++
				return nil, apierrors.NewUnauthorized("token expired")
			},
			checkCalls: func(t *testing.T) {
				if unauthorizedCallCount < 2 {
					t.Errorf("expected the error to be retried, got %d calls", unauthorizedCallCount)
				}
			},
			wantErr:       true,
			wantErrSubstr: "failed to verify MTC driver DaemonSet gke-managed-checkpointing/multitier-driver-uid-123: token expired",
		},
		{
			name: "retryable 503 ServiceUnavailable on DaemonSet Get polls and recovers",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "ct6e-standard-4t",
			},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{
						"name": "default",
						"uid":  "uid-123",
					},
					"spec": map[string]interface{}{
						"tolerations": []interface{}{tpuToleration},
					},
				},
			},
			getDS: func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
				transientAPICallCount++
				if transientAPICallCount == 1 {
					return nil, apierrors.NewServiceUnavailable("apiserver temporarily unavailable")
				}
				return readyDaemonSet, nil
			},
			wantErr: false,
		},
		{
			name: "observedGeneration < generation polls until generation is observed",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "ct6e-standard-4t",
			},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{
						"name": "default",
						"uid":  "uid-123",
					},
					"spec": map[string]interface{}{
						"tolerations": []interface{}{tpuToleration},
					},
				},
			},
			getDS: func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
				obsGenCallCount++
				obsGen := int64(1)
				if obsGenCallCount > 1 {
					obsGen = 2
				}
				return &unstructured.Unstructured{
					Object: map[string]interface{}{
						"metadata": map[string]interface{}{
							"name":       name,
							"generation": int64(2),
						},
						"status": map[string]interface{}{
							"observedGeneration":     obsGen,
							"desiredNumberScheduled": int64(4),
							"numberReady":            int64(4),
							"updatedNumberScheduled": int64(4),
						},
					},
				}, nil
			},
			wantErr: false,
		},
		{
			name: "matching GPU toleration and ready DaemonSet passes",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "a3-highgpu-8g",
			},
			clusterDesc: gkeCluster{NodePools: []gkeJobNodePool{gpuPool}},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{
						"name": "default",
						"uid":  "uid-123",
					},
					"spec": map[string]interface{}{
						"nodeSelector": map[string]interface{}{
							"node.kubernetes.io/instance-type": "a3-highgpu-8g",
						},
						"tolerations": []interface{}{gpuToleration},
					},
				},
			},
			getDS: func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
				return readyDaemonSet, nil
			},
			wantErr: false,
		},
		{
			name: "CheckpointConfiguration pinned to the second node pool with the job's machine type passes",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "ct6e-standard-4t",
			},
			clusterDesc: gkeCluster{
				NodePools: []gkeJobNodePool{
					{Name: "tpu-np-0", Config: gkeNodePoolConfig{MachineType: "ct6e-standard-4t"}},
					{Name: "tpu-np-1", Config: gkeNodePoolConfig{MachineType: "ct6e-standard-4t"}},
				},
			},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": "default", "uid": "uid-123"},
					"spec": map[string]interface{}{
						"nodeSelector": map[string]interface{}{"cloud.google.com/gke-nodepool": "tpu-np-1"},
						"tolerations":  []interface{}{tpuToleration},
					},
				},
			},
			getDS: func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
				return readyDaemonSet, nil
			},
			wantErr: false,
		},
		{
			name: "multi-pool: surfaces missing toleration error from pool matching nodeSelector instead of nodeSelector error from second pool",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "ct6e-standard-4t",
			},
			clusterDesc: gkeCluster{
				NodePools: []gkeJobNodePool{
					{Name: "tpu-np-0", Config: gkeNodePoolConfig{MachineType: "ct6e-standard-4t"}},
					{Name: "tpu-np-1", Config: gkeNodePoolConfig{MachineType: "ct6e-standard-4t"}},
				},
			},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": "default", "uid": "uid-123"},
					"spec": map[string]interface{}{
						"nodeSelector": map[string]interface{}{"cloud.google.com/gke-nodepool": "tpu-np-0"},
					},
				},
			},
			wantErr:       true,
			wantErrSubstr: `missing a toleration for taint "google.com/tpu=present:NoSchedule"`,
		},
		{
			name: "multi-pool: desired=0 fails when covered pool is fixed-size even if uncovered pool scales from zero",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "ct6e-standard-4t",
			},
			clusterDesc: gkeCluster{
				NodePools: []gkeJobNodePool{
					{
						Name:        "tpu-np-0",
						Config:      gkeNodePoolConfig{MachineType: "ct6e-standard-4t"},
						Autoscaling: gkeAutoscaling{Enabled: true, MinNodeCount: 0},
					},
					{
						Name:        "tpu-np-1",
						Config:      gkeNodePoolConfig{MachineType: "ct6e-standard-4t"},
						Autoscaling: gkeAutoscaling{Enabled: false},
					},
				},
			},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": "default", "uid": "uid-123"},
					"spec": map[string]interface{}{
						"nodeSelector": map[string]interface{}{"cloud.google.com/gke-nodepool": "tpu-np-1"},
						"tolerations":  []interface{}{tpuToleration},
					},
				},
			},
			getDS: func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
				return &unstructured.Unstructured{
					Object: map[string]interface{}{
						"metadata": map[string]interface{}{"name": name},
						"status": map[string]interface{}{
							"desiredNumberScheduled": int64(0),
							"numberReady":            int64(0),
						},
					},
				}, nil
			},
			wantErr:       true,
			wantErrSubstr: "has 0 desired pods (desiredNumberScheduled=0)",
		},
		{
			name: "403 Forbidden on DaemonSet Get proceeds with warning",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "ct6e-standard-4t",
			},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{
						"name": "default",
						"uid":  "uid-123",
					},
					"spec": map[string]interface{}{
						"tolerations": []interface{}{tpuToleration},
					},
				},
			},
			getDS: func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
				return nil, apierrors.NewForbidden(schema.GroupResource{Group: "apps", Resource: "daemonsets"}, name, fmt.Errorf("forbidden"))
			},
			wantErr: false,
		},
		{
			name: "updatedNumberScheduled < desiredNumberScheduled fails after timeout",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "ct6e-standard-4t",
			},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{
						"name": "default",
						"uid":  "uid-123",
					},
					"spec": map[string]interface{}{
						"tolerations": []interface{}{tpuToleration},
					},
				},
			},
			getDS: func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
				return &unstructured.Unstructured{
					Object: map[string]interface{}{
						"metadata": map[string]interface{}{"name": name},
						"status": map[string]interface{}{
							"desiredNumberScheduled": int64(4),
							"numberReady":            int64(4),
							"updatedNumberScheduled": int64(2),
						},
					},
				}, nil
			},
			wantErr:       true,
			wantErrSubstr: "has only 2 of 4 pods updated to the latest version; wait for the rollout to finish",
		},
		{
			name: "omitted updatedNumberScheduled (zero value) fails readiness",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "ct6e-standard-4t",
			},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": "default", "uid": "uid-123"},
					"spec":     map[string]interface{}{"tolerations": []interface{}{tpuToleration}},
				},
			},
			getDS: func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
				return &unstructured.Unstructured{
					Object: map[string]interface{}{
						"metadata": map[string]interface{}{"name": name},
						"status": map[string]interface{}{
							"desiredNumberScheduled": int64(4),
							"numberReady":            int64(4),
						},
					},
				}, nil
			},
			wantErr:       true,
			wantErrSubstr: "has only 0 of 4 pods updated to the latest version; wait for the rollout to finish",
		},
		{
			name: "GKE NO_SCHEDULE and NO_EXECUTE node pool taints normalize to Kubernetes toleration effects",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "ct6e-standard-4t",
			},
			clusterDesc: gkeCluster{
				NodePools: []gkeJobNodePool{{
					Name:             "tpu-tainted",
					InitialNodeCount: 1,
					Config: gkeNodePoolConfig{
						MachineType: "ct6e-standard-4t",
						Taints: []gkeTaint{
							{Key: "google.com/tpu", Value: "present", Effect: "NO_SCHEDULE"},
							{Key: "team.io/dedicated", Value: "ml", Effect: "NO_EXECUTE"},
						},
					},
				}},
			},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": "default", "uid": "uid-123"},
					"spec": map[string]interface{}{
						"tolerations": []interface{}{
							tpuToleration,
							map[string]interface{}{"key": "team.io/dedicated", "operator": "Equal", "value": "ml", "effect": "NoExecute"},
						},
					},
				},
			},
			getDS: func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
				return readyDaemonSet, nil
			},
			wantErr: false,
		},
		{
			name: "GKE NO_SCHEDULE node pool taint without matching toleration is rejected",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "ct6e-standard-4t",
			},
			clusterDesc: gkeCluster{
				NodePools: []gkeJobNodePool{{
					Name:             "tpu-tainted",
					InitialNodeCount: 1,
					Config: gkeNodePoolConfig{
						MachineType: "ct6e-standard-4t",
						Taints: []gkeTaint{
							{Key: "google.com/tpu", Value: "present", Effect: "NO_SCHEDULE"},
						},
					},
				}},
			},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": "default", "uid": "uid-123"},
					"spec":     map[string]interface{}{},
				},
			},
			getDS: func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
				return readyDaemonSet, nil
			},
			wantErr:       true,
			wantErrSubstr: "google.com/tpu=present:NoSchedule",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clusterDesc := tt.clusterDesc
			clusterDesc.AddonsConfig = &gkeAddonsConfig{
				HighScaleCheckpointingConfig: &gkeEnabledConfig{Enabled: true},
			}
			orc := newTestOrchestrator(func(o *GKEOrchestrator) {
				o.clusterDesc = clusterDesc
				o.machineCapCache = tt.machineCaps
				o.client.DynClient = newMTCTestDynamicClient(tt.cr, tt.getDS)
				o.client.KubeconfigLoader = k8stest.StaticLoader(clientcmdapi.NewConfig())
			})

			err := orc.validateMTCConfig(tt.job)
			if tt.checkCalls != nil {
				tt.checkCalls(t)
			}
			assertWantErrSubstr(t, err, tt.wantErr, tt.wantErrSubstr)
		})
	}
}

func newMTCTestDynamicClient(
	cr *unstructured.Unstructured,
	getDS func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error),
) dynamic.Interface {
	return &k8stest.MockDynamicClient{
		ListFunc: func(ctx context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
			return &unstructured.UnstructuredList{Items: []unstructured.Unstructured{*cr}}, nil
		},
		GetFunc: func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
			if strings.HasPrefix(name, "multitier-driver") && getDS != nil {
				return getDS(ctx, name, options, subresources...)
			}
			return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "serviceaccounts"}, name)
		},
	}
}

func assertWantErrSubstr(t *testing.T, err error, wantErr bool, wantErrSubstr string) {
	t.Helper()
	if wantErr {
		if err == nil {
			t.Fatalf("expected error containing %q, got nil", wantErrSubstr)
		}
		if !strings.Contains(err.Error(), wantErrSubstr) {
			t.Errorf("expected error containing %q, got: %v", wantErrSubstr, err)
		}
	} else if err != nil {
		t.Errorf("expected no error, got: %v", err)
	}
}

const applyManifestTestJobSet = `apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: ns-apply
spec:
  replicatedJobs:
  - name: main-job
    replicas: 1
    template:
      spec:
        template:
          spec:
            restartPolicy: Never
            containers:
            - name: workload-container
              image: busybox
`

// applyManifestTestJobSetWithPVC is the shape SubmitJob produces for a job with a storage mount: an unnamespaced
// JobSet followed by a PVC document that declares the resolved namespace.
const applyManifestTestJobSetWithPVC = applyManifestTestJobSet + `---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: ns-apply-data
  namespace: team-a
spec:
  accessModes: ["ReadWriteMany"]
  resources:
    requests:
      storage: 5Gi
`

// applyManifest must target the namespace SubmitJob resolved (--gke-namespace or the pinned context's
// namespace) even when the manifest declares none, which is the case for custom templates extracted before
// metadata.namespace was rendered; every read path already uses that namespace.
func TestApplyManifest_AppliesInTargetNamespace(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	manifestPath := filepath.Join(home, ".gcluster", "generated", "ns-apply.yaml")

	cases := []struct {
		name          string
		namespace     string
		manifest      string
		wantAppliedNS []string
	}{
		{
			name:          "resolved namespace",
			namespace:     "team-a",
			manifest:      applyManifestTestJobSet,
			wantAppliedNS: []string{"team-a"},
		},
		{
			name:          "no resolved namespace keeps the context default",
			namespace:     "",
			manifest:      applyManifestTestJobSet,
			wantAppliedNS: []string{"default"},
		},
		{
			// A multi-document manifest is written verbatim and applied sequentially; objects that
			// declare the same namespace as g.namespace succeed and unnamespaced objects adopt it.
			name:          "multi-document manifest with a namespaced PVC",
			namespace:     "team-a",
			manifest:      applyManifestTestJobSetWithPVC,
			wantAppliedNS: []string{"team-a", "team-a"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mockExec := k8stest.NewMockExecutor(nil)
			kc := &k8stest.MockKubeClient{Namespace: "default"}
			orc := newTestGKEOrchestrator(mockExec)
			orc.client.KubeClient = kc
			orc.client.KubeContext = jobSetTestKubeContext
			orc.client.Namespace = tc.namespace
			if err := orc.applyManifest(tc.manifest, "", "ns-apply"); err != nil {
				t.Fatalf("applyManifest() error = %v", err)
			}
			if got := commandsWithPrefix(mockExec, "kubectl apply"); len(got) != 0 {
				t.Errorf("expected 0 kubectl apply subprocesses, got %v", got)
			}
			var gotNS []string
			for _, a := range kc.Applied {
				gotNS = append(gotNS, a.Namespace)
			}
			if !slices.Equal(gotNS, tc.wantAppliedNS) {
				t.Errorf("applied namespaces = %v, want %v", gotNS, tc.wantAppliedNS)
			}
			written, readErr := os.ReadFile(manifestPath)
			if readErr != nil {
				t.Fatalf("generated manifest not written: %v", readErr)
			}
			if string(written) != tc.manifest {
				t.Errorf("generated manifest was altered before apply:\n%s", string(written))
			}
		})
	}
}

func TestApplyManifest_ErrorFormatting(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	cases := []struct {
		name      string
		namespace string
		applyErr  error
		wantErr   []string
	}{
		{
			name:      "apply failure names the namespace and resource",
			namespace: "team-a",
			applyErr:  apierrors.NewForbidden(k8s.JobSetGVR.GroupResource(), "ns-apply", errors.New("jobsets.jobset.x-k8s.io is forbidden")),
			wantErr:   []string{`failed to apply JobSet "ns-apply" in namespace "team-a"`, "jobsets.jobset.x-k8s.io is forbidden"},
		},
		{
			name:      "apply failure without an explicit namespace surfaces fallback namespace and error",
			namespace: "",
			applyErr:  errors.New("connection refused"),
			wantErr:   []string{`failed to apply JobSet "ns-apply" in namespace "default"`, "connection refused"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mockExec := k8stest.NewMockExecutor(nil)
			orc := newTestGKEOrchestrator(mockExec)
			orc.client.KubeClient = &k8stest.MockKubeClient{Namespace: "default", ApplyErr: tc.applyErr}
			orc.client.KubeContext = jobSetTestKubeContext
			orc.client.Namespace = tc.namespace
			err := orc.applyManifest(applyManifestTestJobSet, "", "ns-apply")
			for _, want := range tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("applyManifest() error = %v, want substring %q", err, want)
				}
			}
			if err != nil && strings.HasSuffix(err.Error(), "\n") {
				t.Errorf("error message has a trailing newline: %q", err.Error())
			}
		})
	}
}

type testAddonState int

const (
	testAddonMissing testAddonState = iota
	testAddonInstalled
	testAddonPartial
)

func makeAddonMatrixKubeClient(jsState, kueueState testAddonState) *k8stest.MockKubeClient {
	objs := map[string][]unstructured.Unstructured{
		"namespaces":      {k8stest.NamespaceObject("default")},
		"priorityclasses": {testPriorityClassObject("high")},
	}
	var crds, endpoints, deps []unstructured.Unstructured
	switch jsState {
	case testAddonInstalled:
		crds = append(crds, testCRDObject("jobsets.jobset.x-k8s.io"))
		deps = append(deps, testJobSetDeploymentObject("jobset-controller-manager", "v0.12.0"))
		endpoints = append(endpoints, testEndpointSliceObject("jobset-system", "jobset-webhook-service", true, "10.0.0.2"))
	case testAddonPartial:
		crds = append(crds, testCRDObject("jobsets.jobset.x-k8s.io"))
	case testAddonMissing:
		// Ready post-install endpoints (only read after kubectl apply when CRD was missing).
		endpoints = append(endpoints, testEndpointSliceObject("jobset-system", "jobset-webhook-service", true, "10.0.0.2"))
	}
	switch kueueState {
	case testAddonInstalled:
		crds = append(crds, testCRDObject(k8s.KueueCRDName))
		deps = append(deps, testKueueDeploymentObject("v0.16.0", 1, 1))
		endpoints = append(endpoints, testEndpointSliceObject("kueue-system", "kueue-webhook-service", true, "10.0.0.3"))
	case testAddonPartial:
		crds = append(crds, testCRDObject(k8s.KueueCRDName))
	case testAddonMissing:
		// Ready post-install endpoints (only read after kubectl apply when CRD was missing).
		endpoints = append(endpoints, testEndpointSliceObject("kueue-system", "kueue-webhook-service", true, "10.0.0.3"))
	}
	if len(crds) > 0 {
		objs["customresourcedefinitions"] = crds
	}
	if len(deps) > 0 {
		objs["deployments"] = deps
	}
	if len(endpoints) > 0 {
		objs["endpointslices"] = endpoints
	}
	return &k8stest.MockKubeClient{
		Namespace:    "default",
		Objects:      objs,
		FilterLabels: true,
	}
}

func makeAddonMatrixResponses() map[string][]shell.CommandResult {
	return map[string][]shell.CommandResult{
		"kubectl apply":          slices.Repeat([]shell.CommandResult{{ExitCode: 0, Stdout: "applied"}}, 8),
		"kubectl rollout status": slices.Repeat([]shell.CommandResult{{ExitCode: 0, Stdout: "rolled out"}}, 4),
		"kubectl delete -f":      slices.Repeat([]shell.CommandResult{{ExitCode: 0}}, 4),
	}
}

func makeInstallReadyAddonOrchestrator(t *testing.T, jsState, kueueState testAddonState) (*GKEOrchestrator, *k8stest.MockExecutor) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	mockExec := k8stest.NewMockExecutor(makeAddonMatrixResponses())
	orc := newTestGKEOrchestrator(mockExec)
	orc.client.KubeContext = "test-ctx"
	orc.client.KubeClient = makeAddonMatrixKubeClient(jsState, kueueState)
	const addonBody = "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: addon-system\n"
	addonSum := sha256.Sum256([]byte(addonBody))
	addonDigest := hex.EncodeToString(addonSum[:])
	orc.client.ManifestSHA256 = map[string]string{
		k8s.DefaultJobSetManifestURL: addonDigest,
		k8s.DefaultKueueManifestURL:  addonDigest,
	}
	orc.client.HTTPClient = &k8stest.MockHTTPClient{
		GetFunc: func(string) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(addonBody)),
			}, nil
		},
	}
	return orc, mockExec
}

type addonMatrixCase struct {
	name           string
	computeType    string
	jsState        testAddonState
	kueueState     testAddonState
	interactive    bool
	promptAnswers  []string
	promptEOF      bool
	connected      bool
	airGapped      bool
	dryRun         bool
	wantErr        string
	wantJobSet     bool
	wantKueue      bool
	wantPrompts    int
	wantProbes     int
	wantApplyCount int
}

func runAddonMatrixCase(t *testing.T, tc addonMatrixCase) {
	t.Helper()
	t.Cleanup(func() { shell.SetDefaultAirGapped(false) })
	shell.SetDefaultAirGapped(false)
	orc, mockExec := makeInstallReadyAddonOrchestrator(t, tc.jsState, tc.kueueState)
	probeCalls := 0
	promptCalls := 0
	orc.client.Connectivity = &k8s.ConnectivityChecker{
		Getenv: func(k string) string {
			if k == shell.AirGappedEnvVar && tc.airGapped {
				return "true"
			}
			return ""
		},
		Probe: func(context.Context) bool {
			probeCalls++
			return tc.connected
		},
	}
	orc.client.IsInteractiveFunc = func() bool { return tc.interactive }
	orc.client.PromptLineFunc = func(string) (string, bool) {
		idx := promptCalls
		promptCalls++
		if tc.promptEOF || idx >= len(tc.promptAnswers) {
			return "", false
		}
		return tc.promptAnswers[idx], true
	}

	err := orc.resolveClusterAddons(&orchestrator.JobDefinition{ClusterName: "test-cluster", ComputeType: tc.computeType}, tc.dryRun)
	assertAddonMatrixOutcome(t, tc, orc, mockExec, err, promptCalls, probeCalls)
}

func assertAddonMatrixOutcome(t *testing.T, tc addonMatrixCase, orc *GKEOrchestrator, mockExec *k8stest.MockExecutor, err error, promptCalls, probeCalls int) {
	t.Helper()
	if promptCalls != tc.wantPrompts || probeCalls != tc.wantProbes {
		t.Errorf("promptCalls=%d probeCalls=%d, want (%d, %d)", promptCalls, probeCalls, tc.wantPrompts, tc.wantProbes)
	}
	if tc.wantErr != "" {
		if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Fatalf("resolveClusterAddons() err = %v, want substring %q", err, tc.wantErr)
		}
		if got := len(commandsWithPrefix(mockExec, "kubectl apply")); got != 0 {
			t.Errorf("kubectl apply called %d times on error case, want 0", got)
		}
		if got := len(commandsWithPrefix(mockExec, "kubectl delete")); got != 0 {
			t.Errorf("kubectl delete called %d times on error case, want 0", got)
		}
		return
	}
	if err != nil {
		t.Fatalf("resolveClusterAddons() unexpected err = %v", err)
	}
	if orc.client.JobSetEnabled() != tc.wantJobSet || orc.client.KueueEnabled() != tc.wantKueue {
		t.Errorf("enabled = (jobset=%v, kueue=%v), want (%v, %v)", orc.client.JobSetEnabled(), orc.client.KueueEnabled(), tc.wantJobSet, tc.wantKueue)
	}
	if got := len(commandsWithPrefix(mockExec, "kubectl apply")); got != tc.wantApplyCount {
		t.Errorf("kubectl apply calls = %d, want %d (all calls: %v)", got, tc.wantApplyCount, mockExec.Calls)
	}
}

func TestResolveClusterAddons_PolicyMatrix(t *testing.T) {
	cases := []addonMatrixCase{
		{
			name:    "both_installed_zero_prompts_zero_probes",
			jsState: testAddonInstalled, kueueState: testAddonInstalled,
			interactive: true, connected: true, wantJobSet: true, wantKueue: true,
		},
		{
			name:    "partial_kueue_fails_fast_without_apply",
			jsState: testAddonInstalled, kueueState: testAddonPartial,
			interactive: true, connected: true, wantErr: "Kueue is only partly installed",
		},
		{
			name:    "interactive_connected_gke_both_missing_choice_cancel",
			jsState: testAddonMissing, kueueState: testAddonMissing,
			interactive: true, promptAnswers: []string{"3"}, connected: true,
			wantErr: "canceled by user", wantPrompts: 1, wantProbes: 1,
		},
		{
			name:    "interactive_prompt_eof_on_gke_cancels_fail_closed",
			jsState: testAddonMissing, kueueState: testAddonInstalled,
			interactive: true, promptEOF: true, connected: true,
			wantErr: "canceled by user", wantPrompts: 1, wantProbes: 1,
		},
		{
			name:    "noninteractive_connected_gke_missing_installs_fresh_cluster",
			jsState: testAddonMissing, kueueState: testAddonInstalled,
			interactive: false, connected: true,
			wantJobSet: true, wantKueue: true, wantProbes: 1, wantApplyCount: 1,
		},
		{
			name:    "airgapped_gke_missing_continues_without_probe_or_install",
			jsState: testAddonMissing, kueueState: testAddonMissing,
			interactive: true, connected: true, airGapped: true,
			wantJobSet: false, wantKueue: false, wantProbes: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runAddonMatrixCase(t, tc)
		})
	}
}

// resolveAddonOnlyForTest exercises the production resolveClusterAddons path for single-addon unit tests
// by disabling the companion add-on via env hook and keeping stdin non-interactive.
func resolveAddonOnlyForTest(orc *GKEOrchestrator, disableEnv, clusterName string) error {
	var origGetenv func(string) string
	var origProbe func(context.Context) bool
	if orc.client.Connectivity != nil {
		origGetenv = orc.client.Connectivity.Getenv
		origProbe = orc.client.Connectivity.Probe
	}
	if origProbe == nil {
		origProbe = func(context.Context) bool { return true }
	}
	orc.client.Connectivity = &k8s.ConnectivityChecker{
		Getenv: func(k string) string {
			if k == disableEnv {
				return "1"
			}
			if origGetenv != nil {
				return origGetenv(k)
			}
			return ""
		},
		Probe: origProbe,
	}
	if orc.client.IsInteractiveFunc == nil {
		orc.client.IsInteractiveFunc = func() bool { return false }
	}
	orc.client.Addons = k8s.AddonPlan{}
	return orc.resolveClusterAddons(&orchestrator.JobDefinition{ClusterName: clusterName}, false)
}

func resolveKueueOnlyForTest(orc *GKEOrchestrator, clusterName string) error {
	return resolveAddonOnlyForTest(orc, k8s.DisableJobSetEnvVar, clusterName)
}

func TestResolveClusterAddons_ContinueSkipsDestructiveKueueUpgradeAndProbeRetries(t *testing.T) {
	mockExec := k8stest.NewMockExecutor(nil)
	orc := newTestGKEOrchestrator(mockExec)
	orc.client.KubeClient = &k8stest.MockKubeClient{
		Namespace: "default",
		Objects: map[string][]unstructured.Unstructured{
			"customresourcedefinitions": {testCRDObject(k8s.KueueCRDName)},
			"deployments":               {testKueueDeploymentObject("v0.10.2", 1, 1)},
			"endpointslices":            {testEndpointSliceObject("kueue-system", "kueue-webhook-service", true, "10.0.0.3")},
		},
		FilterLabels: true,
	}
	orc.client.IsInteractiveFunc = func() bool { return true }
	var capturedPrompt string
	orc.client.PromptLineFunc = func(p string) (string, bool) {
		capturedPrompt = p
		return "2", true
	}
	orc.client.Connectivity = &k8s.ConnectivityChecker{
		Getenv: func(string) string { return "" },
		Probe:  func(context.Context) bool { return true },
	}
	origYesNo := shell.PromptYesNo
	t.Cleanup(func() { shell.PromptYesNo = origYesNo })
	shell.PromptYesNo = func(string) bool {
		t.Fatal("destructive Kueue reinstall prompt must not run when user chose [2] Continue")
		return false
	}
	origYesNoDefaultNo := shell.PromptYesNoDefaultNo
	t.Cleanup(func() { shell.PromptYesNoDefaultNo = origYesNoDefaultNo })
	shell.PromptYesNoDefaultNo = func(string) bool {
		t.Fatal("destructive Kueue reinstall prompt must not run when user chose [2] Continue")
		return false
	}
	if err := orc.resolveClusterAddons(&orchestrator.JobDefinition{ClusterName: "gke-clus"}, false); err != nil {
		t.Fatalf("resolveClusterAddons([2] Continue with old Kueue) err = %v", err)
	}
	if !strings.Contains(capturedPrompt, "upgrade Kueue (v0.10.2 ->") || !strings.Contains(capturedPrompt, "keeping Kueue v0.10.2") {
		t.Errorf("prompt must disclose Kueue upgrade in [1]/[2], got:\n%s", capturedPrompt)
	}
	if orc.client.JobSetEnabled() || !orc.client.KueueEnabled() {
		t.Errorf("addons = (jobSet=%v kueue=%v), want (false, true)", orc.client.JobSetEnabled(), orc.client.KueueEnabled())
	}

}

func TestValidateTier3Workload_GKECoSchedulingAndOfflineProbeWarn(t *testing.T) {
	gkeTier3 := newTestOrchestrator(func(o *GKEOrchestrator) {
		o.submissionSession = submissionSession{}
		o.client.Addons = k8s.AddonPlan{Resolved: true, JobSetEnabled: false}
	})
	multiHostJob := orchestrator.JobDefinition{MachineType: "ct6e-standard-4t", Topology: "2x4", NodesPerSlice: 2, NumSlices: 1}
	if err := gkeTier3.validatePostHardwareChecks(gkeTier3.newStorageManager(), &multiHostJob, k8s.JobProfile{IsTPU: true}); err == nil || !strings.Contains(err.Error(), k8s.GKENodePoolLabel) {
		t.Fatalf("validatePostHardwareChecks(multi-host GKE unpinned) err = %v, want nodepool pinning error", err)
	}
	if err := gkeTier3.validateTier3Workload(&multiHostJob, true); err == nil || !strings.Contains(err.Error(), k8s.GKENodePoolLabel) {
		t.Fatalf("validateTier3Workload(multi-host GKE unpinned) err = %v, want nodepool pinning error", err)
	}
	multiHostJob.NodeConstraint = map[string]string{k8s.GKENodePoolLabel: "tpu-np-1|tpu-np-2"}
	if err := gkeTier3.validateTier3Workload(&multiHostJob, true); err == nil || !strings.Contains(err.Error(), k8s.GKENodePoolLabel) {
		t.Fatalf("validateTier3Workload(multi-host GKE pipe-delimited pools) err = %v, want rejection", err)
	}
	multiHostJob.NodeConstraint = map[string]string{k8s.GKENodePoolLabel: "tpu-np-1"}
	if err := gkeTier3.validateTier3Workload(&multiHostJob, true); err != nil {
		t.Fatalf("validateTier3Workload(multi-host GKE pinned) err = %v, want nil", err)
	}

}

func TestResolveClusterAddons_OfflineOutdatedKueueWarnsAndContinues(t *testing.T) {
	mockExec := k8stest.NewMockExecutor(nil)
	orc := newTestGKEOrchestrator(mockExec)
	kc := testHealthyAddonsKubeClient("default")
	kc.Objects["deployments"] = []unstructured.Unstructured{testKueueDeploymentObject("v0.10.2", 1, 1)}
	orc.client.KubeClient = kc
	orc.client.Connectivity = &k8s.ConnectivityChecker{
		Getenv: func(k string) string {
			if k == shell.AirGappedEnvVar {
				return "true"
			}
			return ""
		},
	}
	if err := orc.resolveClusterAddons(&orchestrator.JobDefinition{ClusterName: "gke-clus"}, false); err != nil {
		t.Fatalf("resolveClusterAddons(air-gapped older Kueue) err = %v, want nil", err)
	}
	if len(commandsWithPrefix(mockExec, "kubectl delete")) != 0 || len(commandsWithPrefix(mockExec, "kubectl apply")) != 0 {
		t.Errorf("air-gapped older Kueue must not delete or reinstall: calls=%v", mockExec.Calls)
	}
}

func TestResolveClusterAddons_OutdatedKueueDeclinedBeforeJobSetInstallAndCRDPreserved(t *testing.T) {
	t.Run("declining_outdated_kueue_aborts_before_installing_jobset", func(t *testing.T) {
		origPrompt := shell.PromptYesNo
		t.Cleanup(func() { shell.PromptYesNo = origPrompt })
		shell.PromptYesNo = func(string) bool {
			t.Fatal("expected PromptYesNoDefaultNo, not PromptYesNo, for destructive Kueue reinstall")
			return false
		}
		origPromptNo := shell.PromptYesNoDefaultNo
		t.Cleanup(func() { shell.PromptYesNoDefaultNo = origPromptNo })
		shell.PromptYesNoDefaultNo = func(string) bool { return false }

		mockExec := k8stest.NewMockExecutor(nil)
		orc := newTestGKEOrchestrator(mockExec)
		orc.client.KubeClient = &k8stest.MockKubeClient{
			Namespace: "default",
			Objects: map[string][]unstructured.Unstructured{
				"customresourcedefinitions": {testCRDObject(k8s.KueueCRDName)},
				"deployments":               {testKueueDeploymentObject("v0.10.2", 1, 0)},
			},
		}
		orc.client.IsInteractiveFunc = func() bool { return true }
		orc.client.PromptLineFunc = func(string) (string, bool) { return "1", true }
		orc.client.Connectivity = &k8s.ConnectivityChecker{
			Getenv: func(string) string { return "" },
			Probe:  func(context.Context) bool { return true },
		}
		err := orc.resolveClusterAddons(&orchestrator.JobDefinition{ClusterName: "gke-clus"}, false)
		if err == nil || !strings.Contains(err.Error(), "user declined to re-install Kueue") {
			t.Fatalf("resolveClusterAddons() err = %v, want declined Kueue reinstall", err)
		}
		if len(commandsWithPrefix(mockExec, "kubectl apply")) != 0 {
			t.Errorf("must not install JobSet before outdated Kueue reinstall is confirmed; calls=%v", mockExec.Calls)
		}
	})
}

func TestResolveClusterAddons_NonInteractiveOutdatedKueueFailsFast(t *testing.T) {
	for _, tc := range []struct {
		name           string
		buildKubeState func() *k8stest.MockKubeClient
	}{
		{
			name: "missing_jobset_and_outdated_kueue",
			buildKubeState: func() *k8stest.MockKubeClient {
				return &k8stest.MockKubeClient{
					Namespace: "default",
					Objects: map[string][]unstructured.Unstructured{
						"customresourcedefinitions": {testCRDObject(k8s.KueueCRDName)},
						"deployments":               {testKueueDeploymentObject("v0.10.2", 1, 0)},
					},
				}
			},
		},
		{
			name: "jobset_installed_and_outdated_kueue",
			buildKubeState: func() *k8stest.MockKubeClient {
				kc := testHealthyAddonsKubeClient("default")
				kc.Objects["deployments"] = []unstructured.Unstructured{testKueueDeploymentObject("v0.10.2", 1, 1)}
				return kc
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forbidPromptYesNo(t)
			origPromptNo := shell.PromptYesNoDefaultNo
			t.Cleanup(func() { shell.PromptYesNoDefaultNo = origPromptNo })
			shell.PromptYesNoDefaultNo = func(string) bool {
				t.Fatal("PromptYesNoDefaultNo must not be called in non-interactive mode")
				return false
			}
			mockExec := k8stest.NewMockExecutor(nil)
			orc := newTestGKEOrchestrator(mockExec)
			orc.client.KubeClient = tc.buildKubeState()
			orc.client.IsInteractiveFunc = func() bool { return false }
			orc.client.Connectivity = &k8s.ConnectivityChecker{
				Getenv: func(string) string { return "" },
				Probe:  func(context.Context) bool { return true },
			}
			err := orc.resolveClusterAddons(&orchestrator.JobDefinition{ClusterName: "gke-clus"}, false)
			if err == nil || !strings.Contains(err.Error(), "interactive terminal") || !strings.Contains(err.Error(), k8s.DisableKueueEnvVar+"=1") {
				t.Fatalf("resolveClusterAddons(%s) err = %v, want non-interactive guidance with %s=1", tc.name, err, k8s.DisableKueueEnvVar)
			}
			if len(commandsWithPrefix(mockExec, "kubectl apply")) != 0 || len(commandsWithPrefix(mockExec, "kubectl delete")) != 0 {
				t.Errorf("must not mutate cluster in non-interactive outdated Kueue path; calls=%v", mockExec.Calls)
			}
		})
	}
}

func TestAddonAndTier3EdgeCases(t *testing.T) {
	t.Run("configureClusterEnvironment_unqueued_clears_queue_and_warns", func(t *testing.T) {
		orc := newTestOrchestrator(func(o *GKEOrchestrator) {
			o.client.Namespace = "default"
			o.submissionSession = submissionSession{}
			o.client.Addons = k8s.AddonPlan{Resolved: true, JobSetEnabled: true, KueueEnabled: false}
		})
		job := orchestrator.JobDefinition{KueueQueueName: "team-q"}
		if err := orc.configureClusterEnvironment(&job); err != nil {
			t.Fatalf("configureClusterEnvironment(!kueueEnabled) err = %v", err)
		}
		if job.KueueQueueName != "" {
			t.Errorf("expected KueueQueueName cleared when Kueue is disabled, got %q", job.KueueQueueName)
		}
	})
}

func TestValidateGKETier3Flags_RejectsPathways(t *testing.T) {
	t.Parallel()
	orc := newTestOrchestrator(func(o *GKEOrchestrator) {
		o.client.Addons = k8s.AddonPlan{Resolved: true, JobSetEnabled: false}
	})
	if err := orc.validateGKETier3Flags(&orchestrator.JobDefinition{IsPathwaysJob: true}, false); err == nil || !strings.Contains(err.Error(), "Pathways workloads") {
		t.Errorf("validateGKETier3Flags(IsPathwaysJob) = %v, want Pathways error", err)
	}
	if err := orc.validateGKETier3Flags(&orchestrator.JobDefinition{Pathways: orchestrator.PathwaysJobDefinition{RunSPSWorkload: "sps-1"}}, false); err == nil || !strings.Contains(err.Error(), "Pathways workloads") {
		t.Errorf("validateGKETier3Flags(RunSPSWorkload) = %v, want Pathways error", err)
	}
}

func TestExecuteGKEAddonActions_ResetsGKECachesOnUpgradeFailure(t *testing.T) {
	origPrompt := shell.PromptYesNo
	shell.PromptYesNo = func(string) bool {
		t.Fatal("expected PromptYesNoDefaultNo, not PromptYesNo, for Kueue upgrade")
		return false
	}
	t.Cleanup(func() { shell.PromptYesNo = origPrompt })
	origPromptNo := shell.PromptYesNoDefaultNo
	shell.PromptYesNoDefaultNo = func(string) bool { return false }
	t.Cleanup(func() { shell.PromptYesNoDefaultNo = origPromptNo })

	mockExec := k8stest.NewMockExecutor(makeAddonMatrixResponses())
	orc := newTestGKEOrchestrator(mockExec)
	orc.client.IsInteractiveFunc = func() bool { return true }
	orc.client.KubeClient = &k8stest.MockKubeClient{Namespace: "default"}
	orc.dynamicSlicingCache["tpu7x:2x2x1"] = true
	orc.slicingTopologiesChecked = true

	err := orc.executeGKEAddonActions("gke-clus", k8s.AddonDecision{UpgradeKueue: true})
	if err == nil || !strings.Contains(err.Error(), "user declined") {
		t.Fatalf("executeGKEAddonActions(UpgradeKueue decline) err = %v", err)
	}
	if len(orc.dynamicSlicingCache) != 0 || orc.slicingTopologiesChecked {
		t.Errorf("expected GKE slicing caches reset even when UpgradeKueue fails, got cache=%v checked=%v", orc.dynamicSlicingCache, orc.slicingTopologiesChecked)
	}
}

func TestResolveClusterAddons_GKEVersionSummaryLogs(t *testing.T) {
	t.Setenv(k8s.DisableJobSetEnvVar, "")
	t.Setenv(k8s.DisableKueueEnvVar, "")
	t.Setenv(shell.AirGappedEnvVar, "")

	t.Run("installed_and_idempotent", func(t *testing.T) {
		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
		orc.client.KubeClient = testHealthyAddonsKubeClient("default")
		snap, restore := logging.CaptureForTesting(t)
		defer restore()
		if err := orc.resolveClusterAddons(&orchestrator.JobDefinition{ClusterName: "gke-clus"}, false); err != nil {
			t.Fatalf("resolveClusterAddons(installed) err = %v", err)
		}
		if err := orc.resolveClusterAddons(&orchestrator.JobDefinition{ClusterName: "gke-clus"}, false); err != nil {
			t.Fatalf("second resolveClusterAddons() err = %v", err)
		}
		orc.client.EmitAddonSummary()
		infoOut, _ := snap()
		k8stest.AssertAddonSummaryLines(t, infoOut, "JobSet: v0.12.0 (installed)", "Kueue: v0.16.1 (installed)")
	})

	t.Run("installed_now_via_executeGKEAddonActions", func(t *testing.T) {
		orc, _ := makeInstallReadyAddonOrchestrator(t, testAddonMissing, testAddonMissing)
		orc.client.IsInteractiveFunc = func() bool { return false }
		orc.client.Connectivity = &k8s.ConnectivityChecker{Getenv: func(string) string { return "" }, Probe: func(context.Context) bool { return true }}
		snap, restore := logging.CaptureForTesting(t)
		defer restore()
		if err := orc.resolveClusterAddons(&orchestrator.JobDefinition{ClusterName: "gke-clus"}, false); err != nil {
			t.Fatalf("resolveClusterAddons(installed now) err = %v", err)
		}
		infoOut, _ := snap()
		k8stest.AssertAddonSummaryLines(t, infoOut,
			"JobSet: "+k8s.DefaultJobSetVersion+" (installed now)",
			"Kueue: "+k8s.DefaultKueueVersion+" (installed now)",
		)
	})

	t.Run("upgraded_kueue_via_executeGKEAddonActions", func(t *testing.T) {
		origPromptNo := shell.PromptYesNoDefaultNo
		t.Cleanup(func() { shell.PromptYesNoDefaultNo = origPromptNo })
		shell.PromptYesNoDefaultNo = func(string) bool { return true }

		orc, mockExec := makeInstallReadyAddonOrchestrator(t, testAddonInstalled, testAddonInstalled)
		mockExec.Responses["kubectl delete"] = slices.Repeat([]shell.CommandResult{{ExitCode: 0}}, 6)
		kc := orc.client.KubeClient.(*k8stest.MockKubeClient)
		kc.Objects["deployments"] = []unstructured.Unstructured{
			testJobSetDeploymentObject("jobset-controller-manager", "v0.12.0"),
			testKueueDeploymentObject("v0.13.4", 1, 1),
		}
		orc.client.IsInteractiveFunc = func() bool { return true }
		orc.client.Connectivity = &k8s.ConnectivityChecker{Getenv: func(string) string { return "" }, Probe: func(context.Context) bool { return true }}
		snap, restore := logging.CaptureForTesting(t)
		defer restore()
		if err := orc.resolveClusterAddons(&orchestrator.JobDefinition{ClusterName: "gke-clus"}, false); err != nil {
			t.Fatalf("resolveClusterAddons(upgraded) err = %v", err)
		}
		infoOut, _ := snap()
		k8stest.AssertAddonSummaryLines(t, infoOut,
			"JobSet: v0.12.0 (installed)",
			"Kueue: v0.13.4 -> "+k8s.DefaultKueueVersion+" (upgraded)",
		)
	})

	t.Run("version_unknown_on_403", func(t *testing.T) {
		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
		kc := testHealthyAddonsKubeClient("default")
		delete(kc.Objects, "deployments")
		kc.GetErrs = map[string]error{"deployments": apierrors.NewForbidden(k8s.DeploymentGVR.GroupResource(), "dep", errors.New("denied"))}
		kc.APIGroups = map[string]bool{k8s.KueueAPIGroup: true}
		orc.client.KubeClient = kc
		snap, restore := logging.CaptureForTesting(t)
		defer restore()
		if err := orc.resolveClusterAddons(&orchestrator.JobDefinition{ClusterName: "gke-clus"}, false); err != nil {
			t.Fatalf("resolveClusterAddons(403) err = %v", err)
		}
		infoOut, _ := snap()
		k8stest.AssertAddonSummaryLines(t, infoOut, "JobSet: installed, version unknown", "Kueue: installed, version unknown")
	})

	t.Run("missing_airgapped", func(t *testing.T) {
		t.Setenv(shell.AirGappedEnvVar, "true")
		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
		orc.client.KubeClient = &k8stest.MockKubeClient{Namespace: "default"}
		snap, restore := logging.CaptureForTesting(t)
		defer restore()
		if err := orc.resolveClusterAddons(&orchestrator.JobDefinition{ClusterName: "gke-clus"}, false); err != nil {
			t.Fatalf("resolveClusterAddons(missing airgapped) err = %v", err)
		}
		infoOut, _ := snap()
		k8stest.AssertAddonSummaryLines(t, infoOut, "JobSet: not installed; continuing without JobSet", "Kueue: not installed; continuing without Kueue")
	})

	t.Run("disabled_by_env", func(t *testing.T) {
		t.Setenv(k8s.DisableJobSetEnvVar, "1")
		t.Setenv(k8s.DisableKueueEnvVar, "1")
		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
		snap, restore := logging.CaptureForTesting(t)
		defer restore()
		if err := orc.resolveClusterAddons(&orchestrator.JobDefinition{ClusterName: "gke-clus"}, false); err != nil {
			t.Fatalf("resolveClusterAddons(disabled) err = %v", err)
		}
		infoOut, _ := snap()
		k8stest.AssertAddonSummaryLines(t, infoOut, "JobSet: disabled by GCLUSTER_DISABLE_JOBSET", "Kueue: disabled by GCLUSTER_DISABLE_KUEUE")
	})

	t.Run("declined_upgrade_emits_no_summary", func(t *testing.T) {
		origPromptNo := shell.PromptYesNoDefaultNo
		t.Cleanup(func() { shell.PromptYesNoDefaultNo = origPromptNo })
		shell.PromptYesNoDefaultNo = func(string) bool { return false }

		orc, _ := makeInstallReadyAddonOrchestrator(t, testAddonInstalled, testAddonInstalled)
		kc := orc.client.KubeClient.(*k8stest.MockKubeClient)
		kc.Objects["deployments"] = []unstructured.Unstructured{
			testJobSetDeploymentObject("jobset-controller-manager", "v0.12.0"),
			testKueueDeploymentObject("v0.13.4", 1, 1),
		}
		orc.client.IsInteractiveFunc = func() bool { return true }
		orc.client.Connectivity = &k8s.ConnectivityChecker{Getenv: func(string) string { return "" }, Probe: func(context.Context) bool { return true }}
		snap, restore := logging.CaptureForTesting(t)
		defer restore()
		err := orc.resolveClusterAddons(&orchestrator.JobDefinition{ClusterName: "gke-clus"}, false)
		k8stest.AssertErrContains(t, err, "user declined to re-install Kueue")
		infoOut, _ := snap()
		k8stest.AssertAddonSummaryLines(t, infoOut, "", "")
	})
}

func forbidDryRunPromptsAndNetwork(t *testing.T, orc *GKEOrchestrator) {
	t.Helper()
	orc.client.Connectivity = &k8s.ConnectivityChecker{
		Getenv: os.Getenv,
		Probe: func(context.Context) bool {
			t.Fatal("dry-run must not probe GitHub connectivity")
			return false
		},
	}
	orc.client.PromptLineFunc = func(string) (string, bool) {
		t.Fatal("dry-run must not prompt on stdin")
		return "", false
	}
}

func forbidDryRunShellPrompts(t *testing.T) {
	t.Helper()
	forbidPromptYesNo(t)
	origPromptNo := shell.PromptYesNoDefaultNo
	t.Cleanup(func() { shell.PromptYesNoDefaultNo = origPromptNo })
	shell.PromptYesNoDefaultNo = func(string) bool {
		t.Fatal("dry-run must not call PromptYesNoDefaultNo")
		return false
	}
}

func TestResolveClusterAddons_GKECancelAndMidFlightErrors(t *testing.T) {
	t.Setenv(k8s.DisableJobSetEnvVar, "")
	t.Setenv(k8s.DisableKueueEnvVar, "")
	t.Setenv(shell.AirGappedEnvVar, "")

	t.Run("interactive_cancel_emits_no_summary", func(t *testing.T) {
		orcCancel, _ := makeInstallReadyAddonOrchestrator(t, testAddonMissing, testAddonMissing)
		orcCancel.client.IsInteractiveFunc = func() bool { return true }
		orcCancel.client.PromptLineFunc = func(string) (string, bool) { return "3", true }
		orcCancel.client.Connectivity = &k8s.ConnectivityChecker{Getenv: func(string) string { return "" }, Probe: func(context.Context) bool { return true }}
		snap, restore := logging.CaptureForTesting(t)
		defer restore()
		err := orcCancel.resolveClusterAddons(&orchestrator.JobDefinition{ClusterName: "gke-clus"}, false)
		k8stest.AssertErrContains(t, err, "canceled by user")
		infoOut, _ := snap()
		k8stest.AssertAddonSummaryLines(t, infoOut, "", "")
	})

	t.Run("mid_flight_install_failure_leaves_unresolved_and_emits_no_summary", func(t *testing.T) {
		orcMid, _ := makeInstallReadyAddonOrchestrator(t, testAddonMissing, testAddonMissing)
		orcMid.client.IsInteractiveFunc = func() bool { return false }
		orcMid.client.Connectivity = &k8s.ConnectivityChecker{Getenv: func(string) string { return "" }, Probe: func(context.Context) bool { return true }}
		origGet := orcMid.client.HTTPClient.(*k8stest.MockHTTPClient).GetFunc
		orcMid.client.HTTPClient = &k8stest.MockHTTPClient{GetFunc: func(u string) (*http.Response, error) {
			if u == k8s.DefaultJobSetManifestURL {
				return nil, errors.New("simulated jobset download failure")
			}
			return origGet(u)
		}}
		snap, restore := logging.CaptureForTesting(t)
		defer restore()
		err := orcMid.resolveClusterAddons(&orchestrator.JobDefinition{ClusterName: "gke-clus"}, false)
		k8stest.AssertErrContains(t, err, "simulated jobset download failure")
		if orcMid.client.Addons.Resolved {
			t.Errorf("orcMid.client.Addons.Resolved = true after mid-flight install failure, want false")
		}
		infoOut, _ := snap()
		k8stest.AssertAddonSummaryLines(t, infoOut, "", "")
	})
}

func TestResolveClusterAddons_GKEDryRunAndDynamicSlicing(t *testing.T) {
	t.Setenv(k8s.DisableJobSetEnvVar, "")
	t.Setenv(k8s.DisableKueueEnvVar, "")
	t.Setenv(shell.AirGappedEnvVar, "")
	forbidDryRunShellPrompts(t)

	t.Run("dry_run_would_install_and_interactive_would_upgrade", func(t *testing.T) {
		orcFresh := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
		forbidDryRunPromptsAndNetwork(t, orcFresh)
		orcFresh.client.IsInteractiveFunc = func() bool { return false }
		orcFresh.client.KubeClient = &k8stest.MockKubeClient{Namespace: "default"}
		snap1, restore1 := logging.CaptureForTesting(t)
		err := orcFresh.resolveClusterAddons(&orchestrator.JobDefinition{ClusterName: "gke-clus"}, true)
		info1, _ := snap1()
		restore1()
		if err != nil {
			t.Fatalf("resolveClusterAddons(dry-run fresh) err = %v", err)
		}
		k8stest.AssertAddonSummaryLines(t, info1,
			"JobSet: "+k8s.DefaultJobSetVersion+" (would install)",
			"Kueue: "+k8s.DefaultKueueVersion+" (would install)",
		)
		// Pathways and multi-slice Tier-3 checks must remain enabled when GKE dry-run would auto-install JobSet.
		if err := orcFresh.validateGKETier3Flags(&orchestrator.JobDefinition{IsPathwaysJob: true, NumSlices: 2}, true); err != nil {
			t.Fatalf("validateGKETier3Flags(fresh GKE dry-run) err = %v", err)
		}

		orcOutdated := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
		forbidDryRunPromptsAndNetwork(t, orcOutdated)
		orcOutdated.client.IsInteractiveFunc = func() bool { return true }
		kc := testHealthyAddonsKubeClient("default")
		kc.Objects["deployments"] = []unstructured.Unstructured{
			testJobSetDeploymentObject("jobset-controller-manager", "v0.12.0"),
			testKueueDeploymentObject("v0.13.4", 1, 1),
		}
		orcOutdated.client.KubeClient = kc
		snap2, restore2 := logging.CaptureForTesting(t)
		err = orcOutdated.resolveClusterAddons(&orchestrator.JobDefinition{ClusterName: "gke-clus"}, true)
		info2, _ := snap2()
		restore2()
		if err != nil {
			t.Fatalf("resolveClusterAddons(dry-run outdated) err = %v", err)
		}
		k8stest.AssertAddonSummaryLines(t, info2,
			"JobSet: v0.12.0 (installed)",
			"Kueue: v0.13.4 -> "+k8s.DefaultKueueVersion+" (would upgrade)",
		)
	})

	t.Run("dry_run_dynamic_slicing_suppresses_kueue_mutation_intent", func(t *testing.T) {
		orcMissing := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
		forbidDryRunPromptsAndNetwork(t, orcMissing)
		orcMissing.client.IsInteractiveFunc = func() bool { return true }
		orcMissing.clusterDesc.AddonsConfig = &gkeAddonsConfig{SliceControllerConfig: &gkeEnabledConfig{Enabled: true}}
		orcMissing.client.KubeClient = &k8stest.MockKubeClient{Namespace: "default"}
		snap1, restore1 := logging.CaptureForTesting(t)
		err := orcMissing.resolveClusterAddons(&orchestrator.JobDefinition{ClusterName: "gke-ds"}, true)
		info1, _ := snap1()
		restore1()
		if err != nil {
			t.Fatalf("resolveClusterAddons(ds missing) err = %v", err)
		}
		k8stest.AssertAddonSummaryLines(t, info1,
			"JobSet: "+k8s.DefaultJobSetVersion+" (would install)",
			"Kueue: not installed; continuing without Kueue",
		)
		if !orcMissing.client.JobSetEnabled() || orcMissing.client.KueueEnabled() {
			t.Errorf("ds missing dry-run enabled = (JobSet=%v, Kueue=%v), want (true, false)",
				orcMissing.client.JobSetEnabled(), orcMissing.client.KueueEnabled())
		}

		orcOutdated := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
		forbidDryRunPromptsAndNetwork(t, orcOutdated)
		orcOutdated.client.IsInteractiveFunc = func() bool { return true }
		orcOutdated.clusterDesc.AddonsConfig = &gkeAddonsConfig{SliceControllerConfig: &gkeEnabledConfig{Enabled: true}}
		kc := testHealthyAddonsKubeClient("default")
		kc.Objects["deployments"] = []unstructured.Unstructured{
			testJobSetDeploymentObject("jobset-controller-manager", "v0.12.0"),
			testKueueDeploymentObject("v0.13.4", 1, 1),
		}
		orcOutdated.client.KubeClient = kc
		snap2, restore2 := logging.CaptureForTesting(t)
		err = orcOutdated.resolveClusterAddons(&orchestrator.JobDefinition{ClusterName: "gke-ds"}, true)
		info2, _ := snap2()
		restore2()
		if err != nil {
			t.Fatalf("resolveClusterAddons(ds outdated) err = %v", err)
		}
		k8stest.AssertAddonSummaryLines(t, info2, "JobSet: v0.12.0 (installed)", "Kueue: v0.13.4 (installed)")
	})
}

func runSubmitJobGKEDryRunCase(t *testing.T, clusterName, clusterJSON string) (infoOut, manifest string) {
	t.Helper()
	describeCmd := "gcloud container clusters describe " + clusterName + " --location us-central1-a --project test-proj --format=json"
	getCredsCmd := "gcloud container clusters get-credentials " + clusterName + " --location us-central1-a --project test-proj"
	const describeMTCmd = "gcloud compute machine-types describe g2-standard-48 --zone=us-central1-a --format=json"

	exec := k8stest.NewExactExecutor(map[string][]shell.CommandResult{
		describeCmd:   {{ExitCode: 0, Stdout: clusterJSON}},
		getCredsCmd:   {{ExitCode: 0}},
		describeMTCmd: {{ExitCode: 0, Stdout: `{"guestCpus": 48, "memoryMb": 192000, "accelerators": [{"guestAcceleratorCount": 4, "guestAcceleratorType": "nvidia-l4"}]}`}},
	})
	orc := newTestGKEOrchestrator(exec)
	forbidDryRunPromptsAndNetwork(t, orc)
	orc.client.IsInteractiveFunc = func() bool { return false }
	orc.client.KubeClient = &k8stest.MockKubeClient{Namespace: "default"}
	outPath := filepath.Join(t.TempDir(), "out.yaml")

	if _, err := orc.Initialize(clusterName, "us-central1-a", "test-proj"); err != nil {
		t.Fatalf("Initialize(%s) err = %v", clusterName, err)
	}
	snap, restore := logging.CaptureForTesting(t)
	defer restore()
	err := orc.SubmitJob(orchestrator.JobDefinition{
		WorkloadName:    "dry-run-job",
		ClusterName:     clusterName,
		ClusterLocation: "us-central1-a",
		ProjectID:       "test-proj",
		GKENamespace:    "default",
		ComputeType:     "g2-standard-48",
		ImageName:       "gcr.io/test-proj/app:v1",
		CommandToRun:    "echo hi",
		KueueQueueName:  "my-queue",
		DryRunManifest:  outPath,
	})
	if err != nil {
		t.Fatalf("SubmitJob(%s dry-run) err = %v", clusterName, err)
	}
	if wantCalls := []string{describeCmd, getCredsCmd, describeMTCmd}; !slices.Equal(exec.Calls, wantCalls) {
		t.Errorf("exec.Calls = %v, want %v", exec.Calls, wantCalls)
	}
	infoOut, _ = snap()
	content, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("failed to read %s: %v", outPath, err)
	}
	return infoOut, string(content)
}

func TestSubmitJob_GKEDryRunSummaryAndDynamicSlicing(t *testing.T) {
	t.Setenv(k8s.DisableJobSetEnvVar, "")
	t.Setenv(k8s.DisableKueueEnvVar, "")
	t.Setenv(shell.AirGappedEnvVar, "")
	forbidDryRunShellPrompts(t)

	t.Run("fresh_gke_previews_queued_jobset_and_logs_would_install", func(t *testing.T) {
		clusterJSON := `{"locations":["us-central1-a"],"nodePools":[{"name":"gpu-pool","initialNodeCount":1,"config":{"machineType":"g2-standard-48","accelerators":[{"acceleratorCount":4,"acceleratorType":"nvidia-l4"}]}}]}`
		infoOut, manifest := runSubmitJobGKEDryRunCase(t, "gke-clus", clusterJSON)
		k8stest.AssertAddonSummaryLines(t, infoOut,
			"JobSet: "+k8s.DefaultJobSetVersion+" (would install)",
			"Kueue: "+k8s.DefaultKueueVersion+" (would install)",
		)
		if !strings.Contains(manifest, "kind: JobSet") || !strings.Contains(manifest, "kueue.x-k8s.io/queue-name: my-queue") {
			t.Errorf("fresh GKE dry-run manifest missing queued JobSet:\n%s", manifest)
		}
	})

	t.Run("dynamic_slicing_adapts_manifest_without_kueue", func(t *testing.T) {
		clusterJSON := `{"locations":["us-central1-a"],"addonsConfig":{"sliceControllerConfig":{"enabled":true}},"nodePools":[{"name":"gpu-pool","initialNodeCount":1,"config":{"machineType":"g2-standard-48","accelerators":[{"acceleratorCount":4,"acceleratorType":"nvidia-l4"}]}}]}`
		infoOut, manifest := runSubmitJobGKEDryRunCase(t, "gke-ds", clusterJSON)
		k8stest.AssertAddonSummaryLines(t, infoOut,
			"JobSet: "+k8s.DefaultJobSetVersion+" (would install)",
			"Kueue: not installed; continuing without Kueue",
		)
		if !strings.Contains(manifest, "kind: JobSet") || strings.Contains(manifest, "kueue.x-k8s.io/queue-name") {
			t.Errorf("Dynamic-Slicing dry-run manifest should render unqueued JobSet:\n%s", manifest)
		}
	})

	t.Run("partial_addon_fails_fast_without_summary_or_manifest", func(t *testing.T) {
		clusterJSON := `{"locations":["us-central1-a"],"nodePools":[{"name":"gpu-pool","initialNodeCount":1,"config":{"machineType":"g2-standard-48","accelerators":[{"acceleratorCount":4,"acceleratorType":"nvidia-l4"}]}}]}`
		describeCmd := "gcloud container clusters describe gke-partial --location us-central1-a --project test-proj --format=json"
		getCredsCmd := "gcloud container clusters get-credentials gke-partial --location us-central1-a --project test-proj"
		exec := k8stest.NewExactExecutor(map[string][]shell.CommandResult{
			describeCmd: {{ExitCode: 0, Stdout: clusterJSON}},
			getCredsCmd: {{ExitCode: 0}},
		})
		orc := newTestGKEOrchestrator(exec)
		forbidDryRunPromptsAndNetwork(t, orc)
		orc.client.IsInteractiveFunc = func() bool { return false }
		orc.client.KubeClient = makeAddonMatrixKubeClient(testAddonInstalled, testAddonPartial)
		outPath := filepath.Join(t.TempDir(), "out.yaml")

		if _, err := orc.Initialize("gke-partial", "us-central1-a", "test-proj"); err != nil {
			t.Fatalf("Initialize(gke-partial) err = %v", err)
		}
		snap, restore := logging.CaptureForTesting(t)
		defer restore()
		err := orc.SubmitJob(orchestrator.JobDefinition{
			WorkloadName:    "dry-run-job",
			ClusterName:     "gke-partial",
			ClusterLocation: "us-central1-a",
			ProjectID:       "test-proj",
			GKENamespace:    "default",
			ComputeType:     "g2-standard-48",
			ImageName:       "gcr.io/test-proj/app:v1",
			CommandToRun:    "echo hi",
			DryRunManifest:  outPath,
		})
		k8stest.AssertErrContains(t, err, "Kueue is only partly installed")
		if wantCalls := []string{describeCmd, getCredsCmd}; !slices.Equal(exec.Calls, wantCalls) {
			t.Errorf("exec.Calls = %v, want %v", exec.Calls, wantCalls)
		}
		infoOut, _ := snap()
		k8stest.AssertAddonSummaryLines(t, infoOut, "", "")
		if _, statErr := os.Stat(outPath); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("os.Stat(%s) err = %v, want ErrNotExist on partial add-on failure", outPath, statErr)
		}
	})
}
