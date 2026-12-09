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


"""Adapters for social accounts"""

from collections.abc import Iterable
import logging

from allauth.account.adapter import DefaultAccountAdapter
from allauth.socialaccount.adapter import DefaultSocialAccountAdapter
from .models import AuthorisedUser

logger = logging.getLogger(__name__)


class CustomAccountAdapter(DefaultAccountAdapter):
    """Simple adapter disallowing signupts"""

    def is_open_for_signup(self, request):
        return False  # No signups allowed


def _is_authorised_email(email: object, patterns: Iterable[object]) -> bool:
    """Return True if email matches an exact email or @domain pattern."""
    if not isinstance(email, str):
        return False
    normalized_email = email.strip().lower()
    local, sep, domain = normalized_email.partition("@")
    if (
        not sep
        or not local
        or not domain
        or "@" in domain
        or any(ch.isspace() for ch in normalized_email)
    ):
        return False

    email_domain = f"@{domain}"
    for raw_pattern in patterns:
        if not isinstance(raw_pattern, str):
            continue
        pattern = raw_pattern.strip().lower()
        if not pattern:
            continue
        if pattern.startswith("@"):
            if email_domain == pattern:
                return True
        elif normalized_email == pattern:
            return True
    return False


class CustomSocialAccountAdapter(DefaultSocialAccountAdapter):
    """Adapter allowing simple whitelisting of users"""

    def is_open_for_signup(self, request, sociallogin):
        u = sociallogin.user
        ret = _is_authorised_email(
            u.email,
            (entry.pattern for entry in AuthorisedUser.objects.all()),
        )
        if ret:
            logger.info("User %s logged in with Google account.", u.email)
        else:
            logger.info(
                "User %s not authorised to access this system.", u.email
            )
        return ret
