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
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hpc-toolkit/pkg/config"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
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
	errCorruptManifest   = errors.New("corrupt skill manifest")
	instructionFileNames = []string{"GEMINI.md", "CLAUDE.md", "AGENTS.md"}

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

	ephemeralInstallPathMarkers = []string{
		"/.cache/uv/",
		"/library/caches/uv/",
		"/uv/cache/",
		"/.cache/pipx/",
		"/library/caches/pipx/",
		"/pipx/cache/",
		"/pipx/tmp/",
	}

	initCmd = &cobra.Command{
		Use:   "init",
		Short: "Install or refresh Cluster Toolkit agent skills in a project or user home directory.",
		Long: `Install or refresh packaged Cluster Toolkit agent skills (e.g. cluster-blueprint-assistant,
cluster-job-submit, gke-kueue-debugging, xpk-to-clustertoolkit) for Gemini, Claude, Codex, and
Cursor outside a Cluster Toolkit git checkout.

Re-run after upgrading gcluster to refresh unmodified skill files and prune removed files
or skills automatically without overwriting local edits (pass --force to overwrite modified
files, remove locally modified dropped files, recreate corrupt manifests, or take over a
folder whose manifest belongs to another skill without deleting unrelated files).`,
		Args:         cobra.NoArgs,
		RunE:         runInitCmd,
		SilenceUsage: true,
	}
)

func init() {
	initCmd.Flags().StringVar(&initFlags.skills, "skills", "project",
		"Where to install skills: 'project' (./.agents/skills and ./.claude/skills) or 'user' (~/.agents/skills and ~/.claude/skills).")
	initCmd.Flags().BoolVar(&initFlags.force, "force", false,
		"Overwrite locally modified skill files, delete locally modified dropped files, recreate corrupt manifests, and take over mismatched-skill folders without deleting unrelated files.")
	initCmd.Flags().BoolVar(&initFlags.appendInstructions, "append-instructions", false,
		"Safely append or update the gcluster guardrail block in project GEMINI.md / CLAUDE.md / AGENTS.md (creates AGENTS.md if none exist; requires --skills=project).")
	rootCmd.AddCommand(initCmd)
}

type skillFile struct {
	Rel  string
	Data []byte
	Hash string
	Mode os.FileMode
}

type runtimeSkill struct {
	Name  string
	Files []skillFile
}

type skillManifest struct {
	Skill   string            `json:"skill"`
	Version string            `json:"version"`
	Files   map[string]string `json:"files"`
}

type syncStats struct {
	Installed int
	Updated   int
	Unchanged int
	Removed   int
	Skipped   int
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
		if guardErr != nil || skip {
			return guardErr
		}
	}

	skills, skillsRoot, err := loadInitSkills(out)
	if err != nil {
		return err
	}
	if initFlags.skills == "project" && isPathWithin(cwd, skillsRoot) {
		return fmt.Errorf(
			"refusing to run '%s init --skills=project' inside the gcluster skills directory (%s); "+
				"cd into your project folder first or run '%s init --skills=user'",
			binCmd, skillsRoot, binCmd)
	}
	scopeRoot, relTargets, err := skillTargetDirs(initFlags.skills, cwd)
	if err != nil {
		return err
	}

	instructionPlan, err := planInstructionUpdates(cwd, initFlags.skills, initFlags.appendInstructions)
	if err != nil {
		return err
	}

	version := config.GetToolkitVersion()
	if err := installSkillsToTargets(out, skills, scopeRoot, relTargets, version, initFlags.force); err != nil {
		return err
	}

	if err := handleGuardrailInstructions(out, cwd, binCmd, initFlags.skills, initFlags.appendInstructions, instructionPlan); err != nil {
		return err
	}
	warnIfEphemeralInstall(out, binCmd)
	return nil
}

func loadInitSkills(w io.Writer) ([]runtimeSkill, string, error) {
	root, skipped, err := findSkillsRoot(skillSourceRoots())
	if err != nil {
		return nil, "", err
	}
	for _, oldRoot := range skipped {
		fmt.Fprintf(w, "Skipping %s (no skills/ directory found).\n", oldRoot)
	}
	fmt.Fprintf(w, "Skills from: %s\n", root)
	skills, err := discoverRuntimeSkills(filepath.Join(root, "skills"))
	return skills, root, err
}

func isPathWithin(path, base string) bool {
	if path == "" || base == "" {
		return false
	}
	rel, err := filepath.Rel(realPath(base), realPath(path))
	return err == nil && filepath.IsLocal(rel)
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
			isToolkitGoMod(filepath.Join(dir, "go.mod")) {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

func isToolkitGoMod(path string) bool {
	if !hasFile(path) {
		return false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) == "module hpc-toolkit" {
			return true
		}
	}
	return false
}

// skillSourceRoots returns the directories searched for packaged skills, in
// priority order, without duplicates:
//  1. the share directory installed alongside the binary (pip, uv, pipx);
//  2. the checkout or release bundle containing the running gcluster binary.
//
// Putting installedShareDir first ensures a venv placed inside a repo checkout
// installs its own packaged skills instead of walking up to the parent checkout.
// Unlike exampleRoots, this intentionally skips cwd so running `gcluster init`
// (especially with --skills=user) inside an unrelated repo, fork, or older
// branch cannot install that directory's skills under the binary's version.
func skillSourceRoots() []string {
	var roots []string
	add := func(root string) {
		if root != "" && !slices.Contains(roots, root) {
			roots = append(roots, root)
		}
	}
	add(installedShareDir())
	if exe := gclusterExecutable(); exe != "" {
		add(walkUpForExplainRoot(filepath.Dir(exe)))
	}
	return roots
}

func findSkillsRoot(roots []string) (string, []string, error) {
	var skipped []string
	for _, root := range roots {
		if hasRuntimeSkills(root) {
			return root, skipped, nil
		}
		skipped = append(skipped, root)
	}
	hint := "Upgrade via 'uv tool upgrade google-cloud-cluster-toolkit', 'pipx upgrade google-cloud-cluster-toolkit', or 'pip install --upgrade google-cloud-cluster-toolkit'."
	return "", skipped, fmt.Errorf("no packaged agent skills found in gcluster install or checkout roots. %s", hint)
}

func hasRuntimeSkills(root string) bool {
	skillsDir := filepath.Join(root, "skills")
	entries, err := os.ReadDir(skillsDir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.IsDir() && hasRegularFile(filepath.Join(skillsDir, e.Name(), "SKILL.md")) {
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
		if !hasRegularFile(filepath.Join(dir, "SKILL.md")) {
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
		if !d.Type().IsRegular() {
			return fmt.Errorf("only regular files are supported inside packaged skill %s: %s", skillDir, path)
		}
		if isExcludedSkillFilename(name) {
			return nil
		}
		rel, err := filepath.Rel(skillDir, path)
		if err != nil {
			return fmt.Errorf("failed to resolve skill file path %s: %w", path, err)
		}
		if !filepath.IsLocal(rel) {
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
		files = append(files, skillFile{Rel: filepath.ToSlash(rel), Data: data, Hash: sha256Hex(data), Mode: mode})
		return nil
	})
	return files, err
}

func isExcludedSkillFilename(name string) bool {
	return name == ".DS_Store" || name == "EVAL.yaml" || name == skillManifestName || strings.HasSuffix(name, "_test.py")
}

func skillTargetDirs(scope, cwd string) (string, []string, error) {
	if scope == "project" {
		return cwd, []string{
			filepath.Join(".agents", "skills"),
			filepath.Join(".claude", "skills"),
		}, nil
	}
	home, err := initUserHomeDir()
	if err != nil {
		return "", nil, fmt.Errorf("failed to resolve home directory: %w", err)
	}
	return home, []string{
		filepath.Join(".agents", "skills"),
		filepath.Join(".claude", "skills"),
	}, nil
}

func (s *syncStats) add(other syncStats) {
	s.Installed += other.Installed
	s.Updated += other.Updated
	s.Unchanged += other.Unchanged
	s.Removed += other.Removed
	s.Skipped += other.Skipped
}

func formatSyncStats(st syncStats) string {
	parts := []string{
		fmt.Sprintf("%d installed", st.Installed),
		fmt.Sprintf("%d updated", st.Updated),
		fmt.Sprintf("%d unchanged", st.Unchanged),
	}
	if st.Removed > 0 {
		parts = append(parts, fmt.Sprintf("%d removed", st.Removed))
	}
	if st.Skipped > 0 {
		parts = append(parts, fmt.Sprintf("%d skipped", st.Skipped))
	}
	return strings.Join(parts, ", ")
}

func installSkillsToTargets(w io.Writer, skills []runtimeSkill, scopeRoot string, relTargets []string, version string, force bool) error {
	root, err := os.OpenRoot(scopeRoot)
	if err != nil {
		return fmt.Errorf("failed to open target root %s: %w", scopeRoot, err)
	}
	defer root.Close()

	if err := preflightSkillTargets(root, scopeRoot, skills, relTargets, force); err != nil {
		return err
	}

	skillNames := make([]string, 0, len(skills))
	activeSkills := make(map[string]struct{}, len(skills))
	for _, s := range skills {
		skillNames = append(skillNames, s.Name)
		activeSkills[s.Name] = struct{}{}
	}
	var syncedBases []os.FileInfo
	for _, relBase := range orderSkillTargets(root, relTargets) {
		if isSameTrackedDir(root, relBase, syncedBases) {
			continue
		}
		var total syncStats
		for _, skill := range skills {
			st, err := writeSkillFiles(w, root, scopeRoot, skill, filepath.Join(relBase, skill.Name), version, force)
			if err != nil {
				return err
			}
			total.add(st)
		}
		pruned, removedSkills, err := pruneRemovedSkills(w, root, scopeRoot, relBase, activeSkills, force)
		if err != nil {
			return err
		}
		total.add(pruned)
		if info, err := root.Stat(relBase); err == nil {
			syncedBases = append(syncedBases, info)
		}
		removedNote := ""
		if len(removedSkills) > 0 {
			removedNote = fmt.Sprintf("; removed skills: %s", strings.Join(removedSkills, ", "))
		}
		fmt.Fprintf(w, "Synced %d skill(s) [%s] -> %s (%s)%s\n",
			len(skills), strings.Join(skillNames, ", "), filepath.Join(scopeRoot, relBase), formatSyncStats(total), removedNote)
	}
	return nil
}

func isSameTrackedDir(root *os.Root, relBase string, seen []os.FileInfo) bool {
	info, err := root.Stat(relBase)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(seen, func(prev os.FileInfo) bool { return os.SameFile(prev, info) })
}

func orderSkillTargets(root *os.Root, relTargets []string) []string {
	var dirs, links []string
	for _, relBase := range relTargets {
		info, err := root.Lstat(relBase)
		if err == nil && info.Mode()&os.ModeSymlink != 0 {
			links = append(links, relBase)
			continue
		}
		dirs = append(dirs, relBase)
	}
	return append(dirs, links...)
}

func preflightSkillTargets(root *os.Root, scopeRoot string, skills []runtimeSkill, relTargets []string, force bool) error {
	for _, relBase := range relTargets {
		danglingPeer, err := validateSkillBaseAncestors(root, scopeRoot, relBase, relTargets)
		if err != nil {
			return err
		}
		if danglingPeer {
			continue
		}
		for _, skill := range skills {
			destRel := filepath.Join(relBase, skill.Name)
			if err := ensureSafeSkillDest(root, scopeRoot, destRel, skill, force); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateSkillBaseAncestors(root *os.Root, scopeRoot, relBase string, relTargets []string) (bool, error) {
	if parent := filepath.Dir(relBase); parent != "." && parent != string(filepath.Separator) {
		if err := rejectUnsafeDir(root, scopeRoot, parent); err != nil {
			return false, err
		}
	}
	info, err := root.Lstat(relBase)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("refusing to write %s: %w", filepath.Join(scopeRoot, relBase), err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return validateSkillBaseSymlink(root, scopeRoot, relBase, relTargets)
	}
	if !info.IsDir() {
		return false, fmt.Errorf("refusing to overwrite non-directory %s", filepath.Join(scopeRoot, relBase))
	}
	return false, nil
}

func validateSkillBaseSymlink(root *os.Root, scopeRoot, relBase string, relTargets []string) (bool, error) {
	target, err := root.Readlink(relBase)
	if err != nil {
		return false, fmt.Errorf("refusing to write %s: %w", filepath.Join(scopeRoot, relBase), err)
	}
	peer, ok := allowedSkillTargetPeer(relBase, target, relTargets)
	if !ok {
		return false, fmt.Errorf("refusing to follow symlink %s -> %s (only relative links between skill target directories are allowed)",
			filepath.Join(scopeRoot, relBase), target)
	}
	statInfo, err := root.Stat(relBase)
	if errors.Is(err, fs.ErrNotExist) {
		return validateDanglingPeerTarget(root, scopeRoot, relBase, peer, err)
	}
	if err != nil {
		return false, fmt.Errorf("refusing to write %s: symlink does not resolve to an existing directory (%w)",
			filepath.Join(scopeRoot, relBase), err)
	}
	if !statInfo.IsDir() {
		return false, fmt.Errorf("refusing to overwrite non-directory %s", filepath.Join(scopeRoot, relBase))
	}
	return false, nil
}

func validateDanglingPeerTarget(root *os.Root, scopeRoot, relBase, peer string, statErr error) (bool, error) {
	if parent := filepath.Dir(peer); parent != "." && parent != string(filepath.Separator) {
		if err := rejectUnsafeDir(root, scopeRoot, parent); err != nil {
			return false, err
		}
	}
	if _, err := root.Lstat(peer); errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	return false, fmt.Errorf("refusing to write %s: symlink does not resolve to an existing directory (%w)",
		filepath.Join(scopeRoot, relBase), statErr)
}

func allowedSkillTargetPeer(relBase, target string, relTargets []string) (string, bool) {
	if filepath.IsAbs(target) {
		return "", false
	}
	slashTarget := strings.TrimSuffix(filepath.ToSlash(target), "/")
	for _, other := range relTargets {
		if other != relBase && slashTarget == "../"+filepath.ToSlash(other) {
			return other, true
		}
	}
	return "", false
}

func ensureSafeSkillDest(root *os.Root, scopeRoot, destRel string, skill runtimeSkill, force bool) error {
	if err := rejectUnsafeDir(root, scopeRoot, destRel); err != nil {
		return err
	}
	manifestRel := filepath.Join(destRel, skillManifestName)
	if err := rejectUnsafeFile(root, scopeRoot, manifestRel); err != nil {
		return err
	}
	if _, err := readActiveSkillManifest(root, scopeRoot, manifestRel, skill.Name, force); err != nil {
		return err
	}
	for _, f := range skill.Files {
		rel := filepath.FromSlash(f.Rel)
		if err := checkSkillSubdirsTopDown(root, scopeRoot, destRel, rel); err != nil {
			return err
		}
		if err := rejectUnsafeFile(root, scopeRoot, filepath.Join(destRel, rel)); err != nil {
			return err
		}
	}
	return nil
}

func checkSkillSubdirsTopDown(root *os.Root, scopeRoot, destRel, relOS string) error {
	dir := filepath.Dir(relOS)
	if dir == "." || dir == string(filepath.Separator) {
		return nil
	}
	cur := destRel
	for _, part := range strings.Split(filepath.ToSlash(dir), "/") {
		cur = filepath.Join(cur, part)
		if err := rejectUnsafeDir(root, scopeRoot, cur); err != nil {
			return err
		}
	}
	return nil
}

func rejectUnsafeDir(root *os.Root, scopeRoot, rel string) error {
	info, err := root.Lstat(rel)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("refusing to write %s: %w", filepath.Join(scopeRoot, rel), err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to overwrite symlink %s", filepath.Join(scopeRoot, rel))
	}
	if !info.IsDir() {
		return fmt.Errorf("refusing to overwrite non-directory %s", filepath.Join(scopeRoot, rel))
	}
	return nil
}

func rejectUnsafeFile(root *os.Root, scopeRoot, rel string) error {
	info, err := root.Lstat(rel)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("refusing to write %s: %w", filepath.Join(scopeRoot, rel), err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to overwrite symlink %s", filepath.Join(scopeRoot, rel))
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("refusing to write non-regular file %s", filepath.Join(scopeRoot, rel))
	}
	return nil
}

func readSkillManifest(root *os.Root, scopeRoot, relPath string) (*skillManifest, error) {
	data, err := root.ReadFile(relPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read manifest %s: %w", filepath.Join(scopeRoot, relPath), err)
	}
	var m skillManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("%w %s: %w", errCorruptManifest, filepath.Join(scopeRoot, relPath), err)
	}
	return &m, nil
}

func readActiveSkillManifest(root *os.Root, scopeRoot, manifestRel, skillName string, force bool) (*skillManifest, error) {
	prev, err := readSkillManifest(root, scopeRoot, manifestRel)
	if err != nil {
		if errors.Is(err, errCorruptManifest) {
			if force {
				return nil, nil
			}
			return nil, fmt.Errorf("%w (re-run with --force to recreate)", err)
		}
		return nil, err
	}
	if prev != nil && prev.Skill != "" && prev.Skill != skillName {
		if force {
			return nil, nil
		}
		return nil, fmt.Errorf("refusing to overwrite %s: manifest belongs to skill %q (move or rename it, or re-run with --force to overwrite without deleting unrelated files)",
			filepath.Join(scopeRoot, filepath.Dir(manifestRel)), prev.Skill)
	}
	return prev, nil
}

func prevManifestHash(m *skillManifest, rel string) (string, bool) {
	if m == nil || m.Files == nil {
		return "", false
	}
	h, ok := m.Files[rel]
	return h, ok
}

func writeSkillManifest(root *os.Root, relPath string, manifest skillManifest) error {
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(root, relPath, append(raw, '\n'), 0o644)
}

func createAtomicTempFile(root *os.Root, dir, base string, mode os.FileMode) (string, *os.File, error) {
	var suffix [8]byte
	for i := 0; i < 16; i++ {
		if _, err := rand.Read(suffix[:]); err != nil {
			return "", nil, err
		}
		tmp := filepath.Join(dir, fmt.Sprintf(".%s.gcluster-tmp-%s", base, hex.EncodeToString(suffix[:])))
		f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
		if !errors.Is(err, fs.ErrExist) {
			return tmp, f, err
		}
	}
	return "", nil, fmt.Errorf("failed to create unique temporary file for %s", base)
}

func writeFileAtomic(root *os.Root, rel string, data []byte, mode os.FileMode) error {
	tmp, f, err := createAtomicTempFile(root, filepath.Dir(rel), filepath.Base(rel), mode)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil && runtime.GOOS != "windows" {
		err = f.Chmod(mode)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = root.Rename(tmp, rel)
	}
	if err != nil {
		_ = root.Remove(tmp)
	}
	return err
}

func writeSkillFiles(w io.Writer, root *os.Root, scopeRoot string, skill runtimeSkill, destRel, version string, force bool) (syncStats, error) {
	var st syncStats
	manifestRel := filepath.Join(destRel, skillManifestName)
	prevManifest, err := readActiveSkillManifest(root, scopeRoot, manifestRel, skill.Name, force)
	if err != nil {
		return st, err
	}
	manifest := skillManifest{Skill: skill.Name, Version: version, Files: make(map[string]string, len(skill.Files))}
	activeRel := make(map[string]struct{}, len(skill.Files))
	for _, f := range skill.Files {
		activeRel[f.Rel] = struct{}{}
	}
	if err := pruneRemovedSkillFiles(w, root, scopeRoot, destRel, prevManifest, activeRel, &manifest, force, &st); err != nil {
		return st, err
	}
	for _, f := range skill.Files {
		if err := syncSingleSkillFile(w, root, scopeRoot, destRel, f, prevManifest, &manifest, force, &st); err != nil {
			return st, err
		}
	}
	if (prevManifest == nil && len(manifest.Files) == 0) || manifestUnchanged(prevManifest, manifest, version, st) {
		return st, nil
	}
	if err := writeSkillManifest(root, manifestRel, manifest); err != nil {
		return st, err
	}
	return st, nil
}

func manifestUnchanged(prev *skillManifest, next skillManifest, version string, st syncStats) bool {
	return prev != nil && st.Installed == 0 && st.Updated == 0 && st.Removed == 0 &&
		prev.Skill == next.Skill && prev.Version == version && maps.Equal(prev.Files, next.Files)
}

func syncSingleSkillFile(w io.Writer, root *os.Root, scopeRoot, destRel string, f skillFile, prevManifest, manifest *skillManifest, force bool, st *syncStats) error {
	dst := filepath.Join(destRel, filepath.FromSlash(f.Rel))
	if err := root.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	manifest.Files[f.Rel] = f.Hash

	existing, err := root.ReadFile(dst)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		st.Installed++
	case err != nil:
		return err
	case sha256Hex(existing) == f.Hash:
		return restoreFileModeIfNeeded(root, dst, f.Mode, st)
	default:
		existingHash := sha256Hex(existing)
		prevHash, tracked := prevManifestHash(prevManifest, f.Rel)
		if !force && (!tracked || prevHash != existingHash) {
			fmt.Fprintf(w, "WARNING: skipping locally modified file %s (re-run with --force to overwrite)\n",
				filepath.Join(scopeRoot, dst))
			if tracked {
				manifest.Files[f.Rel] = prevHash
			} else {
				delete(manifest.Files, f.Rel)
			}
			st.Skipped++
			return nil
		}
		st.Updated++
	}
	return writeFileAtomic(root, dst, f.Data, f.Mode)
}

func restoreFileModeIfNeeded(root *os.Root, dst string, wantMode os.FileMode, st *syncStats) error {
	if runtime.GOOS == "windows" {
		st.Unchanged++
		return nil
	}
	info, err := root.Lstat(dst)
	if err != nil {
		return err
	}
	if info.Mode().Perm() != wantMode {
		if err := root.Chmod(dst, wantMode); err != nil {
			return err
		}
		st.Updated++
		return nil
	}
	st.Unchanged++
	return nil
}

func pruneRemovedSkillFiles(w io.Writer, root *os.Root, scopeRoot, destRel string, prevManifest *skillManifest, activeRel map[string]struct{}, manifest *skillManifest, force bool, st *syncStats) error {
	if prevManifest == nil || len(prevManifest.Files) == 0 {
		return nil
	}
	for _, rel := range slices.Sorted(maps.Keys(prevManifest.Files)) {
		if _, ok := activeRel[rel]; ok {
			continue
		}
		prevHash := prevManifest.Files[rel]
		kept, err := pruneTrackedFile(w, root, scopeRoot, destRel, rel, prevHash, force, st)
		if err != nil {
			return err
		}
		if kept {
			manifest.Files[rel] = prevHash
		}
	}
	return nil
}

func pruneRemovedSkills(w io.Writer, root *os.Root, scopeRoot, relBase string, activeSkills map[string]struct{}, force bool) (syncStats, []string, error) {
	var st syncStats
	var removedSkills []string
	dir, err := root.Open(relBase)
	if errors.Is(err, fs.ErrNotExist) {
		return st, nil, nil
	}
	if err != nil {
		return st, nil, err
	}
	entries, readErr := dir.ReadDir(-1)
	closeErr := dir.Close()
	if readErr != nil {
		return st, nil, readErr
	}
	if closeErr != nil {
		return st, nil, closeErr
	}
	slices.SortFunc(entries, func(a, b fs.DirEntry) int {
		return strings.Compare(a.Name(), b.Name())
	})
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if _, ok := activeSkills[e.Name()]; ok {
			continue
		}
		removed, err := pruneOneRemovedSkill(w, root, scopeRoot, filepath.Join(relBase, e.Name()), force, &st)
		if err != nil {
			return st, nil, err
		}
		if removed {
			removedSkills = append(removedSkills, e.Name())
		}
	}
	return st, removedSkills, nil
}

func pruneOneRemovedSkill(w io.Writer, root *os.Root, scopeRoot, skillRel string, force bool, st *syncStats) (bool, error) {
	manifestRel := filepath.Join(skillRel, skillManifestName)
	info, err := root.Lstat(manifestRel)
	if err != nil || !info.Mode().IsRegular() {
		return false, nil
	}
	prevManifest, err := readSkillManifest(root, scopeRoot, manifestRel)
	if err != nil {
		fmt.Fprintf(w, "WARNING: skipping removed skill %s (%v); inspect or remove this folder manually\n", filepath.Join(scopeRoot, skillRel), err)
		return false, nil
	}
	if prevManifest == nil {
		return false, nil
	}
	skillName := filepath.Base(skillRel)
	if prevManifest.Skill != skillName {
		return false, nil
	}
	kept := make(map[string]string)
	for _, rel := range slices.Sorted(maps.Keys(prevManifest.Files)) {
		prevHash := prevManifest.Files[rel]
		keep, err := pruneTrackedFile(w, root, scopeRoot, skillRel, rel, prevHash, force, st)
		if err != nil {
			return false, err
		}
		if keep {
			kept[rel] = prevHash
		}
	}
	if err := finalizeRemovedSkillDir(w, root, scopeRoot, skillRel, skillName, manifestRel, prevManifest.Version, kept); err != nil {
		return false, err
	}
	return len(kept) == 0, nil
}

func finalizeRemovedSkillDir(w io.Writer, root *os.Root, scopeRoot, skillRel, skillName, manifestRel, prevVersion string, kept map[string]string) error {
	if len(kept) > 0 {
		return writeSkillManifest(root, manifestRel, skillManifest{Skill: skillName, Version: prevVersion, Files: kept})
	}
	if err := root.Remove(manifestRel); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := root.Remove(skillRel); err != nil && !errors.Is(err, fs.ErrNotExist) {
		fmt.Fprintf(w, "Note: kept non-empty removed skill directory %s (contains unmanaged files)\n", filepath.Join(scopeRoot, skillRel))
	}
	return nil
}

func isValidManifestRel(rel string) bool {
	if rel == "" || strings.ContainsRune(rel, '\\') || path.Clean(rel) != rel {
		return false
	}
	relOS := filepath.FromSlash(rel)
	return filepath.IsLocal(relOS) && relOS != "." && relOS != skillManifestName
}

func hasSymlinkParent(root *os.Root, skillRel, relOS string) bool {
	for dir := filepath.Dir(relOS); dir != "." && dir != string(filepath.Separator); dir = filepath.Dir(dir) {
		info, err := root.Lstat(filepath.Join(skillRel, dir))
		if err == nil && info.Mode()&os.ModeSymlink != 0 {
			return true
		}
	}
	return false
}

func hasNonDirParent(root *os.Root, skillRel, relOS string) bool {
	for dir := filepath.Dir(relOS); dir != "." && dir != string(filepath.Separator); dir = filepath.Dir(dir) {
		info, err := root.Lstat(filepath.Join(skillRel, dir))
		if err == nil && info.Mode()&os.ModeSymlink == 0 && !info.IsDir() {
			return true
		}
	}
	return false
}

func pruneTrackedFile(w io.Writer, root *os.Root, scopeRoot, skillRel, rel, prevHash string, force bool, st *syncStats) (bool, error) {
	if !isValidManifestRel(rel) {
		fmt.Fprintf(w, "WARNING: ignoring invalid manifest entry %q under %s\n", rel, filepath.Join(scopeRoot, skillRel))
		return false, nil
	}
	relOS := filepath.FromSlash(rel)
	if hasSymlinkParent(root, skillRel, relOS) {
		fmt.Fprintf(w, "WARNING: skipping removed file under symlinked directory %s\n", filepath.Join(scopeRoot, skillRel, relOS))
		st.Skipped++
		return true, nil
	}
	if hasNonDirParent(root, skillRel, relOS) {
		return false, nil
	}
	dst := filepath.Join(skillRel, relOS)
	info, err := root.Lstat(dst)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		fmt.Fprintf(w, "WARNING: skipping non-regular removed file %s\n", filepath.Join(scopeRoot, dst))
		st.Skipped++
		return true, nil
	}
	return removeTrackedFileIfUnmodified(w, root, scopeRoot, skillRel, relOS, dst, prevHash, force, st)
}

func removeTrackedFileIfUnmodified(w io.Writer, root *os.Root, scopeRoot, skillRel, relOS, dst, prevHash string, force bool, st *syncStats) (bool, error) {
	existing, err := root.ReadFile(dst)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !force && sha256Hex(existing) != prevHash {
		fmt.Fprintf(w, "WARNING: keeping locally modified removed file %s (re-run with --force to remove)\n",
			filepath.Join(scopeRoot, dst))
		st.Skipped++
		return true, nil
	}
	if err := root.Remove(dst); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	removeEmptyParents(root, skillRel, relOS)
	st.Removed++
	return false, nil
}

func removeEmptyParents(root *os.Root, skillRel, relOS string) {
	for dir := filepath.Dir(relOS); dir != "." && dir != string(filepath.Separator); dir = filepath.Dir(dir) {
		if err := root.Remove(filepath.Join(skillRel, dir)); err != nil {
			break
		}
	}
}

type instructionUpdate struct {
	name      string
	content   string
	unchanged bool
}

type instructionCandidate struct {
	name      string
	info      os.FileInfo
	isSymlink bool
}

func handleGuardrailInstructions(w io.Writer, cwd, binCmd, scope string, appendInstructions bool, plan []instructionUpdate) error {
	if appendInstructions && scope == "project" {
		updated, unchanged, err := applyInstructionUpdates(cwd, plan)
		if err != nil {
			return err
		}
		if len(updated) > 0 {
			fmt.Fprintf(w, "Updated guardrail block in: %s\n", strings.Join(updated, ", "))
		}
		if len(unchanged) > 0 {
			fmt.Fprintf(w, "Guardrail block already up to date in: %s\n", strings.Join(unchanged, ", "))
		}
		return nil
	}
	snippet := guardrailSnippet(scope)
	if scope == "user" {
		fmt.Fprintf(w, "\nOptional: paste this short guardrail pointer into your GEMINI.md, CLAUDE.md, or AGENTS.md:\n\n%s\n", snippet)
		return nil
	}
	fmt.Fprintf(w, "\nOptional: paste this short guardrail pointer into your GEMINI.md, CLAUDE.md, or AGENTS.md (or re-run '%s init --append-instructions'):\n\n%s\n",
		binCmd, snippet)
	return nil
}

func guardrailSnippet(scope string) string {
	skillPath := "`.agents/skills/` (or `.claude/skills/`)"
	if scope == "user" {
		skillPath = "`~/.agents/skills/` (or `~/.claude/skills/`)"
	}
	return strings.Join([]string{
		guardrailStartMark,
		fmt.Sprintf("For Cluster Toolkit blueprints, deployments, and GKE jobs, load the matching skill under %s before running commands or editing files.", skillPath),
		"Never run `terraform` directly, bypass `gcluster` validators, or edit shipped templates or generated deployment files (`.tf`, `.tfvars`, `.ghpc/`); use `gcluster explain` / `gcluster expand` / `gcluster create`, keep overrides in an untracked `deployment.yaml` (`ai_assisted: true`), and ask for explicit `yes` before `gcluster deploy`/`destroy`, `gcluster job submit`/`cancel`, or destructive actions.",
		guardrailEndMark,
	}, "\n")
}

func planInstructionUpdates(cwd, scope string, appendInstructions bool) ([]instructionUpdate, error) {
	if !appendInstructions || scope != "project" {
		return nil, nil
	}
	snippet := guardrailSnippet(scope)
	root, err := os.OpenRoot(cwd)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	names, err := collectInstructionTargets(root, cwd)
	if err != nil {
		return nil, err
	}
	if len(names) == 0 {
		return []instructionUpdate{{name: "AGENTS.md", content: snippet + "\n"}}, nil
	}

	updates := make([]instructionUpdate, 0, len(names))
	for _, name := range names {
		existing, err := root.ReadFile(name)
		if err != nil {
			return nil, err
		}
		next, err := upsertMarkerBlock(string(existing), snippet)
		if err != nil {
			return nil, fmt.Errorf("refusing to edit %s: %w", filepath.Join(cwd, name), err)
		}
		updates = append(updates, instructionUpdate{
			name:      name,
			content:   next,
			unchanged: next == string(existing),
		})
	}
	return updates, nil
}

func collectInstructionTargets(root *os.Root, cwd string) ([]string, error) {
	var canonical, symlinks []instructionCandidate
	for _, name := range instructionFileNames {
		cand, ok, err := inspectInstructionCandidate(root, cwd, name)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		if cand.isSymlink {
			symlinks = append(symlinks, cand)
		} else {
			canonical = append(canonical, cand)
		}
	}
	// Prefer canonical regular files over symlinks when os.SameFile matches.
	var names []string
	var seen []os.FileInfo
	for _, cand := range append(canonical, symlinks...) {
		if slices.ContainsFunc(seen, func(prev os.FileInfo) bool { return os.SameFile(prev, cand.info) }) {
			continue
		}
		seen = append(seen, cand.info)
		names = append(names, cand.name)
	}
	return names, nil
}

func inspectInstructionCandidate(root *os.Root, cwd, name string) (instructionCandidate, bool, error) {
	linfo, err := root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return instructionCandidate{}, false, nil
	}
	if err != nil {
		return instructionCandidate{}, false, err
	}
	isSymlink := linfo.Mode()&os.ModeSymlink != 0
	info, err := root.Stat(name)
	if err != nil {
		if isSymlink {
			return instructionCandidate{}, false, fmt.Errorf("refusing to edit %s: resolves outside project directory or is a dangling symlink (%w)", filepath.Join(cwd, name), err)
		}
		return instructionCandidate{}, false, err
	}
	if isSymlink {
		target, rerr := root.Readlink(name)
		if rerr != nil {
			return instructionCandidate{}, false, rerr
		}
		if !isAllowedInstructionSymlink(name, target) {
			return instructionCandidate{}, false, fmt.Errorf("refusing to edit %s: symlink target %q is not a sibling instruction file (%s)",
				filepath.Join(cwd, name), target, strings.Join(instructionFileNames, ", "))
		}
	}
	if !info.Mode().IsRegular() {
		return instructionCandidate{}, false, fmt.Errorf("refusing to edit non-regular file %s", filepath.Join(cwd, name))
	}
	return instructionCandidate{name: name, info: info, isSymlink: isSymlink}, true, nil
}

func isAllowedInstructionSymlink(name, target string) bool {
	if filepath.IsAbs(target) {
		return false
	}
	slashTarget := filepath.ToSlash(target)
	for _, other := range instructionFileNames {
		if other != name && (slashTarget == other || slashTarget == "./"+other) {
			return true
		}
	}
	return false
}

func applyInstructionUpdates(cwd string, updates []instructionUpdate) ([]string, []string, error) {
	root, err := os.OpenRoot(cwd)
	if err != nil {
		return nil, nil, err
	}
	defer root.Close()

	var updated, unchanged []string
	for _, u := range updates {
		if u.unchanged {
			unchanged = append(unchanged, u.name)
			continue
		}
		if err := root.WriteFile(u.name, []byte(u.content), 0o644); err != nil {
			return nil, nil, err
		}
		updated = append(updated, u.name)
	}
	return updated, unchanged, nil
}

type byteSpan struct {
	start int
	end   int
}

func upsertMarkerBlock(existing, snippet string) (string, error) {
	eol := "\n"
	if strings.Contains(existing, "\r\n") {
		eol = "\r\n"
	}
	normSnippet := strings.ReplaceAll(strings.ReplaceAll(snippet, "\r\n", "\n"), "\n", eol)

	starts, ends, unclosedFence := findStandaloneMarkers(existing)
	if unclosedFence {
		return "", fmt.Errorf("found unclosed fenced code block; close the code fence and retry")
	}
	if len(starts) > 1 || len(ends) > 1 {
		return "", fmt.Errorf("found duplicate %s or %s markers; remove duplicate marker blocks and retry",
			guardrailStartMark, guardrailEndMark)
	}
	if len(starts) == 1 && len(ends) == 0 {
		return "", fmt.Errorf("found %s without matching %s; close or remove the unclosed marker block and retry",
			guardrailStartMark, guardrailEndMark)
	}
	if len(ends) == 1 && (len(starts) == 0 || ends[0].start < starts[0].start) {
		return "", fmt.Errorf("found %s without preceding %s; fix the marker block and retry",
			guardrailEndMark, guardrailStartMark)
	}
	if len(starts) == 1 {
		out := existing[:starts[0].start] + normSnippet + existing[ends[0].end:]
		if !strings.HasSuffix(out, "\n") {
			out += eol
		}
		return out, nil
	}
	trimmed := strings.TrimRight(existing, "\r\n")
	if trimmed == "" {
		return normSnippet + eol, nil
	}
	return trimmed + eol + eol + normSnippet + eol, nil
}

const utf8BOM = "\xef\xbb\xbf"

func trimMarkerLine(line string) string {
	spaces := 0
	for spaces < len(line) && spaces < 4 && line[spaces] == ' ' {
		spaces++
	}
	if spaces == 4 {
		return ""
	}
	rest := line[spaces:]
	if strings.HasPrefix(rest, "\t") {
		return ""
	}
	return strings.TrimRight(rest, " \t")
}

func findStandaloneMarkers(content string) (starts, ends []byteSpan, unclosedFence bool) {
	inFence := false
	var fenceChar byte
	fenceLen := 0

	for pos := 0; pos < len(content); {
		nl := strings.IndexByte(content[pos:], '\n')
		lineEnd := len(content)
		nextPos := len(content)
		if nl >= 0 {
			lineEnd = pos + nl
			nextPos = lineEnd + 1
		}
		rawLine := strings.TrimSuffix(content[pos:lineEnd], "\r")
		rawEnd := pos + len(rawLine)
		spanStart := pos
		checkLine := rawLine
		if pos == 0 && strings.HasPrefix(checkLine, utf8BOM) {
			checkLine = checkLine[len(utf8BOM):]
			spanStart = len(utf8BOM)
		}
		if nextIn, nextChar, nextLen, toggled := updateFenceState(checkLine, inFence, fenceChar, fenceLen); toggled {
			inFence, fenceChar, fenceLen = nextIn, nextChar, nextLen
			pos = nextPos
			continue
		}
		if !inFence {
			switch trimMarkerLine(checkLine) {
			case guardrailStartMark:
				starts = append(starts, byteSpan{start: spanStart, end: rawEnd})
			case guardrailEndMark:
				ends = append(ends, byteSpan{start: spanStart, end: rawEnd})
			}
		}
		pos = nextPos
	}
	return starts, ends, inFence
}

func updateFenceState(line string, inFence bool, fenceChar byte, fenceLen int) (bool, byte, int, bool) {
	ch, run, rest := leadingFenceRun(line)
	if run < 3 {
		return inFence, fenceChar, fenceLen, false
	}
	if !inFence {
		if ch == '`' && strings.ContainsRune(rest, '`') {
			return false, 0, 0, false
		}
		return true, ch, run, true
	}
	if ch == fenceChar && run >= fenceLen && strings.Trim(rest, " \t") == "" {
		return false, 0, 0, true
	}
	return inFence, fenceChar, fenceLen, false
}

func leadingFenceRun(line string) (byte, int, string) {
	spaces := 0
	for spaces < len(line) && spaces < 4 && line[spaces] == ' ' {
		spaces++
	}
	if spaces == 4 || spaces >= len(line) {
		return 0, 0, ""
	}
	rest := line[spaces:]
	ch := rest[0]
	if ch != '`' && ch != '~' {
		return 0, 0, ""
	}
	run := 0
	for run < len(rest) && rest[run] == ch {
		run++
	}
	return ch, run, rest[run:]
}

func warnIfEphemeralInstall(w io.Writer, binCmd string) {
	exeRaw := gclusterExecutable()
	exe := strings.ToLower(filepath.ToSlash(exeRaw))
	isEphemeral := slices.ContainsFunc(ephemeralInstallPathMarkers, func(marker string) bool {
		return strings.Contains(exe, marker)
	})
	if !isEphemeral && isSameBinaryOnPath(exeRaw) {
		return
	}
	if !isEphemeral {
		if dir := persistentBinaryDir(exeRaw, binCmd); dir != "" {
			// A persistent binary (e.g. an extracted release bundle, source
			// build, or symlinked ~/.local/bin entrypoint) run by full path:
			// putting its folder on PATH is enough.
			writef(w,
				"\nWARNING: '%s' isn't on PATH (or another gcluster comes first on PATH), so coding agents may not be able to run it across turns.\n"+
					"Add its folder to PATH (and to your shell profile to keep it):\n%s\n",
				binCmd, addToPathHint(dir))
			return
		}
	}
	installHint := "  uv tool install google-cloud-cluster-toolkit   # or: pipx install google-cloud-cluster-toolkit"
	writef(w,
		"\nWARNING: '%s' does not appear to be persistently installed on PATH (e.g. run via temporary uvx, pipx run, or an unactivated venv).\n"+
			"Install persistently so coding agents can run gcluster across turns:\n%s\n",
		binCmd, installHint)
}

// persistentBinaryDir returns the absolute folder to suggest adding to PATH for
// a persistent binary, or "" when the binary lives inside a Python virtual
// environment (pyvenv.cfg) whose bin/ folder shouldn't be added to PATH.
// When binCmd contains a path separator and resolves to the same file as exeRaw
// (for example ~/.local/bin/gcluster symlinked into a uv/pipx tool venv), the
// symlink's folder is preferred over the internal venv bin/.
func persistentBinaryDir(exeRaw, binCmd string) string {
	if exeRaw == "" {
		return ""
	}
	target := exeRaw
	if strings.ContainsAny(binCmd, `/\`) {
		if binInfo, err := os.Stat(binCmd); err == nil {
			if exeInfo, err := os.Stat(exeRaw); err == nil && os.SameFile(binInfo, exeInfo) {
				target = binCmd
			}
		}
	}
	dir := filepath.Dir(target)
	abs, err := filepath.Abs(dir)
	if err != nil {
		return ""
	}
	dir = abs
	if strings.ContainsAny(dir, "\r\n") || hasFile(filepath.Join(filepath.Dir(dir), "pyvenv.cfg")) {
		return ""
	}
	return dir
}

// addToPathHint returns a shell command that prepends dir to PATH for the
// current OS, escaping double-quote metacharacters so special characters in dir
// do not break or expand when copy-pasted.
func addToPathHint(dir string) string {
	if initGOOS == "windows" {
		escaped := strings.NewReplacer("`", "``", "\"", "`\"", "$", "`$").Replace(dir)
		return fmt.Sprintf("  $env:Path = \"%s;$env:Path\"   # PowerShell; or add the folder to your user Path environment variable", escaped)
	}
	escaped := strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "$", "\\$", "`", "\\`").Replace(dir)
	return fmt.Sprintf("  export PATH=\"%s:$PATH\"", escaped)
}

func isSameBinaryOnPath(exePath string) bool {
	found, err := initLookPath("gcluster")
	if err != nil {
		return false
	}
	if exePath == "" {
		return true
	}
	exeInfo, err1 := os.Stat(exePath)
	foundInfo, err2 := os.Stat(found)
	if err1 != nil || err2 != nil {
		return filepath.Clean(exePath) == filepath.Clean(found)
	}
	return os.SameFile(exeInfo, foundInfo)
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
	return err == nil && info.Mode().IsRegular()
}

func hasRegularFile(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular()
}
