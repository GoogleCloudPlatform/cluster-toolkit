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
	"hpc-toolkit/pkg/sourcereader"
	"hpc-toolkit/pkg/telemetry"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	. "gopkg.in/check.v1"
	"gopkg.in/yaml.v3"
)

func setupExplainTestFS(c *C) (string, func()) {
	wd, err := os.Getwd()
	c.Assert(err, IsNil)

	_, thisFile, _, ok := runtime.Caller(0)
	c.Assert(ok, Equals, true)
	repoRoot := filepath.Clean(filepath.Join(filepath.Dir(thisFile), ".."))

	oldFS := sourcereader.ModuleFS
	sourcereader.ModuleFS = os.DirFS(repoRoot).(sourcereader.BaseFS)
	c.Assert(os.Chdir(repoRoot), IsNil)

	cleanup := func() {
		sourcereader.ModuleFS = oldFS
		explainFlags.format = "text"
		explainFlags.deploymentFile = ""
		_ = os.Chdir(wd)
	}
	return repoRoot, cleanup
}

func runExplainForTest(args ...string) (string, error) {
	var buf bytes.Buffer
	explainCmd.SetOut(&buf)
	explainCmd.SetErr(&buf)
	defer func() {
		explainCmd.SetOut(nil)
		explainCmd.SetErr(nil)
	}()
	err := runExplainCmd(explainCmd, args)
	return buf.String(), err
}

func (s *MySuite) TestExplainZeroArgsListsBlueprintsAndModules(c *C) {
	_, cleanup := setupExplainTestFS(c)
	defer cleanup()

	out, err := runExplainForTest()
	c.Assert(err, IsNil)
	c.Check(strings.Contains(out, "Available Blueprints"), Equals, true)
	c.Check(strings.Contains(out, "examples/hpc-slurm.yaml"), Equals, true)
	c.Check(strings.Contains(out, "examples/machine-learning/a3-ultragpu-8g/a3ultra-slurm-blueprint.yaml"), Equals, true)
	c.Check(strings.Contains(out, "Available Embedded Modules:"), Equals, true)
	c.Check(strings.Contains(out, "modules/file-system/managed-lustre"), Equals, true)
	c.Check(strings.Contains(out, "modules/network/vpc"), Equals, true)
	// Internal modules must never be exposed
	c.Check(strings.Contains(out, "community/modules/internal"), Equals, false)
	c.Check(strings.Contains(out, "modules/slurm_files"), Equals, false)
}

func (s *MySuite) TestExplainBlueprintAndDeploymentPairing(c *C) {
	_, cleanup := setupExplainTestFS(c)
	defer cleanup()

	out, err := runExplainForTest("examples/machine-learning/a3-ultragpu-8g/a3ultra-slurm-blueprint.yaml")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(out, "Blueprint: examples/machine-learning/a3-ultragpu-8g/a3ultra-slurm-blueprint.yaml"), Equals, true)
	c.Check(strings.Contains(out, "Companion Deployment File: examples/machine-learning/a3-ultragpu-8g/a3ultra-slurm-deployment.yaml"), Equals, true)
	c.Check(strings.Contains(out, "gcloud services enable"), Equals, true)
	c.Check(strings.Contains(out, "lustre.googleapis.com"), Equals, true)
	c.Check(strings.Contains(out, "a3u_cluster_size"), Equals, true)
	c.Check(strings.Contains(out, "Stage 1 [cluster-env]:"), Equals, true)
	c.Check(strings.Contains(out, "Stage 2 [cluster]:"), Equals, true)
	c.Check(strings.Contains(out, execPath()+" deploy -d examples/machine-learning/a3-ultragpu-8g/a3ultra-slurm-deployment.yaml examples/machine-learning/a3-ultragpu-8g/a3ultra-slurm-blueprint.yaml"), Equals, true)

	// Passing the companion *-deployment.yaml directly should resolve to its sibling blueprint
	outDepl, err := runExplainForTest("examples/machine-learning/a3-ultragpu-8g/a3ultra-slurm-deployment.yaml")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outDepl, "Blueprint: examples/machine-learning/a3-ultragpu-8g/a3ultra-slurm-blueprint.yaml"), Equals, true)
}

func (s *MySuite) TestExplainModuleAndPathNormalization(c *C) {
	_, cleanup := setupExplainTestFS(c)
	defer cleanup()

	// 1. Canonical embedded module path
	out, err := runExplainForTest("modules/file-system/managed-lustre")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(out, "Module: modules/file-system/managed-lustre (terraform)"), Equals, true)
	c.Check(strings.Contains(out, "lustre.googleapis.com"), Equals, true)
	c.Check(strings.Contains(out, "use: [vpc, private_service_access]"), Equals, true)
	c.Check(strings.Contains(out, "size_gib: 36000"), Equals, true)
	c.Check(strings.Contains(out, "Inputs Filled Automatically"), Equals, true)

	// 2. Leading './' and trailing '/' from tab completion must not fail
	outNorm, err := runExplainForTest("./modules/file-system/managed-lustre/")
	c.Assert(err, IsNil)
	c.Check(outNorm, Equals, out)

	// 3. Short module name resolution
	outShort, err := runExplainForTest("managed-lustre")
	c.Assert(err, IsNil)
	c.Check(outShort, Equals, out)

	// 4. Packer module resolution
	outPacker, err := runExplainForTest("modules/packer/custom-image")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outPacker, "Module: modules/packer/custom-image (packer)"), Equals, true)
}

func (s *MySuite) TestExplainSpecMatchingExactAndClosest(c *C) {
	_, cleanup := setupExplainTestFS(c)
	defer cleanup()

	// 1. Exact blueprint match: slurm + a3u + lustre
	outExact, err := runExplainForTest("slurm", "a3u", "lustre")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outExact, "Exact Blueprint Match (3/3 specs matched: slurm, a3-ultragpu-8g, managed-lustre):"), Equals, true)
	c.Check(strings.Contains(outExact, "Blueprint: examples/machine-learning/a3-ultragpu-8g/a3ultra-slurm-blueprint.yaml"), Equals, true)

	// 2. Closest blueprint match with missing module snippet: gke + a3-megagpu + lustre
	outClosest, err := runExplainForTest("gke", "a3-megagpu", "lustre")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outClosest, "Closest Blueprint Match (2/3 specs matched: gke, a3-megagpu-8g):"), Equals, true)
	c.Check(strings.Contains(outClosest, "Blueprint: examples/gke-a3-megagpu/gke-a3-megagpu.yaml"), Equals, true)
	c.Check(strings.Contains(outClosest, "Missing Spec: lustre (modules/file-system/managed-lustre)"), Equals, true)
	c.Check(strings.Contains(outClosest, "To add missing spec (lustre -> modules/file-system/managed-lustre), insert into group [primary]:"), Equals, true)
	c.Check(strings.Contains(outClosest, "- id: private_service_access"), Equals, true)
	c.Check(strings.Contains(outClosest, "use: [network1]"), Equals, true)
	c.Check(strings.Contains(outClosest, "use: [network1, private_service_access]"), Equals, true)

	// 3. TPU 7x GKE match
	outTPU, err := runExplainForTest("gke", "tpu", "7x")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outTPU, "examples/gke-tpu-7x/gke-tpu-7x.yaml"), Equals, true)
}

func (s *MySuite) TestExplainJSONAndYAMLFormatsAndErrors(c *C) {
	_, cleanup := setupExplainTestFS(c)
	defer cleanup()

	// JSON format
	explainFlags.format = "json"
	outJSON, err := runExplainForTest("modules/file-system/filestore")
	c.Assert(err, IsNil)
	var modRes ExplainModuleResult
	c.Assert(json.Unmarshal([]byte(outJSON), &modRes), IsNil)
	c.Check(modRes.Module, Equals, "modules/file-system/filestore")
	c.Check(modRes.Kind, Equals, "terraform")

	// YAML format
	explainFlags.format = "yaml"
	outYAML, err := runExplainForTest("examples/hpc-slurm.yaml")
	c.Assert(err, IsNil)
	var bpRes ExplainBlueprintResult
	c.Assert(yaml.Unmarshal([]byte(outYAML), &bpRes), IsNil)
	c.Check(bpRes.Path, Equals, "examples/hpc-slurm.yaml")

	// Invalid format error
	explainFlags.format = "xml"
	_, err = runExplainForTest()
	c.Assert(err, NotNil)
	c.Check(strings.Contains(err.Error(), "invalid --format"), Equals, true)

	// Non-existent path error (must not trigger network download)
	explainFlags.format = "text"
	_, err = runExplainForTest("modules/file-system/nonexistent-module")
	c.Assert(err, NotNil)
	c.Check(strings.Contains(err.Error(), "not found"), Equals, true)

	// Unmatched spec error
	_, err = runExplainForTest("nonexistent_spec_xyz_999")
	c.Assert(err, NotNil)
	c.Check(strings.Contains(err.Error(), "no blueprint matched specs"), Equals, true)
}

func (s *MySuite) TestExplainSpecMatchingPrefersMachineTypeEvidence(c *C) {
	_, cleanup := setupExplainTestFS(c)
	defer cleanup()

	// B1: 'gke a4x' must match gke-a4x.yaml (a4x-highgpu-4g), not gke-a4x-max-bm.yaml
	outA4X, err := runExplainForTest("gke", "a4x")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outA4X, "Blueprint: examples/gke-a4x/gke-a4x.yaml"), Equals, true)
	c.Check(strings.Contains(outA4X, "other blueprint(s) also matched"), Equals, false)

	// 'gke a4x-max' must match gke-a4x-max-bm.yaml (a4x-maxgpu-4g-metal)
	outA4XMax, err := runExplainForTest("gke", "a4x-max")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outA4XMax, "Blueprint: examples/gke-a4x-max-bm/gke-a4x-max-bm.yaml"), Equals, true)

	// TPU 7x Slurm & TPU v4 GKE exact match
	outSlurmTPU7x, err := runExplainForTest("slurm", "tpu", "7x")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outSlurmTPU7x, "Exact Blueprint Match (3/3 specs matched: slurm, tpu, tpu7x-standard-4t):"), Equals, true)
	c.Check(strings.Contains(outSlurmTPU7x, "Blueprint: examples/machine-learning/tpu7x-standard-4t/tpu7x-slurm-blueprint.yaml"), Equals, true)

	outTPUv4, err := runExplainForTest("gke", "tpu", "v4")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outTPUv4, "Blueprint: examples/gke-tpu-v4/gke-tpu-v4.yaml"), Equals, true)

	// Prefix boundary check: 'c2' must match c2-standard-60, not c2d-standard-112
	c.Check(matchesHardwareMachineType("c2-standard-60", []string{"c2"}), Equals, true)
	c.Check(matchesHardwareMachineType("c2d-standard-112", []string{"c2"}), Equals, false)
	c.Check(matchesHardwareMachineType("n2d-standard-32", []string{"n2"}), Equals, false)
}

func (s *MySuite) TestExplainRejectsMissingDeploymentFileAndBadBlueprint(c *C) {
	_, cleanup := setupExplainTestFS(c)
	defer cleanup()

	// B2: Explicitly passed -d / --deployment-file that does not exist must fail fast
	explainFlags.deploymentFile = "nonexistent-deployment-file.yaml"
	_, err := runExplainForTest("examples/hpc-slurm.yaml")
	c.Assert(err, NotNil)
	c.Check(strings.Contains(err.Error(), "failed to load deployment file"), Equals, true)

	// N3: -d / --deployment-file outside blueprint mode must be rejected
	_, err = runExplainForTest("slurm", "a3u")
	c.Assert(err, NotNil)
	c.Check(strings.Contains(err.Error(), "--deployment-file is only valid"), Equals, true)
	_, err = runExplainForTest("modules/file-system/filestore")
	c.Assert(err, NotNil)
	c.Check(strings.Contains(err.Error(), "--deployment-file is only valid"), Equals, true)
	explainFlags.deploymentFile = ""

	// N1: Existing .yaml file with invalid blueprint syntax or no deployment_groups must report parse error
	tmpDir := c.MkDir()
	badBP := filepath.Join(tmpDir, "broken-blueprint.yaml")
	c.Assert(os.WriteFile(badBP, []byte("blueprint_name: broken\nvars:\n  project_id: test\n"), 0644), IsNil)
	_, err = runExplainForTest(badBP)
	c.Assert(err, NotNil)
	c.Check(strings.Contains(err.Error(), "not found"), Equals, false)
}

func (s *MySuite) TestExplainHardcodedModuleSourcesExist(c *C) {
	_, cleanup := setupExplainTestFS(c)
	defer cleanup()

	for _, def := range knownSpecAliasTable {
		if def.ModuleSource != "" {
			c.Check(detectEmbeddedModuleKind(sourcereader.ModuleFS, def.ModuleSource), Not(Equals), "",
				Commentf("knownSpecAliasTable[%s] -> %s", def.Canonical, def.ModuleSource))
		}
	}
	for _, src := range preferredProviderOrder {
		c.Check(detectEmbeddedModuleKind(sourcereader.ModuleFS, src), Not(Equals), "",
			Commentf("preferredProviderOrder -> %s", src))
	}

	// Verify synonym deduplication (N5) and reference blueprints (B2)
	specs := parseSpecTokens([]string{"slurm", "a3u", "a3ultra", "h200"})
	c.Check(len(specs), Equals, 2)

	// Open Cluster Scheduler is found under the names of the Sun Grid Engine family.
	for _, token := range []string{"ocs", "gridengine", "sge", "gridware"} {
		ocsSpecs := parseSpecTokens([]string{token})
		c.Assert(len(ocsSpecs), Equals, 1, Commentf("token %s", token))
		c.Check(ocsSpecs[0].Canonical, Equals, "ocs", Commentf("token %s", token))
		c.Check(ocsSpecs[0].Category, Equals, "scheduler", Commentf("token %s", token))
	}

	outGkeLustre, err := runExplainForTest("gke", "a3-megagpu", "lustre")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outGkeLustre, "examples/gke-managed-lustre.yaml"), Equals, true)

	// Directory with 1 blueprint resolves automatically; directory with >1 blueprint lists choices
	outDir, err := runExplainForTest("examples/gke-a3-ultragpu/")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outDir, "examples/gke-a3-ultragpu/gke-a3-ultragpu.yaml"), Equals, true)

	_, err = runExplainForTest("examples/machine-learning/a3-ultragpu-8g/")
	c.Assert(err, NotNil)
	c.Check(strings.Contains(err.Error(), "contains multiple blueprints"), Equals, true)
	c.Check(strings.Contains(err.Error(), "a3ultra-slurm-blueprint.yaml"), Equals, true)

	// Verify 'a4h' hardware token matches gke-a4.yaml and multi-stage targetGroup picks [setup] over [enable_apis]
	outGkeA4, err := runExplainForTest("gke", "a4h")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outGkeA4, "Exact Blueprint Match"), Equals, true)
	c.Check(strings.Contains(outGkeA4, "examples/gke-a4/gke-a4.yaml"), Equals, true)

	outHclsPstore, err := runExplainForTest("slurm", "c2", "parallelstore")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outHclsPstore, "insert into group [setup]:"), Equals, true)
	c.Check(strings.Contains(outHclsPstore, "use: [network, private_service_access]"), Equals, true)
}

func (s *MySuite) TestExplainVarsMirrorDeploymentMergeSemantics(c *C) {
	repoRoot, cleanup := setupExplainTestFS(c)
	defer cleanup()

	dir := c.MkDir()
	bp := filepath.Join(dir, "t-blueprint.yaml")
	c.Assert(os.WriteFile(bp, []byte(`blueprint_name: t
vars:
  project_id: p
  deployment_name: from-blueprint
  zone: us-central1-a
  optional_thing: $(null)
deployment_groups:
- group: primary
  modules:
  - id: network
    source: modules/network/vpc
`), 0644), IsNil)
	c.Assert(os.WriteFile(filepath.Join(dir, "t-deployment.yaml"), []byte(`vars:
  deployment_name:
  zone: us-east1-b
`), 0644), IsNil)

	explainFlags.format = "json"
	out, err := runExplainForTest(bp)
	c.Assert(err, IsNil)
	var res ExplainBlueprintResult
	c.Assert(json.Unmarshal([]byte(out), &res), IsNil)
	got := map[string]ExplainVariable{}
	for _, v := range res.Variables {
		got[v.Name] = v
	}
	// cmd/create.go:mergeDeploymentSettings: a deployment-file null overrides the
	// blueprint default, so `gcluster deploy -d` rejects it as unset.
	c.Check(got["deployment_name"].Required, Equals, true)
	c.Check(got["zone"].Default, Equals, `"us-east1-b"`)
	// $(null) is the intentional "optional, unset by default" marker; validateVars accepts it.
	c.Check(got["optional_thing"].Required, Equals, false)

	// B2: Packer module snippet includes 'kind: packer' and instructs adding a new group
	explainFlags.format = "text"
	outPackerSpec, err := runExplainForTest("a4x", "custom-image", "lustre")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outPackerSpec, "kind: packer"), Equals, true)
	c.Check(strings.Contains(outPackerSpec, "NEW deployment group"), Equals, true)

	// B3: Multi-VPC blueprint prefers cluster VPC ('network') over Packer image-builder VPC ('builder-net')
	outG4Lustre, err := runExplainForTest("slurm", "g4", "custom-image", "ml-training", "lustre")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outG4Lustre, "use: [network]"), Equals, true)
	c.Check(strings.Contains(outG4Lustre, "use: [network, private_service_access]"), Equals, true)
	c.Check(strings.Contains(outG4Lustre, "use: [builder-net"), Equals, false)

	// B4: Running from inside community/examples still resolves the top-level repo root
	c.Assert(os.Chdir(filepath.Join(repoRoot, "community", "examples")), IsNil)
	c.Check(findExplainRepoRoot(), Equals, repoRoot)
	c.Assert(os.Chdir(repoRoot), IsNil)

	// Generic outputs (capacity_gb, gcp_service_list) must not trigger false upstream use:
	outGkeStorage, err := runExplainForTest("modules/file-system/gke-storage")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outGkeStorage, "netapp_storage_pool"), Equals, false)
	c.Check(strings.Contains(outGkeStorage, "capacity_gb:"), Equals, true)

	outSvcEnable, err := runExplainForTest("community/modules/project/service-enablement")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outSvcEnable, "htcondor_install"), Equals, false)
	c.Check(strings.Contains(outSvcEnable, "gcp_service_list"), Equals, true)

	// Mode 1 advertised 'gcs-bucket' tag resolves to cloud-storage-bucket in spec mode
	outGkeGcsBucket, err := runExplainForTest("gke", "gcs-bucket")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outGkeGcsBucket, "cloud-storage-bucket"), Equals, true)

	// Multi-input provider selection prefers already-selected provider (spack_setup)
	outSpackExec, err := runExplainForTest("community/modules/scripts/spack-execute")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outSpackExec, "use: [spack_setup]"), Equals, true)

	// Invalid auto-discovered companion deployment file fails fast
	c.Assert(os.WriteFile(filepath.Join(dir, "t-deployment.yaml"), []byte("vars: [\ninvalid yaml"), 0644), IsNil)
	_, err = runExplainForTest(bp)
	c.Assert(err, NotNil)
	c.Check(strings.Contains(err.Error(), "failed to load deployment file"), Equals, true)

	// Blueprints with 0 required APIs must serialize "required_apis": [] (not null) in JSON output
	explainFlags.format = "json"
	outNoAPIs, err := runExplainForTest("community/examples/gcloud-example.yaml")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outNoAPIs, `"required_apis": []`), Equals, true)

	// Explain module includes lifecycle ignore guardrails in text output
	explainFlags.format = "text"
	outNodePool, err := runExplainForTest("modules/compute/gke-node-pool")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outNodePool, "Lifecycle Ignore Guardrails:"), Equals, true)
	c.Check(strings.Contains(outNodePool, "google_container_node_pool:"), Equals, true)
	c.Check(strings.Contains(outNodePool, "node_config[0].labels"), Equals, true)
	c.Check(strings.Contains(outNodePool, "Tip: Use 'reconfigure_ignores'"), Equals, true)
}

func (s *MySuite) TestExplainTelemetryTargetModes(c *C) {
	_, cleanup := setupExplainTestFS(c)
	defer cleanup()
	defer func() {
		telemetryCollector = nil
	}()

	cases := []struct {
		name       string
		args       []string
		wantTarget string
		expectErr  bool
	}{
		{
			name:       "zero args -> catalog",
			args:       []string{},
			wantTarget: "catalog",
		},
		{
			name:       "blueprint path -> blueprint",
			args:       []string{"examples/hpc-slurm.yaml"},
			wantTarget: "blueprint",
		},
		{
			name:       "deployment path -> deployment",
			args:       []string{"examples/machine-learning/a3-ultragpu-8g/a3ultra-slurm-deployment.yaml"},
			wantTarget: "deployment",
		},
		{
			name:       "module path -> module",
			args:       []string{"modules/file-system/managed-lustre"},
			wantTarget: "module",
		},
		{
			name:       "spec keywords -> specs",
			args:       []string{"slurm", "a3u", "lustre"},
			wantTarget: "specs",
		},
		{
			name:       "missing blueprint path still records blueprint target",
			args:       []string{"examples/does-not-exist.yaml"},
			wantTarget: "blueprint",
			expectErr:  true,
		},
		{
			name:       "missing deployment path still records deployment target",
			args:       []string{"examples/does-not-exist-deployment.yaml"},
			wantTarget: "deployment",
			expectErr:  true,
		},
		{
			name:       "missing module path still records module target",
			args:       []string{"modules/network/does-not-exist"},
			wantTarget: "module",
			expectErr:  true,
		},
	}

	for _, tc := range cases {
		telemetryCollector = telemetry.NewCollector(explainCmd, tc.args, telemetry.SOURCE)
		_, err := runExplainForTest(tc.args...)
		if tc.expectErr {
			c.Check(err, NotNil)
		} else {
			c.Check(err, IsNil)
		}

		gotTarget, _ := telemetryCollector.GetMetadata(telemetry.EXPLAIN_TARGET)
		c.Check(gotTarget, Equals, tc.wantTarget)
	}
}

func (s *MySuite) TestFindExplainRepoRootReleaseBundle(c *C) {
	origWD, err := os.Getwd()
	c.Assert(err, IsNil)
	defer func() { _ = os.Chdir(origWD) }()

	// Case 1: release bundle root with examples/ + community/examples/
	bundleRoot1 := c.MkDir()
	subDir1 := filepath.Join(bundleRoot1, "examples", "gke-a4")
	c.Assert(os.MkdirAll(subDir1, 0o755), IsNil)
	c.Assert(os.MkdirAll(filepath.Join(bundleRoot1, "community", "examples"), 0o755), IsNil)
	c.Assert(os.Chdir(subDir1), IsNil)
	evalGot1, err := filepath.EvalSymlinks(findExplainRepoRoot())
	c.Assert(err, IsNil)
	evalWant1, err := filepath.EvalSymlinks(bundleRoot1)
	c.Assert(err, IsNil)
	c.Check(evalGot1, Equals, evalWant1)

	// Case 2: release bundle root with examples/ + gcluster binary
	bundleRoot2 := c.MkDir()
	subDir2 := filepath.Join(bundleRoot2, "examples", "hpc")
	c.Assert(os.MkdirAll(subDir2, 0o755), IsNil)
	c.Assert(os.WriteFile(filepath.Join(bundleRoot2, "gcluster"), []byte("#!/bin/sh\n"), 0o755), IsNil)
	c.Assert(os.Chdir(subDir2), IsNil)
	evalGot2, err := filepath.EvalSymlinks(findExplainRepoRoot())
	c.Assert(err, IsNil)
	evalWant2, err := filepath.EvalSymlinks(bundleRoot2)
	c.Assert(err, IsNil)
	c.Check(evalGot2, Equals, evalWant2)
}

func (s *MySuite) TestExplainIndexCoreBeforeCommunity(c *C) {
	_, cleanup := setupExplainTestFS(c)
	defer cleanup()

	indexOut, err := runExplainForTest()
	c.Assert(err, IsNil)
	coreIdx := strings.Index(indexOut, "examples/hpc-slurm.yaml")
	commIdx := strings.Index(indexOut, "community/examples/")
	c.Check(coreIdx > 0 && commIdx > coreIdx, Equals, true)
}

func (s *MySuite) TestExplainUnderscoreCompanion(c *C) {
	_, cleanup := setupExplainTestFS(c)
	defer cleanup()

	symOut, err := runExplainForTest("community/examples/fsi/ibm-symphony-on-gke/symphony.yaml")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(symOut, "Companion Deployment File: community/examples/fsi/ibm-symphony-on-gke/symphony_deployment.yaml"), Equals, true)
}

func (s *MySuite) TestExplainWorkloadAcceleratorsAndOtherExactMatches(c *C) {
	_, cleanup := setupExplainTestFS(c)
	defer cleanup()

	// 1. Workload + accelerator spec matching: gke + vllm (ml-inference) + h200
	outVLLM, err := runExplainForTest("gke", "vllm", "h200")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outVLLM, "Exact Blueprint Match (3/3 specs matched: gke, ml-inference, a3-ultragpu-8g):"), Equals, true)
	c.Check(strings.Contains(outVLLM, "Blueprint: examples/gke-a3-ultragpu/gke-a3-ultragpu.yaml"), Equals, true)

	// 2. TPU framework spec matching: gke + maxtext (tpu) + tpu-v6e
	outMaxText, err := runExplainForTest("gke", "maxtext", "tpu-v6e")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outMaxText, "Exact Blueprint Match (3/3 specs matched: gke, tpu, tpu-v6e):"), Equals, true)
	c.Check(strings.Contains(outMaxText, "Blueprint: examples/gke-tpu-v6e/gke-tpu-v6e.yaml"), Equals, true)

	// 3. Training framework spec matching: slurm + pytorch/jax (ml-training) + h100
	outPyTorch, err := runExplainForTest("slurm", "pytorch", "h100")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outPyTorch, "Exact Blueprint Match (3/3 specs matched: slurm, ml-training, a3-highgpu-8g):"), Equals, true)
	c.Check(strings.Contains(outPyTorch, "Blueprint: examples/machine-learning/a3-highgpu-8g/a3high-slurm-blueprint.yaml"), Equals, true)

	outJAX, err := runExplainForTest("slurm", "jax", "h100")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outJAX, "Exact Blueprint Match (3/3 specs matched: slurm, ml-training, a3-highgpu-8g):"), Equals, true)
	c.Check(strings.Contains(outJAX, "Blueprint: examples/machine-learning/a3-highgpu-8g/a3high-slurm-blueprint.yaml"), Equals, true)

	// 4. L4, RTX PRO 6000, A100, and generic GPU/NVIDIA hardware aliases
	outL4, err := runExplainForTest("gke", "l4")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outL4, "Blueprint: examples/ml-gke.yaml"), Equals, true)

	outRTX, err := runExplainForTest("gke", "rtx-pro-6000", "inference")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outRTX, "Blueprint: examples/gke-g4/gke-g4.yaml"), Equals, true)

	outG4Train, err := runExplainForTest("gke", "g4", "training")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outG4Train, "Exact Blueprint Match (3/3 specs matched: gke, g4, ml-training):"), Equals, true)
	c.Check(strings.Contains(outG4Train, "Blueprint: examples/gke-g4/gke-g4.yaml"), Equals, true)

	outH100GKE, err := runExplainForTest("gke", "h100")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outH100GKE, "Blueprint: examples/gke-a3-highgpu/gke-a3-highgpu.yaml"), Equals, true)
	c.Check(strings.Contains(outH100GKE, "examples/gke-a3-megagpu/gke-a3-megagpu.yaml"), Equals, true)

	outGkeGPU, err := runExplainForTest("gke", "gpu")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outGkeGPU, "Blueprint: examples/gke-a3-highgpu/gke-a3-highgpu.yaml"), Equals, true)
	c.Check(strings.Contains(outGkeGPU, "examples/gke-g4/gke-g4.yaml"), Equals, true)

	outGkeNvidia, err := runExplainForTest("gke", "nvidia")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outGkeNvidia, "Blueprint: examples/gke-a3-highgpu/gke-a3-highgpu.yaml"), Equals, true)

	outGkeInfer, err := runExplainForTest("gke", "inference")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outGkeInfer, "Blueprint: examples/gke-a3-highgpu/gke-a3-highgpu.yaml"), Equals, true)

	outA100, err := runExplainForTest("slurm", "a100")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outA100, "Exact Blueprint Match (2/2 specs matched: slurm, a2):"), Equals, true)

	// 4b. Raw-token path specificity bonus preserved even when generic token precedes specific token
	outGromacs, err := runExplainForTest("slurm", "gromacs")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outGromacs, "Blueprint: community/examples/hpc-slurm-gromacs.yaml"), Equals, true)

	outHpcGromacs, err := runExplainForTest("slurm", "hpc", "gromacs")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outHpcGromacs, "Blueprint: community/examples/hpc-slurm-gromacs.yaml"), Equals, true)

	outMpiGromacs, err := runExplainForTest("slurm", "mpi", "gromacs")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outMpiGromacs, "Blueprint: community/examples/hpc-slurm-gromacs.yaml"), Equals, true)

	outTpuSlurm, err := runExplainForTest("slurm", "tpu")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outTpuSlurm, "Blueprint: examples/machine-learning/tpu-v5e-v5p-v6e/tpu-slurm-blueprint.yaml"), Equals, true)

	// 4c. Specific workload tokens in module IDs/sources or non-segment path substrings (vllm, gemma, spack)
	outGkeVLLM, err := runExplainForTest("gke", "vllm")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outGkeVLLM, "Blueprint: community/examples/gke-inference-benchmarks/g4-diffusiongemma-26b-a4b/blueprint.yaml"), Equals, true)

	outGkeGemma, err := runExplainForTest("gke", "gemma")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outGkeGemma, "Blueprint: community/examples/gke-inference-benchmarks/g4-diffusiongemma-26b-a4b/blueprint.yaml"), Equals, true)

	outSpack, err := runExplainForTest("slurm", "spack")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outSpack, "Blueprint: examples/hcls-blueprint.yaml"), Equals, true)

	// 4d. Pure-ML vs mixed HPC+ML tie-break, hardware alias path-bonus consistency, and A5X/VR200
	outSlurmTrain, err := runExplainForTest("slurm", "training")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outSlurmTrain, "Blueprint: examples/machine-learning/a3-highgpu-8g/a3high-slurm-blueprint.yaml"), Equals, true)

	outSlurmInfer, err := runExplainForTest("slurm", "inference")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outSlurmInfer, "Blueprint: examples/machine-learning/a3-highgpu-8g/a3high-slurm-blueprint.yaml"), Equals, true)

	outTPU7xAlias, err := runExplainForTest("tpu7x")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outTPU7xAlias, "Blueprint: examples/gke-tpu-7x/gke-tpu-7x.yaml"), Equals, true)

	for _, q := range []string{"rl", "ppo", "tunix", "reinforcement learning", "reinforcement-learning tpu", "tpu grpo", "gke tpu rlhf"} {
		outRL, err := runExplainForTest(strings.Fields(q)...)
		c.Assert(err, IsNil, Commentf("query=%q", q))
		c.Check(strings.Contains(outRL, "Blueprint: examples/gke-rl-tpu/gke-rl-tpu.yaml"), Equals, true, Commentf("query=%q", q))
	}
	for q, want := range map[string]string{
		"nemo grpo gke": "examples/gke-a3-highgpu/gke-a3-highgpu.yaml",
		"megatron grpo": "examples/gke-a3-highgpu/gke-a3-highgpu.yaml",
		"deep learning": "examples/machine-learning/a3-highgpu-8g/a3high-slurm-blueprint.yaml",
		"gke a4 rlhf":   "examples/gke-a4/gke-a4.yaml",
	} {
		out, err := runExplainForTest(strings.Fields(q)...)
		c.Assert(err, IsNil, Commentf("query=%q", q))
		c.Check(strings.Contains(out, "Blueprint: "+want), Equals, true, Commentf("query=%q", q))
	}

	outN2, err := runExplainForTest("n2")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outN2, "Blueprint: examples/batch.yaml"), Equals, true)

	outA5X, err := runExplainForTest("gke", "vr200")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outA5X, "Blueprint: examples/gke-a5x-bm/gke-a5x-bm.yaml"), Equals, true)

	// 5. Tied exact-match blueprints (OtherExactMatches) surfaced in text and JSON
	outTied, err := runExplainForTest("a3-ultragpu")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outTied, "other blueprint(s) also matched all requested specs:"), Equals, true)
	c.Check(strings.Contains(outTied, "examples/machine-learning/a3-ultragpu-8g/a3ultra-slurm-blueprint.yaml"), Equals, true)

	oldFormat := explainFlags.format
	explainFlags.format = "json"
	defer func() { explainFlags.format = oldFormat }()
	outTiedJSON, err := runExplainForTest("a3-ultragpu")
	c.Assert(err, IsNil)
	var specRes ExplainSpecMatchResult
	c.Assert(json.Unmarshal([]byte(outTiedJSON), &specRes), IsNil)
	c.Check(specRes.ExactMatch, Equals, true)
	c.Check(specRes.OtherExact > 0, Equals, true)
	c.Check(len(specRes.OtherExactMatches), Equals, specRes.OtherExact)

	// Excluded blueprints must not leak into 'hpc' workload matches
	outHPCJSON, err := runExplainForTest("hpc")
	c.Assert(err, IsNil)
	var hpcRes ExplainSpecMatchResult
	c.Assert(json.Unmarshal([]byte(outHPCJSON), &hpcRes), IsNil)
	c.Check(slices.Contains(hpcRes.OtherExactMatches, "community/examples/alphaevolve/alpha-evolve-experiment.yaml"), Equals, false)
	c.Check(slices.Contains(hpcRes.OtherExactMatches, "community/examples/kms-key-per-service.yaml"), Equals, false)
}

func runExplainJSONForTest(args ...string) (string, error) {
	explainFlags.format = "json"
	defer func() { explainFlags.format = "text" }()
	return runExplainForTest(args...)
}

func runExplainYAMLForTest(args ...string) (string, error) {
	explainFlags.format = "yaml"
	defer func() { explainFlags.format = "text" }()
	return runExplainForTest(args...)
}

func (s *MySuite) TestExplainModuleDeprecatedAndValidations(c *C) {
	_, cleanup := setupExplainTestFS(c)
	defer cleanup()

	npOut, err := runExplainForTest("modules/compute/gke-node-pool")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(npOut, "Deprecated Settings ("), Equals, true)
	c.Check(strings.Contains(npOut, "Use `placement_policy` instead"), Equals, true)
	c.Check(strings.Contains(npOut, "use autoscaling_total_max_nodes"), Equals, true)
	c.Check(strings.Contains(npOut, "object({strategy=string, max_surge=optional(number), max_unavailable=optional(number)})"), Equals, true)

	npJSONOut, err := runExplainJSONForTest("modules/compute/gke-node-pool")
	c.Assert(err, IsNil)
	var npRes ExplainModuleResult
	c.Assert(json.Unmarshal([]byte(npJSONOut), &npRes), IsNil)
	c.Check(len(npRes.DeprecatedInputs) >= 4, Equals, true)
	for _, opt := range npRes.OptionalInputs {
		c.Check(opt.Name == "compact_placement", Equals, false)
	}

	gsOut, err := runExplainForTest("modules/file-system/gke-storage")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(gsOut, `(string, default: "WaitForFirstConsumer")`), Equals, true)
	c.Check(strings.Contains(gsOut, `[Validation: Allowed string values for var.storage_type are`), Equals, true)

	kaOut, err := runExplainForTest("modules/management/kubectl-apply")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(kaOut, "object({cloud_storage_bucket_name=string, gcs_fuse_mount_options=optional(list), in_memory_volume_size=optional(string), name=optional(string), node_selector=optional(map), tolerations=optional(list)})"), Equals, true)
	c.Check(strings.Contains(kaOut, " | checkpoint_configuration.name must be"), Equals, true)

	kaJSONOut, err := runExplainJSONForTest("modules/management/kubectl-apply")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(kaJSONOut, "install=optional(bool)"), Equals, true)
	c.Check(strings.Contains(kaJSONOut, "config_template_vars"), Equals, true)
}

func (s *MySuite) TestExplainModuleInputConstraints(c *C) {
	_, cleanup := setupExplainTestFS(c)
	defer cleanup()

	results := map[string]ExplainModuleResult{}
	input := func(mod, name string) ExplainModuleInput {
		res, ok := results[mod]
		if !ok {
			out, err := runExplainJSONForTest(mod)
			c.Assert(err, IsNil)
			c.Assert(json.Unmarshal([]byte(out), &res), IsNil)
			results[mod] = res
		}
		for _, in := range append(slices.Clone(res.RequiredInputs), res.OptionalInputs...) {
			if in.Name == name {
				return in
			}
		}
		c.Fatalf("input %q not found in %s", name, mod)
		return ExplainModuleInput{}
	}

	// Terraform validation and metadata.yaml allowed_enum agree.
	tput := input("modules/file-system/managed-lustre", "per_unit_storage_throughput").Constraints
	c.Assert(tput, NotNil)
	c.Check(tput.AllowedValues, DeepEquals, []interface{}{125.0, 250.0, 500.0, 1000.0})
	c.Check(tput.AllowNull, Equals, true)
	c.Check(tput.Sources, DeepEquals, []string{"metadata", "terraform"})

	ohm := input("modules/compute/vm-instance", "on_host_maintenance").Constraints
	c.Assert(ohm, NotNil)
	c.Check(ohm.AllowedValues, DeepEquals, []interface{}{"MIGRATE", "TERMINATE"})
	c.Check(ohm.AllowNull, Equals, true)

	size := input("modules/file-system/filestore", "size_gb").Constraints
	c.Assert(size, NotNil)
	c.Assert(size.Min, NotNil)
	c.Check(*size.Min, Equals, 100.0)
	c.Check(size.MinExclusive, Equals, false)
	c.Check(size.AllowNull, Equals, false)
	c.Check(size.Sources, DeepEquals, []string{"metadata", "terraform"})

	perfCfg := input("modules/file-system/filestore", "performance_config")
	c.Check(perfCfg.Constraints, IsNil)
	c.Assert(perfCfg.Validations, HasLen, 3)
	c.Check(strings.Contains(perfCfg.Validations[0], "fixed_iops or iops_per_tb"), Equals, true)
	c.Check(strings.Contains(perfCfg.Validations[1], "multiples of 100"), Equals, true)
	c.Check(strings.Contains(perfCfg.Validations[2], "3000"), Equals, true)
	c.Check(slices.ContainsFunc(results["modules/file-system/filestore"].OptionalInputs, func(in ExplainModuleInput) bool {
		return in.Name == "performance_config"
	}), Equals, true)

	uri := input("modules/file-system/managed-lustre", "import_gcs_bucket_uri").Constraints
	c.Assert(uri, NotNil)
	c.Check(uri.Pattern, Equals, "^(gs://.*)?$")
	c.Check(uri.Sources, DeepEquals, []string{"metadata"})

	coll := input("community/modules/ai/discovery-engine", "collection").Constraints
	c.Assert(coll, NotNil)
	c.Check(coll.Pattern, Equals, "^[a-zA-Z0-9_-]{1,63}$")

	resume := input("community/modules/compute/schedmd-slurm-gcp-v6-partition", "resume_timeout").Constraints
	c.Assert(resume, NotNil)
	c.Assert(resume.Min, NotNil)
	c.Assert(resume.Max, NotNil)
	c.Check(*resume.Min, Equals, 0.0)
	c.Check(resume.MinExclusive, Equals, true)
	c.Check(*resume.Max, Equals, 65536.0)
	c.Check(resume.MaxExclusive, Equals, true)
	c.Check(resume.AllowNull, Equals, true)

	// The Terraform rule uses lower(trimspace(...)) and is skipped; the
	// case-insensitive metadata.yaml enum still applies.
	vnc := input("community/modules/remote-desktop/novnc-desktop", "vnc_backend").Constraints
	c.Assert(vnc, NotNil)
	c.Check(vnc.AllowedValues, DeepEquals, []interface{}{"tigervnc", "turbovnc"})
	c.Check(vnc.CaseInsensitive, Equals, true)
	c.Check(vnc.Sources, DeepEquals, []string{"metadata"})

	// Cross-field rules, regexes over joined variables and object inputs keep
	// only their messages.
	ports := input("modules/network/multivpc", "min_ports_per_vm")
	c.Check(ports.Constraints, IsNil)
	c.Check(len(ports.Validations) > 0, Equals, true)
	saName := input("modules/project/service-account", "name")
	c.Check(saName.Constraints, IsNil)
	c.Check(len(saName.Validations) > 0, Equals, true)
	c.Check(input("modules/compute/gke-node-pool", "placement_policy").Constraints, IsNil)

	// Terraform allow_null is preserved alongside metadata regex/range rules,
	// including unparsed TF null-guards, and metadata display casing is kept.
	npName := input("modules/compute/gke-node-pool", "name").Constraints
	c.Assert(npName, NotNil)
	c.Check(npName.AllowNull, Equals, true)
	c.Check(npName.Sources, DeepEquals, []string{"metadata", "terraform"})

	threads := input("modules/compute/gke-node-pool", "threads_per_core").Constraints
	c.Assert(threads, NotNil)
	c.Check(*threads.Min, Equals, 0.0)
	c.Check(*threads.Max, Equals, 2.0)
	c.Check(threads.AllowNull, Equals, true)

	retry := input("modules/scheduler/batch-job-template", "max_retry_count").Constraints
	c.Assert(retry, NotNil)
	c.Check(*retry.Min, Equals, 0.0)
	c.Check(*retry.Max, Equals, 10.0)
	c.Check(retry.AllowNull, Equals, true)

	binding := input("modules/file-system/gke-storage", "sc_volume_binding_mode").Constraints
	c.Assert(binding, NotNil)
	c.Check(binding.AllowedValues, DeepEquals, []interface{}{"Immediate", "WaitForFirstConsumer"})
	c.Check(binding.CaseInsensitive, Equals, true)

	// Compound triggers maps in metadata.yaml attach messages to trigger vars.
	dwsFlex := input("community/modules/compute/schedmd-slurm-gcp-v6-nodeset", "dws_flex")
	c.Check(len(dwsFlex.Validations) > 0, Equals, true)

	// YAML output serializes constraints with matching snake_case tags and zero bounds.
	yamlOut, err := runExplainYAMLForTest("modules/scheduler/batch-job-template")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(yamlOut, "min: 0"), Equals, true)
	c.Check(strings.Contains(yamlOut, "max: 10"), Equals, true)
	c.Check(strings.Contains(yamlOut, "allow_null: true"), Equals, true)

	// Text output does not print the new field.
	textOut, err := runExplainForTest("modules/file-system/managed-lustre")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(textOut, "allowed_values"), Equals, false)
}

func (s *MySuite) TestExplainBlueprintGlobalVsBlueprintVars(c *C) {
	_, cleanup := setupExplainTestFS(c)
	defer cleanup()

	bpOut, err := runExplainForTest("examples/gke-a4/gke-a4.yaml")
	c.Assert(err, IsNil)
	globalIdx := strings.Index(bpOut, "Global Variables:")
	bpVarIdx := strings.Index(bpOut, "Blueprint Variables:")
	c.Check(globalIdx > 0 && bpVarIdx > globalIdx, Equals, true)

	gcloudOut, err := runExplainForTest("community/examples/gcloud-example.yaml")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(gcloudOut, "Global Variables:"), Equals, true)
	c.Check(strings.Contains(gcloudOut, "Blueprint Variables:"), Equals, false)

	bpJSONOut, err := runExplainJSONForTest("examples/gke-a4/gke-a4.yaml")
	c.Assert(err, IsNil)
	var bpRes ExplainBlueprintResult
	c.Assert(json.Unmarshal([]byte(bpJSONOut), &bpRes), IsNil)
	foundGlobal := false
	foundNonGlobal := false
	for _, v := range bpRes.Variables {
		if v.Name == "project_id" && v.Global {
			foundGlobal = true
		}
		if v.Name == "static_node_count" && !v.Global {
			foundNonGlobal = true
		}
	}
	c.Check(foundGlobal, Equals, true)
	c.Check(foundNonGlobal, Equals, true)
}

func (s *MySuite) TestExplainNaturalLanguagePathBypassAndFallbackSplit(c *C) {
	_, cleanup := setupExplainTestFS(c)
	defer cleanup()

	// Multi-word prompt containing '/' bypasses missing-path error; newline acts as separator.
	_, err := runExplainForTest("Train a 32B JAX/MaxText model on TPUs")
	c.Assert(err, IsNil)

	outMultiline, err := runExplainForTest("gke\nh100")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outMultiline, "Blueprint: examples/gke-a3-highgpu/gke-a3-highgpu.yaml"), Equals, true)

	// Single-token missing paths still fail with missing-path error.
	for _, missing := range []string{"examples/does-not-exist.yaml", "modules/network/does-not-exist", "a4xvm/max"} {
		_, err = runExplainForTest(missing)
		c.Assert(err, NotNil, Commentf("target=%q", missing))
		c.Check(strings.Contains(err.Error(), "not found"), Equals, true, Commentf("target=%q err=%v", missing, err))
	}

	// Hyphenated known aliases resolve directly without splitting.
	aliasCases := map[string]string{
		"a4x-max":        "a4x-maxgpu-4g-metal",
		"rtx-pro-6000":   "g4",
		"a3-ultragpu-8g": "a3-ultragpu-8g",
		"tpu-v6e":        "tpu-v6e",
		"managed-lustre": "managed-lustre",
		"slurm-on-gke":   "slurm-on-gke (slinky)",
		"gcp-batch":      "batch",
	}
	for raw, wantCanonical := range aliasCases {
		specs := parseSpecTokens([]string{raw})
		c.Assert(len(specs), Equals, 1, Commentf("raw=%q specs=%+v", raw, specs))
		c.Check(specs[0].Canonical, Equals, wantCanonical, Commentf("raw=%q", raw))
	}

	// Hyphenated blueprint keyword stays unsplit (matches exact machine type, not split sub-tokens).
	outKeyword, err := runExplainForTest("slurm", "c2-standard-60")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outKeyword, "Exact Blueprint Match (2/2 specs matched: slurm, c2-standard-60):"), Equals, true)

	// Unmatched compound '-' token splits into known alias (drops non-matching numeric '3.1')
	// and renders as a sizing candidate when model size is given without concrete hardware.
	outLlama, err := runExplainForTest("gke", "Llama-3.1-70B")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outLlama, "Candidate Blueprint (needs hardware sizing) (2/2 specs matched: gke, ml-inference):"), Equals, true)
	c.Check(strings.Contains(outLlama, "Missing Spec:"), Equals, false)

	// Different-category '/' split keeps both tokens without conflict notice.
	outJaxMax, err := runExplainForTest("gke", "JAX/MaxText")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outJaxMax, "Exact Blueprint Match (3/3 specs matched: gke, ml-training, tpu):"), Equals, true)
	c.Check(strings.Contains(outJaxMax, "conflicting"), Equals, false)

	// Zero-match compound tokens stay as unmatched raw keyword specs.
	for _, unknown := range []string{"foo-bar-baz", "foo/bar"} {
		outUnk, err := runExplainForTest("gke", unknown)
		c.Assert(err, IsNil, Commentf("unknown=%q", unknown))
		c.Check(strings.Contains(outUnk, "Missing Spec: "+unknown), Equals, true, Commentf("unknown=%q out=%s", unknown, outUnk))
	}

	// Conflicting hardware '/' alternative keeps first, ignores second, and emits a notice.
	outHWConflict, err := runExplainForTest("gke", "h200/b200")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outHWConflict, "Note: conflicting hardware alternative \"b200\" in \"h200/b200\" ignored (kept \"a3-ultragpu-8g\")"), Equals, true)
	c.Check(strings.Contains(outHWConflict, "Exact Blueprint Match (2/2 specs matched: gke, a3-ultragpu-8g):"), Equals, true)
	c.Check(strings.Contains(outHWConflict, "Blueprint: examples/gke-a3-ultragpu/gke-a3-ultragpu.yaml"), Equals, true)

	outHWConflictJSON, err := runExplainJSONForTest("gke", "h200/b200")
	c.Assert(err, IsNil)
	var hwPayload map[string]interface{}
	c.Assert(json.Unmarshal([]byte(outHWConflictJSON), &hwPayload), IsNil)
	notices, ok := hwPayload["notices"].([]interface{})
	c.Assert(ok && len(notices) == 1, Equals, true, Commentf("json=%s", outHWConflictJSON))
	c.Check(strings.Contains(notices[0].(string), "b200"), Equals, true)

	// Conflicting scheduler '/' alternative keeps first, ignores second, and emits a notice.
	outSchedConflict, err := runExplainForTest("gke/slurm", "h100")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outSchedConflict, "Note: conflicting scheduler alternative \"slurm\" in \"gke/slurm\" ignored (kept \"gke\")"), Equals, true)
	c.Check(strings.Contains(outSchedConflict, "Exact Blueprint Match (2/2 specs matched: gke, a3-highgpu-8g):"), Equals, true)

	// Same-canonical '/' aliases deduplicate cleanly with no conflict notice.
	outSameAlias, err := runExplainJSONForTest("gke", "h200/a3u")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outSameAlias, `"notices"`), Equals, false)
	c.Check(strings.Contains(outSameAlias, `"a3-ultragpu-8g"`), Equals, true)

	// Hyphenated hardware alias inside '/' stays intact before checking conflict.
	outHyphenAlt, err := runExplainForTest("gke", "tpu-v6e/h200")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outHyphenAlt, "Note: conflicting hardware alternative \"h200\" in \"tpu-v6e/h200\" ignored (kept \"tpu-v6e\")"), Equals, true)
	c.Check(strings.Contains(outHyphenAlt, "Blueprint: examples/gke-tpu-v6e/gke-tpu-v6e.yaml"), Equals, true)

	// Unrecognized hyphenated segment inside '/' matches longest alias span without self-conflict.
	_, sliceAltRes := assertExplainJSON(c, "gke", "tpu-v6e-slice/h200")
	c.Check(sliceAltRes.ExactMatch, Equals, true)
	c.Check(sliceAltRes.MatchedSpecs, DeepEquals, []string{"gke", "tpu-v6e"})
	c.Check(sliceAltRes.Blueprint.Path, Equals, "examples/gke-tpu-v6e/gke-tpu-v6e.yaml")
	c.Assert(len(sliceAltRes.Notices), Equals, 1)
	c.Check(strings.Contains(sliceAltRes.Notices[0], "conflicting hardware alternative \"h200\" in \"tpu-v6e-slice/h200\" ignored (kept \"tpu-v6e\")"), Equals, true)

	// Later '/' segment repeating a canonical already kept from an earlier hyphenated segment emits no conflict.
	_, sliceDupRes := assertExplainJSON(c, "gke", "tpu-v6e-slice/v6e")
	c.Check(sliceDupRes.ExactMatch, Equals, true)
	c.Check(len(sliceDupRes.Notices), Equals, 0)

	// True path-segment '/' keyword stays unsplit.
	outPathSeg, err := runExplainForTest("gke", "file-system/managed-lustre")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outPathSeg, "Exact Blueprint Match (2/2 specs matched: gke, file-system/managed-lustre):"), Equals, true)

	// Mixed '/' + '-' tokens split on '/' first so hyphenated aliases stay intact.
	outA3UltraAlt, err := runExplainForTest("gke", "a3-ultra/b200")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outA3UltraAlt, "Note: conflicting hardware alternative \"b200\" in \"a3-ultra/b200\" ignored (kept \"a3-ultragpu-8g\")"), Equals, true)
	c.Check(strings.Contains(outA3UltraAlt, "Blueprint: examples/gke-a3-ultragpu/gke-a3-ultragpu.yaml"), Equals, true)

	outA4XAlt, err := runExplainForTest("gke", "a4x/a4x-max")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outA4XAlt, "Note: conflicting hardware alternative \"a4x-max\" in \"a4x/a4x-max\" ignored (kept \"a4x-highgpu-4g\")"), Equals, true)

	outSlinkyAlt, err := runExplainForTest("gke/slurm-on-gke", "h100")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outSlinkyAlt, "Note: conflicting scheduler alternative \"slurm-on-gke\" in \"gke/slurm-on-gke\" ignored (kept \"gke\")"), Equals, true)

	_, ftServeRes := assertExplainJSON(c, "gke", "fine-tune/serve")
	c.Check(ftServeRes.MatchedSpecs, DeepEquals, []string{"gke", "ml-training", "ml-inference"})

	// Hyphenated blueprint filename keyword 'a4x-vm' matches without splitting.
	outA4XVM, err := runExplainForTest("a4x-vm")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outA4XVM, "Blueprint: examples/machine-learning/a4x-highgpu-4g/a4x-vm.yaml"), Equals, true)
}

func assertExplainJSON(c *C, args ...string) (string, ExplainSpecMatchResult) {
	raw, err := runExplainJSONForTest(args...)
	c.Assert(err, IsNil, Commentf("args=%v", args))
	var res ExplainSpecMatchResult
	c.Assert(json.Unmarshal([]byte(raw), &res), IsNil, Commentf("raw=%s", raw))
	return raw, res
}

func (s *MySuite) TestExplainWorkloadAliasesFillerWordsAndModelSizes(c *C) {
	_, cleanup := setupExplainTestFS(c)
	defer cleanup()

	// 1. "Fine-tune Llama-3.1-70B": fine-tune -> ml-training, llama ml-inference suppressed, 70b sizing notice.
	outFT, err := runExplainForTest("Fine-tune Llama-3.1-70B")
	c.Assert(err, IsNil)
	noticeIdx := strings.Index(outFT, "Note: detected model size token(s) [70b]")
	matchIdx := strings.Index(outFT, "Candidate Blueprint (needs hardware sizing)")
	c.Check(noticeIdx >= 0 && matchIdx > noticeIdx, Equals, true, Commentf("out=%s", outFT))
	c.Check(strings.Contains(outFT, "Missing Spec:"), Equals, false)
	c.Check(strings.Contains(outFT, "~1.2*P"), Equals, true)
	c.Check(strings.Contains(outFT, "~1.5-3*P"), Equals, true)
	c.Check(strings.Contains(outFT, "~16-20*P"), Equals, true)
	c.Check(strings.Contains(outFT, "gcluster explain <scheduler> <accelerator>"), Equals, true)

	_, ftRes := assertExplainJSON(c, "Fine-tune Llama-3.1-70B")
	c.Check(ftRes.ExactMatch, Equals, false)
	c.Check(ftRes.MatchedSpecs, DeepEquals, []string{"ml-training"})
	c.Check(slices.Contains(ftRes.MatchedSpecs, "ml-inference"), Equals, false)
	c.Check(len(ftRes.MissingSpecs), Equals, 0)
	c.Check(ftRes.ModelSizeSpecs, DeepEquals, []string{"70b"})
	c.Check(len(ftRes.Notices), Equals, 1)
	c.Check(ftRes.OtherExact > 0, Equals, true)
	c.Check(len(ftRes.OtherExactMatches), Equals, ftRes.OtherExact)

	// 2. "Fine-tune Llama-3.1-70B with requirements.txt and save checkpoints": filler filtered, no batch-mpi.yaml.
	outCkpt, err := runExplainForTest("Fine-tune Llama-3.1-70B with requirements.txt and save checkpoints")
	c.Assert(err, IsNil)
	ckptNoticeIdx := strings.Index(outCkpt, "Note: detected model size token(s) [70b]")
	ckptMatchIdx := strings.Index(outCkpt, "Closest Blueprint Match")
	c.Check(ckptNoticeIdx >= 0 && ckptMatchIdx > ckptNoticeIdx, Equals, true, Commentf("out=%s", outCkpt))

	_, ckptRes := assertExplainJSON(c, "Fine-tune Llama-3.1-70B with requirements.txt and save checkpoints")
	c.Check(ckptRes.Blueprint.Path, Not(Equals), "examples/batch-mpi.yaml")
	c.Check(slices.Contains(ckptRes.MatchedSpecs, "ml-training"), Equals, true)
	c.Check(slices.Contains(ckptRes.MatchedSpecs, "ml-inference"), Equals, false)
	c.Check(ckptRes.ModelSizeSpecs, DeepEquals, []string{"70b"})
	c.Assert(len(ckptRes.MissingSpecs), Equals, 1)
	c.Check(ckptRes.MissingSpecs[0].Spec, Equals, "requirements.txt")

	// 3. "Serve DeepSeek-R1-671B with vLLM": non-exact sizing candidate, avoids 96 GB diffusiongemma boost, preserves ties.
	outDS, err := runExplainForTest("Serve DeepSeek-R1-671B with vLLM")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outDS, "Candidate Blueprint (needs hardware sizing)"), Equals, true)
	c.Check(strings.Contains(outDS, "Missing Spec:"), Equals, false)
	_, dsRes := assertExplainJSON(c, "Serve DeepSeek-R1-671B with vLLM")
	c.Check(dsRes.ExactMatch, Equals, false)
	c.Check(dsRes.Blueprint.Path, Not(Equals), "community/examples/gke-inference-benchmarks/g4-diffusiongemma-26b-a4b/blueprint.yaml")
	c.Check(dsRes.OtherExact > 0, Equals, true)
	c.Check(dsRes.MatchedSpecs, DeepEquals, []string{"ml-inference"})
	c.Check(len(dsRes.MissingSpecs), Equals, 0)
	c.Check(dsRes.ModelSizeSpecs, DeepEquals, []string{"671b"})
	c.Assert(len(dsRes.Notices), Equals, 1)
	c.Check(strings.Contains(dsRes.Notices[0], "671b"), Equals, true)

	// 4. "Train a 32B JAX/MaxText model on TPUs": generic tpu stays non-exact sizing candidate, records 32b.
	_, tpuRes := assertExplainJSON(c, "Train a 32B JAX/MaxText model on TPUs")
	c.Check(tpuRes.ExactMatch, Equals, false)
	c.Check(tpuRes.MatchedSpecs, DeepEquals, []string{"ml-training", "tpu"})
	c.Check(len(tpuRes.MissingSpecs), Equals, 0)
	c.Check(tpuRes.ModelSizeSpecs, DeepEquals, []string{"32b"})
	c.Assert(len(tpuRes.Notices), Equals, 1)
	c.Check(strings.Contains(tpuRes.Notices[0], "32b"), Equals, true)

	// Trailing sentence punctuation does not pollute tokens or break size extraction.
	_, tpuPeriodRes := assertExplainJSON(c, "Train a 32B JAX/MaxText model on TPUs.")
	c.Check(tpuPeriodRes.ExactMatch, Equals, false)
	c.Check(tpuPeriodRes.MatchedSpecs, DeepEquals, []string{"ml-training", "tpu"})
	c.Check(tpuPeriodRes.ModelSizeSpecs, DeepEquals, []string{"32b"})
	c.Check(len(tpuPeriodRes.MissingSpecs), Equals, 0)

	_, ftPeriodRes := assertExplainJSON(c, "Fine-tune Llama-3.1-70B.")
	c.Check(ftPeriodRes.ExactMatch, Equals, false)
	c.Check(ftPeriodRes.ModelSizeSpecs, DeepEquals, []string{"70b"})
	c.Check(len(ftPeriodRes.MissingSpecs), Equals, 0)

	// Model-family suppression runs after fallback split so "Fine-tune Llama-3.1" (no size) emits no missing spec.
	_, ftNoSizeRes := assertExplainJSON(c, "Fine-tune Llama-3.1")
	c.Check(ftNoSizeRes.ExactMatch, Equals, true)
	c.Check(ftNoSizeRes.MatchedSpecs, DeepEquals, []string{"ml-training"})
	c.Check(len(ftNoSizeRes.MissingSpecs), Equals, 0)

	// Hyphenated "fine-tuning" resolves to ml-training and suppresses llama ml-inference.
	_, ftingRes := assertExplainJSON(c, "Fine-tuning Llama-3.1-70B")
	c.Check(ftingRes.ExactMatch, Equals, false)
	c.Check(ftingRes.MatchedSpecs, DeepEquals, []string{"ml-training"})
	c.Check(len(ftingRes.MissingSpecs), Equals, 0)
	c.Check(ftingRes.ModelSizeSpecs, DeepEquals, []string{"70b"})
	c.Assert(len(ftingRes.Notices), Equals, 1)
}

func (s *MySuite) TestExplainModelSizeEdgeCasesAndRegressions(c *C) {
	_, cleanup := setupExplainTestFS(c)
	defer cleanup()

	// Standalone serving alias: no notices or model_size_specs serialized.
	serveJSON, serveRes := assertExplainJSON(c, "serve", "llama", "vllm")
	c.Check(serveRes.ExactMatch, Equals, true)
	c.Check(serveRes.MatchedSpecs, DeepEquals, []string{"ml-inference"})
	c.Check(strings.Contains(serveJSON, `"notices"`), Equals, false)
	c.Check(strings.Contains(serveJSON, `"model_size_specs"`), Equals, false)

	// Generic 'serve' behaves like 'inference' (no false substring bonus on 'server'/'reserved').
	outGkeServe, err := runExplainForTest("gke", "serve")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outGkeServe, "Blueprint: examples/gke-a3-highgpu/gke-a3-highgpu.yaml"), Equals, true)

	// Gemma +12 path bonus regression guard.
	outGemma, err := runExplainForTest("gke", "gemma")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(outGemma, "Blueprint: community/examples/gke-inference-benchmarks/g4-diffusiongemma-26b-a4b/blueprint.yaml"), Equals, true)

	// Hybrid training + explicit serving preserves both ml-training and ml-inference.
	_, hybridRes := assertExplainJSON(c, "fine-tune and serve llama")
	c.Check(slices.Contains(hybridRes.MatchedSpecs, "ml-training"), Equals, true)
	c.Check(slices.Contains(hybridRes.MatchedSpecs, "ml-inference"), Equals, true)

	// Parameter-size regex matches (normalized lowercase & deduplicated) and non-matches.
	_, szRes := assertExplainJSON(c, "gke", "7b", "32B", "70b", "70B", "671b", "1.5b", "350m")
	c.Check(szRes.ModelSizeSpecs, DeepEquals, []string{"7b", "32b", "70b", "671b", "1.5b", "350m"})

	for _, nonSize := range []string{"b200", "h200", "gb200", "a3m", "tpu7x", "4t", "70gb"} {
		_, nonSzRes := assertExplainJSON(c, "gke", nonSize)
		c.Check(len(nonSzRes.ModelSizeSpecs), Equals, 0, Commentf("token=%q parsed as size: %v", nonSize, nonSzRes.ModelSizeSpecs))
	}

	// Only filler words / only model-size token errors.
	_, err = runExplainForTest("a", "the", "with", "and")
	c.Assert(err, NotNil)
	c.Check(strings.Contains(err.Error(), "no valid spec keywords provided"), Equals, true)

	_, err = runExplainForTest("70B")
	c.Assert(err, NotNil)
	c.Check(strings.Contains(err.Error(), "70b"), Equals, true)
	c.Check(strings.Contains(err.Error(), "no workload, scheduler, or hardware keywords"), Equals, true)

	// Combined model size + conflicting alternative prepends sizing notice first.
	_, comboRes := assertExplainJSON(c, "serve llama-70b on gke h200/b200")
	c.Assert(len(comboRes.Notices), Equals, 2)
	c.Check(strings.Contains(comboRes.Notices[0], "70b"), Equals, true)
	c.Check(strings.Contains(comboRes.Notices[1], "b200"), Equals, true)

	// OtherExactMatches tie reporting and Slurm regression spot-checks.
	_, h100Res := assertExplainJSON(c, "gke", "h100")
	c.Check(h100Res.OtherExact > 0, Equals, true)
	c.Check(len(h100Res.OtherExactMatches), Equals, h100Res.OtherExact)

	slurmA3UJSON, slurmA3URes := assertExplainJSON(c, "slurm", "a3u", "lustre")
	c.Check(slurmA3URes.Blueprint.Path, Equals, "examples/machine-learning/a3-ultragpu-8g/a3ultra-slurm-blueprint.yaml")
	c.Check(strings.Contains(slurmA3UJSON, `"notices"`), Equals, false)
	c.Check(strings.Contains(slurmA3UJSON, `"model_size_specs"`), Equals, false)

	slurmHPCJSON, slurmHPCRes := assertExplainJSON(c, "slurm", "hpc")
	c.Check(slurmHPCRes.ExactMatch, Equals, true)
	c.Check(strings.Contains(slurmHPCJSON, `"notices"`), Equals, false)
}

func (s *MySuite) TestExplainWorkloadParsingEdgeCases(c *C) {
	_, cleanup := setupExplainTestFS(c)
	defer cleanup()

	// Training-intent suppression for ml-training, megatron, nemo, lora, qlora, dpo, grpo.
	_, xpkTrain := assertExplainJSON(c, "xpk ml-training llama-3.1-70b")
	c.Check(xpkTrain.ExactMatch, Equals, false)
	c.Check(len(xpkTrain.MissingSpecs), Equals, 0)
	c.Check(xpkTrain.Blueprint.Path, Equals, "community/examples/xpk-n2-filestore/xpk-n2-filestore.yaml")
	c.Check(slices.Contains(xpkTrain.MatchedSpecs, "ml-inference"), Equals, false)

	_, loraGemma := assertExplainJSON(c, "gke", "lora", "gemma-27b")
	c.Check(loraGemma.ExactMatch, Equals, false)
	c.Check(len(loraGemma.MissingSpecs), Equals, 0)
	c.Check(loraGemma.MatchedSpecs, DeepEquals, []string{"gke", "ml-training"})
	c.Check(loraGemma.ModelSizeSpecs, DeepEquals, []string{"27b"})

	for _, kw := range []string{"qlora", "dpo", "grpo", "megatron", "nemo"} {
		_, r := assertExplainJSON(c, "gke", kw, "gemma-27b")
		c.Check(slices.Contains(r.MatchedSpecs, "ml-training"), Equals, true, Commentf("kw=%q", kw))
		c.Check(slices.Contains(r.MatchedSpecs, "ml-inference"), Equals, false, Commentf("kw=%q", kw))
	}

	// MoE NxYB model size detection (without [t] to avoid TPU 4t collisions).
	_, mix8x7 := assertExplainJSON(c, "serve", "mixtral-8x7b")
	c.Check(mix8x7.ExactMatch, Equals, false)
	c.Check(len(mix8x7.MissingSpecs), Equals, 0)
	c.Check(mix8x7.MatchedSpecs, DeepEquals, []string{"ml-inference"})
	c.Check(mix8x7.ModelSizeSpecs, DeepEquals, []string{"8x7b"})
	_, mix8x22 := assertExplainJSON(c, "mixtral-8x22b", "dpo", "megatron")
	c.Check(mix8x22.ExactMatch, Equals, false)
	c.Check(len(mix8x22.MissingSpecs), Equals, 0)
	c.Check(mix8x22.MatchedSpecs, DeepEquals, []string{"ml-training"})
	c.Check(mix8x22.ModelSizeSpecs, DeepEquals, []string{"8x22b"})

	// Multi-LoRA inference keeps ml-inference without injecting ml-training or suppressing llama.
	_, loraServe := assertExplainJSON(c, "serve llama-3.1-8b with lora")
	c.Check(loraServe.ExactMatch, Equals, false)
	c.Check(loraServe.MatchedSpecs, DeepEquals, []string{"ml-inference"})
	c.Check(loraServe.ModelSizeSpecs, DeepEquals, []string{"8b"})
	c.Check(len(loraServe.MissingSpecs), Equals, 0)

	// Wrapper punctuation trimmed and bare numeric versions after model names skipped.
	_, parenFT := assertExplainJSON(c, "Fine-tune Llama 3.1 (70B).")
	c.Check(parenFT.ExactMatch, Equals, false)
	c.Check(parenFT.MatchedSpecs, DeepEquals, []string{"ml-training"})
	c.Check(parenFT.ModelSizeSpecs, DeepEquals, []string{"70b"})
	c.Check(len(parenFT.MissingSpecs), Equals, 0)
	_, parenWrap := assertExplainJSON(c, "Fine-tune (Llama-3.1-70B.)")
	c.Check(parenWrap.ExactMatch, Equals, false)
	c.Check(len(parenWrap.MissingSpecs), Equals, 0)
	c.Check(parenWrap.MatchedSpecs, DeepEquals, []string{"ml-training"})
	c.Check(parenWrap.ModelSizeSpecs, DeepEquals, []string{"70b"})
	_, crlfRes := assertExplainJSON(c, "gke\r\nh100")
	c.Check(crlfRes.Blueprint.Path, Equals, "examples/gke-a3-highgpu/gke-a3-highgpu.yaml")
	_, crRes := assertExplainJSON(c, "gke\rh100")
	c.Check(crRes.Blueprint.Path, Equals, "examples/gke-a3-highgpu/gke-a3-highgpu.yaml")
	_, dot5b := assertExplainJSON(c, "gke", ".5b")
	c.Check(len(dot5b.ModelSizeSpecs), Equals, 0)

	// Model version suffixes (v<digits>) after model-family tokens are skipped, while real
	// 2-char hardware aliases (a4, l4, g4, 7x) are preserved.
	for _, q := range []string{"Serve DeepSeek-V4-671B with vLLM", "Serve Open-DeepSeek-V4-671B with vLLM"} {
		_, dsV4 := assertExplainJSON(c, q)
		c.Check(dsV4.ExactMatch, Equals, false, Commentf("q=%q", q))
		c.Check(len(dsV4.MissingSpecs), Equals, 0, Commentf("q=%q", q))
		c.Check(dsV4.MatchedSpecs, DeepEquals, []string{"ml-inference"}, Commentf("q=%q", q))
		c.Check(dsV4.ModelSizeSpecs, DeepEquals, []string{"671b"}, Commentf("q=%q", q))
	}
	_, llamaH200 := assertExplainJSON(c, "gke", "llama-70b-h200")
	c.Check(llamaH200.ExactMatch, Equals, true)
	c.Check(llamaH200.Blueprint.Path, Equals, "examples/gke-a3-ultragpu/gke-a3-ultragpu.yaml")
	_, llamaA4 := assertExplainJSON(c, "gke", "llama-70b-a4")
	c.Check(llamaA4.ExactMatch, Equals, true)
	c.Check(slices.Contains(llamaA4.MatchedSpecs, "a4-highgpu-8g"), Equals, true)
	_, llamaL4 := assertExplainJSON(c, "gke", "llama-8b-l4")
	c.Check(llamaL4.ExactMatch, Equals, true)
	c.Check(slices.Contains(llamaL4.MatchedSpecs, "g2"), Equals, true)
	_, llamaG4 := assertExplainJSON(c, "gke", "llama-70b-g4")
	c.Check(llamaG4.ExactMatch, Equals, true)
	c.Check(slices.Contains(llamaG4.MatchedSpecs, "g4"), Equals, true)
	_, llama7x := assertExplainJSON(c, "gke", "llama-70b-7x")
	c.Check(llama7x.ExactMatch, Equals, true)
	c.Check(slices.Contains(llama7x.MatchedSpecs, "tpu7x-standard-4t"), Equals, true)
	_, gkeG4 := assertExplainJSON(c, "gke-g4")
	c.Check(gkeG4.ExactMatch, Equals, true)
	c.Check(gkeG4.Blueprint.Path, Equals, "examples/gke-g4/gke-g4.yaml")

	// Compatible generic/specific hardware slash pairs upgrade cleanly without conflict notices.
	_, nvH200 := assertExplainJSON(c, "gke", "nvidia/h200")
	c.Check(nvH200.ExactMatch, Equals, true)
	c.Check(nvH200.MatchedSpecs, DeepEquals, []string{"gke", "a3-ultragpu-8g"})
	c.Check(len(nvH200.Notices), Equals, 0)
	_, h200Nv := assertExplainJSON(c, "gke", "h200/nvidia")
	c.Check(h200Nv.ExactMatch, Equals, true)
	c.Check(h200Nv.MatchedSpecs, DeepEquals, []string{"gke", "a3-ultragpu-8g"})
	c.Check(len(h200Nv.Notices), Equals, 0)
	_, tpu7x := assertExplainJSON(c, "gke", "tpu/7x")
	c.Check(tpu7x.ExactMatch, Equals, true)
	c.Check(tpu7x.MatchedSpecs, DeepEquals, []string{"gke", "tpu7x-standard-4t"})
	c.Check(len(tpu7x.Notices), Equals, 0)
	_, nvConflict := assertExplainJSON(c, "gke", "nvidia/h200/b200")
	c.Check(nvConflict.MatchedSpecs, DeepEquals, []string{"gke", "a3-ultragpu-8g"})
	c.Assert(len(nvConflict.Notices), Equals, 1)
	c.Check(strings.Contains(nvConflict.Notices[0], "b200"), Equals, true)

	// Spaced rooted/drive paths still fail as missing paths; comma-separated single-arg specs do not.
	for _, missingPath := range []string{"./my folder/gke-h200-typo.yaml", `C:\Users\Jane Doe\bp.yaml`} {
		_, perr := runExplainForTest(missingPath)
		c.Assert(perr, NotNil, Commentf("path=%q", missingPath))
		c.Check(strings.Contains(perr.Error(), "not found"), Equals, true, Commentf("path=%q err=%v", missingPath, perr))
	}
	_, commaSlash := assertExplainJSON(c, "gke,h200/b200")
	c.Check(commaSlash.ExactMatch, Equals, true)
	c.Check(commaSlash.MatchedSpecs, DeepEquals, []string{"gke", "a3-ultragpu-8g"})
	c.Assert(len(commaSlash.Notices), Equals, 1)

	// Punctuation-only tokens ("-", "/") are dropped and do not match hyphenated blueprint paths.
	_, dashErr := runExplainForTest("a - the")
	c.Assert(dashErr, NotNil)
	c.Check(strings.Contains(dashErr.Error(), "no valid spec keywords provided"), Equals, true)
	_, dashPrompt := assertExplainJSON(c, "Fine-tune Llama-3.1-70B - save checkpoints")
	c.Check(dashPrompt.MatchedSpecs, DeepEquals, []string{"ml-training", "checkpoints"})
	c.Check(slices.Contains(dashPrompt.MatchedSpecs, "-"), Equals, false)

	// Bounded keyword check avoids mid-word hits inside "diffusiongemma-26b-a4b".
	_, gemma2 := assertExplainJSON(c, "Fine-tune Gemma-2")
	c.Check(gemma2.ExactMatch, Equals, true)
	c.Check(gemma2.MatchedSpecs, DeepEquals, []string{"ml-training"})
	_, gemma26b := assertExplainJSON(c, "Fine-tune Gemma-26B")
	c.Check(gemma26b.ExactMatch, Equals, false)
	c.Check(len(gemma26b.MissingSpecs), Equals, 0)
	c.Check(gemma26b.MatchedSpecs, DeepEquals, []string{"ml-training"})
	c.Check(gemma26b.ModelSizeSpecs, DeepEquals, []string{"26b"})
	_, serveGemma26b := assertExplainJSON(c, "Serve Gemma-26B")
	c.Check(serveGemma26b.ExactMatch, Equals, false)
	c.Check(len(serveGemma26b.MissingSpecs), Equals, 0)
	c.Check(serveGemma26b.MatchedSpecs, DeepEquals, []string{"ml-inference"})
	c.Check(serveGemma26b.ModelSizeSpecs, DeepEquals, []string{"26b"})

	// Trailing/leading slashes in path-segment keywords stay unsplit; bare '/' rejected.
	_, trailingDir := assertExplainJSON(c, "gke", "examples/gke-a3-ultragpu/")
	c.Check(trailingDir.ExactMatch, Equals, true)
	c.Check(trailingDir.Blueprint.Path, Equals, "examples/gke-a3-ultragpu/gke-a3-ultragpu.yaml")
	c.Check(trailingDir.MatchedSpecs, DeepEquals, []string{"gke", "examples/gke-a3-ultragpu/"})
	c.Check(len(trailingDir.Notices), Equals, 0)
	c.Check(containsSlashPathSegment("examples/gke-a3-ultragpu/gke-a3-ultragpu.yaml", "/gke-a3-ultragpu"), Equals, true)
	c.Check(containsSlashPathSegment("examples/foo.yaml", "/"), Equals, false)
	c.Check(containsSlashPathSegment("examples/foo.yaml", "foo/"), Equals, false)
	c.Check(containsSlashPathSegment("examples/slurm-gke/slurm-gke.yaml", "gke/"), Equals, false)

	// JSON and YAML output + skill-agnostic sizing notice (no HTML escaping, proper omitempty).
	jsonOut, _ := assertExplainJSON(c, "Fine-tune Llama-3.1-70B")
	c.Check(strings.Contains(jsonOut, `'gcluster explain <scheduler> <accelerator>'`), Equals, true)
	c.Check(strings.Contains(jsonOut, `\u003c`), Equals, false)
	c.Check(strings.Contains(jsonOut, "cluster-blueprint-assistant"), Equals, false)

	yamlOut, err := runExplainYAMLForTest("Fine-tune Llama-3.1-70B")
	c.Assert(err, IsNil)
	var yamlRes ExplainSpecMatchResult
	c.Assert(yaml.Unmarshal([]byte(yamlOut), &yamlRes), IsNil)
	c.Check(yamlRes.ExactMatch, Equals, false)
	c.Check(len(yamlRes.MissingSpecs), Equals, 0)
	c.Check(yamlRes.ModelSizeSpecs, DeepEquals, []string{"70b"})
	c.Assert(len(yamlRes.Notices), Equals, 1)
	c.Check(strings.Contains(yamlRes.Notices[0], "350M = 0.35B"), Equals, true)
	c.Check(strings.Contains(yamlRes.Notices[0], "use total, not active"), Equals, true)
	c.Check(strings.Contains(yamlRes.Notices[0], "'gcluster explain <scheduler> <accelerator>'"), Equals, true)
	c.Check(strings.Contains(yamlRes.Notices[0], "cluster-blueprint-assistant"), Equals, false)

	yamlNoSize, err := runExplainYAMLForTest("slurm", "a3u", "lustre")
	c.Assert(err, IsNil)
	c.Check(strings.Contains(yamlNoSize, "model_size_specs:"), Equals, false)
	c.Check(strings.Contains(yamlNoSize, "notices:"), Equals, false)

	// Natural-language slash pairs with unknown non-hardware frameworks leave no missing specs; URLs emit no notices.
	_, ptLight := assertExplainJSON(c, "Train 32B PyTorch/Lightning on GKE")
	c.Check(ptLight.ExactMatch, Equals, false)
	c.Check(len(ptLight.MissingSpecs), Equals, 0)
	c.Assert(len(ptLight.Notices), Equals, 1) // sizing notice only, no slash notice
	for _, q := range []string{"gke JAX/Flax", "gke vLLM/Ray"} {
		_, r := assertExplainJSON(c, q)
		c.Check(r.ExactMatch, Equals, true, Commentf("query=%q", q))
		c.Check(len(r.Notices), Equals, 0, Commentf("query=%q", q))
	}
	_, urlRes := assertExplainJSON(c, "gke", "https://huggingface.co/meta-llama/Llama-3.1-70B")
	c.Check(len(urlRes.Notices), Equals, 0)
}

func (s *MySuite) TestExplainSizingCandidateAndCompoundRegressions(c *C) {
	_, cleanup := setupExplainTestFS(c)
	defer cleanup()

	// Non-gemma vLLM queries skip the diffusiongemma benchmark boost even without a size token.
	_, llamaVLLM := assertExplainJSON(c, "Serve Llama with vLLM")
	c.Check(llamaVLLM.ExactMatch, Equals, true)
	c.Check(llamaVLLM.Blueprint.Path, Not(Equals), "community/examples/gke-inference-benchmarks/g4-diffusiongemma-26b-a4b/blueprint.yaml")

	// Bounded keyword matching prevents mid-word hits ("set" != "nodeset"), and bare model versions are skipped.
	_, setRes := assertExplainJSON(c, "gke", "set")
	c.Check(setRes.ExactMatch, Equals, false)
	c.Assert(len(setRes.MissingSpecs), Equals, 1)
	c.Check(setRes.MissingSpecs[0].Spec, Equals, "set")
	_, llamaBase := assertExplainJSON(c, "Llama 70B")
	for _, q := range []string{"Llama 3 70B", "Llama 3.1 70B"} {
		_, r := assertExplainJSON(c, q)
		c.Check(r.ExactMatch, Equals, false, Commentf("q=%q", q))
		c.Check(r.MatchedSpecs, DeepEquals, []string{"ml-inference"}, Commentf("q=%q", q))
		c.Check(len(r.MissingSpecs), Equals, 0, Commentf("q=%q", q))
		c.Check(r.OtherExact, Equals, llamaBase.OtherExact, Commentf("q=%q", q))
	}

	// Longest-span alias merging avoids downgrading GB300 -> GB200, keeps embedded modules, and notes unknown hw/sched alternatives.
	_, gb300Alt := assertExplainJSON(c, "gke", "gke-a4x-max-bm/gke-a5x-bm")
	c.Check(gb300Alt.ExactMatch, Equals, true)
	c.Check(gb300Alt.Blueprint.Path, Equals, "examples/gke-a4x-max-bm/gke-a4x-max-bm.yaml")
	c.Check(slices.Contains(gb300Alt.MatchedSpecs, "a4x-maxgpu-4g-metal"), Equals, true)
	c.Assert(len(gb300Alt.Notices), Equals, 1)
	c.Check(strings.Contains(gb300Alt.Notices[0], "a5x-bm"), Equals, true)

	_, a3uAlt := assertExplainJSON(c, "gke", "a3-ultra-8g/b200")
	c.Check(a3uAlt.ExactMatch, Equals, true)
	c.Check(a3uAlt.Blueprint.Path, Equals, "examples/gke-a3-ultragpu/gke-a3-ultragpu.yaml")
	c.Assert(len(a3uAlt.Notices), Equals, 1)
	c.Check(strings.Contains(a3uAlt.Notices[0], "b200"), Equals, true)

	_, unkHWAlt := assertExplainJSON(c, "gke", "h999/b200")
	c.Check(unkHWAlt.ExactMatch, Equals, true)
	c.Check(unkHWAlt.Blueprint.Path, Equals, "examples/gke-a4/gke-a4.yaml")
	c.Assert(len(unkHWAlt.Notices), Equals, 1)
	c.Check(strings.Contains(unkHWAlt.Notices[0], `unrecognized alternative "h999"`), Equals, true)

	_, modAlt := assertExplainJSON(c, "slurm", "custom-image/lustre")
	hasCustomImage := slices.Contains(modAlt.MatchedSpecs, "custom-image") ||
		slices.ContainsFunc(modAlt.MissingSpecs, func(m ExplainMissingSpec) bool { return m.Spec == "custom-image" })
	c.Check(hasCustomImage, Equals, true)
	c.Check(slices.Contains(modAlt.MatchedSpecs, "managed-lustre"), Equals, true)

	// Concrete hardware keeps ExactMatch=true and omits the re-run explain ask from the sizing notice.
	_, h200Sized := assertExplainJSON(c, "gke", "h200", "70b")
	c.Check(h200Sized.ExactMatch, Equals, true)
	c.Check(h200Sized.ModelSizeSpecs, DeepEquals, []string{"70b"})
	c.Assert(len(h200Sized.Notices), Equals, 1)
	c.Check(strings.Contains(h200Sized.Notices[0], "re-run 'gcluster explain"), Equals, false)
	c.Check(strings.Contains(h200Sized.Notices[0], "Verify the estimate fits the requested hardware"), Equals, true)

	// Attached model-family versions (Qwen2.5, Gemma3) and backtick-wrapped tokens normalize cleanly.
	for _, tc := range []struct{ q, size string }{
		{"Qwen2.5-72B", "72b"},
		{"Qwen2.5-V4-72B", "72b"},
		{"Gemma3-27B", "27b"},
		{"`Llama-3.1-70B`", "70b"},
	} {
		_, r := assertExplainJSON(c, tc.q)
		c.Check(r.ExactMatch, Equals, false, Commentf("q=%q", tc.q))
		c.Check(r.MatchedSpecs, DeepEquals, []string{"ml-inference"}, Commentf("q=%q", tc.q))
		c.Check(r.ModelSizeSpecs, DeepEquals, []string{tc.size}, Commentf("q=%q", tc.q))
		c.Check(len(r.MissingSpecs), Equals, 0, Commentf("q=%q", tc.q))
	}
	_, ftQwen := assertExplainJSON(c, "Fine-tune Qwen2.5 72B")
	c.Check(ftQwen.MatchedSpecs, DeepEquals, []string{"ml-training"})
	c.Check(ftQwen.ModelSizeSpecs, DeepEquals, []string{"72b"})
}

type uncomparableTestBaseFS struct {
	sourcereader.BaseFS
	_ []int
}

func makeTempModuleFS(c *C, modNames ...string) sourcereader.BaseFS {
	root := c.MkDir()
	for _, name := range modNames {
		modDir := filepath.Join(root, "modules", "file-system", name)
		c.Assert(os.MkdirAll(modDir, 0o755), IsNil)
		c.Assert(os.WriteFile(filepath.Join(modDir, "main.tf"), []byte{}, 0o644), IsNil)
	}
	return os.DirFS(root).(sourcereader.BaseFS)
}

func (s *MySuite) TestExplainEmbeddedModuleCacheTracksModuleFS(c *C) {
	explainCacheMu.Lock()
	oldFS := sourcereader.ModuleFS
	oldKey := explainModFSCacheKey
	oldList := explainModListCache
	oldSet := explainModNameSetCache
	sourcereader.ModuleFS = nil
	explainModFSCacheKey = nil
	explainModListCache = nil
	explainModNameSetCache = nil
	explainCacheMu.Unlock()
	defer func() {
		explainCacheMu.Lock()
		sourcereader.ModuleFS = oldFS
		explainModFSCacheKey = oldKey
		explainModListCache = oldList
		explainModNameSetCache = oldSet
		explainCacheMu.Unlock()
	}()

	// Initial nil ModuleFS must return false without poisoning later lookups.
	c.Check(isEmbeddedModule("mod-alpha"), Equals, false)

	fs1 := makeTempModuleFS(c, "mod-alpha")
	sourcereader.ModuleFS = fs1
	c.Check(isEmbeddedModule("mod-alpha"), Equals, true)
	c.Check(isEmbeddedModule("mod-alpha"), Equals, true) // cached hit
	c.Check(isEmbeddedModule("mod-beta"), Equals, false)

	// Swapping ModuleFS refreshes the lookup set instead of serving stale entries.
	fs2 := makeTempModuleFS(c, "mod-beta")
	sourcereader.ModuleFS = fs2
	c.Check(isEmbeddedModule("mod-alpha"), Equals, false)
	c.Check(isEmbeddedModule("mod-beta"), Equals, true)

	// Swapping to an empty FS or nil must not return the previous FS cache.
	sourcereader.ModuleFS = makeTempModuleFS(c)
	c.Check(isEmbeddedModule("mod-beta"), Equals, false)
	sourcereader.ModuleFS = nil
	c.Check(isEmbeddedModule("mod-beta"), Equals, false)

	// Uncomparable BaseFS implementations rescan safely without panicking.
	sourcereader.ModuleFS = uncomparableTestBaseFS{BaseFS: fs1}
	c.Check(isEmbeddedModule("mod-alpha"), Equals, true)
	c.Check(isEmbeddedModule("mod-beta"), Equals, false)
}

func (s *MySuite) TestExplainSlashKeywordMatchingBoundaries(c *C) {
	_, cleanup := setupExplainTestFS(c)
	defer cleanup()

	cases := []struct {
		args        []string
		wantExact   bool
		wantPrefix  string
		wantMatched []string
		wantMissing []string
		wantNotices int
	}{
		{
			args:        []string{"gke", "examples/gke-a3-ultragpu/"},
			wantExact:   true,
			wantPrefix:  "examples/gke-a3-ultragpu/gke-a3-ultragpu.yaml",
			wantMatched: []string{"gke", "examples/gke-a3-ultragpu/"},
		},
		{
			args:        []string{"gke", "examples/gke-consumption-options/"},
			wantExact:   true,
			wantPrefix:  "examples/gke-consumption-options/",
			wantMatched: []string{"gke", "examples/gke-consumption-options/"},
		},
		{
			args:        []string{"gke", "/gke-a3-ultragpu"},
			wantExact:   true,
			wantPrefix:  "examples/gke-a3-ultragpu/gke-a3-ultragpu.yaml",
			wantMatched: []string{"gke", "/gke-a3-ultragpu"},
		},
		{
			args:        []string{"gke", "Examples/GKE-A3-UltraGPU/"},
			wantExact:   true,
			wantPrefix:  "examples/gke-a3-ultragpu/gke-a3-ultragpu.yaml",
			wantMatched: []string{"gke", "examples/gke-a3-ultragpu/"},
		},
		{
			args:        []string{"gke", "examples/gke-a3-ultragpu/gke-a3-ultragpu.yaml"},
			wantExact:   true,
			wantPrefix:  "examples/gke-a3-ultragpu/gke-a3-ultragpu.yaml",
			wantMatched: []string{"gke", "examples/gke-a3-ultragpu/gke-a3-ultragpu.yaml"},
		},
		{
			args:        []string{"`gke`", "`examples/gke-a3-ultragpu/`"},
			wantExact:   true,
			wantPrefix:  "examples/gke-a3-ultragpu/gke-a3-ultragpu.yaml",
			wantMatched: []string{"gke", "examples/gke-a3-ultragpu/"},
		},
		{
			args:        []string{"slurm", "modules/file-system/managed-lustre"},
			wantExact:   true,
			wantMatched: []string{"slurm", "modules/file-system/managed-lustre"},
		},
		{
			args:        []string{"slinky", "slurm-gke/"},
			wantExact:   true,
			wantPrefix:  "community/examples/slurm-gke/slurm-gke.yaml",
			wantMatched: []string{"slurm-on-gke (slinky)", "slurm-gke/"},
		},
		{
			args:        []string{"gke", "slurm-gke/"},
			wantExact:   false,
			wantMatched: []string{"gke"},
			wantMissing: []string{"slurm-gke/"},
		},
		{
			args:        []string{"gke", "h200/"},
			wantExact:   true,
			wantPrefix:  "examples/gke-a3-ultragpu/gke-a3-ultragpu.yaml",
			wantMatched: []string{"gke", "a3-ultragpu-8g"},
		},
	}
	for _, tc := range cases {
		_, res := assertExplainJSON(c, tc.args...)
		c.Check(res.ExactMatch, Equals, tc.wantExact, Commentf("args=%v", tc.args))
		c.Check(strings.HasPrefix(res.Blueprint.Path, tc.wantPrefix), Equals, true, Commentf("args=%v got=%q", tc.args, res.Blueprint.Path))
		c.Check(res.MatchedSpecs, DeepEquals, tc.wantMatched, Commentf("args=%v", tc.args))
		var gotMissing []string
		for _, m := range res.MissingSpecs {
			gotMissing = append(gotMissing, m.Spec)
		}
		c.Check(gotMissing, DeepEquals, tc.wantMissing, Commentf("args=%v", tc.args))
		c.Check(len(res.Notices), Equals, tc.wantNotices, Commentf("args=%v notices=%v", tc.args, res.Notices))
	}

	// Conflicting slash alternatives still split instead of crossing segment boundaries.
	_, schedAlt := assertExplainJSON(c, "gke", "gke/slurm")
	c.Check(schedAlt.ExactMatch, Equals, true)
	c.Check(schedAlt.MatchedSpecs, DeepEquals, []string{"gke"})
	c.Assert(len(schedAlt.Notices), Equals, 1)
	c.Check(strings.Contains(schedAlt.Notices[0], "slurm"), Equals, true)
}

func (s *MySuite) TestExplainCommitBoundaryAssertions(c *C) {
	_, cleanup := setupExplainTestFS(c)
	defer cleanup()

	// Reverse slash alias order keeps the first longest hardware span without downgrade.
	_, vr200Alt := assertExplainJSON(c, "gke", "gke-a5x-bm/gke-a4x-max-bm")
	c.Check(vr200Alt.ExactMatch, Equals, true)
	c.Check(slices.Contains(vr200Alt.MatchedSpecs, "a5x-highgpu-4g-metal"), Equals, true)
	c.Assert(len(vr200Alt.Notices), Equals, 1)
	c.Check(strings.Contains(vr200Alt.Notices[0], "a4x-max-bm"), Equals, true)

	_, tpuAlt := assertExplainJSON(c, "gke", "tpu-v6e-slice/h200")
	c.Check(tpuAlt.ExactMatch, Equals, true)
	c.Check(tpuAlt.MatchedSpecs, DeepEquals, []string{"gke", "tpu-v6e"})
	c.Assert(len(tpuAlt.Notices), Equals, 1)
	c.Check(strings.Contains(tpuAlt.Notices[0], "h200"), Equals, true)

	// Generic hardware with a size token stays a candidate and asks to re-run with specific hardware.
	for _, args := range [][]string{{"gke", "gpu", "70b"}, {"gke", "tpu", "32b"}} {
		_, r := assertExplainJSON(c, args...)
		c.Check(r.ExactMatch, Equals, false, Commentf("args=%v", args))
		c.Check(len(r.MissingSpecs), Equals, 0, Commentf("args=%v", args))
		c.Assert(len(r.Notices), Equals, 1, Commentf("args=%v", args))
		c.Check(strings.Contains(r.Notices[0], "re-run 'gcluster explain"), Equals, true, Commentf("args=%v", args))
	}

	// Non-version standalone numbers remain missing; Gemma/Qwen bare versions are skipped.
	_, numRes := assertExplainJSON(c, "gke", "999")
	c.Check(numRes.ExactMatch, Equals, false)
	c.Assert(len(numRes.MissingSpecs), Equals, 1)
	c.Check(numRes.MissingSpecs[0].Spec, Equals, "999")

	for _, tc := range []struct{ q, size string }{
		{"Qwen 2.5 72B", "72b"},
		{"Gemma 3 27B", "27b"},
	} {
		_, r := assertExplainJSON(c, tc.q)
		c.Check(r.ExactMatch, Equals, false, Commentf("q=%q", tc.q))
		c.Check(r.MatchedSpecs, DeepEquals, []string{"ml-inference"}, Commentf("q=%q", tc.q))
		c.Check(r.ModelSizeSpecs, DeepEquals, []string{tc.size}, Commentf("q=%q", tc.q))
		c.Check(len(r.MissingSpecs), Equals, 0, Commentf("q=%q", tc.q))
	}

	// Attached model version normalization preserves trailing concrete hardware aliases.
	_, qwenA4 := assertExplainJSON(c, "Qwen2.5-72B-A4")
	c.Check(qwenA4.ExactMatch, Equals, true)
	c.Check(slices.Contains(qwenA4.MatchedSpecs, "a4-highgpu-8g"), Equals, true)
	c.Check(qwenA4.ModelSizeSpecs, DeepEquals, []string{"72b"})

	// Unsized Gemma/vLLM and exact DiffusionGemma name keep benchmark matching intact.
	const gemmaBench = "community/examples/gke-inference-benchmarks/g4-diffusiongemma-26b-a4b/blueprint.yaml"
	for _, q := range []string{"Serve Gemma with vLLM", "Serve Gemma3 with vLLM", "gke vllm", "gke gemma"} {
		_, r := assertExplainJSON(c, q)
		c.Check(r.ExactMatch, Equals, true, Commentf("q=%q", q))
		c.Check(r.Blueprint.Path, Equals, gemmaBench, Commentf("q=%q", q))
	}
	_, diffGemma := assertExplainJSON(c, "DiffusionGemma-26B-A4B")
	c.Check(diffGemma.ExactMatch, Equals, true)
	c.Check(diffGemma.Blueprint.Path, Equals, gemmaBench)
	c.Check(len(diffGemma.ModelSizeSpecs), Equals, 0)
	c.Check(len(diffGemma.Notices), Equals, 0)

	// Unsized candidate rendering uses candidate heading, keeps OtherExact, and omits Missing Spec.
	_, deepseek := assertExplainJSON(c, "Serve DeepSeek-R1-671B with vLLM")
	c.Check(deepseek.ExactMatch, Equals, false)
	c.Check(deepseek.OtherExact > 0, Equals, true)
	c.Check(len(deepseek.MissingSpecs), Equals, 0)
	var rendered bytes.Buffer
	printExplainSpecMatchText(&rendered, deepseek)
	out := rendered.String()
	c.Check(strings.Contains(out, "Candidate Blueprint (needs hardware sizing)"), Equals, true)
	c.Check(strings.Contains(out, "Missing Spec"), Equals, false)

	// Mid-word fragments stay unmatched; exact bounded keyword tokens match.
	for _, frag := range []string{"ult", "amp"} {
		_, r := assertExplainJSON(c, "gke", frag)
		c.Check(r.ExactMatch, Equals, false, Commentf("frag=%q", frag))
		c.Assert(len(r.MissingSpecs), Equals, 1, Commentf("frag=%q", frag))
		c.Check(r.MissingSpecs[0].Spec, Equals, frag, Commentf("frag=%q", frag))
	}
	_, bounded := assertExplainJSON(c, "slurm", "c2-standard-60")
	c.Check(bounded.ExactMatch, Equals, true)
	c.Check(len(bounded.Notices), Equals, 0)
}
