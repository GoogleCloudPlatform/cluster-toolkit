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
	"fmt"
	"hpc-toolkit/pkg/orchestrator/internal/k8stest"
	"hpc-toolkit/pkg/shell"
	"strings"
	"testing"
)

func TestFetchWorkloadSlices_BatchJobStaticLookupAndIndividualFallback(t *testing.T) {
	t.Run("batch_job_skips_cluster_list_and_uses_targeted_get", func(t *testing.T) {
		sliceJSON := `{"metadata":{"name":"static-job-slice"},"spec":{"type":"tpu7x","topology":"2x2x2","partitionIds":["p0"]},"status":{"conditions":[{"type":"Ready","status":"True","reason":"READY"}]}}`
		batchJobJSON := `{"spec":{"template":{"spec":{"nodeSelector":{"tpu.google.com/slice-name":"static-job-slice"}}}}}`
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get job -n ml -o json " + KubectlReadTimeout + " -- shared-name":                     {{ExitCode: 0, Stdout: batchJobJSON}},
			"kubectl get " + TPUSliceResource + " -o json " + KubectlReadTimeout + " -- static-job-slice": {{ExitCode: 0, Stdout: sliceJSON}},
		})
		orc := newMockedTestClient(mockExec)
		orc.KubeContext = "tpu-slice-ctx"

		gotSlices, staticNames := orc.fetchWorkloadSlices("ml", "shared-name", true)
		if len(staticNames) != 1 || staticNames[0] != "static-job-slice" || len(gotSlices) != 1 || gotSlices[0].Name != "static-job-slice" {
			t.Fatalf("fetchWorkloadSlices(isBatchJob=true) = (%+v, %v), want static-job-slice only", gotSlices, staticNames)
		}
		for _, call := range mockExec.Calls {
			if strings.HasSuffix(call, "get "+TPUSliceResource+" -o json "+KubectlReadTimeout) {
				t.Errorf("batch/v1 Job must not run cluster-wide Slice LIST: %v", mockExec.Calls)
			}
		}
	})

	t.Run("batch_job_non_tpu_makes_zero_slice_calls", func(t *testing.T) {
		cpuJobJSON := `{"spec":{"template":{"spec":{"nodeSelector":{"kubernetes.io/os":"linux"}}}}}`
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get job -n ml -o json " + KubectlReadTimeout + " -- cpu-job": {{ExitCode: 0, Stdout: cpuJobJSON}},
		})
		orc := newMockedTestClient(mockExec)
		orc.KubeContext = "tpu-slice-ctx"

		gotSlices, staticNames := orc.fetchWorkloadSlices("ml", "cpu-job", true)
		if len(gotSlices) != 0 || len(staticNames) != 0 {
			t.Fatalf("fetchWorkloadSlices(non-TPU batch Job) = (%+v, %v), want nil, nil", gotSlices, staticNames)
		}
		if len(mockExec.Calls) != 1 {
			t.Errorf("non-TPU batch Job must issue zero Slice API calls, got %v", mockExec.Calls)
		}
	})
}

func TestFetchWorkloadSlices_IndividualFallbackAndForbiddenFiltering(t *testing.T) {
	t.Run("list_failure_falls_back_to_individual_get_and_short_circuits_on_403", func(t *testing.T) {
		sliceJSON := `{"metadata":{"name":"s1"},"spec":{"type":"tpu7x","topology":"2x2x1","partitionIds":["p1"]},"status":{"conditions":[{"type":"Ready","status":"True","reason":"READY"}]}}`
		jsJSON := `{"spec":{"replicatedJobs":[{"name":"main-job","template":{"spec":{"template":{"spec":{"affinity":{"nodeAffinity":{"requiredDuringSchedulingIgnoredDuringExecution":{"nodeSelectorTerms":[{"matchExpressions":[{"key":"tpu.google.com/slice-name","operator":"In","values":["s1","s2","s3"]}]}]}}}}}}}}]}}`
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get " + TPUSliceResource + " -o json " + KubectlReadTimeout:                       {{ExitCode: 1, Stderr: "list denied"}},
			"kubectl get jobsets.jobset.x-k8s.io -n ml -o json " + KubectlReadTimeout + " -- fallback": {{ExitCode: 0, Stdout: jsJSON}},
			"kubectl get " + TPUSliceResource + " -o json " + KubectlReadTimeout + " -- s1":            {{ExitCode: 0, Stdout: sliceJSON}},
			"kubectl get " + TPUSliceResource + " -o json " + KubectlReadTimeout + " -- s2":            {{ExitCode: 1, Stderr: "Error from server (Forbidden): slices is forbidden"}},
		})
		orc := newMockedTestClient(mockExec)
		orc.KubeContext = "tpu-slice-ctx"

		gotSlices, staticNames := orc.fetchWorkloadSlices("ml", "fallback", false)
		if len(staticNames) != 3 || len(gotSlices) != 1 || gotSlices[0].Name != "s1" {
			t.Fatalf("fetchWorkloadSlices(individual fallback) = (%+v, %v), want [s1] + 3 names", gotSlices, staticNames)
		}
		for _, call := range mockExec.Calls {
			if strings.HasSuffix(call, "-- s3") {
				t.Errorf("fetchSlicesIndividually must short-circuit on 403 Forbidden and skip s3: %v", mockExec.Calls)
			}
		}
	})

	t.Run("individual_get_ignores_non_rbac_forbidden_strings", func(t *testing.T) {
		s2JSON := `{"metadata":{"name":"s2"},"spec":{"type":"tpu7x","topology":"2x2x1"}}`
		s4JSON := `{"metadata":{"name":"s4"},"spec":{"type":"tpu7x","topology":"2x2x1"}}`
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get " + TPUSliceResource + " -o json " + KubectlReadTimeout + " -- forbidden-slice": {{ExitCode: 1, Stderr: `Error from server (NotFound): slices.slice.tpu.google.com "forbidden-slice" not found`}},
			"kubectl get " + TPUSliceResource + " -o json " + KubectlReadTimeout + " -- s2":              {{ExitCode: 0, Stdout: s2JSON}},
			"kubectl get " + TPUSliceResource + " -o json " + KubectlReadTimeout + " -- spawn-fail":      {{ExitCode: -1, Stderr: "403 Forbidden"}},
			"kubectl get " + TPUSliceResource + " -o json " + KubectlReadTimeout + " -- proxy-html":      {{ExitCode: 1, Stderr: "<html><body>403 Forbidden</body></html>"}},
			"kubectl get " + TPUSliceResource + " -o json " + KubectlReadTimeout + " -- s4":              {{ExitCode: 0, Stdout: s4JSON}},
		})
		orc := newMockedTestClient(mockExec)
		got := orc.fetchSlicesIndividually([]string{"forbidden-slice", "s2", "spawn-fail", "proxy-html", "s4"})
		if len(got) != 2 || got[0].Name != "s2" || got[1].Name != "s4" {
			t.Fatalf("fetchSlicesIndividually(non-RBAC errors) = %+v, want [s2, s4]", got)
		}
	})
}

func TestFormatPendingSliceDiagnostics_AllReadyReturnsEmpty(t *testing.T) {
	readySlicesJSON := `{"items":[` +
		`{"metadata":{"name":"ready-job-main-job-0","labels":{"tpu.google.com/owner-name":"ready-job","tpu.google.com/owner-namespace":"ml"}},"spec":{"type":"tpu7x","topology":"2x2x2","partitionIds":["p0"]},"status":{"conditions":[{"type":"Ready","status":"True","reason":"SliceReady"}]}},` +
		`{"metadata":{"name":"ready-job-main-job-1","labels":{"tpu.google.com/owner-name":"ready-job","tpu.google.com/owner-namespace":"ml"}},"spec":{"type":"tpu7x","topology":"2x2x2","partitionIds":["p1"]},"status":{"conditions":[{"type":"Ready","status":"True","reason":"SliceReady"}]}}` +
		`]}`
	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl get --raw /apis/" + TPUSliceAPIGroupVersion:                 {{ExitCode: 0, Stdout: "{}"}},
		"kubectl get " + TPUSliceResource + " -o json " + KubectlReadTimeout: {{ExitCode: 0, Stdout: readySlicesJSON}},
	})
	orc := newMockedTestClient(mockExec)
	orc.KubeContext = "tpu-slice-ctx"

	if msg := orc.formatPendingSliceDiagnostics("ml", "ready-job", false); msg != "" {
		t.Errorf("formatPendingSliceDiagnostics(all slices Ready) = %q, want empty", msg)
	}
	if len(mockExec.Calls) != 2 {
		t.Errorf("formatPendingSliceDiagnostics(all slices Ready) calls = %v, want only API probe + slice list (no events query)", mockExec.Calls)
	}
}

func TestHasTPUSliceAPI_RespectsEnvSchemeOverride(t *testing.T) {
	for _, tc := range []struct {
		scheme string
		want   bool
	}{
		{scheme: "generic", want: false},
		{scheme: "gke", want: false},
		{scheme: "tpu-slice", want: true},
	} {
		t.Run(tc.scheme, func(t *testing.T) {
			t.Setenv(LabelSchemeEnvVar, tc.scheme)
			mockExec := k8stest.NewMockExecutor(nil)
			orc := newMockedTestClient(mockExec)
			orc.KubeContext = "tpu-slice-ctx"
			if got := orc.HasTPUSliceAPI(); got != tc.want || len(mockExec.Calls) != 0 {
				t.Errorf("hasTPUSliceAPI(override=%s) = (%v, calls=%v), want (%v, 0 calls)", tc.scheme, got, mockExec.Calls, tc.want)
			}
		})
	}
}

func TestTPUSlice_ForbidsSchedulerSliceNameLabel(t *testing.T) {
	contract := tpuSliceManifestContract{
		WorkloadLabelsYAML: tpuSlicePrefixLabel + ": dyn-job",
		PodLabelsYAML:      tpuSliceTypeLabel + ": tpu7x\n" + tpuSliceTopologyLabel + ": 2x2x1",
		CommPortEnabled:    true,
		DynamicTPUSlice:    true,
		SchedulerName:      tpuSliceSchedulerName,
	}
	jobSetWithSchedSliceName := `apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: dyn-job
  labels:
    tpu.google.com/slice-prefix: dyn-job
    slice-scheduler.tpu.google.com/slice-name: stolen-slice
spec:
  replicatedJobs:
  - name: main-job
    template:
      spec:
        template:
          metadata:
            labels:
              tpu.google.com/type: tpu7x
              tpu.google.com/topology: 2x2x1
          spec:
            schedulerName: slice-scheduler
            containers:
            - name: workload-container
              ports:
              - containerPort: 8471
`
	if err := validateTPUSliceManifest(jobSetWithSchedSliceName, contract, "hint"); err == nil || !strings.Contains(err.Error(), tpuSliceSchedulerNameLabel) {
		t.Errorf("validateTPUSliceManifest(JobSet scheduler slice-name) err = %v, want %s error", err, tpuSliceSchedulerNameLabel)
	}

	podWithSchedSliceName := `apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: dyn-job
  labels:
    tpu.google.com/slice-prefix: dyn-job
spec:
  replicatedJobs:
  - name: main-job
    template:
      metadata:
        labels:
          tpu.google.com/type: tpu7x
          tpu.google.com/topology: 2x2x1
      spec:
        template:
          metadata:
            labels:
              tpu.google.com/type: tpu7x
              tpu.google.com/topology: 2x2x1
              slice-scheduler.tpu.google.com/slice-name: stolen-slice
          spec:
            schedulerName: slice-scheduler
            containers:
            - name: workload-container
              ports:
              - containerPort: 8471
`
	if err := validateTPUSliceManifest(podWithSchedSliceName, contract, "hint"); err == nil || !strings.Contains(err.Error(), tpuSliceSchedulerNameLabel) {
		t.Errorf("validateTPUSliceManifest(Pod scheduler slice-name) err = %v, want %s error", err, tpuSliceSchedulerNameLabel)
	}
}

func TestTPUSlice_ForbidsSliceNameOnStaticReuseWorkloadMetadata(t *testing.T) {
	staticContract := tpuSliceManifestContract{
		PodLabelsYAML:   tpuSliceTypeLabel + ": tpu7x\n" + tpuSliceTopologyLabel + ": 2x2x1",
		CommPortEnabled: true,
		DynamicTPUSlice: false,
	}
	for _, key := range []string{tpuSliceNameLabel, tpuSliceSchedulerNameLabel} {
		jsManifest := fmt.Sprintf(`apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: static-job
  labels:
    %s: shared-slice
spec:
  replicatedJobs:
  - name: main-job
    template:
      spec:
        template:
          metadata:
            labels:
              tpu.google.com/type: tpu7x
              tpu.google.com/topology: 2x2x1
          spec:
            containers:
            - name: workload-container
              ports:
              - containerPort: 8471
`, key)
		if err := validateTPUSliceManifest(jsManifest, staticContract, "hint"); err == nil || !strings.Contains(err.Error(), key) {
			t.Errorf("static JobSet with metadata.labels[%s] err = %v, want rejection", key, err)
		}

		batchJobManifest := fmt.Sprintf(`apiVersion: batch/v1
kind: Job
metadata:
  name: static-batch
  labels:
    %s: shared-slice
spec:
  template:
    metadata:
      labels:
        tpu.google.com/type: tpu7x
        tpu.google.com/topology: 2x2x1
    spec:
      containers:
      - name: workload-container
        ports:
        - containerPort: 8471
`, key)
		if err := validateTPUSliceManifest(batchJobManifest, staticContract, "hint"); err == nil || !strings.Contains(err.Error(), key) {
			t.Errorf("static batch Job with metadata.labels[%s] err = %v, want rejection", key, err)
		}
	}
}

func TestTPUSlice_RejectsEmptyStringForbiddenLabelsAndAnnotations(t *testing.T) {
	contract := tpuSliceManifestContract{
		WorkloadLabelsYAML: tpuSlicePrefixLabel + ": dyn-job",
		PodLabelsYAML:      tpuSliceTypeLabel + ": tpu7x\n" + tpuSliceTopologyLabel + ": 2x2x1",
		CommPortEnabled:    true,
		DynamicTPUSlice:    true,
		SchedulerName:      tpuSliceSchedulerName,
	}
	emptySliceNameLabel := `apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: dyn-job
  labels:
    tpu.google.com/slice-prefix: dyn-job
    tpu.google.com/slice-name: ""
spec:
  replicatedJobs:
  - name: main-job
    template:
      metadata:
        labels:
          tpu.google.com/type: tpu7x
          tpu.google.com/topology: 2x2x1
      spec:
        template:
          metadata:
            labels:
              tpu.google.com/type: tpu7x
              tpu.google.com/topology: 2x2x1
          spec:
            schedulerName: slice-scheduler
            containers:
            - name: workload-container
              ports:
              - containerPort: 8471
`
	if err := validateTPUSliceManifest(emptySliceNameLabel, contract, "hint"); err == nil || !strings.Contains(err.Error(), tpuSliceNameLabel) {
		t.Errorf("empty-value slice-name label err = %v, want rejection", err)
	}

	emptyExclusiveAnnot := `apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: dyn-job
  labels:
    tpu.google.com/slice-prefix: dyn-job
  annotations:
    alpha.jobset.sigs.k8s.io/exclusive-topology: ""
spec:
  replicatedJobs:
  - name: main-job
    template:
      metadata:
        labels:
          tpu.google.com/type: tpu7x
          tpu.google.com/topology: 2x2x1
      spec:
        template:
          metadata:
            labels:
              tpu.google.com/type: tpu7x
              tpu.google.com/topology: 2x2x1
          spec:
            schedulerName: slice-scheduler
            containers:
            - name: workload-container
              ports:
              - containerPort: 8471
`
	if err := validateTPUSliceManifest(emptyExclusiveAnnot, contract, "hint"); err == nil || !strings.Contains(err.Error(), "exclusive-topology") {
		t.Errorf("empty-value exclusive-topology annotation err = %v, want rejection", err)
	}
}
