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
	"regexp"
	"strings"
	"testing"

	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"
)

// terraformReplaceFunc implements Terraform's replace(str, substr, replacement)
// semantics: when substr is wrapped in slashes ("/.../"), it is compiled as a
// regular expression; otherwise it performs a literal replacement.
var terraformReplaceFunc = function.New(&function.Spec{
	Params: []function.Parameter{
		{Name: "str", Type: cty.String},
		{Name: "substr", Type: cty.String},
		{Name: "replacement", Type: cty.String},
	},
	Type: function.StaticReturnType(cty.String),
	Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
		str, substr, repl := args[0].AsString(), args[1].AsString(), args[2].AsString()
		if len(substr) > 1 && substr[0] == '/' && substr[len(substr)-1] == '/' {
			re, err := regexp.Compile(substr[1 : len(substr)-1])
			if err != nil {
				return cty.UnknownVal(cty.String), err
			}
			return cty.StringVal(re.ReplaceAllString(str, repl)), nil
		}
		return cty.StringVal(strings.ReplaceAll(str, substr, repl)), nil
	},
})

// TestArtifactRegistryExistingSecretVersion checks that the module creates its
// own secret only when it is not given an existing secret version, validates
// secret version references, and gates/derives Secret Manager IAM bindings.
func TestArtifactRegistryExistingSecretVersion(t *testing.T) {
	const moduleDir = "../community/modules/container/artifact-registry"
	blocks := flattenBlocks(parseHCLFile(t, moduleDir+"/main.tf"))
	createSecret := findBlockAttribute(t, blocks, "locals", "create_secret")
	serviceIdentityCount := findBlockAttribute(t, blocks, "resource", "count", "google_project_service_identity", "artifact_registry")
	iamCount := findBlockAttribute(t, blocks, "resource", "count", "google_secret_manager_secret_iam_member", "artifact_registry_secret_accessor")
	iamSecretID := findBlockAttribute(t, blocks, "resource", "secret_id", "google_secret_manager_secret_iam_member", "artifact_registry_secret_accessor")
	rules := collectValidationRules(parseHCLFile(t, moduleDir+"/validation.tf"), "precondition")

	version := cty.StringVal("projects/p/secrets/s/versions/latest")
	for _, tc := range []struct {
		name           string
		repoMode       string
		useCredentials bool
		version        cty.Value
		wantCreate     bool
		wantValid      bool
	}{
		{"existing secret", "REMOTE_REPOSITORY", true, version, false, true},
		{"module secret", "REMOTE_REPOSITORY", true, cty.NullVal(cty.String), true, true},
		{"no credentials", "REMOTE_REPOSITORY", false, cty.NullVal(cty.String), false, true},
		{"secret without credentials", "REMOTE_REPOSITORY", false, version, false, false},
		{"standard repository with secret", "STANDARD_REPOSITORY", false, version, false, false},
		{"standard repository with credentials and secret", "STANDARD_REPOSITORY", true, version, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := ocsEvalContext(map[string]cty.Value{
				"repo_mode":                    cty.StringVal(tc.repoMode),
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

	for _, tc := range []struct {
		name           string
		useCredentials bool
		grantIAM       bool
		wantCount      int64
	}{
		{"iam enabled with credentials", true, true, 1},
		{"iam disabled with credentials", true, false, 0},
		{"iam enabled without credentials", false, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := ocsEvalContext(map[string]cty.Value{
				"use_upstream_credentials":  cty.BoolVal(tc.useCredentials),
				"grant_secret_accessor_iam": cty.BoolVal(tc.grantIAM),
			})
			want := cty.NumberIntVal(tc.wantCount)
			assertRawEquals(t, "service_identity.count", evalExpr(t, serviceIdentityCount, ctx), want)
			assertRawEquals(t, "iam.count", evalExpr(t, iamCount, ctx), want)
		})
	}

	for _, tc := range []struct {
		name         string
		createSecret bool
		version      cty.Value
		wantSecretID string
	}{
		{"latest version", false, cty.StringVal("projects/p/secrets/s/versions/latest"), "projects/p/secrets/s"},
		{"numeric version", false, cty.StringVal("projects/p/secrets/s/versions/12"), "projects/p/secrets/s"},
		{"domain-scoped project", false, cty.StringVal("projects/example.com:p/secrets/s/versions/latest"), "projects/example.com:p/secrets/s"},
		{"module-created secret", true, cty.NullVal(cty.String), "projects/p/secrets/ar-demo-secret"},
	} {
		t.Run("secret_id/"+tc.name, func(t *testing.T) {
			ctx := ocsEvalContext(map[string]cty.Value{
				"repo_password_secret_version": tc.version,
			})
			ctx.Functions["replace"] = terraformReplaceFunc
			ctx.Variables["local"] = cty.ObjectVal(map[string]cty.Value{
				"create_secret": cty.BoolVal(tc.createSecret),
			})
			ctx.Variables["google_secret_manager_secret"] = cty.ObjectVal(map[string]cty.Value{
				"repo_password_secret": cty.TupleVal([]cty.Value{
					cty.ObjectVal(map[string]cty.Value{"id": cty.StringVal("projects/p/secrets/ar-demo-secret")}),
				}),
			})
			assertRawEquals(t, "secret_id", evalExpr(t, iamSecretID, ctx), cty.StringVal(tc.wantSecretID))
		})
	}

	for _, val := range []cty.Value{
		cty.NullVal(cty.String),
		cty.StringVal("projects/p/secrets/s/versions/latest"),
		cty.StringVal("projects/p/secrets/s/versions/42"),
		cty.StringVal("projects/example.com:my-proj/secrets/my_secret-1/versions/latest"),
	} {
		if !ocsValidate(t, moduleDir, "repo_password_secret_version", val) {
			t.Errorf("repo_password_secret_version rejected valid value %v", val)
		}
	}
	for _, val := range []cty.Value{
		cty.StringVal(""),
		cty.StringVal("projects/p/secrets/s"),
		cty.StringVal("projects/p/secrets/s/versions/previous"),
		cty.StringVal("projects/p/secrets/s/versions/"),
		cty.StringVal("s/versions/latest"),
	} {
		if ocsValidate(t, moduleDir, "repo_password_secret_version", val) {
			t.Errorf("repo_password_secret_version accepted invalid value %v", val)
		}
	}
}
