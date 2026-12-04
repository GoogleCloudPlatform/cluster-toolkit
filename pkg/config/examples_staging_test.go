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
	"bufio"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// ghpcStageCall matches ghpc_stage("<path>") in a blueprint or deployment file.
// The files are read as text, not parsed, so commented-out calls (which users
// uncomment) are checked too.
var ghpcStageCall = regexp.MustCompile(`ghpc_stage\(\s*"([^"]*)"\s*\)`)

// exampleDirs are the folders shipped in the release bundles and the PyPI
// wheels. Nothing else from the repo is next to the examples there.
var exampleDirs = []string{"examples", filepath.Join("community", "examples")}

// stagedPathProblem returns why ghpc_stage(src) in the example file at rel
// (relative to the repo root) would fail outside a repo checkout, or "". It
// doesn't check that the file exists: some are generated before use (e.g.
// gcluster-build-info by examples/machine-learning/build-service-images/build.sh).
func stagedPathProblem(rel, src string) string {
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
		return "outside examples/ and community/examples/, which are the only folders shipped with gcluster"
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
	checked := 0
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for line := 1; sc.Scan(); line++ {
		text := sc.Text()
		matches := ghpcStageCall.FindAllStringSubmatch(text, -1)
		if n := strings.Count(text, "ghpc_stage("); n != len(matches) {
			t.Errorf("%s:%d: %d ghpc_stage calls but %d with a literal path; this test only checks "+
				"ghpc_stage(\"<path>\") calls, so update it", filepath.ToSlash(rel), line, n, len(matches))
		}
		for _, m := range matches {
			checked++
			if why := stagedPathProblem(rel, m[1]); why != "" {
				t.Errorf("%s:%d: ghpc_stage(%q): %s", filepath.ToSlash(rel), line, m[1], why)
			}
		}
	}
	return checked, sc.Err()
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
		{"examples/bp.yaml", "../modules/x", false},   // nor is modules/
		{"examples/bp.yaml", "../community/x", false}, // nor the rest of community/
		{"examples/a/bp.yaml", "/etc/passwd", false},  // absolute
	} {
		got := stagedPathProblem(filepath.FromSlash(tc.rel), tc.src)
		if (got == "") != tc.ok {
			t.Errorf("stagedPathProblem(%q, %q) = %q, want ok=%v", tc.rel, tc.src, got, tc.ok)
		}
	}
}
