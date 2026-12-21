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
	"context"
	"errors"
	"fmt"
	cdapi "hpc-toolkit/pkg/clusterdirector"
	"hpc-toolkit/pkg/config"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/modulewriter"
	"hpc-toolkit/pkg/shell"
	"hpc-toolkit/pkg/validators"
	"os"
	"time"

	"cloud.google.com/go/storage"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

var (
	deployTerraformGroupFunc  = deployTerraformGroup
	exportClusterDirectorFunc = exportClusterDirector
)

func addDeployFlags(c *cobra.Command) *cobra.Command {
	return addGkeVulnerabilitiesCheckFlag(
		addJsonOutputFlag(
			addGroupSelectionFlags(
				addAutoApproveFlag(
					addArtifactsDirFlag(
						addParallelismFlag(
							addClusterDirectorFlags(
								addCreateFlags(c))))))))
}

func init() {
	rootCmd.AddCommand(deployCmd)
}

var (
	deployCmd = addDeployFlags(&cobra.Command{
		Use:               "deploy (<DEPLOYMENT_DIRECTORY> | <BLUEPRINT_FILE>)",
		Short:             "deploy all resources in a Toolkit deployment directory.",
		Long:              "deploy all resources in a Toolkit deployment directory.",
		Args:              cobra.MatchAll(cobra.ExactArgs(1), checkExists),
		ValidArgsFunction: filterYaml,
		PreRunE: func(cmd *cobra.Command, args []string) error {
			return validateParallelismFlag()
		},
		Run:          runDeployCmd,
		SilenceUsage: true,
	})
)

func runDeployCmd(cmd *cobra.Command, args []string) {
	checkErr(validateClusterDirectorFlags(cmd), nil)
	var deplRoot string

	if checkDir(cmd, args) != nil { // arg[0] is BLUEPRINT_FILE
		deplRoot = doCreate(cmd, args[0])
	} else { // arg[0] is DEPLOYMENT_DIRECTORY
		deplRoot = args[0]
		// check that no "create" flags were specified
		cmd.Flags().VisitAll(func(f *pflag.Flag) {
			if f.Changed && createCmd.LocalFlags().Lookup(f.Name) != nil {
				checkErr(fmt.Errorf("cannot specify flag %q with DEPLOYMENT_DIRECTORY provided", f.Name), nil)
			}
		})
	}
	skipSecurity, _ := cmd.Flags().GetBool("skip-gke-security-check")
	doDeploy(cmd, deplRoot, skipSecurity)
}

func doDeploy(cmd *cobra.Command, deplRoot string, skipSecurity bool) {
	shell.SetTerraformParallelism(flagParallelism)
	artDir := getArtifactsDir(deplRoot)
	checkErr(shell.CheckWritableDir(artDir), nil)
	bp, ctx := artifactBlueprintOrDie(artDir)
	cdOverride, hasCdOverride := clusterDirectorFlagOverride(cmd)
	if hasCdOverride {
		bp.SetExportToClusterDirector(cdOverride)
	}
	validators.PerformGkeVulnerabilitiesCheck(skipSecurity, &bp)
	groups := bp.Groups
	checkErr(validateGroupSelectionFlags(bp), ctx)

	var requiredTools []string
	if hasSelectedGroupOfKind(bp, config.TerraformKind) {
		requiredTools = append(requiredTools, "terraform")
	}
	if hasSelectedGroupOfKind(bp, config.PackerKind) {
		requiredTools = append(requiredTools, "packer")
	}

	if len(requiredTools) > 0 {
		checkDependencies(cmd, requiredTools...)
	}

	origCtx := cmd.Context()
	runCtx := shell.WithGracefulSignals(commandContext(cmd))
	cmd.SetContext(runCtx)
	defer cmd.SetContext(origCtx)

	if os.Getenv("GHPC_SKIP_BUCKET_CREATION") != "true" && !stateBucketsAirGapped() {
		checkErr(createGcsBucketsIfMissing(runCtx, withSelectedGroups(bp)), ctx)
	}

	checkErr(shell.ValidateDeploymentDirectory(groups, deplRoot), ctx)
	checkErr(validateRuntimeDependencies(deplRoot, groups), ctx)

	for ig, group := range groups {
		checkErr(shell.NormalizeCancelErr(runCtx, nil), ctx)
		if !isGroupSelected(group.Name) {
			logging.Info("skipping group %q", group.Name)
			continue
		}

		checkErr(group.Name.Validate(), ctx)
		groupDir, err := modulewriter.ConfinedPath(deplRoot, string(group.Name))
		checkErr(err, ctx)
		checkErr(shell.ImportInputs(groupDir, artDir, bp), ctx)

		switch group.Kind() {
		case config.PackerKind:
			// Packer groups are enforced to have length 1
			subPath, e := modulewriter.DeploymentSource(group.Modules[0])
			checkErr(e, ctx)
			moduleDir, e := modulewriter.ConfinedPath(groupDir, subPath)
			checkErr(e, ctx)
			checkErr(wrapDeployErr(deployPackerGroup(runCtx, moduleDir, getApplyBehavior()), groupDir), ctx)
		case config.TerraformKind:
			checkErr(wrapDeployErr(deployTerraformGroupFunc(runCtx, groupDir, artDir, getApplyBehavior(), getOutputFormat()), groupDir), ctx)
		default:
			checkErr(
				config.BpError{
					Err:  fmt.Errorf("group %q is an unsupported kind %q", groupDir, group.Kind()),
					Path: config.Root.Groups.At(ig).Name}, ctx)
		}
	}
	checkErr(shell.NormalizeCancelErr(runCtx, nil), ctx)
	if hasCdOverride {
		checkErr(cdapi.ApplyOverrideToArtifacts(artDir, cdOverride), nil)
	}
	// Cluster Director export runs last, once every group has applied, so the
	// resources it registers in Cluster Director are guaranteed to exist.
	checkErr(exportClusterDirectorFunc(cmd, deplRoot, artDir, bp), ctx)

	logging.Info("\n###############################")
	printAdvancedInstructionsMessage(deplRoot)
}

// deployFixHint tells the user (or a coding agent) to fix the source of the
// deployment, never the generated Terraform/Packer files it points at.
func deployFixHint(groupDir string) string {
	exe := execPath()
	return fmt.Sprintf(
		"files under %q are generated by %s and must not be edited directly. "+
			"Fix the blueprint YAML or deployment.yaml, then re-run "+
			"`%s create <blueprint.yaml> -d <deployment.yaml> -w` followed by `%s deploy <deployment_dir>` "+
			"(or `%s deploy <blueprint.yaml> -d <deployment.yaml> -w` in one step).",
		groupDir, exe, exe, exe, exe)
}

// wrapDeployErr adds deployFixHint to err unless err is nil or context.Canceled.
func wrapDeployErr(err error, groupDir string) error {
	if err == nil || errors.Is(err, context.Canceled) {
		return err
	}
	return config.HintError{Err: err, Hint: deployFixHint(groupDir)}
}

func validateRuntimeDependencies(deplDir string, groups []config.Group) error {
	for ig, group := range groups {
		if !isGroupSelected(group.Name) {
			continue
		}
		var err error
		switch group.Kind() {
		case config.PackerKind:
			err = shell.ConfigurePacker()
		case config.TerraformKind:
			if err = group.Name.Validate(); err == nil {
				var groupDir string
				groupDir, err = modulewriter.ConfinedPath(deplDir, string(group.Name))
				if err == nil {
					_, err = shell.ConfigureTerraform(groupDir)
				}
			}
		default:
			err = config.BpError{
				Path: config.Root.Groups.At(ig).Name,
				Err:  fmt.Errorf("group %s is an unsupported kind %q", group.Name, group.Kind().String())}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func deployPackerGroup(ctx context.Context, moduleDir string, applyBehavior shell.ApplyBehavior) error {
	if ctx.Err() != nil {
		return shell.NormalizeCancelErr(ctx, nil)
	}
	if err := shell.ConfigurePacker(); err != nil {
		return err
	}
	c := shell.ProposedChanges{
		Summary: fmt.Sprintf("Proposed change: use packer to build image in %s", moduleDir),
		Full:    fmt.Sprintf("Proposed change: use packer to build image in %s", moduleDir),
	}
	buildImage := applyBehavior == shell.AutomaticApply || shell.ApplyChangesChoice(c)
	if ctx.Err() != nil {
		return shell.NormalizeCancelErr(ctx, nil)
	}
	if buildImage {
		logging.Info("initializing packer module at %s", moduleDir)
		if err := shell.ExecPackerCmd(ctx, moduleDir, false, "init", "."); err != nil {
			return err
		}
		logging.Info("validating packer module at %s", moduleDir)
		if err := shell.ExecPackerCmd(ctx, moduleDir, false, "validate", "."); err != nil {
			return err
		}
		logging.Info("building image using packer module at %s", moduleDir)
		if err := shell.ExecPackerCmd(ctx, moduleDir, true, "build", "."); err != nil {
			return err
		}
	}
	return nil
}

func deployTerraformGroup(ctx context.Context, groupDir string, artifactsDir string, applyBehavior shell.ApplyBehavior, outputFormat shell.OutputFormat) error {
	tf, err := shell.ConfigureTerraform(groupDir)
	if err != nil {
		return err
	}
	return shell.ExportOutputs(ctx, tf, artifactsDir, applyBehavior, outputFormat)
}

// withSelectedGroups returns bp with only the deployment groups selected by
// --only and --skip, so that only their state buckets are checked.
func withSelectedGroups(bp config.Blueprint) config.Blueprint {
	selected := bp
	selected.Groups = nil
	for _, g := range bp.Groups {
		if isGroupSelected(g.Name) {
			selected.Groups = append(selected.Groups, g)
		}
	}
	return selected
}

func createGcsBucketsIfMissing(ctx context.Context, bp config.Blueprint) error {
	buckets, err := gcsStateBuckets(bp)
	if err != nil {
		return err
	}

	var client *storage.Client
	defer func() {
		if client != nil {
			_ = client.Close()
		}
	}()

	for _, bucket := range buckets {
		if ctx.Err() != nil {
			return shell.NormalizeCancelErr(ctx, nil)
		}
		bucketName := bucket.name
		if client == nil {
			client, err = newGcsClient(ctx)
			if err != nil {
				if ctx.Err() != nil {
					return shell.NormalizeCancelErr(ctx, err)
				}
				// Not being able to check says nothing about the bucket, and
				// Terraform may authenticate differently. Let it decide.
				logging.Warn("Unable to initialize a GCS client to check the Terraform state bucket(s): %v. Skipping the check, so a missing bucket will not be created automatically; Terraform will report any problem with the backend. To have gcluster check and create the bucket, set up local credentials (for example `gcloud auth application-default login`) and re-run.", err)
				return nil
			}
		}

		bucketHandle := client.Bucket(bucketName)
		ctxTimeout, cancel := context.WithTimeout(ctx, 30*time.Second)
		_, err = bucketHandle.Attrs(ctxTimeout)
		cancel()

		if errors.Is(err, storage.ErrBucketNotExist) {
			if err := createMissingGcsBucket(ctx, bucketHandle, bucket, bp); err != nil {
				return err
			}
		} else if err != nil {
			if ctx.Err() != nil {
				return shell.NormalizeCancelErr(ctx, err)
			}
			logging.Warn("Unable to verify if GCS bucket %q exists: %v.%s", bucketName, err, localCredentialsNote(bucket))
		}
	}
	return nil
}

func createMissingGcsBucket(ctx context.Context, bucketHandle *storage.BucketHandle, bucket stateBucket, bp config.Blueprint) error {
	projectID := config.GetKeyFromBlueprint("project_id", bp)
	region := config.GetKeyFromBlueprint("region", bp)
	if projectID == "" {
		_, manualCmd := describeBucketCreation(bucket, "<PROJECT_ID>", region)
		return fmt.Errorf("cannot create the missing Terraform state bucket %q: project_id is missing or invalid in blueprint vars; set project_id, or create the bucket manually via `%s` and then re-run this command", bucket.name, manualCmd)
	}
	if ctx.Err() != nil {
		return shell.NormalizeCancelErr(ctx, nil)
	}
	if err := confirmBucketCreation(bucket, projectID, region); err != nil {
		return shell.NormalizeCancelErr(ctx, err)
	}
	if ctx.Err() != nil {
		return shell.NormalizeCancelErr(ctx, nil)
	}

	// Create the state bucket with Public Access Prevention enforced
	bucketAttrs := &storage.BucketAttrs{
		PublicAccessPrevention: storage.PublicAccessPreventionEnforced,
	}
	if region != "" {
		bucketAttrs.Location = region
	}

	ctxCreate, cancelCreate := context.WithTimeout(ctx, 30*time.Second)
	err := bucketHandle.Create(ctxCreate, projectID, bucketAttrs)
	cancelCreate()

	if err != nil {
		if ctx.Err() != nil {
			return shell.NormalizeCancelErr(ctx, err)
		}
		return fmt.Errorf("failed to create GCS bucket %q: %w", bucket.name, err)
	}
	return nil
}
