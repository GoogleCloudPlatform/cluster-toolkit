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

"""Unit tests for social-account email allowlist matching in adapters.py."""

import importlib.util
import pathlib
import sys
import types
import unittest
from unittest import mock

ADAPTERS_PATH = pathlib.Path(__file__).resolve().parents[1] / "adapters.py"


def _load_adapters():
    """Import ghpcfe/adapters.py with lightweight stubs for allauth and models."""
    pkg = types.ModuleType("adapters_stub")
    pkg.__path__ = []
    models_mod = types.ModuleType("adapters_stub.models")

    class StubAuthorisedUser:
        objects = mock.MagicMock()

    models_mod.AuthorisedUser = StubAuthorisedUser

    allauth_mod = types.ModuleType("allauth")
    allauth_account = types.ModuleType("allauth.account")
    allauth_account_adapter = types.ModuleType("allauth.account.adapter")
    allauth_account_adapter.DefaultAccountAdapter = type(
        "DefaultAccountAdapter", (), {}
    )
    allauth_social = types.ModuleType("allauth.socialaccount")
    allauth_social_adapter = types.ModuleType("allauth.socialaccount.adapter")
    allauth_social_adapter.DefaultSocialAccountAdapter = type(
        "DefaultSocialAccountAdapter", (), {}
    )

    stubs = {
        "adapters_stub": pkg,
        "adapters_stub.models": models_mod,
        "allauth": allauth_mod,
        "allauth.account": allauth_account,
        "allauth.account.adapter": allauth_account_adapter,
        "allauth.socialaccount": allauth_social,
        "allauth.socialaccount.adapter": allauth_social_adapter,
    }
    with mock.patch.dict(sys.modules, stubs):
        spec = importlib.util.spec_from_file_location(
            "adapters_stub.adapters", ADAPTERS_PATH
        )
        assert spec is not None and spec.loader is not None
        module = importlib.util.module_from_spec(spec)
        sys.modules[spec.name] = module
        spec.loader.exec_module(module)
    return module


adapters = _load_adapters()


def _check_signup(email, patterns):
    entries = [types.SimpleNamespace(pattern=p) for p in patterns]
    sociallogin = types.SimpleNamespace(user=types.SimpleNamespace(email=email))
    adapter = adapters.CustomSocialAccountAdapter()
    with mock.patch.object(
        adapters.AuthorisedUser.objects, "all", return_value=entries
    ):
        return adapter.is_open_for_signup(None, sociallogin)


class SocialAccountAdapterTests(unittest.TestCase):
    """Tests for CustomAccountAdapter and CustomSocialAccountAdapter."""

    def test_custom_account_adapter_disallows_signup(self):
        adapter = adapters.CustomAccountAdapter()
        self.assertFalse(adapter.is_open_for_signup(None))

    def test_exact_email_patterns_require_exact_match(self):
        cases = [
            (["admin@gmail.com"], "admin@gmail.com", True),
            (["admin@gmail.com"], "Admin@Gmail.com", True),
            (["Admin@Gmail.com"], "admin@gmail.com", True),
            (["admin@gmail.com"], "badadmin@gmail.com", False),
            (["admin@gmail.com"], "x.admin@gmail.com", False),
            (["admin@gmail.com"], "other@gmail.com", False),
        ]
        for patterns, email, expected in cases:
            with self.subTest(patterns=patterns, email=email):
                self.assertIs(_check_signup(email, patterns), expected)

    def test_domain_patterns_match_exact_domain_only(self):
        cases = [
            (["@example.com"], "alice@example.com", True),
            (["@example.com"], "Alice@EXAMPLE.COM", True),
            (["@Example.Com"], "alice@example.com", True),
            (["@example.com"], "alice@notexample.com", False),
            (["@example.com"], "alice@sub.example.com", False),
            (["@example.com"], "@example.com", False),
            (["@example.com"], "a@evil.com@example.com", False),
            (["@example.com"], "alice smith@example.com", False),
        ]
        for patterns, email, expected in cases:
            with self.subTest(patterns=patterns, email=email):
                self.assertIs(_check_signup(email, patterns), expected)

    def test_multiple_patterns_and_whitespace(self):
        self.assertTrue(
            _check_signup(
                "alice@example.com",
                ["admin@gmail.com", " @example.com "],
            )
        )
        self.assertTrue(
            _check_signup(
                " admin@gmail.com ",
                ["admin@gmail.com"],
            )
        )
        self.assertTrue(
            _check_signup(
                " alice@example.com ",
                ["@example.com"],
            )
        )
        self.assertFalse(
            _check_signup(
                "badadmin@gmail.com",
                ["admin@gmail.com", "@example.com"],
            )
        )

    def test_empty_or_malformed_inputs_fail_closed(self):
        cases = [
            ([], "admin@gmail.com"),
            ([""], "anyone@gmail.com"),
            (["   "], "anyone@gmail.com"),
            (["@"], "anyone@gmail.com"),
            ([None], "anyone@gmail.com"),
            (["example.com"], "user@example.com"),
            (["example.com"], "user@evil-example.com"),
            (["@@example.com"], "alice@example.com"),
            (["@foo@example.com"], "alice@example.com"),
            (["a@b@example.com"], "alice@example.com"),
            (["a@b@example.com"], "a@b@example.com"),
            (["@example.com"], ""),
            (["@example.com"], None),
            (["@example.com"], "not-an-email"),
        ]
        for patterns, email in cases:
            with self.subTest(patterns=patterns, email=email):
                self.assertFalse(_check_signup(email, patterns))


if __name__ == "__main__":
    unittest.main()
