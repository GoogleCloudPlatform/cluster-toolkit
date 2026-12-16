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

"""Commonly used utility routines"""

import copy
import datetime
import json
import logging
import os
import posixpath
import re
import secrets
import shlex
import socket
import subprocess
from pathlib import Path
import shutil

import yaml

logger = logging.getLogger(__name__)

# TODO = Make some form of global config file
g_baseDir = Path(__file__).resolve().parent.parent.parent.parent
g_config = {"baseDir": g_baseDir, "server": {}, "loaded": False}


def load_config(config_file=g_baseDir / "configuration.yaml", access_key=None):
    def _pathify(var):
        if var in g_config:
            if not isinstance(g_config[var], Path):
                g_config[var] = Path(g_config[var])

    if not g_config["loaded"]:

        with config_file.open("r") as f:
            g_config.update(yaml.safe_load(f)["config"])

        # Convert certain entries to appropriate types
        _pathify("baseDir")

        if access_key:
            g_config["server"]["access_key"] = access_key
        elif "C398_API_AUTHENTICATION_TOKEN" in os.environ:
            g_config["server"]["access_key"] = os.environ[
                "C398_API_AUTHENTICATION_TOKEN"
            ]

        g_config["loaded"] = True

    if access_key and (
        ("access_key" not in g_config["server"])
        or (access_key != g_config["server"]["access_key"])
    ):
        cfg = copy.deepcopy(g_config)
        cfg["server"]["access_key"] = access_key
        return cfg

    return g_config


# A Spack directory is a plain absolute path on the cluster nodes.
_SPACK_DIR_RE = re.compile(r"/[A-Za-z0-9._/-]+")


def validate_spack_dir(path):
    """Return an error string if path is not a valid Spack directory, else None."""
    if (
        not isinstance(path, str)
        or not _SPACK_DIR_RE.fullmatch(path)
        or ".." in path.split("/")
    ):
        return (
            "Spack directory must be an absolute path containing only "
            "letters, digits, '.', '_', '-' and '/', with no '..' components."
        )
    return None


# Every blueprint OFE writes starts with a "buckets" group that creates the
# resource's own Cloud Storage bucket, holding the Terraform state of its
# other groups (each under the group's name). The buckets group's own state is
# local, in the deployment folder (gcluster keeps it across `create -w`):
# state cannot live in a bucket its own group creates. deploy_deployment
# keeps a copy of it in the bucket (BUCKETS_STATE_COPY) and restores a lost
# local copy from there. Terraform creates the bucket before any group that
# uses it; destroy_deployment destroys the other groups first and the bucket
# only once they all succeeded, with what is left in it (force_destroy).
# gcluster must not create the state bucket itself, or the buckets group
# would find it already there: run_gcluster sets GHPC_SKIP_BUCKET_CREATION.
BUCKETS_GROUP = "buckets"
BUCKETS_STATE_COPY = f"{BUCKETS_GROUP}/terraform.tfstate"
_BUCKET_MODULE = "modules/file-system/cloud-storage-bucket"


def new_bucket_base(name):
    """The start of a resource's bucket name: "ofe-", its name, cleaned and
    cut to 40 characters, and 8 random hex digits, so its bucket is told
    apart from those of every other resource and front end. Bucket names may
    not contain "google"; with a suffix of up to 9 characters the name stays
    within the 63 allowed."""
    clean = re.sub(r"[^a-z0-9]+", "-", name.lower())
    # Until none is left: removing one can join its neighbours into another
    # ("googooglegle").
    while re.search(r"g[o0]{2}g[l1]e", clean):
        clean = re.sub(r"g[o0]{2}g[l1]e", "-", clean)
    clean = re.sub(r"-+", "-", clean).strip("-")[:40].strip("-")
    return f"ofe-{clean}-{secrets.token_hex(4)}" if clean else (
        f"ofe-{secrets.token_hex(4)}")


def state_bucket_name(base):
    return f"{base}-tfstate"


def resource_buckets_group(state_bucket):
    """The buckets deployment group (see BUCKETS_GROUP) for a resource's
    blueprint: its versioned state bucket."""
    return {"group": BUCKETS_GROUP, "modules": [{
        "id": "state_bucket",
        "source": _BUCKET_MODULE,
        "settings": {
            # Exactly this name: the state backends name it in the blueprint.
            "name_prefix": state_bucket,
            "use_deployment_name_in_bucket_name": False,
            "random_suffix": False,
            "force_destroy": True,
            "enable_versioning": True,
        },
    }]}


def state_backend(state_bucket, group):
    """The terraform_backend of a resource's Terraform group: its state
    bucket, under the group's name."""
    return {"type": "gcs",
            "configuration": {"bucket": state_bucket, "prefix": group}}


def state_bucket_exists(bucket, credentials_file):
    """Whether a resource's state bucket exists. If it does not, the
    buckets group never created it, so no other group can have run and
    there is nothing to destroy."""
    # Imported here so this module stays importable without the Cloud
    # client libraries, which the Django-free tests rely on.
    from google.api_core.exceptions import NotFound  # pylint: disable=import-outside-toplevel

    try:
        _gcs_client(str(credentials_file)).get_bucket(bucket)
    except NotFound:
        return False
    return True


def deploy_deployment(base_dir, deployment, state_bucket, credentials_file):
    """`gcluster deploy` a resource's deployment (after `gcluster create`).

    The buckets group's local state is restored from its copy in the state
    bucket if it was lost (otherwise the group would try to create the
    bucket again, and fail), and copied there again afterwards, even if a
    later group failed.
    """
    deployment_dir = Path(base_dir) / deployment
    restore_buckets_state(base_dir, deployment_dir, state_bucket,
                          credentials_file)
    try:
        run_gcluster(base_dir, "deploy", deployment, "--auto-approve",
                     credentials_file=credentials_file)
    finally:
        save_buckets_state(base_dir, deployment_dir, state_bucket,
                           credentials_file)


def destroy_deployment(base_dir, deployment, state_bucket, credentials_file):
    """`gcluster destroy` a resource's deployment, its buckets last.

    The buckets group is destroyed only once every other group has been:
    gcluster goes on to the remaining groups after one fails, and deleting
    the state bucket then would lose the state of what is left.

    If the state bucket was never created, no group that keeps its state
    there can have run, so only the buckets group (local state) is
    destroyed, in case a failed attempt left anything. A state bucket the
    buckets group created that no longer exists has taken the resource's
    state with it: that is an error, not "nothing to destroy", as the
    resources it recorded may still exist.
    """
    deployment_dir = Path(base_dir) / deployment
    if state_bucket and state_bucket_exists(state_bucket, credentials_file):
        restore_buckets_state(base_dir, deployment_dir, state_bucket,
                              credentials_file)
        run_gcluster(base_dir, "destroy", deployment, "--skip", BUCKETS_GROUP,
                     "--auto-approve", credentials_file=credentials_file)
        run_gcluster(base_dir, "destroy", deployment, "--only", BUCKETS_GROUP,
                     "--auto-approve", credentials_file=credentials_file)
        return
    if _bucket_in_local_state(deployment_dir, state_bucket):
        message = (
            f"The state bucket {state_bucket} was created with this "
            f"deployment but no longer exists, so OFE has lost the "
            f"Terraform state of {deployment} and cannot destroy it. A "
            f"bucket deleted in the last 7 days can be restored from soft "
            f"delete, with its objects (see \"A resource's state bucket was "
            f"deleted\" in docs/admin_guide.md); then Destroy again. "
            f"Otherwise delete its resources in the Google Cloud console."
        )
        note_in_log(base_dir, message)
        raise RuntimeError(message)
    if deployment_dir.is_dir():
        run_gcluster(base_dir, "destroy", deployment, "--only", BUCKETS_GROUP,
                     "--auto-approve", credentials_file=credentials_file)


def save_buckets_state(base_dir, deployment_dir, bucket, credentials_file):
    """Copy the buckets group's local state into the state bucket it
    created (BUCKETS_STATE_COPY). Best effort: a failure is logged and
    noted, never raised, as the local copy is still there."""
    state_file = Path(deployment_dir) / BUCKETS_GROUP / "terraform.tfstate"
    if not bucket or not _bucket_in_local_state(deployment_dir, bucket):
        return
    try:
        _gcs_client(str(credentials_file)).bucket(bucket).blob(
            BUCKETS_STATE_COPY).upload_from_filename(str(state_file))
    except Exception as err:  # pylint: disable=broad-except
        logger.warning("Could not copy %s to gs://%s/%s: %s", state_file,
                       bucket, BUCKETS_STATE_COPY, err)
        note_in_log(base_dir, (
            f"Could not copy the buckets group's state to "
            f"gs://{bucket}/{BUCKETS_STATE_COPY} ({err}); it is only in "
            f"{state_file}."))


def restore_buckets_state(base_dir, deployment_dir, bucket, credentials_file):
    """Restore the buckets group's local state from its copy in the state
    bucket, if the local state does not record the bucket (it was lost:
    a rebuilt server, or a failed `gcluster create -w`)."""
    if not bucket or _bucket_in_local_state(deployment_dir, bucket):
        return
    state_file = Path(deployment_dir) / BUCKETS_GROUP / "terraform.tfstate"
    # Imported here so this module stays importable without the Cloud
    # client libraries, which the Django-free tests rely on.
    from google.api_core.exceptions import NotFound  # pylint: disable=import-outside-toplevel

    state_file.parent.mkdir(parents=True, exist_ok=True)
    download = state_file.with_name(state_file.name + ".restoring")
    try:
        _gcs_client(str(credentials_file)).bucket(bucket).blob(
            BUCKETS_STATE_COPY).download_to_filename(str(download))
    except NotFound:
        # No copy (or no bucket): leave the local state as it is.
        download.unlink(missing_ok=True)
        return
    download.replace(state_file)
    if _bucket_in_local_state(deployment_dir, bucket):
        note_in_log(base_dir, (
            f"Restored the buckets group's lost local state from "
            f"gs://{bucket}/{BUCKETS_STATE_COPY}."))


def _bucket_in_local_state(deployment_dir, bucket):
    """Whether the buckets group's local state records the bucket."""
    state_file = Path(deployment_dir) / BUCKETS_GROUP / "terraform.tfstate"
    try:
        state = json.loads(state_file.read_text(encoding="utf-8"))
    except (OSError, ValueError):
        return False
    return any(
        instance.get("attributes", {}).get("name") == bucket
        for resource in state.get("resources", [])
        if resource.get("type") == "google_storage_bucket"
        for instance in resource.get("instances", [])
    )


def _parse_tfvars(filename):
    res = {}
    with open(filename, "r", encoding="utf-8") as fp:
        lines = list(fp)

    lnum = 0
    multi_line_terminator = None

    current_key = None
    current_value = None
    while lnum < len(lines):
        line = lines[lnum]
        lnum += 1
        if multi_line_terminator:
            if line.startswith(multi_line_terminator):
                multi_line_terminator = None
                res[current_key] = current_value
            else:
                current_value += line
        else:
            line = line.strip()
            if line.startswith("#"):
                continue
            line = line.split("=", maxsplit=1)
            if len(line) != 2:
                # Not sure what to do when it's not x=y... skip?
                continue
            (current_key, current_value) = [x.strip() for x in line]

            if current_value.startswith("<<"):
                multi_line_terminator = current_value[2:]
                current_value = ""
                continue

            res[current_key] = current_value.strip(' " " ')

    return res


def load_cluster_info(args):
    load_config(access_key=args.access_key)
    args.cluster_dir = g_baseDir / "clusters" / f"cluster_{args.cluster_id}"
    if not args.cluster_dir.is_dir():
        raise FileExistsError(f"Cluster ID {args.cluster_id} does not exist")

    if "cloud" not in args:
        for c in ["google"]:
            d = args.cluster_dir / "terraform" / c
            if d.is_dir():
                args.cloud = c
                break
        else:
            raise FileExistsError(
                "Unable to determine cloud type of cluster dir "
                f"{args.cluster_dir.as_posix()}"
            )

    # NOTE: this function has no caller, and the layout it expects
    # (<cluster_dir>/terraform/<cloud>) is not the one ClusterInfo produces.
    # It reads state from the backend only because the local state file no
    # longer exists; the layout mismatch is deliberately left alone.
    state = get_terraform_state(args.cluster_dir / "terraform" / args.cloud)
    args.cluster_ip = state["outputs"]["ManagementPublicIP"]["value"]
    args.cluster_name = state["outputs"]["cluster_id"]["value"]
    args.tf_state = state

    args.cluster_vars = _parse_tfvars(
        args.cluster_dir / "terraform" / args.cloud / "terraform.tfvars"
    )


def rsync_dir(
    source_dir,
    target_dir,
    args,
    log_dir,
    log_name="rsync_log",
    source_is_remote=False,
    rsync_opts=None,
):
    """
    Requires 'args.cluster_dir' and 'args.cluster_ip'
    """

    rsync_opts = rsync_opts if rsync_opts else []

    ssh_key = args.cluster_dir / ".ssh" / "id_rsa"
    ssh_args = f"ssh -i {ssh_key.as_posix()}"

    remote_str = f"citc@{args.cluster_ip}:"

    src_dir = (
        f'{(remote_str if source_is_remote else "")}{source_dir.as_posix()}/'
    )
    tgt_dir = (
        f'{(remote_str if not source_is_remote else "")}{target_dir.as_posix()}'
    )

    rsync_cmd = ["rsync", "-az", "--copy-unsafe-links", "-e", ssh_args]
    rsync_cmd.extend(rsync_opts)
    rsync_cmd.extend([src_dir, tgt_dir])

    new_env = os.environ.copy()
    # Don't have terraform try to reuse any existing SSH agent
    # It has its own keys
    if "SSH_AUTH_SOCK" in new_env:
        del new_env["SSH_AUTH_SOCK"]

    try:
        subprocess.run(
            rsync_cmd,
            env=new_env,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            check=True,
        )
    except subprocess.CalledProcessError as cpe:
        if cpe.stdout:
            with open(log_dir / f"{log_name}.stdout", "wb") as log_out:
                log_out.write(cpe.stdout)
        if cpe.stderr:
            with open(log_dir / f"{log_name}.stderr", "wb") as log_err:
                log_err.write(cpe.stderr)
        raise


def _terraform_env(extra_env=None):
    """Build the environment for a terraform invocation."""
    new_env = os.environ.copy()
    # Don't have terraform try to reuse any existing SSH agent
    # It has its own keys
    if "SSH_AUTH_SOCK" in new_env:
        del new_env["SSH_AUTH_SOCK"]
    new_env.update(extra_env if extra_env else {})
    return new_env


def get_terraform_state(target_dir, extra_env=None):
    """Return the Terraform state document for a working directory.

    Uses `terraform state pull`, because with a GCS backend there is no local
    terraform.tfstate; the output is the same raw state document.

    This contacts the backend, so `extra_env` must carry
    GOOGLE_APPLICATION_CREDENTIALS for the resource's provisioning credential.
    """
    result = subprocess.run(
        ["terraform", "state", "pull"],
        cwd=target_dir,
        env=_terraform_env(extra_env),
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        check=True,
    )
    try:
        return json.loads(result.stdout)
    except json.JSONDecodeError as err:
        raise RuntimeError(
            f"Could not parse Terraform state pulled from {target_dir}: {err}"
        ) from err


# With the GCS backend a second operation on one resource finds the state lock
# held, and Terraform's default -lock-timeout of 0 makes it fail at once
# instead of waiting for the first. A cluster create or destroy can hold the lock for 20-40 minutes, so a
# shorter wait would still fail behind one.
TERRAFORM_LOCK_TIMEOUT = "45m"


class TerraformStateLockError(subprocess.CalledProcessError):
    """A resource's Terraform state lock could not be taken.

    Raised before Terraform runs when the lock is provably stale, and after
    Terraform gives up waiting for a lock. It is a CalledProcessError so that
    callers handle it exactly as any other failed Terraform run; the message
    is also carried in `stderr`, which those callers log.
    """

    def __init__(self, cmd, message, returncode=1):
        super().__init__(returncode, cmd, stderr=message.encode("utf-8"))
        self.message = message

    def __str__(self):
        return self.message


def _gcs_backend_config(target_dir):
    """Return (bucket, prefix) of an initialised directory's GCS backend.

    `terraform init` records the backend in .terraform/terraform.tfstate,
    whether it came from a written backend.tf or from the main.tf the Cluster
    Toolkit generates. Returns None if there is no such file or the backend
    is not GCS.
    """
    marker = Path(target_dir) / ".terraform" / "terraform.tfstate"
    try:
        backend = json.loads(marker.read_text()).get("backend") or {}
    except FileNotFoundError:
        return None
    if backend.get("type") != "gcs":
        return None
    config = backend.get("config") or {}
    return config["bucket"], config.get("prefix") or ""


def _gcs_client(credentials_file):
    # Imported here so this module stays importable without the Cloud
    # client libraries, which the Django-free tests rely on.
    from google.cloud import storage  # pylint: disable=import-outside-toplevel

    return storage.Client.from_service_account_json(credentials_file)


def _read_gcs_state_lock(bucket, prefix, credentials_file):
    """Return the lock info of the default workspace's state, or None.

    The GCS backend uses the lock object's generation as the lock ID, not the
    ID written inside the object, and force-unlock expects the generation, so
    "ID" is replaced with it.
    """
    name = posixpath.join(prefix.strip("/"), "default.tflock")
    blob = _gcs_client(credentials_file).bucket(bucket).get_blob(name)
    if blob is None:
        return None
    info = json.loads(blob.download_as_bytes())
    info["ID"] = str(blob.generation)
    return info


def _terraform_running_in(target_dir, proc_root="/proc"):
    """True if any terraform process on this machine runs in target_dir."""
    target = Path(target_dir).resolve()
    for proc in Path(proc_root).iterdir():
        if not proc.name.isdigit():
            continue
        try:
            if (proc / "comm").read_text().strip() != "terraform":
                continue
            if (proc / "cwd").resolve(strict=True) == target:
                return True
        except PermissionError:
            # Another user's terraform: its directory can't be read, so it
            # may hold this lock. Count it as running; the operation then
            # waits for the lock instead of calling it stale.
            return True
        except OSError:
            # Exited since the listing
            continue
    return False


def _short_hostname(name):
    return name.split(".")[0]


def _lock_age(created):
    try:
        then = datetime.datetime.fromisoformat(created)
    except (TypeError, ValueError):
        return "unknown"
    if then.tzinfo is None:
        then = then.replace(tzinfo=datetime.timezone.utc)
    age = datetime.datetime.now(datetime.timezone.utc) - then
    return str(datetime.timedelta(seconds=max(0, int(age.total_seconds()))))


def _state_lock_message(target_dir, info, credentials_file, reason):
    lock_id = info.get("ID") or "<lock ID>"
    credentials_file = credentials_file or "<resource credential file>"
    unlock = (
        f"cd {shlex.quote(str(target_dir))} && "
        f"GOOGLE_APPLICATION_CREDENTIALS={shlex.quote(str(credentials_file))} "
        f"terraform force-unlock -force {lock_id}"
    )
    return "\n".join([
        f"Terraform state for {target_dir} is locked. {reason}",
        f"  Lock ID:   {lock_id}",
        f"  Operation: {info.get('Operation', 'unknown')}",
        f"  Holder:    {info.get('Who', 'unknown')}",
        f"  Age:       {_lock_age(info.get('Created'))}"
        f" (created {info.get('Created', 'unknown')})",
        "Only if no Terraform operation is running for this resource, clear"
        " the lock with:",
        f"  {unlock}",
        "Never force-unlock while an operation is running. See \"A resource"
        " reports a stale state lock\" in docs/admin_guide.md.",
    ])


def _check_stale_state_lock(target_dir, cmdline, credentials_file,
                            running_dirs=()):
    """Raise TerraformStateLockError if the state lock is provably stale.

    A lock goes stale only when Terraform is killed hard (server reboot, OOM,
    SIGKILL) while holding it. It is provably stale when it was taken on this
    machine and no terraform process here runs in this directory. A lock
    taken elsewhere, a live process, or any failure of this check is left to
    Terraform, which waits up to TERRAFORM_LOCK_TIMEOUT for it.

    This never removes the lock: removing a lock that is in use corrupts the
    state it protects. running_dirs are further folders a terraform process
    holding this lock could run in.
    """
    if not credentials_file:
        return
    try:
        backend = _gcs_backend_config(target_dir)
        if backend is None:
            return
        info = _read_gcs_state_lock(*backend, credentials_file)
        if info is None:
            return
        _, sep, host = str(info.get("Who", "")).rpartition("@")
        if not sep or (
            _short_hostname(host) != _short_hostname(socket.gethostname())
        ):
            return
        if any(_terraform_running_in(d)
               for d in (target_dir, *running_dirs)):
            return
        # The holder may have finished and released the lock between the
        # read and the process scan; only the same lock still present counts.
        again = _read_gcs_state_lock(*backend, credentials_file)
        if again is None or again.get("ID") != info.get("ID"):
            return
    except Exception as err:  # pylint: disable=broad-except
        # Diagnostic only: it must never block a legitimate operation.
        logger.warning(
            "Could not check the Terraform state lock for %s; running"
            " Terraform anyway: %s", target_dir, err,
        )
        return

    message = _state_lock_message(
        target_dir, info, credentials_file,
        "The lock was taken on this server and no Terraform process on this"
        " server holds it, so it is stale: left by a Terraform run that was"
        " killed.",
    )
    logger.error(message)
    raise TerraformStateLockError(cmdline, message)


_LOCK_INFO_LINE = re.compile(
    r"^\s*(ID|Path|Operation|Who|Version|Created):\s*(.*?)\s*$", re.MULTILINE
)


_LOCK_ERROR = "Error acquiring the state lock"


def _lock_info(output):
    """The ID, Path, ... lines of the last state lock error in output."""
    info = {}
    block = output.rpartition(_LOCK_ERROR)[2]
    for key, value in _LOCK_INFO_LINE.findall(block):
        info.setdefault(key, value)
    return info


def _raise_if_lock_timeout_in(err, target_dir, output, credentials_file,
                              reason=None):
    """Turn a run that timed out waiting for the state lock into a clear
    error, from the run's output."""
    if _LOCK_ERROR not in output:
        return
    message = _state_lock_message(
        target_dir, _lock_info(output), credentials_file,
        reason or f"Terraform waited {TERRAFORM_LOCK_TIMEOUT} for the lock"
                  " and gave up.",
    )
    logger.error(message)
    raise TerraformStateLockError(err.cmd, message, err.returncode) from err


def _use_isolated_gcloud_config(target_dir, env):
    """Point gcloud at its own config, activated as the resource's credential.

    Some Cluster Toolkit modules (e.g. the Slurm controller's compute-node
    cleanup) run `gcloud` directly from an apply/destroy-time local-exec
    provisioner. The gcloud CLI does not read GOOGLE_APPLICATION_CREDENTIALS
    -- that only feeds Terraform's own provider and client libraries -- so
    without an explicit gcloud auth context those provisioners silently run
    as whatever account (if any) is ambiently active and typically do
    nothing. Give this invocation its own isolated gcloud config (in
    target_dir/.gcloud_config), activated with the same credential, so any
    local-exec that shells out to gcloud is authenticated as the identity
    the operation was actually run with. Updates env in place.
    """
    creds_file = env.get("GOOGLE_APPLICATION_CREDENTIALS")
    if not creds_file or not Path(creds_file).is_file():
        return
    gcloud_config_dir = Path(target_dir) / ".gcloud_config"
    # gcloud keeps the activated service account's key here.
    gcloud_config_dir.mkdir(mode=0o700, exist_ok=True)
    gcloud_config_dir.chmod(0o700)
    env["CLOUDSDK_CONFIG"] = str(gcloud_config_dir)
    try:
        project_id = json.loads(Path(creds_file).read_text()).get("project_id")
    except (OSError, ValueError):
        project_id = None
    activate_cmd = [
        "gcloud", "--quiet", "auth", "activate-service-account",
        f"--key-file={creds_file}",
    ]
    if project_id:
        activate_cmd.append(f"--project={project_id}")
    try:
        subprocess.run(
            activate_cmd, env=env, check=True,
            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
        )
    except (subprocess.CalledProcessError, OSError) as err:
        # Best-effort: a module without a gcloud-dependent provisioner is
        # unaffected, and we must not block the operation itself.
        logger.warning(
            "Could not activate gcloud auth context for %s: %s",
            target_dir, err,
        )


# Every OFE blueprint (clusters, filesystems, images and networks) is
# created, deployed and destroyed through gcluster; OFE does not
# drive Terraform or Packer itself.
# The gcluster binary `make` builds at the root of the Toolkit checkout OFE
# runs from (g_baseDir is <root>/community/front-end/ofe). `ghpc` is only a
# backward-compatible symlink to it.
GCLUSTER_PATH = str(g_baseDir.parents[2] / "gcluster")
GCLUSTER_LOG = "gcluster.log"


def note_in_log(base_dir, message):
    """Add an OFE message to the resource's gcluster.log in base_dir, which
    its page shows, for a failure that happens outside gcluster."""
    try:
        log_file = Path(base_dir) / GCLUSTER_LOG
        log_file.parent.mkdir(parents=True, exist_ok=True)
        with log_file.open("a", encoding="utf-8") as log:
            log.write(f"\nOFE: {message}\n")
    except OSError:
        logger.warning("Could not write to the gcluster.log in %s", base_dir,
                       exc_info=True)


# gcluster deploys and destroys with `terraform plan` then `apply`. Its
# plan always passes -lock-timeout=0s (terraform-exec's default), which wins
# over anything in TF_CLI_ARGS_plan, so a held lock fails the plan at once.
# Its apply passes none, so TF_CLI_ARGS_apply gives the apply a wait of
# TERRAFORM_LOCK_TIMEOUT, for a lock taken between the two.
_GCLUSTER_APPLY_LOCK_ARG = f"-lock-timeout={TERRAFORM_LOCK_TIMEOUT}"
_GCLUSTER_LOCK_REASON = (
    "gcluster's `terraform plan` does not wait for a held lock, so either"
    " another operation on this resource is still running (wait for it to"
    " finish, then retry), or the lock is stale."
)


def run_gcluster(base_dir, *args, credentials_file):
    """Run `gcluster <args>` in base_dir as the resource's credential.

    base_dir is the folder holding the blueprint; the deployment folder that
    `gcluster create` writes is base_dir/<deployment_name>. stdout and stderr
    are appended to base_dir/gcluster.log, which the resource's log view
    shows. A failure raises subprocess.CalledProcessError, as the Terraform
    helpers did, with the end of this command's output as its output, or
    TerraformStateLockError if the state lock could not be taken.
    """
    base_dir = Path(base_dir)
    base_dir.mkdir(parents=True, exist_ok=True)
    env = _terraform_env(
        {"GOOGLE_APPLICATION_CREDENTIALS": str(credentials_file)}
        if credentials_file else None
    )
    env["PATH"] = _hashicorp_packer_first(env.get("PATH", ""))
    cmdline = [GCLUSTER_PATH, "--no-color", *args]
    # Each resource's state bucket is created by its blueprint's buckets
    # group (BUCKETS_GROUP), which would fail on one gcluster had created
    # first; and `gcluster create` would wrongly log that deploy will create
    # it.
    env.setdefault("GHPC_SKIP_BUCKET_CREATION", "true")

    # deploy and destroy run Terraform on the deployment's groups.
    deployment_dir = None
    group_dirs = []
    if args and args[0] in ("deploy", "destroy"):
        deployment_dir = base_dir / _deployment_folder(args)
        # Appended, so any inherited arguments are kept; the last
        # -lock-timeout wins.
        env["TF_CLI_ARGS_apply"] = " ".join(filter(None, (
            env.get("TF_CLI_ARGS_apply", "").strip(),
            _GCLUSTER_APPLY_LOCK_ARG,
        )))
        _use_isolated_gcloud_config(base_dir, env)
        group_dirs = _lock_check_dirs(deployment_dir)
        for group_dir, running_dirs in group_dirs:
            _check_stale_state_lock(
                group_dir, cmdline, env.get("GOOGLE_APPLICATION_CREDENTIALS"),
                running_dirs,
            )

    log_fn = base_dir / GCLUSTER_LOG
    with log_fn.open("ab") as log:
        log.write(
            f"\n$ gcluster {shlex.join(map(os.fspath, args))}\n".encode("utf-8")
        )
        log.flush()
        start = log.tell()
        returncode = subprocess.run(
            cmdline,
            cwd=base_dir,
            env=env,
            stdin=subprocess.DEVNULL,
            stdout=log,
            stderr=subprocess.STDOUT,
            check=False,
        ).returncode
        log.flush()
        end = log.tell()
    if returncode != 0:
        # Only this command's output: the log keeps every earlier one, and
        # may gain later ones while this is read.
        with log_fn.open("rb") as log:
            log.seek(start)
            output = log.read(end - start).decode("utf-8", errors="replace")
        tail = output[-4000:]
        logger.info("gcluster %s failed (exit %d); output:\n%s\n",
                    args[0] if args else "", returncode, tail)
        err = subprocess.CalledProcessError(
            returncode, cmdline, output=tail.encode("utf-8")
        )
        if deployment_dir is not None and _LOCK_ERROR in output:
            # The deploy's own `terraform init` has set up its groups now.
            group_dirs = _lock_check_dirs(deployment_dir) or group_dirs
            _raise_if_lock_timeout_in(
                err,
                _locked_group_dir([d for d, _ in group_dirs], output)
                or deployment_dir,
                output, env.get("GOOGLE_APPLICATION_CREDENTIALS"),
                _GCLUSTER_LOCK_REASON,
            )
        raise err
    return log_fn


def _deployment_folder(args):
    """The deployment folder argument of `gcluster deploy|destroy <folder>`:
    a single folder name in base_dir, never an option or another path."""
    folder = args[1] if len(args) > 1 else None
    name = (os.fspath(folder)
            if isinstance(folder, (str, os.PathLike)) else None)
    if (
        not isinstance(name, str)  # a bytes path
        or not name
        or name.startswith("-")
        or Path(name).name != name
        or name in (".", "..")
    ):
        raise ValueError(
            f"gcluster {args[0]} needs a deployment folder name, not {folder!r}"
        )
    return name


def _hashicorp_packer_first(path):
    """PATH with /usr/bin ahead of /usr/sbin and /sbin.

    Rocky Linux ships an unrelated `packer` (cracklib) in /usr/sbin (also
    reached as /sbin); the HashiCorp one gcluster runs for Packer groups is
    /usr/bin/packer. Only that order changes, so /usr/local/bin, virtualenvs
    and the like keep their precedence.
    """
    parts = [p for p in path.split(os.pathsep) if p]
    normal = [os.path.normpath(p) for p in parts]
    sbins = [i for i, p in enumerate(normal) if p in ("/usr/sbin", "/sbin")]
    if sbins and "/usr/bin" not in normal[:sbins[0]]:
        parts.insert(sbins[0], "/usr/bin")
    return os.pathsep.join(parts)


def _is_initialised(group_dir):
    return (group_dir / ".terraform" / "terraform.tfstate").is_file()


def _lock_check_dirs(deployment_dir):
    """(group folder, folders a terraform holding its lock may run in) for
    each of the deployment's Terraform groups whose backend is known.

    A group's backend is known once `terraform init` has run in its folder.
    `gcluster create -w`, which OFE runs before every deploy, moves the
    groups to .ghpc/previous_deployment_groups and writes uninitialised
    ones, so until the deploy runs `terraform init` the backend is read from
    the group's previous copy. Groups the blueprint no longer has are left
    out. A terraform process keeps running in a folder that was moved, so
    both folders are checked for one.
    """
    if not deployment_dir.is_dir():
        return []
    previous = deployment_dir / ".ghpc" / "previous_deployment_groups"
    found = []
    for group in sorted(deployment_dir.iterdir()):
        if not group.is_dir() or group.name.startswith("."):
            continue
        earlier = previous / group.name
        if _is_initialised(group):
            found.append((group, (earlier,)))
        elif _is_initialised(earlier):
            found.append((earlier, (group,)))
    return found


def _locked_group_dir(group_dirs, output):
    """The group folder whose state lock the failed run reports: its lock
    "Path:" names the group's GCS state prefix."""
    lock_path = _lock_info(output).get("Path", "")
    # gs://<bucket>/<prefix>/<workspace>.tflock
    lock_bucket, _, lock_object = lock_path.removeprefix("gs://").partition("/")
    for group_dir in group_dirs:
        try:
            backend = _gcs_backend_config(group_dir)
        except (OSError, ValueError, KeyError):
            continue
        if not backend or not backend[1]:
            continue
        bucket, prefix = backend[0], backend[1].strip("/")
        if lock_bucket == bucket and lock_object.startswith(prefix + "/"):
            return group_dir
    return group_dirs[0] if group_dirs else None


def copy_file(source_file, destination_file):
    """
    Copy a file from the source path to the destination path.

    This function uses the `shutil.copy` method from the standard library to copy the file.
    It logs the success message if the file is copied successfully, and it logs any errors
    that may occur during the copy process.

    Args:
        source_file (str): The path to the source file that needs to be copied.
        destination_file (str): The path to the destination where the file should be copied.

    Raises:
        shutil.Error: If any error occurs during the file copy process.
        IOError: If there is an error while reading the source file or writing to the destination file.

    Note:
    - If the destination file already exists, it will be replaced by the source file.
    - If the source file does not exist, a `FileNotFoundError` will be raised by `shutil.copy`.

    Example:
        >>> source_file = "/path/to/source_file.txt"
        >>> destination_file = "/path/to/destination_file.txt"
        >>> copy_file(source_file, destination_file)

    """
    try:
        shutil.copy(source_file, destination_file)
        logger.info("File copied successfully.")
    except shutil.Error as e:
        logger.exception(f"Error occurred while copying the file: {e}")
    except IOError as e:
        logger.exception(f"Error occurred while reading or writing the file: {e}")
