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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hpc-toolkit/pkg/config"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/spf13/cobra"
)

const (
	skillManifestName  = ".gcluster-skill-manifest.json"
	guardrailStartMark = "<!-- gcluster:start -->"
	guardrailEndMark   = "<!-- gcluster:end -->"
)

var (
	initFlags struct {
		skills             string
		force              bool
		appendInstructions bool
	}

	// Hooks replaced in unit tests.
	initUserHomeDir = os.UserHomeDir
	initLookPath    = exec.LookPath
	initExecPath    = execPath
	initGOOS        = runtime.GOOS

	initCmd = &cobra.Command{
		Use:   "init",
		Short: "Install or refresh Cluster Toolkit agent skills in a project or user home directory.",
		Long: `Install or refresh packaged Cluster Toolkit agent skills (e.g. cluster-blueprint-assistant,
gke-kueue-debugging, xpk-to-clustertoolkit) for Gemini, Claude, Codex, and Cursor outside a
Cluster Toolkit git checkout.

Re-run after upgrading gcluster to refresh unmodified skill files automatically without
overwriting local edits (pass --force to overwrite locally modified files).`,
		Args:         cobra.NoArgs,
		RunE:         runInitCmd,
		SilenceUsage: true,
	}
)

func init() {
	initCmd.Flags().StringVar(&initFlags.skills, "skills", "project",
		"Where to install skills: 'project' (./.agents/skills and ./.claude/skills) or 'user' (~/.agents/skills, ~/.claude/skills, ~/.gemini/skills).")
	initCmd.Flags().BoolVar(&initFlags.force, "force", false,
		"Overwrite locally modified skill files.")
	initCmd.Flags().BoolVar(&initFlags.appendInstructions, "append-instructions", false,
		"Safely append or update the gcluster guardrail block in project GEMINI.md / CLAUDE.md / AGENTS.md.")
	rootCmd.AddCommand(initCmd)
}

type skillFile struct {
	Rel  string
	Data []byte
	Mode os.FileMode
}

type runtimeSkill struct {
	Name  string
	Files []skillFile
}

type skillManifest struct {
	Version string            `json:"version"`
	Files   map[string]string `json:"files"`
}

type syncStats struct {
	Installed int
	Updated   int
	Unchanged int
}

func runInitCmd(cmd *cobra.Command, _ []string) error {
	if err := validateInitFlags(initFlags.skills, initFlags.appendInstructions); err != nil {
		return err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("failed to determine current directory: %w", err)
	}
	out := cmd.OutOrStdout()
	binCmd := initExecPath()

	if initFlags.skills == "project" {
		skip, guardErr := checkProtectedProjectDir(out, cwd, binCmd)
		if guardErr != nil {
			return guardErr
		}
		if skip {
			return nil
		}
	}

	root, skipped, err := findSkillsRoot(exampleRoots())
	if err != nil {
		return err
	}
	for _, oldRoot := range skipped {
		fmt.Fprintf(out, "Skipping %s (no skills/ directory found).\n", oldRoot)
	}
	fmt.Fprintf(out, "Skills from: %s\n", root)

	skills, err := discoverRuntimeSkills(filepath.Join(root, "skills"))
	if err != nil {
		return err
	}
	targets, err := skillTargetDirs(initFlags.skills, cwd)
	if err != nil {
		return err
	}

	version := config.GetToolkitVersion()
	if err := installSkillsToTargets(out, skills, targets, version, initFlags.force); err != nil {
		return err
	}

	if err := handleGuardrailInstructions(out, cwd, binCmd); err != nil {
		return err
	}
	warnIfEphemeralInstall(out, binCmd)
	return nil
}

func validateInitFlags(scope string, appendInstructions bool) error {
	if scope != "project" && scope != "user" {
		return fmt.Errorf("invalid --skills value %q: must be 'project' or 'user'", scope)
	}
	if appendInstructions && scope != "project" {
		return fmt.Errorf("--append-instructions is only supported with --skills=project (it updates project-level GEMINI.md, CLAUDE.md, or AGENTS.md)")
	}
	return nil
}

func checkProtectedProjectDir(w io.Writer, cwd, binCmd string) (bool, error) {
	if isInstalledFile(cwd) {
		return false, fmt.Errorf(
			"refusing to run '%s init --skills=project' inside the gcluster install directory (%s); "+
				"cd into your project folder first (package upgrades wipe the install directory)",
			binCmd, cwd)
	}
	if repoRoot := isToolkitSourceCheckout(cwd); repoRoot != "" {
		fmt.Fprintf(w,
			"Cluster Toolkit source checkout detected at %s: skills/ and AGENTS.md are already active here.\n"+
				"Skipping project install to avoid creating untracked .claude/skills/ or editing AGENTS.md symlinks.\n"+
				"Run '%s init --skills=user' to install skills globally in your home directory.\n",
			repoRoot, binCmd)
		return true, nil
	}
	return false, nil
}

func isToolkitSourceCheckout(startDir string) string {
	dir := realPath(startDir)
	for {
		if hasDir(filepath.Join(dir, "skills")) &&
			hasDir(filepath.Join(dir, "examples")) &&
			hasFile(filepath.Join(dir, "AGENTS.md")) &&
			hasFile(filepath.Join(dir, "go.mod")) {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

func findSkillsRoot(roots []string) (string, []string, error) {
	var skipped []string
	for _, root := range roots {
		if hasRuntimeSkills(root) {
			return root, skipped, nil
		}
		skipped = append(skipped, root)
	}
	hint := "Upgrade via 'uv tool upgrade google-cloud-cluster-toolkit', 'pipx upgrade google-cloud-cluster-toolkit', or download a newer gcluster_bundle."
	if initGOOS == "windows" {
		hint = "On Windows, uv/pipx copy gcluster.exe instead of symlinking; install with 'pip install' inside a venv or use a newer gcluster_bundle .zip."
	}
	return "", skipped, fmt.Errorf("no packaged agent skills found in gcluster install or checkout roots. %s", hint)
}

func hasRuntimeSkills(root string) bool {
	skillsDir := filepath.Join(root, "skills")
	entries, err := os.ReadDir(skillsDir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.IsDir() && hasFile(filepath.Join(skillsDir, e.Name(), "SKILL.md")) {
			return true
		}
	}
	return false
}

func discoverRuntimeSkills(skillsDir string) ([]runtimeSkill, error) {
	entries, err := os.ReadDir(skillsDir)
	if err != nil {
		return nil, fmt.Errorf("failed to read skills directory %s: %w", skillsDir, err)
	}
	var skills []runtimeSkill
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(skillsDir, e.Name())
		if !hasFile(filepath.Join(dir, "SKILL.md")) {
			continue
		}
		files, err := collectSkillFiles(dir)
		if err != nil {
			return nil, err
		}
		skills = append(skills, runtimeSkill{Name: e.Name(), Files: files})
	}
	if len(skills) == 0 {
		return nil, fmt.Errorf("no valid skills (containing SKILL.md) found under %s", skillsDir)
	}
	return skills, nil
}

func collectSkillFiles(skillDir string) ([]skillFile, error) {
	var files []skillFile
	err := filepath.WalkDir(skillDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		name := d.Name()
		if d.IsDir() {
			if name == "__pycache__" {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlinks are not supported inside packaged skill %s: %s", skillDir, path)
		}
		if isExcludedSkillFilename(name) {
			return nil
		}
		rel, err := filepath.Rel(skillDir, path)
		if err != nil || strings.HasPrefix(rel, "..") {
			return fmt.Errorf("invalid skill file path %s", path)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if info.Mode()&0o111 != 0 {
			mode = 0o755
		}
		files = append(files, skillFile{Rel: filepath.ToSlash(rel), Data: data, Mode: mode})
		return nil
	})
	return files, err
}

func isExcludedSkillFilename(name string) bool {
	return name == ".DS_Store" || name == "EVAL.yaml" || strings.HasSuffix(name, "_test.py")
}

func skillTargetDirs(scope, cwd string) ([]string, error) {
	if scope == "project" {
		return []string{
			filepath.Join(cwd, ".agents", "skills"),
			filepath.Join(cwd, ".claude", "skills"),
		}, nil
	}
	home, err := initUserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("failed to resolve home directory: %w", err)
	}
	return []string{
		filepath.Join(home, ".agents", "skills"),
		filepath.Join(home, ".claude", "skills"),
		filepath.Join(home, ".gemini", "skills"),
	}, nil
}

func installSkillsToTargets(w io.Writer, skills []runtimeSkill, targets []string, version string, force bool) error {
	skillNames := make([]string, 0, len(skills))
	for _, s := range skills {
		skillNames = append(skillNames, s.Name)
	}
	for _, targetBase := range targets {
		var total syncStats
		for _, skill := range skills {
			st, err := syncOneSkill(skill, filepath.Join(targetBase, skill.Name), version, force)
			if err != nil {
				return err
			}
			total.Installed += st.Installed
			total.Updated += st.Updated
			total.Unchanged += st.Unchanged
		}
		fmt.Fprintf(w, "Synced %d skill(s) [%s] -> %s (%d installed, %d updated, %d unchanged)\n",
			len(skills), strings.Join(skillNames, ", "), targetBase,
			total.Installed, total.Updated, total.Unchanged)
	}
	return nil
}

func syncOneSkill(skill runtimeSkill, destDir, version string, force bool) (syncStats, error) {
	if !force {
		manifest := readSkillManifest(filepath.Join(destDir, skillManifestName))
		modified, err := findModifiedFiles(skill, destDir, manifest)
		if err != nil {
			return syncStats{}, err
		}
		if len(modified) > 0 {
			return syncStats{}, fmt.Errorf(
				"skill %q has file(s) modified locally under %s (%s); re-run with --force to overwrite",
				skill.Name, destDir, strings.Join(modified, ", "))
		}
	}
	return writeSkillFiles(skill, destDir, version)
}

func readSkillManifest(path string) *skillManifest {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var m skillManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil
	}
	return &m
}

func findModifiedFiles(skill runtimeSkill, destDir string, manifest *skillManifest) ([]string, error) {
	var modified []string
	for _, f := range skill.Files {
		dst := filepath.Join(destDir, filepath.FromSlash(f.Rel))
		existing, err := os.ReadFile(dst)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		existingHash := sha256Hex(existing)
		sourceHash := sha256Hex(f.Data)
		if existingHash == sourceHash {
			continue
		}
		if manifest == nil || manifest.Files[f.Rel] != existingHash {
			modified = append(modified, f.Rel)
		}
	}
	return modified, nil
}

func writeSkillFiles(skill runtimeSkill, destDir, version string) (syncStats, error) {
	var st syncStats
	manifest := skillManifest{Version: version, Files: make(map[string]string, len(skill.Files))}
	for _, f := range skill.Files {
		dst := filepath.Join(destDir, filepath.FromSlash(f.Rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return st, err
		}
		srcHash := sha256Hex(f.Data)
		manifest.Files[f.Rel] = srcHash

		existing, err := os.ReadFile(dst)
		switch {
		case os.IsNotExist(err):
			st.Installed++
		case err != nil:
			return st, err
		case sha256Hex(existing) == srcHash:
			st.Unchanged++
			continue
		default:
			st.Updated++
		}
		if err := os.WriteFile(dst, f.Data, f.Mode); err != nil {
			return st, err
		}
		if err := os.Chmod(dst, f.Mode); err != nil {
			return st, err
		}
	}
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return st, err
	}
	if err := os.WriteFile(filepath.Join(destDir, skillManifestName), append(raw, '\n'), 0o644); err != nil {
		return st, err
	}
	return st, nil
}

func handleGuardrailInstructions(w io.Writer, cwd, binCmd string) error {
	snippet := guardrailSnippet(binCmd)
	if initFlags.appendInstructions && initFlags.skills == "project" {
		updated, err := appendInstructionsToProject(cwd, snippet)
		if err != nil {
			return err
		}
		fmt.Fprintf(w, "Updated guardrail block in: %s\n", strings.Join(updated, ", "))
		return nil
	}
	fmt.Fprintf(w, "\nOptional: paste this short guardrail pointer into your GEMINI.md, CLAUDE.md, or AGENTS.md (or re-run '%s init --append-instructions'):\n\n%s\n",
		binCmd, snippet)
	return nil
}

func guardrailSnippet(binCmd string) string {
	return strings.Join([]string{
		guardrailStartMark,
		"For Cluster Toolkit blueprints, deployments, and GKE jobs, load the matching skill under `.agents/skills/` (or `.claude/skills/`) before editing files.",
		fmt.Sprintf("Never run `terraform` directly or edit shipped templates/generated `.ghpc/` files; use `%[1]s explain` / `%[1]s expand` / `%[1]s create`, keep overrides in an untracked `deployment.yaml` (`ai_assisted: true`), and ask for explicit `yes` before `%[1]s deploy`/`destroy` or destructive actions.", binCmd),
		guardrailEndMark,
	}, "\n")
}

func appendInstructionsToProject(cwd, snippet string) ([]string, error) {
	candidates := []string{"GEMINI.md", "CLAUDE.md", "AGENTS.md"}
	cwdReal := realPath(cwd)
	var targets []string
	var seen []string

	for _, name := range candidates {
		p := filepath.Join(cwd, name)
		if _, err := os.Lstat(p); os.IsNotExist(err) {
			continue
		}
		resolved := realPath(p)
		rel, err := filepath.Rel(cwdReal, resolved)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return nil, fmt.Errorf("refusing to edit %s: resolves outside project directory (%s)", p, resolved)
		}
		if !slices.Contains(seen, resolved) {
			seen = append(seen, resolved)
			targets = append(targets, resolved)
		}
	}
	if len(targets) == 0 {
		targets = append(targets, filepath.Join(cwd, "AGENTS.md"))
	}

	var updated []string
	for _, target := range targets {
		existing, err := os.ReadFile(target)
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		next, err := upsertMarkerBlock(string(existing), snippet)
		if err != nil {
			return nil, fmt.Errorf("refusing to edit %s: %w", target, err)
		}
		if err := os.WriteFile(target, []byte(next), 0o644); err != nil {
			return nil, err
		}
		updated = append(updated, filepath.Base(target))
	}
	return updated, nil
}

func upsertMarkerBlock(existing, snippet string) (string, error) {
	startIdx := strings.Index(existing, guardrailStartMark)
	endIdx := strings.Index(existing, guardrailEndMark)
	if startIdx >= 0 && endIdx < 0 {
		return "", fmt.Errorf("found %s without matching %s; close or remove the unclosed marker block and retry",
			guardrailStartMark, guardrailEndMark)
	}
	if endIdx >= 0 && (startIdx < 0 || endIdx < startIdx) {
		return "", fmt.Errorf("found %s without preceding %s; fix the marker block and retry",
			guardrailEndMark, guardrailStartMark)
	}
	if startIdx >= 0 {
		before := existing[:startIdx]
		after := existing[endIdx+len(guardrailEndMark):]
		out := before + snippet + after
		if !strings.HasSuffix(out, "\n") {
			out += "\n"
		}
		return out, nil
	}
	trimmed := strings.TrimRight(existing, "\n")
	if trimmed == "" {
		return snippet + "\n", nil
	}
	return trimmed + "\n\n" + snippet + "\n", nil
}

func warnIfEphemeralInstall(w io.Writer, binCmd string) {
	exe := filepath.ToSlash(gclusterExecutable())
	isEphemeral := strings.Contains(exe, "/uv/cache/") || strings.Contains(exe, "/pipx/tmp/")
	_, lookErr := initLookPath("gcluster")
	if lookErr != nil || isEphemeral {
		fmt.Fprintf(w,
			"\nWARNING: '%s' does not appear to be persistently installed on PATH (e.g. run via temporary uvx).\n"+
				"Install persistently so coding agents can run gcluster across turns:\n"+
				"  uv tool install google-cloud-cluster-toolkit   # or: pipx install google-cloud-cluster-toolkit\n",
			binCmd)
	}
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func hasDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func hasFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}
