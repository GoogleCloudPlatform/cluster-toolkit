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
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/internal/k8stest"
	"hpc-toolkit/pkg/orchestrator/k8s"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const burstableJobSetManifest = `apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: policy-test
spec:
  replicatedJobs:
  - name: pathways-head
    replicas: 1
    template:
      spec:
        template:
          spec:
            containers:
            - name: pathways-rm
              image: img:v1
              resources:
                requests:
                  cpu: "2"
                  memory: 8Gi
            - name: pathways-proxy
              image: img:v1
              resources:
                requests:
                  cpu: "8"
                  memory: 32Gi
`

func assertAppliedJobSets(t *testing.T, applied []k8stest.AppliedObject, wantCount int, wantNS, wantName string) {
	t.Helper()
	if len(applied) != wantCount {
		t.Fatalf("expected %d in-process apply calls after warning-only preflight, got %d", wantCount, len(applied))
	}
	for i, a := range applied {
		if a.Namespace != wantNS || a.GVR != k8s.JobSetGVR || a.Object.GetName() != wantName {
			t.Errorf("applied[%d] = (ns=%q, gvr=%v, name=%q), want (%q, jobSetGVR, %q)", i, a.Namespace, a.GVR, a.Object.GetName(), wantNS, wantName)
		}
	}
}

func TestApplyManifest_NamespacePolicyPreflightPathways(t *testing.T) {
	setupMockMachineConfig(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	job := orchestrator.JobDefinition{
		WorkloadName:              "pw-policy",
		CommandToRun:              "python3 train.py",
		ComputeType:               "v6e-8",
		MachineType:               "ct6e-standard-4t",
		Topology:                  "2x4",
		ClusterLocation:           "us-central1-a",
		NumSlices:                 1,
		NodesPerSlice:             2,
		IsPathwaysJob:             true,
		ImagePullSecretsSpecified: true,
		Pathways: orchestrator.PathwaysJobDefinition{
			GCSLocation:  "gs://bkt/pw",
			HeadNodePool: "cpu-np",
		},
	}
	mockExec := k8stest.NewMockExecutor(nil)
	kc := &k8stest.MockKubeClient{
		Namespace: "ml-ns",
		Objects: map[string][]unstructured.Unstructured{
			"resourcequotas": testUnstructuredListFromJSON(t, `{"items":[{"metadata":{"name":"unscoped-q"},"spec":{"hard":{"limits.memory":"100Gi"}}}]}`),
		},
	}
	orc := newTestGKEOrchestrator(mockExec)
	orc.client.KubeClient = kc
	orc.client.Namespace = "ml-ns"
	orc.machineCapCache["ct6e-standard-4t:us-central1-a"] = MachineTypeCap{GuestCpus: 180, MemoryMb: 737280}
	manifest, err := orc.GeneratePathwaysManifest(job, "test-image:latest", k8s.JobProfile{CapacityCount: 4}, false, false)
	if err != nil {
		t.Fatalf("GeneratePathwaysManifest: %v", err)
	}

	snap1, restore1 := logging.CaptureForTesting(t)
	if err := orc.ApplyManifest(manifest, "", job.WorkloadName); err != nil {
		restore1()
		t.Fatalf("unscoped quota ApplyManifest() unexpected err: %v", err)
	}
	_, warn1 := snap1()
	restore1()
	if !strings.Contains(warn1, "pathways-proxy") || !strings.Contains(warn1, "pathways-worker") {
		t.Errorf("unscoped quota warnings = %q, want both pathways-proxy and pathways-worker", warn1)
	}

	kc.Objects["resourcequotas"] = testUnstructuredListFromJSON(t, `{"items":[{"metadata":{"name":"nb-q"},"spec":{"scopes":["NotBestEffort"],"hard":{"limits.memory":"100Gi"}}}]}`)
	snap2, restore2 := logging.CaptureForTesting(t)
	if err := orc.ApplyManifest(manifest, "", job.WorkloadName); err != nil {
		restore2()
		t.Fatalf("NotBestEffort quota ApplyManifest() unexpected err: %v", err)
	}
	_, warn2 := snap2()
	restore2()
	if !strings.Contains(warn2, "pathways-proxy") || strings.Contains(warn2, "pathways-worker") {
		t.Errorf("NotBestEffort quota warnings = %q, want head containers without BestEffort pathways-worker", warn2)
	}
	assertAppliedJobSets(t, kc.Applied, 2, "ml-ns", job.WorkloadName)
	if applied := commandsWithPrefix(mockExec, "kubectl apply"); len(applied) != 0 {
		t.Errorf("expected 0 kubectl apply subprocesses, got %v", applied)
	}
}

func TestApplyManifest_NamespacePolicyPreflightCPUAndDryRun(t *testing.T) {
	setupMockMachineConfig(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	t.Run("rendered fractional CPU manifest warns on tight and burst-capping LimitRanges and proceeds to in-process apply", func(t *testing.T) {
		opts := k8s.ManifestOptions{
			WorkloadName:    "cpu-policy",
			FullImageName:   "test-image:latest",
			CommandToRun:    "python3 app.py",
			ComputeType:     "n2d-standard-64",
			MachineType:     "n2d-standard-64",
			ClusterLocation: "us-central1-a",
			NumSlices:       1,
			NodesPerSlice:   1,
			CPURequest:      "4",
			MemoryRequest:   "16Gi",
		}
		mockExec := k8stest.NewMockExecutor(nil)
		kc := &k8stest.MockKubeClient{
			Namespace: "ml-ns",
			Objects: map[string][]unstructured.Unstructured{
				"limitranges": testUnstructuredListFromJSON(t, `{"items":[{"metadata":{"name":"tight-lr"},"spec":{"limits":[{"type":"Container","default":{"memory":"8Gi"}}]}}]}`),
			},
		}
		orc := newTestGKEOrchestrator(mockExec)
		orc.client.KubeClient = kc
		orc.client.Namespace = "ml-ns"
		manifest, err := orc.GenerateGKEManifest(opts, k8s.JobProfile{IsCPUMachine: true, CapacityCount: 64, MemoryMb: 262144})
		if err != nil {
			t.Fatalf("GenerateGKEManifest: %v", err)
		}

		snapTight, restoreTight := logging.CaptureForTesting(t)
		if err := orc.ApplyManifest(manifest, "", opts.WorkloadName); err != nil {
			restoreTight()
			t.Fatalf("tight LimitRange ApplyManifest() unexpected err: %v", err)
		}
		_, warnTight := snapTight()
		restoreTight()
		if !strings.Contains(warnTight, `LimitRange "tight-lr" default memory limit (8Gi)`) {
			t.Errorf("expected tight LimitRange warning in logs, got:\n%s", warnTight)
		}

		kc.Objects["limitranges"] = testUnstructuredListFromJSON(t, `{"items":[{"metadata":{"name":"cap-lr"},"spec":{"limits":[{"type":"Container","default":{"memory":"64Gi"}}]}}]}`)
		snapCap, restoreCap := logging.CaptureForTesting(t)
		if err := orc.ApplyManifest(manifest, "", opts.WorkloadName); err != nil {
			restoreCap()
			t.Fatalf("warn-only LimitRange ApplyManifest() unexpected err: %v", err)
		}
		_, warnCap := snapCap()
		restoreCap()
		if !strings.Contains(warnCap, "will have bursting capped at 64Gi") {
			t.Errorf("expected burst-cap warning in logs, got:\n%s", warnCap)
		}
		assertAppliedJobSets(t, kc.Applied, 2, "ml-ns", opts.WorkloadName)
		if applied := commandsWithPrefix(mockExec, "kubectl apply"); len(applied) != 0 {
			t.Errorf("expected 0 kubectl apply subprocesses, got %v", applied)
		}
	})

	t.Run("dry-run skips cluster policy queries", func(t *testing.T) {
		kc := &k8stest.MockKubeClient{Namespace: "ml-ns", ListCounts: map[string]int{}}
		mockExec := k8stest.NewMockExecutor(nil)
		orc := newTestGKEOrchestrator(mockExec)
		orc.client.KubeClient = kc
		orc.client.Namespace = "ml-ns"
		outPath := filepath.Join(t.TempDir(), "out.yaml")
		if err := orc.ApplyManifest(burstableJobSetManifest, outPath, "policy-test"); err != nil {
			t.Fatalf("ApplyManifest(dry-run) unexpected err: %v", err)
		}
		if len(mockExec.Calls) != 0 || len(kc.ListCounts) != 0 {
			t.Errorf("expected 0 cluster calls on dry-run, got exec=%v kc=%v", mockExec.Calls, kc.ListCounts)
		}
	})
}
