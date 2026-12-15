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

"""Tests for the permission check made when a credential is registered.

Deploying creates each cluster node role's custom IAM role and each
resource's own buckets, which a credential without roles/iam.roleAdmin or
roles/storage.admin cannot do; check_deploy_permissions() asks the project
which of those permissions the credential holds and says how to grant any
that are missing.

validate_credential.py is loaded by path, with the Google client libraries
stubbed in sys.modules, so these tests need no Django, credentials or
network.
"""

import importlib.util
import json
import sys
import types
import unittest
from pathlib import Path
from unittest import mock

CLUSTER_MANAGER = Path(__file__).resolve().parents[1] / "cluster_manager"

EMAIL = "prov@proj.iam.gserviceaccount.com"
DETAIL = json.dumps(
    {"type": "service_account", "project_id": "proj", "client_email": EMAIL}
)


class HttpError(Exception):
    pass


class GoogleAuthError(Exception):
    pass


def _package(name, **attrs):
    module = types.ModuleType(name)
    module.__path__ = []
    for key, value in attrs.items():
        setattr(module, key, value)
    return module


def _load_validate_credential():
    auth_exceptions = types.ModuleType("google.auth.exceptions")
    auth_exceptions.GoogleAuthError = GoogleAuthError
    service_account = types.ModuleType("google.oauth2.service_account")
    service_account.Credentials = mock.MagicMock()
    stubs = {
        "google": _package("google"),
        "google.auth": _package("google.auth", exceptions=auth_exceptions),
        "google.auth.exceptions": auth_exceptions,
        "google.oauth2": _package("google.oauth2",
                                  service_account=service_account),
        "google.oauth2.service_account": service_account,
    }
    with mock.patch.dict(sys.modules, stubs):
        spec = importlib.util.spec_from_file_location(
            "ofe_cred_stub_validate_credential",
            CLUSTER_MANAGER / "validate_credential.py",
        )
        module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(module)
    return module


validate_credential = _load_validate_credential()


class CheckDeployPermissionsTests(unittest.TestCase):

    def _check(self, granted=None, error=None):
        discovery = types.ModuleType("googleapiclient.discovery")
        discovery.build = mock.MagicMock()
        call = discovery.build.return_value.projects.return_value \
            .testIamPermissions
        if error:
            call.return_value.execute.side_effect = error
        else:
            call.return_value.execute.return_value = {"permissions": granted}
        errors = types.ModuleType("googleapiclient.errors")
        errors.Error = HttpError
        stubs = {"googleapiclient": _package("googleapiclient",
                                             discovery=discovery,
                                             errors=errors),
                 "googleapiclient.discovery": discovery,
                 "googleapiclient.errors": errors}
        with mock.patch.dict(sys.modules, stubs):
            warning = validate_credential.check_deploy_permissions(DETAIL)
        return warning, call

    def test_every_permission_held_gives_no_warning(self):
        warning, call = self._check(list(validate_credential.DEPLOY_PERMISSIONS))
        self.assertIsNone(warning)
        self.assertEqual(call.call_args.kwargs["resource"], "proj")
        self.assertEqual(
            sorted(call.call_args.kwargs["body"]["permissions"]),
            sorted(validate_credential.DEPLOY_PERMISSIONS))

    def test_missing_permissions_name_the_roles_and_commands(self):
        warning, _ = self._check(["iam.roles.create", "iam.roles.delete",
                                  "iam.roles.get", "iam.roles.undelete",
                                  "iam.roles.update"])
        self.assertIn("storage.buckets.create", warning)
        self.assertIn('--role="roles/storage.admin"', warning)
        self.assertNotIn("roles/iam.roleAdmin", warning)
        self.assertIn(EMAIL, warning)

    def test_nothing_held_asks_for_both_roles(self):
        warning, _ = self._check([])
        self.assertIn('--role="roles/iam.roleAdmin"', warning)
        self.assertIn('--role="roles/storage.admin"', warning)

    def test_failed_check_is_reported_not_raised(self):
        for error in (HttpError("403"), GoogleAuthError("bad key")):
            with self.subTest(error=type(error).__name__):
                warning, _ = self._check(error=error)
                self.assertIn("Could not check", warning)


if __name__ == "__main__":
    unittest.main()
