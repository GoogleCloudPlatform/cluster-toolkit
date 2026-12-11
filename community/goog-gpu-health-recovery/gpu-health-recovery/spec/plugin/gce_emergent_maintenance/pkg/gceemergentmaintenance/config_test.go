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

package gceemergentmaintenance

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestLoadPluginConfig_Success(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    pluginConfig
	}{
		{
			name:    "all_keys",
			content: `{"metadata_host":"127.0.0.1:8080","em_file_path":"/tmp/em.json"}`,
			want:    pluginConfig{metadataHost: "127.0.0.1:8080", emFilePath: "/tmp/em.json"},
		},
		{
			name:    "empty_object",
			content: `{}`,
			want:    pluginConfig{},
		},
		{
			name:    "only_metadata_host",
			content: `{"metadata_host":"127.0.0.1:8080"}`,
			want:    pluginConfig{metadataHost: "127.0.0.1:8080"},
		},
		{
			name:    "only_em_file_path",
			content: `{"em_file_path":"/tmp/em.json"}`,
			want:    pluginConfig{emFilePath: "/tmp/em.json"},
		},
		{
			name:    "empty_values",
			content: `{"metadata_host":"","em_file_path":""}`,
			want:    pluginConfig{},
		},
		{
			name:    "pretty_printed",
			content: "\n{\n  \"metadata_host\": \"127.0.0.1:8080\",\n  \"em_file_path\": \"/tmp/em.json\"\n}\n",
			want:    pluginConfig{metadataHost: "127.0.0.1:8080", emFilePath: "/tmp/em.json"},
		},
		{
			name:    "values_are_not_validated",
			content: `{"metadata_host":"https://169.254.169.254/","em_file_path":" "}`,
			want:    pluginConfig{metadataHost: "https://169.254.169.254/", emFilePath: " "},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := Env{ConfigPath: writeConfigFile(t, tc.content)}

			got, err := loadPluginConfig(env)

			if err != nil {
				t.Fatalf("loadPluginConfig() of %q failed: %v", tc.content, err)
			}
			if diff := cmp.Diff(tc.want, got, cmp.AllowUnexported(pluginConfig{})); diff != "" {
				t.Errorf("loadPluginConfig() of %q mismatch (-want +got):\n%s", tc.content, diff)
			}
		})
	}
}

func TestLoadPluginConfig_MissingFileMeansDefaults(t *testing.T) {
	tests := []struct {
		name string
		path func(t *testing.T) string
	}{
		{name: "missing_file", path: noConfig},
		{
			name: "missing_directory",
			path: func(t *testing.T) string {
				return filepath.Join(t.TempDir(), "missing", "gce-emergent-maintenance-plugin.config.json")
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := loadPluginConfig(Env{ConfigPath: tc.path(t)})

			if err != nil {
				t.Fatalf("loadPluginConfig() failed: %v", err)
			}
			if got != (pluginConfig{}) {
				t.Errorf("loadPluginConfig() = %+v, want every setting empty", got)
			}
		})
	}
}

func TestLoadPluginConfig_FollowsSymlinks(t *testing.T) {
	target := writeConfigFile(t, `{"metadata_host":"127.0.0.1:8080"}`)
	link := noConfig(t)
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("os.Symlink failed: %v", err)
	}

	got, err := loadPluginConfig(Env{ConfigPath: link})

	if err != nil {
		t.Fatalf("loadPluginConfig() failed: %v", err)
	}
	if want := (pluginConfig{metadataHost: "127.0.0.1:8080"}); got != want {
		t.Errorf("loadPluginConfig() = %+v, want %+v", got, want)
	}
}

func TestLoadPluginConfig_InvalidContent(t *testing.T) {
	tests := []struct {
		name    string
		content string
		// wantDetail is a part of the error after "invalid plugin config: ".
		wantDetail string
	}{
		// Not exactly one JSON object.
		{name: "empty_file", content: ``, wantDetail: "unexpected end of JSON input"},
		{name: "whitespace_only", content: " \n", wantDetail: "unexpected end of JSON input"},
		{name: "not_json", content: `metadata_host=127.0.0.1`, wantDetail: "invalid character"},
		{name: "truncated", content: `{"metadata_host":"127.0.0.1"`, wantDetail: "unexpected end of JSON input"},
		{name: "array", content: `[]`, wantDetail: "not a JSON object"},
		{name: "string", content: `"127.0.0.1"`, wantDetail: "not a JSON object"},
		{name: "null", content: `null`, wantDetail: "not a JSON object"},
		{name: "two_objects", content: `{}{}`, wantDetail: "unexpected data after the JSON object"},
		{name: "trailing_junk", content: `{} junk`, wantDetail: "unexpected data after the JSON object"},
		{name: "utf8_byte_order_mark", content: "\xef\xbb\xbf{}", wantDetail: "invalid character"},
		{name: "invalid_utf8", content: "{\"em_file_path\":\"/tmp/\xff.json\"}", wantDetail: "not valid UTF-8"},
		{name: "larger_than_one_mib", content: `{}` + strings.Repeat(" ", oneMiB), wantDetail: "larger than 1048576 bytes"},

		// Keys.
		{name: "duplicate_key", content: `{"metadata_host":"a","metadata_host":"a"}`, wantDetail: `duplicate key "metadata_host"`},
		{name: "unknown_key", content: `{"metadata_host":"127.0.0.1:8080","extra":"1"}`, wantDetail: `unknown key "extra"`},
		{name: "key_of_another_case", content: `{"Metadata_Host":"127.0.0.1:8080"}`, wantDetail: `unknown key "Metadata_Host"`},
		{name: "camel_case_key", content: `{"emFilePath":"/tmp/em.json"}`, wantDetail: `unknown key "emFilePath"`},
		{name: "unknown_key_with_non_string_value", content: `{"extra":1}`, wantDetail: `unknown key "extra"`},

		// Values.
		{name: "number_value", content: `{"metadata_host":8080}`, wantDetail: `metadata_host must be a JSON string, got 8080`},
		{name: "null_value", content: `{"em_file_path":null}`, wantDetail: `em_file_path must be a JSON string, got null`},
		{name: "boolean_value", content: `{"em_file_path":true}`, wantDetail: `em_file_path must be a JSON string, got true`},
		{name: "object_value", content: `{"metadata_host":{"host":"127.0.0.1"}}`, wantDetail: `metadata_host must be a JSON string, got {"host":"127.0.0.1"}`},
		{name: "array_value", content: `{"em_file_path":["/tmp/em.json"]}`, wantDetail: `em_file_path must be a JSON string, got ["/tmp/em.json"]`},
		{name: "first_invalid_key_in_sorted_order", content: `{"metadata_host":1,"em_file_path":2}`, wantDetail: `em_file_path must be a JSON string, got 2`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := Env{ConfigPath: writeConfigFile(t, tc.content)}

			got, err := loadPluginConfig(env)

			if err == nil {
				t.Fatalf("loadPluginConfig() of %.200q = %+v, want an error", tc.content, got)
			}
			if !strings.HasPrefix(err.Error(), "invalid plugin config: ") {
				t.Errorf("loadPluginConfig() of %.200q error = %q, want the prefix %q", tc.content, err, "invalid plugin config: ")
			}
			if !strings.Contains(err.Error(), tc.wantDetail) {
				t.Errorf("loadPluginConfig() of %.200q error = %q, want it to contain %q", tc.content, err, tc.wantDetail)
			}
			if got != (pluginConfig{}) {
				t.Errorf("loadPluginConfig() of %.200q = %+v with an error, want every setting empty", tc.content, got)
			}
		})
	}
}

func TestLoadPluginConfig_UnreadablePaths(t *testing.T) {
	tests := []struct {
		name string
		// path prepares the file system and returns the config path.
		path func(t *testing.T) string
		// wantDetail is a part of the error after "invalid plugin config: ".
		wantDetail string
	}{
		{
			name:       "directory",
			path:       func(t *testing.T) string { return t.TempDir() },
			wantDetail: "not a regular file",
		},
		{
			name: "broken_symlink",
			path: func(t *testing.T) string {
				link := noConfig(t)
				if err := os.Symlink(filepath.Join(t.TempDir(), "missing.json"), link); err != nil {
					t.Fatalf("os.Symlink failed: %v", err)
				}
				return link
			},
			wantDetail: "no such file or directory",
		},
		{
			name: "symlink_to_directory",
			path: func(t *testing.T) string {
				link := noConfig(t)
				if err := os.Symlink(t.TempDir(), link); err != nil {
					t.Fatalf("os.Symlink failed: %v", err)
				}
				return link
			},
			wantDetail: "not a regular file",
		},
		{
			name: "fifo_without_writer",
			path: func(t *testing.T) string {
				fifo := noConfig(t)
				if err := syscall.Mkfifo(fifo, 0o600); err != nil {
					t.Fatalf("syscall.Mkfifo failed: %v", err)
				}
				return fifo
			},
			wantDetail: "not a regular file",
		},
		{
			name: "parent_is_a_file",
			path: func(t *testing.T) string {
				return filepath.Join(writeTempFile(t, `{}`), "gce-emergent-maintenance-plugin.config.json")
			},
			wantDetail: "not a directory",
		},
		{
			name: "no_read_permission",
			path: func(t *testing.T) string {
				if os.Getuid() == 0 {
					t.Skip("root can read a file whatever its permissions")
				}
				path := writeConfigFile(t, `{}`)
				if err := os.Chmod(path, 0); err != nil {
					t.Fatalf("os.Chmod failed: %v", err)
				}
				return path
			},
			wantDetail: "permission denied",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := tc.path(t)

			got, err := loadPluginConfig(Env{ConfigPath: path})

			if err == nil {
				t.Fatalf("loadPluginConfig() of %s = %+v, want an error", path, got)
			}
			if !strings.HasPrefix(err.Error(), "invalid plugin config: ") {
				t.Errorf("loadPluginConfig() of %s error = %q, want the prefix %q", path, err, "invalid plugin config: ")
			}
			if !strings.Contains(err.Error(), tc.wantDetail) {
				t.Errorf("loadPluginConfig() of %s error = %q, want it to contain %q", path, err, tc.wantDetail)
			}
		})
	}
}

func TestEnvPluginConfigPath_Explicit(t *testing.T) {
	env := Env{ConfigPath: "/opt/plugins/custom.json"}

	got, err := env.pluginConfigPath()

	if err != nil {
		t.Fatalf("pluginConfigPath() failed: %v", err)
	}
	if got != "/opt/plugins/custom.json" {
		t.Errorf("pluginConfigPath() = %q, want %q", got, "/opt/plugins/custom.json")
	}
}

func TestEnvPluginConfigPath_DefaultsToTheExecutableDirectory(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable failed: %v", err)
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		t.Fatalf("filepath.EvalSymlinks(%q) failed: %v", exe, err)
	}

	got, err := Env{}.pluginConfigPath()

	if err != nil {
		t.Fatalf("pluginConfigPath() failed: %v", err)
	}
	if want := filepath.Join(filepath.Dir(exe), "gce-emergent-maintenance-plugin.config.json"); got != want {
		t.Errorf("pluginConfigPath() = %q, want %q", got, want)
	}
}

func TestRunCheck_InvalidPluginConfig(t *testing.T) {
	tests := []struct {
		name  string
		stdin string
		// wantRawOutput names the source the valid request selected.
		wantRawOutput string
	}{
		{name: "mds_request", stdin: requestMDS, wantRawOutput: rawOutputEmptyMDS},
		{name: "default_source", stdin: checkEnvelope(`{"test_id":"emergent-maintenance-check","params":{}}`), wantRawOutput: rawOutputEmptyMDS},
		{name: "file_request", stdin: requestFile, wantRawOutput: rawOutputEmptyFile},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mds := startFakeMDS(t, respond(http.StatusOK, payloadEmergentPending))
			// The settings are usable; only the unknown key is wrong.
			cfg := writeConfig(t, map[string]string{
				"metadata_host": mds.host(),
				"em_file_path":  writeTempFile(t, `{"upcoming_maintenance":"NONE"}`),
				"extra":         "1",
			})

			got := runPlugin(context.Background(), []string{"check"}, tc.stdin, cfg)

			assertError(t, got, testPluginError{
				Reason:    `invalid plugin config: unknown key "extra"`,
				RawOutput: tc.wantRawOutput,
			})
			if n := mds.requestCount(); n != 0 {
				t.Errorf("check sent %d metadata requests, want 0", n)
			}
			if got.stderr != "" {
				t.Errorf("check wrote %q to stderr, want nothing: a configuration error is not retried", got.stderr)
			}
		})
	}
}

// TestRunCheck_InvalidRequestIsReportedBeforeInvalidPluginConfig checks that
// the plugin config is read only once the arguments and the request are
// valid.
func TestRunCheck_InvalidRequestIsReportedBeforeInvalidPluginConfig(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		stdin      string
		wantReason string
	}{
		{
			name:       "unsupported_subcommand",
			args:       []string{"foo"},
			stdin:      requestMDS,
			wantReason: `unsupported subcommand "foo", want "check" or "execute"`,
		},
		{
			name:       "undecodable_request",
			args:       []string{"check"},
			stdin:      `[]`,
			wantReason: `decoding request: envelope must be a JSON object, got []`,
		},
		{
			name:       "unsupported_test_id",
			args:       []string{"check"},
			stdin:      checkEnvelope(`{"test_id":"foo","params":{"source":"file"}}`),
			wantReason: `unsupported test_id "foo", want "emergent-maintenance-check"`,
		},
		{
			name:       "unsupported_source",
			args:       []string{"check"},
			stdin:      checkEnvelope(`{"test_id":"emergent-maintenance-check","params":{"source":"gke-k8s-api"}}`),
			wantReason: `unsupported params["source"] "gke-k8s-api", want "mds" or "file"`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := writeConfigFile(t, `not json`)

			got := runPlugin(context.Background(), tc.args, tc.stdin, cfg)

			assertError(t, got, testPluginError{
				Reason:    tc.wantReason,
				RawOutput: rawOutputEmptyMDS,
			})
		})
	}
}
