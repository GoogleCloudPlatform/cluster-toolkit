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

// Shared test fixtures for `execute`: request envelopes and the identifier
// corpus. They are short strings defined here or inline in the tests, so a
// failure shows the exact bytes the plugin was given.

package e2etest

import (
	"encoding/json"
	"strings"
	"testing"
)

// The identity of the canonical request and the command it yields.
const (
	ctxName = "node-from-ctx"
	ctxZone = "us-central1-a"

	ctxCommand = "gcloud compute instances perform-maintenance node-from-ctx --zone=us-central1-a"
)

// commandFor returns the command for an instance name and a bare zone.
func commandFor(instanceName, zone string) string {
	return "gcloud compute instances perform-maintenance " + instanceName + " --zone=" + zone
}

// Request envelopes for stdin.
const (
	// reqNode is the canonical request.
	reqNode = `{"schema_version":"v1","request":{"context":{"action":"approve-emergent-maintenance","node":{"instance_name":"node-from-ctx","zone":"us-central1-a"},"targets":[{"kind":"NODE"}]},"parameters":{}}}`
	// reqNoNode omits context.node.
	reqNoNode = `{"schema_version":"v1","request":{"context":{"action":"approve-emergent-maintenance","targets":[{"kind":"NODE"}]},"parameters":{}}}`
	// reqNameOnly sets only instance_name on context.node.
	reqNameOnly = `{"schema_version":"v1","request":{"context":{"action":"approve-emergent-maintenance","node":{"instance_name":"node-from-ctx"},"targets":[{"kind":"NODE"}]},"parameters":{}}}`
)

// Reasons for a context.node without instance_name or without zone. An empty
// instance_name is reported first.
const (
	emptyNameReason = "invalid context.node: instance_name is empty"
	emptyZoneReason = "invalid context.node: zone is empty"
)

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

// canonicalRequest returns the members of reqNode.
func canonicalRequest() request {
	return request{
		version:    `"v1"`,
		action:     `"approve-emergent-maintenance"`,
		node:       `{"instance_name":"node-from-ctx","zone":"us-central1-a"}`,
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

// nodeJSON returns a context.node object with the given identity.
func nodeJSON(t testing.TB, instanceName, zone string) string {
	t.Helper()
	return `{"instance_name":` + quoteJSON(t, instanceName) + `,"zone":` + quoteJSON(t, zone) + `}`
}

// requestWithNode returns the canonical request with the given identity in
// context.node.
func requestWithNode(t testing.TB, instanceName, zone string) string {
	t.Helper()
	return editRequest(func(r *request) { r.node = nodeJSON(t, instanceName, zone) })
}

// noIdentityNodes holds context.node values that lack instance_name, zone, or
// both. An omitted, null, and empty ("") value are treated the same.
var noIdentityNodes = []struct {
	name string
	// node is the raw JSON of context.node; empty omits it.
	node       string
	wantReason string
}{
	{name: "node_omitted", node: "", wantReason: emptyNameReason},
	{name: "node_null", node: `null`, wantReason: emptyNameReason},
	{name: "node_empty_object", node: `{}`, wantReason: emptyNameReason},
	{name: "node_boot_id_only", node: `{"boot_id":"b1"}`, wantReason: emptyNameReason},
	{name: "both_empty", node: `{"instance_name":"","zone":""}`, wantReason: emptyNameReason},
	{name: "both_null", node: `{"instance_name":null,"zone":null}`, wantReason: emptyNameReason},
	{name: "name_omitted", node: `{"zone":"us-central1-a"}`, wantReason: emptyNameReason},
	{name: "name_empty", node: `{"instance_name":"","zone":"us-central1-a"}`, wantReason: emptyNameReason},
	{name: "name_null", node: `{"instance_name":null,"zone":"us-central1-a"}`, wantReason: emptyNameReason},
	{name: "zone_omitted", node: `{"instance_name":"node-from-ctx"}`, wantReason: emptyZoneReason},
	{name: "zone_empty", node: `{"instance_name":"node-from-ctx","zone":""}`, wantReason: emptyZoneReason},
	{name: "zone_null", node: `{"instance_name":"node-from-ctx","zone":null}`, wantReason: emptyZoneReason},
}

// ignoredKey1 and ignoredKey2 are parameters keys that cannot occur in the
// plugin's logs by accident, unlike "source". The tests that look for a key
// name in stderr use them, so that a match can only come from the plugin
// logging the key.
const (
	ignoredKey1 = "zz_ignored_key_1"
	ignoredKey2 = "zz_ignored_key_2"
)

// ignoredParameters holds request.parameters values, all of which the plugin
// ignores. keys lists the keys each value holds.
var ignoredParameters = []struct {
	name string
	// parameters is the raw JSON of request.parameters; empty omits it.
	parameters string
	keys       []string
}{
	{name: "omitted", parameters: ""},
	{name: "null", parameters: `null`},
	{name: "empty_object", parameters: `{}`},
	{name: "source_mds", parameters: `{"source":"mds"}`, keys: []string{"source"}},
	{name: "source_file", parameters: `{"source":"file"}`, keys: []string{"source"}},
	{name: "source_unknown", parameters: `{"source":"gke-k8s-api"}`, keys: []string{"source"}},
	{name: "source_empty", parameters: `{"source":""}`, keys: []string{"source"}},
	{name: "unique_key", parameters: `{"zz_ignored_key_1":"x"}`, keys: []string{ignoredKey1}},
	{name: "source_and_unique_keys", parameters: `{"source":"mds","zz_ignored_key_1":"x","zz_ignored_key_2":"y"}`, keys: []string{"source", ignoredKey1, ignoredKey2}},
}

// value is one named entry in the identifier corpus.
type value struct {
	name  string
	value string
}

// name63 and name64 are the longest valid identifier and the shortest
// identifier that is too long. project63 and project64 are the same for the
// project segment of a qualified zone.
var (
	name63 = "a" + strings.Repeat("b", 61) + "c"
	name64 = "a" + strings.Repeat("b", 62) + "c"

	project63 = strings.Repeat("p", 63)
	project64 = strings.Repeat("p", 64)
)

// hostile holds shell metacharacters and option-injection strings.
var hostile = []value{
	{name: "semicolon", value: "a;id"},
	{name: "dollar_substitution", value: "$(id)"},
	{name: "backquote_substitution", value: "`id`"},
	{name: "and_list", value: "a&&id"},
	{name: "redirect", value: "a>out"},
	{name: "single_quoted", value: "'a'"},
	{name: "double_quoted", value: `"a"`},
	{name: "space", value: "a b"},
	{name: "appended_option", value: "a --project=evil"},
	{name: "option", value: "--project=evil"},
	{name: "short_option", value: "-h"},
}

// hostileProjects is hostile without "-h". As the project segment of a
// qualified zone, "-h" matches the project syntax and is harmless: it sits
// inside the single --zone=... argument and can't be read as an option.
var hostileProjects = hostile[:len(hostile)-1]

// okNames holds valid GCE instance names.
var okNames = []value{
	{name: "1_character", value: "a"},
	{name: "letter_digit", value: "a1"},
	{name: "typical", value: "a4x-node-01"},
	{name: "63_characters", value: name63},
}

// badNames holds invalid and hostile GCE instance names.
var badNames = append([]value{
	{name: "64_characters", value: name64},
	{name: "uppercase", value: "A4X-NODE-01"},
	{name: "leading_digit", value: "1node"},
	{name: "leading_hyphen", value: "-node"},
	{name: "trailing_hyphen", value: "node-"},
	{name: "underscore", value: "node_01"},
	{name: "fqdn", value: "node.c.my-project.internal"},
	{name: "non_ascii", value: "nœud-01"},
	{name: "inner_space", value: "a4x node"},
	{name: "embedded_newline", value: "a4x\nnode"},
	{name: "leading_space", value: " a4x-node-01"},
	{name: "trailing_newline", value: "a4x-node-01\n"},
	{name: "whitespace_only", value: "  "},
	{name: "html_error_page", value: "<html>502 Bad Gateway</html>"},
}, prefixed("hostile_", "", hostile)...)

// okZones holds valid bare and qualified zones. Each is copied into the command unchanged.
var okZones = []value{
	{name: "bare", value: "us-central1-a"},
	{name: "bare_63_characters", value: name63},
	{name: "qualified_project_number", value: "projects/123456789/zones/us-central1-a"},
	{name: "qualified_project_id", value: "projects/my-project/zones/europe-west4-b"},
	{name: "qualified_63_character_zone", value: "projects/123456789/zones/" + name63},
	{name: "qualified_63_character_project", value: "projects/" + project63 + "/zones/us-central1-a"},
}

// badZones holds invalid and hostile zone strings.
var badZones = append(append(append([]value{
	{name: "no_zones_segment", value: "projects/invalid"},
	{name: "no_projects_segment", value: "zones/us-central1-a"},
	{name: "empty_zone_segment", value: "projects/123456789/zones/"},
	{name: "trailing_slash", value: "projects/123456789/zones/us-central1-a/"},
	{name: "extra_segment", value: "projects/123456789/zones/us-central1-a/extra"},
	{name: "leading_slash", value: "/us-central1-a"},
	{name: "empty_project", value: "projects//zones/us-central1-a"},
	{name: "region_path", value: "projects/123456789/regions/us-central1"},
	{name: "full_url", value: "https://www.googleapis.com/compute/v1/projects/p/zones/us-central1-a"},
	{name: "uppercase", value: "US-CENTRAL1-A"},
	{name: "qualified_uppercase_zone", value: "projects/123456789/zones/US-CENTRAL1-A"},
	{name: "qualified_uppercase_project", value: "projects/My-Project/zones/us-central1-a"},
	{name: "domain_scoped_project", value: "projects/example.com:my-project/zones/us-central1-a"},
	{name: "underscores", value: "us_central1_a"},
	{name: "64_characters", value: name64},
	{name: "qualified_64_character_zone", value: "projects/123456789/zones/" + name64},
	{name: "qualified_64_character_project", value: "projects/" + project64 + "/zones/us-central1-a"},
	{name: "leading_tab", value: "\tus-central1-a"},
	{name: "trailing_space", value: "us-central1-a "},
	{name: "whitespace_only", value: "\t"},
}, prefixed("hostile_", "", hostile)...),
	prefixed("hostile_zone_", "projects/123456789/zones/", hostile)...),
	suffixed("hostile_project_", "projects/", "/zones/us-central1-a", hostileProjects)...)

// prefixed returns values with namePrefix before each name and valuePrefix
// before each value.
func prefixed(namePrefix, valuePrefix string, values []value) []value {
	return suffixed(namePrefix, valuePrefix, "", values)
}

// suffixed returns values with namePrefix before each name, and each value
// between valuePrefix and valueSuffix.
func suffixed(namePrefix, valuePrefix, valueSuffix string, values []value) []value {
	out := make([]value, len(values))
	for i, v := range values {
		out[i] = value{name: namePrefix + v.name, value: valuePrefix + v.value + valueSuffix}
	}
	return out
}
