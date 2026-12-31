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
import tempfile
import unittest

import yaml

REPO_ROOT = Path(__file__).resolve().parents[1]
DDN_MODULE_DIR = REPO_ROOT / "modules/file-system/pre-existing-network-storage"
DDN_TEMPLATE = DDN_MODULE_DIR / "templates/ddn_exascaler_luster_client_install.tftpl"
WEKA_MODULE_DIR = REPO_ROOT / "community/modules/file-system/weka-client"
WEKA_TEMPLATE = WEKA_MODULE_DIR / "templates/install-weka-client.yaml.tftpl"
WEKA_MOUNT_TEMPLATE = WEKA_MODULE_DIR / "templates/mount-weka.sh.tftpl"
TERRAFORM_BIN = shutil.which("terraform")
SAMPLE_SHA256 = "a" * 64


def _write_executable(path: Path, content: str) -> None:
    path.write_text(content, encoding="utf-8")
    path.chmod(0o755)


def _render_tftpl(template_text: str, variables: dict[str, str]) -> str:
    """Minimal Terraform templatefile renderer for simple if/endif and vars."""
    # Evaluate innermost %{ if <expr> ~} ... %{ endif ~} blocks first.
    cond_re = re.compile(
        r"%\{\s*if\s+([^~]+?)\s*~\}\n?"
        r"((?:(?!%\{\s*if\b).)*?)"
        r"%\{\s*endif\s*~\}\n?",
        re.DOTALL,
    )
    clause_re = re.compile(r'^\s*([a-zA-Z0-9_]+)\s*(==|!=)\s*"([^"]*)"\s*$')

    def _eval_cond(match: re.Match[str]) -> str:
        expr, body = match.groups()
        for clause in expr.split("&&"):
            clause_match = clause_re.match(clause)
            if not clause_match:
                raise ValueError(f"Unsupported template condition: {expr!r}")
            var_name, op, expected = clause_match.groups()
            actual = variables.get(var_name, "")
            matched = (actual == expected) if op == "==" else (actual != expected)
            if not matched:
                return ""
        return body

    rendered = template_text
    while cond_re.search(rendered):
        rendered = cond_re.sub(_eval_cond, rendered)

    # Evaluate ${jsonencode(var)}
    def _eval_jsonencode(match: re.Match[str]) -> str:
        return json.dumps(variables.get(match.group(1), ""))

    rendered = re.sub(
        r"\$\{jsonencode\(([a-zA-Z0-9_]+)\)\}", _eval_jsonencode, rendered
    )

    # Evaluate ${var}
    def _eval_var(match: re.Match[str]) -> str:
        key = match.group(1)
        return variables.get(key, match.group(0))

    return re.sub(r"\$\{([a-zA-Z0-9_]+)\}", _eval_var, rendered)


class DDNExascalerClientInstallScriptTests(unittest.TestCase):
    """Hermetic /bin/sh tests for ddn_exascaler_luster_client_install.tftpl."""

    def setUp(self) -> None:
        self._tmpdir = tempfile.TemporaryDirectory()
        self.tmp = Path(self._tmpdir.name)
        self.mock_bin = self.tmp / "mock-bin"
        self.mock_bin.mkdir()
        self.etc_dir = self.tmp / "etc"
        self.etc_dir.mkdir()
        self.sbin_dir = self.tmp / "sbin"
        self.sbin_dir.mkdir()
        self.proc_fs = self.tmp / "proc_filesystems"
        self.proc_fs.write_text("nodev\tsysfs\next4\n", encoding="utf-8")
        (self.tmp / "fstab.last").write_text("# fstab.last\n", encoding="utf-8")
        self.curl_log = self.tmp / "curl.log"
        self.esc_log = self.tmp / "esc.log"
        self.payload_file = self.tmp / "payload.sh"
        self.payload_bytes = b"#!/bin/sh\necho \"esc-client $*\" >>\"$MOCK_ESC_LOG\"\n"
        self.payload_file.write_bytes(self.payload_bytes)
        self.payload_sha256 = hashlib.sha256(self.payload_bytes).hexdigest()

        _write_executable(self.mock_bin / "sleep", "#!/bin/sh\nexit 0\n")
        self._install_curl_mock(fail=False)

    def tearDown(self) -> None:
        self._tmpdir.cleanup()

    def _install_curl_mock(self, *, fail: bool) -> None:
        log_argv = (
            'for arg in "$@"; do printf "%s\\0" "$arg" >>"$MOCK_CURL_LOG"; done\n'
            'printf "\\n" >>"$MOCK_CURL_LOG"\n'
        )
        if fail:
            body = f"#!/bin/sh\n{log_argv}exit 22\n"
        else:
            body = (
                "#!/bin/sh\n"
                f"{log_argv}"
                'out=""\n'
                'prev=""\n'
                'for arg in "$@"; do\n'
                '  if [ "$prev" = "-o" ]; then out="$arg"; fi\n'
                '  prev="$arg"\n'
                "done\n"
                'cp "$MOCK_PAYLOAD" "$out"\n'
            )
        _write_executable(self.mock_bin / "curl", body)

    def _read_curl_invocations(self) -> list[list[str]]:
        raw = self.curl_log.read_bytes()
        invocations = []
        for record in raw.split(b"\n"):
            if not record:
                continue
            args = [a.decode("utf-8") for a in record.split(b"\x00") if a]
            invocations.append(args)
        return invocations

    def _run_rendered_script(
        self,
        *,
        installer_protocol: str = "https",
        client_setup_tool_sha256: str = "",
        ca_cert_path: str = "",
    ) -> subprocess.CompletedProcess[str]:
        escaped_ca = ca_cert_path.replace("'", "'\\''")
        rendered = _render_tftpl(
            DDN_TEMPLATE.read_text(encoding="utf-8"),
            {
                "server_ip": "10.0.0.10",
                "remote_mount": "/exacloud",
                "local_mount": "/scratch",
                "installer_protocol": installer_protocol,
                "client_setup_tool_sha256": client_setup_tool_sha256,
                "ca_cert_path": escaped_ca,
            },
        )
        # Redirect system paths into temp sandbox for hermetic execution.
        sandboxed = (
            rendered.replace("/proc/filesystems", str(self.proc_fs))
            .replace("/etc/esc-client.conf", str(self.etc_dir / "esc-client.conf"))
            .replace("/usr/sbin/esc-client", str(self.sbin_dir / "esc-client"))
            .replace("/etc/fstab.last", str(self.tmp / "fstab.last"))
            .replace("/etc/fstab", str(self.tmp / "fstab"))
            .replace("/tmp/esc-client.XXXXXX", str(self.tmp / "esc-client.XXXXXX"))
        )
        script_path = self.tmp / "install.sh"
        script_path.write_text(sandboxed, encoding="utf-8")

        env = os.environ.copy()
        env["PATH"] = f"{self.mock_bin}:{self.sbin_dir}:{env.get('PATH', '')}"
        env["MOCK_CURL_LOG"] = str(self.curl_log)
        env["MOCK_ESC_LOG"] = str(self.esc_log)
        env["MOCK_PAYLOAD"] = str(self.payload_file)
        return subprocess.run(
            ["/bin/sh", str(script_path)],
            env=env,
            capture_output=True,
            text=True,
            check=False,
        )

    def test_https_default_uses_tls_flags_and_https_urls(self) -> None:
        res = self._run_rendered_script()
        self.assertEqual(res.returncode, 0, msg=res.stderr)

        conf = json.loads((self.etc_dir / "esc-client.conf").read_text(encoding="utf-8"))
        self.assertEqual(
            conf["MountConfig"]["PackageSource"],
            "https://10.0.0.10/client-packages",
        )
        curl_argv = self._read_curl_invocations()[0]
        self.assertIn("--proto", curl_argv)
        self.assertEqual(curl_argv[curl_argv.index("--proto") + 1], "=https")
        self.assertIn("--proto-redir", curl_argv)
        self.assertEqual(curl_argv[curl_argv.index("--proto-redir") + 1], "=https")
        self.assertIn("--tlsv1.2", curl_argv)
        self.assertIn("https://10.0.0.10/client-setup-tool", curl_argv)
        self.assertTrue((self.sbin_dir / "esc-client").exists())
        esc_calls = self.esc_log.read_text(encoding="utf-8")
        self.assertIn("auto setup --config", esc_calls)
        self.assertIn("unmount -m /scratch", esc_calls)

    def test_https_with_custom_ca_cert_path_and_single_quotes(self) -> None:
        ca_path = "/etc/ssl/certs/org's $(id) ca.pem"
        res = self._run_rendered_script(ca_cert_path=ca_path)
        self.assertEqual(res.returncode, 0, msg=res.stderr)
        curl_argv = self._read_curl_invocations()[0]
        idx = curl_argv.index("--cacert")
        self.assertEqual(curl_argv[idx + 1], ca_path)

    def test_sha256_verification_succeeds_on_matching_digest(self) -> None:
        res = self._run_rendered_script(client_setup_tool_sha256=self.payload_sha256)
        self.assertEqual(res.returncode, 0, msg=res.stderr)
        self.assertTrue((self.sbin_dir / "esc-client").exists())

    def test_sha256_verification_fails_on_mismatch_and_blocks_install(self) -> None:
        res = self._run_rendered_script(client_setup_tool_sha256="0" * 64)
        self.assertNotEqual(res.returncode, 0)
        self.assertFalse((self.sbin_dir / "esc-client").exists())
        self.assertFalse(self.esc_log.exists())
        self.assertEqual(list(self.tmp.glob("esc-client.*")), [])

    def test_download_retry_exhaustion_fails_without_executing_installer(self) -> None:
        self._install_curl_mock(fail=True)
        res = self._run_rendered_script()
        self.assertNotEqual(res.returncode, 0)
        self.assertFalse((self.sbin_dir / "esc-client").exists())
        self.assertFalse(self.esc_log.exists())
        self.assertEqual(len(self._read_curl_invocations()), 10)
        self.assertIn("lustre_options.ca_cert_path", res.stderr)

    def test_http_protocol_opt_in_omits_https_proto_flags(self) -> None:
        res = self._run_rendered_script(installer_protocol="http")
        self.assertEqual(res.returncode, 0, msg=res.stderr)
        conf = json.loads((self.etc_dir / "esc-client.conf").read_text(encoding="utf-8"))
        self.assertEqual(
            conf["MountConfig"]["PackageSource"],
            "http://10.0.0.10/client-packages",
        )
        curl_argv = self._read_curl_invocations()[0]
        self.assertIn("http://10.0.0.10/client-setup-tool", curl_argv)
        self.assertNotIn("--proto", curl_argv)
        self.assertNotIn("--cacert", curl_argv)

    def test_skips_when_lustre_already_in_proc_filesystems(self) -> None:
        self.proc_fs.write_text("nodev\tsysfs\nlustre\n", encoding="utf-8")
        res = self._run_rendered_script()
        self.assertEqual(res.returncode, 0, msg=res.stderr)
        self.assertFalse(self.curl_log.exists())


class WekaClientInstallTemplateTests(unittest.TestCase):
    """YAML structure tests for install-weka-client.yaml.tftpl."""

    def _render_and_parse(
        self,
        *,
        installer_protocol: str = "https",
        installer_sha256: str = "",
        ca_cert_path: str = "",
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

    def _find_install_block(self, plays: list[dict]) -> dict:
        tasks = plays[0]["tasks"]
        for task in tasks:
            if "block" in task:
                return task
        self.fail("Expected block/always task for WEKA client installation")

    def test_https_default_playbook(self) -> None:
        plays = self._render_and_parse()
        block_task = self._find_install_block(plays)
        self.assertEqual(block_task["when"], "not weka_binary.stat.exists")

        download_task = next(
            t for t in block_task["block"] if "ansible.builtin.get_url" in t
        )
        get_url = download_task["ansible.builtin.get_url"]
        self.assertEqual(get_url["url"], "https://10.0.0.3:14000/dist/v1/install")
        self.assertIs(get_url["validate_certs"], True)
        self.assertIs(get_url["force"], True)
        self.assertNotIn("checksum", get_url)
        self.assertNotIn("ca_path", get_url)
        self.assertNotIn("environment", download_task)

        always_tasks = block_task["always"]
        self.assertEqual(len(always_tasks), 1)
        cleanup = always_tasks[0]
        self.assertEqual(cleanup["ansible.builtin.file"]["state"], "absent")
        self.assertEqual(
            cleanup["when"],
            "install_script is defined and install_script.path is defined",
        )

    def test_https_with_sha256_and_custom_ca(self) -> None:
        ca_path = '/etc/ssl/certs/weka "ca".pem'
        plays = self._render_and_parse(
            installer_sha256=SAMPLE_SHA256,
            ca_cert_path=ca_path,
        )
        block_task = self._find_install_block(plays)
        download_task = next(
            t for t in block_task["block"] if "ansible.builtin.get_url" in t
        )
        get_url = download_task["ansible.builtin.get_url"]
        self.assertEqual(get_url["checksum"], f"sha256:{SAMPLE_SHA256}")
        self.assertNotIn("ca_path", get_url)
        self.assertEqual(download_task["environment"]["SSL_CERT_FILE"], ca_path)

    def test_http_opt_in(self) -> None:
        plays = self._render_and_parse(
            installer_protocol="http",
            ca_cert_path="/etc/ssl/certs/unused.pem",
        )
        block_task = self._find_install_block(plays)
        download_task = next(
            t for t in block_task["block"] if "ansible.builtin.get_url" in t
        )
        get_url = download_task["ansible.builtin.get_url"]
        self.assertEqual(get_url["url"], "http://10.0.0.3:14000/dist/v1/install")
        self.assertNotIn("validate_certs", get_url)
        self.assertNotIn("environment", download_task)

    def test_weka_version_assert_and_command_argv(self) -> None:
        plays = self._render_and_parse()
        tasks = plays[0]["tasks"]
        block_task = self._find_install_block(plays)
        run_task = next(
            t for t in block_task["block"] if t.get("name") == "Run WEKA installation script"
        )
        self.assertIn("ansible.builtin.command", run_task)
        self.assertNotIn("ansible.builtin.shell", run_task)
        self.assertEqual(
            run_task["ansible.builtin.command"]["argv"],
            ["{{ install_script.path }}"],
        )

        assert_task = next(
            t for t in tasks if t.get("name") == "Validate WEKA version format"
        )
        that_clauses = assert_task["ansible.builtin.assert"]["that"]
        match_clause = next(c for c in that_clauses if "match(" in c)
        pattern_match = re.search(r"match\('([^']+)'\)", match_clause)
        self.assertIsNotNone(pattern_match)
        version_re = re.compile(pattern_match.group(1))
        for valid in ("4.4.1", "4", "4.2.10.1"):
            self.assertIsNotNone(version_re.match(valid))
        for invalid in ("", "4.4.1;id", "4.4.1\n", "v4.4.1", "4.4..1"):
            self.assertIsNone(version_re.match(invalid))

        expected_argv = {
            "Download user-defined WEKA version": ["weka", "version", "get", "{{ weka_version }}"],
            "Set user-defined WEKA version": ["weka", "version", "set", "{{ weka_version }}"],
            "Prepare WEKA version": ["weka", "version", "prepare", "{{ weka_version }}"],
        }
        for name, argv in expected_argv.items():
            task = next(t for t in tasks if t.get("name") == name)
            self.assertIn("ansible.builtin.command", task)
            self.assertNotIn("ansible.builtin.shell", task)
            self.assertEqual(task["ansible.builtin.command"]["argv"], argv)


class WekaMountScriptTests(unittest.TestCase):
    """Hermetic /bin/bash tests for mount-weka.sh.tftpl."""

    def setUp(self) -> None:
        self._tmpdir = tempfile.TemporaryDirectory()
        self.tmp = Path(self._tmpdir.name)
        self.mock_bin = self.tmp / "mock-bin"
        self.mock_bin.mkdir()
        self.sys_net = self.tmp / "sys_net"
        self.sys_net.mkdir()
        (self.sys_net / "eth0").write_text("", encoding="utf-8")
        self.hosts_file = self.tmp / "hosts"
        self.hosts_file.write_text("127.0.0.1 localhost\n10.0.0.1 testhost\n", encoding="utf-8")
        self.mount_log = self.tmp / "mount.log"
        self.metadata_map = self.tmp / "metadata.json"

        _write_executable(
            self.mock_bin / "curl",
            """#!/usr/bin/env python3
import json, os, sys
url = sys.argv[-1]
data = json.loads(open(os.environ["MOCK_METADATA_JSON"], encoding="utf-8").read())
for suffix, value in data.items():
    if url.endswith(suffix):
        if value is None:
            sys.exit(22)
        sys.stdout.write(value)
        sys.exit(0)
sys.exit(22)
""",
        )
        _write_executable(
            self.mock_bin / "ip",
            "#!/bin/sh\necho '2: eth0    inet 10.0.0.5/24 brd 10.0.0.255 scope global eth0'\n",
        )
        _write_executable(self.mock_bin / "hostname", "#!/bin/sh\necho testhost\n")
        _write_executable(self.mock_bin / "service", "#!/bin/sh\nexit 0\n")
        _write_executable(
            self.mock_bin / "mount",
            '#!/bin/sh\nfor arg in "$@"; do printf "%s\\0" "$arg" >>"$MOCK_MOUNT_LOG"; done\nprintf "\\n" >>"$MOCK_MOUNT_LOG"\n',
        )

    def tearDown(self) -> None:
        self._tmpdir.cleanup()

    def _run_mount_script(
        self,
        metadata: dict[str, str | None],
        *,
        mount_options: str = "",
    ) -> subprocess.CompletedProcess[str]:
        self.metadata_map.write_text(json.dumps(metadata), encoding="utf-8")
        raw = WEKA_MOUNT_TEMPLATE.read_text(encoding="utf-8")
        # Render Terraform template expressions and unescape $$ -> $.
        rendered = _render_tftpl(
            raw,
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
        script_path = self.tmp / "mount-weka.sh"
        script_path.write_text(sandboxed, encoding="utf-8")

        env = os.environ.copy()
        env["PATH"] = f"{self.mock_bin}:{env.get('PATH', '')}"
        env["MOCK_METADATA_JSON"] = str(self.metadata_map)
        env["MOCK_MOUNT_LOG"] = str(self.mount_log)
        return subprocess.run(
            ["/bin/bash", str(script_path)],
            env=env,
            capture_output=True,
            text=True,
            check=False,
        )

    def _read_mount_argv(self) -> list[str]:
        raw = self.mount_log.read_bytes().strip(b"\n")
        return [a.decode("utf-8") for a in raw.split(b"\x00") if a]

    def test_udp_mount_passes_options_as_single_argv_entry(self) -> None:
        res = self._run_mount_script(
            {
                "/attributes/weka-mode": "udp",
                "/attributes/weka-mgmt_interface": "0",
                "/attributes/weka-data_interfaces": None,
                "/attributes/weka-options": "num_cores=4,tag=a *",
            }
        )
        self.assertEqual(res.returncode, 0, msg=res.stderr)
        argv = self._read_mount_argv()
        self.assertEqual(
            argv,
            [
                "-t",
                "wekafs",
                "-o",
                "net=udp",
                "-o",
                "num_cores=4,tag=a *",
                "10.0.0.3/default",
                str(self.tmp / "mnt"),
            ],
        )

    def test_dpdk_mount_builds_net_options_array(self) -> None:
        res = self._run_mount_script(
            {
                "/attributes/weka-mode": "dpdk",
                "/attributes/weka-mgmt_interface": " 00 ",
                "/attributes/weka-data_interfaces": "01, 02",
                "/attributes/weka-options": "num_cores=4",
                "/network-interfaces/0/ip": "10.0.0.5",
                "/network-interfaces/1/ip": "10.1.0.5",
                "/network-interfaces/1/subnetmask": "255.255.255.0",
                "/network-interfaces/1/gateway": "10.1.0.1",
                "/network-interfaces/2/ip": "10.2.0.5",
                "/network-interfaces/2/subnetmask": "255.255.0.0",
                "/network-interfaces/2/gateway": "10.2.0.1",
            },
            mount_options="-o ro",
        )
        self.assertEqual(res.returncode, 0, msg=res.stderr)
        argv = self._read_mount_argv()
        self.assertIn("ro", argv)
        self.assertIn("mgmt_ip=10.0.0.5", argv)
        self.assertIn("net=eth1/10.1.0.5/24/10.1.0.1", argv)
        self.assertIn("net=eth2/10.2.0.5/16/10.2.0.1", argv)
        self.assertIn("num_cores=4", argv)

    def test_rejects_non_numeric_mgmt_interface(self) -> None:
        marker = self.tmp / "mgmt_marker"
        res = self._run_mount_script(
            {
                "/attributes/weka-mode": "udp",
                "/attributes/weka-mgmt_interface": f"a[$(touch {marker})]",
                "/attributes/weka-data_interfaces": None,
                "/attributes/weka-options": None,
            }
        )
        self.assertNotEqual(res.returncode, 0)
        self.assertFalse(marker.exists())
        self.assertFalse(self.mount_log.exists())

    def test_rejects_non_numeric_data_interface(self) -> None:
        marker = self.tmp / "data_marker"
        res = self._run_mount_script(
            {
                "/attributes/weka-mode": "dpdk",
                "/attributes/weka-mgmt_interface": "0",
                "/attributes/weka-data_interfaces": f"1,a[$(touch {marker})]",
                "/attributes/weka-options": None,
                "/network-interfaces/1/ip": "10.1.0.5",
                "/network-interfaces/1/subnetmask": "255.255.255.0",
                "/network-interfaces/1/gateway": "10.1.0.1",
            }
        )
        self.assertNotEqual(res.returncode, 0)
        self.assertFalse(marker.exists())
        self.assertFalse(self.mount_log.exists())

    def test_rejects_empty_data_interfaces_in_dpdk_mode(self) -> None:
        res = self._run_mount_script(
            {
                "/attributes/weka-mode": "dpdk",
                "/attributes/weka-mgmt_interface": "0",
                "/attributes/weka-data_interfaces": "",
                "/attributes/weka-options": None,
            }
        )
        self.assertNotEqual(res.returncode, 0)
        self.assertFalse(self.mount_log.exists())


@unittest.skipUnless(TERRAFORM_BIN, "terraform binary not found on PATH")
class TerraformModuleRenderingAndValidationTests(unittest.TestCase):
    """Real Terraform plan/apply validation for both storage modules."""

    def _run_tf(self, tf_config: str, *, apply: bool = True) -> subprocess.CompletedProcess[str]:
        with tempfile.TemporaryDirectory() as tmpdir:
            root = Path(tmpdir)
            (root / "main.tf").write_text(tf_config, encoding="utf-8")
            init_res = subprocess.run(
                [TERRAFORM_BIN, "init", "-backend=false", "-no-color"],
                cwd=root,
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(init_res.returncode, 0, msg=init_res.stderr)
            if not apply:
                return subprocess.run(
                    [TERRAFORM_BIN, "plan", "-no-color"],
                    cwd=root,
                    capture_output=True,
                    text=True,
                    check=False,
                )
            apply_res = subprocess.run(
                [TERRAFORM_BIN, "apply", "-auto-approve", "-no-color"],
                cwd=root,
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(apply_res.returncode, 0, msg=apply_res.stderr)
            return subprocess.run(
                [TERRAFORM_BIN, "output", "-json"],
                cwd=root,
                capture_output=True,
                text=True,
                check=False,
            )

    def test_ddn_null_nested_options_render_https_default(self) -> None:
        tf = f"""
module "lustre" {{
  source       = {json.dumps(str(DDN_MODULE_DIR))}
  fs_type      = "lustre"
  server_ip    = "10.0.0.10@tcp"
  remote_mount = "/exacloud"
  local_mount  = "/scratch"
  lustre_options = {{
    installer_protocol       = null
    client_setup_tool_sha256 = null
    ca_cert_path             = null
  }}
}}
output "script" {{
  value = module.lustre.client_install_runner.content
}}
"""
        res = self._run_tf(tf, apply=True)
        self.assertEqual(res.returncode, 0, msg=res.stderr)
        script = json.loads(res.stdout)["script"]["value"]
        self.assertIn("https://10.0.0.10/client-setup-tool", script)
        self.assertIn("https://10.0.0.10/client-packages", script)
        self.assertIn("--proto '=https' --proto-redir '=https' --tlsv1.2", script)

    def test_ddn_uppercase_sha256_normalized_and_ca_escaped(self) -> None:
        tf = f"""
module "lustre" {{
  source       = {json.dumps(str(DDN_MODULE_DIR))}
  fs_type      = "lustre"
  server_ip    = "10.0.0.10@tcp"
  remote_mount = "/exacloud"
  local_mount  = "/scratch"
  lustre_options = {{
    client_setup_tool_sha256 = "{SAMPLE_SHA256.upper()}"
    ca_cert_path             = "/etc/ssl/org's.pem"
  }}
}}
output "script" {{
  value = module.lustre.client_install_runner.content
}}
"""
        res = self._run_tf(tf, apply=True)
        self.assertEqual(res.returncode, 0, msg=res.stderr)
        script = json.loads(res.stdout)["script"]["value"]
        self.assertIn(SAMPLE_SHA256, script)
        self.assertIn("--cacert '/etc/ssl/org'\\''s.pem'", script)

    def test_ddn_rejects_invalid_inputs(self) -> None:
        invalid_cases = [
            'installer_protocol = ""',
            'installer_protocol = "ftp"',
            'client_setup_tool_sha256 = "not-a-sha"',
            'ca_cert_path = "/tmp/ca.pem\\nrm -rf /"',
        ]
        for field in invalid_cases:
            with self.subTest(field=field):
                tf = f"""
module "lustre" {{
  source       = {json.dumps(str(DDN_MODULE_DIR))}
  fs_type      = "lustre"
  server_ip    = "10.0.0.10@tcp"
  remote_mount = "/exacloud"
  lustre_options = {{
    {field}
  }}
}}
"""
                res = self._run_tf(tf, apply=False)
                self.assertNotEqual(res.returncode, 0)

    def test_weka_renders_valid_yaml_with_https_sha256_and_ca(self) -> None:
        tf = f"""
module "weka" {{
  source           = {json.dumps(str(WEKA_MODULE_DIR))}
  server_ip        = "10.0.0.3"
  remote_mount     = "default"
  installer_sha256 = "{SAMPLE_SHA256.upper()}"
  ca_cert_path     = "/etc/ssl/weka.pem"
}}
output "playbook" {{
  value = module.weka.client_install_runner.content
}}
output "mount_playbook" {{
  value = module.weka.mount_runner.content
}}
"""
        res = self._run_tf(tf, apply=True)
        self.assertEqual(res.returncode, 0, msg=res.stderr)
        outputs = json.loads(res.stdout)
        playbook_text = outputs["playbook"]["value"]
        plays = yaml.safe_load(playbook_text)
        block_task = next(t for t in plays[0]["tasks"] if "block" in t)
        download_task = next(
            t for t in block_task["block"] if "ansible.builtin.get_url" in t
        )
        self.assertEqual(
            download_task["ansible.builtin.get_url"]["url"],
            "https://10.0.0.3:14000/dist/v1/install",
        )
        self.assertEqual(
            download_task["ansible.builtin.get_url"]["checksum"],
            f"sha256:{SAMPLE_SHA256}",
        )
        self.assertEqual(
            download_task["environment"]["SSL_CERT_FILE"],
            "/etc/ssl/weka.pem",
        )
        mount_plays = yaml.safe_load(outputs["mount_playbook"]["value"])
        self.assertIsInstance(mount_plays, list)
        mount_script = mount_plays[0]["tasks"][0]["ansible.builtin.copy"]["content"]
        self.assertIn('WEKA_MOUNT_ARGS=(-o "$WEKA_OPTIONS")', mount_script)
        self.assertIn("parse_interface_index () {", mount_script)

    def test_weka_rejects_invalid_inputs(self) -> None:
        invalid_cases = [
            'installer_protocol = ""',
            'installer_protocol = "ftp"',
            'installer_sha256 = "short"',
            'ca_cert_path = "/tmp/ca.pem\\necho bad"',
        ]
        for field in invalid_cases:
            with self.subTest(field=field):
                tf = f"""
module "weka" {{
  source       = {json.dumps(str(WEKA_MODULE_DIR))}
  server_ip    = "10.0.0.3"
  remote_mount = "default"
  {field}
}}
"""
                res = self._run_tf(tf, apply=False)
                self.assertNotEqual(res.returncode, 0)


if __name__ == "__main__":
    unittest.main()
