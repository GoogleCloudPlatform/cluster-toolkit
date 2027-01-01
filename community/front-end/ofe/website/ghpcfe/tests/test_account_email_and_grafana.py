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

"""Unit tests for user email uniqueness and Grafana proxy setup."""

import ast
import errno
import importlib.util
import json
import os
import pathlib
import stat
import sys
import tempfile
import types
import unittest
from unittest import mock

GHPCFE_DIR = pathlib.Path(__file__).resolve().parents[1]
ADMIN_PATH = GHPCFE_DIR / "admin.py"
MODELS_PATH = GHPCFE_DIR / "models.py"
FORMS_PATH = GHPCFE_DIR / "forms.py"
GRAFANA_PATH = GHPCFE_DIR / "grafana.py"
VIEWS_GRAFANA_PATH = GHPCFE_DIR / "views" / "grafana.py"
SETUP_GRAFANA_PATH = GHPCFE_DIR / "management" / "commands" / "setup_grafana.py"

_MODEL_STUB_NAMES = (
    "Application", "ApplicationInstallationLocation", "AuthorisedUser",
    "Benchmark", "C2Callback", "Cluster", "ClusterPartition",
    "ComputeInstance", "ContainerApplication", "ContainerJob",
    "ContainerRegistry", "Credential", "CustomInstallationApplication",
    "Filesystem", "FilesystemExport", "FilesystemImpl",
    "GCPFilestoreFilesystem", "Image", "Job", "MountPoint", "Role",
    "SpackApplication", "StartupScript", "StateNamespace", "Task",
    "VirtualNetwork", "VirtualSubnet", "Workbench", "WorkbenchMountPoint",
    "WorkbenchPreset",
)


class _StubValidationError(Exception):
    """Minimal stand-in for django.forms.ValidationError."""


class _StubCommandError(Exception):
    """Minimal stand-in for django.core.management.base.CommandError."""


class _InMemoryUserQuerySet:
    """In-memory stand-in for Django QuerySet."""

    def __init__(self, users):
        self._users = list(users)

    def filter(self, **kwargs):
        result = list(self._users)
        for key, value in kwargs.items():
            if key == "email__iexact":
                target = value.lower()
                result = [u for u in result if (u.email or "").lower() == target]
            elif key == "email":
                result = [u for u in result if u.email == value]
            else:
                raise NotImplementedError(f"Unsupported filter: {key}")
        return _InMemoryUserQuerySet(result)

    def exclude(self, **kwargs):
        result = list(self._users)
        for key, value in kwargs.items():
            if key == "pk":
                result = [u for u in result if u.pk != value]
            else:
                raise NotImplementedError(f"Unsupported exclude: {key}")
        return _InMemoryUserQuerySet(result)

    def order_by(self, field):
        reverse = field.startswith("-")
        attr = field.lstrip("-")
        return _InMemoryUserQuerySet(
            sorted(self._users, key=lambda u: getattr(u, attr), reverse=reverse)
        )

    def first(self):
        return self._users[0] if self._users else None

    def exists(self):
        return bool(self._users)


class _DummyFormBase:
    """Base stand-in for Django ModelForm/AdminUserCreationForm/UserChangeForm."""

    class Meta:
        pass

    def __init__(self, cleaned_data=None, instance=None):
        self.cleaned_data = cleaned_data if cleaned_data is not None else {}
        self.instance = instance

    def clean(self):
        return self.cleaned_data


class _DummyField:
    def __init__(self, *args, **kwargs):
        self.args = args
        self.kwargs = kwargs


def _stub_modules(*names):
    """Create a dict of stub packages/modules wired along dotted paths."""
    stubs = {}
    for dotted in names:
        parts = dotted.split(".")
        for idx in range(len(parts)):
            mod_name = ".".join(parts[: idx + 1])
            if mod_name not in stubs:
                mod = types.ModuleType(mod_name)
                if idx < len(parts) - 1:
                    mod.__path__ = []
                stubs[mod_name] = mod
                if idx > 0:
                    setattr(stubs[".".join(parts[:idx])], parts[idx], mod)
    return stubs


def _load_module(name, path):
    """Load a Python module from path and register it in sys.modules."""
    spec = importlib.util.spec_from_file_location(name, path)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    sys.modules[name] = module
    spec.loader.exec_module(module)
    return module


def _load_forms_module(users):
    """Load ghpcfe/forms.py with lightweight stubs."""
    stubs = _stub_modules(
        "forms_test_pkg.models",
        "forms_test_pkg.cluster_manager",
        "forms_test_pkg.views.view_utils",
        "django.forms",
        "django.contrib.auth.forms",
        "django.db.models",
        "django.utils.html",
        "crispy_forms.helper",
        "crispy_forms.layout",
        "crispy_forms.bootstrap",
    )
    models_mod = stubs["forms_test_pkg.models"]
    models_mod.User = type("User", (), {"objects": _InMemoryUserQuerySet(users)})
    for attr in ("RegexValidator", "MinValueValidator", "MaxLengthValidator"):
        setattr(models_mod, attr, _DummyField)
    for model_name in _MODEL_STUB_NAMES:
        setattr(models_mod, model_name, type(model_name, (), {"objects": mock.MagicMock()}))

    django_forms = stubs["django.forms"]
    django_forms.ModelForm = _DummyFormBase
    django_forms.Form = _DummyFormBase
    django_forms.ValidationError = _StubValidationError
    django_forms.__getattr__ = lambda _name: _DummyField

    stubs["django.contrib.auth.forms"].AdminUserCreationForm = _DummyFormBase
    stubs["django.contrib.auth.forms"].UserChangeForm = _DummyFormBase
    stubs["django.db.models"].Q = mock.MagicMock()
    stubs["django.utils.html"].format_html = lambda fmt, *a, **kw: fmt.format(*a, **kw)

    stubs["crispy_forms.helper"].FormHelper = mock.MagicMock()
    for name in ("Layout", "Field", "Submit", "Div", "Hidden"):
        setattr(stubs["crispy_forms.layout"], name, mock.MagicMock())
    stubs["crispy_forms.bootstrap"].InlineCheckboxes = mock.MagicMock()

    cm_pkg = stubs["forms_test_pkg.cluster_manager"]
    cm_pkg.cloud_info = mock.MagicMock()
    cm_pkg.image = mock.MagicMock()
    cm_pkg.validate_credential = mock.MagicMock()
    stubs["forms_test_pkg.views.view_utils"].RegistryDataHelper = mock.MagicMock()

    with mock.patch.dict(sys.modules, stubs):
        return _load_module("forms_test_pkg.forms", FORMS_PATH)


def _load_grafana_modules(incoming_headers=None, base_dir=None, grafana_face_mock=None):
    """Load ghpcfe/grafana.py and ghpcfe/views/grafana.py with lightweight stubs."""
    stubs = _stub_modules(
        "grafana_test_pkg.views",
        "django.conf",
        "django.contrib.auth.mixins",
        "django.views.generic",
        "revproxy.views",
        "grafana_api.grafana_face",
    )
    stubs["django.conf"].settings = types.SimpleNamespace(
        SECRET_KEY="test-secret", BASE_DIR=base_dir
    )
    stubs["django.contrib.auth.mixins"].LoginRequiredMixin = type("LoginRequiredMixin", (), {})
    stubs["django.views.generic"].base = types.SimpleNamespace(
        TemplateView=type("TemplateView", (), {"get_context_data": lambda self, *a, **kw: {}})
    )

    class _StubProxyView:
        def get_proxy_request_headers(self, request):
            return dict(incoming_headers or {})

        def dispatch(self, request, path):
            return {}

    stubs["revproxy.views"].ProxyView = _StubProxyView
    stubs["grafana_api.grafana_face"].GrafanaFace = (
        grafana_face_mock if grafana_face_mock is not None else mock.MagicMock()
    )

    with mock.patch.dict(sys.modules, stubs):
        g_mod = _load_module("grafana_test_pkg.grafana", GRAFANA_PATH)
        v_mod = _load_module("grafana_test_pkg.views.grafana", VIEWS_GRAFANA_PATH)
    return g_mod, v_mod


def _load_setup_grafana_module(users, grafana_face_mock, base_dir=None):
    """Load setup_grafana.py with lightweight stubs."""
    stubs = _stub_modules(
        "django.conf",
        "django.core.management.base",
        "grafana_api.grafana_face",
        "ghpcfe.models",
    )
    stubs["django.conf"].settings = types.SimpleNamespace(
        SECRET_KEY="test-secret-key", BASE_DIR=base_dir
    )
    stubs["django.core.management.base"].BaseCommand = type("BaseCommand", (), {})
    stubs["django.core.management.base"].CommandError = _StubCommandError
    stubs["grafana_api.grafana_face"].GrafanaFace = grafana_face_mock
    stubs["ghpcfe.models"].User = type("User", (), {"objects": _InMemoryUserQuerySet(users)})

    with mock.patch.dict(sys.modules, stubs):
        _load_module("ghpcfe.grafana", GRAFANA_PATH)
        return _load_module("setup_grafana_test_mod", SETUP_GRAFANA_PATH)


def _find_class_assigns(path, class_name):
    """Parse path and return (class_node, {target_name: value_node}) for class_name."""
    tree = ast.parse(path.read_text(encoding="utf-8"))
    cls_node = next(
        n for n in tree.body if isinstance(n, ast.ClassDef) and n.name == class_name
    )
    assigns = {
        t.id: stmt.value
        for stmt in cls_node.body
        if isinstance(stmt, ast.Assign)
        for t in stmt.targets
        if isinstance(t, ast.Name)
    }
    return cls_node, assigns


class UserModelEmailConstraintTests(unittest.TestCase):
    """Verify User.email uniqueness and case-insensitive UniqueConstraint in models.py."""

    def test_user_model_defines_unique_email_and_ci_constraint(self):
        user_cls, assigns = _find_class_assigns(MODELS_PATH, "User")
        self.assertIn("email", assigns)
        email_call = assigns["email"]
        self.assertIsInstance(email_call, ast.Call)
        self.assertEqual(email_call.func.attr, "EmailField")
        kw_map = {kw.arg: kw.value for kw in email_call.keywords}
        if "blank" in kw_map:
            self.assertFalse(kw_map["blank"].value)

        meta_cls = next(
            (n for n in user_cls.body if isinstance(n, ast.ClassDef) and n.name == "Meta"),
            None,
        )
        self.assertIsNotNone(meta_cls, "User must define Meta with UniqueConstraint")
        meta_assigns = {
            t.id: stmt.value
            for stmt in meta_cls.body
            if isinstance(stmt, ast.Assign)
            for t in stmt.targets
            if isinstance(t, ast.Name)
        }
        self.assertIn("abstract", meta_assigns)
        self.assertFalse(meta_assigns["abstract"].value)
        constraints_src = ast.unparse(meta_assigns["constraints"]).replace("'", '"')
        self.assertIn('UniqueConstraint(Lower("email")', constraints_src)
        self.assertIn('name="ghpcfe_user_email_ci_unique"', constraints_src)
        self.assertIn('condition=~models.Q(email="")', constraints_src)

    def test_user_admin_uses_admin_change_form_and_add_fieldsets_email(self):
        _, assigns = _find_class_assigns(ADMIN_PATH, "UserAdmin")
        self.assertIn("add_form", assigns)
        self.assertEqual(ast.unparse(assigns["add_form"]), "UserCreationForm")
        self.assertIn("form", assigns)
        self.assertEqual(ast.unparse(assigns["form"]), "UserAdminChangeForm")
        self.assertIn("add_fieldsets", assigns)
        self.assertIn('"email"', ast.unparse(assigns["add_fieldsets"]).replace("'", '"'))


class UserFormUniqueEmailTests(unittest.TestCase):
    """Tests for case-insensitive email uniqueness across user forms."""

    def setUp(self):
        self.existing_users = [
            types.SimpleNamespace(pk=1, username="admin", email="Admin@Example.com"),
            types.SimpleNamespace(pk=2, username="alice", email="alice@example.com"),
        ]
        self.forms_mod = _load_forms_module(self.existing_users)

    def _all_forms(self):
        return (
            (self.forms_mod.UserCreationForm, types.SimpleNamespace(pk=None)),
            (self.forms_mod.UserAdminChangeForm, self.existing_users[1]),
            (self.forms_mod.UserUpdateForm, self.existing_users[1]),
            (self.forms_mod.UserAdminUpdateForm, self.existing_users[1]),
        )

    def test_duplicate_email_rejected_on_all_user_forms(self):
        duplicates = ("Admin@Example.com", "admin@example.com", "  ADMIN@EXAMPLE.COM  ")
        for form_cls, instance in self._all_forms():
            for email in duplicates:
                with self.subTest(form=form_cls.__name__, email=email):
                    form = form_cls(cleaned_data={"email": email}, instance=instance)
                    with self.assertRaises(_StubValidationError):
                        form.clean_email()

    def test_self_update_allowed_and_normalized(self):
        for form_cls in (
            self.forms_mod.UserAdminChangeForm,
            self.forms_mod.UserUpdateForm,
            self.forms_mod.UserAdminUpdateForm,
        ):
            with self.subTest(form=form_cls.__name__):
                form = form_cls(
                    cleaned_data={"email": "  ALICE@Example.com "},
                    instance=self.existing_users[1],
                )
                self.assertEqual(form.clean_email(), "alice@example.com")

    def test_unique_new_email_normalized_and_accepted(self):
        for form_cls, instance in self._all_forms():
            with self.subTest(form=form_cls.__name__):
                form = form_cls(
                    cleaned_data={"email": "  Bob@Example.COM  "}, instance=instance
                )
                self.assertEqual(form.clean_email(), "bob@example.com")

    def test_empty_email_rejected(self):
        for form_cls, instance in self._all_forms():
            for bad_email in ("", "   ", None):
                with self.subTest(form=form_cls.__name__, email=bad_email):
                    form = form_cls(cleaned_data={"email": bad_email}, instance=instance)
                    with self.assertRaises(_StubValidationError):
                        form.clean_email()

    def test_user_forms_expose_required_meta_fields(self):
        self.assertEqual(
            self.forms_mod.UserCreationForm.Meta.fields, ("username", "email")
        )
        self.assertIn("email", self.forms_mod.UserUpdateForm.Meta.fields)
        self.assertIn("email", self.forms_mod.UserAdminUpdateForm.Meta.fields)


class GrafanaProxyUserTests(unittest.TestCase):
    """Tests for grafana_proxy_user and GrafanaProxyView headers."""

    def test_grafana_proxy_user_formats_pk_and_rejects_missing_pk(self):
        g_mod, _ = _load_grafana_modules()
        self.assertEqual(g_mod.grafana_proxy_user(types.SimpleNamespace(pk=7)), "ofe-user-7")
        with self.assertRaises(ValueError):
            g_mod.grafana_proxy_user(types.SimpleNamespace(pk=None))

    def test_proxy_headers_use_stable_id_and_strip_incoming_webauth_headers(self):
        incoming = {
            "Accept": "text/html",
            "Authorization": "Basic dGVzdDp0ZXN0",
            "X-Webauth-User": "ofe-user-1",
            "X-WEBAUTH-EMAIL": "admin@example.com",
            "x-webauth-role": "Admin",
            "X-Custom": "keep",
        }
        _, v_mod = _load_grafana_modules(incoming_headers=incoming)
        view = v_mod.GrafanaProxyView()
        request = types.SimpleNamespace(
            user=types.SimpleNamespace(pk=42, email="alice@example.com", username="alice"),
            get_host=lambda: "ofe.example.com",
        )
        headers = view.get_proxy_request_headers(request)
        self.assertEqual(headers["X-WEBAUTH-USER"], "ofe-user-42")
        self.assertEqual(headers["Host"], "ofe.example.com")
        self.assertEqual(headers["Accept"], "text/html")
        self.assertEqual(headers["X-Custom"], "keep")
        self.assertNotIn("Authorization", headers)
        self.assertEqual(
            [k for k in headers if k.lower().startswith("x-webauth-")],
            ["X-WEBAUTH-USER"],
        )


class SetupGrafanaCommandTests(unittest.TestCase):
    """Tests for setup_grafana management command."""

    def test_setup_grafana_uses_stable_login_for_matched_user(self):
        api_instance = mock.MagicMock()
        api_instance.admin.create_user.return_value = {"id": 2}
        grafana_face_mock = mock.MagicMock(return_value=api_instance)
        users = [
            types.SimpleNamespace(pk=5, username="dup", email="admin@example.com"),
            types.SimpleNamespace(pk=1, username="admin", email="Admin@Example.com"),
        ]

        with tempfile.TemporaryDirectory() as tmpdir:
            cmd_mod = _load_setup_grafana_module(
                users, grafana_face_mock, base_dir=pathlib.Path(tmpdir)
            )
            cmd_mod.Command().handle(email="  admin@example.com ")

            pw_file = pathlib.Path(tmpdir) / ".grafana_admin_password"
            self.assertTrue(pw_file.is_file())
            self.assertEqual(stat.S_IMODE(pw_file.stat().st_mode), 0o600)
            dedicated_pw = pw_file.read_text(encoding="utf-8").strip()
            self.assertGreaterEqual(len(dedicated_pw), 32)
            self.assertNotIn(dedicated_pw, ("test-secret-key", "admin"))

            api_instance.admin.change_user_password.assert_called_once_with(1, dedicated_pw)
            self.assertEqual(
                grafana_face_mock.call_args_list[1].kwargs["auth"], ("admin", dedicated_pw)
            )
            payload = api_instance.admin.create_user.call_args.args[0]
            self.assertEqual(payload["name"], "admin")
            self.assertEqual(payload["email"], "Admin@Example.com")
            self.assertEqual(payload["login"], "ofe-user-1")
            self.assertEqual(payload["OrgId"], 1)
            self.assertGreaterEqual(len(payload["password"]), 32)
            self.assertNotEqual(payload["password"], "NotUsed1234")
            api_instance.admin.change_user_permissions.assert_called_once_with(2, True)
            api_instance.organization.update_user_current_organization.assert_called_once_with(
                user_id=2, user={"role": "Admin"}
            )

    def test_setup_grafana_fails_fast_when_email_empty_or_user_missing(self):
        users = [
            types.SimpleNamespace(pk=1, username="admin", email="admin@example.com"),
            types.SimpleNamespace(pk=2, username="service", email=""),
        ]
        cases = (
            ("", "Email address is required"),
            ("   ", "Email address is required"),
            ("missing@example.com", "No Django user found"),
        )
        for email, expected_msg in cases:
            with self.subTest(email=email), tempfile.TemporaryDirectory() as tmpdir:
                grafana_face_mock = mock.MagicMock()
                cmd_mod = _load_setup_grafana_module(
                    users, grafana_face_mock, base_dir=pathlib.Path(tmpdir)
                )
                with self.assertRaisesRegex(_StubCommandError, expected_msg):
                    cmd_mod.Command().handle(email=email)
                grafana_face_mock.assert_not_called()


class GrafanaAdminPasswordTests(unittest.TestCase):
    """Tests for dedicated Grafana admin password file."""

    def test_grafana_admin_password_created_0600_reused_and_used_by_api(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            base = pathlib.Path(tmpdir)
            api_instance = mock.MagicMock()
            api_instance.dashboard.update_dashboard.return_value = {"status": "success"}
            face_mock = mock.MagicMock(return_value=api_instance)
            g_mod, _ = _load_grafana_modules(base_dir=base, grafana_face_mock=face_mock)

            pw1 = g_mod.get_grafana_admin_password()
            self.assertEqual(pw1, g_mod.get_grafana_admin_password())
            self.assertNotEqual(pw1, "test-secret")
            pw_file = base / ".grafana_admin_password"
            self.assertEqual(stat.S_IMODE(pw_file.stat().st_mode), 0o600)

            creds_json = json.dumps({
                "token_uri": "https://oauth2.googleapis.com/token",
                "client_email": "sa@proj.iam.gserviceaccount.com",
                "project_id": "proj-1",
                "private_key": "fake-key",
            })
            g_mod.add_gcp_datasource("ds-1", creds_json)
            self.assertEqual(face_mock.call_args.kwargs["auth"], ("admin", pw1))

            face_mock.reset_mock()
            cluster = types.SimpleNamespace(
                name="c1",
                cloud_id="cid-1",
                cloud_credential=types.SimpleNamespace(
                    name="ds-1", detail=creds_json
                ),
            )
            self.assertEqual(
                g_mod.create_cluster_dashboard(cluster), {"status": "success"}
            )
            self.assertEqual(face_mock.call_args.kwargs["auth"], ("admin", pw1))
            api_instance.dashboard.update_dashboard.assert_called_once()

            link_path = base / ".symlink_pw"
            os.symlink(pw_file, link_path)
            with self.assertRaises(OSError) as link_ctx:
                g_mod.get_grafana_admin_password(link_path)
            if hasattr(os, "O_NOFOLLOW"):
                self.assertEqual(link_ctx.exception.errno, errno.ELOOP)

            dangling_link = base / ".dangling_pw"
            os.symlink(base / ".missing_target", dangling_link)
            with self.assertRaises(OSError) as dangling_ctx:
                g_mod.get_grafana_admin_password(dangling_link)
            if hasattr(os, "O_NOFOLLOW"):
                self.assertEqual(dangling_ctx.exception.errno, errno.ELOOP)
            self.assertFalse((base / ".missing_target").exists())

            dir_path = base / ".dir_pw"
            dir_path.mkdir()
            with self.assertRaisesRegex(ValueError, "not a regular file"):
                g_mod.get_grafana_admin_password(dir_path)

            empty_path = base / ".empty_pw"
            empty_path.write_text("  \n", encoding="utf-8")
            with self.assertRaisesRegex(ValueError, "Secret file is empty"):
                g_mod.get_grafana_admin_password(empty_path)

            race_path = base / ".race_pw"

            def _racy_link(_src, dst):
                pathlib.Path(dst).write_text("winner-pw\n", encoding="utf-8")
                raise FileExistsError(str(dst))

            with mock.patch.object(os, "link", side_effect=_racy_link):
                self.assertEqual(
                    g_mod.get_grafana_admin_password(race_path), "winner-pw"
                )
            self.assertEqual(list(base.glob(".race_pw.*.tmp")), [])

    def test_grafana_admin_call_rotates_legacy_secret_on_401(self):
        class _GrafanaHTTPStatusError(Exception):
            def __init__(self, status_code):
                super().__init__(f"HTTP {status_code}")
                self.status_code = status_code

        creds_json = json.dumps({
            "token_uri": "https://oauth2.googleapis.com/token",
            "client_email": "sa@proj.iam.gserviceaccount.com",
            "project_id": "proj-1",
            "private_key": "fake-key",
        })

        with tempfile.TemporaryDirectory() as tmpdir:
            base = pathlib.Path(tmpdir)
            primary_api = mock.MagicMock()
            primary_api.datasource.create_datasource.side_effect = [
                _GrafanaHTTPStatusError(401),
                None,
            ]
            legacy_api = mock.MagicMock()
            face_mock = mock.MagicMock(side_effect=[primary_api, legacy_api])
            g_mod, _ = _load_grafana_modules(base_dir=base, grafana_face_mock=face_mock)

            g_mod.add_gcp_datasource("ds-1", creds_json)
            dedicated_pw = (base / ".grafana_admin_password").read_text(
                encoding="utf-8"
            ).strip()
            self.assertEqual(
                [c.kwargs["auth"] for c in face_mock.call_args_list],
                [("admin", dedicated_pw), ("admin", "test-secret")],
            )
            legacy_api.admin.change_user_password.assert_called_once_with(
                1, dedicated_pw
            )
            self.assertEqual(primary_api.datasource.create_datasource.call_count, 2)

            # Non-401 errors propagate without attempting legacy rotation.
            err_api = mock.MagicMock()
            err_api.datasource.create_datasource.side_effect = _GrafanaHTTPStatusError(500)
            face_mock.reset_mock(side_effect=True)
            face_mock.side_effect = [err_api]
            with self.assertRaises(_GrafanaHTTPStatusError) as ctx:
                g_mod.add_gcp_datasource("ds-2", creds_json)
            self.assertEqual(ctx.exception.status_code, 500)
            self.assertEqual(face_mock.call_count, 1)

            # Failed legacy rotation re-raises the original 401 error.
            orig_401 = _GrafanaHTTPStatusError(401)
            fail_primary = mock.MagicMock()
            fail_primary.dashboard.update_dashboard.side_effect = orig_401
            fail_legacy = mock.MagicMock()
            fail_legacy.admin.change_user_password.side_effect = RuntimeError("denied")
            face_mock.reset_mock(side_effect=True)
            face_mock.side_effect = [fail_primary, fail_legacy]
            cluster = types.SimpleNamespace(
                name="c1",
                cloud_id="cid-1",
                cloud_credential=types.SimpleNamespace(
                    name="ds-1", detail=creds_json
                ),
            )
            with self.assertRaises(_GrafanaHTTPStatusError) as ctx_401:
                g_mod.create_cluster_dashboard(cluster)
            self.assertIs(ctx_401.exception, orig_401)

    def test_grafana_admin_password_skips_fchmod_when_not_owner(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            pw_file = pathlib.Path(tmpdir) / ".grafana_admin_password"
            pw_file.write_text("existing-password\n", encoding="utf-8")
            os.chmod(pw_file, 0o640)
            g_mod, _ = _load_grafana_modules(base_dir=pathlib.Path(tmpdir))

            real_fstat = os.fstat
            fake_stat = mock.MagicMock(
                st_mode=stat.S_IFREG | 0o640,
                st_uid=os.geteuid() + 1,
            )
            with (
                mock.patch.object(os, "fstat", return_value=fake_stat),
                mock.patch.object(os, "fchmod", side_effect=PermissionError("denied")) as fchmod_mock,
            ):
                self.assertEqual(g_mod.get_grafana_admin_password(), "existing-password")
                fchmod_mock.assert_not_called()

            with (
                mock.patch.object(os, "fstat", side_effect=real_fstat),
                mock.patch.object(os, "fchmod", side_effect=PermissionError("rofs")) as fchmod_mock,
            ):
                self.assertEqual(g_mod.get_grafana_admin_password(), "existing-password")
                fchmod_mock.assert_called_once()
                self.assertEqual(fchmod_mock.call_args.args[1], 0o600)

            self.assertEqual(g_mod.get_grafana_admin_password(), "existing-password")
            self.assertEqual(stat.S_IMODE(pw_file.stat().st_mode), 0o600)


if __name__ == "__main__":
    unittest.main()
