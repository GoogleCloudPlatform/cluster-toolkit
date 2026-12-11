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

// Binary dsx-hv-plugin is the NV-HV test plugin of gpu-health-recovery. It
// runs NVIDIA health-validation and writes one test-plugin response envelope,
// holding a response or an error, to stdout.
package main

import (
	"context"
	"os"

	"community/goog-gpu-health-recovery/gpu-health-recovery/spec/plugin/dsx_hv/pkg/dsxhv"
)

// pluginVersion is stamped at build time via linker -X.
var pluginVersion = dsxhv.DefaultPluginVersion

func main() {
	code := dsxhv.Run(context.Background(), dsxhv.Options{
		Args:          os.Args[1:],
		Stdin:         os.Stdin,
		Stdout:        os.Stdout,
		Stderr:        os.Stderr,
		PluginVersion: pluginVersion,
	})
	os.Exit(code)
}
