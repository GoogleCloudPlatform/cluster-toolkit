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


"""Cluster management daemon for the Google Cluster Toolkit Frontend"""

import grp
import json
import logging.handlers
import math
import os
import pwd
import re
import shlex
import socket
import stat
import subprocess
import sys
import tempfile
import time
import concurrent.futures
from contextlib import contextmanager
from datetime import datetime
from functools import wraps
from pathlib import Path, PurePosixPath
from urllib.parse import urlparse

import pexpect
import requests
import yaml
from google.cloud import pubsub
from google.cloud import storage as gcs

## N.B In almost all cases we can do nothing about failures other than report
## back to the frontend, so there is no mileage in more detailed handling
# pylint: disable=broad-except

logger = logging.getLogger(__name__)
logger.setLevel(logging.DEBUG)
# Send to syslog somehow
logger.addHandler(logging.handlers.SysLogHandler(address="/dev/log"))

# Set this to non-zero from a callback to cause us to exit
EXIT_CODE = 0

# GCS metadata access
GCS_METADATA_BASEURL = "http://metadata.google.internal/computeMetadata/v1/"
GCS_METADATA_HEADERS = {"Metadata-Flavor": "Google"}

# Caching of oslogin users
_OSLOGIN_CACHE = {}

# Set the env var for testing
with open(
    os.environ.get("GHPCFE_CFG", "/usr/local/etc/ghpcfe_c2.yaml"),
    "r",
    encoding="utf-8",
) as cfg:
    config = yaml.safe_load(cfg)

source_id = f"cluster_{config['cluster_id']}"
cluster_bucket = config["cluster_bucket"]
spack_path = config.get("spack_path", "/opt/cluster/spack")
spack_bin = f"{spack_path}/bin/spack"

pubClient = pubsub.PublisherClient()
subscriber = pubsub.SubscriberClient()
thread_pool = concurrent.futures.ThreadPoolExecutor()

_c2_ackMap = {}


def send_message(command, message, extra_attrs=None):
    """Send message to frontend via pubsub"""

    extra_attrs = extra_attrs if extra_attrs else {}
    # We always want our ID in the message
    message["cluster_id"] = config["cluster_id"]
    pubClient.publish(
        config["topic_path"],
        bytes(json.dumps(message), "utf-8"),
        command=command,
        source=source_id,
        **extra_attrs,
    )


def cb_in_thread(func):
    """Decorator wrapper to run callbacks in async threads"""

    @wraps(func)
    def wrapper(*args, **kwargs):
        logger.debug("Spawning Callback in threadpool")
        fut = thread_pool.submit(func, *args, **kwargs)
        try:
            logger.warning(
                "Job had quick exception", exc_info=fut.exception(timeout=0.5)
            )
        except concurrent.futures.TimeoutError:
            # Job is still going - good.
            pass

    return wrapper


def _download_gcs_directory(blob_path: str, target_dir: Path) -> None:
    client = gcs.Client()
    gcs_bucket = client.bucket(cluster_bucket)
    for blob in client.list_blobs(gcs_bucket, prefix=blob_path):
        local_filename = target_dir / blob.name[len(blob_path) + 1 :]
        logger.debug(
            "Attempting to download %s from %s to %s",
            blob.name,
            cluster_bucket,
            local_filename.as_posix(),
        )
        local_filename.parent.mkdir(parents=True, exist_ok=True)
        blob.download_to_filename(local_filename.as_posix())


def _rerun_ansible():
    # Download ansible repo from GCS (Can't just point at it)
    with tempfile.TemporaryDirectory(prefix="ghpcfe-ansible-") as tmpdir:
        ansible_dir = Path(tmpdir) / "ansible_setup"
        ansible_dir.mkdir(parents=True, exist_ok=True)
        ansible_log_path = Path(tmpdir) / "ansible.log"
        _download_gcs_directory("clusters/ansible_setup", ansible_dir)

        logger.info("Downloaded Ansible Repo.  Beginning playbook")
        try:
            with open(ansible_dir / "hosts", "w", encoding="utf-8") as fileh:
                fileh.write(f"{socket.gethostname()}\n")

            with open(ansible_log_path, "w", encoding="utf-8") as ansible_log:
                subprocess.run(
                    ["ansible-playbook", "./controller.yaml"],
                    check=True,
                    cwd=str(ansible_dir),
                    stdout=ansible_log,
                    stderr=subprocess.STDOUT,
                )
        except Exception as err:
            logger.error("Ansible threw an error", exc_info=err)
            raise
        finally:
            if ansible_log_path.exists():
                logger.info("Uploading ansible log file")
                try:
                    # Keep GCS key "controller_logs/tmp/..." for
                    # ClusterLogFileView.valid_logs compatibility.
                    _upload_log_files(
                        {
                            "controller_logs/tmp/ansible.log": str(
                                ansible_log_path
                            )
                        }
                    )
                except Exception as upload_err:
                    logger.error(
                        "Failed to upload ansible log file",
                        exc_info=upload_err,
                    )


# Action functions


# @cb_in_thread
def cb_sync(message):
    """Callback for handling cluster syncs"""

    logger.info("Starting sync:  Message: %s", message)
    ackid = message.get("ackid", None)
    response = {"ackid": ackid}
    # Syncing we do these days....
    # Upload latest copies of system logs
    try:
        # Keep GCS key "controller_logs/tmp/setup.log" for
        # ClusterLogFileView.valid_logs compatibility.
        log_files = {
            "controller_logs/tmp/setup.log": "/var/log/slurm/setup.log",
            "controller_logs/var/log/messages": "/var/log/messages",
            "controller_logs/var/log/slurm/slurmctld.log": (
                "/var/log/slurm/slurmctld.log"
            ),
            "controller_logs/var/log/slurm/resume.log": (
                "/var/log/slurm/resume.log"
            ),
            "controller_logs/var/log/slurm/suspend.log": (
                "/var/log/slurm/suspend.log"
            ),
        }
        _upload_log_files(log_files)
    except Exception as err:
        logger.error("Failed to upload log files", exc_info=err)
        response["message"] = str(err)

    # Download & run latest ansible config
    try:
        response["status"] = "e"  # Suggest we're in an error'd state
        _rerun_ansible()
        response["status"] = "r"  # Suggest we're in an error'd state
    except Exception as err:
        logger.error("Failed to download & run ansible", exc_info=err)
        response["message"] = str(err)
    else:
        # Restart Daemon if ansible run was successful
        logger.info("Sending ACK and Attempting to restart c2 daemon")
        response["status"] = "i"
        global EXIT_CODE
        EXIT_CODE = 123  # Magic code for systemctl to restart us
    finally:
        send_message("ACK", response)


def _upload_log_blobs(log_dict):
    client = gcs.Client()
    gcs_bucket = client.bucket(cluster_bucket)
    for path, data in log_dict.items():
        # Skip entries with no content; upload the ones that actually have log
        # text. (Uploading a None/empty blob raises "None could not be
        # converted to bytes" and would crash the callback thread.)
        if not data:
            continue

        # cluster_bucket is bucket and path...
        full_path = f"clusters/{config['cluster_id']}/{path}"
        blob = gcs_bucket.blob(full_path)
        blob.upload_from_string(data)
    client.close()


_REG_READ_FLAGS = (
    os.O_RDONLY
    | getattr(os, "O_NOFOLLOW", 0)
    | getattr(os, "O_NONBLOCK", 0)
)
_DIR_OPEN_FLAGS = (
    os.O_RDONLY
    | getattr(os, "O_DIRECTORY", 0)
    | getattr(os, "O_NOFOLLOW", 0)
)


def _open_reg_nofollow(path, dir_fd=None):
    """Open a regular file without following symlinks and return (fd, stat_result)."""
    path_str = os.fspath(path)
    target = os.path.basename(path_str) if dir_fd is not None else path_str
    fd = os.open(target, _REG_READ_FLAGS, dir_fd=dir_fd)
    try:
        st = os.fstat(fd)
        if not stat.S_ISREG(st.st_mode):
            raise ValueError(f"Target is not a regular file: {path}")
        return fd, st
    except Exception:
        os.close(fd)
        raise


def _upload_log_files(log_dict, dir_fd=None):
    client = gcs.Client()
    gcs_bucket = client.bucket(cluster_bucket)
    try:
        for path, filename in log_dict.items():
            try:
                fd, _ = _open_reg_nofollow(filename, dir_fd=dir_fd)
            except (OSError, ValueError) as err:
                logger.warning("Skipping unreadable log file %s: %s", filename, err)
                continue
            try:
                # cluster_bucket is bucket and path...
                full_path = f"clusters/{config['cluster_id']}/{path}"
                blob = gcs_bucket.blob(full_path)
                with os.fdopen(fd, "rb") as fileh:
                    fd = None
                    blob.upload_from_file(fileh)
            finally:
                if fd is not None:
                    os.close(fd)
    finally:
        client.close()


def _normalize_slurm_state(state):
    if not state:
        return None
    parts = state.split()
    if not parts:
        return None
    return parts[0].split("+", 1)[0]


def _parse_slurm_time(value):
    # UNLIMITED is what Slurm reports for the end time of a running or
    # non-expiring job, so it is an absent time rather than an unparsable one.
    if not value or value in ["Unknown", "None", "N/A", "UNLIMITED"]:
        return None

    for fmt in [
        "%Y-%m-%dT%H:%M:%S",
        "%Y-%m-%dT%H:%M:%S%z",
        "%Y-%m-%d %H:%M:%S",
    ]:
        try:
            return int(datetime.strptime(value, fmt).timestamp())
        except ValueError:
            continue

    logger.warning("Unable to parse Slurm time value: %s", value)
    return None


def _slurm_get_job_info_from_sacct(jobid, timeout=10, retries=2):
    """Returns final job state information from sacct when a job leaves squeue"""
    try:
        for attempt in range(retries + 1):
            try:
                proc = subprocess.run(
                    [
                        "sacct",
                        "-X",
                        "--noheader",
                        "--parsable2",
                        "--format=JobID,State,Start,End",
                        "--jobs",
                        str(jobid),
                    ],
                    check=True,
                    encoding="utf-8",
                    stdout=subprocess.PIPE,
                    stderr=subprocess.PIPE,
                    timeout=timeout,
                )
                break
            except subprocess.TimeoutExpired:
                logger.warning(
                    "sacct timed out for job %s (attempt %d/%d)",
                    jobid,
                    attempt + 1,
                    retries + 1,
                )
                if attempt == retries:
                    logger.error(
                        "sacct repeatedly timed out for job %s; giving up for now",
                        jobid,
                    )
                    return None
        # A requeued job has one accounting row per run all under the same JobID.
        # Take the latest rather than whichever comes first.
        # Rows with no parseable start time sort earliest so a row that has one always wins.
        latest_start = None
        latest_result = None

        for line in proc.stdout.splitlines():
            if not line.strip():
                continue
            fields = line.split("|")
            if len(fields) < 4:
                continue
            sacct_jobid, state, start_time, end_time = fields[:4]
            if sacct_jobid != str(jobid):
                continue

            result = {}
            normalized_state = _normalize_slurm_state(state)
            if normalized_state:
                result["job_state"] = [normalized_state]

            start_epoch = _parse_slurm_time(start_time)
            if start_epoch is not None:
                result["start_time"] = {"number": start_epoch}

            end_epoch = _parse_slurm_time(end_time)
            if end_epoch is not None:
                result["end_time"] = {"number": end_epoch}

            if not result:
                continue

            is_active = normalized_state in ["PENDING", "RUNNING", "CONFIGURING"]
            was_active = latest_result is not None and latest_result.get(
                "job_state", [None]
            )[0] in ["PENDING", "RUNNING", "CONFIGURING"]

            if (
                latest_result is None
                or (is_active and not was_active)
                or (
                    not was_active
                    and start_epoch is not None
                    and (latest_start is None or start_epoch >= latest_start)
                )
            ):
                latest_start = start_epoch
                latest_result = result

        if latest_result:
            job_state = latest_result.get("job_state")
            if job_state:
                logger.info(
                    "sacct returned job %s with state %s", jobid, job_state[0]
                )
            return latest_result
    except Exception as err:
        logger.error("sacct lookup failed for job %s", jobid, exc_info=err)

    return None


def _slurm_get_job_info(jobid):
    """Returns the job state, or None if job isn't in the queue"""
    # N.B - eventually, pyslurm might work with our version of Slurm,
    # and this can be changed to something more sane.  For now, call squeue
    try:
        proc = subprocess.run(
            ["squeue", "--json"], check=True, stdout=subprocess.PIPE, timeout=10
        )
        output = json.loads(proc.stdout)
        for job in output["jobs"]:
            if job["job_id"] == jobid:
                return job
        return _slurm_get_job_info_from_sacct(jobid)
    except Exception as err:
        logger.error("Subprocess threw an error", exc_info=err)
        return _slurm_get_job_info_from_sacct(jobid)


def _slurm_get_job_state(jobid):
    """Returns the job state, or None if the job isn't in the queue"""
    state = _slurm_get_job_info(jobid)
    job_state = state.get("job_state", None) if state else None

    if job_state and isinstance(job_state, list) and job_state:
        normalized_state = _normalize_slurm_state(job_state[0])
        logger.info("Slurm returned job %s with state %s", jobid, normalized_state)
        return normalized_state

    logger.info("No valid job state available for job %s", jobid)

    return None

_SAFE_IDENTIFIER_RE = re.compile(r"^[A-Za-z0-9._-]+$")
_APP_ID_RE = re.compile(r"^[0-9]+$")
_SPACK_HASH_RE = re.compile(r"^[A-Za-z0-9]+$")
_DEFAULT_INSTALL_USER = "ghpcfe-install"
_FORBIDDEN_SBATCH_PREFIXES = (
    "--uid",
    "-u",
    "--gid",
    "--output",
    "-o",
    "--error",
    "-e",
    "--chdir",
    "-D",
    "--get-user-env",
    "--wrap",
)


def _resolve_confined_path(base_dir: Path, relative_path: str) -> Path:
    """Validate relative_path under base_dir and return the unresolved path.

    Rejects traversal, absolute paths, escapes outside base_dir, and any
    symlink component (including in-tree symlinks) so callers opening the
    returned path with O_NOFOLLOW never follow symlinks.
    """
    if (
        not isinstance(relative_path, str)
        or not relative_path
        or "\x00" in relative_path
        or "\\" in relative_path
    ):
        raise ValueError("Invalid relative path")
    rel = PurePosixPath(relative_path)
    if rel.is_absolute() or ".." in rel.parts:
        raise ValueError(f"Path escapes base directory: {relative_path!r}")
    base = base_dir.resolve()
    cur = base
    for part in rel.parts:
        cur = cur / part
        if cur.is_symlink():
            raise ValueError(f"Refusing symlink path component: {cur}")
    candidate = cur.resolve()
    if candidate == base:
        raise ValueError(f"Path escapes base directory: {relative_path!r}")
    try:
        candidate.relative_to(base)
    except ValueError as err:
        raise ValueError(
            f"Path escapes base directory: {relative_path!r}"
        ) from err
    return cur


def _resolve_install_identity():
    """Return (uid, gid, user, group) for running application install jobs."""
    configured_user = config.get("install_user")
    if configured_user is None:
        configured_user = _DEFAULT_INSTALL_USER
    elif not isinstance(configured_user, str) or not configured_user:
        raise ValueError("install_user must be a non-empty username")
    try:
        pw = pwd.getpwnam(configured_user)
    except KeyError as err:
        raise ValueError(
            f"Install user {configured_user!r} does not exist; "
            "reprovision Ansible roles or recreate the cluster"
        ) from err
    if pw.pw_uid == 0 or pw.pw_gid == 0:
        raise ValueError("Refusing to run application installs as root")
    gr = grp.getgrgid(pw.pw_gid)
    return (pw.pw_uid, pw.pw_gid, pw.pw_name, gr.gr_name)


def _validate_app_id(app_id) -> str:
    if isinstance(app_id, bool) or not _APP_ID_RE.fullmatch(str(app_id)):
        raise ValueError(f"Invalid app_id: {app_id!r}")
    return str(app_id)


def _validate_install_inputs(app_id, partition, name):
    """Validate application install identifiers before building paths/sbatch."""
    app_id_str = _validate_app_id(app_id)
    if (
        not isinstance(partition, str)
        or not _SAFE_IDENTIFIER_RE.fullmatch(partition)
    ):
        raise ValueError(f"Invalid partition: {partition!r}")
    if (
        not isinstance(name, str)
        or not name.strip()
        or "\x00" in name
        or "\n" in name
        or "\r" in name
    ):
        raise ValueError(f"Invalid application name: {name!r}")
    return app_id_str


def _validate_extra_sbatch(extra_sbatch):
    """Validate optional extra #SBATCH arguments for SPACK_INSTALL."""
    if not extra_sbatch:
        return []
    if not isinstance(extra_sbatch, list):
        raise ValueError("extra_sbatch must be a list of strings")
    sanitized = []
    for raw in extra_sbatch:
        if not isinstance(raw, str):
            raise ValueError(f"Invalid extra_sbatch entry: {raw!r}")
        entry = raw.strip()
        if not entry or any(ch in entry for ch in ("\n", "\r", "\x00")):
            raise ValueError(f"Invalid extra_sbatch entry: {raw!r}")
        tokens = shlex.split(entry)
        for tok in tokens:
            opt_name = tok.split("=", 1)[0]
            for forbidden in _FORBIDDEN_SBATCH_PREFIXES:
                is_short = (
                    len(forbidden) == 2
                    and forbidden.startswith("-")
                    and not forbidden.startswith("--")
                )
                is_abbreviated_long = (
                    forbidden.startswith("--")
                    and opt_name.startswith("--")
                    and len(opt_name) >= 3
                    and forbidden.startswith(opt_name)
                )
                if (
                    tok == forbidden
                    or tok.startswith(f"{forbidden}=")
                    or (is_short and tok.startswith(forbidden))
                    or is_abbreviated_long
                ):
                    raise ValueError(
                        f"Disallowed extra_sbatch option: {entry!r}"
                    )
        sanitized.append(entry)
    return sanitized


def _write_file_nofollow(
    path: Path,
    content: str,
    dir_fd: int,
    mode: int = 0o644,
    uid=None,
    gid=None,
) -> None:
    """Write a text file in dir_fd without following symlinks and set mode/ownership."""
    flags = (
        os.O_WRONLY
        | os.O_CREAT
        | getattr(os, "O_NOFOLLOW", 0)
        | getattr(os, "O_NONBLOCK", 0)
    )
    fd = os.open(path.name, flags, mode, dir_fd=dir_fd)
    try:
        st = os.fstat(fd)
        if not stat.S_ISREG(st.st_mode) or st.st_nlink != 1:
            raise ValueError(
                f"Refusing non-regular or hardlinked target: {path}"
            )
        os.fchmod(fd, mode)
        if uid is not None and gid is not None:
            os.fchown(fd, uid, gid)
        os.ftruncate(fd, 0)
        with os.fdopen(fd, "w", encoding="utf-8") as fileh:
            fd = None
            fileh.write(content)
    finally:
        if fd is not None:
            os.close(fd)


def _read_file_nofollow(
    path,
    dir_fd: int,
    binary: bool = False,
    max_bytes: int = 10 * 1024 * 1024,
):
    """Read a regular file without following symlinks, bounded by max_bytes."""
    fd, st = _open_reg_nofollow(path, dir_fd=dir_fd)
    try:
        if st.st_size > max_bytes:
            raise ValueError(
                f"File {path} exceeds maximum allowed size ({max_bytes} bytes)"
            )
        with os.fdopen(fd, "rb") as fileh:
            fd = None
            raw = fileh.read(max_bytes + 1)
        if len(raw) > max_bytes:
            raise ValueError(
                f"File {path} exceeds maximum allowed size ({max_bytes} bytes)"
            )
        return raw if binary else raw.decode("utf-8")
    finally:
        if fd is not None:
            os.close(fd)


def _read_tail_nofollow(
    path, dir_fd: int, tail_bytes: int = 64 * 1024, max_scan: int = 1024 * 1024
) -> str:
    """Read the trailing tail_bytes of a regular file in dir_fd without following symlinks."""
    fd, _ = _open_reg_nofollow(path, dir_fd=dir_fd)
    try:
        end = os.lseek(fd, 0, os.SEEK_END)
        os.lseek(fd, max(0, end - tail_bytes), os.SEEK_SET)
        tail = b""
        scanned = 0
        with os.fdopen(fd, "rb") as fileh:
            fd = None
            while scanned < max_scan:
                chunk = fileh.read(min(64 * 1024, max_scan - scanned))
                if not chunk:
                    break
                scanned += len(chunk)
                tail = (tail + chunk)[-tail_bytes:]
        return tail.decode("utf-8", errors="replace")
    finally:
        if fd is not None:
            os.close(fd)


def _rmtree_dir_fd(parent_fd: int, name: str, max_depth: int = 128) -> None:
    """Recursively remove directory `name` under `parent_fd` without following symlinks."""
    if max_depth <= 0:
        raise ValueError(
            f"Directory nesting depth exceeded limit while removing {name}"
        )
    child_fd = os.open(name, _DIR_OPEN_FLAGS, dir_fd=parent_fd)
    try:
        for entry_name in os.listdir(child_fd):
            st = os.stat(entry_name, dir_fd=child_fd, follow_symlinks=False)
            if stat.S_ISDIR(st.st_mode):
                _rmtree_dir_fd(child_fd, entry_name, max_depth=max_depth - 1)
            else:
                os.unlink(entry_name, dir_fd=child_fd)
    finally:
        os.close(child_fd)
    os.rmdir(name, dir_fd=parent_fd)


@contextmanager
def _open_confined_dir_fd(
    base_dir: Path, parts, create_missing: bool = False, uid=None, gid=None
):
    """Walk base_dir/parts with O_DIRECTORY|O_NOFOLLOW and yield leaf dir_fd."""
    if base_dir.is_symlink():
        raise ValueError(f"Refusing symlink base directory: {base_dir}")
    if create_missing:
        base_dir.mkdir(parents=True, exist_ok=True)
    cur_fd = os.open(base_dir.as_posix(), _DIR_OPEN_FLAGS)
    try:
        for part in parts:
            if create_missing:
                try:
                    os.mkdir(part, 0o755, dir_fd=cur_fd)
                except FileExistsError:
                    pass
            next_fd = os.open(part, _DIR_OPEN_FLAGS, dir_fd=cur_fd)
            os.close(cur_fd)
            cur_fd = next_fd
            if uid is not None and gid is not None:
                os.fchown(cur_fd, uid, gid)
        yield cur_fd
    finally:
        os.close(cur_fd)


def _prepare_job_dir(homedir: str, jobid, uid: int, gid: int) -> Path:
    """Validate, create, and fchown ~/jobs/<jobid> without following symlinks."""
    jobid_str = _validate_app_id(jobid)
    home_path = Path(homedir)
    with _open_confined_dir_fd(
        home_path, ("jobs", jobid_str), create_missing=True, uid=uid, gid=gid
    ):
        pass
    return _resolve_confined_path(home_path, f"jobs/{jobid_str}")


def _prepare_install_dir(app_id_str: str, install_uid: int, install_gid: int) -> Path:
    """Create and chown /opt/cluster/installs/<app_id> without following symlinks."""
    base_dir = Path("/opt/cluster/installs")
    build_dir = _resolve_confined_path(base_dir, app_id_str)
    with _open_confined_dir_fd(
        base_dir,
        (app_id_str,),
        create_missing=True,
        uid=install_uid,
        gid=install_gid,
    ):
        pass
    return build_dir


def _submit_unprivileged_sbatch(
    script_body: str, build_dir: Path, install_uid: int, install_gid: int
):
    """Submit a batch script over stdin with explicit CLI --uid/--gid flags."""
    return subprocess.run(
        [
            "sbatch",
            f"--uid={install_uid}",
            f"--gid={install_gid}",
        ],
        input=script_body,
        cwd=build_dir,
        check=True,
        encoding="utf-8",
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
    )


def _spack_submit_build(app_id, partition, app_name, spec, extra_sbatch=None):
    try:
        app_id_str = _validate_install_inputs(app_id, partition, app_name)
        if (
            not isinstance(spec, str)
            or any(ch in spec for ch in ("\n", "\r", "\x00"))
        ):
            raise ValueError(f"Invalid spack spec: {spec!r}")
        validated_extra = _validate_extra_sbatch(extra_sbatch)
        (
            install_uid,
            install_gid,
            install_user,
            install_group,
        ) = _resolve_install_identity()
        build_dir = _prepare_install_dir(
            app_id_str, install_uid, install_gid
        )

        full_spec = f"{app_name}{spec}"
        outfile = build_dir / "install.out"
        errfile = build_dir / "install.err"
        extra_sbatch_block = (
            "\n".join(f"#SBATCH {entry}" for entry in validated_extra)
            if validated_extra
            else ""
        )
        script_body = f"""#!/bin/bash
#SBATCH --partition={partition}
#SBATCH --uid={install_user}
#SBATCH --gid={install_group}
#SBATCH --nodes=1
#SBATCH --job-name=spack_{app_id_str}-install
#SBATCH --output={outfile.as_posix()}
#SBATCH --error={errfile.as_posix()}
{extra_sbatch_block}

export HOME={shlex.quote(build_dir.as_posix())}
cd {shlex.quote(build_dir.as_posix())}
{shlex.quote(spack_bin)} install -v -y {shlex.quote(full_spec)}
"""
    except Exception as err:
        logger.error("Failed to prepare Spack install job: %s", err)
        return (None, "", str(err))

    # Submit job via stdin with explicit CLI --uid/--gid to prevent TOCTOU
    try:
        proc = _submit_unprivileged_sbatch(
            script_body, build_dir, install_uid, install_gid
        )
        if "Submitted batch job" in proc.stdout:
            jobid = int(proc.stdout.split()[-1])
            return (jobid, outfile, errfile)

        return (None, proc.stdout, proc.stderr)

    except subprocess.CalledProcessError as err:
        logger.error("sbatch exception", exc_info=err)
        return (None, err.stdout, err.stderr)
    except OSError as err:
        logger.error("sbatch execution failed: %s", err)
        return (None, "", str(err))


def _spack_confirm_install(app_name, log_file, app_id_str):
    """Return status of spack install

    Returns dict of 'status': ('r', 'e') (Ready, Error), and other data for
    database"""
    # Double-check that the install completed correctly
    results = {"status": "e"}
    try:
        with _open_confined_dir_fd(
            Path("/opt/cluster/installs"), (_validate_app_id(app_id_str),)
        ) as install_fd:
            content = _read_tail_nofollow(log_file, dir_fd=install_fd)
        lines = content.splitlines(keepends=True)
        if not lines:
            return results
        last_line = lines[-1]
        spack_hash = None
        if last_line.startswith("[+] /") and f"/{app_name}" in last_line:
            candidate_hash = last_line.split("-")[-1].strip()
            if _SPACK_HASH_RE.fullmatch(candidate_hash):
                spack_hash = candidate_hash
                results["status"] = "r"
                results["spack_hash"] = spack_hash
                results["load_command"] = f"spack load /{spack_hash}"
        if not spack_hash:
            return results

        _, _, install_user, install_group = _resolve_install_identity()
        proc = subprocess.run(
            [
                "sudo",
                "-n",
                "-u",
                install_user,
                "-g",
                install_group,
                "--",
                "env",
                f"HOME={spack_path}/var/spack/cache",
                f"SPACK_USER_CACHE_PATH={spack_path}/var/spack/cache",
                spack_bin,
                "find",
                "--json",
                "--deps",
                f"/{spack_hash}",
            ],
            check=True,
            stdout=subprocess.PIPE,
        )
        spack_json = json.loads(proc.stdout)

        compiler = spack_json[0]["compiler"]
        results["compiler"] = f"{compiler['name']} {compiler['version']}"

        arch = spack_json[0]["arch"]
        results["spack_arch"] = (
            f"{arch['platform']}-{arch['platform_os']}-{arch['target']['name']}"
        )

        # Look for MPI
        for dep in spack_json[1:]:
            if dep["name"] in [
                "intel-mpi",
                "intel-oneapi-mpi",
                "openmpi",
                "mpich",
                "cray-mpich",
                "fujitsu-mpi",
                "hpcx-mpi",
            ]:
                results["mpi"] = f"{dep['name']} {dep['version']}"

    except Exception as err:
        logger.error(
            "Failed to confirm Spack install of %s", app_name, exc_info=err
        )

    return results


@cb_in_thread
def cb_spack_install(message):
    """Spack application installation handler"""

    ackid = message.get("ackid", None)
    appid = message.get("app_id", None)
    app_name = message.get("name")
    partition = message.get("partition")
    if not ackid:
        logger.error("Missing ackid in SPACK_INSTALL message")
        return
    try:
        appid_str = _validate_app_id(appid)
    except ValueError as err:
        logger.error("Rejected invalid SPACK_INSTALL app_id: %s", err)
        send_message(
            "ACK",
            {"ackid": ackid, "app_id": appid, "jobid": None, "status": "e"},
        )
        return

    gcs_tgt_out = f"installs/{appid_str}/stdout"
    gcs_tgt_err = f"installs/{appid_str}/stderr"
    logger.info("Starting Spack Install for %s:%s", appid_str, app_name)

    (jobid, outfile, errfile) = _spack_submit_build(
        appid,
        partition,
        app_name,
        message.get("spec", ""),
        message.get("extra_sbatch"),
    )
    if not jobid:
        # There was an error - stdout, stderr in outfile, errfile
        logger.error(
            "Failed to run batch submission for %s:%s", appid_str, app_name
        )
        _upload_log_blobs(
            {
                gcs_tgt_out: outfile,
                gcs_tgt_err: errfile,
            }
        )
        send_message(
            "ACK",
            {"ackid": ackid, "app_id": appid, "jobid": jobid, "status": "e"},
        )
        return
    spack_stdout = outfile.as_posix()
    spack_stderr = errfile.as_posix()
    logger.info("Job Queued")
    send_message(
        "UPDATE",
        {"ackid": ackid, "app_id": appid, "jobid": jobid, "status": "q"},
    )

    state = "PENDING"
    while state in ["PENDING", "CONFIGURING"]:
        time.sleep(30)
        state = _slurm_get_job_state(jobid)
    if state == "RUNNING":
        logger.info("Spack build job running for %s:%s", appid_str, app_name)
        send_message(
            "UPDATE",
            {"ackid": ackid, "app_id": appid, "jobid": jobid, "status": "i"},
        )
    def _upload_install_logs():
        with _open_confined_dir_fd(
            Path("/opt/cluster/installs"), (appid_str,)
        ) as install_fd:
            _upload_log_files(
                {gcs_tgt_out: spack_stdout, gcs_tgt_err: spack_stderr},
                dir_fd=install_fd,
            )

    while state in ["RUNNING"]:
        time.sleep(30)
        state = _slurm_get_job_state(jobid)
        try:
            _upload_install_logs()
        except Exception as err:
            logger.error(
                "Failed to upload log files for %s:%s",
                appid_str,
                app_name,
                exc_info=err,
            )
    logger.info(
        "Job for %s:%s completed with result %s", appid_str, app_name, state
    )
    status = "r" if state in ["COMPLETED", "COMPLETING"] else "e"
    final_update = {"ackid": ackid, "app_id": appid, "status": status}
    if status == "r":
        final_update.update(
            _spack_confirm_install(app_name, spack_stdout, app_id_str=appid_str)
        )
    logger.info(
        "Uploading log files for %s:%s - (state: %s)",
        appid_str,
        app_name,
        final_update["status"],
    )
    try:
        _upload_install_logs()
    except Exception as err:
        logger.error("Failed to upload log files", exc_info=err)
    send_message("ACK", final_update)


def _install_submit_job(app_id, partition, name, **message):
    try:
        app_id_str = _validate_install_inputs(app_id, partition, name)
        (
            install_uid,
            install_gid,
            install_user,
            install_group,
        ) = _resolve_install_identity()
        build_dir = _prepare_install_dir(
            app_id_str, install_uid, install_gid
        )

        outfile = build_dir / "install.out"
        errfile = build_dir / "install.err"

        raw_install_script = message.get("install_script", "")
        if not isinstance(raw_install_script, str) or not raw_install_script:
            return (None, "", "Missing install_script")
        with _open_confined_dir_fd(
            Path("/opt/cluster/installs"), (app_id_str,)
        ) as build_dir_fd:
            install_script = _make_run_script(
                build_dir,
                install_uid,
                install_gid,
                raw_install_script,
                dir_fd=build_dir_fd,
            )
        if not install_script:
            return (None, "", "Job not in recognized format")

        script_body = f"""#!/bin/bash
#SBATCH --partition={partition}
#SBATCH --uid={install_user}
#SBATCH --gid={install_group}
#SBATCH --nodes=1
#SBATCH --job-name=app_{app_id_str}-install
#SBATCH --output={outfile.as_posix()}
#SBATCH --error={errfile.as_posix()}

export HOME={shlex.quote(build_dir.as_posix())}
cd {shlex.quote(build_dir.as_posix())}

{install_script}
"""
    except Exception as err:
        logger.error("Failed to prepare application install job: %s", err)
        return (None, "", str(err))

    # Submit job via stdin with explicit CLI --uid/--gid to prevent TOCTOU
    try:
        proc = _submit_unprivileged_sbatch(
            script_body, build_dir, install_uid, install_gid
        )
        if "Submitted batch job" in proc.stdout:
            jobid = int(proc.stdout.split()[-1])
            return (jobid, outfile, errfile)

        return (None, proc.stdout, proc.stderr)

    except subprocess.CalledProcessError as err:
        logger.error("sbatch exception", exc_info=err)
        return (None, err.stdout, err.stderr)
    except OSError as err:
        logger.error("sbatch execution failed: %s", err)
        return (None, "", str(err))


@cb_in_thread
def cb_install_app(message):
    """Custom application installation handler"""

    ackid = message.get("ackid")
    appid = message.get("app_id")
    app_name = message.get("name")
    partition = message.get("partition")
    response = {"ackid": ackid, "app_id": appid, "status": "e"}
    if not ackid:
        logger.error("Missing ackid in INSTALL_APPLICATION message")
        return
    try:
        appid_str = _validate_app_id(appid)
    except ValueError as err:
        logger.error("Rejected invalid INSTALL_APPLICATION app_id: %s", err)
        send_message("ACK", response)
        return

    gcs_tgt_out = f"installs/{appid_str}/stdout"
    gcs_tgt_err = f"installs/{appid_str}/stderr"

    try:
        _validate_install_inputs(appid, partition, app_name)
    except ValueError as err:
        logger.error("Rejected invalid INSTALL_APPLICATION inputs: %s", err)
        _upload_log_blobs({gcs_tgt_err: str(err)})
        send_message("ACK", response)
        return

    logger.info(
        "Beginning install of custom application %s:%s", appid_str, app_name
    )

    module_name = message.get("module_name", "")
    module_script = message.get("module_script", "")
    if module_name:
        try:
            _resolve_confined_path(
                Path("/opt/cluster/modulefiles"), module_name
            )
            if module_script and not isinstance(module_script, str):
                raise ValueError("module_script must be a string")
        except ValueError as err:
            logger.error("Rejected unsafe module_name %r: %s", module_name, err)
            _upload_log_blobs({gcs_tgt_err: str(err)})
            response["status"] = "e"
            send_message("ACK", response)
            return

    (jobid, outfile, errfile) = _install_submit_job(**message)
    if not jobid:
        # There was an error - stdout, stderr in outfile, errfile
        logger.error("Failed to run batch submission")
        _upload_log_blobs(
            {
                gcs_tgt_out: outfile,
                gcs_tgt_err: errfile,
            }
        )
        response["status"] = "e"
        send_message("ACK", response)
        return
    logger.info("Install job queued for %s:%s", appid_str, app_name)
    response["status"] = "q"
    send_message("UPDATE", response)

    state = "PENDING"
    while state in ["PENDING", "CONFIGURING"]:
        time.sleep(30)
        state = _slurm_get_job_state(jobid)
    if state == "RUNNING":
        logger.info("Install job running for %s:%s", appid_str, app_name)
        response["status"] = "i"
        send_message("UPDATE", response)
    while state in ["RUNNING"]:
        time.sleep(30)
        state = _slurm_get_job_state(jobid)
    logger.info(
        "Install job for %s:%s completed with result %s",
        appid_str,
        app_name,
        state,
    )
    status = "r" if state in ["COMPLETED", "COMPLETING"] else "e"
    response["status"] = status
    if status == "r":
        # Application installed.  Install Module file if appropriate
        if module_name and module_script:
            try:
                module_base = Path("/opt/cluster/modulefiles")
                module_path = _resolve_confined_path(module_base, module_name)
                rel_parts = PurePosixPath(module_name).parts
                with _open_confined_dir_fd(
                    module_base, rel_parts[:-1], create_missing=True
                ) as parent_fd:
                    _write_file_nofollow(
                        module_path,
                        module_script,
                        mode=0o644,
                        dir_fd=parent_fd,
                    )
            except (ValueError, OSError) as err:
                logger.error(
                    "Failed to write modulefile %r: %s", module_name, err
                )
                response["status"] = "e"

    logger.info(
        "Uploading install log files for %s:%s (state: %s)",
        appid_str,
        app_name,
        response["status"],
    )
    try:
        with _open_confined_dir_fd(
            Path("/opt/cluster/installs"), (appid_str,)
        ) as install_fd:
            _upload_log_files(
                {
                    gcs_tgt_out: outfile.as_posix(),
                    gcs_tgt_err: errfile.as_posix(),
                },
                dir_fd=install_fd,
            )
    except Exception as err:
        logger.error("Failed to upload log files", exc_info=err)
    send_message("ACK", response)


def _verify_oslogin_user(login_uid):
    # (username, uid, gid, homedir) = \
    #   _verify_oslogin_user(message['login_uid']):
    # Raises KeyError if login_uid not found in list
    global _OSLOGIN_CACHE
    if login_uid not in _OSLOGIN_CACHE:
        # pylint: disable=line-too-long
        # TODO - wrap in a loop with page Tokens

        req = requests.get(
                GCS_METADATA_BASEURL + "oslogin/users?pagesize=1024",
                headers=GCS_METADATA_HEADERS
                )
        resp = json.loads(req.text)
        _OSLOGIN_CACHE = {}
        for profile in resp["loginProfiles"]:
            uid = profile["name"]
            # TODO: Should also check login authorization
            for acct in profile["posixAccounts"]:
                if acct["primary"] or len(profile["posixAccounts"]) == 1:
                    _OSLOGIN_CACHE[uid] = (
                        acct["username"],
                        int(acct["uid"]),
                        int(acct["gid"]),
                        acct["homeDirectory"],
                    )
                    # Check to see if Homedir exists, and create if not
                    homedir_path = Path(acct["homeDirectory"])
                    if not homedir_path.is_dir():
                        logger.info(
                            "Creating homedir for user %s at %s",
                            acct["username"],
                            acct["homeDirectory"],
                        )
                        try:
                            subprocess.run(
                                ["mkhomedir_helper", acct["username"]],
                                check=True,
                            )
                        except Exception as err:
                            logger.error("Error creating homedir", exc_info=err)

    return _OSLOGIN_CACHE[login_uid]


def _verify_params(message, keys):
    for key in keys:
        if key not in message:
            return False
    return True


def _get_upload_command(target_dir, url):
    if url.startswith("gs://"):
        return f"gcloud storage cp --recursive '{target_dir.as_posix()}' '{url}'"
    if url.startswith("s3://"):
        return f"aws s3 cp --recursive '{target_dir.as_posix()}' '{url}'"

    raise NotImplementedError("Unsupported upload script_url scheme")


def _get_download_command(target_dir, url):
    if url.startswith("gs://"):
        return f"gcloud storage cp --recursive '{url}' '{target_dir.as_posix()}'"
    if url.startswith("s3://"):
        ret = f"""
output=$(aws s3 cp --recursive --dryrun '{url}' '{target_dir.as_posix()}')
if [ -z "$output" ]
then
    aws s3 cp '{url}' '{target_dir.as_posix()}'  # download a file
else
    aws s3 cp --recursive '{url}' '{target_dir.as_posix()}'  # download from folder recursively
fi"""
        return ret

    raise NotImplementedError("Unsupported upload script_url scheme")


def _make_run_script(job_dir, uid, gid, orig_run_script, dir_fd: int):
    text = orig_run_script.strip()
    script_url = urlparse(text)
    if text.startswith("#!"):  # Inline script
        text = text.replace("\r\n", "\n")  # Convert to UNIX line endings
        job_file = job_dir / "job.sh"
        _write_file_nofollow(
            job_file, f"{text}\n", mode=0o755, uid=uid, gid=gid, dir_fd=dir_fd
        )
        # Return just a call to this file to execute it
        return job_file.as_posix()

    if script_url.scheme in ["gs", "http", "https"]:
        recursive_fetch = script_url.path.endswith("/")
        fname = script_url.path.split("/")[-1] if not recursive_fetch else ""
        if script_url.scheme == "gs":
            # 'cp' must be unconditional; only recursion is optional.
            fetch = (
                "gcloud storage cp "
                f"{'--recursive ' if recursive_fetch else ''}"
                f"'{text}' "
                f"'{job_dir.as_posix()}'"
            )
        elif script_url.scheme == "s3":
            fetch = (
                "aws s3 cp "
                f"{'--recursive ' if recursive_fetch else ''}"
                f"'{text}' "
                f"'{job_dir.as_posix()}'"
            )
        elif script_url.scheme in ["http", "https"]:
            if recursive_fetch:
                logger.error("Not Implemented recursive HTTP/HTTPS fetches")
                return None
            fetch = f"curl --silent -O '{text}'"

        # When there is no single fetched file to execute directly -- an
        # archive that was unpacked, or a recursive directory fetch that has
        # no filename at all -- run the shallowest 'run.sh' in the result.
        # Sort on the number of path components (awk -F/ NF), not on string
        # length: './a/b/run.sh' is deeper than './long_directory_name/run.sh'
        # but shorter as a string, so a length sort picks the wrong script.
        # The extracted file may not be executable (zip archives carry no
        # permission bits on some platforms), so chmod before running it.
        run_toplevel_script = (
            "# Find and execute most top-level 'run.sh' we can find\n"
            "toplevel_script=$("
            "find . -maxdepth 3 -name run.sh | "
            "awk -F/ '{print NF, $0}' | "
            "sort -n  | "
            "cut -d' ' -f2- | "
            "head -n1"
            ")\n"
            'if [ -z "$toplevel_script" ]; then\n'
            '  echo "No run.sh found in the fetched job files" >&2\n'
            "  exit 1\n"
            "fi\n"
            'chmod 755 "$toplevel_script"\n'
            '"$toplevel_script"'
        )

        # Defaults cover the recursive/directory case (fname == ""), where no
        # single file is fetched: nothing to chmod, run the discovered run.sh.
        extract = ""
        execute = run_toplevel_script
        if fname:
            extract = f"chmod 755 {fname}"
            execute = f"./{fname}"
            archive = False
            file_path = Path(fname)
            if file_path.suffixes in [
                [".tar", ".gz"],
                [".tar", ".xz"],
                [".tar", ".bz2"],
            ]:
                extract = f"tar xfa {file_path.name}"
                archive = True
            if file_path.suffixes in [[".zip"]]:
                extract = f"unzip {file_path.name}"
                archive = True
            if archive:
                execute = run_toplevel_script
        return f"""
{fetch}
{extract}
{execute}
"""

    logger.error("Job Script not in a recognized format")
    return None


def _submit_job(
    uid,
    gid,
    job_dir,
    job_id,
    partition,
    num_nodes,
    run_script,
    *unused_args,
    **kwargs,
):
    """Returns (slurm_jobid, scriptFile, outfile, errfile)"""
    outfile = job_dir / "job.out"
    errfile = job_dir / "job.err"

    # TODO: Add things like ranksPerNode, threadsPerRank, wall time
    nranks = num_nodes
    extra_sbatch = ""

    is_container_job = kwargs.get("is_container_job", False)

    if is_container_job:
        logger.debug("Applying container-specific SBATCH configuration.")
        extra_sbatch += f"#SBATCH --cpus-per-task={kwargs['ranksPerNode']}\n"
    else:
        if "ranksPerNode" in kwargs:
            extra_sbatch += f"#SBATCH --ntasks-per-node={kwargs['ranksPerNode']}\n"
            nranks = num_nodes * kwargs["ranksPerNode"]
        if "threadsPerRank" in kwargs:
            extra_sbatch += f"#SBATCH --cpus-per-task={kwargs['threadsPerRank']}\n"

    if "wall_limit" in kwargs:
        extra_sbatch += f"#SBATCH --time={kwargs['wall_limit']}\n"
    if "gpus_per_node" in kwargs:
        extra_sbatch += f"#SBATCH --gpus={kwargs['gpus_per_node']}\n"

    # Container-specific settings
    if is_container_job:
        logger.debug("Applying container SBATCH lines because is_container_job=True")

        for field in (
            "container_image_uri",
            "container_mounts",
            "container_envvars",
            "container_workdir",
        ):
            val = kwargs.get(field)
            if val is not None and (
                not isinstance(val, str)
                or any(ch.isspace() or ch == "\x00" for ch in val)
            ):
                logger.error("Invalid container field %s: %r", field, val)
                return (None, None, "", f"Invalid {field}")

        if "container_image_uri" in kwargs:
            # Never embed controller service-account tokens into submit.sh.
            # Compute nodes authenticate to Artifact Registry at pull time via
            # Enroot's dynamic credentials using the minimal compute SA.
            extra_sbatch += (
                f"#SBATCH --container-image=docker://{kwargs['container_image_uri']}\n"
            )

        if "container_mounts" in kwargs:
            extra_sbatch += f"#SBATCH --container-mounts={kwargs['container_mounts']}\n"

        if "container_envvars" in kwargs:
            extra_sbatch += f"#SBATCH --container-env={kwargs['container_envvars']}\n"

        if "container_workdir" in kwargs:
            extra_sbatch += f"#SBATCH --container-workdir={kwargs['container_workdir']}\n"

        # Booleans: set them explicitly if present, else skip
        if kwargs.get("container_writable", True):
            extra_sbatch += "#SBATCH --container-writable\n"
        else:
            extra_sbatch += "#SBATCH --container-readonly\n"

        if kwargs.get("container_use_entrypoint", False):
            extra_sbatch += "#SBATCH --container-entrypoint\n"
        else:
            extra_sbatch += "#SBATCH --no-container-entrypoint\n"

        if kwargs.get("container_remap_root", True):
            extra_sbatch += "#SBATCH --container-remap-root\n"
        else:
            extra_sbatch += "#SBATCH --no-container-remap-root\n"

        if kwargs.get("container_mount_home", True):
            extra_sbatch += "#SBATCH --container-mount-home\n"
        else:
            extra_sbatch += "#SBATCH --no-container-mount-home\n"
    else:
        logger.debug("Skipping container SBATCH lines because is_container_job=False or not present.")

    # Download input data, if specified
    download_command = ""
    upload_results = ""
    if kwargs.get("input_data", ""):
        download_command += _get_download_command(job_dir, kwargs["input_data"])
    if kwargs.get("result_data", ""):
        upload_results += _get_upload_command(job_dir, kwargs["result_data"])

    script = job_dir / "submit.sh"
    try:
        with _open_confined_dir_fd(
            job_dir.parent.parent, ("jobs", _validate_app_id(job_id))
        ) as job_dir_fd:
            run_script = _make_run_script(
                job_dir, uid, gid, run_script, dir_fd=job_dir_fd
            )
            if not run_script:
                return (None, None, run_script, "Job not in recognized format")

            # Convert numbers into strings for sbatch
            u_name = pwd.getpwuid(uid).pw_name
            u_grname = grp.getgrgid(gid).gr_name
            spack_setup_line = ""
            if not is_container_job:
                spack_setup_line = f". {spack_path}/share/spack/setup-env.sh"

            script_content = f"""#!/bin/bash
#SBATCH --partition={partition}
#SBATCH --get-user-env
#SBATCH --uid={u_name}
#SBATCH --gid={u_grname}
#SBATCH --nodes={num_nodes}
#SBATCH --ntasks={1 if is_container_job else nranks}
#SBATCH --job-name=job_{job_id}
#SBATCH --output={outfile.as_posix()}
#SBATCH --error={errfile.as_posix()}
{extra_sbatch}

# Terminate on any script errors
set -e

cd {job_dir.as_posix()}

{spack_setup_line}
{kwargs.get('load_command', '')}

{download_command}

{run_script}
result=$?

{upload_results}

exit $result
"""
            _write_file_nofollow(
                script,
                script_content,
                mode=0o644,
                uid=uid,
                gid=gid,
                dir_fd=job_dir_fd,
            )
    except (OSError, ValueError) as err:
        logger.error("Failed to write submit script %s: %s", script, err)
        return (None, None, "", str(err))
    # Submit job over stdin with explicit CLI --uid/--gid so script #SBATCH
    # lines can never override the authenticated user and sbatch never re-opens
    # submit.sh by path as root.
    try:
        proc = _submit_unprivileged_sbatch(script_content, job_dir, uid, gid)
        if "Submitted batch job" in proc.stdout:
            jobid = int(proc.stdout.split()[-1])
            return (jobid, script, outfile, errfile)

        return (None, script, proc.stdout, proc.stderr)

    except subprocess.CalledProcessError as err:
        logger.error("sbatch exception", exc_info=err)
        return (None, script, err.stdout, err.stderr)
    except OSError as err:
        logger.error("sbatch execution failed: %s", err)
        return (None, script, "", str(err))


@cb_in_thread
def cb_run_job(message, **kwargs):
    """Handler for job submission and monitoring"""
    if not "ackid" in message:
        logger.error(
            "Refusing RUN_JOB message without ackid (message was %s)",
            message,
        )
        return
    ackid = message["ackid"]
    response = {"ackid": ackid}

    if not _verify_params(
        message, ["job_id", "login_uid", "run_script", "num_nodes", "partition"]
    ):
        logger.error("NOT STARTING JOB.  Missing required field(s)")
        response["status"] = "e"
        response["message"] = "Missing Key Info"
        send_message("ACK", response)
        return

    jobid = message["job_id"]
    response["job_id"] = jobid

    logger.info("Starting job %s:%s", jobid, message)

    try:
        jobid_str = _validate_app_id(jobid)
    except ValueError as err:
        logger.error("Rejected invalid RUN_JOB job_id %r: %s", jobid, err)
        response["status"] = "e"
        response["message"] = str(err)
        send_message("ACK", response)
        return

    if int(message["login_uid"]) == 0:
        (username, uid, gid, homedir) = ("root", 0, 0, "/home/root_jobs")
    else:
        try:
            (username, uid, gid, homedir) = _verify_oslogin_user(
                message["login_uid"]
            )
        except KeyError:
            logger.error(
                "User UID %s not OS-Login allowed", message["login_uid"]
            )
            response["status"] = "e"
            response["message"] = (
                f"User (login_uid={message['login_uid']}) is not allowed to "
                "submit jobs to this cluster; grant roles/compute.osLogin or "
                "roles/compute.osAdminLogin on the cluster project."
            )
            try:
                _upload_log_blobs(
                    {f"jobs/{jobid_str}/stderr": response["message"]}
                )
            except Exception as upload_err:
                logger.error(
                    "Failed to upload error log for job %s",
                    jobid_str,
                    exc_info=upload_err,
                )
            send_message("ACK", response)
            return

    try:
        job_dir = _prepare_job_dir(homedir, jobid_str, uid, gid)
    except (ValueError, OSError) as err:
        logger.error(
            "Failed to prepare job directory for job %s: %s", jobid_str, err
        )
        response["status"] = "e"
        response["message"] = str(err)
        try:
            _upload_log_blobs({f"jobs/{jobid_str}/stderr": response["message"]})
        except Exception as upload_err:
            logger.error(
                "Failed to upload error log for job %s",
                jobid_str,
                exc_info=upload_err,
            )
        send_message("ACK", response)
        return

    (slurm_jobid, script_path, outfile, errfile) = _submit_job(
        uid=uid, gid=gid, job_dir=job_dir, **message
    )
    if not slurm_jobid:
        # There was an error - stdout, stderr in outfile, errfile
        logger.error("Failed to run batch submission")
        blobs = {
            f"jobs/{jobid_str}/stdout": outfile,
            f"jobs/{jobid_str}/stderr": errfile,
        }
        if script_path is not None:
            try:
                with _open_confined_dir_fd(
                    Path(homedir), ("jobs", jobid_str)
                ) as job_fd:
                    blobs[f"jobs/{jobid_str}/{script_path.name}"] = (
                        _read_file_nofollow(script_path, dir_fd=job_fd)
                    )
            except (OSError, ValueError) as err:
                logger.warning(
                    "Skipping unreadable submit script %s: %s", script_path, err
                )
        _upload_log_blobs(blobs)
        response["status"] = "e"
        send_message("ACK", response)
        return
    logger.info("Job %s queued as slurm job %s", jobid, slurm_jobid)
    response["status"] = "q"
    response["slurm_job_id"] = slurm_jobid
    send_message("UPDATE", response)

    state = "PENDING"
    while state in ["PENDING", "CONFIGURING"]:
        time.sleep(30)
        state = _slurm_get_job_state(slurm_jobid)

    if state == "RUNNING":
        logger.info("Job %s running as slurm job %s", jobid, slurm_jobid)
        response["status"] = "r"
        send_message("UPDATE", response)

    while state in ["RUNNING"]:
        time.sleep(30)
        state = _slurm_get_job_state(slurm_jobid)

    logger.info(
        "Job %s (slurm %s) completed with result %s", jobid, slurm_jobid, state
    )
    status = "c" if state in ["COMPLETED", "COMPLETING"] else "e"
    response["status"] = "u"
    send_message("UPDATE", response)

    try:
        slurm_job_info = _slurm_get_job_info(slurm_jobid)
        response["job_runtime"] = (
            slurm_job_info["end_time"]["number"] - slurm_job_info["start_time"]["number"]
        )
    except KeyError:
        logger.warning(
            "Job data from SLURM did not include start time and end time"
        )
    except Exception as E:
        logger.error("Unexpected error: %s", E)

    kpi = job_dir / "kpi.json"
    try:
        with _open_confined_dir_fd(
            Path(homedir), ("jobs", jobid_str)
        ) as job_fd:
            kpi_raw = _read_file_nofollow(kpi, dir_fd=job_fd, binary=True)
    except FileNotFoundError:
        kpi_raw = None
    except (OSError, ValueError) as err:
        logger.warning("Skipping unreadable kpi.json at %s: %s", kpi, err)
        kpi_raw = None
    if kpi_raw is not None:
        try:
            kpi_info = json.loads(kpi_raw)
            if isinstance(kpi_info, dict):
                unit = kpi_info.get("result_unit")
                if isinstance(unit, str):
                    response["result_unit"] = unit[:20]
                val = kpi_info.get("result_value")
                if val is not None and not isinstance(val, bool):
                    val_f = float(val)
                    if math.isfinite(val_f):
                        response["result_value"] = val_f
        except Exception as err:
            logger.warning("Failed to parse kpi.json at %s: %s", kpi, err)

    logger.info("Uploading log files for %s", jobid_str)
    try:
        with _open_confined_dir_fd(
            Path(homedir), ("jobs", jobid_str)
        ) as job_fd:
            _upload_log_files(
                {
                    f"jobs/{jobid_str}/{script_path.name}": script_path.as_posix(),
                    f"jobs/{jobid_str}/stdout": Path(job_dir / "job.out").as_posix(),
                    f"jobs/{jobid_str}/stderr": Path(job_dir / "job.err").as_posix(),
                },
                dir_fd=job_fd,
            )
    except Exception as err:
        logger.error("Failed to upload log files", exc_info=err)

    response["status"] = status
    send_message("ACK", response)

    cleanup_choice = message.get(
        "cleanup_choice", kwargs.get("cleanup_choice", "n")
    )
    if cleanup_choice in [
        "a",
        "s" if status == "c" else "e",
    ]:
        # Remove job dir without following any symlinks along ~/jobs/<id>
        try:
            with _open_confined_dir_fd(Path(homedir), ("jobs",)) as jobs_fd:
                _rmtree_dir_fd(jobs_fd, jobid_str)
        except (OSError, ValueError) as err:
            logger.warning("Failed to clean up job dir %s: %s", job_dir, err)


@cb_in_thread
def cb_register_user_gcs(message, **kwargs):
    """Handle registration of user GCS credentials"""
    if not "ackid" in message:
        logger.error(
            "Refusing REGISTER_USER_GCS message without ackid (message was %s)",
            message,
        )
        return
    ackid = message["ackid"]
    response = {"ackid": ackid}

    logger.info("Starting REGISTER_USER_GCS: %s", message)

    try:
        (username, unused_uid, unused_gid, unused_homedir) = (
            _verify_oslogin_user(message["login_uid"])
        )
    except KeyError:
        logger.error(
            "User with uid=%s not OS-Login enabled", message["login_uid"]
        )
        response["status"] = "User does not have OS-Login permissions"
        response[
            "message"
        ] = "User is not allowed to submit jobs to this cluster"
        send_message("ACK", response)
        return

    try:
        response["status"] = "Configuring gcloud"
        send_message("UPDATE", response)

        # Drive the interactive gcloud user-login OAuth flow. The credentials
        # are stored in the user's gcloud configuration and are shared with
        # 'gcloud storage', so the user's jobs can access their private
        # buckets. gcloud's default login scopes include cloud-platform, which
        # covers the storage read/write access these jobs need.
        with pexpect.spawn(
            "sudo",
            args=[
                "-u",
                username,
                "gcloud",
                "auth",
                "login",
                "--no-launch-browser",
            ],
        ) as child:
            # The consent URL is emitted on its own line; match it directly
            # rather than relying on the surrounding prose or blank-line
            # layout, which varies between gcloud releases.
            child.expect(r"https://\S+")
            url = child.after.decode("utf-8").strip()
            response["status"] = "Waiting For User Auth"
            response["verify_url"] = url

            # Set up wait signal
            my_verify_key = None

            def my_callback(message):
                nonlocal my_verify_key
                my_verify_key = message.get("verify_key", None)

            _c2_ackMap[ackid] = my_callback

            send_message("UPDATE", response)
            response.pop("verify_url")

            # Wait for user to auth
            attempts = 0
            while not my_verify_key:
                time.sleep(2)
                attempts += 1
                if attempts > 150:  # 300 seconds
                    logger.error("Wait timed out - 5 minutes passed!")
                    response["status"] = "Wait timed out - 5 minutes passed!"
                    send_message("ACK", response)
                    child.terminate(force=True)
                    _c2_ackMap.pop(ackid)
                    return

            # Remove our callback, now that we have our verify key
            _c2_ackMap.pop(ackid)

            child.expect("enter the verification code provided in your browser")
            child.sendline(my_verify_key)
            child.expect(pexpect.EOF)
            child.wait()
            child.close()
            response["exit_status"] = child.exitstatus
            response["status"] = (
                "Success" if child.exitstatus == 0 else "Failure"
            )
            send_message("ACK", response)

    except Exception as err:
        logger.error("Failed to configure User's GCS creds.", exc_info=err)
        send_message("ACK", response)


#  Other Callbacks


def cb_ping(message):
    """PING responder"""

    if "id" in message:
        pid = message["id"]
        logger.info("Received PING with id %s. Sending PONG", pid)
        send_message("PONG", {"id": pid})
    else:
        logger.info("Received anonymous PING: %s", message)


def cb_pong(message):
    """PONG receiver"""
    if "id" in message:
        pid = message["id"]
        logger.info("Received PONG with id %s", pid)
    else:
        logger.info("Received anonymous PONG: %s", message)


def cb_ack(message):
    """ACK handler"""
    ackid = message.get("ackid", None)
    logger.info("Received ACK to message %s", ackid)
    try:
        ack_callback = _c2_ackMap.pop(ackid)
        logger.info("Calling final callback for ACK id %s", ackid)
        ack_callback(message)
    except KeyError:
        pass


def cb_update(message):
    """UPDATE handler"""
    ackid = message.get("ackid", None)
    logger.info("Received UPDATE to message %s", ackid)
    try:
        update_callback = _c2_ackMap[ackid]
        logger.info("Calling callback for UPDATE to %s", ackid)
        update_callback(message)
    except KeyError:
        logger.warning("No registered Update Callback for id %s", ackid)


callback_map = {
    "ACK": cb_ack,
    "PING": cb_ping,
    "PONG": cb_pong,
    "SYNC": cb_sync,
    "UPDATE": cb_update,
    "SPACK_INSTALL": cb_spack_install,
    "INSTALL_APPLICATION": cb_install_app,
    "RUN_JOB": cb_run_job,
    "REGISTER_USER_GCS": cb_register_user_gcs,
}


def callback_handler(message):
    """Handle callbacks from pubsub api

    This routine provides an entrypoint for the pubsub api and will call the
    appropriate real callback function based on the message `command` value.
    """

    # Avoid filling log with messages during normal operation
    # Do it this way using isEnabledFor avoids the (possible expensive) repr
    if logger.isEnabledFor(logging.DEBUG):
        logger.debug("Received message: %s", repr(message.data))
    target = message.attributes.get("target")
    if target != source_id:
        logger.warning(
            "Discarding message with unexpected target %r (expected %r)",
            target,
            source_id,
        )
        message.ack()
        return
    cmd = message.attributes.get("command", None)
    if cmd in callback_map:
        try:
            payload = json.loads(message.data)
        except (ValueError, TypeError) as err:
            logger.warning("Discarding malformed JSON payload: %s", err)
            message.ack()
            return
        if not isinstance(payload, dict):
            logger.warning("Discarding non-object JSON payload")
            message.ack()
            return
        callback_map[cmd](payload)
    else:
        if cmd:
            logger.warning(
                "Unknown command %s received in message, discarding", cmd
            )
        else:
            logger.warning("No Command attribute in the message, discarding")
    message.ack()


if __name__ == "__main__":

    streaming_pull_future = subscriber.subscribe(
        config["subscription_path"], callback=callback_handler
    )
    logger.info("Listening for messages on %s", config["subscription_path"])

    send_message(
        "CLUSTER_STATUS",
        {
            "message": "Cluster C2 Daemon started",
            # Mark the cluster as now running
            "status": "r",
        },
    )

    # Wrap subscriber in a 'with' block to automatically call close() when done.
    with subscriber:
        try:
            # When `timeout` is not set, result() will block indefinitely,
            # unless an exception is encountered first.
            while EXIT_CODE == 0:
                try:
                    streaming_pull_future.result(timeout=10)
                except concurrent.futures.TimeoutError:
                    pass
            logger.info("Terminating with exit code %d", EXIT_CODE)

        except Exception as pull_err:
            logger.error(
                "Streaming Pull Received exception. Shutting down.",
                exc_info=pull_err,
            )
            EXIT_CODE = 1

        streaming_pull_future.cancel()  # Trigger the shutdown.
        # streaming_pull_future.result()  # Wait for finish

    thread_pool.shutdown(wait=True)

    send_message(
        "CLUSTER_STATUS",
        {
            "message": "Cluster C2 Daemon stopping",
        },
    )

    sys.exit(EXIT_CODE)
