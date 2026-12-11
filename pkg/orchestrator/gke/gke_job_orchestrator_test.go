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
	"testing"
	"time"

	"hpc-toolkit/pkg/config"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/internal/k8stest"
	"hpc-toolkit/pkg/orchestrator/k8s"
	"hpc-toolkit/pkg/shell"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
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

// newTestOrchestrator builds a bare orchestrator for the given orchestrator type ("" leaves it unset, as for
// programmatic callers) and applies setup to install test fixtures.
func newTestOrchestrator(mode orchestrator.Type, setup ...func(*GKEOrchestrator)) *GKEOrchestrator {
	g := &GKEOrchestrator{
		client: k8s.NewClient(resolveGKEContext),
	}
	g.client.Executor = nil
	setTestMode(g, mode)
	for _, s := range setup {
		s(g)
	}
	return g
}

// setTestMode switches an existing test orchestrator to the mode, ContextResolver, and Guidance installed
// by the detection factory for the given orchestrator type.
func setTestMode(g *GKEOrchestrator, mode orchestrator.Type) {
	g.mode = mode
	if mode == orchestrator.TypeK8s {
		g.client.ContextResolver = nil
		g.client.Guidance = k8s.Guidance{}
		g.client.SkipTPUSliceProbe = false
	} else {
		g.client.ContextResolver = resolveGKEContext
		g.client.Guidance = gkeGuidance()
		g.client.SkipTPUSliceProbe = true
	}
}

func newTestGKEOrchestrator(executor k8s.Executor) *GKEOrchestrator {
	return newTestOrchestrator("", func(o *GKEOrchestrator) {
		o.client.Executor = executor
		o.client.KubeClient = &k8stest.MockKubeClient{Namespace: "default"}
		o.machineTypeClient = &MockMachineTypeClient{Executor: executor}
		o.machineCapCache = make(map[string]MachineTypeCap)
		o.submissionSession = newSubmissionSession()
		// Never read the developer's real kubeconfig in unit tests.
		o.client.KubeconfigLoader = func() (*clientcmdapi.Config, error) { return clientcmdapi.NewConfig(), nil }
		o.preflightClient = &fakePreflightClient{}
		o.clusterDescriber = gcloudFallbackClusterDescriber{}
		o.resourcePolicyDescriber = gcloudFallbackResourcePolicyDescriber{}
		o.client.ContextProber = func(string) (k8s.ProbeOutcome, string) { return k8s.ProbeOK, "" }
	})
}

func managedStorageObject(kind, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"kind": kind,
		"metadata": map[string]interface{}{
			"name": name,
			"labels": map[string]interface{}{
				k8s.ManagedByLabel:                 k8s.ManagedByValue,
				"gcluster.google.com/storage-type": "gcsfuse",
			},
		},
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
func testHealthyAddonsKubeClient(ns string) *k8stest.MockKubeClient {
	if ns == "" {
		ns = "default"
	}
	return &k8stest.MockKubeClient{
		Namespace: ns,
		Objects: map[string][]unstructured.Unstructured{
			"namespaces": {k8stest.NamespaceObject(ns)},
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
			mockExec := k8stest.NewMockExecutor(mockResponses)
			orc := newTestGKEOrchestrator(mockExec)
			orc.projectID = "mock-project"
			orc.client.KubeClient = &k8stest.MockKubeClient{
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
				var opts k8s.ManifestOptions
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
	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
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
	mockExec := k8stest.NewMockExecutor(mockResponses)
	orc := newTestGKEOrchestrator(mockExec)
	orc.projectID = "mock-project"
	orc.clusterDesc.NodePools = []gkeJobNodePool{
		{Config: gkeNodePoolConfig{MachineType: "nvidia-l4"}},
	}
	opts := k8s.ManifestOptions{
		WorkloadName:    "test-workload",
		FullImageName:   "test-image:latest",
		CommandToRun:    `python -c "print('hello')"` + " && echo \"world\"",
		ComputeType:     "nvidia-l4",
		MachineType:     "nvidia-l4",
		ClusterLocation: "us-central1-a",
	}

	manifest, err := orc.GenerateGKEManifest(opts, k8s.JobProfile{})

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
			mockExecutor := &k8stest.MockExecutor{Responses: tt.mockResponses, CallCount: make(map[string]int)}
			mockKube := &k8stest.MockKubeClient{
				Namespace:          tt.mockNamespace,
				Workloads:          tt.mockWorkloads,
				WorkloadsResponses: tt.mockWorkloadsResponses,
			}
			orc := newTestGKEOrchestrator(mockExecutor)
			orc.client.KubeClient = mockKube
			orc.client.DynClient = &k8stest.MockDynamicClient{} // Avoid loading real kubeconfig

			err := orc.client.AwaitCompletion(workloadName, clusterName, clusterLocation, projectID, "1h", true)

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
			mockExecutor := k8stest.NewMockExecutor(tt.mockResponses)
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
	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(mockResponses))
	orc.clusterDesc.NodePools = []gkeJobNodePool{
		{Config: gkeNodePoolConfig{MachineType: "nvidia-l4"}},
	}
	opts := k8s.ManifestOptions{
		WorkloadName:    "test-workload",
		FullImageName:   "test-image:latest",
		CommandToRun:    "python app.py",
		ComputeType:     "nvidia-l4",
		MachineType:     "nvidia-l4",
		ClusterLocation: "us-central1-a",
		Verbose:         true,
	}

	manifest, err := orc.GenerateGKEManifest(opts, k8s.JobProfile{})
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
	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(mockResponses))
	orc.clusterDesc.NodePools = []gkeJobNodePool{
		{Config: gkeNodePoolConfig{MachineType: "tpu-v6e-slice"}},
	}
	opts := k8s.ManifestOptions{
		WorkloadName:    "test-workload",
		FullImageName:   "test-image:latest",
		CommandToRun:    "python app.py",
		ComputeType:     "tpu-v6e-slice",
		MachineType:     "tpu-v6e-slice",
		ClusterLocation: "us-central1-a",
		Verbose:         true,
	}

	manifest, err := orc.GenerateGKEManifest(opts, k8s.JobProfile{})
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
			gotStatus, gotCompletionTime := k8s.ParseJobStatus(tt.obj)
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

	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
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

	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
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

	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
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
	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(mockResponses))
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

	mockExec := k8stest.NewMockExecutor(mockResponses)
	orc := newTestGKEOrchestrator(mockExec)
	orc.projectID = "mock-project"
	orc.client.KubeClient = &k8stest.MockKubeClient{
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

	mockExec := k8stest.NewMockExecutor(mockResponses)
	orc := newTestGKEOrchestrator(mockExec)
	orc.projectID = "mock-project"
	orc.client.KubeClient = &k8stest.MockKubeClient{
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

	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(mockResponses))
	orc.projectID = "mock-project"
	orc.client.KubeClient = &k8stest.MockKubeClient{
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

	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(mockResponses))
	orc.projectID = "mock-project"
	orc.client.KubeClient = &k8stest.MockKubeClient{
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

	mockExec := k8stest.NewMockExecutor(mockResponses)
	orc := newTestGKEOrchestrator(mockExec)
	orc.projectID = "mock-project"
	orc.client.KubeClient = &k8stest.MockKubeClient{Namespace: "default"}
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

	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(mockResponses))
	orc.projectID = "mock-project"
	// PROVISION_ONLY node pool is present, but Kueue has no accelerator.gke.io/slice AdmissionCheck.
	orc.client.KubeClient = &k8stest.MockKubeClient{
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

	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(mockResponses))
	orc.projectID = "mock-project"
	orc.clusterDesc.NodePools = []gkeJobNodePool{
		{
			Name:   "tpu-1t-pool",
			Config: gkeNodePoolConfig{MachineType: "tpu7x-standard-1t"},
		},
	}
	orc.client.KubeClient = &k8stest.MockKubeClient{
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

	mockExec := k8stest.NewMockExecutor(mockResponses)
	orc := newTestGKEOrchestrator(mockExec)
	orc.projectID = "mock-project"
	orc.client.KubeClient = &k8stest.MockKubeClient{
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
	mockExec := k8stest.NewMockExecutor(mockResponses)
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

			mockExec := k8stest.NewMockExecutor(mockResponses)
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
	orc.client.Executor = k8stest.NewMockExecutor(mockResponses)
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
	orc.client.Executor = k8stest.NewMockExecutor(mockResponses)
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
	oldInterval := k8s.LogsRetryInterval
	k8s.LogsRetryInterval = time.Millisecond
	defer func() { k8s.LogsRetryInterval = oldInterval }()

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

			mockExec := k8stest.NewMockExecutor(getJobLogsMocks(tc.podCount, tc.containersPerPod, tc.mockJobSet, tc.expectedCmdLogsKey, logsOut))
			orc := newTestGKEOrchestrator(mockExec)
			orc.client.KubeClient = &k8stest.MockKubeClient{Namespace: "default"}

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
			mockExec.AssertAllKubectlPinned(t, "gke_test-project_us-central1-a_test-cluster")

			if tc.follow {
				if len(mockExec.StreamCalls) != 1 || mockExec.StreamCalls[0] != tc.expectedCmdLogsKey {
					t.Errorf("streamed %q, want [%q]", mockExec.StreamCalls, tc.expectedCmdLogsKey)
				}
				return
			}

			if logs != wantLogs {
				t.Errorf("expected logs %q, got %q", wantLogs, logs)
			}

			if mockExec.CallCount[tc.expectedCmdLogsKey] != 1 {
				t.Errorf("expected command %q to be called exactly once, call count: %d", tc.expectedCmdLogsKey, mockExec.CallCount[tc.expectedCmdLogsKey])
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
		"kubectl get pods -n default -l jobset.sigs.k8s.io/jobset-name=test-job -o jsonpath=" + `{range .items[*]}{.spec.initContainers[*].name}{" "}{.spec.containers[*].name}{" "}{.spec.ephemeralContainers[*].name}{"\n"}{end}`: {
			{ExitCode: 0, Stdout: podList},
		},
		"kubectl get jobsets.jobset.x-k8s.io test-job -n default -o jsonpath=" + `{.status.terminalState}{"\t"}{.status.conditions[?(@.type=="Suspended")].status}{"\t"}{.spec.replicatedJobs[0].name}{"\n"}{range .spec.replicatedJobs[*]}{.replicas}{" "}{.template.spec.parallelism}{"\t"}{.template.spec.template.spec.initContainers[*].name}{" "}{.template.spec.template.spec.containers[*].name}{"\n"}{end}`: {jobSet},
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
			mockExec := k8stest.NewMockExecutor(nil)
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
			if len(mockExec.Calls) != 0 || len(mockExec.StreamCalls) != 0 {
				t.Errorf("SubmitJob() ran commands before rejecting the mount: %v %v", mockExec.Calls, mockExec.StreamCalls)
			}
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
		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(mockResponses))
		kc := testHealthyAddonsKubeClient("default")
		kc.Objects["clusterqueues"] = []unstructured.Unstructured{testClusterQueueObject("cluster-queue", "cpu", "memory")}
		kc.Objects["localqueues"] = []unstructured.Unstructured{testLocalQueueObject("default", "multislice-queue", "cluster-queue")}
		orc.client.KubeClient = kc
		orc.client.DynClient = &k8stest.MockDynamicClient{
			ListFunc: func(ctx context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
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
			mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{})
			orc := newTestGKEOrchestrator(mockExec)
			err := orc.SubmitJob(tt.job)
			if err == nil {
				t.Fatalf("SubmitJob() expected error containing %q, got nil", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("SubmitJob() error = %v, want substring %q", err, tt.wantErr)
			}
			if len(mockExec.Calls) > 0 {
				t.Errorf("SubmitJob() executed external commands before failing fast: %v", mockExec.Calls)
			}
		})
	}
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
			mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{})
			orc := newTestGKEOrchestrator(mockExec)
			err := orc.SubmitJob(tc.job)
			if err == nil {
				t.Fatal("SubmitJob() succeeded against an empty mock executor, want error")
			}
			if tc.wantPastLocal {
				if len(mockExec.Calls) == 0 {
					t.Fatalf("SubmitJob() failed before reaching any external command: %v", err)
				}
				return
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("got err = %v, want substring %q", err, tc.wantErr)
			}
			if len(mockExec.Calls) > 0 {
				t.Errorf("SubmitJob() executed external commands before local fast-fail: %v", mockExec.Calls)
			}
		})
	}

	t.Run("rejects telemetry sidecar on GPU before Crane image build", func(t *testing.T) {
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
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
		orc.client.KubeClient = testHealthyAddonsKubeClient("default")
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
	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"gcloud container clusters describe": {
			{ExitCode: 0, Stdout: `{"locations":["us-central1-a"],"nodePools":[{"name":"tpu-pool","initialNodeCount":2,"config":{"machineType":"ct6e-standard-4t"}}]}`},
		},
		"gcloud container clusters get-credentials": {{ExitCode: 0}},
		"gcloud compute machine-types list":         {{ExitCode: 0, Stdout: `[{"name":"ct6e-standard-4t"}]`}},
		"gcloud compute machine-types describe":     {{ExitCode: 0, Stdout: tpuCap}, {ExitCode: 0, Stdout: tpuCap}, {ExitCode: 0, Stdout: tpuCap}},
		k8stest.NFSCanICmd:                          {{ExitCode: 0, Stdout: "yes\n"}, {ExitCode: 0, Stdout: "yes\n"}},
	})
	orc := newTestGKEOrchestrator(mockExec)
	kc := testHealthyAddonsKubeClient("default")
	kc.Objects["localqueues"] = []unstructured.Unstructured{testLocalQueueObject("default", "lq-default", "cq-default")}
	kc.Objects["nodes"] = []unstructured.Unstructured{testTPUNodeObject("tpu-node-0", "tpu-v6e-slice", "2x4")}
	kc.Objects["persistentvolumeclaims"] = []unstructured.Unstructured{
		k8stest.UnstructuredFromJSON(t, `{"metadata":{"name":"stale","namespace":"default"},"spec":{"volumeName":"old-pv","accessModes":["ReadWriteMany"]},"status":{"accessModes":["ReadWriteMany"]}}`),
		k8stest.UnstructuredFromJSON(t, `{"metadata":{"name":"train-pvc","namespace":"default"},"spec":{"volumeName":"pv-rwo","accessModes":["ReadWriteOnce"]},"status":{"accessModes":["ReadWriteOnce"]}}`),
	}
	orc.client.KubeClient = kc
	// Seed both per-submit storage caches (inspectedPVCs and nfsAuthChecked) through the public API.
	if err := orc.newStorageManager().ValidateClusterMounts(orchestrator.JobDefinition{
		GKENamespace: "default",
		RawMounts:    []string{"stale;/stale", "nfs://10.0.0.1/export;/nfs"},
	}); err != nil {
		t.Fatalf("seed ValidateClusterMounts() error = %v", err)
	}
	if _, ok := orc.newStorageManager().InspectedPVC("default", "stale"); !ok {
		t.Fatalf("seed ValidateClusterMounts() did not populate inspectedPVCs[default/stale]")
	}
	if mockExec.CallCount[k8stest.NFSCanICmd] != 1 {
		t.Fatalf("seed ValidateClusterMounts() NFS can-i calls = %d, want 1", mockExec.CallCount[k8stest.NFSCanICmd])
	}
	var dynListCalls int
	orc.client.DynClient = &k8stest.MockDynamicClient{
		ListFunc: func(_ context.Context, _ metav1.ListOptions) (*unstructured.UnstructuredList, error) {
			dynListCalls++
			return &unstructured.UnstructuredList{}, nil
		},
	}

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
	if orc.client.Namespace != "default" {
		t.Errorf("SubmitJob() stored untrimmed namespace %q, want %q", orc.client.Namespace, "default")
	}
	if dynListCalls != 0 {
		t.Errorf("pinTelemetryAndValidate called dynamic List %d times before ValidateClusterMounts failed", dynListCalls)
	}
	if _, ok := orc.newStorageManager().InspectedPVC("default", "stale"); ok {
		t.Errorf("SubmitJob() did not clear stale inspectedPVCs entry")
	}
	if got, _ := orc.newStorageManager().InspectedPVC("default", "train-pvc"); got.VolumeName != "pv-rwo" {
		t.Errorf("inspectedPVCs[default/train-pvc].volumeName = %q, want pv-rwo", got)
	}
	// ProcessMounts skips auth can-i only when nfsAuthChecked is still true; a fresh check proves SubmitJob reset it.
	if _, _, nfsErr := orc.newStorageManager().ProcessMounts([]string{"nfs://10.0.0.1/export;/nfs"}, orchestrator.JobDefinition{GKENamespace: "default"}); nfsErr != nil {
		t.Fatalf("post-SubmitJob ProcessMounts(nfs://) error = %v", nfsErr)
	}
	if mockExec.CallCount[k8stest.NFSCanICmd] != 2 {
		t.Errorf("SubmitJob() did not reset nfsAuthChecked (can-i calls = %d, want 2)", mockExec.CallCount[k8stest.NFSCanICmd])
	}
}

func TestSubmitJob_TPUTelemetryNodeCachePinning(t *testing.T) {
	newTPUSubmitOrc := func(t *testing.T, kc *k8stest.MockKubeClient) *GKEOrchestrator {
		t.Helper()
		setupMockMachineConfig(t)
		t.Setenv("GCLUSTER_TELEMETRY_IMAGE", "")
		tpuCap := `{"guestCpus": 112, "memoryMb": 196608, "accelerators": [{"guestAcceleratorCount": 4, "guestAcceleratorType": "tpu-v6e-slice"}]}`
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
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
		orc.client.KubeClient = kc
		return orc
	}

	t.Run("rejects missing TPU node collector cache before Crane image build", func(t *testing.T) {
		orc := newTPUSubmitOrc(t, &k8stest.MockKubeClient{Namespace: "default"})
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
		kc := &k8stest.MockKubeClient{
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
	k8s.KubeClient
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
		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
		orc.client.KubeClient = &recordingNamespaceKubeClient{t: t, forbidCalls: true}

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
		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
		orc.client.Namespace = "unchanged-orch-ns"
		orc.client.KubeClient = &recordingNamespaceKubeClient{t: t, forbidCalls: true}

		got, err := orc.BuildContainerImage(orchestrator.JobDefinition{
			WorkloadName:   "train-v5p",
			GKENamespace:   "explicit-flag-ns",
			BaseImage:      "10.128.0.68:5000/ml/jax:v5p",
			DryRunManifest: "/tmp/dry-run.yaml",
		})
		if err != nil || !strings.HasPrefix(got, "10.128.0.68:5000/library/gcluster/explicit-flag-ns/train-v5p:") {
			t.Fatalf("BuildContainerImage(explicit GKENamespace) = (%q, %v)", got, err)
		}
		if orc.client.Namespace != "unchanged-orch-ns" {
			t.Fatalf("BuildContainerImage mutated orc.namespace = %q, want unchanged-orch-ns", orc.client.Namespace)
		}
	})

	t.Run("dry-run falls back to default offline while live build fails fast on broken kubeconfig", func(t *testing.T) {
		t.Setenv("GCLUSTER_IMAGE_REPO", "")
		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
		spy := &recordingNamespaceKubeClient{t: t, ns: "ctx-ns"}
		orc.client.KubeClient = spy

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

	orcDryOffline := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	orcDryOffline.client.KubeClient = &recordingNamespaceKubeClient{t: t, err: fmt.Errorf("no kubeconfig")}
	got, err := orcDryOffline.BuildContainerImage(orchestrator.JobDefinition{
		WorkloadName:   "train-v5p",
		BaseImage:      "10.128.0.68:5000/ml/jax:v5p",
		DryRunManifest: "/tmp/dry-run.yaml",
	})
	if err != nil || !strings.HasPrefix(got, "10.128.0.68:5000/library/gcluster/default/train-v5p:") {
		t.Fatalf("BuildContainerImage(dry-run offline fallback) = (%q, %v), want default namespace URI", got, err)
	}

	orcLiveBroken := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	orcLiveBroken.client.KubeClient = &recordingNamespaceKubeClient{t: t, err: fmt.Errorf("broken kubeconfig")}
	_, err = orcLiveBroken.BuildContainerImage(orchestrator.JobDefinition{
		WorkloadName: "train-v5p",
		BaseImage:    "10.128.0.68:5000/ml/jax:v5p",
		BuildContext: t.TempDir(),
	})
	if err == nil || !strings.Contains(err.Error(), "broken kubeconfig") {
		t.Fatalf("expected live Crane build to fail fast on broken kubeconfig, got: %v", err)
	}
}

func makeTPUSliceK8sSubmitOrchestrator(t *testing.T, disableJobSet bool) (*GKEOrchestrator, *k8stest.MockExecutor) {
	t.Helper()
	t.Cleanup(func() { shell.SetDefaultAirGapped(false) })
	responses := map[string][]shell.CommandResult{
		"kubectl get --raw /apis/" + k8s.TPUSliceAPIGroupVersion: {{ExitCode: 0, Stdout: "{}"}},
	}
	mockExec := k8stest.NewMockExecutor(responses)
	orc := newTestGKEOrchestrator(mockExec)
	setTestMode(orc, orchestrator.TypeK8s)
	orc.client.KubeContext = "tpu-slice-ctx"
	orc.client.KubeCluster = "tpu-slice-cluster"
	orc.client.Connectivity = &k8s.ConnectivityChecker{
		Getenv: func(k string) string {
			if disableJobSet && k == k8s.DisableJobSetEnvVar {
				return "1"
			}
			return ""
		},
	}
	orc.client.KubeClient = &k8stest.MockKubeClient{
		Namespace: "ml-ns",
		Objects: map[string][]unstructured.Unstructured{
			"namespaces":                {k8stest.NamespaceObject("ml-ns")},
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
		assertZeroGCloudOrKueueSlicingCalls(t, mockExec.Calls)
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
		assertZeroGCloudOrKueueSlicingCalls(t, mockExec.Calls)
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
		assertZeroGCloudOrKueueSlicingCalls(t, mockExec.Calls)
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
	docs, err := k8s.SplitYAMLDocuments(string(raw))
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
	docs, err := k8s.SplitYAMLDocuments(string(raw))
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
	newExplicitOrc := func() (*GKEOrchestrator, *k8stest.MockExecutor) {
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get --raw /apis/" + k8s.TPUSliceAPIGroupVersion: {{ExitCode: 0, Stdout: "{}"}},
		})
		orc := newTestGKEOrchestrator(mockExec)
		setTestMode(orc, orchestrator.TypeK8s)
		orc.client.KubeContext = "explicit-ctx"
		orc.client.KubeCluster = "explicit-cluster"
		orc.client.KubeClient = &k8stest.MockKubeClient{
			Namespace: "ml-ns",
			Objects: map[string][]unstructured.Unstructured{
				"namespaces":                {k8stest.NamespaceObject("ml-ns")},
				"customresourcedefinitions": {testCRDObject("jobsets.jobset.x-k8s.io")},
				"endpointslices":            {testEndpointSliceObject("jobset-system", "jobset-webhook-service", true, "10.0.0.2")},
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
		assertZeroGCloudOrKueueSlicingCalls(t, mockExec.Calls)
		for _, call := range mockExec.Calls {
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

func TestListJobs_FallbackAnd403Propagation(t *testing.T) {
	noMatchErr := errors.New("the server could not find the requested resource")
	forbiddenErr := apierrors.NewForbidden(k8s.JobSetGVR.GroupResource(), "jobsets", errors.New("denied"))

	standaloneJob := unstructured.Unstructured{Object: map[string]interface{}{
		"metadata": map[string]interface{}{
			"name":              "tier3-job",
			"creationTimestamp": "2026-10-01T00:00:00Z",
			"labels":            map[string]interface{}{k8s.WorkloadLabel: "tier3-job"},
		},
		"status": map[string]interface{}{"active": int64(1)},
	}}
	childJob := unstructured.Unstructured{Object: map[string]interface{}{
		"metadata": map[string]interface{}{
			"name":              "js-child",
			"creationTimestamp": "2026-10-01T00:00:00Z",
			"labels":            map[string]interface{}{k8s.WorkloadLabel: "parent-js", "jobset.sigs.k8s.io/jobset-name": "parent-js"},
		},
		"status": map[string]interface{}{"active": int64(1)},
	}}

	t.Run("NoMatch_falls_back_to_standalone_batch_jobs_and_skips_jobset_children", func(t *testing.T) {
		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
		setTestMode(orc, orchestrator.TypeK8s)
		orc.client.KubeContext = "k8s-ctx"
		orc.client.DynClient = &k8stest.VersionTrackingDynamicClient{}
		orc.client.KubeClient = &k8stest.MockKubeClient{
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
		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
		setTestMode(orc, orchestrator.TypeK8s)
		orc.client.KubeContext = "k8s-ctx"
		orc.client.DynClient = &k8stest.VersionTrackingDynamicClient{}
		orc.client.KubeClient = &k8stest.MockKubeClient{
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
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get pods -n default -l jobset.sigs.k8s.io/jobset-name=tier3-job":                                      {{ExitCode: 0, Stdout: ""}},
			"kubectl get jobsets.jobset.x-k8s.io tier3-job -n default":                                                     {{ExitCode: 1, Stderr: `error: the server doesn't have a resource type "jobsets"`}},
			"kubectl get job tier3-job -n default -o json":                                                                 {{ExitCode: 0, Stdout: jobJSON}},
			"kubectl get pods -n default -l gcluster.google.com/workload=tier3-job,batch.kubernetes.io/job-name=tier3-job": {{ExitCode: 0, Stdout: "workload-container\nworkload-container\n"}},
			"kubectl logs -n default -l gcluster.google.com/workload=tier3-job,batch.kubernetes.io/job-name=tier3-job,batch.kubernetes.io/job-completion-index=0 --max-log-requests=10 --tail=-1": {{ExitCode: 0, Stdout: "rank-0 batch logs"}},
		})
		orc := newTestGKEOrchestrator(mockExec)
		setTestMode(orc, orchestrator.TypeK8s)
		orc.client.KubeContext = "k8s-ctx"
		out, err := orc.GetJobLogs("tier3-job", orchestrator.LogsOptions{GKENamespace: "default", MainOnly: &mainOnlyTrue})
		if err != nil || out != "rank-0 batch logs" {
			t.Fatalf("GetJobLogs(batch fallback) = (%q, %v), want (\"rank-0 batch logs\", nil)", out, err)
		}
	})

	t.Run("403_on_jobset_propagates_without_batch_job_fallback", func(t *testing.T) {
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get pods -n default -l jobset.sigs.k8s.io/jobset-name=tier3-job": {{ExitCode: 0, Stdout: ""}},
			"kubectl get jobsets.jobset.x-k8s.io tier3-job -n default":                {{ExitCode: 1, Stderr: `Error from server (Forbidden): jobsets.jobset.x-k8s.io "tier3-job" is forbidden`}},
		})
		orc := newTestGKEOrchestrator(mockExec)
		setTestMode(orc, orchestrator.TypeK8s)
		orc.client.KubeContext = "k8s-ctx"
		_, err := orc.GetJobLogs("tier3-job", orchestrator.LogsOptions{GKENamespace: "default"})
		if err == nil || !strings.Contains(err.Error(), "Forbidden") {
			t.Fatalf("GetJobLogs(403) err = %v, want Forbidden", err)
		}
		for _, c := range mockExec.Calls {
			if strings.Contains(c, "kubectl get job ") {
				t.Errorf("must not fall back to batch/v1 Job on 403; calls=%v", mockExec.Calls)
			}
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
			"labels":            map[string]interface{}{k8s.WorkloadLabel: "t3-only"},
		},
		"status": map[string]interface{}{"active": int64(1)},
	}}
	duplicateJob := unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "batch/v1",
		"kind":       "Job",
		"metadata": map[string]interface{}{
			"name":      "js-1",
			"namespace": "default",
			"labels":    map[string]interface{}{k8s.WorkloadLabel: "js-1"},
		},
		"status": map[string]interface{}{"succeeded": int64(1)},
	}}
	mock := &k8stest.MockKubeClient{
		Namespace: "default",
		JobSets:   []orchestrator.JobStatus{{Name: "js-1", Status: "Running"}},
		Objects:   map[string][]unstructured.Unstructured{"jobs": {standaloneJob, duplicateJob}},
	}
	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	orc.client.KubeClient = mock
	jobs, err := orc.client.ListJobs(orchestrator.ListOptions{})
	if err != nil {
		t.Fatalf("listWorkloadsWithFallback(JobSet enabled) err = %v", err)
	}
	if len(jobs) != 2 || jobs[0].Name != "js-1" || jobs[1].Name != "t3-only" || jobs[1].Status != "Running" {
		t.Errorf("jobs = %+v, want [js-1(Running), t3-only(Running)]", jobs)
	}

	// When GCLUSTER_DISABLE_JOBSET=1, ListJobs must skip ListJobSets entirely (even if JobSet errors with 500/403).
	mockDisabled := &k8stest.MockKubeClient{
		Namespace: "default",
		Err:       errors.New("must not call ListJobSets when disabled"),
		Objects:   map[string][]unstructured.Unstructured{"jobs": {standaloneJob}},
	}
	orc.client.KubeClient = mockDisabled
	orc.client.Connectivity = &k8s.ConnectivityChecker{
		Getenv: func(k string) string {
			if k == k8s.DisableJobSetEnvVar {
				return "1"
			}
			return ""
		},
	}
	disabledJobs, err := orc.client.ListJobs(orchestrator.ListOptions{})
	if err != nil || len(disabledJobs) != 1 || disabledJobs[0].Name != "t3-only" {
		t.Fatalf("listWorkloadsWithFallback(GCLUSTER_DISABLE_JOBSET=1) = (%+v, %v), want [t3-only]", disabledJobs, err)
	}
}

func TestK8sCPUSizing_NoSharedCoreClampingOrTruncation(t *testing.T) {
	orc := newTestOrchestrator(orchestrator.TypeK8s, func(o *GKEOrchestrator) {
		o.submissionSession = submissionSession{}
		o.client.Inventory = &k8s.Inventory{
			LabelScheme: k8s.SchemeGeneric,
			PoolNames:   []string{"aws-cpu", "small-cpu"},
			Pools: map[string]k8s.PoolCapacity{
				"aws-cpu":   {MachineType: "m5.16xlarge", AllocatableCPUMilli: 63800, MemMiBPerNode: 256000, ReadyNodes: 1},
				"small-cpu": {MachineType: "kind-worker", AllocatableCPUMilli: 940, MemMiBPerNode: 2048, ReadyNodes: 1},
			},
		}
	})
	bigJob := orchestrator.JobDefinition{ComputeType: "m5.16xlarge", NumSlices: 1}
	bigProf, _, _, err := orc.client.ResolveK8sHardwareRequirements(&bigJob)
	if err != nil {
		t.Fatalf("resolveK8sHardwareRequirements(m5.16xlarge) err = %v", err)
	}
	cpuLim, _, _, _, err := orc.calculateResourceLimits(k8s.ManifestOptions{MachineType: "m5.16xlarge"}, bigProf)
	if err != nil || cpuLim != "62800m" {
		t.Errorf("m5.16xlarge CPU limit = (%q, %v), want 62800m (not clamped to 570m)", cpuLim, err)
	}

	smallJob := orchestrator.JobDefinition{ComputeType: "kind-worker", NumSlices: 1}
	smallProf, _, _, err := orc.client.ResolveK8sHardwareRequirements(&smallJob)
	if err != nil {
		t.Fatalf("resolveK8sHardwareRequirements(kind-worker) err = %v", err)
	}
	smallLim, _, _, _, err := orc.calculateResourceLimits(k8s.ManifestOptions{MachineType: "kind-worker"}, smallProf)
	if err != nil || smallLim != "570m" {
		t.Errorf("kind-worker(940m) CPU limit = (%q, %v), want 570m (not truncated to 0)", smallLim, err)
	}
}

func TestTier3ConflictAndRollback(t *testing.T) {
	unownedJobDyn := &k8stest.VersionTrackingDynamicClient{
		GetByGVR: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
			if gvr == k8s.JobGVR {
				return &unstructured.Unstructured{Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": name, "namespace": ns, "labels": map[string]interface{}{"app": "other"}},
				}}, nil
			}
			return nil, apierrors.NewNotFound(gvr.GroupResource(), name)
		},
	}
	orc := newTestOrchestrator(orchestrator.TypeK8s, func(o *GKEOrchestrator) {
		o.client.Namespace = "team-a"
		o.submissionSession = submissionSession{}
		o.client.Addons = k8s.AddonPlan{Resolved: true, JobSetEnabled: false}
		o.client.DynClient = unownedJobDyn
	})
	if _, err := orc.client.GetJobStatus("taken", true); err == nil || !strings.Contains(err.Error(), "not managed by gcluster") {
		t.Fatalf("getJobStatus(unowned Job) err = %v, want unowned conflict error", err)
	}

	unownedSvcDyn := &k8stest.VersionTrackingDynamicClient{
		GetByGVR: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
			if gvr == k8s.ServiceGVR {
				return &unstructured.Unstructured{Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": name, "namespace": ns, "labels": map[string]interface{}{"app": "other"}},
				}}, nil
			}
			return nil, apierrors.NewNotFound(gvr.GroupResource(), name)
		},
	}
	orc.client.DynClient = unownedSvcDyn
	if _, err := orc.client.GetJobStatus("taken-svc", true); err == nil || !strings.Contains(err.Error(), "Kubernetes Service named") {
		t.Fatalf("getJobStatus(unowned Service) err = %v, want unowned service conflict error", err)
	}

	rbJob := makeTestOwnedBatchJob("rb-job", "1")
	rbJob.SetNamespace("ml")
	rbSvc := makeTestOwnedService("rb-job", "1")
	rbSvc.SetNamespace("ml")
	mock := &k8stest.MockKubeClient{
		Namespace: "ml",
		Objects: map[string][]unstructured.Unstructured{
			"jobs":     {rbJob},
			"services": {rbSvc},
		},
	}
	rbOrc := newTestOrchestrator(orchestrator.TypeK8s, func(o *GKEOrchestrator) {
		o.client.KubeClient = mock
		o.submissionSession = submissionSession{}
		o.client.Addons = k8s.AddonPlan{Resolved: true, JobSetEnabled: false}
	})
	if err := rbOrc.rollBackJob("ml", "rb-job", errors.New("gateway broken")); err == nil || !strings.Contains(err.Error(), "was not started") {
		t.Fatalf("rollBackJob(Tier-3) err = %v, want was not started", err)
	}
	if !slices.Equal(mock.Deleted["jobs"], []string{"rb-job"}) || !slices.Equal(mock.Deleted["services"], []string{"rb-job"}) {
		t.Errorf("rollBackJob(Tier-3) Deleted = %v, want jobs+services=[rb-job]", mock.Deleted)
	}
}

func TestTypeK8sLocalPreflight_RejectsGKEOnlyFlagsAndCloudMounts(t *testing.T) {
	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	setTestMode(orc, orchestrator.TypeK8s)
	sm := orc.newStorageManager()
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

func TestSchemeGenericNodeSelectorAndCrossTierCollisions(t *testing.T) {
	genOrc := newTestOrchestrator(orchestrator.TypeK8s, func(o *GKEOrchestrator) {
		o.submissionSession = submissionSession{}
		o.client.Inventory = &k8s.Inventory{
			LabelScheme: k8s.SchemeGeneric,
			PoolNames:   []string{"h100", "l4"},
			Pools: map[string]k8s.PoolCapacity{
				"h100": {MachineType: "a3-highgpu-8g", IsGPU: true, GPUsPerNode: 8, GPUResourceName: "nvidia.com/gpu", InstanceTypeLabel: "a3-highgpu-8g", GPUProductLabel: "NVIDIA-H100-80GB-HBM3"},
				"l4":   {MachineType: "g2-standard-96", IsGPU: true, GPUsPerNode: 8, GPUResourceName: "nvidia.com/gpu", InstanceTypeLabel: "g2-standard-96", GPUProductLabel: "NVIDIA-L4"},
			},
		}
	})
	sel := map[string]string{}
	if err := genOrc.applyPlatformNodeSelectorLabels(sel, k8s.SchedulingOptions{}, k8s.JobProfile{}, "nvidia-h100-80gb", "", "a3-highgpu-8g", false, true, false); err != nil {
		t.Fatalf("applyPlatformNodeSelectorLabels(SchemeGeneric) err = %v", err)
	}
	if sel[k8s.InstanceTypeLabel] != "a3-highgpu-8g" || sel[k8s.NvidiaGPUProductLabel] != "NVIDIA-H100-80GB-HBM3" {
		t.Errorf("SchemeGeneric nodeSelector = %v, want observed H100 labels", sel)
	}

	crossDyn := &k8stest.VersionTrackingDynamicClient{
		GetByGVR: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
			if gvr == k8s.JobGVR && name == "active-t3" {
				return &unstructured.Unstructured{Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": name, "namespace": ns, "uid": "u1", "labels": map[string]interface{}{k8s.WorkloadLabel: name}},
					"status":   map[string]interface{}{"active": int64(1)},
				}}, nil
			}
			if gvr == k8s.JobSetGVR && name == "active-js" {
				return &unstructured.Unstructured{Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": name, "namespace": ns, "uid": "u2"},
					"spec":     map[string]interface{}{"suspend": false},
				}}, nil
			}
			return nil, apierrors.NewNotFound(gvr.GroupResource(), name)
		},
	}
	jsOrc := newTestOrchestrator(orchestrator.TypeK8s, func(o *GKEOrchestrator) {
		o.client.Namespace = "ml"
		o.client.DynClient = crossDyn
		o.submissionSession = submissionSession{}
		o.client.Addons = k8s.AddonPlan{Resolved: true, JobSetEnabled: true}
	})
	if st, err := jsOrc.client.GetJobStatus("active-t3", true); err != nil || st == "" {
		t.Errorf("JobSet submit checking active Tier-3 job = (%q, %v), want non-empty active status", st, err)
	}
	t3Orc := newTestOrchestrator(orchestrator.TypeK8s, func(o *GKEOrchestrator) {
		o.client.Namespace = "ml"
		o.client.DynClient = crossDyn
		o.submissionSession = submissionSession{}
		o.client.Addons = k8s.AddonPlan{Resolved: true, JobSetEnabled: false}
	})
	if st, err := t3Orc.client.GetJobStatus("active-js", true); err != nil || st == "" {
		t.Errorf("Tier-3 submit checking active JobSet = (%q, %v), want non-empty active status", st, err)
	}
}

func TestRunSPSWorkload_GuardsAndQueueWarning(t *testing.T) {
	spsOrc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	spsOrc.client.Addons = k8s.AddonPlan{Resolved: true, JobSetEnabled: false}
	if err := spsOrc.runSPSWorkload(orchestrator.JobDefinition{Pathways: orchestrator.PathwaysJobDefinition{RunSPSWorkload: "   "}}); err == nil || !strings.Contains(err.Error(), "require JobSet") {
		t.Fatalf("runSPSWorkload(whitespace + jobSetDisabled) err = %v, want require JobSet", err)
	}
	spsOrc.client.Addons = k8s.AddonPlan{Resolved: true, JobSetEnabled: true, KueueEnabled: false}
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
	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	orc.client.CustomTemplatesPath = tmpDir
	orc.client.Connectivity = &k8s.ConnectivityChecker{
		Getenv: func(k string) string {
			if k == k8s.DisableJobSetEnvVar {
				return "1"
			}
			return ""
		},
	}
	sm := orc.newStorageManager()
	if err := orc.validateSubmitLocalPreflight(sm, orchestrator.JobDefinition{NumSlices: 2}); err == nil || !strings.Contains(err.Error(), "require JobSet") {
		t.Fatalf("validateSubmitLocalPreflight(disableJobSet + NumSlices=2) err = %v, want require JobSet", err)
	}
	if err := orc.validateSubmitLocalPreflight(sm, orchestrator.JobDefinition{NumSlices: 1}); err != nil {
		t.Fatalf("validateSubmitLocalPreflight(disableJobSet with valid job.tmpl & broken jobset.tmpl) err = %v, want nil", err)
	}

	gkeOrc := newTestOrchestrator(orchestrator.TypeGKE, func(o *GKEOrchestrator) {
		o.client.Namespace = "ml"
		o.projectID = "proj-1"
		o.client.KubeContext = "gke_proj-1_us-central1_clus-1"
	})
	hint := gkeOrc.client.FormatCancelCommand("t3-job", "clus-1", "us-central1", gkeOrc.projectID, gkeOrc.client.Namespace)
	want := "gcluster job cancel t3-job --cluster clus-1 --location us-central1 --project proj-1 --gke-namespace ml"
	if hint != want {
		t.Errorf("formatCancelHintInNamespace(GKE) = %q, want %q", hint, want)
	}
}

func TestCloudStoragePreflight_NotDisabledByGitHubProbeAirGap(t *testing.T) {
	t.Cleanup(func() { shell.SetDefaultAirGapped(false) })
	shell.SetDefaultAirGapped(false)
	t.Setenv(shell.AirGappedEnvVar, "")

	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	orc.client.Connectivity = &k8s.ConnectivityChecker{
		Getenv: func(string) string { return "" },
		Probe:  func(context.Context) bool { return false },
	}
	if orc.client.IsConnected() {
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
	cloud := newTestCloud(orc)
	snap, restore := logging.CaptureForTesting(t)
	err := cloud.runCloudStoragePreflight("proj-1", "us-central1-a", nil, []string{"flat-bkt"}, false)
	_, errLogs := snap()
	restore()
	if err != nil || !strings.Contains(errLogs, "flat-bkt") {
		t.Fatalf("runCloudStoragePreflight after failed GitHub probe = (err=%v, logs=%q), want preflight to execute", err, errLogs)
	}

	// Explicit GCLUSTER_AIR_GAPPED=true via orchestrator getenv skips preflight.
	orc.client.Connectivity.Getenv = func(k string) string {
		if k == shell.AirGappedEnvVar {
			return "true"
		}
		return ""
	}
	snap2, restore2 := logging.CaptureForTesting(t)
	if err := cloud.runCloudStoragePreflight("proj-1", "us-central1-a", nil, []string{"flat-bkt"}, false); err != nil {
		restore2()
		t.Fatalf("runCloudStoragePreflight(explicit GCLUSTER_AIR_GAPPED=true) err = %v", err)
	}
	_, errLogs2 := snap2()
	restore2()
	if strings.Contains(errLogs2, "flat-bkt") {
		t.Errorf("explicit GCLUSTER_AIR_GAPPED=true must skip runCloudStoragePreflight, got logs:\n%s", errLogs2)
	}
}

func TestGenerateAndApplyJobManifest_DryRunLiveOwnerRefAndPartialRollback(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	opts := k8s.ManifestOptions{
		WorkloadName: "t3-apply", FullImageName: "img:v1", CommandToRun: "echo hi",
		ComputeType: "g2-standard-48", MachineType: "g2-standard-48", ClusterLocation: "us-central1-a",
		NumSlices: 1, NodesPerSlice: 1, ParallelContainers: 1, TtlSecondsAfterFinished: 3600, TerminationGracePeriodSeconds: 30,
	}
	profile := k8s.JobProfile{CapacityCount: 4}

	t.Run("dry_run_saves_manifest", func(t *testing.T) {
		orc := newGPUDerivationTestOrc(t)
		orc.client.Namespace = "ml"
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
		dyn := &k8stest.VersionTrackingDynamicClient{
			GetByGVR: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
				return &unstructured.Unstructured{Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": name, "namespace": ns, "uid": "job-uid-live", "labels": map[string]interface{}{k8s.WorkloadLabel: name}},
				}}, nil
			},
			PatchByGVR: func(gvr schema.GroupVersionResource, _, _ string, pt types.PatchType, data []byte) (*unstructured.Unstructured, error) {
				if gvr == k8s.ServiceGVR && pt == types.JSONPatchType && strings.Contains(string(data), "job-uid-live") && strings.Contains(string(data), `"/metadata/ownerReferences"`) {
					patched = true
				}
				return &unstructured.Unstructured{}, nil
			},
		}
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"gcloud compute machine-types describe g2-standard-48 --zone=us-central1-a --format=json": {
				{ExitCode: 0, Stdout: `{"guestCpus": 48, "memoryMb": 196608, "accelerators": [{"guestAcceleratorCount": 4, "guestAcceleratorType": "nvidia-l4"}]}`},
			},
		})
		orc := newTestGKEOrchestrator(mockExec)
		orc.client.Namespace = "ml"
		orc.SetDynamicClient(dyn)
		if err := orc.generateAndApplyJobManifest(opts, profile, "", "clus-1", "proj-1"); err != nil {
			t.Fatalf("generateAndApplyJobManifest(live) err = %v", err)
		}
		if !patched {
			t.Errorf("expected live Tier-3 apply to patch Service ownerReference")
		}
	})

	t.Run("partial_apply_failure_rolls_back_unowned_service", func(t *testing.T) {
		mockClient := &k8stest.MockKubeClient{
			Namespace: "ml",
			ApplyErrs: map[string]error{
				"jobs": apierrors.NewForbidden(k8s.JobGVR.GroupResource(), "t3-apply", errors.New("jobs.batch is forbidden")),
			},
			Objects: map[string][]unstructured.Unstructured{
				"services": {{Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": "t3-apply", "namespace": "ml", "labels": map[string]interface{}{k8s.WorkloadLabel: "t3-apply"}},
				}}},
			},
		}
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"gcloud compute machine-types describe g2-standard-48 --zone=us-central1-a --format=json": {
				{ExitCode: 0, Stdout: `{"guestCpus": 48, "memoryMb": 196608, "accelerators": [{"guestAcceleratorCount": 4, "guestAcceleratorType": "nvidia-l4"}]}`},
			},
		})
		orc := newTestGKEOrchestrator(mockExec)
		orc.client.Namespace = "ml"
		orc.client.KubeClient = mockClient
		err := orc.generateAndApplyJobManifest(opts, profile, "", "clus-1", "proj-1")
		if err == nil || !strings.Contains(err.Error(), "jobs.batch is forbidden") {
			t.Fatalf("expected original apply error, got %v", err)
		}
		if len(mockClient.Deleted["services"]) != 1 || mockClient.Deleted["services"][0] != "t3-apply" {
			t.Errorf("expected partial apply to roll back owned Service t3-apply, deleted=%v", mockClient.Deleted)
		}
	})
}

func TestFindTargetWorkloadForBatchJobAndCustomTemplate(t *testing.T) {
	t.Run("validateResolvedCustomTemplate_checks_job_tmpl_on_auto_fallback", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "job.tmpl"), []byte("{{ invalid"), 0600); err != nil {
			t.Fatal(err)
		}
		orc := newTestOrchestrator("", func(o *GKEOrchestrator) {
			o.client.CustomTemplatesPath = dir
			o.submissionSession = submissionSession{}
			o.client.Addons = k8s.AddonPlan{Resolved: true, JobSetEnabled: false}
		})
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

func TestResolveHostNetwork_TypeK8sPreservesHostNetworkWithServiceAccount(t *testing.T) {
	if !resolveHostNetwork(k8s.ManifestOptions{ServiceAccountName: "my-sa"}, true, false, false) {
		t.Errorf("TypeK8s TPU job with --service-account must keep hostNetwork=true")
	}
	if resolveHostNetwork(k8s.ManifestOptions{ServiceAccountName: "my-sa"}, true, false, true) {
		t.Errorf("GKE TPU job with --service-account must disable hostNetwork for Workload Identity")
	}
	if !resolveHostNetwork(k8s.ManifestOptions{}, true, false, true) {
		t.Errorf("GKE TPU job without --service-account must keep hostNetwork=true")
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
	orc := newTestOrchestrator(orchestrator.TypeK8s, func(o *GKEOrchestrator) {
		o.submissionSession = submissionSession{}
		o.client.Inventory = &k8s.Inventory{
			LabelScheme: k8s.SchemeGKE,
			PoolNames:   []string{"v5e-pool"},
			Pools:       map[string]k8s.PoolCapacity{"v5e-pool": tpuPool},
		}
	})
	selYAML, err := orc.buildNodeSelectorWithProfile(k8s.SchedulingOptions{Topology: "2x4", IsTPU: true}, orchestrator.JobDefinition{MachineType: "ct5l-hightpu-8t"}, k8s.JobProfile{IsTPU: true, K8sPool: &tpuPool, CapacityCount: 8})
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
	explicitOrc := newTestOrchestrator(orchestrator.TypeK8s, func(o *GKEOrchestrator) {
		o.submissionSession = submissionSession{}
		o.client.Inventory = &k8s.Inventory{LabelScheme: k8s.SchemeGKE, ExplicitMode: true}
	})
	explicitYAML, err := explicitOrc.buildNodeSelectorWithProfile(k8s.SchedulingOptions{Topology: "2x2", IsTPU: true}, orchestrator.JobDefinition{MachineType: "ct6e-standard-4t"}, k8s.JobProfile{IsTPU: true, CapacityCount: 4})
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
	fallbackYAML, err := orc.buildNodeSelectorWithProfile(k8s.SchedulingOptions{Topology: "2x4", IsTPU: true}, orchestrator.JobDefinition{MachineType: "ct5l-hightpu-8t"}, k8s.JobProfile{IsTPU: true, K8sPool: &unlabeledTPUPool, CapacityCount: 8})
	if err != nil {
		t.Fatalf("buildNodeSelectorWithProfile(unlabeled SchemeGKE TPU pool) err = %v", err)
	}
	if strings.Contains(fallbackYAML, "cloud.google.com/gke-tpu-accelerator") || !strings.Contains(fallbackYAML, "node.kubernetes.io/instance-type: ct5l-hightpu-8t") {
		t.Errorf("unlabeled SchemeGKE TPU pool should fall back to observed instance-type, got:\n%s", fallbackYAML)
	}
}

func TestObservedNodeSelector_PreservesPipeAffinityAndEmitsForCPUGPUOnTPUSlice(t *testing.T) {
	tpuSliceOrc := newTestOrchestrator(orchestrator.TypeK8s, func(o *GKEOrchestrator) {
		o.submissionSession = submissionSession{}
		o.client.Inventory = &k8s.Inventory{
			LabelScheme: k8s.SchemeTPUSlice,
			PoolNames:   []string{"gpu-a100", "cpu-pool"},
			Pools: map[string]k8s.PoolCapacity{
				"gpu-a100": {MachineType: "a2-highgpu-8g", IsGPU: true, GPUsPerNode: 8, GPUResourceName: "nvidia.com/gpu", InstanceTypeLabel: "a2-highgpu-8g", GPUProductLabel: "NVIDIA-A100-SXM4-80GB", ReadyNodes: 2},
				"cpu-pool": {MachineType: "n2-standard-16", InstanceTypeLabel: "n2-standard-16", ReadyNodes: 2},
			},
		}
	})

	// GPU job on a SchemeTPUSlice cluster with pipe-delimited affinity on instance-type:
	// must NOT overwrite instance-type in nodeSelector, while still emitting observed GPU product label.
	gpuPool := tpuSliceOrc.client.Inventory.Pools["gpu-a100"]
	sel := map[string]string{}
	schedOpts := k8s.SchedulingOptions{
		NodeAffinityLabels: map[string]string{k8s.InstanceTypeLabel: "a2-highgpu-8g|a2-ultragpu-8g"},
	}
	err := tpuSliceOrc.applyPlatformNodeSelectorLabels(sel, schedOpts, k8s.JobProfile{K8sPool: &gpuPool}, "nvidia-a100-80gb", "", "a2-highgpu-8g", false, true, false)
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
	cpuPool := tpuSliceOrc.client.Inventory.Pools["cpu-pool"]
	cpuSel := map[string]string{}
	if err := tpuSliceOrc.applyPlatformNodeSelectorLabels(cpuSel, k8s.SchedulingOptions{}, k8s.JobProfile{IsCPUMachine: true, K8sPool: &cpuPool}, "", "", "n2-standard-16", false, false, true); err != nil {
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
	orc := newTestOrchestrator(orchestrator.TypeK8s, func(o *GKEOrchestrator) {
		o.submissionSession = submissionSession{}
		o.client.Inventory = &k8s.Inventory{
			LabelScheme: k8s.SchemeGKE,
			PoolNames:   []string{"mig"},
			Pools:       map[string]k8s.PoolCapacity{"mig": migPool},
		}
	})
	selYAML, err := orc.buildNodeSelectorWithProfile(k8s.SchedulingOptions{}, orchestrator.JobDefinition{MachineType: "a2-highgpu-1g"}, k8s.JobProfile{K8sPool: &migPool, CapacityCount: 7, GPUResourceName: "nvidia.com/mig-1g.5gb"})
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
	explicitOrc := newTestOrchestrator(orchestrator.TypeK8s, func(o *GKEOrchestrator) {
		o.submissionSession = submissionSession{}
		o.client.Inventory = &k8s.Inventory{LabelScheme: k8s.SchemeGKE, ExplicitMode: true}
	})
	explicitYAML, err := explicitOrc.buildNodeSelectorWithProfile(k8s.SchedulingOptions{}, orchestrator.JobDefinition{MachineType: "nvidia.com/mig-1g.5gb"}, k8s.JobProfile{CapacityCount: 1, GPUResourceName: "nvidia.com/mig-1g.5gb"})
	if err != nil || strings.Contains(explicitYAML, "cloud.google.com/gke-accelerator") {
		t.Errorf("ExplicitMode nvidia.com/mig-1g.5gb emitted invalid selector: %q (err=%v)", explicitYAML, err)
	}
}

func TestMultiSliceTPUSliceJobSet_ExclusiveTopologyCardinalityAndTypoFailFast(t *testing.T) {
	orc, _ := makeTPUSliceK8sSubmitOrchestrator(t, false)
	// Add second identical READY 2x2x2 slice to test pipe-delimited multi-slice JobSet.
	mk := orc.client.KubeClient.(*k8stest.MockKubeClient)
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
	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl get --raw /apis/" + k8s.TPUSliceAPIGroupVersion: {{ExitCode: 0, Stdout: "{}"}},
	})
	orc := newTestGKEOrchestrator(mockExec)
	setTestMode(orc, orchestrator.TypeK8s)
	orc.client.KubeContext = "tier3-tpl-ctx"
	orc.client.KubeCluster = "tpu-slice-cluster"
	orc.client.CustomTemplatesPath = tplDir
	orc.client.KubeClient = &k8stest.MockKubeClient{
		Namespace: "ml-ns",
		Objects:   map[string][]unstructured.Unstructured{"namespaces": {k8stest.NamespaceObject("ml-ns")}},
	}
	job := orchestrator.JobDefinition{
		WorkloadName:   "bad-tpl",
		ClusterName:    "tpu-slice-cluster",
		GKENamespace:   "ml-ns",
		DryRunManifest: filepath.Join(t.TempDir(), "out.yaml"),
	}
	if err := orc.initializeJobSubmission(&job); err == nil || !strings.Contains(err.Error(), "job.tmpl") {
		t.Fatalf("initializeJobSubmission(broken custom job.tmpl) err = %v, want job.tmpl validation error", err)
	}
}

func TestGKELocalPreflight_RejectsTPUNumNodesBeforeClusterAccess(t *testing.T) {
	mockExec := k8stest.NewMockExecutor(nil)
	orc := newTestGKEOrchestrator(mockExec)
	setTestMode(orc, orchestrator.TypeGKE)
	sm := orc.newStorageManager()
	for _, ct := range []string{"v6e-8", "ct6e-standard-4t", "tpu7x"} {
		err := orc.validateSubmitLocalPreflight(sm, orchestrator.JobDefinition{ComputeType: ct, NumNodesSpecified: true, NumSlices: 1})
		if !errors.Is(err, k8s.ErrTPUNumNodes) {
			t.Errorf("GKE preflight(%q, --num-nodes) err = %v, want errTPUNumNodes", ct, err)
		}
	}
	if len(mockExec.Calls) != 0 || len(mockExec.Timeouts) != 0 {
		t.Errorf("GKE preflight executed commands %v, want none before rejecting --num-nodes", mockExec.Calls)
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

	k8sOrc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	setTestMode(k8sOrc, orchestrator.TypeK8s)
	err := k8sOrc.validateSubmitLocalPreflight(k8sOrc.newStorageManager(), orchestrator.JobDefinition{ComputeType: "v6e-8", NumNodesSpecified: true, NumSlices: 1})
	if errors.Is(err, k8s.ErrTPUNumNodes) {
		t.Errorf("k8s preflight err = %v; TPU --num-nodes must be checked after node discovery in k8s mode", err)
	}
}

func TestValidateSubmitLocalPreflight_CPURequests(t *testing.T) {
	if (k8s.ManifestOptions{IsCPUMachine: true, IsPathwaysJob: true, CPURequest: "4"}).IsFractionalCPU() {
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
			mockExec := k8stest.NewMockExecutor(nil)
			orc := newTestGKEOrchestrator(mockExec)
			sm := orc.newStorageManager()
			err := orc.validateSubmitLocalPreflight(sm, tc.job)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("validateSubmitLocalPreflight() err = %v, want substring %q", err, tc.wantErr)
			}
			if len(mockExec.Calls) != 0 {
				t.Errorf("expected 0 shell calls during local preflight, got %v", mockExec.Calls)
			}
		})
	}
}

func TestValidateSubmitLocalPreflight_PathwaysSidecarEnv(t *testing.T) {
	for _, tc := range []struct {
		name         string
		sidecarImage string
		wantErr      string
	}{
		{
			name:         "sidecar env with sidecar image passes",
			sidecarImage: "sidecar:v1",
		},
		{
			name:    "sidecar env without sidecar image fails before cluster calls",
			wantErr: "--pathways-sidecar-env requires --pathways-colocated-python-sidecar-image",
		},
		{
			name:         "sidecar env with whitespace-only sidecar image fails before cluster calls",
			sidecarImage: "   ",
			wantErr:      "--pathways-sidecar-env requires --pathways-colocated-python-sidecar-image",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mockExec := k8stest.NewMockExecutor(nil)
			orc := newTestGKEOrchestrator(mockExec)
			sm := orc.newStorageManager()
			job := orchestrator.JobDefinition{
				ComputeType:   "v6e-8",
				IsPathwaysJob: true,
				Pathways: orchestrator.PathwaysJobDefinition{
					GCSLocation:                 "gs://pw-bkt",
					ColocatedPythonSidecarImage: tc.sidecarImage,
					SidecarEnv:                  map[string]string{"FOO": "bar"},
				},
			}
			err := orc.validateSubmitLocalPreflight(sm, job)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("validateSubmitLocalPreflight() err = %v, want nil", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("validateSubmitLocalPreflight() err = %v, want substring %q", err, tc.wantErr)
			}
			if len(mockExec.Calls) != 0 {
				t.Errorf("expected 0 shell calls during local preflight, got %v", mockExec.Calls)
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
		mockExec := k8stest.NewMockExecutor(nil)
		mockClient := &k8stest.MockKubeClient{
			Namespace: "ml",
			Objects: map[string][]unstructured.Unstructured{
				"services": {makeTestOwnedService("t3-cpu", "1")},
			},
		}
		orc := newTestGKEOrchestrator(mockExec)
		orc.client.Namespace = "ml"
		orc.client.KubeClient = mockClient
		orc.client.CustomTemplatesPath = tmplDir
		orc.machineCapCache["n2d-standard-64:us-central1-a"] = MachineTypeCap{GuestCpus: 64, MemoryMb: 262144}

		opts := k8s.ManifestOptions{
			WorkloadName: "t3-cpu", FullImageName: "img:v1", CommandToRun: "python3 app.py",
			ComputeType: "n2d-standard-64", MachineType: "n2d-standard-64", ClusterLocation: "us-central1-a",
			NumSlices: 1, NodesPerSlice: 1, ParallelContainers: 1,
			CPURequest: "4", MemoryRequest: "16Gi",
			TtlSecondsAfterFinished: 3600, TerminationGracePeriodSeconds: 30,
		}
		profile := k8s.JobProfile{IsCPUMachine: true, CapacityCount: 64, MemoryMb: 262144}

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
		mockExec := k8stest.NewMockExecutor(nil)
		orc := newTestGKEOrchestrator(mockExec)
		orc.client.Namespace = "ml"
		kc := &k8stest.MockKubeClient{
			Namespace: "ml",
			Objects: map[string][]unstructured.Unstructured{
				"limitranges": {k8stest.UnstructuredFromJSON(t, `{"metadata":{"name":"tight-lr","namespace":"ml"},"spec":{"limits":[{"type":"Container","default":{"memory":"8Gi"}}]}}`)},
			},
		}
		orc.client.KubeClient = kc
		orc.machineCapCache["n2d-standard-64:us-central1-a"] = MachineTypeCap{GuestCpus: 64, MemoryMb: 262144}

		opts := k8s.ManifestOptions{
			WorkloadName: "t3-cpu", FullImageName: "img:v1", CommandToRun: "python3 app.py",
			ComputeType: "n2d-standard-64", MachineType: "n2d-standard-64", ClusterLocation: "us-central1-a",
			NumSlices: 1, NodesPerSlice: 1, ParallelContainers: 1,
			CPURequest: "4", MemoryRequest: "16Gi",
			TtlSecondsAfterFinished: 3600, TerminationGracePeriodSeconds: 30,
		}
		profile := k8s.JobProfile{IsCPUMachine: true, CapacityCount: 64, MemoryMb: 262144}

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
		if len(kc.Applied) != 2 || kc.Applied[0].GVR != k8s.ServiceGVR || kc.Applied[1].GVR != k8s.JobGVR {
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

	mockExec := k8stest.NewMockExecutor(nil)
	mockClient := &k8stest.MockKubeClient{
		Namespace: "ml",
		Objects: map[string][]unstructured.Unstructured{
			"services": {makeTestOwnedService("t3-cpu", "1")},
		},
	}
	orc := newTestGKEOrchestrator(mockExec)
	orc.client.Namespace = "ml"
	orc.client.KubeClient = mockClient
	orc.machineCapCache["n2d-standard-64:us-central1-a"] = MachineTypeCap{GuestCpus: 64, MemoryMb: 262144}

	opts := k8s.ManifestOptions{
		WorkloadName: "t3-cpu", FullImageName: "img:v1", CommandToRun: "python3 app.py",
		ComputeType: "n2d-standard-64", MachineType: "n2d-standard-64", ClusterLocation: "us-central1-a",
		NumSlices: 1, NodesPerSlice: 1, ParallelContainers: 1,
		CPURequest: "4", MemoryRequest: "16Gi",
		TtlSecondsAfterFinished: 3600, TerminationGracePeriodSeconds: 30,
	}
	profile := k8s.JobProfile{IsCPUMachine: true, CapacityCount: 64, MemoryMb: 262144}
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
	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	orc.capacity = ClusterCapacity{Flavors: map[string]FlavorCapacity{"f": {CPUs: 4}}}
	orc.client.Addons = k8s.AddonPlan{Resolved: true, JobSetEnabled: true, KueueEnabled: true}
	orc.client.Inventory = &k8s.Inventory{LabelScheme: k8s.SchemeGKE}
	orc.dynamicSlicingCache = map[string]bool{"tpu7x:2x2x1": true}
	orc.staticSlicingCache = map[string]bool{"ct6e-2x2": true}
	orc.topologyCache = map[string]cachedTopology{"v6e-8::ct6e-standard-4t": {topology: "2x2", isDynamicSlicing: true}}
	orc.resourcePolicyCache = map[string]resourcePolicyCacheEntry{"pol": {policy: &GCEWorkloadPolicy{Name: "pol"}}}
	orc.acceleratorToMachineType = map[string]string{"nvidia-l4": "g2-standard-12"}
	orc.resolvedHeadNodePool = "head-np"
	orc.machineTypeToThreadsPerCore = map[string]string{"n2-standard-16": "1"}
	orc.capacityResolved = true
	orc.capacityLocation = "us-central1-a"
	orc.client.SetLocalQueueClusterQueue("default", "lq-1", "cq-1")
	orc.discoveredTopologiesCache["tpu-v6e-slice:ct6e-standard-4t"] = map[string]bool{"2x2": true}
	orc.sliceAdmissionCheckChecked = true
	orc.sliceAdmissionCheckDetected = true
	orc.sliceAdmissionChecks = map[string]bool{"dynamic-slicing-ac": true}
	orc.slicingTopologiesChecked = true
	orc.slicingTopologiesDetected = true

	orc.resetSubmissionSession()

	assertSubmissionSessionCleared(t, orc)
	if orc.client.Addons != (k8s.AddonPlan{}) || orc.client.Inventory != nil {
		t.Errorf("resetSubmissionSession left Addons = %+v, Inventory = %v, want both cleared", orc.client.Addons, orc.client.Inventory)
	}
}

func assertSubmissionSessionCleared(t *testing.T, orc *GKEOrchestrator) {
	t.Helper()
	if !reflect.DeepEqual(orc.submissionSession, newSubmissionSession()) {
		t.Errorf("submissionSession not reset to fresh state:\ngot:  %+v\nwant: %+v", orc.submissionSession, newSubmissionSession())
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
	orc := newTestOrchestrator(orchestrator.TypeK8s, func(o *GKEOrchestrator) {
		o.submissionSession = submissionSession{}
		o.client.Inventory = &k8s.Inventory{
			LabelScheme: k8s.SchemeGeneric,
			PoolNames:   []string{"amd-pool"},
			Pools:       map[string]k8s.PoolCapacity{"amd-pool": amdPool},
		}
	})

	// Emits amd.com/gpu.product-name and finds pool via job.ComputeType when K8sPool is nil.
	selYAML, err := orc.buildNodeSelectorWithProfile(k8s.SchedulingOptions{}, orchestrator.JobDefinition{ComputeType: "AMD_INSTINCT_MI300X"}, k8s.JobProfile{CapacityCount: 8, GPUResourceName: "amd.com/gpu"})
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
		profile     k8s.JobProfile
		computeType string
		want        map[string]string
	}{
		{
			name:    "amd_pool_resource_fallback",
			profile: k8s.JobProfile{K8sPool: &amdNoKey},
			want:    map[string]string{k8s.InstanceTypeLabel: "mi300x-bm", k8s.AMDGPUProductLabel: "AMD_INSTINCT_MI300X"},
		},
		{
			name:    "amd_profile_resource_fallback",
			profile: k8s.JobProfile{K8sPool: &amdNoRes, GPUResourceName: "amd.com/gpu"},
			want:    map[string]string{k8s.InstanceTypeLabel: "mi300x-bm", k8s.AMDGPUProductLabel: "AMD_INSTINCT_MI300X"},
		},
		{
			name:        "amd_uppercase_computetype_fallback",
			profile:     k8s.JobProfile{K8sPool: &amdNoRes},
			computeType: "AMD.COM/GPU",
			want:        map[string]string{k8s.InstanceTypeLabel: "mi300x-bm", k8s.AMDGPUProductLabel: "AMD_INSTINCT_MI300X"},
		},
		{
			name:    "unknown_vendor_fails_closed",
			profile: k8s.JobProfile{K8sPool: &amdNoRes},
			want:    map[string]string{k8s.InstanceTypeLabel: "mi300x-bm"},
		},
		{
			name:    "intel_pool_resource_fallback",
			profile: k8s.JobProfile{K8sPool: &intelPool},
			want:    map[string]string{k8s.IntelGPUProductLabel: "Max_1550"},
		},
		{
			name:    "unrecognized_vendor_omits_product_label",
			profile: k8s.JobProfile{K8sPool: &customPool},
			want:    map[string]string{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sel := map[string]string{}
			orc.client.ApplyGenericObservedNodeSelector(sel, nil, tc.profile, tc.computeType, "", true)
			if !maps.Equal(sel, tc.want) {
				t.Errorf("selector = %v, want %v", sel, tc.want)
			}
		})
	}
}

func TestResolveNodeSelectorAccelerator_K8sComputeTypeFallback(t *testing.T) {
	orc := newTestOrchestrator(orchestrator.TypeK8s)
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
			gotLabel, gotTPU, gotGPU, err := orc.resolveNodeSelectorAccelerator(orchestrator.JobDefinition{ComputeType: tc.compute}, k8s.JobProfile{})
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

func TestGKEOrchestrator_IsGKEAndCancelHint(t *testing.T) {
	t.Parallel()
	g := newTestOrchestrator(orchestrator.TypeGKE)

	if got, want := g.client.FormatCancelCommand("job-a", "c1", "us-central1", "proj", "team"), "gcluster job cancel job-a --cluster c1 --location us-central1 --project proj --gke-namespace team"; got != want {
		t.Errorf("GKE formatCancelHintInNamespace() = %q, want %q", got, want)
	}
	k8sOrc := newTestOrchestrator(orchestrator.TypeK8s, func(o *GKEOrchestrator) { o.client.KubeContext = "kind-dev" })
	if got, want := k8sOrc.client.FormatCancelCommand("job-a", "", "ignored-loc", "ignored-proj", "team"), "gcluster job cancel job-a --cluster kind-dev --gke-namespace team"; got != want {
		t.Errorf("K8s formatCancelHintInNamespace() = %q, want %q", got, want)
	}
	if !g.isGKE("") {
		t.Error("detected GKE isGKE(\"\") = false, want true")
	}
	if k8sOrc.isGKE("proj") {
		t.Error("detected K8s isGKE(\"proj\") = true, want false")
	}
	unset := NewGKEOrchestrator()
	if unset.isGKE("") || !unset.isGKE("proj") {
		t.Error("programmatic GKE isGKE should require a project")
	}
}

func seedClusterAPICachesForTest(orc *GKEOrchestrator) {
	orc.client.Inventory = &k8s.Inventory{LabelScheme: k8s.SchemeTPUSlice}
	orc.client.SetLocalQueueClusterQueue("ns", "lq", "cq")
	orc.dynamicSlicingCache = map[string]bool{"tpu7x:2x2x2:default:q": true}
	orc.staticSlicingCache = map[string]bool{"ct6e-2x2": true}
	orc.topologyCache = map[string]cachedTopology{"tpu7x:2x2x2:tpu7x-standard-4t:default:q": {topology: "2x2x2", isDynamicSlicing: true}}
	orc.discoveredTopologiesCache = map[string]map[string]bool{"a:b": {"2x2": true}}
	orc.slicingTopologiesChecked = true
	orc.sliceAdmissionCheckChecked = true
	orc.sliceAdmissionCheckDetected = true
	orc.sliceAdmissionChecks = map[string]bool{"slice-ac": true}
}

func assertClusterAPICachesCleared(t *testing.T, orc *GKEOrchestrator, step string) {
	t.Helper()
	cleared := []struct {
		name string
		ok   bool
	}{
		{"inventory", orc.client.Inventory == nil},
		{"kueueAPIVer", orc.client.ResolvedKueueAPIVersion() == k8s.KueueAPIVersion},
		{"discoveredTopologiesCache", len(orc.discoveredTopologiesCache) == 0},
		{"dynamicSlicingCache", len(orc.dynamicSlicingCache) == 0},
		{"staticSlicingCache", len(orc.staticSlicingCache) == 0},
		{"topologyCache", len(orc.topologyCache) == 0},
		{"slicingTopologiesChecked", !orc.slicingTopologiesChecked},
		{"sliceAdmissionCheckChecked", !orc.sliceAdmissionCheckChecked},
		{"sliceAdmissionCheckDetected", !orc.sliceAdmissionCheckDetected},
		{"sliceAdmissionChecks", len(orc.sliceAdmissionChecks) == 0},
		{"resourceFlavors", orc.client.CachedResourceFlavorObject("pathways-flavor") == nil},
	}
	for _, c := range cleared {
		if !c.ok {
			t.Fatalf("%s did not clear cluster API cache %s", step, c.name)
		}
	}
}

func TestSetKubeClientAndSetDynamicClientClearGKECaches(t *testing.T) {
	t.Parallel()
	orc := NewGKEOrchestrator()

	seedClusterAPICachesForTest(orc)
	orc.SetKubeClient(&k8stest.MockKubeClient{})
	assertClusterAPICachesCleared(t, orc, "SetKubeClient(custom)")

	seedClusterAPICachesForTest(orc)
	orc.SetDynamicClient(&k8stest.StubDynClient{ID: "a"})
	assertClusterAPICachesCleared(t, orc, "SetDynamicClient")

	// ResetClusterContextCaches clears both cluster API caches and resourcePolicyCache.
	seedClusterAPICachesForTest(orc)
	orc.setResourcePolicyCache("pol", resourcePolicyCacheEntry{policy: &GCEWorkloadPolicy{Name: "pol"}})
	orc.resetClusterContextCaches()
	assertClusterAPICachesCleared(t, orc, "ResetClusterContextCaches")
	if len(orc.resourcePolicyCache) != 0 {
		t.Fatalf("ResetClusterContextCaches did not clear resourcePolicyCache: %v", orc.resourcePolicyCache)
	}
}

func TestResetSubmissionSessionClearsBaseAddonPlan(t *testing.T) {
	t.Parallel()
	orc := newTestOrchestrator("", func(o *GKEOrchestrator) {
		o.client.Addons = k8s.AddonPlan{Resolved: true, JobSetEnabled: true}
	})
	orc.resetSubmissionSession()
	if orc.client.Addons != (k8s.AddonPlan{}) {
		t.Errorf("Addons after resetSubmissionSession = %+v, want zero", orc.client.Addons)
	}
}

func TestResolveAndValidateTPUSlices_Tier3DuplicatePipeAndProfileIsTPU(t *testing.T) {
	inv := &k8s.Inventory{
		LabelScheme: k8s.SchemeTPUSlice,
		Slices: []k8s.SliceInfo{
			{Name: "ready-slice", TPUType: "tpu7x", Topology: "2x2x1", Ready: true, NodesPerSlice: 1, ChipsPerNode: 4},
			{Name: "ready-slice-2", TPUType: "tpu7x", Topology: "2x2x1", Ready: true, NodesPerSlice: 1, ChipsPerNode: 4},
		},
	}
	orc := newTestOrchestrator(orchestrator.TypeK8s, func(o *GKEOrchestrator) {
		o.submissionSession = submissionSession{}
		o.client.Inventory = inv
		o.client.Addons = k8s.AddonPlan{Resolved: true, JobSetEnabled: false}
	})

	dupJob := orchestrator.JobDefinition{
		ComputeType:    "tpu7x-standard-4t",
		NumSlices:      1,
		NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "ready-slice|ready-slice"},
	}
	if _, _, _, err := orc.client.ResolveK8sHardwareRequirements(&dupJob); err != nil {
		t.Fatalf("duplicate pipe-delimited single slice should deduplicate via parseAffinityValues, got err = %v", err)
	}
	if dupJob.Topology != "2x2x1" || dupJob.NodesPerSlice != 1 {
		t.Errorf("dupJob resolved (Topology=%q, NodesPerSlice=%d), want (2x2x1, 1)", dupJob.Topology, dupJob.NodesPerSlice)
	}

	multiJob := orchestrator.JobDefinition{
		ComputeType:    "tpu7x-standard-4t",
		NumSlices:      1,
		NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "ready-slice|ready-slice-2"},
	}
	if _, _, _, err := orc.client.ResolveK8sHardwareRequirements(&multiJob); err == nil || !strings.Contains(err.Error(), "cannot target multiple TPU slices") {
		t.Fatalf("distinct pipe-delimited slices in Tier-3 err = %v, want multi-slice rejection", err)
	}

	emptyElemJob := orchestrator.JobDefinition{
		ComputeType:    "tpu7x-standard-4t",
		NumSlices:      1,
		NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "ready-slice|"},
	}
	if _, _, _, err := orc.client.ResolveK8sHardwareRequirements(&emptyElemJob); err == nil || !strings.Contains(err.Error(), "empty element") {
		t.Fatalf("trailing pipe slice constraint err = %v, want empty element error", err)
	}

	// Verify validatePostHardwareChecks honors profile.IsTPU directly without re-scanning pools.
	gkeSchemeOrc := newTestOrchestrator(orchestrator.TypeK8s, func(o *GKEOrchestrator) {
		o.submissionSession = submissionSession{}
		o.client.Inventory = &k8s.Inventory{LabelScheme: k8s.SchemeGKE}
		o.client.Addons = k8s.AddonPlan{Resolved: true, JobSetEnabled: false}
	})
	customHostJob := orchestrator.JobDefinition{
		MachineType:    "bm-host",
		NodesPerSlice:  2,
		NumSlices:      1,
		DryRunManifest: "/tmp/out.yaml",
	}
	if err := gkeSchemeOrc.validatePostHardwareChecks(gkeSchemeOrc.newStorageManager(), &customHostJob, k8s.JobProfile{IsTPU: true}); err == nil || !strings.Contains(err.Error(), k8s.GKENodePoolLabel) {
		t.Errorf("validatePostHardwareChecks(IsTPU=true on bm-host) err = %v, want GKE nodepool pinning error", err)
	}
	if err := gkeSchemeOrc.validatePostHardwareChecks(gkeSchemeOrc.newStorageManager(), &customHostJob, k8s.JobProfile{IsTPU: false}); err != nil {
		t.Errorf("validatePostHardwareChecks(IsTPU=false on bm-host) unexpected err = %v", err)
	}
}

func TestGetJobLogs_SkipsTPUSliceProbeInGKEMode(t *testing.T) {
	// Even with GCLUSTER_LABEL_SCHEME=tpu-slice set, GKE mode must never probe the
	// TPU Slice API or emit TPU slice diagnostics when fetching logs for pending pods.
	t.Setenv(k8s.LabelSchemeEnvVar, "tpu-slice")

	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"gcloud container clusters get-credentials my-cluster --location us-central1 --project my-project": {{ExitCode: 0}},
		"kubectl get jobsets.jobset.x-k8s.io gke-job -n ml":                                                {{ExitCode: 0, Stdout: "\tFalse\tmain-job\n1 1\tworkload-container\n"}},
		"kubectl get pods -n ml -l jobset.sigs.k8s.io/jobset-name=gke-job -o jsonpath=":                    {{ExitCode: 0, Stdout: "workload-container\n"}, {ExitCode: 0, Stdout: "gke-job-0\tPending\tFalse\tUnschedulable\t0/2 nodes match\n"}},
		"kubectl logs -n ml -l jobset.sigs.k8s.io/jobset-name=gke-job":                                     {{ExitCode: 0, Stdout: ""}},
		"kubectl get events -n ml --field-selector=involvedObject.kind=Pod":                                {{ExitCode: 0, Stdout: ""}},
	})
	orc := newTestGKEOrchestrator(mockExec)
	setTestMode(orc, orchestrator.TypeGKE)

	logs, err := orc.GetJobLogs("gke-job", orchestrator.LogsOptions{
		ClusterName:     "my-cluster",
		ClusterLocation: "us-central1",
		ProjectID:       "my-project",
		GKENamespace:    "ml",
	})
	if err != nil {
		t.Fatalf("GetJobLogs() unexpected error: %v", err)
	}
	if !strings.Contains(logs, "gke-job-0 (Unschedulable:") {
		t.Errorf("GetJobLogs() = %q, want pod unschedulable diagnostics", logs)
	}
	if strings.Contains(logs, "TPU slice") || strings.Contains(logs, "waiting for TPU capacity") {
		t.Errorf("GKE mode must not emit TPU slice diagnostics, got:\n%s", logs)
	}
	for _, call := range mockExec.Calls {
		if strings.Contains(call, k8s.TPUSliceAPIGroupVersion) || strings.Contains(call, k8s.TPUSliceResource) {
			t.Errorf("GKE mode unexpectedly queried TPU Slice API: %s", call)
		}
	}
}

func TestSubmitJob_TypeK8sMultiSliceDryRun(t *testing.T) {
	orc, mockExec := makeTPUSliceK8sSubmitOrchestrator(t, false)
	outPath := filepath.Join(t.TempDir(), "multislice.yaml")
	err := orc.SubmitJob(orchestrator.JobDefinition{
		WorkloadName:          "ms-job",
		ClusterName:           "tpu-slice-cluster",
		GKENamespace:          "ml-ns",
		Topology:              "2x2x1",
		ImageName:             "registry.local/jax:v1",
		CommandToRun:          "python3 train.py",
		NumSlices:             2,
		UseParallelContainers: true,
		DryRunManifest:        outPath,
	})
	if err != nil {
		t.Fatalf("SubmitJob(multi-slice) err = %v", err)
	}
	assertZeroGCloudOrKueueSlicingCalls(t, mockExec.Calls)
	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	js := parseRenderedJobSet(t, string(raw))
	if js.Labels[k8s.TPUSlicePrefixLabel] != "ms-job" {
		t.Errorf("multi-slice JobSet labels = %v, want %s=ms-job", js.Labels, k8s.TPUSlicePrefixLabel)
	}
	podTmpl := js.Spec.ReplicatedJobs[0].Template.Spec.Template
	if podTmpl.Labels[k8s.TPUSliceTopologyLabel] != "2x2x1" || podTmpl.Labels[k8s.TPUSliceTypeLabel] != "tpu7x" {
		t.Errorf("multi-slice pod labels = %v, want type=tpu7x topology=2x2x1", podTmpl.Labels)
	}
	if _, hasPrefix := podTmpl.Labels[k8s.TPUSlicePrefixLabel]; hasPrefix {
		t.Errorf("multi-slice pod must not set %s: %v", k8s.TPUSlicePrefixLabel, podTmpl.Labels)
	}
	if podTmpl.Spec.SchedulerName != k8s.TPUSliceSchedulerName {
		t.Errorf("multi-slice schedulerName = %q, want %q", podTmpl.Spec.SchedulerName, k8s.TPUSliceSchedulerName)
	}
	if podTmpl.Annotations[k8s.TPUNumSlicesAnnotation] != "2" || podTmpl.Annotations[k8s.TPUSliceGroupNameAnnotation] != "ms-job" {
		t.Errorf("multi-slice annotations = %v, want num-slices=2 slice-group-name=ms-job", podTmpl.Annotations)
	}
	if len(podTmpl.Spec.Containers) != 1 || len(podTmpl.Spec.Containers[0].Ports) != 1 || podTmpl.Spec.Containers[0].Ports[0].ContainerPort != 8471 {
		t.Errorf("expected 1 container with port 8471 in TypeK8s mode, got %+v", podTmpl.Spec.Containers)
	}
}

func TestDiscoverK8sInventory_NodeConstraintInvariant(t *testing.T) {
	t.Setenv(k8s.LabelSchemeEnvVar, "")

	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "nodes"}, "", errors.New("forbidden"))
	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl get --raw /apis/slice.tpu.google.com --request-timeout=10s": {{ExitCode: 1, Stderr: "Error from server (NotFound): 404 page not found"}},
	})
	orc := newTestGKEOrchestrator(mockExec)
	orc.client.KubeContext = "generic-ctx"
	orc.client.KubeClient = &k8stest.MockKubeClient{
		ListErrs: map[string]error{"nodes": forbidden},
	}

	job := orchestrator.JobDefinition{
		ComputeType:    "tpu7x",
		NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "some-slice"},
	}
	sm := orc.newStorageManager()
	if err := orc.validateSubmitLocalPreflight(sm, job); err != nil {
		t.Fatalf("validateSubmitLocalPreflight failed: %v", err)
	}
	inv, err := orc.DiscoverK8sInventory()
	if err != nil {
		t.Fatalf("DiscoverK8sInventory failed: %v", err)
	}
	if !inv.ExplicitMode || inv.LabelScheme != k8s.SchemeGeneric {
		t.Fatalf("got ExplicitMode=%v LabelScheme=%q, want (true, generic)", inv.ExplicitMode, inv.LabelScheme)
	}
	if orc.client.Inventory != inv {
		t.Errorf("orc.inventory did not cache discovered inventory")
	}
	mockExec.AssertAllKubectlPinned(t, "generic-ctx")
	if len(mockExec.Timeouts) != 1 {
		t.Errorf("timeouts = %v, want the single bounded API group probe", mockExec.Timeouts)
	}
}

func TestDiscoverK8sInventory_TPUSliceExplicitModeAndCacheInvalidation(t *testing.T) {
	t.Setenv(k8s.LabelSchemeEnvVar, "")

	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "nodes"}, "", errors.New("forbidden"))
	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl get --raw /apis/slice.tpu.google.com --request-timeout=10s": {{ExitCode: 0, Stdout: "{}"}},
	})
	orc := newTestGKEOrchestrator(mockExec)
	orc.client.KubeContext = "tpu-slice-ctx"
	orc.client.KubeClient = &k8stest.MockKubeClient{
		ListErrs: map[string]error{
			"nodes":          forbidden,
			"slices":         forbidden,
			"partitiontrees": forbidden,
		},
	}

	inv, err := orc.DiscoverK8sInventory()
	if err != nil {
		t.Fatalf("DiscoverK8sInventory failed: %v", err)
	}
	if !inv.ExplicitMode || inv.LabelScheme != k8s.SchemeTPUSlice || orc.client.Inventory != inv {
		t.Fatalf("got ExplicitMode=%v LabelScheme=%q cached=%v, want (true, tpu-slice, true)", inv.ExplicitMode, inv.LabelScheme, orc.client.Inventory == inv)
	}
	mockExec.AssertAllKubectlPinned(t, "tpu-slice-ctx")

	setTestMode(orc, orchestrator.TypeK8s)
	if err := orc.SubmitJob(orchestrator.JobDefinition{GKEMTCEnabled: true}); err == nil || !strings.Contains(err.Error(), "not supported in Kubernetes (k8s) mode") {
		t.Fatalf("SubmitJob(TypeK8s MTC) err = %v, want TypeK8s unsupported error", err)
	}
	if orc.client.Inventory != nil {
		t.Errorf("TypeK8s SubmitJob early return must clear cached inventory")
	}
}
