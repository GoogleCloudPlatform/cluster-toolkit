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

package cmd

import (
	"context"
	"errors"
	"fmt"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/shell"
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
	case os.Getenv("GHPC_CMD_FAKE_TF") == "1":
		runCmdFakeTerraform()
	case os.Getenv("GHPC_CMD_SIGNAL_CHILD") == "1":
		runCmdSignalChild()
	}
}

func runCmdFakeTerraform() {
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
		sigFile := os.Getenv("E2E_SIG_FILE")
		pidFile := os.Getenv("E2E_TF_PID_FILE")
		_ = os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0644)
		_ = os.WriteFile(lockFile, []byte("locked"), 0644)
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, os.Interrupt)
		_ = os.WriteFile(readyFile, []byte("ready"), 0644)
		sig := <-sigCh
		_ = os.WriteFile(sigFile, []byte(sig.String()), 0644)
		_ = os.Remove(lockFile)
		os.Exit(1)
	}
	os.Exit(0)
}

func runCmdSignalChild() {
	workDir := os.Getenv("E2E_WORK_DIR")
	exe, err := os.Executable()
	if err != nil {
		os.Exit(2)
	}
	_ = os.Setenv("GHPC_CMD_SIGNAL_CHILD", "0")
	_ = os.Setenv("GHPC_CMD_FAKE_TF", "1")
	tf, err := tfexec.NewTerraform(workDir, exe)
	if err != nil {
		os.Exit(3)
	}
	_ = tf.SetWaitDelay(5 * time.Second)
	ctx, stop := notifySignalContext(context.Background())
	err = shell.Destroy(ctx, tf, shell.AutomaticApply, shell.TextOutput)
	stop()
	if errors.Is(err, context.Canceled) {
		os.Exit(42)
	}
	os.Exit(4)
}

func TestNotifySignalContextCancelsOnSignal(t *testing.T) {
	snapshot, restore := logging.CaptureForTesting(t)
	defer restore()

	ctx, cleanup := notifySignalContext(context.Background())
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		cleanup()
		t.Fatalf("syscall.Kill: %v", err)
	}

	select {
	case <-ctx.Done():
	case <-time.After(3 * time.Second):
		cleanup()
		t.Fatal("timed out waiting for context cancellation on SIGTERM")
	}
	cleanup()

	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Errorf("ctx.Err() = %v, want context.Canceled", ctx.Err())
	}
	if cause := context.Cause(ctx); cause == nil || !strings.Contains(cause.Error(), "terminated") {
		t.Errorf("context.Cause(ctx) = %v, want cause mentioning terminated", cause)
	}
	_, errOut := snapshot()
	if !strings.Contains(errOut, "waiting for in-progress operation") {
		t.Errorf("expected graceful shutdown warning in stderr, got %q", errOut)
	}
}

func waitForReadyFile(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for ready file %s", path)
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

func runSignalForwardingCase(t *testing.T, exe string, sig syscall.Signal) {
	t.Helper()
	workDir := t.TempDir()
	lockFile := filepath.Join(workDir, ".terraform.tfstate.lock.info")
	readyFile := filepath.Join(workDir, "ready")
	sigFile := filepath.Join(workDir, "sig")
	tfPidFile := filepath.Join(workDir, "tf.pid")

	child := exec.Command(exe)
	child.Env = append(os.Environ(),
		"GHPC_CMD_SIGNAL_CHILD=1",
		"E2E_WORK_DIR="+workDir,
		"E2E_LOCK_FILE="+lockFile,
		"E2E_READY_FILE="+readyFile,
		"E2E_SIG_FILE="+sigFile,
		"E2E_TF_PID_FILE="+tfPidFile,
	)
	if err := child.Start(); err != nil {
		t.Fatalf("child.Start: %v", err)
	}
	tfPid := 0
	waited := false
	defer func() {
		if tfPid > 0 {
			_ = syscall.Kill(tfPid, syscall.SIGKILL)
		}
		if !waited && child.Process != nil {
			_ = child.Process.Kill()
			_ = child.Wait()
		}
	}()

	waitForReadyFile(t, readyFile, 5*time.Second)
	tfPid = readPIDFile(t, tfPidFile)

	if err := child.Process.Signal(sig); err != nil {
		t.Fatalf("signal child: %v", err)
	}

	err := child.Wait()
	waited = true
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 42 {
		t.Fatalf("expected child exit code 42 (context.Canceled), got err=%v", err)
	}

	sigData, err := os.ReadFile(sigFile)
	if err != nil || !strings.Contains(string(sigData), "interrupt") {
		t.Errorf("expected fake terraform to receive interrupt, got %q (err=%v)", string(sigData), err)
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

	for _, tc := range []struct {
		name string
		sig  syscall.Signal
	}{
		{name: "SIGTERM", sig: syscall.SIGTERM},
		{name: "SIGINT", sig: syscall.SIGINT},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runSignalForwardingCase(t, exe, tc.sig)
		})
	}
}
