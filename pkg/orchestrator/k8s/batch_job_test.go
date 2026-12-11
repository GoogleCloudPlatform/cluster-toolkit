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
	"hpc-toolkit/pkg/orchestrator/internal/k8stest"
	"hpc-toolkit/pkg/shell"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/jsonpath"
)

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
		status, err := orc.getJobStatus("tier3-job", false)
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
		if _, err := orc.getJobStatus("tier3-job", false); !apierrors.IsForbidden(err) {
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
		st, err := orc.getJobStatus("orphan-svc", false)
		if err != nil || st != orphanedTier3ServiceStatus {
			t.Fatalf("getJobStatus(orphaned Tier-3 Service) = (%q, %v), want (%q, nil)", st, err, orphanedTier3ServiceStatus)
		}
		if jobGets != 1 || svcGets != 1 {
			t.Errorf("expected at most 1 query per GVR, got jobGets=%d svcGets=%d", jobGets, svcGets)
		}
		if _, err := orc.getJobStatus("err-svc", false); err == nil || !strings.Contains(err.Error(), "apiserver timeout") {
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
		status, err := orc.getJobStatus("gke-js", false)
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
		if _, err := orc.getJobStatus("collide", false); err == nil || !strings.Contains(err.Error(), "not managed by gcluster") {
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
	if _, err := orc.getJobStatus("train-main-0", true); err == nil || !strings.Contains(err.Error(), "not managed by gcluster") {
		t.Errorf("strict Tier-3 must reject colliding JobSet-owned child Job, got %v", err)
	}
	if _, err := orc.getJobStatus("train-svc", true); err == nil || !strings.Contains(err.Error(), "Kubernetes Service named") {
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
	if _, err := orc.getJobStatus("taken", true); err == nil || !strings.Contains(err.Error(), "not managed by gcluster") {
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
	if st, err := c.getJobStatus("other-js", false); err != nil || st != "Suspended" {
		t.Errorf("getJobStatus(cross-ns) = (%q, %v), want (Suspended, nil)", st, err)
	}
}
