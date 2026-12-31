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
"""Tests for scoped temporary directories and log paths across OFE."""

import ast
import importlib.util
from pathlib import Path
import re
import socket
import subprocess
import sys
import types
import unittest
from unittest import mock

OFE_DIR = Path(__file__).resolve().parents[3]
C2_DAEMON_PATH = (
    OFE_DIR
    / "infrastructure_files"
    / "gcs_bucket"
    / "clusters"
    / "ansible_setup"
    / "roles"
    / "c2_daemon"
    / "files"
    / "ghpcfe_c2daemon.py"
)
SPACK_TASKS_PATH = (
    OFE_DIR
    / "infrastructure_files"
    / "gcs_bucket"
    / "clusters"
    / "ansible_setup"
    / "roles"
    / "spack_install"
    / "tasks"
    / "main.yaml"
)
NGINX_CONF_PATH = OFE_DIR / "website" / "nginx.conf"
WEBSERVER_STARTUP_PATH = (
    OFE_DIR / "infrastructure_files" / "gcs_bucket" / "webserver" / "startup.sh"
)
DEV_GUIDE_PATH = OFE_DIR / "docs" / "developer_guide.md"
CLUSTERS_VIEW_PATH = (
    OFE_DIR / "website" / "ghpcfe" / "views" / "clusters.py"
)


def _load_c2_daemon():
    """Import ghpcfe_c2daemon.py with external cloud/system dependencies stubbed."""
    fake_yaml = types.ModuleType("yaml")
    fake_yaml.safe_load = lambda _fh: {
        "cluster_id": 2,
        "cluster_bucket": "fe-bucket",
        "spack_path": "/opt/cluster/spack",
        "subscription_path": "projects/p/subscriptions/s-cluster_2",
        "topic_path": "projects/p/topics/s-c2resp",
    }
    google_pkg = types.ModuleType("google")
    google_pkg.__path__ = []
    google_cloud = types.ModuleType("google.cloud")
    google_cloud.__path__ = []
    google_cloud.pubsub = types.SimpleNamespace(
        PublisherClient=mock.MagicMock(),
        SubscriberClient=mock.MagicMock(),
    )
    google_cloud.storage = types.SimpleNamespace(Client=mock.MagicMock())
    stubs = {
        "pexpect": types.ModuleType("pexpect"),
        "requests": types.ModuleType("requests"),
        "yaml": fake_yaml,
        "google": google_pkg,
        "google.cloud": google_cloud,
        "google.cloud.pubsub": google_cloud.pubsub,
        "google.cloud.storage": google_cloud.storage,
    }
    with mock.patch.dict(sys.modules, stubs), mock.patch(
        "logging.handlers.SysLogHandler",
        return_value=mock.MagicMock(level=0),
    ), mock.patch("builtins.open", mock.mock_open(read_data="{}")):
        spec = importlib.util.spec_from_file_location(
            "ofe_c2daemon_temp_paths_test", C2_DAEMON_PATH
        )
        mod = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(mod)
    return mod


class C2DaemonTempPathTests(unittest.TestCase):
    """Verify ghpcfe_c2daemon uses scoped temporary directories and system logs."""

    def setUp(self):
        self.daemon = _load_c2_daemon()

    def test_rerun_ansible_uses_scoped_tempdir_uploads_log_and_cleans_up(self):
        seen = {}

        def fake_download(prefix, target_dir):
            seen["prefix"] = prefix
            seen["ansible_dir"] = Path(target_dir)
            self.assertEqual(prefix, "clusters/ansible_setup")
            self.assertNotEqual(Path(target_dir), Path("/tmp/ansible_setup"))
            self.assertTrue(Path(target_dir).is_dir())

        def fake_run(cmd, check, cwd, stdout, stderr):
            seen["cmd"] = cmd
            seen["check"] = check
            seen["cwd"] = Path(cwd)
            seen["stderr"] = stderr
            seen["hosts"] = (Path(cwd) / "hosts").read_text(encoding="utf-8")
            stdout.write("ansible ok\n")
            stdout.flush()

        def fake_upload(log_dict):
            seen["upload_keys"] = list(log_dict)
            log_path = Path(log_dict["controller_logs/tmp/ansible.log"])
            seen["log_path"] = log_path
            seen["log_contents"] = log_path.read_text(encoding="utf-8")

        with mock.patch.object(
            self.daemon, "_download_gcs_directory", side_effect=fake_download
        ), mock.patch.object(
            self.daemon.subprocess, "run", side_effect=fake_run
        ), mock.patch.object(
            self.daemon, "_upload_log_files", side_effect=fake_upload
        ):
            self.daemon._rerun_ansible()  # pylint: disable=protected-access

        self.assertEqual(seen["cmd"], ["ansible-playbook", "./controller.yaml"])
        self.assertTrue(seen["check"])
        self.assertEqual(seen["stderr"], subprocess.STDOUT)
        self.assertEqual(seen["cwd"], seen["ansible_dir"])
        self.assertEqual(seen["hosts"], f"{socket.gethostname()}\n")
        self.assertEqual(seen["upload_keys"], ["controller_logs/tmp/ansible.log"])
        self.assertEqual(seen["log_contents"], "ansible ok\n")
        self.assertNotEqual(seen["log_path"], Path("/tmp/ansible.log"))
        self.assertFalse(seen["ansible_dir"].parent.exists())

    def test_rerun_ansible_uploads_log_and_cleans_up_on_playbook_failure(self):
        seen = {}

        def fake_download(_prefix, target_dir):
            seen["tmpdir"] = Path(target_dir).parent

        def fake_run(cmd, check, cwd, stdout, stderr):
            stdout.write("ansible failed\n")
            stdout.flush()
            raise subprocess.CalledProcessError(returncode=2, cmd=cmd)

        def fake_upload(log_dict):
            log_path = Path(log_dict["controller_logs/tmp/ansible.log"])
            seen["uploaded"] = log_path.read_text(encoding="utf-8")

        with mock.patch.object(
            self.daemon, "_download_gcs_directory", side_effect=fake_download
        ), mock.patch.object(
            self.daemon.subprocess, "run", side_effect=fake_run
        ), mock.patch.object(
            self.daemon, "_upload_log_files", side_effect=fake_upload
        ):
            with self.assertRaises(subprocess.CalledProcessError):
                self.daemon._rerun_ansible()  # pylint: disable=protected-access

        self.assertEqual(seen["uploaded"], "ansible failed\n")
        self.assertFalse(seen["tmpdir"].exists())

    def test_rerun_ansible_cleans_up_on_download_error_without_upload(self):
        seen = {}

        def failing_download(_prefix, target_dir):
            seen["tmpdir"] = Path(target_dir).parent
            raise OSError("gcs unreachable")

        with mock.patch.object(
            self.daemon,
            "_download_gcs_directory",
            side_effect=failing_download,
        ), mock.patch.object(
            self.daemon.subprocess, "run"
        ) as mock_run, mock.patch.object(
            self.daemon, "_upload_log_files"
        ) as mock_upload:
            with self.assertRaisesRegex(OSError, "gcs unreachable"):
                self.daemon._rerun_ansible()  # pylint: disable=protected-access

        mock_run.assert_not_called()
        mock_upload.assert_not_called()
        self.assertFalse(seen["tmpdir"].exists())

    def test_rerun_ansible_upload_error_does_not_mask_playbook_outcome(self):
        def fake_run(_cmd, check, cwd, stdout, stderr):
            stdout.write("ok\n")
            stdout.flush()

        with mock.patch.object(
            self.daemon, "_download_gcs_directory"
        ), mock.patch.object(
            self.daemon.subprocess, "run", side_effect=fake_run
        ), mock.patch.object(
            self.daemon, "_upload_log_files", side_effect=OSError("upload down")
        ):
            # Successful playbook stays successful even if log upload fails.
            self.daemon._rerun_ansible()  # pylint: disable=protected-access

        with mock.patch.object(
            self.daemon, "_download_gcs_directory"
        ), mock.patch.object(
            self.daemon.subprocess,
            "run",
            side_effect=subprocess.CalledProcessError(1, ["ansible-playbook"]),
        ), mock.patch.object(
            self.daemon, "_upload_log_files", side_effect=OSError("upload down")
        ):
            # Original playbook error is preserved if log upload also fails.
            with self.assertRaises(subprocess.CalledProcessError):
                self.daemon._rerun_ansible()  # pylint: disable=protected-access

    def test_cb_sync_uploads_expected_controller_logs(self):
        uploaded = {}
        with mock.patch.object(
            self.daemon, "_upload_log_files", side_effect=uploaded.update
        ), mock.patch.object(
            self.daemon, "_download_gcs_directory"
        ), mock.patch.object(
            self.daemon.subprocess, "run"
        ), mock.patch.object(
            self.daemon, "send_message"
        ) as mock_send:
            self.daemon.cb_sync({"ackid": "ack-1"})

        ansible_local = uploaded.get("controller_logs/tmp/ansible.log", "")
        self.assertTrue(ansible_local.endswith("/ansible.log"), ansible_local)
        self.assertEqual(
            {
                k: v
                for k, v in uploaded.items()
                if k != "controller_logs/tmp/ansible.log"
            },
            {
                "controller_logs/tmp/setup.log": "/var/log/slurm/setup.log",
                "controller_logs/var/log/messages": "/var/log/messages",
                "controller_logs/var/log/slurm/slurmctld.log": (
                    "/var/log/slurm/slurmctld.log"
                ),
                "controller_logs/var/log/slurm/resume.log": (
                    "/var/log/slurm/resume.log"
                ),
                "controller_logs/var/log/slurm/suspend.log": (
                    "/var/log/slurm/suspend.log"
                ),
            },
        )
        clusters_tree = ast.parse(CLUSTERS_VIEW_PATH.read_text(encoding="utf-8"))
        log_view = next(
            n
            for n in clusters_tree.body
            if isinstance(n, ast.ClassDef) and n.name == "ClusterLogFileView"
        )
        valid_logs = next(
            n.value
            for n in log_view.body
            if isinstance(n, ast.Assign)
            and [ast.unparse(t) for t in n.targets] == ["valid_logs"]
        )
        view_gcs_keys = {
            f"controller_logs/{kv['args'].elts[1].value}"
            for entry in valid_logs.elts
            if (kv := {k.value: v for k, v in zip(entry.keys, entry.values)})
            and ast.unparse(kv["type"]) == "GCSFile"
        }
        self.assertEqual(view_gcs_keys, set(uploaded))
        mock_send.assert_called_once_with(
            "ACK", {"ackid": "ack-1", "status": "i"}
        )


class OfeStaticTempPathTests(unittest.TestCase):
    """Static checks for Spack role, nginx config, docs, and refactored OFE paths."""

    def test_spack_install_role_uses_ansible_tempfile_and_safe_chdir(self):
        src = SPACK_TASKS_PATH.read_text(encoding="utf-8")
        self.assertNotIn("/tmp/spack_pkg.yml", src)
        self.assertIn('chdir: "{{ spack_dir }}"', src)

        if importlib.util.find_spec("yaml") is not None:
            import yaml  # pylint: disable=import-outside-toplevel

            tasks = yaml.safe_load(src)
            reindex_task = next(
                t for t in tasks if t.get("name") == "Init Spack DB"
            )
            self.assertEqual(
                reindex_task.get("args", {}).get("chdir"), "{{ spack_dir }}"
            )

            blocks = [t for t in tasks if "block" in t]
            self.assertEqual(len(blocks), 1)
            blk = blocks[0]
            self.assertIn("always", blk)
            tmp_task = blk["block"][0]
            self.assertIn("ansible.builtin.tempfile", tmp_task)
            reg_var = tmp_task["register"]
            copy_task = blk["block"][1]
            self.assertEqual(
                copy_task["ansible.builtin.copy"]["dest"],
                f"{{{{ {reg_var}.path }}}}",
            )
            self.assertEqual(copy_task["ansible.builtin.copy"]["mode"], "0600")
            cmd_task = blk["block"][2]
            self.assertIn(
                f"{{{{ {reg_var}.path }}}}", cmd_task["ansible.builtin.command"]
            )
            cleanup_task = blk["always"][0]
            self.assertEqual(
                cleanup_task["ansible.builtin.file"]["path"],
                f"{{{{ {reg_var}.path }}}}",
            )
            self.assertEqual(
                cleanup_task["ansible.builtin.file"]["state"], "absent"
            )
            self.assertIn(f"{reg_var}.path is defined", cleanup_task["when"])
        else:
            self.assertIn("ansible.builtin.tempfile:", src)
            self.assertIn("block:", src)
            self.assertIn("always:", src)
            self.assertIn("mode: '0600'", src)
            self.assertIn("state: absent", src)

    def test_nginx_conf_uses_private_proxy_temp_path(self):
        src = NGINX_CONF_PATH.read_text(encoding="utf-8")
        self.assertIn("proxy_temp_path /opt/gcluster/run/proxy_temp;", src)
        self.assertNotIn("proxy_temp_path /tmp", src)
        # Verify startup.sh creates the parent /opt/gcluster/run with 0700.
        startup_src = WEBSERVER_STARTUP_PATH.read_text(encoding="utf-8")
        self.assertIn("mkdir -m 700 /opt/gcluster/run", startup_src)

    def test_developer_guide_references_var_log_ofe_startup(self):
        src = DEV_GUIDE_PATH.read_text(encoding="utf-8")
        self.assertIn("/var/log/ofe-startup.log", src)
        self.assertNotIn("/tmp/startup.log", src)

    def test_no_fixed_tmp_paths_in_refactored_ofe_files(self):
        scoped_targets = [
            OFE_DIR / "infrastructure_files" / "cluster_startup" / "templates",
            OFE_DIR
            / "infrastructure_files"
            / "gcs_bucket"
            / "clusters"
            / "ansible_setup"
            / "roles"
            / "c2_daemon",
            OFE_DIR
            / "infrastructure_files"
            / "gcs_bucket"
            / "clusters"
            / "ansible_setup"
            / "roles"
            / "spack_install",
            OFE_DIR / "infrastructure_files" / "gcs_bucket" / "workbench",
            NGINX_CONF_PATH,
            OFE_DIR / "website" / "ghpcfe",
            DEV_GUIDE_PATH,
        ]
        skip_dirs = {"tests", "static", "__pycache__"}
        tmp_re = re.compile(r"(?:/var)?/tmp\b")
        unexpected = []
        scanned = 0

        for target in scoped_targets:
            self.assertTrue(target.exists(), f"Expected path missing: {target}")
            paths = [target] if target.is_file() else sorted(target.rglob("*"))
            for path in paths:
                if not path.is_file():
                    continue
                rel_parts = path.relative_to(OFE_DIR).parts
                if any(part in skip_dirs for part in rel_parts):
                    continue
                try:
                    text = path.read_text(encoding="utf-8")
                except UnicodeDecodeError:
                    continue
                scanned += 1
                for lineno, line in enumerate(text.splitlines(), 1):
                    # Strip only the preserved GCS object-key prefix so any
                    # local /tmp path on the same line is still caught.
                    cleaned = line.replace("controller_logs/tmp/", "")
                    if tmp_re.search(cleaned):
                        unexpected.append(
                            f"{path.relative_to(OFE_DIR)}:{lineno}: "
                            f"{line.strip()}"
                        )
        self.assertGreater(scanned, 0)
        self.assertEqual(unexpected, [])


if __name__ == "__main__":
    unittest.main()
