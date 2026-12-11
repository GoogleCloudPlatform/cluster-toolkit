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

	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/internal/k8stest"
	"hpc-toolkit/pkg/shell"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8syaml "sigs.k8s.io/yaml"
)

func makeTPUSliceK8sSubmitOrchestrator(t *testing.T, disableJobSet bool) (*Orchestrator, *k8stest.MockExecutor) {
	t.Helper()
	t.Cleanup(func() { shell.SetDefaultAirGapped(false) })
	responses := map[string][]shell.CommandResult{
		"kubectl get --raw /apis/" + TPUSliceAPIGroupVersion: {{ExitCode: 0, Stdout: "{}"}},
	}
	mockExec := k8stest.NewMockExecutor(responses)
	orc := newTestK8sOrchestrator(mockExec)
	orc.client.KubeContext = "tpu-slice-ctx"
	orc.client.KubeCluster = "tpu-slice-cluster"
	orc.client.Connectivity = &ConnectivityChecker{
		Getenv: func(k string) string {
			if disableJobSet && k == DisableJobSetEnvVar {
				return "1"
			}
			return ""
		},
	}
	orc.client.KubeClient = &k8stest.MockKubeClient{
		Namespace: "ml-ns",
		Objects: map[string][]unstructured.Unstructured{
			"namespaces":                {k8stest.NamespaceObject("ml-ns")},
			"customresourcedefinitions": {testCRDObject("jobsets.jobset.x-k8s.io")},
			"endpointslices":            {testEndpointSliceObject("jobset-system", "jobset-webhook-service", true, "10.0.0.2")},
			"nodes": {
				{Object: map[string]interface{}{
					"metadata": map[string]interface{}{
						"name": "tpu-worker-0",
						"labels": map[string]interface{}{
							tpuSliceTypeLabel:     "tpu7x",
							tpuSliceTopologyLabel: "2x2x2",
							tpuSliceNameLabel:     "ready-2x2x2",
						},
					},
					"status": map[string]interface{}{
						"allocatable": map[string]interface{}{"cpu": "240", "memory": "1024Gi", "google.com/tpu": "4"},
						"conditions":  []interface{}{map[string]interface{}{"type": "Ready", "status": "True"}},
					},
				}},
				{Object: map[string]interface{}{
					"metadata": map[string]interface{}{
						"name": "tpu-worker-1",
						"labels": map[string]interface{}{
							tpuSliceTypeLabel:     "tpu7x",
							tpuSliceTopologyLabel: "2x2x2",
							tpuSliceNameLabel:     "ready-2x2x2",
						},
					},
					"status": map[string]interface{}{
						"allocatable": map[string]interface{}{"cpu": "240", "memory": "1024Gi", "google.com/tpu": "4"},
						"conditions":  []interface{}{map[string]interface{}{"type": "Ready", "status": "True"}},
					},
				}},
			},
			"slices": {
				{Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": "ready-2x2x2"},
					"spec":     map[string]interface{}{"type": "tpu7x", "topology": "2x2x2"},
					"status": map[string]interface{}{
						"conditions": []interface{}{
							map[string]interface{}{"type": "Ready", "status": "True", "reason": "SliceReady"},
						},
					},
				}},
			},
		},
	}
	return orc, mockExec
}

func TestSubmitJob_TypeK8sTier2AndTier3DryRun(t *testing.T) {
	t.Run("tier2_jobset_static_reuse_without_kueue_or_gke_labels", func(t *testing.T) {
		orc, mockExec := makeTPUSliceK8sSubmitOrchestrator(t, false)
		outPath := filepath.Join(t.TempDir(), "tier2-static.yaml")
		err := orc.SubmitJob(orchestrator.JobDefinition{
			WorkloadName:   "tpu-tier2-static",
			ClusterName:    "tpu-slice-cluster",
			GKENamespace:   "ml-ns",
			Topology:       "2x2x2",
			ImageName:      "registry.local/jax:v1",
			CommandToRun:   "python3 train.py",
			NumSlices:      1,
			NodeConstraint: map[string]string{tpuSliceNameLabel: "ready-2x2x2"},
			DryRunManifest: outPath,
		})
		if err != nil {
			t.Fatalf("SubmitJob(TypeK8s Tier 2 static) err = %v", err)
		}
		assertZeroGCloudOrKueueSlicingCalls(t, mockExec.Calls)
		assertTier2StaticTPUDryRunYAML(t, outPath)
	})

	t.Run("tier2_jobset_dynamic_slice_provisioning", func(t *testing.T) {
		orc, mockExec := makeTPUSliceK8sSubmitOrchestrator(t, false)
		outPath := filepath.Join(t.TempDir(), "tier2-dynamic.yaml")
		err := orc.SubmitJob(orchestrator.JobDefinition{
			WorkloadName:   "tpu-tier2",
			ClusterName:    "tpu-slice-cluster",
			GKENamespace:   "ml-ns",
			ComputeType:    "tpu7x",
			Topology:       "2x2x2",
			ImageName:      "registry.local/jax:v1",
			CommandToRun:   "python3 train.py",
			NumSlices:      1,
			DryRunManifest: outPath,
		})
		if err != nil {
			t.Fatalf("SubmitJob(TypeK8s Tier 2 dynamic) err = %v", err)
		}
		assertZeroGCloudOrKueueSlicingCalls(t, mockExec.Calls)
		assertTier2TPUDryRunYAML(t, outPath)
	})

	t.Run("tier3_batch_job_reuses_ready_slice_and_renders_service_plus_job", func(t *testing.T) {
		orc, mockExec := makeTPUSliceK8sSubmitOrchestrator(t, true)
		outPath := filepath.Join(t.TempDir(), "tier3.yaml")
		err := orc.SubmitJob(orchestrator.JobDefinition{
			WorkloadName:   "tpu-tier3",
			ClusterName:    "tpu-slice-cluster",
			GKENamespace:   "ml-ns",
			ImageName:      "registry.local/jax:v1",
			CommandToRun:   "python3 train.py",
			NumSlices:      1,
			NodeConstraint: map[string]string{tpuSliceNameLabel: "ready-2x2x2"},
			DryRunManifest: outPath,
		})
		if err != nil {
			t.Fatalf("SubmitJob(TypeK8s Tier 3) err = %v", err)
		}
		assertZeroGCloudOrKueueSlicingCalls(t, mockExec.Calls)
		assertTier3TPUDryRunYAML(t, outPath)
	})
}

func assertTier2StaticTPUDryRunYAML(t *testing.T, path string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	js := parseRenderedJobSet(t, string(raw))
	if js.Name != "tpu-tier2-static" {
		t.Fatalf("Tier 2 static JobSet name = %q, want tpu-tier2-static", js.Name)
	}
	if _, hasPrefix := js.Labels[tpuSlicePrefixLabel]; hasPrefix {
		t.Errorf("Tier 2 static reuse must omit %s: %v", tpuSlicePrefixLabel, js.Labels)
	}
	if got := js.Annotations["alpha.jobset.sigs.k8s.io/exclusive-topology"]; got != tpuSliceNameLabel {
		t.Errorf("Tier 2 multi-host static reuse exclusive-topology = %q, want %q", got, tpuSliceNameLabel)
	}
	podTmpl := js.Spec.ReplicatedJobs[0].Template.Spec.Template
	if podTmpl.Spec.NodeSelector[tpuSliceNameLabel] != "ready-2x2x2" {
		t.Errorf("Tier 2 static reuse nodeSelector = %v, want %s=ready-2x2x2", podTmpl.Spec.NodeSelector, tpuSliceNameLabel)
	}
	if podTmpl.Spec.SchedulerName != "" {
		t.Errorf("Tier 2 static reuse schedulerName = %q, want empty", podTmpl.Spec.SchedulerName)
	}
	if podTmpl.Labels[tpuSliceTypeLabel] != "tpu7x" || podTmpl.Labels[tpuSliceTopologyLabel] != "2x2x2" {
		t.Errorf("Tier 2 static reuse pod labels = %v, want type=tpu7x topology=2x2x2", podTmpl.Labels)
	}
	if len(podTmpl.Spec.Containers[0].Ports) == 0 || podTmpl.Spec.Containers[0].Ports[0].ContainerPort != 8471 {
		t.Errorf("Tier 2 static reuse missing containerPort 8471: %+v", podTmpl.Spec.Containers[0].Ports)
	}
}

func assertTier2TPUDryRunYAML(t *testing.T, path string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	docs, err := SplitYAMLDocuments(string(raw))
	if err != nil || len(docs) != 1 {
		t.Fatalf("Tier 2 splitYAMLDocuments len=%d err=%v, want 1 JobSet", len(docs), err)
	}
	js := parseRenderedJobSet(t, docs[0])
	if js.Kind != "JobSet" || js.Name != "tpu-tier2" {
		t.Fatalf("Tier 2 object = (%s/%s), want JobSet/tpu-tier2", js.Kind, js.Name)
	}
	if _, hasQueue := js.Labels["kueue.x-k8s.io/queue-name"]; hasQueue {
		t.Errorf("Tier 2 JobSet must omit queue label: %v", js.Labels)
	}
	if js.Labels[tpuSlicePrefixLabel] != "tpu-tier2" {
		t.Errorf("Tier 2 dynamic JobSet metadata.labels = %v, want %s=tpu-tier2", js.Labels, tpuSlicePrefixLabel)
	}
	podTmpl := js.Spec.ReplicatedJobs[0].Template.Spec.Template
	if podTmpl.Spec.SchedulerName != tpuSliceSchedulerName {
		t.Errorf("Tier 2 dynamic schedulerName = %q, want %q", podTmpl.Spec.SchedulerName, tpuSliceSchedulerName)
	}
	manifest := string(raw)
	for _, want := range []string{
		"google.com/tpu: \"4\"",
		"parallelism: 2",
		"completions: 2",
		"tpu.google.com/slice-prefix: tpu-tier2",
		"tpu.google.com/type: tpu7x",
		"tpu.google.com/topology: 2x2x2",
		"schedulerName: slice-scheduler",
		"containerPort: 8471",
	} {
		if !strings.Contains(manifest, want) {
			t.Errorf("Tier 2 manifest missing %q:\n%s", want, manifest)
		}
	}
	for _, forbid := range []string{
		"cloud.google.com/gke-nodepool",
		"cloud.google.com/gke-tpu-accelerator",
		"cloud.google.com/gke-tpu-topology",
		"tpu.google.com/slice-name",
		"ready-2x2x2",
	} {
		if strings.Contains(manifest, forbid) {
			t.Errorf("Tier 2 manifest must omit %q:\n%s", forbid, manifest)
		}
	}
}

func assertTier3TPUDryRunYAML(t *testing.T, path string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	docs, err := SplitYAMLDocuments(string(raw))
	if err != nil || len(docs) != 2 {
		t.Fatalf("Tier 3 splitYAMLDocuments len=%d err=%v, want 2 (Service + Job)", len(docs), err)
	}
	assertHeadlessServiceYAML(t, docs[0], "tpu-tier3")
	var job batchv1.Job
	if err := k8syaml.Unmarshal([]byte(docs[1]), &job); err != nil {
		t.Fatalf("unmarshal Tier 3 Job: %v", err)
	}
	if job.Kind != "Job" || job.Name != "tpu-tier3" || job.Spec.Template.Spec.Subdomain != "tpu-tier3" {
		t.Errorf("unexpected Tier 3 Job: %+v", job)
	}
	if job.Spec.Template.Spec.NodeSelector[tpuSliceNameLabel] != "ready-2x2x2" {
		t.Errorf("Tier 3 Job nodeSelector = %v, want %s=ready-2x2x2", job.Spec.Template.Spec.NodeSelector, tpuSliceNameLabel)
	}
	assertTier3TPUPodLabelsAndPort(t, job)
	tpuQty := job.Spec.Template.Spec.Containers[0].Resources.Limits[corev1.ResourceName("google.com/tpu")]
	if tpuQty.String() != "4" {
		t.Errorf("Tier 3 Job TPU limit = %q, want 4", tpuQty.String())
	}
}

func assertTier3TPUPodLabelsAndPort(t *testing.T, job batchv1.Job) {
	t.Helper()
	labels := job.Spec.Template.Labels
	if labels[tpuSliceTypeLabel] != "tpu7x" || labels[tpuSliceTopologyLabel] != "2x2x2" {
		t.Errorf("Tier 3 Job pod labels = %v, want type=tpu7x topology=2x2x2", labels)
	}
	if _, hasName := labels[tpuSliceNameLabel]; hasName {
		t.Errorf("Tier 3 static reuse Job pod labels must omit %s: %v", tpuSliceNameLabel, labels)
	}
	ports := job.Spec.Template.Spec.Containers[0].Ports
	if len(ports) == 0 || ports[0].ContainerPort != 8471 {
		t.Errorf("Tier 3 Job container ports = %+v, want containerPort 8471", ports)
	}
}

func TestSubmitJob_TypeK8sExplicitModeRBACRequirements(t *testing.T) {
	t.Cleanup(func() { shell.SetDefaultAirGapped(false) })
	newExplicitOrc := func() (*Orchestrator, *k8stest.MockExecutor) {
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get --raw /apis/" + TPUSliceAPIGroupVersion: {{ExitCode: 0, Stdout: "{}"}},
		})
		orc := newTestK8sOrchestrator(mockExec)
		orc.client.KubeContext = "explicit-ctx"
		orc.client.KubeCluster = "explicit-cluster"
		orc.client.KubeClient = &k8stest.MockKubeClient{
			Namespace: "ml-ns",
			Objects: map[string][]unstructured.Unstructured{
				"namespaces":                {k8stest.NamespaceObject("ml-ns")},
				"customresourcedefinitions": {testCRDObject("jobsets.jobset.x-k8s.io")},
				"endpointslices":            {testEndpointSliceObject("jobset-system", "jobset-webhook-service", true, "10.0.0.2")},
			},
			FilterLabels: true,
			ListErrs: map[string]error{
				"nodes":          apierrors.NewForbidden(schema.GroupResource{Resource: "nodes"}, "", errors.New("denied")),
				"slices":         apierrors.NewForbidden(schema.GroupResource{Resource: "slices"}, "", errors.New("denied")),
				"partitiontrees": apierrors.NewForbidden(schema.GroupResource{Resource: "partitiontrees"}, "", errors.New("denied")),
			},
		}
		return orc, mockExec
	}

	t.Run("missing_compute_type_names_rbac_cause", func(t *testing.T) {
		orc, _ := newExplicitOrc()
		err := orc.SubmitJob(orchestrator.JobDefinition{
			WorkloadName:   "explicit-no-ct",
			ClusterName:    "explicit-cluster",
			GKENamespace:   "ml-ns",
			ImageName:      "registry.local/jax:v1",
			CommandToRun:   "echo hi",
			NumSlices:      1,
			DryRunManifest: filepath.Join(t.TempDir(), "out.yaml"),
		})
		if err == nil || !strings.Contains(err.Error(), "--compute-type") || !strings.Contains(err.Error(), "403 Forbidden") {
			t.Fatalf("SubmitJob(ExplicitMode no compute-type) err = %v, want RBAC --compute-type error", err)
		}
	})

	t.Run("tpu_missing_topology_names_rbac_cause", func(t *testing.T) {
		orc, _ := newExplicitOrc()
		err := orc.SubmitJob(orchestrator.JobDefinition{
			WorkloadName:   "explicit-no-topo",
			ClusterName:    "explicit-cluster",
			GKENamespace:   "ml-ns",
			ComputeType:    "tpu7x",
			NodeConstraint: map[string]string{tpuSliceNameLabel: "precreated-slice"},
			ImageName:      "registry.local/jax:v1",
			CommandToRun:   "echo hi",
			NumSlices:      1,
			DryRunManifest: filepath.Join(t.TempDir(), "out.yaml"),
		})
		if err == nil || !strings.Contains(err.Error(), "--topology") || !strings.Contains(err.Error(), "403 Forbidden") {
			t.Fatalf("SubmitJob(ExplicitMode no topology) err = %v, want RBAC --topology error", err)
		}
	})

	t.Run("explicit_flags_succeed_with_zero_gcloud_and_dry_run_skips_priority_probe", func(t *testing.T) {
		orc, mockExec := newExplicitOrc()
		outPath := filepath.Join(t.TempDir(), "explicit.yaml")
		err := orc.SubmitJob(orchestrator.JobDefinition{
			WorkloadName:      "explicit-ok",
			ClusterName:       "explicit-cluster",
			GKENamespace:      "ml-ns",
			ComputeType:       "tpu7x",
			Topology:          "2x2x2",
			PriorityClassName: "custom-priority",
			NodeConstraint:    map[string]string{tpuSliceNameLabel: "precreated-slice"},
			ImageName:         "registry.local/jax:v1",
			CommandToRun:      "echo hi",
			NumSlices:         1,
			DryRunManifest:    outPath,
		})
		if err != nil {
			t.Fatalf("SubmitJob(ExplicitMode with flags) err = %v", err)
		}
		assertZeroGCloudOrKueueSlicingCalls(t, mockExec.Calls)
		for _, call := range mockExec.Calls {
			if strings.Contains(call, "get priorityclass") {
				t.Errorf("--dry-run-out must not probe PriorityClass via kubectl; got call %q", call)
			}
		}
	})

	t.Run("explicit_mode_unnamed_tpu_slice_provisions_dynamically", func(t *testing.T) {
		orc, _ := newExplicitOrc()
		outPath := filepath.Join(t.TempDir(), "explicit-unnamed.yaml")
		err := orc.SubmitJob(orchestrator.JobDefinition{
			WorkloadName:   "explicit-unnamed",
			ClusterName:    "explicit-cluster",
			GKENamespace:   "ml-ns",
			ComputeType:    "tpu7x",
			Topology:       "2x2x2",
			ImageName:      "registry.local/jax:v1",
			CommandToRun:   "echo hi",
			NumSlices:      1,
			DryRunManifest: outPath,
		})
		if err != nil {
			t.Fatalf("SubmitJob(ExplicitMode unnamed tpu-slice) err = %v, want nil", err)
		}
		assertExplicitDynamicTPUSliceYAML(t, outPath)
	})
}

func assertExplicitDynamicTPUSliceYAML(t *testing.T, outPath string) {
	t.Helper()
	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	js := parseRenderedJobSet(t, string(raw))
	if js.Labels[tpuSlicePrefixLabel] != "explicit-unnamed" {
		t.Errorf("ExplicitMode dynamic JobSet labels = %v, want %s=explicit-unnamed", js.Labels, tpuSlicePrefixLabel)
	}
	podTmpl := js.Spec.ReplicatedJobs[0].Template.Spec.Template
	if podTmpl.Spec.SchedulerName != tpuSliceSchedulerName {
		t.Errorf("ExplicitMode dynamic schedulerName = %q, want %q", podTmpl.Spec.SchedulerName, tpuSliceSchedulerName)
	}
	if podTmpl.Labels[tpuSliceTypeLabel] != "tpu7x" || podTmpl.Labels[tpuSliceTopologyLabel] != "2x2x2" {
		t.Errorf("ExplicitMode dynamic pod labels = %v, want type=tpu7x topology=2x2x2", podTmpl.Labels)
	}
}

func TestListJobs_FallbackAnd403Propagation(t *testing.T) {
	noMatchErr := errors.New("the server could not find the requested resource")
	forbiddenErr := apierrors.NewForbidden(JobSetGVR.GroupResource(), "jobsets", errors.New("denied"))

	standaloneJob := unstructured.Unstructured{Object: map[string]interface{}{
		"metadata": map[string]interface{}{
			"name":              "tier3-job",
			"creationTimestamp": "2026-10-01T00:00:00Z",
			"labels":            map[string]interface{}{WorkloadLabel: "tier3-job"},
		},
		"status": map[string]interface{}{"active": int64(1)},
	}}
	childJob := unstructured.Unstructured{Object: map[string]interface{}{
		"metadata": map[string]interface{}{
			"name":              "js-child",
			"creationTimestamp": "2026-10-01T00:00:00Z",
			"labels":            map[string]interface{}{WorkloadLabel: "parent-js", "jobset.sigs.k8s.io/jobset-name": "parent-js"},
		},
		"status": map[string]interface{}{"active": int64(1)},
	}}

	t.Run("NoMatch_falls_back_to_standalone_batch_jobs_and_skips_jobset_children", func(t *testing.T) {
		orc := newTestK8sOrchestrator(k8stest.NewMockExecutor(nil))
		orc.client.KubeContext = "k8s-ctx"
		orc.client.DynClient = &k8stest.VersionTrackingDynamicClient{}
		orc.client.KubeClient = &k8stest.MockKubeClient{
			Namespace: "default",
			Err:       noMatchErr,
			Objects:   map[string][]unstructured.Unstructured{"jobs": {standaloneJob, childJob}},
		}
		jobs, err := orc.ListJobs(orchestrator.ListOptions{GKENamespace: "default"})
		if err != nil {
			t.Fatalf("ListJobs(NoMatch) err = %v", err)
		}
		if len(jobs) != 1 || jobs[0].Name != "tier3-job" || jobs[0].Status != "Running" {
			t.Fatalf("ListJobs(NoMatch) = %+v, want [tier3-job/Running]", jobs)
		}
	})

	t.Run("403_Forbidden_propagates_without_fallback", func(t *testing.T) {
		orc := newTestK8sOrchestrator(k8stest.NewMockExecutor(nil))
		orc.client.KubeContext = "k8s-ctx"
		orc.client.DynClient = &k8stest.VersionTrackingDynamicClient{}
		orc.client.KubeClient = &k8stest.MockKubeClient{
			Namespace: "default",
			Err:       forbiddenErr,
			Objects:   map[string][]unstructured.Unstructured{"jobs": {standaloneJob}},
		}
		if _, err := orc.ListJobs(orchestrator.ListOptions{GKENamespace: "default"}); !apierrors.IsForbidden(err) {
			t.Fatalf("ListJobs(403) err = %v, want Forbidden", err)
		}
	})
}

func TestGetJobLogs_FallbackBatchJobAndMainOnlyRank0(t *testing.T) {
	mainOnlyTrue := true
	t.Run("NoMatch_falls_back_to_batch_job_with_rank0_main_only_selector", func(t *testing.T) {
		jobJSON := `{"metadata":{"name":"tier3-job","labels":{"gcluster.google.com/workload":"tier3-job"}},"spec":{"parallelism":2,"completions":2,"template":{"spec":{"containers":[{"name":"workload-container"}]}}}}`
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get pods -n default -l jobset.sigs.k8s.io/jobset-name=tier3-job":                                      {{ExitCode: 0, Stdout: ""}},
			"kubectl get jobsets.jobset.x-k8s.io tier3-job -n default":                                                     {{ExitCode: 1, Stderr: `error: the server doesn't have a resource type "jobsets"`}},
			"kubectl get job tier3-job -n default -o json":                                                                 {{ExitCode: 0, Stdout: jobJSON}},
			"kubectl get pods -n default -l gcluster.google.com/workload=tier3-job,batch.kubernetes.io/job-name=tier3-job": {{ExitCode: 0, Stdout: "workload-container\nworkload-container\n"}},
			"kubectl logs -n default -l gcluster.google.com/workload=tier3-job,batch.kubernetes.io/job-name=tier3-job,batch.kubernetes.io/job-completion-index=0 --max-log-requests=10 --tail=-1": {{ExitCode: 0, Stdout: "rank-0 batch logs"}},
		})
		orc := newTestK8sOrchestrator(mockExec)
		orc.client.KubeContext = "k8s-ctx"
		out, err := orc.GetJobLogs("tier3-job", orchestrator.LogsOptions{GKENamespace: "default", MainOnly: &mainOnlyTrue})
		if err != nil || out != "rank-0 batch logs" {
			t.Fatalf("GetJobLogs(batch fallback) = (%q, %v), want (\"rank-0 batch logs\", nil)", out, err)
		}
	})

	t.Run("403_on_jobset_propagates_without_batch_job_fallback", func(t *testing.T) {
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get pods -n default -l jobset.sigs.k8s.io/jobset-name=tier3-job": {{ExitCode: 0, Stdout: ""}},
			"kubectl get jobsets.jobset.x-k8s.io tier3-job -n default":                {{ExitCode: 1, Stderr: `Error from server (Forbidden): jobsets.jobset.x-k8s.io "tier3-job" is forbidden`}},
		})
		orc := newTestK8sOrchestrator(mockExec)
		orc.client.KubeContext = "k8s-ctx"
		_, err := orc.GetJobLogs("tier3-job", orchestrator.LogsOptions{GKENamespace: "default"})
		if err == nil || !strings.Contains(err.Error(), "Forbidden") {
			t.Fatalf("GetJobLogs(403) err = %v, want Forbidden", err)
		}
		for _, c := range mockExec.Calls {
			if strings.Contains(c, "kubectl get job ") {
				t.Errorf("must not fall back to batch/v1 Job on 403; calls=%v", mockExec.Calls)
			}
		}
	})
}

func TestK8sCPUSizing_NoSharedCoreClampingOrTruncation(t *testing.T) {
	orc := newTestK8sOrchestrator(nil, func(o *Orchestrator) {
		o.client.Inventory = &Inventory{
			LabelScheme: SchemeGeneric,
			PoolNames:   []string{"aws-cpu", "small-cpu"},
			Pools: map[string]PoolCapacity{
				"aws-cpu":   {MachineType: "m5.16xlarge", AllocatableCPUMilli: 63800, MemMiBPerNode: 256000, ReadyNodes: 1},
				"small-cpu": {MachineType: "kind-worker", AllocatableCPUMilli: 940, MemMiBPerNode: 2048, ReadyNodes: 1},
			},
		}
	})
	bigJob := orchestrator.JobDefinition{ComputeType: "m5.16xlarge", NumSlices: 1}
	bigProf, err := orc.client.resolveK8sHardwareRequirements(&bigJob)
	if err != nil {
		t.Fatalf("resolveK8sHardwareRequirements(m5.16xlarge) err = %v", err)
	}
	cpuLim, _, _, _, err := orc.calculateResourceLimits(ManifestOptions{MachineType: "m5.16xlarge"}, bigProf)
	if err != nil || cpuLim != "62800m" {
		t.Errorf("m5.16xlarge CPU limit = (%q, %v), want 62800m (not clamped to 570m)", cpuLim, err)
	}

	smallJob := orchestrator.JobDefinition{ComputeType: "kind-worker", NumSlices: 1}
	smallProf, err := orc.client.resolveK8sHardwareRequirements(&smallJob)
	if err != nil {
		t.Fatalf("resolveK8sHardwareRequirements(kind-worker) err = %v", err)
	}
	smallLim, _, _, _, err := orc.calculateResourceLimits(ManifestOptions{MachineType: "kind-worker"}, smallProf)
	if err != nil || smallLim != "570m" {
		t.Errorf("kind-worker(940m) CPU limit = (%q, %v), want 570m (not truncated to 0)", smallLim, err)
	}
}

func TestTier3ConflictAndRollback(t *testing.T) {
	unownedJobDyn := &k8stest.VersionTrackingDynamicClient{
		GetByGVR: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
			if gvr == JobGVR {
				return &unstructured.Unstructured{Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": name, "namespace": ns, "labels": map[string]interface{}{"app": "other"}},
				}}, nil
			}
			return nil, apierrors.NewNotFound(gvr.GroupResource(), name)
		},
	}
	orc := newTestK8sOrchestrator(nil, func(o *Orchestrator) {
		o.client.Namespace = "team-a"
		o.client.Addons = AddonPlan{Resolved: true, JobSetEnabled: false}
		o.client.DynClient = unownedJobDyn
	})
	if _, err := orc.client.getJobStatus("taken", true); err == nil || !strings.Contains(err.Error(), "not managed by gcluster") {
		t.Fatalf("getJobStatus(unowned Job) err = %v, want unowned conflict error", err)
	}

	unownedSvcDyn := &k8stest.VersionTrackingDynamicClient{
		GetByGVR: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
			if gvr == ServiceGVR {
				return &unstructured.Unstructured{Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": name, "namespace": ns, "labels": map[string]interface{}{"app": "other"}},
				}}, nil
			}
			return nil, apierrors.NewNotFound(gvr.GroupResource(), name)
		},
	}
	orc.client.DynClient = unownedSvcDyn
	if _, err := orc.client.getJobStatus("taken-svc", true); err == nil || !strings.Contains(err.Error(), "Kubernetes Service named") {
		t.Fatalf("getJobStatus(unowned Service) err = %v, want unowned service conflict error", err)
	}

	rbJob := makeTestOwnedBatchJob("rb-job", "1")
	rbJob.SetNamespace("ml")
	rbSvc := makeTestOwnedService("rb-job", "1")
	rbSvc.SetNamespace("ml")
	mock := &k8stest.MockKubeClient{
		Namespace: "ml",
		Objects: map[string][]unstructured.Unstructured{
			"jobs":     {rbJob},
			"services": {rbSvc},
		},
	}
	rbOrc := newTestK8sOrchestrator(nil, func(o *Orchestrator) {
		o.client.KubeClient = mock
		o.client.Addons = AddonPlan{Resolved: true, JobSetEnabled: false}
	})
	if err := rbOrc.client.rollBackJob("ml", "rb-job", errors.New("gateway broken")); err == nil || !strings.Contains(err.Error(), "was not started") {
		t.Fatalf("rollBackJob(Tier-3) err = %v, want was not started", err)
	}
	if !slices.Equal(mock.Deleted["jobs"], []string{"rb-job"}) || !slices.Equal(mock.Deleted["services"], []string{"rb-job"}) {
		t.Errorf("rollBackJob(Tier-3) Deleted = %v, want jobs+services=[rb-job]", mock.Deleted)
	}
}

func TestTypeK8sLocalPreflight_RejectsGKEOnlyFlagsAndCloudMounts(t *testing.T) {
	orc := newTestK8sOrchestrator(k8stest.NewMockExecutor(nil))
	sm := orc.client.NewStorageManager(nil)
	cases := []struct {
		name    string
		job     orchestrator.JobDefinition
		wantErr string
	}{
		{"pathways", orchestrator.JobDefinition{IsPathwaysJob: true}, "Pathways"},
		{"placement_policy", orchestrator.JobDefinition{PlacementPolicy: "compact"}, "--placement-policy"},
		{"nap_provisioning", orchestrator.JobDefinition{GKENAPProvisioning: "spot"}, "--gke-nap-provisioning"},
		{"dry_run_gcs", orchestrator.JobDefinition{RawMounts: []string{"gs://my-bucket;/data"}, DryRunManifest: "/tmp/out.yaml"}, "GCS mounts"},
		{"dry_run_filestore", orchestrator.JobDefinition{RawMounts: []string{"filestore://10.0.0.1/share;/data"}, DryRunManifest: "/tmp/out.yaml"}, "Filestore mounts"},
	}
	for _, tc := range cases {
		if err := orc.validateSubmitLocalPreflight(sm, tc.job); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("%s: preflight err = %v, want %q", tc.name, err, tc.wantErr)
		}
	}
}

func TestSchemeGenericNodeSelectorAndCrossTierCollisions(t *testing.T) {
	genOrc := newTestK8sOrchestrator(nil, func(o *Orchestrator) {
		o.client.Inventory = &Inventory{
			LabelScheme: SchemeGeneric,
			PoolNames:   []string{"h100", "l4"},
			Pools: map[string]PoolCapacity{
				"h100": {MachineType: "a3-highgpu-8g", IsGPU: true, GPUsPerNode: 8, GPUResourceName: "nvidia.com/gpu", InstanceTypeLabel: "a3-highgpu-8g", GPUProductLabel: "NVIDIA-H100-80GB-HBM3"},
				"l4":   {MachineType: "g2-standard-96", IsGPU: true, GPUsPerNode: 8, GPUResourceName: "nvidia.com/gpu", InstanceTypeLabel: "g2-standard-96", GPUProductLabel: "NVIDIA-L4"},
			},
		}
	})
	sel := map[string]string{}
	if err := genOrc.applyPlatformNodeSelectorLabels(sel, SchedulingOptions{}, JobProfile{}, "nvidia-h100-80gb", "", "a3-highgpu-8g", false, true, false); err != nil {
		t.Fatalf("applyPlatformNodeSelectorLabels(SchemeGeneric) err = %v", err)
	}
	if sel[InstanceTypeLabel] != "a3-highgpu-8g" || sel[nvidiaGPUProductLabel] != "NVIDIA-H100-80GB-HBM3" {
		t.Errorf("SchemeGeneric nodeSelector = %v, want observed H100 labels", sel)
	}

	crossDyn := &k8stest.VersionTrackingDynamicClient{
		GetByGVR: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
			if gvr == JobGVR && name == "active-t3" {
				return &unstructured.Unstructured{Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": name, "namespace": ns, "uid": "u1", "labels": map[string]interface{}{WorkloadLabel: name}},
					"status":   map[string]interface{}{"active": int64(1)},
				}}, nil
			}
			if gvr == JobSetGVR && name == "active-js" {
				return &unstructured.Unstructured{Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": name, "namespace": ns, "uid": "u2"},
					"spec":     map[string]interface{}{"suspend": false},
				}}, nil
			}
			return nil, apierrors.NewNotFound(gvr.GroupResource(), name)
		},
	}
	jsOrc := newTestK8sOrchestrator(nil, func(o *Orchestrator) {
		o.client.Namespace = "ml"
		o.client.DynClient = crossDyn
		o.client.Addons = AddonPlan{Resolved: true, JobSetEnabled: true}
	})
	if st, err := jsOrc.client.getJobStatus("active-t3", true); err != nil || st == "" {
		t.Errorf("JobSet submit checking active Tier-3 job = (%q, %v), want non-empty active status", st, err)
	}
	t3Orc := newTestK8sOrchestrator(nil, func(o *Orchestrator) {
		o.client.Namespace = "ml"
		o.client.DynClient = crossDyn
		o.client.Addons = AddonPlan{Resolved: true, JobSetEnabled: false}
	})
	if st, err := t3Orc.client.getJobStatus("active-js", true); err != nil || st == "" {
		t.Errorf("Tier-3 submit checking active JobSet = (%q, %v), want non-empty active status", st, err)
	}
}

func TestSchemeGKETPUNodeSelector_PrefersObservedLabel(t *testing.T) {
	tpuPool := PoolCapacity{
		MachineType:            "ct5l-hightpu-8t",
		IsTPU:                  true,
		TPUType:                "v5e",
		TPUsPerNode:            8,
		GKETPUAcceleratorLabel: "tpu-v5-lite-device",
		InstanceTypeLabel:      "ct5l-hightpu-8t",
		NodePoolName:           "v5e-pool",
		ReadyNodes:             1,
	}
	orc := newTestK8sOrchestrator(nil, func(o *Orchestrator) {
		o.client.Inventory = &Inventory{
			LabelScheme: SchemeGKE,
			PoolNames:   []string{"v5e-pool"},
			Pools:       map[string]PoolCapacity{"v5e-pool": tpuPool},
		}
	})
	selYAML, err := orc.buildNodeSelector(SchedulingOptions{Topology: "2x4", IsTPU: true}, orchestrator.JobDefinition{MachineType: "ct5l-hightpu-8t"}, JobProfile{IsTPU: true, K8sPool: &tpuPool, CapacityCount: 8})
	if err != nil {
		t.Fatalf("buildNodeSelectorWithProfile(ct5l-hightpu-8t on SchemeGKE) err = %v", err)
	}
	if !strings.Contains(selYAML, "cloud.google.com/gke-tpu-accelerator: tpu-v5-lite-device") {
		t.Errorf("expected observed gke-tpu-accelerator label tpu-v5-lite-device, got:\n%s", selYAML)
	}
	if strings.Contains(selYAML, "cloud.google.com/gke-tpu-accelerator: ct5l-hightpu-8t") {
		t.Errorf("must not emit raw ct5l-hightpu-8t into gke-tpu-accelerator:\n%s", selYAML)
	}

	// ExplicitMode (no matched pool) falls back to static machine map.
	explicitOrc := newTestK8sOrchestrator(nil, func(o *Orchestrator) {
		o.client.Inventory = &Inventory{LabelScheme: SchemeGKE, ExplicitMode: true}
	})
	explicitYAML, err := explicitOrc.buildNodeSelector(SchedulingOptions{Topology: "2x2", IsTPU: true}, orchestrator.JobDefinition{MachineType: "ct6e-standard-4t"}, JobProfile{IsTPU: true, CapacityCount: 4})
	if err != nil {
		t.Fatalf("buildNodeSelectorWithProfile(explicit SchemeGKE TPU) err = %v", err)
	}
	if !strings.Contains(explicitYAML, "cloud.google.com/gke-tpu-accelerator: tpu-v6e-slice") {
		t.Errorf("expected static map fallback tpu-v6e-slice when no pool matched, got:\n%s", explicitYAML)
	}

	// Matched SchemeGKE TPU pool without gke-tpu-accelerator label falls back to observed instance-type label.
	unlabeledTPUPool := PoolCapacity{
		MachineType:       "ct5l-hightpu-8t",
		IsTPU:             true,
		TPUType:           "v5e",
		TPUsPerNode:       8,
		InstanceTypeLabel: "ct5l-hightpu-8t",
		ReadyNodes:        1,
	}
	fallbackYAML, err := orc.buildNodeSelector(SchedulingOptions{Topology: "2x4", IsTPU: true}, orchestrator.JobDefinition{MachineType: "ct5l-hightpu-8t"}, JobProfile{IsTPU: true, K8sPool: &unlabeledTPUPool, CapacityCount: 8})
	if err != nil {
		t.Fatalf("buildNodeSelectorWithProfile(unlabeled SchemeGKE TPU pool) err = %v", err)
	}
	if strings.Contains(fallbackYAML, "cloud.google.com/gke-tpu-accelerator") || !strings.Contains(fallbackYAML, "node.kubernetes.io/instance-type: ct5l-hightpu-8t") {
		t.Errorf("unlabeled SchemeGKE TPU pool should fall back to observed instance-type, got:\n%s", fallbackYAML)
	}
}

func TestObservedNodeSelector_PreservesPipeAffinityAndEmitsForCPUGPUOnTPUSlice(t *testing.T) {
	tpuSliceOrc := newTestK8sOrchestrator(nil, func(o *Orchestrator) {
		o.client.Inventory = &Inventory{
			LabelScheme: SchemeTPUSlice,
			PoolNames:   []string{"gpu-a100", "cpu-pool"},
			Pools: map[string]PoolCapacity{
				"gpu-a100": {MachineType: "a2-highgpu-8g", IsGPU: true, GPUsPerNode: 8, GPUResourceName: "nvidia.com/gpu", InstanceTypeLabel: "a2-highgpu-8g", GPUProductLabel: "NVIDIA-A100-SXM4-80GB", ReadyNodes: 2},
				"cpu-pool": {MachineType: "n2-standard-16", InstanceTypeLabel: "n2-standard-16", ReadyNodes: 2},
			},
		}
	})

	// GPU job on a SchemeTPUSlice cluster with pipe-delimited affinity on instance-type:
	// must NOT overwrite instance-type in nodeSelector, while still emitting observed GPU product label.
	gpuPool := tpuSliceOrc.client.Inventory.Pools["gpu-a100"]
	sel := map[string]string{}
	schedOpts := SchedulingOptions{
		NodeAffinityLabels: map[string]string{InstanceTypeLabel: "a2-highgpu-8g|a2-ultragpu-8g"},
	}
	err := tpuSliceOrc.applyPlatformNodeSelectorLabels(sel, schedOpts, JobProfile{K8sPool: &gpuPool}, "nvidia-a100-80gb", "", "a2-highgpu-8g", false, true, false)
	if err != nil {
		t.Fatalf("applyPlatformNodeSelectorLabels(GPU on SchemeTPUSlice) err = %v", err)
	}
	if _, leaked := sel[InstanceTypeLabel]; leaked {
		t.Errorf("nodeSelector leaked pipe-affinity key %s: %v", InstanceTypeLabel, sel)
	}
	if sel[nvidiaGPUProductLabel] != "NVIDIA-A100-SXM4-80GB" {
		t.Errorf("GPU on SchemeTPUSlice missing observed product label: %v", sel)
	}

	// CPU job on SchemeTPUSlice cluster emits observed instance-type selector.
	cpuPool := tpuSliceOrc.client.Inventory.Pools["cpu-pool"]
	cpuSel := map[string]string{}
	if err := tpuSliceOrc.applyPlatformNodeSelectorLabels(cpuSel, SchedulingOptions{}, JobProfile{IsCPUMachine: true, K8sPool: &cpuPool}, "", "", "n2-standard-16", false, false, true); err != nil {
		t.Fatalf("applyPlatformNodeSelectorLabels(CPU on SchemeTPUSlice) err = %v", err)
	}
	if cpuSel[InstanceTypeLabel] != "n2-standard-16" {
		t.Errorf("CPU on SchemeTPUSlice nodeSelector = %v, want %s=n2-standard-16", cpuSel, InstanceTypeLabel)
	}
}

func TestSchemeGKEGPUNodeSelector_NoSyntheticOrSlashLabels(t *testing.T) {
	migPool := PoolCapacity{
		MachineType:       "a2-highgpu-1g",
		NodePoolName:      "mig-pool",
		IsGPU:             true,
		GPUsPerNode:       7,
		GPUType:           "nvidia.com/mig-1g.5gb",
		GPUResourceName:   "nvidia.com/mig-1g.5gb",
		InstanceTypeLabel: "a2-highgpu-1g",
		GPUProductLabel:   "NVIDIA-A100-SXM4-40GB",
		ReadyNodes:        2,
	}
	orc := newTestK8sOrchestrator(nil, func(o *Orchestrator) {
		o.client.Inventory = &Inventory{
			LabelScheme: SchemeGKE,
			PoolNames:   []string{"mig"},
			Pools:       map[string]PoolCapacity{"mig": migPool},
		}
	})
	selYAML, err := orc.buildNodeSelector(SchedulingOptions{}, orchestrator.JobDefinition{MachineType: "a2-highgpu-1g"}, JobProfile{K8sPool: &migPool, CapacityCount: 7, GPUResourceName: "nvidia.com/mig-1g.5gb"})
	if err != nil {
		t.Fatalf("buildNodeSelectorWithProfile(MIG on SchemeGKE) err = %v", err)
	}
	if strings.Contains(selYAML, "cloud.google.com/gke-accelerator") {
		t.Errorf("MIG pool without gke-accelerator label must not emit cloud.google.com/gke-accelerator:\n%s", selYAML)
	}
	if !strings.Contains(selYAML, "nvidia.com/gpu.product: NVIDIA-A100-SXM4-40GB") {
		t.Errorf("MIG pool on SchemeGKE should fall back to observed product label:\n%s", selYAML)
	}

	// ExplicitMode with nvidia.com/mig-1g.5gb must never emit '/' in cloud.google.com/gke-accelerator.
	explicitOrc := newTestK8sOrchestrator(nil, func(o *Orchestrator) {
		o.client.Inventory = &Inventory{LabelScheme: SchemeGKE, ExplicitMode: true}
	})
	explicitYAML, err := explicitOrc.buildNodeSelector(SchedulingOptions{}, orchestrator.JobDefinition{MachineType: "nvidia.com/mig-1g.5gb"}, JobProfile{CapacityCount: 1, GPUResourceName: "nvidia.com/mig-1g.5gb"})
	if err != nil || strings.Contains(explicitYAML, "cloud.google.com/gke-accelerator") {
		t.Errorf("ExplicitMode nvidia.com/mig-1g.5gb emitted invalid selector: %q (err=%v)", explicitYAML, err)
	}
}

func TestInitializeK8sJobSubmission_ValidatesResolvedCustomTemplate(t *testing.T) {
	tplDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tplDir, "job.tmpl"), []byte("{{ .InvalidUnclosed"), 0600); err != nil {
		t.Fatal(err)
	}
	// Simulate JobSet and Kueue absent at runtime (GCLUSTER_DISABLE_JOBSET unset).
	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl get --raw /apis/" + TPUSliceAPIGroupVersion: {{ExitCode: 0, Stdout: "{}"}},
	})
	orc := newTestK8sOrchestrator(mockExec)
	orc.client.KubeContext = "tier3-tpl-ctx"
	orc.client.KubeCluster = "tpu-slice-cluster"
	orc.client.CustomTemplatesPath = tplDir
	orc.client.KubeClient = &k8stest.MockKubeClient{
		Namespace: "ml-ns",
		Objects:   map[string][]unstructured.Unstructured{"namespaces": {k8stest.NamespaceObject("ml-ns")}},
	}
	job := orchestrator.JobDefinition{
		WorkloadName:   "bad-tpl",
		ClusterName:    "tpu-slice-cluster",
		GKENamespace:   "ml-ns",
		DryRunManifest: filepath.Join(t.TempDir(), "out.yaml"),
	}
	if err := orc.initializeJobSubmission(&job); err == nil || !strings.Contains(err.Error(), "job.tmpl") {
		t.Fatalf("initializeJobSubmission(broken custom job.tmpl) err = %v, want job.tmpl validation error", err)
	}
}

func TestGenericObservedNodeSelector_AMDAndVendorFallback(t *testing.T) {
	amdPool := PoolCapacity{
		MachineType:        "mi300x-bm",
		IsGPU:              true,
		GPUType:            "AMD_INSTINCT_MI300X",
		GPUResourceName:    "amd.com/gpu",
		InstanceTypeLabel:  "mi300x-bm",
		GPUProductLabelKey: amdGPUProductLabel,
		GPUProductLabel:    "AMD_INSTINCT_MI300X",
		GPUsPerNode:        8,
		ReadyNodes:         2,
	}
	orc := newTestK8sOrchestrator(nil, func(o *Orchestrator) {
		o.client.Inventory = &Inventory{
			LabelScheme: SchemeGeneric,
			PoolNames:   []string{"amd-pool"},
			Pools:       map[string]PoolCapacity{"amd-pool": amdPool},
		}
	})

	// Emits amd.com/gpu.product-name and finds pool via job.ComputeType when K8sPool is nil.
	selYAML, err := orc.buildNodeSelector(SchedulingOptions{}, orchestrator.JobDefinition{ComputeType: "AMD_INSTINCT_MI300X"}, JobProfile{CapacityCount: 8, GPUResourceName: "amd.com/gpu"})
	if err != nil {
		t.Fatalf("buildNodeSelectorWithProfile(AMD) err = %v", err)
	}
	if !strings.Contains(selYAML, "amd.com/gpu.product-name: AMD_INSTINCT_MI300X") || strings.Contains(selYAML, "nvidia.com/gpu.product") {
		t.Errorf("AMD nodeSelector = %q, want amd.com/gpu.product-name and no nvidia label", selYAML)
	}

	// Empty GPUProductLabelKey falls back by vendor: AMD -> amd.com/gpu.product-name, Intel -> gpu.intel.com/product, unknown -> none.
	amdNoKey := amdPool
	amdNoKey.GPUProductLabelKey = ""
	amdNoRes := amdNoKey
	amdNoRes.GPUResourceName = ""
	intelPool := PoolCapacity{IsGPU: true, GPUResourceName: "gpu.intel.com/xe", GPUProductLabel: "Max_1550"}
	customPool := PoolCapacity{IsGPU: true, GPUResourceName: "example.com/gpu", GPUProductLabel: "Custom-X1"}

	for _, tc := range []struct {
		name        string
		profile     JobProfile
		computeType string
		want        map[string]string
	}{
		{
			name:    "amd_pool_resource_fallback",
			profile: JobProfile{K8sPool: &amdNoKey},
			want:    map[string]string{InstanceTypeLabel: "mi300x-bm", amdGPUProductLabel: "AMD_INSTINCT_MI300X"},
		},
		{
			name:    "amd_profile_resource_fallback",
			profile: JobProfile{K8sPool: &amdNoRes, GPUResourceName: "amd.com/gpu"},
			want:    map[string]string{InstanceTypeLabel: "mi300x-bm", amdGPUProductLabel: "AMD_INSTINCT_MI300X"},
		},
		{
			name:        "amd_uppercase_computetype_fallback",
			profile:     JobProfile{K8sPool: &amdNoRes},
			computeType: "AMD.COM/GPU",
			want:        map[string]string{InstanceTypeLabel: "mi300x-bm", amdGPUProductLabel: "AMD_INSTINCT_MI300X"},
		},
		{
			name:    "unknown_vendor_fails_closed",
			profile: JobProfile{K8sPool: &amdNoRes},
			want:    map[string]string{InstanceTypeLabel: "mi300x-bm"},
		},
		{
			name:    "intel_pool_resource_fallback",
			profile: JobProfile{K8sPool: &intelPool},
			want:    map[string]string{intelGPUProductLabel: "Max_1550"},
		},
		{
			name:    "unrecognized_vendor_omits_product_label",
			profile: JobProfile{K8sPool: &customPool},
			want:    map[string]string{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sel := map[string]string{}
			orc.client.applyGenericObservedNodeSelector(sel, nil, tc.profile, tc.computeType, "", true)
			if !maps.Equal(sel, tc.want) {
				t.Errorf("selector = %v, want %v", sel, tc.want)
			}
		})
	}
}

func TestResolveAndValidateTPUSlices_Tier3DuplicatePipeAndProfileIsTPU(t *testing.T) {
	inv := &Inventory{
		LabelScheme: SchemeTPUSlice,
		Slices: []SliceInfo{
			{Name: "ready-slice", TPUType: "tpu7x", Topology: "2x2x1", Ready: true, NodesPerSlice: 1, ChipsPerNode: 4},
			{Name: "ready-slice-2", TPUType: "tpu7x", Topology: "2x2x1", Ready: true, NodesPerSlice: 1, ChipsPerNode: 4},
		},
	}
	orc := newTestK8sOrchestrator(nil, func(o *Orchestrator) {
		o.client.Inventory = inv
		o.client.Addons = AddonPlan{Resolved: true, JobSetEnabled: false}
	})

	dupJob := orchestrator.JobDefinition{
		ComputeType:    "tpu7x-standard-4t",
		NumSlices:      1,
		NodeConstraint: map[string]string{tpuSliceNameLabel: "ready-slice|ready-slice"},
	}
	if _, err := orc.client.resolveK8sHardwareRequirements(&dupJob); err != nil {
		t.Fatalf("duplicate pipe-delimited single slice should deduplicate via parseAffinityValues, got err = %v", err)
	}
	if dupJob.Topology != "2x2x1" || dupJob.NodesPerSlice != 1 {
		t.Errorf("dupJob resolved (Topology=%q, NodesPerSlice=%d), want (2x2x1, 1)", dupJob.Topology, dupJob.NodesPerSlice)
	}

	multiJob := orchestrator.JobDefinition{
		ComputeType:    "tpu7x-standard-4t",
		NumSlices:      1,
		NodeConstraint: map[string]string{tpuSliceNameLabel: "ready-slice|ready-slice-2"},
	}
	if _, err := orc.client.resolveK8sHardwareRequirements(&multiJob); err == nil || !strings.Contains(err.Error(), "cannot target multiple TPU slices") {
		t.Fatalf("distinct pipe-delimited slices in Tier-3 err = %v, want multi-slice rejection", err)
	}

	emptyElemJob := orchestrator.JobDefinition{
		ComputeType:    "tpu7x-standard-4t",
		NumSlices:      1,
		NodeConstraint: map[string]string{tpuSliceNameLabel: "ready-slice|"},
	}
	if _, err := orc.client.resolveK8sHardwareRequirements(&emptyElemJob); err == nil || !strings.Contains(err.Error(), "empty element") {
		t.Fatalf("trailing pipe slice constraint err = %v, want empty element error", err)
	}

	// Verify validatePostHardwareChecks honors profile.IsTPU directly without re-scanning pools.
	gkeSchemeOrc := newTestK8sOrchestrator(nil, func(o *Orchestrator) {
		o.client.Inventory = &Inventory{LabelScheme: SchemeGKE}
		o.client.Addons = AddonPlan{Resolved: true, JobSetEnabled: false}
	})
	customHostJob := orchestrator.JobDefinition{
		MachineType:    "bm-host",
		NodesPerSlice:  2,
		NumSlices:      1,
		DryRunManifest: "/tmp/out.yaml",
	}
	if err := gkeSchemeOrc.validatePostHardwareChecks(gkeSchemeOrc.client.NewStorageManager(nil), &customHostJob, JobProfile{IsTPU: true}); err == nil || !strings.Contains(err.Error(), GKENodePoolLabel) {
		t.Errorf("validatePostHardwareChecks(IsTPU=true on bm-host) err = %v, want GKE nodepool pinning error", err)
	}
	if err := gkeSchemeOrc.validatePostHardwareChecks(gkeSchemeOrc.client.NewStorageManager(nil), &customHostJob, JobProfile{IsTPU: false}); err != nil {
		t.Errorf("validatePostHardwareChecks(IsTPU=false on bm-host) unexpected err = %v", err)
	}
}

func TestSubmitJob_TypeK8sMultiSliceDryRun(t *testing.T) {
	orc, mockExec := makeTPUSliceK8sSubmitOrchestrator(t, false)
	outPath := filepath.Join(t.TempDir(), "multislice.yaml")
	err := orc.SubmitJob(orchestrator.JobDefinition{
		WorkloadName:          "ms-job",
		ClusterName:           "tpu-slice-cluster",
		GKENamespace:          "ml-ns",
		Topology:              "2x2x1",
		ImageName:             "registry.local/jax:v1",
		CommandToRun:          "python3 train.py",
		NumSlices:             2,
		UseParallelContainers: true,
		DryRunManifest:        outPath,
	})
	if err != nil {
		t.Fatalf("SubmitJob(multi-slice) err = %v", err)
	}
	assertZeroGCloudOrKueueSlicingCalls(t, mockExec.Calls)
	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	js := parseRenderedJobSet(t, string(raw))
	if js.Labels[tpuSlicePrefixLabel] != "ms-job" {
		t.Errorf("multi-slice JobSet labels = %v, want %s=ms-job", js.Labels, tpuSlicePrefixLabel)
	}
	podTmpl := js.Spec.ReplicatedJobs[0].Template.Spec.Template
	if podTmpl.Labels[tpuSliceTopologyLabel] != "2x2x1" || podTmpl.Labels[tpuSliceTypeLabel] != "tpu7x" {
		t.Errorf("multi-slice pod labels = %v, want type=tpu7x topology=2x2x1", podTmpl.Labels)
	}
	if _, hasPrefix := podTmpl.Labels[tpuSlicePrefixLabel]; hasPrefix {
		t.Errorf("multi-slice pod must not set %s: %v", tpuSlicePrefixLabel, podTmpl.Labels)
	}
	if podTmpl.Spec.SchedulerName != tpuSliceSchedulerName {
		t.Errorf("multi-slice schedulerName = %q, want %q", podTmpl.Spec.SchedulerName, tpuSliceSchedulerName)
	}
	if podTmpl.Annotations[tpuNumSlicesAnnotation] != "2" || podTmpl.Annotations[tpuSliceGroupNameAnnotation] != "ms-job" {
		t.Errorf("multi-slice annotations = %v, want num-slices=2 slice-group-name=ms-job", podTmpl.Annotations)
	}
	if len(podTmpl.Spec.Containers) != 1 || len(podTmpl.Spec.Containers[0].Ports) != 1 || podTmpl.Spec.Containers[0].Ports[0].ContainerPort != 8471 {
		t.Errorf("expected 1 container with port 8471 in TypeK8s mode, got %+v", podTmpl.Spec.Containers)
	}
}

func TestDiscoverK8sInventory_TPUSliceExplicitModeAndCacheInvalidation(t *testing.T) {
	t.Setenv(LabelSchemeEnvVar, "")

	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "nodes"}, "", errors.New("forbidden"))
	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl get --raw /apis/slice.tpu.google.com --request-timeout=10s": {{ExitCode: 0, Stdout: "{}"}},
	})
	orc := newTestK8sOrchestrator(mockExec)
	orc.client.KubeContext = "tpu-slice-ctx"
	orc.client.KubeClient = &k8stest.MockKubeClient{
		ListErrs: map[string]error{
			"nodes":          forbidden,
			"slices":         forbidden,
			"partitiontrees": forbidden,
		},
	}

	inv, err := orc.client.DiscoverK8sInventory()
	if err != nil {
		t.Fatalf("DiscoverK8sInventory failed: %v", err)
	}
	if !inv.ExplicitMode || inv.LabelScheme != SchemeTPUSlice || orc.client.Inventory != inv {
		t.Fatalf("got ExplicitMode=%v LabelScheme=%q cached=%v, want (true, tpu-slice, true)", inv.ExplicitMode, inv.LabelScheme, orc.client.Inventory == inv)
	}
	mockExec.AssertAllKubectlPinned(t, "tpu-slice-ctx")
	if err := orc.SubmitJob(orchestrator.JobDefinition{GKEMTCEnabled: true}); err == nil || !strings.Contains(err.Error(), "not supported in Kubernetes (k8s) mode") {
		t.Fatalf("SubmitJob(TypeK8s MTC) err = %v, want TypeK8s unsupported error", err)
	}
	if orc.client.Inventory != nil {
		t.Errorf("TypeK8s SubmitJob early return must clear cached inventory")
	}
}

func TestMultiSliceTPUSliceJobSet_ExclusiveTopologyCardinalityAndTypoFailFast(t *testing.T) {
	orc, _ := makeTPUSliceK8sSubmitOrchestrator(t, false)
	mk := orc.client.KubeClient.(*k8stest.MockKubeClient)
	mk.Objects["slices"] = append(mk.Objects["slices"], unstructured.Unstructured{Object: map[string]interface{}{
		"metadata": map[string]interface{}{"name": "ready-2x2x2-b"},
		"spec":     map[string]interface{}{"type": "tpu7x", "topology": "2x2x2"},
		"status": map[string]interface{}{
			"conditions": []interface{}{
				map[string]interface{}{"type": "Ready", "status": "True", "reason": "SliceReady"},
			},
		},
	}})

	outPath := filepath.Join(t.TempDir(), "multi-slice.yaml")
	if err := orc.SubmitJob(orchestrator.JobDefinition{
		WorkloadName:   "tpu-multi",
		ClusterName:    "tpu-slice-cluster",
		GKENamespace:   "ml-ns",
		ImageName:      "registry.local/jax:v1",
		CommandToRun:   "python3 train.py",
		NumSlices:      2,
		NodeConstraint: map[string]string{tpuSliceNameLabel: "ready-2x2x2|ready-2x2x2-b"},
		DryRunManifest: outPath,
	}); err != nil {
		t.Fatalf("multi-slice JobSet SubmitJob err = %v", err)
	}
	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "alpha.jobset.sigs.k8s.io/exclusive-topology: "+tpuSliceNameLabel) {
		t.Errorf("multi-slice SchemeTPUSlice JobSet missing exclusive-topology annotation:\n%s", string(raw))
	}

	orc2, _ := makeTPUSliceK8sSubmitOrchestrator(t, false)
	if err := orc2.SubmitJob(orchestrator.JobDefinition{
		WorkloadName:   "tpu-short",
		ClusterName:    "tpu-slice-cluster",
		GKENamespace:   "ml-ns",
		ImageName:      "registry.local/jax:v1",
		CommandToRun:   "python3 train.py",
		NumSlices:      2,
		NodeConstraint: map[string]string{tpuSliceNameLabel: "ready-2x2x2|ready-2x2x2"},
		DryRunManifest: filepath.Join(t.TempDir(), "short.yaml"),
	}); err == nil || !strings.Contains(err.Error(), "requires at least 2 distinct READY slices") {
		t.Errorf("--num-slices=2 with duplicate slice err = %v, want distinct slice count error", err)
	}

	orc3, _ := makeTPUSliceK8sSubmitOrchestrator(t, false)
	if err := orc3.SubmitJob(orchestrator.JobDefinition{
		WorkloadName:   "tpu-typo",
		ClusterName:    "tpu-slice-cluster",
		GKENamespace:   "ml-ns",
		ComputeType:    "tpu7x",
		ImageName:      "registry.local/jax:v1",
		CommandToRun:   "python3 train.py",
		NumSlices:      1,
		NodeConstraint: map[string]string{tpuSliceNameLabel: "typo-slice"},
		DryRunManifest: filepath.Join(t.TempDir(), "typo.yaml"),
	}); err == nil || !strings.Contains(err.Error(), `TPU slice "typo-slice" does not exist`) {
		t.Errorf("typo slice without --topology err = %v, want 'does not exist'", err)
	}
}

func TestDiscoverK8sInventory_NodeConstraintInvariant(t *testing.T) {
	t.Setenv(LabelSchemeEnvVar, "")

	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "nodes"}, "", errors.New("forbidden"))
	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl get --raw /apis/slice.tpu.google.com --request-timeout=10s": {{ExitCode: 1, Stderr: "Error from server (NotFound): 404 page not found"}},
	})
	orc := newTestK8sOrchestrator(mockExec)
	orc.client.KubeContext = "generic-ctx"
	orc.client.KubeClient = &k8stest.MockKubeClient{
		ListErrs: map[string]error{"nodes": forbidden},
	}

	job := orchestrator.JobDefinition{
		ComputeType:    "tpu7x",
		NodeConstraint: map[string]string{tpuSliceNameLabel: "some-slice"},
	}
	sm := orc.client.NewStorageManager(nil)
	if err := orc.validateSubmitLocalPreflight(sm, job); err != nil {
		t.Fatalf("validateSubmitLocalPreflight failed: %v", err)
	}
	inv, err := orc.client.DiscoverK8sInventory()
	if err != nil {
		t.Fatalf("DiscoverK8sInventory failed: %v", err)
	}
	if !inv.ExplicitMode || inv.LabelScheme != SchemeGeneric {
		t.Fatalf("got ExplicitMode=%v LabelScheme=%q, want (true, generic)", inv.ExplicitMode, inv.LabelScheme)
	}
	if orc.client.Inventory != inv {
		t.Errorf("orc.inventory did not cache discovered inventory")
	}
	mockExec.AssertAllKubectlPinned(t, "generic-ctx")
	if len(mockExec.Timeouts) != 1 {
		t.Errorf("timeouts = %v, want the single bounded API group probe", mockExec.Timeouts)
	}
}

func TestK8sHostNetwork_PreservesHostNetworkWithServiceAccount(t *testing.T) {
	orc := newTestK8sOrchestrator(nil)
	opts, err := orc.PrepareManifestOptions(orchestrator.JobDefinition{
		WorkloadName:       "tpu-sa-job",
		ComputeType:        "tpu7x-standard-4t",
		MachineType:        "tpu7x-standard-4t",
		ServiceAccountName: "my-sa",
		NumSlices:          1,
		NodesPerSlice:      1,
	}, "alpine:3.20", JobProfile{IsTPU: true, CapacityCount: 4})
	if err != nil {
		t.Fatalf("PrepareManifestOptions() err = %v", err)
	}
	manifest, err := orc.GenerateJobSetManifest(opts, JobProfile{IsTPU: true, CapacityCount: 4})
	if err != nil {
		t.Fatalf("GenerateJobSetManifest() err = %v", err)
	}
	if !strings.Contains(manifest, "hostNetwork: true") {
		t.Errorf("TypeK8s TPU job with --service-account must keep hostNetwork=true:\n%s", manifest)
	}
}
