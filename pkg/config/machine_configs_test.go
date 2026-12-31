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

package config

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"hpc-toolkit/pkg/sourcereader"

	"github.com/zclconf/go-cty/cty"
	compute "google.golang.org/api/compute/v1"
	"google.golang.org/api/googleapi"
)

func TestParseTPUCount(t *testing.T) {
	tests := []struct {
		machineType string
		want        int
	}{
		{"n1-standard-1", 0},
		{"ct5p-hbm-2t", 2},
		{"tpu-v4-podslice", 0},
		{"ct4p-hbm-4t", 4},
		{"", 0},
		{"invalid-t", 0},
	}

	for _, tt := range tests {
		t.Run(tt.machineType, func(t *testing.T) {
			if got := ParseTPUCount(tt.machineType); got != tt.want {
				t.Errorf("parseTPUCount(%q) = %v, want %v", tt.machineType, got, tt.want)
			}
		})
	}
}

func TestExtractStringSetting(t *testing.T) {
	bp := Blueprint{}
	m := Module{
		Settings: NewDict(map[string]cty.Value{
			"test_key": cty.StringVal("test_value"),
		}),
	}

	if got := extractStringSetting(&m, bp, "test_key"); got != "test_value" {
		t.Errorf("extractStringSetting() = %v, want %v", got, "test_value")
	}

	if got := extractStringSetting(&m, bp, "non_existent"); got != "" {
		t.Errorf("extractStringSetting() = %v, want %v", got, "")
	}
}

func TestExtractZone(t *testing.T) {
	// Case 1: Zone in module settings
	bp := Blueprint{}
	m1 := Module{
		Settings: NewDict(map[string]cty.Value{
			"zone": cty.StringVal("us-central1-a"),
		}),
	}
	if got := extractZone(&m1, bp); got != "us-central1-a" {
		t.Errorf("extractZone (module setting) = %v, want %v", got, "us-central1-a")
	}

	// Case 2: Zone in bp vars
	bp2 := Blueprint{
		Vars: NewDict(map[string]cty.Value{
			"zone": cty.StringVal("us-central1-b"),
		}),
	}
	m2 := Module{}
	if got := extractZone(&m2, bp2); got != "us-central1-b" {
		t.Errorf("extractZone (bp var) = %v, want %v", got, "us-central1-b")
	}

	// Case 3: Zones (list) in bp vars
	bp3 := Blueprint{
		Vars: NewDict(map[string]cty.Value{
			"zones": cty.ListVal([]cty.Value{cty.StringVal("us-central1-c")}),
		}),
	}
	m3 := Module{}
	if got := extractZone(&m3, bp3); got != "us-central1-c" {
		t.Errorf("extractZone (bp vars list) = %v, want %v", got, "us-central1-c")
	}
}

func TestExtractProject(t *testing.T) {
	bp := Blueprint{}
	m1 := Module{
		Settings: NewDict(map[string]cty.Value{
			"project_id": cty.StringVal("my-project"),
		}),
	}
	if got := extractProject(&m1, bp); got != "my-project" {
		t.Errorf("extractProject (module setting) = %v, want %v", got, "my-project")
	}

	bp2 := Blueprint{
		Vars: NewDict(map[string]cty.Value{
			"project_id": cty.StringVal("my-project-bp"),
		}),
	}
	m2 := Module{}
	if got := extractProject(&m2, bp2); got != "my-project-bp" {
		t.Errorf("extractProject (bp var) = %v, want %v", got, "my-project-bp")
	}
}

func TestBuildOutputConfigStruct_CPU(t *testing.T) {
	mt1 := &compute.MachineType{GuestCpus: 4}
	out1 := buildOutputConfigStruct("n1-standard-4", mt1)
	if out1.CPUs["n1-standard-4"].Count != 4 {
		t.Errorf("expected 4 CPUs, got %v", out1.CPUs["n1-standard-4"].Count)
	}
}

func TestBuildOutputConfigStruct_GPU(t *testing.T) {
	mt2 := &compute.MachineType{
		GuestCpus: 8,
		Accelerators: []*compute.MachineTypeAccelerators{
			{GuestAcceleratorCount: 2, GuestAcceleratorType: "nvidia-tesla-t4"},
		},
	}
	out2 := buildOutputConfigStruct("n1-standard-8", mt2)
	if out2.GPUs["n1-standard-8"].Count != 2 || out2.GPUs["n1-standard-8"].Type != "nvidia-tesla-t4" {
		t.Errorf("expected 2 nvidia-tesla-t4 GPUs, got %+v", out2.GPUs["n1-standard-8"])
	}
}

func TestBuildOutputConfigStruct_TPU(t *testing.T) {
	mt3 := &compute.MachineType{
		GuestCpus: 8,
		Accelerators: []*compute.MachineTypeAccelerators{
			{GuestAcceleratorCount: 4, GuestAcceleratorType: "tpu-v4"},
		},
	}
	out3 := buildOutputConfigStruct("tpu-v4-8", mt3)
	if out3.TPUs["tpu-v4-8"].Count != 4 {
		t.Errorf("expected 4 TPUs, got %v", out3.TPUs["tpu-v4-8"].Count)
	}
}

func TestBuildOutputConfigStruct_TPUFallback(t *testing.T) {
	mt4 := &compute.MachineType{GuestCpus: 4}
	out4 := buildOutputConfigStruct("ct5p-hbm-2t", mt4)
	if out4.TPUs["ct5p-hbm-2t"].Count != 2 {
		t.Errorf("expected 2 TPUs from ct5p-hbm-2t fallback, got %v", out4.TPUs["ct5p-hbm-2t"].Count)
	}
}

func TestGetMachineConfigJSON(t *testing.T) {
	// Test mock data path
	t.Setenv("GHPC_MOCK_MACHINE_CONFIG", `{"mocked": true}`)

	bp := Blueprint{}
	m := Module{}

	got, err := getMachineConfigJSON(&m, bp)
	if err != nil {
		t.Fatalf("getMachineConfigJSON failed: %v", err)
	}
	if got != `{"mocked": true}` {
		t.Errorf("expected mocked data, got %v", got)
	}
}

func TestGetMachineConfigJSON_EmptyParams(t *testing.T) {
	t.Setenv("GHPC_MOCK_MACHINE_CONFIG", "")
	bp := Blueprint{}
	m := Module{}

	got, err := getMachineConfigJSON(&m, bp)
	if err != nil {
		t.Fatalf("getMachineConfigJSON failed: %v", err)
	}

	var out OutputConfig
	if err := json.Unmarshal([]byte(got), &out); err != nil {
		t.Fatalf("failed to unmarshal output: %v", err)
	}
	if len(out.CPUs) != 0 || len(out.GPUs) != 0 || len(out.TPUs) != 0 {
		t.Errorf("expected empty config, got %+v", out)
	}
}

func TestIsDisabledNodePool(t *testing.T) {
	zero, one := cty.NumberIntVal(0), cty.NumberIntVal(1)
	for name, tc := range map[string]struct {
		settings map[string]cty.Value
		want     bool
	}{
		"both zero":         {map[string]cty.Value{"num_node_pools": zero, "num_slices": zero}, true},
		"one node pool":     {map[string]cty.Value{"num_node_pools": one, "num_slices": zero}, false},
		"one slice":         {map[string]cty.Value{"num_node_pools": zero, "num_slices": one}, false},
		"num_slices unset":  {map[string]cty.Value{"num_node_pools": zero}, false}, // Defaults to 1.
		"num_slices null":   {map[string]cty.Value{"num_node_pools": zero, "num_slices": cty.NullVal(cty.Number)}, false},
		"unknown count":     {map[string]cty.Value{"num_node_pools": cty.UnknownVal(cty.Number), "num_slices": zero}, false},
		"not a node pool":   {map[string]cty.Value{"machine_type": cty.StringVal("n2-standard-2")}, false},
		"non-numeric count": {map[string]cty.Value{"num_node_pools": cty.StringVal("none"), "num_slices": zero}, false},
	} {
		t.Run(name, func(t *testing.T) {
			m := Module{Settings: NewDict(tc.settings)}
			if got := IsDisabledNodePool(Blueprint{}, &m); got != tc.want {
				t.Errorf("IsDisabledNodePool = %v, want %v", got, tc.want)
			}
		})
	}
}

// Expansion looks up machine types before the validators run, so it must skip disabled pools too.
func TestExpandSkipsDisabledNodePools(t *testing.T) {
	origLookup, origFS := getMachineType, sourcereader.ModuleFS
	t.Cleanup(func() { getMachineType, sourcereader.ModuleFS = origLookup, origFS })
	sourcereader.ModuleFS = os.DirFS("../..").(sourcereader.BaseFS)
	t.Setenv("GHPC_MOCK_MACHINE_CONFIG", "")

	for name, enabled := range map[string]bool{"disabled": false, "enabled": true} {
		t.Run(name, func(t *testing.T) {
			var tpuChecked atomic.Bool
			getMachineType = func(_, _, mt string) (*compute.MachineType, error) {
				if strings.HasPrefix(mt, "n4-") {
					return nil, fmt.Errorf("%s is not available", mt)
				}
				if mt == "tpu7x-standard-4t" {
					tpuChecked.Store(true)
				}
				return &compute.MachineType{Name: mt, GuestCpus: 8, MemoryMb: 1024}, nil
			}
			bp, _, err := NewBlueprint("../../examples/gke-rl-tpu/gke-rl-tpu.yaml")
			if err != nil {
				t.Fatal(err)
			}
			for k, v := range map[string]string{
				"project_id": "p", "region": "us-west4", "zone": "us-west4-a", "authorized_cidr": "10.0.0.0/32",
				"pathways_cpu_node_pool_machine_type": "n2-highmem-80",
			} {
				bp.Vars = bp.Vars.With(k, cty.StringVal(v))
			}
			bp.Vars = bp.Vars.With("enable_agent_sandbox", cty.BoolVal(enabled))

			err = bp.Expand()
			if !enabled && (err != nil || !tpuChecked.Load()) {
				t.Errorf("err = %v, TPU machine type looked up = %v, want nil and true", err, tpuChecked.Load())
			}
			if enabled && (err == nil || !strings.Contains(err.Error(), "n4-")) {
				t.Errorf("want an error for the N4 machine types, got %v", err)
			}
		})
	}
}

func TestExtractFallbackMachineTypes(t *testing.T) {
	sel := func(attrs map[string]cty.Value) cty.Value { return cty.ObjectVal(attrs) }
	policy := func(sels ...cty.Value) cty.Value {
		return cty.ObjectVal(map[string]cty.Value{"instance_selections": cty.TupleVal(sels)})
	}

	tests := []struct {
		name     string
		settings map[string]cty.Value
		want     []string
	}{
		{"setting absent", map[string]cty.Value{}, nil},
		{"policy null", map[string]cty.Value{"instance_flexibility_policy": cty.NullVal(cty.DynamicPseudoType)}, nil},
		{"policy not an object", map[string]cty.Value{"instance_flexibility_policy": cty.StringVal("n2-standard-8")}, nil},
		{"selections missing", map[string]cty.Value{"instance_flexibility_policy": cty.EmptyObjectVal}, nil},
		{
			"tuple, list and set machine_types across selections",
			map[string]cty.Value{"instance_flexibility_policy": policy(
				sel(map[string]cty.Value{"rank": cty.NumberIntVal(1), "machine_types": cty.TupleVal([]cty.Value{cty.StringVal("n2d-standard-16")})}),
				sel(map[string]cty.Value{"machine_types": cty.ListVal([]cty.Value{cty.StringVal("c3-standard-22")})}),
				sel(map[string]cty.Value{"machine_types": cty.SetVal([]cty.Value{cty.StringVal("n2-standard-32")})}),
			)},
			[]string{"n2d-standard-16", "c3-standard-22", "n2-standard-32"},
		},
		{
			"selection without machine_types and non-string / unknown elements are skipped",
			map[string]cty.Value{"instance_flexibility_policy": policy(
				sel(map[string]cty.Value{"name": cty.StringVal("no-types")}),
				sel(map[string]cty.Value{"machine_types": cty.TupleVal([]cty.Value{
					cty.NumberIntVal(1), cty.UnknownVal(cty.String), cty.StringVal("n2d-standard-8"),
				})}),
				sel(map[string]cty.Value{"machine_types": cty.StringVal("not-a-collection")}),
			)},
			[]string{"n2d-standard-8"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := Module{Settings: NewDict(tt.settings)}
			got := extractFallbackMachineTypes(&m, Blueprint{})
			if len(got) != len(tt.want) {
				t.Fatalf("extractFallbackMachineTypes() = %v, want %v", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Errorf("extractFallbackMachineTypes()[%d] = %q, want %q", i, got[i], tt.want[i])
				}
			}
		})
	}
}

func TestAddMachineTypeToOutputConfig_MergesFallback(t *testing.T) {
	out := buildOutputConfigStruct("g2-standard-24", &compute.MachineType{
		GuestCpus: 24, MemoryMb: 98304,
		Accelerators: []*compute.MachineTypeAccelerators{{GuestAcceleratorCount: 2, GuestAcceleratorType: "nvidia-l4"}},
	})
	addMachineTypeToOutputConfig(&out, "g2-standard-48", &compute.MachineType{
		GuestCpus: 48, MemoryMb: 196608,
		Accelerators: []*compute.MachineTypeAccelerators{{GuestAcceleratorCount: 4, GuestAcceleratorType: "nvidia-l4"}},
	})

	if out.CPUs["g2-standard-24"].Count != 24 || out.CPUs["g2-standard-48"].Count != 48 {
		t.Errorf("expected CPU entries for primary and fallback, got %+v", out.CPUs)
	}
	if out.GPUs["g2-standard-24"].Count != 2 || out.GPUs["g2-standard-48"].Count != 4 {
		t.Errorf("expected GPU entries for primary and fallback, got %+v", out.GPUs)
	}
}

func TestGetOutputConfig_FallbackLookupErrors(t *testing.T) {
	t.Setenv("GHPC_MOCK_MACHINE_CONFIG", "")
	apiErr := func(code int) error {
		// Mirror GetMachineType, which wraps the API error with %w.
		return fmt.Errorf("failed to get machine type info: %w", &googleapi.Error{Code: code})
	}
	mod := func() Module {
		return Module{Settings: NewDict(map[string]cty.Value{
			"machine_type": cty.StringVal("n2-standard-16"),
			"zone":         cty.StringVal("us-central1-a"),
			"project_id":   cty.StringVal("p"),
			"instance_flexibility_policy": cty.ObjectVal(map[string]cty.Value{
				"instance_selections": cty.TupleVal([]cty.Value{cty.ObjectVal(map[string]cty.Value{
					"machine_types": cty.TupleVal([]cty.Value{cty.StringVal("n2d-standard-16")}),
				})}),
			}),
		})}
	}

	tests := []struct {
		name       string
		fallbackEr error
		wantErr    bool
	}{
		{"fallback not in primary zone (404) is skipped", apiErr(http.StatusNotFound), false},
		{"fallback permission denied (403) fails", apiErr(http.StatusForbidden), true},
		{"fallback rate limited (429) fails", apiErr(http.StatusTooManyRequests), true},
		{"fallback non-API error fails", fmt.Errorf("dial tcp: i/o timeout"), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orig := getMachineType
			t.Cleanup(func() { getMachineType = orig })
			getMachineType = func(_, _, mt string) (*compute.MachineType, error) {
				if mt == "n2-standard-16" {
					return &compute.MachineType{GuestCpus: 16, MemoryMb: 65536}, nil
				}
				return nil, tt.fallbackEr
			}

			m := mod()
			out, err := GetOutputConfig(&m, Blueprint{})
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got config %+v", out)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if _, ok := out.CPUs["n2-standard-16"]; !ok {
				t.Errorf("primary machine type missing from %+v", out.CPUs)
			}
			if _, ok := out.CPUs["n2d-standard-16"]; ok {
				t.Errorf("skipped fallback should not be present in %+v", out.CPUs)
			}
		})
	}

	// Primary machine type 404 must still fail hard.
	orig := getMachineType
	t.Cleanup(func() { getMachineType = orig })
	getMachineType = func(_, _, _ string) (*compute.MachineType, error) { return nil, apiErr(http.StatusNotFound) }
	m := mod()
	if _, err := GetOutputConfig(&m, Blueprint{}); err == nil {
		t.Error("expected primary machine type 404 to fail")
	}
}

func resetComputeServiceForTest(t *testing.T) {
	t.Helper()
	t.Setenv("GHPC_MOCK_MACHINE_CONFIG", "")
	ClearMachineTypeCache()
	computeMu.Lock()
	origNew := newComputeService
	origSvc := computeService
	computeService = nil
	computeMu.Unlock()
	t.Cleanup(func() {
		computeMu.Lock()
		newComputeService = origNew
		computeService = origSvc
		computeMu.Unlock()
		ClearMachineTypeCache()
	})
}

func TestGetMachineType_ConcurrentInitErrorsAndRecovery(t *testing.T) {
	resetComputeServiceForTest(t)

	wantErr := errors.New("adc unavailable")
	var calls atomic.Int32
	newComputeService = func(ctx context.Context) (*compute.Service, error) {
		if _, hasDeadline := ctx.Deadline(); hasDeadline {
			t.Error("expected long-lived context without deadline on compute service init")
		}
		if ctx.Done() != nil {
			t.Error("expected non-cancellable context on compute service init so OAuth2 token refreshes stay live")
		}
		calls.Add(1)
		return nil, wantErr
	}

	const goroutines = 4
	errs := make([]error, goroutines)
	var wg sync.WaitGroup
	for i := range goroutines {
		wg.Go(func() {
			_, errs[i] = GetMachineType("proj", "us-central1-a", fmt.Sprintf("n2-standard-%d", i+2))
		})
	}
	wg.Wait()

	if got := calls.Load(); got != goroutines {
		t.Fatalf("newComputeService calls = %d, want %d (transient init errors must remain retryable)", got, goroutines)
	}
	for i, err := range errs {
		if err == nil || !errors.Is(err, wantErr) || !strings.Contains(err.Error(), "failed to initialize compute service") {
			t.Errorf("call %d err = %v, want wrapped %v", i, err, wantErr)
		}
	}
}

func TestGetMachineType_HandlesNilComputeServiceWithoutError(t *testing.T) {
	resetComputeServiceForTest(t)

	newComputeService = func(context.Context) (*compute.Service, error) {
		return nil, nil
	}
	for attempt := 1; attempt <= 2; attempt++ {
		if _, err := GetMachineType("proj", "us-central1-a", "n2-standard-8"); err == nil || !strings.Contains(err.Error(), "compute service is not initialized") {
			t.Fatalf("attempt %d: GetMachineType() with (nil, nil) service = %v, want not-initialized error", attempt, err)
		}
	}
}

func TestGetMachineType_SynthesizesCustomMachineTypes(t *testing.T) {
	resetComputeServiceForTest(t)
	newComputeService = func(context.Context) (*compute.Service, error) {
		t.Fatal("custom machine type must not call Compute API")
		return nil, nil
	}

	tests := []struct {
		mt      string
		wantCPU int64
		wantMem int64
	}{
		{mt: "custom-6-20480", wantCPU: 6, wantMem: 20480},
		{mt: "n1-custom-4-16384", wantCPU: 4, wantMem: 16384},
		{mt: "e2-custom-4-16384-ext", wantCPU: 4, wantMem: 16384},
		{mt: "N2-Custom-8-32768", wantCPU: 8, wantMem: 32768},
		{mt: "n2d-custom-8-32768", wantCPU: 8, wantMem: 32768},
		{mt: "n4-custom-8-20480", wantCPU: 8, wantMem: 20480},
		{mt: "n4a-custom-8-32768", wantCPU: 8, wantMem: 32768},
		{mt: "n4d-custom-8-32768", wantCPU: 8, wantMem: 32768},
	}
	for _, tc := range tests {
		got, err := GetMachineType("proj", "us-central1-a", tc.mt)
		if err != nil {
			t.Fatalf("GetMachineType(%q) unexpected err = %v", tc.mt, err)
		}
		if got.GuestCpus != tc.wantCPU || got.MemoryMb != tc.wantMem {
			t.Errorf("GetMachineType(%q) = (%d vCPU, %d MiB), want (%d, %d)", tc.mt, got.GuestCpus, got.MemoryMb, tc.wantCPU, tc.wantMem)
		}
	}
}

func TestGetMachineType_DoesNotSynthesizeGPUOrUnknownCustomTypes(t *testing.T) {
	resetComputeServiceForTest(t)
	var apiCalls atomic.Int32
	sentinelErr := errors.New("reached compute API")
	newComputeService = func(context.Context) (*compute.Service, error) {
		apiCalls.Add(1)
		return nil, sentinelErr
	}

	for _, mt := range []string{
		"g2-custom-48-196608", "g4-custom-48-196608", "foo-custom-4-16384",
		// Above int32: no longer synthesized locally.
		"n2-custom-2147483648-16384", "n2-custom-4-2147483648",
	} {
		before := apiCalls.Load()
		_, err := GetMachineType("proj", "us-central1-a", mt)
		if !errors.Is(err, sentinelErr) {
			t.Errorf("GetMachineType(%q) err = %v, want Compute API call (%v)", mt, err, sentinelErr)
		}
		if apiCalls.Load() != before+1 {
			t.Errorf("GetMachineType(%q) Compute API calls delta = %d, want 1", mt, apiCalls.Load()-before)
		}
	}
}

func TestParseCustomMachineType_Int32Bounds(t *testing.T) {
	for _, mt := range []string{
		"n2-custom-2147483648-16384",
		"n2-custom-4-2147483648",
		"n2-custom-9223372036854775807-9223372036854775807",
		"n2-custom-0-16384",
		"n2-custom-4-0",
	} {
		t.Run(mt, func(t *testing.T) {
			if got, ok := parseCustomMachineType(mt); ok || got != nil {
				t.Errorf("parseCustomMachineType(%q) = (%+v, %v), want (nil, false)", mt, got, ok)
			}
		})
	}

	t.Run("max-int32", func(t *testing.T) {
		got, ok := parseCustomMachineType("n2-custom-2147483647-2147483647")
		if !ok || got == nil || got.GuestCpus != 2147483647 || got.MemoryMb != 2147483647 {
			t.Errorf("parseCustomMachineType(max int32) = (%+v, %v), want (2147483647, 2147483647, true)", got, ok)
		}
	})
}

func TestParseTPUCount_CaseInsensitive(t *testing.T) {
	if got := ParseTPUCount("CT6E-STANDARD-4T"); got != 4 {
		t.Errorf("ParseTPUCount(CT6E-STANDARD-4T) = %d, want 4", got)
	}
	if got := ParseTPUCount("TPU7X-STANDARD-4T"); got != 4 {
		t.Errorf("ParseTPUCount(TPU7X-STANDARD-4T) = %d, want 4", got)
	}
}

func TestGetComputeService_KeepsContextLiveAfterReturn(t *testing.T) {
	resetComputeServiceForTest(t)

	var capturedCtx context.Context
	var calls atomic.Int32
	fakeSvc := &compute.Service{}
	newComputeService = func(ctx context.Context) (*compute.Service, error) {
		capturedCtx = ctx
		calls.Add(1)
		return fakeSvc, nil
	}

	svc1, err := getComputeService()
	if err != nil {
		t.Fatalf("first getComputeService() unexpected err = %v", err)
	}
	svc2, err := getComputeService()
	if err != nil {
		t.Fatalf("second getComputeService() unexpected err = %v", err)
	}
	if svc1 != fakeSvc || svc2 != fakeSvc {
		t.Fatalf("getComputeService() did not return cached service instance")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("newComputeService calls = %d, want 1", got)
	}
	if capturedCtx == nil {
		t.Fatal("newComputeService did not receive a context")
	}
	if _, hasDeadline := capturedCtx.Deadline(); hasDeadline {
		t.Error("compute service init context must not carry a deadline")
	}
	if capturedCtx.Done() != nil || capturedCtx.Err() != nil {
		t.Errorf("compute service init context must remain live after return (done=%v, err=%v)", capturedCtx.Done(), capturedCtx.Err())
	}
}
