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
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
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
