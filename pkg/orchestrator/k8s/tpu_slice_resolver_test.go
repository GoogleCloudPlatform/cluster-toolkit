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
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/internal/k8stest"
	"strings"
	"testing"
)

func TestK8sResourceResolution_SliceChipsAndMultiHyphenTopology(t *testing.T) {
	job := &orchestrator.JobDefinition{ComputeType: "ct6e-standard-8t", MachineType: "ct6e-standard-8t", Topology: "2x4"}
	slice4t := SliceInfo{Name: "s-4t", TPUType: "v6e", Topology: "2x4", ChipsPerNode: 4, Ready: true, NodesPerSlice: 2}
	if err := (newTestClient()).validateSliceHardwareMatch(job, "s-4t", slice4t); err == nil || !strings.Contains(err.Error(), "chips/node") {
		t.Errorf("validateSliceHardwareMatch(8t vs 4t slice) err = %v, want chips/node mismatch", err)
	}
	orc := newTestClient()
	for _, tc := range []struct {
		ct, mt, want string
	}{
		{"tpu-v6e-8", "ct6e-standard-4t", "2x4"},
		{"v5-lite-8", "ct5lp-hightpu-4t", "2x4"},
	} {
		got, err := orc.resolveK8sTPUTopology(&orchestrator.JobDefinition{ComputeType: tc.ct, MachineType: tc.mt})
		if err != nil || got != tc.want {
			t.Errorf("resolveK8sTPUTopology(%s, %s) = (%q, %v), want (%q, nil)", tc.ct, tc.mt, got, err, tc.want)
		}
	}
	if _, err := orc.resolveK8sTPUTopology(&orchestrator.JobDefinition{ComputeType: "tpu-v6e-7", MachineType: "ct6e-standard-4t"}); err == nil {
		t.Errorf("resolveK8sTPUTopology(invalid shorthand tpu-v6e-7) = nil, want error")
	}
}

func TestK8sResourceResolution_ExplicitSliceBareFamilyAndDerivedTopology(t *testing.T) {
	t.Parallel()
	orc := newTestClient(func(o *Client) {
		o.Inventory = &Inventory{
			LabelScheme: SchemeTPUSlice,
			TPU:         &TPUInventory{TPUType: "v5p", MachineType: "ct5p-hightpu-4t", ChipsPerNode: 4},
			Slices: []SliceInfo{
				{Name: "s-v6e-1t", TPUType: "v6e", MachineType: "ct6e-standard-1t", Topology: "1x1", ChipsPerNode: 1, NodesPerSlice: 1, Ready: true},
				{Name: "s-v6e-8t", TPUType: "v6e", Topology: "2x4", ChipsPerNode: 8, NodesPerSlice: 1, Ready: true},
				{Name: "s-derived", TPUType: "v6e", MachineType: "ct6e-standard-4t", ChipsPerNode: 4, NodesPerSlice: 2, Ready: true},
			},
		}
	})

	// Bare family "v6e" adopts the targeted 1t slice's machine type instead of defaulting to 4t.
	job1t := orchestrator.JobDefinition{ComputeType: "v6e", NumSlices: 1, NodeConstraint: map[string]string{TPUSliceNameLabel: "s-v6e-1t"}}
	prof1t, _, _, err := orc.ResolveK8sHardwareRequirements(&job1t)
	if err != nil || job1t.MachineType != "ct6e-standard-1t" || prof1t.CapacityCount != 1 || job1t.Topology != "1x1" {
		t.Fatalf("bare v6e on 1t slice = (mt=%q topo=%q prof=%+v err=%v), want ct6e-standard-1t / 1x1 / 1 chip", job1t.MachineType, job1t.Topology, prof1t, err)
	}

	// Bare family "v6e" on 8t slice (empty MachineType on CRD) infers ct6e-standard-8t.
	job8t := orchestrator.JobDefinition{ComputeType: "v6e", NumSlices: 1, NodeConstraint: map[string]string{TPUSliceNameLabel: "s-v6e-8t"}}
	prof8t, _, _, err := orc.ResolveK8sHardwareRequirements(&job8t)
	if err != nil || job8t.MachineType != "ct6e-standard-8t" || prof8t.CapacityCount != 8 {
		t.Fatalf("bare v6e on 8t slice = (mt=%q prof=%+v err=%v), want ct6e-standard-8t / 8 chips", job8t.MachineType, prof8t, err)
	}

	// Shorthand v6e-16 (4x4) against 2x4 slice must fail with topology mismatch.
	mismatchJob := orchestrator.JobDefinition{ComputeType: "v6e-16", NumSlices: 1, NodeConstraint: map[string]string{TPUSliceNameLabel: "s-v6e-8t"}}
	if _, _, _, err := orc.ResolveK8sHardwareRequirements(&mismatchJob); err == nil || !strings.Contains(err.Error(), "does not match slice") {
		t.Errorf("shorthand v6e-16 vs 2x4 slice err = %v, want mismatch error", err)
	}

	// Slice with empty Topology + NodesPerSlice=2 derives topology ("2x4") instead of leaving job.Topology empty.
	derivedJob := orchestrator.JobDefinition{ComputeType: "v6e", NumSlices: 1, NodeConstraint: map[string]string{TPUSliceNameLabel: "s-derived"}}
	if _, _, _, err := orc.ResolveK8sHardwareRequirements(&derivedJob); err != nil || derivedJob.Topology != "2x4" || derivedJob.NodesPerSlice != 2 {
		t.Fatalf("derived slice topology = (topo=%q nodes=%d err=%v), want (2x4, 2, nil)", derivedJob.Topology, derivedJob.NodesPerSlice, err)
	}
}

func TestTPUSlice_ShorthandPreserves8tWhenInventoryHasUnknownChips(t *testing.T) {
	orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
	orc.Addons = AddonPlan{Resolved: true, JobSetEnabled: true}
	orc.Inventory = &Inventory{
		LabelScheme:        SchemeTPUSlice,
		TPUSliceAPIPresent: true,
		TPU:                &TPUInventory{TPUType: "v6e", MachineType: "", ChipsPerNode: 0},
	}
	if got := orc.resolveK8sTPUShorthandFromPools("v6e-8", "ct6e-standard-8t"); got != "ct6e-standard-8t" {
		t.Errorf("resolveK8sTPUShorthandFromPools(v6e-8, unknown inv chips) = %q, want ct6e-standard-8t", got)
	}
}

func TestValidateTPUSliceScheduling_DynamicAndStaticRules(t *testing.T) {
	readyInv := &Inventory{
		LabelScheme: SchemeTPUSlice,
		Slices: []SliceInfo{
			{Name: "ready-slice", TPUType: "tpu7x", Topology: "2x2x1", Ready: true, NodesPerSlice: 1},
			{Name: "pending-slice", TPUType: "tpu7x", Topology: "2x2x2", Ready: false, State: "Provisioning"},
		},
	}
	tests := []struct {
		name          string
		inv           *Inventory
		jobSetEnabled bool
		job           orchestrator.JobDefinition
		wantErr       string
	}{
		{
			name:          "unnamed_tpu_job_on_tpu_slice_allowed_for_jobset",
			inv:           readyInv,
			jobSetEnabled: true,
			job:           orchestrator.JobDefinition{ComputeType: "tpu7x-standard-4t", Topology: "2x2x1", NumSlices: 1},
		},
		{
			name:          "unnamed_tpu_job_on_tpu_slice_rejected_for_tier3",
			inv:           readyInv,
			jobSetEnabled: false,
			job:           orchestrator.JobDefinition{ComputeType: "tpu7x-standard-4t", Topology: "2x2x1", NumSlices: 1},
			wantErr:       TPUSliceNameLabel,
		},
		{
			name:          "named_ready_slice_passes",
			inv:           readyInv,
			jobSetEnabled: true,
			job:           orchestrator.JobDefinition{ComputeType: "tpu7x-standard-4t", Topology: "2x2x1", NumSlices: 1, NodeConstraint: map[string]string{TPUSliceNameLabel: "ready-slice"}},
		},
		{
			name:          "named_pending_slice_rejected",
			inv:           readyInv,
			jobSetEnabled: true,
			job:           orchestrator.JobDefinition{ComputeType: "tpu7x-standard-4t", Topology: "2x2x2", NumSlices: 1, NodeConstraint: map[string]string{TPUSliceNameLabel: "pending-slice"}},
			wantErr:       "is not READY",
		},
		{
			name:          "cpu_job_on_tpu_slice_passes_without_slice_name",
			inv:           readyInv,
			jobSetEnabled: true,
			job:           orchestrator.JobDefinition{ComputeType: "n2-standard-8", NumSlices: 1, NodesPerSlice: 1},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			orc := newTestClient(func(o *Client) {
				o.Inventory = tc.inv
				o.Addons = AddonPlan{Resolved: true, JobSetEnabled: tc.jobSetEnabled, KueueEnabled: false}
			})
			job := tc.job
			_, _, _, err := orc.ResolveK8sHardwareRequirements(&job)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("resolveK8sHardwareRequirements() unexpected err = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("resolveK8sHardwareRequirements() err = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestResolveK8sHardwareRequirements_TPUSlicePreflightOrderingWithoutTopology(t *testing.T) {
	baseInv := &Inventory{
		LabelScheme: SchemeTPUSlice,
		TPU:         &TPUInventory{TPUType: "tpu7x", MachineType: "tpu7x-standard-4t", ChipsPerNode: 4},
		Slices: []SliceInfo{
			{Name: "creating-slice", TPUType: "tpu7x", Ready: false, State: "CREATING"},
			{Name: "ready-slice", TPUType: "tpu7x", Topology: "2x2x1", Ready: true, NodesPerSlice: 1, ChipsPerNode: 4},
		},
	}
	explicitInv := &Inventory{
		LabelScheme:               SchemeTPUSlice,
		ExplicitMode:              true,
		SliceInventoryUnavailable: true,
	}

	tests := []struct {
		name          string
		inv           *Inventory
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
				NodeConstraint: map[string]string{TPUSliceNameLabel: "creating-slice"},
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
				NodeConstraint: map[string]string{TPUSliceNameLabel: "creating-slice"},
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
				NodeConstraint: map[string]string{TPUSliceNameLabel: "ghost-slice"},
			},
			wantErr:   `TPU slice "ghost-slice" does not exist`,
			forbidErr: "--topology is required",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			orc := newTestClient(func(o *Client) {
				o.Inventory = tc.inv
				o.Addons = AddonPlan{Resolved: true, JobSetEnabled: tc.jobSetEnabled}
			})
			job := tc.job
			_, _, _, err := orc.ResolveK8sHardwareRequirements(&job)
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
	for _, scheme := range []LabelScheme{SchemeGeneric, SchemeGKE} {
		t.Run(string(scheme), func(t *testing.T) {
			orc := newTestClient(func(o *Client) {
				o.Inventory = &Inventory{
					LabelScheme:               scheme,
					SliceInventoryUnavailable: false,
				}
				o.Addons = AddonPlan{Resolved: true, JobSetEnabled: true}
			})
			job := orchestrator.JobDefinition{
				ComputeType:    "tpu7x",
				Topology:       "2x2x1",
				NumSlices:      1,
				NodeConstraint: map[string]string{TPUSliceNameLabel: "my-slice"},
			}
			profile, _, _, err := orc.ResolveK8sHardwareRequirements(&job)
			if err != nil {
				t.Fatalf("resolveK8sHardwareRequirements(%s) unexpected err = %v", scheme, err)
			}
			if !profile.IsTPU || job.Topology != "2x2x1" || job.NodesPerSlice != 1 {
				t.Errorf("got (IsTPU=%v, Topology=%q, NodesPerSlice=%d), want (true, 2x2x1, 1)", profile.IsTPU, job.Topology, job.NodesPerSlice)
			}
		})
	}
}

func TestResolveK8sHardwareRequirements_NodeDerivedSliceTypoAndTopologyDerivation(t *testing.T) {
	// Nodes readable (ExplicitMode=false) + Slice CRD 403 (SliceInventoryUnavailable=true):
	// typo slice name must be rejected rather than silently accepted.
	typoOrc := newTestClient(func(o *Client) {
		o.Inventory = &Inventory{
			LabelScheme:               SchemeTPUSlice,
			ExplicitMode:              false,
			SliceInventoryUnavailable: true,
			Slices: []SliceInfo{
				{Name: "real-slice", TPUType: "tpu7x", MachineType: "tpu7x-standard-4t", Topology: "2x2x1", ChipsPerNode: 4, NodesPerSlice: 1, Ready: true},
			},
		}
		o.Addons = AddonPlan{Resolved: true, JobSetEnabled: true}
	})
	typoJob := orchestrator.JobDefinition{
		ComputeType:    "tpu7x-standard-4t",
		Topology:       "2x2x1",
		NumSlices:      1,
		NodeConstraint: map[string]string{TPUSliceNameLabel: "reel-slice-typo"},
	}
	if _, _, _, err := typoOrc.ResolveK8sHardwareRequirements(&typoJob); err == nil ||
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
			got := DeriveSliceTopologyFromNodes(
				&orchestrator.JobDefinition{MachineType: tc.mt},
				SliceInfo{TPUType: tc.tpuType, MachineType: tc.mt, ChipsPerNode: tc.chips, NodesPerSlice: tc.nodes},
			)
			if got != tc.want {
				t.Errorf("deriveSliceTopologyFromNodes(%s, %d nodes x %d chips) = %q, want %q", tc.mt, tc.nodes, tc.chips, got, tc.want)
			}
		})
	}

	// --compute-type v5e-8 on a ct5l-hightpu-8t pool must resolve topology 2x4 cleanly.
	ct5lOrc := newTestClient(func(o *Client) {
		o.Inventory = &Inventory{
			LabelScheme: SchemeGKE,
			PoolNames:   []string{"ct5l-8t"},
			Pools: map[string]PoolCapacity{
				"ct5l-8t": {MachineType: "ct5l-hightpu-8t", IsTPU: true, TPUType: "v5e", TPUsPerNode: 8, GKETPUAcceleratorLabel: "tpu-v5-lite-device", ReadyNodes: 1},
			},
		}
		o.Addons = AddonPlan{Resolved: true, JobSetEnabled: true}
	})
	v5eJob := orchestrator.JobDefinition{ComputeType: "v5e-8", NumSlices: 1}
	prof, _, _, err := ct5lOrc.ResolveK8sHardwareRequirements(&v5eJob)
	if err != nil {
		t.Fatalf("resolveK8sHardwareRequirements(v5e-8 on ct5l-hightpu-8t) err = %v", err)
	}
	if !prof.IsTPU || v5eJob.MachineType != "ct5l-hightpu-8t" || v5eJob.Topology != "2x4" || v5eJob.NodesPerSlice != 1 {
		t.Errorf("v5e-8 on ct5l-hightpu-8t = (IsTPU=%v mt=%q topo=%q nodes=%d), want (true, ct5l-hightpu-8t, 2x4, 1)", prof.IsTPU, v5eJob.MachineType, v5eJob.Topology, v5eJob.NodesPerSlice)
	}
}

func TestResolveK8sHardwareRequirements_NamedSliceTopologyDivisibility(t *testing.T) {
	sliceInv := func(machineType string, chips int) *Inventory {
		return &Inventory{
			LabelScheme: SchemeTPUSlice,
			PoolNames:   []string{"p"},
			Pools:       map[string]PoolCapacity{"p": {MachineType: machineType, IsTPU: true, TPUType: "v6e", TPUsPerNode: chips, ReadyNodes: 1}},
			Slices:      []SliceInfo{{Name: "s1", TPUType: "v6e", MachineType: machineType, ChipsPerNode: chips, NodesPerSlice: 1, Ready: true}},
		}
	}
	s1 := map[string]string{TPUSliceNameLabel: "s1"}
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
	customTPU := &Inventory{
		LabelScheme: SchemeGeneric,
		PoolNames:   []string{"tpu-custom-a"},
		Pools:       map[string]PoolCapacity{"tpu-custom-a": {MachineType: "tpu-custom-a-node", IsTPU: true, TPUType: "tpu-custom-a", TPUsPerNode: 4, ReadyNodes: 1}},
	}
	unlabeledTPU := &Inventory{
		LabelScheme: SchemeGeneric,
		PoolNames:   []string{"tpu"},
		Pools:       map[string]PoolCapacity{"tpu": {IsTPU: true, TPUType: "custom-tpu", TPUsPerNode: 4, ReadyNodes: 1}},
	}
	customTPUAndCPU := &Inventory{
		LabelScheme: SchemeGeneric,
		PoolNames:   []string{"cpu", "tpu-custom-a"},
		Pools: map[string]PoolCapacity{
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
