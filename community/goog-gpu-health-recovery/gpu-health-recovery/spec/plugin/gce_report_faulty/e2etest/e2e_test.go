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

// Golden end-to-end scenarios. Each compares the whole command, byte for
// byte, with a file in testdata/golden, which pins what the other tests
// compare by value: the order of the description's keys, its compact form
// and its escapes.

package e2etest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// wantGoldenCommand compares r's command with the golden file name.
//
// Two parts of the command have no fixed value: plugin_version is stamped at
// build time and log_path depends on the test's temporary directory. The
// goldens hold the placeholders <PLUGIN_VERSION> and <LOG_PATH> for them.
// logPath is the expected log_path, or "" for a golden without one.
func wantGoldenCommand(t *testing.T, r *result, name, logPath string) {
	t.Helper()
	c := wantCommand(t, r)
	data, err := os.ReadFile(repoFile(t, filepath.Join(goldenDir, name)))
	if err != nil {
		t.Fatalf("read golden %s: %v", name, err)
	}
	if !pluginVersionRE.MatchString(*c.Description.PluginVersion) {
		t.Errorf("plugin_version = %q, want a semantic version (a match for %s)", *c.Description.PluginVersion, pluginVersionRE)
	}
	want := strings.TrimSuffix(string(data), "\n")
	want = strings.ReplaceAll(want, "<PLUGIN_VERSION>", *c.Description.PluginVersion)
	want = strings.ReplaceAll(want, "<LOG_PATH>", logPath)
	if r.command != want {
		t.Errorf("command differs from golden %s\ngot:  %s\nwant: %s", name, r.command, want)
	}
}

// TestE2ECanonical checks the canonical request and command end to end, with
// the journey log packaged and the response's message naming the tarball.
func TestE2ECanonical(t *testing.T) {
	t.Parallel()
	log := defaultJourneyLog(t)

	r := run(t, canonicalRequest(log.dir))

	wantGoldenCommand(t, r, "e2e01_canonical.command.txt", log.tarball)
	// The expected response message, spelled out rather than built from the
	// harness's format.
	wantMessage(t, r, "The diagnostic log archive is saved on this node's local disk (path: "+log.tarball+"). Copy it to persistent storage before the host is repaired or replaced, and share it with Google Support for Root Cause Analysis (RCA).")
	log.wantPackaged(t)
}

// TestE2EFirstStepWithoutLog checks report-host-as-faulty as the first step
// of a ladder, with one failing check, no action taken, no diagnosis
// category and no journey log. The command has one --fault-reasons with
// BEHAVIOR_UNSPECIFIED, the description has neither
// recovery_actions_taken nor log_path, and the response has no message.
func TestE2EFirstStepWithoutLog(t *testing.T) {
	t.Parallel()
	req := requestWithoutLog()
	journey := journeyOf(req)
	journey[fieldFailures] = arr{failure("gpu_xid_79", nodeTarget, "Xid 79: GPU has fallen off the bus")}
	journey[fieldActionsTaken] = arr{}
	delete(journey, fieldDiagnosis)

	r := run(t, req)

	wantGoldenCommand(t, r, "e2e02_first_step_without_log.command.txt", "")
	wantMessage(t, r, "")
}

// TestE2EEscaping checks messages with the two characters the plugin escapes
// ("|" and "'") and with the characters JSON escapes.
func TestE2EEscaping(t *testing.T) {
	t.Parallel()
	req := requestWithoutLog()
	journey := journeyOf(req)
	journey[fieldFailures] = arr{
		failure("gpu_xid_79", nodeTarget, "it's a | pipe", `a "quoted" \ path`),
		failure("gpu_sensor_throttle", `{"gpu":{"bus_id":"0008:06:00","uuid":"GPU-3333","index":0}}`),
	}
	setCategories(req, "SILENT_DATA_CORRUPTION")

	r := run(t, req)

	wantGoldenCommand(t, r, "e2e03_escaping.command.txt", "")
}

// TestE2ENothingToReport checks that a request without failures produces the
// expected error envelope and leaves the journey log untouched.
func TestE2ENothingToReport(t *testing.T) {
	t.Parallel()
	log := defaultJourneyLog(t)
	req := canonicalRequest(log.dir)
	journeyOf(req)[fieldFailures] = arr{}

	r := run(t, req)

	wantReason(t, r, "journey.failures is empty: nothing to report")
	if got, want := normalizeJSON(t, string(r.stdout)), `{"error":{"reason":"journey.failures is empty: nothing to report"},"schema_version":"v1"}`; got != want {
		t.Errorf("stdout = %s, want %s", got, want)
	}
	log.wantUntouched(t)
}
