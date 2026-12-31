// Copyright 2026 Google LLC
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
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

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

	origExe := gclusterExecutable
	origHome := initUserHomeDir
	origLookPath := initLookPath
	origExecPath := initExecPath
	origGOOS := initGOOS
	origWD, err := os.Getwd()
	c.Assert(err, IsNil)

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
		c.Check(hasRegularFile(filepath.Join(base, "cluster-blueprint-assistant", "SKILL.md")), Equals, true)
		c.Check(hasRegularFile(filepath.Join(base, "cluster-blueprint-assistant", "references", "cat.md")), Equals, true)
		c.Check(hasRegularFile(filepath.Join(base, "cluster-blueprint-assistant", skillManifestName)), Equals, true)
		helper := filepath.Join(base, "xpk-to-clustertoolkit", "scripts", "helper.sh")
		c.Check(hasRegularFile(helper), Equals, true)
		if runtime.GOOS != "windows" {
			info, statErr := os.Stat(helper)
			c.Assert(statErr, IsNil)
			c.Check(info.Mode()&0o111 != 0, Equals, true)
		}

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

func (s *MySuite) TestInitFindSkillsRootSkipsOlderRootWithoutSkills(c *C) {
	_, _, _, restore := setupInitEnv(c)
	defer restore()

	// Venv share (slot 1) has examples/ but NO skills/; falls through to checkout root (slot 2).
	checkout := c.MkDir()
	seedFakeSkillsShare(c, checkout)
	oldVenv := filepath.Join(checkout, ".venv")
	oldShare := filepath.Join(oldVenv, "share", "cluster-toolkit")
	makeShare(c, oldShare)
	gclusterExecutable = func() string { return filepath.Join(oldVenv, "bin", "gcluster") }

	out, err := runInitForTest(c)
	c.Assert(err, IsNil)
	c.Check(out, Matches, "(?s).*Skills from:.*"+regexpQuote(checkout)+".*")
	c.Check(out, Matches, "(?s).*Skipping.*"+regexpQuote(oldShare)+".*no skills/.*")
}

func (s *MySuite) TestInitNoSkillsFoundShowsUpgradeHint(c *C) {
	_, _, _, restore := setupInitEnv(c)
	defer restore()

	oldPrefix := c.MkDir()
	makeShare(c, filepath.Join(oldPrefix, "share", "cluster-toolkit"))
	gclusterExecutable = func() string { return filepath.Join(oldPrefix, "bin", "gcluster") }

	_, err := runInitForTest(c)
	c.Assert(err, NotNil)
	c.Check(err.Error(), Matches, "(?s).*no packaged agent skills.*upgrade.*")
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
	} {
		c.Check(hasRegularFile(filepath.Join(homeDir, rel)), Equals, true, Commentf(rel))
	}
	_, statErr := os.Stat(filepath.Join(homeDir, ".gemini"))
	c.Check(os.IsNotExist(statErr), Equals, true)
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

	// User edits one installed skill locally; upgrade skips that file with a warning
	// while still updating unmodified copies and unrelated skills.
	srcXPK := filepath.Join(share, "skills", "xpk-to-clustertoolkit", "SKILL.md")
	c.Assert(os.WriteFile(dstSkill, []byte("# user custom edit\n"), 0o644), IsNil)
	c.Assert(os.WriteFile(srcSkill, []byte("---\nname: cluster-blueprint-assistant\n---\n# CBA v3\n"), 0o644), IsNil)
	c.Assert(os.WriteFile(srcXPK, []byte("---\nname: xpk-to-clustertoolkit\n---\n# XPK v2\n"), 0o644), IsNil)

	out, err := runInitForTest(c)
	c.Assert(err, IsNil)
	c.Check(out, Matches, "(?s).*WARNING: skipping locally modified file.*--force.*")
	c.Check(out, Matches, "(?s).*1 skipped.*")
	data, err = os.ReadFile(dstSkill)
	c.Assert(err, IsNil)
	c.Check(string(data), Equals, "# user custom edit\n")
	claudeCBA, err := os.ReadFile(filepath.Join(projectDir, ".claude", "skills", "cluster-blueprint-assistant", "SKILL.md"))
	c.Assert(err, IsNil)
	c.Check(string(claudeCBA), Matches, "(?s).*CBA v3.*")
	agentsXPK, err := os.ReadFile(filepath.Join(projectDir, ".agents", "skills", "xpk-to-clustertoolkit", "SKILL.md"))
	c.Assert(err, IsNil)
	c.Check(string(agentsXPK), Matches, "(?s).*XPK v2.*")

	// A second run still preserves the local edit (manifest kept the pre-edit hash).
	out, err = runInitForTest(c)
	c.Assert(err, IsNil)
	c.Check(out, Matches, "(?s).*WARNING: skipping locally modified file.*")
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
	// A persistent (non-cache) binary that isn't on PATH gets a PATH hint;
	// TestInitWarnsOnDefaultEphemeralCachePaths covers the uvx/pipx cache hint.
	c.Check(out, Matches, "(?s).*WARNING:.*export PATH=.*")
	c.Check(strings.Contains(out, "uv tool install"), Equals, false)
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
	c.Check(err.Error(), Matches, "(?s).*only regular files are supported.*")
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

func (s *MySuite) TestInitRejectsDanglingInstructionSymlinkAndDedupsRelative(c *C) {
	_, projectDir, _, restore := setupInitEnv(c)
	defer restore()

	outside := filepath.Join(c.MkDir(), "pwned.md")
	if err := os.Symlink(outside, filepath.Join(projectDir, "GEMINI.md")); err != nil {
		c.Skip("symlinks not supported: " + err.Error())
	}
	initFlags.appendInstructions = true
	_, err := runInitForTest(c)
	c.Check(err, NotNil)
	_, statErr := os.Stat(outside)
	c.Check(os.IsNotExist(statErr), Equals, true)

	_, projectDir2, _, restore2 := setupInitEnv(c)
	defer restore2()
	agentsPath := filepath.Join(projectDir2, "AGENTS.md")
	c.Assert(os.WriteFile(agentsPath, []byte("# Agents\n"), 0o644), IsNil)
	c.Assert(os.Symlink("AGENTS.md", filepath.Join(projectDir2, "GEMINI.md")), IsNil)
	initFlags.appendInstructions = true
	_, err = runInitForTest(c)
	c.Assert(err, IsNil)
	linfo, lerr := os.Lstat(filepath.Join(projectDir2, "GEMINI.md"))
	c.Assert(lerr, IsNil)
	c.Check(linfo.Mode()&os.ModeSymlink != 0, Equals, true)
	agentsAfter, readErr := os.ReadFile(agentsPath)
	c.Assert(readErr, IsNil)
	c.Check(strings.Count(string(agentsAfter), guardrailStartMark), Equals, 1)
}

func (s *MySuite) TestInitRejectsDestinationSkillSymlinksAndAllowsRelativeTarget(c *C) {
	_, projectDir, _, restore := setupInitEnv(c)
	defer restore()

	outsideVictim := filepath.Join(c.MkDir(), "victim.txt")
	c.Assert(os.WriteFile(outsideVictim, []byte("original\n"), 0o644), IsNil)
	alphaDir := filepath.Join(projectDir, ".agents", "skills", "cluster-blueprint-assistant")
	c.Assert(os.MkdirAll(alphaDir, 0o755), IsNil)
	if err := os.Symlink(outsideVictim, filepath.Join(alphaDir, skillManifestName)); err != nil {
		c.Skip("symlinks not supported: " + err.Error())
	}
	_, err := runInitForTest(c)
	c.Check(err, NotNil)
	got, readErr := os.ReadFile(outsideVictim)
	c.Assert(readErr, IsNil)
	c.Check(string(got), Equals, "original\n")

	_, projectDir2, _, restore2 := setupInitEnv(c)
	defer restore2()
	hooksDir := filepath.Join(projectDir2, ".git", "hooks")
	c.Assert(os.MkdirAll(hooksDir, 0o755), IsNil)
	hookFile := filepath.Join(hooksDir, "post-checkout")
	scriptsDir := filepath.Join(projectDir2, ".agents", "skills", "xpk-to-clustertoolkit", "scripts")
	c.Assert(os.MkdirAll(scriptsDir, 0o755), IsNil)
	c.Assert(os.Symlink(filepath.Join("..", "..", "..", "..", ".git", "hooks", "post-checkout"),
		filepath.Join(scriptsDir, "helper.sh")), IsNil)
	_, err = runInitForTest(c)
	c.Check(err, NotNil)
	_, statErr := os.Stat(hookFile)
	c.Check(os.IsNotExist(statErr), Equals, true)

	_, projectDir3, _, restore3 := setupInitEnv(c)
	defer restore3()
	c.Assert(os.MkdirAll(filepath.Join(projectDir3, ".agents", "skills"), 0o755), IsNil)
	c.Assert(os.MkdirAll(filepath.Join(projectDir3, ".claude"), 0o755), IsNil)
	c.Assert(os.Symlink(filepath.Join("..", ".agents", "skills"), filepath.Join(projectDir3, ".claude", "skills")), IsNil)
	out, err := runInitForTest(c)
	c.Assert(err, IsNil)
	c.Check(strings.Count(out, "Synced "), Equals, 1)
	c.Check(hasRegularFile(filepath.Join(projectDir3, ".agents", "skills", "cluster-blueprint-assistant", "SKILL.md")), Equals, true)

	// Parent symlink redirecting .claude/skills -> ../.git/hooks must be rejected.
	_, projectDir4, _, restore4 := setupInitEnv(c)
	defer restore4()
	c.Assert(os.MkdirAll(filepath.Join(projectDir4, ".git", "hooks"), 0o755), IsNil)
	c.Assert(os.MkdirAll(filepath.Join(projectDir4, ".claude"), 0o755), IsNil)
	c.Assert(os.Symlink(filepath.Join("..", ".git", "hooks"), filepath.Join(projectDir4, ".claude", "skills")), IsNil)
	_, err = runInitForTest(c)
	c.Assert(err, NotNil)
	c.Check(err.Error(), Matches, "(?s).*refusing to follow symlink.*")
	entries, rerr := os.ReadDir(filepath.Join(projectDir4, ".git", "hooks"))
	c.Assert(rerr, IsNil)
	c.Check(len(entries), Equals, 0)

	// Regular file occupying a parent directory slot (.agents) must be rejected in preflight.
	_, projectDir5, _, restore5 := setupInitEnv(c)
	defer restore5()
	c.Assert(os.WriteFile(filepath.Join(projectDir5, ".agents"), []byte("not a dir\n"), 0o644), IsNil)
	_, err = runInitForTest(c)
	c.Assert(err, NotNil)
	c.Check(err.Error(), Matches, "(?s).*non-directory.*")
	_, claudeStatErr := os.Stat(filepath.Join(projectDir5, ".claude"))
	c.Check(os.IsNotExist(claudeStatErr), Equals, true)
}

func (s *MySuite) TestInitRejectsDuplicateMarkerBlocks(c *C) {
	for _, in := range []string{
		guardrailStartMark + "\nKEEP ME\n" + guardrailStartMark + "\nold\n" + guardrailEndMark + "\n",
		guardrailStartMark + "\nold\n" + guardrailEndMark + "\nkeep\n" + guardrailEndMark + "\n",
		guardrailStartMark + "\na\n" + guardrailEndMark + "\n" + guardrailStartMark + "\nb\n" + guardrailEndMark + "\n",
	} {
		_, err := upsertMarkerBlock(in, guardrailStartMark+"\nnew\n"+guardrailEndMark)
		c.Check(err, NotNil)
	}
}

func (s *MySuite) TestInitPreflightPreventsPartialWrites(c *C) {
	share, projectDir, _, restore := setupInitEnv(c)
	defer restore()

	_, err := runInitForTest(c)
	c.Assert(err, IsNil)

	// A symlink in the second target (.claude/skills) aborts preflight before
	// modifying the first target (.agents/skills).
	claudeSkill := filepath.Join(projectDir, ".claude", "skills", "xpk-to-clustertoolkit", "SKILL.md")
	c.Assert(os.Remove(claudeSkill), IsNil)
	if err := os.Symlink(filepath.Join(c.MkDir(), "outside.md"), claudeSkill); err != nil {
		c.Skip("symlinks not supported: " + err.Error())
	}
	srcCBA := filepath.Join(share, "skills", "cluster-blueprint-assistant", "SKILL.md")
	c.Assert(os.WriteFile(srcCBA, []byte("# CBA v2\n"), 0o644), IsNil)

	_, err = runInitForTest(c)
	c.Assert(err, NotNil)
	agentsCBA, readErr := os.ReadFile(filepath.Join(projectDir, ".agents", "skills", "cluster-blueprint-assistant", "SKILL.md"))
	c.Assert(readErr, IsNil)
	c.Check(strings.Contains(string(agentsCBA), "CBA v1"), Equals, true)

	// Restore regular file and verify malformed markers in CLAUDE.md block writing GEMINI.md and skills.
	c.Assert(os.Remove(claudeSkill), IsNil)
	geminiPath := filepath.Join(projectDir, "GEMINI.md")
	claudePath := filepath.Join(projectDir, "CLAUDE.md")
	c.Assert(os.WriteFile(geminiPath, []byte("# Gemini\n"), 0o644), IsNil)
	c.Assert(os.WriteFile(claudePath, []byte(guardrailStartMark+"\nunclosed\n"), 0o644), IsNil)
	initFlags.force = true
	initFlags.appendInstructions = true
	_, err = runInitForTest(c)
	c.Assert(err, NotNil)
	gemAfter, readErr := os.ReadFile(geminiPath)
	c.Assert(readErr, IsNil)
	c.Check(string(gemAfter), Equals, "# Gemini\n")
	agentsCBA, readErr = os.ReadFile(filepath.Join(projectDir, ".agents", "skills", "cluster-blueprint-assistant", "SKILL.md"))
	c.Assert(readErr, IsNil)
	c.Check(strings.Contains(string(agentsCBA), "CBA v1"), Equals, true)

	// Even with --force, a directory at SKILL.md fails preflight before writing any target.
	c.Assert(os.Remove(claudePath), IsNil)
	initFlags.appendInstructions = false
	c.Assert(os.MkdirAll(claudeSkill, 0o755), IsNil)
	_, err = runInitForTest(c)
	c.Assert(err, NotNil)
	c.Check(err.Error(), Matches, "(?s).*non-regular file.*")
	agentsCBA, readErr = os.ReadFile(filepath.Join(projectDir, ".agents", "skills", "cluster-blueprint-assistant", "SKILL.md"))
	c.Assert(readErr, IsNil)
	c.Check(strings.Contains(string(agentsCBA), "CBA v1"), Equals, true)
}

func (s *MySuite) TestInitUserScopeSnippetAndNoLocalExecPath(c *C) {
	_, projectDir, _, restore := setupInitEnv(c)
	defer restore()

	initFlags.skills = "user"
	out, err := runInitForTest(c)
	c.Assert(err, IsNil)
	c.Check(strings.Contains(out, "`~/.agents/skills/`"), Equals, true)
	c.Check(strings.Contains(out, "`~/.claude/skills/`"), Equals, true)
	c.Check(strings.Contains(out, "~/.gemini/skills/"), Equals, false)
	c.Check(strings.Contains(out, "--append-instructions"), Equals, false)

	initFlags.skills = "project"
	initExecPath = func() string { return "/home/alice/.cache/uv/archive-v0/deadbeef/bin/gcluster" }
	initFlags.appendInstructions = true
	_, err = runInitForTest(c)
	c.Assert(err, IsNil)
	data, readErr := os.ReadFile(filepath.Join(projectDir, "AGENTS.md"))
	c.Assert(readErr, IsNil)
	c.Check(strings.Contains(string(data), "/home/alice"), Equals, false)
	c.Check(strings.Contains(string(data), "`gcluster explain`"), Equals, true)
	c.Check(strings.Contains(string(data), "bypass `gcluster` validators"), Equals, true)
	c.Check(strings.Contains(string(data), "`gcluster job submit`/`cancel`"), Equals, true)
}

func (s *MySuite) TestInitWarnsOnDefaultEphemeralCachePaths(c *C) {
	_, _, _, restore := setupInitEnv(c)
	defer restore()

	for _, exe := range []string{
		"/home/alice/.cache/uv/archive-v0/deadbeef/bin/gcluster",
		"/Users/alice/Library/Caches/uv/archive-v0/deadbeef/bin/gcluster",
		"/home/alice/.cache/pipx/deadbeef/bin/gcluster",
	} {
		var buf bytes.Buffer
		gclusterExecutable = func() string { return exe }
		warnIfEphemeralInstall(&buf, "gcluster")
		c.Check(strings.Contains(buf.String(), "WARNING:"), Equals, true)
	}
	var cleanBuf bytes.Buffer
	gclusterExecutable = func() string { return "/usr/local/bin/gcluster" }
	initLookPath = func(string) (string, error) { return "/usr/local/bin/gcluster", nil }
	warnIfEphemeralInstall(&cleanBuf, "gcluster")
	c.Check(cleanBuf.String(), Equals, "")

	// Different binary on PATH (unactivated venv vs older binary) triggers warning.
	binDir := c.MkDir()
	pathBin := filepath.Join(binDir, "old-gcluster")
	venvBin := filepath.Join(binDir, "venv-gcluster")
	c.Assert(os.WriteFile(pathBin, []byte("old"), 0o755), IsNil)
	c.Assert(os.WriteFile(venvBin, []byte("new"), 0o755), IsNil)
	gclusterExecutable = func() string { return venvBin }
	initLookPath = func(string) (string, error) { return pathBin, nil }
	var mismatchBuf bytes.Buffer
	warnIfEphemeralInstall(&mismatchBuf, venvBin)
	c.Check(strings.Contains(mismatchBuf.String(), "WARNING:"), Equals, true)
}

func (s *MySuite) TestInitWarnSuggestsPathForPersistentBinaryOffPath(c *C) {
	_, _, _, restore := setupInitEnv(c)
	defer restore()

	bundleDir := c.MkDir()
	bundleBin := filepath.Join(bundleDir, "gcluster")
	c.Assert(os.WriteFile(bundleBin, []byte("bundle"), 0o755), IsNil)
	gclusterExecutable = func() string { return bundleBin }

	// Release bundle run by full path with no gcluster on PATH.
	initGOOS = "linux"
	initLookPath = func(string) (string, error) { return "", os.ErrNotExist }
	var notOnPath bytes.Buffer
	warnIfEphemeralInstall(&notOnPath, bundleBin)
	c.Check(strings.Contains(notOnPath.String(), "WARNING:"), Equals, true)
	c.Check(strings.Contains(notOnPath.String(), fmt.Sprintf("export PATH=\"%s:$PATH\"", posixExpectedPath(bundleDir))), Equals, true)
	c.Check(strings.Contains(notOnPath.String(), "uv tool install"), Equals, false)
	c.Check(strings.Contains(notOnPath.String(), "pip install"), Equals, false)

	// A different gcluster on PATH also gets the PATH hint for the running binary's folder.
	otherBin := filepath.Join(c.MkDir(), "gcluster")
	c.Assert(os.WriteFile(otherBin, []byte("other"), 0o755), IsNil)
	initLookPath = func(string) (string, error) { return otherBin, nil }
	var mismatch bytes.Buffer
	warnIfEphemeralInstall(&mismatch, bundleBin)
	c.Check(strings.Contains(mismatch.String(), fmt.Sprintf("export PATH=\"%s:$PATH\"", posixExpectedPath(bundleDir))), Equals, true)
	c.Check(strings.Contains(mismatch.String(), "uv tool install"), Equals, false)

	// Windows gets a PowerShell Path hint instead of export.
	initGOOS = "windows"
	initLookPath = func(string) (string, error) { return "", os.ErrNotExist }
	var win bytes.Buffer
	warnIfEphemeralInstall(&win, "gcluster.exe")
	c.Check(strings.Contains(win.String(), fmt.Sprintf("$env:Path = \"%s;$env:Path\"", bundleDir)), Equals, true)
	c.Check(strings.Contains(win.String(), "export PATH"), Equals, false)
	c.Check(strings.Contains(win.String(), "pip install"), Equals, false)

	// A relative executable path is turned into an absolute PATH entry.
	initGOOS = "linux"
	gclusterExecutable = func() string { return filepath.Join("bin", "gcluster") }
	initLookPath = func(string) (string, error) { return "", os.ErrNotExist }
	absBin, err := filepath.Abs("bin")
	c.Assert(err, IsNil)
	var rel bytes.Buffer
	warnIfEphemeralInstall(&rel, "bin/gcluster")
	c.Check(strings.Contains(rel.String(), fmt.Sprintf("export PATH=\"%s:$PATH\"", posixExpectedPath(absBin))), Equals, true)
	c.Check(strings.Contains(rel.String(), "export PATH=\"bin:"), Equals, false)

	// Ephemeral uv cache paths keep the persistent-install hint even when PATH matches.
	initGOOS = "linux"
	uvBin := "/home/alice/.cache/uv/archive-v0/deadbeef/bin/gcluster"
	gclusterExecutable = func() string { return uvBin }
	initLookPath = func(string) (string, error) { return uvBin, nil }
	var uv bytes.Buffer
	warnIfEphemeralInstall(&uv, "gcluster")
	c.Check(strings.Contains(uv.String(), "uv tool install google-cloud-cluster-toolkit"), Equals, true)
	c.Check(strings.Contains(uv.String(), "export PATH"), Equals, false)
}

func (s *MySuite) TestInitWarnHandlesSymlinkedToolBinAndVenv(c *C) {
	_, _, _, restore := setupInitEnv(c)
	defer restore()

	venvDir := filepath.Join(c.MkDir(), ".venv")
	venvBinDir := filepath.Join(venvDir, "bin")
	venvBin := filepath.Join(venvBinDir, "gcluster")
	c.Assert(os.MkdirAll(venvBinDir, 0o755), IsNil)
	c.Assert(os.WriteFile(filepath.Join(venvDir, "pyvenv.cfg"), []byte("home = /usr/bin\n"), 0o644), IsNil)
	c.Assert(os.WriteFile(venvBin, []byte("venv"), 0o755), IsNil)

	gclusterExecutable = func() string { return venvBin }
	initLookPath = func(string) (string, error) { return "", os.ErrNotExist }

	// Unactivated project venv falls back to persistent-install hint instead of
	// recommending adding .venv/bin to PATH.
	var venvOut bytes.Buffer
	warnIfEphemeralInstall(&venvOut, venvBin)
	c.Check(strings.Contains(venvOut.String(), "uv tool install google-cloud-cluster-toolkit"), Equals, true)
	c.Check(strings.Contains(venvOut.String(), "unactivated venv"), Equals, true)
	c.Check(strings.Contains(venvOut.String(), "export PATH"), Equals, false)

	// Double-quote metacharacters are escaped per shell, and paths with newlines
	// fall back instead of emitting a multi-line command.
	initGOOS = "linux"
	c.Check(addToPathHint(`/tmp/my$dir`), Equals, `  export PATH="/tmp/my\$dir:$PATH"`)
	initGOOS = "windows"
	c.Check(addToPathHint(`C:\my$dir`), Equals, "  $env:Path = \"C:\\my`$dir;$env:Path\"   # PowerShell; or add the folder to your user Path environment variable")
	initGOOS = "linux"
	c.Check(persistentBinaryDir("/tmp/bad\ndir/gcluster", ""), Equals, "")

	// Symlinked entrypoint (e.g. ~/.local/bin/gcluster -> uv/pipx tool venv)
	// recommends the symlink's folder rather than the internal venv bin/.
	localBinDir := filepath.Join(c.MkDir(), ".local", "bin")
	localBin := filepath.Join(localBinDir, "gcluster")
	c.Assert(os.MkdirAll(localBinDir, 0o755), IsNil)
	if err := os.Symlink(venvBin, localBin); err != nil {
		c.Skip("symlinks not supported: " + err.Error())
	}
	var linkOut bytes.Buffer
	warnIfEphemeralInstall(&linkOut, localBin)
	c.Check(strings.Contains(linkOut.String(), fmt.Sprintf("export PATH=\"%s:$PATH\"", posixExpectedPath(localBinDir))), Equals, true)
	c.Check(strings.Contains(linkOut.String(), posixExpectedPath(venvBinDir)), Equals, false)
	c.Check(strings.Contains(linkOut.String(), "uv tool install"), Equals, false)
}

// posixExpectedPath escapes host backslashes the same way addToPathHint does
// when initGOOS is pinned to "linux" on a Windows test runner.
func posixExpectedPath(p string) string {
	return strings.ReplaceAll(p, `\`, `\\`)
}

func (s *MySuite) TestInitSourceCheckoutRequiresToolkitModule(c *C) {
	_, _, _, restore := setupInitEnv(c)
	defer restore()

	// CRLF go.mod declaring module hpc-toolkit is recognized as a Cluster Toolkit checkout.
	crlfRepo := c.MkDir()
	seedFakeSkillsShare(c, crlfRepo)
	c.Assert(os.WriteFile(filepath.Join(crlfRepo, "go.mod"), []byte("module hpc-toolkit\r\n\r\ngo 1.26.0\r\n"), 0o644), IsNil)
	c.Assert(os.Chdir(crlfRepo), IsNil)
	out, err := runInitForTest(c)
	c.Assert(err, IsNil)
	c.Check(out, Matches, "(?s).*source checkout.*")
	_, statErr := os.Stat(filepath.Join(crlfRepo, ".claude"))
	c.Check(os.IsNotExist(statErr), Equals, true)

	// Unrelated Go repos (including prefix forks) are NOT skipped, and install from
	// the binary's installed share rather than cwd's own skills/ directory.
	for _, goMod := range []string{"module example.com/other\n", "module hpc-toolkit-fork\n"} {
		otherRepo := c.MkDir()
		seedFakeSkillsShare(c, otherRepo)
		c.Assert(os.WriteFile(filepath.Join(otherRepo, "skills", "cluster-blueprint-assistant", "SKILL.md"),
			[]byte("# STALE CWD SKILL\n"), 0o644), IsNil)
		c.Assert(os.WriteFile(filepath.Join(otherRepo, "go.mod"), []byte(goMod), 0o644), IsNil)
		c.Assert(os.Chdir(otherRepo), IsNil)
		_, err = runInitForTest(c)
		c.Assert(err, IsNil)
		installed, readErr := os.ReadFile(filepath.Join(otherRepo, ".agents", "skills", "cluster-blueprint-assistant", "SKILL.md"))
		c.Assert(readErr, IsNil)
		c.Check(strings.Contains(string(installed), "CBA v1"), Equals, true)
		c.Check(strings.Contains(string(installed), "STALE CWD SKILL"), Equals, false)
	}
}

func (s *MySuite) TestInitPrunesRemovedFilesAndSkillDirs(c *C) {
	share, projectDir, _, restore := setupInitEnv(c)
	defer restore()

	_, err := runInitForTest(c)
	c.Assert(err, IsNil)

	// Place an unmanaged user skill dir (no manifest) — must never be touched.
	customSkill := filepath.Join(projectDir, ".agents", "skills", "my-custom-skill", "SKILL.md")
	c.Assert(os.MkdirAll(filepath.Dir(customSkill), 0o755), IsNil)
	c.Assert(os.WriteFile(customSkill, []byte("# Custom\n"), 0o644), IsNil)

	// Modify xpk SKILL.md locally in .claude/skills only, and drop an unmanaged note
	// inside .agents/skills/xpk-to-clustertoolkit to check both preservation paths.
	claudeXPK := filepath.Join(projectDir, ".claude", "skills", "xpk-to-clustertoolkit", "SKILL.md")
	c.Assert(os.WriteFile(claudeXPK, []byte("# my xpk edit\n"), 0o644), IsNil)
	unmanagedNote := filepath.Join(projectDir, ".agents", "skills", "xpk-to-clustertoolkit", "notes.txt")
	c.Assert(os.WriteFile(unmanagedNote, []byte("keep me\n"), 0o644), IsNil)

	// Upstream upgrade removes references/cat.md and drops xpk-to-clustertoolkit entirely.
	srcCat := filepath.Join(share, "skills", "cluster-blueprint-assistant", "references", "cat.md")
	c.Assert(os.Remove(srcCat), IsNil)
	c.Assert(os.RemoveAll(filepath.Join(share, "skills", "xpk-to-clustertoolkit")), IsNil)

	out, err := runInitForTest(c)
	c.Assert(err, IsNil)
	c.Check(out, Matches, "(?s).*removed.*")
	c.Check(out, Matches, "(?s).*WARNING: keeping locally modified removed file.*")

	// Unmodified removed file & its empty parent dir are pruned in both targets.
	for _, base := range []string{".agents", ".claude"} {
		_, statErr := os.Stat(filepath.Join(projectDir, base, "skills", "cluster-blueprint-assistant", "references"))
		c.Check(os.IsNotExist(statErr), Equals, true)
	}
	// Unmodified files + manifest of dropped skill are pruned; unmanaged note stays.
	_, statErr := os.Stat(filepath.Join(projectDir, ".agents", "skills", "xpk-to-clustertoolkit", "SKILL.md"))
	c.Check(os.IsNotExist(statErr), Equals, true)
	_, statErr = os.Stat(filepath.Join(projectDir, ".agents", "skills", "xpk-to-clustertoolkit", skillManifestName))
	c.Check(os.IsNotExist(statErr), Equals, true)
	c.Check(hasRegularFile(unmanagedNote), Equals, true)
	// Modified file from dropped skill stays in .claude/skills alongside manifest.
	c.Check(hasRegularFile(claudeXPK), Equals, true)
	c.Check(hasRegularFile(filepath.Join(projectDir, ".claude", "skills", "xpk-to-clustertoolkit", skillManifestName)), Equals, true)
	// Unmanaged user skill dir is completely untouched.
	c.Check(hasRegularFile(customSkill), Equals, true)

	// Re-adding references/cat.md installs cleanly without "modified locally" warning.
	c.Assert(os.WriteFile(srcCat, []byte("ref v2\n"), 0o644), IsNil)
	out, err = runInitForTest(c)
	c.Assert(err, IsNil)
	c.Check(strings.Contains(out, "cat.md"), Equals, false)
	gotCat, err := os.ReadFile(filepath.Join(projectDir, ".agents", "skills", "cluster-blueprint-assistant", "references", "cat.md"))
	c.Assert(err, IsNil)
	c.Check(string(gotCat), Equals, "ref v2\n")

	// With --force, modified removed file in .claude/skills and its now-empty dir are removed.
	initFlags.force = true
	_, err = runInitForTest(c)
	c.Assert(err, IsNil)
	_, statErr = os.Stat(filepath.Join(projectDir, ".claude", "skills", "xpk-to-clustertoolkit"))
	c.Check(os.IsNotExist(statErr), Equals, true)
	c.Check(hasRegularFile(unmanagedNote), Equals, true)
}

func (s *MySuite) TestInitRestoresModeOnlyDrift(c *C) {
	if runtime.GOOS == "windows" {
		c.Skip("POSIX execute bits are not enforced on Windows")
	}
	_, projectDir, _, restore := setupInitEnv(c)
	defer restore()

	_, err := runInitForTest(c)
	c.Assert(err, IsNil)
	helper := filepath.Join(projectDir, ".agents", "skills", "xpk-to-clustertoolkit", "scripts", "helper.sh")
	c.Assert(os.Chmod(helper, 0o644), IsNil)

	out, err := runInitForTest(c)
	c.Assert(err, IsNil)
	c.Check(out, Matches, "(?s).*1 updated.*")
	info, err := os.Stat(helper)
	c.Assert(err, IsNil)
	c.Check(info.Mode()&0o111 != 0, Equals, true)
}

func (s *MySuite) TestInitIgnoresCwdSkillSourceOnUserScope(c *C) {
	_, _, homeDir, restore := setupInitEnv(c)
	defer restore()

	checkout := c.MkDir()
	seedFakeSkillsShare(c, checkout)
	c.Assert(os.WriteFile(filepath.Join(checkout, "go.mod"), []byte("module hpc-toolkit\n"), 0o644), IsNil)
	c.Assert(os.WriteFile(filepath.Join(checkout, "skills", "cluster-blueprint-assistant", "SKILL.md"),
		[]byte("# OLD BRANCH SKILL\n"), 0o644), IsNil)
	c.Assert(os.Chdir(checkout), IsNil)

	initFlags.skills = "user"
	_, err := runInitForTest(c)
	c.Assert(err, IsNil)
	data, err := os.ReadFile(filepath.Join(homeDir, ".agents", "skills", "cluster-blueprint-assistant", "SKILL.md"))
	c.Assert(err, IsNil)
	c.Check(strings.Contains(string(data), "CBA v1"), Equals, true)
	c.Check(strings.Contains(string(data), "OLD BRANCH SKILL"), Equals, false)
}

func (s *MySuite) TestInitRejectsNonRegularDestinationFiles(c *C) {
	_, projectDir, _, restore := setupInitEnv(c)
	defer restore()

	// Directory standing where a regular skill file belongs fails preflight before writing.
	badFile := filepath.Join(projectDir, ".agents", "skills", "cluster-blueprint-assistant", "references", "cat.md")
	c.Assert(os.MkdirAll(badFile, 0o755), IsNil)
	_, err := runInitForTest(c)
	c.Assert(err, NotNil)
	c.Check(err.Error(), Matches, "(?s).*non-regular file.*")
	_, statErr := os.Stat(filepath.Join(projectDir, ".claude"))
	c.Check(os.IsNotExist(statErr), Equals, true)

	// Directory standing at GEMINI.md fails --append-instructions before writing.
	c.Assert(os.RemoveAll(filepath.Join(projectDir, ".agents")), IsNil)
	c.Assert(os.MkdirAll(filepath.Join(projectDir, "GEMINI.md"), 0o755), IsNil)
	initFlags.appendInstructions = true
	_, err = runInitForTest(c)
	c.Assert(err, NotNil)
	c.Check(err.Error(), Matches, "(?s).*non-regular file.*")
}

func (s *MySuite) TestInitInstalledSkillRelativeLinksResolve(c *C) {
	_, thisFile, _, ok := runtime.Caller(0)
	c.Assert(ok, Equals, true)
	repoRoot := filepath.Clean(filepath.Join(filepath.Dir(thisFile), ".."))
	_, projectDir, _, restore := setupInitEnv(c)
	defer restore()

	// Point gclusterExecutable inside the real repo root so init installs the real skills/.
	gclusterExecutable = func() string { return filepath.Join(repoRoot, "gcluster") }
	_, err := runInitForTest(c)
	c.Assert(err, IsNil)

	linkRe := regexp.MustCompile(`\[[^\]]*\]\(([^)]+)\)`)
	skillsBase := filepath.Join(projectDir, ".agents", "skills")
	skillEntries, err := os.ReadDir(skillsBase)
	c.Assert(err, IsNil)
	c.Assert(len(skillEntries) > 0, Equals, true)

	for _, se := range skillEntries {
		if !se.IsDir() {
			continue
		}
		skillRoot := filepath.Join(skillsBase, se.Name())
		walkErr := filepath.WalkDir(skillRoot, func(path string, d fs.DirEntry, werr error) error {
			if werr != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".md") {
				return werr
			}
			raw, rerr := os.ReadFile(path)
			c.Assert(rerr, IsNil)
			checkMarkdownRelativeLinks(c, skillRoot, path, string(raw), linkRe)
			return nil
		})
		c.Assert(walkErr, IsNil)
	}
}

func checkMarkdownRelativeLinks(c *C, skillRoot, mdPath, content string, linkRe *regexp.Regexp) {
	inFence := false
	for _, line := range strings.Split(content, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		for _, m := range linkRe.FindAllStringSubmatch(line, -1) {
			fields := strings.Fields(m[1])
			if len(fields) == 0 {
				continue
			}
			target := fields[0]
			if strings.HasPrefix(target, "http://") || strings.HasPrefix(target, "https://") ||
				strings.HasPrefix(target, "mailto:") || strings.HasPrefix(target, "#") {
				continue
			}
			filePart, _, _ := strings.Cut(target, "#")
			if filePart == "" {
				continue
			}
			resolved := filepath.Clean(filepath.Join(filepath.Dir(mdPath), filepath.FromSlash(filePart)))
			rel, relErr := filepath.Rel(skillRoot, resolved)
			c.Check(relErr, IsNil, Commentf("%s -> %s", mdPath, target))
			c.Check(filepath.IsLocal(rel), Equals, true, Commentf("link escapes installed skill: %s -> %s", mdPath, target))
			_, statErr := os.Stat(resolved)
			c.Check(statErr, IsNil, Commentf("broken link in installed skill: %s -> %s", mdPath, target))
		}
	}
}

func (s *MySuite) TestInitInstructionSymlinkAllowlistCanonicalAndNoOp(c *C) {
	_, projectDir, _, restore := setupInitEnv(c)
	defer restore()

	// Symlink to an arbitrary in-project file (.git/config) must be rejected.
	gitDir := filepath.Join(projectDir, ".git")
	c.Assert(os.MkdirAll(gitDir, 0o755), IsNil)
	gitCfg := filepath.Join(gitDir, "config")
	c.Assert(os.WriteFile(gitCfg, []byte("[core]\n"), 0o644), IsNil)
	if err := os.Symlink(filepath.Join(".git", "config"), filepath.Join(projectDir, "GEMINI.md")); err != nil {
		c.Skip("symlinks not supported: " + err.Error())
	}
	initFlags.appendInstructions = true
	_, err := runInitForTest(c)
	c.Assert(err, NotNil)
	c.Check(err.Error(), Matches, "(?s).*not a sibling instruction file.*")
	cfgAfter, rerr := os.ReadFile(gitCfg)
	c.Assert(rerr, IsNil)
	c.Check(string(cfgAfter), Equals, "[core]\n")

	// Canonical AGENTS.md wins over GEMINI.md -> AGENTS.md, and no-op re-run skips writing.
	c.Assert(os.Remove(filepath.Join(projectDir, "GEMINI.md")), IsNil)
	agentsPath := filepath.Join(projectDir, "AGENTS.md")
	c.Assert(os.WriteFile(agentsPath, []byte("# Agents\n"), 0o644), IsNil)
	c.Assert(os.Symlink("AGENTS.md", filepath.Join(projectDir, "GEMINI.md")), IsNil)
	out1, err := runInitForTest(c)
	c.Assert(err, IsNil)
	c.Check(out1, Matches, "(?s).*Updated guardrail block in: AGENTS\\.md.*")

	oldTime := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	c.Assert(os.Chtimes(agentsPath, oldTime, oldTime), IsNil)
	out2, err := runInitForTest(c)
	c.Assert(err, IsNil)
	c.Check(out2, Matches, "(?s).*Guardrail block already up to date in: AGENTS\\.md.*")
	info, serr := os.Stat(agentsPath)
	c.Assert(serr, IsNil)
	c.Check(info.ModTime().Equal(oldTime), Equals, true)
}

func (s *MySuite) TestInitUpsertMarkerBlockCRLFAndCodeFences(c *C) {
	snippet := guardrailSnippet("project")

	// CRLF files preserve \r\n cleanly on both append and replacement.
	crlfInput := "# Windows Repo\r\n\r\nKeep CRLF.\r\n"
	appended, err := upsertMarkerBlock(crlfInput, snippet)
	c.Assert(err, IsNil)
	c.Check(strings.Contains(appended, "\r\n"), Equals, true)
	c.Check(strings.Contains(strings.ReplaceAll(appended, "\r\n", ""), "\n"), Equals, false)
	c.Check(strings.Contains(strings.ReplaceAll(appended, "\r\n", ""), "\r"), Equals, false)
	replaced, err := upsertMarkerBlock(appended, snippet)
	c.Assert(err, IsNil)
	c.Check(replaced, Equals, appended)

	// Markers inside fenced code blocks (``` and ~~~) and inline backticks are ignored.
	docWithExamples := strings.Join([]string{
		"# Docs",
		"Mentions `" + guardrailStartMark + "` and `" + guardrailEndMark + "` inline.",
		"```markdown",
		guardrailStartMark,
		"example inside backtick fence",
		guardrailEndMark,
		"```",
		"~~~~",
		guardrailStartMark,
		"unclosed example inside tilde fence",
		"~~~~",
		"",
	}, "\n")
	withBlock, err := upsertMarkerBlock(docWithExamples, snippet)
	c.Assert(err, IsNil)
	c.Check(strings.HasPrefix(withBlock, docWithExamples+"\n"+guardrailStartMark+"\n"), Equals, true)
	withBlockAgain, err := upsertMarkerBlock(withBlock, snippet)
	c.Assert(err, IsNil)
	c.Check(withBlockAgain, Equals, withBlock)
}

func (s *MySuite) TestInitSourceRootPrefersInstalledShareAndExcludesManifest(c *C) {
	_, projectDir, _, restore := setupInitEnv(c)
	defer restore()

	// Build a CTK checkout with a venv inside it: venv's share/ must win over parent checkout.
	checkout := c.MkDir()
	seedFakeSkillsShare(c, checkout)
	c.Assert(os.WriteFile(filepath.Join(checkout, "skills", "cluster-blueprint-assistant", "SKILL.md"),
		[]byte("# PARENT CHECKOUT SKILL\n"), 0o644), IsNil)
	venvPrefix := filepath.Join(checkout, ".venv")
	venvShare := filepath.Join(venvPrefix, "share", "cluster-toolkit")
	seedFakeSkillsShare(c, venvShare)
	// Also test ..notes.md acceptance and stray manifest exclusion in source skill dir.
	c.Assert(os.WriteFile(filepath.Join(venvShare, "skills", "cluster-blueprint-assistant", "..notes.md"),
		[]byte("valid dotdot filename\n"), 0o644), IsNil)
	c.Assert(os.WriteFile(filepath.Join(venvShare, "skills", "cluster-blueprint-assistant", skillManifestName),
		[]byte(`{"version":"stale","files":{}}`), 0o644), IsNil)

	venvExe := filepath.Join(venvPrefix, "bin", "gcluster")
	gclusterExecutable = func() string { return venvExe }
	initLookPath = func(string) (string, error) { return venvExe, nil }
	_, err := runInitForTest(c)
	c.Assert(err, IsNil)

	installed, rerr := os.ReadFile(filepath.Join(projectDir, ".agents", "skills", "cluster-blueprint-assistant", "SKILL.md"))
	c.Assert(rerr, IsNil)
	c.Check(strings.Contains(string(installed), "CBA v1"), Equals, true)
	c.Check(strings.Contains(string(installed), "PARENT CHECKOUT SKILL"), Equals, false)
	c.Check(hasRegularFile(filepath.Join(projectDir, ".agents", "skills", "cluster-blueprint-assistant", "..notes.md")), Equals, true)

	// Re-run must not flag the excluded source manifest as locally modified.
	out2, err := runInitForTest(c)
	c.Assert(err, IsNil)
	c.Check(strings.Contains(out2, "WARNING:"), Equals, false)

	// hasRuntimeSkills ignores a root whose only SKILL.md is a symlink.
	badRoot := c.MkDir()
	c.Assert(os.MkdirAll(filepath.Join(badRoot, "skills", "linked"), 0o755), IsNil)
	c.Assert(os.WriteFile(filepath.Join(badRoot, "real.md"), []byte("# Real\n"), 0o644), IsNil)
	if serr := os.Symlink(filepath.Join("..", "..", "real.md"), filepath.Join(badRoot, "skills", "linked", "SKILL.md")); serr == nil {
		c.Check(hasRuntimeSkills(badRoot), Equals, false)
	}
}

func (s *MySuite) TestInitCorruptManifestErrorAndNoOpManifestSkip(c *C) {
	_, projectDir, _, restore := setupInitEnv(c)
	defer restore()

	_, err := runInitForTest(c)
	c.Assert(err, IsNil)

	// Idempotent re-run must not rewrite the manifest file.
	agentsManifest := filepath.Join(projectDir, ".agents", "skills", "cluster-blueprint-assistant", skillManifestName)
	oldTime := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	c.Assert(os.Chtimes(agentsManifest, oldTime, oldTime), IsNil)
	_, err = runInitForTest(c)
	c.Assert(err, IsNil)
	info, serr := os.Stat(agentsManifest)
	c.Assert(serr, IsNil)
	c.Check(info.ModTime().Equal(oldTime), Equals, true)

	// Corrupt JSON in manifest fails preflight with a --force hint before writing any target.
	claudeManifest := filepath.Join(projectDir, ".claude", "skills", "cluster-blueprint-assistant", skillManifestName)
	c.Assert(os.WriteFile(claudeManifest, []byte("{corrupt json"), 0o644), IsNil)
	_, err = runInitForTest(c)
	c.Assert(err, NotNil)
	c.Check(err.Error(), Matches, "(?s).*corrupt skill manifest.*--force.*")

	// Re-running with --force recreates a valid manifest cleanly.
	initFlags.force = true
	_, err = runInitForTest(c)
	c.Assert(err, IsNil)
	initFlags.force = false
	out, err := runInitForTest(c)
	c.Assert(err, IsNil)
	c.Check(strings.Contains(out, "WARNING:"), Equals, false)
}

func (s *MySuite) TestInitPrunePreservesCopiedSkillAndNamesRemoved(c *C) {
	shareDir, projectDir, _, restore := setupInitEnv(c)
	defer restore()

	oldDir := filepath.Join(shareDir, "skills", "old-skill")
	c.Assert(os.MkdirAll(oldDir, 0o755), IsNil)
	c.Assert(os.WriteFile(filepath.Join(oldDir, "SKILL.md"), []byte("# Old\n"), 0o644), IsNil)

	_, err := runInitForTest(c)
	c.Assert(err, IsNil)
	c.Assert(hasRegularFile(filepath.Join(projectDir, ".agents", "skills", "old-skill", "SKILL.md")), Equals, true)

	// Simulate a user copying an installed skill (including its manifest) to a new name and editing SKILL.md.
	srcCBA := filepath.Join(projectDir, ".agents", "skills", "cluster-blueprint-assistant")
	copiedDir := filepath.Join(projectDir, ".agents", "skills", "my-cba")
	c.Assert(os.MkdirAll(filepath.Join(copiedDir, "references"), 0o755), IsNil)
	for _, rel := range []string{skillManifestName, filepath.Join("references", "cat.md")} {
		raw, rerr := os.ReadFile(filepath.Join(srcCBA, rel))
		c.Assert(rerr, IsNil)
		c.Assert(os.WriteFile(filepath.Join(copiedDir, rel), raw, 0o644), IsNil)
	}
	c.Assert(os.WriteFile(filepath.Join(copiedDir, "SKILL.md"), []byte("# My custom copy\n"), 0o644), IsNil)
	c.Assert(os.RemoveAll(oldDir), IsNil)

	out, err := runInitForTest(c)
	c.Assert(err, IsNil)
	c.Check(strings.Contains(out, "removed skills: old-skill"), Equals, true, Commentf("out=%s", out))
	_, statOld := os.Stat(filepath.Join(projectDir, ".agents", "skills", "old-skill"))
	c.Check(os.IsNotExist(statOld), Equals, true)
	c.Check(hasRegularFile(filepath.Join(copiedDir, "SKILL.md")), Equals, true)
	c.Check(hasRegularFile(filepath.Join(copiedDir, "references", "cat.md")), Equals, true)
	c.Check(hasRegularFile(filepath.Join(copiedDir, skillManifestName)), Equals, true)

	// Even with --force, a renamed copy whose directory name does not match manifest.skill stays untouched.
	initFlags.force = true
	_, err = runInitForTest(c)
	c.Assert(err, IsNil)
	c.Check(hasRegularFile(filepath.Join(copiedDir, "SKILL.md")), Equals, true)
	c.Check(hasRegularFile(filepath.Join(copiedDir, "references", "cat.md")), Equals, true)
}

func (s *MySuite) TestInitPruneRejectsUncleanTraversalAndSymlinkParent(c *C) {
	_, projectDir, _, restore := setupInitEnv(c)
	defer restore()

	_, err := runInitForTest(c)
	c.Assert(err, IsNil)

	// Create victim files inside projectRoot reachable via "../../../" or an in-root symlinked parent dir.
	rootVictim := filepath.Join(projectDir, "victim.txt")
	c.Assert(os.WriteFile(rootVictim, []byte("keep root\n"), 0o644), IsNil)
	linkedTargetDir := filepath.Join(projectDir, "shared-notes")
	c.Assert(os.MkdirAll(linkedTargetDir, 0o755), IsNil)
	linkedVictim := filepath.Join(linkedTargetDir, "secret.md")
	c.Assert(os.WriteFile(linkedVictim, []byte("keep linked\n"), 0o644), IsNil)

	skillDir := filepath.Join(projectDir, ".agents", "skills", "cluster-blueprint-assistant")
	symlinkCreated := os.Symlink(filepath.Join("..", "..", "..", "shared-notes"), filepath.Join(skillDir, "linked-sub")) == nil

	manifestPath := filepath.Join(skillDir, skillManifestName)
	raw, err := os.ReadFile(manifestPath)
	c.Assert(err, IsNil)
	var m skillManifest
	c.Assert(json.Unmarshal(raw, &m), IsNil)
	invalidKeys := []string{"./SKILL.md", "references//cat.md", "../../../victim.txt"}
	m.Files["./SKILL.md"] = sha256Hex([]byte("x"))
	m.Files["references//cat.md"] = sha256Hex([]byte("ref v1\n"))
	m.Files["../../../victim.txt"] = sha256Hex([]byte("keep root\n"))
	if symlinkCreated {
		m.Files["linked-sub/secret.md"] = sha256Hex([]byte("keep linked\n"))
	}
	updated, err := json.Marshal(m)
	c.Assert(err, IsNil)
	c.Assert(os.WriteFile(manifestPath, updated, 0o644), IsNil)

	initFlags.force = true
	out, err := runInitForTest(c)
	c.Assert(err, IsNil)
	for _, key := range invalidKeys {
		wantWarn := "WARNING: ignoring invalid manifest entry \"" + key + "\""
		c.Check(strings.Contains(out, wantWarn), Equals, true, Commentf("missing %q in out=%s", wantWarn, out))
	}
	wantStats := "(0 installed, 0 updated, 4 unchanged)"
	if symlinkCreated {
		c.Check(strings.Contains(out, "WARNING: skipping removed file under symlinked directory"), Equals, true, Commentf("out=%s", out))
		wantStats = "(0 installed, 0 updated, 4 unchanged, 1 skipped)"
	}
	c.Check(strings.Contains(out, filepath.Join(projectDir, ".agents", "skills")+" "+wantStats), Equals, true, Commentf("want %q in out=%s", wantStats, out))
	c.Check(hasRegularFile(filepath.Join(skillDir, "SKILL.md")), Equals, true)
	c.Check(hasRegularFile(filepath.Join(skillDir, "references", "cat.md")), Equals, true)
	c.Check(hasRegularFile(rootVictim), Equals, true)
	c.Check(hasRegularFile(linkedVictim), Equals, true)
}

func (s *MySuite) TestInitPruneIgnoresRemovedFileWhenParentIsRegularFile(c *C) {
	shareDir, projectDir, _, restore := setupInitEnv(c)
	defer restore()

	_, err := runInitForTest(c)
	c.Assert(err, IsNil)

	// Remove references/ from the packaged skill and replace the installed directory with a user file.
	c.Assert(os.RemoveAll(filepath.Join(shareDir, "skills", "cluster-blueprint-assistant", "references")), IsNil)
	refPath := filepath.Join(projectDir, ".agents", "skills", "cluster-blueprint-assistant", "references")
	c.Assert(os.RemoveAll(refPath), IsNil)
	c.Assert(os.WriteFile(refPath, []byte("user note\n"), 0o644), IsNil)

	_, err = runInitForTest(c)
	c.Assert(err, IsNil)
	got, err := os.ReadFile(refPath)
	c.Assert(err, IsNil)
	c.Check(string(got), Equals, "user note\n")
}

func (s *MySuite) TestInitUpsertMarkerBlockRejectsUnclosedFence(c *C) {
	input := "# Notes\n\n```bash\necho hello\n"
	_, err := upsertMarkerBlock(input, guardrailSnippet("project"))
	c.Assert(err, NotNil)
	c.Check(strings.Contains(err.Error(), "unclosed fenced code block"), Equals, true, Commentf("err=%v", err))
}

func (s *MySuite) TestInitConcurrentAtomicWritesLeaveNoWarningsOrTempFiles(c *C) {
	shareDir, _, _, restore := setupInitEnv(c)
	defer restore()

	skills, err := discoverRuntimeSkills(filepath.Join(shareDir, "skills"))
	c.Assert(err, IsNil)
	relTargets := []string{filepath.Join(".agents", "skills"), filepath.Join(".claude", "skills")}

	for trial := 0; trial < 5; trial++ {
		projectDir := c.MkDir()
		const workers = 6
		errs := make([]error, workers)
		outs := make([]string, workers)
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				var buf bytes.Buffer
				errs[idx] = installSkillsToTargets(&buf, skills, projectDir, relTargets, "1.0.0", false)
				outs[idx] = buf.String()
			}(i)
		}
		wg.Wait()
		for i := 0; i < workers; i++ {
			c.Assert(errs[i], IsNil, Commentf("trial=%d worker=%d", trial, i))
			c.Check(strings.Contains(outs[i], "WARNING:"), Equals, false, Commentf("trial=%d worker=%d out=%s", trial, i, outs[i]))
		}
		if runtime.GOOS != "windows" {
			info, serr := os.Lstat(filepath.Join(projectDir, ".agents", "skills", "xpk-to-clustertoolkit", "scripts", "helper.sh"))
			c.Assert(serr, IsNil)
			c.Check(info.Mode().Perm()&0o111 != 0, Equals, true)
		}
		walkErr := filepath.WalkDir(projectDir, func(p string, d fs.DirEntry, werr error) error {
			c.Assert(werr, IsNil)
			c.Check(strings.Contains(d.Name(), ".gcluster-tmp-"), Equals, false, Commentf("leftover temp file: %s", p))
			return nil
		})
		c.Assert(walkErr, IsNil)
	}
}

func (s *MySuite) TestInitActiveSkillRejectsMismatchedManifestAndPreflightsForcePerm(c *C) {
	_, projectDir, _, restore := setupInitEnv(c)
	defer restore()

	_, err := runInitForTest(c)
	c.Assert(err, IsNil)

	// Copy cluster-blueprint-assistant (including its manifest) over xpk-to-clustertoolkit.
	agentsSkills := filepath.Join(projectDir, ".agents", "skills")
	srcCBA := filepath.Join(agentsSkills, "cluster-blueprint-assistant")
	dstXPK := filepath.Join(agentsSkills, "xpk-to-clustertoolkit")
	c.Assert(os.RemoveAll(dstXPK), IsNil)
	c.Assert(os.MkdirAll(filepath.Join(dstXPK, "references"), 0o755), IsNil)
	for _, rel := range []string{skillManifestName, "SKILL.md", filepath.Join("references", "cat.md")} {
		raw, rerr := os.ReadFile(filepath.Join(srcCBA, rel))
		c.Assert(rerr, IsNil)
		c.Assert(os.WriteFile(filepath.Join(dstXPK, rel), raw, 0o644), IsNil)
	}
	claudeSkills := filepath.Join(projectDir, ".claude", "skills")
	c.Assert(os.RemoveAll(claudeSkills), IsNil)

	_, err = runInitForTest(c)
	c.Assert(err, NotNil)
	c.Check(strings.Contains(err.Error(), `manifest belongs to skill "cluster-blueprint-assistant"`), Equals, true, Commentf("err=%v", err))
	_, statClaude := os.Stat(claudeSkills)
	c.Check(os.IsNotExist(statClaude), Equals, true)

	// Under --force, colliding files are overwritten without deleting unrelated files from the copied skill.
	initFlags.force = true
	_, err = runInitForTest(c)
	c.Assert(err, IsNil)
	c.Check(hasRegularFile(filepath.Join(dstXPK, "references", "cat.md")), Equals, true)
	c.Check(hasRegularFile(filepath.Join(dstXPK, "scripts", "helper.sh")), Equals, true)
	raw, err := os.ReadFile(filepath.Join(dstXPK, skillManifestName))
	c.Assert(err, IsNil)
	var m skillManifest
	c.Assert(json.Unmarshal(raw, &m), IsNil)
	c.Check(m.Skill, Equals, "xpk-to-clustertoolkit")
	_, tracksOldRef := m.Files["references/cat.md"]
	c.Check(tracksOldRef, Equals, false)

	// Under --force, an unreadable manifest in the second target must still fail in preflight before rewriting the first target.
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		claudeManifest := filepath.Join(claudeSkills, "xpk-to-clustertoolkit", skillManifestName)
		c.Assert(os.Chmod(claudeManifest, 0o000), IsNil)
		defer func() { _ = os.Chmod(claudeManifest, 0o644) }()
		c.Assert(os.RemoveAll(agentsSkills), IsNil)
		_, err = runInitForTest(c)
		c.Assert(err, NotNil)
		_, statAgents := os.Stat(agentsSkills)
		c.Check(os.IsNotExist(statAgents), Equals, true)
	}
}

func (s *MySuite) TestInitRemovedSkillCorruptManifestWarningOmitsForce(c *C) {
	shareDir, projectDir, _, restore := setupInitEnv(c)
	defer restore()

	oldDir := filepath.Join(shareDir, "skills", "old-skill")
	c.Assert(os.MkdirAll(oldDir, 0o755), IsNil)
	c.Assert(os.WriteFile(filepath.Join(oldDir, "SKILL.md"), []byte("# Old\n"), 0o644), IsNil)
	_, err := runInitForTest(c)
	c.Assert(err, IsNil)

	c.Assert(os.RemoveAll(oldDir), IsNil)
	installedOldManifest := filepath.Join(projectDir, ".agents", "skills", "old-skill", skillManifestName)
	c.Assert(os.WriteFile(installedOldManifest, []byte("{broken"), 0o644), IsNil)

	out, err := runInitForTest(c)
	c.Assert(err, IsNil)
	c.Check(strings.Contains(out, "corrupt skill manifest"), Equals, true, Commentf("out=%s", out))
	c.Check(strings.Contains(out, "manually"), Equals, true, Commentf("out=%s", out))
	c.Check(strings.Contains(out, "--force"), Equals, false, Commentf("out=%s", out))

	// Active skill corrupt manifest error retains errCorruptManifest wrapping and the --force hint.
	root, err := os.OpenRoot(projectDir)
	c.Assert(err, IsNil)
	defer root.Close()
	_, activeErr := readActiveSkillManifest(root, projectDir, filepath.Join(".agents", "skills", "old-skill", skillManifestName), "old-skill", false)
	c.Assert(activeErr, NotNil)
	c.Check(errors.Is(activeErr, errCorruptManifest), Equals, true)
	c.Check(strings.Contains(activeErr.Error(), "re-run with --force to recreate"), Equals, true)

	// Missing manifest returns quietly without printing (<nil>).
	c.Assert(os.Remove(installedOldManifest), IsNil)
	var buf bytes.Buffer
	var st syncStats
	removed, perr := pruneOneRemovedSkill(&buf, root, projectDir, filepath.Join(".agents", "skills", "old-skill"), false, &st)
	c.Assert(perr, IsNil)
	c.Check(removed, Equals, false)
	c.Check(buf.String(), Equals, "")
}

func (s *MySuite) TestInitRefusesProjectInstallInsideExtractedBundle(c *C) {
	_, _, _, restore := setupInitEnv(c)
	defer restore()

	bundleDir := c.MkDir()
	seedFakeSkillsShare(c, bundleDir)
	c.Assert(os.MkdirAll(filepath.Join(bundleDir, "examples"), 0o755), IsNil)
	fakeBin := filepath.Join(bundleDir, "gcluster")
	c.Assert(os.WriteFile(fakeBin, []byte("bin"), 0o755), IsNil)
	gclusterExecutable = func() string { return fakeBin }

	subDir := filepath.Join(bundleDir, "nested")
	c.Assert(os.MkdirAll(subDir, 0o755), IsNil)
	c.Assert(os.Chdir(subDir), IsNil)

	_, err := runInitForTest(c)
	c.Assert(err, NotNil)
	c.Check(strings.Contains(err.Error(), "inside the gcluster skills directory"), Equals, true, Commentf("err=%v", err))

	// User scope still works when invoked from inside an extracted bundle.
	initFlags.skills = "user"
	_, err = runInitForTest(c)
	c.Assert(err, IsNil)
}

func (s *MySuite) TestInitConcurrentUpgradePruningIgnoresMissingFiles(c *C) {
	shareDir, _, _, restore := setupInitEnv(c)
	defer restore()

	v1Skills, err := discoverRuntimeSkills(filepath.Join(shareDir, "skills"))
	c.Assert(err, IsNil)
	c.Assert(os.Remove(filepath.Join(shareDir, "skills", "cluster-blueprint-assistant", "references", "cat.md")), IsNil)
	v2Skills, err := discoverRuntimeSkills(filepath.Join(shareDir, "skills"))
	c.Assert(err, IsNil)
	relTargets := []string{filepath.Join(".agents", "skills")}

	for trial := 0; trial < 8; trial++ {
		projectDir := c.MkDir()
		var seedBuf bytes.Buffer
		c.Assert(installSkillsToTargets(&seedBuf, v1Skills, projectDir, relTargets, "1.0.0", false), IsNil)
		const workers = 6
		errs := make([]error, workers)
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				var buf bytes.Buffer
				errs[idx] = installSkillsToTargets(&buf, v2Skills, projectDir, relTargets, "2.0.0", false)
			}(i)
		}
		wg.Wait()
		for i := 0; i < workers; i++ {
			c.Assert(errs[i], IsNil, Commentf("trial=%d worker=%d", trial, i))
		}
	}
}

func (s *MySuite) TestInitSkipsEmptyManifestWhenUnmanagedFolderFullySkipped(c *C) {
	_, projectDir, _, restore := setupInitEnv(c)
	defer restore()

	cbaDir := filepath.Join(projectDir, ".agents", "skills", "cluster-blueprint-assistant")
	c.Assert(os.MkdirAll(filepath.Join(cbaDir, "references"), 0o755), IsNil)
	c.Assert(os.WriteFile(filepath.Join(cbaDir, "SKILL.md"), []byte("custom skill\n"), 0o644), IsNil)
	c.Assert(os.WriteFile(filepath.Join(cbaDir, "references", "cat.md"), []byte("custom ref\n"), 0o644), IsNil)

	_, err := runInitForTest(c)
	c.Assert(err, IsNil)
	c.Check(hasRegularFile(filepath.Join(cbaDir, skillManifestName)), Equals, false)
}

func (s *MySuite) TestInitPeerSymlinkTrailingSlashAndPendingTarget(c *C) {
	// Trailing slash against an existing peer directory.
	_, proj1, _, restore1 := setupInitEnv(c)
	defer restore1()
	c.Assert(os.MkdirAll(filepath.Join(proj1, ".agents", "skills"), 0o755), IsNil)
	c.Assert(os.MkdirAll(filepath.Join(proj1, ".claude"), 0o755), IsNil)
	if err := os.Symlink("../.agents/skills/", filepath.Join(proj1, ".claude", "skills")); err != nil {
		c.Skip("symlinks not supported: " + err.Error())
	}
	out, err := runInitForTest(c)
	c.Assert(err, IsNil)
	c.Check(strings.Count(out, "Synced "), Equals, 1)

	// Pre-created .claude/skills -> ../.agents/skills before .agents/skills exists.
	_, proj2, _, restore2 := setupInitEnv(c)
	defer restore2()
	c.Assert(os.MkdirAll(filepath.Join(proj2, ".claude"), 0o755), IsNil)
	c.Assert(os.Symlink("../.agents/skills", filepath.Join(proj2, ".claude", "skills")), IsNil)
	out, err = runInitForTest(c)
	c.Assert(err, IsNil)
	c.Check(strings.Count(out, "Synced "), Equals, 1)
	c.Check(hasRegularFile(filepath.Join(proj2, ".agents", "skills", "cluster-blueprint-assistant", "SKILL.md")), Equals, true)

	// Reverse order: pre-created .agents/skills -> ../.claude/skills before .claude/skills exists.
	_, proj3, _, restore3 := setupInitEnv(c)
	defer restore3()
	c.Assert(os.MkdirAll(filepath.Join(proj3, ".agents"), 0o755), IsNil)
	c.Assert(os.Symlink("../.claude/skills", filepath.Join(proj3, ".agents", "skills")), IsNil)
	out, err = runInitForTest(c)
	c.Assert(err, IsNil)
	c.Check(strings.Count(out, "Synced "), Equals, 1)
	c.Check(strings.Contains(out, filepath.Join(proj3, ".claude", "skills")), Equals, true, Commentf("out=%s", out))
	c.Check(hasRegularFile(filepath.Join(proj3, ".claude", "skills", "cluster-blueprint-assistant", "SKILL.md")), Equals, true)

	// Mutual symlink cycle must still be rejected.
	_, proj4, _, restore4 := setupInitEnv(c)
	defer restore4()
	c.Assert(os.MkdirAll(filepath.Join(proj4, ".agents"), 0o755), IsNil)
	c.Assert(os.MkdirAll(filepath.Join(proj4, ".claude"), 0o755), IsNil)
	c.Assert(os.Symlink("../.claude/skills", filepath.Join(proj4, ".agents", "skills")), IsNil)
	c.Assert(os.Symlink("../.agents/skills", filepath.Join(proj4, ".claude", "skills")), IsNil)
	_, err = runInitForTest(c)
	c.Assert(err, NotNil)
}

func (s *MySuite) TestInitHelpAndGuardrailSnippetText(c *C) {
	c.Check(strings.Contains(initCmd.Long, "prune removed files"), Equals, true)
	forceUsage := initCmd.Flags().Lookup("force").Usage
	c.Check(strings.Contains(forceUsage, "dropped files"), Equals, true)
	c.Check(strings.Contains(forceUsage, "corrupt manifests"), Equals, true)
	appendUsage := initCmd.Flags().Lookup("append-instructions").Usage
	c.Check(strings.Contains(appendUsage, "AGENTS.md"), Equals, true)
	c.Check(strings.Contains(appendUsage, "--skills=project"), Equals, true)

	snippet := guardrailSnippet("project")
	c.Check(strings.Contains(snippet, "before running commands or editing files"), Equals, true)
	c.Check(strings.Contains(snippet, "generated deployment files (`.tf`, `.tfvars`, `.ghpc/`)"), Equals, true)
}

func (s *MySuite) TestInitMarkerIndentedAndUTF8BOM(c *C) {
	snippet := guardrailSnippet("project")

	// 4-space, tab, and space+tab indented markers are code blocks and must remain untouched.
	for _, indent := range []string{"    ", "\t", "  \t"} {
		input := "# Doc\n\n" + indent + guardrailStartMark + "\n" + indent + "example\n" + indent + guardrailEndMark + "\n"
		got, err := upsertMarkerBlock(input, snippet)
		c.Assert(err, IsNil)
		c.Check(strings.HasPrefix(got, input), Equals, true, Commentf("indent=%q got=%q", indent, got))
		c.Check(strings.Contains(got, "\n"+snippet+"\n"), Equals, true)
	}

	// Up to 3 leading spaces still counts as a standalone marker.
	indented3 := "   " + guardrailStartMark + "\nold\n   " + guardrailEndMark + "\n"
	got3, err := upsertMarkerBlock(indented3, snippet)
	c.Assert(err, IsNil)
	c.Check(got3, Equals, snippet+"\n")

	// Line-1 UTF-8 BOM + marker updates in place, preserves the BOM, and stays idempotent.
	bomMarker := utf8BOM + guardrailStartMark + "\nold\n" + guardrailEndMark + "\n"
	gotBOM, err := upsertMarkerBlock(bomMarker, snippet)
	c.Assert(err, IsNil)
	c.Check(gotBOM, Equals, utf8BOM+snippet+"\n")
	gotBOMAgain, err := upsertMarkerBlock(gotBOM, snippet)
	c.Assert(err, IsNil)
	c.Check(gotBOMAgain, Equals, gotBOM)

	// Line-1 UTF-8 BOM + fenced code block hides markers inside the fence.
	bomFence := utf8BOM + "```markdown\n" + guardrailStartMark + "\n```\n"
	gotFence, err := upsertMarkerBlock(bomFence, snippet)
	c.Assert(err, IsNil)
	c.Check(gotFence, Equals, bomFence+"\n"+snippet+"\n")
}
