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
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"syscall"
	"unicode/utf8"
)

// This file holds the plugin config: the optional JSON file next to the
// plugin binary that supplies the settings of the check subcommand. The
// execute subcommand does not read it.

// configFileName is the name of the plugin config file, in the directory of
// the plugin executable.
const configFileName = pluginName + ".config.json"

// Keys of the plugin config. No other key is allowed.
const (
	// configKeyMetadataHost overrides the metadata server host. It is read in
	// mds mode only.
	configKeyMetadataHost = "metadata_host"
	// configKeyEMFilePath names the JSON file the check subcommand reads in
	// file mode. It is ignored in mds mode.
	configKeyEMFilePath = "em_file_path"
)

// configErrorPrefix starts the reason of every plugin config that exists but
// is not valid. The text after it is not specified.
const configErrorPrefix = "invalid plugin config: "

// pluginConfig holds the settings of the plugin config. A field is "" when
// the file does not exist, omits the key, or sets it to "".
type pluginConfig struct {
	// metadataHost is the value of configKeyMetadataHost.
	metadataHost string
	// emFilePath is the value of configKeyEMFilePath.
	emFilePath string
}

// pluginConfigPath returns the path of the plugin config file: e.ConfigPath,
// or when that is empty, configFileName in the directory of the running
// executable, with symlinks resolved.
func (e Env) pluginConfigPath() (string, error) {
	if e.ConfigPath != "" {
		return e.ConfigPath, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(exe), configFileName), nil
}

// loadPluginConfig reads the plugin config of env. An error is a
// configuration error that is never retried, and its text starts with
// configErrorPrefix.
//
// The file is optional: when nothing exists at its path, every setting takes
// its default. A file that exists must be valid. It is an error when the
// path:
//
//   - cannot be read, or names anything but a regular file after following
//     symlinks, such as a directory or a broken symlink;
//   - is larger than maxPayloadBytes or is not valid UTF-8;
//   - does not hold exactly one JSON object;
//   - has a duplicate key, or a key other than the configKey* ones, which
//     match case-sensitively;
//   - has a value that is not a JSON string; null is not a string.
//
// When several keys are invalid, the error names the first in sorted order.
func loadPluginConfig(env Env) (pluginConfig, error) {
	fail := func(format string, args ...any) (pluginConfig, error) {
		return pluginConfig{}, errors.New(configErrorPrefix + fmt.Sprintf(format, args...))
	}

	path, err := env.pluginConfigPath()
	if err != nil {
		return fail("locating the plugin executable: %v", err)
	}
	// Lstat tells a missing file from a broken symlink, which exists.
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		return pluginConfig{}, nil
	}
	data, err := readConfigFile(path)
	if err != nil {
		return fail("reading %q: %v", path, err)
	}
	if !utf8.Valid(data) {
		return fail("%q is not valid UTF-8", path)
	}
	obj, err := decodeObject(data)
	if err != nil {
		return fail("decoding %q: %v", path, err)
	}

	keys := make([]string, 0, len(obj))
	for key := range obj {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var cfg pluginConfig
	for _, key := range keys {
		var field *string
		switch key {
		case configKeyMetadataHost:
			field = &cfg.metadataHost
		case configKeyEMFilePath:
			field = &cfg.emFilePath
		default:
			return fail("unknown key %q", key)
		}
		value, ok := asString(obj[key])
		if !ok {
			return fail("%s must be a JSON string, got %s", key, describe(obj[key]))
		}
		*field = value
	}
	return cfg, nil
}

// readConfigFile returns the content of path, which must name, after
// following symlinks, a regular file of at most maxPayloadBytes. Nothing is
// read from any other kind of file, and opening one does not block.
func readConfigFile(path string) ([]byte, error) {
	// O_NONBLOCK keeps the open from blocking on a FIFO with no writer.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxPayloadBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxPayloadBytes {
		return nil, fmt.Errorf("larger than %d bytes", maxPayloadBytes)
	}
	return data, nil
}
