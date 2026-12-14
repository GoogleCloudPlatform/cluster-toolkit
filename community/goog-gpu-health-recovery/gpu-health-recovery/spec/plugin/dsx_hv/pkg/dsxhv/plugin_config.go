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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

const (
	// pluginConfigName sits next to the resolved plugin executable.
	pluginConfigName = "dsx-hv-plugin.config.json"

	healthValidationPathKey = "health_validation_path"

	// maxPluginConfigBytes caps the plugin config size so a corrupt file
	// cannot exhaust memory.
	maxPluginConfigBytes = 64 << 10
)

// resolvePluginConfigPath returns the path to dsx-hv-plugin.config.json next
// to the plugin executable, following symlinks and independent of cwd.
func resolvePluginConfigPath(executablePath string) (string, error) {
	if executablePath == "" {
		var err error
		executablePath, err = os.Executable()
		if err != nil {
			return "", fmt.Errorf("invalid plugin config: resolve executable: %s", quoteString(err.Error()))
		}
	}
	resolved, err := filepath.EvalSymlinks(executablePath)
	if err != nil {
		return "", fmt.Errorf("invalid plugin config: resolve symlinks for %s: %s", quoteString(executablePath), quoteString(err.Error()))
	}
	return filepath.Join(filepath.Dir(resolved), pluginConfigName), nil
}

// loadPluginConfig reads and validates dsx-hv-plugin.config.json. Only
// health_validation_path is allowed, and it must be a non-empty absolute path.
func loadPluginConfig(configPath string) (string, error) {
	f, err := os.Open(configPath)
	if err != nil {
		return "", fmt.Errorf("invalid plugin config: %s", quoteString(err.Error()))
	}
	defer func() { _ = f.Close() }()

	data, err := io.ReadAll(io.LimitReader(f, maxPluginConfigBytes+1))
	if err != nil {
		return "", fmt.Errorf("invalid plugin config: %s", quoteString(err.Error()))
	}
	if len(data) > maxPluginConfigBytes {
		return "", errors.New("invalid plugin config: config file larger than 64 KiB")
	}

	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return "", fmt.Errorf("invalid plugin config: %s", quoteString(err.Error()))
	}
	if fields == nil {
		return "", errors.New("invalid plugin config: config is null, want a JSON object")
	}
	for _, k := range sortedKeys(fields) {
		if k != healthValidationPathKey {
			return "", fmt.Errorf("invalid plugin config: unknown field %s", quoteString(k))
		}
	}

	path, err := requiredString(fields, healthValidationPathKey)
	if err != nil {
		return "", fmt.Errorf("invalid plugin config: %v", err)
	}
	if path == "" {
		return "", errors.New("invalid plugin config: health_validation_path is empty")
	}
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("invalid plugin config: health_validation_path must be an absolute path: %s", quoteString(path))
	}
	return path, nil
}

// verifyHealthValidationBinary checks that path resolves to an existing,
// executable regular file.
func verifyHealthValidationBinary(path string) error {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&0o111 == 0 || syscall.Access(path, 0x1) != nil {
		return fmt.Errorf("health-validation binary not found at %s", path)
	}
	return nil
}
