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
	"bufio"
	"context"
	"errors"
	"fmt"
	"hpc-toolkit/pkg/config"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/modulewriter"
	"hpc-toolkit/pkg/shell"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"github.com/zclconf/go-cty/cty"
	"golang.org/x/oauth2/google"
	compute "google.golang.org/api/compute/v1"
	"google.golang.org/api/option"
)

var (
	robustDestroy bool
)

func init() {
	rootCmd.AddCommand(
		addGroupSelectionFlags(
			addAutoApproveFlag(
				addArtifactsDirFlag(
					addParallelismFlag(destroyCmd)))))
	destroyCmd.Flags().BoolVar(&robustDestroy, "robust", false, "Perform a robust destroy, including firewall rule cleanup.")
}

var (
	destroyCmd = &cobra.Command{
		Use:               "destroy DEPLOYMENT_DIRECTORY",
		Short:             "destroy all resources in a Toolkit deployment directory.",
		Long:              "destroy all resources in a Toolkit deployment directory.",
		Args:              cobra.MatchAll(cobra.ExactArgs(1), checkDir),
		ValidArgsFunction: matchDirs,
		PreRunE: func(cmd *cobra.Command, args []string) error {
			return validateParallelismFlag()
		},
		Run:          runDestroyCmd,
		SilenceUsage: true,
	}
)

var (
	destroyGroupsFunc                           = destroyGroups
	cleanupFirewallRulesFunc                    = cleanupFirewallRules
	destroyTerraformGroupFunc                   = destroyTerraformGroup
	deleteClusterDirectorFunc                   = deleteClusterDirector
	shellConfigureTerraformFunc                 = shell.ConfigureTerraform
	shellDestroyFunc                            = shell.Destroy
	shellRemoveKubernetesResourcesFromStateFunc = shell.RemoveKubernetesResourcesFromState
	confirmActionFunc                           = confirmAction
)

var errUserAborted = errors.New("user declined state cleanup")

func runDestroyCmd(cmd *cobra.Command, args []string) {
	shell.SetTerraformParallelism(flagParallelism)
	deplRoot := args[0]
	artifactsDir := getArtifactsDir(deplRoot)

	if isDir, _ := shell.DirInfo(artifactsDir); !isDir {
		checkErr(fmt.Errorf("artifacts path %s is not a directory", artifactsDir), nil)
	}

	bp, ctx := artifactBlueprintOrDie(artifactsDir)
	checkErr(validateGroupSelectionFlags(bp), ctx)

	if hasSelectedGroupOfKind(bp, config.TerraformKind) {
		checkDependencies(cmd, "terraform")
	}

	origCtx := cmd.Context()
	runCtx := shell.WithGracefulSignals(commandContext(cmd))
	cmd.SetContext(runCtx)
	defer cmd.SetContext(origCtx)

	checkErr(shell.ValidateDeploymentDirectory(bp.Groups, deplRoot), ctx)

	skippedGroups, destroyFailed := destroyRunner(runCtx, deplRoot, artifactsDir, bp, ctx)

	// Delete or shrink the Cluster Director export only when destruction
	// succeeded. Because Terraform has already removed the selected
	// infrastructure at this point, a Cluster Director cleanup failure logs a
	// warning (preserving the marker and printing the manual gcloud delete
	// command) rather than failing the destroy command.
	if !destroyFailed {
		if err := deleteClusterDirectorFunc(cmd, deplRoot, artifactsDir, bp, skippedGroups); err != nil {
			logging.Warn("Infrastructure was destroyed, but Cluster Director cleanup did not complete: %v", err)
		}
	}
}

func destroyRunner(runCtx context.Context, deplRoot string, artifactsDir string, bp config.Blueprint, ctx *config.YamlCtx) (map[config.GroupName]bool, bool) {
	maxRetries := 1
	if robustDestroy {
		maxRetries = 3
	}

	for attempt := 1; attempt <= maxRetries; attempt++ {
		logging.Info("Destroy attempt %d of %d", attempt, maxRetries)

		destroyFailed, packerManifests, skippedGroups, err := destroyGroupsFunc(runCtx, deplRoot, artifactsDir, bp, ctx)

		if !destroyFailed {
			logging.Info("Successfully destroyed all selected groups.")
			modulewriter.WritePackerDestroyInstructions(os.Stdout, packerManifests)
			return skippedGroups, false
		}

		if errors.Is(err, errUserAborted) {
			logging.Fatal("Destruction of %q failed: user declined state cleanup", deplRoot)
			return nil, true
		}
		if errors.Is(err, context.Canceled) {
			logging.Fatal("Destruction of %q interrupted: %v", deplRoot, err)
			return nil, true
		}

		if attempt == maxRetries {
			logging.Fatal("Destruction of %q failed after %d attempts", deplRoot, maxRetries)
			return nil, true
		}
		logging.Info("Retrying destroy...")
	}
	return nil, true
}

func groupHasNetworkModule(group config.Group) bool {
	for _, module := range group.Modules {
		if strings.HasPrefix(module.Source, "modules/network/") || strings.HasPrefix(module.Source, "community/modules/network/") {
			return true
		}
	}
	return false
}

type destroyGroupResult struct {
	manifests   []string
	failed      bool
	skipped     bool
	shouldBreak bool
}

func destroyGroups(runCtx context.Context, deplRoot string, artifactsDir string, bp config.Blueprint, ctx *config.YamlCtx) (bool, []string, map[config.GroupName]bool, error) {
	// destroy in reverse order of creation!
	packerManifests := []string{}
	skippedGroups := map[config.GroupName]bool{}
	destroyFailed := false
	for i := len(bp.Groups) - 1; i >= 0; i-- {
		if runCtx.Err() != nil {
			return true, packerManifests, skippedGroups, shell.NormalizeCancelErr(runCtx, nil)
		}
		group := bp.Groups[i]
		if !isGroupSelected(group.Name) {
			logging.Info("skipping group %q", group.Name)
			continue
		}

		res, err := destroyGroup(runCtx, group, deplRoot, artifactsDir, bp, ctx, i)
		packerManifests = append(packerManifests, res.manifests...)
		if res.skipped {
			skippedGroups[group.Name] = true
		}
		if res.failed {
			destroyFailed = true
		}
		if errors.Is(err, errUserAborted) || errors.Is(err, context.Canceled) {
			return true, packerManifests, skippedGroups, err
		}
		if res.shouldBreak {
			break
		}
	}
	return destroyFailed, packerManifests, skippedGroups, nil
}

func cleanupGroupFirewallsIfNeeded(runCtx context.Context, group config.Group, vars config.Dict) (bool, error) {
	if !robustDestroy || !groupHasNetworkModule(group) {
		return false, nil
	}
	projectID, deploymentName, err := getProjectAndDeploymentVars(vars)
	if err != nil {
		logging.Error("Skipping firewall cleanup: could not get required variables. %v", err)
		return true, nil
	}
	if err := cleanupFirewallRulesFunc(runCtx, projectID, deploymentName); err != nil {
		if errors.Is(err, context.Canceled) {
			return true, err
		}
		if runCtx.Err() != nil {
			return true, shell.NormalizeCancelErr(runCtx, err)
		}
		logging.Error("Failed to cleanup firewall rules for group %s: %v", group.Name, err)
		return true, nil
	}
	return false, nil
}

func packerManifestPath(groupDir string, mod config.Module) (string, error) {
	if err := mod.ID.Validate(); err != nil {
		return "", err
	}
	return modulewriter.ConfinedPath(groupDir, string(mod.ID), "packer-manifest.json")
}

func resolveDestroyGroupDir(deplRoot string, group config.Group) (string, error) {
	if err := group.Name.Validate(); err != nil {
		return "", err
	}
	return modulewriter.ConfinedPath(deplRoot, string(group.Name))
}

func executeDestroyGroup(runCtx context.Context, group config.Group, groupDir string) ([]string, error) {
	switch group.Kind() {
	case config.PackerKind:
		// Packer groups are enforced to have length 1
		// TODO: destroyPackerGroup(moduleDir)
		manifestPath, err := packerManifestPath(groupDir, group.Modules[0])
		if err != nil {
			return nil, err
		}
		return []string{manifestPath}, nil
	case config.TerraformKind:
		return nil, destroyTerraformGroupFunc(runCtx, groupDir)
	default:
		return nil, fmt.Errorf("group %q is an unsupported kind %q", groupDir, group.Kind().String())
	}
}

func destroyGroup(runCtx context.Context, group config.Group, deplRoot string, artifactsDir string, bp config.Blueprint, ctx *config.YamlCtx, i int) (destroyGroupResult, error) {
	var res destroyGroupResult
	if failed, err := cleanupGroupFirewallsIfNeeded(runCtx, group, bp.Vars); failed {
		return destroyGroupResult{failed: true, shouldBreak: true}, err
	}

	groupDir, err := resolveDestroyGroupDir(deplRoot, group)
	if err != nil {
		return destroyGroupResult{failed: true, shouldBreak: true}, err
	}

	if err := shell.ImportInputs(groupDir, artifactsDir, bp); err != nil {
		logging.Error("failed to import inputs for group %q: %v", group.Name, err)
		// still proceed with destroying the group
	}

	manifests, err := executeDestroyGroup(runCtx, group, groupDir)
	res.manifests = append(res.manifests, manifests...)

	if err != nil {
		if errors.Is(err, shell.ErrDestroySkipped) {
			res.skipped = true
			return res, nil
		}
		if errors.Is(err, errUserAborted) || errors.Is(err, context.Canceled) {
			res.failed = true
			res.shouldBreak = true
			return res, err
		}
		logging.Error("failed to destroy group %q:\n%s", group.Name, renderError(err, *ctx))
		res.failed = true
		if runCtx.Err() != nil || i == 0 || !destroyChoice(bp.Groups[i-1].Name) || runCtx.Err() != nil {
			res.shouldBreak = true
			return res, shell.NormalizeCancelErr(runCtx, nil)
		}
	}
	return res, nil
}

func getStringVar(vars config.Dict, key string) (string, error) {
	val := vars.Get(key)
	if val.IsNull() {
		return "", fmt.Errorf("%s not found or is null in blueprint vars", key)
	}
	if val.Type() != cty.String {
		return "", fmt.Errorf("%s is not a string, got type %s", key, val.Type().FriendlyName())
	}
	strVal := val.AsString()
	if strVal == "" {
		return "", fmt.Errorf("%s is empty in blueprint vars", key)
	}
	return strVal, nil
}

func getProjectAndDeploymentVars(vars config.Dict) (string, string, error) {
	projectID, err := getStringVar(vars, "project_id")
	if err != nil {
		return "", "", err
	}
	deploymentName, err := getStringVar(vars, "deployment_name")
	if err != nil {
		return "", "", err
	}
	return projectID, deploymentName, nil
}

func destroyTerraformGroup(ctx context.Context, groupDir string) error {
	tf, err := shellConfigureTerraformFunc(groupDir)
	if err != nil {
		return err
	}

	err = shellDestroyFunc(ctx, tf, getApplyBehavior(), shell.TextOutput)
	if err == nil || errors.Is(err, context.Canceled) || !shell.IsKubernetesUnreachableError(err) {
		return err
	}
	if !robustDestroy {
		return fmt.Errorf("GKE cluster is unreachable. You can attempt a robust destroy to force-clean the state by using the --robust flag (original error: %w)", err)
	}

	if err := approveUnreachableGKEStateCleanup(ctx, err); err != nil {
		return err
	}
	logging.Warn("GKE cluster is unreachable during destroy. Attempting to remove Kubernetes-related resources from state and retrying.")
	if rmErr := shellRemoveKubernetesResourcesFromStateFunc(ctx, tf); rmErr != nil {
		if errors.Is(rmErr, context.Canceled) {
			return rmErr
		}
		return fmt.Errorf("failed to clean unreachable Kubernetes resources from state: %w (original error: %v)", rmErr, err)
	}
	return shellDestroyFunc(ctx, tf, shell.AutomaticApply, shell.TextOutput)
}

func approveUnreachableGKEStateCleanup(ctx context.Context, origErr error) error {
	if ctx.Err() != nil {
		return shell.NormalizeCancelErr(ctx, nil)
	}
	switch getApplyBehavior() {
	case shell.PromptBeforeApply:
		promptMsg := "GKE cluster is unreachable. Do you want to force destroy the remaining infrastructure by removing GKE resources from the state? [y/n]: "
		approved := confirmActionFunc(promptMsg)
		if ctx.Err() != nil {
			return shell.NormalizeCancelErr(ctx, nil)
		}
		if !approved {
			return errUserAborted
		}
		return nil
	case shell.AutomaticApply:
		return nil
	default:
		return origErr
	}
}

func confirmAction(prompt string) bool {
	reader := bufio.NewReader(os.Stdin)
	for {
		fmt.Print(prompt)
		in, err := reader.ReadString('\n')
		if err != nil {
			logging.Error("failed to read user input: %v", err)
			return false // Default to no on error
		}
		switch strings.ToLower(strings.TrimSpace(in)) {
		case "y":
			return true
		case "n":
			return false
		default:
			fmt.Println("Please enter 'y' or 'n'.")
			continue
		}
	}
}

func cleanupFirewallRules(ctx context.Context, projectID string, deploymentName string) error {
	logging.Info("Cleaning up firewall rules for project %s, deployment %s", projectID, deploymentName)

	creds, err := google.FindDefaultCredentials(ctx, compute.ComputeScope)
	if err != nil {
		return fmt.Errorf("failed to find default credentials: %w", err)
	}

	computeService, err := compute.NewService(ctx, option.WithCredentials(creds))
	if err != nil {
		return fmt.Errorf("failed to create compute service: %w", err)
	}

	// NOTE: This is a partial solution. This implementation only
	// uses a regular expression 'contains' filter on the deployment name to find networks (e.g. name eq ".*deployment_name.*" ).
	// This will fail to find networks that have a custom name that does not
	// contain the deployment name.
	// TODO: Implement a more robust solution that parses the Terraform plan
	// to get the exact network names.
	filter := fmt.Sprintf("name eq \".*%s.*\"", deploymentName)
	logging.Info("Using wildcard network filter: %s", filter)
	networks, err := computeService.Networks.List(projectID).Filter(filter).Context(ctx).Do()
	if err != nil {
		return fmt.Errorf("failed to list networks with wildcard filter: %w", err)
	}

	if len(networks.Items) == 0 {
		logging.Info("No matching networks found for project %s.", projectID)
		return nil
	}

	firewallsToDelete, err := listAssociatedFirewallRules(ctx, projectID, computeService, networks.Items)
	if err != nil {
		return err
	}

	if len(firewallsToDelete) == 0 {
		logging.Info("No firewall rules found to delete for the identified networks.")
		return nil
	}

	return confirmAndDeleteFirewallRules(ctx, projectID, deploymentName, &computeServiceWrapper{computeService}, firewallsToDelete)
}

type computeServiceWrapper struct {
	*compute.Service
}

func (w *computeServiceWrapper) FirewallsDelete(ctx context.Context, projectID string, firewall string) (*compute.Operation, error) {
	return w.Firewalls.Delete(projectID, firewall).Context(ctx).Do()
}

// listAssociatedFirewallRules lists firewall rules associated with a given set of networks.
func listAssociatedFirewallRules(ctx context.Context, projectID string, computeService *compute.Service, networks []*compute.Network) ([]*compute.Firewall, error) {
	var firewallsToDelete []*compute.Firewall
	for _, network := range networks {
		if ctx.Err() != nil {
			return nil, shell.NormalizeCancelErr(ctx, nil)
		}
		fwList, err := computeService.Firewalls.List(projectID).Filter(fmt.Sprintf("network=\"%s\"", network.SelfLink)).Context(ctx).Do()
		if err != nil {
			return nil, fmt.Errorf("failed to list firewall rules for network %s: %w", network.Name, err)
		}
		firewallsToDelete = append(firewallsToDelete, fwList.Items...)
	}
	return firewallsToDelete, nil
}

// confirmAndDeleteFirewallRules confirms with the user and then deletes the specified firewall rules.
func confirmAndDeleteFirewallRules(ctx context.Context, projectID string, deploymentName string, computeService firewallDeleter, firewallsToDelete []*compute.Firewall) error {
	var firewallNames []string
	for _, fw := range firewallsToDelete {
		firewallNames = append(firewallNames, fw.Name)
	}
	logging.Info("Found firewall rules to delete: %v", firewallNames)

	if !flagAutoApprove {
		if ctx.Err() != nil {
			return shell.NormalizeCancelErr(ctx, nil)
		}
		prompt := fmt.Sprintf("Do you want to delete these %d firewall rules associated with deployment %s? [y/n]: ", len(firewallNames), deploymentName)
		approved := confirmAction(prompt)
		if ctx.Err() != nil {
			return shell.NormalizeCancelErr(ctx, nil)
		}
		if !approved {
			logging.Info("Skipping firewall rule deletion.")
			return nil
		}
	}

	logging.Info("Successfully submitted deletion requests for firewall rules.")
	// Delete firewall rules
	var deletionErrors []string
	for _, fwName := range firewallNames {
		if ctx.Err() != nil {
			return shell.NormalizeCancelErr(ctx, nil)
		}
		logging.Info("Deleting firewall rule %s...", fwName)
		_, err := computeService.FirewallsDelete(ctx, projectID, fwName)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return err
			}
			if ctx.Err() != nil {
				return shell.NormalizeCancelErr(ctx, err)
			}
			// Log non-critical errors and continue trying to delete other rules
			msg := fmt.Sprintf("Failed to delete firewall rule %s: %v", fwName, err)
			logging.Error("error deleting firewall rule: %s", msg)
			deletionErrors = append(deletionErrors, msg)
		}
	}

	if len(deletionErrors) > 0 {
		return fmt.Errorf("encountered errors while deleting firewall rules:\n%s", strings.Join(deletionErrors, "\n"))
	}

	return nil
}

type firewallDeleter interface {
	FirewallsDelete(ctx context.Context, projectID string, firewall string) (*compute.Operation, error)
}

func destroyChoice(nextGroup config.GroupName) bool {
	switch getApplyBehavior() {
	case shell.AutomaticApply:
		return true
	case shell.PromptBeforeApply:
		// pass; proceed with prompt
	default:
		return false
	}

	reader := bufio.NewReader(os.Stdin)
	for {
		fmt.Printf("Do you want to delete the next group %q [y/n]?: ", nextGroup)

		in, err := reader.ReadString('\n')
		if err != nil {
			logging.Fatal("%v", err)
		}

		switch strings.ToLower(strings.TrimSpace(in)) {
		case "y":
			return true
		case "n":
			return false
		}
	}
}
