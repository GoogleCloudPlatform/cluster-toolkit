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
import os
import re
import subprocess
from pathlib import Path

import yaml

from ..models import GCPFilestoreFilesystem, Filesystem, FilesystemImpl

from . import utils

from website.settings import SITE_NAME

logger = logging.getLogger(__name__)

_FS_NAME_RE = re.compile(r"[a-z]([-a-z0-9]{0,38}[a-z0-9])?")


def write_filestore_yaml(fs: GCPFilestoreFilesystem, target_dir: Path) -> None:
    if not isinstance(fs.name, str) or not _FS_NAME_RE.fullmatch(fs.name):
        raise ValueError(f"Invalid filesystem name: {fs.name!r}")
    yaml_file = target_dir / "filesystem.yaml"
    project_id = json.loads(fs.cloud_credential.detail)["project_id"]
    # Get first (only) export
    export = fs.exports.first()
    if export is None:
        raise ValueError("Filestore export_name must not be empty")
    share_name = export.export_name.removeprefix("/")
    if not share_name:
        raise ValueError("Filestore export_name must not be empty")

    esc = utils.escape_bp_expr
    blueprint = {
        "blueprint_name": fs.name,
        "terraform_backend_defaults": {
            "type": "gcs",
            "configuration": {
                "bucket": utils.get_terraform_state_bucket(),
                "prefix": utils.terraform_state_prefix("filesystem", fs.id),
            },
        },
        "vars": {
            "project_id": esc(project_id),
            "deployment_name": fs.name,
            "region": esc(fs.cloud_region),
            "zone": esc(fs.cloud_zone),
            "labels": {
                "created_by": esc(SITE_NAME),
            },
        },
        "deployment_groups": [
            {
                "group": "primary",
                "modules": [
                    {
                        "source": "modules/file-system/filestore",
                        "kind": "terraform",
                        "id": fs.name,
                        "settings": {
                            "filestore_share_name": esc(share_name),
                            "network_id": esc(
                                f"projects/{project_id}/global/networks/"
                                f"{fs.vpc.cloud_id}"
                            ),
                            "zone": esc(fs.cloud_zone),
                            "size_gb": int(fs.capacity),
                            "filestore_tier": esc(
                                fs.get_performance_tier_display()
                            ),
                        },
                        "outputs": ["network_storage"],
                    }
                ],
            }
        ],
    }

    with yaml_file.open("w", encoding="utf-8") as f:
        yaml.safe_dump(blueprint, f, sort_keys=False)


def update_filesystem(fs: Filesystem) -> None:
    return create_filesystem(fs)


def create_filesystem(fs: Filesystem) -> None:
    target_dir = _base_dir_for_fs(fs)
    if not target_dir.is_dir():
        target_dir.mkdir(parents=True)

    # Create creds file
    utils.write_credentials_file(
        _get_credentials_file(fs), f"{fs.cloud_credential.detail}\n"
    )

    # Convert to our native type
    fs_impl = FilesystemImpl(fs.impl_type)
    if fs_impl == FilesystemImpl.GCPFILESTORE:
        fs = fs.gcpfilestorefilesystem
        write_filestore_yaml(fs, target_dir)
    else:
        raise NotImplementedError("No support yet for this filesystem")


def _run_ghpc(target_dir: Path, cred_env: dict) -> None:
    ghpc_path = "/opt/gcluster/cluster-toolkit/ghpc"

    # env= replaces the whole environment, so add the credential to the real
    # one, as clusterinfo.py's _run_ghpc does; without HOME, ghpc fails.
    env = os.environ.copy()
    env.update(cred_env)

    try:
        logger.info("Invoking ghpc create")
        log_out_fn = target_dir / "ghpc_create_log.stdout"
        log_err_fn = target_dir / "ghpc_create_log.stderr"
        with log_out_fn.open("wb") as log_out:
            with log_err_fn.open("wb") as log_err:
                subprocess.run(
                    [ghpc_path, "create", "filesystem.yaml"],
                    cwd=target_dir,
                    stdout=log_out,
                    stderr=log_err,
                    check=True,
                    env=env,
                )
    except subprocess.CalledProcessError as cpe:
        logger.error("ghpc exec failed", exc_info=cpe)
        # No logs from stdout/err - get dumped to files
        raise


def start_filesystem(fs: Filesystem) -> None:
    """Effectively, just 'terraform apply'"""
    target_dir = _tf_dir_for_fs(fs)
    fs.cloud_state = "cm"
    fs.save()
    try:
        extra_env = {
            "GOOGLE_APPLICATION_CREDENTIALS": _get_credentials_file(fs)
        }
        _run_ghpc(_base_dir_for_fs(fs), extra_env)

        utils.run_terraform(target_dir, "init", extra_env=extra_env)
        utils.run_terraform(target_dir, "plan", extra_env=extra_env)

        logger.info("Invoking terraform apply for fs %s:%s", fs.id, fs.name)
        utils.run_terraform(target_dir, "apply", extra_env=extra_env)

        logger.info(
            "terraform apply complete, getting status for fs %s:%s",
            fs.id,
            fs.name,
        )
        (out_fn, _) = utils.run_terraform(
            target_dir, "output", arguments=["-json"], extra_env=extra_env
        )
        with out_fn.open("r") as outputfp:
            results = json.load(outputfp)
            data = results[f"network_storage_{fs.name}"]["value"]
            fs.cloud_id = f"network_storage_{fs.name}"
            fs.hostname_or_ip = data["server_ip"]
            fs.cloud_state = "m"
            fs.save()
    except subprocess.CalledProcessError as cpe:
        fs.cloud_state = "nm"
        fs.save()
        logger.error("Terraform apply failed", exc_info=cpe)
        if cpe.stdout:
            logger.info("TF stdout:\n%s\n", cpe.stdout.decode("utf-8"))
        if cpe.stderr:
            logger.info("TF stderr:\n%s\n", cpe.stderr.decode("utf-8"))
        raise


def destroy_filesystem(fs: Filesystem) -> None:
    target_dir = _tf_dir_for_fs(fs)
    extra_env = {"GOOGLE_APPLICATION_CREDENTIALS": _get_credentials_file(fs)}
    utils.run_terraform(target_dir, "destroy", extra_env=extra_env)


def get_terraform_dir(fs: Filesystem) -> Path:
    # Just a wrapper to expose as "non-private"
    return _tf_dir_for_fs(fs)


def _base_dir_for_fs(fs: Filesystem) -> Path:
    config = utils.load_config()
    return config["baseDir"] / "fs" / f"fs_{fs.id}"


def _tf_dir_for_fs(fs: Filesystem) -> Path:
    if not isinstance(fs.name, str) or not _FS_NAME_RE.fullmatch(fs.name):
        raise ValueError(f"Invalid filesystem name: {fs.name!r}")
    base = _base_dir_for_fs(fs)
    tf_dir = base / fs.name / "primary"
    if tf_dir.resolve().parent.parent != base.resolve():
        raise ValueError(f"Invalid filesystem directory for name: {fs.name!r}")
    return tf_dir


def _get_credentials_file(fs: Filesystem) -> Path:
    return _base_dir_for_fs(fs) / "cloud_credentials"
