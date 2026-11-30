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
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/shell"

	compute "google.golang.org/api/compute/v1"
)

func TestProcessNodePoolCapacity_Hyperthreading(t *testing.T) {
	setupMockMachineConfig(t)

	tests := []struct {
		name          string
		np            gkeJobNodePool
		mockResponses map[string][]shell.CommandResult
		wantCpus      int
		wantErr       bool
	}{
		{
			name: "x86 with hyperthreading disabled",
			np: gkeJobNodePool{
				Config: gkeNodePoolConfig{
					MachineType: "custom-c2-60",
					AdvancedMachineFeatures: &gkeAdvancedMachineFeatures{
						ThreadsPerCore: "1",
					},
				},
				InitialNodeCount: 1,
			},
			mockResponses: map[string][]shell.CommandResult{
				"gcloud compute machine-types describe custom-c2-60 --zone=us-central1-a --format=json": {
					{ExitCode: 0, Stdout: `{"guestCpus": 60, "memoryMb": 240000}`},
				},
			},
			wantCpus: 30, // Halved!
			wantErr:  false,
		},
		{
			name: "x86 with hyperthreading enabled",
			np: gkeJobNodePool{
				Config: gkeNodePoolConfig{
					MachineType: "custom-c2-60",
					AdvancedMachineFeatures: &gkeAdvancedMachineFeatures{
						ThreadsPerCore: "2",
					},
				},
				InitialNodeCount: 1,
			},
			mockResponses: map[string][]shell.CommandResult{
				"gcloud compute machine-types describe custom-c2-60 --zone=us-central1-a --format=json": {
					{ExitCode: 0, Stdout: `{"guestCpus": 60, "memoryMb": 240000}`},
				},
			},
			wantCpus: 60, // Not halved!
			wantErr:  false,
		},
		{
			name: "ARM64 with threadsPerCore=1",
			np: gkeJobNodePool{
				Config: gkeNodePoolConfig{
					MachineType: "t2a-custom-16",
					AdvancedMachineFeatures: &gkeAdvancedMachineFeatures{
						ThreadsPerCore: "1",
					},
				},
				InitialNodeCount: 1,
			},
			mockResponses: map[string][]shell.CommandResult{
				"gcloud compute machine-types describe t2a-custom-16 --zone=us-central1-a --format=json": {
					{ExitCode: 0, Stdout: `{"guestCpus": 16, "memoryMb": 64000}`},
				},
			},
			wantCpus: 16, // Not halved because it's ARM!
			wantErr:  false,
		},
		{
			name: "Shared-core machine (e2-medium) treated as 1 vCPU per node",
			np: gkeJobNodePool{
				Config: gkeNodePoolConfig{
					MachineType: "e2-medium",
				},
				InitialNodeCount: 2,
			},
			mockResponses: map[string][]shell.CommandResult{
				"gcloud compute machine-types describe e2-medium --zone=us-central1-a --format=json": {
					{ExitCode: 0, Stdout: `{"guestCpus": 2, "memoryMb": 4096}`},
				},
			},
			wantCpus: 2, // 1 effective vCPU * 2 nodes
			wantErr:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockExecutor := NewMockExecutor(tt.mockResponses)
			orc := newTestGKEOrchestrator(mockExecutor)
			orc.projectID = "mock-project"
			orc.machineTypeToThreadsPerCore = make(map[string]string)
			if tt.np.Config.AdvancedMachineFeatures != nil {
				orc.machineTypeToThreadsPerCore[tt.np.Config.MachineType] = tt.np.Config.AdvancedMachineFeatures.ThreadsPerCore
			}

			cpus, _, _, _, _, _, _, err := orc.processNodePoolCapacity(tt.np, "us-central1-a", nil, nil)
			t.Logf("Test case %s: cpus=%d, err=%v", tt.name, cpus, err)

			if tt.wantErr {
				if err == nil {
					t.Errorf("Expected error, but got nil")
				}
			} else {
				if err != nil {
					t.Errorf("Unexpected error: %v", err)
				}
				if cpus != tt.wantCpus {
					t.Errorf("Expected cpus %d, got %d", tt.wantCpus, cpus)
				}
			}
		})
	}
}

func TestAutoDetectCPUNodePool(t *testing.T) {
	tests := []struct {
		name      string
		nodePools []gkeJobNodePool
		wantPool  string
	}{
		{
			name: "Single CPU pool (not matching expected names)",
			nodePools: []gkeJobNodePool{
				{Name: "system", Config: gkeNodePoolConfig{Taints: []gkeTaint{{Key: "components.gke.io/gke-managed-components", Value: "true"}}}},
				{Name: "cpu-pool", Config: gkeNodePoolConfig{}},
			},
			wantPool: "",
		},
		{
			name: "Single CPU pool (matching cpu-np)",
			nodePools: []gkeJobNodePool{
				{Name: "system", Config: gkeNodePoolConfig{Taints: []gkeTaint{{Key: "components.gke.io/gke-managed-components", Value: "true"}}}},
				{Name: "cpu-np", Config: gkeNodePoolConfig{}},
			},
			wantPool: "cpu-np",
		},
		{
			name: "Multiple CPU pools, prefer cpu-np",
			nodePools: []gkeJobNodePool{
				{Name: "system", Config: gkeNodePoolConfig{Taints: []gkeTaint{{Key: "components.gke.io/gke-managed-components", Value: "true"}}}},
				{Name: "my-cpu-pool", Config: gkeNodePoolConfig{}},
				{Name: "cpu-np", Config: gkeNodePoolConfig{}},
			},
			wantPool: "cpu-np",
		},
		{
			name: "Multiple CPU pools, prefer pathways-np",
			nodePools: []gkeJobNodePool{
				{Name: "system", Config: gkeNodePoolConfig{Taints: []gkeTaint{{Key: "components.gke.io/gke-managed-components", Value: "true"}}}},
				{Name: "my-cpu-pool", Config: gkeNodePoolConfig{}},
				{Name: "pathways-np", Config: gkeNodePoolConfig{}},
			},
			wantPool: "pathways-np",
		},
		{
			name: "Multiple CPU pools, return first matching",
			nodePools: []gkeJobNodePool{
				{Name: "system", Config: gkeNodePoolConfig{Taints: []gkeTaint{{Key: "components.gke.io/gke-managed-components", Value: "true"}}}},
				{Name: "pathways-np", Config: gkeNodePoolConfig{}},
				{Name: "cpu-np", Config: gkeNodePoolConfig{}},
			},
			wantPool: "pathways-np",
		},
		{
			name: "Ambiguous CPU pools (none matching preferred names)",
			nodePools: []gkeJobNodePool{
				{Name: "system", Config: gkeNodePoolConfig{Taints: []gkeTaint{{Key: "components.gke.io/gke-managed-components", Value: "true"}}}},
				{Name: "cpu-pool-1", Config: gkeNodePoolConfig{}},
				{Name: "cpu-pool-2", Config: gkeNodePoolConfig{}},
			},
			wantPool: "",
		},
		{
			name: "Exclude system pools by taint",
			nodePools: []gkeJobNodePool{
				{Name: "system", Config: gkeNodePoolConfig{Taints: []gkeTaint{{Key: "components.gke.io/gke-managed-components", Value: "true"}}}},
				{Name: "cpu-np", Config: gkeNodePoolConfig{}},
			},
			wantPool: "cpu-np",
		},
		{
			name: "Exclude pools with accelerators",
			nodePools: []gkeJobNodePool{
				{Name: "cpu-np", Config: gkeNodePoolConfig{}},
				{Name: "gpu-pool", Config: gkeNodePoolConfig{Accelerators: []gkeAccelerator{{AcceleratorType: "nvidia-l4"}}}},
			},
			wantPool: "cpu-np",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orc := newTestGKEOrchestrator(nil)
			orc.clusterDesc.NodePools = tt.nodePools

			got := orc.autoDetectCPUNodePool()
			if got != tt.wantPool {
				t.Errorf("autoDetectCPUNodePool() = %v, want %v", got, tt.wantPool)
			}
		})
	}
}

func TestPopulateClusterMetadata_NAPLimitsLoopOrder(t *testing.T) {
	setupMockMachineConfig(t)

	// Mock JSON with specific limit (nvidia-l4: 16) and generic limit (nvidia.com/gpu: 4).
	// The order doesn't matter now since we compute generic limits in a second pass.
	mockDescribeOutput := `{
		"locations": ["us-central1-a"],
		"nodePools": [],
		"autoscaling": {
			"enableNodeAutoprovisioning": true,
			"resourceLimits": [
				{
					"resourceType": "nvidia-l4",
					"maximum": "16"
				},
				{
					"resourceType": "nvidia.com/gpu",
					"maximum": "4"
				}
			]
		}
	}`

	mockResponses := map[string][]shell.CommandResult{
		"gcloud container clusters describe": {
			{
				ExitCode: 0,
				Stdout:   mockDescribeOutput,
			},
		},
	}

	orc := newTestGKEOrchestrator(NewMockExecutor(mockResponses))
	job := &orchestrator.JobDefinition{
		ProjectID:       "my-project",
		ClusterName:     "my-cluster",
		ClusterLocation: "us-central1-a",
	}

	_, err := orc.Initialize(job.ClusterName, job.ClusterLocation, job.ProjectID)
	if err != nil {
		t.Fatalf("Initialize failed: %v", err)
	}

	if err := orc.prepareClusterMetadata(job); err != nil {
		t.Fatalf("prepareClusterMetadata failed: %v", err)
	}
	if err := orc.ensureClusterCapacity(job.ClusterLocation); err != nil {
		t.Fatalf("ensureClusterCapacity failed: %v", err)
	}

	// The generic limit "nvidia.com/gpu" must be the MAXIMUM of specific limits (16), NOT overwritten by the lower generic limit (4)
	expectedGPULimit := int64(16)
	if limit := orc.napLimits["nvidia.com/gpu"]; limit != expectedGPULimit {
		t.Errorf("expected napLimits[nvidia.com/gpu] to be %d, got %d", expectedGPULimit, limit)
	}
}

func TestProcessNodePoolCapacity_FlavorsAndLabels(t *testing.T) {
	setupMockMachineConfig(t)

	tests := []struct {
		name                 string
		np                   gkeJobNodePool
		resolvedHeadNodePool string
		mockResponses        map[string][]shell.CommandResult
		wantFlavor           string
		wantLabels           map[string]string
		wantErr              bool
	}{
		{
			name: "CPU Pool (Non-head)",
			np: gkeJobNodePool{
				Name:             "cpu-np",
				Config:           gkeNodePoolConfig{MachineType: "n2-standard-8"},
				InitialNodeCount: 1,
			},
			mockResponses: map[string][]shell.CommandResult{
				"gcloud compute machine-types describe n2-standard-8 --zone=us-central1-a --format=json": {
					{ExitCode: 0, Stdout: `{"guestCpus": 8, "memoryMb": 32768}`},
				},
			},
			wantFlavor: "flavor-default",
			wantLabels: map[string]string{}, // flavor-default is generic across CPU pools and should NOT have gke-nodepool label
			wantErr:    false,
		},
		{
			name: "CPU Pool (Head)",
			np: gkeJobNodePool{
				Name:             "cpu-np",
				Config:           gkeNodePoolConfig{MachineType: "n2-standard-8"},
				InitialNodeCount: 1,
			},
			resolvedHeadNodePool: "cpu-np",
			mockResponses: map[string][]shell.CommandResult{
				"gcloud compute machine-types describe n2-standard-8 --zone=us-central1-a --format=json": {
					{ExitCode: 0, Stdout: `{"guestCpus": 8, "memoryMb": 32768}`},
				},
			},
			wantFlavor: "pathways-flavor",
			wantLabels: map[string]string{
				"cloud.google.com/gke-nodepool": "cpu-np",
			},
			wantErr: false,
		},
		{
			name: "TPU Pool with Topology",
			np: gkeJobNodePool{
				Name:             "tpu-np",
				Config:           gkeNodePoolConfig{MachineType: "ct5lp-hightpu-4t"},
				InitialNodeCount: 1,
				PlacementPolicy: &gkePlacementPolicy{
					TpuTopology: "2x2",
				},
			},
			mockResponses: map[string][]shell.CommandResult{
				"gcloud compute machine-types describe ct5lp-hightpu-4t --zone=us-central1-a --format=json": {
					{ExitCode: 0, Stdout: `{"guestCpus": 16, "memoryMb": 64000, "accelerators": [{"guestAcceleratorCount": 4, "guestAcceleratorType": "tpu-v5-lite-podslice"}]}`},
				},
			},
			wantFlavor: "flavor-tpu-v5-lite-podslice",
			wantLabels: map[string]string{
				"cloud.google.com/gke-tpu-accelerator": "tpu-v5-lite-podslice",
			},
			wantErr: false,
		},
		{
			name: "System Pool (Tainted)",
			np: gkeJobNodePool{
				Name:             "system-np",
				InitialNodeCount: 1,
				Config: gkeNodePoolConfig{
					MachineType: "n2-standard-8",
					Taints: []gkeTaint{
						{Key: "components.gke.io/gke-managed-components", Value: "true", Effect: "NoSchedule"},
					},
				},
			},
			mockResponses: map[string][]shell.CommandResult{
				"gcloud compute machine-types describe n2-standard-8 --zone=us-central1-a --format=json": {
					{ExitCode: 0, Stdout: `{"guestCpus": 8, "memoryMb": 32768}`},
				},
			},
			wantFlavor: "flavor-default",
			wantLabels: map[string]string{}, // Should NOT have gke-nodepool label
			wantErr:    false,
		},
		{
			name: "System Pool (Named system) - No taints, treated as workload pool",
			np: gkeJobNodePool{
				Name:             "system",
				InitialNodeCount: 1,
				Config: gkeNodePoolConfig{
					MachineType: "n2-standard-8",
				},
			},
			mockResponses: map[string][]shell.CommandResult{
				"gcloud compute machine-types describe n2-standard-8 --zone=us-central1-a --format=json": {
					{ExitCode: 0, Stdout: `{"guestCpus": 8, "memoryMb": 32768}`},
				},
			},
			wantFlavor: "flavor-default",
			wantLabels: map[string]string{}, // flavor-default is generic across CPU pools and should NOT have gke-nodepool label
			wantErr:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockExecutor := NewMockExecutor(tt.mockResponses)
			orc := newTestGKEOrchestrator(mockExecutor)
			orc.projectID = "mock-project"
			orc.resolvedHeadNodePool = tt.resolvedHeadNodePool

			_, _, _, _, flavor, labels, _, err := orc.processNodePoolCapacity(tt.np, "us-central1-a", nil, nil)

			if tt.wantErr {
				if err == nil {
					t.Errorf("Expected error, but got nil")
				}
				return
			}

			if err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}

			if flavor != tt.wantFlavor {
				t.Errorf("flavor = %q, want %q", flavor, tt.wantFlavor)
			}

			if len(labels) != len(tt.wantLabels) {
				t.Errorf("labels len = %d, want %d (labels: %+v)", len(labels), len(tt.wantLabels), labels)
			}
			for k, v := range tt.wantLabels {
				if labels[k] != v {
					t.Errorf("label %q = %q, want %q", k, labels[k], v)
				}
			}
		})
	}
}

func TestCalculateClusterCapacity_MultipleCPUPools(t *testing.T) {
	setupMockMachineConfig(t)
	mockResponses := map[string][]shell.CommandResult{
		"gcloud compute machine-types describe n2d-standard-2 --zone=us-central1-b --format=json": {
			{ExitCode: 0, Stdout: `{"guestCpus": 2, "memoryMb": 8192}`},
		},
		"gcloud compute machine-types describe c3d-standard-4 --zone=us-central1-b --format=json": {
			{ExitCode: 0, Stdout: `{"guestCpus": 4, "memoryMb": 16384}`},
		},
	}
	mockExecutor := NewMockExecutor(mockResponses)
	orc := newTestGKEOrchestrator(mockExecutor)
	orc.projectID = "test-project"

	cluster := gkeCluster{
		NodePools: []gkeJobNodePool{
			{
				Name:             "system",
				Config:           gkeNodePoolConfig{MachineType: "n2d-standard-2", Taints: []gkeTaint{{Key: "components.gke.io/gke-managed-components", Value: "true", Effect: "NoSchedule"}}},
				InitialNodeCount: 1,
			},
			{
				Name:             "debug",
				Config:           gkeNodePoolConfig{MachineType: "n2d-standard-2"},
				InitialNodeCount: 2,
			},
			{
				Name:             "local-ssd",
				Config:           gkeNodePoolConfig{MachineType: "n2d-standard-2"},
				InitialNodeCount: 1,
			},
			{
				Name:             "hp-pool",
				Config:           gkeNodePoolConfig{MachineType: "c3d-standard-4"},
				InitialNodeCount: 1,
			},
		},
	}

	cap, _, err := orc.calculateClusterCapacity(cluster, "us-central1-b")
	if err != nil {
		t.Fatalf("calculateClusterCapacity failed: %v", err)
	}

	// 2 debug nodes * 2 cpus + 1 local-ssd node * 2 cpus + 1 hp-pool node * 4 cpus = 10 cpus
	if cap.CPUs != 10 {
		t.Errorf("expected 10 CPUs total, got %d", cap.CPUs)
	}
	// 2*8GB + 1*8GB + 1*16GB = 40GB
	if cap.MemoryGi != 40 {
		t.Errorf("expected 40 GiB total memory, got %d", cap.MemoryGi)
	}

	defaultFlavor, exists := cap.Flavors["flavor-default"]
	if !exists {
		t.Fatalf("expected flavor-default to exist in calculated flavors")
	}
	if defaultFlavor.CPUs != 10 {
		t.Errorf("expected flavor-default to have 10 CPUs, got %d", defaultFlavor.CPUs)
	}
	// Verify flavor-default has NO cloud.google.com/gke-nodepool label!
	if npLabel, ok := defaultFlavor.NodeLabels["cloud.google.com/gke-nodepool"]; ok {
		t.Errorf("expected flavor-default not to have cloud.google.com/gke-nodepool label, but got %q", npLabel)
	}
}

func TestPopulateClusterMetadata_PathwaysHeadNodePoolPreflight(t *testing.T) {
	setupMockMachineConfig(t)

	tests := []struct {
		name         string
		pools        []gkeJobNodePool
		headNodePool string
		wantErr      string
		forbidErr    string
	}{
		{
			name: "non-existent --pathways-head-np fails fast",
			pools: []gkeJobNodePool{{
				Name:             "cpu-np",
				InitialNodeCount: 1,
				Config:           gkeNodePoolConfig{MachineType: "n2-standard-8"},
			}},
			headNodePool: "missing-pool",
			wantErr:      "Pathways head node pool 'missing-pool' not found in cluster 'test-cluster' (available node pools: cpu-np)",
		},
		{
			name: "non-existent --pathways-head-np omits available node pools when none qualify",
			pools: []gkeJobNodePool{{
				Name:             "tpu-np",
				InitialNodeCount: 1,
				Config:           gkeNodePoolConfig{MachineType: "ct6e-standard-4t"},
			}},
			headNodePool: "missing-pool",
			wantErr:      "Pathways head node pool 'missing-pool' not found in cluster 'test-cluster'.",
			forbidErr:    "available node pools",
		},
		{
			name: "system pool --pathways-head-np fails fast with system pool error",
			pools: []gkeJobNodePool{{
				Name:             "default-pool",
				InitialNodeCount: 1,
				Config: gkeNodePoolConfig{
					MachineType: "n2-standard-8",
					Taints:      []gkeTaint{{Key: "components.gke.io/gke-managed-components", Value: "true", Effect: "NoSchedule"}},
				},
			}},
			headNodePool: "default-pool",
			wantErr:      "Pathways head node pool 'default-pool' in cluster 'test-cluster' is a GKE system node pool",
		},
		{
			name: "non-CPU --pathways-head-np fails fast",
			pools: []gkeJobNodePool{{
				Name:             "tpu-np",
				InitialNodeCount: 1,
				Config:           gkeNodePoolConfig{MachineType: "ct6e-standard-4t"},
			}},
			headNodePool: "tpu-np",
			wantErr:      "Pathways head node pool 'tpu-np' in cluster 'test-cluster' is not a CPU node pool",
		},
		{
			name: "0-node cpu-np with autoscaling disabled fails fast",
			pools: []gkeJobNodePool{{
				Name:             "cpu-np",
				InitialNodeCount: 0,
				Autoscaling:      gkeAutoscaling{Enabled: false},
				Config:           gkeNodePoolConfig{MachineType: "n2-standard-8"},
			}},
			wantErr: "Pathways head node pool 'cpu-np' in cluster 'test-cluster' has 0 nodes and autoscaling is disabled",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orc := newTestGKEOrchestrator(NewMockExecutor(nil))
			orc.clusterDesc = gkeCluster{NodePools: tt.pools}
			job := &orchestrator.JobDefinition{
				ClusterName:     "test-cluster",
				ClusterLocation: "us-central1-a",
				IsPathwaysJob:   true,
				Pathways:        orchestrator.PathwaysJobDefinition{HeadNodePool: tt.headNodePool},
			}
			err := orc.prepareClusterMetadata(job)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("unexpected error message: %v", err)
			}
			if tt.forbidErr != "" && strings.Contains(err.Error(), tt.forbidErr) {
				t.Errorf("did not expect %q in error, got: %v", tt.forbidErr, err)
			}
		})
	}
}

func TestPopulateClusterMetadata_PathwaysHeadNodePoolCapacity(t *testing.T) {
	setupMockMachineConfig(t)

	t.Run("scale-to-zero cpu-np with autoscaling enabled (min=0, max>0) succeeds and creates pathways-flavor", func(t *testing.T) {
		orc := newTestGKEOrchestrator(NewMockExecutor(nil))
		orc.machineCapCache["n2-standard-16:us-central1-a"] = MachineTypeCap{GuestCpus: 16, MemoryMb: 65536}
		orc.clusterDesc = gkeCluster{
			NodePools: []gkeJobNodePool{{
				Name:             "cpu-np",
				InitialNodeCount: 0,
				Autoscaling:      gkeAutoscaling{Enabled: true, MinNodeCount: 0, MaxNodeCount: 16},
				Config:           gkeNodePoolConfig{MachineType: "n2-standard-16"},
			}},
		}
		job := &orchestrator.JobDefinition{
			ClusterName:     "test-cluster",
			ClusterLocation: "us-central1-a",
			IsPathwaysJob:   true,
		}
		if err := orc.prepareClusterMetadata(job); err != nil {
			t.Fatalf("prepareClusterMetadata() err = %v", err)
		}
		if err := orc.ensureClusterCapacity(job.ClusterLocation); err != nil {
			t.Fatalf("expected scale-to-zero head node pool to succeed, got error: %v", err)
		}
		pwFlavor, ok := orc.capacity.Flavors["pathways-flavor"]
		if !ok {
			t.Fatalf("expected pathways-flavor to be populated in cluster capacity, got flavors: %+v", orc.capacity.Flavors)
		}
		if pwFlavor.NodeLabels["cloud.google.com/gke-nodepool"] != "cpu-np" {
			t.Errorf("expected pathways-flavor nodepool label 'cpu-np', got %q", pwFlavor.NodeLabels["cloud.google.com/gke-nodepool"])
		}
	})

	t.Run("autoDetectCPUNodePool prefers pool with capacity over 0-node disabled pool", func(t *testing.T) {
		orc := newTestGKEOrchestrator(NewMockExecutor(nil))
		orc.clusterDesc = gkeCluster{
			NodePools: []gkeJobNodePool{
				{
					Name:             "cpu-np",
					InitialNodeCount: 0,
					Autoscaling:      gkeAutoscaling{Enabled: false},
					Config:           gkeNodePoolConfig{MachineType: "n2-standard-8"},
				},
				{
					Name:             "pathways-np",
					InitialNodeCount: 1,
					Config:           gkeNodePoolConfig{MachineType: "n2-standard-16"},
				},
			},
		}
		if got := orc.autoDetectCPUNodePool(); got != "pathways-np" {
			t.Errorf("autoDetectCPUNodePool() = %q, want 'pathways-np'", got)
		}
	})
}

func TestPopulateClusterMetadata_ResetsStateAcrossSubmissions(t *testing.T) {
	orc := newTestGKEOrchestrator(nil)
	orc.clusterZones = []string{"us-central1-a"}
	orc.machineCapCache = map[string]MachineTypeCap{
		"n2d-standard-64:us-central1-a": {GuestCpus: 64, MemoryMb: 262144},
		"n1-standard-8:us-central1-a":   {GuestCpus: 8, MemoryMb: 30720},
	}

	orc.clusterDesc = gkeCluster{
		NodePools: []gkeJobNodePool{
			{Name: "cpu-np", InitialNodeCount: 1, Config: gkeNodePoolConfig{MachineType: "n2d-standard-64"}},
			{
				Name:             "gpu-np",
				InitialNodeCount: 1,
				Config: gkeNodePoolConfig{
					MachineType:  "n1-standard-8",
					Accelerators: []gkeAccelerator{{AcceleratorType: "nvidia-tesla-t4", AcceleratorCount: "1"}},
				},
			},
		},
	}
	pwJob := orchestrator.JobDefinition{ClusterName: "c1", ClusterLocation: "us-central1-a", IsPathwaysJob: true}
	if err := orc.prepareClusterMetadata(&pwJob); err != nil {
		t.Fatalf("prepareClusterMetadata(pathways) err = %v", err)
	}
	if err := orc.ensureClusterCapacity(pwJob.ClusterLocation); err != nil {
		t.Fatalf("ensureClusterCapacity(pathways) err = %v", err)
	}
	if orc.resolvedHeadNodePool != "cpu-np" || orc.acceleratorToMachineType["nvidia-tesla-t4"] != "n1-standard-8" {
		t.Fatalf("expected pathways head pool and attached GPU map to be populated, got head=%q accel=%v", orc.resolvedHeadNodePool, orc.acceleratorToMachineType)
	}

	orc.clusterDesc = gkeCluster{
		NodePools: []gkeJobNodePool{
			{Name: "cpu-np", InitialNodeCount: 1, Config: gkeNodePoolConfig{MachineType: "n2d-standard-64"}},
		},
	}
	cpuJob := orchestrator.JobDefinition{ClusterName: "c2", ClusterLocation: "us-central1-a", IsPathwaysJob: false}
	if err := orc.prepareClusterMetadata(&cpuJob); err != nil {
		t.Fatalf("prepareClusterMetadata(cpu) err = %v", err)
	}
	if err := orc.ensureClusterCapacity(cpuJob.ClusterLocation); err != nil {
		t.Fatalf("ensureClusterCapacity(cpu) err = %v", err)
	}
	if orc.resolvedHeadNodePool != "" {
		t.Errorf("resolvedHeadNodePool = %q, want empty after non-Pathways submission", orc.resolvedHeadNodePool)
	}
	if len(orc.acceleratorToMachineType) != 0 {
		t.Errorf("acceleratorToMachineType = %v, want empty after CPU-only cluster submission", orc.acceleratorToMachineType)
	}
}

type countingMachineTypeClient struct {
	mu     sync.Mutex
	calls  map[string]int
	total  atomic.Int32
	lookup func(project, zone, machineType string) (*compute.MachineType, error)
}

func (c *countingMachineTypeClient) GetMachineType(project, zone, machineType string) (*compute.MachineType, error) {
	c.total.Add(1)
	c.mu.Lock()
	if c.calls == nil {
		c.calls = make(map[string]int)
	}
	c.calls[machineType]++
	c.mu.Unlock()
	if c.lookup != nil {
		return c.lookup(project, zone, machineType)
	}
	return &compute.MachineType{Name: machineType, GuestCpus: 16, MemoryMb: 65536}, nil
}

func TestPrepareClusterMetadata_ZeroMachineTypeAPICalls(t *testing.T) {
	setupMockMachineConfig(t)
	mtClient := &countingMachineTypeClient{
		lookup: func(_, _, mt string) (*compute.MachineType, error) {
			t.Errorf("prepareClusterMetadata must not call GetMachineType (called for %q)", mt)
			return nil, errors.New("unexpected API call")
		},
	}
	orc := newTestGKEOrchestrator(NewMockExecutor(nil))
	orc.projectID = "test-proj"
	orc.machineTypeClient = mtClient
	orc.clusterDesc = gkeCluster{
		Locations: []string{"us-central1-a"},
		NodePools: []gkeJobNodePool{
			{
				Name:             "system-pool",
				InitialNodeCount: 2,
				Config: gkeNodePoolConfig{
					MachineType:    "e2-standard-8",
					ServiceAccount: "sys@test-proj.iam.gserviceaccount.com",
					Taints:         []gkeTaint{{Key: "components.gke.io/gke-managed-components", Value: "true", Effect: "NoSchedule"}},
				},
			},
			{
				Name:             "cpu-np",
				InitialNodeCount: 2,
				Config: gkeNodePoolConfig{
					MachineType:             "n2-standard-32",
					ServiceAccount:          "cpu-sa@test-proj.iam.gserviceaccount.com",
					AdvancedMachineFeatures: &gkeAdvancedMachineFeatures{ThreadsPerCore: "1"},
				},
			},
			{
				Name:             "gpu-np",
				InitialNodeCount: 1,
				Config: gkeNodePoolConfig{
					MachineType:    "g2-standard-48",
					ServiceAccount: "gpu-sa@test-proj.iam.gserviceaccount.com",
					Accelerators:   []gkeAccelerator{{AcceleratorType: "nvidia-l4", AcceleratorCount: "4"}},
				},
			},
			{
				Name:             "tpu-np",
				InitialNodeCount: 4,
				Config:           gkeNodePoolConfig{MachineType: "ct6e-standard-4t"},
			},
		},
	}

	job := &orchestrator.JobDefinition{
		ClusterName:     "test-cluster",
		ClusterLocation: "us-central1-a",
		IsPathwaysJob:   true,
	}
	if err := orc.prepareClusterMetadata(job); err != nil {
		t.Fatalf("prepareClusterMetadata() err = %v", err)
	}
	if got := mtClient.total.Load(); got != 0 {
		t.Errorf("GetMachineType calls = %d, want 0", got)
	}
	if orc.capacityResolved {
		t.Errorf("prepareClusterMetadata must keep capacityResolved=false")
	}
	if job.Pathways.HeadNodePool != "cpu-np" || orc.resolvedHeadNodePool != "cpu-np" {
		t.Errorf("resolved HeadNodePool = (%q, %q), want cpu-np", job.Pathways.HeadNodePool, orc.resolvedHeadNodePool)
	}
	if got := orc.machineTypeToThreadsPerCore["n2-standard-32"]; got != "1" {
		t.Errorf("threadsPerCore[n2-standard-32] = %q, want 1", got)
	}
	if got := orc.acceleratorToMachineType["nvidia-l4"]; got != "g2-standard-48" {
		t.Errorf("acceleratorToMachineType[nvidia-l4] = %q, want g2-standard-48", got)
	}
	wantSAs := []string{"cpu-sa@test-proj.iam.gserviceaccount.com", "gpu-sa@test-proj.iam.gserviceaccount.com"}
	if !slices.Equal(orc.nodePoolSAs, wantSAs) {
		t.Errorf("nodePoolSAs = %v, want %v (system pool SA excluded)", orc.nodePoolSAs, wantSAs)
	}
}

func TestCalculateClusterCapacity_ConcurrentPrefetchDeduplicates(t *testing.T) {
	setupMockMachineConfig(t)
	mtClient := &countingMachineTypeClient{
		lookup: func(_, _, mt string) (*compute.MachineType, error) {
			switch mt {
			case "n2-standard-32":
				return &compute.MachineType{Name: mt, GuestCpus: 32, MemoryMb: 131072}, nil
			case "ct6e-standard-4t":
				return &compute.MachineType{Name: mt, GuestCpus: 112, MemoryMb: 196608, Accelerators: []*compute.MachineTypeAccelerators{{GuestAcceleratorCount: 4, GuestAcceleratorType: "tpu-v6e-slice"}}}, nil
			case "a3-highgpu-8g":
				return &compute.MachineType{Name: mt, GuestCpus: 208, MemoryMb: 1914880, Accelerators: []*compute.MachineTypeAccelerators{{GuestAcceleratorCount: 8, GuestAcceleratorType: "nvidia-h100-80gb"}}}, nil
			default:
				return nil, fmt.Errorf("unexpected machine type %q", mt)
			}
		},
	}
	orc := newTestGKEOrchestrator(NewMockExecutor(nil))
	orc.projectID = "test-proj"
	orc.machineTypeClient = mtClient
	orc.clusterDesc = gkeCluster{
		Locations: []string{"us-central1-a"},
		NodePools: []gkeJobNodePool{
			{Name: "cpu-1", InitialNodeCount: 2, Config: gkeNodePoolConfig{MachineType: "n2-standard-32"}},
			{Name: "cpu-2", InitialNodeCount: 3, Config: gkeNodePoolConfig{MachineType: "n2-standard-32"}},
			{Name: "tpu-1", InitialNodeCount: 4, Config: gkeNodePoolConfig{MachineType: "ct6e-standard-4t"}},
			{Name: "tpu-2", InitialNodeCount: 4, Config: gkeNodePoolConfig{MachineType: "ct6e-standard-4t"}},
			{Name: "gpu-1", InitialNodeCount: 1, Config: gkeNodePoolConfig{MachineType: "a3-highgpu-8g"}},
		},
	}

	job := &orchestrator.JobDefinition{ClusterName: "clus", ClusterLocation: "us-central1-a"}
	if err := orc.prepareClusterMetadata(job); err != nil {
		t.Fatalf("prepareClusterMetadata() err = %v", err)
	}
	if err := orc.ensureClusterCapacity("us-central1-a"); err != nil {
		t.Fatalf("ensureClusterCapacity() err = %v", err)
	}
	// Second call must be a cached no-op.
	if err := orc.ensureClusterCapacity("us-central1-a"); err != nil {
		t.Fatalf("second ensureClusterCapacity() err = %v", err)
	}
	for _, mt := range []string{"n2-standard-32", "ct6e-standard-4t", "a3-highgpu-8g"} {
		if got := mtClient.calls[mt]; got != 1 {
			t.Errorf("GetMachineType(%q) calls = %d, want 1 (deduplicated)", mt, got)
		}
	}
	if got := orc.acceleratorToMachineType["nvidia-h100-80gb"]; got != "a3-highgpu-8g" {
		t.Errorf("acceleratorToMachineType[nvidia-h100-80gb] = %q, want a3-highgpu-8g", got)
	}
}

func TestCalculateClusterCapacity_ErrorRollbackPreservesMetadata(t *testing.T) {
	setupMockMachineConfig(t)
	mtClient := &countingMachineTypeClient{
		lookup: func(_, _, mt string) (*compute.MachineType, error) {
			if mt == "broken-machine" {
				return nil, errors.New("GCE quota exceeded")
			}
			return &compute.MachineType{Name: mt, GuestCpus: 32, MemoryMb: 131072}, nil
		},
	}
	orc := newTestGKEOrchestrator(NewMockExecutor(nil))
	orc.projectID = "test-proj"
	orc.machineTypeClient = mtClient
	// Put broken-pool BEFORE good-gpu so the capacity loop fails before touching good-gpu,
	// proving rollback restores prior maps rather than merely retaining a partial re-population.
	orc.clusterDesc = gkeCluster{
		Locations: []string{"us-central1-a"},
		NodePools: []gkeJobNodePool{
			{
				Name:             "broken-pool",
				InitialNodeCount: 1,
				Config:           gkeNodePoolConfig{MachineType: "broken-machine"},
			},
			{
				Name:             "good-gpu",
				InitialNodeCount: 1,
				Config: gkeNodePoolConfig{
					MachineType:             "g2-standard-48",
					Accelerators:            []gkeAccelerator{{AcceleratorType: "nvidia-l4", AcceleratorCount: "4"}},
					AdvancedMachineFeatures: &gkeAdvancedMachineFeatures{ThreadsPerCore: "1"},
				},
			},
		},
	}

	job := &orchestrator.JobDefinition{ClusterName: "clus", ClusterLocation: "us-central1-a"}
	if err := orc.prepareClusterMetadata(job); err != nil {
		t.Fatalf("prepareClusterMetadata() err = %v", err)
	}
	err := orc.ensureClusterCapacity("us-central1-a")
	if err == nil || !strings.Contains(err.Error(), "GCE quota exceeded") {
		t.Fatalf("ensureClusterCapacity() err = %v, want GCE quota exceeded error", err)
	}
	if got := mtClient.calls["broken-machine"]; got != 1 {
		t.Errorf("GetMachineType(broken-machine) calls = %d, want 1 (prefetch error reused without duplicate call)", got)
	}
	if orc.capacityResolved {
		t.Errorf("capacityResolved must stay false after failed ensureClusterCapacity")
	}
	if got := orc.acceleratorToMachineType["nvidia-l4"]; got != "g2-standard-48" {
		t.Errorf("prior acceleratorToMachineType entry corrupted: got %q, want g2-standard-48", got)
	}
	if got := orc.machineTypeToThreadsPerCore["g2-standard-48"]; got != "1" {
		t.Errorf("prior machineTypeToThreadsPerCore entry corrupted: got %q, want 1", got)
	}
}

func TestEnsureClusterCapacity_EdgeBranches(t *testing.T) {
	setupMockMachineConfig(t)

	t.Run("empty location falls back to capacityLocation", func(t *testing.T) {
		var gotZone string
		mtClient := &countingMachineTypeClient{
			lookup: func(_, zone, mt string) (*compute.MachineType, error) {
				gotZone = zone
				return &compute.MachineType{Name: mt, GuestCpus: 16, MemoryMb: 65536}, nil
			},
		}
		orc := newTestGKEOrchestrator(NewMockExecutor(nil))
		orc.projectID = "test-proj"
		orc.machineTypeClient = mtClient
		orc.clusterDesc = gkeCluster{
			NodePools: []gkeJobNodePool{{Name: "cpu-np", InitialNodeCount: 1, Config: gkeNodePoolConfig{MachineType: "n2-standard-16"}}},
		}
		if err := orc.prepareClusterMetadata(&orchestrator.JobDefinition{ClusterLocation: "us-central1-b"}); err != nil {
			t.Fatalf("prepareClusterMetadata() err = %v", err)
		}
		if err := orc.ensureClusterCapacity(""); err != nil {
			t.Fatalf("ensureClusterCapacity(\"\") err = %v", err)
		}
		if gotZone != "us-central1-b" {
			t.Errorf("GetMachineType zone = %q, want us-central1-b", gotZone)
		}
	})

	t.Run("pre-populated Flavors skips API call and marks resolved", func(t *testing.T) {
		mtClient := &countingMachineTypeClient{}
		orc := newTestGKEOrchestrator(NewMockExecutor(nil))
		orc.machineTypeClient = mtClient
		orc.capacity = ClusterCapacity{Flavors: map[string]FlavorCapacity{"flavor-default": {CPUs: 8}}}
		orc.clusterDesc = gkeCluster{
			NodePools: []gkeJobNodePool{{Name: "cpu-np", InitialNodeCount: 1, Config: gkeNodePoolConfig{MachineType: "n2-standard-8"}}},
		}
		if err := orc.ensureClusterCapacity("us-central1-a"); err != nil {
			t.Fatalf("ensureClusterCapacity() err = %v", err)
		}
		if !orc.capacityResolved || mtClient.total.Load() != 0 {
			t.Errorf("resolved=%v calls=%d, want true and 0", orc.capacityResolved, mtClient.total.Load())
		}
	})

	t.Run("empty node pools without NAP skips API call and marks resolved", func(t *testing.T) {
		mtClient := &countingMachineTypeClient{}
		orc := newTestGKEOrchestrator(NewMockExecutor(nil))
		orc.machineTypeClient = mtClient
		if err := orc.ensureClusterCapacity("us-central1-a"); err != nil {
			t.Fatalf("ensureClusterCapacity() err = %v", err)
		}
		if !orc.capacityResolved || mtClient.total.Load() != 0 {
			t.Errorf("resolved=%v calls=%d, want true and 0", orc.capacityResolved, mtClient.total.Load())
		}
	})
}

func startConcurrencyBarrier(t *testing.T, width, capacity int) (entered chan struct{}, release <-chan struct{}, done <-chan struct{}) {
	t.Helper()
	entered = make(chan struct{}, capacity)
	rel := make(chan struct{})
	dn := make(chan struct{})
	t.Cleanup(func() { close(dn) })
	go func() {
		for range width {
			select {
			case <-entered:
			case <-dn:
				return
			}
		}
		close(rel)
	}()
	return entered, rel, dn
}

func updateMaxAtomic(maxVal *atomic.Int32, cur int32) {
	for {
		prev := maxVal.Load()
		if cur <= prev || maxVal.CompareAndSwap(prev, cur) {
			return
		}
	}
}

func TestPrefetchPoolMachineCapabilities_ConcurrencyBoundAndLogOrder(t *testing.T) {
	setupMockMachineConfig(t)
	var inflight, maxInflight atomic.Int32
	entered, release, done := startConcurrencyBarrier(t, maxMachineCapConcurrency, 12)

	mtClient := &countingMachineTypeClient{
		lookup: func(_, _, mt string) (*compute.MachineType, error) {
			cur := inflight.Add(1)
			defer inflight.Add(-1)
			updateMaxAtomic(&maxInflight, cur)
			entered <- struct{}{}
			select {
			case <-release:
			case <-done:
			}
			return &compute.MachineType{Name: mt, GuestCpus: 16, MemoryMb: 65536}, nil
		},
	}
	zones := []string{"us-central1-a", "us-central1-b", "us-central1-c"}
	pools := make([]gkeJobNodePool, 12)
	for i := range pools {
		pools[i] = gkeJobNodePool{
			Name:             fmt.Sprintf("pool-%02d", i),
			InitialNodeCount: 1,
			Locations:        []string{zones[i%len(zones)]},
			Config:           gkeNodePoolConfig{MachineType: fmt.Sprintf("n2-standard-%d", i+2)},
		}
	}
	orc := newTestGKEOrchestrator(NewMockExecutor(nil))
	orc.projectID = "test-proj"
	orc.machineTypeClient = mtClient
	orc.clusterDesc = gkeCluster{
		Locations: zones,
		NodePools: pools,
	}

	snap, restore := logging.CaptureForTesting(t)
	defer restore()
	if err := orc.prepareClusterMetadata(&orchestrator.JobDefinition{ClusterLocation: "us-central1"}); err != nil {
		t.Fatalf("prepareClusterMetadata() err = %v", err)
	}
	if err := orc.ensureClusterCapacity("us-central1"); err != nil {
		t.Fatalf("ensureClusterCapacity() err = %v", err)
	}
	if got := maxInflight.Load(); got != maxMachineCapConcurrency {
		t.Errorf("max concurrent GetMachineType calls = %d, want %d", got, maxMachineCapConcurrency)
	}
	if got := mtClient.total.Load(); got != 12 {
		t.Errorf("total GetMachineType calls = %d, want 12", got)
	}
	out, _ := snap()
	assertDiscoveryLogsInOrder(t, out, len(pools), zones)
}

func assertDiscoveryLogsInOrder(t *testing.T, out string, poolCount int, zones []string) {
	t.Helper()
	lastIdx := -1
	for i := range poolCount {
		wantLine := fmt.Sprintf("Discovered machine capabilities for n2-standard-%d in zone %s", i+2, zones[i%len(zones)])
		idx := strings.Index(out, wantLine)
		if idx < 0 {
			t.Errorf("missing expected discovery log %q in:\n%s", wantLine, out)
			continue
		}
		if idx <= lastIdx {
			t.Errorf("discovery log %q appeared out of order (idx=%d <= prev=%d)", wantLine, idx, lastIdx)
		}
		lastIdx = idx
	}
}

func TestPrepareClusterMetadata_FiltersDefaultSAZeroNodesAndSeedsIntegratedAccelerators(t *testing.T) {
	setupMockMachineConfig(t)
	mtClient := &countingMachineTypeClient{}
	orc := newTestGKEOrchestrator(NewMockExecutor(nil))
	orc.machineTypeClient = mtClient
	orc.clusterDesc = gkeCluster{
		NodePools: []gkeJobNodePool{
			{
				Name:             "zero-gpu",
				InitialNodeCount: 0,
				Config: gkeNodePoolConfig{
					MachineType:    "g2-standard-48",
					ServiceAccount: "default",
					Accelerators:   []gkeAccelerator{{AcceleratorType: "nvidia-l4", AcceleratorCount: "4"}},
				},
			},
			{
				Name:             "tpu-v6e",
				InitialNodeCount: 1,
				Config: gkeNodePoolConfig{
					MachineType:    "ct6e-standard-4t",
					ServiceAccount: "default",
				},
			},
			{
				Name:             "h100-pool",
				InitialNodeCount: 1,
				Config: gkeNodePoolConfig{
					MachineType:    "a3-highgpu-8g",
					ServiceAccount: "custom-sa@proj.iam.gserviceaccount.com",
				},
			},
		},
	}

	if err := orc.prepareClusterMetadata(&orchestrator.JobDefinition{ClusterLocation: "us-central1-a"}); err != nil {
		t.Fatalf("prepareClusterMetadata() err = %v", err)
	}
	if mtClient.total.Load() != 0 {
		t.Errorf("prepareClusterMetadata made %d GetMachineType calls, want 0", mtClient.total.Load())
	}
	if _, ok := orc.acceleratorToMachineType["nvidia-l4"]; ok {
		t.Errorf("0-node pool accelerator must not be seeded: %v", orc.acceleratorToMachineType)
	}
	if got := orc.acceleratorToMachineType["tpu-v6e-slice"]; got != "ct6e-standard-4t" {
		t.Errorf("acceleratorToMachineType[tpu-v6e-slice] = %q, want ct6e-standard-4t", got)
	}
	if got := orc.acceleratorToMachineType["nvidia-h100-80gb"]; got != "a3-highgpu-8g" {
		t.Errorf("acceleratorToMachineType[nvidia-h100-80gb] = %q, want a3-highgpu-8g", got)
	}
	wantSAs := []string{"custom-sa@proj.iam.gserviceaccount.com"}
	if !slices.Equal(orc.nodePoolSAs, wantSAs) {
		t.Errorf("nodePoolSAs = %v, want %v ('default' SA excluded)", orc.nodePoolSAs, wantSAs)
	}
}

func TestGetNodeCount_PerPoolLocationsAndTotalMaxNodeCount(t *testing.T) {
	orc := newTestGKEOrchestrator(NewMockExecutor(nil))
	orc.clusterZones = []string{"us-central1-a", "us-central1-b", "us-central1-c"}

	tests := []struct {
		name string
		np   gkeJobNodePool
		want int
	}{
		{
			name: "1-zone pool in 3-zone regional cluster uses pool locations not clusterZones",
			np: gkeJobNodePool{
				InitialNodeCount: 4,
				Locations:        []string{"us-central1-a"},
			},
			want: 4,
		},
		{
			name: "pool without explicit Locations inherits clusterZones",
			np: gkeJobNodePool{
				InitialNodeCount: 4,
			},
			want: 12,
		},
		{
			name: "autoscaling TotalMaxNodeCount is already cluster-wide",
			np: gkeJobNodePool{
				InitialNodeCount: 1,
				Locations:        []string{"us-central1-a", "us-central1-b"},
				Autoscaling:      gkeAutoscaling{Enabled: true, TotalMaxNodeCount: 5, MaxNodeCount: 10},
			},
			want: 5,
		},
		{
			name: "autoscaling per-zone MaxNodeCount multiplies by pool locations",
			np: gkeJobNodePool{
				InitialNodeCount: 1,
				Locations:        []string{"us-central1-a", "us-central1-b"},
				Autoscaling:      gkeAutoscaling{Enabled: true, MaxNodeCount: 2},
			},
			want: 4,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := orc.getNodeCount(tt.np); got != tt.want {
				t.Errorf("getNodeCount() = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestCalculateClusterCapacity_ZeroPoolMixedThreadsPerCoreAndAtomicNAPFailure(t *testing.T) {
	setupMockMachineConfig(t)

	t.Run("zero-node pool does not pollute flavor-default or clobber existing NodeLabels", func(t *testing.T) {
		mtClient := &countingMachineTypeClient{
			lookup: func(_, _, mt string) (*compute.MachineType, error) {
				return &compute.MachineType{Name: mt, GuestCpus: 16, MemoryMb: 65536}, nil
			},
		}
		orc := newTestGKEOrchestrator(NewMockExecutor(nil))
		orc.projectID = "test-proj"
		orc.machineTypeClient = mtClient
		orc.resolvedHeadNodePool = "head-pool"
		cluster := gkeCluster{
			Locations: []string{"us-central1-a"},
			NodePools: []gkeJobNodePool{
				{Name: "zero-cpu", InitialNodeCount: 0, Config: gkeNodePoolConfig{MachineType: "n2-standard-16"}},
				{Name: "head-pool", InitialNodeCount: 1, Config: gkeNodePoolConfig{MachineType: "n2-standard-16"}},
			},
		}
		cap, _, err := orc.calculateClusterCapacity(cluster, "us-central1-a")
		if err != nil {
			t.Fatalf("calculateClusterCapacity() err = %v", err)
		}
		if _, ok := cap.Flavors["flavor-default"]; ok {
			t.Errorf("zero-node pool must not create empty flavor-default, got %+v", cap.Flavors)
		}
		headFlavor, ok := cap.Flavors["pathways-flavor"]
		if !ok || headFlavor.NodeLabels["cloud.google.com/gke-nodepool"] != "head-pool" || headFlavor.CPUs != 16 {
			t.Errorf("pathways-flavor = %+v (ok=%v), want CPUs=16 with gke-nodepool label", headFlavor, ok)
		}
	})

	t.Run("mixed threadsPerCore across pools with same machine type uses each pool's own setting", func(t *testing.T) {
		mtClient := &countingMachineTypeClient{
			lookup: func(_, _, mt string) (*compute.MachineType, error) {
				return &compute.MachineType{Name: mt, GuestCpus: 16, MemoryMb: 65536}, nil
			},
		}
		orc := newTestGKEOrchestrator(NewMockExecutor(nil))
		orc.projectID = "test-proj"
		orc.machineTypeClient = mtClient
		cluster := gkeCluster{
			Locations: []string{"us-central1-a"},
			NodePools: []gkeJobNodePool{
				{
					Name:             "smt-off",
					InitialNodeCount: 1,
					Config: gkeNodePoolConfig{
						MachineType:             "n2-standard-16",
						AdvancedMachineFeatures: &gkeAdvancedMachineFeatures{ThreadsPerCore: "1"},
					},
				},
				{
					Name:             "smt-on",
					InitialNodeCount: 1,
					Config: gkeNodePoolConfig{
						MachineType:             "n2-standard-16",
						AdvancedMachineFeatures: &gkeAdvancedMachineFeatures{ThreadsPerCore: "2"},
					},
				},
			},
		}
		cap, _, err := orc.calculateClusterCapacity(cluster, "us-central1-a")
		if err != nil {
			t.Fatalf("calculateClusterCapacity() err = %v", err)
		}
		if cap.CPUs != 24 {
			t.Errorf("cap.CPUs = %d, want 24 (8 from ThreadsPerCore=1 + 16 from ThreadsPerCore=2)", cap.CPUs)
		}
	})

	t.Run("populateNAPFlavors failure does not mutate existing orchestrator maps", func(t *testing.T) {
		mtClient := &countingMachineTypeClient{
			lookup: func(_, _, mt string) (*compute.MachineType, error) {
				return &compute.MachineType{Name: mt, GuestCpus: 16, MemoryMb: 65536}, nil
			},
		}
		orc := newTestGKEOrchestrator(NewMockExecutor(nil))
		orc.projectID = "test-proj"
		orc.machineTypeClient = mtClient
		orc.napEnabled = true
		orc.napLimits = map[string]int64{"unknown-accel": 4}
		orc.acceleratorToMachineType = map[string]string{"nvidia-h100-80gb": "a3-highgpu-8g"}
		orc.machineTypeToThreadsPerCore = map[string]string{"n2-standard-16": "1"}

		cluster := gkeCluster{
			Locations: []string{"us-central1-a"},
			NodePools: []gkeJobNodePool{
				{Name: "cpu-pool", InitialNodeCount: 1, Config: gkeNodePoolConfig{MachineType: "n2-standard-16"}},
			},
		}
		if _, _, err := orc.calculateClusterCapacity(cluster, "us-central1-a"); err == nil || !strings.Contains(err.Error(), "unknown accelerator label") {
			t.Fatalf("calculateClusterCapacity() err = %v, want unknown accelerator label error", err)
		}
		if orc.acceleratorToMachineType["nvidia-h100-80gb"] != "a3-highgpu-8g" {
			t.Errorf("acceleratorToMachineType mutated on failure: %v", orc.acceleratorToMachineType)
		}
		if orc.machineTypeToThreadsPerCore["n2-standard-16"] != "1" {
			t.Errorf("machineTypeToThreadsPerCore mutated on failure: %v", orc.machineTypeToThreadsPerCore)
		}
	})
}

func TestPathwaysHeadPool_RejectsIntegratedAcceleratorPools(t *testing.T) {
	orc := newTestGKEOrchestrator(NewMockExecutor(nil))
	orc.clusterDesc = gkeCluster{
		NodePools: []gkeJobNodePool{
			{Name: "cpu-np-a3", InitialNodeCount: 1, Config: gkeNodePoolConfig{MachineType: "a3-highgpu-8g"}},
			{Name: "pathways-np-tpu", InitialNodeCount: 1, Config: gkeNodePoolConfig{MachineType: "ct6e-standard-4t"}},
			{Name: "cpu-np", InitialNodeCount: 1, Config: gkeNodePoolConfig{MachineType: "n2-standard-32"}},
		},
	}

	if got := orc.autoDetectCPUNodePool(); got != "cpu-np" {
		t.Errorf("autoDetectCPUNodePool() = %q, want cpu-np", got)
	}
	if err := orc.validatePathwaysHeadNodePool("cpu-np-a3", "test-cluster"); err == nil || !strings.Contains(err.Error(), "not a CPU node pool") {
		t.Errorf("validatePathwaysHeadNodePool(cpu-np-a3) err = %v, want not a CPU node pool", err)
	}
	if err := orc.validatePathwaysHeadNodePool("pathways-np-tpu", "test-cluster"); err == nil || !strings.Contains(err.Error(), "not a CPU node pool") {
		t.Errorf("validatePathwaysHeadNodePool(pathways-np-tpu) err = %v, want not a CPU node pool", err)
	}
}

func TestResolveUnmatchedComputeType_AbsentCPUOnNonNAPSkipsLazyCapacity(t *testing.T) {
	mtClient := &countingMachineTypeClient{
		lookup: func(_, _, mt string) (*compute.MachineType, error) {
			t.Errorf("unexpected Compute API lookup for %q on absent CPU compute-type", mt)
			return nil, errors.New("should not call Compute API")
		},
	}
	orc := newTestGKEOrchestrator(NewMockExecutor(nil))
	orc.projectID = "test-proj"
	orc.capacityLocation = "us-central1-a"
	orc.machineTypeClient = mtClient
	orc.napEnabled = false
	orc.clusterDesc = gkeCluster{
		Locations: []string{"us-central1-a"},
		NodePools: []gkeJobNodePool{
			{Name: "cpu-np", InitialNodeCount: 1, Config: gkeNodePoolConfig{MachineType: "n2-standard-32"}},
		},
	}

	_, err := orc.resolveUnmatchedComputeType("n2-standard-64", false)
	if err == nil {
		t.Fatal("resolveUnmatchedComputeType(absent CPU on non-NAP) = nil, want error")
	}
	if strings.Contains(err.Error(), "failed to inspect cluster node pool machine capabilities") {
		t.Errorf("resolveUnmatchedComputeType() error = %q, must not wrap lazy-capacity failure", err)
	}
	if got := mtClient.total.Load(); got != 0 {
		t.Errorf("GetMachineType calls = %d, want 0 for known GCE CPU series on non-NAP cluster", got)
	}
}
