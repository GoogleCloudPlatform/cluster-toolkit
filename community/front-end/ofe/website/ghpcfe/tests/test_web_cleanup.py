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

"""Regression tests for OFE view, validator, settings, and frontend cleanup.

Standard library only (no Django installation required) so root unittest/pytest
executes these tests directly.
"""

import argparse
import asyncio
import importlib.util
import os
import re
import sys
import tempfile
import types
import unittest
from pathlib import Path
from unittest import mock

OFE_DIR = Path(__file__).resolve().parents[3]
WEBSITE_DIR = OFE_DIR / "website"
GHPCFE_DIR = WEBSITE_DIR / "ghpcfe"
VIEWS_DIR = GHPCFE_DIR / "views"
TEMPLATES_DIR = GHPCFE_DIR / "templates"
STATIC_DIR = GHPCFE_DIR / "static"


def _module(name, **attrs):
    mod = types.ModuleType(name)
    for k, v in attrs.items():
        setattr(mod, k, v)
    return mod


def _package(name, **attrs):
    pkg = _module(name, **attrs)
    pkg.__path__ = []
    return pkg


def _load_file(module_name, file_path, stubs):
    spec = importlib.util.spec_from_file_location(module_name, file_path)
    mod = importlib.util.module_from_spec(spec)
    with mock.patch.dict(sys.modules, {**stubs, module_name: mod}):
        spec.loader.exec_module(mod)
    return mod


def _sync_to_async(fn, thread_sensitive=True):
    async def _wrapper(*args, **kwargs):
        return fn(*args, **kwargs)

    return _wrapper


class _ValidationError(Exception):
    pass


class _PermissionDenied(Exception):
    pass


class _StubRegexValidator:
    def __init__(self, regex, message=""):
        self.regex = re.compile(regex)
        self.message = message

    def __call__(self, value):
        if not self.regex.search(str(value)):
            raise _ValidationError(self.message)


class _StubUser:
    def __init__(
        self,
        username="u",
        is_authenticated=True,
        is_superuser=False,
        admin_role=False,
    ):
        self.username = username
        self.is_authenticated = is_authenticated
        self.is_superuser = is_superuser
        self._admin_role = admin_role

    def has_admin_role(self):
        return self._admin_role


class SettingsAndProxyTests(unittest.TestCase):
    """Verify reverse-proxy header spelling and HTTP vs HTTPS settings."""

    def test_nginx_uses_standard_x_forwarded_for_header(self):
        conf = (WEBSITE_DIR / "nginx.conf").read_text(encoding="utf-8")
        self.assertIn("proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;", conf)
        self.assertNotIn("X-Forwarded_For", conf)

    def _load_settings(self, env_overrides):
        with tempfile.TemporaryDirectory() as tmp:
            # Nest deep enough for BASE_DIR.parents[4] in settings.py LOGGING.
            orig_base = WEBSITE_DIR
            fake_base = Path(tmp) / "a" / "b" / "c" / "d" / "website"
            fake_base.mkdir(parents=True)
            key_path = fake_base / ".secret_key"
            key_path.write_text("unit-test-secret-key", encoding="utf-8")
            key_path.chmod(0o600)

            stubs = {
                "django": _package("django"),
                "django.core": _package("django.core"),
                "django.core.management": _package("django.core.management"),
                "django.core.management.utils": _module(
                    "django.core.management.utils",
                    get_random_secret_key=lambda: "generated-key",
                ),
                "django.utils": _package("django.utils"),
                "django.utils.csp": _module(
                    "django.utils.csp",
                    CSP=types.SimpleNamespace(
                        SELF="'self'",
                        NONE="'none'",
                        NONCE="<CSP_NONCE_SENTINEL>",
                        UNSAFE_INLINE="'unsafe-inline'",
                    ),
                ),
                "requests": _module(
                    "requests",
                    get=lambda *a, **kw: types.SimpleNamespace(ok=False, text=""),
                ),
            }
            spec = importlib.util.spec_from_file_location(
                "ofe_test_settings", WEBSITE_DIR / "website" / "settings.py"
            )
            mod = importlib.util.module_from_spec(spec)
            with mock.patch.dict(os.environ, env_overrides, clear=False), mock.patch.dict(
                sys.modules, {**stubs, "ofe_test_settings": mod}
            ):
                orig_resolve = Path.resolve

                def _fake_resolve(self_path, *args, **kwargs):
                    resolved = orig_resolve(self_path, *args, **kwargs)
                    if resolved == orig_base / "website" / "settings.py":
                        return fake_base / "website" / "settings.py"
                    return resolved

                with mock.patch.object(Path, "resolve", _fake_resolve):
                    spec.loader.exec_module(mod)
            return mod

    def test_settings_http_only_and_https_modes(self):
        http_env = {"OFE_HTTPS_ENABLED": ""}
        http_mod = self._load_settings(http_env)
        self.assertEqual(
            http_mod.SECURE_PROXY_SSL_HEADER, ("HTTP_X_FORWARDED_PROTO", "https")
        )
        self.assertTrue(http_mod.SESSION_COOKIE_HTTPONLY)
        self.assertTrue(http_mod.CSRF_COOKIE_HTTPONLY)
        self.assertFalse(http_mod.HTTPS_ENABLED)
        self.assertFalse(http_mod.SESSION_COOKIE_SECURE)
        self.assertFalse(http_mod.CSRF_COOKIE_SECURE)
        self.assertFalse(http_mod.SECURE_SSL_REDIRECT)
        self.assertEqual(http_mod.SECURE_HSTS_SECONDS, 0)

        https_mod = self._load_settings({"OFE_HTTPS_ENABLED": "1"})
        self.assertTrue(https_mod.HTTPS_ENABLED)
        self.assertTrue(https_mod.SESSION_COOKIE_SECURE)
        self.assertTrue(https_mod.CSRF_COOKIE_SECURE)
        self.assertTrue(https_mod.SECURE_SSL_REDIRECT)
        self.assertEqual(https_mod.SECURE_HSTS_SECONDS, 86400)


class CustomSetupCommandTests(unittest.TestCase):
    """Verify custom_setup_command supports env var and legacy positional secret."""

    def _load_command(self):
        class _CommandError(Exception):
            pass

        class _BaseCommand:
            pass

        role_store = []
        created_apps = []

        class _FakeRole:
            ROLE_CHOICES = [(1, "Admin"), (2, "User")]
            objects = types.SimpleNamespace(
                all=lambda: role_store,
                create=lambda id: role_store.append(id),
            )

        fake_user = types.SimpleNamespace(
            roles=types.SimpleNamespace(set=mock.MagicMock()),
            quota_type="l",
            save=mock.MagicMock(),
        )
        fake_site = types.SimpleNamespace(name="", domain="", save=mock.MagicMock())

        class _FakeSocialApp:
            def __init__(self, **kwargs):
                self.__dict__.update(kwargs)
                self.sites = types.SimpleNamespace(add=mock.MagicMock())

            def save(self):
                created_apps.append(self)

        stubs = {
            "allauth": _package("allauth"),
            "allauth.socialaccount": _package("allauth.socialaccount"),
            "allauth.socialaccount.models": _module(
                "allauth.socialaccount.models", SocialApp=_FakeSocialApp
            ),
            "django": _package("django"),
            "django.contrib": _package("django.contrib"),
            "django.contrib.sites": _package("django.contrib.sites"),
            "django.contrib.sites.models": _module(
                "django.contrib.sites.models",
                Site=types.SimpleNamespace(
                    objects=types.SimpleNamespace(get=lambda pk=1: fake_site)
                ),
            ),
            "django.core": _package("django.core"),
            "django.core.management": _package("django.core.management"),
            "django.core.management.base": _module(
                "django.core.management.base",
                BaseCommand=_BaseCommand,
                CommandError=_CommandError,
            ),
            "ghpcfe": _package("ghpcfe"),
            "ghpcfe.models": _module(
                "ghpcfe.models",
                Role=_FakeRole,
                User=types.SimpleNamespace(
                    objects=types.SimpleNamespace(get=lambda pk=1: fake_user)
                ),
            ),
        }
        mod = _load_file(
            "ofe_custom_setup_cmd",
            GHPCFE_DIR / "management" / "commands" / "custom_setup_command.py",
            stubs,
        )
        return mod, _CommandError, created_apps, role_store

    def test_two_arg_env_secret_with_special_chars_and_missing_secret_error(self):
        mod, cmd_error, created_apps, _ = self._load_command()
        cmd = mod.Command()
        parser = argparse.ArgumentParser()
        cmd.add_arguments(parser)

        # 2 positional args -> secret read from GOOGLE_CLIENT_SECRET env var
        tricky_secret = "s$cr$$et; 'q' \"d\" `cmd` space"
        ns = parser.parse_args(["cid-1", "example.com"])
        self.assertIsNone(ns.secret)
        with mock.patch.dict(os.environ, {"GOOGLE_CLIENT_SECRET": tricky_secret}):
            cmd.handle(**vars(ns))
        self.assertEqual(len(created_apps), 1)
        self.assertEqual(created_apps[0].client_id, "cid-1")
        self.assertEqual(created_apps[0].secret, tricky_secret)

        # Missing both arg and env raises CommandError mentioning GOOGLE_CLIENT_SECRET
        mod2, cmd_error2, _, _ = self._load_command()
        cmd2 = mod2.Command()
        with mock.patch.dict(os.environ, {}, clear=False):
            os.environ.pop("GOOGLE_CLIENT_SECRET", None)
            with self.assertRaisesRegex(cmd_error2, "GOOGLE_CLIENT_SECRET"):
                cmd2.handle(client_id="cid-2", secret=None, sitename="example.com")
        with mock.patch.dict(os.environ, {"GOOGLE_CLIENT_SECRET": ""}, clear=False):
            with self.assertRaisesRegex(cmd_error2, "GOOGLE_CLIENT_SECRET"):
                cmd2.handle(client_id="cid-2", secret=None, sitename="example.com")

        # Legacy 3-argument form still works
        mod3, _, created3, _ = self._load_command()
        cmd3 = mod3.Command()
        parser3 = argparse.ArgumentParser()
        cmd3.add_arguments(parser3)
        ns3 = parser3.parse_args(["cid-3", "arg-secret", "example.com"])
        cmd3.handle(**vars(ns3))
        self.assertEqual(created3[0].secret, "arg-secret")


class ModelAndWriterValidatorTests(unittest.TestCase):
    """Verify field validators in models.py and writer enforcement."""

    def _extract_model_validators(self):
        src = (GHPCFE_DIR / "models.py").read_text(encoding="utf-8")
        start = src.index("def validate_grafana_dashboard_url")
        end = src.index("CLOUD_RESOURCE_MGMT_STATUS")
        ns = {
            "ValidationError": _ValidationError,
            "RegexValidator": _StubRegexValidator,
            "re": __import__("re"),
            "urlsplit": __import__("urllib.parse", fromlist=["urlsplit"]).urlsplit,
        }
        exec(compile(src[start:end], str(GHPCFE_DIR / "models.py"), "exec"), ns)
        return (
            ns["validate_grafana_dashboard_url"],
            ns["machine_type_validator"],
            ns["proxy_uri_validator"],
        )

    def test_grafana_dashboard_url_validator(self):
        validate_url, _, _ = self._extract_model_validators()
        for valid in (
            "",
            "/grafana/d/abc123/cluster",
            "http://example.com/grafana/d/1",
            "https://monitor.example.com:8443/d/1",
        ):
            with self.subTest(valid=valid):
                validate_url(valid)

        for invalid in (
            "javascript:void(0)",
            "data:text/html,hi",
            "//external.example.com/path",
            "/grafana/\\bad",
            "https://example.com/\nheader",
            "ftp://example.com/dash",
            "https:///missing-host",
        ):
            with self.subTest(invalid=invalid):
                with self.assertRaises(_ValidationError):
                    validate_url(invalid)

    def test_machine_type_and_proxy_uri_validators(self):
        _, validate_mt, validate_proxy = self._extract_model_validators()
        for valid_mt in ("n2-standard-8", "c3-highcpu-176", "a3-highgpu-8g"):
            validate_mt(valid_mt)
        for bad_mt in (
            "",
            'n2"\\;bad',
            "N2-STANDARD-4",
            "1bad",
            "a" * 41,
            "n2_std",
            "n2-standard-",
            "-n2",
        ):
            with self.subTest(bad_mt=bad_mt):
                with self.assertRaises(_ValidationError):
                    validate_mt(bad_mt)

        for valid_uri in ("abc123.notebooks.googleusercontent.com", "a.b.example.com"):
            validate_proxy(valid_uri)
        for bad_uri in (
            "https://abc.notebooks.googleusercontent.com",
            "localhost",
            "bad host.com",
            "abc.example.com/path",
            "-bad.example.com",
        ):
            with self.subTest(bad_uri=bad_uri):
                with self.assertRaises(_ValidationError):
                    validate_proxy(bad_uri)

    def test_workbenchinfo_rejects_invalid_proxy_uri_without_retrying(self):
        pkg = "ofe_wb_validator_test"
        retry_calls = []

        def _fake_retry(exc_type, **kwargs):
            retry_calls.append((exc_type, kwargs))
            return lambda fn: fn

        fake_utils = _module(
            "utils",
            load_config=lambda: {"server": {"gcs_bucket": "b"}},
            run_terraform=mock.MagicMock(),
            get_terraform_state=lambda *a, **kw: {
                "outputs": {"notebook_proxy_uri": {"value": "https://bad/path"}}
            },
        )
        stubs = {
            "django": _package("django"),
            "django.core": _package("django.core"),
            "django.core.exceptions": _module(
                "django.core.exceptions", ValidationError=_ValidationError
            ),
            "retry": _module("retry", retry=_fake_retry),
            pkg: _package(pkg),
            f"{pkg}.cluster_manager": _package(f"{pkg}.cluster_manager", utils=fake_utils),
            f"{pkg}.cluster_manager.utils": fake_utils,
        }
        mod = _load_file(
            f"{pkg}.cluster_manager.workbenchinfo",
            GHPCFE_DIR / "cluster_manager" / "workbenchinfo.py",
            stubs,
        )
        _, _, validate_proxy = self._extract_model_validators()
        wb = types.SimpleNamespace(
            name="wb-1",
            status="i",
            proxy_uri=None,
            save=mock.MagicMock(),
            _meta=types.SimpleNamespace(
                get_field=lambda name: types.SimpleNamespace(run_validators=validate_proxy)
            ),
        )
        info = object.__new__(mod.WorkbenchInfo)
        info.workbench = wb
        info.workbench_dir = Path("/tmp/wb")
        info.cloud_dir = "cloud"
        info._get_credentials_file = lambda: "/tmp/cred.json"

        with self.assertRaises(_ValidationError):
            info._get_proxy_uri()
        # Must NOT raise ValueError (which @retry(ValueError) retries 10x / 5 min).
        self.assertEqual(len(retry_calls), 1)
        self.assertIs(retry_calls[0][0], ValueError)
        self.assertFalse(issubclass(_ValidationError, ValueError))
        self.assertEqual(wb.status, "e")
        self.assertIsNone(wb.proxy_uri)
        wb.save.assert_called_once()

    def test_clusterinfo_start_cluster_validates_grafana_dashboard_url(self):
        validate_url, _, _ = self._extract_model_validators()
        pkg = "ofe_clusterinfo_url_test"
        grafana_mock = _module(
            "grafana", create_cluster_dashboard=mock.MagicMock()
        )
        stubs = {
            "django": _package("django"),
            "django.core": _package("django.core"),
            "django.core.exceptions": _module(
                "django.core.exceptions", ValidationError=_ValidationError
            ),
            "django.template": _module("django.template", engines=mock.MagicMock()),
            "django.utils": _package("django.utils"),
            "django.utils.timezone": _module("django.utils.timezone", now=lambda: None),
            "google": _package("google"),
            "google.api_core": _package("google.api_core"),
            "google.api_core.exceptions": _module(
                "google.api_core.exceptions", PermissionDenied=Exception
            ),
            "website": _package("website"),
            "website.settings": _module("website.settings", SITE_NAME="test-site"),
            pkg: _package(pkg, grafana=grafana_mock),
            f"{pkg}.grafana": grafana_mock,
            f"{pkg}.models": _module(
                f"{pkg}.models",
                ApplicationInstallationLocation=object,
                Cluster=object,
                ComputeInstance=object,
                ContainerRegistry=object,
            ),
            f"{pkg}.cluster_manager": _package(
                f"{pkg}.cluster_manager",
                c2=_module("c2"),
                cloud_info=_module("cloud_info"),
                utils=_module("utils", load_config=lambda: {"server": {"gcs_bucket": "b"}}),
            ),
            f"{pkg}.cluster_manager.c2": _module("c2"),
            f"{pkg}.cluster_manager.cloud_info": _module("cloud_info"),
            f"{pkg}.cluster_manager.utils": _module(
                "utils", load_config=lambda: {"server": {"gcs_bucket": "b"}}
            ),
        }
        mod = _load_file(
            f"{pkg}.cluster_manager.clusterinfo",
            GHPCFE_DIR / "cluster_manager" / "clusterinfo.py",
            stubs,
        )

        for raw_url, expected_url in (
            ("/grafana/d/abc/cluster", "/grafana/d/abc/cluster"),
            ("javascript:void(0)", ""),
        ):
            with self.subTest(raw_url=raw_url):
                grafana_mock.create_cluster_dashboard.return_value = {"url": raw_url}
                cluster = types.SimpleNamespace(
                    name="c1",
                    status="n",
                    cloud_state="nm",
                    grafana_dashboard_url="",
                    save=mock.MagicMock(),
                    _meta=types.SimpleNamespace(
                        get_field=lambda name: types.SimpleNamespace(
                            run_validators=validate_url
                        )
                    ),
                )
                ci = object.__new__(mod.ClusterInfo)
                ci.cluster = cluster
                ci._create_cluster_dir = mock.MagicMock()
                ci._set_credentials = mock.MagicMock()
                ci.update = mock.MagicMock()
                ci._run_ghpc = mock.MagicMock()
                ci._initialize_terraform = mock.MagicMock()
                ci._apply_terraform = mock.MagicMock()
                ci.start_cluster("{}")
                self.assertEqual(cluster.grafana_dashboard_url, expected_url)

    def test_cluster_partition_form_clean_machine_type_and_reservation_guard(self):
        _, validate_mt, _ = self._extract_model_validators()
        forms_src = (GHPCFE_DIR / "forms.py").read_text(encoding="utf-8")
        start = forms_src.index("    def clean_machine_type(self):")
        end = forms_src.index("class WorkbenchForm")
        method_src = "class _PartForm:\n" + forms_src[start:end]
        cloud_info_mock = types.SimpleNamespace(
            get_vm_reservations=mock.MagicMock(
                return_value={
                    "res-1": {
                        "instanceProperties": {
                            "machineType": "n2-standard-4",
                            "availableCount": 4,
                        },
                        "specificReservationRequired": True,
                    }
                }
            )
        )
        ns = {
            "ValidationError": _ValidationError,
            "ClusterPartition": types.SimpleNamespace(
                _meta=types.SimpleNamespace(
                    get_field=lambda name: types.SimpleNamespace(
                        run_validators=validate_mt
                    )
                )
            ),
            "cloud_info": cloud_info_mock,
            "logger": mock.MagicMock(),
            "super": lambda *a: types.SimpleNamespace(clean=lambda: form.cleaned_data),
        }
        exec(compile(method_src, str(GHPCFE_DIR / "forms.py"), "exec"), ns)
        PartForm = ns["_PartForm"]

        form = PartForm()
        form.cleaned_data = {"machine_type": "n2-standard-4"}
        self.assertEqual(form.clean_machine_type(), "n2-standard-4")

        form.cleaned_data = {"machine_type": 'bad"type'}
        with self.assertRaises(_ValidationError):
            form.clean_machine_type()

        # When clean_machine_type failed, machine_type is absent from cleaned_data;
        # clean() must not raise KeyError even if reservation_name is set.
        form.cleaned_data = {
            "enable_placement": False,
            "dynamic_node_count": 1,
            "static_node_count": 0,
            "exclusive": True,
            "reservation_name": "res-1",
            "cluster": types.SimpleNamespace(
                cloud_credential=types.SimpleNamespace(detail="{}"),
                cloud_zone="us-central1-a",
            ),
        }
        cleaned = form.clean()
        self.assertIs(cleaned, form.cleaned_data)
        cloud_info_mock.get_vm_reservations.assert_not_called()


class ContainerFormAndViewTests(unittest.TestCase):
    """Verify PullContainerForm validation, PullToArtifactRegistryView, and DeleteContainerView."""

    def _load_containers(self, sm_client=None, cb_client=None, ar_client=None):
        pkg = "ofe_containers_cleanup_test"
        fake_sm_client = sm_client or mock.MagicMock()
        fake_cb_client = cb_client or mock.MagicMock()
        fake_ar_client = ar_client or mock.MagicMock()

        class _BuildStep:
            def __init__(self, **kwargs):
                self.__dict__.update(kwargs)

        class _BuildOptions:
            class MachineType:
                E2_HIGHCPU_8 = "E2_HIGHCPU_8"

            class LoggingMode:
                CLOUD_LOGGING_ONLY = "CLOUD_LOGGING_ONLY"

            def __init__(self, **kwargs):
                self.__dict__.update(kwargs)

        class _Build:
            def __init__(self, **kwargs):
                self.__dict__.update(kwargs)

        class _Secrets:
            def __init__(self, **kwargs):
                self.__dict__.update(kwargs)

        class _SecretManagerSecret:
            def __init__(self, **kwargs):
                self.__dict__.update(kwargs)

        class _Duration:
            def __init__(self, seconds=0):
                self.seconds = seconds

        class _NormalizeHelper:
            @staticmethod
            def normalize_image(image_str):
                if not image_str:
                    return ""
                ref = image_str.split("://", 1)[-1].split("@", 1)[0]
                last_colon = ref.rfind(":")
                last_slash = ref.rfind("/")
                if last_colon > last_slash:
                    return ref[:last_colon]
                return ref

        class _FakeCreds:
            def with_scopes(self, scopes):
                return self

        class _BackendAsyncView:
            async def test_user_is_cluster_admin(self, user):
                if not (
                    getattr(user, "is_authenticated", False)
                    and (
                        getattr(user, "is_superuser", False)
                        or user.has_admin_role()
                    )
                ):
                    raise _PermissionDenied()

        class _ClusterAdminRequiredMixin:
            def handle_no_permission(self):
                raise _PermissionDenied()

        tx_ctx = mock.MagicMock()
        tx_ctx.__enter__.return_value = None
        tx_ctx.__exit__.return_value = False

        stubs = {
            "asgiref": _package("asgiref"),
            "asgiref.sync": _module("asgiref.sync", sync_to_async=_sync_to_async),
            "django": _package("django"),
            "django.db": _module(
                "django.db",
                transaction=_module("django.db.transaction", atomic=lambda: tx_ctx),
            ),
            "django.http": _module("django.http", JsonResponse=dict),
            "django.shortcuts": _module(
                "django.shortcuts",
                get_object_or_404=lambda cls, **kw: cls.objects.get(**kw),
                redirect=lambda *a, **kw: types.SimpleNamespace(args=a, kwargs=kw),
            ),
            "django.views": _module("django.views", View=type("View", (), {})),
            "django.contrib": _package(
                "django.contrib",
                messages=_module(
                    "django.contrib.messages",
                    error=mock.MagicMock(),
                    success=mock.MagicMock(),
                ),
            ),
            "django.contrib.auth": _package("django.contrib.auth"),
            "django.contrib.auth.views": _module(
                "django.contrib.auth.views",
                redirect_to_login=lambda target: types.SimpleNamespace(login_next=target),
            ),
            "django.core": _package("django.core"),
            "django.core.exceptions": _module(
                "django.core.exceptions", PermissionDenied=_PermissionDenied
            ),
            "django.urls": _module(
                "django.urls", reverse=lambda name, **kw: f"/{name}/{kw}"
            ),
            "google": _package("google"),
            "google.cloud": _package(
                "google.cloud",
                artifactregistry_v1=_module(
                    "google.cloud.artifactregistry_v1",
                    ArtifactRegistryClient=lambda credentials=None: fake_ar_client,
                ),
                secretmanager=_module(
                    "google.cloud.secretmanager",
                    SecretManagerServiceClient=lambda credentials=None: fake_sm_client,
                ),
            ),
            "google.cloud.devtools": _module(
                "google.cloud.devtools",
                cloudbuild_v1=_module(
                    "google.cloud.devtools.cloudbuild_v1",
                    CloudBuildClient=lambda credentials=None: fake_cb_client,
                    BuildStep=_BuildStep,
                    BuildOptions=_BuildOptions,
                    Build=_Build,
                    Secrets=_Secrets,
                    SecretManagerSecret=_SecretManagerSecret,
                ),
            ),
            "google.oauth2": _module(
                "google.oauth2",
                service_account=_module(
                    "google.oauth2.service_account",
                    Credentials=types.SimpleNamespace(
                        from_service_account_info=lambda info: _FakeCreds()
                    ),
                ),
            ),
            "google.api_core": _module(
                "google.api_core",
                exceptions=_module(
                    "google.api_core.exceptions",
                    NotFound=type("NotFound", (Exception,), {}),
                    PermissionDenied=type("GCPPermissionDenied", (Exception,), {}),
                ),
            ),
            "google.protobuf": _module(
                "google.protobuf",
                duration_pb2=_module("google.protobuf.duration_pb2", Duration=_Duration),
            ),
            pkg: _package(pkg),
            f"{pkg}.models": _module(
                f"{pkg}.models",
                ContainerRegistry=types.SimpleNamespace(objects=mock.MagicMock()),
            ),
            f"{pkg}.forms": _module(f"{pkg}.forms", PullContainerForm=mock.MagicMock()),
            f"{pkg}.permissions": _module(
                f"{pkg}.permissions",
                ClusterAdminRequiredMixin=_ClusterAdminRequiredMixin,
                LoginRequiredMixin=type("LoginRequiredMixin", (), {}),
                filter_registries_for_user=lambda qs, u: qs,
            ),
            f"{pkg}.views": _package(f"{pkg}.views"),
            f"{pkg}.views.view_utils": _module(
                f"{pkg}.views.view_utils",
                container_images_cache={},
                RegistryDataHelper=_NormalizeHelper,
            ),
            f"{pkg}.views.asyncview": _module(
                f"{pkg}.views.asyncview",
                BackendAsyncView=_BackendAsyncView,
            ),
        }
        return _load_file(f"{pkg}.views.containers", VIEWS_DIR / "containers.py", stubs)

    def test_host_parsing_secret_manager_and_error_record_isolation(self):
        sm_client = mock.MagicMock()
        sm_client.create_secret.return_value = types.SimpleNamespace(
            name="projects/p1/secrets/ofe-pull-123"
        )
        sm_client.add_secret_version.return_value = types.SimpleNamespace(
            name="projects/p1/secrets/ofe-pull-123/versions/1"
        )
        cb_client = mock.MagicMock()
        cb_client.create_build.return_value = types.SimpleNamespace(
            metadata=types.SimpleNamespace(build=types.SimpleNamespace(id="build-42"))
        )
        mod = self._load_containers(sm_client=sm_client, cb_client=cb_client)
        view = mod.PullToArtifactRegistryView()

        self.assertEqual(
            view._parse_source_uri("https://nvcr.io/nvidia/pytorch:24.01"),
            ("nvcr.io/nvidia/pytorch:24.01", "nvcr.io"),
        )
        self.assertEqual(
            view._parse_source_uri("/nvcr.io/nvidia/pytorch:24.01"),
            ("nvcr.io/nvidia/pytorch:24.01", "nvcr.io"),
        )
        self.assertEqual(
            view._parse_source_uri("ubuntu:22.04"),
            ("ubuntu:22.04", "docker.io"),
        )
        self.assertEqual(
            view._parse_source_uri("pytorch/pytorch:latest"),
            ("pytorch/pytorch:latest", "docker.io"),
        )
        self.assertEqual(
            view._parse_source_uri("LOCALHOST/org/App:V1"),
            ("LOCALHOST/org/App:V1", "LOCALHOST"),
        )

        # Unauthenticated pull redirects to safe GET page; non-admin raises PermissionDenied;
        # invalid form surfaces per-field validation errors.
        anon_resp = asyncio.run(
            view.post(types.SimpleNamespace(user=_StubUser(is_authenticated=False), POST={}), 7)
        )
        self.assertTrue(anon_resp.login_next.startswith("/registry-detail/"))
        with self.assertRaises(_PermissionDenied):
            asyncio.run(
                view.post(types.SimpleNamespace(user=_StubUser(is_authenticated=True), POST={}), 7)
            )
        reg = types.SimpleNamespace(
            id=7,
            pk=7,
            build_info=[{"build_id": "unknown", "status": "i", "dest_image": "old"}],
            get_registry_url=lambda: "http://us-central1-docker.pkg.dev/p1/repo1",
            get_project_id=lambda: "p1",
            cluster=types.SimpleNamespace(
                cloud_region="us-central1",
                cloud_credential=types.SimpleNamespace(
                    detail='{"client_email": "fe-sa@sa-proj.iam.gserviceaccount.com", "project_id": "sa-proj"}'
                ),
            ),
            save=mock.MagicMock(),
        )
        self.assertEqual(
            view.normalize_dest_image_sync(reg, "LOCALHOST/org/App:V1", "Rel"),
            "us-central1-docker.pkg.dev/p1/repo1/localhost-app-v1:Rel",
        )
        mod.ContainerRegistry.objects.get.return_value = reg
        # select_for_update returns a fresher row containing a concurrent build entry
        fresh_reg = types.SimpleNamespace(
            pk=7,
            build_info=[
                {"build_id": "unknown", "status": "i", "dest_image": "old"},
                {"build_id": "concurrent-1", "status": "i", "dest_image": "other"},
            ],
            save=mock.MagicMock(),
        )
        mod.ContainerRegistry.objects.select_for_update.return_value.get.return_value = (
            fresh_reg
        )
        mod.PullContainerForm.return_value = types.SimpleNamespace(
            is_valid=lambda: False,
            errors={"source_uri": ["Enter a valid container image reference."]},
        )
        mod.messages.error.reset_mock()
        asyncio.run(
            view.post(
                types.SimpleNamespace(
                    user=_StubUser(is_authenticated=True, admin_role=True), POST={}
                ),
                7,
            )
        )
        mod.messages.error.assert_called_once_with(
            mock.ANY, "Enter a valid container image reference."
        )

        view.cmd(
            1,
            "tok",
            reg,
            "https://nvcr.io/nvidia/pytorch:24.01",
            "",
            "my$user",
            "my$$pass",
        )

        # Password must go to Secret Manager, never into BuildStep.args.
        sm_client.add_secret_version.assert_called_once()
        payload = sm_client.add_secret_version.call_args.kwargs["payload"]["data"]
        self.assertEqual(payload, b"my$$pass")
        ttl = sm_client.create_secret.call_args.kwargs["secret"]["ttl"]
        self.assertEqual(ttl.seconds, 10800)

        sent_build = cb_client.create_build.call_args.kwargs["build"]
        self.assertEqual(
            sent_build.service_account,
            "projects/sa-proj/serviceAccounts/fe-sa@sa-proj.iam.gserviceaccount.com",
        )
        self.assertEqual(sent_build.options.logging, "CLOUD_LOGGING_ONLY")
        login_step = sent_build.steps[0]
        self.assertEqual(login_step.secret_env, ["REGISTRY_PASSWORD"])
        for arg in login_step.args:
            self.assertNotIn("my$$pass", arg)
        self.assertIn("my$$user", login_step.args)
        # select_for_update preserved concurrent build and appended build-42
        self.assertEqual(
            [b["build_id"] for b in fresh_reg.build_info],
            ["unknown", "concurrent-1", "build-42"],
        )
        self.assertEqual(reg.build_info[-1]["tags"], "latest")
        fresh_reg.save.assert_called_with(update_fields=["build_info"])

        # Missing client_email fails cleanly without creating secrets or builds
        sm_client.create_secret.reset_mock()
        cb_client.create_build.reset_mock()
        no_email_reg = types.SimpleNamespace(
            id=8,
            pk=8,
            build_info=[],
            get_registry_url=lambda: "https://us-central1-docker.pkg.dev/p1/repo1",
            get_project_id=lambda: "p1",
            cluster=types.SimpleNamespace(
                cloud_region="us-central1",
                cloud_credential=types.SimpleNamespace(detail="{}"),
            ),
            save=mock.MagicMock(),
        )
        mod.ContainerRegistry.objects.select_for_update.return_value.get.return_value = (
            no_email_reg
        )
        view.cmd(3, "tok", no_email_reg, "nvcr.io/nvidia/pytorch:24.01", "v1", "u", "p")
        sm_client.create_secret.assert_not_called()
        cb_client.create_build.assert_not_called()
        self.assertEqual(no_email_reg.build_info[-1]["status"], "f")

        # Failure path: cleans up secret, avoids UnboundLocalError, does not touch prior "unknown".
        mod.ContainerRegistry.objects.select_for_update.return_value.get.return_value = (
            fresh_reg
        )
        cb_client.create_build.side_effect = RuntimeError("quota exceeded")
        sm_client.delete_secret.reset_mock()
        view.cmd(
            2,
            "tok",
            reg,
            "nvcr.io/nvidia/pytorch:24.01",
            "v2",
            "myuser",
            "mypass",
        )
        sm_client.delete_secret.assert_called_once_with(
            name="projects/p1/secrets/ofe-pull-123"
        )
        self.assertEqual(fresh_reg.build_info[0]["status"], "i")
        self.assertEqual(fresh_reg.build_info[-1]["status"], "f")
        self.assertEqual(fresh_reg.build_info[-1]["build_id"], "unknown")

    def test_delete_container_uses_exact_package_match_for_build_info(self):
        ar_client = mock.MagicMock()
        mod = self._load_containers(ar_client=ar_client)
        reg = types.SimpleNamespace(
            id=3,
            repository_id="repo1",
            get_project_id=lambda: "p1",
            cluster=types.SimpleNamespace(
                cloud_region="us-central1",
                cloud_credential=types.SimpleNamespace(detail="{}"),
            ),
            build_info=[
                {
                    "build_id": "b1",
                    "dest_image": "us-central1-docker.pkg.dev/p1/repo1/app:latest",
                },
                {
                    "build_id": "b2",
                    "dest_image": "us-central1-docker.pkg.dev/p1/repo1/app-extra:latest",
                },
            ],
            save=mock.MagicMock(),
        )
        mod.ContainerRegistry.objects.get.return_value = reg
        view = mod.DeleteContainerView()
        view.kwargs = {"registry_id": 3}
        view.request = types.SimpleNamespace(user=_StubUser(is_authenticated=False))
        self.assertTrue(
            view.handle_no_permission().login_next.startswith("/registry-detail/")
        )
        view.request = types.SimpleNamespace(user=_StubUser(is_authenticated=True))
        with self.assertRaises(_PermissionDenied):
            view.handle_no_permission()

        # Cross-registry package name fails closed BEFORE loading credentials / API client
        bad_cred_reg = types.SimpleNamespace(
            id=4,
            repository_id="repo1",
            get_project_id=lambda: "p1",
            cluster=types.SimpleNamespace(
                cloud_region="us-central1",
                cloud_credential=types.SimpleNamespace(detail="not-valid-json"),
            ),
            build_info=[],
            save=mock.MagicMock(),
        )
        mod.ContainerRegistry.objects.get.return_value = bad_cred_reg
        with self.assertRaises(_PermissionDenied):
            view.post(
                types.SimpleNamespace(),
                4,
                "projects/other-proj/locations/us-central1/repositories/other/dockerImages/app@sha256:abc",
            )
        ar_client.delete_package.assert_not_called()

        mod.ContainerRegistry.objects.get.return_value = reg
        view.post(
            types.SimpleNamespace(),
            3,
            "projects/p1/locations/us-central1/repositories/repo1/dockerImages/app@sha256:abc",
        )
        self.assertEqual([b["build_id"] for b in reg.build_info], ["b2"])

        # Verify real RegistryDataHelper.normalize_image handles ports, schemes, and digests.
        vu_src = (VIEWS_DIR / "view_utils.py").read_text(encoding="utf-8")
        norm_start = vu_src.index("    @staticmethod\n    def normalize_image")
        norm_end = vu_src.index("    @staticmethod\n    def match_artifact")
        vu_ns = {}
        exec(compile("class _H:\n" + vu_src[norm_start:norm_end], str(VIEWS_DIR / "view_utils.py"), "exec"), vu_ns)
        normalize = vu_ns["_H"].normalize_image
        self.assertEqual(
            normalize("https://us-central1-docker.pkg.dev/p1/repo/app:latest"),
            "us-central1-docker.pkg.dev/p1/repo/app",
        )
        self.assertEqual(
            normalize("localhost:5000/org/app:1.0"),
            "localhost:5000/org/app",
        )
        self.assertEqual(
            normalize("localhost:5000/org/app"),
            "localhost:5000/org/app",
        )
        self.assertEqual(
            normalize("us-central1-docker.pkg.dev/p1/repo/app@sha256:abc"),
            "us-central1-docker.pkg.dev/p1/repo/app",
        )

    def test_pull_container_form_validation_rules(self):
        forms_src = (GHPCFE_DIR / "forms.py").read_text(encoding="utf-8")
        start = forms_src.index("_CONTAINER_SOURCE_URI_RE = ")
        ns = {
            "re": re,
            "ValidationError": _ValidationError,
            "forms": types.SimpleNamespace(
                Form=type("Form", (), {"clean": lambda self: self.cleaned_data}),
                CharField=lambda **kw: kw,
                TextInput=lambda **kw: kw,
                PasswordInput=lambda **kw: kw,
            ),
        }
        exec(compile(forms_src[start:], str(GHPCFE_DIR / "forms.py"), "exec"), ns)
        FormCls = ns["PullContainerForm"]

        # Valid source URIs (with scheme, leading slash, single-segment, and port)
        for raw, expected in (
            ("https://nvcr.io/nvidia/pytorch:24.01", "nvcr.io/nvidia/pytorch:24.01"),
            ("/gcr.io/proj/img:v1", "gcr.io/proj/img:v1"),
            ("ubuntu:22.04", "ubuntu:22.04"),
            ("localhost:5000/org/app:1.0", "localhost:5000/org/app:1.0"),
            ("localhost:5000/app:1.0", "localhost:5000/app:1.0"),
            ("localhost:5000/app", "localhost:5000/app"),
        ):
            f = FormCls()
            f.cleaned_data = {"source_uri": raw}
            self.assertEqual(f.clean_source_uri(), expected)

        # Rejected source URIs (digests, unsupported scheme, double-colon, whitespace, invalid characters)
        for bad in (
            "ftp://example.com/img:1",
            "gcr.io/proj/img@sha256:" + "a" * 64,
            "ubuntu:12345:latest",
            "img;tag",
            "   ",
            "///",
        ):
            f = FormCls()
            f.cleaned_data = {"source_uri": bad}
            with self.subTest(bad=bad):
                with self.assertRaises(_ValidationError):
                    f.clean_source_uri()

        # Tag defaults empty -> latest, rejects invalid tags
        f = FormCls()
        f.cleaned_data = {"container_tag": "  "}
        self.assertEqual(f.clean_container_tag(), "latest")
        f.cleaned_data = {"container_tag": "-badtag"}
        with self.assertRaises(_ValidationError):
            f.clean_container_tag()

        # Username and password must be supplied together
        for bad_pair in (
            {"repo_username": "alice", "repo_password": ""},
            {"repo_username": "", "repo_password": "secret"},
        ):
            f.cleaned_data = bad_pair
            with self.assertRaises(_ValidationError):
                f.clean()
        # Missing keys indicate prior field-level validation failure; skip pair error
        for partial_after_field_error in (
            {"repo_username": "alice"},
            {"repo_password": "secret"},
        ):
            f.cleaned_data = partial_after_field_error
            self.assertEqual(f.clean(), partial_after_field_error)
        f.cleaned_data = {"repo_username": "alice\nbad"}
        with self.assertRaises(_ValidationError):
            f.clean_repo_username()
        f.cleaned_data = {"repo_password": "bad\x00pass"}
        with self.assertRaises(_ValidationError):
            f.clean_repo_password()


class FrontendTemplateAndJsTests(unittest.TestCase):
    """Static checks for OFE HTML templates and JS helpers."""

    def test_no_raw_template_filters_or_csrf_cookie_reads(self):
        for path in sorted(TEMPLATES_DIR.rglob("*.html")):
            html = path.read_text(encoding="utf-8")
            rel = str(path.relative_to(TEMPLATES_DIR))
            with self.subTest(template=rel):
                self.assertNotIn("|safe", html)
                self.assertNotIn("autoescape off", html)
                self.assertNotRegex(html, r"getCookie\(\s*['\"]csrftoken['\"]\s*\)")
                self.assertNotIn("insertAdjacentHTML", html)
                self.assertNotIn("priceDiv.innerHTML", html)
                self.assertNotIn("async: false", html)

        for path in sorted(STATIC_DIR.rglob("*.js")):
            js = path.read_text(encoding="utf-8")
            with self.subTest(js=str(path.relative_to(STATIC_DIR))):
                self.assertNotRegex(js, r"getCookie\(\s*['\"]csrftoken['\"]\s*\)")

    def test_all_target_blank_links_set_noopener_noreferrer(self):
        blank_tag_re = re.compile(r"<a\b[^>]*target=[\"']_blank[\"'][^>]*>", re.IGNORECASE)
        for path in sorted(TEMPLATES_DIR.rglob("*.html")):
            html = path.read_text(encoding="utf-8")
            for match in blank_tag_re.finditer(html):
                tag = match.group(0)
                with self.subTest(template=str(path.relative_to(TEMPLATES_DIR)), tag=tag):
                    self.assertIn("noopener", tag)
                    self.assertIn("noreferrer", tag)

        forms_src = (GHPCFE_DIR / "forms.py").read_text(encoding="utf-8")
        self.assertIn('target="_blank"', forms_src)
        self.assertIn('rel="noopener noreferrer"', forms_src)

    def test_specific_template_and_js_fixes(self):
        wb_update = (TEMPLATES_DIR / "workbench" / "update.html").read_text(encoding="utf-8")
        self.assertIn(
            '<button type="button" class="btn btn-primary" data-history-back>Back</button>',
            wb_update,
        )

        auth_gcp = (TEMPLATES_DIR / "cluster" / "user_auth_gcp.html").read_text(encoding="utf-8")
        self.assertIn("for GCS</button>", auth_gcp)
        self.assertIn('type: "POST"', auth_gcp)
        self.assertIn("new URL(", auth_gcp)
        self.assertIn('parsedUrl.protocol !== "https:"', auth_gcp)
        self.assertIn("clearVerifyControls", auth_gcp)
        self.assertIn("Timed out waiting for verification URL", auth_gcp)

        rerun_form = (TEMPLATES_DIR / "job" / "rerun_form.html").read_text(encoding="utf-8")
        self.assertIn('<div id="id_pricing"', rerun_form)
        self.assertIn('id="id_submit_button"', rerun_form)
        self.assertIn("if (!urlInput || !rawInput || !urlBox || !rawBox)", rerun_form)

        update_form = (TEMPLATES_DIR / "cluster" / "update_form.html").read_text(encoding="utf-8")
        self.assertIn("diskAvailReqId", update_form)
        self.assertIn("updateMachineAvailability().always(updateDiskAvailability)", update_form)

        custom_install = (
            TEMPLATES_DIR / "application" / "custom_install_create_form.html"
        ).read_text(encoding="utf-8")
        self.assertNotIn("jquery-ui", custom_install)

        spack_create = (
            TEMPLATES_DIR / "application" / "spack_create_form.html"
        ).read_text(encoding="utf-8")
        self.assertIn("https://code.jquery.com/ui/1.13.2/jquery-ui.min.js", spack_create)
        self.assertIn("sha256-lSjKY0/srUM9BE3dPm+c4fBo1dky2v27Gdjm2uoZaL0=", spack_create)
        self.assertIn('document.getElementById("id_description").value =', spack_create)
        self.assertIn("encodeURIComponent(ui.item.value)", spack_create)

        for reg_tpl in ("detail.html", "_container_rows.html"):
            src = (TEMPLATES_DIR / "registry" / reg_tpl).read_text(encoding="utf-8")
            self.assertIn(
                'data-confirm="This will remove ALL versions of {{ image.name }}. Proceed?"',
                src,
            )
            self.assertNotIn("onsubmit=", src)

        cookies_js = (STATIC_DIR / "js" / "cookies.js").read_text(encoding="utf-8")
        self.assertIn("typeof name !== 'string' || !name", cookies_js)
        self.assertIn("/[;\\x00-\\x1f\\x7f]/", cookies_js)
        self.assertIn("Object.create(null)", cookies_js)
        self.assertIn("VALID_SAMESITE", cookies_js)
        self.assertIn("Number.isFinite(opts.expires)", cookies_js)

        formset_js = (
            STATIC_DIR / "js" / "third_party" / "django-dynamic-formset" / "jquery.formset.js"
        ).read_text(encoding="utf-8")
        self.assertIn("escapeRegExp", formset_js)
        self.assertIn("escapeAttr", formset_js)
        self.assertIn("function() { return replacement; }", formset_js)
        self.assertIn("var delId = del.attr('id');", formset_js)
        self.assertNotIn("$.trim(", formset_js)
        self.assertIn("$(document).find(options.formTemplate)", formset_js)
        self.assertIn(
            "$('[class*=\"' + escapeAttr(options.addContainerClass) + '\"]')",
            formset_js,
        )


class AsyncSuperuserHelperTests(unittest.TestCase):
    """Verify BackendAsyncView.test_user_is_superuser enforces superuser access."""

    def test_backend_async_superuser_check(self):
        pkg = "ofe_async_super_test"
        stubs = {
            "asgiref": _package("asgiref"),
            "asgiref.sync": _module("asgiref.sync", sync_to_async=_sync_to_async),
            "django": _package("django"),
            "django.core": _package(
                "django.core",
                exceptions=_module(
                    "django.core.exceptions", PermissionDenied=_PermissionDenied
                ),
            ),
            "django.core.exceptions": _module(
                "django.core.exceptions", PermissionDenied=_PermissionDenied
            ),
            "django.utils": _package("django.utils"),
            "django.utils.decorators": _module(
                "django.utils.decorators", classonlymethod=classmethod
            ),
            "django.views": _package(
                "django.views", generic=_module("django.views.generic", View=object)
            ),
            "rest_framework": _package(
                "rest_framework",
                viewsets=_module(
                    "rest_framework.viewsets", ReadOnlyModelViewSet=object
                ),
            ),
            "rest_framework.authentication": _module(
                "rest_framework.authentication",
                SessionAuthentication=object,
                TokenAuthentication=object,
            ),
            "rest_framework.authtoken": _package("rest_framework.authtoken"),
            "rest_framework.authtoken.models": _module(
                "rest_framework.authtoken.models", Token=object
            ),
            "rest_framework.permissions": _module(
                "rest_framework.permissions", IsAuthenticated=object
            ),
            pkg: _package(pkg),
            f"{pkg}.models": _module(f"{pkg}.models", Cluster=object, Task=object),
            f"{pkg}.permissions": _module(
                f"{pkg}.permissions", is_cluster_admin=lambda u: getattr(u, "_admin_role", False)
            ),
            f"{pkg}.serializers": _module(f"{pkg}.serializers", TaskSerializer=object),
            f"{pkg}.views": _package(f"{pkg}.views"),
        }
        mod = _load_file(f"{pkg}.views.asyncview", VIEWS_DIR / "asyncview.py", stubs)
        view = mod.BackendAsyncView()

        asyncio.run(
            view.test_user_is_superuser(_StubUser(is_authenticated=True, is_superuser=True))
        )
        for denied in (
            _StubUser(is_authenticated=False, is_superuser=True),
            _StubUser(is_authenticated=True, is_superuser=False, admin_role=True),
            _StubUser(is_authenticated=True, is_superuser=False, admin_role=False),
        ):
            with self.assertRaises(_PermissionDenied):
                asyncio.run(view.test_user_is_superuser(denied))


if __name__ == "__main__":
    unittest.main()
