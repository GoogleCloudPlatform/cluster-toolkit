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
	"context"
	"errors"
	"maps"
	"strings"
	"sync/atomic"
	"testing"

	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/internal/k8stest"
	"hpc-toolkit/pkg/orchestrator/k8s"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func testAdmissionCheckWithActive(name, controllerName, activeStatus string) unstructured.Unstructured {
	obj := testAdmissionCheckObject(name, controllerName)
	if activeStatus != "" {
		obj.Object["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Active", "status": activeStatus}}}
	}
	return obj
}

func testCQSpec(name string, spec map[string]any) unstructured.Unstructured {
	return unstructured.Unstructured{Object: map[string]any{"kind": "ClusterQueue", "metadata": map[string]any{"name": name}, "spec": spec}}
}

func testTPUFlavorQuota(name string, nominal any, borrowing ...any) map[string]any {
	res := map[string]any{"name": "google.com/tpu", "nominalQuota": nominal}
	if len(borrowing) > 0 {
		res["borrowingLimit"] = borrowing[0]
	}
	return map[string]any{"name": name, "resources": []any{res}}
}

func testStratCQ(name, acName string, onFlavors []any, rgs []any, extra map[string]any) unstructured.Unstructured {
	spec := map[string]any{
		"resourceGroups": rgs,
		"admissionChecksStrategy": map[string]any{
			"admissionChecks": []any{map[string]any{"name": acName, "onFlavors": onFlavors}},
		},
	}
	maps.Copy(spec, extra)
	return testCQSpec(name, spec)
}

type queueScopedSlicingCase struct {
	name, topo        string
	sliceAddon, want  bool
	wantErrSub        string
	wantRFZero        bool
	acs, lqs, cqs     []unstructured.Unstructured
	getErrs, listErrs map[string]error
	poolMode          string
	wantInfoSub       string
}

func runQueueScopedSlicingCase(t *testing.T, tc queueScopedSlicingCase, topos, rfs []unstructured.Unstructured) {
	t.Helper()
	var gceCalls atomic.Int32
	lqs := tc.lqs
	if lqs == nil {
		lqs = []unstructured.Unstructured{testLocalQueueObject("default", "q", "cq")}
	}
	kc := &k8stest.MockKubeClient{
		Namespace: "default", ListCounts: map[string]int{}, GetErrs: tc.getErrs, ListErrs: tc.listErrs,
		Objects: map[string][]unstructured.Unstructured{
			"topologies": topos, "admissionchecks": tc.acs, "resourceflavors": rfs,
			"localqueues": lqs, "clusterqueues": tc.cqs,
		},
	}
	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	orc.client.KubeClient = kc
	orc.resourcePolicyDescriber = fakeResourcePolicyDescriber{fn: func(context.Context, string, string, string) ([]byte, error) {
		gceCalls.Add(1)
		return nil, errors.New("unexpected GCE call")
	}}
	if tc.sliceAddon {
		orc.clusterDesc.AddonsConfig = &gkeAddonsConfig{SliceControllerConfig: &gkeSliceControllerConfig{Enabled: true}}
	}
	orc.clusterDesc.NodePools = []gkeJobNodePool{{Name: "np", Config: gkeNodePoolConfig{MachineType: "tpu7x-standard-4t"}, PlacementPolicy: &gkePlacementPolicy{PolicyName: "pol", AcceleratorTopologyMode: tc.poolMode}}}

	snap, restore := logging.CaptureForTesting(t)
	defer restore()
	got, err := orc.verifyDynamicSlicingActive("tpu7x-standard-4t", "tpu7x-standard-4t", tc.topo, "us-central1-a", "my-proj", "q")
	restore()
	infoLogs, _ := snap()
	assertQueueScopedSlicingOutcome(t, tc, got, err, gceCalls.Load(), kc.ListCounts["resourceflavors"], len(orc.dynamicSlicingCache), infoLogs)
}

func assertQueueScopedSlicingOutcome(t *testing.T, tc queueScopedSlicingCase, got bool, err error, gceCalls int32, rfLists, cacheLen int, infoLogs string) {
	t.Helper()
	wantErr := tc.wantErrSub != ""
	if (err != nil) != wantErr || got != tc.want || gceCalls != 0 {
		t.Fatalf("got (%v, %v) gce=%d, want (%v, err=%v) gce=0", got, err, gceCalls, tc.want, wantErr)
	}
	if wantErr && !strings.Contains(err.Error(), tc.wantErrSub) {
		t.Errorf("err = %q, want substring %q", err.Error(), tc.wantErrSub)
	}
	if tc.wantInfoSub != "" && !strings.Contains(infoLogs, tc.wantInfoSub) {
		t.Errorf("infoLogs = %q, want substring %q", infoLogs, tc.wantInfoSub)
	}
	if tc.wantRFZero && rfLists != 0 {
		t.Errorf("resourceflavors lists = %d, want 0", rfLists)
	}
	if wantErr && cacheLen != 0 {
		t.Errorf("error poisoned dynamicSlicingCache (len=%d)", cacheLen)
	}
}

func TestVerifyDynamicSlicingActive_QueueScoped(t *testing.T) {
	topos := []unstructured.Unstructured{testTopologyObject("tpu-topo", "cloud.google.com/gke-tpu-partition-4x4x4-id")}
	activeAC := []unstructured.Unstructured{testAdmissionCheckWithActive("ds-ac", sliceAdmissionCheckController, "True")}
	rfs := []unstructured.Unstructured{
		testResourceFlavorObject("tpu-v6e-flavor", "tpu-v6e-slice", "2x4"),
		testResourceFlavorObject("tpu7x-flavor", "tpu7x", ""),
		{Object: map[string]any{"metadata": map[string]any{"name": "pathways-flavor"}, "spec": map[string]any{"nodeLabels": map[string]any{}}}},
		{Object: map[string]any{"metadata": map[string]any{"name": "flavor-nvidia-h100"}, "spec": map[string]any{"nodeLabels": map[string]any{}}}},
		{Object: map[string]any{"metadata": map[string]any{"name": "gpu-labeled"}, "spec": map[string]any{"nodeLabels": map[string]any{k8s.GKEAcceleratorLabel: "nvidia-h100"}}}},
		{Object: map[string]any{"metadata": map[string]any{"name": "unlabeled-flavor"}, "spec": map[string]any{"nodeLabels": map[string]any{nodePoolLabel: "cpu-pool"}}}},
	}
	mergedRG := []any{map[string]any{
		"coveredResources": []any{"google.com/tpu", "cpu", "memory", "nvidia.com/gpu"},
		"flavors": []any{
			testTPUFlavorQuota("pathways-flavor", "0"),
			testTPUFlavorQuota("flavor-default", int64(0)),
			testTPUFlavorQuota("flavor-nvidia-h100", "0"),
			testTPUFlavorQuota("tpu7x-flavor", "8"),
		},
	}}
	cohortMergedRG := []any{map[string]any{
		"coveredResources": []any{"google.com/tpu", "cpu", "memory", "nvidia.com/gpu"},
		"flavors": []any{
			testTPUFlavorQuota("pathways-flavor", "0"),
			testTPUFlavorQuota("flavor-nvidia-h100", "0"),
			testTPUFlavorQuota("tpu7x-flavor", "8"),
		},
	}}
	subsetRG := []any{map[string]any{
		"coveredResources": []any{"google.com/tpu", "nvidia.com/gpu"},
		"flavors": []any{
			testTPUFlavorQuota("pathways-flavor", "1"),
			testTPUFlavorQuota("flavor-nvidia-h100", "1"),
			testTPUFlavorQuota("gpu-labeled", "1"),
			testTPUFlavorQuota("unlabeled-flavor", "1"),
			testTPUFlavorQuota("missing", "1"),
			testTPUFlavorQuota("tpu-v6e-flavor", "4"),
			testTPUFlavorQuota("tpu7x-flavor", "8"),
		},
	}}
	lqForbidden := apierrors.NewForbidden(k8s.KueueGVR(k8s.KueueAPIVersion, "localqueues").GroupResource(), "q", errors.New("denied"))
	lqNotFound := apierrors.NewNotFound(k8s.KueueGVR(k8s.KueueAPIVersion, "localqueues").GroupResource(), "q")
	cqForbidden := apierrors.NewForbidden(k8s.KueueGVR(k8s.KueueAPIVersion, "clusterqueues").GroupResource(), "cq", errors.New("denied"))
	cqNotFound := apierrors.NewNotFound(k8s.KueueGVR(k8s.KueueAPIVersion, "clusterqueues").GroupResource(), "cq")
	rfForbidden := apierrors.NewForbidden(k8s.KueueGVR(k8s.KueueAPIVersion, "resourceflavors").GroupResource(), "", errors.New("denied"))
	rfNotFound := apierrors.NewNotFound(k8s.KueueGVR(k8s.KueueAPIVersion, "resourceflavors").GroupResource(), "")

	for _, tc := range []queueScopedSlicingCase{
		{"spec.admissionChecks + sliceControllerConfig", "2x2x2", true, true, "", true, []unstructured.Unstructured{testAdmissionCheckObject("ds-ac", sliceAdmissionCheckController)}, nil, []unstructured.Unstructured{testCQSpec("cq", map[string]any{"admissionChecks": []any{"ds-ac"}})}, nil, nil, "", ""},
		{"spec.admissionChecks with no TPU resourceGroup returns false", "2x2x2", true, false, "", true, activeAC, nil, []unstructured.Unstructured{testCQSpec("cq", map[string]any{"admissionChecks": []any{"ds-ac"}, "resourceGroups": []any{map[string]any{"coveredResources": []any{"cpu"}, "flavors": []any{map[string]any{"name": "cpu-only"}}}}})}, nil, nil, "PROVISION_ONLY", ""},
		{"google.com/tpu zero nominalQuota without cohort returns false", "2x2x2", true, false, "", true, activeAC, nil, []unstructured.Unstructured{testCQSpec("cq", map[string]any{"admissionChecks": []any{"ds-ac"}, "resourceGroups": []any{map[string]any{"coveredResources": []any{"google.com/tpu"}, "flavors": []any{testTPUFlavorQuota("tpu7x-flavor", "0")}}}})}, nil, nil, "PROVISION_ONLY", ""},
		{"non-slice AdmissionCheck only decides false without fallback", "2x2x2", true, false, "", true, activeAC, nil, []unstructured.Unstructured{testCQSpec("cq", map[string]any{"admissionChecks": []any{"provreq-ac"}})}, nil, nil, "PROVISION_ONLY", ""},
		{"multi-AC scans past first inactive AC", "2x2x2", false, true, "", true, []unstructured.Unstructured{testAdmissionCheckWithActive("ac-off", sliceAdmissionCheckController, "False"), testAdmissionCheckWithActive("ds-ac", sliceAdmissionCheckController, "True")}, nil, []unstructured.Unstructured{testCQSpec("cq", map[string]any{"admissionChecks": []any{"ds-ac"}})}, nil, nil, "", ""},
		{"multi-entry CQ inactive then active returns true", "2x2x2", false, true, "", true, []unstructured.Unstructured{testAdmissionCheckWithActive("ac-off", sliceAdmissionCheckController, "False"), testAdmissionCheckWithActive("ds-ac", sliceAdmissionCheckController, "True")}, nil, []unstructured.Unstructured{testCQSpec("cq", map[string]any{"admissionChecks": []any{"ac-off", "ds-ac"}})}, nil, nil, "", ""},
		{"strategy with empty onFlavors applies to all flavors", "2x2x2", false, true, "", true, activeAC, nil, []unstructured.Unstructured{testStratCQ("cq", "ds-ac", []any{}, subsetRG, nil)}, nil, nil, "", ""},
		{"strategy with omitted resourceGroups resolves via ResourceFlavors", "2x2x2", false, true, "", false, activeAC, nil, []unstructured.Unstructured{testCQSpec("cq", map[string]any{"admissionChecksStrategy": map[string]any{"admissionChecks": []any{map[string]any{"name": "ds-ac", "onFlavors": []any{"tpu7x-flavor"}}}}})}, nil, nil, "", ""},
		{"merged Pathways CQ skips zero quota and RF list", "2x2x2", false, true, "", true, activeAC, nil, []unstructured.Unstructured{testStratCQ("cq", "ds-ac", []any{"tpu7x-flavor"}, mergedRG, nil)}, nil, nil, "", ""},
		{"cohort merged CQ excludes zero-quota pathways and GPU flavors without RF list", "2x2x2", false, true, "", true, activeAC, nil, []unstructured.Unstructured{testStratCQ("cq", "ds-ac", []any{"tpu7x-flavor"}, cohortMergedRG, map[string]any{"cohortName": "c"})}, nil, nil, "", ""},
		{"cohort zero-quota pathways-flavor only returns false", "2x2x2", false, false, "", true, activeAC, nil, []unstructured.Unstructured{testStratCQ("cq", "ds-ac", []any{"pathways-flavor"}, []any{map[string]any{"coveredResources": []any{"google.com/tpu"}, "flavors": []any{testTPUFlavorQuota("pathways-flavor", "0")}}}, map[string]any{"cohortName": "c"})}, nil, nil, "PROVISION_ONLY", ""},
		{"cohort zero-quota GPU flavor only returns false", "2x2x2", false, false, "", true, activeAC, nil, []unstructured.Unstructured{testCQSpec("cq", map[string]any{"cohortName": "c", "admissionChecks": []any{"ds-ac"}, "resourceGroups": []any{map[string]any{"coveredResources": []any{"google.com/tpu", "nvidia.com/gpu"}, "flavors": []any{testTPUFlavorQuota("flavor-nvidia-h100", "0")}}}})}, nil, nil, "PROVISION_ONLY", ""},
		{"cohort nil borrowingLimit is borrowable", "2x2x2", false, true, "", true, activeAC, nil, []unstructured.Unstructured{testStratCQ("cq", "ds-ac", []any{"b"}, []any{map[string]any{"coveredResources": []any{"google.com/tpu"}, "flavors": []any{testTPUFlavorQuota("b", "0", nil)}}}, map[string]any{"cohortName": "c"})}, nil, nil, "", ""},
		{"onFlavors disjoint from tpuFlavors returns false without RF list", "2x2x2", false, false, "", true, activeAC, nil, []unstructured.Unstructured{testStratCQ("cq", "ds-ac", []any{"other-flavor"}, subsetRG, nil)}, nil, nil, "PROVISION_ONLY", ""},
		{"onFlavors unlabeled then tpu7x matches tpu7x immediately", "2x2x2", false, true, "", false, activeAC, nil, []unstructured.Unstructured{testStratCQ("cq", "ds-ac", []any{"unlabeled-flavor", "tpu7x-flavor"}, subsetRG, nil)}, nil, nil, "", ""},
		{"onFlavors matching tpu7x subset", "2x2x2", false, true, "", false, activeAC, nil, []unstructured.Unstructured{testStratCQ("cq", "ds-ac", []any{"tpu7x-flavor"}, subsetRG, nil)}, nil, nil, "", ""},
		{"onFlavors pathways-flavor excluded", "2x2x2", false, false, "", false, activeAC, nil, []unstructured.Unstructured{testStratCQ("cq", "ds-ac", []any{"pathways-flavor"}, subsetRG, nil)}, nil, nil, "PROVISION_ONLY", ""},
		{"onFlavors gpu name excluded", "2x2x2", false, false, "", false, activeAC, nil, []unstructured.Unstructured{testStratCQ("cq", "ds-ac", []any{"flavor-nvidia-h100"}, subsetRG, nil)}, nil, nil, "PROVISION_ONLY", ""},
		{"onFlavors gpu label excluded", "2x2x2", false, false, "", false, activeAC, nil, []unstructured.Unstructured{testStratCQ("cq", "ds-ac", []any{"gpu-labeled"}, subsetRG, nil)}, nil, nil, "PROVISION_ONLY", ""},
		{"onFlavors v6e excluded", "2x2x2", false, false, "", false, activeAC, nil, []unstructured.Unstructured{testStratCQ("cq", "ds-ac", []any{"tpu-v6e-flavor"}, subsetRG, nil)}, nil, nil, "PROVISION_ONLY", ""},
		{"onFlavors dangling excluded", "2x2x2", false, false, "", false, activeAC, nil, []unstructured.Unstructured{testStratCQ("cq", "ds-ac", []any{"missing"}, subsetRG, nil)}, nil, nil, "PROVISION_ONLY", ""},
		{"onFlavors ambiguous unlabeled falls back to node pool", "2x2x2", false, true, "", false, activeAC, nil, []unstructured.Unstructured{testStratCQ("cq", "ds-ac", []any{"unlabeled-flavor"}, subsetRG, nil)}, nil, nil, "PROVISION_ONLY", ""},
		{"v1beta1 cohort borrowable", "2x2x2", false, true, "", true, activeAC, nil, []unstructured.Unstructured{testStratCQ("cq", "ds-ac", []any{"b"}, []any{map[string]any{"coveredResources": []any{"google.com/tpu"}, "flavors": []any{testTPUFlavorQuota("b", "0")}}}, map[string]any{"cohort": "c"})}, nil, nil, "", ""},
		{"v1beta2 cohortName borrowable", "2x2x2", false, true, "", true, activeAC, nil, []unstructured.Unstructured{testStratCQ("cq", "ds-ac", []any{"b"}, []any{map[string]any{"coveredResources": []any{"google.com/tpu"}, "flavors": []any{testTPUFlavorQuota("b", "0", "8")}}}, map[string]any{"cohortName": "c"})}, nil, nil, "", ""},
		{"v1beta2 cohortName zero borrowingLimit excluded", "2x2x2", false, false, "", true, activeAC, nil, []unstructured.Unstructured{testStratCQ("cq", "ds-ac", []any{"b"}, []any{map[string]any{"coveredResources": []any{"google.com/tpu"}, "flavors": []any{testTPUFlavorQuota("b", "0", "0")}}}, map[string]any{"cohortName": "c"})}, nil, nil, "PROVISION_ONLY", ""},
		{"inactive AC without addon falls back and logs reason", "2x2x2", false, true, "", true, []unstructured.Unstructured{testAdmissionCheckWithActive("ds-ac", sliceAdmissionCheckController, "False")}, nil, []unstructured.Unstructured{testCQSpec("cq", map[string]any{"admissionChecks": []any{"ds-ac"}})}, nil, nil, "PROVISION_ONLY", "not Active"},
		{"LocalQueue without spec.clusterQueue falls back to queue name", "2x2x2", false, true, "", true, activeAC, []unstructured.Unstructured{testLocalQueueObject("default", "q", "")}, []unstructured.Unstructured{testCQSpec("q", map[string]any{"admissionChecks": []any{"ds-ac"}})}, nil, nil, "", ""},
		{"LocalQueue 403 falls back", "2x2x2", false, true, "", true, activeAC, nil, nil, map[string]error{"localqueues": lqForbidden}, nil, "PROVISION_ONLY", ""},
		{"LocalQueue 404 falls back", "2x2x2", false, true, "", true, activeAC, nil, nil, map[string]error{"localqueues": lqNotFound}, nil, "PROVISION_ONLY", ""},
		{"LocalQueue 503 fails closed", "2x2x2", false, false, "LocalQueue", true, activeAC, nil, nil, map[string]error{"localqueues": apierrors.NewServiceUnavailable("busy")}, nil, "PROVISION_ONLY", ""},
		{"ClusterQueue 403 falls back", "2x2x2", false, true, "", true, activeAC, nil, nil, map[string]error{"clusterqueues": cqForbidden}, nil, "PROVISION_ONLY", ""},
		{"ClusterQueue 404 falls back", "2x2x2", false, true, "", true, activeAC, nil, nil, map[string]error{"clusterqueues": cqNotFound}, nil, "PROVISION_ONLY", ""},
		{"ClusterQueue 503 fails closed", "2x2x2", false, false, "ClusterQueue", true, activeAC, nil, nil, map[string]error{"clusterqueues": apierrors.NewServiceUnavailable("busy")}, nil, "PROVISION_ONLY", ""},
		{"ResourceFlavors 403 falls back", "2x2x2", false, true, "", false, activeAC, nil, []unstructured.Unstructured{testStratCQ("cq", "ds-ac", []any{"tpu7x-flavor"}, subsetRG, nil)}, nil, map[string]error{"resourceflavors": rfForbidden}, "PROVISION_ONLY", ""},
		{"ResourceFlavors 404 falls back", "2x2x2", false, true, "", false, activeAC, nil, []unstructured.Unstructured{testStratCQ("cq", "ds-ac", []any{"tpu7x-flavor"}, subsetRG, nil)}, nil, map[string]error{"resourceflavors": rfNotFound}, "PROVISION_ONLY", ""},
		{"ResourceFlavors 503 fails closed", "2x2x2", false, false, "ResourceFlavors", false, activeAC, nil, []unstructured.Unstructured{testStratCQ("cq", "ds-ac", []any{"tpu7x-flavor"}, subsetRG, nil)}, nil, map[string]error{"resourceflavors": apierrors.NewServiceUnavailable("busy")}, "PROVISION_ONLY", ""},
		{"invalid topology 2x4x8 rejected uncached", "2x4x8", false, true, "2x4x8", true, activeAC, nil, []unstructured.Unstructured{testCQSpec("cq", map[string]any{"admissionChecks": []any{"ds-ac"}})}, nil, nil, "", ""},
		{"invalid topology 2D rejected uncached", "4x4", false, true, "3D", true, activeAC, nil, []unstructured.Unstructured{testCQSpec("cq", map[string]any{"admissionChecks": []any{"ds-ac"}})}, nil, nil, "", ""},
		{"empty topology rejected uncached", "", false, true, "--topology", true, activeAC, nil, []unstructured.Unstructured{testCQSpec("cq", map[string]any{"admissionChecks": []any{"ds-ac"}})}, nil, nil, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runQueueScopedSlicingCase(t, tc, topos, rfs)
		})
	}
}

func TestVerifyDynamicSlicingActive_MixedClusterNamespaceIsolation(t *testing.T) {
	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	orc.client.KubeClient = &k8stest.MockKubeClient{
		Namespace: "default",
		Objects: map[string][]unstructured.Unstructured{
			"topologies":      {testTopologyObject("tpu-topo", "cloud.google.com/gke-tpu-partition-4x4x4-id")},
			"admissionchecks": {testAdmissionCheckWithActive("ds-ac", sliceAdmissionCheckController, "True")},
			"localqueues":     {testLocalQueueObject("ns-static", "shared-lq", "static-cq"), testLocalQueueObject("ns-dyn", "shared-lq", "dyn-cq")},
			"clusterqueues":   {testCQSpec("static-cq", map[string]any{}), testCQSpec("dyn-cq", map[string]any{"admissionChecks": []any{"ds-ac"}})},
		},
	}
	orc.clusterDesc.NodePools = []gkeJobNodePool{{Name: "ds-pool", Config: gkeNodePoolConfig{MachineType: "tpu7x-standard-4t"}, PlacementPolicy: &gkePlacementPolicy{AcceleratorTopologyMode: "PROVISION_ONLY"}}}

	orc.client.Namespace = "ns-static"
	if got, err := orc.verifyDynamicSlicingActive("tpu7x-standard-4t", "tpu7x-standard-4t", "2x2x2", "us-central1-a", "my-proj", "shared-lq"); err != nil || got {
		t.Fatalf("ns-static = (%v, %v), want (false, nil)", got, err)
	}
	orc.client.Namespace = "ns-dyn"
	if got, err := orc.verifyDynamicSlicingActive("tpu7x-standard-4t", "tpu7x-standard-4t", "2x2x2", "us-central1-a", "my-proj", "shared-lq"); err != nil || !got {
		t.Fatalf("ns-dyn = (%v, %v), want (true, nil)", got, err)
	}
	orc.client.KubeClient = nil
	if cq, err := orc.client.LookupLocalQueueClusterQueue("shared-lq", "ns-dyn"); err != nil || cq != "dyn-cq" {
		t.Errorf("expected cached ClusterQueue dyn-cq, got (%q, %v)", cq, err)
	}
}

func TestResolveTopology_QueueAndNamespaceCacheIsolation(t *testing.T) {
	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	orc.client.KubeClient = &k8stest.MockKubeClient{
		Namespace: "default",
		Objects: map[string][]unstructured.Unstructured{
			"topologies":      {testTopologyObject("tpu-topo", "cloud.google.com/gke-tpu-partition-4x4x4-id")},
			"admissionchecks": {testAdmissionCheckWithActive("ds-ac", sliceAdmissionCheckController, "True")},
			"localqueues": {
				testLocalQueueObject("default", "static-lq", "static-cq"),
				testLocalQueueObject("default", "dyn-lq", "dyn-cq"),
				testLocalQueueObject("ns-dyn", "static-lq", "dyn-cq"),
			},
			"clusterqueues": {
				testCQSpec("static-cq", map[string]any{}),
				testCQSpec("dyn-cq", map[string]any{"admissionChecks": []any{"ds-ac"}}),
			},
		},
	}
	orc.clusterDesc.NodePools = []gkeJobNodePool{{
		Name:            "pool-0",
		Config:          gkeNodePoolConfig{MachineType: "tpu7x-standard-4t", Labels: map[string]string{tpuTopologyLabel: "2x2x2"}},
		PlacementPolicy: &gkePlacementPolicy{TpuTopology: "2x2x2", AcceleratorTopologyMode: "PROVISION_ONLY"},
	}}

	orc.client.Namespace = "default"
	_, dyn1, err := orc.resolveTopology(&orchestrator.JobDefinition{
		ComputeType: "tpu7x-standard-4t", MachineType: "tpu7x-standard-4t", Topology: "2x2x2",
		ClusterLocation: "us-central1-a", ProjectID: "my-proj", KueueQueueName: "static-lq",
	})
	if err != nil || dyn1 {
		t.Fatalf("default/static-lq = (dyn=%v, err=%v), want (false, nil)", dyn1, err)
	}
	_, dyn2, err := orc.resolveTopology(&orchestrator.JobDefinition{
		ComputeType: "tpu7x-standard-4t", MachineType: "tpu7x-standard-4t", Topology: "2x2x2",
		ClusterLocation: "us-central1-a", ProjectID: "my-proj", KueueQueueName: "dyn-lq",
	})
	if err != nil || !dyn2 {
		t.Fatalf("default/dyn-lq = (dyn=%v, err=%v), want (true, nil)", dyn2, err)
	}
	orc.client.Namespace = "ns-dyn"
	_, dyn3, err := orc.resolveTopology(&orchestrator.JobDefinition{
		ComputeType: "tpu7x-standard-4t", MachineType: "tpu7x-standard-4t", Topology: "2x2x2",
		ClusterLocation: "us-central1-a", ProjectID: "my-proj", KueueQueueName: "static-lq",
	})
	if err != nil || !dyn3 {
		t.Fatalf("ns-dyn/static-lq = (dyn=%v, err=%v), want (true, nil)", dyn3, err)
	}
}

func TestResolveTPURequirements_MixedClusterStaticTPU7xNotStaticSlicing(t *testing.T) {
	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	orc.client.Namespace = "default"
	orc.client.KubeClient = &k8stest.MockKubeClient{
		Namespace: "default",
		Objects: map[string][]unstructured.Unstructured{
			"topologies":      {testTopologyObject("tpu-topo", "cloud.google.com/gke-tpu-partition-4x4x4-id")},
			"admissionchecks": {testAdmissionCheckWithActive("ds-ac", sliceAdmissionCheckController, "True")},
			"localqueues": {
				testLocalQueueObject("default", "static-lq", "static-cq"),
				testLocalQueueObject("default", "dyn-lq", "dyn-cq"),
			},
			"clusterqueues": {
				testCQSpec("static-cq", map[string]any{}),
				testCQSpec("dyn-cq", map[string]any{"admissionChecks": []any{"ds-ac"}}),
			},
		},
	}
	orc.clusterDesc.NodePools = []gkeJobNodePool{
		{
			Name:            "static-pool",
			Config:          gkeNodePoolConfig{MachineType: "tpu7x-standard-4t", Labels: map[string]string{tpuTopologyLabel: "2x2x2"}},
			PlacementPolicy: &gkePlacementPolicy{PolicyName: "static-pol", TpuTopology: "2x2x2", AcceleratorTopologyMode: "AUTO_CONNECT"},
		},
		{
			Name:            "dyn-pool",
			Config:          gkeNodePoolConfig{MachineType: "tpu7x-standard-4t", Labels: map[string]string{tpuTopologyLabel: "4x4x4"}},
			PlacementPolicy: &gkePlacementPolicy{PolicyName: "dyn-pol", TpuTopology: "4x4x4", AcceleratorTopologyMode: "PROVISION_ONLY"},
		},
	}

	staticJob := &orchestrator.JobDefinition{
		ComputeType: "tpu7x-standard-4t", MachineType: "tpu7x-standard-4t", Topology: "2x2x2",
		ClusterLocation: "us-central1-a", ProjectID: "my-proj", KueueQueueName: "static-lq",
	}
	isDyn, isStatic, err := orc.resolveTPURequirements(staticJob)
	if err != nil || isDyn || isStatic {
		t.Fatalf("static-lq resolveTPURequirements = (dyn=%v, static=%v, err=%v), want (false, false, nil)", isDyn, isStatic, err)
	}
	if staticJob.PlacementPolicy != "static-pol" {
		t.Errorf("static-lq PlacementPolicy = %q, want %q", staticJob.PlacementPolicy, "static-pol")
	}

	dynJob := &orchestrator.JobDefinition{
		ComputeType: "tpu7x-standard-4t", MachineType: "tpu7x-standard-4t", Topology: "2x2x2",
		ClusterLocation: "us-central1-a", ProjectID: "my-proj", KueueQueueName: "dyn-lq",
	}
	isDyn, isStatic, err = orc.resolveTPURequirements(dynJob)
	if err != nil || !isDyn || isStatic {
		t.Fatalf("dyn-lq resolveTPURequirements = (dyn=%v, static=%v, err=%v), want (true, false, nil)", isDyn, isStatic, err)
	}
	if dynJob.PlacementPolicy != "" {
		t.Errorf("dyn-lq PlacementPolicy = %q, want empty", dynJob.PlacementPolicy)
	}
}

func TestValidateTPU7xTopology_TwistedAndWhitespace(t *testing.T) {
	tests := []struct {
		name        string
		topology    string
		machineType string
		wantErr     string
	}{
		{name: "valid_twisted", topology: "4x4x8_twisted", machineType: "tpu7x-standard-4t"},
		{name: "valid_twisted_mixed_case_padded", topology: " 4X8X8_TWISTED ", machineType: "tpu7x-standard-4t"},
		{name: "whitespace_only_prompts_flag", topology: "   ", machineType: "tpu7x-standard-4t", wantErr: "must be specified explicitly via --topology"},
		{name: "invalid_twisted_shape", topology: "4x4x4_twisted", machineType: "tpu7x-standard-4t", wantErr: "not a supported twisted torus shape"},
		{name: "single_chip_tpu7x_1t_rejected", topology: "4x4x8_twisted", machineType: "tpu7x-standard-1t", wantErr: "TPU 7x 4-chip machine types"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateTPU7xTopology(tc.topology, tc.machineType)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("validateTPU7xTopology(%q, %q) unexpected error: %v", tc.topology, tc.machineType, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("validateTPU7xTopology(%q, %q) err = %v, want substring %q", tc.topology, tc.machineType, err, tc.wantErr)
			}
		})
	}
}

func TestVerifyDynamicSlicingActive_RejectsTPU7x1tAndNormalizesCache(t *testing.T) {
	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	orc.client.Namespace = "default"
	orc.client.KubeClient = &k8stest.MockKubeClient{
		Namespace: "default",
		Objects: map[string][]unstructured.Unstructured{
			"topologies":      {testTopologyObject("tpu-topo", "cloud.google.com/gke-tpu-partition-4x4x4-id")},
			"admissionchecks": {testAdmissionCheckWithActive("ds-ac", sliceAdmissionCheckController, "True")},
			"localqueues":     {testLocalQueueObject("default", "dyn-lq", "dyn-cq")},
			"clusterqueues":   {testCQSpec("dyn-cq", map[string]any{"admissionChecks": []any{"ds-ac"}})},
		},
	}

	active1t, err := orc.verifyDynamicSlicingActive("tpu7x-standard-1t", "tpu7x-standard-1t", "4x4x8_twisted", "us-central1-a", "my-proj", "dyn-lq")
	if err != nil || active1t {
		t.Fatalf("tpu7x-standard-1t verifyDynamicSlicingActive = (%v, %v), want (false, nil)", active1t, err)
	}

	active4t, err := orc.verifyDynamicSlicingActive("tpu7x-standard-4t", "tpu7x-standard-4t", " 4X4X8_TWISTED ", "us-central1-a", "my-proj", "dyn-lq")
	if err != nil || !active4t {
		t.Fatalf("tpu7x-standard-4t mixed-case verifyDynamicSlicingActive = (%v, %v), want (true, nil)", active4t, err)
	}
	if _, ok := orc.dynamicSlicingCache[dynamicSlicingCacheKey("tpu7x-standard-4t", "4x4x8_twisted", "default", "dyn-lq")]; !ok {
		t.Errorf("expected normalized lowercase topology key in dynamicSlicingCache, got keys: %v", orc.dynamicSlicingCache)
	}
}
