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

const artifactRegistryModuleDir = "../community/modules/container/artifact-registry"

var tfReplaceFunc = function.New(&function.Spec{
	Params: []function.Parameter{
		{Name: "str", Type: cty.String},
		{Name: "substr", Type: cty.String},
		{Name: "replace", Type: cty.String},
	},
	Type: function.StaticReturnType(cty.String),
	Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
		s, sub, rep := args[0].AsString(), args[1].AsString(), args[2].AsString()
		if len(sub) > 1 && sub[0] == '/' && sub[len(sub)-1] == '/' {
			re, err := regexp.Compile(sub[1 : len(sub)-1])
			if err != nil {
				return cty.UnknownVal(cty.String), err
			}
			return cty.StringVal(re.ReplaceAllString(s, rep)), nil
		}
		return cty.StringVal(strings.ReplaceAll(s, sub, rep)), nil
	},
})

var tfOneFunc = function.New(&function.Spec{
	Params: []function.Parameter{{Name: "list", Type: cty.DynamicPseudoType}},
	Type: func(args []cty.Value) (cty.Type, error) {
		if args[0].LengthInt() == 0 {
			return cty.String, nil
		}
		it := args[0].ElementIterator()
		it.Next()
		_, v := it.Element()
		return v.Type(), nil
	},
	Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
		if args[0].LengthInt() == 0 {
			return cty.NullVal(cty.String), nil
		}
		it := args[0].ElementIterator()
		it.Next()
		_, v := it.Element()
		return v, nil
	},
})

func TestArtifactRegistrySecretVersionValidationAndLocals(t *testing.T) {
	for _, valid := range []cty.Value{
		cty.NullVal(cty.String),
		cty.StringVal("projects/my-proj/secrets/ofe-reg-1/versions/latest"),
		cty.StringVal("projects/example.com:my-proj/secrets/ofe-reg_2/versions/12"),
	} {
		if !ocsValidate(t, artifactRegistryModuleDir, "repo_password_secret_version", valid) {
			t.Errorf("expected repo_password_secret_version=%#v to pass validation", valid)
		}
	}
	for _, invalid := range []cty.Value{
		cty.StringVal(""),
		cty.StringVal("projects/my-proj/secrets/ofe-reg-1"),
		cty.StringVal("projects/my-proj/secrets/ofe-reg-1/versions/alias"),
		cty.StringVal("projects/my-proj/locations/us/secrets/s/versions/1"),
	} {
		if ocsValidate(t, artifactRegistryModuleDir, "repo_password_secret_version", invalid) {
			t.Errorf("expected repo_password_secret_version=%#v to fail validation", invalid)
		}
	}

	mainBlocks := flattenBlocks(parseHCLFile(t, artifactRegistryModuleDir+"/main.tf"))
	createExpr := findBlockAttribute(t, mainBlocks, "locals", "create_repo_password_secret")
	grantExpr := findBlockAttribute(t, mainBlocks, "locals", "grant_secret_accessor")
	secretIDExpr := findBlockAttribute(t, mainBlocks, "locals", "repo_password_secret_id")

	// External secret version defaults create_repo_password_secret and grant_secret_accessor to false.
	ctx := ocsEvalContext(map[string]cty.Value{
		"use_upstream_credentials":     cty.True,
		"repo_password_secret_version": cty.StringVal("projects/example.com:proj/secrets/ofe-reg-abc/versions/latest"),
		"grant_secret_accessor":        cty.NullVal(cty.Bool),
	})
	ctx.Functions["replace"] = tfReplaceFunc
	ctx.Functions["one"] = tfOneFunc
	ctx.Variables["local"] = cty.ObjectVal(map[string]cty.Value{"create_repo_password_secret": cty.False})
	ctx.Variables["google_secret_manager_secret"] = cty.ObjectVal(map[string]cty.Value{
		"repo_password_secret": cty.EmptyTupleVal,
	})

	assertRawEquals(t, "create_repo_password_secret external", evalExpr(t, createExpr, ctx), cty.False)
	assertRawEquals(t, "grant_secret_accessor default external", evalExpr(t, grantExpr, ctx), cty.False)
	assertRawEquals(t, "repo_password_secret_id", evalExpr(t, secretIDExpr, ctx),
		cty.StringVal("projects/example.com:proj/secrets/ofe-reg-abc"))

	// Explicit grant_secret_accessor=true overrides default for external secret versions.
	ctxGrant := ocsEvalContext(map[string]cty.Value{
		"use_upstream_credentials":     cty.True,
		"repo_password_secret_version": cty.StringVal("projects/example.com:proj/secrets/ofe-reg-abc/versions/latest"),
		"grant_secret_accessor":        cty.True,
	})
	ctxGrant.Variables["local"] = cty.ObjectVal(map[string]cty.Value{"create_repo_password_secret": cty.False})
	assertRawEquals(t, "grant_secret_accessor explicit true", evalExpr(t, grantExpr, ctxGrant), cty.True)

	// Module-created secret defaults grant_secret_accessor to true.
	ctxManaged := ocsEvalContext(map[string]cty.Value{
		"use_upstream_credentials":     cty.True,
		"repo_password_secret_version": cty.NullVal(cty.String),
		"grant_secret_accessor":        cty.NullVal(cty.Bool),
	})
	ctxManaged.Variables["local"] = cty.ObjectVal(map[string]cty.Value{"create_repo_password_secret": cty.True})
	assertRawEquals(t, "create_repo_password_secret managed", evalExpr(t, createExpr, ctxManaged), cty.True)
	assertRawEquals(t, "grant_secret_accessor default managed", evalExpr(t, grantExpr, ctxManaged), cty.True)

	preconditions := collectValidationRules(parseHCLFile(t, artifactRegistryModuleDir+"/validation.tf"), "precondition")
	evalPreconditions := func(overrides map[string]cty.Value) bool {
		vars := map[string]cty.Value{
			"repo_mode":                    cty.StringVal("REMOTE_REPOSITORY"),
			"format":                       cty.StringVal("DOCKER"),
			"use_upstream_credentials":     cty.True,
			"repo_public_repository":       cty.StringVal("DOCKER_HUB"),
			"repo_mirror_url":              cty.NullVal(cty.String),
			"repo_password":                cty.NullVal(cty.String),
			"repo_password_secret_version": cty.NullVal(cty.String),
			"grant_secret_accessor":        cty.NullVal(cty.Bool),
			"repository_base":              cty.NullVal(cty.String),
			"repository_path":              cty.NullVal(cty.String),
		}
		for k, v := range overrides {
			vars[k] = v
		}
		preCtx := ocsEvalContext(vars)
		preCtx.Variables["local"] = cty.ObjectVal(map[string]cty.Value{
			"repository_name": cty.StringVal("ar-demo-1234"),
		})
		for _, rule := range preconditions {
			if !evalExpr(t, rule.condition, preCtx).True() {
				return false
			}
		}
		return true
	}

	if !evalPreconditions(map[string]cty.Value{
		"repo_password_secret_version": cty.StringVal("projects/p/secrets/s/versions/1"),
	}) {
		t.Fatal("expected valid external secret version inputs to pass preconditions")
	}
	if evalPreconditions(map[string]cty.Value{
		"repo_password":                cty.StringVal("pw"),
		"repo_password_secret_version": cty.StringVal("projects/p/secrets/s/versions/1"),
	}) {
		t.Fatal("expected mutual-exclusion precondition to reject repo_password + repo_password_secret_version")
	}
	if evalPreconditions(map[string]cty.Value{
		"use_upstream_credentials":     cty.False,
		"repo_password_secret_version": cty.StringVal("projects/p/secrets/s/versions/1"),
	}) {
		t.Fatal("expected precondition to reject repo_password_secret_version without use_upstream_credentials")
	}
	if evalPreconditions(map[string]cty.Value{
		"use_upstream_credentials": cty.False,
		"grant_secret_accessor":    cty.True,
	}) {
		t.Fatal("expected precondition to reject grant_secret_accessor=true without use_upstream_credentials")
	}
}

func TestSensitiveCredentialAttributes(t *testing.T) {
	varBlocks := flattenBlocks(parseHCLFile(t, artifactRegistryModuleDir+"/variables.tf"))
	assertRawEquals(t, "repo_password sensitive",
		evalExpr(t, findBlockAttribute(t, varBlocks, "variable", "sensitive", "repo_password"), nil),
		cty.True)

	saOutBlocks := flattenBlocks(parseHCLFile(t, "../modules/project/service-account/outputs.tf"))
	assertRawEquals(t, "service-account key sensitive",
		evalExpr(t, findBlockAttribute(t, saOutBlocks, "output", "sensitive", "key"), nil),
		cty.True)
}
