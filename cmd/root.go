/*
Copyright 2026 Google LLC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    https://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package cmd defines command line utilities for gcluster
package cmd

import (
	"errors"
	"fmt"
	"hpc-toolkit/pkg/config"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/shell"
	"hpc-toolkit/pkg/telemetry"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/spf13/cobra"

	"hpc-toolkit/cmd/cluster"
	"hpc-toolkit/cmd/job"
)

// Git references when use Makefile
var (
	GitTagVersion  string
	GitBranch      string
	GitCommitInfo  string
	GitCommitHash  string
	GitInitialHash string
	GitIsOfficial  string
)

var (
	InstallationMode   string // Toolkit installation mode like "SOURCE", "BINARY", etc.
	telemetryCollector *telemetry.Collector
	userConfigExists   bool        = false // userConfigExists tracks whether the user configuration has been initialized.
	telemetryFlushed   atomic.Bool         // 2-state flag for whether telemetry event is flushed or not.
	tfVersionFunc      = shell.TfVersion
)

var (
	annotation = make(map[string]string)
	rootCmd    = &cobra.Command{
		Use:   "gcluster",
		Short: "A blueprint and deployment engine for HPC clusters in GCP.",
		Long: `Google Cloud Cluster Toolkit is an open source tool that makes it easy to create and manage repeatable AI/ML and HPC clusters on Google Cloud.
Source code and documentation are available at: https://github.com/GoogleCloudPlatform/cluster-toolkit`,
		Run: func(cmd *cobra.Command, args []string) {
			if err := cmd.Help(); err != nil {
				logging.Fatal("cmd.Help function failed: %s", err)
			}
		},
		Version:     config.GetToolkitVersion(),
		Annotations: annotation,
	}
)

func init() {
	cobra.AddTemplateFunc("tfVersion", func() string {
		v, _ := tfVersionFunc()
		return v
	})
	addDependenciesFlags(rootCmd.PersistentFlags())
	addColorFlag(rootCmd.PersistentFlags())
	rootCmd.PersistentPreRun = func(cmd *cobra.Command, args []string) {
		initColor()
		initTelemetry(cmd, args)
	}

	cluster.OnTelemetryProjectResolved = setTelemetryProjectID
	job.OnTelemetryProjectResolved = setTelemetryProjectID

	rootCmd.AddCommand(cluster.ClusterCmd)
	rootCmd.AddCommand(job.JobCmd)
}

// Execute the root command
func Execute() error {
	mismatch, branch, hash, dir := checkGitHashMismatch()
	if mismatch {
		logging.Error("WARNING: gcluster binary was built from a different commit (%s/%s) than the current git branch in %s (%s/%s). You can rebuild the binary by running 'make'",
			GitBranch, GitCommitHash[0:7], dir, branch, hash[0:7])
	}

	if len(GitCommitInfo) > 0 {
		if len(GitTagVersion) == 0 {
			if GitIsOfficial == "true" {
				GitTagVersion = "(official binary distribution)"
			} else {
				GitTagVersion = "- not built from official release"
			}
		}
		if len(GitBranch) == 0 {
			GitBranch = "detached HEAD"
		}

		annotation["version"] = GitTagVersion
		annotation["branch"] = GitBranch
		annotation["commitInfo"] = GitCommitInfo
		tmpl := `gcluster version {{index .Annotations "version"}}
Built from '{{index .Annotations "branch"}}' branch.
Commit info: {{index .Annotations "commitInfo"}}
{{- with tfVersion}}
Terraform version: {{.}}
{{- end}}
`
		rootCmd.SetVersionTemplate(tmpl)
	}

	for _, child := range rootCmd.Commands() {
		wrapTelemetry(child)
	}

	// Runs in the background while the command runs; see update_notice.go.
	update := startDefaultUpdateCheck()

	executedCmd, err := rootCmd.ExecuteC()
	initFallbackTelemetryOnError(executedCmd, err)

	// Capture Error Code
	exitCode := 0
	if err != nil {
		exitCode = 1 // Default generic error code

		// Attempt to unwrap the specific exit code from the error
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		}
	}

	// Ensure telemetry is executed exactly once on normal exits to prevent recurrency
	if telemetryFlushed.CompareAndSwap(false, true) {
		if config.IsTelemetryEnabled() && userConfigExists {
			telemetryCollector.Execute(exitCode, err)
		}
	}

	// After telemetry, so the background fetch has had the most time.
	update.finish(os.Stderr, installedShareDir)

	return err
}

func initTelemetry(cmd *cobra.Command, args []string) {
	if err := config.InitUserConfig(); err == nil {
		telemetryCollector = telemetry.NewCollector(cmd, telemetryArgs(args), telemetryInstallationMode())
		userConfigExists = true

		// Register the fatal hook to flush telemetry on hard failures
		logging.FatalHook = func(exitCode int, e error) {
			// Ensure telemetry is executed exactly once to prevent re-entrancy and duplicates.
			if telemetryFlushed.CompareAndSwap(false, true) {
				if config.IsTelemetryEnabled() && telemetryCollector != nil {
					telemetryCollector.Execute(exitCode, e)
				}
			}
		}
	}
}

// telemetryInstallationMode returns telemetry.PIP when the running gcluster
// was installed with pip, uv or pipx (see installedShareDir), and the
// installation mode set at build time otherwise. The wheels reuse the release
// binaries, which are built as BINARY, so pip installs are detected here.
func telemetryInstallationMode() string {
	if installedShareDir() != "" {
		return telemetry.PIP
	}
	return InstallationMode
}

// telemetryArgs returns args with an example path like examples/hpc-slurm.yaml
// replaced by the file gcluster will use (see resolveBlueprintPath), so
// telemetry reads the same blueprint outside a checkout. It doesn't log;
// resolveBlueprintPath does that once. args itself is not changed.
func telemetryArgs(args []string) []string {
	if len(args) == 0 {
		return args
	}
	if _, err := os.Lstat(args[0]); err == nil {
		return args
	}
	found, ok := findExample(args[0])
	if !ok {
		return args
	}
	args = slices.Clone(args)
	args[0] = found
	return args
}

func initFallbackTelemetryOnError(executedCmd *cobra.Command, err error) {
	if err == nil || telemetryCollector != nil {
		return
	}
	if executedCmd == nil {
		executedCmd = rootCmd
	}
	if shouldSkipFallbackTelemetry(executedCmd) {
		return
	}
	initTelemetry(executedCmd, executedCmd.Flags().Args())
}

func shouldSkipFallbackTelemetry(cmd *cobra.Command) bool {
	name := cmd.Name()
	if name == "help" || strings.HasPrefix(name, "__complete") {
		return true
	}
	return cmd == telemetryCmd || cmd.Parent() == telemetryCmd
}

func setTelemetryMetadata(key, value string) {
	if telemetryCollector != nil {
		telemetryCollector.SetMetadata(key, value)
	}
}

func setTelemetryProjectID(projectID string) {
	if telemetryCollector != nil {
		telemetryCollector.SetProjectID(projectID)
	}
}

// wrapTelemetry recursively traverses the command tree and wraps any command
// that defines its own PersistentPreRun or PersistentPreRunE hook.
// This is necessary because Cobra does not execute a parent's PersistentPreRun
// if a child command overrides it. By wrapping these hooks, we ensure telemetry
// is correctly initialized across all subcommands, while still preserving their
// custom pre-run logic. Commands without their own hook will naturally inherit
// the wrapped hook of their closest parent.
func wrapTelemetry(cmd *cobra.Command) {
	if cmd.Annotations == nil {
		cmd.Annotations = make(map[string]string)
	}

	if cmd.Annotations["telemetry-wrapped"] != "true" {
		cmd.Annotations["telemetry-wrapped"] = "true"
		if cmd.PersistentPreRunE != nil {
			oldPreRunE := cmd.PersistentPreRunE
			cmd.PersistentPreRunE = func(c *cobra.Command, args []string) error {
				initTelemetry(c, args)
				return oldPreRunE(c, args)
			}
		} else if cmd.PersistentPreRun != nil {
			oldPreRun := cmd.PersistentPreRun
			cmd.PersistentPreRun = func(c *cobra.Command, args []string) {
				initTelemetry(c, args)
				oldPreRun(c, args)
			}
		}
	}

	for _, child := range cmd.Commands() {
		wrapTelemetry(child)
	}
}

// checkGitHashMismatch will compare the hash of the git repository vs the git
// hash the gcluster binary was compiled against, if the git repository if found and
// a mismatch is identified, then the function returns a positive bool along with
// the branch details, and false for all other cases.
func checkGitHashMismatch() (mismatch bool, branch, hash, dir string) {
	// binary does not contain build-time git info
	if len(GitCommitHash) == 0 {
		return false, "", "", ""
	}

	// could not find hpcToolkitRepo
	repo, dir, err := hpcToolkitRepo()
	if err != nil {
		return false, "", "", ""
	}

	// failed to open git
	head, err := repo.Head()
	if err != nil {
		return false, "", "", ""
	}

	// found hpc-toolkit git repo and hash does not match
	if GitCommitHash != head.Hash().String() {
		mismatch = true
		branch = head.Name().Short()
		hash = head.Hash().String()
		return
	}
	return false, "", "", ""
}

// hpcToolkitRepo will find the path of the directory containing the hpc-toolkit
// starting with the working directory and evaluating the parent directories until
// the toolkit repository is found. If the Cluster Toolkit repository is not found by
// traversing the path, then the executable directory is checked.
func hpcToolkitRepo() (repo *git.Repository, dir string, err error) {
	// first look in the working directory and it's parents until a git repo is
	// found. If it's the hpc-toolkit repo, return it.
	// repo := new(git.Repository)
	dir, err = os.Getwd()
	if err != nil {
		return nil, "", err
	}
	subdir := filepath.Dir(dir)
	o := git.PlainOpenOptions{DetectDotGit: true}
	repo, err = git.PlainOpenWithOptions(dir, &o)
	if err == nil && isHpcToolkitRepo(*repo) {
		return
	} else if err == nil && !isHpcToolkitRepo(*repo) {
		// found a repo that is not the hpc-toolkit repo. likely a submodule
		// or another git repo checked out under ./hpc-toolkit. Keep walking
		// the parents' path to find the hpc-toolkit repo until we hit root of
		// filesystem
		for dir != subdir {
			dir = filepath.Dir(dir)
			subdir = filepath.Dir(dir)
			repo, err = git.PlainOpen(dir)

			if err == nil && isHpcToolkitRepo(*repo) {
				return repo, dir, nil
			}
		}
	}

	// fall back to the executable's directory
	e, err := os.Executable()
	if err != nil {
		return nil, "", err
	}
	dir = filepath.Dir(e)

	repo, err = git.PlainOpen(dir)
	if err != nil {
		return nil, "", err
	}
	if isHpcToolkitRepo(*repo) {
		return repo, dir, nil
	}
	return nil, "", errors.New("gcluster executable found in a git repo other than the hpc-toolkit git repo")
}

// isHpcToolkitRepo will verify that the found git repository has a commit with
// the known hash of the initial commit of the Cluster Toolkit repository
func isHpcToolkitRepo(r git.Repository) bool {
	h := plumbing.NewHash(GitInitialHash)
	_, err := r.CommitObject(h)
	return err == nil
}

// Best effort to find the path of the executable
// Possible return values:
// * "gcluster" if the executable is in the PATH
// AND resolved path matches Args[0];
// * Args[0].
// If error occurs returns "gcluster"
func execPath() string {
	const nice string = "gcluster"
	args0 := os.Args[0]
	if args0 == nice { // trivial case
		// but it's important to terminate here to prevent
		// "simplification" of `gcluster` to `./gcluster`
		return nice
	}
	// Code below assumes that `args0` contains path to file, not a
	// executable name from PATH.

	{ // Find shortest & nicest form of args0
		cwd, err := os.Getwd()
		if err != nil {
			return nice
		}

		absPath, err := filepath.Abs(args0)
		if err != nil {
			return nice
		}

		relPath, err := filepath.Rel(cwd, absPath)
		if err != nil {
			return nice
		}
		if dir, _ := filepath.Split(relPath); dir == "" {
			// relPath is file in cwd, change "relPath" to "./relPath"
			relPath = fmt.Sprintf(".%c%s", filepath.Separator, relPath)
		}

		// Choose shortest path, tie goes to absolute path
		if len(relPath) < len(absPath) {
			args0 = relPath
		} else {
			args0 = absPath
		}
	}

	found, err := exec.LookPath("gcluster")
	if err != nil { // not found in PATH
		return args0
	}
	// see if found points to the same file as args0
	// can't use simple string comparison because of symlinks
	args0Info, err := os.Stat(args0)
	if err != nil {
		return nice
	}
	foundInfo, err := os.Stat(found)
	if err != nil {
		return nice
	}
	if os.SameFile(args0Info, foundInfo) {
		return nice
	}
	return args0
}

// checkErr is similar to cobra.CheckErr, but with renderError and logging.Fatal
// NOTE: this function uses empty YamlCtx, so if you have one, use renderError directly.
func checkErr(err error, ctx *config.YamlCtx) {
	if ctx == nil {
		ctx = &config.YamlCtx{}
	}
	if err != nil {
		logging.Fatal("%s", renderError(err, *ctx))
	}
}
