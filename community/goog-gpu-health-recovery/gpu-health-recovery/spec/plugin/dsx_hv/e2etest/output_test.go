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

// raw_output and version info, output contract, process behavior, and golden
// end-to-end tests. Response envelope validation, exit-code mapping,
// plugin_version format, and raw_output wrapper structure are also asserted on
// every run by runPlugin.

package runnertest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"community/goog-gpu-health-recovery/gpu-health-recovery/spec/plugin/dsx_hv/e2etest/hvscenario"
)

// ---------------------------------------------------------------------------
// raw_output and version info.

// TestRawOutputBaselines verifies raw_output wrapper fields, unmodified
// node_verdict embedding, and tool_info versions on both baselines.
func TestRawOutputBaselines(t *testing.T) {
	t.Parallel()
	forBaselines(t, func(t *testing.T, b baseline, r *result, resp *response, v verdict) {
		wantNodeVerdict(t, r, readTestdata(t, b.name))
		if r.raw.ToolInfo.CatalogVersion != fixtureCatalogVersion {
			t.Errorf("catalog_version = %q, want %q", r.raw.ToolInfo.CatalogVersion, fixtureCatalogVersion)
		}
		if r.raw.ToolInfo.BinaryVersion != fakeBinaryVersion {
			t.Errorf("binary_version = %q, want %q", r.raw.ToolInfo.BinaryVersion, fakeBinaryVersion)
		}
		if _, ok := responseFields(t, r)["tool_info"]; ok {
			t.Errorf("the response body has a tool_info field, want it only inside raw_output")
		}
		// Vendor evaluation fields, gpu_compute_apps and the skip reasons
		// survive in node_verdict.
		for _, k := range []string{`"severity_by_domain"`, `"overall_severity"`, `"gpu_compute_apps"`, `"SIGNAL_UNAVAILABLE_ARCHITECTURE"`, `"CHECK_DISABLED"`} {
			if !bytes.Contains(r.raw.NodeVerdict, []byte(k)) {
				t.Errorf("%s missing from raw_output.node_verdict", k)
			}
		}
	})
}

// ---------------------------------------------------------------------------
// Output contract and process behavior.

// TestPluginVersionNotHVVersion verifies that plugin_version is the plugin's
// own build-stamped version, not health-validation's.
func TestPluginVersionNotHVVersion(t *testing.T) {
	t.Parallel()
	f := healthyHV(t)
	resp := wantResponse(t, runPlugin(t, runOpts{stdin: request(), hv: f}))
	if strings.Contains(resp.PluginVersion, "0.4.0") || strings.Contains(resp.PluginVersion, "d2356c2") || strings.Contains(resp.PluginVersion, "health-validation") {
		t.Errorf("plugin_version = %q, want the plugin's own version, not health-validation's", resp.PluginVersion)
	}
}

// TestStderrContent verifies that stderr carries the ignored-params and
// ignored-args notes, health-validation's stderr, and the per-attempt retry
// log.
func TestStderrContent(t *testing.T) {
	skipIfShort(t)
	t.Parallel()
	f := installFakeHV(t, "")
	const hvStderr = "FAKE-HV kernel diagnostic line\n"
	f.attempts(hvscenario.Behavior{ExitCode: 37, Stderr: hvStderr}, f.out(readTestdata(t, cleanFixture), 0))
	r := runPlugin(t, runOpts{
		stdin: []byte(paramsExtraRequest),
		args:  []string{"--stray-flag"},
		hv:    f,
	})
	wantResponse(t, r)
	if !strings.Contains(string(r.stderr), hvStderr) {
		t.Errorf("stderr is missing forwarded health-validation stderr (%q):\n%s", hvStderr, r.stderr)
	}
	wantIgnoredNote(t, r, "ignored params note", "foo", "param")
	wantIgnoredNote(t, r, "ignored argv note", "--stray-flag", "arg")
	wantAttemptLog(t, r, 1, 37)
}

// TestHighVolumeOutput verifies that flooding stdout and stderr concurrently
// does not deadlock the plugin.
func TestHighVolumeOutput(t *testing.T) {
	t.Parallel()
	v := cleanVerdict(t)
	v["padding_for_volume_test"] = strings.Repeat("p", 4<<20)
	stdout := v.json(t)
	f := installFakeHV(t, "")
	b := f.out(stdout, 0)
	b.FloodStderrBytes = 8 << 20
	f.attempts(b)
	r := runPlugin(t, runOpts{stdin: request(), hv: f, limit: 30 * time.Second})
	resp := wantResponse(t, r)
	f.wantRuns(t, 1)
	if len(resp.Measurements) != cleanMeasurements {
		t.Errorf("measurements = %d, want %d", len(resp.Measurements), cleanMeasurements)
	}
	wantNodeVerdict(t, r, stdout)
}

// TestNullMapsNoPanic verifies that null maps in the clean baseline never
// cause a panic or stack trace (also checked on every run by runPlugin).
func TestNullMapsNoPanic(t *testing.T) {
	t.Parallel()
	f := healthyHV(t)
	r := runPlugin(t, runOpts{stdin: request(), hv: f})
	wantResponse(t, r)
	for _, s := range []string{"panic", "goroutine", "nil map", "runtime error"} {
		if bytes.Contains(r.stdout, []byte(s)) || bytes.Contains(r.stderr, []byte(s)) {
			t.Errorf("plugin output contains %q", s)
		}
	}
}

// TestDeterminism verifies that the same input produces byte-identical stdout.
func TestDeterminism(t *testing.T) {
	t.Parallel()
	for _, b := range baselines {
		t.Run(b.name, func(t *testing.T) {
			t.Parallel()
			f := installFakeHV(t, "")
			f.attempts(f.out(readTestdata(t, b.name), b.exit))
			first := runPlugin(t, runOpts{stdin: request(), hv: f})
			for i := 0; i < 2; i++ {
				again := runPlugin(t, runOpts{stdin: request(), hv: f})
				if !bytes.Equal(first.stdout, again.stdout) {
					t.Errorf("run %d stdout differs from run 1", i+2)
				}
			}
		})
	}
}

// snapshot lists every file under dirs with its size, mode and mtime.
func snapshot(t *testing.T, dirs ...string) map[string]string {
	t.Helper()
	s := map[string]string{}
	for _, d := range dirs {
		_ = filepath.WalkDir(d, func(p string, e fs.DirEntry, err error) error {
			if err != nil {
				s[p] = "error: " + err.Error()
				return nil
			}
			info, err := e.Info()
			if err != nil {
				s[p] = "error: " + err.Error()
				return nil
			}
			s[p] = fmt.Sprintf("%v %d %d", info.Mode(), info.Size(), info.ModTime().UnixNano())
			return nil
		})
	}
	return s
}

// TestStateless verifies that a run creates or modifies no files (cwd, the
// plugin's own directory, TMPDIR), and sequential runs do not leak state.
func TestStateless(t *testing.T) {
	t.Parallel()
	hv := installFakeHV(t, "hv")
	hv.attempts(hv.out(readTestdata(t, allFailFixture), 1))

	plugin := stagePlugin(t, runOpts{hv: hv})
	pluginDir := filepath.Dir(plugin)
	cwd := t.TempDir()
	tmp := t.TempDir()

	before := snapshot(t, pluginDir, cwd, tmp)
	env := []string{"TMPDIR=" + tmp}
	r1 := runPlugin(t, runOpts{bin: plugin, stdin: request(), dir: cwd, env: env})
	hv.attempts(hv.out(readTestdata(t, cleanFixture), 0))
	r2 := runPlugin(t, runOpts{bin: plugin, stdin: request(), dir: cwd, env: env})
	after := snapshot(t, pluginDir, cwd, tmp)

	var changed []string
	for p, v := range after {
		if before[p] != v {
			changed = append(changed, p)
		}
	}
	for p := range before {
		if _, ok := after[p]; !ok {
			changed = append(changed, p)
		}
	}
	sort.Strings(changed)
	if len(changed) > 0 {
		t.Errorf("plugin created, modified or removed files: %q", changed)
	}
	wantResponse(t, r1)
	resp := wantResponse(t, r2)
	// No state from the all-fail run leaks into the clean run.
	if r2.raw.ToolInfo.CatalogVersion != fixtureCatalogVersion {
		t.Errorf("second run catalog_version = %q, want %q", r2.raw.ToolInfo.CatalogVersion, fixtureCatalogVersion)
	}
	wantValues(t, one(t, resp, "rdma_linkflap_fatal"), `{"max_outage_seconds": 0}`)
	for _, m := range resp.Measurements {
		if len(m.Messages) != 0 {
			t.Errorf("second run %s has messages %q from the first run", m.CheckID, m.Messages)
			break
		}
	}
}

// TestNonRoot verifies that the plugin runs hermetically with the fake without
// root privileges.
func TestNonRoot(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("test is running as root")
	}
	f := healthyHV(t)
	wantResponse(t, runPlugin(t, runOpts{stdin: request(), hv: f}))
	f.wantRuns(t, 1)
}

// wantBoundedLine checks that s stays on one line and within the 200-char
// value cut plus framing.
func wantBoundedLine(t *testing.T, what, s string) {
	t.Helper()
	if strings.ContainsAny(s, "\n\r") {
		t.Errorf("%s spans multiple lines: %q", what, s)
	}
	if len(s) > 650 {
		t.Errorf("%s is %d bytes, want at most 650: %.200q...", what, len(s), s)
	}
}

// TestInputValuesBounded verifies end-to-end that oversized or multi-line
// values repeated in the error body's reason, plugin-detected
// Measurement.error, or plugin stderr lines are quoted and cut to 200 chars,
// while check_id, messages, and health-validation-sourced error (from
// messages[0] or skip fields) stay verbatim.
func TestInputValuesBounded(t *testing.T) {
	skipIfShort(t)
	t.Parallel()
	huge := "bad\n" + strings.Repeat("x", 10000)

	// longArray is a 5000-element array; the fixtures' indented JSON encoding
	// spreads it over many lines.
	longArray := make([]any, 5000)
	for i := range longArray {
		longArray[i] = num("1")
	}

	t.Run("request test_id and envelope schema_version", func(t *testing.T) {
		t.Parallel()
		checkBoundedRequestFields(t, huge)
	})
	t.Run("oversized params key and CLI arg", func(t *testing.T) {
		t.Parallel()
		checkBoundedParamsAndArgs(t, huge)
	})
	t.Run("NodeVerdict oversized schema_version object", func(t *testing.T) {
		t.Parallel()
		checkBoundedSchemaVersionObject(t, huge)
	})
	t.Run("non-string gpu_id and newline check_id warning", func(t *testing.T) {
		t.Parallel()
		checkBoundedGPUIDWarning(t, huge)
	})
	t.Run("non-object observed_values bounded vs health-validation error verbatim", func(t *testing.T) {
		t.Parallel()
		checkBoundedObservedValuesVsHVError(t, huge)
	})
	t.Run("NodeVerdict oversized schema_version string and array", func(t *testing.T) {
		t.Parallel()
		checkBoundedSchemaVersionStringAndArray(t, huge, longArray)
	})
	t.Run("malformed xid_counts, outage_durations and CPU count bounded", func(t *testing.T) {
		t.Parallel()
		checkBoundedMalformedFields(t, huge, longArray)
	})
	t.Run("skip-field text stays verbatim", func(t *testing.T) {
		t.Parallel()
		checkBoundedSkipTextVerbatim(t)
	})
}

func checkBoundedRequestFields(t *testing.T, huge string) {
	t.Helper()
	for _, field := range []string{"test_id", "schema_version"} {
		req := map[string]any{
			"test_id": testID,
			"params":  map[string]string{},
		}
		reqObj := map[string]any{
			"schema_version": envelopeSchemaVersion,
			"request":        req,
		}
		if field == "test_id" {
			req[field] = huge
		} else {
			reqObj[field] = huge
		}
		reqBytes, err := json.Marshal(reqObj)
		if err != nil {
			t.Fatalf("marshal request: %v", err)
		}
		f := healthyHV(t)
		e := wantError(t, runPlugin(t, runOpts{stdin: reqBytes, hv: f}))
		wantBoundedLine(t, "request "+field+" reason", e.Reason)
		if !strings.Contains(e.Reason, "...") {
			t.Errorf("request %s reason = %q, want cut marker \"...\"", field, e.Reason)
		}
	}
}

func checkBoundedParamsAndArgs(t *testing.T, huge string) {
	t.Helper()
	reqBytes, err := json.Marshal(map[string]any{
		"schema_version": envelopeSchemaVersion,
		"request": map[string]any{
			"test_id": testID,
			"params":  map[string]string{huge: "v"},
		},
	})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	f := healthyHV(t)
	r := runPlugin(t, runOpts{stdin: reqBytes, args: []string{"--arg\n" + strings.Repeat("y", 10000)}, hv: f})
	wantResponse(t, r)
	for _, line := range strings.Split(strings.TrimSpace(string(r.stderr)), "\n") {
		if line != "" {
			wantBoundedLine(t, "stderr line", line)
		}
	}
}

func checkBoundedSchemaVersionObject(t *testing.T, huge string) {
	t.Helper()
	v := cleanVerdict(t)
	v["schema_version"] = map[string]any{"k": huge}
	f := installFakeHV(t, "")
	f.attempts(f.out(v.json(t), 0))
	r := runPlugin(t, runOpts{stdin: request(), hv: f})
	e := wantError(t, r)
	f.wantRuns(t, 1)
	wantBoundedLine(t, "schema_version reason", e.Reason)
	if !strings.Contains(e.Reason, "...") {
		t.Errorf("schema_version reason = %q, want cut marker \"...\"", e.Reason)
	}
}

func checkBoundedGPUIDWarning(t *testing.T, huge string) {
	t.Helper()
	checkWithNL := "unknown_check\nwith_newline"
	v := synthetic(t, []any{
		checkResult(checkWithNL, map[string]any{"gpu_id": map[string]any{"u": huge}}),
	}, nil)
	f := installFakeHV(t, "")
	f.attempts(f.out(v.json(t), 0))
	r := runPlugin(t, runOpts{stdin: request(), hv: f})
	resp := wantResponse(t, r)
	f.wantRuns(t, 1)
	// check_id in Measurement stays verbatim.
	m := one(t, resp, checkWithNL)
	if m.CheckID != checkWithNL {
		t.Errorf("check_id = %q, want verbatim %q", m.CheckID, checkWithNL)
	}
	// Warning line on stderr is single-line and bounded.
	lines := strings.Split(strings.TrimSpace(string(r.stderr)), "\n")
	if len(lines) != 1 {
		t.Fatalf("stderr lines = %d, want 1:\n%s", len(lines), r.stderr)
	}
	wantBoundedLine(t, "gpu_id warning", lines[0])
}

func checkBoundedObservedValuesVsHVError(t *testing.T, huge string) {
	t.Helper()
	hvLongMsg := "measurement unavailable:\n" + strings.Repeat("z", 500)
	v := synthetic(t, []any{
		map[string]any{
			"check_id":        "gpu_xid_79",
			"skipped":         false,
			"observed_values": huge,
		},
		map[string]any{
			"check_id": "gpu_sensor_throttle",
			"skipped":  false,
			"severity": "CRITICAL",
			"messages": []any{hvLongMsg},
		},
	}, nil)
	f := installFakeHV(t, "")
	f.attempts(f.out(v.json(t), 1))
	r := runPlugin(t, runOpts{stdin: request(), hv: f})
	resp := wantResponse(t, r)
	f.wantRuns(t, 3)

	// Plugin-detected Measurement.error is single-line and bounded.
	xid := one(t, resp, "gpu_xid_79")
	if xid.Error == nil {
		t.Fatalf("gpu_xid_79 error = nil, want bounded plugin error")
	}
	wantBoundedLine(t, "gpu_xid_79 error", *xid.Error)
	if !strings.Contains(*xid.Error, "...") {
		t.Errorf("gpu_xid_79 error = %q, want cut marker \"...\"", *xid.Error)
	}

	// Health-validation-sourced error and messages stay verbatim.
	throttle := one(t, resp, "gpu_sensor_throttle")
	if throttle.Error == nil || *throttle.Error != hvLongMsg {
		t.Errorf("health-validation-sourced error was modified: got len=%d", len(errText(throttle)))
	}
	if len(throttle.Messages) != 1 || throttle.Messages[0] != hvLongMsg {
		t.Errorf("messages was modified")
	}

	// Retry stderr lines are single-line and bounded.
	for _, line := range strings.Split(strings.TrimSpace(string(r.stderr)), "\n") {
		if line != "" {
			wantBoundedLine(t, "retry stderr line", line)
		}
	}
}

func checkBoundedSchemaVersionStringAndArray(t *testing.T, huge string, longArray []any) {
	t.Helper()
	for _, tc := range []struct {
		name string
		val  any
	}{{"string", huge}, {"array", longArray}} {
		v := cleanVerdict(t)
		v["schema_version"] = tc.val
		f := installFakeHV(t, "")
		f.attempts(f.out(v.json(t), 0))
		e := wantError(t, runPlugin(t, runOpts{stdin: request(), hv: f}))
		f.wantRuns(t, 1)
		if !strings.HasPrefix(e.Reason, "unsupported schema_version ") {
			t.Errorf("schema_version %s reason = %.200q, want prefix \"unsupported schema_version \"", tc.name, e.Reason)
		}
		wantBoundedLine(t, "schema_version "+tc.name+" reason", e.Reason)
		if !strings.Contains(e.Reason, "...") {
			t.Errorf("schema_version %s reason = %q, want cut marker \"...\"", tc.name, e.Reason)
		}
	}
}

func checkBoundedMalformedFields(t *testing.T, huge string, longArray []any) {
	t.Helper()
	multiLine := map[string]any{"k": huge}
	v := synthetic(t, []any{
		checkResult("gpu_xid_79", map[string]any{"xid_counts": longArray}),
		checkResult("rdma_linkflap_fatal", map[string]any{"outage_durations": multiLine}),
		checkResult("cpu_count", map[string]any{"possible_cpu_count": num("144"), "online_cpu_count": multiLine}),
	}, nil)
	f := installFakeHV(t, "")
	f.attempts(f.out(v.json(t), 1))
	r := runPlugin(t, runOpts{stdin: request(), hv: f})
	resp := wantResponse(t, r)
	f.wantRuns(t, 3)
	for _, id := range []string{"gpu_xid_79", "rdma_linkflap_fatal", "cpu_count"} {
		m := one(t, resp, id)
		if m.Error == nil {
			t.Errorf("%s error = nil, want a bounded plugin-detected error", id)
			continue
		}
		wantBoundedLine(t, id+" error", *m.Error)
		if !strings.Contains(*m.Error, "...") {
			t.Errorf("%s error = %q, want cut marker \"...\"", id, *m.Error)
		}
		wantValues(t, m, `{}`)
	}
	// A retry line names all three failing checks, each with its own cut
	// value, so it may be up to three times as long as one bounded value,
	// but never spans lines or repeats the 10 KB inputs.
	for _, line := range strings.Split(strings.TrimSpace(string(r.stderr)), "\n") {
		if strings.ContainsAny(line, "\r") || len(line) > 3*650 {
			t.Errorf("retry stderr line is %d bytes, want one line of at most %d: %.200q...", len(line), 3*650, line)
		}
	}
}

func checkBoundedSkipTextVerbatim(t *testing.T) {
	t.Helper()
	longDetail := "detail line 1\ndetail line 2 " + strings.Repeat("d", 10000)
	longReason := "REASON_LINE_1\nREASON_LINE_2 " + strings.Repeat("r", 500)
	longMsg := "skip message line 1\n" + strings.Repeat("m", 10000)
	skipped := checkResult("nvlink_p2p", map[string]any{})
	skipped["skipped"] = true
	skipped["messages"] = []any{longMsg}
	v := synthetic(t, []any{skipped}, []any{
		skippedCheck("rdma_linkflap_fatal", "SENSOR_MISSING", longDetail),
		skippedCheck("cpu_count", longReason, ""),
	})
	_, resp, f := runVerdictHV(t, v.json(t), 0)
	f.wantRuns(t, 1)
	for _, c := range []struct{ checkID, want string }{
		{"nvlink_p2p", "skipped by health-validation: " + longMsg},
		{"rdma_linkflap_fatal", "skipped by health-validation: SENSOR_MISSING (" + longDetail + ")"},
		{"cpu_count", "skipped by health-validation: " + longReason},
	} {
		m := one(t, resp, c.checkID)
		if m.Error == nil || *m.Error != c.want {
			t.Errorf("%s error = %.120q (len %d), want health-validation's text verbatim: %.120q (len %d)", c.checkID, errText(m), len(errText(m)), c.want, len(c.want))
		}
	}
}

// ---------------------------------------------------------------------------
// Golden E2E scenarios.

// wantGoldenMeasurements compares the measurements on stdout with a golden
// file: JSON-semantic, in slice order, numbers by exact value.
func wantGoldenMeasurements(t *testing.T, r *result, golden string) {
	t.Helper()
	wantGoldenMeasurementsExcept(t, r, golden, func(map[string]any) bool { return false })
}

// wantGoldenMeasurementsExcept is wantGoldenMeasurements, skipping the
// measurements on stdout for which skip returns true.
func wantGoldenMeasurementsExcept(t *testing.T, r *result, golden string, skip func(map[string]any) bool) {
	t.Helper()
	wantDoc, err := decodeAny(readGolden(t, golden))
	if err != nil {
		t.Fatalf("decode golden %s: %v", golden, err)
	}
	gotDoc, err := decodeAny(r.stdout)
	if err != nil {
		t.Fatalf("decode stdout: %v", err)
	}
	want := wantDoc.(map[string]any)["measurements"].([]any)
	gotResp, ok := gotDoc.(map[string]any)["response"].(map[string]any)
	if !ok {
		t.Fatalf("stdout has no response body (golden %s)\n%s", golden, r)
	}
	got := gotResp["measurements"].([]any)
	if len(got) != len(want) {
		t.Fatalf("measurements = %d, want %d (golden %s)", len(got), len(want), golden)
	}
	diffs := 0
	for i := range want {
		if m, ok := got[i].(map[string]any); ok && skip(m) {
			continue
		}
		if !jsonEqual(got[i], want[i]) {
			diffs++
			if diffs <= 5 {
				g, _ := json.Marshal(got[i])
				w, _ := json.Marshal(want[i])
				t.Errorf("measurement %d differs from golden %s:\n got: %s\nwant: %s", i, golden, g, w)
			}
		}
	}
	if diffs > 5 {
		t.Errorf("... %d measurements differ in total", diffs)
	}
}

// TestE2EBaselines compares the baseline fixtures against their checked-in
// measurement goldens (including cpu_count offline_cpu_count 0 and 1).
func TestE2EBaselines(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		fixture string
		exit    int
		catalog string
	}{
		{"clean", cleanFixture, 0, fixtureCatalogVersion},
		{"all_fail", allFailFixture, 1, fixtureCatalogVersion},
		{"vr_clean", vrCleanFixture, 0, fixtureCatalogVersion},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stdout := readTestdata(t, tc.fixture)
			f := installFakeHV(t, "")
			f.attempts(f.out(stdout, tc.exit))
			r := runPlugin(t, runOpts{stdin: request(), hv: f})
			wantResponse(t, r)
			f.wantRuns(t, 1)
			wantGoldenMeasurements(t, r, strings.TrimSuffix(tc.fixture, ".json")+".measurements.json")
			wantNodeVerdict(t, r, stdout)
			if r.raw.ToolInfo.CatalogVersion != tc.catalog || r.raw.ToolInfo.BinaryVersion != fakeBinaryVersion {
				t.Errorf("tool_info = %+v, want catalog_version %q, binary_version %q", r.raw.ToolInfo, tc.catalog, fakeBinaryVersion)
			}
		})
	}
}

// TestE2ECollectionFailure verifies end-to-end handling when gpu_compute_apps
// is present in both lists and a check fails collection on every attempt.
func TestE2ECollectionFailure(t *testing.T) {
	skipIfShort(t)
	t.Parallel()
	stdout := t3bCollectionFailure(t, t3aComputeAppsInBoth(t)).json(t)
	f := installFakeHV(t, "")
	f.attempts(f.out(stdout, 1))
	r := runPlugin(t, runOpts{stdin: request(), hv: f})
	resp := wantResponse(t, r)
	f.wantRuns(t, 3)
	f.wantBackoff(t)
	if n := len(byCheck(resp, "gpu_compute_apps")); n != 0 {
		t.Errorf("gpu_compute_apps measurements = %d, want 0", n)
	}
	m := byCheck(resp, "gpu_sensor_throttle")[0]
	if m.Error == nil || *m.Error != collectionFailureMsg {
		t.Errorf("gpu_sensor_throttle error = %s, want %q", errText(m), collectionFailureMsg)
	}
	wantValues(t, m, `{}`)
	wantNodeVerdict(t, r, stdout)
}

// TestE2EToolFailure verifies that producing no verdict on any attempt returns
// an error envelope with exit 1 matching the checked-in error goldens.
func TestE2EToolFailure(t *testing.T) {
	skipIfShort(t)
	t.Parallel()
	tests := []struct {
		name    string
		attempt hvscenario.Behavior
		golden  string
	}{
		{"exit 2 x3", hvscenario.Behavior{ExitCode: 2}, "e2e04_exit2_x3.error.json"},
		{"invalid JSON x3", hvscenario.Behavior{Stdout: "{not json"}, "e2e04_invalid_json_x3.error.json"},
		{"empty x3", hvscenario.Behavior{}, "e2e04_empty_x3.error.json"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := installFakeHV(t, "")
			f.attempts(tc.attempt)
			r := runPlugin(t, runOpts{stdin: request(), hv: f})
			f.wantRuns(t, 3)
			wantGoldenError(t, r, tc.golden, nil)
			wantNoOrphans(t, f, 500*time.Millisecond)
		})
	}
}

// TestE2ESchemaMismatch verifies that an unsupported schema_version returns an
// error envelope matching the checked-in error golden.
func TestE2ESchemaMismatch(t *testing.T) {
	t.Parallel()
	stdout := withSchema(cleanVerdict(t), "0.5", true).json(t)
	f := installFakeHV(t, "")
	f.attempts(f.out(stdout, 0))
	r := runPlugin(t, runOpts{stdin: request(), hv: f})
	f.wantRuns(t, 1)
	wantGoldenError(t, r, "e2e05_schema_0_5.error.json", stdout)
}

// embeddedNodeVerdict is the golden node_verdict placeholder for "the last
// attempt's health-validation stdout, embedded unmodified"; that part is
// compared with wantNodeVerdict instead of being copied into the golden.
const embeddedNodeVerdict = "<embedded: last attempt's health-validation stdout>"

// goldenError is a checked-in golden error envelope, with the expected exit
// code next to it and raw_output written as JSON instead of as a string.
// Exactly one of Reason and ReasonPrefix is set: ReasonPrefix is used where
// only the start of the reason is fixed (e.g. retry exhaustion after invalid
// stdout).
type goldenError struct {
	ExitCode      int    `json:"exitCode"`
	SchemaVersion string `json:"schema_version"`
	Error         struct {
		Reason       string `json:"reason"`
		ReasonPrefix string `json:"reasonPrefix"`
		RawOutput    struct {
			ToolInfo struct {
				CatalogVersion string `json:"catalog_version"`
				BinaryVersion  string `json:"binary_version"`
			} `json:"tool_info"`
			NodeVerdict json.RawMessage `json:"node_verdict"`
		} `json:"raw_output"`
	} `json:"error"`
}

// wantGoldenError compares a run that ended in an error envelope with a golden
// file: exit code, envelope schema_version, reason, tool_info and
// node_verdict. embedded is the health-validation stdout to compare against
// when the golden node_verdict is embeddedNodeVerdict.
func wantGoldenError(t *testing.T, r *result, golden string, embedded []byte) {
	t.Helper()
	var g goldenError
	if err := decodeStrict(readGolden(t, golden), &g); err != nil {
		t.Fatalf("decode golden %s: %v", golden, err)
	}
	if (g.Error.Reason == "") == (g.Error.ReasonPrefix == "") {
		t.Fatalf("golden %s: set exactly one of reason and reasonPrefix", golden)
	}
	if r.exitCode != g.ExitCode {
		t.Fatalf("exit code = %d, want %d (golden %s)\n%s", r.exitCode, g.ExitCode, golden, r)
	}
	e := wantError(t, r)
	var env envelope
	if err := decodeStrict(r.stdout, &env); err != nil {
		t.Fatalf("decode response envelope: %v (golden %s)\n%s", err, golden, r)
	}
	if env.SchemaVersion != g.SchemaVersion {
		t.Errorf("envelope schema_version = %q, want %q (golden %s)", env.SchemaVersion, g.SchemaVersion, golden)
	}
	wantGoldenErrorReason(t, golden, g, e.Reason)
	wantRaw := g.Error.RawOutput
	if r.raw.ToolInfo.CatalogVersion != wantRaw.ToolInfo.CatalogVersion || r.raw.ToolInfo.BinaryVersion != wantRaw.ToolInfo.BinaryVersion {
		t.Errorf("tool_info = %+v, want %+v (golden %s)", r.raw.ToolInfo, wantRaw.ToolInfo, golden)
	}
	wantGoldenNodeVerdict(t, r, golden, wantRaw, embedded)
}

func wantGoldenErrorReason(t *testing.T, golden string, g goldenError, got string) {
	t.Helper()
	switch {
	case g.Error.Reason != "" && got != g.Error.Reason:
		t.Errorf("reason = %q, want %q (golden %s)", got, g.Error.Reason, golden)
	case g.Error.ReasonPrefix != "" && !strings.HasPrefix(got, g.Error.ReasonPrefix):
		t.Errorf("reason = %q, want prefix %q (golden %s)", got, g.Error.ReasonPrefix, golden)
	}
}

func wantGoldenNodeVerdict(t *testing.T, r *result, golden string, wantRaw rawOutput, embedded []byte) {
	t.Helper()
	var placeholder string
	if json.Unmarshal(wantRaw.NodeVerdict, &placeholder) == nil && placeholder == embeddedNodeVerdict {
		wantNodeVerdict(t, r, embedded)
		return
	}
	got, err := decodeAny(r.raw.NodeVerdict)
	if err != nil {
		t.Fatalf("decode raw_output.node_verdict: %v", err)
	}
	want, err := decodeAny(wantRaw.NodeVerdict)
	if err != nil {
		t.Fatalf("decode golden %s node_verdict: %v", golden, err)
	}
	if !jsonEqual(got, want) {
		t.Errorf("raw_output.node_verdict = %.200s, want %s (golden %s)", r.raw.NodeVerdict, wantRaw.NodeVerdict, golden)
	}
}
