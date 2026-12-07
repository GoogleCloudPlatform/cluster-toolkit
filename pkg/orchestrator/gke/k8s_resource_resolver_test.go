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
	"strings"
	"testing"

	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/k8s"
)

func TestResolveK8sHardwareRequirements_TPUSlicePreflightOrderingWithoutTopology(t *testing.T) {
	baseInv := &k8s.Inventory{
		LabelScheme: k8s.SchemeTPUSlice,
		TPU:         &k8s.TPUInventory{TPUType: "tpu7x", MachineType: "tpu7x-standard-4t", ChipsPerNode: 4},
		Slices: []k8s.SliceInfo{
			{Name: "creating-slice", TPUType: "tpu7x", Ready: false, State: "CREATING"},
			{Name: "ready-slice", TPUType: "tpu7x", Topology: "2x2x1", Ready: true, NodesPerSlice: 1, ChipsPerNode: 4},
		},
	}
	explicitInv := &k8s.Inventory{
		LabelScheme:               k8s.SchemeTPUSlice,
		ExplicitMode:              true,
		SliceInventoryUnavailable: true,
	}

	tests := []struct {
		name          string
		inv           *k8s.Inventory
		jobSetEnabled bool
		job           orchestrator.JobDefinition
		wantErr       string
		forbidErr     string
	}{
		{
			name:          "jobset_unnamed_tpu_without_topology_reports_topology_requirement",
			inv:           baseInv,
			jobSetEnabled: true,
			job:           orchestrator.JobDefinition{ComputeType: "tpu7x", NumSlices: 1},
			wantErr:       "--topology is required to provision a new slice",
		},
		{
			name:          "jobset_autodiscovered_tpu_without_topology_reports_topology_requirement",
			inv:           baseInv,
			jobSetEnabled: true,
			job:           orchestrator.JobDefinition{NumSlices: 1},
			wantErr:       "--topology is required to provision a new slice",
		},
		{
			name:          "tier3_unnamed_tpu_without_topology_reports_slice_requirement",
			inv:           baseInv,
			jobSetEnabled: false,
			job:           orchestrator.JobDefinition{ComputeType: "tpu7x", NumSlices: 1},
			wantErr:       "standalone batch/v1 Indexed Job without JobSet cannot dynamically provision a new TPU slice",
			forbidErr:     "--topology is required",
		},
		{
			name:          "explicit_mode_jobset_unnamed_tpu_without_topology_reports_topology_requirement",
			inv:           explicitInv,
			jobSetEnabled: true,
			job:           orchestrator.JobDefinition{ComputeType: "tpu7x", NumSlices: 1},
			wantErr:       "--topology is required for TPU workloads because listing cluster nodes was denied",
		},
		{
			name:          "explicit_mode_tier3_unnamed_tpu_without_topology_reports_slice_requirement",
			inv:           explicitInv,
			jobSetEnabled: false,
			job:           orchestrator.JobDefinition{ComputeType: "tpu7x", NumSlices: 1},
			wantErr:       "standalone batch/v1 Indexed Job without JobSet cannot dynamically provision a new TPU slice",
			forbidErr:     "--topology is required",
		},
		{
			name:          "jobset_creating_slice_without_topology_reports_not_ready",
			inv:           baseInv,
			jobSetEnabled: true,
			job: orchestrator.JobDefinition{
				ComputeType:    "tpu7x",
				NumSlices:      1,
				NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "creating-slice"},
			},
			wantErr:   `is not READY (state="CREATING")`,
			forbidErr: "--topology is required",
		},
		{
			name:          "tier3_creating_slice_without_topology_reports_not_ready",
			inv:           baseInv,
			jobSetEnabled: false,
			job: orchestrator.JobDefinition{
				ComputeType:    "tpu7x",
				NumSlices:      1,
				NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "creating-slice"},
			},
			wantErr:   `is not READY (state="CREATING")`,
			forbidErr: "--topology is required",
		},
		{
			name:          "jobset_missing_slice_without_topology_reports_not_exist",
			inv:           baseInv,
			jobSetEnabled: true,
			job: orchestrator.JobDefinition{
				ComputeType:    "tpu7x",
				NumSlices:      1,
				NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "ghost-slice"},
			},
			wantErr:   `TPU slice "ghost-slice" does not exist`,
			forbidErr: "--topology is required",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			orc := &GKEOrchestrator{
				mode: orchestrator.TypeK8s,
				submissionSession: submissionSession{
					inventory: tc.inv,
					addons:    addonPlan{resolved: true, jobSetEnabled: tc.jobSetEnabled},
				},
			}
			job := tc.job
			_, _, _, err := orc.resolveK8sHardwareRequirements(&job)
			if err == nil {
				t.Fatalf("resolveK8sHardwareRequirements() = nil, want error containing %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("resolveK8sHardwareRequirements() err = %q, want substring %q", err.Error(), tc.wantErr)
			}
			if tc.forbidErr != "" && strings.Contains(err.Error(), tc.forbidErr) {
				t.Errorf("resolveK8sHardwareRequirements() err = %q, must not contain %q", err.Error(), tc.forbidErr)
			}
		})
	}
}

func TestResolveK8sHardwareRequirements_NonSliceSchemeAllowsSliceConstraint(t *testing.T) {
	for _, scheme := range []k8s.LabelScheme{k8s.SchemeGeneric, k8s.SchemeGKE} {
		t.Run(string(scheme), func(t *testing.T) {
			orc := &GKEOrchestrator{
				mode: orchestrator.TypeK8s,
				submissionSession: submissionSession{
					inventory: &k8s.Inventory{
						LabelScheme:               scheme,
						SliceInventoryUnavailable: false,
					},
					addons: addonPlan{resolved: true, jobSetEnabled: true},
				},
			}
			job := orchestrator.JobDefinition{
				ComputeType:    "tpu7x",
				Topology:       "2x2x1",
				NumSlices:      1,
				NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "my-slice"},
			}
			profile, _, _, err := orc.resolveK8sHardwareRequirements(&job)
			if err != nil {
				t.Fatalf("resolveK8sHardwareRequirements(%s) unexpected err = %v", scheme, err)
			}
			if !profile.IsTPU || job.Topology != "2x2x1" || job.NodesPerSlice != 1 {
				t.Errorf("got (IsTPU=%v, Topology=%q, NodesPerSlice=%d), want (true, 2x2x1, 1)", profile.IsTPU, job.Topology, job.NodesPerSlice)
			}
		})
	}
}

func TestResolveFallbackTPUChips_CaseInsensitiveSingleChip(t *testing.T) {
	for _, mt := range []string{"CT6E-STANDARD-1T", "TPU7X-STANDARD-1T", "tpu7x-1"} {
		t.Run(mt, func(t *testing.T) {
			pool := k8s.PoolCapacity{MachineType: mt, IsTPU: true, TPUsPerNode: 0}
			_, _, _, tpuLim, err := limitsFromK8sPool(pool)
			if err != nil || tpuLim != "1" {
				t.Errorf("limitsFromK8sPool(%q) = (%q, %v), want (\"1\", nil)", mt, tpuLim, err)
			}
			orc := &GKEOrchestrator{
				mode: orchestrator.TypeK8s,
				submissionSession: submissionSession{
					inventory: &k8s.Inventory{TPU: &k8s.TPUInventory{}},
				},
			}
			if got := orc.resolveK8sTPUChipsPerNode(mt, k8s.PoolCapacity{}, false, 0); got != 1 {
				t.Errorf("resolveK8sTPUChipsPerNode(%q) = %d, want 1", mt, got)
			}
		})
	}
}

func TestResolveK8sHardwareRequirements_MixedClusterAutoDiscovery(t *testing.T) {
	orc := &GKEOrchestrator{
		mode: orchestrator.TypeK8s,
		submissionSession: submissionSession{
			inventory: &k8s.Inventory{
				LabelScheme: k8s.SchemeGeneric,
				PoolNames:   []string{"a3-highgpu-8g", "n2-standard-32"},
				Pools: map[string]k8s.PoolCapacity{
					"a3-highgpu-8g":  {MachineType: "a3-highgpu-8g", IsGPU: true, GPUsPerNode: 8, GPUType: "nvidia-h100-80gb", GPUResourceName: "nvidia.com/gpu", ReadyNodes: 2},
					"n2-standard-32": {MachineType: "n2-standard-32", AllocatableCPUMilli: 32000, ReadyNodes: 4},
				},
			},
		},
	}
	job := orchestrator.JobDefinition{NumSlices: 1}
	_, _, _, err := orc.resolveK8sHardwareRequirements(&job)
	if err == nil || !strings.Contains(err.Error(), "--compute-type is required; discovered:") ||
		!strings.Contains(err.Error(), "a3-highgpu-8g") || !strings.Contains(err.Error(), "n2-standard-32") {
		t.Fatalf("mixed GPU+CPU auto-discovery err = %v, want ambiguous discovered list", err)
	}

	ctrlAndGPU := &GKEOrchestrator{
		mode: orchestrator.TypeK8s,
		submissionSession: submissionSession{
			inventory: &k8s.Inventory{
				LabelScheme: k8s.SchemeGeneric,
				PoolNames:   []string{"ctrl", "gpu"},
				Pools: map[string]k8s.PoolCapacity{
					"ctrl": {MachineType: "e2-standard-4", IsControlPlane: true, AllocatableCPUMilli: 4000, ReadyNodes: 1},
					"gpu":  {MachineType: "g2-standard-12", IsGPU: true, GPUsPerNode: 1, GPUType: "nvidia-l4", GPUResourceName: "nvidia.com/gpu", ReadyNodes: 2},
				},
			},
		},
	}
	gpuJob := orchestrator.JobDefinition{NumSlices: 1}
	if prof, _, _, err := ctrlAndGPU.resolveK8sHardwareRequirements(&gpuJob); err != nil || prof.IsCPUMachine || prof.CapacityCount != 1 {
		t.Fatalf("control-plane + single GPU worker = (prof=%+v, err=%v), want 1 GPU", prof, err)
	}
}

func TestResolveK8sHardwareRequirements_TwoGPUPoolsAmbiguity(t *testing.T) {
	orc := &GKEOrchestrator{
		mode: orchestrator.TypeK8s,
		submissionSession: submissionSession{
			inventory: &k8s.Inventory{
				LabelScheme: k8s.SchemeGeneric,
				PoolNames:   []string{"a3-highgpu-8g", "g2-standard-12"},
				Pools: map[string]k8s.PoolCapacity{
					"a3-highgpu-8g":  {MachineType: "a3-highgpu-8g", IsGPU: true, GPUsPerNode: 8, GPUType: "nvidia-h100-80gb", GPUResourceName: "nvidia.com/gpu", ReadyNodes: 2},
					"g2-standard-12": {MachineType: "g2-standard-12", IsGPU: true, GPUsPerNode: 1, GPUType: "nvidia-l4", GPUResourceName: "nvidia.com/gpu", ReadyNodes: 2},
				},
			},
		},
	}
	omitted := orchestrator.JobDefinition{NumSlices: 1}
	if _, _, _, err := orc.resolveK8sHardwareRequirements(&omitted); err == nil || !strings.Contains(err.Error(), "--compute-type is required; discovered:") ||
		!strings.Contains(err.Error(), "nvidia-l4") || !strings.Contains(err.Error(), "nvidia-h100-80gb") {
		t.Fatalf("two-GPU omitted compute-type err = %v, want ambiguous discovered list", err)
	}
	byRes := orchestrator.JobDefinition{ComputeType: "nvidia.com/gpu", NumSlices: 1}
	if _, _, _, err := orc.resolveK8sHardwareRequirements(&byRes); err == nil || !strings.Contains(err.Error(), "--compute-type is required") ||
		!strings.Contains(err.Error(), "nvidia-l4") || !strings.Contains(err.Error(), "nvidia-h100-80gb") {
		t.Fatalf("two-GPU nvidia.com/gpu query err = %v, want ambiguous discovered list", err)
	}
	specific := orchestrator.JobDefinition{ComputeType: "nvidia-l4", NumSlices: 1}
	if prof, _, _, err := orc.resolveK8sHardwareRequirements(&specific); err != nil || prof.CapacityCount != 1 {
		t.Fatalf("specific nvidia-l4 query = (prof=%+v, err=%v), want 1 GPU", prof, err)
	}
}

func TestResolveK8sHardwareRequirements_SharedMachineTypeAndRestartingGPUAmbiguity(t *testing.T) {
	// Shared MachineType with distinct GPU types (e.g., n1-standard-8 T4 vs V100) must be flagged ambiguous.
	sharedMT := &GKEOrchestrator{
		mode: orchestrator.TypeK8s,
		submissionSession: submissionSession{
			inventory: &k8s.Inventory{
				LabelScheme: k8s.SchemeGKE,
				PoolNames:   []string{"n1-t4", "n1-v100"},
				Pools: map[string]k8s.PoolCapacity{
					"n1-t4":   {MachineType: "n1-standard-8", IsGPU: true, GPUsPerNode: 1, GPUType: "nvidia-tesla-t4", GPUResourceName: "nvidia.com/gpu", ReadyNodes: 2},
					"n1-v100": {MachineType: "n1-standard-8", IsGPU: true, GPUsPerNode: 1, GPUType: "nvidia-tesla-v100", GPUResourceName: "nvidia.com/gpu", ReadyNodes: 2},
				},
			},
		},
	}
	for _, ct := range []string{"", "nvidia.com/gpu", "n1-standard-8"} {
		job := orchestrator.JobDefinition{ComputeType: ct, NumSlices: 1}
		if _, _, _, err := sharedMT.resolveK8sHardwareRequirements(&job); err == nil ||
			!strings.Contains(err.Error(), "nvidia-tesla-t4") || !strings.Contains(err.Error(), "nvidia-tesla-v100") {
			t.Errorf("shared-MT compute-type=%q err = %v, want ambiguity listing both T4 and V100", ct, err)
		}
	}

	// Heterogeneous MIG profiles sharing MachineType + GPUType must include MIG resource names in display labels.
	migOrc := &GKEOrchestrator{
		mode: orchestrator.TypeK8s,
		submissionSession: submissionSession{
			inventory: &k8s.Inventory{
				LabelScheme: k8s.SchemeGeneric,
				PoolNames:   []string{"a3-mig1", "a3-mig3"},
				Pools: map[string]k8s.PoolCapacity{
					"a3-mig1": {MachineType: "a3-highgpu-8g", IsGPU: true, GPUsPerNode: 7, GPUType: "NVIDIA-H100-80GB-HBM3", GPUResourceName: "nvidia.com/mig-1g.10gb", ReadyNodes: 2},
					"a3-mig3": {MachineType: "a3-highgpu-8g", IsGPU: true, GPUsPerNode: 2, GPUType: "NVIDIA-H100-80GB-HBM3", GPUResourceName: "nvidia.com/mig-3g.40gb", ReadyNodes: 2},
				},
			},
		},
	}
	migByMT := orchestrator.JobDefinition{ComputeType: "a3-highgpu-8g", NumSlices: 1}
	if _, _, _, err := migOrc.resolveK8sHardwareRequirements(&migByMT); err == nil ||
		!strings.Contains(err.Error(), "nvidia.com/mig-1g.10gb") || !strings.Contains(err.Error(), "nvidia.com/mig-3g.40gb") {
		t.Errorf("MIG shared-MT query err = %v, want both MIG resource names listed", err)
	}
	migSpecific := orchestrator.JobDefinition{ComputeType: "nvidia.com/mig-3g.40gb", NumSlices: 1}
	if prof, _, _, err := migOrc.resolveK8sHardwareRequirements(&migSpecific); err != nil || prof.CapacityCount != 2 {
		t.Errorf("specific MIG query = (prof=%+v, err=%v), want 2 MIG instances", prof, err)
	}

	// Single GPU pool + one restarting 0-GPU node must still auto-discover cleanly when --compute-type is omitted.
	restartingOrc := &GKEOrchestrator{
		mode: orchestrator.TypeK8s,
		submissionSession: submissionSession{
			inventory: &k8s.Inventory{
				LabelScheme: k8s.SchemeGeneric,
				PoolNames:   []string{"a-restarting-0gpu", "b-healthy-8gpu"},
				Pools: map[string]k8s.PoolCapacity{
					"a-restarting-0gpu": {MachineType: "a3-highgpu-8g", IsGPU: true, GPUsPerNode: 0, GPUType: "nvidia-h100-80gb", ReadyNodes: 1},
					"b-healthy-8gpu":    {MachineType: "a3-highgpu-8g", IsGPU: true, GPUsPerNode: 8, GPUType: "nvidia-h100-80gb", GPUResourceName: "nvidia.com/gpu", ReadyNodes: 7},
				},
			},
		},
	}
	autoJob := orchestrator.JobDefinition{NumSlices: 1}
	if prof, _, _, err := restartingOrc.resolveK8sHardwareRequirements(&autoJob); err != nil || prof.CapacityCount != 8 {
		t.Errorf("single GPU pool with restarting 0-GPU node = (prof=%+v, err=%v), want 8 GPUs", prof, err)
	}
}

func TestResolveK8sHardwareRequirements_NodeDerivedSliceTypoAndTopologyDerivation(t *testing.T) {
	// Nodes readable (ExplicitMode=false) + Slice CRD 403 (SliceInventoryUnavailable=true):
	// typo slice name must be rejected rather than silently accepted.
	typoOrc := &GKEOrchestrator{
		mode: orchestrator.TypeK8s,
		submissionSession: submissionSession{
			inventory: &k8s.Inventory{
				LabelScheme:               k8s.SchemeTPUSlice,
				ExplicitMode:              false,
				SliceInventoryUnavailable: true,
				Slices: []k8s.SliceInfo{
					{Name: "real-slice", TPUType: "tpu7x", MachineType: "tpu7x-standard-4t", Topology: "2x2x1", ChipsPerNode: 4, NodesPerSlice: 1, Ready: true},
				},
			},
			addons: addonPlan{resolved: true, jobSetEnabled: true},
		},
	}
	typoJob := orchestrator.JobDefinition{
		ComputeType:    "tpu7x-standard-4t",
		Topology:       "2x2x1",
		NumSlices:      1,
		NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "reel-slice-typo"},
	}
	if _, _, _, err := typoOrc.resolveK8sHardwareRequirements(&typoJob); err == nil ||
		!strings.Contains(err.Error(), `TPU slice "reel-slice-typo" does not exist`) ||
		!strings.Contains(err.Error(), "Slice objects could not be listed") {
		t.Fatalf("typo slice with nodes-200/slices-403 err = %v, want missing slice with Slice-API note", err)
	}

	// deriveSliceTopologyFromNodes must work for tpu7x (including 1t and multi-host) and ct5l-.
	for _, tc := range []struct {
		name    string
		tpuType string
		mt      string
		chips   int
		nodes   int
		want    string
	}{
		{"tpu7x_1t_single_node", "tpu7x", "tpu7x-standard-1t", 1, 1, "1x1x1"},
		{"tpu7x_4t_1_node", "tpu7x", "tpu7x-standard-4t", 4, 1, "2x2x1"},
		{"tpu7x_4t_2_nodes", "tpu7x", "tpu7x-standard-4t", 4, 2, "2x2x2"},
		{"tpu7x_4t_4_nodes", "tpu7x", "tpu7x-standard-4t", 4, 4, "2x2x4"},
		{"ct5l_4t_2_nodes", "v5e", "ct5l-hightpu-4t", 4, 2, "2x4"},
		{"v6e_4t_2_nodes", "v6e", "ct6e-standard-4t", 4, 2, "2x4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := deriveSliceTopologyFromNodes(
				&orchestrator.JobDefinition{MachineType: tc.mt},
				k8s.SliceInfo{TPUType: tc.tpuType, MachineType: tc.mt, ChipsPerNode: tc.chips, NodesPerSlice: tc.nodes},
			)
			if got != tc.want {
				t.Errorf("deriveSliceTopologyFromNodes(%s, %d nodes x %d chips) = %q, want %q", tc.mt, tc.nodes, tc.chips, got, tc.want)
			}
		})
	}

	// --compute-type v5e-8 on a ct5l-hightpu-8t pool must resolve topology 2x4 cleanly.
	ct5lOrc := &GKEOrchestrator{
		mode: orchestrator.TypeK8s,
		submissionSession: submissionSession{
			inventory: &k8s.Inventory{
				LabelScheme: k8s.SchemeGKE,
				PoolNames:   []string{"ct5l-8t"},
				Pools: map[string]k8s.PoolCapacity{
					"ct5l-8t": {MachineType: "ct5l-hightpu-8t", IsTPU: true, TPUType: "v5e", TPUsPerNode: 8, GKETPUAcceleratorLabel: "tpu-v5-lite-device", ReadyNodes: 1},
				},
			},
			addons: addonPlan{resolved: true, jobSetEnabled: true},
		},
	}
	v5eJob := orchestrator.JobDefinition{ComputeType: "v5e-8", NumSlices: 1}
	prof, _, _, err := ct5lOrc.resolveK8sHardwareRequirements(&v5eJob)
	if err != nil {
		t.Fatalf("resolveK8sHardwareRequirements(v5e-8 on ct5l-hightpu-8t) err = %v", err)
	}
	if !prof.IsTPU || v5eJob.MachineType != "ct5l-hightpu-8t" || v5eJob.Topology != "2x4" || v5eJob.NodesPerSlice != 1 {
		t.Errorf("v5e-8 on ct5l-hightpu-8t = (IsTPU=%v mt=%q topo=%q nodes=%d), want (true, ct5l-hightpu-8t, 2x4, 1)", prof.IsTPU, v5eJob.MachineType, v5eJob.Topology, v5eJob.NodesPerSlice)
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
	orc := &GKEOrchestrator{
		mode: orchestrator.TypeK8s,
		submissionSession: submissionSession{
			inventory: inv,
			addons:    addonPlan{resolved: true, jobSetEnabled: false},
		},
	}

	dupJob := orchestrator.JobDefinition{
		ComputeType:    "tpu7x-standard-4t",
		NumSlices:      1,
		NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "ready-slice|ready-slice"},
	}
	if _, _, _, err := orc.resolveK8sHardwareRequirements(&dupJob); err != nil {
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
	if _, _, _, err := orc.resolveK8sHardwareRequirements(&multiJob); err == nil || !strings.Contains(err.Error(), "cannot target multiple TPU slices") {
		t.Fatalf("distinct pipe-delimited slices in Tier-3 err = %v, want multi-slice rejection", err)
	}

	emptyElemJob := orchestrator.JobDefinition{
		ComputeType:    "tpu7x-standard-4t",
		NumSlices:      1,
		NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "ready-slice|"},
	}
	if _, _, _, err := orc.resolveK8sHardwareRequirements(&emptyElemJob); err == nil || !strings.Contains(err.Error(), "empty element") {
		t.Fatalf("trailing pipe slice constraint err = %v, want empty element error", err)
	}

	// Verify validatePostHardwareChecks honors profile.IsTPU directly without re-scanning pools.
	gkeSchemeOrc := &GKEOrchestrator{
		mode: orchestrator.TypeK8s,
		submissionSession: submissionSession{
			inventory: &k8s.Inventory{LabelScheme: k8s.SchemeGKE},
			addons:    addonPlan{resolved: true, jobSetEnabled: false},
		},
	}
	customHostJob := orchestrator.JobDefinition{
		MachineType:    "bm-host",
		NodesPerSlice:  2,
		NumSlices:      1,
		DryRunManifest: "/tmp/out.yaml",
	}
	if err := gkeSchemeOrc.validatePostHardwareChecks(&StorageManager{orchestrator: gkeSchemeOrc}, &customHostJob, JobProfile{IsTPU: true}); err == nil || !strings.Contains(err.Error(), k8s.GKENodePoolLabel) {
		t.Errorf("validatePostHardwareChecks(IsTPU=true on bm-host) err = %v, want GKE nodepool pinning error", err)
	}
	if err := gkeSchemeOrc.validatePostHardwareChecks(&StorageManager{orchestrator: gkeSchemeOrc}, &customHostJob, JobProfile{IsTPU: false}); err != nil {
		t.Errorf("validatePostHardwareChecks(IsTPU=false on bm-host) unexpected err = %v", err)
	}
}

type k8sPoolResolutionCase struct {
	name            string
	inv             *k8s.Inventory
	job             orchestrator.JobDefinition
	wantErr         string
	wantTPU         bool
	wantCPU         bool
	wantCap         int
	wantTPUType     string
	wantGPUResource string
	wantPoolMatched *bool
}

func runK8sPoolResolutionCase(t *testing.T, tc k8sPoolResolutionCase) {
	t.Helper()
	orc := &GKEOrchestrator{
		mode: orchestrator.TypeK8s,
		submissionSession: submissionSession{
			inventory: tc.inv,
			addons:    addonPlan{resolved: true, jobSetEnabled: true},
		},
	}
	job := tc.job
	prof, _, _, err := orc.resolveK8sHardwareRequirements(&job)
	if tc.wantErr != "" {
		if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Fatalf("resolveK8sHardwareRequirements() err = %v, want substring %q", err, tc.wantErr)
		}
		return
	}
	if err != nil {
		t.Fatalf("resolveK8sHardwareRequirements() unexpected err = %v", err)
	}
	assertK8sPoolResolutionProfile(t, prof, tc)
}

func assertK8sPoolResolutionProfile(t *testing.T, prof JobProfile, tc k8sPoolResolutionCase) {
	t.Helper()
	if prof.IsTPU != tc.wantTPU || prof.IsCPUMachine != tc.wantCPU || (tc.wantCap > 0 && prof.CapacityCount != tc.wantCap) {
		t.Errorf("profile = {IsTPU:%v IsCPU:%v Cap:%d}, want {IsTPU:%v IsCPU:%v Cap:%d}", prof.IsTPU, prof.IsCPUMachine, prof.CapacityCount, tc.wantTPU, tc.wantCPU, tc.wantCap)
	}
	if tc.wantTPUType != "" && (prof.K8sPool == nil || !strings.EqualFold(prof.K8sPool.TPUType, tc.wantTPUType)) {
		t.Errorf("matched pool = %+v, want TPUType %q", prof.K8sPool, tc.wantTPUType)
	}
	if tc.wantGPUResource != "" && prof.GPUResourceName != tc.wantGPUResource {
		t.Errorf("profile.GPUResourceName = %q, want %q", prof.GPUResourceName, tc.wantGPUResource)
	}
	if tc.wantPoolMatched != nil && (prof.K8sPool != nil) != *tc.wantPoolMatched {
		t.Errorf("profile.K8sPool matched = %v (pool=%+v), want %v", prof.K8sPool != nil, prof.K8sPool, *tc.wantPoolMatched)
	}
}

func TestResolveK8sHardwareRequirements_SharedHostLabelAndRestartingPools(t *testing.T) {
	sharedBMHost := &k8s.Inventory{
		LabelScheme: k8s.SchemeGeneric,
		PoolNames:   []string{"bm-tpu7x", "bm-v6e"},
		Pools: map[string]k8s.PoolCapacity{
			"bm-tpu7x": {MachineType: "bm-host", IsTPU: true, TPUType: "tpu7x", TPUsPerNode: 4, ReadyNodes: 1},
			"bm-v6e":   {MachineType: "bm-host", IsTPU: true, TPUType: "v6e", TPUsPerNode: 4, ReadyNodes: 1},
		},
	}
	gpuAndCPU := func(gpus int, res string) *k8s.Inventory {
		return &k8s.Inventory{
			LabelScheme: k8s.SchemeGeneric,
			PoolNames:   []string{"a3", "n2"},
			Pools: map[string]k8s.PoolCapacity{
				"a3": {MachineType: "a3-highgpu-8g", IsGPU: true, GPUsPerNode: gpus, GPUType: "nvidia-h100-80gb", GPUResourceName: res, ReadyNodes: 1},
				"n2": {MachineType: "n2-standard-32", AllocatableCPUMilli: 31000, ReadyNodes: 2},
			},
		}
	}
	for _, tc := range []k8sPoolResolutionCase{
		{name: "v6e_on_shared_bm-host", inv: sharedBMHost, job: orchestrator.JobDefinition{ComputeType: "v6e", Topology: "2x2", NumSlices: 1}, wantTPU: true, wantCap: 4, wantTPUType: "v6e"},
		{name: "tpu7x_on_shared_bm-host", inv: sharedBMHost, job: orchestrator.JobDefinition{ComputeType: "tpu7x", Topology: "2x2x1", NumSlices: 1}, wantTPU: true, wantCap: 4, wantTPUType: "tpu7x"},
		{name: "bare_shared_bm-host_stays_ambiguous", inv: sharedBMHost, job: orchestrator.JobDefinition{ComputeType: "bm-host", Topology: "2x2", NumSlices: 1}, wantErr: "matches multiple pools"},
		{name: "restarting_gpu_pool_plus_cpu_pool_is_ambiguous", inv: gpuAndCPU(0, ""), job: orchestrator.JobDefinition{NumSlices: 1}, wantErr: "--compute-type is required"},
		{name: "healthy_gpu_pool_plus_cpu_pool_is_ambiguous", inv: gpuAndCPU(8, "nvidia.com/gpu"), job: orchestrator.JobDefinition{NumSlices: 1}, wantErr: "--compute-type is required"},
		{name: "restarting_gpu_node_shadowed_by_same_class_pool", inv: &k8s.Inventory{
			LabelScheme: k8s.SchemeGeneric,
			PoolNames:   []string{"a3-healthy", "a3-restarting", "n2"},
			Pools: map[string]k8s.PoolCapacity{
				"a3-healthy":    {MachineType: "a3-highgpu-8g", IsGPU: true, GPUsPerNode: 8, GPUType: "nvidia-h100-80gb", GPUResourceName: "nvidia.com/gpu", ReadyNodes: 1},
				"a3-restarting": {MachineType: "a3-highgpu-8g", IsGPU: true, GPUsPerNode: 0, GPUType: "nvidia-h100-80gb", ReadyNodes: 1},
				"n2":            {MachineType: "n2-standard-32", AllocatableCPUMilli: 31000, ReadyNodes: 2},
			},
		}, job: orchestrator.JobDefinition{NumSlices: 1}, wantErr: "discovered: a3-highgpu-8g (nvidia-h100-80gb), n2-standard-32"},
		{name: "explicit_cpu_with_restarting_gpu_pool", inv: gpuAndCPU(0, ""), job: orchestrator.JobDefinition{ComputeType: "n2-standard-32", NumSlices: 1}, wantCPU: true},
	} {
		t.Run(tc.name, func(t *testing.T) { runK8sPoolResolutionCase(t, tc) })
	}
}

func TestResolveK8sHardwareRequirements_NamedSliceTopologyDivisibility(t *testing.T) {
	sliceInv := func(machineType string, chips int) *k8s.Inventory {
		return &k8s.Inventory{
			LabelScheme: k8s.SchemeTPUSlice,
			PoolNames:   []string{"p"},
			Pools:       map[string]k8s.PoolCapacity{"p": {MachineType: machineType, IsTPU: true, TPUType: "v6e", TPUsPerNode: chips, ReadyNodes: 1}},
			Slices:      []k8s.SliceInfo{{Name: "s1", TPUType: "v6e", MachineType: machineType, ChipsPerNode: chips, NodesPerSlice: 1, Ready: true}},
		}
	}
	s1 := map[string]string{k8s.TPUSliceNameLabel: "s1"}
	for _, tc := range []k8sPoolResolutionCase{
		{name: "8t_slice_2x2_rejected", inv: sliceInv("ct6e-standard-8t", 8), job: orchestrator.JobDefinition{ComputeType: "ct6e-standard-8t", Topology: "2x2", NumSlices: 1, NodeConstraint: s1}, wantErr: "is invalid for slice"},
		{name: "4t_slice_1x1_rejected", inv: sliceInv("ct6e-standard-4t", 4), job: orchestrator.JobDefinition{ComputeType: "ct6e-standard-4t", Topology: "1x1", NumSlices: 1, NodeConstraint: s1}, wantErr: "is invalid for slice"},
		{name: "8t_slice_2x4_ok", inv: sliceInv("ct6e-standard-8t", 8), job: orchestrator.JobDefinition{ComputeType: "ct6e-standard-8t", Topology: "2x4", NumSlices: 1, NodeConstraint: s1}, wantTPU: true, wantCap: 8},
		{name: "4t_slice_2x2_ok", inv: sliceInv("ct6e-standard-4t", 4), job: orchestrator.JobDefinition{ComputeType: "ct6e-standard-4t", Topology: "2x2", NumSlices: 1, NodeConstraint: s1}, wantTPU: true, wantCap: 4},
	} {
		t.Run(tc.name, func(t *testing.T) { runK8sPoolResolutionCase(t, tc) })
	}
}

func TestResolveK8sHardwareRequirements_CustomTPUTypePools(t *testing.T) {
	customTPU := &k8s.Inventory{
		LabelScheme: k8s.SchemeGeneric,
		PoolNames:   []string{"tpu-custom-a"},
		Pools:       map[string]k8s.PoolCapacity{"tpu-custom-a": {MachineType: "tpu-custom-a-node", IsTPU: true, TPUType: "tpu-custom-a", TPUsPerNode: 4, ReadyNodes: 1}},
	}
	unlabeledTPU := &k8s.Inventory{
		LabelScheme: k8s.SchemeGeneric,
		PoolNames:   []string{"tpu"},
		Pools:       map[string]k8s.PoolCapacity{"tpu": {IsTPU: true, TPUType: "custom-tpu", TPUsPerNode: 4, ReadyNodes: 1}},
	}
	customTPUAndCPU := &k8s.Inventory{
		LabelScheme: k8s.SchemeGeneric,
		PoolNames:   []string{"cpu", "tpu-custom-a"},
		Pools: map[string]k8s.PoolCapacity{
			"cpu":          {MachineType: "output-worker", AllocatableCPUMilli: 15000, ReadyNodes: 1},
			"tpu-custom-a": {MachineType: "tpu-custom-a-node", IsTPU: true, TPUType: "tpu-custom-a", TPUsPerNode: 4, ReadyNodes: 1},
		},
	}
	for _, tc := range []k8sPoolResolutionCase{
		{name: "autodiscovered_custom_tpu_type", inv: customTPU, job: orchestrator.JobDefinition{Topology: "2x2", NumSlices: 1}, wantTPU: true, wantCap: 4, wantTPUType: "tpu-custom-a"},
		{name: "explicit_custom_tpu_type", inv: customTPU, job: orchestrator.JobDefinition{ComputeType: "tpu-custom-a", Topology: "2x2", NumSlices: 1}, wantTPU: true, wantCap: 4, wantTPUType: "tpu-custom-a"},
		{name: "explicit_custom_tpu_type_rejects_num_nodes", inv: customTPU, job: orchestrator.JobDefinition{ComputeType: "tpu-custom-a", NumNodesSpecified: true, NumSlices: 1}, wantErr: "--num-nodes cannot be used with TPU jobs"},
		{name: "autodiscovered_unlabeled_tpu_type", inv: unlabeledTPU, job: orchestrator.JobDefinition{Topology: "2x2", NumSlices: 1}, wantTPU: true, wantCap: 4, wantTPUType: "custom-tpu"},
		{name: "output-worker_stays_cpu", inv: customTPUAndCPU, job: orchestrator.JobDefinition{ComputeType: "output-worker", NumSlices: 1}, wantCPU: true},
		{name: "unknown_name_does_not_match_tpu_pool", inv: customTPUAndCPU, job: orchestrator.JobDefinition{ComputeType: "tpu-custom", NumSlices: 1}, wantCPU: true},
	} {
		t.Run(tc.name, func(t *testing.T) { runK8sPoolResolutionCase(t, tc) })
	}
}

func TestResolveK8sHardwareRequirements_GPUPoolQueryAndAmbiguity(t *testing.T) {
	matched, unmatched := true, false
	gpuPool := k8s.PoolCapacity{
		MachineType:         "g5.4xlarge",
		IsGPU:               true,
		GPUType:             "A10G",
		GKEAcceleratorLabel: "nvidia-a10g-gke",
		GPUResourceName:     "nvidia.com/gpu",
		GPUProductLabelKey:  k8s.NvidiaGPUProductLabel,
		GPUProductLabel:     "NVIDIA-A10G",
		GPUsPerNode:         4,
		ReadyNodes:          2,
	}
	gpuOnlyInv := &k8s.Inventory{
		LabelScheme: k8s.SchemeGeneric,
		PoolNames:   []string{"gpu"},
		Pools:       map[string]k8s.PoolCapacity{"gpu": gpuPool},
	}
	explicitInv := &k8s.Inventory{LabelScheme: k8s.SchemeGeneric, ExplicitMode: true}
	for _, tc := range []k8sPoolResolutionCase{
		{name: "gpu_autodiscover", inv: gpuOnlyInv, job: orchestrator.JobDefinition{NumSlices: 1}, wantCap: 4, wantGPUResource: "nvidia.com/gpu", wantPoolMatched: &matched},
		{name: "gpu_by_machine_type", inv: gpuOnlyInv, job: orchestrator.JobDefinition{ComputeType: "g5.4xlarge", NumSlices: 1}, wantCap: 4, wantGPUResource: "nvidia.com/gpu", wantPoolMatched: &matched},
		{name: "gpu_by_product_label", inv: gpuOnlyInv, job: orchestrator.JobDefinition{ComputeType: "NVIDIA-A10G", NumSlices: 1}, wantCap: 4, wantGPUResource: "nvidia.com/gpu", wantPoolMatched: &matched},
		{name: "gpu_by_gke_accelerator_label", inv: gpuOnlyInv, job: orchestrator.JobDefinition{ComputeType: "nvidia-a10g-gke", NumSlices: 1}, wantCap: 4, wantGPUResource: "nvidia.com/gpu", wantPoolMatched: &matched},
		{name: "gpu_by_resource_name", inv: gpuOnlyInv, job: orchestrator.JobDefinition{ComputeType: "nvidia.com/gpu", NumSlices: 1}, wantCap: 4, wantGPUResource: "nvidia.com/gpu", wantPoolMatched: &matched},
		{name: "gpu_does_not_match_cpu_machine", inv: gpuOnlyInv, job: orchestrator.JobDefinition{ComputeType: "n2-standard-8", NumSlices: 1}, wantCPU: true, wantCap: 8, wantPoolMatched: &unmatched},
		{name: "gpu_does_not_match_other_vendor", inv: gpuOnlyInv, job: orchestrator.JobDefinition{ComputeType: "amd.com/gpu", NumSlices: 1}, wantCap: 1, wantGPUResource: "amd.com/gpu", wantPoolMatched: &unmatched},
		{name: "explicit_uppercase_amd_resource", inv: explicitInv, job: orchestrator.JobDefinition{ComputeType: "AMD.COM/GPU", NumSlices: 1}, wantCap: 1, wantGPUResource: "amd.com/gpu", wantPoolMatched: &unmatched},
		{name: "explicit_uppercase_intel_resource", inv: explicitInv, job: orchestrator.JobDefinition{ComputeType: "GPU.INTEL.COM/XE", NumSlices: 1}, wantCap: 1, wantGPUResource: "gpu.intel.com/xe", wantPoolMatched: &unmatched},
		{name: "explicit_uppercase_mig_resource", inv: explicitInv, job: orchestrator.JobDefinition{ComputeType: "NVIDIA.COM/MIG-1G.5GB", NumSlices: 1}, wantCap: 1, wantGPUResource: "nvidia.com/mig-1g.5gb", wantPoolMatched: &unmatched},
		{
			name: "2way_gpu_and_cpu_ambiguous",
			inv: &k8s.Inventory{
				LabelScheme: k8s.SchemeGeneric,
				PoolNames:   []string{"cpu", "gpu"},
				Pools: map[string]k8s.PoolCapacity{
					"gpu": gpuPool,
					"cpu": {MachineType: "m6i.4xlarge", AllocatableCPUMilli: 16000, ReadyNodes: 2},
				},
			},
			job:     orchestrator.JobDefinition{NumSlices: 1},
			wantErr: "discovered: g5.4xlarge (A10G), m6i.4xlarge",
		},
		{
			name: "3way_tpu_gpu_cpu_ambiguous",
			inv: &k8s.Inventory{
				LabelScheme: k8s.SchemeGeneric,
				PoolNames:   []string{"cpu", "gpu", "tpu"},
				Pools: map[string]k8s.PoolCapacity{
					"tpu": {MachineType: "ct6e-standard-4t", IsTPU: true, TPUType: "v6e", TPUsPerNode: 4, ReadyNodes: 1},
					"gpu": gpuPool,
					"cpu": {MachineType: "m6i.4xlarge", AllocatableCPUMilli: 16000, ReadyNodes: 2},
				},
			},
			job:     orchestrator.JobDefinition{NumSlices: 1},
			wantErr: "discovered: ct6e-standard-4t (v6e), g5.4xlarge (A10G), m6i.4xlarge",
		},
	} {
		t.Run(tc.name, func(t *testing.T) { runK8sPoolResolutionCase(t, tc) })
	}

	// matchingK8sGPUPoolsByQuery matches GPUType, GPUProductLabel, and GKEAcceleratorLabel distinctly, rejects empty query, and ignores NodePoolName.
	queryOrc := &GKEOrchestrator{
		mode: orchestrator.TypeK8s,
		submissionSession: submissionSession{
			inventory: &k8s.Inventory{
				LabelScheme: k8s.SchemeGKE,
				PoolNames:   []string{"a3-pool"},
				Pools: map[string]k8s.PoolCapacity{
					"a3-pool": {
						MachineType:         "a3-highgpu-8g",
						NodePoolName:        "gpu-pool-a",
						IsGPU:               true,
						GPUType:             "H100",
						GKEAcceleratorLabel: "nvidia-h100-80gb",
						GPUProductLabelKey:  k8s.NvidiaGPUProductLabel,
						GPUProductLabel:     "NVIDIA-H100-80GB-HBM3",
						GPUResourceName:     "nvidia.com/gpu",
						GPUsPerNode:         8,
						ReadyNodes:          2,
					},
				},
			},
		},
	}
	if matches := queryOrc.matchingK8sGPUPoolsByQuery(""); len(matches) != 0 {
		t.Errorf("matchingK8sGPUPoolsByQuery(\"\") = %+v, want empty", matches)
	}
	if matches := queryOrc.matchingK8sGPUPoolsByQuery("gpu-pool-a"); len(matches) != 0 {
		t.Errorf("matchingK8sGPUPoolsByQuery(NodePoolName) = %+v, want empty", matches)
	}
	for _, q := range []string{"H100", "NVIDIA-H100-80GB-HBM3", "nvidia-h100-80gb"} {
		if matches := queryOrc.matchingK8sGPUPoolsByQuery(q); len(matches) != 1 {
			t.Errorf("matchingK8sGPUPoolsByQuery(%q) len = %d, want 1", q, len(matches))
		}
	}
}

func TestBuildK8sJobProfile_FallbackGPUWarningOnlyWhenDefaulted(t *testing.T) {
	explicitOrc := &GKEOrchestrator{
		mode:              orchestrator.TypeK8s,
		submissionSession: submissionSession{inventory: &k8s.Inventory{LabelScheme: k8s.SchemeGeneric, ExplicitMode: true}},
	}
	gpuClusterOrc := &GKEOrchestrator{
		mode: orchestrator.TypeK8s,
		submissionSession: submissionSession{inventory: &k8s.Inventory{
			LabelScheme: k8s.SchemeGeneric,
			PoolNames:   []string{"nv"},
			Pools: map[string]k8s.PoolCapacity{
				"nv": {MachineType: "p5.48xlarge", IsGPU: true, GPUResourceName: "nvidia.com/gpu", GPUsPerNode: 8, ReadyNodes: 1},
			},
		}},
	}
	cpuOnlyOrc := &GKEOrchestrator{
		mode: orchestrator.TypeK8s,
		submissionSession: submissionSession{inventory: &k8s.Inventory{
			LabelScheme: k8s.SchemeGeneric,
			PoolNames:   []string{"cpu"},
			Pools: map[string]k8s.PoolCapacity{
				"cpu": {MachineType: "n2-standard-32", AllocatableCPUMilli: 31000, ReadyNodes: 2},
			},
		}},
	}

	for _, tc := range []struct {
		name        string
		orc         *GKEOrchestrator
		computeType string
		wantWarns   []string
		forbidWarns []string
	}{
		{"exact_g2_1gpu_no_warn", explicitOrc, "g2-standard-12", nil, []string{"requesting 1"}},
		{"exact_a2_1gpu_no_warn", explicitOrc, "a2-highgpu-1g", nil, []string{"requesting 1"}},
		{"explicit_mode_uppercase_amd_warns", explicitOrc, "AMD.COM/GPU", []string{"explicit mode); requesting 1 amd.com/gpu per pod", "resource requests/limits", "gke-template-extract --output-dir=<dir>"}, []string{"--gpus", "nvidia.com/gpu"}},
		{"explicit_mode_intel_metadata_stays_best_effort", explicitOrc, "GPU.INTEL.COM/MILLICORES", []string{"Unable to infer vCPU count for machine type \"GPU.INTEL.COM/MILLICORES\""}, []string{"nvidia.com/gpu", "requesting 1"}},
		{"unmatched_on_gpu_cluster_warns", gpuClusterOrc, "custom-gpu-box", []string{"No matching GPU pool found for \"custom-gpu-box\"", "Specify a discovered GPU pool/product with --compute-type", "gke-template-extract --output-dir=<dir>"}, []string{"--gpus"}},
		{"cpu_only_cluster_omits_discovered_gpu_hint", cpuOnlyOrc, "custom-gpu-box", []string{"No GPU pools were discovered in cluster node inventory for \"custom-gpu-box\"", "requesting 1 nvidia.com/gpu per pod", "gke-template-extract --output-dir=<dir>"}, []string{"Specify a discovered GPU pool/product", "--gpus"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap, restore := logging.CaptureForTesting(t)
			job := orchestrator.JobDefinition{ComputeType: tc.computeType, NumSlices: 1}
			_, _, _, err := tc.orc.resolveK8sHardwareRequirements(&job)
			_, logs := snap()
			restore()
			if err != nil {
				t.Fatalf("resolveK8sHardwareRequirements(%q) err = %v", tc.computeType, err)
			}
			for _, w := range tc.wantWarns {
				if !strings.Contains(logs, w) {
					t.Errorf("logs = %q, want substring %q", logs, w)
				}
			}
			for _, f := range tc.forbidWarns {
				if strings.Contains(logs, f) {
					t.Errorf("logs = %q, must not contain %q", logs, f)
				}
			}
		})
	}
}
