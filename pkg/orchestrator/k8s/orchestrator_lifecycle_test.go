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
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/internal/k8stest"
	"hpc-toolkit/pkg/shell"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

func newTypeK8sInspectMockExecutor() *k8stest.MockExecutor {
	okDescribe := shell.CommandResult{ExitCode: 0, Stdout: "ok"}
	okWorkloads := shell.CommandResult{ExitCode: 0, Stdout: `{"items":[]}`}
	okLogs := shell.CommandResult{ExitCode: 0, Stdout: "controller ok"}
	okPod := shell.CommandResult{ExitCode: 0, Stdout: "workload-container\n"}
	okJobSet := shell.CommandResult{ExitCode: 0, Stdout: "\tFalse\tmain-job\n1 1\tworkload-container\n"}
	return k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl get --raw /apis/kueue.x-k8s.io":  {{ExitCode: 0, Stdout: "{}"}},
		"kubectl get --raw /apis/jobset.x-k8s.io": {{ExitCode: 0, Stdout: "{}"}},
		"kubectl get nodes -o wide":               {{ExitCode: 0, Stdout: "NAME STATUS\n"}},
		"kubectl get nodes -o json":               {{ExitCode: 0, Stdout: `{"items":[]}`}},
		"kubectl get pods -n ml-ns":               {okPod, okPod, okPod},
		"kubectl get jobsets -n ml-ns -o wide":    {{ExitCode: 0, Stdout: "NAME\n"}},
		"kubectl get jobs -l gcluster.google.com/workload,!jobset.sigs.k8s.io/jobset-name": {{ExitCode: 0, Stdout: "NAME\n"}},
		"kubectl get jobsets.jobset.x-k8s.io sample-job":                                   {okJobSet, okJobSet},
		"kubectl describe ": {okDescribe, okDescribe, okDescribe, okDescribe, okDescribe},
		"kubectl logs ":     {okLogs, okLogs, okLogs, okLogs},
		"kubectl get crd topologies.kueue.x-k8s.io": {{ExitCode: 1, Stderr: "NotFound"}},
		"kubectl get workloads ":                    {okWorkloads, okWorkloads, okWorkloads},
	})
}

func TestTypeK8s_ZeroGCloudAcrossLifecycle(t *testing.T) {
	var listHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		listHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"apiVersion":"jobset.x-k8s.io/v1alpha2","kind":"JobSetList","items":[]}`))
	}))
	t.Cleanup(srv.Close)

	cfg := clientcmdapi.NewConfig()
	cfg.Clusters["local-k8s"] = &clientcmdapi.Cluster{Server: srv.URL}
	cfg.Contexts["k8s-ctx"] = &clientcmdapi.Context{Cluster: "local-k8s", Namespace: "ml-ns"}
	cfg.CurrentContext = "k8s-ctx"

	rawOrc, err := orchestrator.NewJobOrchestrator(orchestrator.Detection{
		Type:        orchestrator.TypeK8s,
		KubeContext: "k8s-ctx",
		ClusterName: "local-k8s",
	})
	if err != nil {
		t.Fatalf("NewJobOrchestrator(TypeK8s) error = %v", err)
	}
	orc := rawOrc.(*Orchestrator)
	orc.client.KubeconfigLoader = k8stest.StaticLoader(cfg)

	mockExec := newTypeK8sInspectMockExecutor()
	orc.client.Executor = mockExec

	if loc, err := orc.Initialize("local-k8s", "", ""); err != nil || loc != "" {
		t.Fatalf("Initialize(TypeK8s) = (%q, %v), want ('', nil)", loc, err)
	}
	if err := orc.client.configureK8sContext("local-k8s"); err != nil || orc.client.KubeContext != "k8s-ctx" {
		t.Fatalf("ConfigureKubectl(TypeK8s) = (%v, %q), want (nil, \"k8s-ctx\")", err, orc.client.KubeContext)
	}
	assertTypeK8sListAndLogsZeroGCloud(t, orc, mockExec, &listHits)
	outPath := filepath.Join(t.TempDir(), "inspect.log")
	if err := orc.InspectCluster(orchestrator.InspectOptions{ClusterName: "local-k8s", OutputPath: outPath}); err != nil {
		t.Fatalf("InspectCluster(TypeK8s) error = %v", err)
	}
	assertTypeK8sInspectClean(t, mockExec, outPath)
	mockExec.AssertAllKubectlPinned(t, "k8s-ctx")

	assertInspectSanitizesClusterFilename(t, orc)
}

func assertTypeK8sListAndLogsZeroGCloud(t *testing.T, orc *Orchestrator, mockExec *k8stest.MockExecutor, listHits *atomic.Int32) {
	t.Helper()
	if jobs, err := orc.ListJobs(orchestrator.ListOptions{ClusterName: "local-k8s"}); err != nil || len(jobs) != 0 || listHits.Load() != 2 {
		t.Fatalf("ListJobs(TypeK8s) = (%v, %v), listHits=%d, want ([], nil, 2)", jobs, err, listHits.Load())
	}
	if out, err := orc.GetJobLogs("sample-job", orchestrator.LogsOptions{ClusterName: "local-k8s"}); err != nil || strings.TrimSpace(out) != "controller ok" {
		t.Fatalf("GetJobLogs(TypeK8s, Follow=false) = (%q, %v), want (\"controller ok\", nil)", out, err)
	}
	if _, err := orc.GetJobLogs("sample-job", orchestrator.LogsOptions{ClusterName: "local-k8s", Follow: true}); err != nil || len(mockExec.StreamCalls) != 1 {
		t.Fatalf("GetJobLogs(TypeK8s, Follow=true) = %v, streamCalls=%v, want nil and 1 stream call", err, mockExec.StreamCalls)
	}
}

func assertTypeK8sInspectClean(t *testing.T, mockExec *k8stest.MockExecutor, outPath string) {
	t.Helper()
	for _, call := range slices.Concat(mockExec.Calls, mockExec.StreamCalls) {
		if strings.HasPrefix(call, "gcloud") {
			t.Errorf("unexpected gcloud invocation in TypeK8s mode: %q", call)
		}
		if strings.Contains(call, "local-k8s-metadata") || strings.Contains(call, "local-k8s-resources") {
			t.Errorf("TypeK8s InspectCluster queried GKE-only blueprint ConfigMap: %q", call)
		}
	}
	if len(mockExec.Calls) == 0 {
		t.Fatalf("expected kubectl diagnostic commands during InspectCluster")
	}
	inspectBytes, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", outPath, err)
	}
	if strings.Contains(string(inspectBytes), "console.cloud.google.com") {
		t.Errorf("TypeK8s InspectCluster output must not emit broken Google Cloud Console URLs")
	}
	if strings.Contains(string(inspectBytes), "mock error:") {
		t.Errorf("TypeK8s InspectCluster output contained unmocked command failure:\n%s", string(inspectBytes))
	}
}

func assertInspectSanitizesClusterFilename(t *testing.T, orc *Orchestrator) {
	t.Helper()
	tmpDir := t.TempDir()
	t.Chdir(tmpDir)
	const eksARN = "arn:aws:eks:us-west-2:123456789012:cluster/prod-ml"
	cfg := clientcmdapi.NewConfig()
	cfg.Clusters[eksARN] = &clientcmdapi.Cluster{Server: "https://10.128.0.68:6443"}
	cfg.Contexts[eksARN] = &clientcmdapi.Context{Cluster: eksARN, Namespace: "ml-ns"}
	orc.client.KubeconfigLoader = k8stest.StaticLoader(cfg)
	orc.client.KubeContext = eksARN
	orc.client.KubeCluster = eksARN
	orc.client.ContextProber = func(string) (ProbeOutcome, string) { return ProbeOK, "" }
	orc.client.Executor = newTypeK8sInspectMockExecutor()

	if err := orc.InspectCluster(orchestrator.InspectOptions{ClusterName: eksARN}); err != nil {
		t.Fatalf("InspectCluster(EKS ARN default output) error = %v", err)
	}
	matches, err := filepath.Glob(filepath.Join(tmpDir, "gcluster-inspect-arn-aws-eks-us-west-2-123456789012-cluster-prod-ml-*.log"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("sanitized inspect output matches = %v (err=%v), want 1 file", matches, err)
	}
	inspectBytes, err := os.ReadFile(matches[0])
	if err != nil || strings.Contains(string(inspectBytes), "mock error:") {
		t.Fatalf("sanitized inspect output err=%v or contained mock error:\n%s", err, string(inspectBytes))
	}
}

func TestTypeK8s_ConfigureKubectlUnseeded(t *testing.T) {
	cfg := clientcmdapi.NewConfig()
	cfg.Clusters["local-k8s"] = &clientcmdapi.Cluster{Server: "https://10.128.0.68:6443"}
	cfg.Contexts["k8s-ctx"] = &clientcmdapi.Context{Cluster: "local-k8s", Namespace: "ml-ns"}
	cfg.CurrentContext = "k8s-ctx"

	orcUnseeded := newTestK8sOrchestrator(k8stest.NewMockExecutor(nil))
	orcUnseeded.client.KubeconfigLoader = k8stest.StaticLoader(cfg)
	if err := orcUnseeded.client.configureK8sContext("local-k8s"); err != nil || orcUnseeded.client.KubeContext != "k8s-ctx" {
		t.Errorf("ConfigureKubectl(unseeded TypeK8s) = (%v, %q), want (nil, \"k8s-ctx\")", err, orcUnseeded.client.KubeContext)
	}

	orcMissing := newTestK8sOrchestrator(k8stest.NewMockExecutor(nil))
	orcMissing.client.KubeconfigLoader = k8stest.StaticLoader(cfg)
	if err := orcMissing.client.configureK8sContext("unknown-cluster"); err == nil || !strings.Contains(err.Error(), "was not found") {
		t.Errorf("ConfigureKubectl(unknown-cluster) = %v, want context not found error", err)
	}

	orcEmpty := newTestK8sOrchestrator(k8stest.NewMockExecutor(nil))
	orcEmpty.client.KubeconfigLoader = k8stest.StaticLoader(clientcmdapi.NewConfig())
	if err := orcEmpty.client.configureK8sContext(""); err == nil || !strings.Contains(err.Error(), "no current-context configured") {
		t.Errorf("ConfigureKubectl(empty kubeconfig) = %v, want no current-context configured error", err)
	}

	danglingCfg := clientcmdapi.NewConfig()
	danglingCfg.CurrentContext = "deleted-ctx"
	orcDangling := newTestK8sOrchestrator(k8stest.NewMockExecutor(nil))
	orcDangling.client.KubeconfigLoader = k8stest.StaticLoader(danglingCfg)
	if err := orcDangling.client.configureK8sContext(""); err == nil || !strings.Contains(err.Error(), `"deleted-ctx"`) || !strings.Contains(err.Error(), "was not found") {
		t.Errorf("ConfigureKubectl(dangling current-context) = %v, want error naming \"deleted-ctx\"", err)
	}

	orcBadLoader := newTestK8sOrchestrator(k8stest.NewMockExecutor(nil))
	orcBadLoader.client.KubeconfigLoader = func() (*clientcmdapi.Config, error) { return nil, errors.New("load fault") }
	if err := orcBadLoader.client.configureK8sContext("local-k8s"); err == nil || !strings.Contains(err.Error(), "load fault") {
		t.Errorf("ConfigureKubectl(bad loader) = %v, want load fault error", err)
	}
}

func TestTypeK8s_ConfigureKubectlReResolutionSyncsDynamicClient(t *testing.T) {
	var hitsA, hitsB atomic.Int32
	emptyListBody := `{"apiVersion":"jobset.x-k8s.io/v1alpha2","kind":"JobSetList","items":[]}`
	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hitsA.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(emptyListBody))
	}))
	t.Cleanup(srvA.Close)
	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hitsB.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(emptyListBody))
	}))
	t.Cleanup(srvB.Close)

	cfg := clientcmdapi.NewConfig()
	cfg.Clusters["cluster-a"] = &clientcmdapi.Cluster{Server: srvA.URL}
	cfg.Clusters["cluster-b"] = &clientcmdapi.Cluster{Server: srvB.URL}
	cfg.Contexts["ctx-a"] = &clientcmdapi.Context{Cluster: "cluster-a", Namespace: "ns-a"}
	cfg.Contexts["ctx-b"] = &clientcmdapi.Context{Cluster: "cluster-b", Namespace: "ns-b"}

	rawOrc, err := orchestrator.NewJobOrchestrator(orchestrator.Detection{
		Type:        orchestrator.TypeK8s,
		KubeContext: "ctx-a",
		ClusterName: "cluster-a",
	})
	if err != nil {
		t.Fatalf("NewJobOrchestrator error = %v", err)
	}
	orc := rawOrc.(*Orchestrator)
	orc.client.Executor = k8stest.NewMockExecutor(nil)
	orc.client.KubeconfigLoader = k8stest.StaticLoader(cfg)

	if _, err := orc.ListJobs(orchestrator.ListOptions{ClusterName: "cluster-a"}); err != nil {
		t.Fatalf("ListJobs(cluster-a) error = %v", err)
	}
	if hitsA.Load() != 2 || hitsB.Load() != 0 {
		t.Fatalf("hits after cluster-a = (%d, %d), want (2, 0)", hitsA.Load(), hitsB.Load())
	}

	if _, err := orc.ListJobs(orchestrator.ListOptions{ClusterName: "cluster-b"}); err != nil {
		t.Fatalf("ListJobs(cluster-b) error = %v", err)
	}
	if hitsA.Load() != 2 || hitsB.Load() != 2 {
		t.Fatalf("hits after direct ListJobs(cluster-b) = (%d, %d), want (2, 2)", hitsA.Load(), hitsB.Load())
	}
	kc := orc.client.UsableKubeClient()
	if kc == nil {
		t.Fatal("usableKubeClient() after context switch = nil, want DefaultKubeClient bound to ctx-b")
	}
	if _, err := kc.ListJobSets("ns-b", ""); err != nil {
		t.Fatalf("usableKubeClient().ListJobSets(ns-b) error = %v", err)
	}
	if hitsA.Load() != 2 || hitsB.Load() != 3 {
		t.Fatalf("hits after cluster-b usableKubeClient = (%d, %d), want (2, 3)", hitsA.Load(), hitsB.Load())
	}
	assertUnseededClusterAndErrorInvalidation(t, cfg)
	assertInjectedDynamicClientPreserved(t, orc)
	assertSeededCurrentContextWinsOverCollidingContextName(t, emptyListBody)
}

func assertSeededCurrentContextWinsOverCollidingContextName(t *testing.T, emptyListBody string) {
	t.Helper()
	var hitsAdmin, hitsColliding atomic.Int32
	srvAdmin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hitsAdmin.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(emptyListBody))
	}))
	t.Cleanup(srvAdmin.Close)
	srvColliding := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hitsColliding.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(emptyListBody))
	}))
	t.Cleanup(srvColliding.Close)

	collidingCfg := clientcmdapi.NewConfig()
	collidingCfg.Clusters["prod"] = &clientcmdapi.Cluster{Server: srvAdmin.URL}
	collidingCfg.Clusters["other-clus"] = &clientcmdapi.Cluster{Server: srvColliding.URL}
	collidingCfg.Contexts["admin@prod"] = &clientcmdapi.Context{Cluster: "prod", Namespace: "ns-admin"}
	collidingCfg.Contexts["prod"] = &clientcmdapi.Context{Cluster: "other-clus", Namespace: "ns-other"}
	collidingCfg.CurrentContext = "admin@prod"

	det, err := (&orchestrator.Detector{
		Getenv:           func(k string) string { return map[string]string{shell.AirGappedEnvVar: "true"}[k] },
		KubeconfigLoader: k8stest.StaticLoader(collidingCfg),
	}).Detect("", "", "")
	if err != nil || det.Type != orchestrator.TypeK8s || det.KubeContext != "admin@prod" || det.ClusterName != "prod" {
		t.Fatalf("Detect() = (%+v, %v), want TypeK8s KubeContext=admin@prod ClusterName=prod", det, err)
	}
	rawOrc, err := orchestrator.NewJobOrchestrator(det)
	if err != nil {
		t.Fatalf("NewJobOrchestrator(det) error = %v", err)
	}
	orc := rawOrc.(*Orchestrator)
	orc.client.Executor = k8stest.NewMockExecutor(nil)
	orc.client.KubeconfigLoader = k8stest.StaticLoader(collidingCfg)

	if _, err := orc.ListJobs(orchestrator.ListOptions{ClusterName: det.ClusterName}); err != nil {
		t.Fatalf("ListJobs(%q) error = %v", det.ClusterName, err)
	}
	if hitsAdmin.Load() != 2 || hitsColliding.Load() != 0 {
		t.Fatalf("ListJobs(%q) hits = (admin=%d, colliding=%d), want (2, 0)", det.ClusterName, hitsAdmin.Load(), hitsColliding.Load())
	}
}

func assertUnseededClusterAndErrorInvalidation(t *testing.T, cfg *clientcmdapi.Config) {
	t.Helper()
	cfgWithCurrent := cfg.DeepCopy()
	cfgWithCurrent.CurrentContext = "ctx-a"

	rawOrc, err := orchestrator.NewJobOrchestrator(orchestrator.Detection{
		Type:        orchestrator.TypeK8s,
		KubeContext: "ctx-a",
	})
	if err != nil {
		t.Fatalf("NewJobOrchestrator(empty ClusterName) error = %v", err)
	}
	orc := rawOrc.(*Orchestrator)
	orc.client.Executor = k8stest.NewMockExecutor(nil)
	orc.client.KubeconfigLoader = k8stest.StaticLoader(cfgWithCurrent)

	if err := orc.client.configureK8sContext("cluster-b"); err != nil || orc.client.KubeContext != "ctx-b" || orc.client.KubeCluster != "cluster-b" {
		t.Fatalf("ConfigureKubectl(cluster-b with empty initial KubeCluster) = (%v, %q, %q), want (nil, ctx-b, cluster-b)", err, orc.client.KubeContext, orc.client.KubeCluster)
	}
	if orc.client.UsableKubeClient() == nil {
		t.Fatal("usableKubeClient() after cluster-b resolution = nil, want initialized client")
	}

	if err := orc.client.configureK8sContext("unknown-cluster"); err == nil || !strings.Contains(err.Error(), "was not found") {
		t.Fatalf("ConfigureKubectl(unknown-cluster) = %v, want error containing \"was not found\"", err)
	}
	if orc.client.DynClient != nil {
		t.Fatalf("dynClient after failed ConfigureKubectl = %v, want nil", orc.client.DynClient)
	}
	if orc.client.KubeContext != "" || orc.client.KubeCluster != "" {
		t.Fatalf("after failed ConfigureKubectl: kubeContext=%q KubeCluster=%q, want both empty", orc.client.KubeContext, orc.client.KubeCluster)
	}
	if kc := orc.client.UsableKubeClient(); kc != nil {
		t.Fatalf("usableKubeClient() after failed ConfigureKubectl = %v, want nil (must not fall back to CurrentContext)", kc)
	}
}

func assertInjectedDynamicClientPreserved(t *testing.T, orc *Orchestrator) {
	t.Helper()
	// SetDynamicClient marks dynClient unmanaged so test doubles survive context switches.
	injected := &k8stest.MockDynamicClient{}
	orc.client.SetDynamicClient(injected)
	if err := orc.client.configureK8sContext("cluster-a"); err != nil {
		t.Fatalf("ConfigureKubectl(cluster-a) with injected client error = %v", err)
	}
	gotDyn, err := orc.client.GetDynamicClient()
	if err != nil || gotDyn != injected {
		t.Fatalf("getDynamicClient() with injected client = (%v, %v), want (%v, nil)", gotDyn, err, injected)
	}
}

func TestTypeK8s_LogsAllPodsHintsAndBatchedStreamScaling(t *testing.T) {
	twelvePods := strings.Repeat("workload-container sidecar-a sidecar-b\n", 12)
	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl get pods": {
			{ExitCode: 0, Stdout: twelvePods},
			{ExitCode: 0, Stdout: twelvePods},
			{ExitCode: 0, Stdout: twelvePods},
			{ExitCode: 0, Stdout: twelvePods},
		},
		"kubectl get jobsets": {
			{ExitCode: 0, Stdout: "\tFalse\tmain-job\n12 1\n"},
			{ExitCode: 0, Stdout: "\tFalse\tmain-job\n12 1\n"},
			{ExitCode: 0, Stdout: "\tFalse\tmain-job\n12 1\n"},
			{ExitCode: 0, Stdout: "\tFalse\tmain-job\n12 1\n"},
		},
		"kubectl logs": {
			{ExitCode: 0, Stdout: "rank-0 log line\n"},
			{ExitCode: 0, Stdout: "rank-0 log line\n"},
		},
	})
	orc := newTestK8sOrchestrator(mockExec)
	orc.client.KubeContext = "k8s ctx"
	orc.client.KubeCluster = "local-k8s"
	orc.client.KubeClient = &k8stest.MockKubeClient{Namespace: "ml-ns"}

	falseVal := false
	_, err := orc.GetJobLogs("big-job", orchestrator.LogsOptions{ClusterName: "local-k8s", MainOnly: &falseVal})
	wantSnapCmd := `kubectl --context "k8s ctx" logs -n ml-ns -l jobset.sigs.k8s.io/jobset-name=big-job --all-containers --prefix --max-log-requests=36 --tail=-1`
	if err == nil || strings.Contains(err.Error(), "console.cloud.google.com") || !strings.Contains(err.Error(), `"big-job"`) || !strings.Contains(err.Error(), wantSnapCmd) {
		t.Fatalf("GetJobLogs(MainOnly=false, Follow=false) = %v, want %q without Cloud Console URL", err, wantSnapCmd)
	}

	_, err = orc.GetJobLogs("big-job", orchestrator.LogsOptions{ClusterName: "local-k8s", MainOnly: &falseVal, Follow: true})
	wantFollowCmd := `kubectl --context "k8s ctx" logs -n ml-ns -l jobset.sigs.k8s.io/jobset-name=big-job --all-containers --prefix -f --max-log-requests=36 --tail=-1`
	if err == nil || strings.Contains(err.Error(), "console.cloud.google.com") || !strings.Contains(err.Error(), wantFollowCmd) {
		t.Fatalf("GetJobLogs(MainOnly=false, Follow=true) = %v, want %q", err, wantFollowCmd)
	}

	assertTypeK8sDefaultLogsInfoOutput(t, orc, wantSnapCmd, wantFollowCmd)
	assertTypeK8sBatchedSlowStartStreamScaling(t)
	mockExec.AssertAllKubectlPinned(t, "k8s ctx")
}

func assertTypeK8sDefaultLogsInfoOutput(t *testing.T, orc *Orchestrator, wantSnapCmd, wantFollowCmd string) {
	t.Helper()
	snapLogs, restoreLogs := logging.CaptureForTesting(t)
	defer restoreLogs()
	if _, err := orc.GetJobLogs("big-job", orchestrator.LogsOptions{ClusterName: "local-k8s"}); err != nil {
		t.Fatalf("GetJobLogs(MainOnly=nil, Follow=false) error = %v", err)
	}
	if _, err := orc.GetJobLogs("big-job", orchestrator.LogsOptions{ClusterName: "local-k8s", Follow: true}); err != nil {
		t.Fatalf("GetJobLogs(MainOnly=nil, Follow=true) error = %v", err)
	}
	infoOut, _ := snapLogs()
	for _, want := range []string{wantSnapCmd, wantFollowCmd} {
		if !strings.Contains(infoOut, want) {
			t.Errorf("captured info logs missing %q; got:\n%s", want, infoOut)
		}
	}
	if strings.Contains(infoOut, "console.cloud.google.com") {
		t.Errorf("captured info logs contained Cloud Console URL:\n%s", infoOut)
	}
}

func assertTypeK8sBatchedSlowStartStreamScaling(t *testing.T) {
	t.Helper()
	// Verify both JobSet container counting and live-pod ceiling fallback when only 2 of 12 pods are scheduled.
	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl get pods": {
			{ExitCode: 0, Stdout: "c1 c2 c3\nc1 c2 c3\n"},
		},
		"kubectl get jobsets": {
			{ExitCode: 0, Stdout: "\tFalse\tpathways-head\n1 1\tc1 c2\n1 11\tc1 c2 c3\n"},
		},
	})
	orc := newTestK8sOrchestrator(mockExec)
	orc.client.KubeContext = "k8s-ctx"
	orc.client.KubeCluster = "local-k8s"
	orc.client.KubeClient = &k8stest.MockKubeClient{Namespace: "ml-ns"}

	falseVal := false
	_, err := orc.GetJobLogs("batched-job", orchestrator.LogsOptions{ClusterName: "local-k8s", MainOnly: &falseVal, Follow: true})
	want := "kubectl --context k8s-ctx logs -n ml-ns -l jobset.sigs.k8s.io/jobset-name=batched-job --all-containers --prefix -f --max-log-requests=35 --tail=-1"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("GetJobLogs(batched slow-start) = %v, want %q", err, want)
	}
}

func TestTypeK8s_CancelJobPinsContextAndZeroGCloud(t *testing.T) {
	var deletedPath atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodDelete {
			deletedPath.Store(r.URL.Path)
			_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"Status","status":"Success"}`))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/jobsets/job-1") {
			_, _ = w.Write([]byte(`{"apiVersion":"jobset.x-k8s.io/v1alpha2","kind":"JobSet","metadata":{"name":"job-1","namespace":"ml-ns"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"List","items":[]}`))
	}))
	t.Cleanup(srv.Close)

	cfg := clientcmdapi.NewConfig()
	cfg.Clusters["local-k8s"] = &clientcmdapi.Cluster{Server: srv.URL}
	cfg.Contexts["k8s-ctx"] = &clientcmdapi.Context{Cluster: "local-k8s", Namespace: "ml-ns"}

	rawOrc, err := orchestrator.NewJobOrchestrator(orchestrator.Detection{
		Type:        orchestrator.TypeK8s,
		KubeContext: "k8s-ctx",
		ClusterName: "local-k8s",
	})
	if err != nil {
		t.Fatalf("NewJobOrchestrator error = %v", err)
	}
	orc := rawOrc.(*Orchestrator)
	orc.client.KubeconfigLoader = k8stest.StaticLoader(cfg)
	mockExec := k8stest.NewMockExecutor(nil)
	orc.client.Executor = mockExec

	if err := orc.CancelJob("job-1", orchestrator.CancelOptions{ClusterName: "local-k8s"}); err != nil {
		t.Fatalf("CancelJob(TypeK8s) error = %v, want nil", err)
	}
	if got, _ := deletedPath.Load().(string); got != "/apis/jobset.x-k8s.io/v1alpha2/namespaces/ml-ns/jobsets/job-1" {
		t.Errorf("DELETE path = %q, want /apis/jobset.x-k8s.io/v1alpha2/namespaces/ml-ns/jobsets/job-1", got)
	}
	if len(mockExec.Calls) != 0 {
		t.Errorf("CancelJob(TypeK8s) unexpected subprocesses = %v, want 0", mockExec.Calls)
	}
}

func TestTypeK8s_InspectClusterFailsFastOnUnreachableOrUnauthorizedContext(t *testing.T) {
	cfg := clientcmdapi.NewConfig()
	cfg.Clusters["local-k8s"] = &clientcmdapi.Cluster{Server: "https://10.128.0.68:6443"}
	cfg.Contexts["k8s-ctx"] = &clientcmdapi.Context{Cluster: "local-k8s", Namespace: "ml-ns"}

	for _, tc := range []struct {
		name       string
		stderr     string
		wantSubstr string
	}{
		{
			name:       "unreachable_endpoint",
			stderr:     "Unable to connect to the server: dial tcp 10.128.0.68:6443: i/o timeout",
			wantSubstr: "unreachable",
		},
		{
			name:       "connection_refused_kubectl_rewrite",
			stderr:     "The connection to the server 127.0.0.1:6443 was refused - did you specify the right host or port?",
			wantSubstr: "unreachable",
		},
		{
			name:       "service_unavailable_503",
			stderr:     "Error from server (ServiceUnavailable): the server is currently unable to handle the request",
			wantSubstr: "unreachable",
		},
		{
			name:       "expired_credentials",
			stderr:     "error: You must be logged in to the server (Unauthorized)",
			wantSubstr: "authentication to Kubernetes context",
		},
		{
			name:       "expired_oidc_id_token",
			stderr:     "Unable to connect to the server: No valid id-token, and cannot refresh without refresh-token",
			wantSubstr: "authentication to Kubernetes context",
		},
		{
			name:       "missing_certificate_authority_file",
			stderr:     "error: unable to read certificate-authority /missing/ca.crt for local-k8s due to open /missing/ca.crt: no such file or directory",
			wantSubstr: "cannot verify Kubernetes context",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mockExec := k8stest.NewMockExecutor(nil)
			orc := newTestK8sOrchestrator(mockExec)
			probeCalls := 0
			orc.client.ContextProber = func(string) (ProbeOutcome, string) {
				probeCalls++
				return classifyProbeFailure(tc.stderr), tc.stderr
			}
			orc.client.KubeconfigLoader = k8stest.StaticLoader(cfg)
			orc.client.KubeContext = "k8s-ctx"
			orc.client.KubeCluster = "local-k8s"
			outPath := filepath.Join(t.TempDir(), "must-not-exist.log")

			err := orc.InspectCluster(orchestrator.InspectOptions{ClusterName: "local-k8s", OutputPath: outPath})
			if err == nil || !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Fatalf("InspectCluster(%s) = %v, want error containing %q", tc.name, err, tc.wantSubstr)
			}
			if _, statErr := os.Stat(outPath); !os.IsNotExist(statErr) {
				t.Errorf("InspectCluster(%s) created %s despite pre-flight failure", tc.name, outPath)
			}
			if probeCalls != 1 || len(mockExec.Calls) != 0 {
				t.Errorf("InspectCluster(%s) probeCalls=%d subprocess calls=%v, want 1 in-process probe and 0 subprocesses", tc.name, probeCalls, mockExec.Calls)
			}
		})
	}

	assertTypeK8sInspectProceedsOnForbiddenAndUnknownProbe(t, cfg)
}

func assertTypeK8sInspectProceedsOnForbiddenAndUnknownProbe(t *testing.T, cfg *clientcmdapi.Config) {
	t.Helper()
	for _, tc := range []struct {
		name     string
		stderr   string
		wantWarn bool
	}{
		{
			name:   "rbac_forbidden_on_version_proceeds",
			stderr: `Error from server (Forbidden): forbidden: User "dev" cannot get path "/version"`,
		},
		{
			name:     "unknown_probe_error_warns_and_proceeds",
			stderr:   "custom apiserver banner error",
			wantWarn: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mockExec := newTypeK8sInspectMockExecutor()
			orc := newTestK8sOrchestrator(mockExec)
			orc.client.ContextProber = func(string) (ProbeOutcome, string) {
				return classifyProbeFailure(tc.stderr), tc.stderr
			}
			orc.client.KubeconfigLoader = k8stest.StaticLoader(cfg)
			orc.client.KubeContext = "k8s-ctx"
			orc.client.KubeCluster = "local-k8s"
			outPath := filepath.Join(t.TempDir(), "inspect-ok.log")

			snapLogs, restoreLogs := logging.CaptureForTesting(t)
			defer restoreLogs()
			if err := orc.InspectCluster(orchestrator.InspectOptions{ClusterName: "local-k8s", OutputPath: outPath}); err != nil {
				t.Fatalf("InspectCluster(%s) error = %v, want nil", tc.name, err)
			}
			_, warnErrOut := snapLogs()
			if tc.wantWarn != strings.Contains(warnErrOut, "Could not verify Kubernetes context") {
				t.Errorf("InspectCluster(%s) warn output = %q, wantWarn=%v", tc.name, warnErrOut, tc.wantWarn)
			}
			if _, statErr := os.Stat(outPath); statErr != nil {
				t.Errorf("InspectCluster(%s) did not create %s: %v", tc.name, outPath, statErr)
			}
		})
	}
}

func TestConfigureClusterEnvironment_TypeK8sLocalQueueResolution(t *testing.T) {
	tests := []struct {
		name      string
		kueueOn   bool
		inQueue   string
		queues    []string
		listErr   error
		wantQueue string
		wantErr   string
	}{
		{
			name:      "zero_localqueues_omits_queue_label",
			kueueOn:   true,
			wantQueue: "",
		},
		{
			name:      "one_localqueue_auto_discovered",
			kueueOn:   true,
			queues:    []string{"team-lq"},
			wantQueue: "team-lq",
		},
		{
			name:    "explicit_missing_localqueue_fails_with_available_list",
			kueueOn: true,
			inQueue: "missing-q",
			queues:  []string{"team-lq"},
			wantErr: `LocalQueue "missing-q" does not exist in namespace "ml-ns" (available: team-lq)`,
		},
		{
			name:      "multiple_localqueues_defaults_to_default_local_queue",
			kueueOn:   true,
			queues:    []string{"custom-a", "default"},
			wantQueue: DefaultLocalQueue,
		},
		{
			name:      "forbidden_list_localqueues_omits_queue_label",
			kueueOn:   true,
			listErr:   apierrors.NewForbidden(KueueGVR(KueueAPIVersion, "localqueues").GroupResource(), "", errors.New("forbidden")),
			wantQueue: "",
		},
		{
			name:      "kueue_disabled_omits_explicit_queue",
			kueueOn:   false,
			inQueue:   "ignored-q",
			wantQueue: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mockExec := k8stest.NewMockExecutor(nil)
			orc := newTestK8sOrchestrator(mockExec)
			orc.client.Namespace = "ml-ns"
			orc.client.Addons = AddonPlan{Resolved: true, JobSetEnabled: true, KueueEnabled: tc.kueueOn}
			var lqObjs []unstructured.Unstructured
			for _, q := range tc.queues {
				lqObjs = append(lqObjs, testLocalQueueObject("ml-ns", q, q))
			}
			kc := &k8stest.MockKubeClient{
				Namespace: "ml-ns",
				Objects:   map[string][]unstructured.Unstructured{"localqueues": lqObjs},
				ListErrs:  map[string]error{"localqueues": tc.listErr},
			}
			orc.client.KubeClient = kc

			job := &orchestrator.JobDefinition{ClusterName: "k8s", KueueQueueName: tc.inQueue}
			err := orc.configureClusterEnvironment(job)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("configureClusterEnvironment() err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("configureClusterEnvironment() err = %v", err)
			}
			if job.KueueQueueName != tc.wantQueue {
				t.Errorf("KueueQueueName = %q, want %q", job.KueueQueueName, tc.wantQueue)
			}
			if len(kc.Applied) != 0 || len(commandsWithPrefix(mockExec, "kubectl apply")) != 0 {
				t.Errorf("must never apply ClusterQueue/LocalQueue in TypeK8s mode (applied=%d, shell=%v)", len(kc.Applied), mockExec.Calls)
			}
		})
	}
}

func TestK8sResourceResolution_NonTPUSubstringAndCustomTPUTypes(t *testing.T) {
	t.Parallel()
	orc := newTestK8sOrchestrator(nil, func(o *Orchestrator) {
		o.client.Inventory = &Inventory{
			LabelScheme: SchemeGeneric,
			PoolNames:   []string{"cpu-output", "bm-tpu", "custom-tpu-pool"},
			Pools: map[string]PoolCapacity{
				"cpu-output":      {MachineType: "output-worker", IsTPU: false, IsGPU: false, ReadyNodes: 2, AllocatableCPUMilli: 16000},
				"bm-tpu":          {MachineType: "bm-host", IsTPU: true, TPUType: "tpu7x", TPUsPerNode: 4, ReadyNodes: 2},
				"custom-tpu-pool": {MachineType: "custom-tpu-node", IsTPU: true, TPUType: "tpu-custom-a", TPUsPerNode: 4, ReadyNodes: 2},
			},
		}
	})

	cpuJob := orchestrator.JobDefinition{ComputeType: "output-worker", NumSlices: 1, NodesPerSlice: 2, NumNodesSpecified: true}
	cpuProf, err := orc.client.resolveK8sHardwareRequirements(&cpuJob)
	if err != nil {
		t.Fatalf("output-worker CPU pool rejected as TPU: %v", err)
	}
	if !cpuProf.IsCPUMachine || cpuProf.IsTPU || cpuJob.NodesPerSlice != 2 {
		t.Errorf("output-worker profile = %+v nodes=%d, want CPU with 2 nodes", cpuProf, cpuJob.NodesPerSlice)
	}

	bmJob := orchestrator.JobDefinition{ComputeType: "bm-host", Topology: "2x2x2", NumSlices: 1}
	bmProf, err := orc.client.resolveK8sHardwareRequirements(&bmJob)
	if err != nil {
		t.Fatalf("bm-host TPU pool err = %v", err)
	}
	if !bmProf.IsTPU || bmProf.CapacityCount != 4 || bmJob.NodesPerSlice != 2 {
		t.Errorf("bm-host profile = %+v nodes=%d, want TPU 4 chips/node, 2 nodes", bmProf, bmJob.NodesPerSlice)
	}

	customTPUJob := orchestrator.JobDefinition{ComputeType: "custom-tpu-node", Topology: "2x2x2", NumSlices: 1}
	customTPUProf, err := orc.client.resolveK8sHardwareRequirements(&customTPUJob)
	if err != nil {
		t.Fatalf("custom-tpu-node custom TPU pool err = %v", err)
	}
	if !customTPUProf.IsTPU || customTPUJob.NodesPerSlice != 2 {
		t.Errorf("custom-tpu-node profile = %+v nodes=%d, want TPU with 2 nodes", customTPUProf, customTPUJob.NodesPerSlice)
	}
}

func TestK8sResourceResolution_UnlabeledCPUAndPoolRanking(t *testing.T) {
	t.Parallel()
	// Unlabeled CPU worker (MachineType == "") auto-discovers cleanly without emitting an instance-type selector.
	unlabeledOrc := newTestK8sOrchestrator(nil, func(o *Orchestrator) {
		o.client.Inventory = &Inventory{
			LabelScheme: SchemeGeneric,
			CPUPoolCap:  &PoolCapacity{MachineType: "", ReadyNodes: 2, AllocatableCPUMilli: 8000},
			PoolNames:   []string{"cpu"},
			Pools: map[string]PoolCapacity{
				"cpu": {MachineType: "", ReadyNodes: 2, AllocatableCPUMilli: 8000},
			},
		}
	})
	job := orchestrator.JobDefinition{NumSlices: 1}
	prof, err := unlabeledOrc.client.resolveK8sHardwareRequirements(&job)
	if err != nil {
		t.Fatalf("unlabeled CPU auto-discovery err = %v", err)
	}
	if !prof.IsCPUMachine || prof.K8sPool == nil {
		t.Errorf("unlabeled CPU profile = %+v, want IsCPUMachine=true with K8sPool", prof)
	}
	sel, err := unlabeledOrc.buildNodeSelector(SchedulingOptions{}, job, prof)
	if err != nil || strings.Contains(sel, InstanceTypeLabel) {
		t.Errorf("unlabeled CPU nodeSelector = (%q, %v), must omit %s", sel, err, InstanceTypeLabel)
	}

	// Ready worker pool beats control-plane and unready pools for the same machine type.
	rankOrc := newTestK8sOrchestrator(nil, func(o *Orchestrator) {
		o.client.Inventory = &Inventory{
			LabelScheme: SchemeGeneric,
			PoolNames:   []string{"a-ctrl", "b-unready", "c-worker"},
			Pools: map[string]PoolCapacity{
				"a-ctrl":    {MachineType: "n2-standard-8", NodePoolName: "ctrl", IsControlPlane: true, ReadyNodes: 1},
				"b-unready": {MachineType: "n2-standard-8", NodePoolName: "down", ReadyNodes: 0},
				"c-worker":  {MachineType: "n2-standard-8", NodePoolName: "workers", ReadyNodes: 3},
			},
		}
	})
	picked, ok := rankOrc.client.findK8sPoolForRequest("", "n2-standard-8")
	if !ok || picked.NodePoolName != "workers" {
		t.Errorf("findK8sPoolForRequest = (%+v, %v), want workers pool", picked, ok)
	}

	// Empty PoolNames with inventory.TPU still resolves TPU shorthands.
	tpuFallbackOrc := newTestK8sOrchestrator(nil, func(o *Orchestrator) {
		o.client.Inventory = &Inventory{
			LabelScheme: SchemeTPUSlice,
			TPU:         &TPUInventory{TPUType: "v6e", MachineType: "ct6e-standard-4t", ChipsPerNode: 4},
		}
	})
	if got := tpuFallbackOrc.client.resolveK8sMachineType("v6e-8", nil); got != "ct6e-standard-4t" {
		t.Errorf("resolveK8sMachineType(v6e-8 with empty PoolNames) = %q, want ct6e-standard-4t", got)
	}
}

func TestResolveHardwareRequirements_TypeK8sCPUMemory(t *testing.T) {
	t.Parallel()
	cpuPool := PoolCapacity{
		AllocatableCPUMilli: 15800,
		MemMiBPerNode:       32768,
		ReadyNodes:          2,
	}
	gpuPool := PoolCapacity{
		MachineType:     "mi300x-node",
		IsGPU:           true,
		GPUsPerNode:     8,
		GPUResourceName: "amd.com/gpu",
		ReadyNodes:      1,
	}
	tpuPool := PoolCapacity{
		MachineType: "ct6e-standard-4t",
		IsTPU:       true,
		TPUType:     "v6e",
		TPUsPerNode: 4,
		Topologies:  []string{"2x2"},
		ReadyNodes:  1,
	}

	for _, tc := range []struct {
		name    string
		inv     *Inventory
		job     orchestrator.JobDefinition
		wantErr string
	}{
		{
			name: "unlabeled CPU pool accepts fractional --cpu and --memory without --compute-type",
			inv: &Inventory{
				LabelScheme: SchemeGeneric,
				CPUPoolCap:  &cpuPool,
				PoolNames:   []string{"cpu"},
				Pools:       map[string]PoolCapacity{"cpu": cpuPool},
			},
			job: orchestrator.JobDefinition{CPURequest: "4", MemoryRequest: "16Gi"},
		},
		{
			name: "unlabeled CPU pool rejects --cpu above node allocatable",
			inv: &Inventory{
				LabelScheme: SchemeGeneric,
				CPUPoolCap:  &cpuPool,
				PoolNames:   []string{"cpu"},
				Pools:       map[string]PoolCapacity{"cpu": cpuPool},
			},
			job:     orchestrator.JobDefinition{CPURequest: "16"},
			wantErr: "exceeds node allocatable CPU (15800m)",
		},
		{
			name: "unlabeled CPU pool rejects --memory above node allocatable",
			inv: &Inventory{
				LabelScheme: SchemeGeneric,
				CPUPoolCap:  &cpuPool,
				PoolNames:   []string{"cpu"},
				Pools:       map[string]PoolCapacity{"cpu": cpuPool},
			},
			job:     orchestrator.JobDefinition{MemoryRequest: "33Gi"},
			wantErr: "exceeds node allocatable memory (32768Mi (~32Gi))",
		},
		{
			name: "GPU pool rejects --cpu",
			inv: &Inventory{
				LabelScheme: SchemeGeneric,
				PoolNames:   []string{"mi300x-node"},
				Pools:       map[string]PoolCapacity{"mi300x-node": gpuPool},
			},
			job:     orchestrator.JobDefinition{ComputeType: "mi300x-node", CPURequest: "4"},
			wantErr: "not accelerator machine type",
		},
		{
			name: "TPU pool rejects --memory",
			inv: &Inventory{
				LabelScheme: SchemeGKE,
				TPUPoolCap:  &tpuPool,
				PoolNames:   []string{"ct6e-standard-4t"},
				Pools:       map[string]PoolCapacity{"ct6e-standard-4t": tpuPool},
			},
			job:     orchestrator.JobDefinition{ComputeType: "ct6e-standard-4t", Topology: "2x2", MemoryRequest: "16Gi"},
			wantErr: "not accelerator machine type",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			orc := newTestK8sOrchestrator(nil)
			orc.client.Inventory = tc.inv
			job := tc.job
			profile, err := orc.client.resolveK8sHardwareWithCPUValidation(&job)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("resolveHardwareRequirements() err = %v, want substring %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveHardwareRequirements() unexpected err: %v", err)
			}
			if !profile.IsCPUMachine || profile.AllocatableCPUMilli != 15800 {
				t.Errorf("got profile = %+v, want CPU profile with AllocatableCPUMilli=15800", profile)
			}
		})
	}
}

func TestRestConfig_PersistsRotatedOIDCTokensToKubeconfig(t *testing.T) {
	freshPayload := base64.RawURLEncoding.EncodeToString([]byte(`{"exp":4102444800}`))
	freshIDToken := "eyJhbGciOiJub25lIn0." + freshPayload + ".sig"

	var idpURL string
	idpSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/.well-known/openid-configuration" {
			_, _ = fmt.Fprintf(w, `{"issuer":%q,"token_endpoint":%q}`, idpURL, idpURL+"/token")
			return
		}
		_, _ = fmt.Fprintf(w, `{"access_token":"acc-2","token_type":"Bearer","refresh_token":"rotated-rt-2","id_token":%q}`, freshIDToken)
	}))
	t.Cleanup(idpSrv.Close)
	idpURL = idpSrv.URL

	var gotBearer atomic.Value
	apiSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBearer.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"apiVersion":"jobset.x-k8s.io/v1alpha2","kind":"JobSetList","items":[]}`))
	}))
	t.Cleanup(apiSrv.Close)

	idpCAPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: idpSrv.Certificate().Raw})
	cfg := clientcmdapi.NewConfig()
	cfg.Clusters["oidc-clus"] = &clientcmdapi.Cluster{Server: apiSrv.URL, InsecureSkipTLSVerify: true}
	cfg.AuthInfos["oidc-user"] = &clientcmdapi.AuthInfo{
		AuthProvider: &clientcmdapi.AuthProviderConfig{
			Name: "oidc",
			Config: map[string]string{
				"idp-issuer-url":                 idpSrv.URL,
				"client-id":                      "test-client",
				"refresh-token":                  "single-use-rt-1",
				"idp-certificate-authority-data": base64.StdEncoding.EncodeToString(idpCAPEM),
			},
		},
	}
	cfg.Contexts["oidc-ctx"] = &clientcmdapi.Context{Cluster: "oidc-clus", AuthInfo: "oidc-user", Namespace: "ml-ns"}
	cfg.CurrentContext = "oidc-ctx"

	raw, err := clientcmd.Write(*cfg)
	if err != nil {
		t.Fatal(err)
	}
	kcFile := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(kcFile, raw, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBECONFIG", kcFile)

	rawOrc, err := orchestrator.NewJobOrchestrator(orchestrator.Detection{
		Type:        orchestrator.TypeK8s,
		KubeContext: "oidc-ctx",
		ClusterName: "oidc-clus",
	})
	if err != nil {
		t.Fatalf("NewJobOrchestrator error = %v", err)
	}
	orc := rawOrc.(*Orchestrator)
	orc.client.Executor = k8stest.NewMockExecutor(nil)

	if _, err := orc.ListJobs(orchestrator.ListOptions{ClusterName: "oidc-clus"}); err != nil {
		t.Fatalf("ListJobs(OIDC) error = %v", err)
	}
	if got, _ := gotBearer.Load().(string); got != "Bearer "+freshIDToken {
		t.Errorf("API Authorization header = %q, want %q", got, "Bearer "+freshIDToken)
	}

	persisted, err := clientcmd.LoadFromFile(kcFile)
	if err != nil {
		t.Fatalf("LoadFromFile(%s): %v", kcFile, err)
	}
	persistedCfg := persisted.AuthInfos["oidc-user"].AuthProvider.Config
	if persistedCfg["refresh-token"] != "rotated-rt-2" || persistedCfg["id-token"] != freshIDToken {
		t.Fatalf("persisted OIDC config = %v, want rotated refresh-token=\"rotated-rt-2\" and refreshed id-token", persistedCfg)
	}
}
