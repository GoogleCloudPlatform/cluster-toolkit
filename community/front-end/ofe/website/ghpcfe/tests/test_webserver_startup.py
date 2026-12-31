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

"""Tests for the OFE webserver VM startup.sh script and Terraform config."""

import hashlib
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

OFE_DIR = Path(__file__).resolve().parents[3]
REPO_ROOT = OFE_DIR.parents[2]
STARTUP_SH = (
    OFE_DIR
    / "infrastructure_files"
    / "gcs_bucket"
    / "webserver"
    / "startup.sh"
)
TF_MAIN = OFE_DIR / "tf" / "main.tf"
GO_MOD = REPO_ROOT / "go.mod"
BASH = shutil.which("bash") or "/bin/bash"


def _non_comment_lines() -> list[str]:
    return [
        line.strip()
        for line in STARTUP_SH.read_text(encoding="utf-8").splitlines()
        if not line.lstrip().startswith("#")
    ]


def _extract_bash_function(path: Path, name: str) -> str:
    text = path.read_text(encoding="utf-8")
    match = re.search(rf"^{re.escape(name)}\s*\(\)\s*{{", text, re.MULTILINE)
    if not match:
        raise AssertionError(f"no function named {name!r} found in {path}")
    depth = 0
    start = match.end() - 1
    for i in range(start, len(text)):
        if text[i] == "{":
            depth += 1
        elif text[i] == "}":
            depth -= 1
            if depth == 0:
                return text[match.start() : i + 1]
    raise AssertionError(f"unbalanced braces extracting {name!r} from {path}")


class WebserverStartupScriptTests(unittest.TestCase):
    """Checks for webserver startup.sh packaging, downloads, and quoting."""

    def test_setup_config_and_tarball_use_private_workdir_and_cleanup(self):
        lines = _non_comment_lines()
        src = STARTUP_SH.read_text(encoding="utf-8")

        for forbidden in (
            "/tmp/config",
            "/tmp/deployment.tar.gz",
            "/tmp/shellcheck.tar.xz",
            "fetch_hpc_toolkit",
        ):
            self.assertNotIn(forbidden, src)

        workdir_idx = lines.index("WORKDIR=$(umask 077 && mktemp -d) || exit 1")
        trap_idx = lines.index("trap 'rm -rf -- \"${WORKDIR}\"' EXIT")
        config_file_idx = lines.index('CONFIG_FILE="${WORKDIR}/config"')
        cp_idx = lines.index(
            '(umask 077 && gcloud storage cp '
            '"gs://${config_bucket}/webserver/config" "${CONFIG_FILE}") || exit 1'
        )
        gcs_rm_idx = lines.index(
            'if ! gcloud storage rm "gs://${config_bucket}/webserver/config"; then'
        )
        setup_complete_idx = lines.index("touch /opt/gcluster/.setup_complete")
        yq_indices = [
            i for i, line in enumerate(lines) if "/usr/local/bin/yq e " in line
        ]
        rm_cfg_idx = lines.index('rm -f -- "${CONFIG_FILE}"')

        self.assertGreater(len(yq_indices), 0)
        for idx in yq_indices:
            self.assertIn('"${CONFIG_FILE}"', lines[idx])
        self.assertLess(workdir_idx, trap_idx)
        self.assertLess(trap_idx, config_file_idx)
        self.assertLess(config_file_idx, cp_idx)
        self.assertLess(cp_idx, min(yq_indices))
        self.assertLess(max(yq_indices), rm_cfg_idx)
        self.assertLess(rm_cfg_idx, setup_complete_idx)
        self.assertLess(setup_complete_idx, gcs_rm_idx)

        useradd_idx = lines.index("useradd -r -m -d /opt/gcluster gcluster")
        chown_idx = lines.index("chown gcluster:gcluster -R /opt/gcluster")
        git_clone_idx = lines.index(
            'sudo -u gcluster -H git -C /opt/gcluster clone '
            '--branch="${repo_branch}" -- '
            '"https://github.com/${repo_fork}/cluster-toolkit.git"'
        )
        tar_cp_idx = lines.index(
            '(umask 077 && gcloud storage cp '
            '"gs://${config_bucket}/webserver/deployment.tar.gz" '
            '"${TARBALL_FILE}") || exit 1'
        )
        tar_extract_idx = lines.index(
            'sudo -u gcluster -H tar -C /opt/gcluster -xzf - <"${TARBALL_FILE}" || exit 1'
        )
        tar_local_rm_idx = lines.index('rm -f -- "${TARBALL_FILE}"')
        tar_gcs_rm_idx = lines.index(
            'if ! gcloud storage rm "gs://${config_bucket}/webserver/deployment.tar.gz"; then'
        )
        self.assertLess(useradd_idx, chown_idx)
        self.assertLess(chown_idx, git_clone_idx)
        self.assertLess(chown_idx, tar_cp_idx)
        self.assertLess(tar_cp_idx, tar_extract_idx)
        self.assertLess(tar_extract_idx, tar_local_rm_idx)
        self.assertLess(tar_local_rm_idx, setup_complete_idx)
        self.assertLess(setup_complete_idx, tar_gcs_rm_idx)

        # Early-exit reboot branch uses .setup_complete, preserving the
        # legacy gcluster.service check only when no mid-boot marker exists.
        self.assertIn(
            "if [[ -f /opt/gcluster/.setup_complete || (-f /etc/systemd/system/gcluster.service && ! -f /var/lib/gcluster-setup.started) ]]; then",
            lines,
        )
        setup_started_idx = lines.index("touch /var/lib/gcluster-setup.started")
        setup_started_rm_idx = lines.index("rm -f /var/lib/gcluster-setup.started")
        self.assertLess(setup_started_idx, setup_complete_idx)
        self.assertLess(setup_complete_idx, setup_started_rm_idx)
        self.assertIn(
            'gcloud storage rm "gs://${config_bucket}/webserver/config" 2>/dev/null || true',
            lines,
        )
        self.assertIn(
            'gcloud storage rm "gs://${config_bucket}/webserver/deployment.tar.gz" 2>/dev/null || true',
            lines,
        )
        self.assertIn("touch /opt/gcluster/.setup_complete", lines)

    def test_tool_downloads_are_pinned_and_verified(self):
        src = STARTUP_SH.read_text(encoding="utf-8")
        self.assertIn("download_verified()", src)
        self.assertIn("curl --fail", src)
        self.assertIn("sha256sum --check --status", src)
        self.assertNotIn("shellcheck-stable", src)
        self.assertNotIn("go.dev/dl/?mode=json", src)
        self.assertIn("github.com/google/addlicense@v1.2.0", src)
        self.assertNotIn("addlicense@latest", src)

        for var in ("YQ_SHA256", "SHELLCHECK_SHA256", "GO_SHA256"):
            match = re.search(rf'^{var}="([0-9a-f]{{64}})"$', src, re.MULTILINE)
            self.assertIsNotNone(match, f"{var} must be a 64-char hex SHA-256")

        go_ver_match = re.search(r'^GO_VERSION="go(\d+\.\d+\.\d+)"$', src, re.MULTILINE)
        self.assertIsNotNone(go_ver_match)
        go_mod_match = re.search(
            r"^go\s+(\d+\.\d+(?:\.\d+)?)\s*$",
            GO_MOD.read_text(encoding="utf-8"),
            re.MULTILINE,
        )
        self.assertIsNotNone(go_mod_match)
        pinned = tuple(int(p) for p in go_ver_match.group(1).split("."))
        required = tuple(int(p) for p in go_mod_match.group(1).split("."))
        if len(required) == 2:
            required = required + (0,)
        self.assertGreaterEqual(
            pinned,
            required,
            f"Pinned Go {pinned} in startup.sh must be >= go.mod {required}",
        )

    def test_download_verified_accepts_valid_and_rejects_bad_checksum_or_curl_error(self):
        fn_body = _extract_bash_function(STARTUP_SH, "download_verified")
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            payload = b"sample archive content\n"
            good_sha = hashlib.sha256(payload).hexdigest()
            bad_sha = "0" * 64
            src_file = tmp_path / "source.bin"
            src_file.write_bytes(payload)

            bin_dir = tmp_path / "bin"
            bin_dir.mkdir()
            args_log = tmp_path / "curl_args.log"
            stub_curl = bin_dir / "curl"
            stub_curl.write_text(
                "#!/bin/bash\n"
                f'printf "%s\\n" "$@" > "{args_log}"\n'
                'if [[ "${STUB_CURL_FAIL:-0}" == "1" ]]; then exit 22; fi\n'
                'out=""\n'
                'while [[ $# -gt 0 ]]; do\n'
                '  if [[ "$1" == "--output" ]]; then out="$2"; shift 2; continue; fi\n'
                '  shift\n'
                'done\n'
                f'cp "{src_file}" "$out"\n',
                encoding="utf-8",
            )
            stub_curl.chmod(0o755)
            if shutil.which("sha256sum") is None:
                stub_sha = bin_dir / "sha256sum"
                stub_sha.write_text(
                    f"#!{sys.executable}\n"
                    "import hashlib, pathlib, sys\n"
                    "for line in sys.stdin:\n"
                    "    expected, path = line.rstrip('\\n').split('  ', 1)\n"
                    "    actual = hashlib.sha256(pathlib.Path(path).read_bytes()).hexdigest()\n"
                    "    if actual.lower() != expected.lower():\n"
                    "        sys.exit(1)\n",
                    encoding="utf-8",
                )
                stub_sha.chmod(0o755)
            env = {**os.environ, "PATH": f"{bin_dir}:{os.environ.get('PATH', '')}"}

            dest_ok = tmp_path / "ok.bin"
            res_ok = subprocess.run(
                [BASH, "-c", f'{fn_body}\ndownload_verified "https://example.invalid/f" "{good_sha}" "{dest_ok}"'],
                env=env,
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(res_ok.returncode, 0, res_ok.stderr)
            self.assertTrue(dest_ok.is_file())
            curl_args = args_log.read_text(encoding="utf-8").splitlines()
            for flag in ("--fail", "--proto", "=https", "--tlsv1.2"):
                self.assertIn(flag, curl_args)

            dest_bad = tmp_path / "bad.bin"
            res_bad = subprocess.run(
                [BASH, "-c", f'{fn_body}\ndownload_verified "https://example.invalid/f" "{bad_sha}" "{dest_bad}"'],
                env=env,
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertNotEqual(res_bad.returncode, 0)
            self.assertFalse(dest_bad.exists(), "Failed checksum must delete downloaded file")

            dest_err = tmp_path / "err.bin"
            res_err = subprocess.run(
                [BASH, "-c", f'{fn_body}\ndownload_verified "https://example.invalid/f" "{good_sha}" "{dest_err}"'],
                env={**env, "STUB_CURL_FAIL": "1"},
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertNotEqual(res_err.returncode, 0)
            self.assertFalse(dest_err.exists())

    def test_heredocs_are_single_quoted_and_secrets_not_on_argv(self):
        src = STARTUP_SH.read_text(encoding="utf-8")
        # No unquoted <<EOF remains anywhere in startup.sh.
        self.assertNotRegex(src, r"<<\s*EOF\b")
        self.assertGreaterEqual(src.count("<<'EOF'"), 2)
        self.assertIn("export -n DJANGO_PASSWORD GOOGLE_CLIENT_SECRET", src)
        self.assertIn("unset DJANGO_PASSWORD GOOGLE_CLIENT_SECRET", src)
        self.assertIn(
            'GOOGLE_CLIENT_SECRET="${GOOGLE_CLIENT_SECRET}" '
            'python manage.py custom_setup_command "${GOOGLE_CLIENT_ID}" '
            '"${SERVER_HOSTNAME:-${SERVER_IP_ADDRESS}}"',
            src,
        )
        self.assertNotRegex(
            src, r"custom_setup_command[^\n]*\$GOOGLE_CLIENT_SECRET"
        )
        self.assertIn("yaml.safe_dump", src)
        self.assertIn("su -w GCP_PROJECT,", src)
        self.assertIn("- gcluster -c /bin/bash <<'EOF' || exit 1\n  set -eo pipefail", src)
        self.assertIn(") || exit 1", src)
        self.assertIn("su -w DJANGO_EMAIL - gcluster -c /bin/bash <<'EOF'", src)

        # Verify special characters survive single-quoted heredoc + env passing.
        tricky = "p@ss$word$$; 'quoted' \"dbl\" `backtick` space"
        res = subprocess.run(
            [
                BASH,
                "-c",
                "bash <<'EOF'\nprintf '%s' \"${SECRET_VAL}\"\nEOF\n",
            ],
            env={**os.environ, "SECRET_VAL": tricky},
            capture_output=True,
            text=True,
            check=True,
        )
        self.assertEqual(res.stdout, tricky)

        # Execute the real embedded Python nginx.conf and configuration.yaml snippets.
        py_blocks = re.findall(r"python -c '([\s\S]*?)'", src)
        self.assertEqual(len(py_blocks), 2)
        cfg_block, nginx_block = py_blocks

        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            (tmp_path / "website").mkdir()
            nginx_conf = tmp_path / "website" / "nginx.conf"
            nginx_conf.write_text(
                "server {\n    server_name SERVER_NAME;\n    listen 80;\n}\n",
                encoding="utf-8",
            )
            # Valid hostname replaces SERVER_NAME
            subprocess.run(
                [sys.executable, "-c", nginx_block],
                cwd=tmp_path,
                env={**os.environ, "SERVER_HOSTNAME": "ofe.example.com"},
                check=True,
            )
            self.assertIn("server_name ofe.example.com;", nginx_conf.read_text(encoding="utf-8"))

            # Empty hostname strips the SERVER_NAME line
            nginx_conf.write_text(
                "server {\n    server_name SERVER_NAME;\n    listen 80;\n}\n",
                encoding="utf-8",
            )
            subprocess.run(
                [sys.executable, "-c", nginx_block],
                cwd=tmp_path,
                env={**os.environ, "SERVER_HOSTNAME": ""},
                check=True,
            )
            self.assertNotIn("SERVER_NAME", nginx_conf.read_text(encoding="utf-8"))

            # Invalid hostname with semicolon fails fast
            nginx_conf.write_text(
                "server {\n    server_name SERVER_NAME;\n}\n", encoding="utf-8"
            )
            bad_res = subprocess.run(
                [sys.executable, "-c", nginx_block],
                cwd=tmp_path,
                env={**os.environ, "SERVER_HOSTNAME": "ofe.example.com; bad"},
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertNotEqual(bad_res.returncode, 0)

            # configuration.yaml snippet serializes special chars via yaml.safe_dump
            orig_py = os.environ.get("PYTHONPATH", "")
            try:
                import yaml

                load_cfg = yaml.safe_load
                py_path = orig_py
            except ImportError:
                stub_dir = tmp_path / "py_stubs"
                stub_dir.mkdir()
                (stub_dir / "yaml.py").write_text(
                    "import json\n"
                    "def safe_dump(data, fp, **kwargs):\n"
                    "    json.dump(data, fp)\n",
                    encoding="utf-8",
                )
                py_path = f"{stub_dir}:{orig_py}" if orig_py else str(stub_dir)
                load_cfg = json.loads

            cfg_env = {
                **os.environ,
                "GCP_PROJECT": "proj-1",
                "config_bucket": "bkt-1",
                "state_bucket": "state-1",
                "c2_topic": "topic: with 'quotes' & $var",
                "deployment_name": "ofe-1",
                "PYTHONPATH": py_path,
            }
            subprocess.run(
                [sys.executable, "-c", cfg_block], cwd=tmp_path, env=cfg_env, check=True
            )
            parsed = load_cfg(
                (tmp_path / "configuration.yaml").read_text(encoding="utf-8")
            )
            self.assertEqual(
                parsed["config"]["server"]["c2_topic"],
                "topic: with 'quotes' & $var",
            )

    def test_https_flag_gated_on_certbot_success_and_tf_uses_yamlencode(self):
        src = STARTUP_SH.read_text(encoding="utf-8")
        self.assertIn(
            "if /usr/bin/certbot --nginx --non-interactive --agree-tos --no-eff-email",
            src,
        )
        self.assertIn("OFE_HTTPS_ENABLED=1", src)
        self.assertIn("supervisorctl reread", src)
        self.assertIn("supervisorctl update", src)
        self.assertIn('crontab -u root -l >"${tmpcron}" 2>/dev/null || true', src)
        self.assertIn('if ! grep -Fq "/usr/bin/certbot renew" "${tmpcron}"; then', src)
        self.assertLess(
            src.index("WARNING: certbot failed for"),
            src.index('if ! grep -Fq "/usr/bin/certbot renew"'),
        )
        self.assertIn(
            'curl --fail -sSL --proto \'=https\' --tlsv1.2 --output "${WORKDIR}/grafana-gpg.key"',
            src,
        )
        self.assertIn('rpm --import "${WORKDIR}/grafana-gpg.key" || exit 1', src)
        self.assertIn("header_property = username", src)
        self.assertNotIn("header_property = email", src)

        tf_src = TF_MAIN.read_text(encoding="utf-8")
        self.assertIn("server_config_file = yamlencode({", tf_src)
        for key in (
            "django_username",
            "django_password",
            "django_email",
            "deploy_key1",
            "git_branch",
            "git_fork",
            "google_client_id",
            "google_client_secret",
        ):
            self.assertIn(key, tf_src)


if __name__ == "__main__":
    unittest.main()
