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

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"
)

// This file holds the cloud config: the Google-managed JSON file named by
// --cloud-config that tells the CLI how to reach the Compute Engine metadata
// server and how to map the instance's machine type to a platform before
// engine.New. Only the CLI reads it. The engine and plugins never do, and
// GCE_METADATA_HOST plays no part.

// defaultCloudConfigPath is the cloud config used when --cloud-config is
// omitted. It is a variable so tests can point it at a temporary path.
var defaultCloudConfigPath = "/etc/gpu-health-recovery/cloud_config.json"

const (
	// cloudConfigKeyMetadataHost names the metadata server the CLI queries
	// for the lookup flags it was not given.
	cloudConfigKeyMetadataHost = "metadata_host"
	// cloudConfigKeyMachineTypePlatforms maps exact GCE machine types to the
	// platforms the CLI uses when --platform is omitted. No key other than
	// these two is allowed.
	cloudConfigKeyMachineTypePlatforms = "machine_type_platforms"
	// defaultMetadataHost is the link-local Compute Engine metadata server
	// IP, used when the cloud config omits metadata_host or sets it to "".
	defaultMetadataHost = "169.254.169.254"
	// cloudConfigErrorPrefix starts the error of every cloud config that
	// cannot be used.
	cloudConfigErrorPrefix = "invalid cloud config: "
	// maxCloudConfigBytes is the size of the largest cloud config file
	// accepted.
	maxCloudConfigBytes = 64 << 10
)

var (
	// metadataHostRE matches the host name in a metadata_host value.
	metadataHostRE = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)
	// platformIDRE matches a machine_type_platforms value, a lowercase
	// platform ID such as gb200.
	platformIDRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
)

// cloudConfig holds the settings of the cloud config.
type cloudConfig struct {
	// path is the file the settings came from, or "" for the defaults.
	path string
	// metadataHost is the host or host:port of the metadata server, as
	// parseMetadataHost returns it.
	metadataHost string
	// machineTypePlatforms maps exact GCE machine types to platform IDs, as
	// machine_type_platforms sets them. It is nil when the file has no
	// machine_type_platforms.
	machineTypePlatforms map[string]string
}

// defaultCloudConfig returns the settings used when no cloud config file
// exists, and for every key a file leaves out.
func defaultCloudConfig() cloudConfig {
	return cloudConfig{metadataHost: defaultMetadataHost}
}

// loadCloudConfig returns the cloud config of a run. path is the
// --cloud-config value, explicit says whether that flag was given, and
// unresolved lists the lookup flags the CLI still has to resolve from the
// metadata server, as unresolvedLookupFlags returns them.
//
//   - When --cloud-config is omitted and nothing is left to resolve, it
//     touches no file and returns the defaults.
//   - When --cloud-config is given, the file must exist and be valid, even
//     when nothing is left to resolve.
//   - Otherwise, nothing at path (lstat ENOENT) means the defaults, unless
//     --platform is left to resolve, and anything else there, a broken
//     symlink included, must be valid.
//   - When --platform is left to resolve, the file must also set
//     machine_type_platforms.
//
// An error starts with cloudConfigErrorPrefix and names path and the reason.
// It ends with "; pass " and the flags that let a run do without what is
// wrong: --platform alone when the default file is missing or the file has
// no machine_type_platforms, and otherwise every flag in unresolved
// when the default file cannot be read or parsed. A file named by
// --cloud-config is read even when every lookup flag is given, so its read
// and parse errors carry no hint.
func loadCloudConfig(path string, explicit bool, unresolved []string) (cloudConfig, error) {
	needPlatforms := slices.Contains(unresolved, platformFlag)
	if !explicit {
		if len(unresolved) == 0 {
			return defaultCloudConfig(), nil
		}
		// Lstat tells a missing file from a broken symlink, which exists.
		if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
			if needPlatforms {
				return cloudConfig{}, cloudConfigError(path, pathErrorReason(err), []string{platformFlag})
			}
			return defaultCloudConfig(), nil
		}
	}
	cfg, err := readCloudConfig(path)
	if err != nil {
		// Passing the flags skips only the default file.
		var hint []string
		if !explicit {
			hint = unresolved
		}
		return cloudConfig{}, cloudConfigError(path, err, hint)
	}
	if needPlatforms && cfg.machineTypePlatforms == nil {
		reason := fmt.Errorf("%s is required when %s is omitted", cloudConfigKeyMachineTypePlatforms, platformFlag)
		return cloudConfig{}, cloudConfigError(path, reason, []string{platformFlag})
	}
	cfg.path = path
	return cfg, nil
}

// cloudConfigError returns the error of the cloud config at path, which
// cannot be used for reason. It ends with "; pass <flags>" unless flags is
// empty.
func cloudConfigError(path string, reason error, flags []string) error {
	err := fmt.Errorf("%s%q: %w", cloudConfigErrorPrefix, path, reason)
	if len(flags) > 0 {
		err = fmt.Errorf("%w; pass %s", err, joinFlags(flags))
	}
	return err
}

// readCloudConfig reads the cloud config file at path and checks it.
func readCloudConfig(path string) (cloudConfig, error) {
	data, err := readCloudConfigFile(path)
	if err != nil {
		return cloudConfig{}, err
	}
	return parseCloudConfig(data)
}

// readCloudConfigFile returns the content of path, which must name a regular
// file of at most maxCloudConfigBytes. Symlinks are followed, so a Kubernetes
// ConfigMap mount works. Nothing is read from any other kind of file, and
// opening one does not block.
func readCloudConfigFile(path string) ([]byte, error) {
	// O_NONBLOCK keeps the open from blocking on a FIFO with no writer.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, pathErrorReason(err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, pathErrorReason(err)
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxCloudConfigBytes+1))
	if err != nil {
		return nil, pathErrorReason(err)
	}
	if len(data) > maxCloudConfigBytes {
		return nil, fmt.Errorf("larger than %d bytes", maxCloudConfigBytes)
	}
	return data, nil
}

// pathErrorReason returns the reason of a *fs.PathError without the operation
// and path, which the cloud config error already names.
func pathErrorReason(err error) error {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return pathErr.Err
	}
	return err
}

// parseCloudConfig parses data, the content of a cloud config file. It must be
// valid UTF-8 holding exactly one JSON object, whose keys must be
// cloudConfigKey* ones, matched case-sensitively, each at most once. When
// several keys are invalid, the error names the first in sorted order.
func parseCloudConfig(data []byte) (cloudConfig, error) {
	if !utf8.Valid(data) {
		return cloudConfig{}, errors.New("not valid UTF-8")
	}
	obj, err := decodeJSONObject(data)
	if err != nil {
		return cloudConfig{}, err
	}
	cfg := defaultCloudConfig()
	for _, key := range slices.Sorted(maps.Keys(obj)) {
		switch key {
		case cloudConfigKeyMetadataHost:
			s, ok := jsonString(obj[key])
			if !ok {
				return cloudConfig{}, fmt.Errorf("%s must be a JSON string", cloudConfigKeyMetadataHost)
			}
			host, err := parseMetadataHost(s)
			if err != nil {
				return cloudConfig{}, err
			}
			cfg.metadataHost = host
		case cloudConfigKeyMachineTypePlatforms:
			platforms, err := parseMachineTypePlatforms(obj[key])
			if err != nil {
				return cloudConfig{}, err
			}
			cfg.machineTypePlatforms = platforms
		default:
			return cloudConfig{}, fmt.Errorf("unknown key %q", truncateForError(key, maxErrorValueRunes))
		}
	}
	return cfg, nil
}

// decodeJSONObject decodes data, which must hold exactly one JSON object, into
// its top-level keys and raw values. Any other JSON value, a duplicate key, and
// anything but whitespace after the object are errors.
func decodeJSONObject(data []byte) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	tok, err := dec.Token()
	if err != nil {
		return nil, jsonInputError(err)
	}
	if tok != json.Delim('{') {
		return nil, errors.New("not a JSON object")
	}
	obj := make(map[string]json.RawMessage)
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, jsonInputError(err)
		}
		key := tok.(string)
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, jsonInputError(err)
		}
		if _, dup := obj[key]; dup {
			return nil, fmt.Errorf("duplicate key %q", truncateForError(key, maxErrorValueRunes))
		}
		obj[key] = value
	}
	// The closing '}'. With GOEXPERIMENT=nojsonv2, More reports false at a
	// premature end of input, which this read then returns as io.EOF.
	if _, err := dec.Token(); err != nil {
		return nil, jsonInputError(err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("unexpected data after the JSON object")
	}
	return obj, nil
}

// jsonInputError reports a truncated document the same way whichever
// encoding/json implementation is built in. The Go 1.27 default, backed by
// encoding/json/v2, reports one as a *json.SyntaxError (after More reports
// true) or io.ErrUnexpectedEOF, while GOEXPERIMENT=nojsonv2 reports io.EOF or
// io.ErrUnexpectedEOF.
func jsonInputError(err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return errors.New("unexpected end of JSON input")
	}
	return err
}

// jsonString returns the value of raw if it is a JSON string. null is not.
func jsonString(raw json.RawMessage) (string, bool) {
	var s string
	if raw[0] != '"' || json.Unmarshal(raw, &s) != nil {
		return "", false
	}
	return s, true
}

// parseMachineTypePlatforms returns the machine types and platforms that raw,
// the JSON value of machine_type_platforms, maps. It must be a non-empty JSON
// object with no duplicate keys, whose keys match gceNameRE and whose values
// are JSON strings that match platformIDRE. When several entries are invalid,
// the error names the first key in sorted order.
func parseMachineTypePlatforms(raw json.RawMessage) (map[string]string, error) {
	obj, err := decodeJSONObject(raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", cloudConfigKeyMachineTypePlatforms, err)
	}
	if len(obj) == 0 {
		return nil, fmt.Errorf("%s must not be empty", cloudConfigKeyMachineTypePlatforms)
	}
	platforms := make(map[string]string, len(obj))
	for _, machineType := range slices.Sorted(maps.Keys(obj)) {
		key := truncateForError(machineType, maxErrorValueRunes)
		if !gceNameRE.MatchString(machineType) {
			return nil, fmt.Errorf("%s key %q is not a valid GCE machine type (%s)", cloudConfigKeyMachineTypePlatforms, key, gceNameRE)
		}
		platform, ok := jsonString(obj[machineType])
		if !ok {
			return nil, fmt.Errorf("%s[%q] must be a JSON string", cloudConfigKeyMachineTypePlatforms, key)
		}
		if !platformIDRE.MatchString(platform) {
			return nil, fmt.Errorf("%s[%q] value %q is not a lowercase platform ID (%s)", cloudConfigKeyMachineTypePlatforms, key, truncateForError(platform, maxErrorValueRunes), platformIDRE)
		}
		platforms[machineType] = platform
	}
	return platforms, nil
}

// parseMetadataHost validates rawHost, a metadata_host value, and returns the
// normalized host or host:port to query. An empty value returns
// defaultMetadataHost. A leading lowercase "http://" is stripped, and the rest
// must be a host, host:port, or bracketed IPv6 address with an optional port.
// Other schemes, paths, queries, fragments, userinfo, whitespace (a value of
// only whitespace included), control and non-ASCII characters, unbracketed
// IPv6 addresses, and invalid ports are errors.
func parseMetadataHost(rawHost string) (string, error) {
	if rawHost == "" {
		return defaultMetadataHost, nil
	}
	fail := func(err error) (string, error) {
		return "", fmt.Errorf("invalid %s %q: %v", cloudConfigKeyMetadataHost, truncateForError(rawHost, maxErrorValueRunes), err)
	}

	rest := strings.TrimPrefix(rawHost, "http://")
	if i := strings.Index(rest, "://"); i >= 0 && !strings.ContainsAny(rest[:i], "/?#") {
		return fail(fmt.Errorf("scheme %q is not supported", truncateForError(rest[:i], maxErrorValueRunes)))
	}
	if rest == "" {
		return fail(errors.New("host is empty"))
	}
	if err := validateMetadataHostURL(rest); err != nil {
		return fail(err)
	}
	return rest, nil
}

func validateMetadataHostURL(rest string) error {
	u, err := url.Parse("http://" + rest)
	if err != nil || u.Host != rest || strings.Contains(rest, "%") {
		return errors.New("must be a host or host:port")
	}
	if err := parsePort(u.Port(), strings.HasSuffix(rest, ":")); err != nil {
		return err
	}
	host := u.Hostname()
	if strings.HasPrefix(rest, "[") {
		addr, err := netip.ParseAddr(host)
		if err != nil || !addr.Is6() {
			return fmt.Errorf("invalid IPv6 address %q", truncateForError(host, maxErrorValueRunes))
		}
		return nil
	}
	if !metadataHostRE.MatchString(host) || strings.Trim(host, ".") == "" {
		return fmt.Errorf("invalid host %q", truncateForError(host, maxErrorValueRunes))
	}
	return nil
}

func parsePort(port string, trailingColon bool) error {
	if port == "" && !trailingColon {
		return nil
	}
	if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
		return fmt.Errorf("invalid port %q", truncateForError(port, maxErrorValueRunes))
	}
	return nil
}
