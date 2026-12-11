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

package gke

import (
	"strings"
	"testing"

	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/internal/k8stest"
	"hpc-toolkit/pkg/orchestrator/k8s"
	"hpc-toolkit/pkg/shell"
)

func TestProvider_RegisterAndNewDetectedOrchestrator(t *testing.T) {
	t.Parallel()
	RegisterProviders()

	rawOrc, err := orchestrator.NewJobOrchestrator(orchestrator.Detection{
		Type:        orchestrator.TypeGKE,
		KubeContext: "gke_proj_us-central1_c1",
		ClusterName: "c1",
	})
	if err != nil {
		t.Fatalf("NewJobOrchestrator(TypeGKE) err = %v", err)
	}
	g, ok := rawOrc.(*GKEOrchestrator)
	if !ok {
		t.Fatalf("NewJobOrchestrator(TypeGKE) returned %T, want *GKEOrchestrator", rawOrc)
	}
	if g.client.ContextResolver == nil {
		t.Error("detected GKEOrchestrator.client.ContextResolver = nil, want resolveGKEContext")
	}
	if !g.client.SkipTPUSliceProbe {
		t.Error("detected GKEOrchestrator.client.SkipTPUSliceProbe = false, want true")
	}
	if g.client.Guidance.ClusterKind != "GKE cluster" {
		t.Errorf("Guidance.ClusterKind = %q, want %q", g.client.Guidance.ClusterKind, "GKE cluster")
	}
}

func TestGKEGuidanceFormatters(t *testing.T) {
	t.Parallel()
	gd := gkeGuidance()

	if got, want := gd.CancelCommand("my-job", "my-cluster", "us-central1", "my-proj", "ml"),
		"gcluster job cancel my-job --cluster my-cluster --location us-central1 --project my-proj --gke-namespace ml"; got != want {
		t.Errorf("CancelCommand() = %q, want %q", got, want)
	}
	if got, want := gd.CancelCommand("my-job", "", "", "", ""),
		"gcluster job cancel my-job"; got != want {
		t.Errorf("CancelCommand(minimal) = %q, want %q", got, want)
	}

	url := gd.WorkloadConsoleURL("my-cluster", "us-central1", "my-proj", "ml", "my-job")
	if !strings.Contains(url, "console.cloud.google.com/kubernetes/workload/gke/us-central1/my-cluster/details/my-job?project=my-proj") {
		t.Errorf("WorkloadConsoleURL() = %q, want GKE workload console URL", url)
	}

	opts := orchestrator.LogsOptions{ClusterName: "my-cluster", ClusterLocation: "us-central1", ProjectID: "my-proj"}
	notice := gd.MainOnlyLogsNotice("my-job", "ml", opts, 12, 12, false)
	if !strings.Contains(notice, "12 pods") || !strings.Contains(notice, "console.cloud.google.com") {
		t.Errorf("MainOnlyLogsNotice() = %q, want pod count and Cloud Console URL", notice)
	}

	tooManyErr := gd.TooManyLogStreamsError("my-job", "ml", opts, 25, 25, false)
	if tooManyErr == nil || !strings.Contains(tooManyErr.Error(), "25 pods") || !strings.Contains(tooManyErr.Error(), "console.cloud.google.com") {
		t.Errorf("TooManyLogStreamsError() = %v, want pod count and Cloud Console URL", tooManyErr)
	}
}

func TestGKEGetJobLogs_SkipsTPUSliceProbeOnPendingPods(t *testing.T) {
	// Even with GCLUSTER_LABEL_SCHEME=tpu-slice in the environment, GKEOrchestrator must never
	// probe /apis/slice.tpu.google.com or list Slice CRs when logs hit pending/unscheduled pods.
	t.Setenv(k8s.LabelSchemeEnvVar, "tpu-slice")

	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl get jobsets": {{ExitCode: 0, Stdout: "\tFalse\tmain-job\n1 1\tworkload-container\n"}},
		"kubectl get pods":    {{ExitCode: 0, Stdout: "pending-job-main-job-0-0\tPending\tUnschedulable\t0/1 nodes available\n"}},
		"kubectl get events":  {{ExitCode: 0, Stdout: ""}},
		"kubectl logs":        {{ExitCode: 1, Stderr: "Error from server (BadRequest): container \"workload-container\" in pod \"pending-job-main-job-0-0\" is waiting to start: ContainerCreating"}},
	})
	orc := newTestGKEOrchestrator(mockExec)
	orc.clusterDesc = testClusterDesc(false, true)
	orc.client.KubeconfigLoader = k8stest.StaticLoader(k8stest.KubeconfigWith("https://"+testPublicIP, []byte(testCAPEM), gkeExec(), k8stest.TestContext))
	orc.client.KubeClient = &k8stest.MockKubeClient{Namespace: "default"}

	_, _ = orc.GetJobLogs("pending-job", orchestrator.LogsOptions{
		ClusterName:     testCluster,
		ClusterLocation: testLocation,
		ProjectID:       testProject,
	})
	for _, call := range mockExec.Calls {
		if strings.Contains(call, k8s.TPUSliceAPIGroupVersion) || strings.Contains(call, k8s.TPUSliceResource) {
			t.Errorf("GKEOrchestrator.GetJobLogs must not probe TPU Slice API: %q", call)
		}
	}
}
