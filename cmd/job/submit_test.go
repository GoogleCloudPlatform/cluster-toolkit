// Copyright 2024 Google LLC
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
	"bytes"
	"context"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/shell"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

func TestMain(m *testing.M) {
	_ = os.Unsetenv("GCLUSTER_REFRESH_CREDENTIALS")
	// Mock store globally for tests to skip prerequisite checks by default.
	// Tests that need to verify prerequisite checks can override it.
	store = &MockPrereqStore{
		State: prereqState{
			LastCheckedTimestamp:         time.Now(),
			LastCheckedProjectID:         "test-project",
			GCloudSDKInstalled:           true,
			GCloudProjectConfigured:      true,
			GCloudAuthenticated:          true,
			ADCConfigured:                true,
			KubectlInstalled:             true,
			GKEGCloudAuthPluginInstalled: true,
			ArtifactRegistryAPIEnabled:   true,
		},
	}

	code := m.Run()
	os.Exit(code)
}

func executeCommand(root *cobra.Command, args ...string) (string, error) {
	buf := new(bytes.Buffer)
	root.SetOut(buf)
	root.SetErr(buf)
	root.SetArgs(args)

	err := root.Execute()

	return buf.String(), err
}

func TestSubmitCmd_PathwaysDryRun(t *testing.T) {
	tmpfile, err := os.CreateTemp("", "pathways-manifest-*.yaml")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(tmpfile.Name())

	oldStore := store
	defer func() { store = oldStore }()
	store = &MockPrereqStore{
		State: prereqState{
			LastCheckedTimestamp:         time.Now(),
			LastCheckedProjectID:         "test-project",
			GCloudSDKInstalled:           true,
			GCloudAuthenticated:          true,
			ADCConfigured:                true,
			KubectlInstalled:             true,
			GKEGCloudAuthPluginInstalled: true,
		},
	}

	oldFactory := gkeOrchestratorFactory
	defer func() { gkeOrchestratorFactory = oldFactory }()

	gkeOrchestratorFactory = func() orchestrator.JobOrchestrator {
		return &mockOrchestrator{}
	}

	// Reset flags before each test
	setupSubmitTestEnv(t)

	output, err := executeCommand(JobCmd,
		"submit",
		"--pathways",
		"--name", "pathways-test",
		"--image", "busybox",
		"--command", "echo hello",
		"--cluster", "test-cluster",
		"--location", "us-central1-a",
		"--project", "test-project",
		"--dry-run-out", tmpfile.Name(),
		"--pathways-proxy-server-image", "proxy:latest",
		"--pathways-server-image", "server:latest",
		"--pathways-worker-image", "worker:latest",
		"--pathways-gcs-location", "gs://my-bucket",
		"--compute-type", "n2-standard-4",
	)

	if err != nil {
		if !strings.Contains(output, "gcloud not found") {
			t.Fatalf("command failed with error: %v, output: %s", err, output)
		}
	}

	manifest, err := os.ReadFile(tmpfile.Name())
	if err != nil {
		t.Fatalf("failed to read dry-run output file: %v", err)
	}

	// Verify the manifest content
	manifestStr := string(manifest)
	if !strings.Contains(manifestStr, "name: pathways-test") {
		t.Errorf("manifest does not contain correct workload name")
	}

	if !strings.Contains(manifestStr, "image: proxy:latest") {
		t.Errorf("manifest does not contain correct proxy image")
	}

	if !strings.Contains(manifestStr, "--gcs_location=gs://my-bucket") {
		t.Errorf("manifest does not contain correct GCS location")
	}
}

func TestSubmitCmd_RegularDryRun(t *testing.T) {
	tmpfile, err := os.CreateTemp("", "regular-manifest-*.yaml")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(tmpfile.Name())

	oldStore := store
	defer func() { store = oldStore }()
	store = &MockPrereqStore{
		State: prereqState{
			LastCheckedTimestamp:         time.Now(),
			LastCheckedProjectID:         "test-project",
			GCloudSDKInstalled:           true,
			GCloudAuthenticated:          true,
			ADCConfigured:                true,
			KubectlInstalled:             true,
			GKEGCloudAuthPluginInstalled: true,
		},
	}

	oldFactory := gkeOrchestratorFactory
	defer func() { gkeOrchestratorFactory = oldFactory }()

	// Reset flags before each test
	setupSubmitTestEnv(t)

	mockOrc := &mockOrchestrator{}
	gkeOrchestratorFactory = func() orchestrator.JobOrchestrator {
		return mockOrc
	}

	output, err := executeCommand(JobCmd,
		"submit",
		"--name", "regular-test",
		"--image", "busybox",
		"--command", "echo hello",
		"--cluster", "test-cluster",
		"--location", "us-central1-a",
		"--project", "test-project",
		"--dry-run-out", tmpfile.Name(),
		"--compute-type", "n2-standard-4",
		"--enable-ml-diagnostics",
	)

	if err != nil {
		if !strings.Contains(output, "gcloud not found") {
			t.Fatalf("command failed with error: %v, output: %s", err, output)
		}
	}

	// Read the output file
	manifest, err := os.ReadFile(tmpfile.Name())
	if err != nil {
		t.Fatalf("failed to read dry-run output file: %v", err)
	}

	// Verify the manifest content
	manifestStr := string(manifest)
	if !strings.Contains(manifestStr, "name: regular-test") {
		t.Errorf("manifest does not contain correct workload name")
	}

	if !strings.Contains(manifestStr, "image: busybox") {
		t.Errorf("manifest does not contain correct image")
	}

	if !mockOrc.SubmittedJob.MLDiagnosticsEnabled {
		t.Errorf("Expected MLDiagnosticsEnabled to be true in submitted JobDefinition")
	}
}

func TestSubmitCmd_TPUWithNumNodes_ForwardsFlagToOrchestrator(t *testing.T) {
	setupSubmitTestEnv(t)
	mockOrc := &mockOrchestrator{}
	gkeOrchestratorFactory = func() orchestrator.JobOrchestrator { return mockOrc }

	oldStore := store
	defer func() { store = oldStore }()
	store = &MockPrereqStore{
		State: prereqState{
			LastCheckedTimestamp:         time.Now(),
			LastCheckedProjectID:         "test-project",
			GCloudSDKInstalled:           true,
			GCloudAuthenticated:          true,
			ADCConfigured:                true,
			KubectlInstalled:             true,
			GKEGCloudAuthPluginInstalled: true,
		},
	}

	_, err := executeCommand(JobCmd,
		"submit",
		"--name", "tpu-num-nodes-test",
		"--image", "busybox",
		"--command", "echo hello",
		"--cluster", "test-cluster",
		"--location", "us-central1-a",
		"--project", "test-project",
		"--compute-type", "v6e-8",
		"--num-nodes", "2",
	)
	if err != nil {
		t.Fatalf("expected CLI to delegate TPU --num-nodes check to orchestrator, got err: %v", err)
	}
	if !mockOrc.SubmittedJob.NumNodesSpecified || mockOrc.SubmittedJob.NodesPerSlice != 2 {
		t.Errorf("expected NumNodesSpecified=true NodesPerSlice=2 forwarded to orchestrator, got (%v, %d)",
			mockOrc.SubmittedJob.NumNodesSpecified, mockOrc.SubmittedJob.NodesPerSlice)
	}
}

func TestSubmitCmd_LongWorkloadName_Fails(t *testing.T) {
	setupSubmitTestEnv(t)

	oldStore := store
	defer func() { store = oldStore }()
	store = &MockPrereqStore{
		State: prereqState{
			LastCheckedTimestamp: time.Now(),
		},
	}

	_, err := executeCommand(JobCmd,
		"submit",
		"--name", "a-very-long-workload-name-that-exceeds-28-characters",
		"--image", "busybox",
		"--command", "echo hello",
		"--cluster", "test-cluster",
		"--location", "us-central1-a",
		"--project", "test-project",
		"--compute-type", "n2-standard-4",
	)

	if err == nil {
		t.Fatalf("expected error when passing long workload name, but got nil")
	}

	expectedErr := "cannot exceed 28 characters"
	if !strings.Contains(err.Error(), expectedErr) {
		t.Errorf("expected error message to contain %q, got: %v", expectedErr, err)
	}
}

func TestValidateWorkloadNameLength(t *testing.T) {
	if maxPathwaysWorkloadNameLen != 22 {
		t.Fatalf("maxPathwaysWorkloadNameLen = %d, want 22", maxPathwaysWorkloadNameLen)
	}
	tests := []struct {
		name       string
		isPathways bool
		wantErr    bool
	}{
		{strings.Repeat("a", 22), true, false},
		{strings.Repeat("a", 23), true, true},
		{strings.Repeat("a", 28), false, false},
		{strings.Repeat("a", 29), false, true},
	}
	for _, tc := range tests {
		err := validateWorkloadNameLength(tc.name, tc.isPathways)
		if (err != nil) != tc.wantErr {
			t.Errorf("validateWorkloadNameLength(%d chars, pathways=%v) err = %v, wantErr %v", len(tc.name), tc.isPathways, err, tc.wantErr)
		}
	}
}

func TestSubmitCmd_PathwaysLongWorkloadName_Fails(t *testing.T) {
	setupSubmitTestEnv(t)

	oldStore := store
	defer func() { store = oldStore }()
	store = &MockPrereqStore{
		State: prereqState{
			LastCheckedTimestamp: time.Now(),
		},
	}

	_, err := executeCommand(JobCmd,
		"submit",
		"--pathways",
		"--name", "a-twenty-three-char-nm1",
		"--image", "busybox",
		"--command", "echo hello",
		"--cluster", "test-cluster",
		"--location", "us-central1-a",
		"--project", "test-project",
		"--compute-type", "n2-standard-4",
		"--pathways-gcs-location", "gs://my-bucket",
	)

	if err == nil {
		t.Fatalf("expected error when passing 23-char Pathways workload name, but got nil")
	}

	for _, want := range []string{"cannot exceed 22 characters for Pathways jobs", "jobset.sigs.k8s.io/coordinator=a-twenty-three-char-nm1-pathways-head-0-0.a-twenty-three-char-nm1"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("expected error message to contain %q, got: %v", want, err)
		}
	}
}

func resetCommandFlags(cmd *cobra.Command) {
	cmd.LocalFlags().VisitAll(func(f *pflag.Flag) {
		if sv, ok := f.Value.(pflag.SliceValue); ok {
			_ = sv.Replace(nil)
		} else {
			_ = f.Value.Set(f.DefValue)
		}
		f.Changed = false
	})
	for _, sub := range cmd.Commands() {
		resetCommandFlags(sub)
	}
}

func resetJobFlags() {
	detectedOrchestratorType = ""
	pathways = orchestrator.PathwaysJobDefinition{}
	resetCommandFlags(JobCmd)
	nodeConstraint = make(map[string]string)
}

func setupSubmitTestEnv(t *testing.T) {
	t.Helper()
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "empty-kubeconfig"))
	t.Setenv("CLOUDSDK_CONFIG", t.TempDir())
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	t.Setenv("GCLUSTER_ORCHESTRATOR", "")
	t.Setenv("GCLUSTER_LABEL_SCHEME", "")
	t.Setenv("GCLUSTER_IMAGE_REPO", "")
	t.Setenv("GCLUSTER_AIR_GAPPED", "")
	t.Setenv("GCLUSTER_REFRESH_CREDENTIALS", "")
	t.Setenv("GCLUSTER_TELEMETRY_IMAGE", "")
	t.Setenv("GCLUSTER_DISABLE_JOBSET", "")
	t.Setenv("GCLUSTER_DISABLE_KUEUE", "")
	t.Setenv("GOOGLE_API_USE_CLIENT_CERTIFICATE", "false")
	resetJobFlags()

	oldStore := store
	t.Cleanup(func() { store = oldStore })
	store = &MockPrereqStore{State: prereqState{LastCheckedTimestamp: time.Now()}}

	oldFactory := gkeOrchestratorFactory
	t.Cleanup(func() {
		gkeOrchestratorFactory = oldFactory
		resetJobFlags()
	})
	gkeOrchestratorFactory = func() orchestrator.JobOrchestrator {
		return &mockOrchestrator{}
	}

	// The real lookup builds an authenticated Artifact Registry client (ADC, enterprise certificate helper,
	// network). Submit tests get an offline stub by default; tests about suggestions override it.
	oldLookup := lookupArtifactRegistryRepos
	t.Cleanup(func() { lookupArtifactRegistryRepos = oldLookup })
	lookupArtifactRegistryRepos = func(context.Context, string, string) ([]string, bool) { return nil, false }
}

type mockOrchestrator struct {
	orchestrator.JobOrchestrator
	initializeFunc     func(string, string, string) (string, error)
	listJobsFunc       func(orchestrator.ListOptions) ([]orchestrator.JobStatus, error)
	getJobLogsFunc     func(string, orchestrator.LogsOptions) (string, error)
	cancelJobFunc      func(string, orchestrator.CancelOptions) error
	inspectClusterFunc func(orchestrator.InspectOptions) error
	InitClusterName    string
	InitLocation       string
	InitProjectID      string
	SubmittedJob       orchestrator.JobDefinition
}

func (m *mockOrchestrator) Initialize(clusterName, location, projectID string) (string, error) {
	m.InitClusterName = clusterName
	m.InitLocation = location
	m.InitProjectID = projectID
	if m.initializeFunc != nil {
		return m.initializeFunc(clusterName, location, projectID)
	}
	return location, nil
}

func (m *mockOrchestrator) ListJobs(opts orchestrator.ListOptions) ([]orchestrator.JobStatus, error) {
	if m.listJobsFunc != nil {
		return m.listJobsFunc(opts)
	}
	return nil, nil
}

func (m *mockOrchestrator) GetJobLogs(name string, opts orchestrator.LogsOptions) (string, error) {
	if m.getJobLogsFunc != nil {
		return m.getJobLogsFunc(name, opts)
	}
	return "", nil
}

func (m *mockOrchestrator) CancelJob(name string, opts orchestrator.CancelOptions) error {
	if m.cancelJobFunc != nil {
		return m.cancelJobFunc(name, opts)
	}
	return nil
}

func (m *mockOrchestrator) InspectCluster(opts orchestrator.InspectOptions) error {
	if m.inspectClusterFunc != nil {
		return m.inspectClusterFunc(opts)
	}
	return nil
}

func (m *mockOrchestrator) SubmitJob(job orchestrator.JobDefinition) error {
	m.SubmittedJob = job
	if job.DryRunManifest != "" {
		var content string
		if job.IsPathwaysJob {
			content = "name: " + job.WorkloadName + "\nimage: proxy:latest\n--gcs_location=gs://my-bucket"
		} else {
			content = "name: " + job.WorkloadName + "\nimage: busybox"
		}
		return os.WriteFile(job.DryRunManifest, []byte(content), 0644)
	}
	return nil
}

type MockPrereqStore struct {
	State prereqState
}

func (m *MockPrereqStore) Load() prereqState {
	state := m.State
	if state.LastCheckedProjectID == "" {
		state.LastCheckedProjectID = "test-project"
	}
	// If the test set a timestamp (indicating it wants to simulate a cache state),
	// we automatically set all validation flags to true to bypass checks in tests by default.
	if !state.LastCheckedTimestamp.IsZero() {
		state.GCloudSDKInstalled = true
		state.GCloudProjectConfigured = true
		state.GCloudAuthenticated = true
		state.ADCConfigured = true
		state.KubectlInstalled = true
		state.GKEGCloudAuthPluginInstalled = true
		state.ArtifactRegistryAPIEnabled = true
	}
	return state
}

func (m *MockPrereqStore) Save(state prereqState) {
	m.State = state
}

func TestParseDurationToSeconds(t *testing.T) {
	tests := []struct {
		name    string
		dStr    string
		want    int
		wantErr bool
	}{
		{"Zero", "0", 0, false},
		{"Zero Seconds", "0s", 0, false},
		{"Seconds", "30s", 30, false},
		{"Minutes", "5m", 300, false},
		{"Hours", "1h", 3600, false},
		{"Composite Duration", "1h30m", 5400, false},
		{"Trimmed Duration", " 45s ", 45, false},
		{"Raw Integer", "3600", 3600, false},
		{"Trimmed Raw Integer", " 120 ", 120, false},
		{"MaxInt32 Raw", "2147483647", math.MaxInt32, false},
		{"Trailing Garbage Integer", "3600abc", 0, true},
		{"Trailing Garbage Duration", "30sfoo", 0, true},
		{"Trailing Words", "10 seconds", 0, true},
		{"Negative Raw Integer", "-5", 0, true},
		{"Negative Duration", "-5s", 0, true},
		{"Negative Hours", "-1h", 0, true},
		{"Subsecond Milliseconds", "500ms", 0, true},
		{"Fractional Seconds", "1.5s", 0, true},
		{"Composite Fractional", "1s500ms", 0, true},
		{"Exceeds MaxInt32 Raw", "2147483648", 0, true},
		{"Exceeds MaxInt32 Duration", "1000000h", 0, true},
		{"Duration Int64 Overflow", "2562048h", 0, true},
		{"Integer Overflow", "99999999999999999999", 0, true},
		{"Empty", "", 0, true},
		{"Whitespace", "   ", 0, true},
		{"Invalid Format", "abc", 0, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseDurationToSeconds(tt.dStr, "--test-flag")
			if (err != nil) != tt.wantErr {
				t.Errorf("parseDurationToSeconds(%q) error = %v, wantErr %v", tt.dStr, err, tt.wantErr)
				return
			}
			if got != tt.want {
				t.Errorf("parseDurationToSeconds(%q) got = %v, want %v", tt.dStr, got, tt.want)
			}
		})
	}
}

func TestSubmitCmd_MissingRepoEnvVar(t *testing.T) {
	setupSubmitTestEnv(t)

	t.Setenv("GCLUSTER_IMAGE_REPO", "")

	oldStore := store
	defer func() { store = oldStore }()
	store = &MockPrereqStore{State: prereqState{LastCheckedTimestamp: time.Now()}}

	oldFactory := gkeOrchestratorFactory
	defer func() { gkeOrchestratorFactory = oldFactory }()
	gkeOrchestratorFactory = func() orchestrator.JobOrchestrator {
		return &mockOrchestrator{}
	}

	_, err := executeCommand(JobCmd,
		"submit",
		"--name", "fail-test",
		"--base-image", "python:3.9-slim",
		"--build-context", "job_details",
		"--command", "echo hello",
		"--compute-type", "n2-standard-4",
		"--cluster", "test-cluster",
		"--location", "test-location",
		"--project", "test-project",
	)

	if err == nil {
		t.Fatal("expected error for missing GCLUSTER_IMAGE_REPO, got nil")
	}

	if !strings.Contains(err.Error(), "GCLUSTER_IMAGE_REPO environment variable is required") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestSubmitCmd_MissingRepoEnvVar_DynamicSuggestions(t *testing.T) {
	setupSubmitTestEnv(t)

	t.Setenv("GCLUSTER_IMAGE_REPO", "")

	oldStore := store
	defer func() { store = oldStore }()
	store = &MockPrereqStore{State: prereqState{LastCheckedTimestamp: time.Now()}}

	oldFactory := gkeOrchestratorFactory
	defer func() { gkeOrchestratorFactory = oldFactory }()
	gkeOrchestratorFactory = func() orchestrator.JobOrchestrator {
		return &mockOrchestrator{}
	}

	oldLookup := lookupArtifactRegistryRepos
	defer func() { lookupArtifactRegistryRepos = oldLookup }()
	lookupArtifactRegistryRepos = func(ctx context.Context, projectID, location string) ([]string, bool) {
		return []string{"repo1", "repo2", "repo3"}, false
	}

	_, err := executeCommand(JobCmd,
		"submit",
		"--name", "fail-test",
		"--base-image", "python:3.9-slim",
		"--build-context", "job_details",
		"--command", "echo hello",
		"--compute-type", "n2-standard-4",
		"--cluster", "test-cluster",
		"--location", "us-central1-a",
		"--project", "test-project",
	)

	if err == nil {
		t.Fatal("expected error for missing GCLUSTER_IMAGE_REPO, got nil")
	}

	expectedMsg := "GCLUSTER_IMAGE_REPO environment variable is required when using --build-context.\n\nAvailable Docker repositories in project 'test-project' and region 'us-central1' are: 'repo1', 'repo2', 'repo3'.\n\nTo view all repositories, you can run:\n\t> gcloud artifacts repositories list --project=test-project --location=us-central1 --filter=\"format=DOCKER\" --format=\"value(name.basename())\"\n\nPlease set your environment variable to one of these (e.g., export GCLUSTER_IMAGE_REPO=repo1)"
	if !strings.Contains(err.Error(), expectedMsg) {
		t.Errorf("unexpected error: %v\nexpected contained: %v", err, expectedMsg)
	}
}

func TestSubmitCmd_MissingUserEnvVar(t *testing.T) {
	setupSubmitTestEnv(t)

	origUser := os.Getenv("USER")
	origUsername := os.Getenv("USERNAME")
	os.Setenv("USER", "")
	os.Setenv("USERNAME", "")
	defer os.Setenv("USER", origUser)
	defer os.Setenv("USERNAME", origUsername)

	origRepo := os.Getenv("GCLUSTER_IMAGE_REPO")
	os.Setenv("GCLUSTER_IMAGE_REPO", "gcluster")
	defer os.Setenv("GCLUSTER_IMAGE_REPO", origRepo)

	oldStore := store
	defer func() { store = oldStore }()
	store = &MockPrereqStore{State: prereqState{LastCheckedTimestamp: time.Now()}}

	oldFactory := gkeOrchestratorFactory
	defer func() { gkeOrchestratorFactory = oldFactory }()
	gkeOrchestratorFactory = func() orchestrator.JobOrchestrator {
		return &mockOrchestrator{}
	}

	_, err := executeCommand(JobCmd,
		"submit",
		"--name", "fail-test",
		"--base-image", "python:3.9-slim",
		"--build-context", "job_details",
		"--command", "echo hello",
		"--compute-type", "n2-standard-4",
		"--cluster", "test-cluster",
		"--location", "test-location",
		"--project", "test-project",
	)

	if err == nil {
		t.Fatal("expected error for missing user identity, got nil")
	}

	if !strings.Contains(err.Error(), "failed to determine user identity") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestSubmitCmd_InvalidGKENAPProvisioning(t *testing.T) {
	setupSubmitTestEnv(t)

	oldStore := store
	defer func() { store = oldStore }()
	store = &MockPrereqStore{
		State: prereqState{
			LastCheckedTimestamp:         time.Now(),
			LastCheckedProjectID:         "test-project",
			GCloudSDKInstalled:           true,
			GCloudAuthenticated:          true,
			ADCConfigured:                true,
			KubectlInstalled:             true,
			GKEGCloudAuthPluginInstalled: true,
		},
	}

	output, err := executeCommand(JobCmd,
		"submit",
		"--name", "consumption-test",
		"--image", "busybox",
		"--command", "echo hello",
		"--cluster", "test-cluster",
		"--location", "us-central1-a",
		"--project", "test-project",
		"--compute-type", "n2-standard-4",
		"--gke-nap-provisioning", "invalid-model",
	)

	if err == nil {
		t.Fatalf("expected error when passing invalid provisioning model, but got nil")
	}

	expectedErr := "invalid value \"invalid-model\" for --gke-nap-provisioning"
	if !strings.Contains(output, expectedErr) && !strings.Contains(err.Error(), expectedErr) {
		t.Errorf("expected error message to contain %q, got output: %q, err: %v", expectedErr, output, err)
	}
}

func TestSubmitCmd_ReservationModelWithoutName_Fails(t *testing.T) {
	setupSubmitTestEnv(t)

	oldStore := store
	defer func() { store = oldStore }()
	store = &MockPrereqStore{
		State: prereqState{
			LastCheckedTimestamp:         time.Now(),
			LastCheckedProjectID:         "test-project",
			GCloudSDKInstalled:           true,
			GCloudAuthenticated:          true,
			ADCConfigured:                true,
			KubectlInstalled:             true,
			GKEGCloudAuthPluginInstalled: true,
		},
	}

	output, err := executeCommand(JobCmd,
		"submit",
		"--name", "consumption-test",
		"--image", "busybox",
		"--command", "echo hello",
		"--cluster", "test-cluster",
		"--location", "us-central1-a",
		"--project", "test-project",
		"--compute-type", "n2-standard-4",
		"--gke-nap-provisioning", "reservation",
	)

	if err == nil {
		t.Fatalf("expected error when passing reservation model without reservation name, but got nil")
	}

	expectedErr := "--gke-nap-reservation is required when --gke-nap-provisioning=reservation"
	if !strings.Contains(output, expectedErr) && !strings.Contains(err.Error(), expectedErr) {
		t.Errorf("expected error message to contain %q, got output: %q, err: %v", expectedErr, output, err)
	}
}

func TestSubmitCmd_NonReservationModelWithName_Fails(t *testing.T) {
	setupSubmitTestEnv(t)

	oldStore := store
	defer func() { store = oldStore }()
	store = &MockPrereqStore{
		State: prereqState{
			LastCheckedTimestamp:         time.Now(),
			LastCheckedProjectID:         "test-project",
			GCloudSDKInstalled:           true,
			GCloudAuthenticated:          true,
			ADCConfigured:                true,
			KubectlInstalled:             true,
			GKEGCloudAuthPluginInstalled: true,
		},
	}

	output, err := executeCommand(JobCmd,
		"submit",
		"--name", "consumption-test",
		"--image", "busybox",
		"--command", "echo hello",
		"--cluster", "test-cluster",
		"--location", "us-central1-a",
		"--project", "test-project",
		"--compute-type", "n2-standard-4",
		"--gke-nap-provisioning", "spot",
		"--gke-nap-reservation", "my-reservation",
	)

	if err == nil {
		t.Fatalf("expected error when passing reservation name with spot model, but got nil")
	}

	expectedErr := "--gke-nap-reservation should only be provided when --gke-nap-provisioning=reservation"
	if !strings.Contains(output, expectedErr) && !strings.Contains(err.Error(), expectedErr) {
		t.Errorf("expected error message to contain %q, got output: %q, err: %v", expectedErr, output, err)
	}
}

func TestSubmitCmd_DryRunMissingDir_Approved(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "gcluster-submit-test-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmpDir)

	missingDirPath := filepath.Join(tmpDir, "non-existent-sub-dir", "manifest.yaml")

	oldStore := store
	defer func() { store = oldStore }()
	store = &MockPrereqStore{State: prereqState{LastCheckedTimestamp: time.Now()}}

	oldFactory := gkeOrchestratorFactory
	defer func() { gkeOrchestratorFactory = oldFactory }()
	gkeOrchestratorFactory = func() orchestrator.JobOrchestrator {
		return &mockOrchestrator{}
	}

	oldPrompt := shell.PromptYesNo
	defer func() { shell.PromptYesNo = oldPrompt }()
	shell.PromptYesNo = func(prompt string) bool { return true }

	setupSubmitTestEnv(t)

	_, err = executeCommand(JobCmd,
		"submit",
		"--name", "dry-run-missing-dir-test",
		"--image", "busybox",
		"--command", "echo hello",
		"--compute-type", "n2-standard-4",
		"--cluster", "test-cluster",
		"--location", "test-location",
		"--project", "test-project",
		"--dry-run-out", missingDirPath,
	)

	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}

	if _, err := os.Stat(filepath.Dir(missingDirPath)); err != nil {
		t.Errorf("expected directory %q to exist, got error: %v", filepath.Dir(missingDirPath), err)
	}

	if _, err := os.Stat(missingDirPath); err != nil {
		t.Errorf("expected file %q to exist, got error: %v", missingDirPath, err)
	}
}

func TestSubmitCmd_DryRunMissingDir_Rejected(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "gcluster-submit-test-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmpDir)

	missingDirPath := filepath.Join(tmpDir, "non-existent-sub-dir", "manifest.yaml")

	oldStore := store
	defer func() { store = oldStore }()
	store = &MockPrereqStore{State: prereqState{LastCheckedTimestamp: time.Now()}}

	oldFactory := gkeOrchestratorFactory
	defer func() { gkeOrchestratorFactory = oldFactory }()
	gkeOrchestratorFactory = func() orchestrator.JobOrchestrator {
		return &mockOrchestrator{}
	}

	oldPrompt := shell.PromptYesNo
	defer func() { shell.PromptYesNo = oldPrompt }()
	shell.PromptYesNo = func(prompt string) bool { return false }

	setupSubmitTestEnv(t)

	output, err := executeCommand(JobCmd,
		"submit",
		"--name", "dry-run-missing-dir-test",
		"--image", "busybox",
		"--command", "echo hello",
		"--compute-type", "n2-standard-4",
		"--cluster", "test-cluster",
		"--location", "test-location",
		"--project", "test-project",
		"--dry-run-out", missingDirPath,
	)

	if err == nil {
		t.Fatal("expected error, got nil")
	}

	expectedErr := "directory \"" + filepath.Dir(missingDirPath) + "\" does not exist"
	if !strings.Contains(err.Error(), expectedErr) {
		t.Errorf("expected error containing %q, got: %v, output: %s", expectedErr, err, output)
	}

	if _, err := os.Stat(filepath.Dir(missingDirPath)); !os.IsNotExist(err) {
		t.Errorf("expected directory %q to not exist, but it does", filepath.Dir(missingDirPath))
	}
}

func TestSubmitCmd_DryRunIsDir_Existing(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "gcluster-submit-test-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmpDir)

	oldStore := store
	defer func() { store = oldStore }()
	store = &MockPrereqStore{State: prereqState{LastCheckedTimestamp: time.Now()}}

	setupSubmitTestEnv(t)

	_, err = executeCommand(JobCmd,
		"submit",
		"--name", "dry-run-dir-test",
		"--image", "busybox",
		"--command", "echo hello",
		"--compute-type", "n2-standard-4",
		"--cluster", "test-cluster",
		"--location", "test-location",
		"--project", "test-project",
		"--dry-run-out", tmpDir,
	)

	if err == nil {
		t.Fatal("expected error, got nil")
	}

	expectedErr := "must be a file path, not a directory path"
	if !strings.Contains(err.Error(), expectedErr) {
		t.Errorf("expected error containing %q, got: %v", expectedErr, err)
	}
}

func TestSubmitCmd_DryRunIsDir_TrailingSlash(t *testing.T) {
	oldStore := store
	defer func() { store = oldStore }()
	store = &MockPrereqStore{State: prereqState{LastCheckedTimestamp: time.Now()}}

	setupSubmitTestEnv(t)

	_, err := executeCommand(JobCmd,
		"submit",
		"--name", "dry-run-dir-test",
		"--image", "busybox",
		"--command", "echo hello",
		"--compute-type", "n2-standard-4",
		"--cluster", "test-cluster",
		"--location", "test-location",
		"--project", "test-project",
		"--dry-run-out", "/some/random/dir/path/",
	)

	if err == nil {
		t.Fatal("expected error, got nil")
	}

	expectedErr := "must be a file path, not a directory path"
	if !strings.Contains(err.Error(), expectedErr) {
		t.Errorf("expected error containing %q, got: %v", expectedErr, err)
	}
}

func TestSubmitCmd_ValidEnvVars(t *testing.T) {
	oldStore := store
	defer func() { store = oldStore }()
	store = &MockPrereqStore{
		State: prereqState{
			LastCheckedTimestamp: time.Now(),
			LastCheckedProjectID: "test-project",
			GCloudSDKInstalled:   true,
			GCloudAuthenticated:  true,
			ADCConfigured:        true,
			KubectlInstalled:     true,
		},
	}

	oldFactory := gkeOrchestratorFactory
	defer func() { gkeOrchestratorFactory = oldFactory }()
	gkeOrchestratorFactory = func() orchestrator.JobOrchestrator {
		return &mockOrchestrator{}
	}

	setupSubmitTestEnv(t)

	_, err := executeCommand(JobCmd,
		"submit",
		"--name", "env-test",
		"--image", "busybox",
		"--command", "echo hello",
		"--compute-type", "n2-standard-4",
		"--cluster", "test-cluster",
		"--location", "test-location",
		"--project", "test-project",
		"--env", "MY_VAR=value",
		"--env", "ANOTHER_VAR=foo=bar", // handles multiple '='
	)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestSubmitCmd_InvalidEnvFormat_Fails(t *testing.T) {
	oldStore := store
	defer func() { store = oldStore }()
	store = &MockPrereqStore{
		State: prereqState{
			LastCheckedTimestamp: time.Now(),
			LastCheckedProjectID: "test-project",
			GCloudSDKInstalled:   true,
			GCloudAuthenticated:  true,
			ADCConfigured:        true,
			KubectlInstalled:     true,
		},
	}

	setupSubmitTestEnv(t)

	_, err := executeCommand(JobCmd,
		"submit",
		"--name", "env-test",
		"--image", "busybox",
		"--command", "echo hello",
		"--compute-type", "n2-standard-4",
		"--cluster", "test-cluster",
		"--location", "test-location",
		"--project", "test-project",
		"--env", "INVALID_ENV",
	)

	if err == nil {
		t.Fatal("expected error, got nil")
	}

	expectedErr := "invalid environment variable format"
	if !strings.Contains(err.Error(), expectedErr) {
		t.Errorf("expected error containing %q, got: %v", expectedErr, err)
	}
}

func TestSubmitCmd_PathwaysEnv_Success(t *testing.T) {
	oldStore := store
	defer func() { store = oldStore }()
	store = &MockPrereqStore{
		State: prereqState{
			LastCheckedTimestamp: time.Now(),
			LastCheckedProjectID: "test-project",
			GCloudSDKInstalled:   true,
			GCloudAuthenticated:  true,
			ADCConfigured:        true,
			KubectlInstalled:     true,
		},
	}

	oldFactory := gkeOrchestratorFactory
	defer func() { gkeOrchestratorFactory = oldFactory }()

	gkeOrchestratorFactory = func() orchestrator.JobOrchestrator {
		return &mockOrchestrator{}
	}

	setupSubmitTestEnv(t)

	_, err := executeCommand(JobCmd,
		"submit",
		"--pathways",
		"--pathways-gcs-location", "gs://foo",
		"--name", "pathways-env-test",
		"--image", "busybox",
		"--command", "echo hello",
		"--compute-type", "n2-standard-4",
		"--cluster", "test-cluster",
		"--location", "test-location",
		"--project", "test-project",
		"--pathways-proxy-env", "PROXY_VAR=value",
		"--pathways-server-env", "SERVER_VAR=foo=bar",
		"--pathways-worker-env", "WORKER_VAR=baz",
	)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestSubmitCmd_PathwaysEnv_InvalidFormat_Fails(t *testing.T) {
	oldStore := store
	defer func() { store = oldStore }()
	store = &MockPrereqStore{
		State: prereqState{
			LastCheckedTimestamp: time.Now(),
			LastCheckedProjectID: "test-project",
			GCloudSDKInstalled:   true,
			GCloudAuthenticated:  true,
			ADCConfigured:        true,
			KubectlInstalled:     true,
		},
	}

	oldFactory := gkeOrchestratorFactory
	defer func() { gkeOrchestratorFactory = oldFactory }()

	gkeOrchestratorFactory = func() orchestrator.JobOrchestrator {
		return &mockOrchestrator{}
	}

	setupSubmitTestEnv(t)

	_, err := executeCommand(JobCmd,
		"submit",
		"--pathways",
		"--pathways-gcs-location", "gs://foo",
		"--name", "pathways-env-test",
		"--image", "busybox",
		"--command", "echo hello",
		"--compute-type", "n2-standard-4",
		"--cluster", "test-cluster",
		"--location", "test-location",
		"--project", "test-project",
		"--pathways-server-env", "INVALID_ENV",
	)

	if err == nil {
		t.Fatal("expected error, got nil")
	}

	expectedErr := "invalid environment variable format"
	if !strings.Contains(err.Error(), expectedErr) {
		t.Errorf("expected error containing %q, got: %v", expectedErr, err)
	}
}

func TestSubmitCmd_PathwaysSidecarEnv(t *testing.T) {
	baseArgs := []string{
		"submit",
		"--pathways",
		"--pathways-gcs-location", "gs://foo",
		"--name", "pw-sidecar-env",
		"--image", "busybox",
		"--command", "echo hello",
		"--compute-type", "v6e-4",
		"--cluster", "test-cluster",
		"--location", "us-central1-a",
		"--project", "test-project",
	}

	t.Run("parses repeatable flags with sidecar image", func(t *testing.T) {
		setupSubmitTestEnv(t)
		mockOrc := &mockOrchestrator{}
		gkeOrchestratorFactory = func() orchestrator.JobOrchestrator { return mockOrc }

		args := append(slices.Clone(baseArgs),
			"--pathways-colocated-python-sidecar-image", "sidecar:v1",
			"--pathways-sidecar-env", "FOO=bar",
			"--pathways-sidecar-env", "TCMALLOC_RELEASE_RATE=5",
			"--pathways-sidecar-env", "EXTRA=a=b",
		)
		if _, err := executeCommand(JobCmd, args...); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := map[string]string{
			"FOO":                   "bar",
			"TCMALLOC_RELEASE_RATE": "5",
			"EXTRA":                 "a=b",
		}
		if !maps.Equal(mockOrc.SubmittedJob.Pathways.SidecarEnv, want) {
			t.Errorf("SubmittedJob.Pathways.SidecarEnv = %v, want %v", mockOrc.SubmittedJob.Pathways.SidecarEnv, want)
		}
	})

	t.Run("allowed with --pathways-deploy-sps when sidecar image is set", func(t *testing.T) {
		setupSubmitTestEnv(t)
		mockOrc := &mockOrchestrator{}
		gkeOrchestratorFactory = func() orchestrator.JobOrchestrator { return mockOrc }

		if _, err := executeCommand(JobCmd,
			"submit",
			"--pathways",
			"--pathways-deploy-sps",
			"--pathways-gcs-location", "gs://foo",
			"--name", "pw-sps-sidecar",
			"--compute-type", "v6e-4",
			"--cluster", "test-cluster",
			"--location", "us-central1-a",
			"--project", "test-project",
			"--pathways-colocated-python-sidecar-image", "sidecar:v1",
			"--pathways-sidecar-env", "FOO=bar",
		); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := map[string]string{"FOO": "bar"}
		if !maps.Equal(mockOrc.SubmittedJob.Pathways.SidecarEnv, want) {
			t.Errorf("SubmittedJob.Pathways.SidecarEnv = %v, want %v", mockOrc.SubmittedJob.Pathways.SidecarEnv, want)
		}
	})

	for _, tc := range []struct {
		name    string
		args    []string
		wantErr string
	}{
		{
			name:    "rejects without sidecar image",
			args:    append(slices.Clone(baseArgs), "--pathways-sidecar-env", "FOO=bar"),
			wantErr: "--pathways-sidecar-env requires --pathways-colocated-python-sidecar-image",
		},
		{
			name: "rejects with whitespace-only sidecar image",
			args: append(slices.Clone(baseArgs),
				"--pathways-colocated-python-sidecar-image", "   ",
				"--pathways-sidecar-env", "FOO=bar",
			),
			wantErr: "--pathways-sidecar-env requires --pathways-colocated-python-sidecar-image",
		},
		{
			name: "rejects without --pathways",
			args: []string{
				"submit",
				"--name", "no-pw-sidecar",
				"--image", "busybox",
				"--command", "echo hello",
				"--compute-type", "n2-standard-4",
				"--cluster", "test-cluster",
				"--location", "us-central1-a",
				"--project", "test-project",
				"--pathways-sidecar-env", "FOO=bar",
			},
			wantErr: "pathways flags specified but --pathways flag is missing",
		},
		{
			name: "rejects with --pathways-run-sps-workload",
			args: []string{
				"submit",
				"--pathways",
				"--pathways-run-sps-workload", "sps-v5p",
				"--name", "sps-client",
				"--command", "python3 train.py",
				"--cluster", "test-cluster",
				"--location", "us-central1-a",
				"--project", "test-project",
				"--pathways-sidecar-env", "FOO=bar",
			},
			wantErr: "--pathways-run-sps-workload connects to an existing SPS instance and cannot be used with --pathways-sidecar-env",
		},
		{
			name: "rejects invalid env format",
			args: append(slices.Clone(baseArgs),
				"--pathways-colocated-python-sidecar-image", "sidecar:v1",
				"--pathways-sidecar-env", "INVALID_ENV",
			),
			wantErr: "invalid environment variable format",
		},
		{
			name: "rejects invalid env key",
			args: append(slices.Clone(baseArgs),
				"--pathways-colocated-python-sidecar-image", "sidecar:v1",
				"--pathways-sidecar-env", "1BAD=val",
			),
			wantErr: "invalid environment variable name",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupSubmitTestEnv(t)
			mockOrc := &mockOrchestrator{}
			gkeOrchestratorFactory = func() orchestrator.JobOrchestrator { return mockOrc }

			_, err := executeCommand(JobCmd, tc.args...)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("executeCommand() err = %v, want substring %q", err, tc.wantErr)
			}
			if mockOrc.SubmittedJob.WorkloadName != "" {
				t.Errorf("SubmitJob must not be invoked when validation rejects %s", tc.name)
			}
		})
	}
}

func TestSubmitCmd_InvalidEnvKey_Fails(t *testing.T) {
	tests := []struct {
		name        string
		env         string
		expectedErr string
	}{
		{
			name:        "Starts with digit",
			env:         "1VAR=value",
			expectedErr: "invalid environment variable name",
		},
		{
			name:        "Empty key",
			env:         "=value",
			expectedErr: "invalid environment variable key",
		},
		{
			name:        "Special characters in key",
			env:         "MY-VAR=value",
			expectedErr: "invalid environment variable name",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oldStore := store
			defer func() { store = oldStore }()
			store = &MockPrereqStore{
				State: prereqState{
					LastCheckedTimestamp: time.Now(),
					LastCheckedProjectID: "test-project",
					GCloudSDKInstalled:   true,
					GCloudAuthenticated:  true,
					ADCConfigured:        true,
					KubectlInstalled:     true,
				},
			}

			setupSubmitTestEnv(t)

			_, err := executeCommand(JobCmd,
				"submit",
				"--name", "env-test",
				"--image", "busybox",
				"--command", "echo hello",
				"--compute-type", "n2-standard-4",
				"--cluster", "test-cluster",
				"--location", "test-location",
				"--project", "test-project",
				"--env", tt.env,
			)

			if err == nil {
				t.Fatal("expected error, got nil")
			}

			if !strings.Contains(err.Error(), tt.expectedErr) {
				t.Errorf("expected error containing %q, got: %v", tt.expectedErr, err)
			}
		})
	}
}

func TestSubmitCmd_PathwaysMTCFlags(t *testing.T) {
	oldStore := store
	defer func() { store = oldStore }()
	store = &MockPrereqStore{
		State: prereqState{
			LastCheckedTimestamp:         time.Now(),
			LastCheckedProjectID:         "test-project",
			GCloudSDKInstalled:           true,
			GCloudAuthenticated:          true,
			ADCConfigured:                true,
			KubectlInstalled:             true,
			GKEGCloudAuthPluginInstalled: true,
		},
	}

	oldFactory := gkeOrchestratorFactory
	defer func() { gkeOrchestratorFactory = oldFactory }()

	gkeOrchestratorFactory = func() orchestrator.JobOrchestrator {
		return &mockOrchestrator{}
	}

	setupSubmitTestEnv(t)

	_, err := executeCommand(JobCmd,
		"submit",
		"--pathways",
		"--name", "pathways-mtc-cli-test",
		"--image", "busybox",
		"--command", "echo hello",
		"--cluster", "test-cluster",
		"--location", "us-central1-a",
		"--project", "test-project",
		"--pathways-gcs-location", "gs://my-bucket",
		"--compute-type", "n2-standard-4",
		"--gke-mtc-enabled",
		"--gke-mtc-ramdisk-dir", "/tmp/custom_mtc_dir",
	)

	if err != nil {
		t.Fatalf("command failed with error: %v", err)
	}

	if !gkeMtcEnabled {
		t.Errorf("expected gkeMtcEnabled to be true")
	}

	if gkeMtcRamdiskDirectory != "/tmp/custom_mtc_dir" {
		t.Errorf("expected gkeMtcRamdiskDirectory to be /tmp/custom_mtc_dir, got %s", gkeMtcRamdiskDirectory)
	}

}

func TestSubmitCmd_PathwaysHeadless(t *testing.T) {
	oldStore := store
	defer func() { store = oldStore }()
	store = &MockPrereqStore{
		State: prereqState{
			LastCheckedTimestamp:         time.Now(),
			LastCheckedProjectID:         "test-project",
			GCloudSDKInstalled:           true,
			GCloudAuthenticated:          true,
			ADCConfigured:                true,
			KubectlInstalled:             true,
			GKEGCloudAuthPluginInstalled: true,
		},
	}

	oldFactory := gkeOrchestratorFactory
	defer func() { gkeOrchestratorFactory = oldFactory }()

	gkeOrchestratorFactory = func() orchestrator.JobOrchestrator {
		return &mockOrchestrator{}
	}

	setupSubmitTestEnv(t)

	_, err := executeCommand(JobCmd,
		"submit",
		"--pathways",
		"--pathways-headless",
		"--name", "pathways-headless-test",
		"--cluster", "test-cluster",
		"--location", "us-central1-a",
		"--project", "test-project",
		"--pathways-gcs-location", "gs://my-bucket",
		"--compute-type", "n2-standard-4",
	)

	if err != nil {
		t.Fatalf("command failed with error: %v", err)
	}

	if !pathways.Headless {
		t.Errorf("expected pathways.Headless to be true")
	}
}
func TestSubmitCmd_SkipPrereqs_BypassesChecks(t *testing.T) {
	setupSubmitTestEnv(t)

	oldStore := store
	defer func() { store = oldStore }()
	// Provide a completely empty/stale state. This would ordinarily trigger
	// the prerequisite checks (like checking for gcloud) and fail.
	store = &MockPrereqStore{State: prereqState{}}

	// Force an error in checks to guarantee it fails if they run!
	oldADC := getADCSetupCommandFunc
	defer func() { getADCSetupCommandFunc = oldADC }()
	getADCSetupCommandFunc = func() string {
		return "echo force-failure"
	}

	oldFactory := gkeOrchestratorFactory
	defer func() { gkeOrchestratorFactory = oldFactory }()
	gkeOrchestratorFactory = func() orchestrator.JobOrchestrator {
		return &mockOrchestrator{}
	}

	_, err := executeCommand(JobCmd,
		"submit",
		"--name", "test-skip-true",
		"--image", "busybox",
		"--command", "echo hello",
		"--compute-type", "n2-standard-4",
		"--cluster", "test-cluster",
		"--location", "test-location",
		"--project", "test-project",
		"--skip-prereqs", "true",
	)

	// Since --skip-prereqs is true, all ensureBasicPrerequisites and ensureBuildPrerequisites
	// checks must be bypassed, making it succeed and reach the mock orchestrator.
	if err != nil {
		t.Fatalf("expected no error when --skip-prereqs is true, got: %v", err)
	}
}

func TestSubmitCmd_SkipPrereqsFalse_RunsChecks(t *testing.T) {
	setupSubmitTestEnv(t)

	oldStore := store
	defer func() { store = oldStore }()
	// Provide a completely empty/stale state.
	store = &MockPrereqStore{State: prereqState{}}

	// Force an error in checks to guarantee it fails if they run!
	oldADC := getADCSetupCommandFunc
	defer func() { getADCSetupCommandFunc = oldADC }()
	getADCSetupCommandFunc = func() string {
		return "echo force-failure"
	}

	oldFactory := gkeOrchestratorFactory
	defer func() { gkeOrchestratorFactory = oldFactory }()
	gkeOrchestratorFactory = func() orchestrator.JobOrchestrator {
		return &mockOrchestrator{}
	}

	// Never spawn the host's gcloud: the stub reports every local CLI as missing, so the checks fail
	// deterministically and the recorded call proves they ran.
	origExecute := shell.ExecuteCommandWithTimeout
	defer func() { shell.ExecuteCommandWithTimeout = origExecute }()
	var localCLICalls []string
	shell.ExecuteCommandWithTimeout = func(_ time.Duration, name string, args ...string) shell.CommandResult {
		localCLICalls = append(localCLICalls, name+" "+strings.Join(args, " "))
		return shell.CommandResult{ExitCode: 1, Stderr: "not installed in test"}
	}

	_, err := executeCommand(JobCmd,
		"submit",
		"--name", "test-skip-false",
		"--image", "busybox",
		"--command", "echo hello",
		"--compute-type", "n2-standard-4",
		"--cluster", "test-cluster",
		"--location", "test-location",
		"--project", "test-project",
		// --skip-prereqs is false by default
	)

	// --skip-prereqs is false and the store state is empty, so the prerequisite checks must run and fail.
	if err == nil {
		t.Fatalf("expected an error (prerequisite check failure) since --skip-prereqs is false/omitted, but got nil")
	}
	if !slices.Contains(localCLICalls, "gcloud version") {
		t.Fatalf("prerequisite checks did not run the gcloud SDK check; local CLI calls: %v", localCLICalls)
	}
}

// Build prerequisites (Artifact Registry API, Docker credentials) only apply when
// gcluster builds and pushes the image; a pre-built --image is pulled by the nodes.
func TestSubmitCmd_BuildPrerequisitesOnlyForCraneBuild(t *testing.T) {
	t.Setenv("USER", "tester")
	buildDir := t.TempDir()

	tests := []struct {
		name       string
		imageArgs  []string
		wantErr    bool
		wantARCall bool
	}{
		{
			name:      "pre-built image",
			imageArgs: []string{"--image", "us-south1-docker.pkg.dev/other-project/repo/app:tag"},
		},
		{
			name:       "Crane build",
			imageArgs:  []string{"--base-image", "python:3.9-slim", "--build-context", buildDir},
			wantErr:    true,
			wantARCall: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setupSubmitTestEnv(t)
			t.Setenv("GCLUSTER_IMAGE_REPO", "test-repo")
			executed := stubPrereqCommands(t)

			args := append([]string{
				"submit",
				"--name", "test-build-prereqs",
				"--command", "echo hello",
				"--compute-type", "n2-standard-4",
				"--cluster", "test-cluster",
				"--location", "us-west4-a",
				"--project", "test-project",
			}, tt.imageArgs...)
			out, err := executeCommand(JobCmd, args...)

			if (err != nil) != tt.wantErr {
				t.Fatalf("submit error = %v, wantErr %v\noutput:\n%s", err, tt.wantErr, out)
			}
			if got := strings.Contains(out, "Docker Credentials"); got != tt.wantErr {
				t.Errorf("output asks for Docker credentials = %v, want %v\noutput:\n%s", got, tt.wantErr, out)
			}
			if got := ranArtifactRegistryCheck(*executed); got != tt.wantARCall {
				t.Errorf("Artifact Registry API check ran = %v, want %v\nexecuted: %v", got, tt.wantARCall, *executed)
			}
			if tt.wantErr {
				if want := "gcloud auth configure-docker us-west4-docker.pkg.dev --quiet"; !strings.Contains(out, want) {
					t.Errorf("expected remediation %q, got:\n%s", want, out)
				}
				if strings.Contains(out, "gcr.io") {
					t.Errorf("remediation must not mention gcr.io:\n%s", out)
				}
			}
		})
	}
}

func TestValidateRestartOnExitCodes(t *testing.T) {
	tests := []struct {
		name      string
		codes     []int
		expectErr bool
	}{
		{
			name:      "nil slice",
			codes:     nil,
			expectErr: false,
		},
		{
			name:      "empty slice",
			codes:     []int{},
			expectErr: false,
		},
		{
			name:      "valid codes",
			codes:     []int{137, 143},
			expectErr: false,
		},
		{
			name:      "contains zero",
			codes:     []int{0},
			expectErr: true,
		},
		{
			name:      "contains negative",
			codes:     []int{-1},
			expectErr: true,
		},
		{
			name:      "boundary valid min 1 and max 255",
			codes:     []int{1, 255},
			expectErr: false,
		},
		{
			name:      "boundary invalid above 255 (256)",
			codes:     []int{256},
			expectErr: true,
		},
		{
			name:      "contains above 255",
			codes:     []int{300},
			expectErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateRestartOnExitCodes(tc.codes)
			if tc.expectErr && err == nil {
				t.Fatalf("expected error for codes %v, got nil", tc.codes)
			}
			if !tc.expectErr && err != nil {
				t.Fatalf("expected no error for codes %v, got: %v", tc.codes, err)
			}
		})
	}
}

func TestSubmitCmd_InvalidRestartOnExitCodes(t *testing.T) {
	setupSubmitTestEnv(t)
	t.Cleanup(func() {
		restartOnExitCodes = nil
	})
	oldStore := store
	defer func() { store = oldStore }()
	store = &MockPrereqStore{State: prereqState{LastCheckedTimestamp: time.Now()}}

	_, err := executeCommand(JobCmd,
		"submit",
		"--name", "test-invalid-exit-codes",
		"--image", "busybox",
		"--command", "echo hello",
		"--compute-type", "n2-standard-4",
		"--cluster", "test-cluster",
		"--location", "test-location",
		"--project", "test-project",
		"--skip-prereqs",
		"--restart-on-exit-codes", "0",
	)

	if err == nil {
		t.Fatalf("expected error for exit code 0, got nil")
	}
	if !strings.Contains(err.Error(), "invalid exit code 0") {
		t.Errorf("expected error to contain 'invalid exit code 0', got: %v", err)
	}
}

func TestSubmitCmd_PathwaysMaxSliceRestartsWithoutPathways_Fails(t *testing.T) {
	tests := []struct {
		name      string
		extraArgs []string
		wantErr   string
	}{
		{
			name:      "non-zero max-slice-restarts without --pathways",
			extraArgs: []string{"--pathways-max-slice-restarts", "5"},
			wantErr:   "pathways flags specified but --pathways flag is missing",
		},
		{
			name:      "zero max-slice-restarts without --pathways",
			extraArgs: []string{"--pathways-max-slice-restarts", "0"},
			wantErr:   "pathways flags specified but --pathways flag is missing",
		},
		{
			name:      "zero elastic-slices without --pathways",
			extraArgs: []string{"--pathways-elastic-slices", "0"},
			wantErr:   "pathways flags specified but --pathways flag is missing",
		},
		{
			name:      "negative max-slice-restarts with --pathways",
			extraArgs: []string{"--pathways", "--pathways-gcs-location", "gs://my-bucket", "--pathways-max-slice-restarts", "-1"},
			wantErr:   "--pathways-max-slice-restarts must be non-negative",
		},
		{
			name:      "negative elastic-slices with --pathways",
			extraArgs: []string{"--pathways", "--pathways-gcs-location", "gs://my-bucket", "--pathways-elastic-slices", "-1"},
			wantErr:   "--pathways-elastic-slices must be non-negative",
		},
		{
			name:      "max-slice-restarts above the int32 range with --pathways",
			extraArgs: []string{"--pathways", "--pathways-gcs-location", "gs://my-bucket", "--pathways-max-slice-restarts", "2147483648"},
			wantErr:   "--pathways-max-slice-restarts must be at most 2147483647",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			setupSubmitTestEnv(t)

			args := append([]string{
				"submit",
				"--name", "pathways-flag-val-test",
				"--image", "busybox",
				"--command", "echo hello",
				"--compute-type", "n2-standard-4",
				"--cluster", "test-cluster",
				"--location", "us-central1-a",
				"--project", "test-project",
			}, tc.extraArgs...)

			_, err := executeCommand(JobCmd, args...)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("expected error containing %q, got: %v", tc.wantErr, err)
			}
		})
	}
}

func TestSubmitCmd_PathwaysMaxSliceRestartsDefaults(t *testing.T) {
	tests := []struct {
		name                 string
		extraArgs            []string
		wantElasticSlices    int
		wantMaxSliceRestarts int
	}{
		{
			name:                 "defaults to 0 when elastic-slices is 0 (omitted)",
			extraArgs:            nil,
			wantElasticSlices:    0,
			wantMaxSliceRestarts: 0,
		},
		{
			name:                 "defaults to 4000 when elastic-slices > 0 and max-slice-restarts omitted",
			extraArgs:            []string{"--pathways-elastic-slices", "2"},
			wantElasticSlices:    2,
			wantMaxSliceRestarts: 4000,
		},
		{
			name:                 "honors explicit max-slice-restarts when elastic-slices > 0",
			extraArgs:            []string{"--pathways-elastic-slices", "2", "--pathways-max-slice-restarts", "10"},
			wantElasticSlices:    2,
			wantMaxSliceRestarts: 10,
		},
		{
			name:                 "honors explicit max-slice-restarts=0 when elastic-slices > 0",
			extraArgs:            []string{"--pathways-elastic-slices", "2", "--pathways-max-slice-restarts", "0"},
			wantElasticSlices:    2,
			wantMaxSliceRestarts: 0,
		},
		{
			name:                 "honors explicit max-slice-restarts when elastic-slices is 0",
			extraArgs:            []string{"--pathways-max-slice-restarts", "5"},
			wantElasticSlices:    0,
			wantMaxSliceRestarts: 5,
		},
		{
			name:                 "defaults to 4000 when pathways-headless is set and max-slice-restarts omitted",
			extraArgs:            []string{"--pathways-headless"},
			wantElasticSlices:    0,
			wantMaxSliceRestarts: 4000,
		},
		{
			name:                 "honors explicit max-slice-restarts=0 when pathways-headless is set",
			extraArgs:            []string{"--pathways-headless", "--pathways-max-slice-restarts", "0"},
			wantElasticSlices:    0,
			wantMaxSliceRestarts: 0,
		},
		{
			name:                 "defaults to 1000000 when pathways-deploy-sps is set and max-slice-restarts omitted",
			extraArgs:            []string{"--pathways-deploy-sps"},
			wantElasticSlices:    0,
			wantMaxSliceRestarts: 1000000,
		},
		{
			name:                 "honors explicit max-slice-restarts when pathways-deploy-sps is set",
			extraArgs:            []string{"--pathways-deploy-sps", "--pathways-max-slice-restarts", "500"},
			wantElasticSlices:    0,
			wantMaxSliceRestarts: 500,
		},
		{
			name:                 "accepts max-slice-restarts at the int32 limit",
			extraArgs:            []string{"--pathways-max-slice-restarts", "2147483647"},
			wantElasticSlices:    0,
			wantMaxSliceRestarts: 2147483647,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			setupSubmitTestEnv(t)

			mockOrc := &mockOrchestrator{}
			gkeOrchestratorFactory = func() orchestrator.JobOrchestrator {
				return mockOrc
			}

			args := []string{
				"submit",
				"--pathways",
				"--pathways-gcs-location", "gs://my-bucket",
				"--name", "pw-restarts-default",
				"--compute-type", "n2-standard-4",
				"--cluster", "test-cluster",
				"--location", "us-central1-a",
				"--project", "test-project",
			}
			if !slices.Contains(tc.extraArgs, "--pathways-deploy-sps") {
				// An SPS instance runs no workload, so it rejects --image and --command.
				args = append(args, "--image", "busybox", "--command", "echo hello")
			}
			args = append(args, tc.extraArgs...)

			_, err := executeCommand(JobCmd, args...)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if got := mockOrc.SubmittedJob.Pathways.ElasticSlices; got != tc.wantElasticSlices {
				t.Errorf("ElasticSlices = %d, want %d", got, tc.wantElasticSlices)
			}
			if got := mockOrc.SubmittedJob.Pathways.MaxSliceRestarts; got != tc.wantMaxSliceRestarts {
				t.Errorf("MaxSliceRestarts = %d, want %d", got, tc.wantMaxSliceRestarts)
			}
		})
	}
}

func TestSubmitCmd_RestartsBounds(t *testing.T) {
	t.Run("rejects out-of-range --restarts before image checks", func(t *testing.T) {
		cases := []struct {
			name    string
			val     string
			wantErr string
		}{
			{name: "negative", val: "-1", wantErr: "--restarts must be non-negative"},
		}
		if math.MaxInt > math.MaxInt32 {
			cases = append(cases, struct {
				name    string
				val     string
				wantErr string
			}{name: "above int32 max", val: "2147483648", wantErr: "--restarts must be at most 2147483647"})
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				setupSubmitTestEnv(t)
				t.Setenv("GCLUSTER_IMAGE_REPO", "")
				oldLookup := lookupArtifactRegistryRepos
				t.Cleanup(func() { lookupArtifactRegistryRepos = oldLookup })
				lookupArtifactRegistryRepos = func(context.Context, string, string) ([]string, bool) {
					t.Errorf("lookupArtifactRegistryRepos must not run on invalid --restarts")
					return nil, false
				}
				_, err := executeCommand(JobCmd,
					"submit",
					"--name", "bad-restarts",
					"--base-image", "python:3.12-slim",
					"--build-context", t.TempDir(),
					"--command", "echo hello",
					"--compute-type", "n2d-standard-64",
					"--restarts", tc.val,
					"--skip-prereqs",
					"--cluster", "test-cluster",
					"--location", "us-central1-a",
					"--project", "test-project",
				)
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("got err = %v, want substring %q", err, tc.wantErr)
				}
			})
		}
	})

	t.Run("accepts --restarts at 0 and int32 max", func(t *testing.T) {
		for _, tc := range []struct {
			val  string
			want int
		}{
			{val: "0", want: 0},
			{val: "2147483647", want: 2147483647},
		} {
			t.Run(tc.val, func(t *testing.T) {
				setupSubmitTestEnv(t)
				mockOrc := &mockOrchestrator{}
				gkeOrchestratorFactory = func() orchestrator.JobOrchestrator { return mockOrc }
				_, err := executeCommand(JobCmd,
					"submit",
					"--name", "ok-restarts",
					"--image", "us-docker.pkg.dev/p/r/img:v1",
					"--command", "echo hello",
					"--compute-type", "n2d-standard-64",
					"--restarts", tc.val,
					"--skip-prereqs",
					"--cluster", "test-cluster",
					"--location", "us-central1-a",
					"--project", "test-project",
				)
				if err != nil {
					t.Fatalf("--restarts %s failed unexpectedly: %v", tc.val, err)
				}
				if got := mockOrc.SubmittedJob.WorkloadName; got != "ok-restarts" {
					t.Errorf("SubmittedJob.WorkloadName = %q, want %q", got, "ok-restarts")
				}
				if got := mockOrc.SubmittedJob.MaxRestarts; got != tc.want {
					t.Errorf("SubmittedJob.MaxRestarts = %d, want %d", got, tc.want)
				}
			})
		}
	})
}

func TestSubmitCmd_LocalValidationRunsBeforeImageLookup(t *testing.T) {
	setupSubmitTestEnv(t)
	t.Setenv("GCLUSTER_IMAGE_REPO", "")
	arCalled := false
	oldLookup := lookupArtifactRegistryRepos
	t.Cleanup(func() { lookupArtifactRegistryRepos = oldLookup })
	lookupArtifactRegistryRepos = func(context.Context, string, string) ([]string, bool) {
		arCalled = true
		return nil, false
	}

	_, err := executeCommand(JobCmd,
		"submit",
		"--name", "bad-env-before-ar",
		"--base-image", "python:3.12-slim",
		"--build-context", t.TempDir(),
		"--command", "echo hello",
		"--compute-type", "n2d-standard-64",
		"--env", "123BAD=val",
		"--skip-prereqs",
		"--cluster", "test-cluster",
		"--location", "us-central1-a",
		"--project", "test-project",
	)
	if err == nil || !strings.Contains(err.Error(), "invalid environment variable name") {
		t.Fatalf("got err = %v, want invalid environment variable name error", err)
	}
	if arCalled {
		t.Errorf("lookupArtifactRegistryRepos was called despite invalid local --env flag")
	}
}

func TestValidateNonNegativeInt32(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		flag    string
		in      int
		wantErr string
	}{
		{name: "zero allowed", flag: "--restarts", in: 0},
		{name: "positive allowed", flag: "--restarts", in: 5},
		{name: "int32 max allowed", flag: "--restarts", in: math.MaxInt32},
		{name: "negative rejected", flag: "--restarts", in: -1, wantErr: "--restarts must be non-negative (got -1)"},
		{name: "custom flag name formatted", flag: "--pathways-max-slice-restarts", in: -1, wantErr: "--pathways-max-slice-restarts must be non-negative (got -1)"},
	}
	if math.MaxInt > math.MaxInt32 {
		aboveInt32 := int64(math.MaxInt32) + 1
		cases = append(cases,
			struct {
				name    string
				flag    string
				in      int
				wantErr string
			}{name: "above int32 max rejected", flag: "--restarts", in: int(aboveInt32), wantErr: "--restarts must be at most 2147483647 (got 2147483648)"},
			struct {
				name    string
				flag    string
				in      int
				wantErr string
			}{name: "custom flag name above int32 max", flag: "--pathways-max-slice-restarts", in: int(aboveInt32), wantErr: "--pathways-max-slice-restarts must be at most 2147483647 (got 2147483648)"},
		)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := validateNonNegativeInt32(tc.flag, tc.in)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("validateNonNegativeInt32(%q, %d) err = %v, want substring %q", tc.flag, tc.in, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("validateNonNegativeInt32(%q, %d) unexpected err: %v", tc.flag, tc.in, err)
			}
		})
	}
}

func TestSubmitCmd_DeployPathwaysSPS(t *testing.T) {
	t.Run("deploys SPS without image or command and applies SPS defaults", func(t *testing.T) {
		setupSubmitTestEnv(t)
		mockOrc := &mockOrchestrator{}
		gkeOrchestratorFactory = func() orchestrator.JobOrchestrator {
			return mockOrc
		}

		_, err := executeCommand(JobCmd,
			"submit",
			"--pathways",
			"--pathways-deploy-sps",
			"--name", "sps-v5p",
			"--cluster", "test-cluster",
			"--location", "us-central1-a",
			"--project", "test-project",
			"--pathways-gcs-location", "gs://my-bucket/sps",
			"--compute-type", "v5p-8",
			"--num-slices", "4",
		)
		if err != nil {
			t.Fatalf("command failed with error: %v", err)
		}

		got := mockOrc.SubmittedJob
		if !got.Pathways.DeploySPS {
			t.Errorf("DeploySPS = false, want true")
		}
		if got.MaxRestarts != 30 {
			t.Errorf("MaxRestarts = %d, want 30", got.MaxRestarts)
		}
		if got.Pathways.MaxSliceRestarts != 1000000 {
			t.Errorf("MaxSliceRestarts = %d, want 1000000", got.Pathways.MaxSliceRestarts)
		}
	})

	t.Run("honors explicit restarts when pathways-deploy-sps is set", func(t *testing.T) {
		setupSubmitTestEnv(t)
		mockOrc := &mockOrchestrator{}
		gkeOrchestratorFactory = func() orchestrator.JobOrchestrator {
			return mockOrc
		}

		_, err := executeCommand(JobCmd,
			"submit",
			"--pathways",
			"--pathways-deploy-sps",
			"--restarts", "5",
			"--name", "sps-v5p",
			"--cluster", "test-cluster",
			"--location", "us-central1-a",
			"--project", "test-project",
			"--pathways-gcs-location", "gs://my-bucket/sps",
			"--compute-type", "v5p-8",
		)
		if err != nil {
			t.Fatalf("command failed with error: %v", err)
		}
		if got := mockOrc.SubmittedJob.MaxRestarts; got != 5 {
			t.Errorf("MaxRestarts = %d, want 5", got)
		}
	})

	t.Run("rejects pathways-deploy-sps without pathways flag", func(t *testing.T) {
		for _, flagVal := range []string{"--pathways-deploy-sps", "--pathways-deploy-sps=false"} {
			setupSubmitTestEnv(t)
			_, err := executeCommand(JobCmd,
				"submit",
				flagVal,
				"--name", "sps-v5p",
				"--image", "busybox",
				"--command", "echo hello",
				"--cluster", "test-cluster",
				"--location", "us-central1-a",
				"--project", "test-project",
				"--compute-type", "v5p-8",
			)
			if err == nil || !strings.Contains(err.Error(), "pathways flags specified but --pathways flag is missing") {
				t.Errorf("for %s, got err = %v, want missing --pathways error", flagVal, err)
			}
		}
	})

	t.Run("rejects pathways-deploy-sps with pathways-headless", func(t *testing.T) {
		setupSubmitTestEnv(t)
		_, err := executeCommand(JobCmd,
			"submit",
			"--pathways",
			"--pathways-deploy-sps",
			"--pathways-headless",
			"--name", "sps-v5p",
			"--cluster", "test-cluster",
			"--location", "us-central1-a",
			"--project", "test-project",
			"--pathways-gcs-location", "gs://my-bucket/sps",
			"--compute-type", "v5p-8",
		)
		if err == nil || !strings.Contains(err.Error(), "--pathways-deploy-sps and --pathways-headless cannot be used together") {
			t.Errorf("got err = %v, want mutual exclusion error", err)
		}
	})
}

func TestSubmitCmd_DeployPathwaysSPSRejectsWorkloadFlags(t *testing.T) {
	for _, workloadArgs := range [][]string{
		{"--image", "us-docker.pkg.dev/my-project/my-repo/my-image:tag"},
		{"--base-image", "python:3.11-slim"},
		{"--build-context", "."},
		{"--command", "python3 train.py"},
	} {
		t.Run("rejects pathways-deploy-sps with "+workloadArgs[0], func(t *testing.T) {
			setupSubmitTestEnv(t)
			args := append([]string{
				"submit",
				"--pathways",
				"--pathways-deploy-sps",
				"--name", "sps-v5p",
				"--cluster", "test-cluster",
				"--location", "us-central1-a",
				"--project", "test-project",
				"--pathways-gcs-location", "gs://my-bucket/sps",
				"--compute-type", "v5p-8",
			}, workloadArgs...)
			_, err := executeCommand(JobCmd, args...)
			if err == nil || !strings.Contains(err.Error(), "--pathways-deploy-sps does not run a workload") {
				t.Errorf("got err = %v, want workload flags error", err)
			}
		})
	}
}

func TestSubmitCmd_ImagePullSecretFlagPresence(t *testing.T) {
	oldStore := store
	defer func() { store = oldStore }()
	store = &MockPrereqStore{State: prereqState{
		LastCheckedTimestamp: time.Now(), LastCheckedProjectID: "test-project", GCloudSDKInstalled: true,
		GCloudAuthenticated: true, ADCConfigured: true, KubectlInstalled: true, GKEGCloudAuthPluginInstalled: true,
	}}
	cases := []struct {
		name          string
		flagArgs      []string
		wantSecrets   string
		wantSpecified bool
	}{
		{name: "omitted: discover", wantSpecified: false},
		// The shell passes --image-pull-secret="" as --image-pull-secret=.
		{name: `--image-pull-secret=""`, flagArgs: []string{"--image-pull-secret="}, wantSpecified: true},
		{name: `--image-pull-secret ""`, flagArgs: []string{"--image-pull-secret", ""}, wantSpecified: true},
		{name: "names: use as is", flagArgs: []string{"--image-pull-secret", "a,b"}, wantSecrets: "a,b", wantSpecified: true},
	}
	for _, tc := range cases {
		setupSubmitTestEnv(t)
		mock := &mockOrchestrator{}
		gkeOrchestratorFactory = func() orchestrator.JobOrchestrator { return mock }
		args := append([]string{"submit", "--name", "pull-secret-flag", "--image", "busybox", "--command", "echo hi",
			"--cluster", "test-cluster", "--location", "us-central1-a", "--project", "test-project", "--compute-type", "n2-standard-4"}, tc.flagArgs...)
		if _, err := executeCommand(JobCmd, args...); err != nil {
			t.Fatalf("%s: submit failed: %v", tc.name, err)
		}
		if got := mock.SubmittedJob; got.ImagePullSecrets != tc.wantSecrets || got.ImagePullSecretsSpecified != tc.wantSpecified {
			t.Errorf("%s: got (%q, specified=%v), want (%q, specified=%v)", tc.name, got.ImagePullSecrets, got.ImagePullSecretsSpecified, tc.wantSecrets, tc.wantSpecified)
		}
	}
}

func TestSubmitCmd_MLDiagnosticsValidation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		extraArgs []string
		wantErr   string
	}{
		{
			name:      "image without enable-ml-diagnostics",
			extraArgs: []string{"--ml-diagnostics-image", "registry.local/col:v1"},
			wantErr:   "--enable-ml-diagnostics",
		},
		{
			name:      "explicit empty image without enable-ml-diagnostics",
			extraArgs: []string{"--ml-diagnostics-image="},
			wantErr:   "--enable-ml-diagnostics",
		},
		{
			name:      "port without enable-ml-diagnostics",
			extraArgs: []string{"--ml-diagnostics-telemetry-port", "8889"},
			wantErr:   "--enable-ml-diagnostics",
		},
		{
			name:      "port zero",
			extraArgs: []string{"--enable-ml-diagnostics", "--ml-diagnostics-telemetry-port", "0"},
			wantErr:   "must be between 1 and 65535",
		},
		{
			name:      "port above 65535",
			extraArgs: []string{"--enable-ml-diagnostics", "--ml-diagnostics-telemetry-port", "70000"},
			wantErr:   "must be between 1 and 65535",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupSubmitTestEnv(t)
			args := append([]string{
				"submit",
				"--name", "mldiag-val",
				"--image", "busybox",
				"--command", "echo hi",
				"--compute-type", "v6e-4",
				"--cluster", "test-cluster",
				"--location", "us-central1-a",
				"--project", "test-project",
				"--skip-prereqs",
			}, tc.extraArgs...)
			_, err := executeCommand(JobCmd, args...)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("got err = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func runSubmitForTest(t *testing.T, extraArgs ...string) orchestrator.JobDefinition {
	t.Helper()
	return runSubmitWithTelemetryEnvForTest(t, "", extraArgs...)
}

func runSubmitWithTelemetryEnvForTest(t *testing.T, telemetryEnv string, extraArgs ...string) orchestrator.JobDefinition {
	t.Helper()
	setupSubmitTestEnv(t)
	if telemetryEnv != "" {
		t.Setenv("GCLUSTER_TELEMETRY_IMAGE", telemetryEnv)
	}
	mockOrc := &mockOrchestrator{}
	gkeOrchestratorFactory = func() orchestrator.JobOrchestrator { return mockOrc }
	args := append([]string{
		"submit",
		"--name", "mldiag-job",
		"--image", "busybox",
		"--command", "echo hi",
		"--compute-type", "v6e-4",
		"--cluster", "test-cluster",
		"--location", "us-central1-a",
		"--project", "test-project",
		"--skip-prereqs",
	}, extraArgs...)
	if _, err := executeCommand(JobCmd, args...); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	return mockOrc.SubmittedJob
}

func TestSubmitCmd_MLDiagnosticsWiring(t *testing.T) {
	disabled := runSubmitWithTelemetryEnvForTest(t, "registry.local/env-col:v1")
	if disabled.MLDiagnosticsEnabled || disabled.MLDiagnosticsImage != "" || disabled.MLDiagnosticsTelemetryPort != 0 || disabled.TerminationGracePeriodSeconds != 30 {
		t.Errorf("unexpected JobDefinition when disabled: %+v", disabled)
	}

	// The env var is resolved by the orchestrator, so the CLI leaves MLDiagnosticsImage empty; the port is
	// forwarded only when explicitly passed and --grace-period is forwarded verbatim (0s stays 0).
	envFallback := runSubmitWithTelemetryEnvForTest(t, "registry.local/env-col:v1", "--enable-ml-diagnostics", "--ml-diagnostics-telemetry-port", "9095", "--grace-period", "0s")
	if !envFallback.MLDiagnosticsEnabled || envFallback.MLDiagnosticsImage != "" || envFallback.MLDiagnosticsTelemetryPort != 9095 || envFallback.TerminationGracePeriodSeconds != 0 {
		t.Errorf("got (%v, %q, %d, grace=%d), want (true, \"\", 9095, grace=0)", envFallback.MLDiagnosticsEnabled, envFallback.MLDiagnosticsImage, envFallback.MLDiagnosticsTelemetryPort, envFallback.TerminationGracePeriodSeconds)
	}

	explicit := runSubmitForTest(t, "--enable-ml-diagnostics", "--ml-diagnostics-image", "registry.local/flag-col:v2", "--ml-diagnostics-telemetry-port", "9096")
	if explicit.MLDiagnosticsImage != "registry.local/flag-col:v2" || explicit.MLDiagnosticsTelemetryPort != 9096 {
		t.Errorf("got (%q, %d), want (registry.local/flag-col:v2, 9096)", explicit.MLDiagnosticsImage, explicit.MLDiagnosticsTelemetryPort)
	}
	defaultPort := runSubmitForTest(t, "--enable-ml-diagnostics", "--ml-diagnostics-image", "registry.local/flag-col:v2")
	if defaultPort.MLDiagnosticsTelemetryPort != 0 {
		t.Errorf("port must stay 0 (orchestrator default) when --ml-diagnostics-telemetry-port is omitted, got %d", defaultPort.MLDiagnosticsTelemetryPort)
	}
}

// TestSubmitCmd_MLDiagnosticsImageSpecified pins the explicit-empty opt-out of GCLUSTER_TELEMETRY_IMAGE
// (--ml-diagnostics-image="", which the shell passes as --ml-diagnostics-image=) and the Specified wiring.
func TestSubmitCmd_MLDiagnosticsImageSpecified(t *testing.T) {
	for _, tc := range []struct {
		name          string
		args          []string
		wantImage     string
		wantSpecified bool
	}{
		{name: "omitted", wantSpecified: false},
		{name: "named", args: []string{"--ml-diagnostics-image", "registry.local/flag-col:v2"}, wantImage: "registry.local/flag-col:v2", wantSpecified: true},
		{name: "explicit empty", args: []string{"--ml-diagnostics-image="}, wantSpecified: true},
		{name: "explicit blank", args: []string{"--ml-diagnostics-image", "   "}, wantSpecified: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := runSubmitWithTelemetryEnvForTest(t, "registry.local/env-col:v1", append([]string{"--enable-ml-diagnostics"}, tc.args...)...)
			if got.MLDiagnosticsImage != tc.wantImage || got.MLDiagnosticsImageSpecified != tc.wantSpecified {
				t.Errorf("got (%q, specified=%v), want (%q, specified=%v)", got.MLDiagnosticsImage, got.MLDiagnosticsImageSpecified, tc.wantImage, tc.wantSpecified)
			}
		})
	}
}

func TestSubmitCmd_FlagResetHygieneAcrossRuns(t *testing.T) {
	first := runSubmitForTest(t, "--node-constraint", "pool=a", "--mount", "pvc-1;/mnt/a", "--restart-on-exit-codes", "42", "--gke-namespace", "ns-1", "--grace-period", "45s")
	if first.NodeConstraint["pool"] != "a" || len(first.RawMounts) != 1 || len(first.RestartOnExitCodes) != 1 || first.GKENamespace != "ns-1" {
		t.Fatalf("unexpected first run JobDefinition: %+v", first)
	}
	if first.TerminationGracePeriodSeconds != 45 {
		t.Fatalf("expected explicit 45s grace period on first run: %+v", first)
	}
	assertCleanSecondSubmitRun(t, runSubmitForTest(t, "--node-constraint", "zone=us-central1-a"))
}

func assertCleanSecondSubmitRun(t *testing.T, second orchestrator.JobDefinition) {
	t.Helper()
	if len(second.NodeConstraint) != 1 || second.NodeConstraint["zone"] != "us-central1-a" {
		t.Fatalf("NodeConstraint leaked into second run: %+v", second.NodeConstraint)
	}
	if len(second.RawMounts) != 0 || len(second.RestartOnExitCodes) != 0 || second.GKENamespace != "" {
		t.Fatalf("slice/string flags leaked into second run: %+v", second)
	}
	if second.TerminationGracePeriodSeconds != 30 {
		t.Fatalf("--grace-period default did not reset on second run: %+v", second)
	}
}

func TestSubmitCmd_RunSPSWorkload(t *testing.T) {
	t.Run("terminal mode succeeds without compute-type, gcs-location, or image", func(t *testing.T) {
		setupSubmitTestEnv(t)
		mockOrc := &mockOrchestrator{}
		gkeOrchestratorFactory = func() orchestrator.JobOrchestrator {
			return mockOrc
		}

		_, err := executeCommand(JobCmd,
			"submit",
			"--pathways",
			"--pathways-run-sps-workload", "sps-v5p",
			"--name", "sps-client-local",
			"--command", "python3 train.py",
			"--cluster", "test-cluster",
			"--location", "us-central1-a",
			"--project", "test-project",
		)
		if err != nil {
			t.Fatalf("command failed with error: %v", err)
		}
		if got := mockOrc.SubmittedJob.Pathways.RunSPSWorkload; got != "sps-v5p" {
			t.Errorf("RunSPSWorkload = %q, want %q", got, "sps-v5p")
		}
		if got := mockOrc.SubmittedJob.ImageName; got != "" {
			t.Errorf("ImageName = %q, want empty", got)
		}
		if got := mockOrc.SubmittedJob.MaxRestarts; got != 0 {
			t.Errorf("MaxRestarts = %d, want 0", got)
		}
	})

	t.Run("whitespace-only run-sps-workload fails fast even with compute-type", func(t *testing.T) {
		for _, extra := range [][]string{nil, {"--compute-type", "v6e-8"}} {
			setupSubmitTestEnv(t)
			args := append([]string{
				"submit",
				"--pathways",
				"--pathways-run-sps-workload", "   ",
				"--name", "sps-blank",
				"--command", "python3 train.py",
				"--cluster", "test-cluster",
				"--location", "us-central1-a",
				"--project", "test-project",
			}, extra...)
			_, err := executeCommand(JobCmd, args...)
			if err == nil || !strings.Contains(err.Error(), "--pathways-run-sps-workload cannot be empty") {
				t.Fatalf("whitespace run-sps-workload (extra=%v) err = %v, want empty flag error", extra, err)
			}
		}
	})

	t.Run("in-cluster mode succeeds with image and without compute-type or gcs-location", func(t *testing.T) {
		setupSubmitTestEnv(t)
		mockOrc := &mockOrchestrator{}
		gkeOrchestratorFactory = func() orchestrator.JobOrchestrator {
			return mockOrc
		}

		_, err := executeCommand(JobCmd,
			"submit",
			"--pathways",
			"--pathways-run-sps-workload", "sps-v5p-pathways-head-0-0.sps-v5p:29001",
			"--name", "sps-client-cluster",
			"--image", "us-docker.pkg.dev/my-project/my-repo/my-image:tag",
			"--command", "python3 train.py",
			"--cluster", "test-cluster",
			"--location", "us-central1-a",
			"--project", "test-project",
		)
		if err != nil {
			t.Fatalf("command failed with error: %v", err)
		}
		if got := mockOrc.SubmittedJob.Pathways.RunSPSWorkload; got != "sps-v5p-pathways-head-0-0.sps-v5p:29001" {
			t.Errorf("RunSPSWorkload = %q, want endpoint", got)
		}
		if got := mockOrc.SubmittedJob.ImageName; got != "us-docker.pkg.dev/my-project/my-repo/my-image:tag" {
			t.Errorf("ImageName = %q, want image", got)
		}
	})
}

func TestSubmitCmd_RunSPSWorkload_Validation(t *testing.T) {
	t.Run("rejects pathways-run-sps-workload without pathways flag", func(t *testing.T) {
		setupSubmitTestEnv(t)
		_, err := executeCommand(JobCmd,
			"submit",
			"--pathways-run-sps-workload", "sps-v5p",
			"--name", "sps-client",
			"--command", "python3 train.py",
			"--cluster", "test-cluster",
			"--location", "us-central1-a",
			"--project", "test-project",
		)
		if err == nil || !strings.Contains(err.Error(), "pathways flags specified but --pathways flag is missing") {
			t.Errorf("got err = %v, want missing --pathways error", err)
		}
	})

	t.Run("rejects pathways-run-sps-workload with pathways-deploy-sps or pathways-headless", func(t *testing.T) {
		for _, conflictFlag := range []string{"--pathways-deploy-sps", "--pathways-headless"} {
			setupSubmitTestEnv(t)
			_, err := executeCommand(JobCmd,
				"submit",
				"--pathways",
				"--pathways-run-sps-workload", "sps-v5p",
				conflictFlag,
				"--name", "sps-client",
				"--command", "python3 train.py",
				"--cluster", "test-cluster",
				"--location", "us-central1-a",
				"--project", "test-project",
			)
			if err == nil || !strings.Contains(err.Error(), "--pathways-run-sps-workload cannot be used with --pathways-deploy-sps or --pathways-headless") {
				t.Errorf("for %s, got err = %v, want mutual exclusion error", conflictFlag, err)
			}
		}
	})

	t.Run("rejects pathways-run-sps-workload without command", func(t *testing.T) {
		setupSubmitTestEnv(t)
		_, err := executeCommand(JobCmd,
			"submit",
			"--pathways",
			"--pathways-run-sps-workload", "sps-v5p",
			"--name", "sps-client",
			"--cluster", "test-cluster",
			"--location", "us-central1-a",
			"--project", "test-project",
		)
		if err == nil || !strings.Contains(err.Error(), `required flag "command" not set`) {
			t.Errorf("got err = %v, want required flag \"command\" not set error", err)
		}
	})

	t.Run("rejects mount in terminal mode without image", func(t *testing.T) {
		setupSubmitTestEnv(t)
		t.Cleanup(func() { volumeStr = nil })
		_, err := executeCommand(JobCmd,
			"submit",
			"--pathways",
			"--pathways-run-sps-workload", "sps-v5p",
			"--name", "sps-client",
			"--command", "python3 train.py",
			"--mount", "gs://my-bucket;/mnt/data",
			"--cluster", "test-cluster",
			"--location", "us-central1-a",
			"--project", "test-project",
		)
		if err == nil || !strings.Contains(err.Error(), "--mount requires --image or --base-image when used with --pathways-run-sps-workload") {
			t.Errorf("got err = %v, want --mount requires --image error", err)
		}
	})

	t.Run("rejects compute-type and server flags with pathways-run-sps-workload", func(t *testing.T) {
		setupSubmitTestEnv(t)
		_, err := executeCommand(JobCmd,
			"submit",
			"--pathways",
			"--pathways-run-sps-workload", "sps-v5p",
			"--compute-type", "ct6e-standard-4t",
			"--name", "sps-client",
			"--command", "python3 train.py",
			"--cluster", "test-cluster",
			"--location", "us-central1-a",
			"--project", "test-project",
		)
		if err == nil || !strings.Contains(err.Error(), "--pathways-run-sps-workload connects to an existing SPS instance and cannot be used with --compute-type") {
			t.Errorf("got err = %v, want unsupported --compute-type error", err)
		}
	})
}

func TestSubmitCmd_RunSPSWorkload_RejectsCPUMemory(t *testing.T) {
	for _, tc := range []struct {
		flagName string
		flagVal  string
	}{
		{flagName: "cpu", flagVal: "4"},
		{flagName: "memory", flagVal: "16Gi"},
	} {
		t.Run("rejects --"+tc.flagName, func(t *testing.T) {
			setupSubmitTestEnv(t)
			_, err := executeCommand(JobCmd,
				"submit",
				"--pathways",
				"--pathways-run-sps-workload", "sps-v5p",
				"--"+tc.flagName, tc.flagVal,
				"--name", "sps-client",
				"--command", "python3 train.py",
				"--cluster", "test-cluster",
				"--location", "us-central1-a",
				"--project", "test-project",
			)
			want := "--pathways-run-sps-workload connects to an existing SPS instance and cannot be used with --" + tc.flagName
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("got err = %v, want containing %q", err, want)
			}
		})
	}
}

func TestValidateBuildContext_OCIRegistries(t *testing.T) {
	t.Run("private local base-image succeeds with empty GCLUSTER_IMAGE_REPO and empty USER", func(t *testing.T) {
		setupSubmitTestEnv(t)
		t.Setenv("DOCKER_CONFIG", t.TempDir())
		t.Setenv("GCLUSTER_INSECURE_REGISTRY", "")
		t.Setenv("GCLUSTER_IMAGE_REPO", "")
		t.Setenv("USER", "")
		t.Setenv("USERNAME", "")

		ctxDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(ctxDir, "train.py"), []byte("print(1)\n"), 0644); err != nil {
			t.Fatal(err)
		}

		mockOrc := &mockOrchestrator{}
		gkeOrchestratorFactory = func() orchestrator.JobOrchestrator { return mockOrc }

		_, err := executeCommand(JobCmd,
			"submit",
			"--skip-prereqs",
			"--cluster", "test-cluster",
			"--location", "us-central1-a",
			"--project", "test-project",
			"--name", "private-oci-build",
			"--base-image", "10.128.0.68:5000/jax:v5p",
			"--build-context", ctxDir,
			"--command", "python3 train.py",
			"--compute-type", "v5p-8",
		)
		if err != nil {
			t.Fatalf("expected private/local --base-image + --build-context to pass validation without GCLUSTER_IMAGE_REPO or USER, got: %v", err)
		}
		if mockOrc.SubmittedJob.WorkloadName != "private-oci-build" || mockOrc.SubmittedJob.BaseImage != "10.128.0.68:5000/jax:v5p" {
			t.Errorf("unexpected SubmittedJob: %+v", mockOrc.SubmittedJob)
		}
	})

	t.Run("explicit non-GAR GCLUSTER_IMAGE_REPO succeeds without USER env", func(t *testing.T) {
		setupSubmitTestEnv(t)
		t.Setenv("GCLUSTER_INSECURE_REGISTRY", "")
		t.Setenv("GCLUSTER_IMAGE_REPO", "harbor.example.com/ml-team")
		t.Setenv("USER", "")
		t.Setenv("USERNAME", "")
		buildContext = t.TempDir()
		baseImage = "python:3.11-slim"

		if err := validateBuildContext(context.Background(), "", ""); err != nil {
			t.Fatalf("expected explicit non-GAR GCLUSTER_IMAGE_REPO without USER to pass, got: %v", err)
		}
	})

	t.Run("public and cloud base-images without project/location or GCLUSTER_IMAGE_REPO give OCI guidance", func(t *testing.T) {
		for _, pubBase := range []string{
			"python:3.11-slim",
			"cgr.dev/chainguard/python:latest",
			"registry.access.redhat.com/ubi9/python-311:latest",
			"mycorp.azurecr.io/ml/base:v1",
			"123456789012.dkr.ecr.us-east-1.amazonaws.com/ml/base:v1",
		} {
			setupSubmitTestEnv(t)
			t.Setenv("GCLUSTER_INSECURE_REGISTRY", "")
			t.Setenv("GCLUSTER_IMAGE_REPO", "")
			buildContext = t.TempDir()
			baseImage = pubBase

			err := validateBuildContext(context.Background(), "", "")
			if err == nil || !strings.Contains(err.Error(), "<registry-host>/<repository>") {
				t.Fatalf("baseImage=%q: expected OCI GCLUSTER_IMAGE_REPO=<registry-host>/<repository> guidance, got: %v", pubBase, err)
			}
		}
	})

	t.Run("malformed GCLUSTER_IMAGE_REPO fails immediately in validateBuildContext", func(t *testing.T) {
		for _, badRepo := range []string{
			"harbor.local/ml-team:latest",
			"harbor.local/invalid!!repo",
			"harbor.local/a//b",
			"harbor.local/a/../b",
		} {
			setupSubmitTestEnv(t)
			t.Setenv("GCLUSTER_INSECURE_REGISTRY", "")
			t.Setenv("GCLUSTER_IMAGE_REPO", badRepo)
			buildContext = t.TempDir()
			baseImage = "python:3.11-slim"

			if err := validateBuildContext(context.Background(), "", ""); err == nil {
				t.Fatalf("expected malformed GCLUSTER_IMAGE_REPO=%q to fail in validateBuildContext", badRepo)
			}
		}
	})
}

func TestSubmitCmd_EmptyComputeTypeRejectedAndNumNodesSpecifiedPropagated(t *testing.T) {
	kcPath := filepath.Join(t.TempDir(), "kubeconfig")
	kcYAML := "apiVersion: v1\nkind: Config\ncurrent-context: k8s-ctx\nclusters:\n- name: c\n  cluster:\n    server: https://127.0.0.1:6443\ncontexts:\n- name: k8s-ctx\n  context:\n    cluster: c\n    namespace: default\n"
	if err := os.WriteFile(kcPath, []byte(kcYAML), 0600); err != nil {
		t.Fatal(err)
	}
	for _, rawVal := range []string{"", "   "} {
		for _, orchType := range []orchestrator.Type{orchestrator.TypeK8s, orchestrator.TypeGKE} {
			setupSubmitTestEnv(t)
			t.Setenv("KUBECONFIG", kcPath)
			t.Setenv("GCLUSTER_ORCHESTRATOR", string(orchType))
			args := []string{
				"submit",
				"--name", "empty-ct-job",
				"--image", "busybox",
				"--command", "echo hi",
				"--compute-type=" + rawVal,
			}
			if orchType == orchestrator.TypeGKE {
				args = append(args, "--cluster", "test-cluster", "--location", "us-central1-a", "--project", "test-project")
			}
			_, err := executeCommand(JobCmd, args...)
			if err == nil || !strings.Contains(err.Error(), `flag "compute-type" cannot be empty`) {
				t.Fatalf("orch=%s compute-type=%q err = %v, want empty compute-type error", orchType, rawVal, err)
			}
		}
	}

	setupSubmitTestEnv(t)
	t.Setenv("KUBECONFIG", kcPath)
	t.Setenv("GCLUSTER_ORCHESTRATOR", "gke")
	mockOrc := &mockOrchestrator{}
	oldFactory := gkeOrchestratorFactory
	gkeOrchestratorFactory = func() orchestrator.JobOrchestrator { return mockOrc }
	t.Cleanup(func() { gkeOrchestratorFactory = oldFactory })
	if _, err := executeCommand(JobCmd,
		"submit",
		"--name", "num-nodes-flag-job",
		"--cluster", "test-cluster",
		"--location", "us-central1-a",
		"--project", "test-project",
		"--compute-type", "n2-standard-4",
		"--image", "busybox",
		"--command", "echo hi",
		"--num-nodes", "2",
	); err != nil {
		t.Fatalf("submit with --num-nodes failed: %v", err)
	}
	if !mockOrc.SubmittedJob.NumNodesSpecified || mockOrc.SubmittedJob.NodesPerSlice != 2 {
		t.Errorf("captured NumNodesSpecified=%v NodesPerSlice=%d, want (true, 2)", mockOrc.SubmittedJob.NumNodesSpecified, mockOrc.SubmittedJob.NodesPerSlice)
	}
}

func TestSubmitCmd_CPUMemoryFlags_TypeK8sOptionalComputeType(t *testing.T) {
	kcPath := filepath.Join(t.TempDir(), "kubeconfig")
	kcYAML := "apiVersion: v1\nkind: Config\ncurrent-context: k8s-ctx\nclusters:\n- name: c\n  cluster:\n    server: https://127.0.0.1:6443\ncontexts:\n- name: k8s-ctx\n  context:\n    cluster: c\n    namespace: default\n"
	if err := os.WriteFile(kcPath, []byte(kcYAML), 0600); err != nil {
		t.Fatal(err)
	}
	setupSubmitTestEnv(t)
	t.Setenv("KUBECONFIG", kcPath)
	t.Setenv("GCLUSTER_ORCHESTRATOR", "k8s")
	mock := &mockOrchestrator{}
	gkeOrchestratorFactory = func() orchestrator.JobOrchestrator { return mock }

	_, err := executeCommand(JobCmd, "submit",
		"--name", "k8s-cpu-frac",
		"--image", "busybox",
		"--command", "echo hi",
		"--cpu", "4",
		"--memory", "8Gi",
		"--skip-prereqs",
	)
	if err != nil {
		t.Fatalf("unexpected error in k8s mode: %v", err)
	}
	if mock.SubmittedJob.CPURequest != "4" || mock.SubmittedJob.MemoryRequest != "8Gi" || mock.SubmittedJob.ComputeType != "" {
		t.Errorf("got CPURequest=%q MemoryRequest=%q ComputeType=%q, want (4, 8Gi, \"\")",
			mock.SubmittedJob.CPURequest, mock.SubmittedJob.MemoryRequest, mock.SubmittedJob.ComputeType)
	}
}

func TestSubmitCmd_CPUMemoryFlags(t *testing.T) {
	t.Run("trims and wires --cpu and --memory into JobDefinition", func(t *testing.T) {
		setupSubmitTestEnv(t)
		mock := &mockOrchestrator{}
		gkeOrchestratorFactory = func() orchestrator.JobOrchestrator { return mock }

		_, err := executeCommand(JobCmd, "submit",
			"--name", "cpu-frac-job",
			"--image", "us-docker.pkg.dev/p/r/img:v1",
			"--command", "python3 app.py",
			"--compute-type", "n2d-standard-64",
			"--cpu", " 8 ",
			"--memory", " 64Gi ",
			"--skip-prereqs",
			"--project", "p", "--cluster", "c", "--location", "us-central1-a",
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if mock.SubmittedJob.CPURequest != "8" || mock.SubmittedJob.MemoryRequest != "64Gi" {
			t.Errorf("got CPURequest=%q MemoryRequest=%q, want 8 and 64Gi", mock.SubmittedJob.CPURequest, mock.SubmittedJob.MemoryRequest)
		}
	})

	t.Run("rejects invalid quantities before validateBuildContext network/repo checks", func(t *testing.T) {
		setupSubmitTestEnv(t)
		t.Setenv("GCLUSTER_IMAGE_REPO", "")
		_, err := executeCommand(JobCmd, "submit",
			"--name", "cpu-bad-qty",
			"--base-image", "python:3.12",
			"--build-context", t.TempDir(),
			"--command", "python3 app.py",
			"--compute-type", "n2d-standard-64",
			"--cpu", "abc",
			"--skip-prereqs",
			"--project", "p", "--cluster", "c", "--location", "us-central1-a",
		)
		if err == nil || !strings.Contains(err.Error(), "invalid --cpu quantity") {
			t.Fatalf("got err = %v, want invalid --cpu quantity before GCLUSTER_IMAGE_REPO check", err)
		}
	})

	for _, tc := range []struct {
		name    string
		args    []string
		wantErr string
	}{
		{
			name:    "explicit empty --cpu",
			args:    []string{"--compute-type", "n2d-standard-64", "--cpu", ""},
			wantErr: "--cpu cannot be empty",
		},
		{
			name:    "explicit whitespace --cpu",
			args:    []string{"--compute-type", "n2d-standard-64", "--cpu", "   "},
			wantErr: "--cpu cannot be empty",
		},
		{
			name:    "explicit whitespace --memory",
			args:    []string{"--compute-type", "n2d-standard-64", "--memory", "   "},
			wantErr: "--memory cannot be empty",
		},
		{
			name:    "zero --cpu",
			args:    []string{"--compute-type", "n2d-standard-64", "--cpu", "0"},
			wantErr: "positive Kubernetes quantity",
		},
		{
			name:    "negative --memory",
			args:    []string{"--compute-type", "n2d-standard-64", "--memory", "-1Gi"},
			wantErr: "positive Kubernetes quantity",
		},
		{
			name:    "sub-millicore --cpu",
			args:    []string{"--compute-type", "n2d-standard-64", "--cpu", "100u"},
			wantErr: "at least 1m",
		},
		{
			name:    "sub-byte --memory",
			args:    []string{"--compute-type", "n2d-standard-64", "--memory", "500m"},
			wantErr: "millibytes",
		},
		{
			name:    "milli-suffix typo --memory 64000m",
			args:    []string{"--compute-type", "n2d-standard-64", "--memory", "64000m"},
			wantErr: "millibytes",
		},
		{
			name:    "fractional millicore --cpu 1.5m",
			args:    []string{"--compute-type", "n2d-standard-64", "--cpu", "1.5m"},
			wantErr: "whole millicores",
		},
		{
			name:    "malformed --memory unit",
			args:    []string{"--compute-type", "n2d-standard-64", "--memory", "64GB"},
			wantErr: "invalid --memory quantity",
		},
		{
			name:    "missing --compute-type with --cpu",
			args:    []string{"--cpu", "4"},
			wantErr: "required flag(s) \"compute-type\" not set",
		},
		{
			name:    "rejected with --pathways",
			args:    []string{"--compute-type", "v6e-8", "--pathways", "--pathways-gcs-location", "gs://bkt/p", "--cpu", "4"},
			wantErr: "non-Pathways CPU workloads",
		},
		{
			name:    "rejected with --pathways-run-sps-workload even without --pathways",
			args:    []string{"--pathways-run-sps-workload", "sps-1", "--cpu", "4"},
			wantErr: "non-Pathways CPU workloads",
		},
		{
			name:    "rejected with --pathways-deploy-sps even without --pathways",
			args:    []string{"--compute-type", "n2d-standard-64", "--pathways-deploy-sps", "--memory", "32Gi"},
			wantErr: "non-Pathways CPU workloads",
		},
		{
			name:    "rejected with --pathways-headless even without --pathways",
			args:    []string{"--compute-type", "n2d-standard-64", "--pathways-headless", "--cpu", "4"},
			wantErr: "non-Pathways CPU workloads",
		},
		{
			name:    "rejected on known TPU shorthand",
			args:    []string{"--compute-type", "v6e-8", "--cpu", "4"},
			wantErr: "not accelerator compute type",
		},
		{
			name:    "rejected on known GPU shorthand",
			args:    []string{"--compute-type", "l4-1", "--memory", "16Gi"},
			wantErr: "not accelerator compute type",
		},
		{
			name:    "rejected on known GPU accelerator label",
			args:    []string{"--compute-type", "nvidia-l4", "--cpu", "4"},
			wantErr: "not accelerator compute type",
		},
		{
			name:    "rejected on attached GPU accelerator label nvidia-tesla-t4",
			args:    []string{"--compute-type", "nvidia-tesla-t4", "--cpu", "4"},
			wantErr: "not accelerator compute type",
		},
		{
			name:    "rejected on fractional RTX PRO 6000 shorthand",
			args:    []string{"--compute-type", "rtx-6000-1/4", "--memory", "16Gi"},
			wantErr: "not accelerator compute type",
		},
		{
			name:    "rejected on v7x TPU shorthand",
			args:    []string{"--compute-type", "v7x-8", "--cpu", "4"},
			wantErr: "not accelerator compute type",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupSubmitTestEnv(t)
			baseArgs := []string{
				"submit",
				"--name", "cpu-err-job",
				"--image", "us-docker.pkg.dev/p/r/img:v1",
				"--command", "python3 app.py",
				"--skip-prereqs",
				"--project", "p", "--cluster", "c", "--location", "us-central1-a",
			}
			_, err := executeCommand(JobCmd, append(baseArgs, tc.args...)...)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("got err = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}
