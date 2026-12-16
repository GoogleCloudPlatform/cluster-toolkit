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

"""Filesystem configuration and management"""

import json
import logging
import subprocess
from pathlib import Path

import yaml

from ..models import GCPFilestoreFilesystem, Filesystem, FilesystemImpl

from . import utils

from website.settings import SITE_NAME

logger = logging.getLogger(__name__)

_GROUP = "primary"


def write_filestore_yaml(fs: GCPFilestoreFilesystem, target_dir: Path) -> None:
    project_id = json.loads(fs.cloud_credential.detail)["project_id"]
    # Get first (only) export
    export_name = fs.exports.first().export_name
    blueprint = {
        "blueprint_name": fs.name,
        "vars": {
            "project_id": project_id,
            "deployment_name": fs.name,
            "region": fs.cloud_region,
            "zone": fs.cloud_zone,
            "labels": {"created_by": SITE_NAME},
        },
        "deployment_groups": [utils.resource_buckets_group(fs.state_bucket), {
            "group": _GROUP,
            "terraform_backend": utils.state_backend(fs.state_bucket, _GROUP),
            "modules": [{
                "source": "modules/file-system/filestore",
                "kind": "terraform",
                "id": fs.name,
                "settings": {
                    "filestore_share_name": export_name[1:],
                    "network_id": (
                        f"projects/{project_id}/global/networks/{fs.vpc.cloud_id}"
                    ),
                    "zone": fs.cloud_zone,
                    "size_gb": fs.capacity,
                    "filestore_tier": fs.get_performance_tier_display(),
                },
                "outputs": ["network_storage"],
            }],
        }],
    }
    (target_dir / "filesystem.yaml").write_text(
        yaml.safe_dump(blueprint, sort_keys=False), encoding="utf-8")


def update_filesystem(fs: Filesystem) -> None:
    return create_filesystem(fs)


def create_filesystem(fs: Filesystem) -> None:
    target_dir = _base_dir_for_fs(fs)
    if not target_dir.is_dir():
        target_dir.mkdir(parents=True)

    # Create creds file
    with _get_credentials_file(fs).open("w") as fp:
        fp.write(fs.cloud_credential.detail)
        fp.write("\n")

    # Named on the caller's record, so a later save of it keeps the name.
    fs.ensure_buckets(fs.name)

    # Convert to our native type
    fs_impl = FilesystemImpl(fs.impl_type)
    if fs_impl == FilesystemImpl.GCPFILESTORE:
        fs = fs.gcpfilestorefilesystem
        write_filestore_yaml(fs, target_dir)
    else:
        raise NotImplementedError("No support yet for this filesystem")


def start_filesystem(fs: Filesystem, previous_state=None) -> None:
    """`gcluster create` and `gcluster deploy` the filesystem's blueprint.

    previous_state is the cloud_state before the caller claimed the
    filesystem for this deploy (CloudResource.claim), if it did."""
    # A re-apply's Filestore exists already, whatever fails this time.
    had_resources = (previous_state or fs.cloud_state) in ("m", "um")
    fs.cloud_state = "cm"
    fs.save()
    deploying = False
    try:
        base_dir = _base_dir_for_fs(fs)
        creds = _get_credentials_file(fs)
        logger.info("Invoking gcluster create/deploy for fs %s:%s",
                    fs.id, fs.name)
        utils.run_gcluster(base_dir, "create", "filesystem.yaml", "-w",
                           credentials_file=creds)
        deploying = True
        utils.deploy_deployment(base_dir, fs.name, fs.state_bucket, creds)
        # The Filestore exists now: keep it managed (Destroy offered) even
        # if reading its address back below fails.
        fs.cloud_id = f"network_storage_{fs.name}"
        fs.cloud_state = "m"
        fs.save()

        logger.info("gcluster deploy complete, getting status for fs %s:%s",
                    fs.id, fs.name)
        state = utils.get_terraform_state(
            _tf_dir_for_fs(fs),
            {"GOOGLE_APPLICATION_CREDENTIALS": str(creds)},
        )
        data = state["outputs"][f"network_storage_{fs.name}"]["value"]
        fs.hostname_or_ip = data["server_ip"]
        fs.save()
    except Exception as err:
        if fs.cloud_state != "m":
            # Nothing exists if `gcluster create` failed; a failed deploy
            # may have created some resources, so "Unknown" offers Destroy.
            fs.cloud_state = "um" if deploying or had_resources else "nm"
            fs.save()
        logger.error("Deploying filesystem %s failed", fs.id, exc_info=err)
        # run_gcluster logs gcluster's output; `terraform state pull`'s
        # error is in stderr.
        if isinstance(err, subprocess.CalledProcessError) and err.stderr:
            logger.info("stderr:\n%s\n",
                        err.stderr.decode("utf-8", errors="replace"))
        raise


def destroy_filesystem(fs: Filesystem) -> None:
    try:
        utils.destroy_deployment(_base_dir_for_fs(fs), fs.name,
                                 fs.state_bucket, _get_credentials_file(fs))
    except Exception:
        # Some resources may remain. "Unknown" offers Destroy again rather
        # than leaving the Filestore stuck in "Destroying".
        fs.cloud_state = "um"
        fs.save()
        raise


def get_terraform_dir(fs: Filesystem) -> Path:
    # Just a wrapper to expose as "non-private"
    return _tf_dir_for_fs(fs)


def get_base_dir(fs: Filesystem) -> Path:
    """The filesystem's folder, holding its blueprint and gcluster.log."""
    return _base_dir_for_fs(fs)


def _base_dir_for_fs(fs: Filesystem) -> Path:
    config = utils.load_config()
    return config["baseDir"] / "fs" / f"fs_{fs.id}"


def _tf_dir_for_fs(fs: Filesystem) -> Path:
    return _base_dir_for_fs(fs) / f"{fs.name}" / _GROUP


def _get_credentials_file(fs: Filesystem) -> Path:
    return _base_dir_for_fs(fs) / "cloud_credentials"
