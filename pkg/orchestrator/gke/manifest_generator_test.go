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
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/internal/k8stest"
	"hpc-toolkit/pkg/orchestrator/k8s"
	"hpc-toolkit/pkg/shell"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/google/safetext/yamltemplate"
	compute "google.golang.org/api/compute/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8syaml "sigs.k8s.io/yaml"
)

var quantityCmpOpt = cmp.Comparer(func(x, y resource.Quantity) bool { return x.Cmp(y) == 0 })

func TestBuildResourceRequirements(t *testing.T) {
	tests := []struct {
		name            string
		cpu             string
		mem             string
		gpu             string
		gpuResourceName string
		tpu             string
		wantLimits      corev1.ResourceList
		wantErr         string
	}{
		{
			name:       "valid cpu",
			cpu:        "100m",
			wantLimits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m")},
		},
		{
			name:    "invalid cpu",
			cpu:     "invalid",
			wantErr: "failed to parse CPU quantity",
		},
		{
			name:       "valid gpu default key",
			gpu:        "1",
			wantLimits: corev1.ResourceList{corev1.ResourceName("nvidia.com/gpu"): resource.MustParse("1")},
		},
		{
			name:            "valid gpu custom key",
			gpu:             "2",
			gpuResourceName: "amd.com/gpu",
			wantLimits:      corev1.ResourceList{corev1.ResourceName("amd.com/gpu"): resource.MustParse("2")},
		},
		{
			name:    "invalid gpu",
			gpu:     "invalid",
			wantErr: "failed to parse GPU quantity",
		},
		{
			name:       "valid tpu",
			tpu:        "4",
			wantLimits: corev1.ResourceList{corev1.ResourceName("google.com/tpu"): resource.MustParse("4")},
		},
		{
			name: "empty limits",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := buildLimitResources(tt.cpu, tt.mem, tt.gpu, tt.gpuResourceName, tt.tpu, 16)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("buildLimitResources() error = %v, want substring %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("buildLimitResources() unexpected error: %v", err)
			}
			if len(tt.wantLimits) == 0 {
				if got != "" {
					t.Errorf("buildLimitResources() = %q, want empty string", got)
				}
				return
			}
			var wrapper struct {
				Resources corev1.ResourceRequirements `json:"resources"`
			}
			if err := k8syaml.Unmarshal([]byte(got), &wrapper); err != nil {
				t.Fatalf("unmarshal rendered resources: %v\n%s", err, got)
			}
			if diff := cmp.Diff(tt.wantLimits, wrapper.Resources.Limits, quantityCmpOpt, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("limits mismatch (-want +got):\n%s", diff)
			}
			if len(wrapper.Resources.Requests) != 0 {
				t.Errorf("expected empty requests, got %v", wrapper.Resources.Requests)
			}
		})
	}
}

func TestAssembleManifest(t *testing.T) {
	tests := []struct {
		name                string
		mainManifest        string
		additionalManifests []string
		want                string
	}{
		{
			name:                "no additional manifests",
			mainManifest:        "main: content",
			additionalManifests: nil,
			want:                "main: content",
		},
		{
			name:                "one additional manifest",
			mainManifest:        "main: content",
			additionalManifests: []string{"add1: content"},
			want:                "add1: content\n---\nmain: content",
		},
		{
			name:                "multiple additional manifests",
			mainManifest:        "main: content",
			additionalManifests: []string{"add1: content", "add2: content"},
			want:                "add1: content\n---\nadd2: content\n---\nmain: content",
		},
		{
			name:                "empty and whitespace additional manifests",
			mainManifest:        "main: content",
			additionalManifests: []string{"", "  ", "add1: content", "\n"},
			want:                "add1: content\n---\nmain: content",
		},
		{
			name:                "whitespace main manifest",
			mainManifest:        "  main: content  ",
			additionalManifests: []string{"add1: content"},
			want:                "add1: content\n---\nmain: content",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := assembleManifest(tt.mainManifest, tt.additionalManifests)
			if got != tt.want {
				t.Errorf("assembleManifest() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestGenerateGKEManifest_MLDiagnosticsEnabled(t *testing.T) {
	setupMockMachineConfig(t)
	mockResponses := map[string][]shell.CommandResult{
		"gcloud compute machine-types describe n1-standard-4 --zone=test-location-a --format=json": {{ExitCode: 0, Stdout: `{"guestCpus": 4}`}},
	}
	mockExec := k8stest.NewMockExecutor(mockResponses)
	orc := newTestGKEOrchestrator(mockExec)
	orc.projectID = "mock-project"
	orc.clusterZones = []string{"test-location-a"}
	orc.client.CustomTemplatesPath = ""
	orc.acceleratorToMachineType = make(map[string]string)

	opts := k8s.ManifestOptions{
		WorkloadName:         "test-workload",
		FullImageName:        "test-image",
		CommandToRun:         "test-command",
		ComputeType:          "n1-standard-4",
		ClusterName:          "test-cluster",
		ClusterLocation:      "test-location",
		ProjectID:            "test-project",
		MLDiagnosticsEnabled: true,
	}

	profile := k8s.JobProfile{
		IsCPUMachine:  true,
		CapacityCount: 1,
	}

	manifest, err := orc.GenerateGKEManifest(opts, profile)
	if err != nil {
		t.Fatalf("Failed to generate manifest: %v", err)
	}

	if !strings.Contains(manifest, "managed-mldiagnostics-gke: \"true\"") {
		t.Errorf("Expected manifest to contain ML Diagnostics label, got:\n%s", manifest)
	}
}

func TestGeneratePathwaysManifest_MLDiagnosticsEnabled(t *testing.T) {
	setupMockMachineConfig(t)
	job := orchestrator.JobDefinition{
		WorkloadName:         "pathways-test",
		CommandToRun:         "echo hello",
		NumSlices:            2,
		ClusterLocation:      "us-central1",
		ComputeType:          "n2-standard-2",
		MLDiagnosticsEnabled: true,
		Pathways: orchestrator.PathwaysJobDefinition{
			ProxyServerImage: "proxy:latest",
			ServerImage:      "server:latest",
			WorkerImage:      "worker:latest",
			GCSLocation:      "gs://my-bucket",
			HeadNodePool:     "pathways-np",
		},
	}

	mockResponses := map[string][]shell.CommandResult{
		"gcloud compute machine-types describe n2-standard-2 --zone=us-central1-a --format=json": {{ExitCode: 0, Stdout: `{"guestCpus": 2}`}},
	}
	mockExec := k8stest.NewMockExecutor(mockResponses)
	orc := newTestGKEOrchestrator(mockExec)
	orc.projectID = "mock-project"
	orc.clusterZones = []string{"us-central1-a"}
	orc.clusterDesc.NodePools = []gkeJobNodePool{
		{Name: "default-pool", Config: gkeNodePoolConfig{MachineType: "n2-standard-2"}},
	}
	profile, _, _, err := orc.resolveHardwareRequirements(&job)
	if err != nil {
		t.Fatalf("resolveHardwareRequirements failed: %v", err)
	}

	manifest, err := orc.GeneratePathwaysManifest(job, "test-image", profile, false, false)
	if err != nil {
		t.Fatalf("Failed to generate pathways manifest: %v", err)
	}

	if !strings.Contains(manifest, "managed-mldiagnostics-gke: \"true\"") {
		t.Errorf("Expected manifest to contain ML Diagnostics label, got:\n%s", manifest)
	}
}

func TestGenerateGKEManifest_MLDiagnosticsDisabled(t *testing.T) {
	setupMockMachineConfig(t)
	mockResponses := map[string][]shell.CommandResult{
		"gcloud compute machine-types describe n1-standard-4 --zone=test-location-a --format=json": {{ExitCode: 0, Stdout: `{"guestCpus": 4}`}},
	}
	mockExec := k8stest.NewMockExecutor(mockResponses)
	orc := newTestGKEOrchestrator(mockExec)
	orc.projectID = "mock-project"
	orc.clusterZones = []string{"test-location-a"}
	orc.client.CustomTemplatesPath = ""
	orc.acceleratorToMachineType = make(map[string]string)

	opts := k8s.ManifestOptions{
		WorkloadName:         "test-workload",
		FullImageName:        "test-image",
		CommandToRun:         "test-command",
		ComputeType:          "n1-standard-4",
		ClusterName:          "test-cluster",
		ClusterLocation:      "test-location",
		ProjectID:            "test-project",
		MLDiagnosticsEnabled: false,
	}

	profile := k8s.JobProfile{
		IsCPUMachine:  true,
		CapacityCount: 1,
	}

	manifest, err := orc.GenerateGKEManifest(opts, profile)
	if err != nil {
		t.Fatalf("Failed to generate manifest: %v", err)
	}

	if strings.Contains(manifest, "managed-mldiagnostics-gke: \"true\"") {
		t.Errorf("Expected manifest to NOT contain ML Diagnostics label when disabled, got:\n%s", manifest)
	}
}

func TestGeneratePathwaysManifest_MLDiagnosticsDisabled(t *testing.T) {
	setupMockMachineConfig(t)
	job := orchestrator.JobDefinition{
		WorkloadName:         "pathways-test",
		CommandToRun:         "echo hello",
		NumSlices:            2,
		ClusterLocation:      "us-central1",
		ComputeType:          "n2-standard-2",
		MLDiagnosticsEnabled: false,
		Pathways: orchestrator.PathwaysJobDefinition{
			ProxyServerImage: "proxy:latest",
			ServerImage:      "server:latest",
			WorkerImage:      "worker:latest",
			GCSLocation:      "gs://my-bucket",
			HeadNodePool:     "pathways-np",
		},
	}

	mockResponses := map[string][]shell.CommandResult{
		"gcloud compute machine-types describe n2-standard-2 --zone=us-central1-a --format=json": {{ExitCode: 0, Stdout: `{"guestCpus": 2}`}},
	}
	mockExec := k8stest.NewMockExecutor(mockResponses)
	orc := newTestGKEOrchestrator(mockExec)
	orc.projectID = "mock-project"
	orc.clusterZones = []string{"us-central1-a"}
	orc.clusterDesc.NodePools = []gkeJobNodePool{
		{Name: "default-pool", Config: gkeNodePoolConfig{MachineType: "n2-standard-2"}},
	}
	profile, _, _, err := orc.resolveHardwareRequirements(&job)
	if err != nil {
		t.Fatalf("resolveHardwareRequirements failed: %v", err)
	}

	manifest, err := orc.GeneratePathwaysManifest(job, "test-image", profile, false, false)
	if err != nil {
		t.Fatalf("Failed to generate pathways manifest: %v", err)
	}

	if strings.Contains(manifest, "managed-mldiagnostics-gke: \"true\"") {
		t.Errorf("Expected manifest to NOT contain ML Diagnostics label when disabled, got:\n%s", manifest)
	}
}

func TestGenerateGKEManifest_OlderTPU_Default(t *testing.T) {
	setupMockMachineConfig(t)
	job := orchestrator.JobDefinition{
		WorkloadName:    "tpu-v4-job",
		CommandToRun:    "echo hello",
		ComputeType:     "ct4p-hightpu-4t",
		Topology:        "2x2x2",
		NumSlices:       1,
		ClusterLocation: "us-central1-a",
		ProjectID:       "mock-project",
	}

	mockResponses := map[string][]shell.CommandResult{
		"gcloud compute machine-types describe ct4p-hightpu-4t --zone=us-central1-a --format=json": {{ExitCode: 0, Stdout: `{"accelerators": [{"guestAcceleratorCount": 4, "guestAcceleratorType": "tpu-v4-podslice"}]}`}},
	}
	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(mockResponses))
	orc.projectID = "mock-project"
	orc.clusterZones = []string{"us-central1-a"}
	orc.clusterDesc.NodePools = []gkeJobNodePool{
		{Name: "v4-pool", Config: gkeNodePoolConfig{MachineType: "ct4p-hightpu-4t"}},
	}

	profile, isDynamicSlicing, isStaticSlicing, err := orc.resolveHardwareRequirements(&job)
	if err != nil {
		t.Fatalf("resolveHardwareRequirements failed: %v", err)
	}

	if job.NodesPerSlice != 2 {
		t.Fatalf("expected NodesPerSlice to be 2 for 2x2x2 topology on ct4p-hightpu-4t, got %d", job.NodesPerSlice)
	}
	if job.PlacementPolicy != "" {
		t.Errorf("expected PlacementPolicy to be empty for TPU v4, got %q", job.PlacementPolicy)
	}

	opts, err := orc.PrepareManifestOptions(job, "test-image:latest", profile, isDynamicSlicing, isStaticSlicing)
	if err != nil {
		t.Fatalf("PrepareManifestOptions failed: %v", err)
	}

	manifest, err := orc.GenerateGKEManifest(opts, profile)
	if err != nil {
		t.Fatalf("GenerateGKEManifest failed: %v", err)
	}

	if strings.Contains(manifest, "cloud.google.com/placement-policy-name") {
		t.Errorf("Did not expect cloud.google.com/placement-policy-name in TPU v4 manifest:\n%s", manifest)
	}
	if strings.Contains(manifest, "cloud.google.com/gke-placement-group") {
		t.Errorf("Did not expect cloud.google.com/gke-placement-group in TPU v4 manifest:\n%s", manifest)
	}
	if !strings.Contains(manifest, "cloud.google.com/gke-tpu-accelerator: tpu-v4-podslice") {
		t.Errorf("Expected cloud.google.com/gke-tpu-accelerator: tpu-v4-podslice in manifest:\n%s", manifest)
	}
	if !strings.Contains(manifest, "cloud.google.com/gke-tpu-topology: 2x2x2") {
		t.Errorf("Expected cloud.google.com/gke-tpu-topology: 2x2x2 in manifest:\n%s", manifest)
	}
}

func TestGenerateGKEManifest_OlderTPU_UserSpecifiedPlacement(t *testing.T) {
	setupMockMachineConfig(t)
	job := orchestrator.JobDefinition{
		WorkloadName:    "tpu-v4-job",
		CommandToRun:    "echo hello",
		ComputeType:     "ct4p-hightpu-4t",
		Topology:        "2x2x2",
		NumSlices:       1,
		ClusterLocation: "us-central1-a",
		ProjectID:       "mock-project",
		PlacementPolicy: "my-custom-tpu-policy",
	}

	mockResponses := map[string][]shell.CommandResult{
		"gcloud compute machine-types describe ct4p-hightpu-4t --zone=us-central1-a --format=json": {{ExitCode: 0, Stdout: `{"accelerators": [{"guestAcceleratorCount": 4, "guestAcceleratorType": "tpu-v4-podslice"}]}`}},
	}
	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(mockResponses))
	orc.projectID = "mock-project"
	orc.clusterZones = []string{"us-central1-a"}
	orc.clusterDesc.NodePools = []gkeJobNodePool{
		{Name: "v4-pool", Config: gkeNodePoolConfig{MachineType: "ct4p-hightpu-4t"}},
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

	if !strings.Contains(manifest, "cloud.google.com/placement-policy-name: my-custom-tpu-policy") {
		t.Errorf("Expected cloud.google.com/placement-policy-name for TPU when specified, got:\n%s", manifest)
	}
	if strings.Contains(manifest, "cloud.google.com/gke-placement-group") {
		t.Errorf("Did not expect cloud.google.com/gke-placement-group on TPU, got:\n%s", manifest)
	}
}

func TestGenerateGKEManifest_GPU_Placement(t *testing.T) {
	setupMockMachineConfig(t)
	gpuJob := orchestrator.JobDefinition{
		WorkloadName:    "gpu-job",
		CommandToRun:    "echo hello",
		ComputeType:     "a3-highgpu-8g",
		ClusterLocation: "us-central1-a",
		ProjectID:       "mock-project",
		PlacementPolicy: "my-gpu-group",
	}

	mockResponses := map[string][]shell.CommandResult{
		"gcloud compute machine-types describe a3-highgpu-8g --zone=us-central1-a --format=json": {{ExitCode: 0, Stdout: `{"accelerators": [{"guestAcceleratorCount": 8, "guestAcceleratorType": "nvidia-h100-80gb"}]}`}},
	}
	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(mockResponses))
	orc.projectID = "mock-project"
	orc.clusterZones = []string{"us-central1-a"}
	orc.clusterDesc.NodePools = []gkeJobNodePool{
		{Name: "gpu-pool", Config: gkeNodePoolConfig{MachineType: "a3-highgpu-8g"}},
	}

	gpuProfile, isDyn, isStat, err := orc.resolveHardwareRequirements(&gpuJob)
	if err != nil {
		t.Fatalf("resolveHardwareRequirements failed for GPU: %v", err)
	}

	gpuOpts, err := orc.PrepareManifestOptions(gpuJob, "test-image:latest", gpuProfile, isDyn, isStat)
	if err != nil {
		t.Fatalf("PrepareManifestOptions failed for GPU: %v", err)
	}

	gpuManifest, err := orc.GenerateGKEManifest(gpuOpts, gpuProfile)
	if err != nil {
		t.Fatalf("GenerateGKEManifest failed for GPU: %v", err)
	}

	if !strings.Contains(gpuManifest, "cloud.google.com/placement-policy-name: my-gpu-group") {
		t.Errorf("Expected cloud.google.com/placement-policy-name for static GPU, got:\n%s", gpuManifest)
	}
	if strings.Contains(gpuManifest, "cloud.google.com/gke-placement-group") {
		t.Errorf("Did not expect cloud.google.com/gke-placement-group for static GPU, got:\n%s", gpuManifest)
	}

	// Under NAP the same policy is also used as the GKE placement group identifier.
	orc.napEnabled = true
	orc.napLimits = map[string]int64{"nvidia.com/gpu": 100}
	napJob := gpuJob
	napJob.GKENAPProvisioning = "auto"
	napProfile, isDyn, isStat, err := orc.resolveHardwareRequirements(&napJob)
	if err != nil {
		t.Fatalf("resolveHardwareRequirements failed for NAP GPU: %v", err)
	}
	napOpts, err := orc.PrepareManifestOptions(napJob, "test-image:latest", napProfile, isDyn, isStat)
	if err != nil {
		t.Fatalf("PrepareManifestOptions failed for NAP GPU: %v", err)
	}
	napManifest, err := orc.GenerateGKEManifest(napOpts, napProfile)
	if err != nil {
		t.Fatalf("GenerateGKEManifest failed for NAP GPU: %v", err)
	}
	for _, want := range []string{"cloud.google.com/placement-policy-name: my-gpu-group", "cloud.google.com/gke-placement-group: my-gpu-group"} {
		if !strings.Contains(napManifest, want) {
			t.Errorf("Expected %q for NAP GPU, got:\n%s", want, napManifest)
		}
	}
}

func TestGenerateGKEManifest_A4X_WorkloadPolicy(t *testing.T) {
	setupMockMachineConfig(t)
	mockResponses := map[string][]shell.CommandResult{
		"gcloud compute machine-types describe a4x-highgpu-4g --zone=us-central1-a --format=json": {{ExitCode: 0, Stdout: `{"accelerators": [{"guestAcceleratorCount": 4, "guestAcceleratorType": "nvidia-gb200"}]}`}},
	}
	render := func(t *testing.T, orc *GKEOrchestrator, job orchestrator.JobDefinition) string {
		t.Helper()
		profile, isDyn, isStat, err := orc.resolveHardwareRequirements(&job)
		if err != nil {
			t.Fatalf("resolveHardwareRequirements failed: %v", err)
		}
		opts, err := orc.PrepareManifestOptions(job, "test-image:latest", profile, isDyn, isStat)
		if err != nil {
			t.Fatalf("PrepareManifestOptions failed: %v", err)
		}
		manifest, err := orc.GenerateGKEManifest(opts, profile)
		if err != nil {
			t.Fatalf("GenerateGKEManifest failed: %v", err)
		}
		return manifest
	}
	baseJob := orchestrator.JobDefinition{
		WorkloadName:    "a4x-job",
		CommandToRun:    "echo hello",
		ComputeType:     "a4x-highgpu-4g",
		ClusterLocation: "us-central1-a",
		ProjectID:       "mock-project",
	}

	t.Run("static cluster inherits node pool policy without flag", func(t *testing.T) {
		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(mockResponses))
		orc.projectID = "mock-project"
		orc.clusterZones = []string{"us-central1-a"}
		orc.clusterDesc.NodePools = []gkeJobNodePool{{
			Name:            "a4x-pool",
			Config:          gkeNodePoolConfig{MachineType: "a4x-highgpu-4g"},
			PlacementPolicy: &gkePlacementPolicy{PolicyName: "a4x-workload-policy"},
		}}
		manifest := render(t, orc, baseJob)
		if !strings.Contains(manifest, "cloud.google.com/placement-policy-name: a4x-workload-policy") {
			t.Errorf("Expected node pool workload policy in manifest, got:\n%s", manifest)
		}
		if strings.Contains(manifest, "cloud.google.com/gke-placement-group") {
			t.Errorf("A4X must not carry gke-placement-group, got:\n%s", manifest)
		}
	})

	t.Run("NAP resolves canonical policy and never emits placement group", func(t *testing.T) {
		responses := map[string][]shell.CommandResult{
			"gcloud compute resource-policies describe gb200-4-1x72-placement-policy --region=us-central1 --project=mock-project --format=json": {
				{ExitCode: 0, Stdout: `{"name":"gb200-4-1x72-placement-policy","region":"us-central1","workloadPolicy":{"type":"HIGH_THROUGHPUT","acceleratorTopology":"1x72"}}`},
			},
		}
		for k, v := range mockResponses {
			responses[k] = v
		}
		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(responses))
		orc.projectID = "mock-project"
		orc.clusterZones = []string{"us-central1-a"}
		orc.napEnabled = true
		orc.napLimits = map[string]int64{"nvidia.com/gpu": 100}
		napJob := baseJob
		napJob.GKENAPProvisioning = "auto"
		manifest := render(t, orc, napJob)
		if !strings.Contains(manifest, "cloud.google.com/placement-policy-name: gb200-4-1x72-placement-policy") {
			t.Errorf("Expected canonical workload policy in manifest, got:\n%s", manifest)
		}
		if strings.Contains(manifest, "cloud.google.com/gke-placement-group") {
			t.Errorf("A4X must not carry gke-placement-group under NAP, got:\n%s", manifest)
		}
	})
}

func TestGenerateGKEManifest_DefaultDevShm(t *testing.T) {
	setupMockMachineConfig(t)
	job := orchestrator.JobDefinition{
		WorkloadName:    "shm-job",
		CommandToRun:    "echo test",
		ComputeType:     "ct4p-hightpu-4t",
		Topology:        "2x2x2",
		NumSlices:       1,
		ClusterLocation: "us-central1-a",
		ProjectID:       "mock-project",
	}

	mockResponses := map[string][]shell.CommandResult{
		"gcloud compute machine-types describe ct4p-hightpu-4t --zone=us-central1-a --format=json": {{ExitCode: 0, Stdout: `{"accelerators": [{"guestAcceleratorCount": 4, "guestAcceleratorType": "tpu-v4-podslice"}]}`}},
	}
	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(mockResponses))
	orc.projectID = "mock-project"
	orc.clusterZones = []string{"us-central1-a"}
	orc.clusterDesc.NodePools = []gkeJobNodePool{
		{Name: "v4-pool", Config: gkeNodePoolConfig{MachineType: "ct4p-hightpu-4t"}},
	}

	profile, isDyn, isStat, err := orc.resolveHardwareRequirements(&job)
	if err != nil {
		t.Fatalf("resolveHardwareRequirements failed: %v", err)
	}

	opts, err := orc.PrepareManifestOptions(job, "test-image:latest", profile, isDyn, isStat)
	if err != nil {
		t.Fatalf("PrepareManifestOptions failed: %v", err)
	}

	manifest, err := orc.GenerateGKEManifest(opts, profile)
	if err != nil {
		t.Fatalf("GenerateGKEManifest failed: %v", err)
	}

	if !strings.Contains(manifest, "mountPath: /dev/shm") || !strings.Contains(manifest, "name: dshm") {
		t.Errorf("Expected /dev/shm volumeMount with name dshm in manifest, got:\n%s", manifest)
	}
	if !strings.Contains(manifest, "medium: Memory") {
		t.Errorf("Expected emptyDir with medium: Memory in manifest, got:\n%s", manifest)
	}
}

func TestGenerateGKEManifest_DefaultDevShm_ParallelContainers(t *testing.T) {
	setupMockMachineConfig(t)
	job := orchestrator.JobDefinition{
		WorkloadName:          "shm-parallel-job",
		CommandToRun:          "echo test",
		ComputeType:           "tpu7x",
		Topology:              "2x2x1",
		NumSlices:             1,
		ClusterLocation:       "us-central1-a",
		ProjectID:             "mock-project",
		UseParallelContainers: true,
	}

	mockResponses := map[string][]shell.CommandResult{
		"gcloud compute machine-types describe tpu7x-standard-4t --zone=us-central1-a --format=json": {
			{ExitCode: 0, Stdout: `{"accelerators": [{"guestAcceleratorCount": 4, "guestAcceleratorType": "tpu-v7x-slice"}]}`},
		},
	}
	mockExec := k8stest.NewMockExecutor(mockResponses)
	orc := newTestGKEOrchestrator(mockExec)
	orc.projectID = "mock-project"
	orc.clusterZones = []string{"us-central1-a"}
	orc.machineTypeClient = &MockMachineTypeClient{Executor: mockExec}
	orc.clusterDesc.NodePools = []gkeJobNodePool{
		{Name: "v7x-pool", Config: gkeNodePoolConfig{MachineType: "tpu7x-standard-4t"}},
	}

	profile, isDyn, isStat, err := orc.resolveHardwareRequirements(&job)
	if err != nil {
		t.Fatalf("resolveHardwareRequirements failed: %v", err)
	}

	opts, err := orc.PrepareManifestOptions(job, "test-image:latest", profile, isDyn, isStat)
	if err != nil {
		t.Fatalf("PrepareManifestOptions failed: %v", err)
	}

	manifest, err := orc.GenerateGKEManifest(opts, profile)
	if err != nil {
		t.Fatalf("GenerateGKEManifest failed: %v", err)
	}

	// Verify that both containers share the single dshm volume.
	dshmCount := strings.Count(manifest, "name: dshm")
	// Expected: 2 container volumeMounts + 1 pod volume definition = 3 occurrences
	if dshmCount != 3 {
		t.Errorf("Expected exactly 3 occurrences of 'name: dshm' (2 container mounts + 1 volume), got %d in manifest:\n%s", dshmCount, manifest)
	}
	if !strings.Contains(manifest, "mountPath: /dev/shm") {
		t.Errorf("Expected mountPath: /dev/shm in manifest, got:\n%s", manifest)
	}
	if !strings.Contains(manifest, "medium: Memory") {
		t.Errorf("Expected emptyDir with medium: Memory in manifest, got:\n%s", manifest)
	}
}

// pathwaysPodSpecs parses a rendered Pathways manifest and returns the pod spec
// of each replicated job, keyed by replicated job name.
func pathwaysPodSpecs(t *testing.T, manifest string) map[string]*corev1.PodSpec {
	t.Helper()
	type replicatedJob struct {
		Name     string `json:"name"`
		Template struct {
			Spec struct {
				Template struct {
					Spec corev1.PodSpec `json:"spec"`
				} `json:"template"`
			} `json:"spec"`
		} `json:"template"`
	}
	docs, err := k8s.SplitYAMLDocuments(manifest)
	if err != nil {
		t.Fatalf("failed to split manifest into YAML documents: %v", err)
	}
	for _, doc := range docs {
		var js struct {
			Kind string `json:"kind"`
			Spec struct {
				ReplicatedJobs []replicatedJob `json:"replicatedJobs"`
			} `json:"spec"`
		}
		if err := k8syaml.Unmarshal([]byte(doc), &js); err != nil {
			t.Fatalf("failed to unmarshal manifest document: %v\n%s", err, doc)
		}
		if js.Kind != "JobSet" {
			continue
		}
		specs := make(map[string]*corev1.PodSpec, len(js.Spec.ReplicatedJobs))
		for i := range js.Spec.ReplicatedJobs {
			rj := &js.Spec.ReplicatedJobs[i]
			specs[rj.Name] = &rj.Template.Spec.Template.Spec
		}
		return specs
	}
	t.Fatalf("no JobSet document found in manifest:\n%s", manifest)
	return nil
}

// devShmMountNames returns the names of the volumes a container mounts at /dev/shm.
func devShmMountNames(c *corev1.Container) []string {
	var names []string
	for _, m := range c.VolumeMounts {
		if m.MountPath == "/dev/shm" {
			names = append(names, m.Name)
		}
	}
	return names
}

// findPodVolume returns the pod volume with the given name, or nil.
func findPodVolume(spec *corev1.PodSpec, name string) *corev1.Volume {
	for i := range spec.Volumes {
		if spec.Volumes[i].Name == name {
			return &spec.Volumes[i]
		}
	}
	return nil
}

// isMemoryEmptyDir reports whether v is an emptyDir backed by memory (tmpfs).
func isMemoryEmptyDir(v *corev1.Volume) bool {
	return v != nil && v.EmptyDir != nil && v.EmptyDir.Medium == corev1.StorageMediumMemory
}

// podContainers returns pointers to a pod's init containers followed by its
// containers.
func podContainers(spec *corev1.PodSpec) []*corev1.Container {
	containers := make([]*corev1.Container, 0, len(spec.InitContainers)+len(spec.Containers))
	for i := range spec.InitContainers {
		containers = append(containers, &spec.InitContainers[i])
	}
	for i := range spec.Containers {
		containers = append(containers, &spec.Containers[i])
	}
	return containers
}

// renderPathwaysTestManifest renders a Pathways manifest with the given head
// mode, colocated Python sidecar image, MTC ramdisk directory (empty disables
// MTC) and --mount values, failing the test on error.
func renderPathwaysTestManifest(t *testing.T, headless bool, sidecarImage, ramdiskDir string, mounts []string) string {
	t.Helper()
	manifest, err := generatePathwaysTestManifest(t, "", headless, sidecarImage, ramdiskDir, mounts)
	if err != nil {
		t.Fatalf("GeneratePathwaysManifest failed: %v", err)
	}
	return manifest
}

// generatePathwaysTestManifest is renderPathwaysTestManifest with an optional
// custom templates directory and job mutators (nil entries are skipped),
// returning the GeneratePathwaysManifest error. The workload image is set
// only when the job still has a command after the mutators run.
func generatePathwaysTestManifest(t *testing.T, customTemplatesPath string, headless bool, sidecarImage, ramdiskDir string, mounts []string, mutate ...func(*orchestrator.JobDefinition)) (string, error) {
	t.Helper()
	setupMockMachineConfig(t)
	job := orchestrator.JobDefinition{
		WorkloadName:    "pathways-test",
		NumSlices:       2,
		ClusterLocation: "us-central1",
		ComputeType:     "n2-standard-2",
		IsPathwaysJob:   true,
		RawMounts:       mounts,
		Pathways: orchestrator.PathwaysJobDefinition{
			Headless:                    headless,
			ProxyServerImage:            "proxy:latest",
			ServerImage:                 "server:latest",
			WorkerImage:                 "worker:latest",
			ColocatedPythonSidecarImage: sidecarImage,
			GCSLocation:                 "gs://my-bucket",
			HeadNodePool:                "pathways-np",
		},
		GKEMTCEnabled:          ramdiskDir != "",
		GKEMTCRamdiskDirectory: ramdiskDir,
	}
	if !headless {
		job.CommandToRun = "python3 train.py"
	}
	for _, m := range mutate {
		if m != nil {
			m(&job)
		}
	}
	image := ""
	if job.CommandToRun != "" {
		image = "test-image:latest"
	}

	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"gcloud compute machine-types describe n2-standard-2 --zone=us-central1-a --format=json": {{ExitCode: 0, Stdout: `{"guestCpus": 2}`}},
	})
	orc := newTestGKEOrchestrator(mockExec)
	orc.projectID = "mock-project"
	orc.clusterZones = []string{"us-central1-a"}
	orc.clusterDesc.NodePools = []gkeJobNodePool{
		{Name: "default-pool", Config: gkeNodePoolConfig{MachineType: "n2-standard-2"}},
	}
	orc.client.CustomTemplatesPath = customTemplatesPath
	profile, isDynamicSlicing, isStaticSlicing, err := orc.resolveHardwareRequirements(&job)
	if err != nil {
		t.Fatalf("resolveHardwareRequirements failed: %v", err)
	}
	return orc.GeneratePathwaysManifest(job, image, profile, isDynamicSlicing, isStaticSlicing)
}

// assertHeadDevShm checks that the head pod declares the in-memory dshm volume
// and that only its workload-container mounts it at /dev/shm. When wantShm is
// false (headless mode, no workload-container), neither may exist.
func assertHeadDevShm(t *testing.T, head *corev1.PodSpec, wantShm bool) {
	t.Helper()
	dshm := findPodVolume(head, "dshm")
	if wantShm && !isMemoryEmptyDir(dshm) {
		t.Errorf("pathways-head volume dshm = %+v, want an emptyDir with medium Memory", dshm)
	}
	if !wantShm && dshm != nil {
		t.Errorf("pathways-head declares volume dshm %+v, want none in headless mode", dshm)
	}

	sawWorkloadContainer := false
	for _, c := range podContainers(head) {
		var want []string
		if c.Name == "workload-container" {
			sawWorkloadContainer = true
			want = []string{"dshm"}
		}
		if got := devShmMountNames(c); !reflect.DeepEqual(got, want) {
			t.Errorf("pathways-head container %q mounts %v at /dev/shm, want %v", c.Name, got, want)
		}
	}
	if sawWorkloadContainer != wantShm {
		t.Errorf("pathways-head has workload-container = %v, want %v", sawWorkloadContainer, wantShm)
	}
}

// assertNoDevShm checks that a pod neither declares the dshm volume nor mounts
// anything at /dev/shm.
func assertNoDevShm(t *testing.T, podName string, spec *corev1.PodSpec) {
	t.Helper()
	if v := findPodVolume(spec, "dshm"); v != nil {
		t.Errorf("%s pod declares volume dshm %+v, want none", podName, v)
	}
	for _, c := range podContainers(spec) {
		if got := devShmMountNames(c); len(got) > 0 {
			t.Errorf("%s container %q mounts %v at /dev/shm, want none", podName, c.Name, got)
		}
	}
}

// assertWorkerDevShm checks that the worker pod declares the in-memory dshm
// volume only when the colocated Python sidecar is set, and that only
// colocated-python-sidecar, which runs the user's Python code, mounts it at
// /dev/shm. pathways-worker and the telemetry sidecar must not.
func assertWorkerDevShm(t *testing.T, worker *corev1.PodSpec, wantShm bool) {
	t.Helper()
	if !wantShm {
		assertNoDevShm(t, "worker", worker)
		return
	}
	if dshm := findPodVolume(worker, "dshm"); !isMemoryEmptyDir(dshm) {
		t.Errorf("worker volume dshm = %+v, want an emptyDir with medium Memory", dshm)
	}
	sawSidecar := false
	for _, c := range podContainers(worker) {
		var want []string
		if c.Name == "colocated-python-sidecar" {
			sawSidecar = true
			want = []string{"dshm"}
		}
		if got := devShmMountNames(c); !slices.Equal(got, want) {
			t.Errorf("worker container %q mounts %v at /dev/shm, want %v", c.Name, got, want)
		}
	}
	if !sawSidecar {
		t.Errorf("worker has no colocated-python-sidecar container")
	}
}

// assertUniqueVolumeNames checks that a pod declares each volume name once.
func assertUniqueVolumeNames(t *testing.T, podName string, spec *corev1.PodSpec) {
	t.Helper()
	seen := make(map[string]bool)
	for i := range spec.Volumes {
		name := spec.Volumes[i].Name
		if seen[name] {
			t.Errorf("%s pod declares volume %q more than once", podName, name)
		}
		seen[name] = true
	}
}

// TestGeneratePathwaysManifest_DevShm verifies that the containers that run
// the user's Python code get an in-memory /dev/shm instead of the container
// runtime's 64 MB default: the Pathways head's workload-container and, when set,
// the worker's colocated-python-sidecar. Data loaders such as Grain pass batches
// between processes through /dev/shm and die with SIGBUS without it. The
// Pathways proxy, resource manager and workers run Pathways binaries rather than
// user code, so they must not get the mount.
func TestGeneratePathwaysManifest_DevShm(t *testing.T) {
	tests := []struct {
		name        string
		headless    bool
		sidecar     string
		mounts      []string
		mutate      func(*orchestrator.JobDefinition)
		wantHeadShm bool
	}{
		{name: "default", wantHeadShm: true},
		{name: "with user mounts", mounts: []string{"gs://my-bucket;/data;ro", "/host/path;/host"}, wantHeadShm: true},
		{name: "with colocated python sidecar", sidecar: "sidecar:latest", wantHeadShm: true},
		{name: "headless", headless: true, wantHeadShm: false},
		{name: "headless with colocated python sidecar", headless: true, sidecar: "sidecar:latest", wantHeadShm: false},
		{name: "deploy-sps with colocated python sidecar", sidecar: "sidecar:latest", mutate: func(job *orchestrator.JobDefinition) {
			job.Pathways.DeploySPS, job.CommandToRun = true, ""
		}, wantHeadShm: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			manifest, err := generatePathwaysTestManifest(t, "", tc.headless, tc.sidecar, "", tc.mounts, tc.mutate)
			if err != nil {
				t.Fatalf("GeneratePathwaysManifest failed: %v", err)
			}
			specs := pathwaysPodSpecs(t, manifest)
			head, ok := specs["pathways-head"]
			if !ok {
				t.Fatalf("pathways-head replicatedJob not found in manifest:\n%s", manifest)
			}
			worker, ok := specs["worker"]
			if !ok {
				t.Fatalf("worker replicatedJob not found in manifest:\n%s", manifest)
			}

			assertHeadDevShm(t, head, tc.wantHeadShm)
			assertWorkerDevShm(t, worker, tc.sidecar != "")
			// dshm must not collide with volumes added by --mount, MTC or the sidecar.
			assertUniqueVolumeNames(t, "pathways-head", head)
			assertUniqueVolumeNames(t, "worker", worker)
		})
	}
}

// TestGeneratePathwaysManifest_DevShmWithTelemetrySidecar verifies that on a TPU worker pod that also runs the
// ML Diagnostics telemetry sidecar, only colocated-python-sidecar mounts /dev/shm.
func TestGeneratePathwaysManifest_DevShmWithTelemetrySidecar(t *testing.T) {
	manifest := renderTPUPathwaysEnvManifest(t, func(job *orchestrator.JobDefinition) {
		job.MLDiagnosticsEnabled, job.MLDiagnosticsImage = true, "registry.local/ai-telemetry-collector:v1"
	})
	worker := pathwaysPodSpecs(t, manifest)["worker"]
	if worker == nil {
		t.Fatalf("worker replicatedJob not found in manifest:\n%s", manifest)
	}
	if findContainer(worker, k8s.TelemetryCollectorContainerName) == nil {
		t.Fatalf("worker has no %s container:\n%s", k8s.TelemetryCollectorContainerName, manifest)
	}
	assertWorkerDevShm(t, worker, true)
	assertUniqueVolumeNames(t, "worker", worker)
}

func TestGeneratePathwaysManifest_RestartOnExitCodes(t *testing.T) {
	setupMockMachineConfig(t)
	job := orchestrator.JobDefinition{
		WorkloadName:       "pathways-exit-code-test",
		CommandToRun:       "python train.py",
		NumSlices:          2,
		ClusterLocation:    "us-central1",
		ComputeType:        "n2-standard-2",
		RestartOnExitCodes: []int{137, 143},
		Pathways: orchestrator.PathwaysJobDefinition{
			ProxyServerImage: "proxy:latest",
			ServerImage:      "server:latest",
			WorkerImage:      "worker:latest",
			GCSLocation:      "gs://my-bucket",
			HeadNodePool:     "pathways-np",
		},
	}

	mockResponses := map[string][]shell.CommandResult{
		"gcloud compute machine-types describe n2-standard-2 --zone=us-central1-a --format=json": {{ExitCode: 0, Stdout: `{"guestCpus": 2}`}},
	}
	mockExec := k8stest.NewMockExecutor(mockResponses)
	orc := newTestGKEOrchestrator(mockExec)
	orc.projectID = "mock-project"
	orc.clusterZones = []string{"us-central1-a"}
	orc.clusterDesc.NodePools = []gkeJobNodePool{
		{Name: "default-pool", Config: gkeNodePoolConfig{MachineType: "n2-standard-2"}},
	}
	profile, isDynamicSlicing, isStaticSlicing, err := orc.resolveHardwareRequirements(&job)
	if err != nil {
		t.Fatalf("resolveHardwareRequirements failed: %v", err)
	}
	manifest, err := orc.GeneratePathwaysManifest(job, "test-image:latest", profile, isDynamicSlicing, isStaticSlicing)
	if err != nil {
		t.Fatalf("GeneratePathwaysManifest failed: %v", err)
	}

	var jsDoc struct {
		Kind string `json:"kind"`
		Spec struct {
			ReplicatedJobs []struct {
				Name     string `json:"name"`
				Template struct {
					Spec struct {
						PodFailurePolicy interface{} `json:"podFailurePolicy"`
						Template         struct {
							Spec struct {
								RestartPolicy string `json:"restartPolicy"`
							} `json:"spec"`
						} `json:"template"`
					} `json:"spec"`
				} `json:"template"`
			} `json:"replicatedJobs"`
		} `json:"spec"`
	}

	if err := k8syaml.Unmarshal([]byte(manifest), &jsDoc); err != nil {
		t.Fatalf("Failed to unmarshal generated manifest: %v", err)
	}

	var headFound, workerFound bool
	for _, rj := range jsDoc.Spec.ReplicatedJobs {
		switch rj.Name {
		case "pathways-head":
			headFound = true
			if rj.Template.Spec.PodFailurePolicy == nil {
				t.Errorf("expected pathways-head to have podFailurePolicy, but was nil")
			}
			if rj.Template.Spec.Template.Spec.RestartPolicy != "Never" {
				t.Errorf("expected pathways-head restartPolicy to be Never, got %q", rj.Template.Spec.Template.Spec.RestartPolicy)
			}
		case "worker":
			workerFound = true
			if rj.Template.Spec.PodFailurePolicy != nil {
				t.Errorf("expected worker to NOT have podFailurePolicy, but got %+v", rj.Template.Spec.PodFailurePolicy)
			}
			if rj.Template.Spec.Template.Spec.RestartPolicy != "OnFailure" {
				t.Errorf("expected worker restartPolicy to be OnFailure, got %q", rj.Template.Spec.Template.Spec.RestartPolicy)
			}
		}
	}

	if !headFound {
		t.Errorf("pathways-head replicatedJob not found in manifest")
	}
	if !workerFound {
		t.Errorf("worker replicatedJob not found in manifest")
	}
}

func TestManifestGeneration_Matrix_Pathways_RestartOnExitCodes(t *testing.T) {
	setupMockMachineConfig(t)
	tests := []struct {
		name               string
		isPathways         bool
		restartOnExitCodes []int
		wantHeadPFP        bool
		wantHeadRestart    string
		wantWorkerPFP      bool
		wantWorkerRestart  string
	}{
		{
			name:               "no pathways, no restart-on-exit-codes",
			isPathways:         false,
			restartOnExitCodes: nil,
			wantHeadPFP:        false,
			wantHeadRestart:    "Never",
		},
		{
			name:               "no pathways, with restart-on-exit-codes",
			isPathways:         false,
			restartOnExitCodes: []int{137, 143},
			wantHeadPFP:        true,
			wantHeadRestart:    "Never",
		},
		{
			name:               "pathways, no restart-on-exit-codes",
			isPathways:         true,
			restartOnExitCodes: nil,
			wantHeadPFP:        false,
			wantHeadRestart:    "Never",
			wantWorkerPFP:      false,
			wantWorkerRestart:  "OnFailure",
		},
		{
			name:               "pathways, with restart-on-exit-codes",
			isPathways:         true,
			restartOnExitCodes: []int{137, 143},
			wantHeadPFP:        true,
			wantHeadRestart:    "Never",
			wantWorkerPFP:      false,
			wantWorkerRestart:  "OnFailure",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			job := orchestrator.JobDefinition{
				WorkloadName:       "matrix-test",
				CommandToRun:       "python train.py",
				NumSlices:          1,
				ClusterLocation:    "us-central1",
				ComputeType:        "n2-standard-2",
				RestartOnExitCodes: tc.restartOnExitCodes,
				IsPathwaysJob:      tc.isPathways,
			}
			if tc.isPathways {
				job.Pathways = orchestrator.PathwaysJobDefinition{
					ProxyServerImage: "proxy:latest",
					ServerImage:      "server:latest",
					WorkerImage:      "worker:latest",
					GCSLocation:      "gs://my-bucket",
					HeadNodePool:     "pathways-np",
				}
			}

			mockResponses := map[string][]shell.CommandResult{
				"gcloud compute machine-types describe n2-standard-2 --zone=us-central1-a --format=json": {{ExitCode: 0, Stdout: `{"guestCpus": 2}`}},
			}
			orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(mockResponses))
			orc.projectID = "mock-project"
			orc.clusterZones = []string{"us-central1-a"}
			orc.clusterDesc.NodePools = []gkeJobNodePool{
				{Name: "default-pool", Config: gkeNodePoolConfig{MachineType: "n2-standard-2"}},
			}

			profile, isDyn, isStat, err := orc.resolveHardwareRequirements(&job)
			if err != nil {
				t.Fatalf("resolveHardwareRequirements failed: %v", err)
			}

			var manifest string
			if tc.isPathways {
				manifest, err = orc.GeneratePathwaysManifest(job, "test-image:latest", profile, isDyn, isStat)
			} else {
				opts, prepErr := orc.PrepareManifestOptions(job, "test-image:latest", profile, isDyn, isStat)
				if prepErr != nil {
					t.Fatalf("PrepareManifestOptions failed: %v", prepErr)
				}
				manifest, err = orc.GenerateGKEManifest(opts, profile)
			}
			if err != nil {
				t.Fatalf("Failed to generate manifest: %v", err)
			}

			if valErr := ValidateJobSetManifest(manifest); valErr != nil {
				t.Fatalf("Generated manifest failed client-side validation: %v", valErr)
			}

			var jsDoc struct {
				Kind string `json:"kind"`
				Spec struct {
					ReplicatedJobs []struct {
						Name     string `json:"name"`
						Template struct {
							Spec struct {
								PodFailurePolicy interface{} `json:"podFailurePolicy"`
								Template         struct {
									Spec struct {
										RestartPolicy string `json:"restartPolicy"`
									} `json:"spec"`
								} `json:"template"`
							} `json:"spec"`
						} `json:"template"`
					} `json:"replicatedJobs"`
				} `json:"spec"`
			}
			if err := k8syaml.Unmarshal([]byte(manifest), &jsDoc); err != nil {
				t.Fatalf("Failed to unmarshal manifest: %v", err)
			}

			for _, rj := range jsDoc.Spec.ReplicatedJobs {
				hasPFP := rj.Template.Spec.PodFailurePolicy != nil
				gotRP := rj.Template.Spec.Template.Spec.RestartPolicy
				switch rj.Name {
				case "main-job", "pathways-head":
					verifyMatrixReplicatedJob(t, rj.Name, gotRP, hasPFP, tc.wantHeadPFP, tc.wantHeadRestart)
				case "worker":
					verifyMatrixReplicatedJob(t, rj.Name, gotRP, hasPFP, tc.wantWorkerPFP, tc.wantWorkerRestart)
				}
			}
		})
	}
}

func verifyMatrixReplicatedJob(t *testing.T, name, gotRP string, hasPFP, wantPFP bool, wantRP string) {
	t.Helper()
	if hasPFP != wantPFP {
		t.Errorf("%s: expected podFailurePolicy=%v, got=%v", name, wantPFP, hasPFP)
	}
	if gotRP != wantRP {
		t.Errorf("%s: expected restartPolicy=%q, got=%q", name, wantRP, gotRP)
	}
}

func TestValidateJobSetManifest(t *testing.T) {
	tests := []struct {
		name      string
		manifest  string
		expectErr bool
		errSubstr string
	}{
		{
			name: "valid JobSet with podFailurePolicy and Never restartPolicy",
			manifest: `
apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: test-jobset
spec:
  replicatedJobs:
  - name: main-job
    template:
      spec:
        podFailurePolicy:
          rules:
          - action: FailJob
            onExitCodes:
              operator: NotIn
              values: [137, 143]
        template:
          spec:
            restartPolicy: Never
`,
			expectErr: false,
		},
		{
			name: "valid JobSet without podFailurePolicy and OnFailure restartPolicy",
			manifest: `
apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: test-jobset
spec:
  replicatedJobs:
  - name: worker
    template:
      spec:
        template:
          spec:
            restartPolicy: OnFailure
`,
			expectErr: false,
		},
		{
			name: "invalid JobSet with podFailurePolicy and OnFailure restartPolicy",
			manifest: `
apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: test-jobset
spec:
  replicatedJobs:
  - name: worker
    template:
      spec:
        podFailurePolicy:
          rules:
          - action: FailJob
            onExitCodes:
              operator: NotIn
              values: [137, 143]
        template:
          spec:
            restartPolicy: OnFailure
`,
			expectErr: true,
			errSubstr: "replicatedJob \"worker\" specifies podFailurePolicy with restartPolicy \"OnFailure\"",
		},
		{
			name: "invalid JobSet with podFailurePolicy and Always restartPolicy",
			manifest: `
apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: test-jobset
spec:
  replicatedJobs:
  - name: worker
    template:
      spec:
        podFailurePolicy:
          rules:
          - action: FailJob
            onExitCodes:
              operator: NotIn
              values: [137, 143]
        template:
          spec:
            restartPolicy: Always
`,
			expectErr: true,
			errSubstr: "replicatedJob \"worker\" specifies podFailurePolicy with restartPolicy \"Always\"",
		},
		{
			name: "invalid JobSet with podFailurePolicy and omitted restartPolicy",
			manifest: `
apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: test-jobset
spec:
  replicatedJobs:
  - name: worker
    template:
      spec:
        podFailurePolicy:
          rules:
          - action: FailJob
            onExitCodes:
              operator: NotIn
              values: [137, 143]
        template:
          spec: {}
`,
			expectErr: true,
			errSubstr: "replicatedJob \"worker\" specifies podFailurePolicy with restartPolicy \"\"",
		},
		{
			name: "invalid standalone Job with podFailurePolicy and OnFailure restartPolicy",
			manifest: `
apiVersion: batch/v1
kind: Job
metadata:
  name: test-job
spec:
  podFailurePolicy:
    rules:
    - action: FailJob
      onExitCodes:
        operator: NotIn
        values: [137, 143]
  template:
    spec:
      restartPolicy: OnFailure
`,
			expectErr: true,
			errSubstr: "specifies podFailurePolicy with restartPolicy \"OnFailure\"",
		},
		{
			name: "multi-document manifest with one invalid JobSet",
			manifest: `
apiVersion: v1
kind: ConfigMap
metadata:
  name: test-cm
---
apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: test-jobset
spec:
  replicatedJobs:
  - name: bad-worker
    template:
      spec:
        podFailurePolicy:
          rules:
          - action: FailJob
        template:
          spec:
            restartPolicy: OnFailure
`,
			expectErr: true,
			errSubstr: "replicatedJob \"bad-worker\" specifies podFailurePolicy with restartPolicy \"OnFailure\"",
		},
		{
			name:      "empty manifest string",
			manifest:  "",
			expectErr: false,
		},
		{
			name:      "whitespace and comment only manifest",
			manifest:  "  \n# just a comment\n  \n",
			expectErr: false,
		},
		{
			name:      "empty multi-document YAML separators",
			manifest:  "---\n---\n",
			expectErr: false,
		},
		{
			name: "valid standalone Job with podFailurePolicy and Never restartPolicy",
			manifest: `
apiVersion: batch/v1
kind: Job
metadata:
  name: test-valid-job
spec:
  podFailurePolicy:
    rules:
    - action: FailJob
      onExitCodes:
        operator: NotIn
        values: [137, 143]
  template:
    spec:
      restartPolicy: Never
`,
			expectErr: false,
		},
		{
			name: "valid multi-document with ConfigMap and valid JobSet",
			manifest: `
apiVersion: v1
kind: ConfigMap
metadata:
  name: test-config
data:
  key: value
---
apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: test-jobset
spec:
  replicatedJobs:
  - name: pathways-head
    template:
      spec:
        podFailurePolicy:
          rules:
          - action: FailJob
            onExitCodes:
              operator: NotIn
              values: [137]
        template:
          spec:
            restartPolicy: Never
  - name: worker
    template:
      spec:
        template:
          spec:
            restartPolicy: OnFailure
`,
			expectErr: false,
		},
		{
			name: "malformed JobSet spec structure returns error",
			manifest: `
apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: malformed-jobset
spec:
  replicatedJobs:
    not: a-slice
`,
			expectErr: true,
			errSubstr: "failed to parse JobSet manifest spec",
		},
		{
			name: "malformed Job spec structure returns error",
			manifest: `
apiVersion: batch/v1
kind: Job
metadata:
  name: malformed-job
spec:
  template: "not-an-object"
`,
			expectErr: true,
			errSubstr: "failed to parse Job manifest spec",
		},
		{
			name: "document with invalid YAML syntax fails before apply",
			manifest: `
apiVersion: v1
kind: ConfigMap
data: [unclosed bracket
`,
			expectErr: true,
			errSubstr: "failed to parse manifest document",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateJobSetManifest(tc.manifest)
			if tc.expectErr {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tc.errSubstr)
				}
				if !strings.Contains(err.Error(), tc.errSubstr) {
					t.Errorf("expected error containing %q, got %q", tc.errSubstr, err.Error())
				}
			} else {
				if err != nil {
					t.Fatalf("expected no error, got: %v", err)
				}
			}
		})
	}
}

func TestSplitYAMLDocuments(t *testing.T) {
	tests := []struct {
		name      string
		input     string
		wantDocs  int
		expectErr bool
	}{
		{
			name:     "valid multi-doc stream",
			input:    "apiVersion: v1\nkind: ConfigMap\n---\napiVersion: batch/v1\nkind: Job\n",
			wantDocs: 2,
		},
		{
			name:     "leading and trailing separators",
			input:    "---\napiVersion: v1\nkind: ConfigMap\n---\napiVersion: batch/v1\nkind: Job\n---\n",
			wantDocs: 2,
		},
		{
			name:     "empty and whitespace documents between separators",
			input:    "apiVersion: v1\nkind: ConfigMap\n---\n   \n---\napiVersion: batch/v1\nkind: Job",
			wantDocs: 2,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			docs, err := k8s.SplitYAMLDocuments(tc.input)
			if tc.expectErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("expected no error, got: %v", err)
			}
			if len(docs) != tc.wantDocs {
				t.Errorf("splitYAMLDocuments() got %d docs, want %d", len(docs), tc.wantDocs)
			}
		})
	}
}

func TestWorkloadContainerCommand_PassesUserCommandVerbatim(t *testing.T) {
	userCommand := `python -c "print('hi')" && echo "$HOME" | tee out.log; exit ${PIPESTATUS[0]}`
	argv := workloadContainerCommand(userCommand)
	if len(argv) != 5 || argv[0] != "/bin/bash" || argv[1] != "-c" || argv[3] != "gcluster" {
		t.Fatalf("unexpected command structure: %q", argv)
	}
	if got := argv[4]; got != userCommand {
		t.Errorf("user command must be passed as its own argument, unmodified.\ngot:  %q\nwant: %q", got, userCommand)
	}
}

func runWorkloadCommand(t *testing.T, ctx context.Context, userCommand string) (*exec.Cmd, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	argv := workloadContainerCommand(userCommand)
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Cancel = func() error { return cmd.Process.Kill() }
	cmd.WaitDelay = 2 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("failed to start workload command: %v", err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	return cmd, &stdout, &stderr
}

func exitCode(t *testing.T, err error) int {
	t.Helper()
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("unexpected wait error: %v", err)
	}
	return exitErr.ExitCode()
}

func waitForFile(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", path)
}

func TestWorkloadContainerCommand_PreservesExitCodeAndOutput(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	cmd, stdout, stderr := runWorkloadCommand(t, ctx, `set -e; echo "hello from $0"; exit 7`)
	if got := exitCode(t, cmd.Wait()); got != 7 {
		t.Errorf("exit code = %d, want 7", got)
	}
	if !strings.Contains(stdout.String(), "hello from") {
		t.Errorf("stdout = %q, want it to contain the workload output", stdout.String())
	}
	if !strings.Contains(stderr.String(), "GCluster Start:") {
		t.Errorf("stderr = %q, want it to contain GCluster Start banner", stderr.String())
	}
	if !strings.Contains(stderr.String(), "GCluster End:") {
		t.Errorf("stderr = %q, want it to contain GCluster End banner", stderr.String())
	}
	if !strings.Contains(stderr.String(), "Exit code: 7") {
		t.Errorf("stderr = %q, want it to contain Exit code banner", stderr.String())
	}
}

func TestWorkloadContainerCommand_PreservesExitCode0(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	cmd, stdout, stderr := runWorkloadCommand(t, ctx, `echo "success output"; exit 0`)
	if got := exitCode(t, cmd.Wait()); got != 0 {
		t.Errorf("exit code = %d, want 0", got)
	}
	if !strings.Contains(stdout.String(), "success output") {
		t.Errorf("stdout = %q, want it to contain workload output", stdout.String())
	}
	if !strings.Contains(stderr.String(), "Exit code: 0") {
		t.Errorf("stderr = %q, want Exit code: 0 banner", stderr.String())
	}
}

func TestWorkloadContainerCommand_ClearsPositionalParameters(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	cmd, stdout, _ := runWorkloadCommand(t, ctx, `echo "argc: $#; arg1: ${1:-empty}"`)
	if got := exitCode(t, cmd.Wait()); got != 0 {
		t.Errorf("exit code = %d, want 0", got)
	}
	if !strings.Contains(stdout.String(), "argc: 0; arg1: empty") {
		t.Errorf("stdout = %q, want positional parameters to be cleared", stdout.String())
	}
}

func TestWorkloadContainerCommand_SIGTERMRunsCleanup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	dir := t.TempDir()
	ready := filepath.Join(dir, "ready")
	marker := filepath.Join(dir, "cleanup")
	userCommand := `set -e && set -o pipefail && set +e; ` +
		`(touch '` + ready + `'; exec sleep 300) | cat; ` +
		`BENCHMARK_EXIT_CODE=${PIPESTATUS[0]}; ` +
		`echo "cleanup ran exit=${BENCHMARK_EXIT_CODE}" > '` + marker + `'; ` +
		`exit ${BENCHMARK_EXIT_CODE}`

	cmd, _, stderr := runWorkloadCommand(t, ctx, userCommand)
	waitForFile(t, ready, 10*time.Second)
	time.Sleep(300 * time.Millisecond)

	start := time.Now()
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("failed to send SIGTERM: %v", err)
	}
	code := exitCode(t, cmd.Wait())
	elapsed := time.Since(start)

	if ctx.Err() != nil {
		t.Fatalf("workload did not exit after SIGTERM; stderr: %s", stderr.String())
	}
	if elapsed > 10*time.Second {
		t.Errorf("workload took %v to exit after SIGTERM, want prompt reaction", elapsed)
	}
	if code != 143 {
		t.Errorf("exit code = %d, want 143, got %d", code, code)
	}
	got, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("cleanup commands after benchmark did not run: %v; stderr: %s", err, stderr.String())
	}
	if want := "cleanup ran exit=143\n"; string(got) != want {
		t.Errorf("cleanup marker = %q, want %q", got, want)
	}
	if !strings.Contains(stderr.String(), "gcluster: SIGTERM received, running cleanup") {
		t.Errorf("stderr = %q, want SIGTERM notification", stderr.String())
	}
}

func TestWorkloadContainerCommand_SIGINTForwarding(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	dir := t.TempDir()
	ready := filepath.Join(dir, "ready")
	marker := filepath.Join(dir, "sigint_cleanup")
	userCommand := `set -e && set +e; ` +
		`(touch '` + ready + `'; exec sleep 300); ` +
		`echo "sigint cleanup ran exit=${PIPESTATUS[0]}" > '` + marker + `'; ` +
		`exit 130`

	cmd, _, stderr := runWorkloadCommand(t, ctx, userCommand)
	waitForFile(t, ready, 10*time.Second)
	time.Sleep(300 * time.Millisecond)

	if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatalf("failed to send SIGINT: %v", err)
	}
	_ = exitCode(t, cmd.Wait())

	if !strings.Contains(stderr.String(), "gcluster: SIGTERM received, running cleanup") {
		t.Errorf("stderr = %q, want SIGTERM notification forwarded on SIGINT", stderr.String())
	}
}

func TestWorkloadContainerCommand_SIGTERMWithoutCleanup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	dir := t.TempDir()
	ready := filepath.Join(dir, "ready")
	userCommand := `touch '` + ready + `'; exec sleep 300`

	cmd, _, stderr := runWorkloadCommand(t, ctx, userCommand)
	waitForFile(t, ready, 10*time.Second)
	time.Sleep(300 * time.Millisecond)

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("failed to send SIGTERM: %v", err)
	}
	code := exitCode(t, cmd.Wait())

	if code != 143 {
		t.Errorf("exit code = %d, want 143 for default SIGTERM termination", code)
	}
	if !strings.Contains(stderr.String(), "Exit code: 143") {
		t.Errorf("stderr = %q, want Exit code: 143 banner", stderr.String())
	}
}

func TestWorkloadContainerCommand_SIGTERMCleanupExitsZeroOverriddenTo143(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	dir := t.TempDir()
	ready := filepath.Join(dir, "ready")
	marker := filepath.Join(dir, "cleanup")
	userCommand := `set -e && set +e; ` +
		`(touch '` + ready + `'; exec sleep 300); ` +
		`echo "cleanup succeeded" > '` + marker + `'; ` +
		`exit 0`

	cmd, _, stderr := runWorkloadCommand(t, ctx, userCommand)
	waitForFile(t, ready, 10*time.Second)
	time.Sleep(300 * time.Millisecond)

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("failed to send SIGTERM: %v", err)
	}
	code := exitCode(t, cmd.Wait())

	if code != 143 {
		t.Errorf("exit code = %d, want 143 (overridden from 0 on SIGTERM), got %d", code, code)
	}
	got, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("cleanup commands did not run: %v; stderr: %s", err, stderr.String())
	}
	if want := "cleanup succeeded\n"; string(got) != want {
		t.Errorf("cleanup marker = %q, want %q", got, want)
	}
	if !strings.Contains(stderr.String(), "Exit code: 143") {
		t.Errorf("stderr = %q, want Exit code: 143 banner", stderr.String())
	}
}

func containerCommands(t *testing.T, manifest string) [][]string {
	t.Helper()
	var out [][]string
	var walk func(v interface{})
	walk = func(v interface{}) {
		switch n := v.(type) {
		case map[string]interface{}:
			for k, child := range n {
				if list, ok := child.([]interface{}); ok && k == "command" {
					var argv []string
					for _, a := range list {
						s, _ := a.(string)
						argv = append(argv, s)
					}
					out = append(out, argv)
					continue
				}
				walk(child)
			}
		case []interface{}:
			for _, child := range n {
				walk(child)
			}
		}
	}
	for _, doc := range strings.Split(manifest, "\n---\n") {
		var parsed interface{}
		if err := k8syaml.Unmarshal([]byte(doc), &parsed); err != nil {
			t.Fatalf("manifest is not valid YAML: %v\n%s", err, doc)
		}
		walk(parsed)
	}
	return out
}

func assertRendersWorkloadCommand(t *testing.T, manifest, userCommand string) {
	t.Helper()
	want := workloadContainerCommand(userCommand)
	for _, argv := range containerCommands(t, manifest) {
		if reflect.DeepEqual(argv, want) {
			return
		}
	}
	t.Errorf("no container runs workloadContainerCommand(%q).\ncommands found: %q\nmanifest:\n%s", userCommand, containerCommands(t, manifest), manifest)
}

func TestGenerateGKEManifest_UsesWorkloadContainerCommand(t *testing.T) {
	setupMockMachineConfig(t)
	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"gcloud compute machine-types describe nvidia-l4 --zone=us-central1-a --format=json": {
			{ExitCode: 0, Stdout: `{"accelerators": [{"guestAcceleratorCount": 1}]}`},
		},
	})
	orc := newTestGKEOrchestrator(mockExec)
	orc.projectID = "mock-project"
	orc.clusterDesc.NodePools = []gkeJobNodePool{{Config: gkeNodePoolConfig{MachineType: "nvidia-l4"}}}

	userCommand := "set -e\npython3 -u run.py | tee benchmark.log\necho \"done: ${PIPESTATUS[0]}\""
	manifest, err := orc.GenerateGKEManifest(k8s.ManifestOptions{
		WorkloadName:    "test-workload",
		FullImageName:   "test-image:latest",
		CommandToRun:    userCommand,
		ComputeType:     "nvidia-l4",
		MachineType:     "nvidia-l4",
		ClusterLocation: "us-central1-a",
	}, k8s.JobProfile{})
	if err != nil {
		t.Fatalf("GenerateGKEManifest failed: %v", err)
	}
	assertRendersWorkloadCommand(t, manifest, userCommand)
}

func TestGeneratePathwaysManifest_UsesWorkloadContainerCommand(t *testing.T) {
	for name, userCommand := range map[string]string{
		"single line with quotes": `pip install pathwaysutils && python -c 'import jax; print("JAX Device count:", jax.device_count())'`,
		"multi-line":              "set -e\npython3 -u train.py | tee train.log\necho \"exit: ${PIPESTATUS[0]}\"",
	} {
		t.Run(name, func(t *testing.T) {
			setupMockMachineConfig(t)
			job := orchestrator.JobDefinition{
				WorkloadName:    "pathways-test",
				CommandToRun:    userCommand,
				NumSlices:       1,
				ClusterLocation: "us-central1",
				ComputeType:     "n2-standard-2",
				Pathways: orchestrator.PathwaysJobDefinition{
					ProxyServerImage: "proxy:latest",
					ServerImage:      "server:latest",
					WorkerImage:      "worker:latest",
					GCSLocation:      "gs://my-bucket",
					HeadNodePool:     "pathways-np",
				},
			}
			mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
				"gcloud compute machine-types describe n2-standard-2 --zone=us-central1-a --format=json": {{ExitCode: 0, Stdout: `{"guestCpus": 2}`}},
			})
			orc := newTestGKEOrchestrator(mockExec)
			orc.projectID = "mock-project"
			orc.clusterZones = []string{"us-central1-a"}
			orc.clusterDesc.NodePools = []gkeJobNodePool{
				{Name: "default-pool", Config: gkeNodePoolConfig{MachineType: "n2-standard-2"}},
			}
			profile, isDynamicSlicing, isStaticSlicing, err := orc.resolveHardwareRequirements(&job)
			if err != nil {
				t.Fatalf("resolveHardwareRequirements failed: %v", err)
			}
			manifest, err := orc.GeneratePathwaysManifest(job, "test-image:latest", profile, isDynamicSlicing, isStaticSlicing)
			if err != nil {
				t.Fatalf("GeneratePathwaysManifest failed: %v", err)
			}
			assertRendersWorkloadCommand(t, manifest, userCommand)
		})
	}
}

func TestGeneratePathwaysManifest(t *testing.T) {
	setupMockMachineConfig(t)
	job := orchestrator.JobDefinition{
		WorkloadName:    "pathways-test",
		CommandToRun:    "echo hello",
		NumSlices:       2,
		ClusterLocation: "us-central1",
		ComputeType:     "n2-standard-2",
		Pathways: orchestrator.PathwaysJobDefinition{
			ProxyServerImage: "proxy:latest",
			ServerImage:      "server:latest",
			WorkerImage:      "worker:latest",
			GCSLocation:      "gs://my-bucket",
			HeadNodePool:     "pathways-np",
		},
	}

	mockResponses := map[string][]shell.CommandResult{
		"gcloud compute machine-types describe n2-standard-2 --zone=us-central1-a --format=json": {{ExitCode: 0, Stdout: `{"guestCpus": 2}`}},
	}
	mockExec := k8stest.NewMockExecutor(mockResponses)
	orc := newTestGKEOrchestrator(mockExec)
	orc.projectID = "mock-project"
	orc.clusterZones = []string{"us-central1-a"}
	orc.clusterDesc.NodePools = []gkeJobNodePool{
		{Name: "default-pool", Config: gkeNodePoolConfig{MachineType: "n2-standard-2"}},
	}
	profile, isDynamicSlicing, isStaticSlicing, err := orc.resolveHardwareRequirements(&job)
	if err != nil {
		t.Fatalf("resolveHardwareRequirements failed: %v", err)
	}
	manifest, err := orc.GeneratePathwaysManifest(job, "test-image:latest", profile, isDynamicSlicing, isStaticSlicing)
	if err != nil {
		t.Fatalf("generatePathwaysManifest failed: %v", err)
	}

	expectedSubstrs := []string{
		"name: pathways-test",
		"replicas: 2",
		"image: proxy:latest",
		"--gcs_scratch_location=gs://my-bucket",
		"cloud.google.com/gke-nodepool: pathways-np",
		"completionMode: Indexed",
		"alpha.jobset.sigs.k8s.io/exclusive-topology: kubernetes.io/hostname",
		"MEGASCALE_GRPC_ENABLE_XOR_TRACER",
		`cpu: "8"`,
		`memory: "32Gi"`,
		"restartStrategy: BlockingRecreate",
		"privileged: true",
		`cpu: "2"`,
		`memory: "8Gi"`,
		`kill -TERM -- \"-$child\"`,
		`echo \"Exit code: $rc\"`,
		"name: shared-tmp",
		"hostPath:",
		"path: /tmp",
		"type: DirectoryOrCreate",
		"mountPath: /tmp",
		"kueue.x-k8s.io/safe-to-forcefully-delete: \"true\"",
		"cloud.google.com/skip-tpu-webhook-check: \"true\"",
		"backoffLimitPerIndex: 0",
		"podReplacementPolicy: Failed",
		"maxFailedIndexes: 0",
	}

	for _, substr := range expectedSubstrs {
		if !strings.Contains(manifest, substr) {
			t.Errorf("manifest missing expected substring %q", substr)
		}
	}

	gotReplicatedAnnotations := jobSetReplicatedJobAnnotations(t, manifest)
	if got := gotReplicatedAnnotations["pathways-head"]["alpha.jobset.sigs.k8s.io/exclusive-topology"]; got != "kubernetes.io/hostname" {
		t.Errorf("pathways-head exclusive-topology = %q, want %q", got, "kubernetes.io/hostname")
	}
	if got := gotReplicatedAnnotations["worker"]["alpha.jobset.sigs.k8s.io/exclusive-topology"]; got != "kubernetes.io/hostname" {
		t.Errorf("single-node worker exclusive-topology = %q, want %q", got, "kubernetes.io/hostname")
	}
}

func assertPathwaysHeadResources(t *testing.T, manifest string, wantReqs map[string]corev1.ResourceList) {
	t.Helper()
	specs := pathwaysPodSpecs(t, manifest)
	head, ok := specs["pathways-head"]
	if !ok {
		t.Fatalf("pathways-head replicatedJob not found in manifest:\n%s", manifest)
	}
	containers := podContainers(head)
	if len(containers) != len(wantReqs) {
		t.Fatalf("pathways-head container count = %d, want %d", len(containers), len(wantReqs))
	}
	for _, c := range containers {
		wantReq, ok := wantReqs[c.Name]
		if !ok {
			t.Errorf("unexpected container %q in pathways-head", c.Name)
			continue
		}
		if diff := cmp.Diff(corev1.ResourceList(nil), c.Resources.Limits, quantityCmpOpt, cmpopts.EquateEmpty()); diff != "" {
			t.Errorf("container %q limits mismatch (-want +got):\n%s", c.Name, diff)
		}
		if diff := cmp.Diff(wantReq, c.Resources.Requests, quantityCmpOpt, cmpopts.EquateEmpty()); diff != "" {
			t.Errorf("container %q requests mismatch (-want +got):\n%s", c.Name, diff)
		}
	}
}

func TestGeneratePathwaysManifest_HeadContainerResources(t *testing.T) {
	tests := []struct {
		name     string
		headless bool
		mutate   func(*orchestrator.JobDefinition)
		wantReqs map[string]corev1.ResourceList
	}{
		{
			name:     "default with workload-container",
			headless: false,
			wantReqs: map[string]corev1.ResourceList{
				"pathways-proxy": {
					corev1.ResourceCPU:    resource.MustParse("8"),
					corev1.ResourceMemory: resource.MustParse("32Gi"),
				},
				"pathways-rm": {
					corev1.ResourceCPU:    resource.MustParse("2"),
					corev1.ResourceMemory: resource.MustParse("8Gi"),
				},
				"workload-container": {
					corev1.ResourceCPU:    resource.MustParse("2"),
					corev1.ResourceMemory: resource.MustParse("8Gi"),
				},
			},
		},
		{
			name:     "headless",
			headless: true,
			wantReqs: map[string]corev1.ResourceList{
				"pathways-proxy": {
					corev1.ResourceCPU:    resource.MustParse("8"),
					corev1.ResourceMemory: resource.MustParse("32Gi"),
				},
				"pathways-rm": {
					corev1.ResourceCPU:    resource.MustParse("2"),
					corev1.ResourceMemory: resource.MustParse("8Gi"),
				},
			},
		},
		{
			name:     "deploy-sps",
			headless: false,
			mutate: func(j *orchestrator.JobDefinition) {
				j.Pathways.DeploySPS = true
				j.CommandToRun = ""
			},
			wantReqs: map[string]corev1.ResourceList{
				"pathways-rm": {
					corev1.ResourceCPU:    resource.MustParse("2"),
					corev1.ResourceMemory: resource.MustParse("8Gi"),
				},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			manifest, err := generatePathwaysTestManifest(t, "", tc.headless, "", "", nil, tc.mutate)
			if err != nil {
				t.Fatalf("GeneratePathwaysManifest failed: %v", err)
			}
			assertPathwaysHeadResources(t, manifest, tc.wantReqs)
		})
	}
}

// findContainer returns the init or regular container with the given name, or nil.
func findContainer(spec *corev1.PodSpec, name string) *corev1.Container {
	for _, c := range podContainers(spec) {
		if c.Name == name {
			return c
		}
	}
	return nil
}

// envValues returns every value set for the named env var on a container, in
// order, so callers can also detect duplicates.
func envValues(c *corev1.Container, name string) []string {
	var values []string
	for _, e := range c.Env {
		if e.Name == name {
			values = append(values, e.Value)
		}
	}
	return values
}

// TestGeneratePathwaysManifest_GoldenYAMLAlignment covers the fields aligned
// with the Cloud Pathways golden JobSet YAMLs (pathwaysutils PathwaysJobSet).
func TestGeneratePathwaysManifest_GoldenYAMLAlignment(t *testing.T) {
	tests := []struct {
		name     string
		headless bool
	}{
		{name: "batch"},
		{name: "headless", headless: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			manifest := renderPathwaysTestManifest(t, tc.headless, "", "", nil)
			specs := pathwaysPodSpecs(t, manifest)
			head := specs["pathways-head"]
			if head == nil {
				t.Fatalf("pathways-head replicatedJob not found in manifest:\n%s", manifest)
			}

			// The resource manager starts before the proxy that connects to it.
			headContainers := head.InitContainers
			if tc.headless {
				headContainers = head.Containers
			}
			var names []string
			for _, c := range headContainers {
				names = append(names, c.Name)
			}
			if want := []string{"pathways-rm", "pathways-proxy"}; !reflect.DeepEqual(names, want) {
				t.Errorf("pathways-head system containers = %v, want %v", names, want)
			}

			if !tc.headless {
				workload := findContainer(head, "workload-container")
				if workload == nil {
					t.Fatalf("workload-container not found in manifest:\n%s", manifest)
				}
				if got := envValues(workload, "JAX_BACKEND_TARGET"); !reflect.DeepEqual(got, []string{"grpc://localhost:29000"}) {
					t.Errorf("workload-container JAX_BACKEND_TARGET = %v, want [grpc://localhost:29000]", got)
				}
			}
		})
	}
}

// volumeMountPaths maps each volume a container mounts to its mount path.
func volumeMountPaths(c *corev1.Container) map[string]string {
	paths := make(map[string]string, len(c.VolumeMounts))
	for _, m := range c.VolumeMounts {
		paths[m.Name] = m.MountPath
	}
	return paths
}

// assertNoPodVolumes checks that a pod neither declares nor mounts the named volumes.
func assertNoPodVolumes(t *testing.T, podName string, spec *corev1.PodSpec, names ...string) {
	t.Helper()
	if spec == nil {
		t.Fatalf("%s replicatedJob not found in manifest", podName)
	}
	for _, name := range names {
		if v := findPodVolume(spec, name); v != nil {
			t.Errorf("%s pod declares volume %q (%+v), want none", podName, name, v)
		}
		for _, c := range podContainers(spec) {
			if _, ok := volumeMountPaths(c)[name]; ok {
				t.Errorf("%s container %q mounts volume %q, want none", podName, c.Name, name)
			}
		}
	}
}

// expectedWorkerMounts returns the mounts the built-in Pathways worker volumes add to a container.
func expectedWorkerMounts(ramdiskDir string, sidecarShm bool) map[string]string {
	want := map[string]string{"shared-tmp": "/tmp"}
	if ramdiskDir != "" {
		want["cache"] = ramdiskDir
	}
	if sidecarShm {
		want["sidecar-shared-memory"] = "/tmp/sidecar"
	}
	return want
}

// expectedSidecarMounts returns the mounts the built-in Pathways worker volumes add to colocated-python-sidecar,
// which also gets the in-memory /dev/shm.
func expectedSidecarMounts(ramdiskDir string) map[string]string {
	want := expectedWorkerMounts(ramdiskDir, true)
	want["dshm"] = "/dev/shm"
	return want
}

// assertWorkerCacheVolume checks that the worker declares the MTC CSI cache volume only when ramdiskDir is set.
func assertWorkerCacheVolume(t *testing.T, worker *corev1.PodSpec, ramdiskDir string) {
	t.Helper()
	v := findPodVolume(worker, "cache")
	if ramdiskDir == "" {
		if v != nil {
			t.Errorf("worker declares volume cache (%+v) without MTC", v)
		}
		return
	}
	if v == nil || v.CSI == nil || v.CSI.Driver != multitierCheckpointCSIDriver {
		t.Errorf("worker volume cache = %+v, want a CSI volume with driver %s", v, multitierCheckpointCSIDriver)
	}
}

// assertWorkerMTCVolumes checks the worker's MTC cache and colocated-sidecar volumes, their mounts and the sidecar shm flag.
func assertWorkerMTCVolumes(t *testing.T, worker *corev1.PodSpec, ramdiskDir string, wantSidecar bool) {
	t.Helper()
	if worker == nil {
		t.Fatalf("worker replicatedJob not found in manifest")
	}
	assertWorkerCacheVolume(t, worker, ramdiskDir)
	if got := isMemoryEmptyDir(findPodVolume(worker, "sidecar-shared-memory")); got != wantSidecar {
		t.Errorf("worker declares in-memory sidecar-shared-memory volume = %v, want %v", got, wantSidecar)
	}
	sidecar := findContainer(worker, "colocated-python-sidecar")
	if got := sidecar != nil; got != wantSidecar {
		t.Errorf("worker has colocated-python-sidecar container = %v, want %v", got, wantSidecar)
	}
	if sidecar != nil {
		if diff := cmp.Diff(expectedSidecarMounts(ramdiskDir), volumeMountPaths(sidecar)); diff != "" {
			t.Errorf("colocated-python-sidecar volume mounts mismatch (-want +got):\n%s", diff)
		}
	}

	pw := findContainer(worker, "pathways-worker")
	if pw == nil {
		t.Fatalf("worker pod has no pathways-worker container")
	}
	if diff := cmp.Diff(expectedWorkerMounts(ramdiskDir, wantSidecar), volumeMountPaths(pw)); diff != "" {
		t.Errorf("pathways-worker volume mounts mismatch (-want +got):\n%s", diff)
	}
	const shmFlag = "--cloud_pathways_sidecar_shm_directory=/tmp/sidecar"
	if got := slices.Contains(pw.Args, shmFlag); got != wantSidecar {
		t.Errorf("pathways-worker args contain %s = %v, want %v", shmFlag, got, wantSidecar)
	}
}

// TestGeneratePathwaysManifest_MTC verifies that MTC volumes are only declared and mounted on Pathways worker pods.
func TestGeneratePathwaysManifest_MTC(t *testing.T) {
	tests := []struct {
		name       string
		headless   bool
		sidecar    string
		ramdiskDir string // empty disables MTC
	}{
		{name: "with colocated python sidecar", sidecar: "sidecar:latest", ramdiskDir: "/tmp/mtc_checkpoints"},
		{name: "without colocated python sidecar", ramdiskDir: "/tmp/mtc_checkpoints"},
		{name: "headless", headless: true, ramdiskDir: "/tmp/mtc_checkpoints"},
		{name: "ramdisk path with YAML comment character", sidecar: "sidecar:latest", ramdiskDir: "/tmp/mtc #1"},
		{name: "MTC disabled with colocated python sidecar", sidecar: "sidecar:latest"},
		{name: "MTC disabled without colocated python sidecar"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			specs := pathwaysPodSpecs(t, renderPathwaysTestManifest(t, tc.headless, tc.sidecar, tc.ramdiskDir, nil))
			assertNoPodVolumes(t, "pathways-head", specs["pathways-head"], "cache", "sidecar-shared-memory")
			assertWorkerMTCVolumes(t, specs["worker"], tc.ramdiskDir, tc.sidecar != "")
			assertUniqueVolumeNames(t, "worker", specs["worker"])
		})
	}
}

// TestGeneratePathwaysManifest_ColocatedSidecarUserMounts verifies that user
// --mount volumes are mounted inside colocated-python-sidecar alongside
// pathways-worker and workload-container.
func TestGeneratePathwaysManifest_ColocatedSidecarUserMounts(t *testing.T) {
	mounts := []string{
		"gs://my-bucket;/data;ro",
		"/host/path;/host",
		"custom-pvc;/mnt/pvc;rw",
	}
	tests := []struct {
		name       string
		headless   bool
		ramdiskDir string
	}{
		{name: "batch without MTC"},
		{name: "batch with MTC", ramdiskDir: "/tmp/mtc_checkpoints"},
		{name: "headless with MTC", headless: true, ramdiskDir: "/tmp/mtc_checkpoints"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			manifest := renderPathwaysTestManifest(t, tc.headless, "sidecar:latest", tc.ramdiskDir, mounts)
			if err := ValidateJobSetManifest(manifest); err != nil {
				t.Fatalf("ValidateJobSetManifest failed: %v\n%s", err, manifest)
			}

			specs := pathwaysPodSpecs(t, manifest)
			worker := specs["worker"]
			if worker == nil {
				t.Fatalf("worker replicatedJob not found in manifest")
			}

			wantWorker := expectedWorkerMounts(tc.ramdiskDir, true)
			wantWorker["vol-0"] = "/data"
			wantWorker["vol-1"] = "/host"
			wantWorker["vol-2"] = "/mnt/pvc"
			wantSidecar := maps.Clone(wantWorker)
			wantSidecar["dshm"] = "/dev/shm"

			for cName, want := range map[string]map[string]string{"colocated-python-sidecar": wantSidecar, "pathways-worker": wantWorker} {
				c := findContainer(worker, cName)
				if c == nil {
					t.Fatalf("worker container %q not found", cName)
				}
				if diff := cmp.Diff(want, volumeMountPaths(c)); diff != "" {
					t.Errorf("%s volume mounts mismatch (-want +got):\n%s", cName, diff)
				}
			}

			if !tc.headless {
				head := specs["pathways-head"]
				wc := findContainer(head, "workload-container")
				if wc == nil {
					t.Fatalf("workload-container not found in pathways-head")
				}
				gotHeadMounts := volumeMountPaths(wc)
				for vol, wantPath := range map[string]string{"vol-0": "/data", "vol-1": "/host", "vol-2": "/mnt/pvc"} {
					if gotHeadMounts[vol] != wantPath {
						t.Errorf("workload-container mount %q = %q, want %q", vol, gotHeadMounts[vol], wantPath)
					}
				}
			}
		})
	}
}

func TestGenerateManifest_CustomGCSFusePVCAnnotation(t *testing.T) {
	setupMockMachineConfig(t)
	mockResponses := map[string][]shell.CommandResult{
		"gcloud compute machine-types describe n2-standard-2 --zone=us-central1-a --format=json": {
			{ExitCode: 0, Stdout: `{"guestCpus": 2}`},
			{ExitCode: 0, Stdout: `{"guestCpus": 2}`},
		},
	}
	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(mockResponses))
	orc.client.KubeClient = &k8stest.MockKubeClient{
		Namespace: "default",
		Objects: map[string][]unstructured.Unstructured{
			"persistentvolumeclaims": {k8stest.PVCObject("default", "ub-verify-dataset-pvc", "ub-verify-dataset-pv", "", "")},
			"persistentvolumes":      {testPVObject("ub-verify-dataset-pv", gcsFuseCSIDriver)},
		},
	}
	orc.projectID = "mock-project"
	orc.clusterZones = []string{"us-central1-a"}
	orc.clusterDesc.NodePools = []gkeJobNodePool{
		{Name: "default-pool", Config: gkeNodePoolConfig{MachineType: "n2-standard-2"}},
	}

	job := orchestrator.JobDefinition{
		WorkloadName:    "gcsfuse-pvc-job",
		CommandToRun:    "python3 train.py",
		NumSlices:       1,
		ClusterLocation: "us-central1-a",
		ComputeType:     "n2-standard-2",
		RawMounts:       []string{"ub-verify-dataset-pvc;/data;ro"},
		Pathways: orchestrator.PathwaysJobDefinition{
			ProxyServerImage:            "proxy:latest",
			ServerImage:                 "server:latest",
			WorkerImage:                 "worker:latest",
			ColocatedPythonSidecarImage: "sidecar:latest",
			GCSLocation:                 "gs://my-bucket",
			HeadNodePool:                "pathways-np",
		},
	}

	profile, isDyn, isStat, err := orc.resolveHardwareRequirements(&job)
	if err != nil {
		t.Fatalf("resolveHardwareRequirements failed: %v", err)
	}

	opts, err := orc.PrepareManifestOptions(job, "test-image:latest", profile, isDyn, isStat)
	if err != nil {
		t.Fatalf("PrepareManifestOptions failed: %v", err)
	}
	stdManifest, err := orc.GenerateGKEManifest(opts, profile)
	if err != nil {
		t.Fatalf("GenerateGKEManifest failed: %v", err)
	}
	if !strings.Contains(stdManifest, `gke-gcsfuse/volumes: "true"`) {
		t.Errorf("standard JobSet manifest missing gke-gcsfuse/volumes annotation:\n%s", stdManifest)
	}

	pwJob := job
	pwJob.IsPathwaysJob = true
	pwManifest, err := orc.GeneratePathwaysManifest(pwJob, "test-image:latest", profile, isDyn, isStat)
	if err != nil {
		t.Fatalf("GeneratePathwaysManifest failed: %v", err)
	}
	if got := strings.Count(pwManifest, `gke-gcsfuse/volumes: "true"`); got != 2 {
		t.Errorf("Pathways JobSet manifest has %d occurrences of gke-gcsfuse/volumes annotation, want 2 (head + worker):\n%s", got, pwManifest)
	}
}

func TestGeneratePathwaysManifest_MTCRejectsStaleCustomTemplate(t *testing.T) {
	tests := []struct {
		name        string
		tmplContent string
		sidecar     string
		wantErr     string
	}{
		{
			name:        "missing worker and MTC volume entirely",
			tmplContent: "apiVersion: jobset.x-k8s.io/v1alpha2\nkind: JobSet\nmetadata:\n  name: stale\n",
			wantErr:     "no worker replicatedJob",
		},
		{
			name: "driver string only in YAML comment",
			tmplContent: `apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: comment-only
# multitier-checkpoint.csi.storage.gke.io
spec:
  replicatedJobs:
  - name: worker
    template:
      spec:
        template:
          spec:
            containers:
            - name: pathways-worker
`,
			wantErr: "no multitier-checkpoint.csi.storage.gke.io volume on worker pods",
		},
		{
			name: "MTC volume declared on pathways-head instead of worker",
			tmplContent: `apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: head-mtc
spec:
  replicatedJobs:
  - name: pathways-head
    template:
      spec:
        template:
          spec:
            volumes:
            - name: cache
              csi:
                driver: multitier-checkpoint.csi.storage.gke.io
            containers:
            - name: workload-container
              volumeMounts:
              - name: cache
                mountPath: /tmp/mtc_checkpoints
  - name: worker
    template:
      spec:
        template:
          spec:
            containers:
            - name: pathways-worker
`,
			wantErr: "pathways-head declares a multitier-checkpoint.csi.storage.gke.io volume",
		},
		{
			name: "worker declares MTC volume but pathways-worker does not mount it at ramdisk dir",
			tmplContent: `apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: worker-unmounted
spec:
  replicatedJobs:
  - name: worker
    template:
      spec:
        template:
          spec:
            volumes:
            - name: cache
              csi:
                driver: multitier-checkpoint.csi.storage.gke.io
            containers:
            - name: pathways-worker
              volumeMounts:
              - name: cache
                mountPath: /wrong/path
`,
			wantErr: `container "pathways-worker" does not mount multitier-checkpoint.csi.storage.gke.io volume "cache" at "/tmp/mtc_checkpoints"`,
		},
		{
			name:    "colocated-python-sidecar does not mount MTC volume when sidecar is enabled",
			sidecar: "sidecar:latest",
			tmplContent: `apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: sidecar-unmounted
spec:
  replicatedJobs:
  - name: worker
    template:
      spec:
        template:
          spec:
            volumes:
            - name: cache
              csi:
                driver: multitier-checkpoint.csi.storage.gke.io
            containers:
            - name: colocated-python-sidecar
            - name: pathways-worker
              volumeMounts:
              - name: cache
                mountPath: /tmp/mtc_checkpoints
`,
			wantErr: `container "colocated-python-sidecar" does not mount multitier-checkpoint.csi.storage.gke.io volume "cache" at "/tmp/mtc_checkpoints"`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "pathways_jobset.tmpl"), []byte(tc.tmplContent), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := generatePathwaysTestManifest(t, dir, false, tc.sidecar, "/tmp/mtc_checkpoints", nil)
			if err == nil {
				t.Fatalf("GeneratePathwaysManifest() succeeded, want error containing %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) || !strings.Contains(err.Error(), "re-extract pathways_jobset.tmpl") {
				t.Fatalf("GeneratePathwaysManifest() error = %v, want substring %q and hint to re-extract pathways_jobset.tmpl", err, tc.wantErr)
			}
		})
	}
}

func TestValidateJobSetManifest_PodSpecVolumes(t *testing.T) {
	tests := []struct {
		name     string
		manifest string
		wantErr  string
	}{
		{
			name: "valid JobSet volumes and mounts",
			manifest: `apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
spec:
  replicatedJobs:
  - name: slice-job
    template:
      spec:
        template:
          spec:
            volumes:
            - name: dshm
              emptyDir:
                medium: Memory
            containers:
            - name: workload-container
              volumeMounts:
              - name: dshm
                mountPath: /dev/shm
`,
		},
		{
			name: "JobSet mounts undefined volume",
			manifest: `apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
spec:
  replicatedJobs:
  - name: slice-job
    template:
      spec:
        template:
          spec:
            containers:
            - name: workload-container
              volumeMounts:
              - name: missing-vol
                mountPath: /mnt/data
`,
			wantErr: `replicatedJob "slice-job" container "workload-container" mounts undefined volume "missing-vol" at "/mnt/data"`,
		},
		{
			name: "JobSet declares duplicate volume name",
			manifest: `apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
spec:
  replicatedJobs:
  - name: slice-job
    template:
      spec:
        template:
          spec:
            volumes:
            - name: cache
              emptyDir: {}
            - name: cache
              emptyDir: {}
`,
			wantErr: `replicatedJob "slice-job" declares duplicate volume "cache"`,
		},
		{
			name: "JobSet container has duplicate volumeMount path",
			manifest: `apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
spec:
  replicatedJobs:
  - name: slice-job
    template:
      spec:
        template:
          spec:
            volumes:
            - name: vol-a
              emptyDir: {}
            - name: vol-b
              emptyDir: {}
            containers:
            - name: workload-container
              volumeMounts:
              - name: vol-a
                mountPath: /mnt/shared
              - name: vol-b
                mountPath: /mnt/shared
`,
			wantErr: `replicatedJob "slice-job" container "workload-container" has duplicate volumeMount path "/mnt/shared"`,
		},
		{
			name: "Job mounts undefined volume",
			manifest: `apiVersion: batch/v1
kind: Job
spec:
  template:
    spec:
      containers:
      - name: workload-container
        volumeMounts:
        - name: missing
          mountPath: /data
`,
			wantErr: `invalid Job manifest: container "workload-container" mounts undefined volume "missing" at "/data"`,
		},
		{
			name: "JobSet initContainer mounts undefined volume",
			manifest: `apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
spec:
  replicatedJobs:
  - name: slice-job
    template:
      spec:
        template:
          spec:
            initContainers:
            - name: init-setup
              volumeMounts:
              - name: missing-init-vol
                mountPath: /init
`,
			wantErr: `replicatedJob "slice-job" container "init-setup" mounts undefined volume "missing-init-vol" at "/init"`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateJobSetManifest(tc.manifest)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("ValidateJobSetManifest() unexpected error = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("ValidateJobSetManifest() error = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestGeneratePathwaysManifest_DynamicSlicing(t *testing.T) {
	setupMockMachineConfig(t)
	job := orchestrator.JobDefinition{
		WorkloadName:    "pathways-test",
		CommandToRun:    "echo hello",
		NumSlices:       2,
		ClusterLocation: "us-central1-a",
		ComputeType:     "tpu7x-standard-4t",
		Topology:        "4x4x4",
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
	mockExec := k8stest.NewMockExecutor(mockResponses)
	orc := newTestGKEOrchestrator(mockExec)
	orc.client.KubeClient = &k8stest.MockKubeClient{
		Namespace: "default",
		Objects: map[string][]unstructured.Unstructured{
			"topologies":      {testTopologyObject("tpu-topology", "cloud.google.com/gke-tpu-partition-4x4x4-id")},
			"admissionchecks": {testAdmissionCheckObject("slice-ac", "accelerator.gke.io/slice")},
			"nodes":           {testTPUNodeObject("n-0", "tpu7x", "8x8x8")},
		},
	}
	orc.projectID = "mock-project"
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
	if !isDynamicSlicing {
		t.Fatalf("Expected isDynamicSlicing to be true")
	}

	manifest, err := orc.GeneratePathwaysManifest(job, "test-image:latest", profile, isDynamicSlicing, isStaticSlicing)
	if err != nil {
		t.Fatalf("GeneratePathwaysManifest failed: %v", err)
	}

	// 1. Manifest must NOT contain strict NodeSelector topology
	if strings.Contains(manifest, "cloud.google.com/gke-tpu-topology: 4x4x4") {
		t.Errorf("Expected manifest to NOT contain strict nodeSelector topology, but it was found\nManifest: %s", manifest)
	}

	// 2. Kueue TAS annotations must be present under pathways worker replicatedJob template annotations
	expectedSubstrs := []string{
		"kueue.x-k8s.io/podset-slice-required-topology: cloud.google.com/gke-tpu-partition-4x4x4-id",
		"cloud.google.com/gke-tpu-slice-topology: 4x4x4",
	}
	for _, substr := range expectedSubstrs {
		if !strings.Contains(manifest, substr) {
			t.Errorf("manifest missing expected substring %q\nManifest: %s", substr, manifest)
		}
	}

	// 3. Worker replicatedJob must NOT set exclusive-topology when dynamic slicing is active
	gotReplicatedAnnotations := jobSetReplicatedJobAnnotations(t, manifest)
	if got, exists := gotReplicatedAnnotations["worker"]["alpha.jobset.sigs.k8s.io/exclusive-topology"]; exists {
		t.Errorf("dynamic-slicing worker exclusive-topology = %q, want omitted", got)
	}
}

func TestGeneratePathwaysManifest_CustomEnv(t *testing.T) {
	setupMockMachineConfig(t)
	job := orchestrator.JobDefinition{
		WorkloadName:    "pathways-env-job",
		CommandToRun:    "echo hello",
		ComputeType:     "tpu-v5-lite-podslice",
		ClusterLocation: "us-central1-a",
		IsPathwaysJob:   true,
		Pathways: orchestrator.PathwaysJobDefinition{
			ProxyServerImage: "proxy:latest",
			ServerImage:      "server:latest",
			WorkerImage:      "worker:latest",
			GCSLocation:      "gs://my-bucket",
		},
		Env: map[string]string{
			"PATHWAYS_UNSAFE_UNSAFE_OVERRIDE_GRPC_CREDENTIALS": "grpc_insecure_override",
		},
	}

	mockResponses := map[string][]shell.CommandResult{
		"gcloud compute machine-types describe tpu-v5-lite-podslice --zone=us-central1-a --format=json": {{ExitCode: 0, Stdout: `{"accelerators": [{"guestAcceleratorCount": 4, "guestAcceleratorType": "tpu-v5-lite-podslice"}]}`}},
	}
	mockExec := k8stest.NewMockExecutor(mockResponses)
	orc := newTestGKEOrchestrator(mockExec)
	orc.client.KubeClient = &k8stest.MockKubeClient{
		Namespace: "default",
		Objects: map[string][]unstructured.Unstructured{
			"nodes": {testTPUNodeObject("n-0", "tpu-v5-lite-podslice", "16x16")},
		},
	}
	orc.projectID = "mock-project"
	orc.clusterDesc.NodePools = []gkeJobNodePool{
		{Config: gkeNodePoolConfig{MachineType: "tpu-v5-lite-podslice"}},
	}

	profile, isDynamicSlicing, isStaticSlicing, err := orc.resolveHardwareRequirements(&job)
	if err != nil {
		t.Fatalf("resolveHardwareRequirements failed: %v", err)
	}

	manifest, err := orc.GeneratePathwaysManifest(job, "test-image:latest", profile, isDynamicSlicing, isStaticSlicing)
	if err != nil {
		t.Fatalf("GeneratePathwaysManifest failed: %v", err)
	}

	// The custom environment variables must be present only in the workload-container container spec
	expectedLines := []string{
		`- name: PATHWAYS_UNSAFE_UNSAFE_OVERRIDE_GRPC_CREDENTIALS`,
		`  value: "grpc_insecure_override"`,
	}
	for _, line := range expectedLines {
		count := strings.Count(manifest, line)
		// We expect it to appear exactly once: in the workload-container
		if count != 1 {
			t.Errorf("expected line %q to appear exactly 1 time in manifest, got %d. Manifest:\n%s", line, count, manifest)
		}
	}
}

// renderTPUPathwaysEnvManifest renders a verbose two-slice TPU Pathways job with the colocated Python sidecar,
// after applying the mutators (nil entries are skipped). The workload image is set only when the job still has
// a command.
func renderTPUPathwaysEnvManifest(t *testing.T, mutate ...func(*orchestrator.JobDefinition)) string {
	t.Helper()
	setupMockMachineConfig(t)
	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"gcloud compute machine-types describe tpu-v6e-slice --zone=us-central1-a --format=json": {
			{ExitCode: 0, Stdout: `{"guestCpus": 112, "memoryMb": 196608, "accelerators": [{"guestAcceleratorCount": 4, "guestAcceleratorType": "tpu-v6e-slice"}]}`},
		},
	}))
	orc.clusterZones = []string{"us-central1-a"}
	job := orchestrator.JobDefinition{
		WorkloadName:    "pw-env",
		CommandToRun:    "python3 train.py",
		ComputeType:     "v6e-4",
		MachineType:     "tpu-v6e-slice",
		Topology:        "2x2",
		NumSlices:       2,
		NodesPerSlice:   1,
		ClusterLocation: "us-central1-a",
		Verbose:         true,
		IsPathwaysJob:   true,
		Pathways: orchestrator.PathwaysJobDefinition{
			GCSLocation:                 "gs://pw-bkt",
			HeadNodePool:                "cpu-np",
			ColocatedPythonSidecarImage: "registry.local/colocated-python:v1",
		},
	}
	for _, m := range mutate {
		if m != nil {
			m(&job)
		}
	}
	image := ""
	if job.CommandToRun != "" {
		image = "registry.local/jax:v1"
	}
	manifest, err := orc.GeneratePathwaysManifest(job, image, k8s.JobProfile{CapacityCount: 4}, false, false)
	if err != nil {
		t.Fatalf("GeneratePathwaysManifest failed: %v", err)
	}
	return manifest
}

// TestGeneratePathwaysManifest_UserEnvReplacesEveryTemplateDefault sets, one user env list at a time, every env
// name gcluster renders into the containers that list feeds, in every Pathways head mode. Each name must then
// appear once with the user's value, and no other container may change.
func TestGeneratePathwaysManifest_UserEnvReplacesEveryTemplateDefault(t *testing.T) {
	for _, mode := range []struct {
		name      string
		telemetry bool
		mutate    func(*orchestrator.JobDefinition)
	}{
		{name: "batch"},
		{name: "headless", mutate: func(job *orchestrator.JobDefinition) {
			job.Pathways.Headless, job.CommandToRun = true, ""
		}},
		{name: "deploy-sps", mutate: func(job *orchestrator.JobDefinition) {
			job.Pathways.DeploySPS, job.CommandToRun = true, ""
		}},
		{name: "batch with native telemetry sidecar", telemetry: true, mutate: func(job *orchestrator.JobDefinition) {
			job.MLDiagnosticsEnabled, job.MLDiagnosticsImage = true, "registry.local/ai-telemetry-collector:v1"
		}},
	} {
		t.Run(mode.name, func(t *testing.T) {
			render := func(t *testing.T, mutate func(*orchestrator.JobDefinition)) map[string]map[string]string {
				return envByContainer(t, pathwaysPodSpecs(t, renderTPUPathwaysEnvManifest(t, mode.mutate, mutate)))
			}
			if mode.telemetry {
				baseline := render(t, func(*orchestrator.JobDefinition) {})
				if _, ok := baseline["worker/"+k8s.TelemetryCollectorContainerName]; !ok {
					t.Fatalf("no %s container on the worker: %v", k8s.TelemetryCollectorContainerName, slices.Sorted(maps.Keys(baseline)))
				}
				if _, ok := baseline["worker/pathways-worker"]["TPU_RUNTIME_METRICS_PORTS"]; !ok {
					t.Fatalf("TPU_RUNTIME_METRICS_PORTS not merged into pathways-worker env: %+v", baseline["worker/pathways-worker"])
				}
			}
			assertUserEnvReplacesDefaults(t, render, workloadEnvList, proxyEnvList, serverEnvList, workerEnvList, sidecarEnvList)
		})
	}
}

// TestGeneratePathwaysManifest_TemplateEnvDefaults pins the env every container of a verbose batch Pathways job
// gets when the user sets none, so a dropped or inverted default guard cannot pass unnoticed.
func TestGeneratePathwaysManifest_TemplateEnvDefaults(t *testing.T) {
	const (
		coordinator   = "fieldRef:metadata.labels['jobset.sigs.k8s.io/coordinator']"
		jobSetName    = "fieldRef:metadata.annotations['jobset.sigs.k8s.io/jobset-name']"
		replicatedJob = "fieldRef:metadata.annotations['jobset.sigs.k8s.io/replicatedjob-name']"
		pipeTimeout   = "--pathways_pipe_unreachable_timeout=60s"
	)
	want := map[string]map[string]string{
		"pathways-head/pathways-rm": {
			"REPLICATED_JOB_NAME": replicatedJob,
			"JOBSET_NAME":         jobSetName,
			"HOST_ADDRESS":        coordinator,
			"TPU_SKIP_MDS_QUERY":  "true",
			"ABSL_FLAGS":          pipeTimeout,
		},
		"pathways-head/pathways-proxy": {
			"PATHWAYS_HEAD": coordinator,
			"ABSL_FLAGS":    pipeTimeout,
		},
		"pathways-head/workload-container": {
			"PATHWAYS_HEAD":      coordinator,
			"JAX_PLATFORMS":      "proxy",
			"XCLOUD_ENVIRONMENT": "GCP",
			"JAX_BACKEND_TARGET": "grpc://localhost:29000",
			"ABSL_FLAGS":         pipeTimeout,
		},
		"worker/colocated-python-sidecar": {
			"TCMALLOC_RELEASE_RATE":                "10",
			"GRPC_SERVER_ADDRESS":                  "0.0.0.0:50051",
			"CLOUD_PATHWAYS_SIDECAR_SHM_DIRECTORY": "/tmp/sidecar",
			"PYTHONUNBUFFERED":                     "1",
		},
		"worker/pathways-worker": {
			"TPU_MIN_LOG_LEVEL":                "0",
			"TF_CPP_MIN_LOG_LEVEL":             "0",
			"XCLOUD_ENVIRONMENT":               "GCP",
			"MEGASCALE_GRPC_ENABLE_XOR_TRACER": "false",
			"MEGASCALE_NUM_SLICES":             "fieldRef:metadata.labels['jobset.sigs.k8s.io/replicatedjob-replicas']",
			"JOBSET_NAME":                      jobSetName,
			"REPLICATED_JOB_NAME":              replicatedJob,
			"MEGASCALE_SLICE_ID":               "fieldRef:metadata.labels['jobset.sigs.k8s.io/job-index']",
			"PATHWAYS_HEAD":                    coordinator,
			"MEGASCALE_COORDINATOR_ADDRESS":    coordinator,
			"ABSL_FLAGS":                       pipeTimeout,
		},
	}
	got := envByContainer(t, pathwaysPodSpecs(t, renderTPUPathwaysEnvManifest(t)))
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("default container env mismatch (-want +got):\n%s", diff)
	}
}

// TestGeneratePathwaysManifest_UserEnvReplacesNamedDefault pins the reported cases: a user value for a variable
// the template also sets is rendered once, replacing a literal or fieldRef default, and nothing else changes.
func TestGeneratePathwaysManifest_UserEnvReplacesNamedDefault(t *testing.T) {
	for _, tc := range []struct {
		list      userEnvList
		container string
		name      string
		value     string
	}{
		{list: workloadEnvList, container: "pathways-head/workload-container", name: "JAX_PLATFORMS", value: "proxy,cpu"},
		{list: workloadEnvList, container: "pathways-head/workload-container", name: "PATHWAYS_HEAD", value: "custom-head:29000"},
		{list: workloadEnvList, container: "pathways-head/workload-container", name: "PATHWAYS_HEAD", value: ""},
		{list: proxyEnvList, container: "pathways-head/pathways-proxy", name: "ABSL_FLAGS", value: "--pathways_pipe_unreachable_timeout=120s"},
		{list: serverEnvList, container: "pathways-head/pathways-rm", name: "ABSL_FLAGS", value: "--pathways_pipe_unreachable_timeout=120s"},
		{list: sidecarEnvList, container: "worker/colocated-python-sidecar", name: "TCMALLOC_RELEASE_RATE", value: "5"},
	} {
		t.Run(fmt.Sprintf("%s %s=%s", tc.list.flag, tc.name, tc.value), func(t *testing.T) {
			want := envByContainer(t, pathwaysPodSpecs(t, renderTPUPathwaysEnvManifest(t)))
			if _, ok := want[tc.container][tc.name]; !ok {
				t.Fatalf("baseline %s has no default %s to replace: %+v", tc.container, tc.name, want[tc.container])
			}
			want[tc.container] = maps.Clone(want[tc.container])
			want[tc.container][tc.name] = tc.value
			got := envByContainer(t, pathwaysPodSpecs(t, renderTPUPathwaysEnvManifest(t, func(job *orchestrator.JobDefinition) {
				tc.list.set(job, map[string]string{tc.name: tc.value})
			})))
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("container env mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestGeneratePathwaysManifest_SidecarEnv(t *testing.T) {
	t.Run("adds custom env and preserves all four defaults", func(t *testing.T) {
		want := envByContainer(t, pathwaysPodSpecs(t, renderTPUPathwaysEnvManifest(t)))
		want["worker/colocated-python-sidecar"] = maps.Clone(want["worker/colocated-python-sidecar"])
		want["worker/colocated-python-sidecar"]["FOO"] = "bar"

		got := envByContainer(t, pathwaysPodSpecs(t, renderTPUPathwaysEnvManifest(t, func(job *orchestrator.JobDefinition) {
			job.Pathways.SidecarEnv = map[string]string{"FOO": "bar"}
		})))
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("container env mismatch (-want +got):\n%s", diff)
		}
	})

	t.Run("replaces matching default without duplicates while adding custom env", func(t *testing.T) {
		want := envByContainer(t, pathwaysPodSpecs(t, renderTPUPathwaysEnvManifest(t)))
		want["worker/colocated-python-sidecar"] = maps.Clone(want["worker/colocated-python-sidecar"])
		want["worker/colocated-python-sidecar"]["TCMALLOC_RELEASE_RATE"] = "5"
		want["worker/colocated-python-sidecar"]["FOO"] = "bar"

		got := envByContainer(t, pathwaysPodSpecs(t, renderTPUPathwaysEnvManifest(t, func(job *orchestrator.JobDefinition) {
			job.Pathways.SidecarEnv = map[string]string{
				"TCMALLOC_RELEASE_RATE": "5",
				"FOO":                   "bar",
			}
		})))
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("container env mismatch (-want +got):\n%s", diff)
		}
	})

	t.Run("rejects SidecarEnv without ColocatedPythonSidecarImage", func(t *testing.T) {
		setupMockMachineConfig(t)
		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
		orc.clusterZones = []string{"us-central1-a"}
		job := orchestrator.JobDefinition{
			WorkloadName:    "pw-no-sidecar",
			CommandToRun:    "python3 train.py",
			ComputeType:     "v6e-4",
			MachineType:     "tpu-v6e-slice",
			Topology:        "2x2",
			NumSlices:       1,
			NodesPerSlice:   1,
			ClusterLocation: "us-central1-a",
			IsPathwaysJob:   true,
			Pathways: orchestrator.PathwaysJobDefinition{
				GCSLocation:  "gs://pw-bkt",
				HeadNodePool: "cpu-np",
				SidecarEnv:   map[string]string{"FOO": "bar"},
			},
		}
		_, err := orc.GeneratePathwaysManifest(job, "registry.local/jax:v1", k8s.JobProfile{CapacityCount: 4}, false, false)
		wantErr := "--pathways-sidecar-env requires --pathways-colocated-python-sidecar-image"
		if err == nil || !strings.Contains(err.Error(), wantErr) {
			t.Fatalf("GeneratePathwaysManifest() err = %v, want substring %q", err, wantErr)
		}
	})
}

// TestCustomTemplateLoading_LegacyPathwaysTemplateRendersUserEnv renders the Pathways template users extracted
// before the env guards (kept verbatim under testdata/) with one user env var per list that collides with no
// default. Each must be added once to the containers its list feeds and nothing else may change, so legacy custom
// templates keep working with the EnvVars template data.
func TestCustomTemplateLoading_LegacyPathwaysTemplateRendersUserEnv(t *testing.T) {
	customDir := writeLegacyPathwaysTemplate(t)
	verbose := func(job *orchestrator.JobDefinition) { job.Verbose = true }
	for _, tc := range []struct {
		name     string
		headless bool
		mutate   func(*orchestrator.JobDefinition)
	}{
		{name: "batch"},
		{name: "headless", headless: true},
		{name: "deploy-sps", mutate: func(job *orchestrator.JobDefinition) {
			job.Pathways.DeploySPS, job.CommandToRun = true, ""
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertUserEnvAddedOnce(t, func(t *testing.T, mutate func(*orchestrator.JobDefinition)) map[string]map[string]string {
				manifest, err := generatePathwaysTestManifest(t, customDir, tc.headless, "sidecar:v1", "", nil, verbose, tc.mutate, mutate)
				if err != nil {
					t.Fatalf("GeneratePathwaysManifest with the legacy template failed: %v", err)
				}
				return envByContainer(t, pathwaysPodSpecs(t, manifest))
			}, workloadEnvList, proxyEnvList, serverEnvList, workerEnvList)
		})
	}
}

// assertUserEnvAddedOnce renders without user env, then with one variable per list whose name no template sets.
// Each variable must be added once to exactly the containers its list feeds, and every other entry must stay the
// same.
func assertUserEnvAddedOnce(t *testing.T, render envRenderer, lists ...userEnvList) {
	t.Helper()
	baseline := render(t, func(*orchestrator.JobDefinition) {})
	varName := func(i int) string { return fmt.Sprintf("GCLUSTER_TEST_USER_VAR_%d", i) }
	got := render(t, func(job *orchestrator.JobDefinition) {
		for i, list := range lists {
			list.set(job, map[string]string{varName(i): "user-" + varName(i)})
		}
	})
	want := make(map[string]map[string]string, len(baseline))
	for key, env := range baseline {
		want[key] = maps.Clone(env)
		for i, list := range lists {
			if list.feeds(key[strings.Index(key, "/")+1:]) {
				want[key][varName(i)] = "user-" + varName(i)
			}
		}
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("user env vars not added exactly once to the containers they feed (-want +got):\n%s", diff)
	}
}

// writeLegacyPathwaysTemplate copies testdata/legacy_pathways_jobset.tmpl into a new custom templates directory
// and returns it.
func writeLegacyPathwaysTemplate(t *testing.T) string {
	t.Helper()
	legacy, err := os.ReadFile(filepath.Join("testdata", "legacy_pathways_jobset.tmpl"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(legacy, []byte(".Has")) {
		t.Fatal("testdata/legacy_pathways_jobset.tmpl must predate the env guards and not call .Has")
	}
	customDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(customDir, k8s.PathwaysJobSetTemplate), legacy, 0644); err != nil {
		t.Fatal(err)
	}
	return customDir
}

func TestGeneratePathwaysManifest_Headless(t *testing.T) {
	setupMockMachineConfig(t)
	job := orchestrator.JobDefinition{
		WorkloadName:    "pathways-headless-test",
		NumSlices:       1,
		ClusterLocation: "us-central1",
		ComputeType:     "n2-standard-2",
		Pathways: orchestrator.PathwaysJobDefinition{
			Headless:         true,
			ProxyServerImage: "proxy:latest",
			ServerImage:      "server:latest",
			WorkerImage:      "worker:latest",
			GCSLocation:      "gs://my-bucket",
			HeadNodePool:     "pathways-np",
		},
	}

	mockResponses := map[string][]shell.CommandResult{
		"gcloud compute machine-types describe n2-standard-2 --zone=us-central1-a --format=json": {{ExitCode: 0, Stdout: `{"guestCpus": 2}`}},
	}
	mockExec := k8stest.NewMockExecutor(mockResponses)
	orc := newTestGKEOrchestrator(mockExec)
	orc.projectID = "mock-project"
	orc.clusterZones = []string{"us-central1-a"}
	orc.clusterDesc.NodePools = []gkeJobNodePool{
		{Name: "default-pool", Config: gkeNodePoolConfig{MachineType: "n2-standard-2"}},
	}
	profile, isDynamicSlicing, isStaticSlicing, err := orc.resolveHardwareRequirements(&job)
	if err != nil {
		t.Fatalf("resolveHardwareRequirements failed: %v", err)
	}
	manifest, err := orc.GeneratePathwaysManifest(job, "", profile, isDynamicSlicing, isStaticSlicing)
	if err != nil {
		t.Fatalf("generatePathwaysManifest failed: %v", err)
	}

	expectedSubstrs := []string{
		"name: pathways-headless-test",
		"image: proxy:latest",
		"image: server:latest",
		"--gcs_scratch_location=gs://my-bucket",
		"cloud.google.com/gke-nodepool: pathways-np",
	}

	for _, substr := range expectedSubstrs {
		if !strings.Contains(manifest, substr) {
			t.Errorf("manifest missing expected substring %q", substr)
		}
	}

	// In headless mode, the workload-container must NOT be present.
	if strings.Contains(manifest, "workload-container") {
		t.Errorf("manifest contains 'workload-container', which is unexpected in headless mode")
	}

	// In headless mode, the command template block must NOT be present.
	if strings.Contains(manifest, "JAX_PLATFORMS") || strings.Contains(manifest, "kill -TERM") {
		t.Errorf("manifest contains workload command envs/traps, which is unexpected in headless mode")
	}
}

func TestGeneratePathwaysManifest_CommandWithQuotes(t *testing.T) {
	setupMockMachineConfig(t)
	job := orchestrator.JobDefinition{
		WorkloadName:    "pathways-test",
		CommandToRun:    `pip install pathwaysutils && python -c 'import pathwaysutils; pathwaysutils.initialize(); import jax; print("JAX Device count:", jax.device_count())'`,
		NumSlices:       1,
		ClusterLocation: "us-central1",
		ComputeType:     "n2-standard-2",
		Pathways: orchestrator.PathwaysJobDefinition{
			ProxyServerImage: "proxy:latest",
			ServerImage:      "server:latest",
			WorkerImage:      "worker:latest",
			GCSLocation:      "gs://my-bucket",
			HeadNodePool:     "pathways-np",
		},
	}

	mockResponses := map[string][]shell.CommandResult{
		"gcloud compute machine-types describe n2-standard-2 --zone=us-central1-a --format=json": {{ExitCode: 0, Stdout: `{"guestCpus": 2}`}},
	}
	mockExec := k8stest.NewMockExecutor(mockResponses)
	orc := newTestGKEOrchestrator(mockExec)
	orc.projectID = "mock-project"
	orc.clusterZones = []string{"us-central1-a"}
	orc.clusterDesc.NodePools = []gkeJobNodePool{
		{Name: "default-pool", Config: gkeNodePoolConfig{MachineType: "n2-standard-2"}},
	}
	profile, isDynamicSlicing, isStaticSlicing, err := orc.resolveHardwareRequirements(&job)
	if err != nil {
		t.Fatalf("resolveHardwareRequirements failed: %v", err)
	}
	manifest, err := orc.GeneratePathwaysManifest(job, "test-image:latest", profile, isDynamicSlicing, isStaticSlicing)
	if err != nil {
		t.Fatalf("generatePathwaysManifest failed: %v", err)
	}

	expectedCommand := `pip install pathwaysutils && python -c 'import pathwaysutils; pathwaysutils.initialize(); import jax; print(\"JAX Device count:\", jax.device_count())'`
	if !strings.Contains(manifest, expectedCommand) {
		t.Errorf("manifest does not contain expected command exactly.\nExpected to find: %q\nManifest: %s", expectedCommand, manifest)
	}
}

func TestGeneratePathwaysManifest_DefaultImages(t *testing.T) {
	setupMockMachineConfig(t)
	job := orchestrator.JobDefinition{
		WorkloadName:    "pathways-defaults-test",
		CommandToRun:    "echo test",
		NumSlices:       1,
		ClusterLocation: "us-central1",
		ComputeType:     "n2-standard-2",
		Pathways: orchestrator.PathwaysJobDefinition{
			// All image fields left empty to test fallback to defaults
			GCSLocation:  "gs://my-bucket",
			HeadNodePool: "pathways-np",
		},
	}

	mockResponses := map[string][]shell.CommandResult{
		"gcloud compute machine-types describe n2-standard-2 --zone=us-central1-a --format=json": {{ExitCode: 0, Stdout: `{"guestCpus": 2}`}},
	}
	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(mockResponses))
	orc.projectID = "mock-project"
	orc.clusterZones = []string{"us-central1-a"}
	orc.clusterDesc.NodePools = []gkeJobNodePool{
		{Name: "default-pool", Config: gkeNodePoolConfig{MachineType: "n2-standard-2"}},
	}
	profile, isDynamic, isStatic, err := orc.resolveHardwareRequirements(&job)
	if err != nil {
		t.Fatalf("resolveHardwareRequirements failed: %v", err)
	}

	manifest, err := orc.GeneratePathwaysManifest(job, "test-image:latest", profile, isDynamic, isStatic)
	if err != nil {
		t.Fatalf("GeneratePathwaysManifest failed: %v", err)
	}

	if !strings.Contains(manifest, defaultPathwaysProxyImage) {
		t.Errorf("manifest missing default proxy image %q", defaultPathwaysProxyImage)
	}
	if !strings.Contains(manifest, defaultPathwaysServerImage) {
		t.Errorf("manifest missing default server image %q", defaultPathwaysServerImage)
	}
}

// TestPathwaysWorkerBackoffLimit pins backoffLimit = max(N, 4) x VMs per slice, capped at MaxInt32 because the Job
// field is an int32 (--pathways-deploy-sps defaults N to 1,000,000, which overflows on slices of more than 2,147 VMs).
func TestPathwaysWorkerBackoffLimit(t *testing.T) {
	for _, tc := range []struct {
		maxSliceRestarts, nodesPerSlice, want int
	}{
		{0, 1, 4},
		{0, 8, 32},
		{1, 8, 32},
		{4, 8, 32},
		{5, 8, 40},
		{4000, 8, 32000},
		{1000000, 2147, 2147000000},
		{1000000, 2148, math.MaxInt32},
		{1000000, 2304, math.MaxInt32},
		{math.MaxInt32, 1, math.MaxInt32},
		{math.MaxInt32, 2304, math.MaxInt32},
		{math.MaxInt, 2, math.MaxInt32},
		{1, math.MaxInt, math.MaxInt32},
		{-1, 8, 32},
		{0, 0, 0},
	} {
		if got := pathwaysWorkerBackoffLimit(tc.maxSliceRestarts, tc.nodesPerSlice); got != tc.want {
			t.Errorf("pathwaysWorkerBackoffLimit(%d, %d) = %d, want %d", tc.maxSliceRestarts, tc.nodesPerSlice, got, tc.want)
		}
	}
}

// TestGeneratePathwaysManifest_MaxSliceRestarts checks the worker Job retry settings derived from
// --pathways-max-slice-restarts N: backoffLimitPerIndex N caps pod replacements per worker (0 makes a lost or
// failed worker pod fail the Job, so the JobSet failurePolicy recreates every slice), while restartPolicy OnFailure with
// backoffLimit max(N,4) x VMs lets a worker restart in place, which Pathways relies on after its client
// disconnects at the end of every run.
func TestGeneratePathwaysManifest_MaxSliceRestarts(t *testing.T) {
	type workerJobPolicy struct {
		BackoffLimit         *int32
		BackoffLimitPerIndex *int32
		MaxFailedIndexes     *int32
		PodReplacementPolicy *batchv1.PodReplacementPolicy
		PodFailurePolicy     *batchv1.PodFailurePolicy
		RestartPolicy        corev1.RestartPolicy
	}
	replaceFailed := batchv1.Failed
	zero := int32(0)
	tests := []struct {
		name                     string
		maxSliceRestarts         int
		wantBackoffLimit         int32
		wantBackoffLimitPerIndex int32
	}{
		{name: "non-elastic default 0 on 2 x v6e-32", maxSliceRestarts: 0, wantBackoffLimit: 32, wantBackoffLimitPerIndex: 0},
		{name: "flag set to 1 on 2 x v6e-32", maxSliceRestarts: 1, wantBackoffLimit: 32, wantBackoffLimitPerIndex: 1},
		{name: "flag set to 3 on 2 x v6e-32", maxSliceRestarts: 3, wantBackoffLimit: 32, wantBackoffLimitPerIndex: 3},
		{name: "flag set to 5 on 2 x v6e-32", maxSliceRestarts: 5, wantBackoffLimit: 40, wantBackoffLimitPerIndex: 5},
		{name: "elastic default 4000 on 2 x v6e-32", maxSliceRestarts: 4000, wantBackoffLimit: 32000, wantBackoffLimitPerIndex: 4000},
		{name: "backoffLimit capped at MaxInt32 on 2 x v6e-32", maxSliceRestarts: 300000000, wantBackoffLimit: math.MaxInt32, wantBackoffLimitPerIndex: 300000000},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			setupMockMachineConfig(t)
			job := orchestrator.JobDefinition{
				WorkloadName:    "pathways-restarts-test",
				CommandToRun:    "python3 train.py",
				NumSlices:       2,
				ClusterLocation: "us-central1-a",
				ComputeType:     "v6e-32",
				IsPathwaysJob:   true,
				Pathways: orchestrator.PathwaysJobDefinition{
					ProxyServerImage: "proxy:latest",
					ServerImage:      "server:latest",
					WorkerImage:      "worker:latest",
					GCSLocation:      "gs://my-bucket",
					HeadNodePool:     "pathways-np",
					MaxSliceRestarts: tc.maxSliceRestarts,
				},
			}

			mockResponses := map[string][]shell.CommandResult{
				"gcloud compute machine-types describe ct6e-standard-4t --zone=us-central1-a --format=json": {
					{ExitCode: 0, Stdout: `{"accelerators": [{"guestAcceleratorCount": 4, "guestAcceleratorType": "tpu-v6e-slice"}]}`},
				},
			}
			orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(mockResponses))
			orc.projectID = "mock-project"
			orc.clusterZones = []string{"us-central1-a"}
			orc.clusterDesc.NodePools = []gkeJobNodePool{
				{
					Name:            "v6e-pool",
					Config:          gkeNodePoolConfig{MachineType: "ct6e-standard-4t"},
					PlacementPolicy: &gkePlacementPolicy{TpuTopology: "4x8"},
				},
			}

			profile, isDynamic, isStatic, err := orc.resolveHardwareRequirements(&job)
			if err != nil {
				t.Fatalf("resolveHardwareRequirements failed: %v", err)
			}
			if job.NodesPerSlice != 8 {
				t.Fatalf("expected NodesPerSlice = 8 for v6e-32, got %d", job.NodesPerSlice)
			}

			manifest, err := orc.GeneratePathwaysManifest(job, "test-image:latest", profile, isDynamic, isStatic)
			if err != nil {
				t.Fatalf("GeneratePathwaysManifest failed: %v", err)
			}

			_, templates := parseStrictJobSetTemplates(t, manifest)
			worker, ok := templates["worker"]
			if !ok {
				t.Fatalf("worker replicatedJob not found in manifest:\n%s", manifest)
			}
			got := workerJobPolicy{
				BackoffLimit:         worker.Spec.BackoffLimit,
				BackoffLimitPerIndex: worker.Spec.BackoffLimitPerIndex,
				MaxFailedIndexes:     worker.Spec.MaxFailedIndexes,
				PodReplacementPolicy: worker.Spec.PodReplacementPolicy,
				PodFailurePolicy:     worker.Spec.PodFailurePolicy,
				RestartPolicy:        worker.Spec.Template.Spec.RestartPolicy,
			}
			want := workerJobPolicy{
				BackoffLimit:         &tc.wantBackoffLimit,
				BackoffLimitPerIndex: &tc.wantBackoffLimitPerIndex,
				MaxFailedIndexes:     &zero,
				PodReplacementPolicy: &replaceFailed,
				RestartPolicy:        corev1.RestartPolicyOnFailure,
			}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("worker Job retry settings mismatch (-want +got):\n%s", diff)
			}
			head := templates["pathways-head"]
			if head.Spec.BackoffLimit == nil || *head.Spec.BackoffLimit != 0 || head.Spec.Template.Spec.RestartPolicy != corev1.RestartPolicyNever {
				t.Errorf("pathways-head backoffLimit = %v, restartPolicy = %q; want 0 and Never", head.Spec.BackoffLimit, head.Spec.Template.Spec.RestartPolicy)
			}
		})
	}
}

// TestGeneratePathwaysManifest_ElasticInstancesFlag checks that --pathways-elastic-slices N reaches pathways-proxy as
// --num_elastic_instances=N. pathways-proxy deprecated --num_elastic_slices in favor of --num_elastic_instances.
func TestGeneratePathwaysManifest_ElasticInstancesFlag(t *testing.T) {
	tests := []struct {
		name          string
		elasticSlices int
		wantArg       string
	}{
		{name: "elastic", elasticSlices: 1, wantArg: "--num_elastic_instances=1"},
		{name: "not elastic", elasticSlices: 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			setupMockMachineConfig(t)
			job := orchestrator.JobDefinition{
				WorkloadName:    "pathways-elastic-flag-test",
				CommandToRun:    "python3 train.py",
				NumSlices:       2,
				ClusterLocation: "us-central1-a",
				ComputeType:     "v6e-32",
				IsPathwaysJob:   true,
				Pathways: orchestrator.PathwaysJobDefinition{
					ProxyServerImage: "proxy:latest",
					ServerImage:      "server:latest",
					WorkerImage:      "worker:latest",
					GCSLocation:      "gs://my-bucket",
					HeadNodePool:     "pathways-np",
					ElasticSlices:    tc.elasticSlices,
				},
			}
			mockResponses := map[string][]shell.CommandResult{
				"gcloud compute machine-types describe ct6e-standard-4t --zone=us-central1-a --format=json": {
					{ExitCode: 0, Stdout: `{"accelerators": [{"guestAcceleratorCount": 4, "guestAcceleratorType": "tpu-v6e-slice"}]}`},
				},
			}
			orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(mockResponses))
			orc.projectID = "mock-project"
			orc.clusterZones = []string{"us-central1-a"}
			orc.clusterDesc.NodePools = []gkeJobNodePool{
				{
					Name:            "v6e-pool",
					Config:          gkeNodePoolConfig{MachineType: "ct6e-standard-4t"},
					PlacementPolicy: &gkePlacementPolicy{TpuTopology: "4x8"},
				},
			}
			profile, isDynamic, isStatic, err := orc.resolveHardwareRequirements(&job)
			if err != nil {
				t.Fatalf("resolveHardwareRequirements failed: %v", err)
			}
			manifest, err := orc.GeneratePathwaysManifest(job, "test-image:latest", profile, isDynamic, isStatic)
			if err != nil {
				t.Fatalf("GeneratePathwaysManifest failed: %v", err)
			}
			_, templates := parseStrictJobSetTemplates(t, manifest)
			head, ok := templates["pathways-head"]
			if !ok {
				t.Fatalf("pathways-head replicatedJob not found in manifest:\n%s", manifest)
			}
			proxy := findContainer(&head.Spec.Template.Spec, "pathways-proxy")
			if proxy == nil {
				t.Fatalf("pathways-proxy container not found in manifest:\n%s", manifest)
			}
			var got []string
			for _, arg := range proxy.Args {
				if strings.HasPrefix(arg, "--num_elastic_") {
					got = append(got, arg)
				}
			}
			var want []string
			if tc.wantArg != "" {
				want = []string{tc.wantArg}
			}
			if !slices.Equal(got, want) {
				t.Errorf("pathways-proxy elastic args = %q, want %q", got, want)
			}
		})
	}
}

func jobSetTopLevelAnnotations(t *testing.T, manifest string) map[string]string {
	t.Helper()
	docs, err := k8s.SplitYAMLDocuments(manifest)
	if err != nil {
		t.Fatalf("failed to split manifest into YAML documents: %v", err)
	}
	for _, doc := range docs {
		var js struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
		}
		if err := k8syaml.Unmarshal([]byte(doc), &js); err != nil {
			t.Fatalf("failed to unmarshal manifest document: %v\n%s", err, doc)
		}
		if js.Kind == "JobSet" {
			return js.Metadata.Annotations
		}
	}
	t.Fatalf("no JobSet document found in manifest:\n%s", manifest)
	return nil
}

func jobSetReplicatedJobAnnotations(t *testing.T, manifest string) map[string]map[string]string {
	t.Helper()
	docs, err := k8s.SplitYAMLDocuments(manifest)
	if err != nil {
		t.Fatalf("failed to split manifest into YAML documents: %v", err)
	}
	for _, doc := range docs {
		var js struct {
			Kind string `json:"kind"`
			Spec struct {
				ReplicatedJobs []struct {
					Name     string `json:"name"`
					Template struct {
						Metadata struct {
							Annotations map[string]string `json:"annotations"`
						} `json:"metadata"`
					} `json:"template"`
				} `json:"replicatedJobs"`
			} `json:"spec"`
		}
		if err := k8syaml.Unmarshal([]byte(doc), &js); err != nil {
			t.Fatalf("failed to unmarshal manifest document: %v\n%s", err, doc)
		}
		if js.Kind != "JobSet" {
			continue
		}
		out := make(map[string]map[string]string, len(js.Spec.ReplicatedJobs))
		for _, rj := range js.Spec.ReplicatedJobs {
			out[rj.Name] = rj.Template.Metadata.Annotations
		}
		return out
	}
	t.Fatalf("no JobSet document found in manifest:\n%s", manifest)
	return nil
}

func TestGenerateGKEManifest_ExclusiveTopology(t *testing.T) {
	setupMockMachineConfig(t)
	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	orc.projectID = "mock-project"
	orc.clusterZones = []string{"us-central1-a"}

	profile := k8s.JobProfile{
		IsCPUMachine:  true,
		CapacityCount: 4,
	}

	tests := []struct {
		name             string
		nodesPerSlice    int
		isDynamicSlicing bool
		isStaticSlicing  bool
		wantTopology     string
		wantExists       bool
	}{
		{
			name:          "single node slice (NodesPerSlice=1) uses hostname",
			nodesPerSlice: 1,
			wantTopology:  "kubernetes.io/hostname",
			wantExists:    true,
		},
		{
			name:          "unset nodesPerSlice (NodesPerSlice=0) uses hostname",
			nodesPerSlice: 0,
			wantTopology:  "kubernetes.io/hostname",
			wantExists:    true,
		},
		{
			name:          "multi-node slice (NodesPerSlice=2) uses gke-nodepool",
			nodesPerSlice: 2,
			wantTopology:  "cloud.google.com/gke-nodepool",
			wantExists:    true,
		},
		{
			name:             "dynamic slicing omits exclusive-topology",
			nodesPerSlice:    16,
			isDynamicSlicing: true,
			wantExists:       false,
		},
		{
			name:            "static slicing omits exclusive-topology",
			nodesPerSlice:   1,
			isStaticSlicing: true,
			wantExists:      false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			opts := k8s.ManifestOptions{
				WorkloadName:     "test-exclusive-topo",
				FullImageName:    "test-image:latest",
				CommandToRun:     "echo hello",
				ComputeType:      "n2-standard-4",
				MachineType:      "n2-standard-4",
				ClusterLocation:  "us-central1-a",
				NumSlices:        1,
				NodesPerSlice:    tc.nodesPerSlice,
				IsDynamicSlicing: tc.isDynamicSlicing,
				IsStaticSlicing:  tc.isStaticSlicing,
			}

			manifest, err := orc.GenerateGKEManifest(opts, profile)
			if err != nil {
				t.Fatalf("GenerateGKEManifest failed: %v", err)
			}

			annotations := jobSetTopLevelAnnotations(t, manifest)
			got, exists := annotations["alpha.jobset.sigs.k8s.io/exclusive-topology"]
			if exists != tc.wantExists {
				t.Fatalf("exclusive-topology exists = %v (val=%q), want %v\nManifest:\n%s", exists, got, tc.wantExists, manifest)
			}
			if tc.wantExists && got != tc.wantTopology {
				t.Errorf("exclusive-topology = %q, want %q\nManifest:\n%s", got, tc.wantTopology, manifest)
			}
		})
	}

	tpuTests := []struct {
		name         string
		topology     string
		wantNodes    int
		wantTopology string
	}{
		{
			name:         "end-to-end tpu7x-standard-4t 2x2x1 derives NodesPerSlice=1 and uses hostname",
			topology:     "2x2x1",
			wantNodes:    1,
			wantTopology: "kubernetes.io/hostname",
		},
		{
			name:         "end-to-end tpu7x-standard-4t 2x2x2 derives NodesPerSlice=2 and uses gke-nodepool",
			topology:     "2x2x2",
			wantNodes:    2,
			wantTopology: "cloud.google.com/gke-nodepool",
		},
	}

	for _, tc := range tpuTests {
		t.Run(tc.name, func(t *testing.T) {
			mockResponses := map[string][]shell.CommandResult{
				"gcloud compute machine-types describe tpu7x-standard-4t --zone=us-central1-a --format=json": {
					{ExitCode: 0, Stdout: `{"accelerators": [{"guestAcceleratorCount": 4, "guestAcceleratorType": "tpu-v7x-slice"}]}`},
				},
				"gcloud compute resource-policies describe tpu7x-16-2x2x2-placement-policy --region=us-central1 --project=mock-project --format=json": {
					{ExitCode: 0, Stdout: `{"name":"tpu7x-16-2x2x2-placement-policy","region":"us-central1","workloadPolicy":{"type":"HIGH_THROUGHPUT","acceleratorTopology":"2x2x2"}}`},
				},
			}
			mockExec := k8stest.NewMockExecutor(mockResponses)
			tpuOrc := newTestGKEOrchestrator(mockExec)
			tpuOrc.projectID = "mock-project"
			tpuOrc.clusterZones = []string{"us-central1-a"}
			tpuOrc.machineTypeClient = &MockMachineTypeClient{Executor: mockExec}
			tpuOrc.clusterDesc.NodePools = []gkeJobNodePool{
				{Name: "v7x-pool", Config: gkeNodePoolConfig{MachineType: "tpu7x-standard-4t"}},
			}

			job := orchestrator.JobDefinition{
				WorkloadName:    "tpu7x-exclusive-topo",
				CommandToRun:    "echo hello",
				ComputeType:     "tpu7x-standard-4t",
				Topology:        tc.topology,
				NumSlices:       1,
				ClusterLocation: "us-central1-a",
				ProjectID:       "mock-project",
			}

			tpuProfile, isDyn, isStat, err := tpuOrc.resolveHardwareRequirements(&job)
			if err != nil {
				t.Fatalf("resolveHardwareRequirements failed: %v", err)
			}
			if job.NodesPerSlice != tc.wantNodes {
				t.Fatalf("resolveHardwareRequirements derived NodesPerSlice = %d, want %d", job.NodesPerSlice, tc.wantNodes)
			}

			opts, err := tpuOrc.PrepareManifestOptions(job, "test-image:latest", tpuProfile, isDyn, isStat)
			if err != nil {
				t.Fatalf("PrepareManifestOptions failed: %v", err)
			}

			manifest, err := tpuOrc.GenerateGKEManifest(opts, tpuProfile)
			if err != nil {
				t.Fatalf("GenerateGKEManifest failed: %v", err)
			}

			annotations := jobSetTopLevelAnnotations(t, manifest)
			if got := annotations["alpha.jobset.sigs.k8s.io/exclusive-topology"]; got != tc.wantTopology {
				t.Errorf("exclusive-topology = %q, want %q\nManifest:\n%s", got, tc.wantTopology, manifest)
			}
		})
	}
}

func TestGeneratePathwaysManifest_ExclusiveTopology(t *testing.T) {
	tests := []struct {
		name             string
		topology         string
		wantNodes        int
		isDynamicSlicing bool
		isStaticSlicing  bool
		wantWorkerTopo   string
		wantWorkerExists bool
	}{
		{
			name:             "single-host TPU slice (2x2x1, NodesPerSlice=1) uses hostname",
			topology:         "2x2x1",
			wantNodes:        1,
			wantWorkerTopo:   "kubernetes.io/hostname",
			wantWorkerExists: true,
		},
		{
			name:             "multi-host TPU slice (2x2x2, NodesPerSlice=2) uses gke-nodepool",
			topology:         "2x2x2",
			wantNodes:        2,
			wantWorkerTopo:   "cloud.google.com/gke-nodepool",
			wantWorkerExists: true,
		},
		{
			name:             "dynamic slicing omits worker exclusive-topology",
			topology:         "2x2x2",
			wantNodes:        2,
			isDynamicSlicing: true,
			wantWorkerExists: false,
		},
		{
			name:             "static slicing omits worker exclusive-topology",
			topology:         "2x2x1",
			wantNodes:        1,
			isStaticSlicing:  true,
			wantWorkerExists: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			setupMockMachineConfig(t)
			mockResponses := map[string][]shell.CommandResult{
				"gcloud compute machine-types describe tpu7x-standard-4t --zone=us-central1-a --format=json": {
					{ExitCode: 0, Stdout: `{"accelerators": [{"guestAcceleratorCount": 4, "guestAcceleratorType": "tpu-v7x-slice"}]}`},
				},
				"gcloud compute resource-policies describe tpu7x-16-2x2x2-placement-policy --region=us-central1 --project=mock-project --format=json": {
					{ExitCode: 0, Stdout: `{"name":"tpu7x-16-2x2x2-placement-policy","region":"us-central1","workloadPolicy":{"type":"HIGH_THROUGHPUT","acceleratorTopology":"2x2x2"}}`},
				},
			}
			mockExec := k8stest.NewMockExecutor(mockResponses)
			orc := newTestGKEOrchestrator(mockExec)
			orc.projectID = "mock-project"
			orc.clusterZones = []string{"us-central1-a"}
			orc.machineTypeClient = &MockMachineTypeClient{Executor: mockExec}
			orc.clusterDesc.NodePools = []gkeJobNodePool{
				{Name: "v7x-pool", Config: gkeNodePoolConfig{MachineType: "tpu7x-standard-4t"}},
			}

			job := orchestrator.JobDefinition{
				WorkloadName:    "pathways-topo-test",
				CommandToRun:    "python3 train.py",
				NumSlices:       2,
				ClusterLocation: "us-central1-a",
				ComputeType:     "tpu7x-standard-4t",
				Topology:        tc.topology,
				IsPathwaysJob:   true,
				Pathways: orchestrator.PathwaysJobDefinition{
					ProxyServerImage: "proxy:latest",
					ServerImage:      "server:latest",
					WorkerImage:      "worker:latest",
					GCSLocation:      "gs://my-bucket",
					HeadNodePool:     "pathways-np",
				},
			}

			profile, _, _, err := orc.resolveHardwareRequirements(&job)
			if err != nil {
				t.Fatalf("resolveHardwareRequirements failed: %v", err)
			}
			if job.NodesPerSlice != tc.wantNodes {
				t.Fatalf("resolveHardwareRequirements derived NodesPerSlice = %d, want %d", job.NodesPerSlice, tc.wantNodes)
			}

			manifest, err := orc.GeneratePathwaysManifest(job, "test-image:latest", profile, tc.isDynamicSlicing, tc.isStaticSlicing)
			if err != nil {
				t.Fatalf("GeneratePathwaysManifest failed: %v", err)
			}

			replicatedAnnotations := jobSetReplicatedJobAnnotations(t, manifest)
			if gotHead := replicatedAnnotations["pathways-head"]["alpha.jobset.sigs.k8s.io/exclusive-topology"]; gotHead != "kubernetes.io/hostname" {
				t.Errorf("pathways-head exclusive-topology = %q, want %q", gotHead, "kubernetes.io/hostname")
			}

			gotWorker, exists := replicatedAnnotations["worker"]["alpha.jobset.sigs.k8s.io/exclusive-topology"]
			if exists != tc.wantWorkerExists {
				t.Fatalf("worker exclusive-topology exists = %v (val=%q), want %v\nManifest:\n%s", exists, gotWorker, tc.wantWorkerExists, manifest)
			}
			if tc.wantWorkerExists && gotWorker != tc.wantWorkerTopo {
				t.Errorf("worker exclusive-topology = %q, want %q\nManifest:\n%s", gotWorker, tc.wantWorkerTopo, manifest)
			}
		})
	}
}

func assertContainerEnvMap(t *testing.T, c corev1.Container, want map[string]string) {
	t.Helper()
	got, dups := containerEnvMap(c)
	for _, name := range dups {
		t.Errorf("container %q has duplicate env var %q", c.Name, name)
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("container %q env mismatch (-want +got):\n%s", c.Name, diff)
	}
}

// containerEnvMap returns a container's env as name to value, with a fieldRef entry rendered as
// "fieldRef:<fieldPath>" and any other valueFrom as "valueFrom:<source>", plus every name that appears more
// than once.
func containerEnvMap(c corev1.Container) (map[string]string, []string) {
	got := make(map[string]string, len(c.Env))
	var dups []string
	for _, e := range c.Env {
		if _, dup := got[e.Name]; dup {
			dups = append(dups, e.Name)
		}
		switch {
		case e.ValueFrom != nil && e.ValueFrom.FieldRef != nil:
			got[e.Name] = "fieldRef:" + e.ValueFrom.FieldRef.FieldPath
		case e.ValueFrom != nil:
			got[e.Name] = "valueFrom:" + e.ValueFrom.String()
		default:
			got[e.Name] = e.Value
		}
	}
	return got, dups
}

// envByContainer returns the env of every container in specs keyed by "<replicated job>/<container>",
// reporting duplicate names as test errors.
func envByContainer(t *testing.T, specs map[string]*corev1.PodSpec) map[string]map[string]string {
	t.Helper()
	out := make(map[string]map[string]string)
	for job, spec := range specs {
		for _, c := range podContainers(spec) {
			env, dups := containerEnvMap(*c)
			for _, name := range dups {
				t.Errorf("%s/%s has duplicate env var %q", job, c.Name, name)
			}
			out[job+"/"+c.Name] = env
		}
	}
	return out
}

// userEnvList is one user env input and the containers it is rendered into.
type userEnvList struct {
	flag  string
	feeds func(container string) bool
	set   func(job *orchestrator.JobDefinition, env map[string]string)
}

var (
	workloadEnvList = userEnvList{
		flag:  "--env",
		feeds: func(c string) bool { return strings.HasPrefix(c, "workload-container") },
		set:   func(job *orchestrator.JobDefinition, env map[string]string) { job.Env = env },
	}
	proxyEnvList = userEnvList{
		flag:  "--pathways-proxy-env",
		feeds: func(c string) bool { return c == "pathways-proxy" },
		set:   func(job *orchestrator.JobDefinition, env map[string]string) { job.Pathways.ProxyEnv = env },
	}
	serverEnvList = userEnvList{
		flag:  "--pathways-server-env",
		feeds: func(c string) bool { return c == "pathways-rm" },
		set:   func(job *orchestrator.JobDefinition, env map[string]string) { job.Pathways.ServerEnv = env },
	}
	workerEnvList = userEnvList{
		flag:  "--pathways-worker-env",
		feeds: func(c string) bool { return c == "pathways-worker" },
		set:   func(job *orchestrator.JobDefinition, env map[string]string) { job.Pathways.WorkerEnv = env },
	}
	sidecarEnvList = userEnvList{
		flag:  "--pathways-sidecar-env",
		feeds: func(c string) bool { return c == "colocated-python-sidecar" },
		set:   func(job *orchestrator.JobDefinition, env map[string]string) { job.Pathways.SidecarEnv = env },
	}
)

// envRenderer renders a workload after applying mutate to its job and returns envByContainer of the result.
type envRenderer func(t *testing.T, mutate func(*orchestrator.JobDefinition)) map[string]map[string]string

// assertUserEnvReplacesDefaults renders a baseline without user env, then, one list at a time, sets env names of
// the containers that list feeds to sentinel values: each name alone, then all of them together. The fed
// containers must carry the sentinels in place of their defaults (one entry per name, no fieldRef left) and every
// other entry must keep its baseline value. Lists that feed no container of the rendered workload are skipped.
func assertUserEnvReplacesDefaults(t *testing.T, render envRenderer, lists ...userEnvList) {
	t.Helper()
	baseline := render(t, func(*orchestrator.JobDefinition) {})
	for _, list := range lists {
		sentinels := make(map[string]string)
		for key, env := range baseline {
			if list.feeds(key[strings.Index(key, "/")+1:]) {
				for name := range env {
					sentinels[name] = "user-" + name
				}
			}
		}
		if len(sentinels) == 0 {
			continue
		}
		t.Run(list.flag, func(t *testing.T) {
			assertOverrides := func(label string, overrides map[string]string) {
				got := render(t, func(job *orchestrator.JobDefinition) { list.set(job, maps.Clone(overrides)) })
				want := make(map[string]map[string]string, len(baseline))
				for key, env := range baseline {
					want[key] = env
					if list.feeds(key[strings.Index(key, "/")+1:]) {
						want[key] = maps.Clone(env)
						maps.Copy(want[key], overrides)
					}
				}
				if diff := cmp.Diff(want, got); diff != "" {
					t.Errorf("%s %s: container env mismatch (-want +got):\n%s", list.flag, label, diff)
				}
			}
			for _, name := range slices.Sorted(maps.Keys(sentinels)) {
				assertOverrides(name, map[string]string{name: sentinels[name]})
			}
			assertOverrides("for every default name", sentinels)
		})
	}
}

func assertJobSetDNSAndIndexed(t *testing.T, manifest string) {
	t.Helper()
	var js struct {
		Spec struct {
			Network struct {
				EnableDNSHostnames       bool `json:"enableDNSHostnames"`
				PublishNotReadyAddresses bool `json:"publishNotReadyAddresses"`
			} `json:"network"`
			ReplicatedJobs []struct {
				Name     string `json:"name"`
				Template struct {
					Spec struct {
						CompletionMode string `json:"completionMode"`
					} `json:"spec"`
				} `json:"template"`
			} `json:"replicatedJobs"`
		} `json:"spec"`
	}
	if err := k8syaml.Unmarshal([]byte(manifest), &js); err != nil {
		t.Fatalf("failed to unmarshal JobSet manifest: %v\n%s", err, manifest)
	}
	if !js.Spec.Network.EnableDNSHostnames || !js.Spec.Network.PublishNotReadyAddresses {
		t.Errorf("JobSet spec.network = %+v, want enableDNSHostnames=true and publishNotReadyAddresses=true", js.Spec.Network)
	}
	if len(js.Spec.ReplicatedJobs) != 1 || js.Spec.ReplicatedJobs[0].Template.Spec.CompletionMode != "Indexed" {
		t.Errorf("main-job completionMode = %+v, want Indexed", js.Spec.ReplicatedJobs)
	}
}

func TestGenerateGKEManifest_CoordinatorEnv(t *testing.T) {
	setupMockMachineConfig(t)
	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	orc.projectID = "mock-project"
	orc.clusterZones = []string{"us-central1-a"}
	profile := k8s.JobProfile{IsCPUMachine: true, CapacityCount: 4}

	tests := []struct {
		name         string
		workloadName string
		userEnv      map[string]string
		wantEnv      map[string]string
	}{
		{
			name:         "injects default MASTER_ADDR and WORKERS_0_HOSTNAME when unset",
			workloadName: "torch-job",
			userEnv:      nil,
			wantEnv: map[string]string{
				"MASTER_ADDR":        "torch-job-main-job-0-0.torch-job",
				"WORKERS_0_HOSTNAME": "torch-job-main-job-0-0.torch-job",
			},
		},
		{
			name:         "supports 28-character workload name without label truncation",
			workloadName: "max-len-28-char-workload-nam",
			userEnv:      map[string]string{"CUSTOM_KEY": "val"},
			wantEnv: map[string]string{
				"CUSTOM_KEY":         "val",
				"MASTER_ADDR":        "max-len-28-char-workload-nam-main-job-0-0.max-len-28-char-workload-nam",
				"WORKERS_0_HOSTNAME": "max-len-28-char-workload-nam-main-job-0-0.max-len-28-char-workload-nam",
			},
		},
		{
			name:         "user override for WORKERS_0_HOSTNAME preserves default MASTER_ADDR",
			workloadName: "torch-job",
			userEnv: map[string]string{
				"WORKERS_0_HOSTNAME": "custom-worker-0.custom-svc",
			},
			wantEnv: map[string]string{
				"MASTER_ADDR":        "torch-job-main-job-0-0.torch-job",
				"WORKERS_0_HOSTNAME": "custom-worker-0.custom-svc",
			},
		},
		{
			name:         "user override for both MASTER_ADDR and WORKERS_0_HOSTNAME",
			workloadName: "torch-job",
			userEnv: map[string]string{
				"MASTER_ADDR":        "10.0.0.1",
				"WORKERS_0_HOSTNAME": "rank0.local",
			},
			wantEnv: map[string]string{
				"MASTER_ADDR":        "10.0.0.1",
				"WORKERS_0_HOSTNAME": "rank0.local",
			},
		},
		{
			name:         "empty workload name does not inject coordinator env",
			workloadName: "",
			userEnv:      nil,
			wantEnv:      map[string]string{},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			origLen := len(tc.userEnv)
			opts := k8s.ManifestOptions{
				WorkloadName:    tc.workloadName,
				FullImageName:   "test-image:latest",
				CommandToRun:    "torchrun train.py",
				ComputeType:     "n2-standard-4",
				MachineType:     "n2-standard-4",
				ClusterLocation: "us-central1-a",
				NumSlices:       1,
				NodesPerSlice:   2,
				Env:             tc.userEnv,
			}
			manifest, err := orc.GenerateGKEManifest(opts, profile)
			if err != nil {
				t.Fatalf("GenerateGKEManifest failed: %v", err)
			}
			if len(tc.userEnv) != origLen {
				t.Errorf("caller Env map was mutated: got len %d, want %d", len(tc.userEnv), origLen)
			}
			assertJobSetDNSAndIndexed(t, manifest)
			podSpec := pathwaysPodSpecs(t, manifest)["main-job"]
			if podSpec == nil || len(podSpec.Containers) != 1 {
				t.Fatalf("expected 1 container in main-job podSpec, got %+v", podSpec)
			}
			assertContainerEnvMap(t, podSpec.Containers[0], tc.wantEnv)
		})
	}

	t.Run("pathways manifest does not inject main-job coordinator env", func(t *testing.T) {
		manifest := renderPathwaysTestManifest(t, false, "", "", nil)
		if strings.Contains(manifest, "WORKERS_0_HOSTNAME") || strings.Contains(manifest, "MASTER_ADDR") {
			t.Errorf("Pathways manifest should not contain WORKERS_0_HOSTNAME or MASTER_ADDR, got:\n%s", manifest)
		}
	})
}

func TestGenerateGKEManifest_CoordinatorEnv_TPU7xParallelContainers(t *testing.T) {
	setupMockMachineConfig(t)
	mockResponses := map[string][]shell.CommandResult{
		"gcloud compute machine-types describe tpu7x-standard-4t --zone=us-central1-a --format=json": {
			{ExitCode: 0, Stdout: `{"accelerators": [{"guestAcceleratorCount": 4, "guestAcceleratorType": "tpu-v7x-slice"}]}`},
		},
		"gcloud compute resource-policies describe tpu7x-16-2x2x2-placement-policy --region=us-central1 --project=mock-project --format=json": {
			{ExitCode: 0, Stdout: `{"name":"tpu7x-16-2x2x2-placement-policy","region":"us-central1","workloadPolicy":{"type":"HIGH_THROUGHPUT","acceleratorTopology":"2x2x2"}}`},
		},
	}
	mockExec := k8stest.NewMockExecutor(mockResponses)
	orc := newTestGKEOrchestrator(mockExec)
	orc.projectID = "mock-project"
	orc.clusterZones = []string{"us-central1-a"}
	orc.machineTypeClient = &MockMachineTypeClient{Executor: mockExec}
	orc.clusterDesc.NodePools = []gkeJobNodePool{
		{Name: "v7x-pool", Config: gkeNodePoolConfig{MachineType: "tpu7x-standard-4t"}},
	}

	job := orchestrator.JobDefinition{
		WorkloadName:          "tpu7x-torchrun",
		CommandToRun:          "torchrun train.py",
		ComputeType:           "tpu7x-standard-4t",
		Topology:              "2x2x2",
		NumSlices:             1,
		ClusterLocation:       "us-central1-a",
		ProjectID:             "mock-project",
		UseParallelContainers: true,
		Verbose:               true,
	}
	renderSpecs := func(t *testing.T, job orchestrator.JobDefinition) map[string]*corev1.PodSpec {
		t.Helper()
		profile, isDyn, isStat, err := orc.resolveHardwareRequirements(&job)
		if err != nil {
			t.Fatalf("resolveHardwareRequirements failed: %v", err)
		}
		opts, err := orc.PrepareManifestOptions(job, "test-image:latest", profile, isDyn, isStat)
		if err != nil {
			t.Fatalf("PrepareManifestOptions failed: %v", err)
		}
		manifest, err := orc.GenerateGKEManifest(opts, profile)
		if err != nil {
			t.Fatalf("GenerateGKEManifest failed: %v", err)
		}
		return pathwaysPodSpecs(t, manifest)
	}

	podSpec := renderSpecs(t, job)["main-job"]
	if podSpec == nil || len(podSpec.Containers) != 2 {
		t.Fatalf("expected 2 parallel containers in main-job podSpec, got %+v", podSpec)
	}
	wantEnv := map[string]string{
		"MASTER_ADDR":          "tpu7x-torchrun-main-job-0-0.tpu7x-torchrun",
		"WORKERS_0_HOSTNAME":   "tpu7x-torchrun-main-job-0-0.tpu7x-torchrun",
		"TPU_STDERR_LOG_LEVEL": "0",
		"TPU_MIN_LOG_LEVEL":    "0",
		"TF_CPP_MIN_LOG_LEVEL": "0",
		"TPU_VMODULE":          "real_program_continuator=1",
	}
	for _, c := range podSpec.Containers {
		assertContainerEnvMap(t, c, wantEnv)
	}

	// --env must replace the --verbose TPU defaults (and the coordinator defaults) in every parallel container.
	assertUserEnvReplacesDefaults(t, func(t *testing.T, mutate func(*orchestrator.JobDefinition)) map[string]map[string]string {
		j := job
		mutate(&j)
		return envByContainer(t, renderSpecs(t, j))
	}, workloadEnvList)
}

func TestValidatePathwaysMTCManifest_CleansMountPath(t *testing.T) {
	manifest := `apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
spec:
  replicatedJobs:
  - name: worker
    template:
      spec:
        template:
          spec:
            volumes:
            - name: cache
              csi:
                driver: multitier-checkpoint.csi.storage.gke.io
            containers:
            - name: pathways-worker
              volumeMounts:
              - name: cache
                mountPath: /tmp/mtc_checkpoints/
`
	opts := k8s.ManifestOptions{GKEMTCEnabled: true, GKEMTCRamdiskDirectory: "/tmp/mtc_checkpoints"}
	if err := validatePathwaysMTCManifest(manifest, opts); err != nil {
		t.Fatalf("validatePathwaysMTCManifest() error = %v, want nil for a mountPath that differs only by a trailing slash", err)
	}
}

func TestValidateJobSetManifest_DuplicateMountPathNormalized(t *testing.T) {
	manifest := `apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: dup-mount-norm
spec:
  replicatedJobs:
  - name: worker
    replicas: 1
    template:
      spec:
        parallelism: 1
        completions: 1
        template:
          spec:
            volumes:
            - name: vol-a
              emptyDir: {}
            - name: vol-b
              emptyDir: {}
            containers:
            - name: main
              image: busybox
              volumeMounts:
              - name: vol-a
                mountPath: /mnt/shared
              - name: vol-b
                mountPath: /mnt/shared/
`
	err := ValidateJobSetManifest(manifest)
	if err == nil || !strings.Contains(err.Error(), `has duplicate volumeMount path "/mnt/shared/"`) {
		t.Fatalf("ValidateJobSetManifest() error = %v, want duplicate volumeMount path error", err)
	}
}

func TestValidateJobSetManifest_DuplicateEnv(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		manifest string
		wantErr  string
	}{
		{
			name: "duplicate env in JobSet container rejected",
			manifest: `apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: dup-env
spec:
  replicatedJobs:
  - name: pathways-head
    replicas: 1
    template:
      spec:
        parallelism: 1
        completions: 1
        template:
          spec:
            containers:
            - name: workload-container
              image: busybox
              env:
              - name: JAX_PLATFORMS
                value: proxy
              - name: JAX_PLATFORMS
                value: cpu
`,
			wantErr: `invalid JobSet manifest: replicatedJob "pathways-head" container "workload-container" defines duplicate environment variable "JAX_PLATFORMS"`,
		},
		{
			name: "duplicate env in JobSet initContainer rejected",
			manifest: `apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: dup-init-env
spec:
  replicatedJobs:
  - name: pathways-head
    replicas: 1
    template:
      spec:
        parallelism: 1
        completions: 1
        template:
          spec:
            initContainers:
            - name: pathways-proxy
              image: busybox
              env:
              - name: FOO
                value: "1"
              - name: FOO
                value: "2"
            containers:
            - name: workload-container
              image: busybox
`,
			wantErr: `invalid JobSet manifest: replicatedJob "pathways-head" container "pathways-proxy" defines duplicate environment variable "FOO"`,
		},
		{
			name: "duplicate env in batch Job container allowed",
			manifest: `apiVersion: batch/v1
kind: Job
metadata:
  name: dup-job-env
spec:
  template:
    spec:
      containers:
      - name: workload-container
        image: busybox
        env:
        - name: MASTER_ADDR
          value: a
        - name: MASTER_ADDR
          value: b
`,
		},
		{
			name: "duplicate env across valueFrom and value rejected",
			manifest: `apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: dup-valuefrom
spec:
  replicatedJobs:
  - name: pathways-head
    replicas: 1
    template:
      spec:
        parallelism: 1
        completions: 1
        template:
          spec:
            containers:
            - name: workload-container
              image: busybox
              env:
              - name: PATHWAYS_HEAD
                valueFrom:
                  fieldRef:
                    fieldPath: status.podIP
              - name: PATHWAYS_HEAD
                value: custom-head
`,
			wantErr: `invalid JobSet manifest: replicatedJob "pathways-head" container "workload-container" defines duplicate environment variable "PATHWAYS_HEAD"`,
		},
		{
			name: "empty env names are skipped without duplicate error",
			manifest: `apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: empty-env-names
spec:
  replicatedJobs:
  - name: pathways-head
    replicas: 1
    template:
      spec:
        parallelism: 1
        completions: 1
        template:
          spec:
            containers:
            - name: workload-container
              image: busybox
              env:
              - name: ""
                value: a
              - name: ""
                value: b
`,
		},
		{
			name: "same env name in different containers allowed",
			manifest: `apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: distinct-containers
spec:
  replicatedJobs:
  - name: pathways-head
    replicas: 1
    template:
      spec:
        parallelism: 1
        completions: 1
        template:
          spec:
            initContainers:
            - name: pathways-proxy
              image: busybox
              env:
              - name: LOG_LEVEL
                value: info
            containers:
            - name: workload-container
              image: busybox
              env:
              - name: LOG_LEVEL
                value: debug
`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateJobSetManifest(tc.manifest)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("ValidateJobSetManifest() err = %v, want substring %q", err, tc.wantErr)
				}
				if !strings.Contains(err.Error(), "gke-template-extract") {
					t.Errorf("expected custom template extract hint in err, got: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("ValidateJobSetManifest() unexpected err: %v", err)
			}
		})
	}
}

func TestGeneratePathwaysManifest_LegacyTemplateDuplicateEnv(t *testing.T) {
	_, err := generatePathwaysTestManifest(t, writeLegacyPathwaysTemplate(t), false, "", "", nil, func(j *orchestrator.JobDefinition) {
		j.Env = map[string]string{"PATHWAYS_HEAD": "custom-head"}
	})
	if err == nil || !strings.Contains(err.Error(), `invalid JobSet manifest: replicatedJob "pathways-head" container "workload-container" defines duplicate environment variable "PATHWAYS_HEAD"`) || !strings.Contains(err.Error(), "gke-template-extract") {
		t.Fatalf("legacy template colliding --env err = %v, want duplicate PATHWAYS_HEAD error with gke-template-extract hint", err)
	}
}

func TestGeneratePathwaysManifest_DeploySPS(t *testing.T) {
	tests := []struct {
		name       string
		sidecar    string
		ramdiskDir string // empty disables MTC
	}{
		{name: "without sidecar"},
		{name: "with sidecar", sidecar: "sidecar:20260831-jax0.11.1"},
		{name: "MTC without sidecar", ramdiskDir: "/tmp/mtc_checkpoints"},
		{name: "MTC with sidecar", sidecar: "sidecar:20260831-jax0.11.1", ramdiskDir: "/tmp/mtc_checkpoints"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			setupMockMachineConfig(t)
			mockResponses := map[string][]shell.CommandResult{
				"gcloud compute machine-types describe ct5p-hightpu-4t --zone=us-central1-a --format=json": {
					{ExitCode: 0, Stdout: `{"accelerators": [{"guestAcceleratorCount": 4, "guestAcceleratorType": "tpu-v5p-slice"}]}`},
				},
			}
			mockExec := k8stest.NewMockExecutor(mockResponses)
			orc := newTestGKEOrchestrator(mockExec)
			orc.projectID = "mock-project"
			orc.clusterZones = []string{"us-central1-a"}
			orc.machineTypeClient = &MockMachineTypeClient{Executor: mockExec}
			orc.clusterDesc.NodePools = []gkeJobNodePool{
				{
					Name:            "v5p-pool",
					Config:          gkeNodePoolConfig{MachineType: "ct5p-hightpu-4t"},
					PlacementPolicy: &gkePlacementPolicy{TpuTopology: "2x2x2"},
				},
			}

			job := orchestrator.JobDefinition{
				WorkloadName:           "sps-v5p",
				NumSlices:              4,
				MaxRestarts:            30,
				ClusterLocation:        "us-central1-a",
				ComputeType:            "ct5p-hightpu-4t",
				Topology:               "2x2x2",
				IsPathwaysJob:          true,
				GKEMTCEnabled:          tc.ramdiskDir != "",
				GKEMTCRamdiskDirectory: tc.ramdiskDir,
				Pathways: orchestrator.PathwaysJobDefinition{
					DeploySPS:                   true,
					MaxSliceRestarts:            1000000,
					ServerImage:                 "server:jax-0.11.1",
					WorkerImage:                 "server:jax-0.11.1",
					ColocatedPythonSidecarImage: tc.sidecar,
					GCSLocation:                 "gs://my-bucket/sps",
					HeadNodePool:                "cpu-np",
				},
			}

			img, err := orc.BuildContainerImage(job)
			if err != nil || img != "" {
				t.Fatalf("BuildContainerImage() = (%q, %v), want (\"\", nil)", img, err)
			}

			profile, isDynamicSlicing, isStaticSlicing, err := orc.resolveHardwareRequirements(&job)
			if err != nil {
				t.Fatalf("resolveHardwareRequirements failed: %v", err)
			}
			manifest, err := orc.GeneratePathwaysManifest(job, "", profile, isDynamicSlicing, isStaticSlicing)
			if err != nil {
				t.Fatalf("GeneratePathwaysManifest failed: %v", err)
			}
			assertSPSManifest(t, manifest, tc.sidecar, tc.ramdiskDir)
			if got := fmt.Sprintf(spsEndpointFormat, job.WorkloadName); got != "sps-v5p-pathways-head-0-0.sps-v5p:29001" {
				t.Errorf("spsEndpointFormat gives %q, want sps-v5p-pathways-head-0-0.sps-v5p:29001", got)
			}
		})
	}
}

func assertSPSManifest(t *testing.T, manifest, sidecarImage, ramdiskDir string) {
	t.Helper()
	specs := pathwaysPodSpecs(t, manifest)
	head, ok := specs["pathways-head"]
	if !ok {
		t.Fatalf("pathways-head replicatedJob not found in manifest:\n%s", manifest)
	}
	worker, ok := specs["worker"]
	if !ok {
		t.Fatalf("worker replicatedJob not found in manifest:\n%s", manifest)
	}

	if len(head.InitContainers) != 0 {
		t.Errorf("pathways-head initContainers = %d, want 0", len(head.InitContainers))
	}
	if len(head.Containers) != 1 || head.Containers[0].Name != "pathways-rm" {
		t.Fatalf("pathways-head containers = %+v, want only [pathways-rm]", head.Containers)
	}
	if head.Containers[0].RestartPolicy != nil {
		t.Errorf("pathways-rm restartPolicy = %v, want unset on a regular container", *head.Containers[0].RestartPolicy)
	}
	if strings.Contains(manifest, "pathways-proxy") || strings.Contains(manifest, "workload-container") || strings.Contains(manifest, "successPolicy:") {
		t.Errorf("SPS manifest should not contain pathways-proxy, workload-container, or successPolicy:\n%s", manifest)
	}
	assertNoDevShm(t, "pathways-head", head)
	assertNoPodVolumes(t, "pathways-head", head, "cache", "sidecar-shared-memory")
	assertUniqueVolumeNames(t, "pathways-head", head)
	assertUniqueVolumeNames(t, "worker", worker)
	assertWorkerMTCVolumes(t, worker, ramdiskDir, sidecarImage != "")

	for _, want := range []string{
		"maxRestarts: 30",
		"restartStrategy: BlockingRecreate",
		"--instance_count=4",
		"--instance_type=tpuv5:2x2x2",
		"backoffLimit: 2000000",
		"backoffLimitPerIndex: 1000000",
	} {
		if !strings.Contains(manifest, want) {
			t.Errorf("SPS manifest missing %q:\n%s", want, manifest)
		}
	}
}

func TestValidatePathwaysSPSManifest(t *testing.T) {
	withHead := func(containers string) string {
		return "apiVersion: jobset.x-k8s.io/v1alpha2\nkind: JobSet\nspec:\n  replicatedJobs:\n  - name: pathways-head\n    template:\n      spec:\n        template:\n          spec:\n" + containers
	}
	tests := []struct {
		name      string
		deploySPS bool
		manifest  string
		wantErr   string
	}{
		{name: "resource manager only", deploySPS: true, manifest: withHead("            containers:\n            - name: pathways-rm\n")},
		{name: "stale template keeps the proxy", deploySPS: true, manifest: withHead("            initContainers:\n            - name: pathways-proxy\n            - name: pathways-rm\n"), wantErr: `runs container "pathways-proxy"`},
		{name: "stale template keeps the workload", deploySPS: true, manifest: withHead("            containers:\n            - name: pathways-rm\n            - name: workload-container-1\n"), wantErr: `runs container "workload-container-1"`},
		{name: "no pathways-head", deploySPS: true, manifest: "apiVersion: jobset.x-k8s.io/v1alpha2\nkind: JobSet\nmetadata:\n  name: stale\n", wantErr: "no pathways-head replicatedJob"},
		{name: "not an SPS job", manifest: withHead("            initContainers:\n            - name: pathways-proxy\n")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			opts := k8s.ManifestOptions{Pathways: orchestrator.PathwaysJobDefinition{DeploySPS: tc.deploySPS}}
			err := validatePathwaysSPSManifest(tc.manifest, opts)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("validatePathwaysSPSManifest() error = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || !strings.Contains(err.Error(), "re-extract pathways_jobset.tmpl") {
				t.Fatalf("validatePathwaysSPSManifest() error = %v, want %q with a re-extract hint", err, tc.wantErr)
			}
		})
	}
}

func TestWithSidecarNameArg(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want []string
	}{
		{name: "nil args", args: nil, want: []string{"--sidecar_name=external"}},
		{name: "other args", args: []string{"--foo=1"}, want: []string{"--foo=1", "--sidecar_name=external"}},
		{name: "user value kept", args: []string{"--sidecar_name=custom"}, want: []string{"--sidecar_name=custom"}},
		{name: "user value without equals kept", args: []string{"--sidecar_name", "custom"}, want: []string{"--sidecar_name", "custom"}},
		{name: "user single-dash value kept", args: []string{"-sidecar_name=custom"}, want: []string{"-sidecar_name=custom"}},
		{name: "user empty value kept", args: []string{"--sidecar_name="}, want: []string{"--sidecar_name="}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := withSidecarNameArg(tc.args); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("withSidecarNameArg(%v) = %v, want %v", tc.args, got, tc.want)
			}
		})
	}
}

// TestGeneratePathwaysManifest_SidecarNameArg verifies that pathways-proxy is
// told to use the external sidecar only when the colocated Python sidecar is
// enabled.
func TestGeneratePathwaysManifest_SidecarNameArg(t *testing.T) {
	tests := []struct {
		name     string
		headless bool
		sidecar  string
		wantArg  bool
	}{
		{name: "no sidecar"},
		{name: "sidecar", sidecar: "sidecar:latest", wantArg: true},
		{name: "headless no sidecar", headless: true},
		{name: "headless sidecar", headless: true, sidecar: "sidecar:latest", wantArg: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			manifest := renderPathwaysTestManifest(t, tc.headless, tc.sidecar, "", nil)
			head := pathwaysPodSpecs(t, manifest)["pathways-head"]
			if head == nil {
				t.Fatalf("pathways-head replicatedJob not found in manifest:\n%s", manifest)
			}
			proxy := findContainer(head, "pathways-proxy")
			if proxy == nil {
				t.Fatalf("pathways-proxy not found in manifest:\n%s", manifest)
			}
			count := 0
			for _, arg := range proxy.Args {
				if arg == "--sidecar_name=external" {
					count++
				}
			}
			want := 0
			if tc.wantArg {
				want = 1
			}
			if count != want {
				t.Errorf("pathways-proxy has --sidecar_name=external %d times, want %d (args: %v)", count, want, proxy.Args)
			}
		})
	}
}

// TestGeneratePathwaysManifest_SidecarNameArgUserValue verifies that a
// --sidecar_name passed through --pathways-proxy-args, with or without "=",
// is kept and gcluster does not add a second one.
func TestGeneratePathwaysManifest_SidecarNameArgUserValue(t *testing.T) {
	for _, proxyArgs := range []string{"--sidecar_name=custom", "--sidecar_name custom"} {
		t.Run(proxyArgs, func(t *testing.T) {
			setupMockMachineConfig(t)
			job := orchestrator.JobDefinition{
				WorkloadName:    "pathways-test",
				CommandToRun:    "python3 train.py",
				NumSlices:       2,
				ClusterLocation: "us-central1",
				ComputeType:     "n2-standard-2",
				IsPathwaysJob:   true,
				Pathways: orchestrator.PathwaysJobDefinition{
					ProxyServerImage:            "proxy:latest",
					ServerImage:                 "server:latest",
					WorkerImage:                 "worker:latest",
					ColocatedPythonSidecarImage: "sidecar:latest",
					GCSLocation:                 "gs://my-bucket",
					HeadNodePool:                "pathways-np",
					ProxyArgs:                   proxyArgs,
				},
			}
			mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
				"gcloud compute machine-types describe n2-standard-2 --zone=us-central1-a --format=json": {{ExitCode: 0, Stdout: `{"guestCpus": 2}`}},
			})
			orc := newTestGKEOrchestrator(mockExec)
			orc.projectID = "mock-project"
			orc.clusterZones = []string{"us-central1-a"}
			orc.clusterDesc.NodePools = []gkeJobNodePool{
				{Name: "default-pool", Config: gkeNodePoolConfig{MachineType: "n2-standard-2"}},
			}
			profile, isDynamicSlicing, isStaticSlicing, err := orc.resolveHardwareRequirements(&job)
			if err != nil {
				t.Fatalf("resolveHardwareRequirements failed: %v", err)
			}
			manifest, err := orc.GeneratePathwaysManifest(job, "test-image:latest", profile, isDynamicSlicing, isStaticSlicing)
			if err != nil {
				t.Fatalf("GeneratePathwaysManifest failed: %v", err)
			}

			head := pathwaysPodSpecs(t, manifest)["pathways-head"]
			if head == nil {
				t.Fatalf("pathways-head replicatedJob not found in manifest:\n%s", manifest)
			}
			proxy := findContainer(head, "pathways-proxy")
			if proxy == nil {
				t.Fatalf("pathways-proxy not found in manifest:\n%s", manifest)
			}
			want := strings.Fields(proxyArgs)
			i := slices.Index(proxy.Args, want[0])
			if i < 0 || !slices.Equal(proxy.Args[i:min(i+len(want), len(proxy.Args))], want) || slices.Contains(proxy.Args, "--sidecar_name=external") {
				t.Errorf("pathways-proxy args = %v, want %v kept and no --sidecar_name=external", proxy.Args, want)
			}
		})
	}
}

func unmarshalStrictWorkloadDoc(t *testing.T, kind, doc string) (*corev1.Service, *batchv1.Job) {
	t.Helper()
	switch kind {
	case "PersistentVolume":
		var pv corev1.PersistentVolume
		if err := k8syaml.UnmarshalStrict([]byte(doc), &pv); err != nil {
			t.Fatalf("UnmarshalStrict PersistentVolume failed: %v\n%s", err, doc)
		}
	case "PersistentVolumeClaim":
		var pvc corev1.PersistentVolumeClaim
		if err := k8syaml.UnmarshalStrict([]byte(doc), &pvc); err != nil {
			t.Fatalf("UnmarshalStrict PersistentVolumeClaim failed: %v\n%s", err, doc)
		}
	case "Service":
		var s corev1.Service
		if err := k8syaml.UnmarshalStrict([]byte(doc), &s); err != nil {
			t.Fatalf("UnmarshalStrict Service failed: %v\n%s", err, doc)
		}
		return &s, nil
	case "Job":
		var j batchv1.Job
		if err := k8syaml.UnmarshalStrict([]byte(doc), &j); err != nil {
			t.Fatalf("UnmarshalStrict Job failed: %v\n%s", err, doc)
		}
		return nil, &j
	default:
		t.Fatalf("unexpected Kubernetes document kind %q in:\n%s", kind, doc)
	}
	return nil, nil
}

func parseServiceAndJobDocs(t *testing.T, manifest string) (*corev1.Service, *batchv1.Job, []string) {
	t.Helper()
	docs, err := k8s.SplitYAMLDocuments(manifest)
	if err != nil {
		t.Fatalf("splitYAMLDocuments failed: %v\n%s", err, manifest)
	}
	var svc *corev1.Service
	var job *batchv1.Job
	var kinds []string
	for _, doc := range docs {
		var meta metav1.TypeMeta
		if err := k8syaml.Unmarshal([]byte(doc), &meta); err != nil {
			t.Fatalf("failed to unmarshal doc kind: %v\n%s", err, doc)
		}
		kinds = append(kinds, meta.Kind)
		s, j := unmarshalStrictWorkloadDoc(t, meta.Kind, doc)
		if s != nil {
			svc = s
		}
		if j != nil {
			job = j
		}
	}
	if svc == nil || job == nil {
		t.Fatalf("expected both Service and Job in manifest (got kinds %v):\n%s", kinds, manifest)
	}
	return svc, job, kinds
}

// assertHeadlessWorkloadService checks the headless Service and the two relations that make
// "<workload>-<index>.<workload>" resolve: the pod subdomain must equal the Service name, and the Service
// selector must be satisfied by the pod labels plus the batch.kubernetes.io/job-name label the Job controller adds.
func assertHeadlessWorkloadService(t *testing.T, svc *corev1.Service, k8sJob *batchv1.Job, workloadName string) {
	t.Helper()
	if svc.Name != workloadName || svc.Spec.ClusterIP != "None" || !svc.Spec.PublishNotReadyAddresses {
		t.Errorf("unexpected headless Service spec: %+v", svc)
	}
	wantLabels := map[string]string{"gcluster.google.com/workload": workloadName}
	if diff := cmp.Diff(wantLabels, svc.Labels); diff != "" {
		t.Errorf("Service labels should only carry workload label (-want +got):\n%s", diff)
	}
	wantSelector := map[string]string{
		"gcluster.google.com/workload": workloadName,
		"batch.kubernetes.io/job-name": workloadName,
	}
	if diff := cmp.Diff(wantSelector, svc.Spec.Selector); diff != "" {
		t.Errorf("Service selector mismatch (-want +got):\n%s", diff)
	}
	if got := k8sJob.Spec.Template.Spec.Subdomain; got != svc.Name {
		t.Errorf("pod subdomain = %q, want Service name %q", got, svc.Name)
	}
	effectivePodLabels := map[string]string{"batch.kubernetes.io/job-name": k8sJob.Name}
	for k, v := range k8sJob.Spec.Template.Labels {
		effectivePodLabels[k] = v
	}
	for k, v := range svc.Spec.Selector {
		if effectivePodLabels[k] != v {
			t.Errorf("Service selector %s=%s not satisfied by pod labels %v", k, v, effectivePodLabels)
		}
	}
}

// assertIndexedJobShape pins the standalone Job contract: Indexed, one completion per node, and backoffLimit 0
// (fail fast like the child Job in jobset.tmpl; --restarts is not mapped onto a standalone Job).
func assertIndexedJobShape(t *testing.T, k8sJob *batchv1.Job, wantParallelism int32) {
	t.Helper()
	if k8sJob.Spec.CompletionMode == nil || *k8sJob.Spec.CompletionMode != batchv1.IndexedCompletion {
		t.Errorf("CompletionMode = %v, want Indexed", k8sJob.Spec.CompletionMode)
	}
	if k8sJob.Spec.Parallelism == nil || *k8sJob.Spec.Parallelism != wantParallelism {
		t.Errorf("Parallelism = %v, want %d", k8sJob.Spec.Parallelism, wantParallelism)
	}
	if k8sJob.Spec.Completions == nil || *k8sJob.Spec.Completions != wantParallelism {
		t.Errorf("Completions = %v, want %d", k8sJob.Spec.Completions, wantParallelism)
	}
	if k8sJob.Spec.BackoffLimit == nil || *k8sJob.Spec.BackoffLimit != 0 {
		t.Errorf("BackoffLimit = %v, want 0", k8sJob.Spec.BackoffLimit)
	}
	if k8sJob.Spec.Template.Spec.RestartPolicy != corev1.RestartPolicyNever {
		t.Errorf("pod restartPolicy = %q, want Never", k8sJob.Spec.Template.Spec.RestartPolicy)
	}
}

func assertContainerHasMount(t *testing.T, c corev1.Container, mountPath string, wantReadOnly bool) {
	t.Helper()
	for _, vm := range c.VolumeMounts {
		if vm.MountPath == mountPath {
			if vm.ReadOnly != wantReadOnly {
				t.Errorf("mount %q ReadOnly = %v, want %v", mountPath, vm.ReadOnly, wantReadOnly)
			}
			return
		}
	}
	t.Errorf("container %q missing volumeMount %q (mounts: %+v)", c.Name, mountPath, c.VolumeMounts)
}

func assertGPUPodSpecFeatures(t *testing.T, podSpec corev1.PodSpec) {
	t.Helper()
	if podSpec.Subdomain != "gpu-idx-job" {
		t.Errorf("PodSpec.Subdomain = %q, want %q", podSpec.Subdomain, "gpu-idx-job")
	}
	if !podSpec.HostNetwork || podSpec.DNSPolicy != corev1.DNSClusterFirstWithHostNet {
		t.Errorf("HostNetwork=%v DNSPolicy=%q, want true and ClusterFirstWithHostNet", podSpec.HostNetwork, podSpec.DNSPolicy)
	}
	if podSpec.PriorityClassName != "high" || podSpec.ServiceAccountName != "workload-ksa" {
		t.Errorf("PriorityClassName=%q ServiceAccountName=%q, want high / workload-ksa", podSpec.PriorityClassName, podSpec.ServiceAccountName)
	}
	if len(podSpec.ImagePullSecrets) != 2 {
		t.Errorf("ImagePullSecrets = %+v, want 2 secrets", podSpec.ImagePullSecrets)
	}
	if len(podSpec.SchedulingGates) != 1 || podSpec.SchedulingGates[0].Name != "gke.io/topology-aware-auto-gpu-idx-job" {
		t.Errorf("SchedulingGates = %+v, want gke.io/topology-aware-auto-gpu-idx-job", podSpec.SchedulingGates)
	}
	if podSpec.Affinity == nil || len(podSpec.Tolerations) == 0 {
		t.Errorf("expected Affinity and Tolerations to be populated, got Affinity=%+v Tolerations=%+v", podSpec.Affinity, podSpec.Tolerations)
	}
}

func assertGPUMountsAndTimers(t *testing.T, k8sJob *batchv1.Job) {
	t.Helper()
	if k8sJob.Spec.TTLSecondsAfterFinished == nil || *k8sJob.Spec.TTLSecondsAfterFinished != 3600 {
		t.Errorf("TTLSecondsAfterFinished = %v, want 3600", k8sJob.Spec.TTLSecondsAfterFinished)
	}
	podSpec := k8sJob.Spec.Template.Spec
	if podSpec.TerminationGracePeriodSeconds == nil || *podSpec.TerminationGracePeriodSeconds != 60 {
		t.Errorf("TerminationGracePeriodSeconds = %v, want 60", podSpec.TerminationGracePeriodSeconds)
	}
	if podSpec.NodeSelector["team"] != "ml" {
		t.Errorf("NodeSelector[team] = %q, want ml (got %+v)", podSpec.NodeSelector["team"], podSpec.NodeSelector)
	}
	assertContainerHasMount(t, podSpec.Containers[0], "/mnt/shared", true)
	assertContainerHasMount(t, podSpec.Containers[0], "/tmp/mtc", false)
}

// newGPUDerivationTestOrc returns an orchestrator wired for a NAP-provisioned g2-standard-48 (4x L4) job with a
// pre-existing "shared-data" PVC.
func newGPUDerivationTestOrc(t *testing.T) *GKEOrchestrator {
	t.Helper()
	setupMockMachineConfig(t)
	mockResponses := map[string][]shell.CommandResult{
		"gcloud compute machine-types describe g2-standard-48 --zone=us-central1-a --format=json": {
			{ExitCode: 0, Stdout: `{"guestCpus": 48, "memoryMb": 196608, "accelerators": [{"guestAcceleratorCount": 4, "guestAcceleratorType": "nvidia-l4"}]}`},
		},
	}
	mockExec := k8stest.NewMockExecutor(mockResponses)
	orc := newTestGKEOrchestrator(mockExec)
	orc.projectID = "mock-project"
	orc.clusterZones = []string{"us-central1-a"}
	orc.napEnabled = true
	orc.napLimits = map[string]int64{"nvidia-l4": 16, "cpu": 1000, "memory": 1000}
	orc.machineTypeClient = &MockMachineTypeClient{Executor: mockExec}
	orc.clusterDesc.NodePools = []gkeJobNodePool{
		{Name: "gpu-pool", Config: gkeNodePoolConfig{MachineType: "g2-standard-48"}},
	}
	return orc
}

// gpuDerivationJobDef returns a job exercising every optional manifest input (exit codes, env, priority class,
// SA, pull secrets, node constraints, MTC, GCS mounts) for the two-node GPU pipeline tests.
func gpuDerivationJobDef(workloadName string) orchestrator.JobDefinition {
	return orchestrator.JobDefinition{
		WorkloadName:                  workloadName,
		CommandToRun:                  "torchrun train.py",
		ComputeType:                   "g2-standard-48",
		NumSlices:                     1,
		NodesPerSlice:                 2,
		MaxRestarts:                   3,
		TtlSecondsAfterFinished:       3600,
		TerminationGracePeriodSeconds: 60,
		ClusterLocation:               "us-central1-a",
		ProjectID:                     "mock-project",
		KueueQueueName:                "user-queue",
		GKEScheduler:                  "gke.io/topology-aware-auto",
		PriorityClassName:             "high",
		ServiceAccountName:            "workload-ksa",
		ImagePullSecrets:              "regcred-a,regcred-b",
		RestartOnExitCodes:            []int{137, 143},
		NodeConstraint:                map[string]string{"team": "ml"},
		GKENAPProvisioning:            "spot",
		MLDiagnosticsEnabled:          true,
		GKEMTCEnabled:                 true,
		GKEMTCRamdiskDirectory:        "/tmp/mtc",
		Verbose:                       true,
		RawMounts:                     []string{"shared-data;/mnt/shared;ro"},
		Env:                           map[string]string{"USER_VAR": "hello"},
	}
}

func TestGenerateJobManifest_GPUDerivationPipeline(t *testing.T) {
	orc := newGPUDerivationTestOrc(t)
	jobDef := gpuDerivationJobDef("gpu-idx-job")

	profile, isDyn, isStat, err := orc.resolveHardwareRequirements(&jobDef)
	if err != nil {
		t.Fatalf("resolveHardwareRequirements failed: %v", err)
	}
	opts, err := orc.PrepareManifestOptions(jobDef, "registry.local/trainer:v1", profile, isDyn, isStat)
	if err != nil {
		t.Fatalf("PrepareManifestOptions failed: %v", err)
	}
	manifest, err := orc.GenerateJobManifest(opts, profile)
	if err != nil {
		t.Fatalf("GenerateJobManifest failed: %v", err)
	}

	svc, k8sJob, kinds := parseServiceAndJobDocs(t, manifest)
	if diff := cmp.Diff([]string{"Service", "Job"}, kinds); diff != "" {
		t.Errorf("document order mismatch (-want +got):\n%s", diff)
	}
	assertHeadlessWorkloadService(t, svc, k8sJob, "gpu-idx-job")
	assertIndexedJobShape(t, k8sJob, 2)

	wantJobLabels := map[string]string{
		"gcluster.google.com/workload": "gpu-idx-job",
		"kueue.x-k8s.io/queue-name":    "user-queue",
		"managed-mldiagnostics-gke":    "true",
	}
	if diff := cmp.Diff(wantJobLabels, k8sJob.Labels); diff != "" {
		t.Errorf("Job labels mismatch (-want +got):\n%s", diff)
	}
	if k8sJob.Spec.Suspend == nil || !*k8sJob.Spec.Suspend {
		t.Errorf("expected Job.Spec.Suspend=true when KueueQueueName is set, got %v", k8sJob.Spec.Suspend)
	}
	if k8sJob.Spec.PodFailurePolicy == nil || len(k8sJob.Spec.PodFailurePolicy.Rules) != 1 || k8sJob.Spec.PodFailurePolicy.Rules[0].OnExitCodes == nil || k8sJob.Spec.PodFailurePolicy.Rules[0].OnExitCodes.ContainerName == nil || *k8sJob.Spec.PodFailurePolicy.Rules[0].OnExitCodes.ContainerName != "workload-container" {
		t.Errorf("expected PodFailurePolicy scoped to workload-container on Job, got %+v", k8sJob.Spec.PodFailurePolicy)
	}
	assertGPUPodSpecFeatures(t, k8sJob.Spec.Template.Spec)
	assertGPUMountsAndTimers(t, k8sJob)
	assertContainerEnvMap(t, k8sJob.Spec.Template.Spec.Containers[0], map[string]string{
		"MASTER_ADDR":        "gpu-idx-job-0.gpu-idx-job",
		"NCCL_DEBUG":         "INFO",
		"USER_VAR":           "hello",
		"WORKERS_0_HOSTNAME": "gpu-idx-job-0.gpu-idx-job",
	})
}

func assertTPUv7xDerivedJob(t *testing.T, jobDef orchestrator.JobDefinition, svc *corev1.Service, k8sJob *batchv1.Job) {
	t.Helper()
	if jobDef.NodesPerSlice != 2 || jobDef.PlacementPolicy != "tpu7x-16-2x2x2-placement-policy" {
		t.Errorf("derived NodesPerSlice=%d PlacementPolicy=%q, want 2 and tpu7x-16-2x2x2-placement-policy", jobDef.NodesPerSlice, jobDef.PlacementPolicy)
	}
	assertHeadlessWorkloadService(t, svc, k8sJob, "tpu7x-idx-job")
	assertIndexedJobShape(t, k8sJob, 2)
	podSpec := k8sJob.Spec.Template.Spec
	if !podSpec.HostNetwork || podSpec.DNSPolicy != corev1.DNSClusterFirstWithHostNet {
		t.Errorf("TPU pod hostNetwork=%v dnsPolicy=%q, want true and ClusterFirstWithHostNet", podSpec.HostNetwork, podSpec.DNSPolicy)
	}
	if got := k8sJob.Spec.Template.Spec.NodeSelector["cloud.google.com/placement-policy-name"]; got != "tpu7x-16-2x2x2-placement-policy" {
		t.Errorf("NodeSelector placement-policy-name = %q, want tpu7x-16-2x2x2-placement-policy", got)
	}
	if got := k8sJob.Spec.Template.Annotations["cloud.google.com/gke-tpu-slice-topology"]; got != "2x2x2" {
		t.Errorf("pod topology annotation = %q, want 2x2x2", got)
	}
	if got := k8sJob.Spec.Template.Annotations["gke-gcsfuse/volumes"]; got != "true" {
		t.Errorf("pod gcsfuse annotation = %q, want true", got)
	}
}

func TestGenerateJobManifest_TPUv7xDerivationPipeline(t *testing.T) {
	setupMockMachineConfig(t)
	mockResponses := map[string][]shell.CommandResult{
		"gcloud compute machine-types describe tpu7x-standard-4t --zone=us-central1-a --format=json": {
			{ExitCode: 0, Stdout: `{"accelerators": [{"guestAcceleratorCount": 4, "guestAcceleratorType": "tpu-v7x-slice"}]}`},
		},
		"gcloud compute resource-policies describe tpu7x-16-2x2x2-placement-policy --region=us-central1 --project=mock-project --format=json": {
			{ExitCode: 0, Stdout: `{"name":"tpu7x-16-2x2x2-placement-policy","region":"us-central1","workloadPolicy":{"type":"HIGH_THROUGHPUT","acceleratorTopology":"2x2x2"}}`},
		},
	}
	mockExec := k8stest.NewMockExecutor(mockResponses)
	orc := newTestGKEOrchestrator(mockExec)
	orc.projectID = "mock-project"
	orc.client.Namespace = "ml-ns"
	orc.clusterZones = []string{"us-central1-a"}
	orc.machineTypeClient = &MockMachineTypeClient{Executor: mockExec}
	orc.clusterDesc.NodePools = []gkeJobNodePool{
		{Name: "v7x-pool", Config: gkeNodePoolConfig{MachineType: "tpu7x-standard-4t"}},
	}

	jobDef := orchestrator.JobDefinition{
		WorkloadName:          "tpu7x-idx-job",
		CommandToRun:          "python3 train.py",
		ComputeType:           "tpu7x-standard-4t",
		Topology:              "2x2x2",
		NumSlices:             1,
		ClusterLocation:       "us-central1-a",
		ProjectID:             "mock-project",
		UseParallelContainers: true,
		DryRunManifest:        "/tmp/dry.yaml",
		RawMounts:             []string{"gs://my-ckpt-bucket;/ckpt;rw;profile=training"},
	}
	profile, isDyn, isStat, err := orc.resolveHardwareRequirements(&jobDef)
	if err != nil {
		t.Fatalf("resolveHardwareRequirements failed: %v", err)
	}
	opts, err := orc.PrepareManifestOptions(jobDef, "registry.local/jax:v7x", profile, isDyn, isStat)
	if err != nil {
		t.Fatalf("PrepareManifestOptions failed: %v", err)
	}
	manifest, err := orc.GenerateJobManifest(opts, profile)
	if err != nil {
		t.Fatalf("GenerateJobManifest failed: %v", err)
	}

	svc, k8sJob, kinds := parseServiceAndJobDocs(t, manifest)
	if diff := cmp.Diff([]string{"PersistentVolume", "PersistentVolumeClaim", "Service", "Job"}, kinds); diff != "" {
		t.Errorf("document order mismatch (-want +got):\n%s", diff)
	}
	assertTPUv7xDerivedJob(t, jobDef, svc, k8sJob)
	if len(k8sJob.Spec.Template.Spec.Containers) != 2 {
		t.Fatalf("expected 2 parallel containers, got %d", len(k8sJob.Spec.Template.Spec.Containers))
	}
	for _, c := range k8sJob.Spec.Template.Spec.Containers {
		assertContainerHasMount(t, c, "/ckpt", false)
		assertContainerEnvMap(t, c, map[string]string{
			"MASTER_ADDR":        "tpu7x-idx-job-0.tpu7x-idx-job",
			"WORKERS_0_HOSTNAME": "tpu7x-idx-job-0.tpu7x-idx-job",
		})
	}
}

// TestGenerateWorkloadManifests_GPUUserEnvReplacesVerboseDefaults checks that --env replaces the --verbose GPU
// default (and every other env default) in the shared pod_template, for both the JobSet and the Job renderer.
func TestGenerateWorkloadManifests_GPUUserEnvReplacesVerboseDefaults(t *testing.T) {
	for _, tc := range []struct {
		name     string
		generate func(*GKEOrchestrator, k8s.ManifestOptions, k8s.JobProfile) (string, error)
		specs    func(*testing.T, string) map[string]*corev1.PodSpec
	}{
		{name: "JobSet", generate: (*GKEOrchestrator).GenerateGKEManifest, specs: pathwaysPodSpecs},
		{name: "Job", generate: (*GKEOrchestrator).GenerateJobManifest, specs: func(t *testing.T, manifest string) map[string]*corev1.PodSpec {
			_, job, _ := parseServiceAndJobDocs(t, manifest)
			return map[string]*corev1.PodSpec{"job": &job.Spec.Template.Spec}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertUserEnvReplacesDefaults(t, func(t *testing.T, mutate func(*orchestrator.JobDefinition)) map[string]map[string]string {
				orc := newGPUDerivationTestOrc(t)
				job := gpuDerivationJobDef("gpu-env-job")
				job.Verbose = true
				job.Env = nil // the baseline must carry no user env
				mutate(&job)
				profile, isDyn, isStat, err := orc.resolveHardwareRequirements(&job)
				if err != nil {
					t.Fatalf("resolveHardwareRequirements failed: %v", err)
				}
				opts, err := orc.PrepareManifestOptions(job, "registry.local/trainer:v1", profile, isDyn, isStat)
				if err != nil {
					t.Fatalf("PrepareManifestOptions failed: %v", err)
				}
				manifest, err := tc.generate(orc, opts, profile)
				if err != nil {
					t.Fatalf("%s render failed: %v", tc.name, err)
				}
				envs := envByContainer(t, tc.specs(t, manifest))
				if len(job.Env) == 0 {
					for k, m := range envs {
						if _, ok := m["NCCL_DEBUG"]; !ok {
							t.Fatalf("baseline %s %s missing NCCL_DEBUG verbose default: %+v", tc.name, k, m)
						}
					}
				}
				return envs
			}, workloadEnvList)
		})
	}
}

func TestGenerateJobManifest_CoordinatorEnvAndOptions(t *testing.T) {
	setupMockMachineConfig(t)
	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	orc.projectID = "mock-project"
	orc.clusterZones = []string{"us-central1-a"}
	profile := k8s.JobProfile{IsCPUMachine: true, CapacityCount: 4}

	t.Run("CPU job with empty KueueQueueName, custom SchedulerName, and caller env immutability", func(t *testing.T) {
		userEnv := map[string]string{"MASTER_ADDR": "custom-master:29500"}
		opts := k8s.ManifestOptions{
			WorkloadName:    "cpu-job",
			FullImageName:   "alpine:3.20",
			CommandToRun:    "echo ok",
			ComputeType:     "n2-standard-4",
			MachineType:     "n2-standard-4",
			ClusterLocation: "us-central1-a",
			KueueQueueName:  "",
			SchedulerName:   "custom-scheduler",
			NumSlices:       1,
			NodesPerSlice:   1,
			Env:             userEnv,
		}
		manifest, err := orc.GenerateJobManifest(opts, profile)
		if err != nil {
			t.Fatalf("GenerateJobManifest failed: %v", err)
		}
		if len(userEnv) != 1 {
			t.Errorf("caller userEnv map was mutated: %+v", userEnv)
		}
		_, k8sJob, _ := parseServiceAndJobDocs(t, manifest)
		if _, hasQueue := k8sJob.Labels["kueue.x-k8s.io/queue-name"]; hasQueue {
			t.Errorf("expected empty KueueQueueName to omit kueue.x-k8s.io/queue-name label, got %+v", k8sJob.Labels)
		}
		if k8sJob.Spec.Suspend != nil {
			t.Errorf("expected empty KueueQueueName to omit Job.Spec.Suspend, got %v", *k8sJob.Spec.Suspend)
		}
		assertIndexedJobShape(t, k8sJob, 1)
		if k8sJob.Spec.Template.Spec.HostNetwork || k8sJob.Spec.Template.Spec.SchedulerName != "custom-scheduler" {
			t.Errorf("HostNetwork=%v SchedulerName=%q, want false and custom-scheduler", k8sJob.Spec.Template.Spec.HostNetwork, k8sJob.Spec.Template.Spec.SchedulerName)
		}
		assertContainerEnvMap(t, k8sJob.Spec.Template.Spec.Containers[0], map[string]string{
			"MASTER_ADDR":        "custom-master:29500",
			"WORKERS_0_HOSTNAME": "cpu-job-0.cpu-job",
		})
	})

	t.Run("empty WorkloadName omits coordinator env and subdomain", func(t *testing.T) {
		opts := k8s.ManifestOptions{
			FullImageName:   "alpine:3.20",
			CommandToRun:    "echo ok",
			ComputeType:     "n2-standard-4",
			MachineType:     "n2-standard-4",
			ClusterLocation: "us-central1-a",
			NumSlices:       1,
			NodesPerSlice:   1,
		}
		manifest, err := orc.GenerateJobManifest(opts, profile)
		if err != nil {
			t.Fatalf("GenerateJobManifest failed: %v", err)
		}
		_, k8sJob, _ := parseServiceAndJobDocs(t, manifest)
		if k8sJob.Spec.Template.Spec.Subdomain != "" || len(k8sJob.Spec.Template.Spec.Containers[0].Env) != 0 {
			t.Errorf("expected empty Subdomain and Env, got Subdomain=%q Env=%+v", k8sJob.Spec.Template.Spec.Subdomain, k8sJob.Spec.Template.Spec.Containers[0].Env)
		}
	})

	t.Run("rejects multi-slice NumSlices > 1", func(t *testing.T) {
		opts := k8s.ManifestOptions{
			WorkloadName:    "multi-slice",
			FullImageName:   "alpine:3.20",
			CommandToRun:    "echo ok",
			ComputeType:     "n2-standard-4",
			MachineType:     "n2-standard-4",
			ClusterLocation: "us-central1-a",
			NumSlices:       2,
			NodesPerSlice:   2,
		}
		if _, err := orc.GenerateJobManifest(opts, profile); err == nil || !strings.Contains(err.Error(), "JobSet") {
			t.Errorf("expected multi-slice error mentioning JobSet, got: %v", err)
		}
	})
}

func parseStrictJobSetTemplates(t *testing.T, manifest string) (map[string]string, map[string]batchv1.JobTemplateSpec) {
	t.Helper()
	var raw struct {
		Metadata metav1.ObjectMeta `json:"metadata"`
		Spec     struct {
			ReplicatedJobs []struct {
				Name     string          `json:"name"`
				Template json.RawMessage `json:"template"`
			} `json:"replicatedJobs"`
		} `json:"spec"`
	}
	if err := k8syaml.Unmarshal([]byte(manifest), &raw); err != nil {
		t.Fatalf("failed to unmarshal JobSet envelope: %v\n%s", err, manifest)
	}
	out := make(map[string]batchv1.JobTemplateSpec, len(raw.Spec.ReplicatedJobs))
	for _, rj := range raw.Spec.ReplicatedJobs {
		var jt batchv1.JobTemplateSpec
		if err := k8syaml.UnmarshalStrict(rj.Template, &jt); err != nil {
			t.Fatalf("UnmarshalStrict JobTemplateSpec for replicatedJob %q failed: %v\n%s", rj.Name, err, string(rj.Template))
		}
		out[rj.Name] = jt
	}
	return raw.Metadata.Labels, out
}

func assertPathwaysStrictPodAuth(t *testing.T, name string, spec corev1.PodSpec) {
	t.Helper()
	if spec.PriorityClassName != "high-pw" || spec.ServiceAccountName != "pw-ksa" || len(spec.ImagePullSecrets) != 1 {
		t.Errorf("%s pod_auth_and_priority mismatch: %+v", name, spec)
	}
}

func TestGenerateJobSetAndPathways_SharedBaseBlocksStrict(t *testing.T) {
	setupMockMachineConfig(t)
	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"gcloud compute machine-types describe ct5lp-hightpu-4t --zone=us-central1-a --format=json": {
			{ExitCode: 0, Stdout: `{"guestCpus": 112, "memoryMb": 196608, "accelerators": [{"guestAcceleratorCount": 4, "guestAcceleratorType": "tpu-v5-lite-podslice"}]}`},
		},
	})
	orc := newTestGKEOrchestrator(mockExec)
	orc.projectID = "mock-project"
	orc.clusterZones = []string{"us-central1-a"}
	orc.napEnabled = true
	orc.napLimits = map[string]int64{"tpu-v5-lite-podslice": 16, "cpu": 1000, "memory": 1000}
	orc.machineTypeClient = &MockMachineTypeClient{Executor: mockExec}
	profile := k8s.JobProfile{CapacityCount: 4}

	pwJob := orchestrator.JobDefinition{
		WorkloadName:         "pw-strict",
		CommandToRun:         "python3 train.py",
		ComputeType:          "v5litepod-4",
		MachineType:          "ct5lp-hightpu-4t",
		Topology:             "2x2",
		NumSlices:            1,
		NodesPerSlice:        1,
		ClusterLocation:      "us-central1-a",
		ProjectID:            "mock-project",
		KueueQueueName:       "pw-queue",
		PriorityClassName:    "high-pw",
		ServiceAccountName:   "pw-ksa",
		ImagePullSecrets:     "pw-secret",
		RestartOnExitCodes:   []int{42},
		NodeConstraint:       map[string]string{"env": "prod"},
		GKENAPProvisioning:   "spot",
		MLDiagnosticsEnabled: true,
		IsPathwaysJob:        true,
		Pathways: orchestrator.PathwaysJobDefinition{
			GCSLocation:  "gs://pw-scratch",
			HeadNodePool: "cpu-np",
		},
	}

	pwManifest, err := orc.GeneratePathwaysManifest(pwJob, "img:v1", profile, false, false)
	if err != nil {
		t.Fatalf("GeneratePathwaysManifest failed: %v", err)
	}
	pwLabels, pwTemplates := parseStrictJobSetTemplates(t, pwManifest)
	if pwLabels["kueue.x-k8s.io/queue-name"] != "pw-queue" || pwLabels["managed-mldiagnostics-gke"] != "true" {
		t.Errorf("unexpected Pathways JobSet labels: %+v", pwLabels)
	}
	assertPathwaysStrictPodAuth(t, "pathways-head", pwTemplates["pathways-head"].Spec.Template.Spec)
	workerSpec := pwTemplates["worker"].Spec.Template.Spec
	assertPathwaysStrictPodAuth(t, "worker", workerSpec)
	if workerSpec.NodeSelector["env"] != "prod" || workerSpec.Affinity == nil || len(workerSpec.Tolerations) == 0 {
		t.Errorf("worker pod_placement mismatch: NodeSelector=%+v Affinity=%+v Tolerations=%+v", workerSpec.NodeSelector, workerSpec.Affinity, workerSpec.Tolerations)
	}

	opts, err := orc.PrepareManifestOptions(pwJob, "img:v1", profile, false, false)
	if err != nil {
		t.Fatalf("PrepareManifestOptions failed: %v", err)
	}
	jsManifest, err := orc.GenerateGKEManifest(opts, profile)
	if err != nil {
		t.Fatalf("GenerateGKEManifest failed: %v", err)
	}
	_, jsTemplates := parseStrictJobSetTemplates(t, jsManifest)
	mainJob := jsTemplates["main-job"]
	assertPathwaysStrictPodAuth(t, "main-job", mainJob.Spec.Template.Spec)
	if mainJob.Spec.PodFailurePolicy == nil || mainJob.Spec.Template.Spec.NodeSelector["env"] != "prod" {
		t.Errorf("main-job strict JobTemplateSpec mismatch: %+v", mainJob)
	}
}

func TestGenerateManifest_YAMLInjectionRejectedInBaseBlocks(t *testing.T) {
	setupMockMachineConfig(t)
	cpuResp := shell.CommandResult{ExitCode: 0, Stdout: `{"guestCpus": 4}`}
	tpuResp := shell.CommandResult{ExitCode: 0, Stdout: `{"guestCpus": 112, "memoryMb": 196608, "accelerators": [{"guestAcceleratorCount": 4, "guestAcceleratorType": "tpu-v6e-slice"}]}`}
	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"gcloud compute machine-types describe n2-standard-4 --zone=us-central1-a --format=json": {cpuResp, cpuResp, cpuResp, cpuResp, cpuResp, cpuResp, cpuResp, cpuResp, cpuResp, cpuResp, cpuResp, cpuResp},
		"gcloud compute machine-types describe tpu-v6e-slice --zone=us-central1-a --format=json": {tpuResp, tpuResp, tpuResp, tpuResp},
	})
	orc := newTestGKEOrchestrator(mockExec)
	orc.projectID = "mock-project"
	orc.clusterZones = []string{"us-central1-a"}
	orc.machineTypeClient = &MockMachineTypeClient{Executor: mockExec}
	profile := k8s.JobProfile{IsCPUMachine: true, CapacityCount: 4}

	cases := []struct {
		name   string
		useTPU bool
		mutate func(*k8s.ManifestOptions, *orchestrator.JobDefinition)
	}{
		{
			name: "WorkloadName injection in workload_labels",
			mutate: func(o *k8s.ManifestOptions, j *orchestrator.JobDefinition) {
				o.WorkloadName = "bad\n  injectedLabel: pwn"
				j.WorkloadName = o.WorkloadName
			},
		},
		{
			name: "KueueQueueName injection in workload_labels",
			mutate: func(o *k8s.ManifestOptions, j *orchestrator.JobDefinition) {
				o.KueueQueueName = "q\n  injectedLabel: pwn"
				j.KueueQueueName = o.KueueQueueName
			},
		},
		{
			name: "ServiceAccountName injection in pod_auth_and_priority",
			mutate: func(o *k8s.ManifestOptions, j *orchestrator.JobDefinition) {
				o.ServiceAccountName = "ksa\n  hostPID: true"
				j.ServiceAccountName = o.ServiceAccountName
			},
		},
		{
			name: "PriorityClassName injection in pod_auth_and_priority",
			mutate: func(o *k8s.ManifestOptions, j *orchestrator.JobDefinition) {
				o.PriorityClassName = "high\n  privileged: true"
				j.PriorityClassName = o.PriorityClassName
			},
		},
		{
			name:   "TelemetryCollectorImage injection in telemetry_sidecar",
			useTPU: true,
			mutate: func(o *k8s.ManifestOptions, j *orchestrator.JobDefinition) {
				o.MLDiagnosticsEnabled = true
				o.TelemetryCollectorImage = "registry.local/col:v1\n    securityContext:\n      privileged: true"
				o.TelemetryCollectorPort = 8889
				j.MLDiagnosticsEnabled = true
				j.MLDiagnosticsImage = o.TelemetryCollectorImage
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := profile
			mt := "n2-standard-4"
			ct := "n2-standard-4"
			topo := ""
			if tc.useTPU {
				p = k8s.JobProfile{CapacityCount: 4}
				mt = "tpu-v6e-slice"
				ct = "v6e-4"
				topo = "2x2"
			}
			opts := k8s.ManifestOptions{
				WorkloadName:    "safe-job",
				FullImageName:   "alpine:3.20",
				CommandToRun:    "echo ok",
				ComputeType:     mt,
				MachineType:     mt,
				ClusterLocation: "us-central1-a",
				NumSlices:       1,
				NodesPerSlice:   1,
			}
			pwJob := orchestrator.JobDefinition{
				WorkloadName:    "safe-job",
				CommandToRun:    "echo ok",
				ComputeType:     ct,
				MachineType:     mt,
				Topology:        topo,
				ClusterLocation: "us-central1-a",
				NumSlices:       1,
				NodesPerSlice:   1,
				Pathways:        orchestrator.PathwaysJobDefinition{GCSLocation: "gs://bkt", HeadNodePool: "head-np"},
			}
			tc.mutate(&opts, &pwJob)

			if _, err := orc.GenerateJobManifest(opts, p); !errors.Is(err, yamltemplate.ErrYAMLInjection) {
				t.Errorf("GenerateJobManifest error = %v, want wrap of ErrYAMLInjection", err)
			}
			if _, err := orc.GenerateGKEManifest(opts, p); !errors.Is(err, yamltemplate.ErrYAMLInjection) {
				t.Errorf("GenerateGKEManifest error = %v, want wrap of ErrYAMLInjection", err)
			}
			if _, err := orc.GeneratePathwaysManifest(pwJob, "alpine:3.20", p, false, false); !errors.Is(err, yamltemplate.ErrYAMLInjection) {
				t.Errorf("GeneratePathwaysManifest error = %v, want wrap of ErrYAMLInjection", err)
			}
		})
	}
}

func assertPodFailurePolicyContainers(t *testing.T, pfp *batchv1.PodFailurePolicy, wantContainers []string) {
	t.Helper()
	if pfp == nil {
		t.Fatalf("expected non-nil PodFailurePolicy, want containers %v", wantContainers)
	}
	var got []string
	for _, r := range pfp.Rules {
		if r.OnExitCodes != nil && r.OnExitCodes.ContainerName != nil {
			got = append(got, *r.OnExitCodes.ContainerName)
		}
	}
	if diff := cmp.Diff(wantContainers, got); diff != "" {
		t.Errorf("PodFailurePolicy containerNames mismatch (-want +got):\n%s", diff)
	}
}

func mustGenerateJobManifest(t *testing.T, orc *GKEOrchestrator, opts k8s.ManifestOptions, profile k8s.JobProfile) string {
	t.Helper()
	m, err := orc.GenerateJobManifest(opts, profile)
	if err != nil {
		t.Fatalf("GenerateJobManifest failed: %v", err)
	}
	return m
}

func TestPodFailurePolicy_SidecarContainerScoping(t *testing.T) {
	setupMockMachineConfig(t)
	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"gcloud compute machine-types describe n2-standard-4 --zone=us-central1-a --format=json": {
			{ExitCode: 0, Stdout: `{"guestCpus": 4, "memoryMb": 16384}`},
			{ExitCode: 0, Stdout: `{"guestCpus": 4, "memoryMb": 16384}`},
		},
	})
	orc := newTestGKEOrchestrator(mockExec)
	orc.clusterZones = []string{"us-central1-a"}
	profile := k8s.JobProfile{IsCPUMachine: true, CapacityCount: 4}

	pureJob := orchestrator.JobDefinition{
		WorkloadName:       "no-sidecar-pfp",
		CommandToRun:       "echo hi",
		ComputeType:        "n2-standard-4",
		MachineType:        "n2-standard-4",
		ClusterLocation:    "us-central1-a",
		NumSlices:          1,
		NodesPerSlice:      1,
		RestartOnExitCodes: []int{143, 42},
	}
	pureOpts, err := orc.PrepareManifestOptions(pureJob, "registry.local/app:v1", profile, false, false)
	if err != nil {
		t.Fatalf("PrepareManifestOptions failed: %v", err)
	}
	_, pureK8sJob, _ := parseServiceAndJobDocs(t, mustGenerateJobManifest(t, orc, pureOpts, profile))
	// Always scoped, even without sidecars: a pod-wide rule would evaluate exit codes of containers gcluster
	// does not control (custom base.tmpl sidecars, cluster webhook injections).
	assertPodFailurePolicyContainers(t, pureK8sJob.Spec.PodFailurePolicy, []string{"workload-container"})

	parallelOpts := pureOpts
	parallelOpts.ParallelContainers = 2
	if diff := cmp.Diff([]string{"workload-container-1", "workload-container-2"}, podFailurePolicyContainers(parallelOpts)); diff != "" {
		t.Errorf("podFailurePolicyContainers with parallel containers (-want +got):\n%s", diff)
	}

	fuseJob := pureJob
	fuseJob.WorkloadName = "fuse-sidecar-pfp"
	fuseJob.RawMounts = []string{"gs://my-bkt;/mnt/gcs;ro"}
	fuseOpts, err := orc.PrepareManifestOptions(fuseJob, "registry.local/app:v1", profile, false, false)
	if err != nil {
		t.Fatalf("PrepareManifestOptions with GCSFuse failed: %v", err)
	}
	_, fuseK8sJob, _ := parseServiceAndJobDocs(t, mustGenerateJobManifest(t, orc, fuseOpts, profile))
	assertPodFailurePolicyContainers(t, fuseK8sJob.Spec.PodFailurePolicy, []string{"workload-container"})
}
func makeDockerConfigSecret(name string, authHosts ...string) unstructured.Unstructured {
	auths := make(map[string]map[string]string, len(authHosts))
	for _, h := range authHosts {
		auths[h] = map[string]string{"auth": base64.StdEncoding.EncodeToString([]byte("user:pass"))}
	}
	raw, _ := json.Marshal(map[string]any{"auths": auths})
	return unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Secret",
			"metadata":   map[string]any{"name": name},
			"type":       string(corev1.SecretTypeDockerConfigJson),
			"data": map[string]any{
				corev1.DockerConfigJsonKey: base64.StdEncoding.EncodeToString(raw),
			},
		},
	}
}

func newCachedTestOrchestrator() *GKEOrchestrator {
	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	orc.machineCapCache = testMachineCapCache()
	return orc
}

func testMachineCapCache() map[string]MachineTypeCap {
	tpuCap := MachineTypeCap{
		GuestCpus:    112,
		MemoryMb:     196608,
		Accelerators: []MachineAcceleratorCap{{Count: 4, Type: "tpu-v6e-slice"}},
	}
	return map[string]MachineTypeCap{
		"n2-standard-4:us-central1-a": {GuestCpus: 4, MemoryMb: 16000},
		"tpu-v6e-slice:us-central1-a": tpuCap,
	}
}

func TestImagePullSecrets_MultiImageMatching(t *testing.T) {
	setupMockMachineConfig(t)

	malformed := unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Secret",
			"metadata":   map[string]any{"name": "bad-json"},
			"type":       string(corev1.SecretTypeDockerConfigJson),
			"data":       map[string]any{corev1.DockerConfigJsonKey: base64.StdEncoding.EncodeToString([]byte("{not-json"))},
		},
	}
	orc := newCachedTestOrchestrator()
	orc.client.KubeClient = &k8stest.MockKubeClient{
		Objects: map[string][]unstructured.Unstructured{
			"secrets": {
				malformed,
				makeDockerConfigSecret("dockerhub-sec", "https://index.docker.io/v1/", "https://index.docker.io/v1/access-token"),
				makeDockerConfigSecret("ipv6-sidecar-sec", "https://[fd00::1]:5000"),
				makeDockerConfigSecret("team-a-sec", "harbor.local:8443/team-a"),
				makeDockerConfigSecret("team-b-sec", "harbor.local:8443/team-b"),
			},
		},
	}

	tpuJob := orchestrator.JobDefinition{
		WorkloadName:         "multi-img-tpu",
		CommandToRun:         "python3 train.py",
		ComputeType:          "v6e-4",
		MachineType:          "tpu-v6e-slice",
		Topology:             "2x2",
		ClusterLocation:      "us-central1-a",
		NumSlices:            1,
		NodesPerSlice:        1,
		MLDiagnosticsEnabled: true,
		MLDiagnosticsImage:   "[fd00::1]:5000/obs/ai-telemetry-collector:v1.2.3",
	}
	opts, err := orc.PrepareManifestOptions(tpuJob, "alpine:3.20", k8s.JobProfile{CapacityCount: 4}, false, false)
	if err != nil {
		t.Fatalf("PrepareManifestOptions failed: %v", err)
	}
	if !strings.Contains(opts.ImagePullSecrets, "dockerhub-sec") || !strings.Contains(opts.ImagePullSecrets, "ipv6-sidecar-sec") {
		t.Fatalf("expected dockerhub-sec and ipv6-sidecar-sec, got %q", opts.ImagePullSecrets)
	}

	pwJob := tpuJob
	pwJob.WorkloadName = "pw-secrets"
	pwJob.MLDiagnosticsImage = ""
	pwJob.MLDiagnosticsEnabled = false
	pwJob.IsPathwaysJob = true
	pwJob.Pathways = orchestrator.PathwaysJobDefinition{
		GCSLocation:                 "gs://bkt",
		HeadNodePool:                "cpu-np",
		ServerImage:                 "harbor.local:8443/team-a/pw-server:v1",
		ProxyServerImage:            "harbor.local:8443/team-a/pw-proxy:v1",
		WorkerImage:                 "harbor.local:8443/team-a/pw-worker:v1",
		ColocatedPythonSidecarImage: "[fd00::1]:5000/obs/colocated-sidecar:v1",
	}
	pwOpts, err := orc.PrepareManifestOptions(pwJob, "harbor.local:8443/team-a/trainer:v1", k8s.JobProfile{CapacityCount: 4}, false, false)
	if err != nil {
		t.Fatalf("PrepareManifestOptions for Pathways failed: %v", err)
	}
	if strings.Count(pwOpts.ImagePullSecrets, "team-a-sec") != 1 || strings.Count(pwOpts.ImagePullSecrets, "ipv6-sidecar-sec") != 1 || strings.Contains(pwOpts.ImagePullSecrets, "team-b-sec") {
		t.Fatalf("unexpected Pathways ImagePullSecrets %q", pwOpts.ImagePullSecrets)
	}
}

func TestImagePullSecrets_AmbiguityWarning(t *testing.T) {
	setupMockMachineConfig(t)

	secrets := []unstructured.Unstructured{
		makeDockerConfigSecret("z-dup", "dup.registry.local"),
		makeDockerConfigSecret("a-dup", "https://dup.registry.local"),
		makeDockerConfigSecret("unique-sidecar", "sidecar.registry.local"),
	}
	orc := newCachedTestOrchestrator()
	orc.client.KubeClient = &k8stest.MockKubeClient{Objects: map[string][]unstructured.Unstructured{"secrets": secrets}}
	pwJob := orchestrator.JobDefinition{
		WorkloadName:    "ambig-job",
		CommandToRun:    "python3 train.py",
		ComputeType:     "v6e-4",
		MachineType:     "tpu-v6e-slice",
		Topology:        "2x2",
		ClusterLocation: "us-central1-a",
		NumSlices:       1,
		NodesPerSlice:   1,
		IsPathwaysJob:   true,
		Pathways: orchestrator.PathwaysJobDefinition{
			GCSLocation:                 "gs://bkt",
			HeadNodePool:                "cpu-np",
			ColocatedPythonSidecarImage: "sidecar.registry.local/py-sidecar:v1",
		},
	}
	opts, err := orc.PrepareManifestOptions(pwJob, "dup.registry.local/workload:v1", k8s.JobProfile{CapacityCount: 4}, false, false)
	if err != nil {
		t.Fatalf("PrepareManifestOptions failed: %v", err)
	}
	if !strings.Contains(opts.ImagePullSecrets, "unique-sidecar") || strings.Contains(opts.ImagePullSecrets, "dup") {
		t.Fatalf("expected only unique-sidecar, got %q", opts.ImagePullSecrets)
	}
}

func TestImagePullSecrets_ExplicitBypassAndActiveImages(t *testing.T) {
	setupMockMachineConfig(t)
	orc := newCachedTestOrchestrator()
	orc.client.KubeClient = &k8stest.MockKubeClient{
		ListErrs: map[string]error{"secrets": errors.New("must not list secrets when --image-pull-secret is explicit")},
	}
	explicitJob := orchestrator.JobDefinition{
		WorkloadName:     "explicit-sec",
		CommandToRun:     "echo hi",
		ComputeType:      "n2-standard-4",
		MachineType:      "n2-standard-4",
		ClusterLocation:  "us-central1-a",
		NumSlices:        1,
		NodesPerSlice:    1,
		ImagePullSecrets: "manual-secret",
	}
	opts, err := orc.PrepareManifestOptions(explicitJob, "registry.local/app:v1", k8s.JobProfile{IsCPUMachine: true, CapacityCount: 4}, false, false)
	if err != nil || !strings.Contains(opts.ImagePullSecrets, "manual-secret") {
		t.Fatalf("explicit ImagePullSecrets failed: opts=%q err=%v", opts.ImagePullSecrets, err)
	}

	// An explicitly empty --image-pull-secret leaves the pods without imagePullSecrets even when a secret matches.
	orc.client.KubeClient = &k8stest.MockKubeClient{Objects: map[string][]unstructured.Unstructured{"secrets": {makeDockerConfigSecret("reg-sec", "registry.local")}}}
	disabledJob := explicitJob
	disabledJob.ImagePullSecrets, disabledJob.ImagePullSecretsSpecified = "", true
	if opts, err := orc.PrepareManifestOptions(disabledJob, "registry.local/app:v1", k8s.JobProfile{IsCPUMachine: true, CapacityCount: 4}, false, false); err != nil || opts.ImagePullSecrets != "" {
		t.Fatalf("empty --image-pull-secret: opts=%q err=%v, want no imagePullSecrets", opts.ImagePullSecrets, err)
	}

	// The --service-account ServiceAccount is the one whose pull secrets discovery defers to.
	saJob := explicitJob
	saJob.ImagePullSecrets, saJob.ServiceAccountName = "", "team-sa"
	orc.client.KubeClient = &k8stest.MockKubeClient{Objects: map[string][]unstructured.Unstructured{
		"secrets": {makeDockerConfigSecret("reg-sec", "registry.local")},
		"serviceaccounts": {{Object: map[string]any{
			"metadata":         map[string]any{"name": "team-sa"},
			"imagePullSecrets": []any{map[string]any{"name": "sa-cred"}},
		}}},
	}}
	if opts, err := orc.PrepareManifestOptions(saJob, "registry.local/app:v1", k8s.JobProfile{IsCPUMachine: true, CapacityCount: 4}, false, false); err != nil || opts.ImagePullSecrets != "" {
		t.Fatalf("ServiceAccount with pull secrets: opts=%q err=%v, want discovery skipped", opts.ImagePullSecrets, err)
	}

	pw := orchestrator.PathwaysJobDefinition{
		DeploySPS:        true,
		ServerImage:      "reg.local/server:v1",
		ProxyServerImage: "reg.local/proxy:v1",
		WorkerImage:      "reg.local/server:v1",
	}
	spsImages := activeWorkloadImages(orchestrator.JobDefinition{IsPathwaysJob: true, Pathways: pw}, "reg.local/workload:v1", "reg.local/telem:v1")
	if diff := cmp.Diff([]string{"reg.local/server:v1", "reg.local/telem:v1"}, spsImages); diff != "" {
		t.Errorf("DeploySPS activeWorkloadImages mismatch (-want +got):\n%s", diff)
	}
	pw.DeploySPS, pw.Headless = false, true
	headlessImages := activeWorkloadImages(orchestrator.JobDefinition{IsPathwaysJob: true, Pathways: pw}, "reg.local/workload:v1", "")
	if diff := cmp.Diff([]string{"reg.local/server:v1", "reg.local/proxy:v1"}, headlessImages); diff != "" {
		t.Errorf("Headless activeWorkloadImages mismatch (-want +got):\n%s", diff)
	}
	pw.Headless = false
	fullImages := activeWorkloadImages(orchestrator.JobDefinition{IsPathwaysJob: true, Pathways: pw}, "reg.local/workload:v1", "")
	if diff := cmp.Diff([]string{"reg.local/workload:v1", "reg.local/server:v1", "reg.local/proxy:v1"}, fullImages); diff != "" {
		t.Errorf("Pathways activeWorkloadImages mismatch (-want +got):\n%s", diff)
	}
}

func newCustomTemplateBaseOpts() (k8s.ManifestOptions, k8s.JobProfile) {
	return k8s.ManifestOptions{
		WorkloadName:    "custom-tmpl-job",
		FullImageName:   "test-image:latest",
		CommandToRun:    "echo hi",
		ComputeType:     "n2-standard-4",
		MachineType:     "n2-standard-4",
		ClusterLocation: "us-central1-a",
		NumSlices:       1,
		NodesPerSlice:   1,
	}, k8s.JobProfile{IsCPUMachine: true, CapacityCount: 4}
}

func newCustomTemplateTestOrc(t *testing.T, customDir string) *GKEOrchestrator {
	t.Helper()
	setupMockMachineConfig(t)
	orc := newCachedTestOrchestrator()
	orc.projectID = "mock-project"
	orc.clusterZones = []string{"us-central1-a"}
	orc.client.CustomTemplatesPath = customDir
	return orc
}

func TestCustomTemplateLoading_PartialOverrideFallback(t *testing.T) {
	baseOpts, profile := newCustomTemplateBaseOpts()
	customDir := t.TempDir()
	customJob := `apiVersion: batch/v1
kind: Job
metadata:
  name: {{.WorkloadName}}
  annotations:
    custom-wrapper: "true"
  labels:
{{(StructuralData (.RenderBlock "workload_labels" 4))}}
spec:
  completionMode: Indexed
  parallelism: {{.NodesPerSlice}}
  completions: {{.NodesPerSlice}}
  template:
{{(StructuralData (.RenderBlock "pod_template" 4))}}
`
	if err := os.WriteFile(filepath.Join(customDir, "job.tmpl"), []byte(customJob), 0644); err != nil {
		t.Fatal(err)
	}
	orc := newCustomTemplateTestOrc(t, customDir)
	manifest, err := orc.GenerateJobManifest(baseOpts, profile)
	if err != nil {
		t.Fatalf("GenerateJobManifest failed: %v", err)
	}
	if !strings.Contains(manifest, `custom-wrapper: "true"`) || !strings.Contains(manifest, "gcluster.google.com/workload: custom-tmpl-job") {
		t.Errorf("unexpected rendered manifest:\n%s", manifest)
	}
}

func TestCustomTemplateLoading_DynamicBlockDiscovery(t *testing.T) {
	baseOpts, profile := newCustomTemplateBaseOpts()
	customDir := t.TempDir()
	if err := k8s.ExtractDefaultTemplates(customDir, false); err != nil {
		t.Fatalf("ExtractDefaultTemplates failed: %v", err)
	}
	origBase, err := os.ReadFile(filepath.Join(customDir, "base.tmpl"))
	if err != nil {
		t.Fatal(err)
	}
	extraBlock := "\n{{- define \"custom_user_block\" -}}\ncustom.example.com/team: \"ml-infra\"\n{{- end -}}\n"
	if err := os.WriteFile(filepath.Join(customDir, "base.tmpl"), append(origBase, []byte(extraBlock)...), 0644); err != nil {
		t.Fatal(err)
	}
	customJob := `apiVersion: batch/v1
kind: Job
metadata:
  name: {{.WorkloadName}}
  annotations:
{{(StructuralData (.RenderBlock "custom_user_block" 4))}}
spec:
  template:
{{(StructuralData (.RenderBlock "pod_template" 4))}}
`
	if err := os.WriteFile(filepath.Join(customDir, "job.tmpl"), []byte(customJob), 0644); err != nil {
		t.Fatal(err)
	}
	orc := newCustomTemplateTestOrc(t, customDir)
	manifest, err := orc.GenerateJobManifest(baseOpts, profile)
	if err != nil {
		t.Fatalf("GenerateJobManifest failed with user-defined block: %v", err)
	}
	if !strings.Contains(manifest, `custom.example.com/team: "ml-infra"`) {
		t.Errorf("expected custom_user_block output in manifest, got:\n%s", manifest)
	}
}

// TestCustomTemplateLoading_ExtractedDefaultsAreNoOp pins that pointing --gke-custom-templates-path at a fresh
// gke-template-extract output (with and without base.tmpl) renders byte-identical JobSet, Job, and Pathways
// manifests to the embedded defaults, covering the read-custom -> overlay -> compile-per-block -> reindent path.
func TestCustomTemplateLoading_ExtractedDefaultsAreNoOp(t *testing.T) {
	baseOpts, profile := newCustomTemplateBaseOpts()
	// Exercise the telemetry_sidecar base block too, so extracted and embedded base.tmpl are compared on it.
	baseOpts.MLDiagnosticsEnabled = true
	baseOpts.TelemetryCollectorImage = "registry.local/ai-telemetry-collector:v1"
	baseOpts.TelemetryCollectorPort = 9100
	pwJob := newCPUPathwaysJob("pw-noop")
	pwJob.ComputeType = "v6e-4"
	pwJob.MachineType = "tpu-v6e-slice"
	pwJob.Topology = "2x2"
	pwJob.MLDiagnosticsEnabled = true
	pwJob.MLDiagnosticsImage = "registry.local/ai-telemetry-collector:v1"
	pwJob.MLDiagnosticsTelemetryPort = 9100
	render := func(t *testing.T, customDir string) map[string]string {
		t.Helper()
		orc := newCustomTemplateTestOrc(t, customDir)
		out := make(map[string]string, 3)
		var err error
		if out["jobset"], err = orc.GenerateGKEManifest(baseOpts, profile); err != nil {
			t.Fatalf("GenerateGKEManifest(customDir=%q) failed: %v", customDir, err)
		}
		if out["job"], err = orc.GenerateJobManifest(baseOpts, profile); err != nil {
			t.Fatalf("GenerateJobManifest(customDir=%q) failed: %v", customDir, err)
		}
		if out["pathways"], err = orc.GeneratePathwaysManifest(pwJob, "img:latest", k8s.JobProfile{CapacityCount: 4}, false, false); err != nil {
			t.Fatalf("GeneratePathwaysManifest(customDir=%q) failed: %v", customDir, err)
		}
		return out
	}
	want := render(t, "")

	extracted := t.TempDir()
	if err := k8s.ExtractDefaultTemplates(extracted, false); err != nil {
		t.Fatalf("ExtractDefaultTemplates failed: %v", err)
	}
	if diff := cmp.Diff(want, render(t, extracted)); diff != "" {
		t.Errorf("extracted defaults must render identically to embedded templates (-embedded +extracted):\n%s", diff)
	}
	if err := os.Remove(filepath.Join(extracted, "base.tmpl")); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(want, render(t, extracted)); diff != "" {
		t.Errorf("extracted workload templates with embedded base.tmpl must render identically (-embedded +extracted):\n%s", diff)
	}
}

// newCPUPathwaysJob returns a minimal Pathways job on a CPU head/worker machine type, the shape used by the
// custom-template, dispatch and podFailurePolicy tests that only need a renderable Pathways manifest.
func newCPUPathwaysJob(name string) orchestrator.JobDefinition {
	return orchestrator.JobDefinition{
		WorkloadName:    name,
		CommandToRun:    "echo hi",
		NumSlices:       1,
		NodesPerSlice:   1,
		ClusterLocation: "us-central1-a",
		ComputeType:     "n2-standard-4",
		MachineType:     "n2-standard-4",
		IsPathwaysJob:   true,
		Pathways:        orchestrator.PathwaysJobDefinition{GCSLocation: "gs://bkt", HeadNodePool: "head-np"},
	}
}

// TestSubmitWorkloadTemplate_DispatchesByJobKind pins that each job kind reaches its own generator (observed via
// the dry-run manifest) and that an unknown template name is an error rather than a silent JobSet fallback.
func TestSubmitWorkloadTemplate_DispatchesByJobKind(t *testing.T) {
	orc := newCustomTemplateTestOrc(t, "")
	_, profile := newCustomTemplateBaseOpts()
	pwJob := newCPUPathwaysJob("dispatch-pw")
	stdJob := newCPUPathwaysJob("dispatch-std")
	stdJob.IsPathwaysJob = false

	for _, tc := range []struct {
		name               string
		job                orchestrator.JobDefinition
		wantTemplate       string
		wantReplicatedJobs []string
	}{
		{name: "standard job renders jobset.tmpl", job: stdJob, wantTemplate: k8s.JobSetTemplate, wantReplicatedJobs: []string{"main-job"}},
		{name: "pathways job renders pathways_jobset.tmpl", job: pwJob, wantTemplate: k8s.PathwaysJobSetTemplate, wantReplicatedJobs: []string{"pathways-head", "worker"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := workloadTemplateName(tc.job); got != tc.wantTemplate {
				t.Fatalf("workloadTemplateName() = %q, want %q", got, tc.wantTemplate)
			}
			job := tc.job
			job.DryRunManifest = filepath.Join(t.TempDir(), "manifest.yaml")
			if err := orc.generateAndSubmitManifests(job, "img:v1", profile, false, false); err != nil {
				t.Fatalf("generateAndSubmitManifests failed: %v", err)
			}
			content, err := os.ReadFile(job.DryRunManifest)
			if err != nil {
				t.Fatal(err)
			}
			_, templates := parseStrictJobSetTemplates(t, string(content))
			if diff := cmp.Diff(tc.wantReplicatedJobs, slices.Sorted(maps.Keys(templates))); diff != "" {
				t.Errorf("dry-run manifest replicatedJobs mismatch (-want +got):\n%s", diff)
			}
		})
	}

	err := orc.submitWorkloadTemplate("pathways-jobset.tmpl", pwJob, "img:v1", profile, false, false)
	if err == nil || !strings.Contains(err.Error(), `no manifest generator is wired for workload template "pathways-jobset.tmpl"`) {
		t.Errorf("unknown template name: error = %v, want internal error naming the template", err)
	}
}

func TestGenerateAndSubmitManifests_Tier3JobTemplateDispatch(t *testing.T) {
	tier3Orc := newCustomTemplateTestOrc(t, "")
	tier3Orc.submissionSession = submissionSession{}
	tier3Orc.client.Addons = k8s.AddonPlan{Resolved: true, JobSetEnabled: false}
	_, profile := newCustomTemplateBaseOpts()
	job := newCPUPathwaysJob("dispatch-tier3")
	job.IsPathwaysJob = false
	job.DryRunManifest = filepath.Join(t.TempDir(), "tier3-manifest.yaml")
	if err := tier3Orc.generateAndSubmitManifests(job, "img:v1", profile, false, false); err != nil {
		t.Fatalf("generateAndSubmitManifests(Tier-3) failed: %v", err)
	}
	content, err := os.ReadFile(job.DryRunManifest)
	if err != nil {
		t.Fatal(err)
	}
	rendered := string(content)
	if !strings.Contains(rendered, "kind: Service") || !strings.Contains(rendered, "apiVersion: batch/v1") || !strings.Contains(rendered, "kind: Job\n") {
		t.Errorf("expected standalone Service + batch/v1 Job manifest, got:\n%s", rendered)
	}
	if strings.Contains(rendered, "kind: JobSet") {
		t.Errorf("Tier-3 dispatch must not render JobSet, got:\n%s", rendered)
	}
}

// TestGeneratePathwaysManifest_PodFailurePolicyScopingByMode pins podFailurePolicyContainers on the Pathways head:
// scoped to workload-container when the head runs the workload, pod-wide (no containerName) for headless and SPS
// heads that have no workload container, and valid in every mode.
func TestGeneratePathwaysManifest_PodFailurePolicyScopingByMode(t *testing.T) {
	orc := newCustomTemplateTestOrc(t, "")
	_, profile := newCustomTemplateBaseOpts()
	for _, tc := range []struct {
		mode          string
		headless      bool
		deploySPS     bool
		wantContainer []string // nil = pod-wide rule
	}{
		{mode: "default", wantContainer: []string{"workload-container"}},
		{mode: "headless", headless: true},
		{mode: "sps", deploySPS: true},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			job := newCPUPathwaysJob("pw-pfp-" + tc.mode)
			job.RestartOnExitCodes = []int{143, 42}
			job.Pathways.Headless = tc.headless
			job.Pathways.DeploySPS = tc.deploySPS
			manifest, err := orc.GeneratePathwaysManifest(job, "img:v1", profile, false, false)
			if err != nil {
				t.Fatalf("GeneratePathwaysManifest failed: %v", err)
			}
			if err := ValidateJobSetManifest(manifest); err != nil {
				t.Fatalf("ValidateJobSetManifest failed: %v\n%s", err, manifest)
			}
			_, templates := parseStrictJobSetTemplates(t, manifest)
			head := templates["pathways-head"]
			if head.Spec.PodFailurePolicy == nil || len(head.Spec.PodFailurePolicy.Rules) != 1 {
				t.Fatalf("pathways-head podFailurePolicy = %+v, want exactly one rule", head.Spec.PodFailurePolicy)
			}
			assertPodFailurePolicyContainers(t, head.Spec.PodFailurePolicy, tc.wantContainer)
			if worker := templates["worker"]; worker.Spec.PodFailurePolicy != nil {
				t.Errorf("worker replicatedJob must not carry a podFailurePolicy, got %+v", worker.Spec.PodFailurePolicy)
			}
		})
	}
}

func TestCustomTemplateLoading_MalformedBaseFailsFast(t *testing.T) {
	baseOpts, profile := newCustomTemplateBaseOpts()
	customDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(customDir, "base.tmpl"), []byte(`{{- define "broken" }}{{ .Unclosed`), 0644); err != nil {
		t.Fatal(err)
	}
	orc := newCustomTemplateTestOrc(t, customDir)
	const wantErr = "failed to parse custom base.tmpl"

	if _, err := orc.GenerateGKEManifest(baseOpts, profile); err == nil || !strings.Contains(err.Error(), wantErr) {
		t.Errorf("GenerateGKEManifest error = %v, want substring %q", err, wantErr)
	}
	if _, err := orc.GenerateJobManifest(baseOpts, profile); err == nil || !strings.Contains(err.Error(), wantErr) {
		t.Errorf("GenerateJobManifest error = %v, want substring %q", err, wantErr)
	}
	pwJob := newCPUPathwaysJob("pw-broken")
	if _, err := orc.GeneratePathwaysManifest(pwJob, "img:latest", profile, false, false); err == nil || !strings.Contains(err.Error(), wantErr) {
		t.Errorf("GeneratePathwaysManifest error = %v, want substring %q", err, wantErr)
	}
}

func TestCustomTemplateLoading_RenderBlockErrors(t *testing.T) {
	_, blocks, err := k8s.LoadWorkloadTemplate("", "jobset.tmpl")
	if err != nil {
		t.Fatal(err)
	}
	data := jobSetTemplateData{WorkloadName: "zero-job", baseBlocks: blocks}
	rendered, err := data.RenderBlock("workload_labels", 2)
	if err != nil || !strings.Contains(rendered, "  gcluster.google.com/workload: zero-job") {
		t.Fatalf("RenderBlock(workload_labels) = (%q, %v)", rendered, err)
	}
	_, err = data.RenderBlock("does_not_exist", 2)
	if err == nil || !strings.Contains(err.Error(), "does_not_exist") || !strings.Contains(err.Error(), "workload_labels") {
		t.Errorf("expected unknown block error mentioning block name and available blocks, got: %v", err)
	}
	data.PriorityClassName = "high\n  hostPID: true"
	if _, err := data.RenderBlock("pod_auth_and_priority", 2); err == nil || !strings.Contains(err.Error(), "pod_auth_and_priority") {
		t.Errorf("expected YAML injection inside a block to fail naming the block, got: %v", err)
	}
}

func TestCustomTemplateLoading_PartialBaseBlockAndCommentsCRLF(t *testing.T) {
	baseOpts, profile := newCustomTemplateBaseOpts()
	customDir := t.TempDir()
	partialBaseCRLF := strings.Join([]string{
		"# Team-wide custom workload_labels override",
		"{{- define \"workload_labels\" -}}",
		"gcluster.google.com/workload: {{.WorkloadName}}",
		"example.com/team: platform",
		"{{- end -}}",
		"# Trailing comment outside define blocks",
		"",
	}, "\r\n")
	if err := os.WriteFile(filepath.Join(customDir, "base.tmpl"), []byte(partialBaseCRLF), 0644); err != nil {
		t.Fatal(err)
	}
	orc := newCustomTemplateTestOrc(t, customDir)

	pwJob := newCPUPathwaysJob("custom-tmpl-pw")

	for name, gen := range map[string]func() (string, error){
		"job":      func() (string, error) { return orc.GenerateJobManifest(baseOpts, profile) },
		"jobset":   func() (string, error) { return orc.GenerateGKEManifest(baseOpts, profile) },
		"pathways": func() (string, error) { return orc.GeneratePathwaysManifest(pwJob, "img:v1", profile, false, false) },
	} {
		manifest, err := gen()
		if err != nil {
			t.Fatalf("%s manifest generation failed with partial CRLF base.tmpl: %v", name, err)
		}
		if strings.Contains(manifest, "\r") || strings.Contains(manifest, "Team-wide custom") {
			t.Errorf("%s manifest leaked CRLF or top-level base.tmpl comment:\n%s", name, manifest)
		}
		if !strings.Contains(manifest, "example.com/team: platform") {
			t.Errorf("%s manifest missing custom workload_labels:\n%s", name, manifest)
		}
	}

	badPathOrc := newCustomTemplateTestOrc(t, filepath.Join(customDir, "does-not-exist"))
	if _, err := badPathOrc.GenerateGKEManifest(baseOpts, profile); err == nil || !strings.Contains(err.Error(), "--gke-custom-templates-path") {
		t.Errorf("expected manifest generation to fail when gkeCustomTemplatesPath does not exist, got: %v", err)
	}
}

// TestCustomTemplateLoading_LegacyJobSetTemplate renders the pre-refactor jobset.tmpl (the file users extracted
// before base.tmpl existed, kept verbatim under testdata/) through the current PrepareManifestOptions pipeline with
// a job that exercises every template input, and checks the result still validates.
func TestCustomTemplateLoading_LegacyJobSetTemplate(t *testing.T) {
	legacyJobSet, err := os.ReadFile(filepath.Join("testdata", "legacy_jobset.tmpl"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(legacyJobSet, []byte(".RenderBlock")) {
		t.Fatal("testdata/legacy_jobset.tmpl must be the pre-base.tmpl template and not reference .RenderBlock")
	}
	customDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(customDir, "jobset.tmpl"), legacyJobSet, 0644); err != nil {
		t.Fatal(err)
	}
	orc := newGPUDerivationTestOrc(t)
	orc.client.CustomTemplatesPath = customDir
	jobDef := gpuDerivationJobDef("legacy-gpu-job")

	profile, isDyn, isStat, err := orc.resolveHardwareRequirements(&jobDef)
	if err != nil {
		t.Fatalf("resolveHardwareRequirements failed: %v", err)
	}
	opts, err := orc.PrepareManifestOptions(jobDef, "registry.local/trainer:v1", profile, isDyn, isStat)
	if err != nil {
		t.Fatalf("PrepareManifestOptions failed: %v", err)
	}
	manifest, err := orc.GenerateGKEManifest(opts, profile)
	if err != nil {
		t.Fatalf("legacy custom jobset.tmpl failed to render: %v", err)
	}
	if err := ValidateJobSetManifest(manifest); err != nil {
		t.Fatalf("legacy manifest failed validation: %v\n%s", err, manifest)
	}
	assertLegacyJobSetRendersAllInputs(t, manifest, "legacy-gpu-job")
}

func assertLegacyJobSetRendersAllInputs(t *testing.T, manifest, workloadName string) {
	t.Helper()
	labels, templates := parseStrictJobSetTemplates(t, manifest)
	if labels["kueue.x-k8s.io/queue-name"] != "user-queue" || labels["managed-mldiagnostics-gke"] != "true" {
		t.Errorf("unexpected legacy JobSet labels: %+v", labels)
	}
	mainJob := templates["main-job"]
	if mainJob.Spec.PodFailurePolicy == nil || len(mainJob.Spec.PodFailurePolicy.Rules) != 1 {
		t.Fatalf("expected one podFailurePolicy rule, got %+v", mainJob.Spec.PodFailurePolicy)
	}
	if diff := cmp.Diff([]int32{137, 143}, mainJob.Spec.PodFailurePolicy.Rules[0].OnExitCodes.Values); diff != "" {
		t.Errorf("podFailurePolicy exit codes mismatch (-want +got):\n%s", diff)
	}
	podSpec := mainJob.Spec.Template.Spec
	if podSpec.PriorityClassName != "high" || podSpec.ServiceAccountName != "workload-ksa" || len(podSpec.ImagePullSecrets) != 2 {
		t.Errorf("legacy pod auth mismatch: priorityClassName=%q serviceAccountName=%q imagePullSecrets=%+v", podSpec.PriorityClassName, podSpec.ServiceAccountName, podSpec.ImagePullSecrets)
	}
	if podSpec.NodeSelector["team"] != "ml" || len(podSpec.Tolerations) == 0 || len(podSpec.SchedulingGates) == 0 {
		t.Errorf("legacy pod placement mismatch: nodeSelector=%+v tolerations=%+v schedulingGates=%+v", podSpec.NodeSelector, podSpec.Tolerations, podSpec.SchedulingGates)
	}
	coordHost := fmt.Sprintf("%s-main-job-0-0.%s", workloadName, workloadName)
	assertContainerEnvMap(t, podSpec.Containers[0], map[string]string{
		"MASTER_ADDR":        coordHost,
		"NCCL_DEBUG":         "INFO",
		"USER_VAR":           "hello",
		"WORKERS_0_HOSTNAME": coordHost,
	})
	assertContainerHasMount(t, podSpec.Containers[0], "/mnt/shared", true)
	assertContainerHasMount(t, podSpec.Containers[0], "/tmp/mtc", false)
}

func TestCustomTemplateValidation_WorkloadTelemetry(t *testing.T) {
	setupMockMachineConfig(t)
	tpuResp := shell.CommandResult{ExitCode: 0, Stdout: `{"guestCpus": 112, "memoryMb": 196608, "accelerators": [{"guestAcceleratorCount": 4, "guestAcceleratorType": "tpu-v6e-slice"}]}`}
	cases := []struct {
		name    string
		baseOvr string
		wantSub string
	}{
		{
			name: "missing ai-telemetry-collector sidecar",
			baseOvr: `{{- define "pod_template" -}}
metadata:
  labels:
    gcluster.google.com/workload: {{.WorkloadName}}
    tpu-workload-name: {{.WorkloadName}}
spec:
  restartPolicy: Never
  containers:
  - name: workload-container
    image: {{.FullImageName}}
{{- end -}}
`,
			wantSub: "ai-telemetry-collector",
		},
		{
			name: "missing tpu-workload-name pod label",
			baseOvr: `{{- define "pod_template" -}}
metadata:
  labels:
    gcluster.google.com/workload: {{.WorkloadName}}
spec:
  restartPolicy: Never
  initContainers:
{{(StructuralData (.RenderBlock "telemetry_sidecar" 2))}}
  containers:
  - name: workload-container
    image: {{.FullImageName}}
{{- end -}}
`,
			wantSub: "tpu-workload-name",
		},
		{
			name: "collector as a plain init container without restartPolicy",
			baseOvr: `{{- define "telemetry_sidecar" -}}
- name: ai-telemetry-collector
  image: {{.TelemetryCollectorImage}}
{{- end -}}
`,
			wantSub: "restartPolicy: Always",
		},
		{
			name: "stale workload_labels keeps the managed webhook label",
			baseOvr: `{{- define "workload_labels" -}}
gcluster.google.com/workload: {{.WorkloadName}}
managed-mldiagnostics-gke: "true"
{{- end -}}
`,
			wantSub: "managed-mldiagnostics-gke",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			customDir := t.TempDir()
			if err := os.WriteFile(filepath.Join(customDir, "base.tmpl"), []byte(tc.baseOvr), 0644); err != nil {
				t.Fatal(err)
			}
			mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
				"gcloud compute machine-types describe tpu-v6e-slice --zone=us-central1-a --format=json": {tpuResp, tpuResp},
			})
			orc := newTestGKEOrchestrator(mockExec)
			orc.clusterZones = []string{"us-central1-a"}
			orc.client.CustomTemplatesPath = customDir

			opts := k8s.ManifestOptions{
				WorkloadName:            "telemetry-job",
				FullImageName:           "registry.local/jax:v1",
				CommandToRun:            "python3 train.py",
				ComputeType:             "tpu-v6e-slice",
				MachineType:             "tpu-v6e-slice",
				ClusterLocation:         "us-central1-a",
				NumSlices:               1,
				NodesPerSlice:           1,
				MLDiagnosticsEnabled:    true,
				TelemetryCollectorImage: "registry.local/ai-telemetry-collector:v1",
				TelemetryCollectorPort:  8889,
			}
			profile := k8s.JobProfile{CapacityCount: 4}

			for kind, fn := range map[string]func() (string, error){
				"JobSet": func() (string, error) { return orc.GenerateGKEManifest(opts, profile) },
				"Job":    func() (string, error) { return orc.GenerateJobManifest(opts, profile) },
			} {
				_, err := fn()
				if err == nil || !strings.Contains(err.Error(), tc.wantSub) || !strings.Contains(err.Error(), "gcluster job gke-template-extract") {
					t.Errorf("%s expected error mentioning %q and gke-template-extract, got: %v", kind, tc.wantSub, err)
				}
			}
		})
	}
}

func TestCustomTemplateValidation_PathwaysTelemetry(t *testing.T) {
	setupMockMachineConfig(t)
	tpuResp := shell.CommandResult{ExitCode: 0, Stdout: `{"guestCpus": 112, "memoryMb": 196608, "accelerators": [{"guestAcceleratorCount": 4, "guestAcceleratorType": "tpu-v6e-slice"}]}`}
	cases := []struct {
		name   string
		mutate func(string) string
		want   string
	}{
		{
			name: "missing ai-telemetry-collector on worker",
			mutate: func(src string) string {
				return strings.ReplaceAll(src, `{{(StructuralData (.RenderBlock "telemetry_sidecar" 12))}}`, "")
			},
			want: "ai-telemetry-collector",
		},
		{
			name: "missing tpu-workload-name on worker",
			mutate: func(src string) string {
				return strings.ReplaceAll(src, "tpu-workload-name: {{.WorkloadName}}", "other-label: {{.WorkloadName}}")
			},
			want: "tpu-workload-name",
		},
		{
			name: "leaked tpu-workload-name onto pathways-head",
			mutate: func(src string) string {
				return strings.Replace(src, "gcluster.google.com/workload: {{.WorkloadName}}", "gcluster.google.com/workload: {{.WorkloadName}}\n              tpu-workload-name: {{.WorkloadName}}", 1)
			},
			want: "pathways-head",
		},
		{
			name: "leaked ai-telemetry-collector onto pathways-head",
			mutate: func(src string) string {
				return strings.Replace(src, "- name: pathways-rm", "- name: ai-telemetry-collector\n              image: {{.TelemetryCollectorImage}}\n            - name: pathways-rm", 1)
			},
			want: "pathways-head",
		},
		{
			name: "leaked ai-telemetry-collector into pathways-head regular containers",
			mutate: func(src string) string {
				return strings.Replace(src, "- name: workload-container", "- name: ai-telemetry-collector\n              image: {{.TelemetryCollectorImage}}\n            - name: workload-container", 1)
			},
			want: "pathways-head",
		},
		{
			name: "missing worker replicatedJob",
			mutate: func(src string) string {
				return strings.Replace(src, "  - name: worker", "  - name: renamed-worker", 1)
			},
			want: "no worker replicatedJob",
		},
		{
			name: "stale workload_labels keeps the managed webhook label on the JobSet",
			mutate: func(src string) string {
				return strings.Replace(src, `{{(StructuralData (.RenderBlock "workload_labels" 4))}}`, "    gcluster.google.com/workload: {{.WorkloadName}}\n    managed-mldiagnostics-gke: \"true\"", 1)
			},
			want: "managed-mldiagnostics-gke",
		},
		{
			name: "telemetry port already declared by pathways-worker",
			mutate: func(src string) string {
				return strings.Replace(src, "- containerPort: 8471", "- containerPort: 8471\n              - containerPort: 8889", 1)
			},
			want: `declared by container "pathways-worker"`,
		},
		{
			name: "ai-telemetry-collector placed in regular containers instead of initContainers",
			mutate: func(src string) string {
				withoutInit := strings.ReplaceAll(src, `{{(StructuralData (.RenderBlock "telemetry_sidecar" 12))}}`, "")
				return strings.Replace(withoutInit, "- name: pathways-worker", "- name: ai-telemetry-collector\n              image: {{.TelemetryCollectorImage}}\n            - name: pathways-worker", 1)
			},
			want: "initContainers",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			customDir := t.TempDir()
			if err := k8s.ExtractDefaultTemplates(customDir, false); err != nil {
				t.Fatalf("ExtractDefaultTemplates failed: %v", err)
			}
			pwPath := filepath.Join(customDir, "pathways_jobset.tmpl")
			raw, err := os.ReadFile(pwPath)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(pwPath, []byte(tc.mutate(string(raw))), 0644); err != nil {
				t.Fatal(err)
			}

			mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
				"gcloud compute machine-types describe tpu-v6e-slice --zone=us-central1-a --format=json": {tpuResp},
			})
			orc := newTestGKEOrchestrator(mockExec)
			orc.clusterZones = []string{"us-central1-a"}
			orc.client.CustomTemplatesPath = customDir

			pwJob := orchestrator.JobDefinition{
				WorkloadName:         "pw-telemetry",
				CommandToRun:         "python3 train.py",
				ComputeType:          "v6e-4",
				MachineType:          "tpu-v6e-slice",
				Topology:             "2x2",
				NumSlices:            1,
				NodesPerSlice:        1,
				ClusterLocation:      "us-central1-a",
				MLDiagnosticsEnabled: true,
				MLDiagnosticsImage:   "registry.local/ai-telemetry-collector:v1",
				IsPathwaysJob:        true,
				Pathways: orchestrator.PathwaysJobDefinition{
					GCSLocation:  "gs://bkt",
					HeadNodePool: "cpu-np",
				},
			}
			_, err = orc.GeneratePathwaysManifest(pwJob, "registry.local/jax:v1", k8s.JobProfile{CapacityCount: 4}, false, false)
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "gcluster job gke-template-extract") {
				t.Errorf("expected error mentioning %q and gke-template-extract, got: %v", tc.want, err)
			}
		})
	}

	t.Run("built-in template port collision omits custom-template re-extract hint", func(t *testing.T) {
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"gcloud compute machine-types describe tpu-v6e-slice --zone=us-central1-a --format=json": {tpuResp},
		})
		orc := newTestGKEOrchestrator(mockExec)
		orc.clusterZones = []string{"us-central1-a"}
		_, err := orc.GeneratePathwaysManifest(orchestrator.JobDefinition{
			WorkloadName:               "pw-port-clash",
			CommandToRun:               "python3 train.py",
			ComputeType:                "v6e-4",
			MachineType:                "tpu-v6e-slice",
			Topology:                   "2x2",
			NumSlices:                  1,
			NodesPerSlice:              1,
			ClusterLocation:            "us-central1-a",
			MLDiagnosticsEnabled:       true,
			MLDiagnosticsImage:         "registry.local/ai-telemetry-collector:v1",
			MLDiagnosticsTelemetryPort: 8080,
			IsPathwaysJob:              true,
			Pathways:                   orchestrator.PathwaysJobDefinition{GCSLocation: "gs://bkt", HeadNodePool: "cpu-np"},
		}, "registry.local/jax:v1", k8s.JobProfile{CapacityCount: 4}, false, false)
		if err == nil || !strings.Contains(err.Error(), `declared by container "pathways-worker"`) || strings.Contains(err.Error(), "gke-template-extract") {
			t.Fatalf("got err = %v, want pathways-worker port collision without custom-template hint", err)
		}
	})
}

func TestCustomTemplateValidation_PodFailurePolicyAndTemplatePathErrors(t *testing.T) {
	customDir := t.TempDir()
	renamedContainerBase := `{{- define "pod_template" -}}
metadata:
  labels:
    gcluster.google.com/workload: {{.WorkloadName}}
spec:
  restartPolicy: Never
  containers:
  - name: custom-trainer
    image: {{.FullImageName}}
{{- end -}}
`
	if err := os.WriteFile(filepath.Join(customDir, "base.tmpl"), []byte(renamedContainerBase), 0644); err != nil {
		t.Fatal(err)
	}
	orc := newCustomTemplateTestOrc(t, customDir)
	baseOpts, profile := newCustomTemplateBaseOpts()
	unscopedJob := orchestrator.JobDefinition{
		WorkloadName:       baseOpts.WorkloadName,
		CommandToRun:       baseOpts.CommandToRun,
		ComputeType:        baseOpts.ComputeType,
		MachineType:        baseOpts.MachineType,
		ClusterLocation:    baseOpts.ClusterLocation,
		NumSlices:          1,
		NodesPerSlice:      1,
		RestartOnExitCodes: []int{42},
	}
	unscopedOpts, err := orc.PrepareManifestOptions(unscopedJob, baseOpts.FullImageName, profile, false, false)
	if err != nil {
		t.Fatalf("PrepareManifestOptions failed: %v", err)
	}
	// --restart-on-exit-codes is always scoped to the workload container(s), so a custom template that renames
	// the container fails fast at preflight with an actionable hint rather than silently changing semantics.
	_, err = orc.GenerateGKEManifest(unscopedOpts, profile)
	if err == nil || !strings.Contains(err.Error(), `containerName "workload-container"`) || !strings.Contains(err.Error(), "keep the \"workload-container\" name prefix") {
		t.Errorf("expected PodFailurePolicy missing-container error with rename hint for renamed container, got: %v", err)
	}

	noPFPJob := unscopedJob
	noPFPJob.RestartOnExitCodes = nil
	noPFPOpts, err := orc.PrepareManifestOptions(noPFPJob, baseOpts.FullImageName, profile, false, false)
	if err != nil {
		t.Fatalf("PrepareManifestOptions failed: %v", err)
	}
	if _, err := orc.GenerateGKEManifest(noPFPOpts, profile); err != nil {
		t.Fatalf("renamed custom container template must succeed without --restart-on-exit-codes: %v", err)
	}

	// Rules without onExitCodes (e.g. onPodConditions) carry no container reference to validate.
	podConditionsManifest := `apiVersion: batch/v1
kind: Job
metadata:
  name: pod-conditions-pfp
spec:
  podFailurePolicy:
    rules:
    - action: Ignore
      onPodConditions:
      - type: DisruptionTarget
  template:
    spec:
      restartPolicy: Never
      containers:
      - name: workload-container
        image: busybox
`
	if err := ValidateJobSetManifest(podConditionsManifest); err != nil {
		t.Errorf("expected ValidateJobSetManifest to accept onPodConditions rules, got: %v", err)
	}
}

// TestRenderBlock_RecursiveOverrideFailsFast pins that a custom base.tmpl block which calls .RenderBlock on itself
// returns an error instead of deadlocking on safetext's per-template execution lock, and that the same block can
// still be rendered more than once sequentially.
func TestRenderBlock_RecursiveOverrideFailsFast(t *testing.T) {
	baseOpts, profile := newCustomTemplateBaseOpts()
	customDir := t.TempDir()
	recursiveBase := "{{- define \"workload_labels\" -}}\n{{(StructuralData (.RenderBlock \"workload_labels\" 0))}}\n{{- end -}}\n"
	if err := os.WriteFile(filepath.Join(customDir, "base.tmpl"), []byte(recursiveBase), 0644); err != nil {
		t.Fatal(err)
	}
	orc := newCustomTemplateTestOrc(t, customDir)
	done := make(chan error, 1)
	go func() {
		_, err := orc.GenerateGKEManifest(baseOpts, profile)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), `block "workload_labels" renders itself`) {
			t.Fatalf("expected recursive .RenderBlock error, got: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("GenerateGKEManifest hung on a recursive .RenderBlock override instead of returning an error")
	}

	// Sequential reuse of one block (jobset.tmpl renders workload_labels once per JobSet; job.tmpl once per Job)
	// must keep working: render the embedded defaults twice with the same orchestrator.
	orc = newCustomTemplateTestOrc(t, "")
	for i := 0; i < 2; i++ {
		if _, err := orc.GenerateGKEManifest(baseOpts, profile); err != nil {
			t.Fatalf("render %d with embedded defaults failed: %v", i+1, err)
		}
	}
}

func assertRenderedNamespace(t *testing.T, kind, manifest, wantNS string) {
	t.Helper()
	var meta struct {
		Metadata struct {
			Namespace string `json:"namespace"`
		} `json:"metadata"`
	}
	if err := k8syaml.Unmarshal([]byte(manifest), &meta); err != nil {
		t.Fatalf("%s: failed to parse metadata: %v\n%s", kind, err, manifest)
	}
	if meta.Metadata.Namespace != wantNS {
		t.Errorf("%s: metadata.namespace = %q, want %q", kind, meta.Metadata.Namespace, wantNS)
	}
	if wantNS == "" && strings.Contains(manifest, "namespace:") {
		t.Errorf("%s: no namespace resolved but manifest renders one:\n%s", kind, manifest)
	}
}

// TestGenerateManifests_RenderResolvedNamespace pins that all workload templates declare metadata.namespace from
// the namespace resolved for the submission, so a saved manifest applied outside gcluster lands in the same
// namespace as the PV/PVC documents appended to it, and that nothing is rendered when no namespace was resolved.
func TestGenerateManifests_RenderResolvedNamespace(t *testing.T) {
	setupMockMachineConfig(t)
	newOrc := func(ns string) *GKEOrchestrator {
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"gcloud compute machine-types describe n2-standard-2 --zone=us-central1-a --format=json": {{ExitCode: 0, Stdout: `{"guestCpus": 2}`}},
		})
		orc := newTestGKEOrchestrator(mockExec)
		orc.projectID = "mock-project"
		orc.clusterZones = []string{"us-central1-a"}
		orc.client.Namespace = ns
		orc.clusterDesc.NodePools = []gkeJobNodePool{{Name: "default-pool", Config: gkeNodePoolConfig{MachineType: "n2-standard-2"}}}
		return orc
	}
	profile := k8s.JobProfile{IsCPUMachine: true, CapacityCount: 2}
	jobSetOpts := k8s.ManifestOptions{WorkloadName: "ns-render", FullImageName: "img:v1", CommandToRun: "echo hi", ComputeType: "n2-standard-2", MachineType: "n2-standard-2", ClusterLocation: "us-central1-a", NumSlices: 1, NodesPerSlice: 1}
	pwJob := orchestrator.JobDefinition{
		WorkloadName: "ns-render-pw", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ClusterLocation: "us-central1-a", ComputeType: "n2-standard-2", MachineType: "n2-standard-2", IsPathwaysJob: true,
		Pathways: orchestrator.PathwaysJobDefinition{ProxyServerImage: "proxy:latest", ServerImage: "server:latest", WorkerImage: "worker:latest", GCSLocation: "gs://bkt", HeadNodePool: "pathways-np"},
	}

	// The rendered namespace must always equal the one the orchestrator resolved: explicitly (--gke-namespace)
	// or implicitly during generation (pull-secret discovery resolves it through the pinned context), and
	// nothing is rendered while it is still unresolved.
	for _, ns := range []string{"team-a", ""} {
		t.Run("namespace="+ns, func(t *testing.T) {
			orc := newOrc(ns)
			jobSet, err := orc.GenerateGKEManifest(jobSetOpts, profile)
			if err != nil {
				t.Fatalf("GenerateGKEManifest failed: %v", err)
			}
			assertRenderedNamespace(t, "jobset", jobSet, ns)

			jobManifest := mustGenerateJobManifest(t, orc, jobSetOpts, profile)
			svcDoc, jobDoc, _ := parseServiceAndJobDocs(t, jobManifest)
			if svcDoc.Namespace != ns || jobDoc.Namespace != ns {
				t.Errorf("job: Service/Job metadata.namespace = (%q, %q), want %q", svcDoc.Namespace, jobDoc.Namespace, ns)
			}
			assertRenderedNamespace(t, "job-service", jobManifest, ns)

			pathways, err := orc.GeneratePathwaysManifest(pwJob, "img:v1", profile, false, false)
			if err != nil {
				t.Fatalf("GeneratePathwaysManifest failed: %v", err)
			}
			assertRenderedNamespace(t, "pathways", pathways, orc.client.Namespace)
			if ns != "" && orc.client.Namespace != ns {
				t.Errorf("explicit namespace %q was overwritten during generation with %q", ns, orc.client.Namespace)
			}
		})
	}
}

func assertPodHostNetworkAndSA(t *testing.T, jobName string, spec *corev1.PodSpec, wantHostNetwork bool, wantDNSPolicy corev1.DNSPolicy, wantSA string) {
	t.Helper()
	if spec == nil {
		t.Fatalf("%s replicatedJob not found in manifest", jobName)
	}
	if spec.HostNetwork != wantHostNetwork {
		t.Errorf("%s HostNetwork = %v, want %v", jobName, spec.HostNetwork, wantHostNetwork)
	}
	if spec.DNSPolicy != wantDNSPolicy {
		t.Errorf("%s DNSPolicy = %q, want %q", jobName, spec.DNSPolicy, wantDNSPolicy)
	}
	if spec.ServiceAccountName != wantSA {
		t.Errorf("%s ServiceAccountName = %q, want %q", jobName, spec.ServiceAccountName, wantSA)
	}
}

func TestGenerateGKEManifest_ServiceAccountHostNetwork(t *testing.T) {
	tests := []struct {
		name               string
		computeType        string
		machineType        string
		accelResponse      string
		serviceAccountName string
		wantHostNetwork    bool
		wantDNSPolicy      corev1.DNSPolicy
	}{
		{
			name:               "TPU without service account enables hostNetwork",
			computeType:        "v5e-8",
			machineType:        "ct5lp-hightpu-4t",
			accelResponse:      `{"accelerators": [{"guestAcceleratorCount": 4, "guestAcceleratorType": "tpu-v5-lite-podslice"}]}`,
			serviceAccountName: "",
			wantHostNetwork:    true,
			wantDNSPolicy:      corev1.DNSClusterFirstWithHostNet,
		},
		{
			name:               "TPU with service account disables hostNetwork for Workload Identity",
			computeType:        "v5e-8",
			machineType:        "ct5lp-hightpu-4t",
			accelResponse:      `{"accelerators": [{"guestAcceleratorCount": 4, "guestAcceleratorType": "tpu-v5-lite-podslice"}]}`,
			serviceAccountName: "workload-identity-k8s-sa",
			wantHostNetwork:    false,
			wantDNSPolicy:      "",
		},
		{
			name:               "GPU with service account retains hostNetwork",
			computeType:        "nvidia-l4",
			machineType:        "g2-standard-4",
			accelResponse:      `{"accelerators": [{"guestAcceleratorCount": 1, "guestAcceleratorType": "nvidia-l4"}]}`,
			serviceAccountName: "workload-identity-k8s-sa",
			wantHostNetwork:    true,
			wantDNSPolicy:      corev1.DNSClusterFirstWithHostNet,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			setupMockMachineConfig(t)
			mockResponses := map[string][]shell.CommandResult{
				"gcloud compute machine-types describe " + tc.machineType + " --zone=us-central1-a --format=json": {
					{ExitCode: 0, Stdout: tc.accelResponse},
				},
			}
			orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(mockResponses))
			orc.projectID = "mock-project"
			orc.clusterDesc.NodePools = []gkeJobNodePool{
				{Config: gkeNodePoolConfig{MachineType: tc.machineType}},
			}

			manifest, err := orc.GenerateGKEManifest(k8s.ManifestOptions{
				WorkloadName:       "test-sa-workload",
				FullImageName:      "test-image:latest",
				CommandToRun:       "python3 train.py",
				ComputeType:        tc.computeType,
				MachineType:        tc.machineType,
				ClusterLocation:    "us-central1-a",
				NumSlices:          1,
				NodesPerSlice:      1,
				ServiceAccountName: tc.serviceAccountName,
			}, k8s.JobProfile{})
			if err != nil {
				t.Fatalf("GenerateGKEManifest failed: %v", err)
			}

			specs := pathwaysPodSpecs(t, manifest)
			assertPodHostNetworkAndSA(t, "main-job", specs["main-job"], tc.wantHostNetwork, tc.wantDNSPolicy, tc.serviceAccountName)
		})
	}
}

func TestGeneratePathwaysManifest_HostNetworkAndCredentials(t *testing.T) {
	tests := []struct {
		name               string
		headless           bool
		deploySPS          bool
		mtcEnabled         bool
		serviceAccountName string
		proxyEnv           map[string]string
		workloadEnv        map[string]string
		wantHostNetwork    bool
		wantDNSPolicy      corev1.DNSPolicy
		wantProxyCreds     []string
		wantWorkloadCreds  []string
	}{
		{
			name:            "default without service account enables hostNetwork",
			wantHostNetwork: true,
			wantDNSPolicy:   corev1.DNSClusterFirstWithHostNet,
		},
		{
			name:               "with service account disables hostNetwork and sets insecure IFRT proxy credentials",
			serviceAccountName: "workload-identity-k8s-sa",
			wantProxyCreds:     []string{"true"},
			wantWorkloadCreds:  []string{"true"},
		},
		{
			name:               "with service account and MTC enabled disables hostNetwork and sets insecure IFRT proxy credentials",
			mtcEnabled:         true,
			serviceAccountName: "workload-identity-k8s-sa",
			wantProxyCreds:     []string{"true"},
			wantWorkloadCreds:  []string{"true"},
		},
		{
			name:            "headless without service account enables hostNetwork",
			headless:        true,
			wantHostNetwork: true,
			wantDNSPolicy:   corev1.DNSClusterFirstWithHostNet,
		},
		{
			name:               "headless with service account disables hostNetwork and sets proxy insecure credentials",
			headless:           true,
			serviceAccountName: "workload-identity-k8s-sa",
			wantProxyCreds:     []string{"true"},
		},
		{
			name:               "headless with service account ignores workload env credential override",
			headless:           true,
			serviceAccountName: "workload-identity-k8s-sa",
			workloadEnv:        map[string]string{"IFRT_PROXY_USE_INSECURE_GRPC_CREDENTIALS": "false"},
			wantProxyCreds:     []string{"true"},
		},
		{
			name:               "deploySPS with service account disables hostNetwork and omits proxy and workload containers",
			deploySPS:          true,
			serviceAccountName: "workload-identity-k8s-sa",
		},
		{
			name:               "respects explicit user credential overrides without duplicates",
			serviceAccountName: "workload-identity-k8s-sa",
			proxyEnv:           map[string]string{"IFRT_PROXY_USE_INSECURE_GRPC_CREDENTIALS": "false"},
			workloadEnv:        map[string]string{"IFRT_PROXY_USE_INSECURE_GRPC_CREDENTIALS": "false"},
			wantProxyCreds:     []string{"false"},
			wantWorkloadCreds:  []string{"false"},
		},
		{
			name:               "preserves conflicting explicit user credential overrides on both sides",
			serviceAccountName: "workload-identity-k8s-sa",
			proxyEnv:           map[string]string{"IFRT_PROXY_USE_INSECURE_GRPC_CREDENTIALS": "true"},
			workloadEnv:        map[string]string{"IFRT_PROXY_USE_INSECURE_GRPC_CREDENTIALS": "false"},
			wantProxyCreds:     []string{"true"},
			wantWorkloadCreds:  []string{"false"},
		},
		{
			name:               "propagates single-sided proxy credential override to workload",
			serviceAccountName: "workload-identity-k8s-sa",
			proxyEnv:           map[string]string{"IFRT_PROXY_USE_INSECURE_GRPC_CREDENTIALS": "false"},
			wantProxyCreds:     []string{"false"},
			wantWorkloadCreds:  []string{"false"},
		},
		{
			name:               "propagates single-sided workload credential override to proxy",
			serviceAccountName: "workload-identity-k8s-sa",
			workloadEnv:        map[string]string{"IFRT_PROXY_USE_INSECURE_GRPC_CREDENTIALS": "false"},
			wantProxyCreds:     []string{"false"},
			wantWorkloadCreds:  []string{"false"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			setupMockMachineConfig(t)
			job := orchestrator.JobDefinition{
				WorkloadName:           "pathways-sa-test",
				CommandToRun:           "python3 train.py",
				NumSlices:              1,
				ClusterLocation:        "us-central1",
				ComputeType:            "n2-standard-2",
				ServiceAccountName:     tc.serviceAccountName,
				IsPathwaysJob:          true,
				GKEMTCEnabled:          tc.mtcEnabled,
				GKEMTCRamdiskDirectory: "/tmp/mtc",
				Env:                    tc.workloadEnv,
				Pathways: orchestrator.PathwaysJobDefinition{
					Headless:         tc.headless,
					DeploySPS:        tc.deploySPS,
					ProxyServerImage: "proxy:latest",
					ServerImage:      "server:latest",
					WorkerImage:      "worker:latest",
					GCSLocation:      "gs://my-bucket",
					HeadNodePool:     "pathways-np",
					ProxyEnv:         tc.proxyEnv,
				},
			}

			mockResponses := map[string][]shell.CommandResult{
				"gcloud compute machine-types describe n2-standard-2 --zone=us-central1-a --format=json": {{ExitCode: 0, Stdout: `{"guestCpus": 2}`}},
			}
			orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(mockResponses))
			orc.projectID = "mock-project"
			orc.clusterZones = []string{"us-central1-a"}
			orc.clusterDesc.NodePools = []gkeJobNodePool{
				{Name: "default-pool", Config: gkeNodePoolConfig{MachineType: "n2-standard-2"}},
			}
			profile, isDyn, isStat, err := orc.resolveHardwareRequirements(&job)
			if err != nil {
				t.Fatalf("resolveHardwareRequirements failed: %v", err)
			}

			manifest, err := orc.GeneratePathwaysManifest(job, "test-image:latest", profile, isDyn, isStat)
			if err != nil {
				t.Fatalf("GeneratePathwaysManifest failed: %v", err)
			}

			specs := pathwaysPodSpecs(t, manifest)
			for _, jobName := range []string{"pathways-head", "worker"} {
				assertPodHostNetworkAndSA(t, jobName, specs[jobName], tc.wantHostNetwork, tc.wantDNSPolicy, tc.serviceAccountName)
			}

			const credEnv = "IFRT_PROXY_USE_INSECURE_GRPC_CREDENTIALS"
			head := specs["pathways-head"]
			if tc.deploySPS {
				if findContainer(head, "pathways-proxy") != nil || findContainer(head, "workload-container") != nil {
					t.Fatalf("deploySPS pathways-head should not contain pathways-proxy or workload-container")
				}
				if got := envValues(findContainer(head, "pathways-rm"), credEnv); got != nil {
					t.Errorf("pathways-rm %s = %v, want nil", credEnv, got)
				}
				return
			}
			if got := envValues(findContainer(head, "pathways-proxy"), credEnv); !reflect.DeepEqual(got, tc.wantProxyCreds) {
				t.Errorf("pathways-proxy %s = %v, want %v", credEnv, got, tc.wantProxyCreds)
			}
			if !tc.headless {
				if got := envValues(findContainer(head, "workload-container"), credEnv); !reflect.DeepEqual(got, tc.wantWorkloadCreds) {
					t.Errorf("workload-container %s = %v, want %v", credEnv, got, tc.wantWorkloadCreds)
				}
			}
		})
	}
}

// TestWarnPathwaysWorkerRestartPolicy renders a default (non-elastic) Pathways job with the embedded template and
// with a pathways_jobset.tmpl extracted before workers always restarted in place; only the stale template, whose
// workers use restartPolicy Never, triggers the warning.
func TestWarnPathwaysWorkerRestartPolicy(t *testing.T) {
	legacyDir := writeLegacyPathwaysTemplate(t)
	const warnPrefix = "The rendered Pathways worker pods use restartPolicy"
	for _, tc := range []struct {
		name          string
		templatesPath string
		wantPolicy    corev1.RestartPolicy
		wantWarn      bool
	}{
		{name: "embedded template", wantPolicy: corev1.RestartPolicyOnFailure},
		{name: "stale custom template", templatesPath: legacyDir, wantPolicy: corev1.RestartPolicyNever, wantWarn: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot, restore := logging.CaptureForTesting(t)
			manifest, err := generatePathwaysTestManifest(t, tc.templatesPath, false, "", "", nil)
			restore()
			if err != nil {
				t.Fatalf("GeneratePathwaysManifest failed: %v", err)
			}
			if got := pathwaysPodSpecs(t, manifest)["worker"].RestartPolicy; got != tc.wantPolicy {
				t.Fatalf("worker restartPolicy = %q, want %q", got, tc.wantPolicy)
			}
			_, errOut := snapshot()
			if got := strings.Contains(errOut, warnPrefix); got != tc.wantWarn {
				t.Errorf("GeneratePathwaysManifest restartPolicy warning = %v, want %v (log: %q)", got, tc.wantWarn, errOut)
			}
			if tc.wantWarn && (!strings.Contains(errOut, fmt.Sprintf("restartPolicy %q", tc.wantPolicy)) || !strings.Contains(errOut, pathwaysTemplateExtractHint)) {
				t.Errorf("warning does not name restartPolicy %q or the re-extract hint: %q", tc.wantPolicy, errOut)
			}
		})
	}

	const jobSetHeader = "apiVersion: jobset.x-k8s.io/v1alpha2\nkind: JobSet\nspec:\n  replicatedJobs:\n"
	for _, tc := range []struct {
		name     string
		manifest string
	}{
		{name: "JobSet without workers", manifest: jobSetHeader + "  - name: pathways-head\n"},
		// The JobSet webhook defaults an omitted restartPolicy to OnFailure.
		{name: "worker without restartPolicy", manifest: jobSetHeader + "  - name: worker\n    template:\n      spec:\n        template:\n          spec:\n            containers:\n            - name: pathways-worker\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if warnPathwaysWorkerRestartPolicy(tc.manifest) {
				t.Error("warnPathwaysWorkerRestartPolicy() = true, want false")
			}
		})
	}
}

func TestWarnPathwaysHostNetworkManifest(t *testing.T) {
	withJob := func(jobName string, hostNetwork bool) string {
		hn := ""
		if hostNetwork {
			hn = "            hostNetwork: true\n"
		}
		return "apiVersion: jobset.x-k8s.io/v1alpha2\nkind: JobSet\nspec:\n  replicatedJobs:\n  - name: " + jobName + "\n    template:\n      spec:\n        template:\n          spec:\n" + hn + "            containers:\n            - name: c\n"
	}
	opts := k8s.ManifestOptions{ServiceAccountName: "workload-identity-k8s-sa"}
	tests := []struct {
		name               string
		hostNetworkEnabled bool
		manifest           string
		wantWarn           bool
	}{
		{name: "hostNetwork disabled in manifest", manifest: withJob("pathways-head", false), wantWarn: false},
		{name: "stale template sets hostNetwork on pathways-head", manifest: withJob("pathways-head", true), wantWarn: true},
		{name: "stale template sets hostNetwork on worker", manifest: withJob("worker", true), wantWarn: true},
		{name: "hostNetwork expected when no service account", hostNetworkEnabled: true, manifest: withJob("pathways-head", true), wantWarn: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := warnPathwaysHostNetworkManifest(tc.manifest, opts, tc.hostNetworkEnabled); got != tc.wantWarn {
				t.Errorf("warnPathwaysHostNetworkManifest() = %v, want %v", got, tc.wantWarn)
			}
		})
	}
}

func TestGenerateJobManifest_TypedServiceJobAndCustomGPUResourceKey(t *testing.T) {
	g := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	setTestMode(g, orchestrator.TypeK8s)
	g.client.Namespace = "ml-ns"
	g.client.Inventory = &k8s.Inventory{
		LabelScheme: k8s.SchemeGeneric,
		PoolNames:   []string{"amd-pool"},
		Pools: map[string]k8s.PoolCapacity{
			"amd-pool": {
				MachineType:     "mi300x-node",
				IsGPU:           true,
				GPUsPerNode:     8,
				GPUType:         "amd",
				GPUResourceName: "amd.com/gpu",
				ReadyNodes:      2,
			},
		},
	}

	opts := k8s.ManifestOptions{
		WorkloadName:                  "amd-tier3",
		FullImageName:                 "registry.local/rocm:v1",
		CommandToRun:                  "python train.py",
		ComputeType:                   "mi300x-node",
		MachineType:                   "mi300x-node",
		NumSlices:                     1,
		NodesPerSlice:                 2,
		ParallelContainers:            1,
		TtlSecondsAfterFinished:       3600,
		TerminationGracePeriodSeconds: 30,
	}
	profile := k8s.JobProfile{IsCPUMachine: false, CapacityCount: 8, GPUResourceName: "amd.com/gpu"}

	manifest, err := g.GenerateJobManifest(opts, profile)
	if err != nil {
		t.Fatalf("GenerateJobManifest() err = %v", err)
	}
	if err := ValidateJobSetManifest(manifest); err != nil {
		t.Fatalf("ValidateJobSetManifest(Tier 3 Service + Job) err = %v", err)
	}
	badSvcManifest := "apiVersion: v1\nkind: Service\nmetadata:\n  name: bad-svc\nspec:\n  ports: not-a-list\n"
	if err := ValidateJobSetManifest(badSvcManifest); err == nil || !strings.Contains(err.Error(), "failed to parse Service manifest spec") {
		t.Fatalf("ValidateJobSetManifest(malformed Service) err = %v, want Service parse error", err)
	}
	docs, err := k8s.SplitYAMLDocuments(manifest)
	if err != nil || len(docs) != 2 {
		t.Fatalf("splitYAMLDocuments() len=%d err=%v, want 2 (Service + Job)", len(docs), err)
	}
	assertHeadlessServiceYAML(t, docs[0], "amd-tier3")
	assertIndexedJobAMDGPUYAML(t, docs[1], "amd-tier3")
}

func assertHeadlessServiceYAML(t *testing.T, doc, name string) {
	t.Helper()
	var svc corev1.Service
	if err := k8syaml.Unmarshal([]byte(doc), &svc); err != nil {
		t.Fatalf("unmarshal Service failed: %v", err)
	}
	if svc.Kind != "Service" || svc.Name != name || svc.Spec.ClusterIP != corev1.ClusterIPNone {
		t.Errorf("unexpected headless Service header: %+v", svc)
	}
	if svc.Labels[k8s.WorkloadLabel] != name || svc.Spec.Selector["batch.kubernetes.io/job-name"] != name {
		t.Errorf("unexpected headless Service labels/selector: labels=%v selector=%v", svc.Labels, svc.Spec.Selector)
	}
}

func assertIndexedJobAMDGPUYAML(t *testing.T, doc, name string) {
	t.Helper()
	var job batchv1.Job
	if err := k8syaml.Unmarshal([]byte(doc), &job); err != nil {
		t.Fatalf("unmarshal Job failed: %v", err)
	}
	if job.Kind != "Job" || job.Name != name || job.Spec.Template.Spec.Subdomain != name {
		t.Errorf("unexpected batch/v1 Job header: %+v", job)
	}
	if job.Spec.CompletionMode == nil || *job.Spec.CompletionMode != batchv1.IndexedCompletion {
		t.Errorf("expected Indexed completionMode, got %v", job.Spec.CompletionMode)
	}
	limits := job.Spec.Template.Spec.Containers[0].Resources.Limits
	if qty, ok := limits[corev1.ResourceName("amd.com/gpu")]; !ok || qty.String() != "8" {
		t.Errorf("GPU limits = %v, want amd.com/gpu=8", limits)
	}
	if _, hasNvidia := limits[corev1.ResourceName("nvidia.com/gpu")]; hasNvidia {
		t.Errorf("AMD job must not request nvidia.com/gpu: %v", limits)
	}
}

func TestPrepareJobSetTemplateData_ExclusiveTopologyByLabelScheme(t *testing.T) {
	g := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	setTestMode(g, orchestrator.TypeK8s)
	g.client.Inventory = &k8s.Inventory{LabelScheme: k8s.SchemeGeneric}
	opts := k8s.ManifestOptions{NodesPerSlice: 2, ParallelContainers: 1}
	data := g.prepareJobSetTemplateData(opts, []string{"echo"}, "", false, true)
	if data.ExclusiveTopologyAnnotation != "" {
		t.Errorf("multi-node non-GKE ExclusiveTopologyAnnotation = %q, want empty", data.ExclusiveTopologyAnnotation)
	}
	g.client.Inventory.LabelScheme = k8s.SchemeGKE
	dataGKE := g.prepareJobSetTemplateData(opts, []string{"echo"}, "", false, true)
	if !strings.Contains(dataGKE.ExclusiveTopologyAnnotation, "cloud.google.com/gke-nodepool") {
		t.Errorf("SchemeGKE multi-node ExclusiveTopologyAnnotation = %q, want gke-nodepool", dataGKE.ExclusiveTopologyAnnotation)
	}
}

func parseMainPodSpecForTest(t *testing.T, manifest string) (map[string]string, corev1.PodSpec) {
	t.Helper()
	var spec corev1.PodSpec
	var topAnnotations map[string]string
	found := false
	docs, err := k8s.SplitYAMLDocuments(manifest)
	if err != nil {
		t.Fatalf("splitYAMLDocuments: %v", err)
	}
	for _, doc := range docs {
		var meta metav1.TypeMeta
		if err := k8syaml.Unmarshal([]byte(doc), &meta); err != nil {
			t.Fatalf("unmarshal TypeMeta: %v", err)
		}
		switch meta.Kind {
		case "JobSet":
			topAnnotations = jobSetTopLevelAnnotations(t, doc)
			var js k8s.JobSetValidationSpec
			if err := k8syaml.Unmarshal([]byte(doc), &js); err != nil {
				t.Fatalf("unmarshal JobSet: %v", err)
			}
			if len(js.Spec.ReplicatedJobs) == 0 {
				t.Fatalf("JobSet has no replicatedJobs:\n%s", doc)
			}
			spec = js.Spec.ReplicatedJobs[0].Template.Spec.Template.Spec
			found = true
		case "Job":
			var j batchv1.Job
			if err := k8syaml.Unmarshal([]byte(doc), &j); err != nil {
				t.Fatalf("unmarshal Job: %v", err)
			}
			topAnnotations = j.Annotations
			spec = j.Spec.Template.Spec
			found = true
		}
	}
	if !found {
		t.Fatalf("no JobSet or Job found in manifest:\n%s", manifest)
	}
	return topAnnotations, spec
}

func TestFractionalCPUJobManifest_ResourcesAndExclusivity(t *testing.T) {
	setupMockMachineConfig(t)
	profile := k8s.JobProfile{IsCPUMachine: true, CapacityCount: 64, MemoryMb: 262144}
	for _, tc := range []struct {
		name          string
		cpuReq        string
		memReq        string
		nodesPerSlice int
		wantReqs      corev1.ResourceList
		wantLimits    corev1.ResourceList
		wantExclusive bool
	}{
		{
			name:          "both --cpu and --memory on single node",
			cpuReq:        "8",
			memReq:        "64Gi",
			nodesPerSlice: 1,
			wantReqs:      corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("8"), corev1.ResourceMemory: resource.MustParse("64Gi")},
			wantExclusive: false,
		},
		{
			name:          "both --cpu and --memory on multi-node omits gke-nodepool exclusivity",
			cpuReq:        "8",
			memReq:        "64Gi",
			nodesPerSlice: 2,
			wantReqs:      corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("8"), corev1.ResourceMemory: resource.MustParse("64Gi")},
			wantExclusive: false,
		},
		{
			name:          "memory only does not auto-fill full-node CPU",
			memReq:        "64Gi",
			nodesPerSlice: 1,
			wantReqs:      corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("64Gi")},
			wantExclusive: false,
		},
		{
			name:          "cpu only renders cpu request only",
			cpuReq:        "4500m",
			nodesPerSlice: 1,
			wantReqs:      corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4500m")},
			wantExclusive: false,
		},
		{
			name:          "neither flag preserves full-node limits and exclusive-topology",
			nodesPerSlice: 1,
			wantLimits:    corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("62770m")},
			wantExclusive: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orc := newTestGKEOrchestrator(nil)
			opts := k8s.ManifestOptions{
				WorkloadName:    "cpu-frac",
				FullImageName:   "test-image:latest",
				CommandToRun:    "python3 app.py",
				ComputeType:     "n2d-standard-64",
				MachineType:     "n2d-standard-64",
				ClusterLocation: "us-central1-a",
				NumSlices:       1,
				NodesPerSlice:   tc.nodesPerSlice,
				CPURequest:      tc.cpuReq,
				MemoryRequest:   tc.memReq,
			}
			jsManifest, err := orc.GenerateGKEManifest(opts, profile)
			if err != nil {
				t.Fatalf("GenerateGKEManifest: %v", err)
			}
			ann, podSpec := parseMainPodSpecForTest(t, jsManifest)
			if _, hasExcl := ann["alpha.jobset.sigs.k8s.io/exclusive-topology"]; hasExcl != tc.wantExclusive {
				t.Errorf("exclusive-topology present = %v, want %v", hasExcl, tc.wantExclusive)
			}
			res := podSpec.Containers[0].Resources
			if diff := cmp.Diff(tc.wantReqs, res.Requests, quantityCmpOpt, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("JobSet requests mismatch (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantLimits, res.Limits, quantityCmpOpt, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("JobSet limits mismatch (-want +got):\n%s", diff)
			}

			jobManifest, err := orc.GenerateJobManifest(opts, profile)
			if err != nil {
				t.Fatalf("GenerateJobManifest: %v", err)
			}
			_, jobPodSpec := parseMainPodSpecForTest(t, jobManifest)
			jRes := jobPodSpec.Containers[0].Resources
			if diff := cmp.Diff(tc.wantReqs, jRes.Requests, quantityCmpOpt, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("Job requests mismatch (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantLimits, jRes.Limits, quantityCmpOpt, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("Job limits mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestFractionalCPUJobManifest_NodeSelectorPinning(t *testing.T) {
	setupMockMachineConfig(t)
	for _, tc := range []struct {
		name            string
		machineType     string
		cpuReq          string
		memReq          string
		napProvisioning string
		clusterNAP      bool
		pools           []gkeJobNodePool
		constraints     map[string]string
		wantSelector    map[string]string
		wantAffinityIn  *corev1.NodeSelectorRequirement
	}{
		{
			name:         "static fractional CPU pins instance-type",
			machineType:  "n2d-standard-64",
			cpuReq:       "8",
			wantSelector: map[string]string{corev1.LabelInstanceTypeStable: "n2d-standard-64"},
		},
		{
			name:         "memory-only fractional CPU also pins instance-type",
			machineType:  "n2d-standard-64",
			memReq:       "64Gi",
			wantSelector: map[string]string{corev1.LabelInstanceTypeStable: "n2d-standard-64"},
		},
		{
			name:         "mixed-case machine type is lowercased in instance-type selector",
			machineType:  "N2D-Standard-64",
			cpuReq:       "8",
			wantSelector: map[string]string{corev1.LabelInstanceTypeStable: "n2d-standard-64"},
		},
		{
			name:            "NAP predefined fractional CPU pins instance-type and machine-family",
			machineType:     "n2d-standard-64",
			cpuReq:          "8",
			napProvisioning: "spot",
			wantSelector: map[string]string{
				corev1.LabelInstanceTypeStable:      "n2d-standard-64",
				machineFamilyLabel:                  "n2d",
				"cloud.google.com/gke-provisioning": "spot",
			},
		},
		{
			name:        "on-demand NAP cluster without --gke-nap-provisioning still pins machine-family",
			machineType: "n2d-standard-64",
			cpuReq:      "8",
			clusterNAP:  true,
			wantSelector: map[string]string{
				corev1.LabelInstanceTypeStable: "n2d-standard-64",
				machineFamilyLabel:             "n2d",
			},
		},
		{
			name:        "NAP full-node CPU without static pool pins instance-type and machine-family",
			machineType: "n2d-standard-64",
			clusterNAP:  true,
			wantSelector: map[string]string{
				corev1.LabelInstanceTypeStable: "n2d-standard-64",
				machineFamilyLabel:             "n2d",
			},
		},
		{
			name:        "NAP full-node CPU with eligible static pool leaves nodeSelector empty",
			machineType: "n2d-standard-64",
			clusterNAP:  true,
			pools: []gkeJobNodePool{
				{Name: "cpu-np", InitialNodeCount: 1, Config: gkeNodePoolConfig{MachineType: "n2d-standard-64"}},
			},
			wantSelector: nil,
		},
		{
			name:        "NAP full-node CPU ignores tainted system pool and still pins",
			machineType: "n2d-standard-64",
			clusterNAP:  true,
			pools: []gkeJobNodePool{
				{
					Name:             "system-pool",
					InitialNodeCount: 2,
					Config: gkeNodePoolConfig{
						MachineType: "n2d-standard-64",
						Taints:      []gkeTaint{{Key: k8s.GKESystemTaintKey, Value: "true", Effect: "NO_SCHEDULE"}},
					},
				},
			},
			wantSelector: map[string]string{
				corev1.LabelInstanceTypeStable: "n2d-standard-64",
				machineFamilyLabel:             "n2d",
			},
		},
		{
			name:        "NAP full-node CPU ignores untainted default-pool and still pins",
			machineType: "n2d-standard-64",
			clusterNAP:  true,
			pools: []gkeJobNodePool{
				{Name: "default-pool", InitialNodeCount: 2, Config: gkeNodePoolConfig{MachineType: "n2d-standard-64"}},
			},
			wantSelector: map[string]string{
				corev1.LabelInstanceTypeStable: "n2d-standard-64",
				machineFamilyLabel:             "n2d",
			},
		},
		{
			name:        "NAP full-node CPU ignores 0-node static pool and still pins",
			machineType: "n2d-standard-64",
			clusterNAP:  true,
			pools: []gkeJobNodePool{
				{Name: "cpu-np", InitialNodeCount: 0, Config: gkeNodePoolConfig{MachineType: "n2d-standard-64"}},
			},
			wantSelector: map[string]string{
				corev1.LabelInstanceTypeStable: "n2d-standard-64",
				machineFamilyLabel:             "n2d",
			},
		},
		{
			name:        "NAP full-node CPU ignores attached-GPU pool on same machine type and still pins",
			machineType: "n1-standard-8",
			clusterNAP:  true,
			pools: []gkeJobNodePool{
				{
					Name:             "gpu-np",
					InitialNodeCount: 1,
					Config: gkeNodePoolConfig{
						MachineType:  "n1-standard-8",
						Accelerators: []gkeAccelerator{{AcceleratorType: "nvidia-tesla-t4", AcceleratorCount: "1"}},
					},
				},
			},
			wantSelector: map[string]string{
				corev1.LabelInstanceTypeStable: "n1-standard-8",
				machineFamilyLabel:             "n1",
			},
		},
		{
			name:        "f1-micro under NAP maps machine-family to n1",
			machineType: "f1-micro",
			cpuReq:      "500m",
			clusterNAP:  true,
			wantSelector: map[string]string{
				corev1.LabelInstanceTypeStable: "f1-micro",
				machineFamilyLabel:             "n1",
			},
		},
		{
			name:            "NAP family-prefixed custom machine type omits machine-family",
			machineType:     "n2-custom-8-32768",
			cpuReq:          "4",
			napProvisioning: "on-demand",
			wantSelector: map[string]string{
				corev1.LabelInstanceTypeStable:      "n2-custom-8-32768",
				"cloud.google.com/gke-provisioning": "standard",
			},
		},
		{
			name:            "NAP legacy custom machine type omits machine-family",
			machineType:     "custom-8-32768",
			cpuReq:          "4",
			napProvisioning: "on-demand",
			wantSelector: map[string]string{
				corev1.LabelInstanceTypeStable:      "custom-8-32768",
				"cloud.google.com/gke-provisioning": "standard",
			},
		},
		{
			name:            "user gke-nodepool constraint skips instance-type and machine-family even under NAP",
			machineType:     "n2d-standard-64",
			cpuReq:          "8",
			napProvisioning: "spot",
			constraints:     map[string]string{nodePoolLabel: "cpu-np"},
			wantSelector: map[string]string{
				nodePoolLabel:                       "cpu-np",
				"cloud.google.com/gke-provisioning": "spot",
			},
		},
		{
			name:         "user machine-family constraint skips instance-type pinning",
			machineType:  "n2d-standard-64",
			cpuReq:       "8",
			constraints:  map[string]string{machineFamilyLabel: "n2d"},
			wantSelector: map[string]string{machineFamilyLabel: "n2d"},
		},
		{
			name:         "user compute-class constraint skips instance-type pinning",
			machineType:  "n2d-standard-64",
			cpuReq:       "8",
			constraints:  map[string]string{computeClassLabel: "balanced-cpu"},
			wantSelector: map[string]string{computeClassLabel: "balanced-cpu"},
		},
		{
			name:        "unrelated zone constraint keeps instance-type pinning",
			machineType: "n2d-standard-64",
			cpuReq:      "8",
			constraints: map[string]string{"topology.kubernetes.io/zone": "us-central1-a"},
			wantSelector: map[string]string{
				"topology.kubernetes.io/zone":  "us-central1-a",
				corev1.LabelInstanceTypeStable: "n2d-standard-64",
			},
		},
		{
			name:         "pipe-separated affinity on instance-type skips nodeSelector pinning",
			machineType:  "n2d-standard-64",
			cpuReq:       "8",
			constraints:  map[string]string{corev1.LabelInstanceTypeStable: "n2d-standard-64|n2d-highmem-96"},
			wantSelector: nil,
			wantAffinityIn: &corev1.NodeSelectorRequirement{
				Key:      corev1.LabelInstanceTypeStable,
				Operator: corev1.NodeSelectorOpIn,
				Values:   []string{"n2d-standard-64", "n2d-highmem-96"},
			},
		},
		{
			name:         "whitespace-only CPURequest acts as full-node CPU with empty nodeSelector",
			machineType:  "n2d-standard-64",
			cpuReq:       "   ",
			wantSelector: nil,
		},
		{
			name:         "full-node CPU without --cpu/--memory leaves nodeSelector empty on static cluster",
			machineType:  "n2d-standard-64",
			wantSelector: nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orc := newTestGKEOrchestrator(nil)
			orc.napEnabled = tc.clusterNAP
			orc.clusterDesc.NodePools = tc.pools
			orc.machineCapCache = map[string]MachineTypeCap{
				tc.machineType + ":us-central1-a": {GuestCpus: 64, MemoryMb: 262144},
			}
			job := orchestrator.JobDefinition{
				WorkloadName:              "cpu-pin",
				CommandToRun:              "python3 app.py",
				ComputeType:               tc.machineType,
				MachineType:               tc.machineType,
				ClusterLocation:           "us-central1-a",
				NumSlices:                 1,
				NodesPerSlice:             1,
				CPURequest:                tc.cpuReq,
				MemoryRequest:             tc.memReq,
				GKENAPProvisioning:        tc.napProvisioning,
				NodeConstraint:            tc.constraints,
				ImagePullSecretsSpecified: true,
			}
			profile := k8s.JobProfile{IsCPUMachine: true, CapacityCount: 64, MemoryMb: 262144}
			opts, err := orc.PrepareManifestOptions(job, "test-image:latest", profile, false, false)
			if err != nil {
				t.Fatalf("PrepareManifestOptions: %v", err)
			}
			manifest, err := orc.GenerateGKEManifest(opts, profile)
			if err != nil {
				t.Fatalf("GenerateGKEManifest: %v", err)
			}
			_, podSpec := parseMainPodSpecForTest(t, manifest)
			if diff := cmp.Diff(tc.wantSelector, podSpec.NodeSelector, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("nodeSelector mismatch (-want +got):\n%s", diff)
			}
			if tc.wantAffinityIn != nil {
				exprs := podSpec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0].MatchExpressions
				if !slices.ContainsFunc(exprs, func(r corev1.NodeSelectorRequirement) bool {
					return cmp.Equal(r, *tc.wantAffinityIn)
				}) {
					t.Errorf("expected affinity expression %+v in %+v", *tc.wantAffinityIn, exprs)
				}
			}
		})
	}
}

func TestFractionalCPUJobManifest_GCSFuseHeadroomWarnings(t *testing.T) {
	setupMockMachineConfig(t)
	exactMemBudget := k8s.CalculateAllocatableMemoryBytes(262144) - gcsFuseMemoryBytes
	for _, tc := range []struct {
		name        string
		mounts      []string
		cpuReq      string
		memReq      string
		profile     k8s.JobProfile
		wantSubstrs []string
		forbidSub   string
	}{
		{
			name:        "inline gs:// mount with tight CPU request warns with allocatable and ceiling",
			mounts:      []string{"gs://my-bkt;/data"},
			cpuReq:      "63521m",
			profile:     k8s.JobProfile{IsCPUMachine: true, CapacityCount: 64, MemoryMb: 262144},
			wantSubstrs: []string{"gke-gcsfuse/cpu-request", "pre-GKE 1.37.2 tiered allocatable CPU estimate: 63770m", "at most 63520m", "--gke-custom-templates-path"},
		},
		{
			name:      "CPU request at exact headroom boundary produces no GCSFuse warning",
			mounts:    []string{"gs://my-bkt;/data"},
			cpuReq:    "63520m",
			profile:   k8s.JobProfile{IsCPUMachine: true, CapacityCount: 64, MemoryMb: 262144},
			forbidSub: "gke-gcsfuse/",
		},
		{
			name:        "GCSFuse-backed PVC 1 byte over memory headroom warns with floored GiB ceiling",
			mounts:      []string{"gcs-pvc;/data"},
			memReq:      fmt.Sprintf("%d", exactMemBudget+1),
			profile:     k8s.JobProfile{IsCPUMachine: true, CapacityCount: 64, MemoryMb: 262144},
			wantSubstrs: []string{"gke-gcsfuse/memory-request", "pre-GKE 1.37.2 tiered allocatable memory estimate: 249878Mi (~244Gi)", "at most 249622Mi (~243Gi)", "--gke-custom-templates-path"},
		},
		{
			name:      "memory request at exact headroom boundary produces no GCSFuse warning",
			mounts:    []string{"gcs-pvc;/data"},
			memReq:    fmt.Sprintf("%d", exactMemBudget),
			profile:   k8s.JobProfile{IsCPUMachine: true, CapacityCount: 64, MemoryMb: 262144},
			forbidSub: "gke-gcsfuse/",
		},
		{
			name:        "tiny node with alloc == 256Mi recommends larger compute-type without negative budget",
			mounts:      []string{"gs://my-bkt;/data"},
			memReq:      "100Mi",
			profile:     k8s.JobProfile{IsCPUMachine: true, CapacityCount: 1, MemoryMb: 611},
			wantSubstrs: []string{"gke-gcsfuse/memory-request", "pre-GKE 1.37.2 tiered allocatable memory estimate 256Mi", "use a larger --compute-type", "--gke-custom-templates-path"},
			forbidSub:   "at most -",
		},
		{
			name:        "tiny node with alloc < 256Mi recommends larger compute-type without negative budget",
			mounts:      []string{"gs://my-bkt;/data"},
			memReq:      "100Mi",
			profile:     k8s.JobProfile{IsCPUMachine: true, CapacityCount: 1, MemoryMb: 512},
			wantSubstrs: []string{"gke-gcsfuse/memory-request", "pre-GKE 1.37.2 tiered allocatable memory estimate 157Mi", "use a larger --compute-type", "--gke-custom-templates-path"},
			forbidSub:   "at most -",
		},
		{
			name:      "tight requests without GCS FUSE mount emit no GCSFuse warning",
			mounts:    nil,
			cpuReq:    "63600m",
			memReq:    "249800Mi",
			profile:   k8s.JobProfile{IsCPUMachine: true, CapacityCount: 64, MemoryMb: 262144},
			forbidSub: "gke-gcsfuse/",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
			orc.client.KubeClient = &k8stest.MockKubeClient{
				Namespace: "default",
				Objects: map[string][]unstructured.Unstructured{
					"persistentvolumeclaims": {k8stest.PVCObject("default", "gcs-pvc", "pv-gcs", "", gcsFuseCSIDriver)},
				},
			}
			orc.machineCapCache = map[string]MachineTypeCap{
				"n2d-standard-64:us-central1-a": {GuestCpus: tc.profile.CapacityCount, MemoryMb: tc.profile.MemoryMb},
			}
			snapshot, restore := logging.CaptureForTesting(t)
			defer restore()

			job := orchestrator.JobDefinition{
				WorkloadName:              "cpu-gcs",
				CommandToRun:              "python3 app.py",
				ComputeType:               "n2d-standard-64",
				MachineType:               "n2d-standard-64",
				ClusterLocation:           "us-central1-a",
				NumSlices:                 1,
				NodesPerSlice:             1,
				CPURequest:                tc.cpuReq,
				MemoryRequest:             tc.memReq,
				RawMounts:                 tc.mounts,
				ImagePullSecretsSpecified: true,
			}
			opts, err := orc.PrepareManifestOptions(job, "test-image:latest", tc.profile, false, false)
			if err != nil {
				t.Fatalf("PrepareManifestOptions: %v", err)
			}
			if wantGCSFuse := len(tc.mounts) > 0; opts.GCSFuseEnabled != wantGCSFuse {
				t.Errorf("opts.GCSFuseEnabled = %v, want %v", opts.GCSFuseEnabled, wantGCSFuse)
			}
			restore()
			_, gotLogs := snapshot()
			for _, sub := range tc.wantSubstrs {
				if !strings.Contains(gotLogs, sub) {
					t.Errorf("expected warning containing %q, got logs:\n%s", sub, gotLogs)
				}
			}
			if tc.forbidSub != "" && strings.Contains(gotLogs, tc.forbidSub) {
				t.Errorf("unexpected %q in logs:\n%s", tc.forbidSub, gotLogs)
			}
		})
	}
}

func TestFractionalCPUJobManifest_SingleSidedWarnings(t *testing.T) {
	setupMockMachineConfig(t)
	profile := k8s.JobProfile{IsCPUMachine: true, CapacityCount: 64, MemoryMb: 262144}
	for _, tc := range []struct {
		name      string
		cpuReq    string
		memReq    string
		wantWarn  string
		forbidSub string
	}{
		{name: "cpu only warns about missing memory", cpuReq: "8", wantWarn: "--cpu is set without --memory", forbidSub: "--memory is set without --cpu"},
		{name: "memory only warns about missing cpu", memReq: "64Gi", wantWarn: "--memory is set without --cpu", forbidSub: "--cpu is set without --memory"},
		{name: "both set produces neither single-sided warning", cpuReq: "8", memReq: "64Gi", forbidSub: "is set without"},
		{name: "neither set produces no single-sided warning", forbidSub: "is set without"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orc := newTestGKEOrchestrator(nil)
			orc.machineCapCache = map[string]MachineTypeCap{"n2d-standard-64:us-central1-a": {GuestCpus: 64, MemoryMb: 262144}}
			snapshot, restore := logging.CaptureForTesting(t)
			defer restore()

			job := orchestrator.JobDefinition{
				WorkloadName: "cpu-warn", CommandToRun: "python3 app.py",
				ComputeType: "n2d-standard-64", MachineType: "n2d-standard-64", ClusterLocation: "us-central1-a",
				NumSlices: 1, NodesPerSlice: 1, CPURequest: tc.cpuReq, MemoryRequest: tc.memReq,
				ImagePullSecretsSpecified: true,
			}
			if _, err := orc.PrepareManifestOptions(job, "test-image:latest", profile, false, false); err != nil {
				t.Fatalf("PrepareManifestOptions: %v", err)
			}
			restore()
			_, gotLogs := snapshot()
			if tc.wantWarn != "" && !strings.Contains(gotLogs, tc.wantWarn) {
				t.Errorf("expected %q in logs:\n%s", tc.wantWarn, gotLogs)
			}
			if tc.forbidSub != "" && strings.Contains(gotLogs, tc.forbidSub) {
				t.Errorf("unexpected %q in logs:\n%s", tc.forbidSub, gotLogs)
			}
		})
	}
}

func TestFractionalCPUJobManifest_HeadPoolAvoidance(t *testing.T) {
	setupMockMachineConfig(t)
	for _, tc := range []struct {
		name            string
		pools           []gkeJobNodePool
		machineType     string
		cpuReq          string
		clusterNAP      bool
		napProvisioning string
		constraints     map[string]string
		wantSel         map[string]string
		wantNotIn       []string
	}{
		{
			name: "static mismatched cpu-np excludes cpu-np via NotIn without pinning static pool",
			pools: []gkeJobNodePool{
				{Name: "default-pool", Config: gkeNodePoolConfig{MachineType: "c3-standard-44"}},
				{Name: "cpu-np", Config: gkeNodePoolConfig{MachineType: "n2d-standard-64"}},
				{Name: "aux-np", Config: gkeNodePoolConfig{MachineType: "c3-standard-44"}},
			},
			machineType: "c3-standard-44",
			cpuReq:      "8",
			wantSel:     map[string]string{corev1.LabelInstanceTypeStable: "c3-standard-44"},
			wantNotIn:   []string{"default-pool", "cpu-np"},
		},
		{
			name: "static matching cpu-np keeps cpu-np eligible",
			pools: []gkeJobNodePool{
				{Name: "cpu-np", InitialNodeCount: 1, Config: gkeNodePoolConfig{MachineType: "n2d-standard-64"}},
			},
			machineType: "n2d-standard-64",
			cpuReq:      "8",
			wantSel:     map[string]string{corev1.LabelInstanceTypeStable: "n2d-standard-64"},
			wantNotIn:   []string{"default-pool"},
		},
		{
			name: "NAP cluster with mismatched pathways-np excludes pathways-np and pins machine-family",
			pools: []gkeJobNodePool{
				{Name: "pathways-np", Config: gkeNodePoolConfig{MachineType: "n2d-standard-64"}},
			},
			machineType: "c3-standard-44",
			cpuReq:      "8",
			clusterNAP:  true,
			wantSel: map[string]string{
				corev1.LabelInstanceTypeStable: "c3-standard-44",
				machineFamilyLabel:             "c3",
			},
			wantNotIn: []string{"default-pool", "pathways-np"},
		},
		{
			name: "NAP full-node CPU without static pool pins machine type and excludes mismatched cpu-np",
			pools: []gkeJobNodePool{
				{Name: "cpu-np", Config: gkeNodePoolConfig{MachineType: "n2d-standard-64"}},
			},
			machineType: "c3-standard-44",
			clusterNAP:  true,
			wantSel: map[string]string{
				corev1.LabelInstanceTypeStable: "c3-standard-44",
				machineFamilyLabel:             "c3",
			},
			wantNotIn: []string{"default-pool", "cpu-np"},
		},
		{
			name: "NAP spot on same machine type as on-demand cpu-np excludes cpu-np",
			pools: []gkeJobNodePool{
				{Name: "cpu-np", Config: gkeNodePoolConfig{MachineType: "n2d-standard-64"}},
			},
			machineType:     "n2d-standard-64",
			cpuReq:          "8",
			clusterNAP:      true,
			napProvisioning: "spot",
			wantSel: map[string]string{
				corev1.LabelInstanceTypeStable:      "n2d-standard-64",
				machineFamilyLabel:                  "n2d",
				"cloud.google.com/gke-provisioning": "spot",
			},
			wantNotIn: []string{"default-pool", "cpu-np"},
		},
		{
			name: "NAP reservation on same machine type as on-demand cpu-np excludes cpu-np",
			pools: []gkeJobNodePool{
				{Name: "cpu-np", Config: gkeNodePoolConfig{MachineType: "n2d-standard-64"}},
			},
			machineType:     "n2d-standard-64",
			cpuReq:          "8",
			clusterNAP:      true,
			napProvisioning: "reservation",
			wantSel: map[string]string{
				corev1.LabelInstanceTypeStable: "n2d-standard-64",
				machineFamilyLabel:             "n2d",
			},
			wantNotIn: []string{"default-pool", "cpu-np"},
		},
		{
			name: "NAP on-demand on same machine type as on-demand cpu-np keeps cpu-np eligible",
			pools: []gkeJobNodePool{
				{Name: "cpu-np", InitialNodeCount: 1, Config: gkeNodePoolConfig{MachineType: "n2d-standard-64"}},
			},
			machineType:     "n2d-standard-64",
			cpuReq:          "8",
			clusterNAP:      true,
			napProvisioning: "on-demand",
			wantSel: map[string]string{
				corev1.LabelInstanceTypeStable:      "n2d-standard-64",
				machineFamilyLabel:                  "n2d",
				"cloud.google.com/gke-provisioning": "standard",
			},
			wantNotIn: []string{"default-pool"},
		},
		{
			name: "unrelated zone constraint still pins instance-type and excludes mismatched cpu-np",
			pools: []gkeJobNodePool{
				{Name: "cpu-np", Config: gkeNodePoolConfig{MachineType: "n2d-standard-64"}},
			},
			machineType: "c3-standard-44",
			cpuReq:      "8",
			constraints: map[string]string{"topology.kubernetes.io/zone": "us-central1-a"},
			wantSel: map[string]string{
				"topology.kubernetes.io/zone":  "us-central1-a",
				corev1.LabelInstanceTypeStable: "c3-standard-44",
			},
			wantNotIn: []string{"default-pool", "cpu-np"},
		},
		{
			name: "user compute-class constraint skips head-pool exclusion",
			pools: []gkeJobNodePool{
				{Name: "cpu-np", Config: gkeNodePoolConfig{MachineType: "n2d-standard-64"}},
			},
			machineType: "c3-standard-44",
			cpuReq:      "8",
			constraints: map[string]string{computeClassLabel: "balanced-cpu"},
			wantSel:     map[string]string{computeClassLabel: "balanced-cpu"},
			wantNotIn:   []string{"default-pool"},
		},
		{
			name: "full-node CPU on static cluster without --cpu/--memory skips head-pool exclusion",
			pools: []gkeJobNodePool{
				{Name: "cpu-np", Config: gkeNodePoolConfig{MachineType: "n2d-standard-64"}},
			},
			machineType: "c3-standard-44",
			wantSel:     nil,
			wantNotIn:   []string{"default-pool"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orc := newTestGKEOrchestrator(nil)
			orc.napEnabled = tc.clusterNAP
			orc.clusterDesc.NodePools = tc.pools
			orc.machineCapCache = map[string]MachineTypeCap{
				tc.machineType + ":us-central1-a": {GuestCpus: 64, MemoryMb: 262144},
			}
			job := orchestrator.JobDefinition{
				WorkloadName: "cpu-avoid", CommandToRun: "python3 app.py",
				ComputeType: tc.machineType, MachineType: tc.machineType, ClusterLocation: "us-central1-a",
				NumSlices: 1, NodesPerSlice: 1, CPURequest: tc.cpuReq,
				GKENAPProvisioning: tc.napProvisioning, NodeConstraint: tc.constraints,
				ImagePullSecretsSpecified: true,
			}
			profile := k8s.JobProfile{IsCPUMachine: true, CapacityCount: 64, MemoryMb: 262144}
			opts, err := orc.PrepareManifestOptions(job, "test-image:latest", profile, false, false)
			if err != nil {
				t.Fatalf("PrepareManifestOptions: %v", err)
			}
			manifest, err := orc.GenerateGKEManifest(opts, profile)
			if err != nil {
				t.Fatalf("GenerateGKEManifest: %v", err)
			}
			_, podSpec := parseMainPodSpecForTest(t, manifest)
			if diff := cmp.Diff(tc.wantSel, podSpec.NodeSelector, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("nodeSelector mismatch (-want +got):\n%s", diff)
			}
			terms := podSpec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
			wantExpr := []corev1.NodeSelectorRequirement{
				{Key: nodePoolLabel, Operator: corev1.NodeSelectorOpNotIn, Values: tc.wantNotIn},
				{Key: "cloud.google.com/gke-accelerator", Operator: corev1.NodeSelectorOpDoesNotExist},
				{Key: "cloud.google.com/gke-tpu-accelerator", Operator: corev1.NodeSelectorOpDoesNotExist},
			}
			if diff := cmp.Diff(wantExpr, terms[0].MatchExpressions); diff != "" {
				t.Errorf("nodeAffinity mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestFractionalCPUJobManifest_NonCPURejection(t *testing.T) {
	setupMockMachineConfig(t)
	orc := newTestGKEOrchestrator(nil)
	opts := k8s.ManifestOptions{
		WorkloadName:  "gpu-bad",
		FullImageName: "test-image:latest",
		CommandToRun:  "python3 app.py",
		ComputeType:   "g2-standard-12",
		MachineType:   "g2-standard-12",
		NumSlices:     1,
		NodesPerSlice: 1,
		CPURequest:    "4",
	}
	if _, err := orc.GenerateGKEManifest(opts, k8s.JobProfile{}); err == nil || !strings.Contains(err.Error(), "not accelerator machine type") {
		t.Fatalf("GenerateGKEManifest err = %v, want accelerator error", err)
	}
	if _, err := orc.GenerateJobManifest(opts, k8s.JobProfile{}); err == nil || !strings.Contains(err.Error(), "not accelerator machine type") {
		t.Fatalf("GenerateJobManifest err = %v, want accelerator error", err)
	}
}

func assertFractionalCPUPodSpec(t *testing.T, label string, ann map[string]string, podSpec corev1.PodSpec, wantReqs corev1.ResourceList, wantSel map[string]string) {
	t.Helper()
	if _, hasExcl := ann["alpha.jobset.sigs.k8s.io/exclusive-topology"]; hasExcl {
		t.Errorf("%s: expected exclusive-topology to be omitted", label)
	}
	if diff := cmp.Diff(wantReqs, podSpec.Containers[0].Resources.Requests, quantityCmpOpt, cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("%s requests mismatch (-want +got):\n%s", label, diff)
	}
	if len(podSpec.Containers[0].Resources.Limits) != 0 {
		t.Errorf("%s: expected empty limits, got %v", label, podSpec.Containers[0].Resources.Limits)
	}
	if diff := cmp.Diff(wantSel, podSpec.NodeSelector, cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("%s nodeSelector mismatch (-want +got):\n%s", label, diff)
	}
}

func TestFractionalCPUJobManifest_EndToEndPipeline(t *testing.T) {
	setupMockMachineConfig(t)

	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(map[string][]shell.CommandResult{}))
	orc.projectID = "test-project"
	orc.clusterZones = []string{"us-central1-a"}
	orc.clusterDesc.NodePools = []gkeJobNodePool{
		{Name: "cpu-np", InitialNodeCount: 1, Config: gkeNodePoolConfig{MachineType: "n2d-standard-64"}},
	}
	orc.machineTypeClient = &MockMachineTypeClient{
		MT: &compute.MachineType{Name: "n2d-standard-64", GuestCpus: 64, MemoryMb: 262144},
	}
	job := orchestrator.JobDefinition{
		WorkloadName:              "cpu-e2e",
		CommandToRun:              "python3 app.py",
		ComputeType:               "n2d-standard-64",
		ClusterLocation:           "us-central1-a",
		NumSlices:                 1,
		NodesPerSlice:             1,
		CPURequest:                "8",
		MemoryRequest:             "64Gi",
		ImagePullSecretsSpecified: true,
	}
	profile, dyn, stat, err := orc.resolveHardwareRequirements(&job)
	if err != nil {
		t.Fatalf("resolveHardwareRequirements: %v", err)
	}
	opts, err := orc.PrepareManifestOptions(job, "test-image:latest", profile, dyn, stat)
	if err != nil {
		t.Fatalf("PrepareManifestOptions: %v", err)
	}
	wantReqs := corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("8"),
		corev1.ResourceMemory: resource.MustParse("64Gi"),
	}
	wantSel := map[string]string{corev1.LabelInstanceTypeStable: "n2d-standard-64"}

	manifest, err := orc.GenerateGKEManifest(opts, profile)
	if err != nil {
		t.Fatalf("GenerateGKEManifest: %v", err)
	}
	ann, podSpec := parseMainPodSpecForTest(t, manifest)
	assertFractionalCPUPodSpec(t, "JobSet", ann, podSpec, wantReqs, wantSel)

	jobManifest, err := orc.GenerateJobManifest(opts, profile)
	if err != nil {
		t.Fatalf("GenerateJobManifest: %v", err)
	}
	docs, err := k8s.SplitYAMLDocuments(jobManifest)
	if err != nil || len(docs) != 2 {
		t.Fatalf("expected 2 YAML docs (Service + batch/v1 Job), got len=%d err=%v", len(docs), err)
	}
	jobAnn, jobPodSpec := parseMainPodSpecForTest(t, jobManifest)
	assertFractionalCPUPodSpec(t, "Tier-3 Job", jobAnn, jobPodSpec, wantReqs, wantSel)
	wantExpr := []corev1.NodeSelectorRequirement{
		{Key: nodePoolLabel, Operator: corev1.NodeSelectorOpNotIn, Values: []string{"default-pool"}},
		{Key: k8s.GKEAcceleratorLabel, Operator: corev1.NodeSelectorOpDoesNotExist},
		{Key: k8s.GKETPUAcceleratorLabel, Operator: corev1.NodeSelectorOpDoesNotExist},
	}
	if diff := cmp.Diff(wantExpr, jobPodSpec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0].MatchExpressions); diff != "" {
		t.Errorf("Tier-3 Job nodeAffinity mismatch (-want +got):\n%s", diff)
	}
}

func TestGenerateJobSetManifest_TypeK8sFractionalCPU(t *testing.T) {
	t.Parallel()
	cpuPool := k8s.PoolCapacity{
		AllocatableCPUMilli: 16000,
		MemMiBPerNode:       32768,
		ReadyNodes:          2,
	}
	orc := newTestGKEOrchestrator(nil)
	setTestMode(orc, orchestrator.TypeK8s)
	orc.client.Namespace = "default"
	orc.client.Inventory = &k8s.Inventory{
		LabelScheme: k8s.SchemeGeneric,
		CPUPoolCap:  &cpuPool,
		PoolNames:   []string{"cpu"},
		Pools:       map[string]k8s.PoolCapacity{"cpu": cpuPool},
	}

	job := orchestrator.JobDefinition{
		WorkloadName:              "k8s-cpu-frac",
		CommandToRun:              "python3 app.py",
		NumSlices:                 1,
		NodesPerSlice:             1,
		CPURequest:                "4",
		MemoryRequest:             "8Gi",
		ImagePullSecretsSpecified: true,
	}
	profile, dyn, stat, err := orc.resolveHardwareRequirements(&job)
	if err != nil {
		t.Fatalf("resolveHardwareRequirements: %v", err)
	}
	opts, err := orc.PrepareManifestOptions(job, "registry.local/app:v1", profile, dyn, stat)
	if err != nil {
		t.Fatalf("PrepareManifestOptions: %v", err)
	}
	manifest, err := orc.GenerateGKEManifest(opts, profile)
	if err != nil {
		t.Fatalf("GenerateGKEManifest: %v", err)
	}
	ann, podSpec := parseMainPodSpecForTest(t, manifest)
	wantReqs := corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("4"),
		corev1.ResourceMemory: resource.MustParse("8Gi"),
	}
	assertFractionalCPUPodSpec(t, "TypeK8s JobSet", ann, podSpec, wantReqs, nil)
	if podSpec.Affinity != nil {
		t.Errorf("TypeK8s generic fractional CPU pod must not emit GKE affinity, got %+v", podSpec.Affinity)
	}

	t.Run("SchemeGKE pins observed instance-type unless user overrides nodepool", func(t *testing.T) {
		gkeCPUPool := k8s.PoolCapacity{
			MachineType:         "n2-standard-32",
			NodePoolName:        "cpu-pool",
			InstanceTypeLabel:   "n2-standard-32",
			AllocatableCPUMilli: 31800,
			MemMiBPerNode:       131072,
			ReadyNodes:          2,
		}
		gkeK8sOrc := newTestGKEOrchestrator(nil)
		setTestMode(gkeK8sOrc, orchestrator.TypeK8s)
		gkeK8sOrc.client.Namespace = "default"
		gkeK8sOrc.client.Inventory = &k8s.Inventory{
			LabelScheme: k8s.SchemeGKE,
			CPUPoolCap:  &gkeCPUPool,
			PoolNames:   []string{"cpu-pool"},
			Pools:       map[string]k8s.PoolCapacity{"cpu-pool": gkeCPUPool},
		}

		pinJob := orchestrator.JobDefinition{
			WorkloadName:              "k8s-gke-cpu",
			ComputeType:               "n2-standard-32",
			CommandToRun:              "python3 app.py",
			NumSlices:                 1,
			NodesPerSlice:             1,
			CPURequest:                "4",
			MemoryRequest:             "8Gi",
			ImagePullSecretsSpecified: true,
		}
		p, d, s, err := gkeK8sOrc.resolveHardwareRequirements(&pinJob)
		if err != nil {
			t.Fatalf("resolveHardwareRequirements: %v", err)
		}
		o, err := gkeK8sOrc.PrepareManifestOptions(pinJob, "registry.local/app:v1", p, d, s)
		if err != nil {
			t.Fatalf("PrepareManifestOptions: %v", err)
		}
		m, err := gkeK8sOrc.GenerateGKEManifest(o, p)
		if err != nil {
			t.Fatalf("GenerateGKEManifest: %v", err)
		}
		a, ps := parseMainPodSpecForTest(t, m)
		assertFractionalCPUPodSpec(t, "TypeK8s SchemeGKE JobSet", a, ps, wantReqs, map[string]string{
			corev1.LabelInstanceTypeStable: "n2-standard-32",
		})

		overrideJob := pinJob
		overrideJob.NodeConstraint = map[string]string{nodePoolLabel: "custom-cpu-pool"}
		o2, err := gkeK8sOrc.PrepareManifestOptions(overrideJob, "registry.local/app:v1", p, d, s)
		if err != nil {
			t.Fatalf("PrepareManifestOptions(override): %v", err)
		}
		m2, err := gkeK8sOrc.GenerateGKEManifest(o2, p)
		if err != nil {
			t.Fatalf("GenerateGKEManifest(override): %v", err)
		}
		a2, ps2 := parseMainPodSpecForTest(t, m2)
		assertFractionalCPUPodSpec(t, "TypeK8s SchemeGKE override", a2, ps2, wantReqs, map[string]string{
			nodePoolLabel: "custom-cpu-pool",
		})
	})
}

func TestGeneratePodFailurePolicy(t *testing.T) {
	orc := newTestOrchestrator("")

	tests := []struct {
		name           string
		exitCodes      []int
		containerNames []string
		expectErr      bool
		wantEmpty      bool
		wantSubstr     string
	}{
		{
			name:      "nil slice",
			exitCodes: nil,
			wantEmpty: true,
		},
		{
			name:      "empty slice",
			exitCodes: []int{},
			wantEmpty: true,
		},
		{
			name:      "only zero exit code",
			exitCodes: []int{0},
			expectErr: true,
		},
		{
			name:       "valid exit codes",
			exitCodes:  []int{137, 143},
			wantSubstr: "values:\n    - 137\n    - 143",
		},
		{
			name:       "valid with duplicates and unsorted order sorted ascending",
			exitCodes:  []int{143, 42, 143, 137},
			wantSubstr: "values:\n    - 42\n    - 137\n    - 143",
		},
		{
			name:           "scoped to single workload container",
			exitCodes:      []int{42},
			containerNames: []string{"workload-container"},
			wantSubstr:     "containerName: workload-container",
		},
		{
			name:           "scoped to dual parallel workload containers",
			exitCodes:      []int{143, 42},
			containerNames: []string{"workload-container-1", "workload-container-2"},
			wantSubstr:     "containerName: workload-container-2",
		},
		{
			name:       "boundary valid min (1) and max (255)",
			exitCodes:  []int{1, 255},
			wantSubstr: "values:\n    - 1\n    - 255",
		},
		{
			name:      "boundary invalid above 255 (256)",
			exitCodes: []int{256},
			expectErr: true,
		},
		{
			name:      "mixed valid and invalid codes",
			exitCodes: []int{137, -1, 143},
			expectErr: true,
		},
		{
			name:      "negative exit code",
			exitCodes: []int{-1},
			expectErr: true,
		},
		{
			name:      "exit code above 255",
			exitCodes: []int{300},
			expectErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res, err := orc.generatePodFailurePolicy(tc.exitCodes, tc.containerNames...)
			if tc.expectErr {
				if err == nil {
					t.Fatalf("expected error, got nil with result: %s", res)
				}
				return
			}
			if err != nil {
				t.Fatalf("expected no error, got: %v", err)
			}
			if tc.wantEmpty && res != "" {
				t.Errorf("expected empty result, got %q", res)
			}
			if tc.wantSubstr != "" && !strings.Contains(res, tc.wantSubstr) {
				t.Errorf("expected result to contain %q, got:\n%s", tc.wantSubstr, res)
			}
			if !tc.wantEmpty {
				assertStrictPodFailurePolicyYAML(t, res, tc.containerNames)
			}
		})
	}
}

func assertStrictPodFailurePolicyYAML(t *testing.T, res string, containerNames []string) {
	t.Helper()
	var pfp batchv1.PodFailurePolicy
	if err := k8syaml.UnmarshalStrict([]byte(res), &pfp); err != nil {
		t.Fatalf("failed strict unmarshal into batchv1.PodFailurePolicy: %v\n%s", err, res)
	}
	wantRules := max(1, len(containerNames))
	if len(pfp.Rules) != wantRules {
		t.Fatalf("got %d rules, want %d", len(pfp.Rules), wantRules)
	}
	for i, r := range pfp.Rules {
		if r.OnExitCodes == nil || !slices.IsSorted(r.OnExitCodes.Values) {
			t.Errorf("rule[%d] values not sorted ascending: %+v", i, r.OnExitCodes)
		}
		if i < len(containerNames) && (r.OnExitCodes.ContainerName == nil || *r.OnExitCodes.ContainerName != containerNames[i]) {
			t.Errorf("rule[%d] containerName = %v, want %q", i, r.OnExitCodes.ContainerName, containerNames[i])
		}
	}
	if len(containerNames) == 2 && cmp.Diff([]int32{42, 143}, pfp.Rules[0].OnExitCodes.Values) != "" {
		t.Errorf("unexpected sorted values: %+v", pfp.Rules[0].OnExitCodes.Values)
	}
}

func TestK8sGPUWorkloadTolerations(t *testing.T) {
	t.Parallel()
	amdPools := map[string]k8s.PoolCapacity{
		"amd": {
			MachineType:        "mi300x-bm",
			IsGPU:              true,
			GPUType:            "AMD_INSTINCT_MI300X",
			GPUResourceName:    "amd.com/gpu",
			GPUProductLabelKey: k8s.AMDGPUProductLabel,
			GPUProductLabel:    "AMD_INSTINCT_MI300X",
			GPUsPerNode:        8,
			ReadyNodes:         2,
		},
	}
	cases := []struct {
		name     string
		mode     orchestrator.Type
		scheme   k8s.LabelScheme
		pools    map[string]k8s.PoolCapacity
		job      orchestrator.JobDefinition
		profile  k8s.JobProfile
		wantKeys []string
	}{
		{
			name:     "k8s_nvidia_gpu",
			mode:     orchestrator.TypeK8s,
			scheme:   k8s.SchemeGeneric,
			job:      orchestrator.JobDefinition{WorkloadName: "nv-job", ComputeType: "p5.48xlarge", MachineType: "p5.48xlarge", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ImagePullSecretsSpecified: true},
			profile:  k8s.JobProfile{CapacityCount: 8, GPUResourceName: "nvidia.com/gpu"},
			wantKeys: []string{"nvidia.com/gpu"},
		},
		{
			name:     "k8s_nvidia_mig",
			mode:     orchestrator.TypeK8s,
			scheme:   k8s.SchemeGeneric,
			job:      orchestrator.JobDefinition{WorkloadName: "mig-job", ComputeType: "nvidia.com/mig-1g.10gb", MachineType: "a3-mig", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ImagePullSecretsSpecified: true},
			profile:  k8s.JobProfile{CapacityCount: 2, GPUResourceName: "nvidia.com/mig-1g.10gb"},
			wantKeys: []string{"nvidia.com/mig-1g.10gb", "nvidia.com/gpu"},
		},
		{
			name:     "k8s_nvidia_shared",
			mode:     orchestrator.TypeK8s,
			scheme:   k8s.SchemeGeneric,
			job:      orchestrator.JobDefinition{WorkloadName: "shared-job", ComputeType: "nvidia.com/gpu.shared", MachineType: "g2-shared", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ImagePullSecretsSpecified: true},
			profile:  k8s.JobProfile{CapacityCount: 4, GPUResourceName: "nvidia.com/gpu.shared"},
			wantKeys: []string{"nvidia.com/gpu.shared", "nvidia.com/gpu"},
		},
		{
			name:     "k8s_amd_gpu",
			mode:     orchestrator.TypeK8s,
			scheme:   k8s.SchemeGeneric,
			job:      orchestrator.JobDefinition{WorkloadName: "amd-job", ComputeType: "amd.com/gpu", MachineType: "mi300x", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ImagePullSecretsSpecified: true},
			profile:  k8s.JobProfile{CapacityCount: 8, GPUResourceName: "amd.com/gpu"},
			wantKeys: []string{"amd.com/gpu"},
		},
		{
			name:     "k8s_uppercase_amd_explicit_fallback",
			mode:     orchestrator.TypeK8s,
			scheme:   k8s.SchemeGeneric,
			job:      orchestrator.JobDefinition{WorkloadName: "amd-upper", ComputeType: "AMD.COM/GPU", MachineType: "AMD.COM/GPU", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ImagePullSecretsSpecified: true},
			profile:  k8s.JobProfile{},
			wantKeys: []string{"amd.com/gpu"},
		},
		{
			name:     "k8s_uppercase_mig_explicit_fallback",
			mode:     orchestrator.TypeK8s,
			scheme:   k8s.SchemeGeneric,
			job:      orchestrator.JobDefinition{WorkloadName: "mig-upper", ComputeType: "NVIDIA.COM/MIG-1G.5GB", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ImagePullSecretsSpecified: true},
			profile:  k8s.JobProfile{},
			wantKeys: []string{"nvidia.com/mig-1g.5gb", "nvidia.com/gpu"},
		},
		{
			name:     "k8s_intel_gpu",
			mode:     orchestrator.TypeK8s,
			scheme:   k8s.SchemeGeneric,
			job:      orchestrator.JobDefinition{WorkloadName: "intel-job", ComputeType: "gpu.intel.com/xe", MachineType: "intel-box", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ImagePullSecretsSpecified: true},
			profile:  k8s.JobProfile{CapacityCount: 4, GPUResourceName: "gpu.intel.com/xe"},
			wantKeys: []string{"gpu.intel.com/xe"},
		},
		{
			name:     "k8s_capacity_fallback_without_resource_name",
			mode:     orchestrator.TypeK8s,
			scheme:   k8s.SchemeGeneric,
			job:      orchestrator.JobDefinition{WorkloadName: "cap-gpu", ComputeType: "p5.48xlarge", MachineType: "p5.48xlarge", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ImagePullSecretsSpecified: true},
			profile:  k8s.JobProfile{CapacityCount: 8},
			wantKeys: []string{"nvidia.com/gpu"},
		},
		{
			name:     "k8s_pool_uppercase_gpu_resource_normalized",
			mode:     orchestrator.TypeK8s,
			scheme:   k8s.SchemeGeneric,
			job:      orchestrator.JobDefinition{WorkloadName: "pool-upper", ComputeType: "mi300x", MachineType: "mi300x", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ImagePullSecretsSpecified: true},
			profile:  k8s.JobProfile{CapacityCount: 8, K8sPool: &k8s.PoolCapacity{IsGPU: true, GPUResourceName: "AMD.COM/GPU", GPUsPerNode: 8}},
			wantKeys: []string{"amd.com/gpu"},
		},
		{
			name:     "k8s_zero_profile_discovers_gpu_pool_from_inventory",
			mode:     orchestrator.TypeK8s,
			scheme:   k8s.SchemeGeneric,
			pools:    amdPools,
			job:      orchestrator.JobDefinition{WorkloadName: "amd-inv", ComputeType: "AMD_INSTINCT_MI300X", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ImagePullSecretsSpecified: true},
			profile:  k8s.JobProfile{},
			wantKeys: []string{"amd.com/gpu"},
		},
		{
			name:     "k8s_memory_request_suppresses_gpu_toleration",
			mode:     orchestrator.TypeK8s,
			scheme:   k8s.SchemeGeneric,
			pools:    amdPools,
			job:      orchestrator.JobDefinition{WorkloadName: "mem-job", ComputeType: "mi300x-bm", MemoryRequest: "16Gi", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ImagePullSecretsSpecified: true},
			profile:  k8s.JobProfile{CapacityCount: 8, GPUResourceName: "amd.com/gpu"},
			wantKeys: nil,
		},
		{
			name:     "k8s_cpu_request_suppresses_gpu_toleration",
			mode:     orchestrator.TypeK8s,
			scheme:   k8s.SchemeGeneric,
			pools:    amdPools,
			job:      orchestrator.JobDefinition{WorkloadName: "cpu-req-job", ComputeType: "mi300x-bm", CPURequest: "4", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ImagePullSecretsSpecified: true},
			profile:  k8s.JobProfile{CapacityCount: 8, GPUResourceName: "amd.com/gpu"},
			wantKeys: nil,
		},
		{
			name:     "k8s_cpu_no_gpu_toleration",
			mode:     orchestrator.TypeK8s,
			scheme:   k8s.SchemeGeneric,
			job:      orchestrator.JobDefinition{WorkloadName: "cpu-job", ComputeType: "n2-standard-16", MachineType: "n2-standard-16", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ImagePullSecretsSpecified: true},
			profile:  k8s.JobProfile{IsCPUMachine: true, CapacityCount: 16},
			wantKeys: nil,
		},
		{
			name:     "k8s_tpu_direct_prepare_no_gpu_toleration",
			mode:     orchestrator.TypeK8s,
			scheme:   k8s.SchemeGeneric,
			job:      orchestrator.JobDefinition{WorkloadName: "tpu-job", ComputeType: "v6e-4", MachineType: "ct6e-standard-4t", Topology: "2x2", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ImagePullSecretsSpecified: true},
			profile:  k8s.JobProfile{CapacityCount: 4},
			wantKeys: []string{"google.com/tpu"},
		},
		{
			name:     "k8s_custom_tpu_pool_without_profile_istpu_emits_tpu_toleration",
			mode:     orchestrator.TypeK8s,
			scheme:   k8s.SchemeGeneric,
			job:      orchestrator.JobDefinition{WorkloadName: "custom-tpu", ComputeType: "tpu-custom-a", MachineType: "bm-host", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ImagePullSecretsSpecified: true},
			profile:  k8s.JobProfile{CapacityCount: 4, K8sPool: &k8s.PoolCapacity{IsTPU: true, MachineType: "bm-host", TPUType: "tpu-custom-a"}},
			wantKeys: []string{"google.com/tpu"},
		},
		{
			name:     "k8s_tpu_computetype_only_emits_tpu_toleration",
			mode:     orchestrator.TypeK8s,
			scheme:   k8s.SchemeGeneric,
			job:      orchestrator.JobDefinition{WorkloadName: "tpu-ct", ComputeType: "v6e-4", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ImagePullSecretsSpecified: true},
			profile:  k8s.JobProfile{},
			wantKeys: []string{"google.com/tpu"},
		},
		{
			name:     "k8s_non_gpu_pool_without_iscpu_no_toleration",
			mode:     orchestrator.TypeK8s,
			scheme:   k8s.SchemeGeneric,
			job:      orchestrator.JobDefinition{WorkloadName: "cpu-pool-direct", MachineType: "n2-standard-16", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ImagePullSecretsSpecified: true},
			profile:  k8s.JobProfile{CapacityCount: 16, K8sPool: &k8s.PoolCapacity{IsGPU: false, MachineType: "n2-standard-16"}},
			wantKeys: nil,
		},
		{
			name:     "k8s_zero_profile_cpu_machine_no_toleration",
			mode:     orchestrator.TypeK8s,
			scheme:   k8s.SchemeGeneric,
			job:      orchestrator.JobDefinition{WorkloadName: "cpu-zero-prof", MachineType: "n2-standard-16", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ImagePullSecretsSpecified: true},
			profile:  k8s.JobProfile{},
			wantKeys: nil,
		},
		{
			name:     "k8s_empty_profile_and_job_no_toleration",
			mode:     orchestrator.TypeK8s,
			scheme:   k8s.SchemeGeneric,
			job:      orchestrator.JobDefinition{WorkloadName: "empty-job", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ImagePullSecretsSpecified: true},
			profile:  k8s.JobProfile{},
			wantKeys: nil,
		},
		{
			name:     "k8s_custom_vendor_mixed_case_gpu_resource_preserved",
			mode:     orchestrator.TypeK8s,
			scheme:   k8s.SchemeGeneric,
			job:      orchestrator.JobDefinition{WorkloadName: "custom-gpu", ComputeType: "custom-bm", MachineType: "custom-bm", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ImagePullSecretsSpecified: true},
			profile:  k8s.JobProfile{CapacityCount: 4, GPUResourceName: "vendor.example.com/CustomGPU"},
			wantKeys: []string{"vendor.example.com/CustomGPU"},
		},
		{
			name:     "gke_gpu_unchanged_no_client_toleration",
			mode:     orchestrator.TypeGKE,
			job:      orchestrator.JobDefinition{WorkloadName: "gke-gpu", ComputeType: "a3-highgpu-8g", MachineType: "a3-highgpu-8g", ClusterLocation: "us-central1-a", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ImagePullSecretsSpecified: true},
			profile:  k8s.JobProfile{CapacityCount: 8},
			wantKeys: nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orc := newTestGKEOrchestrator(nil)
			setTestMode(orc, tc.mode)
			orc.client.Namespace = "default"
			if tc.mode == orchestrator.TypeK8s {
				inv := &k8s.Inventory{LabelScheme: tc.scheme}
				if len(tc.pools) > 0 {
					inv.Pools = tc.pools
					inv.PoolNames = slices.Sorted(maps.Keys(tc.pools))
				}
				orc.client.Inventory = inv
			} else {
				orc.machineCapCache["a3-highgpu-8g:us-central1-a"] = MachineTypeCap{
					Accelerators: []MachineAcceleratorCap{{Count: 8, Type: "nvidia-h100-80gb"}},
				}
			}
			opts, err := orc.PrepareManifestOptions(tc.job, "registry.local/app:v1", tc.profile, false, false)
			if err != nil {
				t.Fatalf("PrepareManifestOptions() err = %v", err)
			}
			var got []corev1.Toleration
			if strings.TrimSpace(opts.Tolerations) != "" {
				if err := k8syaml.Unmarshal([]byte(opts.Tolerations), &got); err != nil {
					t.Fatalf("unmarshal tolerations %q: %v", opts.Tolerations, err)
				}
			}
			var gotKeys []string
			for _, tol := range got {
				if tol.Key == "" || tol.Operator != corev1.TolerationOpExists || tol.Effect != corev1.TaintEffectNoSchedule {
					t.Errorf("unexpected toleration entry: %+v", tol)
				}
				gotKeys = append(gotKeys, tol.Key)
			}
			if !slices.Equal(gotKeys, tc.wantKeys) {
				t.Errorf("toleration keys = %v, want %v", gotKeys, tc.wantKeys)
			}
		})
	}
}

func TestControllerTolerations_DiscoveredNonNvidiaGPUs(t *testing.T) {
	t.Parallel()
	deploymentYAML := func(name string, preExisting string) []byte {
		return []byte("apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: " + name + "\nspec:\n  template:\n    metadata:\n      labels:\n        app: ctrl\n    spec:\n" + preExisting + "      containers:\n      - name: manager\n        image: ctrl:v1\n")
	}
	noSchedTol := func(key string) corev1.Toleration {
		return corev1.Toleration{Key: key, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}
	}
	inv := &k8s.Inventory{
		LabelScheme: k8s.SchemeGeneric,
		PoolNames:   []string{"amd", "cpu", "intel", "nv", "restarting"},
		Pools: map[string]k8s.PoolCapacity{
			"amd":        {IsGPU: true, GPUResourceName: "amd.com/gpu", GPUsPerNode: 8},
			"cpu":        {IsGPU: false, GPUResourceName: "ignored.com/gpu", AllocatableCPUMilli: 16000},
			"intel":      {IsGPU: true, GPUResourceName: "gpu.intel.com/xe", GPUsPerNode: 4},
			"nv":         {IsGPU: true, GPUResourceName: "nvidia.com/gpu", GPUsPerNode: 8},
			"restarting": {IsGPU: true, GPUResourceName: "", GPUsPerNode: 0},
		},
	}

	k8sOrc := NewGKEOrchestrator()
	setTestMode(k8sOrc, orchestrator.TypeK8s)
	k8sOrc.client.Inventory = inv

	// Exact NoSchedule+Exists match is deduplicated.
	jsOut, err := k8sOrc.cleanJobSetManifests(deploymentYAML(jobSetControllerManagerName, "      tolerations:\n      - key: amd.com/gpu\n        operator: Exists\n        effect: NoSchedule\n"))
	if err != nil {
		t.Fatalf("cleanJobSetManifests() err = %v", err)
	}
	assertControllerTolerations(t, jsOut, []corev1.Toleration{
		noSchedTol("amd.com/gpu"),
		noSchedTol("nvidia.com/gpu"),
		noSchedTol(k8s.GKESystemTaintKey),
		noSchedTol("gpu.intel.com/xe"),
	})

	// Empty-effect Exists toleration covers all effects including NoSchedule, so it is deduplicated.
	allEffectsOut, err := k8sOrc.cleanJobSetManifests(deploymentYAML(jobSetControllerManagerName, "      tolerations:\n      - key: amd.com/gpu\n        operator: Exists\n"))
	if err != nil {
		t.Fatalf("cleanJobSetManifests(empty effect) err = %v", err)
	}
	assertControllerTolerations(t, allEffectsOut, []corev1.Toleration{
		{Key: "amd.com/gpu", Operator: corev1.TolerationOpExists},
		noSchedTol("nvidia.com/gpu"),
		noSchedTol(k8s.GKESystemTaintKey),
		noSchedTol("gpu.intel.com/xe"),
	})

	// NoExecute-only Exists toleration does NOT cover NoSchedule, so NoSchedule is still appended.
	noExecOut, err := k8sOrc.cleanJobSetManifests(deploymentYAML(jobSetControllerManagerName, "      tolerations:\n      - key: amd.com/gpu\n        operator: Exists\n        effect: NoExecute\n"))
	if err != nil {
		t.Fatalf("cleanJobSetManifests(NoExecute) err = %v", err)
	}
	assertControllerTolerations(t, noExecOut, []corev1.Toleration{
		{Key: "amd.com/gpu", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute},
		noSchedTol("nvidia.com/gpu"),
		noSchedTol(k8s.GKESystemTaintKey),
		noSchedTol("amd.com/gpu"),
		noSchedTol("gpu.intel.com/xe"),
	})

	// Equal+value toleration does NOT cover arbitrary taint values, so Exists+NoSchedule is still appended.
	equalOut, err := k8sOrc.cleanJobSetManifests(deploymentYAML(jobSetControllerManagerName, "      tolerations:\n      - key: amd.com/gpu\n        operator: Equal\n        value: \"true\"\n        effect: NoSchedule\n"))
	if err != nil {
		t.Fatalf("cleanJobSetManifests(Equal) err = %v", err)
	}
	assertControllerTolerations(t, equalOut, []corev1.Toleration{
		{Key: "amd.com/gpu", Operator: corev1.TolerationOpEqual, Value: "true", Effect: corev1.TaintEffectNoSchedule},
		noSchedTol("nvidia.com/gpu"),
		noSchedTol(k8s.GKESystemTaintKey),
		noSchedTol("amd.com/gpu"),
		noSchedTol("gpu.intel.com/xe"),
	})

	// Kueue controller injects the same sorted non-NVIDIA keys.
	kueueOut, err := k8sOrc.cleanAndProcessManifests(deploymentYAML("kueue-controller-manager", ""), k8sOrc.injectKueueControllerTolerations)
	if err != nil {
		t.Fatalf("cleanAndProcessManifests(kueue) err = %v", err)
	}
	assertControllerTolerations(t, kueueOut, []corev1.Toleration{
		noSchedTol("nvidia.com/gpu"),
		noSchedTol(k8s.GKESystemTaintKey),
		noSchedTol("amd.com/gpu"),
		noSchedTol("gpu.intel.com/xe"),
	})

	// Non-nil inventory with only CPU and NVIDIA pools adds no extra tolerations beyond the default 2.
	nvOnlyOrc := NewGKEOrchestrator()
	setTestMode(nvOnlyOrc, orchestrator.TypeK8s)
	nvOnlyOrc.client.Inventory = &k8s.Inventory{
		LabelScheme: k8s.SchemeGeneric,
		PoolNames:   []string{"cpu", "nv"},
		Pools: map[string]k8s.PoolCapacity{
			"cpu": {MachineType: "n2-standard-32", AllocatableCPUMilli: 31000},
			"nv":  {IsGPU: true, GPUResourceName: "nvidia.com/gpu", GPUsPerNode: 8},
		},
	}
	nvOnlyOut, err := nvOnlyOrc.cleanJobSetManifests(deploymentYAML(jobSetControllerManagerName, ""))
	if err != nil {
		t.Fatalf("cleanJobSetManifests(CPU+NVIDIA only) err = %v", err)
	}
	assertControllerTolerations(t, nvOnlyOut, []corev1.Toleration{
		noSchedTol("nvidia.com/gpu"),
		noSchedTol(k8s.GKESystemTaintKey),
	})

	// Nil inventory (GKE mode) keeps the exact default 2 tolerations.
	gkeOrc := NewGKEOrchestrator()
	gkeOut, err := gkeOrc.cleanJobSetManifests(deploymentYAML(jobSetControllerManagerName, ""))
	if err != nil {
		t.Fatalf("cleanJobSetManifests(GKE) err = %v", err)
	}
	assertControllerTolerations(t, gkeOut, []corev1.Toleration{
		noSchedTol("nvidia.com/gpu"),
		noSchedTol(k8s.GKESystemTaintKey),
	})
}

func assertControllerTolerations(t *testing.T, manifest []byte, want []corev1.Toleration) {
	t.Helper()
	var dep struct {
		Spec struct {
			Template struct {
				Spec struct {
					Tolerations []corev1.Toleration `json:"tolerations"`
				} `json:"spec"`
			} `json:"template"`
		} `json:"spec"`
	}
	doc := strings.Split(strings.TrimSpace(string(manifest)), "\n---")[0]
	if err := k8syaml.Unmarshal([]byte(doc), &dep); err != nil {
		t.Fatalf("unmarshal controller Deployment: %v\n%s", err, doc)
	}
	if !slices.Equal(dep.Spec.Template.Spec.Tolerations, want) {
		t.Errorf("controller tolerations = %+v, want %+v", dep.Spec.Template.Spec.Tolerations, want)
	}
}

type e2eGPUManifestCase struct {
	name          string
	inv           *k8s.Inventory
	computeType   string
	wantResKey    corev1.ResourceName
	wantResQty    string
	wantNodeSel   map[string]string
	wantTolerated []string
	forbidSubstrs []string
}

func TestK8sGPUWorkflow_EndToEndManifestGeneration(t *testing.T) {
	t.Parallel()
	cases := []e2eGPUManifestCase{
		{
			name: "amd_mi300x_generic_cluster",
			inv: &k8s.Inventory{
				LabelScheme: k8s.SchemeGeneric,
				PoolNames:   []string{"amd"},
				Pools: map[string]k8s.PoolCapacity{
					"amd": {
						MachineType:        "mi300x-bm",
						IsGPU:              true,
						GPUType:            "AMD_INSTINCT_MI300X",
						GPUResourceName:    "amd.com/gpu",
						InstanceTypeLabel:  "mi300x-bm",
						GPUProductLabelKey: k8s.AMDGPUProductLabel,
						GPUProductLabel:    "AMD_INSTINCT_MI300X",
						GPUsPerNode:        8,
						ReadyNodes:         2,
					},
				},
			},
			computeType:   "AMD_INSTINCT_MI300X",
			wantResKey:    "amd.com/gpu",
			wantResQty:    "8",
			wantNodeSel:   map[string]string{k8s.InstanceTypeLabel: "mi300x-bm", k8s.AMDGPUProductLabel: "AMD_INSTINCT_MI300X"},
			wantTolerated: []string{"amd.com/gpu"},
			forbidSubstrs: []string{"nvidia.com/gpu"},
		},
		{
			name: "nvidia_mig_generic_cluster",
			inv: &k8s.Inventory{
				LabelScheme: k8s.SchemeGeneric,
				PoolNames:   []string{"mig"},
				Pools: map[string]k8s.PoolCapacity{
					"mig": {
						MachineType:        "a3-highgpu-8g",
						IsGPU:              true,
						GPUType:            "NVIDIA-H100-80GB-HBM3",
						GPUResourceName:    "nvidia.com/mig-1g.10gb",
						InstanceTypeLabel:  "a3-highgpu-8g",
						GPUProductLabelKey: k8s.NvidiaGPUProductLabel,
						GPUProductLabel:    "NVIDIA-H100-80GB-HBM3",
						GPUsPerNode:        4,
						ReadyNodes:         2,
					},
				},
			},
			computeType:   "nvidia.com/mig-1g.10gb",
			wantResKey:    "nvidia.com/mig-1g.10gb",
			wantResQty:    "4",
			wantNodeSel:   map[string]string{k8s.InstanceTypeLabel: "a3-highgpu-8g", k8s.NvidiaGPUProductLabel: "NVIDIA-H100-80GB-HBM3"},
			wantTolerated: []string{"nvidia.com/mig-1g.10gb", "nvidia.com/gpu"},
		},
		{
			name:          "explicit_mode_uppercase_amd_resource",
			inv:           &k8s.Inventory{LabelScheme: k8s.SchemeGeneric, ExplicitMode: true},
			computeType:   "AMD.COM/GPU",
			wantResKey:    "amd.com/gpu",
			wantResQty:    "1",
			wantTolerated: []string{"amd.com/gpu"},
			forbidSubstrs: []string{"nvidia.com/gpu"},
		},
		{
			name:          "explicit_mode_uppercase_intel_resource",
			inv:           &k8s.Inventory{LabelScheme: k8s.SchemeGeneric, ExplicitMode: true},
			computeType:   "GPU.INTEL.COM/XE",
			wantResKey:    "gpu.intel.com/xe",
			wantResQty:    "1",
			wantTolerated: []string{"gpu.intel.com/xe"},
			forbidSubstrs: []string{"nvidia.com/gpu"},
		},
		{
			name:          "explicit_mode_intel_metadata_key_never_emits_nvidia_gpu",
			inv:           &k8s.Inventory{LabelScheme: k8s.SchemeGeneric, ExplicitMode: true},
			computeType:   "GPU.INTEL.COM/MILLICORES",
			forbidSubstrs: []string{"nvidia.com/gpu"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orc := newTestGKEOrchestrator(nil)
			setTestMode(orc, orchestrator.TypeK8s)
			orc.client.Namespace = "default"
			orc.client.Addons = k8s.AddonPlan{Resolved: true, JobSetEnabled: true}
			orc.client.Inventory = tc.inv

			job := orchestrator.JobDefinition{
				WorkloadName:              "e2e-gpu-job",
				ComputeType:               tc.computeType,
				CommandToRun:              "python train.py",
				NumSlices:                 1,
				ImagePullSecretsSpecified: true,
			}
			prof, isDyn, isStat, err := orc.client.ResolveK8sHardwareRequirements(&job)
			if err != nil {
				t.Fatalf("resolveK8sHardwareRequirements() err = %v", err)
			}
			opts, err := orc.PrepareManifestOptions(job, "registry.local/app:v1", prof, isDyn, isStat)
			if err != nil {
				t.Fatalf("PrepareManifestOptions() err = %v", err)
			}
			manifest, err := orc.GenerateGKEManifest(opts, prof)
			if err != nil {
				t.Fatalf("GenerateGKEManifest() err = %v", err)
			}
			assertJobSetGPUPodSpec(t, manifest, tc)
		})
	}
}

func assertJobSetGPUPodSpec(t *testing.T, manifest string, tc e2eGPUManifestCase) {
	t.Helper()
	for _, f := range tc.forbidSubstrs {
		if strings.Contains(manifest, f) {
			t.Errorf("manifest unexpectedly contains %q:\n%s", f, manifest)
		}
	}
	var js struct {
		Spec struct {
			ReplicatedJobs []struct {
				Template struct {
					Spec struct {
						Template struct {
							Spec corev1.PodSpec `json:"spec"`
						} `json:"template"`
					} `json:"spec"`
				} `json:"template"`
			} `json:"replicatedJobs"`
		} `json:"spec"`
	}
	if err := k8syaml.Unmarshal([]byte(manifest), &js); err != nil {
		t.Fatalf("unmarshal JobSet: %v\n%s", err, manifest)
	}
	if len(js.Spec.ReplicatedJobs) != 1 || len(js.Spec.ReplicatedJobs[0].Template.Spec.Template.Spec.Containers) != 1 {
		t.Fatalf("unexpected JobSet structure: %+v", js)
	}
	podSpec := js.Spec.ReplicatedJobs[0].Template.Spec.Template.Spec
	assertJobSetGPULimits(t, podSpec.Containers[0].Resources.Limits, tc.wantResKey, tc.wantResQty)
	if !maps.Equal(podSpec.NodeSelector, tc.wantNodeSel) {
		t.Errorf("nodeSelector = %v, want %v", podSpec.NodeSelector, tc.wantNodeSel)
	}
	var gotTolKeys []string
	for _, tol := range podSpec.Tolerations {
		if tol.Operator != corev1.TolerationOpExists || tol.Effect != corev1.TaintEffectNoSchedule {
			t.Errorf("unexpected toleration: %+v", tol)
		}
		gotTolKeys = append(gotTolKeys, tol.Key)
	}
	if !slices.Equal(gotTolKeys, tc.wantTolerated) {
		t.Errorf("tolerations = %v, want %v", gotTolKeys, tc.wantTolerated)
	}
}

func assertJobSetGPULimits(t *testing.T, limits corev1.ResourceList, wantKey corev1.ResourceName, wantQty string) {
	t.Helper()
	if wantKey == "" {
		if len(limits) != 0 {
			t.Errorf("limits = %v, want empty", limits)
		}
		return
	}
	gotLimit := limits[wantKey]
	if len(limits) != 1 || gotLimit.String() != wantQty {
		t.Errorf("limits = %v, want single entry %s=%s", limits, wantKey, wantQty)
	}
}

func TestPrepareManifestOptions_K8sTPUClassificationConsistency(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		job     orchestrator.JobDefinition
		profile k8s.JobProfile
	}{
		{
			name: "zero_profile_v6e_computetype",
			job: orchestrator.JobDefinition{
				WorkloadName: "tpu-zero-prof", ComputeType: "v6e-4", MachineType: "bm-host", Topology: "2x2",
				GKEScheduler: "gke.io/topology-aware-auto", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ImagePullSecretsSpecified: true,
			},
			profile: k8s.JobProfile{},
		},
		{
			name: "tpu_pool_without_profile_istpu",
			job: orchestrator.JobDefinition{
				WorkloadName: "tpu-pool-only", ComputeType: "tpu-custom-a", MachineType: "bm-host", Topology: "2x2",
				GKEScheduler: "gke.io/topology-aware-auto", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ImagePullSecretsSpecified: true,
			},
			profile: k8s.JobProfile{CapacityCount: 4, K8sPool: &k8s.PoolCapacity{IsTPU: true, MachineType: "bm-host", TPUType: "tpu-custom-a"}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orc := newTestGKEOrchestrator(nil)
			setTestMode(orc, orchestrator.TypeK8s)
			orc.client.Namespace = "default"
			orc.client.Inventory = &k8s.Inventory{LabelScheme: k8s.SchemeTPUSlice, TPUSliceAPIPresent: true}
			opts, err := orc.PrepareManifestOptions(tc.job, "registry.local/app:v1", tc.profile, false, false)
			if err != nil {
				t.Fatalf("PrepareManifestOptions() err = %v", err)
			}
			if !opts.DynamicTPUSlice {
				t.Errorf("DynamicTPUSlice = false, want true")
			}
			if opts.SchedulingGates != "" {
				t.Errorf("SchedulingGates = %q, want empty for TPU job", opts.SchedulingGates)
			}
			if !strings.Contains(opts.Tolerations, "google.com/tpu") {
				t.Errorf("Tolerations = %q, want google.com/tpu", opts.Tolerations)
			}
		})
	}
}

func TestK8sGPUCaseConsistency_CustomVendorResource(t *testing.T) {
	t.Parallel()
	orc := newTestGKEOrchestrator(nil)
	setTestMode(orc, orchestrator.TypeK8s)
	orc.client.Inventory = &k8s.Inventory{
		LabelScheme: k8s.SchemeGeneric,
		PoolNames:   []string{"amd-upper", "custom", "gke-sys", "nv-upper"},
		Pools: map[string]k8s.PoolCapacity{
			"amd-upper": {IsGPU: true, GPUResourceName: "AMD.COM/GPU", GPUsPerNode: 8},
			"custom":    {IsGPU: true, GPUResourceName: "vendor.example.com/CustomGPU", GPUsPerNode: 4},
			"gke-sys":   {IsGPU: true, GPUResourceName: strings.ToUpper(k8s.GKESystemTaintKey), GPUsPerNode: 1},
			"nv-upper":  {IsGPU: true, GPUResourceName: "NVIDIA.COM/GPU", GPUsPerNode: 8},
		},
	}

	gotCtrl := orc.discoveredControllerGPUResources()
	wantCtrl := []string{"amd.com/gpu", "vendor.example.com/CustomGPU"}
	if !slices.Equal(gotCtrl, wantCtrl) {
		t.Errorf("discoveredControllerGPUResources() = %v, want %v", gotCtrl, wantCtrl)
	}

	gotRes := orc.resolveGPUResourceName("custom", "custom", k8s.JobProfile{GPUResourceName: "vendor.example.com/CustomGPU"})
	gotTols := k8s.K8sGPUTolerations(gotRes)
	wantTols := []corev1.Toleration{{Key: "vendor.example.com/CustomGPU", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}}
	if !slices.Equal(gotTols, wantTols) {
		t.Errorf("k8sGPUTolerations(%q) = %+v, want %+v", gotRes, gotTols, wantTols)
	}
}

func TestDefaultKubeClient_ListResourcesFieldSelectorAndLazySync(t *testing.T) {
	setupMockMachineConfig(t)
	var gotGVR schema.GroupVersionResource
	var gotNS, gotLabelSelector, gotFieldSelector string
	dyn := &k8stest.VersionTrackingDynamicClient{
		ListByGVR: func(gvr schema.GroupVersionResource, ns string, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
			gotGVR, gotNS, gotLabelSelector, gotFieldSelector = gvr, ns, opts.LabelSelector, opts.FieldSelector
			return &unstructured.UnstructuredList{
				Items: []unstructured.Unstructured{makeDockerConfigSecret("dyn-sec", "registry.local")},
			}, nil
		},
	}

	if kc := (newTestOrchestrator("")).client.UsableKubeClient(); kc != nil {
		t.Fatalf("expected usableKubeClient()=nil when no client, dynamic client, or context is set, got %T", kc)
	}

	orc := newCachedTestOrchestrator()
	orc.client.KubeClient = &k8s.DefaultKubeClient{}
	orc.client.DynClient = dyn
	orc.client.Namespace = "lazy-ns"

	kc := orc.client.UsableKubeClient()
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
	}, "registry.local/app:v1", k8s.JobProfile{IsCPUMachine: true, CapacityCount: 4}, false, false)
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

func parseRenderedJobSet(t *testing.T, manifest string) k8s.JobSetValidationSpec {
	t.Helper()
	var js k8s.JobSetValidationSpec
	if err := k8syaml.Unmarshal([]byte(manifest), &js); err != nil {
		t.Fatalf("unmarshal rendered JobSet: %v\n%s", err, manifest)
	}
	if len(js.Spec.ReplicatedJobs) == 0 {
		t.Fatalf("rendered JobSet missing replicatedJobs:\n%s", manifest)
	}
	return js
}

func makeTPUSlicePipelineOrchestrator(tpuType, machineType string) (*GKEOrchestrator, *k8stest.MockExecutor) {
	mockExec := k8stest.NewMockExecutor(nil)
	orc := newTestGKEOrchestrator(mockExec)
	setTestMode(orc, orchestrator.TypeK8s)
	orc.client.Namespace = "ml-ns"
	orc.client.KubeContext = "tpu-slice-ctx"
	orc.client.Addons = k8s.AddonPlan{Resolved: true, JobSetEnabled: true, KueueEnabled: false}
	orc.client.Inventory = &k8s.Inventory{
		LabelScheme:        k8s.SchemeTPUSlice,
		TPUSliceAPIPresent: true,
		PoolNames:          []string{"tpu-pool"},
		Pools: map[string]k8s.PoolCapacity{
			"tpu-pool": {
				MachineType:         machineType,
				IsTPU:               true,
				TPUType:             tpuType,
				TPUsPerNode:         4,
				AllocatableCPUMilli: 240000,
				MemMiBPerNode:       1024 * 1024,
				ReadyNodes:          4,
				Topologies:          []string{"2x2x1", "2x2x2"},
			},
		},
		TPU: &k8s.TPUInventory{
			TPUType:            tpuType,
			MachineType:        machineType,
			ChipsPerNode:       4,
			Topology:           "2x2x2",
			NodesPerSlice:      2,
			DefaultSliceName:   "other-team-2x2x2",
			Topologies:         []string{"2x2x1", "2x2x2"},
			HasPartitionLabels: true,
		},
		Slices: []k8s.SliceInfo{
			{Name: "other-team-2x2x2", TPUType: tpuType, MachineType: machineType, Topology: "2x2x2", Ready: true, State: "READY", NodesPerSlice: 2, ChipsPerNode: 4},
			{Name: "node-only-slice", TPUType: tpuType, MachineType: machineType, Topology: "", Ready: true, State: "READY", NodesPerSlice: 2, ChipsPerNode: 4},
			{Name: "terminating-slice", TPUType: tpuType, MachineType: machineType, Topology: "2x2x1", Ready: false, Terminating: true, State: "Terminating", NodesPerSlice: 1, ChipsPerNode: 4},
		},
	}
	return orc, mockExec
}

func renderTPUSliceJobSetForTest(t *testing.T, orc *GKEOrchestrator, job *orchestrator.JobDefinition) k8s.JobSetValidationSpec {
	t.Helper()
	profile, isDyn, isStatic, err := orc.resolveHardwareRequirements(job)
	if err != nil {
		t.Fatalf("resolveHardwareRequirements() err = %v", err)
	}
	opts, err := orc.PrepareManifestOptions(*job, "registry.local/jax:v1", profile, isDyn, isStatic)
	if err != nil {
		t.Fatalf("PrepareManifestOptions() err = %v", err)
	}
	manifest, err := orc.GenerateGKEManifest(opts, profile)
	if err != nil {
		t.Fatalf("GenerateGKEManifest() err = %v", err)
	}
	return parseRenderedJobSet(t, manifest)
}

func mustMarshalEventList(t *testing.T, events ...corev1.Event) string {
	t.Helper()
	b, err := json.Marshal(corev1.EventList{Items: events})
	if err != nil {
		t.Fatalf("marshal EventList: %v", err)
	}
	return string(b)
}

func assertDynamicPodTPUSliceContract(t *testing.T, podTmpl corev1.PodTemplateSpec, wantType, wantTopo string) {
	t.Helper()
	if podTmpl.Labels[k8s.TPUSliceTypeLabel] != wantType || podTmpl.Labels[k8s.TPUSliceTopologyLabel] != wantTopo {
		t.Errorf("pod labels = %v, want type=%s topology=%s", podTmpl.Labels, wantType, wantTopo)
	}
	for _, forbid := range []string{k8s.TPUSliceNameLabel, k8s.TPUSlicePrefixLabel} {
		if _, found := podTmpl.Labels[forbid]; found {
			t.Errorf("dynamic JobSet pod must never set %s: %v", forbid, podTmpl.Labels)
		}
	}
	if podTmpl.Spec.SchedulerName != k8s.TPUSliceSchedulerName {
		t.Errorf("pod schedulerName = %q, want %q", podTmpl.Spec.SchedulerName, k8s.TPUSliceSchedulerName)
	}
	if _, hasSel := podTmpl.Spec.NodeSelector[k8s.TPUSliceNameLabel]; hasSel {
		t.Errorf("fresh dynamic slice must omit nodeSelector[%s]: %v", k8s.TPUSliceNameLabel, podTmpl.Spec.NodeSelector)
	}
	if len(podTmpl.Spec.Containers[0].Ports) != 1 || podTmpl.Spec.Containers[0].Ports[0].ContainerPort != 8471 {
		t.Errorf("TPU container ports = %+v, want containerPort 8471", podTmpl.Spec.Containers[0].Ports)
	}
}

func TestTPUSlice_FreshSubsliceUsesJobSetPrefixAndSliceScheduler(t *testing.T) {
	orc, mockExec := makeTPUSlicePipelineOrchestrator("tpu7x", "tpu7x-standard-4t")
	job := orchestrator.JobDefinition{
		WorkloadName:   "fresh-subslice",
		ComputeType:    "tpu7x",
		Topology:       "2x2x1",
		NumSlices:      1,
		CommandToRun:   "python3 train.py",
		NodeConstraint: map[string]string{"topology.kubernetes.io/zone": "zone-a"},
	}
	js := renderTPUSliceJobSetForTest(t, orc, &job)
	if job.NodesPerSlice != 1 {
		t.Fatalf("NodesPerSlice = %d, want 1 for 2x2x1", job.NodesPerSlice)
	}
	assertZeroGCloudOrKueueSlicingCalls(t, mockExec.Calls)

	if js.Labels[k8s.TPUSlicePrefixLabel] != "fresh-subslice" {
		t.Errorf("JobSet metadata.labels[%s] = %q, want fresh-subslice", k8s.TPUSlicePrefixLabel, js.Labels[k8s.TPUSlicePrefixLabel])
	}
	if _, hasExcl := js.Annotations["alpha.jobset.sigs.k8s.io/exclusive-topology"]; hasExcl {
		t.Errorf("dynamic tpu-slice JobSet must omit exclusive-topology annotation: %v", js.Annotations)
	}
	podTmpl := js.Spec.ReplicatedJobs[0].Template.Spec.Template
	assertDynamicPodTPUSliceContract(t, podTmpl, "tpu7x", "2x2x1")
	for _, forbid := range []string{k8s.TPUNumSlicesAnnotation, k8s.TPUSliceGroupNameAnnotation} {
		if _, found := podTmpl.Annotations[forbid]; found {
			t.Errorf("single-slice dynamic JobSet must omit gang annotation %s: %v", forbid, podTmpl.Annotations)
		}
	}
	if podTmpl.Spec.NodeSelector["topology.kubernetes.io/zone"] != "zone-a" {
		t.Errorf("ordinary --node-constraint must be preserved: %v", podTmpl.Spec.NodeSelector)
	}
}

func TestTPUSlice_PrefixLengthGuardAndCustomSchedulerOverride(t *testing.T) {
	orc, _ := makeTPUSlicePipelineOrchestrator("tpu7x", "tpu7x-standard-4t")
	exact := strings.Repeat("a", k8s.MaxTPUSlicePrefixLen)
	if got, err := orc.client.BuildTPUSliceWorkloadLabels(orchestrator.JobDefinition{WorkloadName: exact}, true); err != nil || !strings.Contains(got, exact) {
		t.Fatalf("buildTPUSliceWorkloadLabels(35 chars) = (%q, %v), want valid prefix", got, err)
	}
	tooLong := strings.Repeat("a", k8s.MaxTPUSlicePrefixLen+1)
	if _, err := orc.client.BuildTPUSliceWorkloadLabels(orchestrator.JobDefinition{WorkloadName: tooLong}, true); err == nil || !strings.Contains(err.Error(), "35-character limit") {
		t.Fatalf("buildTPUSliceWorkloadLabels(36 chars) err = %v, want 35-character limit error", err)
	}

	job := orchestrator.JobDefinition{
		WorkloadName: "custom-sched",
		ComputeType:  "tpu7x",
		Topology:     "2x2x1",
		NumSlices:    1,
		GKEScheduler: "my-scheduler",
		CommandToRun: "python3 train.py",
	}
	js := renderTPUSliceJobSetForTest(t, orc, &job)
	if got := js.Spec.ReplicatedJobs[0].Template.Spec.Template.Spec.SchedulerName; got != "my-scheduler" {
		t.Errorf("explicit --gke-scheduler = %q, want my-scheduler", got)
	}
}

func TestTPUSlice_ParallelContainersDeclaresTPUCommPortOnce(t *testing.T) {
	orc, _ := makeTPUSlicePipelineOrchestrator("tpu7x", "tpu7x-standard-4t")
	job := orchestrator.JobDefinition{
		WorkloadName: "parallel-tpu7x",
		ComputeType:  "tpu7x",
		Topology:     "2x2x2",
		NumSlices:    1,
		CommandToRun: "python3 train.py",
	}
	profile, isDyn, isStatic, err := orc.resolveHardwareRequirements(&job)
	if err != nil {
		t.Fatalf("resolveHardwareRequirements() err = %v", err)
	}
	opts, err := orc.PrepareManifestOptions(job, "registry.local/jax:v1", profile, isDyn, isStatic)
	if err != nil {
		t.Fatalf("PrepareManifestOptions() err = %v", err)
	}
	opts.ParallelContainers = 2
	manifest, err := orc.GenerateGKEManifest(opts, profile)
	if err != nil {
		t.Fatalf("GenerateGKEManifest() err = %v", err)
	}
	js := parseRenderedJobSet(t, manifest)
	containers := js.Spec.ReplicatedJobs[0].Template.Spec.Template.Spec.Containers
	if len(containers) != 2 {
		t.Fatalf("len(containers) = %d, want 2 when ParallelContainers=2", len(containers))
	}
	if len(containers[0].Ports) != 1 || containers[0].Ports[0].ContainerPort != 8471 || containers[0].Ports[0].Name != "tpu-comm" {
		t.Errorf("container[0] ports = %+v, want single port 8471 (tpu-comm)", containers[0].Ports)
	}
	if len(containers[1].Ports) != 0 {
		t.Errorf("container[1] must not duplicate port 8471 / tpu-comm, got %+v", containers[1].Ports)
	}
}

func TestTPUSlice_MissingTopologyErrorsSingleAndMultiGen(t *testing.T) {
	t.Run("single_gen_suggests_ready_slice_and_shapes", func(t *testing.T) {
		orc, mockExec := makeTPUSlicePipelineOrchestrator("tpu7x", "tpu7x-standard-4t")
		job := orchestrator.JobDefinition{WorkloadName: "no-topo-job", ComputeType: "tpu7x", NumSlices: 1}
		_, _, _, err := orc.resolveHardwareRequirements(&job)
		if err == nil {
			t.Fatalf("resolveHardwareRequirements() = nil, want --topology required error")
		}
		for _, want := range []string{
			"--topology is required to provision a new slice",
			"Cluster has tpu7x nodes with 4 chips each",
			"shapes present: 2x2x1, 2x2x2",
			"--node-constraint " + k8s.TPUSliceNameLabel + "=other-team-2x2x2",
		} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error = %q, want substring %q", err.Error(), want)
			}
		}
		if len(mockExec.Calls) != 0 {
			t.Errorf("expected zero cluster calls, got %v", mockExec.Calls)
		}
	})

	t.Run("multi_gen_scopes_chips_shapes_and_slice_to_requested_type", func(t *testing.T) {
		orc, _ := makeTPUSlicePipelineOrchestrator("v6e", "ct6e-standard-8t")
		orc.client.Inventory.Pools["tpu-pool"] = k8s.PoolCapacity{
			MachineType: "ct6e-standard-8t", IsTPU: true, TPUType: "v6e", TPUsPerNode: 8, ReadyNodes: 4, Topologies: []string{"2x4"},
		}
		orc.client.Inventory.Pools["tpu7x-pool"] = k8s.PoolCapacity{
			MachineType: "tpu7x-standard-4t", IsTPU: true, TPUType: "tpu7x", TPUsPerNode: 4, ReadyNodes: 2, Topologies: []string{"2x2x1"},
		}
		orc.client.Inventory.PoolNames = []string{"tpu-pool", "tpu7x-pool"}
		orc.client.Inventory.TPU = &k8s.TPUInventory{TPUType: "v6e", MachineType: "ct6e-standard-8t", ChipsPerNode: 8, Topologies: []string{"2x4"}}
		orc.client.Inventory.Slices = []k8s.SliceInfo{
			{Name: "v6e-ready-slice", TPUType: "v6e", MachineType: "ct6e-standard-8t", Topology: "2x4", Ready: true, NodesPerSlice: 1, ChipsPerNode: 8},
		}

		job := orchestrator.JobDefinition{WorkloadName: "tpu7x-no-topo", ComputeType: "tpu7x", NumSlices: 1}
		_, _, _, err := orc.resolveHardwareRequirements(&job)
		if err == nil {
			t.Fatalf("resolveHardwareRequirements() = nil, want --topology error")
		}
		for _, want := range []string{"Cluster has tpu7x nodes with 4 chips each", "shapes present: 2x2x1", "--node-constraint " + k8s.TPUSliceNameLabel + "=<slice-name>"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("multi-gen error = %q, want %q", err.Error(), want)
			}
		}
		if strings.Contains(err.Error(), "v6e-ready-slice") {
			t.Errorf("multi-gen error must not suggest incompatible v6e slice: %q", err.Error())
		}
	})

	t.Run("static_reuse_with_underivable_topology_does_not_tell_user_to_pass_slice_constraint", func(t *testing.T) {
		orc, _ := makeTPUSlicePipelineOrchestrator("tpu-custom", "bm-tpu-custom")
		orc.client.Inventory.Pools["tpu-pool"] = k8s.PoolCapacity{MachineType: "bm-tpu-custom", IsTPU: true, TPUType: "tpu-custom", TPUsPerNode: 2, ReadyNodes: 2}
		orc.client.Inventory.Slices = []k8s.SliceInfo{
			{Name: "empty-topo-slice", TPUType: "tpu-custom", MachineType: "bm-tpu-custom", Topology: "", Ready: true, NodesPerSlice: 0, ChipsPerNode: 2},
		}
		job := orchestrator.JobDefinition{
			WorkloadName:   "static-empty-topo",
			ComputeType:    "bm-tpu-custom",
			NumSlices:      1,
			NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "empty-topo-slice"},
		}
		_, _, _, err := orc.resolveHardwareRequirements(&job)
		if err == nil || !strings.Contains(err.Error(), "--topology is required for TPU machine type") {
			t.Fatalf("static reuse with empty topology err = %v, want standard --topology error", err)
		}
		if strings.Contains(err.Error(), "To reuse an existing slice") {
			t.Errorf("static reuse error must not tell user to pass --node-constraint again: %q", err.Error())
		}
	})
}

func TestTPUSlice_ShorthandPreservedOnSchemeTPUSliceWithJobSet(t *testing.T) {
	orc, _ := makeTPUSlicePipelineOrchestrator("v6e", "ct6e-standard-4t")
	orc.client.Inventory.TPU.Topologies = []string{"2x2", "2x4"}
	orc.client.Inventory.Pools["tpu-pool"] = k8s.PoolCapacity{
		MachineType:         "ct6e-standard-4t",
		IsTPU:               true,
		TPUType:             "v6e",
		TPUsPerNode:         4,
		AllocatableCPUMilli: 120000,
		MemMiBPerNode:       512 * 1024,
		ReadyNodes:          4,
		Topologies:          []string{"2x2", "2x4"},
	}
	job := orchestrator.JobDefinition{
		WorkloadName: "v6e-shorthand",
		ComputeType:  "v6e-8",
		NumSlices:    1,
		CommandToRun: "python3 train.py",
	}
	js := renderTPUSliceJobSetForTest(t, orc, &job)
	if job.Topology != "2x4" || job.NodesPerSlice != 2 {
		t.Fatalf("v6e-8 resolved (topology=%q, nodes=%d), want (2x4, 2)", job.Topology, job.NodesPerSlice)
	}
	if js.Labels[k8s.TPUSlicePrefixLabel] != "v6e-shorthand" {
		t.Errorf("JobSet metadata.labels = %v, want %s=v6e-shorthand", js.Labels, k8s.TPUSlicePrefixLabel)
	}
	podTmpl := js.Spec.ReplicatedJobs[0].Template.Spec.Template
	if podTmpl.Labels[k8s.TPUSliceTopologyLabel] != "2x4" || podTmpl.Labels[k8s.TPUSliceTypeLabel] != "v6e" {
		t.Errorf("v6e-8 pod labels = %v, want type=v6e topology=2x4", podTmpl.Labels)
	}
	if podTmpl.Spec.SchedulerName != k8s.TPUSliceSchedulerName {
		t.Errorf("v6e-8 schedulerName = %q, want %q", podTmpl.Spec.SchedulerName, k8s.TPUSliceSchedulerName)
	}
}

func TestTPUSlice_StaticReuseSingleSlice(t *testing.T) {
	orc, _ := makeTPUSlicePipelineOrchestrator("tpu7x", "tpu7x-standard-4t")
	reuseJob := orchestrator.JobDefinition{
		WorkloadName:   "reuse-job",
		NumSlices:      1,
		CommandToRun:   "python3 train.py",
		NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "other-team-2x2x2"},
	}
	js := renderTPUSliceJobSetForTest(t, orc, &reuseJob)
	if reuseJob.Topology != "2x2x2" || reuseJob.NodesPerSlice != 2 {
		t.Fatalf("reuse resolved (topology=%q, nodes=%d), want (2x2x2, 2)", reuseJob.Topology, reuseJob.NodesPerSlice)
	}
	if _, hasPrefix := js.Labels[k8s.TPUSlicePrefixLabel]; hasPrefix {
		t.Errorf("static reuse must omit JobSet label %s: %v", k8s.TPUSlicePrefixLabel, js.Labels)
	}
	if got := js.Annotations["alpha.jobset.sigs.k8s.io/exclusive-topology"]; got != k8s.TPUSliceNameLabel {
		t.Errorf("multi-host static reuse exclusive-topology = %q, want %q", got, k8s.TPUSliceNameLabel)
	}
	podTmpl := js.Spec.ReplicatedJobs[0].Template.Spec.Template
	if podTmpl.Spec.NodeSelector[k8s.TPUSliceNameLabel] != "other-team-2x2x2" || podTmpl.Spec.SchedulerName != "" {
		t.Errorf("static reuse nodeSelector=%v scheduler=%q, want pin + default scheduler", podTmpl.Spec.NodeSelector, podTmpl.Spec.SchedulerName)
	}
	if podTmpl.Labels[k8s.TPUSliceTypeLabel] != "tpu7x" || podTmpl.Labels[k8s.TPUSliceTopologyLabel] != "2x2x2" {
		t.Errorf("static reuse pod labels = %v, want type=tpu7x topology=2x2x2", podTmpl.Labels)
	}
	if _, hasName := podTmpl.Labels[k8s.TPUSliceNameLabel]; hasName {
		t.Errorf("static reuse pod labels must omit %s: %v", k8s.TPUSliceNameLabel, podTmpl.Labels)
	}

	nodeOnlyJob := orchestrator.JobDefinition{
		WorkloadName:   "node-only-reuse",
		NumSlices:      1,
		NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "node-only-slice"},
	}
	if _, _, _, err := orc.resolveHardwareRequirements(&nodeOnlyJob); err != nil {
		t.Fatalf("node-only reuse err = %v", err)
	}
	if nodeOnlyJob.Topology != "2x2x2" || nodeOnlyJob.NodesPerSlice != 2 {
		t.Errorf("node-only reuse resolved (topology=%q, nodes=%d), want (2x2x2, 2)", nodeOnlyJob.Topology, nodeOnlyJob.NodesPerSlice)
	}
}

func TestTPUSlice_StaticReuseMultiSliceCustomType(t *testing.T) {
	orc, _ := makeTPUSlicePipelineOrchestrator("tpu-custom", "bm-host")
	orc.client.Inventory.ExplicitMode = true
	orc.client.Inventory.Pools = nil
	orc.client.Inventory.PoolNames = nil
	orc.client.Inventory.TPU = nil
	orc.client.Inventory.Slices = []k8s.SliceInfo{
		{Name: "slice-a", TPUType: "tpu-custom", MachineType: "bm-host", Topology: "2x2x2", Ready: true, NodesPerSlice: 2, ChipsPerNode: 4},
		{Name: "slice-b", TPUType: "tpu-custom", MachineType: "bm-host", Topology: "2x2x2", Ready: true, NodesPerSlice: 2, ChipsPerNode: 4},
	}
	job := orchestrator.JobDefinition{
		WorkloadName:   "multi-static-bm",
		ComputeType:    "bm-host",
		Topology:       "2x2x2",
		NumSlices:      2,
		CommandToRun:   "python3 train.py",
		NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "slice-a|slice-b"},
	}
	js := renderTPUSliceJobSetForTest(t, orc, &job)
	if _, hasPrefix := js.Labels[k8s.TPUSlicePrefixLabel]; hasPrefix {
		t.Errorf("multi-slice static reuse must omit %s: %v", k8s.TPUSlicePrefixLabel, js.Labels)
	}
	if got := js.Annotations["alpha.jobset.sigs.k8s.io/exclusive-topology"]; got != k8s.TPUSliceNameLabel {
		t.Errorf("multi-slice static exclusive-topology = %q, want %q", got, k8s.TPUSliceNameLabel)
	}
	podTmpl := js.Spec.ReplicatedJobs[0].Template.Spec.Template
	if podTmpl.Labels[k8s.TPUSliceTypeLabel] != "tpu-custom" || podTmpl.Labels[k8s.TPUSliceTopologyLabel] != "2x2x2" {
		t.Errorf("multi-slice static pod labels = %v, want type=tpu-custom topology=2x2x2", podTmpl.Labels)
	}
	if podTmpl.Spec.SchedulerName != "" || len(podTmpl.Annotations) != 0 {
		t.Errorf("multi-slice static must use default scheduler and omit gang annotations: sched=%q ann=%v", podTmpl.Spec.SchedulerName, podTmpl.Annotations)
	}
	if podTmpl.Spec.Affinity == nil || podTmpl.Spec.Affinity.NodeAffinity == nil {
		t.Fatalf("multi-slice static reuse must render nodeAffinity for slice-a|slice-b")
	}
}

func TestTPUSlice_StaticReuseRejections(t *testing.T) {
	orc, _ := makeTPUSlicePipelineOrchestrator("tpu7x", "tpu7x-standard-4t")
	cases := []struct {
		name      string
		job       orchestrator.JobDefinition
		wantParts []string
	}{
		{
			name: "conflicting_topology",
			job: orchestrator.JobDefinition{
				WorkloadName: "conflict-job", Topology: "2x2x1", NumSlices: 1,
				NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "other-team-2x2x2"},
			},
			wantParts: []string{"2x2x1", "2x2x2"},
		},
		{
			name: "node_only_topology_mismatch",
			job: orchestrator.JobDefinition{
				WorkloadName: "node-only-mismatch", Topology: "2x2x1", NumSlices: 1,
				NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "node-only-slice"},
			},
			wantParts: []string{"does not match slice"},
		},
		{
			name: "terminating_slice",
			job: orchestrator.JobDefinition{
				WorkloadName: "term-reuse", NumSlices: 1,
				NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "terminating-slice"},
			},
			wantParts: []string{"terminating"},
		},
		{
			name: "multi_slice_insufficient_static_slices",
			job: orchestrator.JobDefinition{
				WorkloadName: "multi-static", NumSlices: 2,
				NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "other-team-2x2x2"},
			},
			wantParts: []string{"--num-slices=2 requires at least 2 distinct READY slices", "omit --node-constraint"},
		},
		{
			name: "pipe_delimited_unknown_slice_rejected",
			job: orchestrator.JobDefinition{
				WorkloadName: "pipe-static", NumSlices: 2,
				NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "other-team-2x2x2|missing-slice"},
			},
			wantParts: []string{"missing-slice", "does not exist"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			j := tc.job
			_, _, _, err := orc.resolveHardwareRequirements(&j)
			if err == nil {
				t.Fatalf("resolveHardwareRequirements() = nil, want error containing %v", tc.wantParts)
			}
			for _, part := range tc.wantParts {
				if !strings.Contains(err.Error(), part) {
					t.Errorf("err = %q, want substring %q", err.Error(), part)
				}
			}
		})
	}
}

func TestTPUSlice_StaticReuseRejectsShorthandMismatchAndDerivesV5pNodes(t *testing.T) {
	v6eOrc, _ := makeTPUSlicePipelineOrchestrator("v6e", "ct6e-standard-4t")
	v6eOrc.client.Inventory.Slices = []k8s.SliceInfo{
		{Name: "small-2x2", TPUType: "v6e", MachineType: "ct6e-standard-4t", Topology: "2x2", Ready: true, State: "READY", NodesPerSlice: 1, ChipsPerNode: 4},
	}
	mismatch := orchestrator.JobDefinition{
		WorkloadName:   "v6e-8-vs-2x2",
		ComputeType:    "v6e-8",
		NumSlices:      1,
		NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "small-2x2"},
	}
	if _, _, _, err := v6eOrc.resolveHardwareRequirements(&mismatch); err == nil || !strings.Contains(err.Error(), "2x4") || !strings.Contains(err.Error(), "2x2") {
		t.Errorf("v6e-8 against 2x2 slice err = %v, want mismatch showing 2x4 vs 2x2", err)
	}

	for _, tc := range []struct {
		nodes int
		want  string
	}{
		{nodes: 1, want: "2x2x1"},
		{nodes: 2, want: "2x2x2"},
	} {
		got := k8s.DeriveSliceTopologyFromNodes(
			&orchestrator.JobDefinition{MachineType: "ct5p-hightpu-4t", ComputeType: "v5p"},
			k8s.SliceInfo{TPUType: "v5p", MachineType: "ct5p-hightpu-4t", NodesPerSlice: tc.nodes, ChipsPerNode: 4},
		)
		if got != tc.want {
			t.Errorf("deriveSliceTopologyFromNodes(v5p, %d nodes) = %q, want %q", tc.nodes, got, tc.want)
		}
	}
}

func TestTPUSlice_MultiSliceGangAnnotations(t *testing.T) {
	orc, _ := makeTPUSlicePipelineOrchestrator("tpu7x", "tpu7x-standard-4t")
	job := orchestrator.JobDefinition{
		WorkloadName: "gang-train",
		ComputeType:  "tpu7x",
		Topology:     "2x2x1",
		NumSlices:    2,
		CommandToRun: "python3 train.py",
	}
	js := renderTPUSliceJobSetForTest(t, orc, &job)
	if js.Labels[k8s.TPUSlicePrefixLabel] != "gang-train" {
		t.Errorf("multi-slice JobSet label %s = %q, want gang-train", k8s.TPUSlicePrefixLabel, js.Labels[k8s.TPUSlicePrefixLabel])
	}
	if jobLabels := js.Spec.ReplicatedJobs[0].Template.Labels; jobLabels[k8s.TPUSliceTypeLabel] != "tpu7x" || jobLabels[k8s.TPUSliceTopologyLabel] != "2x2x1" {
		t.Errorf("multi-slice replicatedJob template.metadata.labels = %v, want type=tpu7x topology=2x2x1", jobLabels)
	}
	podTmpl := js.Spec.ReplicatedJobs[0].Template.Spec.Template
	if _, hasName := podTmpl.Labels[k8s.TPUSliceNameLabel]; hasName {
		t.Errorf("multi-slice pod must never emit slice-name: %v", podTmpl.Labels)
	}
	if _, hasPrefix := podTmpl.Labels[k8s.TPUSlicePrefixLabel]; hasPrefix {
		t.Errorf("multi-slice pod must not emit slice-prefix: %v", podTmpl.Labels)
	}
	if podTmpl.Annotations[k8s.TPUNumSlicesAnnotation] != "2" || podTmpl.Annotations[k8s.TPUSliceGroupNameAnnotation] != "gang-train" {
		t.Errorf("multi-slice annotations = %v, want num-slices=2 and slice-group-name=gang-train", podTmpl.Annotations)
	}
	if podTmpl.Spec.SchedulerName != k8s.TPUSliceSchedulerName {
		t.Errorf("multi-slice schedulerName = %q, want %q", podTmpl.Spec.SchedulerName, k8s.TPUSliceSchedulerName)
	}
	if _, hasSel := podTmpl.Spec.NodeSelector[k8s.TPUSliceNameLabel]; hasSel {
		t.Errorf("multi-slice fresh provisioning must omit nodeSelector[%s]", k8s.TPUSliceNameLabel)
	}

	// Pathways, non-TPU, single-slice, whitespace name, and static-slice jobs must never receive dynamic gang annotations.
	for _, tc := range []struct {
		name      string
		job       orchestrator.JobDefinition
		isTPU     bool
		numSlices int
	}{
		{"pathways", orchestrator.JobDefinition{WorkloadName: "pw-job", IsPathwaysJob: true}, true, 2},
		{"static_slice", orchestrator.JobDefinition{WorkloadName: "st-job", NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "slice-a"}}, true, 2},
		{"non_tpu", orchestrator.JobDefinition{WorkloadName: "cpu-job"}, false, 2},
		{"single_slice", orchestrator.JobDefinition{WorkloadName: "single-job"}, true, 1},
		{"whitespace_name", orchestrator.JobDefinition{WorkloadName: "   "}, true, 2},
	} {
		dynamic := orc.isDynamicTPUSliceWorkload(tc.job, tc.isTPU)
		if got := k8s.BuildTPUSliceGangAnnotations(tc.job.WorkloadName, tc.numSlices, dynamic); got != nil {
			t.Errorf("buildTPUSliceGangAnnotations(%s, dynamic=%v) = %v, want nil", tc.name, dynamic, got)
		}
	}
}

func TestTPUSlice_ResolveTypeLabelEdgeCases(t *testing.T) {
	customOrc, _ := makeTPUSlicePipelineOrchestrator("v6e", "ct6e-standard-4t")
	customPool := k8s.PoolCapacity{MachineType: "bm-host", IsTPU: true, TPUType: "tpu-custom", TPUsPerNode: 4}
	customOrc.client.Inventory.Pools["custom-pool"] = customPool
	customOrc.client.Inventory.PoolNames = append(customOrc.client.Inventory.PoolNames, "custom-pool")
	if got := customOrc.client.ResolveTPUSliceTypeLabel(orchestrator.JobDefinition{MachineType: "bm-host"}, k8s.JobProfile{K8sPool: &customPool}); got != "tpu-custom" {
		t.Errorf("resolveTPUSliceTypeLabel(bm-host via K8sPool) = %q, want tpu-custom", got)
	}
	if got := customOrc.client.ResolveTPUSliceTypeLabel(orchestrator.JobDefinition{MachineType: "bm-host"}, k8s.JobProfile{}); got != "tpu-custom" {
		t.Errorf("resolveTPUSliceTypeLabel(bm-host via pool lookup) = %q, want tpu-custom", got)
	}
	if got := customOrc.client.ResolveTPUSliceTypeLabel(orchestrator.JobDefinition{MachineType: "tpu7x-standard-4t"}, k8s.JobProfile{}); got != "tpu7x" {
		t.Errorf("resolveTPUSliceTypeLabel(explicit MachineType, empty ComputeType) = %q, want tpu7x", got)
	}
}

func TestTPUSlice_HybridClusterOmitsGKENodePoolExclusiveTopology(t *testing.T) {
	orc, _ := makeTPUSlicePipelineOrchestrator("tpu7x", "tpu7x-standard-4t")
	orc.client.Inventory.Pools["cpu-gke"] = k8s.PoolCapacity{NodePoolName: "gke-cpu-pool", MachineType: "n2-standard-8"}
	orc.client.Inventory.PoolNames = append(orc.client.Inventory.PoolNames, "cpu-gke")
	job := orchestrator.JobDefinition{
		WorkloadName: "hybrid-2x2x2",
		ComputeType:  "tpu7x",
		Topology:     "2x2x2",
		NumSlices:    1,
		CommandToRun: "python3 train.py",
	}
	js := renderTPUSliceJobSetForTest(t, orc, &job)
	if got := js.Annotations["alpha.jobset.sigs.k8s.io/exclusive-topology"]; got != "" {
		t.Errorf("SchemeTPUSlice dynamic multi-host TPU JobSet must omit exclusive-topology, got %q", got)
	}
}

func TestTPUSlice_StaleCustomTemplatesRejectedWithHint(t *testing.T) {
	const podWithSchedAndPort = `{{- define "pod_template" -}}
metadata:
  labels:
    gcluster.google.com/workload: {{.WorkloadName}}
{{- if .PodLabels }}
{{reindent 4 (StructuralData .PodLabels)}}
{{- end }}
spec:
  schedulerName: {{.SchedulerName}}
  restartPolicy: Never
  containers:
  {{- range .Containers }}
  - name: {{ .Name }}
    image: {{ $.FullImageName }}
    ports:
    - containerPort: 8471
    command:
    {{- range $.Command }}
    - {{ printf "%q" . }}
    {{- end }}
  {{- end }}
{{- end -}}`

	cases := []struct {
		name        string
		fileName    string
		content     string
		numSlice    int
		staticSlice string
		wantSub     string
	}{
		{
			name:     "missing_workload_labels_slice_prefix",
			fileName: "base.tmpl",
			content:  "{{- define \"workload_labels\" -}}\ngcluster.google.com/workload: {{.WorkloadName}}\n{{- end -}}",
			numSlice: 1,
			wantSub:  "JobSet metadata.labels is missing required TPU slice label " + k8s.TPUSlicePrefixLabel,
		},
		{
			name:     "forbidden_slice_name_on_dynamic_jobset_labels",
			fileName: "base.tmpl",
			content:  "{{- define \"workload_labels\" -}}\ngcluster.google.com/workload: {{.WorkloadName}}\ntpu.google.com/slice-prefix: {{.WorkloadName}}\ntpu.google.com/slice-name: bad-static\n{{- end -}}",
			numSlice: 1,
			wantSub:  "JobSet metadata.labels must not set " + k8s.TPUSliceNameLabel,
		},
		{
			name:        "forbidden_slice_prefix_on_static_jobset_labels",
			fileName:    "base.tmpl",
			content:     "{{- define \"workload_labels\" -}}\ngcluster.google.com/workload: {{.WorkloadName}}\ntpu.google.com/slice-prefix: unwanted\n{{- end -}}",
			numSlice:    1,
			staticSlice: "other-team-2x2x2",
			wantSub:     "JobSet metadata.labels must not set " + k8s.TPUSlicePrefixLabel,
		},
		{
			name:        "forbidden_scheduler_slice_prefix_on_static_jobset_labels",
			fileName:    "base.tmpl",
			content:     "{{- define \"workload_labels\" -}}\ngcluster.google.com/workload: {{.WorkloadName}}\nslice-scheduler.tpu.google.com/slice-prefix: unwanted\n{{- end -}}",
			numSlice:    1,
			staticSlice: "other-team-2x2x2",
			wantSub:     "JobSet metadata.labels must not set " + k8s.TPUSliceSchedulerPrefixLabel,
		},
		{
			name:     "missing_scheduler_name",
			fileName: "base.tmpl",
			content:  strings.ReplaceAll(podWithSchedAndPort, "  schedulerName: {{.SchedulerName}}\n", ""),
			numSlice: 1,
			wantSub:  `missing required schedulerName "slice-scheduler"`,
		},
		{
			name:     "missing_gang_annotations",
			fileName: "base.tmpl",
			content:  podWithSchedAndPort,
			numSlice: 2,
			wantSub:  "missing required TPU slice gang annotation",
		},
		{
			name:     "missing_pod_labels",
			fileName: "base.tmpl",
			content:  strings.ReplaceAll(podWithSchedAndPort, "{{- if .PodLabels }}\n{{reindent 4 (StructuralData .PodLabels)}}\n{{- end }}\n", ""),
			numSlice: 1,
			wantSub:  "missing required TPU slice pod label",
		},
		{
			name:     "missing_comm_port_8471",
			fileName: "base.tmpl",
			content:  strings.ReplaceAll(podWithSchedAndPort, "    ports:\n    - containerPort: 8471\n", ""),
			numSlice: 1,
			wantSub:  "missing required TPU communication containerPort 8471",
		},
		{
			name:     "forbidden_slice_name_on_dynamic_pod_template",
			fileName: "base.tmpl",
			content:  strings.Replace(podWithSchedAndPort, "    gcluster.google.com/workload: {{.WorkloadName}}", "    gcluster.google.com/workload: {{.WorkloadName}}\n    tpu.google.com/slice-name: stale", 1),
			numSlice: 1,
			wantSub:  "must not set pod label " + k8s.TPUSliceNameLabel,
		},
		{
			name:        "forbidden_slice_prefix_on_static_pod_template",
			fileName:    "base.tmpl",
			content:     strings.Replace(podWithSchedAndPort, "    gcluster.google.com/workload: {{.WorkloadName}}", "    gcluster.google.com/workload: {{.WorkloadName}}\n    tpu.google.com/slice-prefix: stale", 1),
			numSlice:    1,
			staticSlice: "other-team-2x2x2",
			wantSub:     "must not set pod label " + k8s.TPUSlicePrefixLabel,
		},
		{
			name:     "forbidden_scheduler_slice_prefix_on_pod_template",
			fileName: "base.tmpl",
			content:  strings.Replace(podWithSchedAndPort, "    gcluster.google.com/workload: {{.WorkloadName}}", "    gcluster.google.com/workload: {{.WorkloadName}}\n    slice-scheduler.tpu.google.com/slice-prefix: stale", 1),
			numSlice: 1,
			wantSub:  "must not set pod label " + k8s.TPUSliceSchedulerPrefixLabel,
		},
		{
			name:     "forbidden_slice_name_node_selector_on_dynamic_pod_template",
			fileName: "base.tmpl",
			content:  strings.Replace(podWithSchedAndPort, "  restartPolicy: Never", "  nodeSelector:\n    tpu.google.com/slice-name: \"\"\n  restartPolicy: Never", 1),
			numSlice: 1,
			wantSub:  "must not target " + k8s.TPUSliceNameLabel + " in nodeSelector or nodeAffinity",
		},
		{
			name:     "forbidden_slice_name_node_affinity_on_dynamic_pod_template",
			fileName: "base.tmpl",
			content:  strings.Replace(podWithSchedAndPort, "  restartPolicy: Never", "  affinity:\n    nodeAffinity:\n      requiredDuringSchedulingIgnoredDuringExecution:\n        nodeSelectorTerms:\n        - matchExpressions:\n          - key: tpu.google.com/slice-name\n            operator: In\n            values:\n            - s1\n  restartPolicy: Never", 1),
			numSlice: 1,
			wantSub:  "must not target " + k8s.TPUSliceNameLabel + " in nodeSelector or nodeAffinity",
		},
		{
			name:     "forbidden_exclusive_topology_on_dynamic_jobset",
			fileName: "jobset.tmpl",
			content: `apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: {{.WorkloadName}}
  labels:
{{(StructuralData (.RenderBlock "workload_labels" 4))}}
  annotations:
    alpha.jobset.sigs.k8s.io/exclusive-topology: cloud.google.com/gke-nodepool
spec:
  replicatedJobs:
    - name: main-job
      replicas: {{.NumSlices}}
      template:
        spec:
          completionMode: Indexed
          parallelism: {{.NodesPerSlice}}
          completions: {{.NodesPerSlice}}
          template:
{{(StructuralData (.RenderBlock "pod_template" 12))}}`,
			numSlice: 1,
			wantSub:  "must not set alpha.jobset.sigs.k8s.io/exclusive-topology",
		},
		{
			name:     "forbidden_replicated_job_exclusive_topology_on_dynamic_jobset",
			fileName: "jobset.tmpl",
			content: `apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: {{.WorkloadName}}
  labels:
{{(StructuralData (.RenderBlock "workload_labels" 4))}}
spec:
  replicatedJobs:
    - name: main-job
      replicas: {{.NumSlices}}
      template:
        metadata:
          annotations:
            alpha.jobset.sigs.k8s.io/exclusive-topology: tpu.google.com/slice-name
        spec:
          completionMode: Indexed
          parallelism: {{.NodesPerSlice}}
          completions: {{.NodesPerSlice}}
          template:
{{(StructuralData (.RenderBlock "pod_template" 12))}}`,
			numSlice: 1,
			wantSub:  "template.metadata.annotations must not set alpha.jobset.sigs.k8s.io/exclusive-topology",
		},
		{
			name:     "missing_replicated_job_template_labels_on_dynamic_jobset",
			fileName: "jobset.tmpl",
			content: `apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: {{.WorkloadName}}
  labels:
{{(StructuralData (.RenderBlock "workload_labels" 4))}}
spec:
  replicatedJobs:
    - name: main-job
      replicas: {{.NumSlices}}
      template:
        spec:
          completionMode: Indexed
          parallelism: {{.NodesPerSlice}}
          completions: {{.NodesPerSlice}}
          template:
{{(StructuralData (.RenderBlock "pod_template" 12))}}`,
			numSlice: 1,
			wantSub:  "template.metadata.labels is missing required TPU slice label",
		},
		{
			name:     "forbidden_slice_name_on_replicated_job_template_labels",
			fileName: "jobset.tmpl",
			content: `apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: {{.WorkloadName}}
  labels:
{{(StructuralData (.RenderBlock "workload_labels" 4))}}
spec:
  replicatedJobs:
    - name: main-job
      replicas: {{.NumSlices}}
      template:
        metadata:
          labels:
            tpu.google.com/type: tpu7x
            tpu.google.com/topology: 2x2x2
            slice-scheduler.tpu.google.com/slice-name: stolen-slice
        spec:
          completionMode: Indexed
          parallelism: {{.NodesPerSlice}}
          completions: {{.NodesPerSlice}}
          template:
{{(StructuralData (.RenderBlock "pod_template" 12))}}`,
			numSlice: 1,
			wantSub:  "template.metadata.labels must not set " + k8s.TPUSliceSchedulerNameLabel,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orc, _ := makeTPUSlicePipelineOrchestrator("tpu7x", "tpu7x-standard-4t")
			tmplDir := t.TempDir()
			if err := os.WriteFile(filepath.Join(tmplDir, tc.fileName), []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			orc.client.CustomTemplatesPath = tmplDir
			job := orchestrator.JobDefinition{
				WorkloadName: "stale-tmpl-job",
				ComputeType:  "tpu7x",
				Topology:     "2x2x2",
				NumSlices:    tc.numSlice,
				CommandToRun: "python3 train.py",
			}
			if tc.staticSlice != "" {
				job.NodeConstraint = map[string]string{k8s.TPUSliceNameLabel: tc.staticSlice}
			}
			profile, isDyn, isStatic, err := orc.resolveHardwareRequirements(&job)
			if err != nil {
				t.Fatalf("resolveHardwareRequirements() err = %v", err)
			}
			opts, err := orc.PrepareManifestOptions(job, "registry.local/jax:v1", profile, isDyn, isStatic)
			if err != nil {
				t.Fatalf("PrepareManifestOptions() err = %v", err)
			}
			_, err = orc.GenerateGKEManifest(opts, profile)
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) || !strings.Contains(err.Error(), "gke-template-extract") {
				t.Fatalf("GenerateGKEManifest(%s) err = %v, want %q + gke-template-extract hint", tc.name, err, tc.wantSub)
			}
		})
	}
}

func TestTPUSlice_BlankSliceNameConstraintRejected(t *testing.T) {
	for _, rawVal := range []string{"", "   "} {
		orc, _ := makeTPUSlicePipelineOrchestrator("tpu7x", "tpu7x-standard-4t")
		orc.client.Inventory.Pools["cpu"] = k8s.PoolCapacity{MachineType: "n2-standard-8", AllocatableCPUMilli: 8000}
		orc.client.Inventory.PoolNames = append(orc.client.Inventory.PoolNames, "cpu")
		for _, ct := range []string{"tpu7x", "bm-host", "n2-standard-8"} {
			job := orchestrator.JobDefinition{
				WorkloadName:   "blank-slice",
				ComputeType:    ct,
				Topology:       "2x2x2",
				NumSlices:      1,
				NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: rawVal},
			}
			_, _, _, err := orc.resolveHardwareRequirements(&job)
			if err == nil || !strings.Contains(err.Error(), "value must not be empty") {
				t.Errorf("resolveHardwareRequirements(ct=%q, slice=%q) err = %v, want empty value error", ct, rawVal, err)
			}
		}
	}
}

func TestTPUSlice_ExplicitModeAndMissingSliceCustomMachineType(t *testing.T) {
	t.Run("explicit_mode_slice_inventory_unavailable_custom_machine_resolves_as_tpu", func(t *testing.T) {
		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
		setTestMode(orc, orchestrator.TypeK8s)
		orc.client.Addons = k8s.AddonPlan{Resolved: true, JobSetEnabled: true}
		orc.client.Inventory = &k8s.Inventory{
			LabelScheme:               k8s.SchemeTPUSlice,
			TPUSliceAPIPresent:        true,
			ExplicitMode:              true,
			SliceInventoryUnavailable: true,
		}
		job := orchestrator.JobDefinition{
			WorkloadName:   "bm-explicit",
			ComputeType:    "custom-bm-tpu",
			Topology:       "2x2x2",
			NumSlices:      1,
			NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "my-slice"},
		}
		profile, _, _, err := orc.resolveHardwareRequirements(&job)
		if err != nil {
			t.Fatalf("resolveHardwareRequirements(ExplicitMode custom-bm-tpu) err = %v", err)
		}
		if !profile.IsTPU {
			t.Errorf("profile.IsTPU = false, want true for custom-bm-tpu with slice-name constraint")
		}
	})

	t.Run("missing_slice_with_custom_machine_fails_instead_of_cpu_fallback", func(t *testing.T) {
		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
		setTestMode(orc, orchestrator.TypeK8s)
		orc.client.Addons = k8s.AddonPlan{Resolved: true, JobSetEnabled: true}
		orc.client.Inventory = &k8s.Inventory{
			LabelScheme:        k8s.SchemeTPUSlice,
			TPUSliceAPIPresent: true,
			Slices:             []k8s.SliceInfo{{Name: "real-slice", TPUType: "tpu-custom", Topology: "2x2x2", Ready: true, State: "READY"}},
		}
		job := orchestrator.JobDefinition{
			WorkloadName:   "bm-missing",
			ComputeType:    "custom-bm-tpu",
			NumSlices:      1,
			NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "missing-slice"},
		}
		_, _, _, err := orc.resolveHardwareRequirements(&job)
		if err == nil || !strings.Contains(err.Error(), `TPU slice "missing-slice" does not exist`) {
			t.Fatalf("resolveHardwareRequirements(missing slice custom-bm-tpu) err = %v, want missing slice error", err)
		}
	})
}

func TestTPUSlice_IdleBareMetalPoolBackfilledTypeAndMissingTopoHint(t *testing.T) {
	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	setTestMode(orc, orchestrator.TypeK8s)
	orc.client.Addons = k8s.AddonPlan{Resolved: true, JobSetEnabled: true}
	orc.client.Inventory = &k8s.Inventory{
		LabelScheme:        k8s.SchemeTPUSlice,
		TPUSliceAPIPresent: true,
		TPU: &k8s.TPUInventory{
			TPUType:      "tpu-custom",
			MachineType:  "bm-host",
			ChipsPerNode: 4,
			Topologies:   []string{"2x2x2", "2x2x4"},
		},
		PoolNames: []string{"bm-host"},
		Pools: map[string]k8s.PoolCapacity{
			"bm-host": {MachineType: "bm-host", IsTPU: true, TPUType: "", TPUsPerNode: 4, TotalNodes: 4, ReadyNodes: 4},
		},
		Slices: []k8s.SliceInfo{
			{Name: "unlabeled-custom", TPUType: "tpu-custom", ChipsPerNode: 4, Ready: true, NodesLabeledKnown: true, NodesLabeled: false},
			{Name: "wrong-chips-custom", TPUType: "tpu-custom", ChipsPerNode: 1, Ready: true, NodesLabeledKnown: true, NodesLabeled: true},
			{Name: "ready-custom-4t", TPUType: "tpu-custom", ChipsPerNode: 4, Ready: true, NodesLabeledKnown: true, NodesLabeled: true},
		},
	}

	dynJob := orchestrator.JobDefinition{
		WorkloadName: "bm-dyn",
		ComputeType:  "bm-host",
		Topology:     "2x2x2",
		NumSlices:    1,
		CommandToRun: "python3 train.py",
	}
	js := renderTPUSliceJobSetForTest(t, orc, &dynJob)
	if got := js.Spec.ReplicatedJobs[0].Template.Spec.Template.Labels[k8s.TPUSliceTypeLabel]; got != "tpu-custom" {
		t.Errorf("idle bare-metal pool tpu.google.com/type = %q, want tpu-custom (from PartitionTree-backfilled inv.TPU)", got)
	}

	noTopo := orchestrator.JobDefinition{WorkloadName: "bm-notopo", ComputeType: "bm-host", NumSlices: 1}
	_, _, _, err := orc.resolveHardwareRequirements(&noTopo)
	if err == nil {
		t.Fatalf("expected missing --topology error for bm-host")
	}
	for _, want := range []string{"tpu-custom nodes with 4 chips each", "2x2x2, 2x2x4", k8s.TPUSliceNameLabel + "=ready-custom-4t"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing --topology error missing %q:\n%s", want, err.Error())
		}
	}

	// Same-gen mixed chip-count: 1t pool without topologies must not bleed 4t primary topologies or 4t slice hints.
	orc.client.Inventory.Pools["bm-1t"] = k8s.PoolCapacity{MachineType: "bm-1t", IsTPU: true, TPUType: "tpu-custom", TPUsPerNode: 1, TotalNodes: 2, ReadyNodes: 2}
	orc.client.Inventory.PoolNames = append(orc.client.Inventory.PoolNames, "bm-1t")
	noTopo1t := orchestrator.JobDefinition{WorkloadName: "bm-1t-notopo", ComputeType: "bm-1t", NumSlices: 1}
	_, _, _, err1t := orc.resolveHardwareRequirements(&noTopo1t)
	if err1t == nil || strings.Contains(err1t.Error(), "2x2x2") || !strings.Contains(err1t.Error(), k8s.TPUSliceNameLabel+"=wrong-chips-custom") {
		t.Errorf("1t mixed-chip missing --topology err = %v, want no 4t shapes and 1t slice hint", err1t)
	}
}

func TestTPUSlice_ExplicitModeNonGCETPUTypes(t *testing.T) {
	for _, ct := range []string{"tpu-custom-a", "tpu-custom-b", "tpu0-custom", "ct0x-standard-4t"} {
		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
		setTestMode(orc, orchestrator.TypeK8s)
		orc.client.Addons = k8s.AddonPlan{Resolved: true, JobSetEnabled: true}
		orc.client.Inventory = &k8s.Inventory{
			LabelScheme:        k8s.SchemeTPUSlice,
			TPUSliceAPIPresent: true,
			ExplicitMode:       true,
		}
		job := orchestrator.JobDefinition{
			WorkloadName: "exp-" + ct,
			ComputeType:  ct,
			Topology:     "2x2x2",
			NumSlices:    1,
		}
		if !orc.shouldBypassMissingKueue(&job, kueueAddonProbe{state: addonStateMissing}) {
			t.Errorf("shouldBypassMissingKueue(%s) = false, want true on SchemeTPUSlice ExplicitMode", ct)
		}
		profile, _, _, err := orc.resolveHardwareRequirements(&job)
		if err != nil {
			t.Fatalf("resolveHardwareRequirements(%s ExplicitMode) err = %v", ct, err)
		}
		if !profile.IsTPU || job.NodesPerSlice != 2 {
			t.Errorf("%s ExplicitMode = (IsTPU=%v, NodesPerSlice=%d), want (true, 2)", ct, profile.IsTPU, job.NodesPerSlice)
		}
	}

	// Non-TPU machine names containing "tpu" or starting with "ct" must NOT be misclassified as TPU in ExplicitMode.
	for _, tc := range []struct {
		computeType string
		wantCPU     bool
	}{
		{"output-worker", true},
		{"output-gpu-worker", false},
		{"ct-worker", true},
		{"ct-standard-16", true},
	} {
		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
		setTestMode(orc, orchestrator.TypeK8s)
		orc.client.Addons = k8s.AddonPlan{Resolved: true, JobSetEnabled: true}
		orc.client.Inventory = &k8s.Inventory{
			LabelScheme:        k8s.SchemeTPUSlice,
			TPUSliceAPIPresent: true,
			ExplicitMode:       true,
		}
		job := orchestrator.JobDefinition{
			WorkloadName:      "exp-non-tpu",
			ComputeType:       tc.computeType,
			NumNodesSpecified: true,
			NodesPerSlice:     2,
			NumSlices:         1,
		}
		if orc.shouldBypassMissingKueue(&job, kueueAddonProbe{state: addonStateMissing}) {
			t.Errorf("shouldBypassMissingKueue(%s) = true, want false for non-TPU machine in ExplicitMode", tc.computeType)
		}
		profile, _, _, err := orc.resolveHardwareRequirements(&job)
		if err != nil {
			t.Fatalf("resolveHardwareRequirements(%s ExplicitMode --num-nodes 2) err = %v", tc.computeType, err)
		}
		if profile.IsTPU || profile.IsCPUMachine != tc.wantCPU {
			t.Errorf("%s ExplicitMode profile = %+v, want IsTPU=false IsCPUMachine=%v", tc.computeType, profile, tc.wantCPU)
		}
	}
}

func TestTPUSlice_StaticReuseRejectsUnlabeledNodesAndProvesNodeCountAuthority(t *testing.T) {
	orc, _ := makeTPUSlicePipelineOrchestrator("tpu7x", "tpu7x-standard-4t")
	orc.client.Inventory.Slices = append(orc.client.Inventory.Slices,
		k8s.SliceInfo{Name: "unlabeled-reason", TPUType: "tpu7x", MachineType: "tpu7x-standard-4t", Topology: "2x2x2", Ready: true, State: "READY", NodesLabeledKnown: true, NodesLabeled: false, NodesLabeledReason: "LabelingNodes", NodesPerSlice: 2, ChipsPerNode: 4},
		k8s.SliceInfo{Name: "unlabeled-default", TPUType: "tpu7x", MachineType: "tpu7x-standard-4t", Topology: "2x2x2", Ready: true, State: "READY", NodesLabeledKnown: true, NodesLabeled: false, NodesPerSlice: 2, ChipsPerNode: 4},
		k8s.SliceInfo{Name: "auth-nodes-4", TPUType: "tpu7x", MachineType: "tpu7x-standard-4t", Topology: "2x2x2", Ready: true, State: "READY", NodesPerSlice: 4, ChipsPerNode: 4},
	)

	for _, tc := range []struct {
		slice, wantState string
	}{
		{"unlabeled-reason", "LabelingNodes"},
		{"unlabeled-default", "SliceNodesLabeled=False"},
	} {
		job := orchestrator.JobDefinition{
			WorkloadName:   "unlabeled-reuse",
			NumSlices:      1,
			NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: tc.slice},
		}
		if _, _, _, err := orc.resolveHardwareRequirements(&job); err == nil || !strings.Contains(err.Error(), tc.wantState) {
			t.Errorf("static reuse(%s) err = %v, want rejection containing %q", tc.slice, err, tc.wantState)
		}
	}

	// SliceInfo.NodesPerSlice (4) differs from 2x2x2/4-chips topology math (2) and must be authoritative.
	authJob := orchestrator.JobDefinition{
		WorkloadName:   "auth-reuse",
		NumSlices:      1,
		NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "auth-nodes-4"},
	}
	if _, _, _, err := orc.resolveHardwareRequirements(&authJob); err != nil {
		t.Fatalf("resolveHardwareRequirements(auth-nodes-4) err = %v", err)
	}
	if authJob.NodesPerSlice != 4 {
		t.Errorf("authJob.NodesPerSlice = %d, want authoritative SliceInfo.NodesPerSlice=4", authJob.NodesPerSlice)
	}

	// Multi-slice static reuse rejects slices with mismatched NodesPerSlice.
	mismatchJob := orchestrator.JobDefinition{
		WorkloadName:   "mismatch-reuse",
		NumSlices:      2,
		NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "other-team-2x2x2|auth-nodes-4"},
	}
	if _, _, _, err := orc.resolveHardwareRequirements(&mismatchJob); err == nil || !strings.Contains(err.Error(), "does not match slice") {
		t.Errorf("multi-slice mismatched NodesPerSlice err = %v, want node-count mismatch error", err)
	}
}

func TestTPUSlice_LongWorkloadNameFailsBeforeImageBuild(t *testing.T) {
	orc, _ := makeTPUSlicePipelineOrchestrator("tpu7x", "tpu7x-standard-4t")
	longJob := orchestrator.JobDefinition{
		WorkloadName: strings.Repeat("a", k8s.MaxTPUSlicePrefixLen+1),
		ComputeType:  "tpu7x",
		Topology:     "2x2x2",
		NumSlices:    1,
	}
	_, _, _, err := orc.resolveHardwareRequirements(&longJob)
	if err == nil || !strings.Contains(err.Error(), "35-character limit") {
		t.Fatalf("resolveHardwareRequirements(36-char dynamic workload) err = %v, want pre-image-build 35-char error", err)
	}
}

func TestTPUSlice_MissingTopologyErrorGatingAndMultiSliceHint(t *testing.T) {
	t.Setenv(k8s.LabelSchemeEnvVar, string(k8s.SchemeTPUSlice))
	nilInvOrc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	setTestMode(nilInvOrc, orchestrator.TypeK8s)
	nilInvOrc.client.Addons = k8s.AddonPlan{Resolved: true, JobSetEnabled: true}
	errNil := nilInvOrc.client.MissingTPUSliceTopologyError(&orchestrator.JobDefinition{ComputeType: "tpu7x-standard-4t", MachineType: "tpu7x-standard-4t", NumSlices: 1})
	if strings.Contains(errNil.Error(), "Cluster has") || !strings.Contains(errNil.Error(), k8s.TPUSliceNameLabel+"=<slice-name>") {
		t.Errorf("nil-inventory missing topology err = %q, want no 'Cluster has' and <slice-name> hint", errNil)
	}

	v6eOrc, _ := makeTPUSlicePipelineOrchestrator("v6e", "ct6e-standard-4t")
	v6eOrc.client.Inventory.Slices = []k8s.SliceInfo{{Name: "v6e-ready", TPUType: "v6e", ChipsPerNode: 4, Ready: true}}
	errUnmatched := v6eOrc.client.MissingTPUSliceTopologyError(&orchestrator.JobDefinition{ComputeType: "tpu7x-standard-4t", MachineType: "tpu7x-standard-4t", NumSlices: 1})
	if strings.Contains(errUnmatched.Error(), "Cluster has") || strings.Contains(errUnmatched.Error(), "v6e-ready") {
		t.Errorf("unmatched-family missing topology err = %q, want no 'Cluster has' and no v6e-ready hint", errUnmatched)
	}

	multiOrc, _ := makeTPUSlicePipelineOrchestrator("tpu7x", "tpu7x-standard-4t")
	multiOrc.client.Inventory.Slices = []k8s.SliceInfo{
		{Name: "slice-a", TPUType: "tpu7x", ChipsPerNode: 4, Topology: "2x2x1", NodesPerSlice: 1, Ready: true},
		{Name: "slice-b", TPUType: "tpu7x", ChipsPerNode: 4, Topology: "2x2x1", NodesPerSlice: 1, Ready: true},
	}
	errMulti := multiOrc.client.MissingTPUSliceTopologyError(&orchestrator.JobDefinition{ComputeType: "tpu7x", NumSlices: 2})
	if !strings.Contains(errMulti.Error(), k8s.TPUSliceNameLabel+"=slice-a|slice-b") {
		t.Errorf("2-slice missing topology err = %q, want slice-a|slice-b hint", errMulti)
	}
	errThree := multiOrc.client.MissingTPUSliceTopologyError(&orchestrator.JobDefinition{ComputeType: "tpu7x", NumSlices: 3})
	if !strings.Contains(errThree.Error(), k8s.TPUSliceNameLabel+"=<slice-1>|...|<slice-3>") {
		t.Errorf("3-slice missing topology err = %q, want <slice-1>|...|<slice-3> hint", errThree)
	}
	multiOrc.client.Inventory.Slices = multiOrc.client.Inventory.Slices[:1]
	errTwoPlaceholder := multiOrc.client.MissingTPUSliceTopologyError(&orchestrator.JobDefinition{ComputeType: "tpu7x", NumSlices: 2})
	if !strings.Contains(errTwoPlaceholder.Error(), k8s.TPUSliceNameLabel+"=<slice-1>|<slice-2>") {
		t.Errorf("2-slice with 1 ready slice err = %q, want <slice-1>|<slice-2> hint", errTwoPlaceholder)
	}
}

func TestTPUSlice_OmittedTopologyMultiHostSliceAccepts1tAnd8t(t *testing.T) {
	s6e, err := k8s.ParseTPUSliceJSON(`{"metadata":{"name":"s-6e-8t"},"spec":{"type":"v6e"},"status":{"conditions":[{"type":"Ready","status":"True","reason":"READY"}]}}`, k8s.DefaultTPUHardwareResolver)
	if err != nil {
		t.Fatalf("ParseTPUSliceJSON(v6e) err = %v", err)
	}
	s7x, err := k8s.ParseTPUSliceJSON(`{"metadata":{"name":"s-7x-1t"},"spec":{"type":"tpu7x"},"status":{"conditions":[{"type":"Ready","status":"True","reason":"READY"}]}}`, k8s.DefaultTPUHardwareResolver)
	if err != nil {
		t.Fatalf("ParseTPUSliceJSON(tpu7x) err = %v", err)
	}
	s6e.NodesPerSlice = 1
	s7x.NodesPerSlice = 1

	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	setTestMode(orc, orchestrator.TypeK8s)
	orc.client.Addons = k8s.AddonPlan{Resolved: true, JobSetEnabled: true}
	orc.client.Inventory = &k8s.Inventory{
		LabelScheme:        k8s.SchemeTPUSlice,
		TPUSliceAPIPresent: true,
		Slices:             []k8s.SliceInfo{s6e, s7x},
	}

	job8t := orchestrator.JobDefinition{
		WorkloadName:   "job-v6e-8t",
		ComputeType:    "ct6e-standard-8t",
		NumSlices:      1,
		NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "s-6e-8t"},
	}
	if _, _, _, err := orc.resolveHardwareRequirements(&job8t); err != nil || job8t.Topology != "2x4" {
		t.Fatalf("resolveHardwareRequirements(ct6e-standard-8t on omitted-topo slice) = (topo=%q, err=%v), want (2x4, nil)", job8t.Topology, err)
	}

	job1t := orchestrator.JobDefinition{
		WorkloadName:   "job-7x-1t",
		ComputeType:    "tpu7x-standard-1t",
		NumSlices:      1,
		NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "s-7x-1t"},
	}
	if _, _, _, err := orc.resolveHardwareRequirements(&job1t); err != nil || job1t.Topology != "1x1x1" {
		t.Fatalf("resolveHardwareRequirements(tpu7x-standard-1t on omitted-topo slice) = (topo=%q, err=%v), want (1x1x1, nil)", job1t.Topology, err)
	}
}

func TestTPUSlice_MissingTopologyErrorChipMismatchAndShapeGrouping(t *testing.T) {
	v6e4t, _ := makeTPUSlicePipelineOrchestrator("v6e", "ct6e-standard-4t")
	v6e4t.client.Inventory.TPU.Topologies = []string{"2x2", "2x4"}
	v6e4t.client.Inventory.Slices = []k8s.SliceInfo{{Name: "v6e-4t-slice", TPUType: "v6e", ChipsPerNode: 4, Topology: "2x2", Ready: true}}
	err8t := v6e4t.client.MissingTPUSliceTopologyError(&orchestrator.JobDefinition{ComputeType: "ct6e-standard-8t", MachineType: "ct6e-standard-8t", NumSlices: 1})
	if strings.Contains(err8t.Error(), "Cluster has") || strings.Contains(err8t.Error(), "2x2") || strings.Contains(err8t.Error(), "v6e-4t-slice") {
		t.Errorf("ct6e-standard-8t on 4t cluster err = %q, want no Cluster has / 4t shapes / 4t slice", err8t)
	}

	unlabeledBM := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	setTestMode(unlabeledBM, orchestrator.TypeK8s)
	unlabeledBM.client.Addons = k8s.AddonPlan{Resolved: true, JobSetEnabled: true}
	unlabeledBM.client.Inventory = &k8s.Inventory{
		LabelScheme:        k8s.SchemeTPUSlice,
		TPUSliceAPIPresent: true,
		TPU:                &k8s.TPUInventory{TPUType: "", MachineType: "bm-host", ChipsPerNode: 4, Topologies: []string{"2x2"}},
		PoolNames:          []string{"bm-host"},
		Pools:              map[string]k8s.PoolCapacity{"bm-host": {MachineType: "bm-host", IsTPU: true, TPUsPerNode: 4, ReadyNodes: 2}},
	}
	errUnlabeled := unlabeledBM.client.MissingTPUSliceTopologyError(&orchestrator.JobDefinition{ComputeType: "tpu7x-standard-4t", MachineType: "tpu7x-standard-4t", NumSlices: 1})
	if strings.Contains(errUnlabeled.Error(), "Cluster has") {
		t.Errorf("tpu7x on unlabeled bm-host err = %q, want no Cluster has", errUnlabeled)
	}

	mixedShapes, _ := makeTPUSlicePipelineOrchestrator("tpu7x", "tpu7x-standard-4t")
	mixedShapes.client.Inventory.Slices = []k8s.SliceInfo{
		{Name: "s-small", TPUType: "tpu7x", ChipsPerNode: 4, Topology: "2x2x1", NodesPerSlice: 1, Ready: true},
		{Name: "s-big-1", TPUType: "tpu7x", ChipsPerNode: 4, Topology: "2x2x2", NodesPerSlice: 2, Ready: true},
		{Name: "s-big-2", TPUType: "tpu7x", ChipsPerNode: 4, Topology: "2x2x2", NodesPerSlice: 2, Ready: true},
	}
	errGrouped := mixedShapes.client.MissingTPUSliceTopologyError(&orchestrator.JobDefinition{ComputeType: "tpu7x", NumSlices: 2})
	if !strings.Contains(errGrouped.Error(), k8s.TPUSliceNameLabel+"=s-big-1|s-big-2") {
		t.Errorf("mixed-shape 2-slice err = %q, want compatible pair s-big-1|s-big-2", errGrouped)
	}
	mixedShapes.client.Inventory.Slices = mixedShapes.client.Inventory.Slices[:2]
	errIncompat := mixedShapes.client.MissingTPUSliceTopologyError(&orchestrator.JobDefinition{ComputeType: "tpu7x", NumSlices: 2})
	if !strings.Contains(errIncompat.Error(), k8s.TPUSliceNameLabel+"=<slice-1>|<slice-2>") {
		t.Errorf("incompatible-shape 2-slice err = %q, want placeholder <slice-1>|<slice-2>", errIncompat)
	}

	mixedShapes.client.Inventory.Slices = []k8s.SliceInfo{
		{Name: "s-unknown-1", TPUType: "tpu7x", ChipsPerNode: 4, Ready: true},
		{Name: "s-unknown-2", TPUType: "tpu7x", ChipsPerNode: 4, Ready: true},
	}
	errUnknown := mixedShapes.client.MissingTPUSliceTopologyError(&orchestrator.JobDefinition{ComputeType: "tpu7x", NumSlices: 2})
	if !strings.Contains(errUnknown.Error(), k8s.TPUSliceNameLabel+"=<slice-1>|<slice-2>") {
		t.Errorf("unknown-shape 2-slice err = %q, want placeholder <slice-1>|<slice-2>", errUnknown)
	}
}
