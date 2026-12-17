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
	"os"
	"path/filepath"
	"strings"
	"testing"

	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/internal/k8stest"
	"hpc-toolkit/pkg/shell"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

func makeTestTPUNode(name, instanceType, tpuAlloc string, names ...string) unstructured.Unstructured {
	rawNames := make([]any, len(names))
	for i, n := range names {
		rawNames[i] = n
	}
	return unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Node",
			"metadata": map[string]any{
				"name":   name,
				"labels": map[string]any{"node.kubernetes.io/instance-type": instanceType},
			},
			"status": map[string]any{
				"allocatable": map[string]any{"google.com/tpu": tpuAlloc},
				"images":      []any{map[string]any{"names": rawNames}},
			},
		},
	}
}

func TestValidateTelemetryPort(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		port    int
		wantErr string
	}{
		{port: DefaultTelemetryCollectorPort},
		{port: 9095},
		{port: 8430},
		{port: 8439},
		{port: 0, wantErr: "between 1 and 65535"},
		{port: -1, wantErr: "between 1 and 65535"},
		{port: 65536, wantErr: "between 1 and 65535"},
		{port: 8431, wantErr: "libtpu runtime metrics"},
		{port: 8435, wantErr: "libtpu runtime metrics"},
		{port: 8438, wantErr: "libtpu runtime metrics"},
		{port: tpuSliceBuilderPort, wantErr: "SliceBuilder"},
		{port: 8475},
		{port: minTPUProcessPort, wantErr: "multi-process"},
		{port: 8477, wantErr: "multi-process"},
		{port: maxTPUProcessPort, wantErr: "multi-process"},
		{port: 8480},
		{port: telemetryCollectorHealthPort, wantErr: "health-check"},
	} {
		err := ValidateTelemetryPort(tc.port)
		if tc.wantErr == "" && err != nil {
			t.Errorf("ValidateTelemetryPort(%d) = %v, want nil", tc.port, err)
		} else if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
			t.Errorf("ValidateTelemetryPort(%d) = %v, want substring %q", tc.port, err, tc.wantErr)
		}
	}
}

func TestAmbientTelemetryImage(t *testing.T) {
	t.Setenv(TelemetryImageEnvVar, "  reg.local/env-collector:v1  ")
	if got := AmbientTelemetryImage(orchestrator.JobDefinition{}, nil); got != "reg.local/env-collector:v1" {
		t.Errorf("AmbientTelemetryImage(nil getenv) = %q, want trimmed env value", got)
	}
	customGetenv := func(k string) string {
		if k == TelemetryImageEnvVar {
			return "  reg.local/custom-collector:v2  "
		}
		return ""
	}
	if got := AmbientTelemetryImage(orchestrator.JobDefinition{}, customGetenv); got != "reg.local/custom-collector:v2" {
		t.Errorf("AmbientTelemetryImage(custom getenv) = %q, want custom value", got)
	}
	if got := AmbientTelemetryImage(orchestrator.JobDefinition{MLDiagnosticsImageSpecified: true}, customGetenv); got != "" {
		t.Errorf("AmbientTelemetryImage(specified) = %q, want empty", got)
	}
}

func TestDiscoverTelemetryImage_Errors(t *testing.T) {
	const mt = "tpu-v6e-slice"
	noCollector := &stubResourceLister{items: []unstructured.Unstructured{makeTestTPUNode("tpu-0", mt, "4", "reg.local/pause:3.9")}}
	forbidden := &stubResourceLister{err: apierrors.NewForbidden(schema.GroupResource{Resource: "nodes"}, "", errors.New("denied"))}
	for _, tc := range []struct {
		name   string
		lister resourceLister
		want   string
	}{
		{name: "nil client", lister: nil, want: "without an active Kubernetes client"},
		{name: "list error", lister: &stubResourceLister{err: errors.New("boom")}, want: "boom"},
		{name: "forbidden", lister: forbidden, want: "lacking permission to list cluster nodes"},
		{name: "no TPU nodes", lister: &stubResourceLister{}, want: "scaled to zero"},
		{name: "TPU node without collector", lister: noCollector, want: "across 1 TPU node(s)"},
	} {
		_, err := discoverTelemetryImage(tc.lister, mt)
		if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "--ml-diagnostics-image") {
			t.Errorf("%s: discoverTelemetryImage() error = %v, want substring %q plus the --ml-diagnostics-image hint", tc.name, err, tc.want)
		}
	}
}

func TestDiscoverTelemetryImage_PicksHighestSemver(t *testing.T) {
	const mt = "tpu-v6e-slice"
	// Lexical ordering would pick v1.9.0; semver ordering must pick v1.10.0. Nodes of another instance type
	// and the workload-observability-agent / digest buckets must not outrank the matching node's tagged image.
	nodesLister := &stubResourceLister{
		items: []unstructured.Unstructured{
			makeTestTPUNode("other-mt", "ct5p-hightpu-4t", "4", "reg.local/ai-telemetry-collector:v99.0.0"),
			makeTestTPUNode("matching-mt", mt, "4",
				"reg.local/workload-observability-agent:v9.0.0",
				"reg.local/ai-telemetry-collector@sha256:9999",
				"reg.local/ai-telemetry-collector:v1.9.0",
				"reg.local/ai-telemetry-collector:v1.10.0",
			),
		},
	}
	if got, err := discoverTelemetryImage(nodesLister, mt); err != nil || got != "reg.local/ai-telemetry-collector:v1.10.0" {
		t.Errorf("discoverTelemetryImage() = (%q, %v), want reg.local/ai-telemetry-collector:v1.10.0", got, err)
	}
	if nodesLister.gotGVR != NodeGVR || nodesLister.gotNS != "" {
		t.Errorf("listed (%v, ns=%q), want cluster-scoped %v", nodesLister.gotGVR, nodesLister.gotNS, NodeGVR)
	}
	if got, err := discoverTelemetryImage(nodesLister, "unknown-mt"); err != nil || got != "reg.local/ai-telemetry-collector:v99.0.0" {
		t.Errorf("without a matching instance type, want the newest image across all TPU nodes, got (%q, %v)", got, err)
	}
}

func TestCompareImageRefs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		a, b string
		want int
	}{
		{"r/c:v1.10.0", "r/c:v1.9.0", 1},
		{"r/c:v2", "r/c:v1.10.0", 1},
		{"r/c:1.2.3", "r/c:v1.2.3-rc1", 1},
		{"a/c:v1.2.3", "b/c:v1.2.3", -1},
		{"r/c:20250115", "r/c:v0.1.0", -1},
		{"r/c:20250115", "r/c:20260301", -1},
		{"r/c:latest", "r/c:v0.1.0", -1},
		{"r/c@sha256:aaa", "r/c@sha256:bbb", -1},
		{"localhost:5000/c:v1.10.0", "localhost:5000/c:v1.9.0", 1},
		{"r/c:v1.10.0@sha256:aaa", "r/c:v1.9.0@sha256:bbb", 1},
	} {
		got := compareImageRefs(tc.a, tc.b)
		if (got > 0) != (tc.want > 0) || (got < 0) != (tc.want < 0) {
			t.Errorf("compareImageRefs(%q, %q) = %d, want sign of %d", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestClassifyCollectorImageBucket(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		ref  string
		want int
	}{
		{"reg.local/ai-telemetry-collector:v1.2.3", 0},
		{"localhost:5000/ai-telemetry-collector:latest", 0},
		{"reg.local/ai-telemetry-collector@sha256:aaa", 1},
		{"reg.local/ai-telemetry-collector:v1.2.3@sha256:aaa", 1},
		{"reg.local/workload-observability-agent:v1.2.3", 2},
		{"reg.local/workload-observability-agent@sha256:aaa", 3},
		{"reg.local/workload-observability-agent:v1.2.3@sha256:aaa", 3},
		{"reg.local/other:v1", -1},
		{"reg.local/ai-telemetry-collector/", -1},
		{"", -1},
	} {
		if got := classifyCollectorImageBucket(tc.ref); got != tc.want {
			t.Errorf("classifyCollectorImageBucket(%q) = %d, want %d", tc.ref, got, tc.want)
		}
	}
}

func TestTelemetryDefaultsAndPodValidation(t *testing.T) {
	t.Parallel()
	if got := EffectiveTelemetryPort("reg/img:v1", 0); got != DefaultTelemetryCollectorPort {
		t.Errorf("EffectiveTelemetryPort unset = %d, want %d", got, DefaultTelemetryCollectorPort)
	}
	if got := EffectiveTelemetryPort("reg/img:v1", 9095); got != 9095 {
		t.Errorf("EffectiveTelemetryPort explicit = %d, want 9095", got)
	}
	if got := EffectiveTelemetryPort("", 0); got != 0 {
		t.Errorf("EffectiveTelemetryPort without sidecar = %d, want 0", got)
	}
	env := WithTelemetryEnv(map[string]string{"CUSTOM": "1"})
	if env["TPU_RUNTIME_METRICS_PORTS"] != defaultTPURuntimeMetricsPorts || env["CUSTOM"] != "1" {
		t.Errorf("unexpected WithTelemetryEnv: %+v", env)
	}
	override := WithTelemetryEnv(map[string]string{"TPU_RUNTIME_METRICS_PORTS": "9999"})
	if override["TPU_RUNTIME_METRICS_PORTS"] != "9999" {
		t.Errorf("expected user override to win, got %+v", override)
	}

}

func TestValidatePodTelemetry(t *testing.T) {
	t.Parallel()
	always := corev1.ContainerRestartPolicyAlways
	okLabels := map[string]string{TPUWorkloadNameLabel: "job-1"}
	sidecar := corev1.Container{Name: TelemetryCollectorContainerName, RestartPolicy: &always, Ports: []corev1.ContainerPort{{ContainerPort: 8889}}}
	for _, tc := range []struct {
		name    string
		pod     corev1.PodSpec
		labels  map[string]string
		wantErr string
	}{
		{name: "native sidecar and label", pod: corev1.PodSpec{InitContainers: []corev1.Container{sidecar}}, labels: okLabels},
		{name: "no init containers", pod: corev1.PodSpec{}, labels: okLabels, wantErr: "missing native sidecar"},
		{name: "plain init container without restartPolicy", pod: corev1.PodSpec{InitContainers: []corev1.Container{{Name: TelemetryCollectorContainerName}}}, labels: okLabels, wantErr: "restartPolicy: Always"},
		{name: "label mismatch", pod: corev1.PodSpec{InitContainers: []corev1.Container{sidecar}}, labels: map[string]string{TPUWorkloadNameLabel: "other"}, wantErr: TPUWorkloadNameLabel},
		{name: "metrics port declared by workload container", pod: corev1.PodSpec{InitContainers: []corev1.Container{sidecar}, Containers: []corev1.Container{{Name: "pathways-worker", Ports: []corev1.ContainerPort{{ContainerPort: 8889}}}}}, labels: okLabels, wantErr: `declared by container "pathways-worker"`},
		{name: "metrics port declared by another init container", pod: corev1.PodSpec{InitContainers: []corev1.Container{{Name: "colocated-python-sidecar", Ports: []corev1.ContainerPort{{ContainerPort: 8889}}}, sidecar}}, labels: okLabels, wantErr: `declared by container "colocated-python-sidecar"`},
		{name: "other ports do not clash", pod: corev1.PodSpec{InitContainers: []corev1.Container{sidecar}, Containers: []corev1.Container{{Name: "w", Ports: []corev1.ContainerPort{{ContainerPort: 8080}}}}}, labels: okLabels},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidatePodTelemetry("pod", "hint", "job-1", tc.pod, tc.labels)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("ValidatePodTelemetry() = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || !strings.Contains(err.Error(), "hint") {
				t.Fatalf("ValidatePodTelemetry() = %v, want substring %q plus the hint", err, tc.wantErr)
			}
		})
	}
	if err := ValidatePodTelemetry("pod", "", "job-1", corev1.PodSpec{}, okLabels); err == nil || strings.HasSuffix(err.Error(), ". ") {
		t.Errorf("ValidatePodTelemetry(empty hint) = %v, want clean error without trailing separator", err)
	}
	if err := ValidateNoManagedWebhookLabel("JobSet", "hint", map[string]string{managedMLDiagnosticsLabel: "true"}); err == nil || !strings.Contains(err.Error(), managedMLDiagnosticsLabel) {
		t.Errorf("ValidateNoManagedWebhookLabel(true) = %v, want label error", err)
	}
	for _, labels := range []map[string]string{nil, {managedMLDiagnosticsLabel: "false"}, {"other": "true"}} {
		if err := ValidateNoManagedWebhookLabel("JobSet", "hint", labels); err != nil {
			t.Errorf("ValidateNoManagedWebhookLabel(%v) = %v, want nil", labels, err)
		}
	}
}

func makeK8sNodeWithImages(name, instanceType, tpuAlloc string, imageSets ...[]string) unstructured.Unstructured {
	imgs := make([]any, 0, len(imageSets))
	for _, names := range imageSets {
		nAny := make([]any, len(names))
		for i, s := range names {
			nAny[i] = s
		}
		imgs = append(imgs, map[string]any{"names": nAny})
	}
	alloc := map[string]any{"cpu": "64"}
	if tpuAlloc != "" {
		alloc["google.com/tpu"] = tpuAlloc
	}
	meta := map[string]any{"name": name}
	if instanceType != "" {
		meta["labels"] = map[string]any{"node.kubernetes.io/instance-type": instanceType}
	}
	return unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Node",
			"metadata":   meta,
			"status": map[string]any{
				"allocatable": alloc,
				"images":      imgs,
			},
		},
	}
}

func newK8sTelemetryBaseTPUJob() orchestrator.JobDefinition {
	return orchestrator.JobDefinition{
		WorkloadName:         "telem-res",
		CommandToRun:         "python3 train.py",
		ComputeType:          "v6e-4",
		MachineType:          "tpu-v6e-slice",
		Topology:             "2x2",
		NumSlices:            1,
		NodesPerSlice:        1,
		MLDiagnosticsEnabled: true,
	}
}

func TestResolveK8sTelemetryCollector_Precedence(t *testing.T) {
	baseTPUJob := newK8sTelemetryBaseTPUJob()
	profile := JobProfile{IsTPU: true, CapacityCount: 4}

	t.Setenv(TelemetryImageEnvVar, "registry.local/env-collector:v2")
	orc := newTestK8sOrchestrator(k8stest.NewMockExecutor(nil), func(o *Orchestrator) {
		o.client.KubeClient = &k8stest.MockKubeClient{
			Namespace: "default",
			Objects: map[string][]unstructured.Unstructured{
				"nodes": {makeK8sNodeWithImages("tpu-0", "", "4", []string{"registry.local/ai-telemetry-collector:v0"})},
			},
		}
	})

	disabledJob := baseTPUJob
	disabledJob.MLDiagnosticsEnabled = false
	opts, err := orc.prepareManifestOptions(disabledJob, "registry.local/jax:v1", profile)
	if err != nil || opts.TelemetryCollectorImage != "" {
		t.Fatalf("disabled job should ignore GCLUSTER_TELEMETRY_IMAGE: opts=%+v err=%v", opts, err)
	}

	opts, err = orc.prepareManifestOptions(baseTPUJob, "registry.local/jax:v1", profile)
	if err != nil || opts.TelemetryCollectorImage != "registry.local/env-collector:v2" {
		t.Fatalf("expected env collector image, got %q (err=%v)", opts.TelemetryCollectorImage, err)
	}

	flagJob := baseTPUJob
	flagJob.MLDiagnosticsImage = "registry.local/flag-collector:v3"
	opts, err = orc.prepareManifestOptions(flagJob, "registry.local/jax:v1", profile)
	if err != nil || opts.TelemetryCollectorImage != "registry.local/flag-collector:v3" {
		t.Fatalf("expected flag collector image, got %q (err=%v)", opts.TelemetryCollectorImage, err)
	}

	optOutJob := baseTPUJob
	optOutJob.MLDiagnosticsImageSpecified = true
	opts, err = orc.prepareManifestOptions(optOutJob, "registry.local/jax:v1", profile)
	if err != nil || opts.TelemetryCollectorImage != "registry.local/ai-telemetry-collector:v0" {
		t.Fatalf("explicit empty image on K8s should discover from the node cache, got %q (err=%v)", opts.TelemetryCollectorImage, err)
	}
}

func TestResolveK8sTelemetryCollector_NodeCacheRanking(t *testing.T) {
	baseTPUJob := newK8sTelemetryBaseTPUJob()
	profile := JobProfile{IsTPU: true, CapacityCount: 4}
	t.Setenv(TelemetryImageEnvVar, "")

	orc := newTestK8sOrchestrator(k8stest.NewMockExecutor(nil), func(o *Orchestrator) {
		o.client.KubeClient = &k8stest.MockKubeClient{
			Namespace: "default",
			Objects: map[string][]unstructured.Unstructured{
				"nodes": {
					makeK8sNodeWithImages("cpu-0", "", "0", []string{"registry.local/ai-telemetry-collector:v999"}),
					makeK8sNodeWithImages("tpu-other-pool", "ct5p-hightpu-4t", "4", []string{"registry.local/ai-telemetry-collector:v99.0.0"}),
					makeK8sNodeWithImages("tpu-0", "tpu-v6e-slice", "4",
						[]string{"registry.local/my-ai-telemetry-collector-helper:v1"},
						[]string{"registry.local/workload-observability-agent:v5"},
						[]string{"registry.local/ai-telemetry-collector@sha256:1111"},
						[]string{"registry.local/ai-telemetry-collector:v1.9.0"},
					),
					makeK8sNodeWithImages("tpu-1", "tpu-v6e-slice", "4", []string{"registry.local/ai-telemetry-collector:v1.10.0"}),
				},
			},
		}
	})
	opts, err := orc.prepareManifestOptions(baseTPUJob, "registry.local/jax:v1", profile)
	if err != nil || opts.TelemetryCollectorImage != "registry.local/ai-telemetry-collector:v1.10.0" {
		t.Fatalf("got collector image %q (err=%v), want registry.local/ai-telemetry-collector:v1.10.0", opts.TelemetryCollectorImage, err)
	}

	orc.client.KubeClient = &k8stest.MockKubeClient{
		Namespace: "default",
		Objects: map[string][]unstructured.Unstructured{
			"nodes": {makeK8sNodeWithImages("tpu-0", "", "4",
				[]string{"registry.local/workload-observability-agent@sha256:abcd"},
				[]string{"registry.local/workload-observability-agent:v2"},
			)},
		},
	}
	opts, err = orc.prepareManifestOptions(baseTPUJob, "registry.local/jax:v1", profile)
	if err != nil || opts.TelemetryCollectorImage != "registry.local/workload-observability-agent:v2" {
		t.Fatalf("got collector image %q (err=%v), want registry.local/workload-observability-agent:v2", opts.TelemetryCollectorImage, err)
	}
}

func TestResolveK8sTelemetryCollector_ErrorPaths(t *testing.T) {
	baseTPUJob := newK8sTelemetryBaseTPUJob()
	profile := JobProfile{IsTPU: true, CapacityCount: 4}
	t.Setenv(TelemetryImageEnvVar, "")

	orc := newTestK8sOrchestrator(k8stest.NewMockExecutor(nil))
	if _, err := orc.prepareManifestOptions(baseTPUJob, "registry.local/jax:v1", profile); err == nil || !strings.Contains(err.Error(), "no running TPU nodes") {
		t.Errorf("expected zero-TPU-nodes error, got: %v", err)
	}

	orc.client.KubeClient = &k8stest.MockKubeClient{
		Namespace: "default",
		Objects: map[string][]unstructured.Unstructured{
			"nodes": {makeK8sNodeWithImages("tpu-no-collector", "", "4", []string{"registry.local/pause:3.9"})},
		},
	}
	if _, err := orc.prepareManifestOptions(baseTPUJob, "registry.local/jax:v1", profile); err == nil || !strings.Contains(err.Error(), "across 1 TPU node(s)") {
		t.Errorf("expected TPU-node-without-collector error, got: %v", err)
	}

	orc.client.KubeClient = &k8stest.MockKubeClient{
		Namespace: "default",
		ListErrs:  map[string]error{"nodes": apierrors.NewForbidden(schema.GroupResource{Resource: "nodes"}, "", errors.New("forbidden"))},
	}
	if _, err := orc.prepareManifestOptions(baseTPUJob, "registry.local/jax:v1", profile); err == nil || !strings.Contains(err.Error(), "lacking permission to list cluster nodes") || !strings.Contains(err.Error(), "--ml-diagnostics-image") {
		t.Errorf("expected actionable --ml-diagnostics-image error on 403 node list, got: %v", err)
	}

	offlineOrc := NewOrchestrator()
	offlineOrc.client.KubeClient = &DefaultKubeClient{}
	offlineOrc.client.KubeconfigLoader = func() (*clientcmdapi.Config, error) { return nil, errors.New("must not read host kubeconfig") }
	if _, err := offlineOrc.prepareManifestOptions(baseTPUJob, "registry.local/jax:v1", profile); err == nil || !strings.Contains(err.Error(), "--ml-diagnostics-image") {
		t.Errorf("expected actionable offline error without reading host kubeconfig, got: %v", err)
	}
}

func TestResolveK8sTelemetryCollector_NonTPUGuard(t *testing.T) {
	t.Setenv(TelemetryImageEnvVar, "")
	orc := newTestK8sOrchestrator(k8stest.NewMockExecutor(nil))
	for _, tc := range []struct {
		name string
		job  orchestrator.JobDefinition
	}{
		{
			name: "GPU without ProjectID",
			job:  orchestrator.JobDefinition{WorkloadName: "gpu-job", ComputeType: "g2-standard-48", MachineType: "g2-standard-48", MLDiagnosticsEnabled: true},
		},
		{
			name: "CPU with ProjectID",
			job:  orchestrator.JobDefinition{WorkloadName: "cpu-job", ComputeType: "e2-standard-4", ProjectID: "ar-build-proj", MLDiagnosticsEnabled: true},
		},
	} {
		_, _, err := orc.client.resolveK8sTelemetryCollector(tc.job, false)
		if err == nil || !strings.Contains(err.Error(), "the non-GKE target") || !strings.Contains(err.Error(), "omit --enable-ml-diagnostics for non-TPU workloads") {
			t.Errorf("%s: resolveK8sTelemetryCollector() err = %v, want non-GKE target and omit --enable-ml-diagnostics guidance", tc.name, err)
		}
	}
}

func TestSubmitJob_TPUTelemetryNodeCachePinning(t *testing.T) {
	newTPUSubmitOrc := func(t *testing.T, kc *k8stest.MockKubeClient) *Orchestrator {
		t.Helper()
		t.Setenv(TelemetryImageEnvVar, "")
		if kc.Objects == nil {
			kc.Objects = map[string][]unstructured.Unstructured{}
		}
		kc.Objects["namespaces"] = []unstructured.Unstructured{k8stest.NamespaceObject("default")}
		kc.Objects["customresourcedefinitions"] = []unstructured.Unstructured{testCRDObject("jobsets.jobset.x-k8s.io")}
		kc.Objects["services"] = []unstructured.Unstructured{testServiceObject("jobset-system", "jobset-webhook-service")}
		kc.Objects["endpointslices"] = []unstructured.Unstructured{testEndpointSliceObject("jobset-system", "jobset-webhook-service", true, "10.0.0.1")}
		kc.FilterLabels = true
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get --raw /apis/slice.tpu.google.com": {{ExitCode: 1, Stderr: "NotFound"}},
		})
		return newTestK8sOrchestrator(mockExec, func(o *Orchestrator) {
			o.client.KubeContext = "k8s-tpu"
			o.client.KubeCluster = "test-cluster"
			o.client.KubeconfigLoader = staticKubeconfigForContext("k8s-tpu")
			o.client.KubeClient = kc
			o.client.DynClient = &k8stest.VersionTrackingDynamicClient{}
			o.client.IsInteractiveFunc = func() bool { return false }
		})
	}

	t.Run("rejects missing TPU node collector cache before Crane image build", func(t *testing.T) {
		kc := &k8stest.MockKubeClient{
			Namespace: "default",
			Objects: map[string][]unstructured.Unstructured{
				"nodes": {makeK8sNodeWithImages("tpu-0", "ct6e-standard-4t", "4", []string{"registry.local/pause:3.9"})},
			},
		}
		orc := newTPUSubmitOrc(t, kc)
		err := orc.SubmitJob(orchestrator.JobDefinition{
			WorkloadName:         "tpu-telem-fast-fail",
			ClusterName:          "k8s-tpu",
			GKENamespace:         "default",
			ComputeType:          "ct6e-standard-4t",
			Topology:             "2x2",
			NumSlices:            1,
			BaseImage:            "python:3.11-slim",
			BuildContext:         filepath.Join(t.TempDir(), "missing-build-ctx"),
			CommandToRun:         "python3 train.py",
			MLDiagnosticsEnabled: true,
		})
		if err == nil || !strings.Contains(err.Error(), "across 1 TPU node(s)") {
			t.Fatalf("got err = %v, want missing TPU node collector error before Crane build", err)
		}
	})

	t.Run("pins discovered TPU collector image once across SubmitJob", func(t *testing.T) {
		kc := &k8stest.MockKubeClient{
			Namespace:  "default",
			ListCounts: map[string]int{},
			Objects: map[string][]unstructured.Unstructured{
				"nodes": {makeK8sNodeWithImages("tpu-0", "ct6e-standard-4t", "4", []string{"registry.local/ai-telemetry-collector:v1.2.3"})},
			},
		}
		orc := newTPUSubmitOrc(t, kc)
		outPath := filepath.Join(t.TempDir(), "tpu-jobset.yaml")
		err := orc.SubmitJob(orchestrator.JobDefinition{
			WorkloadName:         "tpu-telem-pin",
			ClusterName:          "k8s-tpu",
			GKENamespace:         "default",
			ComputeType:          "ct6e-standard-4t",
			Topology:             "2x2",
			NumSlices:            1,
			ImageName:            "registry.local/jax:v1",
			CommandToRun:         "python3 train.py",
			DryRunManifest:       outPath,
			MLDiagnosticsEnabled: true,
		})
		if err != nil {
			t.Fatalf("SubmitJob() failed: %v", err)
		}
		// 1 node list for discoverK8sInventory + 1 for discoverTelemetryImage (pinned once, not re-listed during manifest gen).
		if kc.ListCounts["nodes"] != 2 {
			t.Fatalf("nodes listed %d times across SubmitJob, want 2 (1 inventory + 1 pinned telemetry discovery)", kc.ListCounts["nodes"])
		}
		raw, err := os.ReadFile(outPath)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), "image: registry.local/ai-telemetry-collector:v1.2.3") {
			t.Errorf("dry-run manifest missing pinned telemetry collector image:\n%s", string(raw))
		}
	})
}
