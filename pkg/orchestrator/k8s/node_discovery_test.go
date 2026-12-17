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
	"errors"
	"fmt"
	"hpc-toolkit/pkg/orchestrator/internal/k8stest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

type fakeDiscoveryLister struct {
	byGVR  map[schema.GroupVersionResource][]unstructured.Unstructured
	errGVR map[schema.GroupVersionResource]error
	calls  []schema.GroupVersionResource
}

func (f *fakeDiscoveryLister) ListResources(gvr schema.GroupVersionResource, _, _, _ string) ([]unstructured.Unstructured, error) {
	f.calls = append(f.calls, gvr)
	if err, ok := f.errGVR[gvr]; ok && err != nil {
		return nil, err
	}
	return f.byGVR[gvr], nil
}

type fakeAPIGroupChecker struct {
	groups map[string]bool
	err    error
	calls  []string
}

func (f *fakeAPIGroupChecker) hasAPIGroupVersion(groupVersion string) (bool, error) {
	f.calls = append(f.calls, groupVersion)
	if f.err != nil {
		return false, f.err
	}
	return f.groups[groupVersion], nil
}

// testHardwareResolver simulates a provider-specific GCE tpuHardwareResolver for k8s unit tests.
type testHardwareResolver struct{}

func (testHardwareResolver) IsTPUMachine(m string) bool {
	s := strings.ToLower(strings.TrimSpace(m))
	return strings.HasPrefix(s, "ct") || strings.HasPrefix(s, "tpu7x")
}

var testTPUNormTable = []struct {
	canonical string
	tokens    []string
}{
	{"tpu7x", []string{"tpu7x", "ironwood"}},
	{"v6e", []string{"ct6e", "v6e"}},
	{"v5p", []string{"ct5p", "v5p"}},
	{"v5e", []string{"ct5lp", "ct5l", "v5e", "v5lite"}},
	{"v4", []string{"ct4p", "tpu-v4"}},
}

func (testHardwareResolver) NormalizeTPUType(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "tpu7" || strings.HasPrefix(s, "tpu7-") {
		return "tpu7x"
	}
	for _, row := range testTPUNormTable {
		for _, tok := range row.tokens {
			if strings.Contains(s, tok) {
				return row.canonical
			}
		}
	}
	return s
}

func (r testHardwareResolver) InferTPUMachine(tpuType, rawMachine string, chips int) string {
	trimmed := strings.TrimSpace(rawMachine)
	if trimmed != "" && !isTestTPUShorthand(trimmed, tpuType) {
		return trimmed
	}
	return testDefaultTPUMachine(tpuType, chips)
}

func isTestTPUShorthand(raw, _ string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "tpu7", "tpu7x", "ironwood", "v6e", "v5p", "v5e", "v4", "tpu-v5p-slice":
		return true
	default:
		return false
	}
}

func testDefaultTPUMachine(tpuType string, chips int) string {
	switch tpuType {
	case "tpu7x":
		if chips == 1 {
			return "tpu7x-standard-1t"
		}
		return "tpu7x-standard-4t"
	case "v6e":
		return fmt.Sprintf("ct6e-standard-%dt", testNormChips(chips))
	case "v5p":
		return "ct5p-hightpu-4t"
	case "v5e":
		return fmt.Sprintf("ct5lp-hightpu-%dt", testNormChips(chips))
	default:
		return ""
	}
}

func testNormChips(chips int) int {
	if chips == 1 || chips == 8 {
		return chips
	}
	return 4
}

func (testHardwareResolver) ChipsPerNode(machineType string) int {
	switch strings.ToLower(strings.TrimSpace(machineType)) {
	case "tpu7x-standard-1t", "ct6e-standard-1t", "ct5lp-hightpu-1t":
		return 1
	case "tpu7x-standard-4t", "ct6e-standard-4t", "ct5p-hightpu-4t", "ct5lp-hightpu-4t", "ct4p-hightpu-4t":
		return 4
	case "ct6e-standard-8t", "ct5lp-hightpu-8t":
		return 8
	default:
		return 0
	}
}

func makeNode(name string, labels map[string]string, alloc map[string]interface{}, ready bool) unstructured.Unstructured {
	return makeNodeWithSpec(name, labels, alloc, ready, false, nil)
}

func makeNodeWithSpec(name string, labels map[string]string, alloc map[string]interface{}, ready, unschedulable bool, taints []interface{}) unstructured.Unstructured {
	condStatus := "False"
	if ready {
		condStatus = "True"
	}
	spec := map[string]interface{}{}
	if unschedulable {
		spec["unschedulable"] = true
	}
	if len(taints) > 0 {
		spec["taints"] = taints
	}
	return unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "Node",
			"metadata": map[string]interface{}{
				"name":   name,
				"labels": toAnyMap(labels),
			},
			"spec": spec,
			"status": map[string]interface{}{
				"allocatable": alloc,
				"conditions": []interface{}{
					map[string]interface{}{"type": "Ready", "status": condStatus},
				},
			},
		},
	}
}

func makeSliceCRD(name, ns, tpuType, topology, readyStatus, reason string, partIDs []interface{}) unstructured.Unstructured {
	spec := map[string]interface{}{
		"type":     tpuType,
		"topology": topology,
	}
	if len(partIDs) > 0 {
		spec["partitionIds"] = partIDs
	}
	metaObj := map[string]interface{}{"name": name}
	if ns != "" {
		metaObj["namespace"] = ns
	}
	return unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "slice.tpu.google.com/v1alpha1",
			"kind":       "Slice",
			"metadata":   metaObj,
			"spec":       spec,
			"status": map[string]interface{}{
				"conditions": []interface{}{
					map[string]interface{}{
						"type":   "Ready",
						"status": readyStatus,
						"reason": reason,
					},
				},
			},
		},
	}
}

func toAnyMap(in map[string]string) map[string]interface{} {
	out := make(map[string]interface{}, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func TestParseAndResolveLabelScheme(t *testing.T) {
	t.Parallel()
	cases := []struct {
		env           string
		want          LabelScheme
		wantErrSubstr string
	}{
		{"", SchemeAuto, ""},
		{"tpu-slice", SchemeTPUSlice, ""},
		{"  GKE ", SchemeGKE, ""},
		{"generic", SchemeGeneric, ""},
		{"bogus", "", LabelSchemeEnvVar},
	}
	for _, tc := range cases {
		got, err := resolveLabelSchemeOverride(func(k string) string {
			if k == LabelSchemeEnvVar {
				return tc.env
			}
			return ""
		})
		if tc.wantErrSubstr != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantErrSubstr) || strings.Contains(err.Error(), "--") {
				t.Errorf("resolveLabelSchemeOverride(%q) err=%v want %q without CLI flag hints", tc.env, err, tc.wantErrSubstr)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("resolveLabelSchemeOverride(%q) = (%q, %v), want (%q, nil)", tc.env, got, err, tc.want)
		}
	}
	if _, err := parseLabelScheme("invalid"); err == nil || !strings.Contains(err.Error(), "invalid label scheme") || strings.Contains(err.Error(), LabelSchemeEnvVar) {
		t.Errorf("parseLabelScheme(invalid) = %v, want source-neutral error", err)
	}
}

func TestDiscoverInventory_RealCRDSchemasAndV1Beta1Fallback(t *testing.T) {
	t.Parallel()
	noMatchSlice := &meta.NoResourceMatchError{PartialResource: TPUSliceGVR}
	noMatchTree := &meta.NoResourceMatchError{PartialResource: tpuPartitionTreeGVR}

	v1beta1Slice := makeSliceCRD("slice-ready", "", "tpu7x", "2x2x2", "True", "READY", []interface{}{"pod2-r2-2x2x2-5"})
	v1beta1Tree := unstructured.Unstructured{
		Object: map[string]interface{}{
			"metadata": map[string]interface{}{"name": "tree-v1beta1"},
			"status": map[string]interface{}{
				"acceleratorType": "tpu7x",
				"root": map[string]interface{}{
					"topology":    "4x4x4",
					"partitionId": "pod-4x4x4",
					"childPartitions": []interface{}{
						map[string]interface{}{
							"topology":    "2x2x2",
							"partitionId": "pod-2x2x2",
							"childPartitions": []interface{}{
								map[string]interface{}{"partitionId": "pod-2x2x1-0"},
							},
						},
					},
				},
			},
		},
	}
	lister := &fakeDiscoveryLister{
		byGVR: map[schema.GroupVersionResource][]unstructured.Unstructured{
			NodeGVR:                    {makeNode("n1", map[string]string{tpuSliceTypeLabel: "tpu7x"}, map[string]interface{}{"cpu": "240", "memory": "1000Gi", "google.com/tpu": "4"}, true)},
			TPUSliceV1Beta1GVR:         {v1beta1Slice},
			tpuPartitionTreeV1Beta1GVR: {v1beta1Tree},
		},
		errGVR: map[schema.GroupVersionResource]error{
			TPUSliceGVR:         noMatchSlice,
			tpuPartitionTreeGVR: noMatchTree,
		},
	}
	api := &fakeAPIGroupChecker{groups: map[string]bool{TPUSliceAPIGroupVersion: true}}
	inv, err := discoverInventory(lister, api, discoverOptions{HardwareResolver: testHardwareResolver{}})
	if err != nil {
		t.Fatalf("discoverInventory failed: %v", err)
	}
	if inv.LabelScheme != SchemeTPUSlice || !inv.TPUSliceAPIPresent {
		t.Fatalf("got scheme=%q api=%v, want tpu-slice/true", inv.LabelScheme, inv.TPUSliceAPIPresent)
	}
	if len(inv.Slices) != 1 || !inv.Slices[0].Ready || inv.Slices[0].State != "READY" || len(inv.Slices[0].PartitionIDs) != 1 {
		t.Fatalf("unexpected v1beta1 slice: %+v", inv.Slices)
	}
	if len(inv.PartitionTrees) != 1 || inv.PartitionTrees[0].RootTopology != "4x4x4" {
		t.Fatalf("unexpected v1beta1 partition tree: %+v", inv.PartitionTrees)
	}
	wantTopos := []string{"2x2x1", "2x2x2", "4x4x4"}
	if !slices.Equal(inv.PartitionTrees[0].SupportedTopologies, wantTopos) {
		t.Errorf("SupportedTopologies = %v, want %v", inv.PartitionTrees[0].SupportedTopologies, wantTopos)
	}
	if !slices.Equal(api.calls, []string{"slice.tpu.google.com"}) {
		t.Errorf("API probe calls = %v, want group-level [slice.tpu.google.com]", api.calls)
	}
}

func TestDiscoverInventory_V1Alpha1PartitionTreeLiveSchema(t *testing.T) {
	t.Parallel()
	// Matches live partition.tpu.google.com/v1alpha1 schema on TPU slice clusters.
	liveTree := unstructured.Unstructured{
		Object: map[string]interface{}{
			"metadata": map[string]interface{}{
				"name":   "pod1-r1-4x4x4-1",
				"labels": map[string]interface{}{tpuSliceTypeLabel: "tpu7x"},
			},
			"status": map[string]interface{}{
				"partitionId":       "pod1-r1-4x4x4-1",
				"partitionTypeInfo": "IRONWOOD_4_4_4",
				"childPartitions": []interface{}{
					map[string]interface{}{
						"partitionId":       "pod1-r1-2x4x4-1",
						"partitionTypeInfo": "IRONWOOD_2_4_4",
						"childPartitions": []interface{}{
							map[string]interface{}{
								"partitionId":       "pod1-r1-2x2x1-1",
								"partitionTypeInfo": "IRONWOOD_2_2_1",
							},
						},
					},
				},
			},
		},
	}
	lister := &fakeDiscoveryLister{
		byGVR: map[schema.GroupVersionResource][]unstructured.Unstructured{
			NodeGVR:             {makeNode("n1", map[string]string{tpuSliceTypeLabel: "tpu7x"}, map[string]interface{}{"google.com/tpu": "4"}, true)},
			tpuPartitionTreeGVR: {liveTree},
		},
	}
	inv, err := discoverInventory(lister, &fakeAPIGroupChecker{groups: map[string]bool{TPUSliceAPIGroupVersion: true}}, discoverOptions{HardwareResolver: testHardwareResolver{}})
	if err != nil {
		t.Fatalf("discoverInventory failed: %v", err)
	}
	if len(inv.PartitionTrees) != 1 || inv.PartitionTrees[0].RootTopology != "4x4x4" || inv.PartitionTrees[0].TPUType != "tpu7x" {
		t.Fatalf("unexpected v1alpha1 partition tree: %+v", inv.PartitionTrees)
	}
	want := []string{"2x2x1", "2x4x4", "4x4x4"}
	if !slices.Equal(inv.PartitionTrees[0].SupportedTopologies, want) {
		t.Errorf("SupportedTopologies = %v, want %v", inv.PartitionTrees[0].SupportedTopologies, want)
	}
	if inv.TPU == nil || inv.TPU.Topology != "4x4x4" {
		t.Errorf("expected fallback topology from PartitionTree.RootTopology=4x4x4, got %+v", inv.TPU)
	}
}

func TestDiscoverInventory_PartitionTreeDoesNotSetTPUSliceAPIPresent(t *testing.T) {
	t.Parallel()
	// GKE dynamic slicing clusters may serve partition.tpu.google.com without slice.tpu.google.com.
	lister := &fakeDiscoveryLister{
		byGVR: map[schema.GroupVersionResource][]unstructured.Unstructured{
			NodeGVR: {makeNode("n1", map[string]string{corev1.LabelInstanceTypeStable: "n2-standard-8"}, map[string]interface{}{"cpu": "8"}, true)},
			tpuPartitionTreeGVR: {
				{Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": "gke-part-tree"},
					"status":   map[string]interface{}{"acceleratorType": "v6e", "root": map[string]interface{}{"topology": "2x2"}},
				}},
			},
		},
		errGVR: map[schema.GroupVersionResource]error{
			TPUSliceGVR:        apierrors.NewNotFound(TPUSliceGVR.GroupResource(), ""),
			TPUSliceV1Beta1GVR: apierrors.NewNotFound(TPUSliceV1Beta1GVR.GroupResource(), ""),
		},
	}
	inv, err := discoverInventory(lister, nil, discoverOptions{HardwareResolver: testHardwareResolver{}})
	if err != nil {
		t.Fatalf("discoverInventory failed: %v", err)
	}
	if inv.TPUSliceAPIPresent || inv.LabelScheme != SchemeGeneric || inv.TPU != nil || len(inv.PartitionTrees) != 0 {
		t.Fatalf("generic cluster without Slice API must not fabricate TPU/PartitionTree inventory: api=%v scheme=%q TPU=%+v trees=%+v", inv.TPUSliceAPIPresent, inv.LabelScheme, inv.TPU, inv.PartitionTrees)
	}
	if slices.Contains(lister.calls, tpuPartitionTreeGVR) || slices.Contains(lister.calls, tpuPartitionTreeV1Beta1GVR) {
		t.Errorf("must skip PartitionTree listing after Slice NotFound on generic cluster; calls=%v", lister.calls)
	}
}

func TestDiscoverInventory_FailClosedWhenAutoSchemeUnresolvable(t *testing.T) {
	t.Parallel()
	forbiddenNodes := apierrors.NewForbidden(NodeGVR.GroupResource(), "", errors.New("forbidden"))
	forbiddenSlices := apierrors.NewForbidden(TPUSliceGVR.GroupResource(), "", errors.New("forbidden"))
	probeErr := errors.New("apiserver 503 unavailable")

	// Probe failed + Slice 403 -> must fail closed and suggest GCLUSTER_LABEL_SCHEME.
	lister := &fakeDiscoveryLister{
		errGVR: map[schema.GroupVersionResource]error{
			NodeGVR:     forbiddenNodes,
			TPUSliceGVR: forbiddenSlices,
		},
	}
	_, err := discoverInventory(lister, &fakeAPIGroupChecker{err: probeErr}, discoverOptions{})
	if err == nil || !errors.Is(err, probeErr) || !errors.Is(err, forbiddenSlices) || !strings.Contains(err.Error(), LabelSchemeEnvVar) {
		t.Fatalf("expected fail-closed error wrapping both probe and slice errors, got: %v", err)
	}
	// v1beta1 must NOT be queried when v1alpha1 returned 403 (fallback is NotFound/NoMatch only).
	if slices.Contains(lister.calls, TPUSliceV1Beta1GVR) {
		t.Errorf("unexpected v1beta1 fallback after 403 on v1alpha1: %v", lister.calls)
	}

	// apiChecker == nil + Slice 403 -> also fails closed.
	_, err = discoverInventory(lister, nil, discoverOptions{})
	if err == nil || !errors.Is(err, forbiddenSlices) {
		t.Fatalf("expected fail-closed error when apiChecker is nil and slices are 403, got: %v", err)
	}

	// Explicit override bypasses the probe and succeeds cleanly even when nodes/slices are 403.
	api := &fakeAPIGroupChecker{err: probeErr}
	inv, err := discoverInventory(lister, api, discoverOptions{LabelSchemeOverride: SchemeTPUSlice})
	if err != nil {
		t.Fatalf("explicit override should succeed: %v", err)
	}
	if len(api.calls) != 0 {
		t.Errorf("expected probe to be skipped on explicit override, got calls=%v", api.calls)
	}
	if !inv.ExplicitMode || inv.LabelScheme != SchemeTPUSlice || !inv.SliceInventoryUnavailable {
		t.Errorf("unexpected explicit inventory: %+v", inv)
	}
}

func TestDiscoverInventory_SkipsProbeOnPureGKEAndIsolatesHybridOverride(t *testing.T) {
	t.Parallel()
	pureGKENode := makeNode("gke-1", map[string]string{
		corev1.LabelInstanceTypeStable: "ct5p-hightpu-4t",
		GKENodePoolLabel:               "tpu-pool",
		GKETPUAcceleratorLabel:         "tpu-v5p-slice",
		GKETPUTopologyLabel:            "2x2x2",
	}, map[string]interface{}{"cpu": "200", "memory": "400Gi", "google.com/tpu": "4"}, true)

	api := &fakeAPIGroupChecker{err: errors.New("should not be probed on pure GKE")}
	lister := &fakeDiscoveryLister{byGVR: map[schema.GroupVersionResource][]unstructured.Unstructured{NodeGVR: {pureGKENode}}}
	inv, err := discoverInventory(lister, api, discoverOptions{HardwareResolver: testHardwareResolver{}})
	if err != nil {
		t.Fatalf("pure GKE discovery failed: %v", err)
	}
	if inv.LabelScheme != SchemeGKE || len(api.calls) != 0 {
		t.Fatalf("got scheme=%q apiCalls=%v, want gke and 0 probe calls", inv.LabelScheme, api.calls)
	}

	// Hybrid node carrying both GKE and tpu.google.com labels under forced gke override.
	hybridNode := makeNode("hybrid-1", map[string]string{
		corev1.LabelInstanceTypeStable:     "ct5p-hightpu-4t",
		GKENodePoolLabel:                   "tpu-pool",
		GKETPUAcceleratorLabel:             "tpu-v5p-slice",
		GKETPUTopologyLabel:                "2x2x2",
		tpuSliceTypeLabel:                  "tpu7x",
		tpuSliceTopologyLabel:              "4x4x4",
		tpuSliceNameLabel:                  "legacy-slice",
		tpuSlicePartitionLabelPrefix + "x": "p1",
	}, map[string]interface{}{"google.com/tpu": "4"}, true)
	listerHybrid := &fakeDiscoveryLister{byGVR: map[schema.GroupVersionResource][]unstructured.Unstructured{NodeGVR: {hybridNode}}}
	invForcedGKE, err := discoverInventory(listerHybrid, api, discoverOptions{
		LabelSchemeOverride: SchemeGKE,
		HardwareResolver:    testHardwareResolver{},
	})
	if err != nil {
		t.Fatalf("forced GKE hybrid discovery failed: %v", err)
	}
	if invForcedGKE.TPU == nil || invForcedGKE.TPU.TPUType != "v5p" || invForcedGKE.TPU.Topology != "2x2x2" {
		t.Errorf("forced GKE should prefer GKE TPU labels, got %+v", invForcedGKE.TPU)
	}
	if invForcedGKE.TPU.HasPartitionLabels || len(invForcedGKE.Slices) != 0 || len(invForcedGKE.TPUPoolCap.SliceNames) != 0 {
		t.Errorf("forced GKE must omit slice/partition metadata: tpu=%+v slices=%+v pool=%+v", invForcedGKE.TPU, invForcedGKE.Slices, invForcedGKE.TPUPoolCap)
	}
}

func TestDiscoverInventory_PoolAggregationGPUsAndMilliCPU(t *testing.T) {
	t.Parallel()
	ctrlNode := makeNode("ctrl", map[string]string{controlPlaneRoleLabel: ""}, map[string]interface{}{"cpu": "500m", "memory": "2Gi"}, true)
	defaultPoolNode := makeNode("sys-cpu", map[string]string{
		corev1.LabelInstanceTypeStable: "e2-standard-8",
		GKENodePoolLabel:               "default-pool",
	}, map[string]interface{}{"cpu": "8", "memory": "32Gi"}, true)
	workerCPU := makeNode("worker-cpu", map[string]string{
		corev1.LabelInstanceTypeStable: "e2-standard-4",
		GKENodePoolLabel:               "cpu-workers",
	}, map[string]interface{}{"cpu": "500m", "memory": "4Gi"}, true)
	unreadyWorkerCPU := makeNode("worker-cpu-bad", map[string]string{
		corev1.LabelInstanceTypeStable: "e2-standard-4",
		GKENodePoolLabel:               "cpu-workers",
	}, map[string]interface{}{"cpu": "100m", "memory": "1Gi"}, false)
	migNode := makeNode("gpu-mig", map[string]string{
		corev1.LabelInstanceTypeStable: "a3-highgpu-8g",
		GKENodePoolLabel:               "mig-pool",
		nvidiaGPUProductLabel:          "NVIDIA-H100-80GB",
	}, map[string]interface{}{"cpu": "100", "memory": "500Gi", "nvidia.com/gpu": "0", "nvidia.com/mig-1g.10gb": "2"}, true)
	amdNode := makeNode("gpu-amd", map[string]string{
		corev1.LabelInstanceTypeStable: "custom-amd",
		GKENodePoolLabel:               "amd-pool",
	}, map[string]interface{}{"cpu": "64", "amd.com/gpu": "4"}, true)
	intelNode := makeNode("gpu-intel", map[string]string{
		corev1.LabelInstanceTypeStable: "custom-intel",
		GKENodePoolLabel:               "intel-pool",
	}, map[string]interface{}{"cpu": "32", "gpu.intel.com/i915": "2"}, true)

	lister := &fakeDiscoveryLister{
		byGVR: map[schema.GroupVersionResource][]unstructured.Unstructured{
			NodeGVR: {ctrlNode, defaultPoolNode, workerCPU, unreadyWorkerCPU, migNode, amdNode, intelNode},
		},
	}
	inv, err := discoverInventory(lister, &fakeAPIGroupChecker{}, discoverOptions{LabelSchemeOverride: SchemeGeneric})
	if err != nil {
		t.Fatalf("discoverInventory failed: %v", err)
	}
	// Worker CPU pool beats default-pool and control-plane, and prefers ready-node 500m over unready 100m.
	if inv.CPUPoolCap == nil || inv.CPUPoolCap.NodePoolName != "cpu-workers" || inv.CPUPoolCap.AllocatableCPUMilli != 500 {
		t.Fatalf("unexpected CPUPoolCap: %+v", inv.CPUPoolCap)
	}
	// Unknown machineType on ctrlNode must stay empty (not synthetic "k8s-node").
	if pool := inv.Pools["k8s-node"]; pool.MachineType != "" {
		t.Errorf("synthetic MachineType leaked: %q", pool.MachineType)
	}
	summary := strings.Join(inv.summaryLines(), "\n")
	for _, want := range []string{"500m vCPU", "GPU pool: a3-highgpu-8g", "pool=mig-pool", "GPU pool: custom-amd", "GPU pool: custom-intel"} {
		if !strings.Contains(summary, want) {
			t.Errorf("summaryLines missing %q:\n%s", want, summary)
		}
	}
	for _, bad := range []string{"<none>", "<unknown>", "(s)"} {
		if strings.Contains(summary, bad) {
			t.Errorf("summaryLines must not contain %q:\n%s", bad, summary)
		}
	}
}

func TestDiscoverInventory_SliceEnrichmentReadinessAndPrimaryIsolation(t *testing.T) {
	t.Parallel()
	// Primary TPU pool is worker tpu7x (4 chips); also have control-plane TPU node and a v5p slice.
	ctrlTPU := makeNode("ctrl-tpu", map[string]string{
		controlPlaneRoleLabel: "",
		tpuSliceTypeLabel:     "v5p",
	}, map[string]interface{}{"google.com/tpu": "4"}, true)
	tpu1 := makeNode("tpu-1", map[string]string{
		tpuSliceTypeLabel: "tpu7x",
		tpuSliceNameLabel: "partial-slice",
	}, map[string]interface{}{"google.com/tpu": "4"}, true)
	tpu2Unready := makeNode("tpu-2", map[string]string{
		tpuSliceTypeLabel: "tpu7x",
		tpuSliceNameLabel: "partial-slice",
	}, map[string]interface{}{"google.com/tpu": "4"}, false)
	tpu3 := makeNode("tpu-3", map[string]string{
		tpuSliceTypeLabel: "tpu7x",
		tpuSliceNameLabel: "healthy-slice",
	}, map[string]interface{}{"google.com/tpu": "4"}, true)
	tpu4 := makeNode("tpu-4", map[string]string{
		tpuSliceTypeLabel: "tpu7x",
		tpuSliceNameLabel: "healthy-slice",
	}, map[string]interface{}{"google.com/tpu": "4"}, true)

	lister := &fakeDiscoveryLister{
		byGVR: map[schema.GroupVersionResource][]unstructured.Unstructured{
			NodeGVR: {ctrlTPU, tpu1, tpu2Unready, tpu3, tpu4},
			TPUSliceGVR: {
				makeSliceCRD("a-other-family", "", "v5p", "2x2x1", "True", "READY", nil),
				makeSliceCRD("partial-slice", "", "tpu7x", "2x2x2", "True", "READY", nil),
				makeSliceCRD("healthy-slice", "", "tpu7x", "2x2x2", "True", "READY", nil),
			},
		},
	}
	inv, err := discoverInventory(lister, &fakeAPIGroupChecker{groups: map[string]bool{TPUSliceAPIGroupVersion: true}}, discoverOptions{HardwareResolver: testHardwareResolver{}})
	if err != nil {
		t.Fatalf("discoverInventory failed: %v", err)
	}
	// Worker tpu7x pool beats control-plane v5p pool, and TotalTPUNodes isolates to tpu7x (4 nodes, not 5).
	if inv.TPU == nil || inv.TPU.TPUType != "tpu7x" || inv.TPU.TotalTPUNodes != 4 || inv.TPU.ReadyTPUNodes != 3 {
		t.Fatalf("unexpected primary TPU isolation: %+v", inv.TPU)
	}
	// partial-slice has 1/2 ready nodes so it must be marked not ready; healthy-slice is picked instead.
	if inv.TPU.DefaultSliceName != "healthy-slice" {
		t.Errorf("DefaultSliceName = %q, want healthy-slice", inv.TPU.DefaultSliceName)
	}
}

func TestDiscoverInventory_SingleChipBackfillAndBareMetalChips(t *testing.T) {
	t.Parallel()
	// CRD without topology guesses 4 chips (tpu7x-standard-4t); node omits instance-type and backfills 1x1x1.
	nodeBackfill := makeNode("bm-1", map[string]string{
		tpuSliceTypeLabel:     "tpu7x",
		tpuSliceTopologyLabel: "1x1x1",
		tpuSliceNameLabel:     "single-chip-slice",
	}, map[string]interface{}{"cpu": "64"}, true)
	// Custom bare-metal host with no allocatable TPU must not default ChipsPerNode to 4.
	bmUnknown := makeNode("bm-2", map[string]string{
		corev1.LabelInstanceTypeStable: "my-baremetal-host",
		tpuSliceNameLabel:              "bm-slice",
	}, map[string]interface{}{"cpu": "64"}, true)

	lister := &fakeDiscoveryLister{
		byGVR: map[schema.GroupVersionResource][]unstructured.Unstructured{
			NodeGVR:     {nodeBackfill, bmUnknown},
			TPUSliceGVR: {makeSliceCRD("single-chip-slice", "", "tpu7x", "", "True", "READY", nil)},
		},
	}
	inv, err := discoverInventory(lister, &fakeAPIGroupChecker{groups: map[string]bool{TPUSliceAPIGroupVersion: true}}, discoverOptions{HardwareResolver: testHardwareResolver{}})
	if err != nil {
		t.Fatalf("discoverInventory failed: %v", err)
	}
	byName := map[string]SliceInfo{}
	for _, s := range inv.Slices {
		byName[s.Name] = s
	}
	if got := byName["single-chip-slice"]; got.ChipsPerNode != 1 || got.MachineType != "tpu7x-standard-1t" || got.NodesPerSlice != 1 {
		t.Errorf("single-chip backfill failed: %+v", got)
	}
	if got := byName["bm-slice"]; got.ChipsPerNode != 0 || got.MachineType != "my-baremetal-host" || got.TPUType != "" {
		t.Errorf("bare-metal host must not default ChipsPerNode to 4 or pollute TPUType: %+v", got)
	}
}

func TestDiscoverInventory_RestartingPoolChipsBeforeSliceMatch(t *testing.T) {
	t.Parallel()
	// Restarting ct6e-standard-8t pool reports 0 allocatable TPUs; must derive 8 chips from MachineType
	// before matching slices so a 4-chip ct6e-standard-4t slice is NOT selected.
	restartingNode := makeNode("v6e-8t-node", map[string]string{
		corev1.LabelInstanceTypeStable: "ct6e-standard-8t",
		tpuSliceTypeLabel:              "v6e",
	}, map[string]interface{}{"cpu": "120"}, true)
	lister := &fakeDiscoveryLister{
		byGVR: map[schema.GroupVersionResource][]unstructured.Unstructured{
			NodeGVR: {restartingNode},
			TPUSliceGVR: {
				makeSliceCRD("wrong-4t-slice", "", "v6e", "2x2", "True", "READY", nil),
			},
		},
	}
	inv, err := discoverInventory(lister, &fakeAPIGroupChecker{groups: map[string]bool{TPUSliceAPIGroupVersion: true}}, discoverOptions{HardwareResolver: testHardwareResolver{}})
	if err != nil {
		t.Fatalf("discoverInventory failed: %v", err)
	}
	if inv.TPU == nil || inv.TPU.ChipsPerNode != 8 || inv.TPU.DefaultSliceName != "" {
		t.Fatalf("expected 8-chip restarting pool to reject 4-chip slice, got %+v", inv.TPU)
	}
}

func TestDiscoverInventory_NilListerAndNilSummary(t *testing.T) {
	t.Parallel()
	if _, err := discoverInventory(nil, nil, discoverOptions{}); err == nil || !strings.Contains(err.Error(), "Kubernetes resource lister") {
		t.Fatalf("expected capitalized Kubernetes lister error, got %v", err)
	}
	var nilInv *Inventory
	if nilInv.summaryLines() != nil {
		t.Errorf("nil summaryLines should be nil")
	}
	nilInv.logSummary()
}

func TestSummaryLines_TPUAndExplicitModes(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		inv         *Inventory
		wantParts   []string
		forbidParts []string
	}{
		{
			name: "explicit with unavailable slices and no API probe",
			inv:  &Inventory{LabelScheme: SchemeTPUSlice, ExplicitMode: true, SliceInventoryUnavailable: true},
			wantParts: []string{
				"Kubernetes explicit mode active (label scheme: tpu-slice).",
				"slice inventory unavailable",
			},
			forbidParts: []string{"TPU slice API present", "TPU slice API detected"},
		},
		{
			name: "explicit with ready slice and detected TPU slice API",
			inv: &Inventory{
				LabelScheme:        SchemeTPUSlice,
				ExplicitMode:       true,
				TPUSliceAPIPresent: true,
				Slices:             []SliceInfo{{Name: "s1", Ready: true}},
				TPU:                &TPUInventory{DefaultSliceName: "s1"},
			},
			wantParts:   []string{"Kubernetes explicit mode active (label scheme: tpu-slice, TPU slice API detected).", "TPU pool: 1 ready slice."},
			forbidParts: []string{"Default slice:"},
		},
		{
			name: "healthy GKE TPU pool does not report missing slice",
			inv: &Inventory{
				LabelScheme: SchemeGKE,
				TotalNodes:  4,
				ReadyNodes:  4,
				TPUPoolCap:  &PoolCapacity{NodePoolName: "tpu-v6e-pool", MachineType: "ct6e-standard-4t"},
				TPU: &TPUInventory{
					TPUType:       "v6e",
					MachineType:   "ct6e-standard-4t",
					TotalTPUNodes: 4,
					ReadyTPUNodes: 4,
					ChipsPerNode:  4,
					Topology:      "2x2",
					NodesPerSlice: 1,
				},
			},
			wantParts:   []string{"TPU pool: ct6e-standard-4t", "4/4 ready nodes", "type=v6e", "pool=tpu-v6e-pool"},
			forbidParts: []string{"no active slice", "no ready slice", "machine=ct6e-standard-4t"},
		},
		{
			name: "tpu pool with ready slices and distinct node pool",
			inv: &Inventory{
				LabelScheme: SchemeTPUSlice,
				TotalNodes:  2,
				ReadyNodes:  2,
				TPUPoolCap:  &PoolCapacity{NodePoolName: "tpu-pool-a", MachineType: "tpu7x-standard-4t"},
				Slices: []SliceInfo{
					{Name: "s1", TPUType: "tpu7x", Ready: true},
					{Name: "s2", TPUType: "tpu7x", Ready: true},
					{Name: "s-unlabeled", TPUType: "tpu7x", Ready: true, NodesLabeledKnown: true, NodesLabeled: false},
				},
				TPU: &TPUInventory{
					TPUType:          "tpu7x",
					MachineType:      "tpu7x-standard-4t",
					TotalTPUNodes:    2,
					ReadyTPUNodes:    2,
					ChipsPerNode:     4,
					Topology:         "2x2x2",
					DefaultSliceName: "s1",
				},
			},
			wantParts:   []string{"tpu7x", "pool=tpu-pool-a", "2/2 ready Kubernetes nodes", "TPU pool: 2 ready slices", "2/2 ready nodes"},
			forbidParts: []string{"Default slice:"},
		},
		{
			name: "tpu pool with unready slice",
			inv: &Inventory{
				LabelScheme: SchemeTPUSlice,
				TotalNodes:  1,
				ReadyNodes:  1,
				Slices:      []SliceInfo{{Name: "s-unready", Ready: false}},
				TPU:         &TPUInventory{TPUType: "tpu7x", TotalTPUNodes: 1, ReadyTPUNodes: 1},
			},
			wantParts: []string{"1/1 ready Kubernetes node", "no ready slice"},
		},
		{
			name: "tpu pool with unavailable slice inventory",
			inv: &Inventory{
				LabelScheme:               SchemeTPUSlice,
				SliceInventoryUnavailable: true,
				TotalNodes:                1,
				ReadyNodes:                1,
				TPU:                       &TPUInventory{TPUType: "tpu7x", TotalTPUNodes: 1, ReadyTPUNodes: 1},
			},
			wantParts: []string{"slice inventory unavailable"},
		},
		{
			name: "tpu pool with no active slice",
			inv: &Inventory{
				LabelScheme: SchemeTPUSlice,
				TotalNodes:  1,
				ReadyNodes:  1,
				TPU:         &TPUInventory{TPUType: "tpu7x", TotalTPUNodes: 1, ReadyTPUNodes: 1},
			},
			wantParts: []string{"no active slice"},
		},
	}
	for _, tc := range cases {
		joined := strings.Join(tc.inv.summaryLines(), "\n")
		tc.inv.logSummary()
		for _, bad := range append([]string{"<none>", "<unknown>", "(s)"}, tc.forbidParts...) {
			if strings.Contains(joined, bad) {
				t.Errorf("%s: unexpected %q in summary:\n%s", tc.name, bad, joined)
			}
		}
		for _, want := range tc.wantParts {
			if !strings.Contains(joined, want) {
				t.Errorf("%s: missing %q in summary:\n%s", tc.name, want, joined)
			}
		}
	}
}

func TestDiscoverInventory_PoolKeyDisambiguationAndSystemTaints(t *testing.T) {
	t.Parallel()
	// Two pools with identical machineType but distinct GKE node pools and GPU models must not merge.
	gpuL4 := makeNode("gpu-l4", map[string]string{
		corev1.LabelInstanceTypeStable: "g2-standard-8",
		GKENodePoolLabel:               "pool-l4",
		GKEAcceleratorLabel:            "nvidia-l4",
	}, map[string]interface{}{"cpu": "8", "nvidia.com/gpu": "1"}, true)
	gpuH100 := makeNode("gpu-h100", map[string]string{
		corev1.LabelInstanceTypeStable: "g2-standard-8",
		GKENodePoolLabel:               "pool-h100",
		GKEAcceleratorLabel:            "nvidia-h100",
	}, map[string]interface{}{"cpu": "8", "nvidia.com/gpu": "1"}, true)

	// System-tainted CPU node (CriticalAddonsOnly) with more CPUs must lose to worker CPU node.
	sysTainted := makeNodeWithSpec("sys-tainted", map[string]string{
		corev1.LabelInstanceTypeStable: "n2-standard-32",
		GKENodePoolLabel:               "addons-pool",
	}, map[string]interface{}{"cpu": "32"}, true, false, []interface{}{
		map[string]interface{}{"key": "CriticalAddonsOnly", "value": "true", "effect": "NoSchedule"},
	})
	worker := makeNode("worker-1", map[string]string{
		corev1.LabelInstanceTypeStable: "n2-standard-4",
		GKENodePoolLabel:               "worker-pool",
	}, map[string]interface{}{"cpu": "4"}, true)

	// Two PartitionTrees out of order verify deterministic sorting.
	treeB := unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "partition.tpu.google.com/v1beta1",
		"kind":       "PartitionTree",
		"metadata":   map[string]interface{}{"name": "tree-b"},
		"status": map[string]interface{}{
			"acceleratorType": "v6e",
			"root":            map[string]interface{}{"topology": "4x4", "partitionId": "p-b"},
		},
	}}
	treeA := unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "partition.tpu.google.com/v1beta1",
		"kind":       "PartitionTree",
		"metadata":   map[string]interface{}{"name": "tree-a"},
		"status": map[string]interface{}{
			"acceleratorType": "tpu7x",
			"root":            map[string]interface{}{"topology": "2x2x2", "partitionId": "p-a"},
		},
	}}

	lister := &fakeDiscoveryLister{
		byGVR: map[schema.GroupVersionResource][]unstructured.Unstructured{
			NodeGVR:                    {gpuL4, gpuH100, sysTainted, worker},
			tpuPartitionTreeV1Beta1GVR: {treeB, treeA},
		},
		errGVR: map[schema.GroupVersionResource]error{
			tpuPartitionTreeGVR: apierrors.NewNotFound(schema.GroupResource{Group: "partition.tpu.google.com", Resource: "partitiontrees"}, ""),
		},
	}
	inv, err := discoverInventory(lister, &fakeAPIGroupChecker{groups: map[string]bool{TPUSliceAPIGroupVersion: true}}, discoverOptions{
		LabelSchemeOverride: SchemeTPUSlice,
		HardwareResolver:    testHardwareResolver{},
	})
	if err != nil {
		t.Fatalf("discoverInventory failed: %v", err)
	}
	if len(inv.Pools) != 4 {
		t.Fatalf("expected 4 distinct pools (2 GPU + 2 CPU), got %d: %v", len(inv.Pools), inv.PoolNames)
	}
	if inv.CPUPoolCap == nil || inv.CPUPoolCap.NodePoolName != "worker-pool" {
		t.Errorf("expected worker-pool ahead of CriticalAddonsOnly tainted pool, got %+v", inv.CPUPoolCap)
	}
	if len(inv.PartitionTrees) != 2 || inv.PartitionTrees[0].Name != "tree-a" || inv.PartitionTrees[1].Name != "tree-b" {
		t.Errorf("expected sorted PartitionTrees [tree-a tree-b], got %+v", inv.PartitionTrees)
	}
}

func TestDiscoverInventory_SelfReviewEdgeCases(t *testing.T) {
	t.Parallel()
	// Restarting 8t nodes (no allocatable google.com/tpu) enriching a 4x4 v6e CRD update ChipsPerNode to 8
	// (NodesPerSlice=2) and keep slice Ready; secondary 1t pool and control-plane TPU node are excluded from primary counts.
	node8tA := makeNode("v6e-8t-1", map[string]string{
		corev1.LabelInstanceTypeStable: "ct6e-standard-8t",
		tpuSliceTypeLabel:              "v6e",
		tpuSliceNameLabel:              "slice-8t",
	}, map[string]interface{}{"cpu": "120"}, true)
	node8tB := makeNode("v6e-8t-2", map[string]string{
		corev1.LabelInstanceTypeStable: "ct6e-standard-8t",
		tpuSliceTypeLabel:              "v6e",
		tpuSliceNameLabel:              "slice-8t",
	}, map[string]interface{}{"cpu": "120"}, true)
	node1t := makeNode("v6e-1t-1", map[string]string{
		corev1.LabelInstanceTypeStable: "ct6e-standard-1t",
		tpuSliceTypeLabel:              "v6e",
	}, map[string]interface{}{"cpu": "24", "google.com/tpu": "1"}, true)
	ctrlTPU := makeNode("ctrl-tpu", map[string]string{
		corev1.LabelInstanceTypeStable: "ct6e-standard-8t",
		tpuSliceTypeLabel:              "v6e",
		controlPlaneRoleLabel:          "",
	}, map[string]interface{}{"cpu": "120", "google.com/tpu": "8"}, true)

	lister := &fakeDiscoveryLister{
		byGVR: map[schema.GroupVersionResource][]unstructured.Unstructured{
			NodeGVR:     {node8tA, node8tB, node1t, ctrlTPU},
			TPUSliceGVR: {makeSliceCRD("slice-8t", "", "v6e", "4x4", "True", "READY", nil)},
		},
	}
	inv, err := discoverInventory(lister, &fakeAPIGroupChecker{groups: map[string]bool{TPUSliceAPIGroupVersion: true}}, discoverOptions{HardwareResolver: testHardwareResolver{}})
	if err != nil {
		t.Fatalf("discoverInventory failed: %v", err)
	}
	if inv.TPU == nil || inv.TPU.DefaultSliceName != "slice-8t" || inv.TPU.ChipsPerNode != 8 || inv.TPU.NodesPerSlice != 2 {
		t.Fatalf("restarting 8t slice enrichment failed: %+v", inv.TPU)
	}
	if inv.TPU.TotalTPUNodes != 2 || inv.TPU.ReadyTPUNodes != 2 {
		t.Errorf("primary TPU node counts leaked secondary/control-plane pools: %d/%d", inv.TPU.ReadyTPUNodes, inv.TPU.TotalTPUNodes)
	}
}

func TestDiscoverInventory_UnreadyFallbackAndFailClosedSkipsTrees(t *testing.T) {
	t.Parallel()
	// Unready slice must not override PartitionTree.RootTopology, and mismatched slices print "no active slice".
	ptMultiPrefix := unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "partition.tpu.google.com/v1alpha1",
		"kind":       "PartitionTree",
		"metadata":   map[string]interface{}{"name": "v6e-tree"},
		"status": map[string]interface{}{
			"partitionId":       "v6e-root",
			"partitionTypeInfo": "TPU_V6E_2_4",
		},
	}}
	lister2 := &fakeDiscoveryLister{
		byGVR: map[schema.GroupVersionResource][]unstructured.Unstructured{
			NodeGVR: {makeNode("v6e-8t-only", map[string]string{
				corev1.LabelInstanceTypeStable: "ct6e-standard-8t",
				tpuSliceTypeLabel:              "v6e",
			}, map[string]interface{}{"cpu": "120", "google.com/tpu": "8"}, true)},
			TPUSliceGVR:         {makeSliceCRD("other-4t-slice", "", "v6e", "2x2", "False", "NotCreated", nil)},
			tpuPartitionTreeGVR: {ptMultiPrefix},
		},
	}
	inv2, err := discoverInventory(lister2, &fakeAPIGroupChecker{groups: map[string]bool{TPUSliceAPIGroupVersion: true}}, discoverOptions{HardwareResolver: testHardwareResolver{}})
	if err != nil {
		t.Fatalf("discoverInventory(2) failed: %v", err)
	}
	if inv2.TPU == nil || inv2.TPU.Topology != "2x4" {
		t.Errorf("expected fallback topology 2x4 from TPU_V6E_2_4 PartitionTree, got %+v", inv2.TPU)
	}
	if joined := strings.Join(inv2.summaryLines(), "\n"); !strings.Contains(joined, "no active slice") {
		t.Errorf("expected 'no active slice' when only mismatched-shape slice exists, got:\n%s", joined)
	}

	// Auto fail-closed must return before calling listTPUPartitionTrees.
	lister3 := &fakeDiscoveryLister{
		errGVR: map[schema.GroupVersionResource]error{
			NodeGVR:     apierrors.NewForbidden(NodeGVR.GroupResource(), "", errors.New("forbidden")),
			TPUSliceGVR: apierrors.NewForbidden(TPUSliceGVR.GroupResource(), "", errors.New("forbidden")),
		},
	}
	if _, err := discoverInventory(lister3, &fakeAPIGroupChecker{err: errors.New("probe 403")}, discoverOptions{}); err == nil {
		t.Fatalf("expected fail-closed error")
	}
	for _, gvr := range lister3.calls {
		if gvr == tpuPartitionTreeGVR || gvr == tpuPartitionTreeV1Beta1GVR {
			t.Errorf("unexpected PartitionTree call %v after Slice fail-closed error", gvr)
		}
	}
}

func TestDiscoverInventory_CordonedNodeAnd1x1SliceCRD(t *testing.T) {
	t.Parallel()
	cordoned := makeNodeWithSpec("cpu-cordoned", map[string]string{
		corev1.LabelInstanceTypeStable: "n2-standard-8",
	}, map[string]interface{}{"cpu": "8", "memory": "32Gi"}, true, true, nil)

	lister := &fakeDiscoveryLister{
		byGVR: map[schema.GroupVersionResource][]unstructured.Unstructured{
			NodeGVR:     {cordoned},
			TPUSliceGVR: {makeSliceCRD("v6e-1x1-slice", "", "v6e", "1x1", "True", "READY", nil)},
		},
	}
	inv, err := discoverInventory(lister, &fakeAPIGroupChecker{groups: map[string]bool{TPUSliceAPIGroupVersion: true}}, discoverOptions{HardwareResolver: testHardwareResolver{}})
	if err != nil {
		t.Fatalf("discoverInventory failed: %v", err)
	}
	if inv.TotalNodes != 1 || inv.ReadyNodes != 0 {
		t.Errorf("cordoned node must be unready: got %d/%d ready", inv.ReadyNodes, inv.TotalNodes)
	}
	if inv.CPUPoolCap == nil || inv.CPUPoolCap.ReadyNodes != 0 || inv.CPUPoolCap.TotalNodes != 1 {
		t.Errorf("expected CPUPoolCap 0/1 ready for cordoned node, got %+v", inv.CPUPoolCap)
	}
	if inv.TPU == nil || inv.TPU.DefaultSliceName != "v6e-1x1-slice" || inv.TPU.MachineType != "ct6e-standard-1t" || inv.TPU.ChipsPerNode != 1 || inv.TPU.NodesPerSlice != 1 {
		t.Errorf("1x1 slice CRD inference failed: %+v", inv.TPU)
	}
}

func TestDiscoverInventory_ExplicitModeSliceVsPartitionTreePrecedence(t *testing.T) {
	t.Parallel()
	node403 := apierrors.NewForbidden(NodeGVR.GroupResource(), "", errors.New("nodes forbidden"))
	tree := unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "partition.tpu.google.com/v1beta1",
		"kind":       "PartitionTree",
		"metadata":   map[string]interface{}{"name": "tpu7x-tree"},
		"status": map[string]interface{}{
			"acceleratorType": "tpu7x",
			"root": map[string]interface{}{
				"topology":    "4x4x4",
				"partitionId": "root-4x4x4",
				"childPartitions": []interface{}{
					map[string]interface{}{"topology": "2x2x1", "partitionId": "child-2x2x1"},
				},
			},
		},
	}}

	// Case 1: Ready Slice anchors TPUInventory ahead of PartitionTree while preserving tree topologies.
	listerReady := &fakeDiscoveryLister{
		errGVR: map[schema.GroupVersionResource]error{NodeGVR: node403},
		byGVR: map[schema.GroupVersionResource][]unstructured.Unstructured{
			TPUSliceGVR:         {makeSliceCRD("ready-2x2x2", "", "tpu7x", "2x2x2", "True", "READY", nil)},
			tpuPartitionTreeGVR: {tree},
		},
	}
	inv, err := discoverInventory(listerReady, &fakeAPIGroupChecker{groups: map[string]bool{TPUSliceAPIGroupVersion: true}}, discoverOptions{HardwareResolver: testHardwareResolver{}})
	if err != nil {
		t.Fatalf("explicit ready-slice discovery failed: %v", err)
	}
	assertExplicitSlicePrecedence(t, inv, "ready-2x2x2", "2x2x2", 2)
	if !slices.Contains(inv.TPU.Topologies, "4x4x4") || !slices.Contains(inv.TPU.Topologies, "2x2x1") {
		t.Errorf("expected PartitionTree topologies merged, got %v", inv.TPU.Topologies)
	}

	// Case 2: Only unready Slice exists -> falls back to PartitionTree.RootTopology.
	listerUnready := &fakeDiscoveryLister{
		errGVR: map[schema.GroupVersionResource]error{NodeGVR: node403},
		byGVR: map[schema.GroupVersionResource][]unstructured.Unstructured{
			TPUSliceGVR:         {makeSliceCRD("unready-2x2x1", "", "tpu7x", "2x2x1", "False", "NotCreated", nil)},
			tpuPartitionTreeGVR: {tree},
		},
	}
	inv2, err := discoverInventory(listerUnready, &fakeAPIGroupChecker{groups: map[string]bool{TPUSliceAPIGroupVersion: true}}, discoverOptions{HardwareResolver: testHardwareResolver{}})
	if err != nil {
		t.Fatalf("explicit fallback discovery failed: %v", err)
	}
	assertExplicitSlicePrecedence(t, inv2, "", "4x4x4", 16)
}

func assertExplicitSlicePrecedence(t *testing.T, inv *Inventory, wantSlice, wantTopo string, wantNodes int) {
	t.Helper()
	if !inv.ExplicitMode || inv.TPU == nil {
		t.Fatalf("expected explicit mode with TPU inventory, got %+v", inv)
	}
	if inv.TPU.DefaultSliceName != wantSlice || inv.TPU.Topology != wantTopo || inv.TPU.NodesPerSlice != wantNodes {
		t.Errorf("got (slice=%q, topo=%q, nodes=%d), want (%q, %q, %d)",
			inv.TPU.DefaultSliceName, inv.TPU.Topology, inv.TPU.NodesPerSlice, wantSlice, wantTopo, wantNodes)
	}
}

func TestDiscoverInventory_MixedPoolDeterminism25Runs(t *testing.T) {
	t.Parallel()
	nodes := []unstructured.Unstructured{
		makeNode("ctrl-1", map[string]string{corev1.LabelInstanceTypeStable: "n2-standard-8", controlPlaneRoleLabel: ""}, map[string]interface{}{"cpu": "8"}, true),
		makeNode("cpu-1", map[string]string{corev1.LabelInstanceTypeStable: "n2-standard-8", GKENodePoolLabel: "worker-cpu"}, map[string]interface{}{"cpu": "8"}, true),
		makeNode("gpu-l4", map[string]string{corev1.LabelInstanceTypeStable: "g2-standard-8", GKENodePoolLabel: "pool-l4", GKEAcceleratorLabel: "nvidia-l4"}, map[string]interface{}{"cpu": "8", "nvidia.com/gpu": "1"}, true),
		makeNode("gpu-h100", map[string]string{corev1.LabelInstanceTypeStable: "g2-standard-8", GKENodePoolLabel: "pool-h100", GKEAcceleratorLabel: "nvidia-h100"}, map[string]interface{}{"cpu": "8", "nvidia.com/gpu": "1"}, true),
		makeNode("tpu-1", map[string]string{corev1.LabelInstanceTypeStable: "tpu7x-standard-4t", tpuSliceTypeLabel: "tpu7x", tpuSliceNameLabel: "slice-b"}, map[string]interface{}{"cpu": "240", "google.com/tpu": "4"}, true),
		makeNode("tpu-2", map[string]string{corev1.LabelInstanceTypeStable: "tpu7x-standard-4t", tpuSliceTypeLabel: "tpu7x", tpuSliceNameLabel: "slice-a"}, map[string]interface{}{"cpu": "240", "google.com/tpu": "4"}, true),
	}
	sliceList := []unstructured.Unstructured{
		makeSliceCRD("slice-b", "", "tpu7x", "2x2x1", "True", "READY", nil),
		makeSliceCRD("slice-a", "", "tpu7x", "2x2x1", "True", "READY", nil),
	}
	trees := []unstructured.Unstructured{
		{Object: map[string]interface{}{
			"apiVersion": "partition.tpu.google.com/v1beta1",
			"kind":       "PartitionTree",
			"metadata":   map[string]interface{}{"name": "tree-z"},
			"status":     map[string]interface{}{"acceleratorType": "tpu7x", "root": map[string]interface{}{"topology": "4x4x4"}},
		}},
		{Object: map[string]interface{}{
			"apiVersion": "partition.tpu.google.com/v1beta1",
			"kind":       "PartitionTree",
			"metadata":   map[string]interface{}{"name": "tree-a"},
			"status":     map[string]interface{}{"acceleratorType": "tpu7x", "root": map[string]interface{}{"topology": "2x2x2"}},
		}},
	}

	var baseline *Inventory
	var baseSummary []string
	for i := 0; i < 25; i++ {
		lister := &fakeDiscoveryLister{
			byGVR: map[schema.GroupVersionResource][]unstructured.Unstructured{
				NodeGVR:             nodes,
				TPUSliceGVR:         sliceList,
				tpuPartitionTreeGVR: trees,
			},
		}
		inv, err := discoverInventory(lister, &fakeAPIGroupChecker{groups: map[string]bool{TPUSliceAPIGroupVersion: true}}, discoverOptions{HardwareResolver: testHardwareResolver{}})
		if err != nil {
			t.Fatalf("run %d failed: %v", i, err)
		}
		summary := inv.summaryLines()
		if i == 0 {
			baseline = inv
			baseSummary = summary
			continue
		}
		if !reflect.DeepEqual(inv, baseline) || !slices.Equal(summary, baseSummary) {
			t.Fatalf("run %d diverged from baseline:\ngot:  %+v\nwant: %+v", i, inv, baseline)
		}
	}
}

func TestDiscoverInventory_MultiPoolTopologiesIntelGPUAndOverflow(t *testing.T) {
	t.Parallel()
	// Two matching primary ct6e-standard-4t GKE pools with different topologies (2x4 and 4x4)
	// must contribute BOTH topologies to inv.TPU.Topologies.
	poolA := makeNode("v6e-a", map[string]string{
		corev1.LabelInstanceTypeStable: "ct6e-standard-4t",
		GKENodePoolLabel:               "pool-a",
		GKETPUAcceleratorLabel:         "tpu-v6e-slice",
		GKETPUTopologyLabel:            "2x4",
	}, map[string]interface{}{"cpu": "120", "google.com/tpu": "4"}, true)
	poolB := makeNode("v6e-b", map[string]string{
		corev1.LabelInstanceTypeStable: "ct6e-standard-4t",
		GKENodePoolLabel:               "pool-b",
		GKETPUAcceleratorLabel:         "tpu-v6e-slice",
		GKETPUTopologyLabel:            "4x4",
	}, map[string]interface{}{"cpu": "120", "google.com/tpu": "4"}, true)
	// Intel GPU node with both whole-device i915 and millicores must report 1 GPU (not 1001).
	intelNode := makeNode("intel-1", map[string]string{
		corev1.LabelInstanceTypeStable: "n2-standard-8",
		GKENodePoolLabel:               "intel-pool",
	}, map[string]interface{}{
		"cpu":                           "8",
		"gpu.intel.com/i915":            "1",
		"gpu.intel.com/millicores":      "1000",
		"gpu.intel.com/i915_monitoring": "1",
	}, true)

	lister := &fakeDiscoveryLister{
		byGVR: map[schema.GroupVersionResource][]unstructured.Unstructured{
			NodeGVR: {poolA, poolB, intelNode},
		},
	}
	inv, err := discoverInventory(lister, nil, discoverOptions{HardwareResolver: testHardwareResolver{}})
	if err != nil {
		t.Fatalf("discoverInventory failed: %v", err)
	}
	if inv.TPU == nil || !slices.Equal(inv.TPU.Topologies, []string{"2x4", "4x4"}) {
		t.Errorf("expected both primary pool topologies [2x4 4x4], got %+v", inv.TPU)
	}
	foundIntel := false
	for _, p := range inv.Pools {
		if p.NodePoolName == "intel-pool" {
			foundIntel = true
			if !p.IsGPU || p.GPUsPerNode != 1 || p.GPUType != "gpu.intel.com/i915" {
				t.Errorf("intel GPU pool = %+v, want 1 GPU of gpu.intel.com/i915", p)
			}
		}
	}
	if !foundIntel {
		t.Errorf("intel-pool missing from discovered pools: %v", inv.PoolNames)
	}
	if chips, ok := parseTopologyChipCount("999999999x999999999x999999999"); ok || chips != 0 {
		t.Errorf("parseTopologyChipCount overflow = (%d, %v), want (0, false)", chips, ok)
	}
}

func TestDiscoverInventory_PartitionTree403NoFallbackAndCordonedTPUSlice(t *testing.T) {
	t.Parallel()
	// Cordoned TPU slice node (Ready=True, unschedulable=true) must mark its slice not ready.
	cordonedTPU := makeNodeWithSpec("tpu-cordoned", map[string]string{
		corev1.LabelInstanceTypeStable: "tpu7x-standard-4t",
		tpuSliceTypeLabel:              "tpu7x",
		tpuSliceNameLabel:              "cordoned-slice",
	}, map[string]interface{}{"cpu": "240", "google.com/tpu": "4"}, true, true, nil)

	lister := &fakeDiscoveryLister{
		byGVR: map[schema.GroupVersionResource][]unstructured.Unstructured{
			NodeGVR:     {cordonedTPU},
			TPUSliceGVR: {makeSliceCRD("cordoned-slice", "", "tpu7x", "2x2x1", "True", "READY", nil)},
		},
		errGVR: map[schema.GroupVersionResource]error{
			tpuPartitionTreeGVR: apierrors.NewForbidden(tpuPartitionTreeGVR.GroupResource(), "", errors.New("forbidden")),
		},
	}
	inv, err := discoverInventory(lister, &fakeAPIGroupChecker{groups: map[string]bool{TPUSliceAPIGroupVersion: true}}, discoverOptions{HardwareResolver: testHardwareResolver{}})
	if err != nil {
		t.Fatalf("discoverInventory failed: %v", err)
	}
	if slices.Contains(lister.calls, tpuPartitionTreeV1Beta1GVR) {
		t.Errorf("PartitionTree 403 must not fall back to v1beta1; calls=%v", lister.calls)
	}
	if inv.TPU == nil || inv.TPU.DefaultSliceName != "" || inv.TPU.ReadyTPUNodes != 0 {
		t.Errorf("cordoned TPU slice node must not be selected as ready default slice: %+v", inv.TPU)
	}
	if len(inv.Slices) != 1 || inv.Slices[0].Ready {
		t.Errorf("expected cordoned-slice Ready=false, got %+v", inv.Slices)
	}

	// Untyped primary TPU node with topology must keep its topology in inv.TPU.Topologies
	// even after applyDefaultSlice backfills tpu.TPUType and tpu.MachineType from a Slice CRD.
	untypedNode := makeNode("untyped-tpu", map[string]string{
		tpuSliceTopologyLabel: "2x2",
	}, map[string]interface{}{"cpu": "64", "google.com/tpu": "4"}, true)
	listerUntyped := &fakeDiscoveryLister{
		byGVR: map[schema.GroupVersionResource][]unstructured.Unstructured{
			NodeGVR:     {untypedNode},
			TPUSliceGVR: {makeSliceCRD("v5e-slice", "", "v5e", "2x4", "False", "NotCreated", nil)},
		},
	}
	invUntyped, err := discoverInventory(listerUntyped, &fakeAPIGroupChecker{groups: map[string]bool{TPUSliceAPIGroupVersion: true}}, discoverOptions{HardwareResolver: testHardwareResolver{}})
	if err != nil {
		t.Fatalf("untyped primary pool discovery failed: %v", err)
	}
	if invUntyped.TPU == nil || !slices.Equal(invUntyped.TPU.Topologies, []string{"2x2", "2x4"}) || invUntyped.TPU.Topology != "2x2" {
		t.Errorf("untyped primary pool topology lost after applyDefaultSlice: %+v", invUntyped.TPU)
	}
}

func TestDiscoverInventory_NonRBACNodeErrorFailsFast(t *testing.T) {
	t.Parallel()
	errs := []error{
		errors.New("dial tcp 10.0.0.1:443: connect: connection refused"),
		&url.Error{Op: "Get", URL: "https://10.0.0.1/api/v1/nodes", Err: errors.New("403 Forbidden")},
	}
	for _, nodeErr := range errs {
		lister := &fakeDiscoveryLister{errGVR: map[schema.GroupVersionResource]error{NodeGVR: nodeErr}}
		inv, err := discoverInventory(lister, nil, discoverOptions{})
		if err == nil || inv != nil {
			t.Fatalf("discoverInventory(nodeErr=%v) = (%+v, %v), want error without ExplicitMode", nodeErr, inv, err)
		}
	}
}

func TestDiscoverInventory_IntelGPUMetadataOnlyAndFallbackKeys(t *testing.T) {
	t.Parallel()
	metadataOnly := makeNode("intel-meta", map[string]string{
		corev1.LabelInstanceTypeStable: "n2-standard-8",
		GKENodePoolLabel:               "intel-meta-pool",
	}, map[string]interface{}{
		"cpu":                           "8",
		"gpu.intel.com/millicores":      "1000",
		"gpu.intel.com/i915_monitoring": "1",
		"gpu.intel.com/memory.max":      "16Gi",
		"gpu.intel.com/tiles":           "2",
	}, true)
	customKey := makeNode("intel-custom", map[string]string{
		corev1.LabelInstanceTypeStable: "n2-standard-8",
		GKENodePoolLabel:               "intel-custom-pool",
	}, map[string]interface{}{
		"cpu":                      "8",
		"gpu.intel.com/millicores": "1000",
		"gpu.intel.com/tiles":      "2",
		"gpu.intel.com/custom-gpu": "2",
	}, true)

	inv, err := discoverInventory(&fakeDiscoveryLister{
		byGVR: map[schema.GroupVersionResource][]unstructured.Unstructured{NodeGVR: {metadataOnly, customKey}},
	}, nil, discoverOptions{})
	if err != nil {
		t.Fatalf("discoverInventory failed: %v", err)
	}
	var foundMeta, foundCustom bool
	for _, p := range inv.Pools {
		switch p.NodePoolName {
		case "intel-meta-pool":
			foundMeta = true
			if p.IsGPU || p.GPUsPerNode != 0 {
				t.Errorf("metadata-only Intel pool misclassified as GPU: %+v", p)
			}
		case "intel-custom-pool":
			foundCustom = true
			if !p.IsGPU || p.GPUsPerNode != 2 || p.GPUType != "gpu.intel.com/custom-gpu" {
				t.Errorf("custom Intel GPU pool = %+v, want 2 of gpu.intel.com/custom-gpu", p)
			}
		}
	}
	if !foundMeta || !foundCustom {
		t.Errorf("missing expected Intel pools (foundMeta=%v foundCustom=%v): %v", foundMeta, foundCustom, inv.PoolNames)
	}
}

func TestIsBetterTPUPool_RankingOrder(t *testing.T) {
	t.Parallel()
	// Healthy 4/4 TPU pool must beat a mostly-drained 1/8 TPU pool.
	degraded := PoolCapacity{MachineType: "ct6e-standard-4t", TotalNodes: 8, ReadyNodes: 1}
	healthy := PoolCapacity{MachineType: "ct6e-standard-8t", TotalNodes: 4, ReadyNodes: 4}
	if !isBetterTPUPool("pool-healthy", healthy, "pool-degraded", &degraded) {
		t.Errorf("expected healthy 4/4 TPU pool to beat degraded 1/8 TPU pool")
	}
	ctrl := PoolCapacity{MachineType: "ct6e-standard-4t", TotalNodes: 8, ReadyNodes: 8, IsControlPlane: true}
	if !isBetterTPUPool("pool-worker", degraded, "pool-ctrl", &ctrl) {
		t.Errorf("expected worker TPU pool to beat control-plane TPU pool")
	}
}

func TestDiscoverInventory_Day2TPUPoolRankingAndTerminatingObjects(t *testing.T) {
	t.Parallel()
	// Terminating Node, Slice, and PartitionTree (metadata.deletionTimestamp set) must not be ready/active.
	const deletionTS = "2026-11-23T00:00:00Z"
	termNode := makeNode("tpu-term", map[string]string{
		corev1.LabelInstanceTypeStable: "tpu7x-standard-4t",
		tpuSliceTypeLabel:              "tpu7x",
	}, map[string]interface{}{"cpu": "240", "google.com/tpu": "4"}, true)
	termNode.Object["metadata"].(map[string]interface{})["deletionTimestamp"] = deletionTS

	termSlice := makeSliceCRD("slice-term", "", "tpu7x", "2x2x2", "True", "READY", nil)
	termSlice.Object["metadata"].(map[string]interface{})["deletionTimestamp"] = deletionTS

	termTree := unstructured.Unstructured{Object: map[string]interface{}{
		"metadata": map[string]interface{}{"name": "tree-term", "deletionTimestamp": deletionTS},
		"status":   map[string]interface{}{"partitionId": "pod1_r1_4x4x4_1"},
	}}
	liveTree := unstructured.Unstructured{Object: map[string]interface{}{
		"metadata": map[string]interface{}{"name": "tree-live"},
		"status":   map[string]interface{}{"partitionId": "pod1_r1_4x4x4_1"},
	}}

	inv, err := discoverInventory(&fakeDiscoveryLister{
		byGVR: map[schema.GroupVersionResource][]unstructured.Unstructured{
			NodeGVR:             {termNode},
			TPUSliceGVR:         {termSlice},
			tpuPartitionTreeGVR: {termTree, liveTree},
		},
	}, &fakeAPIGroupChecker{groups: map[string]bool{TPUSliceAPIGroupVersion: true}}, discoverOptions{HardwareResolver: testHardwareResolver{}})
	if err != nil {
		t.Fatalf("discoverInventory failed: %v", err)
	}
	if inv.ReadyNodes != 0 || inv.TPU == nil || inv.TPU.ReadyTPUNodes != 0 || inv.TPU.DefaultSliceName != "" {
		t.Errorf("terminating node/slice must not be ready or default: ReadyNodes=%d TPU=%+v", inv.ReadyNodes, inv.TPU)
	}
	if len(inv.Slices) != 1 || inv.Slices[0].Ready {
		t.Errorf("terminating slice must have Ready=false, got %+v", inv.Slices)
	}
	if len(inv.PartitionTrees) != 1 || inv.PartitionTrees[0].Name != "tree-live" || inv.PartitionTrees[0].RootTopology != "4x4x4" {
		t.Errorf("expected only live underscore PartitionTree with 4x4x4, got %+v", inv.PartitionTrees)
	}
}

func TestDiscoverInventory_MultiShape8tPoolAndSingleChipPartitionTree(t *testing.T) {
	t.Parallel()
	// 1. ct6e-standard-8t pool (without node slice-name labels) must reject a 2x2 slice (4 chips)
	// while selecting a ready 2x4 v6e Slice CRD and computing NodesPerSlice=1 using 8 chips/node.
	node8t := makeNode("v6e-8t-0", map[string]string{
		corev1.LabelInstanceTypeStable: "ct6e-standard-8t",
		tpuSliceTypeLabel:              "v6e",
	}, map[string]interface{}{"cpu": "120", "google.com/tpu": "8"}, true)
	inv8t, err := discoverInventory(&fakeDiscoveryLister{
		byGVR: map[schema.GroupVersionResource][]unstructured.Unstructured{
			NodeGVR: {node8t},
			TPUSliceGVR: {
				makeSliceCRD("a-slice-2x2", "", "v6e", "2x2", "True", "READY", nil),
				makeSliceCRD("b-slice-2x4", "", "v6e", "2x4", "True", "READY", nil),
			},
		},
	}, &fakeAPIGroupChecker{groups: map[string]bool{TPUSliceAPIGroupVersion: true}}, discoverOptions{HardwareResolver: testHardwareResolver{}})
	if err != nil {
		t.Fatalf("discoverInventory(8t) failed: %v", err)
	}
	if inv8t.TPU == nil || inv8t.TPU.DefaultSliceName != "b-slice-2x4" || inv8t.TPU.ChipsPerNode != 8 || inv8t.TPU.NodesPerSlice != 1 {
		t.Fatalf("8t pool slice matching = %+v, want DefaultSliceName=b-slice-2x4 ChipsPerNode=8 NodesPerSlice=1", inv8t.TPU)
	}

	// 2. Explicit-mode 1x1 and 1x1x1 PartitionTrees (no nodes, no slices) must infer 1t host shapes.
	forbiddenNodes := apierrors.NewForbidden(NodeGVR.GroupResource(), "", errors.New("forbidden"))
	for _, tc := range []struct {
		tpuType, topo, wantMachine string
	}{
		{"v6e", "1x1", "ct6e-standard-1t"},
		{"tpu7x", "1x1x1", "tpu7x-standard-1t"},
	} {
		pt := unstructured.Unstructured{Object: map[string]interface{}{
			"metadata": map[string]interface{}{"name": "pt-" + tc.tpuType},
			"status":   map[string]interface{}{"acceleratorType": tc.tpuType, "root": map[string]interface{}{"topology": tc.topo}},
		}}
		invPT, err := discoverInventory(&fakeDiscoveryLister{
			byGVR:  map[schema.GroupVersionResource][]unstructured.Unstructured{tpuPartitionTreeGVR: {pt}},
			errGVR: map[schema.GroupVersionResource]error{NodeGVR: forbiddenNodes},
		}, &fakeAPIGroupChecker{groups: map[string]bool{TPUSliceAPIGroupVersion: true}}, discoverOptions{HardwareResolver: testHardwareResolver{}})
		if err != nil {
			t.Fatalf("discoverInventory(pt %s) failed: %v", tc.tpuType, err)
		}
		if invPT.TPU == nil || invPT.TPU.MachineType != tc.wantMachine || invPT.TPU.ChipsPerNode != 1 || invPT.TPU.NodesPerSlice != 1 {
			t.Errorf("single-chip PartitionTree(%s/%s) = %+v, want machine=%s chips=1 nodes=1", tc.tpuType, tc.topo, invPT.TPU, tc.wantMachine)
		}
	}
}

func TestDiscoverInventory_SingleHost1tAnd8tSliceRejection(t *testing.T) {
	t.Parallel()
	// Single-host 8t pool must reject multi-host 4x4 while keeping 2x4.
	node8t := makeNode("v6e-8t-0", map[string]string{
		corev1.LabelInstanceTypeStable: "ct6e-standard-8t",
		tpuSliceTypeLabel:              "v6e",
	}, map[string]interface{}{"cpu": "120", "google.com/tpu": "8"}, true)
	inv8t, err := discoverInventory(&fakeDiscoveryLister{
		byGVR: map[schema.GroupVersionResource][]unstructured.Unstructured{
			NodeGVR: {node8t},
			TPUSliceGVR: {
				makeSliceCRD("a-slice-4x4", "", "v6e", "4x4", "True", "READY", nil),
				makeSliceCRD("b-slice-2x4", "", "v6e", "2x4", "True", "READY", nil),
			},
		},
	}, &fakeAPIGroupChecker{groups: map[string]bool{TPUSliceAPIGroupVersion: true}}, discoverOptions{HardwareResolver: testHardwareResolver{}})
	if err != nil || inv8t.TPU == nil || inv8t.TPU.DefaultSliceName != "b-slice-2x4" {
		t.Fatalf("8t pool = (%+v, %v), want b-slice-2x4 (rejecting 4x4)", inv8t, err)
	}

	// Single-chip 1t pool must reject multi-chip 2x4.
	node1t := makeNode("v6e-1t-0", map[string]string{
		corev1.LabelInstanceTypeStable: "ct6e-standard-1t",
		tpuSliceTypeLabel:              "v6e",
	}, map[string]interface{}{"cpu": "24", "google.com/tpu": "1"}, true)
	inv1t, err := discoverInventory(&fakeDiscoveryLister{
		byGVR: map[schema.GroupVersionResource][]unstructured.Unstructured{
			NodeGVR:     {node1t},
			TPUSliceGVR: {makeSliceCRD("slice-2x4", "", "v6e", "2x4", "True", "READY", nil)},
		},
	}, &fakeAPIGroupChecker{groups: map[string]bool{TPUSliceAPIGroupVersion: true}}, discoverOptions{HardwareResolver: testHardwareResolver{}})
	if err != nil || inv1t.TPU == nil || inv1t.TPU.DefaultSliceName != "" {
		t.Fatalf("1t pool = (%+v, %v), want empty DefaultSliceName (rejecting 2x4)", inv1t, err)
	}
}

func TestDiscoverInventory_ObservedSelectorLabelsAndGPUResourceNames(t *testing.T) {
	t.Parallel()
	migNode := makeNode("mig-0", map[string]string{
		corev1.LabelInstanceTypeStable: "a3-mig-host",
		nvidiaGPUProductLabel:          "NVIDIA-A100-SXM4-80GB",
	}, map[string]interface{}{
		"cpu":                    "64",
		"nvidia.com/mig-1g.10gb": "2",
		"nvidia.com/mig-3g.40gb": "1",
	}, true)
	amdNode := makeNode("amd-0", map[string]string{
		corev1.LabelInstanceTypeStable: "mi300x-node",
	}, map[string]interface{}{
		"cpu":         "128",
		"amd.com/gpu": "8",
	}, true)

	inv, err := discoverInventory(&fakeDiscoveryLister{
		byGVR: map[schema.GroupVersionResource][]unstructured.Unstructured{
			NodeGVR: {migNode, amdNode},
		},
	}, &fakeAPIGroupChecker{}, discoverOptions{HardwareResolver: testHardwareResolver{}})
	if err != nil {
		t.Fatalf("discoverInventory failed: %v", err)
	}
	assertObservedGPUPool(t, inv, "a3-mig-host", 2, "nvidia.com/mig-1g.10gb", "a3-mig-host", "NVIDIA-A100-SXM4-80GB")
	assertObservedGPUPool(t, inv, "mi300x-node", 8, "amd.com/gpu", "mi300x-node", "")
}

func assertObservedGPUPool(t *testing.T, inv *Inventory, machineType string, wantGPUs int, wantRes, wantInst, wantProd string) {
	t.Helper()
	for _, p := range inv.Pools {
		if p.MachineType != machineType {
			continue
		}
		if p.GPUsPerNode != wantGPUs || p.GPUResourceName != wantRes || p.InstanceTypeLabel != wantInst || p.GPUProductLabel != wantProd {
			t.Errorf("pool %q = %+v, want gpus=%d res=%q inst=%q prod=%q", machineType, p, wantGPUs, wantRes, wantInst, wantProd)
		}
		return
	}
	t.Fatalf("missing pool %q in %+v", machineType, inv.Pools)
}

func TestObservedLabel_ConflictAndMissingClearValue(t *testing.T) {
	t.Parallel()
	var conflict observedLabel
	conflict.observe("a")
	conflict.observe("b")
	if got := conflict.resolved(); got != "" {
		t.Errorf("conflicting observedLabel.resolved() = %q, want empty", got)
	}
	var missing observedLabel
	missing.observe("a")
	missing.observe("")
	if got := missing.resolved(); got != "" {
		t.Errorf("partial observedLabel.resolved() = %q, want empty", got)
	}
}

func TestIsNotFoundOrNoMatchErrorAndFirstNonEmpty(t *testing.T) {
	t.Parallel()
	gr := schema.GroupResource{Group: "jobset.x-k8s.io", Resource: "jobsets"}
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "typed_not_found", err: apierrors.NewNotFound(gr, "j1"), want: true},
		{name: "wrapped_typed_forbidden", err: fmt.Errorf("lookup failed: %w", apierrors.NewForbidden(gr, "j1", errors.New("could not find the requested resource"))), want: false},
		{name: "typed_no_match", err: &meta.NoResourceMatchError{PartialResource: TPUSliceGVR}, want: true},
		{name: "typed_no_kind_match", err: &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "jobset.x-k8s.io", Kind: "JobSet"}}, want: true},
		{name: "typed_forbidden_with_misleading_msg", err: apierrors.NewForbidden(gr, "j1", errors.New("could not find the requested resource")), want: false},
		{name: "url_error_with_fallback_phrase", err: &url.Error{Op: "Get", URL: "https://apiserver", Err: errors.New("the server could not find the requested resource")}, want: false},
		{name: "kubectl_not_found_stderr", err: errors.New(`Error from server (NotFound): jobsets.jobset.x-k8s.io "j1" not found`), want: true},
		{name: "kubectl_forbidden_with_misleading_msg", err: errors.New(`Error from server (Forbidden): the server could not find the requested resource`), want: false},
		{name: "kubectl_internal_error_with_no_matches_phrase", err: errors.New(`Error from server (InternalError): no matches for kind "JobSet"`), want: false},
		{name: "kubectl_no_resource_type", err: errors.New(`error: the server doesn't have a resource type "jobsets"`), want: true},
		{name: "kubectl_no_matches_for_kind", err: errors.New(`no matches for kind "JobSet" in version "jobset.x-k8s.io/v1alpha2"`), want: true},
		{name: "kubectl_could_not_find_resource", err: errors.New(`the server could not find the requested resource`), want: true},
		{name: "forbidden_on_resource_named_notfound", err: errors.New(`Error from server (Forbidden): jobs.batch "job-notfound" is forbidden`), want: false},
		{name: "missing_exec_plugin_not_found", err: errors.New(`exec: "gke-gcloud-auth-plugin": executable file not found in $PATH`), want: false},
		{name: "generic_error", err: errors.New("connection refused"), want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsNotFoundOrNoMatchError(tc.err); got != tc.want {
				t.Errorf("IsNotFoundOrNoMatchError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
	if isNoMatchError(apierrors.NewNotFound(gr, "j1")) {
		t.Errorf("isNoMatchError must return false for object-level 404 NotFound")
	}
	if !isNoMatchError(apierrors.NewNotFound(gr, "the server could not find the requested resource")) {
		t.Errorf("isNoMatchError must return true for missing-CRD 404 StatusError")
	}
	if !isNoMatchError(&meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "jobset.x-k8s.io", Kind: "JobSet"}}) {
		t.Errorf("isNoMatchError must return true for *meta.NoKindMatchError")
	}
	if got := firstNonEmpty("", "   ", "  first  ", "second"); got != "first" {
		t.Errorf("firstNonEmpty = %q, want first", got)
	}
	if got := firstNonEmpty("", " "); got != "" {
		t.Errorf("firstNonEmpty(blank) = %q, want empty", got)
	}
}

func TestDiscoverInventory_MIGPoolSplitAndRoleFlags(t *testing.T) {
	t.Parallel()
	mig1g := makeNode("gpu-mig-1g", map[string]string{
		corev1.LabelInstanceTypeStable: "a2-highgpu-1g",
		nvidiaGPUProductLabel:          "NVIDIA-A100-SXM4-40GB",
	}, map[string]interface{}{"cpu": "12", "nvidia.com/mig-1g.5gb": "7"}, true)
	mig3g := makeNode("gpu-mig-3g", map[string]string{
		corev1.LabelInstanceTypeStable: "a2-highgpu-1g",
		nvidiaGPUProductLabel:          "NVIDIA-A100-SXM4-40GB",
	}, map[string]interface{}{"cpu": "12", "nvidia.com/mig-3g.20gb": "2"}, true)
	ctrlNode := makeNode("ctrl-1", map[string]string{
		corev1.LabelInstanceTypeStable: "n2-standard-8",
		controlPlaneRoleLabel:          "",
	}, map[string]interface{}{"cpu": "8"}, true)
	sysNode := makeNodeWithSpec("sys-1", map[string]string{
		corev1.LabelInstanceTypeStable: "n2-standard-8",
		GKENodePoolLabel:               "addons",
	}, map[string]interface{}{"cpu": "8"}, true, false, []interface{}{
		map[string]interface{}{"key": "CriticalAddonsOnly", "value": "true", "effect": "NoSchedule"},
	})

	lister := &fakeDiscoveryLister{
		byGVR: map[schema.GroupVersionResource][]unstructured.Unstructured{
			NodeGVR: {mig1g, mig3g, ctrlNode, sysNode},
		},
	}
	inv, err := discoverInventory(lister, nil, discoverOptions{HardwareResolver: testHardwareResolver{}})
	if err != nil {
		t.Fatalf("discoverInventory() err = %v", err)
	}
	migRes := map[string]int{}
	sawCtrl, sawSys := false, false
	for _, p := range inv.Pools {
		if p.IsGPU {
			migRes[p.GPUResourceName] = p.GPUsPerNode
		}
		if p.IsControlPlane {
			sawCtrl = true
		}
		if p.IsSystemPool {
			sawSys = true
		}
	}
	if migRes["nvidia.com/mig-1g.5gb"] != 7 || migRes["nvidia.com/mig-3g.20gb"] != 2 {
		t.Errorf("heterogeneous MIG pools were not split by gpuResourceName: got %v", migRes)
	}
	if !sawCtrl || !sawSys {
		t.Errorf("expected IsControlPlane and IsSystemPool flags to be populated, got sawCtrl=%v sawSys=%v", sawCtrl, sawSys)
	}
}

func TestIsGPUResourceName(t *testing.T) {
	t.Parallel()
	cases := []struct {
		key  string
		want bool
	}{
		{"nvidia.com/gpu", true},
		{"nvidia.com/mig-1g.5gb", true},
		{"amd.com/gpu", true},
		{"gpu.intel.com/i915", true},
		{"gpu.intel.com/xe", true},
		{"gpu.intel.com/millicores", false},
		{"gpu.intel.com/tiles", false},
		{"gpu.intel.com/memory.max", false},
		{"gpu.intel.com/i915_monitoring", false},
		{"google.com/tpu", false},
		{"cpu", false},
	}
	for _, tc := range cases {
		if got := isGPUResourceName(tc.key); got != tc.want {
			t.Errorf("isGPUResourceName(%q) = %v, want %v", tc.key, got, tc.want)
		}
	}
}

func TestDiscoverInventory_GKEAccelLabelTerminatingSliceAndExplicitNoMatch(t *testing.T) {
	t.Parallel()
	migNode := makeNode("mig-only", map[string]string{
		corev1.LabelInstanceTypeStable: "a2-highgpu-1g",
		GKENodePoolLabel:               "mig-pool",
		nvidiaGPUProductLabel:          "NVIDIA-A100-SXM4-40GB",
	}, map[string]interface{}{"cpu": "12", "nvidia.com/mig-1g.5gb": "7"}, true)
	gkeNode := makeNode("gke-gpu", map[string]string{
		corev1.LabelInstanceTypeStable: "g2-standard-8",
		GKENodePoolLabel:               "l4-pool",
		GKEAcceleratorLabel:            "nvidia-l4",
	}, map[string]interface{}{"cpu": "8", "nvidia.com/gpu": "1"}, true)

	termSlice := makeSliceCRD("term-slice", "", "tpu7x", "2x2x1", "True", "Ready", nil)
	termSlice.Object["metadata"].(map[string]interface{})["deletionTimestamp"] = "2026-11-25T10:00:00Z"

	inv, err := discoverInventory(&fakeDiscoveryLister{
		byGVR: map[schema.GroupVersionResource][]unstructured.Unstructured{
			NodeGVR:     {migNode, gkeNode},
			TPUSliceGVR: {termSlice},
		},
	}, &fakeAPIGroupChecker{groups: map[string]bool{TPUSliceAPIGroupVersion: true}}, discoverOptions{
		LabelSchemeOverride: SchemeTPUSlice,
		HardwareResolver:    testHardwareResolver{},
	})
	if err != nil {
		t.Fatalf("discoverInventory() err = %v", err)
	}
	for _, p := range inv.Pools {
		if p.NodePoolName == "mig-pool" && p.GKEAcceleratorLabel != "" {
			t.Errorf("mig-pool without GKE accelerator label must have empty GKEAcceleratorLabel, got %q", p.GKEAcceleratorLabel)
		}
		if p.NodePoolName == "l4-pool" && p.GKEAcceleratorLabel != "nvidia-l4" {
			t.Errorf("l4-pool GKEAcceleratorLabel = %q, want nvidia-l4", p.GKEAcceleratorLabel)
		}
	}
	if len(inv.Slices) != 1 || inv.Slices[0].Ready || inv.Slices[0].State != "Terminating" {
		t.Errorf("terminating slice = %+v, want Ready=false State=Terminating", inv.Slices)
	}

	// ExplicitMode + SchemeTPUSlice + NoMatch on Slice CRDs must set SliceInventoryUnavailable = true.
	explicitInv, err := discoverInventory(&fakeDiscoveryLister{
		errGVR: map[schema.GroupVersionResource]error{
			NodeGVR:            apierrors.NewForbidden(NodeGVR.GroupResource(), "", errors.New("denied")),
			TPUSliceGVR:        apierrors.NewNotFound(TPUSliceGVR.GroupResource(), "the server could not find the requested resource"),
			TPUSliceV1Beta1GVR: apierrors.NewNotFound(TPUSliceV1Beta1GVR.GroupResource(), "the server could not find the requested resource"),
		},
	}, nil, discoverOptions{LabelSchemeOverride: SchemeTPUSlice, HardwareResolver: testHardwareResolver{}})
	if err != nil {
		t.Fatalf("discoverInventory(explicit NoMatch) err = %v", err)
	}
	if !explicitInv.SliceInventoryUnavailable {
		t.Errorf("expected SliceInventoryUnavailable=true when ExplicitMode+tpu-slice gets NoMatch on Slice CRDs")
	}
}

func TestDiscoverInventory_TimeSlicedGPUAndObservedGKETPULabel(t *testing.T) {
	t.Parallel()
	if !isGPUResourceName("nvidia.com/gpu.shared") {
		t.Errorf("isGPUResourceName(nvidia.com/gpu.shared) = false, want true")
	}

	sharedGPUNode := makeNode("gpu-shared-0", map[string]string{
		corev1.LabelInstanceTypeStable: "g2-standard-12",
		nvidiaGPUProductLabel:          "NVIDIA-L4-SHARED",
		GKENodePoolLabel:               "shared-l4-pool",
	}, map[string]interface{}{"cpu": "12", "memory": "48Gi", "nvidia.com/gpu.shared": "4"}, true)

	ct5lNode := makeNode("tpu-ct5l-0", map[string]string{
		corev1.LabelInstanceTypeStable: "ct5l-hightpu-8t",
		GKETPUAcceleratorLabel:         "tpu-v5-lite-device",
		GKETPUTopologyLabel:            "2x4",
		GKENodePoolLabel:               "v5e-pool",
	}, map[string]interface{}{"cpu": "224", "memory": "400Gi", "google.com/tpu": "8"}, true)

	inv, err := discoverInventory(&fakeDiscoveryLister{
		byGVR: map[schema.GroupVersionResource][]unstructured.Unstructured{
			NodeGVR: {sharedGPUNode, ct5lNode},
		},
	}, nil, discoverOptions{HardwareResolver: testHardwareResolver{}})
	if err != nil {
		t.Fatalf("discoverInventory() err = %v", err)
	}
	var checkedShared, checkedCT5L bool
	for _, p := range inv.Pools {
		switch p.NodePoolName {
		case "shared-l4-pool":
			checkedShared = true
			if !p.IsGPU || p.GPUsPerNode != 4 || p.GPUResourceName != "nvidia.com/gpu.shared" {
				t.Errorf("shared-l4-pool = %+v, want IsGPU=true GPUsPerNode=4 GPUResourceName=nvidia.com/gpu.shared", p)
			}
		case "v5e-pool":
			checkedCT5L = true
			if !p.IsTPU || p.GKETPUAcceleratorLabel != "tpu-v5-lite-device" {
				t.Errorf("v5e-pool = %+v, want IsTPU=true GKETPUAcceleratorLabel=tpu-v5-lite-device", p)
			}
		}
	}
	if !checkedShared || !checkedCT5L {
		t.Fatalf("missing expected pools (checkedShared=%v checkedCT5L=%v): %+v", checkedShared, checkedCT5L, inv.Pools)
	}
}

func TestDiscoverInventory_NodesNotReadySliceStateAndPoolComparator(t *testing.T) {
	t.Parallel()
	// Downgrading a Ready Slice CR because of NotReady nodes must update State to NodesNotReady (ready/expected).
	degradedSlice := makeSliceCRD("s-degraded", "", "tpu7x", "2x2x4", "True", "SliceReady", nil)
	nodes := []unstructured.Unstructured{
		makeNode("n0", map[string]string{tpuSliceNameLabel: "s-degraded", tpuSliceTypeLabel: "tpu7x"}, map[string]interface{}{"google.com/tpu": "4"}, true),
		makeNode("n1", map[string]string{tpuSliceNameLabel: "s-degraded", tpuSliceTypeLabel: "tpu7x"}, map[string]interface{}{"google.com/tpu": "4"}, true),
		makeNode("n2", map[string]string{tpuSliceNameLabel: "s-degraded", tpuSliceTypeLabel: "tpu7x"}, map[string]interface{}{"google.com/tpu": "4"}, true),
		makeNode("n3", map[string]string{tpuSliceNameLabel: "s-degraded", tpuSliceTypeLabel: "tpu7x"}, map[string]interface{}{"google.com/tpu": "4"}, false),
	}
	sliceInv, err := discoverInventory(&fakeDiscoveryLister{
		byGVR: map[schema.GroupVersionResource][]unstructured.Unstructured{
			NodeGVR:     nodes,
			TPUSliceGVR: {degradedSlice},
		},
	}, &fakeAPIGroupChecker{groups: map[string]bool{TPUSliceAPIGroupVersion: true}}, discoverOptions{HardwareResolver: testHardwareResolver{}})
	if err != nil {
		t.Fatalf("discoverInventory(degraded slice) err = %v", err)
	}
	if len(sliceInv.Slices) != 1 || sliceInv.Slices[0].Ready || sliceInv.Slices[0].State != "NodesNotReady (3/4)" {
		t.Errorf("degraded slice = %+v, want Ready=false State=\"NodesNotReady (3/4)\"", sliceInv.Slices)
	}

	// Unified pool preference comparator: non-control-plane > usable accel > non-system > ReadyNodes.
	ctrlReady := PoolCapacity{IsControlPlane: true, ReadyNodes: 1}
	workerUnready := PoolCapacity{IsControlPlane: false, ReadyNodes: 0}
	if !isBetterPool("worker", workerUnready, "ctrl", ctrlReady) {
		t.Errorf("non-control-plane worker must outrank ready control-plane node")
	}
	if top := topPreferredPools([]PoolCapacity{ctrlReady, workerUnready}); len(top) != 1 || top[0].IsControlPlane {
		t.Errorf("topPreferredPools = %+v, want single worker pool", top)
	}
	brokenWorkerGPU := PoolCapacity{IsGPU: true, GPUsPerNode: 0, ReadyNodes: 1}
	healthySysGPU := PoolCapacity{IsGPU: true, GPUsPerNode: 4, IsSystemPool: true, ReadyNodes: 1}
	if !isBetterPool("sys-gpu", healthySysGPU, "broken-gpu", brokenWorkerGPU) {
		t.Errorf("healthy system GPU pool must outrank broken 0-GPU worker pool")
	}

	// Node-derived slice (nodes-200 / slices-403) with NotReady node must populate NodesNotReady State.
	derivedNodes := []unstructured.Unstructured{
		makeNode("dn0", map[string]string{tpuSliceNameLabel: "s-node-only", tpuSliceTypeLabel: "tpu7x"}, map[string]interface{}{"google.com/tpu": "4"}, true),
		makeNode("dn1", map[string]string{tpuSliceNameLabel: "s-node-only", tpuSliceTypeLabel: "tpu7x"}, map[string]interface{}{"google.com/tpu": "4"}, false),
	}
	derivedInv, err := discoverInventory(&fakeDiscoveryLister{
		byGVR:  map[schema.GroupVersionResource][]unstructured.Unstructured{NodeGVR: derivedNodes},
		errGVR: map[schema.GroupVersionResource]error{TPUSliceGVR: apierrors.NewForbidden(TPUSliceGVR.GroupResource(), "", errors.New("denied"))},
	}, &fakeAPIGroupChecker{groups: map[string]bool{TPUSliceAPIGroupVersion: true}}, discoverOptions{HardwareResolver: testHardwareResolver{}})
	if err != nil {
		t.Fatalf("discoverInventory(node-derived degraded slice) err = %v", err)
	}
	if len(derivedInv.Slices) != 1 || derivedInv.Slices[0].Ready || derivedInv.Slices[0].State != "NodesNotReady (1/2)" {
		t.Errorf("node-derived degraded slice = %+v, want Ready=false State=\"NodesNotReady (1/2)\"", derivedInv.Slices)
	}
}

func TestPoolCapacity_HasUsableCapacity(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		pool PoolCapacity
		want bool
	}{
		{name: "tpu_with_chips", pool: PoolCapacity{IsTPU: true, TPUsPerNode: 4}, want: true},
		{name: "tpu_zero_chips", pool: PoolCapacity{IsTPU: true, TPUsPerNode: 0}, want: false},
		{name: "gpu_with_chips", pool: PoolCapacity{IsGPU: true, GPUsPerNode: 8}, want: true},
		{name: "gpu_zero_chips", pool: PoolCapacity{IsGPU: true, GPUsPerNode: 0}, want: false},
		{name: "cpu_pool", pool: PoolCapacity{AllocatableCPUMilli: 4000}, want: true},
	}
	for _, tc := range cases {
		if got := tc.pool.hasUsableCapacity(); got != tc.want {
			t.Errorf("%s: hasUsableCapacity() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestDiscoverInventory_OmittedTopologyAndAmbiguousSliceDoNotFabricate4t(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		spec        map[string]interface{}
		wantMachine string
		wantChips   int
	}{
		{"v6e_omitted_topo", map[string]interface{}{"type": "v6e"}, "", 0},
		{"tpu7x_omitted_topo", map[string]interface{}{"type": "tpu7x"}, "", 0},
		{"v6e_ambiguous_2x4", map[string]interface{}{"type": "v6e", "topology": "2x4"}, "", 0},
		{"v5p_omitted_topo_single_host", map[string]interface{}{"type": "v5p"}, "ct5p-hightpu-4t", 4},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sliceObj := unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": "s-" + tc.name},
					"spec":     tc.spec,
					"status": map[string]interface{}{
						"conditions": []interface{}{
							map[string]interface{}{"type": "Ready", "status": "True", "reason": "READY"},
						},
					},
				},
			}
			inv, err := discoverInventory(&fakeDiscoveryLister{
				byGVR:  map[schema.GroupVersionResource][]unstructured.Unstructured{TPUSliceGVR: {sliceObj}},
				errGVR: map[schema.GroupVersionResource]error{NodeGVR: apierrors.NewForbidden(NodeGVR.GroupResource(), "", errors.New("denied"))},
			}, &fakeAPIGroupChecker{groups: map[string]bool{TPUSliceAPIGroupVersion: true}}, discoverOptions{HardwareResolver: testHardwareResolver{}})
			if err != nil {
				t.Fatalf("discoverInventory err = %v", err)
			}
			if inv.TPU == nil || inv.TPU.MachineType != tc.wantMachine || inv.TPU.ChipsPerNode != tc.wantChips {
				t.Errorf("inv.TPU = %+v, want MachineType=%q ChipsPerNode=%d", inv.TPU, tc.wantMachine, tc.wantChips)
			}
		})
	}
}

func TestInventory_HasGPUPools(t *testing.T) {
	t.Parallel()
	var nilInv *Inventory
	if nilInv.hasGPUPools() {
		t.Error("nil Inventory.hasGPUPools() = true, want false")
	}
	if (&Inventory{}).hasGPUPools() {
		t.Error("empty Inventory.hasGPUPools() = true, want false")
	}
	cpuOnly := &Inventory{
		PoolNames: []string{"cpu"},
		Pools:     map[string]PoolCapacity{"cpu": {MachineType: "n2-standard-32", AllocatableCPUMilli: 31000, ReadyNodes: 1}},
	}
	if cpuOnly.hasGPUPools() {
		t.Error("CPU-only Inventory.hasGPUPools() = true, want false")
	}
	tpuOnly := &Inventory{
		PoolNames: []string{"tpu"},
		Pools:     map[string]PoolCapacity{"tpu": {IsTPU: true, TPUType: "v6e", TPUsPerNode: 4, ReadyNodes: 1}},
	}
	if tpuOnly.hasGPUPools() {
		t.Error("TPU-only Inventory.hasGPUPools() = true, want false")
	}
	restartingGPU := &Inventory{
		PoolNames: []string{"gpu"},
		Pools:     map[string]PoolCapacity{"gpu": {IsGPU: true, GPUsPerNode: 0, ReadyNodes: 1}},
	}
	if !restartingGPU.hasGPUPools() {
		t.Error("restarting GPU Inventory.hasGPUPools() = false, want true")
	}

	nodes := []unstructured.Unstructured{
		makeNode("worker-gpu-1", map[string]string{corev1.LabelInstanceTypeStable: "worker-big", nvidiaGPUProductLabel: "NVIDIA-H100-80GB-HBM3"}, map[string]interface{}{"cpu": "96", "memory": "512Gi", "nvidia.com/gpu": "8"}, true),
		makeNode("cpu-worker", map[string]string{corev1.LabelInstanceTypeStable: "cpu-big"}, map[string]interface{}{"cpu": "128"}, true),
	}
	inv, err := discoverInventory(&fakeDiscoveryLister{
		byGVR: map[schema.GroupVersionResource][]unstructured.Unstructured{NodeGVR: nodes},
	}, &fakeAPIGroupChecker{}, discoverOptions{})
	if err != nil {
		t.Fatalf("discoverInventory() err = %v", err)
	}
	if !inv.hasGPUPools() {
		t.Fatal("mixed CPU+GPU Inventory.hasGPUPools() = false, want true")
	}
	if inv.CPUPoolCap == nil || inv.CPUPoolCap.MachineType != "cpu-big" || inv.CPUPoolCap.IsGPU {
		t.Fatalf("inv.CPUPoolCap = %+v, want cpu-big isolated from GPU pools", inv.CPUPoolCap)
	}
}

func TestInventorySummaryLines_GPUPoolFormatting(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		poolKey string
		pool    PoolCapacity
		want    string
		forbid  []string
	}{
		{
			name:    "labeled_machine_type_omits_default_nvidia_resource",
			poolKey: "p5.48xlarge",
			pool:    PoolCapacity{MachineType: "p5.48xlarge", IsGPU: true, GPUType: "NVIDIA-H100-80GB-HBM3", GPUResourceName: "nvidia.com/gpu", GPUsPerNode: 8, TotalNodes: 2, ReadyNodes: 2},
			want:    "GPU pool: p5.48xlarge (2/2 ready nodes, gpu=NVIDIA-H100-80GB-HBM3, 8 GPUs/node).",
			forbid:  []string{"resource=nvidia.com/gpu"},
		},
		{
			name:    "bare_metal_amd_prefers_gpu_type_over_synthetic_pool_key",
			poolKey: "gpu/gpu/amd_instinct_mi300x/amd.com/gpu",
			pool:    PoolCapacity{IsGPU: true, GPUType: "AMD_INSTINCT_MI300X", GPUResourceName: "amd.com/gpu", GPUsPerNode: 8, TotalNodes: 2, ReadyNodes: 2},
			want:    "GPU pool: AMD_INSTINCT_MI300X (2/2 ready nodes, resource=amd.com/gpu, 8 GPUs/node).",
			forbid:  []string{"gpu=AMD_INSTINCT_MI300X", "gpu/gpu/"},
		},
		{
			name:    "bare_metal_unlabeled_amd_emits_inferred_type_and_resource",
			poolKey: "gpu/gpu/amd/amd.com/gpu",
			pool:    PoolCapacity{IsGPU: true, GPUType: "amd", GPUResourceName: "amd.com/gpu", GPUsPerNode: 8, TotalNodes: 1, ReadyNodes: 1},
			want:    "GPU pool: amd (1/1 ready node, resource=amd.com/gpu, 8 GPUs/node).",
			forbid:  []string{"gpu=amd", "gpu/gpu/"},
		},
		{
			name:    "bare_metal_resource_only_intel_omits_duplicate_gpu_and_resource",
			poolKey: "gpu/gpu/gpu.intel.com/xe",
			pool:    PoolCapacity{IsGPU: true, GPUType: "gpu.intel.com/xe", GPUResourceName: "gpu.intel.com/xe", GPUsPerNode: 4, TotalNodes: 1, ReadyNodes: 1},
			want:    "GPU pool: gpu.intel.com/xe (1/1 ready node, 4 GPUs/node).",
			forbid:  []string{"gpu=gpu.intel.com/xe", "resource=gpu.intel.com/xe", "gpu/gpu/"},
		},
		{
			name:    "mig_pool_emits_resource_detail_to_distinguish_profiles",
			poolKey: "a3-highgpu-8g/gpu/nvidia-h100-80gb-hbm3/nvidia.com/mig-1g.10gb",
			pool:    PoolCapacity{MachineType: "a3-highgpu-8g", IsGPU: true, GPUType: "NVIDIA-H100-80GB-HBM3", GPUResourceName: "nvidia.com/mig-1g.10gb", GPUsPerNode: 7, TotalNodes: 1, ReadyNodes: 1},
			want:    "GPU pool: a3-highgpu-8g (1/1 ready node, gpu=NVIDIA-H100-80GB-HBM3, resource=nvidia.com/mig-1g.10gb, 7 GPUs/node).",
		},
		{
			name:    "unlabeled_gpu_fallback",
			poolKey: "gpu",
			pool:    PoolCapacity{IsGPU: true, GPUsPerNode: 4, TotalNodes: 1, ReadyNodes: 1},
			want:    "GPU pool: gpu (1/1 ready node, 4 GPUs/node).",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inv := &Inventory{
				LabelScheme: SchemeGeneric,
				TotalNodes:  tc.pool.TotalNodes,
				ReadyNodes:  tc.pool.ReadyNodes,
				PoolNames:   []string{tc.poolKey},
				Pools:       map[string]PoolCapacity{tc.poolKey: tc.pool},
			}
			got := strings.Join(inv.summaryLines(), "\n")
			if !strings.Contains(got, tc.want) {
				t.Errorf("summaryLines() = %q, want substring %q", got, tc.want)
			}
			for _, f := range tc.forbid {
				if strings.Contains(got, f) {
					t.Errorf("summaryLines() = %q, must not contain %q", got, f)
				}
			}
		})
	}
}

func TestNormalizeGPUResourceName(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in     string
		want   string
		wantOK bool
	}{
		{"nvidia.com/gpu", "nvidia.com/gpu", true},
		{"  NVIDIA.COM/GPU  ", "nvidia.com/gpu", true},
		{"NVIDIA.COM/MIG-1G.10GB", "nvidia.com/mig-1g.10gb", true},
		{"nvidia.com/gpu.shared", "nvidia.com/gpu.shared", true},
		{"AMD.COM/GPU", "amd.com/gpu", true},
		{"GPU.INTEL.COM/XE", "gpu.intel.com/xe", true},
		{"GPU.INTEL.COM/MILLICORES", "", false},
		{"gpu.intel.com/memory.max", "", false},
		{"gpu.intel.com/tiles", "", false},
		{"gpu.intel.com/xe_monitoring", "", false},
		{"n2-standard-16", "", false},
		{"", "", false},
	}
	for _, tc := range cases {
		got, ok := normalizeGPUResourceName(tc.in)
		if got != tc.want || ok != tc.wantOK {
			t.Errorf("normalizeGPUResourceName(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.wantOK)
		}
	}
}

func TestDiscoverInventory_VendorScopedGPUProductLabels(t *testing.T) {
	t.Parallel()
	nodes := []unstructured.Unstructured{
		makeNode("nv-0", map[string]string{
			corev1.LabelInstanceTypeStable: "p5.48xlarge",
			nvidiaGPUProductLabel:          "NVIDIA-H100-80GB-HBM3",
			amdGPUProductLabel:             "STRAY_AMD",
		}, map[string]interface{}{"cpu": "192", "nvidia.com/gpu": "8"}, true),
		makeNode("amd-mi300", map[string]string{
			amdGPUProductLabel:     "AMD_INSTINCT_MI300X",
			betaAMDGPUProductLabel: "LEGACY_MI300X",
		}, map[string]interface{}{"cpu": "128", "amd.com/gpu": "8"}, true),
		makeNode("amd-mi250", map[string]string{
			betaAMDGPUProductLabel: "AMD_INSTINCT_MI250X",
		}, map[string]interface{}{"cpu": "128", "amd.com/gpu": "8"}, true),
		makeNode("amd-mixed-a", map[string]string{
			corev1.LabelInstanceTypeStable: "amd-mixed-box",
			amdGPUProductLabel:             "AMD_INSTINCT_MI300X",
		}, map[string]interface{}{"cpu": "128", "amd.com/gpu": "8"}, true),
		makeNode("amd-mixed-b", map[string]string{
			corev1.LabelInstanceTypeStable: "amd-mixed-box",
			betaAMDGPUProductLabel:         "AMD_INSTINCT_MI300X",
		}, map[string]interface{}{"cpu": "128", "amd.com/gpu": "8"}, true),
		makeNode("intel-0", map[string]string{
			corev1.LabelInstanceTypeStable: "intel-box",
			nvidiaGPUProductLabel:          "STRAY_NVIDIA",
		}, map[string]interface{}{"cpu": "64", "gpu.intel.com/xe": "4"}, true),
		makeNode("intel-max", map[string]string{
			corev1.LabelInstanceTypeStable: "intel-max-box",
			intelGPUProductLabel:           "Max_1550",
			nvidiaGPUProductLabel:          "STRAY_NVIDIA",
		}, map[string]interface{}{"cpu": "64", "gpu.intel.com/xe": "4"}, true),
		makeNode("restarting-amd", map[string]string{
			corev1.LabelInstanceTypeStable: "amd-restarting",
			amdGPUProductLabel:             "AMD_INSTINCT_MI300X",
		}, map[string]interface{}{"cpu": "64", "amd.com/gpu": "0"}, true),
		makeNode("restarting-intel", map[string]string{
			corev1.LabelInstanceTypeStable: "intel-restarting",
			intelGPUProductLabel:           "Flex_170",
		}, map[string]interface{}{"cpu": "64", "gpu.intel.com/i915": "0"}, true),
	}
	inv, err := discoverInventory(&fakeDiscoveryLister{
		byGVR: map[schema.GroupVersionResource][]unstructured.Unstructured{NodeGVR: nodes},
	}, &fakeAPIGroupChecker{}, discoverOptions{})
	if err != nil {
		t.Fatalf("discoverInventory() err = %v", err)
	}

	assertVendorProductPool(t, inv, "p5.48xlarge", "", nvidiaGPUProductLabel, "NVIDIA-H100-80GB-HBM3")
	assertVendorProductPool(t, inv, "", "AMD_INSTINCT_MI300X", amdGPUProductLabel, "AMD_INSTINCT_MI300X")
	assertVendorProductPool(t, inv, "", "AMD_INSTINCT_MI250X", betaAMDGPUProductLabel, "AMD_INSTINCT_MI250X")
	// Mixed GA + beta product keys in the same pool must clear BOTH key and value.
	assertVendorProductPool(t, inv, "amd-mixed-box", "", "", "")
	// Intel pool ignores stray NVIDIA product labels and resolves Intel's NFD product label when present.
	assertVendorProductPool(t, inv, "intel-box", "", "", "")
	assertVendorProductPool(t, inv, "intel-max-box", "", intelGPUProductLabel, "Max_1550")
	// Restarting 0-GPU nodes fall back to AMD/Intel product labels when NVIDIA label is absent.
	assertVendorProductPool(t, inv, "amd-restarting", "", amdGPUProductLabel, "AMD_INSTINCT_MI300X")
	assertVendorProductPool(t, inv, "intel-restarting", "", intelGPUProductLabel, "Flex_170")

	for _, tc := range []struct {
		res  string
		want string
	}{
		{"", ""},
		{"nvidia.com/gpu", nvidiaGPUProductLabel},
		{"NVIDIA.COM/GPU", nvidiaGPUProductLabel},
		{"nvidia.com/mig-1g.5gb", nvidiaGPUProductLabel},
		{"amd.com/gpu", amdGPUProductLabel},
		{"AMD.COM/GPU", amdGPUProductLabel},
		{"gpu.intel.com/xe", intelGPUProductLabel},
		{"GPU.INTEL.COM/XE", intelGPUProductLabel},
		{"gpu.intel.com/i915", intelGPUProductLabel},
		{"example.com/gpu", ""},
	} {
		if got := defaultGPUProductLabelKey(tc.res); got != tc.want {
			t.Errorf("defaultGPUProductLabelKey(%q) = %q, want %q", tc.res, got, tc.want)
		}
	}
}

func assertVendorProductPool(t *testing.T, inv *Inventory, machineType, gpuType, wantKey, wantVal string) {
	t.Helper()
	for _, p := range inv.Pools {
		if machineType != "" && p.MachineType != machineType {
			continue
		}
		if gpuType != "" && (p.MachineType != "" || p.GPUType != gpuType) {
			continue
		}
		if p.GPUProductLabelKey != wantKey || p.GPUProductLabel != wantVal {
			t.Errorf("pool (mt=%q gpu=%q) product = (%q, %q), want (%q, %q)", p.MachineType, p.GPUType, p.GPUProductLabelKey, p.GPUProductLabel, wantKey, wantVal)
		}
		return
	}
	t.Fatalf("missing pool (mt=%q gpu=%q) in %+v", machineType, gpuType, inv.Pools)
}

func TestDiscoverK8sInventory_LabelSchemeAndHardwareResolverWiring(t *testing.T) {
	tpuNode := unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "Node",
			"metadata": map[string]interface{}{
				"name": "gke-tpu-0",
				"labels": map[string]interface{}{
					GKENodePoolLabel:       "tpu-pool",
					GKETPUAcceleratorLabel: "v5lite-4",
					GKETPUTopologyLabel:    "2x2",
				},
			},
			"status": map[string]interface{}{
				"allocatable": map[string]interface{}{
					"cpu":            "112",
					"memory":         "176Gi",
					"google.com/tpu": "4",
				},
				"conditions": []interface{}{
					map[string]interface{}{"type": "Ready", "status": "True"},
				},
			},
		},
	}

	t.Setenv(LabelSchemeEnvVar, "gke")
	orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
	orc.KubeContext = "gke-ctx"
	orc.KubeClient = &k8stest.MockKubeClient{
		Objects: map[string][]unstructured.Unstructured{"nodes": {tpuNode}},
	}

	invEnv, err := orc.discoverK8sInventory()
	if err != nil {
		t.Fatalf("discoverK8sInventory(env=gke) failed: %v", err)
	}
	if invEnv.LabelScheme != SchemeGKE || invEnv.TPU == nil || invEnv.TPU.TPUType != "v5e" || invEnv.TPU.MachineType != "ct5lp-hightpu-4t" {
		t.Fatalf("unexpected env-wired TPU inventory: scheme=%q TPU=%+v", invEnv.LabelScheme, invEnv.TPU)
	}

	t.Setenv(LabelSchemeEnvVar, "generic")
	invGeneric, err := orc.discoverK8sInventory()
	if err != nil {
		t.Fatalf("discoverK8sInventory(env=generic) failed: %v", err)
	}
	if invGeneric.LabelScheme != SchemeGeneric || invGeneric.TPU == nil || invGeneric.TPU.MachineType != "ct5lp-hightpu-4t" {
		t.Fatalf("unexpected generic-overridden TPU inventory: scheme=%q TPU=%+v", invGeneric.LabelScheme, invGeneric.TPU)
	}
}

func TestDiscoverK8sInventory_ClientLifecycleAndNoAmbientProbe(t *testing.T) {
	t.Setenv(LabelSchemeEnvVar, "")

	mockExec := k8stest.NewMockExecutor(nil)
	orc := newMockedTestClient(mockExec)
	orc.KubeClient = &k8stest.MockKubeClient{
		ListErrs: map[string]error{
			"slices": apierrors.NewNotFound(TPUSliceGVR.GroupResource(), ""),
		},
	}
	inv, err := orc.discoverK8sInventory()
	if err != nil || inv.LabelScheme != SchemeGeneric {
		t.Fatalf("blank-context discovery = (%+v, %v), want generic without ambient probe", inv, err)
	}
	if len(mockExec.Calls) != 0 {
		t.Errorf("expected zero kubectl calls when kubeContext is blank, got %v", mockExec.Calls)
	}

	var typedNil *DefaultKubeClient
	orc.SetKubeClient(typedNil)
	if orc.KubeClient != nil || orc.DynClient != nil || orc.Inventory != nil {
		t.Errorf("SetKubeClient(typedNil) did not clear kubeClient/dynClient/inventory")
	}
	if _, err := orc.discoverK8sInventory(); !errors.Is(err, errKubeClientUninitialized) {
		t.Errorf("expected errKubeClientUninitialized after typed-nil reset, got %v", err)
	}
}

func TestDiscoverK8sInventory_ErrorPropagation(t *testing.T) {
	t.Setenv(LabelSchemeEnvVar, "bogus")
	orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
	orc.Inventory = &Inventory{LabelScheme: SchemeGeneric}
	if _, err := orc.discoverK8sInventory(); err == nil || !strings.Contains(err.Error(), LabelSchemeEnvVar) || strings.Contains(err.Error(), "--") {
		t.Errorf("expected GCLUSTER_LABEL_SCHEME error without CLI flag hints, got: %v", err)
	}
	if orc.Inventory != nil {
		t.Errorf("expected failed discoverK8sInventory to clear stale cached inventory")
	}
	t.Setenv(LabelSchemeEnvVar, "")

	orcNoClient := newTestClient()
	if _, err := orcNoClient.discoverK8sInventory(); !errors.Is(err, errKubeClientUninitialized) {
		t.Errorf("expected errKubeClientUninitialized, got %v", err)
	}
}

func TestDiscoverK8sInventory_LazyManagedClientInit(t *testing.T) {
	t.Parallel()
	orcBrokenKube := newTestClient()
	orcBrokenKube.KubeContext = "broken-ctx"
	orcBrokenKube.KubeconfigLoader = func() (*clientcmdapi.Config, error) {
		return nil, errors.New("unreadable kubeconfig")
	}
	if _, err := orcBrokenKube.RequireKubeClient(); err == nil || !strings.Contains(err.Error(), "unreadable kubeconfig") || strings.Contains(err.Error(), "node inventory discovery") {
		t.Errorf("requireKubeClient() = %v, want raw getDynamicClient error without node-inventory wrapper", err)
	}
	if _, err := orcBrokenKube.discoverK8sInventory(); err == nil || !strings.Contains(err.Error(), "node inventory discovery") || !strings.Contains(err.Error(), "unreadable kubeconfig") {
		t.Errorf("expected wrapped getDynamicClient error for node inventory discovery, got: %v", err)
	}
}
