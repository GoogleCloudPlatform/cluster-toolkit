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

// These tests run the real command, which reads the boot ID from /proc.
//go:build linux

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/engine"
)

// runArgs returns a run command line with --platform and explicit node
// identity flags set (so runs do not query the metadata server), followed by
// extra. A flag repeated in extra overrides the one set here.
func runArgs(extra ...string) []string {
	return append([]string{"run", "--platform=gb200", "--instance-name=test-node", "--zone=us-central1-a"}, extra...)
}

// TestRun_Report checks that a healthy run exits 0 and prints exactly one
// report to stdout, and that --verbose adds debug lines to stderr.
func TestRun_Report(t *testing.T) {
	tests := []struct {
		name      string
		flags     []string
		wantDebug bool
	}{
		{name: "default"},
		{name: "verbose", flags: []string{"--verbose"}, wantDebug: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			args := append(runArgs("--spec", writeSpec(t), "--state-dir", t.TempDir(), "--plugin-dir", pluginDir(t)), tc.flags...)
			var stdout, stderr bytes.Buffer
			if got := run(t.Context(), args, &stdout, &stderr); got != exitOK {
				t.Errorf("run(%q) = %d, want %d; stderr:\n%s", args, got, exitOK, &stderr)
			}
			// stdout must be one report and nothing else, so `run > report.json` works.
			dec := json.NewDecoder(&stdout)
			dec.DisallowUnknownFields()
			var report engine.SummaryReport
			if err := dec.Decode(&report); err != nil {
				t.Fatalf("run(%q) stdout is not a report: %v", args, err)
			}
			if dec.More() {
				t.Errorf("run(%q) wrote more than one JSON value to stdout", args)
			}
			if report.ReportType != engine.PassReport {
				t.Errorf("run(%q) report type = %q, want %q", args, report.ReportType, engine.PassReport)
			}
			if report.JourneyID == "" || report.Timestamp == "" {
				t.Errorf("run(%q) report has no journey ID or timestamp", args)
			}
			if gotDebug := strings.Contains(stderr.String(), "level=DEBUG"); gotDebug != tc.wantDebug {
				t.Errorf("run(%q) logged debug lines = %t, want %t", args, gotDebug, tc.wantDebug)
			}
		})
	}
}

// TestRun_Error checks that a failed run still prints JSON to stdout.
func TestRun_Error(t *testing.T) {
	// A file is in the way, so the state directory can't be created.
	notADir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notADir, nil, 0o600); err != nil {
		t.Fatalf("os.WriteFile(%s) = %v", notADir, err)
	}
	plugins := pluginDir(t)
	mds404 := startTestMDS(t, http.NotFound)
	unmapped := startAttrMDS(t, map[string]string{testMachineTypePath: "projects/123456789/machineTypes/a3-highgpu-8g\n"})
	unmappedConfig := writePlatformCloudConfig(t, unmapped.host())
	unmappedVariant := startAttrMDS(t, map[string]string{testMachineTypePath: "projects/123456789/machineTypes/a4x-highgpu-4g-nolssd\n"})
	unmappedVariantConfig := writePlatformCloudConfig(t, unmappedVariant.host())
	// This cloud config maps the a3-highgpu-8g the metadata server reports to
	// h100, which writeSpec's metadata.targetPlatform does not list.
	h100Bodies := goodLookupBodies()
	h100Bodies[testMachineTypePath] = "projects/123456789/machineTypes/a3-highgpu-8g\n"
	h100Config := writeTestFile(t, "cloud_config.json", `{"metadata_host": "`+startAttrMDS(t, h100Bodies).host()+`", "machine_type_platforms": {"a3-highgpu-8g": "h100"}}`)
	untouchedState := filepath.Join(t.TempDir(), "state")
	tests := []struct {
		name           string
		args           []string
		wantErrs       []string
		untouchedState string
	}{
		{name: "bad_state_dir", args: runArgs("--spec", writeSpec(t), "--state-dir", notADir, "--plugin-dir", plugins)},
		{name: "missing_spec", args: runArgs("--spec", filepath.Join(t.TempDir(), "missing.yaml"), "--state-dir", t.TempDir())},
		{name: "resume_without_journey", args: runArgs("--resume-after-recovery=reboot-os", "--spec", writeSpec(t), "--state-dir", t.TempDir(), "--plugin-dir", plugins), wantErrs: []string{engine.ErrNoOpenJourney.Error()}},
		{name: "platform_not_in_spec", args: runArgs("--platform=h100", "--spec", writeSpec(t), "--state-dir", t.TempDir(), "--plugin-dir", plugins), wantErrs: []string{"Config.Platform"}},
		// The recovery plugin is present, but the test plugin is missing, so
		// the run stops before any test.
		{name: "missing_plugin", args: runArgs("--spec", writeSpec(t), "--state-dir", t.TempDir(), "--plugin-dir", recoveryOnlyPluginDir(t)), wantErrs: []string{"test-plugin"}},
		{name: "mds_unavailable", args: []string{"run", "--platform=gb200", "--cloud-config=" + writeCloudConfig(t, mds404.host()), "--spec", writeSpec(t), "--state-dir", untouchedState, "--plugin-dir", plugins}, wantErrs: []string{"reading node identity:", "--instance-name"}, untouchedState: untouchedState},
		// Without --platform, the machine type lookup comes first and its
		// failure names every lookup flag.
		{name: "platform_mds_unavailable", args: []string{"run", "--cloud-config=" + writePlatformCloudConfig(t, mds404.host()), "--spec", writeSpec(t), "--state-dir", untouchedState, "--plugin-dir", plugins}, wantErrs: []string{"reading node identity:", "instance/machine-type returned HTTP 404", "; pass --platform, --instance-name, and --zone if"}, untouchedState: untouchedState},
		{name: "unmapped_machine_type", args: []string{"run", "--instance-name=test-node", "--zone=us-central1-a", "--cloud-config=" + unmappedConfig, "--spec", writeSpec(t), "--state-dir", untouchedState, "--plugin-dir", plugins}, wantErrs: []string{"resolving platform:", `machine type "a3-highgpu-8g"`, strconv.Quote(unmappedConfig), "; pass --platform"}, untouchedState: untouchedState},
		{name: "unmapped_machine_type_variant", args: []string{"run", "--instance-name=test-node", "--zone=us-central1-a", "--cloud-config=" + unmappedVariantConfig, "--spec", writeSpec(t), "--state-dir", untouchedState, "--plugin-dir", plugins}, wantErrs: []string{"resolving platform:", `machine type "a4x-highgpu-4g-nolssd"`, strconv.Quote(unmappedVariantConfig), "; pass --platform"}, untouchedState: untouchedState},
		// TestMain leaves nothing at the default cloud config path.
		{name: "platform_omitted_without_cloud_config", args: []string{"run", "--instance-name=test-node", "--zone=us-central1-a", "--spec", writeSpec(t), "--state-dir", untouchedState, "--plugin-dir", plugins}, wantErrs: []string{"invalid cloud config:", "no such file or directory; pass --platform"}, untouchedState: untouchedState},
		// The platform resolved from the metadata server reaches engine.New,
		// which rejects it before it touches <state-dir>.
		{name: "resolved_platform_not_in_spec", args: []string{"run", "--cloud-config=" + h100Config, "--spec", writeSpec(t), "--state-dir", untouchedState, "--plugin-dir", plugins}, wantErrs: []string{`unsupported Config.Platform "h100"`}, untouchedState: untouchedState},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if got := run(t.Context(), tc.args, &stdout, &stderr); got != exitErr {
				t.Errorf("run(%q) = %d, want %d", tc.args, got, exitErr)
			}
			var out map[string]string
			if err := json.Unmarshal(stdout.Bytes(), &out); err != nil || out["error"] == "" {
				t.Fatalf("run(%q) stdout = %q, want {\"error\": ...}", tc.args, &stdout)
			}
			for _, want := range tc.wantErrs {
				if !strings.Contains(out["error"], want) {
					t.Errorf("run(%q) stdout error = %q, want it to contain %q", tc.args, out["error"], want)
				}
			}
			if !strings.Contains(stderr.String(), "health check did not complete") {
				t.Errorf("run(%q) stderr = %q, want health check did not complete log", tc.args, &stderr)
			}
			if tc.untouchedState != "" {
				if _, err := os.Stat(tc.untouchedState); !os.IsNotExist(err) {
					t.Errorf("os.Stat(%s) = %v, want os.ErrNotExist", tc.untouchedState, err)
				}
			}
		})
	}
}

// TestRun_FlagValues checks that the run uses the platform and node identity
// flags as given, except that it lowercases --platform, and that it logs the
// project number only when --project-number is given.
func TestRun_FlagValues(t *testing.T) {
	tests := []struct {
		name              string
		flag              string
		wantLog           string
		wantProjectNumber bool // Whether the log has a project_number attribute.
	}{
		{name: "platform", flag: "--platform=gb300", wantLog: "platform=gb300"},
		{name: "platform_lowercased", flag: "--platform=GB300", wantLog: "platform=gb300"},
		{name: "instance_name", flag: "--instance-name=node-1", wantLog: "instance_name=node-1"},
		{name: "zone", flag: "--zone=us-west1-b", wantLog: "zone=us-west1-b"},
		{name: "project_number", flag: "--project-number=123456789", wantLog: "project_number=123456789", wantProjectNumber: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			args := runArgs("--spec", writeSpec(t), "--state-dir", t.TempDir(), "--plugin-dir", pluginDir(t), tc.flag)
			var stdout, stderr bytes.Buffer
			if got := run(t.Context(), args, &stdout, &stderr); got != exitOK || !strings.Contains(stderr.String(), tc.wantLog) {
				t.Errorf("run(%q) = %d, want %d with %q logged; stderr:\n%s", args, got, exitOK, tc.wantLog, &stderr)
			}
			if got := strings.Contains(stderr.String(), "project_number="); got != tc.wantProjectNumber {
				t.Errorf("run(%q) logged project_number = %t, want %t; stderr:\n%s", args, got, tc.wantProjectNumber, &stderr)
			}
		})
	}
}

// TestRun_NodeIdentityInRecoveryRequest checks that --instance-name and --zone
// reach the recovery plugin request unchanged, for both zone forms, and
// --project-number only when it is given.
func TestRun_NodeIdentityInRecoveryRequest(t *testing.T) {
	tests := []struct {
		name          string
		instanceName  string
		zone          string
		projectNumber string
	}{
		{name: "bare_zone", instanceName: "a4x-node-01", zone: "us-west1-b"},
		{name: "zone_path", instanceName: "a4x-node-02", zone: "projects/123456789/zones/us-central1-a"},
		{name: "project_number", instanceName: "a" + strings.Repeat("0", 62), zone: "us-central1-a", projectNumber: "123456789"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir, requestFile := unhealthyPluginDir(t)
			args := runArgs("--spec", writeSpec(t), "--state-dir", t.TempDir(), "--plugin-dir", dir, "--log-dir", t.TempDir(),
				"--instance-name="+tc.instanceName, "--zone="+tc.zone)
			if tc.projectNumber != "" {
				args = append(args, "--project-number="+tc.projectNumber)
			}
			var stdout, stderr bytes.Buffer
			if got := run(t.Context(), args, &stdout, &stderr); got != exitOK {
				t.Fatalf("run(%q) = %d, want %d; stderr:\n%s", args, got, exitOK, &stderr)
			}
			inst, zone, proj, data := readRecoveryRequestNode(t, requestFile)
			if inst != tc.instanceName || zone != tc.zone || proj != tc.projectNumber {
				t.Errorf("run(%q) sent the recovery plugin instance_name %q, zone %q and project_number %q, want %q, %q and %q", args, inst, zone, proj, tc.instanceName, tc.zone, tc.projectNumber)
			}
			// The request has no project_number key when the flag is not given.
			wantKey := tc.projectNumber != ""
			if gotKey := bytes.Contains(data, []byte(`"project_number"`)); gotKey != wantKey {
				t.Errorf("run(%q) recovery plugin request has a project_number key = %t, want %t; request:\n%s", args, gotKey, wantKey, data)
			}
		})
	}
}

// TestRun_UsageErrors checks that a bad command line exits 1, says why on
// stderr, and prints nothing to stdout.
func TestRun_UsageErrors(t *testing.T) {
	tests := []struct {
		args       []string
		wantStderr string
	}{
		{args: nil, wantStderr: "usage:"},
		{args: []string{"fix"}, wantStderr: `unknown command "fix"`},
		{args: runArgs("--bogus"), wantStderr: "bogus"},
		{args: runArgs("extra"), wantStderr: `unexpected argument "extra"`},
		{args: runArgs("--resume-after-recovery="), wantStderr: "--resume-after-recovery needs an action"},
		{args: []string{"run", "--platform="}, wantStderr: "--platform needs a value"},
		{args: runArgs("--platform="), wantStderr: "--platform needs a value"},
		{args: runArgs("--instance-name="), wantStderr: "--instance-name needs a value"},
		{args: runArgs("--zone="), wantStderr: "--zone needs a value"},
		{args: runArgs("--cloud-config="), wantStderr: "--cloud-config needs a value"},
		{args: []string{"run", "--platform=gb200", "--cloud-config="}, wantStderr: "--cloud-config needs a value"},
		// metadata_host is configured via --cloud-config, not as a CLI flag.
		{args: runArgs("--metadata-host=127.0.0.1"), wantStderr: "flag provided but not defined: -metadata-host"},
		{args: runArgs("--instance-name=Node_1"), wantStderr: `--instance-name "Node_1" is not a GCE instance name`},
		{args: runArgs("--instance-name=node-1.example.com"), wantStderr: `--instance-name "node-1.example.com" is not a GCE instance name`},
		{args: runArgs("--instance-name=node-1 "), wantStderr: `--instance-name "node-1 " is not a GCE instance name`},
		{args: runArgs("--instance-name=1node"), wantStderr: `--instance-name "1node" is not a GCE instance name`},
		{args: runArgs("--instance-name=node-"), wantStderr: `--instance-name "node-" is not a GCE instance name`},
		// 64 characters, one more than a name may have.
		{args: runArgs("--instance-name=a" + strings.Repeat("0", 63)), wantStderr: "is not a GCE instance name"},
		{args: runArgs("--instance-name=node-1\n"), wantStderr: `--instance-name "node-1\n" is not a GCE instance name`},
		{args: runArgs("--zone=US-CENTRAL1-A"), wantStderr: `--zone "US-CENTRAL1-A" is not a GCE zone`},
		{args: runArgs("--zone=projects/invalid"), wantStderr: `--zone "projects/invalid" is not a GCE zone`},
		{args: runArgs("--zone=projects/123/zones/us-central1-a/"), wantStderr: `--zone "projects/123/zones/us-central1-a/" is not a GCE zone`},
		{args: runArgs("--zone=projects/1/zones/us-central1-a\n"), wantStderr: `--zone "projects/1/zones/us-central1-a\n" is not a GCE zone`},
		{args: runArgs("--zone=projects/" + strings.Repeat("a", 64) + "/zones/us-central1-a"), wantStderr: "is not a GCE zone"},
		{args: runArgs("--project-number="), wantStderr: "--project-number needs a value"},
		{args: runArgs("--project-number=0123"), wantStderr: `--project-number "0123" is not a project number`},
		{args: runArgs("--project-number=my-project"), wantStderr: `--project-number "my-project" is not a project number`},
	}
	for _, tc := range tests {
		var stdout, stderr bytes.Buffer
		if got := run(t.Context(), tc.args, &stdout, &stderr); got != exitErr {
			t.Errorf("run(%q) = %d, want %d", tc.args, got, exitErr)
		}
		if stdout.Len() != 0 {
			t.Errorf("run(%q) wrote %q to stdout, want nothing", tc.args, &stdout)
		}
		if !strings.Contains(stderr.String(), tc.wantStderr) {
			t.Errorf("run(%q) stderr = %q, want it to contain %q", tc.args, &stderr, tc.wantStderr)
		}
	}
}

// writeSpec writes a spec whose test names test-plugin and whose recovery
// action names recovery-plugin; pluginDir provides both.
func writeSpec(t *testing.T) string {
	t.Helper()
	const spec = `
apiVersion: healthrecovery.cloud.google.com/v1alpha1
kind: HealthRecoverySpec
metadata: {name: test-spec, specVersion: 1, targetPlatform: [gb200, gb300]}
testSuites: [{id: suite-a, tests: [test-a]}]
testRegistry:
  - id: test-a
    plugin: test-plugin
    args: [check]
    intrusiveness: PASSIVE
    checks:
      - id: check-a
        emittedValues: [{name: ok, type: boolean}]
        criteria: [{id: crit-a, signal: ok, operator: EQUAL, value: true}]
attributionRules: [{checkId: check-a, verdict: gpu_xid_79}]
recoveryActionRegistry: [{id: terminal, priority: 1, applicableEntity: NODE, plugin: recovery-plugin, lifecycle: TERMINAL_ESCALATION}]
verdictMappings: [{verdict: gpu_xid_79, recoveryActions: [terminal], validationSuite: suite-a}]
`
	path := filepath.Join(t.TempDir(), "spec.yaml")
	if err := os.WriteFile(path, []byte(spec), 0o600); err != nil {
		t.Fatalf("os.WriteFile(%s) = %v", path, err)
	}
	return path
}

// recoveryOnlyPluginDir returns a directory holding only recovery-plugin, so
// Recovery succeeds at startup while Detection sees test-plugin missing.
func recoveryOnlyPluginDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "recovery-plugin"), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

// pluginDir returns a directory holding both recovery-plugin and test-plugin
// (a script that reads its request and reports check-a as passing), so both
// engines resolve their plugins at startup and a healthy run finishes.
func pluginDir(t *testing.T) string {
	t.Helper()
	const script = `#!/bin/sh
cat >/dev/null
echo '{"schema_version":"v1","response":{"plugin_version":"1","raw_output":"","measurements":[{"check_id":"check-a","entity":{"node":{}},"values":{"ok":true},"messages":[]}]}}'
`
	dir := recoveryOnlyPluginDir(t)
	if err := os.WriteFile(filepath.Join(dir, "test-plugin"), []byte(script), 0o755); err != nil {
		t.Fatalf("os.WriteFile(test-plugin) = %v", err)
	}
	return dir
}

// unhealthyPluginDir returns a plugin directory where test-plugin fails
// check-a, so the run reaches Recovery, and recovery-plugin saves its request
// to requestFile.
func unhealthyPluginDir(t *testing.T) (dir, requestFile string) {
	t.Helper()
	dir = t.TempDir()
	requestFile = filepath.Join(t.TempDir(), "request.json")
	plugins := map[string]string{
		"test-plugin": `#!/bin/sh
cat >/dev/null
echo '{"schema_version":"v1","response":{"plugin_version":"1","raw_output":"","measurements":[{"check_id":"check-a","entity":{"node":{}},"values":{"ok":false},"messages":[]}]}}'
`,
		"recovery-plugin": "#!/bin/sh\ncat >'" + requestFile + "'\necho '{\"schema_version\":\"v1\",\"response\":{\"command\":\"echo recover\"}}'\n",
	}
	for name, script := range plugins {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
			t.Fatalf("os.WriteFile(%s) = %v", name, err)
		}
	}
	return dir, requestFile
}

// nonExecutablePluginDir is pluginDir with recovery-plugin present but mode 0644.
func nonExecutablePluginDir(t *testing.T) string {
	t.Helper()
	dir := pluginDir(t)
	if err := os.Chmod(filepath.Join(dir, "recovery-plugin"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestRun_PluginStartupCheck checks that plugins present under --plugin-dir
// let a healthy run through. A recovery plugin that is missing or not executable
// under --plugin-dir, or an explicitly empty --plugin-dir="", fails the run
// with exit 1 and an error naming the action and the plugin, before any
// engine runs (S7): the plugin directory is required and NewRecovery resolves
// every action's plugin at construction; main only passes the directory.
func TestRun_PluginStartupCheck(t *testing.T) {
	notExec := t.TempDir()
	if err := os.WriteFile(filepath.Join(notExec, "test-plugin"), []byte("#!/bin/sh\nexit 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name      string
		pluginDir string
		wantCode  int
		wantErr   string
	}{
		{name: "plugin_present", pluginDir: pluginDir(t), wantCode: exitOK},
		{name: "plugin_dir_explicitly_empty", pluginDir: "", wantCode: exitErr, wantErr: `action "terminal": plugin "recovery-plugin"`},
		{name: "plugin_missing", pluginDir: t.TempDir(), wantCode: exitErr, wantErr: `action "terminal": plugin "recovery-plugin"`},
		{name: "plugin_not_executable", pluginDir: nonExecutablePluginDir(t), wantCode: exitErr, wantErr: `action "terminal": plugin "recovery-plugin"`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			args := runArgs("--spec", writeSpec(t), "--state-dir", t.TempDir(), "--plugin-dir", tc.pluginDir, "--log-dir", t.TempDir())
			var stdout, stderr bytes.Buffer
			if got := run(t.Context(), args, &stdout, &stderr); got != tc.wantCode {
				t.Fatalf("run(%q) = %d, want %d; stdout:\n%s\nstderr:\n%s", args, got, tc.wantCode, &stdout, &stderr)
			}
			if tc.wantErr == "" {
				return
			}
			var out map[string]string
			if err := json.Unmarshal(stdout.Bytes(), &out); err != nil || !strings.Contains(out["error"], tc.wantErr) {
				t.Errorf("run(%q) stdout = %q, want {\"error\": ... %q ...}", args, &stdout, tc.wantErr)
			}
		})
	}
}

func writeSpecWithJourneyContext(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(writeSpec(t))
	if err != nil {
		t.Fatal(err)
	}
	spec := strings.Replace(
		string(b),
		"lifecycle: TERMINAL_ESCALATION}]",
		"lifecycle: TERMINAL_ESCALATION, requireJourneyContext: true}]",
		1,
	)
	path := filepath.Join(t.TempDir(), "spec_journey.yaml")
	if err := os.WriteFile(path, []byte(spec), 0o600); err != nil {
		t.Fatalf("os.WriteFile(%s) = %v", path, err)
	}
	return path
}

// TestRun_AutoCreatesLogDirOnlyWhenNeeded checks that a missing --log-dir is
// left absent on a healthy run and created lazily when a recovery action with
// requireJourneyContext: true executes.
func TestRun_AutoCreatesLogDirOnlyWhenNeeded(t *testing.T) {
	t.Run("healthy_run_does_not_create_missing_log_dir", func(t *testing.T) {
		missingParent := filepath.Join(t.TempDir(), "missing-parent")
		logDir := filepath.Join(missingParent, "logs")
		args := runArgs("--spec", writeSpecWithJourneyContext(t), "--state-dir", t.TempDir(), "--plugin-dir", pluginDir(t), "--log-dir", logDir)
		var stdout, stderr bytes.Buffer
		if got := run(t.Context(), args, &stdout, &stderr); got != exitOK {
			t.Fatalf("run(%q) = %d, want %d; stderr:\n%s", args, got, exitOK, &stderr)
		}
		if _, err := os.Stat(missingParent); !os.IsNotExist(err) {
			t.Errorf("stat(%s) err = %v, want os.ErrNotExist", missingParent, err)
		}
	})
	t.Run("escalation_creates_missing_log_dir_and_writes_journey_log", func(t *testing.T) {
		dir, requestFile := unhealthyPluginDir(t)
		logDir := filepath.Join(t.TempDir(), "missing-parent", "logs")
		args := runArgs("--spec", writeSpecWithJourneyContext(t), "--state-dir", t.TempDir(), "--plugin-dir", dir, "--log-dir", logDir)
		var stdout, stderr bytes.Buffer
		if got := run(t.Context(), args, &stdout, &stderr); got != exitOK {
			t.Fatalf("run(%q) = %d, want %d; stderr:\n%s", args, got, exitOK, &stderr)
		}
		var report engine.SummaryReport
		if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
			t.Fatalf("unmarshal report: %v", err)
		}
		wantDir := filepath.Join(logDir, "journey_logs", report.JourneyID)
		data, err := os.ReadFile(requestFile)
		if err != nil {
			t.Fatalf("reading plugin request: %v", err)
		}
		var env struct {
			Request struct {
				Journey struct {
					JourneyLogDir string `json:"journey_log_dir"`
				} `json:"journey"`
			} `json:"request"`
		}
		if err := json.Unmarshal(data, &env); err != nil {
			t.Fatalf("unmarshal plugin request: %v", err)
		}
		if env.Request.Journey.JourneyLogDir != wantDir {
			t.Errorf("journey_log_dir = %q, want %q", env.Request.Journey.JourneyLogDir, wantDir)
		}
		if _, err := os.Stat(filepath.Join(wantDir, "history_journey.json")); err != nil {
			t.Errorf("history_journey.json missing: %v", err)
		}
	})
}

func readRecoveryRequestNode(t *testing.T, requestFile string) (instanceName, zone, projectNumber string, raw []byte) {
	t.Helper()
	data, err := os.ReadFile(requestFile)
	if err != nil {
		t.Fatalf("reading recovery plugin request: %v", err)
	}
	var env struct {
		Request struct {
			Context struct {
				Node struct {
					InstanceName  string `json:"instance_name"`
					Zone          string `json:"zone"`
					ProjectNumber string `json:"project_number"`
				} `json:"node"`
			} `json:"context"`
		} `json:"request"`
	}
	if err := json.Unmarshal(data, &env); err != nil {
		t.Fatalf("unmarshal recovery request: %v", err)
	}
	n := env.Request.Context.Node
	return n.InstanceName, n.Zone, n.ProjectNumber, data
}

func TestRun_NodeIdentityFromMetadataServer(t *testing.T) {
	tests := []struct {
		name             string
		extraFlags       []string
		wantInstanceName string
		wantZone         string
		wantPaths        []string
		wantMDSLog       bool
	}{
		{
			name:             "both_omitted",
			wantInstanceName: "mds-node-01",
			wantZone:         "us-central1-a",
			wantPaths:        []string{"/computeMetadata/v1/instance/name", "/computeMetadata/v1/instance/zone"},
			wantMDSLog:       true,
		},
		{
			name:             "only_zone_from_mds",
			extraFlags:       []string{"--instance-name=flag-node-01"},
			wantInstanceName: "flag-node-01",
			wantZone:         "us-central1-a",
			wantPaths:        []string{"/computeMetadata/v1/instance/zone"},
			wantMDSLog:       true,
		},
		{
			name:             "both_explicit_skips_mds",
			extraFlags:       []string{"--instance-name=flag-node-01", "--zone=us-east1-b"},
			wantInstanceName: "flag-node-01",
			wantZone:         "us-east1-b",
			wantMDSLog:       false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mds := startIdentityMDS(t, "mds-node-01\n", "projects/123456789/zones/us-central1-a\n")
			dir, requestFile := unhealthyPluginDir(t)
			args := []string{
				"run",
				"--platform=gb200",
				"--cloud-config=" + writeCloudConfig(t, mds.host()),
				"--spec=" + writeSpec(t),
				"--state-dir=" + t.TempDir(),
				"--plugin-dir=" + dir,
				"--log-dir=" + t.TempDir(),
			}
			args = append(args, tc.extraFlags...)

			var stdout, stderr bytes.Buffer
			if got := run(t.Context(), args, &stdout, &stderr); got != exitOK {
				t.Fatalf("run(%q) = %d, want %d; stderr:\n%s", args, got, exitOK, &stderr)
			}
			var gotPaths []string
			for _, req := range mds.recorded() {
				gotPaths = append(gotPaths, req.path)
			}
			if !slices.Equal(gotPaths, tc.wantPaths) {
				t.Errorf("MDS paths = %q, want %q", gotPaths, tc.wantPaths)
			}
			if gotLog := strings.Contains(stderr.String(), "resolved node identity from metadata server"); gotLog != tc.wantMDSLog {
				t.Errorf("MDS log present = %t, want %t; stderr:\n%s", gotLog, tc.wantMDSLog, &stderr)
			}
			for _, wantLog := range []string{"starting run", "instance_name=" + tc.wantInstanceName, "zone=" + tc.wantZone} {
				if !strings.Contains(stderr.String(), wantLog) {
					t.Errorf("stderr missing %q; stderr:\n%s", wantLog, &stderr)
				}
			}
			inst, zone, proj, data := readRecoveryRequestNode(t, requestFile)
			if inst != tc.wantInstanceName || zone != tc.wantZone || proj != "" {
				t.Errorf("node = (%q, %q, %q), want (%q, %q, \"\")", inst, zone, proj, tc.wantInstanceName, tc.wantZone)
			}
			if bytes.Contains(data, []byte(`"project_number"`)) {
				t.Errorf("recovery request unexpectedly contains project_number key:\n%s", data)
			}
		})
	}
}

// TestRun_CloudConfig checks when a run reads the cloud config: never when
// --cloud-config is omitted and every lookup flag is given, always when
// --cloud-config is given, and otherwise only when something exists at the
// default path, except that a run without --platform needs a cloud config
// that sets machine_type_platforms. A cloud config that cannot be
// used fails the run with {"error": "invalid cloud config: ..."} on stdout
// before any metadata server request or <state-dir> change. A file named by
// --cloud-config that cannot be read or parsed asks for no flag, because the
// run reads it regardless.
func TestRun_CloudConfig(t *testing.T) {
	identityFlags := []string{"--instance-name=flag-node-01", "--zone=us-east1-b"}
	mdsPaths := []string{"/computeMetadata/v1/instance/name", "/computeMetadata/v1/instance/zone"}
	const all = "--platform, --instance-name, and --zone"
	tests := []struct {
		name string
		// At the default path: "valid" (metadata_host only), "platforms"
		// (also machine_type_platforms), "bad_platforms", "invalid",
		// "broken", or "" for nothing.
		defaultConfig string
		// The --cloud-config file: one of the above or "missing", or "" to
		// omit the flag.
		cloudConfig string
		noPlatform  bool     // Leave out --platform.
		flags       []string // Identity flags.
		wantPaths   []string // Metadata server requests of a run that succeeds.
		wantErr     string   // Reason of a run that fails; "" means the run succeeds.
		wantHint    string   // Flags a failed run asks for after "; pass ".
	}{
		{name: "omitted_with_identity_flags_reads_nothing", defaultConfig: "invalid", flags: identityFlags},
		{name: "omitted_without_identity_flags_reads_default", defaultConfig: "valid", wantPaths: mdsPaths},
		{name: "omitted_without_zone_invalid_default", defaultConfig: "invalid", flags: identityFlags[:1], wantErr: `scheme "https" is not supported`, wantHint: "--zone"},
		{name: "omitted_without_identity_flags_broken_default", defaultConfig: "broken", wantErr: "no such file or directory", wantHint: "--instance-name and --zone"},
		{name: "omitted_without_instance_name_bad_default_platforms", defaultConfig: "bad_platforms", flags: identityFlags[1:], wantErr: `key "a4x-highgpu-"`, wantHint: "--instance-name"},
		{name: "explicit_with_identity_flags_is_read", defaultConfig: "valid", cloudConfig: "invalid", flags: identityFlags, wantErr: `scheme "https" is not supported`},
		{name: "explicit_missing_with_identity_flags", cloudConfig: "missing", flags: identityFlags, wantErr: "no such file or directory"},
		{name: "explicit_missing_without_instance_name", cloudConfig: "missing", flags: identityFlags[1:], wantErr: "no such file or directory"},
		{name: "explicit_wins_over_default", defaultConfig: "invalid", cloudConfig: "valid", wantPaths: mdsPaths},
		{name: "explicit_with_identity_flags_makes_no_mds_requests", cloudConfig: "valid", flags: identityFlags},
		{name: "explicit_bad_platforms_with_lookup_flags", cloudConfig: "bad_platforms", flags: identityFlags, wantErr: `key "a4x-highgpu-"`},
		{name: "explicit_platforms_with_lookup_flags_makes_no_mds_requests", cloudConfig: "platforms", flags: identityFlags},
		// --platform omitted: the cloud config must exist and set
		// machine_type_platforms.
		{name: "omitted_without_platform_reads_default_platforms", defaultConfig: "platforms", noPlatform: true, flags: identityFlags, wantPaths: []string{testMachineTypePath}},
		{name: "omitted_without_platform_missing_default", noPlatform: true, flags: identityFlags, wantErr: "no such file or directory", wantHint: "--platform"},
		{name: "omitted_without_lookup_flags_missing_default", noPlatform: true, wantErr: "no such file or directory", wantHint: "--platform"},
		{name: "omitted_without_platform_default_without_platforms", defaultConfig: "valid", noPlatform: true, wantErr: "machine_type_platforms is required when --platform is omitted", wantHint: "--platform"},
		{name: "omitted_without_lookup_flags_invalid_default", defaultConfig: "invalid", noPlatform: true, wantErr: `scheme "https" is not supported`, wantHint: all},
		{name: "omitted_without_lookup_flags_broken_default", defaultConfig: "broken", noPlatform: true, wantErr: "no such file or directory", wantHint: all},
		{name: "explicit_platforms_without_platform", cloudConfig: "platforms", noPlatform: true, wantPaths: []string{testMachineTypePath, testNamePath, testZonePath}},
		{name: "explicit_without_platforms_without_platform", cloudConfig: "valid", noPlatform: true, flags: identityFlags, wantErr: "machine_type_platforms is required when --platform is omitted", wantHint: "--platform"},
		{name: "explicit_missing_without_lookup_flags", cloudConfig: "missing", noPlatform: true, wantErr: "no such file or directory"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mds := startAttrMDS(t, goodLookupBodies())
			configs := map[string]string{
				"":              filepath.Join(t.TempDir(), "nothing.json"),
				"valid":         writeCloudConfig(t, mds.host()),
				"platforms":     writePlatformCloudConfig(t, mds.host()),
				"bad_platforms": writeBadPlatformsCloudConfig(t),
				"invalid":       writeInvalidCloudConfig(t),
				"broken":        brokenSymlink(t),
				"missing":       filepath.Join(t.TempDir(), "missing.json"),
			}
			setDefaultCloudConfigPath(t, configs[tc.defaultConfig])
			read := configs[tc.defaultConfig]
			args := []string{"run"}
			if !tc.noPlatform {
				args = append(args, "--platform=gb200")
			}
			args = append(args, tc.flags...)
			if tc.cloudConfig != "" {
				read = configs[tc.cloudConfig]
				args = append(args, "--cloud-config="+read)
			}
			state := filepath.Join(t.TempDir(), "state")
			args = append(args, "--spec", writeSpec(t), "--state-dir", state, "--plugin-dir", pluginDir(t))

			var stdout, stderr bytes.Buffer
			code := run(t.Context(), args, &stdout, &stderr)
			if tc.wantErr == "" {
				if code != exitOK {
					t.Fatalf("run(%q) = %d, want %d; stderr:\n%s", args, code, exitOK, &stderr)
				}
				var gotPaths []string
				for _, req := range mds.recorded() {
					gotPaths = append(gotPaths, req.path)
				}
				if !slices.Equal(gotPaths, tc.wantPaths) {
					t.Errorf("run(%q) MDS paths = %q, want %q", args, gotPaths, tc.wantPaths)
				}
				return
			}
			checkCloudConfigRunError(t, args, code, &stdout, &stderr, read, tc.wantErr, tc.wantHint)
			if n := len(mds.recorded()); n != 0 {
				t.Errorf("run(%q) sent %d metadata server requests, want 0", args, n)
			}
			if _, err := os.Stat(state); !os.IsNotExist(err) {
				t.Errorf("os.Stat(%s) = %v, want os.ErrNotExist", state, err)
			}
		})
	}
}

// checkCloudConfigRunError checks a run that failed on the cloud config at
// path: exit 1, the cloud config error as {"error": ...} on stdout, ending
// with "; pass <hint>" when hint is not "", and the failure logged to
// stderr.
func checkCloudConfigRunError(t *testing.T, args []string, code int, stdout, stderr *bytes.Buffer, path, wantReason, hint string) {
	t.Helper()
	if code != exitErr {
		t.Errorf("run(%q) = %d, want %d", args, code, exitErr)
	}
	var out map[string]string
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("run(%q) stdout = %q, want {\"error\": ...}", args, stdout)
	}
	checkCloudConfigError(t, errors.New(out["error"]), path, wantReason, hint)
	if !strings.Contains(stderr.String(), "health check did not complete") {
		t.Errorf("run(%q) stderr = %q, want the health check did not complete log", args, stderr)
	}
}

// TestRun_UsageErrorsComeBeforeCloudConfig checks that a usage error, an
// explicitly empty --cloud-config="" among them, exits 1 with the reason and
// usage on stderr and nothing on stdout, before the run reads any cloud
// config, queries the metadata server, or touches <state-dir>.
func TestRun_UsageErrorsComeBeforeCloudConfig(t *testing.T) {
	tests := []struct {
		name          string
		flags         []string
		invalidConfig bool // Whether to add --cloud-config naming an invalid file.
		wantStderr    string
	}{
		// A run that took "" for the default path would read the valid default
		// cloud config and query the metadata server.
		{name: "empty_cloud_config", flags: []string{"--cloud-config="}, wantStderr: "--cloud-config needs a value"},
		// A run that read --cloud-config first would print its error on stdout.
		{name: "empty_platform", flags: []string{"--platform="}, invalidConfig: true, wantStderr: "--platform needs a value"},
		{name: "malformed_instance_name", flags: []string{"--instance-name=Bad_Name"}, invalidConfig: true, wantStderr: "is not a GCE instance name"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mds := startIdentityMDS(t, "mds-node-01\n", "projects/123456789/zones/us-central1-a\n")
			setDefaultCloudConfigPath(t, writeCloudConfig(t, mds.host()))
			state := filepath.Join(t.TempDir(), "state")
			args := append([]string{"run", "--platform=gb200", "--spec", writeSpec(t), "--state-dir", state, "--plugin-dir", pluginDir(t)}, tc.flags...)
			if tc.invalidConfig {
				args = append(args, "--cloud-config="+writeInvalidCloudConfig(t))
			}
			var stdout, stderr bytes.Buffer
			if got := run(t.Context(), args, &stdout, &stderr); got != exitErr {
				t.Errorf("run(%q) = %d, want %d", args, got, exitErr)
			}
			if stdout.Len() != 0 {
				t.Errorf("run(%q) wrote %q to stdout, want nothing", args, &stdout)
			}
			if !strings.Contains(stderr.String(), tc.wantStderr) || !strings.Contains(stderr.String(), "usage:") {
				t.Errorf("run(%q) stderr = %q, want %q and the usage text", args, &stderr, tc.wantStderr)
			}
			if n := len(mds.recorded()); n != 0 {
				t.Errorf("run(%q) sent %d metadata server requests, want 0", args, n)
			}
			if _, err := os.Stat(state); !os.IsNotExist(err) {
				t.Errorf("os.Stat(%s) = %v, want os.ErrNotExist", state, err)
			}
		})
	}
}

// TestRun_PlatformFromMetadataServer leaves out --platform, alone or with the
// identity flags. The run reads instance/machine-type from the metadata server
// the cloud config names, maps it through machine_type_platforms, and passes
// the platform to engine.New, which accepts it because the spec lists it. An
// explicit --platform skips instance/machine-type.
func TestRun_PlatformFromMetadataServer(t *testing.T) {
	identityFlags := []string{"--instance-name=flag-node-01", "--zone=us-east1-b"}
	tests := []struct {
		name         string
		flags        []string
		atDefault    bool   // Put the cloud config at the default path instead of passing --cloud-config.
		machineType  string // The bare machine type the metadata server reports.
		wantPlatform string
		wantPaths    []string
	}{
		{name: "all_omitted", machineType: "a4x-maxgpu-4g-metal", wantPlatform: "gb300", wantPaths: []string{testMachineTypePath, testNamePath, testZonePath}},
		{name: "only_platform_omitted", flags: identityFlags, machineType: "a4x-highgpu-4g", wantPlatform: "gb200", wantPaths: []string{testMachineTypePath}},
		{name: "only_platform_omitted_default_cloud_config", flags: identityFlags, atDefault: true, machineType: "a4x-highgpu-4g", wantPlatform: "gb200", wantPaths: []string{testMachineTypePath}},
		{name: "explicit_platform_skips_machine_type", flags: []string{"--platform=GB300"}, machineType: "a4x-highgpu-4g", wantPlatform: "gb300", wantPaths: []string{testNamePath, testZonePath}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			bodies := goodLookupBodies()
			bodies[testMachineTypePath] = "projects/123456789/machineTypes/" + tc.machineType + "\n"
			mds := startAttrMDS(t, bodies)
			config := writePlatformCloudConfig(t, mds.host())
			args := append([]string{"run", "--spec", writeSpec(t), "--state-dir", t.TempDir(), "--plugin-dir", pluginDir(t)}, tc.flags...)
			if tc.atDefault {
				setDefaultCloudConfigPath(t, config)
			} else {
				args = append(args, "--cloud-config="+config)
			}
			var stdout, stderr bytes.Buffer
			if got := run(t.Context(), args, &stdout, &stderr); got != exitOK {
				t.Fatalf("run(%q) = %d, want %d; stderr:\n%s", args, got, exitOK, &stderr)
			}
			var gotPaths []string
			for _, req := range mds.recorded() {
				gotPaths = append(gotPaths, req.path)
			}
			if !slices.Equal(gotPaths, tc.wantPaths) {
				t.Errorf("run(%q) MDS paths = %q, want %q", args, gotPaths, tc.wantPaths)
			}
			if want := `msg="starting run" platform=` + tc.wantPlatform + " "; !strings.Contains(stderr.String(), want) {
				t.Errorf("run(%q) stderr does not contain %q; stderr:\n%s", args, want, &stderr)
			}
		})
	}
}
