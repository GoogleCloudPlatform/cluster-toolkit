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

package gceemergentmaintenance

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/google/go-cmp/cmp"
)

// Unit tests of the execute subcommand, the CTM recovery plugin. The
// black-box tests of the binary are in ../../e2etest.

const (
	// recoveryRequestNode is the canonical request envelope, and
	// recoveryCommandNode is the command the plugin formats for it.
	recoveryRequestNode = `{"schema_version":"v1","request":{"context":{"action":"approve-emergent-maintenance","node":{"instance_name":"node-from-ctx","zone":"us-central1-a"},"targets":[{"kind":"NODE"}]},"parameters":{}}}`
	recoveryCommandNode = "gcloud compute instances perform-maintenance node-from-ctx --zone=us-central1-a"
)

// commandRE is what every command the plugin writes must match.
var commandRE = regexp.MustCompile(`^gcloud compute instances perform-maintenance [a-z]([-a-z0-9]{0,61}[a-z0-9])? --zone=(projects/[a-z0-9-]{1,63}/zones/)?[a-z]([-a-z0-9]{0,61}[a-z0-9])?$`)

// recoveryRequestWith returns the canonical request envelope with context
// replaced by the JSON object reqContext.
func recoveryRequestWith(reqContext string) string {
	return `{"schema_version":"v1","request":{"context":` + reqContext + `,"parameters":{}}}`
}

// recoveryRequestWithNode returns the canonical request envelope with
// context.node replaced by the JSON value node.
func recoveryRequestWithNode(node string) string {
	return recoveryRequestWith(`{"action":"approve-emergent-maintenance","node":` + node + `,"targets":[{"kind":"NODE"}]}`)
}

// recoveryRequestFor returns the canonical request envelope for the instance
// name and zone.
func recoveryRequestFor(t *testing.T, name, zone string) string {
	t.Helper()
	var node bytes.Buffer
	if err := writeJSON(&node, map[string]string{"instance_name": name, "zone": zone}); err != nil {
		t.Fatalf("encoding context.node: %v", err)
	}
	return recoveryRequestWithNode(node.String())
}

// runExecuteWith runs `execute` in-process with stdin and no plugin config.
func runExecuteWith(t *testing.T, stdin string) pluginRun {
	t.Helper()
	return runPlugin(context.Background(), []string{"execute"}, stdin, noConfig(t))
}

// assertCommand checks that got is a response envelope with the command want
// and exit code 0.
func assertCommand(t *testing.T, got pluginRun, want string) {
	t.Helper()
	if got.code != 0 {
		t.Errorf("Run([execute]) = %d, want 0 (stdout %q)", got.code, got.stdout)
	}
	envelope := decodeStdout[recoveryEnvelope](t, got.stdout)
	wantEnvelope := recoveryEnvelope{SchemaVersion: "v1", Response: &recoveryPluginResponse{Command: want}}
	if diff := cmp.Diff(wantEnvelope, envelope); diff != "" {
		t.Errorf("Run([execute]) envelope mismatch (-want +got):\n%s", diff)
	}
}

// errorReason checks that got is an error envelope with exit code 1 and
// returns its reason.
func errorReason(t *testing.T, got pluginRun) string {
	t.Helper()
	if got.code != 1 {
		t.Errorf("Run([execute]) = %d, want 1 (stdout %q)", got.code, got.stdout)
	}
	envelope := decodeStdout[recoveryEnvelope](t, got.stdout)
	if envelope.SchemaVersion != "v1" || envelope.Response != nil || envelope.Error == nil {
		t.Fatalf("Run([execute]) wrote %q, want an error envelope with schema_version \"v1\"", got.stdout)
	}
	return envelope.Error.Reason
}

func TestExecute_CanonicalRequest(t *testing.T) {
	got := runExecuteWith(t, recoveryRequestNode)

	assertCommand(t, got, recoveryCommandNode)
	if want := `{"schema_version":"v1","response":{"command":"` + recoveryCommandNode + `"}}` + "\n"; got.stdout != want {
		t.Errorf("Run([execute]) wrote %q, want %q", got.stdout, want)
	}
	if got.stderr != "" {
		t.Errorf("Run([execute]) wrote %q to stderr, want nothing", got.stderr)
	}
}

func TestExecute_AcceptedRequests(t *testing.T) {
	const reqContext = `{"action":"approve-emergent-maintenance","node":{"instance_name":"node-from-ctx","zone":"us-central1-a"},"targets":[{"kind":"NODE"}]}`
	tests := []struct {
		name  string
		stdin string
	}{
		{name: "surrounding_whitespace", stdin: " \n" + recoveryRequestNode + "\n\t "},
		{name: "parameters_omitted", stdin: `{"schema_version":"v1","request":{"context":` + reqContext + `}}`},
		{name: "parameters_null", stdin: `{"schema_version":"v1","request":{"context":` + reqContext + `,"parameters":null}}`},
		{name: "parameters_source_file", stdin: `{"schema_version":"v1","request":{"context":` + reqContext + `,"parameters":{"source":"file"}}}`},
		{name: "parameters_value_not_a_string", stdin: `{"schema_version":"v1","request":{"context":` + reqContext + `,"parameters":{"k":{"a":[]},"n":null}}}`},
		{name: "journey_null", stdin: `{"schema_version":"v1","request":{"context":` + reqContext + `,"journey":null}}`},
		{name: "journey_object", stdin: `{"schema_version":"v1","request":{"context":` + reqContext + `,"journey":{"journey_id":"j","attempt":2}}}`},
		{name: "journey_not_an_object", stdin: `{"schema_version":"v1","request":{"context":` + reqContext + `,"journey":"x"}}`},
		{name: "unknown_envelope_field", stdin: `{"schema_version":"v1","future":[1],"request":{"context":` + reqContext + `}}`},
		{name: "unknown_request_field", stdin: `{"schema_version":"v1","request":{"future":{},"context":` + reqContext + `}}`},
		{name: "unknown_context_field", stdin: recoveryRequestWith(`{"future":1,"action":"approve-emergent-maintenance","node":{"instance_name":"node-from-ctx","zone":"us-central1-a"},"targets":[{"kind":"NODE"}]}`)},
		{name: "boot_id", stdin: recoveryRequestWithNode(`{"instance_name":"node-from-ctx","zone":"us-central1-a","boot_id":"b1"}`)},
		{name: "boot_id_not_a_string", stdin: recoveryRequestWithNode(`{"instance_name":"node-from-ctx","zone":"us-central1-a","boot_id":5}`)},
		{name: "ignored_target_fields", stdin: recoveryRequestWith(`{"action":"approve-emergent-maintenance","node":{"instance_name":"node-from-ctx","zone":"us-central1-a"},"targets":[{"kind":"NODE","gpu_index":"x","uuid":3}]}`)},
		{name: "field_names_are_case_sensitive", stdin: recoveryRequestWithNode(`{"instance_name":"node-from-ctx","zone":"us-central1-a","Instance_Name":"other","ZONE":"other"}`)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := runExecuteWith(t, tc.stdin)

			assertCommand(t, got, recoveryCommandNode)
		})
	}
}

func TestExecute_RejectedRequests(t *testing.T) {
	const (
		node      = `{"instance_name":"node-from-ctx","zone":"us-central1-a"}`
		emptyName = "invalid context.node: instance_name is empty"
		emptyZone = "invalid context.node: zone is empty"
		targets   = "invalid targets: want exactly 1 NODE target"
	)
	withAction := func(action string) string {
		return recoveryRequestWith(`{"action":` + action + `,"node":` + node + `,"targets":[{"kind":"NODE"}]}`)
	}
	withTargets := func(targets string) string {
		return recoveryRequestWith(`{"action":"approve-emergent-maintenance","node":` + node + `,"targets":` + targets + `}`)
	}
	tests := []struct {
		name  string
		stdin string
		// want is the exact reason. When wantPrefix is set instead, the reason
		// starts with it and the rest is the JSON decoder's text.
		want       string
		wantPrefix string
	}{
		// stdin is not exactly one JSON document.
		{name: "empty_stdin", stdin: "", wantPrefix: "decoding request: "},
		{name: "whitespace_only", stdin: " \n", wantPrefix: "decoding request: "},
		{name: "truncated", stdin: `{"schema_version":"v1"`, wantPrefix: "decoding request: "},
		{name: "trailing_data", stdin: recoveryRequestNode + "x", wantPrefix: "decoding request: "},
		{name: "two_envelopes", stdin: recoveryRequestNode + recoveryRequestNode, wantPrefix: "decoding request: "},
		{name: "utf8_bom", stdin: "\xef\xbb\xbf" + recoveryRequestNode, wantPrefix: "decoding request: "},
		{name: "invalid_utf8", stdin: "\xff" + recoveryRequestNode, want: "decoding request: stdin is not valid UTF-8"},
		{name: "invalid_utf8_in_ignored_field", stdin: `{"schema_version":"v1","future":"` + "\xff" + `","request":{}}`, want: "decoding request: stdin is not valid UTF-8"},

		// The envelope is not a JSON object.
		{name: "envelope_null", stdin: `null`, want: "decoding request: envelope must be a JSON object, got null"},
		{name: "envelope_array", stdin: `[]`, want: "decoding request: envelope must be a JSON object, got []"},
		{name: "envelope_string", stdin: `"x"`, want: `decoding request: envelope must be a JSON object, got "x"`},
		{name: "envelope_number", stdin: `1`, want: "decoding request: envelope must be a JSON object, got 1"},

		// schema_version, which is checked before request is looked at.
		{name: "version_number", stdin: `{"schema_version":1,"request":{}}`, want: "decoding request: schema_version must be a string, got 1"},
		{name: "version_omitted", stdin: `{"request":{}}`, want: `unsupported schema_version "", want "v1"`},
		{name: "version_null", stdin: `{"schema_version":null,"request":{}}`, want: `unsupported schema_version "", want "v1"`},
		{name: "version_v2", stdin: `{"schema_version":"v2","request":{}}`, want: `unsupported schema_version "v2", want "v1"`},
		{name: "version_without_v_prefix", stdin: `{"schema_version":"1","request":{}}`, want: `unsupported schema_version "1", want "v1"`},
		{name: "version_under_another_key", stdin: `{"protocol_version":"1","request":{}}`, want: `unsupported schema_version "", want "v1"`},
		{name: "version_padded", stdin: `{"schema_version":" v1","request":{}}`, want: `unsupported schema_version " v1", want "v1"`},
		{name: "version_v2_and_request_of_wrong_type", stdin: `{"schema_version":"v2","request":"x"}`, want: `unsupported schema_version "v2", want "v1"`},
		{name: "version_number_and_unsupported_action", stdin: `{"schema_version":1,"request":{"context":{"action":"hold-node"}}}`, want: "decoding request: schema_version must be a string, got 1"},
		{name: "bare_request", stdin: `{"context":{"action":"approve-emergent-maintenance"},"parameters":{}}`, want: `unsupported schema_version "", want "v1"`},

		// A field the plugin reads has the wrong JSON type. This is checked
		// before any value.
		{name: "request_array", stdin: `{"schema_version":"v1","request":[]}`, want: "decoding request: request must be an object, got []"},
		{name: "context_string", stdin: `{"schema_version":"v1","request":{"context":"x"}}`, want: `decoding request: request.context must be an object, got "x"`},
		{name: "action_number", stdin: withAction(`1`), want: "decoding request: request.context.action must be a string, got 1"},
		{name: "node_string", stdin: recoveryRequestWithNode(`"x"`), want: `decoding request: request.context.node must be an object, got "x"`},
		{name: "instance_name_number", stdin: recoveryRequestWithNode(`{"instance_name":1,"zone":"us-central1-a"}`), want: "decoding request: request.context.node.instance_name must be a string, got 1"},
		{name: "zone_number", stdin: recoveryRequestWithNode(`{"instance_name":"node-from-ctx","zone":1}`), want: "decoding request: request.context.node.zone must be a string, got 1"},
		{name: "targets_object", stdin: withTargets(`{}`), want: "decoding request: request.context.targets must be an array, got {}"},
		{name: "targets_string", stdin: withTargets(`"NODE"`), want: `decoding request: request.context.targets must be an array, got "NODE"`},
		{name: "target_string", stdin: withTargets(`["NODE"]`), want: `decoding request: request.context.targets[0] must be an object, got "NODE"`},
		{name: "target_kind_number", stdin: withTargets(`[{"kind":"NODE"},{"kind":1}]`), want: "decoding request: request.context.targets[1].kind must be a string, got 1"},
		{name: "parameters_array", stdin: `{"schema_version":"v1","request":{"context":{},"parameters":[]}}`, want: "decoding request: request.parameters must be an object, got []"},
		{name: "wrong_type_and_unsupported_action", stdin: recoveryRequestWith(`{"action":"hold-node","node":` + node + `,"targets":"NODE"}`), want: `decoding request: request.context.targets must be an array, got "NODE"`},

		// request and request.context must be present.
		{name: "request_omitted", stdin: `{"schema_version":"v1"}`, want: "invalid request: request is missing"},
		{name: "request_null", stdin: `{"schema_version":"v1","request":null}`, want: "invalid request: request is missing"},
		{name: "request_empty", stdin: `{"schema_version":"v1","request":{}}`, want: "invalid request: context is missing"},
		{name: "context_null", stdin: `{"schema_version":"v1","request":{"context":null}}`, want: "invalid request: context is missing"},
		{name: "context_empty", stdin: `{"schema_version":"v1","request":{"context":{}}}`, want: `unsupported action "", want "approve-emergent-maintenance"`},

		// context.action.
		{name: "action_null", stdin: withAction(`null`), want: `unsupported action "", want "approve-emergent-maintenance"`},
		{name: "action_other", stdin: withAction(`"reboot-os"`), want: `unsupported action "reboot-os", want "approve-emergent-maintenance"`},
		{name: "action_uppercase", stdin: withAction(`"APPROVE-EMERGENT-MAINTENANCE"`), want: `unsupported action "APPROVE-EMERGENT-MAINTENANCE", want "approve-emergent-maintenance"`},
		{name: "action_padded", stdin: withAction(`" approve-emergent-maintenance"`), want: `unsupported action " approve-emergent-maintenance", want "approve-emergent-maintenance"`},

		// context.targets.
		{name: "targets_null", stdin: withTargets(`null`), want: targets},
		{name: "targets_empty", stdin: withTargets(`[]`), want: targets},
		{name: "targets_gpu", stdin: withTargets(`[{"kind":"GPU","uuid":"GPU-1"}]`), want: targets},
		{name: "targets_two_nodes", stdin: withTargets(`[{"kind":"NODE"},{"kind":"NODE"}]`), want: targets},
		{name: "targets_node_and_gpu", stdin: withTargets(`[{"kind":"NODE"},{"kind":"GPU"}]`), want: targets},
		{name: "targets_lowercase_kind", stdin: withTargets(`[{"kind":"node"}]`), want: targets},
		{name: "targets_no_kind", stdin: withTargets(`[{}]`), want: targets},

		// context.node must set both values. Empty means exactly "".
		{name: "node_omitted", stdin: recoveryRequestWith(`{"action":"approve-emergent-maintenance","targets":[{"kind":"NODE"}]}`), want: emptyName},
		{name: "node_null", stdin: recoveryRequestWithNode(`null`), want: emptyName},
		{name: "node_empty", stdin: recoveryRequestWithNode(`{}`), want: emptyName},
		{name: "node_boot_id_only", stdin: recoveryRequestWithNode(`{"boot_id":"b1"}`), want: emptyName},
		{name: "both_empty", stdin: recoveryRequestWithNode(`{"instance_name":"","zone":""}`), want: emptyName},
		{name: "name_null", stdin: recoveryRequestWithNode(`{"instance_name":null,"zone":"us-central1-a"}`), want: emptyName},
		{name: "zone_omitted", stdin: recoveryRequestWithNode(`{"instance_name":"node-from-ctx"}`), want: emptyZone},
		{name: "zone_empty", stdin: recoveryRequestWithNode(`{"instance_name":"node-from-ctx","zone":""}`), want: emptyZone},
		{name: "name_whitespace_zone_empty", stdin: recoveryRequestWithNode(`{"instance_name":" \t","zone":""}`), want: emptyZone},
		{name: "name_whitespace_zone_valid", stdin: recoveryRequestWithNode(`{"instance_name":"   ","zone":"us-central1-a"}`), want: `invalid context.node.instance_name "   "`},
		{name: "name_valid_zone_whitespace", stdin: recoveryRequestWithNode(`{"instance_name":"node-from-ctx","zone":" \t"}`), want: `invalid context.node.zone " \t"`},
		{name: "both_padded", stdin: recoveryRequestWithNode(`{"instance_name":" node-from-ctx\n","zone":"\tus-central1-a "}`), want: `invalid context.node.instance_name " node-from-ctx\n"`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := runExecuteWith(t, tc.stdin)

			reason := errorReason(t, got)
			switch {
			case tc.wantPrefix != "":
				if !strings.HasPrefix(reason, tc.wantPrefix) || reason == tc.wantPrefix {
					t.Errorf("Run([execute]) reason = %q, want prefix %q followed by a cause", reason, tc.wantPrefix)
				}
			case reason != tc.want:
				t.Errorf("Run([execute]) reason = %q, want %q", reason, tc.want)
			}
		})
	}
}

// Identifier corpus of valid, invalid, and hostile instance names and zones.
var (
	name63 = "a" + strings.Repeat("b", 61) + "c"
	name64 = "a" + strings.Repeat("b", 62) + "c"

	// hostileIdentifiers hold shell metacharacters or look like options.
	hostileIdentifiers = []string{"a;id", "$(id)", "`id`", "a&&id", "a>out", "'a'", `"a"`, "a b", "a --project=evil", "--project=evil", "-h"}

	validNames   = []string{"a", "a1", "a4x-node-01", name63}
	invalidNames = append([]string{
		name64, "A4X-NODE-01", "1node", "-node", "node-", "node_01", "node.c.my-project.internal", "nœud-01", "a4x node",
		"a4x\nnode", " a4x-node-01", "a4x-node-01\n", " \t", "<html>502 Bad Gateway</html>",
	}, hostileIdentifiers...)

	validZones = []string{
		"us-central1-a", name63,
		"projects/123456789/zones/us-central1-a",
		"projects/my-project/zones/europe-west4-b",
		"projects/123456789/zones/" + name63,
		"projects/" + strings.Repeat("p", 63) + "/zones/us-central1-a",
		// The project segment has no first-character rule, and this value is
		// harmless inside the single --zone= argument.
		"projects/-h/zones/us-central1-a",
	}
	invalidZones = withHostileZones([]string{
		"projects/invalid", "zones/us-central1-a", "projects/123456789/zones/", "projects/123456789/zones/us-central1-a/",
		"projects/123456789/zones/us-central1-a/extra", "/us-central1-a", "projects//zones/us-central1-a",
		"projects/123456789/regions/us-central1",
		"https://www.googleapis.com/compute/v1/projects/p/zones/us-central1-a",
		"US-CENTRAL1-A", "projects/123456789/zones/US-CENTRAL1-A", "projects/My-Project/zones/us-central1-a",
		"projects/example.com:my-project/zones/us-central1-a", "us_central1_a",
		name64, "projects/123456789/zones/" + name64, "projects/" + strings.Repeat("p", 64) + "/zones/us-central1-a",
		"\tus-central1-a", "us-central1-a ", "us-central1-a\n", " ",
	})
)

// withHostileZones returns zones followed by every hostile identifier as a
// bare zone, as the zone of a qualified path, and as its project. The one
// exception is -h as the project, which is valid.
func withHostileZones(zones []string) []string {
	for _, hostile := range hostileIdentifiers {
		zones = append(zones, hostile, "projects/123456789/zones/"+hostile)
		if hostile != "-h" {
			zones = append(zones, "projects/"+hostile+"/zones/us-central1-a")
		}
	}
	return zones
}

func TestExecute_ValidIdentityIsCopiedUnchanged(t *testing.T) {
	for _, name := range validNames {
		t.Run("name/"+name, func(t *testing.T) {
			got := runExecuteWith(t, recoveryRequestFor(t, name, "us-central1-a"))

			assertCommand(t, got, "gcloud compute instances perform-maintenance "+name+" --zone=us-central1-a")
		})
	}
	for _, zone := range validZones {
		t.Run("zone/"+zone, func(t *testing.T) {
			got := runExecuteWith(t, recoveryRequestFor(t, "a4x-node-01", zone))

			assertCommand(t, got, "gcloud compute instances perform-maintenance a4x-node-01 --zone="+zone)
		})
	}
}

func TestExecute_InvalidIdentityIsRejected(t *testing.T) {
	for _, name := range invalidNames {
		t.Run(fmt.Sprintf("name/%q", name), func(t *testing.T) {
			got := runExecuteWith(t, recoveryRequestFor(t, name, "us-central1-a"))

			if reason, want := errorReason(t, got), fmt.Sprintf("invalid context.node.instance_name %q", name); reason != want {
				t.Errorf("Run([execute]) reason = %q, want %q", reason, want)
			}
		})
	}
	for _, zone := range invalidZones {
		t.Run(fmt.Sprintf("zone/%q", zone), func(t *testing.T) {
			got := runExecuteWith(t, recoveryRequestFor(t, "a4x-node-01", zone))

			if reason, want := errorReason(t, got), fmt.Sprintf("invalid context.node.zone %q", zone); reason != want {
				t.Errorf("Run([execute]) reason = %q, want %q", reason, want)
			}
		})
	}
}

func TestExecute_LogsEveryParametersKey(t *testing.T) {
	stdin := `{"schema_version":"v1","request":{"context":{"action":"approve-emergent-maintenance","node":{"instance_name":"node-from-ctx","zone":"us-central1-a"},"targets":[{"kind":"NODE"}]},"parameters":{"zz_key_2":null,"source":"mds","zz_key_1":1}}}`

	got := runExecuteWith(t, stdin)

	assertCommand(t, got, recoveryCommandNode)
	want := "gce-emergent-maintenance-plugin: ignoring parameters key source\n" +
		"gce-emergent-maintenance-plugin: ignoring parameters key zz_key_1\n" +
		"gce-emergent-maintenance-plugin: ignoring parameters key zz_key_2\n"
	if diff := cmp.Diff(want, got.stderr); diff != "" {
		t.Errorf("Run([execute]) stderr mismatch (-want +got):\n%s", diff)
	}
}

func TestExecute_LogsParametersKeysOfAnInvalidRequest(t *testing.T) {
	stdin := `{"schema_version":"v1","request":{"context":{"action":"approve-emergent-maintenance","node":{"instance_name":"node-from-ctx"},"targets":[{"kind":"NODE"}]},"parameters":{"zz_key_1":"x"}}}`

	got := runExecuteWith(t, stdin)

	if reason, want := errorReason(t, got), "invalid context.node: zone is empty"; reason != want {
		t.Errorf("Run([execute]) reason = %q, want %q", reason, want)
	}
	if !strings.Contains(got.stderr, "zz_key_1") {
		t.Errorf("Run([execute]) wrote %q to stderr, want it to name the key %q", got.stderr, "zz_key_1")
	}
}

func TestExecute_DoesNotUseThePluginConfig(t *testing.T) {
	mds := startFakeMDS(t, respond(200, payloadEmergentPending))
	configs := map[string]string{
		"valid_for_check": writeConfig(t, map[string]string{"metadata_host": mds.host(), "em_file_path": "/nonexistent/em.json"}),
		"not_json":        writeConfigFile(t, "not JSON"),
		"unknown_key":     writeConfigFile(t, `{"extra":"x"}`),
	}

	for name, cfg := range configs {
		t.Run(name, func(t *testing.T) {
			got := runPlugin(context.Background(), []string{"execute"}, recoveryRequestNode, cfg)

			assertCommand(t, got, recoveryCommandNode)
		})
	}
	if n := mds.connCount(); n != 0 {
		t.Errorf("Run([execute]) opened %d connections to metadata_host, want 0", n)
	}
}

func TestRun_ExtraArgumentAfterExecute(t *testing.T) {
	stdin := strings.NewReader(recoveryRequestNode)
	var stdout, stderr bytes.Buffer

	code := Run(context.Background(), []string{"execute", "extra"}, Env{Stdin: stdin, Stdout: &stdout, Stderr: &stderr})

	got := pluginRun{code: code, stdout: stdout.String(), stderr: stderr.String()}
	if reason, want := errorReason(t, got), `unsupported subcommand "execute extra", want "check" or "execute"`; reason != want {
		t.Errorf("Run([execute extra]) reason = %q, want %q", reason, want)
	}
	if got, want := stdin.Len(), len(recoveryRequestNode); got != want {
		t.Errorf("Run([execute extra]) left %d unread bytes on stdin, want %d", got, want)
	}
}

func TestExecute_StdinReadError(t *testing.T) {
	var stdout, stderr bytes.Buffer

	code := Run(context.Background(), []string{"execute"}, Env{
		Stdin:  &failingReader{err: errors.New("stdin is broken")},
		Stdout: &stdout,
		Stderr: &stderr,
	})

	got := pluginRun{code: code, stdout: stdout.String(), stderr: stderr.String()}
	if reason, want := errorReason(t, got), "decoding request: reading stdin: stdin is broken"; reason != want {
		t.Errorf("Run([execute]) reason = %q, want %q", reason, want)
	}
}

// failingReader is an io.Reader whose every Read fails with err.
type failingReader struct {
	err error
}

func (r *failingReader) Read([]byte) (int, error) { return 0, r.err }

func TestExecute_RequestSizeLimit(t *testing.T) {
	// Whitespace after the envelope is accepted, so padding changes only the
	// size of the request.
	padTo := func(size int) string {
		return recoveryRequestNode + strings.Repeat(" ", size-len(recoveryRequestNode))
	}

	t.Run("at_the_limit", func(t *testing.T) {
		got := runExecuteWith(t, padTo(maxExecuteRequestBytes))

		assertCommand(t, got, recoveryCommandNode)
	})

	t.Run("over_the_limit", func(t *testing.T) {
		got := runExecuteWith(t, padTo(maxExecuteRequestBytes+1))

		want := fmt.Sprintf("decoding request: request is larger than %d bytes", maxExecuteRequestBytes)
		if reason := errorReason(t, got); reason != want {
			t.Errorf("Run([execute]) reason = %q, want %q", reason, want)
		}
	})
}

func TestExecute_ReasonIsCapped(t *testing.T) {
	const mib = 1 << 20
	tests := []struct {
		name  string
		stdin func(t *testing.T) string
		// wantPrefix starts the reason.
		wantPrefix string
	}{
		{
			name:       "ascii_name",
			stdin:      func(t *testing.T) string { return recoveryRequestFor(t, strings.Repeat("A", mib), "us-central1-a") },
			wantPrefix: `invalid context.node.instance_name "AAAA`,
		},
		{
			name:       "two_byte_characters",
			stdin:      func(t *testing.T) string { return recoveryRequestFor(t, strings.Repeat("é", mib/2), "us-central1-a") },
			wantPrefix: `invalid context.node.instance_name "éé`,
		},
		{
			name: "two_byte_characters_at_odd_offset",
			stdin: func(t *testing.T) string {
				return recoveryRequestFor(t, "a"+strings.Repeat("é", mib/2), "us-central1-a")
			},
			wantPrefix: `invalid context.node.instance_name "aéé`,
		},
		{
			name:       "zone",
			stdin:      func(t *testing.T) string { return recoveryRequestFor(t, "a4x-node-01", strings.Repeat("z", mib)) },
			wantPrefix: `invalid context.node.zone "zzzz`,
		},
		{
			name: "action",
			stdin: func(*testing.T) string {
				return recoveryRequestWith(`{"action":"` + strings.Repeat("x", mib) + `"}`)
			},
			wantPrefix: `unsupported action "xxxx`,
		},
		{
			name: "wrong_type_value",
			stdin: func(*testing.T) string {
				return `{"schema_version":"v1","request":[` + strings.Repeat("1,", mib) + `1]}`
			},
			wantPrefix: "decoding request: request must be an object, got [1,1,",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := runExecuteWith(t, tc.stdin(t))

			reason := errorReason(t, got)
			if !strings.HasPrefix(reason, tc.wantPrefix) {
				t.Errorf("Run([execute]) reason starts with %.60q, want prefix %q", reason, tc.wantPrefix)
			}
			if len(reason) > maxReasonBytes || len(reason) < maxReasonBytes-utf8.UTFMax {
				t.Errorf("Run([execute]) reason is %d bytes, want it cut to just under %d", len(reason), maxReasonBytes)
			}
			if !utf8.ValidString(reason) || strings.ContainsRune(reason, utf8.RuneError) {
				t.Errorf("Run([execute]) reason ends with %q, want it cut at a character boundary", reason[len(reason)-8:])
			}
			if len(got.stdout) >= 64<<10 {
				t.Errorf("Run([execute]) wrote %d bytes to stdout, want less than one 64 KiB pipe buffer", len(got.stdout))
			}
		})
	}
}

func TestCapReason(t *testing.T) {
	long := strings.Repeat("x", maxReasonBytes)
	tests := []struct {
		name   string
		reason string
		want   string
	}{
		{name: "short", reason: "invalid request", want: "invalid request"},
		{name: "at_the_cap", reason: long, want: long},
		{name: "one_byte_over", reason: long + "y", want: long},
		{name: "cut_inside_a_character", reason: long[1:] + "é", want: long[1:]},
		{name: "character_ends_at_the_cap", reason: long[2:] + "éz", want: long[2:] + "é"},
		{name: "invalid_utf8_is_replaced", reason: "a\xffb", want: "a\uFFFDb"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := capReason(tc.reason); got != tc.want {
				t.Errorf("capReason(%d bytes) = %d bytes ending %.16q, want %d bytes ending %.16q", len(tc.reason), len(got), tail(got), len(tc.want), tail(tc.want))
			}
		})
	}
}

// tail returns at most the last 16 bytes of s.
func tail(s string) string {
	if len(s) > 16 {
		return s[len(s)-16:]
	}
	return s
}

// countingWriter records the argument of every Write.
type countingWriter struct {
	writes []string
}

func (w *countingWriter) Write(p []byte) (int, error) {
	w.writes = append(w.writes, string(p))
	return len(p), nil
}

func TestExecute_WritesTheEnvelopeWithOneWrite(t *testing.T) {
	tests := []struct {
		name  string
		args  []string
		stdin string
		want  string
	}{
		{
			name:  "response",
			args:  []string{"execute"},
			stdin: recoveryRequestNode,
			want:  `{"schema_version":"v1","response":{"command":"` + recoveryCommandNode + `"}}` + "\n",
		},
		{
			name:  "error",
			args:  []string{"execute"},
			stdin: recoveryRequestWithNode(`{"instance_name":"<a&b>"}`),
			want:  `{"schema_version":"v1","error":{"reason":"invalid context.node: zone is empty"}}` + "\n",
		},
		{
			name:  "dispatch_error",
			args:  []string{"execute", "extra"},
			stdin: recoveryRequestNode,
			want:  `{"schema_version":"v1","error":{"reason":"unsupported subcommand \"execute extra\", want \"check\" or \"execute\""}}` + "\n",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var stdout countingWriter
			var stderr bytes.Buffer

			Run(context.Background(), tc.args, Env{Stdin: strings.NewReader(tc.stdin), Stdout: &stdout, Stderr: &stderr})

			if diff := cmp.Diff([]string{tc.want}, stdout.writes); diff != "" {
				t.Errorf("Run(%q) writes to stdout mismatch (-want +got):\n%s", tc.args, diff)
			}
		})
	}
}

func TestExecute_ResponseWriteFailure(t *testing.T) {
	var stderr bytes.Buffer

	code := Run(context.Background(), []string{"execute"}, Env{
		Stdin:  strings.NewReader(recoveryRequestNode),
		Stdout: failingWriter{err: errors.New("stdout is closed")},
		Stderr: &stderr,
	})

	if code != 1 {
		t.Errorf("Run([execute]) = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "stdout is closed") {
		t.Errorf("Run([execute]) wrote %q to stderr, want it to report the write error %q", stderr.String(), "stdout is closed")
	}
}

// TestExecute_IdentityIsRejectedOrFormatsAValidCommand checks that, for each
// instance name and zone, the plugin produces either an error whose reason is
// within bounds or a command that matches commandRE, and never panics.
func TestExecute_IdentityIsRejectedOrFormatsAValidCommand(t *testing.T) {
	type identity struct {
		name, zone string
	}
	var identities []identity
	for _, name := range append(append([]string{}, validNames...), invalidNames...) {
		identities = append(identities, identity{name, "us-central1-a"})
	}
	for _, zone := range append(append([]string{}, validZones...), invalidZones...) {
		identities = append(identities, identity{"a4x-node-01", zone})
	}
	identities = append(identities, identity{"", ""}, identity{"a\x00b", "\xff\xfe"})

	for _, id := range identities {
		name, zone := id.name, id.zone
		req := &recoveryRequest{
			hasRequest:   true,
			hasContext:   true,
			action:       recoveryAction,
			targetKinds:  []string{targetKindNode},
			instanceName: name,
			zone:         zone,
		}

		if err := req.validate(); err != nil {
			if reason := capReason(err.Error()); len(reason) > maxReasonBytes || !utf8.ValidString(reason) {
				t.Errorf("validate(%q, %q) reason is %d bytes of valid UTF-8: %t, want at most %d and true", name, zone, len(reason), utf8.ValidString(reason), maxReasonBytes)
			}
			continue
		}
		if command := formatCommand(name, zone); !commandRE.MatchString(command) {
			t.Errorf("validate(%q, %q) accepted the identity, but the command %q does not match %s", name, zone, command, commandRE)
		}
	}
}
