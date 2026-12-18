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
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/internal/k8stest"
	"hpc-toolkit/pkg/shell"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

func mustMarshalInspectEventList(t *testing.T, events ...corev1.Event) string {
	t.Helper()
	b, err := json.Marshal(corev1.EventList{Items: events})
	if err != nil {
		t.Fatalf("marshal EventList: %v", err)
	}
	return string(b)
}

func TestCountNodes_GroupingPrecedence(t *testing.T) {
	t.Parallel()
	list := &corev1.NodeList{
		Items: []corev1.Node{
			{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{
				"cloud.google.com/gke-nodepool":    "gke-pool",
				"node.kubernetes.io/instance-type": "ignored-it",
				"beta.kubernetes.io/instance-type": "ignored-beta",
			}}, Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}},
			{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{
				"node.kubernetes.io/instance-type": "n2-standard-8",
				"beta.kubernetes.io/instance-type": "ignored-beta",
			}}, Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionFalse}}}},
			{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{
				"beta.kubernetes.io/instance-type": "legacy-node",
			}}},
			{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{}}},
		},
	}

	total, healthy := countNodes(list)
	for _, tc := range []struct {
		key         string
		wantTotal   int
		wantHealthy int
	}{
		{"gke-pool", 1, 1},
		{"n2-standard-8", 1, 0},
		{"legacy-node", 1, 0},
		{"unknown", 1, 0},
	} {
		if total[tc.key] != tc.wantTotal || healthy[tc.key] != tc.wantHealthy {
			t.Errorf("group %q = (%d total, %d healthy), want (%d, %d)",
				tc.key, total[tc.key], healthy[tc.key], tc.wantTotal, tc.wantHealthy)
		}
	}
}

func TestSanitizeInspectFileSegment(t *testing.T) {
	t.Parallel()
	for _, degenerate := range []string{"", "../..", ":::", "___"} {
		if got := sanitizeInspectFileSegment(degenerate); got != "cluster" {
			t.Errorf("sanitizeInspectFileSegment(%q) = %q, want \"cluster\"", degenerate, got)
		}
	}
	if got := sanitizeInspectFileSegment("arn:aws:eks:us-west-2:123:cluster/prod"); got != "arn-aws-eks-us-west-2-123-cluster-prod" {
		t.Errorf("sanitizeInspectFileSegment(ARN) = %q", got)
	}
}

func chdirUnwritableTempDir(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Windows cannot remove the current working directory")
	}
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.Remove(dir); err != nil {
		t.Fatalf("remove cwd: %v", err)
	}
	return dir
}

func TestOpenInspectOutput_UnwritableCWDFallback(t *testing.T) {
	unwritableDir := chdirUnwritableTempDir(t)

	t.Run("falls back to ~/.gcluster/logs when CWD is not writable", func(t *testing.T) {
		homeDir := t.TempDir()
		t.Setenv("HOME", homeDir)

		file, _, path, err := OpenInspectOutput(orchestrator.InspectOptions{ClusterName: "k8s-c"}, ".log")
		if err != nil {
			t.Fatalf("expected fallback to ~/.gcluster/logs, got err: %v", err)
		}
		info, statErr := file.Stat()
		_ = file.Close()
		if statErr != nil {
			t.Fatalf("stat fallback file: %v", statErr)
		}
		if got := info.Mode().Perm(); got != 0600 {
			t.Errorf("~/.gcluster/logs fallback file mode = %v, want 0600", got)
		}
		wantPrefix := filepath.Join(homeDir, ".gcluster", "logs")
		if !strings.HasPrefix(path, wantPrefix) {
			t.Errorf("fallback path = %q, want prefix %q", path, wantPrefix)
		}
	})

	t.Run("falls back to os.TempDir with 0600 mode and sanitizes slashes in cluster name", func(t *testing.T) {
		blockingFile := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(blockingFile, []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", blockingFile)

		file, _, path, err := OpenInspectOutput(orchestrator.InspectOptions{ClusterName: "arn:aws:eks:us-east-1:123:cluster/prod"}, ".log")
		if err != nil {
			t.Fatalf("expected fallback to TempDir, got err: %v", err)
		}
		info, statErr := file.Stat()
		_ = file.Close()
		t.Cleanup(func() { _ = os.Remove(path) })
		if statErr != nil || info.Mode().Perm() != 0600 {
			t.Errorf("TempDir fallback file mode = %v (err=%v), want 0600", info.Mode().Perm(), statErr)
		}
		base := filepath.Base(path)
		if !strings.HasPrefix(path, os.TempDir()) || strings.Contains(base, "/") || !strings.Contains(base, "cluster-prod") {
			t.Errorf("TempDir fallback path = %q, want sanitized cluster segment under %q", path, os.TempDir())
		}
	})

	t.Run("explicit OutputPath is never silently redirected", func(t *testing.T) {
		explicitPath := filepath.Join(unwritableDir, "explicit.log")
		if _, _, _, err := OpenInspectOutput(orchestrator.InspectOptions{ClusterName: "k8s-c", OutputPath: explicitPath}, ".log"); err == nil {
			t.Fatalf("expected error for unwritable explicit OutputPath %q", explicitPath)
		}
	})
}

func TestHasKueueInstalledFailsOpen(t *testing.T) {
	c := newMockedTestClient(k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl get --raw /apis/kueue.x-k8s.io --request-timeout=10s": {{ExitCode: 1, Stderr: "Unable to connect to the server: timeout"}},
	}))
	if !c.HasKueueInstalled() {
		t.Errorf("expected HasKueueInstalled() to fail open (true) on transient error")
	}
}

func TestInspectWorkload_Tier3BatchJobFallback(t *testing.T) {
	jobJSON := `{"metadata":{"name":"t3-job","labels":{"gcluster.google.com/workload":"t3-job"}},"spec":{"parallelism":1},"status":{"active":1}}`
	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl describe jobsets t3-job -n ml": {{ExitCode: 1, Stderr: `error: the server doesn't have a resource type "jobsets"`}},
		"kubectl get job t3-job -n ml -o json":  {{ExitCode: 0, Stdout: jobJSON}},
		"kubectl describe job t3-job -n ml":     {{ExitCode: 0, Stdout: "Name: t3-job"}},
		"kubectl describe service t3-job -n ml": {{ExitCode: 0, Stdout: "ClusterIP: None"}},
		"kubectl get pods -l gcluster.google.com/workload=t3-job,batch.kubernetes.io/job-name=t3-job -n ml -o wide": {{ExitCode: 0, Stdout: "t3-job-0 Running"}},
		"kubectl describe pods -l gcluster.google.com/workload=t3-job,batch.kubernetes.io/job-name=t3-job -n ml":    {{ExitCode: 0, Stdout: "Events: <none>"}},
	})
	c := newMockedTestClient(mockExec)
	var buf strings.Builder
	w := c.NewInspectWriter(&buf)
	c.inspectWorkload(w, "t3-job", "ml", false, true, false)
	out := buf.String()
	for _, want := range []string{"Job: Config for t3-job", "Service: Config for t3-job", "gcluster.google.com/workload=t3-job,batch.kubernetes.io/job-name=t3-job"} {
		if !strings.Contains(out, want) {
			t.Errorf("inspectWorkload(Tier-3) missing %q in output:\n%s", want, out)
		}
	}
}

func TestInspector_HasJobSetGateAndUnqueuedWorkloadsList(t *testing.T) {
	t.Run("disable_jobset_skips_describe_jobsets_and_uses_job_prefix", func(t *testing.T) {
		jobJSON := `{"metadata":{"name":"t3-job","labels":{"gcluster.google.com/workload":"t3-job"}},"spec":{"parallelism":1},"status":{"active":1}}`
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get job t3-job -n ml -o json":  {{ExitCode: 0, Stdout: jobJSON}},
			"kubectl describe job t3-job -n ml":     {{ExitCode: 0, Stdout: "Name: t3-job"}},
			"kubectl describe service t3-job -n ml": {{ExitCode: 0, Stdout: "ClusterIP: None"}},
			"kubectl get pods -l gcluster.google.com/workload=t3-job,batch.kubernetes.io/job-name=t3-job -n ml -o wide": {{ExitCode: 0, Stdout: "t3-job-0 Running"}},
			"kubectl describe pods -l gcluster.google.com/workload=t3-job,batch.kubernetes.io/job-name=t3-job -n ml":    {{ExitCode: 0, Stdout: "Events: <none>"}},
		})
		c := newMockedTestClient(mockExec)
		c.KubeClient = nil
		c.Connectivity = &ConnectivityChecker{
			Getenv: func(k string) string {
				if k == DisableJobSetEnvVar {
					return "1"
				}
				return ""
			},
		}
		if c.HasJobSetInstalled() {
			t.Fatalf("HasJobSetInstalled() = true when %s=1, want false", DisableJobSetEnvVar)
		}
		c.Connectivity = &ConnectivityChecker{
			Getenv: func(k string) string {
				if k == DisableJobSetEnvVar || k == DisableKueueEnvVar {
					return "1"
				}
				return ""
			},
		}
		if c.HasKueueInstalled() {
			t.Fatalf("HasKueueInstalled() = true when %s=1, want false", DisableKueueEnvVar)
		}
		var buf strings.Builder
		w := c.NewInspectWriter(&buf)
		c.inspectWorkload(w, "t3-job", "ml", true, false, false)
		sawJobWorkload := false
		for _, call := range mockExec.Calls {
			if strings.Contains(call, "describe jobsets") {
				t.Errorf("must not call describe jobsets when hasJobSet=false: %v", mockExec.Calls)
			}
			if strings.Contains(call, "describe workloads job-t3-job -n ml") {
				sawJobWorkload = true
			}
		}
		if !sawJobWorkload {
			t.Errorf("expected describe workloads job-t3-job when hasKueue=true & hasJobSet=false; calls=%v", mockExec.Calls)
		}
		if !strings.Contains(buf.String(), "Job: Config for t3-job") {
			t.Errorf("expected batch Job inspection output, got:\n%s", buf.String())
		}
	})

	t.Run("LogClusterWorkloads_lists_standalone_jobs_even_when_hasKueue", func(t *testing.T) {
		wlJSON := `{"items":[` +
			`{"metadata":{"name":"jobset-wl-run","creationTimestamp":"2026-01-01T00:00:00Z","ownerReferences":[{"kind":"JobSet","name":"wl-run"}]},"spec":{"priorityClassName":"high","podSets":[{"count":2}]},"status":{"admission":{"podSetAssignments":[{"count":2}]},"reclaimablePods":[{"count":1}],"conditions":[{"type":"Admitted","status":"True","message":"ok","lastTransitionTime":"2026-01-01T00:01:00Z"}]}},` +
			`{"metadata":{"name":"jobset-wl-q","creationTimestamp":"2026-01-01T00:00:00Z"},"spec":{"podSets":[{"count":1}]},"status":{"conditions":[{"type":"QuotaReserved","status":"True","message":"queued","lastTransitionTime":"2026-01-01T00:01:00Z"}]}}` +
			`]}`
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get workloads ": {{ExitCode: 0, Stdout: wlJSON}, {ExitCode: 0, Stdout: wlJSON}, {ExitCode: 0, Stdout: wlJSON}},
			"kubectl get jobs -l gcluster.google.com/workload,!jobset.sigs.k8s.io/jobset-name -n ml -o wide": {{ExitCode: 0, Stdout: "NAME\nt3-only\n"}},
		})
		c := newMockedTestClient(mockExec)
		var buf strings.Builder
		w := c.NewInspectWriter(&buf)
		c.logClusterWorkloads(w, true, false, "ml")
		out := buf.String()
		for _, want := range []string{"t3-only", "wl-run", "jobset-wl-q"} {
			if !strings.Contains(out, want) {
				t.Errorf("logClusterWorkloads output missing %q:\n%s", want, out)
			}
		}
	})
}

func TestInspector_MissingBatchJobWhenHasJobSetFalseKeepsJobSelectors(t *testing.T) {
	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl get job gone-job -n ml -o json": {{ExitCode: 1, Stderr: `Error from server (NotFound): jobs.batch "gone-job" not found`}},
	})
	c := newMockedTestClient(mockExec)
	c.KubeClient = nil
	var buf strings.Builder
	w := c.NewInspectWriter(&buf)
	c.inspectWorkload(w, "gone-job", "ml", true, false, false)
	joined := strings.Join(mockExec.Calls, "\n")
	if strings.Contains(joined, "jobset-gone-job") || strings.Contains(joined, "jobset.sigs.k8s.io/jobset-name") || strings.Contains(joined, "kind=JobSet") {
		t.Errorf("must not fall back to JobSet selectors/events when hasJobSet=false:\n%s", joined)
	}
	if !strings.Contains(joined, "describe workloads job-gone-job -n ml") || !strings.Contains(joined, "batch.kubernetes.io/job-name=gone-job") {
		t.Errorf("expected job- prefix and batch.kubernetes.io/job-name selector:\n%s", joined)
	}
}

func TestDescribeWorkloadResource_ForbiddenJobSetFallsBackToTier3Job(t *testing.T) {
	jobJSON := `{"metadata":{"name":"t3-rb","labels":{"gcluster.google.com/workload":"t3-rb"}},"spec":{"parallelism":1},"status":{"active":1}}`
	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl describe jobsets t3-rb -n ml": {{ExitCode: 1, Stderr: `Error from server (Forbidden): jobsets.jobset.x-k8s.io "t3-rb" is forbidden`}},
		"kubectl get job t3-rb -n ml -o json":  {{ExitCode: 0, Stdout: jobJSON}},
		"kubectl describe job t3-rb -n ml":     {{ExitCode: 0, Stdout: "Name: t3-rb"}},
		"kubectl describe service t3-rb -n ml": {{ExitCode: 0, Stdout: "ClusterIP: None"}},
		"kubectl describe workloads job-t3-rb": {{ExitCode: 0, Stdout: "Workload: job-t3-rb"}},
		"kubectl get pods -l gcluster.google.com/workload=t3-rb,batch.kubernetes.io/job-name=t3-rb -n ml -o wide": {{ExitCode: 0, Stdout: "t3-rb-0 Running"}},
		"kubectl describe pods -l gcluster.google.com/workload=t3-rb,batch.kubernetes.io/job-name=t3-rb -n ml":    {{ExitCode: 0, Stdout: "Events: <none>"}},
	})
	c := newMockedTestClient(mockExec)
	c.KubeClient = nil
	var buf strings.Builder
	w := c.NewInspectWriter(&buf)
	c.inspectWorkload(w, "t3-rb", "ml", true, true, false)
	out := buf.String()
	joined := strings.Join(mockExec.Calls, "\n")
	if !strings.Contains(out, "is forbidden") {
		t.Errorf("expected 403 JobSet error logged verbatim, got:\n%s", out)
	}
	for _, want := range []string{"describe job t3-rb -n ml", "describe service t3-rb -n ml", "describe workloads job-t3-rb", "batch.kubernetes.io/job-name=t3-rb"} {
		if !strings.Contains(joined, want) {
			t.Errorf("expected fallback inspect call %q, calls:\n%s", want, joined)
		}
	}
}

func TestInspectClusterAndWorkload_TPUSliceObservability(t *testing.T) {
	t.Run("dynamic_slices_match_legacy_child_and_jobset_owners_and_filter_namespace", func(t *testing.T) {
		sliceListJSON := `{"items":[` +
			`{"metadata":{"name":"my-job-main-job-0","labels":{"tpu.google.com/owner-name":"my-job","tpu.google.com/owner-namespace":"ml","tpu.google.com/owner-kind":"JobSet"}},"spec":{"type":"tpu7x","topology":"2x2x1"},"status":{"conditions":[{"type":"Ready","status":"False","reason":"NotCreated","message":"waiting on capacity"}]}},` +
			`{"metadata":{"name":"my-job-main-job-1","labels":{"tpu.google.com/owner-name":"my-job-main-job-1","tpu.google.com/owner-namespace":"ml","tpu.google.com/owner-kind":"Job"}},"spec":{"type":"tpu7x","topology":"2x2x1","partitionIds":["p1"]},"status":{"conditions":[{"type":"Ready","status":"False","reason":"Provisioning","message":"calibrating links"},{"type":"SliceNodesLabeled","status":"False","reason":"LabelingNodes"}]}},` +
			`{"metadata":{"name":"other-ns-slice","labels":{"tpu.google.com/owner-name":"my-job","tpu.google.com/owner-namespace":"other-ns"}},"spec":{"type":"tpu7x","topology":"2x2x1"}}` +
			`]}`
		eventsJSON := mustMarshalInspectEventList(t,
			corev1.Event{InvolvedObject: corev1.ObjectReference{Name: "other-slice"}, Type: "Warning", Reason: "Failed", Message: "Unrelated event"},
			corev1.Event{InvolvedObject: corev1.ObjectReference{Name: "my-job-main-job-0"}, Reason: "Provisioning", Message: "Waiting for gang capacity"},
		)
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get --raw /apis/" + TPUSliceAPIGroupVersion:                                                     {{ExitCode: 0, Stdout: "{}"}},
			"kubectl describe jobsets my-job -n ml":                                                                  {{ExitCode: 0, Stdout: "jobset-details"}},
			"kubectl get " + TPUSliceResource + " -o json " + KubectlReadTimeout:                                     {{ExitCode: 0, Stdout: sliceListJSON}},
			"kubectl get " + TPUSliceResource + " -o wide -- my-job-main-job-0 my-job-main-job-1":                    {{ExitCode: 0, Stdout: "NAME\nmy-job-main-job-0\nmy-job-main-job-1\n"}},
			"kubectl describe " + TPUSliceResource + " -- my-job-main-job-0 my-job-main-job-1":                       {{ExitCode: 0, Stdout: "slice-describe"}},
			"kubectl get events -n default --field-selector=involvedObject.kind=Slice -o json " + KubectlReadTimeout: {{ExitCode: 0, Stdout: eventsJSON}},
			"kubectl get pods -l jobset.sigs.k8s.io/jobset-name=my-job -n ml -o wide":                                {{ExitCode: 0, Stdout: "pods-wide"}},
			"kubectl describe pods -l jobset.sigs.k8s.io/jobset-name=my-job -n ml":                                   {{ExitCode: 0, Stdout: "pods-desc"}},
		})
		c := newMockedTestClient(mockExec)
		c.KubeContext = "tpu-slice-ctx"
		c.EnableTPUSliceProbe = true

		var buf strings.Builder
		w := c.NewInspectWriter(&buf)
		if !c.hasTPUSliceAPI() {
			t.Fatalf("first hasTPUSliceAPI() = false, want true")
		}
		c.inspectWorkload(w, "my-job", "ml", false, true, true)
		out := buf.String()
		for _, want := range []string{
			"TPU Slices: Provisioned slices for my-job",
			"my-job-main-job-0",
			"my-job-main-job-1",
			"waiting for TPU capacity / gang completion",
			"Ready=False reason=NotCreated: waiting on capacity",
			"SliceNodesLabeled=False reason=LabelingNodes",
			"Waiting for gang capacity",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("inspectWorkload output missing %q:\n%s", want, out)
			}
		}
		if strings.Contains(out, "Unrelated event") || strings.Contains(out, "other-ns-slice") {
			t.Errorf("inspectWorkload leaked unrelated event or other-namespace slice:\n%s", out)
		}
	})

	t.Run("static_slice_reuse_uses_list_cache_and_filters_invalid_names", func(t *testing.T) {
		sliceListJSON := `{"items":[{"metadata":{"name":"static-r13"},"spec":{"type":"tpu7x","topology":"2x2x2","partitionIds":["p1"]},"status":{"conditions":[{"type":"Ready","status":"True","reason":"READY"}]}}]}`
		jobSetJSON := `{"spec":{"replicatedJobs":[{"name":"main-job","template":{"spec":{"template":{"spec":{"affinity":{"nodeAffinity":{"requiredDuringSchedulingIgnoredDuringExecution":{"nodeSelectorTerms":[{"matchExpressions":[{"key":"tpu.google.com/slice-name","operator":"In","values":["static-r13","static-r14","--bad-flag"]}]}]}}}}}}}}]}}`
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get --raw /apis/" + TPUSliceAPIGroupVersion:                                                     {{ExitCode: 0, Stdout: "{}"}},
			"kubectl describe jobsets static-job -n ml":                                                              {{ExitCode: 0, Stdout: "jobset-details"}},
			"kubectl get " + TPUSliceResource + " -o json " + KubectlReadTimeout:                                     {{ExitCode: 0, Stdout: sliceListJSON}},
			"kubectl get jobsets.jobset.x-k8s.io -n ml -o json " + KubectlReadTimeout + " -- static-job":             {{ExitCode: 0, Stdout: jobSetJSON}},
			"kubectl describe " + TPUSliceResource + " -- static-r13 static-r14":                                     {{ExitCode: 0, Stdout: "static-slice-details"}},
			"kubectl get events -n default --field-selector=involvedObject.kind=Slice -o json " + KubectlReadTimeout: {{ExitCode: 0, Stdout: `{"items":[]}`}},
			"kubectl get pods -l jobset.sigs.k8s.io/jobset-name=static-job -n ml":                                    {{ExitCode: 0, Stdout: "pods-wide"}},
			"kubectl describe pods -l jobset.sigs.k8s.io/jobset-name=static-job -n ml":                               {{ExitCode: 0, Stdout: "pods-desc"}},
		})
		c := newMockedTestClient(mockExec)
		c.KubeContext = "tpu-slice-ctx"
		c.EnableTPUSliceProbe = true

		var buf strings.Builder
		w := c.NewInspectWriter(&buf)
		c.inspectWorkload(w, "static-job", "ml", false, true, true)
		out := buf.String()
		if !strings.Contains(out, "TPU Slice: Static slice(s) static-r13, static-r14 for static-job") || !strings.Contains(out, "Slice static-r13") {
			t.Errorf("inspectWorkload(static affinity) unexpected output:\n%s", out)
		}
		if strings.Contains(out, "--bad-flag") {
			t.Errorf("inspectWorkload leaked invalid slice name --bad-flag:\n%s", out)
		}
	})
}

func TestVerifyClusterReachableAndInspectCluster(t *testing.T) {
	for _, tc := range []struct {
		name    string
		outcome ProbeOutcome
		stderr  string
		wantErr string
	}{
		{"ok", ProbeOK, "", ""},
		{"forbidden", ProbeForbidden, "forbidden", ""},
		{"auth", ProbeAuth, "unauthorized", "authentication to Kubernetes context"},
		{"connectivity", ProbeConnectivity, "connection refused", "is unreachable"},
		{"unknown with detail", ProbeUnknown, "weird error", ""},
		{"unknown empty", ProbeUnknown, "", ""},
		{"invalid", ProbeInvalid, "bad tls", "cannot verify Kubernetes context"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestClient(func(o *Client) {
				o.KubeContext = "my-ctx"
				o.ContextProber = func(string) (ProbeOutcome, string) { return tc.outcome, tc.stderr }
			})
			err := c.verifyClusterReachable()
			if tc.wantErr == "" && err != nil {
				t.Fatalf("verifyClusterReachable() err = %v, want nil", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("verifyClusterReachable() err = %v, want substring %q", err, tc.wantErr)
			}
		})
	}

	t.Run("WriteClusterDiagnostics runs generic Kubernetes diagnostics", func(t *testing.T) {
		outFile := filepath.Join(t.TempDir(), "k8s-inspect.log")
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get nodes -o wide":                             {{ExitCode: 0, Stdout: "node-1 Ready"}},
			"kubectl get nodes -o json":                             {{ExitCode: 0, Stdout: `{"items":[{"metadata":{"labels":{"node.kubernetes.io/instance-type":"c3-standard-8"}},"status":{"conditions":[{"type":"Ready","status":"True"}]}}]}`}},
			"kubectl describe ClusterQueue":                         {{ExitCode: 0, Stdout: "cq-details"}},
			"kubectl describe LocalQueue -A":                        {{ExitCode: 0, Stdout: "lq-details"}},
			"kubectl describe ResourceFlavor":                       {{ExitCode: 0, Stdout: "rf-details"}},
			"kubectl describe Deployment kueue-controller-manager":  {{ExitCode: 0, Stdout: "kueue-dep"}},
			"kubectl logs deployment/kueue-controller-manager":      {{ExitCode: 0, Stdout: "kueue-logs"}},
			"kubectl describe Deployment jobset-controller-manager": {{ExitCode: 0, Stdout: "js-dep"}},
			"kubectl logs deployment/jobset-controller-manager":     {{ExitCode: 0, Stdout: "js-logs"}},
			"kubectl get crd topologies.kueue.x-k8s.io":             {{ExitCode: 0, Stdout: "topologies"}},
			"kubectl describe deployment slice-controller":          {{ExitCode: 0, Stdout: "slice-dep"}},
			"kubectl logs deployment/slice-controller":              {{ExitCode: 0, Stdout: "slice-logs"}},
			"kubectl get workloads":                                 {{ExitCode: 0, Stdout: `{"items":[]}`}, {ExitCode: 0, Stdout: `{"items":[]}`}, {ExitCode: 0, Stdout: `{"items":[]}`}},
			"kubectl get jobsets":                                   {{ExitCode: 0, Stdout: "js-list"}},
			"kubectl get jobs":                                      {{ExitCode: 0, Stdout: "jobs-list"}},
		})
		c := newMockedTestClient(mockExec)
		c.KubeContext = k8stest.TestContext
		file, outputTarget, _, err := OpenInspectOutput(orchestrator.InspectOptions{ClusterName: k8stest.TestContext, OutputPath: outFile}, ".log")
		if err != nil {
			t.Fatalf("OpenInspectOutput() err = %v", err)
		}
		c.WriteClusterDiagnostics(c.NewInspectWriter(outputTarget), orchestrator.InspectOptions{ClusterName: k8stest.TestContext}, "default", true, true, false)
		_ = file.Close()
		data, err := os.ReadFile(outFile)
		if err != nil {
			t.Fatalf("read inspect output: %v", err)
		}
		out := string(data)
		for _, want := range []string{"c3-standard-8: 1 total", "Kueue: ClusterQueue Details", "Slice Controller: Deployment Details", "JobSet: Deployment Details"} {
			if !strings.Contains(out, want) {
				t.Errorf("WriteClusterDiagnostics output missing %q", want)
			}
		}
	})
}

func assertK8sInspectCallsClean(t *testing.T, mockExec *k8stest.MockExecutor) {
	t.Helper()
	forbidden := []string{
		"gcloud ",
		"configmap",
		"ClusterQueue",
		"LocalQueue",
		"ResourceFlavor",
		"kueue-controller-manager",
		"topologies.kueue.x-k8s.io",
		"get workloads",
		"describe workloads",
	}
	for _, call := range mockExec.Calls {
		for _, bad := range forbidden {
			if strings.Contains(call, bad) {
				t.Errorf("Kueue-less K8s inspect ran unexpected command %q (matched %q)", call, bad)
			}
		}
	}
}

func assertK8sInspectOutput(t *testing.T, content string) {
	t.Helper()
	for _, want := range []string{
		"ct5p-hightpu-4t: 2 total",
		"ct5p-hightpu-4t: 2 healthy",
		"n2-standard-8: 1 total",
		"JobSet: All JobSets",
		"JobSet: Config for my-k8s-job",
		"Pods: Status for my-k8s-job",
	} {
		if !strings.Contains(content, want) {
			t.Errorf("K8s inspect log missing %q", want)
		}
	}
	for _, unwanted := range []string{
		"unknown:",
		"GKE: Cluster Details",
		"Cloud Console Links",
		"Kueue: ClusterQueue Details",
		"Error (1):",
	} {
		if strings.Contains(content, unwanted) {
			t.Errorf("K8s inspect log unexpectedly contained %q", unwanted)
		}
	}
}

func TestOrchestratorInspectCluster_KueueLessK8s(t *testing.T) {
	k8sNodesJSON := `{"items": [
		{"metadata":{"name":"tpu-0","labels":{"node.kubernetes.io/instance-type":"ct5p-hightpu-4t"}},"status":{"conditions":[{"type":"Ready","status":"True"}]}},
		{"metadata":{"name":"tpu-1","labels":{"node.kubernetes.io/instance-type":"ct5p-hightpu-4t"}},"status":{"conditions":[{"type":"Ready","status":"True"}]}},
		{"metadata":{"name":"ctrl-0","labels":{"node.kubernetes.io/instance-type":"n2-standard-8"}},"status":{"conditions":[{"type":"Ready","status":"True"}]}}
	]}`
	responses := map[string][]shell.CommandResult{
		"kubectl get --raw /apis/kueue.x-k8s.io":                {{ExitCode: 1, Stderr: `Error from server (NotFound): the server could not find the requested resource`}},
		"kubectl get nodes -o wide":                             {{ExitCode: 0, Stdout: "tpu-0 Ready\ntpu-1 Ready\nctrl-0 Ready"}},
		"kubectl get nodes -o json":                             {{ExitCode: 0, Stdout: k8sNodesJSON}},
		"kubectl describe Deployment jobset-controller-manager": {{ExitCode: 0, Stdout: "jobset-dep"}},
		"kubectl logs deployment/jobset-controller-manager":     {{ExitCode: 0, Stdout: "jobset-logs"}},
		"kubectl get jobsets":                                   {{ExitCode: 0, Stdout: "my-k8s-job"}},
		"kubectl get jobset my-k8s-job":                         {{ExitCode: 1, Stderr: "not an sps instance"}},
		"kubectl get jobs -l " + WorkloadLabel:                  {{ExitCode: 0, Stdout: "No resources found"}},
		"kubectl describe jobsets my-k8s-job":                   {{ExitCode: 0, Stdout: "k8s-jobset-desc"}},
		"kubectl get pods -l":                                   {{ExitCode: 0, Stdout: "my-k8s-job-0"}},
		"kubectl describe pods":                                 {{ExitCode: 0, Stdout: "k8s-pod-events"}},
	}

	mockExec := k8stest.NewMockExecutor(responses)
	orc := newTestK8sOrchestrator(mockExec, func(o *Orchestrator) {
		o.client.KubeconfigLoader = func() (*clientcmdapi.Config, error) {
			return &clientcmdapi.Config{
				CurrentContext: "k8s-ctx",
				Contexts: map[string]*clientcmdapi.Context{
					"k8s-ctx": {Cluster: "k8s-cluster", Namespace: "ml-team"},
				},
			}, nil
		}
		o.client.KubeClient = &k8stest.MockKubeClient{Namespace: "ml-team"}
	})

	logFilePath := filepath.Join(t.TempDir(), "k8s-inspect.log")
	if err := orc.InspectCluster(orchestrator.InspectOptions{
		ClusterName:  "k8s-cluster",
		WorkloadName: "my-k8s-job",
		OutputPath:   logFilePath,
	}); err != nil {
		t.Fatalf("InspectCluster(K8s) failed: %v", err)
	}
	assertK8sInspectCallsClean(t, mockExec)
	mockExec.AssertAllKubectlPinned(t, "k8s-ctx")

	contentBytes, err := os.ReadFile(logFilePath)
	if err != nil {
		t.Fatalf("failed to read inspect log: %v", err)
	}
	assertK8sInspectOutput(t, string(contentBytes))

	// TypeK8s orchestrator must stay non-GKE even when an explicit ProjectID is supplied.
	mockExecWithProj := k8stest.NewMockExecutor(responses)
	orc.client.Executor = mockExecWithProj
	projLogPath := filepath.Join(t.TempDir(), "k8s-with-project.log")
	if err := orc.InspectCluster(orchestrator.InspectOptions{
		ClusterName:  "k8s-cluster",
		ProjectID:    "explicit-project",
		WorkloadName: "my-k8s-job",
		OutputPath:   projLogPath,
	}); err != nil {
		t.Fatalf("InspectCluster(TypeK8s with ProjectID) failed: %v", err)
	}
	assertK8sInspectCallsClean(t, mockExecWithProj)
	projBytes, err := os.ReadFile(projLogPath)
	if err != nil {
		t.Fatalf("failed to read inspect log: %v", err)
	}
	assertK8sInspectOutput(t, string(projBytes))

	// Any --filter is rejected generically in Kubernetes (k8s) mode.
	for _, f := range []string{"pathways-sps", "unknown-filter"} {
		if err := orc.InspectCluster(orchestrator.InspectOptions{
			ClusterName:  "k8s-cluster",
			WorkloadName: "sps-1",
			Filter:       f,
		}); err == nil || !strings.Contains(err.Error(), "not supported in Kubernetes (k8s) mode") {
			t.Errorf("InspectCluster(filter=%q) err = %v, want unsupported k8s filter error", f, err)
		}
	}
}

func TestOrchestratorInspectCluster_JobSetNotFoundSkipsJobSetProbes(t *testing.T) {
	outFile := filepath.Join(t.TempDir(), "inspect.log")
	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl version --client":                {{ExitCode: 0, Stdout: "v1.32"}},
		"kubectl config current-context":          {{ExitCode: 0, Stdout: k8stest.TestContext}},
		"kubectl get --raw=/readyz":               {{ExitCode: 0, Stdout: "ok"}},
		"kubectl get --raw /apis/jobset.x-k8s.io": {{ExitCode: 1, Stderr: "Error from server (NotFound): not found"}},
		"kubectl get --raw /apis/kueue.x-k8s.io":  {{ExitCode: 1, Stderr: "Error from server (NotFound): not found"}},
		"kubectl get nodes -o wide":               {{ExitCode: 0, Stdout: "node-1"}},
		"kubectl describe nodes":                  {{ExitCode: 0, Stdout: "node-desc"}},
		"kubectl get jobs":                        {{ExitCode: 0, Stdout: "jobs-list"}},
		"kubectl get job my-job -n default":       {{ExitCode: 0, Stdout: `{"metadata":{"name":"my-job","labels":{"gcluster.google.com/workload":"my-job"}},"status":{"active":1}}`}},
		"kubectl describe job my-job -n default":  {{ExitCode: 0, Stdout: "job-desc"}},
		"kubectl describe service my-job":         {{ExitCode: 0, Stdout: "svc-desc"}},
		"kubectl get pods":                        {{ExitCode: 0, Stdout: "pods-list"}},
		"kubectl describe pods":                   {{ExitCode: 0, Stdout: "pods-desc"}},
	})
	orc := newTestK8sOrchestrator(mockExec, func(o *Orchestrator) {
		o.client.KubeconfigLoader = k8stest.StaticLoader(k8stest.KubeconfigWith("https://10.0.0.1:6443", nil, nil, k8stest.TestContext))
	})
	if err := orc.InspectCluster(orchestrator.InspectOptions{ClusterName: k8stest.TestContext, WorkloadName: "my-job", GKENamespace: "default", OutputPath: outFile}); err != nil {
		t.Fatalf("InspectCluster(JobSet NotFound) err = %v", err)
	}
	for _, call := range mockExec.Calls {
		if strings.Contains(call, "get jobset ") || strings.Contains(call, "get jobsets") || strings.Contains(call, "describe jobsets") {
			t.Errorf("InspectCluster must not query jobsets when /apis/jobset.x-k8s.io is NotFound: %q", call)
		}
	}
}

func TestOrchestratorInspectCluster_TPUSliceSectionAndNegativeCache(t *testing.T) {
	outFile := filepath.Join(t.TempDir(), "inspect.txt")
	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl version --client":                                               {{ExitCode: 0, Stdout: "v1.32"}},
		"kubectl config current-context":                                         {{ExitCode: 0, Stdout: k8stest.TestContext}},
		"kubectl get --raw /apis/" + TPUSliceAPIGroupVersion:                     {{ExitCode: 0, Stdout: "{}"}},
		"kubectl get " + TPUSliceResource + " -o wide":                           {{ExitCode: 0, Stdout: "NAME\nslice-1\n"}},
		"kubectl get --raw /apis/kueue.x-k8s.io":                                 {{ExitCode: 1, Stderr: "NotFound"}},
		"kubectl get --raw /apis/jobset.x-k8s.io":                                {{ExitCode: 0, Stdout: "{}"}},
		"kubectl get nodes -o wide":                                              {{ExitCode: 0, Stdout: "node-1"}},
		"kubectl describe nodes":                                                 {{ExitCode: 0, Stdout: "node-desc"}},
		"kubectl describe Deployment jobset-controller-manager -n jobset-system": {{ExitCode: 0, Stdout: "js-dep"}},
		"kubectl logs deployment/jobset-controller-manager -n jobset-system":     {{ExitCode: 0, Stdout: "js-logs"}},
		"kubectl get jobsets":                                                    {{ExitCode: 0, Stdout: "js-list"}},
		"kubectl get jobs":                                                       {{ExitCode: 0, Stdout: "jobs-list"}},
	})
	orc := newTestK8sOrchestrator(mockExec, func(o *Orchestrator) {
		o.client.KubeconfigLoader = k8stest.StaticLoader(k8stest.KubeconfigWith("https://10.0.0.1:6443", nil, nil, k8stest.TestContext))
	})
	if err := orc.InspectCluster(orchestrator.InspectOptions{ClusterName: k8stest.TestContext, OutputPath: outFile}); err != nil {
		t.Fatalf("InspectCluster() err = %v", err)
	}
	raw, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "TPU Slices: All Slices") || !strings.Contains(string(raw), "slice-1") {
		t.Errorf("InspectCluster report missing TPU Slices section:\n%s", string(raw))
	}

	k8sNegExec := k8stest.NewMockExecutor(nil)
	k8sNeg := newTestK8sOrchestrator(k8sNegExec, func(o *Orchestrator) {
		o.client.KubeContext = "generic-ctx"
		o.client.Inventory = &Inventory{LabelScheme: SchemeGeneric, TPUSliceAPIPresent: false}
	})
	if k8sNeg.client.hasTPUSliceAPI() || len(k8sNegExec.Calls) != 0 {
		t.Errorf("negative inventory hasTPUSliceAPI() must return false with 0 calls, got %v", k8sNegExec.Calls)
	}
}

func TestOpenInspectOutput_FilePermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file mode bits are not enforced on Windows")
	}

	t.Run("explicit OutputPath uses 0600", func(t *testing.T) {
		outPath := filepath.Join(t.TempDir(), "inspect.log")
		f, _, gotPath, err := OpenInspectOutput(orchestrator.InspectOptions{OutputPath: outPath}, ".log")
		if err != nil {
			t.Fatalf("OpenInspectOutput() err = %v", err)
		}
		_ = f.Close()
		info, err := os.Stat(gotPath)
		if err != nil {
			t.Fatalf("Stat(%s): %v", gotPath, err)
		}
		if got := info.Mode().Perm(); got != 0600 {
			t.Errorf("explicit inspect file mode = %04o, want 0600", got)
		}
	})

	t.Run("default cwd inspect file uses 0600", func(t *testing.T) {
		dir := t.TempDir()
		origWD, err := os.Getwd()
		if err != nil {
			t.Fatalf("Getwd(): %v", err)
		}
		if err := os.Chdir(dir); err != nil {
			t.Fatalf("Chdir(%s): %v", dir, err)
		}
		t.Cleanup(func() { _ = os.Chdir(origWD) })

		f, _, gotPath, err := OpenInspectOutput(orchestrator.InspectOptions{ClusterName: "my-cluster"}, ".log")
		if err != nil {
			t.Fatalf("OpenInspectOutput() err = %v", err)
		}
		_ = f.Close()
		info, err := os.Stat(gotPath)
		if err != nil {
			t.Fatalf("Stat(%s): %v", gotPath, err)
		}
		if got := info.Mode().Perm(); got != 0600 {
			t.Errorf("default inspect file mode = %04o, want 0600", got)
		}
	})
}

func TestOpenInspectOutput_OverwriteTightensPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file mode bits are not enforced on Windows")
	}
	outPath := filepath.Join(t.TempDir(), "existing-inspect.log")
	if err := os.WriteFile(outPath, []byte("old"), 0644); err != nil {
		t.Fatalf("WriteFile(%s): %v", outPath, err)
	}
	if err := os.Chmod(outPath, 0644); err != nil {
		t.Fatalf("Chmod(%s): %v", outPath, err)
	}
	f, _, gotPath, err := OpenInspectOutput(orchestrator.InspectOptions{OutputPath: outPath}, ".log")
	if err != nil {
		t.Fatalf("OpenInspectOutput(overwrite) err = %v", err)
	}
	_ = f.Close()
	info, err := os.Stat(gotPath)
	if err != nil {
		t.Fatalf("Stat(%s): %v", gotPath, err)
	}
	if got := info.Mode().Perm(); got != 0600 {
		t.Errorf("overwritten inspect file mode = %04o, want 0600", got)
	}
}
