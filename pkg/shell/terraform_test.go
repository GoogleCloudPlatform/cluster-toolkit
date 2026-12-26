/*
Copyright 2026 Google LLC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    https://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package shell

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-exec/tfexec"
	tfjson "github.com/hashicorp/terraform-json"
	"github.com/zclconf/go-cty/cty"
	. "gopkg.in/check.v1"

	"hpc-toolkit/pkg/config"
	"hpc-toolkit/pkg/modulereader"
)

func init() {
	if os.Getenv("GHPC_FAKE_TERRAFORM") == "1" {
		runFakeTerraformProcess()
	}
}

func runFakeTerraformProcess() {
	subcmd := ""
	if len(os.Args) > 1 {
		subcmd = os.Args[1]
	}
	if logFile := os.Getenv("FAKE_TF_CALL_LOG"); logFile != "" && subcmd != "" && subcmd != "version" {
		if f, err := os.OpenFile(logFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644); err == nil {
			_, _ = fmt.Fprintln(f, subcmd)
			_ = f.Close()
		}
	}
	if waitSubcmd := os.Getenv("FAKE_TF_WAIT_SUBCMD"); waitSubcmd != "" && subcmd == waitSubcmd {
		runFakeTerraformWaitForSignal()
	}
	switch subcmd {
	case "version":
		fmt.Println(`{"terraform_version":"1.12.2"}`)
		os.Exit(0)
	case "init":
		code, _ := strconv.Atoi(os.Getenv("FAKE_TF_INIT_EXIT"))
		os.Exit(code)
	case "plan":
		code, _ := strconv.Atoi(os.Getenv("FAKE_TF_PLAN_EXIT"))
		os.Exit(code)
	case "output":
		fmt.Println(`{}`)
		os.Exit(0)
	}
	os.Exit(0)
}

func runFakeTerraformWaitForSignal() {
	lockFile := os.Getenv("FAKE_TF_LOCK_FILE")
	if lockFile != "" {
		_ = os.WriteFile(lockFile, []byte("locked"), 0644)
	}
	ignoreSIGINT := os.Getenv("FAKE_TF_IGNORE_SIGINT") == "1"
	var sigCh chan os.Signal
	if ignoreSIGINT {
		signal.Ignore(os.Interrupt)
	} else {
		sigCh = make(chan os.Signal, 1)
		signal.Notify(sigCh, os.Interrupt)
	}
	if readyFile := os.Getenv("FAKE_TF_READY_FILE"); readyFile != "" {
		_ = os.WriteFile(readyFile, []byte("ready"), 0644)
	}
	if ignoreSIGINT {
		select {}
	}
	sig := <-sigCh
	if sigFile := os.Getenv("FAKE_TF_SIGNAL_FILE"); sigFile != "" {
		_ = os.WriteFile(sigFile, []byte(sig.String()), 0644)
	}
	if lockFile != "" {
		_ = os.Remove(lockFile)
	}
	code, _ := strconv.Atoi(os.Getenv("FAKE_TF_EXIT_ON_SIGINT"))
	os.Exit(code)
}

// Setup GoCheck
type MySuite struct{}

var _ = Suite(&MySuite{})

func Test(t *testing.T) {
	TestingT(t)
}

func (s *MySuite) TestFindTerraform(c *C) {
	if _, err := exec.LookPath("terraform"); err != nil {
		_, err := ConfigureTerraform(".")
		c.Assert(err, NotNil)
		c.Skip("terraform not found in PATH")
	}

	_, err := ConfigureTerraform(".")
	c.Assert(err, IsNil)

	// test failure when terraform cannot be found in PATH
	pathEnv := os.Getenv("PATH")
	os.Setenv("PATH", "")
	_, err = ConfigureTerraform(".")
	os.Setenv("PATH", pathEnv)
	c.Assert(err, NotNil)
}

func (s *MySuite) TestIsKubernetesUnreachableError(c *C) {
	c.Assert(IsKubernetesUnreachableError(nil), Equals, false)
	c.Assert(IsKubernetesUnreachableError(fmt.Errorf("some other error")), Equals, false)
	c.Assert(IsKubernetesUnreachableError(fmt.Errorf("kubernetes_namespace.ns: dial tcp 10.128.0.2:443: connect: connection refused")), Equals, true)
	c.Assert(IsKubernetesUnreachableError(fmt.Errorf("helm_release.release: dial tcp [::1]:80: connect: connection refused")), Equals, true)
	c.Assert(IsKubernetesUnreachableError(fmt.Errorf("kubernetes_namespace.ns: dial tcp 35.184.1.2:443: i/o timeout")), Equals, true)
	c.Assert(IsKubernetesUnreachableError(fmt.Errorf("kubernetes_namespace.ns: dial tcp controlplane.k8s.local:443: i/o timeout")), Equals, true)
	c.Assert(IsKubernetesUnreachableError(fmt.Errorf("kubernetes_namespace.ns: dial tcp: lookup controlplane.k8s.local: no such host")), Equals, true)
	c.Assert(IsKubernetesUnreachableError(fmt.Errorf("Post \"https://storage.googleapis.com/... \": dial tcp 142.250.190.46:443: i/o timeout")), Equals, false)
	c.Assert(IsKubernetesUnreachableError(fmt.Errorf("google_compute_instance.vm: dial tcp 10.128.0.5:443: i/o timeout")), Equals, false)
	c.Assert(IsKubernetesUnreachableError(fmt.Errorf("Error: Kubernetes cluster unreachable: invalid configuration")), Equals, true)
	c.Assert(IsKubernetesUnreachableError(fmt.Errorf("failed to create kubernetes rest client for read")), Equals, true)
	c.Assert(IsKubernetesUnreachableError(fmt.Errorf("no configuration has been provided, try setting KUBERNETES_MASTER environment variable")), Equals, true)
}

func (s *MySuite) TestGetResourcesRecursively(c *C) {
	// Nil module
	c.Assert(getResourcesRecursively(nil), IsNil)

	// Leaf module
	leaf := &tfjson.StateModule{
		Resources: []*tfjson.StateResource{
			{Address: "module.foo.kubernetes_service_account.main", Type: "kubernetes_service_account"},
			{Address: "module.foo.google_service_account.main", Type: "google_service_account"},
		},
	}
	c.Assert(getResourcesRecursively(leaf), DeepEquals, []*tfjson.StateResource{
		{Address: "module.foo.kubernetes_service_account.main", Type: "kubernetes_service_account"},
		{Address: "module.foo.google_service_account.main", Type: "google_service_account"},
	})

	// Nested modules
	root := &tfjson.StateModule{
		Resources: []*tfjson.StateResource{
			{Address: "google_compute_network.vpc", Type: "google_compute_network"},
		},
		ChildModules: []*tfjson.StateModule{
			leaf,
			{
				Resources: []*tfjson.StateResource{
					{Address: "module.bar.helm_release.apply_chart", Type: "helm_release"},
				},
			},
		},
	}
	c.Assert(getResourcesRecursively(root), DeepEquals, []*tfjson.StateResource{
		{Address: "google_compute_network.vpc", Type: "google_compute_network"},
		{Address: "module.foo.kubernetes_service_account.main", Type: "kubernetes_service_account"},
		{Address: "module.foo.google_service_account.main", Type: "google_service_account"},
		{Address: "module.bar.helm_release.apply_chart", Type: "helm_release"},
	})
}

type mockTerraformCLI struct {
	state     *tfjson.State
	onShow    func(context.Context) error
	onStateRm func(context.Context, string) error
	removed   []string
}

func (m *mockTerraformCLI) Show(ctx context.Context, opts ...tfexec.ShowOption) (*tfjson.State, error) {
	if m.onShow != nil {
		if err := m.onShow(ctx); err != nil {
			return nil, err
		}
	}
	return m.state, nil
}

func (m *mockTerraformCLI) StateRm(ctx context.Context, address string, opts ...tfexec.StateRmCmdOption) error {
	m.removed = append(m.removed, address)
	if m.onStateRm != nil {
		return m.onStateRm(ctx, address)
	}
	return nil
}

func (s *MySuite) TestRemoveKubernetesResourcesFromState(c *C) {
	// Construct in-memory state with google and kubernetes/helm/kubectl resources
	state := &tfjson.State{
		Values: &tfjson.StateValues{
			RootModule: &tfjson.StateModule{
				Resources: []*tfjson.StateResource{
					{Address: "google_compute_network.vpc", Type: "google_compute_network"},
					{Address: "kubernetes_service_account.sa", Type: "kubernetes_service_account"},
				},
				ChildModules: []*tfjson.StateModule{
					{
						Resources: []*tfjson.StateResource{
							{Address: "module.foo.helm_release.nginx", Type: "helm_release"},
							{Address: "module.foo.kubectl_manifest.pod", Type: "kubectl_manifest"},
							{Address: "module.foo.google_service_account.sa", Type: "google_service_account"},
						},
					},
				},
			},
		},
	}

	mockTf := &mockTerraformCLI{state: state}

	err := RemoveKubernetesResourcesFromState(context.Background(), mockTf)
	c.Assert(err, IsNil)

	// Verify that StateRm was called exactly for the kubernetes, helm and kubectl resources
	expectedRemoved := []string{
		"kubernetes_service_account.sa",
		"module.foo.helm_release.nginx",
		"module.foo.kubectl_manifest.pod",
	}
	c.Assert(mockTf.removed, DeepEquals, expectedRemoved)
}

func (s *MySuite) TestTerraformParallelism(c *C) {
	origParallelism := getGlobalParallelism()
	origEnv, envSet := os.LookupEnv("GCLUSTER_TERRAFORM_PARALLELISM")
	defer func() {
		SetTerraformParallelism(origParallelism)
		if envSet {
			c.Assert(os.Setenv("GCLUSTER_TERRAFORM_PARALLELISM", origEnv), IsNil)
		} else {
			c.Assert(os.Unsetenv("GCLUSTER_TERRAFORM_PARALLELISM"), IsNil)
		}
	}()

	reset := func() {
		SetTerraformParallelism(0)
		c.Assert(os.Unsetenv("GCLUSTER_TERRAFORM_PARALLELISM"), IsNil)
	}

	isWarned := func() bool {
		parallelismMu.RLock()
		defer parallelismMu.RUnlock()
		return warnedInvalidEnv
	}

	// 1. Zero/default behavior returns 0.
	reset()
	c.Assert(GetTerraformParallelism(), Equals, 0)

	// 2. Setting via SetTerraformParallelism(80) returns 80.
	reset()
	SetTerraformParallelism(80)
	c.Assert(GetTerraformParallelism(), Equals, 80)

	// 3. Setting negative SetTerraformParallelism(-5) returns 0 (or fallback to env var if valid).
	reset()
	SetTerraformParallelism(-5)
	c.Assert(GetTerraformParallelism(), Equals, 0)
	c.Assert(os.Setenv("GCLUSTER_TERRAFORM_PARALLELISM", "20"), IsNil)
	c.Assert(GetTerraformParallelism(), Equals, 20)

	// 4. Serial execution SetTerraformParallelism(1) returns 1.
	reset()
	SetTerraformParallelism(1)
	c.Assert(GetTerraformParallelism(), Equals, 1)

	// 5. Environment variable GCLUSTER_TERRAFORM_PARALLELISM="50" returns 50.
	reset()
	c.Assert(os.Setenv("GCLUSTER_TERRAFORM_PARALLELISM", "50"), IsNil)
	c.Assert(GetTerraformParallelism(), Equals, 50)

	// 6. SetTerraformParallelism takes precedence over env var.
	reset()
	c.Assert(os.Setenv("GCLUSTER_TERRAFORM_PARALLELISM", "50"), IsNil)
	SetTerraformParallelism(80)
	c.Assert(GetTerraformParallelism(), Equals, 80)

	// 7. Valid "0" and trimmed whitespace " 80 ", plus malformed env vars ("invalid", "-10").
	reset()
	c.Assert(os.Setenv("GCLUSTER_TERRAFORM_PARALLELISM", "0"), IsNil)
	c.Assert(GetTerraformParallelism(), Equals, 0)
	c.Assert(isWarned(), Equals, false)

	reset()
	c.Assert(os.Setenv("GCLUSTER_TERRAFORM_PARALLELISM", "invalid"), IsNil)
	c.Assert(GetTerraformParallelism(), Equals, 0)
	c.Assert(isWarned(), Equals, true)

	reset()
	c.Assert(os.Setenv("GCLUSTER_TERRAFORM_PARALLELISM", "-10"), IsNil)
	c.Assert(GetTerraformParallelism(), Equals, 0)
	c.Assert(isWarned(), Equals, true)

	reset()
	c.Assert(os.Setenv("GCLUSTER_TERRAFORM_PARALLELISM", " 80 "), IsNil)
	c.Assert(GetTerraformParallelism(), Equals, 80)

	// 8. Concurrent calls to SetTerraformParallelism and GetTerraformParallelism are race-free.
	reset()
	c.Assert(os.Setenv("GCLUSTER_TERRAFORM_PARALLELISM", "invalid"), IsNil)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(2)
		go func(val int) {
			defer wg.Done()
			SetTerraformParallelism(val)
		}(i % 2 * 40)
		go func() {
			defer wg.Done()
			_ = GetTerraformParallelism()
		}()
	}
	wg.Wait()
}

func (s *MySuite) TestErrDestroySkippedAndInitModule(c *C) {
	exe, err := os.Executable()
	c.Assert(err, IsNil)
	c.Assert(os.Setenv("GHPC_FAKE_TERRAFORM", "1"), IsNil)
	defer func() { _ = os.Unsetenv("GHPC_FAKE_TERRAFORM") }()

	tf, err := tfexec.NewTerraform(c.MkDir(), exe)
	c.Assert(err, IsNil)

	origPlanExit, hadPlanExit := os.LookupEnv("FAKE_TF_PLAN_EXIT")
	origInitExit, hadInitExit := os.LookupEnv("FAKE_TF_INIT_EXIT")
	defer func() {
		if hadPlanExit {
			_ = os.Setenv("FAKE_TF_PLAN_EXIT", origPlanExit)
		} else {
			_ = os.Unsetenv("FAKE_TF_PLAN_EXIT")
		}
		if hadInitExit {
			_ = os.Setenv("FAKE_TF_INIT_EXIT", origInitExit)
		} else {
			_ = os.Unsetenv("FAKE_TF_INIT_EXIT")
		}
	}()

	// Destroy with pending changes (exit code 2) when unapplied returns ErrDestroySkipped.
	c.Assert(os.Setenv("FAKE_TF_PLAN_EXIT", "2"), IsNil)
	c.Check(errors.Is(Destroy(context.Background(), tf, NeverApply, TextOutput), ErrDestroySkipped), Equals, true)

	// Non-destroy apply with pending changes when unapplied returns nil, not ErrDestroySkipped.
	c.Check(applyOrDestroy(context.Background(), tf, NeverApply, TextOutput, false), IsNil)

	// Destroy with no pending changes (exit code 0) returns nil, not ErrDestroySkipped.
	c.Assert(os.Setenv("FAKE_TF_PLAN_EXIT", "0"), IsNil)
	c.Check(Destroy(context.Background(), tf, NeverApply, TextOutput), IsNil)

	// InitModule returns a HintError when terraform init fails.
	c.Assert(os.Setenv("FAKE_TF_INIT_EXIT", "1"), IsNil)
	c.Check(InitModule(context.Background(), tf), NotNil)
}

func waitForTestFile(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for file %s", path)
}

func newFakeTerraform(t *testing.T) (*tfexec.Terraform, string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	t.Setenv("GHPC_FAKE_TERRAFORM", "1")
	workDir := t.TempDir()
	tf, err := tfexec.NewTerraform(workDir, exe)
	if err != nil {
		t.Fatalf("NewTerraform: %v", err)
	}
	if runtime.GOOS != "windows" {
		if err := tf.SetWaitDelay(5 * time.Second); err != nil {
			t.Fatalf("SetWaitDelay: %v", err)
		}
	}
	return tf, workDir
}

func TestDestroyAndExportOutputsCancellationReleasesLock(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("SIGINT graceful cancellation is Unix-only")
	}
	for _, tc := range []struct {
		name         string
		exitOnSIGINT string
		chdirWorkDir bool
		run          func(context.Context, *tfexec.Terraform, string) error
	}{
		{
			name:         "destroy_exit_1",
			exitOnSIGINT: "1",
			run: func(ctx context.Context, tf *tfexec.Terraform, _ string) error {
				return Destroy(ctx, tf, AutomaticApply, TextOutput)
			},
		},
		{
			name:         "destroy_exit_0_no_panic",
			exitOnSIGINT: "0",
			run: func(ctx context.Context, tf *tfexec.Terraform, _ string) error {
				return Destroy(ctx, tf, AutomaticApply, TextOutput)
			},
		},
		{
			name:         "export_text_exit_1",
			exitOnSIGINT: "1",
			run: func(ctx context.Context, tf *tfexec.Terraform, artDir string) error {
				return ExportOutputs(ctx, tf, artDir, AutomaticApply, TextOutput)
			},
		},
		{
			name:         "export_json_exit_0_no_panic",
			exitOnSIGINT: "0",
			chdirWorkDir: true,
			run: func(ctx context.Context, tf *tfexec.Terraform, artDir string) error {
				return ExportOutputs(ctx, tf, artDir, AutomaticApply, JsonOutput)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tf, workDir := newFakeTerraform(t)
			lockFile := filepath.Join(workDir, ".terraform.tfstate.lock.info")
			readyFile := filepath.Join(workDir, "ready")
			sigFile := filepath.Join(workDir, "signal")

			t.Setenv("FAKE_TF_PLAN_EXIT", "2")
			t.Setenv("FAKE_TF_WAIT_SUBCMD", "apply")
			t.Setenv("FAKE_TF_LOCK_FILE", lockFile)
			t.Setenv("FAKE_TF_READY_FILE", readyFile)
			t.Setenv("FAKE_TF_SIGNAL_FILE", sigFile)
			t.Setenv("FAKE_TF_EXIT_ON_SIGINT", tc.exitOnSIGINT)

			artDir := t.TempDir()
			if tc.chdirWorkDir {
				t.Chdir(workDir)
			}

			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)

			errCh := make(chan error, 1)
			go func() { errCh <- tc.run(ctx, tf, artDir) }()

			waitForTestFile(t, readyFile, 5*time.Second)
			cancel(errors.New("received signal terminated"))

			var err error
			select {
			case err = <-errCh:
			case <-time.After(10 * time.Second):
				t.Fatal("timed out waiting for cancelled terraform command to return")
			}

			if !errors.Is(err, context.Canceled) {
				t.Fatalf("expected context.Canceled, got: %v", err)
			}
			// Must not panic on .Error() even when terraform exited 0 on SIGINT.
			if !strings.Contains(err.Error(), "received signal terminated") {
				t.Errorf("expected error to include cancel cause, got: %q", err.Error())
			}
			sigBytes, readErr := os.ReadFile(sigFile)
			if readErr != nil || !strings.Contains(string(sigBytes), "interrupt") {
				t.Errorf("expected fake terraform to receive interrupt signal, got %q (err=%v)", string(sigBytes), readErr)
			}
			if _, statErr := os.Stat(lockFile); !os.IsNotExist(statErr) {
				t.Errorf("expected lock file %s to be removed on SIGINT, stat err=%v", lockFile, statErr)
			}
		})
	}
}

func TestAlreadyCanceledSkipsInitAndJsonFile(t *testing.T) {
	t.Run("InitModule skips needsInit when already canceled", func(t *testing.T) {
		tf, workDir := newFakeTerraform(t)
		callLog := filepath.Join(workDir, "calls.log")
		t.Setenv("FAKE_TF_CALL_LOG", callLog)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		err := InitModule(ctx, tf)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("InitModule err = %v, want context.Canceled", err)
		}
		if _, statErr := os.Stat(callLog); !os.IsNotExist(statErr) {
			t.Errorf("expected no terraform init invocation when context is already canceled, stat err=%v", statErr)
		}
	})

	t.Run("applyPlan skips JSON file creation when already canceled", func(t *testing.T) {
		tf, workDir := newFakeTerraform(t)
		t.Chdir(workDir)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		err := applyPlan(ctx, tf, filepath.Join(workDir, "plan.out"), JsonOutput)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("applyPlan err = %v, want context.Canceled", err)
		}
		matches, globErr := filepath.Glob(filepath.Join(workDir, "gcluster_output-*.json"))
		if globErr != nil {
			t.Fatalf("Glob: %v", globErr)
		}
		if len(matches) != 0 {
			t.Errorf("expected no JSON output file when context is already canceled, found %v", matches)
		}
	})
}

func TestInitModuleAndPlanModuleSkipFallbackOnCancellation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("SIGINT graceful cancellation is Unix-only")
	}
	for _, tc := range []struct {
		name   string
		subcmd string
		run    func(context.Context, *tfexec.Terraform, string) error
	}{
		{
			name:   "InitModule skips second init when needsInit is canceled",
			subcmd: "init",
			run:    func(ctx context.Context, tf *tfexec.Terraform, _ string) error { return InitModule(ctx, tf) },
		},
		{
			name:   "planModule skips fallback Plan when PlanJSON is canceled",
			subcmd: "plan",
			run: func(ctx context.Context, tf *tfexec.Terraform, workDir string) error {
				_, err := planModule(ctx, tf, filepath.Join(workDir, "plan.out"), false)
				return err
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tf, workDir := newFakeTerraform(t)
			callLog := filepath.Join(workDir, "calls.log")
			readyFile := filepath.Join(workDir, "ready")
			t.Setenv("FAKE_TF_CALL_LOG", callLog)
			t.Setenv("FAKE_TF_WAIT_SUBCMD", tc.subcmd)
			t.Setenv("FAKE_TF_READY_FILE", readyFile)
			t.Setenv("FAKE_TF_EXIT_ON_SIGINT", "1")

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			errCh := make(chan error, 1)
			go func() { errCh <- tc.run(ctx, tf, workDir) }()

			waitForTestFile(t, readyFile, 5*time.Second)
			cancel()

			var err error
			select {
			case err = <-errCh:
			case <-time.After(10 * time.Second):
				t.Fatalf("timed out waiting for %s cancellation", tc.subcmd)
			}
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v, want context.Canceled", err)
			}
			calls := strings.Fields(mustReadFile(t, callLog))
			if len(calls) != 1 || calls[0] != tc.subcmd {
				t.Errorf("expected exactly 1 %s call, got %v", tc.subcmd, calls)
			}
		})
	}
}

func TestTerraformWaitDelayKillsUnresponsiveProcess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("SIGINT graceful cancellation is Unix-only")
	}
	tf, workDir := newFakeTerraform(t)
	if err := tf.SetWaitDelay(200 * time.Millisecond); err != nil {
		t.Fatalf("SetWaitDelay: %v", err)
	}
	readyFile := filepath.Join(workDir, "ready")
	t.Setenv("FAKE_TF_PLAN_EXIT", "2")
	t.Setenv("FAKE_TF_WAIT_SUBCMD", "apply")
	t.Setenv("FAKE_TF_IGNORE_SIGINT", "1")
	t.Setenv("FAKE_TF_READY_FILE", readyFile)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- Destroy(ctx, tf, AutomaticApply, TextOutput)
	}()

	waitForTestFile(t, readyFile, 5*time.Second)
	cancel()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Destroy err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for WaitDelay to kill unresponsive terraform")
	}
}

func TestRemoveKubernetesResourcesFromStateCancellation(t *testing.T) {
	state := &tfjson.State{
		Values: &tfjson.StateValues{
			RootModule: &tfjson.StateModule{
				Resources: []*tfjson.StateResource{
					{Address: "kubernetes_service_account.sa1", Type: "kubernetes_service_account"},
					{Address: "kubernetes_service_account.sa2", Type: "kubernetes_service_account"},
				},
			},
		},
	}

	t.Run("Show cancelled returns context.Canceled without panic", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		mockTf := &mockTerraformCLI{
			onShow: func(context.Context) error { return context.Canceled },
		}
		err := RemoveKubernetesResourcesFromState(ctx, mockTf)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	})

	t.Run("StateRm cancellation stops loop immediately", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		mockTf := &mockTerraformCLI{
			state: state,
			onStateRm: func(_ context.Context, _ string) error {
				cancel()
				return errors.New("interrupted")
			},
		}
		err := RemoveKubernetesResourcesFromState(ctx, mockTf)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if len(mockTf.removed) != 1 {
			t.Errorf("expected loop to stop after first cancelled StateRm, removed=%v", mockTf.removed)
		}
	})
}

func mustReadFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", path, err)
	}
	return string(data)
}

func setupPackerImportFixture(t *testing.T, mod config.Module) (string, string, string, config.Blueprint) {
	t.Helper()
	root := t.TempDir()
	groupDir := filepath.Join(root, "packer")
	artDir := filepath.Join(root, ".ghpc", "artifacts")
	for _, d := range []string{groupDir, artDir} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	artPath, err := outputsFile(artDir, "primary")
	if err != nil {
		t.Fatal(err)
	}
	outName := config.AutomaticOutputName("project_id", "net")
	if err := os.WriteFile(artPath, []byte(fmt.Sprintf("%s = \"my-proj\"\n", outName)), 0644); err != nil {
		t.Fatal(err)
	}
	bp := config.Blueprint{
		Groups: []config.Group{
			{
				Name: "primary",
				Modules: []config.Module{{
					Kind:    config.TerraformKind,
					ID:      "net",
					Outputs: []modulereader.OutputInfo{{Name: "project_id"}},
				}},
			},
			{
				Name:    "packer",
				Modules: []config.Module{mod},
			},
		},
	}
	return root, groupDir, artDir, bp
}

func TestImportInputs_PackerHappyPath(t *testing.T) {
	mod := config.Module{
		Kind:   config.PackerKind,
		ID:     "img",
		Source: "github.com/org/repo//modules/packer/custom-image?ref=main",
		Settings: config.NewDict(map[string]cty.Value{
			"project_id": config.ModuleRef("net", "project_id").AsValue(),
		}),
	}
	_, groupDir, artDir, bp := setupPackerImportFixture(t, mod)
	modSubDir := filepath.Join(groupDir, "img", "modules", "packer", "custom-image")
	if err := os.MkdirAll(modSubDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := ImportInputs(groupDir, artDir, bp); err != nil {
		t.Fatalf("ImportInputs failed: %v", err)
	}
	got := mustReadFile(t, filepath.Join(modSubDir, "img_inputs.auto.pkrvars.hcl"))
	if !strings.Contains(got, `"my-proj"`) {
		t.Fatalf("unexpected pkrvars contents: %s", got)
	}
}

func TestImportInputs_RejectsInvalidPackerPaths(t *testing.T) {
	rejectCases := []struct {
		name    string
		mod     config.Module
		wantErr string
	}{
		{
			name: "invalid packer module ID",
			mod: config.Module{
				Kind:   config.PackerKind,
				ID:     "../escape",
				Source: "modules/packer/custom-image",
				Settings: config.NewDict(map[string]cty.Value{
					"project_id": config.ModuleRef("net", "project_id").AsValue(),
				}),
			},
			wantErr: "invalid character(s) found in module id",
		},
		{
			name: "remote packer subdir escapes group dir",
			mod: config.Module{
				Kind:   config.PackerKind,
				ID:     "img",
				Source: "github.com/org/repo//../../escape",
				Settings: config.NewDict(map[string]cty.Value{
					"project_id": config.ModuleRef("net", "project_id").AsValue(),
				}),
			},
			wantErr: "escapes module directory",
		},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			root, groupDir, artDir, bp := setupPackerImportFixture(t, tc.mod)
			escapeDir := filepath.Join(root, "escape")
			// Pre-create escapeDir so an unguarded WriteHclAttributes would succeed instead of ENOENT.
			if err := os.MkdirAll(escapeDir, 0755); err != nil {
				t.Fatal(err)
			}
			err := ImportInputs(groupDir, artDir, bp)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("ImportInputs(%s) err = %v, want substring %q", tc.name, err, tc.wantErr)
			}
			if matches, _ := filepath.Glob(filepath.Join(escapeDir, "*.pkrvars.hcl")); len(matches) != 0 {
				t.Fatalf("unexpected files written outside groupDir: %v", matches)
			}
		})
	}
}

func TestImportInputs_RejectsSymlinkAndInvalidGroups(t *testing.T) {
	t.Run("rejects symlinked packer subdir escaping groupDir", func(t *testing.T) {
		outside := t.TempDir()
		mod := config.Module{
			Kind:   config.PackerKind,
			ID:     "img",
			Source: "modules/packer/custom-image",
			Settings: config.NewDict(map[string]cty.Value{
				"project_id": config.ModuleRef("net", "project_id").AsValue(),
			}),
		}
		_, groupDir, artDir, bp := setupPackerImportFixture(t, mod)
		if err := os.Symlink(outside, filepath.Join(groupDir, "img")); err != nil {
			t.Fatal(err)
		}
		err := ImportInputs(groupDir, artDir, bp)
		if err == nil || !strings.Contains(err.Error(), "resolves outside base directory") {
			t.Fatalf("ImportInputs symlink err = %v, want symlink confinement error", err)
		}
		if matches, _ := filepath.Glob(filepath.Join(outside, "*.pkrvars.hcl")); len(matches) != 0 {
			t.Fatalf("unexpected files written via symlink: %v", matches)
		}
	})

	t.Run("rejects invalid upstream group name in outputsFile", func(t *testing.T) {
		if _, err := outputsFile(t.TempDir(), "../escape"); err == nil {
			t.Fatal("outputsFile accepted invalid group name")
		}
	})

	t.Run("ValidateDeploymentDirectory rejects invalid and escaping group names", func(t *testing.T) {
		root := t.TempDir()
		outside := t.TempDir()
		for _, bad := range []config.GroupName{config.GroupName("../" + filepath.Base(outside)), ".ghpc", "_modules", "a/b"} {
			if err := ValidateDeploymentDirectory([]config.Group{{Name: bad}}, root); err == nil {
				t.Errorf("ValidateDeploymentDirectory accepted %q", bad)
			}
		}
	})
}
