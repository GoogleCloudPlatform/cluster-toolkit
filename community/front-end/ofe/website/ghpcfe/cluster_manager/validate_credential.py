#!/usr/bin/env python3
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

"""Cloud credential validation routines"""

import logging
import json
import warnings

from google.auth import exceptions as auth_exceptions
from google.oauth2 import service_account

logger = logging.getLogger(__name__)

# What deploying needs from a credential beyond the other roles it holds
# (script/service_account.sh), checked in its project when it is registered:
# - each cluster node role's least-privilege custom role
#   (community/modules/iam/service-account-profiles), from roles/iam.roleAdmin;
# - each resource's own buckets, created, granted on and deleted with it
#   (cluster_manager.utils.BUCKETS_GROUP), from roles/storage.admin.
DEPLOY_PERMISSIONS = {
    "iam.roles.create": "roles/iam.roleAdmin",
    "iam.roles.delete": "roles/iam.roleAdmin",
    "iam.roles.get": "roles/iam.roleAdmin",
    "iam.roles.undelete": "roles/iam.roleAdmin",
    "iam.roles.update": "roles/iam.roleAdmin",
    "storage.buckets.create": "roles/storage.admin",
    "storage.buckets.delete": "roles/storage.admin",
    "storage.buckets.setIamPolicy": "roles/storage.admin",
}


def validate_credential(cloud_provider, credential_detail):
    """communicate with a cloud provider to validate a credential"""

    validated = False
    if cloud_provider == "GCP":
        validated = _validate_credential_gcp(credential_detail)

    return validated


def _validate_credential_gcp(credential_detail):

    # catch errors for incorrect format
    try:
        info = json.loads(credential_detail)
    except Exception as err:  # pylint: disable=broad-except
        logger.info("Failed to parse credential Json: %s", err)
        return False

    # I've seen different error conditions, including a warning to indicate
    # corrupted private key. Need to catch that but not other harmless warnings.
    warnings.simplefilter("ignore", ResourceWarning)
    warnings.simplefilter("error", UserWarning)
    try:
        service_account.Credentials.from_service_account_info(
            info
        )
    except Exception as err: #pylint: disable=broad-except
        logger.info("Credential validation failed: %s", err)
        return False

    return True


def check_deploy_permissions(credential_detail):
    """Return a warning if a GCP credential lacks any of DEPLOY_PERMISSIONS
    in its project. Asks the project (testIamPermissions), which writes
    nothing. Returns None if every permission is held."""
    import googleapiclient.discovery  # pylint: disable=import-outside-toplevel
    import googleapiclient.errors  # pylint: disable=import-outside-toplevel

    info = json.loads(credential_detail)
    email, project = info.get("client_email"), info.get("project_id")
    creds = service_account.Credentials.from_service_account_info(info)
    client = googleapiclient.discovery.build(
        "cloudresourcemanager", "v1", credentials=creds, cache_discovery=False
    )
    try:
        granted = client.projects().testIamPermissions(
            resource=project,
            body={"permissions": list(DEPLOY_PERMISSIONS)},
        ).execute(num_retries=0).get("permissions", [])
    except (googleapiclient.errors.Error, auth_exceptions.GoogleAuthError) as err:
        logger.warning("Deploy permission check for %s failed: %s", email, err)
        return (
            f"Could not check whether service account {email} can manage "
            f"custom IAM roles and Cloud Storage buckets in project "
            f"{project}: {err}"
        )
    missing = sorted(set(DEPLOY_PERMISSIONS) - set(granted))
    if not missing:
        return None
    roles = sorted({DEPLOY_PERMISSIONS[permission] for permission in missing})
    grants = "; ".join(
        f"gcloud projects add-iam-policy-binding {project} "
        f'--member="serviceAccount:{email}" --role="{role}"'
        for role in roles
    )
    return (
        f"Service account {email} is missing {', '.join(missing)} in project "
        f"{project}, so deploying with this credential will fail. Grant it "
        f"{' and '.join(roles)}: {grants}"
    )
