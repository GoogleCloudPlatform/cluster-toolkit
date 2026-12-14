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

// Binary gpu-health-recovery checks GPU health and recommends recovery steps.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"time"

	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/engine"
	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/plugin/api"
)

const usage = `usage: gpu-health-recovery run [--platform=<platform>] [--instance-name=<name>] [--zone=<zone>] [--project-number=<number>] [--cloud-config=<file>] [--resume-after-recovery=<action>] [--spec=<file>] [--state-dir=<dir>] [--plugin-dir=<dir>] [--log-dir=<dir>] [--verbose]`

// Plugin defaults; see the README.
const (
	defaultPluginDir = "/usr/lib/gpu-health-recovery/plugins"
	pluginTimeout    = 30 * time.Second
)

const (
	exitOK  = 0 // The run finished and wrote the report to stdout.
	exitErr = 1 // Usage error or internal error.
)

// GCE name formats for --instance-name, --zone and --project-number. Recovery
// plugins build gcloud commands from the instance name and zone and accept
// only these forms.
var (
	// gceNameRE matches an instance name or a bare zone (RFC 1035, 1-63 chars).
	gceNameRE = regexp.MustCompile(`^[a-z]([-a-z0-9]{0,61}[a-z0-9])?$`)
	// gceZonePathRE matches projects/<project>/zones/<zone>, the form the
	// metadata server returns for instance/zone.
	gceZonePathRE = regexp.MustCompile(`^projects/[a-z0-9-]{1,63}/zones/[a-z]([-a-z0-9]{0,61}[a-z0-9])?$`)
	// gceProjectNumberRE matches a project number, as the metadata server
	// returns for numeric-project-id.
	gceProjectNumberRE = regexp.MustCompile(`^[1-9][0-9]*$`)
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	// Stop catching signals after the first one, so a second one kills a stuck run.
	context.AfterFunc(ctx, stop)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

type runOptions struct {
	// platform is the --platform value, "" when the flag is omitted.
	platform string
	node     api.NodeIdentity
	// cloudConfig is the --cloud-config file (defaultCloudConfigPath when the
	// flag is omitted), and cloudConfigSet says whether the flag was given.
	cloudConfig         string
	cloudConfigSet      bool
	resumeAfterRecovery string
	spec                string
	stateDir            string
	pluginDir           string
	logDir              string
	verbose             bool
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	opts, ok := parseRunArgs(args, stderr)
	if !ok {
		return exitErr
	}

	level := slog.LevelInfo
	if opts.verbose {
		level = slog.LevelDebug
	}
	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: level}))

	// The cloud config and the metadata server come before engine.New, so
	// their errors leave <state-dir> untouched. Spec platform names are
	// lowercase, so GB200 means gb200.
	platform := strings.ToLower(opts.platform)
	cfg, err := loadCloudConfig(opts.cloudConfig, opts.cloudConfigSet, unresolvedLookupFlags(platform, opts.node))
	if err != nil {
		return fail(stdout, logger, err)
	}
	platform, node, err := resolveNodeIdentity(ctx, logger, cfg, platform, opts.node)
	if err != nil {
		return fail(stdout, logger, err)
	}
	opts.node = node

	// The project number is optional, so log it only when it is given.
	attrs := []any{"platform", platform, "instance_name", opts.node.InstanceName, "zone", opts.node.Zone}
	if opts.node.ProjectNumber != "" {
		attrs = append(attrs, "project_number", opts.node.ProjectNumber)
	}
	logger.Info("starting run", attrs...)

	// Recovery plugins: main's only involvement is Config.PluginDir and
	// Config.PluginTimeout below. main does not read the spec's
	// recoveryActionRegistry and does not check that any binary exists.
	//
	// The binding is the Recovery engine's: when engine.New constructs it,
	// NewRecovery resolves every recoveryActionRegistry entry against
	// <plugin-dir>/<name> with that action's args (so two actions sharing a
	// binary with different args are two adapters), and keeps the results
	// in a table keyed by action id for Execute. A binary that is missing,
	// not a regular file or not executable makes NewRecovery fail with one
	// ErrPluginUnavailable naming every such action and plugin, so
	// engine.New fails and this run exits 1 before any engine runs. Execute
	// later looks its action up in that table and never resolves at run
	// time.
	//
	// The plugin directory is required: an explicitly empty --plugin-dir=""
	// is passed through as is and NewRecovery rejects it with
	// ErrPluginUnavailable, so the run exits 1 like any directory that cannot
	// provide the plugins. Omitting the flag uses defaultPluginDir.
	o, err := engine.New(engine.Config{
		StateDir:            opts.stateDir,
		ResumeAfterRecovery: opts.resumeAfterRecovery,
		Logger:              logger,
		SpecPath:            opts.spec,
		TestPlugins:         engine.NewTestPluginDirResolver(opts.pluginDir, logger),
		Platform:            platform,
		Node:                opts.node,
		PluginDir:           opts.pluginDir,
		PluginTimeout:       pluginTimeout,
		LogDir:              opts.logDir,
	})
	if err != nil {
		return fail(stdout, logger, err)
	}
	report, err := o.Run(ctx)
	if err != nil {
		return fail(stdout, logger, err)
	}
	if err := printJSON(stdout, report); err != nil {
		logger.Error("writing report", "err", err)
		return exitErr
	}
	return exitOK
}

func parseRunArgs(args []string, stderr io.Writer) (runOptions, bool) {
	if len(args) == 0 {
		_, _ = fmt.Fprintln(stderr, usage)
		return runOptions{}, false
	}
	if args[0] != "run" {
		_, _ = fmt.Fprintf(stderr, "gpu-health-recovery: unknown command %q\n%s\n", args[0], usage)
		return runOptions{}, false
	}
	fs := flag.NewFlagSet("gpu-health-recovery run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var opts runOptions
	fs.StringVar(&opts.platform, "platform", "", "GPU platform, as named in the spec's metadata.targetPlatform (defaults to the Compute Engine machine type, mapped through --cloud-config)")
	fs.StringVar(&opts.node.InstanceName, "instance-name", "", "name of this instance, used in recovery commands (defaults to Compute Engine metadata server)")
	fs.StringVar(&opts.node.Zone, "zone", "", "zone of this instance, used in recovery commands (defaults to Compute Engine metadata server)")
	fs.StringVar(&opts.node.ProjectNumber, "project-number", "", "number of the Google Cloud project this instance is in (optional)")
	fs.StringVar(&opts.cloudConfig, "cloud-config", defaultCloudConfigPath, "Google-managed JSON `file` with the metadata server and machine-type platform map used when --platform, --instance-name, or --zone is omitted (not for hand edits; plugins ignore it)")
	fs.StringVar(&opts.resumeAfterRecovery, "resume-after-recovery", "", "continue the open journey after running the recommended step `action` (the action ID from the last report)")
	fs.StringVar(&opts.spec, "spec", "/etc/gpu-health-recovery/health_recovery_spec.yaml", "HealthRecoverySpec YAML file")
	fs.StringVar(&opts.stateDir, "state-dir", "/var/lib/gpu-health-recovery", "directory for the lock and journey history")
	fs.StringVar(&opts.pluginDir, "plugin-dir", defaultPluginDir, "directory holding the plugin binaries for each plugin registered under testRegistry and recoveryActionRegistry in the spec")
	fs.StringVar(&opts.logDir, "log-dir", engine.DefaultLogDir, "directory for journey logs handed to recovery plugins")
	fs.BoolVar(&opts.verbose, "verbose", false, "log debug details")
	if err := fs.Parse(args[1:]); err != nil {
		return runOptions{}, false
	}
	if fs.NArg() != 0 {
		_, _ = fmt.Fprintf(stderr, "gpu-health-recovery: unexpected argument %q\n%s\n", fs.Arg(0), usage)
		return runOptions{}, false
	}
	set := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		set[f.Name] = true
	})
	opts.cloudConfigSet = set["cloud-config"]
	if err := validateRunFlags(set, opts); err != nil {
		_, _ = fmt.Fprintf(stderr, "gpu-health-recovery: %v\n%s\n", err, usage)
		return runOptions{}, false
	}
	return opts, true
}

// validateRunFlags checks opts, given the names of the flags set on the
// command line. It reads no file and makes no network call.
func validateRunFlags(set map[string]bool, opts runOptions) error {
	// An empty value is a mistake, not the same as leaving the flag out.
	emptyErrors := []struct {
		name, value, msg string
	}{
		{"resume-after-recovery", opts.resumeAfterRecovery, "--resume-after-recovery needs an action"},
		{"project-number", opts.node.ProjectNumber, "--project-number needs a value"},
		{"instance-name", opts.node.InstanceName, "--instance-name needs a value"},
		{"zone", opts.node.Zone, "--zone needs a value"},
		{"cloud-config", opts.cloudConfig, "--cloud-config needs a value"},
		{"platform", opts.platform, "--platform needs a value"},
	}
	for _, f := range emptyErrors {
		if set[f.name] && f.value == "" {
			return errors.New(f.msg)
		}
	}
	return validateNodeIdentity(opts.node)
}

func validateNodeIdentity(node api.NodeIdentity) error {
	// The engine passes these through as is, so check them here.
	if node.InstanceName != "" && !gceNameRE.MatchString(node.InstanceName) {
		return fmt.Errorf("--instance-name %q is not a GCE instance name", node.InstanceName)
	}
	if node.Zone != "" && !gceNameRE.MatchString(node.Zone) && !gceZonePathRE.MatchString(node.Zone) {
		return fmt.Errorf("--zone %q is not a GCE zone (us-central1-a or projects/<project>/zones/<zone>)", node.Zone)
	}
	if node.ProjectNumber != "" && !gceProjectNumberRE.MatchString(node.ProjectNumber) {
		return fmt.Errorf("--project-number %q is not a project number", node.ProjectNumber)
	}
	return nil
}

// fail logs err, prints it to stdout, and returns exitErr.
func fail(stdout io.Writer, logger *slog.Logger, err error) int {
	logger.Error("health check did not complete", "err", err)
	// Print the error as JSON too, so scripts that read stdout still get JSON.
	if err := printJSON(stdout, map[string]string{"error": err.Error()}); err != nil {
		logger.Error("writing error", "err", err)
	}
	return exitErr
}

// printJSON prints the report or error as indented JSON.
func printJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}
