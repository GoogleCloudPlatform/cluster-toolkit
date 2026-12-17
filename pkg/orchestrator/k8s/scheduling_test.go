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

package k8s

import (
	"reflect"
	"strings"
	"testing"

	"hpc-toolkit/pkg/orchestrator"

	corev1 "k8s.io/api/core/v1"
)

func TestBuildBaseNodeSelector_AndMarshal(t *testing.T) {
	t.Parallel()

	ns, err := BuildBaseNodeSelector(SchedulingOptions{
		NodeAffinityLabels: map[string]string{
			"zone":              "us-central1-a",
			"pool":              "pool-a|pool-b",
			GKETPUTopologyLabel: " 2X4 ",
		},
		PinCPUMachine: true,
		MachineType:   "N2-Standard-8",
	})
	if err != nil {
		t.Fatalf("BuildBaseNodeSelector() err = %v", err)
	}
	want := map[string]string{
		"zone":                         "us-central1-a",
		GKETPUTopologyLabel:            "2x4",
		corev1.LabelInstanceTypeStable: "n2-standard-8",
	}
	if !reflect.DeepEqual(ns, want) {
		t.Errorf("BuildBaseNodeSelector() = %v, want %v", ns, want)
	}

	if _, err := BuildBaseNodeSelector(SchedulingOptions{
		NodeAffinityLabels: map[string]string{GKETPUTopologyLabel: "invalid-topo"},
	}); err == nil || !strings.Contains(err.Error(), "invalid topology format") {
		t.Errorf("invalid topology err = %v, want invalid topology format", err)
	}

	yamlStr, err := MarshalNodeSelectorYAML(ns, 16)
	if err != nil || !strings.Contains(yamlStr, "zone: us-central1-a") {
		t.Errorf("MarshalNodeSelectorYAML() = (%q, %v)", yamlStr, err)
	}
	if empty, err := MarshalNodeSelectorYAML(nil, 16); err != nil || empty != "" {
		t.Errorf("MarshalNodeSelectorYAML(nil) = (%q, %v), want empty", empty, err)
	}
}

func TestGetAffinity_AndBuildAffinityYAML(t *testing.T) {
	t.Parallel()

	aff, err := GetAffinity(SchedulingOptions{
		OmitGKENodePool: true,
	})
	if err != nil || aff != nil {
		t.Fatalf("GetAffinity(empty, OmitGKENodePool=true) = (%+v, %v), want nil", aff, err)
	}

	aff, err = GetAffinity(SchedulingOptions{
		ExcludedNodePools:   []string{"head-np", "default-pool", "head-np"},
		ExcludeAccelerators: true,
		NodeAffinityLabels: map[string]string{
			"zone": "us-central1-a|us-central1-b",
			"tier": "high",
		},
	})
	if err != nil || aff == nil || aff.NodeAffinity == nil {
		t.Fatalf("GetAffinity() = (%+v, %v)", aff, err)
	}
	exprs := aff.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0].MatchExpressions
	if len(exprs) != 4 {
		t.Fatalf("MatchExpressions len = %d, want 4 (%+v)", len(exprs), exprs)
	}
	if exprs[0].Key != GKENodePoolLabel || !reflect.DeepEqual(exprs[0].Values, []string{"default-pool", "head-np"}) {
		t.Errorf("excluded pools expr = %+v", exprs[0])
	}

	if _, err := GetAffinity(SchedulingOptions{
		OmitGKENodePool:    true,
		NodeAffinityLabels: map[string]string{"zone": "a||b"},
	}); err == nil {
		t.Errorf("GetAffinity(empty OR branch) = nil, want error")
	}

	yamlOut, err := BuildAffinityYAML(SchedulingOptions{OmitGKENodePool: true, NodeAffinityLabels: map[string]string{"zone": "a|b"}})
	if err != nil || !strings.Contains(yamlOut, "operator: In") {
		t.Errorf("BuildAffinityYAML() = (%q, %v)", yamlOut, err)
	}
}

func TestAddTopologyLabel_AndTolerations(t *testing.T) {
	t.Parallel()

	ns := map[string]string{}
	if err := AddTopologyLabel(ns, SchedulingOptions{Topology: "2x4"}, false, false); err != nil {
		t.Fatalf("AddTopologyLabel(TPU) err = %v", err)
	}
	if ns[GKETPUTopologyLabel] != "2x4" {
		t.Errorf("nodeSelector = %v, want %s=2x4", ns, GKETPUTopologyLabel)
	}
	if err := AddTopologyLabel(ns, SchedulingOptions{Topology: "2x4"}, true, false); err == nil {
		t.Errorf("AddTopologyLabel(GPU) = nil, want error")
	}
	if err := AddTopologyLabel(ns, SchedulingOptions{Topology: "2x4"}, false, true); err == nil {
		t.Errorf("AddTopologyLabel(CPU) = nil, want error")
	}

	tols := GetTolerations("v6e-4")
	if len(tols) != 1 || tols[0].Key != "google.com/tpu" {
		t.Errorf("GetTolerations(v6e-4) = %+v", tols)
	}
	if got := GetTolerations("n2-standard-8"); got != nil {
		t.Errorf("GetTolerations(CPU) = %+v, want nil", got)
	}
	yamlTols, err := MarshalTolerationsYAML(tols, 16)
	if err != nil || !strings.Contains(yamlTols, "google.com/tpu") {
		t.Errorf("MarshalTolerationsYAML() = (%q, %v)", yamlTols, err)
	}
}

func TestPredefinedMachineFamily_AndCPUPoolConstraints(t *testing.T) {
	t.Parallel()

	for mt, want := range map[string]string{
		"":              "",
		"custom":        "",
		"f1-micro":      "n1",
		"g1-small":      "n1",
		"custom-8-16":   "",
		"n2-custom-8":   "",
		"n2-standard-8": "n2",
		"c3-highcpu-44": "c3",
	} {
		if got := PredefinedMachineFamily(mt); got != want {
			t.Errorf("PredefinedMachineFamily(%q) = %q, want %q", mt, got, want)
		}
	}
	if HasUserCPUPoolConstraint(map[string]string{"other": "v"}) {
		t.Errorf("HasUserCPUPoolConstraint(other) = true, want false")
	}
	if !HasUserCPUPoolConstraint(map[string]string{corev1.LabelInstanceTypeStable: "n2-standard-8"}) {
		t.Errorf("HasUserCPUPoolConstraint(instance-type) = false, want true")
	}
}

func TestResolveNodeSelectorAccelerator_K8sComputeTypeFallback(t *testing.T) {
	t.Parallel()
	orc := newTestK8sOrchestrator(nil)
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
			gotLabel, gotTPU, gotGPU := orc.resolveNodeSelectorAccelerator(orchestrator.JobDefinition{ComputeType: tc.compute}, JobProfile{})
			if gotLabel != tc.wantLabel || gotTPU != tc.wantTPU || gotGPU != tc.wantGPU {
				t.Errorf("resolveNodeSelectorAccelerator(%q) = (%q, tpu=%v, gpu=%v), want (%q, tpu=%v, gpu=%v)",
					tc.compute, gotLabel, gotTPU, gotGPU, tc.wantLabel, tc.wantTPU, tc.wantGPU)
			}
		})
	}
}

func TestHasGKENodePoolLabel_SchemeGKEAndGeneric(t *testing.T) {
	t.Parallel()

	orcGKE := newTestK8sOrchestrator(nil, func(o *Orchestrator) {
		o.client.Inventory = &Inventory{
			LabelScheme: SchemeGKE,
			PoolNames:   []string{"p1", "p2"},
			Pools: map[string]PoolCapacity{
				"p1": {MachineType: "n2-standard-8", NodePoolName: "cpu-pool"},
				"p2": {MachineType: "bare-node"},
			},
		}
	})
	if !orcGKE.hasGKENodePoolLabel("n2-standard-8", nil) {
		t.Errorf("expected true when matched pool has NodePoolName")
	}
	if orcGKE.hasGKENodePoolLabel("bare-node", nil) {
		t.Errorf("expected false when matched pool by machineType has empty NodePoolName")
	}
	if orcGKE.hasGKENodePoolLabel("bare-node", &PoolCapacity{MachineType: "bare-node"}) {
		t.Errorf("expected false when explicit pool has empty NodePoolName")
	}
	if !orcGKE.hasGKENodePoolLabel("scaled-to-zero-type", nil) {
		t.Errorf("expected true fallback when no pool matches and at least one pool carries NodePoolName")
	}

	orcAllEmpty := newTestK8sOrchestrator(nil, func(o *Orchestrator) {
		o.client.Inventory = &Inventory{
			LabelScheme: SchemeGKE,
			PoolNames:   []string{"p2"},
			Pools: map[string]PoolCapacity{
				"p2": {MachineType: "bare-node"},
			},
		}
	})
	if orcAllEmpty.hasGKENodePoolLabel("unmatched-type", nil) {
		t.Errorf("expected false when no pool carries NodePoolName")
	}

	orcExplicit := newTestK8sOrchestrator(nil, func(o *Orchestrator) {
		o.client.Inventory = &Inventory{LabelScheme: SchemeGKE, ExplicitMode: true}
	})
	if !orcExplicit.hasGKENodePoolLabel("n2-standard-8", nil) {
		t.Errorf("expected true for SchemeGKE ExplicitMode")
	}

	orcGeneric := newTestK8sOrchestrator(nil, func(o *Orchestrator) {
		o.client.Inventory = &Inventory{LabelScheme: SchemeGeneric}
	})
	if orcGeneric.hasGKENodePoolLabel("n2-standard-8", nil) {
		t.Errorf("expected false for SchemeGeneric")
	}
}
