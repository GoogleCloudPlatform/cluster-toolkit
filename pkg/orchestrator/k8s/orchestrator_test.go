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
	"context"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/internal/k8stest"
	"hpc-toolkit/pkg/shell"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	k8syaml "sigs.k8s.io/yaml"
)

func TestMain(m *testing.M) {
	// Scrub ambient GCLUSTER_* environment variables so developer shell settings
	// (e.g. GCLUSTER_LABEL_SCHEME=generic or GCLUSTER_DISABLE_JOBSET=1) do not
	// perturb package unit tests.
	for _, key := range []string{
		LabelSchemeEnvVar,
		DisableJobSetEnvVar,
		DisableKueueEnvVar,
		TelemetryImageEnvVar,
		"GCLUSTER_IMAGE_REPO",
		shell.AirGappedEnvVar,
	} {
		_ = os.Unsetenv(key)
	}
	shell.SetDefaultAirGapped(false)
	os.Exit(m.Run())
}

func newTestK8sOrchestrator(executor Executor, setup ...func(*Orchestrator)) *Orchestrator {
	o := NewOrchestrator()
	o.client.Executor = executor
	o.client.KubeClient = &k8stest.MockKubeClient{Namespace: "default"}
	// Never read the developer's real kubeconfig in unit tests.
	o.client.KubeconfigLoader = func() (*clientcmdapi.Config, error) { return clientcmdapi.NewConfig(), nil }
	o.client.ContextProber = func(string) (ProbeOutcome, string) { return ProbeOK, "" }
	o.client.LogsRetryInterval = time.Millisecond
	for _, fn := range setup {
		fn(o)
	}
	return o
}

func TestDetectedK8sOrchestratorConfiguresClient(t *testing.T) {
	t.Parallel()
	RegisterProviders()

	raw, err := orchestrator.NewJobOrchestrator(orchestrator.Detection{
		Type:        orchestrator.TypeK8s,
		KubeContext: "kind-dev",
		ClusterName: " dev ",
	})
	if err != nil {
		t.Fatalf("NewJobOrchestrator(TypeK8s) err = %v", err)
	}
	k8sOrc, ok := raw.(*Orchestrator)
	if !ok {
		t.Fatalf("NewJobOrchestrator(TypeK8s) returned %T, want *k8s.Orchestrator", raw)
	}
	if k8sOrc.client == nil || k8sOrc.client.ContextResolver == nil || !k8sOrc.client.EnableTPUSliceProbe {
		t.Fatalf("K8s client should have default ContextResolver and EnableTPUSliceProbe=true: %+v", k8sOrc.client)
	}
	if k8sOrc.client.KubeContext != "kind-dev" || k8sOrc.client.KubeCluster != "dev" {
		t.Errorf("Kubernetes (KubeContext, KubeCluster) = (%q, %q), want (kind-dev, dev)", k8sOrc.client.KubeContext, k8sOrc.client.KubeCluster)
	}
	k8sOrc.client.SetLocalQueueClusterQueue("default", "lq-1", "cq-1")
	k8sOrc.client.ResetContextCaches()
	if _, err := k8sOrc.client.LookupLocalQueueClusterQueue("lq-1", "default"); err == nil {
		t.Errorf("K8s orchestrator did not clear client Kueue caches on ResetContextCaches")
	}
}

func TestK8sJobCLIFlagsAndSubmissionLinks(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		kubeCluster, kubeContext, ns string
		clusterArg, nsArg            string
		want                         string
	}{
		{name: "nothing known", want: ""},
		{name: "explicit arguments win", kubeCluster: "kc", kubeContext: "ctx", ns: "default", clusterArg: " c1 ", nsArg: " team ", want: " --cluster c1 --gke-namespace team"},
		{name: "falls back to the selected cluster", kubeCluster: "kc", kubeContext: "ctx", want: " --cluster kc"},
		{name: "falls back to the context and namespace", kubeContext: "ctx", ns: "ml", want: " --cluster ctx --gke-namespace ml"},
	} {
		o := newTestK8sOrchestrator(nil, func(o *Orchestrator) {
			o.client.KubeCluster, o.client.KubeContext, o.client.Namespace = tc.kubeCluster, tc.kubeContext, tc.ns
		})
		if got := o.client.jobCLIFlags(tc.clusterArg, tc.nsArg); got != tc.want {
			t.Errorf("%s: jobCLIFlags() = %q, want %q", tc.name, got, tc.want)
		}
	}

	snap, restore := logging.CaptureForTesting(t)
	defer restore()
	o := newTestK8sOrchestrator(nil, func(o *Orchestrator) { o.client.KubeContext = "kind-dev" })
	o.printSubmissionLinks(orchestrator.JobDefinition{WorkloadName: "job-a", GKENamespace: "team"})
	infoLogs, _ := snap()
	want := "Workload 'job-a' submitted. Run 'gcluster job logs job-a --cluster kind-dev --gke-namespace team' to stream logs or 'gcluster job inspect --name job-a --cluster kind-dev --gke-namespace team' for diagnostics."
	if !strings.Contains(infoLogs, want) {
		t.Errorf("printSubmissionLinks() logged:\n%s\nwant a line containing:\n%s", infoLogs, want)
	}
	cmd := o.client.allPodsLogsCommand("ml", "t3-job", 10, true, true)
	if !strings.Contains(cmd, `"gcluster.google.com/workload=t3-job,batch.kubernetes.io/job-name=t3-job"`) || !strings.Contains(cmd, " -f ") {
		t.Errorf("allPodsLogsCommand(follow, batch) = %q", cmd)
	}
	if got, wantCancel := o.client.FormatCancelCommand("job-a", "", "ignored-loc", "ignored-proj", "team"), "gcluster job cancel job-a --cluster kind-dev --gke-namespace team"; got != wantCancel {
		t.Errorf("FormatCancelCommand() = %q, want %q", got, wantCancel)
	}
}

func TestOrchestrator_EnsureJobQueueCoverage(t *testing.T) {
	for _, tc := range []struct {
		name         string
		kueueEnabled bool
		job          orchestrator.JobDefinition
		profile      JobProfile
		lqErr        error
		cqCovered    []string
		wantCalls    int
		wantErr      string
	}{
		{
			name:         "unqueued submission with empty queue skips coverage check",
			kueueEnabled: true,
			job:          orchestrator.JobDefinition{CPURequest: "4"},
			profile:      JobProfile{IsCPUMachine: true},
			wantCalls:    0,
		},
		{
			name:         "403 Forbidden reading LocalQueue warns and skips ClusterQueue check",
			kueueEnabled: true,
			job:          orchestrator.JobDefinition{KueueQueueName: "my-lq", CPURequest: "4"},
			profile:      JobProfile{IsCPUMachine: true},
			lqErr:        apierrors.NewForbidden(KueueGVR(KueueAPIVersion, "localqueues").GroupResource(), "my-lq", errors.New("forbidden")),
			wantCalls:    1,
		},
		{
			name:         "empty ClusterQueue reports missing coverage without GKE reconciliation",
			kueueEnabled: true,
			job:          orchestrator.JobDefinition{KueueQueueName: "my-lq", CPURequest: "4", MemoryRequest: "8Gi"},
			profile:      JobProfile{IsCPUMachine: true},
			wantCalls:    2,
			wantErr:      "missing required resource coverage for 'cpu' and 'memory'",
		},
		{
			name:         "covered ClusterQueue passes",
			kueueEnabled: true,
			job:          orchestrator.JobDefinition{KueueQueueName: "my-lq", CPURequest: "4", MemoryRequest: "8Gi"},
			profile:      JobProfile{IsCPUMachine: true},
			cqCovered:    []string{"cpu", "memory"},
			wantCalls:    2,
		},
		{
			name:         "kueue disabled skips coverage check",
			kueueEnabled: false,
			job:          orchestrator.JobDefinition{KueueQueueName: "my-lq", CPURequest: "4"},
			profile:      JobProfile{IsCPUMachine: true},
			wantCalls:    0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kc := &k8stest.MockKubeClient{
				Namespace: "ml",
				GetCounts: map[string]int{},
				Objects: map[string][]unstructured.Unstructured{
					"localqueues":   {testLocalQueueObject("ml", "my-lq", "my-cq")},
					"clusterqueues": {testClusterQueueObject("my-cq", tc.cqCovered...)},
				},
			}
			if tc.lqErr != nil {
				kc.GetErrs = map[string]error{"localqueues/ml/my-lq": tc.lqErr}
			}
			orc := newTestK8sOrchestrator(k8stest.NewMockExecutor(nil), func(o *Orchestrator) {
				o.client.KubeClient = kc
				o.client.Namespace = "ml"
				o.client.Addons = AddonPlan{Resolved: true, JobSetEnabled: true, KueueEnabled: tc.kueueEnabled}
			})

			err := orc.ensureJobQueueCoverage(tc.job, tc.profile)
			gotCalls := kc.GetCounts["localqueues"] + kc.GetCounts["clusterqueues"]
			if gotCalls != tc.wantCalls {
				t.Errorf("KubeClient get calls = %d (%v), want %d", gotCalls, kc.GetCounts, tc.wantCalls)
			}
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("ensureJobQueueCoverage() err = %v, want substring %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ensureJobQueueCoverage() unexpected err: %v", err)
			}
		})
	}
}

func TestOrchestrator_ValidateClusterStateAndTier3Guard(t *testing.T) {
	kc := &k8stest.MockKubeClient{
		Namespace: "ml",
		Objects: map[string][]unstructured.Unstructured{
			"namespaces":                {k8stest.NamespaceObject("ml")},
			"customresourcedefinitions": {testCRDObject("jobsets.jobset.x-k8s.io"), testCRDObject(KueueCRDName)},
			"services":                  {testServiceObject("jobset-system", "jobset-webhook-service"), testServiceObject(kueueNamespace, "kueue-webhook-service")},
			"endpointslices":            {testEndpointSliceObject("jobset-system", "jobset-webhook-service", true, "10.0.0.1"), testEndpointSliceObject(kueueNamespace, "kueue-webhook-service", true, "10.0.0.2")},
			"deployments":               {testKueueDeploymentObject("v0.10.2", 1, 1)},
			"priorityclasses":           {testPriorityClassObject("high")},
		},
		FilterLabels: true,
	}
	mockExec := k8stest.NewMockExecutor(nil)
	orc := newTestK8sOrchestrator(mockExec, func(o *Orchestrator) {
		o.client.KubeClient = kc
		o.client.Namespace = "ml"
	})
	job := &orchestrator.JobDefinition{ClusterName: "k8s", GKENamespace: "ml", PriorityClassName: "high"}
	if err := orc.validateClusterState(job); err != nil {
		t.Fatalf("validateClusterState() err = %v", err)
	}
	if len(mockExec.Calls) != 0 {
		t.Errorf("older Kueue on TypeK8s must never be deleted or overwritten; calls=%v", mockExec.Calls)
	}

	// SchemeGKE multi-host TPU without JobSet requires single pinned gke-nodepool.
	t3Orc := newTestK8sOrchestrator(nil, func(o *Orchestrator) {
		o.client.Addons = AddonPlan{Resolved: true, JobSetEnabled: false}
		o.client.Inventory = &Inventory{LabelScheme: SchemeGKE}
	})
	if err := t3Orc.validateTier3Workload(&orchestrator.JobDefinition{NodesPerSlice: 2}, true); err == nil || !strings.Contains(err.Error(), GKENodePoolLabel) {
		t.Errorf("validateTier3Workload(SchemeGKE multi-host) = %v, want gke-nodepool pin error", err)
	}
	if err := t3Orc.validateTier3Workload(&orchestrator.JobDefinition{NodesPerSlice: 2, NodeConstraint: map[string]string{GKENodePoolLabel: "tpu-np"}}, true); err != nil {
		t.Errorf("validateTier3Workload(SchemeGKE pinned pool) = %v, want nil", err)
	}
}

type k8sTestAddonState int

const (
	k8sTestAddonMissing k8sTestAddonState = iota
	k8sTestAddonInstalled
	k8sTestAddonPartial
)

func makeK8sAddonMatrixKubeClient(jsState, kueueState k8sTestAddonState) *k8stest.MockKubeClient {
	objs := map[string][]unstructured.Unstructured{
		"namespaces":      {k8stest.NamespaceObject("default")},
		"priorityclasses": {testPriorityClassObject("high")},
	}
	var crds, endpoints, deps []unstructured.Unstructured
	switch jsState {
	case k8sTestAddonInstalled:
		crds = append(crds, testCRDObject("jobsets.jobset.x-k8s.io"))
		endpoints = append(endpoints, testEndpointSliceObject("jobset-system", "jobset-webhook-service", true, "10.0.0.2"))
	case k8sTestAddonPartial:
		crds = append(crds, testCRDObject("jobsets.jobset.x-k8s.io"))
	case k8sTestAddonMissing:
		endpoints = append(endpoints, testEndpointSliceObject("jobset-system", "jobset-webhook-service", true, "10.0.0.2"))
	}
	switch kueueState {
	case k8sTestAddonInstalled:
		crds = append(crds, testCRDObject(KueueCRDName))
		deps = append(deps, testKueueDeploymentObject("v0.16.0", 1, 1))
		endpoints = append(endpoints, testEndpointSliceObject("kueue-system", "kueue-webhook-service", true, "10.0.0.3"))
	case k8sTestAddonPartial:
		crds = append(crds, testCRDObject(KueueCRDName))
	case k8sTestAddonMissing:
		endpoints = append(endpoints, testEndpointSliceObject("kueue-system", "kueue-webhook-service", true, "10.0.0.3"))
	}
	if len(crds) > 0 {
		objs["customresourcedefinitions"] = crds
	}
	if len(deps) > 0 {
		objs["deployments"] = deps
	}
	if len(endpoints) > 0 {
		objs["endpointslices"] = endpoints
	}
	return &k8stest.MockKubeClient{
		Namespace:    "default",
		Objects:      objs,
		FilterLabels: true,
	}
}

type k8sAddonMatrixCase struct {
	name           string
	scheme         LabelScheme
	computeType    string
	jsState        k8sTestAddonState
	kueueState     k8sTestAddonState
	interactive    bool
	promptAnswers  []string
	promptEOF      bool
	connected      bool
	dryRun         bool
	wantErr        string
	wantJobSet     bool
	wantKueue      bool
	wantPrompts    int
	wantProbes     int
	wantApplyCount int
}

func runK8sAddonMatrixCase(t *testing.T, tc k8sAddonMatrixCase) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Cleanup(func() { shell.SetDefaultAirGapped(false) })
	shell.SetDefaultAirGapped(false)
	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl auth can-i":     slices.Repeat([]shell.CommandResult{{ExitCode: 0, Stdout: "yes\n"}}, 12),
		"kubectl apply":          slices.Repeat([]shell.CommandResult{{ExitCode: 0, Stdout: "applied"}}, 8),
		"kubectl rollout status": slices.Repeat([]shell.CommandResult{{ExitCode: 0, Stdout: "rolled out"}}, 4),
		"kubectl delete -f":      slices.Repeat([]shell.CommandResult{{ExitCode: 0}}, 4),
	})
	probeCalls, promptCalls := 0, 0
	orc := newTestK8sOrchestrator(mockExec, func(o *Orchestrator) {
		o.client.KubeContext = "test-ctx"
		o.client.KubeClient = makeK8sAddonMatrixKubeClient(tc.jsState, tc.kueueState)
		o.client.HTTPClient = &mockHTTPClient{
			getFunc: func(string) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: addon-system\n")),
				}, nil
			},
		}
		if tc.scheme != "" {
			o.client.Inventory = &Inventory{LabelScheme: tc.scheme}
		}
		o.client.Connectivity = &ConnectivityChecker{
			Getenv: func(string) string { return "" },
			Probe: func(context.Context) bool {
				probeCalls++
				return tc.connected
			},
		}
		o.client.IsInteractiveFunc = func() bool { return tc.interactive }
		o.client.PromptLineFunc = func(string) (string, bool) {
			idx := promptCalls
			promptCalls++
			if tc.promptEOF || idx >= len(tc.promptAnswers) {
				return "", false
			}
			return tc.promptAnswers[idx], true
		}
	})

	err := orc.client.resolveClusterAddons(&orchestrator.JobDefinition{ClusterName: "test-cluster", ComputeType: tc.computeType}, tc.dryRun, AddonPolicy{})
	assertK8sAddonMatrixOutcome(t, tc, orc, mockExec, err, promptCalls, probeCalls)
}

func assertK8sAddonMatrixOutcome(t *testing.T, tc k8sAddonMatrixCase, orc *Orchestrator, mockExec *k8stest.MockExecutor, err error, promptCalls, probeCalls int) {
	t.Helper()
	if promptCalls != tc.wantPrompts || probeCalls != tc.wantProbes {
		t.Errorf("promptCalls=%d probeCalls=%d, want (%d, %d)", promptCalls, probeCalls, tc.wantPrompts, tc.wantProbes)
	}
	if tc.wantErr != "" {
		if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Fatalf("resolveClusterAddons() err = %v, want substring %q", err, tc.wantErr)
		}
		if got := len(commandsWithPrefix(mockExec, "kubectl apply")); got != 0 {
			t.Errorf("kubectl apply called %d times on error case, want 0", got)
		}
		return
	}
	if err != nil {
		t.Fatalf("resolveClusterAddons() unexpected err = %v", err)
	}
	if orc.client.JobSetEnabled() != tc.wantJobSet || orc.client.KueueEnabled() != tc.wantKueue {
		t.Errorf("enabled = (jobset=%v, kueue=%v), want (%v, %v)", orc.client.JobSetEnabled(), orc.client.KueueEnabled(), tc.wantJobSet, tc.wantKueue)
	}
	if got := len(commandsWithPrefix(mockExec, "kubectl apply")); got != tc.wantApplyCount {
		t.Errorf("kubectl apply calls = %d, want %d (all calls: %v)", got, tc.wantApplyCount, mockExec.Calls)
	}
}

func TestResolveClusterAddons_PolicyMatrix_TypeK8s(t *testing.T) {
	cases := []k8sAddonMatrixCase{
		{
			name:    "partial_jobset_fails_fast_without_apply",
			jsState: k8sTestAddonPartial, kueueState: k8sTestAddonInstalled,
			interactive: true, connected: true, wantErr: "JobSet is only partly installed",
		},
		{
			name:    "partial_kueue_fails_fast_even_on_dry_run",
			jsState: k8sTestAddonInstalled, kueueState: k8sTestAddonPartial,
			dryRun: true, wantErr: "Kueue is only partly installed",
		},
		{
			name:   "tpu_slice_missing_kueue_silent_continue_zero_probe_zero_prompt",
			scheme: SchemeTPUSlice, computeType: "tpu7x", jsState: k8sTestAddonInstalled, kueueState: k8sTestAddonMissing,
			interactive: true, connected: true, wantJobSet: true, wantKueue: false,
		},
		{
			name:   "tpu_slice_cpu_workload_missing_kueue_prompts_normally",
			scheme: SchemeTPUSlice, computeType: "n2-standard-8", jsState: k8sTestAddonInstalled, kueueState: k8sTestAddonMissing,
			interactive: true, promptAnswers: []string{"2"}, connected: true,
			wantJobSet: true, wantKueue: false, wantPrompts: 1, wantProbes: 1,
		},
		{
			name:   "interactive_connected_k8s_both_missing_choice_continue_single_prompt",
			scheme: SchemeGeneric, jsState: k8sTestAddonMissing, kueueState: k8sTestAddonMissing,
			interactive: true, promptAnswers: []string{"invalid", "2"}, connected: true,
			wantJobSet: false, wantKueue: false, wantPrompts: 2, wantProbes: 1,
		},
		{
			name:   "interactive_connected_k8s_both_missing_choice_install",
			scheme: SchemeGeneric, jsState: k8sTestAddonMissing, kueueState: k8sTestAddonMissing,
			interactive: true, promptAnswers: []string{"1"}, connected: true,
			wantJobSet: true, wantKueue: true, wantPrompts: 1, wantProbes: 1, wantApplyCount: 3,
		},
		{
			name:   "interactive_prompt_eof_on_k8s_cancels_fail_closed",
			scheme: SchemeGeneric, jsState: k8sTestAddonMissing, kueueState: k8sTestAddonMissing,
			interactive: true, promptEOF: true, connected: true,
			wantErr: "canceled by user", wantPrompts: 1, wantProbes: 1,
		},
		{
			name:   "noninteractive_connected_k8s_missing_continues_with_zero_probes",
			scheme: SchemeGeneric, jsState: k8sTestAddonMissing, kueueState: k8sTestAddonMissing,
			interactive: false, connected: true,
			wantJobSet: false, wantKueue: false, wantProbes: 0,
		},
		{
			name:   "offline_probe_k8s_missing_continues_without_prompt_or_install",
			scheme: SchemeTPUSlice, jsState: k8sTestAddonMissing, kueueState: k8sTestAddonMissing,
			interactive: true, connected: false,
			wantJobSet: false, wantKueue: false, wantProbes: 1,
		},
		{
			name:   "dryrun_k8s_missing_continues_without_probe_or_prompt",
			scheme: SchemeGeneric, jsState: k8sTestAddonMissing, kueueState: k8sTestAddonMissing,
			interactive: true, connected: true, dryRun: true,
			wantJobSet: false, wantKueue: false, wantProbes: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runK8sAddonMatrixCase(t, tc)
		})
	}
}

func TestResolveClusterAddons_DisableEnvVars(t *testing.T) {
	t.Parallel()
	mockExec := k8stest.NewMockExecutor(nil)
	kc := &k8stest.MockKubeClient{
		Namespace:  "default",
		GetCounts:  map[string]int{},
		ListCounts: map[string]int{},
		GetErr:     errors.New("unexpected KubeClient GetResource"),
	}
	probeCalls := 0
	orc := newTestK8sOrchestrator(mockExec, func(o *Orchestrator) {
		o.client.KubeClient = kc
		o.client.Connectivity = &ConnectivityChecker{
			Getenv: func(k string) string {
				if k == DisableKueueEnvVar || k == DisableJobSetEnvVar {
					return "1"
				}
				return ""
			},
			Probe: func(context.Context) bool { probeCalls++; return true },
		}
	})

	if err := orc.client.resolveClusterAddons(&orchestrator.JobDefinition{ClusterName: "local"}, false, AddonPolicy{}); err != nil {
		t.Fatalf("resolveClusterAddons(disabled envs) err = %v", err)
	}
	if orc.client.JobSetEnabled() || orc.client.KueueEnabled() {
		t.Fatalf("expected both add-ons disabled, got jobset=%v kueue=%v", orc.client.JobSetEnabled(), orc.client.KueueEnabled())
	}
	if len(kc.GetCounts) != 0 || len(kc.ListCounts) != 0 || len(mockExec.Calls) != 0 || probeCalls != 0 {
		t.Fatalf("expected 0 API/kubectl/probe calls when disabled, got gets=%v lists=%v kubectl=%v probes=%d", kc.GetCounts, kc.ListCounts, mockExec.Calls, probeCalls)
	}
}

func TestValidateTier3Workload_StaticSliceReuseGuard(t *testing.T) {
	t.Parallel()
	readyInv := &Inventory{
		LabelScheme: SchemeTPUSlice,
		TPU:         &TPUInventory{TPUType: "tpu7x", MachineType: "tpu7x-standard-4t", DefaultSliceName: "ready-slice", Topology: "2x2x1", NodesPerSlice: 1, ChipsPerNode: 4},
		Slices: []SliceInfo{
			{Name: "pending-slice", TPUType: "tpu7x", Topology: "2x2x2", Ready: false, State: "CREATING", NodesPerSlice: 2},
			{Name: "ready-slice", TPUType: "tpu7x", Topology: "2x2x1", Ready: true, State: "READY", NodesPerSlice: 1},
		},
	}

	tests := []struct {
		name      string
		inv       *Inventory
		job       orchestrator.JobDefinition
		wantErr   string
		wantSlice string
	}{
		{
			name:    "rejects_multi_slice_without_jobset",
			inv:     readyInv,
			job:     orchestrator.JobDefinition{MachineType: "tpu7x-standard-4t", Topology: "2x2x1", NumSlices: 2},
			wantErr: "multi-slice workloads (--num-slices=2) require JobSet",
		},
		{
			name:      "allows_explicit_ready_slice_reuse",
			inv:       readyInv,
			job:       orchestrator.JobDefinition{MachineType: "tpu7x-standard-4t", Topology: "2x2x1", NumSlices: 1, NodeConstraint: map[string]string{tpuSliceNameLabel: "ready-slice"}},
			wantSlice: "ready-slice",
		},
		{
			name:    "rejects_explicit_non_ready_slice",
			inv:     readyInv,
			job:     orchestrator.JobDefinition{MachineType: "tpu7x-standard-4t", Topology: "2x2x2", NumSlices: 1, NodeConstraint: map[string]string{tpuSliceNameLabel: "pending-slice"}},
			wantErr: "is not READY",
		},
		{
			name:    "rejects_explicit_missing_slice",
			inv:     readyInv,
			job:     orchestrator.JobDefinition{MachineType: "tpu7x-standard-4t", Topology: "2x2x1", NumSlices: 1, NodeConstraint: map[string]string{tpuSliceNameLabel: "does-not-exist"}},
			wantErr: "cannot dynamically provision TPU slice",
		},
		{
			name:    "rejects_explicit_topology_mismatch",
			inv:     readyInv,
			job:     orchestrator.JobDefinition{MachineType: "tpu7x-standard-4t", Topology: "2x2x2", NumSlices: 1, NodeConstraint: map[string]string{tpuSliceNameLabel: "ready-slice"}},
			wantErr: "does not match slice",
		},
		{
			name:    "rejects_unnamed_slice_even_when_ready_slice_exists",
			inv:     readyInv,
			job:     orchestrator.JobDefinition{MachineType: "tpu7x-standard-4t", Topology: "2x2x1", NumSlices: 1},
			wantErr: "target an existing READY slice via --node-constraint tpu.google.com/slice-name=<ready-slice-name>",
		},
		{
			name:    "rejects_slice_inventory_unavailable_without_named_slice",
			inv:     &Inventory{LabelScheme: SchemeTPUSlice, ExplicitMode: true, SliceInventoryUnavailable: true},
			job:     orchestrator.JobDefinition{MachineType: "tpu7x-standard-4t", Topology: "2x2x1", NumSlices: 1},
			wantErr: "target an existing READY slice via --node-constraint tpu.google.com/slice-name=<ready-slice-name>",
		},
		{
			name:      "allows_slice_inventory_unavailable_with_named_slice",
			inv:       &Inventory{LabelScheme: SchemeTPUSlice, ExplicitMode: true, SliceInventoryUnavailable: true},
			job:       orchestrator.JobDefinition{MachineType: "tpu7x-standard-4t", Topology: "2x2x1", NumSlices: 1, NodeConstraint: map[string]string{tpuSliceNameLabel: "precreated-slice"}},
			wantSlice: "precreated-slice",
		},
		{
			name:    "rejects_nodes_200_slices_403_with_unknown_named_slice",
			inv:     &Inventory{LabelScheme: SchemeTPUSlice, ExplicitMode: false, SliceInventoryUnavailable: true},
			job:     orchestrator.JobDefinition{MachineType: "tpu7x-standard-4t", Topology: "2x2x1", NumSlices: 1, NodeConstraint: map[string]string{tpuSliceNameLabel: "precreated-slice"}},
			wantErr: "Slice objects could not be listed",
		},
		{
			name: "known_non_ready_slice_still_rejected_when_slice_inventory_unavailable",
			inv: &Inventory{
				LabelScheme:               SchemeTPUSlice,
				SliceInventoryUnavailable: true,
				Slices:                    []SliceInfo{{Name: "pending-slice", TPUType: "tpu7x", Topology: "2x2x1", Ready: false, State: "Provisioning"}},
			},
			job:     orchestrator.JobDefinition{MachineType: "tpu7x-standard-4t", Topology: "2x2x1", NumSlices: 1, NodeConstraint: map[string]string{tpuSliceNameLabel: "pending-slice"}},
			wantErr: "is not READY",
		},
		{
			name:    "rejects_nodes_403_slices_200_empty_with_unknown_named_slice",
			inv:     &Inventory{LabelScheme: SchemeTPUSlice, ExplicitMode: true, SliceInventoryUnavailable: false},
			job:     orchestrator.JobDefinition{MachineType: "tpu7x-standard-4t", Topology: "2x2x1", NumSlices: 1, NodeConstraint: map[string]string{tpuSliceNameLabel: "nonexistent-slice"}},
			wantErr: "cannot dynamically provision TPU slice",
		},
		{
			name:    "rejects_pipe_delimited_multi_slice_in_explicit_mode",
			inv:     &Inventory{LabelScheme: SchemeTPUSlice, ExplicitMode: true, SliceInventoryUnavailable: true},
			job:     orchestrator.JobDefinition{MachineType: "tpu7x-standard-4t", Topology: "2x2x1", NumSlices: 1, NodeConstraint: map[string]string{tpuSliceNameLabel: "slice-a|slice-b"}},
			wantErr: "cannot target multiple TPU slices",
		},
		{
			name: "explicit_mode_with_populated_slices_enforces_ready_validation",
			inv: &Inventory{
				LabelScheme:  SchemeTPUSlice,
				ExplicitMode: true,
				Slices:       []SliceInfo{{Name: "pending-slice", TPUType: "tpu7x", Topology: "2x2x1", Ready: false, State: "Provisioning"}},
			},
			job:     orchestrator.JobDefinition{MachineType: "tpu7x-standard-4t", Topology: "2x2x1", NumSlices: 1, NodeConstraint: map[string]string{tpuSliceNameLabel: "pending-slice"}},
			wantErr: "is not READY",
		},
		{
			name: "explicit_mode_with_populated_ready_slice_still_requires_explicit_constraint",
			inv: &Inventory{
				LabelScheme:  SchemeTPUSlice,
				ExplicitMode: true,
				Slices:       []SliceInfo{{Name: "ready-s", TPUType: "tpu7x", Topology: "2x2x1", Ready: true, NodesPerSlice: 1}},
			},
			job:     orchestrator.JobDefinition{MachineType: "tpu7x-standard-4t", Topology: "2x2x1", NumSlices: 1},
			wantErr: "target an existing READY slice via --node-constraint tpu.google.com/slice-name=<ready-slice-name>",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			orc := newTestK8sOrchestrator(nil, func(o *Orchestrator) {
				o.client.Inventory = tc.inv
				o.client.Addons = AddonPlan{Resolved: true, JobSetEnabled: false, KueueEnabled: false}
			})
			job := tc.job
			err := orc.validateTier3Workload(&job, true)
			if err == nil {
				_, err = orc.client.resolveAndValidateTPUSlices(&job)
			}
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("Tier-3 slice validation err = %v, want substring %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Tier-3 slice validation unexpected err = %v", err)
			}
			if got := job.NodeConstraint[tpuSliceNameLabel]; got != tc.wantSlice {
				t.Errorf("bound slice = %q, want %q", got, tc.wantSlice)
			}
		})
	}
}

func TestK8sParallelContainers_AlwaysSingleContainer(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		machineType string
		chips       int
		wantTPU     string
	}{
		{"k8s_tpu7x_1t", "tpu7x-standard-1t", 1, "1"},
		{"k8s_tpu7x_4t", "tpu7x-standard-4t", 4, "4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orc := newTestK8sOrchestrator(nil)
			profile := JobProfile{IsTPU: true, CapacityCount: tc.chips}
			opts, err := orc.prepareManifestOptions(orchestrator.JobDefinition{
				WorkloadName:          "job-par",
				MachineType:           tc.machineType,
				UseParallelContainers: true,
				NumSlices:             1,
				NodesPerSlice:         1,
			}, "alpine:3.20", profile)
			if err != nil {
				t.Fatalf("prepareManifestOptions() err = %v", err)
			}
			manifest, err := orc.generateJobSetManifest(opts, profile)
			if err != nil {
				t.Fatalf("generateJobSetManifest() err = %v", err)
			}
			wantTPU := `google.com/tpu: "` + tc.wantTPU + `"`
			if opts.ParallelContainers != 1 || !strings.Contains(manifest, wantTPU) {
				t.Errorf("got (ParallelContainers=%d, manifest=%q), want (1, containing %s)",
					opts.ParallelContainers, manifest, wantTPU)
			}
		})
	}
}

func TestOrchestrator_BuildContainerImageAndApplyManifest(t *testing.T) {
	orc := newTestK8sOrchestrator(nil)
	if img, err := orc.client.BuildContainerImage(orchestrator.JobDefinition{ImageName: "reg.local/app:v1"}); err != nil || img != "reg.local/app:v1" {
		t.Fatalf("BuildContainerImage(pre-existing) = (%q, %v)", img, err)
	}
	if img, err := orc.client.BuildContainerImage(orchestrator.JobDefinition{ImageName: "reg.local/app:v1", DryRunManifest: "out.yaml"}); err != nil || img != "reg.local/app:v1" {
		t.Fatalf("BuildContainerImage(dry-run pre-existing) = (%q, %v)", img, err)
	}
	if _, err := orc.client.BuildContainerImage(orchestrator.JobDefinition{}); err == nil || !strings.Contains(err.Error(), "--image or --base-image") {
		t.Fatalf("BuildContainerImage(empty) err = %v, want missing image error", err)
	}

	outPath := filepath.Join(t.TempDir(), "out.yaml")
	validManifest := "apiVersion: batch/v1\nkind: Job\nmetadata:\n  name: j1\nspec:\n  template:\n    spec:\n      restartPolicy: Never\n      containers:\n      - name: workload-container\n        image: alpine:3.20\n"
	if err := orc.applyManifest(validManifest, outPath, "j1"); err != nil {
		t.Fatalf("applyManifest(dry-run) err = %v", err)
	}
	if raw, err := os.ReadFile(outPath); err != nil || string(raw) != validManifest {
		t.Fatalf("applyManifest(dry-run) wrote (%q, %v)", string(raw), err)
	}
	envs := EnvVars{{Name: "A", Value: "1"}}
	if !envs.Has("A") || envs.Has("B") {
		t.Errorf("EnvVars.Has() failed")
	}
}

func TestResolveBuildTargetNamespace(t *testing.T) {
	t.Parallel()
	c := newTestClient(func(c *Client) {
		c.KubeClient = &k8stest.MockKubeClient{Namespace: "ctx-ns"}
	})
	if ns, err := c.resolveBuildTargetNamespace(" explicit-ns ", "c", "", "", false); err != nil || ns != "explicit-ns" {
		t.Fatalf("explicit ns = (%q, %v), want (explicit-ns, nil)", ns, err)
	}
	if ns, err := c.resolveBuildTargetNamespace("", "c", "", "", false); err != nil || ns != "ctx-ns" {
		t.Fatalf("context ns = (%q, %v), want (ctx-ns, nil)", ns, err)
	}
	cErr := newTestClient(func(c *Client) {
		c.KubeClient = &k8stest.MockKubeClient{ExplicitEmpty: true, Err: errors.New("no kubeconfig")}
	})
	if ns, err := cErr.resolveBuildTargetNamespace("", "c", "", "", true); err != nil || ns != "default" {
		t.Fatalf("dry-run fallback ns = (%q, %v), want (default, nil)", ns, err)
	}
	if _, err := cErr.resolveBuildTargetNamespace("", "c", "", "", false); err == nil || !strings.Contains(err.Error(), "failed to resolve target namespace for image build") {
		t.Fatalf("live error = %v, want wrapped error", err)
	}
}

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
	if err != nil || strings.Contains(sel, corev1.LabelInstanceTypeStable) {
		t.Errorf("unlabeled CPU nodeSelector = (%q, %v), must omit %s", sel, err, corev1.LabelInstanceTypeStable)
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
	if sel[corev1.LabelInstanceTypeStable] != "a3-highgpu-8g" || sel[nvidiaGPUProductLabel] != "NVIDIA-H100-80GB-HBM3" {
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
		NodeAffinityLabels: map[string]string{corev1.LabelInstanceTypeStable: "a2-highgpu-8g|a2-ultragpu-8g"},
	}
	err := tpuSliceOrc.applyPlatformNodeSelectorLabels(sel, schedOpts, JobProfile{K8sPool: &gpuPool}, "nvidia-a100-80gb", "", "a2-highgpu-8g", false, true, false)
	if err != nil {
		t.Fatalf("applyPlatformNodeSelectorLabels(GPU on SchemeTPUSlice) err = %v", err)
	}
	if _, leaked := sel[corev1.LabelInstanceTypeStable]; leaked {
		t.Errorf("nodeSelector leaked pipe-affinity key %s: %v", corev1.LabelInstanceTypeStable, sel)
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
	if cpuSel[corev1.LabelInstanceTypeStable] != "n2-standard-16" {
		t.Errorf("CPU on SchemeTPUSlice nodeSelector = %v, want %s=n2-standard-16", cpuSel, corev1.LabelInstanceTypeStable)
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
			want:    map[string]string{corev1.LabelInstanceTypeStable: "mi300x-bm", amdGPUProductLabel: "AMD_INSTINCT_MI300X"},
		},
		{
			name:    "amd_profile_resource_fallback",
			profile: JobProfile{K8sPool: &amdNoRes, GPUResourceName: "amd.com/gpu"},
			want:    map[string]string{corev1.LabelInstanceTypeStable: "mi300x-bm", amdGPUProductLabel: "AMD_INSTINCT_MI300X"},
		},
		{
			name:        "amd_uppercase_computetype_fallback",
			profile:     JobProfile{K8sPool: &amdNoRes},
			computeType: "AMD.COM/GPU",
			want:        map[string]string{corev1.LabelInstanceTypeStable: "mi300x-bm", amdGPUProductLabel: "AMD_INSTINCT_MI300X"},
		},
		{
			name:    "unknown_vendor_fails_closed",
			profile: JobProfile{K8sPool: &amdNoRes},
			want:    map[string]string{corev1.LabelInstanceTypeStable: "mi300x-bm"},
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

	inv, err := orc.client.discoverK8sInventory()
	if err != nil {
		t.Fatalf("discoverK8sInventory failed: %v", err)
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
	inv, err := orc.client.discoverK8sInventory()
	if err != nil {
		t.Fatalf("discoverK8sInventory failed: %v", err)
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
	opts, err := orc.prepareManifestOptions(orchestrator.JobDefinition{
		WorkloadName:       "tpu-sa-job",
		ComputeType:        "tpu7x-standard-4t",
		MachineType:        "tpu7x-standard-4t",
		ServiceAccountName: "my-sa",
		NumSlices:          1,
		NodesPerSlice:      1,
	}, "alpine:3.20", JobProfile{IsTPU: true, CapacityCount: 4})
	if err != nil {
		t.Fatalf("prepareManifestOptions() err = %v", err)
	}
	manifest, err := orc.generateJobSetManifest(opts, JobProfile{IsTPU: true, CapacityCount: 4})
	if err != nil {
		t.Fatalf("generateJobSetManifest() err = %v", err)
	}
	if !strings.Contains(manifest, "hostNetwork: true") {
		t.Errorf("TypeK8s TPU job with --service-account must keep hostNetwork=true:\n%s", manifest)
	}
}

func staticKubeconfigForContext(ctxName string) orchestrator.KubeconfigLoader {
	cfg := clientcmdapi.NewConfig()
	cfg.Clusters[ctxName] = &clientcmdapi.Cluster{Server: "https://10.0.0.1:6443"}
	cfg.AuthInfos[ctxName] = &clientcmdapi.AuthInfo{}
	cfg.Contexts[ctxName] = &clientcmdapi.Context{Cluster: ctxName, AuthInfo: ctxName, Namespace: "default"}
	cfg.CurrentContext = ctxName
	return k8stest.StaticLoader(cfg)
}

func TestClient_CurrentNamespaceTrimsWhitespace(t *testing.T) {
	c := NewClient(nil)
	c.KubeClient = &k8stest.MockKubeClient{Namespace: "ctx-default"}
	c.Namespace = "  team-ns  "
	if got, err := c.CurrentNamespace("c", "", ""); err != nil || got != "team-ns" {
		t.Fatalf("CurrentNamespace(padded) = (%q, %v), want (team-ns, nil)", got, err)
	}
	c.Namespace = "   "
	if got, err := c.CurrentNamespace("c", "", ""); err != nil || got != "ctx-default" {
		t.Fatalf("CurrentNamespace(whitespace-only) = (%q, %v), want (ctx-default, nil)", got, err)
	}
}

func TestOrchestrator_TrimsWhitespaceNamespace(t *testing.T) {
	kubeconfig := staticKubeconfigForContext("ctx-ns")

	// ListJobs trims opts.GKENamespace.
	kcList := &k8stest.MockKubeClient{Namespace: "default", ListNamespaces: map[string]string{}}
	orcList := newTestK8sOrchestrator(k8stest.NewMockExecutor(nil), func(o *Orchestrator) {
		o.client.KubeconfigLoader = kubeconfig
		o.client.KubeClient = kcList
	})
	if _, err := orcList.ListJobs(orchestrator.ListOptions{ClusterName: "ctx-ns", GKENamespace: "  team-ns  "}); err != nil {
		t.Fatalf("ListJobs() err = %v", err)
	}
	if orcList.client.Namespace != "team-ns" || kcList.ListNamespaces["jobs"] != "team-ns" {
		t.Errorf("ListJobs namespace = (%q, listed=%q), want (team-ns, team-ns)", orcList.client.Namespace, kcList.ListNamespaces["jobs"])
	}

	// CancelJob trims opts.GKENamespace.
	kcCancel := &k8stest.MockKubeClient{Namespace: "default"}
	orcCancel := newTestK8sOrchestrator(k8stest.NewMockExecutor(nil), func(o *Orchestrator) {
		o.client.KubeconfigLoader = kubeconfig
		o.client.KubeClient = kcCancel
	})
	if err := orcCancel.CancelJob("job-trim", orchestrator.CancelOptions{ClusterName: "ctx-ns", GKENamespace: "  team-ns  "}); err != nil {
		t.Fatalf("CancelJob() err = %v", err)
	}
	if orcCancel.client.Namespace != "team-ns" {
		t.Errorf("CancelJob client.Namespace = %q, want team-ns", orcCancel.client.Namespace)
	}

	// GetJobLogs trims opts.GKENamespace.
	mockLogsExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl get pods -n team-ns -l jobset.sigs.k8s.io/jobset-name=job-trim": {{ExitCode: 0, Stdout: "main\n"}},
		"kubectl logs -n team-ns -l jobset.sigs.k8s.io/jobset-name=job-trim":     {{ExitCode: 0, Stdout: "ok-logs\n"}},
	})
	orcLogs := newTestK8sOrchestrator(mockLogsExec, func(o *Orchestrator) {
		o.client.KubeconfigLoader = kubeconfig
	})
	logs, err := orcLogs.GetJobLogs("job-trim", orchestrator.LogsOptions{ClusterName: "ctx-ns", GKENamespace: "  team-ns  "})
	if err != nil || !strings.Contains(logs, "ok-logs") {
		t.Fatalf("GetJobLogs() = (%q, %v), want ok-logs", logs, err)
	}
	if orcLogs.client.Namespace != "team-ns" {
		t.Errorf("GetJobLogs client.Namespace = %q, want team-ns", orcLogs.client.Namespace)
	}

	// InspectCluster trims opts.GKENamespace.
	mockInspectExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl cluster-info": {{ExitCode: 0, Stdout: "Kubernetes control plane is running"}},
	})
	orcInspect := newTestK8sOrchestrator(mockInspectExec, func(o *Orchestrator) {
		o.client.KubeconfigLoader = kubeconfig
		o.client.KubeClient = &k8stest.MockKubeClient{Namespace: "default", ListNamespaces: map[string]string{}}
	})
	outPath := filepath.Join(t.TempDir(), "inspect.log")
	if err := orcInspect.InspectCluster(orchestrator.InspectOptions{
		ClusterName:  "ctx-ns",
		GKENamespace: "  team-ns  ",
		OutputPath:   outPath,
	}); err != nil {
		t.Fatalf("InspectCluster() err = %v", err)
	}
	if orcInspect.client.Namespace != "team-ns" {
		t.Errorf("InspectCluster client.Namespace = %q, want team-ns", orcInspect.client.Namespace)
	}
}

func TestOrchestrator_ValidateClusterState_PriorityClassBeforeAddons(t *testing.T) {
	kc := &k8stest.MockKubeClient{
		Namespace: "ml",
		GetCounts: map[string]int{},
		Objects: map[string][]unstructured.Unstructured{
			"namespaces": {k8stest.NamespaceObject("ml")},
			// Deliberately omit JobSet/Kueue CRDs and PriorityClass "missing-pc".
		},
	}
	promptCalled := false
	orc := newTestK8sOrchestrator(k8stest.NewMockExecutor(nil), func(o *Orchestrator) {
		o.client.KubeClient = kc
		o.client.Namespace = "ml"
		o.client.IsInteractiveFunc = func() bool { return true }
		o.client.PromptLineFunc = func(string) (string, bool) {
			promptCalled = true
			return "3", true
		}
	})

	err := orc.validateClusterState(&orchestrator.JobDefinition{
		ClusterName:       "k8s",
		GKENamespace:      "ml",
		PriorityClassName: "missing-pc",
	})
	if err == nil || !strings.Contains(err.Error(), "missing-pc") {
		t.Fatalf("validateClusterState() err = %v, want missing PriorityClass error", err)
	}
	if kc.GetCounts["customresourcedefinitions"] != 0 {
		t.Errorf("CRD probe ran %d times before PriorityClass failure, want 0", kc.GetCounts["customresourcedefinitions"])
	}
	if promptCalled {
		t.Errorf("add-on prompt must not trigger when PriorityClass validation fails")
	}
}

func newLiveSubmitTestOrc(withJobSet bool, dyn *k8stest.VersionTrackingDynamicClient, extraCmds map[string][]shell.CommandResult) (*Orchestrator, *k8stest.MockKubeClient, *k8stest.MockExecutor) {
	objs := map[string][]unstructured.Unstructured{
		"namespaces": {k8stest.NamespaceObject("ml")},
		"nodes": {makeNode("cpu-0", map[string]string{
			corev1.LabelInstanceTypeStable: "n2-standard-8",
		}, map[string]interface{}{"cpu": "8", "memory": "32Gi"}, true)},
	}
	if withJobSet {
		objs["customresourcedefinitions"] = []unstructured.Unstructured{testCRDObject("jobsets.jobset.x-k8s.io")}
		objs["services"] = []unstructured.Unstructured{testServiceObject("jobset-system", "jobset-webhook-service")}
		objs["endpointslices"] = []unstructured.Unstructured{testEndpointSliceObject("jobset-system", "jobset-webhook-service", true, "10.0.0.1")}
	}
	kc := &k8stest.MockKubeClient{
		Namespace:    "ml",
		Objects:      objs,
		FilterLabels: true,
	}
	cmds := map[string][]shell.CommandResult{
		"kubectl get --raw /apis/slice.tpu.google.com": {{ExitCode: 1, Stderr: "NotFound"}},
	}
	maps.Copy(cmds, extraCmds)
	mockExec := k8stest.NewMockExecutor(cmds)
	orc := newTestK8sOrchestrator(mockExec, func(o *Orchestrator) {
		o.client.KubeconfigLoader = staticKubeconfigForContext("live-ctx")
		o.client.KubeClient = kc
		o.client.DynClient = dyn
		o.client.IsInteractiveFunc = func() bool { return false }
	})
	return orc, kc, mockExec
}

func TestOrchestrator_SubmitJob_LiveTier2ConflictAndAwait(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	t.Run("conflict_rejected_before_apply", func(t *testing.T) {
		dyn := &k8stest.VersionTrackingDynamicClient{
			GetByGVR: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
				if gvr == JobSetGVR && ns == "ml" && name == "dup-job" {
					return &unstructured.Unstructured{Object: map[string]interface{}{
						"metadata": map[string]interface{}{"name": "dup-job", "namespace": "ml", "uid": "uid-1"},
						"status": map[string]interface{}{
							"conditions": []interface{}{
								map[string]interface{}{"type": "Completed", "status": "True"},
							},
						},
					}}, nil
				}
				return nil, apierrors.NewNotFound(gvr.GroupResource(), name)
			},
		}
		orc, kc, _ := newLiveSubmitTestOrc(true, dyn, nil)
		err := orc.SubmitJob(orchestrator.JobDefinition{
			WorkloadName: "dup-job",
			ClusterName:  "live-ctx",
			GKENamespace: "ml",
			ComputeType:  "n2-standard-8",
			CPURequest:   "2",
			ImageName:    "registry.local/train:v1",
			CommandToRun: "echo hi",
		})
		if err == nil || !strings.Contains(err.Error(), "already exists") {
			t.Fatalf("SubmitJob(conflict) err = %v, want conflict error", err)
		}
		if len(kc.Applied) != 0 {
			t.Errorf("conflicting submission applied %d objects, want 0", len(kc.Applied))
		}
	})

	t.Run("live_apply_and_await_completion", func(t *testing.T) {
		dyn := &k8stest.VersionTrackingDynamicClient{}
		orc, kc, mockExec := newLiveSubmitTestOrc(true, dyn, map[string][]shell.CommandResult{
			"kubectl get jobsets.jobset.x-k8s.io live-js -n ml": {{ExitCode: 0, Stdout: "Completed\tFalse\tmain\n1\t1\t1\n"}},
		})
		err := orc.SubmitJob(orchestrator.JobDefinition{
			WorkloadName:       "live-js",
			ClusterName:        "live-ctx",
			GKENamespace:       "ml",
			ComputeType:        "n2-standard-8",
			CPURequest:         "2",
			ImageName:          "registry.local/train:v1",
			CommandToRun:       "echo hi",
			AwaitJobCompletion: true,
			Timeout:            "5s",
		})
		if err != nil {
			t.Fatalf("SubmitJob(tier2 live) err = %v", err)
		}
		if len(kc.Applied) != 1 || kc.Applied[0].GVR != JobSetGVR || kc.Applied[0].Namespace != "ml" || kc.Applied[0].Object.GetName() != "live-js" {
			t.Fatalf("Applied = %+v, want single JobSet live-js in ml", kc.Applied)
		}
		if !slices.ContainsFunc(mockExec.Calls, func(c string) bool { return strings.Contains(c, "get jobsets.jobset.x-k8s.io live-js -n ml") }) {
			t.Errorf("AwaitCompletion did not poll JobSet status; calls=%v", mockExec.Calls)
		}
	})
}

func newTier3OwnerRefDynamicClient(appliedJob, appliedSvc *bool, patched *bool, patchBody *string) *k8stest.VersionTrackingDynamicClient {
	ownedObj := func(name, uid string) *unstructured.Unstructured {
		meta := map[string]interface{}{
			"name":      name,
			"namespace": "ml",
			"labels":    map[string]interface{}{WorkloadLabel: name},
		}
		if uid != "" {
			meta["uid"] = uid
		}
		return &unstructured.Unstructured{Object: map[string]interface{}{"metadata": meta}}
	}
	return &k8stest.VersionTrackingDynamicClient{
		GetByGVR: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
			if ns != "ml" || name != "live-t3" {
				return nil, apierrors.NewNotFound(gvr.GroupResource(), name)
			}
			if gvr == JobGVR && *appliedJob {
				return ownedObj(name, "job-uid-123"), nil
			}
			if gvr == ServiceGVR && *appliedSvc {
				return ownedObj(name, ""), nil
			}
			return nil, apierrors.NewNotFound(gvr.GroupResource(), name)
		},
		PatchByGVR: func(gvr schema.GroupVersionResource, ns, name string, pt k8stypes.PatchType, data []byte) (*unstructured.Unstructured, error) {
			if gvr == ServiceGVR && ns == "ml" && name == "live-t3" && pt == k8stypes.JSONPatchType {
				*patched = true
				*patchBody = string(data)
			}
			return &unstructured.Unstructured{}, nil
		},
	}
}

func TestOrchestrator_SubmitJob_LiveTier3OwnerRef(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var patched, appliedJob, appliedSvc bool
	var patchBody string
	dyn := newTier3OwnerRefDynamicClient(&appliedJob, &appliedSvc, &patched, &patchBody)
	batchJobJSON := `{"metadata":{"name":"live-t3","labels":{"` + WorkloadLabel + `":"live-t3"}},"spec":{"parallelism":1,"template":{"spec":{"containers":[{"name":"main"}]}}},"status":{"conditions":[{"type":"Complete","status":"True"}]}}`
	orc, kc, mockExec := newLiveSubmitTestOrc(false, dyn, map[string][]shell.CommandResult{
		"kubectl get job live-t3 -n ml -o json": {{ExitCode: 0, Stdout: batchJobJSON}},
	})
	var appliedGVRs []schema.GroupVersionResource
	kc.ApplyFunc = func(gvr schema.GroupVersionResource, _ string, _ *unstructured.Unstructured) error {
		appliedGVRs = append(appliedGVRs, gvr)
		switch gvr {
		case ServiceGVR:
			appliedSvc = true
		case JobGVR:
			appliedJob = true
		}
		return nil
	}

	err := orc.SubmitJob(orchestrator.JobDefinition{
		WorkloadName:       "live-t3",
		ClusterName:        "live-ctx",
		GKENamespace:       "ml",
		ComputeType:        "n2-standard-8",
		CPURequest:         "2",
		ImageName:          "registry.local/train:v1",
		CommandToRun:       "echo hi",
		AwaitJobCompletion: true,
		Timeout:            "5s",
	})
	if err != nil {
		t.Fatalf("SubmitJob(tier3 live) err = %v", err)
	}
	if len(appliedGVRs) != 2 || appliedGVRs[0] != ServiceGVR || appliedGVRs[1] != JobGVR {
		t.Fatalf("appliedGVRs = %+v, want [Service, Job]", appliedGVRs)
	}
	if !patched || !strings.Contains(patchBody, "job-uid-123") {
		t.Errorf("AttachBatchJobServiceOwnerRefWithTarget patch = (%v, %q), want JSON patch referencing job-uid-123", patched, patchBody)
	}
	if !slices.ContainsFunc(mockExec.Calls, func(c string) bool { return strings.Contains(c, "get job live-t3 -n ml -o json") }) {
		t.Errorf("AwaitCompletion did not poll batch/v1 Job status; calls=%v", mockExec.Calls)
	}
}

func TestOrchestrator_SubmitJob_LiveTier3PartialRollback(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	orc, kc, _ := newLiveSubmitTestOrc(false, &k8stest.VersionTrackingDynamicClient{}, nil)
	kc.ApplyFunc = func(gvr schema.GroupVersionResource, _ string, obj *unstructured.Unstructured) error {
		if gvr == ServiceGVR {
			kc.Objects["services"] = append(kc.Objects["services"], *obj.DeepCopy())
			return nil
		}
		if gvr == JobGVR {
			return errors.New("job admission denied")
		}
		return nil
	}

	err := orc.SubmitJob(orchestrator.JobDefinition{
		WorkloadName: "rollback-t3",
		ClusterName:  "live-ctx",
		GKENamespace: "ml",
		ComputeType:  "n2-standard-8",
		CPURequest:   "2",
		ImageName:    "registry.local/train:v1",
		CommandToRun: "echo hi",
	})
	if err == nil || !strings.Contains(err.Error(), "job admission denied") {
		t.Fatalf("SubmitJob(tier3 partial fail) err = %v, want job admission denied", err)
	}
	if !slices.Contains(kc.Deleted["services"], "rollback-t3") {
		t.Errorf("RollbackPartialBatchJobService did not delete partial headless Service; Deleted=%v", kc.Deleted)
	}
}

func TestK8sPackageImportBoundary(t *testing.T) {
	t.Parallel()
	list := func(format, pkg string) []string {
		t.Helper()
		out, err := exec.Command("go", "list", "-f", format, pkg).CombinedOutput()
		if err != nil {
			t.Fatalf("go list %s %s failed: %v\n%s", format, pkg, err, out)
		}
		return strings.Fields(string(out))
	}

	forbiddenDirect := []string{
		"hpc-toolkit/pkg/orchestrator/gke",
		"hpc-toolkit/pkg/config",
		"github.com/hashicorp/hcl",
		"github.com/zclconf/go-cty",
		"google.golang.org/api/",
		"cloud.google.com/go/",
	}
	for _, imp := range list(`{{join .Imports "\n"}}`, ".") {
		for _, prefix := range forbiddenDirect {
			if imp == prefix || strings.HasPrefix(imp, prefix) {
				t.Errorf("pkg/orchestrator/k8s must not import %q (matched forbidden %q)", imp, prefix)
			}
		}
	}
	for _, dep := range list(`{{join .Deps "\n"}}`, ".") {
		if dep == "hpc-toolkit/pkg/orchestrator/gke" || strings.HasPrefix(dep, "hpc-toolkit/pkg/orchestrator/gke/") {
			t.Errorf("pkg/orchestrator/k8s must not transitively depend on %q", dep)
		}
	}
	for _, dep := range list(`{{join .Deps "\n"}}`, "../../hardware") {
		if strings.Contains(dep, ".") {
			t.Errorf("pkg/hardware must be a zero-SDK stdlib leaf package, found dependency %q", dep)
		}
	}
}
