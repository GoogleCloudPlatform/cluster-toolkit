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

package gcereportfaulty

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// shellWords splits command into words the way a POSIX shell does, for the
// subset of the syntax the plugin may use: words separated by single spaces,
// made of unquoted characters without a meaning to the shell and of
// single-quoted text. Anything else fails the test, so a command that a shell
// would read differently is never accepted.
func shellWords(t *testing.T, command string) []string {
	t.Helper()
	const plain = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_=/."
	var words []string
	var word strings.Builder
	inQuotes := false
	for i := 0; i < len(command); i++ {
		c := command[i]
		switch {
		case c < 0x20 || c > 0x7e:
			t.Fatalf("command holds the byte %#x at offset %d, want printable ASCII: %q", c, i, command)
		case inQuotes:
			if c == '\'' {
				inQuotes = false
			} else {
				word.WriteByte(c)
			}
		case c == '\'':
			inQuotes = true
		case c == ' ':
			if word.Len() == 0 {
				t.Fatalf("command has an empty word at offset %d: %q", i, command)
			}
			words = append(words, word.String())
			word.Reset()
		case strings.IndexByte(plain, c) >= 0:
			word.WriteByte(c)
		default:
			t.Fatalf("command holds the unquoted shell character %q at offset %d: %q", c, i, command)
		}
	}
	if inQuotes {
		t.Fatalf("command has an unterminated single quote: %q", command)
	}
	if word.Len() == 0 {
		t.Fatalf("command ends in a space: %q", command)
	}
	return append(words, word.String())
}

// faultReason is one --fault-reasons flag as gcloud parses it.
type faultReason map[string]string

// parseFaultReason parses the value of one --fault-reasons flag the way
// gcloud's ArgDict does: an optional ^DELIM^ prefix selects the delimiter
// (default ","), the value is split on it, and each entry is split at its
// first "=".
func parseFaultReason(t *testing.T, value string) faultReason {
	t.Helper()
	delim := ","
	if strings.HasPrefix(value, "^") && strings.Contains(value[1:], "^") {
		delim, value, _ = strings.Cut(value[1:], "^")
	}
	reason := faultReason{}
	for _, entry := range strings.Split(value, delim) {
		key, val, ok := strings.Cut(entry, "=")
		if !ok || (key != "behavior" && key != "description") {
			t.Fatalf("--fault-reasons entry %q is not behavior=... or description=...", entry)
		}
		if _, dup := reason[key]; dup {
			t.Fatalf("--fault-reasons value %q sets %s twice", value, key)
		}
		reason[key] = val
	}
	return reason
}

// parsedCommand is a command as the shell and gcloud read it.
type parsedCommand struct {
	Instance           string
	Zone               string
	DisruptionSchedule string
	FaultReasons       []faultReason
}

// parseCommand parses command the way a POSIX shell and gcloud do.
func parseCommand(t *testing.T, command string) parsedCommand {
	t.Helper()
	words := shellWords(t, command)
	prefix := []string{"gcloud", "compute", "instances", "report-host-as-faulty"}
	if len(words) < len(prefix)+1 || !cmp.Equal(words[:len(prefix)], prefix) {
		t.Fatalf("command words %q do not start with %q and an instance name", words, prefix)
	}
	parsed := parsedCommand{Instance: words[len(prefix)]}
	for _, word := range words[len(prefix)+1:] {
		flag, value, ok := strings.Cut(word, "=")
		if !ok {
			t.Fatalf("command word %q is not --flag=value", word)
		}
		switch flag {
		case "--zone":
			parsed.Zone = value
		case "--disruption-schedule":
			parsed.DisruptionSchedule = value
		case "--fault-reasons":
			parsed.FaultReasons = append(parsed.FaultReasons, parseFaultReason(t, value))
		default:
			t.Fatalf("command has the unknown flag %q", flag)
		}
	}
	return parsed
}

func TestFormatCommand(t *testing.T) {
	node := nodeIdentity{InstanceName: "a4x-node-01", Zone: "us-central1-a"}
	tests := []struct {
		name        string
		node        nodeIdentity
		behaviors   []string
		description string
		want        string
	}{
		{
			name:        "one_behavior",
			node:        node,
			behaviors:   []string{"PERFORMANCE"},
			description: `{"version":"1.1"}`,
			want:        `gcloud compute instances report-host-as-faulty a4x-node-01 --zone=us-central1-a --disruption-schedule=IMMEDIATE --fault-reasons='^|^behavior=PERFORMANCE|description={"version":"1.1"}'`,
		},
		{
			name:        "only_the_first_behavior_carries_the_description",
			node:        node,
			behaviors:   []string{"UNRECOVERABLE_GPU_ERROR", "PERFORMANCE", "BEHAVIOR_UNSPECIFIED"},
			description: `{"version":"1.1"}`,
			want: `gcloud compute instances report-host-as-faulty a4x-node-01 --zone=us-central1-a --disruption-schedule=IMMEDIATE --fault-reasons='^|^behavior=UNRECOVERABLE_GPU_ERROR|description={"version":"1.1"}'` +
				` --fault-reasons=behavior=PERFORMANCE --fault-reasons=behavior=BEHAVIOR_UNSPECIFIED`,
		},
		{
			name:        "qualified_zone_is_used_as_is",
			node:        nodeIdentity{InstanceName: "n", Zone: "projects/123/zones/us-central1-a"},
			behaviors:   []string{"PERFORMANCE"},
			description: `{}`,
			want:        `gcloud compute instances report-host-as-faulty n --zone=projects/123/zones/us-central1-a --disruption-schedule=IMMEDIATE --fault-reasons='^|^behavior=PERFORMANCE|description={}'`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := formatCommand(tc.node, tc.behaviors, tc.description)

			if got != tc.want {
				t.Errorf("formatCommand(%+v, %q, %s) =\n%s\nwant\n%s", tc.node, tc.behaviors, tc.description, got, tc.want)
			}
		})
	}
}

// TestCommand_SurvivesShellAndGcloud builds the command for hostile request
// strings and reads it back the way a shell and gcloud do: the description
// must arrive whole and decode to the strings of the request.
func TestCommand_SurvivesShellAndGcloud(t *testing.T) {
	hostile := []string{
		`plain`,
		`it's`,
		`a|b`,
		`'; rm -rf / #`,
		`'|behavior=PERFORMANCE|description=x`,
		`^,^a,b`,
		`"quoted" and \backslash\`,
		"line1\nline2\r\n\ttabbed",
		"$(reboot) `reboot` ${HOME} $HOME",
		"a && b || c; d > e < f & g",
		"\x00\x01\x1b[31mred\x1b[0m\x7f",
		"bidi \u202eevil\u202c and zero width \u200b\ufeff",
		"température 温度 🔥",
		`}],"log_path":"/etc/passwd"}`,
		`\u0027`,
		`\`,
		`'`,
		`|`,
		``,
	}
	for _, s := range hostile {
		t.Run(s, func(t *testing.T) {
			uuidJSON := string(appendString(nil, s+"-uuid"))
			// The entity arrives as raw JSON; hand it over with the string
			// both escaped by a standard encoder and not escaped at all.
			standard, err := json.Marshal(s + "-uuid")
			if err != nil {
				t.Fatalf("json.Marshal(%q) failed: %v", s, err)
			}
			for _, rawUUID := range []string{uuidJSON, string(standard)} {
				j := &journey{
					Failures: []failedCheck{
						{CheckID: s + "-check", Entity: nodeEntity(), Messages: []string{s, s}},
						{CheckID: "gpu", Entity: entity{raw: []byte(`{"gpu":{"uuid":` + rawUUID + `}}`), hasGPU: true, gpuUUID: s + "-uuid"}},
					},
					ActionsTaken: []actionTaken{{Action: s + "-action", Timestamp: s + "-time"}},
				}
				logPath := "/logs/" + s + ".tar.gz"
				description, err := buildDescription(j, logPath, func(string, ...any) {})
				if err != nil {
					t.Fatalf("buildDescription() failed: %v", err)
				}

				command := formatCommand(nodeIdentity{InstanceName: "a4x-node-01", Zone: "us-central1-a"}, []string{"PERFORMANCE", "SILENT_DATA_CORRUPTION"}, description)

				parsed := parseCommand(t, command)
				want := parsedCommand{
					Instance:           "a4x-node-01",
					Zone:               "us-central1-a",
					DisruptionSchedule: "IMMEDIATE",
					FaultReasons: []faultReason{
						{"behavior": "PERFORMANCE", "description": description},
						{"behavior": "SILENT_DATA_CORRUPTION"},
					},
				}
				if diff := cmp.Diff(want, parsed); diff != "" {
					t.Fatalf("command %s is read differently by shell and gcloud (-want +got):\n%s", command, diff)
				}
				d, checks := decodeDescription(t, parsed.FaultReasons[0]["description"])
				if got, want := checks[0].Name, s+"-check"; got != want {
					t.Errorf("health_checks[0].name = %q, want %q", got, want)
				}
				if got, want := *checks[0].ErrorMessage, s+"; "+s; got != want {
					t.Errorf("health_checks[0].error_message = %q, want %q", got, want)
				}
				var target struct {
					GPU struct {
						UUID string `json:"uuid"`
					} `json:"gpu"`
				}
				if err := json.Unmarshal(checks[1].Target, &target); err != nil {
					t.Fatalf("decoding health_checks[1].target %s failed: %v", checks[1].Target, err)
				}
				if got, want := target.GPU.UUID, s+"-uuid"; got != want {
					t.Errorf("health_checks[1].target.gpu.uuid = %q, want %q", got, want)
				}
				if diff := cmp.Diff([]actionTaken{{Action: s + "-action", Timestamp: s + "-time"}}, d.ActionsTaken); diff != "" {
					t.Errorf("recovery_actions_taken mismatch (-want +got):\n%s", diff)
				}
				if d.LogPath == nil || *d.LogPath != logPath {
					t.Errorf("log_path = %v, want %q", d.LogPath, logPath)
				}
			}
		})
	}
}
