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
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/plugin/api"
)

var _ api.RecoveryPluginResolver = (*RecoveryPluginDirResolver)(nil)

// RecoveryPluginDirResolver is the production api.RecoveryPluginResolver: a
// ref's Name is a file name under Dir, never a path, and resolves to a
// RecoveryExecPlugin for <Dir>/<name> run with the ref's Args. Resolve checks
// the file exists, is regular and is executable, so the Recovery engine,
// which resolves every registered action at construction, reports a missing
// or unusable plugin before a journey starts rather than when the step is
// due. The resulting Path is always absolute (Dir is made absolute first),
// so the adapter never falls back to a $PATH lookup. Dir, Timeout, Env and
// Logger are per resolver and the same for every plugin; Args is per call,
// so two refs with the same Name and different Args give two adapters on the
// same file.
type RecoveryPluginDirResolver struct {
	// Dir is the plugin directory, e.g. /usr/lib/gpu-health-recovery/plugins.
	Dir string
	// Timeout, Env and Logger are copied to every RecoveryExecPlugin; see RecoveryExecPlugin.
	Timeout time.Duration
	Env     []string
	Logger  *slog.Logger
}

// Resolve implements api.RecoveryPluginResolver.
func (d *RecoveryPluginDirResolver) Resolve(ref api.RecoveryPluginRef) (api.RecoveryPlugin, error) {
	if d == nil || d.Dir == "" {
		return nil, errors.New("no plugin directory")
	}
	name := ref.Name
	if name == "" {
		return nil, errors.New("plugin name is empty")
	}
	if strings.ContainsAny(name, `/\`) || name == "." || name == ".." {
		return nil, fmt.Errorf("plugin name %q must be a file name, not a path", name)
	}
	// Make Dir absolute before joining. With a relative Dir such as ".",
	// filepath.Join would yield a bare name with no separator, and
	// exec.Command would then look it up on $PATH instead of running the
	// file that was just checked; an absolute path also survives a later
	// working-directory change.
	dir, err := filepath.Abs(d.Dir)
	if err != nil {
		return nil, fmt.Errorf("plugin directory %q: %w", d.Dir, err)
	}
	path := filepath.Join(dir, name)
	info, err := os.Stat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, fmt.Errorf("binary %s not found", path)
	case err != nil:
		return nil, err
	case !info.Mode().IsRegular():
		return nil, fmt.Errorf("%s is not a regular file", path)
	case info.Mode().Perm()&0o111 == 0:
		return nil, fmt.Errorf("%s is not executable", path)
	}
	return &RecoveryExecPlugin{Path: path, Args: slices.Clone(ref.Args), Timeout: d.Timeout, Env: d.Env, Logger: d.Logger}, nil
}
