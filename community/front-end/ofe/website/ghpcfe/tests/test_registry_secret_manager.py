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

"""Upstream registry passwords are kept in Secret Manager.

These tests import no Django: each module is loaded by path, with the packages
it imports replaced by stubs.
"""

import builtins
import contextlib
import importlib.util
import re
import subprocess
import types
import unittest
from pathlib import Path
from unittest import mock

import yaml

GHPCFE_DIR = Path(__file__).resolve().parents[1]
STUBBED = {
    "allauth",
    "archspec",
    "asgiref",
    "crispy_forms",
    "django",
    "google",
    "googleapiclient",
    "rest_framework",
    "website",
}
MANAGED = "ofe-reg-1234"
MANAGED_NAME = f"projects/proj/secrets/{MANAGED}"
_TEMPLATE_PATH = GHPCFE_DIR / "templates/blueprint/artifact_registry_config.yaml.j2"


class _AutoStub(type):
    """A class whose missing attributes are further stub classes."""

    def __getattr__(cls, name):
        if name.startswith("__"):
            raise AttributeError(name)
        setattr(cls, name, _AutoStub(name, (_Stub,), {}))
        return getattr(cls, name)


class _Stub:
    def __init__(self, *args, **kwargs):
        pass

    def __call__(self, func):
        return func

    def __getitem__(self, key):
        return self


class _Conflict(Exception):
    pass


class _NotFound(Exception):
    pass


class _ValidationError(Exception):
    pass


def _load(rel_path, relative_modules=None, **attrs):
    """Load a ghpcfe module; `attrs` are the imported names that matter."""
    stub = _AutoStub("stub", (_Stub,), attrs)
    module_name = f"registry_stub_{Path(rel_path).stem}"
    real_import = builtins.__import__

    def _import(name, globals=None, locals=None, fromlist=(), level=0):
        relative = level and globals["__name__"] == module_name
        if relative and relative_modules and name in relative_modules:
            return relative_modules[name]
        if relative or name.split(".")[0] in STUBBED:
            return stub
        return real_import(name, globals, locals, fromlist, level)

    spec = importlib.util.spec_from_file_location(
        module_name, GHPCFE_DIR / rel_path
    )
    module = importlib.util.module_from_spec(spec)
    with mock.patch.object(builtins, "__import__", _import):
        spec.loader.exec_module(module)
    return module


def _eval_template_cond(expr, ctx):
    expr = expr.strip()
    if " == " in expr:
        lhs, rhs = (part.strip() for part in expr.split(" == ", 1))
        val = ctx.get(lhs)
        if rhs == "True":
            return val is True
        if rhs == "False":
            return val is False
        if len(rhs) >= 2 and rhs[0] == rhs[-1] and rhs[0] in ("'", '"'):
            return val == rhs[1:-1]
        return val == ctx.get(rhs)
    return bool(ctx.get(expr))


def _render_django_template(source, ctx):
    """Minimal renderer for {% comment %}, {% if/else/endif %}, and {{ var }}."""
    source = re.sub(
        r"{%\s*comment\s*%}.*?{%\s*endcomment\s*%}", "", source, flags=re.S
    )
    tokens = re.split(r"({%.*?%}|{{.*?}})", source)
    out = []
    # Stack of [parent_active, branch_active, branch_taken]
    stack = []

    def _active():
        return all(frame[1] for frame in stack)

    for tok in tokens:
        if tok.startswith("{%") and tok.endswith("%}"):
            tag = tok[2:-2].strip()
            if tag.startswith("if "):
                parent_ok = _active()
                cond = parent_ok and _eval_template_cond(tag[3:], ctx)
                stack.append([parent_ok, cond, cond])
            elif tag == "else":
                parent_ok, _, taken = stack[-1]
                stack[-1][1] = parent_ok and not taken
                stack[-1][2] = True
            elif tag == "endif":
                stack.pop()
            else:
                raise AssertionError(f"Unsupported template tag: {tag}")
        elif tok.startswith("{{") and tok.endswith("}}"):
            if _active():
                key = tok[2:-2].strip()
                out.append(str(ctx[key]))
        else:
            if _active():
                out.append(tok)
    if stack:
        raise AssertionError("Unclosed {% if %} tag in template")
    return "".join(out)


def _registry(**attrs):
    registry = mock.Mock(
        id=5,
        status="r",
        repository_id="ar-demo",
        repo_mode="REMOTE_REPOSITORY",
        format="DOCKER",
        use_public_repository=True,
        repo_mirror_url=None,
        repo_username="user",
        use_upstream_credentials=True,
        repo_password="",
        secret_id=None,
        get_project_id=lambda: "proj",
    )
    registry.cluster.cloud_credential.detail = "{}"
    registry.configure_mock(**attrs)
    registry.saved = []
    registry.save.side_effect = lambda **_: registry.saved.append(
        (registry.repo_password, registry.secret_id)
    )
    return registry


class RegistrySecretTests(unittest.TestCase):
    """Cover each place that writes, reads or removes a registry password."""

    def setUp(self):
        self.client = mock.Mock()
        self.client.add_secret_version.return_value = types.SimpleNamespace(
            name=f"{MANAGED_NAME}/versions/1"
        )
        self.cloud_info = _load(
            "cluster_manager/cloud_info.py",
            Conflict=_Conflict,
            NotFound=_NotFound,
            service_account=mock.Mock(),
        )
        self.cloud_info.secretmanager = mock.Mock(
            SecretManagerServiceClient=mock.Mock(return_value=self.client)
        )
        self.cloud_info.gcs_remove_bucket_acl = mock.Mock()

    def _cluster_info(self, registries, use_containers=True, utils=None):
        model = mock.Mock()
        module = _load(
            "cluster_manager/clusterinfo.py",
            cloud_info=self.cloud_info,
            utils=utils or mock.Mock(),
            c2=mock.Mock(),
            timezone=mock.Mock(),
            ContainerRegistry=model,
            Cluster=mock.Mock(),
        )
        info = module.ClusterInfo.__new__(module.ClusterInfo)
        info.cluster = mock.Mock(
            id=1,
            name="demo",
            use_containers=use_containers,
            cloud_id=None,
            controller_node=None,
            num_login_nodes=0,
        )
        model.objects.filter.side_effect = (
            lambda **kw: registries if kw == {"cluster": info.cluster} else []
        )
        info.env = mock.Mock()
        relations = info.cluster.container_registry_relations
        relations.exclude.return_value = mock.MagicMock()
        relations.exclude.return_value.__iter__.return_value = registries
        if registries:
            relations.filter.return_value.first.return_value = registries[0]
        return info, model

    def test_store_password(self):
        cases = (
            ("new registry", None, None, True),
            ("secret made by Terraform", "ar-demo-secret", None, True),
            ("replaced password", MANAGED, _Conflict(), False),
            ("secret removed outside OFE", MANAGED, None, True),
        )
        for label, secret_id, create_error, want_created in cases:
            with self.subTest(label):
                self.client.reset_mock()
                self.client.create_secret.side_effect = create_error
                self.client.add_secret_version.return_value = (
                    types.SimpleNamespace(name=f"{MANAGED_NAME}/versions/2")
                )
                registry = _registry(repo_password="pw", secret_id=secret_id)
                created, version_name = self.cloud_info.store_registry_password(
                    registry
                )

                self.assertEqual(created, want_created)
                self.assertEqual(version_name, f"{MANAGED_NAME}/versions/2")
                self.assertEqual(registry.repo_password, "")
                self.assertTrue(registry.secret_id.startswith("ofe-reg-"))
                if secret_id == MANAGED:
                    self.assertEqual(registry.secret_id, MANAGED)
                self.client.create_secret.assert_called_once_with(
                    parent="projects/proj",
                    secret_id=registry.secret_id,
                    secret={"replication": {"automatic": {}}},
                )
                self.client.add_secret_version.assert_called_once_with(
                    parent=f"projects/proj/secrets/{registry.secret_id}",
                    payload={"data": b"pw"},
                )

    def test_store_password_rolls_back_empty_secret_on_version_error(self):
        self.client.add_secret_version.side_effect = RuntimeError("quota")
        new_reg = _registry(repo_password="pw", secret_id=None)
        with self.assertRaisesRegex(RuntimeError, "quota"):
            self.cloud_info.store_registry_password(new_reg)
        self.assertIsNone(new_reg.secret_id)
        self.client.delete_secret.assert_called_once()
        deleted_name = self.client.delete_secret.call_args.kwargs["name"]
        self.assertTrue(deleted_name.startswith("projects/proj/secrets/ofe-reg-"))

        self.client.reset_mock()
        self.client.create_secret.side_effect = RuntimeError("denied")
        failed_create = _registry(repo_password="pw", secret_id=None)
        with self.assertRaisesRegex(RuntimeError, "denied"):
            self.cloud_info.store_registry_password(failed_create)
        self.assertIsNone(failed_create.secret_id)
        self.client.add_secret_version.assert_not_called()
        self.client.delete_secret.assert_not_called()

        self.client.reset_mock()
        self.client.create_secret.side_effect = _Conflict()
        self.client.add_secret_version.side_effect = RuntimeError("quota")
        existing = _registry(repo_password="pw", secret_id=MANAGED)
        with self.assertRaisesRegex(RuntimeError, "quota"):
            self.cloud_info.store_registry_password(existing)
        self.assertEqual(existing.secret_id, MANAGED)
        self.client.delete_secret.assert_not_called()

    def test_delete_registry_secret_returns_bool(self):
        unmanaged = _registry(secret_id="ar-demo-secret")
        self.assertTrue(self.cloud_info.delete_registry_secret(unmanaged))
        self.client.delete_secret.assert_not_called()

        managed = _registry(secret_id=MANAGED)
        self.assertTrue(self.cloud_info.delete_registry_secret(managed))
        self.client.delete_secret.assert_called_once_with(name=MANAGED_NAME)

        self.client.delete_secret.side_effect = _NotFound()
        self.assertTrue(self.cloud_info.delete_registry_secret(managed))

        self.client.delete_secret.side_effect = RuntimeError("unavailable")
        self.assertFalse(self.cloud_info.delete_registry_secret(managed))

    def test_form_clean_allows_blank_password_only_with_managed_secret(self):
        class _BaseModelForm:
            def __init__(self, instance, cleaned_data):
                self.instance = instance
                self._cleaned = dict(cleaned_data)
                self.errors = []
                self.fields = {
                    "repo_password": types.SimpleNamespace(
                        widget=types.SimpleNamespace(attrs={})
                    )
                }

            def clean(self):
                return dict(self._cleaned)

            def add_error(self, field, msg):
                self.errors.append((field, msg))

        forms_stub = _AutoStub("forms", (_Stub,), {"ModelForm": _BaseModelForm})
        forms_mod = _load(
            "forms.py",
            relative_modules={
                "models": _load("models.py", ValidationError=_ValidationError)
            },
            forms=forms_stub,
            cloud_info=self.cloud_info,
            ValidationError=_ValidationError,
        )
        base_cleaned = {
            "repo_mode": "REMOTE_REPOSITORY",
            "use_public_repository": True,
            "use_upstream_credentials": True,
            "repo_username": "user",
            "repo_password": "",
        }

        managed_form = forms_mod.ContainerRegistryForm(
            _registry(secret_id=MANAGED), base_cleaned
        )
        self.assertEqual(managed_form.clean()["repo_username"], "user")
        self.assertEqual(managed_form.errors, [])
        self.assertEqual(
            managed_form.fields["repo_password"].widget.attrs.get("placeholder"),
            "Leave blank to keep stored password",
        )

        # Remote repository without upstream credentials clears any submitted
        # password instead of preserving it for Secret Manager storage.
        unauth_form = forms_mod.ContainerRegistryForm(
            _registry(secret_id=None),
            {
                **base_cleaned,
                "use_upstream_credentials": False,
                "repo_password": "autofilled",
            },
        )
        self.assertIsNone(unauth_form.clean()["repo_password"])
        self.assertNotIn(
            "placeholder", unauth_form.fields["repo_password"].widget.attrs
        )

        for label, inst in (
            ("no secret", _registry(secret_id=None)),
            (
                "unmigrated db password",
                _registry(secret_id="ar-demo-secret", repo_password="old"),
            ),
        ):
            with self.subTest(label):
                form = forms_mod.ContainerRegistryForm(inst, base_cleaned)
                self.assertNotIn(
                    "placeholder", form.fields["repo_password"].widget.attrs
                )
                with self.assertRaises(_ValidationError):
                    form.clean()
                self.assertEqual(form.errors[0][0], "repo_password")

    def test_form_save_never_writes_password_and_rolls_back(self):
        view = _load(
            "views/clusters.py",
            cloud_info=self.cloud_info,
            ValidationError=_ValidationError,
        ).ClusterUpdateView
        changed = _registry(repo_password="pw")
        no_credentials = _registry(
            use_upstream_credentials=False, repo_password="stale"
        )
        removed = _registry()
        formset = mock.Mock(deleted_objects=[removed])
        formset.save.return_value = [changed, no_credentials]

        view._save_registries(formset)

        formset.save.assert_called_once_with(commit=False)
        removed.delete.assert_called_once_with()
        self.assertEqual(changed.saved, [("", changed.secret_id)])
        self.assertEqual(no_credentials.saved, [("", None)])
        self.client.add_secret_version.assert_called_once()

        # Partial multi-registry failure rolls back earlier secrets/versions
        # and includes API/IAM remediation guidance.
        self.client.reset_mock()
        reg_new = _registry(repo_password="pw1", secret_id=None)
        reg_existing = _registry(repo_password="pw2", secret_id=MANAGED)
        reg_failed = _registry(repo_password="pw3", secret_id=None)
        self.client.create_secret.side_effect = [None, _Conflict(), None]
        self.client.add_secret_version.side_effect = [
            types.SimpleNamespace(name="projects/proj/secrets/new/versions/1"),
            types.SimpleNamespace(name=f"{MANAGED_NAME}/versions/2"),
            RuntimeError("API disabled"),
        ]
        formset = mock.Mock(deleted_objects=[])
        formset.save.return_value = [reg_new, reg_existing, reg_failed]
        with self.assertRaises(_ValidationError) as ctx:
            view._save_registries(formset)
        self.assertIn("API disabled", str(ctx.exception))
        self.assertIn("secretmanager.googleapis.com", str(ctx.exception))
        self.assertIn("roles/secretmanager.admin", str(ctx.exception))
        reg_failed.save.assert_not_called()
        self.client.destroy_secret_version.assert_called_once_with(
            name=f"{MANAGED_NAME}/versions/2"
        )
        deleted_names = [
            call.kwargs["name"]
            for call in self.client.delete_secret.call_args_list
        ]
        self.assertIn(
            f"projects/proj/secrets/{reg_new.secret_id}", deleted_names
        )

        # DB save failure after storing a secret rolls back the stored secret
        # and lets the DB exception propagate.
        self.client.reset_mock()
        self.client.create_secret.side_effect = None
        self.client.add_secret_version.side_effect = None
        self.client.add_secret_version.return_value = types.SimpleNamespace(
            name="projects/proj/secrets/new/versions/1"
        )
        save_fails = _registry(repo_password="pw-db", secret_id=None)
        save_fails.save.side_effect = RuntimeError("db error")
        formset = mock.Mock(deleted_objects=[])
        formset.save.return_value = [save_fails]
        with self.assertRaisesRegex(RuntimeError, "db error"):
            view._save_registries(formset)
        self.client.delete_secret.assert_called_once_with(
            name=f"projects/proj/secrets/{save_fails.secret_id}"
        )

    def test_get_container_registry_formset_excludes_deleted(self):
        for exists, expected_extra in ((True, 0), (False, 1)):
            with self.subTest(exists=exists):
                model = mock.Mock()
                active_qs = mock.Mock()
                active_qs.exists.return_value = exists
                model.objects.filter.return_value.exclude.return_value = (
                    active_qs
                )
                formset_cls = mock.Mock(return_value="formset-instance")
                inlineformset_factory = mock.Mock(return_value=formset_cls)
                mod = _load(
                    "views/clusters.py",
                    ContainerRegistry=model,
                    inlineformset_factory=inlineformset_factory,
                )
                view = mod.ClusterUpdateView.__new__(mod.ClusterUpdateView)
                view.object = mock.Mock()
                view.request = mock.Mock(POST={})

                result = view.get_container_registry_formset()

                self.assertEqual(result, "formset-instance")
                model.assert_not_called()
                model.objects.filter.assert_called_once_with(
                    cluster=view.object
                )
                model.objects.filter.return_value.exclude.assert_called_once_with(
                    status="d"
                )
                self.assertEqual(
                    inlineformset_factory.call_args.kwargs["extra"],
                    expected_extra,
                )
                formset_cls.assert_called_once_with(
                    instance=view.object, queryset=active_qs
                )

    def test_cluster_delete_view_removes_secrets(self):
        order = []

        class _DeleteView:
            def form_valid(self, form):
                order.append("db_delete")
                return "redirect"

        managed = _registry(secret_id=MANAGED)
        unmanaged = _registry(secret_id="ar-demo-secret")
        model = mock.Mock()
        model.objects.select_related.return_value.filter.return_value = [
            managed,
            unmanaged,
        ]
        self.client.delete_secret.side_effect = (
            lambda **kw: order.append(("delete_secret", kw["name"]))
        )
        mod = _load(
            "views/clusters.py",
            DeleteView=_DeleteView,
            ContainerRegistry=model,
            cloud_info=self.cloud_info,
        )
        view = mod.ClusterDeleteView.__new__(mod.ClusterDeleteView)
        view.object = mock.Mock()

        response = view.form_valid(mock.Mock())

        self.assertEqual(response, "redirect")
        model.objects.select_related.assert_called_once_with(
            "cluster", "cluster__cloud_credential"
        )
        model.objects.select_related.return_value.filter.assert_called_once_with(
            cluster=view.object
        )
        self.assertEqual(order, ["db_delete", ("delete_secret", MANAGED_NAME)])

    def test_model_delete_clears_repo_password(self):
        mod = _load("models.py")
        row = _registry(status="r", repo_password="pw")

        mod.ContainerRegistry.delete(row)

        self.assertEqual(row.status, "d")
        self.assertEqual(row.repo_password, "")
        row.save.assert_called_once_with(
            update_fields=["status", "repo_password"]
        )

    def test_form_valid_validates_partitions_before_storing_secrets(self):
        tx = mock.Mock()
        tx.atomic.side_effect = lambda: contextlib.nullcontext()
        self.cloud_info.get_machine_types = mock.Mock(
            return_value={"n2-standard-4": {"vCPU": 4, "memory": 16384}}
        )
        self.cloud_info.get_disk_types = mock.Mock(
            return_value=[
                {"name": "pd-standard", "minSizeGB": 10, "maxSizeGB": 1000}
            ]
        )
        self.cloud_info.get_subnet_egress_info = mock.Mock(return_value=None)
        mod = _load(
            "views/clusters.py",
            cloud_info=self.cloud_info,
            transaction=tx,
            ValidationError=_ValidationError,
            MountPoint=mock.Mock(
                objects=mock.Mock(filter=mock.Mock(return_value=[]))
            ),
            ClusterPartition=mock.Mock(
                objects=mock.Mock(filter=mock.Mock(return_value=[]))
            ),
        )
        view = mod.ClusterUpdateView.__new__(mod.ClusterUpdateView)
        view.object = mock.Mock(
            status="r",
            name="demo",
            cloud_zone="us-central1-a",
            controller_disk_type="pd-standard",
            controller_disk_size=100,
            login_node_disk_type="pd-standard",
            login_node_disk_size=100,
            controller_instance_type="n2-standard-4",
            login_node_instance_type="n2-standard-4",
            spackdir="/opt/spack",
        )
        view.object.subnet.cloud_region = "us-central1"
        view.object.cloud_credential.detail = "{}"
        bad_part = mock.Mock(machine_type="missing-type")
        partitions = mock.Mock(forms=[])
        partitions.is_valid.return_value = True
        partitions.save.return_value = [bad_part]
        mountpoints = mock.Mock(
            forms=[
                mock.Mock(cleaned_data={"mount_path": "/opt", "DELETE": False})
            ]
        )
        mountpoints.is_valid.return_value = True
        reg_formset = mock.Mock(forms=[], deleted_objects=[])
        reg_formset.is_valid.return_value = True
        reg_formset.save.return_value = [_registry(repo_password="pw")]
        view.get_context_data = mock.Mock(
            return_value={
                "mountpoints_formset": mountpoints,
                "cluster_partitions_formset": partitions,
                "container_registry_formset": reg_formset,
            }
        )
        view.form_invalid = mock.Mock(return_value="invalid")
        form = mock.Mock()
        form.instance.use_containers = True
        form.save.return_value = view.object

        result = view.form_valid(form)

        self.assertEqual(result, "invalid")
        form.add_error.assert_called_once()
        self.assertIsNone(form.add_error.call_args.args[0])
        self.assertIn(
            "invalid machine type: missing-type",
            str(form.add_error.call_args.args[1]),
        )
        self.client.create_secret.assert_not_called()
        self.client.add_secret_version.assert_not_called()

    def test_blueprint_references_secret(self):
        older_row = _registry(repo_password="pw", secret_id="ar-demo-secret")
        managed = _registry(secret_id=MANAGED)
        no_credentials = _registry(
            use_upstream_credentials=False,
            repo_password="stale",
            secret_id="ar-demo-secret",
        )
        info, _ = self._cluster_info([older_row, managed, no_credentials])
        template_src = _TEMPLATE_PATH.read_text(encoding="utf-8")
        render = info.env.get_template.return_value.render
        render.side_effect = lambda ctx: _render_django_template(
            template_src, ctx
        )

        rendered, has_registries = info._prepare_ghpc_artifact_registry()

        self.assertTrue(has_registries)
        info.env.get_template.assert_called_once_with(
            "blueprint/artifact_registry_config.yaml.j2"
        )
        contexts = [call.args[0] for call in render.call_args_list]
        self.assertNotIn("pw", str(contexts))
        self.assertNotIn("stale", str(contexts))
        self.assertEqual(
            [c["repo_password_secret_version"] for c in contexts],
            [
                f"projects/proj/secrets/{older_row.secret_id}/versions/latest",
                f"{MANAGED_NAME}/versions/latest",
                None,
            ],
        )
        self.assertEqual(older_row.saved, [("", older_row.secret_id)])
        self.assertEqual(no_credentials.saved, [("", "ar-demo-secret")])
        self.assertEqual(self.client.create_secret.call_count, 1)
        self.assertEqual(
            set(older_row.save.call_args.kwargs["update_fields"]),
            {"status", "secret_id", "repo_password"},
        )
        self.assertNotIn("repo_password:", template_src)

        parsed = yaml.safe_load(rendered)
        self.assertEqual(len(parsed), 3)
        for idx, expected_version in enumerate(
            (
                f"projects/proj/secrets/{older_row.secret_id}/versions/latest",
                f"{MANAGED_NAME}/versions/latest",
            )
        ):
            settings = parsed[idx]["settings"]
            self.assertEqual(
                settings["repo_password_secret_version"], expected_version
            )
            self.assertIs(settings["grant_secret_accessor_iam"], True)
            self.assertNotIn("repo_password", settings)
        unauth_settings = parsed[2]["settings"]
        self.assertNotIn("repo_password_secret_version", unauth_settings)
        self.assertNotIn("grant_secret_accessor_iam", unauth_settings)
        self.assertNotIn("repo_password", unauth_settings)

    def test_blueprint_fails_without_managed_secret(self):
        missing = _registry(
            repo_mode="REMOTE_REPOSITORY",
            use_upstream_credentials=True,
            repo_password="",
            secret_id="ar-demo-secret",
        )
        info, _ = self._cluster_info([missing])
        with self.assertRaisesRegex(ValueError, "managed Secret Manager secret"):
            info._prepare_ghpc_artifact_registry()

    def test_terraform_state_keeps_managed_secret_id(self):
        state = [
            {
                "module": "module.registry_5",
                "instances": [{"attributes": {"repository_id": "ar-demo"}}],
            }
        ]
        cases = (
            ("managed secret", True, MANAGED, MANAGED, "r"),
            ("unauthenticated", False, None, None, "r"),
            ("auth missing secret", True, None, None, "i"),
        )
        for label, use_auth, before, after, expected_status in cases:
            with self.subTest(label):
                registry = _registry(
                    status="i",
                    repository_id=None,
                    use_upstream_credentials=use_auth,
                    secret_id=before,
                )
                info, _ = self._cluster_info([registry])
                info._get_tf_state_resource = mock.Mock(return_value=state)
                info.extract_and_update_registry_info({})
                self.assertEqual(registry.secret_id, after)
                self.assertEqual(registry.repository_id, "ar-demo")
                self.assertEqual(registry.status, expected_status)
                self.assertTrue(registry.save.called)

        # Soft-deleted rows are skipped so an in-flight apply cannot revive them.
        deleted = _registry(status="d", repository_id=None, secret_id=MANAGED)
        info, _ = self._cluster_info([deleted])
        info._get_tf_state_resource = mock.Mock(return_value=state)
        info.extract_and_update_registry_info({})
        self.assertEqual(deleted.status, "d")
        self.assertIsNone(deleted.repository_id)
        deleted.save.assert_not_called()

    def test_apply_terraform_cleans_detached_secrets(self):
        def _prep(info):
            info.get_terraform_dir = mock.Mock(return_value="/tmp/tf")
            info._get_credentials_file = mock.Mock(
                return_value="/tmp/creds.json"
            )
            info.extract_and_update_registry_info = mock.Mock()
            info._get_service_accounts = mock.Mock(return_value=[])
            info._apply_service_account_permissions = mock.Mock()
            info._create_model_instances_from_tf_state = mock.Mock(
                return_value=[]
            )
            info._configure_spack_install_loc = mock.Mock()

        active = _registry(id=1, secret_id="ofe-reg-active")
        deleted = _registry(id=2, status="d", secret_id="ofe-reg-deleted")
        standard = _registry(
            id=3,
            repo_mode="STANDARD_REPOSITORY",
            use_upstream_credentials=False,
            secret_id="ofe-reg-std",
        )
        no_auth = _registry(
            id=4,
            use_upstream_credentials=False,
            secret_id="ofe-reg-noauth",
        )
        info, _ = self._cluster_info([active, deleted, standard, no_auth])
        _prep(info)

        info._apply_terraform()

        deleted_names = {
            call.kwargs["name"]
            for call in self.client.delete_secret.call_args_list
        }
        self.assertEqual(
            deleted_names,
            {
                "projects/proj/secrets/ofe-reg-deleted",
                "projects/proj/secrets/ofe-reg-std",
                "projects/proj/secrets/ofe-reg-noauth",
            },
        )
        self.assertEqual(active.secret_id, "ofe-reg-active")
        for row in (deleted, standard, no_auth):
            self.assertEqual(row.secret_id, "")
            row.save.assert_called_once_with(update_fields=["secret_id"])

        with self.subTest("use_containers=False cleans active registry"):
            self.client.reset_mock()
            row = _registry(id=5, secret_id="ofe-reg-active")
            info, _ = self._cluster_info([row], use_containers=False)
            _prep(info)
            info._apply_terraform()
            self.client.delete_secret.assert_called_once_with(
                name="projects/proj/secrets/ofe-reg-active"
            )
            self.assertEqual(row.secret_id, "")
            row.save.assert_called_once_with(update_fields=["secret_id"])

        with self.subTest("apply failure leaves detached secret intact"):
            self.client.reset_mock()
            row = _registry(id=6, status="d", secret_id="ofe-reg-deleted")
            utils = mock.Mock()
            utils.run_terraform.side_effect = subprocess.CalledProcessError(
                1, ["terraform", "apply"]
            )
            info, _ = self._cluster_info([row], utils=utils)
            _prep(info)
            with self.assertRaises(subprocess.CalledProcessError):
                info._apply_terraform()
            self.client.delete_secret.assert_not_called()
            self.assertEqual(row.secret_id, "ofe-reg-deleted")
            row.save.assert_not_called()

        with self.subTest("delete failure preserves secret_id"):
            self.client.reset_mock()
            self.client.delete_secret.side_effect = RuntimeError("unavailable")
            row = _registry(id=7, status="d", secret_id="ofe-reg-deleted")
            info, _ = self._cluster_info([row])
            _prep(info)
            info._apply_terraform()
            self.assertEqual(row.secret_id, "ofe-reg-deleted")
            row.save.assert_not_called()

    def test_destroy_removes_secret(self):
        cases = (
            (None, ""),
            (_NotFound(), ""),
            (RuntimeError("unavailable"), MANAGED),
        )
        for error, expected_managed_secret_id in cases:
            with self.subTest(error=error):
                self.client.reset_mock()
                self.client.delete_secret.side_effect = error
                managed = _registry(secret_id=MANAGED)
                older_row = _registry(
                    repo_password="pw", secret_id="ar-demo-secret"
                )
                info, model = self._cluster_info([managed, older_row])
                cluster = info.cluster
                info.get_terraform_dir = mock.Mock()
                info._get_credentials_file = mock.Mock()
                info._sweep_orphaned_compute_nodes = mock.Mock()
                info.config = mock.MagicMock()
                info.cluster.login_nodes.all.return_value = mock.MagicMock()
                info._destroy_terraform()
                model.objects.filter.assert_called_once_with(cluster=cluster)
                self.client.delete_secret.assert_called_once_with(
                    name=MANAGED_NAME
                )
                self.assertEqual((managed.status, older_row.status), ("d", "d"))
                self.assertEqual(managed.secret_id, expected_managed_secret_id)
                self.assertEqual(older_row.secret_id, "")
                self.assertEqual(older_row.repo_password, "")
                for row in (managed, older_row):
                    self.assertEqual(
                        row.save.call_args.kwargs["update_fields"],
                        ["status", "secret_id", "repo_password"],
                    )


if __name__ == "__main__":
    unittest.main()
