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

package runner

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/plugin/api"
)

// TestPluginDirResolver resolves a test plugin name to the binary of that
// name in Dir. It is the resolver production uses.
type TestPluginDirResolver struct {
	// Dir is the plugin directory. It may be relative; Resolve makes the
	// plugin path absolute.
	Dir string
	// Logger is passed on to every plugin Resolve returns.
	Logger *slog.Logger
}

var _ api.TestPluginResolver = (*TestPluginDirResolver)(nil)

// Resolve returns a TestExecPlugin for the absolute path of <Dir>/<name>. It
// returns an error that names the plugin if Dir is empty, name contains a
// slash, or that path is missing, not a regular file, or not executable.
func (d *TestPluginDirResolver) Resolve(name string) (api.TestPlugin, error) {
	// An empty Dir would otherwise resolve to the working directory.
	if d == nil || d.Dir == "" {
		return nil, fmt.Errorf("test plugin %q: no plugin directory set", name)
	}
	if strings.Contains(name, "/") {
		return nil, fmt.Errorf("test plugin %q: name must not contain a slash", name)
	}
	dir, err := filepath.Abs(d.Dir)
	if err != nil {
		return nil, fmt.Errorf("test plugin %q: %v", name, err)
	}
	path := filepath.Join(dir, name)
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("test plugin %q: %v", name, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("test plugin %q: %s is not a regular file", name, path)
	}
	if info.Mode().Perm()&0o111 == 0 {
		return nil, fmt.Errorf("test plugin %q: %s is not executable", name, path)
	}
	return &TestExecPlugin{Path: path, Logger: d.Logger}, nil
}
