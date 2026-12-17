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

package hardware

import (
	"encoding/json"
	"strings"
	"testing"
)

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

func TestCalculateAcceleratorNodesAndValidation(t *testing.T) {
	t.Parallel()
	if got, err := CalculateAcceleratorNodes("ct6e-standard-4t", "2x4", 0); err != nil || got != 2 {
		t.Fatalf("CalculateAcceleratorNodes(ct6e-standard-4t, 2x4) = (%d, %v), want (2, nil)", got, err)
	}
	if got, err := CalculateAcceleratorNodes("tpu7x-standard-4t", "4x4x8_twisted", 0); err != nil || got != 32 {
		t.Fatalf("CalculateAcceleratorNodes(tpu7x, 4x4x8_twisted) = (%d, %v), want (32, nil)", got, err)
	}
	if err := ValidateHardwareRequest("ct6e-standard-4t", "2x4"); err != nil {
		t.Fatalf("ValidateHardwareRequest(ct6e, 2x4) err = %v", err)
	}
	if err := ValidateHardwareRequest("ct6e-standard-4t", "2x2x2"); err == nil {
		t.Errorf("ValidateHardwareRequest(ct6e, 2x2x2) = nil, want 2D dimension error")
	}
}

func TestHardwareTopologyAndClassification(t *testing.T) {
	t.Parallel()
	if topo, err := ResolveTopologyForChips("v6e-8", "ct6e-standard-4t"); err != nil || topo != "2x4" {
		t.Errorf("ResolveTopologyForChips(v6e-8) = (%q, %v), want (2x4, nil)", topo, err)
	}
	if topo, ok := DefaultTopologyForChips("tpu7x-standard-4t", 1); !ok || topo != "1x1x1" {
		t.Errorf("DefaultTopologyForChips(tpu7x, 1) = (%q, %v), want (1x1x1, true)", topo, ok)
	}
	if !IsTPU("v6e-8") || IsTPU("n2-standard-8") {
		t.Errorf("unexpected IsTPU classification")
	}
	if !IsKnownAccelerator("a3-highgpu-8g") || IsKnownAccelerator("n2-standard-8") {
		t.Errorf("unexpected IsKnownAccelerator classification")
	}
}

func TestMatchesTPUFamily(t *testing.T) {
	t.Parallel()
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
