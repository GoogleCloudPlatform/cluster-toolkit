// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package tests

import (
	"bytes"
	"crypto/md5"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/ext/tryfunc"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"
	"github.com/zclconf/go-cty/cty/function/stdlib"
)

// Tests of the Open Cluster Scheduler modules. They need no cloud project
// and no terraform binary: the HCL of the modules is parsed and evaluated
// directly, and the functions of the boot scripts run in a local bash.

const (
	ocsQmasterDir = "../community/modules/scheduler/ocs-qmaster"
	ocsExecdDir   = "../community/modules/compute/ocs-execd"
)

// ocsBoolFold implements Terraform's alltrue() and anytrue(), which the cty
// standard library does not have.
func ocsBoolFold(all bool) function.Function {
	return function.New(&function.Spec{
		Params: []function.Parameter{{Name: "list", Type: cty.DynamicPseudoType}},
		Type:   function.StaticReturnType(cty.Bool),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			result := all
			for it := args[0].ElementIterator(); it.Next(); {
				_, v := it.Element()
				if v.True() != all {
					result = !all
				}
			}
			return cty.BoolVal(result), nil
		},
	})
}

// ocsStartsWith implements Terraform's startswith().
var ocsStartsWith = function.New(&function.Spec{
	Params: []function.Parameter{{Name: "str", Type: cty.String}, {Name: "prefix", Type: cty.String}},
	Type:   function.StaticReturnType(cty.Bool),
	Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
		return cty.BoolVal(strings.HasPrefix(args[0].AsString(), args[1].AsString())), nil
	},
})

func ocsEvalContext(vars map[string]cty.Value) *hcl.EvalContext {
	return &hcl.EvalContext{
		Variables: map[string]cty.Value{"var": cty.ObjectVal(vars)},
		Functions: map[string]function.Function{
			"can":        tryfunc.CanFunc,
			"regex":      stdlib.RegexFunc,
			"contains":   stdlib.ContainsFunc,
			"floor":      stdlib.FloorFunc,
			"trimsuffix": stdlib.TrimSuffixFunc,
			"alltrue":    ocsBoolFold(true),
			"anytrue":    ocsBoolFold(false),
			"startswith": ocsStartsWith,
		},
	}
}

// ocsValidate evaluates every validation block of a variable and reports
// whether the value is accepted.
func ocsValidate(t *testing.T, moduleDir, name string, value cty.Value) bool {
	t.Helper()
	body := parseHCLFile(t, filepath.Join(moduleDir, "variables.tf"))
	rules := extractValidations(t, body, name)
	if len(rules) == 0 {
		t.Fatalf("variable %q of %s has no validation", name, moduleDir)
	}
	ctx := ocsEvalContext(map[string]cty.Value{name: value})
	for _, rule := range rules {
		if !evalExpr(t, rule.condition, ctx).True() {
			return false
		}
	}
	return true
}

func ocsStrings(values ...string) cty.Value {
	if len(values) == 0 {
		return cty.ListValEmpty(cty.String)
	}
	list := make([]cty.Value, len(values))
	for i, v := range values {
		list[i] = cty.StringVal(v)
	}
	return cty.ListVal(list)
}

func TestOCSModuleFilesParse(t *testing.T) {
	for _, dir := range []string{ocsQmasterDir, ocsExecdDir} {
		for _, file := range []string{"main.tf", "variables.tf", "outputs.tf", "versions.tf"} {
			parseHCLFile(t, filepath.Join(dir, file))
		}
	}
}

// Every value that Terraform writes into a root boot script must be
// validated, so that no setting can inject shell code.
func TestOCSVariableValidations(t *testing.T) {
	null := cty.NullVal(cty.String)
	cases := []struct {
		dir, name string
		accept    []cty.Value
		reject    []cty.Value
	}{
		{ocsQmasterDir, "sge_root",
			[]cty.Value{cty.StringVal("/opt/ocs"), cty.StringVal("/home/ocs"), cty.StringVal("/shared/apps/gcs-9.1"),
				cty.StringVal("/home/.ocs"), cty.StringVal("/home/ocs..old")},
			[]cty.Value{cty.StringVal("/"), cty.StringVal("opt/ocs"), cty.StringVal("/opt/ocs/"), cty.StringVal("/opt/o cs"),
				cty.StringVal("/opt/$(id)"), cty.StringVal("/opt/ocs\"; rm -rf /; \""), cty.StringVal("/opt/`id`"),
				// These name the file system itself or its parent, whose owner
				// the boot script would change.
				cty.StringVal("/home/."), cty.StringVal("/home/.."), cty.StringVal("/home/../etc"), cty.StringVal("/./home/ocs")}},
		{ocsExecdDir, "sge_root",
			[]cty.Value{cty.StringVal("/opt/ocs")},
			[]cty.Value{cty.StringVal(""), cty.StringVal("/opt/$HOME"), cty.StringVal("/home/..")}},
		{ocsQmasterDir, "scheduler_version",
			[]cty.Value{cty.StringVal("9.1.7"), cty.StringVal("9.1.8"), cty.StringVal("9.1.10"), cty.StringVal("9.2.0"),
				cty.StringVal("9.10.0"), cty.StringVal("10.0.0")},
			[]cty.Value{cty.StringVal("9.1.6"), cty.StringVal("9.0.12"), cty.StringVal("8.9.9"), cty.StringVal("9.1"),
				cty.StringVal("latest"), cty.StringVal("9.1.8; id"), cty.StringVal("9.1.8-rc1")}},
		{ocsQmasterDir, "packages_uri",
			[]cty.Value{null, cty.StringVal("gs://my-bucket"), cty.StringVal("gs://my-bucket/gridware/9.1.7")},
			[]cty.Value{cty.StringVal("gs://my-bucket/"), cty.StringVal("https://example.com/x"), cty.StringVal("gs://b/$(id)"),
				cty.StringVal("gs://b/a b"), cty.StringVal("")}},
		{ocsQmasterDir, "extra_packages",
			[]cty.Value{ocsStrings(), ocsStrings("slurm-shim"), ocsStrings("arco", "drmaaj")},
			[]cty.Value{ocsStrings("slurm shim"), ocsStrings("ok", "../etc"), ocsStrings("a;b"), ocsStrings("")}},
		{ocsQmasterDir, "exec_host_cidr",
			[]cty.Value{null, cty.StringVal("10.0.0.0/20"), cty.StringVal("192.168.1.0/24"), cty.StringVal("10.0.0.0/8"),
				cty.StringVal("10.1.2.3/32")},
			[]cty.Value{cty.StringVal("10.0.0.0"), cty.StringVal("10.0.0.0/20,10.1.0.0/20"), cty.StringVal("fd20::/48"),
				cty.StringVal("10.0.0.0/20;gpu-*"), cty.StringVal("10.0.0.0/20 "),
				// Everything, or no network at all, must not be allowed to join.
				cty.StringVal("0.0.0.0/0"), cty.StringVal("10.0.0.0/7"), cty.StringVal("300.1.1.0/24"), cty.StringVal("10.0.0.0/33")}},
		{ocsQmasterDir, "subnetwork_address",
			[]cty.Value{cty.StringVal("10.0.0.0/20")},
			[]cty.Value{cty.StringVal("$(id)/20"), cty.StringVal("0.0.0.0/0"), null}},
		{ocsQmasterDir, "deployment_name",
			// 38 characters: the bucket of the startup scripts adds 25.
			[]cty.Value{cty.StringVal("hpc-ocs"), cty.StringVal("a"), cty.StringVal("a" + strings.Repeat("b", 37))},
			[]cty.Value{cty.StringVal("Hpc"), cty.StringVal("hpc_ocs"), cty.StringVal("hpc-"), cty.StringVal("9hpc"),
				cty.StringVal("a" + strings.Repeat("b", 38)), cty.StringVal("hpc\"; id; \"")}},
		{ocsExecdDir, "deployment_name",
			[]cty.Value{cty.StringVal("hpc-ocs"), cty.StringVal("a" + strings.Repeat("b", 37))},
			[]cty.Value{cty.StringVal("a" + strings.Repeat("b", 38)), cty.StringVal("hpc_ocs")}},
		{ocsExecdDir, "subnetwork_address",
			[]cty.Value{cty.StringVal("10.0.0.0/20")},
			[]cty.Value{cty.StringVal("10.0.0.0/20\""), cty.StringVal("0.0.0.0/0")}},
		{ocsQmasterDir, "auto_remove_hosts_after",
			[]cty.Value{cty.StringVal("0"), cty.StringVal("600"), cty.StringVal("00:10:00"), cty.StringVal("1:00:00")},
			[]cty.Value{cty.StringVal("10m"), cty.StringVal("00:10"), cty.StringVal("600,X=1"), cty.StringVal(""),
				cty.StringVal("00:60:00"), cty.StringVal("1:00:99")}},
		{ocsQmasterDir, "reschedule_unknown_after",
			[]cty.Value{cty.StringVal("00:00:00"), cty.StringVal("00:05:00"), cty.StringVal("1:30:00")},
			[]cty.Value{cty.StringVal("300"), cty.StringVal("00:05"), cty.StringVal("00:61:00"),
				cty.StringVal("00:05:00\nX 1"), cty.StringVal("")}},
		{ocsQmasterDir, "max_unheard",
			[]cty.Value{cty.StringVal("00:01:00"), cty.StringVal("00:02:00"), cty.StringVal("1:00:00")},
			[]cty.Value{cty.StringVal("00:00:40"), cty.StringVal("120"), cty.StringVal("00:00:00"),
				cty.StringVal("00:02:00\nX 1"), cty.StringVal("")}},
		{ocsExecdDir, "name_prefix",
			[]cty.Value{null, cty.StringVal("hpc-ocs-ex"), cty.StringVal("gpu")},
			[]cty.Value{cty.StringVal("Exec"), cty.StringVal("exec-"), cty.StringVal("9exec"), cty.StringVal("a_b")}},
		{ocsExecdDir, "target_size",
			[]cty.Value{cty.NumberIntVal(0), cty.NumberIntVal(2), cty.NumberIntVal(500)},
			[]cty.Value{cty.NumberIntVal(-1), cty.NumberFloatVal(1.5)}},
		{ocsQmasterDir, "enable_oslogin",
			[]cty.Value{cty.StringVal("ENABLE"), cty.StringVal("DISABLE"), cty.StringVal("INHERIT")},
			[]cty.Value{cty.StringVal("true"), null}},
		{ocsQmasterDir, "instance_image",
			ocsInstanceImagesAccepted(),
			ocsInstanceImagesRejected()},
		{ocsExecdDir, "instance_image",
			ocsInstanceImagesAccepted(),
			ocsInstanceImagesRejected()},
	}
	for _, tc := range cases {
		for _, value := range tc.accept {
			if !ocsValidate(t, tc.dir, tc.name, value) {
				t.Errorf("%s: %s = %#v must be accepted", filepath.Base(tc.dir), tc.name, value)
			}
		}
		for _, value := range tc.reject {
			if ocsValidate(t, tc.dir, tc.name, value) {
				t.Errorf("%s: %s = %#v must be rejected", filepath.Base(tc.dir), tc.name, value)
			}
		}
	}
}

func ocsInstanceImage(project, family cty.Value) cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"project": project,
		"family":  family,
	})
}

func ocsInstanceImagesAccepted() []cty.Value {
	return []cty.Value{
		ocsInstanceImage(cty.StringVal("rocky-linux-cloud"), cty.StringVal("rocky-linux-9-optimized-gcp")),
		ocsInstanceImage(cty.StringVal("my-project-123"), cty.StringVal("rhel-9")),
		ocsInstanceImage(cty.StringVal("google.com:my-project"), cty.StringVal("custom-ocs-9")),
		ocsInstanceImage(cty.StringVal("123456789012"), cty.StringVal("a")),
	}
}

func ocsInstanceImagesRejected() []cty.Value {
	nullStr := cty.NullVal(cty.String)
	imgType := cty.Object(map[string]cty.Type{"project": cty.String, "family": cty.String})
	return []cty.Value{
		cty.NullVal(imgType),
		ocsInstanceImage(nullStr, cty.StringVal("rocky-linux-9-optimized-gcp")),
		ocsInstanceImage(cty.StringVal("rocky-linux-cloud"), nullStr),
		ocsInstanceImage(cty.StringVal(""), cty.StringVal("rocky-linux-9-optimized-gcp")),
		ocsInstanceImage(cty.StringVal("rocky-linux-cloud"), cty.StringVal("")),
		ocsInstanceImage(cty.StringVal("projects/rocky-linux-cloud"), cty.StringVal("rocky-linux-9-optimized-gcp")),
		ocsInstanceImage(cty.StringVal("rocky-linux-cloud"), cty.StringVal("family/rocky-linux-9-optimized-gcp")),
		ocsInstanceImage(cty.StringVal("rocky-linux-cloud"), cty.StringVal("rocky-linux-cloud/rocky-linux-9-optimized-gcp")),
		ocsInstanceImage(cty.StringVal("Rocky-Linux-Cloud"), cty.StringVal("rocky-linux-9-optimized-gcp")),
		ocsInstanceImage(cty.StringVal("-bad-project"), cty.StringVal("rocky-linux-9-optimized-gcp")),
		ocsInstanceImage(cty.StringVal("bad-project-"), cty.StringVal("rocky-linux-9-optimized-gcp")),
		ocsInstanceImage(cty.StringVal("rocky-linux-cloud"), cty.StringVal("Rocky-9")),
		ocsInstanceImage(cty.StringVal("rocky-linux-cloud"), cty.StringVal("9-rocky")),
		ocsInstanceImage(cty.StringVal("rocky-linux-cloud"), cty.StringVal("rocky_9")),
		ocsInstanceImage(cty.StringVal("rocky-linux-cloud"), cty.StringVal("rocky-")),
		ocsInstanceImage(cty.StringVal("rocky-linux-cloud"), cty.StringVal("a"+strings.Repeat("b", 63))),
	}
}

func ocsFindResourceBody(t *testing.T, body *hclsyntax.Body, resourceType, resourceName string) *hclsyntax.Body {
	t.Helper()
	for _, b := range body.Blocks {
		if b.Type == "resource" && len(b.Labels) == 2 && b.Labels[0] == resourceType && b.Labels[1] == resourceName {
			return b.Body
		}
	}
	t.Fatalf("missing resource %s.%s", resourceType, resourceName)
	return nil
}

// Both modules must pass an explicit GCE image-family relative resource URI so
// the Terraform Google provider skips client-side image lookups (VPC-SC/IAM
// safe) and never resolves an image of the same name instead of the family.
func TestOCSInstanceImageUsesFamilyResourceURI(t *testing.T) {
	specs := []struct {
		dir, resourceType, resourceName, blockType, attr string
	}{
		{ocsExecdDir, "google_compute_instance_template", "execd", "disk", "source_image"},
		{ocsQmasterDir, "google_compute_instance", "qmaster", "initialize_params", "image"},
	}
	inputs := []struct {
		project, family string
	}{
		{"rocky-linux-cloud", "rocky-linux-9-optimized-gcp"},
		{"google.com:hpc-images", "custom-rocky-9"},
	}
	for _, spec := range specs {
		body := parseHCLFile(t, filepath.Join(spec.dir, "main.tf"))
		resBody := ocsFindResourceBody(t, body, spec.resourceType, spec.resourceName)
		expr := findBlockAttribute(t, flattenBlocks(resBody), spec.blockType, spec.attr)
		for _, in := range inputs {
			ctx := ocsEvalContext(map[string]cty.Value{
				"instance_image": ocsInstanceImage(cty.StringVal(in.project), cty.StringVal(in.family)),
			})
			got := evalExpr(t, expr, ctx).AsString()
			want := fmt.Sprintf("projects/%s/global/images/family/%s", in.project, in.family)
			if got != want {
				t.Errorf("%s %s.%s = %q, want %q", filepath.Base(spec.dir), spec.blockType, spec.attr, got, want)
			}
		}
	}
}

func TestOCSSgeRootMustBeOnNetworkStorage(t *testing.T) {
	type mount struct{ path, fsType string }
	object := cty.Object(map[string]cty.Type{"local_mount": cty.String, "fs_type": cty.String})
	storage := func(mounts ...mount) cty.Value {
		if len(mounts) == 0 {
			return cty.ListValEmpty(object)
		}
		list := make([]cty.Value, len(mounts))
		for i, m := range mounts {
			list[i] = cty.ObjectVal(map[string]cty.Value{
				"local_mount": cty.StringVal(m.path), "fs_type": cty.StringVal(m.fsType)})
		}
		return cty.ListVal(list)
	}
	cases := []struct {
		sgeRoot string
		storage cty.Value
		want    bool
	}{
		{"/opt/ocs", storage(), false},
		{"/opt/ocs", storage(mount{"/home", "nfs"}), false},
		// A whole file system is refused: everything below sge_root changes
		// its owner, and the file system may hold other data.
		{"/opt/ocs", storage(mount{"/opt/ocs", "nfs"}), false},
		{"/opt/ocs", storage(mount{"/opt/ocs/", "nfs"}), false},
		{"/home", storage(mount{"/home", "nfs"}), false},
		{"/home/ocs", storage(mount{"/home", "nfs"}), true},
		{"/home/ocs", storage(mount{"/home/", "nfs4"}), true},
		{"/home/ocs", storage(mount{"/scratch", "lustre"}, mount{"/home", "nfs"}), true},
		{"/lustre/ocs", storage(mount{"/lustre", "lustre"}), true},
		// A mount point that only shares a name prefix does not hold sge_root.
		{"/homework/ocs", storage(mount{"/home", "nfs"}), false},
		// The boot script refuses these types, so the plan does as well.
		{"/data/ocs", storage(mount{"/data", "gcsfuse"}), false},
		{"/data/ocs", storage(mount{"/data", "daos"}), false},
	}
	// Execution hosts need the same file system as the qmaster host.
	for _, dir := range []string{ocsQmasterDir, ocsExecdDir} {
		body := parseHCLFile(t, filepath.Join(dir, "main.tf"))
		expr := findBlockAttribute(t, flattenBlocks(body), "locals", "sge_root_is_shared")
		for _, tc := range cases {
			ctx := ocsEvalContext(map[string]cty.Value{
				"sge_root":        cty.StringVal(tc.sgeRoot),
				"network_storage": tc.storage,
			})
			if got := evalExpr(t, expr, ctx).True(); got != tc.want {
				t.Errorf("%s: sge_root %s with %#v: shared = %v, want %v", filepath.Base(dir), tc.sgeRoot, tc.storage, got, tc.want)
			}
		}
		main := ocsReadFile(t, filepath.Join(dir, "main.tf"))
		if !strings.Contains(main, "condition     = local.sge_root_is_shared\n") {
			t.Errorf("%s/main.tf has no precondition for sge_root_is_shared", dir)
		}
	}
}

// A dedicated service account cannot read the bucket of the startup
// scripts unless the module names it as a viewer.
func TestOCSServiceAccountReadsStartupScripts(t *testing.T) {
	for _, dir := range []string{ocsQmasterDir, ocsExecdDir} {
		body := parseHCLFile(t, filepath.Join(dir, "main.tf"))
		expr := findBlockAttribute(t, flattenBlocks(body), "module", "bucket_viewers", "startup_script")
		viewers := func(email cty.Value) []string {
			var got []string
			value := evalExpr(t, expr, ocsEvalContext(map[string]cty.Value{"service_account_email": email}))
			for it := value.ElementIterator(); it.Next(); {
				_, v := it.Element()
				got = append(got, v.AsString())
			}
			return got
		}
		if got := viewers(cty.NullVal(cty.String)); len(got) != 0 {
			t.Errorf("%s: default service account: viewers %v, want none", filepath.Base(dir), got)
		}
		got := viewers(cty.StringVal("ocs@example-project-123456-ab.iam.gserviceaccount.com"))
		if len(got) != 1 || got[0] != "serviceAccount:ocs@example-project-123456-ab.iam.gserviceaccount.com" {
			t.Errorf("%s: dedicated service account: viewers %v", filepath.Base(dir), got)
		}
	}
}

// tools/label-check.py and the release scripts rely on these names.
func TestOCSModuleIdentity(t *testing.T) {
	for dir, role := range map[string]string{ocsQmasterDir: "scheduler", ocsExecdDir: "compute"} {
		name := filepath.Base(dir)
		main := ocsReadFile(t, filepath.Join(dir, "main.tf"))
		want := fmt.Sprintf(`labels = merge(var.labels, { ghpc_module = "%s", ghpc_role = "%s" })`, name, role)
		if !strings.Contains(main, want) {
			t.Errorf("%s/main.tf must contain: %s", dir, want)
		}
		if strings.Count(main, "var.labels") != 1 {
			t.Errorf("%s/main.tf must use local.labels everywhere but in the locals block", dir)
		}
		versions := ocsReadFile(t, filepath.Join(dir, "versions.tf"))
		if !strings.Contains(versions, "blueprints/terraform/hpc-toolkit:"+name+"/v") {
			t.Errorf("%s/versions.tf has no provider_meta module_name for %s", dir, name)
		}
	}
}

func TestOCSCommonLibraryIsIdenticalInBothModules(t *testing.T) {
	a := ocsReadFile(t, filepath.Join(ocsQmasterDir, "files/ocs-common.sh"))
	b := ocsReadFile(t, filepath.Join(ocsExecdDir, "files/ocs-common.sh"))
	if a != b {
		t.Error("files/ocs-common.sh differs between ocs-qmaster and ocs-execd")
	}
}

func TestOCSFilesAreASCII(t *testing.T) {
	for _, dir := range []string{ocsQmasterDir, ocsExecdDir} {
		for _, pattern := range []string{"*.tf", "files/*", "templates/*"} {
			files, err := filepath.Glob(filepath.Join(dir, pattern))
			if err != nil {
				t.Fatal(err)
			}
			for _, file := range files {
				for i, b := range []byte(ocsReadFile(t, file)) {
					if b > 127 {
						t.Errorf("%s: non-ASCII byte at offset %d", file, i)
						break
					}
				}
			}
		}
	}
}

func ocsReadFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// ocsRenderTemplate renders a Terraform template file the way templatefile()
// does for plain interpolations.
func ocsRenderTemplate(t *testing.T, path string, vars map[string]string) string {
	t.Helper()
	expr, diag := hclsyntax.ParseTemplate([]byte(ocsReadFile(t, path)), path, hcl.InitialPos)
	if diag.HasErrors() {
		t.Fatal(diag)
	}
	values := map[string]cty.Value{}
	for k, v := range vars {
		values[k] = cty.StringVal(v)
	}
	val, diag := expr.Value(&hcl.EvalContext{Variables: values})
	if diag.HasErrors() {
		t.Fatal(diag)
	}
	return val.AsString()
}

func ocsQmasterConfig(t *testing.T) string {
	t.Helper()
	return ocsRenderTemplate(t, filepath.Join(ocsQmasterDir, "templates/qmaster-config.sh.tftpl"), map[string]string{
		"deployment_name":          "hpc-ocs",
		"sge_root":                 "/home/ocs",
		"scheduler_version":        "9.1.8",
		"packages_uri":             "",
		"extra_packages":           "slurm-shim arco",
		"network_cidr":             "10.0.0.0/20",
		"exec_host_cidr":           "10.0.0.0/20",
		"auto_remove_hosts_after":  "00:10:00",
		"reschedule_unknown_after": "00:05:00",
		"max_unheard":              "00:02:00",
		"enable_tls":               "true",
	})
}

func ocsExecdConfig(t *testing.T) string {
	t.Helper()
	return ocsRenderTemplate(t, filepath.Join(ocsExecdDir, "templates/execd-config.sh.tftpl"), map[string]string{
		"sge_root":     "/home/ocs",
		"network_cidr": "10.0.0.0/20",
	})
}

// ocsBootScript assembles a boot script as main.tf does: configuration,
// shared functions, role script.
func ocsBootScript(t *testing.T, config, dir, role string) string {
	t.Helper()
	return strings.Join([]string{
		config,
		ocsReadFile(t, filepath.Join(dir, "files/ocs-common.sh")),
		ocsReadFile(t, filepath.Join(dir, "files", role)),
	}, "\n")
}

type ocsShellResult struct {
	stdout string
	stderr string
	code   int
}

// ocsRunBash loads a script without running its main function and then
// runs the given commands.
func ocsRunBash(t *testing.T, script, commands string) ocsShellResult {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not installed")
	}
	file := filepath.Join(t.TempDir(), "script.sh")
	if err := os.WriteFile(file, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bash, "-c", "set -u; . \"$1\"\n"+commands, "bash", file)
	cmd.Env = append(os.Environ(), "OCS_SOURCE_ONLY=1")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	code := 0
	if err := cmd.Run(); err != nil {
		exit, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatal(err)
		}
		code = exit.ExitCode()
	}
	return ocsShellResult{stdout: strings.TrimRight(stdout.String(), "\n"), stderr: stderr.String(), code: code}
}

func ocsExpectOutput(t *testing.T, label string, got ocsShellResult, want string) {
	t.Helper()
	if got.code != 0 || got.stdout != want {
		t.Errorf("%s: exit %d, stdout %q, stderr %q; want %q", label, got.code, got.stdout, got.stderr, want)
	}
}

func TestOCSBootScriptsHaveValidSyntax(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not installed")
	}
	scripts := map[string]string{
		"qmaster":      ocsBootScript(t, ocsQmasterConfig(t), ocsQmasterDir, "qmaster-init.sh"),
		"execd":        ocsBootScript(t, ocsExecdConfig(t), ocsExecdDir, "execd-init.sh"),
		"execd-ready":  ocsBootScript(t, ocsExecdConfig(t), ocsExecdDir, "ocs-execd-ready.sh"),
		"common-alone": ocsReadFile(t, filepath.Join(ocsQmasterDir, "files/ocs-common.sh")),
	}
	for name, script := range scripts {
		file := filepath.Join(t.TempDir(), name+".sh")
		if err := os.WriteFile(file, []byte(script), 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(bash, "-n", file).CombinedOutput(); err != nil {
			t.Errorf("%s: bash -n failed: %s", name, out)
		}
	}
	if !strings.HasPrefix(scripts["qmaster"], "#!/bin/bash\n") || !strings.HasPrefix(scripts["execd"], "#!/bin/bash\n") {
		t.Error("the assembled boot scripts must start with the bash interpreter line")
	}
}

// The qmaster_params line is the heart of the integration: execution hosts
// join by address, and settings of the administrator must survive.
func TestOCSQmasterParamsMerge(t *testing.T) {
	script := ocsBootScript(t, ocsQmasterConfig(t), ocsQmasterDir, "qmaster-init.sh")
	want := "ALLOW_ANY_SUBMITHOSTS=true,AUTO_ADD_HOSTS=10.0.0.0/20:@allhosts,AUTO_REMOVE_HOSTS_AFTER=00:10:00," +
		"ENABLE_RESCHEDULE_KILL=true,ENABLE_RESCHEDULE_SLAVE=true"
	cases := []struct{ current, want string }{
		{"none", want},
		{"NONE", want},
		{"", want},
		{"ENABLE_FORCED_QDEL=true", "ENABLE_FORCED_QDEL=true," + want},
		{"AUTO_ADD_HOSTS=10.9.0.0/16:@old,AUTO_REMOVE_HOSTS_AFTER=5", want},
		{"A=1,AUTO_ADD_HOSTS=10.9.0.0/16:@old;gpu-*:@gpu,B=2,AUTO_REMOVE_HOSTS_AFTER=5", "A=1,B=2," + want},
		// qconf separates entries with a comma, a blank or both.
		{"A=1, B=2", "A=1,B=2," + want},
		{"A=1 B=2 AUTO_ADD_HOSTS=10.9.0.0/16:@old", "A=1,B=2," + want},
		// A setting of an earlier boot or of an administrator is not doubled.
		{"ALLOW_ANY_SUBMITHOSTS=false,A=1", "A=1," + want},
		{"ENABLE_RESCHEDULE_KILL=false,A=1,ENABLE_RESCHEDULE_SLAVE=0", "A=1," + want},
		{want, want},
	}
	for _, tc := range cases {
		got := ocsRunBash(t, script, fmt.Sprintf("qm_merge_qmaster_params '%s' 10.0.0.0/20 @allhosts 00:10:00", tc.current))
		ocsExpectOutput(t, "merge of "+tc.current, got, tc.want)
	}
}

// The global configuration goes through qconf -sconf and qconf -Mconf on
// every boot. Only qmaster_params, reschedule_unknown and max_unheard may
// change on the way.
func TestOCSGlobalConfigurationRewrite(t *testing.T) {
	script := ocsBootScript(t, ocsQmasterConfig(t), ocsQmasterDir, "qmaster-init.sh")
	params := "ALLOW_ANY_SUBMITHOSTS=true,AUTO_ADD_HOSTS=10.0.0.0/20:@allhosts,AUTO_REMOVE_HOSTS_AFTER=600," +
		"ENABLE_RESCHEDULE_KILL=true,ENABLE_RESCHEDULE_SLAVE=true"
	rewrite := func(conf string) ocsShellResult {
		file := filepath.Join(t.TempDir(), "global")
		if err := os.WriteFile(file, []byte(conf), 0o600); err != nil {
			t.Fatal(err)
		}
		return ocsRunBash(t, script, "qm_rewrite_global_conf 10.0.0.0/20 @allhosts 600 00:05:00 00:02:00 <'"+file+"'")
	}

	// As qconf -sconf prints it: long values are wrapped with a backslash.
	head := "#global:\n" +
		"execd_spool_dir              /var/spool/ocs\n"
	tail := "reporting_params             accounting=true reporting=false \\\n" +
		"                             flush_time=00:00:15 joblog=false sharelog=00:00:00\n" +
		"max_unheard                  00:02:00\n" +
		"reschedule_unknown           00:05:00\n"
	// The values of a fresh installation.
	fresh := strings.NewReplacer("max_unheard                  00:02:00", "max_unheard                  00:05:00",
		"reschedule_unknown           00:05:00", "reschedule_unknown           00:00:00").Replace(tail)
	wrapped := head +
		"qmaster_params               ENABLE_FORCED_QDEL=true, \\\n" +
		"                             AUTO_ADD_HOSTS=10.9.0.0/16:@old, \\\n" +
		"                             MAX_DYN_EC=99\n" + fresh
	want := head + "qmaster_params               ENABLE_FORCED_QDEL=true,MAX_DYN_EC=99," + params + "\n" + tail
	ocsExpectOutput(t, "wrapped qmaster_params", rewrite(wrapped), strings.TrimRight(want, "\n"))

	want = head + "qmaster_params               " + params + "\n" + tail
	ocsExpectOutput(t, "qmaster_params none", rewrite(head+"qmaster_params               none\n"+fresh), strings.TrimRight(want, "\n"))

	// A second boot changes nothing.
	ocsExpectOutput(t, "second boot", rewrite(want), strings.TrimRight(want, "\n"))

	want = head + tail + "qmaster_params               " + params
	ocsExpectOutput(t, "configuration without qmaster_params", rewrite(head+fresh), want)

	want = head + "qmaster_params               " + params +
		"\nreschedule_unknown           00:05:00\nmax_unheard                  00:02:00"
	ocsExpectOutput(t, "configuration without the two times", rewrite(head+"qmaster_params               none\n"), want)
}

// Open Cluster Scheduler and Gridware Cluster Scheduler packages differ in
// their prefix only, which is taken from the files.
func TestOCSPackagePrefixDetection(t *testing.T) {
	script := ocsBootScript(t, ocsQmasterConfig(t), ocsQmasterDir, "qmaster-init.sh")
	touch := func(dir string, names ...string) {
		for _, name := range names {
			if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	dir := t.TempDir()
	touch(dir, "gcs-9.1.7-common.tar.gz", "gcs-9.1.7-bin-lx-amd64.tar.gz", "gcs-9.1.6-common.tar.gz")
	ocsExpectOutput(t, "gcs packages", ocsRunBash(t, script, "qm_detect_prefix '"+dir+"' 9.1.7"), "gcs")

	dir = t.TempDir()
	touch(dir, "ocs-9.1.8-common.tar.gz")
	ocsExpectOutput(t, "ocs packages", ocsRunBash(t, script, "qm_detect_prefix '"+dir+"' 9.1.8"), "ocs")

	if got := ocsRunBash(t, script, "qm_detect_prefix '"+dir+"' 9.1.7"); got.code == 0 {
		t.Errorf("a directory without packages of the version must fail, got %q", got.stdout)
	}
	touch(dir, "gcs-9.1.8-common.tar.gz")
	if got := ocsRunBash(t, script, "qm_detect_prefix '"+dir+"' 9.1.8"); got.code == 0 {
		t.Errorf("two products of one version must fail, got %q", got.stdout)
	}

	ocsExpectOutput(t, "package names", ocsRunBash(t, script, "qm_package_names lx-arm64 slurm-shim"),
		"common bin-lx-arm64 doc slurm-shim")
}

func TestOCSPackageVerification(t *testing.T) {
	if _, err := exec.LookPath("md5sum"); err != nil {
		t.Skip("md5sum is not installed")
	}
	script := ocsBootScript(t, ocsQmasterConfig(t), ocsQmasterDir, "qmaster-init.sh")
	dir := t.TempDir()
	content := []byte("package content")
	if err := os.WriteFile(filepath.Join(dir, "ocs-9.1.8-common.tar.gz"), content, 0o600); err != nil {
		t.Fatal(err)
	}
	sums := filepath.Join(dir, "ocs-9.1.8-md5sum.txt")
	good := fmt.Sprintf("%x  ocs-9.1.8-common.tar.gz\n%x  ocs-9.1.8-doc.tar.gz\n", md5.Sum(content), md5.Sum(nil))
	if err := os.WriteFile(sums, []byte(good), 0o600); err != nil {
		t.Fatal(err)
	}
	verify := func(file string) ocsShellResult {
		return ocsRunBash(t, script, fmt.Sprintf("qm_verify_package '%s' %s '%s'", dir, file, sums))
	}
	if got := verify("ocs-9.1.8-common.tar.gz"); got.code != 0 {
		t.Errorf("an intact package must pass: %s", got.stderr)
	}
	if got := verify("ocs-9.1.8-doc.tar.gz"); got.code == 0 || !strings.Contains(got.stderr, "missing package") {
		t.Errorf("a missing package must fail, stderr %q", got.stderr)
	}
	if err := os.WriteFile(filepath.Join(dir, "ocs-9.1.8-extra.tar.gz"), content, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := verify("ocs-9.1.8-extra.tar.gz"); got.code == 0 || !strings.Contains(got.stderr, "not listed") {
		t.Errorf("a package without checksum must fail, stderr %q", got.stderr)
	}
	if err := os.WriteFile(filepath.Join(dir, "ocs-9.1.8-common.tar.gz"), []byte("truncated"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := verify("ocs-9.1.8-common.tar.gz"); got.code == 0 || !strings.Contains(got.stderr, "does not match") {
		t.Errorf("a corrupted package must fail, stderr %q", got.stderr)
	}
}

// md5sum -b marks a name with a star, and find | xargs md5sum adds "./".
// A release whose list was made that way must install as well.
func TestOCSPackageVerificationNameForms(t *testing.T) {
	if _, err := exec.LookPath("md5sum"); err != nil {
		t.Skip("md5sum is not installed")
	}
	script := ocsBootScript(t, ocsQmasterConfig(t), ocsQmasterDir, "qmaster-init.sh")
	dir := t.TempDir()
	content := []byte("package content")
	if err := os.WriteFile(filepath.Join(dir, "ocs-9.1.8-common.tar.gz"), content, 0o600); err != nil {
		t.Fatal(err)
	}
	sums := filepath.Join(dir, "ocs-9.1.8-md5sum.txt")
	for _, prefix := range []string{"", "*", "./", "*./"} {
		list := fmt.Sprintf("%x  %socs-9.1.8-common.tar.gz\n", md5.Sum(content), prefix)
		if err := os.WriteFile(sums, []byte(list), 0o600); err != nil {
			t.Fatal(err)
		}
		got := ocsRunBash(t, script, fmt.Sprintf("qm_verify_package '%s' ocs-9.1.8-common.tar.gz '%s'", dir, sums))
		if got.code != 0 {
			t.Errorf("a name listed with prefix %q must pass: %s", prefix, got.stderr)
		}
	}
}

// The marker decides whether an installation on the shared file system may
// be used. A wrong decision either destroys a cluster or starts an empty one.
func TestOCSReadyMarkerCheck(t *testing.T) {
	script := ocsBootScript(t, ocsQmasterConfig(t), ocsQmasterDir, "qmaster-init.sh")
	dir := t.TempDir()
	marker := filepath.Join(dir, ".ocs-ready")
	content := "deployment=hpc-ocs\nqmaster_host=hpc-ocs-qmaster.us-central1-a.c.project.internal\nversion=9.1.8\n"
	if err := os.WriteFile(marker, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	spool := filepath.Join(dir, "spool")
	if err := os.Mkdir(spool, 0o700); err != nil {
		t.Fatal(err)
	}
	check := func(deployment, host, version, spoolDir string) ocsShellResult {
		return ocsRunBash(t, script, fmt.Sprintf("qm_check_marker '%s' %s %s %s '%s'", marker, deployment, host, version, spoolDir))
	}
	if got := check("hpc-ocs", "hpc-ocs-qmaster", "9.1.8", spool); got.code != 0 {
		t.Errorf("the own installation must be accepted, also by short host name: %s", got.stdout)
	}
	rejected := []struct{ label, deployment, host, version, spool, reason string }{
		{"foreign deployment", "other", "hpc-ocs-qmaster", "9.1.8", spool, "belongs to deployment 'hpc-ocs'"},
		{"other qmaster host", "hpc-ocs", "other-qmaster", "9.1.8", spool, "was made by qmaster host"},
		{"changed version", "hpc-ocs", "hpc-ocs-qmaster", "9.2.0", spool, "does not upgrade a cluster"},
		{"replaced qmaster VM", "hpc-ocs", "hpc-ocs-qmaster", "9.1.8", filepath.Join(dir, "gone"), "the qmaster VM was replaced"},
	}
	for _, tc := range rejected {
		got := check(tc.deployment, tc.host, tc.version, tc.spool)
		if got.code == 0 || !strings.Contains(got.stdout, tc.reason) {
			t.Errorf("%s: exit %d, output %q, want a failure that says %q", tc.label, got.code, got.stdout, tc.reason)
		}
	}
	ocsExpectOutput(t, "version of the marker", ocsRunBash(t, script, "ocs_marker_get '"+marker+"' version"), "9.1.8")
	if got := ocsRunBash(t, script, "ocs_marker_get '"+marker+"' missing"); got.code == 0 {
		t.Error("a key that is not in the marker must fail")
	}
}

func TestOCSInstallTemplate(t *testing.T) {
	script := ocsBootScript(t, ocsQmasterConfig(t), ocsQmasterDir, "qmaster-init.sh")
	got := ocsRunBash(t, script, "qm_install_template hpc-ocs-qmaster")
	if got.code != 0 {
		t.Fatalf("exit %d: %s", got.code, got.stderr)
	}
	for _, line := range []string{
		`SGE_ROOT="/home/ocs"`,
		`ADMIN_USER="ocsadmin"`,
		// Execution hosts are never part of the installation.
		`EXEC_HOST_LIST=""`,
		`ADMIN_HOST_LIST="hpc-ocs-qmaster"`,
		`SUBMIT_HOST_LIST="hpc-ocs-qmaster"`,
		// Spool directories are local, not on the shared file system.
		`QMASTER_SPOOL_DIR="/var/spool/ocs/qmaster"`,
		`EXECD_SPOOL_DIR="/var/spool/ocs"`,
		// A database keeps the knowledge which hosts added themselves across
		// a restart of the qmaster. It must be on the local disk.
		`SPOOLING_METHOD="berkeleydb"`,
		`DB_SPOOLING_DIR="/var/spool/ocs/spooldb"`,
		// The daemons find their systemd service by this name.
		`SLICE_NAME="ocs"`,
	} {
		if !strings.Contains(got.stdout, line+"\n") {
			t.Errorf("install template lacks the line %s", line)
		}
	}
}

// The security mode follows enable_tls, and a host name that the scheduler
// cannot put into a TLS certificate is refused before anything is installed.
func TestOCSTLSSetting(t *testing.T) {
	script := ocsBootScript(t, ocsQmasterConfig(t), ocsQmasterDir, "qmaster-init.sh")
	bootstrap := filepath.Join(t.TempDir(), "bootstrap")
	writeBootstrap := func(mode string) {
		t.Helper()
		content := "admin_user              ocsadmin\nsecurity_mode           " + mode + "\n"
		if err := os.WriteFile(bootstrap, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// 64 and 65 characters.
	fits := strings.Repeat("a", 42) + ".c.my-project.internal"
	tooLong := "b" + fits
	cases := []struct {
		label    string
		commands string
		code     int
		want     string
	}{
		{"options with TLS", `OCS_ENABLE_TLS=true; qm_security_options`, 0, "-munge -tls"},
		{"options without TLS", `OCS_ENABLE_TLS=false; qm_security_options`, 0, "-munge"},
		{"name of 64 characters", `OCS_ENABLE_TLS=true; qm_check_tls_host_name ` + fits, 0, ""},
		{"name of 65 characters", `OCS_ENABLE_TLS=true; qm_check_tls_host_name ` + tooLong, 1,
			"the name of this host, " + tooLong + ", has 65 characters. With TLS the scheduler supports at most 64: " +
				"use a shorter deployment_name, or set enable_tls to false."},
		{"long name without TLS", `OCS_ENABLE_TLS=false; qm_check_tls_host_name ` + tooLong, 0, ""},
	}
	for _, tc := range cases {
		got := ocsRunBash(t, script, tc.commands)
		if got.code != tc.code || got.stdout != tc.want {
			t.Errorf("%s: exit %d, output %q, want exit %d, output %q", tc.label, got.code, got.stdout, tc.code, tc.want)
		}
	}

	// enable_tls is not changed on a cluster that is installed.
	modes := []struct {
		installed string
		enableTLS string
		code      int
	}{
		{"munge,tls", "true", 0},
		{"munge", "false", 0},
		{"none", "false", 0},
		{"munge", "true", 1},
		{"munge,tls", "false", 1},
	}
	for _, tc := range modes {
		writeBootstrap(tc.installed)
		got := ocsRunBash(t, script, "OCS_ENABLE_TLS="+tc.enableTLS+"; qm_check_security_mode "+bootstrap)
		if got.code != tc.code {
			t.Errorf("installed %s, enable_tls %s: exit %d, want %d (%s)", tc.installed, tc.enableTLS, got.code, tc.code, got.stdout)
		}
		if tc.code != 0 && !strings.Contains(got.stdout, "security_mode "+tc.installed+", enable_tls is "+tc.enableTLS) {
			t.Errorf("installed %s, enable_tls %s: the reason does not name both: %s", tc.installed, tc.enableTLS, got.stdout)
		}
	}
}

// Terraform refuses a deployment whose host names do not fit into a TLS
// certificate, before any resource is created.
func TestOCSTLSHostNameLength(t *testing.T) {
	project := "example-project-123456-ab"
	cases := []struct {
		dir       string
		nameLocal string
		name      string
		zone      string
		enableTLS bool
		want      bool
	}{
		// hpc-ocs-qmaster.us-central1-a.c.<project>.internal has 66 characters.
		{ocsQmasterDir, "name", "hpc-ocs-qmaster", "us-central1-a", true, false},
		{ocsQmasterDir, "name", "hpc-ocs-qmaster", "us-central1-a", false, true},
		{ocsQmasterDir, "name", "ocs-qmaster", "us-central1-a", true, true},
		// The instance group appends "-" and four characters: 62 and 66.
		{ocsExecdDir, "name_prefix", "ocs-ex", "us-central1-a", true, true},
		{ocsExecdDir, "name_prefix", "ocs-ex", "asia-northeast1-a", true, false},
		{ocsExecdDir, "name_prefix", "ocs-ex", "asia-northeast1-a", false, true},
	}
	for _, tc := range cases {
		blocks := flattenBlocks(parseHCLFile(t, filepath.Join(tc.dir, "main.tf")))
		ctx := ocsEvalContext(map[string]cty.Value{
			"zone":       cty.StringVal(tc.zone),
			"project_id": cty.StringVal(project),
			"enable_tls": cty.BoolVal(tc.enableTLS),
		})
		ctx.Functions["length"] = stdlib.StrlenFunc
		ctx.Variables["local"] = cty.ObjectVal(map[string]cty.Value{tc.nameLocal: cty.StringVal(tc.name)})
		hostName := evalExpr(t, findBlockAttribute(t, blocks, "locals", "host_name"), ctx)
		ctx.Variables["local"] = cty.ObjectVal(map[string]cty.Value{"host_name": hostName})
		got := evalExpr(t, findBlockAttribute(t, blocks, "locals", "tls_host_name_fits"), ctx).True()
		if got != tc.want {
			t.Errorf("%s in %s with enable_tls %v (%d characters): fits = %v, want %v",
				hostName.AsString(), tc.zone, tc.enableTLS, len(hostName.AsString()), got, tc.want)
		}
	}
}

func TestOCSArchitectureAndHostNames(t *testing.T) {
	script := ocsBootScript(t, ocsExecdConfig(t), ocsExecdDir, "execd-init.sh")
	ocsExpectOutput(t, "x86_64", ocsRunBash(t, script, "ocs_arch_for_machine x86_64"), "lx-amd64")
	ocsExpectOutput(t, "aarch64", ocsRunBash(t, script, "ocs_arch_for_machine aarch64"), "lx-arm64")
	if got := ocsRunBash(t, script, "ocs_arch_for_machine riscv64"); got.code == 0 {
		t.Error("an architecture without binary package must fail")
	}
	same := "ocs_same_host exec-ab12 EXEC-AB12.us-central1-a.c.project.internal && echo same"
	ocsExpectOutput(t, "short and long name", ocsRunBash(t, script, same), "same")
	if got := ocsRunBash(t, script, "ocs_same_host exec-ab12 exec-ab13"); got.code == 0 {
		t.Error("different hosts must not be the same")
	}
	if got := ocsRunBash(t, script, "ocs_same_host '' ''"); got.code == 0 {
		t.Error("an empty name is no host")
	}
}

func TestOCSExecdUnit(t *testing.T) {
	script := ocsBootScript(t, ocsExecdConfig(t), ocsExecdDir, "execd-init.sh")
	got := ocsRunBash(t, script, "ex_unit")
	if got.code != 0 {
		t.Fatalf("exit %d: %s", got.code, got.stderr)
	}
	for _, line := range []string{
		"After=network-online.target remote-fs.target munge.service",
		// The unit retries forever until the qmaster is installed.
		"StartLimitIntervalSec=0",
		// Run by bash: the file is copied without the permission to execute it.
		"ExecStartPre=/bin/bash /usr/local/sbin/ocs-execd-ready",
		"ExecStart=/bin/sh /home/ocs/default/common/sgeexecd start",
		// softstop leaves the jobs running.
		"ExecStop=/bin/sh /home/ocs/default/common/sgeexecd softstop",
		"Slice=ocs.slice",
		"Restart=always",
	} {
		if !strings.Contains(got.stdout, line+"\n") {
			t.Errorf("execd unit lacks the line %s", line)
		}
	}
	// An execution host joins on its own: no installation, no registration.
	role := ocsReadFile(t, filepath.Join(ocsExecdDir, "files/execd-init.sh"))
	for _, forbidden := range []string{"inst_sge -", "qconf -"} {
		for _, line := range strings.Split(role, "\n") {
			if strings.Contains(line, forbidden) && !strings.HasPrefix(strings.TrimSpace(line), "#") {
				t.Errorf("execd-init.sh must not call %q: %s", forbidden, line)
			}
		}
	}
}

// ocsRunStrict runs commands the way a VM runs the boot scripts: with
// errexit, nounset and pipefail. The stubs replace system commands; each
// is the body of a bash script that receives the arguments of the command.
func ocsRunStrict(t *testing.T, script string, stubs map[string]string, commands string) ocsShellResult {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not installed")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, body := range stubs {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/bash\n"+body+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	file := filepath.Join(dir, "script.sh")
	if err := os.WriteFile(file, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bash, "-c", ". \"$1\"\nset -euo pipefail\n"+commands, "bash", file)
	cmd.Env = append(os.Environ(), "OCS_SOURCE_ONLY=1", "PATH="+bin+":"+os.Getenv("PATH"), "OCS_TEST_DIR="+dir)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	code := 0
	if err := cmd.Run(); err != nil {
		exit, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatal(err)
		}
		code = exit.ExitCode()
	}
	return ocsShellResult{stdout: strings.TrimRight(stdout.String(), "\n"), stderr: stderr.String(), code: code}
}

// On a fresh image nobody owns the UID of the admin user, so getent fails.
// That must not end the boot script before the user is created.
func TestOCSAdminUserIsCreatedOnFreshImage(t *testing.T) {
	script := ocsBootScript(t, ocsExecdConfig(t), ocsExecdDir, "execd-init.sh")
	stubs := map[string]string{
		"getent":   "exit 2",
		"id":       "exit 1",
		"groupadd": `echo "groupadd $*"`,
		"useradd":  `echo "useradd $*"`,
	}
	got := ocsRunStrict(t, script, stubs, "ocs_create_admin_user")
	want := "groupadd -g 2000 ocsadmin\nuseradd -r -M -u 2000 -g 2000 -d /home/ocs -s /sbin/nologin ocsadmin"
	ocsExpectOutput(t, "fresh image", got, want)

	stubs["getent"] = `[ "$1" = passwd ] && echo "somebody:x:2000:2000::/home/somebody:/bin/bash"; exit 0`
	got = ocsRunStrict(t, script, stubs, "ocs_create_admin_user")
	if got.code == 0 || !strings.Contains(got.stderr, "UID 2000 belongs to somebody") {
		t.Errorf("a UID that belongs to another user must stop the script: exit %d, stderr %q", got.code, got.stderr)
	}

	stubs["getent"] = `echo "ocsadmin:x:2000:2000::/home/ocs:/sbin/nologin"`
	stubs["id"] = "echo 2000"
	ocsExpectOutput(t, "second boot", ocsRunStrict(t, script, stubs, "ocs_create_admin_user"), "")
}

// The installation must be on a file system that the execution hosts can
// mount, never on a local disk or a memory file system.
func TestOCSSharedFileSystemCheck(t *testing.T) {
	script := ocsBootScript(t, ocsQmasterConfig(t), ocsQmasterDir, "qmaster-init.sh")
	for fstype, shared := range map[string]bool{"nfs4": true, "nfs": true, "lustre": true, "xfs": false, "tmpfs": false, "ext4": false} {
		stubs := map[string]string{"findmnt": "echo " + fstype}
		got := ocsRunStrict(t, script, stubs, "if ocs_is_shared /home/ocs; then echo shared; else echo local; fi")
		want := "local"
		if shared {
			want = "shared"
		}
		ocsExpectOutput(t, "file system type "+fstype, got, want)
	}
	got := ocsRunStrict(t, script, map[string]string{"findmnt": "exit 1"}, "if ocs_is_shared /home/ocs; then echo shared; else echo local; fi")
	ocsExpectOutput(t, "path that is not mounted", got, "local")
}

// What the qmaster host may do with a directory it finds. A wrong answer
// either deletes somebody's data or changes the owner of it.
func TestOCSInstallState(t *testing.T) {
	script := ocsBootScript(t, ocsQmasterConfig(t), ocsQmasterDir, "qmaster-init.sh")
	state := func(root string) ocsShellResult {
		return ocsRunStrict(t, script, nil, "qm_install_state '"+root+"' hpc-ocs hpc-ocs-qmaster")
	}
	write := func(root, name, content string) {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	root := t.TempDir()
	ocsExpectOutput(t, "empty directory", state(root), "fresh")
	if err := os.Mkdir(filepath.Join(root, "lost+found"), 0o700); err != nil {
		t.Fatal(err)
	}
	ocsExpectOutput(t, "new file system", state(root), "fresh")

	for _, name := range []string{"user1", ".bashrc", "..data"} {
		root = t.TempDir()
		write(root, name, "data")
		if got := state(root); got.code == 0 || !strings.Contains(got.stdout, "is not empty") {
			t.Errorf("a directory with %s must be refused: exit %d, output %q", name, got.code, got.stdout)
		}
	}

	root = t.TempDir()
	write(root, ".ocs-installing", "deployment=hpc-ocs\nqmaster_host=hpc-ocs-qmaster.c.project.internal\nversion=9.1.8\n")
	write(root, "inst_sge", "left over")
	ocsExpectOutput(t, "own failed installation", state(root), "resume")

	write(root, ".ocs-installing", "deployment=other\nqmaster_host=other-qmaster\nversion=9.1.8\n")
	if got := state(root); got.code == 0 || !strings.Contains(got.stdout, "deployment 'other' is installing") {
		t.Errorf("an installation of another deployment must be refused: exit %d, output %q", got.code, got.stdout)
	}
	write(root, ".ocs-installing", "deployment=hpc-ocs\nqmaster_host=old-qmaster\nversion=9.1.8\n")
	if got := state(root); got.code == 0 || !strings.Contains(got.stdout, "qmaster host 'old-qmaster' is installing") {
		t.Errorf("an installation of another host must be refused: exit %d, output %q", got.code, got.stdout)
	}

	write(root, ".ocs-ready", "deployment=hpc-ocs\n")
	ocsExpectOutput(t, "complete installation", state(root), "installed")
}

// ocsQmasterMain runs the whole boot script of the qmaster host against a
// temporary sge_root. Everything that needs root or a real cluster is
// replaced: the system setup steps by empty functions, inst_sge and qconf
// by stubs that record their calls.
func ocsQmasterMain(t *testing.T, root string, installFails bool) ocsShellResult {
	t.Helper()
	config := ocsRenderTemplate(t, filepath.Join(ocsQmasterDir, "templates/qmaster-config.sh.tftpl"), map[string]string{
		"deployment_name":          "hpc-ocs",
		"sge_root":                 root,
		"scheduler_version":        "9.1.8",
		"packages_uri":             "",
		"extra_packages":           "",
		"network_cidr":             "10.0.0.0/20",
		"exec_host_cidr":           "10.0.0.0/20",
		"auto_remove_hosts_after":  "00:10:00",
		"reschedule_unknown_after": "00:05:00",
		"max_unheard":              "00:02:00",
		"enable_tls":               "true",
	})
	script := ocsBootScript(t, config, ocsQmasterDir, "qmaster-init.sh")
	instSge := `echo "$*" >>"$OCS_STATE/inst_sge.calls"
cp "$OCS_STATE/systemd/ocs-qmaster.service.d/10-shared-file-system.conf" "$OCS_STATE/dropin.seen"
grep -c daemon-reload "$OCS_STATE/systemctl.calls" >"$OCS_STATE/reloads.seen"
mkdir -p default/common "$OCS_STATE/spool/qmaster"
echo "security_mode           munge,tls" >default/common/bootstrap
: >default/common/settings.sh`
	if installFails {
		instSge = `echo run >>"$OCS_STATE/inst_sge.calls"
mkdir -p default/common
echo "no licence" >&2
exit 1`
	}
	stubs := map[string]string{
		"hostname": "echo hpc-ocs-qmaster",
		"tar":      "exit 0",
		"chown":    "exit 0",
		"pkill":    "exit 1",
		"pgrep":    "exit 1",
		// The owner of the file that proves root can write to sge_root.
		"stat":      "echo 0",
		"wall":      "exit 0",
		"systemctl": `echo "$*" >>"$OCS_STATE/systemctl.calls"`,
		"install":   `mkdir -p "${@: -1}"`,
		"qconf": `case "$1" in
  -sconf) printf 'qmaster_params               none\nreporting_params             accounting=true \\\n                             joblog=false\n' ;;
  -Mconf) cat "$2" >"$OCS_STATE/global.conf" ;;
  -mattr) echo "$*" >>"$OCS_STATE/mattr.calls" ;;
esac`,
	}
	commands := `
export OCS_STATE="` + root + `.state"
mkdir -p "$OCS_STATE"
OCS_SPOOL_DIR="$OCS_STATE/spool"
QM_LOCAL_SPOOL="$OCS_SPOOL_DIR/qmaster"
QM_INSTALL_LOG="$OCS_STATE/inst_sge.log"
QM_UNIT_DIR="$OCS_STATE/systemd"
QM_TLS_DIR="$OCS_STATE/tls"
ocs_start_log() { :; }
ocs_set_status() { echo "$1" >"$OCS_STATE/status"; }
ocs_install_packages() { :; }
ocs_create_admin_user() { :; }
ocs_configure_firewall() { :; }
ocs_configure_selinux() { :; }
ocs_wait_for_shared_root() { :; }
qm_start_munge() { :; }
qm_share_munge_key() { :; }
qm_install_watch() { :; }
ocs_write_profile() { :; }
ocs_install_wait_ready() { :; }
qm_fetch_packages() {
  QM_PREFIX="ocs"
  printf '#!/bin/bash\n%s\n' '` + strings.ReplaceAll(instSge, "'", `'\''`) + `' >"$OCS_SGE_ROOT/inst_sge"
  chmod 700 "$OCS_SGE_ROOT/inst_sge"
}
trap '[ "$?" -eq 0 ] || ocs_set_status failed' EXIT
qm_main`
	return ocsRunStrict(t, script, stubs, commands)
}

func ocsLines(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(data), "\n")
}

// The life of a qmaster host: first boot installs, later boots only
// configure, and nothing that the module did not create is touched.
func TestOCSQmasterBootEndToEnd(t *testing.T) {
	root := filepath.Join(t.TempDir(), "ocs")
	state := root + ".state"
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}

	got := ocsQmasterMain(t, root, false)
	if got.code != 0 {
		t.Fatalf("first boot failed: exit %d\nstdout: %s\nstderr: %s", got.code, got.stdout, got.stderr)
	}
	ocsCheckFirstBoot(t, root, state)

	// A reboot must neither install again nor reset the queue.
	got = ocsQmasterMain(t, root, false)
	if got.code != 0 {
		t.Fatalf("second boot failed: exit %d\nstdout: %s\nstderr: %s", got.code, got.stdout, got.stderr)
	}
	ocsCheckSecondBoot(t, root, state)
}

// ocsExpectFile compares the content of a file a boot left behind.
func ocsExpectFile(t *testing.T, what, path, want string) {
	t.Helper()
	if got := ocsReadFile(t, path); got != want {
		t.Errorf("%s:\n%s\nwant:\n%s", what, got, want)
	}
}

func ocsCheckFirstBoot(t *testing.T, root, state string) {
	t.Helper()
	// SELinux keeps systemd from executing a file on NFS, and inst_sge starts
	// the qmaster through its unit: the drop-in must be there before it runs.
	ocsExpectFile(t, "drop-in of the qmaster unit when inst_sge ran", filepath.Join(state, "dropin.seen"),
		"[Unit]\nWants=munge.service\nAfter=remote-fs.target munge.service\n\n"+
			"[Service]\nExecStart=\nExecStart=/bin/sh "+root+"/default/common/sgemaster start\n"+
			"ExecStop=\nExecStop=/bin/sh "+root+"/default/common/sgemaster stop\n")
	ocsExpectFile(t, "arguments of inst_sge, called once", filepath.Join(state, "inst_sge.calls"),
		"-m -munge -tls -auto "+root+"/ocs-install.conf\n")
	ocsExpectFile(t, "reloads of systemd before inst_sge ran", filepath.Join(state, "reloads.seen"), "1\n")
	ocsExpectFile(t, "ready marker after the first boot", filepath.Join(root, ".ocs-ready"),
		"deployment=hpc-ocs\nqmaster_host=hpc-ocs-qmaster\nversion=9.1.8\n")
	if _, err := os.Stat(filepath.Join(root, ".ocs-installing")); !os.IsNotExist(err) {
		t.Error("the installing marker must be gone after a complete installation")
	}
	ocsExpectFile(t, "configuration given to qconf -Mconf", filepath.Join(state, "global.conf"),
		"qmaster_params               ALLOW_ANY_SUBMITHOSTS=true,AUTO_ADD_HOSTS=10.0.0.0/20:@allhosts,AUTO_REMOVE_HOSTS_AFTER=00:10:00,"+
			"ENABLE_RESCHEDULE_KILL=true,ENABLE_RESCHEDULE_SLAVE=true\n"+
			"reporting_params             accounting=true \\\n                             joblog=false\n"+
			"reschedule_unknown           00:05:00\nmax_unheard                  00:02:00\n")
	ocsExpectFile(t, "status after the first boot", filepath.Join(state, "status"), "ready\n")
}

func ocsCheckSecondBoot(t *testing.T, root, state string) {
	t.Helper()
	if n := ocsLines(t, filepath.Join(state, "inst_sge.calls")); n != 1 {
		t.Errorf("inst_sge ran %d times after a reboot, want 1", n)
	}
	ocsExpectFile(t, "queue settings after a reboot, wanted once", filepath.Join(state, "mattr.calls"),
		"-mattr queue slots 999 all.q\n-mattr queue rerun TRUE all.q\n")
	ocsExpectFile(t, "status after the second boot", filepath.Join(state, "status"), "ready\n")
	// Two boots add the settings for Open MPI to the default request file once.
	request := ocsReadFile(t, filepath.Join(root, "default", "common", "sge_request"))
	if n := strings.Count(request, ocsMPIRequest); n != 1 {
		t.Errorf("default request file after two boots has the Open MPI line %d times, want 1:\n%s", n, request)
	}
}

const ocsMPIRequest = "-v OMPI_MCA_orte_keep_fqdn_hostnames=1,PRTE_MCA_prte_keep_fqdn_hostnames=1\n"

// With TLS, qrsh -inherit needs the full host name, which Open MPI only
// passes when told to. Jobs get the settings from the default request file
// of the cluster, login shells from the profile.
func TestOCSOpenMPIHostNames(t *testing.T) {
	script := ocsBootScript(t, ocsQmasterConfig(t), ocsQmasterDir, "qmaster-init.sh")
	dir := t.TempDir()
	request := filepath.Join(dir, "sge_request")
	run := func() {
		t.Helper()
		if got := ocsRunBash(t, script, "qm_default_request '"+request+"'"); got.code != 0 {
			t.Fatalf("qm_default_request: exit %d, stderr %s", got.code, got.stderr)
		}
	}

	// A file that does not exist yet.
	run()
	if got := ocsReadFile(t, request); !strings.HasSuffix(got, ocsMPIRequest) || !strings.HasPrefix(got, "#") {
		t.Errorf("new default request file: %q", got)
	}

	// The content of an administrator is kept, a second run adds nothing.
	existing := "# default requests\n-l h_rt=24:00:00\n"
	if err := os.WriteFile(request, []byte(existing), 0o600); err != nil {
		t.Fatal(err)
	}
	run()
	run()
	got := ocsReadFile(t, request)
	if !strings.HasPrefix(got, existing) || strings.Count(got, ocsMPIRequest) != 1 {
		t.Errorf("default request file with existing content: %q", got)
	}

	// A setting that is already there, with whatever value, is left alone
	// and only the missing one is added.
	changed := "-v OMPI_MCA_orte_keep_fqdn_hostnames=0\n"
	if err := os.WriteFile(request, []byte(changed), 0o600); err != nil {
		t.Fatal(err)
	}
	run()
	got = ocsReadFile(t, request)
	if !strings.HasPrefix(got, changed) || !strings.HasSuffix(got, "-v PRTE_MCA_prte_keep_fqdn_hostnames=1\n") ||
		strings.Count(got, "OMPI_MCA_orte_keep_fqdn_hostnames") != 1 {
		t.Errorf("default request file with a changed setting: %q", got)
	}

	// The profile is the same on both kinds of hosts.
	for _, tc := range []struct{ config, dir, role string }{
		{ocsQmasterConfig(t), ocsQmasterDir, "qmaster-init.sh"},
		{ocsExecdConfig(t), ocsExecdDir, "execd-init.sh"},
	} {
		profile := filepath.Join(dir, "profile-"+tc.role)
		got := ocsRunBash(t, ocsBootScript(t, tc.config, tc.dir, tc.role),
			"OCS_PROFILE_FILE='"+profile+"'; ocs_write_profile; "+
				"env -i bash -c '. \"$1\"; echo \"$OMPI_MCA_orte_keep_fqdn_hostnames $PRTE_MCA_prte_keep_fqdn_hostnames\"' bash '"+profile+"'")
		ocsExpectOutput(t, "profile of "+tc.role, got, "1 1")
		if !strings.Contains(ocsReadFile(t, profile), "/default/common/settings.sh") {
			t.Errorf("profile of %s no longer loads the settings of the cluster", tc.role)
		}
	}
}

func TestOCSQmasterBootRefusesForeignDirectory(t *testing.T) {
	root := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "thesis.txt")
	if err := os.WriteFile(file, []byte("years of work"), 0o600); err != nil {
		t.Fatal(err)
	}
	got := ocsQmasterMain(t, root, false)
	if got.code == 0 || !strings.Contains(got.stderr, "is not empty and holds no installation") {
		t.Errorf("a directory with other data must stop the boot: exit %d, stderr %q", got.code, got.stderr)
	}
	if n := ocsLines(t, root+".state/inst_sge.calls"); n != 0 {
		t.Error("nothing may be installed into a directory with other data")
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || ocsReadFile(t, file) != "years of work" {
		t.Errorf("the directory was changed: %v", entries)
	}
	if status := ocsReadFile(t, root+".state/status"); status != "failed\n" {
		t.Errorf("status: %q, want failed", status)
	}
}

// A failed installation leaves no ready marker, so execution hosts keep
// waiting, and the next boot starts over.
func TestOCSQmasterBootRepeatsFailedInstallation(t *testing.T) {
	root := filepath.Join(t.TempDir(), "ocs")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	got := ocsQmasterMain(t, root, true)
	if got.code == 0 || !strings.Contains(got.stderr, "inst_sge failed") {
		t.Fatalf("a failing inst_sge must stop the boot: exit %d, stderr %q", got.code, got.stderr)
	}
	if _, err := os.Stat(filepath.Join(root, ".ocs-ready")); !os.IsNotExist(err) {
		t.Error("a failed installation must not leave a ready marker")
	}
	if _, err := os.Stat(filepath.Join(root, ".ocs-installing")); err != nil {
		t.Error("a failed installation must leave the installing marker")
	}
	// The private TLS keys of the failed attempt, in the directory the test
	// uses in place of /var/lib/ocs.
	tlsKey := filepath.Join(root+".state", "tls", "private", "key.pem")
	if err := os.MkdirAll(filepath.Dir(tlsKey), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tlsKey, []byte("key"), 0o600); err != nil {
		t.Fatal(err)
	}

	got = ocsQmasterMain(t, root, false)
	if got.code != 0 {
		t.Fatalf("the boot after a failed installation failed: exit %d\nstdout: %s\nstderr: %s", got.code, got.stdout, got.stderr)
	}
	if !strings.Contains(got.stdout, "removing the incomplete installation") {
		t.Error("the remains of the failed installation must be removed first")
	}
	ocsCheckRepeatedInstallation(t, root, tlsKey)
}

func ocsCheckRepeatedInstallation(t *testing.T, root, tlsKey string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(root, ".ocs-ready")); err != nil {
		t.Error("the repeated installation must write the ready marker")
	}
	if n := ocsLines(t, root+".state/inst_sge.calls"); n != 2 {
		t.Errorf("inst_sge ran %d times, want 2", n)
	}
	if _, err := os.Stat(filepath.Dir(filepath.Dir(tlsKey))); !os.IsNotExist(err) {
		t.Error("the TLS keys of the failed installation must be removed")
	}
	if !strings.Contains(ocsReadFile(t, root+".state/systemctl.calls"), "stop ocs-qmaster.service\n") {
		t.Error("the unit of the failed qmaster must be stopped before the installation is repeated")
	}
	// Nothing outside the directories of the test may be named for removal.
	role := ocsReadFile(t, filepath.Join(ocsQmasterDir, "files/qmaster-init.sh"))
	if strings.Contains(role, "/var/lib/ocs\n") || strings.Contains(role, " /var/lib/ocs ") {
		t.Error("qmaster-init.sh must remove the TLS directory through QM_TLS_DIR, which tests replace")
	}
}

func TestOCSExecdReadyRefusesUntrustedKey(t *testing.T) {
	script := ocsBootScript(t, ocsExecdConfig(t), ocsExecdDir, "ocs-execd-ready.sh")
	dir := t.TempDir()
	key := filepath.Join(dir, "munge.key")
	if err := os.WriteFile(key, []byte("key"), 0o400); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.key")
	if err := os.Symlink(key, link); err != nil {
		t.Fatal(err)
	}
	trusted := func(owner, mode, path string) ocsShellResult {
		stubs := map[string]string{"stat": "echo " + owner + ":" + mode}
		return ocsRunStrict(t, script, stubs, "if ready_key_is_trusted '"+path+"'; then echo trusted; else echo refused; fi")
	}
	ocsExpectOutput(t, "key of root, mode 400", trusted("0", "400", key), "trusted")
	ocsExpectOutput(t, "key of the admin user", trusted("2000", "400", key), "refused")
	ocsExpectOutput(t, "key that others can read", trusted("0", "644", key), "refused")
	ocsExpectOutput(t, "symbolic link", trusted("0", "400", link), "refused")
	ocsExpectOutput(t, "missing key", trusted("0", "400", filepath.Join(dir, "none")), "refused")
	// The admin user owns sge_root and could put a link in place of .munge.
	linkDir := filepath.Join(t.TempDir(), "munge-link")
	if err := os.Symlink(dir, linkDir); err != nil {
		t.Fatal(err)
	}
	ocsExpectOutput(t, "key in a linked directory", trusted("0", "400", filepath.Join(linkDir, "munge.key")), "refused")
}

// ldconfig prints more than a pipe holds. A grep that leaves at the first
// match ends ldconfig with SIGPIPE, which pipefail reports as a failure:
// the boot script would then try to install OpenSSL 3 for 15 minutes.
func TestOCSOpenSSL3Detection(t *testing.T) {
	script := ocsBootScript(t, ocsExecdConfig(t), ocsExecdDir, "execd-init.sh")
	check := "if ocs_has_openssl3; then echo found; else echo missing; fi"
	many := `printf '\tlibssl.so.3 (libc6,x86-64) => /lib64/libssl.so.3\n'
for i in $(seq 1 6000); do printf '\tlibfiller%05d.so.1 (libc6,x86-64) => /lib64/libfiller%05d.so.1\n' "$i" "$i"; done`
	ocsExpectOutput(t, "library in a long list", ocsRunStrict(t, script, map[string]string{"ldconfig": many}, check), "found")
	none := `printf '\tlibssl.so.1.1 (libc6,x86-64) => /lib64/libssl.so.1.1\n'`
	ocsExpectOutput(t, "only OpenSSL 1.1", ocsRunStrict(t, script, map[string]string{"ldconfig": none}, check), "missing")
}

// The qmaster host accepts execution hosts from exec_host_cidr, so its
// local firewall has to let them in too.
func TestOCSFirewallTrustsExecutionHostNetwork(t *testing.T) {
	stubs := map[string]string{
		"systemctl": "exit 0",
		"firewall-cmd": `args="$*"
network="${args##*=}"
case "$args" in
  *--query-source=*) grep -q -x -e "$network" "$OCS_TEST_DIR/trusted" 2>/dev/null ;;
  *--add-source=*) echo "$network" >>"$OCS_TEST_DIR/trusted"; echo "add $network" ;;
  *--reload*) echo reload ;;
esac`,
	}
	qmaster := ocsBootScript(t, ocsQmasterConfig(t), ocsQmasterDir, "qmaster-init.sh")
	run := "ocs_log() { :; }; ocs_configure_firewall"
	got := ocsRunStrict(t, qmaster, stubs, "OCS_EXEC_HOST_CIDR=10.8.0.0/16; "+run+"; "+run)
	ocsExpectOutput(t, "qmaster host, other network for execution hosts, two boots", got,
		"add 10.0.0.0/20\nadd 10.8.0.0/16\nreload")
	got = ocsRunStrict(t, qmaster, stubs, run)
	ocsExpectOutput(t, "qmaster host, execution hosts in the subnetwork", got, "add 10.0.0.0/20\nreload")
	// The configuration of an execution host has no such setting.
	execd := ocsBootScript(t, ocsExecdConfig(t), ocsExecdDir, "execd-init.sh")
	ocsExpectOutput(t, "execution host", ocsRunStrict(t, execd, stubs, run), "add 10.0.0.0/20\nreload")
	stubs["systemctl"] = "exit 3"
	ocsExpectOutput(t, "no firewalld", ocsRunStrict(t, execd, stubs, run), "")
}

// setsebool -P rebuilds the SELinux policy, so it runs only when needed.
func TestOCSSELinuxBooleanIsSetOnce(t *testing.T) {
	script := ocsBootScript(t, ocsExecdConfig(t), ocsExecdDir, "execd-init.sh")
	stubs := map[string]string{
		"selinuxenabled": "exit 0",
		"getsebool":      `echo "use_nfs_home_dirs --> off"`,
		"setsebool":      `echo "setsebool $*"`,
	}
	ocsExpectOutput(t, "boolean off", ocsRunStrict(t, script, stubs, "ocs_configure_selinux"), "setsebool -P use_nfs_home_dirs 1")
	stubs["getsebool"] = `echo "use_nfs_home_dirs --> on"`
	ocsExpectOutput(t, "boolean on", ocsRunStrict(t, script, stubs, "ocs_configure_selinux"), "")
	stubs["selinuxenabled"] = "exit 1"
	ocsExpectOutput(t, "SELinux disabled", ocsRunStrict(t, script, stubs, "ocs_configure_selinux"), "")
}

// A file server that was unreachable at boot is mounted when it is back,
// and a host with its file system does not mount again.
func TestOCSSharedFileSystemIsMountedLate(t *testing.T) {
	script := ocsBootScript(t, ocsExecdConfig(t), ocsExecdDir, "execd-init.sh")
	stubs := map[string]string{
		"findmnt": `cat "$OCS_TEST_DIR/fstype"`,
		"timeout": `shift; "$@"`,
		"mount":   `echo "mount $*" >>"$OCS_TEST_DIR/mount.calls"; echo "$OCS_NEXT_FSTYPE" >"$OCS_TEST_DIR/fstype"`,
	}
	check := `if ocs_mount_shared /home/ocs; then echo shared; else echo local; fi; cat "$OCS_TEST_DIR/mount.calls" 2>/dev/null || true`
	got := ocsRunStrict(t, script, stubs, `echo xfs >"$OCS_TEST_DIR/fstype"; export OCS_NEXT_FSTYPE=nfs4; `+check)
	ocsExpectOutput(t, "file server back", got, "shared\nmount -a -t nfs,nfs4,lustre")
	got = ocsRunStrict(t, script, stubs, `echo xfs >"$OCS_TEST_DIR/fstype"; export OCS_NEXT_FSTYPE=xfs; `+check)
	ocsExpectOutput(t, "file server still away", got, "local\nmount -a -t nfs,nfs4,lustre")
	got = ocsRunStrict(t, script, stubs, `echo nfs >"$OCS_TEST_DIR/fstype"; export OCS_NEXT_FSTYPE=nfs; `+check)
	ocsExpectOutput(t, "already mounted", got, "shared")
}

// A file system that squashes root can let root create a file in a
// directory everybody may write to. The file then belongs to nobody.
func TestOCSRootSquashIsDetected(t *testing.T) {
	script := ocsBootScript(t, ocsQmasterConfig(t), ocsQmasterDir, "qmaster-init.sh")
	root := t.TempDir()
	check := "qm_check_root_can_write '" + root + "'; echo writable"
	ocsExpectOutput(t, "file of root", ocsRunStrict(t, script, map[string]string{"stat": "echo 0"}, check), "writable")
	got := ocsRunStrict(t, script, map[string]string{"stat": "echo 65534"}, check)
	if got.code == 0 || !strings.Contains(got.stderr, "squashes root") {
		t.Errorf("a file of nobody must stop the boot: exit %d, stderr %q", got.code, got.stderr)
	}
	got = ocsRunStrict(t, script, map[string]string{"touch": "exit 1"}, check)
	if got.code == 0 || !strings.Contains(got.stderr, "root cannot write") {
		t.Errorf("a read-only directory must stop the boot: exit %d, stderr %q", got.code, got.stderr)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Errorf("the check must leave nothing behind: %v %v", entries, err)
	}
}

// The timer runs the watch script in a oneshot service. A qmaster started
// by the script itself would be a process of that service, and systemd
// ends those when the script is done.
func TestOCSQmasterWatchStartsOnlyThroughSystemd(t *testing.T) {
	script := ocsBootScript(t, ocsQmasterConfig(t), ocsQmasterDir, "qmaster-init.sh")
	dir := t.TempDir()
	got := ocsRunStrict(t, script, map[string]string{"systemctl": "exit 0"},
		"QM_WATCH_SCRIPT='"+dir+"/watch'; QM_UNIT_DIR='"+dir+"'; qm_install_watch")
	if got.code != 0 {
		t.Fatalf("exit %d: %s", got.code, got.stderr)
	}
	watch := ocsReadFile(t, filepath.Join(dir, "watch"))
	if strings.Contains(watch, "sgemaster") {
		t.Errorf("the watch script must not call sgemaster itself:\n%s", watch)
	}
	for _, line := range []string{
		"systemctl start munge.service",
		"systemctl start \"ocs-qmaster.service\"",
		// A mount that hangs must not hold up the timer.
		"[ -f \"/home/ocs/.ocs-ready\" ] || timeout 15 mount -a -t nfs,nfs4,lustre 2>/dev/null || true",
	} {
		if !strings.Contains(watch, line+"\n") {
			t.Errorf("the watch script lacks the line %s:\n%s", line, watch)
		}
	}
	unit := ocsReadFile(t, filepath.Join(dir, "ocs-qmaster-watch.service"))
	if !strings.Contains(unit, "Type=oneshot\nTimeoutStartSec=90\n") {
		t.Errorf("the watch service needs a time limit:\n%s", unit)
	}
}
