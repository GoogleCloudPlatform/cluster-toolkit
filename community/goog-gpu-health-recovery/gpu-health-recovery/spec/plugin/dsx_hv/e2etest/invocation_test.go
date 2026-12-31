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

// Subprocess invocation contract tests.

package runnertest

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"community/goog-gpu-health-recovery/gpu-health-recovery/spec/plugin/dsx_hv/e2etest/hvscenario"
)

// TestInvocationArgv verifies that health-validation is called with exactly
// ["run", "--config", <file>], where the file is the check config next to
// the plugin binary.
func TestInvocationArgv(t *testing.T) {
	t.Parallel()
	f := healthyHV(t)
	plugin := stagePlugin(t, runOpts{hv: f})
	wantResponse(t, runPlugin(t, runOpts{bin: plugin, stdin: request()}))
	runs := f.runCalls()
	if len(runs) != 1 {
		t.Fatalf("run calls = %d, want 1", len(runs))
	}
	if want := []string{"run", "--config", filepath.Join(filepath.Dir(plugin), checkConfigName)}; !slices.Equal(runs[0].Args, want) {
		t.Errorf("health-validation argv = %q, want %q", runs[0].Args, want)
	}
	if other := f.callsOf(hvscenario.KindOther); len(other) != 0 {
		t.Errorf("unexpected health-validation calls: %+v", other)
	}
}

// TestInvocationVersionOncePerRun verifies that `version --short` is called
// once per plugin run, not once per attempt.
func TestInvocationVersionOncePerRun(t *testing.T) {
	skipIfShort(t)
	t.Parallel()
	for _, tc := range []struct {
		name     string
		attempts int
	}{
		{"1 attempt", 1},
		{"3 attempts", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := installFakeHV(t, "")
			var bs []hvscenario.Behavior
			for i := 1; i < tc.attempts; i++ {
				bs = append(bs, hvscenario.Behavior{ExitCode: 2})
			}
			f.attempts(append(bs, f.out(readTestdata(t, cleanFixture), 0))...)
			wantResponse(t, runPlugin(t, runOpts{stdin: request(), hv: f}))
			f.wantRuns(t, tc.attempts)
			vs := f.versionCalls()
			if len(vs) != 1 {
				t.Fatalf("version calls = %d, want 1", len(vs))
			}
			if want := []string{"version", "--short"}; !slices.Equal(vs[0].Args, want) {
				t.Errorf("version argv = %q, want %q", vs[0].Args, want)
			}
		})
	}
}

// TestInvocationNoShell verifies that the configured path is executed
// directly. The path has spaces and shell metacharacters, and
// health-validation's parent must be the plugin itself, not a shell.
func TestInvocationNoShell(t *testing.T) {
	t.Parallel()
	f := installFakeHV(t, "hv dir; $(touch pwned) `x` & 'q'")
	f.attempts(f.out(readTestdata(t, cleanFixture), 0))
	// A shell would run `touch pwned` in the plugin's working directory.
	cwd := t.TempDir()
	r := runPlugin(t, runOpts{stdin: request(), hv: f, dir: cwd})
	wantResponse(t, r)
	for _, c := range f.calls() {
		if c.PPID != r.pid {
			t.Errorf("%s call: parent PID = %d, want the plugin (%d); was a shell used?", c.Kind, c.PPID, r.pid)
		}
	}
	if _, err := os.Stat(filepath.Join(cwd, "pwned")); err == nil {
		t.Errorf("shell metacharacters in the configured path were interpreted")
	}
}

// TestInvocationWorkingDirectory verifies that the output does not depend on
// the working directory: "/", an unwritable directory, or a deleted one.
func TestInvocationWorkingDirectory(t *testing.T) {
	t.Parallel()
	f := healthyHV(t)
	base := runPlugin(t, runOpts{stdin: request(), hv: f, dir: t.TempDir()})
	wantResponse(t, base)

	unwritable := filepath.Join(t.TempDir(), "ro")
	if err := os.Mkdir(unwritable, 0o555); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(unwritable, 0o755) })

	for _, tc := range []struct{ name, dir string }{{"root", "/"}, {"unwritable", unwritable}} {
		t.Run(tc.name, func(t *testing.T) {
			r := runPlugin(t, runOpts{stdin: request(), hv: f, dir: tc.dir})
			wantResponse(t, r)
			if !bytes.Equal(r.stdout, base.stdout) {
				t.Errorf("stdout from cwd %s differs from the baseline run", tc.dir)
			}
		})
	}

	t.Run("deleted", func(t *testing.T) {
		// A shell removes its own working directory and then execs the plugin,
		// so the plugin starts with a deleted cwd.
		gone := filepath.Join(t.TempDir(), "gone")
		if err := os.Mkdir(gone, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		staged := stagePlugin(t, runOpts{hv: f})
		cmd := exec.Command("/bin/sh", "-c", `rmdir "$PWD" && exec "$0"`, staged)
		cmd.Dir = gone
		cmd.Stdin = bytes.NewReader(request())
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		cmd.Env = pluginEnv(runOpts{hv: f})
		if err := cmd.Run(); err != nil {
			t.Fatalf("plugin with deleted cwd: %v\nstderr:\n%s", err, stderr.String())
		}
		r := &result{stdout: stdout.Bytes(), stderr: stderr.Bytes()}
		checkOutput(t, r)
		wantResponse(t, r)
		if !bytes.Equal(r.stdout, base.stdout) {
			t.Errorf("stdout with a deleted cwd differs from the baseline run")
		}
	})
}

// TestInvocationEnvironmentInherited verifies that health-validation inherits
// the plugin's environment.
func TestInvocationEnvironmentInherited(t *testing.T) {
	t.Parallel()
	f := healthyHV(t)
	const probe = "NVHV_TEST_PROBE=inherited-1b2c3d"
	wantResponse(t, runPlugin(t, runOpts{stdin: request(), hv: f, env: []string{probe}}))
	for _, c := range f.calls() {
		if !slices.Contains(c.Env, probe) {
			t.Errorf("%s call: environment does not contain %q", c.Kind, probe)
		}
	}
}

// TestInvocationStdinNotConnected verifies that health-validation does not get
// the plugin's request stdin.
func TestInvocationStdinNotConnected(t *testing.T) {
	t.Parallel()
	f := healthyHV(t)
	wantResponse(t, runPlugin(t, runOpts{stdin: request(), hv: f}))
	for _, c := range f.calls() {
		if c.StdinBytes != 0 {
			t.Errorf("%s call: read %d bytes from stdin, want 0", c.Kind, c.StdinBytes)
		}
		if c.StdinTarget != "" && c.StdinTarget == c.ParentStdinTarget && strings.HasPrefix(c.StdinTarget, "pipe:") {
			t.Errorf("%s call: stdin %s is the plugin's request stdin", c.Kind, c.StdinTarget)
		}
	}
}

// TestInvocationStderrForwarded verifies that health-validation's stderr
// appears verbatim on the plugin's stderr.
func TestInvocationStderrForwarded(t *testing.T) {
	t.Parallel()
	f := installFakeHV(t, "")
	const text = "FAKE-HV-STDERR line 1 <&> 温度\nFAKE-HV-STDERR line 2\n"
	b := f.out(readTestdata(t, cleanFixture), 0)
	b.Stderr = text
	f.attempts(b)
	r := runPlugin(t, runOpts{stdin: request(), hv: f})
	wantResponse(t, r)
	if !bytes.Contains(r.stderr, []byte(text)) {
		t.Errorf("plugin stderr does not contain health-validation's stderr verbatim:\n%s", r.stderr)
	}
}
