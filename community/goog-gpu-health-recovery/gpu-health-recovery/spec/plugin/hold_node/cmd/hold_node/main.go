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

// Binary hold-node-plugin is the hold-node recovery plugin of gpu-health-recovery. The caller
// runs it with no arguments, writes one request envelope as JSON to its stdin,
// and reads one JSON envelope from its stdout: the instruction to keep the
// node drained and out of service, as a message and as a command that prints
// it, or an error.
package main

import (
	"os"

	"community/goog-gpu-health-recovery/gpu-health-recovery/spec/plugin/hold_node/pkg/holdnode"
)

func main() {
	// The plugin installs no signal handlers: a signal terminates the
	// process, which then writes nothing further to stdout.
	os.Exit(holdnode.Run(os.Args[1:], holdnode.Env{
		Stdin:  os.Stdin,
		Stdout: os.Stdout,
		Stderr: os.Stderr,
	}))
}
