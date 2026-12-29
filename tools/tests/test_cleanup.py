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

"""Unit tests for tools/cleanup.sh."""

import os
import stat
import subprocess
import tempfile
import textwrap
import unittest

REPO_ROOT = os.path.abspath(os.path.join(os.path.dirname(__file__), "../.."))
CLEANUP_SH_PATH = os.path.join(REPO_ROOT, "tools/cleanup.sh")


class ProcessCustomRolesTest(unittest.TestCase):
    """Hermetic tests for process_custom_roles protection logic."""

    def _run_process_custom_roles(
        self,
        roles_tsv: str,
        active_build_prefixes: list[str] | None = None,
        protected_deployments: list[str] | None = None,
        exclusion_map: list[str] | None = None,
    ) -> tuple[subprocess.CompletedProcess[str], list[str]]:
        with tempfile.TemporaryDirectory(prefix="cleanup-sh-test-") as tmpdir:
            bin_dir = os.path.join(tmpdir, "bin")
            os.makedirs(bin_dir)
            roles_file = os.path.join(tmpdir, "roles.tsv")
            deletes_log = os.path.join(tmpdir, "deletes.log")

            with open(roles_file, "w", encoding="utf-8") as fh:
                fh.write(roles_tsv)

            fake_gcloud = os.path.join(bin_dir, "gcloud")
            with open(fake_gcloud, "w", encoding="utf-8") as fh:
                fh.write(
                    textwrap.dedent(
                        f"""\
                        #!/usr/bin/env bash
                        if [[ "${{1:-}}" == "iam" && "${{2:-}}" == "roles" && "${{3:-}}" == "list" ]]; then
                            cat "{roles_file}"
                            exit 0
                        fi
                        if [[ "${{1:-}}" == "iam" && "${{2:-}}" == "roles" && "${{3:-}}" == "delete" ]]; then
                            echo "${{4:-}}" >> "{deletes_log}"
                            exit 0
                        fi
                        exit 0
                        """
                    )
                )
            os.chmod(fake_gcloud, os.stat(fake_gcloud).st_mode | stat.S_IXUSR)

            setup_lines = [
                f'source "{CLEANUP_SH_PATH}"',
                'PROJECT_ID="test-project"',
                'DRY_RUN="false"',
                'ERROR_COUNT=0',
            ]
            for prefix in active_build_prefixes or []:
                setup_lines.append(f'ACTIVE_BUILD_PREFIXES["{prefix}"]=1')
            for deployment in protected_deployments or []:
                setup_lines.append(f'PROTECTED_DEPLOYMENTS["{deployment}"]=1')
            for item in exclusion_map or []:
                setup_lines.append(f'EXCLUSION_MAP["{item}"]=1')
            setup_lines.append("process_custom_roles")

            env = os.environ.copy()
            env["PATH"] = f"{bin_dir}:{env.get('PATH', '')}"

            proc = subprocess.run(
                ["bash", "-c", "\n".join(setup_lines)],
                capture_output=True,
                text=True,
                env=env,
                check=False,
            )
            deleted: list[str] = []
            if os.path.exists(deletes_log):
                with open(deletes_log, "r", encoding="utf-8") as fh:
                    deleted = [line.strip() for line in fh if line.strip()]
            return proc, deleted

    def test_protects_active_build_prefixes_and_protected_deployments(self) -> None:
        roles_tsv = "\n".join(
            [
                "projects/test-project/roles/enter_ab12cd.controller\tLeast-privilege permissions for controller",
                "projects/test-project/roles/enter_ab12cd.controller.scoped\tLeast-privilege permissions for controller (scoped)",
                "projects/test-project/roles/dep_one.worker\tLeast-privilege permissions for worker",
                "projects/test-project/roles/dep_one0.worker\tLeast-privilege permissions for worker",
                "projects/test-project/roles/pinned_role.sa\tLeast-privilege permissions for sa",
                "projects/test-project/roles/stale_dep.controller\tLeast-privilege permissions for controller",
                "projects/test-project/roles/unrelated.custom_role\tUser managed custom role",
            ]
        ) + "\n"

        proc, deleted = self._run_process_custom_roles(
            roles_tsv=roles_tsv,
            active_build_prefixes=["ab12cd"],
            protected_deployments=["dep-one"],
            exclusion_map=["pinned_role.sa"],
        )

        self.assertEqual(proc.returncode, 0, msg=proc.stderr + proc.stdout)
        self.assertEqual(
            deleted,
            [
                "dep_one0.worker",
                "stale_dep.controller",
            ],
        )

    def test_build_prefix_only_matches_deployment_prefix_segment(self) -> None:
        roles_tsv = (
            "projects/test-project/roles/stale_dep.ab12cd_sa\t"
            "Least-privilege permissions for sa\n"
        )

        proc, deleted = self._run_process_custom_roles(
            roles_tsv=roles_tsv,
            active_build_prefixes=["ab12cd"],
        )

        self.assertEqual(proc.returncode, 0, msg=proc.stderr + proc.stdout)
        self.assertEqual(deleted, ["stale_dep.ab12cd_sa"])


if __name__ == "__main__":
    unittest.main()
