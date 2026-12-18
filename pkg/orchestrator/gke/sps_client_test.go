// Copyright 2026 "Google LLC"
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

package gke

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/internal/k8stest"
	"hpc-toolkit/pkg/orchestrator/k8s"
	"hpc-toolkit/pkg/shell"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8syaml "sigs.k8s.io/yaml"
)

func testSPSJobSetObject(t *testing.T, ns, name, rawJSON string) unstructured.Unstructured {
	t.Helper()
	obj := k8stest.UnstructuredFromJSON(t, rawJSON)
	obj.SetName(name)
	obj.SetNamespace(ns)
	return obj
}

func testSPSHeadPodObject(ns, jobSetName, phase string) unstructured.Unstructured {
	return unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]any{
			"name":      jobSetName + "-pathways-head-0-0",
			"namespace": ns,
			"labels": map[string]any{
				"jobset.sigs.k8s.io/jobset-name":        jobSetName,
				"jobset.sigs.k8s.io/replicatedjob-name": "pathways-head",
			},
		},
		"status": map[string]any{"phase": phase},
	}}
}

const testSPSJobSetJSON = `{
	"metadata": {
		"labels": {"kueue.x-k8s.io/queue-name": "cluster-queue"}
	},
	"spec": {
		"replicatedJobs": [
			{
				"name": "pathways-head",
				"replicas": 1,
				"template": {"spec": {"template": {"spec": {
					"nodeSelector": {"cloud.google.com/gke-nodepool": "cpu-np"},
					"containers": [{
						"name": "pathways-rm",
						"image": "us-docker.pkg.dev/cloud-tpu-v2-images/pathways/server:20261004",
						"args": [
							"--gcs_scratch_location", "gs://my-bucket/sps",
							"--instance_type=tpu7x:2x2x1",
							"--instance_count=2"
						]
					}]
				}}}}
			},
			{
				"name": "worker",
				"replicas": 2,
				"template": {"spec": {"template": {"spec": {
					"initContainers": [{"name": "colocated-python-sidecar", "image": "sidecar:tag"}],
					"containers": [{"name": "pathways-worker", "image": "custom-registry.io/custom-worker:v1"}]
				}}}}
			}
		]
	}
}`

func TestSPSInstanceRef(t *testing.T) {
	tests := []struct {
		ref          string
		wantName     string
		wantEndpoint string
	}{
		{
			ref:          "sps-v5p",
			wantName:     "sps-v5p",
			wantEndpoint: "sps-v5p-pathways-head-0-0.sps-v5p:29001",
		},
		{
			ref:          "sps-v5p-pathways-head-0-0.sps-v5p:29001",
			wantName:     "sps-v5p",
			wantEndpoint: "sps-v5p-pathways-head-0-0.sps-v5p:29001",
		},
		{
			ref:          "grpc://sps-v5p-pathways-head-0-0.sps-v5p:29001",
			wantName:     "sps-v5p",
			wantEndpoint: "sps-v5p-pathways-head-0-0.sps-v5p:29001",
		},
		{
			ref:          "sps-v5p-pathways-head-0-0.sps-v5p",
			wantName:     "sps-v5p",
			wantEndpoint: "sps-v5p-pathways-head-0-0.sps-v5p:29001",
		},
	}

	for _, tc := range tests {
		gotName, gotEndpoint := spsInstanceRef(tc.ref)
		if gotName != tc.wantName || gotEndpoint != tc.wantEndpoint {
			t.Errorf("spsInstanceRef(%q) = (%q, %q), want (%q, %q)", tc.ref, gotName, gotEndpoint, tc.wantName, tc.wantEndpoint)
		}
	}
}

func TestParseSPSClientTarget(t *testing.T) {
	inst, err := parseSPSClientTarget("sps-j6080103", []byte(testSPSJobSetJSON))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := spsInstance{
		Name:           "sps-j6080103",
		KueueQueueName: "cluster-queue",
		HeadNodePool:   "cpu-np",
		ServerImage:    "us-docker.pkg.dev/cloud-tpu-v2-images/pathways/server:20261004",
		GCSLocation:    "gs://my-bucket/sps",
		InstanceType:   "tpu7x:2x2x1",
		InstanceCount:  2,
		HasSidecar:     true,
	}
	if inst != want {
		t.Errorf("parseSPSClientTarget() = %+v, want %+v", inst, want)
	}
}

func TestParseSPSClientTarget_RejectsInvalid(t *testing.T) {
	tests := []struct {
		name    string
		jobName string
		raw     string
		wantErr string
	}{
		{
			name:    "rejects regular Pathways JobSet running pathways-proxy",
			jobName: "regular-pw",
			raw: `{
				"spec": {
					"replicatedJobs": [{
						"name": "pathways-head",
						"template": {"spec": {"template": {"spec": {
							"initContainers": [
								{"name": "pathways-rm", "image": "server:latest", "args": ["--instance_type=tpuv6e:2x4"]},
								{"name": "pathways-proxy", "image": "proxy:latest"}
							]
						}}}}
					}]
				}
			}`,
			wantErr: "its pathways-head runs pathways-proxy",
		},
		{
			name:    "rejects non-Pathways JobSet",
			jobName: "plain-job",
			raw:     `{"spec": {"replicatedJobs": [{"name": "main-job"}]}}`,
			wantErr: "needs a pathways-head job running pathways-rm",
		},
		{
			name:    "rejects JobSet with pathways-head but no worker job",
			jobName: "head-only",
			raw: `{
				"spec": {
					"replicatedJobs": [{
						"name": "pathways-head",
						"template": {"spec": {"template": {"spec": {
							"containers": [{"name": "pathways-rm", "image": "server:latest", "args": ["--instance_type=tpuv6e:2x4"]}]
						}}}}
					}]
				}
			}`,
			wantErr: "and a worker job running pathways-worker",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseSPSClientTarget(tc.jobName, []byte(tc.raw))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("got err = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func assertManifestStrings(t *testing.T, manifest string, want, unwanted []string) {
	t.Helper()
	for _, s := range want {
		if !strings.Contains(manifest, s) {
			t.Errorf("manifest missing %q:\n%s", s, manifest)
		}
	}
	for _, s := range unwanted {
		if strings.Contains(manifest, s) {
			t.Errorf("manifest unexpectedly contains %q:\n%s", s, manifest)
		}
	}
}

// testSPSInstance is a two-instance tpu7x SPS deployment with the colocated Python sidecar.
func testSPSInstance() spsInstance {
	return spsInstance{
		Name:           "sps-j6080103",
		Endpoint:       "sps-j6080103-pathways-head-0-0.sps-j6080103:29001",
		KueueQueueName: "",
		HeadNodePool:   "cpu-np",
		ServerImage:    "us-docker.pkg.dev/cloud-tpu-v2-images/pathways/server:20261004",
		ProxyImage:     "us-docker.pkg.dev/cloud-tpu-v2-images/pathways/proxy_server:20261004",
		GCSLocation:    "gs://my-bucket/sps",
		InstanceType:   "tpu7x:2x2x1",
		InstanceCount:  2,
		HasSidecar:     true,
	}
}

func mustResolveSPSPathways(t *testing.T, p orchestrator.PathwaysJobDefinition, inst spsInstance) orchestrator.PathwaysJobDefinition {
	t.Helper()
	got, err := resolveSPSClientPathways(p, inst)
	if err != nil {
		t.Fatalf("resolveSPSClientPathways failed: %v", err)
	}
	return got
}

func TestGenerateSPSClientManifest(t *testing.T) {
	orc := NewGKEOrchestrator()
	inst := testSPSInstance()

	t.Run("in-cluster mode renders proxy initContainer and workload-container", func(t *testing.T) {
		job := orchestrator.JobDefinition{
			WorkloadName:            "sps-client-cluster",
			NumSlices:               2,
			TtlSecondsAfterFinished: 3600,
			CommandToRun:            "python3 train.py",
			Pathways: mustResolveSPSPathways(t, orchestrator.PathwaysJobDefinition{
				RunSPSWorkload: "sps-j6080103",
			}, inst),
		}
		manifest, err := orc.generateSPSClientManifest(job, inst, "us-docker.pkg.dev/my-proj/img:latest")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		assertManifestStrings(t, manifest,
			[]string{
				"name: sps-client-cluster",
				"cloud.google.com/gke-nodepool: cpu-np",
				"name: pathways-proxy",
				`"--resource_manager_address=sps-j6080103-pathways-head-0-0.sps-j6080103:29001"`,
				"--virtual_instances=tpu7x:2x2x1,tpu7x:2x2x1",
				"--sidecar_name=external",
				"name: workload-container",
				"value: grpc://localhost:29000",
			},
			[]string{
				"kueue.x-k8s.io/queue-name",
				"name: pathways-rm",
				"name: pathways-worker",
			},
		)
		if got := strings.Count(manifest, "gcluster.google.com/workload: sps-client-cluster"); got != 2 {
			t.Errorf("gcluster.google.com/workload label count = %d, want 2 (JobSet metadata + pathways-head pod template):\n%s", got, manifest)
		}
	})

	t.Run("terminal mode renders proxy-only pod with inherited Kueue queue", func(t *testing.T) {
		instWithQueue := inst
		instWithQueue.KueueQueueName = "cluster-queue"
		job := orchestrator.JobDefinition{
			WorkloadName:            "sps-client-local",
			KueueQueueName:          instWithQueue.KueueQueueName,
			NumSlices:               1,
			TtlSecondsAfterFinished: 3600,
			CommandToRun:            "python3 train.py",
			Pathways: mustResolveSPSPathways(t, orchestrator.PathwaysJobDefinition{
				RunSPSWorkload: "sps-j6080103",
			}, instWithQueue),
		}
		manifest, err := orc.generateSPSClientManifest(job, instWithQueue, "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		assertManifestStrings(t, manifest,
			[]string{
				"kueue.x-k8s.io/queue-name: cluster-queue",
				"name: pathways-proxy",
				"--virtual_instances=tpu7x:2x2x1",
				"--sidecar_name=external",
			},
			[]string{"workload-container"},
		)
	})

	t.Run("in-cluster mode mounts RawMounts onto workload-container", func(t *testing.T) {
		job := orchestrator.JobDefinition{
			WorkloadName:            "sps-client-mount",
			NumSlices:               1,
			TtlSecondsAfterFinished: 3600,
			CommandToRun:            "python3 train.py",
			RawMounts:               []string{"gs://my-bucket;/mnt/data;rw"},
			ImagePullSecrets:        "my-reg-secret",
			RestartOnExitCodes:      []int{42, 43},
			MLDiagnosticsEnabled:    true,
			Pathways: mustResolveSPSPathways(t, orchestrator.PathwaysJobDefinition{
				RunSPSWorkload: "sps-j6080103",
			}, inst),
		}
		manifest, err := orc.generateSPSClientManifest(job, inst, "us-docker.pkg.dev/my-proj/img:latest")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		assertManifestStrings(t, manifest,
			[]string{
				`gke-gcsfuse/volumes: "true"`,
				"mountPath: /mnt/data",
				"driver: gcsfuse.csi.storage.gke.io",
				"bucketName: my-bucket",
				"name: my-reg-secret",
				"podFailurePolicy:",
				`managed-mldiagnostics-gke: "true"`,
			},
			nil,
		)
	})

	t.Run("in-cluster and terminal SPS clients omit limits on pathways-head containers", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			image    string
			wantReqs map[string]corev1.ResourceList
		}{
			{
				name:  "in-cluster",
				image: "us-docker.pkg.dev/my-proj/img:latest",
				wantReqs: map[string]corev1.ResourceList{
					"pathways-proxy": {
						corev1.ResourceCPU:    resource.MustParse("8"),
						corev1.ResourceMemory: resource.MustParse("32Gi"),
					},
					"workload-container": {
						corev1.ResourceCPU:    resource.MustParse("2"),
						corev1.ResourceMemory: resource.MustParse("8Gi"),
					},
				},
			},
			{
				name:  "terminal",
				image: "",
				wantReqs: map[string]corev1.ResourceList{
					"pathways-proxy": {
						corev1.ResourceCPU:    resource.MustParse("8"),
						corev1.ResourceMemory: resource.MustParse("32Gi"),
					},
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				job := orchestrator.JobDefinition{
					WorkloadName:              "sps-client-res",
					NumSlices:                 1,
					TtlSecondsAfterFinished:   3600,
					CommandToRun:              "python3 train.py",
					ImagePullSecretsSpecified: true,
					Pathways: mustResolveSPSPathways(t, orchestrator.PathwaysJobDefinition{
						RunSPSWorkload: "sps-j6080103",
					}, inst),
				}
				manifest, err := orc.generateSPSClientManifest(job, inst, tc.image)
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				assertPathwaysHeadResources(t, manifest, tc.wantReqs)
			})
		}
	})
}

// renderSPSClientEnvManifest renders the SPS client JobSet for testSPSInstance and a job mutated by mutate,
// without touching a cluster or a kubeconfig.
func renderSPSClientEnvManifest(t *testing.T, templatesPath, image string, mutate func(*orchestrator.JobDefinition)) string {
	t.Helper()
	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	orc.client.CustomTemplatesPath = templatesPath
	inst := testSPSInstance()
	job := orchestrator.JobDefinition{
		WorkloadName:              "sps-env-client",
		NumSlices:                 2,
		CommandToRun:              "python3 train.py",
		ImagePullSecretsSpecified: true,
		Pathways:                  mustResolveSPSPathways(t, orchestrator.PathwaysJobDefinition{RunSPSWorkload: inst.Name}, inst),
	}
	mutate(&job)
	manifest, err := orc.generateSPSClientManifest(job, inst, image)
	if err != nil {
		t.Fatalf("generateSPSClientManifest failed: %v", err)
	}
	return manifest
}

// TestGenerateSPSClientManifest_UserEnvReplacesEveryTemplateDefault is the SPS client counterpart of
// TestGeneratePathwaysManifest_UserEnvReplacesEveryTemplateDefault, for the in-cluster and terminal modes.
func TestGenerateSPSClientManifest_UserEnvReplacesEveryTemplateDefault(t *testing.T) {
	for _, tc := range []struct{ name, image string }{
		{name: "in-cluster workload", image: "us-docker.pkg.dev/my-proj/img:latest"},
		{name: "terminal mode proxy only"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertUserEnvReplacesDefaults(t, func(t *testing.T, mutate func(*orchestrator.JobDefinition)) map[string]map[string]string {
				return envByContainer(t, pathwaysPodSpecs(t, renderSPSClientEnvManifest(t, "", tc.image, mutate)))
			}, workloadEnvList, proxyEnvList)
		})
	}
}

// TestGenerateSPSClientManifest_LegacyTemplateRendersUserEnv renders the SPS client with a pathways_jobset.tmpl
// extracted before the env guards and user env vars that collide with no default: each must be added once to the
// container its list feeds and nothing else may change.
func TestGenerateSPSClientManifest_LegacyTemplateRendersUserEnv(t *testing.T) {
	customDir := writeLegacyPathwaysTemplate(t)
	assertUserEnvAddedOnce(t, func(t *testing.T, mutate func(*orchestrator.JobDefinition)) map[string]map[string]string {
		return envByContainer(t, pathwaysPodSpecs(t, renderSPSClientEnvManifest(t, customDir, "us-docker.pkg.dev/my-proj/img:latest", mutate)))
	}, workloadEnvList, proxyEnvList)
}

func TestReadForwardedPort(t *testing.T) {
	t.Run("extracts local port from IPv4 and IPv6 kubectl port-forward output", func(t *testing.T) {
		for _, line := range []string{
			"Forwarding from 127.0.0.1:41955 -> 29000\n",
			"Forwarding from [::1]:41955 -> 29000\n",
		} {
			var errOut strings.Builder
			portCh := make(chan int, 1)
			pipeDone := make(chan struct{})
			readForwardedPort(strings.NewReader(line), &errOut, portCh, pipeDone)
			if got, ok := <-portCh; !ok || got != 41955 {
				t.Errorf("for %q: got (%d, %v), want (41955, true)", line, got, ok)
			}
			<-pipeDone
		}
	})

	t.Run("captures error output when port-forward fails", func(t *testing.T) {
		var errOut strings.Builder
		portCh := make(chan int, 1)
		pipeDone := make(chan struct{})
		readForwardedPort(strings.NewReader("error: unable to forward port\n"), &errOut, portCh, pipeDone)
		if _, ok := <-portCh; ok {
			t.Errorf("expected closed channel on failure")
		}
		<-pipeDone
		if !strings.Contains(errOut.String(), "unable to forward port") {
			t.Errorf("errOut = %q, want failure message", errOut.String())
		}
	})
}

// execEnv returns the variables, among those in want, that a process started by os/exec with this Env sees.
func execEnv(env []string, want map[string]string) map[string]string {
	vars := map[string]string{}
	for _, kv := range (&exec.Cmd{Env: env}).Environ() {
		k, v, _ := strings.Cut(kv, "=")
		if _, ok := want[k]; ok {
			vars[k] = v
		}
	}
	return vars
}

func TestLocalCommandEnv(t *testing.T) {
	shellEnv := []string{"PATH=/usr/bin", "JAX_PLATFORMS=cpu", "JAX_BACKEND_TARGET=grpc://10.0.0.1:29000"}
	const target = "grpc://127.0.0.1:43210"
	for _, tc := range []struct {
		name string
		env  map[string]string
		want map[string]string
	}{
		{
			name: "defaults replace the shell values",
			want: map[string]string{"PATH": "/usr/bin", "JAX_PLATFORMS": "proxy", "JAX_BACKEND_TARGET": target},
		},
		{
			name: "--env JAX_PLATFORMS replaces the default",
			env:  map[string]string{"JAX_PLATFORMS": "proxy,cpu", "FOO": "bar"},
			want: map[string]string{"PATH": "/usr/bin", "JAX_PLATFORMS": "proxy,cpu", "FOO": "bar", "JAX_BACKEND_TARGET": target},
		},
		{
			name: "--env JAX_PLATFORMS empty string still replaces the default",
			env:  map[string]string{"JAX_PLATFORMS": ""},
			want: map[string]string{"PATH": "/usr/bin", "JAX_PLATFORMS": "", "JAX_BACKEND_TARGET": target},
		},
		{
			name: "JAX_BACKEND_TARGET always points at the port-forward",
			env:  map[string]string{"JAX_BACKEND_TARGET": "grpc://10.0.0.2:29000"},
			want: map[string]string{"PATH": "/usr/bin", "JAX_PLATFORMS": "proxy", "JAX_BACKEND_TARGET": target},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if diff := cmp.Diff(tc.want, execEnv(localCommandEnv(shellEnv, tc.env, 43210), tc.want)); diff != "" {
				t.Errorf("environment of the local command mismatch (-want +got):\n%s", diff)
			}
		})
	}
	t.Run("runLocalCommand warns when ignoring --env JAX_BACKEND_TARGET", func(t *testing.T) {
		if _, err := exec.LookPath("bash"); err != nil {
			t.Skip("bash not found in PATH")
		}
		snapshot, restore := logging.CaptureForTesting(t)
		err := runLocalCommand("true", 43210, map[string]string{"JAX_BACKEND_TARGET": "grpc://10.0.0.2:29000"}, nil)
		restore()
		if err != nil {
			t.Fatalf("runLocalCommand failed: %v", err)
		}
		_, errOut := snapshot()
		if !strings.Contains(errOut, "Ignoring --env JAX_BACKEND_TARGET") || !strings.Contains(errOut, "127.0.0.1:43210") {
			t.Errorf("expected JAX_BACKEND_TARGET warning, got %q", errOut)
		}
	})
}

func TestReadSPSInstance_RejectsNonRunningHeadPod(t *testing.T) {
	mockExec := k8stest.NewMockExecutor(nil)
	kc := &k8stest.MockKubeClient{
		Namespace:          "custom-ns",
		GetCounts:          map[string]int{},
		ListCounts:         map[string]int{},
		ListNamespaces:     map[string]string{},
		ListLabelSelectors: map[string]string{},
		FilterLabels:       true,
		Objects: map[string][]unstructured.Unstructured{
			"jobsets": {testSPSJobSetObject(t, "custom-ns", "sps-j6080103", testSPSJobSetJSON)},
			"pods":    {testSPSHeadPodObject("custom-ns", "sps-j6080103", "Pending")},
		},
	}
	orc := newTestGKEOrchestrator(mockExec)
	orc.client.KubeClient = kc
	_, err := orc.readSPSInstance("sps-j6080103", "custom-ns")
	if err == nil || !strings.Contains(err.Error(), `SPS instance "sps-j6080103" has no running pathways-head pod`) {
		t.Errorf("got err = %v, want no running pathways-head pod error", err)
	}
	if kc.GetCounts["jobsets"] != 1 || kc.ListCounts["pods"] != 1 || len(mockExec.Calls) != 0 {
		t.Errorf("API calls = (gets=%v lists=%v exec=%v), want 1 jobset get, 1 pods list, 0 kubectl calls", kc.GetCounts, kc.ListCounts, mockExec.Calls)
	}
	if kc.ListNamespaces["pods"] != "custom-ns" {
		t.Errorf("pods list namespace = %q, want custom-ns", kc.ListNamespaces["pods"])
	}
	wantSel := "jobset.sigs.k8s.io/jobset-name=sps-j6080103,jobset.sigs.k8s.io/replicatedjob-name=pathways-head"
	if kc.ListLabelSelectors["pods"] != wantSel {
		t.Errorf("pods labelSelector = %q, want %q", kc.ListLabelSelectors["pods"], wantSel)
	}
}

func TestReadSPSInstance_ErrorAndTerminatingHeadPodCases(t *testing.T) {
	t.Run("terminating Running head pod is rejected", func(t *testing.T) {
		termPod := testSPSHeadPodObject("custom-ns", "sps-term", "Running")
		metaMap := termPod.Object["metadata"].(map[string]any)
		metaMap["deletionTimestamp"] = "2026-11-29T12:00:00Z"

		kc := &k8stest.MockKubeClient{
			Namespace:    "custom-ns",
			FilterLabels: true,
			Objects: map[string][]unstructured.Unstructured{
				"jobsets": {testSPSJobSetObject(t, "custom-ns", "sps-term", testSPSJobSetJSON)},
				"pods":    {termPod},
			},
		}
		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
		orc.client.KubeClient = kc
		_, err := orc.readSPSInstance("sps-term", "custom-ns")
		if err == nil || !strings.Contains(err.Error(), "has no running pathways-head pod") {
			t.Fatalf("readSPSInstance(terminating head pod) err = %v, want no running pathways-head pod", err)
		}
	})

	for _, tc := range []struct {
		name      string
		getErr    error
		obj       *unstructured.Unstructured
		wantSub   string
		nilReturn bool
	}{
		{
			name:    "JobSet 404 NotFound",
			getErr:  apierrors.NewNotFound(k8s.JobSetGVR.GroupResource(), "missing-sps"),
			wantSub: "not found",
		},
		{
			name:    "JobSet 403 Forbidden",
			getErr:  apierrors.NewForbidden(k8s.JobSetGVR.GroupResource(), "forb-sps", os.ErrPermission),
			wantSub: "forbidden",
		},
		{
			name:    "JobSet 500 InternalError",
			getErr:  apierrors.NewInternalError(os.ErrClosed),
			wantSub: "failed to read SPS instance",
		},
		{
			name:      "nil JobSet object",
			nilReturn: true,
			wantSub:   "empty JobSet object",
		},
		{
			name:    "malformed JobSet decode",
			obj:     &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"replicatedJobs": "not-a-slice"}}},
			wantSub: "failed to parse SPS instance",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
			orc.client.KubeClient = &k8stest.MockKubeClient{
				Namespace: "default",
				GetFunc: func(schema.GroupVersionResource, string, string) (*unstructured.Unstructured, error) {
					if tc.nilReturn {
						return nil, nil
					}
					if tc.getErr != nil {
						return nil, tc.getErr
					}
					return tc.obj, nil
				},
			}
			_, err := orc.readSPSInstance("sps-err", "default")
			if err == nil || !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.wantSub)) {
				t.Fatalf("readSPSInstance(%s) err = %v, want substring %q", tc.name, err, tc.wantSub)
			}
		})
	}
}

func TestRunSPSWorkload_Validation(t *testing.T) {
	newSPSValidationOrc := func(t *testing.T) *GKEOrchestrator {
		t.Helper()
		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"gcloud container clusters get-credentials": {{ExitCode: 0}},
		}))
		orc.client.KubeClient = &k8stest.MockKubeClient{
			Namespace: "default",
			Objects: map[string][]unstructured.Unstructured{
				"jobsets": {testSPSJobSetObject(t, "default", "sps-j6080103", testSPSJobSetJSON)},
				"pods":    {testSPSHeadPodObject("default", "sps-j6080103", "Running")},
			},
		}
		return orc
	}

	t.Run("rejects --mount without --image or --base-image before cluster calls", func(t *testing.T) {
		mockExec := k8stest.NewMockExecutor(nil)
		orc := newTestGKEOrchestrator(mockExec)
		job := orchestrator.JobDefinition{
			WorkloadName:    "sps-local-mount",
			ClusterName:     "test-cluster",
			ClusterLocation: "us-central1-a",
			ProjectID:       "test-project",
			RawMounts:       []string{"train-pvc;/data"},
			NumSlices:       1,
			Pathways:        orchestrator.PathwaysJobDefinition{RunSPSWorkload: "sps-j6080103"},
		}
		err := orc.runSPSWorkload(job)
		if err == nil || !strings.Contains(err.Error(), "--mount") {
			t.Fatalf("runSPSWorkload(--mount without image) err = %v, want --mount validation error", err)
		}
		if len(mockExec.Calls) != 0 {
			t.Errorf("expected 0 cluster calls before rejecting --mount without image, got %v", mockExec.Calls)
		}
	})

	t.Run("rejects workload name equal to SPS instance name", func(t *testing.T) {
		orc := newSPSValidationOrc(t)
		job := orchestrator.JobDefinition{
			WorkloadName:    "sps-j6080103",
			ClusterName:     "test-cluster",
			ClusterLocation: "us-central1-a",
			ProjectID:       "test-project",
			NumSlices:       1,
			Pathways:        orchestrator.PathwaysJobDefinition{RunSPSWorkload: "sps-j6080103"},
		}
		err := orc.runSPSWorkload(job)
		if err == nil || !strings.Contains(err.Error(), `must differ from the target SPS instance "sps-j6080103"`) {
			t.Errorf("got err = %v, want self-collision error", err)
		}
	})

	t.Run("rejects num-slices exceeding SPS instance slice count", func(t *testing.T) {
		orc := newSPSValidationOrc(t)
		job := orchestrator.JobDefinition{
			WorkloadName:    "sps-client",
			ClusterName:     "test-cluster",
			ClusterLocation: "us-central1-a",
			ProjectID:       "test-project",
			NumSlices:       3,
			Pathways:        orchestrator.PathwaysJobDefinition{RunSPSWorkload: "sps-j6080103"},
		}
		err := orc.runSPSWorkload(job)
		if err == nil || !strings.Contains(err.Error(), `--num-slices 3 is more than the 2 slices of SPS instance "sps-j6080103"`) {
			t.Errorf("got err = %v, want slice count error", err)
		}
	})
}

func TestSubmitSPSClusterWorkload_ValidatesClusterMounts(t *testing.T) {
	inst := spsInstance{Name: "sps-inst"}
	baseJob := orchestrator.JobDefinition{
		WorkloadName:  "sps-mount-check",
		ImageName:     "gcr.io/proj/img:latest",
		RawMounts:     []string{"train-pvc;/data"},
		NumSlices:     2,
		NodesPerSlice: 1,
		IsPathwaysJob: true,
		Pathways:      orchestrator.PathwaysJobDefinition{RunSPSWorkload: "sps-inst"},
	}

	t.Run("missing PVC fails fast before manifest generation", func(t *testing.T) {
		kc := &k8stest.MockKubeClient{Namespace: "default", GetCounts: map[string]int{}}
		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
		orc.client.KubeClient = kc
		err := orc.submitSPSClusterWorkload(baseJob, inst)
		if err == nil || !strings.Contains(err.Error(), `PersistentVolumeClaim "train-pvc"`) {
			t.Fatalf("submitSPSClusterWorkload() = %v, want missing PVC error", err)
		}
		if kc.GetCounts["persistentvolumeclaims"] != 1 {
			t.Errorf("expected exactly 1 PVC API read before fast-fail, got %v", kc.GetCounts)
		}
	})

	t.Run("single-pod SPS client allows ReadWriteOnce PVC past ValidateClusterMounts and caches PVC metadata", func(t *testing.T) {
		kc := &k8stest.MockKubeClient{
			Namespace: "default",
			GetCounts: map[string]int{},
			Objects: map[string][]unstructured.Unstructured{
				"persistentvolumeclaims": {{Object: map[string]any{
					"apiVersion": "v1",
					"kind":       "PersistentVolumeClaim",
					"metadata":   map[string]any{"name": "train-pvc", "namespace": "default"},
					"spec":       map[string]any{"volumeName": "pv-sps-rwo", "accessModes": []any{"ReadWriteOnce"}},
				}}},
			},
		}
		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
		orc.client.KubeClient = kc
		job := baseJob
		job.ImageName = ""
		err := orc.submitSPSClusterWorkload(job, inst)
		if err == nil || !strings.Contains(err.Error(), "either --image or --base-image must be provided") {
			t.Fatalf("expected RWO PVC to pass ValidateClusterMounts and reach buildContainerImage, got: %v", err)
		}
		if got, _ := orc.newStorageManager().InspectedPVC("default", "train-pvc"); got.VolumeName != "pv-sps-rwo" {
			t.Errorf("expected inspectedPVCs[default/train-pvc].volumeName = pv-sps-rwo, got %q", got)
		}
		if kc.GetCounts["persistentvolumeclaims"] != 1 {
			t.Errorf("expected 1 PVC inspection call, got %v", kc.GetCounts)
		}
	})

	t.Run("single-pod SPS client rejects ReadOnlyMany PVC mounted rw", func(t *testing.T) {
		kc := &k8stest.MockKubeClient{
			Namespace: "default",
			Objects: map[string][]unstructured.Unstructured{
				"persistentvolumeclaims": {{Object: map[string]any{
					"apiVersion": "v1",
					"kind":       "PersistentVolumeClaim",
					"metadata":   map[string]any{"name": "train-pvc", "namespace": "default"},
					"spec":       map[string]any{"accessModes": []any{"ReadOnlyMany"}},
				}}},
			},
		}
		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
		orc.client.KubeClient = kc
		job := baseJob
		job.RawMounts = []string{"train-pvc;/data;rw"}
		err := orc.submitSPSClusterWorkload(job, inst)
		if err == nil || !strings.Contains(err.Error(), "read-only accessModes") {
			t.Fatalf("expected ReadOnlyMany + rw error on single-pod SPS client, got: %v", err)
		}
	})

	t.Run("off-cloud profile mount hits ValidateClusterMounts before RunStorageProfilePreflight", func(t *testing.T) {
		kc := &k8stest.MockKubeClient{Namespace: "default", GetCounts: map[string]int{}}
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{})
		orc := newTestGKEOrchestrator(mockExec)
		orc.client.KubeClient = kc
		job := baseJob
		job.RawMounts = []string{"gs://my-bkt;/data;profile=training"}
		if err := orc.submitSPSClusterWorkload(job, inst); err == nil || !strings.Contains(err.Error(), "Cloud URI") {
			t.Fatalf("expected Cloud URI error from ValidateClusterMounts before storage-profile preflight, got: %v", err)
		}
		if len(mockExec.Calls)+len(kc.GetCounts) != 0 {
			t.Errorf("expected 0 cluster calls when off-cloud Cloud URI fails fast, got exec=%v kc=%v", mockExec.Calls, kc.GetCounts)
		}
	})
}

// TestRunSPSWorkload_ResolvesPathwaysBeforeMountsAndBuild pins that runSPSWorkload resolves client Pathways
// settings once right after reading the SPS instance, so a digest-pinned server fails fast in both local and
// in-cluster mode before cluster mount checks or container image builds.
func TestRunSPSWorkload_ResolvesPathwaysBeforeMountsAndBuild(t *testing.T) {
	t.Setenv("GCLUSTER_IMAGE_REPO", "")
	digestJobSetJSON := strings.Replace(testSPSJobSetJSON, ":20261004", "@sha256:abcdef", 1)
	newOrchestrator := func() (*GKEOrchestrator, *k8stest.MockKubeClient) {
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"gcloud container clusters get-credentials": {{ExitCode: 0}},
		})
		kc := &k8stest.MockKubeClient{
			Namespace: "default",
			GetCounts: map[string]int{},
			Objects: map[string][]unstructured.Unstructured{
				"jobsets": {testSPSJobSetObject(t, "default", "sps-j6080103", digestJobSetJSON)},
				"pods":    {testSPSHeadPodObject("default", "sps-j6080103", "Running")},
			},
		}
		orc := newTestGKEOrchestrator(mockExec)
		orc.client.KubeClient = kc
		orc.client.DynClient = &k8stest.MockDynamicClient{}
		return orc, kc
	}
	baseJob := func() orchestrator.JobDefinition {
		return orchestrator.JobDefinition{
			WorkloadName:    "sps-build-check",
			ClusterName:     "test-cluster",
			ClusterLocation: "us-central1-a",
			ProjectID:       "test-project",
			NumSlices:       1,
			NodesPerSlice:   1,
			IsPathwaysJob:   true,
			Pathways:        orchestrator.PathwaysJobDefinition{RunSPSWorkload: "sps-j6080103"},
		}
	}

	for _, tc := range []struct {
		name   string
		mutate func(*orchestrator.JobDefinition)
	}{
		{
			name: "local terminal mode fails fast on digest-pinned server",
		},
		{
			name: "in-cluster mode fails fast before cluster mount checks and image build",
			mutate: func(j *orchestrator.JobDefinition) {
				j.BaseImage = "python:3.12"
				j.BuildContext = t.TempDir()
				j.RawMounts = []string{"train-pvc;/data"}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orc, kc := newOrchestrator()
			job := baseJob()
			if tc.mutate != nil {
				tc.mutate(&job)
			}
			err := orc.runSPSWorkload(job)
			if err == nil || !strings.Contains(err.Error(), "different digests") {
				t.Fatalf("runSPSWorkload() = %v, want the digest error", err)
			}
			if kc.GetCounts["persistentvolumeclaims"] != 0 {
				t.Errorf("unexpected PVC check before digest error: %v", kc.GetCounts)
			}
		})
	}

	t.Run("positive control advances to buildContainerImage when proxy image is given", func(t *testing.T) {
		orc, _ := newOrchestrator()
		job := baseJob()
		job.BaseImage = "python:3.12"
		job.BuildContext = t.TempDir()
		job.Pathways.ProxyServerImage = "proxy:pinned"
		if err := orc.runSPSWorkload(job); err == nil || !strings.Contains(err.Error(), "crane-based image build failed") {
			t.Fatalf("with explicit proxy image, expected buildContainerImage error, got: %v", err)
		}
	})
}

func TestReadySPSProxyPod(t *testing.T) {
	const listCmd = `kubectl get pods -n default -l jobset.sigs.k8s.io/jobset-name=sps-client -o jsonpath={range .items[*]}{.metadata.name}{" "}{.status.phase}{"\n"}{end} --request-timeout=10s`

	t.Run("returns empty until Running pod logs IFRT proxy server started", func(t *testing.T) {
		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			listCmd: {
				{ExitCode: 0, Stdout: "proxy-pod-0 Running\n"},
				{ExitCode: 0, Stdout: "proxy-pod-0 Running\n"},
			},
			"kubectl logs -n default proxy-pod-0 -c pathways-proxy --request-timeout=10s": {
				{ExitCode: 0, Stdout: "starting up...\n"},
				{ExitCode: 0, Stdout: "I1105 IFRT proxy server started on 29000\n"},
			},
		}))
		pod, transientErr, err := orc.readySPSProxyPod("default", "jobset.sigs.k8s.io/jobset-name=sps-client")
		if err != nil || pod != "" || transientErr != "" {
			t.Fatalf("first poll = (%q, %q, %v), want (\"\", \"\", nil)", pod, transientErr, err)
		}
		pod, transientErr, err = orc.readySPSProxyPod("default", "jobset.sigs.k8s.io/jobset-name=sps-client")
		if err != nil || pod != "proxy-pod-0" || transientErr != "" {
			t.Fatalf("second poll = (%q, %q, %v), want (\"proxy-pod-0\", \"\", nil)", pod, transientErr, err)
		}
	})

	t.Run("fails fast when proxy pod enters Failed", func(t *testing.T) {
		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			listCmd: {{ExitCode: 0, Stdout: "proxy-pod-0 Failed\n"}},
			"kubectl logs -n default proxy-pod-0 -c pathways-proxy --tail=50 --request-timeout=10s": {
				{ExitCode: 0, Stderr: "F1105 invalid flag --bad_arg\n"},
			},
		}))
		_, _, err := orc.readySPSProxyPod("default", "jobset.sigs.k8s.io/jobset-name=sps-client")
		if err == nil || !strings.Contains(err.Error(), "SPS proxy pod proxy-pod-0 exited (Failed)") || !strings.Contains(err.Error(), "invalid flag --bad_arg") {
			t.Errorf("got err = %v, want Failed proxy pod error with logs", err)
		}
	})
}

func TestReadySPSProxyPod_AuthAndTransientErrors(t *testing.T) {
	const listCmd = `kubectl get pods -n default -l jobset.sigs.k8s.io/jobset-name=sps-client -o jsonpath={range .items[*]}{.metadata.name}{" "}{.status.phase}{"\n"}{end} --request-timeout=10s`

	t.Run("fails fast on 403 Forbidden and 401 Unauthorized from kubectl get pods", func(t *testing.T) {
		for _, stderr := range []string{
			"Error from server (Forbidden): pods is forbidden",
			"error: You must be logged in to the server (Unauthorized)",
		} {
			orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(map[string][]shell.CommandResult{
				listCmd: {{ExitCode: 1, Stderr: stderr}},
			}))
			if _, _, err := orc.readySPSProxyPod("default", "jobset.sigs.k8s.io/jobset-name=sps-client"); err == nil || !strings.Contains(err.Error(), "failed to list SPS proxy pods") {
				t.Errorf("readySPSProxyPod(%q) err = %v, want fail-fast auth error", stderr, err)
			}
		}
	})

	t.Run("transient non-zero exit from kubectl get pods returns detail without failing", func(t *testing.T) {
		const timeoutDetail = "Unable to connect to the server: net/http: TLS handshake timeout"
		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			listCmd: {{ExitCode: 1, Stderr: timeoutDetail}},
		}))
		pod, transientErr, err := orc.readySPSProxyPod("default", "jobset.sigs.k8s.io/jobset-name=sps-client")
		if err != nil || pod != "" || !strings.Contains(transientErr, timeoutDetail) {
			t.Fatalf("readySPSProxyPod(transient timeout) = (%q, %q, %v), want (\"\", %q, nil)", pod, transientErr, err, timeoutDetail)
		}
	})
}

func TestLogTransientSPSProxyWarning_DeduplicatesAndResets(t *testing.T) {
	const timeoutDetail = "Unable to connect to the server: net/http: TLS handshake timeout"
	snap, restore := logging.CaptureForTesting(t)
	defer restore()
	last := logTransientSPSProxyWarning("default", timeoutDetail, "")
	last = logTransientSPSProxyWarning("default", timeoutDetail, last) // duplicate suppressed
	last = logTransientSPSProxyWarning("default", "connection reset by peer", last)
	last = logTransientSPSProxyWarning("default", "", last) // reset after clean poll
	_ = logTransientSPSProxyWarning("default", timeoutDetail, last)
	restore()
	_, warnOut := snap()
	if got := strings.Count(warnOut, timeoutDetail); got != 2 {
		t.Errorf("timeout warning count = %d, want 2 (initial + after reset); logs:\n%s", got, warnOut)
	}
	if got := strings.Count(warnOut, "connection reset by peer"); got != 1 {
		t.Errorf("changed warning count = %d, want 1; logs:\n%s", got, warnOut)
	}
}

func TestValidateSPSClientManifest(t *testing.T) {
	const endpoint = "sps-j6080103-pathways-head-0-0.sps-j6080103:29001"

	t.Run("rejects worker replicatedJob from stale custom template", func(t *testing.T) {
		manifest := `apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
spec:
  replicatedJobs:
  - name: pathways-head
    template:
      spec:
        template:
          spec:
            containers:
            - name: pathways-proxy
              args: ["--resource_manager_address=` + endpoint + `"]
  - name: worker
    template:
      spec:
        template:
          spec:
            containers:
            - name: pathways-worker
`
		err := validateSPSClientManifest(manifest, endpoint)
		if err == nil || !strings.Contains(err.Error(), "has a worker replicatedJob") {
			t.Fatalf("validateSPSClientManifest() error = %v, want worker replicatedJob error", err)
		}
	})

	t.Run("rejects pathways-rm container in pathways-head", func(t *testing.T) {
		manifest := `apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
spec:
  replicatedJobs:
  - name: pathways-head
    template:
      spec:
        template:
          spec:
            containers:
            - name: pathways-rm
            - name: pathways-proxy
              args: ["--resource_manager_address=` + endpoint + `"]
`
		err := validateSPSClientManifest(manifest, endpoint)
		if err == nil || !strings.Contains(err.Error(), `runs container "pathways-rm"`) {
			t.Fatalf("validateSPSClientManifest() error = %v, want pathways-rm error", err)
		}
	})

	t.Run("rejects pathways-proxy not targeting endpoint", func(t *testing.T) {
		manifest := `apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
spec:
  replicatedJobs:
  - name: pathways-head
    template:
      spec:
        template:
          spec:
            containers:
            - name: pathways-proxy
              args: ["--resource_manager_address=$(PATHWAYS_HEAD):29001"]
`
		err := validateSPSClientManifest(manifest, endpoint)
		if err == nil || !strings.Contains(err.Error(), "does not target") {
			t.Fatalf("validateSPSClientManifest() error = %v, want endpoint mismatch error", err)
		}
	})
}

func TestDeleteSPSClient_PassesTimeout(t *testing.T) {
	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl delete jobset sps-client -n custom-ns --ignore-not-found --wait=false --request-timeout=10s": {{ExitCode: 0}},
	})
	orc := newTestGKEOrchestrator(mockExec)
	orc.deleteSPSClient("sps-client", "custom-ns")
	if len(mockExec.Calls) != 1 {
		t.Fatalf("deleteSPSClient calls = %d, want 1", len(mockExec.Calls))
	}
}

func TestResolveSPSClientPathways(t *testing.T) {
	baseInst := spsInstance{
		Name:         "sps-v5p",
		HeadNodePool: "cpu-np",
		ServerImage:  "us-docker.pkg.dev/cloud-tpu-v2-images/pathways/server:latest",
		ProxyImage:   "us-docker.pkg.dev/cloud-tpu-v2-images/pathways/proxy_server:latest",
		GCSLocation:  "gs://my-bucket/sps",
	}

	t.Run("fails when HeadNodePool is empty", func(t *testing.T) {
		inst := baseInst
		inst.HeadNodePool = ""
		_, err := resolveSPSClientPathways(orchestrator.PathwaysJobDefinition{}, inst)
		if err == nil || !strings.Contains(err.Error(), "pass --pathways-head-np") {
			t.Errorf("got err = %v, want --pathways-head-np error", err)
		}
	})

	t.Run("fails when ProxyServerImage is empty", func(t *testing.T) {
		inst := baseInst
		inst.ServerImage = "custom-registry.io/my-rm:v1"
		inst.ProxyImage = ""
		_, err := resolveSPSClientPathways(orchestrator.PathwaysJobDefinition{}, inst)
		if err == nil || !strings.Contains(err.Error(), "pass --pathways-proxy-server-image") || strings.Contains(err.Error(), "different digests") {
			t.Errorf("got err = %v, want generic --pathways-proxy-server-image error (without digest text)", err)
		}
	})

	t.Run("fails when GCSLocation is empty", func(t *testing.T) {
		inst := baseInst
		inst.GCSLocation = ""
		_, err := resolveSPSClientPathways(orchestrator.PathwaysJobDefinition{}, inst)
		if err == nil || !strings.Contains(err.Error(), "pass --pathways-gcs-location") {
			t.Errorf("got err = %v, want --pathways-gcs-location error", err)
		}
	})
}

func TestResolveSPSClientPathways_DigestPinnedServer(t *testing.T) {
	for _, srv := range []string{
		"us-docker.pkg.dev/cloud-tpu-v2-images/pathways/server@sha256:abcdef",
		"us-docker.pkg.dev/cloud-tpu-v2-images/pathways/server:latest@sha256:abcdef",
	} {
		inst := spsInstance{
			Name:         "sps-inst",
			HeadNodePool: "cpu-np",
			ServerImage:  srv,
			ProxyImage:   proxyImageFor(srv),
			GCSLocation:  "gs://my-bucket/sps",
		}
		_, err := resolveSPSClientPathways(orchestrator.PathwaysJobDefinition{}, inst)
		if err == nil || !strings.Contains(err.Error(), "different digests") || !strings.Contains(err.Error(), "pass --pathways-proxy-server-image") {
			t.Errorf("server %q: got err = %v, want a digest explanation and a --pathways-proxy-server-image hint", srv, err)
		}
		got, err := resolveSPSClientPathways(orchestrator.PathwaysJobDefinition{ProxyServerImage: "proxy:pinned"}, inst)
		if err != nil || got.ProxyServerImage != "proxy:pinned" {
			t.Errorf("server %q with --pathways-proxy-server-image: got (%q, %v), want (\"proxy:pinned\", nil)", srv, got.ProxyServerImage, err)
		}
	}
}

func TestRunSPSWorkload_StripsQueueWhenKueueNotInstalled(t *testing.T) {
	cases := []struct {
		name             string
		jobQueue         string
		kueueCRD         bool
		kueueCRDErr      error
		kueueAPIRes      shell.CommandResult
		wantQueueSubstr  string
		wantOmitQueue    bool
		wantKueueEnabled bool
		wantRawDiscovery bool
	}{
		{
			name:             "explicit_queue_stripped_when_kueue_absent",
			jobQueue:         "my-queue",
			wantOmitQueue:    true,
			wantKueueEnabled: false,
		},
		{
			name:             "inherited_instance_queue_stripped_when_kueue_absent",
			jobQueue:         "",
			wantOmitQueue:    true,
			wantKueueEnabled: false,
		},
		{
			name:             "whitespace_queue_inherits_instance_queue_when_kueue_installed",
			jobQueue:         "   ",
			kueueCRD:         true,
			wantQueueSubstr:  "kueue.x-k8s.io/queue-name: cluster-queue",
			wantKueueEnabled: true,
		},
		{
			name:             "crd_403_falls_back_to_apis_discovery",
			jobQueue:         "   ",
			kueueCRDErr:      apierrors.NewForbidden(k8s.CRDGVR.GroupResource(), k8s.KueueCRDName, os.ErrPermission),
			kueueAPIRes:      shell.CommandResult{ExitCode: 1, Stderr: "Error from server (NotFound): not found"},
			wantOmitQueue:    true,
			wantKueueEnabled: false,
			wantRawDiscovery: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dryOut := filepath.Join(t.TempDir(), "sps-client.yaml")
			responses := map[string][]shell.CommandResult{
				"gcloud container clusters get-credentials": {{ExitCode: 0}},
			}
			if tc.wantRawDiscovery {
				responses["kubectl get --raw /apis/kueue.x-k8s.io"] = []shell.CommandResult{tc.kueueAPIRes}
			}
			mockExec := k8stest.NewMockExecutor(responses)
			kc := &k8stest.MockKubeClient{
				Namespace: "default",
				GetCounts: map[string]int{},
				Objects: map[string][]unstructured.Unstructured{
					"jobsets": {testSPSJobSetObject(t, "default", "sps-j6080103", testSPSJobSetJSON)},
					"pods":    {testSPSHeadPodObject("default", "sps-j6080103", "Running")},
				},
			}
			if tc.kueueCRD {
				kc.Objects["customresourcedefinitions"] = []unstructured.Unstructured{testCRDObject(k8s.KueueCRDName)}
			}
			if tc.kueueCRDErr != nil {
				kc.GetErrs = map[string]error{"customresourcedefinitions": tc.kueueCRDErr}
			}
			orc := newTestGKEOrchestrator(mockExec)
			orc.client.KubeClient = kc
			orc.client.KubeconfigLoader = k8stest.StaticLoader(k8stest.KubeconfigWith("https://10.0.0.1:6443", nil, gkeExec(), "gke_test-project_us-central1-a_test-cluster"))
			job := orchestrator.JobDefinition{
				WorkloadName:    "sps-client-unqueued",
				ClusterName:     "test-cluster",
				ClusterLocation: "us-central1-a",
				ProjectID:       "test-project",
				ImageName:       "gcr.io/proj/img:v1",
				CommandToRun:    "python3 train.py",
				KueueQueueName:  tc.jobQueue,
				NumSlices:       1,
				IsPathwaysJob:   true,
				DryRunManifest:  dryOut,
				Pathways:        orchestrator.PathwaysJobDefinition{RunSPSWorkload: "sps-j6080103"},
			}
			if err := orc.runSPSWorkload(job); err != nil {
				t.Fatalf("runSPSWorkload() err = %v", err)
			}
			assertSPSKueueManifestOutcome(t, dryOut, orc, kc, mockExec.Calls, tc.wantOmitQueue, tc.wantQueueSubstr, tc.wantKueueEnabled, tc.wantRawDiscovery)
		})
	}
}

func assertSPSKueueManifestOutcome(t *testing.T, dryOut string, orc *GKEOrchestrator, kc *k8stest.MockKubeClient, execCalls []string, wantOmit bool, wantSubstr string, wantKueue, wantRaw bool) {
	t.Helper()
	raw, err := os.ReadFile(dryOut)
	if err != nil {
		t.Fatal(err)
	}
	if wantOmit && strings.Contains(string(raw), "kueue.x-k8s.io/queue-name") {
		t.Errorf("SPS client manifest must omit queue-name:\n%s", string(raw))
	}
	if wantSubstr != "" && !strings.Contains(string(raw), wantSubstr) {
		t.Errorf("SPS client manifest missing %q:\n%s", wantSubstr, string(raw))
	}
	if orc.client.KueueEnabled() != wantKueue {
		t.Errorf("orc.kueueEnabled() = %v, want %v", orc.client.KueueEnabled(), wantKueue)
	}
	if kc.GetCounts["customresourcedefinitions"] != 1 {
		t.Errorf("expected 1 in-process CRD GetResource call, got %v", kc.GetCounts)
	}
	hasRawCall := false
	for _, c := range execCalls {
		if strings.Contains(c, "/apis/kueue.x-k8s.io") {
			hasRawCall = true
		}
	}
	if hasRawCall != wantRaw {
		t.Errorf("raw /apis discovery called = %v, want %v (calls=%v)", hasRawCall, wantRaw, execCalls)
	}
}

func TestHasKueueInstalledForSPS_ErrorSemantics(t *testing.T) {
	t.Run("503 on CRD Get fails fast without raw discovery or poisoning kueueEnabled", func(t *testing.T) {
		mockExec := k8stest.NewMockExecutor(nil)
		orc := newTestGKEOrchestrator(mockExec)
		orc.client.KubeClient = &k8stest.MockKubeClient{
			GetErrs: map[string]error{
				"customresourcedefinitions": apierrors.NewServiceUnavailable("apiserver busy"),
			},
		}
		installed, err := orc.hasKueueInstalledForSPS()
		if installed || !apierrors.IsServiceUnavailable(err) {
			t.Fatalf("hasKueueInstalledForSPS(503) = (%v, %v), want (false, ServiceUnavailable)", installed, err)
		}
		if len(mockExec.Calls) != 0 {
			t.Errorf("503 must not fall back to kubectl raw discovery, got calls: %v", mockExec.Calls)
		}
	})

	t.Run("403 on CRD Get with /apis 200 returns true", func(t *testing.T) {
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get --raw /apis/kueue.x-k8s.io": {{ExitCode: 0, Stdout: `{"kind":"APIGroup"}`}},
		})
		orc := newTestGKEOrchestrator(mockExec)
		orc.client.KubeContext = "ctx-a"
		orc.client.KubeClient = &k8stest.MockKubeClient{
			GetErrs: map[string]error{
				"customresourcedefinitions": apierrors.NewForbidden(k8s.CRDGVR.GroupResource(), k8s.KueueCRDName, os.ErrPermission),
			},
		}
		installed, err := orc.hasKueueInstalledForSPS()
		if err != nil || !installed {
			t.Fatalf("hasKueueInstalledForSPS(403 + /apis 200) = (%v, %v), want (true, nil)", installed, err)
		}
		if len(mockExec.Calls) != 1 {
			t.Errorf("expected 1 raw /apis discovery call, got %v", mockExec.Calls)
		}
	})

	t.Run("403 on CRD Get with /apis 404 returns false", func(t *testing.T) {
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get --raw /apis/kueue.x-k8s.io": {{ExitCode: 1, Stderr: "Error from server (NotFound): the server could not find the requested resource"}},
		})
		orc := newTestGKEOrchestrator(mockExec)
		orc.client.KubeContext = "ctx-a"
		orc.client.KubeClient = &k8stest.MockKubeClient{
			GetErrs: map[string]error{
				"customresourcedefinitions": apierrors.NewForbidden(k8s.CRDGVR.GroupResource(), k8s.KueueCRDName, os.ErrPermission),
			},
		}
		installed, err := orc.hasKueueInstalledForSPS()
		if err != nil || installed {
			t.Fatalf("hasKueueInstalledForSPS(403 + /apis 404) = (%v, %v), want (false, nil)", installed, err)
		}
	})

	t.Run("403 on CRD Get with inconclusive /apis probe falls back to conservative true", func(t *testing.T) {
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get --raw /apis/kueue.x-k8s.io": {{ExitCode: 1, Stderr: "Unable to connect to the server: EOF"}},
		})
		orc := newTestGKEOrchestrator(mockExec)
		orc.client.KubeContext = "ctx-a"
		orc.client.KubeClient = &k8stest.MockKubeClient{
			GetErrs: map[string]error{
				"customresourcedefinitions": apierrors.NewForbidden(k8s.CRDGVR.GroupResource(), k8s.KueueCRDName, os.ErrPermission),
			},
		}
		installed, err := orc.hasKueueInstalledForSPS()
		if err != nil || !installed {
			t.Fatalf("hasKueueInstalledForSPS(403 + /apis EOF) = (%v, %v), want conservative (true, nil)", installed, err)
		}
	})
}

func TestIsWindowsSystemBash(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		bashPath   string
		systemRoot string
		windir     string
		want       bool
	}{
		{name: "System32 shim via SystemRoot", bashPath: `C:\Windows\System32\bash.exe`, systemRoot: `C:\Windows`, want: true},
		{name: "SysWOW64 shim case-insensitive", bashPath: `c:\windows\syswow64\bash.exe`, systemRoot: `C:\Windows\`, want: true},
		{name: "WINDIR fallback when SystemRoot unset", bashPath: `C:\Windows\System32\bash.exe`, windir: `C:\Windows`, want: true},
		{name: "Unset SystemRoot and WINDIR does not match relative System32", bashPath: `System32\bash.exe`, want: false},
		{name: "Git for Windows bash is allowed", bashPath: `C:\Program Files\Git\bin\bash.exe`, systemRoot: `C:\Windows`, want: false},
		{name: "Forward-slash System32 shim", bashPath: `C:/Windows/System32/bash.exe`, systemRoot: `C:\Windows`, want: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isWindowsSystemBash(tc.bashPath, tc.systemRoot, tc.windir); got != tc.want {
				t.Errorf("isWindowsSystemBash(%q, %q, %q) = %v, want %v", tc.bashPath, tc.systemRoot, tc.windir, got, tc.want)
			}
		})
	}
}

func kubectlApplyFileArg(args []string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-f" {
			return args[i+1]
		}
	}
	return ""
}

type spsKueueHarness struct {
	orc          *GKEOrchestrator
	kc           *k8stest.MockKubeClient
	appliedKinds []string
	appliedRF    string
	appliedCQ    string
}

func (h *spsKueueHarness) sawKueueLookup() bool {
	return h.kc.GetCounts["localqueues"] > 0 || h.kc.GetCounts["clusterqueues"] > 0 || h.kc.ListCounts["resourceflavors"] > 0
}

func (h *spsKueueHarness) recordContent(content string, stopOnJobSetApply bool) error {
	switch {
	case strings.Contains(content, "kind: ResourceFlavor"):
		h.appliedKinds = append(h.appliedKinds, "ResourceFlavor")
		h.appliedRF = content
	case strings.Contains(content, "kind: ClusterQueue"):
		h.appliedKinds = append(h.appliedKinds, "ClusterQueue")
		h.appliedCQ = content
	case strings.Contains(content, "kind: JobSet"):
		h.appliedKinds = append(h.appliedKinds, "JobSet")
		if stopOnJobSetApply {
			return errors.New("stop after proxy apply")
		}
	}
	return nil
}

func (h *spsKueueHarness) recordApply(args []string, stopOnJobSetApply bool) shell.CommandResult {
	path := kubectlApplyFileArg(args)
	if path == "" {
		return shell.CommandResult{ExitCode: 0}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return shell.CommandResult{ExitCode: 0}
	}
	if err := h.recordContent(string(data), stopOnJobSetApply); err != nil {
		return shell.CommandResult{ExitCode: 1, Stderr: err.Error()}
	}
	return shell.CommandResult{ExitCode: 0}
}

func newSPSKueueHarness(t *testing.T, stopOnJobSetApply bool) *spsKueueHarness {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	const (
		cqJSON = `{"apiVersion":"kueue.x-k8s.io/v1beta2","kind":"ClusterQueue","metadata":{"name":"cluster-queue"},"spec":{"resourceGroups":[{"coveredResources":["google.com/tpu","cpu","memory"],"flavors":[{"name":"pathways-flavor","resources":[{"name":"google.com/tpu","nominalQuota":"0"},{"name":"cpu","nominalQuota":"480"},{"name":"memory","nominalQuota":"2000G"}]},{"name":"flavor-tpu-v6e-slice","resources":[{"name":"google.com/tpu","nominalQuota":"16"},{"name":"cpu","nominalQuota":"1000"},{"name":"memory","nominalQuota":"4000G"}]}]}]}}`
		rfJSON = `{"items":[{"metadata":{"name":"pathways-flavor"},"spec":{"nodeLabels":{"cloud.google.com/gke-nodepool":"cpu-np"}}}]}`
	)
	h := &spsKueueHarness{
		kc: &k8stest.MockKubeClient{
			Namespace:  "default",
			GetCounts:  make(map[string]int),
			ListCounts: make(map[string]int),
			Objects: map[string][]unstructured.Unstructured{
				"jobsets":                   {testSPSJobSetObject(t, "default", "sps-j6080103", testSPSJobSetJSON)},
				"pods":                      {testSPSHeadPodObject("default", "sps-j6080103", "Running")},
				"customresourcedefinitions": {testCRDObject(k8s.KueueCRDName)},
				"localqueues":               {testLocalQueueObject("default", "cluster-queue", "cluster-queue")},
				"clusterqueues":             {k8stest.UnstructuredFromJSON(t, cqJSON)},
				"resourceflavors":           testUnstructuredListFromJSON(t, rfJSON),
			},
		},
	}
	h.kc.ApplyFunc = func(gvr schema.GroupVersionResource, ns string, obj *unstructured.Unstructured) error {
		switch obj.GetKind() {
		case "ResourceFlavor":
			if ns != "" || gvr.Resource != "resourceflavors" {
				t.Errorf("ResourceFlavor ApplyFunc got (gvr=%v, ns=%q), want cluster-scoped resourceflavors", gvr, ns)
			}
		case "JobSet":
			if gvr != k8s.JobSetGVR || ns == "" {
				t.Errorf("JobSet ApplyFunc got (gvr=%v, ns=%q), want jobSetGVR with non-empty namespace", gvr, ns)
			}
		}
		b, err := k8syaml.Marshal(obj.Object)
		if err != nil {
			return err
		}
		return h.recordContent(string(b), stopOnJobSetApply)
	}
	mock := &k8stest.FuncExecutor{
		ExecuteFunc: func(name string, args ...string) shell.CommandResult {
			fullCmd := name + " " + strings.Join(args, " ")
			switch {
			case strings.Contains(fullCmd, " get localqueue"), strings.Contains(fullCmd, " get clusterqueue"), strings.Contains(fullCmd, " get resourceflavor"):
				t.Errorf("unexpected kubectl read subprocess (expected in-process KubeClient): %s", fullCmd)
				return shell.CommandResult{ExitCode: 1}
			case strings.Contains(fullCmd, " replace ") && kubectlApplyFileArg(args) != "":
				return h.recordApply(args, stopOnJobSetApply)
			default:
				return shell.CommandResult{ExitCode: 0}
			}
		},
	}
	h.orc = newTestGKEOrchestrator(mock)
	h.orc.client.KubeClient = h.kc
	h.orc.client.DynClient = &k8stest.MockDynamicClient{}
	h.orc.client.KubeconfigLoader = k8stest.StaticLoader(k8stest.KubeconfigWith("https://10.0.0.1:6443", nil, gkeExec(), "gke_test-project_us-central1-a_test-cluster"))
	return h
}

func TestRunSPSWorkload_AlignsKueuePathwaysFlavor(t *testing.T) {
	t.Run("cluster mode aligns Kueue for custom --pathways-head-np before applying client manifest", func(t *testing.T) {
		h := newSPSKueueHarness(t, false)
		job := orchestrator.JobDefinition{
			WorkloadName:    "sps-client-highmem",
			ClusterName:     "test-cluster",
			ClusterLocation: "us-central1-a",
			ProjectID:       "test-project",
			ImageName:       "gcr.io/proj/img:v1",
			CommandToRun:    "python3 train.py",
			NumSlices:       1,
			IsPathwaysJob:   true,
			Pathways: orchestrator.PathwaysJobDefinition{
				RunSPSWorkload: "sps-j6080103",
				HeadNodePool:   "highmem-np",
			},
		}
		if err := h.orc.runSPSWorkload(job); err != nil {
			t.Fatalf("runSPSWorkload() err = %v", err)
		}
		wantOrder := []string{"ResourceFlavor", "ClusterQueue", "JobSet"}
		if !slices.Equal(h.appliedKinds, wantOrder) {
			t.Fatalf("applied manifest order = %v, want %v", h.appliedKinds, wantOrder)
		}
		if !strings.Contains(h.appliedRF, "name: pathways-flavor-highmem-np") || !strings.Contains(h.appliedRF, "cloud.google.com/gke-nodepool: highmem-np") {
			t.Errorf("unexpected ResourceFlavor manifest:\n%s", h.appliedRF)
		}
		if !strings.Contains(h.appliedCQ, "name: pathways-flavor-highmem-np") {
			t.Errorf("ClusterQueue missing pathways-flavor-highmem-np:\n%s", h.appliedCQ)
		}
		if h.orc.capacityLocation != "us-central1-a" {
			t.Errorf("capacityLocation = %q, want us-central1-a", h.orc.capacityLocation)
		}
	})

	t.Run("dry-run skips Kueue alignment", func(t *testing.T) {
		dryOut := filepath.Join(t.TempDir(), "sps-dry-run.yaml")
		h := newSPSKueueHarness(t, false)
		job := orchestrator.JobDefinition{
			WorkloadName:    "sps-client-dry",
			ClusterName:     "test-cluster",
			ClusterLocation: "us-central1-a",
			ProjectID:       "test-project",
			ImageName:       "gcr.io/proj/img:v1",
			CommandToRun:    "python3 train.py",
			NumSlices:       1,
			IsPathwaysJob:   true,
			DryRunManifest:  dryOut,
			Pathways: orchestrator.PathwaysJobDefinition{
				RunSPSWorkload: "sps-j6080103",
				HeadNodePool:   "highmem-np",
			},
		}
		if err := h.orc.runSPSWorkload(job); err != nil {
			t.Fatalf("runSPSWorkload() err = %v", err)
		}
		if h.sawKueueLookup() {
			t.Errorf("dry-run must not query or mutate Kueue resources")
		}
	})

	t.Run("local terminal mode aligns Kueue before applying proxy manifest", func(t *testing.T) {
		h := newSPSKueueHarness(t, true)
		job := orchestrator.JobDefinition{
			WorkloadName:    "sps-local-highmem",
			ClusterName:     "test-cluster",
			ClusterLocation: "us-central1-a",
			ProjectID:       "test-project",
			CommandToRun:    "python3 train.py",
			NumSlices:       1,
			Pathways: orchestrator.PathwaysJobDefinition{
				RunSPSWorkload: "sps-j6080103",
				HeadNodePool:   "highmem-np",
			},
		}
		err := h.orc.runSPSWorkload(job)
		if err == nil || !strings.Contains(err.Error(), "stop after proxy apply") {
			t.Fatalf("runSPSWorkload() err = %v, want sentinel proxy apply stop", err)
		}
		wantOrder := []string{"ResourceFlavor", "ClusterQueue", "JobSet"}
		if !slices.Equal(h.appliedKinds, wantOrder) {
			t.Fatalf("applied manifest order = %v, want %v", h.appliedKinds, wantOrder)
		}
	})
}

func TestEnsureSPSPathwaysFlavorAlignment_Validation(t *testing.T) {
	t.Run("typo in --pathways-head-np fails fast before mounts or Kueue even on dry-run", func(t *testing.T) {
		dryOut := filepath.Join(t.TempDir(), "sps-typo-dry.yaml")
		h := newSPSKueueHarness(t, false)
		h.orc.clusterDesc.NodePools = []gkeJobNodePool{
			{Name: "cpu-np", InitialNodeCount: 1, Config: gkeNodePoolConfig{MachineType: "n4-standard-64"}},
		}
		job := orchestrator.JobDefinition{
			WorkloadName:    "sps-typo-pool",
			ClusterName:     "test-cluster",
			ClusterLocation: "us-central1-a",
			ProjectID:       "test-project",
			ImageName:       "gcr.io/proj/img:v1",
			CommandToRun:    "python3 train.py",
			RawMounts:       []string{"train-pvc;/data"},
			NumSlices:       1,
			IsPathwaysJob:   true,
			DryRunManifest:  dryOut,
			Pathways: orchestrator.PathwaysJobDefinition{
				RunSPSWorkload: "sps-j6080103",
				HeadNodePool:   "typo-np",
			},
		}
		err := h.orc.runSPSWorkload(job)
		if err == nil || !strings.Contains(err.Error(), "not found in cluster") {
			t.Fatalf("runSPSWorkload() err = %v, want pool-not-found validation error", err)
		}
		if h.kc.GetCounts["persistentvolumeclaims"] != 0 {
			t.Errorf("invalid head pool must fail before PVC mount checks, got %v", h.kc.GetCounts)
		}
		if h.sawKueueLookup() || len(h.appliedKinds) != 0 {
			t.Errorf("invalid head pool must not query or mutate Kueue (sawKueueLookup=%v, appliedKinds=%v)", h.sawKueueLookup(), h.appliedKinds)
		}
	})
}

func TestSubmitSPSClusterWorkload_PropagatesAlignmentError(t *testing.T) {
	splitCQJSON := `{"apiVersion":"kueue.x-k8s.io/v1beta2","kind":"ClusterQueue","metadata":{"name":"cluster-queue"},"spec":{"resourceGroups":[{"coveredResources":["cpu"],"flavors":[{"name":"pathways-flavor","resources":[{"name":"cpu","nominalQuota":"480"}]}]},{"coveredResources":["memory"],"flavors":[{"name":"pathways-flavor-mem","resources":[{"name":"memory","nominalQuota":"2000G"}]}]}]}}`
	rfJSON := `{"items":[{"metadata":{"name":"pathways-flavor"},"spec":{"nodeLabels":{"cloud.google.com/gke-nodepool":"cpu-np"}}},{"metadata":{"name":"pathways-flavor-mem"},"spec":{"nodeLabels":{"cloud.google.com/gke-nodepool":"cpu-np"}}}]}`
	h := newSPSKueueHarness(t, false)
	h.orc.client.Namespace = "default"
	h.orc.resolvedHeadNodePool = "highmem-np"
	h.orc.capacityLocation = "us-central1-a"
	h.kc.Objects["clusterqueues"] = []unstructured.Unstructured{k8stest.UnstructuredFromJSON(t, splitCQJSON)}
	h.kc.Objects["resourceflavors"] = testUnstructuredListFromJSON(t, rfJSON)

	job := orchestrator.JobDefinition{
		WorkloadName:    "sps-align-err",
		ClusterName:     "test-cluster",
		ClusterLocation: "us-central1-a",
		ImageName:       "gcr.io/proj/img:v1",
		CommandToRun:    "python3 train.py",
		KueueQueueName:  "cluster-queue",
		NumSlices:       1,
		IsPathwaysJob:   true,
		Pathways: orchestrator.PathwaysJobDefinition{
			RunSPSWorkload: "sps-j6080103",
			HeadNodePool:   "highmem-np",
		},
	}
	err := h.orc.submitSPSClusterWorkload(job, spsInstance{Name: "sps-j6080103"})
	if err == nil || !strings.Contains(err.Error(), "splits cpu and memory") {
		t.Fatalf("submitSPSClusterWorkload() err = %v, want split resourceGroups error", err)
	}
	if slices.Contains(h.appliedKinds, "JobSet") {
		t.Errorf("submitSPSClusterWorkload must not apply JobSet after Kueue alignment fails")
	}
}

func TestRunSPSWorkloadLocally_TemplateErrorDoesNotMutateKueue(t *testing.T) {
	h := newSPSKueueHarness(t, false)
	h.orc.resolvedHeadNodePool = "highmem-np"
	h.orc.capacityLocation = "us-central1-a"
	badDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(badDir, k8s.PathwaysJobSetTemplate), []byte("{{ .InvalidSyntax "), 0644); err != nil {
		t.Fatalf("write bad template: %v", err)
	}
	h.orc.client.CustomTemplatesPath = badDir

	job := orchestrator.JobDefinition{
		WorkloadName:    "sps-local-bad-tmpl",
		ClusterName:     "test-cluster",
		ClusterLocation: "us-central1-a",
		CommandToRun:    "python3 train.py",
		KueueQueueName:  "cluster-queue",
		NumSlices:       1,
		IsPathwaysJob:   true,
		Pathways: orchestrator.PathwaysJobDefinition{
			RunSPSWorkload:   "sps-j6080103",
			HeadNodePool:     "highmem-np",
			ProxyServerImage: "us-docker.pkg.dev/cloud-tpu-v2-images/pathways/proxy_server:latest",
			GCSLocation:      "gs://bucket/tmp",
		},
	}
	inst := spsInstance{
		Name:         "sps-j6080103",
		Endpoint:     "sps-j6080103-pathways-head-0-0.sps-j6080103:29001",
		InstanceType: "tpu7x:2x2x1",
	}
	err := h.orc.runSPSWorkloadLocally(job, inst, "default")
	if err == nil || !strings.Contains(err.Error(), "unclosed action") {
		t.Fatalf("runSPSWorkloadLocally() with broken template err = %v, want template parse error containing %q", err, "unclosed action")
	}
	if h.sawKueueLookup() || len(h.appliedKinds) != 0 {
		t.Errorf("template failure on local SPS path must not query or mutate Kueue (sawKueueLookup=%v, appliedKinds=%v)", h.sawKueueLookup(), h.appliedKinds)
	}
}

func TestKeepPortForwardAliveWith_BackoffAndCap(t *testing.T) {
	t.Run("exponential backoff capped at max and stops at consecutive failure cap", func(t *testing.T) {
		now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		var sleeps []time.Duration
		restarts := 0
		snap, restore := logging.CaptureForTesting(t)
		defer restore()

		keepPortForwardAliveWith(context.Background(), portForwardRestartConfig{
			waitCurrent: func() error { now = now.Add(10 * time.Millisecond); return errors.New("exit 1") },
			startNext: func(context.Context) (func() error, error) {
				restarts++
				return func() error { now = now.Add(10 * time.Millisecond); return errors.New("exit 1") }, nil
			},
			sleepFn: func(_ context.Context, d time.Duration) error {
				sleeps = append(sleeps, d)
				now = now.Add(d)
				return nil
			},
			nowFn:             func() time.Time { return now },
			initialBackoff:    500 * time.Millisecond,
			maxBackoff:        10 * time.Second,
			healthyWindow:     5 * time.Second,
			maxConsecFailures: 10,
		})
		restore()
		_, warnOut := snap()
		wantSleeps := []time.Duration{
			500 * time.Millisecond, 1 * time.Second, 2 * time.Second, 4 * time.Second,
			8 * time.Second, 10 * time.Second, 10 * time.Second, 10 * time.Second, 10 * time.Second,
		}
		if !slices.Equal(sleeps, wantSleeps) {
			t.Errorf("sleeps = %v, want %v", sleeps, wantSleeps)
		}
		if restarts != 9 {
			t.Errorf("restarts = %d, want 9 (10 total failures)", restarts)
		}
		if !strings.Contains(warnOut, "exited 10 consecutive times") {
			t.Errorf("expected consecutive-failure warning, got:\n%s", warnOut)
		}
	})

	t.Run("healthy run resets backoff and failure count", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		var sleeps []time.Duration
		runDurations := []time.Duration{100 * time.Millisecond, 100 * time.Millisecond, 10 * time.Second, 100 * time.Millisecond}
		idx := 0
		waitFn := func() error {
			if idx >= len(runDurations) {
				cancel()
				return nil
			}
			now = now.Add(runDurations[idx])
			idx++
			return nil
		}
		keepPortForwardAliveWith(ctx, portForwardRestartConfig{
			waitCurrent: waitFn,
			startNext:   func(context.Context) (func() error, error) { return waitFn, nil },
			sleepFn: func(_ context.Context, d time.Duration) error {
				sleeps = append(sleeps, d)
				now = now.Add(d)
				return nil
			},
			nowFn:             func() time.Time { return now },
			initialBackoff:    500 * time.Millisecond,
			maxBackoff:        10 * time.Second,
			healthyWindow:     5 * time.Second,
			maxConsecFailures: 3,
		})
		wantSleeps := []time.Duration{500 * time.Millisecond, 1 * time.Second, 500 * time.Millisecond, 1 * time.Second}
		if !slices.Equal(sleeps, wantSleeps) {
			t.Errorf("sleeps = %v, want %v (reset after 10s healthy run)", sleeps, wantSleeps)
		}
	})
}

func TestKeepPortForwardAliveWith_InitialHealthyRun(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var sleeps []time.Duration
	restarts := 0
	keepPortForwardAliveWith(context.Background(), portForwardRestartConfig{
		// Initial port-forward stays up past healthyWindow before exiting; must not count as a failure.
		waitCurrent: func() error { now = now.Add(10 * time.Second); return nil },
		startNext: func(context.Context) (func() error, error) {
			restarts++
			return func() error { now = now.Add(100 * time.Millisecond); return errors.New("exit 1") }, nil
		},
		sleepFn: func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			now = now.Add(d)
			return nil
		},
		nowFn:             func() time.Time { return now },
		initialBackoff:    500 * time.Millisecond,
		maxBackoff:        10 * time.Second,
		healthyWindow:     5 * time.Second,
		maxConsecFailures: 2,
	})
	wantSleeps := []time.Duration{500 * time.Millisecond, 1 * time.Second}
	if !slices.Equal(sleeps, wantSleeps) {
		t.Errorf("sleeps = %v, want %v (initial healthy run should not count toward consecutive failures)", sleeps, wantSleeps)
	}
	if restarts != 2 {
		t.Errorf("restarts = %d, want 2", restarts)
	}
}

func TestKeepPortForwardAliveWith_SleepAndStartNextErrors(t *testing.T) {
	t.Run("sleepFn error stops loop without calling startNext", func(t *testing.T) {
		now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		var sleepCalls []time.Duration
		startCalled := false
		keepPortForwardAliveWith(context.Background(), portForwardRestartConfig{
			waitCurrent: func() error { now = now.Add(10 * time.Millisecond); return errors.New("exit 1") },
			startNext: func(context.Context) (func() error, error) {
				startCalled = true
				return nil, nil
			},
			sleepFn: func(_ context.Context, d time.Duration) error {
				sleepCalls = append(sleepCalls, d)
				return context.Canceled
			},
			nowFn:             func() time.Time { return now },
			initialBackoff:    500 * time.Millisecond,
			maxBackoff:        10 * time.Second,
			healthyWindow:     5 * time.Second,
			maxConsecFailures: 5,
		})
		if !slices.Equal(sleepCalls, []time.Duration{500 * time.Millisecond}) {
			t.Errorf("sleepCalls = %v, want [500ms]", sleepCalls)
		}
		if startCalled {
			t.Errorf("startNext must not be called when sleepFn returns an error")
		}
	})

	t.Run("startNext error with active context logs warning and stops", func(t *testing.T) {
		now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		snap, restore := logging.CaptureForTesting(t)
		defer restore()

		var sleepCalls []time.Duration
		keepPortForwardAliveWith(context.Background(), portForwardRestartConfig{
			waitCurrent: func() error { now = now.Add(10 * time.Millisecond); return errors.New("exit 1") },
			startNext: func(context.Context) (func() error, error) {
				return nil, errors.New("bind: address already in use")
			},
			sleepFn: func(_ context.Context, d time.Duration) error {
				sleepCalls = append(sleepCalls, d)
				return nil
			},
			nowFn:             func() time.Time { return now },
			initialBackoff:    250 * time.Millisecond,
			maxBackoff:        2 * time.Second,
			healthyWindow:     5 * time.Second,
			maxConsecFailures: 5,
		})
		restore()
		_, warnOut := snap()
		if !slices.Equal(sleepCalls, []time.Duration{250 * time.Millisecond}) {
			t.Errorf("sleepCalls = %v, want [250ms]", sleepCalls)
		}
		if !strings.Contains(warnOut, "failed to restart kubectl port-forward: bind: address already in use") {
			t.Errorf("expected restart failure warning, got:\n%s", warnOut)
		}
	})

	t.Run("startNext error with cancelled context exits quietly", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		snap, restore := logging.CaptureForTesting(t)
		defer restore()

		keepPortForwardAliveWith(ctx, portForwardRestartConfig{
			waitCurrent: func() error { now = now.Add(10 * time.Millisecond); return errors.New("exit 1") },
			startNext: func(context.Context) (func() error, error) {
				cancel()
				return nil, context.Canceled
			},
			sleepFn:           func(context.Context, time.Duration) error { return nil },
			nowFn:             func() time.Time { return now },
			initialBackoff:    250 * time.Millisecond,
			maxBackoff:        2 * time.Second,
			healthyWindow:     5 * time.Second,
			maxConsecFailures: 5,
		})
		restore()
		_, warnOut := snap()
		if strings.Contains(warnOut, "failed to restart kubectl port-forward") {
			t.Errorf("cancelled context must not log restart failure warning, got:\n%s", warnOut)
		}
	})
}
