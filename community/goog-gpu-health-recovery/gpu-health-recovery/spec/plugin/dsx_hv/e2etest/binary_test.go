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

//go:build linux

// Plugin config and health-validation binary resolution tests.

package runnertest

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// TestPluginConfigInvalid verifies that a missing, unreadable, invalid-JSON,
// or malformed dsx-hv-plugin.config.json fails fast with "invalid plugin
// config: ...", exit 1, and no retry.
func TestPluginConfigInvalid(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		opts func(t *testing.T, f *fakeHV) runOpts
	}{
		{
			name: "missing config",
			opts: func(t *testing.T, f *fakeHV) runOpts {
				return runOpts{stdin: request(), omitConfig: true}
			},
		},
		{
			name: "unreadable config",
			opts: func(t *testing.T, f *fakeHV) runOpts {
				return runOpts{stdin: request(), hv: f, unreadableConfig: true}
			},
		},
		{
			name: "invalid JSON config",
			opts: func(t *testing.T, f *fakeHV) runOpts {
				return runOpts{stdin: request(), configJSON: []byte("{not json")}
			},
		},
		{
			name: "missing health_validation_path",
			opts: func(t *testing.T, f *fakeHV) runOpts {
				return runOpts{stdin: request(), configJSON: []byte(`{}`)}
			},
		},
		{
			name: "empty health_validation_path",
			opts: func(t *testing.T, f *fakeHV) runOpts {
				return runOpts{stdin: request(), configJSON: []byte(`{"health_validation_path":""}`)}
			},
		},
		{
			name: "non-string health_validation_path",
			opts: func(t *testing.T, f *fakeHV) runOpts {
				return runOpts{stdin: request(), configJSON: []byte(`{"health_validation_path":123}`)}
			},
		},
		{
			name: "relative health_validation_path",
			opts: func(t *testing.T, f *fakeHV) runOpts {
				return runOpts{stdin: request(), configJSON: []byte(`{"health_validation_path":"./health-validation"}`)}
			},
		},
		{
			name: "unknown config field",
			opts: func(t *testing.T, f *fakeHV) runOpts {
				return runOpts{stdin: request(), configJSON: []byte(fmt.Sprintf(`{"health_validation_path":%q,"extra":1}`, f.path))}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if tc.name == "unreadable config" && os.Geteuid() == 0 {
				t.Skip("root can read mode 0000 files")
			}
			f := healthyHV(t)
			r := runPlugin(t, tc.opts(t, f))
			e := wantError(t, r)
			wantReasonContains(t, e, "invalid plugin config:")
			if n := len(f.calls()); n != 0 {
				t.Errorf("health-validation called %d times, want 0", n)
			}
			if r.elapsed >= backoff {
				t.Errorf("plugin took %v, want no retry", r.elapsed)
			}
			wantNodeVerdictNull(t, r)
			if r.raw.ToolInfo.CatalogVersion != "" || r.raw.ToolInfo.BinaryVersion != "" {
				t.Errorf("tool_info = %+v, want empty catalog_version and binary_version", r.raw.ToolInfo)
			}
		})
	}
}

// TestCheckConfigMissing verifies that the plugin reports the missing
// check config and exits with code 1 without starting health-validation.
func TestCheckConfigMissing(t *testing.T) {
	t.Parallel()
	f := healthyHV(t)
	plugin := stagePlugin(t, runOpts{hv: f, omitCheckConfig: true})
	r := runPlugin(t, runOpts{bin: plugin, stdin: request()})
	e := wantError(t, r)
	path := filepath.Join(filepath.Dir(plugin), checkConfigName)
	if want := "health-validation config not found at " + path + ": stat: " + syscall.ENOENT.Error(); e.Reason != want {
		t.Errorf("reason = %q, want %q", e.Reason, want)
	}
	if n := len(f.calls()); n != 0 {
		t.Errorf("health-validation called %d times, want 0", n)
	}
	if r.elapsed >= backoff {
		t.Errorf("plugin took %v, want no retry", r.elapsed)
	}
	wantNodeVerdictNull(t, r)
	if r.raw.ToolInfo.CatalogVersion != "" || r.raw.ToolInfo.BinaryVersion != "" {
		t.Errorf("tool_info = %+v, want empty catalog_version and binary_version", r.raw.ToolInfo)
	}
}

// TestBinaryUnusable verifies that a configured health_validation_path that is
// missing, not executable, a directory, or a dangling symlink returns an error
// envelope with exit 1, no retry, and an empty raw_output wrapper.
func TestBinaryUnusable(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		setup func(t *testing.T) string
	}{
		{
			name:  "missing",
			setup: func(t *testing.T) string { return filepath.Join(t.TempDir(), "health-validation") },
		},
		{
			name: "not executable",
			setup: func(t *testing.T) string {
				f := healthyHV(t)
				if err := os.Chmod(f.path, 0o644); err != nil {
					t.Fatalf("chmod: %v", err)
				}
				return f.path
			},
		},
		{
			name: "directory",
			setup: func(t *testing.T) string {
				p := filepath.Join(t.TempDir(), "health-validation")
				if err := os.Mkdir(p, 0o755); err != nil {
					t.Fatalf("mkdir: %v", err)
				}
				return p
			},
		},
		{
			name: "dangling symlink",
			setup: func(t *testing.T) string {
				dir := t.TempDir()
				p := filepath.Join(dir, "health-validation")
				if err := os.Symlink(filepath.Join(dir, "gone"), p); err != nil {
					t.Fatalf("symlink: %v", err)
				}
				return p
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := tc.setup(t)
			r := runPlugin(t, runOpts{stdin: request(), hvPath: path})
			e := wantError(t, r)
			if want := fmt.Sprintf("health-validation binary not found at %s", path); e.Reason != want {
				t.Errorf("reason = %q, want %q", e.Reason, want)
			}
			if r.elapsed >= backoff {
				t.Errorf("plugin took %v, want no retry (a retry adds a 5s backoff)", r.elapsed)
			}
			// The raw_output wrapper is still valid and empty.
			wantNodeVerdictNull(t, r)
			if r.raw.ToolInfo.CatalogVersion != "" || r.raw.ToolInfo.BinaryVersion != "" {
				t.Errorf("tool_info = %+v, want empty catalog_version and binary_version", r.raw.ToolInfo)
			}
		})
	}
}

// TestBinaryNotFromPATHOrEnv verifies that a health-validation binary earlier
// on $PATH or set in an env var (e.g. NVHV_HEALTH_VALIDATION_PATH) is ignored;
// only dsx-hv-plugin.config.json next to the plugin binary is used.
func TestBinaryNotFromPATHOrEnv(t *testing.T) {
	t.Parallel()
	configured := healthyHV(t)
	decoy := installFakeHV(t, "decoy")
	decoy.attempts(decoy.out(readTestdata(t, allFailFixture), 1))
	r := runPlugin(t, runOpts{
		stdin: request(),
		hv:    configured,
		env: []string{
			"PATH=" + decoy.dir + string(os.PathListSeparator) + os.Getenv("PATH"),
			hvPathEnv + "=" + decoy.path,
		},
	})
	wantResponse(t, r)
	if n := len(decoy.calls()); n != 0 {
		t.Errorf("decoy health-validation on $PATH / %s was called %d times, want 0", hvPathEnv, n)
	}
	configured.wantRuns(t, 1)
	if r.raw.ToolInfo.CatalogVersion != fixtureCatalogVersion {
		t.Errorf("catalog_version = %q, want %q (from the configured binary)", r.raw.ToolInfo.CatalogVersion, fixtureCatalogVersion)
	}
}

// TestBinarySymlinkResolution verifies that when the plugin is invoked via a
// symlink in another directory from a separate cwd, it follows the symlink to
// read dsx-hv-plugin.config.json next to the target plugin executable.
func TestBinarySymlinkResolution(t *testing.T) {
	t.Parallel()
	f := healthyHV(t)
	targetBin := stagePlugin(t, runOpts{hv: f})
	linkDir := filepath.Join(t.TempDir(), "links")
	if err := os.MkdirAll(linkDir, 0o755); err != nil {
		t.Fatalf("mkdir linkDir: %v", err)
	}
	symlinkBin := filepath.Join(linkDir, "dsx-hv-plugin-link")
	if err := os.Symlink(targetBin, symlinkBin); err != nil {
		t.Fatalf("symlink plugin: %v", err)
	}
	r := runPlugin(t, runOpts{
		bin:   symlinkBin,
		stdin: request(),
		dir:   t.TempDir(),
	})
	wantResponse(t, r)
	f.wantRuns(t, 1)
}
