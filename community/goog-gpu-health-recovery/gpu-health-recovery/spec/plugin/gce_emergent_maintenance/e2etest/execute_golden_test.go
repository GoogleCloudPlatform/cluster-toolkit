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

// Golden scenarios for `execute`. Each compares the whole stdout document,
// as parsed JSON, with a file in ../testdata/golden.
//
// TestExecuteDeterministicOutput runs the same scenarios repeatedly.

package e2etest

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// goldenScenario describes one golden test case.
type goldenScenario struct {
	name string
	// golden is the file in testdata/golden that holds the expected stdout.
	golden string
	stdin  string
}

var goldenScenarios = []goldenScenario{
	{
		// Canonical request with a bare zone.
		name:   "bare_zone",
		golden: "gld01_bare_zone.response.json",
		stdin:  reqNode,
	},
	{
		// Qualified zone is copied as is.
		name:   "qualified_zone",
		golden: "gld02_qualified_zone.response.json",
		stdin:  `{"schema_version":"v1","request":{"context":{"action":"approve-emergent-maintenance","node":{"instance_name":"a4x-node-01","zone":"projects/111111111111/zones/us-east4-b"},"targets":[{"kind":"NODE"}]},"parameters":{}}}`,
	},
	{
		// Missing context.node.
		name:   "missing_node",
		golden: "gld03_missing_node.error.json",
		stdin:  reqNoNode,
	},
	{
		// context.node without zone.
		name:   "missing_zone",
		golden: "gld04_missing_zone.error.json",
		stdin:  reqNameOnly,
	},
	{
		// Action the plugin doesn't implement.
		name:   "unsupported_action",
		golden: "gld05_unsupported_action.error.json",
		stdin:  `{"schema_version":"v1","request":{"context":{"action":"reboot-os","node":{"instance_name":"a4x-node-01","zone":"us-central1-a"},"targets":[{"kind":"NODE"}]},"parameters":{}}}`,
	},
	{
		// Invalid zone.
		name:   "invalid_zone",
		golden: "gld06_invalid_zone.error.json",
		stdin:  `{"schema_version":"v1","request":{"context":{"action":"approve-emergent-maintenance","node":{"instance_name":"a4x-node-01","zone":"projects/invalid"},"targets":[{"kind":"NODE"}]},"parameters":{}}}`,
	},
}

// wantExecuteGolden compares r's stdout document with the golden file name.
//
// The documents are compared as parsed JSON: the wire format does not fix the
// serialization, so whitespace, key order and a trailing newline are not
// checked.
func wantExecuteGolden(t *testing.T, r *result, name string) {
	t.Helper()
	data, err := os.ReadFile(repoFile(t, filepath.Join(goldenDir, name)))
	if err != nil {
		t.Fatalf("read golden %s: %v", name, err)
	}
	var want, got any
	if err := json.Unmarshal(data, &want); err != nil {
		t.Fatalf("decode golden %s: %v", name, err)
	}
	if err := json.Unmarshal(r.stdout, &got); err != nil {
		t.Fatalf("decode stdout: %v\n%s", err, r)
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("stdout differs from golden %s (-want +got):\n%s", name, diff)
	}
}

// TestGolden checks stdout against each golden file in goldenScenarios.
func TestGolden(t *testing.T) {
	t.Parallel()
	for _, s := range goldenScenarios {
		t.Run(s.name, func(t *testing.T) {
			t.Parallel()

			r := runExecute(t, execute(s.stdin))

			wantExecuteGolden(t, r, s.golden)
		})
	}
}

// TestExecuteDeterministicOutput checks that each golden scenario gives
// byte-identical stdout on every run.
func TestExecuteDeterministicOutput(t *testing.T) {
	t.Parallel()
	const runs = 3
	for _, s := range goldenScenarios {
		t.Run(s.name, func(t *testing.T) {
			t.Parallel()

			var first *result
			for i := range runs {
				r := runExecute(t, execute(s.stdin))
				if first == nil {
					first = r
					wantExecuteGolden(t, r, s.golden)
					continue
				}
				if !bytes.Equal(r.stdout, first.stdout) {
					t.Errorf("stdout of run %d differs from run 1 with identical input\nrun 1: %s\nrun %d: %s", i+1, first.stdout, i+1, r.stdout)
				}
			}
		})
	}
}
