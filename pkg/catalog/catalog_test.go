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

package catalog

import (
	"hpc-toolkit/pkg/sourcereader"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
)

var (
	cachedScanOnce       sync.Once
	cachedRoot           string
	cachedBlueprints     []BlueprintEntry
	cachedBlueprintsErr  error
	cachedModuleWiring   map[string]ModuleWiringEntry
	cachedModuleWiringEr error
)

func testRepoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("failed to resolve repo root: %v", err)
	}
	sourcereader.ModuleFS = os.DirFS(root).(sourcereader.BaseFS)
	return root
}

func cachedScan(t *testing.T) (string, []BlueprintEntry) {
	t.Helper()
	root := testRepoRoot(t)
	cachedScanOnce.Do(func() {
		cachedRoot = root
		descs := parseReadmeDescriptions(filepath.Join(root, "examples", "README.md"))
		cachedBlueprints, cachedBlueprintsErr = ScanBlueprints(root, descs)
	})
	if cachedBlueprintsErr != nil {
		t.Fatalf("ScanBlueprints failed: %v", cachedBlueprintsErr)
	}
	return cachedRoot, cachedBlueprints
}

func TestScanBlueprintsAndPairing(t *testing.T) {
	root, blueprints := cachedScan(t)
	if len(blueprints) < 40 {
		t.Fatalf("expected at least 40 blueprints across examples/ and community/examples/, got %d", len(blueprints))
	}

	byPath := indexBlueprintsByPath(t, blueprints)
	verifyCoreBlueprints(t, byPath)
	verifyCommunityAndSpecialBlueprints(t, byPath)
	verifyAllDeploymentFilesPaired(t, root, blueprints)
}

func indexBlueprintsByPath(t *testing.T, blueprints []BlueprintEntry) map[string]BlueprintEntry {
	t.Helper()
	byPath := make(map[string]BlueprintEntry, len(blueprints))
	for _, bp := range blueprints {
		byPath[bp.Path] = bp
		if strings.HasSuffix(bp.Path, "-deployment.yaml") {
			t.Errorf("companion deployment file %s must not be listed as a standalone blueprint", bp.Path)
		}
		if strings.Contains(bp.Path, "nccl-installer") || strings.Contains(bp.Path, "job.yaml.tftpl") {
			t.Errorf("non-blueprint manifest %s must be skipped", bp.Path)
		}
	}
	return byPath
}

func verifyCoreBlueprints(t *testing.T, byPath map[string]BlueprintEntry) {
	t.Helper()
	slurm, ok := byPath["examples/hpc-slurm.yaml"]
	if !ok {
		t.Fatalf("expected examples/hpc-slurm.yaml in catalog")
	}
	if slurm.Scheduler != "slurm" {
		t.Errorf("expected hpc-slurm scheduler=slurm, got %q", slurm.Scheduler)
	}
	if !slices.Contains(slurm.MachineTypes, "c2-standard-60") {
		t.Errorf("expected c2-standard-60 in hpc-slurm machine_types, got %v", slurm.MachineTypes)
	}

	gkeA4, ok := byPath["examples/gke-a4/gke-a4.yaml"]
	if !ok {
		t.Fatalf("expected examples/gke-a4/gke-a4.yaml in catalog")
	}
	if gkeA4.DeploymentPath != "examples/gke-a4/gke-a4-deployment.yaml" {
		t.Errorf("expected gke-a4 deployment_path=examples/gke-a4/gke-a4-deployment.yaml, got %q", gkeA4.DeploymentPath)
	}
	if gkeA4.Scheduler != "gke" {
		t.Errorf("expected gke-a4 scheduler=gke, got %q", gkeA4.Scheduler)
	}

	a3High, ok := byPath["examples/machine-learning/a3-highgpu-8g/a3high-slurm-blueprint.yaml"]
	if !ok || a3High.DeploymentPath != "examples/machine-learning/a3-highgpu-8g/a3high-slurm-deployment.yaml" {
		t.Errorf("expected a3high-slurm-blueprint paired with a3high-slurm-deployment.yaml, got %q", a3High.DeploymentPath)
	}
	if _, hasVar := a3High.Vars["a3_static_cluster_size"]; !hasVar {
		t.Errorf("expected a3_static_cluster_size from deployment file in a3high-slurm-blueprint vars")
	}
	verifyExpressionVarDefaults(t, byPath)
	verifyDeploymentPairings(t, byPath)
}

// verifyDeploymentPairings pins the expected deployment_path for every
// pairing shape present in the repository so the matcher cannot regress.
func verifyDeploymentPairings(t *testing.T, byPath map[string]BlueprintEntry) {
	t.Helper()
	for bp, want := range map[string]string{
		// exact: <stem>-deployment.yaml
		"examples/machine-learning/a3-ultragpu-8g/a3ultra-vm.yaml": "examples/machine-learning/a3-ultragpu-8g/a3ultra-vm-deployment.yaml",
		// prefix: -blueprint / -advanced / -infra / -experiment suffixes
		"examples/machine-learning/a3-ultragpu-8g/a3ultra-slurm-blueprint.yaml": "examples/machine-learning/a3-ultragpu-8g/a3ultra-slurm-deployment.yaml",
		"examples/machine-learning/a3-megagpu-8g/a3mega-slurm-blueprint.yaml":   "examples/machine-learning/a3-megagpu-8g/a3mega-slurm-deployment.yaml",
		"examples/gke-tpu-7x/gke-tpu-7x-advanced.yaml":                          "examples/gke-tpu-7x/gke-tpu-7x-deployment.yaml",
		"community/examples/alphaevolve/alpha-evolve-infra.yaml":                "community/examples/alphaevolve/alpha-evolve-deployment.yaml",
		"community/examples/alphaevolve/alpha-evolve-experiment.yaml":           "community/examples/alphaevolve/alpha-evolve-deployment.yaml",
		// two blueprints + two deployment files in one folder must not cross-pair
		"examples/machine-learning/a4x-highgpu-4g/a4x-vm.yaml":                  "examples/machine-learning/a4x-highgpu-4g/a4x-vm-deployment.yaml",
		"examples/machine-learning/a4x-highgpu-4g/a4xhigh-slurm-blueprint.yaml": "examples/machine-learning/a4x-highgpu-4g/a4xhigh-slurm-deployment.yaml",
		// root-level blueprints have no companion
		"examples/hpc-slurm.yaml": "",
	} {
		entry, ok := byPath[bp]
		if !ok {
			t.Errorf("expected %s in catalog", bp)
			continue
		}
		if entry.DeploymentPath != want {
			t.Errorf("%s: deployment_path = %q, want %q", bp, entry.DeploymentPath, want)
		}
	}
}

func TestIsExampleSubfolder(t *testing.T) {
	root := "/repo"
	for dir, want := range map[string]bool{
		"/repo/examples/gke-a4":                true,
		"/repo/community/examples/alphaevolve": true,
		"/repo/examples":                       false,
		"/repo/community/examples":             false,
		"/repo":                                false,
		"/repo/tools/catalog-gen":              false,
		"/repo/examples-archive/foo":           false,
		"/repo/community/examples-old/foo":     false,
		"/elsewhere/examples/foo":              false,
	} {
		if got := isExampleSubfolder(root, dir); got != want {
			t.Errorf("isExampleSubfolder(%q, %q) = %v, want %v", root, dir, got, want)
		}
	}
}

func TestMatchDeploymentFile(t *testing.T) {
	cases := []struct {
		name         string
		base, bpName string
		candidates   []string
		inSubfolder  bool
		want         string
	}{
		{"exact stem", "gke-a4.yaml", "gke-a4", []string{"gke-a4-deployment.yaml"}, true, "gke-a4-deployment.yaml"},
		{"exact blueprint_name", "cluster.yaml", "my-cluster", []string{"my-cluster-deployment.yaml"}, true, "my-cluster-deployment.yaml"},
		{"exact beats prefix", "a4x-vm.yaml", "", []string{"a4x-deployment.yaml", "a4x-vm-deployment.yaml"}, true, "a4x-vm-deployment.yaml"},
		{"prefix -blueprint", "a3ultra-slurm-blueprint.yaml", "", []string{"a3ultra-slurm-deployment.yaml", "a3ultra-vm-deployment.yaml"}, true, "a3ultra-slurm-deployment.yaml"},
		{"prefix -advanced", "gke-tpu-7x-advanced.yaml", "", []string{"gke-tpu-7x-deployment.yaml"}, true, "gke-tpu-7x-deployment.yaml"},
		{"prefix arbitrary suffix", "foo-anything-else.yaml", "", []string{"foo-deployment.yaml"}, true, "foo-deployment.yaml"},
		{"longest prefix wins", "a3-slurm-gcsfuse-blueprint.yaml", "", []string{"a3-deployment.yaml", "a3-slurm-deployment.yaml"}, true, "a3-slurm-deployment.yaml"},
		{"reverse prefix", "foo.yaml", "", []string{"foo-bar-deployment.yaml"}, true, "foo-bar-deployment.yaml"},
		{"no partial-word prefix", "gke-a4x.yaml", "", []string{"gke-a4-deployment.yaml"}, false, ""},
		{"single file fallback in subfolder", "cluster.yaml", "", []string{"infra-deployment.yaml"}, true, "infra-deployment.yaml"},
		{"bare deployment.yaml fallback", "cluster.yaml", "", []string{"deployment.yaml"}, true, "deployment.yaml"},
		{"no fallback at examples root", "cluster.yaml", "", []string{"infra-deployment.yaml"}, false, ""},
		{"ambiguous without prefix stays unpaired", "cluster.yaml", "", []string{"a-deployment.yaml", "b-deployment.yaml"}, true, ""},
		{"empty candidates", "cluster.yaml", "cluster", nil, true, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := matchDeploymentFile(tc.base, tc.bpName, tc.candidates, tc.inSubfolder); got != tc.want {
				t.Errorf("matchDeploymentFile(%q, %q, %v, %v) = %q, want %q", tc.base, tc.bpName, tc.candidates, tc.inSubfolder, got, tc.want)
			}
		})
	}
}

func verifyExpressionVarDefaults(t *testing.T, byPath map[string]BlueprintEntry) {
	t.Helper()
	gkeA4 := byPath["examples/gke-a4/gke-a4.yaml"]
	if got := gkeA4.Vars["kueue_configuration_path"]; got != `$(ghpc_stage("./kueue-configuration.yaml.tftpl"))` {
		t.Errorf("expected gke-a4 kueue_configuration_path expression preserved, got %v", got)
	}
	gkeA4x := byPath["examples/gke-a4x/gke-a4x.yaml"]
	if got, exists := gkeA4x.Vars["reservation_project_id"]; !exists || got != nil {
		t.Errorf("expected gke-a4x reservation_project_id=nil (overridden by companion deployment file), got %v (exists=%v)", got, exists)
	}
	tpuV6e := byPath["examples/gke-tpu-v6e/gke-tpu-v6e.yaml"]
	if got, exists := tpuV6e.Vars["authorized_cidr"]; !exists || got != nil {
		t.Errorf("expected gke-tpu-v6e authorized_cidr=nil for $(null), got %v (exists=%v)", got, exists)
	}
}

func verifyAllDeploymentFilesPaired(t *testing.T, root string, blueprints []BlueprintEntry) {
	t.Helper()
	paired := make(map[string]bool, len(blueprints))
	for _, bp := range blueprints {
		if bp.DeploymentPath != "" {
			paired[bp.DeploymentPath] = true
		}
	}
	roots := []string{"examples", filepath.Join("community", "examples")}
	tracked := gitTrackedFiles(root, roots...)
	for _, relRoot := range roots {
		_ = filepath.WalkDir(filepath.Join(root, relRoot), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !isDeploymentFileName(d.Name()) || !isTracked(root, path, tracked) {
				return err
			}
			rel, _ := filepath.Rel(root, path)
			relSlash := filepath.ToSlash(rel)
			if !paired[relSlash] {
				t.Errorf("deployment file %s is not paired with any blueprint in catalog", relSlash)
			}
			return nil
		})
	}
}

func verifyCommunityAndSpecialBlueprints(t *testing.T, byPath map[string]BlueprintEntry) {
	t.Helper()
	for path, wantSched := range map[string]string{
		"community/examples/hpc-slinky/hpc-slinky.yaml":       "slurm-on-gke (slinky)",
		"community/examples/slurm-gke/slurm-gke.yaml":         "slurm-on-gke (slinky)",
		"community/examples/flux-framework/flux-cluster.yaml": "flux",
		"community/examples/hpc-ocs.yaml":                     "ocs",
	} {
		if bp, ok := byPath[path]; !ok || bp.Scheduler != wantSched {
			t.Errorf("expected %s scheduler=%s, got %+v", path, wantSched, bp)
		}
	}
	batchBP, ok := byPath["community/examples/fsi-montecarlo-on-batch.yaml"]
	if !ok || batchBP.Scheduler != "batch" || !strings.Contains(batchBP.Description, "Value at Risk") {
		t.Errorf("expected fsi-montecarlo-on-batch scheduler=batch and Value at Risk description, got %+v", batchBP)
	}
	af3, ok := byPath["examples/science/af3-slurm/af3-slurm.yaml"]
	if !ok || !strings.Contains(af3.Description, "AlphaFold 3") {
		t.Errorf("expected af3-slurm description to preserve inline link text 'AlphaFold 3', got %q", af3.Description)
	}
	a3mImg, ok := byPath["examples/machine-learning/build-service-images/a3m/blueprint.yaml"]
	if !ok || strings.Contains(strings.ToLower(a3mImg.Description), "you may not use") {
		t.Errorf("expected license text to be stripped from description, got %q", a3mImg.Description)
	}
	verifyMultiBlueprintDescriptions(t, byPath)
}

func verifyMultiBlueprintDescriptions(t *testing.T, byPath map[string]BlueprintEntry) {
	t.Helper()
	a3uVM := byPath["examples/machine-learning/a3-ultragpu-8g/a3ultra-vm.yaml"]
	if !strings.Contains(a3uVM.Description, "standalone VM blueprint (a3ultra-vm.yaml)") {
		t.Errorf("expected standalone VM description for a3ultra-vm.yaml, got %q", a3uVM.Description)
	}
	a4hVM := byPath["examples/machine-learning/a4-highgpu-8g/a4high-vm.yaml"]
	if !strings.Contains(a4hVM.Description, "standalone VM blueprint (a4high-vm.yaml)") {
		t.Errorf("expected standalone VM description for a4high-vm.yaml, got %q", a4hVM.Description)
	}
	a4xVM := byPath["examples/machine-learning/a4x-highgpu-4g/a4x-vm.yaml"]
	if !strings.Contains(a4xVM.Description, "standalone group") {
		t.Errorf("expected standalone group description for a4x-vm.yaml, got %q", a4xVM.Description)
	}
	for bpPath := range byPath {
		if strings.HasPrefix(bpPath, "examples/gke-consumption-options/") {
			desc := byPath[bpPath].Description
			if !strings.Contains(desc, "DWS") && !strings.Contains(desc, "Dynamic Workload Scheduler") {
				t.Errorf("expected DWS description for %s, got %q", bpPath, desc)
			}
		}
	}
}

func clearGitEnv(t *testing.T) {
	t.Helper()
	for _, kv := range os.Environ() {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || !strings.HasPrefix(k, "GIT_") {
			continue
		}
		switch k {
		case "GIT_EXEC_PATH", "GIT_CONFIG_GLOBAL", "GIT_CONFIG_NOSYSTEM":
			continue
		}
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("failed to create dir for %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("failed to write %s: %v", path, err)
	}
}

func TestSkipAIAssistedAndYAMLQuoting(t *testing.T) {
	tmpRepo := t.TempDir()
	aiBP := filepath.Join(tmpRepo, "examples", "custom.yaml")
	aiContent := "blueprint_name: custom\nai_assisted: true\ndeployment_groups:\n- group: primary\n  modules:\n  - id: net\n    source: modules/network/vpc\n"
	writeTestFile(t, aiBP, aiContent)
	if _, ok := parseBlueprintEntry(tmpRepo, aiBP, nil, nil); ok {
		t.Errorf("expected blueprint with ai_assisted: true to be skipped by parseBlueprintEntry")
	}
	for _, s := range []string{"line1\nline2", "col1\tcol2", "cr\rreturn"} {
		if !needsQuotedYAMLString(s) {
			t.Errorf("expected needsQuotedYAMLString(%q) to be true", s)
		}
	}

	clearGitEnv(t)
	if err := exec.Command("git", "init", tmpRepo).Run(); err != nil {
		t.Skipf("git init unavailable: %v", err)
	}
	verifyTrackedVsUntrackedScan(t, tmpRepo)
}

func verifyTrackedVsUntrackedScan(t *testing.T, tmpRepo string) {
	t.Helper()
	examplesDir := filepath.Join(tmpRepo, "examples")
	slurmContent := "blueprint_name: hpc-slurm\nvars:\n  project_id:\ndeployment_groups:\n- group: primary\n  modules:\n  - id: net\n    source: modules/network/vpc\n"
	writeTestFile(t, filepath.Join(examplesDir, "hpc-slurm.yaml"), slurmContent)
	if out, err := exec.Command("git", "-C", tmpRepo, "add", "examples/hpc-slurm.yaml", "examples/custom.yaml").CombinedOutput(); err != nil {
		t.Fatalf("git add failed: %v\n%s", err, out)
	}

	writeTestFile(t, filepath.Join(examplesDir, "hpc-slurm-deployment.yaml"), "vars:\n  project_id: leaked-project\n")
	untrackedBPContent := "blueprint_name: untracked-blueprint\ndeployment_groups:\n- group: primary\n  modules:\n  - id: net\n    source: modules/network/vpc\n"
	writeTestFile(t, filepath.Join(examplesDir, "untracked-blueprint.yaml"), untrackedBPContent)

	blueprints, err := ScanBlueprints(tmpRepo, nil)
	if err != nil {
		t.Fatalf("ScanBlueprints failed with untracked file present: %v", err)
	}
	byPath := indexBlueprintsByPath(t, blueprints)
	slurm, ok := byPath["examples/hpc-slurm.yaml"]
	if !ok {
		t.Fatalf("expected tracked examples/hpc-slurm.yaml in catalog, got %v", blueprints)
	}
	if slurm.DeploymentPath != "" || slurm.Vars["project_id"] != nil {
		t.Errorf("untracked deployment file leaked into hpc-slurm catalog entry: deployment_path=%q project_id=%v", slurm.DeploymentPath, slurm.Vars["project_id"])
	}
	if _, leaked := byPath["examples/untracked-blueprint.yaml"]; leaked {
		t.Errorf("untracked blueprint examples/untracked-blueprint.yaml must be skipped by ScanBlueprints")
	}
	if _, aiLeaked := byPath["examples/custom.yaml"]; aiLeaked {
		t.Errorf("ai_assisted blueprint examples/custom.yaml must be skipped by ScanBlueprints")
	}
}

var cachedWiringOnce sync.Once

func TestScanModuleWiringAndEchoSuppression(t *testing.T) {
	root, blueprints := cachedScan(t)
	cachedWiringOnce.Do(func() {
		cachedModuleWiring, cachedModuleWiringEr = ScanModuleWiring(root, blueprints)
	})
	if cachedModuleWiringEr != nil {
		t.Fatalf("ScanModuleWiring failed: %v", cachedModuleWiringEr)
	}

	verifyLustreWiring(t, cachedModuleWiring)
	verifyEchoAndInjectedIDSuppression(t, cachedModuleWiring)
}

func verifyLustreWiring(t *testing.T, wiring map[string]ModuleWiringEntry) {
	t.Helper()
	lustre, ok := wiring["modules/file-system/managed-lustre"]
	if !ok {
		t.Fatalf("expected modules/file-system/managed-lustre in module_wiring")
	}
	for _, globalVar := range []string{"project_id", "deployment_name", "region", "zone", "labels"} {
		if slices.Contains(lustre.RequiredInputs, globalVar) {
			t.Errorf("auto-injected global %q must not appear in required_inputs", globalVar)
		}
	}
	if !slices.Contains(lustre.RecommendedUse, "modules/network/vpc") || !slices.Contains(lustre.RecommendedUse, "modules/network/private-service-access") {
		t.Errorf("expected vpc and private-service-access in managed-lustre recommended_use, got %v", lustre.RecommendedUse)
	}
	if slices.Contains(lustre.RecommendedUse, "modules/compute/vm-instance") {
		t.Errorf("generic 'name' output on vm-instance must not pollute managed-lustre recommended_use: %v", lustre.RecommendedUse)
	}
	if !slices.Contains(lustre.ConsumedBy, "modules/file-system/gke-persistent-volume") || !slices.Contains(lustre.ConsumedBy, "community/modules/scheduler/schedmd-slurm-gcp-v6-controller") {
		t.Errorf("expected gke-persistent-volume and schedmd-slurm-gcp-v6-controller in managed-lustre consumed_by, got %v", lustre.ConsumedBy)
	}
}

func verifyEchoAndInjectedIDSuppression(t *testing.T, wiring map[string]ModuleWiringEntry) {
	t.Helper()
	// 1. gke-node-pool echoes cluster_id and machine_type; it must not recommend itself or act as cluster_id provider for gke-persistent-volume.
	pvc := wiring["modules/file-system/gke-persistent-volume"]
	if slices.Contains(pvc.RecommendedUse, "modules/compute/gke-node-pool") {
		t.Errorf("echo output cluster_id on gke-node-pool must be suppressed from gke-persistent-volume recommended_use: %v", pvc.RecommendedUse)
	}
	// 2. spanner echoes instance_name; it must not recommend itself or chrome-remote-desktop.
	spanner := wiring["modules/database/spanner"]
	if slices.Contains(spanner.RecommendedUse, "modules/database/spanner") || slices.Contains(spanner.RecommendedUse, "community/modules/remote-desktop/chrome-remote-desktop") {
		t.Errorf("spanner must not recommend itself or chrome-remote-desktop via instance_name: %v", spanner.RecommendedUse)
	}
	// 3. Auto-injected module IDs (inject_module_id) must be excluded from required_inputs.
	np := wiring["modules/compute/gke-node-pool"]
	if slices.Contains(np.RequiredInputs, "internal_ghpc_module_id") {
		t.Errorf("internal_ghpc_module_id must be excluded from gke-node-pool required_inputs: %v", np.RequiredInputs)
	}
	gcloudMod := wiring["community/modules/gcloud/gcloud"]
	if slices.Contains(gcloudMod.RequiredInputs, "module_instance_id") {
		t.Errorf("module_instance_id must be excluded from gcloud required_inputs: %v", gcloudMod.RequiredInputs)
	}
	// 4. Root providers with multiple outputs (vpc, pubsub/topic, bigquery-dataset) must retain their outputs.
	bqTable := wiring["community/modules/database/bigquery-table"]
	if !slices.Contains(bqTable.RecommendedUse, "community/modules/database/bigquery-dataset") {
		t.Errorf("expected bigquery-dataset in bigquery-table recommended_use, got %v", bqTable.RecommendedUse)
	}
	packer := wiring["modules/packer/custom-image"]
	if !slices.Contains(packer.RecommendedUse, "modules/network/vpc") {
		t.Errorf("expected modules/network/vpc in custom-image recommended_use, got %v", packer.RecommendedUse)
	}
}

func TestMarshalCatalogDeterminismAndUpdateReadme(t *testing.T) {
	root, blueprints := cachedScan(t)
	cachedWiringOnce.Do(func() {
		cachedModuleWiring, cachedModuleWiringEr = ScanModuleWiring(root, blueprints)
	})
	if cachedModuleWiringEr != nil {
		t.Fatalf("ScanModuleWiring failed: %v", cachedModuleWiringEr)
	}
	cat := Catalog{Blueprints: blueprints, ModuleWiring: cachedModuleWiring}
	b1, err := MarshalCatalog(cat)
	if err != nil {
		t.Fatalf("MarshalCatalog 1 failed: %v", err)
	}
	b2, err := MarshalCatalog(cat)
	if err != nil {
		t.Fatalf("MarshalCatalog 2 failed: %v", err)
	}
	if string(b1) != string(b2) {
		t.Errorf("MarshalCatalog is not deterministic across runs")
	}

	tmpDir := t.TempDir()
	readmeTmp := filepath.Join(tmpDir, "README.md")
	initial := "# Heading\n\nIntro text.\n\n" + BeginCatalogMarker + "\nold content\n" + EndCatalogMarker + "\n\n### [hpc-slurm.yaml]\nAfter text.\n"
	if err := os.WriteFile(readmeTmp, []byte(initial), 0644); err != nil {
		t.Fatalf("failed to write temp README: %v", err)
	}
	if err := UpdateExamplesReadme(readmeTmp, cat.Blueprints[:2]); err != nil {
		t.Fatalf("UpdateExamplesReadme failed: %v", err)
	}
	updatedBytes, err := os.ReadFile(readmeTmp)
	if err != nil {
		t.Fatalf("failed to read updated README: %v", err)
	}
	updated := string(updatedBytes)
	if !strings.Contains(updated, "Intro text.") || !strings.Contains(updated, "### [hpc-slurm.yaml]\nAfter text.") {
		t.Errorf("surrounding prose in README was modified: %s", updated)
	}
	if !strings.Contains(updated, "| Blueprint | Scheduler | Machine Types | Description |") {
		t.Errorf("expected markdown table in updated README, got: %s", updated)
	}

	verifyRequiredServicesPopulated(t, cat)
	verifyCommunityReadmeUpdate(t, cat)
	verifyLLMsRenderOutputs(t, cat)
}

func verifyRequiredServicesPopulated(t *testing.T, cat Catalog) {
	t.Helper()
	var foundA3U, foundA4XImage bool
	for _, bp := range cat.Blueprints {
		if bp.Path == "examples/machine-learning/a3-ultragpu-8g/a3ultra-slurm-blueprint.yaml" {
			foundA3U = true
			if !slices.Contains(bp.RequiredServices, "lustre.googleapis.com") || !slices.Contains(bp.RequiredServices, "compute.googleapis.com") {
				t.Errorf("expected lustre and compute APIs in a3ultra-slurm-blueprint RequiredServices, got %v", bp.RequiredServices)
			}
		}
		if bp.Path == "examples/machine-learning/build-service-images/a4x/blueprint.yaml" {
			foundA4XImage = true
			if strings.Contains(bp.Description, "a3-megagpu-8g") {
				t.Errorf("a4x image blueprint description must not inherit unrelated grandparent intro about a3-megagpu-8g, got %q", bp.Description)
			}
		}
	}
	if !foundA3U {
		t.Errorf("expected a3ultra-slurm-blueprint.yaml in catalog")
	}
	if !foundA4XImage {
		t.Errorf("expected examples/machine-learning/build-service-images/a4x/blueprint.yaml in catalog")
	}
	lustreMod := cat.ModuleWiring["modules/file-system/managed-lustre"]
	if !slices.Contains(lustreMod.RequiredServices, "lustre.googleapis.com") {
		t.Errorf("expected lustre.googleapis.com in managed-lustre RequiredServices, got %v", lustreMod.RequiredServices)
	}
}

func verifyCommunityReadmeUpdate(t *testing.T, cat Catalog) {
	t.Helper()
	tmpDir := t.TempDir()
	commTmp := filepath.Join(tmpDir, "README.md")
	commInitial := "# Community\n\n" + BeginCommunityCatalogMarker + "\n" + EndCommunityCatalogMarker + "\n"
	if err := os.WriteFile(commTmp, []byte(commInitial), 0644); err != nil {
		t.Fatalf("failed to write temp community README: %v", err)
	}
	if err := UpdateCommunityExamplesReadme(commTmp, cat.Blueprints); err != nil {
		t.Fatalf("UpdateCommunityExamplesReadme failed: %v", err)
	}
	commBytes, err := os.ReadFile(commTmp)
	if err != nil {
		t.Fatalf("failed to read updated community README: %v", err)
	}
	commStr := string(commBytes)
	if !strings.Contains(commStr, "[community/examples/hpc-slurm-ha.yaml](./hpc-slurm-ha.yaml)") {
		t.Errorf("expected relative ./hpc-slurm-ha.yaml link in community README, got: %s", commStr)
	}
	if strings.Contains(commStr, "| [examples/hpc-slurm.yaml]") {
		t.Errorf("core examples/hpc-slurm.yaml must not appear in community/examples/README.md table")
	}
}

func verifyLLMsRenderOutputs(t *testing.T, cat Catalog) {
	t.Helper()
	llms1 := RenderLLMsTxt(cat)
	if llms1 != RenderLLMsTxt(cat) {
		t.Errorf("RenderLLMsTxt is not deterministic")
	}
	for _, want := range []string{
		"google-cloud-cluster-toolkit",
		"gcluster init",
		"./gcluster explain",
		`./gcluster explain "fine-tune llama 70B"`,
		"./gcluster expand <blueprint.yaml> -d <deployment.yaml> -o expanded.yaml",
		"ai_assisted: true",
		"docs/ai-agent-quickstart.md",
		"skills/cluster-job-submit/SKILL.md",
		"docs/cluster-director.md",
		"a3ultra-slurm-blueprint.yaml",
		"a4x_max_reservation_name",
		"gke-tpu-7x.yaml",
		"gke-tpu-v6e.yaml",
	} {
		if !strings.Contains(llms1, want) {
			t.Errorf("RenderLLMsTxt missing %q", want)
		}
	}
	if strings.Contains(llms1, "a4xm_reservation_name") {
		t.Errorf("RenderLLMsTxt must not contain non-existent variable name a4xm_reservation_name")
	}
	verifyPerPoolReservationVars(t, llms1)
	verifyLLMsMatrixRows(t, llms1, cat.Blueprints)
	verifyLLMsFullOutput(t, cat)
}

func verifyPerPoolReservationVars(t *testing.T, llms string) {
	t.Helper()
	found := false
	for line := range strings.SplitSeq(llms, "\n") {
		perPool := strings.Contains(line, "GKE per-pool reservation variables")
		found = found || perPool
		for _, v := range []string{"`trainer_reservation_affinity`", "`rollout_reservation_affinity`"} {
			if strings.Contains(line, "reservation variables") && strings.Contains(line, v) != perPool {
				t.Errorf("%s must be listed only as a GKE per-pool reservation variable, got line: %s", v, line)
			}
		}
	}
	if !found {
		t.Error("RenderLLMsTxt is missing the GKE per-pool reservation variables")
	}
}

func verifyLLMsMatrixRows(t *testing.T, llmsTxt string, blueprints []BlueprintEntry) {
	t.Helper()
	byPath := make(map[string]BlueprintEntry, len(blueprints))
	for _, bp := range blueprints {
		byPath[bp.Path] = bp
	}
	inTable := false
	rowCount := 0
	for _, line := range strings.Split(llmsTxt, "\n") {
		if strings.HasPrefix(line, "## AI Hypercomputer Hardware x Orchestrator") {
			inTable = true
			continue
		}
		if !inTable || !strings.HasPrefix(line, "| **") {
			continue
		}
		rowCount++
		verifySingleMatrixRow(t, line, byPath)
	}
	if rowCount != 22 {
		t.Errorf("verifyLLMsMatrixRows found %d rows, want 22", rowCount)
	}
}

func verifySingleMatrixRow(t *testing.T, line string, byPath map[string]BlueprintEntry) {
	t.Helper()
	cols := strings.Split(line, "|")
	if len(cols) < 7 {
		t.Fatalf("malformed matrix row: %s", line)
	}
	mt := strings.Trim(strings.TrimSpace(cols[2]), "`")
	bpPath := extractMarkdownLinkTarget(cols[4])
	deplPath := extractMarkdownLinkTarget(cols[5])
	bp, ok := byPath[bpPath]
	if !ok {
		t.Errorf("matrix row references unknown blueprint %q", bpPath)
		return
	}
	if deplPath != bp.DeploymentPath {
		t.Errorf("matrix row for %s deployment path = %q, want %q", bpPath, deplPath, bp.DeploymentPath)
	}
	if !slices.Contains(bp.MachineTypes, mt) {
		t.Errorf("matrix row for %s machine type %q not in %v", bpPath, mt, bp.MachineTypes)
	}
}

func extractMarkdownLinkTarget(cell string) string {
	s := strings.TrimSpace(cell)
	if start := strings.Index(s, "]("); start >= 0 {
		if end := strings.Index(s[start+2:], ")"); end >= 0 {
			return s[start+2 : start+2+end]
		}
	}
	return ""
}

func verifyLLMsFullOutput(t *testing.T, cat Catalog) {
	t.Helper()
	full1 := RenderLLMsFullTxt(cat)
	if full1 != RenderLLMsFullTxt(cat) {
		t.Errorf("RenderLLMsFullTxt is not deterministic")
	}
	for _, want := range []string{
		"uv tool install google-cloud-cluster-toolkit",
		"gcluster init --append-instructions",
		"ai_assisted: true",
		"### examples/machine-learning/a3-ultragpu-8g/a3ultra-slurm-blueprint.yaml",
		"gcloud services enable",
		"lustre.googleapis.com",
		"**unset (no default; `./gcluster explain` marks which are optional):**",
		"| `modules/file-system/managed-lustre` |",
	} {
		if !strings.Contains(full1, want) {
			t.Errorf("RenderLLMsFullTxt missing %q", want)
		}
	}
	if gotH3 := strings.Count(full1, "\n### "); gotH3 != len(cat.Blueprints) {
		t.Errorf("RenderLLMsFullTxt H3 section count = %d, want %d (len(cat.Blueprints))", gotH3, len(cat.Blueprints))
	}
	maxExpectedLines := 6*len(cat.Blueprints) + len(cat.ModuleWiring) + 60
	if lines := strings.Count(full1, "\n"); lines > maxExpectedLines {
		t.Errorf("RenderLLMsFullTxt line count = %d, exceeds per-entry compact budget %d", lines, maxExpectedLines)
	}
	for i, line := range strings.Split(full1, "\n") {
		if len(line) >= 2000 {
			t.Errorf("RenderLLMsFullTxt line %d has %d chars (>= 2000 agent read-tool truncation threshold)", i+1, len(line))
		}
	}
	if strings.Contains(full1, "<nil>") {
		t.Errorf("RenderLLMsFullTxt must format nil values as null, found <nil>")
	}
}

func TestModuleServicesForSourceRelativeLocalDir(t *testing.T) {
	tmp := t.TempDir()
	bpModDir := filepath.Join(tmp, "bp", "local-mod")
	if err := os.MkdirAll(bpModDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mtd := "spec:\n  requirements:\n    services:\n    - example.googleapis.com\n"
	if err := os.WriteFile(filepath.Join(bpModDir, "metadata.yaml"), []byte(mtd), 0o644); err != nil {
		t.Fatal(err)
	}
	cwdModDir := filepath.Join(tmp, "cwd-mod")
	if err := os.MkdirAll(cwdModDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cwdMtd := "spec:\n  requirements:\n    services:\n    - cwd.googleapis.com\n"
	if err := os.WriteFile(filepath.Join(cwdModDir, "metadata.yaml"), []byte(cwdMtd), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(tmp)
	if svcs := moduleServicesForSource("", "bp", "./local-mod"); !slices.Contains(svcs, "example.googleapis.com") {
		t.Errorf("expected example.googleapis.com from bpDir-relative module, got %v", svcs)
	}
	if svcs := moduleServicesForSource("", "bp", "./cwd-mod"); !slices.Contains(svcs, "cwd.googleapis.com") {
		t.Errorf("expected cwd.googleapis.com from cwd-relative module, got %v", svcs)
	}
}

func TestScanBlueprintsInUntrackedBundleInsideGitRepo(t *testing.T) {
	clearGitEnv(t)
	parentGitRepo := t.TempDir()
	if err := exec.Command("git", "init", parentGitRepo).Run(); err != nil {
		t.Skipf("git init unavailable: %v", err)
	}
	bundleDir := filepath.Join(parentGitRepo, "gcluster-bundle")
	examplesDir := filepath.Join(bundleDir, "examples")
	if err := os.MkdirAll(examplesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	bpYAML1 := "blueprint_name: bundle-test-1\ndeployment_groups:\n- group: primary\n  modules:\n  - id: network\n    source: modules/network/vpc\n"
	bpYAML2 := "blueprint_name: bundle-test-2\ndeployment_groups:\n- group: primary\n  modules:\n  - id: network\n    source: modules/network/vpc\n"
	bp1Path := filepath.Join(examplesDir, "bundle-test-1.yaml")
	bp2Path := filepath.Join(examplesDir, "bundle-test-2.yaml")
	if err := os.WriteFile(bp1Path, []byte(bpYAML1), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bp2Path, []byte(bpYAML2), 0o644); err != nil {
		t.Fatal(err)
	}
	entries, err := ScanBlueprints(bundleDir, nil)
	if err != nil {
		t.Fatalf("ScanBlueprints failed on untracked bundle inside git repo: %v", err)
	}
	if len(entries) != 2 {
		t.Errorf("ScanBlueprints in untracked bundle inside git repo returned %d entries, want 2: %v", len(entries), entries)
	}

	// Track only one file in the parent git repo and ensure both bundle blueprints are still discovered.
	if err := exec.Command("git", "-C", parentGitRepo, "add", bp1Path).Run(); err != nil {
		t.Fatalf("git add failed: %v", err)
	}
	entriesPartial, err := ScanBlueprints(bundleDir, nil)
	if err != nil {
		t.Fatalf("ScanBlueprints failed on partially tracked bundle inside git repo: %v", err)
	}
	if len(entriesPartial) != 2 {
		t.Errorf("ScanBlueprints in partially tracked bundle inside git repo returned %d entries, want 2: %v", len(entriesPartial), entriesPartial)
	}
}

func TestSameDirResolvesRelativeSymlinkCwd(t *testing.T) {
	realDir := t.TempDir()
	linkDir := filepath.Join(t.TempDir(), "symlink-repo")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	t.Chdir(linkDir)
	if !sameDir(".", realDir) {
		t.Errorf("sameDir(\".\", %q) = false from symlinked cwd %q, want true", realDir, linkDir)
	}
}

func TestInferAcceleratorsAndWorkloads(t *testing.T) {
	_, blueprints := cachedScan(t)
	byPath := indexBlueprintsByPath(t, blueprints)

	cases := []struct {
		path      string
		wantAccel []string
		wantWork  []string
	}{
		{
			path:      "examples/gke-a3-ultragpu/gke-a3-ultragpu.yaml",
			wantAccel: []string{"nvidia-h200"},
			wantWork:  []string{"ml-training", "ml-inference"},
		},
		{
			path:      "examples/gke-a4/gke-a4.yaml",
			wantAccel: []string{"nvidia-b200"},
			wantWork:  []string{"ml-training", "ml-inference"},
		},
		{
			path:      "examples/gke-a5x-bm/gke-a5x-bm.yaml",
			wantAccel: []string{"nvidia-vr200"},
			wantWork:  []string{"ml-training", "ml-inference"},
		},
		{
			path:      "examples/gke-tpu-v6e/gke-tpu-v6e.yaml",
			wantAccel: []string{"tpu-v6e"},
			wantWork:  []string{"ml-training", "ml-inference"},
		},
		{
			path:      "examples/gke-a3-highgpu-inference-gateway.yaml",
			wantAccel: []string{"nvidia-h100"},
			wantWork:  []string{"ml-inference"},
		},
		{
			path:      "examples/gke-g4/gke-g4.yaml",
			wantAccel: []string{"nvidia-rtx-pro-6000"},
			wantWork:  []string{"ml-training", "ml-inference"},
		},
		{
			path:      "community/examples/gke-inference-benchmarks/g4-diffusiongemma-26b-a4b/blueprint.yaml",
			wantAccel: []string{"nvidia-rtx-pro-6000"},
			wantWork:  []string{"ml-inference"},
		},
		{
			path:      "community/examples/alphaevolve/alpha-evolve-experiment.yaml",
			wantAccel: nil,
			wantWork:  nil,
		},
		{
			path:      "examples/hpc-slurm.yaml",
			wantAccel: nil,
			wantWork:  []string{"hpc"},
		},
		{
			path:      "examples/hcls-blueprint.yaml",
			wantAccel: []string{"nvidia-l4"},
			wantWork:  []string{"hpc"},
		},
		{
			path:      "examples/machine-learning/tpu-v5e-v5p-v6e/tpu-slurm-blueprint.yaml",
			wantAccel: []string{"tpu-v6e", "tpu-v5e", "tpu-v5p"},
			wantWork:  []string{"ml-training", "ml-inference"},
		},
	}
	for _, tc := range cases {
		bp, ok := byPath[tc.path]
		if !ok {
			t.Fatalf("missing blueprint %s", tc.path)
		}
		if !slices.Equal(bp.Accelerators, tc.wantAccel) {
			t.Errorf("%s: Accelerators = %v, want %v", tc.path, bp.Accelerators, tc.wantAccel)
		}
		if !slices.Equal(bp.Workloads, tc.wantWork) {
			t.Errorf("%s: Workloads = %v, want %v", tc.path, bp.Workloads, tc.wantWork)
		}
	}

	allowedWorkloads := map[string]bool{"ml-training": true, "ml-inference": true, "hpc": true}
	for _, bp := range blueprints {
		for _, w := range bp.Workloads {
			if !allowedWorkloads[w] {
				t.Errorf("%s has non-canonical workload %q", bp.Path, w)
			}
		}
	}
}

func TestInferSchedulerOpenClusterScheduler(t *testing.T) {
	cases := []struct {
		sources []string
		want    string
	}{
		{[]string{"modules/network/vpc", "community/modules/scheduler/ocs-qmaster", "community/modules/compute/ocs-execd"}, "ocs"},
		{[]string{"community/modules/compute/ocs-execd"}, "ocs"},
		// A path that merely contains the letters must not match.
		{[]string{"docs/tutorials/some-module", "modules/network/vpc"}, "none"},
	}
	for _, tc := range cases {
		modules := make([]ModuleSummary, len(tc.sources))
		for i, source := range tc.sources {
			modules[i] = ModuleSummary{Source: source}
		}
		if got := inferScheduler(modules); got != tc.want {
			t.Errorf("inferScheduler(%v) = %q, want %q", tc.sources, got, tc.want)
		}
	}
}

// TestLLMsTxtDocLinksResolveInsideReleaseBundle checks that llms.txt, which
// ships in the release bundle and the PyPI package without README.md, cmd/,
// modules/, docs/, or non-runtime skill files, links to repo-only files by
// absolute GitHub URL, that each link target exists in the repo, and that files
// shipped alongside llms.txt stay relative.
func TestLLMsTxtDocLinksResolveInsideReleaseBundle(t *testing.T) {
	root, blueprints := cachedScan(t)
	llms := RenderLLMsTxt(Catalog{Blueprints: blueprints})
	for _, err := range validateLLMsTxtLinks(root, llms) {
		t.Error(err)
	}

	for _, bad := range []string{
		"[Root README](README.md)",
		"[Skills Catalog](skills/README.md)",
		"[Skill Eval](skills/cluster-blueprint-assistant/EVAL.yaml)",
		"[Traversal](examples/../README.md)",
		"[Sibling File](AGENTS.md.bak)",
		"[Sibling Dir](examples-extra/foo.yaml)",
	} {
		errs := validateLLMsTxtLinks(root, bad)
		if !slices.ContainsFunc(errs, func(e string) bool { return strings.Contains(e, "doesn't ship it") }) {
			t.Errorf("validateLLMsTxtLinks(%q) = %v; want unbundled-file error", bad, errs)
		}
	}
	if errs := validateLLMsTxtLinks(root, "[Bundled via URL]("+githubBlobMainURL+"AGENTS.md)"); len(errs) == 0 {
		t.Errorf("validateLLMsTxtLinks unexpectedly allowed bundled file via absolute URL")
	}
}

func isBundledLLMsTarget(root, rel string) bool {
	rel = path.Clean(rel)
	if rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
		return false
	}
	switch rel {
	case "AGENTS.md", "llms.txt", "llms-full.txt":
		return true
	}
	if strings.HasPrefix(rel, "examples/") || strings.HasPrefix(rel, "community/examples/") {
		return true
	}
	if rest, ok := strings.CutPrefix(rel, "skills/"); ok {
		skill, sub, hasSub := strings.Cut(rest, "/")
		if !hasSub || skill == "" || sub == "" {
			return false // e.g. skills/README.md is omitted from PyPI wheels
		}
		base := filepath.Base(filepath.FromSlash(rel))
		if base == "EVAL.yaml" || strings.HasSuffix(base, "_test.py") {
			return false
		}
		_, err := os.Stat(filepath.Join(root, "skills", skill, "SKILL.md"))
		return err == nil
	}
	return false
}

func validateLLMsTxtLinks(root, llms string) []string {
	matches := regexp.MustCompile(`\]\(([^)\s]+)\)`).FindAllStringSubmatch(llms, -1)
	if len(matches) == 0 {
		return []string{"no markdown links found in llms.txt"}
	}
	var errs []string
	for _, m := range matches {
		target := m[1]
		targetPath, _, _ := strings.Cut(target, "#")
		if targetPath == "" {
			continue
		}
		if rel, ok := strings.CutPrefix(targetPath, githubBlobMainURL); ok {
			if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel))); err != nil {
				errs = append(errs, "llms.txt links to "+target+", but "+rel+" does not exist in the repo")
			}
			if isBundledLLMsTarget(root, rel) {
				errs = append(errs, "llms.txt links to bundled file "+rel+" by absolute URL; keep it relative")
			}
			continue
		}
		if strings.Contains(targetPath, "://") {
			continue
		}
		if !isBundledLLMsTarget(root, targetPath) {
			errs = append(errs, "llms.txt links to "+target+" relatively, but the release bundle or PyPI package doesn't ship it; use githubBlobMainURL")
		}
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(targetPath))); err != nil {
			errs = append(errs, "llms.txt links to "+target+", but "+targetPath+" does not exist in the repo")
		}
	}
	return errs
}
