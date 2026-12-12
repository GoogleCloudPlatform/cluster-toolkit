// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// This file manages cross-process file lock testing.
//
// To test concurrent process locking on <state-dir>/lock without requiring
// external helper binaries or introducing race conditions, the test binary
// re-executes itself as a sub-process that runs only TestLockHelperProcess,
// which acts as the lock holder when ENGINETEST_LOCK_HELPER_PATH is set. This is
// the standard Go helper-process pattern, so the package does not need a
// TestMain.
//
// In "hold" mode, the sub-process acquires both a BSD flock(2) and a POSIX
// fcntl(2) write lock on <state-dir>/lock, prints "locked\n" to stdout to signal
// readiness to the test harness, and blocks until stdin is closed. Holding both
// lock kinds keeps these black-box tests independent of which locking
// mechanism the engine uses (it uses flock today).
// In "probe" mode, the sub-process checks whether <state-dir>/lock is available
// or held without creating the lock file if it does not already exist.

package engine_test

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
)

const (
	lockHelperEnv     = "ENGINETEST_LOCK_HELPER_PATH"
	lockHelperModeEnv = "ENGINETEST_LOCK_HELPER_MODE"
	lockModeProbe     = "probe"
	lockProbeFree     = "free"

	// lockHelperRunFlag makes a re-executed test binary run only
	// TestLockHelperProcess.
	lockHelperRunFlag = "-test.run=^TestLockHelperProcess$"
	// lockHelperOut prefixes every line the helper prints for the parent, so
	// the parent can skip other output from the re-executed test binary (for
	// example "=== RUN" lines in verbose mode).
	lockHelperOut = "lock-helper: "
)

// TestLockHelperProcess is not a real test. It returns right away in a normal
// test run. When probeLock or holdLockExternally re-executes the test binary
// with ENGINETEST_LOCK_HELPER_PATH set, it becomes the separate lock-holder
// process. The holder must be a separate process because fcntl locks taken by
// the same process don't block each other.
func TestLockHelperProcess(t *testing.T) {
	path := os.Getenv(lockHelperEnv)
	if path == "" {
		return
	}
	os.Exit(runLockHelper(path, os.Getenv(lockHelperModeEnv) == lockModeProbe))
}

func runLockHelper(path string, probe bool) int {
	flags := os.O_RDWR | os.O_CREATE
	if probe {
		flags = os.O_RDWR // never create the lock file just to probe it
	}
	f, err := os.OpenFile(path, flags, 0o644)
	if probe && errors.Is(err, fs.ErrNotExist) {
		fmt.Println(lockHelperOut + lockProbeFree)
		return 0
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "lock helper: open %s: %v\n", path, err)
		return 2
	}
	defer func() { _ = f.Close() }()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if probe {
			fmt.Printf("%sheld (flock: %v)\n", lockHelperOut, err)
			return 0
		}
		fmt.Fprintf(os.Stderr, "lock helper: flock: %v\n", err)
		return 2
	}
	lk := syscall.Flock_t{Type: syscall.F_WRLCK, Whence: io.SeekStart}
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &lk); err != nil {
		if probe {
			fmt.Printf("%sheld (fcntl: %v)\n", lockHelperOut, err)
			return 0
		}
		fmt.Fprintf(os.Stderr, "lock helper: fcntl: %v\n", err)
		return 2
	}
	if probe {
		fmt.Println(lockHelperOut + lockProbeFree)
		return 0
	}
	fmt.Println(lockHelperOut + "locked")
	_, _ = io.Copy(io.Discard, os.Stdin)
	return 0
}

// probeLock reports, from another process, whether <stateDir>/lock is free.
// It returns "free" or a description of who holds it.
func probeLock(t *testing.T, stateDir string) string {
	t.Helper()
	cmd := exec.Command(os.Args[0], lockHelperRunFlag)
	cmd.Env = append(os.Environ(),
		lockHelperEnv+"="+filepath.Join(stateDir, lockFileName),
		lockHelperModeEnv+"="+lockModeProbe)
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("lock probe failed: %v", err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		if res, ok := strings.CutPrefix(strings.TrimSpace(line), lockHelperOut); ok {
			return res
		}
	}
	t.Fatalf("lock probe printed no result: %q", out)
	return ""
}

// holdLockExternally holds <stateDir>/lock from another process until the
// returned release func is called or the test ends. release makes the holder
// exit and waits for it, so the OS has dropped the lock when it returns.
func holdLockExternally(t *testing.T, stateDir string) (release func()) {
	t.Helper()
	cmd := exec.Command(os.Args[0], lockHelperRunFlag)
	cmd.Env = append(os.Environ(), lockHelperEnv+"="+filepath.Join(stateDir, lockFileName))
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("lock helper stdin: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("lock helper stdout: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting lock helper: %v", err)
	}
	var once sync.Once
	release = func() {
		once.Do(func() {
			_ = stdin.Close()
			_ = cmd.Wait()
		})
	}
	t.Cleanup(release)
	r := bufio.NewReader(stdout)
	for {
		line, err := r.ReadString('\n')
		if res, ok := strings.CutPrefix(strings.TrimSpace(line), lockHelperOut); ok {
			if res != "locked" {
				t.Fatalf("lock helper did not take the lock: %q", res)
			}
			return release
		}
		if err != nil {
			t.Fatalf("lock helper did not take the lock: line=%q err=%v", line, err)
		}
	}
}
