# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#      http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""Unit tests for tools/third_party_notices.py."""

import contextlib
import io
import json
import os
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.abspath(os.path.join(os.path.dirname(__file__), "..")))
sys.path.insert(0, os.path.abspath(os.path.dirname(__file__)))
import build_wheels as bw
import third_party_notices as tpn
from test_build_wheels import _write, fake_binary

# A stand-in for the go command: `go env GOROOT` and `go mod download -json`,
# answered from FAKE_GOROOT and the {"path@version": dir} map in FAKE_GO_MODULES.
# It runs as a script with a shebang line, so these tests need Linux or macOS.
FAKE_GO = """\
import json, os, sys
args = sys.argv[1:]
if args == ["env", "GOROOT"]:
    if os.environ["FAKE_GOROOT"] == "FAIL":
        print("partial output")
        sys.exit("go: broken install")
    print(os.environ["FAKE_GOROOT"])
elif args[:3] == ["mod", "download", "-json"]:
    modules = json.load(open(os.environ["FAKE_GO_MODULES"]))
    for arg in args[3:]:
        if modules.get(arg, "") is None:  # a module go doesn't report at all
            continue
        path, version = arg.split("@")
        info = {"Path": path, "Version": version}
        if arg in modules:
            info["Dir"] = modules[arg]
        else:
            info["Error"] = "module not found"
        print(json.dumps(info, indent="\\t"))
    sys.exit(1 if any(a not in modules for a in args[3:]) else 0)
else:
    sys.exit("unexpected go " + " ".join(args))
"""


@unittest.skipIf(os.name == "nt", "the fake go command is a script with a shebang line")
class NoticesTest(unittest.TestCase):

    def setUp(self):
        self._tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self._tmp.cleanup)
        self.tmp = self._tmp.name
        self.go = os.path.join(self.tmp, "go")
        _write(self.go, f"#!{sys.executable}\n{FAKE_GO}")
        os.chmod(self.go, 0o755)
        self.goroot = os.path.join(self.tmp, "goroot")
        _write(os.path.join(self.goroot, "LICENSE"), "Copyright 2009 The Go Authors.\n")
        _write(os.path.join(self.goroot, "PATENTS"), "Go patent grant\n")
        self.modules = {}
        self.add_module("example.com/a", "v1.0.0", {"LICENSE": "MIT License A\r\nCopyright A\r\n"})
        self.add_module("example.com/b", "v0.2.0",
                        {"LICENSE.txt": "Apache License B\n", "NOTICE": "Notice B\n",
                         "license.go": "package b\n", "README.md": "# b\n"})
        env = {"FAKE_GOROOT": self.goroot, "FAKE_GO_MODULES": self.modules_file}
        old = {k: os.environ.get(k) for k in env}
        os.environ.update(env)
        self.addCleanup(lambda: [os.environ.pop(k) if v is None else os.environ.update({k: v})
                                 for k, v in old.items()])

    @property
    def modules_file(self):
        return os.path.join(self.tmp, "modules.json")

    def add_module(self, path, version, files):
        root = os.path.join(self.tmp, "modcache", f"{path}@{version}")
        os.makedirs(root, exist_ok=True)
        for name, text in files.items():
            _write(os.path.join(root, name), text)
        self.modules[f"{path}@{version}"] = root
        _write(self.modules_file, json.dumps(self.modules))
        return root

    def binary(self, name="linux_amd64", **kw):
        return fake_binary(os.path.join(self.tmp, "bin", name), name, **kw)

    def notices(self, *binaries, **kw):
        return tpn.notices(list(binaries) or [self.binary()], self.go, self.tmp, **kw)

    def test_lists_go_and_every_module_with_its_license_files(self):
        text = self.notices()
        self.assertTrue(text.startswith("THIRD-PARTY SOFTWARE NOTICES FOR GCLUSTER\n"))
        index = text.split("\n" + tpn.RULE)[0]
        self.assertIn("Go (standard library and runtime) go1.26.10\n"
                      "example.com/a v1.0.0\nexample.com/b v0.2.0\n", index)
        self.assertIn("Copyright 2009 The Go Authors.", text)
        self.assertIn("Go patent grant", text)
        self.assertIn("Module: example.com/a v1.0.0\n"
                      "Source: https://proxy.golang.org/example.com/a/@v/v1.0.0.zip\n"
                      "File: LICENSE\n", text)
        self.assertIn("MIT License A\nCopyright A\n", text)
        self.assertNotIn("\r", text)
        for name in ("LICENSE.txt", "NOTICE"):
            self.assertIn(f"Module: example.com/b v0.2.0\nSource: "
                          f"https://proxy.golang.org/example.com/b/@v/v0.2.0.zip\nFile: {name}\n",
                          text)
        self.assertNotIn("package b", text)  # license.go is source code
        self.assertNotIn("# b", text)

    def test_output_passes_the_wheel_builder_check(self):
        binary = self.binary()
        bw.check_notices(self.notices(binary), [binary])

    def test_lists_modules_of_all_binaries_once(self):
        self.add_module("example.com/win", "v1.0.0", {"LICENSE": "Windows-only module\n"})
        linux = self.binary("linux_amd64")
        windows = self.binary("windows_amd64",
                              deps=(("example.com/a", "v1.0.0"), ("example.com/win", "v1.0.0")))
        text = self.notices(linux, windows)
        self.assertEqual(text.count("\nexample.com/a v1.0.0\n"), 1)
        self.assertIn("Windows-only module", text)
        bw.check_notices(text, [linux, windows])

    def test_same_binaries_give_identical_output(self):
        binary = self.binary()
        self.assertEqual(self.notices(binary), self.notices(binary))

    def test_replaced_module_uses_the_replacement_license(self):
        self.add_module("example.com/fork", "v0.1.1", {"LICENSE": "Fork license\n"})
        text = self.notices(self.binary(deps=(("example.com/old", "v0.1.0",
                                               "example.com/fork", "v0.1.1"),)))
        self.assertIn("Module: example.com/old v0.1.0\nReplaced by: example.com/fork v0.1.1\n"
                      "Source: https://proxy.golang.org/example.com/fork/@v/v0.1.1.zip\n", text)
        self.assertIn("Fork license", text)

    def test_replacement_by_the_same_module_passes_the_wheel_builder_check(self):
        binary = self.binary(deps=(("example.com/a", "v1.0.0", "example.com/a", "v1.0.0"),))
        text = self.notices(binary)
        self.assertIn("Module: example.com/a v1.0.0\nReplaced by: example.com/a v1.0.0\n", text)
        bw.check_notices(text, [binary])

    def test_source_address_escapes_upper_case(self):
        self.assertEqual(tpn.proxy_zip_url("github.com/Microsoft/go-winio", "v0.6.2"),
                         "https://proxy.golang.org/github.com/!microsoft/go-winio/@v/v0.6.2.zip")

    def test_local_replacement_is_an_error(self):
        # Go records version (devel) for a directory replacement; "" for older builds.
        for version in ("(devel)", ""):
            with self.subTest(version=version), \
                    self.assertRaisesRegex(ValueError, "local directory"):
                self.notices(self.binary(deps=(("example.com/a", "v1.0.0", "../a", version),)))

    def test_module_without_a_license_file_is_an_error(self):
        self.add_module("example.com/nolicense", "v1.0.0", {"README.md": "# no license\n"})
        with self.assertRaisesRegex(ValueError,
                                    r"no license file .*example\.com/nolicense@v1\.0\.0"):
            self.notices(self.binary(deps=(("example.com/nolicense", "v1.0.0"),)))

    def test_finds_license_files_by_name(self):
        names = ["LICENSE", "LICENSE.md", "LICENSE-APACHE", "MIT-LICENSE", "COPYING",
                 "COPYRIGHT", "NOTICE.txt", "NOTICES", "PATENTS", "UNLICENSE"]
        root = self.add_module("example.com/names", "v1.0.0",
                               {n: n + "\n" for n in names + ["license.go", "README.md",
                                                             "LICENSEE.md", "notices_test.go"]})
        self.assertEqual(tpn.license_files(root), sorted(names))

    def test_license_named_directory_is_not_a_license_file(self):
        # LICENSE matches the name pattern, so this exercises the isfile check.
        root = self.add_module("example.com/dir", "v1.0.0",
                               {"LICENSE/MIT.txt": "MIT\n", "LICENSES/MIT.txt": "MIT\n"})
        self.assertEqual(tpn.license_files(root), [])

    def test_module_go_cannot_find_is_an_error(self):
        with self.assertRaisesRegex(ValueError, r"cannot find .*example\.com/gone@v9\.9\.9"):
            self.notices(self.binary(deps=(("example.com/gone", "v9.9.9"),)))

    def test_reports_every_module_go_cannot_find(self):
        self.modules["example.com/silent@v1.0.0"] = None
        _write(self.modules_file, json.dumps(self.modules))
        binary = self.binary(deps=(("example.com/gone", "v9.9.9"),
                                   ("example.com/silent", "v1.0.0")))
        with self.assertRaises(ValueError) as cm:
            self.notices(binary)
        message = str(cm.exception)
        self.assertIn("example.com/gone@v9.9.9: module not found", message)
        self.assertIn("example.com/silent@v1.0.0: not reported", message)
        self.assertEqual(message.count("example.com/gone"), 1)

    def test_failed_go_env_is_an_error(self):
        os.environ["FAKE_GOROOT"] = "FAIL"
        with self.assertRaisesRegex(ValueError, "env GOROOT failed: go: broken install"):
            self.notices()

    def test_goroot_must_be_a_directory(self):
        # An empty GOROOT must not pick up ./LICENSE (the repository's own license).
        _write(os.path.join(self.tmp, "LICENSE"), "Apache License 2.0\n")
        cwd = os.getcwd()
        os.chdir(self.tmp)
        self.addCleanup(os.chdir, cwd)
        for goroot in ("", "goroot", os.path.join(self.tmp, "missing")):
            with self.subTest(goroot=goroot):
                os.environ["FAKE_GOROOT"] = goroot
                with self.assertRaisesRegex(ValueError, "not a Go install directory"):
                    self.notices()

    def test_go_license_is_required(self):
        os.remove(os.path.join(self.goroot, "LICENSE"))
        with self.assertRaisesRegex(ValueError, "no LICENSE file in GOROOT"):
            self.notices()
        with self.assertRaisesRegex(ValueError, "--go-license file not found"):
            self.notices(go_license=os.path.join(self.tmp, "missing"))
        license_file = os.path.join(self.tmp, "GO_LICENSE")
        _write(license_file, "Go license from elsewhere\n")
        self.assertIn("Go license from elsewhere", self.notices(go_license=license_file))

    def test_main_writes_the_file(self):
        out = os.path.join(self.tmp, "THIRD_PARTY_NOTICES.txt")
        stdout = io.StringIO()
        with contextlib.redirect_stdout(stdout):
            rc = tpn.main(["--go", self.go, "--repo-root", self.tmp, "--out", out, self.binary()])
        self.assertEqual(rc, 0)
        self.assertIn("Go and 2 modules", stdout.getvalue())
        with open(out, encoding="utf-8") as f:
            self.assertIn("Module: example.com/b v0.2.0", f.read())

    def test_main_reports_errors(self):
        out = os.path.join(self.tmp, "THIRD_PARTY_NOTICES.txt")
        for binary in [os.path.join(self.tmp, "missing"), self.binary(deps=(("x.io/y", "v1"),))]:
            with self.subTest(binary=binary), contextlib.redirect_stderr(io.StringIO()):
                self.assertEqual(tpn.main(["--go", self.go, "--repo-root", self.tmp,
                                           "--out", out, binary]), 1)
        self.assertFalse(os.path.exists(out))


if __name__ == "__main__":
    unittest.main()
