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
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/internal/k8stest"
	"hpc-toolkit/pkg/shell"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

func newTestK8sOrchestrator(executor Executor, setup ...func(*Orchestrator)) *Orchestrator {
	o := NewOrchestrator()
	o.client.Executor = executor
	o.client.KubeClient = &k8stest.MockKubeClient{Namespace: "default"}
	// Never read the developer's real kubeconfig in unit tests.
	o.client.KubeconfigLoader = func() (*clientcmdapi.Config, error) { return clientcmdapi.NewConfig(), nil }
	o.client.ContextProber = func(string) (ProbeOutcome, string) { return ProbeOK, "" }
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
	if k8sOrc.client == nil || k8sOrc.client.ContextResolver == nil || k8sOrc.client.SkipTPUSliceProbe {
		t.Fatalf("K8s client should have default ContextResolver and SkipTPUSliceProbe=false: %+v", k8sOrc.client)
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
	if err := orc.ValidateClusterState(job); err != nil {
		t.Fatalf("ValidateClusterState() err = %v", err)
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
			opts, err := orc.PrepareManifestOptions(orchestrator.JobDefinition{
				WorkloadName:          "job-par",
				MachineType:           tc.machineType,
				UseParallelContainers: true,
				NumSlices:             1,
				NodesPerSlice:         1,
			}, "alpine:3.20", profile)
			if err != nil {
				t.Fatalf("PrepareManifestOptions() err = %v", err)
			}
			manifest, err := orc.GenerateJobSetManifest(opts, profile)
			if err != nil {
				t.Fatalf("GenerateJobSetManifest() err = %v", err)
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
	if err := orc.ApplyManifest(validManifest, outPath, "j1"); err != nil {
		t.Fatalf("ApplyManifest(dry-run) err = %v", err)
	}
	if raw, err := os.ReadFile(outPath); err != nil || string(raw) != validManifest {
		t.Fatalf("ApplyManifest(dry-run) wrote (%q, %v)", string(raw), err)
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
