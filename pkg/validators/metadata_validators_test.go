// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package validators

import (
	"math"
	"strings"
	"testing"

	"hpc-toolkit/pkg/config"
	"hpc-toolkit/pkg/modulereader"

	"github.com/zclconf/go-cty/cty"
)

func TestRegexValidator(t *testing.T) {
	// Base fake blueprint/module used by subtests
	baseBP := config.Blueprint{
		BlueprintName: "test-bp",
		Groups: []config.Group{
			{
				Name: "primary",
				Modules: []config.Module{
					{
						ID:     "test-module",
						Source: "test/module",
						Settings: config.NewDict(map[string]cty.Value{
							"name": cty.StringVal("Invalid-Name"),
						}),
					},
				},
			},
		},
	}

	validator := RegexValidator{}

	t.Run("fails_on_invalid_name", func(t *testing.T) {
		// rule targeting module.setting "name" via vars:
		rule := modulereader.ValidationRule{
			Validator:    "regex",
			ErrorMessage: "'name' must be lowercase and start with a letter.",
			Inputs: map[string]interface{}{
				"vars":    []interface{}{"name"},
				"pattern": "^[a-z]([-a-z0-9]*[a-z0-9])?$",
			},
		}

		err := validator.Validate(baseBP, baseBP.Groups[0].Modules[0], rule, baseBP.Groups[0], 0)
		if err == nil {
			t.Fatalf("expected validation error, got nil")
		}
		if !strings.Contains(err.Error(), "must be lowercase") {
			t.Fatalf("expected error message to contain 'must be lowercase', got: %q", err.Error())
		}
	})

	t.Run("passes_on_valid_name", func(t *testing.T) {
		// valid module.setting value
		bp := baseBP
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"name": cty.StringVal("validname"),
		})

		rule := modulereader.ValidationRule{
			Validator:    "regex",
			ErrorMessage: "'name' must be lowercase and start with a letter.",
			Inputs: map[string]interface{}{
				"vars":    []interface{}{"name"},
				"pattern": "^[a-z]([-a-z0-9]*[a-z0-9])?$",
			},
		}

		if err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0); err != nil {
			t.Fatalf("unexpected validation error: %v", err)
		}
	})

	t.Run("module_setting_equal_to_blueprint_var_is_validated", func(t *testing.T) {
		// when module.setting equals blueprint var, module-scoped validators should still validate it
		bp := baseBP
		// set blueprint var and module setting to the same INVALID value
		bp.Vars = config.NewDict(map[string]cty.Value{
			"name": cty.StringVal("Invalid-Name"),
		})
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"name": cty.StringVal("Invalid-Name"),
		})

		// module-scoped rule (uses vars: to indicate module.setting names)
		rule := modulereader.ValidationRule{
			Validator:    "regex",
			ErrorMessage: "'name' must be lowercase and start with a letter.",
			Inputs: map[string]interface{}{
				"vars":    []interface{}{"name"},
				"pattern": "^[a-z]([-a-z0-9]*[a-z0-9])?$",
			},
		}

		// Expect an error because the module setting (even though equal to bp var) is validated.
		if err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0); err == nil {
			t.Fatalf("expected validation error when module.setting equals blueprint var, got nil")
		}
	})

	t.Run("list_values_are_validated_elementwise", func(t *testing.T) {
		// module.setting is a list; validator should validate each element
		bp := baseBP
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"tags": cty.ListVal([]cty.Value{
				cty.StringVal("good"),
				cty.StringVal("BadTag"),
			}),
		})

		rule := modulereader.ValidationRule{
			Validator:    "regex",
			ErrorMessage: "'tags' must be lowercase-only.",
			Inputs: map[string]interface{}{
				"vars":    []interface{}{"tags"},
				"pattern": "^[a-z]+$",
			},
		}

		err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0)
		if err == nil {
			t.Fatalf("expected validation error for list containing invalid element, got nil")
		}
		if !strings.Contains(err.Error(), "must be lowercase-only") {
			t.Fatalf("unexpected error message: %q", err.Error())
		}
	})

	t.Run("passes_when_setting_is_unknown", func(t *testing.T) {
		bp := baseBP
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"name": cty.UnknownVal(cty.String),
		})
		rule := modulereader.ValidationRule{
			Validator: "regex",
			Inputs: map[string]interface{}{
				"vars":    []interface{}{"name"},
				"pattern": "^[a-z]+$",
			},
		}
		if err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0); err != nil {
			t.Fatalf("unexpected error when setting is unknown: %v", err)
		}
	})

	t.Run("passes_when_setting_is_null", func(t *testing.T) {
		bp := baseBP
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"name": cty.NullVal(cty.String),
		})
		rule := modulereader.ValidationRule{
			Validator: "regex",
			Inputs: map[string]interface{}{
				"vars":    []interface{}{"name"},
				"pattern": "^[a-z]+$",
			},
		}
		if err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0); err != nil {
			t.Fatalf("unexpected error when setting is null: %v", err)
		}
	})

	t.Run("passes_when_setting_is_non_string", func(t *testing.T) {
		bp := baseBP
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"name": cty.NumberIntVal(123),
		})
		rule := modulereader.ValidationRule{
			Validator: "regex",
			Inputs: map[string]interface{}{
				"vars":    []interface{}{"name"},
				"pattern": "^[a-z]+$",
			},
		}
		if err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0); err != nil {
			t.Fatalf("unexpected error when setting is non-string: %v", err)
		}
	})
}

func createConcatTestBP(baseBP config.Blueprint, depName, saName cty.Value, depMissing, saMissing bool) config.Blueprint {
	bp := baseBP
	bp.Vars = config.NewDict(map[string]cty.Value{})
	if !depMissing {
		depVal := cty.StringVal("my-dep")
		if depName != cty.NilVal {
			depVal = depName
		}
		bp.Vars = config.NewDict(map[string]cty.Value{"deployment_name": depVal})
	}

	bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{})
	if !saMissing {
		saVal := cty.StringVal("sa-name")
		if saName != cty.NilVal {
			saVal = saName
		}
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{"name": saVal})
	}
	return bp
}

func TestRegexValidator_ConcatMode(t *testing.T) {
	mockInfo := modulereader.ModuleInfo{
		Inputs: []modulereader.VarInfo{
			{Name: "name_with_default", Type: cty.String, Default: "default-sa"},
			{Name: "invalid_default", Type: cty.String, Default: "INVALID_SA"},
		},
	}
	modulereader.SetModuleInfo("test/module", "terraform", mockInfo)
	modulereader.SetModuleInfo("test/module", "", mockInfo)

	baseBP := config.Blueprint{
		BlueprintName: "test-bp",
		Vars: config.NewDict(map[string]cty.Value{
			"deployment_name": cty.StringVal("my-dep"),
		}),
		Groups: []config.Group{
			{
				Name: "primary",
				Modules: []config.Module{
					{
						ID:       "test-module",
						Source:   "test/module",
						Kind:     config.TerraformKind,
						Settings: config.NewDict(map[string]cty.Value{"name": cty.StringVal("sa-name")}),
					},
				},
			},
		},
	}

	validator := RegexValidator{}
	tests := []struct {
		name        string
		depName     cty.Value
		saName      cty.Value
		varNames    []interface{}
		depMissing  bool
		saMissing   bool
		notOptional bool
		wantErrSub  string
	}{
		{
			name:    "passes_on_valid_id",
			depName: cty.StringVal("my-dep"),
			saName:  cty.StringVal("sa-name"),
		},
		{
			name:    "passes_on_exact_max_length_30_chars",
			depName: cty.StringVal("a-1234567890-1234567890"),
			saName:  cty.StringVal("123456"),
		},
		{
			name:    "passes_on_exact_min_length_6_chars",
			depName: cty.StringVal("ab"),
			saName:  cty.StringVal("cde"),
		},
		{
			name:       "fails_when_too_long",
			depName:    cty.StringVal("a-very-long-deployment-name-that-exceeds"),
			saName:     cty.StringVal("sa-name"),
			wantErrSub: "does not match pattern",
		},
		{
			name:       "fails_on_length_31_chars",
			depName:    cty.StringVal("a-1234567890-1234567890"),
			saName:     cty.StringVal("1234567"),
			wantErrSub: "does not match pattern",
		},
		{
			name:       "fails_when_too_short",
			depName:    cty.StringVal("a"),
			saName:     cty.StringVal("b"),
			wantErrSub: "does not match pattern",
		},
		{
			name:       "fails_on_invalid_characters",
			saName:     cty.StringVal("SA-NAME"),
			wantErrSub: "does not match pattern",
		},
		{
			name:    "passes_when_deployment_name_is_unknown",
			depName: cty.UnknownVal(cty.String),
		},
		{
			name:   "passes_when_name_is_unknown",
			saName: cty.UnknownVal(cty.String),
		},
		{
			name:       "fails_when_name_is_null",
			saName:     cty.NullVal(cty.String),
			wantErrSub: "cannot be null",
		},
		{
			name:       "fails_when_deployment_name_is_null",
			depName:    cty.NullVal(cty.String),
			saName:     cty.StringVal("valid-sa-name"),
			wantErrSub: "cannot be null",
		},
		{
			name:       "passes_when_deployment_name_is_missing_and_rule_is_optional",
			depMissing: true,
		},
		{
			name:    "passes_when_deployment_name_is_unknown_even_if_other_parts_are_invalid",
			depName: cty.UnknownVal(cty.String),
			saName:  cty.StringVal("INVALID-SA"),
		},
		{
			name:      "passes_when_module_setting_falls_back_to_default",
			depName:   cty.StringVal("my-dep"),
			varNames:  []interface{}{"deployment_name", "name_with_default"},
			saMissing: true,
		},
		{
			name:       "fails_when_module_setting_default_violates_pattern",
			depName:    cty.StringVal("my-dep"),
			varNames:   []interface{}{"deployment_name", "invalid_default"},
			saMissing:  true,
			wantErrSub: "does not match pattern",
		},
		{
			name:       "fails_when_setting_is_non_string",
			saName:     cty.NumberIntVal(123),
			wantErrSub: "must be a string",
		},
		{
			name:       "fails_when_setting_is_unknown_number",
			saName:     cty.UnknownVal(cty.Number),
			wantErrSub: "must be a string",
		},
		{
			name:        "fails_when_setting_is_missing_and_no_default_and_not_optional",
			varNames:    []interface{}{"deployment_name", "missing_var"},
			notOptional: true,
			wantErrSub:  "setting \"missing_var\" not found in module \"test-module\" settings",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			bp := createConcatTestBP(baseBP, tc.depName, tc.saName, tc.depMissing, tc.saMissing)
			rule := modulereader.ValidationRule{
				Validator: "regex",
				Inputs: map[string]interface{}{
					"vars":      []interface{}{"deployment_name", "name"},
					"concat":    true,
					"separator": "-",
					"pattern":   "^[a-z][-a-z0-9]{4,28}[a-z0-9]$",
				},
			}
			if tc.varNames != nil {
				rule.Inputs["vars"] = tc.varNames
			}
			if tc.notOptional {
				rule.Inputs["optional"] = false
			}

			err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0)
			if tc.wantErrSub == "" && err != nil {
				t.Fatalf("unexpected validation error: %v", err)
			}
			if tc.wantErrSub != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tc.wantErrSub)
				}
				if !strings.Contains(err.Error(), tc.wantErrSub) {
					t.Fatalf("expected error containing %q, got: %q", tc.wantErrSub, err.Error())
				}
			}
		})
	}
}

func TestResolveSettingToString(t *testing.T) {
	mockInfo := modulereader.ModuleInfo{
		Inputs: []modulereader.VarInfo{
			{Name: "default_string", Type: cty.String, Default: "fallback_val"},
			{Name: "default_number", Type: cty.Number, Default: 100},
		},
	}
	modulereader.SetModuleInfo("test/module", "terraform", mockInfo)
	modulereader.SetModuleInfo("test/module", "", mockInfo)

	bp := config.Blueprint{
		BlueprintName: "test-bp",
		Vars: config.NewDict(map[string]cty.Value{
			"global_str": cty.StringVal("global_val"),
		}),
		Groups: []config.Group{
			{
				Name: "primary",
				Modules: []config.Module{
					{
						ID:     "test-mod",
						Source: "test/module",
						Kind:   config.TerraformKind,
						Settings: config.NewDict(map[string]cty.Value{
							"str_setting":  cty.StringVal("explicit_val"),
							"num_setting":  cty.NumberIntVal(42),
							"bool_setting": cty.BoolVal(true),
							"null_setting": cty.NullVal(cty.String),
							"null_num":     cty.NullVal(cty.Number),
							"unknown_str":  cty.UnknownVal(cty.String),
							"unknown_num":  cty.UnknownVal(cty.Number),
							"list_setting": cty.ListVal([]cty.Value{cty.NumberIntVal(1)}),
							"map_setting":  cty.ObjectVal(map[string]cty.Value{"k": cty.StringVal("v")}),
						}),
					},
				},
			},
		},
	}
	mod := bp.Groups[0].Modules[0]
	group := bp.Groups[0]

	tests := []struct {
		name        string
		setting     string
		optional    bool
		allowNull   bool
		expectedVal string
		expectKnown bool
		wantErrSub  string
	}{
		{name: "explicit_string", setting: "str_setting", expectKnown: true, expectedVal: "explicit_val"},
		{name: "module_default", setting: "default_string", expectKnown: true, expectedVal: "fallback_val"},
		{name: "global_var", setting: "global_str", expectKnown: true, expectedVal: "global_val"},
		{name: "missing_optional", setting: "nonexistent", optional: true, expectKnown: false},
		{name: "missing_not_optional", setting: "nonexistent", optional: false, wantErrSub: "not found in module"},
		{name: "number_setting", setting: "num_setting", wantErrSub: "must be a string"},
		{name: "bool_setting", setting: "bool_setting", wantErrSub: "must be a string"},
		{name: "list_setting", setting: "list_setting", wantErrSub: "must be a string"},
		{name: "map_setting", setting: "map_setting", wantErrSub: "must be a string"},
		{name: "unknown_number", setting: "unknown_num", wantErrSub: "must be a string"},
		{name: "unknown_string", setting: "unknown_str", expectKnown: false},
		{name: "null_string_not_allowed", setting: "null_setting", allowNull: false, wantErrSub: "cannot be null"},
		{name: "null_string_allowed", setting: "null_setting", allowNull: true, expectKnown: true, expectedVal: ""},
		{name: "null_number_allowed", setting: "null_num", allowNull: true, wantErrSub: "must be a string"},
		{name: "null_number_not_allowed", setting: "null_num", allowNull: false, wantErrSub: "must be a string"},
		{name: "default_number", setting: "default_number", wantErrSub: "must be a string"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			val, known, _, err := resolveSettingToString(bp, group, 0, mod, tc.setting, tc.optional, tc.allowNull)
			if tc.wantErrSub != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tc.wantErrSub)
				}
				if !strings.Contains(err.Error(), tc.wantErrSub) {
					t.Fatalf("expected error containing %q, got: %q", tc.wantErrSub, err.Error())
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if known != tc.expectKnown || val != tc.expectedVal {
				t.Fatalf("expected known=%v, val=%q; got known=%v, val=%q", tc.expectKnown, tc.expectedVal, known, val)
			}
		})
	}
}

func TestAllowedEnumValidator(t *testing.T) {
	baseBP := config.Blueprint{
		BlueprintName: "test-bp",
		Groups: []config.Group{
			{
				Name: "primary",
				Modules: []config.Module{
					{
						ID:     "test-module",
						Source: "test/module",
						Settings: config.NewDict(map[string]cty.Value{
							"network_routing_mode": cty.StringVal("GLOBAL"),
						}),
					},
				},
			},
		},
	}

	validator := AllowedEnumValidator{}

	t.Run("validates_network_routing_mode_from_metadata_example", func(t *testing.T) {
		bp := baseBP
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"network_routing_mode": cty.StringVal("INVALID_MODE"),
		})

		rule := modulereader.ValidationRule{
			Validator:    "allowed_enum",
			ErrorMessage: "'network_routing_mode' must be GLOBAL or REGIONAL.",
			Inputs: map[string]interface{}{
				"vars":    []interface{}{"network_routing_mode"},
				"allowed": []interface{}{"GLOBAL", "REGIONAL"},
			},
		}

		// 1. Test failure with invalid value
		err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0)
		if err == nil {
			t.Fatal("expected error for invalid routing mode, got nil")
		}
		if !strings.Contains(err.Error(), "'network_routing_mode' must be GLOBAL or REGIONAL.") {
			t.Fatalf("unexpected error message: %q", err.Error())
		}

		// 2. Test failure with lowercase value (default case_sensitive is true)
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"network_routing_mode": cty.StringVal("global"),
		})
		if err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0); err == nil {
			t.Fatal("expected error for lowercase 'global' due to default case sensitivity, got nil")
		}

		// 3. Test success with correct uppercase value
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"network_routing_mode": cty.StringVal("GLOBAL"),
		})
		if err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0); err != nil {
			t.Fatalf("unexpected error for valid routing mode 'GLOBAL': %v", err)
		}

		// 4. Test success with correct uppercase value 'REGIONAL'
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"network_routing_mode": cty.StringVal("REGIONAL"),
		})
		if err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0); err != nil {
			t.Fatalf("unexpected error for valid routing mode 'REGIONAL': %v", err)
		}
	})

	t.Run("handles_explicit_case_insensitive_matching", func(t *testing.T) {
		bp := baseBP
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"tier": cty.StringVal("basic_ssd"),
		})

		rule := modulereader.ValidationRule{
			Validator: "allowed_enum",
			Inputs: map[string]interface{}{
				"vars":           []interface{}{"tier"},
				"allowed":        []interface{}{"BASIC_SSD"},
				"case_sensitive": false,
			},
		}

		if err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0); err != nil {
			t.Fatalf("expected case-insensitive match to pass, got: %v", err)
		}
	})

	t.Run("fails_on_null_when_allow_null_is_false", func(t *testing.T) {
		bp := baseBP
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"tier": cty.NullVal(cty.String),
		})

		rule := modulereader.ValidationRule{
			Validator: "allowed_enum",
			Inputs: map[string]interface{}{
				"vars":       []interface{}{"tier"},
				"allowed":    []interface{}{"BASIC_SSD"},
				"allow_null": false,
			},
		}

		if err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0); err == nil {
			t.Fatal("expected error for null value when allow_null is false, got nil")
		}
	})

	t.Run("passes_on_null_when_allow_null_is_true", func(t *testing.T) {
		bp := baseBP
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"tier": cty.NullVal(cty.String),
		})

		rule := modulereader.ValidationRule{
			Validator: "allowed_enum",
			Inputs: map[string]interface{}{
				"vars":       []interface{}{"tier"},
				"allowed":    []interface{}{"BASIC_SSD"},
				"allow_null": true,
			},
		}

		if err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0); err != nil {
			t.Fatalf("unexpected error for null value when allow_null is true: %v", err)
		}
	})

	t.Run("fails_with_missing_allowed_input", func(t *testing.T) {
		rule := modulereader.ValidationRule{
			Validator: "allowed_enum",
			Inputs: map[string]interface{}{
				"vars": []interface{}{"tier"},
			},
		}

		err := validator.Validate(baseBP, baseBP.Groups[0].Modules[0], rule, baseBP.Groups[0], 0)
		if err == nil {
			t.Fatal("expected error for missing 'allowed' input, got nil")
		}
		if !strings.Contains(err.Error(), "missing an 'allowed' list") {
			t.Fatalf("unexpected error message: %v", err)
		}
	})
}

func TestRangeValidator_Numeric(t *testing.T) {
	baseBP := config.Blueprint{
		BlueprintName: "test-bp",
		Groups: []config.Group{
			{
				Name: "primary",
				Modules: []config.Module{
					{
						ID:     "test-module",
						Source: "test/module",
						Settings: config.NewDict(map[string]cty.Value{
							"single_value": cty.NumberIntVal(7),
						}),
					},
				},
			},
		},
	}

	validator := RangeValidator{}
	t.Run("passes_on_valid_value", func(t *testing.T) {
		rule := modulereader.ValidationRule{
			Validator:    "range",
			ErrorMessage: "'single_value' value is too high",
			Inputs: map[string]interface{}{
				"vars": []interface{}{"single_value"},
				"min":  2,
				"max":  10,
			},
		}
		if err := validator.Validate(baseBP, baseBP.Groups[0].Modules[0], rule, baseBP.Groups[0], 0); err != nil {
			t.Fatalf("unexpected validation error: %v", err)
		}
	})

	t.Run("fails_on_value_below_min", func(t *testing.T) {
		bp := baseBP
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"single_value": cty.NumberIntVal(1),
		})

		rule := modulereader.ValidationRule{
			Validator:    "range",
			ErrorMessage: "'single_value' value is too low",
			Inputs: map[string]interface{}{
				"vars": []interface{}{"single_value"},
				"min":  2,
				"max":  10,
			},
		}

		err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0)
		if err == nil {
			t.Fatalf("expected validation error, got nil")
		}
		if !strings.Contains(err.Error(), "value is too low") {
			t.Fatalf("expected error message to contain 'value is too low', got: %q", err.Error())
		}
	})

	t.Run("fails_on_value_above_max", func(t *testing.T) {
		bp := baseBP
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"single_value": cty.NumberIntVal(14),
		})

		rule := modulereader.ValidationRule{
			Validator:    "range",
			ErrorMessage: "'single_value' value is too high",
			Inputs: map[string]interface{}{
				"vars": []interface{}{"single_value"},
				"min":  2,
				"max":  10,
			},
		}

		err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0)
		if err == nil {
			t.Fatalf("expected validation error, got nil")
		}
		if !strings.Contains(err.Error(), "value is too high") {
			t.Fatalf("expected error message to contain 'value is too high', got: %q", err.Error())
		}
	})

	t.Run("passes_on_valid_list_values", func(t *testing.T) {
		bp := baseBP
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"list_values": cty.ListVal([]cty.Value{
				cty.NumberIntVal(100),
				cty.NumberIntVal(150),
				cty.NumberIntVal(200),
			}),
		})
		rule := modulereader.ValidationRule{
			Validator:    "range",
			ErrorMessage: "'list_values' contains values that are too low",
			Inputs: map[string]interface{}{
				"vars":         []interface{}{"list_values"},
				"min":          100,
				"max":          200,
				"length_check": false,
			},
		}
		if err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0); err != nil {
			t.Fatalf("unexpected validation error: %v", err)
		}
	})

	t.Run("fails_on_list_values_below_min", func(t *testing.T) {
		bp := baseBP
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"list_values": cty.ListVal([]cty.Value{
				cty.NumberIntVal(90),
				cty.NumberIntVal(150),
			}),
		})

		rule := modulereader.ValidationRule{
			Validator:    "range",
			ErrorMessage: "'list_values' contains values that are too low",
			Inputs: map[string]interface{}{
				"vars": []interface{}{"list_values"},
				"min":  100,
				"max":  200,
			},
		}

		err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0)
		if err == nil {
			t.Fatalf("expected validation error, got nil")
		}
		if !strings.Contains(err.Error(), "too low") {
			t.Fatalf("expected error message to contain 'too low', got: %q", err.Error())
		}
	})

	t.Run("fails_on_list_values_above_max", func(t *testing.T) {
		bp := baseBP
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"list_values": cty.ListVal([]cty.Value{
				cty.NumberIntVal(148),
				cty.NumberIntVal(4675),
			}),
		})

		rule := modulereader.ValidationRule{
			Validator:    "range",
			ErrorMessage: "'list_values' contains values that are too high",
			Inputs: map[string]interface{}{
				"vars": []interface{}{"list_values"},
				"min":  100,
				"max":  200,
			},
		}

		err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0)
		if err == nil {
			t.Fatalf("expected validation error, got nil")
		}
		if !strings.Contains(err.Error(), "too high") {
			t.Fatalf("expected error message to contain 'too high', got: %q", err.Error())
		}
	})

	t.Run("fails_on_float_value", func(t *testing.T) {
		bp := baseBP
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"float_var": cty.NumberFloatVal(2.5),
		})
		rule := modulereader.ValidationRule{
			Validator: "range",
			Inputs: map[string]interface{}{
				"vars": []interface{}{"float_var"},
				"min":  1,
				"max":  5,
			},
		}
		err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0)
		if err == nil {
			t.Fatalf("expected failure for non-integer numeric value")
		}
		if !strings.Contains(err.Error(), "range validator only supports integer numbers") {
			t.Fatalf("expected error message to contain 'range validator only supports integer numbers', got: %q", err.Error())
		}
	})
}

func TestRangeValidator_Length(t *testing.T) {
	baseBP := config.Blueprint{
		BlueprintName: "test-bp",
		Groups: []config.Group{
			{
				Name: "primary",
				Modules: []config.Module{
					{
						ID:     "test-module",
						Source: "test/module",
						Settings: config.NewDict(map[string]cty.Value{
							"list_strings": cty.ListVal([]cty.Value{
								cty.StringVal("net-a"),
								cty.StringVal("net-b"),
								cty.StringVal("net-c"),
							}),
						}),
					},
				},
			},
		},
	}

	validator := RangeValidator{}

	t.Run("passes_on_valid_list_length", func(t *testing.T) {
		rule := modulereader.ValidationRule{
			Validator:    "range",
			ErrorMessage: "'list_strings' list length is too low",
			Inputs: map[string]interface{}{
				"vars":         []interface{}{"list_strings"},
				"min":          2,
				"max":          4,
				"length_check": true,
			},
		}
		if err := validator.Validate(baseBP, baseBP.Groups[0].Modules[0], rule, baseBP.Groups[0], 0); err != nil {
			t.Fatalf("unexpected validation error: %v", err)
		}
	})

	t.Run("fails_on_list_length_below_min", func(t *testing.T) {
		bp := baseBP
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"list_strings": cty.ListVal([]cty.Value{
				cty.StringVal("net-a"),
			}),
		})
		rule := modulereader.ValidationRule{
			Validator:    "range",
			ErrorMessage: "'list_strings' list length is too low",
			Inputs: map[string]interface{}{
				"vars":         []interface{}{"list_strings"},
				"min":          2,
				"max":          4,
				"length_check": true,
			},
		}

		err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0)
		if err == nil {
			t.Fatalf("expected validation error, got nil")
		}
		if !strings.Contains(err.Error(), "too low") {
			t.Fatalf("expected error message to contain 'too low', got: %q", err.Error())
		}
	})

	t.Run("fails_on_list_length_above_max", func(t *testing.T) {
		bp := baseBP
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"list_strings": cty.ListVal([]cty.Value{
				cty.StringVal("net-a"),
				cty.StringVal("net-b"),
				cty.StringVal("net-c"),
				cty.StringVal("net-d"),
				cty.StringVal("net-e"),
				cty.StringVal("net-f"),
			}),
		})
		rule := modulereader.ValidationRule{
			Validator:    "range",
			ErrorMessage: "'list_strings' list length is too high",
			Inputs: map[string]interface{}{
				"vars":         []interface{}{"list_strings"},
				"min":          2,
				"max":          4,
				"length_check": true,
			},
		}

		err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0)
		if err == nil {
			t.Fatalf("expected validation error, got nil")
		}
		if !strings.Contains(err.Error(), "too high") {
			t.Fatalf("expected error message to contain 'too high', got: %q", err.Error())
		}
	})
}

func TestExclusiveValidator(t *testing.T) {
	baseBP := config.Blueprint{
		BlueprintName: "test-bp",
		Groups: []config.Group{
			{
				Name: "primary",
				Modules: []config.Module{
					{
						ID:       "test-module",
						Source:   "test/module",
						Settings: config.NewDict(map[string]cty.Value{}),
					},
				},
			},
		},
	}

	validator := ExclusiveValidator{}

	t.Run("passes_on_empty_exclusion", func(t *testing.T) {
		rule := modulereader.ValidationRule{
			Validator:    "exclusive",
			ErrorMessage: "Only one of 'var_a' or 'var_b' should be present.",
			Inputs: map[string]interface{}{
				"vars": []interface{}{"var_a", "var_b"},
			},
		}
		if err := validator.Validate(baseBP, baseBP.Groups[0].Modules[0], rule, baseBP.Groups[0], 0); err != nil {
			t.Fatalf("unexpected validation error: %v", err)
		}
	})
	t.Run("passes_on_valid_exclusion", func(t *testing.T) {
		bp := baseBP
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"var_a": cty.StringVal("one"),
		})
		rule := modulereader.ValidationRule{
			Validator:    "exclusive",
			ErrorMessage: "Only one of 'var_a' or 'var_b' should be set.",
			Inputs: map[string]interface{}{
				"vars": []interface{}{"var_a", "var_b"},
			},
		}
		if err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0); err != nil {
			t.Fatalf("unexpected validation error: %v", err)
		}
	})
	t.Run("fails_on_multiple_set_variables", func(t *testing.T) {
		bp := baseBP
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"var_a": cty.StringVal("one"),
			"var_b": cty.NumberIntVal(2),
		})
		rule := modulereader.ValidationRule{
			Validator:    "exclusive",
			ErrorMessage: "Only one of 'var_a' or 'var_b' should be set.",
			Inputs: map[string]interface{}{
				"vars": []interface{}{"var_a", "var_b"},
			},
		}
		err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0)
		if err == nil {
			t.Fatalf("expected validation error, got nil")
		}
		if !strings.Contains(err.Error(), "Only one of 'var_a' or 'var_b' should be set.") {
			t.Fatalf("unexpected error message: %q", err.Error())
		}
	})
	t.Run("passes_on_zero_or_empty_variables", func(t *testing.T) {
		bp := baseBP
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"var_a": cty.StringVal(""),
			"var_b": cty.NumberIntVal(0),
			"var_c": cty.False,
			"var_d": cty.ListValEmpty(cty.String),
		})
		rule := modulereader.ValidationRule{
			Validator:    "exclusive",
			ErrorMessage: "Only one variable should be set.",
			Inputs: map[string]interface{}{
				"vars": []interface{}{"var_a", "var_b", "var_c", "var_d"},
			},
		}
		if err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0); err != nil {
			t.Fatalf("unexpected validation error: %v", err)
		}
	})
	t.Run("passes_with_one_set_variable_and_others_empty", func(t *testing.T) {
		bp := baseBP
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"var_a": cty.StringVal("one"),
			"var_b": cty.NumberIntVal(0),
			"var_c": cty.False,
		})
		rule := modulereader.ValidationRule{
			Validator:    "exclusive",
			ErrorMessage: "Only one variable should be set.",
			Inputs: map[string]interface{}{
				"vars": []interface{}{"var_a", "var_b", "var_c"},
			},
		}
		if err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0); err != nil {
			t.Fatalf("unexpected validation error: %v", err)
		}
	})
	t.Run("fails_on_non_empty_map_and_other_set_variable", func(t *testing.T) {
		bp := baseBP
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"var_a": cty.ObjectVal(map[string]cty.Value{"key": cty.StringVal("value")}),
			"var_b": cty.NumberIntVal(2),
		})
		rule := modulereader.ValidationRule{
			Validator:    "exclusive",
			ErrorMessage: "Only one of 'var_a' or 'var_b' should be set.",
			Inputs: map[string]interface{}{
				"vars": []interface{}{"var_a", "var_b"},
			},
		}
		err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0)
		if err == nil {
			t.Fatalf("expected validation error, got nil")
		}
		if !strings.Contains(err.Error(), "Only one of 'var_a' or 'var_b' should be set.") {
			t.Fatalf("unexpected error message: %q", err.Error())
		}
	})
	t.Run("fails_when_enable_flex_start_and_spot_both_true", func(t *testing.T) {
		bp := baseBP
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"enable_flex_start": cty.True,
			"spot":              cty.True,
		})
		rule := modulereader.ValidationRule{
			Validator:    "exclusive",
			ErrorMessage: "Both enable_flex_start and spot consumption option cannot be set to true at the same time.",
			Inputs: map[string]interface{}{
				"vars": []interface{}{"enable_flex_start", "spot"},
			},
		}
		err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0)
		if err == nil {
			t.Fatalf("expected validation error when both enable_flex_start and spot are true, got nil")
		}
		if !strings.Contains(err.Error(), "Both enable_flex_start and spot consumption option cannot be set to true at the same time.") {
			t.Fatalf("unexpected error message: %q", err.Error())
		}
	})
	t.Run("passes_when_spot_true_and_enable_flex_start_false", func(t *testing.T) {
		bp := baseBP
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"enable_flex_start": cty.False,
			"spot":              cty.True,
		})
		rule := modulereader.ValidationRule{
			Validator:    "exclusive",
			ErrorMessage: "Both enable_flex_start and spot consumption option cannot be set to true at the same time.",
			Inputs: map[string]interface{}{
				"vars": []interface{}{"enable_flex_start", "spot"},
			},
		}
		if err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0); err != nil {
			t.Fatalf("unexpected validation error: %v", err)
		}
	})
}

func TestExclusiveValidator_NegativeNumbers(t *testing.T) {
	validator := ExclusiveValidator{}
	cases := []struct {
		name     string
		settings map[string]cty.Value
		minSet   interface{}
		wantErr  bool
	}{
		{
			name: "fails_when_one_positive_and_one_negative",
			settings: map[string]cty.Value{
				"var_a": cty.NumberIntVal(1),
				"var_b": cty.NumberIntVal(-1),
			},
			wantErr: true,
		},
		{
			name: "fails_when_both_negative_int_and_float",
			settings: map[string]cty.Value{
				"var_a": cty.NumberIntVal(-2),
				"var_b": cty.NumberFloatVal(-0.5),
			},
			wantErr: true,
		},
		{
			name: "passes_when_one_negative_and_one_zero",
			settings: map[string]cty.Value{
				"var_a": cty.NumberIntVal(-1),
				"var_b": cty.NumberIntVal(0),
			},
			wantErr: false,
		},
		{
			name: "passes_min_set_with_negative_number",
			settings: map[string]cty.Value{
				"var_a": cty.NumberIntVal(-1),
			},
			minSet:  1,
			wantErr: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bp := createBaseTestBlueprint()
			bp.Groups[0].Modules[0].Settings = config.NewDict(tc.settings)
			inputs := map[string]interface{}{
				"vars": []interface{}{"var_a", "var_b"},
			}
			if tc.minSet != nil {
				inputs["min_set"] = tc.minSet
			}
			rule := modulereader.ValidationRule{
				Validator:    "exclusive",
				ErrorMessage: "Only one of 'var_a' or 'var_b' should be set.",
				Inputs:       inputs,
			}
			err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0)
			if (err != nil) != tc.wantErr {
				t.Fatalf("Validate() error = %v, wantErr = %v", err, tc.wantErr)
			}
		})
	}
}

func TestConditionalValidator_Triggers(t *testing.T) {
	baseBP := config.Blueprint{
		BlueprintName: "test-bp",
		Groups: []config.Group{
			{
				Name: "primary",
				Modules: []config.Module{
					{ID: "test-module", Source: "test/module", Settings: config.NewDict(map[string]cty.Value{})},
				},
			},
		},
	}
	validator := ConditionalValidator{}

	t.Run("fails_on_missing_trigger_input_in_rule", func(t *testing.T) {
		rule := modulereader.ValidationRule{
			Validator: "conditional",
			Inputs:    map[string]interface{}{"dependent": "foo"},
		}
		err := validator.Validate(baseBP, baseBP.Groups[0].Modules[0], rule, baseBP.Groups[0], 0)
		if err == nil || !strings.Contains(err.Error(), "missing 'trigger'") {
			t.Fatalf("expected error for missing 'trigger' input, got: %v", err)
		}
	})

	t.Run("handles_null_equals_false_for_trigger_value", func(t *testing.T) {
		rule := modulereader.ValidationRule{
			Validator: "conditional",
			Inputs: map[string]interface{}{
				"trigger":       "missing_var",
				"trigger_value": false,
				"dependent":     "dep",
				"optional":      true,
			},
		}
		err := validator.Validate(baseBP, baseBP.Groups[0].Modules[0], rule, baseBP.Groups[0], 0)
		if err == nil || !strings.Contains(err.Error(), "variable \"dep\" is required") {
			t.Fatal("expected dependent check to trigger because null matches false")
		}
	})

	t.Run("passes_when_trigger_missing_in_blueprint_and_optional", func(t *testing.T) {
		rule := modulereader.ValidationRule{
			Validator: "conditional",
			Inputs: map[string]interface{}{
				"trigger":   "missing_var",
				"dependent": "dep_var",
				"optional":  true,
			},
		}
		if err := validator.Validate(baseBP, baseBP.Groups[0].Modules[0], rule, baseBP.Groups[0], 0); err != nil {
			t.Fatalf("unexpected error for missing optional trigger: %v", err)
		}
	})

	t.Run("fails_when_trigger_missing_in_blueprint_and_not_optional", func(t *testing.T) {
		rule := modulereader.ValidationRule{
			Validator: "conditional",
			Inputs: map[string]interface{}{
				"trigger":   "missing_var",
				"dependent": "dep_var",
				"optional":  false,
			},
		}
		err := validator.Validate(baseBP, baseBP.Groups[0].Modules[0], rule, baseBP.Groups[0], 0)
		if err == nil || !strings.Contains(err.Error(), "setting \"missing_var\" not found") {
			t.Fatalf("expected error for missing required trigger, got: %v", err)
		}
	})

	t.Run("skips_when_trigger_is_false_and_no_trigger_value_provided", func(t *testing.T) {
		bp := baseBP
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"trigger_var": cty.BoolVal(false),
		})
		rule := modulereader.ValidationRule{
			Validator: "conditional",
			Inputs: map[string]interface{}{
				"trigger":   "trigger_var",
				"dependent": "dep_var",
			},
		}
		if err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0); err != nil {
			t.Fatalf("validation should have skipped, but got error: %v", err)
		}
	})

	t.Run("passes_when_triggers_map_matches", func(t *testing.T) {
		bp := baseBP
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"provisioning_engine":  cty.StringVal("MIG"),
			"enable_placement":     cty.True,
			"accelerator_topology": cty.StringVal("1x72"),
		})
		rule := modulereader.ValidationRule{
			Validator: "conditional",
			Inputs: map[string]interface{}{
				"triggers": map[string]interface{}{
					"provisioning_engine": "MIG",
					"enable_placement":    true,
				},
				"dependent": "accelerator_topology",
			},
		}
		if err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0); err != nil {
			t.Fatalf("expected triggers map to pass, got: %v", err)
		}
	})

	t.Run("fails_when_triggers_map_matches_but_dependent_missing", func(t *testing.T) {
		bp := baseBP
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"provisioning_engine": cty.StringVal("MIG"),
			"enable_placement":    cty.True,
		})
		rule := modulereader.ValidationRule{
			Validator: "conditional",
			Inputs: map[string]interface{}{
				"triggers": map[string]interface{}{
					"provisioning_engine": "MIG",
					"enable_placement":    true,
				},
				"dependent": "accelerator_topology",
			},
		}
		err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0)
		if err == nil {
			t.Fatalf("expected error when triggers match and dependent is missing, got nil")
		}
		expectedMsg := `variable "accelerator_topology" is required when [enable_placement=true, provisioning_engine=MIG] condition is met`
		if !strings.Contains(err.Error(), expectedMsg) {
			t.Fatalf("expected error message %q, got %q", expectedMsg, err.Error())
		}
	})
}

func TestConditionalValidator_TriggersNilExpectedValue(t *testing.T) {
	// A nil trigger value resolves through the module defaults, so the module must be
	// registered; without this the lookup of an unset trigger panics in InfoOrDie.
	const testSource = "test/nil-trigger-module"
	modulereader.SetModuleInfo(testSource, "terraform", modulereader.ModuleInfo{})
	modulereader.SetModuleInfo(testSource, "", modulereader.ModuleInfo{})
	t.Cleanup(func() {
		modulereader.SetModuleInfo(testSource, "terraform", modulereader.ModuleInfo{})
		modulereader.SetModuleInfo(testSource, "", modulereader.ModuleInfo{})
	})

	baseBP := config.Blueprint{
		BlueprintName: "test-bp",
		Groups: []config.Group{
			{
				Name: "primary",
				Modules: []config.Module{
					{ID: "test-module", Source: testSource, Settings: config.NewDict(map[string]cty.Value{})},
				},
			},
		},
	}
	validator := ConditionalValidator{}

	rule := modulereader.ValidationRule{
		Validator:    "conditional",
		ErrorMessage: "When 'accelerator_topology' is specified with 'provisioning_engine: MIG', 'node_count_dynamic_max' must be explicitly set to 0.",
		Inputs: map[string]interface{}{
			"triggers": map[string]interface{}{
				"accelerator_topology": nil,
				"provisioning_engine":  "MIG",
				"dws_flex.enabled":     false,
			},
			"dependent":       "node_count_dynamic_max",
			"dependent_value": 0,
		},
	}

	bp := baseBP
	bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
		"accelerator_topology":   cty.StringVal("1x72"),
		"provisioning_engine":    cty.StringVal("MIG"),
		"node_count_dynamic_max": cty.NumberIntVal(4),
	})
	if err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0); err == nil {
		t.Fatalf("expected validation error when accelerator_topology is set with MIG and dynamic max > 0, got nil")
	}

	// Should NOT fire when accelerator_topology is not set
	bp2 := baseBP
	bp2.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
		"provisioning_engine":    cty.StringVal("MIG"),
		"node_count_dynamic_max": cty.NumberIntVal(4),
	})
	if err := validator.Validate(bp2, bp2.Groups[0].Modules[0], rule, bp2.Groups[0], 0); err != nil {
		t.Fatalf("expected no validation error when accelerator_topology is not set, got: %v", err)
	}
}

func TestConditionalRegexValidator_MIGUnsupportedFields(t *testing.T) {
	testSource := "test/mig-unsupported-fields"
	info := modulereader.ModuleInfo{
		Inputs: []modulereader.VarInfo{
			{Name: "provisioning_engine", Default: "AUTO"},
			{Name: "dws_flex", Default: map[string]interface{}{"enabled": false}},
			{Name: "future_reservation", Default: ""},
			{Name: "instance_properties", Default: nil},
		},
	}
	modulereader.SetModuleInfo(testSource, "terraform", info)
	modulereader.SetModuleInfo(testSource, "", info)
	t.Cleanup(func() {
		modulereader.SetModuleInfo(testSource, "terraform", modulereader.ModuleInfo{})
		modulereader.SetModuleInfo(testSource, "", modulereader.ModuleInfo{})
	})

	validator := ConditionalRegexValidator{}
	for _, tc := range []struct {
		field string
		val   cty.Value
		empty cty.Value
	}{
		{"future_reservation", cty.StringVal("fr-1"), cty.StringVal("")},
		{"instance_properties", cty.ObjectVal(map[string]cty.Value{"scheduling": cty.StringVal("x")}), cty.EmptyObjectVal},
	} {
		rule := modulereader.ValidationRule{
			Validator:    "conditional_regex",
			ErrorMessage: tc.field + " is not supported with provisioning_engine = 'MIG'.",
			Inputs: map[string]interface{}{
				"triggers": map[string]interface{}{
					tc.field:           nil,
					"dws_flex.enabled": false,
				},
				"dependent":      "provisioning_engine",
				"pattern":        "^MIG$",
				"match_expected": false,
			},
		}

		mkBP := func(settings map[string]cty.Value) config.Blueprint {
			return config.Blueprint{
				BlueprintName: "test-bp",
				Groups: []config.Group{{
					Name: "primary",
					Modules: []config.Module{{
						ID:       "test-ns",
						Source:   testSource,
						Settings: config.NewDict(settings),
					}},
				}},
			}
		}

		// Explicit MIG with unsupported field -> must fail
		bpFail := mkBP(map[string]cty.Value{
			tc.field:              tc.val,
			"provisioning_engine": cty.StringVal("MIG"),
		})
		if err := validator.Validate(bpFail, bpFail.Groups[0].Modules[0], rule, bpFail.Groups[0], 0); err == nil {
			t.Fatalf("%s: expected validation error with provisioning_engine=MIG, got nil", tc.field)
		}

		// AUTO (omitted) or BULK_INSERT with unsupported field -> must pass (falls back to BULK_INSERT)
		for _, eng := range []string{"", "AUTO", "BULK_INSERT"} {
			settings := map[string]cty.Value{tc.field: tc.val}
			if eng != "" {
				settings["provisioning_engine"] = cty.StringVal(eng)
			}
			bpOK := mkBP(settings)
			if err := validator.Validate(bpOK, bpOK.Groups[0].Modules[0], rule, bpOK.Groups[0], 0); err != nil {
				t.Fatalf("%s (engine=%q): expected pass, got: %v", tc.field, eng, err)
			}
		}

		// Explicit MIG with empty/unset field -> must pass
		bpEmpty := mkBP(map[string]cty.Value{
			tc.field:              tc.empty,
			"provisioning_engine": cty.StringVal("MIG"),
		})
		if err := validator.Validate(bpEmpty, bpEmpty.Groups[0].Modules[0], rule, bpEmpty.Groups[0], 0); err != nil {
			t.Fatalf("%s (empty): expected pass with MIG, got: %v", tc.field, err)
		}
	}
}

func TestInstanceFlexibilityPolicy_AutoAndMigValidators(t *testing.T) {
	testSource := "test/flex-policy-auto"
	info := modulereader.ModuleInfo{
		Inputs: []modulereader.VarInfo{
			{Name: "provisioning_engine", Default: "AUTO"},
			{Name: "node_count_dynamic_max", Default: 10},
			{Name: "enable_placement", Default: true},
			{Name: "instance_flexibility_policy", Default: nil},
			{Name: "instance_properties", Default: nil},
		},
	}
	modulereader.SetModuleInfo(testSource, "terraform", info)
	modulereader.SetModuleInfo(testSource, "", info)
	t.Cleanup(func() {
		modulereader.SetModuleInfo(testSource, "terraform", modulereader.ModuleInfo{})
		modulereader.SetModuleInfo(testSource, "", modulereader.ModuleInfo{})
	})

	flexVal := cty.ObjectVal(map[string]cty.Value{
		"instance_selections": cty.TupleVal([]cty.Value{
			cty.ObjectVal(map[string]cty.Value{
				"rank":          cty.NumberIntVal(1),
				"machine_types": cty.TupleVal([]cty.Value{cty.StringVal("n2d-standard-4")}),
			}),
		}),
	})

	engineRule := modulereader.ValidationRule{
		Validator:    "conditional_regex",
		ErrorMessage: "instance_flexibility_policy is not supported with provisioning_engine = 'BULK_INSERT'. Use 'AUTO' (default) or 'MIG'.",
		Inputs: map[string]interface{}{
			"triggers":       map[string]interface{}{"instance_flexibility_policy": nil},
			"dependent":      "provisioning_engine",
			"pattern":        "^BULK_INSERT$",
			"match_expected": false,
		},
	}
	dynRule := modulereader.ValidationRule{
		Validator:    "conditional",
		ErrorMessage: "instance_flexibility_policy is only supported on static MIG NodeSets; 'node_count_dynamic_max' must be explicitly set to 0.",
		Inputs: map[string]interface{}{
			"triggers":        map[string]interface{}{"instance_flexibility_policy": nil},
			"dependent":       "node_count_dynamic_max",
			"dependent_value": 0,
		},
	}
	placementRule := modulereader.ValidationRule{
		Validator:    "conditional",
		ErrorMessage: "instance_flexibility_policy is only supported on static MIG NodeSets with 'enable_placement' set to false.",
		Inputs: map[string]interface{}{
			"triggers":        map[string]interface{}{"instance_flexibility_policy": nil},
			"dependent":       "enable_placement",
			"dependent_value": false,
		},
	}

	mkBP := func(settings map[string]cty.Value) config.Blueprint {
		return config.Blueprint{
			BlueprintName: "test-bp",
			Groups: []config.Group{{
				Name: "primary",
				Modules: []config.Module{{
					ID:       "test-ns",
					Source:   testSource,
					Settings: config.NewDict(settings),
				}},
			}},
		}
	}

	regexVal := ConditionalRegexValidator{}
	condVal := ConditionalValidator{}

	// AUTO (omitted), explicit AUTO, and explicit MIG with static + enable_placement=false -> pass
	for _, eng := range []string{"", "AUTO", "MIG"} {
		settings := map[string]cty.Value{
			"instance_flexibility_policy": flexVal,
			"node_count_dynamic_max":      cty.NumberIntVal(0),
			"enable_placement":            cty.False,
		}
		if eng != "" {
			settings["provisioning_engine"] = cty.StringVal(eng)
		}
		bp := mkBP(settings)
		if err := regexVal.Validate(bp, bp.Groups[0].Modules[0], engineRule, bp.Groups[0], 0); err != nil {
			t.Fatalf("engine=%q: expected engineRule pass, got %v", eng, err)
		}
		if err := condVal.Validate(bp, bp.Groups[0].Modules[0], dynRule, bp.Groups[0], 0); err != nil {
			t.Fatalf("engine=%q: expected dynRule pass, got %v", eng, err)
		}
		if err := condVal.Validate(bp, bp.Groups[0].Modules[0], placementRule, bp.Groups[0], 0); err != nil {
			t.Fatalf("engine=%q: expected placementRule pass, got %v", eng, err)
		}
	}

	// BULK_INSERT -> rejected
	bpBulk := mkBP(map[string]cty.Value{
		"instance_flexibility_policy": flexVal,
		"provisioning_engine":         cty.StringVal("BULK_INSERT"),
		"node_count_dynamic_max":      cty.NumberIntVal(0),
		"enable_placement":            cty.False,
	})
	if err := regexVal.Validate(bpBulk, bpBulk.Groups[0].Modules[0], engineRule, bpBulk.Groups[0], 0); err == nil {
		t.Fatalf("expected error for instance_flexibility_policy with BULK_INSERT, got nil")
	}

	// Dynamic max > 0 -> rejected
	bpDyn := mkBP(map[string]cty.Value{
		"instance_flexibility_policy": flexVal,
		"node_count_dynamic_max":      cty.NumberIntVal(2),
		"enable_placement":            cty.False,
	})
	if err := condVal.Validate(bpDyn, bpDyn.Groups[0].Modules[0], dynRule, bpDyn.Groups[0], 0); err == nil {
		t.Fatalf("expected error for instance_flexibility_policy with node_count_dynamic_max=2, got nil")
	}

	// enable_placement=true -> rejected
	bpPlace := mkBP(map[string]cty.Value{
		"instance_flexibility_policy": flexVal,
		"node_count_dynamic_max":      cty.NumberIntVal(0),
		"enable_placement":            cty.True,
	})
	if err := condVal.Validate(bpPlace, bpPlace.Groups[0].Modules[0], placementRule, bpPlace.Groups[0], 0); err == nil {
		t.Fatalf("expected error for instance_flexibility_policy with enable_placement=true, got nil")
	}

	// Omitted node_count_dynamic_max (defaults to 10 in module inputs) -> rejected
	bpOmitDyn := mkBP(map[string]cty.Value{
		"instance_flexibility_policy": flexVal,
		"enable_placement":            cty.False,
	})
	if err := condVal.Validate(bpOmitDyn, bpOmitDyn.Groups[0].Modules[0], dynRule, bpOmitDyn.Groups[0], 0); err == nil {
		t.Fatalf("expected error for instance_flexibility_policy with omitted node_count_dynamic_max (default 10), got nil")
	}

	// Omitted enable_placement (defaults to true in module inputs) -> rejected
	bpOmitPlace := mkBP(map[string]cty.Value{
		"instance_flexibility_policy": flexVal,
		"node_count_dynamic_max":      cty.NumberIntVal(0),
	})
	if err := condVal.Validate(bpOmitPlace, bpOmitPlace.Groups[0].Modules[0], placementRule, bpOmitPlace.Groups[0], 0); err == nil {
		t.Fatalf("expected error for instance_flexibility_policy with omitted enable_placement (default true), got nil")
	}
}

func TestModuleMetadataRules_SlurmNodeset(t *testing.T) {
	const nodesetMod = "../../community/modules/compute/schedmd-slurm-gcp-v6-nodeset"
	info, err := modulereader.GetModuleInfo(nodesetMod, "terraform")
	if err != nil {
		t.Fatalf("failed to read module info for %s: %v", nodesetMod, err)
	}

	flexVal := cty.ObjectVal(map[string]cty.Value{
		"instance_selections": cty.TupleVal([]cty.Value{
			cty.ObjectVal(map[string]cty.Value{
				"rank":          cty.NumberIntVal(1),
				"machine_types": cty.TupleVal([]cty.Value{cty.StringVal("n2d-standard-4")}),
			}),
		}),
	})

	cases := []struct {
		name     string
		settings map[string]cty.Value
		wantErr  bool
	}{
		{
			name: "auto static with instance_flexibility_policy passes",
			settings: map[string]cty.Value{
				"machine_type":                cty.StringVal("n2-standard-4"),
				"node_count_static":           cty.NumberIntVal(2),
				"node_count_dynamic_max":      cty.NumberIntVal(0),
				"enable_placement":            cty.False,
				"instance_flexibility_policy": flexVal,
			},
			wantErr: false,
		},
		{
			name: "omitted node_count_dynamic_max with instance_flexibility_policy fails via module default",
			settings: map[string]cty.Value{
				"machine_type":                cty.StringVal("n2-standard-4"),
				"node_count_static":           cty.NumberIntVal(2),
				"enable_placement":            cty.False,
				"instance_flexibility_policy": flexVal,
			},
			wantErr: true,
		},
		{
			name: "omitted enable_placement with instance_flexibility_policy fails via module default",
			settings: map[string]cty.Value{
				"machine_type":                cty.StringVal("n2-standard-4"),
				"node_count_static":           cty.NumberIntVal(2),
				"node_count_dynamic_max":      cty.NumberIntVal(0),
				"instance_flexibility_policy": flexVal,
			},
			wantErr: true,
		},
		{
			name: "explicit MIG with omitted node_count_dynamic_max fails via module default",
			settings: map[string]cty.Value{
				"machine_type":        cty.StringVal("n2-standard-4"),
				"provisioning_engine": cty.StringVal("MIG"),
				"node_count_static":   cty.NumberIntVal(2),
				"enable_placement":    cty.False,
			},
			wantErr: true,
		},
		{
			name: "explicit MIG with instance_flexibility_policy passes",
			settings: map[string]cty.Value{
				"machine_type":                cty.StringVal("n2-standard-4"),
				"provisioning_engine":         cty.StringVal("MIG"),
				"node_count_static":           cty.NumberIntVal(2),
				"node_count_dynamic_max":      cty.NumberIntVal(0),
				"enable_placement":            cty.False,
				"instance_flexibility_policy": flexVal,
			},
			wantErr: false,
		},
		{
			name: "BULK_INSERT with instance_flexibility_policy fails",
			settings: map[string]cty.Value{
				"machine_type":                cty.StringVal("n2-standard-4"),
				"provisioning_engine":         cty.StringVal("BULK_INSERT"),
				"node_count_static":           cty.NumberIntVal(2),
				"node_count_dynamic_max":      cty.NumberIntVal(0),
				"enable_placement":            cty.False,
				"instance_flexibility_policy": flexVal,
			},
			wantErr: true,
		},
		{
			name: "dynamic AUTO with instance_flexibility_policy fails",
			settings: map[string]cty.Value{
				"machine_type":                cty.StringVal("n2-standard-4"),
				"node_count_static":           cty.NumberIntVal(2),
				"node_count_dynamic_max":      cty.NumberIntVal(4),
				"enable_placement":            cty.False,
				"instance_flexibility_policy": flexVal,
			},
			wantErr: true,
		},
		{
			name: "enable_placement=true AUTO with instance_flexibility_policy fails",
			settings: map[string]cty.Value{
				"machine_type":                cty.StringVal("n2-standard-4"),
				"node_count_static":           cty.NumberIntVal(2),
				"node_count_dynamic_max":      cty.NumberIntVal(0),
				"enable_placement":            cty.True,
				"instance_flexibility_policy": flexVal,
			},
			wantErr: true,
		},
		{
			name: "instance_properties with instance_flexibility_policy fails",
			settings: map[string]cty.Value{
				"machine_type":                cty.StringVal("n2-standard-4"),
				"node_count_static":           cty.NumberIntVal(2),
				"node_count_dynamic_max":      cty.NumberIntVal(0),
				"enable_placement":            cty.False,
				"instance_properties":         cty.ObjectVal(map[string]cty.Value{"scheduling": cty.StringVal("x")}),
				"instance_flexibility_policy": flexVal,
			},
			wantErr: true,
		},
		{
			name: "explicit MIG with maintenance_interval passes",
			settings: map[string]cty.Value{
				"machine_type":           cty.StringVal("n2-standard-4"),
				"provisioning_engine":    cty.StringVal("MIG"),
				"node_count_static":      cty.NumberIntVal(2),
				"node_count_dynamic_max": cty.NumberIntVal(0),
				"enable_placement":       cty.False,
				"maintenance_interval":   cty.StringVal("PERIODIC"),
			},
			wantErr: false,
		},
		{
			name: "explicit MIG with future_reservation fails",
			settings: map[string]cty.Value{
				"machine_type":           cty.StringVal("n2-standard-4"),
				"provisioning_engine":    cty.StringVal("MIG"),
				"node_count_static":      cty.NumberIntVal(2),
				"node_count_dynamic_max": cty.NumberIntVal(0),
				"enable_placement":       cty.False,
				"future_reservation":     cty.StringVal("fr-1"),
			},
			wantErr: true,
		},
		{
			name: "explicit MIG with instance_properties fails",
			settings: map[string]cty.Value{
				"machine_type":           cty.StringVal("n2-standard-4"),
				"provisioning_engine":    cty.StringVal("MIG"),
				"node_count_static":      cty.NumberIntVal(2),
				"node_count_dynamic_max": cty.NumberIntVal(0),
				"enable_placement":       cty.False,
				"instance_properties":    cty.ObjectVal(map[string]cty.Value{"scheduling": cty.StringVal("x")}),
			},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bp := createBaseTestBlueprint()
			bp.Groups[0].Modules[0].Source = nodesetMod
			bp.Groups[0].Modules[0].Kind = config.TerraformKind
			bp.Groups[0].Modules[0].Settings = config.NewDict(tc.settings)
			if err := runModuleRules(bp, info.Metadata.Ghpc.Validators); (err != nil) != tc.wantErr {
				t.Fatalf("runModuleRules() error = %v, wantErr = %v", err, tc.wantErr)
			}
		})
	}
}

func TestConditionalValidator_Dependents(t *testing.T) {
	baseBP := config.Blueprint{
		BlueprintName: "test-bp",
		Groups: []config.Group{
			{
				Name: "primary",
				Modules: []config.Module{
					{ID: "test-module", Source: "test/module", Settings: config.NewDict(map[string]cty.Value{})},
				},
			},
		},
	}
	validator := ConditionalValidator{}

	t.Run("fails_when_trigger_is_true_and_dependent_is_missing", func(t *testing.T) {
		bp := baseBP
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"trigger_var": cty.BoolVal(true),
		})
		rule := modulereader.ValidationRule{
			Validator:    "conditional",
			ErrorMessage: "DEP_REQUIRED",
			Inputs: map[string]interface{}{
				"trigger":   "trigger_var",
				"dependent": "dep_var",
			},
		}
		err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0)
		if err == nil || !strings.Contains(err.Error(), "DEP_REQUIRED") {
			t.Fatalf("expected custom error message, got: %v", err)
		}
	})

	t.Run("trigger_value_match_triggers_dependent_check", func(t *testing.T) {
		bp := baseBP
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"machine": cty.StringVal("a3-megagpu"),
		})
		rule := modulereader.ValidationRule{
			Validator: "conditional",
			Inputs: map[string]interface{}{
				"trigger":       "machine",
				"trigger_value": "a3-megagpu",
				"dependent":     "gpu_count",
			},
		}
		if err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0); err == nil {
			t.Fatal("expected error: trigger matched, so dependent is required")
		}
	})

	t.Run("dependent_value_mismatch_shows_formatted_error", func(t *testing.T) {
		bp := baseBP
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"trigger": cty.True,
			"dep":     cty.NumberIntVal(10),
		})
		rule := modulereader.ValidationRule{
			Validator: "conditional",
			Inputs: map[string]interface{}{
				"trigger":         "trigger",
				"dependent":       "dep",
				"dependent_value": 20,
			},
		}
		err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0)
		if err == nil {
			t.Fatal("expected error for value mismatch")
		}
		if !strings.Contains(err.Error(), "expected: '20', got: '10'") {
			t.Fatalf("error message format incorrect: %v", err)
		}
	})

	t.Run("fails_when_dependent_value_is_null_and_actual_is_negative", func(t *testing.T) {
		bp := baseBP
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"enable_flex_start": cty.True,
			"static_node_count": cty.NumberIntVal(-1),
		})
		rule := modulereader.ValidationRule{
			Validator:    "conditional",
			ErrorMessage: "enable_flex_start does not work with static_node_count. static_node_count should be set to null.",
			Inputs: map[string]interface{}{
				"trigger":         "enable_flex_start",
				"trigger_value":   true,
				"dependent":       "static_node_count",
				"dependent_value": nil,
			},
		}
		err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0)
		if err == nil || !strings.Contains(err.Error(), "static_node_count should be set to null") {
			t.Fatalf("expected error for negative static_node_count against null dependent_value, got: %v", err)
		}
	})

	t.Run("fails_when_dependent_value_is_zero_and_actual_is_negative", func(t *testing.T) {
		bp := baseBP
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"enable_queued_provisioning":  cty.True,
			"autoscaling_total_min_nodes": cty.NumberIntVal(-5),
		})
		rule := modulereader.ValidationRule{
			Validator:    "conditional",
			ErrorMessage: "autoscaling_total_min_nodes should be 0 when enable_queued_provisioning is true.",
			Inputs: map[string]interface{}{
				"trigger":         "enable_queued_provisioning",
				"trigger_value":   true,
				"dependent":       "autoscaling_total_min_nodes",
				"dependent_value": 0,
			},
		}
		err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0)
		if err == nil || !strings.Contains(err.Error(), "autoscaling_total_min_nodes should be 0") {
			t.Fatalf("expected error for negative autoscaling_total_min_nodes against 0 dependent_value, got: %v", err)
		}
	})
}
func TestRequiredValidator(t *testing.T) {
	baseBP := config.Blueprint{
		BlueprintName: "test-bp",
		Groups: []config.Group{
			{
				Name: "primary",
				Modules: []config.Module{
					{
						ID:     "test-module",
						Source: "test/module",
						Settings: config.NewDict(map[string]cty.Value{
							"required_var": cty.StringVal("present"),
							"unset_var":    cty.NullVal(cty.String),
						}),
					},
				},
			},
		},
	}
	validator := RequiredValidator{}

	t.Run("passes_when_required_vars_are_present", func(t *testing.T) {
		rule := modulereader.ValidationRule{
			Validator: "required",
			Inputs: map[string]interface{}{
				"vars": []interface{}{"required_var"},
			},
		}

		if err := validator.Validate(baseBP, baseBP.Groups[0].Modules[0], rule, baseBP.Groups[0], 0); err != nil {
			t.Fatalf("unexpected validation error: %v", err)
		}
	})

	t.Run("fails_when_required_vars_are_missing", func(t *testing.T) {
		rule := modulereader.ValidationRule{
			Validator: "required",
			Inputs: map[string]interface{}{
				"vars": []interface{}{"unset_var"},
			},
		}

		err := validator.Validate(baseBP, baseBP.Groups[0].Modules[0], rule, baseBP.Groups[0], 0)
		if err == nil {
			t.Fatalf("expected validation error for missing variable, got nil")
		}
		if !strings.Contains(err.Error(), "missing required settings") {
			t.Fatalf("expected error message to contain 'missing required settings', got: %q", err.Error())
		}
	})

	t.Run("passes_when_deprecated_vars_are_absent", func(t *testing.T) {
		rule := modulereader.ValidationRule{
			Validator: "required",
			Inputs: map[string]interface{}{
				"vars":       []interface{}{"unset_var"},
				"deprecated": true,
			},
		}

		if err := validator.Validate(baseBP, baseBP.Groups[0].Modules[0], rule, baseBP.Groups[0], 0); err != nil {
			t.Fatalf("unexpected validation error: %v", err)
		}
	})

	t.Run("fails_when_deprecated_vars_are_present", func(t *testing.T) {
		rule := modulereader.ValidationRule{
			Validator: "required",
			Inputs: map[string]interface{}{
				"vars":       []interface{}{"required_var"},
				"deprecated": true,
			},
		}

		err := validator.Validate(baseBP, baseBP.Groups[0].Modules[0], rule, baseBP.Groups[0], 0)
		if err == nil {
			t.Fatalf("expected validation error for deprecated variable, got nil")
		}
		if !strings.Contains(err.Error(), "unwanted settings") {
			t.Fatalf("expected error message to contain 'unwanted settings', got: %q", err.Error())
		}
	})

	t.Run("checks_custom_error_message", func(t *testing.T) {
		rule := modulereader.ValidationRule{
			Validator:    "required",
			ErrorMessage: "Custom Error",
			Inputs: map[string]interface{}{
				"vars": []interface{}{"unset_var"},
			},
		}

		err := validator.Validate(baseBP, baseBP.Groups[0].Modules[0], rule, baseBP.Groups[0], 0)
		if err == nil {
			t.Fatalf("expected validation error, got nil")
		}
		if !strings.Contains(err.Error(), "Custom Error: missing required settings") {
			t.Fatalf("expected error message to contain 'Custom Error: missing required settings', got: %q", err.Error())
		}
	})

	t.Run("fails_when_deprecated_vars_have_zero_false_or_empty_values", func(t *testing.T) {
		for name, val := range map[string]cty.Value{
			"false":        cty.False,
			"zero":         cty.NumberIntVal(0),
			"negative":     cty.NumberIntVal(-1),
			"empty_string": cty.StringVal(""),
			"empty_list":   cty.EmptyTupleVal,
			"empty_object": cty.EmptyObjectVal,
		} {
			bp := createBaseTestBlueprint()
			bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{"old_var": val})
			rule := modulereader.ValidationRule{
				Validator: "required",
				Inputs:    map[string]interface{}{"vars": []interface{}{"old_var"}, "deprecated": true},
			}
			if err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0); err == nil {
				t.Errorf("%s: expected validation error for deprecated variable, got nil", name)
			}
		}
	})
}

func TestRequiredValidator_NumericValues(t *testing.T) {
	validator := RequiredValidator{}
	cases := []struct {
		name       string
		val        cty.Value
		deprecated bool
		wantErrSub string
	}{
		{"required passes with negative int", cty.NumberIntVal(-1), false, ""},
		{"required passes with small negative float", cty.NumberFloatVal(-1e-12), false, ""},
		{"required fails with zero", cty.NumberIntVal(0), false, "missing required settings"},
		{"deprecated fails with negative int", cty.NumberIntVal(-1), true, "unwanted settings"},
		{"deprecated fails with zero", cty.NumberIntVal(0), true, "unwanted settings"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bp := createBaseTestBlueprint()
			bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{"num_var": tc.val})
			rule := modulereader.ValidationRule{
				Validator: "required",
				Inputs:    map[string]interface{}{"vars": []interface{}{"num_var"}, "deprecated": tc.deprecated},
			}
			err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0)
			if tc.wantErrSub == "" && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.wantErrSub != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErrSub)) {
				t.Fatalf("expected error containing %q, got: %v", tc.wantErrSub, err)
			}
		})
	}
}

func TestMatchTrigger(t *testing.T) {
	cases := []struct {
		name     string
		actual   cty.Value
		expected cty.Value
		want     bool
	}{
		{"nil expected matches negative int", cty.NumberIntVal(-1), cty.NilVal, true},
		{"null expected matches negative int", cty.NumberIntVal(-1), cty.NullVal(cty.Number), true},
		{"nil expected matches small negative float", cty.NumberFloatVal(-1e-12), cty.NilVal, true},
		{"nil expected does not match zero", cty.NumberIntVal(0), cty.NilVal, false},
		{"null expected does not match zero", cty.NumberIntVal(0), cty.NullVal(cty.Number), false},
		{"nil actual does not match negative expected", cty.NilVal, cty.NumberIntVal(-1), false},
		{"null actual does not match negative expected", cty.NullVal(cty.Number), cty.NumberIntVal(-1), false},
		{"nil actual matches zero expected", cty.NilVal, cty.NumberIntVal(0), true},
		{"null actual matches zero expected", cty.NullVal(cty.Number), cty.NumberIntVal(0), true},
		{"equal negative ints match", cty.NumberIntVal(-1), cty.NumberIntVal(-1), true},
		{"negative int does not match zero expected", cty.NumberIntVal(-1), cty.NumberIntVal(0), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := matchTrigger(tc.actual, tc.expected); got != tc.want {
				t.Errorf("matchTrigger(%v, %v) = %v, want %v", tc.actual, tc.expected, got, tc.want)
			}
		})
	}
}

func TestIsVarSet(t *testing.T) {
	tests := []struct {
		name string
		val  []cty.Value
		want bool
	}{
		{"null", []cty.Value{cty.NilVal}, false},
		{"empty string", []cty.Value{cty.StringVal("")}, false},
		{"valid string", []cty.Value{cty.StringVal("ok")}, true},
		{"bool false", []cty.Value{cty.BoolVal(false)}, false},
		{"bool true", []cty.Value{cty.BoolVal(true)}, true},
		{"num 0", []cty.Value{cty.NumberIntVal(0)}, false},
		{"num float 0.0", []cty.Value{cty.NumberFloatVal(0.0)}, false},
		{"num float negative zero", []cty.Value{cty.NumberFloatVal(math.Copysign(0, -1))}, false},
		{"module-use marked zero", []cty.Value{config.AsProductOfModuleUse(cty.NumberIntVal(0), "mod")}, false},
		{"num positive", []cty.Value{cty.NumberIntVal(5)}, true},
		{"num negative int -1", []cty.Value{cty.NumberIntVal(-1)}, true},
		{"marked negative int -1", []cty.Value{cty.NumberIntVal(-1).Mark("m")}, true},
		{"module-use marked negative int -1", []cty.Value{config.AsProductOfModuleUse(cty.NumberIntVal(-1), "mod")}, true},
		{"num negative int -5", []cty.Value{cty.NumberIntVal(-5)}, true},
		{"num negative float", []cty.Value{cty.NumberFloatVal(-0.5)}, true},
		{"num small negative float", []cty.Value{cty.NumberFloatVal(-1e-12)}, true},
		{"num min int64", []cty.Value{cty.NumberIntVal(math.MinInt64)}, true},
		{"num large arbitrary-precision negative int", []cty.Value{cty.MustParseNumberVal("-99999999999999999999999999999999999999")}, true},
		{"empty list", []cty.Value{cty.ListValEmpty(cty.String)}, false},
		{"populated list", []cty.Value{cty.ListVal([]cty.Value{cty.StringVal("a")})}, true},
		{"list of negative number via evaluateAndFlatten", evaluateAndFlatten(cty.ListVal([]cty.Value{cty.NumberIntVal(-1)})), true},
		{"list of zero via evaluateAndFlatten", evaluateAndFlatten(cty.ListVal([]cty.Value{cty.NumberIntVal(0)})), false},
		{"tuple of negative number via evaluateAndFlatten", evaluateAndFlatten(cty.TupleVal([]cty.Value{cty.NumberIntVal(-1)})), true},
		{"map with negative number via evaluateAndFlatten", evaluateAndFlatten(cty.MapVal(map[string]cty.Value{"k": cty.NumberIntVal(-1)})), true},
		{"empty object", []cty.Value{cty.EmptyObjectVal}, false},
		{"all-null object", []cty.Value{cty.ObjectVal(map[string]cty.Value{"type": cty.NullVal(cty.String), "name": cty.NullVal(cty.String)})}, false},
		{"object with negative number attribute", []cty.Value{cty.ObjectVal(map[string]cty.Value{"suspend_time": cty.NumberIntVal(-1), "name": cty.NullVal(cty.String)})}, true},
		{"nested object with negative number via evaluateAndFlatten", evaluateAndFlatten(cty.ObjectVal(map[string]cty.Value{"outer": cty.ObjectVal(map[string]cty.Value{"inner": cty.NumberIntVal(-1)})})), true},
		{"nested object with zero via evaluateAndFlatten", evaluateAndFlatten(cty.ObjectVal(map[string]cty.Value{"outer": cty.ObjectVal(map[string]cty.Value{"inner": cty.NumberIntVal(0)})})), false},
		{"all-null object via evaluateAndFlatten", evaluateAndFlatten(cty.ObjectVal(map[string]cty.Value{"server_ip": cty.NullVal(cty.String), "port": cty.NullVal(cty.Number)})), false},
		{"object with ModuleRef attribute via evaluateAndFlatten", evaluateAndFlatten(cty.ObjectVal(map[string]cty.Value{"server_ip": config.ModuleRef("slurm_db", "server_ip").AsValue(), "port": cty.NullVal(cty.Number)})), true},
		{"nested object with all-null attribute via evaluateAndFlatten", evaluateAndFlatten(cty.ObjectVal(map[string]cty.Value{"outer": cty.ObjectVal(map[string]cty.Value{"inner": cty.NullVal(cty.String)})})), false},
		{"nested object with ModuleRef attribute via evaluateAndFlatten", evaluateAndFlatten(cty.ObjectVal(map[string]cty.Value{"outer": cty.ObjectVal(map[string]cty.Value{"inner": config.ModuleRef("slurm_db", "server_ip").AsValue()})})), true},
		{"populated object", []cty.Value{cty.ObjectVal(map[string]cty.Value{"a": cty.True})}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isVarSet(tt.val); got != tt.want {
				t.Errorf("isVarSet() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestConvertToCty(t *testing.T) {
	val := convertToCty(nil)
	if !val.IsNull() {
		t.Error("convertToCty(nil) should return NilVal")
	}

	val = convertToCty("test")
	if val.AsString() != "test" {
		t.Error("convertToCty(string) failed")
	}

	// Test Slice
	sliceInput := []interface{}{"a", 1}
	val = convertToCty(sliceInput)
	if !val.Type().IsTupleType() || val.LengthInt() != 2 {
		t.Errorf("convertToCty(slice) failed, got %s", val.GoString())
	}

	// Test Map
	mapInput := map[string]interface{}{"key": true}
	val = convertToCty(mapInput)
	if !val.Type().IsObjectType() || !val.GetAttr("key").True() {
		t.Error("convertToCty(map) failed")
	}
}

func TestValuesMatch(t *testing.T) {
	tests := []struct {
		name     string
		original []cty.Value
		expected []cty.Value
		want     bool
	}{
		{"null equals false", []cty.Value{cty.NilVal}, []cty.Value{cty.BoolVal(false)}, true},
		{"positive numbers match", []cty.Value{cty.NumberIntVal(10)}, []cty.Value{cty.NumberIntVal(10)}, true},
		{"negative int does not match zero", []cty.Value{cty.NumberIntVal(-5)}, []cty.Value{cty.NumberIntVal(0)}, false},
		{"negative int does not match NilVal", []cty.Value{cty.NumberIntVal(-1)}, []cty.Value{cty.NilVal}, false},
		{"equal negative ints match", []cty.Value{cty.NumberIntVal(-1)}, []cty.Value{cty.NumberIntVal(-1)}, true},
		{"equal negative floats match", []cty.Value{cty.NumberFloatVal(-0.5)}, []cty.Value{cty.NumberFloatVal(-0.5)}, true},
		{"negative float does not match positive float", []cty.Value{cty.NumberFloatVal(-0.5)}, []cty.Value{cty.NumberFloatVal(0.5)}, false},
		{"zero int matches zero float", []cty.Value{cty.NumberIntVal(0)}, []cty.Value{cty.NumberFloatVal(0.0)}, true},
		{
			"identical lists match",
			[]cty.Value{cty.TupleVal([]cty.Value{cty.StringVal("a")})},
			[]cty.Value{cty.TupleVal([]cty.Value{cty.StringVal("a")})},
			true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ValuesMatch(tc.original, tc.expected); got != tc.want {
				t.Errorf("ValuesMatch(%v, %v) = %v, want %v", tc.original, tc.expected, got, tc.want)
			}
		})
	}
}

func TestConditionalRegexValidator(t *testing.T) {
	mockInfo := modulereader.ModuleInfo{
		Inputs: []modulereader.VarInfo{
			{
				Name:    "enable_placement",
				Type:    cty.Bool,
				Default: true,
			},
		},
	}
	modulereader.SetModuleInfo("test/module", "terraform", mockInfo)

	baseBP := config.Blueprint{
		BlueprintName: "test-bp",
		Groups: []config.Group{
			{
				Name: "primary",
				Modules: []config.Module{
					{
						ID:     "test-module",
						Source: "test/module",
						Kind:   config.TerraformKind,
						Settings: config.NewDict(map[string]cty.Value{
							"machine_type": cty.StringVal("h4d-standard-192"),
							"dws_flex": cty.ObjectVal(map[string]cty.Value{
								"enabled": cty.True,
							}),
							"enable_placement": cty.True,
						}),
					},
				},
			},
		},
	}

	validator := ConditionalRegexValidator{}
	rule := modulereader.ValidationRule{
		Validator: "conditional_regex",
		Inputs: map[string]interface{}{
			"triggers": map[string]interface{}{
				"dws_flex.enabled": true,
				"enable_placement": true,
			},
			"dependent": "machine_type",
			"pattern":   "^(a3-ultragpu-|a4-|h4d-)",
		},
	}

	// 1. Passes on supported machine type
	t.Run("passes_on_supported_machine", func(t *testing.T) {
		bp := baseBP
		err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0)
		if err != nil {
			t.Fatalf("unexpected validation error: %v", err)
		}
	})

	// 2. Fails on unsupported machine type (e.g. g4-standard-48)
	t.Run("fails_on_unsupported_machine", func(t *testing.T) {
		bp := baseBP
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"machine_type": cty.StringVal("g4-standard-48"),
			"dws_flex": cty.ObjectVal(map[string]cty.Value{
				"enabled": cty.True,
			}),
			"enable_placement": cty.True,
		})
		err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0)
		if err == nil {
			t.Fatalf("expected error on unsupported machine, got nil")
		}
		if !strings.Contains(err.Error(), "must match pattern") {
			t.Fatalf("unexpected error message: %q", err.Error())
		}
	})

	// 3. Passes on unsupported machine type if dws_flex is disabled
	t.Run("passes_on_unsupported_machine_if_dws_flex_disabled", func(t *testing.T) {
		bp := baseBP
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"machine_type": cty.StringVal("g4-standard-48"),
			"dws_flex": cty.ObjectVal(map[string]cty.Value{
				"enabled": cty.False,
			}),
			"enable_placement": cty.True,
		})
		err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	// 4. Passes on unsupported machine type if placement is disabled
	t.Run("passes_on_unsupported_machine_if_placement_disabled", func(t *testing.T) {
		bp := baseBP
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"machine_type": cty.StringVal("g4-standard-48"),
			"dws_flex": cty.ObjectVal(map[string]cty.Value{
				"enabled": cty.True,
			}),
			"enable_placement": cty.False,
		})
		err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	// 5. Passes when dependent variable is unknown
	t.Run("passes_when_dependent_is_unknown", func(t *testing.T) {
		bp := baseBP
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"machine_type": cty.UnknownVal(cty.String),
			"dws_flex": cty.ObjectVal(map[string]cty.Value{
				"enabled": cty.True,
			}),
			"enable_placement": cty.True,
		})
		err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0)
		if err != nil {
			t.Fatalf("unexpected error when dependent is unknown: %v", err)
		}
	})

	// 6. Passes when dependent variable is null
	t.Run("passes_when_dependent_is_null", func(t *testing.T) {
		bp := baseBP
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"machine_type": cty.NullVal(cty.String),
			"dws_flex": cty.ObjectVal(map[string]cty.Value{
				"enabled": cty.True,
			}),
			"enable_placement": cty.True,
		})
		err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0)
		if err != nil {
			t.Fatalf("unexpected error when dependent is null: %v", err)
		}
	})

	// 7. Passes when trigger is unknown
	t.Run("passes_when_trigger_is_unknown", func(t *testing.T) {
		bp := baseBP
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"machine_type": cty.StringVal("g4-standard-48"),
			"dws_flex": cty.ObjectVal(map[string]cty.Value{
				"enabled": cty.UnknownVal(cty.Bool),
			}),
			"enable_placement": cty.True,
		})
		err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0)
		if err != nil {
			t.Fatalf("unexpected error when trigger is unknown: %v", err)
		}
	})

	// 8. Fails when required is true and dependent is empty/missing
	t.Run("fails_when_required_and_dependent_is_empty", func(t *testing.T) {
		bp := baseBP
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"dws_flex": cty.ObjectVal(map[string]cty.Value{
				"enabled": cty.True,
			}),
			"enable_placement": cty.True,
		})
		reqRule := modulereader.ValidationRule{
			Validator: "conditional_regex",
			Inputs: map[string]interface{}{
				"triggers": map[string]interface{}{
					"dws_flex.enabled": true,
					"enable_placement": true,
				},
				"dependent": "machine_type",
				"pattern":   "^(a3-ultragpu-|a4-|h4d-)",
				"required":  true,
			},
		}
		err := validator.Validate(bp, bp.Groups[0].Modules[0], reqRule, bp.Groups[0], 0)
		if err == nil {
			t.Fatalf("expected error when required is true and dependent is missing, got nil")
		}
	})

	// 9. Passes when required is true and dependent is unknown (dynamic reference)
	t.Run("passes_when_required_and_dependent_is_unknown", func(t *testing.T) {
		bp := baseBP
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"dws_flex": cty.ObjectVal(map[string]cty.Value{
				"enabled": cty.True,
			}),
			"enable_placement": cty.True,
			"machine_type":     cty.UnknownVal(cty.String),
		})
		reqRule := modulereader.ValidationRule{
			Validator: "conditional_regex",
			Inputs: map[string]interface{}{
				"triggers": map[string]interface{}{
					"dws_flex.enabled": true,
					"enable_placement": true,
				},
				"dependent": "machine_type",
				"pattern":   "^(a3-ultragpu-|a4-|h4d-)",
				"required":  true,
			},
		}
		err := validator.Validate(bp, bp.Groups[0].Modules[0], reqRule, bp.Groups[0], 0)
		if err != nil {
			t.Fatalf("expected validation to pass/defer when required is true and dependent is unknown, got: %v", err)
		}
	})
}

func TestConditionalRegexValidator_ReservationAffinity(t *testing.T) {
	baseBP := config.Blueprint{
		BlueprintName: "test-bp",
		Groups: []config.Group{
			{
				Name: "primary",
				Modules: []config.Module{
					{
						ID:       "test-module",
						Source:   "test/module",
						Kind:     config.TerraformKind,
						Settings: config.NewDict(map[string]cty.Value{}),
					},
				},
			},
		},
	}

	validator := ConditionalRegexValidator{}
	rule := modulereader.ValidationRule{
		Validator:    "conditional_regex",
		ErrorMessage: "Spot consumption option only works with reservation_affinity consume_reservation_type NO_RESERVATION.",
		Inputs: map[string]interface{}{
			"trigger":       "spot",
			"trigger_value": true,
			"dependent":     "reservation_affinity.consume_reservation_type",
			"pattern":       "^NO_RESERVATION$",
		},
	}

	t.Run("fails_when_spot_true_and_reservation_specific", func(t *testing.T) {
		bp := baseBP
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"spot": cty.True,
			"reservation_affinity": cty.ObjectVal(map[string]cty.Value{
				"consume_reservation_type": cty.StringVal("SPECIFIC_RESERVATION"),
			}),
		})
		err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0)
		if err == nil {
			t.Fatalf("expected error when spot is true and reservation is SPECIFIC_RESERVATION, got nil")
		}
		if !strings.Contains(err.Error(), "Spot consumption option only works with reservation_affinity consume_reservation_type NO_RESERVATION.") {
			t.Fatalf("unexpected error message: %q", err.Error())
		}
	})

	t.Run("passes_when_spot_true_and_reservation_none", func(t *testing.T) {
		bp := baseBP
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"spot": cty.True,
			"reservation_affinity": cty.ObjectVal(map[string]cty.Value{
				"consume_reservation_type": cty.StringVal("NO_RESERVATION"),
			}),
		})
		if err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0); err != nil {
			t.Fatalf("unexpected validation error: %v", err)
		}
	})

	t.Run("passes_when_spot_true_and_reservation_omitted", func(t *testing.T) {
		bp := baseBP
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"spot": cty.True,
		})
		if err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0); err != nil {
			t.Fatalf("unexpected validation error: %v", err)
		}
	})

	t.Run("passes_when_spot_false_and_reservation_specific", func(t *testing.T) {
		bp := baseBP
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"spot": cty.False,
			"reservation_affinity": cty.ObjectVal(map[string]cty.Value{
				"consume_reservation_type": cty.StringVal("SPECIFIC_RESERVATION"),
			}),
		})
		if err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0); err != nil {
			t.Fatalf("unexpected validation error: %v", err)
		}
	})
}

func createBaseTestBlueprint() config.Blueprint {
	return config.Blueprint{
		BlueprintName: "test-bp",
		Groups: []config.Group{
			{
				Name: "primary",
				Modules: []config.Module{
					{
						ID:     "test-module",
						Source: "test/module",
					},
				},
			},
		},
	}
}

func TestCIDRValidator(t *testing.T) {
	validator := &CIDRValidator{}

	rule := modulereader.ValidationRule{
		Validator: "cidr",
		Inputs: map[string]interface{}{
			"vars":       []interface{}{"master_authorized_networks"},
			"object_key": "cidr_block",
		},
	}

	t.Run("fails_on_placeholder_cidr", func(t *testing.T) {
		bp := createBaseTestBlueprint()
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"master_authorized_networks": cty.TupleVal([]cty.Value{
				cty.ObjectVal(map[string]cty.Value{
					"display_name": cty.StringVal("test"),
					"cidr_block":   cty.StringVal("<your-ip-address>/32"),
				}),
			}),
		})
		err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0)
		if err == nil {
			t.Fatal("expected error, got nil")
		}
	})

	t.Run("passes_on_valid_cidr", func(t *testing.T) {
		bp := createBaseTestBlueprint()
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"master_authorized_networks": cty.TupleVal([]cty.Value{
				cty.ObjectVal(map[string]cty.Value{
					"display_name": cty.StringVal("test"),
					"cidr_block":   cty.StringVal("1.2.3.4/32"),
				}),
			}),
		})
		err := validator.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("scalar_cidr_allows_null_when_configured", func(t *testing.T) {
		scalarRule := modulereader.ValidationRule{
			Validator:    "cidr",
			ErrorMessage: "master_ipv4_cidr_block must be null or a valid CIDR block (e.g. 1.2.3.0/28).",
			Inputs: map[string]interface{}{
				"vars":       []interface{}{"master_ipv4_cidr_block"},
				"allow_null": true,
			},
		}
		disallowNullRule := modulereader.ValidationRule{
			Validator:    "cidr",
			ErrorMessage: "master_ipv4_cidr_block must be a valid CIDR block (e.g. 1.2.3.0/28).",
			Inputs: map[string]interface{}{
				"vars": []interface{}{"master_ipv4_cidr_block"},
			},
		}

		bp := createBaseTestBlueprint()
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"master_ipv4_cidr_block": cty.NullVal(cty.String),
		})
		if err := validator.Validate(bp, bp.Groups[0].Modules[0], scalarRule, bp.Groups[0], 0); err != nil {
			t.Fatalf("expected null master_ipv4_cidr_block to pass when allow_null is true, got: %v", err)
		}
		if err := validator.Validate(bp, bp.Groups[0].Modules[0], disallowNullRule, bp.Groups[0], 0); err == nil {
			t.Fatal("expected null master_ipv4_cidr_block to fail when allow_null is not enabled, got nil")
		}

		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"master_ipv4_cidr_block": cty.StringVal("1.2.3.0/28"),
		})
		if err := validator.Validate(bp, bp.Groups[0].Modules[0], scalarRule, bp.Groups[0], 0); err != nil {
			t.Fatalf("expected valid CIDR master_ipv4_cidr_block to pass, got: %v", err)
		}

		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"master_ipv4_cidr_block": cty.StringVal("invalid-cidr"),
		})
		if err := validator.Validate(bp, bp.Groups[0].Modules[0], scalarRule, bp.Groups[0], 0); err == nil {
			t.Fatal("expected invalid CIDR master_ipv4_cidr_block to fail, got nil")
		}
	})

	t.Run("multi_cidr_split_comma_and_list", func(t *testing.T) {
		csvRule := modulereader.ValidationRule{
			Validator:    "cidr",
			ErrorMessage: "authorized_cidrs must contain valid CIDR blocks.",
			Inputs: map[string]interface{}{
				"vars":        []interface{}{"authorized_cidrs"},
				"split_comma": true,
			},
		}

		bp := createBaseTestBlueprint()
		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"authorized_cidrs": cty.StringVal("10.0.0.0/8, 192.168.1.0/24"),
		})
		if err := validator.Validate(bp, bp.Groups[0].Modules[0], csvRule, bp.Groups[0], 0); err != nil {
			t.Fatalf("expected valid comma-separated CIDRs to pass, got: %v", err)
		}

		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"authorized_cidrs": cty.TupleVal([]cty.Value{
				cty.StringVal("10.0.0.0/8"),
				cty.StringVal("192.168.1.0/24"),
			}),
		})
		if err := validator.Validate(bp, bp.Groups[0].Modules[0], csvRule, bp.Groups[0], 0); err != nil {
			t.Fatalf("expected valid list of CIDRs to pass, got: %v", err)
		}

		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"authorized_cidrs": cty.StringVal("10.0.0.0/8, bad-cidr"),
		})
		if err := validator.Validate(bp, bp.Groups[0].Modules[0], csvRule, bp.Groups[0], 0); err == nil {
			t.Fatal("expected invalid CIDR inside comma-separated string to fail, got nil")
		}

		bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
			"authorized_cidrs": cty.StringVal(" , "),
		})
		if err := validator.Validate(bp, bp.Groups[0].Modules[0], csvRule, bp.Groups[0], 0); err == nil {
			t.Fatal("expected blank comma-separated string to fail when allow_null is false, got nil")
		}
	})
}

func TestCIDRValidator_MultiCIDREdgeCases(t *testing.T) {
	validator := &CIDRValidator{}
	ruleWith := func(inputs map[string]interface{}) modulereader.ValidationRule {
		return modulereader.ValidationRule{
			Validator:    "cidr",
			ErrorMessage: "authorized_cidrs must contain valid CIDR blocks.",
			Inputs:       inputs,
		}
	}
	cases := []struct {
		name       string
		inputs     map[string]interface{}
		val        cty.Value
		wantErrSub string
	}{
		{
			name:       "split_comma_false_rejects_csv",
			inputs:     map[string]interface{}{"vars": []interface{}{"authorized_cidrs"}, "split_comma": false},
			val:        cty.StringVal("10.0.0.0/8, 192.168.1.0/24"),
			wantErrSub: "authorized_cidrs must contain valid CIDR blocks.",
		},
		{
			name:       "invalid_non_bool_split_comma",
			inputs:     map[string]interface{}{"vars": []interface{}{"authorized_cidrs"}, "split_comma": "yes"},
			val:        cty.StringVal("10.0.0.0/8"),
			wantErrSub: "split_comma",
		},
		{
			name:   "split_comma_allow_null_accepts_blank_csv",
			inputs: map[string]interface{}{"vars": []interface{}{"authorized_cidrs"}, "split_comma": true, "allow_null": true},
			val:    cty.StringVal(" , "),
		},
		{
			name:   "split_comma_allow_null_accepts_null",
			inputs: map[string]interface{}{"vars": []interface{}{"authorized_cidrs"}, "split_comma": true, "allow_null": true},
			val:    cty.NullVal(cty.String),
		},
		{
			name:       "split_comma_disallow_null_rejects_null",
			inputs:     map[string]interface{}{"vars": []interface{}{"authorized_cidrs"}, "split_comma": true},
			val:        cty.NullVal(cty.String),
			wantErrSub: "authorized_cidrs must contain valid CIDR blocks.",
		},
		{
			name:   "list_containing_csv_passes",
			inputs: map[string]interface{}{"vars": []interface{}{"authorized_cidrs"}, "split_comma": true},
			val:    cty.TupleVal([]cty.Value{cty.StringVal("10.0.0.0/8, 192.168.1.0/24")}),
		},
		{
			name:   "empty_tuple_passes",
			inputs: map[string]interface{}{"vars": []interface{}{"authorized_cidrs"}, "split_comma": true},
			val:    cty.EmptyTupleVal,
		},
		{
			name:   "empty_string_list_passes",
			inputs: map[string]interface{}{"vars": []interface{}{"authorized_cidrs"}, "split_comma": true},
			val:    cty.ListValEmpty(cty.String),
		},
		{
			name:       "list_with_empty_string_fails",
			inputs:     map[string]interface{}{"vars": []interface{}{"authorized_cidrs"}, "split_comma": true},
			val:        cty.TupleVal([]cty.Value{cty.StringVal("10.0.0.0/8"), cty.StringVal("")}),
			wantErrSub: "authorized_cidrs must contain valid CIDR blocks.",
		},
		{
			name:       "list_with_null_fails",
			inputs:     map[string]interface{}{"vars": []interface{}{"authorized_cidrs"}, "split_comma": true},
			val:        cty.TupleVal([]cty.Value{cty.NullVal(cty.String)}),
			wantErrSub: "authorized_cidrs must contain valid CIDR blocks.",
		},
		{
			name:       "rejects_boolean",
			inputs:     map[string]interface{}{"vars": []interface{}{"authorized_cidrs"}, "split_comma": true},
			val:        cty.BoolVal(false),
			wantErrSub: "must be a string",
		},
		{
			name:       "rejects_object_map",
			inputs:     map[string]interface{}{"vars": []interface{}{"authorized_cidrs"}, "split_comma": true},
			val:        cty.ObjectVal(map[string]cty.Value{"cidr_block": cty.StringVal("10.0.0.0/8")}),
			wantErrSub: "must be a string",
		},
		{
			name:       "rejects_unmasked_ipv4_cidr",
			inputs:     map[string]interface{}{"vars": []interface{}{"authorized_cidrs"}, "split_comma": true},
			val:        cty.StringVal("203.0.113.42/24"),
			wantErrSub: `use "203.0.113.0/24"`,
		},
		{
			name:       "rejects_noncanonical_ipv6_cidr",
			inputs:     map[string]interface{}{"vars": []interface{}{"authorized_cidrs"}, "split_comma": true},
			val:        cty.StringVal("2001:DB8:0:0::/32"),
			wantErrSub: `use "2001:db8::/32"`,
		},
		{
			name:       "rejects_leading_zero_prefix_cidr",
			inputs:     map[string]interface{}{"vars": []interface{}{"authorized_cidrs"}, "split_comma": true},
			val:        cty.StringVal("10.0.0.0/08"),
			wantErrSub: `use "10.0.0.0/8"`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bp := createBaseTestBlueprint()
			bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{"authorized_cidrs": tc.val})
			err := validator.Validate(bp, bp.Groups[0].Modules[0], ruleWith(tc.inputs), bp.Groups[0], 0)
			if tc.wantErrSub != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErrSub) {
					t.Fatalf("expected error containing %q, got: %v", tc.wantErrSub, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func runModuleRules(bp config.Blueprint, rules []modulereader.ValidationRule) error {
	mod, grp := bp.Groups[0].Modules[0], bp.Groups[0]
	for _, r := range rules {
		if v, ok := Registry[r.Validator]; ok {
			if err := v.Validate(bp, mod, r, grp, 0); err != nil {
				return err
			}
		}
	}
	return nil
}

func TestAllowedEnumValidator_NumericAndNestedExpressions(t *testing.T) {
	v := &AllowedEnumValidator{}
	numRule := modulereader.ValidationRule{
		Validator: "allowed_enum",
		Inputs:    map[string]interface{}{"vars": []interface{}{"per_unit_storage_throughput"}, "allowed": []interface{}{125, 250, 500, 1000}, "allow_null": true},
	}

	bp := createBaseTestBlueprint()
	bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{"per_unit_storage_throughput": config.AsProductOfModuleUse(cty.NumberIntVal(250), "mod")})
	if err := v.Validate(bp, bp.Groups[0].Modules[0], numRule, bp.Groups[0], 0); err != nil {
		t.Fatalf("expected valid numeric enum to pass, got: %v", err)
	}

	bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{"per_unit_storage_throughput": cty.NumberIntVal(300)})
	if err := v.Validate(bp, bp.Groups[0].Modules[0], numRule, bp.Groups[0], 0); err == nil {
		t.Fatal("expected invalid numeric enum 300 to fail, got nil")
	}

	nestedRule := modulereader.ValidationRule{
		Validator: "allowed_enum",
		Inputs:    map[string]interface{}{"vars": []interface{}{"placement_policy.type"}, "allowed": []interface{}{"COMPACT"}, "allow_null": true},
	}
	bp.Vars = config.NewDict(map[string]cty.Value{"placement_policy": cty.ObjectVal(map[string]cty.Value{"type": cty.StringVal("SPREAD")})})
	bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{"placement_policy": config.GlobalRef("placement_policy").AsValue()})
	if err := v.Validate(bp, bp.Groups[0].Modules[0], nestedRule, bp.Groups[0], 0); err == nil {
		t.Fatal("expected invalid nested placement_policy.type via expression to fail, got nil")
	}

	bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{})
	if err := v.Validate(bp, bp.Groups[0].Modules[0], nestedRule, bp.Groups[0], 0); err == nil {
		t.Fatal("expected invalid nested placement_policy.type in global vars to fail, got nil")
	}
}

func TestExclusiveValidator_MinSetAndModuleUse(t *testing.T) {
	v := &ExclusiveValidator{}
	rule := modulereader.ValidationRule{
		Validator: "exclusive",
		Inputs:    map[string]interface{}{"vars": []interface{}{"filestore_id", "lustre_id", "gcs_bucket_name"}, "min_set": 1},
	}

	bp := createBaseTestBlueprint()
	bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{})
	if err := v.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0); err == nil {
		t.Fatal("expected error when min_set is 1 and no vars are set, got nil")
	}

	useVal := config.AsProductOfModuleUse(config.ModuleRef("lustre", "lustre_id").AsValue(), "lustre")
	bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{"lustre_id": useVal})
	if err := v.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0); err != nil {
		t.Fatalf("expected module use reference to satisfy min_set=1, got: %v", err)
	}

	bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{"lustre_id": useVal, "gcs_bucket_name": cty.StringVal("my-bucket")})
	if err := v.Validate(bp, bp.Groups[0].Modules[0], rule, bp.Groups[0], 0); err == nil {
		t.Fatal("expected error when both lustre_id (via use) and gcs_bucket_name are set, got nil")
	}

	badRule := modulereader.ValidationRule{Validator: "exclusive", Inputs: map[string]interface{}{"vars": []interface{}{"a", "b"}, "min_set": "not-an-int"}}
	if err := v.Validate(bp, bp.Groups[0].Modules[0], badRule, bp.Groups[0], 0); err == nil {
		t.Fatal("expected error for non-integer min_set, got nil")
	}
}

func TestModuleMetadataRules_StorageAndNodePool(t *testing.T) {
	const (
		filestoreMod = "../../modules/file-system/filestore"
		lustreMod    = "../../modules/file-system/managed-lustre"
		pvMod        = "../../modules/file-system/gke-persistent-volume"
		nodePoolMod  = "../../modules/compute/gke-node-pool"
	)
	cases := []struct {
		name     string
		modPath  string
		settings map[string]cty.Value
		wantErr  bool
	}{
		{"filestore size_gb 100 valid", filestoreMod, map[string]cty.Value{"size_gb": cty.NumberIntVal(100)}, false},
		{"filestore size_gb 99 invalid", filestoreMod, map[string]cty.Value{"size_gb": cty.NumberIntVal(99)}, true},
		{"lustre valid", lustreMod, map[string]cty.Value{"per_unit_storage_throughput": cty.NumberIntVal(500), "import_gcs_bucket_uri": cty.StringVal("gs://my-valid-bucket/dir"), "network_id": cty.StringVal("projects/my-proj/global/networks/my-net")}, false},
		{"lustre empty gcs uri", lustreMod, map[string]cty.Value{"import_gcs_bucket_uri": cty.StringVal("")}, false},
		{"lustre null gcs uri", lustreMod, map[string]cty.Value{"import_gcs_bucket_uri": cty.NullVal(cty.String)}, false},
		{"lustre invalid throughput", lustreMod, map[string]cty.Value{"per_unit_storage_throughput": cty.NumberIntVal(300)}, true},
		{"lustre invalid gcs uri", lustreMod, map[string]cty.Value{"import_gcs_bucket_uri": cty.StringVal("https://storage.googleapis.com/bucket")}, true},
		{"lustre gcs uri missing scheme", lustreMod, map[string]cty.Value{"import_gcs_bucket_uri": cty.StringVal("my-bucket")}, true},
		{"lustre gcs uri whitespace", lustreMod, map[string]cty.Value{"import_gcs_bucket_uri": cty.StringVal(" ")}, true},
		{"lustre gcs uri single slash", lustreMod, map[string]cty.Value{"import_gcs_bucket_uri": cty.StringVal("gs:/foo")}, true},
		{"lustre gcs uri newline injection", lustreMod, map[string]cty.Value{"import_gcs_bucket_uri": cty.StringVal("gs://bucket\ninjected")}, true},
		{"lustre invalid network_id", lustreMod, map[string]cty.Value{"network_id": cty.StringVal("my-net")}, true},
		{"lustre dynamic tier with module ref throughput", lustreMod, map[string]cty.Value{"enable_dynamic_tier": cty.True, "per_unit_storage_throughput": config.AsProductOfModuleUse(config.ModuleRef("net", "throughput").AsValue(), "net")}, true},
		{"lustre module ref trigger", lustreMod, map[string]cty.Value{"enable_dynamic_tier": config.ModuleRef("net", "dynamic_tier").AsValue(), "per_unit_storage_throughput": cty.NumberIntVal(500)}, false},
		{"pv valid filestore", pvMod, map[string]cty.Value{"filestore_id": cty.StringVal("projects/p/locations/us-central1-a/instances/fs"), "gcsfuse_storage_class_name": cty.StringVal("gcsfusecsi-training")}, false},
		{"pv missing backing storage", pvMod, map[string]cty.Value{}, true},
		{"pv multiple backing storages", pvMod, map[string]cty.Value{"filestore_id": cty.StringVal("projects/p/locations/us-central1-a/instances/fs"), "gcs_bucket_name": cty.StringVal("my-bucket")}, true},
		{"pv invalid lustre_id", pvMod, map[string]cty.Value{"lustre_id": cty.StringVal("invalid-lustre-id")}, true},
		{"pv invalid gcsfuse class", pvMod, map[string]cty.Value{"gcs_bucket_name": cty.StringVal("my-bucket"), "gcsfuse_storage_class_name": cty.StringVal("invalid-class")}, true},
		{"node-pool valid", nodePoolMod, map[string]cty.Value{"threads_per_core": cty.NumberIntVal(2), "host_maintenance_interval": cty.StringVal("PERIODIC"), "placement_policy": cty.ObjectVal(map[string]cty.Value{"type": cty.StringVal("COMPACT")})}, false},
		{"node-pool reservation NO_RESERVATION", nodePoolMod, map[string]cty.Value{"reservation_affinity": cty.ObjectVal(map[string]cty.Value{"consume_reservation_type": cty.StringVal("NO_RESERVATION")})}, false},
		{"node-pool reservation ANY_RESERVATION", nodePoolMod, map[string]cty.Value{"reservation_affinity": cty.ObjectVal(map[string]cty.Value{"consume_reservation_type": cty.StringVal("ANY_RESERVATION")})}, false},
		{"node-pool reservation null object", nodePoolMod, map[string]cty.Value{"reservation_affinity": cty.NullVal(cty.DynamicPseudoType)}, false},
		{"node-pool reservation invalid type", nodePoolMod, map[string]cty.Value{"reservation_affinity": cty.ObjectVal(map[string]cty.Value{"consume_reservation_type": cty.StringVal("INVALID")})}, true},
		{"node-pool reservation lowercase type", nodePoolMod, map[string]cty.Value{"reservation_affinity": cty.ObjectVal(map[string]cty.Value{"consume_reservation_type": cty.StringVal("specific_reservation")})}, true},
		{"node-pool reservation null type", nodePoolMod, map[string]cty.Value{"reservation_affinity": cty.ObjectVal(map[string]cty.Value{"consume_reservation_type": cty.NullVal(cty.String)})}, true},
		{"node-pool invalid threads_per_core", nodePoolMod, map[string]cty.Value{"threads_per_core": cty.NumberIntVal(4)}, true},
		{"node-pool invalid host_maintenance_interval", nodePoolMod, map[string]cty.Value{"host_maintenance_interval": cty.StringVal("DAILY")}, true},
		{"node-pool deprecated compact_placement", nodePoolMod, map[string]cty.Value{"compact_placement": cty.True}, true},
		{"node-pool deprecated compact_placement false", nodePoolMod, map[string]cty.Value{"compact_placement": cty.False}, true},
		{"node-pool deprecated total_min_nodes zero", nodePoolMod, map[string]cty.Value{"total_min_nodes": cty.NumberIntVal(0)}, true},
		{"node-pool deprecated compact_placement null", nodePoolMod, map[string]cty.Value{"compact_placement": cty.NullVal(cty.Bool)}, false},
		{"node-pool exclusive autoscaling min", nodePoolMod, map[string]cty.Value{"autoscaling_total_min_nodes": cty.NumberIntVal(1), "autoscaling_min_node_count": cty.NumberIntVal(1)}, true},
		{"node-pool exclusive autoscaling min with negative value", nodePoolMod, map[string]cty.Value{"autoscaling_total_min_nodes": cty.NumberIntVal(-1), "autoscaling_min_node_count": cty.NumberIntVal(1)}, true},
		{"node-pool exclusive local ssd", nodePoolMod, map[string]cty.Value{"local_ssd_count_ephemeral_storage": cty.NumberIntVal(1), "local_ssd_count_nvme_block": cty.NumberIntVal(1)}, true},
		{"node-pool flex start valid", nodePoolMod, map[string]cty.Value{"enable_flex_start": cty.True, "auto_repair": cty.False}, false},
		{"node-pool flex start negative static_node_count", nodePoolMod, map[string]cty.Value{"enable_flex_start": cty.True, "auto_repair": cty.False, "static_node_count": cty.NumberIntVal(-1)}, true},
		{"node-pool queued provisioning valid", nodePoolMod, map[string]cty.Value{"enable_queued_provisioning": cty.True, "enable_flex_start": cty.True, "auto_repair": cty.False, "autoscaling_total_min_nodes": cty.NumberIntVal(0)}, false},
		{"node-pool queued provisioning negative autoscaling_total_min_nodes", nodePoolMod, map[string]cty.Value{"enable_queued_provisioning": cty.True, "enable_flex_start": cty.True, "auto_repair": cty.False, "autoscaling_total_min_nodes": cty.NumberIntVal(-5)}, true},
		{"node-pool anp null valid", nodePoolMod, map[string]cty.Value{"accelerator_network_profile": cty.NullVal(cty.String)}, false},
		{"node-pool anp auto with dranet valid", nodePoolMod, map[string]cty.Value{"enable_dranet": cty.True, "accelerator_network_profile": cty.StringVal("auto"), "machine_type": cty.StringVal("a4x-maxgpu-4g-metal")}, false},
		{"node-pool anp auto-share on a3-ultragpu-8g valid", nodePoolMod, map[string]cty.Value{"enable_dranet": cty.True, "accelerator_network_profile": cty.StringVal("auto-share"), "machine_type": cty.StringVal("a3-ultragpu-8g")}, false},
		{"node-pool anp auto-share on a3-ultragpu-8g-nolssd valid", nodePoolMod, map[string]cty.Value{"enable_dranet": cty.True, "accelerator_network_profile": cty.StringVal("auto-share"), "machine_type": cty.StringVal("a3-ultragpu-8g-nolssd")}, false},
		{"node-pool anp auto-share on a4-highgpu-8g valid", nodePoolMod, map[string]cty.Value{"enable_dranet": cty.True, "accelerator_network_profile": cty.StringVal("auto-share"), "machine_type": cty.StringVal("a4-highgpu-8g")}, false},
		{"node-pool anp auto-share on a4-highgpu-8g-lowmem valid", nodePoolMod, map[string]cty.Value{"enable_dranet": cty.True, "accelerator_network_profile": cty.StringVal("auto-share"), "machine_type": cty.StringVal("a4-highgpu-8g-lowmem")}, false},
		{"node-pool anp auto-share on a4x-highgpu-4g valid", nodePoolMod, map[string]cty.Value{"enable_dranet": cty.True, "accelerator_network_profile": cty.StringVal("auto-share"), "machine_type": cty.StringVal("a4x-highgpu-4g")}, false},
		{"node-pool anp auto-share on a4x-highgpu-4g-nolssd valid", nodePoolMod, map[string]cty.Value{"enable_dranet": cty.True, "accelerator_network_profile": cty.StringVal("auto-share"), "machine_type": cty.StringVal("a4x-highgpu-4g-nolssd")}, false},
		{"node-pool anp auto-share on ct6e-standard-1t valid", nodePoolMod, map[string]cty.Value{"enable_dranet": cty.True, "accelerator_network_profile": cty.StringVal("auto-share"), "machine_type": cty.StringVal("ct6e-standard-1t")}, false},
		{"node-pool anp auto-share on ct6e-standard-4t valid", nodePoolMod, map[string]cty.Value{"enable_dranet": cty.True, "accelerator_network_profile": cty.StringVal("auto-share"), "machine_type": cty.StringVal("ct6e-standard-4t")}, false},
		{"node-pool anp auto-share on ct6e-standard-8t valid", nodePoolMod, map[string]cty.Value{"enable_dranet": cty.True, "accelerator_network_profile": cty.StringVal("auto-share"), "machine_type": cty.StringVal("ct6e-standard-8t")}, false},
		{"node-pool anp auto-share on tpu7x-standard-4t valid", nodePoolMod, map[string]cty.Value{"enable_dranet": cty.True, "accelerator_network_profile": cty.StringVal("auto-share"), "machine_type": cty.StringVal("tpu7x-standard-4t")}, false},
		{"node-pool anp invalid enum", nodePoolMod, map[string]cty.Value{"enable_dranet": cty.True, "accelerator_network_profile": cty.StringVal("custom"), "machine_type": cty.StringVal("a4-highgpu-8g")}, true},
		{"node-pool anp auto-share without dranet invalid", nodePoolMod, map[string]cty.Value{"accelerator_network_profile": cty.StringVal("auto-share"), "machine_type": cty.StringVal("a4-highgpu-8g")}, true},
		{"node-pool anp auto with dranet false invalid", nodePoolMod, map[string]cty.Value{"enable_dranet": cty.False, "accelerator_network_profile": cty.StringVal("auto"), "machine_type": cty.StringVal("a4-highgpu-8g")}, true},
		{"node-pool anp auto-share on a4x-maxgpu-4g-metal invalid", nodePoolMod, map[string]cty.Value{"enable_dranet": cty.True, "accelerator_network_profile": cty.StringVal("auto-share"), "machine_type": cty.StringVal("a4x-maxgpu-4g-metal")}, true},
		{"node-pool anp auto-share on a5x-highgpu-4g-metal invalid", nodePoolMod, map[string]cty.Value{"enable_dranet": cty.True, "accelerator_network_profile": cty.StringVal("auto-share"), "machine_type": cty.StringVal("a5x-highgpu-4g-metal")}, true},
		{"node-pool anp auto-share on a3-highgpu-8g invalid", nodePoolMod, map[string]cty.Value{"enable_dranet": cty.True, "accelerator_network_profile": cty.StringVal("auto-share"), "machine_type": cty.StringVal("a3-highgpu-8g")}, true},
		{"node-pool anp auto-share on a3-megagpu-8g invalid", nodePoolMod, map[string]cty.Value{"enable_dranet": cty.True, "accelerator_network_profile": cty.StringVal("auto-share"), "machine_type": cty.StringVal("a3-megagpu-8g")}, true},
		{"node-pool anp auto-share on ct6e-standard-2t invalid", nodePoolMod, map[string]cty.Value{"enable_dranet": cty.True, "accelerator_network_profile": cty.StringVal("auto-share"), "machine_type": cty.StringVal("ct6e-standard-2t")}, true},
		{"node-pool anp auto-share on c2-standard-60 invalid", nodePoolMod, map[string]cty.Value{"enable_dranet": cty.True, "accelerator_network_profile": cty.StringVal("auto-share"), "machine_type": cty.StringVal("c2-standard-60")}, true},
		{"node-pool anp auto-share with empty machine_type invalid", nodePoolMod, map[string]cty.Value{"enable_dranet": cty.True, "accelerator_network_profile": cty.StringVal("auto-share"), "machine_type": cty.StringVal("")}, true},
		{"node-pool anp auto-share with null machine_type invalid", nodePoolMod, map[string]cty.Value{"enable_dranet": cty.True, "accelerator_network_profile": cty.StringVal("auto-share"), "machine_type": cty.NullVal(cty.String)}, true},
		{"node-pool anp auto-share with omitted machine_type invalid", nodePoolMod, map[string]cty.Value{"enable_dranet": cty.True, "accelerator_network_profile": cty.StringVal("auto-share")}, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			info, err := modulereader.GetModuleInfo(tc.modPath, "terraform")
			if err != nil {
				t.Fatalf("failed to read module info for %s: %v", tc.modPath, err)
			}
			bp := createBaseTestBlueprint()
			bp.Groups[0].Modules[0].Source = tc.modPath
			bp.Groups[0].Modules[0].Kind = config.TerraformKind
			bp.Groups[0].Modules[0].Settings = config.NewDict(tc.settings)
			if err := runModuleRules(bp, info.Metadata.Ghpc.Validators); (err != nil) != tc.wantErr {
				t.Fatalf("runModuleRules() error = %v, wantErr = %v", err, tc.wantErr)
			}
		})
	}

	nodePoolInfo, err := modulereader.GetModuleInfo(nodePoolMod, "terraform")
	if err != nil {
		t.Fatalf("failed to read module info for %s: %v", nodePoolMod, err)
	}
	varRefCases := []struct {
		name    string
		resType string
		wantErr bool
	}{
		{"node-pool reservation SPECIFIC_RESERVATION via vars", "SPECIFIC_RESERVATION", false},
		{"node-pool reservation invalid type via vars", "INVALID", true},
	}
	for _, tc := range varRefCases {
		t.Run(tc.name, func(t *testing.T) {
			bp := createBaseTestBlueprint()
			bp.Vars = config.NewDict(map[string]cty.Value{
				"reservation_affinity": cty.ObjectVal(map[string]cty.Value{
					"consume_reservation_type": cty.StringVal(tc.resType),
					"specific_reservations": cty.TupleVal([]cty.Value{
						cty.ObjectVal(map[string]cty.Value{"name": cty.StringVal("my-res")}),
					}),
				}),
			})
			bp.Groups[0].Modules[0].Source = nodePoolMod
			bp.Groups[0].Modules[0].Kind = config.TerraformKind
			bp.Groups[0].Modules[0].Settings = config.NewDict(map[string]cty.Value{
				"reservation_affinity": config.GlobalRef("reservation_affinity").AsValue(),
			})
			if err := runModuleRules(bp, nodePoolInfo.Metadata.Ghpc.Validators); (err != nil) != tc.wantErr {
				t.Fatalf("runModuleRules() error = %v, wantErr = %v", err, tc.wantErr)
			}
		})
	}
}

func TestValidateBlueprintWithMetadata_BatchesAllErrors(t *testing.T) {
	const (
		lustreMod   = "../../modules/file-system/managed-lustre"
		nodePoolMod = "../../modules/compute/gke-node-pool"
		vpcMod      = "../../modules/network/vpc"
	)
	bp := config.Blueprint{
		BlueprintName: "batch-test",
		Groups: []config.Group{
			{
				Name: "primary",
				Modules: []config.Module{
					{
						ID:     "pkr-mod",
						Source: vpcMod,
						Kind:   config.PackerKind,
					},
					{
						ID:     "lustre",
						Source: lustreMod,
						Kind:   config.TerraformKind,
						Settings: config.NewDict(map[string]cty.Value{
							"per_unit_storage_throughput": cty.NumberIntVal(300),
							"import_gcs_bucket_uri":       cty.StringVal("https://bad-uri"),
							"network_id":                  cty.StringVal("bad-net-id"),
						}),
					},
					{
						ID:     "pool",
						Source: nodePoolMod,
						Kind:   config.TerraformKind,
						Settings: config.NewDict(map[string]cty.Value{
							"threads_per_core":          cty.NumberIntVal(4),
							"host_maintenance_interval": cty.StringVal("DAILY"),
						}),
					},
				},
			},
		},
	}

	err := validateBlueprintWithMetadata(bp)
	if err == nil {
		t.Fatal("expected batched metadata validation errors, got nil")
	}
	multi, ok := err.(config.Errors)
	if !ok {
		t.Fatalf("expected config.Errors value, got %T: %v", err, err)
	}
	if len(multi.Errors) != 5 {
		t.Fatalf("expected 5 batched errors across lustre and pool, got %d: %v", len(multi.Errors), multi.Errors)
	}

	execErr := Execute(bp)
	if execErr == nil {
		t.Fatal("expected Execute to return batched errors, got nil")
	}
	execMulti, ok := execErr.(config.Errors)
	if !ok {
		t.Fatalf("expected Execute to return flattened config.Errors, got %T: %v", execErr, execErr)
	}
	for _, sub := range execMulti.Errors {
		if _, isNested := sub.(config.Errors); isNested {
			t.Fatalf("expected Execute to flatten config.Errors, found nested config.Errors: %v", sub)
		}
	}
	for _, sub := range []string{
		"per_unit_storage_throughput must be one of 125, 250, 500, 1000, or null.",
		"import_gcs_bucket_uri must be a valid GCS URI starting with gs://.",
		"network_id must be in the format projects/{project}/global/networks/{network}.",
		"threads_per_core must be between 0 and 2.",
		"host_maintenance_interval must be 'PERIODIC', 'AS_NEEDED', empty, or null.",
	} {
		if !strings.Contains(execErr.Error(), sub) {
			t.Errorf("expected batched error output to contain %q, got:\n%s", sub, execErr.Error())
		}
	}
}

func TestModuleMetadataRules_SlurmTopology(t *testing.T) {
	const (
		partMod = "../../community/modules/compute/schedmd-slurm-gcp-v6-partition"
		ctrlMod = "../../community/modules/scheduler/schedmd-slurm-gcp-v6-controller"
	)
	useNodeset := config.AsProductOfModuleUse(config.ModuleRef("ns", "nodeset").AsValue(), "ns")
	useTwoStaticNodesets := config.AsProductOfModuleUse(
		config.FunctionCallExpression("flatten", cty.TupleVal([]cty.Value{
			config.ModuleRef("ns2", "nodeset").AsValue(),
			config.ModuleRef("ns1", "nodeset").AsValue(),
		})).AsValue(),
		"ns1", "ns2",
	)
	useNodesetDyn := config.AsProductOfModuleUse(config.ModuleRef("ns_dyn", "nodeset_dyn").AsValue(), "ns_dyn")
	usePartitions := config.AsProductOfModuleUse(config.ModuleRef("part", "partitions").AsValue(), "part")
	literalObjList := cty.TupleVal([]cty.Value{
		cty.ObjectVal(map[string]cty.Value{"name": cty.StringVal("item-1")}),
	})
	exprAttrObjList := cty.TupleVal([]cty.Value{
		cty.ObjectVal(map[string]cty.Value{
			"name": config.ModuleRef("part", "name").AsValue(),
			"zone": cty.NullVal(cty.String),
		}),
	})
	allNullObjList := cty.TupleVal([]cty.Value{
		cty.ObjectVal(map[string]cty.Value{
			"name": cty.NullVal(cty.String),
			"zone": cty.NullVal(cty.String),
		}),
	})

	cases := []struct {
		name     string
		modPath  string
		settings map[string]cty.Value
		wantErr  bool
		errSub   string
	}{
		{"partition fails when no nodeset provided", partMod, map[string]cty.Value{"partition_name": cty.StringVal("compute")}, true, "A partition must contain exactly one type of nodeset (nodeset or nodeset_dyn)"},
		{"partition fails when nodeset list is empty", partMod, map[string]cty.Value{"partition_name": cty.StringVal("compute"), "nodeset": cty.EmptyTupleVal}, true, "A partition must contain exactly one type of nodeset (nodeset or nodeset_dyn)"},
		{"partition fails when nodeset object has only null attributes", partMod, map[string]cty.Value{"partition_name": cty.StringVal("compute"), "nodeset": allNullObjList}, true, "A partition must contain exactly one type of nodeset (nodeset or nodeset_dyn)"},
		{"partition passes with nodeset via use", partMod, map[string]cty.Value{"partition_name": cty.StringVal("compute"), "nodeset": useNodeset}, false, ""},
		{"partition passes with two nodesets of same type via use", partMod, map[string]cty.Value{"partition_name": cty.StringVal("compute"), "nodeset": useTwoStaticNodesets}, false, ""},
		{"partition passes with literal nodeset object list", partMod, map[string]cty.Value{"partition_name": cty.StringVal("compute"), "nodeset": literalObjList}, false, ""},
		{"partition passes with nodeset object containing ModuleRef attribute", partMod, map[string]cty.Value{"partition_name": cty.StringVal("compute"), "nodeset": exprAttrObjList}, false, ""},
		{"partition fails with two nodeset types", partMod, map[string]cty.Value{"partition_name": cty.StringVal("compute"), "nodeset": useNodeset, "nodeset_dyn": useNodesetDyn}, true, "A partition must contain exactly one type of nodeset (nodeset or nodeset_dyn): the following are set: nodeset, nodeset_dyn"},
		{"controller fails when partitions omitted", ctrlMod, map[string]cty.Value{}, true, "At least one partition must be provided to the Slurm controller"},
		{"controller fails when partitions list is empty", ctrlMod, map[string]cty.Value{"partitions": cty.EmptyTupleVal}, true, "At least one partition must be provided to the Slurm controller"},
		{"controller fails when partitions object has only null attributes", ctrlMod, map[string]cty.Value{"partitions": allNullObjList}, true, "At least one partition must be provided to the Slurm controller"},
		{"controller passes with partitions via use", ctrlMod, map[string]cty.Value{"partitions": usePartitions}, false, ""},
		{"controller passes with literal partitions object list", ctrlMod, map[string]cty.Value{"partitions": literalObjList}, false, ""},
		{"controller passes with partitions object containing ModuleRef attribute", ctrlMod, map[string]cty.Value{"partitions": exprAttrObjList}, false, ""},
		{"controller warning rule does not fail validateBlueprintWithMetadata", ctrlMod, map[string]cty.Value{"partitions": usePartitions, "enable_slurm_auth": cty.False}, false, ""},
		{"controller passes with cloud_parameters job limits at min bounds", ctrlMod, map[string]cty.Value{
			"partitions": usePartitions,
			"cloud_parameters": cty.ObjectVal(map[string]cty.Value{
				"max_array_size": cty.NumberIntVal(0),
				"max_job_count":  cty.NumberIntVal(1),
				"min_job_age":    cty.NumberIntVal(2),
			}),
		}, false, ""},
		{"controller passes when max_array_size exceeds max_job_count and hits max bound", ctrlMod, map[string]cty.Value{
			"partitions": usePartitions,
			"cloud_parameters": cty.ObjectVal(map[string]cty.Value{
				"max_array_size": cty.NumberIntVal(4000001),
				"max_job_count":  cty.NumberIntVal(10000),
			}),
		}, false, ""},
		{"controller fails when max_array_size is negative", ctrlMod, map[string]cty.Value{
			"partitions": usePartitions,
			"cloud_parameters": cty.ObjectVal(map[string]cty.Value{
				"max_array_size": cty.NumberIntVal(-1),
			}),
		}, true, "max_array_size must be an integer between 0 and 4000001"},
		{"controller fails when max_array_size exceeds Slurm max", ctrlMod, map[string]cty.Value{
			"partitions": usePartitions,
			"cloud_parameters": cty.ObjectVal(map[string]cty.Value{
				"max_array_size": cty.NumberIntVal(4000002),
			}),
		}, true, "max_array_size must be an integer between 0 and 4000001"},
		{"controller fails when max_job_count is zero", ctrlMod, map[string]cty.Value{
			"partitions": usePartitions,
			"cloud_parameters": cty.ObjectVal(map[string]cty.Value{
				"max_job_count": cty.NumberIntVal(0),
			}),
		}, true, "max_job_count must be a positive integer"},
		{"controller fails when min_job_age is below 2", ctrlMod, map[string]cty.Value{
			"partitions": usePartitions,
			"cloud_parameters": cty.ObjectVal(map[string]cty.Value{
				"min_job_age": cty.NumberIntVal(1),
			}),
		}, true, "min_job_age must be an integer >= 2 seconds"},
		{"controller fails when max_job_count is non-integer", ctrlMod, map[string]cty.Value{
			"partitions": usePartitions,
			"cloud_parameters": cty.ObjectVal(map[string]cty.Value{
				"max_job_count": cty.NumberFloatVal(1.5),
			}),
		}, true, "only supports integer numbers"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := modulereader.GetModuleInfo(tc.modPath, "terraform"); err != nil {
				t.Fatalf("failed to read module info for %s: %v", tc.modPath, err)
			}
			bp := createBaseTestBlueprint()
			bp.Groups[0].Modules[0].Source = tc.modPath
			bp.Groups[0].Modules[0].Kind = config.TerraformKind
			bp.Groups[0].Modules[0].Settings = config.NewDict(tc.settings)
			err := validateBlueprintWithMetadata(bp)
			if (err != nil) != tc.wantErr {
				t.Fatalf("validateBlueprintWithMetadata() error = %v, wantErr = %v", err, tc.wantErr)
			}
			if tc.errSub != "" && !strings.Contains(err.Error(), tc.errSub) {
				t.Fatalf("expected error containing %q, got: %v", tc.errSub, err)
			}
		})
	}
}
