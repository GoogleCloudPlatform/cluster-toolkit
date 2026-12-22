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

// Binary gce-report-faulty-plugin is the report-host-as-faulty recovery plugin of
// gpu-health-recovery. The Recovery engine runs it without arguments, writes
// one request envelope as JSON to its stdin, and reads one JSON envelope from
// its stdout: the gcloud command that reports the host as faulty, or an error.
package main

import (
	"os"

	"community/goog-gpu-health-recovery/gpu-health-recovery/spec/plugin/gce_report_faulty/pkg/gcereportfaulty"
)

func main() {
	// The plugin installs no signal handlers: a signal from the engine's
	// timeout terminates the process, which then writes nothing further to
	// stdout.
	os.Exit(gcereportfaulty.Run(os.Args[1:], gcereportfaulty.Env{
		Stdin:  os.Stdin,
		Stdout: os.Stdout,
		Stderr: os.Stderr,
	}))
}
