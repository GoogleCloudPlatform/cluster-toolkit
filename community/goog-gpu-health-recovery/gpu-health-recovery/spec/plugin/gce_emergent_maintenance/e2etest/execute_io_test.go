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

// Tests that `execute` performs no I/O. Everything it needs is in the
// request, so it reads no file, including the plugin config that the `check`
// subcommand uses, and opens no network connection.
//
// A black-box test can't prove that a file was not read. These tests instead
// stage plugin configs that would change the outcome if `execute` used them:
// one that `check` rejects as invalid, and one that names a listener the test
// watches.

package e2etest

import (
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// startListener starts a TCP listener on a loopback port, which is closed
// when the test ends. It returns the listener's host:port and a function
// that reports how many connections it has accepted.
func startListener(t *testing.T) (addr string, connections func() int64) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var n atomic.Int64
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			n.Add(1)
			_ = conn.Close()
		}
	}()
	return ln.Addr().String(), n.Load
}

// TestPluginConfigNotUsed checks that with a plugin config that is valid
// for `check`, `execute` gives the same command, does not connect to the
// config's metadata_host, and finishes promptly.
func TestPluginConfigNotUsed(t *testing.T) {
	t.Parallel()
	// The plugin only validates and formats, so a run takes milliseconds.
	const prompt = 5 * time.Second
	addr, connections := startListener(t)
	inv := execute(reqNode)
	inv.config = map[string]string{
		metadataHostKey: addr,
		emFilePathKey:   filepath.Join(t.TempDir(), "missing.json"),
	}

	r := runExecute(t, inv)

	wantCommand(t, r, ctxCommand)
	if r.elapsed > prompt {
		t.Errorf("plugin took %v, want less than %v", r.elapsed, prompt)
	}
	if n := connections(); n != 0 {
		t.Errorf("the plugin opened %d connections to the plugin config's metadata_host, want 0", n)
	}
}

// TestInvalidPluginConfigNotRead checks that a plugin config that `check`
// rejects doesn't affect `execute`, which never reads the file. A valid
// request still yields its command, and an invalid request its request error.
func TestInvalidPluginConfigNotRead(t *testing.T) {
	t.Parallel()
	contents := []struct {
		name    string
		content string
	}{
		{name: "empty_file", content: ""},
		{name: "not_json", content: "metadata_host=127.0.0.1:1"},
		{name: "truncated_json", content: `{"metadata_host":"127.0.0.1:1"`},
		{name: "array", content: `["127.0.0.1:1"]`},
		{name: "unknown_key", content: `{"metadata_host":"127.0.0.1:1","extra":"1"}`},
		{name: "non_string_value", content: `{"metadata_host":1}`},
		{name: "invalid_metadata_host", content: `{"metadata_host":"https://169.254.169.254"}`},
	}
	// stage stages the plugin with an invalid plugin config and returns the
	// plugin binary's path.
	type stager func(t *testing.T) string
	configs := map[string]stager{
		"directory": func(t *testing.T) string {
			bin := stagePlugin(t, nil)
			path := filepath.Join(filepath.Dir(bin), pluginConfigName)
			if err := os.Mkdir(path, 0o755); err != nil {
				t.Fatalf("mkdir %s: %v", path, err)
			}
			return bin
		},
		"broken_symlink": func(t *testing.T) string {
			bin := stagePlugin(t, nil)
			dir := filepath.Dir(bin)
			path := filepath.Join(dir, pluginConfigName)
			if err := os.Symlink(filepath.Join(dir, "missing.json"), path); err != nil {
				t.Fatalf("symlink %s: %v", path, err)
			}
			return bin
		},
	}
	for _, c := range contents {
		configs[c.name] = func(t *testing.T) string {
			bin := stagePlugin(t, nil)
			writePluginConfig(t, filepath.Dir(bin), c.content)
			return bin
		}
	}
	for name, stage := range configs {
		t.Run(name+"/valid_request", func(t *testing.T) {
			t.Parallel()
			inv := execute(reqNode)
			inv.bin = stage(t)

			r := runExecute(t, inv)

			wantCommand(t, r, ctxCommand)
		})

		t.Run(name+"/invalid_request", func(t *testing.T) {
			t.Parallel()
			inv := execute(reqNameOnly)
			inv.bin = stage(t)

			r := runExecute(t, inv)

			wantExecuteReason(t, r, emptyZoneReason)
		})
	}
}
