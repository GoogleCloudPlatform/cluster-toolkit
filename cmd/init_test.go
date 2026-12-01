// Copyright 2026 "Google LLC"
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"

	. "gopkg.in/check.v1"
)

func seedFakeSkillsShare(c *C, share string) {
	makeShare(c, share)
	files := map[string]struct {
		body string
		mode os.FileMode
	}{
		"AGENTS.md":                   {"# Agents\n", 0o644},
		"skills/README.md":            {"# Catalog\n", 0o644},
		"skills/not-a-skill/notes.md": {"ignored\n", 0o644},
		"skills/cluster-blueprint-assistant/SKILL.md":          {"---\nname: cluster-blueprint-assistant\n---\n# CBA v1\n", 0o644},
		"skills/cluster-blueprint-assistant/references/cat.md": {"ref v1\n", 0o644},
		"skills/cluster-blueprint-assistant/EVAL.yaml":         {"cases: []\n", 0o644},
		"skills/xpk-to-clustertoolkit/SKILL.md":                {"---\nname: xpk-to-clustertoolkit\n---\n# XPK v1\n", 0o644},
		"skills/xpk-to-clustertoolkit/scripts/helper.sh":       {"#!/bin/sh\necho ok\n", 0o755},
		"skills/xpk-to-clustertoolkit/scripts/helper_test.py":  {"assert True\n", 0o644},
	}
	for rel, spec := range files {
		full := filepath.Join(share, filepath.FromSlash(rel))
		c.Assert(os.MkdirAll(filepath.Dir(full), 0o755), IsNil)
		c.Assert(os.WriteFile(full, []byte(spec.body), spec.mode), IsNil)
		c.Assert(os.Chmod(full, spec.mode), IsNil)
	}
}

func setupInitEnv(c *C) (share, projectDir, homeDir string, restore func()) {
	prefix := c.MkDir()
	share = filepath.Join(prefix, "share", "cluster-toolkit")
	seedFakeSkillsShare(c, share)
	projectDir = c.MkDir()
	homeDir = c.MkDir()

	origShare := installedShareDir
	origExe := gclusterExecutable
	origHome := initUserHomeDir
	origLookPath := initLookPath
	origExecPath := initExecPath
	origGOOS := initGOOS
	origWD, err := os.Getwd()
	c.Assert(err, IsNil)

	installedShareDir = func() string { return share }
	gclusterExecutable = func() string { return filepath.Join(prefix, "bin", "gcluster") }
	initUserHomeDir = func() (string, error) { return homeDir, nil }
	initLookPath = func(file string) (string, error) { return filepath.Join(prefix, "bin", file), nil }
	initExecPath = func() string { return "gcluster" }
	initGOOS = "linux"
	c.Assert(os.Chdir(projectDir), IsNil)

	initFlags.skills = "project"
	initFlags.force = false
	initFlags.appendInstructions = false

	return share, projectDir, homeDir, func() {
		installedShareDir = origShare
		gclusterExecutable = origExe
		initUserHomeDir = origHome
		initLookPath = origLookPath
		initExecPath = origExecPath
		initGOOS = origGOOS
		initFlags.skills = "project"
		initFlags.force = false
		initFlags.appendInstructions = false
		_ = os.Chdir(origWD)
	}
}

func runInitForTest(c *C) (string, error) {
	var buf bytes.Buffer
	initCmd.SetOut(&buf)
	initCmd.SetErr(&buf)
	defer func() {
		initCmd.SetOut(nil)
		initCmd.SetErr(nil)
	}()
	err := runInitCmd(initCmd, nil)
	return buf.String(), err
}

func (s *MySuite) TestInitProjectInstallsDynamicSkillsAndFiltersTests(c *C) {
	share, projectDir, _, restore := setupInitEnv(c)
	defer restore()

	out, err := runInitForTest(c)
	c.Assert(err, IsNil)
	c.Check(out, Matches, "(?s).*Skills from:.*"+regexpQuote(share)+".*")
	c.Check(out, Matches, "(?s).*gcluster explain.*")

	for _, base := range []string{
		filepath.Join(projectDir, ".agents", "skills"),
		filepath.Join(projectDir, ".claude", "skills"),
	} {
		// Valid skills and nested files copied.
		c.Check(isRegularFile(filepath.Join(base, "cluster-blueprint-assistant", "SKILL.md")), Equals, true)
		c.Check(isRegularFile(filepath.Join(base, "cluster-blueprint-assistant", "references", "cat.md")), Equals, true)
		c.Check(isRegularFile(filepath.Join(base, "cluster-blueprint-assistant", skillManifestName)), Equals, true)
		helper := filepath.Join(base, "xpk-to-clustertoolkit", "scripts", "helper.sh")
		info, statErr := os.Stat(helper)
		c.Assert(statErr, IsNil)
		c.Check(info.Mode()&0o111 != 0, Equals, true)

		// Excluded files and non-skill dirs omitted.
		_, err = os.Stat(filepath.Join(base, "cluster-blueprint-assistant", "EVAL.yaml"))
		c.Check(os.IsNotExist(err), Equals, true)
		_, err = os.Stat(filepath.Join(base, "xpk-to-clustertoolkit", "scripts", "helper_test.py"))
		c.Check(os.IsNotExist(err), Equals, true)
		_, err = os.Stat(filepath.Join(base, "not-a-skill"))
		c.Check(os.IsNotExist(err), Equals, true)
		_, err = os.Stat(filepath.Join(base, "README.md"))
		c.Check(os.IsNotExist(err), Equals, true)
	}

	// Default mode never creates or modifies instruction files without --append-instructions.
	_, err = os.Stat(filepath.Join(projectDir, "AGENTS.md"))
	c.Check(os.IsNotExist(err), Equals, true)
}

func (s *MySuite) TestInitFindSkillsRootSkipsOlderBundleWithoutSkills(c *C) {
	share, _, _, restore := setupInitEnv(c)
	defer restore()

	// Older release bundle next to gcluster binary has examples/ but NO skills/.
	oldBundle := c.MkDir()
	makeShare(c, oldBundle)
	c.Assert(os.WriteFile(filepath.Join(oldBundle, "gcluster"), []byte("#!/bin/sh\n"), 0o755), IsNil)
	gclusterExecutable = func() string { return filepath.Join(oldBundle, "gcluster") }

	out, err := runInitForTest(c)
	c.Assert(err, IsNil)
	c.Check(out, Matches, "(?s).*Skills from:.*"+regexpQuote(share)+".*")
	c.Check(out, Matches, "(?s).*Skipping.*"+regexpQuote(oldBundle)+".*no skills/.*")
}

func (s *MySuite) TestInitNoSkillsFoundShowsUpgradeHint(c *C) {
	_, _, _, restore := setupInitEnv(c)
	defer restore()

	oldOnly := c.MkDir()
	makeShare(c, oldOnly)
	installedShareDir = func() string { return oldOnly }

	_, err := runInitForTest(c)
	c.Assert(err, NotNil)
	c.Check(err.Error(), Matches, "(?s).*no packaged agent skills.*upgrade.*")

	initGOOS = "windows"
	installedShareDir = func() string { return "" }
	_, err = runInitForTest(c)
	c.Assert(err, NotNil)
	c.Check(err.Error(), Matches, "(?s).*Windows.*")
}

func (s *MySuite) TestInitUserInstallsToHomeDirs(c *C) {
	_, _, homeDir, restore := setupInitEnv(c)
	defer restore()

	initFlags.skills = "user"
	out, err := runInitForTest(c)
	c.Assert(err, IsNil)
	c.Check(out, Matches, "(?s).*Skills from:.*")

	for _, rel := range []string{
		filepath.Join(".agents", "skills", "cluster-blueprint-assistant", "SKILL.md"),
		filepath.Join(".claude", "skills", "cluster-blueprint-assistant", "SKILL.md"),
		filepath.Join(".gemini", "skills", "cluster-blueprint-assistant", "SKILL.md"),
	} {
		c.Check(isRegularFile(filepath.Join(homeDir, rel)), Equals, true, Commentf(rel))
	}
}

func (s *MySuite) TestInitUpgradeRefreshAndForceProtection(c *C) {
	share, projectDir, _, restore := setupInitEnv(c)
	defer restore()

	// Initial install.
	_, err := runInitForTest(c)
	c.Assert(err, IsNil)

	// Upgrade source skill (simulating `uv tool upgrade`): unmodified local copy refreshes automatically.
	srcSkill := filepath.Join(share, "skills", "cluster-blueprint-assistant", "SKILL.md")
	c.Assert(os.WriteFile(srcSkill, []byte("---\nname: cluster-blueprint-assistant\n---\n# CBA v2\n"), 0o644), IsNil)

	_, err = runInitForTest(c)
	c.Assert(err, IsNil)
	dstSkill := filepath.Join(projectDir, ".agents", "skills", "cluster-blueprint-assistant", "SKILL.md")
	data, err := os.ReadFile(dstSkill)
	c.Assert(err, IsNil)
	c.Check(string(data), Matches, "(?s).*CBA v2.*")

	// User edits installed skill locally; upgrade must refuse without --force.
	c.Assert(os.WriteFile(dstSkill, []byte("# user custom edit\n"), 0o644), IsNil)
	c.Assert(os.WriteFile(srcSkill, []byte("---\nname: cluster-blueprint-assistant\n---\n# CBA v3\n"), 0o644), IsNil)

	_, err = runInitForTest(c)
	c.Assert(err, NotNil)
	c.Check(err.Error(), Matches, "(?s).*modified locally.*--force.*")
	data, err = os.ReadFile(dstSkill)
	c.Assert(err, IsNil)
	c.Check(string(data), Equals, "# user custom edit\n")

	// With --force, overwrite succeeds cleanly.
	initFlags.force = true
	_, err = runInitForTest(c)
	c.Assert(err, IsNil)
	data, err = os.ReadFile(dstSkill)
	c.Assert(err, IsNil)
	c.Check(string(data), Matches, "(?s).*CBA v3.*")
}

func (s *MySuite) TestInitRefusesSourceCheckoutAndInstalledDir(c *C) {
	share, _, _, restore := setupInitEnv(c)
	defer restore()

	// 1. Inside a Cluster Toolkit source checkout: exit cleanly with note, no .claude/skills created.
	repo := c.MkDir()
	seedFakeSkillsShare(c, repo)
	c.Assert(os.WriteFile(filepath.Join(repo, "go.mod"), []byte("module hpc-toolkit\n"), 0o644), IsNil)
	c.Assert(os.Chdir(repo), IsNil)

	out, err := runInitForTest(c)
	c.Assert(err, IsNil)
	c.Check(out, Matches, "(?s).*source checkout.*--skills=user.*")
	_, statErr := os.Stat(filepath.Join(repo, ".claude"))
	c.Check(os.IsNotExist(statErr), Equals, true)

	// 2. Inside installed share dir (<prefix>/share/cluster-toolkit): refuse with error.
	c.Assert(os.Chdir(share), IsNil)
	_, err = runInitForTest(c)
	c.Assert(err, NotNil)
	c.Check(err.Error(), Matches, "(?s).*install directory.*")
}

func (s *MySuite) TestInitGuardrailPointerAndAppendInstructions(c *C) {
	_, projectDir, _, restore := setupInitEnv(c)
	defer restore()

	// Existing user GEMINI.md and CLAUDE.md are preserved when --append-instructions is set.
	geminiPath := filepath.Join(projectDir, "GEMINI.md")
	c.Assert(os.WriteFile(geminiPath, []byte("# My ML Repo\n\nCustom rules.\n"), 0o644), IsNil)

	initFlags.appendInstructions = true
	_, err := runInitForTest(c)
	c.Assert(err, IsNil)

	first, err := os.ReadFile(geminiPath)
	c.Assert(err, IsNil)
	c.Check(string(first), Matches, "(?s)^# My ML Repo\\n\\nCustom rules\\..*<!-- gcluster:start -->.*gcluster explain.*<!-- gcluster:end -->\\n$")

	// Re-running --append-instructions is idempotent (no duplicate marker block).
	_, err = runInitForTest(c)
	c.Assert(err, IsNil)
	second, err := os.ReadFile(geminiPath)
	c.Assert(err, IsNil)
	c.Check(string(second), Equals, string(first))
	c.Check(strings.Count(string(second), "<!-- gcluster:start -->"), Equals, 1)
}

func (s *MySuite) TestInitWarnsOnTemporaryUvxOrMissingPath(c *C) {
	_, _, _, restore := setupInitEnv(c)
	defer restore()

	initLookPath = func(file string) (string, error) { return "", os.ErrNotExist }
	out, err := runInitForTest(c)
	c.Assert(err, IsNil)
	c.Check(out, Matches, "(?s).*WARNING:.*uv tool install.*")
}

func (s *MySuite) TestInitRejectsInvalidSkillsScope(c *C) {
	_, _, _, restore := setupInitEnv(c)
	defer restore()

	initFlags.skills = "global"
	_, err := runInitForTest(c)
	c.Assert(err, NotNil)
	c.Check(err.Error(), Matches, ".*must be 'project' or 'user'.*")
}

func (s *MySuite) TestInitAppendInstructionsCreatesAgentsAndBlocksOutsideSymlink(c *C) {
	_, projectDir, _, restore := setupInitEnv(c)
	defer restore()

	// Creates AGENTS.md when no instruction file exists yet.
	initFlags.appendInstructions = true
	_, err := runInitForTest(c)
	c.Assert(err, IsNil)
	agentsPath := filepath.Join(projectDir, "AGENTS.md")
	data, err := os.ReadFile(agentsPath)
	c.Assert(err, IsNil)
	c.Check(string(data), Matches, "(?s).*<!-- gcluster:start -->.*<!-- gcluster:end -->.*")

	// Refuses a symlinked GEMINI.md pointing outside the project directory.
	outside := filepath.Join(c.MkDir(), "secret.md")
	c.Assert(os.WriteFile(outside, []byte("untouched\n"), 0o644), IsNil)
	if err := os.Symlink(outside, filepath.Join(projectDir, "GEMINI.md")); err != nil {
		c.Skip("symlinks not supported: " + err.Error())
	}
	_, err = runInitForTest(c)
	c.Assert(err, NotNil)
	c.Check(err.Error(), Matches, "(?s).*resolves outside project directory.*")
	outData, err := os.ReadFile(outside)
	c.Assert(err, IsNil)
	c.Check(string(outData), Equals, "untouched\n")
}

func (s *MySuite) TestInitRejectsSymlinkInsidePackagedSkill(c *C) {
	share, _, _, restore := setupInitEnv(c)
	defer restore()

	link := filepath.Join(share, "skills", "cluster-blueprint-assistant", "evil.md")
	if err := os.Symlink("SKILL.md", link); err != nil {
		c.Skip("symlinks not supported: " + err.Error())
	}
	_, err := runInitForTest(c)
	c.Assert(err, NotNil)
	c.Check(err.Error(), Matches, "(?s).*symlinks are not supported.*")
}

func (s *MySuite) TestInitRejectsAppendInstructionsWithUserScope(c *C) {
	_, _, homeDir, restore := setupInitEnv(c)
	defer restore()

	initFlags.skills = "user"
	initFlags.appendInstructions = true
	_, err := runInitForTest(c)
	c.Assert(err, NotNil)
	c.Check(err.Error(), Matches, ".*only supported with --skills=project.*")
	_, statErr := os.Stat(filepath.Join(homeDir, ".agents"))
	c.Check(os.IsNotExist(statErr), Equals, true)
}

func (s *MySuite) TestInitRejectsMalformedMarkerBlock(c *C) {
	_, projectDir, _, restore := setupInitEnv(c)
	defer restore()

	geminiPath := filepath.Join(projectDir, "GEMINI.md")
	initFlags.appendInstructions = true

	for _, content := range []string{
		"# My Rules\n\n<!-- gcluster:start -->\nunclosed block\n",
		"# My Rules\n\n<!-- gcluster:end -->\norphan end\n",
		"# My Rules\n\n<!-- gcluster:end -->\n<!-- gcluster:start -->\n",
	} {
		c.Assert(os.WriteFile(geminiPath, []byte(content), 0o644), IsNil)
		_, err := runInitForTest(c)
		c.Assert(err, NotNil)
		c.Check(err.Error(), Matches, "(?s).*marker block.*")
		after, readErr := os.ReadFile(geminiPath)
		c.Assert(readErr, IsNil)
		c.Check(string(after), Equals, content)
	}
}

func isRegularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}
