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
	"hpc-toolkit/pkg/orchestrator/internal/k8stest"
	"hpc-toolkit/pkg/shell"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

func testLocalQueueObject(namespace, name, clusterQueue string) unstructured.Unstructured {
	return unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kueue.x-k8s.io/" + KueueAPIVersion,
		"kind":       "LocalQueue",
		"metadata":   map[string]any{"name": name, "namespace": namespace},
		"spec":       map[string]any{"clusterQueue": clusterQueue},
	}}
}

func testClusterQueueObject(name string, coveredResources ...string) unstructured.Unstructured {
	cov := make([]any, 0, len(coveredResources))
	for _, r := range coveredResources {
		cov = append(cov, r)
	}
	spec := map[string]any{}
	if len(cov) > 0 {
		spec["resourceGroups"] = []any{
			map[string]any{"coveredResources": cov},
		}
	}
	return unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kueue.x-k8s.io/" + KueueAPIVersion,
		"kind":       "ClusterQueue",
		"metadata":   map[string]any{"name": name},
		"spec":       spec,
	}}
}

func testTopologyObject(name string, nodeLabels ...string) unstructured.Unstructured {
	levels := make([]any, 0, len(nodeLabels))
	for _, lbl := range nodeLabels {
		levels = append(levels, map[string]any{"nodeLabel": lbl})
	}
	return unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kueue.x-k8s.io/" + KueueAPIVersion,
		"kind":       "Topology",
		"metadata":   map[string]any{"name": name},
		"spec":       map[string]any{"levels": levels},
	}}
}

func testResourceFlavorObject(name, accelLabel, topology string) unstructured.Unstructured {
	nodeLabels := map[string]any{}
	metaLabels := map[string]any{}
	if accelLabel != "" {
		metaLabels["cloud.google.com/gke-tpu-accelerator"] = accelLabel
		nodeLabels["cloud.google.com/gke-tpu-accelerator"] = accelLabel
	}
	if topology != "" {
		nodeLabels["cloud.google.com/gke-tpu-topology"] = topology
	}
	return unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kueue.x-k8s.io/" + KueueAPIVersion,
		"kind":       "ResourceFlavor",
		"metadata":   map[string]any{"name": name, "labels": metaLabels},
		"spec":       map[string]any{"nodeLabels": nodeLabels},
	}}
}

func testPriorityClassObject(name string) unstructured.Unstructured {
	return unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "scheduling.k8s.io/v1",
		"kind":       "PriorityClass",
		"metadata":   map[string]any{"name": name},
	}}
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
			orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
			orc.KubeClient = &k8stest.MockKubeClient{
				Namespace: "default",
				Objects:   map[string][]unstructured.Unstructured{"localqueues": lqs},
			}

			got, discovered, err := orc.ResolveKueueQueue(tt.requestedName, "default")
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
			kc := &k8stest.MockKubeClient{
				Namespace: "default",
				Objects:   map[string][]unstructured.Unstructured{},
				GetErr:    tt.getErr,
			}
			if tt.jsonOutput != "" {
				obj := k8stest.UnstructuredFromJSON(t, tt.jsonOutput)
				obj.SetName("default")
				kc.Objects["clusterqueues"] = []unstructured.Unstructured{obj}
			}
			orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
			orc.KubeClient = kc

			gotMissingCPU, gotMissingMem, gotEmpty, _, err := orc.CheckClusterQueueCoverage("default", true, true)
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
			kc := &k8stest.MockKubeClient{
				Namespace: "default",
				GetErr:    tt.getErr,
				Objects: map[string][]unstructured.Unstructured{
					"localqueues": {testLocalQueueObject("default", "my-lq", tt.specCQ)},
				},
			}
			orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
			orc.KubeClient = kc

			got, err := orc.GetClusterQueueName("my-lq", "default")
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

func TestWaitForKueueWebhook_Success(t *testing.T) {
	rolloutCalls, applyCalls, deleteCalls := 0, 0, 0
	mock := &k8stest.FuncExecutor{
		ExecuteFunc: func(name string, args ...string) shell.CommandResult {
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
	kc := &k8stest.MockKubeClient{
		ListCounts: map[string]int{},
		Objects: map[string][]unstructured.Unstructured{
			"endpointslices": {testEndpointSliceObject("kueue-system", "kueue-webhook-service", true, "10.4.1.3")},
		},
	}
	orc := newTestClient(func(o *Client) {
		o.Executor = mock
		o.KubeClient = kc
	})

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

	for _, nonSemver := range []string{"latest", "sha-abcdef12", "invalid", ""} {
		if isVersionBelow(nonSemver, "v0.15.2") {
			t.Errorf("isVersionBelow(%q, v0.15.2) = true, want false (non-semver tags must not trigger destructive reinstall)", nonSemver)
		}
	}
	if !isVersionBelow("v0.12.0", "v0.15.2") || isVersionBelow("v0.16.0", "v0.15.2") {
		t.Errorf("isVersionBelow semver comparison regressed")
	}
}

func TestBuildKueueAddonProbe_NonSemverLogsOnce(t *testing.T) {
	// Non-semver Kueue tag logs once during probe construction, not on repeated needsKueueUpgrade calls.
	orc := newTestClient()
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
	probe := orc.buildKueueAddonProbe(true, true, false, dep, AddonPolicy{UpgradeOutdatedKueue: true})
	for range 3 {
		if orc.needsKueueUpgrade(probe, AddonPolicy{UpgradeOutdatedKueue: true}) {
			t.Errorf("needsKueueUpgrade(latest) = true, want false")
		}
	}
	restore()
	infoOut, _ := snap()
	if got := strings.Count(infoOut, "not a semantic version"); got != 1 {
		t.Errorf("non-semver log count = %d, want 1; logs:\n%s", got, infoOut)
	}
}

func TestEnsurePriorityClassesInstalled_Missing(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	kc := &k8stest.MockKubeClient{
		Objects: map[string][]unstructured.Unstructured{
			"priorityclasses": {
				testPriorityClassObject("system-cluster-critical"),
				testPriorityClassObject("system-node-critical"),
			},
		},
	}

	orc := newTestClient(func(o *Client) {
		o.Executor = k8stest.NewMockExecutor(nil)
		o.KubeClient = kc
	})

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
	kc := &k8stest.MockKubeClient{
		Objects: map[string][]unstructured.Unstructured{
			"priorityclasses": {
				testPriorityClassObject("system-cluster-critical"),
				testPriorityClassObject("system-node-critical"),
				testPriorityClassObject("low"),
			},
		},
	}

	orc := newTestClient(func(o *Client) {
		o.Executor = k8stest.NewMockExecutor(nil)
		o.KubeClient = kc
	})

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

	var capturedPrompt string
	shell.PromptYesNo = func(string) bool {
		t.Fatal("expected PromptYesNoDefaultNo for destructive Kueue reinstall")
		return false
	}
	shell.PromptYesNoDefaultNo = func(prompt string) bool {
		capturedPrompt = prompt
		return false
	}
	orc := newTestClient(func(o *Client) {
		o.IsInteractiveFunc = func() bool { return true }
	})
	err := orc.reinstallKueue("v0.15.2", "Current Kueue version v0.14.0 is below target v0.15.2.")
	if err == nil || !strings.Contains(err.Error(), "user declined to re-install Kueue") {
		t.Fatalf("unexpected error: %v", err)
	}
	wantParts := []string{
		"WARNING: This deletes all Kueue CRDs and custom resources across all namespaces",
		"kueue-controller-manager",
		"pressing Enter",
	}
	for _, crd := range kueueCRDs {
		wantParts = append(wantParts, strings.TrimSuffix(crd, "."+KueueAPIGroup))
	}
	for _, want := range wantParts {
		if !strings.Contains(capturedPrompt, want) {
			t.Errorf("expected reinstall prompt to contain %q, got prompt:\n%s", want, capturedPrompt)
		}
	}
}

func TestReinstallKueue_InteractiveEmptyEnterDeclines(t *testing.T) {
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
	orc := newTestClient(func(o *Client) {
		o.IsInteractiveFunc = func() bool { return true }
		o.Executor = &k8stest.FuncExecutor{
			ExecuteFunc: func(name string, args ...string) shell.CommandResult {
				deleteCalled = true
				return shell.CommandResult{ExitCode: 0}
			},
		}
	})
	err = orc.reinstallKueue("v0.15.2", "Current Kueue version v0.14.0 is below target v0.15.2.")
	if err == nil || !strings.Contains(err.Error(), "user declined to re-install Kueue") {
		t.Fatalf("reinstallKueue(empty Enter) = %v, want declined error", err)
	}
	if deleteCalled {
		t.Fatal("empty Enter on [y/N] reinstall prompt must not execute kubectl commands")
	}
}

func TestReinstallKueue_NonInteractiveFailsFast(t *testing.T) {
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

	execCalled := false
	orc := newTestClient(func(o *Client) {
		o.IsInteractiveFunc = func() bool { return false }
		o.Executor = &k8stest.FuncExecutor{
			ExecuteFunc: func(string, ...string) shell.CommandResult {
				execCalled = true
				return shell.CommandResult{ExitCode: 0}
			},
		}
	})
	err := orc.reinstallKueue("v0.15.2", "Current Kueue version v0.14.0 is below target v0.15.2.")
	if err == nil {
		t.Fatalf("reinstallKueue(non-interactive) = nil, want error")
	}
	for _, want := range []string{"interactive terminal", "stdin and stdout must both be TTYs", "manually", DisableKueueEnvVar + "=1", "quotas are not enforced"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q missing substring %q", err.Error(), want)
		}
	}
	if execCalled {
		t.Fatal("non-interactive reinstallKueue must not run kubectl")
	}
}

func TestValidatePriorityClass_Empty(t *testing.T) {
	orc := newTestClient()
	err := orc.EnsureAndValidatePriorityClass("")
	if err != nil {
		t.Fatalf("expected no error for empty priority, got %v", err)
	}
}

func TestValidatePriorityClass_Exists(t *testing.T) {
	orc := newTestClient(func(o *Client) {
		o.Executor = &k8stest.FuncExecutor{}
		o.KubeClient = &k8stest.MockKubeClient{
			Objects: map[string][]unstructured.Unstructured{
				"priorityclasses": {
					testPriorityClassObject("system-cluster-critical"),
					testPriorityClassObject("low"),
					testPriorityClassObject("medium"),
					testPriorityClassObject("high"),
				},
			},
		}
	})
	if err := orc.EnsureAndValidatePriorityClass("medium"); err != nil {
		t.Fatalf("expected no error for existing priority, got %v", err)
	}
}

func TestValidatePriorityClass_NotExist(t *testing.T) {
	orc := newTestClient(func(o *Client) {
		o.Executor = &k8stest.FuncExecutor{}
		o.KubeClient = &k8stest.MockKubeClient{
			Objects: map[string][]unstructured.Unstructured{
				"priorityclasses": {
					testPriorityClassObject("system-cluster-critical"),
					testPriorityClassObject("low"),
					testPriorityClassObject("high"),
				},
			},
		}
	})
	err := orc.EnsureAndValidatePriorityClass("medium")
	if err == nil {
		t.Fatal("expected error for non-existing priority, got nil")
	}
	expected := `priority class "medium" does not exist in the cluster`
	if !strings.Contains(err.Error(), expected) {
		t.Errorf("expected error to contain %q, got %v", expected, err)
	}
}

func TestCheckClusterQueueExists_Forbidden(t *testing.T) {
	orc := newTestClient(func(o *Client) {
		o.KubeClient = &k8stest.MockKubeClient{
			GetErr: apierrors.NewForbidden(KueueGVR("v1beta2", "clusterqueues").GroupResource(), "default", errors.New("forbidden")),
		}
	})

	exists, err := orc.CheckClusterQueueExists("default")
	if err == nil || !IsForbiddenError(err) || !strings.Contains(err.Error(), "insufficient RBAC permissions") {
		t.Fatalf("checkClusterQueueExists should return RBAC Forbidden error, got err = %v", err)
	}
	if exists {
		t.Errorf("checkClusterQueueExists on Forbidden = true; want false")
	}
}

func TestIsKueueInstalled_Forbidden(t *testing.T) {
	kc := &k8stest.MockKubeClient{
		GetErr: apierrors.NewForbidden(CRDGVR.GroupResource(), "clusterqueues.kueue.x-k8s.io", errors.New("forbidden")),
	}

	installed, forbidden, err := ProbeGVRResourceExists(kc, CRDGVR, "Kueue CRD", KueueCRDName, "")
	if err != nil {
		t.Fatalf("probeGVRResourceExists(Kueue CRD) should succeed on 403 Forbidden, got err: %v", err)
	}
	if !installed || !forbidden {
		t.Errorf("probeGVRResourceExists(Kueue CRD) on 403 = (%v, %v); want (true, true)", installed, forbidden)
	}
}

func TestIsKueueDeploymentInstalled_Forbidden(t *testing.T) {
	kc := &k8stest.MockKubeClient{
		GetErr: apierrors.NewForbidden(DeploymentGVR.GroupResource(), "kueue-controller-manager", errors.New("forbidden")),
	}

	dep, installed, forbidden, err := ProbeDeployment(kc, kueueNamespace, kueueControllerDeployment)
	if err != nil {
		t.Fatalf("ProbeDeployment should succeed on 403 Forbidden, got err: %v", err)
	}
	if dep != nil {
		t.Errorf("ProbeDeployment on 403 Forbidden dep = %v; want nil", dep)
	}
	if !installed || !forbidden {
		t.Errorf("ProbeDeployment on 403 Forbidden = (installed=%v, forbidden=%v); want (true, true)", installed, forbidden)
	}
}

func TestCheckAndInstallKueue_VersionNormalization(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	mock := &k8stest.FuncExecutor{}
	origPrompt := shell.PromptYesNo
	t.Cleanup(func() { shell.PromptYesNo = origPrompt })
	shell.PromptYesNo = func(prompt string) bool { return true }

	var requestedURL string
	orc := newTestClient(func(o *Client) {
		o.Executor = mock
		o.Connectivity = &ConnectivityChecker{
			Getenv: func(string) string { return "" },
			Probe:  func(context.Context) bool { return true },
		}
		o.HTTPClient = &k8stest.MockHTTPClient{
			GetFunc: func(url string) (*http.Response, error) {
				requestedURL = url
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(bytes.NewReader([]byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: mock-manifest\n"))),
				}, nil
			},
		}
		pinTestManifestBody(o, "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: mock-manifest\n",
			"https://github.com/kubernetes-sigs/kueue/releases/download/v0.17.1/manifests.yaml")
		o.KubeClient = &k8stest.MockKubeClient{
			Objects: map[string][]unstructured.Unstructured{
				"endpointslices": {testEndpointSliceObject("kueue-system", "kueue-webhook-service", true, "10.0.0.1")},
			},
		}
	})

	// Pass version without 'v' prefix: "0.17.1"
	if got := normalizeKueueVersion("0.17.1"); got != "v0.17.1" {
		t.Fatalf("normalizeKueueVersion(\"0.17.1\") = %q, want v0.17.1", got)
	}
	err := orc.InstallKueue("0.17.1")
	if err != nil {
		t.Fatalf("installKueueOnFreshCluster failed for version without 'v' prefix: %v", err)
	}
	if !strings.Contains(requestedURL, "/v0.17.1/manifests.yaml") {
		t.Errorf("requested download URL = %q, want containing /v0.17.1/manifests.yaml", requestedURL)
	}
}

func TestValidatePriorityClass_Forbidden(t *testing.T) {
	orc := newTestClient(func(o *Client) {
		o.KubeClient = &k8stest.MockKubeClient{
			ListErrs: map[string]error{
				"priorityclasses": apierrors.NewForbidden(priorityClassGVR.GroupResource(), "", errors.New("forbidden")),
			},
		}
	})

	if err := orc.EnsureAndValidatePriorityClass("high"); err != nil {
		t.Fatalf("ensureAndValidatePriorityClass should succeed and skip on 403 Forbidden, got: %v", err)
	}
}

func TestEnsurePriorityClassesInstalled_Forbidden(t *testing.T) {
	orc := newTestClient(func(o *Client) {
		o.KubeClient = &k8stest.MockKubeClient{
			ListErrs: map[string]error{
				"priorityclasses": apierrors.NewForbidden(priorityClassGVR.GroupResource(), "", errors.New("forbidden")),
			},
		}
	})

	if err := orc.EnsurePriorityClassesInstalled(); err != nil {
		t.Fatalf("EnsurePriorityClassesInstalled should skip and succeed on 403 Forbidden, got error: %v", err)
	}
}

func TestCheckClusterQueueCoverage_Forbidden(t *testing.T) {
	orc := newTestClient(func(o *Client) {
		o.KubeClient = &k8stest.MockKubeClient{
			GetErr: apierrors.NewForbidden(KueueGVR("v1beta2", "clusterqueues").GroupResource(), "default", errors.New("forbidden")),
		}
	})

	missingCPU, missingMem, isNew, _, err := orc.CheckClusterQueueCoverage("default", true, true)
	if err != nil {
		t.Fatalf("checkClusterQueueCoverage should succeed and skip on 403 Forbidden, got: %v", err)
	}
	if missingCPU || missingMem || isNew {
		t.Errorf("expected no missing resources and isNew=false on 403 Forbidden, got missingCPU=%v, missingMem=%v, isNew=%v", missingCPU, missingMem, isNew)
	}
}

func TestCheckKueueInstallPermissions_MissingPermission(t *testing.T) {
	orc := newTestClient(func(o *Client) {
		o.KubeClient = &k8stest.MockKubeClient{
			CheckAccessFunc: func(_ context.Context, verb, group, resource, namespace string) (bool, error) {
				if verb == "create" && ((group == "" && resource == "namespaces") || (group == "rbac.authorization.k8s.io" && resource == "clusterroles")) {
					return false, nil
				}
				return true, nil
			},
		}
	})

	err := orc.checkKueuePermissions("re-install", "v0.15.2")
	if err == nil {
		t.Fatalf("checkKueuePermissions should fail on missing permission, got nil")
	}
	if !strings.Contains(err.Error(), "missing required RBAC permissions: ['create namespaces', 'create clusterroles.rbac.authorization.k8s.io']") {
		t.Errorf("checkKueuePermissions error = %v; want aggregated missing permissions list", err)
	}
}

func TestCheckKueueInstallPermissions_VerificationErrorFailsFast(t *testing.T) {
	t.Parallel()
	t.Run("CheckAccess error", func(t *testing.T) {
		boom := errors.New("apiserver timeout")
		kc := &k8stest.MockKubeClient{
			CheckAccessFunc: func(context.Context, string, string, string, string) (bool, error) {
				return false, boom
			},
		}
		orc := newTestClient(func(o *Client) { o.KubeClient = kc })
		err := orc.checkKueuePermissions("re-install", "v0.15.2")
		if !errors.Is(err, boom) || len(kc.AccessChecks) != 1 {
			t.Fatalf("err=%v checks=%d, want wrapped %v after 1 check", err, len(kc.AccessChecks), boom)
		}
		assertContainsAll(t, err.Error(), []string{"failed to verify RBAC permissions to re-install Kueue", "'create namespaces'"}, []string{"missing required RBAC permissions"})
	})

	t.Run("KubeClient init error", func(t *testing.T) {
		initErr := errors.New("unreadable kubeconfig")
		orc := newTestClient(func(o *Client) {
			o.KubeContext = "broken-ctx"
			o.KubeconfigLoader = func() (*clientcmdapi.Config, error) { return nil, initErr }
		})
		err := orc.checkKueuePermissions("install", "v0.15.2")
		if !errors.Is(err, initErr) {
			t.Fatalf("err=%v, want wrapped %v", err, initErr)
		}
		assertContainsAll(t, err.Error(), []string{"failed to verify RBAC permissions to install Kueue"}, []string{"missing required RBAC permissions"})
	})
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
		{name: "forbidden skips the check", listErr: apierrors.NewForbidden(EndpointSliceGVR.GroupResource(), kueueWebhookService, errors.New("denied")), wantReady: true},
		{name: "failed read is retried by the caller", listErr: errors.New("Unable to connect to the server"), wantErr: true, wantUnreadable: true},
		{name: "malformed response is an error", items: []unstructured.Unstructured{{Object: map[string]any{"endpoints": "not-a-list"}}}, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			kc := &k8stest.MockKubeClient{
				Objects:            map[string][]unstructured.Unstructured{"endpointslices": tc.items},
				ListErrs:           map[string]error{"endpointslices": tc.listErr},
				ListNamespaces:     map[string]string{},
				ListLabelSelectors: map[string]string{},
			}
			orc := newTestClient(func(o *Client) {
				o.KubeClient = kc
			})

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

func TestGetKueueDeployment_InvalidJSON(t *testing.T) {
	kc := &k8stest.MockKubeClient{
		Objects: map[string][]unstructured.Unstructured{
			"deployments": {{Object: map[string]any{
				"metadata": map[string]any{"name": "kueue-controller-manager", "namespace": "kueue-system"},
				"spec":     map[string]any{"replicas": "not-an-int"},
			}}},
		},
	}
	dep, exists, _, err := ProbeDeployment(kc, kueueNamespace, kueueControllerDeployment)
	if err == nil {
		t.Fatalf("expected error on invalid deployment schema, got nil (dep=%v, exists=%v)", dep, exists)
	}
	if !exists {
		t.Errorf("expected exists=true when deployment read succeeded with malformed schema")
	}
	if !strings.Contains(err.Error(), "failed to decode deployment kueue-system/kueue-controller-manager") {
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

func TestEnsureAndValidatePriorityClass_SingleListAndRelistOnInstall(t *testing.T) {
	t.Run("Single list when user priority classes already exist", func(t *testing.T) {
		kc := &k8stest.MockKubeClient{
			ListCounts: map[string]int{},
			Objects: map[string][]unstructured.Unstructured{
				"priorityclasses": {
					testPriorityClassObject("system-node-critical"),
					testPriorityClassObject("high"),
					testPriorityClassObject("medium"),
				},
			},
		}

		orc := newTestClient(func(o *Client) {
			o.Executor = k8stest.NewMockExecutor(nil)
			o.KubeClient = kc
		})
		if err := orc.EnsureAndValidatePriorityClass("high"); err != nil {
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
		kc := &k8stest.MockKubeClient{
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

		orc := newTestClient(func(o *Client) {
			o.Executor = k8stest.NewMockExecutor(nil)
			o.KubeClient = kc
		})
		if err := orc.EnsureAndValidatePriorityClass("high"); err != nil {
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

func TestEnsureAndValidatePriorityClass_ForbiddenSingleList(t *testing.T) {
	kc := &k8stest.MockKubeClient{
		ListCounts: map[string]int{},
		ListErrs: map[string]error{
			"priorityclasses": apierrors.NewForbidden(priorityClassGVR.GroupResource(), "", errors.New("forbidden")),
		},
	}

	orc := newTestClient(func(o *Client) {
		o.KubeClient = kc
	})
	if err := orc.EnsureAndValidatePriorityClass("high"); err != nil {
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
	mock := &k8stest.FuncExecutor{
		ExecuteFunc: func(name string, args ...string) shell.CommandResult {
			if strings.Contains(name+" "+strings.Join(args, " "), "kubectl rollout status") {
				record("rollout")
			}
			return shell.CommandResult{ExitCode: 0}
		},
	}
	kc := &k8stest.MockKubeClient{
		ListFunc: func(gvr schema.GroupVersionResource, ns, sel, fs string) ([]unstructured.Unstructured, error) {
			if gvr.Resource == "endpointslices" {
				record("get-endpointslice")
				return []unstructured.Unstructured{testEndpointSliceObject("kueue-system", "kueue-webhook-service", true, "10.4.1.3")}, nil
			}
			return nil, nil
		},
	}

	orc := newTestClient(func(o *Client) {
		o.Executor = mock
		o.KubeClient = kc
	})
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

	ver, err := ExtractControllerVersion(&dep, "kueue")
	if err != nil {
		t.Fatalf("ExtractControllerVersion failed: %v", err)
	}
	if ver != "v0.16.1" {
		t.Errorf("ExtractControllerVersion() = %q, want %q (manager container version)", ver, "v0.16.1")
	}
}

func TestGetKueueVersion_ImageRefFormats(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		image   string
		want    string
		wantErr string
	}{
		{name: "registry with port, tag, and digest", image: "localhost:5000/kueue/kueue:v0.16.1@sha256:abcdef", want: "v0.16.1"},
		{name: "registry with port and no tag", image: "localhost:5000/kueue/kueue", wantErr: "no tag found in controller image"},
		{name: "trailing colon empty tag", image: "registry.k8s.io/kueue/kueue:", wantErr: "no tag found in controller image"},
		{name: "digest only", image: "registry.k8s.io/kueue/kueue@sha256:abcdef", wantErr: "no tag found in controller image"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dep := appsv1.Deployment{}
			dep.Spec.Template.Spec.Containers = []corev1.Container{{Name: "manager", Image: tc.image}}
			got, err := ExtractControllerVersion(&dep, "kueue")
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("ExtractControllerVersion(%q) err = %v, want substring %q", tc.image, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ExtractControllerVersion(%q) unexpected err: %v", tc.image, err)
			}
			if got != tc.want {
				t.Errorf("ExtractControllerVersion(%q) = %q, want %q", tc.image, got, tc.want)
			}
		})
	}
}

func TestAirGapAndSafeReinstall_DownloadBeforeDelete(t *testing.T) {
	t.Run("downloadManifests_fast_fails_when_air_gapped", func(t *testing.T) {
		t.Setenv(shell.AirGappedEnvVar, "true")
		httpCalls := 0
		orc := newTestClient(func(o *Client) {
			o.HTTPClient = &k8stest.MockHTTPClient{
				GetFunc: func(string) (*http.Response, error) {
					httpCalls++
					return nil, errors.New("unexpected network call")
				},
			}
		})
		_, err := orc.downloadManifests(DefaultKueueManifestURL)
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
	mock := &k8stest.FuncExecutor{
		ExecuteFunc: func(name string, args ...string) shell.CommandResult {
			if strings.Contains(name+" "+strings.Join(args, " "), "delete") {
				deleteCalled = true
			}
			return shell.CommandResult{ExitCode: 0}
		},
	}
	orc := newTestClient(func(o *Client) {
		o.KubeContext = "k8s-ctx"
		o.IsInteractiveFunc = func() bool { return true }
		o.Executor = mock
		o.HTTPClient = &k8stest.MockHTTPClient{
			GetFunc: func(string) (*http.Response, error) {
				return nil, errors.New("github unreachable")
			},
		}
	})
	if err := orc.reinstallKueue("v0.15.2", "incomplete"); err == nil || !strings.Contains(err.Error(), "github unreachable") {
		t.Fatalf("handleKueueReinstallation(download error) = %v, want github unreachable", err)
	}
	if deleteCalled {
		t.Fatal("deleteAllKueueResources ran before manifest download succeeded")
	}

	assertInvalidManifestBodiesAbortBeforeDelete(t, orc, &deleteCalled)
	assertUnwritableHomeAbortsBeforeDelete(t, orc, &deleteCalled)
}

func assertInvalidManifestBodiesAbortBeforeDelete(t *testing.T, orc *Client, deleteCalled *bool) {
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
		pinTestManifestBody(orc, tc.body, DefaultKueueManifestURL)
		orc.HTTPClient = &k8stest.MockHTTPClient{
			GetFunc: func(string) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(tc.body)),
				}, nil
			},
		}
		err := orc.reinstallKueue("v0.15.2", "incomplete")
		if err == nil || !strings.Contains(err.Error(), tc.wantSubstr) {
			t.Fatalf("handleKueueReinstallation(%s) = %v, want substring %q", tc.name, err, tc.wantSubstr)
		}
		if *deleteCalled {
			t.Fatalf("deleteAllKueueResources ran despite invalid manifest (%s)", tc.name)
		}
	}
}

func assertUnwritableHomeAbortsBeforeDelete(t *testing.T, orc *Client, deleteCalled *bool) {
	t.Helper()
	blockedHome := t.TempDir()
	// Placing a regular file at ~/.gcluster fails MkdirAll(~/.gcluster/generated) deterministically even when running as root.
	if err := os.WriteFile(filepath.Join(blockedHome, ".gcluster"), []byte("blocker"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", blockedHome)
	t.Setenv("USERPROFILE", blockedHome)
	const unwritableBody = "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: kueue-system\n"
	pinTestManifestBody(orc, unwritableBody, DefaultKueueManifestURL)
	orc.HTTPClient = &k8stest.MockHTTPClient{
		GetFunc: func(string) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(unwritableBody)),
			}, nil
		},
	}
	err := orc.reinstallKueue("v0.15.2", "incomplete")
	if err == nil || !strings.Contains(err.Error(), "failed to create directory for generated manifests") {
		t.Fatalf("handleKueueReinstallation(unwritable HOME) = %v, want directory creation error", err)
	}
	if *deleteCalled {
		t.Fatal("deleteAllKueueResources ran before local kueue.yaml manifest write succeeded")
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

	airGapKC := &k8stest.MockKubeClient{}
	mockExec := k8stest.NewMockExecutor(nil)
	airGapOrc := newTestClient(func(o *Client) {
		o.KubeContext = "gke-ctx"
		o.KubeClient = airGapKC
		o.HTTPClient = &k8stest.MockHTTPClient{
			GetFunc: func(string) (*http.Response, error) {
				t.Errorf("unexpected outbound HTTP call while %s=true", shell.AirGappedEnvVar)
				return nil, errors.New("forbidden outbound HTTP")
			},
		}
		o.Executor = mockExec
	})
	if err := airGapOrc.InstallJobSet(); err == nil || !strings.Contains(err.Error(), shell.AirGappedEnvVar) {
		t.Fatalf("installJobSetOnFreshCluster(air-gapped) = %v, want %s error", err, shell.AirGappedEnvVar)
	}
	if err := airGapOrc.InstallKueue("v0.15.2"); err == nil || !strings.Contains(err.Error(), shell.AirGappedEnvVar) {
		t.Fatalf("installKueueOnFreshCluster(air-gapped) = %v, want %s error", err, shell.AirGappedEnvVar)
	}
	if len(airGapKC.AccessChecks) != 0 || len(mockExec.Calls) != 0 || promptCalled {
		t.Fatalf("air-gapped installation ran accessChecks=%v execCalls=%v prompt=%v, want none and false", airGapKC.AccessChecks, mockExec.Calls, promptCalled)
	}
}

func assertHappyPathKueueReinstallOrder(t *testing.T) {
	t.Helper()
	t.Setenv(shell.AirGappedEnvVar, "")
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	origPromptNo := shell.PromptYesNoDefaultNo
	t.Cleanup(func() { shell.PromptYesNoDefaultNo = origPromptNo })
	shell.PromptYesNoDefaultNo = func(string) bool { return true }

	manifestPath := filepath.Join(home, ".gcluster", "generated", scopedManifestFile("kueue", "gke-ctx"))
	var events []string
	applyMustFail := false
	mock := &k8stest.FuncExecutor{
		ExecuteFunc: func(name string, args ...string) shell.CommandResult {
			full := name + " " + strings.Join(args, " ")
			if name == "kubectl" && !strings.HasPrefix(strings.Join(args, " "), "--context gke-ctx ") {
				t.Errorf("unpinned kubectl call in handleKueueReinstallation: %q", full)
			}
			if strings.Contains(full, "delete crd") {
				if _, statErr := os.Stat(manifestPath); statErr != nil {
					t.Errorf("kueue.yaml not written to disk before deleteAllKueueResources: %v", statErr)
				}
			}
			if applyMustFail && strings.Contains(full, "apply -f") {
				return shell.CommandResult{ExitCode: 1, Stderr: "apiserver webhook timeout"}
			}
			recordKueueReinstallEvent(full, &events)
			return shell.CommandResult{ExitCode: 0}
		},
	}
	orc := newTestClient(func(o *Client) {
		o.KubeContext = "gke-ctx"
		o.IsInteractiveFunc = func() bool { return true }
		o.Executor = mock
		o.KubeClient = &k8stest.MockKubeClient{
			Objects: map[string][]unstructured.Unstructured{
				"deployments":    {testKueueDeploymentObject("v0.15.2", 1, 1)},
				"endpointslices": {testEndpointSliceObject("kueue-system", "kueue-webhook-service", true, "10.0.0.1")},
			},
		}
		const happyBody = "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: kueue-system\n"
		pinTestManifestBody(o, happyBody, DefaultKueueManifestURL)
		o.HTTPClient = &k8stest.MockHTTPClient{
			GetFunc: func(string) (*http.Response, error) {
				events = append(events, "download")
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(happyBody)),
				}, nil
			},
		}
	})
	snapLogs, restoreLogs := logging.CaptureForTesting(t)
	defer restoreLogs()
	if err := orc.reinstallKueue("v0.15.2", "incomplete"); err != nil {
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
	applyErr := orc.reinstallKueue("v0.15.2", "incomplete")
	wantRecovery := "kubectl --context gke-ctx apply -f"
	if applyErr == nil || !strings.Contains(applyErr.Error(), wantRecovery) {
		t.Fatalf("handleKueueReinstallation(apply failure) = %v, want recovery hint %q", applyErr, wantRecovery)
	}
}

func recordKueueReinstallEvent(full string, events *[]string) {
	if strings.Contains(full, "delete crd") {
		*events = append(*events, "delete")
	}
	if strings.Contains(full, "apply -f") && strings.HasSuffix(full, scopedManifestFile("kueue", "gke-ctx")) {
		*events = append(*events, "apply")
	}
}

func TestKueueProbes_DoNotMisclassifyExecPluginNotFoundOrTransportErrors(t *testing.T) {
	t.Run("missing_exec_plugin_returns_error_not_missing_kueue", func(t *testing.T) {
		kc := &k8stest.MockKubeClient{
			GetErr: errors.New(`exec: "gke-gcloud-auth-plugin": executable file not found in $PATH`),
		}
		if _, _, err := ProbeGVRResourceExists(kc, CRDGVR, "Kueue CRD", KueueCRDName, ""); err == nil || !strings.Contains(err.Error(), "gke-gcloud-auth-plugin") {
			t.Errorf("probeGVRResourceExists(missing exec plugin) = %v, want exec plugin error", err)
		}
		if _, _, _, err := ProbeDeployment(kc, kueueNamespace, kueueControllerDeployment); err == nil || !strings.Contains(err.Error(), "gke-gcloud-auth-plugin") {
			t.Errorf("ProbeDeployment(missing exec plugin) = %v, want exec plugin error", err)
		}
	})

	t.Run("transport_error_is_wrapped_and_preserved", func(t *testing.T) {
		transportErr := errors.New("connection reset by peer")
		kc := &k8stest.MockKubeClient{GetErr: transportErr}
		if _, _, err := ProbeGVRResourceExists(kc, CRDGVR, "Kueue CRD", KueueCRDName, ""); !errors.Is(err, transportErr) {
			t.Errorf("probeGVRResourceExists() = %v, want wrapped %v", err, transportErr)
		}
		if _, _, _, err := ProbeDeployment(kc, kueueNamespace, kueueControllerDeployment); !errors.Is(err, transportErr) {
			t.Errorf("ProbeDeployment() = %v, want wrapped %v", err, transportErr)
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
			got := parseKueueWorkloadStatus(tt.obj)
			if got != tt.wantStatus {
				t.Errorf("parseKueueWorkloadStatus() = %v, want %v", got, tt.wantStatus)
			}
		})
	}
}

func TestListKueueWorkloads_V1Beta2ToV1Beta1Fallback(t *testing.T) {
	t.Parallel()
	var seenVersions []string
	dyn := &k8stest.VersionTrackingDynamicClient{
		ListByGVR: func(gvr schema.GroupVersionResource, _ string, _ metav1.ListOptions) (*unstructured.UnstructuredList, error) {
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
	forbiddenDyn := &k8stest.VersionTrackingDynamicClient{
		ListByGVR: func(gvr schema.GroupVersionResource, _ string, _ metav1.ListOptions) (*unstructured.UnstructuredList, error) {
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
			kc: &k8stest.MockKubeClient{
				Objects: map[string][]unstructured.Unstructured{"priorityclasses": {testPriorityClassObject("high")}},
			},
		},
		{
			name:      "forbidden_warns_and_proceeds",
			requested: "high",
			kc: &k8stest.MockKubeClient{
				GetErr: apierrors.NewForbidden(priorityClassGVR.GroupResource(), "high", errors.New("denied")),
			},
		},
		{
			name:      "invalid_flag_like_name_rejected_before_api_call",
			requested: "-A",
			kc: &k8stest.MockKubeClient{
				Objects: map[string][]unstructured.Unstructured{"priorityclasses": {testPriorityClassObject("system-cluster-critical")}},
			},
			wantErr: `invalid priority class name "-A"`,
		},
		{
			name:      "not_found_fails_fast",
			requested: "missing-pc",
			kc:        &k8stest.MockKubeClient{},
			wantErr:   `priority class "missing-pc" does not exist`,
		},
		{
			name:      "user_controlled_forbidden_name_does_not_bypass_not_found",
			requested: "403-forbidden-pc",
			kc:        &k8stest.MockKubeClient{},
			wantErr:   `priority class "403-forbidden-pc" does not exist`,
		},
		{
			name:      "other_error_fails_fast",
			requested: "missing-pc",
			kc:        &k8stest.MockKubeClient{GetErr: errors.New("Unable to connect to the server: i/o timeout")},
			wantErr:   "failed to verify PriorityClass",
		},
		{
			name:      "transport_error_is_propagated",
			requested: "missing-pc",
			kc:        &k8stest.MockKubeClient{GetErr: errors.New("connection refused")},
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
			orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
			orc.KubeClient = tc.kc
			err := orc.validateK8sPriorityClass(tc.requested)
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
		orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
		orc.KubeClient = &k8stest.MockKubeClient{
			Namespace: "ml",
			GetErrs: map[string]error{
				"localqueues/ml/team-q": apierrors.NewForbidden(KueueGVR(KueueAPIVersion, "localqueues").GroupResource(), "team-q", errors.New("forbidden")),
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
		orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
		orc.KubeClient = &k8stest.MockKubeClient{
			Namespace: "ml",
			ListErrs: map[string]error{
				"localqueues": apierrors.NewNotFound(KueueGVR(KueueAPIVersion, "localqueues").GroupResource(), ""),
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

	orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
	orc.KubeContext = "gke_p_us-central1_c"
	pinTestManifestBody(orc, raw, DefaultKueueManifestURL)
	orc.HTTPClient = &k8stest.MockHTTPClient{GetFunc: func(string) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(raw)),
		}, nil
	}}
	manifestPath, err := orc.prepareKueueManifest(DefaultKueueVersion)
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
	for _, want := range []string{"nvidia.com/gpu", GKESystemTaintKey} {
		if !strings.Contains(docs[0], want) {
			t.Errorf("kueue-controller-manager missing toleration %q:\n%s", want, docs[0])
		}
		if strings.Contains(docs[1], want) {
			t.Errorf("non-Kueue Deployment must not receive toleration %q:\n%s", want, docs[1])
		}
	}
	if !slices.Contains(addonInstallPermissionChecks, permissionCheck{verb: "create", gr: schema.GroupResource{Group: "admissionregistration.k8s.io", Resource: "mutatingwebhookconfigurations"}}) ||
		!slices.Contains(addonInstallPermissionChecks, permissionCheck{verb: "create", gr: schema.GroupResource{Group: "admissionregistration.k8s.io", Resource: "validatingwebhookconfigurations"}}) {
		t.Errorf("addonInstallPermissionChecks missing webhook create checks: %+v", addonInstallPermissionChecks)
	}
	if wrapped := WrapKueueApplyError("localqueue", KueueAPIVersion, errors.New(`no matches for kind "LocalQueue" in version "kueue.x-k8s.io/v1beta2"`)); !strings.Contains(wrapped.Error(), "--queue") || !strings.Contains(wrapped.Error(), DisableKueueEnvVar) {
		t.Errorf("WrapKueueApplyError(NoMatch) = %v, want actionable --queue / %s hint", wrapped, DisableKueueEnvVar)
	}
}

func TestListKueueResource_CoreVersionFallbackAndPinning(t *testing.T) {
	var versions []string
	kc := &k8stest.MockKubeClient{
		Namespace: "ml",
		ListFunc: func(gvr schema.GroupVersionResource, _, _, _ string) ([]unstructured.Unstructured, error) {
			versions = append(versions, gvr.Version)
			if gvr.Version == KueueAPIVersion {
				return nil, &apimeta.NoResourceMatchError{PartialResource: gvr}
			}
			return []unstructured.Unstructured{testLocalQueueObject("ml", "team-lq", "team-cq")}, nil
		},
	}
	orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
	orc.KubeClient = kc

	items, err := orc.ListKueueResource(kc, "localqueues", "ml", "")
	if err != nil || len(items) != 1 || items[0].GetName() != "team-lq" {
		t.Fatalf("first listKueueResource() = (%v, %v), want [team-lq]", items, err)
	}
	if !slices.Equal(versions, []string{KueueAPIVersion, kueueFallbackAPIVersion}) {
		t.Errorf("first call versions = %v, want [%s %s]", versions, KueueAPIVersion, kueueFallbackAPIVersion)
	}

	versions = nil
	if _, err := orc.ListKueueResource(kc, "resourceflavors", "", ""); err != nil {
		t.Fatalf("second listKueueResource() err = %v", err)
	}
	if !slices.Equal(versions, []string{kueueFallbackAPIVersion}) {
		t.Errorf("pinned call versions = %v, want [%s]", versions, kueueFallbackAPIVersion)
	}
}

func TestListKueueResource_TopologiesVersionFallbackAndPinning(t *testing.T) {
	var versions []string
	kc := &k8stest.MockKubeClient{
		ListFunc: func(gvr schema.GroupVersionResource, _, _, _ string) ([]unstructured.Unstructured, error) {
			versions = append(versions, gvr.Version)
			if gvr.Version != kueueTopologyAlphaAPIVersion {
				return nil, apierrors.NewNotFound(gvr.GroupResource(), "")
			}
			return []unstructured.Unstructured{testTopologyObject("tpu-topo", "cloud.google.com/gke-tpu-slice-2x2-id")}, nil
		},
	}
	orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
	items, err := orc.ListKueueResource(kc, "topologies", "", "")
	if err != nil || len(items) != 1 {
		t.Fatalf("listKueueResource(topologies) = (%v, %v), want 1 item", items, err)
	}
	if !slices.Equal(versions, []string{KueueAPIVersion, kueueFallbackAPIVersion, kueueTopologyAlphaAPIVersion}) {
		t.Errorf("topology versions tried = %v, want v1beta2->v1beta1->v1alpha1", versions)
	}
	if orc.kueueTopologyAPIVer != kueueTopologyAlphaAPIVersion || orc.kueueAPIVer != "" {
		t.Errorf("version pins = (topo=%q, core=%q), want (v1alpha1, \"\")", orc.kueueTopologyAPIVer, orc.kueueAPIVer)
	}

	versions = nil
	if _, err := orc.ListKueueResource(kc, "topologies", "", ""); err != nil {
		t.Fatalf("second pinned listKueueResource(topologies) err = %v", err)
	}
	if !slices.Equal(versions, []string{kueueTopologyAlphaAPIVersion}) {
		t.Errorf("pinned topology call tried = %v, want [%s]", versions, kueueTopologyAlphaAPIVersion)
	}
}

func TestGetKueueResource_VersionFallbackAndNonFallback(t *testing.T) {
	t.Run("empty name fails fast without calling API", func(t *testing.T) {
		called := 0
		kc := &k8stest.MockKubeClient{GetFunc: func(schema.GroupVersionResource, string, string) (*unstructured.Unstructured, error) {
			called++
			return nil, nil
		}}
		orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
		if _, err := orc.GetKueueResource(kc, "localqueues", "ml", "   "); err == nil || !strings.Contains(err.Error(), "name cannot be empty") || called != 0 {
			t.Fatalf("empty name getKueueResource() err=%v called=%d, want name-cannot-be-empty error and 0 calls", err, called)
		}
	})

	t.Run("named-object 404 does not fall back and pins version", func(t *testing.T) {
		var tried []string
		kc := &k8stest.MockKubeClient{GetFunc: func(gvr schema.GroupVersionResource, _, name string) (*unstructured.Unstructured, error) {
			tried = append(tried, gvr.Version)
			return nil, apierrors.NewNotFound(gvr.GroupResource(), name)
		}}
		orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
		if _, err := orc.GetKueueResource(kc, "localqueues", "ml", "missing-lq"); !apierrors.IsNotFound(err) {
			t.Fatalf("named 404 err = %v, want NotFound", err)
		}
		if !slices.Equal(tried, []string{KueueAPIVersion}) || orc.kueueAPIVer != KueueAPIVersion {
			t.Errorf("named 404 tried=%v pin=%q, want [%s] and pinned", tried, orc.kueueAPIVer, KueueAPIVersion)
		}
	})

	t.Run("403 Forbidden does not fall back and does not pin version", func(t *testing.T) {
		gr := KueueGVR(KueueAPIVersion, "localqueues").GroupResource()
		var tried []string
		kc := &k8stest.MockKubeClient{GetFunc: func(gvr schema.GroupVersionResource, _, name string) (*unstructured.Unstructured, error) {
			tried = append(tried, gvr.Version)
			return nil, apierrors.NewForbidden(gr, name, errors.New("denied"))
		}}
		orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
		if _, err := orc.GetKueueResource(kc, "localqueues", "ml", "team-lq"); !apierrors.IsForbidden(err) {
			t.Fatalf("403 err = %v, want Forbidden", err)
		}
		if !slices.Equal(tried, []string{KueueAPIVersion}) || orc.kueueAPIVer != "" {
			t.Errorf("403 tried=%v pin=%q, want [%s] and unpinned", tried, orc.kueueAPIVer, KueueAPIVersion)
		}
	})

	t.Run("TypeK8s resolveExplicitK8sLocalQueue falls back v1beta2 to v1beta1", func(t *testing.T) {
		kc := &k8stest.MockKubeClient{GetFunc: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
			if gvr.Version == KueueAPIVersion {
				return nil, &apimeta.NoResourceMatchError{PartialResource: gvr}
			}
			obj := testLocalQueueObject(ns, name, "legacy-cq")
			return &obj, nil
		}}
		orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
		orc.KubeClient = kc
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
		kc := &k8stest.MockKubeClient{
			Namespace: "ml",
			GetCounts: map[string]int{},
			Objects: map[string][]unstructured.Unstructured{
				"localqueues":   {testLocalQueueObject("ml", "solo-lq", "")},
				"clusterqueues": {testClusterQueueObject("solo-lq", "cpu", "memory")},
			},
		}
		orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
		orc.KubeClient = kc
		orc.Namespace = "ml"
		orc.Addons = AddonPlan{Resolved: true, JobSetEnabled: true, KueueEnabled: true}

		q, discovered, err := orc.ResolveKueueQueue("", "ml")
		if err != nil || !discovered || q != "solo-lq" {
			t.Fatalf("resolveKueueQueue() = (%q, %v, %v), want (solo-lq, true, nil)", q, discovered, err)
		}
		if got := orc.localQueueClusterQueues["ml/solo-lq"]; got != "solo-lq" {
			t.Fatalf("cached ClusterQueue = %q, want solo-lq (non-empty fallback)", got)
		}

		cq, err := orc.GetClusterQueueName("solo-lq", "ml")
		if err != nil || cq != "solo-lq" {
			t.Fatalf("GetClusterQueueName() = (%q, %v), want (solo-lq, nil)", cq, err)
		}
		if _, _, _, _, err := orc.CheckClusterQueueCoverage(cq, true, false); err != nil {
			t.Fatalf("CheckClusterQueueCoverage() err = %v", err)
		}
		if got := kc.GetCounts["localqueues"]; got != 0 {
			t.Errorf("LocalQueue GetResource calls on cache hit = %d, want 0", got)
		}
		if got := kc.GetCounts["clusterqueues"]; got != 1 {
			t.Errorf("ClusterQueue GetResource calls = %d, want 1", got)
		}
	})

	t.Run("SetLocalQueueClusterQueue populates cache so GetClusterQueueName skips LocalQueue read", func(t *testing.T) {
		kc := &k8stest.MockKubeClient{
			Namespace: "ml",
			GetCounts: map[string]int{},
			Objects: map[string][]unstructured.Unstructured{
				"clusterqueues": {testClusterQueueObject(DefaultClusterQueue, "cpu", "memory")},
			},
		}
		orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
		orc.KubeClient = kc
		orc.Namespace = "ml"
		orc.SetLocalQueueClusterQueue("ml", "new-lq", DefaultClusterQueue)
		cq, err := orc.GetClusterQueueName("new-lq", "ml")
		if err != nil || cq != DefaultClusterQueue {
			t.Fatalf("GetClusterQueueName() = (%q, %v), want (%q, nil)", cq, err, DefaultClusterQueue)
		}
		if got := kc.GetCounts["localqueues"]; got != 0 {
			t.Errorf("LocalQueue GetResource calls after SetLocalQueueClusterQueue = %d, want 0", got)
		}
	})
}

func TestKueueResource_NamespaceValidation(t *testing.T) {
	called := 0
	kc := &k8stest.MockKubeClient{
		ListFunc: func(schema.GroupVersionResource, string, string, string) ([]unstructured.Unstructured, error) {
			called++
			return nil, nil
		},
		GetFunc: func(schema.GroupVersionResource, string, string) (*unstructured.Unstructured, error) {
			called++
			return nil, nil
		},
	}
	orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
	if _, err := orc.ListKueueResource(kc, "localqueues", "  ", ""); err == nil || !strings.Contains(err.Error(), "namespace cannot be empty") {
		t.Errorf("listKueueResource(localqueues, blank) = %v, want empty-namespace error", err)
	}
	if _, err := orc.GetKueueResource(kc, "workloads", "", "wl-1"); err == nil || !strings.Contains(err.Error(), "namespace cannot be empty") {
		t.Errorf("getKueueResource(workloads, blank) = %v, want empty-namespace error", err)
	}
	if _, err := orc.ListKueueResource(kc, "clusterqueues", "ml", ""); err == nil || !strings.Contains(err.Error(), "cluster-scoped") {
		t.Errorf("listKueueResource(clusterqueues, ml) = %v, want cluster-scoped error", err)
	}
	if _, err := orc.GetKueueResource(kc, "resourceflavors", "ml", "rf-1"); err == nil || !strings.Contains(err.Error(), "cluster-scoped") {
		t.Errorf("getKueueResource(resourceflavors, ml) = %v, want cluster-scoped error", err)
	}
	if called != 0 {
		t.Errorf("API calls = %d, want 0 on namespace validation errors", called)
	}
}

func TestListKueueResource_NonFallbackAndExhaustion(t *testing.T) {
	var tried []string
	kcErr := &k8stest.MockKubeClient{ListFunc: func(gvr schema.GroupVersionResource, _, _, _ string) ([]unstructured.Unstructured, error) {
		tried = append(tried, gvr.Version)
		return nil, apierrors.NewInternalError(errors.New("apiserver 500"))
	}}
	orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
	if _, err := orc.ListKueueResource(kcErr, "clusterqueues", "", ""); !apierrors.IsInternalError(err) {
		t.Fatalf("listKueueResource(500) err = %v, want InternalError", err)
	}
	if !slices.Equal(tried, []string{KueueAPIVersion}) || orc.kueueAPIVer != "" {
		t.Errorf("500 tried=%v pin=%q, want [%s] and unpinned", tried, orc.kueueAPIVer, KueueAPIVersion)
	}

	tried = nil
	kc404 := &k8stest.MockKubeClient{ListFunc: func(gvr schema.GroupVersionResource, _, _, _ string) ([]unstructured.Unstructured, error) {
		tried = append(tried, gvr.Version)
		return nil, apierrors.NewNotFound(gvr.GroupResource(), "")
	}}
	if _, err := orc.ListKueueResource(kc404, "clusterqueues", "", ""); !apierrors.IsNotFound(err) {
		t.Fatalf("listKueueResource(all 404) err = %v, want NotFound", err)
	}
	if !slices.Equal(tried, []string{KueueAPIVersion, kueueFallbackAPIVersion}) || orc.kueueAPIVer != "" {
		t.Errorf("all-404 tried=%v pin=%q, want [v1beta2 v1beta1] and unpinned", tried, orc.kueueAPIVer)
	}
}

func TestListClusterQueues(t *testing.T) {
	t.Run("returns_sorted_non_empty_names", func(t *testing.T) {
		orc := newTestClient(func(o *Client) {
			o.KubeClient = &k8stest.MockKubeClient{
				Objects: map[string][]unstructured.Unstructured{
					"clusterqueues": {
						testClusterQueueObject("team-b", "cpu"),
						testClusterQueueObject("   ", "cpu"),
						testClusterQueueObject("default", "cpu"),
						testClusterQueueObject("alpha", "cpu"),
					},
				},
			}
		})
		got, err := orc.ListClusterQueues()
		if err != nil {
			t.Fatalf("ListClusterQueues() error = %v", err)
		}
		want := []string{"alpha", "default", "team-b"}
		if !slices.Equal(got, want) {
			t.Fatalf("ListClusterQueues() = %v, want %v", got, want)
		}
	})

	t.Run("empty_list", func(t *testing.T) {
		orc := newTestClient(func(o *Client) {
			o.KubeClient = &k8stest.MockKubeClient{}
		})
		got, err := orc.ListClusterQueues()
		if err != nil {
			t.Fatalf("ListClusterQueues(empty) error = %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("ListClusterQueues(empty) = %v, want empty", got)
		}
	})

	t.Run("propagates_list_error", func(t *testing.T) {
		orc := newTestClient(func(o *Client) {
			o.KubeClient = &k8stest.MockKubeClient{
				ListErrs: map[string]error{
					"clusterqueues": apierrors.NewForbidden(KueueGVR(KueueAPIVersion, "clusterqueues").GroupResource(), "", errors.New("denied")),
				},
			}
		})
		if _, err := orc.ListClusterQueues(); !IsForbiddenError(err) {
			t.Fatalf("ListClusterQueues(403) err = %v, want Forbidden", err)
		}
	})
}

func TestGetKueueResource_NilDetailsFallbackAndStalePin(t *testing.T) {
	var tried []string
	kc := &k8stest.MockKubeClient{GetFunc: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
		tried = append(tried, gvr.Version)
		if gvr.Version == KueueAPIVersion {
			return nil, &apierrors.StatusError{ErrStatus: metav1.Status{Status: metav1.StatusFailure, Reason: metav1.StatusReasonNotFound, Code: 404}}
		}
		obj := testLocalQueueObject(ns, name, "cq-legacy")
		return &obj, nil
	}}
	orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
	if _, err := orc.GetKueueResource(kc, "localqueues", "ml", "lq-1"); err != nil {
		t.Fatalf("getKueueResource(nil-details 404 fallback) err = %v", err)
	}
	if !slices.Equal(tried, []string{KueueAPIVersion, kueueFallbackAPIVersion}) || orc.kueueAPIVer != kueueFallbackAPIVersion {
		t.Errorf("nil-details fallback tried=%v pin=%q, want [v1beta2 v1beta1] and v1beta1", tried, orc.kueueAPIVer)
	}

	// Simulate in-session upgrade where pinned v1beta1 is removed and v1beta2 serves.
	tried = nil
	kcUpgraded := &k8stest.MockKubeClient{GetFunc: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
		tried = append(tried, gvr.Version)
		if gvr.Version == kueueFallbackAPIVersion {
			return nil, apierrors.NewNotFound(gvr.GroupResource(), "")
		}
		obj := testLocalQueueObject(ns, name, "cq-new")
		return &obj, nil
	}}
	if _, err := orc.GetKueueResource(kcUpgraded, "localqueues", "ml", "lq-1"); err != nil {
		t.Fatalf("getKueueResource(stale pin recovery) err = %v", err)
	}
	if !slices.Equal(tried, []string{kueueFallbackAPIVersion, KueueAPIVersion}) || orc.kueueAPIVer != KueueAPIVersion {
		t.Errorf("stale pin recovery tried=%v pin=%q, want [v1beta1 v1beta2] and v1beta2", tried, orc.kueueAPIVer)
	}
}

func TestDeleteAllKueueResources_UsesAllNamespacesAndGetPodDetails(t *testing.T) {
	t.Run("deleteAllKueueResources passes --all-namespaces for namespaced Kueue CRs", func(t *testing.T) {
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl delete": {{ExitCode: 0}, {ExitCode: 0}, {ExitCode: 0}, {ExitCode: 0}},
		})
		orc := newMockedTestClient(mockExec)
		if err := orc.deleteAllKueueResources(); err != nil {
			t.Fatalf("deleteAllKueueResources() err = %v", err)
		}
		var sawAllNS bool
		for _, call := range mockExec.Calls {
			if strings.Contains(call, "localqueues.kueue.x-k8s.io") && strings.Contains(call, "workloads.kueue.x-k8s.io") && strings.Contains(call, "--all-namespaces") {
				sawAllNS = true
			}
		}
		if !sawAllNS {
			t.Errorf("expected --all-namespaces on workloads/localqueues delete, got calls: %v", mockExec.Calls)
		}
	})

	t.Run("getKueuePodDetails uses request timeout and reports init container and unschedulable reasons", func(t *testing.T) {
		podsJSON := `{"items":[
			{"metadata":{"name":"kueue-init"},"status":{"initContainerStatuses":[{"name":"init","state":{"waiting":{"reason":"ImagePullBackOff","message":"pull denied"}}}]}},
			{"metadata":{"name":"kueue-pend"},"status":{"conditions":[{"type":"PodScheduled","status":"False","reason":"Unschedulable","message":"0/3 nodes available"}]}}
		]}`
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get pods -n kueue-system -l control-plane=controller-manager -o json --request-timeout=10s": {
				{ExitCode: 0, Stdout: podsJSON},
			},
		})
		orc := newMockedTestClient(mockExec)
		got := orc.getKueuePodDetails()
		if !strings.Contains(got, "kueue-init") || !strings.Contains(got, "ImagePullBackOff") {
			t.Errorf("getKueuePodDetails missing init container reason:\n%s", got)
		}
		if !strings.Contains(got, "kueue-pend") || !strings.Contains(got, "Unschedulable") {
			t.Errorf("getKueuePodDetails missing unschedulable condition:\n%s", got)
		}
	})
}

func TestGetClusterQueueName_NilObjectAndConcurrentPinning(t *testing.T) {
	t.Run("nil object from getKueueResource falls back to LocalQueue name without panic", func(t *testing.T) {
		orc := newMockedTestClient(nil)
		orc.KubeClient = &k8stest.MockKubeClient{
			GetFunc: func(schema.GroupVersionResource, string, string) (*unstructured.Unstructured, error) {
				return nil, nil
			},
		}
		got, err := orc.GetClusterQueueName("lq-nil", "default")
		if err != nil || got != "lq-nil" {
			t.Fatalf("getClusterQueueName(nil obj) = (%q, %v), want (lq-nil, nil)", got, err)
		}
	})

	t.Run("concurrent listKueueResource calls are race-free", func(t *testing.T) {
		kc := &k8stest.MockKubeClient{
			ListFunc: func(gvr schema.GroupVersionResource, ns, _, _ string) ([]unstructured.Unstructured, error) {
				if gvr.Version == KueueAPIVersion {
					return nil, apierrors.NewNotFound(gvr.GroupResource(), "")
				}
				return []unstructured.Unstructured{testLocalQueueObject(ns, "lq-1", "cq-1")}, nil
			},
		}
		orc := newMockedTestClient(nil)
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				items, err := orc.ListKueueResource(kc, "localqueues", "default", "")
				if err != nil || len(items) != 1 {
					t.Errorf("concurrent listKueueResource() = (%d, %v), want (1, nil)", len(items), err)
				}
			})
		}
		wg.Wait()
	})

	t.Run("concurrent localQueueClusterQueues reads, writes, and resets are race-free", func(t *testing.T) {
		orc := newMockedTestClient(nil)
		orc.KubeClient = &k8stest.MockKubeClient{
			GetFunc: func(_ schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
				obj := testLocalQueueObject(ns, name, "cq-"+name)
				return &obj, nil
			},
		}
		var wg sync.WaitGroup
		for i := range 8 {
			wg.Go(func() {
				lq := fmt.Sprintf("lq-%d", i%3)
				orc.SetLocalQueueClusterQueue("default", lq, "cq-"+lq)
				got, err := orc.GetClusterQueueName(lq, "default")
				if err != nil || got != "cq-"+lq {
					t.Errorf("getClusterQueueName(%s) = (%q, %v), want cq-%s", lq, got, err, lq)
				}
				if i%4 == 0 {
					orc.ResetSubmissionState()
				}
			})
		}
		wg.Wait()
	})
}

func TestWrapKueueApplyError_MissingNamespaceNotMisreportedAsMissingAPI(t *testing.T) {
	t.Parallel()
	missingNS := apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, "deleted-ns")
	wrappedNS := WrapKueueApplyError("localqueue", KueueAPIVersion, fmt.Errorf(`failed to apply LocalQueue "default" in namespace "deleted-ns": %w`, missingNS))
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
	wrappedAPI := WrapKueueApplyError("localqueue", KueueAPIVersion, missingAPI)
	if !strings.Contains(wrappedAPI.Error(), "does not serve API v1beta2") {
		t.Errorf("NoKindMatchError should report missing Kueue API, got: %v", wrappedAPI)
	}
}

func TestDeleteAllKueueResources_InvalidatesKueueCaches(t *testing.T) {
	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl delete": {{ExitCode: 0}, {ExitCode: 0}, {ExitCode: 0}},
	})
	orc := newMockedTestClient(mockExec)
	orc.KubeContext = "test-ctx"
	orc.kueueAPIVer = "v1beta1"
	orc.resourceFlavorsCached = true
	orc.resourceFlavors = []unstructured.Unstructured{testResourceFlavorObject("stale-rf", "", "")}

	if err := orc.deleteAllKueueResources(); err != nil {
		t.Fatalf("deleteAllKueueResources() err = %v", err)
	}
	if orc.kueueAPIVer != "" || orc.resourceFlavorsCached || len(orc.resourceFlavors) != 0 {
		t.Errorf("deleteAllKueueResources() left stale Kueue caches: apiVer=%q cached=%v len=%d", orc.kueueAPIVer, orc.resourceFlavorsCached, len(orc.resourceFlavors))
	}
}

func TestFindTargetWorkload(t *testing.T) {
	tests := []struct {
		name                   string
		timeout                time.Duration
		mockWorkloads          []string
		mockWorkloadsResponses [][]string
		mockErr                error
		wantWorkload           string
		expectedError          string
	}{
		{
			name:          "Immediate discovery",
			timeout:       50 * time.Millisecond,
			mockWorkloads: []string{"jobset-workload-1"},
			wantWorkload:  "jobset-workload-1",
		},
		{
			name:                   "Delayed discovery retry",
			timeout:                1 * time.Second,
			mockWorkloadsResponses: [][]string{{}, {"jobset-workload-delayed"}},
			wantWorkload:           "jobset-workload-delayed",
		},
		{
			name:          "Discovery timeout",
			timeout:       100 * time.Millisecond,
			mockWorkloads: []string{},
			expectedError: "failed to find Kueue workload for jobset test-workload (timed out waiting for Kueue to create workload)",
		},
		{
			name:          "Immediate discovery with timeout <= 0",
			timeout:       0,
			mockWorkloads: []string{"jobset-workload-instant"},
			wantWorkload:  "jobset-workload-instant",
		},
		{
			name:          "Discovery failure with timeout <= 0",
			timeout:       0,
			mockWorkloads: []string{},
			expectedError: "failed to find Kueue workload for jobset test-workload",
		},
		{
			name:          "KubeClient is nil",
			timeout:       50 * time.Millisecond,
			mockWorkloads: []string{"jobset-workload-1"},
			expectedError: "kubernetes client is not initialized",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "nonexistent"))
			mockKube := &k8stest.MockKubeClient{
				Workloads:          tt.mockWorkloads,
				WorkloadsResponses: tt.mockWorkloadsResponses,
				Err:                tt.mockErr,
			}
			orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
			if tt.name == "KubeClient is nil" {
				orc.KubeClient = nil
			} else {
				orc.KubeClient = mockKube
			}

			got, err := orc.findTargetWorkloadForKind("default", "test-workload", tt.timeout, !orc.JobSetEnabled())
			if tt.expectedError == "" {
				if err != nil {
					t.Fatalf("findTargetWorkload unexpected error: %v", err)
				}
				if got != tt.wantWorkload {
					t.Errorf("findTargetWorkload = %q, want %q", got, tt.wantWorkload)
				}
			} else {
				if err == nil || !strings.Contains(err.Error(), tt.expectedError) {
					t.Errorf("findTargetWorkload error = %v, want containing %q", err, tt.expectedError)
				}
			}
		})
	}

	t.Run("Lazy initialization when kubeClient is nil or has nil dynClient", func(t *testing.T) {
		mockDyn := &k8stest.MockDynamicClient{
			GetFunc: func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
				obj := &unstructured.Unstructured{}
				obj.SetUID(types.UID("jobset-uid-lazy"))
				return obj, nil
			},
			ListFunc: func(ctx context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
				wl := unstructured.Unstructured{}
				wl.SetName("jobset-workload-lazy")
				return &unstructured.UnstructuredList{Items: []unstructured.Unstructured{wl}}, nil
			},
		}

		// Case 1: kubeClient is nil, dynClient is set on orchestrator
		orc1 := newMockedTestClient(k8stest.NewMockExecutor(nil))
		orc1.KubeClient = nil
		orc1.DynClient = mockDyn
		got1, err1 := orc1.findTargetWorkloadForKind("default", "test-workload", 50*time.Millisecond, !orc1.JobSetEnabled())
		if err1 != nil || got1 != "jobset-workload-lazy" {
			t.Errorf("findTargetWorkload with nil kubeClient = (%q, %v), want (%q, nil)", got1, err1, "jobset-workload-lazy")
		}

		// Case 2: kubeClient is DefaultKubeClient with nil dynClient, dynClient is set on orchestrator
		orc2 := newMockedTestClient(k8stest.NewMockExecutor(nil))
		orc2.KubeClient = &DefaultKubeClient{}
		orc2.DynClient = mockDyn
		got2, err2 := orc2.findTargetWorkloadForKind("default", "test-workload", 50*time.Millisecond, !orc2.JobSetEnabled())
		if err2 != nil || got2 != "jobset-workload-lazy" {
			t.Errorf("findTargetWorkload with nil DefaultKubeClient.dynClient = (%q, %v), want (%q, nil)", got2, err2, "jobset-workload-lazy")
		}
	})
}

func TestFindTargetWorkloadForKind_FailFastOnAuthErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "403 Forbidden", err: apierrors.NewForbidden(KueueGVR(KueueAPIVersion, "workloads").GroupResource(), "", errors.New("denied"))},
		{name: "401 Unauthorized", err: apierrors.NewUnauthorized("token expired")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kc := &k8stest.MockKubeClient{
				Namespace: "ml",
				Err:       tc.err,
			}
			orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
			orc.SleepFunc = func(time.Duration) {
				t.Fatalf("unexpected sleep on fail-fast auth error (%s)", tc.name)
			}
			orc.KubeClient = kc
			_, err := orc.findTargetWorkloadForKind("ml", "my-job", 5*time.Second, false)
			if !errors.Is(err, tc.err) {
				t.Fatalf("findTargetWorkloadForKind(%s) err = %v, want wrapped %v", tc.name, err, tc.err)
			}
			if kc.WorkloadCallCount != 1 {
				t.Errorf("findTargetWorkloadForKind(%s) ListWorkloads calls = %d, want 1", tc.name, kc.WorkloadCallCount)
			}
		})
	}
}

func TestFindTargetWorkloadForKind_BatchJobSkipsJobSetGet(t *testing.T) {
	sawJobSetGet := false
	dyn := &k8stest.VersionTrackingDynamicClient{
		GetByGVR: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
			if gvr == JobSetGVR {
				sawJobSetGet = true
			}
			return nil, apierrors.NewNotFound(gvr.GroupResource(), name)
		},
	}
	c := newMockedTestClient(k8stest.NewMockExecutor(nil))
	c.SetDynamicClient(dyn)
	_, err := c.findTargetWorkloadForKind("ml", "t3-job", 0, true)
	if sawJobSetGet {
		t.Errorf("findTargetWorkloadForKind(isBatchJob=true) must not query JobSetGVR")
	}
	if err == nil || !strings.Contains(err.Error(), "failed to find Kueue workload for job t3-job") {
		t.Errorf("findTargetWorkloadForKind(isBatchJob=true) err = %v, want 'for job t3-job'", err)
	}
}

func TestWaitWorkloadFinished_TimeoutUsesClusterName(t *testing.T) {
	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl wait --for=condition=Finished": {{ExitCode: 1, Stderr: "error: timed out waiting for the condition"}},
		"kubectl get events":                    {{ExitCode: 0, Stdout: ""}},
		"kubectl get pods":                      {{ExitCode: 0, Stdout: ""}},
	})
	c := newMockedTestClient(mockExec)
	snap, restore := logging.CaptureForTesting(t)
	defer restore()
	err := c.waitWorkloadFinished("jobset-j1", "my-cluster", "ml", "5s", "", "j1")
	if err == nil || !strings.Contains(err.Error(), "job timed out") {
		t.Fatalf("waitWorkloadFinished(timeout) = %v", err)
	}
	_, errOut := snap()
	if !strings.Contains(errOut, "gcluster job inspect --name j1 --cluster my-cluster --gke-namespace ml") {
		t.Errorf("expected clusterName in timeout inspect hint, got %q", errOut)
	}
}

func TestClearQueueIfKueueDisabledAndRenderLocalQueue(t *testing.T) {
	c := newTestClient(func(o *Client) {
		o.Addons = AddonPlan{Resolved: true, KueueEnabled: false}
	})
	job := orchestrator.JobDefinition{KueueQueueName: "team-q"}
	if !c.ClearQueueIfKueueDisabled(&job) || job.KueueQueueName != "" {
		t.Errorf("ClearQueueIfKueueDisabled() did not clear queue: %q", job.KueueQueueName)
	}
	rendered, err := c.RenderLocalQueueInNamespace("lq-a", "cq-a", "ml")
	if err != nil || !strings.Contains(string(rendered), `clusterQueue: "cq-a"`) || !strings.Contains(string(rendered), "namespace: ml") {
		t.Fatalf("RenderLocalQueueInNamespace() = (%q, %v)", string(rendered), err)
	}
	if RequiredResourceLabel(true, true) != "'cpu' and 'memory'" || RequiredResourceLabel(true, false) != "'cpu'" || RequiredResourceLabel(false, true) != "'memory'" {
		t.Errorf("RequiredResourceLabel mismatch")
	}
}

func TestWaitForKueueWebhookFast_NilRolloutForbiddenFailsOpen(t *testing.T) {
	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl rollout status": {{ExitCode: 1, Stderr: "Error from server (Forbidden): forbidden"}},
	})
	c := newMockedTestClient(mockExec)
	c.KubeClient = &k8stest.MockKubeClient{
		ListErrs: map[string]error{
			"endpointslices": apierrors.NewForbidden(EndpointSliceGVR.GroupResource(), "kueue-webhook-service", errors.New("forbidden")),
		},
	}
	if err := c.waitForKueueWebhookFast(nil); err != nil {
		t.Fatalf("waitForKueueWebhookFast(nil) on rollout 403 err = %v, want nil", err)
	}
	rolloutCalls := 0
	for _, call := range mockExec.Calls {
		if strings.Contains(call, "kubectl rollout status") {
			rolloutCalls++
		}
	}
	if rolloutCalls != 1 {
		t.Errorf("direct waitForKueueWebhookFast(nil) rollout calls = %d, want 1 (calls=%v)", rolloutCalls, mockExec.Calls)
	}
}

func TestProbeKueueWebhookReadiness_SkipsFinalSleep(t *testing.T) {
	applyFailures := make([]shell.CommandResult, 20)
	for i := range applyFailures {
		applyFailures[i] = shell.CommandResult{ExitCode: 1, Stderr: "connection refused"}
	}
	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl apply -f":  applyFailures,
		"kubectl delete -f": {{ExitCode: 0}},
	})
	c := newMockedTestClient(mockExec)
	sleeps := 0
	c.SleepFunc = func(time.Duration) { sleeps++ }

	err := c.probeKueueWebhookReadiness()
	if err == nil || !strings.Contains(err.Error(), "timed out waiting for Kueue webhook") || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("probeKueueWebhookReadiness() err = %v, want timeout error with last error", err)
	}
	if sleeps != 19 {
		t.Errorf("probeKueueWebhookReadiness() sleeps = %d, want 19 (no sleep after 20th failed attempt)", sleeps)
	}
	if len(mockExec.Timeouts) != 21 {
		t.Errorf("probeKueueWebhookReadiness() timed calls = %d, want 21 (20 applies + 1 cleanup delete)", len(mockExec.Timeouts))
	}
	for i, d := range mockExec.Timeouts {
		if d != 30*time.Second {
			t.Errorf("probeKueueWebhookReadiness() timeout[%d] = %v, want 30s", i, d)
		}
	}
}
