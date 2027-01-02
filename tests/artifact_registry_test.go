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

package tests

import (
	"testing"

	"github.com/zclconf/go-cty/cty"
)

// TestArtifactRegistryExistingSecretVersion checks that the module creates its
// own secret only when it is not given an existing secret version.
func TestArtifactRegistryExistingSecretVersion(t *testing.T) {
	const moduleDir = "../community/modules/container/artifact-registry"
	createSecret := findBlockAttribute(t, flattenBlocks(parseHCLFile(t, moduleDir+"/main.tf")), "locals", "create_secret")
	rules := collectValidationRules(parseHCLFile(t, moduleDir+"/validation.tf"), "precondition")

	version := cty.StringVal("projects/p/secrets/s/versions/latest")
	for _, tc := range []struct {
		name           string
		useCredentials bool
		version        cty.Value
		wantCreate     bool
		wantValid      bool
	}{
		{"existing secret", true, version, false, true},
		{"module secret", true, cty.NullVal(cty.String), true, true},
		{"no credentials", false, cty.NullVal(cty.String), false, true},
		{"secret without credentials", false, version, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := ocsEvalContext(map[string]cty.Value{
				"repo_mode":                    cty.StringVal("REMOTE_REPOSITORY"),
				"format":                       cty.StringVal("DOCKER"),
				"use_upstream_credentials":     cty.BoolVal(tc.useCredentials),
				"repo_public_repository":       cty.StringVal("DOCKER_HUB"),
				"repo_mirror_url":              cty.NullVal(cty.String),
				"repo_password":                cty.NullVal(cty.String),
				"repo_password_secret_version": tc.version,
				"repository_base":              cty.NullVal(cty.String),
				"repository_path":              cty.NullVal(cty.String),
			})
			ctx.Variables["local"] = cty.ObjectVal(map[string]cty.Value{"repository_name": cty.StringVal("ar-demo")})

			assertRawEquals(t, "create_secret", evalExpr(t, createSecret, ctx), cty.BoolVal(tc.wantCreate))
			valid := true
			for _, rule := range rules {
				valid = valid && evalExpr(t, rule.condition, ctx).True()
			}
			if valid != tc.wantValid {
				t.Errorf("preconditions valid = %v, want %v", valid, tc.wantValid)
			}
		})
	}
}
