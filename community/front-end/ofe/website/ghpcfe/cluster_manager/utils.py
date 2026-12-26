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
import stat
import subprocess
from pathlib import Path
import shutil

import yaml

logger = logging.getLogger(__name__)

_CLUSTER_ID_RE = re.compile(r"[A-Za-z0-9][A-Za-z0-9_-]*")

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


_BP_EXPR_RE = re.compile(r"(\\*)(\$\()")


def escape_bp_expr(value):
    """Escape Cluster Toolkit expression syntax in a blueprint scalar."""
    text = "" if value is None else str(value)
    if text.startswith("((") and text.endswith("))"):
        return "\\" + text
    return _BP_EXPR_RE.sub(lambda m: m.group(1) * 2 + r"\$(", text)


def write_private_file(path, content):
    """Write sensitive file content to path with owner-only (0600) permissions."""
    flags = os.O_WRONLY | os.O_CREAT | os.O_TRUNC | getattr(os, "O_NOFOLLOW", 0)
    fd = os.open(path, flags, 0o600)
    try:
        os.fchmod(fd, 0o600)
        fp = os.fdopen(fd, "w", encoding="utf-8")
    except Exception:
        os.close(fd)
        raise
    with fp:
        fp.write(content)


def write_credentials_file(path, content):
    """Write credential data to path with owner-only (0600) permissions."""
    write_private_file(path, content)


_EXTRA_PRIVATE_FILES = {
    "cluster": ("cluster.yaml",),
}

_WEBSITE_PRIVATE_FILES = (
    "db.sqlite3",
    "db.sqlite3-wal",
    "db.sqlite3-shm",
    "db.sqlite3-journal",
)


def _tighten_private_file(target, flags, dir_fd=None, display_path=None):
    fd = None
    try:
        fd = os.open(target, flags, dir_fd=dir_fd)
        st = os.fstat(fd)
        if stat.S_ISREG(st.st_mode) and (stat.S_IMODE(st.st_mode) & 0o077):
            os.fchmod(fd, 0o600)
    except FileNotFoundError:
        return
    except OSError as err:
        logger.warning(
            "Failed to tighten permissions on %s: %s",
            display_path if display_path is not None else target,
            err,
        )
    finally:
        if fd is not None:
            os.close(fd)


def _open_and_tighten_dir(path, dir_flags):
    dir_fd = os.open(path, dir_flags)
    try:
        if stat.S_IMODE(os.fstat(dir_fd).st_mode) & 0o077:
            os.fchmod(dir_fd, 0o700)
        return dir_fd
    except BaseException:
        os.close(dir_fd)
        raise


def tighten_existing_private_files(base_dir):
    """Tighten permissions on existing private dirs (0700) and config/DB/credential files (0600)."""
    root = Path(base_dir)
    flags = (
        os.O_RDONLY
        | getattr(os, "O_NOFOLLOW", 0)
        | getattr(os, "O_NONBLOCK", 0)
    )
    dir_flags = (
        os.O_RDONLY
        | getattr(os, "O_DIRECTORY", 0)
        | getattr(os, "O_NOFOLLOW", 0)
    )
    for kind, template in TERRAFORM_STATE_PREFIXES.items():
        subdir, pattern = template.format(id="*").split("/", 1)
        filenames = (
            "cloud_credentials",
            "terraform.tfstate.premigration",
        ) + _EXTRA_PRIVATE_FILES.get(kind, ())
        parent = root / subdir
        if parent.is_symlink() or not parent.is_dir():
            continue
        try:
            os.close(_open_and_tighten_dir(parent, dir_flags))
        except FileNotFoundError:
            continue
        except OSError as err:
            logger.warning(
                "Failed to tighten permissions on %s: %s", parent, err
            )
            continue
        for entry in parent.glob(pattern):
            if entry.is_symlink() or not entry.is_dir():
                continue
            dir_fd = None
            try:
                dir_fd = _open_and_tighten_dir(entry, dir_flags)
                for filename in filenames:
                    _tighten_private_file(
                        filename,
                        flags,
                        dir_fd=dir_fd,
                        display_path=entry / filename,
                    )
            except FileNotFoundError:
                continue
            except OSError as err:
                logger.warning(
                    "Failed to tighten permissions on %s: %s", entry, err
                )
            finally:
                if dir_fd is not None:
                    os.close(dir_fd)

    website_dir = root / "website"
    if not website_dir.is_symlink() and website_dir.is_dir():
        for filename in _WEBSITE_PRIVATE_FILES:
            _tighten_private_file(website_dir / filename, flags)


# Terraform state prefixes by resource kind, placed under this database's
# state namespace (see get_state_namespace). They mirror the on-disk working
# directory names (clusters/cluster_<id>, fs/fs_<id>, ...), so an operator can
# map a prefix to its working directory by inspection.
TERRAFORM_STATE_PREFIXES = {
    "cluster": "clusters/cluster_{id}",
    "filesystem": "fs/fs_{id}",
    "vpc": "vpcs/vpc_{id}",
    "workbench": "workbenches/workbench_{id}",
    "image": "images/image_{id}",
    "iap_gateway": "iap_gateways/gateway_{id}",
}


def new_state_namespace():
    """Return a fresh state namespace: UTC creation date plus 8 random hex digits."""
    return (
        f"{datetime.datetime.now(datetime.timezone.utc):%Y%m%d}-"
        f"{secrets.token_hex(4)}"
    )


def get_state_namespace():
    """Return this database's state namespace, creating it on first use.

    Primary keys are unique only within one database, but the state bucket
    outlives it; the namespace stops a fresh database reusing an earlier
    database's prefixes.
    """
    # Imported here so this module stays importable without Django.
    from ..models import StateNamespace  # pylint: disable=import-outside-toplevel

    return StateNamespace.current()


def terraform_state_prefix(kind, resource_id, namespace=None):
    """Return the state-bucket prefix for one provisioned resource.

    `kind` is a key of TERRAFORM_STATE_PREFIXES; `resource_id` is the model's
    primary key. `namespace` defaults to this database's state namespace.
    """
    try:
        template = TERRAFORM_STATE_PREFIXES[kind]
    except KeyError as err:
        raise ValueError(
            f"No Terraform state prefix defined for resource kind {kind!r}. "
            f"Known kinds: {sorted(TERRAFORM_STATE_PREFIXES)}"
        ) from err
    if namespace is None:
        namespace = get_state_namespace()
    return f"{namespace}/{template.format(id=resource_id)}"


def get_terraform_state_bucket():
    """Return the GCS bucket holding Terraform state for provisioned resources.

    Set from the `terraform-state-bucket` instance metadata key by
    infrastructure_files/gcs_bucket/webserver/startup.sh. Missing configuration
    is fatal, not a fallback to local state: local state is lost with the
    instance, and Terraform cannot destroy a resource whose state is lost.
    """
    bucket = load_config()["server"].get("terraform_state_bucket")
    if not bucket:
        raise RuntimeError(
            "No 'terraform_state_bucket' in the server configuration. "
            "Terraform state must be stored in GCS; refusing to provision with "
            "local state. Check that the deployment set the "
            "'terraform-state-bucket' instance metadata key and that "
            "configuration.yaml was regenerated."
        )
    return bucket


def write_backend_tf(target_dir, prefix):
    """Write a GCS backend configuration into a Terraform working directory.

    For the resources copied from infrastructure_files/ (workbenches);
    Cluster Toolkit deployments get their backend from
    `terraform_backend_defaults` in the blueprint.

    A file, unlike `-backend-config` at init, is found by every later
    terraform invocation in the directory, including ones that re-enter a
    directory created earlier. Idempotent: an existing file is overwritten
    with the same content.
    """
    target_dir = Path(target_dir)
    backend_file = target_dir / "backend.tf"
    backend_file.write_text(
        "terraform {\n"
        '  backend "gcs" {\n'
        f'    bucket = "{get_terraform_state_bucket()}"\n'
        f'    prefix = "{prefix}"\n'
        "  }\n"
        "}\n",
        encoding="utf-8",
    )
    logger.info("Wrote GCS backend for prefix %s to %s", prefix, backend_file)
    return backend_file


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
    cluster_id = args.cluster_id
    if isinstance(cluster_id, bool) or not isinstance(cluster_id, (int, str)):
        raise ValueError(f"Invalid cluster ID: {cluster_id!r}")
    cluster_id_str = str(cluster_id)
    if not _CLUSTER_ID_RE.fullmatch(cluster_id_str):
        raise ValueError(f"Invalid cluster ID: {cluster_id!r}")
    clusters_root = (g_baseDir / "clusters").resolve()
    raw_cluster_dir = clusters_root / f"cluster_{cluster_id_str}"
    if raw_cluster_dir.is_symlink() or raw_cluster_dir.resolve() != raw_cluster_dir:
        raise ValueError(f"Invalid cluster directory for ID: {cluster_id!r}")
    args.cluster_dir = raw_cluster_dir
    if not args.cluster_dir.is_dir():
        raise FileExistsError(f"Cluster ID {args.cluster_id} does not exist")

    raw_tf_root = args.cluster_dir / "terraform"
    if raw_tf_root.is_symlink() or raw_tf_root.resolve() != raw_tf_root:
        raise ValueError(f"Invalid terraform directory for cluster ID: {cluster_id!r}")
    if "cloud" not in args:
        for c in ["google"]:
            d = raw_tf_root / c
            if d.is_dir():
                args.cloud = c
                break
        else:
            raise FileExistsError(
                "Unable to determine cloud type of cluster dir "
                f"{args.cluster_dir.as_posix()}"
            )

    if not isinstance(args.cloud, str) or not _CLUSTER_ID_RE.fullmatch(args.cloud):
        raise ValueError(f"Invalid cloud type: {args.cloud!r}")
    raw_tf_dir = raw_tf_root / args.cloud
    if raw_tf_dir.is_symlink() or raw_tf_dir.resolve() != raw_tf_dir:
        raise ValueError(f"Invalid terraform cloud directory for cloud: {args.cloud!r}")

    # NOTE: this function has no caller, and the layout it expects
    # (<cluster_dir>/terraform/<cloud>) is not the one ClusterInfo produces.
    # It reads state from the backend only because the local state file no
    # longer exists; the layout mismatch is deliberately left alone.
    state = get_terraform_state(raw_tf_dir)
    args.cluster_ip = state["outputs"]["ManagementPublicIP"]["value"]
    args.cluster_name = state["outputs"]["cluster_id"]["value"]
    args.tf_state = state

    tfvars_path = raw_tf_dir / "terraform.tfvars"
    if tfvars_path.is_symlink() or tfvars_path.resolve().parent != raw_tf_dir:
        raise ValueError("Invalid terraform.tfvars path")
    args.cluster_vars = _parse_tfvars(tfvars_path)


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

    Not run through run_terraform(): it inserts -no-color directly after the
    command word, which `terraform state pull` rejects.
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


# Terraform commands that take the state lock. With the GCS backend a second
# operation on one resource finds the lock held, and Terraform's default
# -lock-timeout of 0 makes it fail at once instead of waiting for the first.
TERRAFORM_LOCKING_COMMANDS = ("plan", "apply", "destroy", "import", "refresh")
# A cluster create or destroy can hold the lock for 20-40 minutes, so a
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
            try:
                cwd = (proc / "cwd").resolve(strict=True)
            except FileNotFoundError:
                # Its folder was deleted under it (`gcluster create -w`
                # clears .ghpc/previous_deployment_groups); Linux then
                # reports "<path> (deleted)". It still holds its lock.
                cwd = Path(os.readlink(proc / "cwd")
                           .removesuffix(" (deleted)"))
            if cwd == target:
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


def _raise_if_lock_timeout(err, target_dir, log_err_fn, credentials_file):
    """Turn a run that timed out waiting for the state lock into a clear error."""
    try:
        stderr = Path(log_err_fn).read_text(errors="replace")
    except OSError:
        return
    _raise_if_lock_timeout_in(err, target_dir, stderr, credentials_file)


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
    """_raise_if_lock_timeout for output already read."""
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


def run_terraform(target_dir, command, arguments=None, extra_env=None):

    arguments = arguments if arguments else []
    extra_env = extra_env if extra_env else {}

    cmdline = ["terraform", command, "-no-color"]
    # Never prompt: these run unattended, and a prompt (e.g. init asking to
    # migrate state after a backend change) would block forever. With
    # -input=false, Terraform fails with its message instead.
    if command in ("init", "plan", "apply", "destroy", "import", "refresh"):
        cmdline.append("-input=false")
    if command in TERRAFORM_LOCKING_COMMANDS:
        cmdline.append(f"-lock-timeout={TERRAFORM_LOCK_TIMEOUT}")
    cmdline.extend(arguments)
    if command in ["apply", "destroy"]:
        cmdline.append("-auto-approve")

    log_out_fn = Path(target_dir) / f"terraform_{command}_log.stdout"
    log_err_fn = Path(target_dir) / f"terraform_{command}_log.stderr"

    new_env = _terraform_env(extra_env)

    if command in TERRAFORM_LOCKING_COMMANDS:
        _check_stale_state_lock(
            target_dir, cmdline, new_env.get("GOOGLE_APPLICATION_CREDENTIALS")
        )

    if command in ("apply", "destroy"):
        _use_isolated_gcloud_config(target_dir, new_env)

    with log_out_fn.open("wb") as log_out:
        with log_err_fn.open("wb") as log_err:
            try:
                subprocess.run(
                    cmdline,
                    cwd=target_dir,
                    env=new_env,
                    stdout=log_out,
                    stderr=log_err,
                    check=True,
                )
            except subprocess.CalledProcessError as err:
                if command in TERRAFORM_LOCKING_COMMANDS:
                    log_err.flush()
                    _raise_if_lock_timeout(
                        err, target_dir, log_err_fn,
                        new_env.get("GOOGLE_APPLICATION_CREDENTIALS"),
                    )
                raise

    return (log_out_fn, log_err_fn)

# Every OFE blueprint (clusters, filesystems, images, networks) is created,
# deployed and destroyed through gcluster; OFE no longer drives Terraform or
# Packer for them. Only workbenches still use run_terraform() directly.
# The gcluster binary `make` builds at the root of the Toolkit checkout OFE
# runs from (g_baseDir is <root>/community/front-end/ofe). `ghpc` is only a
# backward-compatible symlink to it.
GCLUSTER_PATH = str(g_baseDir.parents[2] / "gcluster")
GCLUSTER_LOG = "gcluster.log"


# gcluster deploys and destroys with `terraform plan` then `apply`. Its
# plan always passes -lock-timeout=0s (terraform-exec's default), which wins
# over anything in TF_CLI_ARGS_plan, so a held lock fails the plan at once.
# Its apply passes none, so TF_CLI_ARGS_apply gives the apply the same wait
# as run_terraform, for a lock taken between the two.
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
    log_fn = base_dir / GCLUSTER_LOG

    # OFE's state bucket is created with OFE: deploy never creates one in a
    # workload project, and create does not check it (that needs
    # storage.buckets.get, which a resource credential may lack).
    env.setdefault("GHPC_SKIP_BUCKET_CREATION", "true")
    # gcloud as the resource's credential, never the server's ambient
    # account: create reads it for the ghpc_creator label, and modules'
    # local-exec provisioners run it during deploy and destroy.
    _use_isolated_gcloud_config(base_dir, env)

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
        group_dirs = _lock_check_dirs(deployment_dir)
        try:
            for group_dir, running_dirs in group_dirs:
                _check_stale_state_lock(
                    group_dir, cmdline,
                    env.get("GOOGLE_APPLICATION_CREDENTIALS"), running_dirs,
                )
        except TerraformStateLockError as lock_err:
            note_in_log(log_fn, (
                f"\n$ gcluster {shlex.join(map(os.fspath, args))}\n"
                f"OFE: {lock_err.message}\n"
            ))
            raise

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
            try:
                _raise_if_lock_timeout_in(
                    err,
                    _locked_group_dir([d for d, _ in group_dirs], output)
                    or deployment_dir,
                    output, env.get("GOOGLE_APPLICATION_CREDENTIALS"),
                    _GCLUSTER_LOCK_REASON,
                )
            except TerraformStateLockError as lock_err:
                note_in_log(log_fn, f"\nOFE: {lock_err.message}\n")
                raise
        raise err
    return log_fn


def gcluster_log_has_deploy(base_dir):
    """Whether run_gcluster ran `gcluster deploy` in base_dir, from its
    gcluster.log; None if there is no log. A log that cannot be read counts
    as a deploy, which is the safe guess."""
    try:
        log = (Path(base_dir) / GCLUSTER_LOG).read_text(
            encoding="utf-8", errors="replace")
    except FileNotFoundError:
        return None
    except OSError:
        return True
    return "\n$ gcluster deploy " in log


def note_in_log(log_fn, text):
    """Append OFE's own diagnostic to a resource's gcluster.log, which its
    page shows; best-effort, as the error is raised anyway."""
    try:
        with log_fn.open("a", encoding="utf-8") as log:
            log.write(text)
    except OSError:
        pass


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
