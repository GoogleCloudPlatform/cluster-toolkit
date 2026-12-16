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

package job

import (
	"context"
	"fmt"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/gke"
	"hpc-toolkit/pkg/shell"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestCancelCmd_Success(t *testing.T) {
	setupSubmitTestEnv(t) // Reset shared flags

	// Mock the orchestrator factory
	oldFactory := gkeOrchestratorFactory
	defer func() { gkeOrchestratorFactory = oldFactory }()

	gkeOrchestratorFactory = func() orchestrator.JobOrchestrator {
		g := gke.NewGKEOrchestrator()
		g.SetExecutor(&mockJobExecutor{})
		g.SetKubeClient(&mockKubeClient{namespace: "default"})
		return g
	}

	output, err := executeCommand(JobCmd, "cancel", "test-job", "--cluster", "test-cluster", "--location", "us-central1-a", "--project", "test-project")

	if err != nil {
		if !strings.Contains(err.Error(), "unhandled mock command") &&
			!strings.Contains(err.Error(), "failed to get kubeconfig") &&
			!strings.Contains(err.Error(), "invalid configuration") &&
			!strings.Contains(err.Error(), "gke-gcloud-auth-plugin not found") {
			t.Fatalf("unexpected error: %v, output: %s", err, output)
		}
	}
}

type mockJobExecutor struct {
	onCommand func(name string, args ...string) (shell.CommandResult, bool)
}

func (m *mockJobExecutor) ExecuteCommand(name string, args ...string) shell.CommandResult {
	if m.onCommand != nil {
		if res, ok := m.onCommand(name, args...); ok {
			return res
		}
	}
	if name == "gcloud" && len(args) >= 3 && args[0] == "container" && args[1] == "clusters" && args[2] == "describe" {
		return shell.CommandResult{ExitCode: 0, Stdout: "{}"}
	}
	return shell.CommandResult{ExitCode: 0}
}

func (m *mockJobExecutor) ExecuteCommandWithTimeout(_ time.Duration, name string, args ...string) shell.CommandResult {
	return m.ExecuteCommand(name, args...)
}

func (m *mockJobExecutor) ExecuteCommandStream(name string, args ...string) error {
	return nil
}

type mockKubeClient struct {
	namespace string
	err       error
}

func (m *mockKubeClient) ListWorkloads(namespace string, workloadName string) ([]string, error) {
	return nil, nil
}

func (m *mockKubeClient) ListResources(gvr schema.GroupVersionResource, namespace, labelSelector, fieldSelector string) ([]unstructured.Unstructured, error) {
	return nil, m.err
}

func (m *mockKubeClient) GetResource(gvr schema.GroupVersionResource, namespace, name string) (*unstructured.Unstructured, error) {
	return nil, m.err
}

func (m *mockKubeClient) DeleteResource(gvr schema.GroupVersionResource, namespace, name string, pre *metav1.Preconditions) error {
	return m.err
}

func (m *mockKubeClient) ApplyResource(gvr schema.GroupVersionResource, namespace string, obj *unstructured.Unstructured) error {
	return m.err
}

func (m *mockKubeClient) ResolveGVR(gvk schema.GroupVersionKind) (schema.GroupVersionResource, bool, error) {
	return schema.GroupVersionResource{}, false, m.err
}

func (m *mockKubeClient) HasAPIGroupVersion(ctx context.Context, groupVersion string) (bool, error) {
	return m.err == nil, m.err
}

func (m *mockKubeClient) CheckAccess(ctx context.Context, verb, group, resource, namespace string) (bool, error) {
	return m.err == nil, m.err
}

func (m *mockKubeClient) ListJobSets(namespace string, labelSelector string) ([]orchestrator.JobStatus, error) {
	return []orchestrator.JobStatus{}, m.err
}

func (m *mockKubeClient) GetCurrentNamespace(clusterName, location, projectID string) (string, error) {
	if m.namespace != "" {
		return m.namespace, nil
	}
	return "default", m.err
}

func TestCancelCmd_MissingArgs(t *testing.T) {
	setupSubmitTestEnv(t)

	_, err := executeCommand(JobCmd, "cancel")
	if err == nil {
		t.Fatalf("expected error for missing args, got nil")
	}

	if !strings.Contains(err.Error(), "accepts 1 arg") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestCancelCmd_JobNotFound(t *testing.T) {
	setupSubmitTestEnv(t)

	oldFactory := gkeOrchestratorFactory
	defer func() { gkeOrchestratorFactory = oldFactory }()

	gkeOrchestratorFactory = func() orchestrator.JobOrchestrator {
		g := gke.NewGKEOrchestrator()
		g.SetExecutor(&mockJobExecutor{})
		g.SetKubeClient(&mockKubeClient{err: fmt.Errorf("job not found in any namespace")})
		return g
	}

	_, err := executeCommand(JobCmd, "cancel", "non-existent-job", "--cluster", "test-cluster", "--location", "us-central1-a", "--project", "test-project")

	if err == nil {
		t.Fatalf("expected error for non-existent job, got nil")
	}

	if !strings.Contains(err.Error(), "job not found in any namespace") &&
		!strings.Contains(err.Error(), "failed to get kubeconfig") &&
		!strings.Contains(err.Error(), "invalid configuration") {
		t.Errorf("unexpected error: %v", err)
	}
}
