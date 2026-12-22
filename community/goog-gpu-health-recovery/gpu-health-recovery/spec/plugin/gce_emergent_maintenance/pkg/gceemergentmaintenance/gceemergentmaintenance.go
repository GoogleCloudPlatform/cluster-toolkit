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

// Package gceemergentmaintenance implements gce-emergent-maintenance-plugin, the GCE Emergent Maintenance (EM)
// plugin of gpu-health-recovery.
//
// One executable serves two plugins, selected by its first CLI argument:
//
//   - check is the EM test plugin. It reads the instance's upcoming-maintenance
//     metadata and reports whether emergent host maintenance is pending.
//   - execute is the Customer-Triggered Maintenance (CTM) recovery plugin. It
//     formats the gcloud command that triggers the pending maintenance, for
//     the instance its request names. It never runs the command, and it does
//     no file or network I/O.
//
// The check subcommand only collects and normalizes the signal. The Detection
// Engine decides from the HealthRecoverySpec whether the node needs
// intervention, so the plugin never encodes node health in its exit code.
package gceemergentmaintenance

import (
	"context"
	"fmt"
	"io"
	"strings"
)

// pluginName is the name of the executable, which the engine runs from its
// plugins directory.
const pluginName = "gce-emergent-maintenance-plugin"

// Subcommands. The binary takes exactly one CLI argument.
const (
	// subcommandCheck selects the EM test plugin (testRegistry[].args).
	subcommandCheck = "check"
	// subcommandExecute selects the CTM recovery plugin
	// (recoveryActionRegistry[].args).
	subcommandExecute = "execute"
)

// Env is the process state one plugin run reads and writes. The plugin must
// not depend on anything else in the process, such as the working directory.
type Env struct {
	// Stdin holds exactly one request envelope, a JSON document.
	Stdin io.Reader
	// Stdout receives exactly one envelope, a JSON document, and nothing
	// else.
	Stdout io.Writer
	// Stderr receives free-form logs. The engine never parses them, but two
	// contents are required: the failure reason of every attempt that is
	// retried, and the name of every ignored params or parameters key.
	Stderr io.Writer
	// ConfigPath is the path of the plugin config file, which need not
	// exist. Empty means configFileName in the directory of the running
	// executable, with symlinks resolved. Only the check subcommand reads the
	// file.
	ConfigPath string
}

// Run runs gce-emergent-maintenance-plugin and returns the process exit code. args are the CLI
// arguments without the binary name.
//
// Run takes exactly one argument, check or execute. Anything else (no
// argument, an unrecognized first argument, or an extra argument) is never
// retried: Run reads no request, writes one error envelope to env.Stdout and
// returns exitError. The reason of the error quotes all arguments joined by
// single spaces, "" when there are none.
//
// The first argument selects the plugin and with it the body of the error. An
// extra argument after execute is an error envelope of the recovery plugin.
// Every other case, in which the first argument is check or selects no plugin,
// is an error envelope of the test plugin, whose error also holds raw_output.
// A caller that expects a recovery plugin reads the reason from it all the
// same: both envelopes carry schema_version "v1" and error.reason.
//
// Run never cancels ctx itself and installs no signal handlers.
func Run(ctx context.Context, args []string, env Env) int {
	reason := fmt.Sprintf("unsupported subcommand %q, want %q or %q", strings.Join(args, " "), subcommandCheck, subcommandExecute)
	switch {
	case len(args) == 1 && args[0] == subcommandCheck:
		return runCheck(ctx, env)
	case len(args) == 1 && args[0] == subcommandExecute:
		return runExecute(env)
	case len(args) > 1 && args[0] == subcommandExecute:
		return writeRecoveryError(env, reason)
	}
	return writeError(env, newError(reason, sourceMDS, ""))
}
