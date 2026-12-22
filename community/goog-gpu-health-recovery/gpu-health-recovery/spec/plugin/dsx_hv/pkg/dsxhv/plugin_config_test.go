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

package dsxhv

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeExecutable(t *testing.T, dir, name string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"), mode); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
	return p
}

func TestResolvePluginConfigPathFollowsSymlinks(t *testing.T) {
	realDir := t.TempDir()
	realBin := writeExecutable(t, realDir, "dsx-hv-plugin", 0o755)
	linkDir := t.TempDir()
	linkBin := filepath.Join(linkDir, "dsx-hv-plugin-link")
	if err := os.Symlink(realBin, linkBin); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	got, err := resolvePluginConfigPath(linkBin)
	if err != nil {
		t.Fatalf("resolvePluginConfigPath(%q) error = %v", linkBin, err)
	}
	wantDir, err := filepath.EvalSymlinks(realDir)
	if err != nil {
		t.Fatalf("EvalSymlinks(%q): %v", realDir, err)
	}
	want := filepath.Join(wantDir, pluginConfigName)
	if got != want {
		t.Errorf("resolvePluginConfigPath(%q) = %q, want %q", linkBin, got, want)
	}
}

func TestLoadPluginConfigValid(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, pluginConfigName)
	const wantPath = "/usr/local/bin/health-validation"
	if err := os.WriteFile(cfg, []byte(fmt.Sprintf(`{"health_validation_path":%q}`, wantPath)), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	got, err := loadPluginConfig(cfg)
	if err != nil {
		t.Fatalf("loadPluginConfig() error = %v", err)
	}
	if got != wantPath {
		t.Errorf("loadPluginConfig() = %q, want %q", got, wantPath)
	}
}

func writePluginConfigFile(t *testing.T, dir, content string) string {
	t.Helper()
	p := filepath.Join(dir, pluginConfigName)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	return p
}

func TestLoadPluginConfigInvalid(t *testing.T) {
	for _, tc := range []struct {
		name    string
		setup   func(t *testing.T, dir string) string
		wantSub string
	}{
		{
			name: "missing file",
			setup: func(t *testing.T, dir string) string {
				return filepath.Join(dir, "missing.json")
			},
			wantSub: "invalid plugin config:",
		},
		{
			name: "unreadable file",
			setup: func(t *testing.T, dir string) string {
				if os.Geteuid() == 0 {
					t.Skip("root can read mode 0000 files")
				}
				p := filepath.Join(dir, pluginConfigName)
				if err := os.WriteFile(p, []byte(`{"health_validation_path":"/bin/true"}`), 0o000); err != nil {
					t.Fatalf("write: %v", err)
				}
				t.Cleanup(func() { _ = os.Chmod(p, 0o644) })
				return p
			},
			wantSub: "invalid plugin config:",
		},
		{
			name: "invalid JSON",
			setup: func(t *testing.T, dir string) string {
				return writePluginConfigFile(t, dir, "{not json")
			},
			wantSub: "invalid plugin config:",
		},
		{
			name: "null JSON",
			setup: func(t *testing.T, dir string) string {
				return writePluginConfigFile(t, dir, "null")
			},
			wantSub: "invalid plugin config:",
		},
		{
			name: "oversized config",
			setup: func(t *testing.T, dir string) string {
				big := `{"health_validation_path":"/` + strings.Repeat("a", maxPluginConfigBytes) + `"}`
				return writePluginConfigFile(t, dir, big)
			},
			wantSub: "invalid plugin config: config file larger than 64 KiB",
		},
		{
			name: "missing health_validation_path",
			setup: func(t *testing.T, dir string) string {
				return writePluginConfigFile(t, dir, `{}`)
			},
			wantSub: "invalid plugin config: missing health_validation_path",
		},
		{
			name: "empty health_validation_path",
			setup: func(t *testing.T, dir string) string {
				return writePluginConfigFile(t, dir, `{"health_validation_path":""}`)
			},
			wantSub: "invalid plugin config: health_validation_path is empty",
		},
		{
			name: "non-string health_validation_path",
			setup: func(t *testing.T, dir string) string {
				return writePluginConfigFile(t, dir, `{"health_validation_path":123}`)
			},
			wantSub: "invalid plugin config: health_validation_path must be a string",
		},
		{
			name: "relative health_validation_path",
			setup: func(t *testing.T, dir string) string {
				return writePluginConfigFile(t, dir, `{"health_validation_path":"./health-validation"}`)
			},
			wantSub: "invalid plugin config: health_validation_path must be an absolute path",
		},
		{
			name: "unknown field",
			setup: func(t *testing.T, dir string) string {
				return writePluginConfigFile(t, dir, `{"health_validation_path":"/bin/true","extra":1}`)
			},
			wantSub: `invalid plugin config: unknown field "extra"`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := tc.setup(t, t.TempDir())
			got, err := loadPluginConfig(path)
			if err == nil {
				t.Fatalf("loadPluginConfig() = %q, want error containing %q", got, tc.wantSub)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Errorf("loadPluginConfig() error = %q, want substring %q", err.Error(), tc.wantSub)
			}
			checkBounded(t, err.Error())
		})
	}
}

func TestVerifyHealthValidationBinary(t *testing.T) {
	dir := t.TempDir()
	good := writeExecutable(t, dir, "health-validation", 0o755)
	if err := verifyHealthValidationBinary(good); err != nil {
		t.Errorf("verifyHealthValidationBinary(%q) = %v, want nil", good, err)
	}

	goodLink := filepath.Join(dir, "health-validation-link")
	if err := os.Symlink(good, goodLink); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if err := verifyHealthValidationBinary(goodLink); err != nil {
		t.Errorf("verifyHealthValidationBinary(symlink) = %v, want nil", err)
	}

	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, d string) string
	}{
		{
			name: "missing",
			setup: func(t *testing.T, d string) string {
				return filepath.Join(d, "missing")
			},
		},
		{
			name: "not executable",
			setup: func(t *testing.T, d string) string {
				return writeExecutable(t, d, "noexec", 0o644)
			},
		},
		{
			name: "directory",
			setup: func(t *testing.T, d string) string {
				p := filepath.Join(d, "subdir")
				if err := os.Mkdir(p, 0o755); err != nil {
					t.Fatalf("mkdir: %v", err)
				}
				return p
			},
		},
		{
			name: "dangling symlink",
			setup: func(t *testing.T, d string) string {
				p := filepath.Join(d, "dangling")
				if err := os.Symlink(filepath.Join(d, "gone"), p); err != nil {
					t.Fatalf("symlink: %v", err)
				}
				return p
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := tc.setup(t, t.TempDir())
			err := verifyHealthValidationBinary(p)
			want := fmt.Sprintf("health-validation binary not found at %s", p)
			if err == nil || err.Error() != want {
				t.Errorf("verifyHealthValidationBinary(%q) = %v, want %q", p, err, want)
			}
		})
	}
}
