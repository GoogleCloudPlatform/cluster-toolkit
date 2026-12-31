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
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"hpc-toolkit/pkg/hardware"

	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/convert"
	compute "google.golang.org/api/compute/v1"
	"google.golang.org/api/googleapi"
)

const machineTypeAPITimeout = 30 * time.Second

// gceCustomMachineTypeRegex matches GCE CPU-only custom machine types
// ([series-]custom-<vcpus>-<memoryMb>[-ext]) for general-purpose custom-capable series,
// which are dynamically constructed at instance creation and return 404 from compute.v1.machineTypes.get.
var gceCustomMachineTypeRegex = regexp.MustCompile(`^(?:(?:e2|n1|n2|n2d|n4|n4a|n4d)-)?custom-(\d+)-(\d+)(?:-ext)?$`)

var (
	machineTypeCache sync.Map // map[string]*compute.MachineType
	computeMu        sync.Mutex
	computeService   *compute.Service
	// newComputeService is overridden in tests.
	newComputeService = func(ctx context.Context) (*compute.Service, error) {
		return compute.NewService(ctx)
	}
	// getMachineType is overridden in tests.
	getMachineType = GetMachineType
)

func isNotFound(err error) bool {
	var gerr *googleapi.Error
	return errors.As(err, &gerr) && gerr.Code == http.StatusNotFound
}

func extractStringSetting(m *Module, bp Blueprint, key string) string {
	if m.Settings.Has(key) {
		v, ok := attemptEvalModuleInput(m.Settings.Get(key), bp)
		if ok && v.Type() == cty.String {
			return v.AsString()
		}
	}
	return ""
}

func extractZone(m *Module, bp Blueprint) string {
	zone := extractStringSetting(m, bp, "zone")
	if zone != "" {
		return zone
	}
	if bp.Vars.Has("zone") {
		v, ok := attemptEvalModuleInput(bp.Vars.Get("zone"), bp)
		if ok && v.Type() == cty.String {
			return v.AsString()
		}
	}
	if bp.Vars.Has("zones") {
		v, ok := attemptEvalModuleInput(bp.Vars.Get("zones"), bp)
		if ok && (v.Type().IsTupleType() || v.Type().IsListType()) {
			iter := v.ElementIterator()
			if iter.Next() {
				_, val := iter.Element()
				if val.Type() == cty.String {
					return val.AsString()
				}
			}
		}
	}
	return ""
}

func extractProject(m *Module, bp Blueprint) string {
	project := extractStringSetting(m, bp, "project_id")
	if project != "" {
		return project
	}
	if bp.Vars.Has("project_id") {
		v, ok := attemptEvalModuleInput(bp.Vars.Get("project_id"), bp)
		if ok && v.Type() == cty.String {
			return v.AsString()
		}
	}
	return ""
}

// IsDisabledNodePool reports whether m creates no node pools: gke-node-pool creates
// max(num_node_pools, num_slices) of them, so both must be known to be 0.
func IsDisabledNodePool(bp Blueprint, m *Module) bool {
	for _, key := range []string{"num_node_pools", "num_slices"} {
		raw := m.Settings.Get(key)
		if raw == cty.NilVal {
			return false
		}
		v, ok := attemptEvalModuleInput(raw, bp)
		if !ok || v == cty.NilVal {
			return false
		}
		v, _ = v.Unmark()
		if v.IsNull() || !v.IsKnown() {
			return false
		}
		if n, err := convert.Convert(v, cty.Number); err != nil || !n.RawEquals(cty.Zero) {
			return false
		}
	}
	return true
}

// extractMachineParams returns empty values for a disabled node pool, so that its machine type
// isn't looked up in a zone that may not have it.
func extractMachineParams(m *Module, bp Blueprint) (string, string, string) {
	if IsDisabledNodePool(bp, m) {
		return "", "", ""
	}
	machineType := extractStringSetting(m, bp, "machine_type")
	zone := extractZone(m, bp)
	project := extractProject(m, bp)
	return machineType, zone, project
}

func ParseTPUCount(machineType string) int {
	lower := strings.ToLower(strings.TrimSpace(machineType))
	if !strings.HasPrefix(lower, "ct") && !strings.HasPrefix(lower, "tpu") {
		return 0
	}
	parts := strings.Split(lower, "-")
	suffix := parts[len(parts)-1]
	if !strings.HasSuffix(suffix, "t") {
		return 0
	}
	var count int
	if _, err := fmt.Sscanf(suffix, "%dt", &count); err != nil {
		return 0
	}
	return count
}

// ResolveAcceleratorInfo returns the number and type of accelerators for a given machine type.
func ResolveAcceleratorInfo(mt *compute.MachineType, machineType string) (count int, accelType string, isTPU bool) {
	isTPU = hardware.IsTPU(machineType)

	if len(mt.Accelerators) > 0 {
		acc := mt.Accelerators[0]
		return int(acc.GuestAcceleratorCount), acc.GuestAcceleratorType, isTPU
	}

	if count := ParseTPUCount(machineType); count > 0 {
		return count, "tpu", isTPU
	}

	return 0, "", isTPU
}

func parseCustomMachineType(machineType string) (*compute.MachineType, bool) {
	lower := strings.ToLower(strings.TrimSpace(machineType))
	m := gceCustomMachineTypeRegex.FindStringSubmatch(lower)
	if len(m) != 3 {
		return nil, false
	}
	// 32-bit bound: callers convert GuestCpus/MemoryMb to int.
	vcpus, err1 := strconv.ParseInt(m[1], 10, 32)
	memMb, err2 := strconv.ParseInt(m[2], 10, 32)
	if err1 != nil || err2 != nil || vcpus <= 0 || memMb <= 0 {
		return nil, false
	}
	return &compute.MachineType{
		Name:      machineType,
		GuestCpus: vcpus,
		MemoryMb:  memMb,
	}, true
}

func getComputeService() (*compute.Service, error) {
	computeMu.Lock()
	defer computeMu.Unlock()
	if computeService != nil {
		return computeService, nil
	}
	// Pass a long-lived background context: compute.NewService binds ctx to the
	// underlying OAuth2 TokenSource, so cancelling a short-lived context on return
	// would break subsequent token fetches/refreshes. Per-RPC timeouts are enforced
	// on MachineTypes.Get(...).Context(ctx).
	s, err := newComputeService(context.Background())
	if err != nil {
		return nil, fmt.Errorf("failed to initialize compute service: %w", err)
	}
	if s == nil {
		return nil, fmt.Errorf("compute service is not initialized")
	}
	computeService = s
	return computeService, nil
}

// GetMachineType fetches machine type information from GCP Compute API with caching.
func GetMachineType(project, zone, machineType string) (*compute.MachineType, error) {
	cacheKey := fmt.Sprintf("%s/%s/%s", project, zone, machineType)
	if cached, ok := machineTypeCache.Load(cacheKey); ok {
		return cached.(*compute.MachineType), nil
	}

	if custom, ok := parseCustomMachineType(machineType); ok {
		machineTypeCache.Store(cacheKey, custom)
		return custom, nil
	}

	svc, err := getComputeService()
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), machineTypeAPITimeout)
	defer cancel()
	res, err := svc.MachineTypes.Get(project, zone, machineType).Context(ctx).Do()
	if err != nil {
		return nil, fmt.Errorf("failed to get machine type info for machine_type=%s zone=%s project=%s: %w", machineType, zone, project, err)
	}
	machineTypeCache.Store(cacheKey, res)

	return res, nil
}

func getKnownObjectAttr(val cty.Value, attr string) (cty.Value, bool) {
	if val.IsNull() || !val.IsKnown() || !val.Type().IsObjectType() || !val.Type().HasAttribute(attr) {
		return cty.NilVal, false
	}
	res := val.GetAttr(attr)
	if res.IsNull() || !res.IsKnown() {
		return cty.NilVal, false
	}
	return res, true
}

func extractStringElements(coll cty.Value) []string {
	if !coll.Type().IsTupleType() && !coll.Type().IsListType() && !coll.Type().IsSetType() {
		return nil
	}
	var out []string
	for it := coll.ElementIterator(); it.Next(); {
		_, v := it.Element()
		if v.Type() == cty.String && !v.IsNull() && v.IsKnown() {
			out = append(out, v.AsString())
		}
	}
	return out
}

func extractFallbackMachineTypes(m *Module, bp Blueprint) []string {
	if !m.Settings.Has("instance_flexibility_policy") {
		return nil
	}
	pol, ok := attemptEvalModuleInput(m.Settings.Get("instance_flexibility_policy"), bp)
	if !ok {
		return nil
	}
	sels, ok := getKnownObjectAttr(pol, "instance_selections")
	if !ok || !sels.CanIterateElements() {
		return nil
	}
	var out []string
	for it := sels.ElementIterator(); it.Next(); {
		_, sel := it.Element()
		if mts, hasMts := getKnownObjectAttr(sel, "machine_types"); hasMts {
			out = append(out, extractStringElements(mts)...)
		}
	}
	return out
}

// GetOutputConfig returns the machine configuration as a struct.
func GetOutputConfig(m *Module, bp Blueprint) (*OutputConfig, error) {
	if mockData := os.Getenv("GHPC_MOCK_MACHINE_CONFIG"); mockData != "" {
		var data OutputConfig
		if err := json.Unmarshal([]byte(mockData), &data); err != nil {
			return nil, err
		}
		return &data, nil
	}

	machineType, zone, project := extractMachineParams(m, bp)

	if machineType == "" || zone == "" || project == "" {
		return &OutputConfig{
			GPUs: make(map[string]GPUConfig),
			TPUs: make(map[string]TPUConfig),
			CPUs: make(map[string]CPUConfig),
		}, nil
	}

	mt, err := getMachineType(project, zone, machineType)
	if err != nil {
		return nil, err
	}

	result := buildOutputConfigStruct(machineType, mt)
	for _, fbMt := range extractFallbackMachineTypes(m, bp) {
		if fbMt == "" || fbMt == machineType {
			continue
		}
		if _, exists := result.CPUs[fbMt]; exists {
			continue
		}
		fbInfo, err := getMachineType(project, zone, fbMt)
		if err != nil {
			// A fallback machine type in a multi-zone Regional MIG may only exist in other
			// zones of the region; skip rather than aborting expansion and let Terraform validate.
			if isNotFound(err) {
				continue
			}
			return nil, err
		}
		addMachineTypeToOutputConfig(&result, fbMt, fbInfo)
	}
	return &result, nil
}

func getMachineConfigJSON(m *Module, bp Blueprint) (string, error) {
	if mockData := os.Getenv("GHPC_MOCK_MACHINE_CONFIG"); mockData != "" {
		return mockData, nil
	}

	cfg, err := GetOutputConfig(m, bp)
	if err != nil {
		return "", err
	}

	resBytes, err := json.Marshal(cfg)
	if err != nil {
		return "", fmt.Errorf("failed to marshal machine config object to JSON: %w", err)
	}

	return string(resBytes), nil
}

type GPUConfig struct {
	Count int    `json:"count"`
	Type  string `json:"type"`
}
type TPUConfig struct {
	Count int `json:"count"`
}
type CPUConfig struct {
	Count    int `json:"count"`
	MemoryMb int `json:"memoryMb,omitempty"`
}
type OutputConfig struct {
	GPUs map[string]GPUConfig `json:"gpus"`
	TPUs map[string]TPUConfig `json:"tpus"`
	CPUs map[string]CPUConfig `json:"cpus"`
}

func addMachineTypeToOutputConfig(result *OutputConfig, machineType string, mt *compute.MachineType) {
	result.CPUs[machineType] = CPUConfig{Count: int(mt.GuestCpus), MemoryMb: int(mt.MemoryMb)}

	count, accelType, isTPU := ResolveAcceleratorInfo(mt, machineType)
	if count > 0 {
		if isTPU {
			result.TPUs[machineType] = TPUConfig{Count: count}
		} else {
			result.GPUs[machineType] = GPUConfig{
				Count: count,
				Type:  accelType,
			}
		}
	}
}

func buildOutputConfigStruct(machineType string, mt *compute.MachineType) OutputConfig {
	result := OutputConfig{
		GPUs: make(map[string]GPUConfig),
		TPUs: make(map[string]TPUConfig),
		CPUs: make(map[string]CPUConfig),
	}
	addMachineTypeToOutputConfig(&result, machineType, mt)
	return result
}

// ClearMachineTypeCache clears the machine type cache. Used for testing.
func ClearMachineTypeCache() {
	machineTypeCache.Clear()
}
