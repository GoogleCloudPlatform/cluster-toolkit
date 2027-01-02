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

"""Tests for the DDN EXAScaler Lustre and WEKA client templates."""

import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import tempfile
import unittest

import yaml

REPO_ROOT = Path(__file__).resolve().parents[1]
DDN_INSTALL = REPO_ROOT / (
    "modules/file-system/pre-existing-network-storage/templates/"
    "ddn_exascaler_luster_client_install.tftpl"
)
WEKA_TEMPLATES = REPO_ROOT / "community/modules/file-system/weka-client/templates"

TOOL = '#!/bin/sh\necho "$@" >>"$TEST_DIR/tool.log"\n'
TOOL_SHA256 = hashlib.sha256(TOOL.encode()).hexdigest()


def render(template: Path, **values: str) -> str:
    """Renders a template that only uses ${name} and the $${ escape."""
    text = re.sub(r"(?<!\$)\$\{(\w+)\}", lambda m: values[m[1]], template.read_text())
    return text.replace("$${", "${")


class ScriptTestCase(unittest.TestCase):
    """Runs a rendered script with stub commands first on PATH."""

    def setUp(self) -> None:
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.dir = Path(tmp.name)
        (self.dir / "bin").mkdir()

    def stub(self, name: str, body: str) -> None:
        path = self.dir / "bin" / name
        path.write_text(body)
        path.chmod(0o755)

    def run_script(self, shell: str, script: str, paths: dict[str, str]) -> subprocess.CompletedProcess[str]:
        for real, fake in paths.items():
            script = script.replace(real, str(self.dir / fake))
        env = {**os.environ, "PATH": f"{self.dir}/bin:{os.environ['PATH']}", "TEST_DIR": str(self.dir)}
        return subprocess.run(
            [shell, "-c", script], env=env, capture_output=True, text=True, timeout=30, check=False
        )


class DdnInstallTest(ScriptTestCase):

    def install(self, protocol: str = "http", sha256: str = "", curl_exit: int = 0) -> subprocess.CompletedProcess[str]:
        (self.dir / "filesystems").write_text("ext4\n")
        (self.dir / "fstab.last").touch()
        (self.dir / "tool").write_text(TOOL)
        self.stub("sleep", "#!/bin/sh\n")
        # Writes the tool even when it fails, like an interrupted download.
        self.stub("curl", f"""#!/bin/sh
echo "$@" >>"$TEST_DIR/curl.log"
while [ "$1" != -o ]; do shift; done
cat "$TEST_DIR/tool" >"$2"
exit {curl_exit}
""")
        script = render(
            DDN_INSTALL, server_ip="10.0.0.2", remote_mount="/fs", local_mount="/mnt",
            installer_protocol=protocol, client_setup_tool_sha256=sha256,
        )
        return self.run_script("sh", script, {
            "/proc/filesystems": "filesystems",
            "/etc": "",
            "/usr/sbin": "bin",
        })

    def test_installs_over_selected_protocol(self) -> None:
        for protocol, sha256 in (("http", ""), ("http", TOOL_SHA256), ("https", TOOL_SHA256.upper())):
            with self.subTest(protocol=protocol, sha256=sha256):
                res = self.install(protocol, sha256)
                self.assertEqual(res.returncode, 0, res.stderr)
                curl = (self.dir / "curl.log").read_text().splitlines()[-1]
                self.assertIn(f"--proto ={protocol},https {protocol}://10.0.0.2/client-setup-tool", curl)
                conf = json.loads((self.dir / "esc-client.conf").read_text())
                self.assertEqual(conf["MountConfig"]["PackageSource"], f"{protocol}://10.0.0.2/client-packages")
                self.assertIn("auto setup", (self.dir / "tool.log").read_text())

    def test_does_not_run_unverified_tool(self) -> None:
        for name, kwargs, attempts in (
            ("digest mismatch", {"sha256": "0" * 64}, 1),
            ("failed download", {"curl_exit": 18}, 10),
        ):
            with self.subTest(name):
                (self.dir / "curl.log").unlink(missing_ok=True)
                self.assertNotEqual(self.install(**kwargs).returncode, 0)
                self.assertEqual(len((self.dir / "curl.log").read_text().splitlines()), attempts)
                self.assertFalse((self.dir / "tool.log").exists())


class WekaInstallTest(unittest.TestCase):

    def tasks(self, protocol: str = "http", checksum: str = "") -> dict[str, dict]:
        playbook = yaml.safe_load(render(
            WEKA_TEMPLATES / "install-weka-client.yaml.tftpl",
            server_ip="10.0.0.3", installer_protocol=protocol, installer_checksum=checksum,
        ))
        return {t["name"]: t for t in playbook[0]["tasks"]}

    def test_download(self) -> None:
        for protocol, checksum in (("http", ""), ("https", "sha256:abc")):
            with self.subTest(protocol):
                download = self.tasks(protocol, checksum)["Download WEKA client"]["ansible.builtin.get_url"]
                self.assertEqual(download["url"], f"{protocol}://10.0.0.3:14000/dist/v1/install")
                self.assertEqual(download["checksum"], checksum)

    def test_version_handling(self) -> None:
        tasks = self.tasks()
        condition = tasks["Validate WEKA version"]["ansible.builtin.assert"]["that"]
        pattern = condition.split("'")[1]
        for version, valid in (("4.4.1", True), ("4", True), ("", False), ("4.4.1;id", False), ("--help", False)):
            self.assertEqual(bool(re.match(pattern, version)), valid, version)

        names = list(tasks)
        for name, verb in (
            ("Download user-defined WEKA version", "get"),
            ("Set user-defined WEKA version", "set"),
            ("Prepare WEKA version", "prepare"),
        ):
            argv = tasks[name]["ansible.builtin.command"]["argv"]
            self.assertEqual(argv, ["weka", "version", verb, "{{ weka_version }}"])
            self.assertLess(names.index("Validate WEKA version"), names.index(name))


class WekaMountTest(ScriptTestCase):

    def mount(self, **metadata: str) -> subprocess.CompletedProcess[str]:
        values = {f"attributes/weka-{k}": v for k, v in metadata.items()}
        for nic in "012":
            values[f"network-interfaces/{nic}/ip"] = f"10.{nic}.0.5"
            values[f"network-interfaces/{nic}/subnetmask"] = "255.255.255.0"
            values[f"network-interfaces/{nic}/gateway"] = f"10.{nic}.0.1"
        for key, value in values.items():
            path = self.dir / "instance" / key
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(value)
        (self.dir / "net/eth0").mkdir(parents=True)
        (self.dir / "hosts").touch()
        self.stub("curl", '#!/bin/bash\ncat "${@: -1}" 2>/dev/null\n')
        self.stub("ip", "#!/bin/sh\necho 'inet 10.0.0.5/24'\n")
        self.stub("service", "#!/bin/sh\n")
        self.stub("mount", '#!/bin/sh\nprintf "%s\\n" "$@" >"$TEST_DIR/mount.log"\n')
        script = render(
            WEKA_TEMPLATES / "mount-weka.sh.tftpl", server_ip="10.0.0.3", remote_mount="default",
            local_mount=str(self.dir / "mnt"), mount_options="-o ro",
        )
        return self.run_script("bash", script, {
            "http://metadata.google.internal/computeMetadata/v1/instance": "instance",
            "/sys/class/net": "net",
            "/etc/hosts": "hosts",
        })

    def test_mount_arguments(self) -> None:
        nics = ["-o", "net=eth1/10.1.0.5/24/10.1.0.1", "-o", "net=eth2/10.2.0.5/24/10.2.0.1"]
        for metadata, expected in (
            ({}, ["-o", "net=udp"]),
            ({"options": "a=1 * --bind"}, ["-o", "net=udp", "-o", "a=1 * --bind"]),
            (
                {"mode": "dpdk", "data_interfaces": "1,2", "options": "num_cores=2"},
                ["-o", "mgmt_ip=10.0.0.5", *nics, "-o", "num_cores=2"],
            ),
        ):
            with self.subTest(metadata):
                self.setUp()
                res = self.mount(**metadata)
                self.assertEqual(res.returncode, 0, res.stderr)
                self.assertEqual(
                    (self.dir / "mount.log").read_text().splitlines(),
                    ["-t", "wekafs", "-o", "ro", *expected, "10.0.0.3/default", str(self.dir / "mnt")],
                )

    def test_rejects_non_numeric_interfaces(self) -> None:
        value = "a[$(touch $TEST_DIR/evaluated)]"
        for metadata in ({"mgmt_interface": value}, {"mode": "dpdk", "data_interfaces": f"1,{value}"}):
            with self.subTest(metadata):
                self.setUp()
                res = self.mount(**metadata)
                self.assertNotEqual(res.returncode, 0)
                self.assertIn("Invalid weka-", res.stdout)
                self.assertFalse((self.dir / "evaluated").exists())
                self.assertFalse((self.dir / "mount.log").exists())


if __name__ == "__main__":
    unittest.main()
