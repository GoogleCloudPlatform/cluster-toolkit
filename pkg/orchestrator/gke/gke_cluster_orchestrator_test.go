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
	"context"
	"errors"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/internal/k8stest"
	"hpc-toolkit/pkg/orchestrator/k8s"
	"hpc-toolkit/pkg/shell"
	"strings"
	"testing"
)

func TestListEnvironments(t *testing.T) {
	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"gcloud container clusters list --project test-project": {
			{ExitCode: 0, Stdout: `[{"name": "cluster-1", "location": "us-central1-a", "status": "RUNNING"}, {"name": "cluster-2", "location": "us-east1-b", "status": "STOPPED"}]`},
		},
	})
	orc := newTestGKEOrchestrator(mockExec)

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
	if len(mockExec.Timeouts) != 1 || mockExec.Timeouts[0] != shell.DefaultCloudAPITimeout {
		t.Errorf("ListEnvironments timeouts = %v, want [%v]", mockExec.Timeouts, shell.DefaultCloudAPITimeout)
	}
}

func TestListEnvironments_Timeout(t *testing.T) {
	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"gcloud container clusters list --project test-project": {
			{ExitCode: -1, Err: context.DeadlineExceeded},
		},
	})
	orc := newTestGKEOrchestrator(mockExec)

	_, err := orc.ListEnvironments(orchestrator.ListOptions{ProjectID: "test-project"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ListEnvironments() err = %v, want context.DeadlineExceeded", err)
	}
}

func TestGetClusterInfo(t *testing.T) {
	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"gcloud container clusters describe cluster-1 --location us-central1-a --project test-project --format=json": {
			{ExitCode: 0, Stdout: `{"name": "cluster-1", "location": "us-central1-a", "nodePools": [{"name": "pool-1", "config": {"machineType": "n2-standard-4"}, "initialNodeCount": 2, "status": "RUNNING"}]}`},
		},
	})
	orc := newTestGKEOrchestrator(mockExec)

	info, err := orc.GetClusterInfo("cluster-1", orchestrator.ListOptions{ClusterLocation: "us-central1-a", ProjectID: "test-project"})
	if err != nil {
		t.Fatalf("GetClusterInfo failed: %v", err)
	}

	for _, want := range []string{"Cluster Resource Summary for: cluster-1", "Location: us-central1-a", "NodePool: pool-1", "MachineType: n2-standard-4", "Count: 2", "Status: RUNNING"} {
		if !strings.Contains(info, want) {
			t.Errorf("GetClusterInfo() missing %q in:\n%s", want, info)
		}
	}
	if len(mockExec.Timeouts) != 1 || mockExec.Timeouts[0] != shell.DefaultCloudAPITimeout {
		t.Errorf("GetClusterInfo timeouts = %v, want [%v]", mockExec.Timeouts, shell.DefaultCloudAPITimeout)
	}
}

func TestGetClusterInfo_RegionalFallbackAndTimeout(t *testing.T) {
	t.Run("zonal 404 falls back to region", func(t *testing.T) {
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"gcloud container clusters describe cluster-1 --location us-central1-a --project test-project --format=json": {
				{ExitCode: 1, Stderr: "ERROR: (gcloud.container.clusters.describe) ResponseError: code=404, message=Not found"},
			},
			"gcloud container clusters describe cluster-1 --location us-central1 --project test-project --format=json": {
				{ExitCode: 0, Stdout: `{"name": "cluster-1", "location": "us-central1", "nodePools": [{"name": "gpu-pool", "config": {"machineType": "g2-standard-12"}, "initialNodeCount": 4, "status": "RUNNING"}]}`},
			},
		})
		orc := newTestGKEOrchestrator(mockExec)

		info, err := orc.GetClusterInfo("cluster-1", orchestrator.ListOptions{ClusterLocation: "us-central1-a", ProjectID: "test-project"})
		if err != nil {
			t.Fatalf("GetClusterInfo() err = %v", err)
		}
		if !strings.Contains(info, "Location: us-central1") || !strings.Contains(info, "Count: 4") {
			t.Errorf("GetClusterInfo() = %q, want regional location and Count: 4", info)
		}
	})

	t.Run("timeout surfaces DeadlineExceeded", func(t *testing.T) {
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"gcloud container clusters describe cluster-1 --location us-central1-a --project test-project --format=json": {
				{ExitCode: -1, Err: context.DeadlineExceeded},
			},
		})
		orc := newTestGKEOrchestrator(mockExec)
		_, err := orc.GetClusterInfo("cluster-1", orchestrator.ListOptions{ClusterLocation: "us-central1-a", ProjectID: "test-project"})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("GetClusterInfo() err = %v, want context.DeadlineExceeded", err)
		}
	})
}

func TestDescribeEnvironment(t *testing.T) {
	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"gcloud container clusters describe --location=us-central1-a --project=test-project --format=yaml -- cluster-1": {
			{ExitCode: 0, Stdout: "yaml output of describe"},
		},
	})
	orc := newTestGKEOrchestrator(mockExec)

	desc, err := orc.DescribeEnvironment("cluster-1", orchestrator.ListOptions{ClusterLocation: "us-central1-a", ProjectID: "test-project"})
	if err != nil {
		t.Fatalf("DescribeEnvironment failed: %v", err)
	}

	if desc != "yaml output of describe" {
		t.Errorf("Expected 'yaml output of describe', got %q", desc)
	}
	if len(mockExec.Timeouts) != 1 || mockExec.Timeouts[0] != shell.DefaultCloudAPITimeout {
		t.Errorf("DescribeEnvironment timeouts = %v, want [%v]", mockExec.Timeouts, shell.DefaultCloudAPITimeout)
	}
}

func TestDescribeEnvironment_LeadingDashClusterNamePlacedAfterSeparator(t *testing.T) {
	const wantCmd = "gcloud container clusters describe --location=us-central1-a --project=test-project --format=yaml -- -weird-cluster"
	mockExec := k8stest.NewExactExecutor(map[string][]shell.CommandResult{
		wantCmd: {{ExitCode: 0, Stdout: "name: -weird-cluster"}},
	})
	orc := newTestGKEOrchestrator(mockExec)

	desc, err := orc.DescribeEnvironment("-weird-cluster", orchestrator.ListOptions{ClusterLocation: "us-central1-a", ProjectID: "test-project"})
	if err != nil {
		t.Fatalf("DescribeEnvironment(-weird-cluster) err = %v", err)
	}
	if desc != "name: -weird-cluster" {
		t.Errorf("DescribeEnvironment() = %q, want %q", desc, "name: -weird-cluster")
	}
	if mockExec.Count(wantCmd) != 1 {
		t.Errorf("expected exact command %q, calls = %v", wantCmd, mockExec.Calls)
	}
}

func TestDescribeEnvironment_RegionalFallbackAndTimeout(t *testing.T) {
	t.Run("zonal 404 falls back to region", func(t *testing.T) {
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"gcloud container clusters describe --location=us-central1-a --project=test-project --format=yaml -- cluster-1": {
				{ExitCode: 1, Stderr: "ERROR: (gcloud.container.clusters.describe) ResponseError: code=404, message=Not found"},
			},
			"gcloud container clusters describe --location=us-central1 --project=test-project --format=yaml -- cluster-1": {
				{ExitCode: 0, Stdout: "regional yaml output"},
			},
		})
		orc := newTestGKEOrchestrator(mockExec)

		desc, err := orc.DescribeEnvironment("cluster-1", orchestrator.ListOptions{ClusterLocation: "us-central1-a", ProjectID: "test-project"})
		if err != nil {
			t.Fatalf("DescribeEnvironment() err = %v", err)
		}
		if desc != "regional yaml output" {
			t.Errorf("DescribeEnvironment() = %q, want 'regional yaml output'", desc)
		}
		if len(mockExec.Timeouts) != 2 {
			t.Errorf("DescribeEnvironment timeout calls = %d, want 2", len(mockExec.Timeouts))
		}
	})

	t.Run("timeout surfaces DeadlineExceeded", func(t *testing.T) {
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"gcloud container clusters describe --location=us-central1-a --project=test-project --format=yaml -- cluster-1": {
				{ExitCode: -1, Err: context.DeadlineExceeded},
			},
		})
		orc := newTestGKEOrchestrator(mockExec)
		_, err := orc.DescribeEnvironment("cluster-1", orchestrator.ListOptions{ClusterLocation: "us-central1-a", ProjectID: "test-project"})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("DescribeEnvironment() err = %v, want context.DeadlineExceeded", err)
		}
	})
}

func TestDescribeEnvironment_BothZoneAndFallbackFail(t *testing.T) {
	tests := []struct {
		name          string
		location      string
		zoneRes       shell.CommandResult
		regionRes     shell.CommandResult
		wantSubstrs   []string
		forbidSubstrs []string
	}{
		{
			name:        "both 404 preserves zone stderr",
			location:    "us-central1-a",
			zoneRes:     shell.CommandResult{ExitCode: 1, Stderr: "zone 404 not found"},
			regionRes:   shell.CommandResult{ExitCode: 1, Stderr: "region 404 not found"},
			wantSubstrs: []string{"zone us-central1-a and fallback region us-central1", "zone 404 not found"},
		},
		{
			name:        "fallback non-404 stderr surfaces fallback stderr",
			location:    "us-central1-a",
			zoneRes:     shell.CommandResult{ExitCode: 1, Stderr: "zone 404 not found"},
			regionRes:   shell.CommandResult{ExitCode: 1, Stderr: "region 500 internal error"},
			wantSubstrs: []string{"zone us-central1-a and fallback region us-central1", "region 500 internal error"},
		},
		{
			name:          "fallback empty stderr without Err preserves zone stderr",
			location:      "us-central1-a",
			zoneRes:       shell.CommandResult{ExitCode: 1, Stderr: "zone 404 not found"},
			regionRes:     shell.CommandResult{ExitCode: 1},
			wantSubstrs:   []string{"zone us-central1-a and fallback region us-central1", "zone 404 not found"},
			forbidSubstrs: []string{"exit code 1"},
		},
		{
			name:          "fallback empty stderr with Err preserves zone stderr",
			location:      "us-central1-a",
			zoneRes:       shell.CommandResult{ExitCode: 1, Stderr: "zone 404 not found"},
			regionRes:     shell.CommandResult{ExitCode: 2, Err: errors.New("fallback exit status 2")},
			wantSubstrs:   []string{"zone us-central1-a and fallback region us-central1", "zone 404 not found"},
			forbidSubstrs: []string{"fallback exit status 2"},
		},
		{
			name:        "zone empty stderr with Err and fallback 404 surfaces zone Err",
			location:    "us-central1-a",
			zoneRes:     shell.CommandResult{ExitCode: 1, Err: errors.New("zone exit status 1")},
			regionRes:   shell.CommandResult{ExitCode: 1, Stderr: "region 404 not found"},
			wantSubstrs: []string{"zone us-central1-a and fallback region us-central1", "zone exit status 1"},
		},
		{
			name:        "regional failure with empty stderr surfaces Err",
			location:    "us-central1",
			regionRes:   shell.CommandResult{ExitCode: 1, Err: errors.New("regional exit status 1")},
			wantSubstrs: []string{"gcloud container clusters describe failed:", "regional exit status 1"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			responses := map[string][]shell.CommandResult{
				"gcloud container clusters describe --location=us-central1 --project=test-project --format=yaml -- cluster-1": {tc.regionRes},
			}
			if tc.location != "us-central1" {
				responses["gcloud container clusters describe --location="+tc.location+" --project=test-project --format=yaml -- cluster-1"] = []shell.CommandResult{tc.zoneRes}
			}
			orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(responses))
			_, err := orc.DescribeEnvironment("cluster-1", orchestrator.ListOptions{ClusterLocation: tc.location, ProjectID: "test-project"})
			if err == nil {
				t.Fatalf("DescribeEnvironment() err = nil, want error containing %v", tc.wantSubstrs)
			}
			for _, sub := range tc.wantSubstrs {
				if !strings.Contains(err.Error(), sub) {
					t.Errorf("DescribeEnvironment() err = %q, want substring %q", err.Error(), sub)
				}
			}
			for _, sub := range tc.forbidSubstrs {
				if strings.Contains(err.Error(), sub) {
					t.Errorf("DescribeEnvironment() err = %q, must not contain %q", err.Error(), sub)
				}
			}
		})
	}
}

func TestListEnvironments_EmptyStderrUsesErr(t *testing.T) {
	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"gcloud container clusters list --project test-project": {
			{ExitCode: 1, Err: errors.New("exit status 1")},
		},
	})
	orc := newTestGKEOrchestrator(mockExec)
	_, err := orc.ListEnvironments(orchestrator.ListOptions{ProjectID: "test-project"})
	if err == nil || !strings.Contains(err.Error(), "exit status 1") {
		t.Fatalf("ListEnvironments() err = %v, want error containing %q", err, "exit status 1")
	}
}

func TestListVolumes_PinsNamedCluster(t *testing.T) {
	const pvcCmd = "kubectl --context " + k8stest.TestContext + " get pvc --all-namespaces -l ghpc_role=file-system -o json " + k8s.KubectlReadTimeout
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
	if len(exec.Timeouts) != 2 || exec.Timeouts[1] != shell.DefaultCloudAPITimeout {
		t.Errorf("ListVolumes timeouts = %v, want 2 calls ending with %v", exec.Timeouts, shell.DefaultCloudAPITimeout)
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
	const pvcCmd = "kubectl --context " + k8stest.TestContext + " get pvc --all-namespaces -l ghpc_role=file-system -o json " + k8s.KubectlReadTimeout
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
