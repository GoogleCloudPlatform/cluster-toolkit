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

package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"hpc-toolkit/pkg/shell"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// The update notice tells users of a release build when a newer gcluster is on
// PyPI (the PyPI and GitHub releases have the same versions), with the command
// that upgrades their install. It never blocks a command or changes its exit
// code:
//   - the latest version is fetched at most once a day, in the background while
//     the command runs, with a short timeout; a command that ends first doesn't
//     wait for it;
//   - the result is cached, so short commands still get the notice;
//   - the notice is printed to stderr at most once a day;
//   - errors and offline machines are silent.
//
// It is off for source and development builds, in CI (CI=true), in air-gapped
// mode (GCLUSTER_AIR_GAPPED) and with GCLUSTER_NO_UPDATE_CHECK=1.

const (
	// UpdateCheckEnvVar turns the update notice off when set to 1, true, yes or on.
	UpdateCheckEnvVar   = "GCLUSTER_NO_UPDATE_CHECK"
	pypiProjectURL      = "https://pypi.org/pypi/google-cloud-cluster-toolkit/json"
	updateCheckInterval = 24 * time.Hour
	updateNoticeEvery   = 24 * time.Hour
	updateFetchTimeout  = time.Second
	updateCacheFile     = "update-check.json"
	pypiPackageName     = "google-cloud-cluster-toolkit"
	githubLatestRelease = "https://github.com/GoogleCloudPlatform/cluster-toolkit/releases/latest"
)

var releaseVersionRe = regexp.MustCompile(`^v?(\d+)\.(\d+)\.(\d+)$`)

// parseReleaseVersion returns the numbers of a release version like v1.112.0 or
// 1.112.0, or false for anything else (dev builds, pre-releases, empty).
func parseReleaseVersion(v string) ([3]int, bool) {
	var out [3]int
	m := releaseVersionRe.FindStringSubmatch(strings.TrimSpace(v))
	if m == nil {
		return out, false
	}
	for i := range out {
		n, err := strconv.Atoi(m[i+1])
		if err != nil {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

// isNewerVersion reports whether the release version latest is newer than
// current. Anything that isn't a release version is never newer.
func isNewerVersion(latest, current string) bool {
	l, ok1 := parseReleaseVersion(latest)
	c, ok2 := parseReleaseVersion(current)
	if !ok1 || !ok2 {
		return false
	}
	for i := range l {
		if l[i] != c[i] {
			return l[i] > c[i]
		}
	}
	return false
}

// updateCache is what update-check.json in the cluster-toolkit cache folder
// holds.
type updateCache struct {
	CheckedAt  time.Time `json:"checked_at,omitempty"`  // last successful fetch
	Latest     string    `json:"latest,omitempty"`      // latest version on PyPI then
	NotifiedAt time.Time `json:"notified_at,omitempty"` // last notice printed
}

func readUpdateCache(path string) updateCache {
	var c updateCache
	if data, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(data, &c) // a broken file is treated as empty
	}
	return c
}

// writeUpdateCache writes c to path through a temporary file, so two gcluster
// processes never leave a half-written file.
func writeUpdateCache(path string, c updateCache) {
	data, err := json.Marshal(c)
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), updateCacheFile+".*")
	if err != nil {
		return
	}
	_, werr := tmp.Write(data)
	cerr := tmp.Close()
	if werr != nil || cerr != nil || os.Rename(tmp.Name(), path) != nil {
		_ = os.Remove(tmp.Name())
	}
}

// fetchLatestVersion returns info.version from the PyPI JSON API at url.
func fetchLatestVersion(ctx context.Context, client *http.Client, url, userAgent string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent)
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s: %s", url, resp.Status)
	}
	var body struct {
		Info struct {
			Version string `json:"version"`
		} `json:"info"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 10<<20)).Decode(&body); err != nil {
		return "", err
	}
	if _, ok := parseReleaseVersion(body.Info.Version); !ok {
		return "", fmt.Errorf("unexpected version %q from %s", body.Info.Version, url)
	}
	return body.Info.Version, nil
}

// updateCheckEnabled reports whether the update notice is on for a build with
// version current and command-line arguments args (without the program name).
func updateCheckEnabled(current string, args []string, getenv func(string) string) bool {
	if _, ok := parseReleaseVersion(current); !ok {
		return false // source and development builds
	}
	if off, _ := shell.ParseBoolEnv(getenv(UpdateCheckEnvVar)); off {
		return false
	}
	if ci, _ := shell.ParseBoolEnv(getenv("CI")); ci {
		return false
	}
	if shell.IsAirGappedEnv(getenv) {
		return false
	}
	// Shell completion runs on every <Tab> and its output is parsed.
	if len(args) > 0 && (strings.HasPrefix(args[0], "__complete") || args[0] == "completion") {
		return false
	}
	return true
}

// upgradeHint returns how to upgrade a gcluster whose installed examples are in
// shareDir (see installedShareDir; "" for release bundles).
func upgradeHint(shareDir string) string {
	// Windows paths use \; compare with / on every OS.
	dir := strings.ToLower(strings.ReplaceAll(shareDir, `\`, "/"))
	switch {
	case dir == "":
		return "download it from " + githubLatestRelease
	case strings.Contains(dir, "/uv/tools/"):
		return "uv tool upgrade " + pypiPackageName
	case strings.Contains(dir, "/pipx/venvs/"):
		return "pipx upgrade " + pypiPackageName
	case strings.Contains(dir, "/uv/cache/") || strings.Contains(dir, "/caches/uv/") || strings.Contains(dir, "/.cache/uv/"):
		return "uvx --refresh --from " + pypiPackageName + " gcluster"
	default:
		return "pip install --upgrade " + pypiPackageName
	}
}

// updateCheck is an update check started by startUpdateCheck. A nil
// *updateCheck does nothing.
type updateCheck struct {
	current   string
	cachePath string
	now       func() time.Time
	cache     updateCache
	result    chan string // the fetched latest version, or "" on error
}

// startUpdateCheck starts the update check for a build with version current, or
// returns nil when it is off. It fetches the latest version in the background
// if the cached one is older than updateCheckInterval.
func startUpdateCheck(current string, args []string, getenv func(string) string,
	cachePath string, now func() time.Time, fetch func(context.Context) (string, error)) *updateCheck {
	if !updateCheckEnabled(current, args, getenv) || cachePath == "" {
		return nil
	}
	u := &updateCheck{current: current, cachePath: cachePath, now: now, cache: readUpdateCache(cachePath)}
	if age := now().Sub(u.cache.CheckedAt); age >= 0 && age < updateCheckInterval {
		return u // the cached version is recent enough
	}
	u.result = make(chan string, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), updateFetchTimeout)
		defer cancel()
		latest, err := fetch(ctx)
		if err != nil {
			latest = ""
		}
		u.result <- latest
	}()
	return u
}

// finish prints the update notice to w if a newer version is known and no
// notice was printed in the last updateNoticeEvery, and saves what it learned.
// shareDir returns the installed examples folder (see upgradeHint); it is only
// called when a notice is printed. finish doesn't wait for a fetch that hasn't
// finished: the next command retries.
func (u *updateCheck) finish(w io.Writer, shareDir func() string) {
	if u == nil {
		return
	}
	changed := false
	if u.result != nil {
		select {
		case latest := <-u.result:
			if latest != "" {
				u.cache.Latest, u.cache.CheckedAt = latest, u.now()
				changed = true
			}
		default:
		}
	}
	if isNewerVersion(u.cache.Latest, u.current) {
		if age := u.now().Sub(u.cache.NotifiedAt); age < 0 || age >= updateNoticeEvery {
			fmt.Fprintf(w, "\nA new gcluster version is available: %s -> v%s. To upgrade: %s\n(Set %s=1 to turn off this notice.)\n",
				u.current, strings.TrimPrefix(u.cache.Latest, "v"), upgradeHint(shareDir()), UpdateCheckEnvVar)
			u.cache.NotifiedAt = u.now()
			changed = true
		}
	}
	if changed {
		writeUpdateCache(u.cachePath, u.cache)
	}
}

// updateCachePath returns the update check's cache file in the cluster-toolkit
// cache folder, or "" if there is no cache folder.
func updateCachePath() string {
	dir, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "cluster-toolkit", updateCacheFile)
}

// startDefaultUpdateCheck starts the update check of the running gcluster.
func startDefaultUpdateCheck() *updateCheck {
	client := &http.Client{Timeout: updateFetchTimeout}
	userAgent := "gcluster/" + strings.TrimPrefix(GitTagVersion, "v")
	return startUpdateCheck(GitTagVersion, os.Args[1:], os.Getenv, updateCachePath(), time.Now,
		func(ctx context.Context) (string, error) {
			return fetchLatestVersion(ctx, client, pypiProjectURL, userAgent)
		})
}
