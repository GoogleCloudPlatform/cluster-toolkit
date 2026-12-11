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

// Tests for the raw_output contract.
//
// The harness checks the wrapper's shape on every run: compact JSON with
// exactly the string fields source and upcoming_maintenance. The tests here
// check what the two fields hold.
//
// Checking the empty wrapper on a failure before or without a payload is
// spread over the tests that produce each failure:
//   - invalid request and CLI arguments: every rejected request in
//     request_test.go, and TestRawOutputSourceOnInvalidRequest below;
//   - invalid plugin config: TestInvalidPluginConfig and
//     TestUnreadablePluginConfig;
//   - invalid metadata_host: TestInvalidMetadataHost;
//   - omitted em_file_path in file mode: TestFileModeRequiresFilePath and
//     TestFileModeWithoutPluginConfig;
//   - network failure: TestNetworkErrorExhaustsRetries;
//   - network timeout: TestPerRequestTimeoutExhaustsRetries;
//   - missing file in file mode: TestFileModeMissingFile.

package e2etest

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"community/goog-gpu-health-recovery/gpu-health-recovery/spec/plugin/gce_emergent_maintenance/e2etest/fakemds"

	"github.com/google/go-cmp/cmp"
)

// TestRawOutputMDSVerbatim checks that in mds mode upcoming_maintenance is
// the final attempt's HTTP body, byte for byte.
func TestRawOutputMDSVerbatim(t *testing.T) {
	t.Parallel()
	const prettyPrinted = `{
  "can_reschedule":   "true",
  "latest_window_start_time": "2026-11-05T02:00:00Z",
  "maintenance_status": "PENDING",
  "type": "UNSCHEDULED",
  "window_end_time": "2026-11-05T04:00:00Z",
  "window_start_time": "2026-11-05T02:00:00Z"
}
`
	tests := []struct {
		name string
		body string
		want map[string]any
	}{
		{name: "compact_object", body: t1EmergentPending, want: t1Values},
		{name: "pretty_printed_object", body: prettyPrinted, want: t1Values},
		{name: "json_string_NONE", body: `"NONE"`, want: noneValues},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r, _ := runMDSBody(t, 200, tc.body)

			wantValues(t, r, tc.want)
			wantRawOutput(t, r, "mds", tc.body)
		})
	}
}

// TestRawOutputMDSFinalAttempt checks that after a retry,
// upcoming_maintenance is the body of the attempt that succeeded.
func TestRawOutputMDSFinalAttempt(t *testing.T) {
	t.Parallel()
	mds := startMDS(t,
		fakemds.Step{Status: 500, Body: "first attempt failed"},
		fakemds.Step{Body: t1EmergentPending},
	)

	r := runPlugin(t, checkMDS(mds, reqValidMDS))

	wantValues(t, r, t1Values)
	wantRawOutput(t, r, "mds", t1EmergentPending)
}

// TestRawOutputFileObject checks that in file mode with a JSON object,
// upcoming_maintenance is that object as a compact JSON string. Key order is
// not fixed, so the test compares the decoded object.
func TestRawOutputFileObject(t *testing.T) {
	t.Parallel()
	const content = `{
  "upcoming_maintenance": {
    "maintenance_status": "PENDING",
    "type": "UNSCHEDULED",
    "can_reschedule": true,
    "window_start_time": "2026-11-05T02:00:00Z"
  }
}
`
	want := map[string]any{
		"maintenance_status": "PENDING",
		"type":               "UNSCHEDULED",
		"can_reschedule":     true,
		"window_start_time":  "2026-11-05T02:00:00Z",
	}

	r := runFileContent(t, content)

	wantValues(t, r, emValues("PENDING", "UNSCHEDULED", true, true))
	wantSource(t, r, "file")
	payload := []byte(r.raw.UpcomingMaintenance)
	var got map[string]any
	if err := json.Unmarshal(payload, &got); err != nil {
		t.Fatalf("upcoming_maintenance = %q, want a JSON object: %v", payload, err)
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("upcoming_maintenance object mismatch (-want +got):\n%s", diff)
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, payload); err != nil || !bytes.Equal(compact.Bytes(), payload) {
		t.Errorf("upcoming_maintenance = %q, want compact JSON", payload)
	}
}

// TestRawOutputFileStringOrAbsent checks that in file mode a string
// upcoming_maintenance is copied as is, and a null or omitted one gives "".
func TestRawOutputFileStringOrAbsent(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		content     string
		wantPayload string
	}{
		{name: "string_NONE", content: `{"upcoming_maintenance":"NONE"}`, wantPayload: "NONE"},
		{name: "null", content: `{"upcoming_maintenance":null}`, wantPayload: ""},
		{name: "omitted", content: `{}`, wantPayload: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := runFileContent(t, tc.content)

			wantValues(t, r, noneValues)
			wantRawOutput(t, r, "file", tc.wantPayload)
		})
	}
}

// TestRawOutputSourceOnInvalidRequest checks requests that name source "file"
// but fail validation: the wrapper's source is "file" only for a valid
// file-mode request, so here it is "mds", even with em_file_path set to a
// valid file.
func TestRawOutputSourceOnInvalidRequest(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		args  []string
		stdin string
	}{
		{
			name:  "unsupported_schema_version",
			args:  []string{"check"},
			stdin: `{"schema_version":"v2","request":{"test_id":"emergent-maintenance-check","params":{"source":"file"}}}`,
		},
		{
			name:  "unsupported_subcommand",
			args:  []string{"foo"},
			stdin: reqValidFile,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mds := startMDS(t, fakemds.Step{Body: t2ScheduledPending})
			path := writeEMFile(t, fileWrapper(t1EmergentPending))
			inv := checkFile(mds, tc.stdin, path)
			inv.args = tc.args

			r := runPlugin(t, inv)

			wantRejectedWithoutQuery(t, r, mds)
		})
	}
}

// TestRawOutputOnFailedFinalAttempt checks that a TestPluginError carries the
// final attempt's body, whether the attempt failed on its HTTP status or on
// parsing. Bodies with quotes, backslashes, control characters, and non-ASCII
// text must survive the two layers of JSON encoding.
func TestRawOutputOnFailedFinalAttempt(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		status int
		body   string
	}{
		{name: "http_404_body", status: 404, body: "not found"},
		{name: "unparseable_200_body", status: 200, body: "{bad"},
		{name: "body_needing_escapes", status: 404, body: "not found: \"quoted\" back\\slash\nnew line\ttab <&> \u00e9\u4e16"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r, mds := runMDSBody(t, tc.status, tc.body)

			wantError(t, r)
			wantRequests(t, mds, maxAttempts)
			wantRawOutput(t, r, "mds", tc.body)
		})
	}
}

// TestOversizedBodyRejected checks that a body over 1 MiB is unparsable, is
// not copied into raw_output, and causes the plugin to stop reading instead
// of consuming the whole stream.
//
// The body is a valid t1EmergentPending payload followed by whitespace, so a
// plugin with no size limit or an off-by-one cap would parse it and report
// pending emergent maintenance.
func TestOversizedBodyRejected(t *testing.T) {
	t.Parallel()

	t.Run("one_byte_over_1MiB", func(t *testing.T) {
		t.Parallel()
		body := t1EmergentPending + strings.Repeat(" ", (1<<20)+1-len(t1EmergentPending))

		r, mds := runMDSBody(t, 200, body)

		wantReasonContains(t, r, "parsing upcoming-maintenance payload: ")
		wantRawOutput(t, r, "mds", "")
		wantRequests(t, mds, maxAttempts)
	})

	t.Run("stream_64MiB", func(t *testing.T) {
		t.Parallel()
		// More than the kernel can buffer for a client that has stopped reading.
		const pad = 64 << 20
		mds := startMDS(t, fakemds.Step{Body: t1EmergentPending, Pad: pad})

		r := runPlugin(t, checkMDS(mds, reqValidMDS))

		wantReasonContains(t, r, "parsing upcoming-maintenance payload: ")
		wantRawOutput(t, r, "mds", "")
		wantRequests(t, mds, maxAttempts)
		if !mds.WaitForResponses(maxAttempts, runDeadline) {
			t.Fatalf("fake MDS is still sending a response %v after the plugin exited", runDeadline)
		}
		for i, req := range mds.Requests() {
			if total := int64(len(t1EmergentPending) + pad); req.Sent >= total {
				t.Errorf("attempt %d: plugin read the whole %d-byte body, want it to stop reading at 1 MiB", i+1, total)
			}
		}
	})
}

// TestExact1MiBBodyAccepted checks the inclusive lower side of the 1 MiB
// HTTP body cap: a response body of exactly 1 MiB is accepted and preserved
// in raw_output.
func TestExact1MiBBodyAccepted(t *testing.T) {
	t.Parallel()
	body := t1EmergentPending + strings.Repeat(" ", (1<<20)-len(t1EmergentPending))

	r, mds := runMDSBody(t, 200, body)

	wantValues(t, r, t1Values)
	wantRawOutput(t, r, "mds", body)
	wantRequests(t, mds, 1)
}

// TestNonUTF8BodyRejected checks that a body that is not valid UTF-8 is
// unparsable and is not copied into raw_output in either mds mode or file
// mode.
//
// Apart from the two invalid bytes the body is a valid PENDING payload, so a
// plugin that doesn't check the encoding would parse it.
func TestNonUTF8BodyRejected(t *testing.T) {
	t.Parallel()
	const body = `{"can_reschedule":"true","maintenance_status":"PENDING","note":"` + "\xff\xfe" + `","type":"UNSCHEDULED"}`

	t.Run("mds", func(t *testing.T) {
		t.Parallel()

		r, mds := runMDSBody(t, 200, body)

		wantReasonContains(t, r, "parsing upcoming-maintenance payload: ")
		wantRawOutput(t, r, "mds", "")
		wantRequests(t, mds, maxAttempts)
	})

	t.Run("file", func(t *testing.T) {
		t.Parallel()

		r := runFileContent(t, fileWrapper(body))

		wantReasonContains(t, r, "parsing upcoming-maintenance payload: ")
		wantRawOutput(t, r, "file", "")
		wantFileRetries(t, r)
	})
}
