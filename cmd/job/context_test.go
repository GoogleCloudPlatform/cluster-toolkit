// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package job

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestGclusterStateFilePath(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("HOME", tempDir)
	t.Setenv("USERPROFILE", tempDir)

	// Pre-create state dir with looser permissions to verify it gets tightened to 0700.
	stateDir := filepath.Join(tempDir, stateDirName)
	if err := os.MkdirAll(stateDir, 0755); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{contextFileName, stateFileName} {
		path, err := gclusterStateFilePath(name)
		if err != nil {
			t.Fatalf("gclusterStateFilePath(%q) error = %v", name, err)
		}
		want := filepath.Join(stateDir, name)
		if path != want {
			t.Errorf("gclusterStateFilePath(%q) = %q, want %q", name, path, want)
		}
		if !strings.HasSuffix(path, string(filepath.Separator)+name) {
			t.Errorf("gclusterStateFilePath(%q) = %q, want suffix %q", name, path, name)
		}
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(stateDir)
		if err != nil {
			t.Fatalf("os.Stat(%q) error = %v", stateDir, err)
		}
		if got := info.Mode().Perm(); got != 0700 {
			t.Errorf("state dir perm = %#o, want 0700", got)
		}
	}

	for _, bad := range []string{"", ".", "..", "../secret.json", "sub/file.json", `sub\file.json`} {
		if got, err := gclusterStateFilePath(bad); err == nil {
			t.Errorf("gclusterStateFilePath(%q) = %q, want error", bad, got)
		}
	}
}

func TestSaveContext(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "context-save-test")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tempDir)

	t.Setenv("HOME", tempDir)

	ctx := cliContext{
		ProjectID:   "test-project",
		ClusterName: "test-cluster",
		Location:    "us-central1-a",
	}

	if err := saveContext(ctx); err != nil {
		t.Fatalf("saveContext() error = %v", err)
	}

	stateDir := filepath.Join(tempDir, stateDirName)
	filePath := filepath.Join(stateDir, contextFileName)

	info, err := os.Stat(filePath)
	if err != nil {
		t.Fatalf("os.Stat(%s) failed: %v", filePath, err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Errorf("context file perm = %#o, want 0600", info.Mode().Perm())
	}

	data, err := os.ReadFile(filePath)
	if err != nil {
		t.Fatalf("failed to read created context file: %v", err)
	}

	var savedCtx cliContext
	if err := json.Unmarshal(data, &savedCtx); err != nil {
		t.Fatalf("failed to unmarshal saved context: %v", err)
	}

	if savedCtx != ctx {
		t.Errorf("saved context = %+v, want %+v", savedCtx, ctx)
	}
}

func TestSaveContext_TightensExistingPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file modes not enforced on Windows")
	}
	tempDir := t.TempDir()
	t.Setenv("HOME", tempDir)
	t.Setenv("USERPROFILE", tempDir)

	stateDir := filepath.Join(tempDir, stateDirName)
	if err := os.MkdirAll(stateDir, 0755); err != nil {
		t.Fatal(err)
	}
	filePath := filepath.Join(stateDir, contextFileName)
	if err := os.WriteFile(filePath, []byte(`{}`), 0644); err != nil {
		t.Fatal(err)
	}

	if err := saveContext(cliContext{ProjectID: "test-project"}); err != nil {
		t.Fatalf("saveContext() error = %v", err)
	}
	info, err := os.Stat(filePath)
	if err != nil {
		t.Fatalf("os.Stat(%s) failed: %v", filePath, err)
	}
	if got := info.Mode().Perm(); got != 0600 {
		t.Errorf("re-saved context file perm = %#o, want 0600", got)
	}
}

func TestLoadContext_Success(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "context-load-test")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tempDir)

	t.Setenv("HOME", tempDir)

	stateDir := filepath.Join(tempDir, stateDirName)
	if err := os.MkdirAll(stateDir, 0755); err != nil {
		t.Fatal(err)
	}
	filePath := filepath.Join(stateDir, contextFileName)

	ctx := cliContext{
		ProjectID:   "test-project",
		ClusterName: "test-cluster",
		Location:    "us-central1-a",
	}
	data, _ := json.Marshal(ctx)
	if err := os.WriteFile(filePath, data, 0644); err != nil {
		t.Fatal(err)
	}

	loaded, err := loadContext()
	if err != nil {
		t.Fatalf("LoadContext() error = %v", err)
	}
	if loaded != ctx {
		t.Errorf("LoadContext() = %+v, want %+v", loaded, ctx)
	}
}

func TestLoadContext_NotExist(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "context-load-notexist-test")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tempDir)

	t.Setenv("HOME", tempDir)

	loaded, err := loadContext()
	if err != nil {
		t.Fatalf("LoadContext() error = %v", err)
	}
	expected := cliContext{}
	if loaded != expected {
		t.Errorf("LoadContext() = %+v, want %+v", loaded, expected)
	}
}

func TestLoadContext_CorruptFile(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "context-load-corrupt-test")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tempDir)

	t.Setenv("HOME", tempDir)

	stateDir := filepath.Join(tempDir, stateDirName)
	if err := os.MkdirAll(stateDir, 0755); err != nil {
		t.Fatal(err)
	}
	filePath := filepath.Join(stateDir, contextFileName)

	if err := os.WriteFile(filePath, []byte("invalid-json"), 0644); err != nil {
		t.Fatal(err)
	}

	loaded, err := loadContext()
	if err == nil || !strings.Contains(err.Error(), "gcluster job config unset all") {
		t.Fatalf("LoadContext() = %v, expected error mentioning 'gcluster job config unset all'", err)
	}
	expected := cliContext{}
	if loaded != expected {
		t.Errorf("LoadContext() = %+v, want %+v", loaded, expected)
	}
}
