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

"""Static-asset regression tests for OFE templates.

Importable without Django so root unittest/pytest runs these tests directly.
"""

import re
import unittest
from pathlib import Path

WEBSITE_DIR = Path(__file__).resolve().parents[2]
GHPCFE_DIR = WEBSITE_DIR / "ghpcfe"
TEMPLATES_DIR = GHPCFE_DIR / "templates"
STATIC_DIR = GHPCFE_DIR / "static"

_STATIC_TAG_RE = re.compile(r"\{%\s*static\s+(['\"])([^'\"]+)\1\s*%\}")
_FORBIDDEN_REF_RE = re.compile(
    r"\$\.cookie\b|jQuery\.cookie\b|jquery\.cookie\.js|"
    r"js/jquery\.formset\.js|"
    r"['\"](?:js|css)/jquery-ui\.(?:js|css)|"
    r"['\"]js/bootstrap(?:\.(?:bundle|esm))?(?:\.min)?\.js|"
    r"bootstrap[^\s'\"]*\.map"
)


class StaticAssetTemplateTests(unittest.TestCase):
    """Verify OFE template static tags resolve and drop removed JS assets."""

    def test_all_static_tag_references_exist(self):
        checked = 0
        for path in sorted(TEMPLATES_DIR.rglob("*.html")):
            html = path.read_text(encoding="utf-8")
            for match in _STATIC_TAG_RE.finditer(html):
                rel = match.group(2)
                if "{{" in rel or "{%" in rel:
                    continue
                checked += 1
                with self.subTest(template=str(path.relative_to(TEMPLATES_DIR)), asset=rel):
                    self.assertTrue(
                        (STATIC_DIR / rel).is_file(),
                        f"Missing static asset {rel!r} referenced by {path}",
                    )
        self.assertGreater(checked, 0)

    def test_no_removed_js_asset_references_remain(self):
        for path in sorted(TEMPLATES_DIR.rglob("*.html")):
            html = path.read_text(encoding="utf-8")
            with self.subTest(template=str(path.relative_to(TEMPLATES_DIR))):
                self.assertNotRegex(html, _FORBIDDEN_REF_RE)

    def test_forbidden_ref_regex_matches_removed_bootstrap_files(self):
        removed = (
            "'js/bootstrap.js'",
            "'js/bootstrap.min.js'",
            "'js/bootstrap.bundle.js'",
            "'js/bootstrap.bundle.min.js'",
            "'js/bootstrap.esm.js'",
            "'js/bootstrap.esm.min.js'",
            "'js/bootstrap.bundle.min.js.map'",
        )
        for ref in removed:
            with self.subTest(ref=ref):
                self.assertRegex(ref, _FORBIDDEN_REF_RE)
        cdn = (
            "https://cdn.jsdelivr.net/npm/bootstrap@5.3.9/dist/js/"
            "bootstrap.bundle.min.js"
        )
        self.assertNotRegex(cdn, _FORBIDDEN_REF_RE)

    def test_cookies_js_loaded_only_in_base_generic(self):
        base = (TEMPLATES_DIR / "base_generic.html").read_text(encoding="utf-8")
        self.assertEqual(base.count("js/cookies.js"), 1)
        for path in sorted(TEMPLATES_DIR.rglob("*.html")):
            if path.name == "base_generic.html":
                continue
            html = path.read_text(encoding="utf-8")
            with self.subTest(template=str(path.relative_to(TEMPLATES_DIR))):
                self.assertNotIn("js/cookies.js", html)


    def test_vendored_jquery_ui_assets_removed(self):
        self.assertFalse((STATIC_DIR / "js" / "jquery-ui.js").exists())
        self.assertFalse((STATIC_DIR / "css" / "jquery-ui.css").exists())
        self.assertRegex("'js/jquery-ui.js'", _FORBIDDEN_REF_RE)
        self.assertRegex("'css/jquery-ui.css'", _FORBIDDEN_REF_RE)
        cdn = "https://code.jquery.com/ui/1.13.2/jquery-ui.min.js"
        self.assertNotRegex(cdn, _FORBIDDEN_REF_RE)


if __name__ == "__main__":
    unittest.main()
