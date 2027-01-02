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

"""Tests for the DDN EXAScaler Lustre and WEKA client templates and modules."""

import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile
import unittest

import yaml

REPO_ROOT = Path(__file__).resolve().parents[1]
DDN_MODULE = REPO_ROOT / "modules/file-system/pre-existing-network-storage"
DDN_INSTALL = DDN_MODULE / "templates/ddn_exascaler_luster_client_install.tftpl"
WEKA_MODULE = REPO_ROOT / "community/modules/file-system/weka-client"
WEKA_TEMPLATES = WEKA_MODULE / "templates"

TOOL = '#!/bin/sh\necho "$@" >>"$TEST_DIR/tool.log"\n'
TOOL_SHA256 = hashlib.sha256(TOOL.encode()).hexdigest()


def render(template: Path, **values: str) -> str:
    """Renders a template that only uses ${name} and the $${ escape."""
    text = re.sub(r"(?<!\$)\$\{(\w+)\}", lambda m: values[m[1]], template.read_text())
    return text.replace("$${", "${")


def _terraform_version() -> tuple[int, ...] | None:
    """Returns the installed Terraform version tuple, or None if unavailable."""
    terraform = shutil.which("terraform")
    if terraform is None:
        return None
    env = {k: v for k, v in os.environ.items() if not k.startswith("TF_")}
    env["CHECKPOINT_DISABLE"] = "1"
    res = subprocess.run(
        [terraform, "version", "-json"],
        env=env,
        stdin=subprocess.DEVNULL,
        capture_output=True,
        text=True,
        timeout=10,
        check=False,
    )
    if res.returncode != 0:
        return None
    try:
        version = json.loads(res.stdout)["terraform_version"].split("-", 1)[0]
        return tuple(int(part) for part in version.split("."))
    except (KeyError, ValueError, TypeError):
        return None


class ScriptTestCase(unittest.TestCase):
    """Runs a rendered script with stub commands first on PATH."""

    def reset_dir(self) -> None:
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.dir = Path(tmp.name)
        (self.dir / "bin").mkdir()
        (self.dir / "tmp").mkdir()

    def stub(self, name: str, body: str) -> None:
        path = self.dir / "bin" / name
        path.write_text(body)
        path.chmod(0o755)

    def run_script(
        self, shell: str, script: str, paths: dict[str, str]
    ) -> subprocess.CompletedProcess[str]:
        for real, fake in paths.items():
            script = script.replace(real, str(self.dir / fake))
        env = {
            **os.environ,
            "LC_ALL": "C",
            "TMPDIR": str(self.dir / "tmp"),
            "PATH": f"{self.dir}/bin:{os.environ.get('PATH', '')}",
            "TEST_DIR": str(self.dir),
        }
        return subprocess.run(
            [shell, "-c", script], env=env, capture_output=True, text=True, timeout=30, check=False
        )


class DdnInstallTest(ScriptTestCase):

    def install(
        self, protocol: str = "http", sha256: str = "", curl_exit: int = 0
    ) -> subprocess.CompletedProcess[str]:
        self.reset_dir()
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
        if shutil.which("sha256sum") is None:
            self.stub(
                "sha256sum",
                f"#!{sys.executable}\n"
                "import hashlib, pathlib, sys\n"
                "for line in sys.stdin:\n"
                "    expected, path = line.rstrip('\\r\\n').split('  ', 1)\n"
                "    actual = hashlib.sha256(pathlib.Path(path).read_bytes()).hexdigest()\n"
                "    if actual != expected.lower():\n"
                "        sys.stderr.write('sha256sum: WARNING: 1 computed checksum did NOT match\\n')\n"
                "        sys.exit(1)\n",
            )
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
                curl_lines = (self.dir / "curl.log").read_text().splitlines()
                self.assertEqual(len(curl_lines), 1)
                self.assertIn(
                    f"-fsSL --connect-timeout 10 --max-time 30 --proto ={protocol},https"
                    f" {protocol}://10.0.0.2/client-setup-tool",
                    curl_lines[0],
                )
                conf = json.loads((self.dir / "esc-client.conf").read_text())
                self.assertEqual(conf["MountConfig"]["PackageSource"], f"{protocol}://10.0.0.2/client-packages")
                self.assertIn("auto setup", (self.dir / "tool.log").read_text())
                self.assertEqual(list((self.dir / "tmp").iterdir()), [])

    def test_does_not_run_unverified_tool(self) -> None:
        for name, sha256, curl_exit, attempts, expected_err, expected_rc in (
            ("digest mismatch", "0" * 64, 0, 1, "did NOT match", None),
            ("failed download", "", 18, 10, "", 1),
        ):
            with self.subTest(name):
                res = self.install(sha256=sha256, curl_exit=curl_exit)
                if expected_rc is not None:
                    self.assertEqual(res.returncode, expected_rc, res.stderr)
                else:
                    self.assertNotEqual(res.returncode, 0)
                if expected_err:
                    self.assertIn(expected_err, res.stderr)
                self.assertEqual(len((self.dir / "curl.log").read_text().splitlines()), attempts)
                self.assertFalse((self.dir / "bin/esc-client").exists())
                self.assertFalse((self.dir / "tool.log").exists())
                self.assertEqual(list((self.dir / "tmp").iterdir()), [])


class WekaInstallTest(unittest.TestCase):

    def tasks(self, protocol: str = "http", sha256: str = "") -> dict[str, dict]:
        playbook = yaml.safe_load(render(
            WEKA_TEMPLATES / "install-weka-client.yaml.tftpl",
            server_ip="10.0.0.3", installer_protocol=protocol, installer_sha256=sha256,
        ))
        return {t["name"]: t for t in playbook[0]["tasks"]}

    def test_download(self) -> None:
        for protocol, sha256 in (("http", ""), ("https", TOOL_SHA256)):
            with self.subTest(protocol=protocol, sha256=sha256):
                tasks = self.tasks(protocol, sha256)
                names = list(tasks)
                download = tasks["Download WEKA client"]["ansible.builtin.command"]["argv"]
                self.assertEqual(
                    download,
                    [
                        "curl",
                        "-fsSL",
                        "--connect-timeout",
                        "10",
                        "--max-time",
                        "60",
                        "--proto",
                        f"={protocol},https",
                        f"{protocol}://10.0.0.3:14000/dist/v1/install",
                        "-o",
                        "{{ install_script.path }}",
                    ],
                )
                stat_task = tasks["Compute WEKA client installer checksum"]
                self.assertEqual(stat_task["ansible.builtin.stat"]["checksum_algorithm"], "sha256")
                self.assertIn(f"'{sha256}' != ''", stat_task["when"])
                verify_task = tasks["Verify WEKA client installer checksum"]
                self.assertEqual(
                    verify_task["ansible.builtin.assert"]["that"],
                    f"install_script_stat.stat.checksum == '{sha256}'",
                )
                self.assertIn(f"'{sha256}' != ''", verify_task["when"])
                chmod_task = tasks["Make WEKA installation script executable"]
                self.assertEqual(chmod_task["ansible.builtin.file"]["mode"], "0700")
                self.assertLess(
                    names.index("Download WEKA client"),
                    names.index("Compute WEKA client installer checksum"),
                )
                self.assertLess(
                    names.index("Compute WEKA client installer checksum"),
                    names.index("Verify WEKA client installer checksum"),
                )
                self.assertLess(
                    names.index("Verify WEKA client installer checksum"),
                    names.index("Make WEKA installation script executable"),
                )
                self.assertLess(
                    names.index("Make WEKA installation script executable"),
                    names.index("Run WEKA installation script"),
                )

    def test_version_handling(self) -> None:
        tasks = self.tasks()
        uri = tasks["Read metadata network_storage information"]["ansible.builtin.uri"]
        self.assertIs(uri.get("return_content"), True)
        self.assertEqual(
            tasks["Set WEKA version from metadata server"]["ansible.builtin.set_fact"]["weka_version"],
            "{{ get_weka_version.content | trim }}",
        )
        client_ver = tasks["Get version of WEKA installation client"]
        self.assertEqual(client_ver["ansible.builtin.command"]["argv"], ["weka", "-v"])
        self.assertEqual(client_ver["when"], "get_weka_version.status == 404")
        self.assertEqual(
            tasks["Set WEKA version from WEKA installation client"]["ansible.builtin.set_fact"]["weka_version"],
            "{{ get_weka_client_version.stdout | trim | regex_replace('^[^0-9]*', '') }}",
        )

        condition = tasks["Validate WEKA version"]["ansible.builtin.assert"]["that"]
        pattern = condition.split("'")[1]
        for version, valid in (
            ("4.4.1", True),
            ("4", True),
            ("4.2.7.64-hotfix1", True),
            ("4.3.5-rc1", True),
            ("3.6.2.5-rdma-beta", True),
            ("", False),
            ("4.4.1\n", False),
            (" 4.4.1 ", False),
            ("4.4.1;id", False),
            ("--help", False),
        ):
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
        self.reset_dir()
        values = {f"attributes/weka-{k}": v for k, v in metadata.items()}
        for nic in "01289":
            values[f"network-interfaces/{nic}/ip"] = f"10.{nic}.0.5"
            values[f"network-interfaces/{nic}/subnetmask"] = "255.255.255.0"
            values[f"network-interfaces/{nic}/gateway"] = f"10.{nic}.0.1"
        for key, value in values.items():
            path = self.dir / "instance" / key
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(value)
        (self.dir / "net/eth0").mkdir(parents=True)
        (self.dir / "hosts").touch()
        self.stub("curl", '#!/bin/bash\ncat "${!#}" 2>/dev/null\n')
        self.stub("ip", "#!/bin/sh\necho 'inet 10.0.0.5/24'\n")
        self.stub("service", "#!/bin/sh\n")
        self.stub("mount", '#!/bin/sh\nprintf "%s\\n" "$@" >"$TEST_DIR/mount.log"\n')
        if sys.platform != "linux":
            self.stub(
                "sed",
                f"#!{sys.executable}\n"
                "import pathlib, re, sys\n"
                "if '-i' in sys.argv:\n"
                "    _, host, _, _, repl, _ = sys.argv[-2].split('/')\n"
                "    path = pathlib.Path(sys.argv[-1])\n"
                "    path.write_text(\n"
                "        re.sub(rf'^[0-9.]+ {re.escape(host)}', repl, path.read_text(encoding='utf-8'), flags=re.M),\n"
                "        encoding='utf-8',\n"
                "    )\n"
                "else:\n"
                "    m = re.search(r'inet ([0-9.]+)/', sys.stdin.read())\n"
                "    sys.stdout.write((m.group(1) + '\\n') if m else '')\n",
            )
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
        padded_nics = ["-o", "net=eth1/10.1.0.5/24/10.1.0.1", "-o", "net=eth9/10.9.0.5/24/10.9.0.1"]
        cases: tuple[tuple[dict[str, str], list[str]], ...] = (
            ({}, ["-o", "net=udp"]),
            ({"options": "a=1 * --bind"}, ["-o", "net=udp", "-o", "a=1 * --bind"]),
            (
                {"mode": "dpdk", "data_interfaces": "1,2", "options": "num_cores=2"},
                ["-o", "mgmt_ip=10.0.0.5", *nics, "-o", "num_cores=2"],
            ),
            (
                {"mode": "dpdk", "mgmt_interface": " 08 ", "data_interfaces": "01, 09", "options": "num_cores=2"},
                ["-o", "mgmt_ip=10.8.0.5", *padded_nics, "-o", "num_cores=2"],
            ),
        )
        for metadata, expected in cases:
            with self.subTest(metadata):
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
                res = self.mount(**metadata)
                self.assertNotEqual(res.returncode, 0)
                self.assertIn("Invalid weka-", res.stderr)
                self.assertFalse((self.dir / "evaluated").exists())
                self.assertFalse((self.dir / "mount.log").exists())


@unittest.skipUnless((_terraform_version() or ()) >= (1, 12, 2), "requires terraform >= 1.12.2")
class TerraformModuleTest(unittest.TestCase):
    """Verifies Terraform variable validation, null defaults, and outputs.tf wiring offline."""

    def _run_tf(self, workdir: Path, *args: str) -> subprocess.CompletedProcess[str]:
        home = workdir / "home"
        home.mkdir(exist_ok=True)
        cli_cfg = workdir / "cli.tfrc"
        cli_cfg.touch()
        env = {k: v for k, v in os.environ.items() if not k.startswith("TF_")}
        env.update({
            "HOME": str(home),
            "TF_CLI_CONFIG_FILE": str(cli_cfg),
            "CHECKPOINT_DISABLE": "1",
            "TF_IN_AUTOMATION": "1",
        })
        return subprocess.run(
            ["terraform", *args],
            cwd=workdir,
            env=env,
            stdin=subprocess.DEVNULL,
            capture_output=True,
            text=True,
            timeout=30,
            check=False,
        )

    def test_renders_defaults_nulls_and_https(self) -> None:
        ddn_base = {
            "source": str(DDN_MODULE),
            "fs_type": "lustre",
            "server_ip": "10.0.0.2@tcp",
            "remote_mount": "/fs",
            "local_mount": "/mnt",
        }
        weka_base = {
            "source": str(WEKA_MODULE),
            "server_ip": "10.0.0.3",
            "remote_mount": "default",
        }
        modules = {
            "ddn_default": ddn_base,
            "ddn_null_obj": {**ddn_base, "lustre_options": None},
            "ddn_null_fields": {
                **ddn_base,
                "lustre_options": {"installer_protocol": None, "client_setup_tool_sha256": None},
            },
            "ddn_https": {
                **ddn_base,
                "lustre_options": {
                    "installer_protocol": "https",
                    "client_setup_tool_sha256": TOOL_SHA256.upper(),
                },
            },
            "weka_default": weka_base,
            "weka_null": {**weka_base, "installer_protocol": None, "installer_sha256": None},
            "weka_https": {
                **weka_base,
                "installer_protocol": "https",
                "installer_sha256": TOOL_SHA256.upper(),
            },
        }
        config = {
            "module": modules,
            "output": {name: {"value": f"${{module.{name}.client_install_runner.content}}"} for name in modules},
        }
        with tempfile.TemporaryDirectory() as tmp:
            workdir = Path(tmp)
            (workdir / "main.tf.json").write_text(json.dumps(config))
            init = self._run_tf(workdir, "init", "-backend=false", "-input=false", "-no-color")
            self.assertEqual(init.returncode, 0, init.stderr)
            apply = self._run_tf(workdir, "apply", "-auto-approve", "-input=false", "-no-color")
            self.assertEqual(apply.returncode, 0, apply.stderr)
            out = self._run_tf(workdir, "output", "-json")
            self.assertEqual(out.returncode, 0, out.stderr)
            rendered = {k: v["value"] for k, v in json.loads(out.stdout).items()}

        self.assertEqual(rendered["ddn_null_obj"], rendered["ddn_default"])
        self.assertEqual(rendered["ddn_null_fields"], rendered["ddn_default"])
        self.assertIn('"PackageSource": "http://10.0.0.2/client-packages"', rendered["ddn_default"])
        self.assertIn("--proto '=http,https'", rendered["ddn_default"])
        self.assertIn("http://10.0.0.2/client-setup-tool", rendered["ddn_default"])
        self.assertIn('"PackageSource": "https://10.0.0.2/client-packages"', rendered["ddn_https"])
        self.assertIn("--proto '=https,https'", rendered["ddn_https"])
        self.assertIn("https://10.0.0.2/client-setup-tool", rendered["ddn_https"])
        self.assertIn(TOOL_SHA256.upper(), rendered["ddn_https"])

        self.assertEqual(rendered["weka_null"], rendered["weka_default"])
        weka_default_tasks = {t["name"]: t for t in yaml.safe_load(rendered["weka_default"])[0]["tasks"]}
        weka_https_tasks = {t["name"]: t for t in yaml.safe_load(rendered["weka_https"])[0]["tasks"]}
        self.assertIn("=http,https", weka_default_tasks["Download WEKA client"]["ansible.builtin.command"]["argv"])
        self.assertIn(
            "http://10.0.0.3:14000/dist/v1/install",
            weka_default_tasks["Download WEKA client"]["ansible.builtin.command"]["argv"],
        )
        self.assertIn("'' != ''", weka_default_tasks["Verify WEKA client installer checksum"]["when"])
        self.assertIn("=https,https", weka_https_tasks["Download WEKA client"]["ansible.builtin.command"]["argv"])
        self.assertIn(
            "https://10.0.0.3:14000/dist/v1/install",
            weka_https_tasks["Download WEKA client"]["ansible.builtin.command"]["argv"],
        )
        self.assertEqual(
            weka_https_tasks["Verify WEKA client installer checksum"]["ansible.builtin.assert"]["that"],
            f"install_script_stat.stat.checksum == '{TOOL_SHA256}'",
        )

    def test_rejects_invalid_inputs(self) -> None:
        cases: tuple[tuple[str, dict[str, object], tuple[tuple[dict[str, object], str], ...]], ...] = (
            (
                "ddn",
                {
                    "source": str(DDN_MODULE),
                    "fs_type": "lustre",
                    "server_ip": "10.0.0.2@tcp",
                    "remote_mount": "/fs",
                },
                (
                    ({"lustre_options": {"installer_protocol": ""}}, 'lustre_options.installer_protocol must be "https" or "http".'),
                    ({"lustre_options": {"installer_protocol": "ftp"}}, 'lustre_options.installer_protocol must be "https" or "http".'),
                    ({"lustre_options": {"client_setup_tool_sha256": "abc123"}}, "lustre_options.client_setup_tool_sha256 must be empty or 64 hexadecimal characters."),
                    ({"lustre_options": {"client_setup_tool_sha256": "g" * 64}}, "lustre_options.client_setup_tool_sha256 must be empty or 64 hexadecimal characters."),
                ),
            ),
            (
                "weka",
                {"source": str(WEKA_MODULE), "server_ip": "10.0.0.3", "remote_mount": "default"},
                (
                    ({"installer_protocol": ""}, 'installer_protocol must be "https" or "http".'),
                    ({"installer_protocol": "ftp"}, 'installer_protocol must be "https" or "http".'),
                    ({"installer_sha256": "abc123"}, "installer_sha256 must be empty or 64 hexadecimal characters."),
                    ({"installer_sha256": "g" * 64}, "installer_sha256 must be empty or 64 hexadecimal characters."),
                ),
            ),
        )
        for module_name, base_cfg, invalid_inputs in cases:
            with tempfile.TemporaryDirectory() as tmp:
                workdir = Path(tmp)
                (workdir / "main.tf.json").write_text(json.dumps({"module": {"target": base_cfg}}))
                init = self._run_tf(workdir, "init", "-backend=false", "-input=false", "-no-color")
                self.assertEqual(init.returncode, 0, init.stderr)
                for overrides, expected_error in invalid_inputs:
                    with self.subTest(module=module_name, overrides=overrides):
                        (workdir / "main.tf.json").write_text(
                            json.dumps({"module": {"target": {**base_cfg, **overrides}}})
                        )
                        plan = self._run_tf(workdir, "plan", "-input=false", "-no-color")
                        self.assertNotEqual(plan.returncode, 0)
                        self.assertIn(expected_error, " ".join(plan.stderr.split()))


if __name__ == "__main__":
    unittest.main()
