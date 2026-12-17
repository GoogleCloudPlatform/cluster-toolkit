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
		{"v5litepod-8 matches 2D", "v5litepod-8", valid2DTPUFamilies, true},
		{"v5litepod-16 matches 2D", "v5litepod-16", valid2DTPUFamilies, true},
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

func TestMachineMappingsJSONAndShorthandCandidates(t *testing.T) {
	t.Parallel()
	if raw := MachineMappingsJSON(); !strings.Contains(raw, "accelerator_shorthand_map") {
		t.Errorf("MachineMappingsJSON() missing accelerator_shorthand_map")
	}
	candidates := GetCandidatesForShorthand("v6e-")
	if len(candidates) == 0 {
		t.Fatalf("GetCandidatesForShorthand(v6e-) returned empty")
	}
	if got := AcceleratorsPerVM("ct5lp-hightpu"); got != 8 {
		t.Errorf("AcceleratorsPerVM(ct5lp-hightpu) = %d, want 8", got)
	}
	if got := AcceleratorsPerVM("unknown-mt"); got != defaultAcceleratorsPerVM {
		t.Errorf("AcceleratorsPerVM(unknown-mt) = %d, want %d", got, defaultAcceleratorsPerVM)
	}
	if _, err := ValidateTPU7xTwistedTopology("4x4x8_twisted", "ct6e-standard-4t"); err == nil {
		t.Errorf("expected error for twisted topology on non-tpu7x")
	}
	if err := ValidateTPU7xTwistedBaseShape("2x2x2_twisted", "2x2x2"); err == nil {
		t.Errorf("expected error for unsupported twisted base shape")
	}
}

func TestResolveAndDefaultTopologyForChips(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		compute, machine, want string
		wantErr                bool
	}{
		{"v6e-8", "ct6e-standard-4t", "2x4", false},
		{"v4-16", "ct4p-hightpu-4t", "2x2x2", false},
		{"v5p-128", "ct5p-hightpu-4t", "4x4x4", false},
		{"v6e", "ct6e-standard-4t", "", true},
		{"tpu7x-8", "tpu7x-standard-4t", "", true},
		{"v6e-2x4", "ct6e-standard-4t", "", true},
		{"v6e-bad", "ct6e-standard-4t", "", true},
		{"v4-7", "ct4p-hightpu-4t", "", true},
		{"v6e-6", "ct6e-standard-4t", "", true},
		{"v5p-6", "ct5p-hightpu-4t", "", true},
		{"v6e-512", "ct6e-standard-4t", "", true},
	} {
		got, err := ResolveTopologyForChips(tc.compute, tc.machine)
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Errorf("ResolveTopologyForChips(%q, %q) = (%q, %v), want (%q, err=%v)", tc.compute, tc.machine, got, err, tc.want, tc.wantErr)
		}
	}
	if got, ok := DefaultTopologyForChips("ct6e-standard-4t", 8); !ok || got != "2x4" {
		t.Errorf("DefaultTopologyForChips(ct6e, 8) = (%q, %v), want (2x4, true)", got, ok)
	}
	if got, ok := DefaultTopologyForChips("ct5p-hightpu-4t", 16); !ok || got != "2x2x4" {
		t.Errorf("DefaultTopologyForChips(ct5p, 16) = (%q, %v), want (2x2x4, true)", got, ok)
	}
	if _, ok := DefaultTopologyForChips("", 0); ok {
		t.Errorf("DefaultTopologyForChips(empty, 0) = true, want false")
	}
	if _, ok := DefaultTopologyForChips("n2-standard-8", 4); ok {
		t.Errorf("DefaultTopologyForChips(n2, 4) = true, want false")
	}
}

func TestValidate3DTopologyAndHardwareRequests(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		topo    string
		mt      string
		dyn     bool
		wantErr bool
	}{
		{"common_3d", "2x2x2", "ct5p-hightpu-4t", false, false},
		{"superslice_3d", "4x4x8", "tpu7x-standard-4t", true, false},
		{"subslice_dyn", "2x2x1", "tpu7x-standard-4t", true, false},
		{"twisted_superslice", "4x4x8_twisted", "tpu7x-standard-4t", true, false},
		{"bad_dyn_shape", "2x4x8", "tpu7x-standard-4t", true, true},
		{"bad_static_shape", "3x4x4", "ct5p-hightpu-4t", false, true},
		{"exceeds_max_cubes", "32x32x32", "ct4p-hightpu-4t", false, true},
		{"decreasing_dims", "8x4x4", "ct5p-hightpu-4t", false, true},
		{"unknown_3d_family", "4x4x4", "unknown-tpu", true, true},
		{"wrong_dim_count", "4x4", "ct5p-hightpu-4t", true, true},
	} {
		err := Validate3DTopology(tc.topo, tc.mt, tc.dyn)
		if (err != nil) != tc.wantErr {
			t.Errorf("%s: Validate3DTopology(%q, %q, %v) err = %v, wantErr=%v", tc.name, tc.topo, tc.mt, tc.dyn, err, tc.wantErr)
		}
	}
	for _, tc := range []struct {
		mt, topo string
		wantErr  bool
	}{
		{"n2-standard-8", "", false},
		{"ct5p-hightpu-4t", "2x2x2", false},
		{"ct6e-standard-4t", "bad", true},
		{"ct6e-standard-4t", "3x3", true},
		{"ct5p-hightpu-4t", "2x2", true},
		{"tpu-custom-unknown", "2x2x2", true},
	} {
		err := ValidateHardwareRequest(tc.mt, tc.topo)
		if (err != nil) != tc.wantErr {
			t.Errorf("ValidateHardwareRequest(%q, %q) err = %v, wantErr=%v", tc.mt, tc.topo, err, tc.wantErr)
		}
	}
}

func TestContainmentTorusAndAcceleratorErrors(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		req, con string
		want     bool
		wantErr  bool
	}{
		{"2x2", "4x4", true, false},
		{"4x8", "4x4", false, false},
		{"2x2", "2x2x2", false, false},
		{"ax2", "4x4", false, true},
		{"2x2", "4xb", false, true},
	} {
		got, err := CheckTopologyContainment(tc.req, tc.con, "ct6e")
		if got != tc.want || (err != nil) != tc.wantErr {
			t.Errorf("CheckTopologyContainment(%q, %q) = (%v, %v), want (%v, err=%v)", tc.req, tc.con, got, err, tc.want, tc.wantErr)
		}
	}
	if !Is3DTorusTPU("ct5p-hightpu-4t") || Is3DTorusTPU("tpu7x-standard-4t") || Is3DTorusTPU("ct6e-standard-4t") {
		t.Errorf("unexpected Is3DTorusTPU results")
	}
	if _, err := CalculateAcceleratorNodes("ct6e-standard-4t", "bad", 0); err == nil {
		t.Errorf("expected invalid format error")
	}
	if _, err := CalculateAcceleratorNodes("ct6e-standard-4t", "1x1", 4); err == nil {
		t.Errorf("expected non-divisible topology error")
	}
	if _, err := CalculateAcceleratorNodes("tpu7x-standard-4t", "4x4x8_twisted", 8); err == nil {
		t.Errorf("expected twisted 4-chip error")
	}
	if !IsKnownAccelerator("ironwood") || !IsKnownAccelerator("a5-highgpu-8g") || IsKnownAccelerator("") {
		t.Errorf("unexpected IsKnownAccelerator edge results")
	}
}
