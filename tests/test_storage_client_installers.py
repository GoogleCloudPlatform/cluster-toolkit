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

"""Unit tests for DDN EXAScaler Lustre and WEKA client installer modules."""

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
DDN_MODULE_DIR = REPO_ROOT / "modules/file-system/pre-existing-network-storage"
DDN_TEMPLATE = DDN_MODULE_DIR / "templates/ddn_exascaler_luster_client_install.tftpl"
WEKA_MODULE_DIR = REPO_ROOT / "community/modules/file-system/weka-client"
WEKA_TEMPLATE = WEKA_MODULE_DIR / "templates/install-weka-client.yaml.tftpl"
WEKA_MOUNT_TEMPLATE = WEKA_MODULE_DIR / "templates/mount-weka.sh.tftpl"
MIN_TERRAFORM_VERSION = (1, 12, 2)
SUBPROCESS_TIMEOUT_S = 30
SAMPLE_SHA256 = "a" * 64


def _find_supported_terraform() -> str | None:
    tf = shutil.which("terraform")
    if not tf:
        return None
    try:
        res = subprocess.run(
            [tf, "version", "-json"],
            env={**os.environ, "CHECKPOINT_DISABLE": "1"},
            capture_output=True,
            text=True,
            timeout=10,
            check=False,
        )
        ver = json.loads(res.stdout).get("terraform_version", "") if res.returncode == 0 else ""
        parts = tuple(int(p) for p in ver.split("+", 1)[0].split("-", 1)[0].split("."))
    except (OSError, subprocess.TimeoutExpired, ValueError, AttributeError):
        return None
    return tf if parts >= MIN_TERRAFORM_VERSION else None


TERRAFORM_BIN = _find_supported_terraform()

_COND_RE = re.compile(
    r"%\{\s*if\s+([^~]+?)\s*~\}\n?((?:(?!%\{\s*if\b).)*?)%\{\s*endif\s*~\}\n?",
    re.DOTALL,
)
_CLAUSE_RE = re.compile(r'^\s*([a-zA-Z0-9_]+)\s*(==|!=)\s*"([^"]*)"\s*$')
_LOG_ARGV_SH = (
    'for arg in "$@"; do printf "%s\\0" "$arg" >>"$MOCK_ARGV_LOG"; done\n'
    'printf "\\n" >>"$MOCK_ARGV_LOG"\n'
)


def _write_executable(path: Path, content: str) -> None:
    path.write_text(content, encoding="utf-8")
    path.chmod(0o755)


def _read_argv_log(path: Path) -> list[list[str]]:
    return [
        [a.decode("utf-8") for a in rec.removesuffix(b"\x00").split(b"\x00")]
        for rec in path.read_bytes().split(b"\n")
        if rec
    ]


def _render_tftpl(template_text: str, variables: dict[str, str]) -> str:
    """Minimal Terraform templatefile renderer for simple if/endif and vars."""
    def _eval_cond(match: re.Match[str]) -> str:
        expr, body = match.groups()
        for clause in expr.split("&&"):
            m = _CLAUSE_RE.match(clause)
            if not m:
                raise ValueError(f"Unsupported template condition: {expr!r}")
            var_name, op, expected = m.groups()
            if (variables.get(var_name, "") == expected) != (op == "=="):
                return ""
        return body

    rendered = template_text
    while _COND_RE.search(rendered):
        rendered = _COND_RE.sub(_eval_cond, rendered)
    rendered = re.sub(
        r"\$\{jsonencode\(([a-zA-Z0-9_]+)\)\}",
        lambda m: json.dumps(variables.get(m.group(1), "")),
        rendered,
    )
    return re.sub(
        r"\$\{([a-zA-Z0-9_]+)\}",
        lambda m: variables.get(m.group(1), m.group(0)),
        rendered,
    )


class DDNExascalerClientInstallScriptTests(unittest.TestCase):
    """Hermetic /bin/sh tests for ddn_exascaler_luster_client_install.tftpl."""

    def setUp(self) -> None:
        tmpdir = tempfile.TemporaryDirectory()
        self.addCleanup(tmpdir.cleanup)
        self.tmp = Path(tmpdir.name)
        self.mock_bin, self.etc_dir, self.sbin_dir = (
            self.tmp / d for d in ("mock-bin", "etc", "sbin")
        )
        for d in (self.mock_bin, self.etc_dir, self.sbin_dir):
            d.mkdir()
        self.proc_fs = self.tmp / "proc_filesystems"
        self.proc_fs.write_text("nodev\tsysfs\next4\n", encoding="utf-8")
        self.curl_log = self.tmp / "curl.log"
        self.esc_log = self.tmp / "esc.log"
        self.payload_file = self.tmp / "payload.sh"
        payload = b'#!/bin/sh\necho "esc-client $*" >>"$MOCK_ESC_LOG"\n'
        self.payload_file.write_bytes(payload)
        self.payload_sha256 = hashlib.sha256(payload).hexdigest()
        _write_executable(self.mock_bin / "sleep", "#!/bin/sh\nexit 0\n")
        if shutil.which("sha256sum") is None:
            _write_executable(
                self.mock_bin / "sha256sum",
                "#!/usr/bin/env python3\n"
                "import hashlib, pathlib, sys\n"
                "for line in sys.stdin:\n"
                "    expected, path = line.rstrip('\\r\\n').split('  ', 1)\n"
                "    if hashlib.sha256(pathlib.Path(path).read_bytes()).hexdigest() != expected:\n"
                "        sys.stderr.write('sha256sum: WARNING: 1 computed checksum did NOT match\\n')\n"
                "        sys.exit(1)\n",
            )
        self._install_curl_mock(fail=False)

    def _install_curl_mock(self, *, fail: bool) -> None:
        body = (
            f"#!/bin/sh\n{_LOG_ARGV_SH}exit 22\n"
            if fail
            else (
                f"#!/bin/sh\n{_LOG_ARGV_SH}"
                'out=""; prev=""\n'
                'for arg in "$@"; do\n'
                '  if [ "$prev" = "-o" ]; then out="$arg"; fi; prev="$arg"\n'
                'done\ncp "$MOCK_PAYLOAD" "$out"\n'
            )
        )
        _write_executable(self.mock_bin / "curl", body)

    def _run_rendered_script(
        self,
        *,
        installer_protocol: str = "https",
        client_setup_tool_sha256: str = "",
        ca_cert_path: str = "",
    ) -> subprocess.CompletedProcess[str]:
        for p in (self.curl_log, self.esc_log, self.sbin_dir / "esc-client", self.etc_dir / "esc-client.conf"):
            p.unlink(missing_ok=True)
        (self.tmp / "fstab.last").write_text("# fstab.last\n", encoding="utf-8")

        rendered = _render_tftpl(
            DDN_TEMPLATE.read_text(encoding="utf-8"),
            {
                "server_ip": "10.0.0.10",
                "remote_mount": "/exacloud",
                "local_mount": "/scratch",
                "installer_protocol": installer_protocol,
                "client_setup_tool_sha256": client_setup_tool_sha256,
                "ca_cert_path": ca_cert_path.replace("'", "'\\''"),
            },
        )
        for src, dst in (
            ("/proc/filesystems", self.proc_fs),
            ("/etc/esc-client.conf", self.etc_dir / "esc-client.conf"),
            ("/usr/sbin/esc-client", self.sbin_dir / "esc-client"),
            ("/etc/fstab.last", self.tmp / "fstab.last"),
            ("/etc/fstab", self.tmp / "fstab"),
            ("/tmp/esc-client.XXXXXX", self.tmp / "esc-client.XXXXXX"),
        ):
            rendered = rendered.replace(src, str(dst))
        script = self.tmp / "install.sh"
        script.write_text(rendered, encoding="utf-8")

        env = {
            **os.environ,
            "LC_ALL": "C",
            "PATH": f"{self.mock_bin}:{self.sbin_dir}:{os.environ.get('PATH', '')}",
            "MOCK_ARGV_LOG": str(self.curl_log),
            "MOCK_ESC_LOG": str(self.esc_log),
            "MOCK_PAYLOAD": str(self.payload_file),
        }
        return subprocess.run(
            ["/bin/sh", str(script)],
            env=env,
            capture_output=True,
            text=True,
            timeout=SUBPROCESS_TIMEOUT_S,
            check=False,
        )

    def test_install_variants(self) -> None:
        ca_path = "/etc/ssl/certs/org's $(id) ca.pem"
        cases = [
            ("https_default", {}, {"--connect-timeout": "10", "--max-time": "30", "--proto": "=https", "--proto-redir": "=https"}, ("--tlsv1.2",), ("--cacert",)),
            ("https_custom_ca_quotes", {"ca_cert_path": ca_path}, {"--cacert": ca_path}, ("--tlsv1.2",), ()),
            ("https_matching_sha256", {"client_setup_tool_sha256": self.payload_sha256}, {}, ("--tlsv1.2",), ()),
            ("http_opt_in", {"installer_protocol": "http"}, {"--connect-timeout": "10", "--max-time": "30"}, (), ("--proto", "--cacert")),
        ]
        for name, kwargs, flag_values, present_flags, absent_flags in cases:
            with self.subTest(name=name):
                proto = kwargs.get("installer_protocol", "https")
                res = self._run_rendered_script(**kwargs)
                self.assertEqual(res.returncode, 0, msg=res.stderr)
                conf = json.loads((self.etc_dir / "esc-client.conf").read_text(encoding="utf-8"))
                self.assertEqual(conf["MountConfig"]["PackageSource"], f"{proto}://10.0.0.10/client-packages")
                curl_argv = _read_argv_log(self.curl_log)[0]
                self.assertIn(f"{proto}://10.0.0.10/client-setup-tool", curl_argv)
                for flag, expected in flag_values.items():
                    self.assertIn(flag, curl_argv)
                    self.assertEqual(curl_argv[curl_argv.index(flag) + 1], expected)
                for flag in present_flags:
                    self.assertIn(flag, curl_argv)
                for flag in absent_flags:
                    self.assertNotIn(flag, curl_argv)
                self.assertTrue((self.sbin_dir / "esc-client").exists())
                esc_calls = self.esc_log.read_text(encoding="utf-8")
                self.assertIn("auto setup --config", esc_calls)
                self.assertIn("unmount -m /scratch", esc_calls)

    def test_install_failures_block_execution(self) -> None:
        cases = [
            ("sha256_mismatch", False, {"client_setup_tool_sha256": "0" * 64}, 1, "did NOT match"),
            ("retry_exhaustion", True, {}, 10, "host CA trust store"),
        ]
        for name, fail_curl, kwargs, expected_attempts, stderr_hint in cases:
            with self.subTest(name=name):
                self._install_curl_mock(fail=fail_curl)
                res = self._run_rendered_script(**kwargs)
                self.assertNotEqual(res.returncode, 0)
                self.assertFalse((self.sbin_dir / "esc-client").exists())
                self.assertFalse(self.esc_log.exists())
                self.assertEqual(list(self.tmp.glob("esc-client.*")), [])
                self.assertEqual(len(_read_argv_log(self.curl_log)), expected_attempts)
                if stderr_hint:
                    self.assertIn(stderr_hint, res.stderr)

    def test_skips_when_lustre_already_in_proc_filesystems(self) -> None:
        self.proc_fs.write_text("nodev\tsysfs\nlustre\n", encoding="utf-8")
        res = self._run_rendered_script()
        self.assertEqual(res.returncode, 0, msg=res.stderr)
        self.assertFalse(self.curl_log.exists())


class WekaClientInstallTemplateTests(unittest.TestCase):
    """YAML structure tests for install-weka-client.yaml.tftpl."""

    def _render_and_parse(
        self, *, installer_protocol: str = "https", installer_sha256: str = "", ca_cert_path: str = ""
    ) -> list[dict]:
        rendered = _render_tftpl(
            WEKA_TEMPLATE.read_text(encoding="utf-8"),
            {
                "server_ip": "10.0.0.3",
                "installer_protocol": installer_protocol,
                "installer_sha256": installer_sha256,
                "ca_cert_path": ca_cert_path,
            },
        )
        parsed = yaml.safe_load(rendered)
        self.assertIsInstance(parsed, list)
        return parsed

    def test_download_task_variants(self) -> None:
        ca_path = '/etc/ssl/certs/weka "ca".pem'
        cases = [
            ("https_default", {}, None, None),
            ("https_sha256_and_ca", {"installer_sha256": SAMPLE_SHA256, "ca_cert_path": ca_path}, f"sha256:{SAMPLE_SHA256}", ca_path),
            ("http_opt_in", {"installer_protocol": "http", "ca_cert_path": "/etc/ssl/unused.pem"}, None, None),
        ]
        for name, kwargs, checksum, ssl_cert_file in cases:
            with self.subTest(name=name):
                proto = kwargs.get("installer_protocol", "https")
                plays = self._render_and_parse(**kwargs)
                block_task = next(t for t in plays[0]["tasks"] if "block" in t)
                self.assertEqual(block_task["when"], "not weka_binary.stat.exists")

                dl = next(t for t in block_task["block"] if "ansible.builtin.get_url" in t)
                get_url = dl["ansible.builtin.get_url"]
                self.assertEqual(get_url["url"], f"{proto}://10.0.0.3:14000/dist/v1/install")
                self.assertIs(get_url["force"], True)
                self.assertNotIn("ca_path", get_url)
                self.assertIs(get_url.get("validate_certs"), True if proto == "https" else None)
                self.assertEqual(get_url.get("checksum"), checksum)
                if ssl_cert_file is None:
                    self.assertNotIn("environment", dl)
                else:
                    self.assertEqual(dl["environment"]["SSL_CERT_FILE"], ssl_cert_file)

                self.assertEqual(len(block_task["always"]), 1)
                cleanup = block_task["always"][0]
                self.assertEqual(cleanup["ansible.builtin.file"]["state"], "absent")
                self.assertEqual(cleanup["when"], "install_script is defined and install_script.path is defined")

    def test_weka_version_assert_and_command_argv(self) -> None:
        plays = self._render_and_parse()
        tasks = plays[0]["tasks"]
        block_task = next(t for t in tasks if "block" in t)
        by_name = {t["name"]: t for t in [*tasks, *block_task["block"]] if "name" in t}

        that_clauses = by_name["Validate WEKA version format"]["ansible.builtin.assert"]["that"]
        match_clause = next(c for c in that_clauses if "match(" in c)
        pattern_match = re.search(r"match\('([^']+)'\)", match_clause)
        self.assertIsNotNone(pattern_match)
        version_re = re.compile(pattern_match.group(1))
        for valid in ("4.4.1", "4", "4.2.10.1", "4.2.7.64-hotfix1", "4.3.5-rc1", "4.2.7-patch_1.2"):
            self.assertIsNotNone(version_re.match(valid))
        for invalid in ("", "4.4.1;id", "4.4.1\n", "v4.4.1", "4.4..1", "-4.4.1", "4.4.1-hotfix..1", "4.4.1-"):
            self.assertIsNone(version_re.match(invalid))

        self.assertIs(by_name["Read metadata network_storage information"]["ansible.builtin.uri"]["return_content"], True)
        self.assertEqual(
            by_name["Set WEKA version from metadata server"]["ansible.builtin.set_fact"]["weka_version"],
            "{{ get_weka_version.content | trim }}",
        )

        self.assertEqual(
            by_name["Set WEKA version from WEKA installation client"]["ansible.builtin.set_fact"]["weka_version"],
            "{{ get_weka_client_version.stdout | trim | regex_replace('^[^0-9]*', '') }}",
        )
        self.assertEqual(
            by_name["Get version of WEKA installation client"]["when"],
            "get_weka_version.status == 404",
        )

        expected_argv = {
            "Run WEKA installation script": ["{{ install_script.path }}"],
            "Get version of WEKA installation client": ["weka", "-v"],
            "Download user-defined WEKA version": ["weka", "version", "get", "{{ weka_version }}"],
            "Set user-defined WEKA version": ["weka", "version", "set", "{{ weka_version }}"],
            "Prepare WEKA version": ["weka", "version", "prepare", "{{ weka_version }}"],
        }
        for name, argv in expected_argv.items():
            task = by_name[name]
            self.assertIn("ansible.builtin.command", task)
            self.assertNotIn("ansible.builtin.shell", task)
            self.assertEqual(task["ansible.builtin.command"]["argv"], argv)


class WekaMountScriptTests(unittest.TestCase):
    """Hermetic /bin/bash tests for mount-weka.sh.tftpl."""

    def setUp(self) -> None:
        tmpdir = tempfile.TemporaryDirectory()
        self.addCleanup(tmpdir.cleanup)
        self.tmp = Path(tmpdir.name)
        self.mock_bin, self.sys_net = self.tmp / "mock-bin", self.tmp / "sys_net"
        self.mock_bin.mkdir()
        self.sys_net.mkdir()
        (self.sys_net / "eth0").write_text("", encoding="utf-8")
        self.hosts_file = self.tmp / "hosts"
        self.hosts_file.write_text("127.0.0.1 localhost\n10.0.0.1 testhost\n", encoding="utf-8")
        self.mount_log = self.tmp / "mount.log"
        self.metadata_map = self.tmp / "metadata.json"

        _write_executable(
            self.mock_bin / "curl",
            "#!/usr/bin/env python3\n"
            "import json, os, sys\n"
            "url = sys.argv[-1]\n"
            'data = json.loads(open(os.environ["MOCK_METADATA_JSON"], encoding="utf-8").read())\n'
            "for suffix, value in data.items():\n"
            "    if url.endswith(suffix):\n"
            "        if value is None:\n"
            '            if "-sS" in sys.argv[1:]: sys.stderr.write(f"curl: (22) {url}\\n")\n'
            "            sys.exit(22)\n"
            "        sys.stdout.write(value); sys.exit(0)\n"
            'if "-sS" in sys.argv[1:]: sys.stderr.write(f"curl: (22) {url}\\n")\n'
            "sys.exit(22)\n",
        )
        _write_executable(
            self.mock_bin / "ip",
            "#!/bin/sh\necho '2: eth0    inet 10.0.0.5/24 brd 10.0.0.255 scope global eth0'\n",
        )
        _write_executable(self.mock_bin / "hostname", "#!/bin/sh\necho testhost\n")
        _write_executable(self.mock_bin / "service", "#!/bin/sh\nexit 0\n")
        _write_executable(self.mock_bin / "mount", f"#!/bin/sh\n{_LOG_ARGV_SH}")
        if sys.platform != "linux":
            _write_executable(
                self.mock_bin / "sed",
                "#!/usr/bin/env python3\n"
                "import pathlib, re, sys\n"
                "if '-i' in sys.argv:\n"
                "    _, host, _, _, repl, _ = sys.argv[-2].split('/')\n"
                "    path = pathlib.Path(sys.argv[-1])\n"
                "    path.write_text(re.sub(rf'^[0-9.]+ {re.escape(host)}', repl, path.read_text(encoding='utf-8'), flags=re.M), encoding='utf-8')\n"
                "else:\n"
                "    m = re.search(r'inet ([0-9.]+)/', sys.stdin.read())\n"
                "    sys.stdout.write((m.group(1) + '\\n') if m else '')\n",
            )

    @staticmethod
    def _meta(
        mode: str, *, mgmt: str = "0", data: str | None = None, opts: str | None = None, extra: dict[str, str] | None = None
    ) -> dict[str, str | None]:
        return {
            "/attributes/weka-mode": mode,
            "/attributes/weka-mgmt_interface": mgmt,
            "/attributes/weka-data_interfaces": data,
            "/attributes/weka-options": opts,
            **(extra or {}),
        }

    def _run_mount_script(
        self, metadata: dict[str, str | None], *, mount_options: str = ""
    ) -> subprocess.CompletedProcess[str]:
        self.mount_log.unlink(missing_ok=True)
        self.metadata_map.write_text(json.dumps(metadata), encoding="utf-8")
        rendered = _render_tftpl(
            WEKA_MOUNT_TEMPLATE.read_text(encoding="utf-8"),
            {
                "server_ip": "10.0.0.3",
                "remote_mount": "default",
                "local_mount": str(self.tmp / "mnt"),
                "mount_options": mount_options,
            },
        ).replace("$$", "$")
        sandboxed = rendered.replace("/sys/class/net", str(self.sys_net)).replace(
            "/etc/hosts", str(self.hosts_file)
        )
        script = self.tmp / "mount-weka.sh"
        script.write_text(sandboxed, encoding="utf-8")
        env = {
            **os.environ,
            "PATH": f"{self.mock_bin}:{os.environ.get('PATH', '')}",
            "MOCK_METADATA_JSON": str(self.metadata_map),
            "MOCK_ARGV_LOG": str(self.mount_log),
        }
        return subprocess.run(
            ["/bin/bash", str(script)],
            env=env,
            capture_output=True,
            text=True,
            timeout=SUBPROCESS_TIMEOUT_S,
            check=False,
        )

    def test_udp_mount_passes_options_as_single_argv_entry(self) -> None:
        cases = [
            (
                "with_options",
                "num_cores=4,tag=a *",
                ["-t", "wekafs", "-o", "net=udp", "-o", "num_cores=4,tag=a *", "10.0.0.3/default", str(self.tmp / "mnt")],
            ),
            (
                "without_options",
                None,
                ["-t", "wekafs", "-o", "net=udp", "10.0.0.3/default", str(self.tmp / "mnt")],
            ),
        ]
        for name, opts, expected_argv in cases:
            with self.subTest(name=name):
                res = self._run_mount_script(self._meta("udp", opts=opts))
                self.assertEqual(res.returncode, 0, msg=res.stderr)
                self.assertEqual(_read_argv_log(self.mount_log)[0], expected_argv)

    def test_dpdk_mount_builds_net_options_array(self) -> None:
        nic_meta = {
            "/network-interfaces/8/ip": "10.0.0.5",
            "/network-interfaces/1/ip": "10.1.0.5",
            "/network-interfaces/1/subnetmask": "255.255.255.0",
            "/network-interfaces/1/gateway": "10.1.0.1",
            "/network-interfaces/9/ip": "10.2.0.5",
            "/network-interfaces/9/subnetmask": "255.255.0.0",
            "/network-interfaces/9/gateway": "10.2.0.1",
        }
        res = self._run_mount_script(
            self._meta("dpdk", mgmt=" 08 ", data="01, 09", opts="num_cores=4", extra=nic_meta),
            mount_options="ro,noatime",
        )
        self.assertEqual(res.returncode, 0, msg=res.stderr)
        self.assertEqual(
            _read_argv_log(self.mount_log)[0],
            [
                "-t",
                "wekafs",
                "-o",
                "ro,noatime",
                "-o",
                "mgmt_ip=10.0.0.5",
                "-o",
                "net=eth1/10.1.0.5/24/10.1.0.1",
                "-o",
                "net=eth9/10.2.0.5/16/10.2.0.1",
                "-o",
                "num_cores=4",
                "10.0.0.3/default",
                str(self.tmp / "mnt"),
            ],
        )

    def test_rejects_invalid_interface_metadata(self) -> None:
        mgmt_marker, data_marker = self.tmp / "mgmt_marker", self.tmp / "data_marker"
        nic1 = {
            "/network-interfaces/0/ip": "10.0.0.5",
            "/network-interfaces/1/ip": "10.1.0.5",
            "/network-interfaces/1/subnetmask": "255.255.255.0",
            "/network-interfaces/1/gateway": "10.1.0.1",
        }
        cases = [
            ("non_numeric_mgmt", self._meta("udp", mgmt=f"a[$(touch {mgmt_marker})]"), mgmt_marker, "Invalid weka-mgmt_interface metadata value"),
            ("non_numeric_data", self._meta("dpdk", data=f"1,a[$(touch {data_marker})]", extra=nic1), data_marker, "Invalid weka-data_interfaces entry"),
            ("empty_dpdk_data_interfaces", self._meta("dpdk", data=""), None, "Empty weka-data_interfaces metadata value"),
            (
                "missing_dpdk_subnetmask",
                self._meta(
                    "dpdk",
                    data="1",
                    extra={
                        "/network-interfaces/0/ip": "10.0.0.5",
                        "/network-interfaces/1/ip": "10.1.0.5",
                        "/network-interfaces/1/gateway": "10.1.0.1",
                    },
                ),
                None,
                "/network-interfaces/1/subnetmask",
            ),
        ]
        for name, metadata, marker, expected_err in cases:
            with self.subTest(name=name):
                res = self._run_mount_script(metadata)
                self.assertNotEqual(res.returncode, 0)
                self.assertIn(expected_err, res.stderr)
                if marker is not None:
                    self.assertFalse(marker.exists())
                self.assertFalse(self.mount_log.exists())


@unittest.skipUnless(TERRAFORM_BIN, "terraform >= 1.12.2 not found on PATH")
class TerraformModuleRenderingAndValidationTests(unittest.TestCase):
    """Real Terraform plan/apply validation for both storage modules."""

    def _run_tf(self, tf_config: str, *, apply: bool = True) -> subprocess.CompletedProcess[str]:
        with tempfile.TemporaryDirectory() as tmpdir:
            root = Path(tmpdir)
            (root / "main.tf").write_text(tf_config, encoding="utf-8")
            empty_tfrc = root / "empty.tfrc"
            empty_tfrc.write_text("", encoding="utf-8")
            tf_env = {
                **os.environ,
                "HOME": str(root),
                "TF_CLI_CONFIG_FILE": str(empty_tfrc),
                "TF_IN_AUTOMATION": "1",
                "CHECKPOINT_DISABLE": "1",
            }

            def _tf(*args: str) -> subprocess.CompletedProcess[str]:
                return subprocess.run(
                    [TERRAFORM_BIN, *args],
                    cwd=root,
                    env=tf_env,
                    stdin=subprocess.DEVNULL,
                    capture_output=True,
                    text=True,
                    timeout=SUBPROCESS_TIMEOUT_S,
                    check=False,
                )

            init_res = _tf("init", "-backend=false", "-input=false", "-no-color")
            self.assertEqual(init_res.returncode, 0, msg=init_res.stderr)
            if not apply:
                return _tf("plan", "-input=false", "-no-color")
            apply_res = _tf("apply", "-auto-approve", "-input=false", "-no-color")
            self.assertEqual(apply_res.returncode, 0, msg=apply_res.stderr)
            return _tf("output", "-json")

    @staticmethod
    def _ddn_hcl(lustre_options_body: str, *, with_output: bool = False) -> str:
        out = 'output "script" { value = module.lustre.client_install_runner.content }\n' if with_output else ""
        return (
            f'module "lustre" {{\n  source = {json.dumps(str(DDN_MODULE_DIR))}\n'
            f'  fs_type = "lustre"\n  server_ip = "10.0.0.10@tcp"\n'
            f'  remote_mount = "/exacloud"\n  local_mount = "/scratch"\n'
            f"  lustre_options = {{\n{lustre_options_body}\n  }}\n}}\n{out}"
        )

    @staticmethod
    def _weka_hcl(extra_fields: str, *, with_outputs: bool = False) -> str:
        out = (
            'output "playbook" { value = module.weka.client_install_runner.content }\n'
            'output "mount_playbook" { value = module.weka.mount_runner.content }\n'
            if with_outputs
            else ""
        )
        return (
            f'module "weka" {{\n  source = {json.dumps(str(WEKA_MODULE_DIR))}\n'
            f'  server_ip = "10.0.0.3"\n  remote_mount = "default"\n  {extra_fields}\n}}\n{out}'
        )

    def test_ddn_rendering(self) -> None:
        cases = [
            (
                "null_nested_options_https_default",
                "installer_protocol = null\nclient_setup_tool_sha256 = null\nca_cert_path = null",
                ("https://10.0.0.10/client-setup-tool", "https://10.0.0.10/client-packages", "--proto '=https' --proto-redir '=https' --tlsv1.2"),
            ),
            (
                "uppercase_sha256_and_escaped_ca",
                f'client_setup_tool_sha256 = "{SAMPLE_SHA256.upper()}"\nca_cert_path = "/etc/ssl/org\'s.pem"',
                (SAMPLE_SHA256, "--cacert '/etc/ssl/org'\\''s.pem'"),
            ),
        ]
        for name, body, expected_substrings in cases:
            with self.subTest(name=name):
                res = self._run_tf(self._ddn_hcl(body, with_output=True), apply=True)
                self.assertEqual(res.returncode, 0, msg=res.stderr)
                script = json.loads(res.stdout)["script"]["value"]
                for substring in expected_substrings:
                    self.assertIn(substring, script)

    def test_weka_renders_valid_yaml_with_https_sha256_and_ca(self) -> None:
        tf = self._weka_hcl(
            f'mount_options = "ro,noatime"\ninstaller_sha256 = "{SAMPLE_SHA256.upper()}"\nca_cert_path = "/etc/ssl/weka.pem"',
            with_outputs=True,
        )
        res = self._run_tf(tf, apply=True)
        self.assertEqual(res.returncode, 0, msg=res.stderr)
        outputs = json.loads(res.stdout)

        plays = yaml.safe_load(outputs["playbook"]["value"])
        block_task = next(t for t in plays[0]["tasks"] if "block" in t)
        dl = next(t for t in block_task["block"] if "ansible.builtin.get_url" in t)
        self.assertEqual(dl["ansible.builtin.get_url"]["url"], "https://10.0.0.3:14000/dist/v1/install")
        self.assertEqual(dl["ansible.builtin.get_url"]["checksum"], f"sha256:{SAMPLE_SHA256}")
        self.assertEqual(dl["environment"]["SSL_CERT_FILE"], "/etc/ssl/weka.pem")

        mount_plays = yaml.safe_load(outputs["mount_playbook"]["value"])
        self.assertIsInstance(mount_plays, list)
        mount_script = mount_plays[0]["tasks"][0]["ansible.builtin.copy"]["content"]
        self.assertIn('MOUNT_OPTIONS="ro,noatime"', mount_script)
        self.assertIn('WEKA_MOUNT_ARGS=(-o "$WEKA_OPTIONS")', mount_script)
        self.assertIn("parse_interface_index () {", mount_script)

    def test_rejects_invalid_inputs(self) -> None:
        cases = [
            ("ddn", 'installer_protocol = ""', "lustre_options.installer_protocol must be either"),
            ("ddn", 'installer_protocol = "ftp"', "lustre_options.installer_protocol must be either"),
            ("ddn", 'client_setup_tool_sha256 = "not-a-sha"', "lustre_options.client_setup_tool_sha256 must be empty or a 64-character"),
            ("ddn", 'ca_cert_path = "/tmp/ca.pem\\nrm -rf /"', "lustre_options.ca_cert_path must not contain newline"),
            ("ddn", 'ca_cert_path = "./certs/ca.pem"', "lustre_options.ca_cert_path must be empty or an absolute path"),
            ("weka", 'installer_protocol = ""', "installer_protocol must be either"),
            ("weka", 'installer_protocol = "ftp"', "installer_protocol must be either"),
            ("weka", 'installer_sha256 = "short"', "installer_sha256 must be empty or a 64-character"),
            ("weka", 'ca_cert_path = "/tmp/ca.pem\\necho bad"', "ca_cert_path must not contain newline"),
            ("weka", 'ca_cert_path = "gs://bucket/ca.pem"', "ca_cert_path must be empty or an absolute path"),
        ]
        for module, field, expected_err in cases:
            with self.subTest(module=module, field=field):
                hcl = self._ddn_hcl(field) if module == "ddn" else self._weka_hcl(field)
                res = self._run_tf(hcl, apply=False)
                self.assertNotEqual(res.returncode, 0)
                self.assertIn(expected_err, res.stderr)


if __name__ == "__main__":
    unittest.main()
