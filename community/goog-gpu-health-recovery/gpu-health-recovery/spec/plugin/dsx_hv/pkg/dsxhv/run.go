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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"
)

// DefaultPluginVersion is used when the binary is not stamped at build time.
const DefaultPluginVersion = "dsx-hv-plugin v0.1.0 (commit 0000000)"

const maxLoggedIgnoredItems = 10

// Options configures one invocation of dsx-hv-plugin.
type Options struct {
	Args           []string
	Stdin          io.Reader
	Stdout         io.Writer
	Stderr         io.Writer
	ExecutablePath string // empty => os.Executable()
	PluginVersion  string // empty => DefaultPluginVersion

	// Internal seams for in-process unit tests (nil => real implementation).
	runner commandRunner
	sleep  func(time.Duration)
}

func defaultOptions(opts Options) Options {
	if opts.Stdout == nil {
		opts.Stdout = io.Discard
	}
	if opts.Stderr == nil {
		opts.Stderr = io.Discard
	}
	if opts.Stdin == nil {
		opts.Stdin = bytes.NewReader(nil)
	}
	if opts.PluginVersion == "" {
		opts.PluginVersion = DefaultPluginVersion
	}
	if opts.runner == nil {
		opts.runner = execRunner{}
	}
	if opts.sleep == nil {
		opts.sleep = time.Sleep
	}
	return opts
}

// Run executes the dsx-hv-plugin plugin lifecycle: validates the request from
// stdin, resolves the plugin config, the health-validation binary and the
// check config, runs health-validation with retries, and writes one response
// envelope to stdout: a response body (exit 0) or an error body (exit 1).
func Run(ctx context.Context, opts Options) int {
	opts = defaultOptions(opts)
	stdout, stderr := opts.Stdout, opts.Stderr

	if len(opts.Args) > 0 {
		_, _ = fmt.Fprintf(stderr, "dsx-hv-plugin: ignoring unexpected command-line arguments: %s\n", formatQuotedList(opts.Args, maxLoggedIgnoredItems))
	}

	// Read at most 1 MiB + 1 byte so oversized requests are rejected before
	// anything else runs.
	data, err := io.ReadAll(io.LimitReader(opts.Stdin, maxRequestBytes+1))
	if err != nil {
		return emitError(stdout, stderr, fmt.Sprintf("invalid request: read stdin: %s", quoteString(err.Error())))
	}
	_, ignoredParams, err := parseRequest(data)
	if err != nil {
		return emitError(stdout, stderr, err.Error())
	}
	if len(ignoredParams) > 0 {
		_, _ = fmt.Fprintf(stderr, "dsx-hv-plugin: ignoring unsupported params keys: %s\n", formatQuotedList(ignoredParams, maxLoggedIgnoredItems))
	}

	configPath, err := resolvePluginConfigPath(opts.ExecutablePath)
	if err != nil {
		return emitError(stdout, stderr, err.Error())
	}
	hvPath, err := loadPluginConfig(configPath)
	if err != nil {
		return emitError(stdout, stderr, err.Error())
	}
	if err := verifyHealthValidationBinary(hvPath); err != nil {
		return emitError(stdout, stderr, err.Error())
	}
	// The check config sits next to the plugin config.
	checkConfigPath := filepath.Join(filepath.Dir(configPath), checkConfigName)
	if err := verifyCheckConfig(checkConfigPath); err != nil {
		return emitError(stdout, stderr, err.Error())
	}

	binaryVersion := readBinaryVersion(ctx, opts.runner, hvPath, stderr)
	resp, pluginErr := runAttempts(ctx, opts.runner, opts.sleep, hvPath, checkConfigPath, opts.PluginVersion, binaryVersion, stderr)
	if pluginErr != nil {
		return writeError(stdout, stderr, pluginErr)
	}
	if err := writeJSON(stdout, TestPluginResponseEnvelope{SchemaVersion: envelopeSchemaVersion, Response: resp}); err != nil {
		_, _ = fmt.Fprintf(stderr, "dsx-hv-plugin: write response envelope: %v\n", err)
		return 1
	}
	return 0
}

// emitError writes an error envelope for a failure before health-validation
// was run and returns the plugin's exit code.
func emitError(stdout, stderr io.Writer, reason string) int {
	return writeError(stdout, stderr, makePluginError(reason, nil, false, "", ""))
}

// writeError writes pluginErr in an error envelope and returns the plugin's
// exit code, which is 1 for every error.
func writeError(stdout, stderr io.Writer, pluginErr *Error) int {
	if err := writeJSON(stdout, TestPluginResponseEnvelope{SchemaVersion: envelopeSchemaVersion, Error: pluginErr}); err != nil {
		_, _ = fmt.Fprintf(stderr, "dsx-hv-plugin: write error envelope: %v\n", err)
	}
	return 1
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

func formatQuotedList(items []string, maxItems int) string {
	limit := len(items)
	if limit > maxItems {
		limit = maxItems
	}
	quoted := make([]string, 0, limit)
	for _, s := range items[:limit] {
		quoted = append(quoted, quoteString(s))
	}
	out := strings.Join(quoted, ", ")
	if len(items) > limit {
		out += fmt.Sprintf(" (+%d more)", len(items)-limit)
	}
	return out
}
