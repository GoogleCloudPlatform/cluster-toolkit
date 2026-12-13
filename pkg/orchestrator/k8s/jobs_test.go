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
	"encoding/json"
	"errors"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/internal/k8stest"
	"hpc-toolkit/pkg/shell"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/jsonpath"
)

func TestWorkloadPodSelector(t *testing.T) {
	t.Parallel()
	if got := workloadPodSelector("my-job", false); got != "jobset.sigs.k8s.io/jobset-name=my-job" {
		t.Errorf("workloadPodSelector(jobset) = %q", got)
	}
	if got := workloadPodSelector("my-job", true); got != WorkloadLabel+"=my-job,batch.kubernetes.io/job-name=my-job" {
		t.Errorf("workloadPodSelector(batch job) = %q", got)
	}
}

func TestListJobs_MergingFilteringAndFallback(t *testing.T) {
	batchObj := unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "batch/v1",
		"kind":       "Job",
		"metadata":   map[string]any{"name": "t3-job", "namespace": "ml", "labels": map[string]any{WorkloadLabel: "t3-job"}},
		"status":     map[string]any{"active": int64(1)},
	}}
	jsOwnedBatch := unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "batch/v1",
		"kind":       "Job",
		"metadata":   map[string]any{"name": "js-child", "namespace": "ml", "labels": map[string]any{WorkloadLabel: "js-child", "jobset.sigs.k8s.io/jobset-name": "js-1"}},
	}}

	t.Run("merges JobSets and standalone batch Jobs and filters by name and status", func(t *testing.T) {
		kc := &k8stest.MockKubeClient{
			Namespace: "ml",
			JobSets: []orchestrator.JobStatus{
				{Name: "js-1", Status: "Succeeded"},
				{Name: "js-2", Status: "Running"},
			},
			Objects: map[string][]unstructured.Unstructured{"jobs": {batchObj, jsOwnedBatch}},
		}
		c := newTestClient(func(o *Client) { o.KubeClient = kc; o.Namespace = "ml" })
		all, err := c.ListJobs(orchestrator.ListOptions{})
		if err != nil || len(all) != 3 {
			t.Fatalf("ListJobs(all) = (%v, %v), want 3 items", all, err)
		}
		filtered, err := c.ListJobs(orchestrator.ListOptions{NameContains: "t3", Status: "running"})
		if err != nil || len(filtered) != 1 || filtered[0].Name != "t3-job" {
			t.Fatalf("ListJobs(filtered) = (%v, %v), want [t3-job]", filtered, err)
		}
	})

	t.Run("falls back to standalone batch Jobs when JobSet API is absent or disabled", func(t *testing.T) {
		kc := &k8stest.MockKubeClient{
			Namespace: "ml",
			Err:       apierrors.NewNotFound(JobSetGVR.GroupResource(), ""),
			Objects:   map[string][]unstructured.Unstructured{"jobs": {batchObj}},
		}
		c := newTestClient(func(o *Client) { o.KubeClient = kc; o.Namespace = "ml" })
		got, err := c.ListJobs(orchestrator.ListOptions{})
		if err != nil || len(got) != 1 || got[0].Name != "t3-job" {
			t.Fatalf("ListJobs(NoMatch fallback) = (%v, %v)", got, err)
		}

		kc.Err = errors.New("should not be called")
		c.Addons = AddonPlan{Resolved: true, JobSetEnabled: false}
		got, err = c.ListJobs(orchestrator.ListOptions{})
		if err != nil || len(got) != 1 {
			t.Fatalf("ListJobs(JobSetEnabled=false) = (%v, %v)", got, err)
		}
	})
}

func TestAwaitCompletion_DirectAndKueue(t *testing.T) {
	origSleep := directAwaitSleep
	directAwaitSleep = func(time.Duration) {}
	t.Cleanup(func() { directAwaitSleep = origSleep })

	t.Run("parseDirectAwaitTimeout and calculatePollInterval", func(t *testing.T) {
		if d, err := parseDirectAwaitTimeout(""); err != nil || d != maxDirectAwaitTimeout {
			t.Errorf("empty timeout = (%v, %v)", d, err)
		}
		if d, err := parseDirectAwaitTimeout("-1s"); err != nil || d != maxDirectAwaitTimeout {
			t.Errorf("-1s timeout = (%v, %v)", d, err)
		}
		if _, err := parseDirectAwaitTimeout("bogus"); err == nil {
			t.Errorf("expected invalid duration error")
		}
		if got := calculatePollInterval(50 * time.Millisecond); got != 100*time.Millisecond {
			t.Errorf("calculatePollInterval(50ms) = %v, want 100ms floor", got)
		}
	})

	t.Run("direct await retries transient errors and succeeds with Guidance console URL", func(t *testing.T) {
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get jobsets.jobset.x-k8s.io j1": {
				{ExitCode: 1, Stderr: "transient 503"},
				{ExitCode: 0, Stdout: "\tFalse\tmain-job\n1 1\tmain\n"},
				{ExitCode: 0, Stdout: "Completed\tFalse\tmain-job\n1 1\tmain\n"},
			},
		})
		c := newMockedTestClient(mockExec)
		c.DynClient = &k8stest.VersionTrackingDynamicClient{}
		c.Namespace = "ml"
		c.Guidance = Guidance{
			WorkloadConsoleURL: func(cluster, loc, proj, _, wl string) string {
				return "https://console.example/" + proj + "/" + loc + "/" + cluster + "/" + wl
			},
		}
		snap, restore := logging.CaptureForTesting(t)
		defer restore()
		if err := c.AwaitCompletion("j1", "c1", "us-central1", "p1", "10s", false); err != nil {
			t.Fatalf("AwaitCompletion(direct) err = %v", err)
		}
		infoOut, _ := snap()
		if !strings.Contains(infoOut, "https://console.example/p1/us-central1/c1/j1") {
			t.Errorf("expected console URL in completion log, got:\n%s", infoOut)
		}
	})

	t.Run("direct await fails fast on permanent 403/404 and reports K8s inspect hint on Failed", func(t *testing.T) {
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get jobsets.jobset.x-k8s.io j-fail": {
				{ExitCode: 0, Stdout: "Failed\tFalse\tmain-job\n1 1\tmain\n"},
			},
		})
		c := newMockedTestClient(mockExec)
		c.DynClient = &k8stest.VersionTrackingDynamicClient{}
		c.Namespace = "ml"
		c.KubeContext = "dev-ctx"
		snap, restore := logging.CaptureForTesting(t)
		defer restore()
		err := c.AwaitCompletion("j-fail", "dev-ctx", "", "", "10s", false)
		if err == nil || !strings.Contains(err.Error(), "Failed") {
			t.Fatalf("AwaitCompletion(Failed) = %v", err)
		}
		_, errOut := snap()
		if !strings.Contains(errOut, "gcluster job inspect --name j-fail --cluster dev-ctx --gke-namespace ml") {
			t.Errorf("expected K8s inspect hint, got:\n%s", errOut)
		}
	})

	t.Run("queued Kueue await waits for workload and checks final JobSet status", func(t *testing.T) {
		jsStatusJSON := `{"spec":{"suspend":false},"status":{"conditions":[{"type":"Completed","status":"True","lastTransitionTime":"2026-01-01T00:00:00Z"}]}}`
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl wait --for=condition=Finished workloads.kueue.x-k8s.io jobset-q1": {{ExitCode: 0}},
			"kubectl get jobset q1 -n ml -o json":                                      {{ExitCode: 0, Stdout: jsStatusJSON}},
		})
		c := newMockedTestClient(mockExec)
		c.DynClient = &k8stest.VersionTrackingDynamicClient{}
		c.KubeClient = &k8stest.MockKubeClient{Namespace: "ml", Workloads: []string{"jobset-q1"}}
		c.Namespace = "ml"
		if err := c.AwaitCompletion("q1", "c1", "", "", "10s", true); err != nil {
			t.Fatalf("AwaitCompletion(queued) err = %v", err)
		}
	})
}

func TestAwaitWorkloadDirect_Tier2AndTier3(t *testing.T) {
	t.Run("tier3_batch_job_completes", func(t *testing.T) {
		jobJSON := `{"metadata":{"name":"t3","labels":{"gcluster.google.com/workload":"t3"}},"spec":{"parallelism":1,"template":{"spec":{"containers":[{"name":"w"}]}}},"status":{"conditions":[{"type":"Complete","status":"True"}]}}`
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get jobsets.jobset.x-k8s.io t3 -n default": {{ExitCode: 1, Stderr: `the server doesn't have a resource type "jobsets"`}},
			"kubectl get job t3 -n default -o json":             {{ExitCode: 0, Stdout: jobJSON}},
		})
		orc := newMockedTestClient(mockExec)
		orc.Addons = AddonPlan{Resolved: true, JobSetEnabled: false, KueueEnabled: false}
		if err := orc.awaitWorkloadDirect("t3", "k8s-clus", "default", "5s", ""); err != nil {
			t.Fatalf("awaitWorkloadDirect(Complete) err = %v, want nil", err)
		}
	})

	t.Run("tier2_jobset_failed_returns_error", func(t *testing.T) {
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get jobsets.jobset.x-k8s.io t2 -n default": {{ExitCode: 0, Stdout: "Failed\t\tmain\n1 1\tw"}},
		})
		orc := newMockedTestClient(mockExec)
		orc.Addons = AddonPlan{Resolved: true, JobSetEnabled: true, KueueEnabled: false}
		err := orc.awaitWorkloadDirect("t2", "k8s-clus", "default", "5s", "")
		if err == nil || !strings.Contains(err.Error(), "job completed unsuccessfully with status: Failed") {
			t.Fatalf("awaitWorkloadDirect(Failed) err = %v, want Failed error", err)
		}
	})
}

func TestAwaitUnqueuedKueueClusterAndTypeK8sPreflight(t *testing.T) {
	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl get jobsets.jobset.x-k8s.io uq-job -n ml": {
			{ExitCode: 1, Stderr: "Unable to connect to the server: temporary network blip"},
			{ExitCode: 0, Stdout: "Completed\t\tmain\n1 1\tw"},
		},
	})
	origSleep := directAwaitSleep
	directAwaitSleep = func(time.Duration) {}
	t.Cleanup(func() { directAwaitSleep = origSleep })

	orc := newMockedTestClient(mockExec)
	orc.Namespace = "ml"
	orc.DynClient = &k8stest.MockDynamicClient{}
	orc.Addons = AddonPlan{Resolved: true, JobSetEnabled: true, KueueEnabled: true}
	if err := orc.AwaitCompletion("uq-job", "clus", "", "", "5s", false); err != nil {
		t.Fatalf("awaitJobCompletion(unqueued with transient blip) err = %v, want nil", err)
	}
	if dur, err := parseDirectAwaitTimeout("-1s"); err != nil || dur != maxDirectAwaitTimeout {
		t.Errorf("parseDirectAwaitTimeout(-1s) = (%v, %v), want (%v, nil)", dur, err, maxDirectAwaitTimeout)
	}
}

func TestAwaitTimeoutZeroAndQueuedTier3KueueAwait(t *testing.T) {
	if dur, err := parseDirectAwaitTimeout("0s"); err != nil || dur != 0 {
		t.Fatalf("parseDirectAwaitTimeout(0s) = (%v, %v), want (0, nil)", dur, err)
	}
	pendingJob := `{"metadata":{"name":"t3-zero","labels":{"gcluster.google.com/workload":"t3-zero"}},"spec":{"parallelism":1},"status":{}}`
	zeroExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl get job t3-zero -n ml -o json": {{ExitCode: 0, Stdout: pendingJob}},
		"kubectl get events -n ml":              {{ExitCode: 0, Stdout: ""}},
		"kubectl get pods -n ml":                {{ExitCode: 0, Stdout: ""}},
	})
	zeroOrc := newMockedTestClient(zeroExec)
	zeroOrc.Addons = AddonPlan{Resolved: true, JobSetEnabled: false}
	if err := zeroOrc.awaitWorkloadDirect("t3-zero", "clus", "ml", "0s", ""); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("awaitWorkloadDirect(0s pending) err = %v, want immediate timeout", err)
	}
	if got := zeroExec.CallCount["kubectl get job t3-zero -n ml -o json"]; got != 1 {
		t.Errorf("awaitWorkloadDirect(0s) poll count = %d, want 1", got)
	}

	completeJob := `{"metadata":{"name":"t3-q","labels":{"gcluster.google.com/workload":"t3-q"}},"spec":{"parallelism":1},"status":{"conditions":[{"type":"Complete","status":"True"}]}}`
	qExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl wait --for=condition=Finished workloads.kueue.x-k8s.io wl-t3-q -n ml --timeout=5s": {{ExitCode: 0}},
		"kubectl get job t3-q -n ml -o json": {{ExitCode: 0, Stdout: completeJob}},
	})
	qOrc := newMockedTestClient(qExec)
	qOrc.Namespace = "ml"
	qOrc.DynClient = &k8stest.MockDynamicClient{}
	qOrc.KubeClient = &k8stest.MockKubeClient{Namespace: "ml", Workloads: []string{"wl-t3-q"}}
	qOrc.Addons = AddonPlan{Resolved: true, JobSetEnabled: false, KueueEnabled: true}
	if err := qOrc.AwaitCompletion("t3-q", "k8s-clus", "", "", "5s", true); err != nil {
		t.Fatalf("awaitJobCompletion(queued Tier-3) err = %v, want nil", err)
	}
}

func TestAwaitDirectPermanentFailFastAndParseBatchJobInfo(t *testing.T) {
	origSleep := directAwaitSleep
	sleepCalls := 0
	directAwaitSleep = func(time.Duration) { sleepCalls++ }
	t.Cleanup(func() { directAwaitSleep = origSleep })

	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl get job forbidden-job -n ml -o json --request-timeout=10s": {{ExitCode: 1, Stderr: `Error from server (Forbidden): jobs.batch "forbidden-job" is forbidden`}},
		"kubectl get job empty-job -n ml -o json --request-timeout=10s":     {{ExitCode: 0, Stdout: ""}},
		"kubectl get job bad-json -n ml -o json --request-timeout=10s":      {{ExitCode: 0, Stdout: "{bad"}},
	})
	orc := newMockedTestClient(mockExec)
	orc.Addons = AddonPlan{Resolved: true, JobSetEnabled: false}
	if err := orc.awaitWorkloadDirect("forbidden-job", "c", "ml", "1m", ""); err == nil || !IsForbiddenError(err) {
		t.Fatalf("awaitWorkloadDirect(403) err = %v, want Forbidden", err)
	}
	if sleepCalls != 0 {
		t.Errorf("permanent 403 await error must fail fast without sleeping, got %d sleeps", sleepCalls)
	}
	if _, err := orc.getBatchJobInfo("ml", "empty-job"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("getBatchJobInfo(empty stdout) err = %v, want not found", err)
	}
	if _, err := orc.getBatchJobInfo("ml", "bad-json"); err == nil || !strings.Contains(err.Error(), "failed to parse") {
		t.Errorf("getBatchJobInfo(malformed JSON) err = %v, want parse error", err)
	}

	info := parseBatchJobInfo(batchv1.Job{
		Status: batchv1.JobStatus{
			Conditions: []batchv1.JobCondition{
				{Type: batchv1.JobComplete, Status: corev1.ConditionFalse},
				{Type: batchv1.JobFailed, Status: corev1.ConditionTrue},
				{Type: batchv1.JobSuspended, Status: corev1.ConditionTrue},
			},
		},
	})
	if info.terminalState != "Failed" || !info.suspended {
		t.Errorf("parseBatchJobInfo = %+v, want terminalState=Failed and suspended=true", info)
	}
}

func makeTestOwnedBatchJob(name, uid string) unstructured.Unstructured {
	return unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "batch/v1",
		"kind":       "Job",
		"metadata": map[string]any{
			"name":   name,
			"uid":    "job-" + uid,
			"labels": map[string]any{WorkloadLabel: name},
		},
	}}
}

func makeTestOwnedService(name, uid string) unstructured.Unstructured {
	return unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Service",
		"metadata": map[string]any{
			"name":   name,
			"uid":    "svc-" + uid,
			"labels": map[string]any{WorkloadLabel: name},
		},
	}}
}

func TestInjectTolerations(t *testing.T) {
	orc := newTestClient()

	// Sample Deployment YAML
	inputYAML := `
apiVersion: apps/v1
kind: Deployment
metadata:
  name: jobset-controller-manager
  namespace: jobset-system
spec:
  template:
    metadata:
      labels:
        foo: bar
    spec:
      containers:
      - name: manager
        image: jobset:v0.1.0
`
	// Convert to byte array
	manifestBytes := []byte(inputYAML)

	// Clean and inject
	cleanedBytes, err := orc.cleanJobSetManifests(manifestBytes)
	if err != nil {
		t.Fatalf("cleanJobSetManifests failed: %v", err)
	}

	cleanedString := string(cleanedBytes)

	// Check for tolerations
	if !strings.Contains(cleanedString, "key: nvidia.com/gpu") {
		t.Errorf("Resulting manifest should contain nvidia.com/gpu toleration.\nGot:\n%s", cleanedString)
	}
	if !strings.Contains(cleanedString, "key: components.gke.io/gke-managed-components") {
		t.Errorf("Resulting manifest should contain components.gke.io/gke-managed-components toleration.\nGot:\n%s", cleanedString)
	}
	if !strings.Contains(cleanedString, "control-plane: controller-manager") {
		t.Errorf("Resulting manifest should contain control-plane: controller-manager label.\nGot:\n%s", cleanedString)
	}
}

func TestGetJobSetStatus(t *testing.T) {
	tests := []struct {
		name          string
		stdout        string
		exitCode      int
		wantStatus    string
		expectedError string
	}{
		{
			name:       "Active Completed condition",
			stdout:     `{"status": {"conditions": [{"type": "Completed", "status": "True", "lastTransitionTime": "2026-04-12T12:00:00Z"}]}}`,
			wantStatus: "Completed",
		},
		{
			name:       "Active JobSetCompleted condition",
			stdout:     `{"status": {"conditions": [{"type": "JobSetCompleted", "status": "True", "lastTransitionTime": "2026-04-12T12:00:00Z"}]}}`,
			wantStatus: "Completed",
		},
		{
			name:       "Active JobSetFailed condition",
			stdout:     `{"status": {"conditions": [{"type": "JobSetFailed", "status": "True", "lastTransitionTime": "2026-04-12T12:00:00Z"}]}}`,
			wantStatus: "Failed",
		},
		{
			name:       "Inactive Suspended with newer timestamp does not override Completed",
			stdout:     `{"status": {"conditions": [{"type": "Completed", "status": "True", "lastTransitionTime": "2026-04-12T12:00:00Z"}, {"type": "Suspended", "status": "False", "lastTransitionTime": "2026-04-12T12:05:00Z"}]}}`,
			wantStatus: "Completed",
		},
		{
			name:       "Active Suspended condition",
			stdout:     `{"status": {"conditions": [{"type": "Suspended", "status": "True", "lastTransitionTime": "2026-04-12T12:05:00Z"}]}}`,
			wantStatus: "Suspended",
		},
		{
			name:       "No conditions, spec not suspended -> Running",
			stdout:     `{"spec": {"suspend": false}, "status": {}}`,
			wantStatus: "Running",
		},
		{
			name:       "No conditions, spec suspended -> Suspended",
			stdout:     `{"spec": {"suspend": true}, "status": {}}`,
			wantStatus: "Suspended",
		},
		{
			name:          "Kubectl execution failure",
			exitCode:      1,
			stdout:        "",
			expectedError: "failed to get final job status",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := "kubectl get jobset test-jobset -n default -o json"
			responses := map[string][]shell.CommandResult{
				cmd: {{ExitCode: tt.exitCode, Stdout: tt.stdout, Stderr: "error details"}},
			}
			orc := newMockedTestClient(k8stest.NewMockExecutor(responses))

			gotStatus, err := orc.getJobSetStatus("test-jobset", "default")
			if tt.expectedError == "" {
				if err != nil {
					t.Fatalf("getJobSetStatus unexpected error: %v", err)
				}
				if gotStatus != tt.wantStatus {
					t.Errorf("getJobSetStatus = %q, want %q", gotStatus, tt.wantStatus)
				}
			} else {
				if err == nil || !strings.Contains(err.Error(), tt.expectedError) {
					t.Errorf("getJobSetStatus error = %v, want containing %q", err, tt.expectedError)
				}
			}
		})
	}
}

func TestGetJobSetInfo(t *testing.T) {
	query := "kubectl get jobsets.jobset.x-k8s.io test-job -n default -o jsonpath=" + jobSetInfoJSONPath
	tests := []struct {
		name    string
		result  shell.CommandResult
		want    jobSetInfo
		wantErr string
	}{
		{
			name:   "standard JobSet",
			result: shell.CommandResult{ExitCode: 0, Stdout: "\t\tmain-job\n1 1\n"},
			want:   jobSetInfo{firstJob: "main-job", expectedPods: 1, queried: true},
		},
		{
			name:   "Pathways JobSet with replicas x parallelism summed",
			result: shell.CommandResult{ExitCode: 0, Stdout: "\tFalse\tpathways-head\n2 3\n1 1\n"},
			want:   jobSetInfo{firstJob: "pathways-head", expectedPods: 7, queried: true},
		},
		{
			name:   "suspended JobSet",
			result: shell.CommandResult{ExitCode: 0, Stdout: "\tTrue\tmain-job\n1 4\n"},
			want:   jobSetInfo{suspended: true, firstJob: "main-job", expectedPods: 4, queried: true},
		},
		{
			name:   "Windows line endings and Failed terminal state",
			result: shell.CommandResult{ExitCode: 0, Stdout: "Failed\tFalse\ttrainer\r\n2 3\r\n"},
			want:   jobSetInfo{terminalState: "Failed", firstJob: "trainer", expectedPods: 6, queried: true},
		},
		{
			name:   "missing replicas defaults to 1",
			result: shell.CommandResult{ExitCode: 0, Stdout: "\t\tmain-job\n 6\n"},
			want:   jobSetInfo{firstJob: "main-job", expectedPods: 6, queried: true},
		},
		{
			name:   "missing parallelism defaults to 1",
			result: shell.CommandResult{ExitCode: 0, Stdout: "\t\tmain-job\n1 \n"},
			want:   jobSetInfo{firstJob: "main-job", expectedPods: 1, queried: true},
		},
		{
			name:   "both fields missing still counts one pod",
			result: shell.CommandResult{ExitCode: 0, Stdout: "\t\tmain-job\n \n"},
			want:   jobSetInfo{firstJob: "main-job", expectedPods: 1, queried: true},
		},
		{
			name:   "leading or trailing job with both fields missing still counts one pod",
			result: shell.CommandResult{ExitCode: 0, Stdout: "\t\tmain-job\n \n1 6\n \n"},
			want:   jobSetInfo{firstJob: "main-job", expectedPods: 8, queried: true},
		},
		{
			name:   "explicit zero replicas or parallelism counts zero pods",
			result: shell.CommandResult{ExitCode: 0, Stdout: "\t\tmain-job\n0 3\n1 1\n2 0\n"},
			want:   jobSetInfo{firstJob: "main-job", expectedPods: 1, queried: true},
		},
		{
			name:   "empty output treated as unknown",
			result: shell.CommandResult{ExitCode: 0, Stdout: ""},
			want:   jobSetInfo{queried: true},
		},
		{
			name:    "NotFound error",
			result:  shell.CommandResult{ExitCode: 1, Stderr: `Error from server (NotFound): jobsets.jobset.x-k8s.io "test-job" not found`},
			wantErr: "job 'test-job' not found in namespace 'default'",
		},
		{
			name:    "Forbidden error",
			result:  shell.CommandResult{ExitCode: 1, Stderr: "Error from server (Forbidden)"},
			wantErr: "failed to read status of job 'test-job': Error from server (Forbidden)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			responses := map[string][]shell.CommandResult{
				query: {tt.result},
				"kubectl get job test-job -n default -o json": {
					{ExitCode: 1, Stderr: `Error from server (NotFound): jobs.batch "test-job" not found`},
				},
			}
			g := newMockedTestClient(k8stest.NewMockExecutor(responses))

			got, err := g.getJobSetInfo("default", "test-job")
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("getJobSetInfo() error = %v, want substring %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("getJobSetInfo() unexpected error = %v", err)
			}
			if got != tt.want {
				t.Errorf("getJobSetInfo() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestCheckJobSetWarningEvents(t *testing.T) {
	tests := []struct {
		name          string
		workloadName  string
		mockResponses map[string][]shell.CommandResult
		expected      string
	}{
		{
			name:         "warning event found",
			workloadName: "my-job",
			mockResponses: map[string][]shell.CommandResult{
				"kubectl get events -n default --field-selector=involvedObject.name=my-job,involvedObject.kind=JobSet,type=Warning --request-timeout=10s --no-headers": {
					{
						ExitCode: 0,
						Stdout:   "Warning FailedCreate jobset/my-job error creating job: Job.batch \"my-job-worker-0\" is invalid",
					},
				},
			},
			expected: "Warning FailedCreate jobset/my-job error creating job: Job.batch \"my-job-worker-0\" is invalid",
		},
		{
			name:         "no events found",
			workloadName: "my-job",
			mockResponses: map[string][]shell.CommandResult{
				"kubectl get events -n default --field-selector=involvedObject.name=my-job,involvedObject.kind=JobSet,type=Warning --request-timeout=10s --no-headers": {
					{
						ExitCode: 0,
						Stdout:   "",
					},
				},
			},
			expected: "",
		},
		{
			name:         "kubectl error (e.g. 403 forbidden)",
			workloadName: "my-job",
			mockResponses: map[string][]shell.CommandResult{
				"kubectl get events -n default --field-selector=involvedObject.name=my-job,involvedObject.kind=JobSet,type=Warning --request-timeout=10s --no-headers": {
					{
						ExitCode: 1,
						Stderr:   "Error from server (Forbidden): events is forbidden",
					},
				},
			},
			expected: "",
		},
		{
			name:         "empty workload name",
			workloadName: "",
			expected:     "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mockExec := k8stest.NewMockExecutor(tc.mockResponses)
			orc := newMockedTestClient(mockExec)

			got := orc.CheckJobSetWarningEvents("default", tc.workloadName)
			if got != tc.expected {
				t.Errorf("checkJobSetWarningEvents() = %q, want %q", got, tc.expected)
			}
		})
	}
}

func TestJobSetInfoJSONPath(t *testing.T) {
	replicatedJob := func(name string, replicas, parallelism any) map[string]any {
		spec := map[string]any{}
		if parallelism != nil {
			spec["parallelism"] = parallelism
		}
		rj := map[string]any{
			"name":     name,
			"template": map[string]any{"spec": spec},
		}
		if replicas != nil {
			rj["replicas"] = replicas
		}
		return rj
	}
	tests := []struct {
		name string
		obj  map[string]any
		want jobSetInfo
	}{
		{
			name: "suspended Pathways JobSet",
			obj: map[string]any{
				"spec": map[string]any{
					"replicatedJobs": []any{
						replicatedJob("pathways-head", 1, 1),
						replicatedJob("worker", 1, 6),
					},
				},
				"status": map[string]any{
					"conditions": []any{
						map[string]any{"type": "Suspended", "status": "True"},
					},
				},
			},
			want: jobSetInfo{suspended: true, firstJob: "pathways-head", expectedPods: 7},
		},
		{
			name: "Completed JobSet with missing replicas and parallelism defaults",
			obj: map[string]any{
				"spec": map[string]any{
					"replicatedJobs": []any{
						replicatedJob("main-job", nil, nil),
					},
				},
				"status": map[string]any{
					"terminalState": "Completed",
					"conditions": []any{
						map[string]any{"type": "Suspended", "status": "False"},
						map[string]any{"type": "Completed", "status": "True"},
					},
				},
			},
			want: jobSetInfo{terminalState: "Completed", firstJob: "main-job", expectedPods: 1},
		},
		{
			name: "JobSet with no status yet",
			obj: map[string]any{
				"spec": map[string]any{
					"replicatedJobs": []any{
						replicatedJob("trainer", 2, 4),
					},
				},
			},
			want: jobSetInfo{firstJob: "trainer", expectedPods: 8},
		},
		{
			name: "heterogeneous replicatedJobs count init and app container streams",
			obj: map[string]any{
				"spec": map[string]any{
					"replicatedJobs": []any{
						map[string]any{
							"name":     "pathways-head",
							"replicas": 1,
							"template": map[string]any{"spec": map[string]any{
								"parallelism": 1,
								"template": map[string]any{"spec": map[string]any{
									"containers": []any{map[string]any{"name": "proxy"}, map[string]any{"name": "rm"}},
								}},
							}},
						},
						map[string]any{
							"name":     "worker",
							"replicas": 2,
							"template": map[string]any{"spec": map[string]any{
								"parallelism": 4,
								"template": map[string]any{"spec": map[string]any{
									"initContainers": []any{map[string]any{"name": "sidecar"}},
									"containers":     []any{map[string]any{"name": "worker"}, map[string]any{"name": "metrics"}},
								}},
							}},
						},
					},
				},
			},
			want: jobSetInfo{firstJob: "pathways-head", expectedPods: 9, expectedStreams: 26},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			jp := jsonpath.New("jobset").AllowMissingKeys(true)
			if err := jp.Parse(jobSetInfoJSONPath); err != nil {
				t.Fatalf("jobSetInfoJSONPath failed to parse: %v", err)
			}
			var buf strings.Builder
			if err := jp.Execute(&buf, tt.obj); err != nil {
				t.Fatalf("jsonpath Execute() error = %v", err)
			}
			if got := parseJobSetInfo(buf.String()); got != tt.want {
				t.Errorf("parseJobSetInfo(%q) = %+v, want %+v", buf.String(), got, tt.want)
			}
		})
	}
}

func TestCheckJobSetWarningEvents_IncludesPodSchedulingEvents(t *testing.T) {
	const jobSetEventsCmd = "kubectl get events -n default --field-selector=involvedObject.name=pw-job,involvedObject.kind=JobSet,type=Warning --request-timeout=10s --no-headers"
	const jobPodsCmd = "kubectl get pods -n default -l jobset.sigs.k8s.io/jobset-name=pw-job -o name"
	const podEventsCmd = "kubectl get events -n default --field-selector=involvedObject.kind=Pod --request-timeout=10s --no-headers"

	podEventsOutput := strings.Join([]string{
		"2m          Normal    Scheduled           pod/pw-job-worker-0-0-abc   Successfully assigned default/pw-job-worker-0-0-abc to node-1",
		"70s         Normal    Pulled              pod/pw-job-worker-0-0-abc   Pulled container image with no Warning reported",
		"90s         Warning   FailedScheduling    pod/pw-job-pathways-head-0-0-xyz   0/5 nodes are available: 5 Insufficient cpu.",
		"85s         Normal    NotTriggerScaleUp   pod/pw-job-pathways-head-0-0-xyz   pod didn't trigger scale-up: 1 max node group size reached",
		"80s         Warning   FailedScheduling    pod/other-pw-job-0-0-def   0/5 nodes are available",
		"75s         Warning   FailedScheduling    pod/pw-job-2-worker-0-0-abc   0/5 nodes are available",
	}, "\n")

	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		jobSetEventsCmd: {{ExitCode: 0, Stdout: ""}},
		jobPodsCmd:      {{ExitCode: 0, Stdout: "pod/pw-job-worker-0-0-abc\npod/pw-job-pathways-head-0-0-xyz\n"}},
		podEventsCmd:    {{ExitCode: 0, Stdout: podEventsOutput}},
	})
	orc := newMockedTestClient(mockExec)

	got := orc.CheckJobSetWarningEvents("default", "pw-job")
	if !strings.Contains(got, "FailedScheduling") || !strings.Contains(got, "pw-job-pathways-head-0-0-xyz") {
		t.Errorf("expected FailedScheduling event for pw-job head pod, got:\n%s", got)
	}
	if !strings.Contains(got, "NotTriggerScaleUp") {
		t.Errorf("expected NotTriggerScaleUp event for pw-job head pod, got:\n%s", got)
	}
	if strings.Contains(got, "Successfully assigned") {
		t.Errorf("did not expect Normal Scheduled event in warning output, got:\n%s", got)
	}
	if strings.Contains(got, "Pulled container image") {
		t.Errorf("did not expect Normal event mentioning 'Warning' in message, got:\n%s", got)
	}
	if strings.Contains(got, "other-pw-job") {
		t.Errorf("did not expect events from unrelated job with matching suffix, got:\n%s", got)
	}
	if strings.Contains(got, "pw-job-2") {
		t.Errorf("did not expect events from unrelated job with matching prefix, got:\n%s", got)
	}
}

func TestGetJobStatus_FallbackAnd403Propagation(t *testing.T) {
	t.Parallel()
	t.Run("NoMatch_falls_back_to_owned_batch_job", func(t *testing.T) {
		jobSetListHits := 0
		dyn := &k8stest.VersionTrackingDynamicClient{
			ListByGVR: func(gvr schema.GroupVersionResource, _ string, _ metav1.ListOptions) (*unstructured.UnstructuredList, error) {
				if gvr == JobSetGVR {
					jobSetListHits++
					return nil, apierrors.NewNotFound(gvr.GroupResource(), "jobsets")
				}
				return &unstructured.UnstructuredList{}, nil
			},
			GetByGVR: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
				if gvr == JobGVR && ns == "ml-ns" && name == "tier3-job" {
					return &unstructured.Unstructured{Object: map[string]interface{}{
						"metadata": map[string]interface{}{"name": name, "namespace": ns, "uid": "u1", "labels": map[string]interface{}{WorkloadLabel: name}},
						"status":   map[string]interface{}{"conditions": []interface{}{map[string]interface{}{"type": "Complete", "status": "True"}}},
					}}, nil
				}
				return nil, apierrors.NewNotFound(gvr.GroupResource(), name)
			},
		}
		orc := newTestClient(func(o *Client) {
			o.Namespace = "ml-ns"
			o.DynClient = dyn
			o.Addons = AddonPlan{Resolved: true, JobSetEnabled: true, KueueEnabled: false}
		})
		status, err := orc.GetJobStatus("tier3-job", false)
		if err != nil || status != "Succeeded" || jobSetListHits != 1 {
			t.Fatalf("getJobStatus(NoMatch fallback) = (%q, %v, hits=%d), want (\"Succeeded\", nil, 1)", status, err, jobSetListHits)
		}
	})

	t.Run("403_on_jobset_propagates_without_fallback", func(t *testing.T) {
		dyn := &k8stest.VersionTrackingDynamicClient{
			GetByGVR: func(gvr schema.GroupVersionResource, _, _ string) (*unstructured.Unstructured, error) {
				return nil, apierrors.NewForbidden(gvr.GroupResource(), "tier3-job", errors.New("denied"))
			},
			ListByGVR: func(gvr schema.GroupVersionResource, _ string, _ metav1.ListOptions) (*unstructured.UnstructuredList, error) {
				return nil, apierrors.NewForbidden(gvr.GroupResource(), "jobsets", errors.New("denied"))
			},
		}
		orc := newTestClient(func(o *Client) {
			o.Namespace = "ml-ns"
			o.DynClient = dyn
		})
		if _, err := orc.GetJobStatus("tier3-job", false); !apierrors.IsForbidden(err) {
			t.Fatalf("getJobStatus(403) err = %v, want Forbidden", err)
		}
	})
}

func TestParseBatchJobStatus_DefaultSuspendFalseAndPartialIndexed(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		obj  map[string]interface{}
		want string
	}{
		{
			name: "api_defaulted_suspend_false_no_pods_is_pending",
			obj: map[string]interface{}{
				"spec":   map[string]interface{}{"suspend": false, "completions": int64(2)},
				"status": map[string]interface{}{},
			},
			want: "Pending",
		},
		{
			name: "partial_indexed_completion_stays_running",
			obj: map[string]interface{}{
				"spec":   map[string]interface{}{"suspend": false, "completions": int64(4)},
				"status": map[string]interface{}{"succeeded": int64(1)},
			},
			want: "Running",
		},
		{
			name: "all_indexed_completions_succeeded",
			obj: map[string]interface{}{
				"spec":   map[string]interface{}{"suspend": false, "completions": int64(4)},
				"status": map[string]interface{}{"succeeded": int64(4)},
			},
			want: "Succeeded",
		},
		{
			name: "partial_indexed_with_failed_reports_failed",
			obj: map[string]interface{}{
				"spec":   map[string]interface{}{"suspend": false, "completions": int64(2)},
				"status": map[string]interface{}{"succeeded": int64(1), "failed": int64(1)},
			},
			want: "Failed",
		},
		{
			name: "retried_full_completions_with_prior_failure_reports_succeeded",
			obj: map[string]interface{}{
				"spec":   map[string]interface{}{"suspend": false, "completions": int64(2)},
				"status": map[string]interface{}{"succeeded": int64(2), "failed": int64(1)},
			},
			want: "Succeeded",
		},
		{
			name: "suspended_condition_does_not_overwrite_terminal_condition",
			obj: map[string]interface{}{
				"status": map[string]interface{}{
					"conditions": []interface{}{
						map[string]interface{}{"type": "Complete", "status": "True"},
						map[string]interface{}{"type": "Suspended", "status": "True"},
					},
				},
			},
			want: "Succeeded",
		},
		{
			name: "suspended_spec_reports_suspended",
			obj: map[string]interface{}{
				"spec":   map[string]interface{}{"suspend": true},
				"status": map[string]interface{}{},
			},
			want: "Suspended",
		},
	}
	for _, tc := range cases {
		got, _ := parseBatchJobStatus(tc.obj)
		if got != tc.want {
			t.Errorf("%s: parseBatchJobStatus() = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestAttachBatchJobServiceOwnerRef_PatchesAndWarnsWithValidCancelCmd(t *testing.T) {
	var patched []byte
	var patchErr error
	dyn := &k8stest.VersionTrackingDynamicClient{
		GetByGVR: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
			metaMap := map[string]interface{}{
				"name": name, "namespace": ns, "uid": "job-uid-123",
				"labels": map[string]interface{}{WorkloadLabel: name},
			}
			if gvr == JobGVR || gvr == ServiceGVR {
				return &unstructured.Unstructured{Object: map[string]interface{}{"metadata": metaMap}}, nil
			}
			return nil, apierrors.NewNotFound(gvr.GroupResource(), name)
		},
		PatchByGVR: func(gvr schema.GroupVersionResource, _, _ string, pt types.PatchType, data []byte) (*unstructured.Unstructured, error) {
			if patchErr != nil {
				return nil, patchErr
			}
			if gvr == ServiceGVR && pt == types.JSONPatchType {
				patched = data
			}
			return &unstructured.Unstructured{}, nil
		},
	}
	orc := newTestClient(func(o *Client) {
		o.Namespace = "ml"
	})
	orc.SetDynamicClient(dyn)
	orc.AttachBatchJobServiceOwnerRefWithTarget("t3-job", "", "", "")
	patchStr := string(patched)
	if !strings.Contains(patchStr, `"uid":"job-uid-123"`) || !strings.Contains(patchStr, `"controller":true`) || strings.Contains(patchStr, "blockOwnerDeletion") {
		t.Fatalf("unexpected Service ownerRef patch: %s", patchStr)
	}

	// Patch failure warning must suggest positional `gcluster job cancel t3-job` (not `--name`).
	patchErr = errors.New("403 forbidden")
	snap, restore := logging.CaptureForTesting(t)
	defer restore()
	orc.AttachBatchJobServiceOwnerRefWithTarget("t3-job", "", "", "")
	_, errLogs := snap()
	if !strings.Contains(errLogs, "gcluster job cancel t3-job") || strings.Contains(errLogs, "cancel --name") {
		t.Errorf("ownerRef patch warning has invalid cancel syntax:\n%s", errLogs)
	}
}

func TestOrphanedTier3ServiceConflictAndBatchJobWorkloadLookup(t *testing.T) {
	t.Run("jobset_submit_flags_owned_orphaned_tier3_service_and_surfaces_unexpected_err", func(t *testing.T) {
		var jobGets, svcGets int
		dyn := &k8stest.VersionTrackingDynamicClient{
			GetByGVR: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
				if gvr == JobGVR {
					jobGets++
				}
				if gvr == ServiceGVR {
					svcGets++
					if name == "orphan-svc" {
						return &unstructured.Unstructured{Object: map[string]interface{}{
							"metadata": map[string]interface{}{"name": name, "namespace": ns, "labels": map[string]interface{}{WorkloadLabel: name}},
						}}, nil
					}
					if name == "err-svc" {
						return nil, errors.New("apiserver timeout")
					}
				}
				return nil, apierrors.NewNotFound(gvr.GroupResource(), name)
			},
		}
		orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
		orc.Namespace = "ml"
		orc.SetDynamicClient(dyn)
		st, err := orc.GetJobStatus("orphan-svc", false)
		if err != nil || st != OrphanedTier3ServiceStatus {
			t.Fatalf("GetJobStatus(orphaned Tier-3 Service) = (%q, %v), want (%q, nil)", st, err, OrphanedTier3ServiceStatus)
		}
		if jobGets != 1 || svcGets != 1 {
			t.Errorf("expected at most 1 query per GVR, got jobGets=%d svcGets=%d", jobGets, svcGets)
		}
		if _, err := orc.GetJobStatus("err-svc", false); err == nil || !strings.Contains(err.Error(), "apiserver timeout") {
			t.Fatalf("getJobStatus(unexpected Service error) err = %v, want apiserver timeout", err)
		}
	})
}

func TestBuildOwnerRefJSONPatchAndRollbackGuards(t *testing.T) {
	t.Run("json_patch_preserves_existing_non_controller_owner_and_skips_conflicts", func(t *testing.T) {
		isCtrl := true
		patch, conflict := buildOwnerRefJSONPatch([]metav1.OwnerReference{{UID: "webhook-uid", Kind: "ConfigMap"}}, "t3-job", "job-uid")
		if conflict != "" || !strings.Contains(string(patch), `"/metadata/ownerReferences/-"`) {
			t.Fatalf("expected JSONPatch append to /metadata/ownerReferences/-, got (%s, %q)", string(patch), conflict)
		}
		if p, c := buildOwnerRefJSONPatch([]metav1.OwnerReference{{UID: "job-uid"}}, "t3-job", "job-uid"); len(p) != 0 || c != "" {
			t.Errorf("expected quiet no-op when jobUID is already present, got (%s, %q)", string(p), c)
		}
		if p, c := buildOwnerRefJSONPatch([]metav1.OwnerReference{{Kind: "Job", Name: "old-job", UID: "other-ctrl", Controller: &isCtrl}}, "t3-job", "job-uid"); len(p) != 0 || !strings.Contains(c, "old-job") {
			t.Errorf("expected conflict owner when another controller ownerRef already exists, got (%s, %q)", string(p), c)
		}
	})

	t.Run("rollback_skips_silently_when_job_exists_and_warns_on_403", func(t *testing.T) {
		mockLive := &k8stest.MockKubeClient{
			Namespace: "ml",
			Objects: map[string][]unstructured.Unstructured{
				"jobs":     {makeTestOwnedBatchJob("live-job", "1")},
				"services": {makeTestOwnedService("live-job", "1")},
			},
		}
		orcLive := newTestClient(func(o *Client) {
			o.Namespace = "ml"
			o.KubeClient = mockLive
		})
		snapLive, restoreLive := logging.CaptureForTesting(t)
		orcLive.RollbackPartialBatchJobService("live-job", "c", "l", "p")
		_, warnLive := snapLive()
		restoreLive()
		if len(mockLive.Deleted["services"]) != 0 || warnLive != "" {
			t.Errorf("live job rollback must not delete or warn: deleted=%v warn=%q", mockLive.Deleted, warnLive)
		}

		mockForb := &k8stest.MockKubeClient{
			Namespace: "ml",
			GetErr:    apierrors.NewForbidden(JobGVR.GroupResource(), "forb-job", errors.New("denied")),
			Objects:   map[string][]unstructured.Unstructured{"services": {makeTestOwnedService("forb-job", "1")}},
		}
		orcForb := newTestClient(func(o *Client) {
			o.Namespace = "ml"
			o.KubeClient = mockForb
		})
		snapForb, restoreForb := logging.CaptureForTesting(t)
		orcForb.RollbackPartialBatchJobService("forb-job", "c", "l", "p")
		_, warnForb := snapForb()
		restoreForb()
		if len(mockForb.Deleted["services"]) != 0 || !strings.Contains(warnForb, "gcluster job cancel forb-job") {
			t.Errorf("403 rollback must preserve service and warn with cancel hint: deleted=%v warn=%q", mockForb.Deleted, warnForb)
		}
	})
}

func TestAttachOwnerRefConflictWarnsAndBatchList403IsInfo(t *testing.T) {
	dyn := &k8stest.VersionTrackingDynamicClient{
		GetByGVR: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
			if gvr == JobGVR {
				return &unstructured.Unstructured{Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": name, "namespace": ns, "uid": "new-job-uid", "labels": map[string]interface{}{WorkloadLabel: name}},
				}}, nil
			}
			return &unstructured.Unstructured{Object: map[string]interface{}{
				"metadata": map[string]interface{}{
					"name": name, "namespace": ns, "uid": "svc-uid",
					"labels": map[string]interface{}{WorkloadLabel: name},
					"ownerReferences": []interface{}{
						map[string]interface{}{"kind": "Job", "name": "stale-job", "uid": "old-uid", "controller": true},
					},
				},
			}}, nil
		},
	}
	orc := newTestClient(func(o *Client) {
		o.Namespace = "ml"
	})
	orc.SetDynamicClient(dyn)
	snap, restore := logging.CaptureForTesting(t)
	orc.AttachBatchJobServiceOwnerRefWithTarget("t3-job", "", "", "")
	_, warnLogs := snap()
	restore()
	if !strings.Contains(warnLogs, "already controlled by Job/stale-job") || !strings.Contains(warnLogs, "gcluster job cancel t3-job") {
		t.Errorf("expected conflicting controller warning with cancel hint, got:\n%s", warnLogs)
	}

	listMock := &k8stest.MockKubeClient{
		Namespace: "ml",
		ListErrs:  map[string]error{"jobs": apierrors.NewForbidden(JobGVR.GroupResource(), "", errors.New("denied"))},
	}
	listOrc := newTestClient(func(o *Client) {
		o.KubeClient = listMock
	})
	snapList, restoreList := logging.CaptureForTesting(t)
	_, err := listOrc.listWorkloadsWithFallback("ml")
	_, listWarn := snapList()
	restoreList()
	if err != nil {
		t.Fatalf("listWorkloadsWithFallback(403 jobs) err = %v, want nil", err)
	}
	if listWarn != "" {
		t.Errorf("403 on secondary batch/v1 Job list should log Info, not Warn; got:\n%s", listWarn)
	}
}

func TestLookupJobSetConflict_GKEForbiddenFallbackAndNoKindMatch(t *testing.T) {
	t.Run("gke_cluster_list_403_falls_back_to_namespaced_get", func(t *testing.T) {
		dyn := &k8stest.VersionTrackingDynamicClient{
			ListByGVR: func(gvr schema.GroupVersionResource, _ string, _ metav1.ListOptions) (*unstructured.UnstructuredList, error) {
				if gvr == JobSetGVR {
					return nil, apierrors.NewForbidden(JobSetGVR.GroupResource(), "", errors.New("cluster list denied"))
				}
				return &unstructured.UnstructuredList{}, nil
			},
			GetByGVR: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
				if gvr == JobSetGVR && ns == "ml" && name == "gke-js" {
					return &unstructured.Unstructured{Object: map[string]interface{}{
						"metadata": map[string]interface{}{"name": name, "namespace": ns, "uid": "js-1"},
						"spec":     map[string]interface{}{"suspend": false},
					}}, nil
				}
				return nil, apierrors.NewNotFound(gvr.GroupResource(), name)
			},
		}
		orc := newTestClient(func(o *Client) {
			o.Namespace = "ml"
			o.DynClient = dyn
		})
		status, err := orc.GetJobStatus("gke-js", false)
		if err != nil || status != "Pending" {
			t.Fatalf("getJobStatus(GKE 403 list -> namespaced get) = (%q, %v), want (Pending, nil)", status, err)
		}
	})

	t.Run("gke_no_kind_match_triggers_strict_tier3_collision_check", func(t *testing.T) {
		noKindErr := &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "jobset.x-k8s.io", Kind: "JobSet"}}
		dyn := &k8stest.VersionTrackingDynamicClient{
			ListByGVR: func(gvr schema.GroupVersionResource, _ string, _ metav1.ListOptions) (*unstructured.UnstructuredList, error) {
				if gvr == JobSetGVR {
					return nil, noKindErr
				}
				return &unstructured.UnstructuredList{}, nil
			},
			GetByGVR: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
				if gvr == JobGVR && ns == "ml" && name == "collide" {
					return &unstructured.Unstructured{Object: map[string]interface{}{
						"metadata": map[string]interface{}{"name": name, "namespace": ns, "labels": map[string]interface{}{"app": "other"}},
					}}, nil
				}
				return nil, apierrors.NewNotFound(gvr.GroupResource(), name)
			},
		}
		orc := newTestClient(func(o *Client) {
			o.Namespace = "ml"
			o.DynClient = dyn
		})
		if _, err := orc.GetJobStatus("collide", false); err == nil || !strings.Contains(err.Error(), "not managed by gcluster") {
			t.Fatalf("getJobStatus(NoKindMatch + unowned batch Job) err = %v, want collision error", err)
		}
	})
}

func TestAttachOwnerRef_SkipsJobSetOwnerRefService(t *testing.T) {
	patchCalls := 0
	dyn := &k8stest.VersionTrackingDynamicClient{
		GetByGVR: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
			if gvr == JobGVR {
				return &unstructured.Unstructured{Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": name, "namespace": ns, "uid": "job-uid", "labels": map[string]interface{}{WorkloadLabel: name}},
				}}, nil
			}
			return &unstructured.Unstructured{Object: map[string]interface{}{
				"metadata": map[string]interface{}{
					"name": name, "namespace": ns, "uid": "svc-uid",
					"labels": map[string]interface{}{WorkloadLabel: name},
					"ownerReferences": []interface{}{
						map[string]interface{}{"apiVersion": "jobset.x-k8s.io/v1alpha2", "kind": "JobSet", "name": name, "uid": "js-uid"},
					},
				},
			}}, nil
		},
		PatchByGVR: func(schema.GroupVersionResource, string, string, types.PatchType, []byte) (*unstructured.Unstructured, error) {
			patchCalls++
			return &unstructured.Unstructured{}, nil
		},
	}
	orc := newTestClient(func(o *Client) {
		o.Namespace = "ml"
	})
	orc.SetDynamicClient(dyn)
	orc.AttachBatchJobServiceOwnerRefWithTarget("t3-job", "", "", "")
	if patchCalls != 0 {
		t.Errorf("expected 0 Patch calls on JobSet-ownerRef Service, got %d", patchCalls)
	}
}

func TestStrictTier3ConflictAgainstJobSetOwnedObjects(t *testing.T) {
	dyn := &k8stest.VersionTrackingDynamicClient{
		GetByGVR: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
			if gvr == JobGVR && name == "train-main-0" {
				return &unstructured.Unstructured{Object: map[string]interface{}{
					"metadata": map[string]interface{}{
						"name": name, "namespace": ns,
						"labels": map[string]interface{}{"jobset.sigs.k8s.io/jobset-name": "train"},
					},
				}}, nil
			}
			if gvr == ServiceGVR && name == "train-svc" {
				return &unstructured.Unstructured{Object: map[string]interface{}{
					"metadata": map[string]interface{}{
						"name": name, "namespace": ns,
						"labels": map[string]interface{}{"jobset.sigs.k8s.io/jobset-name": "train"},
					},
				}}, nil
			}
			return nil, apierrors.NewNotFound(gvr.GroupResource(), name)
		},
	}
	orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
	orc.Namespace = "ml"
	orc.Addons = AddonPlan{Resolved: true, JobSetEnabled: false}
	orc.SetDynamicClient(dyn)
	if _, err := orc.GetJobStatus("train-main-0", true); err == nil || !strings.Contains(err.Error(), "not managed by gcluster") {
		t.Errorf("strict Tier-3 must reject colliding JobSet-owned child Job, got %v", err)
	}
	if _, err := orc.GetJobStatus("train-svc", true); err == nil || !strings.Contains(err.Error(), "Kubernetes Service named") {
		t.Errorf("strict Tier-3 must reject colliding JobSet-owned Service, got %v", err)
	}
}

func TestNamespacedMissingCRD404TriggersStrictBatchJobCheck(t *testing.T) {
	dyn := &k8stest.VersionTrackingDynamicClient{
		GetByGVR: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
			if gvr == JobSetGVR {
				return nil, &apierrors.StatusError{ErrStatus: metav1.Status{
					Status:  metav1.StatusFailure,
					Reason:  metav1.StatusReasonNotFound,
					Message: "the server could not find the requested resource (get jobsets.jobset.x-k8s.io taken)",
				}}
			}
			if gvr == JobGVR && name == "taken" {
				return &unstructured.Unstructured{Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": name, "namespace": ns},
				}}, nil
			}
			return nil, apierrors.NewNotFound(gvr.GroupResource(), name)
		},
	}
	orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
	orc.Namespace = "ml"
	orc.SetDynamicClient(dyn)
	if _, err := orc.GetJobStatus("taken", true); err == nil || !strings.Contains(err.Error(), "not managed by gcluster") {
		t.Errorf("namespaced missing-CRD 404 must run strict batch Job conflict check, got %v", err)
	}
}

func TestPodAggregatedStatusAndCrossNamespaceConflict(t *testing.T) {
	dyn := &k8stest.VersionTrackingDynamicClient{
		ListByGVR: func(gvr schema.GroupVersionResource, _ string, _ metav1.ListOptions) (*unstructured.UnstructuredList, error) {
			if gvr == PodGVR {
				return &unstructured.UnstructuredList{Items: []unstructured.Unstructured{
					{Object: map[string]any{"status": map[string]any{"phase": "Running"}}},
				}}, nil
			}
			if gvr == JobSetGVR {
				return &unstructured.UnstructuredList{Items: []unstructured.Unstructured{
					{Object: map[string]any{"metadata": map[string]any{"name": "other-js", "namespace": "other-ns"}, "spec": map[string]any{"suspend": true}}},
				}}, nil
			}
			return &unstructured.UnstructuredList{}, nil
		},
	}
	c := newTestClient(func(o *Client) { o.DynClient = dyn; o.Namespace = "ml" })
	if st, err := getPodAggregatedStatus(dyn, "ml", "j1"); err != nil || st != "Running" {
		t.Errorf("getPodAggregatedStatus() = (%q, %v), want (Running, nil)", st, err)
	}
	if st, err := c.GetJobStatus("other-js", false); err != nil || st != "Suspended" {
		t.Errorf("GetJobStatus(cross-ns) = (%q, %v), want (Suspended, nil)", st, err)
	}
}

func mustMarshalEventList(t *testing.T, events ...corev1.Event) string {
	t.Helper()
	b, err := json.Marshal(corev1.EventList{Items: events})
	if err != nil {
		t.Fatalf("marshal EventList: %v", err)
	}
	return string(b)
}

func TestResolveLogsSelector_MainOnlyTargetsMainReplicatedJob(t *testing.T) {
	trueVal := true
	pod := func(jobSet, replicatedJob, completionIndex string) labels.Set {
		return labels.Set{
			"jobset.sigs.k8s.io/jobset-name":           jobSet,
			"jobset.sigs.k8s.io/replicatedjob-name":    replicatedJob,
			"jobset.sigs.k8s.io/job-index":             "0",
			"batch.kubernetes.io/job-completion-index": completionIndex,
		}
	}

	tests := []struct {
		name        string
		firstJob    string
		wantMatch   []labels.Set
		wantNoMatch []labels.Set
	}{
		{
			name:        "Pathways JobSet: pathways-head matched, workers excluded",
			firstJob:    "pathways-head",
			wantMatch:   []labels.Set{pod("pw-job", "pathways-head", "0")},
			wantNoMatch: []labels.Set{pod("pw-job", "worker", "0"), pod("pw-job", "pathways-head", "1"), pod("other-job", "pathways-head", "0")},
		},
		{
			name:        "custom template with a renamed first replicated job",
			firstJob:    "trainer",
			wantMatch:   []labels.Set{pod("pw-job", "trainer", "0")},
			wantNoMatch: []labels.Set{pod("pw-job", "evaluator", "0"), pod("pw-job", "main-job", "0")},
		},
		{
			name:        "unreadable JobSet falls back to rank-0 of every replicated job",
			firstJob:    "",
			wantMatch:   []labels.Set{pod("pw-job", "pathways-head", "0"), pod("pw-job", "worker", "0")},
			wantNoMatch: []labels.Set{pod("pw-job", "worker", "1"), pod("other-job", "worker", "0")},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			selector, mainOnly := resolveLogsSelectorForWorkload("pw-job", &trueVal, 1, tt.firstJob, false)
			if !mainOnly {
				t.Fatalf("resolveLogsSelector() mainOnly = false, want true")
			}
			sel, err := labels.Parse(selector)
			if err != nil {
				t.Fatalf("selector %q is not a valid label selector: %v", selector, err)
			}
			for _, p := range tt.wantMatch {
				if !sel.Matches(p) {
					t.Errorf("selector %q must match pod %v", selector, p)
				}
			}
			for _, p := range tt.wantNoMatch {
				if sel.Matches(p) {
					t.Errorf("selector %q must not match pod %v", selector, p)
				}
			}
		})
	}
}

func TestFetchLogsWithRetry(t *testing.T) {
	oldInterval := LogsRetryInterval
	LogsRetryInterval = time.Millisecond
	defer func() { LogsRetryInterval = oldInterval }()

	const logsCmd = "kubectl logs -n default -l jobset.sigs.k8s.io/jobset-name=test-job --max-log-requests=10 --tail=-1"
	const eventsCmd = "kubectl get events -n default --field-selector=involvedObject.name=test-job,involvedObject.kind=JobSet,type=Warning"
	waiting := shell.CommandResult{ExitCode: 1, Stderr: `container "workload-container" in pod "test-job-main-job-0-0" is waiting to start: ContainerCreating`}
	success := shell.CommandResult{ExitCode: 0, Stdout: "Successful Job Output Log"}
	timedOut := make([]shell.CommandResult, 12)
	for i := range timedOut {
		timedOut[i] = waiting
	}

	tests := []struct {
		name       string
		logs       []shell.CommandResult
		events     []shell.CommandResult
		wantStdout string
		wantCalls  int
		wantErr    []string
	}{
		{
			name:       "waits while containers are starting",
			logs:       []shell.CommandResult{waiting, success},
			wantStdout: "Successful Job Output Log",
			wantCalls:  2,
		},
		{
			name:       "waits while containers are starting, with Windows line endings",
			logs:       []shell.CommandResult{{ExitCode: 1, Stderr: waiting.Stderr + "\r\n"}, success},
			wantStdout: "Successful Job Output Log",
			wantCalls:  2,
		},
		{
			name:      "returns at once when no pod matches (kubectl exits 0)",
			logs:      []shell.CommandResult{{ExitCode: 0, Stderr: "No resources found in default namespace."}},
			wantCalls: 1,
		},
		{
			name:      "returns empty output from running pods without waiting",
			logs:      []shell.CommandResult{{ExitCode: 0}},
			wantCalls: 1,
		},
		{
			name:      "fails fast on other errors",
			logs:      []shell.CommandResult{{ExitCode: 1, Stderr: "Error from server (Forbidden)"}},
			wantCalls: 1,
			wantErr:   []string{"failed to get logs", "Forbidden"},
		},
		{
			name:      "times out after 12 attempts and reports JobSet warning events",
			logs:      timedOut,
			events:    []shell.CommandResult{{ExitCode: 0, Stdout: "Warning FailedCreate jobset/test-job quota exceeded"}},
			wantCalls: 12,
			wantErr:   []string{"timed out waiting for job to start", "quota exceeded", "is waiting to start"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			responses := map[string][]shell.CommandResult{logsCmd: tt.logs}
			if tt.events != nil {
				responses[eventsCmd] = tt.events
			}
			mockExec := k8stest.NewMockExecutor(responses)
			g := newMockedTestClient(mockExec)

			res, err := g.fetchLogsWithRetryForWorkload("default", "test-job", "jobset.sigs.k8s.io/jobset-name=test-job", false, 0, -1, false)
			if len(tt.wantErr) == 0 && err != nil {
				t.Fatalf("fetchLogsWithRetry() error = %v", err)
			}
			for _, want := range tt.wantErr {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("fetchLogsWithRetry() error = %v, want it to contain %q", err, want)
				}
			}
			if res.Stdout != tt.wantStdout {
				t.Errorf("fetchLogsWithRetry() stdout = %q, want %q", res.Stdout, tt.wantStdout)
			}
			if got := mockExec.CallCount[logsCmd]; got != tt.wantCalls {
				t.Errorf("kubectl logs called %d times, want %d", got, tt.wantCalls)
			}
		})
	}
}

func TestGetJobPodStreams(t *testing.T) {
	query := "kubectl get pods -n default -l jobset.sigs.k8s.io/jobset-name=test-job -o jsonpath=" + podContainersJSONPath
	tests := []struct {
		name        string
		result      shell.CommandResult
		wantPods    int
		wantStreams int
		wantErr     bool
	}{
		{name: "one container per pod", result: shell.CommandResult{Stdout: " main \n main \n"}, wantPods: 2, wantStreams: 2},
		{name: "init and sidecar containers", result: shell.CommandResult{Stdout: "init-a main sidecar\n main \n"}, wantPods: 2, wantStreams: 4},
		{name: "Windows line endings", result: shell.CommandResult{Stdout: " main \r\n main sidecar \r\n"}, wantPods: 2, wantStreams: 3},
		{name: "blank lines are ignored", result: shell.CommandResult{Stdout: " main \n   \n main \n"}, wantPods: 2, wantStreams: 2},
		{name: "no pods (kubectl exits 0)", result: shell.CommandResult{Stdout: ""}, wantPods: 0, wantStreams: 0},
		{name: "query fails", result: shell.CommandResult{ExitCode: 1, Stderr: "Error from server (Forbidden)"}, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := newMockedTestClient(k8stest.NewMockExecutor(map[string][]shell.CommandResult{query: {tt.result}}))

			gotPods, gotStreams, err := g.getJobPodStreams("default", "jobset.sigs.k8s.io/jobset-name=test-job")
			if (err != nil) != tt.wantErr {
				t.Fatalf("getJobPodStreams() error = %v, wantErr %v", err, tt.wantErr)
			}
			if gotPods != tt.wantPods || gotStreams != tt.wantStreams {
				t.Errorf("getJobPodStreams() = (%d, %d), want (%d, %d)", gotPods, gotStreams, tt.wantPods, tt.wantStreams)
			}
		})
	}
}

func TestWaitForJobPods(t *testing.T) {
	oldInterval := LogsRetryInterval
	LogsRetryInterval = time.Millisecond
	defer func() { LogsRetryInterval = oldInterval }()

	podsQuery := "kubectl get pods -n default -l jobset.sigs.k8s.io/jobset-name=test-job -o jsonpath=" + podContainersJSONPath
	stateQuery := "kubectl get jobsets.jobset.x-k8s.io test-job -n default -o jsonpath=" + jobSetInfoJSONPath
	eventsQuery := "kubectl get events -n default --field-selector=involvedObject.name=test-job,involvedObject.kind=JobSet,type=Warning"
	noPods := shell.CommandResult{ExitCode: 0, Stdout: ""}
	activeState := shell.CommandResult{ExitCode: 0, Stdout: "\tFalse\tmain-job\n1 1\n"}
	suspendedState := shell.CommandResult{ExitCode: 0, Stdout: "\tTrue\tmain-job\n1 1\n"}
	twelveNoPods := make([]shell.CommandResult, 12)
	twelveActiveStates := make([]shell.CommandResult, 12)
	twelveSuspendedStates := make([]shell.CommandResult, 12)
	for i := range twelveNoPods {
		twelveNoPods[i] = noPods
		twelveActiveStates[i] = activeState
		twelveSuspendedStates[i] = suspendedState
	}

	tests := []struct {
		name        string
		pods        []shell.CommandResult
		states      []shell.CommandResult
		events      []shell.CommandResult
		wantPods    int
		wantStreams int
		wantErr     string
	}{
		{
			name:        "waits for suspended JobSet to create pods",
			pods:        []shell.CommandResult{noPods, noPods, {Stdout: " main \n main sidecar \n"}},
			states:      []shell.CommandResult{suspendedState, suspendedState},
			wantPods:    2,
			wantStreams: 3,
		},
		{
			name:     "returns 0 pods immediately when JobSet is Completed",
			pods:     []shell.CommandResult{noPods},
			states:   []shell.CommandResult{{Stdout: "Completed\tFalse\tmain-job\n1 1\n"}},
			wantPods: 0,
		},
		{
			name:     "returns 0 pods immediately when JobSet is Failed with CRLF",
			pods:     []shell.CommandResult{noPods},
			states:   []shell.CommandResult{{Stdout: "Failed\tFalse\tmain-job\r\n1 1\r\n"}},
			wantPods: 0,
		},
		{
			name:     "stops waiting when JobSet transitions to Failed mid-loop",
			pods:     []shell.CommandResult{noPods, noPods},
			states:   []shell.CommandResult{activeState, {Stdout: "Failed\tFalse\tmain-job\n1 1\n"}},
			wantPods: 0,
		},
		{
			name:    "fails immediately when JobSet does not exist",
			pods:    []shell.CommandResult{noPods},
			states:  []shell.CommandResult{{ExitCode: 1, Stderr: `Error from server (NotFound): jobsets.jobset.x-k8s.io "test-job" not found`}},
			wantErr: "job 'test-job' not found in namespace 'default' (run 'gcluster job list' or check --gke-namespace)",
		},
		{
			name:    "fails fast when pod query fails",
			pods:    []shell.CommandResult{{ExitCode: 1, Stderr: "Error from server (Forbidden)"}},
			wantErr: "failed to query pods",
		},
		{
			name:    "fails fast when JobSet query fails with a non-NotFound error",
			pods:    []shell.CommandResult{noPods},
			states:  []shell.CommandResult{{ExitCode: 1, Stderr: `Error from server (Forbidden): jobsets.jobset.x-k8s.io "test-job" is forbidden`}},
			wantErr: "failed to read status of job 'test-job': Error from server (Forbidden)",
		},
		{
			name:    "times out after 12 attempts and reports JobSet warning events",
			pods:    twelveNoPods,
			states:  twelveActiveStates,
			events:  []shell.CommandResult{{Stdout: "Warning FailedCreate jobset/test-job admission webhook denied"}},
			wantErr: "admission webhook denied",
		},
		{
			name:    "times out after 12 attempts when JobSet is suspended by Kueue",
			pods:    twelveNoPods,
			states:  twelveSuspendedStates,
			events:  []shell.CommandResult{{Stdout: ""}},
			wantErr: "job is still queued (JobSet suspended, waiting for Kueue admission); re-run once admitted or check gcluster job inspect",
		},
		{
			name:    "times out after 12 attempts with no warning events",
			pods:    twelveNoPods,
			states:  twelveActiveStates,
			events:  []shell.CommandResult{{Stdout: ""}},
			wantErr: "timed out waiting for job to start: no pods created for job 'test-job'",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			responses := map[string][]shell.CommandResult{
				podsQuery:  tt.pods,
				stateQuery: tt.states,
				"kubectl get job test-job -n default -o json": {
					{ExitCode: 1, Stderr: `Error from server (NotFound): jobs.batch "test-job" not found`},
				},
			}
			if tt.events != nil {
				responses[eventsQuery] = tt.events
			}
			g := newMockedTestClient(k8stest.NewMockExecutor(responses))

			gotPods, gotStreams, _, err := g.waitForJobPods("default", "test-job")
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("waitForJobPods() error = %v, want substring %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("waitForJobPods() unexpected error = %v", err)
			}
			if gotPods != tt.wantPods || gotStreams != tt.wantStreams {
				t.Errorf("waitForJobPods() = (%d, %d), want (%d, %d)", gotPods, gotStreams, tt.wantPods, tt.wantStreams)
			}
		})
	}
}

func TestGetJobLogs_LatePodCreationAndTerminalJobSet(t *testing.T) {
	oldInterval := LogsRetryInterval
	LogsRetryInterval = time.Millisecond
	defer func() { LogsRetryInterval = oldInterval }()

	podsQuery := "kubectl get pods -n default -l jobset.sigs.k8s.io/jobset-name=test-job -o jsonpath=" + podContainersJSONPath
	jobSetQuery := "kubectl get jobsets.jobset.x-k8s.io test-job -n default -o jsonpath=" + jobSetInfoJSONPath
	rank0Logs := "kubectl logs -n default -l jobset.sigs.k8s.io/jobset-name=test-job,jobset.sigs.k8s.io/replicatedjob-name=main-job,jobset.sigs.k8s.io/job-index=0,batch.kubernetes.io/job-completion-index=0 --max-log-requests=10 --tail=-1"

	t.Run("6-pod JobSet starting with 0 pods waits for pods, defaults to --main-only, and queries JobSet only once", func(t *testing.T) {
		responses := map[string][]shell.CommandResult{
			"gcloud container clusters get-credentials test-cluster --location us-central1-a --project test-project": {{ExitCode: 0}},
			"gcloud container clusters describe": {{ExitCode: 0, Stdout: "description"}},
			podsQuery:                            {{Stdout: ""}, {Stdout: strings.Repeat("main\n", 6)}},
			jobSetQuery:                          {{Stdout: "\tTrue\tmain-job\n1 6\n"}},
			rank0Logs:                            {{Stdout: "rank-0 log output"}},
		}
		mockExec := k8stest.NewMockExecutor(responses)
		orc := newMockedTestClient(mockExec)
		orc.KubeContext = "gke_test-project_us-central1-a_test-cluster"
		logs, err := orc.GetJobLogs("test-job", orchestrator.LogsOptions{
			ClusterName: "test-cluster", ClusterLocation: "us-central1-a", ProjectID: "test-project",
		})
		if err != nil || logs != "rank-0 log output" {
			t.Fatalf("GetJobLogs() = (%q, %v), want (\"rank-0 log output\", nil)", logs, err)
		}
		if got := mockExec.CallCount[jobSetQuery]; got != 1 {
			t.Errorf("JobSet queried %d times, want 1", got)
		}
		mockExec.AssertAllKubectlPinned(t, "gke_test-project_us-central1-a_test-cluster")
	})

	t.Run("Completed JobSet with 0 pods returns no-live-logs message immediately", func(t *testing.T) {
		responses := map[string][]shell.CommandResult{
			"gcloud container clusters get-credentials test-cluster --location us-central1-a --project test-project": {{ExitCode: 0}},
			"gcloud container clusters describe": {{ExitCode: 0, Stdout: "description"}},
			podsQuery:                            {{Stdout: ""}},
			jobSetQuery:                          {{Stdout: "Completed\tFalse\tmain-job\n1 1\n"}},
		}
		mockExec := k8stest.NewMockExecutor(responses)
		orc := newMockedTestClient(mockExec)
		orc.KubeContext = "gke_test-project_us-central1-a_test-cluster"
		logs, err := orc.GetJobLogs("test-job", orchestrator.LogsOptions{
			ClusterName: "test-cluster", ClusterLocation: "us-central1-a", ProjectID: "test-project",
		})
		if err != nil || !strings.Contains(logs, "no live logs available") {
			t.Fatalf("GetJobLogs() = (%q, %v), want no-live-logs message", logs, err)
		}
		mockExec.AssertAllKubectlPinned(t, "gke_test-project_us-central1-a_test-cluster")
	})
}

func TestGetJobLogs_InOrderStartupUsesExpectedPodCount(t *testing.T) {
	oldInterval := LogsRetryInterval
	LogsRetryInterval = time.Millisecond
	defer func() { LogsRetryInterval = oldInterval }()
	podsQuery := "kubectl get pods -n default -l jobset.sigs.k8s.io/jobset-name=test-job -o jsonpath=" + podContainersJSONPath
	jobSetQuery := "kubectl get jobsets.jobset.x-k8s.io test-job -n default -o jsonpath=" + jobSetInfoJSONPath
	rank0Logs := "kubectl logs -n default -l jobset.sigs.k8s.io/jobset-name=test-job,jobset.sigs.k8s.io/replicatedjob-name=pathways-head,jobset.sigs.k8s.io/job-index=0,batch.kubernetes.io/job-completion-index=0 --max-log-requests=10 --tail=-1"
	responses := map[string][]shell.CommandResult{
		"gcloud container clusters get-credentials test-cluster --location us-central1-a --project test-project": {{ExitCode: 0}},
		"gcloud container clusters describe": {{ExitCode: 0, Stdout: "description"}},
		podsQuery:                            {{Stdout: "head-init head-main\n"}},              // only the leader exists so far
		jobSetQuery:                          {{Stdout: "\tFalse\tpathways-head\n1 1\n1 6\n"}}, // 1 head + 6 workers
		rank0Logs:                            {{Stdout: "head log output"}},
	}
	mockExec := k8stest.NewMockExecutor(responses)
	orc := newMockedTestClient(mockExec)
	orc.KubeContext = "gke_test-project_us-central1-a_test-cluster"
	logs, err := orc.GetJobLogs("test-job", orchestrator.LogsOptions{
		ClusterName: "test-cluster", ClusterLocation: "us-central1-a", ProjectID: "test-project",
	})
	if err != nil || logs != "head log output" {
		t.Fatalf("GetJobLogs() = (%q, %v), want main-only rank-0 logs", logs, err)
	}
	if got := mockExec.CallCount[jobSetQuery]; got != 1 {
		t.Errorf("JobSet queried %d times, want 1", got)
	}
	mockExec.AssertAllKubectlPinned(t, "gke_test-project_us-central1-a_test-cluster")
}

func TestGetJobLogs_FollowRecountsStreamsAfterProbe(t *testing.T) {
	oldInterval := LogsRetryInterval
	LogsRetryInterval = time.Millisecond
	defer func() { LogsRetryInterval = oldInterval }()
	falseVal := false
	podsQuery := "kubectl get pods -n default -l jobset.sigs.k8s.io/jobset-name=test-job -o jsonpath=" + podContainersJSONPath
	jobSetQuery := "kubectl get jobsets.jobset.x-k8s.io test-job -n default -o jsonpath=" + jobSetInfoJSONPath
	probe := "kubectl logs -n default -l jobset.sigs.k8s.io/jobset-name=test-job --all-containers --max-log-requests=10 --tail=1"
	responses := map[string][]shell.CommandResult{
		"gcloud container clusters get-credentials test-cluster --location us-central1-a --project test-project": {{ExitCode: 0}},
		"gcloud container clusters describe": {{ExitCode: 0, Stdout: "description"}},
		// First count sees 1 pod; by the time the probe passes all 7 pods (14 streams) exist.
		podsQuery:   {{Stdout: "head-init head-main\n"}, {Stdout: "head-init head-main\n" + strings.Repeat("main side\n", 6)}},
		jobSetQuery: {{Stdout: "\tFalse\tpathways-head\n1 1\thead-main\n1 6\tmain\n"}},
		probe:       {{ExitCode: 0, Stdout: "x"}},
	}
	mockExec := k8stest.NewMockExecutor(responses)
	orc := newMockedTestClient(mockExec)
	orc.KubeContext = "gke_test-project_us-central1-a_test-cluster"
	if _, err := orc.GetJobLogs("test-job", orchestrator.LogsOptions{
		ClusterName: "test-cluster", ClusterLocation: "us-central1-a", ProjectID: "test-project",
		Follow: true, MainOnly: &falseVal,
	}); err != nil {
		t.Fatalf("GetJobLogs() error = %v", err)
	}
	want := "kubectl logs -n default -l jobset.sigs.k8s.io/jobset-name=test-job --all-containers -f --max-log-requests=14 --tail=-1"
	if len(mockExec.StreamCalls) != 1 || mockExec.StreamCalls[0] != want {
		t.Fatalf("stream calls = %q, want [%q]", mockExec.StreamCalls, want)
	}
	mockExec.AssertAllKubectlPinned(t, "gke_test-project_us-central1-a_test-cluster")
}

func TestGetJobLogs_BatchedMultiContainerUsesSpecStreams(t *testing.T) {
	oldInterval := LogsRetryInterval
	LogsRetryInterval = time.Millisecond
	defer func() { LogsRetryInterval = oldInterval }()

	falseVal := false
	podsQuery := "kubectl get pods -n default -l jobset.sigs.k8s.io/jobset-name=test-job -o jsonpath=" + podContainersJSONPath
	jobSetQuery := "kubectl get jobsets.jobset.x-k8s.io test-job -n default -o jsonpath=" + jobSetInfoJSONPath
	twoLivePods := "workload sidecar\nworkload sidecar\n"
	eightPodSpec := "\tFalse\tmain-job\n1 8\tworkload sidecar\n"
	waiting := shell.CommandResult{ExitCode: 1, Stderr: `container "workload" in pod "p-0" is waiting to start: ContainerCreating`}

	t.Run("snapshot_retries_with_spec_max_log_requests", func(t *testing.T) {
		snapCmd := "kubectl logs -n default -l jobset.sigs.k8s.io/jobset-name=test-job --all-containers --max-log-requests=16 --tail=-1"
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"gcloud container clusters get-credentials test-cluster --location us-central1-a --project test-project": {{ExitCode: 0}},
			"gcloud container clusters describe": {{ExitCode: 0, Stdout: "description"}},
			podsQuery:                            {{Stdout: twoLivePods}},
			jobSetQuery:                          {{Stdout: eightPodSpec}},
			snapCmd:                              {waiting, {ExitCode: 0, Stdout: "all 16 streams\n"}},
		})
		orc := newMockedTestClient(mockExec)
		orc.KubeContext = "gke_test-project_us-central1-a_test-cluster"
		out, err := orc.GetJobLogs("test-job", orchestrator.LogsOptions{
			ClusterName: "test-cluster", ClusterLocation: "us-central1-a", ProjectID: "test-project",
			MainOnly: &falseVal,
		})
		if err != nil || out != "all 16 streams\n" {
			t.Fatalf("GetJobLogs(snapshot) = (%q, %v), want (\"all 16 streams\\n\", nil)", out, err)
		}
		if got := mockExec.CallCount[snapCmd]; got != 2 {
			t.Errorf("snapshot logs call count = %d, want 2", got)
		}
	})

	t.Run("follow_probes_and_streams_with_spec_max_log_requests", func(t *testing.T) {
		probeCmd := "kubectl logs -n default -l jobset.sigs.k8s.io/jobset-name=test-job --all-containers --max-log-requests=16 --tail=1"
		streamCmd := "kubectl logs -n default -l jobset.sigs.k8s.io/jobset-name=test-job --all-containers -f --max-log-requests=16 --tail=-1"
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"gcloud container clusters get-credentials test-cluster --location us-central1-a --project test-project": {{ExitCode: 0}},
			"gcloud container clusters describe": {{ExitCode: 0, Stdout: "description"}},
			podsQuery:                            {{Stdout: twoLivePods}, {Stdout: twoLivePods}},
			jobSetQuery:                          {{Stdout: eightPodSpec}},
			probeCmd:                             {{ExitCode: 0, Stdout: "ready\n"}},
		})
		orc := newMockedTestClient(mockExec)
		orc.KubeContext = "gke_test-project_us-central1-a_test-cluster"
		if _, err := orc.GetJobLogs("test-job", orchestrator.LogsOptions{
			ClusterName: "test-cluster", ClusterLocation: "us-central1-a", ProjectID: "test-project",
			Follow: true, MainOnly: &falseVal,
		}); err != nil {
			t.Fatalf("GetJobLogs(follow) error = %v", err)
		}
		if len(mockExec.StreamCalls) != 1 || mockExec.StreamCalls[0] != streamCmd {
			t.Fatalf("stream calls = %q, want [%q]", mockExec.StreamCalls, streamCmd)
		}
	})
}

func TestGetJobLogs_FollowProbesContainersBeforeStreaming(t *testing.T) {
	oldInterval := LogsRetryInterval
	LogsRetryInterval = time.Millisecond
	defer func() { LogsRetryInterval = oldInterval }()
	podsQuery := "kubectl get pods -n default -l jobset.sigs.k8s.io/jobset-name=test-job -o jsonpath=" + podContainersJSONPath
	jobSetQuery := "kubectl get jobsets.jobset.x-k8s.io test-job -n default -o jsonpath=" + jobSetInfoJSONPath
	probe := "kubectl logs -n default -l jobset.sigs.k8s.io/jobset-name=test-job --all-containers --max-log-requests=10 --tail=1"
	waiting := shell.CommandResult{ExitCode: 1, Stderr: `container "main" in pod "p" is waiting to start: ContainerCreating`}
	neverStarts := make([]shell.CommandResult, logsMaxAttempts)
	for i := range neverStarts {
		neverStarts[i] = waiting
	}
	tests := []struct {
		name        string
		probes      []shell.CommandResult
		wantErr     bool
		wantStreams int
	}{
		{name: "streams once containers have started", probes: []shell.CommandResult{waiting, {ExitCode: 0}}, wantStreams: 1},
		{name: "never streams if containers never start", probes: neverStarts, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
				"gcloud container clusters get-credentials test-cluster --location us-central1-a --project test-project": {{ExitCode: 0}},
				"gcloud container clusters describe": {{ExitCode: 0, Stdout: "description"}},
				podsQuery:                            {{Stdout: " main \n"}},
				jobSetQuery:                          {{Stdout: "\tFalse\tmain-job\n1 1\n"}},
				probe:                                tt.probes,
			})
			orc := newMockedTestClient(mockExec)
			orc.KubeContext = "gke_test-project_us-central1-a_test-cluster"
			_, err := orc.GetJobLogs("test-job", orchestrator.LogsOptions{
				ClusterName: "test-cluster", ClusterLocation: "us-central1-a", ProjectID: "test-project", Follow: true,
			})
			if (err != nil) != tt.wantErr {
				t.Fatalf("GetJobLogs() error = %v, wantErr %v", err, tt.wantErr)
			}
			probes := 0
			for _, c := range mockExec.Calls {
				if c == probe {
					probes++
				}
			}
			if probes != len(tt.probes) {
				t.Errorf("probe %q ran %d times, want %d", probe, probes, len(tt.probes))
			}
			if len(mockExec.StreamCalls) != tt.wantStreams {
				t.Errorf("stream calls = %q, want %d", mockExec.StreamCalls, tt.wantStreams)
			}
			mockExec.AssertAllKubectlPinned(t, "gke_test-project_us-central1-a_test-cluster")
		})
	}
}

func TestFetchLogsWithRetry_SurfacesUnscheduledPodsAndEvents(t *testing.T) {
	oldInterval := LogsRetryInterval
	LogsRetryInterval = time.Millisecond
	defer func() { LogsRetryInterval = oldInterval }()

	const selector = "jobset.sigs.k8s.io/jobset-name=pw-job"
	const logsCmd = "kubectl logs -n default -l " + selector + " --max-log-requests=10 --tail=-1"
	const unschedCmd = "kubectl get pods -n default -l " + selector + " -o jsonpath=" + unscheduledPodsJSONPath
	const podEventsCmd = "kubectl get events -n default --field-selector=involvedObject.kind=Pod --request-timeout=10s --no-headers"

	waiting := shell.CommandResult{ExitCode: 1, Stderr: `container "worker" in pod "pw-job-worker-0-0-abc" is waiting to start: PodInitializing`}
	timedOut := make([]shell.CommandResult, 12)
	for i := range timedOut {
		timedOut[i] = waiting
	}
	unschedResult := shell.CommandResult{
		ExitCode: 0,
		Stdout: "pw-job-worker-0-0-abc\tPending\tTrue\t\t\n" +
			"pw-job-pathways-head-0-0-xyz\tPending\tFalse\tUnschedulable\t0/4 nodes are available: 4 node(s) didn't match Pod's node affinity/selector.\n",
	}
	podEventResult := shell.CommandResult{
		ExitCode: 0,
		Stdout:   "60s Normal NotTriggerScaleUp pod/pw-job-pathways-head-0-0-xyz pod didn't trigger scale-up: 2 node(s) didn't match Pod's node affinity/selector\n",
	}

	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		logsCmd:      timedOut,
		unschedCmd:   {unschedResult, unschedResult},
		podEventsCmd: {podEventResult, podEventResult, podEventResult},
	})
	orc := newMockedTestClient(mockExec)
	orc.KubeContext = "gke_test-project_us-central1-a_test-cluster"

	_, err := orc.fetchLogsWithRetryForWorkload("default", "pw-job", selector, false, 0, -1, false)
	if err == nil {
		t.Fatal("expected fetchLogsWithRetry to return timeout error, got nil")
	}
	for _, want := range []string{
		"unscheduled pods:",
		"pw-job-pathways-head-0-0-xyz (Unschedulable: 0/4 nodes are available",
		"NotTriggerScaleUp",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("expected error to contain %q, got:\n%v", want, err)
		}
	}
	if n := strings.Count(err.Error(), "NotTriggerScaleUp"); n != 1 {
		t.Errorf("want NotTriggerScaleUp once in the timeout error, got %d:\n%v", n, err)
	}
}

func TestGetJobLogs_EmptyLogsSurfacesUnscheduledPods(t *testing.T) {
	const selector = "jobset.sigs.k8s.io/jobset-name=stuck-pod-test"
	podsQuery := "kubectl get pods -n default -l " + selector + " -o jsonpath=" + podContainersJSONPath
	jobSetQuery := "kubectl get jobsets.jobset.x-k8s.io stuck-pod-test -n default -o jsonpath=" + jobSetInfoJSONPath
	logsCmd := "kubectl logs -n default -l " + selector + " --all-containers --max-log-requests=10 --tail=-1"
	unschedCmd := "kubectl get pods -n default -l " + selector + " -o jsonpath=" + unscheduledPodsJSONPath
	podEventsCmd := "kubectl get events -n default --field-selector=involvedObject.kind=Pod --request-timeout=10s --no-headers"

	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"gcloud container clusters get-credentials test-cluster --location us-central1-a --project test-project": {{ExitCode: 0}},
		"gcloud container clusters describe": {{ExitCode: 0, Stdout: "description"}},
		podsQuery:                            {{ExitCode: 0, Stdout: "main\n"}},
		jobSetQuery:                          {{ExitCode: 0, Stdout: "\tFalse\tmain-job\n1 1\n"}},
		logsCmd:                              {{ExitCode: 0, Stdout: ""}},
		unschedCmd: {
			{
				ExitCode: 0,
				Stdout:   "stuck-pod-test-main-job-0-0-f9lv8\tPending\tFalse\tUnschedulable\t0/1 nodes are available: 1 node(s) didn't match Pod's node affinity/selector.\n",
			},
		},
		podEventsCmd: {
			{
				ExitCode: 0,
				Stdout:   "2m51s Warning FailedScheduling pod/stuck-pod-test-main-job-0-0-f9lv8 0/1 nodes are available\n3m9s Normal NotTriggerScaleUp pod/stuck-pod-test-main-job-0-0-f9lv8 Pod didn't trigger scale-up\n",
			},
		},
	})
	orc := newMockedTestClient(mockExec)
	orc.KubeContext = "gke_test-project_us-central1-a_test-cluster"

	got, err := orc.GetJobLogs("stuck-pod-test", orchestrator.LogsOptions{
		ClusterName:     "test-cluster",
		ClusterLocation: "us-central1-a",
		ProjectID:       "test-project",
	})
	if err != nil {
		t.Fatalf("GetJobLogs() unexpected error: %v", err)
	}
	for _, want := range []string{
		"Job pods are waiting to be scheduled (no container logs available yet):",
		"stuck-pod-test-main-job-0-0-f9lv8 (Unschedulable: 0/1 nodes are available",
		"FailedScheduling",
		"NotTriggerScaleUp",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("GetJobLogs() = %q, want substring %q", got, want)
		}
	}
}

func TestGetJobLogs_MainOnlySurfacesUnscheduledWorkerPods(t *testing.T) {
	const jobsetSel = "jobset.sigs.k8s.io/jobset-name=pw-job"
	const headSel = jobsetSel + ",jobset.sigs.k8s.io/replicatedjob-name=pathways-head,jobset.sigs.k8s.io/job-index=0,batch.kubernetes.io/job-completion-index=0"
	podsQuery := "kubectl get pods -n default -l " + jobsetSel + " -o jsonpath=" + podContainersJSONPath
	jobSetQuery := "kubectl get jobsets.jobset.x-k8s.io pw-job -n default -o jsonpath=" + jobSetInfoJSONPath
	logsCmd := "kubectl logs -n default -l " + headSel + " --max-log-requests=10 --tail=-1"
	unschedCmd := "kubectl get pods -n default -l " + jobsetSel + " -o jsonpath=" + unscheduledPodsJSONPath
	podEventsCmd := "kubectl get events -n default --field-selector=involvedObject.kind=Pod --request-timeout=10s --no-headers"

	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"gcloud container clusters get-credentials test-cluster --location us-central1-a --project test-project": {{ExitCode: 0}},
		"gcloud container clusters describe": {{ExitCode: 0, Stdout: "description"}},
		// >5 pods automatically narrows log selector to pathways-head rank 0.
		podsQuery:   {{ExitCode: 0, Stdout: "pathways-head\n" + strings.Repeat("worker\n", 5)}},
		jobSetQuery: {{ExitCode: 0, Stdout: "\tFalse\tpathways-head\n1 1\n1 5\n"}},
		logsCmd:     {{ExitCode: 0, Stdout: ""}},
		unschedCmd: {
			{
				ExitCode: 0,
				Stdout: "pw-job-pathways-head-0-0-abc\tRunning\tTrue\t\t\n" +
					"pw-job-worker-0-0-xyz\tPending\tFalse\tUnschedulable\t0/2 nodes are available: 2 Insufficient google.com/tpu.\n",
			},
		},
		podEventsCmd: {
			{
				ExitCode: 0,
				Stdout:   "30s Warning FailedScheduling pod/pw-job-worker-0-0-xyz 0/2 nodes are available: 2 Insufficient google.com/tpu.\n",
			},
		},
	})
	orc := newMockedTestClient(mockExec)
	orc.KubeContext = "gke_test-project_us-central1-a_test-cluster"

	got, err := orc.GetJobLogs("pw-job", orchestrator.LogsOptions{
		ClusterName:     "test-cluster",
		ClusterLocation: "us-central1-a",
		ProjectID:       "test-project",
	})
	if err != nil {
		t.Fatalf("GetJobLogs() unexpected error: %v", err)
	}
	for _, want := range []string{
		"Job pods are waiting to be scheduled (no container logs available yet):",
		"pw-job-worker-0-0-xyz (Unschedulable: 0/2 nodes are available",
		"FailedScheduling",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("GetJobLogs() = %q, want substring %q", got, want)
		}
	}
	if strings.Contains(got, "pw-job-pathways-head-0-0-abc") {
		t.Errorf("did not expect scheduled head pod in unscheduled output, got: %q", got)
	}
	mockExec.AssertAllKubectlPinned(t, "gke_test-project_us-central1-a_test-cluster")
}

func TestGetJobLogs_FollowEmptyProbeChecksUnscheduledPods(t *testing.T) {
	const selector = "jobset.sigs.k8s.io/jobset-name=stuck-pod-test"
	podsQuery := "kubectl get pods -n default -l " + selector + " -o jsonpath=" + podContainersJSONPath
	jobSetQuery := "kubectl get jobsets.jobset.x-k8s.io stuck-pod-test -n default -o jsonpath=" + jobSetInfoJSONPath
	probeCmd := "kubectl logs -n default -l " + selector + " --all-containers --max-log-requests=10 --tail=1"
	streamCmd := "kubectl logs -n default -l " + selector + " --all-containers -f --max-log-requests=10 --tail=-1"
	unschedCmd := "kubectl get pods -n default -l " + selector + " -o jsonpath=" + unscheduledPodsJSONPath
	podEventsCmd := "kubectl get events -n default --field-selector=involvedObject.kind=Pod --request-timeout=10s --no-headers"

	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"gcloud container clusters get-credentials test-cluster --location us-central1-a --project test-project": {{ExitCode: 0}},
		"gcloud container clusters describe": {{ExitCode: 0, Stdout: "description"}},
		podsQuery:                            {{ExitCode: 0, Stdout: "main\n"}, {ExitCode: 0, Stdout: "main\n"}},
		jobSetQuery:                          {{ExitCode: 0, Stdout: "\tFalse\tmain-job\n1 1\n"}},
		probeCmd:                             {{ExitCode: 0, Stdout: ""}},
		unschedCmd: {
			{
				ExitCode: 0,
				Stdout:   "stuck-pod-test-main-job-0-0-f9lv8\tPending\tFalse\tUnschedulable\t0/1 nodes are available.\n",
			},
		},
		podEventsCmd: {
			{
				ExitCode: 0,
				Stdout:   "30s Warning FailedScheduling pod/stuck-pod-test-main-job-0-0-f9lv8 0/1 nodes are available\n",
			},
		},
	})
	orc := newMockedTestClient(mockExec)
	orc.KubeContext = "gke_test-project_us-central1-a_test-cluster"

	if _, err := orc.GetJobLogs("stuck-pod-test", orchestrator.LogsOptions{
		ClusterName:     "test-cluster",
		ClusterLocation: "us-central1-a",
		ProjectID:       "test-project",
		Follow:          true,
	}); err != nil {
		t.Fatalf("GetJobLogs() unexpected error: %v", err)
	}
	if mockExec.CallCount[unschedCmd] != 1 {
		t.Errorf("expected unscheduled pods query to run once, got %d", mockExec.CallCount[unschedCmd])
	}
	if mockExec.CallCount[podEventsCmd] != 1 {
		t.Errorf("expected pod events query to run once for unscheduled pod, got %d", mockExec.CallCount[podEventsCmd])
	}
	if len(mockExec.StreamCalls) != 1 || mockExec.StreamCalls[0] != streamCmd {
		t.Errorf("streamCalls = %q, want [%q]", mockExec.StreamCalls, streamCmd)
	}
	mockExec.AssertAllKubectlPinned(t, "gke_test-project_us-central1-a_test-cluster")
}

func TestGetJobLogs_TPUSliceReadinessDiagnostics(t *testing.T) {
	t.Run("unscheduled_pods_surface_slice_capacity_wait_and_events", func(t *testing.T) {
		sliceJSON := `{"items":[{"metadata":{"name":"wait-job-main-job-0","labels":{"tpu.google.com/owner-name":"wait-job","tpu.google.com/owner-namespace":"ml"}},"spec":{"type":"tpu7x","topology":"2x2x2"},"status":{"conditions":[{"type":"Ready","status":"False","reason":"NotCreated","message":"waiting for partition"}]}}]}`
		eventsJSON := mustMarshalEventList(t, corev1.Event{
			InvolvedObject: corev1.ObjectReference{Name: "wait-job-main-job-0"},
			Type:           "Normal",
			Reason:         "Scheduling",
			Message:        "Waiting for slice partition",
		})
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get --raw /apis/" + TPUSliceAPIGroupVersion:                                                     {{ExitCode: 0, Stdout: "{}"}},
			"kubectl get pods -n ml -l jobset.sigs.k8s.io/jobset-name=wait-job -o jsonpath=":                         {{ExitCode: 0, Stdout: "wait-job-0\tPending\tFalse\tUnschedulable\t0/2 nodes match\n"}},
			"kubectl get events -n ml --field-selector=involvedObject.kind=Pod":                                      {{ExitCode: 0, Stdout: ""}},
			"kubectl get " + TPUSliceResource + " -o json " + KubectlReadTimeout:                                     {{ExitCode: 0, Stdout: sliceJSON}},
			"kubectl get events -n default --field-selector=involvedObject.kind=Slice -o json " + KubectlReadTimeout: {{ExitCode: 0, Stdout: eventsJSON}},
		})
		orc := newMockedTestClient(mockExec)
		orc.KubeContext = "gke_test-project_us-central1-a_test-cluster"
		orc.KubeContext = "tpu-slice-ctx"

		msg := orc.checkUnscheduledPods("ml", "wait-job", false)
		for _, want := range []string{"wait-job-0 (Unschedulable:", "waiting for TPU capacity / gang completion", "Ready=False reason=NotCreated: waiting for partition", "Waiting for slice partition"} {
			if !strings.Contains(msg, want) {
				t.Errorf("checkUnscheduledPods() missing %q:\n%s", want, msg)
			}
		}
	})

	t.Run("trailing_tabs_pending_pod_and_terminal_failed_pod", func(t *testing.T) {
		pendingSliceJSON := `{"items":[{"metadata":{"name":"mix-job-main-job-0","labels":{"tpu.google.com/owner-name":"mix-job"}},"spec":{"type":"tpu7x","topology":"2x2x2"},"status":{"conditions":[{"type":"Ready","status":"False","reason":"NotCreated"}]}}]}`
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get --raw /apis/" + TPUSliceAPIGroupVersion:                                                     {{ExitCode: 0, Stdout: "{}"}},
			"kubectl get pods -n ml -l jobset.sigs.k8s.io/jobset-name=mix-job -o jsonpath=":                          {{ExitCode: 0, Stdout: "mix-job-0\tRunning\tTrue\t\t\nmix-job-1\tPending\t\t\t\n"}},
			"kubectl get " + TPUSliceResource + " -o json " + KubectlReadTimeout:                                     {{ExitCode: 0, Stdout: pendingSliceJSON}},
			"kubectl get events -n default --field-selector=involvedObject.kind=Slice -o json " + KubectlReadTimeout: {{ExitCode: 0, Stdout: `{"items":[]}`}},
		})
		orc := newMockedTestClient(mockExec)
		orc.KubeContext = "gke_test-project_us-central1-a_test-cluster"
		orc.KubeContext = "tpu-slice-ctx"

		if msg := orc.checkUnscheduledPods("ml", "mix-job", false); !strings.Contains(msg, "mix-job-main-job-0") {
			t.Errorf("mixed Running + Pending(empty PodScheduled) must surface pending slice diagnostics, got %q", msg)
		}

		// Terminal Failed pod with unset PodScheduled must NOT query slices or emit bogus waiting diagnostics.
		failExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get pods -n ml -l jobset.sigs.k8s.io/jobset-name=fail-job -o jsonpath=": {{ExitCode: 0, Stdout: "fail-job-0\tFailed\t\t\t\n"}},
		})
		failOrc := newMockedTestClient(failExec)
		failOrc.KubeContext = "tpu-slice-ctx"
		if msg := failOrc.checkUnscheduledPods("ml", "fail-job", false); msg != "" {
			t.Errorf("checkUnscheduledPods(Failed pod with unset PodScheduled) = %q, want empty", msg)
		}
		if len(failExec.Calls) != 1 {
			t.Errorf("terminal Failed pod must issue 0 slice queries, got %v", failExec.Calls)
		}

		// Scheduled pod pulling an image (Pending + PodScheduled=True) must NOT query slices or emit unscheduled warnings.
		pullExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get pods -n ml -l jobset.sigs.k8s.io/jobset-name=pull-job -o jsonpath=": {{ExitCode: 0, Stdout: "pull-job-0\tPending\tTrue\t\t\n"}},
		})
		pullOrc := newMockedTestClient(pullExec)
		pullOrc.KubeContext = "tpu-slice-ctx"
		if msg := pullOrc.checkUnscheduledPods("ml", "pull-job", false); msg != "" {
			t.Errorf("checkUnscheduledPods(Pending + PodScheduled=True) = %q, want empty", msg)
		}
		if len(pullExec.Calls) != 1 {
			t.Errorf("scheduled image-pulling pod must issue 0 slice queries, got %v", pullExec.Calls)
		}
	})

	t.Run("wait_for_job_pods_logs_and_times_out_with_pending_slice_diagnostics", func(t *testing.T) {
		origInterval := LogsRetryInterval
		LogsRetryInterval = time.Millisecond
		t.Cleanup(func() { LogsRetryInterval = origInterval })

		sliceJSON := `{"items":[{"metadata":{"name":"pending-job-main-job-0","labels":{"tpu.google.com/owner-name":"pending-job-main-job-0","tpu.google.com/owner-namespace":"ml","tpu.google.com/owner-kind":"Job"}},"spec":{"type":"tpu7x","topology":"2x2x2"},"status":{"conditions":[{"type":"Ready","status":"False","reason":"NotCreated"}]}}]}`
		emptyPods := make([]shell.CommandResult, logsMaxAttempts)
		jobSetPolls := make([]shell.CommandResult, logsMaxAttempts)
		for i := range jobSetPolls {
			jobSetPolls[i] = shell.CommandResult{ExitCode: 0, Stdout: "\tFalse\tmain-job\n1 2\tworkload-container\n"}
		}
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get pods -n ml -l jobset.sigs.k8s.io/jobset-name=pending-job": emptyPods,
			"kubectl get jobsets.jobset.x-k8s.io pending-job -n ml":                jobSetPolls,
			"kubectl get --raw /apis/" + TPUSliceAPIGroupVersion:                   {{ExitCode: 0, Stdout: "{}"}},
			"kubectl get " + TPUSliceResource + " -o json " + KubectlReadTimeout: {
				{ExitCode: 0, Stdout: sliceJSON},
				{ExitCode: 0, Stdout: sliceJSON},
			},
			"kubectl get events -n default --field-selector=involvedObject.kind=Slice -o json " + KubectlReadTimeout: {
				{ExitCode: 0, Stdout: `{"items":[]}`},
				{ExitCode: 0, Stdout: `{"items":[]}`},
			},
		})
		readLogs, restore := logging.CaptureForTesting(t)
		defer restore()

		orc := newMockedTestClient(mockExec)
		orc.KubeContext = "gke_test-project_us-central1-a_test-cluster"
		orc.KubeContext = "tpu-slice-ctx"
		orc.Addons = AddonPlan{Resolved: true, JobSetEnabled: true}

		_, _, _, err := orc.waitForJobPods("ml", "pending-job")
		infoLogs, errLogs := readLogs()
		restore()

		if err == nil || !strings.Contains(err.Error(), "TPU slice provisioning is still pending") || !strings.Contains(err.Error(), "pending-job-main-job-0") {
			t.Fatalf("waitForJobPods() err = %v, want pending slice timeout error", err)
		}
		if !strings.Contains(infoLogs+errLogs, "Waiting for job 'pending-job' TPU slice(s) to become ready") {
			t.Errorf("expected initial pending-slice wait log, got:\n%s\n%s", infoLogs, errLogs)
		}
	})
}

func TestWaitForJobPods_SkipsTPUSliceProbeWhenDisabled(t *testing.T) {
	// Even if GCLUSTER_LABEL_SCHEME=tpu-slice is set, SkipTPUSliceProbe must prevent any
	// /apis/slice.tpu.google.com probe or TPU slice diagnostics in checkUnscheduledPods or waitForJobPods.
	t.Setenv(LabelSchemeEnvVar, "tpu-slice")

	t.Run("checkUnscheduledPods", func(t *testing.T) {
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get pods -n ml -l jobset.sigs.k8s.io/jobset-name=gke-job -o jsonpath=": {{ExitCode: 0, Stdout: "gke-job-0\tPending\tFalse\tUnschedulable\t0/2 nodes match\n"}},
			"kubectl get events -n ml --field-selector=involvedObject.kind=Pod":             {{ExitCode: 0, Stdout: ""}},
		})
		c := newMockedTestClient(mockExec)
		c.SkipTPUSliceProbe = true
		c.SetContext("gke_proj_us-central1_cluster")

		msg := c.checkUnscheduledPods("ml", "gke-job", false)
		if !strings.Contains(msg, "gke-job-0 (Unschedulable:") {
			t.Errorf("checkUnscheduledPods() = %q, want pod unschedulable diagnostics", msg)
		}
		if strings.Contains(msg, "TPU slice") || strings.Contains(msg, "waiting for TPU capacity") {
			t.Errorf("SkipTPUSliceProbe client must not emit TPU slice diagnostics, got:\n%s", msg)
		}
		for _, call := range mockExec.Calls {
			if strings.Contains(call, TPUSliceAPIGroupVersion) || strings.Contains(call, TPUSliceResource) {
				t.Errorf("SkipTPUSliceProbe client unexpectedly queried TPU Slice API: %s", call)
			}
		}
	})

	t.Run("waitForJobPods", func(t *testing.T) {
		origInterval := LogsRetryInterval
		LogsRetryInterval = time.Millisecond
		t.Cleanup(func() { LogsRetryInterval = origInterval })

		emptyPods := make([]shell.CommandResult, logsMaxAttempts)
		jobSetPolls := make([]shell.CommandResult, logsMaxAttempts)
		for i := range jobSetPolls {
			jobSetPolls[i] = shell.CommandResult{ExitCode: 0, Stdout: "\tFalse\tmain-job\n1 2\tworkload-container\n"}
		}
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get pods -n ml -l jobset.sigs.k8s.io/jobset-name=gke-pending": emptyPods,
			"kubectl get jobsets.jobset.x-k8s.io gke-pending -n ml":                jobSetPolls,
		})
		c := newMockedTestClient(mockExec)
		c.SkipTPUSliceProbe = true
		c.SetContext("gke_proj_us-central1_cluster")
		c.Addons = AddonPlan{Resolved: true, JobSetEnabled: true}

		_, _, _, err := c.waitForJobPods("ml", "gke-pending")
		if err == nil {
			t.Fatal("waitForJobPods() = nil, want timeout error")
		}
		if strings.Contains(err.Error(), "TPU slice") {
			t.Errorf("SkipTPUSliceProbe client must not report TPU slice error, got: %v", err)
		}
		for _, call := range mockExec.Calls {
			if strings.Contains(call, TPUSliceAPIGroupVersion) || strings.Contains(call, TPUSliceResource) {
				t.Errorf("SkipTPUSliceProbe client unexpectedly queried TPU Slice API: %s", call)
			}
		}
	})
}
