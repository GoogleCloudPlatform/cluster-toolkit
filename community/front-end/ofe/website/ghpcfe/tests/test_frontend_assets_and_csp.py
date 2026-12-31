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

"""Regression tests for OFE frontend library versions, Bootstrap 5 markup, and CSP.

Importable without Django so root pytest/unittest runs these tests directly.
"""

import ast
import html as html_lib
import importlib.util
import re
import sys
import tempfile
import types
import unittest
from html.parser import HTMLParser
from unittest import mock

try:
    from .test_config_file_permissions import (
        _CSP,
        GHPCFE_DIR,
        WEBSITE_DIR,
        _load_settings_in_tempdir,
        _module,
        _package,
    )
except ImportError:
    from test_config_file_permissions import (
        _CSP,
        GHPCFE_DIR,
        WEBSITE_DIR,
        _load_settings_in_tempdir,
        _module,
        _package,
    )

TEMPLATE_DIRS = (
    GHPCFE_DIR / "templates",
    WEBSITE_DIR / "templates",
)
BASE_GENERIC = GHPCFE_DIR / "templates" / "base_generic.html"
FORMS_PY = GHPCFE_DIR / "forms.py"
GRAFANA_VIEW_PY = GHPCFE_DIR / "views" / "grafana.py"

BOOTSTRAP_CSS_URL = (
    "https://cdn.jsdelivr.net/npm/bootstrap@5.3.9/dist/css/bootstrap.min.css"
)
BOOTSTRAP_CSS_SRI = (
    "sha384-yEPZ7jP9S0QKiUQ0m3jjsO4ProIW7wvR9gXkI7JOGa2XVsw53Yke2bsdkBbjmmiX"
)
BOOTSTRAP_JS_URL = (
    "https://cdn.jsdelivr.net/npm/bootstrap@5.3.9/dist/js/bootstrap.bundle.min.js"
)
BOOTSTRAP_JS_SRI = (
    "sha384-WyOxWvTyr1QaMPfiPJSv76iReVthorl5uWlFtZPyK0IEB0hGzo9y5Bp9mYanr8Bu"
)
JQUERY_JS_URL = "https://code.jquery.com/jquery-3.7.1.min.js"
JQUERY_JS_SRI = "sha256-/JqT3SQfawRcv/BIHPThkBvs0OEvtFFmqPF/lYI/Cxo="
JQUERY_UI_CSS_URL = (
    "https://code.jquery.com/ui/1.13.2/themes/base/jquery-ui.min.css"
)
JQUERY_UI_CSS_SRI = "sha256-VNxxeWv78fBpVZ3cM8LomS7+xUH2IXl6hJ1EKmmCJpY="
JQUERY_UI_JS_URL = "https://code.jquery.com/ui/1.13.2/jquery-ui.min.js"
JQUERY_UI_JS_SRI = "sha256-lSjKY0/srUM9BE3dPm+c4fBo1dky2v27Gdjm2uoZaL0="
JQUERY_UI_IMG_PREFIX = "https://code.jquery.com/ui/1.13.2/themes/base/images/"

_NONCE_PLACEHOLDER = "__OFE_CSP_NONCE__"
_EXPR_PLACEHOLDER = "__OFE_EXPR__"
_DJANGO_BLOCK_COMMENT_RE = re.compile(
    r"\{%\s*comment\b[^%]*%\}.*?\{%\s*endcomment\s*%\}", re.S
)
_DJANGO_LINE_COMMENT_RE = re.compile(r"\{#[^\r\n]*?#\}")
_DJANGO_NONCE_RE = re.compile(r"\{\{\s*csp_nonce\s*\}\}")
_UNQUOTED_ATTR_VAL_RE = re.compile(
    r"([A-Za-z_:][\w:.-]*\s*=\s*)(?:\{\{.*?\}\}|\{%.*?%\})", re.S
)
_DJANGO_TAG_RE = re.compile(r"\{%.*?%\}|\{\{.*?\}\}", re.S)
_INLINE_EVENT_NAME_RE = re.compile(r"^on[a-z]+$", re.I)
_URI_ATTR_NAMES = frozenset({"href", "src", "action", "formaction", "data"})
_ASCII_WS_RE = re.compile(r"[\x00-\x20]+")
_LEGACY_BS4_ATTR_NAMES = frozenset(
    {
        "data-toggle",
        "data-target",
        "data-dismiss",
        "data-parent",
        "data-slide",
        "data-slide-to",
        "data-ride",
        "data-interval",
        "data-pause",
        "data-keyboard",
        "data-backdrop",
        "data-placement",
        "data-trigger",
        "data-content",
        "data-spy",
        "data-offset",
        "data-boundary",
        "data-display",
        "data-flip",
        "data-reference",
        "data-original-title",
        "data-html",
        "data-animation",
        "data-delay",
        "data-container",
        "data-template",
    }
)
_LEGACY_BS4_CLASS_RE = re.compile(
    r"^(?:(?:ml|mr|pl|pr)-(?:(?:sm|md|lg|xl)-)?(?:[0-5]|auto|n[1-5])|"
    r"dropdown-menu-(?:(?:sm|md|lg|xl)-)?(?:left|right)|"
    r"form-group|"
    r"custom-(?:control(?:-[a-z]+)?|checkbox|radio|switch|select|file(?:-[a-z]+)?|range)|"
    r"font-(?:weight-(?:bold|bolder|normal|light|lighter)|italic))$"
)
_EXTENDS_BASE_RE = re.compile(r"""\{%\s*extends\s+['"]base_generic\.html['"]\s*%\}""")

_ALLOWED_DELEGATED_PARTIALS = frozenset({"registry/_container_rows.html"})
_CRISPY_SELECT_FIELDS = frozenset({"registry", "container_image"})
_FORM_INIT_HELPER_CLASSES = frozenset(
    {
        "ClusterMountPointForm",
        "ClusterPartitionForm",
        "WorkbenchMountPointForm",
    }
)
_BARE_SELECT_CALL_COUNT = 2
_STYLED_SELECT_CALL_COUNT = 58


class _TemplateTagParser(HTMLParser):
    """Collect start/startend tags and script bodies from normalized templates."""

    def __init__(self):
        super().__init__(convert_charrefs=True)
        self.tags = []
        self.scripts = []
        self._in_head = False
        self._in_script = False
        self._cur_script_attrs = None
        self._cur_script_in_head = False
        self._cur_script_chunks = []

    def handle_starttag(self, tag, attrs):
        if tag == "head":
            self._in_head = True
        self.tags.append((tag, attrs, self._in_head))
        if tag == "script":
            self._in_script = True
            self._cur_script_attrs = attrs
            self._cur_script_in_head = self._in_head
            self._cur_script_chunks = []

    def handle_startendtag(self, tag, attrs):
        self.tags.append((tag, attrs, self._in_head))
        if tag == "script":
            self.scripts.append((attrs, "", self._in_head))

    def handle_endtag(self, tag):
        if tag == "head":
            self._in_head = False
        if tag == "script" and self._in_script:
            self.scripts.append(
                (
                    self._cur_script_attrs,
                    "".join(self._cur_script_chunks),
                    self._cur_script_in_head,
                )
            )
            self._in_script = False

    def handle_data(self, data):
        if self._in_script:
            self._cur_script_chunks.append(data)

    def close(self):
        super().close()
        if self._in_script:
            self.scripts.append(
                (
                    self._cur_script_attrs,
                    "".join(self._cur_script_chunks),
                    self._cur_script_in_head,
                )
            )
            self._in_script = False


def _parse_template(raw_html):
    cleaned = _DJANGO_BLOCK_COMMENT_RE.sub("", raw_html)
    cleaned = _DJANGO_LINE_COMMENT_RE.sub("", cleaned)
    cleaned = _DJANGO_NONCE_RE.sub(_NONCE_PLACEHOLDER, cleaned)
    cleaned = _UNQUOTED_ATTR_VAL_RE.sub(rf"\1{_EXPR_PLACEHOLDER}", cleaned)
    cleaned = _DJANGO_TAG_RE.sub(" ", cleaned)
    parser = _TemplateTagParser()
    parser.feed(cleaned)
    parser.close()
    return parser


def _iter_html_templates():
    for root in TEMPLATE_DIRS:
        for path in sorted(root.rglob("*.html")):
            yield root, path


def _attr_values(attrs, name):
    return [val for key, val in attrs if key == name]


def _first_attr(attrs, name):
    vals = _attr_values(attrs, name)
    return vals[0] if vals else None


def _class_tokens(attrs):
    tokens = []
    for val in _attr_values(attrs, "class"):
        if val:
            tokens.extend(val.split())
    return tokens


def _is_javascript_uri(value):
    if not value:
        return False
    normalized = _ASCII_WS_RE.sub("", html_lib.unescape(value)).lower()
    return normalized.startswith("javascript:")


def _dict_string_class(dict_node):
    if not isinstance(dict_node, ast.Dict):
        return None
    for key, val in zip(dict_node.keys, dict_node.values):
        if (
            isinstance(key, ast.Constant)
            and key.value == "class"
            and isinstance(val, ast.Constant)
            and isinstance(val.value, str)
        ):
            return val.value
    return None


def _call_name(call_node):
    fn = call_node.func
    if isinstance(fn, ast.Attribute):
        return fn.attr
    if isinstance(fn, ast.Name):
        return fn.id
    return ""


class FrontendAssetsAndBootstrapTests(unittest.TestCase):
    """Verify Bootstrap 5.3.9, jQuery 3.7.1, and migrated markup."""

    def test_base_generic_pins_bootstrap_5_3_9_and_jquery_3_7_1_with_sri(self):
        for root, path in _iter_html_templates():
            rel = path.relative_to(root.parent).as_posix()
            raw = path.read_text(encoding="utf-8")
            with self.subTest(template=rel):
                self.assertNotIn("bootstrap@4.", raw)
                self.assertNotIn("jquery-3.5.", raw)

        parsed = _parse_template(BASE_GENERIC.read_text(encoding="utf-8"))
        bs_css = [
            attrs
            for tag, attrs, _ in parsed.tags
            if tag == "link" and _first_attr(attrs, "href") == BOOTSTRAP_CSS_URL
        ]
        self.assertEqual(len(bs_css), 1)
        self.assertEqual(_first_attr(bs_css[0], "integrity"), BOOTSTRAP_CSS_SRI)
        self.assertEqual(_first_attr(bs_css[0], "crossorigin"), "anonymous")

        for url, sri in (
            (JQUERY_JS_URL, JQUERY_JS_SRI),
            (BOOTSTRAP_JS_URL, BOOTSTRAP_JS_SRI),
        ):
            with self.subTest(url=url):
                matched = [
                    attrs
                    for attrs, _, _ in parsed.scripts
                    if _first_attr(attrs, "src") == url
                ]
                self.assertEqual(len(matched), 1)
                self.assertEqual(_first_attr(matched[0], "integrity"), sri)
                self.assertEqual(_first_attr(matched[0], "crossorigin"), "anonymous")
                self.assertEqual(_first_attr(matched[0], "nonce"), _NONCE_PLACEHOLDER)

        spack_parsed = _parse_template(
            (GHPCFE_DIR / "templates" / "application" / "spack_create_form.html").read_text(
                encoding="utf-8"
            )
        )
        jqui_css = [
            attrs
            for tag, attrs, _ in spack_parsed.tags
            if tag == "link" and _first_attr(attrs, "href") == JQUERY_UI_CSS_URL
        ]
        self.assertEqual(len(jqui_css), 1)
        self.assertEqual(_first_attr(jqui_css[0], "integrity"), JQUERY_UI_CSS_SRI)
        self.assertEqual(_first_attr(jqui_css[0], "crossorigin"), "anonymous")
        jqui_js = [
            attrs
            for attrs, _, _ in spack_parsed.scripts
            if _first_attr(attrs, "src") == JQUERY_UI_JS_URL
        ]
        self.assertEqual(len(jqui_js), 1)
        self.assertEqual(_first_attr(jqui_js[0], "integrity"), JQUERY_UI_JS_SRI)
        self.assertEqual(_first_attr(jqui_js[0], "crossorigin"), "anonymous")
        self.assertEqual(_first_attr(jqui_js[0], "nonce"), _NONCE_PLACEHOLDER)

    def test_templates_have_no_legacy_bootstrap4_attrs_classes_or_select_control(self):
        for root, path in _iter_html_templates():
            rel = path.relative_to(root.parent).as_posix()
            parsed = _parse_template(path.read_text(encoding="utf-8"))
            with self.subTest(template=rel):
                for tag, attrs, _ in parsed.tags:
                    for attr_name, _ in attrs:
                        self.assertNotIn(
                            attr_name,
                            _LEGACY_BS4_ATTR_NAMES,
                            f"Legacy Bootstrap 4 attribute {attr_name!r} on <{tag}> in {rel}",
                        )
                    tokens = _class_tokens(attrs)
                    for token in tokens:
                        self.assertNotRegex(
                            token,
                            _LEGACY_BS4_CLASS_RE,
                            f"Legacy Bootstrap 4 class {token!r} on <{tag}> in {rel}",
                        )
                    if tag == "select":
                        self.assertNotIn(
                            "form-control",
                            tokens,
                            f"<select> uses form-control instead of form-select in {rel}",
                        )
                    if (
                        tag == "input"
                        and (_first_attr(attrs, "type") or "").lower() == "checkbox"
                    ):
                        self.assertNotIn(
                            "form-control",
                            tokens,
                            f"checkbox <input> uses form-control in {rel}",
                        )
                    if any(t.startswith("col-") for t in tokens):
                        style = _first_attr(attrs, "style") or ""
                        self.assertNotRegex(
                            style,
                            r"(?:^|;)\s*flex\s*:",
                            f"Bootstrap 5 grid column overrides flex in {rel}",
                        )

    def test_add_class_uses_bootstrap5_classes_for_select_and_checkbox_fields(self):
        job_create = (GHPCFE_DIR / "templates" / "job" / "create_form.html").read_text(
            encoding="utf-8"
        )
        self.assertIn('form.cleanup_choice|add_class:"form-select"', job_create)
        self.assertIn('form.benchmark|add_class:"form-select"', job_create)
        self.assertNotIn('form.cleanup_choice|add_class:"form-control"', job_create)
        self.assertNotIn('form.benchmark|add_class:"form-control"', job_create)

        cluster_update = (
            GHPCFE_DIR / "templates" / "cluster" / "update_form.html"
        ).read_text(encoding="utf-8")
        self.assertRegex(
            cluster_update,
            r'\{%\s*elif field\.name == "format" or field\.name == "repo_mode"\s*%\}'
            r'\s*\{\{\s*field\|add_class:"form-select"\s*\}\}'
            r'\s*\{%\s*elif field\.widget_type == "checkbox"\s*%\}'
            r'\s*\{\{\s*field\|add_class:"form-check-input"\s*\}\}',
        )

    def test_forms_py_uses_bootstrap5_classes_and_no_inline_handlers(self):
        src = FORMS_PY.read_text(encoding="utf-8")
        self.assertNotIn("font-weight-bold", src)
        tree = ast.parse(src, filename=str(FORMS_PY))

        def _assert_no_event_keys_in_dict(dict_node):
            if not isinstance(dict_node, ast.Dict):
                return
            for key in dict_node.keys:
                if isinstance(key, ast.Constant) and isinstance(key.value, str):
                    self.assertNotRegex(
                        key.value,
                        _INLINE_EVENT_NAME_RE,
                        f"Inline handler attr {key.value!r} at forms.py:{key.lineno}",
                    )

        styled_select_calls = 0
        bare_select_calls = 0
        seen_crispy_fields = set()

        for node in ast.walk(tree):
            if isinstance(node, ast.Call):
                name = _call_name(node)
                attrs_kw = next((kw.value for kw in node.keywords if kw.arg == "attrs"), None)
                if attrs_kw is not None:
                    _assert_no_event_keys_in_dict(attrs_kw)

                if (
                    isinstance(node.func, ast.Attribute)
                    and node.func.attr == "update"
                    and isinstance(node.func.value, ast.Attribute)
                    and node.func.value.attr == "attrs"
                ):
                    for arg in node.args:
                        _assert_no_event_keys_in_dict(arg)
                    for kw in node.keywords:
                        if kw.arg:
                            self.assertNotRegex(kw.arg, _INLINE_EVENT_NAME_RE)

                if name in {"Select", "SelectMultiple", "RegistrySelectWidget"}:
                    if attrs_kw is None:
                        bare_select_calls += 1
                    else:
                        cls_val = _dict_string_class(attrs_kw) or ""
                        self.assertNotIn("form-control", cls_val.split())
                        self.assertIn(
                            "form-select",
                            cls_val.split(),
                            f"{name} at forms.py:{node.lineno} missing form-select",
                        )
                        styled_select_calls += 1
                elif name == "CheckboxInput" and attrs_kw is not None:
                    cls_val = _dict_string_class(attrs_kw) or ""
                    self.assertNotIn(
                        "form-control",
                        cls_val.split(),
                        f"CheckboxInput at forms.py:{node.lineno} uses form-control",
                    )
                elif name == "Field" and node.args:
                    for kw in node.keywords:
                        if kw.arg:
                            self.assertNotRegex(kw.arg, _INLINE_EVENT_NAME_RE)
                    first = node.args[0]
                    if (
                        isinstance(first, ast.Constant)
                        and first.value in _CRISPY_SELECT_FIELDS
                    ):
                        seen_crispy_fields.add(first.value)
                        css_kw = next(
                            (kw.value for kw in node.keywords if kw.arg == "css_class"),
                            None,
                        )
                        self.assertIsInstance(css_kw, ast.Constant)
                        tokens = str(css_kw.value).split()
                        self.assertNotIn("form-control", tokens)
                        self.assertIn("form-select", tokens)
                elif name == "dict":
                    for kw in node.keywords:
                        if kw.arg:
                            self.assertNotRegex(kw.arg, _INLINE_EVENT_NAME_RE)
            elif isinstance(node, ast.Subscript):
                if (
                    isinstance(node.value, ast.Attribute)
                    and node.value.attr == "attrs"
                    and isinstance(node.slice, ast.Constant)
                    and isinstance(node.slice.value, str)
                ):
                    self.assertNotRegex(
                        node.slice.value,
                        _INLINE_EVENT_NAME_RE,
                        f"Inline handler subscript {node.slice.value!r} at forms.py:{node.lineno}",
                    )

        self.assertEqual(styled_select_calls, _STYLED_SELECT_CALL_COUNT)
        self.assertEqual(bare_select_calls, _BARE_SELECT_CALL_COUNT)
        self.assertEqual(seen_crispy_fields, _CRISPY_SELECT_FIELDS)

    def test_apply_bootstrap_widget_classes_helper_and_callers(self):
        src = FORMS_PY.read_text(encoding="utf-8")
        tree = ast.parse(src, filename=str(FORMS_PY))

        helper_node = next(
            (
                n
                for n in tree.body
                if isinstance(n, ast.FunctionDef)
                and n.name == "_apply_bootstrap_widget_classes"
            ),
            None,
        )
        self.assertIsNotNone(helper_node)

        class _Widget:
            def __init__(self, attrs=None):
                self.attrs = dict(attrs or {})

        class _Select(_Widget):
            pass

        class _SelectMultiple(_Select):
            pass

        class _CheckboxInput(_Widget):
            pass

        class _RadioSelect(_Widget):
            pass

        class _TextInput(_Widget):
            pass

        class _HiddenInput(_Widget):
            is_hidden = True

        ns = {
            "forms": types.SimpleNamespace(
                Select=_Select, CheckboxInput=_CheckboxInput
            )
        }
        mod_ast = ast.Module(body=[helper_node], type_ignores=[])
        exec(compile(mod_ast, str(FORMS_PY), "exec"), ns)  # noqa: S102
        helper = ns["_apply_bootstrap_widget_classes"]

        fields = {
            "sel": types.SimpleNamespace(widget=_Select()),
            "sel_custom": types.SimpleNamespace(
                widget=_Select({"class": "form-control machine_type_select"})
            ),
            "multi": types.SimpleNamespace(widget=_SelectMultiple()),
            "chk": types.SimpleNamespace(widget=_CheckboxInput()),
            "chk_custom": types.SimpleNamespace(
                widget=_CheckboxInput({"class": "form-control required"})
            ),
            "radio": types.SimpleNamespace(widget=_RadioSelect()),
            "txt": types.SimpleNamespace(widget=_TextInput()),
            "hid": types.SimpleNamespace(widget=_HiddenInput()),
        }
        helper(fields)
        self.assertEqual(fields["sel"].widget.attrs["class"], "form-select")
        self.assertEqual(
            fields["sel_custom"].widget.attrs["class"],
            "machine_type_select form-select",
        )
        self.assertEqual(fields["multi"].widget.attrs["class"], "form-select")
        self.assertEqual(fields["chk"].widget.attrs["class"], "form-check-input")
        self.assertEqual(
            fields["chk_custom"].widget.attrs["class"],
            "required form-check-input",
        )
        self.assertEqual(fields["radio"].widget.attrs["class"], "form-control")
        self.assertEqual(fields["txt"].widget.attrs["class"], "form-control")
        self.assertNotIn("class", fields["hid"].widget.attrs)

        checked_classes = set()
        for node in tree.body:
            if isinstance(node, ast.ClassDef) and node.name in _FORM_INIT_HELPER_CLASSES:
                checked_classes.add(node.name)
                init_fn = next(
                    (
                        m
                        for m in node.body
                        if isinstance(m, ast.FunctionDef) and m.name == "__init__"
                    ),
                    None,
                )
                self.assertIsNotNone(init_fn)
                calls_helper = any(
                    isinstance(sub, ast.Call)
                    and _call_name(sub) == "_apply_bootstrap_widget_classes"
                    for sub in ast.walk(init_fn)
                )
                self.assertTrue(
                    calls_helper,
                    f"{node.name}.__init__ must call _apply_bootstrap_widget_classes",
                )
        self.assertEqual(checked_classes, _FORM_INIT_HELPER_CLASSES)


class ContentSecurityPolicyTests(unittest.TestCase):
    """Verify template nonce hygiene, CSP settings, and Grafana proxy override."""

    def _assert_template_csp_clean(self, raw_html, rel="<inline>"):
        parsed = _parse_template(raw_html)
        script_count = 0
        for attrs, _, _ in parsed.scripts:
            script_type = (_first_attr(attrs, "type") or "").strip().lower()
            if script_type == "application/json":
                continue
            script_count += 1
            self.assertEqual(
                _first_attr(attrs, "nonce"),
                _NONCE_PLACEHOLDER,
                f"Missing CSP nonce on <script> in {rel}",
            )
        for tag, attrs, _ in parsed.tags:
            for attr_name, attr_val in attrs:
                self.assertNotRegex(
                    attr_name,
                    _INLINE_EVENT_NAME_RE,
                    f"Inline event attribute {attr_name!r} on <{tag}> in {rel}",
                )
                if attr_name in _URI_ATTR_NAMES:
                    self.assertFalse(
                        _is_javascript_uri(attr_val),
                        f"javascript: URI in {attr_name!r} on <{tag}> in {rel}",
                    )
        return script_count

    def test_templates_have_no_inline_events_js_uris_and_nonce_all_scripts(self):
        script_count = 0
        for root, path in _iter_html_templates():
            rel = path.relative_to(root.parent).as_posix()
            with self.subTest(template=rel):
                script_count += self._assert_template_csp_clean(
                    path.read_text(encoding="utf-8"), rel
                )
        self.assertGreaterEqual(script_count, 40)

    def test_csp_checks_reject_violations_and_unquoted_attr_tokens(self):
        for bad_html in (
            "<script>alert(1)</script>",
            '<script nonce="static-nonce">alert(1)</script>',
            '<button data-id={{ item.id }} onclick="go()">Go</button>',
            '<a id={% url "index" %} href="&#106;avascript:void(0)">Link</a>',
            '<div id="x"{{ extra }}onclick="go()"></div>',
            "{#\n<script>alert(1)</script>\n#}",
        ):
            with self.subTest(bad_html=bad_html), self.assertRaises(AssertionError):
                self._assert_template_csp_clean(bad_html)

    def test_delegated_data_attributes_and_base_generic_listeners(self):
        back_buttons = 0
        confirm_forms = 0
        for root, path in _iter_html_templates():
            rel_in_root = path.relative_to(root).as_posix()
            raw = path.read_text(encoding="utf-8")
            parsed = _parse_template(raw)
            allowed = (
                bool(_EXTENDS_BASE_RE.search(raw))
                or rel_in_root in _ALLOWED_DELEGATED_PARTIALS
            )
            for tag, attrs, _ in parsed.tags:
                attr_names = {k for k, _ in attrs}
                if "data-history-back" in attr_names:
                    self.assertTrue(
                        allowed, f"Unexpected data-history-back in {rel_in_root}"
                    )
                    self.assertEqual(tag, "button")
                    self.assertEqual(
                        (_first_attr(attrs, "type") or "").lower(),
                        "button",
                        f"<button data-history-back> missing type='button' in {rel_in_root}",
                    )
                    back_buttons += 1
                if "data-confirm" in attr_names:
                    self.assertTrue(allowed, f"Unexpected data-confirm in {rel_in_root}")
                    self.assertEqual(
                        tag,
                        "form",
                        f"data-confirm must be on <form>, found <{tag}> in {rel_in_root}",
                    )
                    confirm_val = (_first_attr(attrs, "data-confirm") or "").strip()
                    self.assertTrue(
                        confirm_val, f"Empty data-confirm in {rel_in_root}"
                    )
                    confirm_forms += 1
        self.assertEqual(back_buttons, 15)
        self.assertEqual(confirm_forms, 7)

        base_raw = BASE_GENERIC.read_text(encoding="utf-8")
        parsed_base = _parse_template(base_raw)
        inline_scripts = [
            (body, in_head)
            for attrs, body, in_head in parsed_base.scripts
            if _first_attr(attrs, "src") is None
        ]
        self.assertEqual(len(inline_scripts), 1)
        script, in_head = inline_scripts[0]
        self.assertTrue(in_head, "Delegated listener script should live in <head>")
        self.assertNotIn("$(document).ready", script)
        click_pos = script.index('addEventListener("click"')
        submit_pos = script.index('addEventListener("submit"')
        dom_pos = script.index('addEventListener("DOMContentLoaded"')
        self.assertLess(click_pos, dom_pos)
        self.assertLess(submit_pos, dom_pos)
        self.assertEqual(script.count("}, true);"), 2)
        for token in (
            'typeof target.closest === "function"',
            'closest("[data-history-back]")',
            "window.history.back()",
            'closest("form[data-confirm]")',
            "form.dataset.confirm",
            "window.confirm(",
            "event.preventDefault()",
            "if (el)",
        ):
            self.assertIn(token, script)
        self.assertRegex(
            base_raw,
            r'id="navbarDropdownMenuLink"\{% if user\.is_authenticated %\}'
            r' role="button" data-bs-toggle="dropdown"',
        )
        self.assertIn('aria-controls="navbar-list-4"', base_raw)

    def test_template_local_listener_wirings(self):
        cluster_detail = (
            GHPCFE_DIR / "templates" / "cluster" / "detail.html"
        ).read_text(encoding="utf-8")
        self.assertIn(
            'action="{% url \'backend-destroy-cluster\' object.id %}"', cluster_detail
        )
        self.assertIn(
            'data-confirm="Are you sure you want to delete this cluster?"',
            cluster_detail,
        )
        self.assertNotIn("getCookie(", cluster_detail)
        self.assertNotIn("return false;", cluster_detail)

        user_auth = (
            GHPCFE_DIR / "templates" / "cluster" / "user_auth_gcp.html"
        ).read_text(encoding="utf-8")
        self.assertRegex(
            user_auth, r'<button type="button" id="startButton"[^>]*>.*?</button>'
        )
        self.assertIn('startButton.addEventListener("click", startAuth)', user_auth)

        image_import = (
            GHPCFE_DIR / "templates" / "image" / "image-import.html"
        ).read_text(encoding="utf-8")
        self.assertIn('image_choice|json_script:"image-list-data"', image_import)
        self.assertNotIn("image_jsonstr|safe", image_import)
        self.assertIn('querySelectorAll(\'input[name="inputOption"]\')', image_import)
        self.assertIn('window.addEventListener("pageshow", syncImportField)', image_import)
        self.assertNotIn('class="mb-3" class="form-control"', image_import)

        vpc_import = (GHPCFE_DIR / "templates" / "vpc" / "import_form.html").read_text(
            encoding="utf-8"
        )
        self.assertIn("vpcSelect.addEventListener('change', vpcSelected)", vpc_import)

        job_create = (GHPCFE_DIR / "templates" / "job" / "create_form.html").read_text(
            encoding="utf-8"
        )
        self.assertIn(
            'document.getElementById("id_partition").onchange = change_partition;',
            job_create,
        )

    def test_settings_configures_django_csp_middleware_and_directives(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            mod, _ = _load_settings_in_tempdir(tmpdir)

        mw = mod.MIDDLEWARE
        self.assertIn("django.middleware.csp.ContentSecurityPolicyMiddleware", mw)
        self.assertGreater(
            mw.index("django.middleware.csp.ContentSecurityPolicyMiddleware"),
            mw.index("django.middleware.security.SecurityMiddleware"),
        )

        ctx_procs = mod.TEMPLATES[0]["OPTIONS"]["context_processors"]
        self.assertIn("django.template.context_processors.csp", ctx_procs)

        expected_csp = {
            "default-src": [mod.CSP.SELF],
            "base-uri": [mod.CSP.NONE],
            "object-src": [mod.CSP.NONE],
            "frame-src": [mod.CSP.SELF],
            "frame-ancestors": [mod.CSP.NONE],
            "script-src": [mod.CSP.SELF, mod.CSP.NONCE],
            "style-src": [
                mod.CSP.SELF,
                mod.CSP.UNSAFE_INLINE,
                BOOTSTRAP_CSS_URL,
                JQUERY_UI_CSS_URL,
                "https://fonts.googleapis.com",
            ],
            "font-src": [mod.CSP.SELF, "https://fonts.gstatic.com"],
            "img-src": [
                mod.CSP.SELF,
                "data:",
                JQUERY_UI_IMG_PREFIX,
                "https://*.googleusercontent.com",
            ],
            "connect-src": [mod.CSP.SELF],
        }
        self.assertEqual(mod.SECURE_CSP, expected_csp)

    def test_grafana_proxy_view_sets_minimal_fallback_csp_override(self):
        recorded_configs = []

        def fake_csp_override(config):
            recorded_configs.append(config)

            def decorator(view_func):
                def wrapped(*args, **kwargs):
                    resp = view_func(*args, **kwargs)
                    resp["_csp_config"] = config
                    return resp

                return wrapped

            return decorator

        def fake_method_decorator(decorator, name=""):
            def class_decorator(cls):
                setattr(cls, name, decorator(getattr(cls, name)))
                return cls

            return class_decorator

        class _FakeMixin:
            pass

        class _FakeProxyView:
            def dispatch(self, request, path):
                return {}

        class _FakeTemplateView:
            def dispatch(self, request):
                return {}

        stubs = {
            "django": _package("django"),
            "django.contrib": _package("django.contrib"),
            "django.contrib.auth": _package("django.contrib.auth"),
            "django.contrib.auth.mixins": _module(
                "django.contrib.auth.mixins", LoginRequiredMixin=_FakeMixin
            ),
            "django.utils": _package("django.utils"),
            "django.utils.csp": _module("django.utils.csp", CSP=_CSP),
            "django.utils.decorators": _module(
                "django.utils.decorators", method_decorator=fake_method_decorator
            ),
            "django.views": _package("django.views"),
            "django.views.decorators": _package("django.views.decorators"),
            "django.views.decorators.csp": _module(
                "django.views.decorators.csp", csp_override=fake_csp_override
            ),
            "django.views.generic": _module(
                "django.views.generic",
                base=_module("base", TemplateView=_FakeTemplateView),
            ),
            "revproxy": _package("revproxy"),
            "revproxy.views": _module("revproxy.views", ProxyView=_FakeProxyView),
        }
        mod_name = "ofe_grafana_view_csp_test"
        with mock.patch.dict(sys.modules, stubs):
            spec = importlib.util.spec_from_file_location(mod_name, GRAFANA_VIEW_PY)
            mod = importlib.util.module_from_spec(spec)
            sys.modules[mod_name] = mod
            spec.loader.exec_module(mod)

        expected_fallback = {
            "frame-ancestors": [_CSP.SELF],
            "object-src": [_CSP.NONE],
            "base-uri": [_CSP.SELF],
        }
        self.assertEqual(recorded_configs, [expected_fallback])
        resp = mod.GrafanaProxyView().dispatch(object(), "")
        self.assertEqual(resp["X-Frame-Options"], "SAMEORIGIN")
        self.assertEqual(resp["_csp_config"], expected_fallback)
        page_resp = mod.GrafanaView().dispatch(object())
        self.assertNotIn("_csp_config", page_resp)


if __name__ == "__main__":
    unittest.main()
