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

// These tests make FIFOs, symlinks and unreadable files.
//go:build linux

package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestMain points defaultCloudConfigPath at a path where nothing exists, so
// no test reads /etc/gpu-health-recovery/cloud_config.json on the host that
// runs it.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "cloud-config-test-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "os.MkdirTemp() = %v\n", err)
		os.Exit(1)
	}
	defaultCloudConfigPath = filepath.Join(dir, "missing", "cloud_config.json")
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// setDefaultCloudConfigPath points defaultCloudConfigPath at path until the
// test ends. Tests that call it must not run in parallel.
func setDefaultCloudConfigPath(t *testing.T, path string) {
	t.Helper()
	old := defaultCloudConfigPath
	defaultCloudConfigPath = path
	t.Cleanup(func() { defaultCloudConfigPath = old })
}

// writeTestFile writes content to a file named name in a new temporary
// directory and returns its path.
func writeTestFile(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("os.WriteFile(%s) = %v", path, err)
	}
	return path
}

// cloudConfigJSON returns a cloud config that sets metadata_host to host.
func cloudConfigJSON(t *testing.T, host string) []byte {
	t.Helper()
	data, err := json.Marshal(map[string]string{"metadata_host": host})
	if err != nil {
		t.Fatalf("json.Marshal(metadata_host %q) = %v", host, err)
	}
	return data
}

// writeCloudConfig writes a cloud config that sets metadata_host to host and
// returns its path.
func writeCloudConfig(t *testing.T, host string) string {
	t.Helper()
	return writeTestFile(t, "cloud_config.json", string(cloudConfigJSON(t, host)))
}

// writeInvalidCloudConfig writes a cloud config whose metadata_host has a
// scheme other than http and returns its path.
func writeInvalidCloudConfig(t *testing.T) string {
	t.Helper()
	return writeTestFile(t, "cloud_config.json", `{"metadata_host": "https://169.254.169.254"}`)
}

// platformCloudConfigJSON returns a cloud config that sets metadata_host to
// host and machine_type_platforms to testMachineTypePlatforms.
func platformCloudConfigJSON(t *testing.T, host string) []byte {
	t.Helper()
	data, err := json.Marshal(map[string]any{"metadata_host": host, "machine_type_platforms": testMachineTypePlatforms})
	if err != nil {
		t.Fatalf("json.Marshal(metadata_host %q and machine_type_platforms) = %v", host, err)
	}
	return data
}

// writePlatformCloudConfig writes platformCloudConfigJSON(host) and returns
// its path.
func writePlatformCloudConfig(t *testing.T, host string) string {
	t.Helper()
	return writeTestFile(t, "cloud_config.json", string(platformCloudConfigJSON(t, host)))
}

// writeBadPlatformsCloudConfig writes a cloud config whose metadata_host is
// valid but whose machine_type_platforms has a trailing-hyphen key, and
// returns its path.
func writeBadPlatformsCloudConfig(t *testing.T) string {
	t.Helper()
	return writeTestFile(t, "cloud_config.json", `{"metadata_host": "127.0.0.1:8080", "machine_type_platforms": {"a4x-highgpu-": "gb200"}}`)
}

// symlinkTo makes a symlink to target in a new temporary directory and
// returns the symlink's path.
func symlinkTo(t *testing.T, target string) string {
	t.Helper()
	link := filepath.Join(t.TempDir(), "cloud_config.json")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("os.Symlink(%s, %s) = %v", target, link, err)
	}
	return link
}

// brokenSymlink returns the path of a symlink to a file that does not exist.
func brokenSymlink(t *testing.T) string {
	t.Helper()
	return symlinkTo(t, filepath.Join(t.TempDir(), "missing.json"))
}

// symlinkLoop returns the path of a symlink that resolves back to itself.
func symlinkLoop(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	for _, link := range [][2]string{{b, a}, {a, b}} {
		if err := os.Symlink(link[0], link[1]); err != nil {
			t.Fatalf("os.Symlink(%s, %s) = %v", link[0], link[1], err)
		}
	}
	return a
}

// makeFIFO makes a FIFO that no process writes to and returns its path.
func makeFIFO(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cloud_config.json")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatalf("syscall.Mkfifo(%s) = %v", path, err)
	}
	return path
}

// configMapCloudConfig lays out a cloud config that sets metadata_host to host
// the way a Kubernetes ConfigMap volume does, cloud_config.json ->
// ..data/cloud_config.json and ..data -> a timestamped directory holding the
// file, and returns the path of the top symlink.
func configMapCloudConfig(t *testing.T, host string) string {
	t.Helper()
	dir := t.TempDir()
	const stamped = "..2026_12_08_00_00_00.000000000"
	if err := os.Mkdir(filepath.Join(dir, stamped), 0o755); err != nil {
		t.Fatalf("os.Mkdir(%s) = %v", stamped, err)
	}
	if err := os.WriteFile(filepath.Join(dir, stamped, "cloud_config.json"), cloudConfigJSON(t, host), 0o644); err != nil {
		t.Fatalf("os.WriteFile(%s/cloud_config.json) = %v", stamped, err)
	}
	links := [][2]string{
		{stamped, filepath.Join(dir, "..data")},
		{filepath.Join("..data", "cloud_config.json"), filepath.Join(dir, "cloud_config.json")},
	}
	for _, link := range links {
		if err := os.Symlink(link[0], link[1]); err != nil {
			t.Fatalf("os.Symlink(%s, %s) = %v", link[0], link[1], err)
		}
	}
	return links[1][1]
}

// paddedCloudConfig returns a valid cloud config of exactly size bytes that
// sets metadata_host to 127.0.0.1:8080.
func paddedCloudConfig(size int) string {
	const obj = `{"metadata_host": "127.0.0.1:8080"}`
	return obj + strings.Repeat(" ", size-len(obj))
}

// loadCloudConfigWithin calls loadCloudConfig and fails the test if it does
// not return within 10s, as it would not if opening a FIFO blocked.
func loadCloudConfigWithin(t *testing.T, path string, explicit bool, unresolved []string) (cloudConfig, error) {
	t.Helper()
	type result struct {
		cfg cloudConfig
		err error
	}
	done := make(chan result, 1)
	go func() {
		cfg, err := loadCloudConfig(path, explicit, unresolved)
		done <- result{cfg, err}
	}()
	select {
	case r := <-done:
		return r.cfg, r.err
	case <-time.After(10 * time.Second):
		t.Fatalf("loadCloudConfig(%q, %t, %q) did not return within 10s", path, explicit, unresolved)
		return cloudConfig{}, nil
	}
}

// checkCloudConfigError checks that err is the error of the cloud config at
// path: "invalid cloud config: ", the quoted path, a reason that contains
// wantReason, and "; pass <hint>" at the end exactly when hint is not "".
// The error must hold no raw control characters.
func checkCloudConfigError(t *testing.T, err error, path, wantReason, hint string) {
	t.Helper()
	if err == nil {
		t.Fatalf("loading the cloud config %q succeeded, want an error containing %q", path, wantReason)
	}
	msg := err.Error()
	if want := "invalid cloud config: " + strconv.Quote(path) + ": "; !strings.HasPrefix(msg, want) {
		t.Errorf("error = %q, want it to start with %q", msg, want)
	}
	if !strings.Contains(msg, wantReason) {
		t.Errorf("error = %q, want it to contain %q", msg, wantReason)
	}
	switch suffix := "; pass " + hint; {
	case hint != "" && !strings.HasSuffix(msg, suffix):
		t.Errorf("error = %q, want it to end with %q", msg, suffix)
	case hint == "" && strings.Contains(msg, "; pass"):
		t.Errorf("error = %q, want no \"; pass\" hint", msg)
	}
	if strings.ContainsAny(msg, "\x00\n\r\x1b") {
		t.Errorf("error = %q holds raw control characters", msg)
	}
}

func TestParseMetadataHost_Success(t *testing.T) {
	tests := []struct {
		value string
		want  string
	}{
		{"", "169.254.169.254"},
		{"169.254.169.254", "169.254.169.254"},
		{"127.0.0.1:8080", "127.0.0.1:8080"},
		{"http://127.0.0.1:8080", "127.0.0.1:8080"},
		{"http://metadata.google.internal", "metadata.google.internal"},
		{"my_host-1.example:65535", "my_host-1.example:65535"},
		{"[::1]", "[::1]"},
		{"[::1]:8080", "[::1]:8080"},
		{"http://[::1]:8080", "[::1]:8080"},
		{"[2001:db8::1]:80", "[2001:db8::1]:80"},
	}
	for _, tc := range tests {
		got, err := parseMetadataHost(tc.value)
		if err != nil || got != tc.want {
			t.Errorf("parseMetadataHost(%q) = (%q, %v), want (%q, nil)", tc.value, got, err, tc.want)
		}
	}
}

func TestParseMetadataHost_Errors(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		wantSub string
	}{
		{"https_scheme", "https://169.254.169.254", `scheme "https" is not supported`},
		{"uppercase_http_scheme", "HTTP://127.0.0.1:8080", `scheme "HTTP" is not supported`},
		{"http_scheme_twice", "http://http://127.0.0.1", `scheme "http" is not supported`},
		{"http_prefix_only", "http://", "host is empty"},
		{"whitespace_only", "   ", "must be a host or host:port"},
		{"tab_only", "\t", "must be a host or host:port"},
		{"http_prefix_then_space", "http:// ", "must be a host or host:port"},
		{"leading_space", " 127.0.0.1", "must be a host or host:port"},
		{"trailing_newline", "127.0.0.1\n", "must be a host or host:port"},
		{"port_only", ":8080", `invalid host ""`},
		{"trailing_colon_ipv4", "127.0.0.1:", `invalid port ""`},
		{"trailing_colon_ipv6", "[::1]:", `invalid port ""`},
		{"whitespace_in_host", "127.0.0.1 :8080", "must be a host or host:port"},
		{"no_break_space", "127.0.0.1\u00a0", `invalid host "127.0.0.1\u00a0"`},
		{"control_char", "127.0.0.1\x00", "must be a host or host:port"},
		{"control_char_in_ipv6", "[::1\x1b[31m\n", "must be a host or host:port"},
		{"path", "127.0.0.1:8080/computeMetadata", "must be a host or host:port"},
		{"trailing_slash", "127.0.0.1/", "must be a host or host:port"},
		{"backslash", `127.0.0.1\computeMetadata`, "must be a host or host:port"},
		{"query", "127.0.0.1?alt=json", "must be a host or host:port"},
		{"fragment", "127.0.0.1:8080#frag", "must be a host or host:port"},
		{"userinfo", "user@127.0.0.1:8080", "must be a host or host:port"},
		{"percent_encoded_host", "127.0.0.1%2e", "must be a host or host:port"},
		{"port_zero", "127.0.0.1:0", `invalid port "0"`},
		{"port_too_large", "127.0.0.1:65536", `invalid port "65536"`},
		{"port_not_numeric", "127.0.0.1:abc", "must be a host or host:port"},
		{"slash_before_scheme_delimiter", "127.0.0.1/a://b", "must be a host or host:port"},
		{"dot_only_host", ".", `invalid host "."`},
		{"double_dot_host", "..", `invalid host ".."`},
		{"unbracketed_ipv6", "::1", "invalid metadata_host"},
		{"ipv4_in_brackets", "[127.0.0.1]:80", "invalid metadata_host"},
		{"ipv4_in_brackets_no_port", "[127.0.0.1]", "invalid metadata_host"},
		{"ipv6_non_hex_in_brackets", "[::g]", "invalid metadata_host"},
		{"ipv6_hostname_in_brackets", "[foo]", "invalid metadata_host"},
		{"ipv6_with_zone", "[fe80::1%eth0]", "must be a host or host:port"},
		{"ipv6_with_escaped_zone", "[fe80::1%25eth0]", "must be a host or host:port"},
		{"ipv6_missing_bracket", "[::1", "must be a host or host:port"},
		{"non_ascii_host", "exämple.com", `invalid host "exämple.com"`},
		{"long_invalid_host_truncated", strings.Repeat("x", 200) + "/path", `"` + strings.Repeat("x", 128) + `..."`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseMetadataHost(tc.value)
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("parseMetadataHost(%q) = (%q, %v), want error containing %q", tc.value, got, err, tc.wantSub)
			}
			if !strings.HasPrefix(err.Error(), "invalid metadata_host ") {
				t.Errorf("parseMetadataHost(%q) error = %q, want it to start with %q", tc.value, err, "invalid metadata_host ")
			}
			if strings.ContainsAny(err.Error(), "\x00\n\r\x1b") {
				t.Errorf("parseMetadataHost(%q) error leaked raw control/newline chars: %q", tc.value, err)
			}
		})
	}
}

func TestParseCloudConfig_Success(t *testing.T) {
	tests := []struct {
		name string
		data string
		want string
	}{
		{name: "empty_object", data: `{}`, want: "169.254.169.254"},
		{name: "empty_metadata_host", data: `{"metadata_host": ""}`, want: "169.254.169.254"},
		{name: "host_port", data: `{"metadata_host": "127.0.0.1:8080"}`, want: "127.0.0.1:8080"},
		{name: "http_ipv6", data: `{"metadata_host": "http://[::1]:8080"}`, want: "[::1]:8080"},
		{name: "whitespace_around_tokens", data: " \r\n\t{ \"metadata_host\" :\n\t\"metadata.google.internal\" }\n\n", want: "metadata.google.internal"},
		// JSON escapes spell the same key and value.
		{name: "escaped_key_and_value", data: `{"metadata\u005fhost": "127.0.0.1\u003a8080"}`, want: "127.0.0.1:8080"},
	}
	for _, tc := range tests {
		got, err := parseCloudConfig([]byte(tc.data))
		if err != nil || got.metadataHost != tc.want || got.machineTypePlatforms != nil {
			t.Errorf("parseCloudConfig(%q) = (%+v, %v), want metadata_host %q and no machine_type_platforms", tc.data, got, err, tc.want)
		}
	}
}

// TestParseCloudConfig_Errors checks that a cloud config must be valid UTF-8
// holding one JSON object with no unknown, duplicate or non-string keys, and
// that metadata_host follows parseMetadataHost. Truncated input fails the same
// way under the Go 1.27 default encoding/json (backed by encoding/json/v2) and
// under GOEXPERIMENT=nojsonv2.
func TestParseCloudConfig_Errors(t *testing.T) {
	tests := []struct {
		name    string
		data    string
		wantErr string
	}{
		// Not one JSON object.
		{"empty", "", "unexpected end of JSON input"},
		{"whitespace_only", " \r\n\t", "unexpected end of JSON input"},
		{"null", "null", "not a JSON object"},
		{"array", `[{"metadata_host": "127.0.0.1"}]`, "not a JSON object"},
		{"string", `"127.0.0.1"`, "not a JSON object"},
		{"number", "1", "not a JSON object"},
		{"boolean", "true", "not a JSON object"},
		{"byte_order_mark", "\ufeff{}", "looking for beginning of value"},
		// Truncated.
		{"open_brace_only", "{", "unexpected end of JSON input"},
		{"open_brace_and_space", "{ ", "unexpected end of JSON input"},
		{"key_only", `{"metadata_host"`, "unexpected end of JSON input"},
		{"key_and_colon", `{"metadata_host":`, "unexpected end of JSON input"},
		{"unterminated_value", `{"metadata_host": "127.0`, "unexpected end of JSON input"},
		{"missing_close_brace", `{"metadata_host": "127.0.0.1"`, "unexpected end of JSON input"},
		{"comma_then_end", `{"metadata_host": "127.0.0.1",`, "unexpected end of JSON input"},
		// Malformed.
		{"trailing_comma", `{"metadata_host": "127.0.0.1",}`, "invalid character"},
		{"missing_colon", `{"metadata_host" "127.0.0.1"}`, "after object key"},
		{"missing_comma", `{"metadata_host": "127.0.0.1" "x": 1}`, "after object key:value pair"},
		{"single_quotes", `{'metadata_host': '127.0.0.1'}`, "invalid character"},
		{"unquoted_key", `{metadata_host: "127.0.0.1"}`, "invalid character"},
		// Trailing data.
		{"second_object", `{"metadata_host": "127.0.0.1"}{}`, "unexpected data after the JSON object"},
		{"trailing_word", `{} x`, "unexpected data after the JSON object"},
		{"extra_close_brace", `{}}`, "unexpected data after the JSON object"},
		{"trailing_comma_after_object", `{},`, "unexpected data after the JSON object"},
		{"trailing_comment", `{"metadata_host": "127.0.0.1"} // local`, "unexpected data after the JSON object"},
		{"trailing_nul", "{}\x00", "unexpected data after the JSON object"},
		// Keys.
		{"unknown_key", `{"foo": "bar"}`, `unknown key "foo"`},
		{"key_case_differs", `{"Metadata_Host": "127.0.0.1"}`, `unknown key "Metadata_Host"`},
		{"camel_case_key", `{"metadataHost": "127.0.0.1"}`, `unknown key "metadataHost"`},
		{"unknown_key_sorts_first", `{"metadata_host": "127.0.0.1", "a": 1}`, `unknown key "a"`},
		{"invalid_value_sorts_first", `{"z": 1, "metadata_host": null}`, "metadata_host must be a JSON string"},
		{"long_unknown_key_truncated", `{"` + strings.Repeat("k", 300) + `": 1}`, `unknown key "` + strings.Repeat("k", 128) + `..."`},
		{"control_chars_in_unknown_key", `{"a\nb\u001b": 1}`, `unknown key "a\nb\x1b"`},
		{"duplicate_key", `{"metadata_host": "127.0.0.1", "metadata_host": "127.0.0.1"}`, `duplicate key "metadata_host"`},
		{"duplicate_key_escaped", `{"metadata_host": "127.0.0.1", "metadata\u005fhost": "127.0.0.2"}`, `duplicate key "metadata_host"`},
		{"duplicate_unknown_key", `{"x": 1, "x": 1}`, `duplicate key "x"`},
		// metadata_host values.
		{"null_value", `{"metadata_host": null}`, "metadata_host must be a JSON string"},
		{"number_value", `{"metadata_host": 8080}`, "metadata_host must be a JSON string"},
		{"negative_number_value", `{"metadata_host": -1}`, "metadata_host must be a JSON string"},
		{"boolean_value", `{"metadata_host": false}`, "metadata_host must be a JSON string"},
		{"object_value", `{"metadata_host": {"host": "127.0.0.1"}}`, "metadata_host must be a JSON string"},
		{"array_value", `{"metadata_host": ["127.0.0.1"]}`, "metadata_host must be a JSON string"},
		{"https_scheme", `{"metadata_host": "https://169.254.169.254"}`, `invalid metadata_host "https://169.254.169.254": scheme "https" is not supported`},
		{"whitespace_only_host", `{"metadata_host": "   "}`, `invalid metadata_host "   ": must be a host or host:port`},
		{"path", `{"metadata_host": "127.0.0.1/computeMetadata/v1"}`, "must be a host or host:port"},
		{"unbracketed_ipv6", `{"metadata_host": "::1"}`, `invalid metadata_host "::1"`},
		{"invalid_port", `{"metadata_host": "127.0.0.1:65536"}`, `invalid port "65536"`},
		{"escaped_nul", `{"metadata_host": "127.0.0.1\u0000"}`, `invalid metadata_host "127.0.0.1\x00"`},
		{"escaped_non_ascii", `{"metadata_host": "ex\u00e4mple.com"}`, `invalid host "exämple.com"`},
		// Encoding.
		{"invalid_utf8_value", "{\"metadata_host\": \"\xff\"}", "not valid UTF-8"},
		{"invalid_utf8_key", "{\"\xc3\": 1}", "not valid UTF-8"},
		{"invalid_utf8_after_object", "{}\xff", "not valid UTF-8"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseCloudConfig([]byte(tc.data))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("parseCloudConfig(%q) = (%+v, %v), want error containing %q", tc.data, got, err, tc.wantErr)
			}
			if strings.ContainsAny(err.Error(), "\x00\n\r\x1b") {
				t.Errorf("parseCloudConfig(%q) error leaked raw control/newline chars: %q", tc.data, err)
			}
		})
	}
}

// TestLoadCloudConfig_Files checks what an explicit --cloud-config may name: a
// regular file of at most 64 KiB, possibly behind symlinks as in a Kubernetes
// ConfigMap volume, and nothing else. Opening a FIFO must not block.
func TestLoadCloudConfig_Files(t *testing.T) {
	const host = "127.0.0.1:8080"
	tests := []struct {
		name    string
		path    func(t *testing.T) string
		wantErr string // "" means the load succeeds with metadata_host host.
	}{
		{name: "regular_file", path: func(t *testing.T) string { return writeCloudConfig(t, host) }},
		{name: "symlink_to_regular_file", path: func(t *testing.T) string { return symlinkTo(t, writeCloudConfig(t, host)) }},
		{name: "configmap_symlinks", path: func(t *testing.T) string { return configMapCloudConfig(t, host) }},
		{name: "size_at_limit", path: func(t *testing.T) string { return writeTestFile(t, "cloud_config.json", paddedCloudConfig(65536)) }},
		{name: "size_over_limit", path: func(t *testing.T) string { return writeTestFile(t, "cloud_config.json", paddedCloudConfig(65537)) }, wantErr: "larger than 65536 bytes"},
		{name: "directory", path: func(t *testing.T) string { return t.TempDir() }, wantErr: "not a regular file"},
		{name: "symlink_to_directory", path: func(t *testing.T) string { return symlinkTo(t, t.TempDir()) }, wantErr: "not a regular file"},
		{name: "fifo", path: makeFIFO, wantErr: "not a regular file"},
		{name: "char_device", path: func(*testing.T) string { return os.DevNull }, wantErr: "not a regular file"},
		{name: "missing", path: func(t *testing.T) string { return filepath.Join(t.TempDir(), "cloud_config.json") }, wantErr: "no such file or directory"},
		{name: "broken_symlink", path: brokenSymlink, wantErr: "no such file or directory"},
		{name: "symlink_loop", path: symlinkLoop, wantErr: "too many levels of symbolic links"},
		{name: "parent_is_a_file", path: func(t *testing.T) string { return filepath.Join(writeCloudConfig(t, host), "cloud_config.json") }, wantErr: "not a directory"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := tc.path(t)
			cfg, err := loadCloudConfigWithin(t, path, true, nil)
			if tc.wantErr != "" {
				checkCloudConfigError(t, err, path, tc.wantErr, "")
				return
			}
			if err != nil || cfg.metadataHost != host {
				t.Errorf("loadCloudConfig(%q) = (%+v, %v), want metadata_host %q", path, cfg, err, host)
			}
		})
	}
}

// TestLoadCloudConfig_Unreadable checks that a cloud config the CLI may not
// read, or whose directory it may not search, is an error and not the
// defaults, whether --cloud-config is given or not. Only the default file's
// error names the lookup flags still unresolved, which let a run skip that
// file.
func TestLoadCloudConfig_Unreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads and searches regardless of mode")
	}
	unreadable := writeCloudConfig(t, "127.0.0.1:8080")
	if err := os.Chmod(unreadable, 0); err != nil {
		t.Fatalf("os.Chmod(%s) = %v", unreadable, err)
	}
	dir := t.TempDir()
	unsearchable := filepath.Join(dir, "cloud_config.json")
	if err := os.WriteFile(unsearchable, cloudConfigJSON(t, "127.0.0.1:8080"), 0o600); err != nil {
		t.Fatalf("os.WriteFile(%s) = %v", unsearchable, err)
	}
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatalf("os.Chmod(%s) = %v", dir, err)
	}
	// Let t.TempDir remove the directory.
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	hints := []struct {
		unresolved []string
		hint       string
	}{
		{unresolvedIdentity, "--instance-name and --zone"},
		{unresolvedAll, "--platform, --instance-name, and --zone"},
	}
	for _, path := range []string{unreadable, unsearchable} {
		for _, h := range hints {
			_, err := loadCloudConfig(path, true, h.unresolved)
			checkCloudConfigError(t, err, path, "permission denied", "")
			_, err = loadCloudConfig(path, false, h.unresolved)
			checkCloudConfigError(t, err, path, "permission denied", h.hint)
		}
	}
}

// TestLoadCloudConfig_Precedence checks when loadCloudConfig reads path: never
// when --cloud-config is omitted and every lookup flag is given, always when
// --cloud-config is given, and otherwise only when something, even a broken
// symlink, exists at path, except that a run left to resolve --platform needs
// a file that sets machine_type_platforms. It also checks the flags
// each error asks for: --platform alone for a missing default file or missing
// machine_type_platforms, every flag left to resolve when the default
// file cannot be read or parsed, and none when the file --cloud-config names
// cannot be read or parsed, because that file is read regardless.
func TestLoadCloudConfig_Precedence(t *testing.T) {
	const host = "127.0.0.1:8080"
	const all = "--platform, --instance-name, and --zone"
	// What is at the cloud config path.
	setups := map[string]func(*testing.T) string{
		"nothing":        func(t *testing.T) string { return filepath.Join(t.TempDir(), "cloud_config.json") },
		"valid":          func(t *testing.T) string { return writeCloudConfig(t, host) },
		"platforms":      func(t *testing.T) string { return writePlatformCloudConfig(t, host) },
		"invalid":        writeInvalidCloudConfig,
		"bad platforms":  writeBadPlatformsCloudConfig,
		"broken symlink": brokenSymlink,
		"fifo":           makeFIFO,
	}
	tests := []struct {
		name          string
		at            string   // A key of setups.
		explicit      bool     // Whether --cloud-config is given.
		unresolved    []string // The lookup flags left to resolve.
		wantHost      string   // The metadata_host of a load that succeeds.
		wantPlatforms map[string]string
		wantErr       string // The reason of a load that fails.
		wantHint      string // The flags a failed load asks for after "; pass ".
	}{
		// --cloud-config omitted and every lookup flag given: nothing is read.
		{name: "omitted_with_lookup_flags_ignores_invalid_file", at: "invalid", wantHost: "169.254.169.254"},
		{name: "omitted_with_lookup_flags_ignores_bad_platforms", at: "bad platforms", wantHost: "169.254.169.254"},
		{name: "omitted_with_lookup_flags_ignores_broken_symlink", at: "broken symlink", wantHost: "169.254.169.254"},
		{name: "omitted_with_lookup_flags_ignores_fifo", at: "fifo", wantHost: "169.254.169.254"},
		// --cloud-config and an identity flag omitted, --platform given: the
		// default path is read when anything exists there.
		{name: "omitted_nothing_at_path", at: "nothing", unresolved: unresolvedIdentity, wantHost: "169.254.169.254"},
		{name: "omitted_nothing_at_path_zone_given", at: "nothing", unresolved: []string{"--instance-name"}, wantHost: "169.254.169.254"},
		{name: "omitted_valid_file", at: "valid", unresolved: []string{"--zone"}, wantHost: host},
		{name: "omitted_file_with_platforms", at: "platforms", unresolved: []string{"--zone"}, wantHost: host, wantPlatforms: testMachineTypePlatforms},
		{name: "omitted_invalid_file", at: "invalid", unresolved: unresolvedIdentity, wantErr: `scheme "https" is not supported`, wantHint: "--instance-name and --zone"},
		{name: "omitted_bad_platforms_with_platform", at: "bad platforms", unresolved: []string{"--zone"}, wantErr: `key "a4x-highgpu-" is not a valid GCE machine type`, wantHint: "--zone"},
		{name: "omitted_broken_symlink", at: "broken symlink", unresolved: []string{"--instance-name"}, wantErr: "no such file or directory", wantHint: "--instance-name"},
		{name: "omitted_fifo", at: "fifo", unresolved: []string{"--zone"}, wantErr: "not a regular file", wantHint: "--zone"},
		// --cloud-config and --platform omitted: the default file must exist
		// and set machine_type_platforms.
		{name: "omitted_platform_nothing_at_path", at: "nothing", unresolved: []string{"--platform"}, wantErr: "no such file or directory", wantHint: "--platform"},
		{name: "omitted_lookup_flags_nothing_at_path", at: "nothing", unresolved: unresolvedAll, wantErr: "no such file or directory", wantHint: "--platform"},
		{name: "omitted_platform_file_without_platforms", at: "valid", unresolved: unresolvedAll, wantErr: "machine_type_platforms is required when --platform is omitted", wantHint: "--platform"},
		{name: "omitted_platform_file_with_platforms", at: "platforms", unresolved: unresolvedAll, wantHost: host, wantPlatforms: testMachineTypePlatforms},
		{name: "omitted_platform_invalid_file", at: "invalid", unresolved: unresolvedAll, wantErr: `scheme "https" is not supported`, wantHint: all},
		{name: "omitted_platform_bad_platforms", at: "bad platforms", unresolved: []string{"--platform", "--zone"}, wantErr: `key "a4x-highgpu-"`, wantHint: "--platform and --zone"},
		{name: "omitted_platform_broken_symlink", at: "broken symlink", unresolved: unresolvedAll, wantErr: "no such file or directory", wantHint: all},
		{name: "omitted_platform_fifo", at: "fifo", unresolved: []string{"--platform"}, wantErr: "not a regular file", wantHint: "--platform"},
		// --cloud-config given: always read. Passing flags does not fix a file
		// that cannot be read or parsed, so only a valid file without
		// machine_type_platforms asks for one.
		{name: "explicit_valid_file_with_lookup_flags", at: "valid", explicit: true, wantHost: host},
		{name: "explicit_valid_file", at: "valid", explicit: true, unresolved: unresolvedIdentity, wantHost: host},
		{name: "explicit_file_with_platforms_and_lookup_flags", at: "platforms", explicit: true, wantHost: host, wantPlatforms: testMachineTypePlatforms},
		{name: "explicit_file_with_platforms", at: "platforms", explicit: true, unresolved: unresolvedAll, wantHost: host, wantPlatforms: testMachineTypePlatforms},
		{name: "explicit_invalid_file_with_lookup_flags", at: "invalid", explicit: true, wantErr: `scheme "https" is not supported`},
		{name: "explicit_invalid_file", at: "invalid", explicit: true, unresolved: unresolvedAll, wantErr: `scheme "https" is not supported`},
		{name: "explicit_bad_platforms_with_lookup_flags", at: "bad platforms", explicit: true, wantErr: `key "a4x-highgpu-"`},
		{name: "explicit_bad_platforms", at: "bad platforms", explicit: true, unresolved: unresolvedAll, wantErr: `key "a4x-highgpu-"`},
		{name: "explicit_nothing_at_path_with_lookup_flags", at: "nothing", explicit: true, wantErr: "no such file or directory"},
		{name: "explicit_nothing_at_path", at: "nothing", explicit: true, unresolved: unresolvedIdentity, wantErr: "no such file or directory"},
		{name: "explicit_nothing_at_path_platform_omitted", at: "nothing", explicit: true, unresolved: unresolvedAll, wantErr: "no such file or directory"},
		{name: "explicit_broken_symlink", at: "broken symlink", explicit: true, unresolved: []string{"--instance-name"}, wantErr: "no such file or directory"},
		{name: "explicit_fifo", at: "fifo", explicit: true, unresolved: []string{"--platform"}, wantErr: "not a regular file"},
		{name: "explicit_file_without_platforms_platform_omitted", at: "valid", explicit: true, unresolved: []string{"--platform"}, wantErr: "machine_type_platforms is required when --platform is omitted", wantHint: "--platform"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := setups[tc.at](t)
			cfg, err := loadCloudConfigWithin(t, path, tc.explicit, tc.unresolved)
			if tc.wantErr != "" {
				checkCloudConfigError(t, err, path, tc.wantErr, tc.wantHint)
				return
			}
			if err != nil || cfg.metadataHost != tc.wantHost || !maps.Equal(cfg.machineTypePlatforms, tc.wantPlatforms) {
				t.Errorf("loadCloudConfig(%q, %t, %q) = (%+v, %v), want metadata_host %q and machine_type_platforms %v", path, tc.explicit, tc.unresolved, cfg, err, tc.wantHost, tc.wantPlatforms)
			}
		})
	}
}

// TestShippedCloudConfig validates the shipped cloud_config.json right beside
// the CLI source using loadCloudConfig (enforcing size, UTF-8, strict JSON
// keys, metadata_host, and machine_type_platforms).
func TestShippedCloudConfig(t *testing.T) {
	cfg, err := loadCloudConfig("cloud_config.json", true, unresolvedAll)
	if err != nil {
		t.Fatalf("loadCloudConfig(shipped cloud_config.json) = %v", err)
	}
	if cfg.metadataHost != defaultMetadataHost {
		t.Errorf("shipped metadata_host = %q, want %q", cfg.metadataHost, defaultMetadataHost)
	}
	want := map[string]string{
		"a4x-highgpu-4g":              "gb200",
		"a4x-highgpu-4g-nolssd":       "gb200",
		"a4x-maxgpu-4g-metal":         "gb300",
		"a4x-maxgpu-4g-metal-nolssd":  "gb300",
		"a5x-highgpu-4g-metal":        "vr",
		"a5x-highgpu-4g-metal-nolssd": "vr",
	}
	if !maps.Equal(cfg.machineTypePlatforms, want) {
		t.Errorf("shipped machine_type_platforms = %v, want %v", cfg.machineTypePlatforms, want)
	}
}

// TestLoadCloudConfig_Path checks that a loaded cloud config records the file
// it came from, and the defaults record none.
func TestLoadCloudConfig_Path(t *testing.T) {
	path := writePlatformCloudConfig(t, "127.0.0.1:8080")
	if cfg, err := loadCloudConfig(path, true, nil); err != nil || cfg.path != path {
		t.Errorf("loadCloudConfig(%q, true, nil) = (%+v, %v), want path %q", path, cfg, err, path)
	}
	if cfg, err := loadCloudConfig(path, false, nil); err != nil || cfg.path != "" {
		t.Errorf("loadCloudConfig(%q, false, nil) = (%+v, %v), want the defaults with no path", path, cfg, err)
	}
}

// TestParseCloudConfig_MachineTypePlatforms checks the machine_type_platforms
// a valid cloud config maps, alone or with metadata_host.
func TestParseCloudConfig_MachineTypePlatforms(t *testing.T) {
	tests := []struct {
		name     string
		data     string
		wantHost string
		want     map[string]string
	}{
		{
			name:     "shipped",
			data:     `{"metadata_host": "169.254.169.254", "machine_type_platforms": {"a4x-highgpu-4g": "gb200", "a4x-maxgpu-4g-metal": "gb300"}}`,
			wantHost: "169.254.169.254",
			want:     map[string]string{"a4x-highgpu-4g": "gb200", "a4x-maxgpu-4g-metal": "gb300"},
		},
		{
			name:     "with_metadata_host",
			data:     `{"metadata_host": "127.0.0.1:8080", "machine_type_platforms": {"a4x-highgpu-4g": "gb200"}}`,
			wantHost: "127.0.0.1:8080",
			want:     map[string]string{"a4x-highgpu-4g": "gb200"},
		},
		{
			name:     "shortest_key_and_value",
			data:     `{"machine_type_platforms": {"a": "0"}}`,
			wantHost: "169.254.169.254",
			want:     map[string]string{"a": "0"},
		},
		{
			name:     "max_length_key",
			data:     `{"machine_type_platforms": {"a` + strings.Repeat("0", 62) + `": "gb200"}}`,
			wantHost: "169.254.169.254",
			want:     map[string]string{"a" + strings.Repeat("0", 62): "gb200"},
		},
		{
			name:     "every_allowed_character",
			data:     `{"machine_type_platforms": {"a4x-z9": "0gb_200-z"}}`,
			wantHost: "169.254.169.254",
			want:     map[string]string{"a4x-z9": "0gb_200-z"},
		},
		// JSON escapes spell the same key and value.
		{
			name:     "escaped_key_and_value",
			data:     `{"machine\u005ftype_platforms": {"a4x\u002d4g": "gb\u0032\u0030\u0030"}}`,
			wantHost: "169.254.169.254",
			want:     map[string]string{"a4x-4g": "gb200"},
		},
		{
			name:     "whitespace_around_tokens",
			data:     "{\n  \"machine_type_platforms\" : {\r\n\t\"a4x-highgpu-4g\" :\"gb200\" }\n}\n",
			wantHost: "169.254.169.254",
			want:     map[string]string{"a4x-highgpu-4g": "gb200"},
		},
	}
	for _, tc := range tests {
		got, err := parseCloudConfig([]byte(tc.data))
		if err != nil || got.metadataHost != tc.wantHost || !maps.Equal(got.machineTypePlatforms, tc.want) {
			t.Errorf("%s: parseCloudConfig(%q) = (%+v, %v), want metadata_host %q and machine_type_platforms %v", tc.name, tc.data, got, err, tc.wantHost, tc.want)
		}
	}
}

// TestParseCloudConfig_MachineTypePlatformsErrors checks that
// machine_type_platforms, when present, must be a non-empty JSON object with
// no duplicate keys, whose keys are valid lowercase GCE machine types and
// whose values are JSON strings holding lowercase platform IDs. Truncated
// input fails the same way under the Go 1.27 default encoding/json and under
// GOEXPERIMENT=nojsonv2.
func TestParseCloudConfig_MachineTypePlatformsErrors(t *testing.T) {
	platforms := func(value string) string { return `{"machine_type_platforms": ` + value + `}` }
	tests := []struct {
		name    string
		data    string
		wantErr string
	}{
		// Not a non-empty JSON object.
		{"null", platforms("null"), "machine_type_platforms: not a JSON object"},
		{"array", platforms(`[{"a4x-highgpu-4g": "gb200"}]`), "machine_type_platforms: not a JSON object"},
		{"string", platforms(`"a4x-highgpu-4g=gb200"`), "machine_type_platforms: not a JSON object"},
		{"number", platforms("1"), "machine_type_platforms: not a JSON object"},
		{"boolean", platforms("false"), "machine_type_platforms: not a JSON object"},
		{"empty_object", platforms("{}"), "machine_type_platforms must not be empty"},
		{"empty_object_with_whitespace", platforms("{ \n\t }"), "machine_type_platforms must not be empty"},
		// Duplicate keys.
		{"duplicate_key", platforms(`{"a4x-highgpu-4g": "gb200", "a4x-highgpu-4g": "gb200"}`), `machine_type_platforms: duplicate key "a4x-highgpu-4g"`},
		{"duplicate_key_escaped", platforms(`{"a4x-highgpu-4g": "gb200", "a4x\u002dhighgpu-4g": "gb300"}`), `machine_type_platforms: duplicate key "a4x-highgpu-4g"`},
		{"duplicate_top_level_key", `{"machine_type_platforms": {"a4x-highgpu-4g": "gb200"}, "machine_type_platforms": {"a4x-highgpu-4g": "gb200"}}`, `duplicate key "machine_type_platforms"`},
		// Keys.
		{"empty_key", platforms(`{"": "gb200"}`), `machine_type_platforms key "" is not a valid GCE machine type (^[a-z]([-a-z0-9]{0,61}[a-z0-9])?$)`},
		{"trailing_hyphen_key", platforms(`{"a4x-highgpu-": "gb200"}`), `machine_type_platforms key "a4x-highgpu-" is not a valid GCE machine type`},
		{"key_over_63_chars", platforms(`{"a` + strings.Repeat("0", 63) + `": "gb200"}`), `is not a valid GCE machine type`},
		{"uppercase_key", platforms(`{"A4X-highgpu-4g": "gb200"}`), `machine_type_platforms key "A4X-highgpu-4g" is not a valid GCE machine type`},
		{"leading_digit_key", platforms(`{"4x-highgpu-4g": "gb200"}`), `key "4x-highgpu-4g" is not a valid GCE machine type`},
		{"leading_hyphen_key", platforms(`{"-a4x": "gb200"}`), `key "-a4x" is not a valid GCE machine type`},
		{"underscore_key", platforms(`{"a4x_highgpu": "gb200"}`), `key "a4x_highgpu" is not a valid GCE machine type`},
		{"dot_key", platforms(`{"a4x.4g": "gb200"}`), `key "a4x.4g" is not a valid GCE machine type`},
		{"wildcard_key", platforms(`{"a4x-*": "gb200"}`), `key "a4x-*" is not a valid GCE machine type`},
		{"trailing_space_key", platforms(`{"a4x-4g ": "gb200"}`), `key "a4x-4g " is not a valid GCE machine type`},
		{"non_ascii_key", platforms(`{"a4x-\u00e9": "gb200"}`), `key "a4x-é" is not a valid GCE machine type`},
		{"control_chars_in_key", platforms(`{"a\nb\u001b": "gb200"}`), `key "a\nb\x1b" is not a valid GCE machine type`},
		{"long_key_truncated", platforms(`{"` + strings.Repeat("K", 300) + `": "gb200"}`), `key "` + strings.Repeat("K", 128) + `..."`},
		// Values.
		{"null_value", platforms(`{"a4x-highgpu-4g": null}`), `machine_type_platforms["a4x-highgpu-4g"] must be a JSON string`},
		{"number_value", platforms(`{"a4x-highgpu-4g": 200}`), `machine_type_platforms["a4x-highgpu-4g"] must be a JSON string`},
		{"boolean_value", platforms(`{"a4x-highgpu-4g": true}`), `machine_type_platforms["a4x-highgpu-4g"] must be a JSON string`},
		{"object_value", platforms(`{"a4x-highgpu-4g": {"platform": "gb200"}}`), `machine_type_platforms["a4x-highgpu-4g"] must be a JSON string`},
		{"array_value", platforms(`{"a4x-highgpu-4g": ["gb200"]}`), `machine_type_platforms["a4x-highgpu-4g"] must be a JSON string`},
		{"empty_value", platforms(`{"a4x-highgpu-4g": ""}`), `machine_type_platforms["a4x-highgpu-4g"] value "" is not a lowercase platform ID (^[a-z0-9][a-z0-9_-]*$)`},
		{"uppercase_value", platforms(`{"a4x-highgpu-4g": "GB200"}`), `machine_type_platforms["a4x-highgpu-4g"] value "GB200" is not a lowercase platform ID`},
		{"leading_hyphen_value", platforms(`{"a4x-highgpu-4g": "-gb200"}`), `value "-gb200" is not a lowercase platform ID`},
		{"leading_underscore_value", platforms(`{"a4x-highgpu-4g": "_gb200"}`), `value "_gb200" is not a lowercase platform ID`},
		{"space_in_value", platforms(`{"a4x-highgpu-4g": "gb 200"}`), `value "gb 200" is not a lowercase platform ID`},
		{"dot_in_value", platforms(`{"a4x-highgpu-4g": "gb200.1"}`), `value "gb200.1" is not a lowercase platform ID`},
		{"newline_in_value", platforms(`{"a4x-highgpu-4g": "gb200\n"}`), `value "gb200\n" is not a lowercase platform ID`},
		{"long_value_truncated", platforms(`{"a4x-highgpu-4g": "` + strings.Repeat("V", 300) + `"}`), `value "` + strings.Repeat("V", 128) + `..."`},
		// The first invalid entry in sorted key order, and the first invalid
		// top-level key in sorted order.
		{"invalid_entry_sorts_first", platforms(`{"z1": "GB", "a1": null}`), `machine_type_platforms["a1"] must be a JSON string`},
		{"platforms_sort_before_metadata_host", `{"metadata_host": null, "machine_type_platforms": null}`, "machine_type_platforms: not a JSON object"},
		{"unknown_key_sorts_before_platforms", `{"machine_type_platforms": null, "a": 1}`, `unknown key "a"`},
		{"camel_case_key", `{"machineTypePlatforms": {"a4x-highgpu-4g": "gb200"}}`, `unknown key "machineTypePlatforms"`},
		// Truncated.
		{"truncated_after_open_brace", `{"machine_type_platforms": {`, "unexpected end of JSON input"},
		{"truncated_after_key", `{"machine_type_platforms": {"a4x-highgpu-4g"`, "unexpected end of JSON input"},
		{"truncated_after_colon", `{"machine_type_platforms": {"a4x-highgpu-4g":`, "unexpected end of JSON input"},
		{"truncated_in_value", `{"machine_type_platforms": {"a4x-highgpu-4g": "gb2`, "unexpected end of JSON input"},
		{"truncated_after_value", `{"machine_type_platforms": {"a4x-highgpu-4g": "gb200"`, "unexpected end of JSON input"},
		{"truncated_after_comma", `{"machine_type_platforms": {"a4x-highgpu-4g": "gb200",`, "unexpected end of JSON input"},
		{"truncated_after_inner_object", `{"machine_type_platforms": {"a4x-highgpu-4g": "gb200"}`, "unexpected end of JSON input"},
		// Malformed.
		{"trailing_comma_in_map", platforms(`{"a4x-highgpu-4g": "gb200",}`), "invalid character"},
		{"missing_colon_in_map", platforms(`{"a4x-highgpu-4g" "gb200"}`), "after object key"},
		{"missing_comma_in_map", platforms(`{"a4x-highgpu-4g": "gb200" "b1": "gb300"}`), "after object key:value pair"},
		{"unquoted_key_in_map", platforms(`{a4x: "gb200"}`), "invalid character"},
		{"single_quotes_in_map", platforms(`{'a4x-highgpu-4g': 'gb200'}`), "invalid character"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseCloudConfig([]byte(tc.data))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("parseCloudConfig(%q) = (%+v, %v), want error containing %q", tc.data, got, err, tc.wantErr)
			}
			if strings.ContainsAny(err.Error(), "\x00\n\r\x1b") {
				t.Errorf("parseCloudConfig(%q) error leaked raw control/newline chars: %q", tc.data, err)
			}
		})
	}
}
