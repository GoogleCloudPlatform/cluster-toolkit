// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package cmd defines command line utilities for gcluster
package cmd

import (
	"cmp"
	"errors"
	"fmt"
	"hpc-toolkit/pkg/config"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/validators"
	"strings"

	"github.com/spf13/cobra"
	"github.com/zclconf/go-cty/cty"
	"gopkg.in/yaml.v3"
)

func addExpandFlags(c *cobra.Command, addOutFlag bool) *cobra.Command {
	if addOutFlag {
		c.Flags().StringVarP(&expandFlags.outputPath, "out", "o", "expanded.yaml",
			"Output file for the expanded HPC Environment Definition.")
	}

	c.Flags().StringVarP(&expandFlags.deploymentFile, "deployment-file", "d", "",
		"Deployment file to override blueprint variables and backend configuration")

	c.Flags().StringSliceVar(&expandFlags.cliVariables, "vars", nil,
		"Comma-separated list of name=value variables to override YAML configuration. Can be used multiple times.")
	c.Flags().StringSliceVar(&expandFlags.cliBEConfigVars, "backend-config", nil,
		"Comma-separated list of name=value variables to set Terraform backend configuration. Can be used multiple times.\n"+
			"Replaces terraform_backend_defaults of the blueprint and deployment file (per-group terraform_backend blocks are kept).\n"+
			"The type defaults to \"gcs\"; pass type= explicitly to replace a backend of another type.")
	c.Flags().StringVarP(&expandFlags.validationLevel, "validation-level", "l", "ERROR",
		"Set validation level to one of (\"ERROR\", \"WARNING\", \"IGNORE\")")
	c.Flags().StringSliceVar(&expandFlags.validatorsToSkip, "skip-validators", nil, "Validators to skip")
	c.Flags().BoolVar(&expandFlags.addCreatorLabel, "add-creator-label", false,
		"Add label ghpc_creator to the expanded blueprint. When not set, an existing deployment keeps the\n"+
			"ghpc_creator label it was created with (or none); a new deployment gets it for @google.com accounts.\n"+
			"Changing this on an existing deployment changes labels on every resource and forces replacement of\n"+
			"immutable ones such as instance templates.")
	return c
}

func init() {
	rootCmd.AddCommand(expandCmd)
}

var (
	expandFlags = struct {
		outputPath       string
		deploymentFile   string
		cliVariables     []string
		cliBEConfigVars  []string
		validationLevel  string
		validatorsToSkip []string
		addCreatorLabel  bool
	}{}

	expandCmd = addExpandFlags(&cobra.Command{
		Use:               "expand BLUEPRINT_NAME",
		Short:             "Expand the Environment Blueprint.",
		Long:              "Updates the Environment Blueprint in the same way as create, but without writing the deployment.",
		Run:               runExpandCmd,
		Args:              cobra.MatchAll(cobra.ExactArgs(1), checkExists),
		ValidArgsFunction: filterYaml,
	}, true /*addOutFlag*/)
)

func runExpandCmd(cmd *cobra.Command, args []string) {
	bp, ctx := expandOrDie(cmd, args[0])
	checkErr(bp.Export(expandFlags.outputPath), ctx)
	logging.Info(boldGreen("Expanded Environment Definition created successfully, saved as %s."), expandFlags.outputPath)
}

func validateMaybeDie(bp config.Blueprint, ctx config.YamlCtx) {
	err := validators.Execute(bp)
	if err == nil {
		return
	}
	logging.Error("%s", renderError(err, ctx))

	const errorMsg = `One or more blueprint validators has failed. See messages above for suggested
actions. General troubleshooting guidance and instructions for configuring validators are shown below.

- https://goo.gle/hpc-toolkit-troubleshooting
- https://goo.gle/hpc-toolkit-validation

Validators can be silenced or treated as warnings or errors:

- https://goo.gle/hpc-toolkit-validation-levels
`
	logging.Error("%s", errorMsg)

	switch bp.ValidationLevel {
	case config.ValidationWarning:
		{
			logging.Error("%s\n", boldYellow("Validation failures were treated as a warning, continuing to create blueprint."))
		}
	case config.ValidationError:
		{
			logging.Fatal("%s", boldRed("Validation failed due to the issues listed above"))
		}
	}
}

func setCLIVariables(ds *config.DeploymentSettings, s []string) error {
	for _, cliVar := range s {
		arr := strings.SplitN(cliVar, "=", 2)

		if len(arr) != 2 {
			return fmt.Errorf("invalid format: '%s' should follow the 'name=value' format", cliVar)
		}
		// Convert the variable's string literal to its equivalent default type.
		key := arr[0]
		var v config.YamlValue
		if err := yaml.Unmarshal([]byte(arr[1]), &v); err != nil {
			return fmt.Errorf("invalid input: unable to convert '%s' value '%s' to known type", key, arr[1])
		}
		ds.Vars = ds.Vars.With(key, v.Unwrap())
	}
	return nil
}

// setBackendConfig applies --backend-config. The flag replaces the whole
// top-level terraform_backend_defaults block of the blueprint and deployment
// file; it is not merged with it, and per-group terraform_backend blocks are
// left as they are. currentType is the type of the block it replaces, or "" if
// there is none.
//
// The flag defaults to the "gcs" type. So that this default cannot silently
// turn, say, an "s3" backend into a "gcs" one, "type=" is required when
// currentType is neither empty nor "gcs".
func setBackendConfig(ds *config.DeploymentSettings, currentType string, s []string) error {
	if len(s) == 0 {
		return nil // no op
	}
	be := config.TerraformBackend{Type: "gcs"}
	typeSet := false
	for _, cfg := range s {
		key, value, found := strings.Cut(cfg, "=")
		if !found {
			return fmt.Errorf("invalid format: '%s' should follow the 'name=value' format", cfg)
		}
		if key == "" {
			return fmt.Errorf("invalid format: '%s' has an empty name", cfg)
		}

		switch key {
		case "type":
			// An empty type would make gcluster drop the whole flag, and
			// with it the backend set in the deployment file.
			if strings.TrimSpace(value) == "" {
				return errors.New("invalid format: 'type=' needs a value, for example 'type=gcs'")
			}
			// Keys and values are not trimmed; a type with spaces would be
			// written as an invalid backend type.
			if value != strings.TrimSpace(value) {
				return fmt.Errorf("invalid format: the type in '%s' has leading or trailing spaces", cfg)
			}
			be.Type = value
			typeSet = true
		default:
			be.Configuration = be.Configuration.With(key, cty.StringVal(value))
		}
	}
	if !typeSet && currentType != "" && currentType != "gcs" {
		return fmt.Errorf("--backend-config has no 'type=' and would replace the %q backend set in the blueprint or deployment file with a \"gcs\" backend; "+
			"add 'type=%s' to keep that backend type, or 'type=gcs' to switch to a GCS backend. "+
			"The flag replaces the whole terraform_backend_defaults block, so also repeat any other settings you need, such as region", currentType, currentType)
	}
	ds.TerraformBackendDefaults = be
	return nil
}

// backendTypeToReplace returns the type of the terraform_backend_defaults
// block that --backend-config replaces: the deployment file's if it sets one,
// otherwise the blueprint's.
func backendTypeToReplace(ds config.DeploymentSettings, bp config.Blueprint) string {
	return cmp.Or(ds.TerraformBackendDefaults.Type, bp.TerraformBackendDefaults.Type)
}

// SetValidationLevel allows command-line tools to set the validation level
func setValidationLevel(bp *config.Blueprint, s string) error {
	switch s {
	case "ERROR":
		bp.ValidationLevel = config.ValidationError
	case "WARNING":
		bp.ValidationLevel = config.ValidationWarning
	case "IGNORE":
		bp.ValidationLevel = config.ValidationIgnore
	default:
		return errors.New("invalid validation level (\"ERROR\", \"WARNING\", \"IGNORE\")")
	}
	return nil
}

func skipValidators(bp *config.Blueprint) {
	for _, v := range expandFlags.validatorsToSkip {
		bp.SkipValidator(v)
	}
}
