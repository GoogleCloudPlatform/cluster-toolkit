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

package makefile_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

var pluginBins = []string{
	"dsx-hv-plugin",
	"gce-emergent-maintenance-plugin",
	"gce-report-faulty-plugin",
	"hold-node-plugin",
	"linux-os-reboot-plugin",
}

type installEnv struct {
	workDir      string
	makefilePath string
	buildDir     string
	destDir      string
	binDir       string
	pluginDir    string
	configDir    string
	stateDir     string
	logDir       string
	hvPath       string
	includeHV    bool
	binContent   string
}

func newInstallEnv(t *testing.T, withDESTDIR bool) installEnv {
	t.Helper()
	root := t.TempDir()
	env := installEnv{
		buildDir:   filepath.Join(root, "build"),
		binDir:     filepath.Join(root, "usr", "local", "bin"),
		pluginDir:  filepath.Join(root, "usr", "lib", "plugins"),
		configDir:  filepath.Join(root, "etc", "ghr"),
		stateDir:   filepath.Join(root, "var", "lib", "ghr"),
		logDir:     filepath.Join(root, "var", "log", "ghr"),
		hvPath:     filepath.Join(root, "usr", "local", "bin", "health-validation"),
		includeHV:  true,
		binContent: "#!/bin/sh\necho v1\n",
	}
	if withDESTDIR {
		env.destDir = filepath.Join(root, "out")
		env.binDir = "/usr/local/bin"
		env.pluginDir = "/usr/lib/gpu-health-recovery/plugins"
		env.configDir = "/etc/gpu-health-recovery"
		env.stateDir = "/var/lib/gpu-health-recovery"
		env.logDir = "/var/log/gpu-health-recovery"
		env.hvPath = "/usr/local/bin/health-validation"
	}
	return env
}

func (e installEnv) writeFakeBuilds(t *testing.T) {
	t.Helper()
	pluginsBuildDir := filepath.Join(e.buildDir, "plugins")
	if err := os.MkdirAll(pluginsBuildDir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", pluginsBuildDir, err)
	}
	writeExecutable(t, filepath.Join(e.buildDir, "gpu-health-recovery"), e.binContent)
	for _, bin := range pluginBins {
		writeExecutable(t, filepath.Join(pluginsBuildDir, bin), e.binContent)
	}
	if e.includeHV {
		writeExecutable(t, filepath.Join(e.buildDir, "health-validation"), e.binContent)
	}
}

func (e installEnv) runMake(t *testing.T, target string) (string, string, error) {
	t.Helper()
	var args []string
	if e.makefilePath != "" {
		args = append(args, "-f", e.makefilePath)
	}
	args = append(args,
		target,
		"BUILD_DIR="+e.buildDir,
		"DESTDIR="+e.destDir,
		"BIN_DIR="+e.binDir,
		"PLUGIN_DIR="+e.pluginDir,
		"CONFIG_DIR="+e.configDir,
		"STATE_DIR="+e.stateDir,
		"LOG_DIR="+e.logDir,
		"HEALTH_VALIDATION_PATH="+e.hvPath,
	)
	cmd := exec.Command("make", args...)
	if e.workDir != "" {
		cmd.Dir = e.workDir
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

func writeExecutable(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Errorf("%s mode = %04o, want %04o", path, got, want)
	}
}

func assertFileContent(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if string(got) != want {
		t.Errorf("%s content = %q, want %q", path, string(got), want)
	}
}

func readPluginConfigPath(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var cfg map[string]string
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatalf("unmarshal %s: %v", path, err)
	}
	return cfg["health_validation_path"]
}

func assertBackupCount(t *testing.T, configDir string, want int) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(configDir, "health_recovery_spec.yaml.bak.*"))
	if err != nil {
		t.Fatalf("glob backups: %v", err)
	}
	if len(matches) != want {
		t.Fatalf("backup count = %d (%v), want %d", len(matches), matches, want)
	}
	return matches
}

func copyRepoConfigSources(t *testing.T, dstRoot string) {
	t.Helper()
	sources := []string{
		filepath.Join("spec", "config", "health_recovery_spec.yaml"),
		filepath.Join("engine", "cmd", "gpu_health_recovery", "cloud_config.json"),
		filepath.Join("spec", "plugin", "dsx_hv", "dsx-hv-plugin.health-validation.yaml"),
	}
	for _, rel := range sources {
		data, err := os.ReadFile(rel)
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		dst := filepath.Join(dstRoot, rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(dst), err)
		}
		if err := os.WriteFile(dst, data, 0o644); err != nil {
			t.Fatalf("write %s: %v", dst, err)
		}
	}
}

func TestMakefileInstallDESTDIR(t *testing.T) {
	for _, tc := range []struct {
		target    string
		includeHV bool
	}{
		{target: "install", includeHV: false},
		{target: "install-all", includeHV: true},
	} {
		t.Run(tc.target, func(t *testing.T) {
			env := newInstallEnv(t, true)
			env.includeHV = tc.includeHV
			env.writeFakeBuilds(t)

			_, stderr, err := env.runMake(t, tc.target)
			if err != nil {
				t.Fatalf("make %s DESTDIR failed: %v\nstderr:\n%s", tc.target, err, stderr)
			}

			binDir := filepath.Join(env.destDir, env.binDir)
			pluginDir := filepath.Join(env.destDir, env.pluginDir)
			configDir := filepath.Join(env.destDir, env.configDir)
			stateDir := filepath.Join(env.destDir, env.stateDir)
			logDir := filepath.Join(env.destDir, env.logDir)

			assertMode(t, filepath.Join(binDir, "gpu-health-recovery"), 0o755)
			if tc.includeHV {
				assertMode(t, filepath.Join(env.destDir, env.hvPath), 0o755)
			}
			for _, bin := range pluginBins {
				assertMode(t, filepath.Join(pluginDir, bin), 0o755)
			}
			assertMode(t, filepath.Join(configDir, "health_recovery_spec.yaml"), 0o644)
			assertMode(t, filepath.Join(configDir, "cloud_config.json"), 0o644)
			assertMode(t, filepath.Join(pluginDir, "dsx-hv-plugin.health-validation.yaml"), 0o644)
			assertMode(t, filepath.Join(pluginDir, "dsx-hv-plugin.config.json"), 0o644)
			assertMode(t, stateDir, 0o700)
			assertMode(t, logDir, 0o700)

			if got := readPluginConfigPath(t, filepath.Join(pluginDir, "dsx-hv-plugin.config.json")); got != env.hvPath {
				t.Errorf("health_validation_path = %q, want %q", got, env.hvPath)
			}
		})
	}
}

func TestMakefileInstallAllAndUpgrade(t *testing.T) {
	for _, target := range []string{"install-all", "upgrade"} {
		t.Run(target, func(t *testing.T) {
			env := newInstallEnv(t, false)
			env.writeFakeBuilds(t)

			_, stderr, err := env.runMake(t, target)
			if err != nil {
				t.Fatalf("make %s failed: %v\nstderr:\n%s", target, err, stderr)
			}

			assertMode(t, filepath.Join(env.binDir, "gpu-health-recovery"), 0o755)
			assertMode(t, env.hvPath, 0o755)
			for _, bin := range pluginBins {
				assertMode(t, filepath.Join(env.pluginDir, bin), 0o755)
			}
			assertMode(t, filepath.Join(env.configDir, "health_recovery_spec.yaml"), 0o644)
			assertMode(t, filepath.Join(env.configDir, "cloud_config.json"), 0o644)
			assertMode(t, filepath.Join(env.pluginDir, "dsx-hv-plugin.health-validation.yaml"), 0o644)
			assertMode(t, filepath.Join(env.pluginDir, "dsx-hv-plugin.config.json"), 0o644)
		})
	}
}

func TestMakefileInstallAllPreflightFailsBeforeMutating(t *testing.T) {
	env := newInstallEnv(t, false)
	env.writeFakeBuilds(t)

	if _, stderr, err := env.runMake(t, "install-all"); err != nil {
		t.Fatalf("initial make install-all failed: %v\nstderr:\n%s", err, stderr)
	}

	// Stage a new build missing health-validation; install-all must fail
	// before overwriting the previously installed v1 engine binary.
	env.buildDir = filepath.Join(t.TempDir(), "build-v2")
	env.binContent = "#!/bin/sh\necho v2\n"
	env.includeHV = false
	env.writeFakeBuilds(t)

	_, stderr, err := env.runMake(t, "install-all")
	if err == nil {
		t.Fatalf("expected make install-all to fail when health-validation is missing")
	}
	if !strings.Contains(stderr, "health-validation") {
		t.Errorf("stderr = %q, want mention of missing health-validation", stderr)
	}
	assertFileContent(t, filepath.Join(env.binDir, "gpu-health-recovery"), "#!/bin/sh\necho v1\n")
}

func TestMakefileUnreadableConfigSourceFailsBeforeMutating(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file read permissions")
	}
	absMakefile, err := filepath.Abs("Makefile")
	if err != nil {
		t.Fatalf("abs Makefile: %v", err)
	}
	srcCopy := t.TempDir()
	copyRepoConfigSources(t, srcCopy)

	env := newInstallEnv(t, false)
	env.workDir = srcCopy
	env.makefilePath = absMakefile
	env.writeFakeBuilds(t)

	if _, stderr, err := env.runMake(t, "install-all"); err != nil {
		t.Fatalf("initial make install-all failed: %v\nstderr:\n%s", err, stderr)
	}

	// Make cloud_config.json unreadable and attempt a v2 upgrade.
	cloudCfg := filepath.Join(srcCopy, "engine", "cmd", "gpu_health_recovery", "cloud_config.json")
	if err := os.Chmod(cloudCfg, 0o000); err != nil {
		t.Fatalf("chmod cloud_config.json: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(cloudCfg, 0o644) })

	env.buildDir = filepath.Join(t.TempDir(), "build-v2")
	env.binContent = "#!/bin/sh\necho v2\n"
	env.writeFakeBuilds(t)

	_, stderr, err := env.runMake(t, "install-all")
	if err == nil {
		t.Fatalf("expected make install-all to fail on unreadable cloud_config.json")
	}
	if !strings.Contains(stderr, "cloud_config.json") {
		t.Errorf("stderr = %q, want mention of unreadable cloud_config.json", stderr)
	}

	assertFileContent(t, filepath.Join(env.binDir, "gpu-health-recovery"), "#!/bin/sh\necho v1\n")
	assertFileContent(t, filepath.Join(env.pluginDir, "dsx-hv-plugin"), "#!/bin/sh\necho v1\n")
	assertFileContent(t, env.hvPath, "#!/bin/sh\necho v1\n")
}

func TestMakefileSpecBackupOnDiff(t *testing.T) {
	env := newInstallEnv(t, false)
	env.writeFakeBuilds(t)

	// Fresh install: no backup.
	if _, stderr, err := env.runMake(t, "install"); err != nil {
		t.Fatalf("first install failed: %v\nstderr:\n%s", err, stderr)
	}
	assertBackupCount(t, env.configDir, 0)

	// Identical reinstall: still no backup.
	if _, stderr, err := env.runMake(t, "install"); err != nil {
		t.Fatalf("identical reinstall failed: %v\nstderr:\n%s", err, stderr)
	}
	assertBackupCount(t, env.configDir, 0)

	// Customize installed spec and reinstall: previous copy must be backed up.
	specPath := filepath.Join(env.configDir, "health_recovery_spec.yaml")
	custom := "# custom threshold override\n"
	if err := os.WriteFile(specPath, []byte(custom), 0o644); err != nil {
		t.Fatalf("customize spec: %v", err)
	}

	_, stderr, err := env.runMake(t, "install")
	if err != nil {
		t.Fatalf("reinstall after custom spec failed: %v\nstderr:\n%s", err, stderr)
	}
	if !strings.Contains(stderr, "Backed up existing") || !strings.Contains(stderr, "diff -u") {
		t.Errorf("stderr = %q, want backup and diff -u notice", stderr)
	}

	backups := assertBackupCount(t, env.configDir, 1)
	assertFileContent(t, backups[0], custom)

	shipped, err := os.ReadFile(filepath.Join("spec", "config", "health_recovery_spec.yaml"))
	if err != nil {
		t.Fatalf("read shipped spec: %v", err)
	}
	installed, err := os.ReadFile(specPath)
	if err != nil {
		t.Fatalf("read installed spec: %v", err)
	}
	if !bytes.Equal(installed, shipped) {
		t.Errorf("installed spec does not match shipped spec after backup-and-replace")
	}
}

func TestMakefilePluginConfigDrift(t *testing.T) {
	env := newInstallEnv(t, false)
	oldHV := filepath.Join(t.TempDir(), "old", "health-validation")
	newHV := filepath.Join(t.TempDir(), "new", "health-validation")
	env.hvPath = oldHV
	env.writeFakeBuilds(t)

	if _, stderr, err := env.runMake(t, "install-all"); err != nil {
		t.Fatalf("initial install-all failed: %v\nstderr:\n%s", err, stderr)
	}

	// Stage v2 builds and run install-all with a different HEALTH_VALIDATION_PATH:
	// install-all must fail naming both paths and leave v1 binaries untouched.
	env.buildDir = filepath.Join(t.TempDir(), "build-v2")
	env.binContent = "#!/bin/sh\necho v2\n"
	env.hvPath = newHV
	env.writeFakeBuilds(t)

	_, stderr, err := env.runMake(t, "install-all")
	if err == nil {
		t.Fatalf("expected make install-all to fail when plugin config points elsewhere")
	}
	wantPaths := fmt.Sprintf("points to %s, but HEALTH_VALIDATION_PATH is %s", oldHV, newHV)
	if !strings.Contains(stderr, wantPaths) {
		t.Errorf("stderr = %q, want both paths %q", stderr, wantPaths)
	}
	assertFileContent(t, filepath.Join(env.binDir, "gpu-health-recovery"), "#!/bin/sh\necho v1\n")
	assertFileContent(t, oldHV, "#!/bin/sh\necho v1\n")
	if _, statErr := os.Stat(newHV); !os.IsNotExist(statErr) {
		t.Errorf("newHV %s should not be created when install-all fails on drift", newHV)
	}

	// Plain install and install-dsx-hv keep warning-only behavior and leave config intact.
	for _, target := range []string{"install", "install-dsx-hv"} {
		_, stderr, err = env.runMake(t, target)
		if err != nil {
			t.Fatalf("make %s failed: %v\nstderr:\n%s", target, err, stderr)
		}
		if count := strings.Count(stderr, "Warning:"); count != 1 || !strings.Contains(stderr, wantPaths) {
			t.Errorf("make %s stderr = %q, want 1 warning naming both paths", target, stderr)
		}
	}
	cfgPath := filepath.Join(env.pluginDir, "dsx-hv-plugin.config.json")
	if got := readPluginConfigPath(t, cfgPath); got != oldHV {
		t.Errorf("existing plugin config was overwritten: got %q, want %q", got, oldHV)
	}

	// Passing HEALTH_VALIDATION_PATH matching the config allows install-all cleanly with no warning.
	env.hvPath = oldHV
	_, stderr, err = env.runMake(t, "install-all")
	if err != nil {
		t.Fatalf("install-all with matching path failed: %v\nstderr:\n%s", err, stderr)
	}
	if strings.Contains(stderr, "Warning:") {
		t.Errorf("unexpected warning when paths match:\n%s", stderr)
	}
	assertFileContent(t, oldHV, "#!/bin/sh\necho v2\n")
}

func TestMakefileOpenJourneyWarning(t *testing.T) {
	env := newInstallEnv(t, false)
	env.writeFakeBuilds(t)

	// Without journey/, no open-journey warning.
	_, stderr, err := env.runMake(t, "install-all")
	if err != nil {
		t.Fatalf("install-all without journey failed: %v\nstderr:\n%s", err, stderr)
	}
	if strings.Contains(stderr, "open recovery journey") {
		t.Errorf("unexpected open-journey warning:\n%s", stderr)
	}

	// With an open journey directory, install-all prints a warning.
	journeyDir := filepath.Join(env.stateDir, "journey")
	if err := os.MkdirAll(journeyDir, 0o700); err != nil {
		t.Fatalf("mkdir journey: %v", err)
	}
	if err := os.WriteFile(filepath.Join(journeyDir, "detection_history.json"), []byte("{}"), 0o600); err != nil {
		t.Fatalf("write journey file: %v", err)
	}

	_, stderr, err = env.runMake(t, "install-all")
	if err != nil {
		t.Fatalf("install-all with open journey failed: %v\nstderr:\n%s", err, stderr)
	}
	if !strings.Contains(stderr, "open recovery journey") || !strings.Contains(stderr, journeyDir) {
		t.Errorf("stderr = %q, want open-journey warning naming %s", stderr, journeyDir)
	}
}
