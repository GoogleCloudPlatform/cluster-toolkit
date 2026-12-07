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
	"cmp"
	"context"
	"errors"
	"fmt"
	"hpc-toolkit/pkg/orchestrator/k8s"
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

	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/shell"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

func TestCleanAndProcessManifests(t *testing.T) {
	orc := &GKEOrchestrator{}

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

func TestValidateClusterState_TargetNamespaceValidation(t *testing.T) {
	mockExec := &mockExecutor{
		executeCommandFunc: func(name string, args ...string) shell.CommandResult {
			return shell.CommandResult{ExitCode: 0}
		},
	}

	var validated []string
	// The kubeconfig namespace deliberately differs from --gke-namespace so the
	// test proves the seeded namespace (not the kubeconfig one) is validated.
	kube := &countingKubeClient{MockKubeClient: MockKubeClient{
		Namespace: "kube-ctx-ns",
		GetFunc: func(gvr schema.GroupVersionResource, _, name string) (*unstructured.Unstructured, error) {
			if gvr == namespaceGVR {
				validated = append(validated, name)
			}
			return nil, apierrors.NewNotFound(gvr.GroupResource(), name)
		},
	}}
	orc := &GKEOrchestrator{
		executor:         mockExec,
		kubeClient:       kube,
		kubeconfigLoader: staticLoader(clientcmdapi.NewConfig()),
	}

	job := &orchestrator.JobDefinition{
		ClusterName:     "test-cluster",
		ClusterLocation: "us-central1-a",
		ProjectID:       "test-project",
		GKENamespace:    "nonexistent-ns",
	}
	orc.namespace = job.GKENamespace // as done at the top of SubmitJob

	err := orc.ValidateClusterState(job)
	if err == nil {
		t.Fatal("expected ValidateClusterState to fail when namespace validation fails, got nil")
	}

	expectedErr := `target namespace "nonexistent-ns" does not exist on GKE cluster "test-cluster"`
	if !strings.Contains(err.Error(), expectedErr) {
		t.Errorf("expected error to contain %q, got: %v", expectedErr, err)
	}
	if len(validated) != 1 || validated[0] != "nonexistent-ns" {
		t.Errorf("validated namespaces = %v, want [nonexistent-ns]", validated)
	}
	if kube.calls != 0 {
		t.Errorf("kubeconfig namespace lookup should be skipped when --gke-namespace is set, got %d calls", kube.calls)
	}
}

const (
	jobSetSelectorCmd     = "kubectl get service jobset-webhook-service -n jobset-system -o jsonpath={.spec.selector} --request-timeout=10s"
	jobSetPodsCmd         = "kubectl get pods -n jobset-system -o json --request-timeout=10s"
	jobSetRolloutCmd      = "kubectl rollout status deployment/jobset-controller-manager -n jobset-system --timeout=600s"
	jobSetApplyCmd        = "kubectl apply -f"
	authCanICreateCmd     = "kubectl auth can-i create"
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
}

var (
	kubePresent       = kubeGetResult{present: true}
	kubeAbsent        = kubeGetResult{}
	kubeForbidden     = kubeGetResult{err: apierrors.NewForbidden(crdGVR.GroupResource(), jobSetCRDName, errors.New("access denied"))}
	kubeUnreachable   = kubeGetResult{err: errors.New("api server error: Unable to connect to the server")}
	kubeReadyEP       = kubeListResult{items: []unstructured.Unstructured{testEndpointSliceObject(jobSetNamespace, jobSetWebhookServiceName, true, "10.0.0.1")}}
	kubeNotReadyEP    = kubeListResult{items: []unstructured.Unstructured{testEndpointSliceObject(jobSetNamespace, jobSetWebhookServiceName, false, "10.0.0.1")}}
	kubeEmptyEP       = kubeListResult{}
	kubeForbiddenEP   = kubeListResult{err: apierrors.NewForbidden(endpointSliceGVR.GroupResource(), jobSetWebhookServiceName, errors.New("access denied"))}
	kubeUnreachableEP = kubeListResult{err: errors.New("api server error: Unable to connect to the server")}
	kubeMalformedEP   = kubeListResult{items: []unstructured.Unstructured{{Object: map[string]any{"endpoints": "not-an-array"}}}}

	readForbidden  = shell.CommandResult{ExitCode: 1, Stderr: "Error from server (Forbidden): access denied"}
	commandOK      = shell.CommandResult{ExitCode: 0}
	canIYes        = shell.CommandResult{ExitCode: 0, Stdout: "yes\n"}
	legacySelector = shell.CommandResult{ExitCode: 0, Stdout: `{"control-plane":"controller-manager"}`}
	noPods         = shell.CommandResult{ExitCode: 0, Stdout: `{"items":[]}`}
)

func commandsWithPrefix(m *MockExecutor, prefix string) []string {
	var cmds []string
	for _, c := range m.calls {
		if strings.HasPrefix(c, prefix) {
			cmds = append(cmds, c)
		}
	}
	return cmds
}

func callsWithPrefix(m *MockExecutor, prefix string) int {
	return len(commandsWithPrefix(m, prefix))
}

// generatedJobSetManifest is where a fresh install in these tests writes the JobSet manifest.
func generatedJobSetManifest() string {
	return filepath.Join(os.Getenv("HOME"), ".gcluster", "generated", "jobset-"+jobSetTestKubeContext+".yaml")
}

// newJobSetTestOrchestrator wires responses into an orchestrator with no poll delay, an isolated
// home directory, a MockKubeClient backed by state, and an HTTP client and prompt that fail the
// test if JobSet manifests are downloaded or the user is prompted.
func newJobSetTestOrchestrator(t *testing.T, state *jobSetKubeState, responses map[string][]shell.CommandResult) (*GKEOrchestrator, *MockExecutor, *MockKubeClient) {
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
	kc := &MockKubeClient{
		Namespace:  "default",
		GetCounts:  map[string]int{},
		ListCounts: map[string]int{},
		GetFunc: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
			switch {
			case gvr == crdGVR && name == jobSetCRDName:
				if state.crd.err != nil {
					return nil, state.crd.err
				}
				if state.crd.present {
					obj := testCRDObject(jobSetCRDName)
					return &obj, nil
				}
			case gvr == serviceGVR && ns == jobSetNamespace && name == jobSetWebhookServiceName:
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
			if gvr != endpointSliceGVR {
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

	mockExec := NewMockExecutor(responses)
	orc := newTestGKEOrchestrator(mockExec)
	orc.kubeClient = kc
	orc.kubeContext = jobSetTestKubeContext
	orc.httpClient = &mockHTTPClient{getFunc: func(url string) (*http.Response, error) {
		t.Fatalf("unexpected download of %s", url)
		return nil, nil
	}}
	return orc, mockExec, kc
}

func serveJobSetManifest(orc *GKEOrchestrator, status int, body string) {
	orc.httpClient = &mockHTTPClient{getFunc: func(url string) (*http.Response, error) {
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	}}
}

// assertNoJobSetMutation fails unless every command was a kubectl read (or starts with one of
// alsoAllowed) and nothing was streamed.
func assertNoJobSetMutation(t *testing.T, m *MockExecutor, alsoAllowed ...string) {
	t.Helper()
	allowed := append([]string{"kubectl get "}, alsoAllowed...)
	for _, c := range m.calls {
		if !slices.ContainsFunc(allowed, func(p string) bool { return strings.HasPrefix(c, p) }) {
			t.Errorf("unexpected command %q; only commands starting with %q are allowed", c, allowed)
		}
	}
	if len(m.streamCalls) != 0 {
		t.Errorf("unexpected streamed commands: %v", m.streamCalls)
	}
}

// assertEveryKubectlCallPinned fails unless every kubectl call, streamed or not, carried --context ctx.
func assertEveryKubectlCallPinned(t *testing.T, m *MockExecutor, ctx string) {
	t.Helper()
	kubectlCalls := 0
	for _, c := range slices.Concat(m.calls, m.streamCalls) {
		if strings.HasPrefix(c, "kubectl ") {
			kubectlCalls++
		}
	}
	if len(m.contexts) != kubectlCalls {
		t.Errorf("%d of %d kubectl calls carried --context; want all of them", len(m.contexts), kubectlCalls)
	}
	if kubectlCalls > 0 {
		m.assertAllKubectlPinned(t, ctx)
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
			}, map[string][]shell.CommandResult{
				"kubectl get --raw /apis/jobset.x-k8s.io": {{ExitCode: 0, Stdout: `{"kind":"APIGroup"}`}},
			})

			if err := resolveJobSetOnlyForTest(orc); err != nil {
				t.Fatalf("checkAndInstallJobSetCRD() error = %v, want nil", err)
			}
			if got := kc.GetCounts["services"]; got != tc.wantServiceCalls {
				t.Errorf("Service reads = %d, want %d", got, tc.wantServiceCalls)
			}
			if got := kc.ListCounts["endpointslices"]; got != tc.wantEndpointCalls {
				t.Errorf("EndpointSlice reads = %d, want %d", got, tc.wantEndpointCalls)
			}
			assertNoJobSetMutation(t, mockExec)
			assertEveryKubectlCallPinned(t, mockExec, jobSetTestKubeContext)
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
	assertNoJobSetMutation(t, mockExec)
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
		"this gcluster installs " + defaultJobSetVersion,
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
		name           string
		crd, service   kubeGetResult
		endpoints      []kubeListResult
		wantKubeReads  int
		wantKubectlRaw int
		want           []string
	}{
		{name: "CRD without webhook Service", crd: kubePresent, service: kubeAbsent, endpoints: []kubeListResult{kubeEmptyEP}, wantKubeReads: 3, want: crdOnly},
		{name: "unreadable CRD and missing Service", crd: kubeForbidden, service: kubeAbsent, wantKubeReads: 2, wantKubectlRaw: 1, want: crdOnly},
		{name: "webhook Service without CRD", crd: kubeAbsent, service: kubePresent, wantKubeReads: 2, want: serviceOnly},
		{name: "missing CRD and unreadable Service", crd: kubeAbsent, service: kubeForbidden, wantKubeReads: 2, wantKubectlRaw: 1, want: serviceOnly},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			orc, mockExec, kc := newJobSetTestOrchestrator(t, &jobSetKubeState{
				crd:       tc.crd,
				service:   tc.service,
				endpoints: tc.endpoints,
			}, map[string][]shell.CommandResult{
				"kubectl get --raw /apis/jobset.x-k8s.io": {{ExitCode: 0, Stdout: `{"kind":"APIGroup"}`}},
			})

			err := resolveJobSetOnlyForTest(orc)
			if err == nil {
				t.Fatal("checkAndInstallJobSetCRD() error = nil, want partial installation error")
			}
			assertContainsAll(t, err.Error(), tc.want, never)
			gotReads := kc.GetCounts["customresourcedefinitions"] + kc.GetCounts["services"] + kc.ListCounts["endpointslices"]
			if gotReads != tc.wantKubeReads {
				t.Errorf("KubeClient reads = %d, want %d (gets=%v lists=%v)", gotReads, tc.wantKubeReads, kc.GetCounts, kc.ListCounts)
			}
			if got := len(mockExec.calls); got != tc.wantKubectlRaw {
				t.Errorf("kubectl calls = %d, want %d; calls: %v", got, tc.wantKubectlRaw, mockExec.calls)
			}
			assertNoJobSetMutation(t, mockExec)
			assertEveryKubectlCallPinned(t, mockExec, jobSetTestKubeContext)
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
			assertNoJobSetMutation(t, mockExec)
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
		authCanICreateCmd: slices.Repeat([]shell.CommandResult{canIYes}, len(addonInstallPermissionChecks)),
		jobSetApplyCmd:    {commandOK},
		jobSetRolloutCmd:  {commandOK},
	}
}

func TestCheckAndInstallJobSetCRD_FreshClusterInstalls(t *testing.T) {
	orc, mockExec, _ := newJobSetTestOrchestrator(t, freshJobSetKubeState(), freshJobSetResponses())
	serveJobSetManifest(orc, http.StatusOK, testJobSetManifest)

	if err := resolveJobSetOnlyForTest(orc); err != nil {
		t.Fatalf("checkAndInstallJobSetCRD() error = %v, want nil", err)
	}
	// Every checked resource is cluster-scoped, so a namespaced RoleBinding must not count.
	wantChecks := []string{
		"kubectl auth can-i create namespaces --all-namespaces --request-timeout=10s",
		"kubectl auth can-i create customresourcedefinitions.apiextensions.k8s.io --all-namespaces --request-timeout=10s",
		"kubectl auth can-i create clusterroles.rbac.authorization.k8s.io --all-namespaces --request-timeout=10s",
		"kubectl auth can-i create clusterrolebindings.rbac.authorization.k8s.io --all-namespaces --request-timeout=10s",
		"kubectl auth can-i create mutatingwebhookconfigurations.admissionregistration.k8s.io --all-namespaces --request-timeout=10s",
		"kubectl auth can-i create validatingwebhookconfigurations.admissionregistration.k8s.io --all-namespaces --request-timeout=10s",
	}
	if got := commandsWithPrefix(mockExec, authCanICreateCmd); !slices.Equal(got, wantChecks) {
		t.Errorf("permission checks = %q, want %q", got, wantChecks)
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
	responses := freshJobSetResponses()
	canINo := shell.CommandResult{ExitCode: 1, Stdout: "no\n"}
	responses[authCanICreateCmd] = []shell.CommandResult{canIYes, canINo, canIYes, canINo, canIYes, canIYes}
	orc, mockExec, _ := newJobSetTestOrchestrator(t, freshJobSetKubeState(), responses)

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
	assertNoJobSetMutation(t, mockExec, authCanICreateCmd)
}

func TestCheckAndInstallJobSetCRD_FreshInstallFailureHints(t *testing.T) {
	const waitHint = "Later runs of gcluster will wait for the JobSet controller and will not apply the manifests again"
	tests := []struct {
		name          string
		setup         func(t *testing.T, orc *GKEOrchestrator, state *jobSetKubeState, responses map[string][]shell.CommandResult)
		wantErr       string
		wantApplyHint bool
		wantWaitHint  bool
	}{
		{
			name: "manifest download fails",
			setup: func(t *testing.T, orc *GKEOrchestrator, _ *jobSetKubeState, _ map[string][]shell.CommandResult) {
				serveJobSetManifest(orc, http.StatusInternalServerError, "")
			},
			wantErr: "received status code 500",
		},
		{
			name: "manifest is not valid YAML",
			setup: func(t *testing.T, orc *GKEOrchestrator, _ *jobSetKubeState, _ map[string][]shell.CommandResult) {
				serveJobSetManifest(orc, http.StatusOK, "kind: [unclosed")
			},
			wantErr: "failed to decode YAML document",
		},
		{
			name: "home directory is unknown",
			setup: func(t *testing.T, orc *GKEOrchestrator, _ *jobSetKubeState, _ map[string][]shell.CommandResult) {
				t.Setenv("HOME", "")
				t.Setenv("USERPROFILE", "")
			},
			wantErr: "failed to get user home directory",
		},
		{
			name: "generated manifests directory cannot be created",
			setup: func(t *testing.T, orc *GKEOrchestrator, _ *jobSetKubeState, _ map[string][]shell.CommandResult) {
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
			setup: func(t *testing.T, orc *GKEOrchestrator, _ *jobSetKubeState, _ map[string][]shell.CommandResult) {
				if err := os.MkdirAll(generatedJobSetManifest(), 0755); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: "failed to write manifests",
		},
		{
			name: "kubectl apply fails",
			setup: func(t *testing.T, orc *GKEOrchestrator, _ *jobSetKubeState, responses map[string][]shell.CommandResult) {
				responses[jobSetApplyCmd] = []shell.CommandResult{{ExitCode: 1, Stderr: "admission webhook denied the request"}}
			},
			wantErr:       "admission webhook denied the request",
			wantApplyHint: true,
		},
		{
			name: "controller rollout fails",
			setup: func(t *testing.T, orc *GKEOrchestrator, _ *jobSetKubeState, responses map[string][]shell.CommandResult) {
				responses[jobSetRolloutCmd] = []shell.CommandResult{{ExitCode: 1, Stderr: "deadline exceeded"}}
				responses[jobSetSelectorCmd] = []shell.CommandResult{legacySelector}
				responses[jobSetPodsCmd] = []shell.CommandResult{noPods}
			},
			wantErr:      "the JobSet controller did not become ready: deadline exceeded\nDiagnostics: Service jobset-system/jobset-webhook-service selects control-plane=controller-manager",
			wantWaitHint: true,
		},
		{
			name: "webhook never becomes ready",
			setup: func(t *testing.T, orc *GKEOrchestrator, state *jobSetKubeState, responses map[string][]shell.CommandResult) {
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
		if got := jobSetManifestFile(tc.kubeContext); got != tc.want {
			t.Errorf("jobSetManifestFile(%q) = %q, want %q", tc.kubeContext, got, tc.want)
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
			listErr:       apierrors.NewForbidden(endpointSliceGVR.GroupResource(), "kueue-webhook-service", errors.New("denied")),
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
			kc := &MockKubeClient{
				Objects:            map[string][]unstructured.Unstructured{"endpointslices": tc.items},
				ListErrs:           map[string]error{"endpointslices": tc.listErr},
				ListNamespaces:     map[string]string{},
				ListLabelSelectors: map[string]string{},
			}
			orc := &GKEOrchestrator{kubeClient: kc}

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
			Image: "registry.k8s.io/jobset/jobset:v0.10.1",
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
		Image: "registry.k8s.io/jobset/cert-init:v0.10.1",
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
			want: []string{"ctrl-1: CrashLoopBackOff (container manager, image registry.k8s.io/jobset/jobset:v0.10.1: back-off 5m0s restarting failed container); phase=Running, ready=false"},
		},
		{
			name: "image pull failure without a message",
			pods: []corev1.Pod{pullFailing},
			want: []string{"ctrl-2: ImagePullBackOff (container kube-rbac-proxy, image gcr.io/kubebuilder/kube-rbac-proxy:v0.13.1); phase=Pending"},
		},
		{
			name: "waiting init container is named",
			pods: []corev1.Pod{initFailing},
			want: []string{"ctrl-init: ImagePullBackOff (init container cert-init, image registry.k8s.io/jobset/cert-init:v0.10.1: Back-off pulling image); phase=Pending"},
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
	MockKubeClient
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
		orc := &GKEOrchestrator{kubeClient: kube, kubeContext: jobSetTestKubeContext}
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
			kube := &recordingKubeClient{MockKubeClient: MockKubeClient{Objects: map[string][]unstructured.Unstructured{
				existing.resource: {liveJobSetUnstructured(existing.kind, existing.name)},
			}}}
			orc := &GKEOrchestrator{kubeClient: kube, kubeContext: jobSetTestKubeContext}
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
				orc := &GKEOrchestrator{kubeClient: kube, kubeContext: jobSetTestKubeContext}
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
		orc := &GKEOrchestrator{
			kubeContext:      jobSetTestKubeContext,
			kubeconfigLoader: staticLoader(clientcmdapi.NewConfig()),
		}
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
				return &MockKubeClient{Objects: map[string][]unstructured.Unstructured{
					"deployments": {liveJobSetUnstructured("Deployment", "jobset-controller-manager")},
				}}
			},
			wantErr: "Deployment jobset-system/jobset-controller-manager already exists",
		},
		{
			name: "leftover Helm Deployment",
			newKube: func() KubeClient {
				return &MockKubeClient{Objects: map[string][]unstructured.Unstructured{
					"deployments": {liveJobSetUnstructured("Deployment", "jobset-controller")},
				}}
			},
			wantErr: "Deployment jobset-system/jobset-controller already exists",
		},
		{
			name: "webhook Service created concurrently",
			newKube: func() KubeClient {
				svcReads := 0
				return &MockKubeClient{
					GetFunc: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
						if gvr == serviceGVR && ns == jobSetNamespace && name == jobSetWebhookServiceName {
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
				return &MockKubeClient{Objects: map[string][]unstructured.Unstructured{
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
			orc, mockExec, _ := newJobSetTestOrchestrator(t, freshJobSetKubeState(), freshJobSetResponses())
			orc.kubeClient = tc.newKube()

			err := resolveJobSetOnlyForTest(orc)
			if err == nil {
				t.Fatal("checkAndInstallJobSetCRD() error = nil, want an error")
			}
			prefix := cmp.Or(tc.wantPrefix, "failed to install JobSet: ")
			assertContainsAll(t, err.Error(), []string{prefix, tc.wantErr}, []string{"apply -f"})
			assertNoJobSetMutation(t, mockExec, authCanICreateCmd)
			assertEveryKubectlCallPinned(t, mockExec, jobSetTestKubeContext)
			if _, statErr := os.Stat(generatedJobSetManifest()); !os.IsNotExist(statErr) {
				t.Errorf("os.Stat(%s) error = %v, want the manifest not to be written", generatedJobSetManifest(), statErr)
			}
		})
	}
}

func TestInitialize_LocationFallback(t *testing.T) {
	setupMockMachineConfig(t)

	mockDescribeOutput := `{
		"locations": ["us-central1-a", "us-central1-b"],
		"nodePools": [],
		"autoscaling": {}
	}`

	mockResponses := map[string][]shell.CommandResult{
		"gcloud container clusters describe my-cluster --location us-central1-a --project my-project --format=json": {
			{
				ExitCode: 1,
				Stderr:   "Resource my-cluster was not found in us-central1-a",
			},
		},
		"gcloud container clusters describe my-cluster --location us-central1 --project my-project --format=json": {
			{
				ExitCode: 0,
				Stdout:   mockDescribeOutput,
			},
		},
	}

	orc := newTestGKEOrchestrator(NewMockExecutor(mockResponses))
	job := &orchestrator.JobDefinition{
		ProjectID:       "my-project",
		ClusterName:     "my-cluster",
		ClusterLocation: "us-central1-a",
	}

	loc, err := orc.Initialize(job.ClusterName, job.ClusterLocation, job.ProjectID)
	if err != nil {
		t.Fatalf("Initialize failed: %v", err)
	}
	job.ClusterLocation = loc

	if err := orc.prepareClusterMetadata(job); err != nil {
		t.Fatalf("prepareClusterMetadata failed: %v", err)
	}
	if err := orc.ensureClusterCapacity(); err != nil {
		t.Fatalf("ensureClusterCapacity failed: %v", err)
	}

	if job.ClusterLocation != "us-central1" {
		t.Errorf("Expected job.ClusterLocation to fall back to 'us-central1', got %q", job.ClusterLocation)
	}
}

func TestInitialize_TimeoutAndExecErrors(t *testing.T) {
	primaryCmd := "gcloud container clusters describe my-cluster --location us-central1-a --project my-project --format=json"
	fallbackCmd := "gcloud container clusters describe my-cluster --location us-central1 --project my-project --format=json"

	tests := []struct {
		name          string
		mockResponses map[string][]shell.CommandResult
		wantErrSubstr string
	}{
		{
			name: "Primary describe query times out",
			mockResponses: map[string][]shell.CommandResult{
				primaryCmd: {
					{
						ExitCode: 124,
						Err:      context.DeadlineExceeded,
					},
				},
			},
			wantErrSubstr: fmt.Sprintf("timed out after %v while trying to reach GKE cluster 'my-cluster' in 'us-central1-a'", shell.DefaultCloudAPITimeout),
		},
		{
			name: "Primary describe query fails to execute",
			mockResponses: map[string][]shell.CommandResult{
				primaryCmd: {
					{
						ExitCode: -1,
						Err:      fmt.Errorf("executable file not found in $PATH"),
					},
				},
			},
			wantErrSubstr: "failed to execute gcloud: executable file not found in $PATH",
		},
		{
			name: "Fallback regional describe query times out",
			mockResponses: map[string][]shell.CommandResult{
				primaryCmd: {
					{
						ExitCode: 1,
						Stderr:   "Resource my-cluster was not found in us-central1-a",
					},
				},
				fallbackCmd: {
					{
						ExitCode: 124,
						Err:      context.DeadlineExceeded,
					},
				},
			},
			wantErrSubstr: fmt.Sprintf("timed out after %v while trying to reach GKE cluster 'my-cluster' in fallback region 'us-central1'", shell.DefaultCloudAPITimeout),
		},
		{
			name: "Fallback regional describe query fails to execute",
			mockResponses: map[string][]shell.CommandResult{
				primaryCmd: {
					{
						ExitCode: 1,
						Stderr:   "Resource my-cluster was not found in us-central1-a",
					},
				},
				fallbackCmd: {
					{
						ExitCode: -1,
						Err:      fmt.Errorf("fork/exec gcloud: resource temporarily unavailable"),
					},
				},
			},
			wantErrSubstr: "failed to execute gcloud: fork/exec gcloud: resource temporarily unavailable",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orc := newTestGKEOrchestrator(NewMockExecutor(tt.mockResponses))
			_, err := orc.Initialize("my-cluster", "us-central1-a", "my-project")
			if err == nil {
				t.Fatalf("expected Initialize to fail, got nil")
			}
			if !strings.Contains(err.Error(), tt.wantErrSubstr) {
				t.Errorf("Initialize() error = %q, want substring %q", err.Error(), tt.wantErrSubstr)
			}
		})
	}
}

// countingKubeClient wraps MockKubeClient to count GetCurrentNamespace calls.
type countingKubeClient struct {
	MockKubeClient
	calls int
}

func (c *countingKubeClient) GetCurrentNamespace(clusterName, location, projectID string) (string, error) {
	c.calls++
	return c.MockKubeClient.GetCurrentNamespace(clusterName, location, projectID)
}

func TestGetCurrentNamespace(t *testing.T) {
	tests := []struct {
		name          string
		cached        string
		kubeClient    *countingKubeClient
		want          string
		wantErr       bool
		wantKubeCalls int
		wantCached    string
	}{
		{
			name:          "cached namespace (from --gke-namespace) short-circuits kubeconfig lookup",
			cached:        "explicit-ns",
			kubeClient:    &countingKubeClient{MockKubeClient: MockKubeClient{Namespace: "kube-ns"}},
			want:          "explicit-ns",
			wantKubeCalls: 0,
			wantCached:    "explicit-ns",
		},
		{
			name:          "falls back to kubeconfig namespace and caches it",
			kubeClient:    &countingKubeClient{MockKubeClient: MockKubeClient{Namespace: "current-ns"}},
			want:          "current-ns",
			wantKubeCalls: 1,
			wantCached:    "current-ns",
		},
		{
			name:          "kubeconfig lookup failure is propagated and not cached",
			kubeClient:    &countingKubeClient{MockKubeClient: MockKubeClient{Err: fmt.Errorf("kubeclient error")}},
			wantErr:       true,
			wantKubeCalls: 1,
			wantCached:    "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := &GKEOrchestrator{kubeClient: tt.kubeClient, namespace: tt.cached}
			got, err := g.getCurrentNamespace("cluster", "us-central1", "project")
			if (err != nil) != tt.wantErr {
				t.Fatalf("getCurrentNamespace() error = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("getCurrentNamespace() = %q, want %q", got, tt.want)
			}
			if tt.kubeClient.calls != tt.wantKubeCalls {
				t.Errorf("GetCurrentNamespace calls = %d, want %d", tt.kubeClient.calls, tt.wantKubeCalls)
			}
			if g.namespace != tt.wantCached {
				t.Errorf("cached g.namespace = %q, want %q", g.namespace, tt.wantCached)
			}

			// A second call must be served from cache without another lookup.
			if !tt.wantErr {
				if _, err := g.getCurrentNamespace("cluster", "us-central1", "project"); err != nil {
					t.Fatalf("second getCurrentNamespace() error = %v", err)
				}
				if tt.kubeClient.calls != tt.wantKubeCalls {
					t.Errorf("second call triggered kubeconfig lookup: calls = %d, want %d", tt.kubeClient.calls, tt.wantKubeCalls)
				}
			}
		})
	}
}

func TestValidateNamespaceExists(t *testing.T) {
	tests := []struct {
		name          string
		namespace     string
		kubeClient    KubeClient
		wantErr       bool
		wantErrSubstr string
	}{
		{
			name:          "kubeconfig namespace lookup failure is propagated",
			namespace:     "",
			kubeClient:    &MockKubeClient{Err: fmt.Errorf("failed to initialize Kubernetes client")},
			wantErr:       true,
			wantErrSubstr: "failed to initialize Kubernetes client",
		},
		{
			name:      "namespace exists",
			namespace: "exists",
			kubeClient: &MockKubeClient{
				Namespace: "exists",
				Objects:   map[string][]unstructured.Unstructured{"namespaces": {testNamespaceObject("exists")}},
			},
			wantErr: false,
		},
		{
			name:      "explicit --gke-namespace override wins over kubeconfig namespace",
			namespace: "custom-job-ns",
			kubeClient: &MockKubeClient{
				Namespace: "default-kube-ns",
				GetFunc: func(_ schema.GroupVersionResource, _, name string) (*unstructured.Unstructured, error) {
					if name != "custom-job-ns" {
						return nil, fmt.Errorf("expected Get for custom-job-ns, got %s", name)
					}
					obj := testNamespaceObject(name)
					return &obj, nil
				},
			},
			wantErr: false,
		},
		{
			name:      "falls back to kubeconfig namespace when --gke-namespace unset",
			namespace: "",
			kubeClient: &MockKubeClient{
				Namespace: "kube-ctx-ns",
				GetFunc: func(_ schema.GroupVersionResource, _, name string) (*unstructured.Unstructured, error) {
					if name != "kube-ctx-ns" {
						return nil, fmt.Errorf("expected Get for kube-ctx-ns, got %s", name)
					}
					obj := testNamespaceObject(name)
					return &obj, nil
				},
			},
			wantErr: false,
		},
		{
			name:          "namespace does not exist",
			namespace:     "nonexistent",
			kubeClient:    &MockKubeClient{Namespace: "nonexistent"},
			wantErr:       true,
			wantErrSubstr: `target namespace "nonexistent" does not exist on GKE cluster "test-cluster"`,
		},
		{
			name:          "empty namespace",
			namespace:     "",
			kubeClient:    &MockKubeClient{ExplicitEmpty: true},
			wantErr:       true,
			wantErrSubstr: `target namespace cannot be empty for GKE cluster "test-cluster". Please pass --gke-namespace, or set a default namespace in your kubeconfig context`,
		},
		{
			name:      "403 forbidden (RBAC restricted user proceeds with warning)",
			namespace: "restricted-ns",
			kubeClient: &MockKubeClient{
				Namespace: "restricted-ns",
				GetErr:    apierrors.NewForbidden(namespaceGVR.GroupResource(), "restricted-ns", fmt.Errorf("user cannot get resource")),
			},
			wantErr: false,
		},
		{
			name:      "403 forbidden string error (RBAC restricted user proceeds with warning)",
			namespace: "restricted-string-ns",
			kubeClient: &MockKubeClient{
				Namespace: "restricted-string-ns",
				GetErr:    fmt.Errorf("Error from server (Forbidden): namespaces %q is forbidden", "restricted-string-ns"),
			},
			wantErr: false,
		},
		{
			name:      "other API error is wrapped",
			namespace: "some-ns",
			kubeClient: &MockKubeClient{
				Namespace: "some-ns",
				GetErr:    fmt.Errorf("connection refused"),
			},
			wantErr:       true,
			wantErrSubstr: `failed to verify existence of namespace "some-ns" on cluster "test-cluster": connection refused`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Mirrors SubmitJob, which seeds g.namespace from job.GKENamespace.
			orch := &GKEOrchestrator{
				kubeClient: tt.kubeClient,
				namespace:  tt.namespace,
			}

			err := orch.validateTargetNamespaceExists("test-cluster", "us-central1-a", "test-project")

			if tt.wantErr {
				if err == nil {
					t.Errorf("expected an error, but got nil")
				} else if !strings.Contains(err.Error(), tt.wantErrSubstr) {
					t.Errorf("expected error to contain %q, but got: %v", tt.wantErrSubstr, err)
				}
			} else if err != nil {
				t.Errorf("expected no error, but got: %v", err)
			}
		})
	}
}

func TestValidateMTCConfig(t *testing.T) {
	var ksaGetCalled bool
	tests := []struct {
		name          string
		job           *orchestrator.JobDefinition
		clusterDesc   gkeCluster
		dynClient     dynamic.Interface
		kubeClient    KubeClient
		wantErr       bool
		wantErrSubstr string
	}{
		{
			name: "MTC Disabled - Pass",
			job:  &orchestrator.JobDefinition{GKEMTCEnabled: false},
		},
		{
			name:          "MTC Enabled without HighScaleCheckpointing Addon - Fail",
			job:           &orchestrator.JobDefinition{GKEMTCEnabled: true, GKEMTCRamdiskDirectory: "/tmp/ramdisk"},
			wantErr:       true,
			wantErrSubstr: "HighScaleCheckpointing addon",
		},
		{
			name: "MTC Enabled with DryRunManifest - Pass without k8s client",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/tmp/ramdisk",
				DryRunManifest:         "manifest.yaml",
			},
			clusterDesc: gkeCluster{
				AddonsConfig: &gkeAddonsConfig{
					HighScaleCheckpointingConfig: &gkeHighScaleCheckpointingConfig{Enabled: true},
				},
			},
		},
		{
			name: "MTC Enabled with CheckpointConfiguration CR present - Pass",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/tmp/ramdisk",
				GKENamespace:           "custom-ns",
			},
			clusterDesc: gkeCluster{
				AddonsConfig: &gkeAddonsConfig{
					HighScaleCheckpointingConfig: &gkeHighScaleCheckpointingConfig{Enabled: true},
				},
			},
			dynClient: &mockDynamicClient{
				listFunc: func(ctx context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
					return &unstructured.UnstructuredList{
						Items: []unstructured.Unstructured{
							{Object: map[string]interface{}{"kind": "CheckpointConfiguration"}},
						},
					}, nil
				},
			},
		},
		{
			name: "MTC Enabled with CheckpointConfiguration CR missing - Fail",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/tmp/ramdisk",
				GKENamespace:           "custom-ns",
			},
			clusterDesc: gkeCluster{
				AddonsConfig: &gkeAddonsConfig{
					HighScaleCheckpointingConfig: &gkeHighScaleCheckpointingConfig{Enabled: true},
				},
			},
			dynClient: &mockDynamicClient{
				listFunc: func(ctx context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
					return &unstructured.UnstructuredList{Items: []unstructured.Unstructured{}}, nil
				},
			},
			wantErr:       true,
			wantErrSubstr: "requires a CheckpointConfiguration resource",
		},
		{
			name: "MTC Enabled with 403 Forbidden - Pass with warning",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/tmp/ramdisk",
				GKENamespace:           "restricted-ns",
			},
			clusterDesc: gkeCluster{
				AddonsConfig: &gkeAddonsConfig{
					HighScaleCheckpointingConfig: &gkeHighScaleCheckpointingConfig{Enabled: true},
				},
			},
			dynClient: &mockDynamicClient{
				listFunc: func(ctx context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
					return nil, apierrors.NewForbidden(schema.GroupResource{Resource: "checkpointconfigurations"}, "test", fmt.Errorf("forbidden"))
				},
			},
		},
		{
			name: "MTC Enabled with CheckpointConfiguration CRD Unregistered - Fail",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/tmp/ramdisk",
				GKENamespace:           "custom-ns",
			},
			clusterDesc: gkeCluster{
				AddonsConfig: &gkeAddonsConfig{
					HighScaleCheckpointingConfig: &gkeHighScaleCheckpointingConfig{Enabled: true},
				},
			},
			dynClient: &mockDynamicClient{
				listFunc: func(ctx context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
					return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "checkpointconfigurations"}, "")
				},
			},
			wantErr:       true,
			wantErrSubstr: "is not registered on the cluster",
		},
		{
			name: "MTC Enabled with generic k8s client error - Fail",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/tmp/ramdisk",
				GKENamespace:           "custom-ns",
			},
			clusterDesc: gkeCluster{
				AddonsConfig: &gkeAddonsConfig{
					HighScaleCheckpointingConfig: &gkeHighScaleCheckpointingConfig{Enabled: true},
				},
			},
			dynClient: &mockDynamicClient{
				listFunc: func(ctx context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
					return nil, fmt.Errorf("internal server error")
				},
			},
			wantErr:       true,
			wantErrSubstr: "failed to verify CheckpointConfiguration resource",
		},
		{
			name: "Dry-run without HighScaleCheckpointing addon - Fail",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/tmp/ramdisk",
				DryRunManifest:         "manifest.yaml",
			},
			wantErr:       true,
			wantErrSubstr: "enable_multi_tier_checkpointing: true",
		},
		{
			name: "CheckpointConfiguration present and legacy KSA annotation - Pass and checks KSA",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/tmp/ramdisk",
			},
			clusterDesc: gkeCluster{
				AddonsConfig: &gkeAddonsConfig{
					HighScaleCheckpointingConfig: &gkeHighScaleCheckpointingConfig{Enabled: true},
				},
			},
			dynClient: &mockDynamicClient{
				listFunc: func(ctx context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
					return &unstructured.UnstructuredList{
						Items: []unstructured.Unstructured{
							{Object: map[string]interface{}{"kind": "CheckpointConfiguration"}},
						},
					}, nil
				},
				getFunc: func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
					ksaGetCalled = true
					if name != mtcDriverKSA {
						t.Errorf("unexpected Get(%q), want %q", name, mtcDriverKSA)
					}
					ksa := &unstructured.Unstructured{Object: map[string]interface{}{}}
					ksa.SetAnnotations(map[string]string{"iam.gke.io/gcp-service-account": "node-sa@test-project.iam.gserviceaccount.com"})
					return ksa, nil
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orc := &GKEOrchestrator{
				clusterDesc:      tt.clusterDesc,
				dynClient:        tt.dynClient,
				kubeClient:       tt.kubeClient,
				kubeconfigLoader: staticLoader(clientcmdapi.NewConfig()),
			}
			err := orc.validateMTCConfig(tt.job)
			if tt.wantErr {
				if err == nil {
					t.Errorf("expected an error, but got nil")
				} else if !strings.Contains(err.Error(), tt.wantErrSubstr) {
					t.Errorf("expected error to contain %q, but got: %v", tt.wantErrSubstr, err)
				}
			} else if err != nil {
				t.Errorf("expected no error, but got: %v", err)
			}
		})
	}
	if !ksaGetCalled {
		t.Errorf("expected Get(%q) to be called", mtcDriverKSA)
	}
}

// recordingDynamicClient is a mockDynamicClient that records the resource and
// namespace of the last request.
type recordingDynamicClient struct {
	mockDynamicClient
	resource  schema.GroupVersionResource
	namespace string
}

func (r *recordingDynamicClient) Resource(gvr schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	r.resource = gvr
	return &recordingResource{mockNamespaceableResource{getFunc: r.getFunc, listFunc: r.listFunc}, r}
}

type recordingResource struct {
	mockNamespaceableResource
	client *recordingDynamicClient
}

func (r *recordingResource) Namespace(ns string) dynamic.ResourceInterface {
	r.client.namespace = ns
	return &r.mockNamespaceableResource
}

func TestLegacyMTCDriverGSA(t *testing.T) {
	const ksaNamespace, ksaName = "gke-managed-checkpointing", "gke-checkpointing-multitier-node"
	ksaGVR := schema.GroupVersionResource{Version: "v1", Resource: "serviceaccounts"}
	ksaWith := func(annotations map[string]string) *unstructured.Unstructured {
		ksa := &unstructured.Unstructured{Object: map[string]interface{}{}}
		ksa.SetAnnotations(annotations)
		return ksa
	}

	tests := []struct {
		name     string
		noClient bool
		ksa      *unstructured.Unstructured
		getErr   error
		want     string
	}{
		{
			name: "Annotated KSA returns the GSA",
			ksa:  ksaWith(map[string]string{"iam.gke.io/gcp-service-account": "node-sa@test-project.iam.gserviceaccount.com"}),
			want: "node-sa@test-project.iam.gserviceaccount.com",
		},
		{
			name: "KSA without the annotation returns empty",
			ksa:  ksaWith(map[string]string{"unrelated": "value"}),
		},
		{
			name:   "Missing KSA returns empty",
			getErr: apierrors.NewNotFound(schema.GroupResource{Resource: "serviceaccounts"}, ksaName),
		},
		{
			name:   "Forbidden returns empty",
			getErr: apierrors.NewForbidden(schema.GroupResource{Resource: "serviceaccounts"}, ksaName, fmt.Errorf("forbidden")),
		},
		{
			name:     "No usable kubeconfig returns empty",
			noClient: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orc := &GKEOrchestrator{kubeconfigLoader: staticLoader(clientcmdapi.NewConfig())}
			var gotName string
			client := &recordingDynamicClient{mockDynamicClient: mockDynamicClient{
				getFunc: func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
					gotName = name
					return tt.ksa, tt.getErr
				},
			}}
			if !tt.noClient {
				orc.dynClient = client
			}

			if got := orc.legacyMTCDriverGSA(); got != tt.want {
				t.Errorf("legacyMTCDriverGSA() = %q, want %q", got, tt.want)
			}
			if tt.noClient {
				return
			}
			if client.resource != ksaGVR || client.namespace != ksaNamespace || gotName != ksaName {
				t.Errorf("Get() targeted %v %s/%s, want %v %s/%s", client.resource, client.namespace, gotName, ksaGVR, ksaNamespace, ksaName)
			}
		})
	}
}

func TestVerifyCheckpointConfigurationCR(t *testing.T) {
	const docRemediation = "Please follow the documentation."

	tests := []struct {
		name          string
		dynClient     dynamic.Interface
		wantErr       bool
		wantErrSubstr string
	}{
		{
			name: "Success - CR exists",
			dynClient: &mockDynamicClient{
				listFunc: func(ctx context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
					return &unstructured.UnstructuredList{
						Items: []unstructured.Unstructured{
							{
								Object: map[string]interface{}{
									"metadata": map[string]interface{}{"name": "default"},
								},
							},
						},
					}, nil
				},
			},
			wantErr: false,
		},
		{
			name: "CRD Not Found - returns error",
			dynClient: &mockDynamicClient{
				listFunc: func(ctx context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
					return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "checkpointconfigurations"}, "")
				},
			},
			wantErr:       true,
			wantErrSubstr: "the CheckpointConfiguration CustomResourceDefinition (CRD) is not registered on the cluster",
		},
		{
			name: "403 Forbidden typed error - proceeds without error",
			dynClient: &mockDynamicClient{
				listFunc: func(ctx context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
					return nil, apierrors.NewForbidden(schema.GroupResource{Resource: "checkpointconfigurations"}, "", fmt.Errorf("user cannot list resource"))
				},
			},
			wantErr: false,
		},
		{
			name: "403 Forbidden string error - proceeds without error",
			dynClient: &mockDynamicClient{
				listFunc: func(ctx context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
					return nil, fmt.Errorf("Error from server (Forbidden): checkpointconfigurations.checkpointing.gke.io is forbidden")
				},
			},
			wantErr: false,
		},
		{
			name: "0 CR items - returns error",
			dynClient: &mockDynamicClient{
				listFunc: func(ctx context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
					return &unstructured.UnstructuredList{Items: []unstructured.Unstructured{}}, nil
				},
			},
			wantErr:       true,
			wantErrSubstr: "Multi-Tier Checkpointing (MTC) requires a CheckpointConfiguration resource to be deployed on the cluster",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orc := &GKEOrchestrator{
				dynClient: tt.dynClient,
			}
			err := orc.verifyCheckpointConfigurationCR(&orchestrator.JobDefinition{}, docRemediation)
			if tt.wantErr {
				if err == nil {
					t.Errorf("expected an error, but got nil")
				} else if !strings.Contains(err.Error(), tt.wantErrSubstr) {
					t.Errorf("expected error to contain %q, but got: %v", tt.wantErrSubstr, err)
				}
			} else if err != nil {
				t.Errorf("expected no error, but got: %v", err)
			}
		})
	}
}

func TestValidateClusterState_DedupesReadinessReads(t *testing.T) {
	versionProbeCalls := 0
	rolloutCalls := 0

	mock := &mockExecutor{
		executeCommandFunc: func(name string, args ...string) shell.CommandResult {
			fullCmd := name + " " + strings.Join(args, " ")
			if strings.Contains(fullCmd, "/version") {
				versionProbeCalls++
			}
			if strings.Contains(fullCmd, "kubectl rollout status") {
				rolloutCalls++
			}
			return shell.CommandResult{ExitCode: 0}
		},
	}

	kc := testHealthyAddonsKubeClient("default")
	kc.GetCounts = map[string]int{}
	kc.ListCounts = map[string]int{}
	kc.Objects["priorityclasses"] = []unstructured.Unstructured{
		testPriorityClassObject("system-node-critical"),
		testPriorityClassObject("high"),
		testPriorityClassObject("medium"),
	}
	orc := newTestGKEOrchestrator(mock)
	orc.namespace = "default"
	orc.kubeClient = kc
	job := &orchestrator.JobDefinition{
		ClusterName:       "test-cluster",
		ClusterLocation:   "us-central1-a",
		ProjectID:         "test-project",
		PriorityClassName: "high",
	}
	if err := orc.ValidateClusterState(job); err != nil {
		t.Fatalf("ValidateClusterState failed: %v", err)
	}
	if versionProbeCalls != 0 {
		t.Errorf("ValidateClusterState /version probe calls = %d, want 0 (already probed in configureKubectl)", versionProbeCalls)
	}
	if got := kc.GetCounts["deployments"]; got != 1 {
		t.Errorf("ValidateClusterState kueue deployment get calls = %d, want 1", got)
	}
	if rolloutCalls != 0 {
		t.Errorf("ValidateClusterState kueue rollout status calls = %d, want 0 when healthy", rolloutCalls)
	}
	if got := kc.ListCounts["priorityclasses"]; got != 1 {
		t.Errorf("ValidateClusterState priorityclass list calls = %d, want 1", got)
	}
	if got := kc.GetCounts["services"]; got != 0 {
		t.Errorf("ValidateClusterState services get calls = %d, want 0 (healthy JobSet uses EndpointSlices directly)", got)
	}
	if got := kc.ListCounts["endpointslices"]; got != 2 {
		t.Errorf("ValidateClusterState endpointslices list calls = %d, want 2 (1 JobSet + 1 Kueue)", got)
	}
}

func TestValidateCheckpointConfigurationCompatibility(t *testing.T) {
	oldInterval := mtcDaemonSetPollInterval
	oldTimeout := mtcDaemonSetPollTimeout
	mtcDaemonSetPollInterval = time.Millisecond
	mtcDaemonSetPollTimeout = 200 * time.Millisecond
	defer func() {
		mtcDaemonSetPollInterval = oldInterval
		mtcDaemonSetPollTimeout = oldTimeout
	}()

	tpuToleration := map[string]interface{}{
		"key":      "google.com/tpu",
		"operator": "Exists",
		"effect":   "NoSchedule",
	}
	gpuToleration := map[string]interface{}{
		"key":      "nvidia.com/gpu",
		"operator": "Equal",
		"value":    "present",
		"effect":   "NoSchedule",
	}
	gpuPool := gkeJobNodePool{
		Name: "gpu-np",
		Config: gkeNodePoolConfig{
			MachineType:  "a3-highgpu-8g",
			Accelerators: []gkeAccelerator{{AcceleratorType: "nvidia-h100-80gb", AcceleratorCount: "8"}},
		},
	}
	a3Caps := MachineTypeCap{Accelerators: []MachineAcceleratorCap{{Count: 8, Type: "nvidia-h100-80gb"}}}
	readyDaemonSet := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"metadata": map[string]interface{}{"name": "multitier-driver-uid-123"},
			"status": map[string]interface{}{
				"desiredNumberScheduled": int64(4),
				"numberReady":            int64(4),
				"updatedNumberScheduled": int64(4),
			},
		},
	}

	var transientCallCount int
	var transientAPICallCount int
	var obsGenCallCount int
	var unauthorizedCallCount int
	var noStatusCallCount int

	tests := []struct {
		name          string
		job           *orchestrator.JobDefinition
		clusterDesc   gkeCluster
		machineCaps   map[string]MachineTypeCap
		cr            *unstructured.Unstructured
		getDS         func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error)
		checkCalls    func(t *testing.T)
		wantErr       bool
		wantErrSubstr string
	}{
		{
			name: "nodeSelector instance-type mismatch fails",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "ct6e-standard-4t",
			},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": "default"},
					"spec": map[string]interface{}{
						"nodeSelector": map[string]interface{}{
							"node.kubernetes.io/instance-type": "ct5lp-hightpu-4t",
						},
						"tolerations": []interface{}{tpuToleration},
					},
				},
			},
			wantErr:       true,
			wantErrSubstr: `targets node.kubernetes.io/instance-type="ct5lp-hightpu-4t" in spec.nodeSelector, which does not match the job's machine type "ct6e-standard-4t"`,
		},
		{
			name: "nodeSelector gke-nodepool mismatch fails",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "ct6e-standard-4t",
			},
			clusterDesc: gkeCluster{
				NodePools: []gkeJobNodePool{
					{
						Name:   "tpu-np-0",
						Config: gkeNodePoolConfig{MachineType: "ct6e-standard-4t"},
					},
				},
			},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": "default"},
					"spec": map[string]interface{}{
						"nodeSelector": map[string]interface{}{
							"cloud.google.com/gke-nodepool": "other-pool",
						},
						"tolerations": []interface{}{tpuToleration},
					},
				},
			},
			wantErr:       true,
			wantErrSubstr: `targets cloud.google.com/gke-nodepool="other-pool" in spec.nodeSelector, which does not match the job's node pool "tpu-np-0"`,
		},
		{
			name: "missing TPU toleration fails",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "ct6e-standard-4t",
			},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": "default"},
					"spec":     map[string]interface{}{},
				},
			},
			wantErr:       true,
			wantErrSubstr: `is missing a toleration for taint "google.com/tpu=present:NoSchedule"`,
		},
		{
			name: "missing GPU toleration on a GPU node pool fails",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "a3-highgpu-8g",
			},
			clusterDesc: gkeCluster{NodePools: []gkeJobNodePool{gpuPool}},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": "default"},
					"spec": map[string]interface{}{
						"tolerations": []interface{}{tpuToleration},
					},
				},
			},
			wantErr:       true,
			wantErrSubstr: `is missing a toleration for taint "nvidia.com/gpu=present:NoSchedule"`,
		},
		{
			name: "missing GPU toleration for a machine type with accelerators and no node pool fails",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "a3-highgpu-8g",
			},
			machineCaps: map[string]MachineTypeCap{"a3-highgpu-8g:": a3Caps},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": "default"},
					"spec":     map[string]interface{}{},
				},
			},
			wantErr:       true,
			wantErrSubstr: `is missing a toleration for taint "nvidia.com/gpu=present:NoSchedule"`,
		},
		{
			name: "missing custom node pool taint toleration fails",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "ct6e-standard-4t",
			},
			clusterDesc: gkeCluster{
				NodePools: []gkeJobNodePool{
					{
						Name: "tpu-np-0",
						Config: gkeNodePoolConfig{
							MachineType: "ct6e-standard-4t",
							Taints: []gkeTaint{
								{Key: "dedicated", Value: "ml-team", Effect: "NoSchedule"},
							},
						},
					},
				},
			},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": "default"},
					"spec": map[string]interface{}{
						"tolerations": []interface{}{tpuToleration},
					},
				},
			},
			wantErr:       true,
			wantErrSubstr: `is missing a toleration for taint "dedicated=ml-team:NoSchedule"`,
		},
		{
			name: "multitier-driver DaemonSet not found fails after polling timeout",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "ct6e-standard-4t",
			},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{
						"name": "default",
						"uid":  "uid-123",
					},
					"spec": map[string]interface{}{
						"tolerations": []interface{}{tpuToleration},
					},
				},
			},
			getDS: func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
				return nil, apierrors.NewNotFound(schema.GroupResource{Group: "apps", Resource: "daemonsets"}, name)
			},
			wantErr:       true,
			wantErrSubstr: `the MTC CSI driver DaemonSet "multitier-driver-uid-123" was not found`,
		},
		{
			name: "multitier-driver DaemonSet desired=0 on static pool fails after polling timeout",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "ct6e-standard-4t",
			},
			clusterDesc: gkeCluster{
				NodePools: []gkeJobNodePool{
					{
						Name:             "tpu-np-0",
						InitialNodeCount: 4,
						Config:           gkeNodePoolConfig{MachineType: "ct6e-standard-4t"},
					},
				},
			},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{
						"name": "default",
						"uid":  "uid-123",
					},
					"spec": map[string]interface{}{
						"tolerations": []interface{}{tpuToleration},
					},
				},
			},
			getDS: func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
				return &unstructured.Unstructured{
					Object: map[string]interface{}{
						"metadata": map[string]interface{}{"name": name},
						"status": map[string]interface{}{
							"desiredNumberScheduled": int64(0),
							"numberReady":            int64(0),
						},
					},
				}, nil
			},
			wantErr:       true,
			wantErrSubstr: "has 0 desired pods (desiredNumberScheduled=0)",
		},
		{
			name: "multitier-driver DaemonSet desired>0 and ready=0 fails after polling timeout",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "ct6e-standard-4t",
			},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{
						"name": "default",
						"uid":  "uid-123",
					},
					"spec": map[string]interface{}{
						"tolerations": []interface{}{tpuToleration},
					},
				},
			},
			getDS: func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
				return &unstructured.Unstructured{
					Object: map[string]interface{}{
						"metadata": map[string]interface{}{"name": name},
						"status": map[string]interface{}{
							"desiredNumberScheduled": int64(4),
							"updatedNumberScheduled": int64(4),
							"numberReady":            int64(0),
						},
					},
				}, nil
			},
			wantErr:       true,
			wantErrSubstr: "has 0 of 4 pods ready",
		},
		{
			name: "multitier-driver DaemonSet with 3 of 4 pods ready fails after polling timeout",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "ct6e-standard-4t",
			},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": "default", "uid": "uid-123"},
					"spec":     map[string]interface{}{"tolerations": []interface{}{tpuToleration}},
				},
			},
			getDS: func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
				return &unstructured.Unstructured{
					Object: map[string]interface{}{
						"metadata": map[string]interface{}{"name": name},
						"status":   map[string]interface{}{"desiredNumberScheduled": int64(4), "updatedNumberScheduled": int64(4), "numberReady": int64(3)},
					},
				}, nil
			},
			wantErr:       true,
			wantErrSubstr: "has 3 of 4 pods ready",
		},
		{
			name: "multitier-driver DaemonSet desired=0 on autoscaling pool scaled to zero passes",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "ct6e-standard-4t",
			},
			clusterDesc: gkeCluster{
				NodePools: []gkeJobNodePool{{
					Name:             "tpu-np-0",
					InitialNodeCount: 1,
					Autoscaling:      gkeAutoscaling{Enabled: true, MinNodeCount: 0, MaxNodeCount: 4},
					Config:           gkeNodePoolConfig{MachineType: "ct6e-standard-4t"},
				}},
			},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": "default", "uid": "uid-123"},
					"spec":     map[string]interface{}{"tolerations": []interface{}{tpuToleration}},
				},
			},
			getDS: func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
				return &unstructured.Unstructured{
					Object: map[string]interface{}{
						"metadata": map[string]interface{}{"name": name},
						"status":   map[string]interface{}{"desiredNumberScheduled": int64(0), "numberReady": int64(0)},
					},
				}, nil
			},
			wantErr: false,
		},
		{
			name: "multitier-driver DaemonSet whose status is never populated fails after polling timeout",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "ct6e-standard-4t",
			},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": "default", "uid": "uid-123"},
					"spec":     map[string]interface{}{"tolerations": []interface{}{tpuToleration}},
				},
			},
			getDS: func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
				noStatusCallCount++
				return &unstructured.Unstructured{
					Object: map[string]interface{}{"metadata": map[string]interface{}{"name": name, "generation": int64(1)}},
				}, nil
			},
			checkCalls: func(t *testing.T) {
				if noStatusCallCount < 2 {
					t.Errorf("expected polling while the DaemonSet status is missing, got %d calls", noStatusCallCount)
				}
			},
			wantErr:       true,
			wantErrSubstr: "is still reconciling generation 1 (observedGeneration=0)",
		},
		{
			name: "multitier-driver DaemonSet becomes ready during polling passes",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "ct6e-standard-4t",
			},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{
						"name": "default",
						"uid":  "uid-123",
					},
					"spec": map[string]interface{}{
						"tolerations": []interface{}{tpuToleration},
					},
				},
			},
			getDS: func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
				transientCallCount++
				if transientCallCount == 1 {
					return &unstructured.Unstructured{
						Object: map[string]interface{}{
							"metadata": map[string]interface{}{"name": name},
							"status": map[string]interface{}{
								"desiredNumberScheduled": int64(4),
								"numberReady":            int64(0),
							},
						},
					}, nil
				}
				return readyDaemonSet, nil
			},
			wantErr: false,
		},
		{
			name: "non-NotFound error on DaemonSet Get is retried and returned after the polling timeout",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "ct6e-standard-4t",
			},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{
						"name": "default",
						"uid":  "uid-123",
					},
					"spec": map[string]interface{}{
						"tolerations": []interface{}{tpuToleration},
					},
				},
			},
			getDS: func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
				unauthorizedCallCount++
				return nil, apierrors.NewUnauthorized("token expired")
			},
			checkCalls: func(t *testing.T) {
				if unauthorizedCallCount < 2 {
					t.Errorf("expected the error to be retried, got %d calls", unauthorizedCallCount)
				}
			},
			wantErr:       true,
			wantErrSubstr: "failed to verify MTC driver DaemonSet gke-managed-checkpointing/multitier-driver-uid-123: token expired",
		},
		{
			name: "retryable 503 ServiceUnavailable on DaemonSet Get polls and recovers",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "ct6e-standard-4t",
			},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{
						"name": "default",
						"uid":  "uid-123",
					},
					"spec": map[string]interface{}{
						"tolerations": []interface{}{tpuToleration},
					},
				},
			},
			getDS: func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
				transientAPICallCount++
				if transientAPICallCount == 1 {
					return nil, apierrors.NewServiceUnavailable("apiserver temporarily unavailable")
				}
				return readyDaemonSet, nil
			},
			wantErr: false,
		},
		{
			name: "observedGeneration < generation polls until generation is observed",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "ct6e-standard-4t",
			},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{
						"name": "default",
						"uid":  "uid-123",
					},
					"spec": map[string]interface{}{
						"tolerations": []interface{}{tpuToleration},
					},
				},
			},
			getDS: func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
				obsGenCallCount++
				obsGen := int64(1)
				if obsGenCallCount > 1 {
					obsGen = 2
				}
				return &unstructured.Unstructured{
					Object: map[string]interface{}{
						"metadata": map[string]interface{}{
							"name":       name,
							"generation": int64(2),
						},
						"status": map[string]interface{}{
							"observedGeneration":     obsGen,
							"desiredNumberScheduled": int64(4),
							"numberReady":            int64(4),
							"updatedNumberScheduled": int64(4),
						},
					},
				}, nil
			},
			wantErr: false,
		},
		{
			name: "matching GPU toleration and ready DaemonSet passes",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "a3-highgpu-8g",
			},
			clusterDesc: gkeCluster{NodePools: []gkeJobNodePool{gpuPool}},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{
						"name": "default",
						"uid":  "uid-123",
					},
					"spec": map[string]interface{}{
						"nodeSelector": map[string]interface{}{
							"node.kubernetes.io/instance-type": "a3-highgpu-8g",
						},
						"tolerations": []interface{}{gpuToleration},
					},
				},
			},
			getDS: func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
				return readyDaemonSet, nil
			},
			wantErr: false,
		},
		{
			name: "CheckpointConfiguration pinned to the second node pool with the job's machine type passes",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "ct6e-standard-4t",
			},
			clusterDesc: gkeCluster{
				NodePools: []gkeJobNodePool{
					{Name: "tpu-np-0", Config: gkeNodePoolConfig{MachineType: "ct6e-standard-4t"}},
					{Name: "tpu-np-1", Config: gkeNodePoolConfig{MachineType: "ct6e-standard-4t"}},
				},
			},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": "default", "uid": "uid-123"},
					"spec": map[string]interface{}{
						"nodeSelector": map[string]interface{}{"cloud.google.com/gke-nodepool": "tpu-np-1"},
						"tolerations":  []interface{}{tpuToleration},
					},
				},
			},
			getDS: func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
				return readyDaemonSet, nil
			},
			wantErr: false,
		},
		{
			name: "multi-pool: surfaces missing toleration error from pool matching nodeSelector instead of nodeSelector error from second pool",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "ct6e-standard-4t",
			},
			clusterDesc: gkeCluster{
				NodePools: []gkeJobNodePool{
					{Name: "tpu-np-0", Config: gkeNodePoolConfig{MachineType: "ct6e-standard-4t"}},
					{Name: "tpu-np-1", Config: gkeNodePoolConfig{MachineType: "ct6e-standard-4t"}},
				},
			},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": "default", "uid": "uid-123"},
					"spec": map[string]interface{}{
						"nodeSelector": map[string]interface{}{"cloud.google.com/gke-nodepool": "tpu-np-0"},
					},
				},
			},
			wantErr:       true,
			wantErrSubstr: `missing a toleration for taint "google.com/tpu=present:NoSchedule"`,
		},
		{
			name: "multi-pool: desired=0 fails when covered pool is fixed-size even if uncovered pool scales from zero",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "ct6e-standard-4t",
			},
			clusterDesc: gkeCluster{
				NodePools: []gkeJobNodePool{
					{
						Name:        "tpu-np-0",
						Config:      gkeNodePoolConfig{MachineType: "ct6e-standard-4t"},
						Autoscaling: gkeAutoscaling{Enabled: true, MinNodeCount: 0},
					},
					{
						Name:        "tpu-np-1",
						Config:      gkeNodePoolConfig{MachineType: "ct6e-standard-4t"},
						Autoscaling: gkeAutoscaling{Enabled: false},
					},
				},
			},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": "default", "uid": "uid-123"},
					"spec": map[string]interface{}{
						"nodeSelector": map[string]interface{}{"cloud.google.com/gke-nodepool": "tpu-np-1"},
						"tolerations":  []interface{}{tpuToleration},
					},
				},
			},
			getDS: func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
				return &unstructured.Unstructured{
					Object: map[string]interface{}{
						"metadata": map[string]interface{}{"name": name},
						"status": map[string]interface{}{
							"desiredNumberScheduled": int64(0),
							"numberReady":            int64(0),
						},
					},
				}, nil
			},
			wantErr:       true,
			wantErrSubstr: "has 0 desired pods (desiredNumberScheduled=0)",
		},
		{
			name: "403 Forbidden on DaemonSet Get proceeds with warning",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "ct6e-standard-4t",
			},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{
						"name": "default",
						"uid":  "uid-123",
					},
					"spec": map[string]interface{}{
						"tolerations": []interface{}{tpuToleration},
					},
				},
			},
			getDS: func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
				return nil, apierrors.NewForbidden(schema.GroupResource{Group: "apps", Resource: "daemonsets"}, name, fmt.Errorf("forbidden"))
			},
			wantErr: false,
		},
		{
			name: "updatedNumberScheduled < desiredNumberScheduled fails after timeout",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "ct6e-standard-4t",
			},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{
						"name": "default",
						"uid":  "uid-123",
					},
					"spec": map[string]interface{}{
						"tolerations": []interface{}{tpuToleration},
					},
				},
			},
			getDS: func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
				return &unstructured.Unstructured{
					Object: map[string]interface{}{
						"metadata": map[string]interface{}{"name": name},
						"status": map[string]interface{}{
							"desiredNumberScheduled": int64(4),
							"numberReady":            int64(4),
							"updatedNumberScheduled": int64(2),
						},
					},
				}, nil
			},
			wantErr:       true,
			wantErrSubstr: "has only 2 of 4 pods updated to the latest version; wait for the rollout to finish",
		},
		{
			name: "omitted updatedNumberScheduled (zero value) fails readiness",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "ct6e-standard-4t",
			},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": "default", "uid": "uid-123"},
					"spec":     map[string]interface{}{"tolerations": []interface{}{tpuToleration}},
				},
			},
			getDS: func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
				return &unstructured.Unstructured{
					Object: map[string]interface{}{
						"metadata": map[string]interface{}{"name": name},
						"status": map[string]interface{}{
							"desiredNumberScheduled": int64(4),
							"numberReady":            int64(4),
						},
					},
				}, nil
			},
			wantErr:       true,
			wantErrSubstr: "has only 0 of 4 pods updated to the latest version; wait for the rollout to finish",
		},
		{
			name: "GKE NO_SCHEDULE and NO_EXECUTE node pool taints normalize to Kubernetes toleration effects",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "ct6e-standard-4t",
			},
			clusterDesc: gkeCluster{
				NodePools: []gkeJobNodePool{{
					Name:             "tpu-tainted",
					InitialNodeCount: 1,
					Config: gkeNodePoolConfig{
						MachineType: "ct6e-standard-4t",
						Taints: []gkeTaint{
							{Key: "google.com/tpu", Value: "present", Effect: "NO_SCHEDULE"},
							{Key: "team.io/dedicated", Value: "ml", Effect: "NO_EXECUTE"},
						},
					},
				}},
			},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": "default", "uid": "uid-123"},
					"spec": map[string]interface{}{
						"tolerations": []interface{}{
							tpuToleration,
							map[string]interface{}{"key": "team.io/dedicated", "operator": "Equal", "value": "ml", "effect": "NoExecute"},
						},
					},
				},
			},
			getDS: func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
				return readyDaemonSet, nil
			},
			wantErr: false,
		},
		{
			name: "GKE NO_SCHEDULE node pool taint without matching toleration is rejected",
			job: &orchestrator.JobDefinition{
				GKEMTCEnabled:          true,
				GKEMTCRamdiskDirectory: "/local/ramdisk",
				MachineType:            "ct6e-standard-4t",
			},
			clusterDesc: gkeCluster{
				NodePools: []gkeJobNodePool{{
					Name:             "tpu-tainted",
					InitialNodeCount: 1,
					Config: gkeNodePoolConfig{
						MachineType: "ct6e-standard-4t",
						Taints: []gkeTaint{
							{Key: "google.com/tpu", Value: "present", Effect: "NO_SCHEDULE"},
						},
					},
				}},
			},
			cr: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{"name": "default", "uid": "uid-123"},
					"spec":     map[string]interface{}{},
				},
			},
			getDS: func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
				return readyDaemonSet, nil
			},
			wantErr:       true,
			wantErrSubstr: "google.com/tpu=present:NoSchedule",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clusterDesc := tt.clusterDesc
			clusterDesc.AddonsConfig = &gkeAddonsConfig{
				HighScaleCheckpointingConfig: &gkeHighScaleCheckpointingConfig{Enabled: true},
			}
			orc := &GKEOrchestrator{
				clusterDesc:      clusterDesc,
				machineCapCache:  tt.machineCaps,
				dynClient:        newMTCTestDynamicClient(tt.cr, tt.getDS),
				kubeconfigLoader: staticLoader(clientcmdapi.NewConfig()),
			}

			err := orc.validateMTCConfig(tt.job)
			if tt.checkCalls != nil {
				tt.checkCalls(t)
			}
			assertWantErrSubstr(t, err, tt.wantErr, tt.wantErrSubstr)
		})
	}
}

func newMTCTestDynamicClient(
	cr *unstructured.Unstructured,
	getDS func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error),
) dynamic.Interface {
	return &mockDynamicClient{
		listFunc: func(ctx context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
			return &unstructured.UnstructuredList{Items: []unstructured.Unstructured{*cr}}, nil
		},
		getFunc: func(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
			if strings.HasPrefix(name, "multitier-driver") && getDS != nil {
				return getDS(ctx, name, options, subresources...)
			}
			return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "serviceaccounts"}, name)
		},
	}
}

func assertWantErrSubstr(t *testing.T, err error, wantErr bool, wantErrSubstr string) {
	t.Helper()
	if wantErr {
		if err == nil {
			t.Fatalf("expected error containing %q, got nil", wantErrSubstr)
		}
		if !strings.Contains(err.Error(), wantErrSubstr) {
			t.Errorf("expected error containing %q, got: %v", wantErrSubstr, err)
		}
	} else if err != nil {
		t.Errorf("expected no error, got: %v", err)
	}
}

const applyManifestTestJobSet = `apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: ns-apply
spec:
  replicatedJobs:
  - name: main-job
    replicas: 1
    template:
      spec:
        template:
          spec:
            restartPolicy: Never
            containers:
            - name: workload-container
              image: busybox
`

// applyManifestTestJobSetWithPVC is the shape SubmitJob produces for a job with a storage mount: an unnamespaced
// JobSet followed by a PVC document that declares the resolved namespace.
const applyManifestTestJobSetWithPVC = applyManifestTestJobSet + `---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: ns-apply-data
  namespace: team-a
spec:
  accessModes: ["ReadWriteMany"]
  resources:
    requests:
      storage: 5Gi
`

// ApplyManifest must target the namespace SubmitJob resolved (--gke-namespace or the pinned context's
// namespace) even when the manifest declares none, which is the case for custom templates extracted before
// metadata.namespace was rendered; every read path already uses that namespace.
func TestApplyManifest_AppliesInTargetNamespace(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	manifestPath := filepath.Join(home, ".gcluster", "generated", "ns-apply.yaml")

	cases := []struct {
		name          string
		namespace     string
		manifest      string
		wantAppliedNS []string
	}{
		{
			name:          "resolved namespace",
			namespace:     "team-a",
			manifest:      applyManifestTestJobSet,
			wantAppliedNS: []string{"team-a"},
		},
		{
			name:          "no resolved namespace keeps the context default",
			namespace:     "",
			manifest:      applyManifestTestJobSet,
			wantAppliedNS: []string{"default"},
		},
		{
			// A multi-document manifest is written verbatim and applied sequentially; objects that
			// declare the same namespace as g.namespace succeed and unnamespaced objects adopt it.
			name:          "multi-document manifest with a namespaced PVC",
			namespace:     "team-a",
			manifest:      applyManifestTestJobSetWithPVC,
			wantAppliedNS: []string{"team-a", "team-a"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mockExec := NewMockExecutor(nil)
			kc := &MockKubeClient{Namespace: "default"}
			orc := newTestGKEOrchestrator(mockExec)
			orc.kubeClient = kc
			orc.kubeContext = jobSetTestKubeContext
			orc.namespace = tc.namespace
			if err := orc.ApplyManifest(tc.manifest, "", "ns-apply"); err != nil {
				t.Fatalf("ApplyManifest() error = %v", err)
			}
			if got := commandsWithPrefix(mockExec, "kubectl apply"); len(got) != 0 {
				t.Errorf("expected 0 kubectl apply subprocesses, got %v", got)
			}
			var gotNS []string
			for _, a := range kc.Applied {
				gotNS = append(gotNS, a.Namespace)
			}
			if !slices.Equal(gotNS, tc.wantAppliedNS) {
				t.Errorf("applied namespaces = %v, want %v", gotNS, tc.wantAppliedNS)
			}
			written, readErr := os.ReadFile(manifestPath)
			if readErr != nil {
				t.Fatalf("generated manifest not written: %v", readErr)
			}
			if string(written) != tc.manifest {
				t.Errorf("generated manifest was altered before apply:\n%s", string(written))
			}
		})
	}
}

func TestApplyManifest_ErrorFormatting(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	cases := []struct {
		name      string
		namespace string
		applyErr  error
		wantErr   []string
	}{
		{
			name:      "apply failure names the namespace and resource",
			namespace: "team-a",
			applyErr:  apierrors.NewForbidden(jobSetGVR.GroupResource(), "ns-apply", errors.New("jobsets.jobset.x-k8s.io is forbidden")),
			wantErr:   []string{`failed to apply JobSet "ns-apply" in namespace "team-a"`, "jobsets.jobset.x-k8s.io is forbidden"},
		},
		{
			name:      "apply failure without an explicit namespace surfaces fallback namespace and error",
			namespace: "",
			applyErr:  errors.New("connection refused"),
			wantErr:   []string{`failed to apply JobSet "ns-apply" in namespace "default"`, "connection refused"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mockExec := NewMockExecutor(nil)
			orc := newTestGKEOrchestrator(mockExec)
			orc.kubeClient = &MockKubeClient{Namespace: "default", ApplyErr: tc.applyErr}
			orc.kubeContext = jobSetTestKubeContext
			orc.namespace = tc.namespace
			err := orc.ApplyManifest(applyManifestTestJobSet, "", "ns-apply")
			for _, want := range tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("ApplyManifest() error = %v, want substring %q", err, want)
				}
			}
			if err != nil && strings.HasSuffix(err.Error(), "\n") {
				t.Errorf("error message has a trailing newline: %q", err.Error())
			}
		})
	}
}

func makeAddonMatrixKubeClient(jsState, kueueState addonState) *MockKubeClient {
	objs := map[string][]unstructured.Unstructured{
		"namespaces":      {testNamespaceObject("default")},
		"priorityclasses": {testPriorityClassObject("high")},
	}
	var crds, endpoints, deps []unstructured.Unstructured
	switch jsState {
	case addonStateInstalled:
		crds = append(crds, testCRDObject(jobSetCRDName))
		endpoints = append(endpoints, testEndpointSliceObject(jobSetNamespace, jobSetWebhookServiceName, true, "10.0.0.2"))
	case addonStatePartial:
		crds = append(crds, testCRDObject(jobSetCRDName))
	case addonStateMissing:
		// Ready post-install endpoints (only read after kubectl apply when CRD was missing).
		endpoints = append(endpoints, testEndpointSliceObject(jobSetNamespace, jobSetWebhookServiceName, true, "10.0.0.2"))
	}
	switch kueueState {
	case addonStateInstalled:
		crds = append(crds, testCRDObject(kueueCRDName))
		deps = append(deps, testKueueDeploymentObject("v0.16.0", 1, 1))
		endpoints = append(endpoints, testEndpointSliceObject("kueue-system", "kueue-webhook-service", true, "10.0.0.3"))
	case addonStatePartial:
		crds = append(crds, testCRDObject(kueueCRDName))
	case addonStateMissing:
		// Ready post-install endpoints (only read after kubectl apply when CRD was missing).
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
	return &MockKubeClient{
		Namespace:    "default",
		Objects:      objs,
		FilterLabels: true,
	}
}

func makeAddonMatrixResponses(canIAllowed bool) map[string][]shell.CommandResult {
	canIOut := "no\n"
	if canIAllowed {
		canIOut = "yes\n"
	}
	return map[string][]shell.CommandResult{
		"kubectl auth can-i":     slices.Repeat([]shell.CommandResult{{ExitCode: 0, Stdout: canIOut}}, 12),
		"kubectl apply":          slices.Repeat([]shell.CommandResult{{ExitCode: 0, Stdout: "applied"}}, 8),
		"kubectl rollout status": slices.Repeat([]shell.CommandResult{{ExitCode: 0, Stdout: "rolled out"}}, 4),
		"kubectl delete -f":      slices.Repeat([]shell.CommandResult{{ExitCode: 0}}, 4),
	}
}

func makeInstallReadyAddonOrchestrator(t *testing.T, mode orchestrator.Type, jsState, kueueState addonState) (*GKEOrchestrator, *MockExecutor) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	mockExec := NewMockExecutor(makeAddonMatrixResponses(true))
	orc := newTestGKEOrchestrator(mockExec)
	orc.mode = mode
	orc.kubeContext = "test-ctx"
	orc.kubeClient = makeAddonMatrixKubeClient(jsState, kueueState)
	orc.httpClient = &mockHTTPClient{
		getFunc: func(string) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: addon-system\n")),
			}, nil
		},
	}
	return orc, mockExec
}

type addonMatrixCase struct {
	name           string
	mode           orchestrator.Type
	scheme         k8s.LabelScheme
	computeType    string
	jsState        addonState
	kueueState     addonState
	interactive    bool
	promptAnswers  []string
	promptEOF      bool
	connected      bool
	airGapped      bool
	dryRun         bool
	wantErr        string
	wantJobSet     bool
	wantKueue      bool
	wantPrompts    int
	wantProbes     int
	wantApplyCount int
}

func runAddonMatrixCase(t *testing.T, tc addonMatrixCase) {
	t.Helper()
	t.Cleanup(func() { shell.SetDefaultAirGapped(false) })
	shell.SetDefaultAirGapped(false)
	orc, mockExec := makeInstallReadyAddonOrchestrator(t, tc.mode, tc.jsState, tc.kueueState)
	if tc.scheme != "" {
		orc.inventory = &k8s.Inventory{LabelScheme: tc.scheme}
	}
	probeCalls := 0
	promptCalls := 0
	orc.connectivity = &connectivityChecker{
		getenv: func(k string) string {
			if k == shell.AirGappedEnvVar && tc.airGapped {
				return "true"
			}
			return ""
		},
		probe: func(context.Context) bool {
			probeCalls++
			return tc.connected
		},
	}
	orc.isInteractiveFunc = func() bool { return tc.interactive }
	orc.promptLineFunc = func(string) (string, bool) {
		idx := promptCalls
		promptCalls++
		if tc.promptEOF || idx >= len(tc.promptAnswers) {
			return "", false
		}
		return tc.promptAnswers[idx], true
	}

	err := orc.resolveClusterAddons(&orchestrator.JobDefinition{ClusterName: "test-cluster", ComputeType: tc.computeType}, tc.dryRun)
	assertAddonMatrixOutcome(t, tc, orc, mockExec, err, promptCalls, probeCalls)
}

func assertAddonMatrixOutcome(t *testing.T, tc addonMatrixCase, orc *GKEOrchestrator, mockExec *MockExecutor, err error, promptCalls, probeCalls int) {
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
		if got := len(commandsWithPrefix(mockExec, "kubectl delete")); got != 0 {
			t.Errorf("kubectl delete called %d times on error case, want 0", got)
		}
		return
	}
	if err != nil {
		t.Fatalf("resolveClusterAddons() unexpected err = %v", err)
	}
	if orc.jobSetEnabled() != tc.wantJobSet || orc.kueueEnabled() != tc.wantKueue {
		t.Errorf("enabled = (jobset=%v, kueue=%v), want (%v, %v)", orc.jobSetEnabled(), orc.kueueEnabled(), tc.wantJobSet, tc.wantKueue)
	}
	if got := len(commandsWithPrefix(mockExec, "kubectl apply")); got != tc.wantApplyCount {
		t.Errorf("kubectl apply calls = %d, want %d (all calls: %v)", got, tc.wantApplyCount, mockExec.calls)
	}
}

func TestResolveClusterAddons_PolicyMatrix(t *testing.T) {
	cases := []addonMatrixCase{
		{
			name: "both_installed_zero_prompts_zero_probes",
			mode: orchestrator.TypeGKE, jsState: addonStateInstalled, kueueState: addonStateInstalled,
			interactive: true, connected: true, wantJobSet: true, wantKueue: true,
		},
		{
			name: "partial_jobset_fails_fast_without_apply",
			mode: orchestrator.TypeK8s, jsState: addonStatePartial, kueueState: addonStateInstalled,
			interactive: true, connected: true, wantErr: "JobSet is only partly installed",
		},
		{
			name: "partial_kueue_fails_fast_without_apply",
			mode: orchestrator.TypeGKE, jsState: addonStateInstalled, kueueState: addonStatePartial,
			interactive: true, connected: true, wantErr: "Kueue is only partly installed",
		},
		{
			name: "partial_kueue_fails_fast_even_on_dry_run",
			mode: orchestrator.TypeK8s, jsState: addonStateInstalled, kueueState: addonStatePartial,
			dryRun: true, wantErr: "Kueue is only partly installed",
		},
		{
			name: "tpu_slice_missing_kueue_silent_continue_zero_probe_zero_prompt",
			mode: orchestrator.TypeK8s, scheme: k8s.SchemeTPUSlice, computeType: "tpu7x", jsState: addonStateInstalled, kueueState: addonStateMissing,
			interactive: true, connected: true, wantJobSet: true, wantKueue: false,
		},
		{
			name: "tpu_slice_cpu_workload_missing_kueue_prompts_normally",
			mode: orchestrator.TypeK8s, scheme: k8s.SchemeTPUSlice, computeType: "n2-standard-8", jsState: addonStateInstalled, kueueState: addonStateMissing,
			interactive: true, promptAnswers: []string{"2"}, connected: true,
			wantJobSet: true, wantKueue: false, wantPrompts: 1, wantProbes: 1,
		},
		{
			name: "interactive_connected_k8s_both_missing_choice_continue_single_prompt",
			mode: orchestrator.TypeK8s, scheme: k8s.SchemeGeneric, jsState: addonStateMissing, kueueState: addonStateMissing,
			interactive: true, promptAnswers: []string{"invalid", "2"}, connected: true,
			wantJobSet: false, wantKueue: false, wantPrompts: 2, wantProbes: 1,
		},
		{
			name: "interactive_connected_gke_both_missing_choice_cancel",
			mode: orchestrator.TypeGKE, jsState: addonStateMissing, kueueState: addonStateMissing,
			interactive: true, promptAnswers: []string{"3"}, connected: true,
			wantErr: "canceled by user", wantPrompts: 1, wantProbes: 1,
		},
		{
			name: "interactive_connected_k8s_both_missing_choice_install",
			mode: orchestrator.TypeK8s, scheme: k8s.SchemeGeneric, jsState: addonStateMissing, kueueState: addonStateMissing,
			interactive: true, promptAnswers: []string{"1"}, connected: true,
			wantJobSet: true, wantKueue: true, wantPrompts: 1, wantProbes: 1, wantApplyCount: 3,
		},
		{
			name: "interactive_prompt_eof_on_k8s_cancels_fail_closed",
			mode: orchestrator.TypeK8s, scheme: k8s.SchemeGeneric, jsState: addonStateMissing, kueueState: addonStateMissing,
			interactive: true, promptEOF: true, connected: true,
			wantErr: "canceled by user", wantPrompts: 1, wantProbes: 1,
		},
		{
			name: "interactive_prompt_eof_on_gke_cancels_fail_closed",
			mode: orchestrator.TypeGKE, jsState: addonStateMissing, kueueState: addonStateInstalled,
			interactive: true, promptEOF: true, connected: true,
			wantErr: "canceled by user", wantPrompts: 1, wantProbes: 1,
		},
		{
			name: "noninteractive_connected_gke_missing_installs_fresh_cluster",
			mode: orchestrator.TypeGKE, jsState: addonStateMissing, kueueState: addonStateInstalled,
			interactive: false, connected: true,
			wantJobSet: true, wantKueue: true, wantProbes: 1, wantApplyCount: 1,
		},
		{
			name: "noninteractive_connected_k8s_missing_continues_with_zero_probes",
			mode: orchestrator.TypeK8s, scheme: k8s.SchemeGeneric, jsState: addonStateMissing, kueueState: addonStateMissing,
			interactive: false, connected: true,
			wantJobSet: false, wantKueue: false, wantProbes: 0,
		},
		{
			name: "airgapped_gke_missing_continues_without_probe_or_install",
			mode: orchestrator.TypeGKE, jsState: addonStateMissing, kueueState: addonStateMissing,
			interactive: true, connected: true, airGapped: true,
			wantJobSet: false, wantKueue: false, wantProbes: 0,
		},
		{
			name: "offline_probe_k8s_missing_continues_without_prompt_or_install",
			mode: orchestrator.TypeK8s, scheme: k8s.SchemeTPUSlice, jsState: addonStateMissing, kueueState: addonStateMissing,
			interactive: true, connected: false,
			wantJobSet: false, wantKueue: false, wantProbes: 1,
		},
		{
			name: "dryrun_k8s_missing_continues_without_probe_or_prompt",
			mode: orchestrator.TypeK8s, scheme: k8s.SchemeGeneric, jsState: addonStateMissing, kueueState: addonStateMissing,
			interactive: true, connected: true, dryRun: true,
			wantJobSet: false, wantKueue: false, wantProbes: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runAddonMatrixCase(t, tc)
		})
	}
}

func TestResolveClusterAddons_DisableEnvVars(t *testing.T) {
	t.Parallel()
	mockExec := NewMockExecutor(nil)
	kc := &MockKubeClient{
		Namespace:  "default",
		GetCounts:  map[string]int{},
		ListCounts: map[string]int{},
		GetErr:     errors.New("unexpected KubeClient GetResource"),
	}
	orc := newTestGKEOrchestrator(mockExec)
	orc.kubeClient = kc
	orc.mode = orchestrator.TypeK8s
	probeCalls := 0
	orc.connectivity = &connectivityChecker{
		getenv: func(k string) string {
			if k == disableKueueEnvVar || k == disableJobSetEnvVar {
				return "1"
			}
			return ""
		},
		probe: func(context.Context) bool { probeCalls++; return true },
	}

	if err := orc.resolveClusterAddons(&orchestrator.JobDefinition{ClusterName: "local"}, false); err != nil {
		t.Fatalf("resolveClusterAddons(disabled envs) err = %v", err)
	}
	if orc.jobSetEnabled() || orc.kueueEnabled() {
		t.Fatalf("expected both add-ons disabled, got jobset=%v kueue=%v", orc.jobSetEnabled(), orc.kueueEnabled())
	}
	if len(kc.GetCounts) != 0 || len(kc.ListCounts) != 0 || len(mockExec.calls) != 0 || probeCalls != 0 {
		t.Fatalf("expected 0 API/kubectl/probe calls when disabled, got gets=%v lists=%v kubectl=%v probes=%d", kc.GetCounts, kc.ListCounts, mockExec.calls, probeCalls)
	}
}

func TestClassifyBothAddons_DisabledEnvAndClientErrors(t *testing.T) {
	bothOff := &GKEOrchestrator{
		connectivity: &connectivityChecker{
			getenv: func(k string) string {
				if k == disableJobSetEnvVar || k == disableKueueEnvVar {
					return "1"
				}
				return ""
			},
		},
	}
	js, kueue, err := bothOff.classifyBothAddons()
	if err != nil || js.state != addonStateDisabled || kueue.state != addonStateDisabled {
		t.Fatalf("classifyBothAddons(both disabled, nil client) = (%+v, %+v, %v), want both Disabled and nil err", js, kueue, err)
	}

	jsOff := &GKEOrchestrator{
		connectivity: &connectivityChecker{
			getenv: func(k string) string {
				if k == disableJobSetEnvVar {
					return "1"
				}
				return ""
			},
		},
	}
	if _, _, err := jsOff.classifyBothAddons(); err == nil || !strings.Contains(err.Error(), "failed to verify Kueue CRD status") {
		t.Fatalf("classifyBothAddons(jsDisabled, no client) err = %v, want Kueue CRD status error", err)
	}
}

func TestClassifyBothAddons_Dual403DeterministicOrder(t *testing.T) {
	var rawGroups []string
	mockExec := &mockExecutor{
		executeCommandFunc: func(name string, args ...string) shell.CommandResult {
			full := name + " " + strings.Join(args, " ")
			if idx := strings.Index(full, "/apis/"); idx >= 0 {
				rawGroups = append(rawGroups, strings.Fields(full[idx:])[0])
			}
			return shell.CommandResult{ExitCode: 0, Stdout: `{}`}
		},
	}
	kc := &MockKubeClient{
		GetErrs: map[string]error{
			"customresourcedefinitions": apierrors.NewForbidden(crdGVR.GroupResource(), "crd", errors.New("denied")),
			"services":                  apierrors.NewForbidden(serviceGVR.GroupResource(), "svc", errors.New("denied")),
			"deployments":               apierrors.NewForbidden(deploymentGVR.GroupResource(), "dep", errors.New("denied")),
		},
	}
	orc := &GKEOrchestrator{executor: mockExec, kubeClient: kc, kubeContext: "ctx-shared"}
	snap, restore := logging.CaptureForTesting(t)
	defer restore()

	js, kueue, err := orc.classifyBothAddons()
	if err != nil {
		t.Fatalf("classifyBothAddons(dual 403) err = %v", err)
	}
	if js.state != addonStateInstalled || kueue.state != addonStateInstalled || !kueue.depForbidden {
		t.Fatalf("states = (js=%v, kueue=%v, depForbidden=%v), want Installed/Installed/true", js.state, kueue.state, kueue.depForbidden)
	}
	wantGroups := []string{"/apis/jobset.x-k8s.io", "/apis/kueue.x-k8s.io"}
	if !slices.Equal(rawGroups, wantGroups) {
		t.Errorf("/apis discovery order = %v, want %v", rawGroups, wantGroups)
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
	kc := &MockKubeClient{
		GetErrs: map[string]error{
			"customresourcedefinitions/" + jobSetCRDName: jsErr,
		},
		Objects: map[string][]unstructured.Unstructured{
			"customresourcedefinitions": {testCRDObject(kueueCRDName)},
			"deployments":               {testKueueDeploymentObject(defaultKueueVersion, 1, 1)},
		},
	}
	orc := &GKEOrchestrator{executor: NewMockExecutor(nil), kubeClient: kc}
	snap, restore := logging.CaptureForTesting(t)
	defer restore()

	_, _, err := orc.classifyBothAddons()
	if !errors.Is(err, jsErr) {
		t.Fatalf("classifyBothAddons() err = %v, want wrapped %v", err, jsErr)
	}
	infoOut, _ := snap()
	if strings.Contains(infoOut, "Kueue CRD found") || strings.Contains(infoOut, "Kueue deployment found") {
		t.Errorf("Kueue probe logs leaked on JobSet error:\n%s", infoOut)
	}

	crdBoom := errors.New("crd timeout")
	depBoom := errors.New("dep timeout")
	if _, err := orc.classifyKueueRaw(&MockKubeClient{GetErrs: map[string]error{"customresourcedefinitions": crdBoom}}); !errors.Is(err, crdBoom) {
		t.Fatalf("classifyKueueRaw(crdErr) = %v, want wrapped %v", err, crdBoom)
	}
	if _, err := orc.classifyKueueRaw(&MockKubeClient{GetErrs: map[string]error{"deployments": depBoom}}); !errors.Is(err, depBoom) {
		t.Fatalf("classifyKueueRaw(depErr) = %v, want wrapped %v", err, depBoom)
	}
}

func assertAutoOfflineAirGapError(t *testing.T, label string, err error) {
	t.Helper()
	if err == nil || strings.Contains(err.Error(), shell.AirGappedEnvVar) || !strings.Contains(err.Error(), "air-gapped or offline environment") {
		t.Errorf("%s = %v, want offline phrasing without %s", label, err, shell.AirGappedEnvVar)
	}
}

// resolveAddonOnlyForTest exercises the production resolveClusterAddons path for single-addon unit tests
// by disabling the companion add-on via env hook and keeping stdin non-interactive.
func resolveAddonOnlyForTest(orc *GKEOrchestrator, disableEnv, clusterName string) error {
	var origGetenv func(string) string
	var origProbe func(context.Context) bool
	if orc.connectivity != nil {
		origGetenv = orc.connectivity.getenv
		origProbe = orc.connectivity.probe
	}
	if origProbe == nil {
		origProbe = func(context.Context) bool { return true }
	}
	orc.connectivity = &connectivityChecker{
		getenv: func(k string) string {
			if k == disableEnv {
				return "1"
			}
			if origGetenv != nil {
				return origGetenv(k)
			}
			return ""
		},
		probe: origProbe,
	}
	if orc.isInteractiveFunc == nil {
		orc.isInteractiveFunc = func() bool { return false }
	}
	orc.addons = addonPlan{}
	return orc.resolveClusterAddons(&orchestrator.JobDefinition{ClusterName: clusterName}, false)
}

func resolveJobSetOnlyForTest(orc *GKEOrchestrator) error {
	return resolveAddonOnlyForTest(orc, disableKueueEnvVar, "test-cluster")
}

func resolveKueueOnlyForTest(orc *GKEOrchestrator, clusterName string) error {
	return resolveAddonOnlyForTest(orc, disableJobSetEnvVar, clusterName)
}

func TestConnectivityChecker_GenericLazyProbeCachesOfflineState(t *testing.T) {
	t.Cleanup(func() { shell.SetDefaultAirGapped(false) })

	t.Run("tpu_slice_uses_generic_cached_probe_when_unset", func(t *testing.T) {
		shell.SetDefaultAirGapped(false)
		probes := 0
		orc := &GKEOrchestrator{
			submissionSession: submissionSession{inventory: &k8s.Inventory{LabelScheme: k8s.SchemeTPUSlice}},
			connectivity: &connectivityChecker{
				getenv: func(string) string { return "" },
				probe:  func(context.Context) bool { probes++; return true },
			},
		}
		if !orc.isConnected() || !orc.isConnected() || probes != 1 {
			t.Fatalf("SchemeTPUSlice must use generic cached probe; got probes=%d", probes)
		}
		if shell.IsKnownAirGapped() {
			t.Fatalf("online probe must not enable default air-gapped state")
		}
	})

	t.Run("offline_probe_caches_session_offline_without_mutating_global_airgap", func(t *testing.T) {
		shell.SetDefaultAirGapped(false)
		probes := 0
		orc := &GKEOrchestrator{
			submissionSession: submissionSession{inventory: &k8s.Inventory{LabelScheme: k8s.SchemeGeneric}},
			connectivity: &connectivityChecker{
				getenv: func(string) string { return "" },
				probe:  func(context.Context) bool { probes++; return false },
			},
		}
		if orc.isConnected() || orc.isConnected() || probes != 1 {
			t.Fatalf("expected offline probe once and cached; got probes=%d", probes)
		}
		if shell.IsKnownAirGapped() || orc.isAirGapped() {
			t.Fatalf("offline probe must not mutate global shell.defaultAirGap or isAirGapped()")
		}
		if !orc.isOfflineForAddons() {
			t.Fatalf("expected session offline flag after failed GitHub probe")
		}
		_, dlErr := orc.downloadManifests("https://example.com/m.yaml")
		assertAutoOfflineAirGapError(t, "downloadManifests", dlErr)
		assertAutoOfflineAirGapError(t, "installJobSetOnFreshCluster", orc.installJobSetOnFreshCluster())
		assertAutoOfflineAirGapError(t, "installKueueOnFreshCluster", orc.installKueueOnFreshCluster("v0.15.2", "c"))
	})
}

func TestConnectivityChecker_ExplicitAirGapEnvOverridesDefault(t *testing.T) {
	t.Cleanup(func() { shell.SetDefaultAirGapped(false) })
	shell.SetDefaultAirGapped(true)

	trueProbes := 0
	trueOrc := &GKEOrchestrator{
		connectivity: &connectivityChecker{
			getenv: func(k string) string { return map[string]string{shell.AirGappedEnvVar: "true"}[k] },
			probe:  func(context.Context) bool { trueProbes++; return true },
		},
	}
	if trueOrc.isConnected() || trueProbes != 0 {
		t.Fatalf("explicit %s=true must skip probe; got probes=%d", shell.AirGappedEnvVar, trueProbes)
	}
	if _, err := trueOrc.downloadManifests("https://example.com/m.yaml"); err == nil || !strings.Contains(err.Error(), shell.AirGappedEnvVar) {
		t.Errorf("explicit air-gap error = %v, want %s mention", err, shell.AirGappedEnvVar)
	}

	falseProbes := 0
	falseOrc := &GKEOrchestrator{
		submissionSession: submissionSession{inventory: &k8s.Inventory{LabelScheme: k8s.SchemeTPUSlice}},
		connectivity: &connectivityChecker{
			getenv: func(k string) string { return map[string]string{shell.AirGappedEnvVar: "false"}[k] },
			probe:  func(context.Context) bool { falseProbes++; return true },
		},
	}
	if !falseOrc.isConnected() || !falseOrc.isConnected() || falseProbes != 1 {
		t.Fatalf("expected cached single probe when %s=false overrides SetDefaultAirGapped(true), got probes=%d", shell.AirGappedEnvVar, falseProbes)
	}
}

func TestResolveClusterAddons_OlderKueuePreservedInTypeK8s(t *testing.T) {
	mockExec := NewMockExecutor(nil)
	orc := newTestGKEOrchestrator(mockExec)
	orc.mode = orchestrator.TypeK8s
	kc := testHealthyAddonsKubeClient("default")
	kc.Objects["deployments"] = []unstructured.Unstructured{testKueueDeploymentObject("v0.10.2", 1, 1)}
	orc.kubeClient = kc
	if err := orc.resolveClusterAddons(&orchestrator.JobDefinition{ClusterName: "k8s"}, false); err != nil {
		t.Fatalf("resolveClusterAddons(older Kueue on TypeK8s) err = %v", err)
	}
	if len(commandsWithPrefix(mockExec, "kubectl delete")) != 0 || len(commandsWithPrefix(mockExec, "kubectl apply")) != 0 {
		t.Errorf("older Kueue on TypeK8s must never be deleted or overwritten; calls=%v", mockExec.calls)
	}
}

func TestValidateTier3Workload_StaticSliceReuseGuard(t *testing.T) {
	t.Parallel()
	readyInv := &k8s.Inventory{
		LabelScheme: k8s.SchemeTPUSlice,
		TPU:         &k8s.TPUInventory{TPUType: "tpu7x", MachineType: "tpu7x-standard-4t", DefaultSliceName: "ready-slice", Topology: "2x2x1", NodesPerSlice: 1, ChipsPerNode: 4},
		Slices: []k8s.SliceInfo{
			{Name: "pending-slice", TPUType: "tpu7x", Topology: "2x2x2", Ready: false, State: "CREATING", NodesPerSlice: 2},
			{Name: "ready-slice", TPUType: "tpu7x", Topology: "2x2x1", Ready: true, State: "READY", NodesPerSlice: 1},
		},
	}

	tests := []struct {
		name      string
		inv       *k8s.Inventory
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
			name:    "rejects_pathways_without_jobset",
			inv:     readyInv,
			job:     orchestrator.JobDefinition{MachineType: "tpu7x-standard-4t", Topology: "2x2x1", NumSlices: 1, IsPathwaysJob: true},
			wantErr: "Pathways workloads (--pathways / --pathways-run-sps-workload) require JobSet",
		},
		{
			name:      "allows_explicit_ready_slice_reuse",
			inv:       readyInv,
			job:       orchestrator.JobDefinition{MachineType: "tpu7x-standard-4t", Topology: "2x2x1", NumSlices: 1, NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "ready-slice"}},
			wantSlice: "ready-slice",
		},
		{
			name:    "rejects_explicit_non_ready_slice",
			inv:     readyInv,
			job:     orchestrator.JobDefinition{MachineType: "tpu7x-standard-4t", Topology: "2x2x2", NumSlices: 1, NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "pending-slice"}},
			wantErr: "is not READY",
		},
		{
			name:    "rejects_explicit_missing_slice",
			inv:     readyInv,
			job:     orchestrator.JobDefinition{MachineType: "tpu7x-standard-4t", Topology: "2x2x1", NumSlices: 1, NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "does-not-exist"}},
			wantErr: "cannot dynamically provision TPU slice",
		},
		{
			name:    "rejects_explicit_topology_mismatch",
			inv:     readyInv,
			job:     orchestrator.JobDefinition{MachineType: "tpu7x-standard-4t", Topology: "2x2x2", NumSlices: 1, NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "ready-slice"}},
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
			inv:     &k8s.Inventory{LabelScheme: k8s.SchemeTPUSlice, ExplicitMode: true, SliceInventoryUnavailable: true},
			job:     orchestrator.JobDefinition{MachineType: "tpu7x-standard-4t", Topology: "2x2x1", NumSlices: 1},
			wantErr: "target an existing READY slice via --node-constraint tpu.google.com/slice-name=<ready-slice-name>",
		},
		{
			name:      "allows_slice_inventory_unavailable_with_named_slice",
			inv:       &k8s.Inventory{LabelScheme: k8s.SchemeTPUSlice, ExplicitMode: true, SliceInventoryUnavailable: true},
			job:       orchestrator.JobDefinition{MachineType: "tpu7x-standard-4t", Topology: "2x2x1", NumSlices: 1, NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "precreated-slice"}},
			wantSlice: "precreated-slice",
		},
		{
			name:    "rejects_nodes_200_slices_403_with_unknown_named_slice",
			inv:     &k8s.Inventory{LabelScheme: k8s.SchemeTPUSlice, ExplicitMode: false, SliceInventoryUnavailable: true},
			job:     orchestrator.JobDefinition{MachineType: "tpu7x-standard-4t", Topology: "2x2x1", NumSlices: 1, NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "precreated-slice"}},
			wantErr: "Slice objects could not be listed",
		},
		{
			name: "known_non_ready_slice_still_rejected_when_slice_inventory_unavailable",
			inv: &k8s.Inventory{
				LabelScheme:               k8s.SchemeTPUSlice,
				SliceInventoryUnavailable: true,
				Slices:                    []k8s.SliceInfo{{Name: "pending-slice", TPUType: "tpu7x", Topology: "2x2x1", Ready: false, State: "Provisioning"}},
			},
			job:     orchestrator.JobDefinition{MachineType: "tpu7x-standard-4t", Topology: "2x2x1", NumSlices: 1, NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "pending-slice"}},
			wantErr: "is not READY",
		},
		{
			name:    "rejects_nodes_403_slices_200_empty_with_unknown_named_slice",
			inv:     &k8s.Inventory{LabelScheme: k8s.SchemeTPUSlice, ExplicitMode: true, SliceInventoryUnavailable: false},
			job:     orchestrator.JobDefinition{MachineType: "tpu7x-standard-4t", Topology: "2x2x1", NumSlices: 1, NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "nonexistent-slice"}},
			wantErr: "cannot dynamically provision TPU slice",
		},
		{
			name:    "rejects_pipe_delimited_multi_slice_in_explicit_mode",
			inv:     &k8s.Inventory{LabelScheme: k8s.SchemeTPUSlice, ExplicitMode: true, SliceInventoryUnavailable: true},
			job:     orchestrator.JobDefinition{MachineType: "tpu7x-standard-4t", Topology: "2x2x1", NumSlices: 1, NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "slice-a|slice-b"}},
			wantErr: "cannot target multiple TPU slices",
		},
		{
			name: "explicit_mode_with_populated_slices_enforces_ready_validation",
			inv: &k8s.Inventory{
				LabelScheme:  k8s.SchemeTPUSlice,
				ExplicitMode: true,
				Slices:       []k8s.SliceInfo{{Name: "pending-slice", TPUType: "tpu7x", Topology: "2x2x1", Ready: false, State: "Provisioning"}},
			},
			job:     orchestrator.JobDefinition{MachineType: "tpu7x-standard-4t", Topology: "2x2x1", NumSlices: 1, NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "pending-slice"}},
			wantErr: "is not READY",
		},
		{
			name: "explicit_mode_with_populated_ready_slice_still_requires_explicit_constraint",
			inv: &k8s.Inventory{
				LabelScheme:  k8s.SchemeTPUSlice,
				ExplicitMode: true,
				Slices:       []k8s.SliceInfo{{Name: "ready-s", TPUType: "tpu7x", Topology: "2x2x1", Ready: true, NodesPerSlice: 1}},
			},
			job:     orchestrator.JobDefinition{MachineType: "tpu7x-standard-4t", Topology: "2x2x1", NumSlices: 1},
			wantErr: "target an existing READY slice via --node-constraint tpu.google.com/slice-name=<ready-slice-name>",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			orc := &GKEOrchestrator{
				mode: orchestrator.TypeK8s,
				submissionSession: submissionSession{
					inventory: tc.inv,
					addons:    addonPlan{resolved: true, jobSetEnabled: false, kueueEnabled: false},
				},
			}
			job := tc.job
			err := orc.validateTier3Workload(&job, true)
			if err == nil {
				_, err = orc.resolveAndValidateTPUSlices(&job)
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
			if got := job.NodeConstraint[k8s.TPUSliceNameLabel]; got != tc.wantSlice {
				t.Errorf("bound slice = %q, want %q", got, tc.wantSlice)
			}
		})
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
	orc := &GKEOrchestrator{
		connectivity: &connectivityChecker{
			getenv: func(string) string { return "" },
			probe:  func(context.Context) bool { probes++; return online },
		},
	}
	if orc.isConnected() || shell.IsKnownAirGapped() || probes != 1 {
		t.Fatalf("run 1 expected offline with global airgap untouched; probes=%d", probes)
	}
	online = true
	orc.resetSubmissionSession()
	if !orc.isConnected() || probes != 2 {
		t.Fatalf("run 2 after resetSubmissionSession expected online re-probe; probes=%d", probes)
	}
}

func classifyJobSetAddonForTest(orc *GKEOrchestrator) (jobSetAddonProbe, error) {
	kc, err := orc.requireKubeClient()
	if err != nil {
		return jobSetAddonProbe{}, err
	}
	raw, err := orc.classifyJobSetRaw(kc)
	if err != nil {
		return jobSetAddonProbe{}, err
	}
	return orc.finalizeJobSetProbe(raw), nil
}

func classifyKueueAddonForTest(orc *GKEOrchestrator) (kueueAddonProbe, error) {
	kc, err := orc.requireKubeClient()
	if err != nil {
		return kueueAddonProbe{}, err
	}
	raw, err := orc.classifyKueueRaw(kc)
	if err != nil {
		return kueueAddonProbe{}, err
	}
	return orc.finalizeKueueProbe(raw), nil
}

func TestClassifyAddons_ForbiddenFallsBackToAPIGroupDiscovery(t *testing.T) {
	crdForbidden := apierrors.NewForbidden(crdGVR.GroupResource(), "crd", errors.New("forbidden"))
	svcForbidden := apierrors.NewForbidden(serviceGVR.GroupResource(), jobSetWebhookServiceName, errors.New("forbidden"))
	depForbidden := apierrors.NewForbidden(deploymentGVR.GroupResource(), "kueue-controller-manager", errors.New("forbidden"))
	apiMissing := shell.CommandResult{ExitCode: 1, Stderr: "Error from server (NotFound): the server could not find the requested resource"}
	apiPresent := shell.CommandResult{ExitCode: 0, Stdout: `{"kind":"APIGroup"}`}

	t.Run("jobset_403_plus_403_with_api_group_404_is_missing", func(t *testing.T) {
		orc := newTestGKEOrchestrator(NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get --raw /apis/jobset.x-k8s.io": {apiMissing},
		}))
		orc.kubeContext = "k8s-ctx"
		orc.kubeClient = &MockKubeClient{GetErrs: map[string]error{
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
		orc := newTestGKEOrchestrator(NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get --raw /apis/jobset.x-k8s.io": {apiMissing},
		}))
		orc.kubeContext = "k8s-ctx"
		orc.kubeClient = &MockKubeClient{GetErrs: map[string]error{
			"services/" + jobSetNamespace + "/" + jobSetWebhookServiceName: svcForbidden,
		}}
		probe, err := classifyJobSetAddonForTest(orc)
		if err != nil || probe.state != addonStateMissing {
			t.Fatalf("classifyJobSetAddonForTest(404+403, API 404) = (%+v, %v), want Missing", probe, err)
		}
	})

	t.Run("jobset_403_with_api_group_200_and_svc_404_is_partial_with_disable_hint", func(t *testing.T) {
		orc := newTestGKEOrchestrator(NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get --raw /apis/jobset.x-k8s.io": {apiPresent},
		}))
		orc.kubeContext = "k8s-ctx"
		orc.kubeClient = &MockKubeClient{GetErrs: map[string]error{
			"customresourcedefinitions/" + jobSetCRDName: crdForbidden,
		}}
		probe, err := classifyJobSetAddonForTest(orc)
		if err != nil || probe.state != addonStatePartial {
			t.Fatalf("classifyJobSetAddonForTest(403+404, API 200) = (%+v, %v), want Partial", probe, err)
		}
		if partialErr := orc.partialJobSetInstallError(probe.crdExists); !strings.Contains(partialErr.Error(), disableJobSetEnvVar) {
			t.Errorf("partialJobSetInstallError missing %s hint: %v", disableJobSetEnvVar, partialErr)
		}
	})

	t.Run("kueue_403_with_api_group_404_is_missing", func(t *testing.T) {
		orc := newTestGKEOrchestrator(NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get --raw /apis/kueue.x-k8s.io": {apiMissing},
		}))
		orc.kubeContext = "k8s-ctx"
		orc.kubeClient = &MockKubeClient{GetErrs: map[string]error{
			"customresourcedefinitions/" + kueueCRDName:         crdForbidden,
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
	svcForbidden := apierrors.NewForbidden(serviceGVR.GroupResource(), jobSetWebhookServiceName, errors.New("forbidden"))
	orc := newTestGKEOrchestrator(NewMockExecutor(nil))
	orc.kubeContext = "k8s-ctx"
	orc.kubeClient = &MockKubeClient{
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
	crdForbidden := apierrors.NewForbidden(crdGVR.GroupResource(), "crd", errors.New("forbidden"))
	apiMissing := shell.CommandResult{ExitCode: 1, Stderr: "Error from server (NotFound): the server could not find the requested resource"}

	jsOrc := newTestGKEOrchestrator(NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl get --raw /apis/jobset.x-k8s.io": {apiMissing},
	}))
	jsOrc.kubeContext = "k8s-ctx"
	jsOrc.kubeClient = &MockKubeClient{
		Objects: map[string][]unstructured.Unstructured{
			"services": {testServiceObject(jobSetNamespace, jobSetWebhookServiceName)},
		},
		GetErrs: map[string]error{"customresourcedefinitions/" + jobSetCRDName: crdForbidden},
	}
	if probe, err := classifyJobSetAddonForTest(jsOrc); err != nil || probe.state != addonStatePartial {
		t.Fatalf("classifyJobSetAddonForTest(CRD 403 + Svc 200 + API 404) = (%+v, %v), want Partial", probe, err)
	}

	kOrc := newTestGKEOrchestrator(NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl get --raw /apis/kueue.x-k8s.io": {apiMissing},
	}))
	kOrc.kubeContext = "k8s-ctx"
	kOrc.kubeClient = &MockKubeClient{
		Objects: map[string][]unstructured.Unstructured{
			"deployments": {testKueueDeploymentObject("v0.15.2", 1, 1)},
		},
		GetErrs: map[string]error{"customresourcedefinitions/" + kueueCRDName: crdForbidden},
	}
	if probe, err := classifyKueueAddonForTest(kOrc); err != nil || probe.state != addonStatePartial {
		t.Fatalf("classifyKueueAddonForTest(CRD 403 + Dep 200 + API 404) = (%+v, %v), want Partial", probe, err)
	}
}

func TestResolveClusterAddons_ContinueSkipsDestructiveKueueUpgradeAndProbeRetries(t *testing.T) {
	mockExec := NewMockExecutor(nil)
	orc := newTestGKEOrchestrator(mockExec)
	orc.mode = orchestrator.TypeGKE
	orc.kubeClient = &MockKubeClient{
		Namespace: "default",
		Objects: map[string][]unstructured.Unstructured{
			"customresourcedefinitions": {testCRDObject(kueueCRDName)},
			"deployments":               {testKueueDeploymentObject("v0.10.2", 1, 1)},
			"endpointslices":            {testEndpointSliceObject("kueue-system", "kueue-webhook-service", true, "10.0.0.3")},
		},
		FilterLabels: true,
	}
	orc.isInteractiveFunc = func() bool { return true }
	var capturedPrompt string
	orc.promptLineFunc = func(p string) (string, bool) {
		capturedPrompt = p
		return "2", true
	}
	orc.connectivity = &connectivityChecker{
		getenv: func(string) string { return "" },
		probe:  func(context.Context) bool { return true },
	}
	origYesNo := shell.PromptYesNo
	t.Cleanup(func() { shell.PromptYesNo = origYesNo })
	shell.PromptYesNo = func(string) bool {
		t.Fatal("destructive Kueue reinstall prompt must not run when user chose [2] Continue")
		return false
	}
	origYesNoDefaultNo := shell.PromptYesNoDefaultNo
	t.Cleanup(func() { shell.PromptYesNoDefaultNo = origYesNoDefaultNo })
	shell.PromptYesNoDefaultNo = func(string) bool {
		t.Fatal("destructive Kueue reinstall prompt must not run when user chose [2] Continue")
		return false
	}
	if err := orc.resolveClusterAddons(&orchestrator.JobDefinition{ClusterName: "gke-clus"}, false); err != nil {
		t.Fatalf("resolveClusterAddons([2] Continue with old Kueue) err = %v", err)
	}
	if !strings.Contains(capturedPrompt, "upgrade Kueue (v0.10.2 ->") || !strings.Contains(capturedPrompt, "keeping Kueue v0.10.2") {
		t.Errorf("prompt must disclose Kueue upgrade in [1]/[2], got:\n%s", capturedPrompt)
	}
	if orc.jobSetEnabled() || !orc.kueueEnabled() {
		t.Errorf("addons = (jobSet=%v kueue=%v), want (false, true)", orc.jobSetEnabled(), orc.kueueEnabled())
	}

	// probeURLConnectivity retries once on transient HTTP 5xx failure within one shared deadline.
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

	// probeURLConnectivity rejects cross-host captive-portal redirects and does not retry 4xx.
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

func TestValidateTier3Workload_GKECoSchedulingAndOfflineProbeWarn(t *testing.T) {
	gkeTier3 := &GKEOrchestrator{
		mode:              orchestrator.TypeGKE,
		submissionSession: submissionSession{addons: addonPlan{resolved: true, jobSetEnabled: false}},
	}
	multiHostJob := orchestrator.JobDefinition{MachineType: "ct6e-standard-4t", Topology: "2x4", NodesPerSlice: 2, NumSlices: 1}
	if err := gkeTier3.validatePostHardwareChecks(&StorageManager{orchestrator: gkeTier3}, &multiHostJob, JobProfile{IsTPU: true}); err == nil || !strings.Contains(err.Error(), k8s.GKENodePoolLabel) {
		t.Fatalf("validatePostHardwareChecks(multi-host GKE unpinned) err = %v, want nodepool pinning error", err)
	}
	if err := gkeTier3.validateTier3Workload(&multiHostJob, true); err == nil || !strings.Contains(err.Error(), k8s.GKENodePoolLabel) {
		t.Fatalf("validateTier3Workload(multi-host GKE unpinned) err = %v, want nodepool pinning error", err)
	}
	multiHostJob.NodeConstraint = map[string]string{k8s.GKENodePoolLabel: "tpu-np-1|tpu-np-2"}
	if err := gkeTier3.validateTier3Workload(&multiHostJob, true); err == nil || !strings.Contains(err.Error(), k8s.GKENodePoolLabel) {
		t.Fatalf("validateTier3Workload(multi-host GKE pipe-delimited pools) err = %v, want rejection", err)
	}
	multiHostJob.NodeConstraint = map[string]string{k8s.GKENodePoolLabel: "tpu-np-1"}
	if err := gkeTier3.validateTier3Workload(&multiHostJob, true); err != nil {
		t.Fatalf("validateTier3Workload(multi-host GKE pinned) err = %v, want nil", err)
	}

	// Failing connectivity probe with GCLUSTER_AIR_GAPPED unset must emit WARN (not INFO Air-gapped).
	t.Cleanup(func() { shell.SetDefaultAirGapped(false) })
	shell.SetDefaultAirGapped(false)
	snap, restore := logging.CaptureForTesting(t)
	defer restore()
	probeOrc := &GKEOrchestrator{
		mode:              orchestrator.TypeGKE,
		isInteractiveFunc: func() bool { return false },
		connectivity: &connectivityChecker{
			getenv: func(string) string { return "" },
			probe:  func(context.Context) bool { return false },
		},
	}
	actions, err := probeOrc.decideMissingAddonActions(true, true, false, "", false, false)
	if err != nil || actions.any() || shell.IsKnownAirGapped() || !probeOrc.isOfflineForAddons() {
		t.Fatalf("decideMissingAddonActions(probe failure) = (actions=%+v, err=%v, globalAirGap=%v, offline=%v)", actions, err, shell.IsKnownAirGapped(), probeOrc.isOfflineForAddons())
	}
	_, errLogs := snap()
	if !strings.Contains(errLogs, "Outbound connectivity check") {
		t.Errorf("expected WARN for outbound connectivity failure, got stderr logs:\n%s", errLogs)
	}
}

func TestClassifyAddons_Confirmed404CRDWith403CompanionAnd200GroupStaysPartial(t *testing.T) {
	mockExec := NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl get --raw /apis/kueue.x-k8s.io":  {{ExitCode: 0, Stdout: `{"kind":"APIGroup"}`}},
		"kubectl get --raw /apis/jobset.x-k8s.io": {{ExitCode: 0, Stdout: `{"kind":"APIGroup"}`}},
	})
	orc := newTestGKEOrchestrator(mockExec)
	orc.kubeContext = "tenant-ctx"
	orc.kubeClient = &MockKubeClient{GetErrs: map[string]error{
		"deployments/kueue-system/kueue-controller-manager":            apierrors.NewForbidden(deploymentGVR.GroupResource(), "kueue-controller-manager", errors.New("forbidden")),
		"services/" + jobSetNamespace + "/" + jobSetWebhookServiceName: apierrors.NewForbidden(serviceGVR.GroupResource(), jobSetWebhookServiceName, errors.New("forbidden")),
	}}
	kProbe, err := classifyKueueAddonForTest(orc)
	if err != nil || kProbe.state != addonStatePartial {
		t.Fatalf("classifyKueueAddonForTest(404 CRD + 403 deploy + 200 group) = (%+v, %v), want Partial", kProbe, err)
	}
	jsProbe, err := classifyJobSetAddonForTest(orc)
	if err != nil || jsProbe.state != addonStatePartial {
		t.Fatalf("classifyJobSetAddonForTest(404 CRD + 403 svc + 200 group) = (%+v, %v), want Partial", jsProbe, err)
	}
}

func TestResolveClusterAddons_OfflineOutdatedKueueWarnsAndContinues(t *testing.T) {
	mockExec := NewMockExecutor(nil)
	orc := newTestGKEOrchestrator(mockExec)
	orc.mode = orchestrator.TypeGKE
	kc := testHealthyAddonsKubeClient("default")
	kc.Objects["deployments"] = []unstructured.Unstructured{testKueueDeploymentObject("v0.10.2", 1, 1)}
	orc.kubeClient = kc
	orc.connectivity = &connectivityChecker{
		getenv: func(k string) string {
			if k == shell.AirGappedEnvVar {
				return "true"
			}
			return ""
		},
	}
	if err := orc.resolveClusterAddons(&orchestrator.JobDefinition{ClusterName: "gke-clus"}, false); err != nil {
		t.Fatalf("resolveClusterAddons(air-gapped older Kueue) err = %v, want nil", err)
	}
	if len(commandsWithPrefix(mockExec, "kubectl delete")) != 0 || len(commandsWithPrefix(mockExec, "kubectl apply")) != 0 {
		t.Errorf("air-gapped older Kueue must not delete or reinstall: calls=%v", mockExec.calls)
	}
}

func TestInstallMissingAddons_ChecksCanIAndLiveJobSetObjectsBeforeInstallingKueue(t *testing.T) {
	canIYes := make([]shell.CommandResult, len(addonInstallPermissionChecks))
	for i := range canIYes {
		canIYes[i] = shell.CommandResult{ExitCode: 0, Stdout: "yes"}
	}
	mockExec := NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl auth can-i": canIYes,
	})
	orc := newTestGKEOrchestrator(mockExec)
	orc.kubeClient = &MockKubeClient{
		Objects: map[string][]unstructured.Unstructured{
			"deployments": {{Object: map[string]interface{}{
				"metadata": map[string]interface{}{"name": "jobset-controller-manager", "namespace": jobSetNamespace},
			}}},
		},
	}
	plan := addonPlan{}
	err := orc.executeAddonActions("gke-clus", kueueAddonProbe{state: addonStateMissing}, addonActions{installJobSet: true, installKueue: true}, false, &plan)
	if err == nil || !strings.Contains(err.Error(), "gcluster made no changes") {
		t.Fatalf("executeAddonActions(leftover JobSet) err = %v, want made no changes error", err)
	}
	if len(commandsWithPrefix(mockExec, "kubectl apply")) != 0 {
		t.Errorf("must not apply Kueue before checkNoLiveJobSetObjects passes; calls=%v", mockExec.calls)
	}
	if got := len(commandsWithPrefix(mockExec, "kubectl auth can-i")); got != len(addonInstallPermissionChecks) {
		t.Errorf("expected single %d-check can-i pass, got %d", len(addonInstallPermissionChecks), got)
	}
}

func TestResolveClusterAddons_OutdatedKueueDeclinedBeforeJobSetInstallAndCRDPreserved(t *testing.T) {
	t.Run("declining_outdated_kueue_aborts_before_installing_jobset", func(t *testing.T) {
		origPrompt := shell.PromptYesNo
		t.Cleanup(func() { shell.PromptYesNo = origPrompt })
		shell.PromptYesNo = func(string) bool {
			t.Fatal("expected PromptYesNoDefaultNo, not PromptYesNo, for destructive Kueue reinstall")
			return false
		}
		origPromptNo := shell.PromptYesNoDefaultNo
		t.Cleanup(func() { shell.PromptYesNoDefaultNo = origPromptNo })
		shell.PromptYesNoDefaultNo = func(string) bool { return false }

		canIYes := slices.Repeat([]shell.CommandResult{{ExitCode: 0, Stdout: "yes"}}, len(addonInstallPermissionChecks))
		mockExec := NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl auth can-i": canIYes,
		})
		orc := newTestGKEOrchestrator(mockExec)
		orc.mode = orchestrator.TypeGKE
		orc.kubeClient = &MockKubeClient{
			Namespace: "default",
			Objects: map[string][]unstructured.Unstructured{
				"customresourcedefinitions": {testCRDObject(kueueCRDName)},
				"deployments":               {testKueueDeploymentObject("v0.10.2", 1, 0)},
			},
		}
		orc.isInteractiveFunc = func() bool { return true }
		orc.promptLineFunc = func(string) (string, bool) { return "1", true }
		orc.connectivity = &connectivityChecker{
			getenv: func(string) string { return "" },
			probe:  func(context.Context) bool { return true },
		}
		err := orc.resolveClusterAddons(&orchestrator.JobDefinition{ClusterName: "gke-clus"}, false)
		if err == nil || !strings.Contains(err.Error(), "user declined to re-install Kueue") {
			t.Fatalf("resolveClusterAddons() err = %v, want declined Kueue reinstall", err)
		}
		if len(commandsWithPrefix(mockExec, "kubectl apply")) != 0 {
			t.Errorf("must not install JobSet before outdated Kueue reinstall is confirmed; calls=%v", mockExec.calls)
		}
	})

	t.Run("resolveForbiddenAddonPresence_preserves_confirmed_200_crd", func(t *testing.T) {
		crd, comp := resolveForbiddenAddonPresence(false, true, false, true, true)
		if !crd || comp {
			t.Errorf("resolveForbiddenAddonPresence(present=false, crd200, dep403) = (%v, %v), want (true, false) for Partial", crd, comp)
		}
	})
}

func TestResolveClusterAddons_NonInteractiveOutdatedKueueFailsFast(t *testing.T) {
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
		buildKubeState func() *MockKubeClient
	}{
		{
			name: "missing_jobset_and_outdated_kueue",
			buildKubeState: func() *MockKubeClient {
				return &MockKubeClient{
					Namespace: "default",
					Objects: map[string][]unstructured.Unstructured{
						"customresourcedefinitions": {testCRDObject(kueueCRDName)},
						"deployments":               {testKueueDeploymentObject("v0.10.2", 1, 0)},
					},
				}
			},
		},
		{
			name: "jobset_installed_and_outdated_kueue",
			buildKubeState: func() *MockKubeClient {
				kc := testHealthyAddonsKubeClient("default")
				kc.Objects["deployments"] = []unstructured.Unstructured{testKueueDeploymentObject("v0.10.2", 1, 1)}
				return kc
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			canIYes := slices.Repeat([]shell.CommandResult{{ExitCode: 0, Stdout: "yes"}}, len(addonInstallPermissionChecks))
			mockExec := NewMockExecutor(map[string][]shell.CommandResult{
				"kubectl auth can-i": canIYes,
			})
			orc := newTestGKEOrchestrator(mockExec)
			orc.mode = orchestrator.TypeGKE
			orc.kubeClient = tc.buildKubeState()
			orc.isInteractiveFunc = func() bool { return false }
			orc.connectivity = &connectivityChecker{
				getenv: func(string) string { return "" },
				probe:  func(context.Context) bool { return true },
			}
			err := orc.resolveClusterAddons(&orchestrator.JobDefinition{ClusterName: "gke-clus"}, false)
			if err == nil || !strings.Contains(err.Error(), "interactive terminal") || !strings.Contains(err.Error(), disableKueueEnvVar+"=1") {
				t.Fatalf("resolveClusterAddons(%s) err = %v, want non-interactive guidance with %s=1", tc.name, err, disableKueueEnvVar)
			}
			if len(commandsWithPrefix(mockExec, "kubectl apply")) != 0 || len(commandsWithPrefix(mockExec, "kubectl delete")) != 0 {
				t.Errorf("must not mutate cluster in non-interactive outdated Kueue path; calls=%v", mockExec.calls)
			}
		})
	}
}

func TestAddonAndTier3EdgeCases(t *testing.T) {
	t.Run("configureClusterEnvironment_unqueued_clears_queue_and_warns", func(t *testing.T) {
		orc := &GKEOrchestrator{
			namespace:         "default",
			submissionSession: submissionSession{addons: addonPlan{resolved: true, jobSetEnabled: true, kueueEnabled: false}},
		}
		job := orchestrator.JobDefinition{KueueQueueName: "team-q"}
		if err := orc.configureClusterEnvironment(&job); err != nil {
			t.Fatalf("configureClusterEnvironment(!kueueEnabled) err = %v", err)
		}
		if job.KueueQueueName != "" {
			t.Errorf("expected KueueQueueName cleared when Kueue is disabled, got %q", job.KueueQueueName)
		}
	})

	t.Run("validateTier3FlagsWithWarn_pathways_and_restarts_warning", func(t *testing.T) {
		orc := &GKEOrchestrator{
			submissionSession: submissionSession{addons: addonPlan{resolved: true, jobSetEnabled: false}},
		}
		if err := orc.validateTier3FlagsWithWarn(&orchestrator.JobDefinition{IsPathwaysJob: true}, true); err == nil || !strings.Contains(err.Error(), "Pathways") {
			t.Errorf("validateTier3FlagsWithWarn(Pathways) = %v, want Pathways error", err)
		}
		snapLogs, restoreLogs := logging.CaptureForTesting(t)
		defer restoreLogs()
		if err := orc.validateTier3FlagsWithWarn(&orchestrator.JobDefinition{MaxRestarts: 3}, true); err != nil {
			t.Fatalf("validateTier3FlagsWithWarn(MaxRestarts=3) err = %v", err)
		}
		_, warnOut := snapLogs()
		if !strings.Contains(warnOut, "--restarts=3") {
			t.Errorf("expected --restarts warning, got %q", warnOut)
		}
	})

	t.Run("isJobSetAPIAbsent_caches_per_context_and_reprobes_on_switch", func(t *testing.T) {
		mockExec := NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get --raw /apis/jobset.x-k8s.io": {
				{ExitCode: 1, Stderr: "Error from server (NotFound): not found"},
				{ExitCode: 0, Stdout: "{}"},
			},
		})
		orc := newTestGKEOrchestrator(mockExec)
		orc.kubeContext = "ctx-a"
		forb := apierrors.NewForbidden(jobSetGVR.GroupResource(), "j1", errors.New("denied"))
		if !orc.isJobSetAPIAbsent(forb) || !orc.isJobSetAPIAbsent(forb) {
			t.Fatalf("expected cached absent=true on ctx-a")
		}
		if got := len(mockExec.calls); got != 1 {
			t.Errorf("expected 1 probe on ctx-a, got %d", got)
		}
		orc.kubeContext = "ctx-b"
		if orc.isJobSetAPIAbsent(forb) {
			t.Errorf("expected absent=false after context switch to ctx-b")
		}
		if got := len(mockExec.calls); got != 2 {
			t.Errorf("expected reprobe on ctx-b (2 total), got %d", got)
		}
	})
}

func TestJobSetProbeAndInstallRBACEdgeCases(t *testing.T) {
	t.Run("checkGVRResourceExists_wraps_transport_error", func(t *testing.T) {
		transportErr := errors.New("connection refused")
		kc := &MockKubeClient{GetErr: transportErr}
		if _, _, err := checkGVRResourceExists(kc, crdGVR, "crd", "jobsets.jobset.x-k8s.io", ""); !errors.Is(err, transportErr) {
			t.Errorf("checkGVRResourceExists() err = %v, want wrapped %v", err, transportErr)
		}
	})

	t.Run("preflightAddonMutations_checks_rbac_for_jobset_only", func(t *testing.T) {
		mockExec := NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl auth can-i": {{ExitCode: 0, Stdout: "no"}},
		})
		orc := newTestGKEOrchestrator(mockExec)
		if err := orc.preflightAddonMutations("clus", addonActions{installJobSet: true}); err == nil || !strings.Contains(err.Error(), "missing RBAC permissions") {
			t.Errorf("preflightAddonMutations(installJobSet) err = %v, want missing RBAC permissions", err)
		}
	})

	t.Run("checkServiceEndpointsReady_client_init_error_fails_fast", func(t *testing.T) {
		initErr := errors.New("kubeconfig unreadable")
		orc := &GKEOrchestrator{
			kubeContext:      "broken-ctx",
			kubeconfigLoader: func() (*clientcmdapi.Config, error) { return nil, initErr },
		}
		ready, forbidden, err := orc.checkServiceEndpointsReady("kueue-system", "kueue-webhook-service")
		if ready || forbidden || !errors.Is(err, initErr) || errors.Is(err, errEndpointsUnreadable) {
			t.Errorf("checkServiceEndpointsReady(initErr) = (%v, %v, %v), want fail-fast wrapped initErr (not errEndpointsUnreadable)", ready, forbidden, err)
		}
	})
}

func TestValidateTPUSliceScheduling_DynamicAndStaticRules(t *testing.T) {
	readyInv := &k8s.Inventory{
		LabelScheme: k8s.SchemeTPUSlice,
		Slices: []k8s.SliceInfo{
			{Name: "ready-slice", TPUType: "tpu7x", Topology: "2x2x1", Ready: true, NodesPerSlice: 1},
			{Name: "pending-slice", TPUType: "tpu7x", Topology: "2x2x2", Ready: false, State: "Provisioning"},
		},
	}
	tests := []struct {
		name          string
		inv           *k8s.Inventory
		jobSetEnabled bool
		job           orchestrator.JobDefinition
		wantErr       string
	}{
		{
			name:          "unnamed_tpu_job_on_tpu_slice_allowed_for_jobset",
			inv:           readyInv,
			jobSetEnabled: true,
			job:           orchestrator.JobDefinition{ComputeType: "tpu7x-standard-4t", Topology: "2x2x1", NumSlices: 1},
		},
		{
			name:          "unnamed_tpu_job_on_tpu_slice_rejected_for_tier3",
			inv:           readyInv,
			jobSetEnabled: false,
			job:           orchestrator.JobDefinition{ComputeType: "tpu7x-standard-4t", Topology: "2x2x1", NumSlices: 1},
			wantErr:       k8s.TPUSliceNameLabel,
		},
		{
			name:          "named_ready_slice_passes",
			inv:           readyInv,
			jobSetEnabled: true,
			job:           orchestrator.JobDefinition{ComputeType: "tpu7x-standard-4t", Topology: "2x2x1", NumSlices: 1, NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "ready-slice"}},
		},
		{
			name:          "named_pending_slice_rejected",
			inv:           readyInv,
			jobSetEnabled: true,
			job:           orchestrator.JobDefinition{ComputeType: "tpu7x-standard-4t", Topology: "2x2x2", NumSlices: 1, NodeConstraint: map[string]string{k8s.TPUSliceNameLabel: "pending-slice"}},
			wantErr:       "is not READY",
		},
		{
			name:          "cpu_job_on_tpu_slice_passes_without_slice_name",
			inv:           readyInv,
			jobSetEnabled: true,
			job:           orchestrator.JobDefinition{ComputeType: "n2-standard-8", NumSlices: 1, NodesPerSlice: 1},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			orc := &GKEOrchestrator{
				mode: orchestrator.TypeK8s,
				submissionSession: submissionSession{
					inventory: tc.inv,
					addons:    addonPlan{resolved: true, jobSetEnabled: tc.jobSetEnabled, kueueEnabled: false},
				},
			}
			job := tc.job
			_, _, _, err := orc.resolveK8sHardwareRequirements(&job)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("resolveK8sHardwareRequirements() unexpected err = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("resolveK8sHardwareRequirements() err = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestHasGKENodePoolLabel_MultiPool(t *testing.T) {
	poolWithLabel := &k8s.PoolCapacity{MachineType: "ct6e-standard-4t", NodePoolName: "tpu-pool"}
	poolWithoutLabel := &k8s.PoolCapacity{MachineType: "n2-standard-8", NodePoolName: ""}
	gkeInv := &k8s.Inventory{
		LabelScheme: k8s.SchemeGKE,
		PoolNames:   []string{"tpu", "cpu"},
		Pools: map[string]k8s.PoolCapacity{
			"tpu": *poolWithLabel,
			"cpu": *poolWithoutLabel,
		},
	}
	orcGKE := &GKEOrchestrator{mode: orchestrator.TypeK8s, submissionSession: submissionSession{inventory: gkeInv}}
	if !orcGKE.hasGKENodePoolLabel("ct6e-standard-4t", poolWithLabel) {
		t.Errorf("expected true for target pool with NodePoolName")
	}
	if orcGKE.hasGKENodePoolLabel("n2-standard-8", poolWithoutLabel) {
		t.Errorf("expected false for target pool without NodePoolName even when another pool has one")
	}
	if !orcGKE.hasGKENodePoolLabel("a3-highgpu-8g", nil) {
		t.Errorf("expected true for scaled-to-zero target pool on SchemeGKE cluster where other pools carry gke-nodepool")
	}

	orcExplicit := &GKEOrchestrator{mode: orchestrator.TypeK8s, submissionSession: submissionSession{
		inventory: &k8s.Inventory{LabelScheme: k8s.SchemeGKE, ExplicitMode: true},
	}}
	if !orcExplicit.hasGKENodePoolLabel("ct6e-standard-4t", nil) {
		t.Errorf("expected true for SchemeGKE in ExplicitMode")
	}

	orcGeneric := &GKEOrchestrator{mode: orchestrator.TypeK8s, submissionSession: submissionSession{
		inventory: &k8s.Inventory{LabelScheme: k8s.SchemeGeneric, PoolNames: []string{"tpu"}, Pools: map[string]k8s.PoolCapacity{"tpu": *poolWithLabel}},
	}}
	if orcGeneric.hasGKENodePoolLabel("ct6e-standard-4t", poolWithLabel) {
		t.Errorf("expected false for SchemeGeneric")
	}
}

func TestClassifyBothAddons_ErrorPrecedenceAnd401FailFast(t *testing.T) {
	jsErr := errors.New("jobset apiserver timeout")
	kErr := errors.New("kueue apiserver timeout")

	t.Run("kueue error returned when jobset probe succeeds", func(t *testing.T) {
		orc := newTestGKEOrchestrator(NewMockExecutor(nil))
		orc.kubeClient = &MockKubeClient{
			GetErrs: map[string]error{
				"customresourcedefinitions/" + kueueCRDName: kErr,
			},
		}
		if _, _, err := orc.classifyBothAddons(); !errors.Is(err, kErr) {
			t.Fatalf("classifyBothAddons(kueueErr) err = %v, want wrapped %v", err, kErr)
		}
	})

	t.Run("jobset error takes deterministic precedence when both probes fail", func(t *testing.T) {
		orc := newTestGKEOrchestrator(NewMockExecutor(nil))
		orc.kubeClient = &MockKubeClient{
			GetErrs: map[string]error{
				"customresourcedefinitions/" + jobSetCRDName: jsErr,
				"customresourcedefinitions/" + kueueCRDName:  kErr,
			},
		}
		if _, _, err := orc.classifyBothAddons(); !errors.Is(err, jsErr) {
			t.Fatalf("classifyBothAddons(both fail) err = %v, want wrapped %v", err, jsErr)
		}
	})

	t.Run("probeServiceEndpointsReadyWithClient fails fast unwrapped on 401 Unauthorized", func(t *testing.T) {
		unauth := apierrors.NewUnauthorized("token expired")
		kc := &MockKubeClient{
			ListErrs: map[string]error{"endpointslices": unauth},
		}
		ready, forbidden, err := probeServiceEndpointsReadyWithClient(kc, "kueue-system", "kueue-webhook-service")
		if ready || forbidden || !errors.Is(err, unauth) || errors.Is(err, errEndpointsUnreadable) {
			t.Fatalf("probeServiceEndpointsReadyWithClient(401) = (%v, %v, %v), want unwrapped 401 error", ready, forbidden, err)
		}
	})

	t.Run("validateTargetNamespaceExists pins --context in remediation hint", func(t *testing.T) {
		orc := newTestGKEOrchestrator(NewMockExecutor(nil))
		orc.namespace = "missing-ns"
		orc.kubeContext = "gke_proj_us-central1_clus"
		orc.kubeClient = &MockKubeClient{
			GetFunc: func(gvr schema.GroupVersionResource, _, name string) (*unstructured.Unstructured, error) {
				return nil, apierrors.NewNotFound(gvr.GroupResource(), name)
			},
		}
		err := orc.validateTargetNamespaceExists("clus", "us-central1", "proj")
		if err == nil || !strings.Contains(err.Error(), "kubectl --context gke_proj_us-central1_clus create namespace missing-ns") {
			t.Fatalf("validateTargetNamespaceExists() err = %v, want pinned kubectl create namespace hint", err)
		}
	})
}
