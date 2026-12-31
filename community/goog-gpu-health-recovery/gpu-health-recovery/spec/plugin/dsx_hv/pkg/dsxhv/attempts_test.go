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

package dsxhv

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
)

type fakeCall struct {
	path string
	args []string
}

type fakeRunner struct {
	versionResult commandResult
	runResults    []commandResult
	calls         []fakeCall
	runIdx        int
}

func (f *fakeRunner) Run(_ context.Context, path string, args []string, stderr io.Writer) commandResult {
	f.calls = append(f.calls, fakeCall{path: path, args: slices.Clone(args)})
	if slices.Equal(args, []string{"version", "--short"}) {
		return f.versionResult
	}
	if len(f.runResults) == 0 {
		return commandResult{ExitCode: 2}
	}
	i := f.runIdx
	if i >= len(f.runResults) {
		i = len(f.runResults) - 1
	}
	f.runIdx++
	return f.runResults[i]
}

func (f *fakeRunner) runCount() int {
	n := 0
	for _, c := range f.calls {
		if len(c.args) > 0 && c.args[0] == "run" {
			n++
		}
	}
	return n
}

func (f *fakeRunner) versionCount() int {
	n := 0
	for _, c := range f.calls {
		if slices.Equal(c.args, []string{"version", "--short"}) {
			n++
		}
	}
	return n
}

// stagePluginEnv creates a fake plugin executable, plugin config, check
// config, and fake HV executable in temp dirs so Run exercises the full
// config/binary resolution path without touching real binaries.
func stagePluginEnv(t *testing.T) (pluginBin, hvBin string) {
	t.Helper()
	dir := t.TempDir()
	pluginBin = writeExecutable(t, dir, "dsx-hv-plugin", 0o755)
	hvBin = writeExecutable(t, dir, "health-validation", 0o755)
	cfg := filepath.Join(dir, pluginConfigName)
	if err := os.WriteFile(cfg, []byte(fmt.Sprintf(`{"health_validation_path":%q}`, hvBin)), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, checkConfigName), []byte("disabled_checks:\n- gpu_compute_apps\n"), 0o644); err != nil {
		t.Fatalf("write check config: %v", err)
	}
	return pluginBin, hvBin
}

const minimalCleanVerdict = `{"schema_version":"0.7","catalog_version":"cat-1","check_results":[{"check_id":"gpu_count","skipped":false,"observed_values":{"gpu_count":4}}]}`

func validRequestReader() io.Reader {
	return strings.NewReader(validRequest)
}

// decodeEnvelope decodes the response envelope Run wrote to stdout. The
// envelope must have no unknown field, the supported envelope schema_version,
// and exactly one of response and error.
func decodeEnvelope(t *testing.T, stdout []byte) TestPluginResponseEnvelope {
	t.Helper()
	var env TestPluginResponseEnvelope
	dec := json.NewDecoder(bytes.NewReader(stdout))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&env); err != nil {
		t.Fatalf("decode response envelope: %v\nstdout: %s", err, stdout)
	}
	if env.SchemaVersion != envelopeSchemaVersion {
		t.Fatalf("response envelope schema_version = %v, want %q\nstdout: %s", env.SchemaVersion, envelopeSchemaVersion, stdout)
	}
	if (env.Response == nil) == (env.Error == nil) {
		t.Fatalf("response envelope has response: %t and error: %t, want exactly one\nstdout: %s", env.Response != nil, env.Error != nil, stdout)
	}
	return env
}

// decodeError returns the error body of the response envelope on stdout,
// which must hold one.
func decodeError(t *testing.T, stdout []byte) *Error {
	t.Helper()
	env := decodeEnvelope(t, stdout)
	if env.Error == nil {
		t.Fatalf("response envelope holds a response, want an error\nstdout: %s", stdout)
	}
	return env.Error
}

// decodeResponse returns the response body of the response envelope on
// stdout, which must hold one.
func decodeResponse(t *testing.T, stdout []byte) *Response {
	t.Helper()
	env := decodeEnvelope(t, stdout)
	if env.Response == nil {
		t.Fatalf("response envelope holds an error, want a response\nstdout: %s", stdout)
	}
	return env.Response
}

// TestAttemptsRetryExitCodesAndSignals covers exit codes, signals, invalid
// stdout, and context cancellation in-process with a fake runner and fake
// clock.
func TestAttemptsRetryExitCodesAndSignals(t *testing.T) {
	clean := commandResult{Stdout: []byte(minimalCleanVerdict), ExitCode: 0}
	cleanExit1 := commandResult{Stdout: []byte(minimalCleanVerdict), ExitCode: 1}
	exit2 := commandResult{ExitCode: 2}
	sigSegv := commandResult{ExitCode: -1, Signal: syscall.SIGSEGV}
	ctxCancel := commandResult{ExitCode: -1, Err: context.Canceled}

	for _, tc := range []struct {
		name        string
		runs        []commandResult
		wantCode    int
		wantRuns    int
		wantSleeps  []time.Duration
		wantReason  string
		wantCatalog string
	}{
		{
			name:        "exit 0",
			runs:        []commandResult{clean},
			wantCode:    0,
			wantRuns:    1,
			wantCatalog: "cat-1",
		},
		{
			name:        "exit 1 is a verdict",
			runs:        []commandResult{cleanExit1},
			wantCode:    0,
			wantRuns:    1,
			wantCatalog: "cat-1",
		},
		{
			name:        "exit 2 then 0",
			runs:        []commandResult{exit2, clean},
			wantCode:    0,
			wantRuns:    2,
			wantSleeps:  []time.Duration{retryBackoff},
			wantCatalog: "cat-1",
		},
		{
			name:        "exit 2, 2, 0",
			runs:        []commandResult{exit2, exit2, clean},
			wantCode:    0,
			wantRuns:    3,
			wantSleeps:  []time.Duration{retryBackoff, retryBackoff},
			wantCatalog: "cat-1",
		},
		{
			name:       "exit 2, 2, 2 exhausted",
			runs:       []commandResult{exit2, exit2, exit2},
			wantCode:   1,
			wantRuns:   3,
			wantSleeps: []time.Duration{retryBackoff, retryBackoff},
			wantReason: "health-validation produced no verdict after 3 attempts: last exit code 2",
		},
		{
			name:       "signal kills exhausted",
			runs:       []commandResult{sigSegv, sigSegv, sigSegv},
			wantCode:   1,
			wantRuns:   3,
			wantSleeps: []time.Duration{retryBackoff, retryBackoff},
			wantReason: "terminated by signal",
		},
		{
			name:        "invalid JSON then valid",
			runs:        []commandResult{{Stdout: []byte("{bad"), ExitCode: 0}, clean},
			wantCode:    0,
			wantRuns:    2,
			wantSleeps:  []time.Duration{retryBackoff},
			wantCatalog: "cat-1",
		},
		{
			name:       "empty stdout x3",
			runs:       []commandResult{{ExitCode: 0}, {ExitCode: 0}, {ExitCode: 0}},
			wantCode:   1,
			wantRuns:   3,
			wantSleeps: []time.Duration{retryBackoff, retryBackoff},
			wantReason: "health-validation produced no verdict after 3 attempts: no verdict:",
		},
		{
			name:        "exit 2 with JSON stdout is still retried",
			runs:        []commandResult{{Stdout: []byte(minimalCleanVerdict), ExitCode: 2}, clean},
			wantCode:    0,
			wantRuns:    2,
			wantSleeps:  []time.Duration{retryBackoff},
			wantCatalog: "cat-1",
		},
		{
			name:        "exit 2 then 1",
			runs:        []commandResult{exit2, cleanExit1},
			wantCode:    0,
			wantRuns:    2,
			wantSleeps:  []time.Duration{retryBackoff},
			wantCatalog: "cat-1",
		},
		{
			name:        "context cancellation in runner retries and recovers",
			runs:        []commandResult{ctxCancel, clean},
			wantCode:    0,
			wantRuns:    2,
			wantSleeps:  []time.Duration{retryBackoff},
			wantCatalog: "cat-1",
		},
		{
			name:       "context cancellation in runner retries 2 times then errors",
			runs:       []commandResult{ctxCancel, ctxCancel, ctxCancel},
			wantCode:   1,
			wantRuns:   3,
			wantSleeps: []time.Duration{retryBackoff, retryBackoff},
			wantReason: "health-validation produced no verdict after 3 attempts: execution failed:",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pluginBin, _ := stagePluginEnv(t)
			runner := &fakeRunner{
				versionResult: commandResult{Stdout: []byte("v0.4.0\n"), ExitCode: 0},
				runResults:    tc.runs,
			}
			var sleeps []time.Duration
			var stdout, stderr bytes.Buffer
			code := Run(context.Background(), Options{
				Stdin:          validRequestReader(),
				Stdout:         &stdout,
				Stderr:         &stderr,
				ExecutablePath: pluginBin,
				runner:         runner,
				sleep:          func(d time.Duration) { sleeps = append(sleeps, d) },
			})
			if code != tc.wantCode {
				t.Fatalf("Run() exit = %d, want %d\nstdout: %s\nstderr: %s", code, tc.wantCode, stdout.String(), stderr.String())
			}
			if got := runner.runCount(); got != tc.wantRuns {
				t.Errorf("run calls = %d, want %d", got, tc.wantRuns)
			}
			// version --short is always called once per plugin run.
			if got := runner.versionCount(); got != 1 {
				t.Errorf("version calls = %d, want 1", got)
			}
			if diff := cmp.Diff(tc.wantSleeps, sleeps); diff != "" {
				t.Errorf("backoff sleeps diff (-want +got):\n%s", diff)
			}
			if tc.wantCode == 1 {
				errResp := decodeError(t, stdout.Bytes())
				if !strings.Contains(errResp.Reason, tc.wantReason) {
					t.Errorf("reason = %q, want substring %q", errResp.Reason, tc.wantReason)
				}
				return
			}
			resp := decodeResponse(t, stdout.Bytes())
			if resp.PluginVersion != DefaultPluginVersion {
				t.Errorf("plugin_version = %q, want %q", resp.PluginVersion, DefaultPluginVersion)
			}
			var raw struct {
				ToolInfo toolInfo `json:"tool_info"`
			}
			if err := json.Unmarshal([]byte(resp.RawOutput), &raw); err != nil {
				t.Fatalf("unmarshal raw_output: %v", err)
			}
			if raw.ToolInfo.CatalogVersion != tc.wantCatalog || raw.ToolInfo.BinaryVersion != "v0.4.0" {
				t.Errorf("tool_info = %+v, want catalog=%q binary=\"v0.4.0\"", raw.ToolInfo, tc.wantCatalog)
			}
		})
	}
}

// TestAttemptsFailFastSchemaAndMalformed verifies that unsupported
// schema_version and malformed NodeVerdict fields fail fast with 1 attempt,
// no retry, and embedded node_verdict + catalog_version.
func TestAttemptsFailFastSchemaAndMalformed(t *testing.T) {
	for _, tc := range []struct {
		name       string
		stdout     string
		wantReason string
		wantCat    string
	}{
		{
			name:       "unsupported schema_version",
			stdout:     `{"schema_version":"0.5","catalog_version":"cat-5","check_results":[]}`,
			wantReason: `unsupported schema_version "0.5" (plugin supports "0.7")`,
			wantCat:    "cat-5",
		},
		{
			name:       "check_results wrong type",
			stdout:     `{"schema_version":"0.7","catalog_version":"cat-3","check_results":"nope"}`,
			wantReason: "malformed NodeVerdict:",
			wantCat:    "cat-3",
		},
		{
			name:       "missing check_id",
			stdout:     `{"schema_version":"0.7","catalog_version":"cat-3","check_results":[{"skipped":false}]}`,
			wantReason: "malformed NodeVerdict: check_results[0] has no check_id",
			wantCat:    "cat-3",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pluginBin, _ := stagePluginEnv(t)
			runner := &fakeRunner{
				versionResult: commandResult{Stdout: []byte("v0.4.0\n"), ExitCode: 0},
				runResults:    []commandResult{{Stdout: []byte(tc.stdout), ExitCode: 0}},
			}
			var sleeps []time.Duration
			var stdout, stderr bytes.Buffer
			code := Run(context.Background(), Options{
				Stdin:          validRequestReader(),
				Stdout:         &stdout,
				Stderr:         &stderr,
				ExecutablePath: pluginBin,
				runner:         runner,
				sleep:          func(d time.Duration) { sleeps = append(sleeps, d) },
			})
			if code != 1 {
				t.Fatalf("Run() exit = %d, want 1", code)
			}
			if runner.runCount() != 1 {
				t.Errorf("run calls = %d, want 1 (no retry)", runner.runCount())
			}
			if len(sleeps) != 0 {
				t.Errorf("sleeps = %v, want none", sleeps)
			}
			errResp := decodeError(t, stdout.Bytes())
			if !strings.Contains(errResp.Reason, tc.wantReason) {
				t.Errorf("reason = %q, want substring %q", errResp.Reason, tc.wantReason)
			}
			var raw struct {
				ToolInfo    toolInfo        `json:"tool_info"`
				NodeVerdict json.RawMessage `json:"node_verdict"`
			}
			if err := json.Unmarshal([]byte(errResp.RawOutput), &raw); err != nil {
				t.Fatalf("unmarshal raw_output: %v", err)
			}
			if raw.ToolInfo.CatalogVersion != tc.wantCat {
				t.Errorf("catalog_version = %q, want %q", raw.ToolInfo.CatalogVersion, tc.wantCat)
			}
			if diff := cmp.Diff(decodeExact(t, []byte(tc.stdout)), decodeExact(t, raw.NodeVerdict)); diff != "" {
				t.Errorf("embedded node_verdict diff (-want +got):\n%s", diff)
			}
		})
	}
}

type collectionFailureCase struct {
	name    string
	verdict string
	checkID string
	// reason is the collection-failure reason logged on each retry.
	reason string
	// wantError is Measurement.error; when empty it is
	// "measurement unavailable: " + reason (plugin-detected).
	wantError string
	// wantGPU is the expected entity.gpu.uuid, or "" for the node.
	wantGPU      string
	wantMessages []string
}

// TestAttemptsCollectionFailureMatrix covers the collection-failure matrix
// in-process with a fake clock: every variant retries twice (3 attempts) when
// persistent and recovers in 2 attempts when attempt 2 is clean. A persistent
// failure reports Measurement.error, empty values, messages verbatim and
// entity attribution, and each retried attempt logs the failing check and its
// reason.
func TestAttemptsCollectionFailureMatrix(t *testing.T) {
	emptyReason := errEmptyObservedValues.Error()
	for _, tc := range []collectionFailureCase{
		// (a) observed_values empty, omitted, or null: error from messages.
		{
			name:         "empty observed_values uses messages",
			verdict:      `{"schema_version":"0.7","check_results":[{"check_id":"gpu_count","skipped":false,"observed_values":{},"messages":["measurement unavailable: nvml down"]}]}`,
			checkID:      "gpu_count",
			reason:       emptyReason,
			wantError:    "measurement unavailable: nvml down",
			wantMessages: []string{"measurement unavailable: nvml down"},
		},
		{
			name:      "empty observed_values default reason",
			verdict:   `{"schema_version":"0.7","check_results":[{"check_id":"gpu_count","skipped":false,"observed_values":{}}]}`,
			checkID:   "gpu_count",
			reason:    emptyReason,
			wantError: "measurement unavailable",
		},
		{
			name:         "null observed_values uses messages",
			verdict:      `{"schema_version":"0.7","check_results":[{"check_id":"gpu_count","skipped":false,"observed_values":null,"messages":["measurement unavailable: kmsg"]}]}`,
			checkID:      "gpu_count",
			reason:       emptyReason,
			wantError:    "measurement unavailable: kmsg",
			wantMessages: []string{"measurement unavailable: kmsg"},
		},
		{
			name:      "null observed_values default reason",
			verdict:   `{"schema_version":"0.7","check_results":[{"check_id":"gpu_count","skipped":false,"observed_values":null}]}`,
			checkID:   "gpu_count",
			reason:    emptyReason,
			wantError: "measurement unavailable",
		},
		// (b) only gpu_id: plugin-detected, GPU entity, messages verbatim.
		{
			name:         "gpu_id only",
			verdict:      `{"schema_version":"0.7","check_results":[{"check_id":"gpu_power_limit","skipped":false,"observed_values":{"gpu_id":"GPU-1"},"messages":["unrelated"]}]}`,
			checkID:      "gpu_power_limit",
			reason:       "observed_values is missing power_limit_w, enforced_power_limit_w",
			wantGPU:      "GPU-1",
			wantMessages: []string{"unrelated"},
		},
		// (c) partial or null direct or derived input keys.
		{
			name:    "partial direct keys",
			verdict: `{"schema_version":"0.7","check_results":[{"check_id":"gpu_power_limit","skipped":false,"observed_values":{"gpu_id":"GPU-1","power_limit_w":1400}}]}`,
			checkID: "gpu_power_limit",
			reason:  "observed_values is missing enforced_power_limit_w",
			wantGPU: "GPU-1",
		},
		{
			name:    "null direct key",
			verdict: `{"schema_version":"0.7","check_results":[{"check_id":"gpu_power_limit","skipped":false,"observed_values":{"power_limit_w":1400,"enforced_power_limit_w":null}}]}`,
			checkID: "gpu_power_limit",
			reason:  "observed_values is missing enforced_power_limit_w",
		},
		{
			name:    "cpu_count missing possible_cpu_count",
			verdict: `{"schema_version":"0.7","check_results":[{"check_id":"cpu_count","skipped":false,"observed_values":{"online_cpu_count":144}}]}`,
			checkID: "cpu_count",
			reason:  "observed_values is missing possible_cpu_count",
		},
		{
			name:    "cpu_count null possible_cpu_count",
			verdict: `{"schema_version":"0.7","check_results":[{"check_id":"cpu_count","skipped":false,"observed_values":{"online_cpu_count":144,"possible_cpu_count":null}}]}`,
			checkID: "cpu_count",
			reason:  "observed_values is missing possible_cpu_count",
		},
		{
			name:    "cpu_count missing online_cpu_count",
			verdict: `{"schema_version":"0.7","check_results":[{"check_id":"cpu_count","skipped":false,"observed_values":{"possible_cpu_count":144}}]}`,
			checkID: "cpu_count",
			reason:  "observed_values is missing online_cpu_count",
		},
		{
			name:    "cpu_count null online_cpu_count",
			verdict: `{"schema_version":"0.7","check_results":[{"check_id":"cpu_count","skipped":false,"observed_values":{"online_cpu_count":null,"possible_cpu_count":144}}]}`,
			checkID: "cpu_count",
			reason:  "observed_values is missing online_cpu_count",
		},
		// (d) malformed types, non-number or non-integer values, negatives.
		{
			name:    "non-object observed_values",
			verdict: `{"schema_version":"0.7","check_results":[{"check_id":"gpu_xid_79","skipped":false,"observed_values":[1,2]}]}`,
			checkID: "gpu_xid_79",
			reason:  `observed_values is not an object: "[1,2]"`,
		},
		{
			name:    "non-map xid_counts",
			verdict: `{"schema_version":"0.7","check_results":[{"check_id":"gpu_xid_79","skipped":false,"observed_values":{"xid_counts":"bad"}}]}`,
			checkID: "gpu_xid_79",
			reason:  `observed_values.xid_counts is not a map: "\"bad\""`,
		},
		{
			name:    "negative xid count",
			verdict: `{"schema_version":"0.7","check_results":[{"check_id":"gpu_xid_79","skipped":false,"observed_values":{"xid_counts":{"79":-1}}}]}`,
			checkID: "gpu_xid_79",
			reason:  `observed_values.xid_counts["79"] is negative: "-1"`,
		},
		{
			name:    "non-integer xid count",
			verdict: `{"schema_version":"0.7","check_results":[{"check_id":"gpu_xid_79","skipped":false,"observed_values":{"xid_counts":{"79":"one"}}}]}`,
			checkID: "gpu_xid_79",
			reason:  `observed_values.xid_counts["79"]: "\"one\"" is not an integer`,
		},
		{
			name:    "negative online_cpu_count",
			verdict: `{"schema_version":"0.7","check_results":[{"check_id":"cpu_count","skipped":false,"observed_values":{"online_cpu_count":-1,"possible_cpu_count":144}}]}`,
			checkID: "cpu_count",
			reason:  `observed_values.online_cpu_count is negative: "-1"`,
		},
		{
			name:    "negative possible_cpu_count",
			verdict: `{"schema_version":"0.7","check_results":[{"check_id":"cpu_count","skipped":false,"observed_values":{"online_cpu_count":1,"possible_cpu_count":-1}}]}`,
			checkID: "cpu_count",
			reason:  `observed_values.possible_cpu_count is negative: "-1"`,
		},
		{
			name:    "fractional online_cpu_count",
			verdict: `{"schema_version":"0.7","check_results":[{"check_id":"cpu_count","skipped":false,"observed_values":{"online_cpu_count":143.5,"possible_cpu_count":144}}]}`,
			checkID: "cpu_count",
			reason:  `observed_values.online_cpu_count: "143.5" is not an integer`,
		},
		{
			name:    "string online_cpu_count",
			verdict: `{"schema_version":"0.7","check_results":[{"check_id":"cpu_count","skipped":false,"observed_values":{"online_cpu_count":"143","possible_cpu_count":144}}]}`,
			checkID: "cpu_count",
			reason:  `observed_values.online_cpu_count: "\"143\"" is not an integer`,
		},
		{
			name:    "non-array outage_durations",
			verdict: `{"schema_version":"0.7","check_results":[{"check_id":"rdma_linkflap_fatal","skipped":false,"observed_values":{"outage_durations":33}}]}`,
			checkID: "rdma_linkflap_fatal",
			reason:  `observed_values.outage_durations is not an array: "33"`,
		},
		{
			name:    "negative outage_durations entry",
			verdict: `{"schema_version":"0.7","check_results":[{"check_id":"rdma_linkflap_fatal","skipped":false,"observed_values":{"outage_durations":[12,-5]}}]}`,
			checkID: "rdma_linkflap_fatal",
			reason:  `observed_values.outage_durations[1] is negative: "-5"`,
		},
		{
			name:    "string outage_durations entry",
			verdict: `{"schema_version":"0.7","check_results":[{"check_id":"rdma_linkflap_fatal","skipped":false,"observed_values":{"outage_durations":["33"]}}]}`,
			checkID: "rdma_linkflap_fatal",
			reason:  `observed_values.outage_durations[0]: "\"33\"" is not a number`,
		},
		{
			name:    "null outage_durations entry",
			verdict: `{"schema_version":"0.7","check_results":[{"check_id":"rdma_linkflap_fatal","skipped":false,"observed_values":{"outage_durations":[null]}}]}`,
			checkID: "rdma_linkflap_fatal",
			reason:  `observed_values.outage_durations[0]: "null" is not a number`,
		},
		// (e) absent XID map or outage_durations list on non-empty
		// observed_values (a null one counts as 0).
		{
			name:    "absent xid_counts map",
			verdict: `{"schema_version":"0.7","check_results":[{"check_id":"gpu_xid_79","skipped":false,"observed_values":{"since":"boot"}}]}`,
			checkID: "gpu_xid_79",
			reason:  "observed_values is missing xid_counts",
		},
		{
			name:    "absent fatal_xid_counts map",
			verdict: `{"schema_version":"0.7","check_results":[{"check_id":"gpu_xid_149","skipped":false,"observed_values":{"xid_counts":{"149":1}}}]}`,
			checkID: "gpu_xid_149",
			reason:  "observed_values is missing fatal_xid_counts",
		},
		{
			name:    "absent outage_durations list",
			verdict: `{"schema_version":"0.7","check_results":[{"check_id":"rdma_linkflap_fatal","skipped":false,"observed_values":{"since":"boot"}}]}`,
			checkID: "rdma_linkflap_fatal",
			reason:  "observed_values is missing outage_durations",
		},
	} {
		t.Run(tc.name+"/persists", func(t *testing.T) {
			runCollectionFailurePersistsCase(t, tc)
		})
		t.Run(tc.name+"/recovers", func(t *testing.T) {
			runCollectionFailureRecoversCase(t, tc)
		})
	}
}

func runCollectionFailurePersistsCase(t *testing.T, tc collectionFailureCase) {
	t.Helper()
	pluginBin, _ := stagePluginEnv(t)
	runner := &fakeRunner{
		versionResult: commandResult{Stdout: []byte("v0.4.0\n")},
		runResults:    []commandResult{{Stdout: []byte(tc.verdict), ExitCode: 1}},
	}
	var sleeps []time.Duration
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), Options{
		Stdin:          validRequestReader(),
		Stdout:         &stdout,
		Stderr:         &stderr,
		ExecutablePath: pluginBin,
		runner:         runner,
		sleep:          func(d time.Duration) { sleeps = append(sleeps, d) },
	})
	if code != 0 {
		t.Fatalf("Run() exit = %d, want 0\nstdout: %s", code, stdout.String())
	}
	if runner.runCount() != 3 {
		t.Errorf("run calls = %d, want 3", runner.runCount())
	}
	if diff := cmp.Diff([]time.Duration{retryBackoff, retryBackoff}, sleeps); diff != "" {
		t.Errorf("sleeps diff (-want +got):\n%s", diff)
	}
	resp := decodeResponse(t, stdout.Bytes())
	checkFailedMeasurement(t, resp.Measurements, tc)
	// Stderr logs retried attempts 1 and 2 with the check ID and reason.
	for _, sub := range []string{"attempt 1/3", "attempt 2/3", "exit code 1", tc.checkID, tc.reason} {
		if !strings.Contains(stderr.String(), sub) {
			t.Errorf("stderr missing %q:\n%s", sub, stderr.String())
		}
	}
}

func checkFailedMeasurement(t *testing.T, measurements []Measurement, tc collectionFailureCase) {
	t.Helper()
	if len(measurements) != 1 || measurements[0].Error == nil {
		t.Fatalf("measurements = %+v, want 1 failed measurement", measurements)
	}
	wantError := tc.wantError
	if wantError == "" {
		wantError = defaultCollectionError + ": " + tc.reason
	}
	wantMessages := tc.wantMessages
	if wantMessages == nil {
		wantMessages = []string{}
	}
	m := measurements[0]
	if got := *m.Error; got != wantError {
		t.Errorf("error = %q, want %q", got, wantError)
	}
	if len(m.Values) != 0 {
		t.Errorf("values = %v, want {}", m.Values)
	}
	if diff := cmp.Diff(wantMessages, m.Messages); diff != "" {
		t.Errorf("messages diff (-want +got):\n%s", diff)
	}
	checkMeasurementEntity(t, m.Entity, tc.wantGPU)
}

func checkMeasurementEntity(t *testing.T, entity Entity, wantGPU string) {
	t.Helper()
	if wantGPU == "" {
		if entity.GPU != nil || entity.Node == nil {
			t.Errorf("entity = %+v, want the node", entity)
		}
		return
	}
	if entity.GPU == nil || entity.GPU.UUID != wantGPU {
		t.Errorf("entity = %+v, want gpu.uuid %q", entity, wantGPU)
	}
}

func runCollectionFailureRecoversCase(t *testing.T, tc collectionFailureCase) {
	t.Helper()
	pluginBin, _ := stagePluginEnv(t)
	runner := &fakeRunner{
		versionResult: commandResult{Stdout: []byte("v0.4.0\n")},
		runResults: []commandResult{
			{Stdout: []byte(tc.verdict), ExitCode: 1},
			{Stdout: []byte(minimalCleanVerdict), ExitCode: 0},
		},
	}
	var sleeps []time.Duration
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), Options{
		Stdin:          validRequestReader(),
		Stdout:         &stdout,
		Stderr:         &stderr,
		ExecutablePath: pluginBin,
		runner:         runner,
		sleep:          func(d time.Duration) { sleeps = append(sleeps, d) },
	})
	if code != 0 {
		t.Fatalf("Run() exit = %d, want 0", code)
	}
	if runner.runCount() != 2 {
		t.Errorf("run calls = %d, want 2", runner.runCount())
	}
	if diff := cmp.Diff([]time.Duration{retryBackoff}, sleeps); diff != "" {
		t.Errorf("sleeps diff (-want +got):\n%s", diff)
	}
	resp := decodeResponse(t, stdout.Bytes())
	for _, m := range resp.Measurements {
		if m.Error != nil {
			t.Errorf("%s has error %q after recovery", m.CheckID, *m.Error)
		}
	}
}

// TestRunStdinAndStderrBounded verifies that every plugin stderr line for CLI
// args, ignored params, read errors, and retry logs stays one bounded line.
func TestRunStdinAndStderrBounded(t *testing.T) {
	pluginBin, _ := stagePluginEnv(t)
	longKey := "k\n" + strings.Repeat("a", 5000)
	longArg := "--flag\n" + strings.Repeat("b", 5000)
	longVal := "[" + strings.Repeat("1,", 5000) + "1]"
	badVerdict := `{"schema_version":"0.7","check_results":[{"check_id":"gpu_xid_79","skipped":false,"observed_values":{"xid_counts":` + longVal + `}}]}`

	runner := &fakeRunner{
		versionResult: commandResult{Stdout: []byte("v0.4.0\n")},
		runResults: []commandResult{
			{Stdout: []byte(badVerdict), ExitCode: 1},
			{Stdout: []byte(minimalCleanVerdict), ExitCode: 0},
		},
	}
	reqBytes, err := json.Marshal(map[string]any{
		"schema_version": "v1",
		"request": map[string]any{
			"test_id": "dsx-hv-passive-check",
			"params":  map[string]string{longKey: "v"},
		},
	})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), Options{
		Args:           []string{longArg},
		Stdin:          bytes.NewReader(reqBytes),
		Stdout:         &stdout,
		Stderr:         &stderr,
		ExecutablePath: pluginBin,
		runner:         runner,
		sleep:          func(time.Duration) {},
	})
	if code != 0 {
		t.Fatalf("Run() exit = %d, want 0\nstdout: %s\nstderr: %s", code, stdout.String(), stderr.String())
	}
	lines := strings.Split(strings.TrimSuffix(stderr.String(), "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("stderr lines = %d, want 3 (ignored args, ignored params, retry attempt 1):\n%s", len(lines), stderr.String())
	}
	for i, line := range lines {
		checkBounded(t, line)
		if !strings.HasPrefix(line, "dsx-hv-plugin: ") {
			t.Errorf("line %d = %q, want prefix \"dsx-hv-plugin: \"", i, line)
		}
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) {
	return 0, errors.New("boom\nmultiline")
}

func TestRunStdinReadError(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), Options{
		Stdin:  errReader{},
		Stdout: &stdout,
		Stderr: &stderr,
	})
	if code != 1 {
		t.Fatalf("Run() exit = %d, want 1", code)
	}
	errResp := decodeError(t, stdout.Bytes())
	if !strings.HasPrefix(errResp.Reason, "invalid request: read stdin: ") {
		t.Errorf("reason = %q, want prefix \"invalid request: read stdin: \"", errResp.Reason)
	}
	checkBounded(t, errResp.Reason)
}

// TestRunRequestError checks the whole stdout document for a request the
// plugin rejects: an error envelope with the supported envelope
// schema_version, whatever version the request named, and exit code 1, without
// health-validation being run.
func TestRunRequestError(t *testing.T) {
	const emptyRawOutput = `{"tool_info":{"catalog_version":"","binary_version":""},"node_verdict":null}`
	for _, tc := range []struct {
		name       string
		stdin      string
		wantReason string
	}{
		{name: "UnsupportedSchemaVersion", stdin: `{"schema_version":"v2","request":{"test_id":"dsx-hv-passive-check","params":{}}}`, wantReason: `invalid request: unsupported schema_version "v2"`},
		{name: "MissingSchemaVersion", stdin: `{"request":{"test_id":"dsx-hv-passive-check","params":{}}}`, wantReason: "invalid request: missing schema_version"},
		{name: "MissingRequest", stdin: `{"schema_version":"v1"}`, wantReason: "invalid request: missing request"},
		{name: "UnsupportedTestID", stdin: `{"schema_version":"v1","request":{"test_id":"foo","params":{}}}`, wantReason: `unsupported test_id "foo"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pluginBin, _ := stagePluginEnv(t)
			runner := &fakeRunner{versionResult: commandResult{Stdout: []byte("v0.4.0\n")}}
			var stdout, stderr bytes.Buffer
			code := Run(context.Background(), Options{
				Stdin:          strings.NewReader(tc.stdin),
				Stdout:         &stdout,
				Stderr:         &stderr,
				ExecutablePath: pluginBin,
				runner:         runner,
				sleep:          func(time.Duration) {},
			})
			if code != 1 {
				t.Errorf("Run(%s) exit = %d, want 1", tc.stdin, code)
			}
			want := TestPluginResponseEnvelope{
				SchemaVersion: envelopeSchemaVersion,
				Error:         &Error{Reason: tc.wantReason, RawOutput: emptyRawOutput},
			}
			if diff := cmp.Diff(want, decodeEnvelope(t, stdout.Bytes())); diff != "" {
				t.Errorf("Run(%s) stdout diff (-want +got):\n%s", tc.stdin, diff)
			}
			if got := runner.runCount() + runner.versionCount(); got != 0 {
				t.Errorf("Run(%s) made %d health-validation calls, want 0", tc.stdin, got)
			}
		})
	}
}
