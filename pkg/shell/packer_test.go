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
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	. "gopkg.in/check.v1"
)

func (s *MySuite) TestPacker(c *C) {
	if _, err := exec.LookPath("packer"); err != nil {
		err := ConfigurePacker()
		c.Assert(err, NotNil)
		c.Skip("packer not found in PATH")
	}

	err := ConfigurePacker()
	c.Assert(err, IsNil)

	// test failure when packer cannot be found in PATH
	pathEnv := os.Getenv("PATH")
	os.Setenv("PATH", "")
	err = ConfigurePacker()
	os.Setenv("PATH", pathEnv)
	c.Assert(err, NotNil)

	// executing with help argument (safe against RedHat binary named packer)
	err = ExecPackerCmd(context.Background(), ".", true, "-h")
	c.Assert(err, IsNil)
	// executing with arguments will error
	err = ExecPackerCmd(context.Background(), ".", false)
	c.Assert(err, NotNil)
}

func TestExecPackerCmdCancellationAndWaitDelay(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell script test is Unix-only")
	}

	t.Run("cancellation delivers SIGINT and returns context.Canceled", func(t *testing.T) {
		binDir := t.TempDir()
		readyFile := filepath.Join(binDir, "ready")
		sigFile := filepath.Join(binDir, "sig")
		script := "#!/bin/sh\n" +
			"trap 'echo INT > \"" + sigFile + "\"; exit 0' INT\n" +
			"echo ready > \"" + readyFile + "\"\n" +
			"while true; do sleep 0.1; done\n"
		if err := os.WriteFile(filepath.Join(binDir, "packer"), []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		errCh := make(chan error, 1)
		go func() {
			errCh <- ExecPackerCmd(ctx, binDir, false, "build", ".")
		}()

		waitForTestFile(t, readyFile, 5*time.Second)
		cancel(errors.New("received signal interrupt"))

		var err error
		select {
		case err = <-errCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for ExecPackerCmd cancellation")
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("ExecPackerCmd err = %v, want context.Canceled", err)
		}
		if got := strings.TrimSpace(mustReadFile(t, sigFile)); got != "INT" {
			t.Errorf("expected fake packer to receive INT, got %q", got)
		}
	})

	t.Run("WaitDelay unblocks when grandchild holds stdout open", func(t *testing.T) {
		origDelay := packerWaitDelay
		packerWaitDelay = 150 * time.Millisecond
		t.Cleanup(func() { packerWaitDelay = origDelay })

		binDir := t.TempDir()
		pidFile := filepath.Join(binDir, "sleep.pid")
		script := "#!/bin/sh\nsleep 30 &\necho $! > \"" + pidFile + "\"\nexit 0\n"
		if err := os.WriteFile(filepath.Join(binDir, "packer"), []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if b, err := os.ReadFile(pidFile); err == nil {
				if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
					if p, err := os.FindProcess(pid); err == nil {
						_ = p.Kill()
					}
				}
			}
		})
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		start := time.Now()
		err := ExecPackerCmd(context.Background(), binDir, false, "validate", ".")
		if err != nil {
			t.Fatalf("expected nil error when main packer exited 0, got %v", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Errorf("ExecPackerCmd hung waiting on grandchild pipe: %v", elapsed)
		}
	})
}
