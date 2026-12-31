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

"""Unit tests for NAMD example download configuration."""

import re
import unittest
from pathlib import Path

EXAMPLES_DIR = Path(__file__).resolve().parents[1] / "static" / "examples"


class NamdExampleScriptsTests(unittest.TestCase):
    """Verify NAMD example scripts fetch archives over HTTPS with SHA-256 checks."""

    def test_namd_scripts_use_https_and_verify_checksums_before_extract(self):
        expected = {
            "namd_apoa1.sh": (
                "APOA1_SHA256",
                "apoa1.tar.gz",
                "https://www.ks.uiuc.edu/Research/namd/utilities/apoa1.tar.gz",
                "fe30322cc94d93dff6c4e517d28584c48d0d0a1a7b23e2cd74cdb36d03863b22",
            ),
            "namd_stmv.sh": (
                "STMV_SHA256",
                "stmv.tar.gz",
                "https://www.ks.uiuc.edu/Research/namd/utilities/stmv.tar.gz",
                "2ef8beaa22046f2bf4ddc85bb8141391a27041302f101f5302f937d04104ccdd",
            ),
        }
        for filename, (var_name, archive, url, digest) in expected.items():
            text = (EXAMPLES_DIR / filename).read_text(encoding="utf-8")
            non_comment_lines = [
                line for line in text.splitlines() if not line.lstrip().startswith("#")
            ]
            body = "\n".join(non_comment_lines)

            self.assertNotIn("http://", body, f"{filename} should not use http://")
            self.assertIn(url, body, f"{filename} should fetch via HTTPS")
            self.assertIn("--proto '=https'", body)
            self.assertIn("--tlsv1.2", body)

            match = re.search(rf'^{var_name}="([0-9a-f]{{64}})"$', body, re.MULTILINE)
            self.assertIsNotNone(match, f"{filename} must define 64-hex {var_name}")
            self.assertEqual(match.group(1), digest)

            self.assertIn("sha256sum --check --status", body)
            self.assertIn(f"rm -f {archive}", body)
            self.assertIn(f"tar xfz {archive} || exit 1", body)

            check_idx = body.index("sha256sum --check --status")
            tar_idx = body.index(f"tar xfz {archive}")
            self.assertLess(
                check_idx,
                tar_idx,
                f"{filename} must verify checksum before extracting archive",
            )


if __name__ == "__main__":
    unittest.main()
