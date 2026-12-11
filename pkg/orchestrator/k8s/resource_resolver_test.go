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
	"hpc-toolkit/pkg/config"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"strings"
	"testing"
)

func TestCalculateAllocatableMemoryBytes(t *testing.T) {
	t.Parallel()
	const mib int64 = 1024 * 1024
	for _, tc := range []struct {
		name     string
		memoryMb int
		want     int64
	}{
		{name: "zero", memoryMb: 0, want: 0},
		{name: "tiny clamps to zero", memoryMb: 256, want: 0},
		{name: "sub-1GiB uses 255MiB + 100MiB", memoryMb: 512, want: (512 - 255 - 100) * mib},
		{name: "1GiB tier-1 boundary", memoryMb: 1024, want: (1024 - 256 - 100) * mib},
		{name: "4GiB tier-1", memoryMb: 4096, want: (4096 - 1024 - 100) * mib},
		{name: "8GiB tier-2", memoryMb: 8192, want: 8192*mib - (1024*mib + (4096*mib*20)/100) - 100*mib},
		{name: "16GiB tier-3", memoryMb: 16384, want: 16384*mib - (1024*mib + (4096*mib*20)/100 + (8192*mib*10)/100) - 100*mib},
		{name: "64GiB tier-4", memoryMb: 65536, want: 65536*mib - (1024*mib + (4096*mib*20)/100 + (8192*mib*10)/100 + (49152*mib*6)/100) - 100*mib},
		{name: "128GiB tier-4 boundary", memoryMb: 131072, want: 131072*mib - (1024*mib + (4096*mib*20)/100 + (8192*mib*10)/100 + (114688*mib*6)/100) - 100*mib},
		{name: "256GiB n2d-standard-64 tier-5", memoryMb: 262144, want: 262144*mib - (1024*mib + (4096*mib*20)/100 + (8192*mib*10)/100 + (114688*mib*6)/100 + (131072*mib*2)/100) - 100*mib},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := CalculateAllocatableMemoryBytes(tc.memoryMb); got != tc.want {
				t.Errorf("calculateAllocatableMemoryBytes(%d) = %d, want %d", tc.memoryMb, got, tc.want)
			}
		})
	}
}

func TestFormatAllocatableMemory(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		bytes int64
		want  string
	}{
		{bytes: 0, want: "0 bytes"},
		{bytes: 512, want: "512 bytes"},
		{bytes: MiBBytes, want: "1Mi"},
		{bytes: 157 * MiBBytes, want: "157Mi"},
		{bytes: 1024 * MiBBytes, want: "1024Mi (~1Gi)"},
		{bytes: 121428 * MiBBytes, want: "121428Mi (~118Gi)"},
		{bytes: CalculateAllocatableMemoryBytes(262144), want: "249878Mi (~244Gi)"},
		{bytes: CalculateAllocatableMemoryBytes(262144) - 256*MiBBytes, want: "249622Mi (~243Gi)"},
	} {
		if got := FormatAllocatableMemory(tc.bytes); got != tc.want {
			t.Errorf("formatAllocatableMemory(%d) = %q, want %q", tc.bytes, got, tc.want)
		}
	}
}

func TestResolveK8sGKETPUAcceleratorLabel_NoPoolFallbackNeverEmitsRawMachineType(t *testing.T) {
	orc := newTestClient(func(o *Client) {
		o.Inventory = &Inventory{LabelScheme: SchemeGKE, ExplicitMode: true}
	})
	for machineType, want := range map[string]string{
		"ct5l-hightpu-8t":   "",
		"bm-host":           "",
		"ct5lp-hightpu-4t":  "tpu-v5-lite-podslice",
		"ct6e-standard-4t":  "tpu-v6e-slice",
		"tpu7x-standard-4t": "tpu7x",
	} {
		if got := orc.resolveK8sGKEAcceleratorLabel(machineType, JobProfile{}, true); got != want {
			t.Errorf("resolveK8sGKEAcceleratorLabel(%q, no pool) = %q, want %q", machineType, got, want)
		}
	}
	observed := JobProfile{K8sPool: &PoolCapacity{IsTPU: true, GKETPUAcceleratorLabel: "tpu-v5-lite-device"}}
	if got := orc.resolveK8sGKEAcceleratorLabel("ct5l-hightpu-8t", observed, true); got != "tpu-v5-lite-device" {
		t.Errorf("resolveK8sGKEAcceleratorLabel(ct5l-hightpu-8t, observed pool) = %q, want tpu-v5-lite-device", got)
	}
}

func TestK8sResourceResolution_TPUShorthandDisambiguation(t *testing.T) {
	orc8t := newTestClient(func(o *Client) {
		o.Inventory = &Inventory{
			LabelScheme: SchemeTPUSlice,
			TPU:         &TPUInventory{TPUType: "v6e", MachineType: "ct6e-standard-8t", ChipsPerNode: 8},
		}
	})
	if got := orc8t.resolveK8sMachineType("v6e-16", nil); got != "ct6e-standard-4t" {
		t.Errorf("resolveK8sMachineType(v6e-16 on 8t primary) = %q, want ct6e-standard-4t", got)
	}

	orc4t := newTestClient(func(o *Client) {
		o.Inventory = &Inventory{
			LabelScheme: SchemeTPUSlice,
			PoolNames:   []string{"v6e-4t"},
			Pools: map[string]PoolCapacity{
				"v6e-4t": {MachineType: "ct6e-standard-4t", IsTPU: true, TPUType: "v6e", TPUsPerNode: 4, ReadyNodes: 2},
			},
			TPU: &TPUInventory{TPUType: "v6e", MachineType: "ct6e-standard-4t", ChipsPerNode: 4},
		}
	})
	if got := orc4t.resolveK8sMachineType("v6e-8", nil); got != "ct6e-standard-4t" {
		t.Errorf("resolveK8sMachineType(v6e-8 on 4t pool) = %q, want ct6e-standard-4t", got)
	}
	if chips := orc4t.resolveK8sTPUChipsPerNode("ct6e-standard-1t", PoolCapacity{}, false, 0); chips != 1 {
		t.Errorf("resolveK8sTPUChipsPerNode(ct6e-standard-1t) = %d, want 1 chip", chips)
	}
}

func TestK8sResourceResolution_SuffixesAndExplicitCPUFallback(t *testing.T) {
	for _, tc := range []struct {
		mt            string
		want          int
		wantDefaulted bool
	}{
		{"a3-ultragpu-8g-nolocalssd", 8, false},
		{"a4-highgpu-8g-nolocalssd", 8, false},
		{"a5-standard-8g", 8, false},
		{"a3-highgpu-8g-metal", 8, false},
		{"a4x-highgpu-4g-nolssd", 4, false},
		{"a2-highgpu-1g", 1, false},
		{"g2-standard-4", 1, false},
		{"g2-standard-12", 1, false},
		{"g2-standard-32", 1, false},
		{"g2-standard-192", 1, true},
		{"g4-standard-6", 1, false},
		{"g4-standard-12", 1, false},
		{"g4-standard-24", 1, false},
		{"g4-standard-48", 1, false},
		{"g4-standard-384-nolocalssd", 8, false},
		{"g4-standard-768", 1, true},
		{"g2-custom-48-196608", 4, false},
		{"amd.com/gpu", 1, true},
		{"nvidia.com/mig-1g.5gb", 1, true},
		{"nvidia-h100-80gb", 1, true},
	} {
		got, ok, defaulted := inferFallbackGPUCount(tc.mt)
		if !ok || got != tc.want || defaulted != tc.wantDefaulted {
			t.Errorf("inferFallbackGPUCount(%q) = (%d, %v, %v), want (%d, true, %v)", tc.mt, got, ok, defaulted, tc.want, tc.wantDefaulted)
		}
	}
	for _, rejected := range []string{
		"GPU.INTEL.COM/MILLICORES",
		"gpu.intel.com/memory.max",
		"gpu.intel.com/tiles",
		"gpu.intel.com/xe_monitoring",
		"gpu.intel.com/",
		"nvidia.com/mig-",
		"example.com/gpu",
		"example.com/gpu-4g",
	} {
		if got, ok, defaulted := inferFallbackGPUCount(rejected); ok || got != 0 || defaulted {
			t.Errorf("inferFallbackGPUCount(%q) = (%d, %v, %v), want (0, false, false)", rejected, got, ok, defaulted)
		}
	}
	for _, tc := range []struct {
		mt   string
		want int
	}{
		{"n2-standard-32", 32},
		{"n2-custom-16-65536", 16},
		{"kind-worker-1", 0},
	} {
		if got := inferFallbackGCECPUCount(tc.mt); got != tc.want {
			t.Errorf("inferFallbackGCECPUCount(%q) = %d, want %d", tc.mt, got, tc.want)
		}
	}
}

func TestK8sResourceResolution_GPUResourceNameAndTPUNumNodesGuard(t *testing.T) {
	orc := newTestClient(func(o *Client) {
		o.Inventory = &Inventory{
			LabelScheme: SchemeGeneric,
			PoolNames:   []string{"intel-pool"},
			Pools: map[string]PoolCapacity{
				"intel-pool": {MachineType: "intel-gpu", IsGPU: true, GPUsPerNode: 2, GPUType: "gpu.intel.com/i915", GPUResourceName: "gpu.intel.com/i915", ReadyNodes: 1},
			},
		}
	})
	gpuJob := orchestrator.JobDefinition{ComputeType: "gpu.intel.com/i915", NumSlices: 1}
	prof, err := orc.resolveK8sHardwareRequirements(&gpuJob)
	if err != nil || prof.GPUResourceName != "gpu.intel.com/i915" || prof.CapacityCount != 2 {
		t.Fatalf("intel GPU profile = (%+v, %v), want 2 of gpu.intel.com/i915", prof, err)
	}

	tpuOrc := newTestClient(func(o *Client) {
		o.Inventory = &Inventory{
			LabelScheme: SchemeTPUSlice,
			TPU:         &TPUInventory{TPUType: "v6e", MachineType: "ct6e-standard-4t", ChipsPerNode: 4, Topology: "2x2"},
		}
	})
	for _, ct := range []string{"", "trillium"} {
		job := orchestrator.JobDefinition{ComputeType: ct, NumSlices: 1, NodesPerSlice: 2, NumNodesSpecified: true}
		if _, err := tpuOrc.resolveK8sHardwareRequirements(&job); err == nil || !strings.Contains(err.Error(), "--num-nodes cannot be used with TPU jobs") {
			t.Fatalf("TPU computeType=%q with --num-nodes err = %v, want rejection", ct, err)
		}
	}
}

func TestK8sResourceResolution_ZeroGPUPoolAndExplicitModeNonNvidiaGPUs(t *testing.T) {
	t.Parallel()
	zeroGPUOrc := newTestClient(func(o *Client) {
		o.Inventory = &Inventory{
			LabelScheme: SchemeGeneric,
			PoolNames:   []string{"broken-gpu"},
			Pools: map[string]PoolCapacity{
				"broken-gpu": {MachineType: "gpu-broken", IsGPU: true, GPUsPerNode: 0, GPUType: "nvidia-l4", ReadyNodes: 1},
			},
		}
	})
	zeroJob := orchestrator.JobDefinition{ComputeType: "gpu-broken", NumSlices: 1}
	if _, err := zeroGPUOrc.resolveK8sHardwareRequirements(&zeroJob); err == nil || !strings.Contains(err.Error(), "0 allocatable GPUs") {
		t.Fatalf("0-GPU pool err = %v, want 0 allocatable GPUs error", err)
	}

	explicitOrc := newTestClient(func(o *Client) {
		o.Inventory = &Inventory{LabelScheme: SchemeGeneric, ExplicitMode: true}
	})
	for _, resKey := range []string{"amd.com/gpu", "gpu.intel.com/i915", "nvidia.com/mig-1g.5gb"} {
		job := orchestrator.JobDefinition{ComputeType: resKey, NumSlices: 1}
		prof, err := explicitOrc.resolveK8sHardwareRequirements(&job)
		if err != nil {
			t.Fatalf("ExplicitMode %s err = %v", resKey, err)
		}
		if prof.IsCPUMachine || prof.GPUResourceName != resKey || prof.CapacityCount != 1 {
			t.Errorf("ExplicitMode %s profile = %+v, want GPU resource=%s count=1", resKey, prof, resKey)
		}
	}
}

func TestK8sRebuttalFixes_V4V5pTopoCustomSliceZeroGPUPoolAndCaseValidation(t *testing.T) {
	t.Parallel()
	// C3: v4 and v5p deriveSliceTopologyFromNodes must multiply chips by 2 (TensorCores).
	for _, tc := range []struct {
		tpuType, mt string
		nodes       int
		want        string
	}{
		{"v5p", "ct5p-hightpu-4t", 1, "2x2x1"},
		{"v5p", "ct5p-hightpu-4t", 2, "2x2x2"},
		{"v4", "ct4p-hightpu-4t", 1, "2x2x1"},
		{"v4", "ct4p-hightpu-4t", 2, "2x2x2"},
	} {
		got := deriveSliceTopologyFromNodes(
			&orchestrator.JobDefinition{MachineType: tc.mt},
			SliceInfo{TPUType: tc.tpuType, MachineType: tc.mt, ChipsPerNode: 4, NodesPerSlice: tc.nodes},
		)
		if got != tc.want {
			t.Errorf("deriveSliceTopologyFromNodes(%s, %d nodes) = %q, want %q", tc.tpuType, tc.nodes, got, tc.want)
		}
	}

	// C4 + C12 + C14: Custom bm-host TPU slice matches; s.Topology=="" validates against s.NodesPerSlice;
	// ExplicitMode slice ChipsPerNode honored; resolveK8sTPUChipsPerNode respects TPU family guard.
	bmOrc := newTestClient(func(o *Client) {
		o.Inventory = &Inventory{
			LabelScheme: SchemeTPUSlice,
			PoolNames:   []string{"bm-tpu"},
			Pools: map[string]PoolCapacity{
				"bm-tpu": {MachineType: "bm-host", IsTPU: true, TPUType: "tpu7x", TPUsPerNode: 4, ReadyNodes: 2},
			},
			TPU: &TPUInventory{TPUType: "v6e", MachineType: "ct6e-standard-8t", ChipsPerNode: 8},
			Slices: []SliceInfo{
				{Name: "s-bm", TPUType: "tpu7x", MachineType: "bm-host", Topology: "2x2x2", ChipsPerNode: 4, NodesPerSlice: 2, Ready: true},
				{Name: "s-no-topo", TPUType: "v6e", MachineType: "ct6e-standard-4t", ChipsPerNode: 4, NodesPerSlice: 2, Ready: true},
				{Name: "s-explicit-8", TPUType: "tpu-custom-a", MachineType: "custom-8", Topology: "2x2x2", ChipsPerNode: 8, NodesPerSlice: 1, Ready: true},
			},
		}
	})
	bmJob := orchestrator.JobDefinition{NumSlices: 1, NodeConstraint: map[string]string{tpuSliceNameLabel: "s-bm"}}
	if prof, err := bmOrc.resolveK8sHardwareRequirements(&bmJob); err != nil || !prof.IsTPU || bmJob.NodesPerSlice != 2 {
		t.Fatalf("custom bm-host slice resolution = (prof=%+v nodes=%d err=%v), want TPU 2 nodes", prof, bmJob.NodesPerSlice, err)
	}
	mismatchNoTopo := orchestrator.JobDefinition{ComputeType: "v6e-16", NumSlices: 1, NodeConstraint: map[string]string{tpuSliceNameLabel: "s-no-topo"}}
	if _, err := bmOrc.resolveK8sHardwareRequirements(&mismatchNoTopo); err == nil || !strings.Contains(err.Error(), "does not match slice") {
		t.Errorf("v6e-16 (4 nodes) on 2-node empty-topology slice err = %v, want mismatch", err)
	}
	if chips := bmOrc.resolveK8sTPUChipsPerNode("custom-8", PoolCapacity{}, false, 8); chips != 8 {
		t.Errorf("resolveK8sTPUChipsPerNode(custom-8, sliceChips=8) = %d, want 8", chips)
	}
	if chips := bmOrc.resolveK8sTPUChipsPerNode("ct5p-hightpu", PoolCapacity{}, false, 0); chips == 8 {
		t.Errorf("resolveK8sTPUChipsPerNode(ct5p-hightpu) leaked v6e 8t inventory: got %d", chips)
	}
	assertZeroGPURankingAndCaseValidation(t)
}

func assertZeroGPURankingAndCaseValidation(t *testing.T) {
	t.Helper()
	// C5 + C6: Healthy 8-GPU pool beats restarting 0-GPU pool; calculateK8sMachineResourceLimits handles empty JobProfile.
	gpuOrc := newTestClient(func(o *Client) {
		o.Inventory = &Inventory{
			LabelScheme: SchemeGeneric,
			PoolNames:   []string{"a-restarting-0gpu", "b-healthy-8gpu", "c-bm-tpu", "d-mig-3g"},
			Pools: map[string]PoolCapacity{
				"a-restarting-0gpu": {MachineType: "a3-highgpu-8g", IsGPU: true, GPUsPerNode: 0, GPUType: "nvidia-h100-80gb", ReadyNodes: 1},
				"b-healthy-8gpu":    {MachineType: "a3-highgpu-8g", IsGPU: true, GPUsPerNode: 8, GPUType: "nvidia-h100-80gb", GPUResourceName: "nvidia.com/gpu", ReadyNodes: 7},
				"c-bm-tpu":          {MachineType: "bm-host", IsTPU: true, TPUType: "tpu7x", TPUsPerNode: 4, ReadyNodes: 2},
				"d-mig-3g":          {MachineType: "a3-highgpu-8g", IsGPU: true, GPUsPerNode: 2, GPUResourceName: "nvidia.com/mig-3g.40gb", ReadyNodes: 2},
			},
		}
	})
	picked, ok := gpuOrc.findK8sPoolForRequest("a3-highgpu-8g", "a3-highgpu-8g")
	if !ok || picked.GPUsPerNode != 8 {
		t.Errorf("findK8sPoolForRequest(a3-highgpu-8g) picked %+v (ok=%v), want 8-GPU pool over 0-GPU restarting pool", picked, ok)
	}
	if _, _, gpu, tpu, err := gpuOrc.calculateK8sMachineResourceLimits(ManifestOptions{MachineType: "bm-host"}, JobProfile{}); err != nil || tpu != "4" || gpu != "" {
		t.Errorf("calculateK8sMachineResourceLimits(bm-host, empty profile) = (gpu=%q tpu=%q err=%v), want tpu=4", gpu, tpu, err)
	}
	if prof, err := gpuOrc.buildK8sJobProfile(&orchestrator.JobDefinition{MachineType: "output-gpu-worker"}, PoolCapacity{}, false, false); err != nil || prof.IsCPUMachine || prof.CapacityCount != 1 {
		t.Errorf("buildK8sJobProfile(output-gpu-worker) = (%+v, %v), want gpu CapacityCount=1", prof, err)
	}
	if _, _, gpu, _, err := gpuOrc.calculateK8sMachineResourceLimits(ManifestOptions{ComputeType: "nvidia.com/mig-3g.40gb", MachineType: "a3-highgpu-8g"}, JobProfile{}); err != nil || gpu != "2" {
		t.Errorf("calculateK8sMachineResourceLimits(mig-3g.40gb) = (gpu=%q err=%v), want gpu=2", gpu, err)
	}
	assertCaseAndNamedSliceShorthandValidation(t)
}

func assertCaseAndNamedSliceShorthandValidation(t *testing.T) {
	t.Helper()
	// C13: ct5l-hightpu-* and uppercase machine types validate properly.
	for _, tc := range []struct{ mt, topo string }{
		{"ct5l-hightpu-4t", "2x2"},
		{"CT6E-STANDARD-4T", "2x2"},
		{"TPU7X-STANDARD-1T", "1x1x1"},
	} {
		if err := validateK8sTPUTopology(tc.mt, tc.topo); err != nil {
			t.Errorf("validateK8sTPUTopology(%q, %q) unexpected err = %v", tc.mt, tc.topo, err)
		}
	}

	// C15: tpu-v6e-slice on 1t slice and v6e-8 on 4t slice adopt slice host shape.
	sliceOrc := newTestClient(func(o *Client) {
		o.Inventory = &Inventory{
			LabelScheme: SchemeTPUSlice,
			Slices: []SliceInfo{
				{Name: "s-1t", TPUType: "v6e", MachineType: "ct6e-standard-1t", Topology: "1x1", ChipsPerNode: 1, NodesPerSlice: 1, Ready: true},
				{Name: "s-4t", TPUType: "v6e", MachineType: "ct6e-standard-4t", Topology: "2x4", ChipsPerNode: 4, NodesPerSlice: 2, Ready: true},
			},
		}
	})
	if got := sliceOrc.resolveK8sMachineType("tpu-v6e-slice", map[string]string{tpuSliceNameLabel: "s-1t"}); got != "ct6e-standard-1t" {
		t.Errorf("resolveK8sMachineType(tpu-v6e-slice on s-1t) = %q, want ct6e-standard-1t", got)
	}
	if got := sliceOrc.resolveK8sMachineType("v6e-8", map[string]string{tpuSliceNameLabel: "s-4t"}); got != "ct6e-standard-4t" {
		t.Errorf("resolveK8sMachineType(v6e-8 on s-4t) = %q, want ct6e-standard-4t", got)
	}
}

func TestGenerateGKENodeSelectorLabel(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		// Mapped families (2 parts)
		{"g2-standard-48", "nvidia-l4"},
		{"a3-highgpu-8g", "nvidia-h100-80gb"},
		{"a2-highgpu-1g", "nvidia-tesla-a100"},
		{"g4-standard-4", "nvidia-rtx-pro-6000"},
		{"ct6e-standard-8t", "tpu-v6e-slice"},

		// Mapped families (1 part)
		{"v6e-standard", "tpu-v6e-slice"},
		{"v5litepod-slice", "tpu-v5-lite-podslice"},
		{"v4-podslice", "tpu-v4-podslice"},
		{"l4-standard", "nvidia-l4"},

		// Old switch fallbacks (unmapped directly, but should return as is)
		{"nvidia-tesla-a100", "nvidia-tesla-a100"},
		{"tpu-v4-podslice", "tpu-v4-podslice"},
		{"tpu-v6e-slice", "tpu-v6e-slice"},
		{"tpu-v5p-slice", "tpu-v5p-slice"},
		{"tpu-v5-lite-podslice", "tpu-v5-lite-podslice"},

		// Unmapped values
		{"unknown-accelerator", "unknown-accelerator"},
		{"h100", "h100"},

		// Case insensitivity
		{"G2-STANDARD-48", "nvidia-l4"},
		{"NVIDIA-TESLA-A100", "NVIDIA-TESLA-A100"},
	}

	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			got := GenerateGKENodeSelectorLabel(tc.input)
			if got != tc.want {
				t.Errorf("GenerateGKENodeSelectorLabel(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestResolveFallbackTPUChips_CaseInsensitiveSingleChip(t *testing.T) {
	for _, mt := range []string{"CT6E-STANDARD-1T", "TPU7X-STANDARD-1T", "tpu7x-1"} {
		t.Run(mt, func(t *testing.T) {
			pool := PoolCapacity{MachineType: mt, IsTPU: true, TPUsPerNode: 0}
			_, _, _, tpuLim, err := limitsFromK8sPool(pool)
			if err != nil || tpuLim != "1" {
				t.Errorf("limitsFromK8sPool(%q) = (%q, %v), want (\"1\", nil)", mt, tpuLim, err)
			}
			orc := newTestClient(func(o *Client) {
				o.Inventory = &Inventory{TPU: &TPUInventory{}}
			})
			if got := orc.resolveK8sTPUChipsPerNode(mt, PoolCapacity{}, false, 0); got != 1 {
				t.Errorf("resolveK8sTPUChipsPerNode(%q) = %d, want 1", mt, got)
			}
		})
	}
}

func TestResolveK8sHardwareRequirements_MixedClusterAutoDiscovery(t *testing.T) {
	orc := newTestClient(func(o *Client) {
		o.Inventory = &Inventory{
			LabelScheme: SchemeGeneric,
			PoolNames:   []string{"a3-highgpu-8g", "n2-standard-32"},
			Pools: map[string]PoolCapacity{
				"a3-highgpu-8g":  {MachineType: "a3-highgpu-8g", IsGPU: true, GPUsPerNode: 8, GPUType: "nvidia-h100-80gb", GPUResourceName: "nvidia.com/gpu", ReadyNodes: 2},
				"n2-standard-32": {MachineType: "n2-standard-32", AllocatableCPUMilli: 32000, ReadyNodes: 4},
			},
		}
	})
	job := orchestrator.JobDefinition{NumSlices: 1}
	_, err := orc.resolveK8sHardwareRequirements(&job)
	if err == nil || !strings.Contains(err.Error(), "--compute-type is required; discovered:") ||
		!strings.Contains(err.Error(), "a3-highgpu-8g") || !strings.Contains(err.Error(), "n2-standard-32") {
		t.Fatalf("mixed GPU+CPU auto-discovery err = %v, want ambiguous discovered list", err)
	}

	ctrlAndGPU := newTestClient(func(o *Client) {
		o.Inventory = &Inventory{
			LabelScheme: SchemeGeneric,
			PoolNames:   []string{"ctrl", "gpu"},
			Pools: map[string]PoolCapacity{
				"ctrl": {MachineType: "e2-standard-4", IsControlPlane: true, AllocatableCPUMilli: 4000, ReadyNodes: 1},
				"gpu":  {MachineType: "g2-standard-12", IsGPU: true, GPUsPerNode: 1, GPUType: "nvidia-l4", GPUResourceName: "nvidia.com/gpu", ReadyNodes: 2},
			},
		}
	})
	gpuJob := orchestrator.JobDefinition{NumSlices: 1}
	if prof, err := ctrlAndGPU.resolveK8sHardwareRequirements(&gpuJob); err != nil || prof.IsCPUMachine || prof.CapacityCount != 1 {
		t.Fatalf("control-plane + single GPU worker = (prof=%+v, err=%v), want 1 GPU", prof, err)
	}
}

func TestResolveK8sHardwareRequirements_TwoGPUPoolsAmbiguity(t *testing.T) {
	orc := newTestClient(func(o *Client) {
		o.Inventory = &Inventory{
			LabelScheme: SchemeGeneric,
			PoolNames:   []string{"a3-highgpu-8g", "g2-standard-12"},
			Pools: map[string]PoolCapacity{
				"a3-highgpu-8g":  {MachineType: "a3-highgpu-8g", IsGPU: true, GPUsPerNode: 8, GPUType: "nvidia-h100-80gb", GPUResourceName: "nvidia.com/gpu", ReadyNodes: 2},
				"g2-standard-12": {MachineType: "g2-standard-12", IsGPU: true, GPUsPerNode: 1, GPUType: "nvidia-l4", GPUResourceName: "nvidia.com/gpu", ReadyNodes: 2},
			},
		}
	})
	omitted := orchestrator.JobDefinition{NumSlices: 1}
	if _, err := orc.resolveK8sHardwareRequirements(&omitted); err == nil || !strings.Contains(err.Error(), "--compute-type is required; discovered:") ||
		!strings.Contains(err.Error(), "nvidia-l4") || !strings.Contains(err.Error(), "nvidia-h100-80gb") {
		t.Fatalf("two-GPU omitted compute-type err = %v, want ambiguous discovered list", err)
	}
	byRes := orchestrator.JobDefinition{ComputeType: "nvidia.com/gpu", NumSlices: 1}
	if _, err := orc.resolveK8sHardwareRequirements(&byRes); err == nil || !strings.Contains(err.Error(), "--compute-type is required") ||
		!strings.Contains(err.Error(), "nvidia-l4") || !strings.Contains(err.Error(), "nvidia-h100-80gb") {
		t.Fatalf("two-GPU nvidia.com/gpu query err = %v, want ambiguous discovered list", err)
	}
	specific := orchestrator.JobDefinition{ComputeType: "nvidia-l4", NumSlices: 1}
	if prof, err := orc.resolveK8sHardwareRequirements(&specific); err != nil || prof.CapacityCount != 1 {
		t.Fatalf("specific nvidia-l4 query = (prof=%+v, err=%v), want 1 GPU", prof, err)
	}
}

func TestResolveK8sHardwareRequirements_SharedMachineTypeAndRestartingGPUAmbiguity(t *testing.T) {
	// Shared MachineType with distinct GPU types (e.g., n1-standard-8 T4 vs V100) must be flagged ambiguous.
	sharedMT := newTestClient(func(o *Client) {
		o.Inventory = &Inventory{
			LabelScheme: SchemeGKE,
			PoolNames:   []string{"n1-t4", "n1-v100"},
			Pools: map[string]PoolCapacity{
				"n1-t4":   {MachineType: "n1-standard-8", IsGPU: true, GPUsPerNode: 1, GPUType: "nvidia-tesla-t4", GPUResourceName: "nvidia.com/gpu", ReadyNodes: 2},
				"n1-v100": {MachineType: "n1-standard-8", IsGPU: true, GPUsPerNode: 1, GPUType: "nvidia-tesla-v100", GPUResourceName: "nvidia.com/gpu", ReadyNodes: 2},
			},
		}
	})
	for _, ct := range []string{"", "nvidia.com/gpu", "n1-standard-8"} {
		job := orchestrator.JobDefinition{ComputeType: ct, NumSlices: 1}
		if _, err := sharedMT.resolveK8sHardwareRequirements(&job); err == nil ||
			!strings.Contains(err.Error(), "nvidia-tesla-t4") || !strings.Contains(err.Error(), "nvidia-tesla-v100") {
			t.Errorf("shared-MT compute-type=%q err = %v, want ambiguity listing both T4 and V100", ct, err)
		}
	}

	// Heterogeneous MIG profiles sharing MachineType + GPUType must include MIG resource names in display labels.
	migOrc := newTestClient(func(o *Client) {
		o.Inventory = &Inventory{
			LabelScheme: SchemeGeneric,
			PoolNames:   []string{"a3-mig1", "a3-mig3"},
			Pools: map[string]PoolCapacity{
				"a3-mig1": {MachineType: "a3-highgpu-8g", IsGPU: true, GPUsPerNode: 7, GPUType: "NVIDIA-H100-80GB-HBM3", GPUResourceName: "nvidia.com/mig-1g.10gb", ReadyNodes: 2},
				"a3-mig3": {MachineType: "a3-highgpu-8g", IsGPU: true, GPUsPerNode: 2, GPUType: "NVIDIA-H100-80GB-HBM3", GPUResourceName: "nvidia.com/mig-3g.40gb", ReadyNodes: 2},
			},
		}
	})
	migByMT := orchestrator.JobDefinition{ComputeType: "a3-highgpu-8g", NumSlices: 1}
	if _, err := migOrc.resolveK8sHardwareRequirements(&migByMT); err == nil ||
		!strings.Contains(err.Error(), "nvidia.com/mig-1g.10gb") || !strings.Contains(err.Error(), "nvidia.com/mig-3g.40gb") {
		t.Errorf("MIG shared-MT query err = %v, want both MIG resource names listed", err)
	}
	migSpecific := orchestrator.JobDefinition{ComputeType: "nvidia.com/mig-3g.40gb", NumSlices: 1}
	if prof, err := migOrc.resolveK8sHardwareRequirements(&migSpecific); err != nil || prof.CapacityCount != 2 {
		t.Errorf("specific MIG query = (prof=%+v, err=%v), want 2 MIG instances", prof, err)
	}

	// Single GPU pool + one restarting 0-GPU node must still auto-discover cleanly when --compute-type is omitted.
	restartingOrc := newTestClient(func(o *Client) {
		o.Inventory = &Inventory{
			LabelScheme: SchemeGeneric,
			PoolNames:   []string{"a-restarting-0gpu", "b-healthy-8gpu"},
			Pools: map[string]PoolCapacity{
				"a-restarting-0gpu": {MachineType: "a3-highgpu-8g", IsGPU: true, GPUsPerNode: 0, GPUType: "nvidia-h100-80gb", ReadyNodes: 1},
				"b-healthy-8gpu":    {MachineType: "a3-highgpu-8g", IsGPU: true, GPUsPerNode: 8, GPUType: "nvidia-h100-80gb", GPUResourceName: "nvidia.com/gpu", ReadyNodes: 7},
			},
		}
	})
	autoJob := orchestrator.JobDefinition{NumSlices: 1}
	if prof, err := restartingOrc.resolveK8sHardwareRequirements(&autoJob); err != nil || prof.CapacityCount != 8 {
		t.Errorf("single GPU pool with restarting 0-GPU node = (prof=%+v, err=%v), want 8 GPUs", prof, err)
	}
}

type k8sPoolResolutionCase struct {
	name            string
	inv             *Inventory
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
	orc := newTestClient(func(o *Client) {
		o.Inventory = tc.inv
		o.Addons = AddonPlan{Resolved: true, JobSetEnabled: true}
	})
	job := tc.job
	prof, err := orc.resolveK8sHardwareRequirements(&job)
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
	sharedBMHost := &Inventory{
		LabelScheme: SchemeGeneric,
		PoolNames:   []string{"bm-tpu7x", "bm-v6e"},
		Pools: map[string]PoolCapacity{
			"bm-tpu7x": {MachineType: "bm-host", IsTPU: true, TPUType: "tpu7x", TPUsPerNode: 4, ReadyNodes: 1},
			"bm-v6e":   {MachineType: "bm-host", IsTPU: true, TPUType: "v6e", TPUsPerNode: 4, ReadyNodes: 1},
		},
	}
	gpuAndCPU := func(gpus int, res string) *Inventory {
		return &Inventory{
			LabelScheme: SchemeGeneric,
			PoolNames:   []string{"a3", "n2"},
			Pools: map[string]PoolCapacity{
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
		{name: "restarting_gpu_node_shadowed_by_same_class_pool", inv: &Inventory{
			LabelScheme: SchemeGeneric,
			PoolNames:   []string{"a3-healthy", "a3-restarting", "n2"},
			Pools: map[string]PoolCapacity{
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

func TestResolveK8sHardwareRequirements_GPUPoolQueryAndAmbiguity(t *testing.T) {
	matched, unmatched := true, false
	gpuPool := PoolCapacity{
		MachineType:         "g5.4xlarge",
		IsGPU:               true,
		GPUType:             "A10G",
		GKEAcceleratorLabel: "nvidia-a10g-gke",
		GPUResourceName:     "nvidia.com/gpu",
		GPUProductLabelKey:  nvidiaGPUProductLabel,
		GPUProductLabel:     "NVIDIA-A10G",
		GPUsPerNode:         4,
		ReadyNodes:          2,
	}
	gpuOnlyInv := &Inventory{
		LabelScheme: SchemeGeneric,
		PoolNames:   []string{"gpu"},
		Pools:       map[string]PoolCapacity{"gpu": gpuPool},
	}
	explicitInv := &Inventory{LabelScheme: SchemeGeneric, ExplicitMode: true}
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
			inv: &Inventory{
				LabelScheme: SchemeGeneric,
				PoolNames:   []string{"cpu", "gpu"},
				Pools: map[string]PoolCapacity{
					"gpu": gpuPool,
					"cpu": {MachineType: "m6i.4xlarge", AllocatableCPUMilli: 16000, ReadyNodes: 2},
				},
			},
			job:     orchestrator.JobDefinition{NumSlices: 1},
			wantErr: "discovered: g5.4xlarge (A10G), m6i.4xlarge",
		},
		{
			name: "3way_tpu_gpu_cpu_ambiguous",
			inv: &Inventory{
				LabelScheme: SchemeGeneric,
				PoolNames:   []string{"cpu", "gpu", "tpu"},
				Pools: map[string]PoolCapacity{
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
	queryOrc := newTestClient(func(o *Client) {
		o.Inventory = &Inventory{
			LabelScheme: SchemeGKE,
			PoolNames:   []string{"a3-pool"},
			Pools: map[string]PoolCapacity{
				"a3-pool": {
					MachineType:         "a3-highgpu-8g",
					NodePoolName:        "gpu-pool-a",
					IsGPU:               true,
					GPUType:             "H100",
					GKEAcceleratorLabel: "nvidia-h100-80gb",
					GPUProductLabelKey:  nvidiaGPUProductLabel,
					GPUProductLabel:     "NVIDIA-H100-80GB-HBM3",
					GPUResourceName:     "nvidia.com/gpu",
					GPUsPerNode:         8,
					ReadyNodes:          2,
				},
			},
		}
	})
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
	explicitOrc := newTestClient(func(o *Client) {
		o.Inventory = &Inventory{LabelScheme: SchemeGeneric, ExplicitMode: true}
	})
	gpuClusterOrc := newTestClient(func(o *Client) {
		o.Inventory = &Inventory{
			LabelScheme: SchemeGeneric,
			PoolNames:   []string{"nv"},
			Pools: map[string]PoolCapacity{
				"nv": {MachineType: "p5.48xlarge", IsGPU: true, GPUResourceName: "nvidia.com/gpu", GPUsPerNode: 8, ReadyNodes: 1},
			},
		}
	})
	cpuOnlyOrc := newTestClient(func(o *Client) {
		o.Inventory = &Inventory{
			LabelScheme: SchemeGeneric,
			PoolNames:   []string{"cpu"},
			Pools: map[string]PoolCapacity{
				"cpu": {MachineType: "n2-standard-32", AllocatableCPUMilli: 31000, ReadyNodes: 2},
			},
		}
	})

	for _, tc := range []struct {
		name        string
		orc         *Client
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
			_, err := tc.orc.resolveK8sHardwareRequirements(&job)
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

func TestResolveK8sHardwareRequirements_GPUCPUAndExplicitSlice(t *testing.T) {
	t.Run("gpu_only_inventory_autodiscovers_gpu", func(t *testing.T) {
		orc := newTestClient(func(o *Client) {
			o.Inventory = &Inventory{
				LabelScheme: SchemeGeneric,
				PoolNames:   []string{"gpu-pool"},
				Pools: map[string]PoolCapacity{
					"gpu-pool": {MachineType: "a3-highgpu-8g", IsGPU: true, GPUsPerNode: 8, GPUType: "nvidia-h100-80gb", AllocatableCPUMilli: 208000, MemMiBPerNode: 1800000, ReadyNodes: 2},
				},
			}
		})
		job := orchestrator.JobDefinition{NumSlices: 1}
		profile, err := orc.resolveK8sHardwareRequirements(&job)
		if err != nil {
			t.Fatalf("resolveK8sHardwareRequirements(GPU) err = %v", err)
		}
		if job.MachineType != "a3-highgpu-8g" || profile.IsCPUMachine || profile.CapacityCount != 8 {
			t.Errorf("got machine=%q profile=%+v, want a3-highgpu-8g GPU count=8", job.MachineType, profile)
		}
	})

	t.Run("cpu_only_inventory_autodiscovers_cpu", func(t *testing.T) {
		orc := newTestClient(func(o *Client) {
			o.Inventory = &Inventory{
				LabelScheme: SchemeGeneric,
				PoolNames:   []string{"cpu-pool"},
				Pools: map[string]PoolCapacity{
					"cpu-pool": {MachineType: "n2-standard-16", AllocatableCPUMilli: 16000, MemMiBPerNode: 65536, ReadyNodes: 1},
				},
				CPUPoolCap: &PoolCapacity{MachineType: "n2-standard-16", AllocatableCPUMilli: 16000, MemMiBPerNode: 65536, ReadyNodes: 1},
			}
		})
		job := orchestrator.JobDefinition{NumSlices: 1}
		profile, err := orc.resolveK8sHardwareRequirements(&job)
		if err != nil {
			t.Fatalf("resolveK8sHardwareRequirements(CPU) err = %v", err)
		}
		if !profile.IsCPUMachine || profile.CapacityCount != 16 {
			t.Errorf("got profile=%+v, want CPU CapacityCount=16", profile)
		}
	})

	t.Run("explicit_mode_g2_l4_gpu_resolves_without_nodes", func(t *testing.T) {
		orc := newTestClient(func(o *Client) {
			o.Inventory = &Inventory{LabelScheme: SchemeGeneric, ExplicitMode: true}
		})
		job := orchestrator.JobDefinition{ComputeType: "g2-standard-4", NumSlices: 1}
		profile, err := orc.resolveK8sHardwareRequirements(&job)
		if err != nil {
			t.Fatalf("resolveK8sHardwareRequirements(g2-standard-4) err = %v", err)
		}
		if profile.IsCPUMachine || profile.CapacityCount != 1 {
			t.Errorf("got profile=%+v, want GPU CapacityCount=1", profile)
		}
	})

	t.Run("explicit_mode_cpu_machine_not_misclassified_as_gpu", func(t *testing.T) {
		orc := newTestClient(func(o *Client) {
			o.Inventory = &Inventory{LabelScheme: SchemeGeneric, ExplicitMode: true}
		})
		job := orchestrator.JobDefinition{ComputeType: "n2-standard-8", NumSlices: 1}
		profile, err := orc.resolveK8sHardwareRequirements(&job)
		if err != nil {
			t.Fatalf("resolveK8sHardwareRequirements(n2-standard-8) err = %v", err)
		}
		if !profile.IsCPUMachine {
			t.Errorf("got profile=%+v, want IsCPUMachine=true", profile)
		}
	})
}

func TestK8sGPUAndTPUFallbackResolution(t *testing.T) {
	orc := newTestClient(func(o *Client) {
		o.Inventory = &Inventory{
			LabelScheme: SchemeGeneric,
			PoolNames:   []string{"bm-gpu"},
			Pools: map[string]PoolCapacity{
				"bm-gpu": {IsGPU: true, GPUsPerNode: 8, GPUType: "NVIDIA-H100-80GB-HBM3", ReadyNodes: 1},
			},
		}
	})
	job := orchestrator.JobDefinition{NumSlices: 1}
	prof, err := orc.resolveK8sHardwareRequirements(&job)
	if err != nil || prof.IsCPUMachine || prof.CapacityCount != 8 {
		t.Fatalf("baremetal GPU pool = (prof=%+v, err=%v), want 8 GPUs", prof, err)
	}

	explicitOrc := newTestClient(func(o *Client) {
		o.Inventory = &Inventory{LabelScheme: SchemeGKE, ExplicitMode: true}
	})
	if lbl := explicitOrc.resolveK8sGKEAcceleratorLabel("a3-highgpu-8g", JobProfile{}, false); lbl != "nvidia-h100-80gb" {
		t.Errorf("explicit SchemeGKE a3-highgpu-8g label = %q, want nvidia-h100-80gb", lbl)
	}
	if prof, err := explicitOrc.buildK8sJobProfile(&orchestrator.JobDefinition{MachineType: "g4-standard-192"}, PoolCapacity{}, false, false); err != nil || prof.IsCPUMachine || prof.CapacityCount != 4 {
		t.Errorf("explicit g4-standard-192 profile = (%+v, %v), want 4 GPUs", prof, err)
	}
	if prof, err := explicitOrc.buildK8sJobProfile(&orchestrator.JobDefinition{MachineType: "custom-mem-64g"}, PoolCapacity{}, false, false); err != nil || !prof.IsCPUMachine {
		t.Errorf("custom-mem-64g profile = (%+v, %v), want CPU profile", prof, err)
	}
}

func TestK8sTPUPoolChipCountAndExplicitSliceTopologyMismatch(t *testing.T) {
	orc := newTestClient(func(o *Client) {
		o.Inventory = &Inventory{
			LabelScheme: SchemeTPUSlice,
			PoolNames:   []string{"v6e-4t"},
			Pools: map[string]PoolCapacity{
				"v6e-4t": {MachineType: "ct6e-standard-4t", IsTPU: true, TPUType: "v6e", TPUsPerNode: 4, ReadyNodes: 2},
			},
			Slices: []SliceInfo{{Name: "s-2x4", TPUType: "v6e", Topology: "2x4", Ready: true, NodesPerSlice: 2}},
		}
	})
	if got := orc.resolveK8sMachineType("v6e-1", nil); got != "ct6e-standard-1t" {
		t.Errorf("resolveK8sMachineType(v6e-1) = %q, want ct6e-standard-1t (not 4t pool)", got)
	}
	mismatchJob := orchestrator.JobDefinition{
		ComputeType:    "v6e-4",
		Topology:       "4x4",
		NumSlices:      1,
		NodeConstraint: map[string]string{tpuSliceNameLabel: "s-2x4"},
	}
	if _, err := orc.resolveK8sHardwareRequirements(&mismatchJob); err == nil || !strings.Contains(err.Error(), "does not match slice") {
		t.Errorf("explicit slice topology mismatch err = %v, want mismatch error", err)
	}
}

func TestGenericObservedNodeSelector_AMDSiblingConstraintSuppression(t *testing.T) {
	amdPool := PoolCapacity{
		MachineType:        "mi300x-bm",
		IsGPU:              true,
		GPUType:            "AMD_INSTINCT_MI300X",
		GPUResourceName:    "amd.com/gpu",
		GPUProductLabelKey: amdGPUProductLabel,
		GPUProductLabel:    "AMD_INSTINCT_MI300X",
		GPUsPerNode:        8,
		ReadyNodes:         2,
	}
	amdBetaPool := amdPool
	amdBetaPool.GPUProductLabelKey = betaAMDGPUProductLabel
	orc := newTestClient()

	// Constraining beta.amd.com/gpu.product-name suppresses GA sibling, and GA constrains beta sibling symmetrically.
	for _, tc := range []struct {
		name      string
		pool      PoolCapacity
		sel       map[string]string
		aff       map[string]string
		forbidKey string
	}{
		{"beta_aff_suppresses_ga", amdPool, map[string]string{}, map[string]string{betaAMDGPUProductLabel: "AMD_INSTINCT_MI300X|AMD_INSTINCT_MI325X"}, amdGPUProductLabel},
		{"beta_sel_suppresses_ga", amdPool, map[string]string{betaAMDGPUProductLabel: "AMD_INSTINCT_MI300X"}, nil, amdGPUProductLabel},
		{"ga_aff_suppresses_beta", amdBetaPool, map[string]string{}, map[string]string{amdGPUProductLabel: "AMD_INSTINCT_MI300X|AMD_INSTINCT_MI325X"}, betaAMDGPUProductLabel},
		{"ga_sel_suppresses_beta", amdBetaPool, map[string]string{amdGPUProductLabel: "AMD_INSTINCT_MI300X"}, nil, betaAMDGPUProductLabel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := tc.pool
			orc.applyGenericObservedNodeSelector(tc.sel, tc.aff, JobProfile{K8sPool: &p}, "", "", true)
			if _, leaked := tc.sel[tc.forbidKey]; leaked {
				t.Errorf("%s leaked despite sibling constraint: %v", tc.forbidKey, tc.sel)
			}
		})
	}
}

func TestResolveK8sMachineType_AllJSONShorthands(t *testing.T) {
	mappings := config.GetMachineMappings()
	if len(mappings.AcceleratorShorthandMap) == 0 {
		t.Fatal("expected non-empty accelerator_shorthand_map in machine_mappings.json")
	}
	c := newTestClient()
	for shorthand, wantMachineType := range mappings.AcceleratorShorthandMap {
		t.Run(shorthand, func(t *testing.T) {
			if got := c.resolveK8sMachineType(shorthand, nil); got != wantMachineType {
				t.Errorf("resolveK8sMachineType(%q) = %q, want %q", shorthand, got, wantMachineType)
			}
		})
	}
}

func TestResolveK8sHardwareRequirements_FractionalRTX6000Shorthands(t *testing.T) {
	for _, tc := range []struct {
		computeType string
		wantMachine string
	}{
		{"rtx-6000-1/8", "g4-standard-6"},
		{"rtx-6000-1/4", "g4-standard-12"},
		{"rtx-6000-1/2", "g4-standard-24"},
	} {
		t.Run("TypeK8s_explicit/"+tc.computeType, func(t *testing.T) {
			readLogs, restore := logging.CaptureForTesting(t)
			defer restore()

			c := newTestClient(func(c *Client) {
				c.Inventory = &Inventory{LabelScheme: SchemeGKE, ExplicitMode: true}
			})
			job := orchestrator.JobDefinition{ComputeType: tc.computeType}

			profile, err := c.resolveK8sHardwareRequirements(&job)
			if err != nil {
				t.Fatalf("resolveK8sHardwareRequirements(%q) in TypeK8s explicit mode unexpected error: %v", tc.computeType, err)
			}
			if job.MachineType != tc.wantMachine {
				t.Errorf("job.MachineType = %q, want %q", job.MachineType, tc.wantMachine)
			}
			if profile.IsCPUMachine || profile.IsTPU || profile.CapacityCount != 1 {
				t.Errorf("unexpected profile for %q: profile=%+v", tc.computeType, profile)
			}
			infoLogs, errLogs := readLogs()
			if strings.Contains(infoLogs+errLogs, "Unable to infer GPU count") {
				t.Errorf("unexpected GPU count fallback warning for %q in logs:\n%s\n%s", tc.computeType, infoLogs, errLogs)
			}
		})
	}
}
