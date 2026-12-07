// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package gke

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/k8s"
	"hpc-toolkit/pkg/shell"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type mockExecutor struct {
	mu                 sync.Mutex
	executeCommandFunc func(name string, args ...string) shell.CommandResult
}

func (m *mockExecutor) ExecuteCommand(name string, args ...string) shell.CommandResult {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.executeCommandFunc != nil {
		return m.executeCommandFunc(name, args...)
	}
	return shell.CommandResult{ExitCode: 0}
}

func (m *mockExecutor) ExecuteCommandWithTimeout(_ time.Duration, name string, args ...string) shell.CommandResult {
	return m.ExecuteCommand(name, args...)
}

func (m *mockExecutor) ExecuteCommandStream(name string, args ...string) error {
	return nil
}

type mockHTTPClient struct {
	getFunc func(url string) (*http.Response, error)
}

func (m *mockHTTPClient) Get(url string) (*http.Response, error) {
	if m.getFunc != nil {
		return m.getFunc(url)
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(bytes.NewReader([]byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: mock-manifest\n"))),
	}, nil
}

func TestConfigureClusterEnvironment_AutoCreateQueues(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	origPrompt := shell.PromptYesNo
	t.Cleanup(func() { shell.PromptYesNo = origPrompt })
	shell.PromptYesNo = func(prompt string) bool { return true }

	mockExec := NewMockExecutor(nil)
	kc := &MockKubeClient{
		Namespace:  "default",
		GetCounts:  map[string]int{},
		ListCounts: map[string]int{},
	}
	orc := newTestGKEOrchestrator(mockExec)
	orc.kubeClient = kc
	orc.isInteractiveFunc = func() bool { return true }
	orc.capacity = ClusterCapacity{
		Flavors: map[string]FlavorCapacity{
			"flavor-default": {CPUs: 30},
		},
	}

	job := &orchestrator.JobDefinition{
		KueueQueueName: "default",
	}

	err := orc.configureClusterEnvironment(job)
	if err != nil {
		t.Fatalf("configureClusterEnvironment failed: %v", err)
	}

	if kc.GetCounts["localqueues"] != 1 || kc.GetCounts["clusterqueues"] != 1 || kc.ListCounts["resourceflavors"] != 1 {
		t.Errorf("unexpected KubeClient calls: gets=%v lists=%v", kc.GetCounts, kc.ListCounts)
	}
	assertAppliedKueueResources(t, kc.Applied, "default", false)
}

func assertAppliedKueueResources(t *testing.T, applied []appliedObject, wantLQNS string, wantPC bool) {
	t.Helper()
	counts := map[string]int{}
	for _, a := range applied {
		counts[a.GVR.Resource]++
		wantNS := ""
		if a.GVR.Resource == "localqueues" {
			wantNS = wantLQNS
		}
		if a.Namespace != wantNS {
			t.Errorf("applied %s namespace = %q, want %q", a.GVR.Resource, a.Namespace, wantNS)
		}
	}
	for _, res := range []string{"resourceflavors", "clusterqueues", "localqueues"} {
		if counts[res] == 0 {
			t.Errorf("missing expected applied %s (counts=%v)", res, counts)
		}
	}
	if wantPC && counts["priorityclasses"] == 0 {
		t.Errorf("missing expected applied priorityclasses (counts=%v)", counts)
	}
}

func TestCreateDefaultQueues_CustomNamespace(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	mockExec := NewMockExecutor(nil)
	kc := &MockKubeClient{
		Namespace:  "default",
		GetCounts:  map[string]int{},
		ListCounts: map[string]int{},
		ListErrs: map[string]error{
			"resourceflavors": apierrors.NewNotFound(kueueGVR(kueueAPIVersion, "resourceflavors").GroupResource(), ""),
		},
	}
	orc := newTestGKEOrchestrator(mockExec)
	orc.kubeClient = kc
	orc.capacity = ClusterCapacity{
		Flavors: map[string]FlavorCapacity{
			"flavor-default": {CPUs: 10},
		},
	}

	err := orc.createDefaultQueues("team-queue", "team-a")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if kc.ListCounts["resourceflavors"] == 0 || kc.GetCounts["clusterqueues"] != 1 {
		t.Errorf("expected resourceflavors list and clusterqueues get via KubeClient, got gets=%v lists=%v", kc.GetCounts, kc.ListCounts)
	}
	assertAppliedKueueResources(t, kc.Applied, "team-a", false)
	lqBytes, err := os.ReadFile(filepath.Join(home, ".gcluster", "generated", "local-queue.yaml"))
	if err != nil {
		t.Fatalf("failed to read generated local-queue.yaml: %v", err)
	}
	lqContent := string(lqBytes)
	if !strings.Contains(lqContent, "namespace: team-a") || !strings.Contains(lqContent, `name: "team-queue"`) {
		t.Errorf("generated local-queue.yaml missing custom namespace/name:\n%s", lqContent)
	}
}

func TestResolveKueueQueue(t *testing.T) {
	tests := []struct {
		name           string
		requestedName  string
		kubectlOutput  string
		wantName       string
		wantDiscovered bool
		wantErr        bool
	}{
		{
			name:           "User requested name",
			requestedName:  "custom-q",
			kubectlOutput:  "",
			wantName:       "custom-q",
			wantDiscovered: false,
			wantErr:        false,
		},
		{
			name:           "User requested name with resource path",
			requestedName:  "namespaces/default/localQueues/custom-q",
			kubectlOutput:  "",
			wantName:       "custom-q",
			wantDiscovered: false,
			wantErr:        false,
		},
		{
			name:          "User requested invalid RFC 1123 name (uppercase)",
			requestedName: "CustomQueue",
			kubectlOutput: "",
			wantName:      "",
			wantErr:       true,
		},
		{
			name:          "User requested invalid RFC 1123 name (underscore)",
			requestedName: "custom_q",
			kubectlOutput: "",
			wantName:      "",
			wantErr:       true,
		},
		{
			name:          "User requested invalid RFC 1123 name (starts with hyphen)",
			requestedName: "-custom-q",
			kubectlOutput: "",
			wantName:      "",
			wantErr:       true,
		},
		{
			name:          "User requested invalid RFC 1123 name (raw slash path)",
			requestedName: "custom/invalid/queue",
			kubectlOutput: "",
			wantName:      "",
			wantErr:       true,
		},
		{
			name:          "User requested invalid RFC 1123 name (ends with hyphen)",
			requestedName: "custom-q-",
			kubectlOutput: "",
			wantName:      "",
			wantErr:       true,
		},
		{
			name:          "User requested invalid RFC 1123 name (exceeds 253 characters)",
			requestedName: strings.Repeat("a", 254),
			kubectlOutput: "",
			wantName:      "",
			wantErr:       true,
		},
		{
			name:           "No queues found, fallback to default",
			requestedName:  "",
			kubectlOutput:  "",
			wantName:       "default",
			wantDiscovered: false,
			wantErr:        false,
		},
		{
			name:           "Single queue found, auto-discover",
			requestedName:  "",
			kubectlOutput:  "queue-1",
			wantName:       "queue-1",
			wantDiscovered: true,
			wantErr:        false,
		},
		{
			name:           "Multiple queues found, prefer default",
			requestedName:  "",
			kubectlOutput:  "multislice-queue default",
			wantName:       "default",
			wantDiscovered: true,
			wantErr:        false,
		},
		{
			name:           "Multiple queues found, fallback to multislice-queue",
			requestedName:  "",
			kubectlOutput:  "multislice-queue custom-q",
			wantName:       "multislice-queue",
			wantDiscovered: true,
			wantErr:        false,
		},
		{
			name:          "Multiple queues found without default or multislice-queue, hard fail",
			requestedName: "",
			kubectlOutput: "queue-1 queue-2",
			wantName:      "",
			wantErr:       true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var lqs []unstructured.Unstructured
			for _, name := range strings.Fields(tt.kubectlOutput) {
				lqs = append(lqs, testLocalQueueObject("default", name, name))
			}
			orc := newTestGKEOrchestrator(NewMockExecutor(nil))
			orc.kubeClient = &MockKubeClient{
				Namespace: "default",
				Objects:   map[string][]unstructured.Unstructured{"localqueues": lqs},
			}

			got, discovered, err := orc.resolveKueueQueue(tt.requestedName, "default")
			if (err != nil) != tt.wantErr {
				t.Fatalf("resolveKueueQueue() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				wantSub := "invalid queue name"
				if tt.requestedName == "" {
					wantSub = "multiple LocalQueues found"
				}
				if !strings.Contains(err.Error(), wantSub) {
					t.Errorf("resolveKueueQueue() error = %q, want containing %q", err.Error(), wantSub)
				}
			}
			if got != tt.wantName {
				t.Errorf("resolveKueueQueue() got = %v, want %v", got, tt.wantName)
			}
			if discovered != tt.wantDiscovered {
				t.Errorf("resolveKueueQueue() discovered = %v, want %v", discovered, tt.wantDiscovered)
			}
		})
	}
}

func TestCheckClusterQueueCoverage(t *testing.T) {
	tests := []struct {
		name         string
		jsonOutput   string
		getErr       error
		wantCoverage bool
		wantEmpty    bool
		wantErr      bool
	}{
		{
			name:         "Covers CPU and Memory",
			jsonOutput:   `{"spec":{"resourceGroups":[{"coveredResources":["cpu","memory"]}]}}`,
			wantCoverage: true,
			wantEmpty:    false,
		},
		{
			name:         "Only covers CPU",
			jsonOutput:   `{"spec":{"resourceGroups":[{"coveredResources":["cpu"]}]}}`,
			wantCoverage: false,
			wantEmpty:    false,
		},
		{
			name:         "Empty spec resourceGroups",
			jsonOutput:   `{"spec":{"resourceGroups":[]}}`,
			wantCoverage: false,
			wantEmpty:    true,
		},
		{
			name:         "Missing spec",
			jsonOutput:   `{}`,
			wantCoverage: false,
			wantEmpty:    true,
		},
		{
			name:       "Malformed resourceGroups",
			jsonOutput: `{"spec":{"resourceGroups":"not-a-slice"}}`,
			wantErr:    true,
		},
		{
			name:    "API error",
			getErr:  errors.New("error getting clusterqueue"),
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kc := &MockKubeClient{
				Namespace: "default",
				Objects:   map[string][]unstructured.Unstructured{},
				GetErr:    tt.getErr,
			}
			if tt.jsonOutput != "" {
				obj := testUnstructuredFromJSON(t, tt.jsonOutput)
				obj.SetName("default")
				kc.Objects["clusterqueues"] = []unstructured.Unstructured{obj}
			}
			orc := newTestGKEOrchestrator(NewMockExecutor(nil))
			orc.kubeClient = kc

			gotMissingCPU, gotMissingMem, gotEmpty, _, err := orc.checkClusterQueueCoverage("default", true, true)
			if (err != nil) != tt.wantErr {
				t.Fatalf("checkClusterQueueCoverage() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr && !strings.Contains(err.Error(), "resourceGroups") && !strings.Contains(err.Error(), "error getting clusterqueue") {
				t.Errorf("checkClusterQueueCoverage() unexpected error text: %v", err)
			}
			if !tt.wantErr {
				gotCoverage := !gotMissingCPU && !gotMissingMem
				if gotCoverage != tt.wantCoverage || gotEmpty != tt.wantEmpty {
					t.Errorf("checkClusterQueueCoverage() gotCoverage = %v (want %v), gotEmpty = %v (want %v)", gotCoverage, tt.wantCoverage, gotEmpty, tt.wantEmpty)
				}
			}
		})
	}
}

func TestGetClusterQueueName(t *testing.T) {
	tests := []struct {
		name    string
		specCQ  string
		getErr  error
		wantCQ  string
		wantErr bool
	}{
		{
			name:   "Explicit ClusterQueue name found",
			specCQ: "cq-custom",
			wantCQ: "cq-custom",
		},
		{
			name:   "Empty ClusterQueue name falls back to LocalQueue name",
			specCQ: "",
			wantCQ: "my-lq",
		},
		{
			name:    "API error",
			getErr:  errors.New("error"),
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kc := &MockKubeClient{
				Namespace: "default",
				GetErr:    tt.getErr,
				Objects: map[string][]unstructured.Unstructured{
					"localqueues": {testLocalQueueObject("default", "my-lq", tt.specCQ)},
				},
			}
			orc := newTestGKEOrchestrator(NewMockExecutor(nil))
			orc.kubeClient = kc

			got, err := orc.getClusterQueueName("my-lq", "default")
			if (err != nil) != tt.wantErr {
				t.Fatalf("getClusterQueueName() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr && tt.getErr != nil && !errors.Is(err, tt.getErr) {
				t.Errorf("getClusterQueueName() error = %v, want wrapped %v", err, tt.getErr)
			}
			if got != tt.wantCQ {
				t.Errorf("getClusterQueueName() got = %v, want %v", got, tt.wantCQ)
			}
		})
	}
}

func TestRenderClusterQueue(t *testing.T) {
	orc := &GKEOrchestrator{
		submissionSession: submissionSession{
			capacity: ClusterCapacity{
				Flavors: map[string]FlavorCapacity{
					"flavor-default": {
						CPUs:     100,
						MemoryGi: 400,
					},
					"flavor-gpu-test": {
						CPUs: 10,
						GPUs: 10,
					},
				},
			},
		},
	}

	bytes, err := orc.renderClusterQueue("cluster-queue")
	if err != nil {
		t.Fatalf("renderClusterQueue failed: %v", err)
	}

	output := string(bytes)

	if !strings.Contains(output, "nominalQuota: 100") {
		t.Errorf("expected nominalQuota: 100 for CPU, got %s", output)
	}
	if !strings.Contains(output, "nominalQuota: 400Gi") {
		t.Errorf("expected nominalQuota: 400Gi for Memory, got %s", output)
	}
	if !strings.Contains(output, "nominalQuota: 10") {
		t.Errorf("expected nominalQuota: 10 for GPU, got %s", output)
	}

	count := strings.Count(output, "coveredResources:")
	if count != 1 {
		t.Errorf("expected 1 coveredResources block, got %d. Output: %s", count, output)
	}
}

func TestRenderClusterQueue_Pathways(t *testing.T) {
	orc := &GKEOrchestrator{
		submissionSession: submissionSession{
			capacity: ClusterCapacity{
				Flavors: map[string]FlavorCapacity{
					"flavor-tpu": {
						CPUs:     100,
						MemoryGi: 400,
						TPUs:     8,
					},
					"pathways-flavor": {
						CPUs:     480,
						MemoryGi: 2000,
						TPUs:     0,
					},
				},
			},
		},
	}

	bytes, err := orc.renderClusterQueue("cluster-queue")
	if err != nil {
		t.Fatalf("renderClusterQueue failed: %v", err)
	}

	output := string(bytes)

	expectedSubstrings := []string{
		"nominalQuota: \"999999\"",
		"nominalQuota: 999999T",
		"nominalQuota: 8",
		"nominalQuota: 480",
		"nominalQuota: 2000Gi",
		"nominalQuota: 0",
		"name: flavor-tpu",
		"name: pathways-flavor",
	}
	for _, want := range expectedSubstrings {
		if !strings.Contains(output, want) {
			t.Errorf("expected %q in output, got %s", want, output)
		}
	}

	count := strings.Count(output, "coveredResources:")
	if count != 1 {
		t.Errorf("expected 1 coveredResources block for Pathways case (unified), got %d. Output: %s", count, output)
	}

	if strings.Index(output, "name: pathways-flavor") > strings.Index(output, "name: flavor-tpu") {
		t.Errorf("expected pathways-flavor before flavor-tpu in ClusterQueue flavors, got:\n%s", output)
	}
}

func TestRenderClusterQueue_Empty(t *testing.T) {
	orc := &GKEOrchestrator{
		submissionSession: submissionSession{capacity: ClusterCapacity{}},
	}

	bytes, err := orc.renderClusterQueue("cluster-queue")
	if err != nil {
		t.Fatalf("renderClusterQueue failed: %v", err)
	}

	output := string(bytes)

	if strings.Contains(output, "nominalQuota") {
		t.Errorf("expected no nominalQuota rendered when capacity is empty, got %s", output)
	}
}

func TestWaitForKueueWebhook_Success(t *testing.T) {
	rolloutCalls, applyCalls, deleteCalls := 0, 0, 0
	mock := &mockExecutor{
		executeCommandFunc: func(name string, args ...string) shell.CommandResult {
			cmd := name + " " + strings.Join(args, " ")
			if strings.Contains(cmd, "kubectl rollout status") {
				rolloutCalls++
			}
			if strings.Contains(cmd, "kubectl apply") {
				applyCalls++
			}
			if strings.Contains(cmd, "kubectl delete") {
				deleteCalls++
			}
			return shell.CommandResult{ExitCode: 0}
		},
	}
	kc := &MockKubeClient{
		ListCounts: map[string]int{},
		Objects: map[string][]unstructured.Unstructured{
			"endpointslices": {testEndpointSliceObject("kueue-system", "kueue-webhook-service", true, "10.4.1.3")},
		},
	}
	orc := &GKEOrchestrator{executor: mock, kubeClient: kc}

	if err := orc.waitForKueueWebhook(); err != nil {
		t.Fatalf("waitForKueueWebhook failed: %v", err)
	}
	if rolloutCalls != 1 || applyCalls != 1 || deleteCalls != 1 || kc.ListCounts["endpointslices"] != 1 {
		t.Errorf("waitForKueueWebhook calls = (rollout=%d apply=%d delete=%d endpointslices=%d), want (1, 1, 1, 1)", rolloutCalls, applyCalls, deleteCalls, kc.ListCounts["endpointslices"])
	}
}

func TestParseVersion(t *testing.T) {
	tests := []struct {
		version string
		major   int
		minor   int
		patch   int
		ok      bool
	}{
		{"v0.15.2", 0, 15, 2, true},
		{"v0.11.1", 0, 11, 1, true},
		{"v0.6.3", 0, 6, 3, true},
		{"1.2.3", 1, 2, 3, true},
		{"v1.2", 1, 2, 0, true},
		{"v0.16.6-some-random-suffix", 0, 16, 6, true},
		{"v0.16.6+build123", 0, 16, 6, true},
		{"v0.16.6-rc1+build123", 0, 16, 6, true},
		{"latest", 0, 0, 0, false},
		{"sha-abcdef12", 0, 0, 0, false},
		{"v1", 0, 0, 0, false},
		{"invalid", 0, 0, 0, false},
	}

	for _, tc := range tests {
		major, minor, patch, ok := parseVersion(tc.version)
		if major != tc.major || minor != tc.minor || patch != tc.patch || ok != tc.ok {
			t.Errorf("parseVersion(%s) = (%d, %d, %d, %v); want (%d, %d, %d, %v)", tc.version, major, minor, patch, ok, tc.major, tc.minor, tc.patch, tc.ok)
		}
	}

	orc := &GKEOrchestrator{}
	for _, nonSemver := range []string{"latest", "sha-abcdef12", "invalid", ""} {
		if orc.isVersionBelow(nonSemver, "v0.15.2") {
			t.Errorf("isVersionBelow(%q, v0.15.2) = true, want false (non-semver tags must not trigger destructive reinstall)", nonSemver)
		}
	}
	if !orc.isVersionBelow("v0.12.0", "v0.15.2") || orc.isVersionBelow("v0.16.0", "v0.15.2") {
		t.Errorf("isVersionBelow semver comparison regressed")
	}
}

func TestBuildKueueAddonProbe_NonSemverLogsOnce(t *testing.T) {
	// Non-semver Kueue tag logs once during probe construction, not on repeated needsKueueUpgrade calls.
	orc := &GKEOrchestrator{}
	dep := &appsv1.Deployment{
		Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "manager", Image: "registry.k8s.io/kueue/kueue:latest"}},
				},
			},
		},
	}
	snap, restore := logging.CaptureForTesting(t)
	defer restore()
	probe := orc.buildKueueAddonProbe(true, true, false, dep)
	for range 3 {
		if orc.needsKueueUpgrade(probe) {
			t.Errorf("needsKueueUpgrade(latest) = true, want false")
		}
	}
	restore()
	infoOut, _ := snap()
	if got := strings.Count(infoOut, "not a semantic version"); got != 1 {
		t.Errorf("non-semver log count = %d, want 1; logs:\n%s", got, infoOut)
	}
}

func TestCheckAndInstallKueue_ReinstallNeeded_LowVersion(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	origPrompt := shell.PromptYesNoDefaultNo
	t.Cleanup(func() { shell.PromptYesNoDefaultNo = origPrompt })
	shell.PromptYesNoDefaultNo = func(prompt string) bool { return true }

	deleteCalled := false
	mock := &mockExecutor{
		executeCommandFunc: func(name string, args ...string) shell.CommandResult {
			fullCmd := name + " " + strings.Join(args, " ")
			if strings.Contains(fullCmd, "kubectl delete crd") {
				deleteCalled = true
			}
			if strings.Contains(fullCmd, "auth can-i") {
				return shell.CommandResult{ExitCode: 0, Stdout: "yes"}
			}
			return shell.CommandResult{ExitCode: 0}
		},
	}

	orc := &GKEOrchestrator{
		executor:          mock,
		httpClient:        &mockHTTPClient{},
		isInteractiveFunc: func() bool { return true },
		kubeClient: &MockKubeClient{
			Objects: map[string][]unstructured.Unstructured{
				"customresourcedefinitions": {testCRDObject("clusterqueues.kueue.x-k8s.io")},
				"deployments":               {testKueueDeploymentObject("v0.12.0", 1, 1)},
				"endpointslices":            {testEndpointSliceObject("kueue-system", "kueue-webhook-service", true, "10.0.0.1")},
			},
		},
	}

	err := resolveKueueOnlyForTest(orc, "test-cluster")
	if err != nil {
		t.Fatalf("resolveKueueOnlyForTest failed: %v", err)
	}

	if !deleteCalled {
		t.Errorf("expected DeleteAllKueueResources to be called, but it wasn't")
	}
}

func TestEnsurePriorityClassesInstalled_Missing(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	kc := &MockKubeClient{
		Objects: map[string][]unstructured.Unstructured{
			"priorityclasses": {
				testPriorityClassObject("system-cluster-critical"),
				testPriorityClassObject("system-node-critical"),
			},
		},
	}

	orc := &GKEOrchestrator{
		executor:   NewMockExecutor(nil),
		kubeClient: kc,
	}

	if err := orc.EnsurePriorityClassesInstalled(); err != nil {
		t.Fatalf("EnsurePriorityClassesInstalled failed: %v", err)
	}

	if len(kc.Applied) == 0 {
		t.Fatalf("expected priority classes to be installed via in-process apply, got 0 applied objects")
	}
	for _, a := range kc.Applied {
		if a.GVR != priorityClassGVR || a.Namespace != "" {
			t.Errorf("applied PriorityClass = (gvr=%v, ns=%q), want cluster-scoped %v", a.GVR, a.Namespace, priorityClassGVR)
		}
	}
}

func TestEnsurePriorityClassesInstalled_Present(t *testing.T) {
	kc := &MockKubeClient{
		Objects: map[string][]unstructured.Unstructured{
			"priorityclasses": {
				testPriorityClassObject("system-cluster-critical"),
				testPriorityClassObject("system-node-critical"),
				testPriorityClassObject("low"),
			},
		},
	}

	orc := &GKEOrchestrator{
		executor:   NewMockExecutor(nil),
		kubeClient: kc,
	}

	if err := orc.EnsurePriorityClassesInstalled(); err != nil {
		t.Fatalf("EnsurePriorityClassesInstalled failed: %v", err)
	}

	if len(kc.Applied) != 0 {
		t.Errorf("expected priority classes to be skipped, got %d applied objects", len(kc.Applied))
	}
}

func TestHandleKueueReinstallation_UserDeclines(t *testing.T) {
	origPrompt := shell.PromptYesNo
	t.Cleanup(func() { shell.PromptYesNo = origPrompt })
	origPromptNo := shell.PromptYesNoDefaultNo
	t.Cleanup(func() { shell.PromptYesNoDefaultNo = origPromptNo })

	t.Run("installed_uses_default_no_and_warns_full_blast_radius", func(t *testing.T) {
		var capturedPrompt string
		shell.PromptYesNo = func(string) bool {
			t.Fatal("expected PromptYesNoDefaultNo for destructive reinstall")
			return false
		}
		shell.PromptYesNoDefaultNo = func(prompt string) bool {
			capturedPrompt = prompt
			return false
		}
		orc := &GKEOrchestrator{isInteractiveFunc: func() bool { return true }}
		err := orc.handleKueueReinstallation("v0.15.2", "Current Kueue version v0.14.0 is below target v0.15.2.", true)
		if err == nil || !strings.Contains(err.Error(), "user declined to re-install Kueue") {
			t.Fatalf("unexpected error: %v", err)
		}
		for _, want := range []string{
			"WARNING: This deletes all Kueue CRDs and custom resources across all namespaces",
			"ClusterQueues",
			"LocalQueues",
			"ResourceFlavors",
			"Topologies",
			"workloads",
			"kueue-controller-manager",
		} {
			if !strings.Contains(capturedPrompt, want) {
				t.Errorf("expected reinstall warning to contain %q, got prompt:\n%s", want, capturedPrompt)
			}
		}
	})

	t.Run("not_installed_omits_deletion_warning", func(t *testing.T) {
		var capturedPrompt string
		shell.PromptYesNo = func(prompt string) bool {
			capturedPrompt = prompt
			return false
		}
		shell.PromptYesNoDefaultNo = func(string) bool {
			t.Fatal("expected PromptYesNo for non-destructive fresh install")
			return false
		}
		orc := &GKEOrchestrator{isInteractiveFunc: func() bool { return true }}
		err := orc.handleKueueReinstallation("v0.15.2", "Kueue is not installed.", false)
		if err == nil || !strings.Contains(err.Error(), "user declined to install Kueue") {
			t.Fatalf("unexpected error: %v", err)
		}
		if strings.Contains(capturedPrompt, "deletes all") || strings.Contains(capturedPrompt, "WARNING:") {
			t.Errorf("fresh install prompt must not warn about deleting Kueue resources, got prompt:\n%s", capturedPrompt)
		}
	})
}

func TestHandleKueueReinstallation_InteractiveEmptyEnterDeclines(t *testing.T) {
	pipeRead, pipeWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pipeRead.Close() }()
	if _, err := pipeWrite.Write([]byte("\n")); err != nil {
		t.Fatal(err)
	}
	if err := pipeWrite.Close(); err != nil {
		t.Fatal(err)
	}
	origStdin := os.Stdin
	os.Stdin = pipeRead
	t.Cleanup(func() { os.Stdin = origStdin })

	deleteCalled := false
	orc := &GKEOrchestrator{
		isInteractiveFunc: func() bool { return true },
		executor: &mockExecutor{
			executeCommandFunc: func(name string, args ...string) shell.CommandResult {
				deleteCalled = true
				return shell.CommandResult{ExitCode: 0}
			},
		},
	}
	err = orc.handleKueueReinstallation("v0.15.2", "Current Kueue version v0.14.0 is below target v0.15.2.", true)
	if err == nil || !strings.Contains(err.Error(), "user declined to re-install Kueue") {
		t.Fatalf("handleKueueReinstallation(empty Enter) = %v, want declined error", err)
	}
	if deleteCalled {
		t.Fatal("empty Enter on [y/N] reinstall prompt must not execute kubectl commands")
	}
}

func TestHandleKueueReinstallation_NonInteractiveFailsFast(t *testing.T) {
	origPrompt := shell.PromptYesNo
	t.Cleanup(func() { shell.PromptYesNo = origPrompt })
	shell.PromptYesNo = func(string) bool {
		t.Fatal("PromptYesNo must not be called in non-interactive mode")
		return false
	}
	origPromptNo := shell.PromptYesNoDefaultNo
	t.Cleanup(func() { shell.PromptYesNoDefaultNo = origPromptNo })
	shell.PromptYesNoDefaultNo = func(string) bool {
		t.Fatal("PromptYesNoDefaultNo must not be called in non-interactive mode")
		return false
	}

	for _, tc := range []struct {
		name           string
		kueueInstalled bool
		reason         string
		wantSubstrs    []string
	}{
		{
			name:           "outdated_kueue_installed",
			kueueInstalled: true,
			reason:         "Current Kueue version v0.14.0 is below target v0.15.2.",
			wantSubstrs:    []string{"interactive terminal", "manually", disableKueueEnvVar + "=1"},
		},
		{
			name:           "kueue_not_installed",
			kueueInstalled: false,
			reason:         "Kueue is not installed.",
			wantSubstrs:    []string{"interactive terminal", "manually", disableKueueEnvVar + "=1"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			execCalled := false
			orc := &GKEOrchestrator{
				isInteractiveFunc: func() bool { return false },
				executor: &mockExecutor{
					executeCommandFunc: func(string, ...string) shell.CommandResult {
						execCalled = true
						return shell.CommandResult{ExitCode: 0}
					},
				},
			}
			err := orc.handleKueueReinstallation("v0.15.2", tc.reason, tc.kueueInstalled)
			if err == nil {
				t.Fatalf("handleKueueReinstallation(non-interactive) = nil, want error")
			}
			for _, want := range tc.wantSubstrs {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q missing substring %q", err.Error(), want)
				}
			}
			if execCalled {
				t.Fatal("non-interactive handleKueueReinstallation must not run kubectl")
			}
		})
	}
}

func TestEnsureLocalQueueExists_NonInteractiveFailsFast(t *testing.T) {
	origPrompt := shell.PromptYesNo
	t.Cleanup(func() { shell.PromptYesNo = origPrompt })
	shell.PromptYesNo = func(string) bool {
		t.Fatal("PromptYesNo must not be called in non-interactive mode")
		return false
	}

	t.Run("missing_default_queue", func(t *testing.T) {
		kc := &MockKubeClient{Namespace: "ml-ns"}
		orc := newTestGKEOrchestrator(&mockExecutor{})
		orc.kubeClient = kc
		orc.isInteractiveFunc = func() bool { return false }

		err := orc.ensureLocalQueueExists("default", "ml-ns", false, false)
		if err == nil {
			t.Fatal("ensureLocalQueueExists(non-interactive) = nil, want error")
		}
		for _, want := range []string{"non-interactive", "--queue <name>", disableKueueEnvVar + "=1"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q missing substring %q", err.Error(), want)
			}
		}
		if len(kc.Applied) != 0 {
			t.Errorf("non-interactive ensureLocalQueueExists must not apply queues, applied=%d", len(kc.Applied))
		}
	})

	t.Run("explicit_missing_queue_includes_available_queues", func(t *testing.T) {
		kc := &MockKubeClient{
			Namespace: "ml-ns",
			Objects: map[string][]unstructured.Unstructured{
				"localqueues": {testLocalQueueObject("ml-ns", "team-a", "cq-a")},
			},
		}
		orc := newTestGKEOrchestrator(&mockExecutor{})
		orc.kubeClient = kc
		orc.isInteractiveFunc = func() bool { return false }

		err := orc.ensureLocalQueueExists("missing-q", "ml-ns", false, true)
		if err == nil {
			t.Fatal("ensureLocalQueueExists(non-interactive explicit) = nil, want error")
		}
		for _, want := range []string{"missing-q", "team-a", "--queue <name>", disableKueueEnvVar + "=1"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q missing substring %q", err.Error(), want)
			}
		}
	})
}

func TestRenderClusterQueue_NAP(t *testing.T) {
	orc := &GKEOrchestrator{
		napEnabled: true,
		napLimits: map[string]int64{
			"cpu":            1000,
			"memory":         4000,
			"nvidia.com/gpu": 80,
		},
		submissionSession: submissionSession{
			capacity: ClusterCapacity{
				Flavors: map[string]FlavorCapacity{
					"flavor-default": {
						CPUs:     4,
						MemoryGi: 16,
					},
					"nvidia-tesla-a100": {
						GPUs: 2,
					},
				},
			},
		},
	}

	bytes, err := orc.renderClusterQueue("cluster-queue")
	if err != nil {
		t.Fatalf("renderClusterQueue failed: %v", err)
	}

	output := string(bytes)

	if !strings.Contains(output, "nominalQuota: 1000") {
		t.Errorf("expected nominalQuota: 1000 for CPU, got %s", output)
	}
	if !strings.Contains(output, "nominalQuota: 4000G") {
		t.Errorf("expected nominalQuota: 4000G for Memory, got %s", output)
	}
	if !strings.Contains(output, "nominalQuota: 80") {
		t.Errorf("expected nominalQuota: 80 for GPU, got %s", output)
	}
}

func TestCheckAndInstallKueue_PermissionDenied(t *testing.T) {
	mock := &mockExecutor{
		executeCommandFunc: func(name string, args ...string) shell.CommandResult {
			fullCmd := name + " " + strings.Join(args, " ")
			if strings.Contains(fullCmd, "auth can-i") {
				if strings.Contains(fullCmd, "clusterroles") {
					return shell.CommandResult{ExitCode: 0, Stdout: "no"}
				}
				return shell.CommandResult{ExitCode: 0, Stdout: "yes"}
			}
			return shell.CommandResult{ExitCode: 0}
		},
	}

	orc := &GKEOrchestrator{
		executor: mock,
		kubeClient: &MockKubeClient{
			Objects: map[string][]unstructured.Unstructured{
				"customresourcedefinitions": {testCRDObject("clusterqueues.kueue.x-k8s.io")},
				"deployments":               {testKueueDeploymentObject("v0.12.0", 1, 1)},
			},
		},
	}

	err := resolveKueueOnlyForTest(orc, "test-cluster")
	if err == nil {
		t.Fatal("expected error due to insufficient permissions, got nil")
	}

	expectedErr := "unable to re-install Kueue to version"
	if !strings.Contains(err.Error(), expectedErr) {
		t.Errorf("expected error containing %q, got: %v", expectedErr, err)
	}
}

func TestCheckAndInstallKueue_PermissionGranted(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	deleteCalled := false
	mock := &mockExecutor{
		executeCommandFunc: func(name string, args ...string) shell.CommandResult {
			fullCmd := name + " " + strings.Join(args, " ")
			if strings.Contains(fullCmd, "auth can-i") {
				return shell.CommandResult{ExitCode: 0, Stdout: "yes"}
			}
			if strings.Contains(fullCmd, "kubectl delete crd") {
				deleteCalled = true
				return shell.CommandResult{ExitCode: 0}
			}
			return shell.CommandResult{ExitCode: 0}
		},
	}

	origPrompt := shell.PromptYesNoDefaultNo
	t.Cleanup(func() { shell.PromptYesNoDefaultNo = origPrompt })
	shell.PromptYesNoDefaultNo = func(prompt string) bool { return true }

	orc := &GKEOrchestrator{
		executor:          mock,
		httpClient:        &mockHTTPClient{},
		isInteractiveFunc: func() bool { return true },
		kubeClient: &MockKubeClient{
			Objects: map[string][]unstructured.Unstructured{
				"customresourcedefinitions": {testCRDObject("clusterqueues.kueue.x-k8s.io")},
				"deployments":               {testKueueDeploymentObject("v0.12.0", 1, 1)},
				"endpointslices":            {testEndpointSliceObject("kueue-system", "kueue-webhook-service", true, "10.0.0.1")},
			},
		},
	}

	err := resolveKueueOnlyForTest(orc, "test-cluster")
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}

	if !deleteCalled {
		t.Errorf("expected DeleteAllKueueResources to be called, but it wasn't")
	}
}

func TestValidatePriorityClass_Empty(t *testing.T) {
	orc := &GKEOrchestrator{}
	err := orc.ensureAndValidatePriorityClass("")
	if err != nil {
		t.Fatalf("expected no error for empty priority, got %v", err)
	}
}

func TestValidatePriorityClass_Exists(t *testing.T) {
	orc := &GKEOrchestrator{
		executor: &mockExecutor{},
		kubeClient: &MockKubeClient{
			Objects: map[string][]unstructured.Unstructured{
				"priorityclasses": {
					testPriorityClassObject("system-cluster-critical"),
					testPriorityClassObject("low"),
					testPriorityClassObject("medium"),
					testPriorityClassObject("high"),
				},
			},
		},
	}
	if err := orc.ensureAndValidatePriorityClass("medium"); err != nil {
		t.Fatalf("expected no error for existing priority, got %v", err)
	}
}

func TestValidatePriorityClass_NotExist(t *testing.T) {
	orc := &GKEOrchestrator{
		executor: &mockExecutor{},
		kubeClient: &MockKubeClient{
			Objects: map[string][]unstructured.Unstructured{
				"priorityclasses": {
					testPriorityClassObject("system-cluster-critical"),
					testPriorityClassObject("low"),
					testPriorityClassObject("high"),
				},
			},
		},
	}
	err := orc.ensureAndValidatePriorityClass("medium")
	if err == nil {
		t.Fatal("expected error for non-existing priority, got nil")
	}
	expected := `priority class "medium" does not exist in the cluster`
	if !strings.Contains(err.Error(), expected) {
		t.Errorf("expected error to contain %q, got %v", expected, err)
	}
}

func TestRenderResourceFlavor_TopologyFiltering(t *testing.T) {
	orc := &GKEOrchestrator{}

	inputLabels := map[string]string{
		"cloud.google.com/gke-tpu-accelerator":      "tpu7x",
		"cloud.google.com/gke-nodepool":             "tpu-pool",
		"cloud.google.com/gke-tpu-topology":         "4x4x4",
		"cloud.google.com/gke-tpu-slice-1x1-id":     "some-id",
		"cloud.google.com/gke-tpu-partition-2x2-id": "some-partition-id",
	}

	bytes, err := orc.renderResourceFlavor("flavor-tpu7x", inputLabels)
	if err != nil {
		t.Fatalf("renderResourceFlavor failed: %v", err)
	}

	output := string(bytes)

	if !strings.Contains(output, "cloud.google.com/gke-tpu-accelerator: tpu7x") {
		t.Errorf("expected cloud.google.com/gke-tpu-accelerator to be present, got:\n%s", output)
	}
	if !strings.Contains(output, "cloud.google.com/gke-nodepool: tpu-pool") {
		t.Errorf("expected cloud.google.com/gke-nodepool to be present, got:\n%s", output)
	}

	if strings.Contains(output, "cloud.google.com/gke-tpu-topology") {
		t.Errorf("cloud.google.com/gke-tpu-topology should be filtered out, got:\n%s", output)
	}
	if strings.Contains(output, "cloud.google.com/gke-tpu-slice-") {
		t.Errorf("cloud.google.com/gke-tpu-slice-* labels should be filtered out, got:\n%s", output)
	}
	if strings.Contains(output, "cloud.google.com/gke-tpu-partition-") {
		t.Errorf("cloud.google.com/gke-tpu-partition-* labels should be filtered out, got:\n%s", output)
	}
}

func TestEnsureResourceFlavors_ExistingSkipped(t *testing.T) {
	kc := &MockKubeClient{
		Objects: map[string][]unstructured.Unstructured{
			"resourceflavors": {
				testResourceFlavorObject("flavor-default", "", ""),
				testResourceFlavorObject("flavor-tpu7x", "", ""),
			},
		},
	}
	mockExec := NewMockExecutor(nil)
	orc := &GKEOrchestrator{
		executor:   mockExec,
		kubeClient: kc,
		submissionSession: submissionSession{
			capacity: ClusterCapacity{
				Flavors: map[string]FlavorCapacity{
					"flavor-default": {CPUs: 10},
					"flavor-tpu7x":   {TPUs: 8},
				},
			},
		},
	}

	if err := orc.EnsureResourceFlavors(); err != nil {
		t.Fatalf("EnsureResourceFlavors failed: %v", err)
	}
	if len(kc.Applied) != 0 || len(commandsWithPrefix(mockExec, "kubectl apply")) != 0 {
		t.Errorf("expected 0 apply calls for pre-existing flavors, got in-process=%d shell=%v", len(kc.Applied), mockExec.calls)
	}
}

func TestEnsureResourceFlavors_ReusesCachedResourceFlavors(t *testing.T) {
	kc := &MockKubeClient{
		Objects: map[string][]unstructured.Unstructured{
			"resourceflavors": {
				testResourceFlavorObject("flavor-default", "", ""),
			},
		},
		ListCounts: make(map[string]int),
	}
	orc := newTestGKEOrchestrator(nil)
	orc.kubeClient = kc
	orc.capacityResolved = true
	orc.capacity = ClusterCapacity{
		Flavors: map[string]FlavorCapacity{
			"flavor-default": {CPUs: 10},
		},
	}

	if _, err := orc.listResourceFlavorsCached(kc); err != nil {
		t.Fatalf("listResourceFlavorsCached() err = %v", err)
	}
	if err := orc.EnsureResourceFlavors(); err != nil {
		t.Fatalf("EnsureResourceFlavors() err = %v", err)
	}
	if got := kc.ListCounts["resourceflavors"]; got != 1 {
		t.Errorf("resourceflavors LIST count = %d, want 1 (reusing cached list)", got)
	}
}

func TestPathwaysFlavorNameHelpers_CustomPoolSuffix(t *testing.T) {
	orc := &GKEOrchestrator{
		napEnabled: true,
		napLimits: map[string]int64{
			"cpu":    1000,
			"memory": 4000,
		},
		submissionSession: submissionSession{
			capacity: ClusterCapacity{
				Flavors: map[string]FlavorCapacity{
					"pathways-flavor-highmem": {CPUs: 80, MemoryGi: 640, TPUs: 4},
					"flavor-v6e":              {CPUs: 48, MemoryGi: 192, TPUs: 8},
				},
			},
		},
	}

	if val, ok := orc.getNAPNominalQuota("cpu", "pathways-flavor-highmem"); ok || val != nil {
		t.Errorf("getNAPNominalQuota(cpu, pathways-flavor-highmem) = (%v, %v), want (nil, false)", val, ok)
	}
	if val, ok := orc.getNAPNominalQuota("memory", "pathways-flavor-highmem"); ok || val != nil {
		t.Errorf("getNAPNominalQuota(memory, pathways-flavor-highmem) = (%v, %v), want (nil, false)", val, ok)
	}

	// Only pathways-flavor-highmem has GPUs/TPUs in an isolated check: calculateCoveredResources must ignore its accelerators.
	orcOnlyHead := &GKEOrchestrator{
		submissionSession: submissionSession{
			capacity: ClusterCapacity{
				Flavors: map[string]FlavorCapacity{
					"pathways-flavor-highmem": {CPUs: 80, MemoryGi: 640, GPUs: 1, TPUs: 4},
				},
			},
		},
	}
	covered := orcOnlyHead.calculateCoveredResources()
	if covered["nvidia.com/gpu"] || covered["google.com/tpu"] {
		t.Errorf("calculateCoveredResources() must ignore accelerators on pathways-flavor-* head flavors, got %v", covered)
	}

	// buildFlavorResources must apply unconstrained TPU CPU/Memory quotas when any pathways-flavor* exists.
	coveredWithTPU := orc.calculateCoveredResources()
	tpuRes := orc.buildFlavorResources(coveredWithTPU, orc.capacity.Flavors["flavor-v6e"], "flavor-v6e")
	gotQuota := make(map[string]any, len(tpuRes))
	for _, r := range tpuRes {
		gotQuota[r["name"].(string)] = r["nominalQuota"]
	}
	if gotQuota["cpu"] != pathwaysCPUNominalQuota || gotQuota["memory"] != pathwaysMemoryNominalQuota {
		t.Errorf("TPU flavor quotas with pathways-flavor-highmem = %v, want unconstrained cpu=%v memory=%v", gotQuota, pathwaysCPUNominalQuota, pathwaysMemoryNominalQuota)
	}
}

func TestCompareKueueFlavors_StrictWeakOrdering(t *testing.T) {
	names := []string{"flavor-v6e", "pathways-flavor-zeta", "flavor-a", "pathways-flavor", "pathways-flavor-alpha"}
	slices.SortFunc(names, compareKueueFlavors)
	wantOrder := []string{"pathways-flavor", "pathways-flavor-alpha", "pathways-flavor-zeta", "flavor-a", "flavor-v6e"}
	if !slices.Equal(names, wantOrder) {
		t.Errorf("compareKueueFlavors sort = %v, want %v", names, wantOrder)
	}
	for _, a := range wantOrder {
		for _, b := range wantOrder {
			if ab, ba := compareKueueFlavors(a, b), compareKueueFlavors(b, a); ab != -ba {
				t.Errorf("compareKueueFlavors(%q, %q) = %d, reverse = %d (antisymmetry violated)", a, b, ab, ba)
			}
		}
	}
}

func TestCheckClusterQueueExists_Forbidden(t *testing.T) {
	orc := &GKEOrchestrator{
		kubeClient: &MockKubeClient{
			GetErr: apierrors.NewForbidden(kueueGVR("v1beta2", "clusterqueues").GroupResource(), "default", errors.New("forbidden")),
		},
	}

	exists, err := orc.checkClusterQueueExists("default")
	if err == nil || !k8s.IsForbiddenError(err) || !strings.Contains(err.Error(), "insufficient RBAC permissions") {
		t.Fatalf("checkClusterQueueExists should return RBAC Forbidden error, got err = %v", err)
	}
	if exists {
		t.Errorf("checkClusterQueueExists on Forbidden = true; want false")
	}
}

func TestCreateDefaultQueues_Forbidden(t *testing.T) {
	orc := &GKEOrchestrator{
		executor: &mockExecutor{},
		kubeClient: &MockKubeClient{
			GetErrs: map[string]error{
				"clusterqueues/default": apierrors.NewForbidden(kueueGVR("v1beta2", "clusterqueues").GroupResource(), "default", errors.New("forbidden")),
			},
		},
	}

	err := orc.createDefaultQueues("default", "team-a")
	if err == nil {
		t.Fatalf("createDefaultQueues should fail fast on Forbidden, got err = nil")
	}
	if !strings.Contains(err.Error(), "restricted (403 Forbidden)") {
		t.Errorf("createDefaultQueues error = %v; want 403 Forbidden message", err)
	}
}

func TestIsKueueInstalled_Forbidden(t *testing.T) {
	kc := &MockKubeClient{
		GetErr: apierrors.NewForbidden(crdGVR.GroupResource(), "clusterqueues.kueue.x-k8s.io", errors.New("forbidden")),
	}

	installed, forbidden, err := probeGVRResourceExists(kc, crdGVR, "Kueue CRD", kueueCRDName, "")
	if err != nil {
		t.Fatalf("probeGVRResourceExists(Kueue CRD) should succeed on 403 Forbidden, got err: %v", err)
	}
	if !installed || !forbidden {
		t.Errorf("probeGVRResourceExists(Kueue CRD) on 403 = (%v, %v); want (true, true)", installed, forbidden)
	}
}

func TestIsKueueDeploymentInstalled_Forbidden(t *testing.T) {
	kc := &MockKubeClient{
		GetErr: apierrors.NewForbidden(deploymentGVR.GroupResource(), "kueue-controller-manager", errors.New("forbidden")),
	}

	dep, installed, forbidden, err := probeKueueDeploymentWithClient(kc)
	if err != nil {
		t.Fatalf("probeKueueDeploymentWithClient should succeed on 403 Forbidden, got err: %v", err)
	}
	if dep != nil {
		t.Errorf("probeKueueDeploymentWithClient on 403 Forbidden dep = %v; want nil", dep)
	}
	if !installed || !forbidden {
		t.Errorf("probeKueueDeploymentWithClient on 403 Forbidden = (installed=%v, forbidden=%v); want (true, true)", installed, forbidden)
	}
}

func TestCheckAndInstallKueue_VersionNormalization(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	mock := &mockExecutor{
		executeCommandFunc: func(name string, args ...string) shell.CommandResult {
			if strings.Contains(name+" "+strings.Join(args, " "), "auth can-i") {
				return shell.CommandResult{ExitCode: 0, Stdout: "yes"}
			}
			return shell.CommandResult{ExitCode: 0}
		},
	}
	origPrompt := shell.PromptYesNo
	t.Cleanup(func() { shell.PromptYesNo = origPrompt })
	shell.PromptYesNo = func(prompt string) bool { return true }

	var requestedURL string
	orc := &GKEOrchestrator{
		executor: mock,
		connectivity: &connectivityChecker{
			getenv: func(string) string { return "" },
			probe:  func(context.Context) bool { return true },
		},
		httpClient: &mockHTTPClient{
			getFunc: func(url string) (*http.Response, error) {
				requestedURL = url
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(bytes.NewReader([]byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: mock-manifest\n"))),
				}, nil
			},
		},
		kubeClient: &MockKubeClient{
			Objects: map[string][]unstructured.Unstructured{
				"endpointslices": {testEndpointSliceObject("kueue-system", "kueue-webhook-service", true, "10.0.0.1")},
			},
		},
	}

	// Pass version without 'v' prefix: "0.17.1"
	if got := normalizeKueueVersion("0.17.1"); got != "v0.17.1" {
		t.Fatalf("normalizeKueueVersion(\"0.17.1\") = %q, want v0.17.1", got)
	}
	err := orc.installKueueOnFreshCluster("0.17.1", "test-cluster")
	if err != nil {
		t.Fatalf("installKueueOnFreshCluster failed for version without 'v' prefix: %v", err)
	}
	if !strings.Contains(requestedURL, "/v0.17.1/manifests.yaml") {
		t.Errorf("requested download URL = %q, want containing /v0.17.1/manifests.yaml", requestedURL)
	}
}

func TestValidatePriorityClass_Forbidden(t *testing.T) {
	orc := &GKEOrchestrator{
		kubeClient: &MockKubeClient{
			ListErrs: map[string]error{
				"priorityclasses": apierrors.NewForbidden(priorityClassGVR.GroupResource(), "", errors.New("forbidden")),
			},
		},
	}

	if err := orc.ensureAndValidatePriorityClass("high"); err != nil {
		t.Fatalf("ensureAndValidatePriorityClass should succeed and skip on 403 Forbidden, got: %v", err)
	}
}

func TestEnsurePriorityClassesInstalled_Forbidden(t *testing.T) {
	orc := &GKEOrchestrator{
		kubeClient: &MockKubeClient{
			ListErrs: map[string]error{
				"priorityclasses": apierrors.NewForbidden(priorityClassGVR.GroupResource(), "", errors.New("forbidden")),
			},
		},
	}

	if err := orc.EnsurePriorityClassesInstalled(); err != nil {
		t.Fatalf("EnsurePriorityClassesInstalled should skip and succeed on 403 Forbidden, got error: %v", err)
	}
}

func TestEnsureResourceFlavors_Forbidden(t *testing.T) {
	orc := &GKEOrchestrator{
		kubeClient: &MockKubeClient{
			ListErrs: map[string]error{
				"resourceflavors": apierrors.NewForbidden(kueueGVR("v1beta2", "resourceflavors").GroupResource(), "", errors.New("forbidden")),
			},
		},
		submissionSession: submissionSession{
			capacity: ClusterCapacity{
				Flavors: map[string]FlavorCapacity{
					"flavor-default": {},
				},
			},
		},
	}

	if err := orc.EnsureResourceFlavors(); err != nil {
		t.Fatalf("EnsureResourceFlavors should succeed and skip on 403 Forbidden, got: %v", err)
	}
}

func TestCheckClusterQueueCoverage_Forbidden(t *testing.T) {
	orc := &GKEOrchestrator{
		kubeClient: &MockKubeClient{
			GetErr: apierrors.NewForbidden(kueueGVR("v1beta2", "clusterqueues").GroupResource(), "default", errors.New("forbidden")),
		},
	}

	missingCPU, missingMem, isNew, _, err := orc.checkClusterQueueCoverage("default", true, true)
	if err != nil {
		t.Fatalf("checkClusterQueueCoverage should succeed and skip on 403 Forbidden, got: %v", err)
	}
	if missingCPU || missingMem || isNew {
		t.Errorf("expected no missing resources and isNew=false on 403 Forbidden, got missingCPU=%v, missingMem=%v, isNew=%v", missingCPU, missingMem, isNew)
	}
}

func TestEnsureClusterQueueCoverage_Covered(t *testing.T) {
	orc := &GKEOrchestrator{
		kubeClient: &MockKubeClient{
			Objects: map[string][]unstructured.Unstructured{
				"localqueues":   {testLocalQueueObject("default", "default", "default")},
				"clusterqueues": {testClusterQueueObject("default", "cpu", "memory")},
			},
		},
	}

	if _, _, err := orc.ensureClusterQueueCoverage("default", "default", true, true); err != nil {
		t.Fatalf("ensureClusterQueueCoverage failed on covered queue: %v", err)
	}
}

func TestEnsureClusterQueueCoverage_FractionalCPUSelectiveResources(t *testing.T) {
	queueClient := func(t *testing.T, cqName, cqJSON string) *MockKubeClient {
		t.Helper()
		cq := testUnstructuredFromJSON(t, cqJSON)
		cq.SetName(cqName)
		return &MockKubeClient{
			Objects: map[string][]unstructured.Unstructured{
				"localqueues":   {testLocalQueueObject("default", "test-lq", cqName)},
				"clusterqueues": {cq},
			},
		}
	}

	cpuOnlyJSON := `{"spec": {"resourceGroups": [{"coveredResources": ["cpu"]}]}}`
	memOnlyJSON := `{"spec": {"resourceGroups": [{"coveredResources": ["memory"]}]}}`
	accelOnlyJSON := `{"spec": {"resourceGroups": [{"coveredResources": ["google.com/tpu"]}]}}`
	emptyJSON := `{"spec": {"resourceGroups": []}}`

	if got := requiredResourceLabel(false, false); got != "" {
		t.Errorf("requiredResourceLabel(false, false) = %q, want empty", got)
	}
	for _, tc := range []struct {
		name      string
		cqName    string
		cqJSON    string
		needCPU   bool
		needMem   bool
		wantErr   string
		forbidErr string
	}{
		{name: "cpu-only passes on cpu-only queue", cqName: "cpu-cq", cqJSON: cpuOnlyJSON, needCPU: true},
		{name: "memory fails on cpu-only queue naming memory only", cqName: "cpu-cq", cqJSON: cpuOnlyJSON, needMem: true, wantErr: "coverage for 'memory'", forbidErr: "'cpu'"},
		{name: "cpu+memory fails on cpu-only queue naming memory only", cqName: "cpu-cq", cqJSON: cpuOnlyJSON, needCPU: true, needMem: true, wantErr: "coverage for 'memory'", forbidErr: "'cpu'"},
		{name: "memory-only passes on memory-only queue", cqName: "mem-cq", cqJSON: memOnlyJSON, needMem: true},
		{name: "cpu fails on memory-only queue naming cpu only", cqName: "mem-cq", cqJSON: memOnlyJSON, needCPU: true, wantErr: "coverage for 'cpu'", forbidErr: "'memory'"},
		{name: "cpu+memory fails on accelerator-only queue naming both", cqName: "tpu-cq", cqJSON: accelOnlyJSON, needCPU: true, needMem: true, wantErr: "coverage for 'cpu' and 'memory'"},
		{name: "empty queue with zero capacity fails explicitly", cqName: "empty-cq", cqJSON: emptyJSON, needCPU: true, wantErr: "is empty and no eligible"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orc := &GKEOrchestrator{kubeClient: queueClient(t, tc.cqName, tc.cqJSON)}
			_, _, err := orc.ensureClusterQueueCoverage("test-lq", "default", tc.needCPU, tc.needMem)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want substring %q", err, tc.wantErr)
			}
			if tc.forbidErr != "" && strings.Contains(err.Error(), tc.forbidErr) {
				t.Fatalf("err = %v, must not mention %q", err, tc.forbidErr)
			}
		})
	}
}

func TestPopulateEmptyClusterQueue(t *testing.T) {
	t.Run("applies_resource_flavors_and_clusterqueue_capacity", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		kc := &MockKubeClient{}
		orc := &GKEOrchestrator{
			kubeClient: kc,
			executor:   NewMockExecutor(nil),
			submissionSession: submissionSession{
				capacity: ClusterCapacity{
					Flavors: map[string]FlavorCapacity{
						"flavor-default": {CPUs: 64, MemoryGi: 256},
					},
				},
			},
		}
		if err := orc.populateEmptyClusterQueue("empty-cq", true, true); err != nil {
			t.Fatalf("populateEmptyClusterQueue() unexpected err: %v", err)
		}
		if len(kc.Applied) != 2 ||
			kc.Applied[0].GVR.Resource != "resourceflavors" || kc.Applied[0].Namespace != "" ||
			kc.Applied[1].GVR.Resource != "clusterqueues" || kc.Applied[1].Namespace != "" {
			t.Fatalf("applied = %+v, want cluster-scoped [ResourceFlavor, ClusterQueue]", kc.Applied)
		}
	})

	t.Run("wraps_v1beta2_no_matches_error", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		orc := &GKEOrchestrator{
			kubeClient: &MockKubeClient{
				Objects: map[string][]unstructured.Unstructured{
					"resourceflavors": {testResourceFlavorObject("flavor-default", "", "")},
				},
				ApplyErrs: map[string]error{
					"clusterqueues": apierrors.NewNotFound(kueueGVR("v1beta2", "clusterqueues").GroupResource(), ""),
				},
			},
			executor: NewMockExecutor(nil),
			submissionSession: submissionSession{
				capacity: ClusterCapacity{
					Flavors: map[string]FlavorCapacity{"flavor-default": {CPUs: 64, MemoryGi: 256}},
				},
			},
		}
		err := orc.populateEmptyClusterQueue("empty-cq", true, true)
		if err == nil || !strings.Contains(err.Error(), "--queue") || !strings.Contains(err.Error(), disableKueueEnvVar) {
			t.Fatalf("populateEmptyClusterQueue(v1beta2 no matches) err = %v, want wrapped upgrade/fallback hint", err)
		}
	})
}

func TestPopulateEmptyClusterQueue_ErrorsAndPartialNAP(t *testing.T) {
	t.Run("propagates_EnsureResourceFlavors_error", func(t *testing.T) {
		orc := &GKEOrchestrator{
			kubeClient: &MockKubeClient{
				ListErrs: map[string]error{"resourceflavors": errors.New("Unable to connect to the server")},
			},
			submissionSession: submissionSession{
				capacity: ClusterCapacity{
					Flavors: map[string]FlavorCapacity{"flavor-default": {CPUs: 64}},
				},
			},
		}
		if err := orc.populateEmptyClusterQueue("empty-cq", true, false); err == nil || !strings.Contains(err.Error(), "failed to ensure resource flavors") {
			t.Fatalf("populateEmptyClusterQueue(flavor error) err = %v, want flavor error", err)
		}
	})

	t.Run("partial_nap_limits_reports_only_missing_resource", func(t *testing.T) {
		orc := &GKEOrchestrator{
			napEnabled: true,
			napLimits:  map[string]int64{"cpu": 64},
			submissionSession: submissionSession{
				capacity: ClusterCapacity{
					Flavors: map[string]FlavorCapacity{"flavor-default": {}},
				},
			},
		}
		err := orc.populateEmptyClusterQueue("empty-cq", true, true)
		if err == nil || !strings.Contains(err.Error(), "'memory'") || strings.Contains(err.Error(), "'cpu'") {
			t.Fatalf("populateEmptyClusterQueue(cpu-only NAP) err = %v, want only 'memory' missing", err)
		}
	})
}

func TestEnsureClusterQueueCoverage_ContextHintAndErrors(t *testing.T) {
	t.Run("missing_coverage_error_pins_kube_context", func(t *testing.T) {
		orc := &GKEOrchestrator{
			kubeContext: "gke_p_z_c",
			kubeClient: &MockKubeClient{
				Objects: map[string][]unstructured.Unstructured{
					"localqueues":   {testLocalQueueObject("default", "my-lq", "my-cq")},
					"clusterqueues": {testClusterQueueObject("my-cq", "cpu")},
				},
			},
		}
		_, _, err := orc.ensureClusterQueueCoverage("my-lq", "default", true, true)
		if err == nil || !strings.Contains(err.Error(), "kubectl --context gke_p_z_c get clusterqueue my-cq -o yaml") {
			t.Fatalf("ensureClusterQueueCoverage() err = %v, want context-pinned inspect command", err)
		}
	})

	t.Run("rejects_nil_and_non_clusterqueue_payloads", func(t *testing.T) {
		for _, obj := range []*unstructured.Unstructured{
			nil,
			{Object: map[string]any{"kind": "ConfigMap", "metadata": map[string]any{"name": "cm"}}},
		} {
			orc := &GKEOrchestrator{
				kubeClient: &MockKubeClient{
					GetFunc: func(schema.GroupVersionResource, string, string) (*unstructured.Unstructured, error) {
						return obj, nil
					},
				},
			}
			if _, _, _, _, err := orc.checkClusterQueueCoverage("cq-1", true, false); err == nil || !strings.Contains(err.Error(), "unexpected payload") {
				t.Fatalf("checkClusterQueueCoverage(%v) err = %v, want unexpected payload", obj, err)
			}
		}
	})

	t.Run("notfound_for_cq_named_forbidden_is_not_misclassified_as_403", func(t *testing.T) {
		orc := &GKEOrchestrator{
			kubeClient: &MockKubeClient{
				GetErr: apierrors.NewNotFound(kueueGVR("v1beta2", "clusterqueues").GroupResource(), "cq-forbidden"),
			},
		}
		if _, _, _, _, err := orc.checkClusterQueueCoverage("cq-forbidden", true, false); err == nil || !apierrors.IsNotFound(err) {
			t.Fatalf("checkClusterQueueCoverage(NotFound cq-forbidden) = %v, want NotFound error (not 403 skip)", err)
		}
	})

	t.Run("EnsureResourceFlavors_does_not_misclassify_missing_exec_plugin_as_empty", func(t *testing.T) {
		orc := &GKEOrchestrator{
			kubeClient: &MockKubeClient{
				ListErrs: map[string]error{
					"resourceflavors": errors.New(`exec: "gke-gcloud-auth-plugin": executable file not found in $PATH`),
				},
			},
		}
		if err := orc.EnsureResourceFlavors(); err == nil || !strings.Contains(err.Error(), "failed to list resource flavors") {
			t.Fatalf("EnsureResourceFlavors(missing exec plugin) err = %v, want list error", err)
		}
	})
}

func TestGetNAPNominalQuota_SkipsPathwaysFlavor(t *testing.T) {
	orc := &GKEOrchestrator{
		napEnabled: true,
		napLimits: map[string]int64{
			"cpu":    1000,
			"memory": 4000,
		},
		submissionSession: submissionSession{
			capacity: ClusterCapacity{
				Flavors: map[string]FlavorCapacity{
					"pathways-flavor": {CPUs: 480, MemoryGi: 2000},
					"flavor-default":  {CPUs: 16, MemoryGi: 64},
				},
			},
		},
	}
	if val, ok := orc.getNAPNominalQuota("cpu", "pathways-flavor"); ok || val != nil {
		t.Errorf("getNAPNominalQuota(cpu, pathways-flavor) = (%v, %v), want (nil, false)", val, ok)
	}
	if val, ok := orc.getNAPNominalQuota("memory", "pathways-flavor"); ok || val != nil {
		t.Errorf("getNAPNominalQuota(memory, pathways-flavor) = (%v, %v), want (nil, false)", val, ok)
	}
	if val, ok := orc.getNAPNominalQuota("cpu", "flavor-default"); !ok || val != int64(1000) {
		t.Errorf("getNAPNominalQuota(cpu, flavor-default) = (%v, %v), want (1000, true)", val, ok)
	}

	rendered, err := orc.renderClusterQueue("nap-pathways-cq")
	if err != nil {
		t.Fatalf("renderClusterQueue() err = %v", err)
	}
	out := string(rendered)
	for _, want := range []string{"name: pathways-flavor", "nominalQuota: 480", "nominalQuota: 2000Gi", "name: flavor-default", "nominalQuota: 1000", "nominalQuota: 4000G"} {
		if !strings.Contains(out, want) {
			t.Errorf("expected %q in rendered ClusterQueue, got:\n%s", want, out)
		}
	}
}

func TestCheckKueueInstallPermissions_MissingPermission(t *testing.T) {
	mock := &mockExecutor{
		executeCommandFunc: func(name string, args ...string) shell.CommandResult {
			fullCmd := name + " " + strings.Join(args, " ")
			if strings.Contains(fullCmd, "auth can-i create namespaces") || strings.Contains(fullCmd, "auth can-i create clusterroles") {
				return shell.CommandResult{ExitCode: 1, Stdout: "no"}
			}
			return shell.CommandResult{ExitCode: 0, Stdout: "yes"}
		},
	}
	orc := &GKEOrchestrator{executor: mock}

	err := orc.checkKueuePermissions("re-install", "v0.15.2")
	if err == nil {
		t.Fatalf("checkKueuePermissions should fail on missing permission, got nil")
	}
	if !strings.Contains(err.Error(), "missing required RBAC permissions: ['create namespaces', 'create clusterroles.rbac.authorization.k8s.io']") {
		t.Errorf("checkKueuePermissions error = %v; want aggregated missing permissions list", err)
	}
}

func TestCheckKueueEndpoints_EndpointSlice(t *testing.T) {
	tests := []struct {
		name           string
		items          []unstructured.Unstructured
		listErr        error
		wantReady      bool
		wantErr        bool
		wantUnreadable bool
	}{
		{name: "ready endpoint", items: []unstructured.Unstructured{testEndpointSliceObject(kueueNamespace, kueueWebhookService, true, "10.0.0.1")}, wantReady: true},
		{name: "no ready endpoint"},
		{name: "forbidden skips the check", listErr: apierrors.NewForbidden(endpointSliceGVR.GroupResource(), kueueWebhookService, errors.New("denied")), wantReady: true},
		{name: "failed read is retried by the caller", listErr: errors.New("Unable to connect to the server"), wantErr: true, wantUnreadable: true},
		{name: "malformed response is an error", items: []unstructured.Unstructured{{Object: map[string]any{"endpoints": "not-a-list"}}}, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			kc := &MockKubeClient{
				Objects:            map[string][]unstructured.Unstructured{"endpointslices": tc.items},
				ListErrs:           map[string]error{"endpointslices": tc.listErr},
				ListNamespaces:     map[string]string{},
				ListLabelSelectors: map[string]string{},
			}
			orc := &GKEOrchestrator{kubeClient: kc}

			ready, _, err := orc.checkServiceEndpointsReady(kueueNamespace, kueueWebhookService)
			if kc.ListNamespaces["endpointslices"] != kueueNamespace || kc.ListLabelSelectors["endpointslices"] != "kubernetes.io/service-name="+kueueWebhookService {
				t.Errorf("unexpected endpointslice query ns=%q sel=%q", kc.ListNamespaces["endpointslices"], kc.ListLabelSelectors["endpointslices"])
			}
			if (err != nil) != tc.wantErr {
				t.Fatalf("checkServiceEndpointsReady() error = %v, wantErr %v", err, tc.wantErr)
			}
			if tc.wantUnreadable && !errors.Is(err, errEndpointsUnreadable) {
				t.Errorf("checkServiceEndpointsReady() error = %v, want wrapping errEndpointsUnreadable", err)
			}
			if tc.wantErr && !tc.wantUnreadable && !strings.Contains(err.Error(), "EndpointSlices") {
				t.Errorf("checkServiceEndpointsReady() error = %q, want malformed EndpointSlices context", err.Error())
			}
			if ready != tc.wantReady {
				t.Errorf("checkServiceEndpointsReady() = %v, want %v", ready, tc.wantReady)
			}
		})
	}
}

func TestParseKueueQueueName(t *testing.T) {
	tests := []struct {
		name      string
		input     string
		wantQueue string
		wantErr   bool
	}{
		{
			name:      "Valid simple name",
			input:     "default",
			wantQueue: "default",
		},
		{
			name:      "Valid with hyphens and dots",
			input:     "my-team.queue-1",
			wantQueue: "my-team.queue-1",
		},
		{
			name:      "Resource path parsed to bare name",
			input:     "namespaces/team-a/localQueues/custom-q",
			wantQueue: "custom-q",
		},
		{
			name:    "Uppercase rejected",
			input:   "DefaultQueue",
			wantErr: true,
		},
		{
			name:    "Underscore rejected",
			input:   "default_queue",
			wantErr: true,
		},
		{
			name:    "Starts with hyphen rejected",
			input:   "-default",
			wantErr: true,
		},
		{
			name:    "Ends with hyphen rejected",
			input:   "custom-q-",
			wantErr: true,
		},
		{
			name:    "Name exceeding 253 characters rejected",
			input:   strings.Repeat("a", 254),
			wantErr: true,
		},
		{
			name:      "Max length 253 characters valid RFC 1123 subdomain succeeds",
			input:     strings.Repeat("a", 63) + "." + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + "." + strings.Repeat("d", 60),
			wantQueue: strings.Repeat("a", 63) + "." + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + "." + strings.Repeat("d", 60),
			wantErr:   false,
		},
		{
			name:    "Empty name rejected",
			input:   "",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseKueueQueueName(tt.input)
			if (err != nil) != tt.wantErr {
				t.Fatalf("parseKueueQueueName(%q) error = %v, wantErr %v", tt.input, err, tt.wantErr)
			}
			if got != tt.wantQueue {
				t.Errorf("parseKueueQueueName(%q) = %q, want %q", tt.input, got, tt.wantQueue)
			}
		})
	}
}

func TestCheckAndInstallKueue_HealthySingleDeploymentRead(t *testing.T) {
	rolloutCalls := 0
	mock := &mockExecutor{
		executeCommandFunc: func(name string, args ...string) shell.CommandResult {
			if strings.Contains(name+" "+strings.Join(args, " "), "kubectl rollout status") {
				rolloutCalls++
			}
			return shell.CommandResult{ExitCode: 0}
		},
	}
	kc := &MockKubeClient{
		GetCounts: map[string]int{},
		Objects: map[string][]unstructured.Unstructured{
			"customresourcedefinitions": {testCRDObject("clusterqueues.kueue.x-k8s.io")},
			"deployments":               {testKueueDeploymentObject("v0.16.1", 1, 1)},
			"endpointslices":            {testEndpointSliceObject("kueue-system", "kueue-webhook-service", true, "10.4.1.3")},
		},
	}

	orc := &GKEOrchestrator{executor: mock, kubeClient: kc}
	if err := resolveKueueOnlyForTest(orc, "test-cluster"); err != nil {
		t.Fatalf("resolveKueueOnlyForTest failed: %v", err)
	}
	if kc.GetCounts["deployments"] != 1 {
		t.Errorf("deployment GetResource calls = %d, want 1", kc.GetCounts["deployments"])
	}
	if rolloutCalls != 0 {
		t.Errorf("kubectl rollout status calls = %d, want 0 when deployment is already rolled out", rolloutCalls)
	}
}

func TestGetKueueDeployment_InvalidJSON(t *testing.T) {
	kc := &MockKubeClient{
		Objects: map[string][]unstructured.Unstructured{
			"deployments": {{Object: map[string]any{
				"metadata": map[string]any{"name": "kueue-controller-manager", "namespace": "kueue-system"},
				"spec":     map[string]any{"replicas": "not-an-int"},
			}}},
		},
	}
	dep, exists, _, err := probeKueueDeploymentWithClient(kc)
	if err == nil {
		t.Fatalf("expected error on invalid deployment schema, got nil (dep=%v, exists=%v)", dep, exists)
	}
	if !exists {
		t.Errorf("expected exists=true when deployment read succeeded with malformed schema")
	}
	if !strings.Contains(err.Error(), "failed to decode kueue deployment") {
		t.Errorf("expected decode error message, got: %v", err)
	}
}

func TestIsKueueDeploymentRolledOut(t *testing.T) {
	parseDep := func(t *testing.T, raw string) *appsv1.Deployment {
		t.Helper()
		var dep appsv1.Deployment
		if err := json.Unmarshal([]byte(raw), &dep); err != nil {
			t.Fatalf("failed to unmarshal test deployment JSON: %v", err)
		}
		return &dep
	}

	tests := []struct {
		name string
		json string
		want bool
	}{
		{
			name: "nil deployment",
			json: "",
			want: false,
		},
		{
			name: "healthy single replica deployment",
			json: `{"metadata":{"generation":2},"spec":{"replicas":1},"status":{"observedGeneration":2,"replicas":1,"updatedReplicas":1,"availableReplicas":1}}`,
			want: true,
		},
		{
			name: "paused deployment",
			json: `{"metadata":{"generation":1},"spec":{"replicas":1,"paused":true},"status":{"observedGeneration":1,"replicas":1,"updatedReplicas":1,"availableReplicas":1}}`,
			want: false,
		},
		{
			name: "progress deadline exceeded condition",
			json: `{"metadata":{"generation":1},"spec":{"replicas":1},"status":{"observedGeneration":1,"replicas":1,"updatedReplicas":1,"availableReplicas":1,"conditions":[{"type":"Progressing","status":"False","reason":"ProgressDeadlineExceeded"}]}}`,
			want: false,
		},
		{
			name: "available condition false",
			json: `{"metadata":{"generation":1},"spec":{"replicas":1},"status":{"observedGeneration":1,"replicas":1,"updatedReplicas":1,"availableReplicas":1,"conditions":[{"type":"Available","status":"False"}]}}`,
			want: false,
		},
		{
			name: "zero desired replicas",
			json: `{"metadata":{"generation":1},"spec":{"replicas":0},"status":{"observedGeneration":1}}`,
			want: false,
		},
		{
			name: "generation ahead of observedGeneration",
			json: `{"metadata":{"generation":3},"spec":{"replicas":1},"status":{"observedGeneration":2,"replicas":1,"updatedReplicas":1,"availableReplicas":1}}`,
			want: false,
		},
		{
			name: "old pods still terminating",
			json: `{"metadata":{"generation":2},"spec":{"replicas":1},"status":{"observedGeneration":2,"replicas":2,"updatedReplicas":1,"availableReplicas":1}}`,
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var dep *appsv1.Deployment
			if tc.json != "" {
				dep = parseDep(t, tc.json)
			}
			if got := isKueueDeploymentRolledOut(dep); got != tc.want {
				t.Errorf("isKueueDeploymentRolledOut() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCheckAndInstallKueue_UnrolledDeploymentRunsRolloutStatus(t *testing.T) {
	rolloutCalls := 0
	mock := &mockExecutor{
		executeCommandFunc: func(name string, args ...string) shell.CommandResult {
			if strings.Contains(name+" "+strings.Join(args, " "), "kubectl rollout status") {
				rolloutCalls++
			}
			return shell.CommandResult{ExitCode: 0}
		},
	}
	kc := &MockKubeClient{
		GetCounts: map[string]int{},
		Objects: map[string][]unstructured.Unstructured{
			"customresourcedefinitions": {testCRDObject("clusterqueues.kueue.x-k8s.io")},
			"deployments":               {testKueueDeploymentObject("v0.16.1", 1, 0)},
			"endpointslices":            {testEndpointSliceObject("kueue-system", "kueue-webhook-service", true, "10.4.1.3")},
		},
	}

	orc := &GKEOrchestrator{executor: mock, kubeClient: kc}
	if err := resolveKueueOnlyForTest(orc, "test-cluster"); err != nil {
		t.Fatalf("resolveKueueOnlyForTest failed: %v", err)
	}
	if kc.GetCounts["deployments"] != 1 {
		t.Errorf("deployment GetResource calls = %d, want 1 (reused for version check)", kc.GetCounts["deployments"])
	}
	if rolloutCalls != 1 {
		t.Errorf("kubectl rollout status calls = %d, want 1 when deployment is not yet rolled out", rolloutCalls)
	}
}

func TestEnsureAndValidatePriorityClass_SingleListAndRelistOnInstall(t *testing.T) {
	t.Run("Single list when user priority classes already exist", func(t *testing.T) {
		kc := &MockKubeClient{
			ListCounts: map[string]int{},
			Objects: map[string][]unstructured.Unstructured{
				"priorityclasses": {
					testPriorityClassObject("system-node-critical"),
					testPriorityClassObject("high"),
					testPriorityClassObject("medium"),
				},
			},
		}

		orc := &GKEOrchestrator{executor: NewMockExecutor(nil), kubeClient: kc}
		if err := orc.ensureAndValidatePriorityClass("high"); err != nil {
			t.Fatalf("ensureAndValidatePriorityClass failed: %v", err)
		}
		if kc.ListCounts["priorityclasses"] != 1 {
			t.Errorf("priorityclass ListResources calls = %d, want 1", kc.ListCounts["priorityclasses"])
		}
		if len(kc.Applied) != 0 {
			t.Errorf("in-process apply calls = %d, want 0", len(kc.Applied))
		}
	})

	t.Run("Re-lists after installing default priority classes", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		listCalls := 0
		kc := &MockKubeClient{
			ListFunc: func(schema.GroupVersionResource, string, string, string) ([]unstructured.Unstructured, error) {
				listCalls++
				if listCalls == 1 {
					return []unstructured.Unstructured{
						testPriorityClassObject("system-cluster-critical"),
						testPriorityClassObject("system-node-critical"),
					}, nil
				}
				return []unstructured.Unstructured{
					testPriorityClassObject("system-cluster-critical"),
					testPriorityClassObject("high"),
					testPriorityClassObject("medium"),
					testPriorityClassObject("low"),
				}, nil
			},
		}

		orc := &GKEOrchestrator{executor: NewMockExecutor(nil), kubeClient: kc}
		if err := orc.ensureAndValidatePriorityClass("high"); err != nil {
			t.Fatalf("ensureAndValidatePriorityClass failed: %v", err)
		}
		if len(kc.Applied) == 0 {
			t.Fatalf("expected default priority classes to be applied in-process, got 0")
		}
		for _, a := range kc.Applied {
			if a.GVR != priorityClassGVR || a.Namespace != "" {
				t.Errorf("applied PriorityClass = (gvr=%v, ns=%q), want cluster-scoped %v", a.GVR, a.Namespace, priorityClassGVR)
			}
		}
		if listCalls != 2 {
			t.Errorf("priorityclass ListResources calls = %d, want 2 (initial list + re-list after install)", listCalls)
		}
	})
}

func TestConfigureClusterEnvironment_AutoDiscoveredQueueSkipsGet(t *testing.T) {
	kc := &MockKubeClient{
		Namespace:  "default",
		ListCounts: map[string]int{},
		GetCounts:  map[string]int{},
		Objects: map[string][]unstructured.Unstructured{
			"localqueues": {testLocalQueueObject("default", "default", "default-cq")},
		},
	}

	orc := newTestGKEOrchestrator(&mockExecutor{})
	orc.kubeClient = kc
	job := &orchestrator.JobDefinition{KueueQueueName: ""}
	if err := orc.configureClusterEnvironment(job); err != nil {
		t.Fatalf("configureClusterEnvironment failed: %v", err)
	}
	if job.KueueQueueName != "default" {
		t.Errorf("job.KueueQueueName = %q, want %q", job.KueueQueueName, "default")
	}
	if kc.ListCounts["localqueues"] != 1 {
		t.Errorf("localqueue list calls = %d, want 1", kc.ListCounts["localqueues"])
	}
	if kc.GetCounts["localqueues"] != 0 {
		t.Errorf("localqueue get calls = %d, want 0 when auto-discovered from list", kc.GetCounts["localqueues"])
	}
	if got := orc.localQueueClusterQueues["default/default"]; got != "default-cq" {
		t.Errorf("localQueueClusterQueues[default/default] = %q, want default-cq", got)
	}
}

func TestConfigureClusterEnvironment_ExplicitQueueDoesSingleGet(t *testing.T) {
	kc := &MockKubeClient{
		Namespace:  "default",
		ListCounts: map[string]int{},
		GetCounts:  map[string]int{},
		Objects: map[string][]unstructured.Unstructured{
			"localqueues": {testLocalQueueObject("default", "custom-queue", "custom-cq")},
		},
	}

	orc := newTestGKEOrchestrator(&mockExecutor{})
	orc.kubeClient = kc
	job := &orchestrator.JobDefinition{KueueQueueName: "custom-queue"}
	if err := orc.configureClusterEnvironment(job); err != nil {
		t.Fatalf("configureClusterEnvironment failed: %v", err)
	}
	if job.KueueQueueName != "custom-queue" {
		t.Errorf("job.KueueQueueName = %q, want %q", job.KueueQueueName, "custom-queue")
	}
	if kc.ListCounts["localqueues"] != 0 {
		t.Errorf("localqueue list calls = %d, want 0 when explicit --queue is provided", kc.ListCounts["localqueues"])
	}
	if kc.GetCounts["localqueues"] != 1 {
		t.Errorf("localqueue get calls = %d, want 1 when explicit --queue is provided", kc.GetCounts["localqueues"])
	}
}

func TestConfigureClusterEnvironment_NoQueuesFoundSkipsRedundantGetAndList(t *testing.T) {
	origPrompt := shell.PromptYesNo
	t.Cleanup(func() { shell.PromptYesNo = origPrompt })
	shell.PromptYesNo = func(prompt string) bool { return false }

	kc := &MockKubeClient{
		Namespace:  "default",
		ListCounts: map[string]int{},
		GetCounts:  map[string]int{},
	}

	orc := newTestGKEOrchestrator(&mockExecutor{})
	orc.kubeClient = kc
	orc.isInteractiveFunc = func() bool { return true }
	job := &orchestrator.JobDefinition{KueueQueueName: ""}
	err := orc.configureClusterEnvironment(job)
	if err == nil || !strings.Contains(err.Error(), "user declined") {
		t.Fatalf("expected user declined error when user declines to create default queues, got %v", err)
	}
	if kc.ListCounts["localqueues"] != 1 {
		t.Errorf("localqueue list calls = %d, want 1 (should not re-list when initial list returned 0 queues)", kc.ListCounts["localqueues"])
	}
	if kc.GetCounts["localqueues"] != 0 {
		t.Errorf("localqueue get calls = %d, want 0 (initial list already proved 'default' does not exist)", kc.GetCounts["localqueues"])
	}
}

func TestEnsureAndValidatePriorityClass_ForbiddenSingleList(t *testing.T) {
	kc := &MockKubeClient{
		ListCounts: map[string]int{},
		ListErrs: map[string]error{
			"priorityclasses": apierrors.NewForbidden(priorityClassGVR.GroupResource(), "", errors.New("forbidden")),
		},
	}

	orc := &GKEOrchestrator{kubeClient: kc}
	if err := orc.ensureAndValidatePriorityClass("high"); err != nil {
		t.Fatalf("ensureAndValidatePriorityClass should skip and succeed on 403 Forbidden, got: %v", err)
	}
	if kc.ListCounts["priorityclasses"] != 1 {
		t.Errorf("priorityclass ListResources calls on 403 Forbidden = %d, want 1", kc.ListCounts["priorityclasses"])
	}
}

func TestWaitForKueueWebhook_RolloutBeforeDeploymentGet(t *testing.T) {
	var callOrder []string
	var mu sync.Mutex
	record := func(step string) {
		mu.Lock()
		callOrder = append(callOrder, step)
		mu.Unlock()
	}
	mock := &mockExecutor{
		executeCommandFunc: func(name string, args ...string) shell.CommandResult {
			if strings.Contains(name+" "+strings.Join(args, " "), "kubectl rollout status") {
				record("rollout")
			}
			return shell.CommandResult{ExitCode: 0}
		},
	}
	kc := &MockKubeClient{
		ListFunc: func(gvr schema.GroupVersionResource, ns, sel, fs string) ([]unstructured.Unstructured, error) {
			if gvr.Resource == "endpointslices" {
				record("get-endpointslice")
				return []unstructured.Unstructured{testEndpointSliceObject("kueue-system", "kueue-webhook-service", true, "10.4.1.3")}, nil
			}
			return nil, nil
		},
	}

	orc := &GKEOrchestrator{executor: mock, kubeClient: kc}
	if err := orc.waitForKueueWebhook(); err != nil {
		t.Fatalf("waitForKueueWebhook failed: %v", err)
	}
	if len(callOrder) < 2 || callOrder[0] != "rollout" || callOrder[1] != "get-endpointslice" {
		t.Errorf("waitForKueueWebhook call order = %v, want [rollout get-endpointslice ...]", callOrder)
	}
}

func TestGetKueueVersion_SidecarInKueueRepoBeforeManager(t *testing.T) {
	raw := `{"spec":{"template":{"spec":{"containers":[` +
		`{"name":"kube-rbac-proxy","image":"us-docker.pkg.dev/my-proj/kueue-mirror/kube-rbac-proxy:v0.18.0"},` +
		`{"name":"manager","image":"us-docker.pkg.dev/my-proj/kueue-mirror/kueue:v0.16.1"}` +
		`]}}}}`
	var dep appsv1.Deployment
	if err := json.Unmarshal([]byte(raw), &dep); err != nil {
		t.Fatalf("failed to unmarshal deployment JSON: %v", err)
	}

	orc := &GKEOrchestrator{}
	ver, err := orc.getKueueVersion(&dep)
	if err != nil {
		t.Fatalf("getKueueVersion failed: %v", err)
	}
	if ver != "v0.16.1" {
		t.Errorf("getKueueVersion() = %q, want %q (manager container version)", ver, "v0.16.1")
	}
}

func TestGetKueueVersion_ImageRefFormats(t *testing.T) {
	t.Parallel()
	orc := &GKEOrchestrator{}
	for _, tc := range []struct {
		name    string
		image   string
		want    string
		wantErr string
	}{
		{name: "registry with port, tag, and digest", image: "localhost:5000/kueue/kueue:v0.16.1@sha256:abcdef", want: "v0.16.1"},
		{name: "registry with port and no tag", image: "localhost:5000/kueue/kueue", wantErr: "no tag found in Kueue image"},
		{name: "trailing colon empty tag", image: "registry.k8s.io/kueue/kueue:", wantErr: "no tag found in Kueue image"},
		{name: "digest only", image: "registry.k8s.io/kueue/kueue@sha256:abcdef", wantErr: "no tag found in Kueue image"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dep := appsv1.Deployment{}
			dep.Spec.Template.Spec.Containers = []corev1.Container{{Name: "manager", Image: tc.image}}
			got, err := orc.getKueueVersion(&dep)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("getKueueVersion(%q) err = %v, want substring %q", tc.image, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("getKueueVersion(%q) unexpected err: %v", tc.image, err)
			}
			if got != tc.want {
				t.Errorf("getKueueVersion(%q) = %q, want %q", tc.image, got, tc.want)
			}
		})
	}
}

func TestCheckAndInstallKueue_SharedClusterForbidden(t *testing.T) {
	rolloutCalls := 0
	mock := &mockExecutor{
		executeCommandFunc: func(name string, args ...string) shell.CommandResult {
			if strings.Contains(name+" "+strings.Join(args, " "), "kubectl rollout status") {
				rolloutCalls++
				return shell.CommandResult{ExitCode: 1, Stderr: "Error from server (Forbidden): forbidden"}
			}
			return shell.CommandResult{ExitCode: 0}
		},
	}
	kc := &MockKubeClient{
		GetCounts:  map[string]int{},
		ListCounts: map[string]int{},
		GetErrs: map[string]error{
			"customresourcedefinitions": apierrors.NewForbidden(crdGVR.GroupResource(), "clusterqueues.kueue.x-k8s.io", errors.New("forbidden")),
			"deployments":               apierrors.NewForbidden(deploymentGVR.GroupResource(), "kueue-controller-manager", errors.New("forbidden")),
		},
		ListErrs: map[string]error{
			"endpointslices": apierrors.NewForbidden(endpointSliceGVR.GroupResource(), "kueue-webhook-service", errors.New("forbidden")),
		},
	}

	orc := &GKEOrchestrator{executor: mock, kubeClient: kc}
	if err := resolveKueueOnlyForTest(orc, "test-cluster"); err != nil {
		t.Fatalf("resolveKueueOnlyForTest should succeed on 403 Forbidden in shared cluster, got: %v", err)
	}
	if kc.GetCounts["deployments"] != 1 {
		t.Errorf("deployment GetResource calls = %d, want 1", kc.GetCounts["deployments"])
	}
	if kc.ListCounts["endpointslices"] != 1 {
		t.Errorf("endpointslices ListResources calls = %d, want 1", kc.ListCounts["endpointslices"])
	}
	if rolloutCalls != 0 {
		t.Errorf("kubectl rollout status calls = %d, want 0 when deployment GET already returned 403 Forbidden", rolloutCalls)
	}

	// Direct waitForKueueWebhookFast(nil) (used after fresh install) still fails open on rollout 403.
	if err := orc.waitForKueueWebhookFast(nil); err != nil {
		t.Fatalf("waitForKueueWebhookFast(nil) on rollout 403 err = %v, want nil", err)
	}
	if rolloutCalls != 1 {
		t.Errorf("direct waitForKueueWebhookFast(nil) rollout calls = %d, want 1", rolloutCalls)
	}
}

func TestAirGapAndSafeReinstall_DownloadBeforeDelete(t *testing.T) {
	t.Run("downloadManifests_fast_fails_when_air_gapped", func(t *testing.T) {
		t.Setenv(shell.AirGappedEnvVar, "true")
		httpCalls := 0
		orc := &GKEOrchestrator{
			httpClient: &mockHTTPClient{
				getFunc: func(string) (*http.Response, error) {
					httpCalls++
					return nil, errors.New("unexpected network call")
				},
			},
		}
		_, err := orc.downloadManifests("https://github.com/kubernetes-sigs/kueue/releases/download/v0.15.2/manifests.yaml")
		if err == nil || !strings.Contains(err.Error(), shell.AirGappedEnvVar) {
			t.Fatalf("downloadManifests(air-gapped) error = %v, want %s fast-fail", err, shell.AirGappedEnvVar)
		}
		if httpCalls != 0 {
			t.Fatalf("downloadManifests(air-gapped) HTTP calls = %d, want 0", httpCalls)
		}
	})

	t.Run("reinstall_aborts_before_delete_on_download_validation_or_write_failure", func(t *testing.T) {
		assertReinstallAbortsBeforeDelete(t)
	})

	t.Run("air_gap_fast_fails_before_rbac_or_prompt", func(t *testing.T) {
		assertAirGapFastFailBeforeRBAC(t)
	})

	t.Run("reinstall_downloads_and_writes_before_delete_and_logs_target_version", func(t *testing.T) {
		assertHappyPathKueueReinstallOrder(t)
	})
}

func assertReinstallAbortsBeforeDelete(t *testing.T) {
	t.Helper()
	t.Setenv(shell.AirGappedEnvVar, "")
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	origPrompt := shell.PromptYesNoDefaultNo
	t.Cleanup(func() { shell.PromptYesNoDefaultNo = origPrompt })
	shell.PromptYesNoDefaultNo = func(string) bool { return true }

	deleteCalled := false
	mock := &mockExecutor{
		executeCommandFunc: func(name string, args ...string) shell.CommandResult {
			if strings.Contains(name+" "+strings.Join(args, " "), "delete") {
				deleteCalled = true
			}
			return shell.CommandResult{ExitCode: 0}
		},
	}
	orc := &GKEOrchestrator{
		kubeContext:       "k8s-ctx",
		executor:          mock,
		isInteractiveFunc: func() bool { return true },
		httpClient: &mockHTTPClient{
			getFunc: func(string) (*http.Response, error) {
				return nil, errors.New("github unreachable")
			},
		},
	}
	if err := orc.handleKueueReinstallation("v0.15.2", "incomplete", true); err == nil || !strings.Contains(err.Error(), "github unreachable") {
		t.Fatalf("handleKueueReinstallation(download error) = %v, want github unreachable", err)
	}
	if deleteCalled {
		t.Fatal("DeleteAllKueueResources ran before manifest download succeeded")
	}

	assertInvalidManifestBodiesAbortBeforeDelete(t, orc, &deleteCalled)
	assertUnwritableHomeAbortsBeforeDelete(t, orc, &deleteCalled)
}

func assertInvalidManifestBodiesAbortBeforeDelete(t *testing.T, orc *GKEOrchestrator, deleteCalled *bool) {
	t.Helper()
	for _, tc := range []struct {
		name       string
		body       string
		wantSubstr string
	}{
		{
			name:       "html_scalar_body",
			body:       "<html>proxy error</html>",
			wantSubstr: "expected Kubernetes manifest object with apiVersion and kind",
		},
		{
			name:       "json_map_missing_apiversion_and_kind",
			body:       `{"message":"API rate limit exceeded"}`,
			wantSubstr: "expected Kubernetes manifest object with apiVersion and kind",
		},
		{
			name:       "yaml_map_missing_kind",
			body:       "apiVersion: v1\nmetadata:\n  name: incomplete\n",
			wantSubstr: "expected Kubernetes manifest object with apiVersion and kind",
		},
		{
			name:       "empty_document_stream",
			body:       "---\n# comments only\n---\n",
			wantSubstr: "manifest stream is empty",
		},
	} {
		orc.httpClient = &mockHTTPClient{
			getFunc: func(string) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(tc.body)),
				}, nil
			},
		}
		err := orc.handleKueueReinstallation("v0.15.2", "incomplete", true)
		if err == nil || !strings.Contains(err.Error(), tc.wantSubstr) {
			t.Fatalf("handleKueueReinstallation(%s) = %v, want substring %q", tc.name, err, tc.wantSubstr)
		}
		if *deleteCalled {
			t.Fatalf("DeleteAllKueueResources ran despite invalid manifest (%s)", tc.name)
		}
	}
}

func assertUnwritableHomeAbortsBeforeDelete(t *testing.T, orc *GKEOrchestrator, deleteCalled *bool) {
	t.Helper()
	blockedHome := t.TempDir()
	// Placing a regular file at ~/.gcluster fails MkdirAll(~/.gcluster/generated) deterministically even when running as root.
	if err := os.WriteFile(filepath.Join(blockedHome, ".gcluster"), []byte("blocker"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", blockedHome)
	t.Setenv("USERPROFILE", blockedHome)
	orc.httpClient = &mockHTTPClient{
		getFunc: func(string) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: kueue-system\n")),
			}, nil
		},
	}
	err := orc.handleKueueReinstallation("v0.15.2", "incomplete", true)
	if err == nil || !strings.Contains(err.Error(), "failed to create directory for generated manifests") {
		t.Fatalf("handleKueueReinstallation(unwritable HOME) = %v, want directory creation error", err)
	}
	if *deleteCalled {
		t.Fatal("DeleteAllKueueResources ran before local kueue.yaml manifest write succeeded")
	}
}

func assertAirGapFastFailBeforeRBAC(t *testing.T) {
	t.Helper()
	t.Setenv(shell.AirGappedEnvVar, "true")
	origPrompt := shell.PromptYesNo
	t.Cleanup(func() { shell.PromptYesNo = origPrompt })
	promptCalled := false
	shell.PromptYesNo = func(string) bool {
		promptCalled = true
		return true
	}

	canICalled := false
	airGapOrc := &GKEOrchestrator{
		kubeContext: "gke-ctx",
		kubeClient:  &MockKubeClient{},
		httpClient: &mockHTTPClient{
			getFunc: func(string) (*http.Response, error) {
				t.Errorf("unexpected outbound HTTP call while %s=true", shell.AirGappedEnvVar)
				return nil, errors.New("forbidden outbound HTTP")
			},
		},
		executor: &mockExecutor{
			executeCommandFunc: func(name string, args ...string) shell.CommandResult {
				full := name + " " + strings.Join(args, " ")
				if strings.Contains(full, "auth can-i") {
					canICalled = true
				}
				return shell.CommandResult{ExitCode: 0, Stdout: "yes"}
			},
		},
	}
	if err := airGapOrc.installJobSetOnFreshCluster(); err == nil || !strings.Contains(err.Error(), shell.AirGappedEnvVar) {
		t.Fatalf("installJobSetOnFreshCluster(air-gapped) = %v, want %s error", err, shell.AirGappedEnvVar)
	}
	if err := airGapOrc.installKueueOnFreshCluster("v0.15.2", "clus"); err == nil || !strings.Contains(err.Error(), shell.AirGappedEnvVar) {
		t.Fatalf("installKueueOnFreshCluster(air-gapped) = %v, want %s error", err, shell.AirGappedEnvVar)
	}
	if canICalled || promptCalled {
		t.Fatalf("air-gapped installation ran can-i=%v prompt=%v, want both false", canICalled, promptCalled)
	}
}

func assertHappyPathKueueReinstallOrder(t *testing.T) {
	t.Helper()
	t.Setenv(shell.AirGappedEnvVar, "")
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	origPrompt := shell.PromptYesNo
	t.Cleanup(func() { shell.PromptYesNo = origPrompt })
	origPromptNo := shell.PromptYesNoDefaultNo
	t.Cleanup(func() { shell.PromptYesNoDefaultNo = origPromptNo })
	shell.PromptYesNoDefaultNo = func(string) bool { return true }

	manifestPath := filepath.Join(home, ".gcluster", "generated", kueueManifestFile("gke-ctx"))
	var events []string
	applyMustFail := false
	mock := &mockExecutor{
		executeCommandFunc: func(name string, args ...string) shell.CommandResult {
			full := name + " " + strings.Join(args, " ")
			if name == "kubectl" && !strings.HasPrefix(strings.Join(args, " "), "--context gke-ctx ") {
				t.Errorf("unpinned kubectl call in handleKueueReinstallation: %q", full)
			}
			if strings.Contains(full, "delete crd") {
				if _, statErr := os.Stat(manifestPath); statErr != nil {
					t.Errorf("kueue.yaml not written to disk before DeleteAllKueueResources: %v", statErr)
				}
			}
			if applyMustFail && strings.Contains(full, "apply -f") {
				return shell.CommandResult{ExitCode: 1, Stderr: "apiserver webhook timeout"}
			}
			recordKueueReinstallEvent(full, &events)
			return shell.CommandResult{ExitCode: 0}
		},
	}
	orc := &GKEOrchestrator{
		kubeContext:       "gke-ctx",
		executor:          mock,
		isInteractiveFunc: func() bool { return true },
		kubeClient: &MockKubeClient{
			Objects: map[string][]unstructured.Unstructured{
				"deployments":    {testKueueDeploymentObject("v0.15.2", 1, 1)},
				"endpointslices": {testEndpointSliceObject("kueue-system", "kueue-webhook-service", true, "10.0.0.1")},
			},
		},
		httpClient: &mockHTTPClient{
			getFunc: func(string) (*http.Response, error) {
				events = append(events, "download")
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: kueue-system\n")),
				}, nil
			},
		},
	}
	snapLogs, restoreLogs := logging.CaptureForTesting(t)
	defer restoreLogs()
	if err := orc.handleKueueReinstallation("v0.15.2", "incomplete", true); err != nil {
		t.Fatalf("handleKueueReinstallation(happy path) error = %v", err)
	}
	wantOrder := []string{"download", "delete", "apply"}
	if len(events) < 3 || !slices.Equal(events[:3], wantOrder) {
		t.Fatalf("reinstall event order = %v, want prefix %v", events, wantOrder)
	}
	infoOut, _ := snapLogs()
	if !strings.Contains(infoOut, "Installing Kueue version v0.15.2...") {
		t.Errorf("info logs missing target version message; got:\n%s", infoOut)
	}

	applyMustFail = true
	applyErr := orc.handleKueueReinstallation("v0.15.2", "incomplete", true)
	wantRecovery := "kubectl --context gke-ctx apply -f"
	if applyErr == nil || !strings.Contains(applyErr.Error(), wantRecovery) {
		t.Fatalf("handleKueueReinstallation(apply failure) = %v, want recovery hint %q", applyErr, wantRecovery)
	}

	applyMustFail = false
	assertFreshKueueInstallSkipsDelete(t, orc, &events)
}

func assertFreshKueueInstallSkipsDelete(t *testing.T, orc *GKEOrchestrator, events *[]string) {
	t.Helper()
	*events = nil
	var freshPrompt string
	shell.PromptYesNo = func(p string) bool {
		freshPrompt = p
		return true
	}
	if err := orc.handleKueueReinstallation("v0.15.2", "Kueue is not installed.", false); err != nil {
		t.Fatalf("handleKueueReinstallation(kueueInstalled=false) error = %v", err)
	}
	if strings.Contains(freshPrompt, "deletes all") {
		t.Errorf("kueueInstalled=false prompt unexpectedly warned about deleting Kueue resources:\n%s", freshPrompt)
	}
	if slices.Contains(*events, "delete") {
		t.Errorf("kueueInstalled=false must not delete Kueue CRDs, events=%v", *events)
	}
	if !slices.Equal(*events, []string{"download", "apply"}) {
		t.Errorf("kueueInstalled=false events = %v, want [download apply]", *events)
	}
}

func recordKueueReinstallEvent(full string, events *[]string) {
	if strings.Contains(full, "delete crd") {
		*events = append(*events, "delete")
	}
	if strings.Contains(full, "apply -f") && strings.HasSuffix(full, kueueManifestFile("gke-ctx")) {
		*events = append(*events, "apply")
	}
}

func TestKueueProbes_DoNotMisclassifyExecPluginNotFoundOrTransportErrors(t *testing.T) {
	t.Run("missing_exec_plugin_returns_error_not_missing_kueue", func(t *testing.T) {
		kc := &MockKubeClient{
			GetErr: errors.New(`exec: "gke-gcloud-auth-plugin": executable file not found in $PATH`),
		}
		if _, _, err := probeGVRResourceExists(kc, crdGVR, "Kueue CRD", kueueCRDName, ""); err == nil || !strings.Contains(err.Error(), "gke-gcloud-auth-plugin") {
			t.Errorf("probeGVRResourceExists(missing exec plugin) = %v, want exec plugin error", err)
		}
		if _, _, _, err := probeKueueDeploymentWithClient(kc); err == nil || !strings.Contains(err.Error(), "gke-gcloud-auth-plugin") {
			t.Errorf("probeKueueDeploymentWithClient(missing exec plugin) = %v, want exec plugin error", err)
		}
	})

	t.Run("transport_error_is_wrapped_and_preserved", func(t *testing.T) {
		transportErr := errors.New("connection reset by peer")
		kc := &MockKubeClient{GetErr: transportErr}
		if _, _, err := probeGVRResourceExists(kc, crdGVR, "Kueue CRD", kueueCRDName, ""); !errors.Is(err, transportErr) {
			t.Errorf("probeGVRResourceExists() = %v, want wrapped %v", err, transportErr)
		}
		if _, _, _, err := probeKueueDeploymentWithClient(kc); !errors.Is(err, transportErr) {
			t.Errorf("probeKueueDeploymentWithClient() = %v, want wrapped %v", err, transportErr)
		}
	})

	t.Run("kubectlCommandError_empty_output_and_nil_err", func(t *testing.T) {
		err := kubectlCommandError("probe failed", shell.CommandResult{ExitCode: 2})
		if err == nil || !strings.Contains(err.Error(), "exit status 2") {
			t.Errorf("kubectlCommandError() = %v, want exit status 2", err)
		}
	})
}

func TestParseKueueWorkloadStatus(t *testing.T) {
	g := newTestGKEOrchestrator(nil)

	tests := []struct {
		name       string
		obj        map[string]interface{}
		wantStatus string
	}{
		{
			name: "Admitted",
			obj: map[string]interface{}{
				"status": map[string]interface{}{
					"conditions": []interface{}{
						map[string]interface{}{
							"type":               "Admitted",
							"status":             "True",
							"lastTransitionTime": "2026-04-13T07:00:00Z",
						},
					},
				},
			},
			wantStatus: "Admitted",
		},
		{
			name: "QuotaReserved",
			obj: map[string]interface{}{
				"status": map[string]interface{}{
					"conditions": []interface{}{
						map[string]interface{}{
							"type":               "QuotaReserved",
							"status":             "True",
							"lastTransitionTime": "2026-04-13T07:00:00Z",
						},
					},
				},
			},
			wantStatus: "QuotaReserved",
		},
		{
			name: "Evicted",
			obj: map[string]interface{}{
				"status": map[string]interface{}{
					"conditions": []interface{}{
						map[string]interface{}{
							"type":               "Evicted",
							"status":             "True",
							"lastTransitionTime": "2026-04-13T07:00:00Z",
						},
					},
				},
			},
			wantStatus: "Evicted",
		},
		{
			name: "LatestConditionTakesPrecedence",
			obj: map[string]interface{}{
				"status": map[string]interface{}{
					"conditions": []interface{}{
						map[string]interface{}{
							"type":               "QuotaReserved",
							"status":             "True",
							"lastTransitionTime": "2026-04-13T07:00:00Z",
						},
						map[string]interface{}{
							"type":               "Admitted",
							"status":             "True",
							"lastTransitionTime": "2026-04-13T07:05:00Z",
						},
					},
				},
			},
			wantStatus: "Admitted",
		},
		{
			name: "UnknownIfNoTrueConditions",
			obj: map[string]interface{}{
				"status": map[string]interface{}{
					"conditions": []interface{}{
						map[string]interface{}{
							"type":               "Admitted",
							"status":             "False",
							"lastTransitionTime": "2026-04-13T07:05:00Z",
						},
					},
				},
			},
			wantStatus: "Unknown",
		},
		{
			name: "UnknownIfNoConditions",
			obj: map[string]interface{}{
				"status": map[string]interface{}{
					"conditions": []interface{}{},
				},
			},
			wantStatus: "Unknown",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := g.parseKueueWorkloadStatus(tt.obj)
			if got != tt.wantStatus {
				t.Errorf("parseKueueWorkloadStatus() = %v, want %v", got, tt.wantStatus)
			}
		})
	}
}

func TestListKueueWorkloads_V1Beta2ToV1Beta1Fallback(t *testing.T) {
	t.Parallel()
	var seenVersions []string
	dyn := &versionTrackingDynamicClient{
		listByGVR: func(gvr schema.GroupVersionResource, _ string, _ metav1.ListOptions) (*unstructured.UnstructuredList, error) {
			seenVersions = append(seenVersions, gvr.Version)
			if gvr.Version == "v1beta2" {
				return nil, apierrors.NewNotFound(gvr.GroupResource(), "workloads")
			}
			return &unstructured.UnstructuredList{
				Items: []unstructured.Unstructured{{Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": "wl-v1beta1"},
					"status": map[string]interface{}{
						"conditions": []interface{}{map[string]interface{}{"type": "QuotaReserved", "status": "True", "lastTransitionTime": "2026-01-01T00:00:00Z"}},
					},
				}}},
			}, nil
		},
	}

	wlList, err := listKueueWorkloads(dyn, "default", "uid-1")
	if err != nil || len(wlList.Items) != 1 || wlList.Items[0].GetName() != "wl-v1beta1" {
		t.Fatalf("listKueueWorkloads() = (%+v, %v), want [wl-v1beta1]", wlList, err)
	}
	if !slices.Equal(seenVersions, []string{"v1beta2", "v1beta1"}) {
		t.Errorf("queried versions = %v, want [v1beta2 v1beta1]", seenVersions)
	}

	// 403 Forbidden must propagate without falling back to v1beta1.
	seenVersions = nil
	forbiddenDyn := &versionTrackingDynamicClient{
		listByGVR: func(gvr schema.GroupVersionResource, _ string, _ metav1.ListOptions) (*unstructured.UnstructuredList, error) {
			seenVersions = append(seenVersions, gvr.Version)
			return nil, apierrors.NewForbidden(gvr.GroupResource(), "workloads", errors.New("denied"))
		},
	}
	if _, err := listKueueWorkloads(forbiddenDyn, "default", "uid-1"); !apierrors.IsForbidden(err) {
		t.Fatalf("listKueueWorkloads(403) err = %v, want Forbidden", err)
	}
	if !slices.Equal(seenVersions, []string{"v1beta2"}) {
		t.Errorf("queried versions on 403 = %v, want [v1beta2] only", seenVersions)
	}
}

func TestEnsureJobQueueCoverage(t *testing.T) {
	for _, tc := range []struct {
		name         string
		mode         orchestrator.Type
		kueueEnabled bool
		job          orchestrator.JobDefinition
		profile      JobProfile
		lqErr        error
		cqCovered    []string
		wantCalls    int
		wantErr      string
	}{
		{
			name:         "kueue disabled skips coverage check",
			kueueEnabled: false,
			job:          orchestrator.JobDefinition{KueueQueueName: "my-lq", CPURequest: "4"},
			profile:      JobProfile{IsCPUMachine: true},
			wantCalls:    0,
		},
		{
			name:         "dry-run skips coverage check",
			kueueEnabled: true,
			job:          orchestrator.JobDefinition{KueueQueueName: "my-lq", DryRunManifest: "out.yaml", CPURequest: "4"},
			profile:      JobProfile{IsCPUMachine: true},
			wantCalls:    0,
		},
		{
			name:         "TypeK8s unqueued submission with empty queue skips coverage check",
			mode:         orchestrator.TypeK8s,
			kueueEnabled: true,
			job:          orchestrator.JobDefinition{CPURequest: "4"},
			profile:      JobProfile{IsCPUMachine: true},
			wantCalls:    0,
		},
		{
			name:         "TypeK8s 403 Forbidden reading LocalQueue warns and skips ClusterQueue check",
			mode:         orchestrator.TypeK8s,
			kueueEnabled: true,
			job:          orchestrator.JobDefinition{KueueQueueName: "my-lq", CPURequest: "4"},
			profile:      JobProfile{IsCPUMachine: true},
			lqErr:        apierrors.NewForbidden(kueueGVR(kueueAPIVersion, "localqueues").GroupResource(), "my-lq", errors.New("forbidden")),
			wantCalls:    1,
		},
		{
			name:         "TypeK8s empty ClusterQueue reports missing coverage without GKE reconciliation",
			mode:         orchestrator.TypeK8s,
			kueueEnabled: true,
			job:          orchestrator.JobDefinition{KueueQueueName: "my-lq", CPURequest: "4", MemoryRequest: "8Gi"},
			profile:      JobProfile{IsCPUMachine: true},
			wantCalls:    2,
			wantErr:      "missing required resource coverage for 'cpu' and 'memory'",
		},
		{
			name:         "non-CPU non-Pathways without overrides skips coverage check",
			kueueEnabled: true,
			job:          orchestrator.JobDefinition{KueueQueueName: "my-lq"},
			profile:      JobProfile{IsCPUMachine: false},
			wantCalls:    0,
		},
		{
			name:         "full-node CPU without flags checks cpu coverage",
			kueueEnabled: true,
			job:          orchestrator.JobDefinition{KueueQueueName: "my-lq"},
			profile:      JobProfile{IsCPUMachine: true},
			cqCovered:    []string{"memory"},
			wantCalls:    2,
			wantErr:      "coverage for 'cpu'",
		},
		{
			name:         "full-node CPU passes on cpu-only ClusterQueue",
			kueueEnabled: true,
			job:          orchestrator.JobDefinition{KueueQueueName: "my-lq"},
			profile:      JobProfile{IsCPUMachine: true},
			cqCovered:    []string{"cpu"},
			wantCalls:    2,
		},
		{
			name:         "memory-only CPU job does not require cpu coverage",
			kueueEnabled: true,
			job:          orchestrator.JobDefinition{KueueQueueName: "my-lq", MemoryRequest: "16Gi"},
			profile:      JobProfile{IsCPUMachine: true},
			cqCovered:    []string{"memory"},
			wantCalls:    2,
		},
		{
			name:         "memory-only CPU job fails on cpu-only ClusterQueue",
			kueueEnabled: true,
			job:          orchestrator.JobDefinition{KueueQueueName: "my-lq", MemoryRequest: "16Gi"},
			profile:      JobProfile{IsCPUMachine: true},
			cqCovered:    []string{"cpu"},
			wantCalls:    2,
			wantErr:      "coverage for 'memory'",
		},
		{
			name:         "Pathways job checks both cpu and memory coverage",
			kueueEnabled: true,
			job:          orchestrator.JobDefinition{KueueQueueName: "my-lq", IsPathwaysJob: true},
			cqCovered:    []string{"cpu"},
			wantCalls:    2,
			wantErr:      "coverage for 'memory'",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kc := &MockKubeClient{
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
			orc := newTestGKEOrchestrator(NewMockExecutor(nil))
			orc.kubeClient = kc
			if tc.mode != "" {
				orc.mode = tc.mode
			}
			orc.namespace = "ml"
			orc.addons = addonPlan{resolved: true, jobSetEnabled: true, kueueEnabled: tc.kueueEnabled}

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
			wantQueue: defaultLocalQueue,
		},
		{
			name:      "forbidden_list_localqueues_omits_queue_label",
			kueueOn:   true,
			listErr:   apierrors.NewForbidden(kueueGVR(kueueAPIVersion, "localqueues").GroupResource(), "", errors.New("forbidden")),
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
			mockExec := NewMockExecutor(nil)
			orc := newTestGKEOrchestrator(mockExec)
			orc.mode = orchestrator.TypeK8s
			orc.namespace = "ml-ns"
			orc.addons = addonPlan{resolved: true, jobSetEnabled: true, kueueEnabled: tc.kueueOn}
			var lqObjs []unstructured.Unstructured
			for _, q := range tc.queues {
				lqObjs = append(lqObjs, testLocalQueueObject("ml-ns", q, q))
			}
			kc := &MockKubeClient{
				Namespace: "ml-ns",
				Objects:   map[string][]unstructured.Unstructured{"localqueues": lqObjs},
				ListErrs:  map[string]error{"localqueues": tc.listErr},
			}
			orc.kubeClient = kc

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
				t.Errorf("must never apply ClusterQueue/LocalQueue in TypeK8s mode (applied=%d, shell=%v)", len(kc.Applied), mockExec.calls)
			}
		})
	}
}

func TestValidateK8sPriorityClass(t *testing.T) {
	tests := []struct {
		name      string
		requested string
		kc        KubeClient
		wantErr   string
	}{
		{
			name:      "exists_succeeds",
			requested: "high",
			kc: &MockKubeClient{
				Objects: map[string][]unstructured.Unstructured{"priorityclasses": {testPriorityClassObject("high")}},
			},
		},
		{
			name:      "forbidden_warns_and_proceeds",
			requested: "high",
			kc: &MockKubeClient{
				GetErr: apierrors.NewForbidden(priorityClassGVR.GroupResource(), "high", errors.New("denied")),
			},
		},
		{
			name:      "invalid_flag_like_name_rejected_before_api_call",
			requested: "-A",
			kc: &MockKubeClient{
				Objects: map[string][]unstructured.Unstructured{"priorityclasses": {testPriorityClassObject("system-cluster-critical")}},
			},
			wantErr: `invalid priority class name "-A"`,
		},
		{
			name:      "not_found_fails_fast",
			requested: "missing-pc",
			kc:        &MockKubeClient{},
			wantErr:   `priority class "missing-pc" does not exist`,
		},
		{
			name:      "user_controlled_forbidden_name_does_not_bypass_not_found",
			requested: "403-forbidden-pc",
			kc:        &MockKubeClient{},
			wantErr:   `priority class "403-forbidden-pc" does not exist`,
		},
		{
			name:      "other_error_fails_fast",
			requested: "missing-pc",
			kc:        &MockKubeClient{GetErr: errors.New("Unable to connect to the server: i/o timeout")},
			wantErr:   "failed to verify PriorityClass",
		},
		{
			name:      "transport_error_is_propagated",
			requested: "missing-pc",
			kc:        &MockKubeClient{GetErr: errors.New("connection refused")},
			wantErr:   "connection refused",
		},
		{
			name:      "uninitialized_client_not_misclassified_as_missing_priorityclass",
			requested: "high",
			kc:        nil,
			wantErr:   "failed to verify PriorityClass",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			orc := newTestGKEOrchestrator(NewMockExecutor(nil))
			orc.mode = orchestrator.TypeK8s
			orc.kubeClient = tc.kc
			err := orc.validatePriorityClassForMode(tc.requested)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("validatePriorityClassForMode() err = %v, want substring %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("validatePriorityClassForMode() unexpected err = %v", err)
			}
		})
	}
}

func TestConfigureK8sKueueEnvironment_RBACAndNoMatchResilience(t *testing.T) {
	t.Run("explicit_queue_403_warns_and_proceeds", func(t *testing.T) {
		orc := newTestGKEOrchestrator(NewMockExecutor(nil))
		orc.mode = orchestrator.TypeK8s
		orc.kubeClient = &MockKubeClient{
			Namespace: "ml",
			GetErrs: map[string]error{
				"localqueues/ml/team-q": apierrors.NewForbidden(kueueGVR(kueueAPIVersion, "localqueues").GroupResource(), "team-q", errors.New("forbidden")),
			},
		}
		job := orchestrator.JobDefinition{KueueQueueName: "team-q"}
		if err := orc.configureK8sKueueEnvironment(&job, "ml"); err != nil {
			t.Fatalf("configureK8sKueueEnvironment(403 explicit queue) err = %v, want nil", err)
		}
		if job.KueueQueueName != "team-q" {
			t.Errorf("KueueQueueName = %q, want team-q", job.KueueQueueName)
		}
	})

	t.Run("nomatch_localqueue_crd_omits_queue_and_succeeds", func(t *testing.T) {
		orc := newTestGKEOrchestrator(NewMockExecutor(nil))
		orc.mode = orchestrator.TypeK8s
		orc.kubeClient = &MockKubeClient{
			Namespace: "ml",
			ListErrs: map[string]error{
				"localqueues": apierrors.NewNotFound(kueueGVR(kueueAPIVersion, "localqueues").GroupResource(), ""),
			},
		}
		job := orchestrator.JobDefinition{}
		if err := orc.configureK8sKueueEnvironment(&job, "ml"); err != nil {
			t.Fatalf("configureK8sKueueEnvironment(NoMatch) err = %v, want nil", err)
		}
		if job.KueueQueueName != "" {
			t.Errorf("KueueQueueName = %q, want empty", job.KueueQueueName)
		}
	})
}

func TestKueueTolerationsAndWebhookPerms(t *testing.T) {
	raw := "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: kueue-controller-manager\nspec:\n  template:\n    spec:\n      containers:\n      - name: manager\n---\napiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: other-controller\nspec:\n  template:\n    spec:\n      containers:\n      - name: other\n"
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	orc := newTestGKEOrchestrator(NewMockExecutor(nil))
	orc.kubeContext = "gke_p_us-central1_c"
	orc.httpClient = &mockHTTPClient{getFunc: func(string) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(raw)),
		}, nil
	}}
	manifestPath, err := orc.prepareKueueManifest(defaultKueueVersion)
	if err != nil {
		t.Fatalf("prepareKueueManifest() err = %v", err)
	}
	cleaned, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("ReadFile(%s) err = %v", manifestPath, err)
	}
	var docs []string
	for _, part := range strings.Split(string(cleaned), "---") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			docs = append(docs, trimmed)
		}
	}
	if len(docs) != 2 {
		t.Fatalf("expected 2 YAML docs in prepared Kueue manifest, got %d:\n%s", len(docs), string(cleaned))
	}
	for _, want := range []string{"nvidia.com/gpu", k8s.GKESystemTaintKey} {
		if !strings.Contains(docs[0], want) {
			t.Errorf("kueue-controller-manager missing toleration %q:\n%s", want, docs[0])
		}
		if strings.Contains(docs[1], want) {
			t.Errorf("non-Kueue Deployment must not receive toleration %q:\n%s", want, docs[1])
		}
	}
	if !slices.Contains(addonInstallPermissionChecks, permissionCheck{"create", "mutatingwebhookconfigurations.admissionregistration.k8s.io"}) ||
		!slices.Contains(addonInstallPermissionChecks, permissionCheck{"create", "validatingwebhookconfigurations.admissionregistration.k8s.io"}) {
		t.Errorf("addonInstallPermissionChecks missing webhook create checks: %+v", addonInstallPermissionChecks)
	}
	if wrapped := wrapKueueV1Beta2ApplyError("localqueue", errors.New(`no matches for kind "LocalQueue" in version "kueue.x-k8s.io/v1beta2"`)); !strings.Contains(wrapped.Error(), "--queue") || !strings.Contains(wrapped.Error(), disableKueueEnvVar) {
		t.Errorf("wrapKueueV1Beta2ApplyError(NoMatch) = %v, want actionable --queue / %s hint", wrapped, disableKueueEnvVar)
	}
}

func TestListKueueResource_CoreVersionFallbackAndPinning(t *testing.T) {
	var versions []string
	kc := &MockKubeClient{
		Namespace: "ml",
		ListFunc: func(gvr schema.GroupVersionResource, _, _, _ string) ([]unstructured.Unstructured, error) {
			versions = append(versions, gvr.Version)
			if gvr.Version == kueueAPIVersion {
				return nil, &apimeta.NoResourceMatchError{PartialResource: gvr}
			}
			return []unstructured.Unstructured{testLocalQueueObject("ml", "team-lq", "team-cq")}, nil
		},
	}
	orc := newTestGKEOrchestrator(NewMockExecutor(nil))
	orc.kubeClient = kc

	items, err := orc.listKueueResource(kc, "localqueues", "ml", "")
	if err != nil || len(items) != 1 || items[0].GetName() != "team-lq" {
		t.Fatalf("first listKueueResource() = (%v, %v), want [team-lq]", items, err)
	}
	if !slices.Equal(versions, []string{kueueAPIVersion, kueueFallbackAPIVersion}) {
		t.Errorf("first call versions = %v, want [%s %s]", versions, kueueAPIVersion, kueueFallbackAPIVersion)
	}

	versions = nil
	if _, err := orc.listKueueResource(kc, "resourceflavors", "", ""); err != nil {
		t.Fatalf("second listKueueResource() err = %v", err)
	}
	if !slices.Equal(versions, []string{kueueFallbackAPIVersion}) {
		t.Errorf("pinned call versions = %v, want [%s]", versions, kueueFallbackAPIVersion)
	}
}

func TestListKueueResource_TopologiesVersionFallbackAndPinning(t *testing.T) {
	var versions []string
	kc := &MockKubeClient{
		ListFunc: func(gvr schema.GroupVersionResource, _, _, _ string) ([]unstructured.Unstructured, error) {
			versions = append(versions, gvr.Version)
			if gvr.Version != kueueTopologyAlphaAPIVersion {
				return nil, apierrors.NewNotFound(gvr.GroupResource(), "")
			}
			return []unstructured.Unstructured{testTopologyObject("tpu-topo", "cloud.google.com/gke-tpu-slice-2x2-id")}, nil
		},
	}
	orc := newTestGKEOrchestrator(NewMockExecutor(nil))
	items, err := orc.listKueueResource(kc, "topologies", "", "")
	if err != nil || len(items) != 1 {
		t.Fatalf("listKueueResource(topologies) = (%v, %v), want 1 item", items, err)
	}
	if !slices.Equal(versions, []string{kueueAPIVersion, kueueFallbackAPIVersion, kueueTopologyAlphaAPIVersion}) {
		t.Errorf("topology versions tried = %v, want v1beta2->v1beta1->v1alpha1", versions)
	}
	if orc.kueueTopologyAPIVer != kueueTopologyAlphaAPIVersion || orc.kueueAPIVer != "" {
		t.Errorf("version pins = (topo=%q, core=%q), want (v1alpha1, \"\")", orc.kueueTopologyAPIVer, orc.kueueAPIVer)
	}

	versions = nil
	if _, err := orc.listKueueResource(kc, "topologies", "", ""); err != nil {
		t.Fatalf("second pinned listKueueResource(topologies) err = %v", err)
	}
	if !slices.Equal(versions, []string{kueueTopologyAlphaAPIVersion}) {
		t.Errorf("pinned topology call tried = %v, want [%s]", versions, kueueTopologyAlphaAPIVersion)
	}
}

func TestGetKueueResource_VersionFallbackAndNonFallback(t *testing.T) {
	t.Run("empty name fails fast without calling API", func(t *testing.T) {
		called := 0
		kc := &MockKubeClient{GetFunc: func(schema.GroupVersionResource, string, string) (*unstructured.Unstructured, error) {
			called++
			return nil, nil
		}}
		orc := newTestGKEOrchestrator(NewMockExecutor(nil))
		if _, err := orc.getKueueResource(kc, "localqueues", "ml", "   "); err == nil || !strings.Contains(err.Error(), "name cannot be empty") || called != 0 {
			t.Fatalf("empty name getKueueResource() err=%v called=%d, want name-cannot-be-empty error and 0 calls", err, called)
		}
	})

	t.Run("named-object 404 does not fall back and pins version", func(t *testing.T) {
		var tried []string
		kc := &MockKubeClient{GetFunc: func(gvr schema.GroupVersionResource, _, name string) (*unstructured.Unstructured, error) {
			tried = append(tried, gvr.Version)
			return nil, apierrors.NewNotFound(gvr.GroupResource(), name)
		}}
		orc := newTestGKEOrchestrator(NewMockExecutor(nil))
		if _, err := orc.getKueueResource(kc, "localqueues", "ml", "missing-lq"); !apierrors.IsNotFound(err) {
			t.Fatalf("named 404 err = %v, want NotFound", err)
		}
		if !slices.Equal(tried, []string{kueueAPIVersion}) || orc.kueueAPIVer != kueueAPIVersion {
			t.Errorf("named 404 tried=%v pin=%q, want [%s] and pinned", tried, orc.kueueAPIVer, kueueAPIVersion)
		}
	})

	t.Run("403 Forbidden does not fall back and does not pin version", func(t *testing.T) {
		gr := kueueGVR(kueueAPIVersion, "localqueues").GroupResource()
		var tried []string
		kc := &MockKubeClient{GetFunc: func(gvr schema.GroupVersionResource, _, name string) (*unstructured.Unstructured, error) {
			tried = append(tried, gvr.Version)
			return nil, apierrors.NewForbidden(gr, name, errors.New("denied"))
		}}
		orc := newTestGKEOrchestrator(NewMockExecutor(nil))
		if _, err := orc.getKueueResource(kc, "localqueues", "ml", "team-lq"); !apierrors.IsForbidden(err) {
			t.Fatalf("403 err = %v, want Forbidden", err)
		}
		if !slices.Equal(tried, []string{kueueAPIVersion}) || orc.kueueAPIVer != "" {
			t.Errorf("403 tried=%v pin=%q, want [%s] and unpinned", tried, orc.kueueAPIVer, kueueAPIVersion)
		}
	})

	t.Run("TypeK8s resolveExplicitK8sLocalQueue falls back v1beta2 to v1beta1", func(t *testing.T) {
		kc := &MockKubeClient{GetFunc: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
			if gvr.Version == kueueAPIVersion {
				return nil, &apimeta.NoResourceMatchError{PartialResource: gvr}
			}
			obj := testLocalQueueObject(ns, name, "legacy-cq")
			return &obj, nil
		}}
		orc := newTestGKEOrchestrator(NewMockExecutor(nil))
		orc.mode = orchestrator.TypeK8s
		orc.kubeClient = kc
		job := orchestrator.JobDefinition{KueueQueueName: "legacy-lq"}
		if err := orc.resolveExplicitK8sLocalQueue(&job, "ml"); err != nil {
			t.Fatalf("resolveExplicitK8sLocalQueue(v1beta1 fallback) err = %v", err)
		}
		if orc.localQueueClusterQueues["ml/legacy-lq"] != "legacy-cq" {
			t.Errorf("cached ClusterQueue = %q, want legacy-cq", orc.localQueueClusterQueues["ml/legacy-lq"])
		}
	})
}

func TestLocalQueueClusterQueueCache(t *testing.T) {
	t.Run("empty spec.clusterQueue caches lqName and avoids LocalQueue re-read in coverage check", func(t *testing.T) {
		kc := &MockKubeClient{
			Namespace: "ml",
			GetCounts: map[string]int{},
			Objects: map[string][]unstructured.Unstructured{
				"localqueues":   {testLocalQueueObject("ml", "solo-lq", "")},
				"clusterqueues": {testClusterQueueObject("solo-lq", "cpu", "memory")},
			},
		}
		orc := newTestGKEOrchestrator(NewMockExecutor(nil))
		orc.kubeClient = kc
		orc.namespace = "ml"
		orc.addons = addonPlan{resolved: true, jobSetEnabled: true, kueueEnabled: true}

		q, discovered, err := orc.resolveKueueQueue("", "ml")
		if err != nil || !discovered || q != "solo-lq" {
			t.Fatalf("resolveKueueQueue() = (%q, %v, %v), want (solo-lq, true, nil)", q, discovered, err)
		}
		if got := orc.localQueueClusterQueues["ml/solo-lq"]; got != "solo-lq" {
			t.Fatalf("cached ClusterQueue = %q, want solo-lq (non-empty fallback)", got)
		}

		err = orc.ensureJobQueueCoverage(orchestrator.JobDefinition{KueueQueueName: "solo-lq", CPURequest: "4"}, JobProfile{IsCPUMachine: true})
		if err != nil {
			t.Fatalf("ensureJobQueueCoverage() err = %v", err)
		}
		if got := kc.GetCounts["localqueues"]; got != 0 {
			t.Errorf("LocalQueue GetResource calls on cache hit = %d, want 0", got)
		}
		if got := kc.GetCounts["clusterqueues"]; got != 1 {
			t.Errorf("ClusterQueue GetResource calls = %d, want 1", got)
		}
	})

	t.Run("createDefaultQueues populates cache so subsequent coverage check skips LocalQueue read", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		mockExec := NewMockExecutor(nil)
		kc := &MockKubeClient{
			Namespace: "ml",
			GetCounts: map[string]int{},
			Objects: map[string][]unstructured.Unstructured{
				"clusterqueues": {testClusterQueueObject(defaultClusterQueue, "cpu", "memory")},
			},
		}
		orc := newTestGKEOrchestrator(mockExec)
		orc.kubeClient = kc
		orc.namespace = "ml"
		orc.addons = addonPlan{resolved: true, jobSetEnabled: true, kueueEnabled: true}
		orc.capacity = ClusterCapacity{Flavors: map[string]FlavorCapacity{"flavor-default": {CPUs: 16, MemoryGi: 64}}}
		orc.capacityResolved = true

		if err := orc.createDefaultQueues("new-lq", "ml"); err != nil {
			t.Fatalf("createDefaultQueues() err = %v", err)
		}
		if got := orc.localQueueClusterQueues["ml/new-lq"]; got != defaultClusterQueue {
			t.Fatalf("cached ClusterQueue after createDefaultQueues = %q, want %q", got, defaultClusterQueue)
		}
		if err := orc.ensureJobQueueCoverage(orchestrator.JobDefinition{KueueQueueName: "new-lq", CPURequest: "4"}, JobProfile{IsCPUMachine: true}); err != nil {
			t.Fatalf("ensureJobQueueCoverage() err = %v", err)
		}
		if got := kc.GetCounts["localqueues"]; got != 0 {
			t.Errorf("LocalQueue GetResource calls after createDefaultQueues = %d, want 0", got)
		}
	})
}

func TestEnsureResourceFlavorsAndCheckLocalQueueExists_ErrorSemantics(t *testing.T) {
	t.Run("EnsureResourceFlavors treats 404/NoMatch as empty and creates flavors", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		mockExec := NewMockExecutor(nil)
		kc := &MockKubeClient{
			ListErrs: map[string]error{
				"resourceflavors": apierrors.NewNotFound(kueueGVR(kueueAPIVersion, "resourceflavors").GroupResource(), ""),
			},
		}
		orc := newTestGKEOrchestrator(mockExec)
		orc.kubeClient = kc
		orc.capacity = ClusterCapacity{Flavors: map[string]FlavorCapacity{"flavor-default": {CPUs: 16, MemoryGi: 64}}}
		orc.capacityResolved = true

		if err := orc.EnsureResourceFlavors(); err != nil {
			t.Fatalf("EnsureResourceFlavors(404) err = %v, want nil", err)
		}
		if len(kc.Applied) != 1 || kc.Applied[0].Object.GetName() != "flavor-default" {
			t.Errorf("in-process apply calls = %+v, want 1 ResourceFlavor flavor-default", kc.Applied)
		}
		if got := len(commandsWithPrefix(mockExec, "kubectl apply")); got != 0 {
			t.Errorf("expected 0 kubectl apply subprocesses, got %d", got)
		}
	})

	t.Run("checkLocalQueueExists propagates 403 Forbidden as error", func(t *testing.T) {
		orc := newTestGKEOrchestrator(NewMockExecutor(nil))
		orc.kubeClient = &MockKubeClient{
			GetErrs: map[string]error{
				"localqueues/ml/team-q": apierrors.NewForbidden(kueueGVR(kueueAPIVersion, "localqueues").GroupResource(), "team-q", errors.New("denied")),
			},
		}
		exists, err := orc.checkLocalQueueExists("team-q", "ml")
		if exists || !apierrors.IsForbidden(err) {
			t.Fatalf("checkLocalQueueExists(403) = (%v, %v), want (false, Forbidden)", exists, err)
		}
	})
}

func TestKueueResource_NamespaceValidation(t *testing.T) {
	called := 0
	kc := &MockKubeClient{
		ListFunc: func(schema.GroupVersionResource, string, string, string) ([]unstructured.Unstructured, error) {
			called++
			return nil, nil
		},
		GetFunc: func(schema.GroupVersionResource, string, string) (*unstructured.Unstructured, error) {
			called++
			return nil, nil
		},
	}
	orc := newTestGKEOrchestrator(NewMockExecutor(nil))
	if _, err := orc.listKueueResource(kc, "localqueues", "  ", ""); err == nil || !strings.Contains(err.Error(), "namespace cannot be empty") {
		t.Errorf("listKueueResource(localqueues, blank) = %v, want empty-namespace error", err)
	}
	if _, err := orc.getKueueResource(kc, "workloads", "", "wl-1"); err == nil || !strings.Contains(err.Error(), "namespace cannot be empty") {
		t.Errorf("getKueueResource(workloads, blank) = %v, want empty-namespace error", err)
	}
	if _, err := orc.listKueueResource(kc, "clusterqueues", "ml", ""); err == nil || !strings.Contains(err.Error(), "cluster-scoped") {
		t.Errorf("listKueueResource(clusterqueues, ml) = %v, want cluster-scoped error", err)
	}
	if _, err := orc.getKueueResource(kc, "resourceflavors", "ml", "rf-1"); err == nil || !strings.Contains(err.Error(), "cluster-scoped") {
		t.Errorf("getKueueResource(resourceflavors, ml) = %v, want cluster-scoped error", err)
	}
	if called != 0 {
		t.Errorf("API calls = %d, want 0 on namespace validation errors", called)
	}
}

func TestListKueueResource_NonFallbackAndExhaustion(t *testing.T) {
	var tried []string
	kcErr := &MockKubeClient{ListFunc: func(gvr schema.GroupVersionResource, _, _, _ string) ([]unstructured.Unstructured, error) {
		tried = append(tried, gvr.Version)
		return nil, apierrors.NewInternalError(errors.New("apiserver 500"))
	}}
	orc := newTestGKEOrchestrator(NewMockExecutor(nil))
	if _, err := orc.listKueueResource(kcErr, "clusterqueues", "", ""); !apierrors.IsInternalError(err) {
		t.Fatalf("listKueueResource(500) err = %v, want InternalError", err)
	}
	if !slices.Equal(tried, []string{kueueAPIVersion}) || orc.kueueAPIVer != "" {
		t.Errorf("500 tried=%v pin=%q, want [%s] and unpinned", tried, orc.kueueAPIVer, kueueAPIVersion)
	}

	tried = nil
	kc404 := &MockKubeClient{ListFunc: func(gvr schema.GroupVersionResource, _, _, _ string) ([]unstructured.Unstructured, error) {
		tried = append(tried, gvr.Version)
		return nil, apierrors.NewNotFound(gvr.GroupResource(), "")
	}}
	if _, err := orc.listKueueResource(kc404, "clusterqueues", "", ""); !apierrors.IsNotFound(err) {
		t.Fatalf("listKueueResource(all 404) err = %v, want NotFound", err)
	}
	if !slices.Equal(tried, []string{kueueAPIVersion, kueueFallbackAPIVersion}) || orc.kueueAPIVer != "" {
		t.Errorf("all-404 tried=%v pin=%q, want [v1beta2 v1beta1] and unpinned", tried, orc.kueueAPIVer)
	}
}

func TestGetKueueResource_NilDetailsFallbackAndStalePin(t *testing.T) {
	var tried []string
	kc := &MockKubeClient{GetFunc: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
		tried = append(tried, gvr.Version)
		if gvr.Version == kueueAPIVersion {
			return nil, &apierrors.StatusError{ErrStatus: metav1.Status{Status: metav1.StatusFailure, Reason: metav1.StatusReasonNotFound, Code: 404}}
		}
		obj := testLocalQueueObject(ns, name, "cq-legacy")
		return &obj, nil
	}}
	orc := newTestGKEOrchestrator(NewMockExecutor(nil))
	if _, err := orc.getKueueResource(kc, "localqueues", "ml", "lq-1"); err != nil {
		t.Fatalf("getKueueResource(nil-details 404 fallback) err = %v", err)
	}
	if !slices.Equal(tried, []string{kueueAPIVersion, kueueFallbackAPIVersion}) || orc.kueueAPIVer != kueueFallbackAPIVersion {
		t.Errorf("nil-details fallback tried=%v pin=%q, want [v1beta2 v1beta1] and v1beta1", tried, orc.kueueAPIVer)
	}

	// Simulate in-session upgrade where pinned v1beta1 is removed and v1beta2 serves.
	tried = nil
	kcUpgraded := &MockKubeClient{GetFunc: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
		tried = append(tried, gvr.Version)
		if gvr.Version == kueueFallbackAPIVersion {
			return nil, apierrors.NewNotFound(gvr.GroupResource(), "")
		}
		obj := testLocalQueueObject(ns, name, "cq-new")
		return &obj, nil
	}}
	if _, err := orc.getKueueResource(kcUpgraded, "localqueues", "ml", "lq-1"); err != nil {
		t.Fatalf("getKueueResource(stale pin recovery) err = %v", err)
	}
	if !slices.Equal(tried, []string{kueueFallbackAPIVersion, kueueAPIVersion}) || orc.kueueAPIVer != kueueAPIVersion {
		t.Errorf("stale pin recovery tried=%v pin=%q, want [v1beta1 v1beta2] and v1beta2", tried, orc.kueueAPIVer)
	}
}

func TestConfigureClusterEnvironment_DryRunPreservesExplicitQueueValidation(t *testing.T) {
	orc := newTestGKEOrchestrator(NewMockExecutor(nil))
	orc.kubeClient = &MockKubeClient{Namespace: "default"}
	job := &orchestrator.JobDefinition{
		KueueQueueName: "Invalid_Queue",
		DryRunManifest: filepath.Join(t.TempDir(), "out.yaml"),
	}
	err := orc.configureClusterEnvironment(job)
	if err == nil || !strings.Contains(err.Error(), "invalid queue name") {
		t.Fatalf("configureClusterEnvironment(dry-run with invalid explicit --queue) err = %v, want invalid queue name error", err)
	}
	if job.KueueQueueName != "Invalid_Queue" {
		t.Errorf("dry-run overwrote invalid explicit KueueQueueName to %q, want Invalid_Queue", job.KueueQueueName)
	}
}

func TestDeleteAllKueueResources_UsesAllNamespacesAndGetPodDetails(t *testing.T) {
	t.Run("DeleteAllKueueResources passes --all-namespaces for namespaced Kueue CRs", func(t *testing.T) {
		mockExec := NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl delete": {{ExitCode: 0}, {ExitCode: 0}, {ExitCode: 0}, {ExitCode: 0}},
		})
		orc := newTestGKEOrchestrator(mockExec)
		if err := orc.DeleteAllKueueResources(); err != nil {
			t.Fatalf("DeleteAllKueueResources() err = %v", err)
		}
		var sawAllNS bool
		for _, call := range mockExec.calls {
			if strings.Contains(call, "localqueues.kueue.x-k8s.io") && strings.Contains(call, "workloads.kueue.x-k8s.io") && strings.Contains(call, "--all-namespaces") {
				sawAllNS = true
			}
		}
		if !sawAllNS {
			t.Errorf("expected --all-namespaces on workloads/localqueues delete, got calls: %v", mockExec.calls)
		}
	})

	t.Run("getKueuePodDetails uses request timeout and reports init container and unschedulable reasons", func(t *testing.T) {
		podsJSON := `{"items":[
			{"metadata":{"name":"kueue-init"},"status":{"initContainerStatuses":[{"name":"init","state":{"waiting":{"reason":"ImagePullBackOff","message":"pull denied"}}}]}},
			{"metadata":{"name":"kueue-pend"},"status":{"conditions":[{"type":"PodScheduled","status":"False","reason":"Unschedulable","message":"0/3 nodes available"}]}}
		]}`
		mockExec := NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get pods -n kueue-system -l control-plane=controller-manager -o json --request-timeout=10s": {
				{ExitCode: 0, Stdout: podsJSON},
			},
		})
		orc := newTestGKEOrchestrator(mockExec)
		got := orc.getKueuePodDetails()
		if !strings.Contains(got, "kueue-init") || !strings.Contains(got, "ImagePullBackOff") {
			t.Errorf("getKueuePodDetails missing init container reason:\n%s", got)
		}
		if !strings.Contains(got, "kueue-pend") || !strings.Contains(got, "Unschedulable") {
			t.Errorf("getKueuePodDetails missing unschedulable condition:\n%s", got)
		}
	})
}

func TestInstallKueueResources_UsesTargetNamespace(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	mockExec := NewMockExecutor(nil)
	kc := &MockKubeClient{Namespace: "team-ml"}
	orc := newTestGKEOrchestrator(mockExec)
	orc.kubeClient = kc
	orc.namespace = "team-ml"
	orc.capacity = ClusterCapacity{Flavors: map[string]FlavorCapacity{"flavor-default": {CPUs: 8}}}

	if err := orc.installKueueResources("cq-ml", "lq-ml"); err != nil {
		t.Fatalf("installKueueResources() err = %v", err)
	}
	if len(mockExec.calls) != 0 {
		t.Errorf("expected 0 subprocess calls during installKueueResources, got %v", mockExec.calls)
	}
	assertAppliedKueueResources(t, kc.Applied, "team-ml", true)
	lqBytes, err := os.ReadFile(filepath.Join(home, ".gcluster", "generated", "local-queue.yaml"))
	if err != nil {
		t.Fatalf("failed to read local-queue.yaml: %v", err)
	}
	if !strings.Contains(string(lqBytes), "namespace: team-ml") {
		t.Errorf("local-queue.yaml missing namespace: team-ml:\n%s", string(lqBytes))
	}
	if got := orc.localQueueClusterQueues["team-ml/lq-ml"]; got != "cq-ml" {
		t.Errorf("localQueueClusterQueues[team-ml/lq-ml] = %q, want cq-ml", got)
	}
}

func TestGetClusterQueueName_NilObjectAndConcurrentPinning(t *testing.T) {
	t.Run("nil object from getKueueResource falls back to LocalQueue name without panic", func(t *testing.T) {
		orc := newTestGKEOrchestrator(nil)
		orc.kubeClient = &MockKubeClient{
			GetFunc: func(schema.GroupVersionResource, string, string) (*unstructured.Unstructured, error) {
				return nil, nil
			},
		}
		got, err := orc.getClusterQueueName("lq-nil", "default")
		if err != nil || got != "lq-nil" {
			t.Fatalf("getClusterQueueName(nil obj) = (%q, %v), want (lq-nil, nil)", got, err)
		}
	})

	t.Run("concurrent listKueueResource calls are race-free", func(t *testing.T) {
		kc := &MockKubeClient{
			ListFunc: func(gvr schema.GroupVersionResource, ns, _, _ string) ([]unstructured.Unstructured, error) {
				if gvr.Version == kueueAPIVersion {
					return nil, apierrors.NewNotFound(gvr.GroupResource(), "")
				}
				return []unstructured.Unstructured{testLocalQueueObject(ns, "lq-1", "cq-1")}, nil
			},
		}
		orc := newTestGKEOrchestrator(nil)
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				items, err := orc.listKueueResource(kc, "localqueues", "default", "")
				if err != nil || len(items) != 1 {
					t.Errorf("concurrent listKueueResource() = (%d, %v), want (1, nil)", len(items), err)
				}
			})
		}
		wg.Wait()
	})

	t.Run("concurrent localQueueClusterQueues reads, writes, and resets are race-free", func(t *testing.T) {
		orc := newTestGKEOrchestrator(nil)
		orc.kubeClient = &MockKubeClient{
			GetFunc: func(_ schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
				obj := testLocalQueueObject(ns, name, "cq-"+name)
				return &obj, nil
			},
		}
		var wg sync.WaitGroup
		for i := range 8 {
			wg.Go(func() {
				lq := fmt.Sprintf("lq-%d", i%3)
				orc.setLocalQueueClusterQueue("default", lq, "cq-"+lq)
				got, err := orc.getClusterQueueName(lq, "default")
				if err != nil || got != "cq-"+lq {
					t.Errorf("getClusterQueueName(%s) = (%q, %v), want cq-%s", lq, got, err, lq)
				}
				if i%4 == 0 {
					orc.resetSubmissionSession()
				}
			})
		}
		wg.Wait()
	})
}

func TestWrapKueueApplyError_MissingNamespaceNotMisreportedAsMissingAPI(t *testing.T) {
	t.Parallel()
	missingNS := apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, "deleted-ns")
	wrappedNS := wrapKueueV1Beta2ApplyError("localqueue", fmt.Errorf(`failed to apply LocalQueue "default" in namespace "deleted-ns": %w`, missingNS))
	if strings.Contains(wrappedNS.Error(), "does not serve API") {
		t.Errorf("named-object namespace 404 misreported as missing Kueue API: %v", wrappedNS)
	}
	if !strings.Contains(wrappedNS.Error(), "deleted-ns") {
		t.Errorf("missing namespace detail lost: %v", wrappedNS)
	}

	missingAPI := &apimeta.NoKindMatchError{
		GroupKind:        schema.GroupKind{Group: "kueue.x-k8s.io", Kind: "LocalQueue"},
		SearchedVersions: []string{"v1beta2"},
	}
	wrappedAPI := wrapKueueV1Beta2ApplyError("localqueue", missingAPI)
	if !strings.Contains(wrappedAPI.Error(), "does not serve API v1beta2") {
		t.Errorf("NoKindMatchError should report missing Kueue API, got: %v", wrappedAPI)
	}
}

func TestDeleteAllKueueResources_InvalidatesKueueCaches(t *testing.T) {
	mockExec := NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl delete": {{ExitCode: 0}, {ExitCode: 0}, {ExitCode: 0}},
	})
	orc := newTestGKEOrchestrator(mockExec)
	orc.kubeContext = "test-ctx"
	orc.kueueAPIVer = "v1beta1"
	orc.resourceFlavorsCached = true
	orc.resourceFlavors = []unstructured.Unstructured{testResourceFlavorObject("stale-rf", "", "")}

	if err := orc.DeleteAllKueueResources(); err != nil {
		t.Fatalf("DeleteAllKueueResources() err = %v", err)
	}
	if orc.kueueAPIVer != "" || orc.resourceFlavorsCached || len(orc.resourceFlavors) != 0 {
		t.Errorf("DeleteAllKueueResources() left stale Kueue caches: apiVer=%q cached=%v len=%d", orc.kueueAPIVer, orc.resourceFlavorsCached, len(orc.resourceFlavors))
	}
}

func TestCheckDynamicSlicingBlocksKueue_ReportsObservedReason(t *testing.T) {
	t.Run("sliceControllerConfig enabled blocks without claiming PROVISION_ONLY", func(t *testing.T) {
		orc := newTestGKEOrchestrator(NewMockExecutor(nil))
		orc.clusterDesc.AddonsConfig = &gkeAddonsConfig{
			SliceControllerConfig: &gkeSliceControllerConfig{Enabled: true},
		}
		err := orc.checkDynamicSlicingBlocksKueue("ds-cluster")
		if err == nil {
			t.Fatalf("expected error when sliceControllerConfig.enabled=true")
		}
		if !strings.Contains(err.Error(), "sliceControllerConfig.enabled") {
			t.Errorf("err = %q, want mention of sliceControllerConfig.enabled", err.Error())
		}
		if strings.Contains(err.Error(), "PROVISION_ONLY") {
			t.Errorf("err = %q, must not mention PROVISION_ONLY when triggered by sliceControllerConfig", err.Error())
		}
	})

	t.Run("PROVISION_ONLY node pool blocks without claiming sliceControllerConfig", func(t *testing.T) {
		orc := newTestGKEOrchestrator(NewMockExecutor(nil))
		orc.clusterDesc.NodePools = []gkeJobNodePool{{
			Name:            "np-ds",
			PlacementPolicy: &gkePlacementPolicy{AcceleratorTopologyMode: "PROVISION_ONLY"},
		}}
		err := orc.checkDynamicSlicingBlocksKueue("ds-cluster")
		if err == nil {
			t.Fatalf("expected error when node pool has PROVISION_ONLY")
		}
		if !strings.Contains(err.Error(), "PROVISION_ONLY") {
			t.Errorf("err = %q, want mention of PROVISION_ONLY", err.Error())
		}
		if strings.Contains(err.Error(), "sliceControllerConfig") {
			t.Errorf("err = %q, must not mention sliceControllerConfig when triggered by PROVISION_ONLY", err.Error())
		}
	})

	t.Run("static cluster with sliceControllerConfig disabled allows install", func(t *testing.T) {
		orc := newTestGKEOrchestrator(NewMockExecutor(nil))
		orc.clusterDesc.AddonsConfig = &gkeAddonsConfig{
			SliceControllerConfig: &gkeSliceControllerConfig{Enabled: false},
		}
		if err := orc.checkDynamicSlicingBlocksKueue("static-cluster"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}
