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

package modulereader

import (
	"embed"
	"hpc-toolkit/pkg/sourcereader"
	"os"
	"path/filepath"
	"testing"

	"github.com/hashicorp/go-getter"
	"github.com/hashicorp/terraform-config-inspect/tfconfig"
	"github.com/zclconf/go-cty/cty"
	. "gopkg.in/check.v1"
	"gopkg.in/yaml.v3"
)

const (
	pkrKindString = "packer"
	tfKindString  = "terraform"
)

//go:embed modules
var testModuleFS embed.FS

type MySuite struct {
	tmpModuleDir string
	terraformDir string
	packerDir    string
}

func (s *MySuite) SetUpSuite(c *C) {
	var err error
	s.tmpModuleDir = c.MkDir()
	sourcereader.ModuleFS = testModuleFS
	rdr := sourcereader.EmbeddedSourceReader{}
	if err = rdr.CopyDir("modules", s.tmpModuleDir); err != nil {
		c.Fatal(err)
	}

	s.terraformDir = filepath.Join(s.tmpModuleDir, "test_role", "test_module")
	s.packerDir = filepath.Join(s.tmpModuleDir, "imaginarium", "zebra")
}

type zeroSuite struct{}

var _ = []any{ // initialize suites
	Suite(&MySuite{}),
	Suite(&zeroSuite{})}

func Test(t *testing.T) {
	TestingT(t)
}

func (s *zeroSuite) TestGetOutputsAsMap(c *C) {
	{ // Simple: empty outputs
		got := ModuleInfo{}.GetOutputsAsMap()
		c.Check(got, HasLen, 0)
	}

	{
		oi := OutputInfo{Name: "zebra", Description: "stripes"}
		mi := ModuleInfo{Outputs: []OutputInfo{oi}}
		got := mi.GetOutputsAsMap()
		c.Check(got, DeepEquals, map[string]OutputInfo{"zebra": oi})
	}
}

func (s *zeroSuite) TestFactory(c *C) {
	c.Check(Factory(pkrKindString), FitsTypeOf, PackerReader{})
	c.Check(Factory(tfKindString), FitsTypeOf, TFReader{})
}

func (s *MySuite) TestGetModuleInfo_Embedded(c *C) {
	{ // Success
		mi, err := GetModuleInfo("modules/test_role/test_module", tfKindString)
		c.Assert(err, IsNil)
		c.Check(mi, DeepEquals, ModuleInfo{
			Inputs: []VarInfo{{
				Name:        "test_variable",
				Type:        cty.String,
				Description: "This is just a test",
				Required:    true}},
			Outputs: []OutputInfo{{
				Name:        "test_output",
				Description: "This is just a test",
				Sensitive:   false}},
			Metadata: Metadata{
				Spec: MetadataSpec{
					Requirements: MetadataRequirements{
						Services: []string{
							"room.service.vip",
							"protection.service.GCPD",
						}}},
				Ghpc: MetadataGhpc{InjectModuleId: "test_variable"}}})
	}

	{ // Invalid: No embedded modules
		_, err := GetModuleInfo("modules/does/not/exist", tfKindString)
		c.Check(err, ErrorMatches, "failed to get info using tfconfig for terraform module at .*")
	}

	{ // Invalid: Unsupported source
		_, err := GetModuleInfo("wut::hpc-toolkit/modules", tfKindString)
		c.Check(err, NotNil)
	}
}

func (s *zeroSuite) TestGetModuleInfo_Git(c *C) {

	// Invalid git repository - path does not exists
	badGitRepo := "github.com:not/exist.git"
	_, err := GetModuleInfo(badGitRepo, tfKindString)
	c.Check(err, NotNil)

	// Invalid: Unsupported Module Source
	badSource := "gcs::https://www.googleapis.com/storage/v1/GoogleCloudPlatform/hpc-toolkit/modules"
	_, err = GetModuleInfo(badSource, tfKindString)
	c.Check(err, NotNil)
}

func (s *zeroSuite) TestSourceDirSubdir(c *C) {
	var table = []struct {
		remoteSource    string
		expectedPkgAddr string
	}{
		{"github.com/GoogleCloudPlatform/cluster-toolkit//modules/compute/vm-instance?ref=v1.15.0&depth=1", "github.com/GoogleCloudPlatform/cluster-toolkit?ref=v1.15.0&depth=1"},
		{"github.com/GoogleCloudPlatform/cluster-toolkit//modules/compute/vm-instance?ref=v1.39.0&depth=1", "github.com/GoogleCloudPlatform/cluster-toolkit?ref=v1.39.0&depth=1"},
		{"github.com/GoogleCloudPlatform/cluster-toolkit//community/modules/file-system/cloud-storage-bucket?ref=v1.15.0&depth=1", "github.com/GoogleCloudPlatform/cluster-toolkit?ref=v1.15.0&depth=1"},
	}

	for _, entry := range table {
		pkgAddr, _ := getter.SourceDirSubdir(entry.remoteSource)
		c.Check(pkgAddr, Equals, entry.expectedPkgAddr)
	}
}

func (s *MySuite) TestGetModuleInfo_Local(c *C) {
	{ // Success
		mi, err := GetModuleInfo(s.terraformDir, tfKindString)
		c.Assert(err, IsNil)
		c.Check(mi, DeepEquals, ModuleInfo{
			Inputs: []VarInfo{{
				Name:        "test_variable",
				Type:        cty.String,
				Description: "This is just a test",
				Required:    true}},
			Outputs: []OutputInfo{{
				Name:        "test_output",
				Description: "This is just a test",
				Sensitive:   false}},

			Metadata: Metadata{
				Spec: MetadataSpec{
					Requirements: MetadataRequirements{
						Services: []string{
							"room.service.vip",
							"protection.service.GCPD",
						}}},
				Ghpc: MetadataGhpc{InjectModuleId: "test_variable"},
			}})
	}

	{ // Invalid source path - path does not exists
		_, err := GetModuleInfo("./not/a/real/path", tfKindString)
		c.Assert(err, ErrorMatches, "failed to get info using tfconfig for terraform module at .*")
	}

	{ // Invalid: Unsupported Module Source
		_, err := GetModuleInfo("wut:://hpc-toolkit/modules", tfKindString)
		c.Assert(err, NotNil)
	}
}

func (s *MySuite) TestGetHCLInfo(c *C) {
	// Invalid source path - path does not exists
	fakePath := "./not/a/real/path"
	_, err := getHCLInfo(fakePath)
	c.Assert(err, ErrorMatches, "source to module does not exist: .*")
	// Invalid source path - points to a file
	pathToFile := filepath.Join(s.terraformDir, "main.tf")
	_, err = getHCLInfo(pathToFile)
	c.Assert(err, ErrorMatches, "source of module must be a directory: .*")

	// Invalid source path - points to directory with no .tf files
	pathToEmptyDir := filepath.Join(s.packerDir, "emptyDir")
	if err := os.Mkdir(pathToEmptyDir, 0755); err != nil {
		c.Fatal("TestGetHCLInfo: Failed to create test directory.")
	}
	_, err = getHCLInfo(pathToEmptyDir)
	c.Assert(err, ErrorMatches, "source is not a terraform module: .*")
}

func (s *zeroSuite) TestGetHCLInfo_SensitiveOutput(c *C) {
	modDir := c.MkDir()
	hcl := `
output "secret_out" {
  description = "sensitive output"
  value       = "s"
  sensitive   = true
}

output "explicit_plain" {
  value     = "p"
  sensitive = false
}

output "default_plain" {
  value = "d"
}
`
	c.Assert(os.WriteFile(filepath.Join(modDir, "outputs.tf"), []byte(hcl), 0644), IsNil)

	mi, err := getHCLInfo(modDir)
	c.Assert(err, IsNil)
	outs := mi.GetOutputsAsMap()
	c.Assert(outs, HasLen, 3)
	c.Check(outs["secret_out"], DeepEquals, OutputInfo{Name: "secret_out", Description: "sensitive output", Sensitive: true})
	c.Check(outs["explicit_plain"], DeepEquals, OutputInfo{Name: "explicit_plain", Sensitive: false})
	c.Check(outs["default_plain"], DeepEquals, OutputInfo{Name: "default_plain", Sensitive: false})
}

func (s *MySuite) TestGetInfo_TFReder(c *C) {
	reader := NewTFReader()
	info, err := reader.GetInfo(s.terraformDir)
	c.Assert(err, IsNil)
	c.Check(info, DeepEquals, ModuleInfo{
		Inputs:  []VarInfo{{Name: "test_variable", Type: cty.String, Description: "This is just a test", Required: true}},
		Outputs: []OutputInfo{{Name: "test_output", Description: "This is just a test"}},
	})
}

func (s *MySuite) TestGetInfo_EmbeddedWindowsBackslashes(c *C) {
	reader := NewTFReader()
	info, err := reader.GetInfo(`modules\test_role\test_module`)
	c.Assert(err, IsNil)
	c.Check(info, DeepEquals, ModuleInfo{
		Inputs:  []VarInfo{{Name: "test_variable", Type: cty.String, Description: "This is just a test", Required: true}},
		Outputs: []OutputInfo{{Name: "test_output", Description: "This is just a test"}},
	})
}

func (s *MySuite) TestSlashWrapFS_Backslashes(c *C) {
	wrapFS := slashWrapFS{tfconfig.WrapFS(sourcereader.ModuleFS)}
	data, err := wrapFS.ReadFile(`modules\test_role\test_module\main.tf`)
	c.Assert(err, IsNil)
	c.Assert(len(data) > 0, Equals, true)

	entries, err := wrapFS.ReadDir(`modules\test_role\test_module`)
	c.Assert(err, IsNil)
	c.Assert(len(entries) > 0, Equals, true)
}

func (s *MySuite) TestGetInfo_PackerReader(c *C) {
	reader := NewPackerReader()
	exp := ModuleInfo{
		Inputs: []VarInfo{{
			Name:        "test_variable",
			Type:        cty.String,
			Description: "This is just a test",
			Required:    true}}}

	{ // Didn't already exist, succeeds
		info, err := reader.GetInfo(s.packerDir)
		c.Assert(err, IsNil)
		c.Check(info, DeepEquals, exp)
	}

	{ // Already exists, succeeds
		info, err := reader.GetInfo(s.packerDir)
		c.Assert(err, IsNil)
		c.Check(info, DeepEquals, exp)
	}
}

func (s *zeroSuite) TestGetInfo_MetaReader(c *C) {
	// Not implemented, expect that error
	reader := MetaReader{}
	_, err := reader.GetInfo("")
	expErr := "meta GetInfo not implemented: .*"
	c.Assert(err, ErrorMatches, expErr)
}

// module outputs can be specified as a simple string for the output name or as
// a YAML mapping of name/description/sensitive (str,str,bool)
func (s *zeroSuite) TestUnmarshalOutputInfo(c *C) {
	var oinfo OutputInfo
	var y string

	y = "foo"
	c.Check(yaml.Unmarshal([]byte(y), &oinfo), IsNil)
	c.Check(oinfo, DeepEquals, OutputInfo{Name: "foo", Description: "", Sensitive: false})

	y = "{ name: foo }"
	c.Check(yaml.Unmarshal([]byte(y), &oinfo), IsNil)
	c.Check(oinfo, DeepEquals, OutputInfo{Name: "foo", Description: "", Sensitive: false})

	y = "{ name: foo, description: bar }"
	c.Check(yaml.Unmarshal([]byte(y), &oinfo), IsNil)
	c.Check(oinfo, DeepEquals, OutputInfo{Name: "foo", Description: "bar", Sensitive: false})

	y = "{ name: foo, description: bar, sensitive: true }"
	c.Check(yaml.Unmarshal([]byte(y), &oinfo), IsNil)
	c.Check(oinfo, DeepEquals, OutputInfo{Name: "foo", Description: "bar", Sensitive: true})

	// extra key should generate error
	y = "{ name: foo, description: bar, sensitive: true, extrakey: extraval }"
	c.Check(yaml.Unmarshal([]byte(y), &oinfo), NotNil)

	// missing required key name should generate error
	y = "{ description: bar, sensitive: true }"
	c.Check(yaml.Unmarshal([]byte(y), &oinfo), NotNil)

	// should not ummarshal a sequence
	y = "[ foo ]"
	c.Check(yaml.Unmarshal([]byte(y), &oinfo), NotNil)

	// should not ummarshal an object with non-boolean sensitive type
	y = "{ name: foo, description: bar, sensitive: contingent }"
	c.Check(yaml.Unmarshal([]byte(y), &oinfo), NotNil)
}

func (s *zeroSuite) TestLegacyMetadata(c *C) { // dummy test for sake of coverage
	mi := legacyMetadata("modules/arbuz/velikan")
	c.Check(mi.Spec.Requirements.Services, DeepEquals, []string{})
}
