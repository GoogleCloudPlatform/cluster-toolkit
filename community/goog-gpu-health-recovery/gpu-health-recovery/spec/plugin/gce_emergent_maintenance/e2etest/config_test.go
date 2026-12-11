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

// Tests for the plugin config, gce-emergent-maintenance-plugin.config.json.
//
// The tests in the other files run with a valid plugin config. The tests
// here are about the file itself: invalid content, where the plugin looks for
// the file, and values that `check` doesn't use. A file-mode request with no
// em_file_path, or with no config file at all, is tested in
// ingestion_test.go.

package e2etest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"community/goog-gpu-health-recovery/gpu-health-recovery/spec/plugin/gce_emergent_maintenance/e2etest/fakemds"
)

// stageInvalidConfig stages the plugin with content as its plugin config
// file and returns the plugin binary's path. In content, {addr} stands for
// the address of mds and {file} for the path of a new file-mode fixture that
// holds t1EmergentPending, so a plugin that accepts the content and carries
// on is caught by what it reports.
func stageInvalidConfig(t *testing.T, content string, mds *fakemds.Server) string {
	t.Helper()
	file := writeEMFile(t, fileWrapper(t1EmergentPending))
	bin := stagePlugin(t, nil)
	writePluginConfig(t, filepath.Dir(bin), strings.NewReplacer("{addr}", mds.Addr(), "{file}", file).Replace(content))
	return bin
}

// TestInvalidPluginConfig checks both mds and file modes against invalid
// config file contents: a config file that exists but is not exactly one JSON
// object of known keys with string values is a TestPluginError, with no HTTP
// request. raw_output names the source the valid request asked for, and holds
// no payload.
func TestInvalidPluginConfig(t *testing.T) {
	t.Parallel()
	modes := []struct {
		name       string
		stdin      string
		wantSource string
	}{
		{name: "mds", stdin: reqValidMDS, wantSource: "mds"},
		{name: "file", stdin: reqValidFile, wantSource: "file"},
	}
	tests := []struct {
		name    string
		content string
	}{
		{name: "empty_file", content: ""},
		{name: "not_json", content: "metadata_host={addr}"},
		{name: "truncated_json", content: `{"metadata_host":"{addr}","em_file_path":"{file}"`},
		{name: "two_objects", content: `{"metadata_host":"{addr}","em_file_path":"{file}"}{}`},
		{name: "trailing_junk", content: `{"metadata_host":"{addr}","em_file_path":"{file}"}junk`},
		{name: "utf8_bom", content: "\xef\xbb\xbf" + `{"metadata_host":"{addr}","em_file_path":"{file}"}`},
		{name: "array", content: `["{addr}","{file}"]`},
		{name: "string", content: `"{addr}"`},
		{name: "null", content: "null"},
		{name: "duplicate_key", content: `{"metadata_host":"{addr}","metadata_host":"{addr}","em_file_path":"{file}"}`},
		{name: "unknown_key", content: `{"metadata_host":"{addr}","em_file_path":"{file}","extra":"1"}`},
		{name: "camel_case_key", content: `{"metadataHost":"{addr}","em_file_path":"{file}"}`},
		{name: "wrong_case_key", content: `{"Metadata_Host":"{addr}","em_file_path":"{file}"}`},
		{name: "number_value", content: `{"metadata_host":1,"em_file_path":"{file}"}`},
		{name: "bool_value", content: `{"metadata_host":"{addr}","em_file_path":true}`},
		{name: "null_value", content: `{"metadata_host":null,"em_file_path":"{file}"}`},
		{name: "array_value", content: `{"metadata_host":["{addr}"],"em_file_path":"{file}"}`},
		{name: "object_value", content: `{"metadata_host":"{addr}","em_file_path":{"path":"{file}"}}`},
	}
	for _, mode := range modes {
		for _, tc := range tests {
			t.Run(mode.name+"_"+tc.name, func(t *testing.T) {
				t.Parallel()
				mds := startMDS(t, fakemds.Step{Body: t2ScheduledPending})
				bin := stageInvalidConfig(t, tc.content, mds)

				r := runPlugin(t, invocation{args: []string{"check"}, stdin: mode.stdin, bin: bin})

				wantReasonContains(t, r, "invalid plugin config: ")
				wantRawOutput(t, r, mode.wantSource, "")
				wantRequests(t, mds, 0)
			})
		}
	}
}

// TestUnreadablePluginConfig checks both mds and file modes when the config
// path exists but can't be read (mode 0000 file, directory, or broken
// symlink): it is an error rather than being treated as a missing file, which
// would silently give the defaults.
func TestUnreadablePluginConfig(t *testing.T) {
	t.Parallel()
	modes := []struct {
		name       string
		stdin      string
		wantSource string
	}{
		{name: "mds", stdin: reqValidMDS, wantSource: "mds"},
		{name: "file", stdin: reqValidFile, wantSource: "file"},
	}
	kinds := []struct {
		name  string
		stage func(t *testing.T, mds *fakemds.Server) string
	}{
		{
			name: "unreadable_file",
			stage: func(t *testing.T, mds *fakemds.Server) string {
				if os.Geteuid() == 0 {
					t.Skip("root can read a mode 0000 file")
				}
				bin := stagePlugin(t, map[string]string{
					metadataHostKey: mds.Addr(),
					emFilePathKey:   writeEMFile(t, fileWrapper(t1EmergentPending)),
				})
				path := filepath.Join(filepath.Dir(bin), pluginConfigName)
				if err := os.Chmod(path, 0o000); err != nil {
					t.Fatalf("chmod %s: %v", path, err)
				}
				return bin
			},
		},
		{
			name: "directory",
			stage: func(t *testing.T, _ *fakemds.Server) string {
				bin := stagePlugin(t, nil)
				path := filepath.Join(filepath.Dir(bin), pluginConfigName)
				if err := os.Mkdir(path, 0o755); err != nil {
					t.Fatalf("mkdir %s: %v", path, err)
				}
				return bin
			},
		},
		{
			name: "broken_symlink",
			stage: func(t *testing.T, _ *fakemds.Server) string {
				bin := stagePlugin(t, nil)
				dir := filepath.Dir(bin)
				path := filepath.Join(dir, pluginConfigName)
				if err := os.Symlink(filepath.Join(dir, "missing.json"), path); err != nil {
					t.Fatalf("symlink %s: %v", path, err)
				}
				return bin
			},
		},
	}
	for _, mode := range modes {
		for _, kind := range kinds {
			t.Run(mode.name+"_"+kind.name, func(t *testing.T) {
				t.Parallel()
				mds := startMDS(t, fakemds.Step{Body: t2ScheduledPending})
				bin := kind.stage(t, mds)

				r := runPlugin(t, invocation{args: []string{"check"}, stdin: mode.stdin, bin: bin})

				wantReasonContains(t, r, "invalid plugin config: ")
				wantRawOutput(t, r, mode.wantSource, "")
				wantRequests(t, mds, 0)
			})
		}
	}
}

// TestRequestValidatedBeforeInvalidPluginConfig checks that CLI arguments
// and the request are validated before reading an invalid config file, so an
// invalid invocation fails with the CLI/request validation error and
// raw_output names source "mds".
func TestRequestValidatedBeforeInvalidPluginConfig(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		args       []string
		stdin      string
		wantReason string
	}{
		{
			name:       "unsupported_subcommand",
			args:       []string{"foo"},
			stdin:      reqValidMDS,
			wantReason: `unsupported subcommand "foo"`,
		},
		{
			name:       "malformed_stdin",
			args:       []string{"check"},
			stdin:      `{bad`,
			wantReason: "decoding request: ",
		},
		{
			name:       "mds_mode_bad_test_id",
			args:       []string{"check"},
			stdin:      requestEnvelope(`{"test_id":"foo","params":{"source":"mds"}}`),
			wantReason: "unsupported test_id",
		},
		{
			name:       "file_mode_bad_test_id",
			args:       []string{"check"},
			stdin:      requestEnvelope(`{"test_id":"foo","params":{"source":"file"}}`),
			wantReason: "unsupported test_id",
		},
		{
			name:       "unsupported_source",
			args:       []string{"check"},
			stdin:      requestWithSource(t, "gke-k8s-api"),
			wantReason: `unsupported params["source"]`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mds := startMDS(t, fakemds.Step{Body: t1EmergentPending})
			bin := stageInvalidConfig(t, `{"metadata_host":"{addr}","em_file_path":"{file}"`, mds)

			r := runPlugin(t, invocation{args: tc.args, stdin: tc.stdin, bin: bin})

			wantReasonContains(t, r, tc.wantReason)
			wantRejectedWithoutQuery(t, r, mds)
		})
	}
}

// TestPluginConfigNextToExecutable checks that the plugin reads the config
// in the directory of its own executable, with symlinks followed. It is
// started through a differently named symlink in another directory, which is
// also the working directory and holds a decoy config; a decoy named after
// the symlink also sits next to the target binary.
func TestPluginConfigNextToExecutable(t *testing.T) {
	t.Parallel()
	configured := startMDS(t, fakemds.Step{Body: t1EmergentPending})
	decoy := startMDS(t, fakemds.Step{Body: t2ScheduledPending})
	bin := stagePlugin(t, map[string]string{metadataHostKey: configured.Addr()})
	const linkName = pluginName + "-link"
	linkDir := t.TempDir()
	link := filepath.Join(linkDir, linkName)
	if err := os.Symlink(bin, link); err != nil {
		t.Fatalf("symlink %s: %v", link, err)
	}
	decoyCfg := configJSON(t, map[string]string{metadataHostKey: decoy.Addr()})
	writePluginConfig(t, linkDir, decoyCfg)
	for _, dir := range []string{filepath.Dir(bin), linkDir} {
		path := filepath.Join(dir, linkName+".config.json")
		if err := os.WriteFile(path, []byte(decoyCfg), 0o444); err != nil {
			t.Fatalf("write decoy %s: %v", path, err)
		}
	}

	r := runPlugin(t, invocation{args: []string{"check"}, stdin: reqValidMDS, dir: linkDir, bin: link})

	wantValues(t, r, t1Values)
	wantRequests(t, configured, 1)
	wantRequests(t, decoy, 0)
}

// TestEmptyMetadataHostInFileMode checks that an empty metadata_host means
// the default and is not an invalid plugin config. File mode keeps the run
// hermetic, because it never queries the default host.
func TestEmptyMetadataHostInFileMode(t *testing.T) {
	t.Parallel()
	path := writeEMFile(t, fileWrapper(t1EmergentPending))

	r := runPlugin(t, invocation{
		args:   []string{"check"},
		stdin:  reqValidFile,
		config: map[string]string{metadataHostKey: "", emFilePathKey: path},
	})

	wantValues(t, r, t1Values)
	wantSource(t, r, "file")
}
