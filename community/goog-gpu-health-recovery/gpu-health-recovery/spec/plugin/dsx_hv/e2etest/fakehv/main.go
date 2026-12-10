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

//go:build linux

// The fakehv command is a hermetic stand-in for the NVIDIA health-validation
// binary, used by the dsx-hv-plugin plugin tests.
//
// It reads hvscenario.ScenarioFile from its own directory, records each call in
// hvscenario.CallLogFile, and then behaves as the scenario says for that call:
// `run` attempt N uses Attempts[N-1]; `version --short` uses Version.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"community/goog-gpu-health-recovery/gpu-health-recovery/spec/plugin/dsx_hv/e2etest/hvscenario"
)

func main() {
	start := time.Now()
	if len(os.Args) > 1 && os.Args[1] == hvscenario.GrandchildArg {
		// A long-lived grandchild that only goes away when it is killed.
		sleepForever()
	}
	exe, err := os.Executable()
	if err != nil {
		fail("os.Executable: %v", err)
	}
	dir := filepath.Dir(exe)

	sc := loadScenario(dir)
	call := buildCall(os.Args[1:], start)
	b := selectBehavior(dir, sc, &call)

	if b.IgnoreSIGTERM {
		signal.Ignore(syscall.SIGTERM)
	}
	if b.Grandchild {
		gc := exec.Command(exe, hvscenario.GrandchildArg)
		if err := gc.Start(); err != nil {
			fail("start grandchild: %v", err)
		}
		call.GrandchildPID = gc.Process.Pid
	}
	record(filepath.Join(dir, hvscenario.CallLogFile), call)
	runBehavior(dir, b)
}

func loadScenario(dir string) hvscenario.Scenario {
	var sc hvscenario.Scenario
	data, err := os.ReadFile(filepath.Join(dir, hvscenario.ScenarioFile))
	if err != nil {
		fail("read scenario: %v", err)
	}
	if err := json.Unmarshal(data, &sc); err != nil {
		fail("parse scenario: %v", err)
	}
	return sc
}

func buildCall(args []string, start time.Time) hvscenario.Call {
	call := hvscenario.Call{
		Args:          args,
		Exe:           os.Args[0],
		PID:           os.Getpid(),
		PPID:          os.Getppid(),
		Env:           os.Environ(),
		StartUnixNano: start.UnixNano(),
	}
	call.PGID, _ = syscall.Getpgid(0)
	if cwd, err := os.Getwd(); err != nil {
		call.Cwd = "error: " + err.Error()
	} else {
		call.Cwd = cwd
	}
	call.StdinTarget, _ = os.Readlink("/proc/self/fd/0")
	call.ParentStdinTarget, _ = os.Readlink(fmt.Sprintf("/proc/%d/fd/0", call.PPID))
	call.StdinBytes = probeStdin(100 * time.Millisecond)
	return call
}

func selectBehavior(dir string, sc hvscenario.Scenario, call *hvscenario.Call) hvscenario.Behavior {
	args := call.Args
	switch {
	case len(args) > 0 && args[0] == "run":
		call.Kind = hvscenario.KindRun
		call.Attempt = nextAttempt(filepath.Join(dir, hvscenario.RunCounterFile))
		if len(sc.Attempts) == 0 {
			fail("scenario has no attempts")
		}
		i := call.Attempt - 1
		if i >= len(sc.Attempts) {
			i = len(sc.Attempts) - 1
		}
		return sc.Attempts[i]
	case len(args) > 0 && args[0] == "version":
		call.Kind = hvscenario.KindVersion
		return sc.Version
	default:
		call.Kind = hvscenario.KindOther
		return hvscenario.Behavior{ExitCode: 2, Stderr: fmt.Sprintf("fake health-validation: unknown command %q\n", args)}
	}
}

func runBehavior(dir string, b hvscenario.Behavior) {
	if b.DelayMs > 0 {
		time.Sleep(time.Duration(b.DelayMs) * time.Millisecond)
	}
	if b.Stderr != "" {
		_, _ = io.WriteString(os.Stderr, b.Stderr)
	}
	stdout := []byte(b.Stdout)
	if b.StdoutFile != "" {
		var err error
		stdout, err = os.ReadFile(filepath.Join(dir, b.StdoutFile))
		if err != nil {
			fail("read stdout file: %v", err)
		}
	}
	if b.PartialStdout {
		_, _ = os.Stdout.Write(stdout[:len(stdout)/2])
		_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
		sleepForever()
	}
	writeOutput(stdout, b.FloodStderrBytes)
	if b.Hang {
		sleepForever()
	}
	deliverSignal(b.Signal)
	os.Exit(b.ExitCode)
}

func deliverSignal(sig string) {
	switch sig {
	case "":
	case "SIGKILL":
		_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
		sleepForever()
	case "SIGSEGV":
		// The Go runtime turns a SIGSEGV into a panic with exit code 2, so
		// replace this process (same PID and parent) with a shell that sends
		// the signal to itself and dies by its default action.
		err := syscall.Exec("/bin/sh", []string{"sh", "-c", "kill -SEGV $$"}, os.Environ())
		fail("exec /bin/sh: %v", err)
	default:
		fail("unknown signal %q", sig)
	}
}

// sleepForever blocks until the process is killed. (A bare select{} would be
// reported by the Go runtime as a deadlock and exit with code 2.)
func sleepForever() {
	for {
		time.Sleep(time.Hour)
	}
}

// writeOutput writes stdout while writing floodBytes to stderr at the same
// time.
func writeOutput(stdout []byte, floodBytes int) {
	var wg sync.WaitGroup
	if floodBytes > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			line := bytes.Repeat([]byte("fake health-validation stderr flood line\n"), 1024)
			for n := 0; n < floodBytes; n += len(line) {
				_, _ = os.Stderr.Write(line)
			}
		}()
	}
	_, _ = os.Stdout.Write(stdout)
	wg.Wait()
}

// probeStdin returns how many bytes can be read from stdin within d.
func probeStdin(d time.Duration) int {
	n := make(chan int, 1)
	go func() {
		c, _ := io.Copy(io.Discard, os.Stdin)
		n <- int(c)
	}()
	select {
	case c := <-n:
		return c
	case <-time.After(d):
		return 0
	}
}

// nextAttempt increments the run counter under a file lock and returns the
// new value.
func nextAttempt(path string) int {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		fail("open counter: %v", err)
	}
	defer func() { _ = f.Close() }()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		fail("lock counter: %v", err)
	}
	data, err := io.ReadAll(f)
	if err != nil {
		fail("read counter: %v", err)
	}
	n := 0
	if s := strings.TrimSpace(string(data)); s != "" {
		if n, err = strconv.Atoi(s); err != nil {
			fail("parse counter %q: %v", s, err)
		}
	}
	n++
	if err := f.Truncate(0); err != nil {
		fail("truncate counter: %v", err)
	}
	if _, err := f.WriteAt([]byte(strconv.Itoa(n)), 0); err != nil {
		fail("write counter: %v", err)
	}
	return n
}

// record appends call to the call log as one line.
func record(path string, call hvscenario.Call) {
	line, err := json.Marshal(call)
	if err != nil {
		fail("marshal call: %v", err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		fail("open call log: %v", err)
	}
	defer func() { _ = f.Close() }()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		fail("lock call log: %v", err)
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		fail("write call log: %v", err)
	}
}

// fail reports a broken test setup. Exit code 99 is never used by a scenario,
// so tests can tell setup bugs from scripted failures.
func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "fake health-validation setup error: "+format+"\n", args...)
	os.Exit(99)
}
