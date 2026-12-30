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
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/internal/k8stest"
	"hpc-toolkit/pkg/shell"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	k8syaml "sigs.k8s.io/yaml"
)

func testCRDObject(name string) unstructured.Unstructured {
	return unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apiextensions.k8s.io/v1",
		"kind":       "CustomResourceDefinition",
		"metadata":   map[string]any{"name": name},
	}}
}

func testServiceObject(ns, name string) unstructured.Unstructured {
	return unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Service",
		"metadata":   map[string]any{"name": name, "namespace": ns},
	}}
}

func testEndpointSliceObject(ns, svcName string, ready bool, addr string) unstructured.Unstructured {
	var endpoints []any
	if addr != "" {
		endpoints = []any{map[string]any{
			"addresses":  []any{addr},
			"conditions": map[string]any{"ready": ready},
		}}
	}
	return unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "discovery.io/v1",
		"kind":       "EndpointSlice",
		"metadata": map[string]any{
			"name":      svcName + "-abc",
			"namespace": ns,
			"labels":    map[string]any{"kubernetes.io/service-name": svcName},
		},
		"endpoints": endpoints,
	}}
}

func testKueueDeploymentObject(version string, replicas, available int64) unstructured.Unstructured {
	return unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata": map[string]any{
			"name":       kueueControllerDeployment,
			"namespace":  kueueNamespace,
			"generation": int64(1),
		},
		"spec": map[string]any{
			"replicas": replicas,
			"template": map[string]any{
				"spec": map[string]any{
					"containers": []any{map[string]any{
						"name":  "manager",
						"image": "registry.io/kueue/kueue:" + version,
					}},
				},
			},
		},
		"status": map[string]any{
			"observedGeneration": int64(1),
			"replicas":           replicas,
			"updatedReplicas":    replicas,
			"availableReplicas":  available,
		},
	}}
}

func resolveAddonOnlyForTest(orc *Client, disableEnv, clusterName string) error {
	var origGetenv func(string) string
	var origProbe func(context.Context) bool
	if orc.Connectivity != nil {
		origGetenv = orc.Connectivity.Getenv
		origProbe = orc.Connectivity.Probe
	}
	if origProbe == nil {
		origProbe = func(context.Context) bool { return true }
	}
	orc.Connectivity = &ConnectivityChecker{
		Getenv: func(k string) string {
			if k == disableEnv {
				return "1"
			}
			if origGetenv != nil {
				return origGetenv(k)
			}
			return ""
		},
		Probe: origProbe,
	}
	orc.IsInteractiveFunc = func() bool { return false }
	orc.Addons = AddonPlan{}
	return orc.resolveClusterAddons(&orchestrator.JobDefinition{ClusterName: clusterName}, false, AddonPolicy{
		AutoInstallNonInteractive: true,
		UpgradeOutdatedKueue:      true,
	})
}

func resolveJobSetOnlyForTest(orc *Client) error {
	return resolveAddonOnlyForTest(orc, DisableKueueEnvVar, "test-cluster")
}

func TestCleanAndProcessManifests(t *testing.T) {
	orc := newTestClient()

	inputYAML := `
apiVersion: v1
kind: Pod
metadata:
  name: test-pod
  description: this should be removed
spec:
  containers:
  - name: main
    image: nginx
    description: this should also be removed
`

	cleaned, err := orc.cleanAndProcessManifests([]byte(inputYAML), nil)
	if err != nil {
		t.Fatalf("cleanAndProcessManifests failed: %v", err)
	}

	output := string(cleaned)

	if strings.Contains(output, "description:") {
		t.Errorf("expected descriptions to be removed, but got: %s", output)
	}
	if !strings.Contains(output, "test-pod") {
		t.Errorf("expected test-pod to be preserved, but got: %s", output)
	}
}

const (
	jobSetSelectorCmd     = "kubectl get service jobset-webhook-service -n jobset-system -o jsonpath={.spec.selector} --request-timeout=10s"
	jobSetPodsCmd         = "kubectl get pods -n jobset-system -o json --request-timeout=10s"
	jobSetRolloutCmd      = "kubectl rollout status deployment/jobset-controller-manager -n jobset-system --timeout=600s"
	jobSetApplyCmd        = "kubectl apply -f"
	jobSetTestKubeContext = "gke_test-project_us-central1_test-cluster"
	jobSetPinnedKubectl   = "kubectl --context " + jobSetTestKubeContext
	testJobSetManifest    = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: jobset-controller-manager
  namespace: jobset-system
spec:
  template:
    metadata:
      labels:
        control-plane: controller-manager
    spec:
      containers:
      - name: manager
        image: jobset:test
`
)

type kubeGetResult struct {
	present bool
	err     error
}

type kubeListResult struct {
	items []unstructured.Unstructured
	err   error
}

type jobSetKubeState struct {
	crd       kubeGetResult
	service   kubeGetResult
	endpoints []kubeListResult
	apiGroups map[string]bool
}

var (
	kubePresent       = kubeGetResult{present: true}
	kubeAbsent        = kubeGetResult{}
	kubeForbidden     = kubeGetResult{err: apierrors.NewForbidden(CRDGVR.GroupResource(), jobSetCRDName, errors.New("access denied"))}
	kubeUnreachable   = kubeGetResult{err: errors.New("api server error: Unable to connect to the server")}
	kubeReadyEP       = kubeListResult{items: []unstructured.Unstructured{testEndpointSliceObject(jobSetNamespace, jobSetWebhookServiceName, true, "10.0.0.1")}}
	kubeNotReadyEP    = kubeListResult{items: []unstructured.Unstructured{testEndpointSliceObject(jobSetNamespace, jobSetWebhookServiceName, false, "10.0.0.1")}}
	kubeEmptyEP       = kubeListResult{}
	kubeForbiddenEP   = kubeListResult{err: apierrors.NewForbidden(EndpointSliceGVR.GroupResource(), jobSetWebhookServiceName, errors.New("access denied"))}
	kubeUnreachableEP = kubeListResult{err: errors.New("api server error: Unable to connect to the server")}
	kubeMalformedEP   = kubeListResult{items: []unstructured.Unstructured{{Object: map[string]any{"endpoints": "not-an-array"}}}}

	readForbidden  = shell.CommandResult{ExitCode: 1, Stderr: "Error from server (Forbidden): access denied"}
	commandOK      = shell.CommandResult{ExitCode: 0}
	legacySelector = shell.CommandResult{ExitCode: 0, Stdout: `{"control-plane":"controller-manager"}`}
	noPods         = shell.CommandResult{ExitCode: 0, Stdout: `{"items":[]}`}
)

func commandsWithPrefix(m *k8stest.MockExecutor, prefix string) []string {
	var cmds []string
	for _, c := range m.Calls {
		if strings.HasPrefix(c, prefix) {
			cmds = append(cmds, c)
		}
	}
	return cmds
}

func callsWithPrefix(m *k8stest.MockExecutor, prefix string) int {
	return len(commandsWithPrefix(m, prefix))
}

// generatedJobSetManifest is where a fresh install in these tests writes the JobSet manifest.
func generatedJobSetManifest() string {
	return filepath.Join(os.Getenv("HOME"), ".gcluster", "generated", "jobset-"+jobSetTestKubeContext+".yaml")
}

// newJobSetTestOrchestrator wires responses into an orchestrator with no poll delay, an isolated
// home directory, a MockKubeClient backed by state, and an HTTP client and prompt that fail the
// test if JobSet manifests are downloaded or the user is prompted.
func newJobSetTestOrchestrator(t *testing.T, state *jobSetKubeState, responses map[string][]shell.CommandResult) (*Client, *k8stest.MockExecutor, *k8stest.MockKubeClient) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	origInterval := jobSetWebhookPollInterval
	jobSetWebhookPollInterval = 0
	t.Cleanup(func() { jobSetWebhookPollInterval = origInterval })
	origPrompt := shell.PromptYesNo
	shell.PromptYesNo = func(prompt string) bool {
		t.Fatalf("unexpected prompt: %s", prompt)
		return false
	}
	t.Cleanup(func() { shell.PromptYesNo = origPrompt })

	if state == nil {
		state = &jobSetKubeState{}
	}
	epIdx := 0
	kc := &k8stest.MockKubeClient{
		Namespace:  "default",
		GetCounts:  map[string]int{},
		ListCounts: map[string]int{},
		APIGroups:  state.apiGroups,
		GetFunc: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
			switch {
			case gvr == CRDGVR && name == jobSetCRDName:
				if state.crd.err != nil {
					return nil, state.crd.err
				}
				if state.crd.present {
					obj := testCRDObject(jobSetCRDName)
					return &obj, nil
				}
			case gvr == ServiceGVR && ns == jobSetNamespace && name == jobSetWebhookServiceName:
				if state.service.err != nil {
					return nil, state.service.err
				}
				if state.service.present {
					obj := testServiceObject(jobSetNamespace, jobSetWebhookServiceName)
					return &obj, nil
				}
			}
			return nil, apierrors.NewNotFound(gvr.GroupResource(), name)
		},
		ListFunc: func(gvr schema.GroupVersionResource, _, _, _ string) ([]unstructured.Unstructured, error) {
			if gvr != EndpointSliceGVR {
				return nil, nil
			}
			if epIdx >= len(state.endpoints) {
				return nil, fmt.Errorf("unexpected EndpointSlice read #%d", epIdx+1)
			}
			res := state.endpoints[epIdx]
			epIdx++
			return res.items, res.err
		},
	}

	mockExec := k8stest.NewMockExecutor(responses)
	orc := newMockedTestClient(mockExec)
	orc.KubeClient = kc
	orc.KubeContext = jobSetTestKubeContext
	orc.HTTPClient = &k8stest.MockHTTPClient{GetFunc: func(url string) (*http.Response, error) {
		t.Fatalf("unexpected download of %s", url)
		return nil, nil
	}}
	return orc, mockExec, kc
}

func testSHA256Hex(body string) string {
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:])
}

func pinTestManifestBody(orc *Client, body string, urls ...string) {
	digest := testSHA256Hex(body)
	if orc.ManifestSHA256 == nil {
		orc.ManifestSHA256 = make(map[string]string, len(urls))
	}
	for _, u := range urls {
		orc.ManifestSHA256[u] = digest
	}
}

func serveJobSetManifest(orc *Client, status int, body string) {
	pinTestManifestBody(orc, body, DefaultJobSetManifestURL)
	orc.HTTPClient = &k8stest.MockHTTPClient{GetFunc: func(url string) (*http.Response, error) {
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	}}
}

// assertNoKubectlCalls fails if any kubectl command (blocking or streamed) ran.
func assertNoKubectlCalls(t *testing.T, m *k8stest.MockExecutor) {
	t.Helper()
	if len(m.Calls) != 0 || len(m.StreamCalls) != 0 {
		t.Errorf("expected 0 subprocess calls, got calls=%v stream=%v", m.Calls, m.StreamCalls)
	}
}

// assertNoJobSetMutation fails unless every command was a kubectl get read and nothing was streamed.
func assertNoJobSetMutation(t *testing.T, m *k8stest.MockExecutor) {
	t.Helper()
	for _, c := range m.Calls {
		if !strings.HasPrefix(c, "kubectl get ") {
			t.Errorf("unexpected command %q; only kubectl get reads are allowed", c)
		}
	}
	if len(m.StreamCalls) != 0 {
		t.Errorf("unexpected streamed commands: %v", m.StreamCalls)
	}
}

// assertEveryKubectlCallPinned fails unless every kubectl call, streamed or not, carried --context ctx.
func assertEveryKubectlCallPinned(t *testing.T, m *k8stest.MockExecutor, ctx string) {
	t.Helper()
	kubectlCalls := 0
	for _, c := range slices.Concat(m.Calls, m.StreamCalls) {
		if strings.HasPrefix(c, "kubectl ") {
			kubectlCalls++
		}
	}
	if len(m.Contexts) != kubectlCalls {
		t.Errorf("%d of %d kubectl calls carried --context; want all of them", len(m.Contexts), kubectlCalls)
	}
	if kubectlCalls > 0 {
		m.AssertAllKubectlPinned(t, ctx)
	}
}

func assertContainsAll(t *testing.T, got string, want, notWant []string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(got, w) {
			t.Errorf("missing %q; got:\n%s", w, got)
		}
	}
	for _, w := range notWant {
		if strings.Contains(got, w) {
			t.Errorf("unexpectedly contains %q; got:\n%s", w, got)
		}
	}
}

func TestJobSetWebhookWaitBudget(t *testing.T) {
	if jobSetWebhookWaitTimeout != 5*time.Minute || jobSetWebhookPollInterval != 3*time.Second || jobSetWebhookPollAttempts != 100 {
		t.Errorf("wait budget = %s, poll interval = %s, attempts = %d; want 5m0s, 3s, 100 (the documented 5-minute wait)",
			jobSetWebhookWaitTimeout, jobSetWebhookPollInterval, jobSetWebhookPollAttempts)
	}
}

func TestCheckAndInstallJobSetCRD_ExistingInstallWaitsWithoutModifying(t *testing.T) {
	tests := []struct {
		name              string
		crd, service      kubeGetResult
		endpoints         []kubeListResult
		wantServiceCalls  int
		wantEndpointCalls int
	}{
		{
			name: "webhook ready on first read skips Service read",
			crd:  kubePresent, service: kubePresent,
			endpoints:         []kubeListResult{kubeReadyEP},
			wantServiceCalls:  0,
			wantEndpointCalls: 1,
		},
		{
			name: "controller pod replacement: no ready endpoint until the third read",
			crd:  kubePresent, service: kubePresent,
			endpoints:         []kubeListResult{kubeNotReadyEP, kubeEmptyEP, kubeReadyEP},
			wantServiceCalls:  1,
			wantEndpointCalls: 3,
		},
		{
			name: "transient endpoint read failure, then ready",
			crd:  kubePresent, service: kubePresent,
			endpoints:         []kubeListResult{kubeUnreachableEP, kubeReadyEP},
			wantServiceCalls:  1,
			wantEndpointCalls: 2,
		},
		{
			name: "forbidden reads count as installed and healthy",
			crd:  kubeForbidden, service: kubeForbidden,
			endpoints:         []kubeListResult{kubeForbiddenEP},
			wantServiceCalls:  1,
			wantEndpointCalls: 1,
		},
		{
			name: "present CRD with forbidden endpoint read verifies Service once",
			crd:  kubePresent, service: kubePresent,
			endpoints:         []kubeListResult{kubeForbiddenEP},
			wantServiceCalls:  1,
			wantEndpointCalls: 1,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			orc, mockExec, kc := newJobSetTestOrchestrator(t, &jobSetKubeState{
				crd:       tc.crd,
				service:   tc.service,
				endpoints: tc.endpoints,
				apiGroups: map[string]bool{"jobset.x-k8s.io": true},
			}, nil)

			if err := resolveJobSetOnlyForTest(orc); err != nil {
				t.Fatalf("checkAndInstallJobSetCRD() error = %v, want nil", err)
			}
			if got := kc.GetCounts["services"]; got != tc.wantServiceCalls {
				t.Errorf("Service reads = %d, want %d", got, tc.wantServiceCalls)
			}
			if got := kc.ListCounts["endpointslices"]; got != tc.wantEndpointCalls {
				t.Errorf("EndpointSlice reads = %d, want %d", got, tc.wantEndpointCalls)
			}
			assertNoKubectlCalls(t, mockExec)
		})
	}
}

func TestCheckAndInstallJobSetCRD_ExistingInstallNeverReady(t *testing.T) {
	podsJSON := `{"items":[{"metadata":{"name":"jobset-controller-manager-abc","labels":{"control-plane":"controller-manager"}},"status":{"phase":"Running","conditions":[{"type":"Ready","status":"True"}]}}]}`
	tests := []struct {
		name          string
		endpoints     []kubeListResult
		want, notWant []string
		wantDiagnosis bool
	}{
		{
			name:      "readable but no ready endpoint",
			endpoints: slices.Repeat([]kubeListResult{kubeNotReadyEP}, jobSetWebhookPollAttempts),
			want: []string{
				"JobSet is installed but its webhook is not ready, and gcluster did not modify the existing JobSet installation: ",
				"the JobSet webhook Service jobset-system/jobset-webhook-service has no ready endpoint after ",
				"failurePolicy: Fail",
				"0 of 1 pods in jobset-system match",
				"No pod matches the Service selector",
				jobSetPinnedKubectl + ` -n jobset-system get "deployments,services,pods" -o wide --show-labels`,
			},
			notWant:       []string{"the last read failed"},
			wantDiagnosis: true,
		},
		{
			name:          "readable at first, then the last read fails",
			endpoints:     append([]kubeListResult{kubeNotReadyEP}, slices.Repeat([]kubeListResult{kubeUnreachableEP}, jobSetWebhookPollAttempts-1)...),
			want:          []string{"has no ready endpoint after ", "the last read failed: ", "Unable to connect to the server", "failurePolicy: Fail"},
			wantDiagnosis: true,
		},
		{
			name:      "endpoints never readable",
			endpoints: slices.Repeat([]kubeListResult{kubeUnreachableEP}, jobSetWebhookPollAttempts),
			want: []string{
				"gcluster did not modify the existing JobSet installation",
				"could not read the endpoints of Service jobset-system/jobset-webhook-service for ",
				"Unable to connect to the server",
				"Check your connection to the cluster and your credentials",
			},
			notWant: []string{"failurePolicy", "Diagnostics"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			orc, mockExec, kc := newJobSetTestOrchestrator(t, &jobSetKubeState{
				crd:       kubePresent,
				service:   kubePresent,
				endpoints: tc.endpoints,
			}, map[string][]shell.CommandResult{
				jobSetSelectorCmd: {{ExitCode: 0, Stdout: `{"app.kubernetes.io/instance":"jobset","app.kubernetes.io/managed-by":"kustomize","app.kubernetes.io/name":"jobset","control-plane":"controller-manager"}`}},
				jobSetPodsCmd:     {{ExitCode: 0, Stdout: podsJSON}},
			})

			err := resolveJobSetOnlyForTest(orc)
			if err == nil {
				t.Fatal("checkAndInstallJobSetCRD() error = nil, want timeout error")
			}
			assertContainsAll(t, err.Error(), tc.want, tc.notWant)
			if got := kc.ListCounts["endpointslices"]; got != jobSetWebhookPollAttempts {
				t.Errorf("EndpointSlice reads = %d, want %d", got, jobSetWebhookPollAttempts)
			}
			wantDiagnosisReads := 0
			if tc.wantDiagnosis {
				wantDiagnosisReads = 1
			}
			if got := callsWithPrefix(mockExec, jobSetSelectorCmd); got != wantDiagnosisReads {
				t.Errorf("Service selector reads = %d, want %d", got, wantDiagnosisReads)
			}
			assertNoJobSetMutation(t, mockExec)
		})
	}
}

func TestWaitForJobSetWebhookEndpoints_StopsAtDeadline(t *testing.T) {
	orc, _, kc := newJobSetTestOrchestrator(t, &jobSetKubeState{
		endpoints: slices.Repeat([]kubeListResult{kubeNotReadyEP}, jobSetWebhookPollAttempts),
	}, map[string][]shell.CommandResult{
		jobSetSelectorCmd: {legacySelector},
		jobSetPodsCmd:     {noPods},
	})
	origTimeout := jobSetWebhookWaitTimeout
	t.Cleanup(func() { jobSetWebhookWaitTimeout = origTimeout })
	// The first pause already ends past the deadline, so no second read may start.
	jobSetWebhookWaitTimeout = time.Millisecond
	jobSetWebhookPollInterval = 50 * time.Millisecond

	err := orc.waitForJobSetWebhookEndpoints()
	if err == nil || !strings.Contains(err.Error(), "has no ready endpoint after ") {
		t.Fatalf("waitForJobSetWebhookEndpoints() error = %v, want a no-ready-endpoint timeout", err)
	}
	if got := kc.ListCounts["endpointslices"]; got != 1 {
		t.Errorf("EndpointSlice reads = %d, want 1", got)
	}
}

func TestCheckAndInstallJobSetCRD_MalformedEndpointsIsHardError(t *testing.T) {
	orc, mockExec, kc := newJobSetTestOrchestrator(t, &jobSetKubeState{
		crd:       kubePresent,
		service:   kubePresent,
		endpoints: []kubeListResult{kubeMalformedEP},
	}, nil)

	err := resolveJobSetOnlyForTest(orc)
	if err == nil || !strings.Contains(err.Error(), "failed to parse EndpointSlices") {
		t.Fatalf("checkAndInstallJobSetCRD() error = %v, want parse error", err)
	}
	if got := kc.ListCounts["endpointslices"]; got != 1 {
		t.Errorf("EndpointSlice reads = %d, want 1", got)
	}
	assertNoKubectlCalls(t, mockExec)
}

func TestCheckAndInstallJobSetCRD_PartialInstallNeverModifies(t *testing.T) {
	crdOnly := []string{
		"JobSet is only partly installed: CRD jobsets.jobset.x-k8s.io exists (or could not be read; see the warning above), but Service jobset-system/jobset-webhook-service was not found. gcluster made no changes.",
		"reject every JobSet create in the cluster",
		"ask your cluster administrator to install it",
		"wait a minute and re-run this command",
		"re-run gcluster deploy",
		jobSetPinnedKubectl + " apply --server-side --force-conflicts -f https://github.com/kubernetes-sigs/jobset/releases/download/<version>/manifests.yaml",
		jobSetPinnedKubectl + " -n jobset-system get deployments -o wide",
		"this gcluster installs " + DefaultJobSetVersion,
		jobSetPinnedKubectl + " get jobsets -A",
		jobSetPinnedKubectl + " delete crd jobsets.jobset.x-k8s.io",
		jobSetPinnedKubectl + " delete namespace jobset-system",
		"Never delete the CRD while JobSets exist",
		"requires JobSet in namespace jobset-system",
	}
	serviceOnly := []string{
		"JobSet is only partly installed: Service jobset-system/jobset-webhook-service exists (or could not be read; see the warning above), but CRD jobsets.jobset.x-k8s.io was not found. gcluster made no changes.",
		"No JobSet can exist without its CRD",
		jobSetPinnedKubectl + " delete namespace jobset-system",
		"ask your cluster administrator",
	}
	// A recovery file on disk may come from another cluster, and the CRD must never be restored from a different release.
	never := []string{".gcluster", "restore the CRD"}
	tests := []struct {
		name               string
		crd, service       kubeGetResult
		endpoints          []kubeListResult
		wantKubeReads      int
		wantAPIGroupProbes int
		want               []string
	}{
		{name: "CRD without webhook Service", crd: kubePresent, service: kubeAbsent, endpoints: []kubeListResult{kubeEmptyEP}, wantKubeReads: 3, want: crdOnly},
		{name: "unreadable CRD and missing Service", crd: kubeForbidden, service: kubeAbsent, wantKubeReads: 2, wantAPIGroupProbes: 1, want: crdOnly},
		{name: "webhook Service without CRD", crd: kubeAbsent, service: kubePresent, wantKubeReads: 2, want: serviceOnly},
		{name: "missing CRD and unreadable Service", crd: kubeAbsent, service: kubeForbidden, wantKubeReads: 2, wantAPIGroupProbes: 1, want: serviceOnly},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			orc, mockExec, kc := newJobSetTestOrchestrator(t, &jobSetKubeState{
				crd:       tc.crd,
				service:   tc.service,
				endpoints: tc.endpoints,
				apiGroups: map[string]bool{"jobset.x-k8s.io": true},
			}, nil)

			err := resolveJobSetOnlyForTest(orc)
			if err == nil {
				t.Fatal("checkAndInstallJobSetCRD() error = nil, want partial installation error")
			}
			assertContainsAll(t, err.Error(), tc.want, never)
			gotReads := kc.GetCounts["customresourcedefinitions"] + kc.GetCounts["services"] + kc.ListCounts["endpointslices"]
			if gotReads != tc.wantKubeReads {
				t.Errorf("KubeClient reads = %d, want %d (gets=%v lists=%v)", gotReads, tc.wantKubeReads, kc.GetCounts, kc.ListCounts)
			}
			if got := len(kc.APIGroupCalls); got != tc.wantAPIGroupProbes {
				t.Errorf("API group probes = %d, want %d; calls: %v", got, tc.wantAPIGroupProbes, kc.APIGroupCalls)
			}
			assertNoKubectlCalls(t, mockExec)
		})
	}
}

func TestCheckAndInstallJobSetCRD_ReadErrorsNeverModify(t *testing.T) {
	tests := []struct {
		name    string
		state   jobSetKubeState
		wantErr string
	}{
		{
			name:    "CRD read fails",
			state:   jobSetKubeState{crd: kubeUnreachable},
			wantErr: "failed to check for the JobSet CRD",
		},
		{
			name:    "Service read fails when CRD is absent",
			state:   jobSetKubeState{crd: kubeAbsent, service: kubeUnreachable},
			wantErr: "failed to check for the JobSet webhook Service",
		},
		{
			name:    "Service read fails when CRD exists and endpoints are not ready",
			state:   jobSetKubeState{crd: kubePresent, endpoints: []kubeListResult{kubeEmptyEP}, service: kubeUnreachable},
			wantErr: "failed to check for the JobSet webhook Service",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			state := tc.state
			orc, mockExec, _ := newJobSetTestOrchestrator(t, &state, nil)

			err := resolveJobSetOnlyForTest(orc)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || !strings.Contains(err.Error(), "Unable to connect to the server") {
				t.Fatalf("checkAndInstallJobSetCRD() error = %v, want %q with the API error", err, tc.wantErr)
			}
			assertNoKubectlCalls(t, mockExec)
		})
	}
}

func freshJobSetKubeState() *jobSetKubeState {
	return &jobSetKubeState{
		crd:       kubeAbsent,
		service:   kubeAbsent,
		endpoints: []kubeListResult{kubeReadyEP},
	}
}

func freshJobSetResponses() map[string][]shell.CommandResult {
	return map[string][]shell.CommandResult{
		jobSetApplyCmd:   {commandOK},
		jobSetRolloutCmd: {commandOK},
	}
}

func TestCheckAndInstallJobSetCRD_FreshClusterInstalls(t *testing.T) {
	orc, mockExec, kc := newJobSetTestOrchestrator(t, freshJobSetKubeState(), freshJobSetResponses())
	serveJobSetManifest(orc, http.StatusOK, testJobSetManifest)

	if err := resolveJobSetOnlyForTest(orc); err != nil {
		t.Fatalf("checkAndInstallJobSetCRD() error = %v, want nil", err)
	}
	// Every checked resource is cluster-scoped (Namespace: ""), so a namespaced RoleBinding must not count.
	wantChecks := []k8stest.AccessCheck{
		{Verb: "create", Group: "", Resource: "namespaces", Namespace: ""},
		{Verb: "create", Group: "apiextensions.k8s.io", Resource: "customresourcedefinitions", Namespace: ""},
		{Verb: "create", Group: "rbac.authorization.k8s.io", Resource: "clusterroles", Namespace: ""},
		{Verb: "create", Group: "rbac.authorization.k8s.io", Resource: "clusterrolebindings", Namespace: ""},
		{Verb: "create", Group: "admissionregistration.k8s.io", Resource: "mutatingwebhookconfigurations", Namespace: ""},
		{Verb: "create", Group: "admissionregistration.k8s.io", Resource: "validatingwebhookconfigurations", Namespace: ""},
	}
	if !slices.Equal(kc.AccessChecks, wantChecks) {
		t.Errorf("permission checks = %+v, want %+v", kc.AccessChecks, wantChecks)
	}
	if got := commandsWithPrefix(mockExec, "kubectl auth can-i"); len(got) != 0 {
		t.Errorf("expected 0 kubectl auth can-i calls, got %q", got)
	}
	manifest := generatedJobSetManifest()
	if got, want := commandsWithPrefix(mockExec, jobSetApplyCmd), []string{"kubectl apply -f " + manifest}; !slices.Equal(got, want) {
		t.Errorf("kubectl apply calls = %q, want %q", got, want)
	}
	if _, err := os.Stat(manifest); err != nil {
		t.Errorf("generated JobSet manifest not written: %v", err)
	}
	assertEveryKubectlCallPinned(t, mockExec, jobSetTestKubeContext)
}

func TestCheckAndInstallJobSetCRD_FreshClusterWithoutPermissions(t *testing.T) {
	orc, mockExec, kc := newJobSetTestOrchestrator(t, freshJobSetKubeState(), nil)
	kc.CheckAccessFunc = func(_ context.Context, _, group, resource, _ string) (bool, error) {
		if (group == "apiextensions.k8s.io" && resource == "customresourcedefinitions") ||
			(group == "rbac.authorization.k8s.io" && resource == "clusterrolebindings") {
			return false, nil
		}
		return true, nil
	}

	err := resolveJobSetOnlyForTest(orc)
	if err == nil {
		t.Fatal("checkAndInstallJobSetCRD() error = nil, want missing permissions error")
	}
	assertContainsAll(t, err.Error(), []string{
		"JobSet is not installed, and your account cannot install it",
		"'create customresourcedefinitions.apiextensions.k8s.io'",
		"'create clusterrolebindings.rbac.authorization.k8s.io'",
		"gcluster made no changes",
		"jobset.install: true",
	}, []string{"apply -f"})
	assertNoKubectlCalls(t, mockExec)
}

func TestCheckAndInstallJobSetCRD_FreshInstallFailureHints(t *testing.T) {
	const waitHint = "Later runs of gcluster will wait for the JobSet controller and will not apply the manifests again"
	tests := []struct {
		name          string
		setup         func(t *testing.T, orc *Client, state *jobSetKubeState, responses map[string][]shell.CommandResult)
		wantErr       string
		wantApplyHint bool
		wantWaitHint  bool
	}{
		{
			name: "manifest download fails",
			setup: func(t *testing.T, orc *Client, _ *jobSetKubeState, _ map[string][]shell.CommandResult) {
				serveJobSetManifest(orc, http.StatusInternalServerError, "")
			},
			wantErr: "received status code 500",
		},
		{
			name: "manifest is not valid YAML",
			setup: func(t *testing.T, orc *Client, _ *jobSetKubeState, _ map[string][]shell.CommandResult) {
				serveJobSetManifest(orc, http.StatusOK, "kind: [unclosed")
			},
			wantErr: "failed to decode YAML document",
		},
		{
			name: "home directory is unknown",
			setup: func(t *testing.T, orc *Client, _ *jobSetKubeState, _ map[string][]shell.CommandResult) {
				t.Setenv("HOME", "")
				t.Setenv("USERPROFILE", "")
			},
			wantErr: "failed to get user home directory",
		},
		{
			name: "generated manifests directory cannot be created",
			setup: func(t *testing.T, orc *Client, _ *jobSetKubeState, _ map[string][]shell.CommandResult) {
				homeFile := filepath.Join(t.TempDir(), "home-is-a-file")
				if err := os.WriteFile(homeFile, nil, 0644); err != nil {
					t.Fatal(err)
				}
				t.Setenv("HOME", homeFile)
				t.Setenv("USERPROFILE", homeFile)
			},
			wantErr: "failed to create directory for generated manifests",
		},
		{
			name: "generated manifest cannot be written",
			setup: func(t *testing.T, orc *Client, _ *jobSetKubeState, _ map[string][]shell.CommandResult) {
				if err := os.MkdirAll(generatedJobSetManifest(), 0755); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: "failed to write manifests",
		},
		{
			name: "kubectl apply fails",
			setup: func(t *testing.T, orc *Client, _ *jobSetKubeState, responses map[string][]shell.CommandResult) {
				responses[jobSetApplyCmd] = []shell.CommandResult{{ExitCode: 1, Stderr: "admission webhook denied the request"}}
			},
			wantErr:       "admission webhook denied the request",
			wantApplyHint: true,
		},
		{
			name: "controller rollout fails",
			setup: func(t *testing.T, orc *Client, _ *jobSetKubeState, responses map[string][]shell.CommandResult) {
				responses[jobSetRolloutCmd] = []shell.CommandResult{{ExitCode: 1, Stderr: "deadline exceeded"}}
				responses[jobSetSelectorCmd] = []shell.CommandResult{legacySelector}
				responses[jobSetPodsCmd] = []shell.CommandResult{noPods}
			},
			wantErr:      "the JobSet controller did not become ready: deadline exceeded\nDiagnostics: Service jobset-system/jobset-webhook-service selects control-plane=controller-manager",
			wantWaitHint: true,
		},
		{
			name: "webhook never becomes ready",
			setup: func(t *testing.T, orc *Client, state *jobSetKubeState, responses map[string][]shell.CommandResult) {
				state.endpoints = slices.Repeat([]kubeListResult{kubeNotReadyEP}, jobSetWebhookPollAttempts)
				responses[jobSetSelectorCmd] = []shell.CommandResult{legacySelector}
				responses[jobSetPodsCmd] = []shell.CommandResult{noPods}
			},
			wantErr:      "has no ready endpoint after ",
			wantWaitHint: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			state := freshJobSetKubeState()
			responses := freshJobSetResponses()
			orc, mockExec, _ := newJobSetTestOrchestrator(t, state, responses)
			serveJobSetManifest(orc, http.StatusOK, testJobSetManifest)
			tc.setup(t, orc, state, responses)

			err := resolveJobSetOnlyForTest(orc)
			if err == nil {
				t.Fatal("checkAndInstallJobSetCRD() error = nil, want installation error")
			}
			assertContainsAll(t, err.Error(), []string{"failed to install JobSet: ", tc.wantErr}, nil)
			applyHint := "JobSet may now be partly installed, and later runs of gcluster will not modify it. To finish the installation, run:\n  " +
				jobSetPinnedKubectl + " apply -f " + generatedJobSetManifest()
			if got := strings.Contains(err.Error(), applyHint); got != tc.wantApplyHint {
				t.Errorf("apply hint present = %v, want %v; err:\n%v", got, tc.wantApplyHint, err)
			}
			if got := strings.Contains(err.Error(), waitHint); got != tc.wantWaitHint {
				t.Errorf("wait hint present = %v, want %v; err:\n%v", got, tc.wantWaitHint, err)
			}
			wantApplies := 0
			if tc.wantApplyHint || tc.wantWaitHint {
				wantApplies = 1
			}
			if got := callsWithPrefix(mockExec, jobSetApplyCmd); got != wantApplies {
				t.Errorf("kubectl apply calls = %d, want %d", got, wantApplies)
			}
		})
	}
}

func TestJobSetManifestFile(t *testing.T) {
	tests := []struct{ kubeContext, want string }{
		{kubeContext: "", want: "jobset.yaml"},
		{kubeContext: "gke_my-project_us-central1_my-cluster", want: "jobset-gke_my-project_us-central1_my-cluster.yaml"},
		{kubeContext: "arn:aws:eks:us-east-1:123:cluster/a b", want: "jobset-arn_aws_eks_us-east-1_123_cluster_a_b.yaml"},
		{kubeContext: `..\..\x`, want: "jobset-.._.._x.yaml"},
	}
	for _, tc := range tests {
		if got := scopedManifestFile("jobset", tc.kubeContext); got != tc.want {
			t.Errorf("scopedManifestFile(\"jobset\", %q) = %q, want %q", tc.kubeContext, got, tc.want)
		}
	}
}

func TestWriteGeneratedManifest(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	path, err := writeGeneratedManifest([]byte("kind: ConfigMap\n"), "jobset-ctx.yaml")
	if err != nil {
		t.Fatalf("writeGeneratedManifest() error = %v", err)
	}
	if want := filepath.Join(home, ".gcluster", "generated", "jobset-ctx.yaml"); path != want {
		t.Errorf("writeGeneratedManifest() path = %q, want %q", path, want)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "kind: ConfigMap\n" {
		t.Errorf("written manifest = %q, %v; want %q", got, err, "kind: ConfigMap\n")
	}
}

func TestServiceEndpointsReady(t *testing.T) {
	tests := []struct {
		name           string
		items          []unstructured.Unstructured
		listErr        error
		wantReady      bool
		wantForbidden  bool
		wantUnreadable bool
		wantOtherErr   bool
	}{
		{
			name: "ready endpoint",
			items: []unstructured.Unstructured{{Object: map[string]any{
				"endpoints": []any{map[string]any{"addresses": []any{"10.0.0.1"}, "conditions": map[string]any{"ready": true}}},
			}}},
			wantReady: true,
		},
		{
			name: "endpoint without a ready condition counts as ready",
			items: []unstructured.Unstructured{{Object: map[string]any{
				"endpoints": []any{map[string]any{"addresses": []any{"10.0.0.1"}, "conditions": map[string]any{}}},
			}}},
			wantReady: true,
		},
		{
			name: "endpoint with explicit null ready condition counts as ready",
			items: []unstructured.Unstructured{{Object: map[string]any{
				"endpoints": []any{map[string]any{"addresses": []any{"10.0.0.1"}, "conditions": map[string]any{"ready": nil}}},
			}}},
			wantReady: true,
		},
		{
			name: "ready endpoint without addresses",
			items: []unstructured.Unstructured{{Object: map[string]any{
				"endpoints": []any{map[string]any{"conditions": map[string]any{"ready": true}}},
			}}},
		},
		{
			name: "no ready endpoint",
			items: []unstructured.Unstructured{{Object: map[string]any{
				"endpoints": []any{map[string]any{"addresses": []any{"10.0.0.1"}, "conditions": map[string]any{"ready": false}}},
			}}},
		},
		{
			name:          "forbidden counts as ready",
			listErr:       apierrors.NewForbidden(EndpointSliceGVR.GroupResource(), "kueue-webhook-service", errors.New("denied")),
			wantReady:     true,
			wantForbidden: true,
		},
		{
			name:           "failed read is retryable",
			listErr:        errors.New("Unable to connect to the server"),
			wantUnreadable: true,
		},
		{
			name: "malformed response is a hard error",
			items: []unstructured.Unstructured{{Object: map[string]any{
				"endpoints": "not-an-array",
			}}},
			wantOtherErr: true,
		},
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

			ready, forbidden, err := orc.checkServiceEndpointsReady("kueue-system", "kueue-webhook-service")
			if kc.ListNamespaces["endpointslices"] != "kueue-system" {
				t.Errorf("list namespace = %q, want kueue-system", kc.ListNamespaces["endpointslices"])
			}
			if want := "kubernetes.io/service-name=kueue-webhook-service"; kc.ListLabelSelectors["endpointslices"] != want {
				t.Errorf("list selector = %q, want %q", kc.ListLabelSelectors["endpointslices"], want)
			}
			if ready != tc.wantReady || forbidden != tc.wantForbidden {
				t.Errorf("(ready, forbidden) = (%v, %v), want (%v, %v)", ready, forbidden, tc.wantReady, tc.wantForbidden)
			}
			if got := errors.Is(err, errEndpointsUnreadable); got != tc.wantUnreadable {
				t.Errorf("errors.Is(err, errEndpointsUnreadable) = %v, want %v (err: %v)", got, tc.wantUnreadable, err)
			}
			if got := err != nil && !errors.Is(err, errEndpointsUnreadable); got != tc.wantOtherErr {
				t.Errorf("hard error = %v, want %v (err: %v)", got, tc.wantOtherErr, err)
			}
		})
	}
}

func TestDescribeJobSetPods(t *testing.T) {
	selector := map[string]string{"control-plane": "controller-manager"}
	pod := func(name string, podLabels map[string]string, phase corev1.PodPhase, ready bool) corev1.Pod {
		readyStatus := corev1.ConditionFalse
		if ready {
			readyStatus = corev1.ConditionTrue
		}
		return corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Labels: podLabels},
			Status:     corev1.PodStatus{Phase: phase, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: readyStatus}}},
		}
	}
	crashLooping := pod("ctrl-1", selector, corev1.PodRunning, false)
	crashLooping.Status.ContainerStatuses = []corev1.ContainerStatus{
		{Name: "kube-rbac-proxy", Image: "gcr.io/kubebuilder/kube-rbac-proxy:v0.13.1", Ready: true},
		{
			Name:  "manager",
			Image: "registry.io/jobset/jobset:v0.10.1",
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff", Message: "back-off 5m0s restarting failed container"}},
		},
	}
	pullFailing := pod("ctrl-2", selector, corev1.PodPending, false)
	pullFailing.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name:  "kube-rbac-proxy",
		Image: "gcr.io/kubebuilder/kube-rbac-proxy:v0.13.1",
		State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}},
	}}
	initFailing := pod("ctrl-init", selector, corev1.PodPending, false)
	initFailing.Status.InitContainerStatuses = []corev1.ContainerStatus{{
		Name:  "cert-init",
		Image: "registry.io/jobset/cert-init:v0.10.1",
		State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: "Back-off pulling image"}},
	}}
	unschedulable := pod("ctrl-3", selector, corev1.PodPending, false)
	unschedulable.Status.Conditions = append(unschedulable.Status.Conditions, corev1.PodCondition{
		Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: "Unschedulable", Message: "0/3 nodes are available: 3 node(s) had untolerated taint {dedicated: gpu}.",
	})
	tests := []struct {
		name          string
		pods          []corev1.Pod
		want, notWant []string
	}{
		{
			name:    "matching ready pod",
			pods:    []corev1.Pod{pod("ctrl-1", map[string]string{"control-plane": "controller-manager", "extra": "x"}, corev1.PodRunning, true)},
			want:    []string{"1 of 1 pods in jobset-system match", "ctrl-1: phase=Running, ready=true, matches selector=true"},
			notWant: []string{"No pod matches"},
		},
		{
			name: "crash-looping container is named first",
			pods: []corev1.Pod{crashLooping},
			want: []string{"ctrl-1: CrashLoopBackOff (container manager, image registry.io/jobset/jobset:v0.10.1: back-off 5m0s restarting failed container); phase=Running, ready=false"},
		},
		{
			name: "image pull failure without a message",
			pods: []corev1.Pod{pullFailing},
			want: []string{"ctrl-2: ImagePullBackOff (container kube-rbac-proxy, image gcr.io/kubebuilder/kube-rbac-proxy:v0.13.1); phase=Pending"},
		},
		{
			name: "waiting init container is named",
			pods: []corev1.Pod{initFailing},
			want: []string{"ctrl-init: ImagePullBackOff (init container cert-init, image registry.io/jobset/cert-init:v0.10.1: Back-off pulling image); phase=Pending"},
		},
		{
			name: "unschedulable pod says why",
			pods: []corev1.Pod{unschedulable},
			want: []string{"ctrl-3: Unschedulable (0/3 nodes are available: 3 node(s) had untolerated taint {dedicated: gpu}.); phase=Pending"},
		},
		{
			name: "selector matches no pod",
			pods: []corev1.Pod{pod("ctrl-1", map[string]string{"app.kubernetes.io/name": "jobset"}, corev1.PodRunning, true)},
			want: []string{"0 of 1 pods", "labels=app.kubernetes.io/name=jobset", "No pod matches the Service selector", "the controller Deployment's selector"},
		},
		{
			name: "no pods",
			want: []string{"0 of 0 pods", "No pods are running in namespace jobset-system"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assertContainsAll(t, describeJobSetPods(selector, tc.pods), tc.want, tc.notWant)
		})
	}
}

func TestDiagnoseJobSetWebhook(t *testing.T) {
	nextSteps := "To investigate, run:\n  " + jobSetPinnedKubectl + ` -n jobset-system get "deployments,services,pods" -o wide --show-labels` + "\n  " +
		jobSetPinnedKubectl + " -n jobset-system describe pods"
	tests := []struct {
		name          string
		responses     map[string][]shell.CommandResult
		want, notWant []string
	}{
		{
			name:      "Service without selector",
			responses: map[string][]shell.CommandResult{jobSetSelectorCmd: {{ExitCode: 0}}},
			want:      []string{"Service jobset-system/jobset-webhook-service has no selector"},
		},
		{
			name:      "selector unreadable",
			responses: map[string][]shell.CommandResult{jobSetSelectorCmd: {readForbidden}},
			want:      []string{"(diagnostics unavailable: "},
			notWant:   []string{"To investigate"},
		},
		{
			name:      "pods unreadable",
			responses: map[string][]shell.CommandResult{jobSetSelectorCmd: {legacySelector}, jobSetPodsCmd: {readForbidden}},
			want:      []string{"(diagnostics unavailable: "},
			notWant:   []string{"To investigate"},
		},
		{
			name:      "pods listed, with the commands to investigate",
			responses: map[string][]shell.CommandResult{jobSetSelectorCmd: {legacySelector}, jobSetPodsCmd: {noPods}},
			want:      []string{"No pods are running in namespace jobset-system", nextSteps},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			orc, mockExec, _ := newJobSetTestOrchestrator(t, nil, tc.responses)
			assertContainsAll(t, orc.diagnoseJobSetWebhook(), tc.want, tc.notWant)
			assertNoJobSetMutation(t, mockExec)
			assertEveryKubectlCallPinned(t, mockExec, jobSetTestKubeContext)
		})
	}
}

// recordingKubeClient wraps MockKubeClient with per-object GetResource errors and records every object read.
type recordingKubeClient struct {
	k8stest.MockKubeClient
	readsMu sync.Mutex
	getErrs map[string]error // keyed like reads
	reads   []string         // "<resource>.<group>/<version> <namespace>/<name>"
}

func (c *recordingKubeClient) GetResource(gvr schema.GroupVersionResource, namespace, name string) (*unstructured.Unstructured, error) {
	key := fmt.Sprintf("%s/%s %s/%s", gvr.GroupResource(), gvr.Version, namespace, name)
	c.readsMu.Lock()
	c.reads = append(c.reads, key)
	err := c.getErrs[key]
	c.readsMu.Unlock()
	if err != nil {
		return nil, err
	}
	return c.MockKubeClient.GetResource(gvr, namespace, name)
}

const (
	liveDeploymentRead     = "deployments.apps/v1 jobset-system/jobset-controller-manager"
	liveHelmDeploymentRead = "deployments.apps/v1 jobset-system/jobset-controller"
	liveWebhookServiceRead = "services/v1 jobset-system/jobset-webhook-service"
	liveMetricsServiceRead = "services/v1 jobset-system/jobset-controller-manager-metrics-service"
)

func liveJobSetUnstructured(kind, name string) unstructured.Unstructured {
	return unstructured.Unstructured{Object: map[string]interface{}{
		"kind":     kind,
		"metadata": map[string]interface{}{"name": name, "namespace": "jobset-system"},
	}}
}

func TestCheckNoLiveJobSetObjects(t *testing.T) {
	t.Run("all absent", func(t *testing.T) {
		kube := &recordingKubeClient{}
		orc := newTestClient(func(o *Client) {
			o.KubeClient = kube
			o.KubeContext = jobSetTestKubeContext
		})
		if err := orc.checkNoLiveJobSetObjects(); err != nil {
			t.Fatalf("checkNoLiveJobSetObjects() error = %v, want nil", err)
		}
		want := []string{liveDeploymentRead, liveHelmDeploymentRead, liveWebhookServiceRead, liveMetricsServiceRead}
		if !slices.Equal(kube.reads, want) {
			t.Errorf("reads = %v, want %v", kube.reads, want)
		}
	})

	for _, existing := range []struct {
		resource, kind, name string
	}{
		{"deployments", "Deployment", "jobset-controller-manager"},
		{"deployments", "Deployment", "jobset-controller"},
		{"services", "Service", "jobset-webhook-service"},
		{"services", "Service", "jobset-controller-manager-metrics-service"},
	} {
		t.Run("existing "+existing.kind+" "+existing.name, func(t *testing.T) {
			kube := &recordingKubeClient{MockKubeClient: k8stest.MockKubeClient{Objects: map[string][]unstructured.Unstructured{
				existing.resource: {liveJobSetUnstructured(existing.kind, existing.name)},
			}}}
			orc := newTestClient(func(o *Client) {
				o.KubeClient = kube
				o.KubeContext = jobSetTestKubeContext
			})
			err := orc.checkNoLiveJobSetObjects()
			if err == nil {
				t.Fatal("checkNoLiveJobSetObjects() error = nil, want existing-object error")
			}
			assertContainsAll(t, err.Error(), []string{
				existing.kind + " jobset-system/" + existing.name + " already exists",
				"gcluster made no changes",
				jobSetPinnedKubectl + " delete namespace jobset-system",
			}, nil)
		})
	}

	readErrs := map[string]error{
		"forbidden": apierrors.NewForbidden(schema.GroupResource{Resource: "services"}, "jobset", errors.New("RBAC: access denied")),
		"timeout":   apierrors.NewServerTimeout(schema.GroupResource{Resource: "services"}, "get", 1),
		"transport": errors.New("dial tcp 10.0.0.1:443: connect: connection refused"),
	}
	for _, read := range []string{liveDeploymentRead, liveHelmDeploymentRead, liveWebhookServiceRead, liveMetricsServiceRead} {
		for errName, readErr := range readErrs {
			t.Run(read+" "+errName, func(t *testing.T) {
				kube := &recordingKubeClient{getErrs: map[string]error{read: readErr}}
				orc := newTestClient(func(o *Client) {
					o.KubeClient = kube
					o.KubeContext = jobSetTestKubeContext
				})
				err := orc.checkNoLiveJobSetObjects()
				if !errors.Is(err, readErr) {
					t.Fatalf("checkNoLiveJobSetObjects() error = %v, want it to wrap %v", err, readErr)
				}
				name := read[strings.LastIndex(read, "/")+1:]
				assertContainsAll(t, err.Error(), []string{name, "gcluster made no changes"}, nil)
			})
		}
	}

	t.Run("client init failure fails closed", func(t *testing.T) {
		orc := newTestClient(func(o *Client) {
			o.KubeContext = jobSetTestKubeContext
			o.KubeconfigLoader = k8stest.StaticLoader(clientcmdapi.NewConfig())
		})
		err := orc.checkNoLiveJobSetObjects()
		if err == nil || !strings.Contains(err.Error(), "failed to get kubeconfig") {
			t.Fatalf("checkNoLiveJobSetObjects() error = %v, want kubeconfig client init error", err)
		}
	})
}

func TestCheckAndInstallJobSetCRD_AbortsWhenNamespaceHasJobSetObjects(t *testing.T) {
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "deployments"}, "jobset-controller-manager", errors.New("RBAC: access denied"))
	tests := []struct {
		name       string
		newKube    func() KubeClient
		wantPrefix string
		wantErr    string
	}{
		{
			name: "leftover Kustomize Deployment",
			newKube: func() KubeClient {
				return &k8stest.MockKubeClient{Objects: map[string][]unstructured.Unstructured{
					"deployments": {liveJobSetUnstructured("Deployment", "jobset-controller-manager")},
				}}
			},
			wantErr: "Deployment jobset-system/jobset-controller-manager already exists",
		},
		{
			name: "leftover Helm Deployment",
			newKube: func() KubeClient {
				return &k8stest.MockKubeClient{Objects: map[string][]unstructured.Unstructured{
					"deployments": {liveJobSetUnstructured("Deployment", "jobset-controller")},
				}}
			},
			wantErr: "Deployment jobset-system/jobset-controller already exists",
		},
		{
			name: "webhook Service created concurrently",
			newKube: func() KubeClient {
				svcReads := 0
				return &k8stest.MockKubeClient{
					GetFunc: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
						if gvr == ServiceGVR && ns == jobSetNamespace && name == jobSetWebhookServiceName {
							svcReads++
							if svcReads > 1 {
								obj := liveJobSetUnstructured("Service", jobSetWebhookServiceName)
								return &obj, nil
							}
						}
						return nil, apierrors.NewNotFound(gvr.GroupResource(), name)
					},
				}
			},
			wantErr: "Service jobset-system/jobset-webhook-service already exists",
		},
		{
			name: "leftover metrics Service",
			newKube: func() KubeClient {
				return &k8stest.MockKubeClient{Objects: map[string][]unstructured.Unstructured{
					"services": {liveJobSetUnstructured("Service", "jobset-controller-manager-metrics-service")},
				}}
			},
			wantErr: "Service jobset-system/jobset-controller-manager-metrics-service already exists",
		},
		{
			name: "Deployment read forbidden",
			newKube: func() KubeClient {
				return &recordingKubeClient{getErrs: map[string]error{liveDeploymentRead: forbidden}}
			},
			wantErr: "failed to check whether JobSet Deployment jobset-system/jobset-controller-manager already exists",
		},
		{
			name: "metrics Service read fails",
			newKube: func() KubeClient {
				return &recordingKubeClient{getErrs: map[string]error{liveMetricsServiceRead: errors.New("connection reset by peer")}}
			},
			wantErr: "failed to check whether JobSet Service jobset-system/jobset-controller-manager-metrics-service already exists",
		},
		{
			name:       "Kubernetes client cannot be created",
			newKube:    func() KubeClient { return nil },
			wantPrefix: "failed to check for the JobSet CRD: ",
			wantErr:    "kubeconfig",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			orc, mockExec, _ := newJobSetTestOrchestrator(t, freshJobSetKubeState(), nil)
			orc.KubeClient = tc.newKube()

			err := resolveJobSetOnlyForTest(orc)
			if err == nil {
				t.Fatal("checkAndInstallJobSetCRD() error = nil, want an error")
			}
			prefix := cmp.Or(tc.wantPrefix, "failed to install JobSet: ")
			assertContainsAll(t, err.Error(), []string{prefix, tc.wantErr}, []string{"apply -f"})
			assertNoKubectlCalls(t, mockExec)
			if _, statErr := os.Stat(generatedJobSetManifest()); !os.IsNotExist(statErr) {
				t.Errorf("os.Stat(%s) error = %v, want the manifest not to be written", generatedJobSetManifest(), statErr)
			}
		})
	}
}

func TestClassifyBothAddons_DisabledEnvAndClientErrors(t *testing.T) {
	bothOff := newTestClient(func(o *Client) {
		o.Connectivity = &ConnectivityChecker{
			Getenv: func(k string) string {
				if k == DisableJobSetEnvVar || k == DisableKueueEnvVar {
					return "1"
				}
				return ""
			},
		}
	})
	js, kueue, err := bothOff.classifyBothAddons(AddonPolicy{UpgradeOutdatedKueue: true})
	if err != nil || js.state != addonStateDisabled || kueue.state != addonStateDisabled {
		t.Fatalf("classifyBothAddons(both disabled, nil client) = (%+v, %+v, %v), want both Disabled and nil err", js, kueue, err)
	}

	jsOff := newTestClient(func(o *Client) {
		o.Connectivity = &ConnectivityChecker{
			Getenv: func(k string) string {
				if k == DisableJobSetEnvVar {
					return "1"
				}
				return ""
			},
		}
	})
	if _, _, err := jsOff.classifyBothAddons(AddonPolicy{UpgradeOutdatedKueue: true}); err == nil || !strings.Contains(err.Error(), "failed to verify Kueue CRD status") {
		t.Fatalf("classifyBothAddons(jsDisabled, no client) err = %v, want Kueue CRD status error", err)
	}
}

func TestClassifyBothAddons_Dual403DeterministicOrder(t *testing.T) {
	mockExec := k8stest.NewMockExecutor(nil)
	kc := &k8stest.MockKubeClient{
		GetErrs: map[string]error{
			"customresourcedefinitions": apierrors.NewForbidden(CRDGVR.GroupResource(), "crd", errors.New("denied")),
			"services":                  apierrors.NewForbidden(ServiceGVR.GroupResource(), "svc", errors.New("denied")),
			"deployments":               apierrors.NewForbidden(DeploymentGVR.GroupResource(), "dep", errors.New("denied")),
		},
		APIGroups: map[string]bool{
			"jobset.x-k8s.io": true,
			"kueue.x-k8s.io":  true,
		},
	}
	orc := newTestClient(func(o *Client) {
		o.Executor = mockExec
		o.KubeClient = kc
		o.KubeContext = "ctx-shared"
	})
	snap, restore := logging.CaptureForTesting(t)
	defer restore()

	js, kueue, err := orc.classifyBothAddons(AddonPolicy{UpgradeOutdatedKueue: true})
	if err != nil {
		t.Fatalf("classifyBothAddons(dual 403) err = %v", err)
	}
	if js.state != addonStateInstalled || kueue.state != addonStateInstalled || !kueue.depForbidden {
		t.Fatalf("states = (js=%v, kueue=%v, depForbidden=%v), want Installed/Installed/true", js.state, kueue.state, kueue.depForbidden)
	}
	wantGroups := []string{"jobset.x-k8s.io", "kueue.x-k8s.io"}
	if !slices.Equal(kc.APIGroupCalls, wantGroups) {
		t.Errorf("/apis discovery order = %v, want %v", kc.APIGroupCalls, wantGroups)
	}
	if len(mockExec.Calls) != 0 {
		t.Errorf("expected 0 kubectl calls, got %v", mockExec.Calls)
	}
	_, errLogs := snap()
	jsIdx := strings.Index(errLogs, jobSetCRDName)
	kueueIdx := strings.Index(errLogs, "Kueue CRD (403 Forbidden)")
	if jsIdx < 0 || kueueIdx < 0 || jsIdx > kueueIdx {
		t.Errorf("expected deterministic JobSet-before-Kueue 403 warnings, got:\n%s", errLogs)
	}
}

func TestClassifyBothAddons_ErrorSuppressionAndRawErrors(t *testing.T) {
	jsErr := errors.New("apiserver reset")
	kc := &k8stest.MockKubeClient{
		GetErrs: map[string]error{
			"customresourcedefinitions/" + jobSetCRDName: jsErr,
		},
		Objects: map[string][]unstructured.Unstructured{
			"customresourcedefinitions": {testCRDObject(KueueCRDName)},
			"deployments":               {testKueueDeploymentObject(DefaultKueueVersion, 1, 1)},
		},
	}
	orc := newTestClient(func(o *Client) {
		o.Executor = k8stest.NewMockExecutor(nil)
		o.KubeClient = kc
	})
	snap, restore := logging.CaptureForTesting(t)
	defer restore()

	_, _, err := orc.classifyBothAddons(AddonPolicy{UpgradeOutdatedKueue: true})
	if !errors.Is(err, jsErr) {
		t.Fatalf("classifyBothAddons() err = %v, want wrapped %v", err, jsErr)
	}
	infoOut, _ := snap()
	if strings.Contains(infoOut, "Kueue CRD found") || strings.Contains(infoOut, "Kueue deployment found") {
		t.Errorf("Kueue probe logs leaked on JobSet error:\n%s", infoOut)
	}

	crdBoom := errors.New("crd timeout")
	depBoom := errors.New("dep timeout")
	if _, err := orc.classifyKueueRaw(&k8stest.MockKubeClient{GetErrs: map[string]error{"customresourcedefinitions": crdBoom}}); !errors.Is(err, crdBoom) {
		t.Fatalf("classifyKueueRaw(crdErr) = %v, want wrapped %v", err, crdBoom)
	}
	if _, err := orc.classifyKueueRaw(&k8stest.MockKubeClient{GetErrs: map[string]error{"deployments": depBoom}}); !errors.Is(err, depBoom) {
		t.Fatalf("classifyKueueRaw(depErr) = %v, want wrapped %v", err, depBoom)
	}
}

func assertAutoOfflineAirGapError(t *testing.T, label string, err error) {
	t.Helper()
	if err == nil || strings.Contains(err.Error(), shell.AirGappedEnvVar) || !strings.Contains(err.Error(), "air-gapped or offline environment") {
		t.Errorf("%s = %v, want offline phrasing without %s", label, err, shell.AirGappedEnvVar)
	}
}

func TestConnectivityChecker_GenericLazyProbeCachesOfflineState(t *testing.T) {
	t.Cleanup(func() { shell.SetDefaultAirGapped(false) })

	t.Run("tpu_slice_uses_generic_cached_probe_when_unset", func(t *testing.T) {
		shell.SetDefaultAirGapped(false)
		probes := 0
		orc := newTestClient(func(o *Client) {
			o.Inventory = &Inventory{LabelScheme: SchemeTPUSlice}
			o.Connectivity = &ConnectivityChecker{
				Getenv: func(string) string { return "" },
				Probe:  func(context.Context) bool { probes++; return true },
			}
		})
		first := orc.IsConnected()
		second := orc.IsConnected()
		if !first || !second || probes != 1 {
			t.Fatalf("SchemeTPUSlice must use generic cached probe; got probes=%d", probes)
		}
		if shell.IsKnownAirGapped() {
			t.Fatalf("online probe must not enable default air-gapped state")
		}
	})

	t.Run("offline_probe_caches_session_offline_without_mutating_global_airgap", func(t *testing.T) {
		shell.SetDefaultAirGapped(false)
		probes := 0
		orc := newTestClient(func(o *Client) {
			o.Inventory = &Inventory{LabelScheme: SchemeGeneric}
			o.Connectivity = &ConnectivityChecker{
				Getenv: func(string) string { return "" },
				Probe:  func(context.Context) bool { probes++; return false },
			}
		})
		first := orc.IsConnected()
		second := orc.IsConnected()
		if first || second || probes != 1 {
			t.Fatalf("expected offline probe once and cached; got probes=%d", probes)
		}
		if shell.IsKnownAirGapped() || orc.IsAirGapped() {
			t.Fatalf("offline probe must not mutate global shell.defaultAirGap or isAirGapped()")
		}
		if !orc.isOfflineForAddons() {
			t.Fatalf("expected session offline flag after failed GitHub probe")
		}
		_, dlErr := orc.downloadManifests("https://example.com/m.yaml")
		assertAutoOfflineAirGapError(t, "downloadManifests", dlErr)
		assertAutoOfflineAirGapError(t, "installJobSetOnFreshCluster", orc.InstallJobSet())
		assertAutoOfflineAirGapError(t, "installKueueOnFreshCluster", orc.InstallKueue("v0.15.2"))
	})
}

func TestConnectivityChecker_ExplicitAirGapEnvOverridesDefault(t *testing.T) {
	t.Cleanup(func() { shell.SetDefaultAirGapped(false) })
	shell.SetDefaultAirGapped(true)

	trueProbes := 0
	trueOrc := newTestClient(func(o *Client) {
		o.Connectivity = &ConnectivityChecker{
			Getenv: func(k string) string { return map[string]string{shell.AirGappedEnvVar: "true"}[k] },
			Probe:  func(context.Context) bool { trueProbes++; return true },
		}
	})
	if trueOrc.IsConnected() || trueProbes != 0 {
		t.Fatalf("explicit %s=true must skip probe; got probes=%d", shell.AirGappedEnvVar, trueProbes)
	}
	if _, err := trueOrc.downloadManifests("https://example.com/m.yaml"); err == nil || !strings.Contains(err.Error(), shell.AirGappedEnvVar) {
		t.Errorf("explicit air-gap error = %v, want %s mention", err, shell.AirGappedEnvVar)
	}

	falseProbes := 0
	falseOrc := newTestClient(func(o *Client) {
		o.Inventory = &Inventory{LabelScheme: SchemeTPUSlice}
		o.Connectivity = &ConnectivityChecker{
			Getenv: func(k string) string { return map[string]string{shell.AirGappedEnvVar: "false"}[k] },
			Probe:  func(context.Context) bool { falseProbes++; return true },
		}
	})
	first := falseOrc.IsConnected()
	second := falseOrc.IsConnected()
	if !first || !second || falseProbes != 1 {
		t.Fatalf("expected cached single probe when %s=false overrides SetDefaultAirGapped(true), got probes=%d", shell.AirGappedEnvVar, falseProbes)
	}
}

func TestProbeURLConnectivity_StatusCodesAndTimeout(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		status int
		delay  time.Duration
		want   bool
	}{
		{"200_ok_online", http.StatusOK, 0, true},
		{"302_redirect_online", http.StatusFound, 0, true},
		{"403_firewall_offline", http.StatusForbidden, 0, false},
		{"502_proxy_offline", http.StatusBadGateway, 0, false},
		{"503_unavailable_offline", http.StatusServiceUnavailable, 0, false},
		{"timeout_offline", http.StatusOK, 150 * time.Millisecond, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var srv *httptest.Server
			srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.delay > 0 {
					select {
					case <-r.Context().Done():
						return
					case <-time.After(tc.delay):
					}
				}
				if tc.status == http.StatusFound && r.URL.Path == "/" {
					w.Header().Set("Location", srv.URL+"/ok")
					w.WriteHeader(http.StatusFound)
					return
				}
				if tc.status == http.StatusFound && r.URL.Path == "/ok" {
					w.WriteHeader(http.StatusOK)
					return
				}
				w.WriteHeader(tc.status)
			}))
			defer srv.Close()
			if got := probeURLConnectivity(context.Background(), srv.URL, 50*time.Millisecond, time.Millisecond); got != tc.want {
				t.Errorf("probeURLConnectivity(status=%d) = %v, want %v", tc.status, got, tc.want)
			}
		})
	}

	t.Run("rejects_https_to_http_scheme_downgrade", func(t *testing.T) {
		prev, _ := http.NewRequest(http.MethodHead, "https://github.com/", nil)
		next, _ := http.NewRequest(http.MethodHead, "http://github.com/", nil)
		if err := checkConnectivityProbeRedirect(next, []*http.Request{prev}, "github.com"); err == nil || !strings.Contains(err.Error(), "downgrade") {
			t.Errorf("checkConnectivityProbeRedirect(https->http) = %v, want scheme downgrade error", err)
		}
	})
}

func TestConnectivityReset_SessionResetReprobesGitHub(t *testing.T) {
	t.Cleanup(func() { shell.SetDefaultAirGapped(false) })
	shell.SetDefaultAirGapped(false)
	online := false
	probes := 0
	orc := newTestClient(func(o *Client) {
		o.Connectivity = &ConnectivityChecker{
			Getenv: func(string) string { return "" },
			Probe:  func(context.Context) bool { probes++; return online },
		}
	})
	if orc.IsConnected() || shell.IsKnownAirGapped() || probes != 1 {
		t.Fatalf("run 1 expected offline with global airgap untouched; probes=%d", probes)
	}
	online = true
	orc.ResetSubmissionState()
	if !orc.IsConnected() || probes != 2 {
		t.Fatalf("run 2 after resetSubmissionSession expected online re-probe; probes=%d", probes)
	}
}

func classifyJobSetAddonForTest(orc *Client) (jobSetAddonProbe, error) {
	kc, err := orc.RequireKubeClient()
	if err != nil {
		return jobSetAddonProbe{}, err
	}
	raw, err := orc.classifyJobSetRaw(kc)
	if err != nil {
		return jobSetAddonProbe{}, err
	}
	return orc.finalizeJobSetProbe(raw), nil
}

func classifyKueueAddonForTest(orc *Client) (kueueAddonProbe, error) {
	kc, err := orc.RequireKubeClient()
	if err != nil {
		return kueueAddonProbe{}, err
	}
	raw, err := orc.classifyKueueRaw(kc)
	if err != nil {
		return kueueAddonProbe{}, err
	}
	return orc.finalizeKueueProbe(raw, AddonPolicy{UpgradeOutdatedKueue: true}), nil
}

func TestClassifyAddons_ForbiddenFallsBackToAPIGroupDiscovery(t *testing.T) {
	crdForbidden := apierrors.NewForbidden(CRDGVR.GroupResource(), "crd", errors.New("forbidden"))
	svcForbidden := apierrors.NewForbidden(ServiceGVR.GroupResource(), jobSetWebhookServiceName, errors.New("forbidden"))
	depForbidden := apierrors.NewForbidden(DeploymentGVR.GroupResource(), "kueue-controller-manager", errors.New("forbidden"))

	t.Run("jobset_403_plus_403_with_api_group_404_is_missing", func(t *testing.T) {
		orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
		orc.KubeContext = "k8s-ctx"
		orc.KubeClient = &k8stest.MockKubeClient{GetErrs: map[string]error{
			"customresourcedefinitions/" + jobSetCRDName:                   crdForbidden,
			"services/" + jobSetNamespace + "/" + jobSetWebhookServiceName: svcForbidden,
		}}
		snap, restore := logging.CaptureForTesting(t)
		probe, err := classifyJobSetAddonForTest(orc)
		_, warnOut := snap()
		restore()
		if err != nil || probe.state != addonStateMissing {
			t.Fatalf("classifyJobSetAddonForTest(403+403, API 404) = (%+v, %v), want Missing", probe, err)
		}
		if strings.Contains(warnOut, "Assuming it exists") {
			t.Errorf("confirmed-absent JobSet API group must not emit contradictory 'Assuming it exists' warning:\n%s", warnOut)
		}
	})

	t.Run("jobset_404_crd_403_svc_with_api_group_404_is_missing_not_partial", func(t *testing.T) {
		orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
		orc.KubeContext = "k8s-ctx"
		orc.KubeClient = &k8stest.MockKubeClient{GetErrs: map[string]error{
			"services/" + jobSetNamespace + "/" + jobSetWebhookServiceName: svcForbidden,
		}}
		probe, err := classifyJobSetAddonForTest(orc)
		if err != nil || probe.state != addonStateMissing {
			t.Fatalf("classifyJobSetAddonForTest(404+403, API 404) = (%+v, %v), want Missing", probe, err)
		}
	})

	t.Run("jobset_403_with_api_group_200_and_svc_404_is_partial_with_disable_hint", func(t *testing.T) {
		orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
		orc.KubeContext = "k8s-ctx"
		orc.KubeClient = &k8stest.MockKubeClient{
			GetErrs:   map[string]error{"customresourcedefinitions/" + jobSetCRDName: crdForbidden},
			APIGroups: map[string]bool{"jobset.x-k8s.io": true},
		}
		probe, err := classifyJobSetAddonForTest(orc)
		if err != nil || probe.state != addonStatePartial {
			t.Fatalf("classifyJobSetAddonForTest(403+404, API 200) = (%+v, %v), want Partial", probe, err)
		}
		if partialErr := orc.partialJobSetInstallError(probe.crdExists); !strings.Contains(partialErr.Error(), DisableJobSetEnvVar) {
			t.Errorf("partialJobSetInstallError missing %s hint: %v", DisableJobSetEnvVar, partialErr)
		}
	})

	t.Run("kueue_403_with_api_group_404_is_missing", func(t *testing.T) {
		orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
		orc.KubeContext = "k8s-ctx"
		orc.KubeClient = &k8stest.MockKubeClient{GetErrs: map[string]error{
			"customresourcedefinitions/" + KueueCRDName:         crdForbidden,
			"deployments/kueue-system/kueue-controller-manager": depForbidden,
		}}
		snap, restore := logging.CaptureForTesting(t)
		probe, err := classifyKueueAddonForTest(orc)
		_, warnOut := snap()
		restore()
		if err != nil || probe.state != addonStateMissing {
			t.Fatalf("classifyKueueAddonForTest(403+403, API 404) = (%+v, %v), want Missing", probe, err)
		}
		if strings.Contains(warnOut, "Assuming it exists") {
			t.Errorf("confirmed-absent Kueue API group must not emit contradictory 'Assuming it exists' warning:\n%s", warnOut)
		}
	})
}

func TestFinalizeJobSetProbe_ServiceForbiddenWarns(t *testing.T) {
	svcForbidden := apierrors.NewForbidden(ServiceGVR.GroupResource(), jobSetWebhookServiceName, errors.New("forbidden"))
	orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
	orc.KubeContext = "k8s-ctx"
	orc.KubeClient = &k8stest.MockKubeClient{
		Objects: map[string][]unstructured.Unstructured{
			"customresourcedefinitions": {{Object: map[string]interface{}{
				"apiVersion": "apiextensions.k8s.io/v1",
				"kind":       "CustomResourceDefinition",
				"metadata":   map[string]interface{}{"name": jobSetCRDName},
			}}},
		},
		GetErrs: map[string]error{
			"services/" + jobSetNamespace + "/" + jobSetWebhookServiceName: svcForbidden,
		},
	}
	snap, restore := logging.CaptureForTesting(t)
	probe, err := classifyJobSetAddonForTest(orc)
	_, warnOut := snap()
	restore()
	if err != nil || probe.state != addonStateInstalled {
		t.Fatalf("classifyJobSetAddonForTest(CRD 200 + Svc 403) = (%+v, %v), want Installed", probe, err)
	}
	if !strings.Contains(warnOut, jobSetWebhookServiceName) {
		t.Errorf("expected warning mentioning %s when service GET is forbidden, got:\n%s", jobSetWebhookServiceName, warnOut)
	}
}

func TestClassifyAddons_ForbiddenCRDWithPresentCompanionStaysPartial(t *testing.T) {
	crdForbidden := apierrors.NewForbidden(CRDGVR.GroupResource(), "crd", errors.New("forbidden"))

	jsOrc := newMockedTestClient(k8stest.NewMockExecutor(nil))
	jsOrc.KubeContext = "k8s-ctx"
	jsOrc.KubeClient = &k8stest.MockKubeClient{
		Objects: map[string][]unstructured.Unstructured{
			"services": {testServiceObject(jobSetNamespace, jobSetWebhookServiceName)},
		},
		GetErrs: map[string]error{"customresourcedefinitions/" + jobSetCRDName: crdForbidden},
	}
	if probe, err := classifyJobSetAddonForTest(jsOrc); err != nil || probe.state != addonStatePartial {
		t.Fatalf("classifyJobSetAddonForTest(CRD 403 + Svc 200 + API 404) = (%+v, %v), want Partial", probe, err)
	}

	kOrc := newMockedTestClient(k8stest.NewMockExecutor(nil))
	kOrc.KubeContext = "k8s-ctx"
	kOrc.KubeClient = &k8stest.MockKubeClient{
		Objects: map[string][]unstructured.Unstructured{
			"deployments": {testKueueDeploymentObject("v0.15.2", 1, 1)},
		},
		GetErrs: map[string]error{"customresourcedefinitions/" + KueueCRDName: crdForbidden},
	}
	if probe, err := classifyKueueAddonForTest(kOrc); err != nil || probe.state != addonStatePartial {
		t.Fatalf("classifyKueueAddonForTest(CRD 403 + Dep 200 + API 404) = (%+v, %v), want Partial", probe, err)
	}
}

func TestClassifyAddons_Confirmed404CRDWith403CompanionAnd200GroupStaysPartial(t *testing.T) {
	orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
	orc.KubeContext = "tenant-ctx"
	orc.KubeClient = &k8stest.MockKubeClient{
		GetErrs: map[string]error{
			"deployments/kueue-system/kueue-controller-manager":            apierrors.NewForbidden(DeploymentGVR.GroupResource(), "kueue-controller-manager", errors.New("forbidden")),
			"services/" + jobSetNamespace + "/" + jobSetWebhookServiceName: apierrors.NewForbidden(ServiceGVR.GroupResource(), jobSetWebhookServiceName, errors.New("forbidden")),
		},
		APIGroups: map[string]bool{
			"kueue.x-k8s.io":  true,
			"jobset.x-k8s.io": true,
		},
	}
	kProbe, err := classifyKueueAddonForTest(orc)
	if err != nil || kProbe.state != addonStatePartial {
		t.Fatalf("classifyKueueAddonForTest(404 CRD + 403 deploy + 200 group) = (%+v, %v), want Partial", kProbe, err)
	}
	jsProbe, err := classifyJobSetAddonForTest(orc)
	if err != nil || jsProbe.state != addonStatePartial {
		t.Fatalf("classifyJobSetAddonForTest(404 CRD + 403 svc + 200 group) = (%+v, %v), want Partial", jsProbe, err)
	}
}

func TestInstallMissingAddons_ChecksCanIAndLiveJobSetObjectsBeforeInstallingKueue(t *testing.T) {
	mockExec := k8stest.NewMockExecutor(nil)
	orc := newMockedTestClient(mockExec)
	kc := &k8stest.MockKubeClient{
		Objects: map[string][]unstructured.Unstructured{
			"deployments": {{Object: map[string]interface{}{
				"metadata": map[string]interface{}{"name": "jobset-controller-manager", "namespace": jobSetNamespace},
			}}},
		},
	}
	orc.KubeClient = kc
	err := orc.PreflightAddonMutations(AddonDecision{InstallJobSet: true, InstallKueue: true})
	if err == nil || !strings.Contains(err.Error(), "gcluster made no changes") {
		t.Fatalf("executeAddonActions(leftover JobSet) err = %v, want made no changes error", err)
	}
	if len(mockExec.Calls) != 0 {
		t.Errorf("must not shell out to kubectl before checkNoLiveJobSetObjects passes; calls=%v", mockExec.Calls)
	}
	if got := len(kc.AccessChecks); got != len(addonInstallPermissionChecks) {
		t.Errorf("expected single %d-check SSAR pass, got %d", len(addonInstallPermissionChecks), got)
	}
}

func TestJobSetProbeAndInstallRBACEdgeCases(t *testing.T) {
	t.Run("checkGVRResourceExists_wraps_transport_error", func(t *testing.T) {
		transportErr := errors.New("connection refused")
		kc := &k8stest.MockKubeClient{GetErr: transportErr}
		if _, _, err := checkGVRResourceExists(kc, CRDGVR, "crd", "jobsets.jobset.x-k8s.io", ""); !errors.Is(err, transportErr) {
			t.Errorf("checkGVRResourceExists() err = %v, want wrapped %v", err, transportErr)
		}
	})

	t.Run("preflightAddonMutations_checks_rbac_for_jobset_only", func(t *testing.T) {
		mockExec := k8stest.NewMockExecutor(nil)
		orc := newMockedTestClient(mockExec)
		orc.KubeClient = &k8stest.MockKubeClient{
			CheckAccessFunc: func(context.Context, string, string, string, string) (bool, error) {
				return false, nil
			},
		}
		if err := orc.PreflightAddonMutations(AddonDecision{InstallJobSet: true}); err == nil || !strings.Contains(err.Error(), "missing RBAC permissions") {
			t.Errorf("preflightAddonMutations(installJobSet) err = %v, want missing RBAC permissions", err)
		}
		if len(mockExec.Calls) != 0 {
			t.Errorf("expected 0 kubectl calls, got %v", mockExec.Calls)
		}
	})

	t.Run("checkServiceEndpointsReady_client_init_error_fails_fast", func(t *testing.T) {
		initErr := errors.New("kubeconfig unreadable")
		orc := newTestClient(func(o *Client) {
			o.KubeContext = "broken-ctx"
			o.KubeconfigLoader = func() (*clientcmdapi.Config, error) { return nil, initErr }
		})
		ready, forbidden, err := orc.checkServiceEndpointsReady("kueue-system", "kueue-webhook-service")
		if ready || forbidden || !errors.Is(err, initErr) || errors.Is(err, errEndpointsUnreadable) {
			t.Errorf("checkServiceEndpointsReady(initErr) = (%v, %v, %v), want fail-fast wrapped initErr (not errEndpointsUnreadable)", ready, forbidden, err)
		}
	})
}

func TestClassifyBothAddons_ErrorPrecedenceAnd401FailFast(t *testing.T) {
	jsErr := errors.New("jobset apiserver timeout")
	kErr := errors.New("kueue apiserver timeout")

	t.Run("kueue error returned when jobset probe succeeds", func(t *testing.T) {
		orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
		orc.KubeClient = &k8stest.MockKubeClient{
			GetErrs: map[string]error{
				"customresourcedefinitions/" + KueueCRDName: kErr,
			},
		}
		if _, _, err := orc.classifyBothAddons(AddonPolicy{UpgradeOutdatedKueue: true}); !errors.Is(err, kErr) {
			t.Fatalf("classifyBothAddons(kueueErr) err = %v, want wrapped %v", err, kErr)
		}
	})

	t.Run("jobset error takes deterministic precedence when both probes fail", func(t *testing.T) {
		orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
		orc.KubeClient = &k8stest.MockKubeClient{
			GetErrs: map[string]error{
				"customresourcedefinitions/" + jobSetCRDName: jsErr,
				"customresourcedefinitions/" + KueueCRDName:  kErr,
			},
		}
		if _, _, err := orc.classifyBothAddons(AddonPolicy{UpgradeOutdatedKueue: true}); !errors.Is(err, jsErr) {
			t.Fatalf("classifyBothAddons(both fail) err = %v, want wrapped %v", err, jsErr)
		}
	})

	t.Run("probeServiceEndpointsReadyWithClient fails fast unwrapped on 401 Unauthorized", func(t *testing.T) {
		unauth := apierrors.NewUnauthorized("token expired")
		kc := &k8stest.MockKubeClient{
			ListErrs: map[string]error{"endpointslices": unauth},
		}
		ready, forbidden, err := probeServiceEndpointsReadyWithClient(kc, "kueue-system", "kueue-webhook-service")
		if ready || forbidden || !errors.Is(err, unauth) || errors.Is(err, errEndpointsUnreadable) {
			t.Fatalf("probeServiceEndpointsReadyWithClient(401) = (%v, %v, %v), want unwrapped 401 error", ready, forbidden, err)
		}
	})

}

func TestControllerTolerations_DiscoveredNonNvidiaGPUs(t *testing.T) {
	t.Parallel()
	deploymentYAML := func(name string, preExisting string) []byte {
		return []byte("apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: " + name + "\nspec:\n  template:\n    metadata:\n      labels:\n        app: ctrl\n    spec:\n" + preExisting + "      containers:\n      - name: manager\n        image: ctrl:v1\n")
	}
	noSchedTol := func(key string) corev1.Toleration {
		return corev1.Toleration{Key: key, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}
	}
	inv := &Inventory{
		LabelScheme: SchemeGeneric,
		PoolNames:   []string{"amd", "cpu", "intel", "nv", "restarting"},
		Pools: map[string]PoolCapacity{
			"amd":        {IsGPU: true, GPUResourceName: "amd.com/gpu", GPUsPerNode: 8},
			"cpu":        {IsGPU: false, GPUResourceName: "ignored.com/gpu", AllocatableCPUMilli: 16000},
			"intel":      {IsGPU: true, GPUResourceName: "gpu.intel.com/xe", GPUsPerNode: 4},
			"nv":         {IsGPU: true, GPUResourceName: "nvidia.com/gpu", GPUsPerNode: 8},
			"restarting": {IsGPU: true, GPUResourceName: "", GPUsPerNode: 0},
		},
	}

	k8sOrc := newTestClient()
	k8sOrc.Inventory = inv

	// Exact NoSchedule+Exists match is deduplicated.
	jsOut, err := k8sOrc.cleanJobSetManifests(deploymentYAML(jobSetControllerManagerName, "      tolerations:\n      - key: amd.com/gpu\n        operator: Exists\n        effect: NoSchedule\n"))
	if err != nil {
		t.Fatalf("cleanJobSetManifests() err = %v", err)
	}
	assertControllerTolerations(t, jsOut, []corev1.Toleration{
		noSchedTol("amd.com/gpu"),
		noSchedTol("nvidia.com/gpu"),
		noSchedTol(GKESystemTaintKey),
		noSchedTol("gpu.intel.com/xe"),
	})

	// Empty-effect Exists toleration covers all effects including NoSchedule, so it is deduplicated.
	allEffectsOut, err := k8sOrc.cleanJobSetManifests(deploymentYAML(jobSetControllerManagerName, "      tolerations:\n      - key: amd.com/gpu\n        operator: Exists\n"))
	if err != nil {
		t.Fatalf("cleanJobSetManifests(empty effect) err = %v", err)
	}
	assertControllerTolerations(t, allEffectsOut, []corev1.Toleration{
		{Key: "amd.com/gpu", Operator: corev1.TolerationOpExists},
		noSchedTol("nvidia.com/gpu"),
		noSchedTol(GKESystemTaintKey),
		noSchedTol("gpu.intel.com/xe"),
	})

	// NoExecute-only Exists toleration does NOT cover NoSchedule, so NoSchedule is still appended.
	noExecOut, err := k8sOrc.cleanJobSetManifests(deploymentYAML(jobSetControllerManagerName, "      tolerations:\n      - key: amd.com/gpu\n        operator: Exists\n        effect: NoExecute\n"))
	if err != nil {
		t.Fatalf("cleanJobSetManifests(NoExecute) err = %v", err)
	}
	assertControllerTolerations(t, noExecOut, []corev1.Toleration{
		{Key: "amd.com/gpu", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute},
		noSchedTol("nvidia.com/gpu"),
		noSchedTol(GKESystemTaintKey),
		noSchedTol("amd.com/gpu"),
		noSchedTol("gpu.intel.com/xe"),
	})

	// Equal+value toleration does NOT cover arbitrary taint values, so Exists+NoSchedule is still appended.
	equalOut, err := k8sOrc.cleanJobSetManifests(deploymentYAML(jobSetControllerManagerName, "      tolerations:\n      - key: amd.com/gpu\n        operator: Equal\n        value: \"true\"\n        effect: NoSchedule\n"))
	if err != nil {
		t.Fatalf("cleanJobSetManifests(Equal) err = %v", err)
	}
	assertControllerTolerations(t, equalOut, []corev1.Toleration{
		{Key: "amd.com/gpu", Operator: corev1.TolerationOpEqual, Value: "true", Effect: corev1.TaintEffectNoSchedule},
		noSchedTol("nvidia.com/gpu"),
		noSchedTol(GKESystemTaintKey),
		noSchedTol("amd.com/gpu"),
		noSchedTol("gpu.intel.com/xe"),
	})

	// Kueue controller injects the same sorted non-NVIDIA keys.
	kueueOut, err := k8sOrc.cleanAndProcessManifests(deploymentYAML("kueue-controller-manager", ""), k8sOrc.injectKueueControllerTolerations)
	if err != nil {
		t.Fatalf("cleanAndProcessManifests(kueue) err = %v", err)
	}
	assertControllerTolerations(t, kueueOut, []corev1.Toleration{
		noSchedTol("nvidia.com/gpu"),
		noSchedTol(GKESystemTaintKey),
		noSchedTol("amd.com/gpu"),
		noSchedTol("gpu.intel.com/xe"),
	})

	// Non-nil inventory with only CPU and NVIDIA pools adds no extra tolerations beyond the default 2.
	nvOnlyOrc := newTestClient()
	nvOnlyOrc.Inventory = &Inventory{
		LabelScheme: SchemeGeneric,
		PoolNames:   []string{"cpu", "nv"},
		Pools: map[string]PoolCapacity{
			"cpu": {MachineType: "n2-standard-32", AllocatableCPUMilli: 31000},
			"nv":  {IsGPU: true, GPUResourceName: "nvidia.com/gpu", GPUsPerNode: 8},
		},
	}
	nvOnlyOut, err := nvOnlyOrc.cleanJobSetManifests(deploymentYAML(jobSetControllerManagerName, ""))
	if err != nil {
		t.Fatalf("cleanJobSetManifests(CPU+NVIDIA only) err = %v", err)
	}
	assertControllerTolerations(t, nvOnlyOut, []corev1.Toleration{
		noSchedTol("nvidia.com/gpu"),
		noSchedTol(GKESystemTaintKey),
	})

	// Nil inventory (GKE mode) keeps the exact default 2 tolerations.
	gkeOrc := newTestClient()
	gkeOut, err := gkeOrc.cleanJobSetManifests(deploymentYAML(jobSetControllerManagerName, ""))
	if err != nil {
		t.Fatalf("cleanJobSetManifests(GKE) err = %v", err)
	}
	assertControllerTolerations(t, gkeOut, []corev1.Toleration{
		noSchedTol("nvidia.com/gpu"),
		noSchedTol(GKESystemTaintKey),
	})
}

func assertControllerTolerations(t *testing.T, manifest []byte, want []corev1.Toleration) {
	t.Helper()
	var dep struct {
		Spec struct {
			Template struct {
				Spec struct {
					Tolerations []corev1.Toleration `json:"tolerations"`
				} `json:"spec"`
			} `json:"template"`
		} `json:"spec"`
	}
	doc := strings.Split(strings.TrimSpace(string(manifest)), "\n---")[0]
	if err := k8syaml.Unmarshal([]byte(doc), &dep); err != nil {
		t.Fatalf("unmarshal controller Deployment: %v\n%s", err, doc)
	}
	if !slices.Equal(dep.Spec.Template.Spec.Tolerations, want) {
		t.Errorf("controller tolerations = %+v, want %+v", dep.Spec.Template.Spec.Tolerations, want)
	}
}

func TestWriteGeneratedManifest_SecurityAndPerms(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	for _, bad := range []string{"", ".", "..", "../escape.yaml", "sub/dir.yaml", `sub\dir.yaml`} {
		if _, err := writeGeneratedManifest([]byte("kind: ConfigMap\n"), bad); err == nil {
			t.Errorf("writeGeneratedManifest(%q) succeeded, want invalid filename error", bad)
		}
	}

	path, err := writeGeneratedManifest([]byte("kind: ConfigMap\n"), "safe.yaml")
	if err != nil {
		t.Fatalf("writeGeneratedManifest(safe.yaml) err = %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("os.Stat(%s) err = %v", path, err)
	}
	if perm := info.Mode().Perm(); perm != 0600 {
		t.Errorf("writeGeneratedManifest file mode = %04o, want 0600", perm)
	}

	// Overwriting a pre-existing 0644 file (e.g., from an older gcluster version) must tighten it to 0600.
	legacyPath := filepath.Join(filepath.Dir(path), "legacy.yaml")
	if err := os.WriteFile(legacyPath, []byte("old: true\n"), 0644); err != nil {
		t.Fatalf("pre-create legacy.yaml err = %v", err)
	}
	if err := os.Chmod(legacyPath, 0644); err != nil {
		t.Fatalf("chmod legacy.yaml to 0644 err = %v", err)
	}
	if _, err := writeGeneratedManifest([]byte("kind: ConfigMap\n"), "legacy.yaml"); err != nil {
		t.Fatalf("writeGeneratedManifest(legacy.yaml) err = %v", err)
	}
	legacyInfo, err := os.Stat(legacyPath)
	if err != nil {
		t.Fatalf("os.Stat(%s) err = %v", legacyPath, err)
	}
	if perm := legacyInfo.Mode().Perm(); perm != 0600 {
		t.Errorf("writeGeneratedManifest overwrite mode = %04o, want 0600", perm)
	}

	c := newMockedTestClient(k8stest.NewMockExecutor(nil))
	if err := c.ReplaceManifests([]byte("kind: ConfigMap\n"), "../escape.yaml"); err == nil {
		t.Errorf("ReplaceManifests(traversal) succeeded, want error")
	}
}

func TestResolveClusterAddons_NonInteractiveAndCancel(t *testing.T) {
	t.Run("non-interactive K8s policy continues without installing missing add-ons", func(t *testing.T) {
		c := newMockedTestClient(k8stest.NewMockExecutor(nil))
		c.KubeClient = &k8stest.MockKubeClient{Namespace: "default"}
		c.IsInteractiveFunc = func() bool { return false }
		if err := c.resolveClusterAddons(&orchestrator.JobDefinition{}, false, AddonPolicy{}); err != nil {
			t.Fatalf("resolveClusterAddons() err = %v", err)
		}
		if !c.Addons.Resolved || c.Addons.JobSetEnabled || c.Addons.KueueEnabled {
			t.Errorf("Addons = %+v, want Resolved=true JobSetEnabled=false KueueEnabled=false", c.Addons)
		}
	})

	t.Run("interactive cancel returns error", func(t *testing.T) {
		c := newMockedTestClient(k8stest.NewMockExecutor(nil))
		c.KubeClient = &k8stest.MockKubeClient{Namespace: "default"}
		c.IsInteractiveFunc = func() bool { return true }
		c.PromptLineFunc = func(string) (string, bool) { return "3", true }
		c.Connectivity = &ConnectivityChecker{Getenv: func(string) string { return "" }, Probe: func(context.Context) bool { return true }}
		if err := c.resolveClusterAddons(&orchestrator.JobDefinition{}, false, AddonPolicy{}); err == nil || !strings.Contains(err.Error(), "canceled by user") {
			t.Fatalf("resolveClusterAddons(cancel) = %v, want cancel error", err)
		}
	})
}

func TestResolveClusterAddons_InteractiveInstall(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	origInterval := jobSetWebhookPollInterval
	jobSetWebhookPollInterval = 0
	t.Cleanup(func() { jobSetWebhookPollInterval = origInterval })

	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl apply":          slices.Repeat([]shell.CommandResult{{ExitCode: 0}}, 8),
		"kubectl rollout status": slices.Repeat([]shell.CommandResult{{ExitCode: 0}}, 4),
		"kubectl delete -f":      slices.Repeat([]shell.CommandResult{{ExitCode: 0}}, 4),
	})
	kc := &k8stest.MockKubeClient{
		Namespace: "default",
		Objects: map[string][]unstructured.Unstructured{
			"endpointslices": {
				testEndpointSliceObject(jobSetNamespace, jobSetWebhookServiceName, true, "10.0.0.2"),
				testEndpointSliceObject(kueueNamespace, kueueWebhookService, true, "10.0.0.3"),
			},
		},
		FilterLabels: true,
	}
	c := newMockedTestClient(mockExec)
	c.KubeContext = "k8s-ctx"
	c.KubeClient = kc
	c.IsInteractiveFunc = func() bool { return true }
	c.PromptLineFunc = func(string) (string, bool) { return "1", true }
	c.Connectivity = &ConnectivityChecker{Getenv: func(string) string { return "" }, Probe: func(context.Context) bool { return true }}
	c.HTTPClient = &k8stest.MockHTTPClient{}
	pinTestManifestBody(c, "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: mock-manifest\n",
		DefaultJobSetManifestURL,
		DefaultKueueManifestURL,
	)

	if err := c.resolveClusterAddons(&orchestrator.JobDefinition{}, false, AddonPolicy{}); err != nil {
		t.Fatalf("resolveClusterAddons(interactive install) err = %v", err)
	}
	if !c.Addons.JobSetEnabled || !c.Addons.KueueEnabled {
		t.Errorf("Addons = %+v, want both enabled", c.Addons)
	}
}

func TestTier3FlagsAndJobSetAPIAbsentCache(t *testing.T) {
	c := newTestClient(func(o *Client) {
		o.Inventory = &Inventory{LabelScheme: SchemeTPUSlice, TPUSliceAPIPresent: true, ExplicitMode: true}
		o.Addons = AddonPlan{Resolved: true, JobSetEnabled: false}
	})
	if !c.shouldBypassMissingKueue(&orchestrator.JobDefinition{ComputeType: "tpu-custom-a"}, kueueAddonProbe{state: addonStateMissing}) {
		t.Errorf("expected bypass for TPU workload on SchemeTPUSlice")
	}
	if c.shouldBypassMissingKueue(&orchestrator.JobDefinition{ComputeType: "ct-standard-16"}, kueueAddonProbe{state: addonStateMissing}) {
		t.Errorf("expected no bypass for CPU workload on SchemeTPUSlice")
	}
	if err := c.ValidateTier3FlagsWithWarn(&orchestrator.JobDefinition{NumSlices: 2}, true); err == nil || !strings.Contains(err.Error(), "multi-slice") {
		t.Errorf("ValidateTier3FlagsWithWarn(NumSlices=2) = %v", err)
	}
	snap, restore := logging.CaptureForTesting(t)
	defer restore()
	if err := c.ValidateTier3FlagsWithWarn(&orchestrator.JobDefinition{NumSlices: 1, MaxRestarts: 3}, true); err != nil {
		t.Errorf("ValidateTier3FlagsWithWarn(restarts) = %v", err)
	}
	_, errOut := snap()
	if !strings.Contains(errOut, "backoffLimit=0") {
		t.Errorf("expected restart warning, got %q", errOut)
	}
}

func TestIsJobSetAPIAbsent_CachesPerContext(t *testing.T) {
	mockExec := k8stest.NewMockExecutor(nil)
	c2 := newMockedTestClient(mockExec)
	probeCalls := 0
	kc := &k8stest.MockKubeClient{
		HasAPIGroupVersionFunc: func(_ context.Context, _ string) (bool, error) {
			probeCalls++
			switch probeCalls {
			case 1:
				return false, errors.New("503 service unavailable")
			case 2:
				return false, nil
			default:
				return true, nil
			}
		},
	}
	c2.KubeClient = kc
	c2.KubeContext = "ctx-a"
	forb := apierrors.NewForbidden(JobSetGVR.GroupResource(), "j1", errors.New("denied"))
	if c2.isJobSetAPIAbsent(forb) {
		t.Fatalf("expected inconclusive /apis error to fall back conservatively (absent=false)")
	}
	first := c2.isJobSetAPIAbsent(forb)
	second := c2.isJobSetAPIAbsent(forb)
	if !first || !second || !slices.Equal(kc.APIGroupCalls, []string{"jobset.x-k8s.io", "jobset.x-k8s.io"}) || len(mockExec.Calls) != 0 {
		t.Fatalf("expected uncached retry then cached absent=true on ctx-a, got calls=%v exec=%v", kc.APIGroupCalls, mockExec.Calls)
	}
	c2.KubeContext = "ctx-b"
	if c2.isJobSetAPIAbsent(forb) || !slices.Equal(kc.APIGroupCalls, []string{"jobset.x-k8s.io", "jobset.x-k8s.io", "jobset.x-k8s.io"}) || len(mockExec.Calls) != 0 {
		t.Errorf("expected reprobe on ctx-b, got calls=%v exec=%v", kc.APIGroupCalls, mockExec.Calls)
	}
}

func TestProbeURLConnectivity_RetryAndCaptivePortal(t *testing.T) {
	t.Parallel()
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts++
		if attempts == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	if !probeURLConnectivity(context.Background(), srv.URL, time.Second, time.Millisecond) || attempts != 2 {
		t.Fatalf("probeURLConnectivity transient 503 retry failed: attempts=%d", attempts)
	}

	portalAttempts := 0
	portal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		portalAttempts++
		w.Header().Set("Location", "https://proxy.corp.invalid/blocked")
		w.WriteHeader(http.StatusFound)
	}))
	t.Cleanup(portal.Close)
	if probeURLConnectivity(context.Background(), portal.URL, time.Second, time.Millisecond) || portalAttempts != 1 {
		t.Fatalf("captive portal redirect must return offline without retry (attempts=%d)", portalAttempts)
	}
}

func TestResolveClusterAddons_OlderKueuePreservedInK8s(t *testing.T) {
	mockExec := k8stest.NewMockExecutor(nil)
	c := newMockedTestClient(mockExec)
	c.KubeClient = &k8stest.MockKubeClient{
		Namespace: "default",
		Objects: map[string][]unstructured.Unstructured{
			"customresourcedefinitions": {testCRDObject(jobSetCRDName), testCRDObject(KueueCRDName)},
			"services":                  {testServiceObject(jobSetNamespace, jobSetWebhookServiceName)},
			"deployments":               {testKueueDeploymentObject("v0.10.2", 1, 1)},
			"endpointslices": {
				testEndpointSliceObject(jobSetNamespace, jobSetWebhookServiceName, true, "10.0.0.1"),
				testEndpointSliceObject(kueueNamespace, kueueWebhookService, true, "10.0.0.2"),
			},
		},
		FilterLabels: true,
	}
	if err := c.resolveClusterAddons(&orchestrator.JobDefinition{ClusterName: "k8s"}, false, AddonPolicy{}); err != nil {
		t.Fatalf("resolveClusterAddons(older Kueue on K8s) err = %v", err)
	}
	if !c.Addons.JobSetEnabled || !c.Addons.KueueEnabled {
		t.Errorf("Addons = %+v, want JobSetEnabled=true KueueEnabled=true", c.Addons)
	}
	for _, call := range mockExec.Calls {
		if strings.HasPrefix(call, "kubectl delete") || strings.HasPrefix(call, "kubectl apply") {
			t.Errorf("older Kueue in K8s mode must never be deleted or overwritten; calls=%v", mockExec.Calls)
			break
		}
	}
}

func TestResolveForbiddenAddonPresence_PreservesConfirmed200CRD(t *testing.T) {
	t.Parallel()
	crd, comp := resolveForbiddenAddonPresence(forbiddenAddonCheck{
		apiGroupPresent: false,
		crdPresent:      true,
		crdForbidden:    false,
		compPresent:     true,
		compForbidden:   true,
	})
	if !crd || comp {
		t.Errorf("resolveForbiddenAddonPresence(present=false, crd200, dep403) = (%v, %v), want (true, false) for Partial", crd, comp)
	}
}

func TestDiscoveredControllerGPUResources_CustomVendorCaseConsistency(t *testing.T) {
	t.Parallel()
	c := newTestClient(func(o *Client) {
		o.Inventory = &Inventory{
			LabelScheme: SchemeGeneric,
			PoolNames:   []string{"amd-upper", "custom", "gke-sys", "nv-upper"},
			Pools: map[string]PoolCapacity{
				"amd-upper": {IsGPU: true, GPUResourceName: "AMD.COM/GPU", GPUsPerNode: 8},
				"custom":    {IsGPU: true, GPUResourceName: "vendor.example.com/CustomGPU", GPUsPerNode: 4},
				"gke-sys":   {IsGPU: true, GPUResourceName: strings.ToUpper(GKESystemTaintKey), GPUsPerNode: 1},
				"nv-upper":  {IsGPU: true, GPUResourceName: "NVIDIA.COM/GPU", GPUsPerNode: 8},
			},
		}
	})
	got := c.discoveredControllerGPUResources()
	want := []string{"amd.com/gpu", "vendor.example.com/CustomGPU"}
	if !slices.Equal(got, want) {
		t.Errorf("discoveredControllerGPUResources() = %v, want %v", got, want)
	}
}

func TestDecideMissingAddonActions_OfflineProbeEmitsWarn(t *testing.T) {
	t.Cleanup(func() { shell.SetDefaultAirGapped(false) })
	shell.SetDefaultAirGapped(false)
	snap, restore := logging.CaptureForTesting(t)
	defer restore()
	c := newTestClient(func(o *Client) {
		o.IsInteractiveFunc = func() bool { return false }
		o.Connectivity = &ConnectivityChecker{
			Getenv: func(string) string { return "" },
			Probe:  func(context.Context) bool { return false },
		}
	})
	actions, err := c.decideMissingAddonActions(missingAddonContext{
		missingJobSet: true,
		missingKueue:  true,
	}, AddonPolicy{AutoInstallNonInteractive: true})
	if err != nil || actions.installJobSet || actions.installKueue || actions.upgradeKueue || shell.IsKnownAirGapped() || !c.isOfflineForAddons() {
		t.Fatalf("unexpected actions=%+v err=%v offline=%v", actions, err, c.isOfflineForAddons())
	}
	_, errLogs := snap()
	if !strings.Contains(errLogs, "Outbound connectivity check") {
		t.Errorf("expected WARN for outbound connectivity failure, got %q", errLogs)
	}
}

func TestDownloadManifests_SecurityHardening(t *testing.T) {
	t.Parallel()
	validURL := DefaultJobSetManifestURL

	t.Run("rejects SHA-256 mismatch", func(t *testing.T) {
		c := newTestClient(func(o *Client) {
			o.Connectivity = &ConnectivityChecker{Getenv: func(string) string { return "" }, Probe: func(context.Context) bool { return true }}
			o.HTTPClient = &k8stest.MockHTTPClient{GetFunc: func(string) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("tampered"))}, nil
			}}
		})
		_, err := c.downloadManifests(validURL)
		if err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
			t.Fatalf("downloadManifests(tampered) err = %v, want SHA-256 mismatch", err)
		}
	})

	t.Run("rejects unpinned URL and empty digest", func(t *testing.T) {
		c := newTestClient(func(o *Client) {
			o.Connectivity = &ConnectivityChecker{Getenv: func(string) string { return "" }, Probe: func(context.Context) bool { return true }}
			o.HTTPClient = &k8stest.MockHTTPClient{GetFunc: func(string) (*http.Response, error) {
				t.Fatal("unexpected HTTP call for unpinned URL")
				return nil, nil
			}}
		})
		unpinned := "https://github.com/kubernetes-sigs/jobset/releases/download/v9.9.9/manifests.yaml"
		if _, err := c.downloadManifests(unpinned); err == nil || !strings.Contains(err.Error(), "no pinned SHA-256") {
			t.Fatalf("downloadManifests(unpinned) err = %v, want no pinned SHA-256", err)
		}
		c.ManifestSHA256 = map[string]string{unpinned: "   "}
		if _, err := c.downloadManifests(unpinned); err == nil || !strings.Contains(err.Error(), "no pinned SHA-256") {
			t.Fatalf("downloadManifests(empty digest) err = %v, want no pinned SHA-256", err)
		}
		// Partial override for one URL must still fall back to pinned defaults for other URLs.
		got, err := c.expectedManifestSHA256(DefaultJobSetManifestURL)
		if err != nil || got != defaultJobSetManifestSHA256 {
			t.Fatalf("expectedManifestSHA256(DefaultJobSetManifestURL) = (%q, %v), want (%q, nil)", got, err, defaultJobSetManifestSHA256)
		}
	})

	t.Run("rejects oversized manifest response", func(t *testing.T) {
		c := newTestClient(func(o *Client) {
			o.Connectivity = &ConnectivityChecker{Getenv: func(string) string { return "" }, Probe: func(context.Context) bool { return true }}
			o.HTTPClient = &k8stest.MockHTTPClient{GetFunc: func(string) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(bytes.NewReader(make([]byte, maxManifestDownloadBytes+1))),
				}, nil
			}}
		})
		_, err := c.downloadManifests(validURL)
		if err == nil || !strings.Contains(err.Error(), "exceeded maximum allowed size") {
			t.Fatalf("downloadManifests(oversized) err = %v, want size limit error", err)
		}
	})
}

func TestDownloadManifests_DisallowedURLAndDefaultHTTPClient(t *testing.T) {
	t.Parallel()

	t.Run("rejects disallowed URL with zero HTTP calls even when pinned", func(t *testing.T) {
		disallowedURLs := []string{
			"https://evil.example.com/manifests.yaml",
			"http://github.com/kubernetes-sigs/jobset/releases/download/v0.12.0/manifests.yaml",
		}
		for _, badURL := range disallowedURLs {
			c := newTestClient(func(o *Client) {
				o.Connectivity = &ConnectivityChecker{Getenv: func(string) string { return "" }, Probe: func(context.Context) bool { return true }}
				o.ManifestSHA256 = map[string]string{badURL: defaultJobSetManifestSHA256}
				o.HTTPClient = &k8stest.MockHTTPClient{GetFunc: func(string) (*http.Response, error) {
					t.Fatalf("unexpected HTTP call for disallowed URL %q", badURL)
					return nil, nil
				}}
			})
			if _, err := c.downloadManifests(badURL); err == nil || !strings.Contains(err.Error(), "rejected manifest URL") {
				t.Errorf("downloadManifests(%q) err = %v, want rejected manifest URL error", badURL, err)
			}
		}
	})

	t.Run("default HTTP client sets CheckRedirect", func(t *testing.T) {
		hc := (&Client{}).getHTTPClient()
		stdClient, ok := hc.(*http.Client)
		if !ok || stdClient == nil {
			t.Fatalf("(&Client{}).getHTTPClient() = %T, want non-nil *http.Client", hc)
		}
		if stdClient.CheckRedirect == nil {
			t.Errorf("default manifest HTTP client CheckRedirect = nil, want non-nil")
		}
	})
}

func TestManifestCheckRedirect(t *testing.T) {
	t.Parallel()
	allowed := []string{
		DefaultJobSetManifestURL,
		"https://objects.githubusercontent.com/path/to/manifests.yaml",
		"https://release-assets.githubusercontent.com/path/to/manifests.yaml",
	}
	for _, raw := range allowed {
		req, err := http.NewRequest(http.MethodGet, raw, nil)
		if err != nil {
			t.Fatalf("NewRequest(%q): %v", raw, err)
		}
		if err := manifestCheckRedirect(req, []*http.Request{req}); err != nil {
			t.Errorf("manifestCheckRedirect(%q) err = %v, want nil", raw, err)
		}
	}

	rejected := []struct {
		raw           string
		wantErrSubstr string
	}{
		{"http://github.com/kubernetes-sigs/jobset/releases/download/v0.12.0/manifests.yaml", "must use https without userinfo"},
		{"https://evil.example.com/manifests.yaml", "not in the allowlist"},
		{"https://github.com:8443/manifests.yaml", "not in the allowlist"},
		{"https://user:pass@github.com/manifests.yaml", "must use https without userinfo"},
		{"https://github.com.evil.com/manifests.yaml", "not in the allowlist"},
	}
	for _, tc := range rejected {
		req, err := http.NewRequest(http.MethodGet, tc.raw, nil)
		if err != nil {
			t.Fatalf("NewRequest(%q): %v", tc.raw, err)
		}
		if err := manifestCheckRedirect(req, []*http.Request{req}); err == nil || !strings.Contains(err.Error(), tc.wantErrSubstr) {
			t.Errorf("manifestCheckRedirect(%q) err = %v, want substring %q", tc.raw, err, tc.wantErrSubstr)
		}
	}

	req, _ := http.NewRequest(http.MethodGet, allowed[0], nil)
	if err := manifestCheckRedirect(req, make([]*http.Request, maxManifestRedirects)); err == nil || !strings.Contains(err.Error(), "redirects") {
		t.Errorf("manifestCheckRedirect(too many redirects) err = %v, want redirect limit error", err)
	}
}

func testJobSetDeploymentObject(name, image string, depLabels, podLabels map[string]any) unstructured.Unstructured {
	meta := map[string]any{
		"name":       name,
		"namespace":  jobSetNamespace,
		"generation": int64(1),
	}
	if len(depLabels) > 0 {
		meta["labels"] = depLabels
	}
	templateMeta := map[string]any{}
	if len(podLabels) > 0 {
		templateMeta["labels"] = podLabels
	}
	return unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata":   meta,
		"spec": map[string]any{
			"template": map[string]any{
				"metadata": templateMeta,
				"spec": map[string]any{
					"containers": []any{map[string]any{
						"name":  "manager",
						"image": image,
					}},
				},
			},
		},
	}}
}

func TestProbeDeployment(t *testing.T) {
	t.Parallel()
	transportErr := errors.New("connection reset")
	cases := []struct {
		name          string
		kc            *k8stest.MockKubeClient
		wantDep       bool
		wantExists    bool
		wantForbidden bool
		wantErr       bool
		wantErrTarget error
	}{
		{
			name: "found_and_decoded",
			kc: &k8stest.MockKubeClient{
				Objects: map[string][]unstructured.Unstructured{
					"deployments": {testJobSetDeploymentObject(jobSetControllerManagerName, "registry.k8s.io/jobset/jobset:v0.12.0", nil, nil)},
				},
			},
			wantDep: true, wantExists: true,
		},
		{
			name: "not_found",
			kc:   &k8stest.MockKubeClient{},
		},
		{
			name: "forbidden",
			kc: &k8stest.MockKubeClient{
				GetErrs: map[string]error{"deployments": apierrors.NewForbidden(DeploymentGVR.GroupResource(), jobSetControllerManagerName, errors.New("denied"))},
			},
			wantExists: true, wantForbidden: true,
		},
		{
			name: "decode_error",
			kc: &k8stest.MockKubeClient{
				Objects: map[string][]unstructured.Unstructured{
					"deployments": {{Object: map[string]any{
						"metadata": map[string]any{"name": jobSetControllerManagerName, "namespace": jobSetNamespace},
						"spec":     map[string]any{"replicas": "not-an-int"},
					}}},
				},
			},
			wantExists: true, wantErr: true,
		},
		{
			name:          "transport_error",
			kc:            &k8stest.MockKubeClient{GetErrs: map[string]error{"deployments": transportErr}},
			wantErr:       true,
			wantErrTarget: transportErr,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dep, exists, forbidden, err := ProbeDeployment(tc.kc, jobSetNamespace, jobSetControllerManagerName)
			if (dep != nil) != tc.wantDep || exists != tc.wantExists || forbidden != tc.wantForbidden {
				t.Fatalf("ProbeDeployment() = (dep=%v, exists=%v, forbidden=%v, err=%v), want (dep=%v, exists=%v, forbidden=%v)",
					dep != nil, exists, forbidden, err, tc.wantDep, tc.wantExists, tc.wantForbidden)
			}
			if (err != nil) != tc.wantErr {
				t.Fatalf("ProbeDeployment() err = %v, wantErr = %v", err, tc.wantErr)
			}
			if tc.wantErrTarget != nil && !errors.Is(err, tc.wantErrTarget) {
				t.Fatalf("ProbeDeployment() err = %v, want wrapped %v", err, tc.wantErrTarget)
			}
		})
	}
}

func TestExtractControllerVersion(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		dep     *appsv1.Deployment
		hint    string
		want    string
		wantErr string
	}{
		{name: "nil_deployment", dep: nil, hint: "jobset", wantErr: "deployment object is nil"},
		{name: "empty_containers", dep: &appsv1.Deployment{}, hint: "jobset", wantErr: "no containers found"},
		{
			name: "manager_wins_over_sidecar",
			hint: "jobset",
			dep: &appsv1.Deployment{Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{
				{Name: "kube-rbac-proxy", Image: "us-docker.pkg.dev/p/jobset-mirror/kube-rbac-proxy:v0.18.0"},
				{Name: "manager", Image: "us-docker.pkg.dev/p/jobset-mirror/jobset:v0.12.0"},
			}}}}},
			want: "v0.12.0",
		},
		{
			name: "image_hint_leaf_wins_over_sidecar_before_controller",
			hint: "jobset",
			dep: &appsv1.Deployment{Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{
				{Name: "kube-rbac-proxy", Image: "us-docker.pkg.dev/p/jobset-mirror/kube-rbac-proxy:v0.18.0"},
				{Name: "controller", Image: "us-docker.pkg.dev/p/jobset-mirror/jobset:v0.11.5"},
			}}}}},
			want: "v0.11.5",
		},
		{
			name: "image_hint_leaf_wins_over_sidecar_after_controller",
			hint: "jobset",
			dep: &appsv1.Deployment{Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{
				{Name: "controller", Image: "us-docker.pkg.dev/p/jobset-mirror/jobset-controller:v0.11.5"},
				{Name: "kube-rbac-proxy", Image: "us-docker.pkg.dev/p/jobset-mirror/kube-rbac-proxy:v0.18.0"},
			}}}}},
			want: "v0.11.5",
		},
		{
			name: "digest_only_falls_back_to_deployment_label",
			hint: "jobset",
			dep: &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{appVersionLabel: "v0.12.0"}},
				Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{
					{Name: "manager", Image: "registry.k8s.io/jobset/jobset@sha256:abcdef"},
				}}}},
			},
			want: "v0.12.0",
		},
		{
			name: "digest_only_falls_back_to_pod_template_label",
			hint: "kueue",
			dep: &appsv1.Deployment{
				Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{appVersionLabel: "v0.16.1"}},
					Spec: corev1.PodSpec{Containers: []corev1.Container{
						{Name: "manager", Image: "registry.k8s.io/kueue/kueue@sha256:abcdef"},
					}},
				}},
			},
			want: "v0.16.1",
		},
		{
			name: "image_tag_is_primary_over_version_label",
			hint: "jobset",
			dep: &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{appVersionLabel: "v0.10.0"}},
				Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{
					{Name: "manager", Image: "registry.k8s.io/jobset/jobset:v0.12.1"},
				}}}},
			},
			want: "v0.12.1",
		},
		{
			name: "digest_only_without_label_errors",
			hint: "jobset",
			dep: &appsv1.Deployment{Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{
				{Name: "manager", Image: "registry.k8s.io/jobset/jobset@sha256:abcdef"},
			}}}}},
			wantErr: "no tag found",
		},
		{
			name: "no_hint_falls_back_to_first_container",
			hint: "",
			dep: &appsv1.Deployment{Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{
				{Name: "custom", Image: "registry.example.com/ctrl:v1.2.3"},
			}}}}},
			want: "v1.2.3",
		},
		{
			name: "container_name_hint_wins_over_sidecar",
			hint: "jobset",
			dep: &appsv1.Deployment{Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{
				{Name: "istio-proxy", Image: "docker.io/istio/proxyv2:1.22.0"},
				{Name: "jobset", Image: "registry.example.com/custom/ctrl:v0.12.0"},
			}}}}},
			want: "v0.12.0",
		},
		{
			name: "multi_container_unmatched_avoids_sidecar_and_uses_label",
			hint: "jobset",
			dep: &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{appVersionLabel: "v0.12.0"}},
				Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{
					{Name: "istio-proxy", Image: "docker.io/istio/proxyv2:1.22.0"},
					{Name: "controller", Image: "registry.example.com/custom/ctrl:v0.9.9"},
				}}}},
			},
			want: "v0.12.0",
		},
		{
			name: "multi_container_unmatched_without_label_errors_instead_of_picking_sidecar",
			hint: "jobset",
			dep: &appsv1.Deployment{Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{
				{Name: "istio-proxy", Image: "docker.io/istio/proxyv2:1.22.0"},
				{Name: "controller", Image: "registry.example.com/custom/ctrl:v0.9.9"},
			}}}}},
			wantErr: "no controller image matched",
		},
		{
			name: "no_hint_multi_container_does_not_pick_sidecar",
			hint: "",
			dep: &appsv1.Deployment{Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{
				{Name: "istio-proxy", Image: "docker.io/istio/proxyv2:1.22.0"},
				{Name: "controller", Image: "registry.example.com/ctrl:v1.2.3"},
			}}}}},
			wantErr: "no controller image matched",
		},
		{
			name: "mirrored_repo_prefix_does_not_pick_sidecar_and_uses_label",
			hint: "kueue",
			dep: &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{appVersionLabel: "v0.13.4"}},
				Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{
					{Name: "kube-rbac-proxy", Image: "us-docker.pkg.dev/p/kueue-mirror/kube-rbac-proxy:v0.18.0"},
					{Name: "controller", Image: "us-docker.pkg.dev/p/kueue-mirror/controller:v0.13.4"},
				}}}},
			},
			want: "v0.13.4",
		},
		{
			name: "mirrored_repo_prefix_without_label_errors_instead_of_picking_sidecar",
			hint: "kueue",
			dep: &appsv1.Deployment{Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{
				{Name: "kube-rbac-proxy", Image: "us-docker.pkg.dev/p/kueue-mirror/kube-rbac-proxy:v0.18.0"},
				{Name: "controller", Image: "us-docker.pkg.dev/p/kueue-mirror/controller:v0.13.4"},
			}}}}},
			wantErr: "no controller image matched",
		},
		{
			name: "single_container_unmatched_still_extracts_tag",
			hint: "jobset",
			dep: &appsv1.Deployment{Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{
				{Name: "controller", Image: "registry.example.com/custom/ctrl:v0.12.0"},
			}}}}},
			want: "v0.12.0",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := ExtractControllerVersion(tc.dep, tc.hint)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("ExtractControllerVersion() err = %v, want substring %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("ExtractControllerVersion() = (%q, %v), want (%q, nil)", got, err, tc.want)
			}
		})
	}
}

func TestProbeJobSetVersionWithClient_FallbacksAndDegradation(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		kc       *k8stest.MockKubeClient
		wantVer  string
		wantGets int
	}{
		{
			name: "primary_deployment_found_no_fallback",
			kc: &k8stest.MockKubeClient{
				GetCounts: map[string]int{},
				Objects: map[string][]unstructured.Unstructured{
					"deployments": {testJobSetDeploymentObject(jobSetControllerManagerName, "registry.k8s.io/jobset/jobset:v0.12.0", nil, nil)},
				},
			},
			wantVer: "v0.12.0", wantGets: 1,
		},
		{
			name: "helm_fallback_only_on_404",
			kc: &k8stest.MockKubeClient{
				GetCounts: map[string]int{},
				Objects: map[string][]unstructured.Unstructured{
					"deployments": {testJobSetDeploymentObject(jobSetHelmControllerName, "registry.k8s.io/jobset/jobset:v0.11.0", nil, nil)},
				},
			},
			wantVer: "v0.11.0", wantGets: 2,
		},
		{
			name: "403_degrades_without_helm_fallback",
			kc: &k8stest.MockKubeClient{
				GetCounts: map[string]int{},
				GetErrs: map[string]error{
					"deployments/jobset-system/" + jobSetControllerManagerName: apierrors.NewForbidden(DeploymentGVR.GroupResource(), jobSetControllerManagerName, errors.New("denied")),
				},
				Objects: map[string][]unstructured.Unstructured{
					"deployments": {testJobSetDeploymentObject(jobSetHelmControllerName, "registry.k8s.io/jobset/jobset:v0.11.0", nil, nil)},
				},
			},
			wantVer: "", wantGets: 1,
		},
		{
			name: "transport_timeout_degrades_without_helm_fallback",
			kc: &k8stest.MockKubeClient{
				GetCounts: map[string]int{},
				GetErrs: map[string]error{
					"deployments/jobset-system/" + jobSetControllerManagerName: context.DeadlineExceeded,
				},
				Objects: map[string][]unstructured.Unstructured{
					"deployments": {testJobSetDeploymentObject(jobSetHelmControllerName, "registry.k8s.io/jobset/jobset:v0.11.0", nil, nil)},
				},
			},
			wantVer: "", wantGets: 1,
		},
		{
			name: "decode_error_degrades_without_helm_fallback",
			kc: &k8stest.MockKubeClient{
				GetCounts: map[string]int{},
				Objects: map[string][]unstructured.Unstructured{
					"deployments": {
						{Object: map[string]any{
							"metadata": map[string]any{"name": jobSetControllerManagerName, "namespace": jobSetNamespace},
							"spec":     map[string]any{"replicas": "bad"},
						}},
						testJobSetDeploymentObject(jobSetHelmControllerName, "registry.k8s.io/jobset/jobset:v0.11.0", nil, nil),
					},
				},
			},
			wantVer: "", wantGets: 1,
		},
		{
			name: "empty_containers_degrades_without_helm_fallback",
			kc: &k8stest.MockKubeClient{
				GetCounts: map[string]int{},
				Objects: map[string][]unstructured.Unstructured{
					"deployments": {{Object: map[string]any{
						"apiVersion": "apps/v1",
						"kind":       "Deployment",
						"metadata":   map[string]any{"name": jobSetControllerManagerName, "namespace": jobSetNamespace},
					}}},
				},
			},
			wantVer: "", wantGets: 1,
		},
		{
			name: "digest_only_uses_version_label",
			kc: &k8stest.MockKubeClient{
				GetCounts: map[string]int{},
				Objects: map[string][]unstructured.Unstructured{
					"deployments": {testJobSetDeploymentObject(jobSetControllerManagerName, "registry.k8s.io/jobset/jobset@sha256:deadbeef", map[string]any{appVersionLabel: "v0.12.2"}, nil)},
				},
			},
			wantVer: "v0.12.2", wantGets: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := probeJobSetVersionWithClient(tc.kc)
			if got != tc.wantVer {
				t.Errorf("probeJobSetVersionWithClient() = %q, want %q", got, tc.wantVer)
			}
			if tc.kc.GetCounts["deployments"] != tc.wantGets {
				t.Errorf("deployments GET count = %d, want %d", tc.kc.GetCounts["deployments"], tc.wantGets)
			}
		})
	}
}

func TestClassifyJobSetRaw_SkipsDeploymentProbeWhenCRDMissing(t *testing.T) {
	t.Parallel()
	kc := &k8stest.MockKubeClient{GetCounts: map[string]int{}}
	c := newTestClient()
	raw, err := c.classifyJobSetRaw(kc)
	if err != nil {
		t.Fatalf("classifyJobSetRaw() err = %v", err)
	}
	if raw.crdExists || raw.depVersion != "" {
		t.Fatalf("unexpected raw probe = %+v", raw)
	}
	if got := kc.GetCounts["deployments"]; got != 0 {
		t.Errorf("deployments GET count when CRD missing = %d, want 0", got)
	}
}

type summaryScenario struct {
	name                 string
	kc                   *k8stest.MockKubeClient
	policy               AddonPolicy
	dryRun               bool
	interactive          bool
	airGapped            bool
	disableJS            bool
	disableK             bool
	scheme               LabelScheme
	computeType          string
	wantJobSet           string
	wantKueue            string
	forbidDryRunFallback bool
}

func wantAddonEnabledFromSummary(wantLine string) bool {
	return !strings.Contains(wantLine, "not installed;") && !strings.Contains(wantLine, "disabled by ")
}

func assertSummaryScenarioExtras(t *testing.T, c *Client, infoOut string, tc summaryScenario) {
	t.Helper()
	wantJS := wantAddonEnabledFromSummary(tc.wantJobSet)
	wantK := wantAddonEnabledFromSummary(tc.wantKueue)
	if c.JobSetEnabled() != wantJS || c.KueueEnabled() != wantK {
		t.Errorf("enabled = (JobSet=%v, Kueue=%v), want (JobSet=%v, Kueue=%v)",
			c.JobSetEnabled(), c.KueueEnabled(), wantJS, wantK)
	}
	if tc.forbidDryRunFallback && strings.Contains(infoOut, "continuing with installed Kubernetes APIs") {
		t.Errorf("unexpected dry-run fallback message in info logs:\n%s", infoOut)
	}
}

func runAddonSummaryScenario(t *testing.T, tc summaryScenario) {
	t.Helper()
	t.Setenv(DisableJobSetEnvVar, "")
	t.Setenv(DisableKueueEnvVar, "")
	t.Setenv(shell.AirGappedEnvVar, "")
	if tc.disableJS {
		t.Setenv(DisableJobSetEnvVar, "1")
	}
	if tc.disableK {
		t.Setenv(DisableKueueEnvVar, "1")
	}
	if tc.airGapped {
		t.Setenv(shell.AirGappedEnvVar, "true")
	}
	c := newMockedTestClient(k8stest.NewMockExecutor(nil))
	c.KubeClient = tc.kc
	c.IsInteractiveFunc = func() bool { return tc.interactive }
	if tc.scheme != "" {
		c.Inventory = &Inventory{LabelScheme: tc.scheme}
	}
	probeCalls := 0
	c.Connectivity = &ConnectivityChecker{
		Getenv: os.Getenv,
		Probe: func(context.Context) bool {
			probeCalls++
			return true
		},
	}
	snap, restore := logging.CaptureForTesting(t)
	defer restore()

	err := c.resolveClusterAddons(&orchestrator.JobDefinition{ClusterName: "test", ComputeType: tc.computeType}, tc.dryRun, tc.policy)
	if err != nil {
		t.Fatalf("resolveClusterAddons() unexpected err = %v", err)
	}
	if tc.dryRun && probeCalls != 0 {
		t.Errorf("dry-run triggered %d GitHub connectivity probes, want 0", probeCalls)
	}
	infoOut, _ := snap()
	k8stest.AssertAddonSummaryLines(t, infoOut, tc.wantJobSet, tc.wantKueue)
	assertSummaryScenarioExtras(t, c, infoOut, tc)
}

func testInstalledAddonsKC(jsDepName, jsImg, kueueVer string) *k8stest.MockKubeClient {
	return &k8stest.MockKubeClient{
		Namespace: "default",
		Objects: map[string][]unstructured.Unstructured{
			"customresourcedefinitions": {testCRDObject(jobSetCRDName), testCRDObject(KueueCRDName)},
			"services":                  {testServiceObject(jobSetNamespace, jobSetWebhookServiceName)},
			"endpointslices": {
				testEndpointSliceObject(jobSetNamespace, jobSetWebhookServiceName, true, "10.0.0.1"),
				testEndpointSliceObject(kueueNamespace, kueueWebhookService, true, "10.0.0.2"),
			},
			"deployments": {
				testJobSetDeploymentObject(jsDepName, jsImg, nil, nil),
				testKueueDeploymentObject(kueueVer, 1, 1),
			},
		},
		FilterLabels: true,
	}
}

func TestResolveClusterAddons_SummaryLogsMatrix(t *testing.T) {
	gkePolicy := AddonPolicy{AutoInstallNonInteractive: true, UpgradeOutdatedKueue: true}
	for _, tc := range []summaryScenario{
		{
			name:       "both_installed_with_versions",
			kc:         testInstalledAddonsKC(jobSetControllerManagerName, "registry.k8s.io/jobset/jobset:v0.12.0", "v0.16.1"),
			wantJobSet: "JobSet: v0.12.0 (installed)",
			wantKueue:  "Kueue: v0.16.1 (installed)",
		},
		{
			name:       "jobset_helm_fallback_installed",
			kc:         testInstalledAddonsKC(jobSetHelmControllerName, "registry.k8s.io/jobset/jobset:v0.11.0", "v0.15.2"),
			wantJobSet: "JobSet: v0.11.0 (installed)",
			wantKueue:  "Kueue: v0.15.2 (installed)",
		},
		{
			name: "digest_pinned_deployments_use_version_label_fallback",
			kc: &k8stest.MockKubeClient{
				Namespace: "default",
				Objects: map[string][]unstructured.Unstructured{
					"customresourcedefinitions": {testCRDObject(jobSetCRDName), testCRDObject(KueueCRDName)},
					"services":                  {testServiceObject(jobSetNamespace, jobSetWebhookServiceName)},
					"endpointslices": {
						testEndpointSliceObject(jobSetNamespace, jobSetWebhookServiceName, true, "10.0.0.1"),
						testEndpointSliceObject(kueueNamespace, kueueWebhookService, true, "10.0.0.2"),
					},
					"deployments": {
						testJobSetDeploymentObject(jobSetControllerManagerName, "registry.k8s.io/jobset/jobset@sha256:1111", map[string]any{appVersionLabel: "v0.12.0"}, nil),
						{Object: map[string]any{
							"apiVersion": "apps/v1",
							"kind":       "Deployment",
							"metadata": map[string]any{
								"name":       kueueControllerDeployment,
								"namespace":  kueueNamespace,
								"generation": int64(1),
								"labels":     map[string]any{appVersionLabel: "v0.16.1"},
							},
							"spec": map[string]any{
								"replicas": int64(1),
								"template": map[string]any{
									"spec": map[string]any{
										"containers": []any{map[string]any{
											"name":  "manager",
											"image": "registry.k8s.io/kueue/kueue@sha256:2222",
										}},
									},
								},
							},
							"status": map[string]any{
								"observedGeneration": int64(1),
								"replicas":           int64(1),
								"updatedReplicas":    int64(1),
								"availableReplicas":  int64(1),
							},
						}},
					},
				},
				FilterLabels: true,
			},
			wantJobSet: "JobSet: v0.12.0 (installed)",
			wantKueue:  "Kueue: v0.16.1 (installed)",
		},
		{
			name: "crd_403_preserves_readable_deployment_version",
			kc: &k8stest.MockKubeClient{
				Namespace: "default",
				Objects: map[string][]unstructured.Unstructured{
					"services": {testServiceObject(jobSetNamespace, jobSetWebhookServiceName)},
					"endpointslices": {
						testEndpointSliceObject(jobSetNamespace, jobSetWebhookServiceName, true, "10.0.0.1"),
						testEndpointSliceObject(kueueNamespace, kueueWebhookService, true, "10.0.0.2"),
					},
					"deployments": {
						testJobSetDeploymentObject(jobSetControllerManagerName, "registry.k8s.io/jobset/jobset:v0.12.0", nil, nil),
						testKueueDeploymentObject("v0.16.1", 1, 1),
					},
				},
				GetErrs: map[string]error{
					"customresourcedefinitions": apierrors.NewForbidden(CRDGVR.GroupResource(), "crd", errors.New("denied")),
				},
				APIGroups: map[string]bool{
					"jobset.x-k8s.io": true,
					KueueAPIGroup:     true,
				},
				FilterLabels: true,
			},
			wantJobSet: "JobSet: v0.12.0 (installed)",
			wantKueue:  "Kueue: v0.16.1 (installed)",
		},
		{
			name: "installed_version_unknown_on_403",
			kc: &k8stest.MockKubeClient{
				Namespace: "default",
				Objects: map[string][]unstructured.Unstructured{
					"customresourcedefinitions": {testCRDObject(jobSetCRDName), testCRDObject(KueueCRDName)},
					"services":                  {testServiceObject(jobSetNamespace, jobSetWebhookServiceName)},
					"endpointslices": {
						testEndpointSliceObject(jobSetNamespace, jobSetWebhookServiceName, true, "10.0.0.1"),
						testEndpointSliceObject(kueueNamespace, kueueWebhookService, true, "10.0.0.2"),
					},
				},
				GetErrs: map[string]error{
					"deployments": apierrors.NewForbidden(DeploymentGVR.GroupResource(), "dep", errors.New("denied")),
				},
				APIGroups: map[string]bool{
					KueueAPIGroup: true,
				},
				FilterLabels: true,
			},
			wantJobSet: "JobSet: installed, version unknown",
			wantKueue:  "Kueue: installed, version unknown",
		},
		{
			name: "jobset_deployment_transport_err_degrades_to_version_unknown",
			kc: &k8stest.MockKubeClient{
				Namespace: "default",
				Objects: map[string][]unstructured.Unstructured{
					"customresourcedefinitions": {testCRDObject(jobSetCRDName), testCRDObject(KueueCRDName)},
					"services":                  {testServiceObject(jobSetNamespace, jobSetWebhookServiceName)},
					"endpointslices": {
						testEndpointSliceObject(jobSetNamespace, jobSetWebhookServiceName, true, "10.0.0.1"),
						testEndpointSliceObject(kueueNamespace, kueueWebhookService, true, "10.0.0.2"),
					},
					"deployments": {testKueueDeploymentObject("v0.15.2", 1, 1)},
				},
				GetErrs: map[string]error{
					"deployments/jobset-system/" + jobSetControllerManagerName: errors.New("i/o timeout"),
				},
				FilterLabels: true,
			},
			wantJobSet: "JobSet: installed, version unknown",
			wantKueue:  "Kueue: v0.15.2 (installed)",
		},
		{
			name:       "disabled_by_env_vars",
			kc:         &k8stest.MockKubeClient{Namespace: "default"},
			disableJS:  true,
			disableK:   true,
			wantJobSet: "JobSet: disabled by GCLUSTER_DISABLE_JOBSET",
			wantKueue:  "Kueue: disabled by GCLUSTER_DISABLE_KUEUE",
		},
		{
			name:       "missing_noninteractive_k8s_continues_without",
			kc:         &k8stest.MockKubeClient{Namespace: "default"},
			wantJobSet: "JobSet: not installed; continuing without JobSet",
			wantKueue:  "Kueue: not installed; continuing without Kueue",
		},
		{
			name:                 "dryrun_gke_noninteractive_would_install",
			kc:                   &k8stest.MockKubeClient{Namespace: "default"},
			policy:               gkePolicy,
			dryRun:               true,
			wantJobSet:           "JobSet: " + DefaultJobSetVersion + " (would install)",
			wantKueue:            "Kueue: " + DefaultKueueVersion + " (would install)",
			forbidDryRunFallback: true,
		},
		{
			name:        "dryrun_gke_interactive_outdated_kueue_would_upgrade",
			kc:          testInstalledAddonsKC(jobSetControllerManagerName, "registry.k8s.io/jobset/jobset:v0.12.0", "v0.13.4"),
			policy:      gkePolicy,
			dryRun:      true,
			interactive: true,
			wantJobSet:  "JobSet: v0.12.0 (installed)",
			wantKueue:   "Kueue: v0.13.4 -> " + DefaultKueueVersion + " (would upgrade)",
		},
		{
			name:       "dryrun_gke_noninteractive_outdated_kueue_keeps_installed",
			kc:         testInstalledAddonsKC(jobSetControllerManagerName, "registry.k8s.io/jobset/jobset:v0.12.0", "v0.13.4"),
			policy:     gkePolicy,
			dryRun:     true,
			wantJobSet: "JobSet: v0.12.0 (installed)",
			wantKueue:  "Kueue: v0.13.4 (installed)",
		},
		{
			name: "dryrun_gke_digest_pinned_outdated_kueue_label_would_upgrade",
			kc: &k8stest.MockKubeClient{
				Namespace: "default",
				Objects: map[string][]unstructured.Unstructured{
					"customresourcedefinitions": {testCRDObject(jobSetCRDName), testCRDObject(KueueCRDName)},
					"services":                  {testServiceObject(jobSetNamespace, jobSetWebhookServiceName)},
					"endpointslices": {
						testEndpointSliceObject(jobSetNamespace, jobSetWebhookServiceName, true, "10.0.0.1"),
						testEndpointSliceObject(kueueNamespace, kueueWebhookService, true, "10.0.0.2"),
					},
					"deployments": {
						testJobSetDeploymentObject(jobSetControllerManagerName, "registry.k8s.io/jobset/jobset:v0.12.0", nil, nil),
						{Object: map[string]any{
							"apiVersion": "apps/v1",
							"kind":       "Deployment",
							"metadata": map[string]any{
								"name":      kueueControllerDeployment,
								"namespace": kueueNamespace,
								"labels":    map[string]any{appVersionLabel: "v0.13.4"},
							},
							"spec": map[string]any{
								"template": map[string]any{
									"spec": map[string]any{
										"containers": []any{map[string]any{
											"name":  "manager",
											"image": "registry.k8s.io/kueue/kueue@sha256:2222",
										}},
									},
								},
							},
						}},
					},
				},
				FilterLabels: true,
			},
			policy:      gkePolicy,
			dryRun:      true,
			interactive: true,
			wantJobSet:  "JobSet: v0.12.0 (installed)",
			wantKueue:   "Kueue: v0.13.4 -> " + DefaultKueueVersion + " (would upgrade)",
		},
		{
			name: "dryrun_gke_dynamic_slicing_blocks_kueue_would_install",
			kc:   &k8stest.MockKubeClient{Namespace: "default"},
			policy: AddonPolicy{
				AutoInstallNonInteractive: true,
				UpgradeOutdatedKueue:      true,
				BlockKueueMutation:        true,
			},
			dryRun:     true,
			wantJobSet: "JobSet: " + DefaultJobSetVersion + " (would install)",
			wantKueue:  "Kueue: not installed; continuing without Kueue",
		},
		{
			name: "dryrun_gke_dynamic_slicing_blocks_kueue_would_upgrade",
			kc:   testInstalledAddonsKC(jobSetControllerManagerName, "registry.k8s.io/jobset/jobset:v0.12.0", "v0.13.4"),
			policy: AddonPolicy{
				AutoInstallNonInteractive: true,
				UpgradeOutdatedKueue:      true,
				BlockKueueMutation:        true,
			},
			dryRun:      true,
			interactive: true,
			wantJobSet:  "JobSet: v0.12.0 (installed)",
			wantKueue:   "Kueue: v0.13.4 (installed)",
		},
		{
			name:       "dryrun_gke_airgapped_keeps_outdated_and_skips_would_install",
			kc:         &k8stest.MockKubeClient{Namespace: "default", Objects: map[string][]unstructured.Unstructured{"customresourcedefinitions": {testCRDObject(KueueCRDName)}, "deployments": {testKueueDeploymentObject("v0.13.4", 1, 1)}}},
			policy:     gkePolicy,
			dryRun:     true,
			airGapped:  true,
			wantJobSet: "JobSet: not installed; continuing without JobSet",
			wantKueue:  "Kueue: v0.13.4 (installed)",
		},
		{
			name:        "dryrun_k8s_interactive_continues_without",
			kc:          &k8stest.MockKubeClient{Namespace: "default"},
			dryRun:      true,
			interactive: true,
			wantJobSet:  "JobSet: not installed; continuing without JobSet",
			wantKueue:   "Kueue: not installed; continuing without Kueue",
		},
		{
			name:       "dryrun_k8s_noninteractive_continues_without",
			kc:         &k8stest.MockKubeClient{Namespace: "default"},
			dryRun:     true,
			wantJobSet: "JobSet: not installed; continuing without JobSet",
			wantKueue:  "Kueue: not installed; continuing without Kueue",
		},
		{
			name:        "dryrun_k8s_outdated_kueue_respects_no_upgrade_policy",
			kc:          testInstalledAddonsKC(jobSetControllerManagerName, "registry.k8s.io/jobset/jobset:v0.12.0", "v0.13.4"),
			dryRun:      true,
			interactive: true,
			wantJobSet:  "JobSet: v0.12.0 (installed)",
			wantKueue:   "Kueue: v0.13.4 (installed)",
		},
		{
			name:        "dryrun_tpu_slice_bypasses_missing_kueue",
			kc:          &k8stest.MockKubeClient{Namespace: "default"},
			policy:      gkePolicy,
			dryRun:      true,
			interactive: true,
			scheme:      SchemeTPUSlice,
			computeType: "tpu7x",
			wantJobSet:  "JobSet: " + DefaultJobSetVersion + " (would install)",
			wantKueue:   "Kueue: not installed; continuing without Kueue",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runAddonSummaryScenario(t, tc)
		})
	}
}

func TestResolveClusterAddons_SummaryLogsInstallNowIdempotencyAndErrors(t *testing.T) {
	t.Setenv(DisableJobSetEnvVar, "")
	t.Setenv(DisableKueueEnvVar, "")
	t.Setenv(shell.AirGappedEnvVar, "")

	t.Run("interactive_install_emits_installed_now_and_is_idempotent", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		origInterval := jobSetWebhookPollInterval
		jobSetWebhookPollInterval = 0
		t.Cleanup(func() { jobSetWebhookPollInterval = origInterval })

		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl apply -f ":       slices.Repeat([]shell.CommandResult{{ExitCode: 0}}, 3),
			"kubectl rollout status ": slices.Repeat([]shell.CommandResult{{ExitCode: 0}}, 2),
			"kubectl delete -f ":      {{ExitCode: 0}},
		})
		c := newMockedTestClient(mockExec)
		c.KubeContext = "k8s-ctx"
		c.KubeClient = &k8stest.MockKubeClient{
			Namespace: "default",
			Objects: map[string][]unstructured.Unstructured{
				"endpointslices": {
					testEndpointSliceObject(jobSetNamespace, jobSetWebhookServiceName, true, "10.0.0.2"),
					testEndpointSliceObject(kueueNamespace, kueueWebhookService, true, "10.0.0.3"),
				},
			},
			FilterLabels: true,
		}
		c.IsInteractiveFunc = func() bool { return true }
		c.PromptLineFunc = func(string) (string, bool) { return "1", true }
		c.Connectivity = &ConnectivityChecker{Getenv: func(string) string { return "" }, Probe: func(context.Context) bool { return true }}
		c.HTTPClient = &k8stest.MockHTTPClient{}
		pinTestManifestBody(c, "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: mock-manifest\n", DefaultJobSetManifestURL, DefaultKueueManifestURL)

		snap, restore := logging.CaptureForTesting(t)
		defer restore()
		if err := c.resolveClusterAddons(&orchestrator.JobDefinition{}, false, AddonPolicy{}); err != nil {
			t.Fatalf("resolveClusterAddons() err = %v", err)
		}
		assertEveryKubectlCallPinned(t, mockExec, "k8s-ctx")
		if len(mockExec.Calls) != 6 {
			t.Fatalf("first resolveClusterAddons() kubectl calls = %d (%v), want 6", len(mockExec.Calls), mockExec.Calls)
		}
		// Calling resolveClusterAddons and EmitAddonSummary again must not duplicate the 2 summary lines or re-run kubectl.
		if err := c.resolveClusterAddons(&orchestrator.JobDefinition{}, false, AddonPolicy{}); err != nil {
			t.Fatalf("second resolveClusterAddons() err = %v", err)
		}
		if len(mockExec.Calls) != 6 {
			t.Fatalf("second resolveClusterAddons() ran unexpected commands: %v", mockExec.Calls[6:])
		}
		c.EmitAddonSummary()
		infoOut, _ := snap()
		k8stest.AssertAddonSummaryLines(t, infoOut,
			"JobSet: "+DefaultJobSetVersion+" (installed now)",
			"Kueue: "+DefaultKueueVersion+" (installed now)",
		)
	})

	t.Run("error_and_cancel_emit_no_summary_lines", func(t *testing.T) {
		c := newMockedTestClient(k8stest.NewMockExecutor(nil))
		c.KubeClient = &k8stest.MockKubeClient{Namespace: "default"}
		c.IsInteractiveFunc = func() bool { return true }
		c.PromptLineFunc = func(string) (string, bool) { return "3", true }
		c.Connectivity = &ConnectivityChecker{Getenv: func(string) string { return "" }, Probe: func(context.Context) bool { return true }}

		snap, restore := logging.CaptureForTesting(t)
		defer restore()
		err := c.resolveClusterAddons(&orchestrator.JobDefinition{}, false, AddonPolicy{})
		k8stest.AssertErrContains(t, err, "canceled by user")
		infoOut, _ := snap()
		k8stest.AssertAddonSummaryLines(t, infoOut, "", "")
	})

	t.Run("reset_submission_state_allows_fresh_summary_emission", func(t *testing.T) {
		c := newMockedTestClient(k8stest.NewMockExecutor(nil))
		c.KubeClient = testInstalledAddonsKC(jobSetControllerManagerName, "registry.k8s.io/jobset/jobset:v0.12.0", "v0.16.1")
		snap, restore := logging.CaptureForTesting(t)
		defer restore()
		if err := c.resolveClusterAddons(&orchestrator.JobDefinition{}, false, AddonPolicy{}); err != nil {
			t.Fatalf("first resolveClusterAddons() err = %v", err)
		}
		c.ResetSubmissionState()
		if err := c.resolveClusterAddons(&orchestrator.JobDefinition{}, false, AddonPolicy{}); err != nil {
			t.Fatalf("second resolveClusterAddons() err = %v", err)
		}
		infoOut, _ := snap()
		if got := len(k8stest.PrefixedLogLines(infoOut, "JobSet: ")); got != 2 {
			t.Errorf("JobSet summary lines across 2 submissions = %d, want 2", got)
		}
		if got := len(k8stest.PrefixedLogLines(infoOut, "Kueue: ")); got != 2 {
			t.Errorf("Kueue summary lines across 2 submissions = %d, want 2", got)
		}
	})
}

func TestResolveClusterAddons_UpgradeAndMidFlightErrors(t *testing.T) {
	t.Setenv(DisableJobSetEnvVar, "")
	t.Setenv(DisableKueueEnvVar, "")
	t.Setenv(shell.AirGappedEnvVar, "")
	const mockBody = "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: mock-manifest\n"

	t.Run("interactive_upgrade_kueue_emits_upgraded", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		origPromptNo := shell.PromptYesNoDefaultNo
		t.Cleanup(func() { shell.PromptYesNoDefaultNo = origPromptNo })
		shell.PromptYesNoDefaultNo = func(string) bool { return true }

		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl delete " + strings.Join(kueueCRDs, ","): {{ExitCode: 0}},
			"kubectl delete crd ":                            {{ExitCode: 0}},
			"kubectl delete deployment ":                     {{ExitCode: 0}},
			"kubectl delete -f ":                             {{ExitCode: 0}},
			"kubectl apply -f ":                              slices.Repeat([]shell.CommandResult{{ExitCode: 0}}, 2),
			"kubectl rollout status ":                        {{ExitCode: 0}},
		})
		c := newMockedTestClient(mockExec)
		c.KubeContext = "k8s-ctx"
		c.KubeClient = testInstalledAddonsKC(jobSetControllerManagerName, "registry.k8s.io/jobset/jobset:v0.12.0", "v0.13.4")
		c.IsInteractiveFunc = func() bool { return true }
		c.Connectivity = &ConnectivityChecker{Getenv: func(string) string { return "" }, Probe: func(context.Context) bool { return true }}
		c.HTTPClient = &k8stest.MockHTTPClient{GetFunc: func(string) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(mockBody))}, nil
		}}
		pinTestManifestBody(c, mockBody, DefaultKueueManifestURL)

		snap, restore := logging.CaptureForTesting(t)
		defer restore()
		if err := c.resolveClusterAddons(&orchestrator.JobDefinition{}, false, AddonPolicy{UpgradeOutdatedKueue: true}); err != nil {
			t.Fatalf("resolveClusterAddons(upgrade) err = %v", err)
		}
		assertEveryKubectlCallPinned(t, mockExec, "k8s-ctx")
		if len(mockExec.Calls) != 7 {
			t.Fatalf("resolveClusterAddons(upgrade) kubectl calls = %d (%v), want 7", len(mockExec.Calls), mockExec.Calls)
		}
		infoOut, _ := snap()
		k8stest.AssertAddonSummaryLines(t, infoOut,
			"JobSet: v0.12.0 (installed)",
			"Kueue: v0.13.4 -> "+DefaultKueueVersion+" (upgraded)",
		)
	})

	t.Run("mid_flight_install_failure_leaves_unresolved_and_emits_no_summary", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)

		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl apply -f ":       slices.Repeat([]shell.CommandResult{{ExitCode: 0}}, 2),
			"kubectl rollout status ": {{ExitCode: 0}},
			"kubectl delete -f ":      {{ExitCode: 0}},
		})
		c := newMockedTestClient(mockExec)
		c.KubeContext = "k8s-ctx"
		c.KubeClient = &k8stest.MockKubeClient{
			Namespace:    "default",
			Objects:      map[string][]unstructured.Unstructured{"endpointslices": {testEndpointSliceObject(kueueNamespace, kueueWebhookService, true, "10.0.0.3")}},
			FilterLabels: true,
		}
		c.IsInteractiveFunc = func() bool { return true }
		c.PromptLineFunc = func(string) (string, bool) { return "1", true }
		c.Connectivity = &ConnectivityChecker{Getenv: func(string) string { return "" }, Probe: func(context.Context) bool { return true }}
		c.HTTPClient = &k8stest.MockHTTPClient{GetFunc: func(u string) (*http.Response, error) {
			if u == DefaultKueueManifestURL {
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(mockBody))}, nil
			}
			return nil, errors.New("simulated jobset download failure")
		}}
		pinTestManifestBody(c, mockBody, DefaultKueueManifestURL)

		snap, restore := logging.CaptureForTesting(t)
		defer restore()
		err := c.resolveClusterAddons(&orchestrator.JobDefinition{}, false, AddonPolicy{})
		k8stest.AssertErrContains(t, err, "simulated jobset download failure")
		assertEveryKubectlCallPinned(t, mockExec, "k8s-ctx")
		if len(mockExec.Calls) != 4 {
			t.Fatalf("mid-flight install kubectl calls = %d (%v), want 4", len(mockExec.Calls), mockExec.Calls)
		}
		if c.Addons.Resolved {
			t.Errorf("c.Addons.Resolved = true after mid-flight install failure, want false")
		}
		infoOut, _ := snap()
		k8stest.AssertAddonSummaryLines(t, infoOut, "", "")
	})
}

func TestFormatAddonSummaryLine_Fallbacks(t *testing.T) {
	t.Parallel()
	if got := formatAddonSummaryLine("JobSet", DisableJobSetEnvVar, AddonStatus{}); got != "JobSet: installed, version unknown" {
		t.Errorf("unknown outcome = %q", got)
	}
	if got := formatAddonSummaryLine("Kueue", DisableKueueEnvVar, AddonStatus{Outcome: AddonOutcomeUpgraded, Version: "v0.15.2"}); got != "Kueue: v0.15.2 (upgraded)" {
		t.Errorf("upgraded without prevVersion = %q", got)
	}
	plan := AddonPlan{Kueue: AddonStatus{Outcome: AddonOutcomeWouldUpgrade, PrevVersion: "v0.13.4", Version: "v0.15.2"}}
	plan.MarkKueueUpgraded("v0.16.0")
	if plan.Kueue.PrevVersion != "v0.13.4" || plan.Kueue.Version != "v0.16.0" || plan.Kueue.Outcome != AddonOutcomeUpgraded {
		t.Errorf("MarkKueueUpgraded preserved wrong status: %+v", plan.Kueue)
	}
}

func TestMissingPermissions_ViaCheckAccess(t *testing.T) {
	t.Parallel()
	t.Run("all allowed returns empty without kubectl", func(t *testing.T) {
		mockExec := k8stest.NewMockExecutor(nil)
		orc := newMockedTestClient(mockExec)
		kc := &k8stest.MockKubeClient{}
		orc.KubeClient = kc
		got, err := orc.missingPermissions(addonInstallPermissionChecks)
		if err != nil || len(got) != 0 {
			t.Errorf("missingPermissions() = (%v, %v), want (nil, nil)", got, err)
		}
		if len(kc.AccessChecks) != len(addonInstallPermissionChecks) || len(mockExec.Calls) != 0 {
			t.Errorf("checks=%d calls=%v, want %d checks and 0 kubectl calls", len(kc.AccessChecks), mockExec.Calls, len(addonInstallPermissionChecks))
		}
	})

	t.Run("CheckAccess error fails fast without running remaining checks", func(t *testing.T) {
		boom := errors.New("apiserver timeout")
		kc := &k8stest.MockKubeClient{
			CheckAccessFunc: func(context.Context, string, string, string, string) (bool, error) {
				return false, boom
			},
		}
		orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
		orc.KubeClient = kc
		got, err := orc.missingPermissions(addonInstallPermissionChecks)
		if !errors.Is(err, boom) || !strings.Contains(err.Error(), "'create namespaces'") {
			t.Errorf("missingPermissions(error) err = %v, want wrapped %v for 'create namespaces'", err, boom)
		}
		if len(got) != 0 || len(kc.AccessChecks) != 1 {
			t.Errorf("missingPermissions(error) got=%v checks=%d, want empty and 1 check", got, len(kc.AccessChecks))
		}
	})

	t.Run("uninitialized KubeClient fails fast", func(t *testing.T) {
		initErr := errors.New("unreadable kubeconfig")
		orc := newTestClient(func(o *Client) {
			o.KubeContext = "broken-ctx"
			o.KubeconfigLoader = func() (*clientcmdapi.Config, error) { return nil, initErr }
		})
		got, err := orc.missingPermissions(addonInstallPermissionChecks)
		if !errors.Is(err, initErr) || len(got) != 0 {
			t.Errorf("missingPermissions(initErr) = (%v, %v), want (nil, wrapped %v)", got, err, initErr)
		}
	})
}

func TestCheckJobSetInstallPermissions_VerificationErrorFailsFast(t *testing.T) {
	t.Parallel()
	t.Run("CheckAccess error", func(t *testing.T) {
		boom := errors.New("apiserver timeout")
		kc := &k8stest.MockKubeClient{
			CheckAccessFunc: func(context.Context, string, string, string, string) (bool, error) {
				return false, boom
			},
		}
		orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
		orc.KubeClient = kc
		err := orc.checkJobSetInstallPermissions()
		if !errors.Is(err, boom) || len(kc.AccessChecks) != 1 {
			t.Fatalf("err=%v checks=%d, want wrapped %v after 1 check", err, len(kc.AccessChecks), boom)
		}
		assertContainsAll(t, err.Error(), []string{"failed to verify RBAC permissions to install JobSet", "'create namespaces'"}, []string{"missing RBAC permissions"})
	})

	t.Run("KubeClient init error", func(t *testing.T) {
		initErr := errors.New("unreadable kubeconfig")
		orc := newTestClient(func(o *Client) {
			o.KubeContext = "broken-ctx"
			o.KubeconfigLoader = func() (*clientcmdapi.Config, error) { return nil, initErr }
		})
		err := orc.checkJobSetInstallPermissions()
		if !errors.Is(err, initErr) {
			t.Fatalf("err=%v, want wrapped %v", err, initErr)
		}
		assertContainsAll(t, err.Error(), []string{"failed to verify RBAC permissions to install JobSet"}, []string{"missing RBAC permissions"})
	})
}
