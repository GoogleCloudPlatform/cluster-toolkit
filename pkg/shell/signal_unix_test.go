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

//go:build unix

package shell

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hpc-toolkit/pkg/logging"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hashicorp/terraform-exec/tfexec"
)

func init() {
	switch {
	case os.Getenv("GHPC_SHELL_FAKE_TF") == "1":
		runShellFakeTerraform()
	case os.Getenv("GHPC_SHELL_SIGNAL_CHILD") == "1":
		runShellSignalChild()
	}
}

func runShellFakeTerraform() {
	subcmd := ""
	if len(os.Args) > 1 {
		subcmd = os.Args[1]
	}
	switch subcmd {
	case "version":
		fmt.Println(`{"terraform_version":"1.12.2"}`)
		os.Exit(0)
	case "init":
		os.Exit(0)
	case "plan":
		os.Exit(2)
	case "apply":
		lockFile := os.Getenv("E2E_LOCK_FILE")
		readyFile := os.Getenv("E2E_READY_FILE")
		sigCountFile := os.Getenv("E2E_SIG_COUNT_FILE")
		pidFile := os.Getenv("E2E_TF_PID_FILE")
		_ = os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0644)
		_ = os.WriteFile(lockFile, []byte("locked"), 0644)
		sigCh := make(chan os.Signal, 4)
		signal.Notify(sigCh, os.Interrupt)
		_ = os.WriteFile(readyFile, []byte("ready"), 0644)

		<-sigCh
		// Wait briefly like Terraform flushing state; a duplicate SIGINT during
		// this window aborts without releasing the lock.
		select {
		case <-sigCh:
			_ = os.WriteFile(sigCountFile, []byte("2"), 0644)
			os.Exit(1)
		case <-time.After(150 * time.Millisecond):
			_ = os.WriteFile(sigCountFile, []byte("1"), 0644)
			_ = os.Remove(lockFile)
			os.Exit(1)
		}
	}
	os.Exit(0)
}

func runShellSignalChild() {
	workDir := os.Getenv("E2E_WORK_DIR")
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintf(os.Stderr, "os.Executable: %v\n", err)
		os.Exit(2)
	}
	_ = os.Setenv("GHPC_SHELL_SIGNAL_CHILD", "0")
	_ = os.Setenv("GHPC_SHELL_FAKE_TF", "1")
	tf, err := tfexec.NewTerraform(workDir, exe)
	if err != nil {
		fmt.Fprintf(os.Stderr, "tfexec.NewTerraform: %v\n", err)
		os.Exit(3)
	}
	_ = tf.SetWaitDelay(5 * time.Second)
	ctx := WithGracefulSignals(context.Background())
	err = Destroy(ctx, tf, AutomaticApply, TextOutput)
	if errors.Is(err, context.Canceled) {
		os.Exit(42)
	}
	fmt.Fprintf(os.Stderr, "Destroy returned unexpected err: %v\n", err)
	os.Exit(4)
}

func TestWithSubprocessSignalContextCancelsOnSignal(t *testing.T) {
	snapshot, restore := logging.CaptureForTesting(t)
	defer restore()

	ctx, finish := withSubprocessSignalContext(WithGracefulSignals(context.Background()))
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		_ = finish(nil)
		t.Fatalf("syscall.Kill: %v", err)
	}

	select {
	case <-ctx.Done():
	case <-time.After(3 * time.Second):
		_ = finish(nil)
		t.Fatal("timed out waiting for context cancellation on SIGTERM")
	}
	err := finish(nil)

	if !errors.Is(err, context.Canceled) {
		t.Errorf("finish(nil) = %v, want context.Canceled", err)
	}
	var sigErr SignalError
	if !errors.As(err, &sigErr) || sigErr.Signal != syscall.SIGTERM {
		t.Errorf("finish(nil) = %v, want SignalError{SIGTERM}", err)
	}
	_, errOut := snapshot()
	if !strings.Contains(errOut, "Received signal terminated; waiting for in-progress operation") {
		t.Errorf("expected graceful shutdown warning in stderr, got %q", errOut)
	}
}

func TestWithSubprocessSignalContextDrainsSignalOnFastExit(t *testing.T) {
	_, restore := logging.CaptureForTesting(t)
	defer restore()

	// Normal exit without a signal must not report cancellation.
	_, finishNormal := withSubprocessSignalContext(WithGracefulSignals(context.Background()))
	if err := finishNormal(nil); err != nil {
		t.Fatalf("finishNormal(nil) = %v, want nil", err)
	}

	// Fast exit immediately after a buffered signal must still report cancellation
	// even if the watcher goroutine picks stopCh before reading sigCh.
	for i := range 50 {
		sigCh := make(chan os.Signal, 1)
		sigCh <- os.Interrupt
		_, finish := watchSubprocessSignals(context.Background(), sigCh, func() {})
		err := finish(nil)
		var sigErr SignalError
		if !errors.Is(err, context.Canceled) || !errors.As(err, &sigErr) || sigErr.Signal != os.Interrupt {
			t.Fatalf("iter %d: finish(nil) = %v, want context.Canceled wrapping SignalError{os.Interrupt}", i, err)
		}
	}
}

func TestWithSubprocessSignalContextRespectsIgnoredSignal(t *testing.T) {
	signal.Ignore(syscall.SIGTERM)
	t.Cleanup(func() {
		// signal.Reset does not clear signal.Ignore; Notify+Stop restores default disposition.
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, syscall.SIGTERM)
		signal.Stop(ch)
	})

	_, finish := withSubprocessSignalContext(WithGracefulSignals(context.Background()))
	defer func() { _ = finish(nil) }()

	if !signal.Ignored(syscall.SIGTERM) {
		t.Fatal("withSubprocessSignalContext re-enabled an ignored SIGTERM")
	}
}

func readPIDFile(t *testing.T, path string) int {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read pid file %s: %v", path, err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatalf("parse pid file %s: %v", path, err)
	}
	return pid
}

func runSignalForwardingCase(t *testing.T, exe string, sendSignal func(childPid int) error) {
	t.Helper()
	workDir := t.TempDir()
	lockFile := filepath.Join(workDir, ".terraform.tfstate.lock.info")
	readyFile := filepath.Join(workDir, "ready")
	sigCountFile := filepath.Join(workDir, "sig_count")
	tfPidFile := filepath.Join(workDir, "tf.pid")

	var stderr bytes.Buffer
	child := exec.Command(exe)
	child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	child.Stderr = &stderr
	child.Env = append(os.Environ(),
		"GHPC_SHELL_SIGNAL_CHILD=1",
		"E2E_WORK_DIR="+workDir,
		"E2E_LOCK_FILE="+lockFile,
		"E2E_READY_FILE="+readyFile,
		"E2E_SIG_COUNT_FILE="+sigCountFile,
		"E2E_TF_PID_FILE="+tfPidFile,
	)
	if err := child.Start(); err != nil {
		t.Fatalf("child.Start: %v", err)
	}
	tfPid := 0
	waitCh := make(chan error, 1)
	go func() { waitCh <- child.Wait() }()
	waited := false
	defer func() {
		if tfPid > 0 {
			_ = syscall.Kill(tfPid, syscall.SIGKILL)
		}
		if !waited && child.Process != nil {
			_ = syscall.Kill(-child.Process.Pid, syscall.SIGKILL)
			<-waitCh
		}
	}()

	waitForTestFile(t, readyFile, 5*time.Second)
	tfPid = readPIDFile(t, tfPidFile)

	if err := sendSignal(child.Process.Pid); err != nil {
		t.Fatalf("sendSignal: %v", err)
	}

	var err error
	select {
	case err = <-waitCh:
		waited = true
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for child exit; stderr:\n%s", stderr.String())
	}

	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 42 {
		t.Fatalf("expected child exit code 42 (context.Canceled), got err=%v\nstderr:\n%s", err, stderr.String())
	}

	gotCount := strings.TrimSpace(mustReadFile(t, sigCountFile))
	if gotCount != "1" {
		t.Errorf("expected fake terraform to receive exactly 1 SIGINT, got %q", gotCount)
	}
	if _, err := os.Stat(lockFile); !os.IsNotExist(err) {
		t.Errorf("expected lock file %s to be deleted, stat err=%v", lockFile, err)
	}
	if err := syscall.Kill(tfPid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Errorf("expected fake terraform pid %d to have exited (ESRCH), got %v", tfPid, err)
	}
	tfPid = 0
}

func TestSignalForwardingToTerraformReleasesLock(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	t.Run("SIGTERM to child pid", func(t *testing.T) {
		runSignalForwardingCase(t, exe, func(childPid int) error {
			return syscall.Kill(childPid, syscall.SIGTERM)
		})
	})

	// Simulates interactive terminal Ctrl-C delivering SIGINT to the process group.
	t.Run("SIGINT to process group", func(t *testing.T) {
		runSignalForwardingCase(t, exe, func(childPid int) error {
			return syscall.Kill(-childPid, syscall.SIGINT)
		})
	})
}
