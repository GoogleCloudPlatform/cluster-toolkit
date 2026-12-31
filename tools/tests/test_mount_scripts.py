# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""Unit tests for filesystem mount.sh argument validation."""

import filecmp
import os
import stat
import subprocess
import tempfile
import unittest

REPO_ROOT = os.path.abspath(os.path.join(os.path.dirname(__file__), "../.."))

STANDARD_MOUNT_SCRIPTS = [
    "community/modules/file-system/nfs-server/scripts/mount.sh",
    "modules/file-system/filestore/scripts/mount.sh",
    "modules/file-system/pre-existing-network-storage/scripts/mount.sh",
    "modules/file-system/cloud-storage-bucket/scripts/mount.sh",
    "modules/file-system/managed-lustre/scripts/mount.sh",
]

NETAPP_MOUNT_SCRIPT = "modules/file-system/netapp-volume/scripts/mount.sh"


def _write_executable(path: str, content: str) -> None:
    with open(path, "w", encoding="utf-8") as f:
        f.write(content)
    os.chmod(path, os.stat(path).st_mode | stat.S_IXUSR | stat.S_IXGRP | stat.S_IXOTH)


def _failing_stub_env(tmpdir: str) -> dict:
    for tool in ("grep", "findmnt", "mkdir", "mount", "chmod", "chown"):
        _write_executable(
            os.path.join(tmpdir, tool),
            f"#!/bin/bash\necho 'unexpected call to {tool}' >&2\nexit 99\n",
        )
    env = os.environ.copy()
    env["PATH"] = f"{tmpdir}:{env.get('PATH', '')}"
    return env


class MountScriptsValidationTest(unittest.TestCase):
    def test_standard_mount_scripts_are_identical(self) -> None:
        first = os.path.join(REPO_ROOT, STANDARD_MOUNT_SCRIPTS[0])
        for rel in STANDARD_MOUNT_SCRIPTS[1:]:
            other = os.path.join(REPO_ROOT, rel)
            self.assertTrue(
                filecmp.cmp(first, other, shallow=False),
                msg=f"{rel} differs from {STANDARD_MOUNT_SCRIPTS[0]}",
            )

    def test_standard_mount_scripts_reject_whitespace_in_every_arg(self) -> None:
        base_args = [
            "10.0.0.2",
            "/vol1",
            "/mnt/share",
            "nfs",
            "defaults,_netdev",
            "0755",
            "root:root",
        ]
        arg_names = [
            "SERVER_IP",
            "REMOTE_MOUNT",
            "LOCAL_MOUNT",
            "FS_TYPE",
            "MOUNT_OPTIONS",
            "LOCAL_MOUNT_MODE",
            "LOCAL_MOUNT_OWNER",
        ]
        bad_values = [
            "val with space",
            "val\twith\ttab",
            "val\nwith\nnewline",
            "val\rwith\rcr",
        ]

        with tempfile.TemporaryDirectory(prefix="mount-script-neg-") as tmpdir:
            env = _failing_stub_env(tmpdir)
            for rel in STANDARD_MOUNT_SCRIPTS:
                script_path = os.path.join(REPO_ROOT, rel)
                for idx, arg_name in enumerate(arg_names):
                    for bad_val in bad_values:
                        args = list(base_args)
                        args[idx] = bad_val
                        with self.subTest(script=rel, arg=arg_name, value=bad_val):
                            res = subprocess.run(
                                ["bash", script_path, *args],
                                capture_output=True,
                                text=True,
                                env=env,
                                timeout=10,
                                check=False,
                            )
                            self.assertEqual(res.returncode, 1)
                            self.assertIn(f"Invalid {arg_name}", res.stderr)

    def test_netapp_mount_script_rejects_whitespace_in_every_arg(self) -> None:
        script_path = os.path.join(REPO_ROOT, NETAPP_MOUNT_SCRIPT)
        base_args = [
            "10.0.0.2,10.0.0.3",
            "/vol1",
            "/mnt/netapp",
            "nfs",
            "defaults,_netdev",
        ]
        arg_names = [
            "SERVER_IPS",
            "REMOTE_MOUNT",
            "LOCAL_MOUNT",
            "FS_TYPE",
            "MOUNT_OPTIONS",
        ]
        bad_values = [
            "10.0.0.2 10.0.0.3",
            "val\twith\ttab",
            "val\nextra",
            "val\rextra",
        ]

        with tempfile.TemporaryDirectory(prefix="mount-script-netapp-neg-") as tmpdir:
            env = _failing_stub_env(tmpdir)
            for idx, arg_name in enumerate(arg_names):
                for bad_val in bad_values:
                    args = list(base_args)
                    args[idx] = bad_val
                    with self.subTest(arg=arg_name, value=bad_val):
                        res = subprocess.run(
                            ["bash", script_path, *args],
                            capture_output=True,
                            text=True,
                            env=env,
                            timeout=10,
                            check=False,
                        )
                        self.assertEqual(res.returncode, 1)
                        self.assertIn(f"Invalid {arg_name}", res.stderr)

    def test_notebook_literal_param_substitution_preserves_validation(self) -> None:
        # community/modules/compute/notebook/main.tf performs global literal
        # replace() for "$1".."$5" on mount_runner.content.
        notebook_scripts = [
            "modules/file-system/cloud-storage-bucket/scripts/mount.sh",
            "modules/file-system/pre-existing-network-storage/scripts/mount.sh",
        ]
        with tempfile.TemporaryDirectory(prefix="mount-script-notebook-") as tmpdir:
            env = _failing_stub_env(tmpdir)
            for rel in notebook_scripts:
                script_path = os.path.join(REPO_ROOT, rel)
                with open(script_path, "r", encoding="utf-8") as f:
                    content = f.read()
                rendered = (
                    content.replace("$1", "not-used")
                    .replace("$2", "my-bucket")
                    .replace("$3", '"/mnt/bad\tmount"')
                    .replace("$4", "gcsfuse")
                    .replace("$5", "defaults,_netdev")
                )
                rendered_path = os.path.join(tmpdir, "rendered_mount.sh")
                with open(rendered_path, "w", encoding="utf-8") as f:
                    f.write(rendered)
                with self.subTest(script=rel):
                    res = subprocess.run(
                        ["bash", rendered_path],
                        capture_output=True,
                        text=True,
                        env=env,
                        timeout=10,
                        check=False,
                    )
                    self.assertEqual(res.returncode, 1)
                    self.assertIn("Invalid LOCAL_MOUNT", res.stderr)

    def test_empty_optional_args_pass_validation(self) -> None:
        # Use stubbed grep/findmnt so scripts exit 0 cleanly without modifying /etc/fstab.
        with tempfile.TemporaryDirectory(prefix="mount-script-test-") as tmpdir:
            _write_executable(os.path.join(tmpdir, "grep"), "#!/bin/bash\nexit 0\n")
            _write_executable(os.path.join(tmpdir, "findmnt"), "#!/bin/bash\nexit 0\n")
            env = os.environ.copy()
            env["PATH"] = f"{tmpdir}:{env.get('PATH', '')}"

            std_script = os.path.join(REPO_ROOT, STANDARD_MOUNT_SCRIPTS[0])
            res = subprocess.run(
                ["bash", std_script, "not-used", "my-bucket", "/mnt/gcs", "gcsfuse", ""],
                capture_output=True,
                text=True,
                env=env,
                timeout=10,
                check=False,
            )
            self.assertEqual(res.returncode, 0, msg=res.stderr)
            self.assertIn("Skipping mounting source: my-bucket", res.stdout)

            res = subprocess.run(
                [
                    "bash",
                    std_script,
                    "10.0.0.2",
                    "/vol1",
                    "/mnt/share",
                    "nfs",
                    "defaults,_netdev",
                    "0755",
                    "root:root",
                ],
                capture_output=True,
                text=True,
                env=env,
                timeout=10,
                check=False,
            )
            self.assertEqual(res.returncode, 0, msg=res.stderr)
            self.assertIn("Skipping mounting source: 10.0.0.2:/vol1", res.stdout)

            netapp_script = os.path.join(REPO_ROOT, NETAPP_MOUNT_SCRIPT)
            res = subprocess.run(
                ["bash", netapp_script, "10.0.0.2,10.0.0.3", "/vol1", "/mnt/netapp", "nfs", ""],
                capture_output=True,
                text=True,
                env=env,
                timeout=10,
                check=False,
            )
            self.assertEqual(res.returncode, 0, msg=res.stderr)
            self.assertIn("Skipping mounting source:", res.stdout)


if __name__ == "__main__":
    unittest.main()
