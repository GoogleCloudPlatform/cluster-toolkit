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

package cmd

import (
	"hpc-toolkit/pkg/config"
	"strings"

	"github.com/zclconf/go-cty/cty"
	. "gopkg.in/check.v1"
)

func (s *MySuite) TestSetCLIVariables(c *C) {
	ds := config.DeploymentSettings{
		Vars: config.Dict{}.
			With("deployment_name", cty.StringVal("bush"))}

	vars := []string{
		"project_id=cli_test_project_id",
		"deployment_name=cli_deployment_name",
		"region=cli_region",
		"zone=cli_zone",
		"kv=key=val",
		"keyBool=true",
		"keyInt=15",
		"keyFloat=15.43",
		"keyMap={bar: baz, qux: 1}",
		"keyArray=[1, 2, 3]",
		"keyArrayOfMaps=[foo, {bar: baz, qux: 1}]",
		"keyMapOfArrays={foo: [1, 2, 3], bar: [a, b, c]}",
	}
	c.Assert(setCLIVariables(&ds, vars), IsNil)
	c.Check(
		ds.Vars.Items(), DeepEquals, map[string]cty.Value{
			"project_id":      cty.StringVal("cli_test_project_id"),
			"deployment_name": cty.StringVal("cli_deployment_name"),
			"region":          cty.StringVal("cli_region"),
			"zone":            cty.StringVal("cli_zone"),
			"kv":              cty.StringVal("key=val"),
			"keyBool":         cty.True,
			"keyInt":          cty.NumberIntVal(15),
			"keyFloat":        cty.NumberFloatVal(15.43),
			"keyMap": cty.ObjectVal(map[string]cty.Value{
				"bar": cty.StringVal("baz"),
				"qux": cty.NumberIntVal(1)}),
			"keyArray": cty.TupleVal([]cty.Value{
				cty.NumberIntVal(1), cty.NumberIntVal(2), cty.NumberIntVal(3)}),
			"keyArrayOfMaps": cty.TupleVal([]cty.Value{
				cty.StringVal("foo"),
				cty.ObjectVal(map[string]cty.Value{
					"bar": cty.StringVal("baz"),
					"qux": cty.NumberIntVal(1)})}),
			"keyMapOfArrays": cty.ObjectVal(map[string]cty.Value{
				"foo": cty.TupleVal([]cty.Value{
					cty.NumberIntVal(1), cty.NumberIntVal(2), cty.NumberIntVal(3)}),
				"bar": cty.TupleVal([]cty.Value{
					cty.StringVal("a"), cty.StringVal("b"), cty.StringVal("c")}),
			}),
		})

	// Failure: Variable without '='
	ds = config.DeploymentSettings{}
	inv := []string{"project_idcli_test_project_id"}
	c.Check(setCLIVariables(&ds, inv), ErrorMatches, "invalid format: .*")

	// Failure: Unmarshalable value
	ds = config.DeploymentSettings{}
	inv = []string{"pyrite={gold"}
	c.Check(setCLIVariables(&ds, inv), ErrorMatches, ".*unable to convert.*pyrite.*gold.*")
}

func (s *MySuite) TestSetBackendConfig(c *C) {
	// Success
	vars := []string{
		"taste=sweet",
		"type=green",
		"odor=strong",
	}

	ds := config.DeploymentSettings{}
	c.Assert(setBackendConfig(&ds, "", vars), IsNil)

	be := ds.TerraformBackendDefaults
	c.Check(be.Type, Equals, "green")
	c.Check(be.Configuration.Items(), DeepEquals, map[string]cty.Value{
		"taste": cty.StringVal("sweet"),
		"odor":  cty.StringVal("strong"),
	})
}

func (s *MySuite) TestSetBackendConfig_Invalid(c *C) {
	// Failure: Variable without '='
	vars := []string{
		"typegreen",
	}
	ds := config.DeploymentSettings{}
	c.Assert(setBackendConfig(&ds, "", vars), ErrorMatches, "invalid format: .*")
}

func (s *MySuite) TestSetBackendConfig_NoOp(c *C) {
	ds := config.DeploymentSettings{
		TerraformBackendDefaults: config.TerraformBackend{
			Type: "green"}}

	c.Assert(setBackendConfig(&ds, "green", []string{}), IsNil)
	c.Check(ds.TerraformBackendDefaults, DeepEquals, config.TerraformBackend{
		Type: "green"})
}

// --backend-config defaults to "gcs"; it must not silently replace a backend
// of another type, and an empty type must not make gcluster drop the flag.
func (s *MySuite) TestSetBackendConfig_Type(c *C) {
	const noType = ".*has no 'type='.*type=s3.*type=gcs.*"
	tests := []struct {
		currentType string
		flags       []string
		wantErr     string // "" for success
		wantType    string
	}{
		{"", []string{"bucket=b"}, "", "gcs"},
		{"gcs", []string{"bucket=b"}, "", "gcs"},
		{"s3", []string{"bucket=b"}, noType, ""},
		{"s3", []string{"bucket=b", "type=s3"}, "", "s3"},
		{"s3", []string{"type=gcs", "bucket=b"}, "", "gcs"},
		{"s3", []string{"bucket=type"}, noType, ""},
		{"s3", []string{"typed=x"}, noType, ""},
		// The parser does not trim, so "type " is not the type.
		{"s3", []string{"type = s3", "bucket=b"}, noType, ""},
		// A malformed entry is reported as such, whatever the current type.
		{"s3", []string{"notakv"}, "invalid format: 'notakv'.*", ""},
		{"", []string{"notakv"}, "invalid format: 'notakv'.*", ""},
		// An empty type is rejected, whatever the current type.
		{"s3", []string{"type=", "bucket=b"}, "invalid format: 'type=' needs a value.*", ""},
		{"s3", []string{"type=s3", "type="}, "invalid format: 'type=' needs a value.*", ""},
		{"", []string{"type= ", "bucket=b"}, "invalid format: 'type=' needs a value.*", ""},
		{"gcs", []string{"type="}, "invalid format: 'type=' needs a value.*", ""},
		// A type with spaces around it is rejected rather than written as is.
		{"", []string{"type= gcs ", "bucket=b"}, "invalid format: the type in 'type= gcs ' has leading or trailing spaces", ""},
		{"s3", []string{"type=s3 "}, "invalid format: the type in 'type=s3 ' has leading or trailing spaces", ""},
		// An entry with an empty name is rejected.
		{"", []string{"bucket=b", "=foo"}, "invalid format: '=foo' has an empty name", ""},
	}
	for _, tc := range tests {
		// The backend set in the deployment file, with a setting that the
		// flag does not repeat.
		before := config.TerraformBackend{Type: "from-file",
			Configuration: config.NewDict(map[string]cty.Value{"region": cty.StringVal("r")})}
		ds := config.DeploymentSettings{TerraformBackendDefaults: before}
		err := setBackendConfig(&ds, tc.currentType, tc.flags)
		comment := Commentf("currentType=%q flags=%q", tc.currentType, tc.flags)
		if tc.wantErr == "" {
			c.Check(err, IsNil, comment)
			c.Check(ds.TerraformBackendDefaults.Type, Equals, tc.wantType, comment)
			// The flag replaces the whole block: settings it does not
			// repeat are dropped.
			c.Check(ds.TerraformBackendDefaults.Configuration.Has("region"), Equals, false, comment)
			c.Check(ds.TerraformBackendDefaults.Configuration.Get("bucket"), DeepEquals, cty.StringVal("b"), comment)
		} else {
			c.Check(err, ErrorMatches, tc.wantErr, comment)
			// On error the deployment file's backend is left untouched.
			c.Check(ds.TerraformBackendDefaults, DeepEquals, before, comment)
		}
	}
}

func (s *MySuite) TestSetBackendConfig_NoTypeMentionsFullReplacement(c *C) {
	ds := config.DeploymentSettings{}
	err := setBackendConfig(&ds, "s3", []string{"bucket=b"})
	c.Assert(err, NotNil)
	c.Check(strings.Contains(err.Error(), "replaces the whole terraform_backend_defaults block"), Equals, true)
}

// --backend-config replaces the deployment file's backend if it sets one,
// otherwise the blueprint's.
func (s *MySuite) TestBackendTypeToReplace(c *C) {
	withType := func(t string) config.TerraformBackend { return config.TerraformBackend{Type: t} }
	c.Check(backendTypeToReplace(config.DeploymentSettings{TerraformBackendDefaults: withType("s3")},
		config.Blueprint{TerraformBackendDefaults: withType("gcs")}), Equals, "s3")
	c.Check(backendTypeToReplace(config.DeploymentSettings{},
		config.Blueprint{TerraformBackendDefaults: withType("s3")}), Equals, "s3")
	c.Check(backendTypeToReplace(config.DeploymentSettings{}, config.Blueprint{}), Equals, "")
}

func (s *MySuite) TestValidationLevels(c *C) {
	bp := config.Blueprint{}

	c.Check(setValidationLevel(&bp, "ERROR"), IsNil)
	c.Check(bp.ValidationLevel, Equals, config.ValidationError)

	c.Check(setValidationLevel(&bp, "WARNING"), IsNil)
	c.Check(bp.ValidationLevel, Equals, config.ValidationWarning)

	c.Check(setValidationLevel(&bp, "IGNORE"), IsNil)
	c.Check(bp.ValidationLevel, Equals, config.ValidationIgnore)

	c.Check(setValidationLevel(&bp, "INVALID"), NotNil)
}

func (s *MySuite) TestValidateMaybeDie(c *C) {
	bp := config.Blueprint{
		Validators:      []config.Validator{{Validator: "invalid"}},
		ValidationLevel: config.ValidationWarning,
	}
	ctx, _ := config.NewYamlCtx([]byte{})
	validateMaybeDie(bp, ctx) // smoke test
}
