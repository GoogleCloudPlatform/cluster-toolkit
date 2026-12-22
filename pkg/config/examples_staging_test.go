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

package config

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The files are read as text, not parsed, so commented-out calls (which users
// uncomment) are checked too.
var (
	// ghpcStageCall matches ghpc_stage("<path>") with a literal path, allowing
	// spaces and newlines (YAML folds lines) and the \" quotes of a YAML
	// double-quoted string. Paths with escape sequences don't match.
	ghpcStageCall = regexp.MustCompile(`\bghpc_stage\s*\(\s*\\?"([^"\\]*)\\?"\s*\)`)
	// ghpcStageAny matches the start of any ghpc_stage call.
	ghpcStageAny = regexp.MustCompile(`\bghpc_stage\s*\(`)
)

// stagedCall is a ghpc_stage call found in a blueprint.
type stagedCall struct {
	line int    // 1-based line where the call starts
	path string // the literal path, if checked
	ok   bool   // false if the path isn't a plain literal: not a quoted string, or it has ${...} or %{...}
}

// stagedCalls returns the ghpc_stage calls in the text of a blueprint.
func stagedCalls(text string) []stagedCall {
	literal := map[int]string{}
	for _, m := range ghpcStageCall.FindAllStringSubmatchIndex(text, -1) {
		literal[m[0]] = text[m[2]:m[3]]
	}
	var calls []stagedCall
	for _, m := range ghpcStageAny.FindAllStringIndex(text, -1) {
		c := stagedCall{line: strings.Count(text[:m[0]], "\n") + 1}
		if path, found := literal[m[0]]; found && !strings.Contains(path, "${") && !strings.Contains(path, "%{") {
			c.path, c.ok = path, true
		}
		calls = append(calls, c)
	}
	return calls
}

// exampleDirs are the folders shipped in the release bundles and the PyPI
// wheels. Nothing else from the repo is next to the examples there.
var exampleDirs = []string{"examples", filepath.Join("community", "examples")}

// stagedPathProblem returns why ghpc_stage(src) in the example file at rel
// (relative to the repo root) would fail outside a repo checkout, or "". It
// doesn't check that the file exists: some are generated before use (e.g.
// gcluster-build-info by examples/machine-learning/build-service-images/build.sh).
func stagedPathProblem(rel, src string) string {
	if src == "" {
		return "empty path (stages the whole folder of the blueprint)"
	}
	// A rooted path like /etc/x isn't absolute on Windows (no drive letter),
	// but it never points into the example folders either.
	if filepath.IsAbs(src) || path.IsAbs(filepath.ToSlash(src)) {
		return "absolute path"
	}
	target := filepath.Join(filepath.Dir(rel), src)
	inside := false
	for _, dir := range exampleDirs {
		if r, err := filepath.Rel(dir, target); err == nil && filepath.IsLocal(r) {
			inside = true
		}
	}
	if !inside {
		return "outside examples/ and community/examples/, which are the only folders shipped with gcluster; " +
			"for a module's files, use its copy in the deployment folder (../_modules/embedded/<module source>/...)"
	}
	return ""
}

// TestExamplesStageOnlyShippedFiles checks that every example stages files
// from the example folders only. Release bundles and the PyPI wheels ship
// examples/ and community/examples/ without modules/ or community/modules/, so
// a path like ../modules/... works in a repo checkout but fails for users.
// Use a module's copy in the deployment folder instead
// (../_modules/embedded/<module source>/...).
func TestExamplesStageOnlyShippedFiles(t *testing.T) {
	repoRoot := filepath.Join("..", "..")
	checked := 0
	for _, dir := range exampleDirs {
		err := filepath.WalkDir(filepath.Join(repoRoot, dir), func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !(strings.HasSuffix(p, ".yaml") || strings.HasSuffix(p, ".yml")) {
				return err
			}
			rel, err := filepath.Rel(repoRoot, p)
			if err != nil {
				return err
			}
			n, err := checkStagedPaths(t, p, rel)
			checked += n
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if checked == 0 {
		t.Fatal("found no ghpc_stage calls in the examples; is the repo root right?")
	}
}

// checkStagedPaths reports every ghpc_stage call in the file at p (rel is its
// path relative to the repo root) that stages a path outside the example
// folders, and returns how many calls it checked.
func checkStagedPaths(t *testing.T, p, rel string) (int, error) {
	t.Helper()
	f, err := os.Open(p)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	checked, issues, err := stagedPathIssues(f, rel)
	for _, issue := range issues {
		t.Error(issue)
	}
	return checked, err
}

// stagedPathIssues reads a blueprint or deployment file (rel is its path
// relative to the repo root) and returns how many ghpc_stage calls it checked
// and a message for each call that is a problem.
func stagedPathIssues(r io.Reader, rel string) (int, []string, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return 0, nil, err
	}
	checked := 0
	var issues []string
	for _, c := range stagedCalls(string(data)) {
		if !c.ok {
			issues = append(issues, fmt.Sprintf("%s:%d: ghpc_stage call without a plain quoted path; "+
				"use ghpc_stage(\"<path>\") with a literal path, or update this test", filepath.ToSlash(rel), c.line))
			continue
		}
		checked++
		if why := stagedPathProblem(rel, c.path); why != "" {
			issues = append(issues, fmt.Sprintf("%s:%d: ghpc_stage(%q): %s", filepath.ToSlash(rel), c.line, c.path, why))
		}
	}
	return checked, issues, nil
}

func TestStagedPathIssues(t *testing.T) {
	blueprint := strings.Join([]string{
		`vars:`,
		`  ok: $(ghpc_stage("./files/x.sh"))`,
		`  bad: $(ghpc_stage("../modules/m/etc"))`,
		`  dynamic: $(ghpc_stage(vars.p))`,
		`  #commented: $(ghpc_stage("../../outside"))`,
	}, "\n")
	checked, issues, err := stagedPathIssues(strings.NewReader(blueprint), filepath.FromSlash("community/examples/bp.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if checked != 3 {
		t.Errorf("checked = %d, want 3", checked)
	}
	want := []string{
		`community/examples/bp.yaml:3: ghpc_stage("../modules/m/etc"): outside`,
		`community/examples/bp.yaml:4: ghpc_stage call without a plain quoted path`,
		`community/examples/bp.yaml:5: ghpc_stage("../../outside"): outside`,
	}
	if len(issues) != len(want) {
		t.Fatalf("issues = %q, want %d issues", issues, len(want))
	}
	for i, w := range want {
		if !strings.HasPrefix(issues[i], w) {
			t.Errorf("issue %d = %q, want prefix %q", i, issues[i], w)
		}
	}
}

func TestStagedPathProblem(t *testing.T) {
	for _, tc := range []struct {
		rel, src string
		ok       bool
	}{
		{"examples/a/bp.yaml", "./x.tftpl", true},
		{"examples/a/bp.yaml", "../shared.tftpl", true},       // other example folders are shipped too
		{"community/examples/b/bp.yaml", "y.sh", true},        // no ./ prefix
		{"examples/a/b/bp.yaml", "../../c/z.yaml", true},      // still under examples/
		{"community/examples/bp.yaml", "../modules/m", false}, // community/modules isn't shipped
		{"community/examples/b/bp.yaml", "../../modules/m", false},
		{"examples/bp.yaml", "../modules/x", false},                  // nor is modules/
		{"examples/bp.yaml", "../community/x", false},                // nor the rest of community/
		{"examples/a/bp.yaml", "/etc/passwd", false},                 // absolute
		{"examples/a/bp.yaml", "", false},                            // empty: stages the blueprint's whole folder
		{"examples/a/b/bp.yaml", "../../../examples-other/x", false}, // a folder whose name only starts with examples
	} {
		got := stagedPathProblem(filepath.FromSlash(tc.rel), tc.src)
		if (got == "") != tc.ok {
			t.Errorf("stagedPathProblem(%q, %q) = %q, want ok=%v", tc.rel, tc.src, got, tc.ok)
		}
	}
}

func TestStagedCalls(t *testing.T) {
	for _, tc := range []struct {
		text      string
		paths     []string
		unchecked int
	}{
		{`a: $(ghpc_stage("./x.sh"))`, []string{"./x.sh"}, 0},
		{`a: $(ghpc_stage ( "./x.sh" ))`, []string{"./x.sh"}, 0},                  // spaces around the call
		{"a: $(ghpc_stage\n    (\"../modules/m\"))", []string{"../modules/m"}, 0}, // folded over two lines
		{`a: "$(ghpc_stage(\"./x.sh\"))"`, []string{"./x.sh"}, 0},                 // YAML double-quoted string
		{`#a: $(ghpc_stage("../modules/m"))`, []string{"../modules/m"}, 0},        // commented out: still checked
		{`a: $(ghpc_stage(vars.p))`, nil, 1},                                      // not a quoted string
		{`a: $(ghpc_stage("${vars.dir}/x"))`, nil, 1},                             // interpolation
		{`a: $(ghpc_stage("%{if true}x%{endif}"))`, nil, 1},                       // directive
		{`a: $(ghpc_stage("\u002e\u002e/modules/x"))`, nil, 1},                    // escape sequence
		{`a: $(ghpc_stage(""))`, []string{""}, 0},                                 // empty path is checked, not dropped
		{`b: [$(ghpc_stage("a")), $(ghpc_stage("b"))]`, []string{"a", "b"}, 0},
		{`# uses my_ghpc_stage(x) and mentions ghpc_stage`, nil, 0},
	} {
		var paths []string
		unchecked := 0
		for _, c := range stagedCalls(tc.text) {
			if c.ok {
				paths = append(paths, c.path)
			} else {
				unchecked++
			}
		}
		if !slices.Equal(paths, tc.paths) || unchecked != tc.unchecked {
			t.Errorf("stagedCalls(%q): paths %q, %d unchecked; want %q, %d", tc.text, paths, unchecked, tc.paths, tc.unchecked)
		}
	}
}
