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

"""Unit tests for account emails and the Grafana user setup."""

import ast
import importlib.util
import json
import sys
import types
import unittest
from pathlib import Path
from unittest import mock

GHPCFE_DIR = Path(__file__).resolve().parents[1]


def _class_source(filename, class_name):
    tree = ast.parse((GHPCFE_DIR / filename).read_text(encoding="utf-8"))
    return next(
        ast.unparse(node)
        for node in tree.body
        if isinstance(node, ast.ClassDef) and node.name == class_name
    )


class AccountEmailTests(unittest.TestCase):
    """Static checks, because Django is not installed where these tests run."""

    def test_email_is_unique_and_read_only_on_the_account_page(self):
        user = _class_source("models.py", "User")
        self.assertIn("models.UniqueConstraint(Lower('email')", user)
        # Accounts without an email address must not conflict with each other.
        self.assertIn("condition=~models.Q(email='')", user)

        account_form = _class_source("forms.py", "UserUpdateForm")
        self.assertIn("email = forms.EmailField(disabled=True", account_form)
        # The admin site must still be able to change it.
        self.assertNotIn("UserUpdateForm", _class_source("admin.py", "UserAdmin"))


class GrafanaTests(unittest.TestCase):
    """Load the Grafana modules with Django and the Grafana client stubbed."""

    def setUp(self):
        self.api = mock.MagicMock()
        self.face = mock.MagicMock(return_value=self.api)
        self.users = mock.MagicMock()
        self.incoming = {}
        proxy_view = type(
            "ProxyView",
            (),
            {"get_proxy_request_headers": lambda _self, _req: dict(self.incoming)},
        )
        stubs = {
            "django.conf": {
                "settings": types.SimpleNamespace(
                    SECRET_KEY="django-key", GRAFANA_ADMIN_PASSWORD="grafana-pw"
                )
            },
            "django.contrib.auth.mixins": {"LoginRequiredMixin": type("L", (), {})},
            "django.core.management.base": {"BaseCommand": object},
            "django.views.generic": {"base": mock.MagicMock(TemplateView=object)},
            "revproxy.views": {"ProxyView": proxy_view},
            "grafana_api.grafana_face": {"GrafanaFace": self.face},
            "ghpcfe.models": {"User": mock.MagicMock(objects=self.users)},
        }
        modules = {}
        for name, attrs in stubs.items():
            parts = name.split(".")
            for i in range(1, len(parts)):
                parent = ".".join(parts[:i])
                modules.setdefault(parent, types.ModuleType(parent)).__path__ = []
            modules[name] = types.ModuleType(name)
            vars(modules[name]).update(attrs)
        modules["ghpcfe.views"] = types.ModuleType("ghpcfe.views")
        modules["ghpcfe.views"].__path__ = []
        patcher = mock.patch.dict(sys.modules, modules)
        patcher.start()
        self.addCleanup(patcher.stop)

        self.grafana = self._load("ghpcfe.grafana", "grafana.py")

    def _load(self, name, filename):
        spec = importlib.util.spec_from_file_location(name, GHPCFE_DIR / filename)
        module = importlib.util.module_from_spec(spec)
        sys.modules[name] = module
        spec.loader.exec_module(module)
        return module

    def test_proxy_identifies_user_by_primary_key(self):
        view = self._load("ghpcfe.views.grafana", "views/grafana.py").GrafanaProxyView()
        request = types.SimpleNamespace(
            user=types.SimpleNamespace(pk=42, email="alice@example.com"),
            get_host=lambda: "ofe.example.com",
        )
        expected = {
            "Accept": "text/html",
            "Host": "ofe.example.com",
            "X-Webauth-User": "ofe-user-42",
        }
        # django-revproxy title-cases the names of incoming headers.
        self.incoming = {
            "Accept": "text/html",
            "Authorization": "Basic abc",
            "X-Webauth-User": "other",
        }
        self.assertEqual(view.get_proxy_request_headers(request), expected)

        self.incoming = {"Accept": "text/html"}
        self.assertEqual(view.get_proxy_request_headers(request), expected)

    def test_setup_grafana_creates_admin_for_django_user(self):
        command = self._load(
            "setup_grafana", "management/commands/setup_grafana.py"
        ).Command()
        initial_api, admin_api = mock.MagicMock(), mock.MagicMock()
        admin_api.admin.create_user.return_value = {"id": 2}
        self.face.side_effect = [initial_api, admin_api]
        self.users.get.return_value = types.SimpleNamespace(pk=1)

        command.handle(email="admin@example.com")

        self.users.get.assert_called_once_with(email__iexact="admin@example.com")
        self.assertEqual(
            [call.kwargs["auth"] for call in self.face.call_args_list],
            [("admin", "admin"), ("admin", "grafana-pw")],
        )
        initial_api.admin.change_user_password.assert_called_once_with(1, "grafana-pw")
        initial_api.admin.create_user.assert_not_called()
        created_user = admin_api.admin.create_user.call_args.args[0]
        self.assertEqual(created_user["login"], "ofe-user-1")
        self.assertTrue(created_user["password"])
        self.assertNotEqual(created_user["password"], "NotUsed1234")
        admin_api.admin.change_user_permissions.assert_called_once_with(2, True)
        admin_api.organization.update_user_current_organization.assert_called_once_with(
            user_id=2,
            user={"role": "Admin"},
        )

    def test_admin_calls_use_grafana_password(self):
        creds = json.dumps(
            dict.fromkeys(("token_uri", "client_email", "project_id", "private_key"), "x")
        )
        self.api.dashboard.update_dashboard.return_value = {"status": "success"}

        self.grafana.add_gcp_datasource("source", creds)
        self.grafana.create_cluster_dashboard(
            mock.MagicMock(cloud_credential=mock.MagicMock(detail=creds))
        )

        self.assertEqual(
            [call.kwargs["auth"] for call in self.face.call_args_list],
            [("admin", "grafana-pw")] * 2,
        )


if __name__ == "__main__":
    unittest.main()
