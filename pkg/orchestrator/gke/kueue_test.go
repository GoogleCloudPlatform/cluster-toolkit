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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/internal/k8stest"
	"hpc-toolkit/pkg/orchestrator/k8s"
	"hpc-toolkit/pkg/shell"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestConfigureClusterEnvironment_AutoCreateQueues(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	origPrompt := shell.PromptYesNo
	t.Cleanup(func() { shell.PromptYesNo = origPrompt })
	shell.PromptYesNo = func(prompt string) bool { return true }

	mockExec := k8stest.NewMockExecutor(nil)
	kc := &k8stest.MockKubeClient{
		Namespace:  "default",
		GetCounts:  map[string]int{},
		ListCounts: map[string]int{},
	}
	orc := newTestGKEOrchestrator(mockExec)
	orc.client.IsInteractiveFunc = func() bool { return true }
	orc.client.KubeClient = kc
	orc.capacity = map[string]flavorCapacity{
		"flavor-default": {CPUs: 30},
	}

	job := &orchestrator.JobDefinition{
		KueueQueueName: "default",
	}

	err := orc.configureClusterEnvironment(job)
	if err != nil {
		t.Fatalf("configureClusterEnvironment failed: %v", err)
	}

	if kc.GetCounts["localqueues"] != 1 || kc.GetCounts["clusterqueues"] != 1 || kc.ListCounts["resourceflavors"] != 1 {
		t.Errorf("unexpected KubeClient calls: gets=%v lists=%v", kc.GetCounts, kc.ListCounts)
	}
	assertAppliedKueueResources(t, kc.Applied, "default", false)
}

func assertAppliedKueueResources(t *testing.T, applied []k8stest.AppliedObject, wantLQNS string, wantPC bool) {
	t.Helper()
	counts := map[string]int{}
	for _, a := range applied {
		counts[a.GVR.Resource]++
		wantNS := ""
		if a.GVR.Resource == "localqueues" {
			wantNS = wantLQNS
		}
		if a.Namespace != wantNS {
			t.Errorf("applied %s namespace = %q, want %q", a.GVR.Resource, a.Namespace, wantNS)
		}
	}
	for _, res := range []string{"resourceflavors", "clusterqueues", "localqueues"} {
		if counts[res] == 0 {
			t.Errorf("missing expected applied %s (counts=%v)", res, counts)
		}
	}
	if wantPC && counts["priorityclasses"] == 0 {
		t.Errorf("missing expected applied priorityclasses (counts=%v)", counts)
	}
}

func TestCreateDefaultQueues_CustomNamespace(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	mockExec := k8stest.NewMockExecutor(nil)
	kc := &k8stest.MockKubeClient{
		Namespace:  "default",
		GetCounts:  map[string]int{},
		ListCounts: map[string]int{},
		ListErrs: map[string]error{
			"resourceflavors": apierrors.NewNotFound(k8s.KueueGVR(k8s.KueueAPIVersion, "resourceflavors").GroupResource(), ""),
		},
	}
	orc := newTestGKEOrchestrator(mockExec)
	orc.client.KubeClient = kc
	orc.capacity = map[string]flavorCapacity{
		"flavor-default": {CPUs: 10},
	}

	err := orc.createDefaultQueues("team-queue", "team-a")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if kc.ListCounts["resourceflavors"] == 0 || kc.GetCounts["clusterqueues"] != 1 {
		t.Errorf("expected resourceflavors list and clusterqueues get via KubeClient, got gets=%v lists=%v", kc.GetCounts, kc.ListCounts)
	}
	assertAppliedKueueResources(t, kc.Applied, "team-a", false)
	lqBytes, err := os.ReadFile(filepath.Join(home, ".gcluster", "generated", "local-queue.yaml"))
	if err != nil {
		t.Fatalf("failed to read generated local-queue.yaml: %v", err)
	}
	lqContent := string(lqBytes)
	if !strings.Contains(lqContent, "namespace: team-a") || !strings.Contains(lqContent, `name: "team-queue"`) {
		t.Errorf("generated local-queue.yaml missing custom namespace/name:\n%s", lqContent)
	}
}

func TestRenderClusterQueue(t *testing.T) {
	orc := newTestOrchestrator(func(o *GKEOrchestrator) {
		o.submissionSession = submissionSession{}
		o.capacity = map[string]flavorCapacity{
			"flavor-default": {
				CPUs:     100,
				MemoryGi: 400,
			},
			"flavor-gpu-test": {
				CPUs: 10,
				GPUs: 10,
			},
		}
	})

	bytes, err := orc.renderClusterQueue("cluster-queue")
	if err != nil {
		t.Fatalf("renderClusterQueue failed: %v", err)
	}

	output := string(bytes)

	if !strings.Contains(output, "nominalQuota: 100") {
		t.Errorf("expected nominalQuota: 100 for CPU, got %s", output)
	}
	if !strings.Contains(output, "nominalQuota: 400Gi") {
		t.Errorf("expected nominalQuota: 400Gi for Memory, got %s", output)
	}
	if !strings.Contains(output, "nominalQuota: 10") {
		t.Errorf("expected nominalQuota: 10 for GPU, got %s", output)
	}

	count := strings.Count(output, "coveredResources:")
	if count != 1 {
		t.Errorf("expected 1 coveredResources block, got %d. Output: %s", count, output)
	}
}

func TestRenderClusterQueue_Pathways(t *testing.T) {
	orc := newTestOrchestrator(func(o *GKEOrchestrator) {
		o.submissionSession = submissionSession{}
		o.capacity = map[string]flavorCapacity{
			"flavor-tpu": {
				CPUs:     100,
				MemoryGi: 400,
				TPUs:     8,
			},
			"pathways-flavor": {
				CPUs:     480,
				MemoryGi: 2000,
				TPUs:     0,
			},
		}
	})

	bytes, err := orc.renderClusterQueue("cluster-queue")
	if err != nil {
		t.Fatalf("renderClusterQueue failed: %v", err)
	}

	output := string(bytes)

	expectedSubstrings := []string{
		"nominalQuota: \"999999\"",
		"nominalQuota: 999999T",
		"nominalQuota: 8",
		"nominalQuota: 480",
		"nominalQuota: 2000Gi",
		"nominalQuota: 0",
		"name: flavor-tpu",
		"name: pathways-flavor",
	}
	for _, want := range expectedSubstrings {
		if !strings.Contains(output, want) {
			t.Errorf("expected %q in output, got %s", want, output)
		}
	}

	count := strings.Count(output, "coveredResources:")
	if count != 1 {
		t.Errorf("expected 1 coveredResources block for Pathways case (unified), got %d. Output: %s", count, output)
	}

	if strings.Index(output, "name: pathways-flavor") > strings.Index(output, "name: flavor-tpu") {
		t.Errorf("expected pathways-flavor before flavor-tpu in ClusterQueue flavors, got:\n%s", output)
	}
}

func TestRenderClusterQueue_Empty(t *testing.T) {
	orc := newTestOrchestrator(func(o *GKEOrchestrator) {
		o.submissionSession = submissionSession{}
		o.capacity = nil
	})

	bytes, err := orc.renderClusterQueue("cluster-queue")
	if err != nil {
		t.Fatalf("renderClusterQueue failed: %v", err)
	}

	output := string(bytes)

	if strings.Contains(output, "nominalQuota") {
		t.Errorf("expected no nominalQuota rendered when capacity is empty, got %s", output)
	}
}

func TestCheckAndInstallKueue_ReinstallNeeded_LowVersion(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	origPrompt := shell.PromptYesNoDefaultNo
	t.Cleanup(func() { shell.PromptYesNoDefaultNo = origPrompt })
	shell.PromptYesNoDefaultNo = func(prompt string) bool { return true }

	deleteCalled := false
	mock := &k8stest.FuncExecutor{
		ExecuteFunc: func(name string, args ...string) shell.CommandResult {
			fullCmd := name + " " + strings.Join(args, " ")
			if strings.Contains(fullCmd, "kubectl delete crd") {
				deleteCalled = true
			}
			if strings.Contains(fullCmd, "auth can-i") {
				return shell.CommandResult{ExitCode: 0, Stdout: "yes"}
			}
			return shell.CommandResult{ExitCode: 0}
		},
	}

	defaultMockSum := sha256.Sum256([]byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: mock-manifest\n"))
	orc := newTestOrchestrator(func(o *GKEOrchestrator) {
		o.client.IsInteractiveFunc = func() bool { return true }
		o.client.Executor = mock
		o.client.HTTPClient = &k8stest.MockHTTPClient{}
		o.client.ManifestSHA256 = map[string]string{
			k8s.DefaultKueueManifestURL: hex.EncodeToString(defaultMockSum[:]),
		}
		o.client.KubeClient = &k8stest.MockKubeClient{
			Objects: map[string][]unstructured.Unstructured{
				"customresourcedefinitions": {testCRDObject("clusterqueues.kueue.x-k8s.io")},
				"deployments":               {testKueueDeploymentObject("v0.12.0", 1, 1)},
				"endpointslices":            {testEndpointSliceObject("kueue-system", "kueue-webhook-service", true, "10.0.0.1")},
			},
		}
	})

	err := resolveKueueOnlyForTest(orc, "test-cluster")
	if err != nil {
		t.Fatalf("resolveKueueOnlyForTest failed: %v", err)
	}

	if !deleteCalled {
		t.Errorf("expected DeleteAllKueueResources to be called, but it wasn't")
	}
}

func TestRenderClusterQueue_NAP(t *testing.T) {
	orc := newTestOrchestrator(func(o *GKEOrchestrator) {
		o.napEnabled = true
		o.napLimits = map[string]int64{
			"cpu":            1000,
			"memory":         4000,
			"nvidia.com/gpu": 80,
		}
		o.submissionSession = submissionSession{}
		o.capacity = map[string]flavorCapacity{
			"flavor-default": {
				CPUs:     4,
				MemoryGi: 16,
			},
			"nvidia-tesla-a100": {
				GPUs: 2,
			},
		}
	})

	bytes, err := orc.renderClusterQueue("cluster-queue")
	if err != nil {
		t.Fatalf("renderClusterQueue failed: %v", err)
	}

	output := string(bytes)

	if !strings.Contains(output, "nominalQuota: 1000") {
		t.Errorf("expected nominalQuota: 1000 for CPU, got %s", output)
	}
	if !strings.Contains(output, "nominalQuota: 4000G") {
		t.Errorf("expected nominalQuota: 4000G for Memory, got %s", output)
	}
	if !strings.Contains(output, "nominalQuota: 80") {
		t.Errorf("expected nominalQuota: 80 for GPU, got %s", output)
	}
}

func TestCheckAndInstallKueue_PermissionDenied(t *testing.T) {
	mock := &k8stest.FuncExecutor{
		ExecuteFunc: func(name string, args ...string) shell.CommandResult {
			fullCmd := name + " " + strings.Join(args, " ")
			if strings.Contains(fullCmd, "auth can-i") {
				if strings.Contains(fullCmd, "clusterroles") {
					return shell.CommandResult{ExitCode: 0, Stdout: "no"}
				}
				return shell.CommandResult{ExitCode: 0, Stdout: "yes"}
			}
			return shell.CommandResult{ExitCode: 0}
		},
	}

	orc := newTestOrchestrator(func(o *GKEOrchestrator) {
		o.client.Executor = mock
		o.client.KubeClient = &k8stest.MockKubeClient{
			Objects: map[string][]unstructured.Unstructured{
				"customresourcedefinitions": {testCRDObject("clusterqueues.kueue.x-k8s.io")},
				"deployments":               {testKueueDeploymentObject("v0.12.0", 1, 1)},
			},
		}
	})

	err := resolveKueueOnlyForTest(orc, "test-cluster")
	if err == nil {
		t.Fatal("expected error due to insufficient permissions, got nil")
	}

	expectedErr := "unable to re-install Kueue to version"
	if !strings.Contains(err.Error(), expectedErr) {
		t.Errorf("expected error containing %q, got: %v", expectedErr, err)
	}
}

func TestRenderResourceFlavor_TopologyFiltering(t *testing.T) {
	orc := newTestOrchestrator()

	inputLabels := map[string]string{
		"cloud.google.com/gke-tpu-accelerator":      "tpu7x",
		"cloud.google.com/gke-nodepool":             "tpu-pool",
		"cloud.google.com/gke-tpu-topology":         "4x4x4",
		"cloud.google.com/gke-tpu-slice-1x1-id":     "some-id",
		"cloud.google.com/gke-tpu-partition-2x2-id": "some-partition-id",
	}

	bytes, err := orc.renderResourceFlavor("flavor-tpu7x", inputLabels)
	if err != nil {
		t.Fatalf("renderResourceFlavor failed: %v", err)
	}

	output := string(bytes)

	if !strings.Contains(output, "cloud.google.com/gke-tpu-accelerator: tpu7x") {
		t.Errorf("expected cloud.google.com/gke-tpu-accelerator to be present, got:\n%s", output)
	}
	if !strings.Contains(output, "cloud.google.com/gke-nodepool: tpu-pool") {
		t.Errorf("expected cloud.google.com/gke-nodepool to be present, got:\n%s", output)
	}

	if strings.Contains(output, "cloud.google.com/gke-tpu-topology") {
		t.Errorf("cloud.google.com/gke-tpu-topology should be filtered out, got:\n%s", output)
	}
	if strings.Contains(output, "cloud.google.com/gke-tpu-slice-") {
		t.Errorf("cloud.google.com/gke-tpu-slice-* labels should be filtered out, got:\n%s", output)
	}
	if strings.Contains(output, "cloud.google.com/gke-tpu-partition-") {
		t.Errorf("cloud.google.com/gke-tpu-partition-* labels should be filtered out, got:\n%s", output)
	}
}

func TestEnsureResourceFlavors_ExistingSkipped(t *testing.T) {
	kc := &k8stest.MockKubeClient{
		Objects: map[string][]unstructured.Unstructured{
			"resourceflavors": {
				testResourceFlavorObject("flavor-default", "", ""),
				testResourceFlavorObject("flavor-tpu7x", "", ""),
			},
		},
	}
	mockExec := k8stest.NewMockExecutor(nil)
	orc := newTestOrchestrator(func(o *GKEOrchestrator) {
		o.client.Executor = mockExec
		o.client.KubeClient = kc
		o.submissionSession = submissionSession{}
		o.capacity = map[string]flavorCapacity{
			"flavor-default": {CPUs: 10},
			"flavor-tpu7x":   {TPUs: 8},
		}
	})

	if err := orc.ensureResourceFlavors(); err != nil {
		t.Fatalf("ensureResourceFlavors failed: %v", err)
	}
	if len(kc.Applied) != 0 || len(commandsWithPrefix(mockExec, "kubectl apply")) != 0 {
		t.Errorf("expected 0 apply calls for pre-existing flavors, got in-process=%d shell=%v", len(kc.Applied), mockExec.Calls)
	}
}

func TestEnsureResourceFlavors_ReusesCachedResourceFlavors(t *testing.T) {
	kc := &k8stest.MockKubeClient{
		Objects: map[string][]unstructured.Unstructured{
			"resourceflavors": {
				testResourceFlavorObject("flavor-default", "", ""),
			},
		},
		ListCounts: make(map[string]int),
	}
	orc := newTestGKEOrchestrator(nil)
	orc.client.KubeClient = kc
	orc.capacityResolved = true
	orc.capacity = map[string]flavorCapacity{
		"flavor-default": {CPUs: 10},
	}

	if _, err := orc.client.ListResourceFlavorsCached(kc); err != nil {
		t.Fatalf("listResourceFlavorsCached() err = %v", err)
	}
	if err := orc.ensureResourceFlavors(); err != nil {
		t.Fatalf("ensureResourceFlavors() err = %v", err)
	}
	if got := kc.ListCounts["resourceflavors"]; got != 1 {
		t.Errorf("resourceflavors LIST count = %d, want 1 (reusing cached list)", got)
	}
}

func TestPathwaysFlavorNameHelpers_CustomPoolSuffix(t *testing.T) {
	orc := newTestOrchestrator(func(o *GKEOrchestrator) {
		o.napEnabled = true
		o.napLimits = map[string]int64{
			"cpu":    1000,
			"memory": 4000,
		}
		o.submissionSession = submissionSession{}
		o.capacity = map[string]flavorCapacity{
			"pathways-flavor-highmem": {CPUs: 80, MemoryGi: 640, TPUs: 4},
			"flavor-v6e":              {CPUs: 48, MemoryGi: 192, TPUs: 8},
		}
	})

	if val, ok := orc.getNAPNominalQuota("cpu", "pathways-flavor-highmem"); ok || val != nil {
		t.Errorf("getNAPNominalQuota(cpu, pathways-flavor-highmem) = (%v, %v), want (nil, false)", val, ok)
	}
	if val, ok := orc.getNAPNominalQuota("memory", "pathways-flavor-highmem"); ok || val != nil {
		t.Errorf("getNAPNominalQuota(memory, pathways-flavor-highmem) = (%v, %v), want (nil, false)", val, ok)
	}

	// Only pathways-flavor-highmem has GPUs/TPUs in an isolated check: calculateCoveredResources must ignore its accelerators.
	orcOnlyHead := newTestOrchestrator(func(o *GKEOrchestrator) {
		o.submissionSession = submissionSession{}
		o.capacity = map[string]flavorCapacity{
			"pathways-flavor-highmem": {CPUs: 80, MemoryGi: 640, GPUs: 1, TPUs: 4},
		}
	})
	covered := orcOnlyHead.calculateCoveredResources()
	if covered["nvidia.com/gpu"] || covered["google.com/tpu"] {
		t.Errorf("calculateCoveredResources() must ignore accelerators on pathways-flavor-* head flavors, got %v", covered)
	}

	// buildFlavorResources must apply unconstrained TPU CPU/Memory quotas when any pathways-flavor* exists.
	coveredWithTPU := orc.calculateCoveredResources()
	tpuRes := orc.buildFlavorResources(coveredWithTPU, orc.capacity["flavor-v6e"], "flavor-v6e")
	gotQuota := make(map[string]any, len(tpuRes))
	for _, r := range tpuRes {
		gotQuota[r["name"].(string)] = r["nominalQuota"]
	}
	if gotQuota["cpu"] != pathwaysCPUNominalQuota || gotQuota["memory"] != pathwaysMemoryNominalQuota {
		t.Errorf("TPU flavor quotas with pathways-flavor-highmem = %v, want unconstrained cpu=%v memory=%v", gotQuota, pathwaysCPUNominalQuota, pathwaysMemoryNominalQuota)
	}
}

func TestCompareKueueFlavors_StrictWeakOrdering(t *testing.T) {
	names := []string{"flavor-v6e", "pathways-flavor-zeta", "flavor-a", "pathways-flavor", "pathways-flavor-alpha"}
	slices.SortFunc(names, compareKueueFlavors)
	wantOrder := []string{"pathways-flavor", "pathways-flavor-alpha", "pathways-flavor-zeta", "flavor-a", "flavor-v6e"}
	if !slices.Equal(names, wantOrder) {
		t.Errorf("compareKueueFlavors sort = %v, want %v", names, wantOrder)
	}
	for _, a := range wantOrder {
		for _, b := range wantOrder {
			if ab, ba := compareKueueFlavors(a, b), compareKueueFlavors(b, a); ab != -ba {
				t.Errorf("compareKueueFlavors(%q, %q) = %d, reverse = %d (antisymmetry violated)", a, b, ab, ba)
			}
		}
	}
}

func TestCreateDefaultQueues_Forbidden(t *testing.T) {
	orc := newTestOrchestrator(func(o *GKEOrchestrator) {
		o.client.Executor = &k8stest.FuncExecutor{}
		o.client.KubeClient = &k8stest.MockKubeClient{
			GetErrs: map[string]error{
				"clusterqueues/default": apierrors.NewForbidden(k8s.KueueGVR("v1beta2", "clusterqueues").GroupResource(), "default", errors.New("forbidden")),
			},
		}
	})

	err := orc.createDefaultQueues("default", "team-a")
	if err == nil {
		t.Fatalf("createDefaultQueues should fail fast on Forbidden, got err = nil")
	}
	if !strings.Contains(err.Error(), "restricted (403 Forbidden)") {
		t.Errorf("createDefaultQueues error = %v; want 403 Forbidden message", err)
	}
}

func TestEnsureResourceFlavors_Forbidden(t *testing.T) {
	orc := newTestOrchestrator(func(o *GKEOrchestrator) {
		o.client.KubeClient = &k8stest.MockKubeClient{
			ListErrs: map[string]error{
				"resourceflavors": apierrors.NewForbidden(k8s.KueueGVR("v1beta2", "resourceflavors").GroupResource(), "", errors.New("forbidden")),
			},
		}
		o.submissionSession = submissionSession{}
		o.capacity = map[string]flavorCapacity{
			"flavor-default": {},
		}
	})

	if err := orc.ensureResourceFlavors(); err != nil {
		t.Fatalf("ensureResourceFlavors should succeed and skip on 403 Forbidden, got: %v", err)
	}
}

func TestEnsureClusterQueueCoverage_Covered(t *testing.T) {
	orc := newTestOrchestrator(func(o *GKEOrchestrator) {
		o.client.KubeClient = &k8stest.MockKubeClient{
			Objects: map[string][]unstructured.Unstructured{
				"localqueues":   {testLocalQueueObject("default", "default", "default")},
				"clusterqueues": {testClusterQueueObject("default", "cpu", "memory")},
			},
		}
	})

	if _, _, err := orc.ensureClusterQueueCoverage("default", "default", true, true); err != nil {
		t.Fatalf("ensureClusterQueueCoverage failed on covered queue: %v", err)
	}
}

func TestEnsureClusterQueueCoverage_FractionalCPUSelectiveResources(t *testing.T) {
	queueClient := func(t *testing.T, cqName, cqJSON string) *k8stest.MockKubeClient {
		t.Helper()
		cq := k8stest.UnstructuredFromJSON(t, cqJSON)
		cq.SetName(cqName)
		return &k8stest.MockKubeClient{
			Objects: map[string][]unstructured.Unstructured{
				"localqueues":   {testLocalQueueObject("default", "test-lq", cqName)},
				"clusterqueues": {cq},
			},
		}
	}

	cpuOnlyJSON := `{"spec": {"resourceGroups": [{"coveredResources": ["cpu"]}]}}`
	memOnlyJSON := `{"spec": {"resourceGroups": [{"coveredResources": ["memory"]}]}}`
	accelOnlyJSON := `{"spec": {"resourceGroups": [{"coveredResources": ["google.com/tpu"]}]}}`
	emptyJSON := `{"spec": {"resourceGroups": []}}`

	if got := k8s.RequiredResourceLabel(false, false); got != "" {
		t.Errorf("k8s.RequiredResourceLabel(false, false) = %q, want empty", got)
	}
	for _, tc := range []struct {
		name      string
		cqName    string
		cqJSON    string
		needCPU   bool
		needMem   bool
		wantErr   string
		forbidErr string
	}{
		{name: "cpu-only passes on cpu-only queue", cqName: "cpu-cq", cqJSON: cpuOnlyJSON, needCPU: true},
		{name: "memory fails on cpu-only queue naming memory only", cqName: "cpu-cq", cqJSON: cpuOnlyJSON, needMem: true, wantErr: "coverage for 'memory'", forbidErr: "'cpu'"},
		{name: "cpu+memory fails on cpu-only queue naming memory only", cqName: "cpu-cq", cqJSON: cpuOnlyJSON, needCPU: true, needMem: true, wantErr: "coverage for 'memory'", forbidErr: "'cpu'"},
		{name: "memory-only passes on memory-only queue", cqName: "mem-cq", cqJSON: memOnlyJSON, needMem: true},
		{name: "cpu fails on memory-only queue naming cpu only", cqName: "mem-cq", cqJSON: memOnlyJSON, needCPU: true, wantErr: "coverage for 'cpu'", forbidErr: "'memory'"},
		{name: "cpu+memory fails on accelerator-only queue naming both", cqName: "tpu-cq", cqJSON: accelOnlyJSON, needCPU: true, needMem: true, wantErr: "coverage for 'cpu' and 'memory'"},
		{name: "empty queue with zero capacity fails explicitly", cqName: "empty-cq", cqJSON: emptyJSON, needCPU: true, wantErr: "is empty and no eligible"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orc := newTestOrchestrator(func(o *GKEOrchestrator) {
				o.client.KubeClient = queueClient(t, tc.cqName, tc.cqJSON)
			})
			_, _, err := orc.ensureClusterQueueCoverage("test-lq", "default", tc.needCPU, tc.needMem)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want substring %q", err, tc.wantErr)
			}
			if tc.forbidErr != "" && strings.Contains(err.Error(), tc.forbidErr) {
				t.Fatalf("err = %v, must not mention %q", err, tc.forbidErr)
			}
		})
	}
}

func TestPopulateEmptyClusterQueue(t *testing.T) {
	t.Run("applies_resource_flavors_and_clusterqueue_capacity", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		kc := &k8stest.MockKubeClient{}
		orc := newTestOrchestrator(func(o *GKEOrchestrator) {
			o.client.KubeClient = kc
			o.client.Executor = k8stest.NewMockExecutor(nil)
			o.submissionSession = submissionSession{}
			o.capacity = map[string]flavorCapacity{
				"flavor-default": {CPUs: 64, MemoryGi: 256},
			}
		})
		if err := orc.populateEmptyClusterQueue("empty-cq", true, true); err != nil {
			t.Fatalf("populateEmptyClusterQueue() unexpected err: %v", err)
		}
		if len(kc.Applied) != 2 ||
			kc.Applied[0].GVR.Resource != "resourceflavors" || kc.Applied[0].Namespace != "" ||
			kc.Applied[1].GVR.Resource != "clusterqueues" || kc.Applied[1].Namespace != "" {
			t.Fatalf("applied = %+v, want cluster-scoped [ResourceFlavor, ClusterQueue]", kc.Applied)
		}
	})

	t.Run("wraps_v1beta2_no_matches_error", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		orc := newTestOrchestrator(func(o *GKEOrchestrator) {
			o.client.KubeClient = &k8stest.MockKubeClient{
				Objects: map[string][]unstructured.Unstructured{
					"resourceflavors": {testResourceFlavorObject("flavor-default", "", "")},
				},
				ApplyErrs: map[string]error{
					"clusterqueues": apierrors.NewNotFound(k8s.KueueGVR("v1beta2", "clusterqueues").GroupResource(), ""),
				},
			}
			o.client.Executor = k8stest.NewMockExecutor(nil)
			o.submissionSession = submissionSession{}
			o.capacity = map[string]flavorCapacity{"flavor-default": {CPUs: 64, MemoryGi: 256}}
		})
		err := orc.populateEmptyClusterQueue("empty-cq", true, true)
		if err == nil || !strings.Contains(err.Error(), "--queue") || !strings.Contains(err.Error(), k8s.DisableKueueEnvVar) {
			t.Fatalf("populateEmptyClusterQueue(v1beta2 no matches) err = %v, want wrapped upgrade/fallback hint", err)
		}
	})
}

func TestPopulateEmptyClusterQueue_ErrorsAndPartialNAP(t *testing.T) {
	t.Run("propagates_EnsureResourceFlavors_error", func(t *testing.T) {
		orc := newTestOrchestrator(func(o *GKEOrchestrator) {
			o.client.KubeClient = &k8stest.MockKubeClient{
				ListErrs: map[string]error{"resourceflavors": errors.New("Unable to connect to the server")},
			}
			o.submissionSession = submissionSession{}
			o.capacity = map[string]flavorCapacity{"flavor-default": {CPUs: 64}}
		})
		if err := orc.populateEmptyClusterQueue("empty-cq", true, false); err == nil || !strings.Contains(err.Error(), "failed to ensure resource flavors") {
			t.Fatalf("populateEmptyClusterQueue(flavor error) err = %v, want flavor error", err)
		}
	})

	t.Run("partial_nap_limits_reports_only_missing_resource", func(t *testing.T) {
		orc := newTestOrchestrator(func(o *GKEOrchestrator) {
			o.napEnabled = true
			o.napLimits = map[string]int64{"cpu": 64}
			o.submissionSession = submissionSession{}
			o.capacity = map[string]flavorCapacity{"flavor-default": {}}
		})
		err := orc.populateEmptyClusterQueue("empty-cq", true, true)
		if err == nil || !strings.Contains(err.Error(), "'memory'") || strings.Contains(err.Error(), "'cpu'") {
			t.Fatalf("populateEmptyClusterQueue(cpu-only NAP) err = %v, want only 'memory' missing", err)
		}
	})
}

func TestEnsureClusterQueueCoverage_ContextHintAndErrors(t *testing.T) {
	t.Run("missing_coverage_error_pins_kube_context", func(t *testing.T) {
		orc := newTestOrchestrator(func(o *GKEOrchestrator) {
			o.client.KubeContext = "gke_p_z_c"
			o.client.KubeClient = &k8stest.MockKubeClient{
				Objects: map[string][]unstructured.Unstructured{
					"localqueues":   {testLocalQueueObject("default", "my-lq", "my-cq")},
					"clusterqueues": {testClusterQueueObject("my-cq", "cpu")},
				},
			}
		})
		_, _, err := orc.ensureClusterQueueCoverage("my-lq", "default", true, true)
		if err == nil || !strings.Contains(err.Error(), "kubectl --context gke_p_z_c get clusterqueue my-cq -o yaml") {
			t.Fatalf("ensureClusterQueueCoverage() err = %v, want context-pinned inspect command", err)
		}
	})

	t.Run("rejects_nil_and_non_clusterqueue_payloads", func(t *testing.T) {
		for _, obj := range []*unstructured.Unstructured{
			nil,
			{Object: map[string]any{"kind": "ConfigMap", "metadata": map[string]any{"name": "cm"}}},
		} {
			orc := newTestOrchestrator(func(o *GKEOrchestrator) {
				o.client.KubeClient = &k8stest.MockKubeClient{
					GetFunc: func(schema.GroupVersionResource, string, string) (*unstructured.Unstructured, error) {
						return obj, nil
					},
				}
			})
			if _, _, _, _, err := orc.client.CheckClusterQueueCoverage("cq-1", true, false); err == nil || !strings.Contains(err.Error(), "unexpected payload") {
				t.Fatalf("checkClusterQueueCoverage(%v) err = %v, want unexpected payload", obj, err)
			}
		}
	})

	t.Run("notfound_for_cq_named_forbidden_is_not_misclassified_as_403", func(t *testing.T) {
		orc := newTestOrchestrator(func(o *GKEOrchestrator) {
			o.client.KubeClient = &k8stest.MockKubeClient{
				GetErr: apierrors.NewNotFound(k8s.KueueGVR("v1beta2", "clusterqueues").GroupResource(), "cq-forbidden"),
			}
		})
		if _, _, _, _, err := orc.client.CheckClusterQueueCoverage("cq-forbidden", true, false); err == nil || !apierrors.IsNotFound(err) {
			t.Fatalf("checkClusterQueueCoverage(NotFound cq-forbidden) = %v, want NotFound error (not 403 skip)", err)
		}
	})

	t.Run("EnsureResourceFlavors_does_not_misclassify_missing_exec_plugin_as_empty", func(t *testing.T) {
		orc := newTestOrchestrator(func(o *GKEOrchestrator) {
			o.client.KubeClient = &k8stest.MockKubeClient{
				ListErrs: map[string]error{
					"resourceflavors": errors.New(`exec: "gke-gcloud-auth-plugin": executable file not found in $PATH`),
				},
			}
		})
		if err := orc.ensureResourceFlavors(); err == nil || !strings.Contains(err.Error(), "failed to list resource flavors") {
			t.Fatalf("ensureResourceFlavors(missing exec plugin) err = %v, want list error", err)
		}
	})
}

func TestGetNAPNominalQuota_SkipsPathwaysFlavor(t *testing.T) {
	orc := newTestOrchestrator(func(o *GKEOrchestrator) {
		o.napEnabled = true
		o.napLimits = map[string]int64{
			"cpu":    1000,
			"memory": 4000,
		}
		o.submissionSession = submissionSession{}
		o.capacity = map[string]flavorCapacity{
			"pathways-flavor": {CPUs: 480, MemoryGi: 2000},
			"flavor-default":  {CPUs: 16, MemoryGi: 64},
		}
	})
	if val, ok := orc.getNAPNominalQuota("cpu", "pathways-flavor"); ok || val != nil {
		t.Errorf("getNAPNominalQuota(cpu, pathways-flavor) = (%v, %v), want (nil, false)", val, ok)
	}
	if val, ok := orc.getNAPNominalQuota("memory", "pathways-flavor"); ok || val != nil {
		t.Errorf("getNAPNominalQuota(memory, pathways-flavor) = (%v, %v), want (nil, false)", val, ok)
	}
	if val, ok := orc.getNAPNominalQuota("cpu", "flavor-default"); !ok || val != int64(1000) {
		t.Errorf("getNAPNominalQuota(cpu, flavor-default) = (%v, %v), want (1000, true)", val, ok)
	}

	rendered, err := orc.renderClusterQueue("nap-pathways-cq")
	if err != nil {
		t.Fatalf("renderClusterQueue() err = %v", err)
	}
	out := string(rendered)
	for _, want := range []string{"name: pathways-flavor", "nominalQuota: 480", "nominalQuota: 2000Gi", "name: flavor-default", "nominalQuota: 1000", "nominalQuota: 4000G"} {
		if !strings.Contains(out, want) {
			t.Errorf("expected %q in rendered ClusterQueue, got:\n%s", want, out)
		}
	}
}

func TestCheckAndInstallKueue_DeploymentRolloutCheck(t *testing.T) {
	for _, tc := range []struct {
		name             string
		readyReplicas    int64
		wantRolloutCalls int
	}{
		{name: "healthy deployment skips rollout status", readyReplicas: 1, wantRolloutCalls: 0},
		{name: "unrolled deployment runs rollout status", readyReplicas: 0, wantRolloutCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rolloutCalls := 0
			mock := &k8stest.FuncExecutor{
				ExecuteFunc: func(name string, args ...string) shell.CommandResult {
					if strings.Contains(name+" "+strings.Join(args, " "), "kubectl rollout status") {
						rolloutCalls++
					}
					return shell.CommandResult{ExitCode: 0}
				},
			}
			kc := &k8stest.MockKubeClient{
				GetCounts: map[string]int{},
				Objects: map[string][]unstructured.Unstructured{
					"customresourcedefinitions": {testCRDObject("clusterqueues.kueue.x-k8s.io")},
					"deployments":               {testKueueDeploymentObject("v0.16.1", 1, tc.readyReplicas)},
					"endpointslices":            {testEndpointSliceObject("kueue-system", "kueue-webhook-service", true, "10.4.1.3")},
				},
			}

			orc := newTestOrchestrator(func(o *GKEOrchestrator) {
				o.client.Executor = mock
				o.client.KubeClient = kc
			})
			if err := resolveKueueOnlyForTest(orc, "test-cluster"); err != nil {
				t.Fatalf("resolveKueueOnlyForTest failed: %v", err)
			}
			if kc.GetCounts["deployments"] != 1 {
				t.Errorf("deployment GetResource calls = %d, want 1", kc.GetCounts["deployments"])
			}
			if rolloutCalls != tc.wantRolloutCalls {
				t.Errorf("kubectl rollout status calls = %d, want %d", rolloutCalls, tc.wantRolloutCalls)
			}
		})
	}
}

func TestConfigureClusterEnvironment_AutoDiscoveredQueueSkipsGet(t *testing.T) {
	kc := &k8stest.MockKubeClient{
		Namespace:  "default",
		ListCounts: map[string]int{},
		GetCounts:  map[string]int{},
		Objects: map[string][]unstructured.Unstructured{
			"localqueues": {testLocalQueueObject("default", "default", "default-cq")},
		},
	}

	orc := newTestGKEOrchestrator(&k8stest.FuncExecutor{})
	orc.client.KubeClient = kc
	job := &orchestrator.JobDefinition{KueueQueueName: ""}
	if err := orc.configureClusterEnvironment(job); err != nil {
		t.Fatalf("configureClusterEnvironment failed: %v", err)
	}
	if job.KueueQueueName != "default" {
		t.Errorf("job.KueueQueueName = %q, want %q", job.KueueQueueName, "default")
	}
	if kc.ListCounts["localqueues"] != 1 {
		t.Errorf("localqueue list calls = %d, want 1", kc.ListCounts["localqueues"])
	}
	if kc.GetCounts["localqueues"] != 0 {
		t.Errorf("localqueue get calls = %d, want 0 when auto-discovered from list", kc.GetCounts["localqueues"])
	}
	if got, err := orc.client.GetClusterQueueName("default", "default"); err != nil || got != "default-cq" {
		t.Errorf("GetClusterQueueName(default, default) = (%q, %v), want (default-cq, nil)", got, err)
	}
	if kc.GetCounts["localqueues"] != 0 {
		t.Errorf("localqueue get calls after cache lookup = %d, want 0", kc.GetCounts["localqueues"])
	}
}

func TestConfigureClusterEnvironment_ExplicitQueueDoesSingleGet(t *testing.T) {
	kc := &k8stest.MockKubeClient{
		Namespace:  "default",
		ListCounts: map[string]int{},
		GetCounts:  map[string]int{},
		Objects: map[string][]unstructured.Unstructured{
			"localqueues": {testLocalQueueObject("default", "custom-queue", "custom-cq")},
		},
	}

	orc := newTestGKEOrchestrator(&k8stest.FuncExecutor{})
	orc.client.KubeClient = kc
	job := &orchestrator.JobDefinition{KueueQueueName: "custom-queue"}
	if err := orc.configureClusterEnvironment(job); err != nil {
		t.Fatalf("configureClusterEnvironment failed: %v", err)
	}
	if job.KueueQueueName != "custom-queue" {
		t.Errorf("job.KueueQueueName = %q, want %q", job.KueueQueueName, "custom-queue")
	}
	if kc.ListCounts["localqueues"] != 0 {
		t.Errorf("localqueue list calls = %d, want 0 when explicit --queue is provided", kc.ListCounts["localqueues"])
	}
	if kc.GetCounts["localqueues"] != 1 {
		t.Errorf("localqueue get calls = %d, want 1 when explicit --queue is provided", kc.GetCounts["localqueues"])
	}
}

func TestConfigureClusterEnvironment_NoQueuesFoundSkipsRedundantGetAndList(t *testing.T) {
	origPrompt := shell.PromptYesNo
	t.Cleanup(func() { shell.PromptYesNo = origPrompt })
	shell.PromptYesNo = func(prompt string) bool { return false }

	kc := &k8stest.MockKubeClient{
		Namespace:  "default",
		ListCounts: map[string]int{},
		GetCounts:  map[string]int{},
	}

	orc := newTestGKEOrchestrator(&k8stest.FuncExecutor{})
	orc.client.IsInteractiveFunc = func() bool { return true }
	orc.client.KubeClient = kc
	job := &orchestrator.JobDefinition{KueueQueueName: ""}
	err := orc.configureClusterEnvironment(job)
	if err == nil || !strings.Contains(err.Error(), "user declined") {
		t.Fatalf("expected user declined error when user declines to create default queues, got %v", err)
	}
	if kc.ListCounts["localqueues"] != 1 {
		t.Errorf("localqueue list calls = %d, want 1 (should not re-list when initial list returned 0 queues)", kc.ListCounts["localqueues"])
	}
	if kc.GetCounts["localqueues"] != 0 {
		t.Errorf("localqueue get calls = %d, want 0 (initial list already proved 'default' does not exist)", kc.GetCounts["localqueues"])
	}
}

func TestCheckAndInstallKueue_SharedClusterForbidden(t *testing.T) {
	rolloutCalls := 0
	mock := &k8stest.FuncExecutor{
		ExecuteFunc: func(name string, args ...string) shell.CommandResult {
			if strings.Contains(name+" "+strings.Join(args, " "), "kubectl rollout status") {
				rolloutCalls++
				return shell.CommandResult{ExitCode: 1, Stderr: "Error from server (Forbidden): forbidden"}
			}
			return shell.CommandResult{ExitCode: 0}
		},
	}
	kc := &k8stest.MockKubeClient{
		GetCounts:  map[string]int{},
		ListCounts: map[string]int{},
		GetErrs: map[string]error{
			"customresourcedefinitions": apierrors.NewForbidden(k8s.CRDGVR.GroupResource(), "clusterqueues.kueue.x-k8s.io", errors.New("forbidden")),
			"deployments":               apierrors.NewForbidden(k8s.DeploymentGVR.GroupResource(), "kueue-controller-manager", errors.New("forbidden")),
		},
		ListErrs: map[string]error{
			"endpointslices": apierrors.NewForbidden(k8s.EndpointSliceGVR.GroupResource(), "kueue-webhook-service", errors.New("forbidden")),
		},
	}

	orc := newTestOrchestrator(func(o *GKEOrchestrator) {
		o.client.Executor = mock
		o.client.KubeClient = kc
	})
	if err := resolveKueueOnlyForTest(orc, "test-cluster"); err != nil {
		t.Fatalf("resolveKueueOnlyForTest should succeed on 403 Forbidden in shared cluster, got: %v", err)
	}
	if kc.GetCounts["deployments"] != 1 {
		t.Errorf("deployment GetResource calls = %d, want 1", kc.GetCounts["deployments"])
	}
	if kc.ListCounts["endpointslices"] != 1 {
		t.Errorf("endpointslices ListResources calls = %d, want 1", kc.ListCounts["endpointslices"])
	}
	if rolloutCalls != 0 {
		t.Errorf("kubectl rollout status calls = %d, want 0 when deployment GET already returned 403 Forbidden", rolloutCalls)
	}
}

func TestEnsureJobQueueCoverage(t *testing.T) {
	for _, tc := range []struct {
		name         string
		kueueEnabled bool
		job          orchestrator.JobDefinition
		profile      k8s.JobProfile
		cqCovered    []string
		wantCalls    int
		wantErr      string
	}{
		{
			name:         "kueue disabled skips coverage check",
			kueueEnabled: false,
			job:          orchestrator.JobDefinition{KueueQueueName: "my-lq", CPURequest: "4"},
			profile:      k8s.JobProfile{IsCPUMachine: true},
			wantCalls:    0,
		},
		{
			name:         "dry-run skips coverage check",
			kueueEnabled: true,
			job:          orchestrator.JobDefinition{KueueQueueName: "my-lq", DryRunManifest: "out.yaml", CPURequest: "4"},
			profile:      k8s.JobProfile{IsCPUMachine: true},
			wantCalls:    0,
		},
		{
			name:         "non-CPU non-Pathways without overrides skips coverage check",
			kueueEnabled: true,
			job:          orchestrator.JobDefinition{KueueQueueName: "my-lq"},
			profile:      k8s.JobProfile{IsCPUMachine: false},
			wantCalls:    0,
		},
		{
			name:         "full-node CPU without flags checks cpu coverage",
			kueueEnabled: true,
			job:          orchestrator.JobDefinition{KueueQueueName: "my-lq"},
			profile:      k8s.JobProfile{IsCPUMachine: true},
			cqCovered:    []string{"memory"},
			wantCalls:    2,
			wantErr:      "coverage for 'cpu'",
		},
		{
			name:         "full-node CPU passes on cpu-only ClusterQueue",
			kueueEnabled: true,
			job:          orchestrator.JobDefinition{KueueQueueName: "my-lq"},
			profile:      k8s.JobProfile{IsCPUMachine: true},
			cqCovered:    []string{"cpu"},
			wantCalls:    2,
		},
		{
			name:         "memory-only CPU job does not require cpu coverage",
			kueueEnabled: true,
			job:          orchestrator.JobDefinition{KueueQueueName: "my-lq", MemoryRequest: "16Gi"},
			profile:      k8s.JobProfile{IsCPUMachine: true},
			cqCovered:    []string{"memory"},
			wantCalls:    2,
		},
		{
			name:         "memory-only CPU job fails on cpu-only ClusterQueue",
			kueueEnabled: true,
			job:          orchestrator.JobDefinition{KueueQueueName: "my-lq", MemoryRequest: "16Gi"},
			profile:      k8s.JobProfile{IsCPUMachine: true},
			cqCovered:    []string{"cpu"},
			wantCalls:    2,
			wantErr:      "coverage for 'memory'",
		},
		{
			name:         "Pathways job checks both cpu and memory coverage",
			kueueEnabled: true,
			job:          orchestrator.JobDefinition{KueueQueueName: "my-lq", IsPathwaysJob: true},
			cqCovered:    []string{"cpu"},
			wantCalls:    2,
			wantErr:      "coverage for 'memory'",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kc := &k8stest.MockKubeClient{
				Namespace: "ml",
				GetCounts: map[string]int{},
				Objects: map[string][]unstructured.Unstructured{
					"localqueues":   {testLocalQueueObject("ml", "my-lq", "my-cq")},
					"clusterqueues": {testClusterQueueObject("my-cq", tc.cqCovered...)},
				},
			}
			orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
			orc.client.KubeClient = kc
			orc.client.Namespace = "ml"
			orc.client.Addons = k8s.AddonPlan{Resolved: true, JobSetEnabled: true, KueueEnabled: tc.kueueEnabled}

			err := orc.ensureJobQueueCoverage(tc.job, tc.profile)
			gotCalls := kc.GetCounts["localqueues"] + kc.GetCounts["clusterqueues"]
			if gotCalls != tc.wantCalls {
				t.Errorf("KubeClient get calls = %d (%v), want %d", gotCalls, kc.GetCounts, tc.wantCalls)
			}
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("ensureJobQueueCoverage() err = %v, want substring %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ensureJobQueueCoverage() unexpected err: %v", err)
			}
		})
	}
}

func TestEnsureResourceFlavorsAndCheckLocalQueueExists_ErrorSemantics(t *testing.T) {
	t.Run("ensureResourceFlavors treats 404/NoMatch as empty and creates flavors", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		mockExec := k8stest.NewMockExecutor(nil)
		kc := &k8stest.MockKubeClient{
			ListErrs: map[string]error{
				"resourceflavors": apierrors.NewNotFound(k8s.KueueGVR(k8s.KueueAPIVersion, "resourceflavors").GroupResource(), ""),
			},
		}
		orc := newTestGKEOrchestrator(mockExec)
		orc.client.KubeClient = kc
		orc.capacity = map[string]flavorCapacity{"flavor-default": {CPUs: 16, MemoryGi: 64}}
		orc.capacityResolved = true

		if err := orc.ensureResourceFlavors(); err != nil {
			t.Fatalf("ensureResourceFlavors(404) err = %v, want nil", err)
		}
		if len(kc.Applied) != 1 || kc.Applied[0].Object.GetName() != "flavor-default" {
			t.Errorf("in-process apply calls = %+v, want 1 ResourceFlavor flavor-default", kc.Applied)
		}
		if got := len(commandsWithPrefix(mockExec, "kubectl apply")); got != 0 {
			t.Errorf("expected 0 kubectl apply subprocesses, got %d", got)
		}
	})

	t.Run("checkLocalQueueExists propagates 403 Forbidden as error", func(t *testing.T) {
		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
		orc.client.KubeClient = &k8stest.MockKubeClient{
			GetErrs: map[string]error{
				"localqueues/ml/team-q": apierrors.NewForbidden(k8s.KueueGVR(k8s.KueueAPIVersion, "localqueues").GroupResource(), "team-q", errors.New("denied")),
			},
		}
		exists, err := orc.client.CheckLocalQueueExists("team-q", "ml")
		if exists || !apierrors.IsForbidden(err) {
			t.Fatalf("checkLocalQueueExists(403) = (%v, %v), want (false, Forbidden)", exists, err)
		}
	})
}

func TestConfigureClusterEnvironment_DryRunPreservesExplicitQueueValidation(t *testing.T) {
	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	orc.client.KubeClient = &k8stest.MockKubeClient{Namespace: "default"}
	job := &orchestrator.JobDefinition{
		KueueQueueName: "Invalid_Queue",
		DryRunManifest: filepath.Join(t.TempDir(), "out.yaml"),
	}
	err := orc.configureClusterEnvironment(job)
	if err == nil || !strings.Contains(err.Error(), "invalid queue name") {
		t.Fatalf("configureClusterEnvironment(dry-run with invalid explicit --queue) err = %v, want invalid queue name error", err)
	}
	if job.KueueQueueName != "Invalid_Queue" {
		t.Errorf("dry-run overwrote invalid explicit KueueQueueName to %q, want Invalid_Queue", job.KueueQueueName)
	}
}

func TestInstallKueueResources_UsesTargetNamespace(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	mockExec := k8stest.NewMockExecutor(nil)
	kc := &k8stest.MockKubeClient{Namespace: "team-ml"}
	orc := newTestGKEOrchestrator(mockExec)
	orc.client.KubeClient = kc
	orc.client.Namespace = "team-ml"
	orc.capacity = map[string]flavorCapacity{"flavor-default": {CPUs: 8}}

	if err := orc.installKueueResources("cq-ml", "lq-ml"); err != nil {
		t.Fatalf("installKueueResources() err = %v", err)
	}
	if len(mockExec.Calls) != 0 {
		t.Errorf("expected 0 subprocess calls during installKueueResources, got %v", mockExec.Calls)
	}
	assertAppliedKueueResources(t, kc.Applied, "team-ml", true)
	lqBytes, err := os.ReadFile(filepath.Join(home, ".gcluster", "generated", "local-queue.yaml"))
	if err != nil {
		t.Fatalf("failed to read local-queue.yaml: %v", err)
	}
	if !strings.Contains(string(lqBytes), "namespace: team-ml") {
		t.Errorf("local-queue.yaml missing namespace: team-ml:\n%s", string(lqBytes))
	}
	if got, err := orc.client.GetClusterQueueName("lq-ml", "team-ml"); err != nil || got != "cq-ml" {
		t.Errorf("GetClusterQueueName(lq-ml, team-ml) = (%q, %v), want (cq-ml, nil)", got, err)
	}
}

func TestCheckDynamicSlicingBlocksKueue_ReportsObservedReason(t *testing.T) {
	t.Run("sliceControllerConfig enabled blocks without claiming PROVISION_ONLY", func(t *testing.T) {
		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
		orc.clusterDesc.AddonsConfig = &gkeAddonsConfig{
			SliceControllerConfig: &gkeEnabledConfig{Enabled: true},
		}
		err := orc.checkDynamicSlicingBlocksKueue("ds-cluster")
		if err == nil {
			t.Fatalf("expected error when sliceControllerConfig.enabled=true")
		}
		if !strings.Contains(err.Error(), "sliceControllerConfig.enabled") {
			t.Errorf("err = %q, want mention of sliceControllerConfig.enabled", err.Error())
		}
		if strings.Contains(err.Error(), "PROVISION_ONLY") {
			t.Errorf("err = %q, must not mention PROVISION_ONLY when triggered by sliceControllerConfig", err.Error())
		}
	})

	t.Run("PROVISION_ONLY node pool blocks without claiming sliceControllerConfig", func(t *testing.T) {
		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
		orc.clusterDesc.NodePools = []gkeJobNodePool{{
			Name:            "np-ds",
			PlacementPolicy: &gkePlacementPolicy{AcceleratorTopologyMode: "PROVISION_ONLY"},
		}}
		err := orc.checkDynamicSlicingBlocksKueue("ds-cluster")
		if err == nil {
			t.Fatalf("expected error when node pool has PROVISION_ONLY")
		}
		if !strings.Contains(err.Error(), "PROVISION_ONLY") {
			t.Errorf("err = %q, want mention of PROVISION_ONLY", err.Error())
		}
		if strings.Contains(err.Error(), "sliceControllerConfig") {
			t.Errorf("err = %q, must not mention sliceControllerConfig when triggered by PROVISION_ONLY", err.Error())
		}
	})

	t.Run("static cluster with sliceControllerConfig disabled allows install", func(t *testing.T) {
		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
		orc.clusterDesc.AddonsConfig = &gkeAddonsConfig{
			SliceControllerConfig: &gkeEnabledConfig{Enabled: false},
		}
		if err := orc.checkDynamicSlicingBlocksKueue("static-cluster"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}

func forbidPromptYesNo(t *testing.T) {
	t.Helper()
	origPrompt := shell.PromptYesNo
	t.Cleanup(func() { shell.PromptYesNo = origPrompt })
	shell.PromptYesNo = func(string) bool {
		t.Fatal("PromptYesNo must not be called in non-interactive mode")
		return false
	}
}

func assertAppliedResourceCounts(t *testing.T, applied []k8stest.AppliedObject, want map[string]int) {
	t.Helper()
	got := map[string]int{}
	for _, a := range applied {
		got[a.GVR.Resource]++
	}
	if !maps.Equal(got, want) {
		t.Errorf("applied resource counts = %v, want %v", got, want)
	}
}

func TestEnsureLocalQueueExists_NonInteractive(t *testing.T) {
	t.Run("no_clusterqueues_auto_creates_default_queues", func(t *testing.T) {
		forbidPromptYesNo(t)
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		kc := &k8stest.MockKubeClient{
			Namespace:  "ml-ns",
			GetCounts:  map[string]int{},
			ListCounts: map[string]int{},
		}
		orc := newTestGKEOrchestrator(&k8stest.FuncExecutor{})
		orc.client.KubeClient = kc
		orc.client.IsInteractiveFunc = func() bool { return false }
		orc.capacity = map[string]flavorCapacity{"flavor-default": {CPUs: 16}}

		if err := orc.ensureLocalQueueExists(k8s.DefaultLocalQueue, "ml-ns", false, false); err != nil {
			t.Fatalf("ensureLocalQueueExists(non-interactive, no ClusterQueues) = %v, want nil", err)
		}
		assertAppliedKueueResources(t, kc.Applied, "ml-ns", false)
	})

	t.Run("only_default_clusterqueue_auto_creates_localqueue_only", func(t *testing.T) {
		forbidPromptYesNo(t)
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		kc := &k8stest.MockKubeClient{
			Namespace:  "ml-ns",
			GetCounts:  map[string]int{},
			ListCounts: map[string]int{},
			ListErrs: map[string]error{
				"resourceflavors": apierrors.NewForbidden(k8s.KueueGVR("v1beta2", "resourceflavors").GroupResource(), "", errors.New("forbidden")),
			},
			Objects: map[string][]unstructured.Unstructured{
				"clusterqueues": {testClusterQueueObject(k8s.DefaultClusterQueue, "cpu", "memory")},
			},
		}
		orc := newTestGKEOrchestrator(&k8stest.FuncExecutor{})
		orc.client.KubeClient = kc
		orc.client.IsInteractiveFunc = func() bool { return false }

		if err := orc.ensureLocalQueueExists(k8s.DefaultLocalQueue, "ml-ns", false, false); err != nil {
			t.Fatalf("ensureLocalQueueExists(non-interactive, only default ClusterQueue) = %v, want nil", err)
		}
		assertAppliedResourceCounts(t, kc.Applied, map[string]int{"localqueues": 1})
		if kc.ListCounts["resourceflavors"] != 0 {
			t.Errorf("expected resourceflavors not to be listed when default ClusterQueue already exists, got %d", kc.ListCounts["resourceflavors"])
		}
	})

	for _, tc := range []struct {
		name          string
		localQueue    string
		explicitQueue bool
		setup         func(*GKEOrchestrator)
		objects       map[string][]unstructured.Unstructured
		listErrs      map[string]error
		wantSubstrs   []string
	}{
		{
			name:       "dynamic_slicing_slice_controller_no_clusterqueues_fails_fast",
			localQueue: k8s.DefaultLocalQueue,
			setup: func(o *GKEOrchestrator) {
				o.clusterDesc.AddonsConfig = &gkeAddonsConfig{
					SliceControllerConfig: &gkeEnabledConfig{Enabled: true},
				}
			},
			wantSubstrs: []string{
				`LocalQueue "default" does not exist in namespace "ml-ns"`,
				"Dynamic-Slicing",
				"sliceControllerConfig.enabled",
				"Create the Dynamic-Slicing ClusterQueue",
				k8s.DisableKueueEnvVar + "=1",
			},
		},
		{
			name:       "dynamic_slicing_provision_only_no_clusterqueues_fails_fast",
			localQueue: k8s.DefaultLocalQueue,
			setup: func(o *GKEOrchestrator) {
				o.clusterDesc.NodePools = []gkeJobNodePool{{
					Name:            "np-ds",
					PlacementPolicy: &gkePlacementPolicy{AcceleratorTopologyMode: "PROVISION_ONLY"},
				}}
			},
			wantSubstrs: []string{
				`LocalQueue "default" does not exist in namespace "ml-ns"`,
				"Dynamic-Slicing",
				"PROVISION_ONLY",
				"Create the Dynamic-Slicing ClusterQueue",
				k8s.DisableKueueEnvVar + "=1",
			},
		},
		{
			name:       "admin_clusterqueue_fails_fast",
			localQueue: k8s.DefaultLocalQueue,
			objects: map[string][]unstructured.Unstructured{
				"clusterqueues": {testClusterQueueObject("cluster-queue", "cpu", "memory")},
			},
			wantSubstrs: []string{
				`no LocalQueues exist in namespace "ml-ns"`,
				"cluster-queue",
				"stdin and stdout must both be terminals",
				"--gke-namespace <ns> (and --queue <name>)",
				k8s.DisableKueueEnvVar + "=1",
			},
		},
		{
			name:       "default_plus_admin_clusterqueue_fails_fast",
			localQueue: k8s.DefaultLocalQueue,
			objects: map[string][]unstructured.Unstructured{
				"clusterqueues": {
					testClusterQueueObject(k8s.DefaultClusterQueue, "cpu"),
					testClusterQueueObject("team-a-cq", "cpu"),
				},
			},
			wantSubstrs: []string{
				`no LocalQueues exist in namespace "ml-ns"`,
				"default, team-a-cq",
				"stdin and stdout must both be terminals",
				"--gke-namespace <ns> (and --queue <name>)",
				k8s.DisableKueueEnvVar + "=1",
			},
		},
		{
			name:       "list_clusterqueues_forbidden_fails_closed",
			localQueue: k8s.DefaultLocalQueue,
			listErrs: map[string]error{
				"clusterqueues": apierrors.NewForbidden(k8s.KueueGVR("v1beta2", "clusterqueues").GroupResource(), "", errors.New("forbidden")),
			},
			wantSubstrs: []string{
				`no LocalQueues exist in namespace "ml-ns"`,
				"403 Forbidden",
				"stdin and stdout must both be terminals",
				"--gke-namespace <ns> (and --queue <name>)",
				k8s.DisableKueueEnvVar + "=1",
			},
		},
		{
			name:       "list_clusterqueues_api_error_fails_closed",
			localQueue: k8s.DefaultLocalQueue,
			listErrs: map[string]error{
				"clusterqueues": apierrors.NewInternalError(errors.New("apiserver unavailable")),
			},
			wantSubstrs: []string{`no LocalQueues exist in namespace "ml-ns"`, "failed to inspect ClusterQueues", "apiserver unavailable"},
		},
		{
			name:          "explicit_missing_queue_includes_available_queues",
			localQueue:    "missing-q",
			explicitQueue: true,
			objects: map[string][]unstructured.Unstructured{
				"localqueues": {testLocalQueueObject("ml-ns", "team-a", "cq-a")},
			},
			wantSubstrs: []string{"missing-q", "team-a", "stdin and stdout must both be terminals", "--queue <name>", k8s.DisableKueueEnvVar + "=1"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forbidPromptYesNo(t)
			kc := &k8stest.MockKubeClient{
				Namespace: "ml-ns",
				Objects:   tc.objects,
				ListErrs:  tc.listErrs,
			}
			orc := newTestGKEOrchestrator(&k8stest.FuncExecutor{})
			orc.client.KubeClient = kc
			orc.client.IsInteractiveFunc = func() bool { return false }
			if tc.setup != nil {
				tc.setup(orc)
			}

			err := orc.ensureLocalQueueExists(tc.localQueue, "ml-ns", false, tc.explicitQueue)
			if err == nil {
				t.Fatalf("ensureLocalQueueExists(non-interactive %s) = nil, want error", tc.name)
			}
			for _, want := range tc.wantSubstrs {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q missing substring %q", err.Error(), want)
				}
			}
			if len(kc.Applied) != 0 {
				t.Errorf("non-interactive %s must not apply queues, applied=%d", tc.name, len(kc.Applied))
			}
		})
	}
}

func TestEnsureLocalQueueExists_InteractiveDynamicSlicingGuard(t *testing.T) {
	for _, tc := range []struct {
		name       string
		setup      func(*GKEOrchestrator)
		wantReason string
	}{
		{
			name: "slice_controller_addon_blocks_default_clusterqueue",
			setup: func(o *GKEOrchestrator) {
				o.clusterDesc.AddonsConfig = &gkeAddonsConfig{
					SliceControllerConfig: &gkeEnabledConfig{Enabled: true},
				}
			},
			wantReason: "sliceControllerConfig.enabled",
		},
		{
			name: "provision_only_blocks_default_clusterqueue",
			setup: func(o *GKEOrchestrator) {
				o.clusterDesc.NodePools = []gkeJobNodePool{{
					Name:            "np-ds",
					PlacementPolicy: &gkePlacementPolicy{AcceleratorTopologyMode: "PROVISION_ONLY"},
				}}
			},
			wantReason: "PROVISION_ONLY",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origPrompt := shell.PromptYesNo
			t.Cleanup(func() { shell.PromptYesNo = origPrompt })
			shell.PromptYesNo = func(string) bool { return true }

			kc := &k8stest.MockKubeClient{
				Namespace:  "ml-ns",
				GetCounts:  map[string]int{},
				ListCounts: map[string]int{},
			}
			orc := newTestGKEOrchestrator(&k8stest.FuncExecutor{})
			orc.client.KubeClient = kc
			orc.client.IsInteractiveFunc = func() bool { return true }
			tc.setup(orc)

			err := orc.ensureLocalQueueExists(k8s.DefaultLocalQueue, "ml-ns", false, false)
			if err == nil {
				t.Fatalf("ensureLocalQueueExists(interactive %s) = nil, want error", tc.name)
			}
			for _, want := range []string{"Dynamic-Slicing", tc.wantReason, "Create the Dynamic-Slicing ClusterQueue", k8s.DisableKueueEnvVar + "=1"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q missing substring %q", err.Error(), want)
				}
			}
			if len(kc.Applied) != 0 || kc.ListCounts["resourceflavors"] != 0 {
				t.Errorf("interactive dynamic slicing guard must not apply queues or list flavors; applied=%d rfLists=%d", len(kc.Applied), kc.ListCounts["resourceflavors"])
			}
		})
	}

	t.Run("existing_default_clusterqueue_allows_localqueue_creation", func(t *testing.T) {
		origPrompt := shell.PromptYesNo
		t.Cleanup(func() { shell.PromptYesNo = origPrompt })
		shell.PromptYesNo = func(string) bool { return true }

		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		kc := &k8stest.MockKubeClient{
			Namespace:  "ml-ns",
			GetCounts:  map[string]int{},
			ListCounts: map[string]int{},
			Objects: map[string][]unstructured.Unstructured{
				"clusterqueues": {testClusterQueueObject(k8s.DefaultClusterQueue, "cpu", "memory")},
			},
		}
		orc := newTestGKEOrchestrator(&k8stest.FuncExecutor{})
		orc.client.KubeClient = kc
		orc.client.IsInteractiveFunc = func() bool { return true }
		orc.clusterDesc.AddonsConfig = &gkeAddonsConfig{
			SliceControllerConfig: &gkeEnabledConfig{Enabled: true},
		}

		if err := orc.ensureLocalQueueExists(k8s.DefaultLocalQueue, "ml-ns", false, false); err != nil {
			t.Fatalf("expected LocalQueue creation when default ClusterQueue exists, got: %v", err)
		}
		assertAppliedResourceCounts(t, kc.Applied, map[string]int{"localqueues": 1})
	})
}
