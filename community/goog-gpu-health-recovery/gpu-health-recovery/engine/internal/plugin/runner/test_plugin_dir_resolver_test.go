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
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/plugin/api"

	"github.com/google/go-cmp/cmp"
)

func TestTestPluginDirResolverResolve(t *testing.T) {
	// Every case resolves against the same plugin directory, which is also
	// the working directory. Symlinks in the temporary path are resolved
	// first, so the directory has only one absolute path.
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolving the temporary directory: %v", err)
	}
	dir := filepath.Join(root, "plugins")
	if err := os.MkdirAll(filepath.Join(dir, "a-dir"), 0o755); err != nil {
		t.Fatalf("making the plugin directory: %v", err)
	}
	for name, mode := range map[string]os.FileMode{"fake-node": 0o755, "a-dir/fake-node": 0o755, "not-executable": 0o644} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"), mode); err != nil {
			t.Fatalf("writing %s: %v", name, err)
		}
	}
	t.Chdir(dir)
	logger := slog.New(slog.DiscardHandler)

	for _, tc := range []struct {
		name     string
		dir      string
		plugin   string
		wantPath string // empty means an error
	}{
		{name: "executable", dir: dir, plugin: "fake-node", wantPath: filepath.Join(dir, "fake-node")},
		{name: "relative_dir", dir: filepath.Join("..", "plugins"), plugin: "fake-node", wantPath: filepath.Join(dir, "fake-node")},
		{name: "missing", dir: dir, plugin: "no-such-plugin"},
		{name: "directory", dir: dir, plugin: "a-dir"},
		{name: "not_executable", dir: dir, plugin: "not-executable"},
		{name: "name_with_slash", dir: dir, plugin: "a-dir/fake-node"},
		// The working directory holds an executable fake-node.
		{name: "empty_dir", dir: "", plugin: "fake-node"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &TestPluginDirResolver{Dir: tc.dir, Logger: logger}
			got, err := r.Resolve(tc.plugin)

			var want api.TestPlugin
			if tc.wantPath != "" {
				want = &TestExecPlugin{Path: tc.wantPath, Logger: logger}
			}
			sameLogger := cmp.Comparer(func(a, b *slog.Logger) bool { return a == b })
			if diff := cmp.Diff(want, got, sameLogger); diff != "" {
				t.Errorf("Resolve(%q) with Dir %q plugin diff (-want +got):\n%s", tc.plugin, tc.dir, diff)
			}
			if wantErr := tc.wantPath == ""; (err != nil) != wantErr {
				t.Errorf("Resolve(%q) with Dir %q error = %v, want an error: %t", tc.plugin, tc.dir, err, wantErr)
			}
			// The doc comment promises an error that names the plugin.
			if err != nil && !strings.Contains(err.Error(), tc.plugin) {
				t.Errorf("Resolve(%q) with Dir %q error = %v, want one that names the plugin", tc.plugin, tc.dir, err)
			}
			if want := (TestPluginDirResolver{Dir: tc.dir, Logger: logger}); *r != want {
				t.Errorf("Resolve(%q) left the resolver as %+v, want %+v, as before", tc.plugin, *r, want)
			}
		})
	}
}
