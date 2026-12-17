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
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/internal/k8stest"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8syaml "sigs.k8s.io/yaml"
)

var quantityCmpOpt = cmp.Comparer(func(x, y resource.Quantity) bool { return x.Cmp(y) == 0 })

func jobSetTopLevelAnnotations(t *testing.T, manifest string) map[string]string {
	t.Helper()
	docs, err := SplitYAMLDocuments(manifest)
	if err != nil {
		t.Fatalf("failed to split manifest into YAML documents: %v", err)
	}
	for _, doc := range docs {
		var js struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
		}
		if err := k8syaml.Unmarshal([]byte(doc), &js); err != nil {
			t.Fatalf("failed to unmarshal manifest document: %v\n%s", err, doc)
		}
		if js.Kind == "JobSet" {
			return js.Metadata.Annotations
		}
	}
	return nil
}

func TestSplitYAMLDocuments(t *testing.T) {
	t.Parallel()
	docs, err := SplitYAMLDocuments("\n---\n   \n---\nkind: ConfigMap\nmetadata:\n  name: cm1\n---\n\n---\nkind: Job\nmetadata:\n  name: j1\n")
	if err != nil {
		t.Fatalf("SplitYAMLDocuments() error = %v", err)
	}
	if len(docs) != 2 {
		t.Fatalf("len(docs) = %d, want 2: %v", len(docs), docs)
	}
	if !strings.Contains(docs[0], "name: cm1") || !strings.Contains(docs[1], "name: j1") {
		t.Errorf("unexpected split docs: %v", docs)
	}

	empty, err := SplitYAMLDocuments("   \n---\n  \n")
	if err != nil || len(empty) != 0 {
		t.Errorf("SplitYAMLDocuments(empty) = (%v, %v), want empty slice and nil", empty, err)
	}
}

func TestForEachWorkloadObject_JobSetAndJob(t *testing.T) {
	t.Parallel()
	manifest := `apiVersion: v1
kind: ConfigMap
metadata:
  name: ignored-cm
---
apiVersion: v1
kind: Service
metadata:
  name: headless-svc
spec:
  clusterIP: None
---
apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: train-js
  labels:
    app: train
spec:
  replicatedJobs:
    - name: workers
      template:
        metadata:
          labels:
            role: worker
          annotations:
            ann: val
        spec:
          template:
            spec:
              containers:
                - name: main
                  image: busybox
    - name: head
      template:
        spec:
          template:
            spec:
              containers:
                - name: head
                  image: busybox
---
apiVersion: batch/v1
kind: Job
metadata:
  name: standalone-job
spec:
  template:
    spec:
      containers:
        - name: runner
          image: busybox
`
	var visited []WorkloadManifestObject
	err := ForEachWorkloadObject(manifest, func(obj WorkloadManifestObject) error {
		visited = append(visited, obj)
		return nil
	})
	if err != nil {
		t.Fatalf("ForEachWorkloadObject() error = %v", err)
	}
	if len(visited) != 3 {
		t.Fatalf("visited %d objects, want 3", len(visited))
	}
	if visited[0].Kind != "JobSet" || visited[0].JobName != "workers" || visited[0].ObjectMeta.Name != "train-js" || visited[0].jobLabels["role"] != "worker" || visited[0].jobAnnotations["ann"] != "val" {
		t.Errorf("visited[0] = %+v, want JobSet workers with metadata", visited[0])
	}
	if visited[1].Kind != "JobSet" || visited[1].JobName != "head" {
		t.Errorf("visited[1] = %+v, want JobSet head", visited[1])
	}
	if visited[2].Kind != "Job" || visited[2].ObjectMeta.Name != "standalone-job" || visited[2].Tmpl == nil {
		t.Errorf("visited[2] = %+v, want standalone Job", visited[2])
	}
}

func TestForEachWorkloadObject_Errors(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		manifest   string
		visitErr   error
		wantSubstr string
	}{
		{
			name:       "malformed YAML document",
			manifest:   "kind: [unclosed",
			wantSubstr: "failed to parse manifest document",
		},
		{
			name:       "malformed JobSet spec",
			manifest:   "kind: JobSet\nspec:\n  replicatedJobs: not-a-list\n",
			wantSubstr: "failed to parse JobSet manifest spec",
		},
		{
			name:       "malformed Job spec",
			manifest:   "kind: Job\nspec:\n  parallelism: not-an-int\n",
			wantSubstr: "failed to parse Job manifest spec",
		},
		{
			name:       "malformed Service spec",
			manifest:   "kind: Service\nspec:\n  ports: not-a-list\n",
			wantSubstr: "failed to parse Service manifest spec",
		},
		{
			name:       "visitor error on JobSet",
			manifest:   "kind: JobSet\nspec:\n  replicatedJobs:\n    - name: w\n",
			visitErr:   errors.New("stop jobset"),
			wantSubstr: "stop jobset",
		},
		{
			name:       "visitor error on Job",
			manifest:   "kind: Job\nmetadata:\n  name: j1\n",
			visitErr:   errors.New("stop job"),
			wantSubstr: "stop job",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := ForEachWorkloadObject(tc.manifest, func(WorkloadManifestObject) error {
				return tc.visitErr
			})
			if err == nil || !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Fatalf("ForEachWorkloadObject() err = %v, want substring %q", err, tc.wantSubstr)
			}
		})
	}
}

func TestGenerateJobManifest_TypedServiceJobAndCustomGPUResourceKey(t *testing.T) {
	g := newTestK8sOrchestrator(k8stest.NewMockExecutor(nil))
	g.client.Namespace = "ml-ns"
	g.client.Inventory = &Inventory{
		LabelScheme: SchemeGeneric,
		PoolNames:   []string{"amd-pool"},
		Pools: map[string]PoolCapacity{
			"amd-pool": {
				MachineType:     "mi300x-node",
				IsGPU:           true,
				GPUsPerNode:     8,
				GPUType:         "amd",
				GPUResourceName: "amd.com/gpu",
				ReadyNodes:      2,
			},
		},
	}

	opts := ManifestOptions{
		WorkloadName:                  "amd-tier3",
		FullImageName:                 "registry.local/rocm:v1",
		CommandToRun:                  "python train.py",
		ComputeType:                   "mi300x-node",
		MachineType:                   "mi300x-node",
		NumSlices:                     1,
		NodesPerSlice:                 2,
		ParallelContainers:            1,
		TtlSecondsAfterFinished:       3600,
		TerminationGracePeriodSeconds: 30,
	}
	profile := JobProfile{IsCPUMachine: false, CapacityCount: 8, GPUResourceName: "amd.com/gpu"}

	manifest, err := g.generateJobManifest(opts, profile)
	if err != nil {
		t.Fatalf("generateJobManifest() err = %v", err)
	}
	if err := ValidateJobSetManifest(manifest); err != nil {
		t.Fatalf("ValidateJobSetManifest(Tier 3 Service + Job) err = %v", err)
	}
	badSvcManifest := "apiVersion: v1\nkind: Service\nmetadata:\n  name: bad-svc\nspec:\n  ports: not-a-list\n"
	if err := ValidateJobSetManifest(badSvcManifest); err == nil || !strings.Contains(err.Error(), "failed to parse Service manifest spec") {
		t.Fatalf("ValidateJobSetManifest(malformed Service) err = %v, want Service parse error", err)
	}
	docs, err := SplitYAMLDocuments(manifest)
	if err != nil || len(docs) != 2 {
		t.Fatalf("splitYAMLDocuments() len=%d err=%v, want 2 (Service + Job)", len(docs), err)
	}
	assertHeadlessServiceYAML(t, docs[0], "amd-tier3")
	assertIndexedJobAMDGPUYAML(t, docs[1], "amd-tier3")
}

func assertHeadlessServiceYAML(t *testing.T, doc, name string) {
	t.Helper()
	var svc corev1.Service
	if err := k8syaml.Unmarshal([]byte(doc), &svc); err != nil {
		t.Fatalf("unmarshal Service failed: %v", err)
	}
	if svc.Kind != "Service" || svc.Name != name || svc.Spec.ClusterIP != corev1.ClusterIPNone {
		t.Errorf("unexpected headless Service header: %+v", svc)
	}
	if svc.Labels[WorkloadLabel] != name || svc.Spec.Selector["batch.kubernetes.io/job-name"] != name {
		t.Errorf("unexpected headless Service labels/selector: labels=%v selector=%v", svc.Labels, svc.Spec.Selector)
	}
}

func assertIndexedJobAMDGPUYAML(t *testing.T, doc, name string) {
	t.Helper()
	var job batchv1.Job
	if err := k8syaml.Unmarshal([]byte(doc), &job); err != nil {
		t.Fatalf("unmarshal Job failed: %v", err)
	}
	if job.Kind != "Job" || job.Name != name || job.Spec.Template.Spec.Subdomain != name {
		t.Errorf("unexpected batch/v1 Job header: %+v", job)
	}
	if job.Spec.CompletionMode == nil || *job.Spec.CompletionMode != batchv1.IndexedCompletion {
		t.Errorf("expected Indexed completionMode, got %v", job.Spec.CompletionMode)
	}
	limits := job.Spec.Template.Spec.Containers[0].Resources.Limits
	if qty, ok := limits[corev1.ResourceName("amd.com/gpu")]; !ok || qty.String() != "8" {
		t.Errorf("GPU limits = %v, want amd.com/gpu=8", limits)
	}
	if _, hasNvidia := limits[corev1.ResourceName("nvidia.com/gpu")]; hasNvidia {
		t.Errorf("AMD job must not request nvidia.com/gpu: %v", limits)
	}
}

func TestPrepareJobSetTemplateData_ExclusiveTopologyByLabelScheme(t *testing.T) {
	g := newTestK8sOrchestrator(k8stest.NewMockExecutor(nil))
	g.client.Inventory = &Inventory{LabelScheme: SchemeGeneric}
	opts := ManifestOptions{NodesPerSlice: 2, ParallelContainers: 1}
	data := g.prepareJobSetTemplateData(opts, []string{"echo"}, "", false, true)
	if data.ExclusiveTopologyAnnotation != "" {
		t.Errorf("multi-node non-GKE ExclusiveTopologyAnnotation = %q, want empty", data.ExclusiveTopologyAnnotation)
	}
	g.client.Inventory.LabelScheme = SchemeGKE
	dataGKE := g.prepareJobSetTemplateData(opts, []string{"echo"}, "", false, true)
	if !strings.Contains(dataGKE.ExclusiveTopologyAnnotation, "cloud.google.com/gke-nodepool") {
		t.Errorf("SchemeGKE multi-node ExclusiveTopologyAnnotation = %q, want gke-nodepool", dataGKE.ExclusiveTopologyAnnotation)
	}
}

func parseMainPodSpecForTest(t *testing.T, manifest string) (map[string]string, corev1.PodSpec) {
	t.Helper()
	var spec corev1.PodSpec
	var topAnnotations map[string]string
	found := false
	docs, err := SplitYAMLDocuments(manifest)
	if err != nil {
		t.Fatalf("splitYAMLDocuments: %v", err)
	}
	for _, doc := range docs {
		var meta metav1.TypeMeta
		if err := k8syaml.Unmarshal([]byte(doc), &meta); err != nil {
			t.Fatalf("unmarshal TypeMeta: %v", err)
		}
		switch meta.Kind {
		case "JobSet":
			topAnnotations = jobSetTopLevelAnnotations(t, doc)
			var js JobSetValidationSpec
			if err := k8syaml.Unmarshal([]byte(doc), &js); err != nil {
				t.Fatalf("unmarshal JobSet: %v", err)
			}
			if len(js.Spec.ReplicatedJobs) == 0 {
				t.Fatalf("JobSet has no replicatedJobs:\n%s", doc)
			}
			spec = js.Spec.ReplicatedJobs[0].Template.Spec.Template.Spec
			found = true
		case "Job":
			var j batchv1.Job
			if err := k8syaml.Unmarshal([]byte(doc), &j); err != nil {
				t.Fatalf("unmarshal Job: %v", err)
			}
			topAnnotations = j.Annotations
			spec = j.Spec.Template.Spec
			found = true
		}
	}
	if !found {
		t.Fatalf("no JobSet or Job found in manifest:\n%s", manifest)
	}
	return topAnnotations, spec
}

func assertFractionalCPUPodSpec(t *testing.T, label string, ann map[string]string, podSpec corev1.PodSpec, wantReqs corev1.ResourceList, wantSel map[string]string) {
	t.Helper()
	if _, hasExcl := ann["alpha.jobset.sigs.k8s.io/exclusive-topology"]; hasExcl {
		t.Errorf("%s: expected exclusive-topology to be omitted", label)
	}
	if diff := cmp.Diff(wantReqs, podSpec.Containers[0].Resources.Requests, quantityCmpOpt, cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("%s requests mismatch (-want +got):\n%s", label, diff)
	}
	if len(podSpec.Containers[0].Resources.Limits) != 0 {
		t.Errorf("%s: expected empty limits, got %v", label, podSpec.Containers[0].Resources.Limits)
	}
	if diff := cmp.Diff(wantSel, podSpec.NodeSelector, cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("%s nodeSelector mismatch (-want +got):\n%s", label, diff)
	}
}

func TestGenerateJobSetManifest_TypeK8sFractionalCPU(t *testing.T) {
	t.Parallel()
	cpuPool := PoolCapacity{
		AllocatableCPUMilli: 16000,
		MemMiBPerNode:       32768,
		ReadyNodes:          2,
	}
	orc := newTestK8sOrchestrator(nil)
	orc.client.Namespace = "default"
	orc.client.Inventory = &Inventory{
		LabelScheme: SchemeGeneric,
		CPUPoolCap:  &cpuPool,
		PoolNames:   []string{"cpu"},
		Pools:       map[string]PoolCapacity{"cpu": cpuPool},
	}

	job := orchestrator.JobDefinition{
		WorkloadName:              "k8s-cpu-frac",
		CommandToRun:              "python3 app.py",
		NumSlices:                 1,
		NodesPerSlice:             1,
		CPURequest:                "4",
		MemoryRequest:             "8Gi",
		ImagePullSecretsSpecified: true,
	}
	profile, err := orc.client.resolveK8sHardwareWithCPUValidation(&job)
	if err != nil {
		t.Fatalf("resolveHardwareRequirements: %v", err)
	}
	opts, err := orc.prepareManifestOptions(job, "registry.local/app:v1", profile)
	if err != nil {
		t.Fatalf("prepareManifestOptions: %v", err)
	}
	manifest, err := orc.generateJobSetManifest(opts, profile)
	if err != nil {
		t.Fatalf("GenerateGKEManifest: %v", err)
	}
	ann, podSpec := parseMainPodSpecForTest(t, manifest)
	wantReqs := corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("4"),
		corev1.ResourceMemory: resource.MustParse("8Gi"),
	}
	assertFractionalCPUPodSpec(t, "TypeK8s JobSet", ann, podSpec, wantReqs, nil)
	if podSpec.Affinity != nil {
		t.Errorf("TypeK8s generic fractional CPU pod must not emit GKE affinity, got %+v", podSpec.Affinity)
	}

	t.Run("SchemeGKE pins observed instance-type unless user overrides nodepool", func(t *testing.T) {
		gkeCPUPool := PoolCapacity{
			MachineType:         "n2-standard-32",
			NodePoolName:        "cpu-pool",
			InstanceTypeLabel:   "n2-standard-32",
			AllocatableCPUMilli: 31800,
			MemMiBPerNode:       131072,
			ReadyNodes:          2,
		}
		gkeK8sOrc := newTestK8sOrchestrator(nil)
		gkeK8sOrc.client.Namespace = "default"
		gkeK8sOrc.client.Inventory = &Inventory{
			LabelScheme: SchemeGKE,
			CPUPoolCap:  &gkeCPUPool,
			PoolNames:   []string{"cpu-pool"},
			Pools:       map[string]PoolCapacity{"cpu-pool": gkeCPUPool},
		}

		pinJob := orchestrator.JobDefinition{
			WorkloadName:              "k8s-gke-cpu",
			ComputeType:               "n2-standard-32",
			CommandToRun:              "python3 app.py",
			NumSlices:                 1,
			NodesPerSlice:             1,
			CPURequest:                "4",
			MemoryRequest:             "8Gi",
			ImagePullSecretsSpecified: true,
		}
		p, err := gkeK8sOrc.client.resolveK8sHardwareWithCPUValidation(&pinJob)
		if err != nil {
			t.Fatalf("resolveHardwareRequirements: %v", err)
		}
		o, err := gkeK8sOrc.prepareManifestOptions(pinJob, "registry.local/app:v1", p)
		if err != nil {
			t.Fatalf("prepareManifestOptions: %v", err)
		}
		m, err := gkeK8sOrc.generateJobSetManifest(o, p)
		if err != nil {
			t.Fatalf("GenerateGKEManifest: %v", err)
		}
		a, ps := parseMainPodSpecForTest(t, m)
		assertFractionalCPUPodSpec(t, "TypeK8s SchemeGKE JobSet", a, ps, wantReqs, map[string]string{
			corev1.LabelInstanceTypeStable: "n2-standard-32",
		})

		overrideJob := pinJob
		overrideJob.NodeConstraint = map[string]string{GKENodePoolLabel: "custom-cpu-pool"}
		o2, err := gkeK8sOrc.prepareManifestOptions(overrideJob, "registry.local/app:v1", p)
		if err != nil {
			t.Fatalf("prepareManifestOptions(override): %v", err)
		}
		m2, err := gkeK8sOrc.generateJobSetManifest(o2, p)
		if err != nil {
			t.Fatalf("GenerateGKEManifest(override): %v", err)
		}
		a2, ps2 := parseMainPodSpecForTest(t, m2)
		assertFractionalCPUPodSpec(t, "TypeK8s SchemeGKE override", a2, ps2, wantReqs, map[string]string{
			GKENodePoolLabel: "custom-cpu-pool",
		})
	})
}

func TestGeneratePodFailurePolicy(t *testing.T) {

	tests := []struct {
		name           string
		exitCodes      []int
		containerNames []string
		expectErr      bool
		wantEmpty      bool
		wantSubstr     string
	}{
		{
			name:      "nil slice",
			exitCodes: nil,
			wantEmpty: true,
		},
		{
			name:      "empty slice",
			exitCodes: []int{},
			wantEmpty: true,
		},
		{
			name:      "only zero exit code",
			exitCodes: []int{0},
			expectErr: true,
		},
		{
			name:       "valid exit codes",
			exitCodes:  []int{137, 143},
			wantSubstr: "values:\n    - 137\n    - 143",
		},
		{
			name:       "valid with duplicates and unsorted order sorted ascending",
			exitCodes:  []int{143, 42, 143, 137},
			wantSubstr: "values:\n    - 42\n    - 137\n    - 143",
		},
		{
			name:           "scoped to single workload container",
			exitCodes:      []int{42},
			containerNames: []string{"workload-container"},
			wantSubstr:     "containerName: workload-container",
		},
		{
			name:           "scoped to dual parallel workload containers",
			exitCodes:      []int{143, 42},
			containerNames: []string{"workload-container-1", "workload-container-2"},
			wantSubstr:     "containerName: workload-container-2",
		},
		{
			name:       "boundary valid min (1) and max (255)",
			exitCodes:  []int{1, 255},
			wantSubstr: "values:\n    - 1\n    - 255",
		},
		{
			name:      "boundary invalid above 255 (256)",
			exitCodes: []int{256},
			expectErr: true,
		},
		{
			name:      "mixed valid and invalid codes",
			exitCodes: []int{137, -1, 143},
			expectErr: true,
		},
		{
			name:      "negative exit code",
			exitCodes: []int{-1},
			expectErr: true,
		},
		{
			name:      "exit code above 255",
			exitCodes: []int{300},
			expectErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res, err := GeneratePodFailurePolicy(tc.exitCodes, tc.containerNames...)
			if tc.expectErr {
				if err == nil {
					t.Fatalf("expected error, got nil with result: %s", res)
				}
				return
			}
			if err != nil {
				t.Fatalf("expected no error, got: %v", err)
			}
			if tc.wantEmpty && res != "" {
				t.Errorf("expected empty result, got %q", res)
			}
			if tc.wantSubstr != "" && !strings.Contains(res, tc.wantSubstr) {
				t.Errorf("expected result to contain %q, got:\n%s", tc.wantSubstr, res)
			}
			if !tc.wantEmpty {
				assertStrictPodFailurePolicyYAML(t, res, tc.containerNames)
			}
		})
	}
}

func assertStrictPodFailurePolicyYAML(t *testing.T, res string, containerNames []string) {
	t.Helper()
	var pfp batchv1.PodFailurePolicy
	if err := k8syaml.UnmarshalStrict([]byte(res), &pfp); err != nil {
		t.Fatalf("failed strict unmarshal into batchv1.PodFailurePolicy: %v\n%s", err, res)
	}
	wantRules := max(1, len(containerNames))
	if len(pfp.Rules) != wantRules {
		t.Fatalf("got %d rules, want %d", len(pfp.Rules), wantRules)
	}
	for i, r := range pfp.Rules {
		if r.OnExitCodes == nil || !slices.IsSorted(r.OnExitCodes.Values) {
			t.Errorf("rule[%d] values not sorted ascending: %+v", i, r.OnExitCodes)
		}
		if i < len(containerNames) && (r.OnExitCodes.ContainerName == nil || *r.OnExitCodes.ContainerName != containerNames[i]) {
			t.Errorf("rule[%d] containerName = %v, want %q", i, r.OnExitCodes.ContainerName, containerNames[i])
		}
	}
	if len(containerNames) == 2 && cmp.Diff([]int32{42, 143}, pfp.Rules[0].OnExitCodes.Values) != "" {
		t.Errorf("unexpected sorted values: %+v", pfp.Rules[0].OnExitCodes.Values)
	}
}

func TestK8sGPUWorkloadTolerations(t *testing.T) {
	t.Parallel()
	amdPools := map[string]PoolCapacity{
		"amd": {
			MachineType:        "mi300x-bm",
			IsGPU:              true,
			GPUType:            "AMD_INSTINCT_MI300X",
			GPUResourceName:    "amd.com/gpu",
			GPUProductLabelKey: amdGPUProductLabel,
			GPUProductLabel:    "AMD_INSTINCT_MI300X",
			GPUsPerNode:        8,
			ReadyNodes:         2,
		},
	}
	cases := []struct {
		name     string
		scheme   LabelScheme
		pools    map[string]PoolCapacity
		job      orchestrator.JobDefinition
		profile  JobProfile
		wantKeys []string
	}{
		{
			name:     "k8s_nvidia_gpu",
			scheme:   SchemeGeneric,
			job:      orchestrator.JobDefinition{WorkloadName: "nv-job", ComputeType: "p5.48xlarge", MachineType: "p5.48xlarge", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ImagePullSecretsSpecified: true},
			profile:  JobProfile{CapacityCount: 8, GPUResourceName: "nvidia.com/gpu"},
			wantKeys: []string{"nvidia.com/gpu"},
		},
		{
			name:     "k8s_nvidia_mig",
			scheme:   SchemeGeneric,
			job:      orchestrator.JobDefinition{WorkloadName: "mig-job", ComputeType: "nvidia.com/mig-1g.10gb", MachineType: "a3-mig", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ImagePullSecretsSpecified: true},
			profile:  JobProfile{CapacityCount: 2, GPUResourceName: "nvidia.com/mig-1g.10gb"},
			wantKeys: []string{"nvidia.com/mig-1g.10gb", "nvidia.com/gpu"},
		},
		{
			name:     "k8s_nvidia_shared",
			scheme:   SchemeGeneric,
			job:      orchestrator.JobDefinition{WorkloadName: "shared-job", ComputeType: "nvidia.com/gpu.shared", MachineType: "g2-shared", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ImagePullSecretsSpecified: true},
			profile:  JobProfile{CapacityCount: 4, GPUResourceName: "nvidia.com/gpu.shared"},
			wantKeys: []string{"nvidia.com/gpu.shared", "nvidia.com/gpu"},
		},
		{
			name:     "k8s_amd_gpu",
			scheme:   SchemeGeneric,
			job:      orchestrator.JobDefinition{WorkloadName: "amd-job", ComputeType: "amd.com/gpu", MachineType: "mi300x", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ImagePullSecretsSpecified: true},
			profile:  JobProfile{CapacityCount: 8, GPUResourceName: "amd.com/gpu"},
			wantKeys: []string{"amd.com/gpu"},
		},
		{
			name:     "k8s_uppercase_amd_explicit_fallback",
			scheme:   SchemeGeneric,
			job:      orchestrator.JobDefinition{WorkloadName: "amd-upper", ComputeType: "AMD.COM/GPU", MachineType: "AMD.COM/GPU", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ImagePullSecretsSpecified: true},
			profile:  JobProfile{},
			wantKeys: []string{"amd.com/gpu"},
		},
		{
			name:     "k8s_uppercase_mig_explicit_fallback",
			scheme:   SchemeGeneric,
			job:      orchestrator.JobDefinition{WorkloadName: "mig-upper", ComputeType: "NVIDIA.COM/MIG-1G.5GB", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ImagePullSecretsSpecified: true},
			profile:  JobProfile{},
			wantKeys: []string{"nvidia.com/mig-1g.5gb", "nvidia.com/gpu"},
		},
		{
			name:     "k8s_intel_gpu",
			scheme:   SchemeGeneric,
			job:      orchestrator.JobDefinition{WorkloadName: "intel-job", ComputeType: "gpu.intel.com/xe", MachineType: "intel-box", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ImagePullSecretsSpecified: true},
			profile:  JobProfile{CapacityCount: 4, GPUResourceName: "gpu.intel.com/xe"},
			wantKeys: []string{"gpu.intel.com/xe"},
		},
		{
			name:     "k8s_capacity_fallback_without_resource_name",
			scheme:   SchemeGeneric,
			job:      orchestrator.JobDefinition{WorkloadName: "cap-gpu", ComputeType: "p5.48xlarge", MachineType: "p5.48xlarge", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ImagePullSecretsSpecified: true},
			profile:  JobProfile{CapacityCount: 8},
			wantKeys: []string{"nvidia.com/gpu"},
		},
		{
			name:     "k8s_pool_uppercase_gpu_resource_normalized",
			scheme:   SchemeGeneric,
			job:      orchestrator.JobDefinition{WorkloadName: "pool-upper", ComputeType: "mi300x", MachineType: "mi300x", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ImagePullSecretsSpecified: true},
			profile:  JobProfile{CapacityCount: 8, K8sPool: &PoolCapacity{IsGPU: true, GPUResourceName: "AMD.COM/GPU", GPUsPerNode: 8}},
			wantKeys: []string{"amd.com/gpu"},
		},
		{
			name:     "k8s_zero_profile_discovers_gpu_pool_from_inventory",
			scheme:   SchemeGeneric,
			pools:    amdPools,
			job:      orchestrator.JobDefinition{WorkloadName: "amd-inv", ComputeType: "AMD_INSTINCT_MI300X", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ImagePullSecretsSpecified: true},
			profile:  JobProfile{},
			wantKeys: []string{"amd.com/gpu"},
		},
		{
			name:     "k8s_memory_request_suppresses_gpu_toleration",
			scheme:   SchemeGeneric,
			pools:    amdPools,
			job:      orchestrator.JobDefinition{WorkloadName: "mem-job", ComputeType: "mi300x-bm", MemoryRequest: "16Gi", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ImagePullSecretsSpecified: true},
			profile:  JobProfile{CapacityCount: 8, GPUResourceName: "amd.com/gpu"},
			wantKeys: nil,
		},
		{
			name:     "k8s_cpu_request_suppresses_gpu_toleration",
			scheme:   SchemeGeneric,
			pools:    amdPools,
			job:      orchestrator.JobDefinition{WorkloadName: "cpu-req-job", ComputeType: "mi300x-bm", CPURequest: "4", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ImagePullSecretsSpecified: true},
			profile:  JobProfile{CapacityCount: 8, GPUResourceName: "amd.com/gpu"},
			wantKeys: nil,
		},
		{
			name:     "k8s_cpu_no_gpu_toleration",
			scheme:   SchemeGeneric,
			job:      orchestrator.JobDefinition{WorkloadName: "cpu-job", ComputeType: "n2-standard-16", MachineType: "n2-standard-16", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ImagePullSecretsSpecified: true},
			profile:  JobProfile{IsCPUMachine: true, CapacityCount: 16},
			wantKeys: nil,
		},
		{
			name:     "k8s_tpu_direct_prepare_no_gpu_toleration",
			scheme:   SchemeGeneric,
			job:      orchestrator.JobDefinition{WorkloadName: "tpu-job", ComputeType: "v6e-4", MachineType: "ct6e-standard-4t", Topology: "2x2", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ImagePullSecretsSpecified: true},
			profile:  JobProfile{CapacityCount: 4},
			wantKeys: []string{"google.com/tpu"},
		},
		{
			name:     "k8s_custom_tpu_pool_without_profile_istpu_emits_tpu_toleration",
			scheme:   SchemeGeneric,
			job:      orchestrator.JobDefinition{WorkloadName: "custom-tpu", ComputeType: "tpu-custom-a", MachineType: "bm-host", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ImagePullSecretsSpecified: true},
			profile:  JobProfile{CapacityCount: 4, K8sPool: &PoolCapacity{IsTPU: true, MachineType: "bm-host", TPUType: "tpu-custom-a"}},
			wantKeys: []string{"google.com/tpu"},
		},
		{
			name:     "k8s_tpu_computetype_only_emits_tpu_toleration",
			scheme:   SchemeGeneric,
			job:      orchestrator.JobDefinition{WorkloadName: "tpu-ct", ComputeType: "v6e-4", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ImagePullSecretsSpecified: true},
			profile:  JobProfile{},
			wantKeys: []string{"google.com/tpu"},
		},
		{
			name:     "k8s_non_gpu_pool_without_iscpu_no_toleration",
			scheme:   SchemeGeneric,
			job:      orchestrator.JobDefinition{WorkloadName: "cpu-pool-direct", MachineType: "n2-standard-16", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ImagePullSecretsSpecified: true},
			profile:  JobProfile{CapacityCount: 16, K8sPool: &PoolCapacity{IsGPU: false, MachineType: "n2-standard-16"}},
			wantKeys: nil,
		},
		{
			name:     "k8s_zero_profile_cpu_machine_no_toleration",
			scheme:   SchemeGeneric,
			job:      orchestrator.JobDefinition{WorkloadName: "cpu-zero-prof", MachineType: "n2-standard-16", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ImagePullSecretsSpecified: true},
			profile:  JobProfile{},
			wantKeys: nil,
		},
		{
			name:     "k8s_empty_profile_and_job_no_toleration",
			scheme:   SchemeGeneric,
			job:      orchestrator.JobDefinition{WorkloadName: "empty-job", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ImagePullSecretsSpecified: true},
			profile:  JobProfile{},
			wantKeys: nil,
		},
		{
			name:     "k8s_custom_vendor_mixed_case_gpu_resource_preserved",
			scheme:   SchemeGeneric,
			job:      orchestrator.JobDefinition{WorkloadName: "custom-gpu", ComputeType: "custom-bm", MachineType: "custom-bm", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ImagePullSecretsSpecified: true},
			profile:  JobProfile{CapacityCount: 4, GPUResourceName: "vendor.example.com/CustomGPU"},
			wantKeys: []string{"vendor.example.com/CustomGPU"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orc := newTestK8sOrchestrator(nil)
			orc.client.Namespace = "default"
			inv := &Inventory{LabelScheme: tc.scheme}
			if len(tc.pools) > 0 {
				inv.Pools = tc.pools
				inv.PoolNames = slices.Sorted(maps.Keys(tc.pools))
			}
			orc.client.Inventory = inv
			opts, err := orc.prepareManifestOptions(tc.job, "registry.local/app:v1", tc.profile)
			if err != nil {
				t.Fatalf("prepareManifestOptions() err = %v", err)
			}
			var got []corev1.Toleration
			if strings.TrimSpace(opts.Tolerations) != "" {
				if err := k8syaml.Unmarshal([]byte(opts.Tolerations), &got); err != nil {
					t.Fatalf("unmarshal tolerations %q: %v", opts.Tolerations, err)
				}
			}
			var gotKeys []string
			for _, tol := range got {
				if tol.Key == "" || tol.Operator != corev1.TolerationOpExists || tol.Effect != corev1.TaintEffectNoSchedule {
					t.Errorf("unexpected toleration entry: %+v", tol)
				}
				gotKeys = append(gotKeys, tol.Key)
			}
			if !slices.Equal(gotKeys, tc.wantKeys) {
				t.Errorf("toleration keys = %v, want %v", gotKeys, tc.wantKeys)
			}
		})
	}
}

type e2eGPUManifestCase struct {
	name          string
	inv           *Inventory
	computeType   string
	wantResKey    corev1.ResourceName
	wantResQty    string
	wantNodeSel   map[string]string
	wantTolerated []string
	forbidSubstrs []string
}

func TestK8sGPUWorkflow_EndToEndManifestGeneration(t *testing.T) {
	t.Parallel()
	cases := []e2eGPUManifestCase{
		{
			name: "amd_mi300x_generic_cluster",
			inv: &Inventory{
				LabelScheme: SchemeGeneric,
				PoolNames:   []string{"amd"},
				Pools: map[string]PoolCapacity{
					"amd": {
						MachineType:        "mi300x-bm",
						IsGPU:              true,
						GPUType:            "AMD_INSTINCT_MI300X",
						GPUResourceName:    "amd.com/gpu",
						InstanceTypeLabel:  "mi300x-bm",
						GPUProductLabelKey: amdGPUProductLabel,
						GPUProductLabel:    "AMD_INSTINCT_MI300X",
						GPUsPerNode:        8,
						ReadyNodes:         2,
					},
				},
			},
			computeType:   "AMD_INSTINCT_MI300X",
			wantResKey:    "amd.com/gpu",
			wantResQty:    "8",
			wantNodeSel:   map[string]string{corev1.LabelInstanceTypeStable: "mi300x-bm", amdGPUProductLabel: "AMD_INSTINCT_MI300X"},
			wantTolerated: []string{"amd.com/gpu"},
			forbidSubstrs: []string{"nvidia.com/gpu"},
		},
		{
			name: "nvidia_mig_generic_cluster",
			inv: &Inventory{
				LabelScheme: SchemeGeneric,
				PoolNames:   []string{"mig"},
				Pools: map[string]PoolCapacity{
					"mig": {
						MachineType:        "a3-highgpu-8g",
						IsGPU:              true,
						GPUType:            "NVIDIA-H100-80GB-HBM3",
						GPUResourceName:    "nvidia.com/mig-1g.10gb",
						InstanceTypeLabel:  "a3-highgpu-8g",
						GPUProductLabelKey: nvidiaGPUProductLabel,
						GPUProductLabel:    "NVIDIA-H100-80GB-HBM3",
						GPUsPerNode:        4,
						ReadyNodes:         2,
					},
				},
			},
			computeType:   "nvidia.com/mig-1g.10gb",
			wantResKey:    "nvidia.com/mig-1g.10gb",
			wantResQty:    "4",
			wantNodeSel:   map[string]string{corev1.LabelInstanceTypeStable: "a3-highgpu-8g", nvidiaGPUProductLabel: "NVIDIA-H100-80GB-HBM3"},
			wantTolerated: []string{"nvidia.com/mig-1g.10gb", "nvidia.com/gpu"},
		},
		{
			name:          "explicit_mode_uppercase_amd_resource",
			inv:           &Inventory{LabelScheme: SchemeGeneric, ExplicitMode: true},
			computeType:   "AMD.COM/GPU",
			wantResKey:    "amd.com/gpu",
			wantResQty:    "1",
			wantTolerated: []string{"amd.com/gpu"},
			forbidSubstrs: []string{"nvidia.com/gpu"},
		},
		{
			name:          "explicit_mode_uppercase_intel_resource",
			inv:           &Inventory{LabelScheme: SchemeGeneric, ExplicitMode: true},
			computeType:   "GPU.INTEL.COM/XE",
			wantResKey:    "gpu.intel.com/xe",
			wantResQty:    "1",
			wantTolerated: []string{"gpu.intel.com/xe"},
			forbidSubstrs: []string{"nvidia.com/gpu"},
		},
		{
			name:          "explicit_mode_intel_metadata_key_never_emits_nvidia_gpu",
			inv:           &Inventory{LabelScheme: SchemeGeneric, ExplicitMode: true},
			computeType:   "GPU.INTEL.COM/MILLICORES",
			forbidSubstrs: []string{"nvidia.com/gpu"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orc := newTestK8sOrchestrator(nil)
			orc.client.Namespace = "default"
			orc.client.Addons = AddonPlan{Resolved: true, JobSetEnabled: true}
			orc.client.Inventory = tc.inv

			job := orchestrator.JobDefinition{
				WorkloadName:              "e2e-gpu-job",
				ComputeType:               tc.computeType,
				CommandToRun:              "python train.py",
				NumSlices:                 1,
				ImagePullSecretsSpecified: true,
			}
			prof, err := orc.client.resolveK8sHardwareRequirements(&job)
			if err != nil {
				t.Fatalf("resolveK8sHardwareRequirements() err = %v", err)
			}
			opts, err := orc.prepareManifestOptions(job, "registry.local/app:v1", prof)
			if err != nil {
				t.Fatalf("prepareManifestOptions() err = %v", err)
			}
			manifest, err := orc.generateJobSetManifest(opts, prof)
			if err != nil {
				t.Fatalf("GenerateGKEManifest() err = %v", err)
			}
			assertJobSetGPUPodSpec(t, manifest, tc)
		})
	}
}

func assertJobSetGPUPodSpec(t *testing.T, manifest string, tc e2eGPUManifestCase) {
	t.Helper()
	for _, f := range tc.forbidSubstrs {
		if strings.Contains(manifest, f) {
			t.Errorf("manifest unexpectedly contains %q:\n%s", f, manifest)
		}
	}
	var js struct {
		Spec struct {
			ReplicatedJobs []struct {
				Template struct {
					Spec struct {
						Template struct {
							Spec corev1.PodSpec `json:"spec"`
						} `json:"template"`
					} `json:"spec"`
				} `json:"template"`
			} `json:"replicatedJobs"`
		} `json:"spec"`
	}
	if err := k8syaml.Unmarshal([]byte(manifest), &js); err != nil {
		t.Fatalf("unmarshal JobSet: %v\n%s", err, manifest)
	}
	if len(js.Spec.ReplicatedJobs) != 1 || len(js.Spec.ReplicatedJobs[0].Template.Spec.Template.Spec.Containers) != 1 {
		t.Fatalf("unexpected JobSet structure: %+v", js)
	}
	podSpec := js.Spec.ReplicatedJobs[0].Template.Spec.Template.Spec
	assertJobSetGPULimits(t, podSpec.Containers[0].Resources.Limits, tc.wantResKey, tc.wantResQty)
	if !maps.Equal(podSpec.NodeSelector, tc.wantNodeSel) {
		t.Errorf("nodeSelector = %v, want %v", podSpec.NodeSelector, tc.wantNodeSel)
	}
	var gotTolKeys []string
	for _, tol := range podSpec.Tolerations {
		if tol.Operator != corev1.TolerationOpExists || tol.Effect != corev1.TaintEffectNoSchedule {
			t.Errorf("unexpected toleration: %+v", tol)
		}
		gotTolKeys = append(gotTolKeys, tol.Key)
	}
	if !slices.Equal(gotTolKeys, tc.wantTolerated) {
		t.Errorf("tolerations = %v, want %v", gotTolKeys, tc.wantTolerated)
	}
}

func assertJobSetGPULimits(t *testing.T, limits corev1.ResourceList, wantKey corev1.ResourceName, wantQty string) {
	t.Helper()
	if wantKey == "" {
		if len(limits) != 0 {
			t.Errorf("limits = %v, want empty", limits)
		}
		return
	}
	gotLimit := limits[wantKey]
	if len(limits) != 1 || gotLimit.String() != wantQty {
		t.Errorf("limits = %v, want single entry %s=%s", limits, wantKey, wantQty)
	}
}

func TestPrepareManifestOptions_K8sTPUClassificationConsistency(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		job     orchestrator.JobDefinition
		profile JobProfile
	}{
		{
			name: "zero_profile_v6e_computetype",
			job: orchestrator.JobDefinition{
				WorkloadName: "tpu-zero-prof", ComputeType: "v6e-4", MachineType: "bm-host", Topology: "2x2",
				GKEScheduler: "gke.io/topology-aware-auto", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ImagePullSecretsSpecified: true,
			},
			profile: JobProfile{},
		},
		{
			name: "tpu_pool_without_profile_istpu",
			job: orchestrator.JobDefinition{
				WorkloadName: "tpu-pool-only", ComputeType: "tpu-custom-a", MachineType: "bm-host", Topology: "2x2",
				GKEScheduler: "gke.io/topology-aware-auto", CommandToRun: "echo hi", NumSlices: 1, NodesPerSlice: 1, ImagePullSecretsSpecified: true,
			},
			profile: JobProfile{CapacityCount: 4, K8sPool: &PoolCapacity{IsTPU: true, MachineType: "bm-host", TPUType: "tpu-custom-a"}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orc := newTestK8sOrchestrator(nil)
			orc.client.Namespace = "default"
			orc.client.Inventory = &Inventory{LabelScheme: SchemeTPUSlice, TPUSliceAPIPresent: true}
			opts, err := orc.prepareManifestOptions(tc.job, "registry.local/app:v1", tc.profile)
			if err != nil {
				t.Fatalf("prepareManifestOptions() err = %v", err)
			}
			if !opts.DynamicTPUSlice {
				t.Errorf("DynamicTPUSlice = false, want true")
			}
			if opts.SchedulingGates != "" {
				t.Errorf("SchedulingGates = %q, want empty for TPU job", opts.SchedulingGates)
			}
			if !strings.Contains(opts.Tolerations, "google.com/tpu") {
				t.Errorf("Tolerations = %q, want google.com/tpu", opts.Tolerations)
			}
		})
	}
}

func TestK8sGPUCaseConsistency_CustomVendorResource(t *testing.T) {
	t.Parallel()
	orc := newTestK8sOrchestrator(nil)
	orc.client.Inventory = &Inventory{
		LabelScheme: SchemeGeneric,
		PoolNames:   []string{"amd-upper", "custom", "gke-sys", "nv-upper"},
		Pools: map[string]PoolCapacity{
			"amd-upper": {IsGPU: true, GPUResourceName: "AMD.COM/GPU", GPUsPerNode: 8},
			"custom":    {IsGPU: true, GPUResourceName: "vendor.example.com/CustomGPU", GPUsPerNode: 4},
			"gke-sys":   {IsGPU: true, GPUResourceName: strings.ToUpper(GKESystemTaintKey), GPUsPerNode: 1},
			"nv-upper":  {IsGPU: true, GPUResourceName: "NVIDIA.COM/GPU", GPUsPerNode: 8},
		},
	}

	gotRes := orc.client.resolveGPUResourceName("custom", "custom", JobProfile{GPUResourceName: "vendor.example.com/CustomGPU"})
	gotTols := k8sGPUTolerations(gotRes)
	wantTols := []corev1.Toleration{{Key: "vendor.example.com/CustomGPU", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}}
	if !slices.Equal(gotTols, wantTols) {
		t.Errorf("k8sGPUTolerations(%q) = %+v, want %+v", gotRes, gotTols, wantTols)
	}
}

func parseRenderedJobSet(t *testing.T, manifest string) JobSetValidationSpec {
	t.Helper()
	var js JobSetValidationSpec
	if err := k8syaml.Unmarshal([]byte(manifest), &js); err != nil {
		t.Fatalf("unmarshal rendered JobSet: %v\n%s", err, manifest)
	}
	if len(js.Spec.ReplicatedJobs) == 0 {
		t.Fatalf("rendered JobSet missing replicatedJobs:\n%s", manifest)
	}
	return js
}

func makeTPUSlicePipelineOrchestrator(tpuType, machineType string) (*Orchestrator, *k8stest.MockExecutor) {
	mockExec := k8stest.NewMockExecutor(nil)
	orc := newTestK8sOrchestrator(mockExec)
	orc.client.Namespace = "ml-ns"
	orc.client.KubeContext = "tpu-slice-ctx"
	orc.client.Addons = AddonPlan{Resolved: true, JobSetEnabled: true, KueueEnabled: false}
	orc.client.Inventory = &Inventory{
		LabelScheme:        SchemeTPUSlice,
		TPUSliceAPIPresent: true,
		PoolNames:          []string{"tpu-pool"},
		Pools: map[string]PoolCapacity{
			"tpu-pool": {
				MachineType:         machineType,
				IsTPU:               true,
				TPUType:             tpuType,
				TPUsPerNode:         4,
				AllocatableCPUMilli: 240000,
				MemMiBPerNode:       1024 * 1024,
				ReadyNodes:          4,
				Topologies:          []string{"2x2x1", "2x2x2"},
			},
		},
		TPU: &TPUInventory{
			TPUType:            tpuType,
			MachineType:        machineType,
			ChipsPerNode:       4,
			Topology:           "2x2x2",
			NodesPerSlice:      2,
			DefaultSliceName:   "other-team-2x2x2",
			Topologies:         []string{"2x2x1", "2x2x2"},
			HasPartitionLabels: true,
		},
		Slices: []SliceInfo{
			{Name: "other-team-2x2x2", TPUType: tpuType, MachineType: machineType, Topology: "2x2x2", Ready: true, State: "READY", NodesPerSlice: 2, ChipsPerNode: 4},
			{Name: "node-only-slice", TPUType: tpuType, MachineType: machineType, Topology: "", Ready: true, State: "READY", NodesPerSlice: 2, ChipsPerNode: 4},
			{Name: "terminating-slice", TPUType: tpuType, MachineType: machineType, Topology: "2x2x1", Ready: false, Terminating: true, State: "Terminating", NodesPerSlice: 1, ChipsPerNode: 4},
		},
	}
	return orc, mockExec
}

func renderTPUSliceJobSetForTest(t *testing.T, orc *Orchestrator, job *orchestrator.JobDefinition) JobSetValidationSpec {
	t.Helper()
	profile, err := orc.client.resolveK8sHardwareWithCPUValidation(job)
	if err != nil {
		t.Fatalf("resolveHardwareRequirements() err = %v", err)
	}
	opts, err := orc.prepareManifestOptions(*job, "registry.local/jax:v1", profile)
	if err != nil {
		t.Fatalf("prepareManifestOptions() err = %v", err)
	}
	manifest, err := orc.generateJobSetManifest(opts, profile)
	if err != nil {
		t.Fatalf("GenerateGKEManifest() err = %v", err)
	}
	return parseRenderedJobSet(t, manifest)
}

func assertDynamicPodTPUSliceContract(t *testing.T, podTmpl corev1.PodTemplateSpec, wantType, wantTopo string) {
	t.Helper()
	if podTmpl.Labels[tpuSliceTypeLabel] != wantType || podTmpl.Labels[tpuSliceTopologyLabel] != wantTopo {
		t.Errorf("pod labels = %v, want type=%s topology=%s", podTmpl.Labels, wantType, wantTopo)
	}
	for _, forbid := range []string{tpuSliceNameLabel, tpuSlicePrefixLabel} {
		if _, found := podTmpl.Labels[forbid]; found {
			t.Errorf("dynamic JobSet pod must never set %s: %v", forbid, podTmpl.Labels)
		}
	}
	if podTmpl.Spec.SchedulerName != tpuSliceSchedulerName {
		t.Errorf("pod schedulerName = %q, want %q", podTmpl.Spec.SchedulerName, tpuSliceSchedulerName)
	}
	if _, hasSel := podTmpl.Spec.NodeSelector[tpuSliceNameLabel]; hasSel {
		t.Errorf("fresh dynamic slice must omit nodeSelector[%s]: %v", tpuSliceNameLabel, podTmpl.Spec.NodeSelector)
	}
	if len(podTmpl.Spec.Containers[0].Ports) != 1 || podTmpl.Spec.Containers[0].Ports[0].ContainerPort != 8471 {
		t.Errorf("TPU container ports = %+v, want containerPort 8471", podTmpl.Spec.Containers[0].Ports)
	}
}

func TestTPUSlice_FreshSubsliceUsesJobSetPrefixAndSliceScheduler(t *testing.T) {
	orc, mockExec := makeTPUSlicePipelineOrchestrator("tpu7x", "tpu7x-standard-4t")
	job := orchestrator.JobDefinition{
		WorkloadName:   "fresh-subslice",
		ComputeType:    "tpu7x",
		Topology:       "2x2x1",
		NumSlices:      1,
		CommandToRun:   "python3 train.py",
		NodeConstraint: map[string]string{"topology.kubernetes.io/zone": "zone-a"},
	}
	js := renderTPUSliceJobSetForTest(t, orc, &job)
	if job.NodesPerSlice != 1 {
		t.Fatalf("NodesPerSlice = %d, want 1 for 2x2x1", job.NodesPerSlice)
	}
	assertZeroGCloudOrKueueSlicingCalls(t, mockExec.Calls)

	if js.Labels[tpuSlicePrefixLabel] != "fresh-subslice" {
		t.Errorf("JobSet metadata.labels[%s] = %q, want fresh-subslice", tpuSlicePrefixLabel, js.Labels[tpuSlicePrefixLabel])
	}
	if _, hasExcl := js.Annotations["alpha.jobset.sigs.k8s.io/exclusive-topology"]; hasExcl {
		t.Errorf("dynamic tpu-slice JobSet must omit exclusive-topology annotation: %v", js.Annotations)
	}
	podTmpl := js.Spec.ReplicatedJobs[0].Template.Spec.Template
	assertDynamicPodTPUSliceContract(t, podTmpl, "tpu7x", "2x2x1")
	for _, forbid := range []string{tpuNumSlicesAnnotation, tpuSliceGroupNameAnnotation} {
		if _, found := podTmpl.Annotations[forbid]; found {
			t.Errorf("single-slice dynamic JobSet must omit gang annotation %s: %v", forbid, podTmpl.Annotations)
		}
	}
	if podTmpl.Spec.NodeSelector["topology.kubernetes.io/zone"] != "zone-a" {
		t.Errorf("ordinary --node-constraint must be preserved: %v", podTmpl.Spec.NodeSelector)
	}
}

func TestTPUSlice_PrefixLengthGuardAndCustomSchedulerOverride(t *testing.T) {
	orc, _ := makeTPUSlicePipelineOrchestrator("tpu7x", "tpu7x-standard-4t")
	exact := strings.Repeat("a", maxTPUSlicePrefixLen)
	if got, err := orc.client.buildTPUSliceWorkloadLabels(orchestrator.JobDefinition{WorkloadName: exact}, true); err != nil || !strings.Contains(got, exact) {
		t.Fatalf("buildTPUSliceWorkloadLabels(35 chars) = (%q, %v), want valid prefix", got, err)
	}
	tooLong := strings.Repeat("a", maxTPUSlicePrefixLen+1)
	if _, err := orc.client.buildTPUSliceWorkloadLabels(orchestrator.JobDefinition{WorkloadName: tooLong}, true); err == nil || !strings.Contains(err.Error(), "35-character limit") {
		t.Fatalf("buildTPUSliceWorkloadLabels(36 chars) err = %v, want 35-character limit error", err)
	}

	job := orchestrator.JobDefinition{
		WorkloadName: "custom-sched",
		ComputeType:  "tpu7x",
		Topology:     "2x2x1",
		NumSlices:    1,
		GKEScheduler: "my-scheduler",
		CommandToRun: "python3 train.py",
	}
	js := renderTPUSliceJobSetForTest(t, orc, &job)
	if got := js.Spec.ReplicatedJobs[0].Template.Spec.Template.Spec.SchedulerName; got != "my-scheduler" {
		t.Errorf("explicit --gke-scheduler = %q, want my-scheduler", got)
	}
}

func TestTPUSlice_ParallelContainersDeclaresTPUCommPortOnce(t *testing.T) {
	orc, _ := makeTPUSlicePipelineOrchestrator("tpu7x", "tpu7x-standard-4t")
	job := orchestrator.JobDefinition{
		WorkloadName: "parallel-tpu7x",
		ComputeType:  "tpu7x",
		Topology:     "2x2x2",
		NumSlices:    1,
		CommandToRun: "python3 train.py",
	}
	profile, err := orc.client.resolveK8sHardwareWithCPUValidation(&job)
	if err != nil {
		t.Fatalf("resolveHardwareRequirements() err = %v", err)
	}
	opts, err := orc.prepareManifestOptions(job, "registry.local/jax:v1", profile)
	if err != nil {
		t.Fatalf("prepareManifestOptions() err = %v", err)
	}
	opts.ParallelContainers = 2
	manifest, err := orc.generateJobSetManifest(opts, profile)
	if err != nil {
		t.Fatalf("GenerateGKEManifest() err = %v", err)
	}
	js := parseRenderedJobSet(t, manifest)
	containers := js.Spec.ReplicatedJobs[0].Template.Spec.Template.Spec.Containers
	if len(containers) != 2 {
		t.Fatalf("len(containers) = %d, want 2 when ParallelContainers=2", len(containers))
	}
	if len(containers[0].Ports) != 1 || containers[0].Ports[0].ContainerPort != 8471 || containers[0].Ports[0].Name != "tpu-comm" {
		t.Errorf("container[0] ports = %+v, want single port 8471 (tpu-comm)", containers[0].Ports)
	}
	if len(containers[1].Ports) != 0 {
		t.Errorf("container[1] must not duplicate port 8471 / tpu-comm, got %+v", containers[1].Ports)
	}
}

func TestTPUSlice_MissingTopologyErrorsSingleAndMultiGen(t *testing.T) {
	t.Run("single_gen_suggests_ready_slice_and_shapes", func(t *testing.T) {
		orc, mockExec := makeTPUSlicePipelineOrchestrator("tpu7x", "tpu7x-standard-4t")
		job := orchestrator.JobDefinition{WorkloadName: "no-topo-job", ComputeType: "tpu7x", NumSlices: 1}
		_, err := orc.client.resolveK8sHardwareWithCPUValidation(&job)
		if err == nil {
			t.Fatalf("resolveHardwareRequirements() = nil, want --topology required error")
		}
		for _, want := range []string{
			"--topology is required to provision a new slice",
			"Cluster has tpu7x nodes with 4 chips each",
			"shapes present: 2x2x1, 2x2x2",
			"--node-constraint " + tpuSliceNameLabel + "=other-team-2x2x2",
		} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error = %q, want substring %q", err.Error(), want)
			}
		}
		if len(mockExec.Calls) != 0 {
			t.Errorf("expected zero cluster calls, got %v", mockExec.Calls)
		}
	})

	t.Run("multi_gen_scopes_chips_shapes_and_slice_to_requested_type", func(t *testing.T) {
		orc, _ := makeTPUSlicePipelineOrchestrator("v6e", "ct6e-standard-8t")
		orc.client.Inventory.Pools["tpu-pool"] = PoolCapacity{
			MachineType: "ct6e-standard-8t", IsTPU: true, TPUType: "v6e", TPUsPerNode: 8, ReadyNodes: 4, Topologies: []string{"2x4"},
		}
		orc.client.Inventory.Pools["tpu7x-pool"] = PoolCapacity{
			MachineType: "tpu7x-standard-4t", IsTPU: true, TPUType: "tpu7x", TPUsPerNode: 4, ReadyNodes: 2, Topologies: []string{"2x2x1"},
		}
		orc.client.Inventory.PoolNames = []string{"tpu-pool", "tpu7x-pool"}
		orc.client.Inventory.TPU = &TPUInventory{TPUType: "v6e", MachineType: "ct6e-standard-8t", ChipsPerNode: 8, Topologies: []string{"2x4"}}
		orc.client.Inventory.Slices = []SliceInfo{
			{Name: "v6e-ready-slice", TPUType: "v6e", MachineType: "ct6e-standard-8t", Topology: "2x4", Ready: true, NodesPerSlice: 1, ChipsPerNode: 8},
		}

		job := orchestrator.JobDefinition{WorkloadName: "tpu7x-no-topo", ComputeType: "tpu7x", NumSlices: 1}
		_, err := orc.client.resolveK8sHardwareWithCPUValidation(&job)
		if err == nil {
			t.Fatalf("resolveHardwareRequirements() = nil, want --topology error")
		}
		for _, want := range []string{"Cluster has tpu7x nodes with 4 chips each", "shapes present: 2x2x1", "--node-constraint " + tpuSliceNameLabel + "=<slice-name>"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("multi-gen error = %q, want %q", err.Error(), want)
			}
		}
		if strings.Contains(err.Error(), "v6e-ready-slice") {
			t.Errorf("multi-gen error must not suggest incompatible v6e slice: %q", err.Error())
		}
	})

	t.Run("static_reuse_with_underivable_topology_does_not_tell_user_to_pass_slice_constraint", func(t *testing.T) {
		orc, _ := makeTPUSlicePipelineOrchestrator("tpu-custom", "bm-tpu-custom")
		orc.client.Inventory.Pools["tpu-pool"] = PoolCapacity{MachineType: "bm-tpu-custom", IsTPU: true, TPUType: "tpu-custom", TPUsPerNode: 2, ReadyNodes: 2}
		orc.client.Inventory.Slices = []SliceInfo{
			{Name: "empty-topo-slice", TPUType: "tpu-custom", MachineType: "bm-tpu-custom", Topology: "", Ready: true, NodesPerSlice: 0, ChipsPerNode: 2},
		}
		job := orchestrator.JobDefinition{
			WorkloadName:   "static-empty-topo",
			ComputeType:    "bm-tpu-custom",
			NumSlices:      1,
			NodeConstraint: map[string]string{tpuSliceNameLabel: "empty-topo-slice"},
		}
		_, err := orc.client.resolveK8sHardwareWithCPUValidation(&job)
		if err == nil || !strings.Contains(err.Error(), "--topology is required for TPU machine type") {
			t.Fatalf("static reuse with empty topology err = %v, want standard --topology error", err)
		}
		if strings.Contains(err.Error(), "To reuse an existing slice") {
			t.Errorf("static reuse error must not tell user to pass --node-constraint again: %q", err.Error())
		}
	})
}

func TestTPUSlice_ShorthandPreservedOnSchemeTPUSliceWithJobSet(t *testing.T) {
	orc, _ := makeTPUSlicePipelineOrchestrator("v6e", "ct6e-standard-4t")
	orc.client.Inventory.TPU.Topologies = []string{"2x2", "2x4"}
	orc.client.Inventory.Pools["tpu-pool"] = PoolCapacity{
		MachineType:         "ct6e-standard-4t",
		IsTPU:               true,
		TPUType:             "v6e",
		TPUsPerNode:         4,
		AllocatableCPUMilli: 120000,
		MemMiBPerNode:       512 * 1024,
		ReadyNodes:          4,
		Topologies:          []string{"2x2", "2x4"},
	}
	job := orchestrator.JobDefinition{
		WorkloadName: "v6e-shorthand",
		ComputeType:  "v6e-8",
		NumSlices:    1,
		CommandToRun: "python3 train.py",
	}
	js := renderTPUSliceJobSetForTest(t, orc, &job)
	if job.Topology != "2x4" || job.NodesPerSlice != 2 {
		t.Fatalf("v6e-8 resolved (topology=%q, nodes=%d), want (2x4, 2)", job.Topology, job.NodesPerSlice)
	}
	if js.Labels[tpuSlicePrefixLabel] != "v6e-shorthand" {
		t.Errorf("JobSet metadata.labels = %v, want %s=v6e-shorthand", js.Labels, tpuSlicePrefixLabel)
	}
	podTmpl := js.Spec.ReplicatedJobs[0].Template.Spec.Template
	if podTmpl.Labels[tpuSliceTopologyLabel] != "2x4" || podTmpl.Labels[tpuSliceTypeLabel] != "v6e" {
		t.Errorf("v6e-8 pod labels = %v, want type=v6e topology=2x4", podTmpl.Labels)
	}
	if podTmpl.Spec.SchedulerName != tpuSliceSchedulerName {
		t.Errorf("v6e-8 schedulerName = %q, want %q", podTmpl.Spec.SchedulerName, tpuSliceSchedulerName)
	}
}

func TestTPUSlice_StaticReuseSingleSlice(t *testing.T) {
	orc, _ := makeTPUSlicePipelineOrchestrator("tpu7x", "tpu7x-standard-4t")
	reuseJob := orchestrator.JobDefinition{
		WorkloadName:   "reuse-job",
		NumSlices:      1,
		CommandToRun:   "python3 train.py",
		NodeConstraint: map[string]string{tpuSliceNameLabel: "other-team-2x2x2"},
	}
	js := renderTPUSliceJobSetForTest(t, orc, &reuseJob)
	if reuseJob.Topology != "2x2x2" || reuseJob.NodesPerSlice != 2 {
		t.Fatalf("reuse resolved (topology=%q, nodes=%d), want (2x2x2, 2)", reuseJob.Topology, reuseJob.NodesPerSlice)
	}
	if _, hasPrefix := js.Labels[tpuSlicePrefixLabel]; hasPrefix {
		t.Errorf("static reuse must omit JobSet label %s: %v", tpuSlicePrefixLabel, js.Labels)
	}
	if got := js.Annotations["alpha.jobset.sigs.k8s.io/exclusive-topology"]; got != tpuSliceNameLabel {
		t.Errorf("multi-host static reuse exclusive-topology = %q, want %q", got, tpuSliceNameLabel)
	}
	podTmpl := js.Spec.ReplicatedJobs[0].Template.Spec.Template
	if podTmpl.Spec.NodeSelector[tpuSliceNameLabel] != "other-team-2x2x2" || podTmpl.Spec.SchedulerName != "" {
		t.Errorf("static reuse nodeSelector=%v scheduler=%q, want pin + default scheduler", podTmpl.Spec.NodeSelector, podTmpl.Spec.SchedulerName)
	}
	if podTmpl.Labels[tpuSliceTypeLabel] != "tpu7x" || podTmpl.Labels[tpuSliceTopologyLabel] != "2x2x2" {
		t.Errorf("static reuse pod labels = %v, want type=tpu7x topology=2x2x2", podTmpl.Labels)
	}
	if _, hasName := podTmpl.Labels[tpuSliceNameLabel]; hasName {
		t.Errorf("static reuse pod labels must omit %s: %v", tpuSliceNameLabel, podTmpl.Labels)
	}

	nodeOnlyJob := orchestrator.JobDefinition{
		WorkloadName:   "node-only-reuse",
		NumSlices:      1,
		NodeConstraint: map[string]string{tpuSliceNameLabel: "node-only-slice"},
	}
	if _, err := orc.client.resolveK8sHardwareWithCPUValidation(&nodeOnlyJob); err != nil {
		t.Fatalf("node-only reuse err = %v", err)
	}
	if nodeOnlyJob.Topology != "2x2x2" || nodeOnlyJob.NodesPerSlice != 2 {
		t.Errorf("node-only reuse resolved (topology=%q, nodes=%d), want (2x2x2, 2)", nodeOnlyJob.Topology, nodeOnlyJob.NodesPerSlice)
	}
}

func TestTPUSlice_StaticReuseMultiSliceCustomType(t *testing.T) {
	orc, _ := makeTPUSlicePipelineOrchestrator("tpu-custom", "bm-host")
	orc.client.Inventory.ExplicitMode = true
	orc.client.Inventory.Pools = nil
	orc.client.Inventory.PoolNames = nil
	orc.client.Inventory.TPU = nil
	orc.client.Inventory.Slices = []SliceInfo{
		{Name: "slice-a", TPUType: "tpu-custom", MachineType: "bm-host", Topology: "2x2x2", Ready: true, NodesPerSlice: 2, ChipsPerNode: 4},
		{Name: "slice-b", TPUType: "tpu-custom", MachineType: "bm-host", Topology: "2x2x2", Ready: true, NodesPerSlice: 2, ChipsPerNode: 4},
	}
	job := orchestrator.JobDefinition{
		WorkloadName:   "multi-static-bm",
		ComputeType:    "bm-host",
		Topology:       "2x2x2",
		NumSlices:      2,
		CommandToRun:   "python3 train.py",
		NodeConstraint: map[string]string{tpuSliceNameLabel: "slice-a|slice-b"},
	}
	js := renderTPUSliceJobSetForTest(t, orc, &job)
	if _, hasPrefix := js.Labels[tpuSlicePrefixLabel]; hasPrefix {
		t.Errorf("multi-slice static reuse must omit %s: %v", tpuSlicePrefixLabel, js.Labels)
	}
	if got := js.Annotations["alpha.jobset.sigs.k8s.io/exclusive-topology"]; got != tpuSliceNameLabel {
		t.Errorf("multi-slice static exclusive-topology = %q, want %q", got, tpuSliceNameLabel)
	}
	podTmpl := js.Spec.ReplicatedJobs[0].Template.Spec.Template
	if podTmpl.Labels[tpuSliceTypeLabel] != "tpu-custom" || podTmpl.Labels[tpuSliceTopologyLabel] != "2x2x2" {
		t.Errorf("multi-slice static pod labels = %v, want type=tpu-custom topology=2x2x2", podTmpl.Labels)
	}
	if podTmpl.Spec.SchedulerName != "" || len(podTmpl.Annotations) != 0 {
		t.Errorf("multi-slice static must use default scheduler and omit gang annotations: sched=%q ann=%v", podTmpl.Spec.SchedulerName, podTmpl.Annotations)
	}
	if podTmpl.Spec.Affinity == nil || podTmpl.Spec.Affinity.NodeAffinity == nil {
		t.Fatalf("multi-slice static reuse must render nodeAffinity for slice-a|slice-b")
	}
}

func TestTPUSlice_StaticReuseRejections(t *testing.T) {
	orc, _ := makeTPUSlicePipelineOrchestrator("tpu7x", "tpu7x-standard-4t")
	cases := []struct {
		name      string
		job       orchestrator.JobDefinition
		wantParts []string
	}{
		{
			name: "conflicting_topology",
			job: orchestrator.JobDefinition{
				WorkloadName: "conflict-job", Topology: "2x2x1", NumSlices: 1,
				NodeConstraint: map[string]string{tpuSliceNameLabel: "other-team-2x2x2"},
			},
			wantParts: []string{"2x2x1", "2x2x2"},
		},
		{
			name: "node_only_topology_mismatch",
			job: orchestrator.JobDefinition{
				WorkloadName: "node-only-mismatch", Topology: "2x2x1", NumSlices: 1,
				NodeConstraint: map[string]string{tpuSliceNameLabel: "node-only-slice"},
			},
			wantParts: []string{"does not match slice"},
		},
		{
			name: "terminating_slice",
			job: orchestrator.JobDefinition{
				WorkloadName: "term-reuse", NumSlices: 1,
				NodeConstraint: map[string]string{tpuSliceNameLabel: "terminating-slice"},
			},
			wantParts: []string{"terminating"},
		},
		{
			name: "multi_slice_insufficient_static_slices",
			job: orchestrator.JobDefinition{
				WorkloadName: "multi-static", NumSlices: 2,
				NodeConstraint: map[string]string{tpuSliceNameLabel: "other-team-2x2x2"},
			},
			wantParts: []string{"--num-slices=2 requires at least 2 distinct READY slices", "omit --node-constraint"},
		},
		{
			name: "pipe_delimited_unknown_slice_rejected",
			job: orchestrator.JobDefinition{
				WorkloadName: "pipe-static", NumSlices: 2,
				NodeConstraint: map[string]string{tpuSliceNameLabel: "other-team-2x2x2|missing-slice"},
			},
			wantParts: []string{"missing-slice", "does not exist"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			j := tc.job
			_, err := orc.client.resolveK8sHardwareWithCPUValidation(&j)
			if err == nil {
				t.Fatalf("resolveHardwareRequirements() = nil, want error containing %v", tc.wantParts)
			}
			for _, part := range tc.wantParts {
				if !strings.Contains(err.Error(), part) {
					t.Errorf("err = %q, want substring %q", err.Error(), part)
				}
			}
		})
	}
}

func TestTPUSlice_StaticReuseRejectsShorthandMismatchAndDerivesV5pNodes(t *testing.T) {
	v6eOrc, _ := makeTPUSlicePipelineOrchestrator("v6e", "ct6e-standard-4t")
	v6eOrc.client.Inventory.Slices = []SliceInfo{
		{Name: "small-2x2", TPUType: "v6e", MachineType: "ct6e-standard-4t", Topology: "2x2", Ready: true, State: "READY", NodesPerSlice: 1, ChipsPerNode: 4},
	}
	mismatch := orchestrator.JobDefinition{
		WorkloadName:   "v6e-8-vs-2x2",
		ComputeType:    "v6e-8",
		NumSlices:      1,
		NodeConstraint: map[string]string{tpuSliceNameLabel: "small-2x2"},
	}
	if _, err := v6eOrc.client.resolveK8sHardwareWithCPUValidation(&mismatch); err == nil || !strings.Contains(err.Error(), "2x4") || !strings.Contains(err.Error(), "2x2") {
		t.Errorf("v6e-8 against 2x2 slice err = %v, want mismatch showing 2x4 vs 2x2", err)
	}

	for _, tc := range []struct {
		nodes int
		want  string
	}{
		{nodes: 1, want: "2x2x1"},
		{nodes: 2, want: "2x2x2"},
	} {
		got := deriveSliceTopologyFromNodes(
			&orchestrator.JobDefinition{MachineType: "ct5p-hightpu-4t", ComputeType: "v5p"},
			SliceInfo{TPUType: "v5p", MachineType: "ct5p-hightpu-4t", NodesPerSlice: tc.nodes, ChipsPerNode: 4},
		)
		if got != tc.want {
			t.Errorf("deriveSliceTopologyFromNodes(v5p, %d nodes) = %q, want %q", tc.nodes, got, tc.want)
		}
	}
}

func TestTPUSlice_MultiSliceGangAnnotations(t *testing.T) {
	orc, _ := makeTPUSlicePipelineOrchestrator("tpu7x", "tpu7x-standard-4t")
	job := orchestrator.JobDefinition{
		WorkloadName: "gang-train",
		ComputeType:  "tpu7x",
		Topology:     "2x2x1",
		NumSlices:    2,
		CommandToRun: "python3 train.py",
	}
	js := renderTPUSliceJobSetForTest(t, orc, &job)
	if js.Labels[tpuSlicePrefixLabel] != "gang-train" {
		t.Errorf("multi-slice JobSet label %s = %q, want gang-train", tpuSlicePrefixLabel, js.Labels[tpuSlicePrefixLabel])
	}
	if jobLabels := js.Spec.ReplicatedJobs[0].Template.Labels; jobLabels[tpuSliceTypeLabel] != "tpu7x" || jobLabels[tpuSliceTopologyLabel] != "2x2x1" {
		t.Errorf("multi-slice replicatedJob template.metadata.labels = %v, want type=tpu7x topology=2x2x1", jobLabels)
	}
	podTmpl := js.Spec.ReplicatedJobs[0].Template.Spec.Template
	if _, hasName := podTmpl.Labels[tpuSliceNameLabel]; hasName {
		t.Errorf("multi-slice pod must never emit slice-name: %v", podTmpl.Labels)
	}
	if _, hasPrefix := podTmpl.Labels[tpuSlicePrefixLabel]; hasPrefix {
		t.Errorf("multi-slice pod must not emit slice-prefix: %v", podTmpl.Labels)
	}
	if podTmpl.Annotations[tpuNumSlicesAnnotation] != "2" || podTmpl.Annotations[tpuSliceGroupNameAnnotation] != "gang-train" {
		t.Errorf("multi-slice annotations = %v, want num-slices=2 and slice-group-name=gang-train", podTmpl.Annotations)
	}
	if podTmpl.Spec.SchedulerName != tpuSliceSchedulerName {
		t.Errorf("multi-slice schedulerName = %q, want %q", podTmpl.Spec.SchedulerName, tpuSliceSchedulerName)
	}
	if _, hasSel := podTmpl.Spec.NodeSelector[tpuSliceNameLabel]; hasSel {
		t.Errorf("multi-slice fresh provisioning must omit nodeSelector[%s]", tpuSliceNameLabel)
	}

	// Pathways, non-TPU, single-slice, whitespace name, and static-slice jobs must never receive dynamic gang annotations.
	for _, tc := range []struct {
		name      string
		job       orchestrator.JobDefinition
		isTPU     bool
		numSlices int
	}{
		{"pathways", orchestrator.JobDefinition{WorkloadName: "pw-job", IsPathwaysJob: true}, true, 2},
		{"static_slice", orchestrator.JobDefinition{WorkloadName: "st-job", NodeConstraint: map[string]string{tpuSliceNameLabel: "slice-a"}}, true, 2},
		{"non_tpu", orchestrator.JobDefinition{WorkloadName: "cpu-job"}, false, 2},
		{"single_slice", orchestrator.JobDefinition{WorkloadName: "single-job"}, true, 1},
		{"whitespace_name", orchestrator.JobDefinition{WorkloadName: "   "}, true, 2},
	} {
		dynamic := orc.client.isDynamicTPUSliceWorkload(tc.job, tc.isTPU)
		if got := buildTPUSliceGangAnnotations(tc.job.WorkloadName, tc.numSlices, dynamic); got != nil {
			t.Errorf("buildTPUSliceGangAnnotations(%s, dynamic=%v) = %v, want nil", tc.name, dynamic, got)
		}
	}
}

func TestTPUSlice_ResolveTypeLabelEdgeCases(t *testing.T) {
	customOrc, _ := makeTPUSlicePipelineOrchestrator("v6e", "ct6e-standard-4t")
	customPool := PoolCapacity{MachineType: "bm-host", IsTPU: true, TPUType: "tpu-custom", TPUsPerNode: 4}
	customOrc.client.Inventory.Pools["custom-pool"] = customPool
	customOrc.client.Inventory.PoolNames = append(customOrc.client.Inventory.PoolNames, "custom-pool")
	if got := customOrc.client.resolveTPUSliceTypeLabel(orchestrator.JobDefinition{MachineType: "bm-host"}, JobProfile{K8sPool: &customPool}); got != "tpu-custom" {
		t.Errorf("resolveTPUSliceTypeLabel(bm-host via K8sPool) = %q, want tpu-custom", got)
	}
	if got := customOrc.client.resolveTPUSliceTypeLabel(orchestrator.JobDefinition{MachineType: "bm-host"}, JobProfile{}); got != "tpu-custom" {
		t.Errorf("resolveTPUSliceTypeLabel(bm-host via pool lookup) = %q, want tpu-custom", got)
	}
	if got := customOrc.client.resolveTPUSliceTypeLabel(orchestrator.JobDefinition{MachineType: "tpu7x-standard-4t"}, JobProfile{}); got != "tpu7x" {
		t.Errorf("resolveTPUSliceTypeLabel(explicit MachineType, empty ComputeType) = %q, want tpu7x", got)
	}
}

func TestTPUSlice_HybridClusterOmitsGKENodePoolExclusiveTopology(t *testing.T) {
	orc, _ := makeTPUSlicePipelineOrchestrator("tpu7x", "tpu7x-standard-4t")
	orc.client.Inventory.Pools["cpu-gke"] = PoolCapacity{NodePoolName: "gke-cpu-pool", MachineType: "n2-standard-8"}
	orc.client.Inventory.PoolNames = append(orc.client.Inventory.PoolNames, "cpu-gke")
	job := orchestrator.JobDefinition{
		WorkloadName: "hybrid-2x2x2",
		ComputeType:  "tpu7x",
		Topology:     "2x2x2",
		NumSlices:    1,
		CommandToRun: "python3 train.py",
	}
	js := renderTPUSliceJobSetForTest(t, orc, &job)
	if got := js.Annotations["alpha.jobset.sigs.k8s.io/exclusive-topology"]; got != "" {
		t.Errorf("SchemeTPUSlice dynamic multi-host TPU JobSet must omit exclusive-topology, got %q", got)
	}
}

func TestTPUSlice_StaleCustomTemplatesRejectedWithHint(t *testing.T) {
	const podWithSchedAndPort = `{{- define "pod_template" -}}
metadata:
  labels:
    gcluster.google.com/workload: {{.WorkloadName}}
{{- if .PodLabels }}
{{reindent 4 (StructuralData .PodLabels)}}
{{- end }}
spec:
  schedulerName: {{.SchedulerName}}
  restartPolicy: Never
  containers:
  {{- range .Containers }}
  - name: {{ .Name }}
    image: {{ $.FullImageName }}
    ports:
    - containerPort: 8471
    command:
    {{- range $.Command }}
    - {{ printf "%q" . }}
    {{- end }}
  {{- end }}
{{- end -}}`

	cases := []struct {
		name        string
		fileName    string
		content     string
		numSlice    int
		staticSlice string
		wantSub     string
	}{
		{
			name:     "missing_workload_labels_slice_prefix",
			fileName: "base.tmpl",
			content:  "{{- define \"workload_labels\" -}}\ngcluster.google.com/workload: {{.WorkloadName}}\n{{- end -}}",
			numSlice: 1,
			wantSub:  "JobSet metadata.labels is missing required TPU slice label " + tpuSlicePrefixLabel,
		},
		{
			name:     "forbidden_slice_name_on_dynamic_jobset_labels",
			fileName: "base.tmpl",
			content:  "{{- define \"workload_labels\" -}}\ngcluster.google.com/workload: {{.WorkloadName}}\ntpu.google.com/slice-prefix: {{.WorkloadName}}\ntpu.google.com/slice-name: bad-static\n{{- end -}}",
			numSlice: 1,
			wantSub:  "JobSet metadata.labels must not set " + tpuSliceNameLabel,
		},
		{
			name:        "forbidden_slice_prefix_on_static_jobset_labels",
			fileName:    "base.tmpl",
			content:     "{{- define \"workload_labels\" -}}\ngcluster.google.com/workload: {{.WorkloadName}}\ntpu.google.com/slice-prefix: unwanted\n{{- end -}}",
			numSlice:    1,
			staticSlice: "other-team-2x2x2",
			wantSub:     "JobSet metadata.labels must not set " + tpuSlicePrefixLabel,
		},
		{
			name:        "forbidden_scheduler_slice_prefix_on_static_jobset_labels",
			fileName:    "base.tmpl",
			content:     "{{- define \"workload_labels\" -}}\ngcluster.google.com/workload: {{.WorkloadName}}\nslice-scheduler.tpu.google.com/slice-prefix: unwanted\n{{- end -}}",
			numSlice:    1,
			staticSlice: "other-team-2x2x2",
			wantSub:     "JobSet metadata.labels must not set " + tpuSliceSchedulerPrefixLabel,
		},
		{
			name:     "missing_scheduler_name",
			fileName: "base.tmpl",
			content:  strings.ReplaceAll(podWithSchedAndPort, "  schedulerName: {{.SchedulerName}}\n", ""),
			numSlice: 1,
			wantSub:  `missing required schedulerName "slice-scheduler"`,
		},
		{
			name:     "missing_gang_annotations",
			fileName: "base.tmpl",
			content:  podWithSchedAndPort,
			numSlice: 2,
			wantSub:  "missing required TPU slice gang annotation",
		},
		{
			name:     "missing_pod_labels",
			fileName: "base.tmpl",
			content:  strings.ReplaceAll(podWithSchedAndPort, "{{- if .PodLabels }}\n{{reindent 4 (StructuralData .PodLabels)}}\n{{- end }}\n", ""),
			numSlice: 1,
			wantSub:  "missing required TPU slice pod label",
		},
		{
			name:     "missing_comm_port_8471",
			fileName: "base.tmpl",
			content:  strings.ReplaceAll(podWithSchedAndPort, "    ports:\n    - containerPort: 8471\n", ""),
			numSlice: 1,
			wantSub:  "missing required TPU communication containerPort 8471",
		},
		{
			name:     "forbidden_slice_name_on_dynamic_pod_template",
			fileName: "base.tmpl",
			content:  strings.Replace(podWithSchedAndPort, "    gcluster.google.com/workload: {{.WorkloadName}}", "    gcluster.google.com/workload: {{.WorkloadName}}\n    tpu.google.com/slice-name: stale", 1),
			numSlice: 1,
			wantSub:  "must not set pod label " + tpuSliceNameLabel,
		},
		{
			name:        "forbidden_slice_prefix_on_static_pod_template",
			fileName:    "base.tmpl",
			content:     strings.Replace(podWithSchedAndPort, "    gcluster.google.com/workload: {{.WorkloadName}}", "    gcluster.google.com/workload: {{.WorkloadName}}\n    tpu.google.com/slice-prefix: stale", 1),
			numSlice:    1,
			staticSlice: "other-team-2x2x2",
			wantSub:     "must not set pod label " + tpuSlicePrefixLabel,
		},
		{
			name:     "forbidden_scheduler_slice_prefix_on_pod_template",
			fileName: "base.tmpl",
			content:  strings.Replace(podWithSchedAndPort, "    gcluster.google.com/workload: {{.WorkloadName}}", "    gcluster.google.com/workload: {{.WorkloadName}}\n    slice-scheduler.tpu.google.com/slice-prefix: stale", 1),
			numSlice: 1,
			wantSub:  "must not set pod label " + tpuSliceSchedulerPrefixLabel,
		},
		{
			name:     "forbidden_slice_name_node_selector_on_dynamic_pod_template",
			fileName: "base.tmpl",
			content:  strings.Replace(podWithSchedAndPort, "  restartPolicy: Never", "  nodeSelector:\n    tpu.google.com/slice-name: \"\"\n  restartPolicy: Never", 1),
			numSlice: 1,
			wantSub:  "must not target " + tpuSliceNameLabel + " in nodeSelector or nodeAffinity",
		},
		{
			name:     "forbidden_slice_name_node_affinity_on_dynamic_pod_template",
			fileName: "base.tmpl",
			content:  strings.Replace(podWithSchedAndPort, "  restartPolicy: Never", "  affinity:\n    nodeAffinity:\n      requiredDuringSchedulingIgnoredDuringExecution:\n        nodeSelectorTerms:\n        - matchExpressions:\n          - key: tpu.google.com/slice-name\n            operator: In\n            values:\n            - s1\n  restartPolicy: Never", 1),
			numSlice: 1,
			wantSub:  "must not target " + tpuSliceNameLabel + " in nodeSelector or nodeAffinity",
		},
		{
			name:     "forbidden_exclusive_topology_on_dynamic_jobset",
			fileName: "jobset.tmpl",
			content: `apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: {{.WorkloadName}}
  labels:
{{(StructuralData (.RenderBlock "workload_labels" 4))}}
  annotations:
    alpha.jobset.sigs.k8s.io/exclusive-topology: cloud.google.com/gke-nodepool
spec:
  replicatedJobs:
    - name: main-job
      replicas: {{.NumSlices}}
      template:
        spec:
          completionMode: Indexed
          parallelism: {{.NodesPerSlice}}
          completions: {{.NodesPerSlice}}
          template:
{{(StructuralData (.RenderBlock "pod_template" 12))}}`,
			numSlice: 1,
			wantSub:  "must not set alpha.jobset.sigs.k8s.io/exclusive-topology",
		},
		{
			name:     "forbidden_replicated_job_exclusive_topology_on_dynamic_jobset",
			fileName: "jobset.tmpl",
			content: `apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: {{.WorkloadName}}
  labels:
{{(StructuralData (.RenderBlock "workload_labels" 4))}}
spec:
  replicatedJobs:
    - name: main-job
      replicas: {{.NumSlices}}
      template:
        metadata:
          annotations:
            alpha.jobset.sigs.k8s.io/exclusive-topology: tpu.google.com/slice-name
        spec:
          completionMode: Indexed
          parallelism: {{.NodesPerSlice}}
          completions: {{.NodesPerSlice}}
          template:
{{(StructuralData (.RenderBlock "pod_template" 12))}}`,
			numSlice: 1,
			wantSub:  "template.metadata.annotations must not set alpha.jobset.sigs.k8s.io/exclusive-topology",
		},
		{
			name:     "missing_replicated_job_template_labels_on_dynamic_jobset",
			fileName: "jobset.tmpl",
			content: `apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: {{.WorkloadName}}
  labels:
{{(StructuralData (.RenderBlock "workload_labels" 4))}}
spec:
  replicatedJobs:
    - name: main-job
      replicas: {{.NumSlices}}
      template:
        spec:
          completionMode: Indexed
          parallelism: {{.NodesPerSlice}}
          completions: {{.NodesPerSlice}}
          template:
{{(StructuralData (.RenderBlock "pod_template" 12))}}`,
			numSlice: 1,
			wantSub:  "template.metadata.labels is missing required TPU slice label",
		},
		{
			name:     "forbidden_slice_name_on_replicated_job_template_labels",
			fileName: "jobset.tmpl",
			content: `apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: {{.WorkloadName}}
  labels:
{{(StructuralData (.RenderBlock "workload_labels" 4))}}
spec:
  replicatedJobs:
    - name: main-job
      replicas: {{.NumSlices}}
      template:
        metadata:
          labels:
            tpu.google.com/type: tpu7x
            tpu.google.com/topology: 2x2x2
            slice-scheduler.tpu.google.com/slice-name: stolen-slice
        spec:
          completionMode: Indexed
          parallelism: {{.NodesPerSlice}}
          completions: {{.NodesPerSlice}}
          template:
{{(StructuralData (.RenderBlock "pod_template" 12))}}`,
			numSlice: 1,
			wantSub:  "template.metadata.labels must not set " + tpuSliceSchedulerNameLabel,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orc, _ := makeTPUSlicePipelineOrchestrator("tpu7x", "tpu7x-standard-4t")
			tmplDir := t.TempDir()
			if err := os.WriteFile(filepath.Join(tmplDir, tc.fileName), []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			orc.client.CustomTemplatesPath = tmplDir
			job := orchestrator.JobDefinition{
				WorkloadName: "stale-tmpl-job",
				ComputeType:  "tpu7x",
				Topology:     "2x2x2",
				NumSlices:    tc.numSlice,
				CommandToRun: "python3 train.py",
			}
			if tc.staticSlice != "" {
				job.NodeConstraint = map[string]string{tpuSliceNameLabel: tc.staticSlice}
			}
			profile, err := orc.client.resolveK8sHardwareWithCPUValidation(&job)
			if err != nil {
				t.Fatalf("resolveHardwareRequirements() err = %v", err)
			}
			opts, err := orc.prepareManifestOptions(job, "registry.local/jax:v1", profile)
			if err != nil {
				t.Fatalf("prepareManifestOptions() err = %v", err)
			}
			_, err = orc.generateJobSetManifest(opts, profile)
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) || !strings.Contains(err.Error(), "gke-template-extract") {
				t.Fatalf("GenerateGKEManifest(%s) err = %v, want %q + gke-template-extract hint", tc.name, err, tc.wantSub)
			}
		})
	}
}

func TestTPUSlice_BlankSliceNameConstraintRejected(t *testing.T) {
	for _, rawVal := range []string{"", "   "} {
		orc, _ := makeTPUSlicePipelineOrchestrator("tpu7x", "tpu7x-standard-4t")
		orc.client.Inventory.Pools["cpu"] = PoolCapacity{MachineType: "n2-standard-8", AllocatableCPUMilli: 8000}
		orc.client.Inventory.PoolNames = append(orc.client.Inventory.PoolNames, "cpu")
		for _, ct := range []string{"tpu7x", "bm-host", "n2-standard-8"} {
			job := orchestrator.JobDefinition{
				WorkloadName:   "blank-slice",
				ComputeType:    ct,
				Topology:       "2x2x2",
				NumSlices:      1,
				NodeConstraint: map[string]string{tpuSliceNameLabel: rawVal},
			}
			_, err := orc.client.resolveK8sHardwareWithCPUValidation(&job)
			if err == nil || !strings.Contains(err.Error(), "value must not be empty") {
				t.Errorf("resolveHardwareRequirements(ct=%q, slice=%q) err = %v, want empty value error", ct, rawVal, err)
			}
		}
	}
}

func TestTPUSlice_ExplicitModeAndMissingSliceCustomMachineType(t *testing.T) {
	t.Run("explicit_mode_slice_inventory_unavailable_custom_machine_resolves_as_tpu", func(t *testing.T) {
		orc := newTestK8sOrchestrator(k8stest.NewMockExecutor(nil))
		orc.client.Addons = AddonPlan{Resolved: true, JobSetEnabled: true}
		orc.client.Inventory = &Inventory{
			LabelScheme:               SchemeTPUSlice,
			TPUSliceAPIPresent:        true,
			ExplicitMode:              true,
			SliceInventoryUnavailable: true,
		}
		job := orchestrator.JobDefinition{
			WorkloadName:   "bm-explicit",
			ComputeType:    "custom-bm-tpu",
			Topology:       "2x2x2",
			NumSlices:      1,
			NodeConstraint: map[string]string{tpuSliceNameLabel: "my-slice"},
		}
		profile, err := orc.client.resolveK8sHardwareWithCPUValidation(&job)
		if err != nil {
			t.Fatalf("resolveHardwareRequirements(ExplicitMode custom-bm-tpu) err = %v", err)
		}
		if !profile.IsTPU {
			t.Errorf("profile.IsTPU = false, want true for custom-bm-tpu with slice-name constraint")
		}
	})

	t.Run("missing_slice_with_custom_machine_fails_instead_of_cpu_fallback", func(t *testing.T) {
		orc := newTestK8sOrchestrator(k8stest.NewMockExecutor(nil))
		orc.client.Addons = AddonPlan{Resolved: true, JobSetEnabled: true}
		orc.client.Inventory = &Inventory{
			LabelScheme:        SchemeTPUSlice,
			TPUSliceAPIPresent: true,
			Slices:             []SliceInfo{{Name: "real-slice", TPUType: "tpu-custom", Topology: "2x2x2", Ready: true, State: "READY"}},
		}
		job := orchestrator.JobDefinition{
			WorkloadName:   "bm-missing",
			ComputeType:    "custom-bm-tpu",
			NumSlices:      1,
			NodeConstraint: map[string]string{tpuSliceNameLabel: "missing-slice"},
		}
		_, err := orc.client.resolveK8sHardwareWithCPUValidation(&job)
		if err == nil || !strings.Contains(err.Error(), `TPU slice "missing-slice" does not exist`) {
			t.Fatalf("resolveHardwareRequirements(missing slice custom-bm-tpu) err = %v, want missing slice error", err)
		}
	})
}

func TestTPUSlice_IdleBareMetalPoolBackfilledTypeAndMissingTopoHint(t *testing.T) {
	orc := newTestK8sOrchestrator(k8stest.NewMockExecutor(nil))
	orc.client.Addons = AddonPlan{Resolved: true, JobSetEnabled: true}
	orc.client.Inventory = &Inventory{
		LabelScheme:        SchemeTPUSlice,
		TPUSliceAPIPresent: true,
		TPU: &TPUInventory{
			TPUType:      "tpu-custom",
			MachineType:  "bm-host",
			ChipsPerNode: 4,
			Topologies:   []string{"2x2x2", "2x2x4"},
		},
		PoolNames: []string{"bm-host"},
		Pools: map[string]PoolCapacity{
			"bm-host": {MachineType: "bm-host", IsTPU: true, TPUType: "", TPUsPerNode: 4, TotalNodes: 4, ReadyNodes: 4},
		},
		Slices: []SliceInfo{
			{Name: "unlabeled-custom", TPUType: "tpu-custom", ChipsPerNode: 4, Ready: true, NodesLabeledKnown: true, NodesLabeled: false},
			{Name: "wrong-chips-custom", TPUType: "tpu-custom", ChipsPerNode: 1, Ready: true, NodesLabeledKnown: true, NodesLabeled: true},
			{Name: "ready-custom-4t", TPUType: "tpu-custom", ChipsPerNode: 4, Ready: true, NodesLabeledKnown: true, NodesLabeled: true},
		},
	}

	dynJob := orchestrator.JobDefinition{
		WorkloadName: "bm-dyn",
		ComputeType:  "bm-host",
		Topology:     "2x2x2",
		NumSlices:    1,
		CommandToRun: "python3 train.py",
	}
	js := renderTPUSliceJobSetForTest(t, orc, &dynJob)
	if got := js.Spec.ReplicatedJobs[0].Template.Spec.Template.Labels[tpuSliceTypeLabel]; got != "tpu-custom" {
		t.Errorf("idle bare-metal pool tpu.google.com/type = %q, want tpu-custom (from PartitionTree-backfilled inv.TPU)", got)
	}

	noTopo := orchestrator.JobDefinition{WorkloadName: "bm-notopo", ComputeType: "bm-host", NumSlices: 1}
	_, err := orc.client.resolveK8sHardwareWithCPUValidation(&noTopo)
	if err == nil {
		t.Fatalf("expected missing --topology error for bm-host")
	}
	for _, want := range []string{"tpu-custom nodes with 4 chips each", "2x2x2, 2x2x4", tpuSliceNameLabel + "=ready-custom-4t"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing --topology error missing %q:\n%s", want, err.Error())
		}
	}

	// Same-gen mixed chip-count: 1t pool without topologies must not bleed 4t primary topologies or 4t slice hints.
	orc.client.Inventory.Pools["bm-1t"] = PoolCapacity{MachineType: "bm-1t", IsTPU: true, TPUType: "tpu-custom", TPUsPerNode: 1, TotalNodes: 2, ReadyNodes: 2}
	orc.client.Inventory.PoolNames = append(orc.client.Inventory.PoolNames, "bm-1t")
	noTopo1t := orchestrator.JobDefinition{WorkloadName: "bm-1t-notopo", ComputeType: "bm-1t", NumSlices: 1}
	_, err1t := orc.client.resolveK8sHardwareWithCPUValidation(&noTopo1t)
	if err1t == nil || strings.Contains(err1t.Error(), "2x2x2") || !strings.Contains(err1t.Error(), tpuSliceNameLabel+"=wrong-chips-custom") {
		t.Errorf("1t mixed-chip missing --topology err = %v, want no 4t shapes and 1t slice hint", err1t)
	}
}

func TestTPUSlice_ExplicitModeNonGCETPUTypes(t *testing.T) {
	for _, ct := range []string{"tpu-custom-a", "tpu-custom-b", "tpu0-custom", "ct0x-standard-4t"} {
		orc := newTestK8sOrchestrator(k8stest.NewMockExecutor(nil))
		orc.client.Addons = AddonPlan{Resolved: true, JobSetEnabled: true}
		orc.client.Inventory = &Inventory{
			LabelScheme:        SchemeTPUSlice,
			TPUSliceAPIPresent: true,
			ExplicitMode:       true,
		}
		job := orchestrator.JobDefinition{
			WorkloadName: "exp-" + ct,
			ComputeType:  ct,
			Topology:     "2x2x2",
			NumSlices:    1,
		}
		profile, err := orc.client.resolveK8sHardwareWithCPUValidation(&job)
		if err != nil {
			t.Fatalf("resolveHardwareRequirements(%s ExplicitMode) err = %v", ct, err)
		}
		if !profile.IsTPU || job.NodesPerSlice != 2 {
			t.Errorf("%s ExplicitMode = (IsTPU=%v, NodesPerSlice=%d), want (true, 2)", ct, profile.IsTPU, job.NodesPerSlice)
		}
	}

	// Non-TPU machine names containing "tpu" or starting with "ct" must NOT be misclassified as TPU in ExplicitMode.
	for _, tc := range []struct {
		computeType string
		wantCPU     bool
	}{
		{"output-worker", true},
		{"output-gpu-worker", false},
		{"ct-worker", true},
		{"ct-standard-16", true},
	} {
		orc := newTestK8sOrchestrator(k8stest.NewMockExecutor(nil))
		orc.client.Addons = AddonPlan{Resolved: true, JobSetEnabled: true}
		orc.client.Inventory = &Inventory{
			LabelScheme:        SchemeTPUSlice,
			TPUSliceAPIPresent: true,
			ExplicitMode:       true,
		}
		job := orchestrator.JobDefinition{
			WorkloadName:      "exp-non-tpu",
			ComputeType:       tc.computeType,
			NumNodesSpecified: true,
			NodesPerSlice:     2,
			NumSlices:         1,
		}
		profile, err := orc.client.resolveK8sHardwareWithCPUValidation(&job)
		if err != nil {
			t.Fatalf("resolveHardwareRequirements(%s ExplicitMode --num-nodes 2) err = %v", tc.computeType, err)
		}
		if profile.IsTPU || profile.IsCPUMachine != tc.wantCPU {
			t.Errorf("%s ExplicitMode profile = %+v, want IsTPU=false IsCPUMachine=%v", tc.computeType, profile, tc.wantCPU)
		}
	}
}

func TestTPUSlice_StaticReuseRejectsUnlabeledNodesAndProvesNodeCountAuthority(t *testing.T) {
	orc, _ := makeTPUSlicePipelineOrchestrator("tpu7x", "tpu7x-standard-4t")
	orc.client.Inventory.Slices = append(orc.client.Inventory.Slices,
		SliceInfo{Name: "unlabeled-reason", TPUType: "tpu7x", MachineType: "tpu7x-standard-4t", Topology: "2x2x2", Ready: true, State: "READY", NodesLabeledKnown: true, NodesLabeled: false, NodesLabeledReason: "LabelingNodes", NodesPerSlice: 2, ChipsPerNode: 4},
		SliceInfo{Name: "unlabeled-default", TPUType: "tpu7x", MachineType: "tpu7x-standard-4t", Topology: "2x2x2", Ready: true, State: "READY", NodesLabeledKnown: true, NodesLabeled: false, NodesPerSlice: 2, ChipsPerNode: 4},
		SliceInfo{Name: "auth-nodes-4", TPUType: "tpu7x", MachineType: "tpu7x-standard-4t", Topology: "2x2x2", Ready: true, State: "READY", NodesPerSlice: 4, ChipsPerNode: 4},
	)

	for _, tc := range []struct {
		slice, wantState string
	}{
		{"unlabeled-reason", "LabelingNodes"},
		{"unlabeled-default", "SliceNodesLabeled=False"},
	} {
		job := orchestrator.JobDefinition{
			WorkloadName:   "unlabeled-reuse",
			NumSlices:      1,
			NodeConstraint: map[string]string{tpuSliceNameLabel: tc.slice},
		}
		if _, err := orc.client.resolveK8sHardwareWithCPUValidation(&job); err == nil || !strings.Contains(err.Error(), tc.wantState) {
			t.Errorf("static reuse(%s) err = %v, want rejection containing %q", tc.slice, err, tc.wantState)
		}
	}

	// SliceInfo.NodesPerSlice (4) differs from 2x2x2/4-chips topology math (2) and must be authoritative.
	authJob := orchestrator.JobDefinition{
		WorkloadName:   "auth-reuse",
		NumSlices:      1,
		NodeConstraint: map[string]string{tpuSliceNameLabel: "auth-nodes-4"},
	}
	if _, err := orc.client.resolveK8sHardwareWithCPUValidation(&authJob); err != nil {
		t.Fatalf("resolveHardwareRequirements(auth-nodes-4) err = %v", err)
	}
	if authJob.NodesPerSlice != 4 {
		t.Errorf("authJob.NodesPerSlice = %d, want authoritative SliceInfo.NodesPerSlice=4", authJob.NodesPerSlice)
	}

	// Multi-slice static reuse rejects slices with mismatched NodesPerSlice.
	mismatchJob := orchestrator.JobDefinition{
		WorkloadName:   "mismatch-reuse",
		NumSlices:      2,
		NodeConstraint: map[string]string{tpuSliceNameLabel: "other-team-2x2x2|auth-nodes-4"},
	}
	if _, err := orc.client.resolveK8sHardwareWithCPUValidation(&mismatchJob); err == nil || !strings.Contains(err.Error(), "does not match slice") {
		t.Errorf("multi-slice mismatched NodesPerSlice err = %v, want node-count mismatch error", err)
	}
}

func TestTPUSlice_LongWorkloadNameFailsBeforeImageBuild(t *testing.T) {
	orc, _ := makeTPUSlicePipelineOrchestrator("tpu7x", "tpu7x-standard-4t")
	longJob := orchestrator.JobDefinition{
		WorkloadName: strings.Repeat("a", maxTPUSlicePrefixLen+1),
		ComputeType:  "tpu7x",
		Topology:     "2x2x2",
		NumSlices:    1,
	}
	_, err := orc.client.resolveK8sHardwareWithCPUValidation(&longJob)
	if err == nil || !strings.Contains(err.Error(), "35-character limit") {
		t.Fatalf("resolveHardwareRequirements(36-char dynamic workload) err = %v, want pre-image-build 35-char error", err)
	}
}

func TestTPUSlice_MissingTopologyErrorGatingAndMultiSliceHint(t *testing.T) {
	t.Setenv(LabelSchemeEnvVar, string(SchemeTPUSlice))
	nilInvOrc := newTestK8sOrchestrator(k8stest.NewMockExecutor(nil))
	nilInvOrc.client.Addons = AddonPlan{Resolved: true, JobSetEnabled: true}
	errNil := nilInvOrc.client.missingTPUSliceTopologyError(&orchestrator.JobDefinition{ComputeType: "tpu7x-standard-4t", MachineType: "tpu7x-standard-4t", NumSlices: 1})
	if strings.Contains(errNil.Error(), "Cluster has") || !strings.Contains(errNil.Error(), tpuSliceNameLabel+"=<slice-name>") {
		t.Errorf("nil-inventory missing topology err = %q, want no 'Cluster has' and <slice-name> hint", errNil)
	}

	v6eOrc, _ := makeTPUSlicePipelineOrchestrator("v6e", "ct6e-standard-4t")
	v6eOrc.client.Inventory.Slices = []SliceInfo{{Name: "v6e-ready", TPUType: "v6e", ChipsPerNode: 4, Ready: true}}
	errUnmatched := v6eOrc.client.missingTPUSliceTopologyError(&orchestrator.JobDefinition{ComputeType: "tpu7x-standard-4t", MachineType: "tpu7x-standard-4t", NumSlices: 1})
	if strings.Contains(errUnmatched.Error(), "Cluster has") || strings.Contains(errUnmatched.Error(), "v6e-ready") {
		t.Errorf("unmatched-family missing topology err = %q, want no 'Cluster has' and no v6e-ready hint", errUnmatched)
	}

	multiOrc, _ := makeTPUSlicePipelineOrchestrator("tpu7x", "tpu7x-standard-4t")
	multiOrc.client.Inventory.Slices = []SliceInfo{
		{Name: "slice-a", TPUType: "tpu7x", ChipsPerNode: 4, Topology: "2x2x1", NodesPerSlice: 1, Ready: true},
		{Name: "slice-b", TPUType: "tpu7x", ChipsPerNode: 4, Topology: "2x2x1", NodesPerSlice: 1, Ready: true},
	}
	errMulti := multiOrc.client.missingTPUSliceTopologyError(&orchestrator.JobDefinition{ComputeType: "tpu7x", NumSlices: 2})
	if !strings.Contains(errMulti.Error(), tpuSliceNameLabel+"=slice-a|slice-b") {
		t.Errorf("2-slice missing topology err = %q, want slice-a|slice-b hint", errMulti)
	}
	errThree := multiOrc.client.missingTPUSliceTopologyError(&orchestrator.JobDefinition{ComputeType: "tpu7x", NumSlices: 3})
	if !strings.Contains(errThree.Error(), tpuSliceNameLabel+"=<slice-1>|...|<slice-3>") {
		t.Errorf("3-slice missing topology err = %q, want <slice-1>|...|<slice-3> hint", errThree)
	}
	multiOrc.client.Inventory.Slices = multiOrc.client.Inventory.Slices[:1]
	errTwoPlaceholder := multiOrc.client.missingTPUSliceTopologyError(&orchestrator.JobDefinition{ComputeType: "tpu7x", NumSlices: 2})
	if !strings.Contains(errTwoPlaceholder.Error(), tpuSliceNameLabel+"=<slice-1>|<slice-2>") {
		t.Errorf("2-slice with 1 ready slice err = %q, want <slice-1>|<slice-2> hint", errTwoPlaceholder)
	}
}

func TestTPUSlice_OmittedTopologyMultiHostSliceAccepts1tAnd8t(t *testing.T) {
	s6e, err := parseTPUSliceJSON(`{"metadata":{"name":"s-6e-8t"},"spec":{"type":"v6e"},"status":{"conditions":[{"type":"Ready","status":"True","reason":"READY"}]}}`, defaultTPUHardwareResolver)
	if err != nil {
		t.Fatalf("parseTPUSliceJSON(v6e) err = %v", err)
	}
	s7x, err := parseTPUSliceJSON(`{"metadata":{"name":"s-7x-1t"},"spec":{"type":"tpu7x"},"status":{"conditions":[{"type":"Ready","status":"True","reason":"READY"}]}}`, defaultTPUHardwareResolver)
	if err != nil {
		t.Fatalf("parseTPUSliceJSON(tpu7x) err = %v", err)
	}
	s6e.NodesPerSlice = 1
	s7x.NodesPerSlice = 1

	orc := newTestK8sOrchestrator(k8stest.NewMockExecutor(nil))
	orc.client.Addons = AddonPlan{Resolved: true, JobSetEnabled: true}
	orc.client.Inventory = &Inventory{
		LabelScheme:        SchemeTPUSlice,
		TPUSliceAPIPresent: true,
		Slices:             []SliceInfo{s6e, s7x},
	}

	job8t := orchestrator.JobDefinition{
		WorkloadName:   "job-v6e-8t",
		ComputeType:    "ct6e-standard-8t",
		NumSlices:      1,
		NodeConstraint: map[string]string{tpuSliceNameLabel: "s-6e-8t"},
	}
	if _, err := orc.client.resolveK8sHardwareWithCPUValidation(&job8t); err != nil || job8t.Topology != "2x4" {
		t.Fatalf("resolveHardwareRequirements(ct6e-standard-8t on omitted-topo slice) = (topo=%q, err=%v), want (2x4, nil)", job8t.Topology, err)
	}

	job1t := orchestrator.JobDefinition{
		WorkloadName:   "job-7x-1t",
		ComputeType:    "tpu7x-standard-1t",
		NumSlices:      1,
		NodeConstraint: map[string]string{tpuSliceNameLabel: "s-7x-1t"},
	}
	if _, err := orc.client.resolveK8sHardwareWithCPUValidation(&job1t); err != nil || job1t.Topology != "1x1x1" {
		t.Fatalf("resolveHardwareRequirements(tpu7x-standard-1t on omitted-topo slice) = (topo=%q, err=%v), want (1x1x1, nil)", job1t.Topology, err)
	}
}

func TestTPUSlice_MissingTopologyErrorChipMismatchAndShapeGrouping(t *testing.T) {
	v6e4t, _ := makeTPUSlicePipelineOrchestrator("v6e", "ct6e-standard-4t")
	v6e4t.client.Inventory.TPU.Topologies = []string{"2x2", "2x4"}
	v6e4t.client.Inventory.Slices = []SliceInfo{{Name: "v6e-4t-slice", TPUType: "v6e", ChipsPerNode: 4, Topology: "2x2", Ready: true}}
	err8t := v6e4t.client.missingTPUSliceTopologyError(&orchestrator.JobDefinition{ComputeType: "ct6e-standard-8t", MachineType: "ct6e-standard-8t", NumSlices: 1})
	if strings.Contains(err8t.Error(), "Cluster has") || strings.Contains(err8t.Error(), "2x2") || strings.Contains(err8t.Error(), "v6e-4t-slice") {
		t.Errorf("ct6e-standard-8t on 4t cluster err = %q, want no Cluster has / 4t shapes / 4t slice", err8t)
	}

	unlabeledBM := newTestK8sOrchestrator(k8stest.NewMockExecutor(nil))
	unlabeledBM.client.Addons = AddonPlan{Resolved: true, JobSetEnabled: true}
	unlabeledBM.client.Inventory = &Inventory{
		LabelScheme:        SchemeTPUSlice,
		TPUSliceAPIPresent: true,
		TPU:                &TPUInventory{TPUType: "", MachineType: "bm-host", ChipsPerNode: 4, Topologies: []string{"2x2"}},
		PoolNames:          []string{"bm-host"},
		Pools:              map[string]PoolCapacity{"bm-host": {MachineType: "bm-host", IsTPU: true, TPUsPerNode: 4, ReadyNodes: 2}},
	}
	errUnlabeled := unlabeledBM.client.missingTPUSliceTopologyError(&orchestrator.JobDefinition{ComputeType: "tpu7x-standard-4t", MachineType: "tpu7x-standard-4t", NumSlices: 1})
	if strings.Contains(errUnlabeled.Error(), "Cluster has") {
		t.Errorf("tpu7x on unlabeled bm-host err = %q, want no Cluster has", errUnlabeled)
	}

	mixedShapes, _ := makeTPUSlicePipelineOrchestrator("tpu7x", "tpu7x-standard-4t")
	mixedShapes.client.Inventory.Slices = []SliceInfo{
		{Name: "s-small", TPUType: "tpu7x", ChipsPerNode: 4, Topology: "2x2x1", NodesPerSlice: 1, Ready: true},
		{Name: "s-big-1", TPUType: "tpu7x", ChipsPerNode: 4, Topology: "2x2x2", NodesPerSlice: 2, Ready: true},
		{Name: "s-big-2", TPUType: "tpu7x", ChipsPerNode: 4, Topology: "2x2x2", NodesPerSlice: 2, Ready: true},
	}
	errGrouped := mixedShapes.client.missingTPUSliceTopologyError(&orchestrator.JobDefinition{ComputeType: "tpu7x", NumSlices: 2})
	if !strings.Contains(errGrouped.Error(), tpuSliceNameLabel+"=s-big-1|s-big-2") {
		t.Errorf("mixed-shape 2-slice err = %q, want compatible pair s-big-1|s-big-2", errGrouped)
	}
	mixedShapes.client.Inventory.Slices = mixedShapes.client.Inventory.Slices[:2]
	errIncompat := mixedShapes.client.missingTPUSliceTopologyError(&orchestrator.JobDefinition{ComputeType: "tpu7x", NumSlices: 2})
	if !strings.Contains(errIncompat.Error(), tpuSliceNameLabel+"=<slice-1>|<slice-2>") {
		t.Errorf("incompatible-shape 2-slice err = %q, want placeholder <slice-1>|<slice-2>", errIncompat)
	}

	mixedShapes.client.Inventory.Slices = []SliceInfo{
		{Name: "s-unknown-1", TPUType: "tpu7x", ChipsPerNode: 4, Ready: true},
		{Name: "s-unknown-2", TPUType: "tpu7x", ChipsPerNode: 4, Ready: true},
	}
	errUnknown := mixedShapes.client.missingTPUSliceTopologyError(&orchestrator.JobDefinition{ComputeType: "tpu7x", NumSlices: 2})
	if !strings.Contains(errUnknown.Error(), tpuSliceNameLabel+"=<slice-1>|<slice-2>") {
		t.Errorf("unknown-shape 2-slice err = %q, want placeholder <slice-1>|<slice-2>", errUnknown)
	}
}

func assertZeroGCloudOrKueueSlicingCalls(t *testing.T, calls []string) {
	t.Helper()
	for _, call := range calls {
		if strings.HasPrefix(call, "gcloud ") {
			t.Errorf("unexpected gcloud call in TypeK8s mode: %q", call)
		}
		if strings.Contains(call, "topologies") || strings.Contains(call, "admissionchecks") {
			t.Errorf("unexpected GKE Kueue slicing probe call: %q", call)
		}
	}
}

func TestSplitParallelTPULimit(t *testing.T) {
	t.Parallel()
	if got, err := SplitParallelTPULimit("4", 2); err != nil || got != "2" {
		t.Fatalf("SplitParallelTPULimit(4, 2) = (%q, %v), want (\"2\", nil)", got, err)
	}
	if _, err := SplitParallelTPULimit("1", 2); err == nil || !strings.Contains(err.Error(), "cannot be evenly split") {
		t.Fatalf("SplitParallelTPULimit(1, 2) err = %v, want divisibility error", err)
	}
	if _, err := SplitParallelTPULimit("bad", 2); err == nil || !strings.Contains(err.Error(), "failed to parse tpu limit") {
		t.Fatalf("SplitParallelTPULimit(bad, 2) err = %v, want parse error", err)
	}
}

func TestParallelContainers_ManifestRendering(t *testing.T) {
	t.Parallel()
	orc, _ := makeTPUSlicePipelineOrchestrator("tpu7x", "tpu7x-standard-4t")
	job := orchestrator.JobDefinition{
		WorkloadName:       "parallel-split",
		ComputeType:        "tpu7x",
		Topology:           "2x2x1",
		NumSlices:          1,
		CommandToRun:       "python3 train.py",
		RestartOnExitCodes: []int{42},
	}
	profile, err := orc.client.resolveK8sHardwareRequirements(&job)
	if err != nil {
		t.Fatalf("resolveK8sHardwareRequirements() err = %v", err)
	}
	opts, err := orc.prepareManifestOptions(job, "registry.local/jax:v1", profile)
	if err != nil {
		t.Fatalf("prepareManifestOptions() err = %v", err)
	}
	opts.ParallelContainers = 2
	pfp, err := GeneratePodFailurePolicy(job.RestartOnExitCodes, WorkloadContainerNames(opts.ParallelContainers)...)
	if err != nil {
		t.Fatalf("GeneratePodFailurePolicy() err = %v", err)
	}
	opts.PodFailurePolicy = IndentYAML(pfp, 12)

	manifest, err := orc.generateJobSetManifest(opts, profile)
	if err != nil {
		t.Fatalf("generateJobSetManifest(ParallelContainers=2) err = %v", err)
	}
	assertParallelContainerManifest(t, manifest)

	if _, err := orc.generateJobSetManifest(opts, JobProfile{IsTPU: true, CapacityCount: 1}); err == nil || !strings.Contains(err.Error(), "cannot be evenly split") {
		t.Fatalf("generateJobSetManifest(1 chip / 2 containers) err = %v, want divisibility error", err)
	}
}

func assertParallelContainerManifest(t *testing.T, manifest string) {
	t.Helper()
	js := parseRenderedJobSet(t, manifest)
	containers := js.Spec.ReplicatedJobs[0].Template.Spec.Template.Spec.Containers
	if len(containers) != 2 || containers[0].Name != "workload-container-1" || containers[1].Name != "workload-container-2" {
		t.Fatalf("containers = %+v, want workload-container-1 and workload-container-2", containers)
	}
	for i, c := range containers {
		if qty := c.Resources.Limits[corev1.ResourceName("google.com/tpu")]; qty.String() != "2" {
			t.Errorf("container[%d] google.com/tpu = %q, want \"2\"", i, qty.String())
		}
	}
	if !strings.Contains(manifest, "containerName: workload-container-1") || !strings.Contains(manifest, "containerName: workload-container-2") {
		t.Errorf("manifest missing scoped podFailurePolicy for parallel containers:\n%s", manifest)
	}
}

func TestWarnUnpairedCPUMemory_TypeK8s(t *testing.T) {
	orc := newTestK8sOrchestrator(nil)
	profile := JobProfile{IsCPUMachine: true, CapacityCount: 8, AllocatableCPUMilli: 8000}

	for _, tc := range []struct {
		name     string
		cpuReq   string
		memReq   string
		wantWarn string
	}{
		{name: "cpu_only_warns_memory", cpuReq: "4", wantWarn: "--cpu is set without --memory"},
		{name: "memory_only_warns_cpu", memReq: "8Gi", wantWarn: "--memory is set without --cpu"},
		{name: "both_set_no_warning", cpuReq: "4", memReq: "8Gi"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap, restore := logging.CaptureForTesting(t)
			defer restore()
			_, err := orc.prepareManifestOptions(orchestrator.JobDefinition{
				WorkloadName:  "cpu-warn",
				ComputeType:   "n2-standard-8",
				MachineType:   "n2-standard-8",
				CPURequest:    tc.cpuReq,
				MemoryRequest: tc.memReq,
				NumSlices:     1,
				NodesPerSlice: 1,
			}, "alpine:3.20", profile)
			_, warnOut := snap()
			if err != nil {
				t.Fatalf("prepareManifestOptions() err = %v", err)
			}
			if tc.wantWarn != "" && !strings.Contains(warnOut, tc.wantWarn) {
				t.Errorf("warn output = %q, want substring %q", warnOut, tc.wantWarn)
			}
			if tc.wantWarn == "" && (strings.Contains(warnOut, "without --memory") || strings.Contains(warnOut, "without --cpu")) {
				t.Errorf("unexpected unpaired warning when both set: %q", warnOut)
			}
		})
	}
}

func TestGenerateImagePullSecretsHelper(t *testing.T) {
	t.Parallel()
	if got := GenerateImagePullSecrets(""); got != "" {
		t.Errorf("GenerateImagePullSecrets(empty) = %q, want empty", got)
	}
	if got := GenerateImagePullSecrets(" , "); got != "" {
		t.Errorf("GenerateImagePullSecrets(blanks) = %q, want empty", got)
	}
	if got := GenerateImagePullSecrets("reg-a, reg-b"); !strings.Contains(got, "name: reg-a") || !strings.Contains(got, "name: reg-b") {
		t.Errorf("GenerateImagePullSecrets() = %q, want reg-a and reg-b", got)
	}
}

func TestVolumeHelpers(t *testing.T) {
	t.Parallel()
	ms := buildVolumeMountSpec(MountInfo{Name: "data", MountPath: "/mnt/data", SubPath: "train", ReadOnly: true})
	if ms["name"] != "data" || ms["mountPath"] != "/mnt/data" || ms["subPath"] != "train" || ms["readOnly"] != true {
		t.Errorf("buildVolumeMountSpec() = %#v", ms)
	}

	hp := buildVolumeSpec(MountInfo{Name: "local", Type: "hostPath", Source: "/tmp/local"}, nil)
	if _, ok := hp["hostPath"]; !ok {
		t.Errorf("buildVolumeSpec(hostPath) = %#v, want hostPath", hp)
	}
	pvc := buildVolumeSpec(MountInfo{Name: "claim", Type: "pvc", Source: "my-pvc", ReadOnly: true}, nil)
	if _, ok := pvc["persistentVolumeClaim"]; !ok {
		t.Errorf("buildVolumeSpec(pvc) = %#v, want persistentVolumeClaim", pvc)
	}
	custom := buildVolumeSpec(MountInfo{Name: "c", Type: "custom"}, func(m MountInfo) map[string]interface{} {
		return map[string]interface{}{"name": m.Name, "emptyDir": map[string]interface{}{}}
	})
	if _, ok := custom["emptyDir"]; !ok {
		t.Errorf("buildVolumeSpec(custom callback) = %#v, want emptyDir", custom)
	}

	opts := &ManifestOptions{}
	AddVolumeOptions(opts, []MountInfo{
		{Name: "shared", Type: "pvc", Source: "shared-pvc", MountPath: "/ro", ReadOnly: true},
		{Name: "shared", Type: "pvc", Source: "shared-pvc", MountPath: "/rw", ReadOnly: false, NeedsGCSFuseSidecar: true},
	}, nil, []map[string]interface{}{{"name": "extra", "emptyDir": map[string]interface{}{}}},
		[]map[string]interface{}{{"name": "extra", "mountPath": "/extra"}})
	if !opts.GCSFuseEnabled || !strings.Contains(opts.VolumesYAML, "name: extra") || !strings.Contains(opts.VolumeMountsYAML, "mountPath: /extra") {
		t.Errorf("AddVolumeOptions() produced GCSFuseEnabled=%v Volumes=%q Mounts=%q", opts.GCSFuseEnabled, opts.VolumesYAML, opts.VolumeMountsYAML)
	}
}

func TestValidatePodFailurePolicyHelpers(t *testing.T) {
	t.Parallel()
	if err := validatePodFailurePolicy("ctx", nil, &corev1.PodSpec{}); err != nil {
		t.Fatalf("nil podFailurePolicy err = %v", err)
	}
	cname := "missing-container"
	pfp := &batchv1.PodFailurePolicy{
		Rules: []batchv1.PodFailurePolicyRule{
			{OnExitCodes: &batchv1.PodFailurePolicyOnExitCodesRequirement{ContainerName: &cname}},
		},
	}
	if err := validatePodFailurePolicy("ctx", pfp, &corev1.PodSpec{RestartPolicy: corev1.RestartPolicyOnFailure}); err == nil || !strings.Contains(err.Error(), `only "Never" is supported`) {
		t.Errorf("non-Never restartPolicy err = %v", err)
	}
	podSpec := &corev1.PodSpec{
		RestartPolicy: corev1.RestartPolicyNever,
		Containers:    []corev1.Container{{Name: "workload-container"}},
	}
	if err := validatePodFailurePolicy("ctx", pfp, podSpec); err == nil || !strings.Contains(err.Error(), `does not match any container`) {
		t.Errorf("unknown containerName err = %v", err)
	}
	if err := validatePodFailureExitCodesRule("ctx", 0, nil, map[string]bool{"workload-container": true}); err != nil {
		t.Errorf("nil onExitCodes rule err = %v", err)
	}
}
