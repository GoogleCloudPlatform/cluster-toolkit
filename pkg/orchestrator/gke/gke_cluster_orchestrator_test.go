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
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/internal/k8stest"
	"hpc-toolkit/pkg/shell"
	"strings"
	"testing"
)

func TestListEnvironments(t *testing.T) {
	mockResponses := map[string][]shell.CommandResult{
		"gcloud container clusters list --project test-project": {
			{ExitCode: 0, Stdout: `[{"name": "cluster-1", "location": "us-central1-a", "status": "RUNNING"}, {"name": "cluster-2", "location": "us-east1-b", "status": "STOPPED"}]`},
		},
	}
	orc := newTestOrchestrator("", func(o *GKEOrchestrator) {
		o.client.Executor = k8stest.NewMockExecutor(mockResponses)
	})

	envs, err := orc.ListEnvironments(orchestrator.ListOptions{ProjectID: "test-project"})
	if err != nil {
		t.Fatalf("ListEnvironments failed: %v", err)
	}

	if len(envs) != 2 {
		t.Errorf("Expected 2 environments, got %d", len(envs))
	}

	if envs[0].Name != "cluster-1" || envs[0].Status != "RUNNING" {
		t.Errorf("Unexpected environment status: %+v", envs[0])
	}
}

func TestGetClusterInfo(t *testing.T) {
	mockResponses := map[string][]shell.CommandResult{
		"gcloud container clusters describe cluster-1 --location=us-central1-a --project test-project": {
			{ExitCode: 0, Stdout: `{"name": "cluster-1", "location": "us-central1-a", "nodePools": [{"name": "pool-1", "config": {"machineType": "n2-standard-4"}, "count": 2, "status": "RUNNING"}]}`},
		},
	}
	orc := newTestOrchestrator("", func(o *GKEOrchestrator) {
		o.client.Executor = k8stest.NewMockExecutor(mockResponses)
	})

	info, err := orc.GetClusterInfo("cluster-1", orchestrator.ListOptions{ClusterLocation: "us-central1-a", ProjectID: "test-project"})
	if err != nil {
		t.Fatalf("GetClusterInfo failed: %v", err)
	}

	if !strings.Contains(info, "NodePool: pool-1") {
		t.Errorf("Info missing node pool name")
	}
	if !strings.Contains(info, "MachineType: n2-standard-4") {
		t.Errorf("Info missing machine type")
	}
}

func TestDescribeEnvironment(t *testing.T) {
	mockResponses := map[string][]shell.CommandResult{
		"gcloud container clusters describe cluster-1 --location=us-central1-a --project test-project": {
			{ExitCode: 0, Stdout: "yaml output of describe"},
		},
	}
	orc := newTestOrchestrator("", func(o *GKEOrchestrator) {
		o.client.Executor = k8stest.NewMockExecutor(mockResponses)
	})

	desc, err := orc.DescribeEnvironment("cluster-1", orchestrator.ListOptions{ClusterLocation: "us-central1-a", ProjectID: "test-project"})
	if err != nil {
		t.Fatalf("DescribeEnvironment failed: %v", err)
	}

	if desc != "yaml output of describe" {
		t.Errorf("Expected 'yaml output of describe', got %q", desc)
	}
}

func TestListVolumes_PinsNamedCluster(t *testing.T) {
	const pvcCmd = "kubectl --context " + k8stest.TestContext + " get pvc --all-namespaces -l ghpc_role=file-system -o json"
	const describeCmd = "gcloud container clusters describe " + testCluster + " --location " + testLocation + " --project " + testProject + " --format=json"
	exec := k8stest.NewExactExecutor(map[string][]shell.CommandResult{
		describeCmd: {{ExitCode: 0, Stdout: `{"controlPlaneEndpointsConfig":{"dnsEndpointConfig":{"allowExternalTraffic":true,"endpoint":"` + testDNSHost + `"}}}`}},
		pvcCmd:      {{ExitCode: 0, Stdout: `{"items": [{"metadata": {"name": "pvc-1"}, "spec": {"storageClassName": "standard"}}]}`}},
	})
	orc := newTestGKEOrchestrator(exec)
	orc.client.KubeconfigLoader = k8stest.StaticLoader(k8stest.KubeconfigWith("https://"+testDNSHost, nil, gkeExec(), k8stest.TestContext))

	vols, err := orc.ListVolumes(orchestrator.ListOptions{ClusterName: testCluster, ClusterLocation: testLocation, ProjectID: testProject})
	if err != nil {
		t.Fatalf("ListVolumes failed: %v", err)
	}
	if len(vols) != 1 || vols[0].Name != "pvc-1" || vols[0].Type != "standard" || vols[0].Cluster != testCluster {
		t.Errorf("unexpected volumes: %+v", vols)
	}
	if exec.Count(pvcCmd) != 1 {
		t.Errorf("get pvc was not pinned to %q; calls=%v", k8stest.TestContext, exec.Calls)
	}
}

func TestListVolumes_RequiresClusterAndLocation(t *testing.T) {
	orc := newTestGKEOrchestrator(k8stest.NewExactExecutor(nil))
	for _, opts := range []orchestrator.ListOptions{{}, {ClusterName: testCluster}, {ClusterLocation: testLocation}} {
		if _, err := orc.ListVolumes(opts); err == nil {
			t.Errorf("ListVolumes(%+v) error = nil, want error", opts)
		}
	}
}

// A zone given for a regional cluster must be resolved to the region before the context is looked up.
func TestListVolumes_UsesResolvedLocationForContext(t *testing.T) {
	const zone = testLocation + "-a"
	const pvcCmd = "kubectl --context " + k8stest.TestContext + " get pvc --all-namespaces -l ghpc_role=file-system -o json"
	const describeZone = "gcloud container clusters describe " + testCluster + " --location " + zone + " --project " + testProject + " --format=json"
	const describeRegion = "gcloud container clusters describe " + testCluster + " --location " + testLocation + " --project " + testProject + " --format=json"
	exec := k8stest.NewExactExecutor(map[string][]shell.CommandResult{
		describeZone:   {{ExitCode: 1, Stderr: "ERROR: (gcloud.container.clusters.describe) ResponseError: code=404"}},
		describeRegion: {{ExitCode: 0, Stdout: `{"controlPlaneEndpointsConfig":{"dnsEndpointConfig":{"allowExternalTraffic":true,"endpoint":"` + testDNSHost + `"}}}`}},
		pvcCmd:         {{ExitCode: 0, Stdout: `{"items": []}`}},
	})
	orc := newTestGKEOrchestrator(exec)
	orc.client.KubeconfigLoader = k8stest.StaticLoader(k8stest.KubeconfigWith("https://"+testDNSHost, nil, gkeExec(), k8stest.TestContext))

	if _, err := orc.ListVolumes(orchestrator.ListOptions{ClusterName: testCluster, ClusterLocation: zone, ProjectID: testProject}); err != nil {
		t.Fatalf("ListVolumes failed: %v", err)
	}
	if orc.client.KubeContext != k8stest.TestContext {
		t.Errorf("kubeContext = %q, want regional context %q; calls=%v", orc.client.KubeContext, k8stest.TestContext, exec.Calls)
	}
	if exec.Count(pvcCmd) != 1 {
		t.Errorf("get pvc was not pinned to %q; calls=%v", k8stest.TestContext, exec.Calls)
	}
}
