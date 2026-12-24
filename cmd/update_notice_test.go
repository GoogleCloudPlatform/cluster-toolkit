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
	"bytes"
	"context"
	"errors"
	"hpc-toolkit/pkg/shell"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"time"

	. "gopkg.in/check.v1"
)

func (s *MySuite) TestIsNewerVersion(c *C) {
	cases := []struct {
		latest, current string
		want            bool
	}{
		{"1.112.0", "v1.111.0", true},
		{"1.111.1", "v1.111.0", true},
		{"2.0.0", "v1.111.0", true},
		{"1.111.0", "v1.111.0", false},
		{"1.110.9", "v1.111.0", false},
		{"1.9.0", "v1.10.0", false}, // numbers, not strings
		{"1.112.0rc1", "v1.111.0", false},
		{"1.112.0.dev1", "v1.111.0", false},
		{"", "v1.111.0", false},
		{"1.112.0", "- not built from official release", false},
		{"1.112.0", "", false},
	}
	for _, tc := range cases {
		c.Check(isNewerVersion(tc.latest, tc.current), Equals, tc.want, Commentf("%q vs %q", tc.latest, tc.current))
	}
}

func (s *MySuite) TestUpdateCheckEnabled(c *C) {
	env := func(vars map[string]string) func(string) string {
		return func(k string) string { return vars[k] }
	}
	none := env(nil)
	c.Check(updateCheckEnabled("v1.111.0", []string{"deploy", "x.yaml"}, none), Equals, true)
	c.Check(updateCheckEnabled("v1.111.0", nil, none), Equals, true)

	// Source and development builds.
	for _, v := range []string{"", "- not built from official release", "(official binary distribution)", "v1.111.0-3-gabc", "v1.110.0.dev1"} {
		c.Check(updateCheckEnabled(v, nil, none), Equals, false, Commentf("%q", v))
	}
	// Turned off.
	for _, vars := range []map[string]string{
		{UpdateCheckEnvVar: "1"}, {UpdateCheckEnvVar: "true"}, {UpdateCheckEnvVar: "yes"},
		{"CI": "true"}, {"CI": "1"},
		{shell.AirGappedEnvVar: "true"},
	} {
		c.Check(updateCheckEnabled("v1.111.0", nil, env(vars)), Equals, false, Commentf("%v", vars))
	}
	// Explicitly on, or unrelated values.
	c.Check(updateCheckEnabled("v1.111.0", nil, env(map[string]string{UpdateCheckEnvVar: "0", "CI": "false"})), Equals, true)
	// Shell completion.
	c.Check(updateCheckEnabled("v1.111.0", []string{"__complete", "dep"}, none), Equals, false)
	c.Check(updateCheckEnabled("v1.111.0", []string{"__completeNoDesc"}, none), Equals, false)
	c.Check(updateCheckEnabled("v1.111.0", []string{"completion", "bash"}, none), Equals, false)
}

func (s *MySuite) TestUpgradeHint(c *C) {
	cases := map[string]string{
		"": "download it from " + githubLatestRelease,
		"/home/a/.local/share/uv/tools/google-cloud-cluster-toolkit/share/cluster-toolkit":            "uv tool upgrade google-cloud-cluster-toolkit",
		`C:\Users\a\AppData\Roaming\uv\tools\google-cloud-cluster-toolkit\share\cluster-toolkit`:      "uv tool upgrade google-cloud-cluster-toolkit",
		"/home/a/.local/share/pipx/venvs/google-cloud-cluster-toolkit/share/cluster-toolkit":          "pipx upgrade google-cloud-cluster-toolkit",
		`C:\Users\a\AppData\Local\pipx\pipx\venvs\google-cloud-cluster-toolkit\share\cluster-toolkit`: "pipx upgrade google-cloud-cluster-toolkit",
		"/home/a/.cache/uv/archive-v0/abc/share/cluster-toolkit":                                      "uvx --refresh --from google-cloud-cluster-toolkit gcluster",
		`C:\Users\a\AppData\Local\uv\cache\archive-v0\abc\share\cluster-toolkit`:                      "uvx --refresh --from google-cloud-cluster-toolkit gcluster",
		"/home/a/venv/share/cluster-toolkit":                                                          "pip install --upgrade google-cloud-cluster-toolkit",
		`C:\Users\a\AppData\Roaming\Python\share\cluster-toolkit`:                                     "pip install --upgrade google-cloud-cluster-toolkit",
	}
	for dir, want := range cases {
		c.Check(upgradeHint(filepath.FromSlash(dir)), Equals, want, Commentf("%q", dir))
	}
}

func (s *MySuite) TestFetchLatestVersion(c *C) {
	var gotUA string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA = r.Header.Get("User-Agent")
		switch r.URL.Path {
		case "/ok":
			_, _ = w.Write([]byte(`{"info": {"version": "1.112.0", "summary": "x"}, "releases": {"1.0.0": []}}`))
		case "/pre":
			_, _ = w.Write([]byte(`{"info": {"version": "1.112.0rc1"}}`))
		case "/bad":
			_, _ = w.Write([]byte(`not json`))
		case "/slow":
			time.Sleep(500 * time.Millisecond)
			_, _ = w.Write([]byte(`{"info": {"version": "1.112.0"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	ctx := context.Background()

	v, err := fetchLatestVersion(ctx, srv.Client(), srv.URL+"/ok", "gcluster/1.111.0")
	c.Check(err, IsNil)
	c.Check(v, Equals, "1.112.0")
	c.Check(gotUA, Equals, "gcluster/1.111.0")

	for _, path := range []string{"/pre", "/bad", "/missing"} {
		_, err := fetchLatestVersion(ctx, srv.Client(), srv.URL+path, "ua")
		c.Check(err, NotNil, Commentf(path))
	}

	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	_, err = fetchLatestVersion(short, srv.Client(), srv.URL+"/slow", "ua")
	c.Check(err, NotNil)
}

// waitFetched waits until the background fetch of u has finished, and leaves
// its result for finish.
func waitFetched(u *updateCheck) {
	if u.result != nil {
		latest := <-u.result
		u.result <- latest
	}
}

func (s *MySuite) TestUpdateCheckFetchesAndNotifies(c *C) {
	cache := filepath.Join(c.MkDir(), "cluster-toolkit", updateCacheFile)
	now := time.Date(2027, 1, 10, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	none := func(string) string { return "" }
	share := func() string {
		return "/home/a/.local/share/uv/tools/google-cloud-cluster-toolkit/share/cluster-toolkit"
	}
	fetches := 0
	fetch := func(context.Context) (string, error) { fetches++; return "1.112.0", nil }

	// No cache: fetch, notify, save.
	u := startUpdateCheck("v1.111.0", nil, none, cache, clock, fetch)
	c.Assert(u, NotNil)
	waitFetched(u)
	var out bytes.Buffer
	u.finish(&out, share)
	c.Check(fetches, Equals, 1)
	c.Check(out.String(), Matches, `(?s)\nA new gcluster version is available: v1\.111\.0 -> v1\.112\.0\. To upgrade: uv tool upgrade google-cloud-cluster-toolkit\n.*GCLUSTER_NO_UPDATE_CHECK=1.*`)
	saved := readUpdateCache(cache)
	c.Check(saved.Latest, Equals, "1.112.0")
	c.Check(saved.CheckedAt.Equal(now), Equals, true)
	c.Check(saved.NotifiedAt.Equal(now), Equals, true)

	// An hour later: no fetch (cache is fresh) and no notice (one a day).
	now = now.Add(time.Hour)
	u = startUpdateCheck("v1.111.0", nil, none, cache, clock, fetch)
	out.Reset()
	u.finish(&out, share)
	c.Check(fetches, Equals, 1)
	c.Check(out.String(), Equals, "")

	// A day later: fetch again and notify again.
	now = now.Add(updateCheckInterval)
	u = startUpdateCheck("v1.111.0", nil, none, cache, clock, fetch)
	waitFetched(u)
	out.Reset()
	u.finish(&out, share)
	c.Check(fetches, Equals, 2)
	c.Check(out.String(), Matches, `(?s).*v1\.112\.0.*`)

	// Already on the latest version: nothing.
	now = now.Add(2 * updateCheckInterval)
	u = startUpdateCheck("v1.112.0", nil, none, cache, clock, fetch)
	waitFetched(u)
	out.Reset()
	u.finish(&out, share)
	c.Check(out.String(), Equals, "")
}

func (s *MySuite) TestUpdateCheckUsesCacheForShortCommands(c *C) {
	cache := filepath.Join(c.MkDir(), updateCacheFile)
	now := time.Date(2027, 1, 10, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	none := func(string) string { return "" }
	noShare := func() string { return "" }

	// The fetch doesn't finish before the command does: finish doesn't wait,
	// prints nothing and saves nothing.
	release := make(chan struct{})
	slow := func(context.Context) (string, error) { <-release; return "1.112.0", nil }
	u := startUpdateCheck("v1.111.0", nil, none, cache, clock, slow)
	var out bytes.Buffer
	done := make(chan struct{})
	go func() { u.finish(&out, noShare); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		c.Fatal("finish waited for the fetch")
	}
	close(release)
	c.Check(out.String(), Equals, "")
	_, err := os.Stat(cache)
	c.Check(os.IsNotExist(err), Equals, true)

	// A stale cache that already knows a newer version: the notice comes from
	// the cache even though this fetch fails.
	writeUpdateCache(cache, updateCache{CheckedAt: now.Add(-48 * time.Hour), Latest: "1.112.0"})
	failing := func(context.Context) (string, error) { return "", errors.New("offline") }
	u = startUpdateCheck("v1.111.0", nil, none, cache, clock, failing)
	waitFetched(u)
	out.Reset()
	u.finish(&out, noShare)
	c.Check(out.String(), Matches, `(?s).*v1\.112\.0\. To upgrade: download it from https://github\.com/GoogleCloudPlatform/cluster-toolkit/releases/latest\n.*`)
	saved := readUpdateCache(cache)
	c.Check(saved.CheckedAt.Equal(now.Add(-48*time.Hour)), Equals, true) // the failed fetch isn't recorded
	c.Check(saved.NotifiedAt.Equal(now), Equals, true)

	// A broken cache file counts as empty.
	c.Assert(os.WriteFile(cache, []byte("{"), 0o644), IsNil)
	c.Check(readUpdateCache(cache), DeepEquals, updateCache{})
}

func (s *MySuite) TestUpdateCheckOff(c *C) {
	cache := filepath.Join(c.MkDir(), updateCacheFile)
	fetch := func(context.Context) (string, error) {
		c.Error("fetched although the update check is off")
		return "", nil
	}
	off := func(k string) string { return map[string]string{UpdateCheckEnvVar: "1"}[k] }
	u := startUpdateCheck("v1.111.0", nil, off, cache, time.Now, fetch)
	c.Check(u, IsNil)
	u.finish(&bytes.Buffer{}, func() string { return "" }) // a nil check does nothing
	c.Check(startUpdateCheck("v1.111.0", nil, func(string) string { return "" }, "", time.Now, fetch), IsNil)
	_, err := os.Stat(cache)
	c.Check(os.IsNotExist(err), Equals, true)
}
