// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package validators

import (
	"errors"
	"strings"
	"testing"

	"hpc-toolkit/pkg/config"

	"github.com/zclconf/go-cty/cty"
)

// With Agent Sandbox off, its node pools must not fail a zone that lacks their machine or disk types.
func TestZoneChecksSkipDisabledSandboxPools(t *testing.T) {
	for suffix, tc := range map[string]struct{ sandbox, other string }{
		"machine_type": {"n4-", "tpu7x-standard-4t"},
		"disk_type":    {"sandbox-disk", "hyperdisk-balanced"},
	} {
		for name, enabled := range map[string]bool{"disabled": false, "enabled": true} {
			t.Run(suffix+"_"+name, func(t *testing.T) {
				bp, _, err := config.NewBlueprint("../../examples/gke-rl-tpu/gke-rl-tpu.yaml")
				if err != nil {
					t.Fatal(err)
				}
				for k, v := range map[string]string{
					"zone": "test-zone", "pathways_cpu_node_pool_machine_type": "n2-highmem-80",
					"sandbox_controller_disk_type": "sandbox-disk", "sandbox_worker_disk_type": "sandbox-disk",
				} {
					bp.Vars = bp.Vars.With(k, cty.StringVal(v))
				}
				bp.Vars = bp.Vars.With("enable_agent_sandbox", cty.BoolVal(enabled))

				checked := map[string]bool{}
				err = validateSettingsInModules(bp, "test-zone", "demo-proj", suffix, suffix, "test_"+suffix+"_in_zone",
					func(_, value, _ string) error {
						checked[value] = true
						if strings.HasPrefix(value, tc.sandbox) {
							return errors.New("not available")
						}
						return nil
					})
				if !checked[tc.other] {
					t.Errorf("the other node pools were not checked, got %v", checked)
				}
				checkSandboxPoolErrors(t, err, enabled)
			})
		}
	}
}

func checkSandboxPoolErrors(t *testing.T, err error, enabled bool) {
	t.Helper()
	if !enabled {
		if err != nil {
			t.Errorf("disabled sandbox pools were checked: %v", err)
		}
		return
	}
	for _, pool := range []string{"sandbox-controller-pool", "sandbox-worker-pool"} {
		if err == nil || !strings.Contains(err.Error(), pool) {
			t.Errorf("want an error for %s, got %v", pool, err)
		}
	}
}
