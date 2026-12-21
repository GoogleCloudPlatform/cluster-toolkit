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
	"testing"

	"github.com/google/go-cmp/cmp"
	"gopkg.in/yaml.v3"
)

// TestEmittedValuesMatchSpec verifies that the built-in table of values per
// check equals testRegistry[dsx-hv-passive-check].checks[].emittedValues in the
// shipped spec (spec/config/health_recovery_spec.yaml), so a change on either
// side fails here.
func TestEmittedValuesMatchSpec(t *testing.T) {
	var spec struct {
		TestRegistry []struct {
			ID     string `yaml:"id"`
			Checks []struct {
				ID            string `yaml:"id"`
				EmittedValues []struct {
					Name string `yaml:"name"`
				} `yaml:"emittedValues"`
				Criteria []struct {
					Key string `yaml:"key"`
				} `yaml:"criteria"`
			} `yaml:"checks"`
		} `yaml:"testRegistry"`
	}
	if err := yaml.Unmarshal(readRepoFile(t, "spec/config/health_recovery_spec.yaml"), &spec); err != nil {
		t.Fatalf("parse spec: %v", err)
	}
	want := map[string][]string{}
	// wantKeys holds the map keys the criteria of a check look up.
	wantKeys := map[string][]string{}
	for _, e := range spec.TestRegistry {
		if e.ID != testID {
			continue
		}
		for _, c := range e.Checks {
			var names []string
			for _, v := range c.EmittedValues {
				names = append(names, v.Name)
			}
			want[c.ID] = names
			for _, cr := range c.Criteria {
				if cr.Key != "" {
					wantKeys[c.ID] = append(wantKeys[c.ID], cr.Key)
				}
			}
		}
	}
	if len(want) != 58 {
		t.Errorf("spec testRegistry[%s] has %d checks, want 58", testID, len(want))
	}
	if diff := cmp.Diff(want, emittedValueNames()); diff != "" {
		t.Errorf("built-in emitted values differ from the spec (-spec +plugin):\n%s", diff)
	}
	// A criterion on a key the plugin does not keep could never be evaluated,
	// and a key the plugin keeps without a criterion would never be checked.
	if diff := cmp.Diff(wantKeys, emittedCountKeys()); diff != "" {
		t.Errorf("built-in count map keys differ from the keys of the spec's criteria (-spec +plugin):\n%s", diff)
	}
}
