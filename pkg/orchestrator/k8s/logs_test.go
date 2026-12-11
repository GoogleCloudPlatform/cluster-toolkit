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
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/internal/k8stest"
	"hpc-toolkit/pkg/shell"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
)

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
