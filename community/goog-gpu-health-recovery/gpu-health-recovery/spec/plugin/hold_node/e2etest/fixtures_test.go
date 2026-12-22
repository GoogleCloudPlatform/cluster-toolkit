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

// Test fixtures: request envelopes and the expected command, message, and
// error reasons. The envelopes are short strings defined here or inline in the
// tests, so a failure shows the exact bytes the plugin was given.

package e2etest

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

const (
	// holdAction is the only action the plugin serves.
	holdAction = "hold-node"
	// holdInstruction is the message of every response and the instruction
	// that the command prints.
	holdInstruction = "Continue to monitor this node: keep it drained and do not repair or report it on its own yet. Once a threshold number of other nodes in the same NVLink domain have also reached this state (recommended: 3), have the whole domain repaired together by reporting the sub-block as faulty (https://docs.cloud.google.com/ai-hypercomputer/docs/manage/report-faulty-sub-block) or opening a support ticket."
	// holdCommand is the command of every response.
	holdCommand = "echo '" + holdInstruction + "'"

	// reqCanonical is the canonical valid request envelope.
	reqCanonical = `{"schema_version":"v1","request":{"context":{"action":"hold-node","node":{"instance_name":"a4x-node-01","zone":"us-central1-a","boot_id":"0f8e7d6c-0000-0000-0000-000000000000"},"targets":[{"kind":"NODE"}]},"parameters":{}}}`

	// fullJourney is a fully populated JourneyContext.
	fullJourney = `{"journey_id":"7c9e6679-7425-40de-944b-e07fc1f90ae7","attempt":2,"failures":[{"check_id":"gpu_xid_79","entity":{"node":{}},"values":{"xid_counts":{"79":1}},"messages":["XID 79 observed"]}],"diagnosis":[{"entity":{"node":{}},"verdicts":[{"id":"gpu_xid_79","category":"UNRECOVERABLE_GPU_ERROR"}]}],"actions_taken":[{"attempt":1,"action":"reboot-os","timestamp":"2026-11-16T20:00:00Z","boot_id":"aaaa0000-0000-0000-0000-000000000000"}],"journey_log_dir":"/var/log/gpu-health-recovery/journey_logs/7c9e6679-7425-40de-944b-e07fc1f90ae7"}`
)

// Fixed error reasons that quote no value. For decoding errors, only the
// prefix is fixed.
const (
	decodingPrefix       = "decoding request:"
	missingRequestReason = "invalid request: request is missing"
	missingContextReason = "invalid request: context is missing"
	invalidTargetsReason = "invalid targets: want exactly 1 NODE target"
	// oversizedReason is the whole reason for a stdin larger than
	// maxRequestBytes. Unlike the other decoding reasons, none of it comes
	// from the Go standard library, so all of it is fixed.
	oversizedReason = "decoding request: request is larger than 16777216 bytes"
)

// maxRequestBytes is the largest stdin the plugin accepts (16 MiB).
const maxRequestBytes = 16 << 20

// padTo returns s followed by spaces, size bytes in all. Whitespace after an
// envelope is allowed, so padding changes only the size of a request.
func padTo(t testing.TB, s string, size int) string {
	t.Helper()
	if len(s) > size {
		t.Fatalf("cannot pad %d bytes to %d bytes", len(s), size)
	}
	return s + strings.Repeat(" ", size-len(s))
}

// unsupportedVersionReason returns the reason for a request whose
// schema_version is version. A missing or null version is "".
func unsupportedVersionReason(version string) string {
	return fmt.Sprintf("unsupported schema_version %q, want %q", version, "v1")
}

// unsupportedActionReason returns the reason for a request whose
// context.action is action. A missing or null action is "".
func unsupportedActionReason(action string) string {
	return fmt.Sprintf("unsupported action %q, want %q", action, holdAction)
}

// request holds the raw JSON text of each member of a request envelope. An
// empty string omits the member. Tests start from canonicalRequest and
// replace one member.
type request struct {
	version    string
	action     string
	node       string
	targets    string
	journey    string
	parameters string
}

// canonicalRequest returns the members of reqCanonical.
func canonicalRequest() request {
	return request{
		version:    `"v1"`,
		action:     `"hold-node"`,
		node:       `{"instance_name":"a4x-node-01","zone":"us-central1-a","boot_id":"0f8e7d6c-0000-0000-0000-000000000000"}`,
		targets:    `[{"kind":"NODE"}]`,
		parameters: `{}`,
	}
}

// editRequest returns the canonical request after edit changed it.
func editRequest(edit func(*request)) string {
	req := canonicalRequest()
	edit(&req)
	return req.String()
}

// String returns the envelope as compact JSON.
func (r request) String() string {
	member := func(key, value string) string {
		if value == "" {
			return ""
		}
		return `"` + key + `":` + value
	}
	join := func(members ...string) string {
		var set []string
		for _, m := range members {
			if m != "" {
				set = append(set, m)
			}
		}
		return "{" + strings.Join(set, ",") + "}"
	}
	context := join(member("action", r.action), member("node", r.node), member("targets", r.targets))
	req := join(member("context", context), member("journey", r.journey), member("parameters", r.parameters))
	return join(member("schema_version", r.version), member("request", req))
}

// quoteJSON returns s as a JSON string.
func quoteJSON(t testing.TB, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("marshal %q: %v", s, err)
	}
	return string(b)
}

// ignoredKey1 and ignoredKey2 are unique parameter keys that cannot occur in
// the plugin's logs by accident. Tests that check stderr for a key name use
// them so that a match can only come from the plugin logging the key.
const (
	ignoredKey1 = "zz_ignored_key_1"
	ignoredKey2 = "zz_ignored_key_2"
)
