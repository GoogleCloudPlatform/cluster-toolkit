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

package config

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/zclconf/go-cty/cty"
)

func TestCalculateAcceleratorNodes(t *testing.T) {
	tests := []struct {
		name          string
		machineType   string
		topology      string
		expectedNodes int
		expectErr     bool
	}{
		{
			name:          "v4 standard 4 chips per VM",
			machineType:   "ct4p-hightpu-4t",
			topology:      "4x4x4",
			expectedNodes: 16, // 64 / 4
			expectErr:     false,
		},
		{
			name:          "v5p standard 4 chips per VM",
			machineType:   "ct5p-hightpu-4t",
			topology:      "4x4x4",
			expectedNodes: 16, // 64 / 4
			expectErr:     false,
		},
		{
			name:          "v5litepod 8 chips per VM",
			machineType:   "ct5lp-hightpu-8t",
			topology:      "8x16",
			expectedNodes: 16, // 128 / 8
			expectErr:     false,
		},
		{
			name:          "v5litepod string literal 8 chips per VM",
			machineType:   "v5litepod-16",
			topology:      "4x4",
			expectedNodes: 2, // 16 / 8
			expectErr:     false,
		},
		{
			name:          "v6e 4 chips per VM",
			machineType:   "ct6e-standard-4t",
			topology:      "2x2",
			expectedNodes: 1, // 4 / 4
			expectErr:     false,
		},
		{
			name:          "v7x 4 chip per VM test",
			machineType:   "tpu7x-standard-4t",
			topology:      "4x4x4",
			expectedNodes: 16, // 64 / 4
			expectErr:     false,
		},
		{
			name:          "not divisible error",
			machineType:   "ct5p-hightpu-4t",
			topology:      "2x1x1", // 2 chips
			expectedNodes: 0,
			expectErr:     true,
		},
		{
			name:          "invalid topology format",
			machineType:   "ct5lp-hightpu-8t",
			topology:      "8x16xfoo",
			expectedNodes: 0,
			expectErr:     true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			nodes, err := CalculateAcceleratorNodes(tc.machineType, tc.topology, 0)
			if tc.expectErr {
				if err == nil {
					t.Fatalf("expected error but got nil")
				}
			} else {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if nodes != tc.expectedNodes {
					t.Errorf("expected %d nodes, got %d", tc.expectedNodes, nodes)
				}
			}
		})
	}
}

func TestCalculateAcceleratorNodes_WithExplicitCount(t *testing.T) {
	nodes, err := CalculateAcceleratorNodes("ct5p-hightpu-4t", "4x4x4", 8)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if nodes != 8 {
		t.Errorf("expected 8 nodes, got %d", nodes)
	}
}

func TestExtractTopology(t *testing.T) {
	bp := Blueprint{}

	mod1 := &Module{
		Settings: Dict{}.With("tpu_topology", cty.StringVal("4x4x4")),
	}
	if topo, ok := ExtractTopology(bp, mod1); !ok || topo != "4x4x4" {
		t.Errorf("expected 4x4x4, got %v (ok=%v)", topo, ok)
	}

	// Test placement_policy with 3D topology
	pp3D := cty.ObjectVal(map[string]cty.Value{"tpu_topology": cty.StringVal("2x2x2")})
	mod2 := &Module{
		Settings: Dict{}.With("placement_policy", pp3D),
	}
	if topo, ok := ExtractTopology(bp, mod2); !ok || topo != "2x2x2" {
		t.Errorf("expected 2x2x2, got %v (ok=%v)", topo, ok)
	}

	// Test placement_policy with 2D topology
	pp2D := cty.ObjectVal(map[string]cty.Value{"tpu_topology": cty.StringVal("4x4")})
	mod4 := &Module{
		Settings: Dict{}.With("placement_policy", pp2D),
	}
	if topo, ok := ExtractTopology(bp, mod4); !ok || topo != "4x4" {
		t.Errorf("expected 4x4 from placement_policy, got %v (ok=%v)", topo, ok)
	}

	mod3 := &Module{
		Settings: Dict{},
	}
	if topo, ok := ExtractTopology(bp, mod3); ok {
		t.Errorf("expected false, got %v", topo)
	}
}

func TestExtractTopologyFromWorkloadPolicy(t *testing.T) {
	// Test check used modules for workload_policy (2D topology)
	wpMod2D := Module{
		ID:       "wp2d",
		Settings: Dict{}.With("workload_policy", cty.ObjectVal(map[string]cty.Value{"accelerator_topology": cty.StringVal("4x4")})),
	}
	bpTest2D := Blueprint{
		Groups: []Group{
			{
				Modules: []Module{wpMod2D},
			},
		},
	}
	modUse2D := &Module{
		Use:      []ModuleID{"wp2d"},
		Settings: Dict{},
	}
	if topo, ok := extractTopologyFromWorkloadPolicy(bpTest2D, modUse2D); !ok || topo != "4x4" {
		t.Errorf("expected 4x4 from workload_policy, got %v (ok=%v)", topo, ok)
	}

	// Test check used modules for workload_policy (3D topology)
	wpMod3D := Module{
		ID:       "wp3d",
		Settings: Dict{}.With("workload_policy", cty.ObjectVal(map[string]cty.Value{"accelerator_topology": cty.StringVal("2x2x1")})),
	}
	bpTest := Blueprint{
		Groups: []Group{
			{
				Modules: []Module{wpMod3D},
			},
		},
	}

	modUse3D := &Module{
		Use:      []ModuleID{"wp3d"},
		Settings: Dict{},
	}
	if topo, ok := extractTopologyFromWorkloadPolicy(bpTest, modUse3D); !ok || topo != "2x2x1" {
		t.Errorf("expected 2x2x1 from workload_policy, got %v (ok=%v)", topo, ok)
	}

	// Test check used modules for workload_policy without topology
	wpModNoTopo := Module{
		ID:       "wp_no_topo",
		Settings: Dict{}.With("workload_policy", cty.ObjectVal(map[string]cty.Value{"type": cty.StringVal("HIGH_THROUGHPUT")})),
	}
	bpTestNoTopo := Blueprint{
		Groups: []Group{
			{
				Modules: []Module{wpModNoTopo},
			},
		},
	}
	modUseNoTopo := &Module{
		Use:      []ModuleID{"wp_no_topo"},
		Settings: Dict{},
	}
	if topo, ok := extractTopologyFromWorkloadPolicy(bpTestNoTopo, modUseNoTopo); ok {
		t.Errorf("expected false when workload_policy lacks topology, got %v", topo)
	}

}

func TestExpandHardwareSettings(t *testing.T) {
	bp := Blueprint{}

	mod1 := &Module{
		Settings: Dict{}.
			With("static_node_count", cty.NumberIntVal(10)).
			With("machine_type", cty.StringVal("ct6e-standard-4t")).
			With("tpu_topology", cty.StringVal("2x2")),
	}
	err := expandHardwareSettings(bp, mod1)
	if err != nil {
		t.Errorf("expected no error, got %v", err)
	}
	count, _ := mod1.Settings.Get("static_node_count").AsBigFloat().Int64()
	if count != 10 {
		t.Errorf("expected static_node_count 10, got %d", count)
	}

	mod2 := &Module{
		Settings: Dict{}.
			With("machine_type", cty.StringVal("ct6e-standard-4t")).
			With("tpu_topology", cty.StringVal("2x2")),
	}
	err = expandHardwareSettings(bp, mod2)
	if err != nil {
		t.Errorf("expected no error, got %v", err)
	}
	count2, _ := mod2.Settings.Get("static_node_count").AsBigFloat().Int64()
	if count2 != 1 {
		t.Errorf("expected static_node_count 1, got %d", count2)
	}

	mod3 := &Module{
		Settings: Dict{}.
			With("machine_type", cty.StringVal("ct5lp-hightpu-8t")).
			With("tpu_topology", cty.StringVal("8x16")),
	}
	err = expandHardwareSettings(bp, mod3)
	if err != nil {
		t.Errorf("expected no error, got %v", err)
	}
	count3, _ := mod3.Settings.Get("static_node_count").AsBigFloat().Int64()
	if count3 != 16 {
		t.Errorf("expected static_node_count 16, got %d", count3)
	}

	// Test that it skips non-TPU machine types
	mod4 := &Module{
		Settings: Dict{}.
			With("machine_type", cty.StringVal("n2-standard-2")).
			With("tpu_topology", cty.StringVal("2x2")),
	}
	err = expandHardwareSettings(bp, mod4)
	if err != nil {
		t.Errorf("expected no error, got %v", err)
	}
	if mod4.Settings.Has("static_node_count") {
		t.Errorf("expected static_node_count NOT to be set for non-TPU machine type")
	}

	// Test that it skips Flex Start pools
	mod5 := &Module{
		Settings: Dict{}.
			With("machine_type", cty.StringVal("ct6e-standard-4t")).
			With("tpu_topology", cty.StringVal("2x2")).
			With("enable_flex_start", cty.BoolVal(true)),
	}
	err = expandHardwareSettings(bp, mod5)
	if err != nil {
		t.Errorf("expected no error, got %v", err)
	}
	if mod5.Settings.Has("static_node_count") {
		t.Errorf("expected static_node_count NOT to be set when enable_flex_start is true")
	}
}

func TestResolveTopologyForChips(t *testing.T) {
	tests := []struct {
		name       string
		prefix     string
		totalChips int
		wantShape  string
		wantErr    bool
	}{
		{
			name:       "v4 8 cores (4 chips)",
			prefix:     "v4",
			totalChips: 8,
			wantShape:  "2x2x1",
			wantErr:    false,
		},
		{
			name:       "v4 16 cores (8 chips)",
			prefix:     "v4",
			totalChips: 16,
			wantShape:  "2x2x2",
			wantErr:    false,
		},
		{
			name:       "v5p 8 cores (4 chips)",
			prefix:     "v5p",
			totalChips: 8,
			wantShape:  "2x2x1",
			wantErr:    false,
		},
		{
			name:       "v5p 16 cores (8 chips)",
			prefix:     "v5p",
			totalChips: 16,
			wantShape:  "2x2x2",
			wantErr:    false,
		},
		{
			name:       "tpu7x 2048 chips",
			prefix:     "tpu7x",
			totalChips: 2048,
			wantShape:  "",
			wantErr:    true,
		},
		{
			name:       "v6e 1 chip",
			prefix:     "v6e",
			totalChips: 1,
			wantShape:  "1x1",
			wantErr:    false,
		},
		{
			name:       "v6e 256 chips",
			prefix:     "v6e",
			totalChips: 256,
			wantShape:  "16x16",
			wantErr:    false,
		},
		{
			name:       "tpu7x 1 chip (Fail)",
			prefix:     "tpu7x",
			totalChips: 1,
			wantShape:  "",
			wantErr:    true,
		},
		{
			name:       "v4 3 cores (Fail)",
			prefix:     "v4",
			totalChips: 3,
			wantShape:  "",
			wantErr:    true,
		},
		{
			name:       "v5p 7 cores (Fail)",
			prefix:     "v5p",
			totalChips: 7,
			wantShape:  "",
			wantErr:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resolvedMachineType := ResolveMachineType(tt.prefix)
			got, err := ResolveTopologyForChips(fmt.Sprintf("%s-%d", tt.prefix, tt.totalChips), resolvedMachineType)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ResolveTopologyForChips() error = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.wantShape {
				t.Errorf("ResolveTopologyForChips() got = %v, want %v", got, tt.wantShape)
			}
		})
	}
}

func TestCT5LAndUppercaseTPUNormalization(t *testing.T) {
	for _, tc := range []struct {
		shorthand, machine, want string
	}{
		{"v5e-8", "ct5l-hightpu-8t", "2x4"},
		{"v5e-8", "CT5L-HIGHTPU-8T", "2x4"},
		{" V4-8 ", "CT4P-HIGHTPU-4T", "2x2x1"},
		{"V5P-8", "CT5P-HIGHTPU-4T", "2x2x1"},
	} {
		if got, err := ResolveTopologyForChips(tc.shorthand, tc.machine); err != nil || got != tc.want {
			t.Errorf("ResolveTopologyForChips(%q, %q) = (%q, %v), want (%q, nil)", tc.shorthand, tc.machine, got, err, tc.want)
		}
	}
	if _, err := ResolveTopologyForChips("TPU7X-16", "TPU7X-STANDARD-4T"); err == nil || !strings.Contains(err.Error(), "--topology") {
		t.Errorf("ResolveTopologyForChips(TPU7X-16) err = %v, want --topology error", err)
	}
	if _, err := ResolveTopologyForChips("v5e-2X4", "ct5l-hightpu-8t"); err == nil || !strings.Contains(err.Error(), "Use --topology flag") {
		t.Errorf("ResolveTopologyForChips(v5e-2X4) err = %v, want --topology hint", err)
	}
	if err := ValidateHardwareRequest("ct5l-hightpu-8t", "2x4"); err != nil {
		t.Errorf("ValidateHardwareRequest(ct5l-hightpu-8t, 2x4) = %v, want nil", err)
	}
	if err := ValidateHardwareRequest("CT5L-HIGHTPU-8T", "2x4"); err != nil {
		t.Errorf("ValidateHardwareRequest(CT5L-HIGHTPU-8T, 2x4) = %v, want nil", err)
	}
	if err := ValidateHardwareRequest(" ct6e-standard-4t ", "3x3"); err == nil {
		t.Errorf("ValidateHardwareRequest(whitespace TPU, 3x3) = nil, want invalid topology error")
	}
	if got, ok := DefaultTopologyForChips("CT5L-HIGHTPU-8T", 8); !ok || got != "2x4" {
		t.Errorf("DefaultTopologyForChips(CT5L-HIGHTPU-8T, 8) = (%q, %v), want (2x4, true)", got, ok)
	}
}

func TestCT5LAndUppercaseMaxCubesAndAcceleratorsPerVM(t *testing.T) {
	// 4x4x12 is outside valid3DShapes so ValidateHardwareRequest must reach getMaxCubes("TPU7X-STANDARD-4T") == 144.
	if err := ValidateHardwareRequest("TPU7X-STANDARD-4T", "4x4x12"); err != nil {
		t.Errorf("ValidateHardwareRequest(TPU7X-STANDARD-4T, 4x4x12) = %v, want nil", err)
	}
	if err := Validate3DTopology("4x4x8", "TPU7X-STANDARD-4T", true); err != nil {
		t.Errorf("Validate3DTopology(4x4x8, TPU7X-STANDARD-4T, dyn=true) = %v, want nil", err)
	}
	if err := ValidateHardwareRequest("CT4P-HIGHTPU-4T", "16x16x20"); err == nil {
		t.Errorf("ValidateHardwareRequest(CT4P-HIGHTPU-4T, 16x16x20) = nil, want max-cubes error")
	}
	for _, tc := range []struct {
		machine string
		want    int
	}{
		{"CT5L-HIGHTPU-8T", 8},
		{"CT5L-HIGHTPU-4T", 4},
		{"CT5L", 8},
	} {
		if got := AcceleratorsPerVM(tc.machine); got != tc.want {
			t.Errorf("AcceleratorsPerVM(%q) = %d, want %d", tc.machine, got, tc.want)
		}
	}
	if nodes, err := CalculateAcceleratorNodes("CT5L-HIGHTPU-8T", "2x4", 0); err != nil || nodes != 1 {
		t.Errorf("CalculateAcceleratorNodes(CT5L-HIGHTPU-8T, 2x4) = (%d, %v), want (1, nil)", nodes, err)
	}
	if !IsTPU(" ct6e-standard-4t ") || !IsTPU(" v6e-8 ") || !IsTPU(" ct5l ") {
		t.Errorf("IsTPU must trim whitespace for TPU names and shorthands")
	}
}

func TestIsTPU(t *testing.T) {
	tests := []struct {
		accelType string
		want      bool
	}{
		{"v4-8", true},
		{"v5litepod-8", true},
		{"v6e-8", true},
		{"tpu7x", true},
		{"ct4p-hightpu-4t", true},
		{"ct5lp-hightpu-8t", true},
		{"v5litepod-16", true},
		{"l4-1", false},
		{"nvidia-tesla-a100", false},
		{"g2-standard-12", false},
		{"n2-standard-2", false},
		{"v1-standard-2", false},
		{"v5x", false},
	}
	for _, tt := range tests {
		if got := IsTPU(tt.accelType); got != tt.want {
			t.Errorf("IsTPU(%q) = %v, want %v", tt.accelType, got, tt.want)
		}
	}
}

func TestMatchesTPUFamily(t *testing.T) {
	tests := []struct {
		name      string
		accelType string
		families  []string
		want      bool
	}{
		{"v6e matches 2D", "v6e-8", valid2DTPUFamilies, true},
		{"v5litepod matches 2D", "v5litepod-8", valid2DTPUFamilies, true},
		{"v5litepod matches 2D", "v5litepod-16", valid2DTPUFamilies, true},
		{"l4 does not match 2D", "l4-1", valid2DTPUFamilies, false},
		{"v4 matches 3D", "v4-8", valid3DTPUFamilies, true},
		{"v5p matches 3D", "v5p-8", valid3DTPUFamilies, true},
		{"v6e does not match 3D", "v6e-8", valid3DTPUFamilies, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := matchesTPUFamily(tt.accelType, tt.families); got != tt.want {
				t.Errorf("matchesTPUFamily(%q, %v) = %v, want %v", tt.accelType, tt.families, got, tt.want)
			}
		})
	}
}

func TestResolveMachineType(t *testing.T) {
	tests := []struct {
		accelType string
		want      string
	}{
		{"v4-8", "ct4p-hightpu-4t"},
		{"v5litepod-8", "ct5lp-hightpu-8t"},
		{"v5e-8", "ct5lp-hightpu-8t"},
		{"v5e-4", "ct5lp-hightpu-4t"},
		{"l4-1", "g2-standard-12"},
		{"rtx-6000-1/8", "g4-standard-6"},
		{"rtx-6000-1/4", "g4-standard-12"},
		{"rtx-6000-1/2", "g4-standard-24"},
		{"rtx-6000-1", "g4-standard-48"},
		{"unknown", "unknown"},
		{"ct4p-hightpu-4t", "ct4p-hightpu-4t"},
	}
	for _, tt := range tests {
		if got := ResolveMachineType(tt.accelType); got != tt.want {
			t.Errorf("ResolveMachineType(%q) = %q, want %q", tt.accelType, got, tt.want)
		}
	}
}

func TestGetCandidatesForShorthand(t *testing.T) {
	tests := []struct {
		shorthand string
		want      []string
	}{
		{"v5litepod", []string{"ct5lp-hightpu-1t", "ct5lp-hightpu-4t", "ct5lp-hightpu-8t"}},
		{"v5e", []string{"ct5lp-hightpu-1t", "ct5lp-hightpu-4t", "ct5lp-hightpu-8t"}},
		{"v5", []string{"ct5lp-hightpu-1t", "ct5lp-hightpu-4t", "ct5lp-hightpu-8t", "ct5p-hightpu-4t"}},
		{"v4", []string{"ct4p-hightpu-4t"}},
		{"v5p", []string{"ct5p-hightpu-4t"}},
		{"l4", []string{"g2-standard-12", "g2-standard-24", "g2-standard-48", "g2-standard-96"}},
		{"rtx", []string{"g4-standard-12", "g4-standard-192", "g4-standard-24", "g4-standard-384", "g4-standard-48", "g4-standard-6", "g4-standard-96"}},
		{"unknown", nil},
	}
	for _, tt := range tests {
		got := GetCandidatesForShorthand(tt.shorthand)
		if !slices.Equal(got, tt.want) {
			t.Errorf("GetCandidatesForShorthand(%q) = %v, want %v", tt.shorthand, got, tt.want)
		}
	}
}

func TestValidateHardwareRequest(t *testing.T) {
	tests := []struct {
		name        string
		machineType string
		topology    string
		wantErr     bool
	}{
		{"Valid TPU v4", "ct4p-hightpu-4t", "2x2x1", false},
		{"Valid TPU v6e", "v6e-8", "2x2", false},
		{"Invalid TPU v6e shape", "v6e-8", "3x3", true},
		{"Valid TPU v5litepod", "v5litepod-16", "4x4", false},
		{"Valid TPU v5e", "v5e-16", "4x4", false},
		{"Invalid TPU v5litepod shape", "v5litepod-16", "3x3", true},
		{"Invalid TPU v4 dimensions", "ct4p-hightpu-4t", "2x2", true}, // Needs 3D
		{"Invalid TPU v4 shape", "ct4p-hightpu-4t", "3x3x3", true},
		{"Unknown TPU family fails", "tpu-v7-8", "2x2x2", true},
		{"Non-TPU skips validation", "l4-1", "invalid", false},
		{"Valid non-standard v4 shape", "ct4p-hightpu-4t", "4x4x12", false},
		{"Valid non-standard v5p shape", "ct5p-hightpu-4t", "4x4x12", false},
		{"Invalid v5p shape (unsorted)", "ct5p-hightpu-4t", "4x12x4", true},
		{"Invalid v4 shape (unsorted)", "ct4p-hightpu-4t", "4x12x4", true},
		{"Topology exceeding max cubes", "ct4p-hightpu-4t", "16x16x32", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateHardwareRequest(tt.machineType, tt.topology)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateHardwareRequest() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestCheckTopologyContainment(t *testing.T) {
	tests := []struct {
		name      string
		requested string
		container string
		accelType string
		wantFit   bool
		wantErr   bool
	}{
		{
			name:      "Perfect fit",
			requested: "2x2",
			container: "2x2",
			accelType: "v6e",
			wantFit:   true,
			wantErr:   false,
		},
		{
			name:      "Fits inside",
			requested: "2x2",
			container: "4x4",
			accelType: "v6e",
			wantFit:   true,
			wantErr:   false,
		},
		{
			name:      "Doesn't fit (too large)",
			requested: "4x4",
			container: "2x2",
			accelType: "v6e",
			wantFit:   false,
			wantErr:   false,
		},
		{
			name:      "Different dimensions",
			requested: "2x2x1",
			container: "4x4",
			accelType: "v6e",
			wantFit:   false,
			wantErr:   false,
		},
		{
			name:      "Invalid requested topology (NaN)",
			requested: "2xfoo",
			container: "4x4",
			accelType: "v6e",
			wantFit:   false,
			wantErr:   true,
		},
		{
			name:      "Invalid container topology (NaN)",
			requested: "2x2",
			container: "4xbar",
			accelType: "v6e",
			wantFit:   false,
			wantErr:   true,
		},
		{
			name:      "V6e invalid subset shape (fits geometrically)",
			requested: "3x3",
			container: "4x4",
			accelType: "v6e",
			wantFit:   true,
			wantErr:   false,
		},
		{
			name:      "V4 invalid subset shape (fits geometrically)",
			requested: "3x3x3",
			container: "4x4x4",
			accelType: "v4",
			wantFit:   true,
			wantErr:   false,
		},
		{
			name:      "V4 valid non-standard subset shape",
			requested: "4x4x12",
			container: "4x4x16",
			accelType: "v4",
			wantFit:   true,
			wantErr:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := CheckTopologyContainment(tt.requested, tt.container, tt.accelType)
			if (err != nil) != tt.wantErr {
				t.Fatalf("CheckTopologyContainment() error = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.wantFit {
				t.Errorf("CheckTopologyContainment() got = %v, want %v", got, tt.wantFit)
			}
		})
	}
}

func TestIs3DTorusTPU(t *testing.T) {
	tests := []struct {
		name        string
		machineType string
		wantResult  bool
	}{
		{
			name:        "v4 chip name (Torus)",
			machineType: "ct4p-hightpu-4t",
			wantResult:  true,
		},
		{
			name:        "v5p machine name (Torus)",
			machineType: "ct5p-hightpu-4t",
			wantResult:  true,
		},
		{
			name:        "v5e machine name (2D Mesh)",
			machineType: "ct5l-hightpu-4t",
			wantResult:  false,
		},
		{
			name:        "v6e machine name (2D Mesh)",
			machineType: "ct6e-standard-8t",
			wantResult:  false,
		},
		{
			name:        "tpu7x machine name (Exclude)",
			machineType: "tpu7x-standard-16t",
			wantResult:  false,
		},
		{
			name:        "Shorthand v4-8",
			machineType: "v4-8",
			wantResult:  true,
		},
		{
			name:        "Shorthand v5p-8",
			machineType: "v5p-8",
			wantResult:  true,
		},
		{
			name:        "Non-TPU machine type",
			machineType: "a2-highgpu-1g",
			wantResult:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Is3DTorusTPU(tt.machineType)
			if got != tt.wantResult {
				t.Errorf("Is3DTorusTPU(%q) = %v, want %v", tt.machineType, got, tt.wantResult)
			}
		})
	}
}

func TestDefaultTopologyForChips(t *testing.T) {
	tests := []struct {
		mt    string
		chips int
		want  string
		ok    bool
	}{
		{"tpu7x-standard-1t", 1, "1x1x1", true},
		{"tpu7x-standard-4t", 4, "2x2x1", true},
		{"tpu7x-standard-4t", 8, "2x2x2", true},
		{"ct5p-hightpu-4t", 8, "2x2x2", true},
		{"ct4p-hightpu-4t", 4, "2x2x1", true},
		{"ct6e-standard-4t", 8, "2x4", true},
		{"ct5lp-hightpu-8t", 8, "2x4", true},
		{"ct5l-hightpu-8t", 8, "2x4", true},
		{"ct6e-standard-1t", 1, "1x1", true},
		{"n2-standard-8", 4, "", false},
		{"tpu7x-standard-4t", 3, "", false},
	}
	for _, tc := range tests {
		got, ok := DefaultTopologyForChips(tc.mt, tc.chips)
		if got != tc.want || ok != tc.ok {
			t.Errorf("DefaultTopologyForChips(%q, %d) = (%q, %v), want (%q, %v)", tc.mt, tc.chips, got, ok, tc.want, tc.ok)
		}
	}
}

func TestIsKnownAccelerator(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in   string
		want bool
	}{
		{"", false},
		{"n2d-standard-64", false},
		{"n1-standard-8", false},
		{"e2-medium", false},
		{"f1-micro", false},
		{"g1-small", false},
		{"h3-standard-88", false},
		{"t2d-standard-4", false},
		{"c3-highmem-88", false},
		{"c4a-standard-8", false},
		{"v6e-8", true},
		{"tpu7x", true},
		{"v7x", true},
		{"v7x-8", true},
		{"ironwood", true},
		{"ironwood-8", true},
		{"trillium", true},
		{"trillium-8", true},
		{"v5-lite", true},
		{"v5-lite-8", true},
		{"v5_lite", true},
		{"v5_lite-8", true},
		{"v5lite", true},
		{"v5lite-8", true},
		{"ct6e-standard-4t", true},
		{"l4", true},
		{"l4-1", true},
		{"h100", true},
		{"h100-16", true},
		{"h200-4", true},
		{"a100-4", true},
		{"b200", true},
		{"b200-16", true},
		{"gb200", true},
		{"gb200-8", true},
		{"rtx", true},
		{"rtx-6000-1/4", true},
		{"g4-standard-12", true},
		{"g2-standard-4", true},
		{"a2-custom-1g", true},
		{"a3-highgpu-8g", true},
		{"a3-edgegpu-8g", true},
		{"a4-ultragpu-8g", true},
		{"a4x-maxgpu-4g", true},
		{"a5-highgpu-8g", true},
		{"a5x-highgpu-4g-metal", true},
		{"nvidia-l4", true},
		{"nvidia-tesla-t4", true},
		{"nvidia-tesla-v100", true},
		{"nvidia-rtx-pro-6000", true},
		{"NVIDIA-H100-80GB", true},
	} {
		if got := IsKnownAccelerator(tc.in); got != tc.want {
			t.Errorf("IsKnownAccelerator(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestTwistedTopologySupport_Valid(t *testing.T) {
	validTwisted := []struct {
		topology  string
		wantBase  string
		wantNodes int
	}{
		{"4x4x8_twisted", "4x4x8", 32},
		{"4x8x8_twisted", "4x8x8", 64},
		{"8x8x16_twisted", "8x8x16", 256},
		{"8x16x16_twisted", "8x16x16", 512},
		{"12x12x24_twisted", "12x12x24", 864},
		{"12x24x24_twisted", "12x24x24", 1728},
		{"16x16x32_twisted", "16x16x32", 2048},
		{"4X4X8_TWISTED", "4x4x8", 32},
		{" 4X8X8_Twisted ", "4x8x8", 64},
	}

	for _, tc := range validTwisted {
		t.Run("valid_"+strings.TrimSpace(tc.topology), func(t *testing.T) {
			base, isTwisted := StripTwistedTopology(tc.topology)
			if !isTwisted || base != tc.wantBase {
				t.Fatalf("StripTwistedTopology(%q) = (%q, %v), want (%q, true)", tc.topology, base, isTwisted, tc.wantBase)
			}
			if err := ValidateHardwareRequest("tpu7x-standard-4t", tc.topology); err != nil {
				t.Fatalf("ValidateHardwareRequest(%q) unexpected error: %v", tc.topology, err)
			}
			if err := Validate3DTopology(tc.topology, "tpu7x-standard-4t", true); err != nil {
				t.Fatalf("Validate3DTopology(%q, dynamic=true) unexpected error: %v", tc.topology, err)
			}
			nodes, err := CalculateAcceleratorNodes("tpu7x-standard-4t", tc.topology, 0)
			if err != nil {
				t.Fatalf("CalculateAcceleratorNodes(%q) unexpected error: %v", tc.topology, err)
			}
			if nodes != tc.wantNodes {
				t.Errorf("CalculateAcceleratorNodes(%q) = %d, want %d", tc.topology, nodes, tc.wantNodes)
			}
		})
	}
}

func TestTwistedTopologySupport_MixedCaseUntwisted(t *testing.T) {
	if base, isTwisted := StripTwistedTopology(" 4X4X8 "); isTwisted || base != "4x4x8" {
		t.Fatalf("StripTwistedTopology(\" 4X4X8 \") = (%q, %v), want (\"4x4x8\", false)", base, isTwisted)
	}
	if err := ValidateHardwareRequest("tpu7x-standard-4t", "4X4X8"); err != nil {
		t.Fatalf("ValidateHardwareRequest(tpu7x, 4X4X8) unexpected error: %v", err)
	}
	if err := Validate3DTopology("4X4X8", "tpu7x-standard-4t", true); err != nil {
		t.Fatalf("Validate3DTopology(4X4X8, dynamic=true) unexpected error: %v", err)
	}
	if err := ValidateHardwareRequest("ct6e-standard-4t", "2X4"); err != nil {
		t.Fatalf("ValidateHardwareRequest(ct6e, 2X4) unexpected error: %v", err)
	}
}

func TestTwistedTopologySupport_Invalid(t *testing.T) {
	invalidCases := []struct {
		name        string
		machineType string
		topology    string
	}{
		{"symmetric_cube_4x4x4", "tpu7x-standard-4t", "4x4x4_twisted"},
		{"symmetric_8x8x8", "tpu7x-standard-4t", "8x8x8_twisted"},
		{"subslice_2x2x4", "tpu7x-standard-4t", "2x2x4_twisted"},
		{"subslice_2x4x4", "tpu7x-standard-4t", "2x4x4_twisted"},
		{"non_twistable_4x4x16", "tpu7x-standard-4t", "4x4x16_twisted"},
		{"exceeds_144_cubes", "tpu7x-standard-4t", "20x20x40_twisted"},
		{"wrong_3d_family_v5p", "ct5p-hightpu-4t", "4x4x8_twisted"},
		{"wrong_2d_family_v6e", "ct6e-standard-4t", "4x8_twisted"},
		{"single_chip_tpu7x_1t", "tpu7x-standard-1t", "4x4x8_twisted"},
	}

	for _, tc := range invalidCases {
		t.Run("invalid_"+tc.name, func(t *testing.T) {
			if err := ValidateHardwareRequest(tc.machineType, tc.topology); err == nil {
				t.Errorf("ValidateHardwareRequest(%q, %q) expected error, got nil", tc.machineType, tc.topology)
			}
			if err := Validate3DTopology(tc.topology, tc.machineType, true); err == nil {
				t.Errorf("Validate3DTopology(%q, %q, dynamic=true) expected error, got nil", tc.topology, tc.machineType)
			}
			if err := Validate3DTopology(tc.topology, tc.machineType, false); err == nil {
				t.Errorf("Validate3DTopology(%q, %q, dynamic=false) expected error, got nil", tc.topology, tc.machineType)
			}
			if _, err := CalculateAcceleratorNodes(tc.machineType, tc.topology, 0); err == nil {
				t.Errorf("CalculateAcceleratorNodes(%q, %q) expected error, got nil", tc.machineType, tc.topology)
			}
		})
	}
	if _, err := CalculateAcceleratorNodes("tpu7x-standard-4t", "4x4x8_twisted", 1); err == nil {
		t.Errorf("CalculateAcceleratorNodes with explicit non-4 acceleratorsPerVM expected error, got nil")
	}
}

func TestExpandHardwareSettings_RejectsTwistedOnDeploy(t *testing.T) {
	wpMod := Module{
		ID: "tpu-workload-policy",
		Settings: Dict{}.With("workload_policy", cty.ObjectVal(map[string]cty.Value{
			"accelerator_topology": cty.StringVal("4x4x8_twisted"),
		})),
	}

	tests := []struct {
		name         string
		bp           Blueprint
		mod          *Module
		wantContains string
		wantAbsent   string
	}{
		{
			name: "direct_tpu_topology",
			mod: &Module{
				ID: "tpu-pool",
				Settings: Dict{}.
					With("machine_type", cty.StringVal("tpu7x-standard-4t")).
					With("tpu_topology", cty.StringVal("4x4x8_twisted")).
					With("static_node_count", cty.NumberIntVal(32)),
			},
			wantContains: "gcluster job submit --topology=4x4x8_twisted",
		},
		{
			name: "placement_policy_tpu_topology",
			mod: &Module{
				ID: "tpu-pool",
				Settings: Dict{}.
					With("machine_type", cty.StringVal("tpu7x-standard-4t")).
					With("placement_policy", cty.ObjectVal(map[string]cty.Value{
						"tpu_topology": cty.StringVal("4x4x8_twisted"),
					})),
			},
			wantContains: "cannot be configured on cluster module",
		},
		{
			name: "workload_policy_via_use",
			bp:   Blueprint{Groups: []Group{{Modules: []Module{wpMod}}}},
			mod: &Module{
				ID:       "tpu-pool",
				Use:      []ModuleID{"tpu-workload-policy"},
				Settings: Dict{}.With("machine_type", cty.StringVal("tpu7x-standard-4t")),
			},
			wantContains: "cannot be configured on cluster module",
		},
		{
			name: "workload_policy_direct_on_module",
			mod: &Module{
				ID: "tpu-resource-policy",
				Settings: Dict{}.With("workload_policy", cty.ObjectVal(map[string]cty.Value{
					"accelerator_topology": cty.StringVal("4x4x8_twisted"),
				})),
			},
			wantContains: "cannot be configured on module",
			wantAbsent:   "gcluster job submit",
		},
		{
			name: "placement_policy_with_sibling_module_ref",
			mod: &Module{
				ID: "tpu-pool",
				Settings: Dict{}.
					With("machine_type", cty.StringVal("tpu7x-standard-4t")).
					With("placement_policy", cty.ObjectVal(map[string]cty.Value{
						"name":         ModuleRef("rp", "name").AsValue(),
						"tpu_topology": cty.StringVal("4x4x8_twisted"),
					})),
			},
			wantContains: "cannot be configured on cluster module",
		},
		{
			name: "workload_policy_with_global_ref",
			bp: Blueprint{
				Vars: Dict{}.With("twisted_topo", cty.StringVal("4x4x8_twisted")),
			},
			mod: &Module{
				ID: "tpu-pool",
				Settings: Dict{}.
					With("machine_type", cty.StringVal("tpu7x-standard-4t")).
					With("workload_policy", cty.ObjectVal(map[string]cty.Value{
						"name":                 ModuleRef("rp", "name").AsValue(),
						"accelerator_topology": GlobalRef("twisted_topo").AsValue(),
					})),
			},
			wantContains: "cannot be configured on cluster module",
		},
		{
			name: "untwisted_tpu_topology_does_not_mask_twisted_placement_policy",
			mod: &Module{
				ID: "tpu-pool",
				Settings: Dict{}.
					With("machine_type", cty.StringVal("tpu7x-standard-4t")).
					With("tpu_topology", cty.StringVal("4x4x4")).
					With("placement_policy", cty.ObjectVal(map[string]cty.Value{
						"tpu_topology": cty.StringVal("4x4x8_twisted"),
					})),
			},
			wantContains: "cannot be configured on cluster module",
		},
		{
			name: "slurm_accelerator_topology_direct",
			mod: &Module{
				ID: "tpu-nodeset",
				Settings: Dict{}.
					With("machine_type", cty.StringVal("tpu7x-standard-4t")).
					With("accelerator_topology", cty.StringVal("4x4x8_twisted")),
			},
			wantContains: "require GKE TPU 7x dynamic slicing",
			wantAbsent:   "gcluster job submit",
		},
		{
			name: "single_chip_tpu7x_1t_returns_4chip_error",
			mod: &Module{
				ID: "tpu-pool",
				Settings: Dict{}.
					With("machine_type", cty.StringVal("tpu7x-standard-1t")).
					With("tpu_topology", cty.StringVal("4x4x8_twisted")),
			},
			wantContains: "TPU 7x 4-chip machine types",
			wantAbsent:   "gcluster job submit",
		},
		{
			name: "invalid_shape_returns_validation_error_not_broken_cli_hint",
			mod: &Module{
				ID: "tpu-pool",
				Settings: Dict{}.
					With("machine_type", cty.StringVal("tpu7x-standard-4t")).
					With("tpu_topology", cty.StringVal("4x4x4_twisted")),
			},
			wantContains: "not a supported twisted torus shape",
			wantAbsent:   "gcluster job submit",
		},
		{
			name: "wrong_machine_type_returns_tpu7x_only_error",
			mod: &Module{
				ID: "v6e-pool",
				Settings: Dict{}.
					With("machine_type", cty.StringVal("ct6e-standard-4t")).
					With("tpu_topology", cty.StringVal("4x8_twisted")),
			},
			wantContains: "only supported on TPU 7x",
			wantAbsent:   "gcluster job submit",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := expandHardwareSettings(tc.bp, tc.mod)
			if err == nil || !strings.Contains(err.Error(), tc.wantContains) {
				t.Fatalf("expandHardwareSettings() err = %v, want substring %q", err, tc.wantContains)
			}
			if tc.wantAbsent != "" && strings.Contains(err.Error(), tc.wantAbsent) {
				t.Errorf("expandHardwareSettings() err unexpectedly contains %q: %v", tc.wantAbsent, err)
			}
		})
	}
}

func TestExpandHardwareSettings_UntwistedSlurmAcceleratorTopologyNoStaticNodeCount(t *testing.T) {
	untwistedMod := &Module{
		ID: "tpu-nodeset",
		Settings: Dict{}.
			With("machine_type", cty.StringVal("tpu7x-standard-4t")).
			With("accelerator_topology", cty.StringVal("2x4x4")),
	}
	if err := expandHardwareSettings(Blueprint{}, untwistedMod); err != nil {
		t.Fatalf("unexpected error for untwisted Slurm accelerator_topology: %v", err)
	}
	if untwistedMod.Settings.Has("static_node_count") {
		t.Errorf("expandHardwareSettings should not inject static_node_count for accelerator_topology-only modules")
	}
}

func TestExpandHardwareSettings_TypedNullPoliciesDoNotPanic(t *testing.T) {
	nullPP := cty.NullVal(cty.Object(map[string]cty.Type{"tpu_topology": cty.String}))
	nullWP := cty.NullVal(cty.Object(map[string]cty.Type{"accelerator_topology": cty.String}))
	mod := &Module{
		ID: "tpu-pool",
		Settings: Dict{}.
			With("machine_type", cty.StringVal("tpu7x-standard-4t")).
			With("placement_policy", nullPP).
			With("workload_policy", nullWP),
	}
	if err := expandHardwareSettings(Blueprint{}, mod); err != nil {
		t.Fatalf("expandHardwareSettings() with typed-null policies returned error: %v", err)
	}
	if topo, ok := ExtractTopology(Blueprint{}, mod); ok || topo != "" {
		t.Errorf("ExtractTopology() with typed-null policies = (%q, %v), want (\"\", false)", topo, ok)
	}
}

func TestAllJSONShorthandsResolve(t *testing.T) {
	t.Parallel()
	var raw struct {
		AcceleratorShorthandMap map[string]string `json:"accelerator_shorthand_map"`
	}
	if err := json.Unmarshal(machineMappingsJSON, &raw); err != nil {
		t.Fatalf("failed to unmarshal embedded machine_mappings.json: %v", err)
	}
	if len(raw.AcceleratorShorthandMap) == 0 {
		t.Fatal("expected non-empty accelerator_shorthand_map in machine_mappings.json")
	}
	shorthands := GetMachineMappings().AcceleratorShorthandMap
	if len(shorthands) != len(raw.AcceleratorShorthandMap) {
		t.Fatalf("len(GetMachineMappings().AcceleratorShorthandMap) = %d, want %d (matching machine_mappings.json)",
			len(shorthands), len(raw.AcceleratorShorthandMap))
	}

	for shorthand, wantMachineType := range raw.AcceleratorShorthandMap {
		t.Run(shorthand, func(t *testing.T) {
			if shorthand == "" || shorthand != strings.ToLower(strings.TrimSpace(shorthand)) {
				t.Errorf("JSON shorthand key %q must be non-empty, trimmed, and lowercase", shorthand)
			}
			if wantMachineType == "" || wantMachineType != strings.ToLower(strings.TrimSpace(wantMachineType)) {
				t.Errorf("JSON machine type %q for shorthand %q must be non-empty, trimmed, and lowercase", wantMachineType, shorthand)
			}
			if got := ResolveMachineType(shorthand); got != wantMachineType {
				t.Errorf("ResolveMachineType(%q) = %q, want %q", shorthand, got, wantMachineType)
			}
			if got := ResolveMachineType(strings.ToUpper(shorthand)); got != wantMachineType {
				t.Errorf("ResolveMachineType(%q) = %q, want %q", strings.ToUpper(shorthand), got, wantMachineType)
			}
			if got := shorthands[shorthand]; got != wantMachineType {
				t.Errorf("GetMachineMappings().AcceleratorShorthandMap[%q] = %q, want %q", shorthand, got, wantMachineType)
			}
			if !IsKnownAccelerator(shorthand) {
				t.Errorf("IsKnownAccelerator(%q) = false, want true", shorthand)
			}
		})
	}
}
