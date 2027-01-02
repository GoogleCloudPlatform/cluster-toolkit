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
import importlib.util
import unittest
from pathlib import Path
from unittest import mock

GHPCFE_DIR = Path(__file__).resolve().parents[1]
STUBBED = {
    "archspec",
    "asgiref",
    "django",
    "google",
    "googleapiclient",
    "rest_framework",
    "website",
}
MANAGED = "ofe-reg-1234"
MANAGED_NAME = f"projects/proj/secrets/{MANAGED}"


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


class _ValidationError(Exception):
    pass


def _load(rel_path, **attrs):
    """Load a ghpcfe module; `attrs` are the imported names that matter."""
    stub = _AutoStub("stub", (_Stub,), attrs)
    module_name = f"registry_stub_{Path(rel_path).stem}"
    real_import = builtins.__import__

    def _import(name, globals=None, locals=None, fromlist=(), level=0):
        relative = level and globals["__name__"] == module_name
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


def _registry(**attrs):
    registry = mock.Mock(
        id=5,
        status="r",
        repository_id="ar-demo",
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
        self.cloud_info = _load(
            "cluster_manager/cloud_info.py",
            Conflict=_Conflict,
            service_account=mock.Mock(),
        )
        self.cloud_info.secretmanager = mock.Mock(
            SecretManagerServiceClient=mock.Mock(return_value=self.client)
        )
        self.cloud_info.gcs_remove_bucket_acl = mock.Mock()

    def _cluster_info(self, registries):
        model = mock.Mock()
        model.objects.filter.return_value = registries
        module = _load(
            "cluster_manager/clusterinfo.py",
            cloud_info=self.cloud_info,
            utils=mock.Mock(),
            ContainerRegistry=model,
            Cluster=mock.Mock(),
        )
        info = module.ClusterInfo.__new__(module.ClusterInfo)
        info.cluster = mock.Mock(
            use_containers=True, cloud_id=None, controller_node=None
        )
        info.env = mock.Mock()
        relations = info.cluster.container_registry_relations
        relations.exclude.return_value = mock.MagicMock()
        relations.exclude.return_value.__iter__.return_value = registries
        relations.filter.return_value.first.return_value = registries[0]
        return info

    def test_store_password(self):
        cases = (
            ("new registry", None, None),
            ("secret made by Terraform", "ar-demo-secret", None),
            ("replaced password", MANAGED, _Conflict()),
            ("secret removed outside OFE", MANAGED, None),
        )
        for label, secret_id, create_error in cases:
            with self.subTest(label):
                self.client.reset_mock()
                self.client.create_secret.side_effect = create_error
                registry = _registry(repo_password="pw", secret_id=secret_id)
                self.cloud_info.store_registry_password(registry)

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

    def test_form_save_never_writes_password(self):
        view = _load(
            "views/clusters.py",
            cloud_info=self.cloud_info,
            ValidationError=_ValidationError,
        ).ClusterUpdateView
        changed = _registry(repo_password="pw")
        no_credentials = _registry()
        removed = _registry()
        formset = mock.Mock(deleted_objects=[removed])
        formset.save.return_value = [changed, no_credentials]

        view._save_registries(formset)

        formset.save.assert_called_once_with(commit=False)
        removed.delete.assert_called_once_with()
        self.assertEqual(changed.saved, [("", changed.secret_id)])
        self.assertEqual(no_credentials.saved, [("", None)])
        self.client.add_secret_version.assert_called_once()

        self.client.add_secret_version.side_effect = RuntimeError("API disabled")
        failed = _registry(repo_password="pw")
        formset.save.return_value = [failed]
        with self.assertRaisesRegex(_ValidationError, "API disabled"):
            view._save_registries(formset)
        failed.save.assert_not_called()

    def test_blueprint_references_secret(self):
        older_row = _registry(repo_password="pw", secret_id="ar-demo-secret")
        managed = _registry(secret_id=MANAGED)
        no_credentials = _registry(secret_id="ar-demo-secret")
        info = self._cluster_info([older_row, managed, no_credentials])
        render = info.env.get_template.return_value.render
        render.return_value = "id: registry"

        info._prepare_ghpc_artifact_registry()

        contexts = [call.args[0] for call in render.call_args_list]
        self.assertNotIn("pw", str(contexts))
        self.assertEqual(
            [c["repo_password_secret_version"] for c in contexts],
            [
                f"projects/proj/secrets/{older_row.secret_id}/versions/latest",
                f"{MANAGED_NAME}/versions/latest",
                None,
            ],
        )
        self.assertEqual(older_row.saved, [("", older_row.secret_id)])
        self.assertEqual(
            set(older_row.save.call_args.kwargs["update_fields"]),
            {"status", "secret_id", "repo_password"},
        )
        template = GHPCFE_DIR / "templates/blueprint/artifact_registry_config.yaml.j2"
        self.assertNotIn("repo_password:", template.read_text(encoding="utf-8"))

    def test_terraform_state_keeps_managed_secret_id(self):
        state = [
            {
                "module": "module.registry_5",
                "instances": [{"attributes": {"repository_id": "ar-demo"}}],
            }
        ]
        for before, after in ((MANAGED, MANAGED), (None, "ar-demo-secret")):
            with self.subTest(before=before):
                registry = _registry(secret_id=before)
                info = self._cluster_info([registry])
                info._get_tf_state_resource = mock.Mock(return_value=state)
                info.extract_and_update_registry_info({})
                self.assertEqual(registry.secret_id, after)
                self.assertEqual(registry.status, "r")

    def test_destroy_removes_secret(self):
        managed = _registry(secret_id=MANAGED)
        older_row = _registry(repo_password="pw", secret_id="ar-demo-secret")
        for error in (None, RuntimeError("unavailable")):
            with self.subTest(error=error):
                self.client.reset_mock()
                self.client.delete_secret.side_effect = error
                info = self._cluster_info([managed, older_row])
                info.get_terraform_dir = mock.Mock()
                info._get_credentials_file = mock.Mock()
                info._sweep_orphaned_compute_nodes = mock.Mock()
                info.config = mock.MagicMock()
                info.cluster.login_nodes.all.return_value = mock.MagicMock()
                info._destroy_terraform()
                self.client.delete_secret.assert_called_once_with(
                    name=MANAGED_NAME
                )
                self.assertEqual((managed.status, older_row.status), ("d", "d"))
                self.assertEqual(older_row.saved[-1], ("", "ar-demo-secret"))


if __name__ == "__main__":
    unittest.main()
