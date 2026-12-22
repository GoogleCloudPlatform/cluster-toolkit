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

package cmd

import (
	"context"
	"errors"
	"fmt"
	"hpc-toolkit/pkg/config"
	"hpc-toolkit/pkg/dependencies"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/modulewriter"
	"hpc-toolkit/pkg/shell"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-exec/tfexec"
	"github.com/spf13/cobra"
	"github.com/zclconf/go-cty/cty"
	compute "google.golang.org/api/compute/v1"
)

func TestDestroyGroupsUnsupportedKind(t *testing.T) {
	// Mock dependencies if necessary
	// For this test, we primarily care about the group.Kind() switch.

	bp := config.Blueprint{
		Groups: []config.Group{
			{
				Name:    "unsupported-group",
				Modules: []config.Module{},
			},
		},
	}
	ctx := &config.YamlCtx{}

	destroyFailed, _, _, _ := destroyGroups(context.Background(), "", "", bp, ctx)

	if !destroyFailed {
		t.Errorf("destroyGroups() failed to report destruction failure for unsupported kind.")
	}
}

type mockFirewallDeleter struct {
	deleteErr error
	onDelete  func(context.Context, string) error
	deleted   []string
}

func (m *mockFirewallDeleter) FirewallsDelete(ctx context.Context, projectID string, firewall string) (*compute.Operation, error) {
	m.deleted = append(m.deleted, firewall)
	if m.onDelete != nil {
		return nil, m.onDelete(ctx, firewall)
	}
	return nil, m.deleteErr
}

func TestConfirmAndDeleteFirewallRulesWithError(t *testing.T) {
	// Bypass the interactive prompt for this test
	originalFlagAutoApprove := flagAutoApprove
	flagAutoApprove = true
	defer func() { flagAutoApprove = originalFlagAutoApprove }()

	// Create a mock compute service that returns an error on delete
	mockService := &mockFirewallDeleter{
		deleteErr: fmt.Errorf("mock delete error"),
	}

	firewallsToDelete := []*compute.Firewall{
		{Name: "fw-1"},
		{Name: "fw-2"},
	}

	err := confirmAndDeleteFirewallRules(context.Background(), "test-project", "test-deployment", mockService, firewallsToDelete)

	if err == nil {
		t.Errorf("confirmAndDeleteFirewallRules() did not return an error when it should have.")
	}

	// In a real-world scenario, you would also capture and check the log output.
	// For this test, we are primarily concerned with the error propagation.
}

type runDestroyCmdTestCase struct {
	name          string
	robust        bool
	autoApprove   bool
	destroyFailed bool
	mockErr       error
	expectedCalls int
	expectFatal   bool
}

func runDestroyRunnerCase(t *testing.T, tc runDestroyCmdTestCase) {
	t.Helper()
	origDestroyGroups := destroyGroupsFunc
	origRobust := robustDestroy
	origAutoApprove := flagAutoApprove
	t.Cleanup(func() {
		destroyGroupsFunc = origDestroyGroups
		robustDestroy = origRobust
		flagAutoApprove = origAutoApprove
	})

	destroyGroupsCallCount := 0
	destroyGroupsFunc = func(_ context.Context, _ string, _ string, _ config.Blueprint, _ *config.YamlCtx) (bool, []string, map[config.GroupName]bool, error) {
		destroyGroupsCallCount++
		return tc.destroyFailed, []string{}, nil, tc.mockErr
	}

	robustDestroy = tc.robust
	flagAutoApprove = tc.autoApprove

	deplRoot := t.TempDir()
	artifactsDir := filepath.Join(deplRoot, ".ghpc", "artifacts")
	if err := os.MkdirAll(artifactsDir, 0755); err != nil {
		t.Fatalf("Failed to create artifacts dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(artifactsDir, "expanded_blueprint.yaml"), []byte(""), 0644); err != nil {
		t.Fatalf("Failed to write dummy blueprint file: %v", err)
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	originalStderr := os.Stderr
	os.Stderr = w
	defer func() {
		os.Stderr = originalStderr
		_ = w.Close()
		_ = r.Close()
	}()

	defer func() {
		r := recover()
		if (r != nil) != tc.expectFatal {
			t.Errorf("runDestroyCmd() panic = %v, expectFatal = %v", r, tc.expectFatal)
		}
		if destroyGroupsCallCount != tc.expectedCalls {
			t.Errorf("destroyGroupsCallCount = %d, expected %d", destroyGroupsCallCount, tc.expectedCalls)
		}
	}()

	originalExit := logging.Exit
	defer func() { logging.Exit = originalExit }()
	logging.Exit = func(code int) {
		panic(fmt.Sprintf("exit %d", code))
	}

	destroyRunner(context.Background(), deplRoot, artifactsDir, config.Blueprint{}, &config.YamlCtx{})
}

func TestRunDestroyCmd(t *testing.T) {
	testCases := []runDestroyCmdTestCase{
		{
			name:          "robust and auto-approve",
			robust:        true,
			autoApprove:   true,
			destroyFailed: false,
			expectedCalls: 1,
			expectFatal:   false,
		},
		{
			name:          "robust and no auto-approve",
			robust:        true,
			autoApprove:   false,
			destroyFailed: false,
			expectedCalls: 1,
			expectFatal:   false,
		},
		{
			name:          "no robust and auto-approve",
			robust:        false,
			autoApprove:   true,
			destroyFailed: false,
			expectedCalls: 1,
			expectFatal:   false,
		},
		{
			name:          "no robust and no auto-approve",
			robust:        false,
			autoApprove:   false,
			destroyFailed: false,
			expectedCalls: 1,
			expectFatal:   false,
		},
		{
			name:          "robust and destroy failed",
			robust:        true,
			autoApprove:   true,
			destroyFailed: true,
			expectedCalls: 3,
			expectFatal:   true,
		},
		{
			name:          "robust, destroy failed, user aborted (declined GKE cleanup)",
			robust:        true,
			autoApprove:   false,
			destroyFailed: true,
			mockErr:       errUserAborted,
			expectedCalls: 1,
			expectFatal:   true,
		},
		{
			name:          "robust, destroy failed, context canceled (no retries)",
			robust:        true,
			autoApprove:   true,
			destroyFailed: true,
			mockErr:       context.Canceled,
			expectedCalls: 1,
			expectFatal:   true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			runDestroyRunnerCase(t, tc)
		})
	}
}

func TestGroupHasNetworkModule(t *testing.T) {
	testCases := []struct {
		name  string
		group config.Group
		want  bool
	}{
		{
			name: "official network module",
			group: config.Group{
				Modules: []config.Module{{Source: "modules/network/vpc"}},
			},
			want: true,
		},
		{
			name: "community network module",
			group: config.Group{
				Modules: []config.Module{{Source: "community/modules/network/vpc"}},
			},
			want: true,
		},
		{
			name: "no network module",
			group: config.Group{
				Modules: []config.Module{{Source: "modules/compute/vm"}},
			},
			want: false,
		},
		{
			name: "unrelated module",
			group: config.Group{
				Modules: []config.Module{{Source: "modules/other/module"}},
			},
			want: false,
		},
		{
			name:  "empty group",
			group: config.Group{},
			want:  false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := groupHasNetworkModule(tc.group); got != tc.want {
				t.Errorf("groupHasNetworkModule() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDestroyGroupsRobust(t *testing.T) {
	// a group that will trigger the cleanup logic
	networkGroup := config.Group{
		Name: "network-group",
		Modules: []config.Module{
			{Source: "modules/network/vpc", Kind: config.TerraformKind},
		},
	}

	// a group that will not
	computeGroup := config.Group{
		Name: "compute-group",
		Modules: []config.Module{
			{Source: "modules/compute/vm-instance", Kind: config.TerraformKind},
		},
	}

	// blueprint with valid vars for cleanup
	bpWithVars := config.Blueprint{
		Vars: config.NewDict(map[string]cty.Value{
			"project_id":      cty.StringVal("test-project"),
			"deployment_name": cty.StringVal("test-deployment"),
		}),
	}

	// blueprint with missing vars
	bpWithoutVars := config.Blueprint{
		Vars: config.NewDict(map[string]cty.Value{}),
	}

	// Restore original state after tests
	originalRobustDestroy := robustDestroy
	originalCleanupFunc := cleanupFirewallRulesFunc
	originalDestroyTerraformGroupFunc := destroyTerraformGroupFunc
	defer func() {
		robustDestroy = originalRobustDestroy
		cleanupFirewallRulesFunc = originalCleanupFunc
		destroyTerraformGroupFunc = originalDestroyTerraformGroupFunc
	}()

	testCases := []struct {
		name              string
		bp                config.Blueprint
		group             config.Group
		robust            bool
		cleanupErr        error // The error for the mocked cleanupFunc to return
		expectCleanupCall bool
		expectFail        bool
	}{
		{
			name:              "robust flag off",
			bp:                bpWithVars,
			group:             networkGroup,
			robust:            false,
			cleanupErr:        nil,
			expectCleanupCall: false,
			expectFail:        false,
		},
		{
			name:              "not a network group",
			bp:                bpWithVars,
			group:             computeGroup,
			robust:            true,
			cleanupErr:        nil,
			expectCleanupCall: false,
			expectFail:        false,
		},
		{
			name:              "get vars fails",
			bp:                bpWithoutVars,
			group:             networkGroup,
			robust:            true,
			cleanupErr:        nil,
			expectCleanupCall: false,
			expectFail:        true,
		},
		{
			name:              "cleanup fails",
			bp:                bpWithVars,
			group:             networkGroup,
			robust:            true,
			cleanupErr:        fmt.Errorf("mock cleanup error"),
			expectCleanupCall: true,
			expectFail:        true,
		},
		{
			name:              "cleanup succeeds",
			bp:                bpWithVars,
			group:             networkGroup,
			robust:            true,
			cleanupErr:        nil,
			expectCleanupCall: true,
			expectFail:        false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			robustDestroy = tc.robust
			cleanupCalled := false
			cleanupFirewallRulesFunc = func(_ context.Context, projectID, deploymentName string) error {
				cleanupCalled = true
				if projectID != "test-project" || deploymentName != "test-deployment" {
					t.Errorf("cleanup function called with wrong args: got %s, %s", projectID, deploymentName)
				}
				return tc.cleanupErr
			}

			destroyTerraformGroupFunc = func(_ context.Context, groupDir string) error {
				return nil // Do nothing
			}

			// The blueprint for the test run
			bp := tc.bp
			bp.Groups = []config.Group{tc.group}

			// We only care about the failure flag, not the packer manifests
			destroyFailed, _, _, _ := destroyGroups(context.Background(), "", "", bp, &config.YamlCtx{})

			if cleanupCalled != tc.expectCleanupCall {
				t.Errorf("cleanupFirewallRules call was %v, expected %v", cleanupCalled, tc.expectCleanupCall)
			}

			if destroyFailed != tc.expectFail {
				t.Errorf("destroyGroups failed = %v, want %v", destroyFailed, tc.expectFail)
			}
		})
	}
}

func TestFilterString(t *testing.T) {
	deploymentName := "test-deployment"
	expectedFilter := `name eq ".*test-deployment.*"`
	actualFilter := fmt.Sprintf(`name eq ".*%s.*"`, deploymentName)

	if actualFilter != expectedFilter {
		t.Errorf("Filter string mismatch: got %q, want %q", actualFilter, expectedFilter)
	}
}

type unreachableGKETestCase struct {
	robust              bool
	autoApprove         bool
	confirmValue        bool
	destroyErr          error
	expectCleanupCalled bool
	expectSecondDestroy bool
	expectErr           bool
}

func TestDestroyTerraformGroupUnreachableGKE(t *testing.T) {
	// Setup mocks and restore afterward
	originalRobustDestroy := robustDestroy
	originalFlagAutoApprove := flagAutoApprove
	originalShellConfigure := shellConfigureTerraformFunc
	originalShellDestroy := shellDestroyFunc
	originalShellRemove := shellRemoveKubernetesResourcesFromStateFunc
	originalConfirmAction := confirmActionFunc
	defer func() {
		robustDestroy = originalRobustDestroy
		flagAutoApprove = originalFlagAutoApprove
		shellConfigureTerraformFunc = originalShellConfigure
		shellDestroyFunc = originalShellDestroy
		shellRemoveKubernetesResourcesFromStateFunc = originalShellRemove
		confirmActionFunc = originalConfirmAction
	}()

	unreachableErr := errors.New("kubernetes_namespace.ns: dial tcp [::1]:80: connect: connection refused")

	testCases := []unreachableGKETestCase{
		{
			robust:              false,
			autoApprove:         true,
			confirmValue:        false,
			destroyErr:          unreachableErr,
			expectCleanupCalled: false,
			expectSecondDestroy: false,
			expectErr:           true,
		},
		{
			robust:              true,
			autoApprove:         true,
			confirmValue:        false,
			destroyErr:          unreachableErr,
			expectCleanupCalled: true,
			expectSecondDestroy: true,
			expectErr:           false,
		},
		{
			robust:              true,
			autoApprove:         false,
			confirmValue:        true,
			destroyErr:          unreachableErr,
			expectCleanupCalled: true,
			expectSecondDestroy: true,
			expectErr:           false,
		},
		{
			robust:              true,
			autoApprove:         false,
			confirmValue:        false,
			destroyErr:          unreachableErr,
			expectCleanupCalled: false,
			expectSecondDestroy: false,
			expectErr:           true,
		},
		{
			robust:              true,
			autoApprove:         true,
			confirmValue:        false,
			destroyErr:          errors.New("some other error"),
			expectCleanupCalled: false,
			expectSecondDestroy: false,
			expectErr:           true,
		},
	}

	for _, tc := range testCases {
		t.Run(fmt.Sprintf("robust=%v,autoApprove=%v,confirm=%v,err=%v", tc.robust, tc.autoApprove, tc.confirmValue, tc.destroyErr), func(t *testing.T) {
			runUnreachableGKETestCase(t, tc, unreachableErr)
		})
	}
}

func runUnreachableGKETestCase(t *testing.T, tc unreachableGKETestCase, unreachableErr error) {
	robustDestroy = tc.robust
	flagAutoApprove = tc.autoApprove

	shellConfigureTerraformFunc = func(workingDir string) (*tfexec.Terraform, error) {
		return tfexec.NewTerraform(workingDir, "dummy-terraform-path")
	}

	cleanupCalled := false
	shellRemoveKubernetesResourcesFromStateFunc = func(_ context.Context, tf shell.TerraformCLI) error {
		cleanupCalled = true
		return nil
	}

	destroyCallCount := 0
	shellDestroyFunc = func(_ context.Context, tf *tfexec.Terraform, b shell.ApplyBehavior, o shell.OutputFormat) error {
		destroyCallCount++
		if destroyCallCount == 1 {
			return tc.destroyErr
		}
		return nil // Second destroy succeeds
	}

	confirmCalled := false
	confirmActionFunc = func(prompt string) bool {
		confirmCalled = true
		return tc.confirmValue
	}

	// We need a dummy directory to configure terraform
	tmpDir, err := os.MkdirTemp("", "test-group-dir")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	err = destroyTerraformGroup(context.Background(), tmpDir)

	if tc.expectErr && err == nil {
		t.Errorf("expected error, got nil")
	}
	if !tc.expectErr && err != nil {
		t.Errorf("expected no error, got: %v", err)
	}

	if cleanupCalled != tc.expectCleanupCalled {
		t.Errorf("cleanupCalled = %v, expected %v", cleanupCalled, tc.expectCleanupCalled)
	}

	expectedDestroyCalls := 1
	if tc.expectSecondDestroy {
		expectedDestroyCalls = 2
	}
	if destroyCallCount != expectedDestroyCalls {
		t.Errorf("destroyCallCount = %d, expected %d", destroyCallCount, expectedDestroyCalls)
	}

	expectedConfirmCalled := tc.robust && !tc.autoApprove && tc.destroyErr == unreachableErr
	if confirmCalled != expectedConfirmCalled {
		t.Errorf("confirmCalled = %v, expected %v", confirmCalled, expectedConfirmCalled)
	}
}

func TestDestroyGroupsRecordsSkippedGroups(t *testing.T) {
	originalShellConfigure := shellConfigureTerraformFunc
	originalShellDestroy := shellDestroyFunc
	t.Cleanup(func() {
		shellConfigureTerraformFunc = originalShellConfigure
		shellDestroyFunc = originalShellDestroy
	})
	shellConfigureTerraformFunc = func(workingDir string) (*tfexec.Terraform, error) {
		return tfexec.NewTerraform(workingDir, "dummy-terraform-path")
	}
	shellDestroyFunc = func(_ context.Context, tf *tfexec.Terraform, _ shell.ApplyBehavior, _ shell.OutputFormat) error {
		if filepath.Base(tf.WorkingDir()) == "network" {
			return shell.ErrDestroySkipped
		}
		return nil
	}

	bp := testBlueprint("us-central1-a")
	deplRoot := t.TempDir()
	for _, g := range bp.Groups {
		_ = os.MkdirAll(filepath.Join(deplRoot, string(g.Name)), 0755)
	}
	withGroupSelection(t, nil, nil)
	failed, _, skipped, err := destroyGroups(context.Background(), deplRoot, t.TempDir(), bp, &config.YamlCtx{})
	if failed || err != nil {
		t.Fatalf("destroyGroups() = (failed=%v, err=%v), want (false, nil)", failed, err)
	}
	if !skipped["network"] || skipped["compute"] {
		t.Errorf("skipped = %v, want only \"network\" skipped", skipped)
	}
}

func setupFakeDestroyDeployment(t *testing.T) (string, string) {
	t.Helper()
	deplRoot := t.TempDir()
	artDir := modulewriter.ArtifactsDir(deplRoot)
	if err := os.MkdirAll(artDir, 0755); err != nil {
		t.Fatal(err)
	}
	bp := testBlueprint("us-central1-a")
	for _, g := range bp.Groups {
		if err := os.MkdirAll(filepath.Join(deplRoot, string(g.Name)), 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := bp.Export(filepath.Join(artDir, modulewriter.ExpandedBlueprintName)); err != nil {
		t.Fatal(err)
	}
	return deplRoot, artDir
}

func TestRunDestroyCmdInvokesClusterDirectorHookAndWarnsOnFailure(t *testing.T) {
	origEnsure := ensureDependenciesFn
	origDestroyGroups := destroyGroupsFunc
	origDeleteCd := deleteClusterDirectorFunc
	origArtifactsFlag := flagArtifactsDir
	t.Cleanup(func() {
		ensureDependenciesFn = origEnsure
		destroyGroupsFunc = origDestroyGroups
		deleteClusterDirectorFunc = origDeleteCd
		flagArtifactsDir = origArtifactsFlag
	})
	flagArtifactsDir = ""
	withGroupSelection(t, nil, nil)
	ensureDependenciesFn = func(_ dependencies.DownloadDecision, _ ...string) error { return nil }

	deplRoot, _ := setupFakeDestroyDeployment(t)

	// 1. Successful Terraform destroy calls deleteClusterDirectorFunc with skippedGroups.
	destroyGroupsFunc = func(context.Context, string, string, config.Blueprint, *config.YamlCtx) (bool, []string, map[config.GroupName]bool, error) {
		return false, nil, map[config.GroupName]bool{"network": true}, nil
	}
	hookCalls := 0
	var gotSkipped map[config.GroupName]bool
	deleteClusterDirectorFunc = func(_ *cobra.Command, _ string, _ string, _ config.Blueprint, skipped map[config.GroupName]bool) error {
		hookCalls++
		gotSkipped = skipped
		return nil
	}
	cmd := &cobra.Command{Use: "destroy"}
	runDestroyCmd(cmd, []string{deplRoot})
	if hookCalls != 1 || !gotSkipped["network"] {
		t.Errorf("deleteClusterDirectorFunc calls=%d skipped=%v, want 1 call with skipped[network]=true", hookCalls, gotSkipped)
	}

	// 2. When Cluster Director delete fails after Terraform succeeded, runDestroyCmd
	// logs a warning (including the manual gcloud delete command) and exits 0.
	deleteClusterDirectorFunc = func(_ *cobra.Command, _ string, _ string, _ config.Blueprint, _ map[config.GroupName]bool) error {
		hookCalls++
		return errors.New("v1beta unavailable; run gcloud beta cluster-director clusters delete ctkdemo")
	}
	snapshot, restore := logging.CaptureForTesting(t)
	defer restore()
	runDestroyCmd(cmd, []string{deplRoot})
	_, errOut := snapshot()
	if hookCalls != 2 || !strings.Contains(errOut, "gcloud beta cluster-director clusters delete ctkdemo") {
		t.Errorf("runDestroyCmd() on CD failure: calls=%d errOut=%q, want warning with manual delete command", hookCalls, errOut)
	}
}

func TestDestroyCancellationPropagatesWithoutPromptsOrRetries(t *testing.T) {
	t.Run("firewall cleanup cancellation propagates non-nil context.Canceled", func(t *testing.T) {
		origRobust := robustDestroy
		origCleanup := cleanupFirewallRulesFunc
		origDestroyTf := destroyTerraformGroupFunc
		t.Cleanup(func() {
			robustDestroy = origRobust
			cleanupFirewallRulesFunc = origCleanup
			destroyTerraformGroupFunc = origDestroyTf
		})
		robustDestroy = true
		cleanupFirewallRulesFunc = func(_ context.Context, _, _ string) error {
			return fmt.Errorf("failed to list networks: %w", context.Canceled)
		}
		tfCalled := false
		destroyTerraformGroupFunc = func(_ context.Context, _ string) error {
			tfCalled = true
			return nil
		}

		bp := config.Blueprint{
			Vars: config.NewDict(map[string]cty.Value{
				"project_id":      cty.StringVal("p"),
				"deployment_name": cty.StringVal("d"),
			}),
			Groups: []config.Group{{
				Name:    "network",
				Modules: []config.Module{{Source: "modules/network/vpc", Kind: config.TerraformKind}},
			}},
		}
		withGroupSelection(t, nil, nil)
		failed, _, _, err := destroyGroups(context.Background(), t.TempDir(), t.TempDir(), bp, &config.YamlCtx{})
		if !failed || !errors.Is(err, context.Canceled) {
			t.Fatalf("destroyGroups() = (failed=%v, err=%v), want (true, context.Canceled)", failed, err)
		}
		if tfCalled {
			t.Error("expected terraform destroy not to run after firewall cleanup cancellation")
		}
	})

	t.Run("terraform destroy cancellation breaks without prompting next group", func(t *testing.T) {
		origDestroyTf := destroyTerraformGroupFunc
		origAutoApprove := flagAutoApprove
		t.Cleanup(func() {
			destroyTerraformGroupFunc = origDestroyTf
			flagAutoApprove = origAutoApprove
		})
		// PromptBeforeApply blocks on stdin in destroyChoice if cancellation does not stop the loop.
		flagAutoApprove = false

		var calls []string
		destroyTerraformGroupFunc = func(_ context.Context, groupDir string) error {
			calls = append(calls, filepath.Base(groupDir))
			return context.Canceled
		}

		bp := testBlueprint("us-central1-a") // has 2 groups: network, compute
		deplRoot := t.TempDir()
		for _, g := range bp.Groups {
			_ = os.MkdirAll(filepath.Join(deplRoot, string(g.Name)), 0755)
		}
		withGroupSelection(t, nil, nil)
		failed, _, _, err := destroyGroups(context.Background(), deplRoot, t.TempDir(), bp, &config.YamlCtx{})
		if !failed || !errors.Is(err, context.Canceled) {
			t.Fatalf("destroyGroups() = (failed=%v, err=%v), want (true, context.Canceled)", failed, err)
		}
		if len(calls) != 1 || calls[0] != "compute" {
			t.Errorf("expected only first reverse-order group [compute] to run, got %v", calls)
		}
	})

	t.Run("confirmAndDeleteFirewallRules aborts loop on cancellation", func(t *testing.T) {
		origAutoApprove := flagAutoApprove
		flagAutoApprove = true
		t.Cleanup(func() { flagAutoApprove = origAutoApprove })

		ctx, cancel := context.WithCancel(context.Background())
		mockSvc := &mockFirewallDeleter{
			onDelete: func(_ context.Context, _ string) error {
				cancel()
				return context.Canceled
			},
		}
		fws := []*compute.Firewall{{Name: "fw-1"}, {Name: "fw-2"}}
		err := confirmAndDeleteFirewallRules(ctx, "p", "d", mockSvc, fws)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if len(mockSvc.deleted) != 1 {
			t.Errorf("expected loop to stop after first canceled delete, deleted=%v", mockSvc.deleted)
		}
	})
}

func TestDestroyGroup_RejectsEscapingPaths(t *testing.T) {
	origDestroyTF := destroyTerraformGroupFunc
	origCleanupFW := cleanupFirewallRulesFunc
	origRobust := robustDestroy
	t.Cleanup(func() {
		destroyTerraformGroupFunc = origDestroyTF
		cleanupFirewallRulesFunc = origCleanupFW
		robustDestroy = origRobust
	})

	tfCalled := false
	destroyTerraformGroupFunc = func(_ context.Context, _ string) error {
		tfCalled = true
		return nil
	}
	fwCalled := false
	cleanupFirewallRulesFunc = func(_ context.Context, _, _ string) error {
		fwCalled = true
		return nil
	}
	robustDestroy = true

	deplRoot := t.TempDir()
	artDir := t.TempDir()

	badTFGroup := config.Group{
		Name:    "../escape",
		Modules: []config.Module{{ID: "net", Kind: config.TerraformKind, Source: "modules/network/vpc"}},
	}
	bp := config.Blueprint{
		Vars:   config.NewDict(map[string]cty.Value{"project_id": cty.StringVal("p"), "deployment_name": cty.StringVal("d")}),
		Groups: []config.Group{badTFGroup},
	}
	res, err := destroyGroup(context.Background(), badTFGroup, deplRoot, artDir, bp, &config.YamlCtx{}, 0)
	if err == nil || !res.failed {
		t.Fatalf("destroyGroup accepted escaping TF group: res=%+v err=%v", res, err)
	}
	if fwCalled {
		t.Fatal("cleanupFirewallRulesFunc was called for escaping group")
	}
	if tfCalled {
		t.Fatal("destroyTerraformGroupFunc was called for escaping group")
	}

	robustDestroy = false
	badPackerGroup := config.Group{
		Name:    "packer",
		Modules: []config.Module{{ID: "../escape", Kind: config.PackerKind}},
	}
	if err := os.MkdirAll(filepath.Join(deplRoot, "packer"), 0755); err != nil {
		t.Fatal(err)
	}
	res, _ = destroyGroup(context.Background(), badPackerGroup, deplRoot, artDir, config.Blueprint{Groups: []config.Group{badPackerGroup}}, &config.YamlCtx{}, 0)
	if !res.failed || len(res.manifests) != 0 {
		t.Fatalf("destroyGroup accepted escaping Packer module ID: res=%+v", res)
	}
}
