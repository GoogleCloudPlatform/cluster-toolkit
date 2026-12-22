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
	"encoding/json"
	"hpc-toolkit/pkg/catalog"
	"hpc-toolkit/pkg/telemetry"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"github.com/spf13/cobra"
	. "gopkg.in/check.v1"
)

const installedTestBlueprint = `blueprint_name: installed-test
vars:
  project_id: test-project
  deployment_name: installed-test
  region: us-central1
  zone: us-central1-a
deployment_groups:
- group: primary
  modules:
  - id: network
    source: modules/network/vpc
`

// fakeInstall creates <prefix>/share/cluster-toolkit with one core and one
// community example, makes gcluster run as <prefix>/bin/gcluster (so
// installedShareDir finds the share folder), and changes to an empty working
// directory. It returns the share folder and a function that
// undoes the changes.
func fakeInstall(c *C) (string, func()) {
	prefix := c.MkDir()
	share := filepath.Join(prefix, "share", "cluster-toolkit")
	for _, f := range []string{
		filepath.Join("examples", "hpc-test.yaml"),
		filepath.Join("examples", "test-deployment.yaml"),
		filepath.Join("community", "examples", "community-test.yaml"),
	} {
		full := filepath.Join(share, f)
		c.Assert(os.MkdirAll(filepath.Dir(full), 0o755), IsNil)
		c.Assert(os.WriteFile(full, []byte(installedTestBlueprint), 0o644), IsNil)
	}

	origExe := gclusterExecutable
	gclusterExecutable = func() string { return filepath.Join(prefix, "bin", "gcluster") }
	origWD, err := os.Getwd()
	c.Assert(err, IsNil)
	c.Assert(os.Chdir(c.MkDir()), IsNil)
	return share, func() {
		gclusterExecutable = origExe
		_ = os.Chdir(origWD)
	}
}

// noInstall makes gcluster run from a folder without installed examples. The
// change is undone by the restore function of fakeInstall.
func noInstall(c *C) {
	exe := filepath.Join(c.MkDir(), "bin", "gcluster")
	gclusterExecutable = func() string { return exe }
}

func (s *MySuite) TestFindExampleInInstall(c *C) {
	share, restore := fakeInstall(c)
	defer restore()
	c.Assert(os.MkdirAll(filepath.Join(share, "examples", "sub"), 0o755), IsNil)

	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"examples/hpc-test.yaml", filepath.Join(share, "examples", "hpc-test.yaml"), true},
		{"./examples/hpc-test.yaml", filepath.Join(share, "examples", "hpc-test.yaml"), true},
		{"community/examples/community-test.yaml", filepath.Join(share, "community", "examples", "community-test.yaml"), true},
		{"examples/missing.yaml", "", false},
		{"examples", "", false},                                 // a folder, not a file
		{"examples/sub", "", false},                             // a folder under examples/
		{"hpc-test.yaml", "", false},                            // not under examples/
		{"modules/network/vpc/main.tf", "", false},              // not an example
		{"examples/../../../etc/passwd", "", false},             // can't leave the examples folders
		{filepath.Join(share, "examples", "x.yaml"), "", false}, // absolute paths are used as given
		{"", "", false},
	}
	for _, tc := range cases {
		got, ok := findExample(tc.in)
		c.Check(ok, Equals, tc.ok, Commentf("input %q", tc.in))
		c.Check(got, Equals, tc.want, Commentf("input %q", tc.in))
	}
}

func (s *MySuite) TestFindExampleWithoutInstall(c *C) {
	_, restore := fakeInstall(c)
	defer restore()
	noInstall(c)

	_, ok := findExample("examples/hpc-test.yaml")
	c.Check(ok, Equals, false)
}

func (s *MySuite) TestResolveBlueprintPathPrefersLocalFile(c *C) {
	share, restore := fakeInstall(c)
	defer restore()

	// Not in the working directory: the installed example is used.
	c.Check(resolveBlueprintPath("examples/hpc-test.yaml"), Equals, filepath.Join(share, "examples", "hpc-test.yaml"))

	// A local file with the same path wins.
	c.Assert(os.MkdirAll("examples", 0o755), IsNil)
	c.Assert(os.WriteFile(filepath.Join("examples", "hpc-test.yaml"), []byte("x"), 0o644), IsNil)
	c.Check(resolveBlueprintPath("examples/hpc-test.yaml"), Equals, "examples/hpc-test.yaml")

	// Unknown paths are returned unchanged, so the usual "does not exist" error follows.
	c.Check(resolveBlueprintPath("examples/missing.yaml"), Equals, "examples/missing.yaml")
}

func (s *MySuite) TestCheckExistsAcceptsInstalledExample(c *C) {
	_, restore := fakeInstall(c)
	defer restore()

	c.Check(checkExists(&cobra.Command{}, []string{"examples/hpc-test.yaml"}), IsNil)
	err := checkExists(&cobra.Command{}, []string{"examples/missing.yaml"})
	c.Assert(err, NotNil)
	c.Check(err.Error(), Matches, `"examples/missing.yaml" does not exist; run '.*explain' to list the available blueprints`)
	// Other paths keep the plain message.
	err = checkExists(&cobra.Command{}, []string{"missing.yaml"})
	c.Assert(err, NotNil)
	c.Check(err.Error(), Equals, `"missing.yaml" does not exist`)

	// expand checks the path the same way as create and deploy.
	c.Check(expandCmd.Args(expandCmd, []string{"examples/hpc-test.yaml"}), IsNil)
	c.Check(expandCmd.Args(expandCmd, []string{"examples/missing.yaml"}), NotNil)
}

func (s *MySuite) TestIsInstalledFile(c *C) {
	share, restore := fakeInstall(c)
	defer restore()

	c.Check(isInstalledFile(filepath.Join(share, "examples", "hpc-test.yaml")), Equals, true)
	c.Check(isInstalledFile(filepath.Join(share, "..", "other.yaml")), Equals, false)
	c.Check(isInstalledFile(filepath.Join(share+"-other", "x.yaml")), Equals, false)
	c.Check(isInstalledFile("examples/hpc-test.yaml"), Equals, false) // relative to the working directory
}

// makeShare creates an installed examples folder at dir.
func makeShare(c *C, dir string) {
	for _, d := range []string{"examples", filepath.Join("community", "examples")} {
		c.Assert(os.MkdirAll(filepath.Join(dir, d), 0o755), IsNil)
	}
}

func (s *MySuite) TestShareDirFor(c *C) {
	share := func(base string) string { return filepath.Join(base, "share", "cluster-toolkit") }
	unix := []string{"linux", "darwin"}
	all := []string{"linux", "darwin", "windows"}
	cases := []struct {
		name   string
		goos   []string                 // runtime.GOOS values to check
		exe    func(root string) string // the gcluster binary, relative to a temp root
		shares func(root string) []string
		want   func(root string) string
	}{
		{
			name:   "venv, Python install, pip --user, uv or pipx (bin)",
			goos:   all,
			exe:    func(r string) string { return filepath.Join(r, "venv", "bin", "gcluster") },
			shares: func(r string) []string { return []string{share(filepath.Join(r, "venv"))} },
			want:   func(r string) string { return share(filepath.Join(r, "venv")) },
		},
		{
			name:   "Windows venv or Python install (Scripts)",
			goos:   []string{"windows"},
			exe:    func(r string) string { return filepath.Join(r, "venv", "Scripts", "gcluster.exe") },
			shares: func(r string) []string { return []string{share(filepath.Join(r, "venv"))} },
			want:   func(r string) string { return share(filepath.Join(r, "venv")) },
		},
		{
			name:   "Windows pip --user",
			goos:   []string{"windows"},
			exe:    func(r string) string { return filepath.Join(r, "Python", "Python311", "Scripts", "gcluster.exe") },
			shares: func(r string) []string { return []string{share(filepath.Join(r, "Python"))} },
			want:   func(r string) string { return share(filepath.Join(r, "Python")) },
		},
		{
			name: "Windows: the folder next to Scripts wins over two folders up",
			goos: []string{"windows"},
			exe:  func(r string) string { return filepath.Join(r, "Python", "Python311", "Scripts", "gcluster.exe") },
			shares: func(r string) []string {
				return []string{share(filepath.Join(r, "Python", "Python311")), share(filepath.Join(r, "Python"))}
			},
			want: func(r string) string { return share(filepath.Join(r, "Python", "Python311")) },
		},
		{
			name: "only the folder next to bin is used",
			goos: unix,
			exe:  func(r string) string { return filepath.Join(r, "a", "b", "bin", "gcluster") },
			shares: func(r string) []string {
				return []string{share(filepath.Join(r, "a", "b")), share(filepath.Join(r, "a"))}
			},
			want: func(r string) string { return share(filepath.Join(r, "a", "b")) },
		},
		{
			name:   "not installed with examples",
			goos:   all,
			exe:    func(r string) string { return filepath.Join(r, "usr", "local", "bin", "gcluster") },
			shares: func(r string) []string { return nil },
			want:   func(r string) string { return "" },
		},
	}
	for _, tc := range cases {
		root := c.MkDir()
		for _, d := range tc.shares(root) {
			makeShare(c, d)
		}
		for _, goos := range tc.goos {
			c.Check(shareDirFor(tc.exe(root), goos), Equals, tc.want(root), Commentf("%s (%s)", tc.name, goos))
		}
	}

	// A share folder without the example folders doesn't count.
	root := c.MkDir()
	c.Assert(os.MkdirAll(share(root), 0o755), IsNil)
	c.Check(shareDirFor(filepath.Join(root, "bin", "gcluster"), "linux"), Equals, "")

	// Two folders up is only for pip --user on Windows (Python3XX\Scripts).
	root = c.MkDir()
	makeShare(c, share(root))
	userExe := filepath.Join(root, "Python311", "Scripts", "gcluster.exe")
	c.Check(shareDirFor(userExe, "windows"), Equals, share(root))
	c.Check(shareDirFor(userExe, "linux"), Equals, "")
	c.Check(shareDirFor(filepath.Join(root, "x", "bin", "gcluster"), "linux"), Equals, "")
	c.Check(shareDirFor(filepath.Join(root, "x", "Scripts", "gcluster.exe"), "windows"), Equals, "")
}

// makeToolEnv creates a uv or pipx environment at env, with Scripts\gcluster.exe
// of the given size filled with the byte b and, if withShare, the installed
// examples.
func makeToolEnv(c *C, env string, size int, b byte, withShare bool) {
	c.Assert(os.MkdirAll(filepath.Join(env, "Scripts"), 0o755), IsNil)
	c.Assert(os.WriteFile(filepath.Join(env, "Scripts", "gcluster.exe"), bytes.Repeat([]byte{b}, size), 0o755), IsNil)
	if withShare {
		makeShare(c, filepath.Join(env, "share", "cluster-toolkit"))
	}
}

// makeExe writes a gcluster.exe of the given size filled with the byte b.
func makeExe(c *C, exe string, size int, b byte) {
	c.Assert(os.MkdirAll(filepath.Dir(exe), 0o755), IsNil)
	c.Assert(os.WriteFile(exe, bytes.Repeat([]byte{b}, size), 0o755), IsNil)
}

func (s *MySuite) TestCopiedToolShareDir(c *C) {
	const size = 64
	cases := []struct {
		name string
		vars map[string]string // environment variables, relative to a temp root
		env  string            // where uv or pipx created the environment
	}{
		{"uv, UV_TOOL_DIR", map[string]string{"UV_TOOL_DIR": "uvtools"}, filepath.Join("uvtools", toolEnvName)},
		{"uv default", map[string]string{"APPDATA": "Roaming"}, filepath.Join("Roaming", "uv", "tools", toolEnvName)},
		{"uv before 0.5", map[string]string{"APPDATA": "Roaming"}, filepath.Join("Roaming", "uv", "data", "tools", toolEnvName)},
		{"pipx, PIPX_HOME", map[string]string{"PIPX_HOME": "px"}, filepath.Join("px", "venvs", toolEnvName)},
		{"pipx default", map[string]string{"LOCALAPPDATA": "Local"}, filepath.Join("Local", "pipx", "pipx", "venvs", toolEnvName)},
		{"older pipx", map[string]string{"USERPROFILE": "me"}, filepath.Join("me", "pipx", "venvs", toolEnvName)},
		{"older pipx, .local", map[string]string{"USERPROFILE": "me"}, filepath.Join("me", ".local", "pipx", "venvs", toolEnvName)},
	}
	for _, tc := range cases {
		root := c.MkDir()
		getenv := func(k string) string {
			if v, ok := tc.vars[k]; ok {
				return filepath.Join(root, v)
			}
			return ""
		}
		exe := filepath.Join(root, "bin", "gcluster.exe") // the copy on PATH
		makeExe(c, exe, size, 'a')
		env := filepath.Join(root, tc.env)
		share := filepath.Join(env, "share", "cluster-toolkit")

		c.Check(copiedToolShareDir(exe, getenv), Equals, "", Commentf("%s: no environment", tc.name))
		makeToolEnv(c, env, size, 'a', false)
		c.Check(copiedToolShareDir(exe, getenv), Equals, "", Commentf("%s: no examples", tc.name))
		makeToolEnv(c, env, size+1, 'a', true)
		c.Check(copiedToolShareDir(exe, getenv), Equals, "", Commentf("%s: other size", tc.name))
		makeToolEnv(c, env, size, 'a', true)
		c.Check(copiedToolShareDir(exe, getenv), Equals, share, Commentf(tc.name))
		c.Check(copiedToolShareDir(filepath.Join(root, "missing.exe"), getenv), Equals, "", Commentf("%s: no binary", tc.name))
	}

	twoEnvs := func(uvByte, pipxByte byte) (string, func(string) string, string, string) {
		root := c.MkDir()
		getenv := func(k string) string {
			return map[string]string{"UV_TOOL_DIR": filepath.Join(root, "uv"), "PIPX_HOME": filepath.Join(root, "px")}[k]
		}
		exe := filepath.Join(root, "bin", "gcluster.exe")
		makeExe(c, exe, size, 'a')
		uvEnv := filepath.Join(root, "uv", toolEnvName)
		pipxEnv := filepath.Join(root, "px", "venvs", toolEnvName)
		makeToolEnv(c, uvEnv, size, uvByte, true)
		makeToolEnv(c, pipxEnv, size, pipxByte, true)
		return exe, getenv, filepath.Join(uvEnv, "share", "cluster-toolkit"), filepath.Join(pipxEnv, "share", "cluster-toolkit")
	}

	// Builds of different releases can have the same size: an older uv install
	// of the same size, found first, must not be used.
	exe, getenv, _, pipxShare := twoEnvs('b', 'a')
	c.Check(copiedToolShareDir(exe, getenv), Equals, pipxShare)
	c.Check(copiedToolShareDir(exe, func(string) string { return "" }), Equals, "")

	// Same size, different bytes, and nothing else: no match.
	exe, getenv, _, _ = twoEnvs('b', 'c')
	c.Check(copiedToolShareDir(exe, getenv), Equals, "")

	// A hard link to the environment's binary is the same file.
	exe, getenv, uvShare, _ := twoEnvs('a', 'a')
	c.Assert(os.Remove(exe), IsNil)
	if err := os.Link(filepath.Join(filepath.Dir(filepath.Dir(uvShare)), "Scripts", "gcluster.exe"), exe); err == nil {
		c.Check(copiedToolShareDir(exe, getenv), Equals, uvShare)
	}
}

func (s *MySuite) TestFilesEqual(c *C) {
	dir := c.MkDir()
	write := func(name string, data []byte) string {
		p := filepath.Join(dir, name)
		c.Assert(os.WriteFile(p, data, 0o644), IsNil)
		return p
	}
	big := bytes.Repeat([]byte{'x'}, 3<<20+5) // more than one read buffer
	bigCopy := append([]byte(nil), big...)
	bigLast := append([]byte(nil), big...)
	bigLast[len(bigLast)-1] = 'y'
	a := write("a", big)
	c.Check(filesEqual(a, write("same", bigCopy)), Equals, true)
	c.Check(filesEqual(a, write("last", bigLast)), Equals, false)
	c.Check(filesEqual(a, write("short", big[:len(big)-1])), Equals, false)
	c.Check(filesEqual(write("e1", nil), write("e2", nil)), Equals, true)
	c.Check(filesEqual(a, filepath.Join(dir, "missing")), Equals, false)
}

func (s *MySuite) TestToolEnvDirsIgnoresRelativeAndNetworkPaths(c *C) {
	abs := c.MkDir()
	vars := map[string]string{
		"UV_TOOL_DIR":  ".",
		"APPDATA":      `\\host\share`,
		"PIPX_HOME":    "//host/share",
		"LOCALAPPDATA": filepath.Join("rel", "dir"),
		"USERPROFILE":  abs,
	}
	dirs := toolEnvDirs(func(k string) string { return vars[k] })
	c.Check(dirs, DeepEquals, []string{
		filepath.Join(abs, "pipx", "venvs", toolEnvName),
		filepath.Join(abs, ".local", "pipx", "venvs", toolEnvName),
	})
}

func (s *MySuite) TestInstalledShareDirFor(c *C) {
	const size = 64
	root := c.MkDir()
	uvTools := filepath.Join(root, "uvtools")
	getenv := func(k string) string { return map[string]string{"UV_TOOL_DIR": uvTools}[k] }
	env := filepath.Join(uvTools, toolEnvName)
	makeToolEnv(c, env, size, 'a', true)
	uvShare := filepath.Join(env, "share", "cluster-toolkit")

	// A copy on PATH finds the uv environment, on Windows only.
	copied := filepath.Join(root, "bin", "gcluster.exe")
	makeExe(c, copied, size, 'a')
	c.Check(installedShareDirFor(copied, "windows", getenv), Equals, uvShare)
	c.Check(installedShareDirFor(copied, "linux", getenv), Equals, "")
	c.Check(installedShareDirFor(copied, "darwin", getenv), Equals, "")

	// The same binary in a release bundle uses the bundle's examples.
	bundle := filepath.Join(root, "gcluster-bundle")
	makeShare(c, bundle)
	inBundle := filepath.Join(bundle, "gcluster.exe")
	makeExe(c, inBundle, size, 'a')
	c.Check(installedShareDirFor(inBundle, "windows", getenv), Equals, "")
}

func (s *MySuite) TestResolveBlueprintPathKeepsBrokenLocalSymlink(c *C) {
	_, restore := fakeInstall(c)
	defer restore()
	c.Assert(os.MkdirAll("examples", 0o755), IsNil)
	link := filepath.Join("examples", "hpc-test.yaml")
	if err := os.Symlink("missing-target.yaml", link); err != nil {
		c.Skip("symlinks not supported: " + err.Error())
	}
	// Same answer as checkExists (Lstat): the local path, so the real error shows.
	c.Check(resolveBlueprintPath(link), Equals, link)
}

func (s *MySuite) TestIsInstalledFileThroughSymlink(c *C) {
	share, restore := fakeInstall(c)
	defer restore()
	link := filepath.Join(c.MkDir(), "link")
	if err := os.Symlink(share, link); err != nil {
		c.Skip("symlinks not supported: " + err.Error())
	}
	c.Check(isInstalledFile(filepath.Join(link, "examples", "hpc-test.yaml")), Equals, true)
}

func (s *MySuite) TestFindExplainRepoRootUsesInstalledExamples(c *C) {
	share, restore := fakeInstall(c)
	defer restore()

	got, err := filepath.EvalSymlinks(findExplainRepoRoot())
	c.Assert(err, IsNil)
	want, err := filepath.EvalSymlinks(share)
	c.Assert(err, IsNil)
	c.Check(got, Equals, want)
}

func (s *MySuite) TestExplainListsInstalledExamples(c *C) {
	share, restore := fakeInstall(c)
	defer restore()
	explainCacheMu.Lock()
	explainBlueprintCache = make(map[string][]catalog.BlueprintEntry)
	explainCacheMu.Unlock()

	explainFlags.format = "json"
	defer func() { explainFlags.format = "text" }()
	var out bytes.Buffer
	explainCmd.SetOut(&out)
	defer explainCmd.SetOut(nil)
	c.Assert(runExplainCmd(explainCmd, nil), IsNil)

	var res ExplainIndexResult
	c.Assert(json.Unmarshal(out.Bytes(), &res), IsNil)
	paths := make([]string, 0, len(res.Blueprints))
	for _, bp := range res.Blueprints {
		paths = append(paths, bp.Path)
	}
	c.Check(strings.Join(paths, ","), Matches, ".*examples/hpc-test.yaml.*")
	c.Check(strings.Join(paths, ","), Matches, ".*community/examples/community-test.yaml.*")
	wantDir, err := filepath.EvalSymlinks(share)
	c.Assert(err, IsNil)
	gotDir, err := filepath.EvalSymlinks(res.BlueprintsDir)
	c.Assert(err, IsNil)
	c.Check(gotDir, Equals, wantDir)
	c.Check(res.GclusterPath, Not(Equals), "")
}

func (s *MySuite) TestSubblockMapIsNotSavedToInstalledFiles(c *C) {
	share, restore := fakeInstall(c)
	defer restore()
	installed := filepath.Join(share, "examples", "hpc-test.yaml")

	err := saveSubblockMap(installed, "subblocks", map[string]string{"pool": "block-1"})
	c.Assert(err, NotNil)
	c.Check(err.Error(), Matches, ".*installed with gcluster.*your own deployment file with -d.*"+
		"copy the blueprint together with the files in its folder.*")
	data, err := os.ReadFile(installed)
	c.Assert(err, IsNil)
	c.Check(string(data), Equals, installedTestBlueprint)

	// The same check runs before gcluster asks to save (SubblockIO.CheckSave).
	c.Check(checkSubblockFile(installed), NotNil)
	local := filepath.Join(c.MkDir(), "deployment.yaml")
	c.Check(checkSubblockFile(local), IsNil)
}

func (s *MySuite) TestTelemetryArgsUseInstalledExample(c *C) {
	share, restore := fakeInstall(c)
	defer restore()
	installed := filepath.Join(share, "examples", "hpc-test.yaml")

	args := []string{"examples/hpc-test.yaml", "extra"}
	got := telemetryArgs(args)
	c.Check(got, DeepEquals, []string{installed, "extra"})
	c.Check(args[0], Equals, "examples/hpc-test.yaml") // the caller's args aren't changed

	// Paths that aren't installed examples are passed through.
	for _, in := range [][]string{nil, {"examples/missing.yaml"}, {"my-blueprint.yaml"}} {
		c.Check(telemetryArgs(in), DeepEquals, in, Commentf("args %q", in))
	}

	// A file in the current folder wins, like in resolveBlueprintPath.
	c.Assert(os.MkdirAll("examples", 0o755), IsNil)
	c.Assert(os.WriteFile(filepath.Join("examples", "hpc-test.yaml"), []byte(installedTestBlueprint), 0o644), IsNil)
	c.Check(telemetryArgs([]string{"examples/hpc-test.yaml"}), DeepEquals, []string{"examples/hpc-test.yaml"})
}

func (s *MySuite) TestTelemetryInstallationMode(c *C) {
	origMode := InstallationMode
	defer func() { InstallationMode = origMode }()
	InstallationMode = telemetry.BINARY

	_, restore := fakeInstall(c)
	defer restore()
	c.Check(telemetryInstallationMode(), Equals, telemetry.PIP)

	// A binary without installed examples next to it keeps the build-time mode.
	noInstall(c)
	c.Check(telemetryInstallationMode(), Equals, telemetry.BINARY)
	InstallationMode = telemetry.SOURCE
	c.Check(telemetryInstallationMode(), Equals, telemetry.SOURCE)
}

// fakeCheckout creates a repo checkout with one example and returns its root.
func fakeCheckout(c *C) string {
	root := c.MkDir()
	c.Assert(os.MkdirAll(filepath.Join(root, "modules"), 0o755), IsNil)
	c.Assert(os.MkdirAll(filepath.Join(root, "examples", "sub"), 0o755), IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "examples", "hpc-test.yaml"), []byte(installedTestBlueprint), 0o644), IsNil)
	return root
}

func (s *MySuite) TestCheckoutWinsFromSubfolderForExplainAndExpand(c *C) {
	_, restore := fakeInstall(c)
	defer restore()
	checkout := fakeCheckout(c)
	c.Assert(os.Chdir(filepath.Join(checkout, "examples", "sub")), IsNil)

	want, err := filepath.EvalSymlinks(filepath.Join(checkout, "examples", "hpc-test.yaml"))
	c.Assert(err, IsNil)
	got, err := filepath.EvalSymlinks(resolveBlueprintPath("examples/hpc-test.yaml"))
	c.Assert(err, IsNil)
	c.Check(got, Equals, want) // not the installed copy

	gotRoot, err := filepath.EvalSymlinks(findExplainRepoRoot())
	c.Assert(err, IsNil)
	wantRoot, err := filepath.EvalSymlinks(checkout)
	c.Assert(err, IsNil)
	c.Check(gotRoot, Equals, wantRoot)
}

func (s *MySuite) TestReleaseBundleNextToBinary(c *C) {
	_, restore := fakeInstall(c)
	defer restore()
	noInstall(c)
	bundle := c.MkDir()
	c.Assert(os.MkdirAll(filepath.Join(bundle, "examples"), 0o755), IsNil)
	c.Assert(os.WriteFile(filepath.Join(bundle, "examples", "hpc-test.yaml"), []byte(installedTestBlueprint), 0o644), IsNil)
	c.Assert(os.WriteFile(filepath.Join(bundle, "gcluster"), []byte("#!/bin/sh\n"), 0o755), IsNil)
	origExe := gclusterExecutable
	defer func() { gclusterExecutable = origExe }()
	gclusterExecutable = func() string { return filepath.Join(bundle, "gcluster") }

	// From another folder, explain and expand both use the bundle.
	c.Check(resolveBlueprintPath("examples/hpc-test.yaml"), Equals, filepath.Join(bundle, "examples", "hpc-test.yaml"))
	c.Check(findExplainRepoRoot(), Equals, bundle)
	c.Check(checkExists(&cobra.Command{}, []string{"examples/hpc-test.yaml"}), IsNil)
}

func (s *MySuite) TestExampleDeploymentFileIsNotReadFromExamplesFolder(c *C) {
	share, restore := fakeInstall(c)
	defer restore()

	_, _, err := readDeploymentFile("examples/test-deployment.yaml")
	c.Assert(err, NotNil)
	c.Check(err.Error(), Matches, ".*not in the current folder.*"+regexpQuote(filepath.Join(share, "examples", "test-deployment.yaml"))+".*--vars.*")

	// A local file, or a path that isn't an example, is left to the normal reader.
	c.Assert(os.MkdirAll("examples", 0o755), IsNil)
	c.Assert(os.WriteFile(filepath.Join("examples", "test-deployment.yaml"), []byte("vars: {}\n"), 0o644), IsNil)
	c.Check(checkDeploymentFile("examples/test-deployment.yaml"), IsNil)
	c.Check(checkDeploymentFile("my-deployment.yaml"), IsNil)
}

func regexpQuote(s string) string { return regexp.QuoteMeta(s) }

// explainJSON runs `gcluster explain <target> --format json` and decodes the
// blueprint result.
func explainJSON(c *C, target string) (ExplainBlueprintResult, error) {
	explainCacheMu.Lock()
	explainBlueprintCache = make(map[string][]catalog.BlueprintEntry)
	explainCacheMu.Unlock()
	explainFlags.format = "json"
	defer func() { explainFlags.format = "text" }()
	var out bytes.Buffer
	explainCmd.SetOut(&out)
	defer explainCmd.SetOut(nil)
	var res ExplainBlueprintResult
	if err := runExplainCmd(explainCmd, []string{target}); err != nil {
		return res, err
	}
	c.Assert(json.Unmarshal(out.Bytes(), &res), IsNil)
	return res, nil
}

func (s *MySuite) TestExplainInstalledExampleTellsToCopyDeploymentFile(c *C) {
	share, restore := fakeInstall(c)
	defer restore()
	depl := filepath.Join(share, "examples", "hpc-test-deployment.yaml")
	c.Assert(os.WriteFile(depl, []byte("vars:\n  project_id: \"\"\n"), 0o644), IsNil)

	res, err := explainJSON(c, "examples/hpc-test.yaml")
	c.Assert(err, IsNil)
	// gcluster won't read -d examples/... from here, so explain names a local
	// copy and says where to copy it from.
	c.Check(res.DeployCommand, Equals, execPath()+" deploy -d hpc-test-deployment.yaml examples/hpc-test.yaml")
	c.Check(res.DeploymentPath, Equals, "hpc-test-deployment.yaml")
	c.Check(res.DeploymentCopyFrom, Equals, depl)

	var text bytes.Buffer
	printExplainBlueprintText(&text, res)
	c.Check(text.String(), Matches, "(?s).*First copy "+regexpQuote(depl)+" to hpc-test-deployment.yaml.*")
}

func (s *MySuite) TestExplainKeepsLocalDeploymentFile(c *C) {
	_, restore := fakeInstall(c)
	defer restore()
	root := fakeCheckout(c)
	c.Assert(os.WriteFile(filepath.Join(root, "examples", "hpc-test-deployment.yaml"), []byte("vars:\n  project_id: \"\"\n"), 0o644), IsNil)
	c.Assert(os.Chdir(root), IsNil)

	res, err := explainJSON(c, "examples/hpc-test.yaml")
	c.Assert(err, IsNil)
	c.Check(res.DeployCommand, Equals, execPath()+" deploy -d examples/hpc-test-deployment.yaml examples/hpc-test.yaml")
	c.Check(res.DeploymentCopyFrom, Equals, "")
}

func (s *MySuite) TestExplainReportsBrokenLocalFile(c *C) {
	_, restore := fakeInstall(c)
	defer restore()
	c.Assert(os.MkdirAll("examples", 0o755), IsNil)
	c.Assert(os.WriteFile(filepath.Join("examples", "hpc-test.yaml"), []byte("deployment_groups: [\n"), 0o644), IsNil)

	// Like deploy, explain uses the local file and reports its error instead of
	// quietly explaining the installed copy.
	_, err := explainJSON(c, "examples/hpc-test.yaml")
	c.Assert(err, NotNil)
	c.Check(err.Error(), Matches, "(?s).*failed to parse blueprint examples/hpc-test.yaml.*")
}

func (s *MySuite) TestExplainFromCheckoutSubfolderDoesNotCopyOntoItself(c *C) {
	_, restore := fakeInstall(c)
	defer restore()
	root := fakeCheckout(c)
	c.Assert(os.WriteFile(filepath.Join(root, "examples", "hpc-test-deployment.yaml"), []byte("vars:\n  project_id: \"\"\n"), 0o644), IsNil)
	c.Assert(os.Chdir(filepath.Join(root, "examples")), IsNil)

	// ./hpc-test-deployment.yaml is already the companion file, so there is
	// nothing to copy.
	for _, target := range []string{"hpc-test.yaml", "examples/hpc-test.yaml"} {
		res, err := explainJSON(c, target)
		c.Assert(err, IsNil, Commentf("target %q", target))
		c.Check(res.DeployCommand, Equals, execPath()+" deploy -d hpc-test-deployment.yaml examples/hpc-test.yaml", Commentf("target %q", target))
		c.Check(res.DeploymentCopyFrom, Equals, "", Commentf("target %q", target))
	}
}

func (s *MySuite) TestExplainInstalledExampleFromOlderCheckout(c *C) {
	share, restore := fakeInstall(c)
	defer restore()
	depl := filepath.Join(share, "examples", "hpc-test-deployment.yaml")
	c.Assert(os.WriteFile(depl, []byte("vars:\n  project_id: \"\"\n"), 0o644), IsNil)
	// A checkout that doesn't have examples/hpc-test.yaml yet.
	old := c.MkDir()
	c.Assert(os.MkdirAll(filepath.Join(old, "modules"), 0o755), IsNil)
	c.Assert(os.MkdirAll(filepath.Join(old, "examples"), 0o755), IsNil)
	c.Assert(os.WriteFile(filepath.Join(old, "examples", "other.yaml"), []byte(installedTestBlueprint), 0o644), IsNil)
	c.Assert(os.Chdir(old), IsNil)

	res, err := explainJSON(c, "examples/hpc-test.yaml")
	c.Assert(err, IsNil)
	// Paths are shown as examples/..., not as paths inside the install folder,
	// and the deployment file is copied first.
	c.Check(res.Path, Equals, "examples/hpc-test.yaml")
	c.Check(res.DeployCommand, Equals, execPath()+" deploy -d hpc-test-deployment.yaml examples/hpc-test.yaml")
	c.Check(res.DeploymentCopyFrom, Equals, depl)

	// If the user already has a file with that name here, it is used, not
	// overwritten by a copy.
	c.Assert(os.WriteFile("hpc-test-deployment.yaml", []byte("vars:\n  project_id: mine\n"), 0o644), IsNil)
	res, err = explainJSON(c, "examples/hpc-test.yaml")
	c.Assert(err, IsNil)
	c.Check(res.DeployCommand, Equals, execPath()+" deploy -d hpc-test-deployment.yaml examples/hpc-test.yaml")
	c.Check(res.DeploymentCopyFrom, Equals, "")
}

func (s *MySuite) TestExplainInstalledFileShadowedByCheckout(c *C) {
	share, restore := fakeInstall(c)
	defer restore()
	installedBP := filepath.Join(share, "examples", "hpc-test.yaml")
	installedDepl := filepath.Join(share, "examples", "hpc-test-deployment.yaml")
	c.Assert(os.WriteFile(installedDepl, []byte("vars:\n  project_id: \"\"\n"), 0o644), IsNil)
	root := fakeCheckout(c) // has its own examples/hpc-test.yaml
	c.Assert(os.WriteFile(filepath.Join(root, "examples", "hpc-test-deployment.yaml"), []byte("vars:\n  project_id: \"\"\n"), 0o644), IsNil)
	c.Assert(os.Chdir(root), IsNil)

	// The installed blueprint, given by its full path, isn't shown as
	// examples/hpc-test.yaml (that would be the checkout's file), and its
	// deployment file is still copied first even though the path exists.
	res, err := explainJSON(c, installedBP)
	c.Assert(err, IsNil)
	c.Check(res.Path, Equals, filepath.ToSlash(installedBP))
	c.Check(res.DeployCommand, Equals, execPath()+" deploy -d hpc-test-deployment.yaml "+filepath.ToSlash(installedBP))
	c.Check(res.DeploymentCopyFrom, Equals, installedDepl)
}

// runAs makes execPath see gcluster started as args0, with only pathDir on
// PATH. It returns a function that undoes the changes.
func runAs(c *C, args0, pathDir string) func() {
	oldArgs0, oldPath := os.Args[0], os.Getenv("PATH")
	os.Args[0] = args0
	c.Assert(os.Setenv("PATH", pathDir), IsNil)
	return func() {
		os.Args[0] = oldArgs0
		_ = os.Setenv("PATH", oldPath)
	}
}

func (s *MySuite) TestExplainSuggestsGclusterFromPath(c *C) {
	share, restore := fakeInstall(c)
	defer restore()
	c.Assert(os.WriteFile(filepath.Join(share, "examples", "hpc-test-deployment.yaml"), []byte("vars:\n  project_id: \"\"\n"), 0o644), IsNil)
	defer runAs(c, "gcluster", c.MkDir())() // e.g. installed with pip and run from PATH

	res, err := explainJSON(c, "examples/hpc-test.yaml")
	c.Assert(err, IsNil)
	c.Check(res.DeployCommand, Equals, "gcluster deploy -d hpc-test-deployment.yaml examples/hpc-test.yaml")

	out, err := runExplainForTest()
	c.Assert(err, IsNil)
	c.Check(out, Matches, "(?s).*Run 'gcluster explain <path>'.*")

	_, err = runExplainForTest("examples/nope.yaml")
	c.Assert(err, NotNil)
	c.Check(err.Error(), Matches, ".*run 'gcluster explain' to list.*")

	_, err = runExplainForTest("nosuchscheduler", "nosuchgpu")
	c.Assert(err, NotNil)
	c.Check(err.Error(), Matches, ".*or run 'gcluster explain' to list.*")

	// A blueprint without a companion deployment file.
	c.Assert(os.Remove(filepath.Join(share, "examples", "hpc-test-deployment.yaml")), IsNil)
	res, err = explainJSON(c, "examples/hpc-test.yaml")
	c.Assert(err, IsNil)
	c.Check(res.DeployCommand, Equals, "gcluster deploy examples/hpc-test.yaml")

	// No blueprints anywhere: the spec search suggests explaining a module.
	noInstall(c)
	_, err = runExplainForTest("slurm")
	c.Assert(err, NotNil)
	c.Check(err.Error(), Matches, ".*no blueprints found under .*run 'gcluster explain <module>'.*")
}

func (s *MySuite) TestExplainSuggestsLocalGclusterInCheckout(c *C) {
	if runtime.GOOS == "windows" {
		c.Skip("uses a POSIX executable file")
	}
	_, restore := fakeInstall(c)
	defer restore()
	root := fakeCheckout(c)
	c.Assert(os.WriteFile(filepath.Join(root, "examples", "hpc-test-deployment.yaml"), []byte("vars:\n  project_id: \"\"\n"), 0o644), IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "gcluster"), []byte("#!/bin/sh\n"), 0o755), IsNil)
	c.Assert(os.Chdir(root), IsNil)
	defer runAs(c, "./gcluster", c.MkDir())() // built with make, not on PATH

	res, err := explainJSON(c, "examples/hpc-test.yaml")
	c.Assert(err, IsNil)
	c.Check(res.DeployCommand, Equals, "./gcluster deploy -d examples/hpc-test-deployment.yaml examples/hpc-test.yaml")

	_, err = runExplainForTest("examples/nope.yaml")
	c.Assert(err, NotNil)
	c.Check(err.Error(), Matches, ".*run '\\./gcluster explain' to list.*")
}
