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

// Binary gce-emergent-maintenance-plugin is the GCE Emergent Maintenance (EM) plugin of
// gpu-health-recovery. The engine runs it with exactly one argument, check or
// execute, writes one request envelope as JSON to its stdin, and reads one
// envelope as JSON from its stdout, with a response or an error. Its settings
// come from the optional plugin config, gce-emergent-maintenance-plugin.config.json next to
// the binary.
package main

import (
	"context"
	"os"

	"community/goog-gpu-health-recovery/gpu-health-recovery/spec/plugin/gce_emergent_maintenance/pkg/gceemergentmaintenance"
)

func main() {
	// The plugin installs no signal handlers and never cancels ctx: a signal
	// from the engine's timeout terminates the process, which then writes
	// nothing further to stdout.
	os.Exit(gceemergentmaintenance.Run(context.Background(), os.Args[1:], gceemergentmaintenance.Env{
		Stdin:  os.Stdin,
		Stdout: os.Stdout,
		Stderr: os.Stderr,
	}))
}
