#!/slurm/python/venv/bin/python3.13

# Copyright (C) SchedMD LLC.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

from __future__ import annotations
from typing import Iterable, List, Tuple, Optional, Any, Dict, Sequence, Type, Callable, Union, Set, TypeGuard
import argparse
import base64
import copy
from dataclasses import dataclass, field
from datetime import timedelta, datetime, timezone
import errno
import hashlib
import inspect
import json
import logging
import logging.config
import logging.handlers
import math
import os
import random
import re
import shlex
import shutil
import socket
import subprocess
import sys
import threading
from enum import Enum
from collections import defaultdict
from concurrent.futures import ThreadPoolExecutor, as_completed
from contextlib import contextmanager
from functools import lru_cache, reduce, wraps
from itertools import chain, islice
from pathlib import Path
from time import sleep, time

# TODO: remove "type: ignore" once moved to newer version of libraries
from google.cloud import secretmanager
from google.cloud import storage # type: ignore

import google.auth # type: ignore
from google.oauth2 import service_account # type: ignore
import googleapiclient.discovery # type: ignore
import google_auth_httplib2 # type: ignore
from googleapiclient.http import set_user_agent # type: ignore
from googleapiclient.errors import HttpError # type: ignore
from google.api_core.client_options import ClientOptions
import httplib2

import google.api_core.exceptions as gExceptions

import requests as requests_lib

import yaml
class AttrDict(dict):
    """A dict subclass that allows attribute access to keys, with auto-expansion.
    
    This replaces the external 'addict' dependency.
    """

    def __init__(self, *args, **kwargs):
        super().__init__()
        self.update(*args, **kwargs)

    def __getattr__(self, key):
        if key.startswith('__') and key.endswith('__'):
            raise AttributeError(key)
        if key not in self:
            self[key] = AttrDict()
        return self[key]

    def __setattr__(self, key, value):
        self[key] = value

    def __delattr__(self, key):
        try:
            del self[key]
        except KeyError as e:
            raise AttributeError(e) from e

    def __setitem__(self, key, value):
        super().__setitem__(key, self._convert(value))

    def _convert(self, value):
        if isinstance(value, dict) and not isinstance(value, AttrDict):
            return AttrDict(value)
        if isinstance(value, list):
            return [self._convert(x) for x in value]
        if isinstance(value, tuple):
            return tuple(self._convert(x) for x in value)
        return value

    def update(self, *args, **kwargs):
        for k, v in dict(*args, **kwargs).items():
            self[k] = v

    def to_dict(self):
        """Recursively convert the AttrDict and its nested structures back to standard dicts."""
        return self._to_dict_helper(self)

    def _to_dict_helper(self, value):
        if isinstance(value, AttrDict):
            return {k: self._to_dict_helper(v) for k, v in value.items()}
        if isinstance(value, dict):
            return {k: self._to_dict_helper(v) for k, v in value.items()}
        if isinstance(value, list):
            return [self._to_dict_helper(x) for x in value]
        if isinstance(value, tuple):
            return tuple(self._to_dict_helper(x) for x in value)
        return value

NSDict = AttrDict
import file_cache

USER_AGENT = "Slurm_GCP_Scripts/1.5 (GPN:SchedMD)"
ENV_CONFIG_YAML = os.getenv("SLURM_CONFIG_YAML")
if ENV_CONFIG_YAML:
    CONFIG_FILE = Path(ENV_CONFIG_YAML)
else:
    CONFIG_FILE = Path(__file__).with_name("config.yaml")
API_REQ_LIMIT = 2000
# Wait time after a 409 "already exists" for a concurrent GCE resource insert to finish.
ALREADY_EXISTS_SETTLE_SEC = 5
# Shared prefix for permanent explicit-MIG reservation incompatibility reasons set by resume.py
# and preserved across slurmsync ticks until the nodeset configuration is changed.
MIG_UNSUPPORTED_RESERVATION_PREFIX = "MIG does not support reservation"


def mkdirp(path: Path) -> None:
    path.mkdir(parents=True, exist_ok=True)


scripts_dir = next(
    p for p in (Path(__file__).parent, Path("/slurm/scripts")) if p.is_dir()
)


# load all directories as Paths into a dict-like namespace
dirs = NSDict(
    home = Path("/home"),
    apps = Path("/opt/apps"),
    slurm = Path("/slurm"),
    scripts = scripts_dir,
    custom_scripts = Path("/slurm/custom_scripts"),
    munge = Path("/etc/munge"),
    secdisk = Path("/mnt/disks/sec"),
    log = Path("/var/log/slurm"),
    slurm_bucket_mount = Path("/slurm/bucket"),
)

slurmdirs = NSDict(
    prefix = Path("/usr/local"),
    etc = Path("/usr/local/etc/slurm"),
    state = Path("/var/spool/slurm"),
    key_distribution = Path("/slurm/key_distribution"),
    home = Path("/var/lib/slurm"),
)


# TODO: Remove this hack (relies on undocumented behavior of PyYAML)
# No need to represent NSDict and Path once we move to properly typed & serializable config.
yaml.SafeDumper.yaml_representers[
    None # type: ignore
] = lambda self, data: yaml.representer.SafeRepresenter.represent_str(self, str(data)) # type: ignore


class ApiEndpoint(Enum):
    COMPUTE = "compute"
    BQ = "bq"
    STORAGE = "storage"
    SECRET = "secret_manager"


@dataclass(frozen=True)
class AcceleratorInfo:
    type: str
    count: int

    @classmethod
    def from_json(cls, jo: dict) -> "AcceleratorInfo":
        return cls(
            type=jo["guestAcceleratorType"],
            count=jo["guestAcceleratorCount"])

@dataclass(frozen=True)
class MachineType:
    name: str
    guest_cpus: int
    memory_mb: int
    accelerators: List[AcceleratorInfo]

    @classmethod
    def from_json(cls, jo: dict) -> "MachineType":
        return cls(
            name=jo["name"],
            guest_cpus=jo["guestCpus"],
            memory_mb=jo["memoryMb"],
            accelerators=[
                AcceleratorInfo.from_json(a) for a in jo.get("accelerators", [])],
        )

    @property
    def family(self) -> str:
        # TODO: doesn't work with N1 custom machine types
        # See https://cloud.google.com/compute/docs/instances/creating-instance-with-custom-machine-type#create
        return self.name.split("-")[0]

    @property
    def supports_smt(self) -> bool:
        # https://cloud.google.com/compute/docs/cpu-platforms
        if self.family in ("t2a", "t2d", "h3", "c4a", "n4a", "h4d"):
            return False
        if self.guest_cpus == 1:
            return False
        return True

    @property
    def sockets(self) -> int:
        if self.family == "n2d":
            if "highmem" in self.name:
                return 2 if self.guest_cpus >= 24 else 1
            else:
                return 2 if self.guest_cpus > 64 else 1
        elif self.family == "n2":
            # Without access to min-cpu-platform to distinguish ICX vs CLX,
            # we default to the CLX split point (>= 32 vCPUs).
            return 2 if self.guest_cpus >= 32 else 1

        return {
            "h3": 2,
            "h4d": 2,
            "a3": 2,
            "c2": 2 if self.guest_cpus > 30 else 1,
            "c2d": 2 if self.guest_cpus > 56 else 1,
            "c3": 4 if self.guest_cpus > 88 else (2 if self.guest_cpus > 44 else 1),
            "c3d": 2 if self.guest_cpus > 180 else 1,
            "c4": 4 if self.guest_cpus > 96 else (2 if self.guest_cpus > 48 else 1),
            "c4d": 2 if self.guest_cpus > 192 else 1,
            "n1": 2 if self.guest_cpus > 64 else 1,
        }.get(
            self.family,
            1,  # assume 1 socket for all other families
        )


@dataclass(frozen=True)
class UpcomingMaintenance:
    window_start_time: datetime

    @classmethod
    def from_json(cls, jo: Optional[dict]) -> Optional["UpcomingMaintenance"]:
        if jo is None:
            return None
        try:
            if "windowStartTime" in jo:
                ts = parse_gcp_timestamp(jo["windowStartTime"])
            elif "startTimeWindow" in jo:
                ts = parse_gcp_timestamp(jo["startTimeWindow"]["earliest"])
            else:
                raise Exception("Neither windowStartTime nor startTimeWindow are found")
        except BaseException as e:
            raise ValueError(f"Unexpected format for upcomingMaintenance: {jo}") from e
        return cls(window_start_time=ts)

@dataclass(frozen=True)
class InstanceResourceStatus:
    physical_host: Optional[str]
    upcoming_maintenance: Optional[UpcomingMaintenance]

    @classmethod
    def from_json(cls, jo: Optional[dict]) -> "InstanceResourceStatus":
        if not jo:
            return cls(
                physical_host=None,
                upcoming_maintenance=None,
            )

        try:
            maint = UpcomingMaintenance.from_json(jo.get("upcomingMaintenance"))
        except ValueError as e:
            log.exception("Failed to parse upcomingMaintenance, ignoring")
            maint = None # intentionally swallow exception

        return cls(
            physical_host=jo.get("physicalHost"),
            upcoming_maintenance=maint,
        )


@dataclass(frozen=True)
class Instance:
  name: str
  zone: str
  status: str
  creation_timestamp: datetime
  role: Optional[str]
  resource_status: InstanceResourceStatus
  metadata: Dict[str, str]
  # TODO: use proper InstanceScheduling class
  scheduling: NSDict

  @classmethod
  def from_json(cls, jo: dict) -> "Instance":
    return cls(
      name=jo["name"],
      zone=trim_self_link(jo["zone"]),
      status=jo["status"],
      creation_timestamp=parse_gcp_timestamp(jo["creationTimestamp"]),
      resource_status=InstanceResourceStatus.from_json(jo.get("resourceStatus")),
      scheduling=NSDict(jo.get("scheduling")),
      role = jo.get("labels", {}).get("slurm_instance_role"),
      metadata = {k["key"]: k["value"] for k in jo.get("metadata", {}).get("items", [])},
    )


def instance_created_by_mig(inst: Optional[Instance]) -> Optional[str]:
    """Return the owning MIG short name from GCE ``created-by`` instance metadata, if any."""
    if inst is None:
        return None
    metadata = getattr(inst, "metadata", None)
    if not isinstance(metadata, dict):
        return None
    created_by = metadata.get("created-by")
    if not isinstance(created_by, str) or not created_by:
        return None
    parts = created_by.rstrip("/").split("/")
    if len(parts) >= 2 and parts[-2] == "instanceGroupManagers" and parts[-1]:
        return parts[-1]
    return None


@dataclass(frozen=True)
class NSMount:
    server_ip: Optional[str]
    local_mount: Path
    remote_mount: Path
    fs_type: str
    mount_options: str
    local_mount_owner: Optional[str] = None
    local_mount_permissions: Optional[str] = None

@lru_cache(maxsize=1)
def default_credentials():
    return google.auth.default()[0]


@lru_cache(maxsize=1)
def authentication_project():
    return google.auth.default()[1]


DEFAULT_UNIVERSE_DOMAIN = "googleapis.com"


def now() -> datetime:
    """
    Return current time as timezone-aware datetime.

    IMPORTANT: DO NOT use `datetime.now()`, unless you explicitly need to have tz-naive datetime.
    Otherwise there is a risk of getting: "cannot compare naive and aware datetimes" error,
    since all timetstamps we receive from GCP API are tz-aware.

    Another motivation  for this function is to allow to mock time in tests.
    """
    return datetime.now(timezone.utc)

def parse_gcp_timestamp(s: str) -> datetime:
  """
  Parse timestamp strings returned by GCP API into datetime.
  Works with both Zulu and non-Zulu timestamps.
  NOTE: It always return tz-aware datetime (fallbacks to UTC and logs error).
  """
  # Requires Python >= 3.7
  # TODO: Remove this "hack" of trimming the Z from timestamps once we move to Python 3.11
  # (context: https://discuss.python.org/t/parse-z-timezone-suffix-in-datetime/2220/30)
  ts = datetime.fromisoformat(s.replace('Z', '+00:00'))
  if ts.tzinfo is None: # fallback to UTC
    log.error(f"Received timestamp without timezone info: {s}")
    ts = ts.replace(tzinfo=timezone.utc)
  return ts


def universe_domain() -> str:
    try:
        ud = instance_metadata("attributes/universe_domain")
    except MetadataNotFoundError:
        ud = None
    # Empty off a GCE VM, e.g. an on-prem controller, where config.yaml carries it.
    return ud or lookup().cfg.get("universe_domain") or DEFAULT_UNIVERSE_DOMAIN


def endpoint_version(api: ApiEndpoint) -> Optional[str]:
    return lookup().endpoint_versions.get(api.value, None)


@lru_cache(maxsize=1)
def get_credentials() -> Optional[service_account.Credentials]:
    """Get credentials for service account"""
    key_path = os.environ.get("GOOGLE_APPLICATION_CREDENTIALS")
    if key_path is not None:
        credentials = service_account.Credentials.from_service_account_file(
            key_path, scopes=[f"https://www.{universe_domain()}/auth/cloud-platform"]
        )
    else:
        credentials = default_credentials()

    return credentials


@lru_cache(maxsize=1)
def get_dev_key() -> Optional[str]:
    """Get dev key for project (uses json or yaml format)"""
    try:
        with open("/etc/slurm/slurm_vars.yaml", 'r') as file:
            data = yaml.safe_load(file)
            return data['google_developer_key']
    except:
        return None


def create_client_options(api: ApiEndpoint) -> ClientOptions:
    """Create client options for cloud endpoints"""
    ver = endpoint_version(api)
    ud = universe_domain()
    
    # Explicitly pass arguments to the constructor
    api_endpoint = f"https://{api.value}.{ud}/{ver}/" if ver else None
    universe_domain_val = ud if (ud and ud != DEFAULT_UNIVERSE_DOMAIN) else None

    co = ClientOptions(
        api_endpoint=api_endpoint,
        universe_domain=universe_domain_val
    )
    log.debug(f"Using ClientOptions = {co} for API: {api.value}")
    return co

log = logging.getLogger()


def access_secret_version(project_id, secret_id, version_id="latest"):
    """
    Access the payload for the given secret version if one exists. The version
    can be a version number as a string (e.g. "5") or an alias (e.g. "latest").
    """
    co = create_client_options(ApiEndpoint.SECRET)
    client = secretmanager.SecretManagerServiceClient(client_options=co)
    name = f"projects/{project_id}/secrets/{secret_id}/versions/{version_id}"
    try:
        response = client.access_secret_version(request={"name": name})
        log.debug(f"Secret '{name}' was found.")
        payload = response.payload.data.decode("UTF-8")
    except gExceptions.NotFound:
        log.debug(f"Secret '{name}' was not found!")
        payload = None

    return payload


def parse_self_link(self_link: str):
    """Parse a selfLink url, extracting all useful values
    https://.../v1/projects/<project>/regions/<region>/...
    {'project': <project>, 'region': <region>, ...}
    can also extract zone, instance (name), image, etc
    """
    link_patt = re.compile(r"(?P<key>[^\/\s]+)s\/(?P<value>[^\s\/]+)")
    return NSDict(link_patt.findall(self_link))


def parse_bucket_uri(uri: str):
    """
    Parse a bucket url
    E.g. gs://<bucket_name>/<path>
    """
    pattern = re.compile(r"gs://(?P<bucket>[^/\s]+)/(?P<path>([^/\s]+)(/[^/\s]+)*)")
    matches = pattern.match(uri)
    assert matches, f"Unexpected bucker URI: '{uri}'"
    return matches.group("bucket"), matches.group("path")


def get_template_gpu(template):
    """get gpu info from machine type or guest accelerators"""
    gpu_keyword = "nvidia"
    gpu = None
    if template.machine_type.accelerators:
        tma = template.machine_type.accelerators[0]
        if gpu_keyword in tma.type.lower():
            gpu = tma
    # Use .get() so AttrDict does not auto-vivify {} when absent.
    elif guest_accels := template.get("guestAccelerators"):
        tga = guest_accels[0]
        if gpu_keyword in tga.acceleratorType.lower():
            gpu = AcceleratorInfo(
                type=tga.acceleratorType,
                count=tga.acceleratorCount)
    return gpu


def to_leaf_name(val: Optional[str]) -> str:
    """Extract leaf resource name from a self-link, URL path, or bare name.

    Strips leading/trailing whitespace, trailing slashes, and extracts the
    rightmost path segment. Idempotent on already-trimmed names. Safe on empty
    or None inputs.

    Examples:
        'https://.../zones/us-central1-a' -> 'us-central1-a'
        'https://.../zones/us-central1-a/' -> 'us-central1-a'
        'us-central1-a' -> 'us-central1-a'
        '  us-central1-a/  ' -> 'us-central1-a'
        '///' -> ''
        '' -> ''
        None -> ''
    """
    if not val:
        return ""
    cleaned = str(val).strip().rstrip("/").strip()
    if not cleaned:
        return ""
    return cleaned.rsplit("/", 1)[-1].strip()


def trim_self_link(link: str) -> str:
    """get resource name from self link url or bare name, eg.
    https://.../v1/projects/<project>/regions/<region>
    -> <region>
    """
    return to_leaf_name(link)


def get_self_link_component(link: str, component_name: str):
    """
    Extracts a component (e.g., 'region', 'project') from a self-link URL.
    Args:
        link: The self-link URL string.
        component_name: The name of the component to extract (e.g., 'regions', 'projects').
    Returns:
        The extracted component value (e.g., '<region>', '<project>'),
        or None if the component is not found in the link.
    """
    search_string = f"/{component_name}/"
    start_index = link.rfind(search_string)

    if start_index == -1:
        return None

    start_index += len(search_string)
    end_index = link.find("/", start_index)

    if end_index == -1:
        # If no further slash, the rest of the string is the component
        return link[start_index:]
    else:
        return link[start_index:end_index]


def execute_with_futures(func, seq):
    with ThreadPoolExecutor() as exe:
        futures = []
        for i in seq:
            future = exe.submit(func, i)
            futures.append(future)
        for future in as_completed(futures):
            result = future.exception()
            if result is not None:
                raise result


def map_with_futures(func, seq):
    with ThreadPoolExecutor() as exe:
        futures = []
        for i in seq:
            future = exe.submit(func, i)
            futures.append(future)
        for future in futures:
            # Will be result or raise Exception
            res = None
            try:
                res = future.result()
            except Exception as e:
                res = e
            yield res

def should_mount_slurm_bucket() -> bool:
    try:
        return instance_metadata("attributes/slurm_bucket_mount", silent=True).lower() == "true"
    except MetadataNotFoundError:
        return False


def _get_bucket_and_common_prefix() -> Tuple[str, str]:
    uri = instance_metadata("attributes/slurm_bucket_path")
    return parse_bucket_uri(uri)

def blob_fetch(file):
    bucket_name, _ = _get_bucket_and_common_prefix()
    return storage_client().get_bucket(bucket_name).get_blob(file)


def blob_get(file):
    bucket_name, path = _get_bucket_and_common_prefix()
    blob_name = f"{path}/{file}"
    return storage_client().get_bucket(bucket_name).blob(blob_name)


def blob_list(prefix="", delimiter=None, bucket: Optional[str] = None):
    bucket_name, path = parse_bucket_uri(bucket) if bucket else _get_bucket_and_common_prefix()
    blob_prefix = f"{path}/{prefix}"
    # Note: The call returns a response only when the iterator is consumed.
    blobs = storage_client().list_blobs(
        bucket_name, prefix=blob_prefix, delimiter=delimiter
    )
    return [blob for blob in blobs]

def file_list(prefix="", subpath="") -> List[os.DirEntry]:
    path = dirs.slurm_bucket_mount
    file_prefix = f"{path}/{subpath}"
    try:
        files = os.scandir(file_prefix)
        return [file for file in files if file.name.startswith(prefix)]
    except:
        return [] 
     # Not considering lack of file's existence as fatal (we may check for files we know don't exist).
     # Responsibility of callee to determine if it is fatal or not, blob_list returns empty iterator in similar cases.

def hash_file(fullpath: Path) -> str:
    with open(fullpath, "rb") as f:
        file_hash = hashlib.md5()
        chunk = f.read(8192)
        while chunk:
            file_hash.update(chunk)
            chunk = f.read(8192)
    return base64.b64encode(file_hash.digest()).decode("utf-8")


def install_custom_scripts(check_hash:bool=False):
    """download custom scripts from gcs bucket"""
    role, tokens = lookup().instance_role, []

    mounted_scripts=False
    if should_mount_slurm_bucket() and role != "controller":
        mounted_scripts=True

    all_prolog_tokens = ["prolog", "epilog", "task_prolog", "task_epilog"]
    if role == "controller":
        tokens = ["controller"] + all_prolog_tokens
    elif role == "compute":
        tokens = [f"nodeset-{lookup().node_nodeset_name()}"] + all_prolog_tokens
    elif role == "login":
        tokens = [f"login-{instance_login_group()}"]

    prefixes = [f"slurm-{tok}-script" for tok in tokens]

    # TODO: use single `blob_list`, to reduce ~4x number of GCS requests
    if mounted_scripts:
        source_collection = list(chain.from_iterable(file_list(prefix=p) for p in prefixes))
    else:
        source_collection = list(chain.from_iterable(blob_list(prefix=p) for p in prefixes))

    script_pattern = re.compile(r"^slurm-(?P<path>\S+)-script-(?P<name>\S+)")
    for source in source_collection:
        if mounted_scripts:
            m = script_pattern.match(source.name)
        else:
            m = script_pattern.match(Path(source.name).name)

        if not m:
            log.warning(f"found blob that doesn't match expected pattern: {source.name}")
            continue
        path_parts = m["path"].split("-")
        path_parts[0] += ".d"
        stem, _, ext = m["name"].rpartition("_")
        filename = ".".join((stem, ext))

        path = Path(*path_parts, filename)
        fullpath = (dirs.custom_scripts / path).resolve()
        mkdirp(fullpath.parent)

        for par in path.parents:
            chown_slurm(dirs.custom_scripts / par)
        need_update = True

        if check_hash and fullpath.exists() and isinstance(source,storage.Blob):
            # TODO: MD5 reported by gcloud may differ from the one calculated here (e.g. if blob got gzipped),
            # consider using gCRC32C
            need_update = hash_file(fullpath) != source.md5_hash

        log.info(f"installing custom script: {path} from {source.name}")

        if isinstance(source,os.DirEntry):
            shutil.copy(source.path, fullpath) #Needs to be copied since mounted nfs is read-only
            chown_slurm(fullpath, mode=0o755)

        elif need_update:
            with fullpath.open("wb") as f:
                source.download_to_file(f)
            chown_slurm(fullpath, mode=0o755)

def compute_service(version="beta"):
    """Make thread-safe compute service handle
    creates a new Http for each request
    """
    credentials = get_credentials()
    dev_key = get_dev_key()

    def build_request(http, *args, **kwargs):
        new_http = set_user_agent(httplib2.Http(), USER_AGENT)
        if credentials is not None:
            new_http = google_auth_httplib2.AuthorizedHttp(credentials, http=new_http)
        return googleapiclient.http.HttpRequest(new_http, *args, **kwargs)

    ver = endpoint_version(ApiEndpoint.COMPUTE)
    if ver:
        version = ver

    ud = universe_domain()
    if ud and ud != DEFAULT_UNIVERSE_DOMAIN:
        discovery_opts = dict(
            client_options=ClientOptions(
                api_endpoint=f"https://compute.{ud}/compute/{version}/",
                universe_domain=ud,
            ),
            static_discovery=True,
        )
    else:
        discovery_opts = dict(
            discoveryServiceUrl=googleapiclient.discovery.DISCOVERY_URI,
            static_discovery=False,
            cache_discovery=False, # See https://github.com/googleapis/google-api-python-client/issues/299
        )

    log.debug(f"Using version={version} of Google Compute Engine API")
    return googleapiclient.discovery.build(
        "compute",
        version,
        requestBuilder=build_request,
        credentials=credentials,
        developerKey=dev_key,
        **discovery_opts,
    )

def storage_client() -> storage.Client:
    """
    Config-independent storage client
    """
    ud = universe_domain()
    api_endpoint = f"https://storage.{ud}" if (ud and ud != DEFAULT_UNIVERSE_DOMAIN) else None
    universe_domain_val = ud if (ud and ud != DEFAULT_UNIVERSE_DOMAIN) else None

    return storage.Client(
        client_options=ClientOptions(
            api_endpoint=api_endpoint,
            universe_domain=universe_domain_val,
        )
    )


class DeffetiveStoredConfigError(Exception):
    """
    Raised when config can not be loaded and assembled from bucket
    """
    pass


def _fill_cfg_defaults(cfg: NSDict) -> NSDict:
    hybrid_conf = cfg.hybrid_conf
    if not hybrid_conf:
        if not cfg.slurm_log_dir:
            cfg.slurm_log_dir = dirs.log
        if not cfg.slurm_bin_dir:
            cfg.slurm_bin_dir = slurmdirs.prefix / "bin"
        if not cfg.slurm_control_host:
            try:
                control_dns_name = instance_metadata("attributes/slurm_control_dns", silent=True)
                cfg.slurm_control_host = control_dns_name
            except MetadataNotFoundError:
                cfg.slurm_control_host = f"{cfg.slurm_cluster_name}-controller"
        if not cfg.slurm_control_host_port:
            cfg.slurm_control_host_port = "6820-6830"
    else:
        #Required values
        cfg.slurm_control_host = hybrid_conf.slurm_control_host
        #Default by terraform
        cfg.slurm_control_host_port = hybrid_conf.slurm_control_host_port
        #Default by python
        cfg.slurm_log_dir = hybrid_conf.slurm_log_dir if hybrid_conf.slurm_log_dir else dirs.log
        cfg.slurm_bin_dir = hybrid_conf.slurm_bin_dir if hybrid_conf.slurm_bin_dir else slurmdirs.prefix / "bin"
        #Optional values
        if hybrid_conf.slurm_control_addr:
            cfg.slurm_control_addr = hybrid_conf.slurm_control_addr
        if hybrid_conf.google_app_cred_path:
            cfg.google_app_cred_path = hybrid_conf.google_app_cred_path
    return cfg

@dataclass
class _ConfigBlobs:
    """
    "Private" class that represent a collection of GCS blobs for configuration
    """
    core: storage.Blob
    controller_addr: Optional[storage.Blob]
    partition: List[storage.Blob] = field(default_factory=list)
    nodeset: List[storage.Blob] = field(default_factory=list)
    nodeset_dyn: List[storage.Blob] = field(default_factory=list)
    login_group: List[storage.Blob] = field(default_factory=list)

    @property
    def hash(self) -> str:
        h = hashlib.md5()
        all = [self.core] + self.partition + self.nodeset + self.nodeset_dyn
        if self.controller_addr:
            all.append(self.controller_addr)
    
        # sort blobs so hash is consistent
        for blob in sorted(all, key=lambda b: b.name):
            # Fallback to blob_fetch if md5_hash is missing (can happen with CMEK/lists)
            hash_val = blob_fetch(blob.name).md5_hash if blob.md5_hash is None else blob.md5_hash
            # Fallback to crc32c or empty string if it's fundamentally CMEK encrypted
            safe_hash = hash_val or blob.crc32c or ""
            h.update(safe_hash.encode("utf-8"))
        return h.hexdigest()

@dataclass
class _ConfigFiles:
    """
    "Private" class that represent a collection of files for configuration
    """
    core: Path
    controller_addr: Optional[Path]
    partition: List[Path] = field(default_factory=list)
    nodeset: List[Path] = field(default_factory=list)
    nodeset_dyn: List[Path] = field(default_factory=list)
    login_group: List[Path] = field(default_factory=list)

def _list_config_blobs(bucket: Optional[str] = None) -> _ConfigBlobs:
    _, common_prefix = parse_bucket_uri(bucket) if bucket else _get_bucket_and_common_prefix()

    core: Optional[storage.Blob] = None
    controller_addr: Optional[storage.Blob] = None
    rest: Dict[str, List[storage.Blob]] = {"partition": [], "nodeset": [], "nodeset_dyn": [], "login_group": []}

    is_controller = bucket is None and instance_role() == "controller"

    for blob in blob_list(prefix="",bucket=bucket):
        if blob.name == f"{common_prefix}/config.yaml":
            core = blob
        if blob.name == f"{common_prefix}/controller_addr.yaml" and not is_controller:
            # Don't add this config blobs for controller to avoid "double reconfiguration":
            # Initially this file doesn't exist and produce later by `setup_controller`;
            # Appearance of this blob would trigger change in combined hash of config files;
            # Ignore existence of this file for controller, assume that
            # no other instance nodes will proceed with configuration until this file is created.
            controller_addr = blob
        for key in rest.keys():
            if blob.name.startswith(f"{common_prefix}/{key}_configs/"):
                rest[key].append(blob)

    if core is None:
        raise DeffetiveStoredConfigError(f"{common_prefix}/config.yaml not found in bucket")
    
    return _ConfigBlobs(core=core, controller_addr=controller_addr, **rest)

def _list_config_files() -> _ConfigFiles:
    file_dir = dirs.slurm_bucket_mount
    core: Optional[Path] = None
    controller_addr: Optional[Path] = None
    rest: Dict[str, List[Path]] = {"partition": [], "nodeset": [], "nodeset_dyn": [], "login_group": []}

    if Path(f"{file_dir}/config.yaml").exists():
        core = Path(f"{file_dir}/config.yaml")

    for key in rest.keys():
        for f in file_list(subpath=f"{key}_configs"):
            rest[key].append(f.path)

    if core is None:
        raise Exception(f"config.yaml was not found in mounted folder: {dirs.slurm_bucket_mount}") #Intentionally not using DeffetiveStoredConfigError as this is considered a fatal error
    
    return _ConfigFiles(core=core, controller_addr=None, **rest)

def _fetch_config(old_hash: Optional[str], bucket: Optional[str] = None) -> Optional[Tuple[NSDict, str]]:
    """Fetch config from bucket, returns None if no changes are detected."""
    blobs = _list_config_blobs(bucket=bucket)
    if Path(CONFIG_FILE).exists() and old_hash == blobs.hash:
        return None

    groups = [
        [blobs.core],
        [blobs.controller_addr] if blobs.controller_addr else [],
        blobs.partition,
        blobs.nodeset,
        blobs.nodeset_dyn,
        blobs.login_group,
    ]
    # One blob per nodeset; fetching thousands of them in sequence outlasts ResumeTimeout.
    # 10 workers matches the storage client's default HTTP connection pool.
    with ThreadPoolExecutor(max_workers=10) as exe:
        docs = iter(exe.map(lambda b: _yaml_load(b.download_as_text()), chain(*groups)))
        core, addr, partitions, nodesets, nodesets_dyn, login_groups = (
            [next(docs) for _ in g] for g in groups
        )

    return _assemble_config(
        core=core[0],
        controller_addr=addr[0] if addr else None,
        partitions=partitions,
        nodesets=nodesets,
        nodesets_dyn=nodesets_dyn,
        login_groups=login_groups,
    ), blobs.hash

def _fetch_mounted_config() -> NSDict:
    if not dirs.slurm_bucket_mount.is_mount():
        raise Exception(f"{dirs.slurm_bucket_mount} is not mounted")

    files = _list_config_files()

    def _load(files) -> List[Any]:
        file_yaml=[]
        for file in files:
            with open(file, "r") as f:
                file_yaml.append(_yaml_load(f.read()))
        return file_yaml

    return _assemble_config(
        core=_load([files.core])[0],
        controller_addr=None,
        partitions=_load(files.partition),
        nodesets=_load(files.nodeset),
        nodesets_dyn=_load(files.nodeset_dyn),
        login_groups=_load(files.login_group),
    )

def controller_lookup_self_ip() -> str:
    assert instance_role() == "controller"
    # Get IP of LAST network-interface
    # TODO: Consider change order of NICs definition, so right NIC is always @0.
    idx = instance_metadata("network-interfaces").split()[-1] # either `0/` or `1/`
    return instance_metadata(f"network-interfaces/{idx}ip")

def _assemble_config(
        core: Any,
        controller_addr: Optional[Any],
        partitions: List[Any],
        nodesets: List[Any],
        nodesets_dyn: List[Any],
        login_groups: List[Any],
    ) -> NSDict:
    cfg = NSDict(core)

    if cfg.controller_network_attachment:
        # lookup controller address
        if instance_role() == "controller":
            # ignore stored value of `controller_addr`, it will be overwritten during `setup_controller`
            cfg.slurm_control_addr = controller_lookup_self_ip()
        else:   
            if not controller_addr: 
                raise DeffetiveStoredConfigError("controller_addr.yaml not found in bucket")
            cfg.slurm_control_addr = controller_addr["slurm_control_addr"]

    # add partition configs
    for p_yaml in partitions:
        p_cfg = NSDict(p_yaml)
        assert p_cfg.get("partition_name"), "partition_name is required"
        p_name = p_cfg.partition_name
        assert p_name not in cfg.partitions, f"partition {p_name} already defined"
        cfg.partitions[p_name] = p_cfg

    # add nodeset configs
    ns_names = set()
    def _add_nodesets(yamls: List[Any], target: dict):
        for ns_yaml in yamls:
            ns_cfg = NSDict(ns_yaml)
            assert ns_cfg.get("nodeset_name"), "nodeset_name is required"
            ns_name = ns_cfg.nodeset_name
            assert ns_name not in ns_names, f"nodeset {ns_name} already defined"
            target[ns_name] = ns_cfg
            ns_names.add(ns_name)

    _add_nodesets(nodesets, cfg.nodeset)
    _add_nodesets(nodesets_dyn, cfg.nodeset_dyn)

    # validate that configs for all referenced nodesets are present
    for p in cfg.partitions.values():
        for ns_name in chain(p.partition_nodeset, p.partition_nodeset_dyn):
            if ns_name not in ns_names:
                raise DeffetiveStoredConfigError(f"nodeset {ns_name} not defined in config")
            
    for lg_yaml in login_groups:
        lg_cfg = NSDict(lg_yaml)
        assert lg_cfg.get("group_name"), "group_name is required"
        lg_name = lg_cfg.group_name
        assert lg_name not in cfg.login_groups
        cfg.login_groups[lg_name] = lg_cfg

    if instance_role() == "login":
        group = instance_login_group()
        if group not in cfg.login_groups:
            raise DeffetiveStoredConfigError(f"login group '{group}' does not exist in config")

    return _fill_cfg_defaults(cfg)

def fetch_config(bucket: Optional[str] = None) -> Tuple[bool, NSDict]:
    """
    Fetches config from bucket and saves it locally
    Returns True if new (updated) config was fetched
    """
    hash_file = Path(CONFIG_FILE).with_name(".config.hash")
    old_hash = hash_file.read_text() if hash_file.exists() else None
    
    if should_mount_slurm_bucket() and instance_role() != "controller":
        cfg = _fetch_mounted_config()
        CONFIG_FILE.write_text(yaml.dump(cfg, Dumper=Dumper))
        chown_slurm(CONFIG_FILE)
        return False, cfg
    
    cfg_and_hash = _fetch_config(old_hash=old_hash,bucket=bucket)
    
    if not cfg_and_hash:
        return False, _load_config()

    cfg, hash = cfg_and_hash
    hash_file.write_text(hash)
    chown_slurm(hash_file)
    CONFIG_FILE.write_text(yaml.dump(cfg, Dumper=Dumper))
    chown_slurm(CONFIG_FILE)
    return True, cfg

def owned_file_handler(filename):
    """create file handler"""
    chown_slurm(filename)
    return logging.handlers.WatchedFileHandler(filename, delay=True)

def get_log_path() -> Path:
    """
    Returns path to log file for the current script.
    e.g. resume.py -> /var/log/slurm/resume.log
    """
    cfg_log_dir = lookup().cfg.slurm_log_dir
    log_dir = Path(cfg_log_dir) if cfg_log_dir else dirs.log
    return (log_dir / Path(sys.argv[0]).name).with_suffix(".log")

def init_log_and_parse(parser: argparse.ArgumentParser) -> argparse.Namespace:
    parser.add_argument(
        "--debug",
        "-d",
        dest="loglevel",
        action="store_const",
        const=logging.DEBUG,
        default=logging.INFO,
        help="Enable debugging output",
    )
    parser.add_argument(
        "--trace-api",
        "-t",
        action="store_true",
        help="Enable detailed api request output",
    )
    args = parser.parse_args()
    lookup().hybrid_setup = getattr(args, 'hybrid', False)
    loglevel = args.loglevel
    if lookup().cfg.enable_debug_logging:
        loglevel = logging.DEBUG
    if args.trace_api:
        lookup().cfg.extra_logging_flags["trace_api"] = True
    # Configure root logger
    log_config:dict = {
        "version": 1,
        "disable_existing_loggers": True,
        "formatters": {
            "standard": {
                "format": "%(levelname)s: %(message)s",
            },
            "stamp": {
                "format": "%(asctime)s %(levelname)s: %(message)s",
            },
        },
        "handlers": {
            "stdout_handler": {
                "level": logging.DEBUG,
                "formatter": "standard",
                "class": "logging.StreamHandler",
                "stream": sys.stdout,
            }
        },
        "root": {
            "handlers": ["stdout_handler"],
            "level": loglevel,
        },
    }

    if not lookup().is_hybrid_setup: #Regular install
        log_config["handlers"]["file_handler"] = {
            "()":  owned_file_handler,
            "level": logging.DEBUG,
            "formatter": "stamp",
            "filename": get_log_path(),
        }
        log_config["root"]["handlers"].append("file_handler")

    # Apply logging configuration
    logging.config.dictConfig(log_config)

    sys.excepthook = _handle_exception

    return args


def log_api_request(request):
    """log.trace info about a compute API request"""
    if not lookup().cfg.extra_logging_flags.get("trace_api"):
        return
    # output the whole request object as pretty yaml
    # the body is nested json, so load it as well
    rep = json.loads(request.to_json())
    if rep.get("body", None) is not None:
        rep["body"] = json.loads(rep["body"])
    pretty_req = yaml.safe_dump(rep).rstrip()
    # label log message with the calling function
    log.debug(f"{inspect.stack()[1].function}:\n{pretty_req}")


def _handle_exception(exc_type, exc_value, exc_trace):
    """log exceptions other than KeyboardInterrupt"""
    if not issubclass(exc_type, KeyboardInterrupt):
        log.exception("Fatal exception", exc_info=(exc_type, exc_value, exc_trace))
    sys.__excepthook__(exc_type, exc_value, exc_trace)


def run(
    args,
    stdout=subprocess.PIPE,
    stderr=subprocess.PIPE,
    shell=False,
    timeout=None,
    check=True,
    universal_newlines=True,
    **kwargs,
):
    """Wrapper for subprocess.run() with convenient defaults"""
    if isinstance(args, list):
        args = list(filter(lambda x: x is not None, args))
        args = " ".join(args)
    if not shell and isinstance(args, str):
        args = shlex.split(args)
    log.debug(f"run: {args}")
    try:
        result = subprocess.run(
            args,
            stdout=stdout,
            stderr=stderr,
            shell=shell,
            timeout=timeout,
            check=check,
            universal_newlines=universal_newlines,
            **kwargs,
        )
    except (subprocess.CalledProcessError, subprocess.TimeoutExpired) as e:
        log_subprocess(e)
        raise
    log_subprocess(result)
    return result

def log_subprocess(subj: subprocess.CalledProcessError | subprocess.TimeoutExpired | subprocess.CompletedProcess) -> None:
    match subj:
        case subprocess.CompletedProcess(returncode=0):
            # Do not log successful runs, to not overwhelm logs (e.g. scontrol show jobs --json)
            # TODO: consider still doing it in DEBUG or trim output to few KBs. 
            return
        case subprocess.CompletedProcess(): # non-zero returncode
            log.error(f"Command '{subj.args}' returned exit status {subj.returncode}.")
        case subprocess.CalledProcessError() | subprocess.TimeoutExpired():
            log.error(str(subj))
        

    def normalize(out: None | str | bytes) -> None | str:
        """
        Turns stderr and stdout into string:
        > A bytes sequence, or a string if run() was called with an encoding, errors, or text=True. None if was not captured.
        """
        match out:
            case None:
                return None
            case str():
                return out.strip()
            case bytes():
                return out.decode().strip()
            case _:
                return repr(out)

    if stdout := normalize(subj.stdout):
        log.error(f"stdout: {stdout}")
    if stderr := normalize(subj.stderr):
        log.error(f"stderr: {stderr}")


def chown_slurm(path: Path, mode=None) -> None:
    if lookup().is_hybrid_setup:
        #In hybrid setup we do not want to chown to slurm as the host might not have slurm user
        return
    if path.exists():
        if mode:
            path.chmod(mode)
    else:
        mkdirp(path.parent)
        if mode:
            path.touch(mode=mode)
        else:
            path.touch()
    try:
        shutil.chown(path, user="slurm", group="slurm")
    except LookupError:
        log.warning(f"User 'slurm' does not exist. Cannot 'chown slurm:slurm {path}'.")
    except PermissionError:
        log.warning(f"Not authorized to 'chown slurm:slurm {path}'.")
    except Exception as err:
        log.error(err)


@contextmanager
def cd(path):
    """Change working directory for context"""
    prev = Path.cwd()
    os.chdir(path)
    try:
        yield
    finally:
        os.chdir(prev)


def cached_property(f):
    return property(lru_cache()(f))


def retry(max_retries: int, init_wait_time: float, warn_msg: str, exc_type: Type[Exception]):
    """Retries functions that raises the exception exc_type.
    Retry time is increased by a factor of two for every iteration.

    Args:
        max_retries (int): Maximum number of retries
        init_wait_time (float): Initial wait time in secs
        warn_msg (str): Message to print during retries
        exc_type (Exception): Exception type to check for
    """

    if max_retries <= 0:
        raise ValueError("Incorrect value for max_retries, must be >= 1")
    if init_wait_time <= 0.0:
        raise ValueError("Invalid value for init_wait_time, must be > 0.0")

    def decorator(f):
        @wraps(f)
        def wrapper(*args, **kwargs):
            retry = 0
            secs = init_wait_time
            captured_exc: Optional[BaseException] = None
            while retry < max_retries:
                try:
                    return f(*args, **kwargs)
                except exc_type as e:
                    captured_exc = e
                    log.warn(f"{warn_msg}, retrying in {secs}")
                    sleep(secs)
                    retry += 1
                    secs *= 2
            assert captured_exc
            raise captured_exc

        return wrapper

    return decorator


def separate(pred: Callable[[Any], bool], coll: Iterable[Any]) -> Tuple[List[Any], List[Any]]:
    """filter into 2 lists based on pred returning True or False
    returns ([False], [True])
    """
    res: Tuple[List[Any], List[Any]] = ([],[])
    for el in coll:
        res[pred(el)].append(el)
    return res


def chunked(iterable, n=API_REQ_LIMIT):
    """group iterator into chunks of max size n"""
    it = iter(iterable)
    while True:
        chunk = list(islice(it, n))
        if not chunk:
            return
        yield chunk

def groupby_unsorted(seq: Sequence[Any], key):
    indices = defaultdict(list)
    for i, el in enumerate(seq):
        indices[key(el)].append(i)
    for k, idxs in indices.items():
        yield k, (seq[i] for i in idxs)


@lru_cache(maxsize=32)
def find_ratio(a, n, s, r0=None):
    """given the start (a), count (n), and sum (s), find the ratio required"""
    if n == 2:
        return s / a - 1
    an = a * n
    if n == 1 or s == an:
        return 1
    if r0 is None:
        # we only need to know which side of 1 to guess, and the iteration will work
        r0 = 1.1 if an < s else 0.9

    # geometric sum formula
    def f(r):
        return a * (1 - r**n) / (1 - r) - s

    # derivative of f
    def df(r):
        rm1 = r - 1
        rn = r**n
        return (a * (rn * (n * rm1 - r) + r)) / (r * rm1**2)

    MIN_DR = 0.0001  # negligible change
    r = r0
    # print(f"r(0)={r0}")
    MAX_TRIES = 64
    for i in range(1, MAX_TRIES + 1):
        try:
            dr = f(r) / df(r)
        except ZeroDivisionError:
            log.error(f"Failed to find ratio due to zero division! Returning r={r0}")
            return r0
        r = r - dr
        # print(f"r({i})={r}")
        # if the change in r is small, we are close enough
        if abs(dr) < MIN_DR:
            break
    else:
        log.error(f"Could not find ratio after {MAX_TRIES}! Returning r={r0}")
        return r0
    return r


def backoff_delay(start, timeout=None, ratio=None, count: int = 0):
    """generates `count` waits starting at `start`
    sum of waits is `timeout` or each one is `ratio` bigger than the last
    the last wait is always 0"""
    # timeout or ratio must be set but not both
    assert (timeout is None) ^ (ratio is None)
    assert ratio is None or ratio > 0
    assert timeout is None or timeout >= start
    assert (count > 1 or timeout is not None) and isinstance(count, int)
    assert start > 0

    if count == 0:
        # Equation for auto-count is tuned to have a max of
        # ~int(timeout) counts with a start wait of <0.01.
        # Increasing start wait decreases count eg.
        # backoff_delay(10, timeout=60) -> count = 5
        count = int(
            (timeout / ((start + 0.05) ** (1 / 2)) + 2) // math.log(timeout + 2)
        )

    yield start
    # if ratio is set:
    # timeout = start * (1 - ratio**(count - 1)) / (1 - ratio)
    if ratio is None:
        ratio = find_ratio(start, count - 1, timeout)

    wait = start
    # we have start and 0, so we only need to generate count - 2
    for _ in range(count - 2):
        wait *= ratio
        yield wait
    yield 0
    return


ROOT_URL = "http://metadata.google.internal/computeMetadata/v1"
METADATA_TIMEOUT = 2
# Set once the metadata server turns out to be unreachable, so a host without
# one, an on-prem controller, does not wait for the same failure on every key.
_metadata_unreachable = False


class MetadataNotFoundError(Exception):
    pass


def _is_ephemeral_port_exhaustion(exc: BaseException) -> bool:
    """Return True if an exception stems from local EADDRNOTAVAIL rather than a missing server."""
    visited: set[int] = set()
    stack: List[BaseException] = [exc]
    while stack:
        cur = stack.pop()
        if id(cur) in visited:
            continue
        visited.add(id(cur))
        if (isinstance(cur, OSError) and cur.errno == errno.EADDRNOTAVAIL) or (
            "Cannot assign requested address" in str(cur)
        ):
            return True
        for child in (
            getattr(cur, "reason", None),
            getattr(cur, "__cause__", None),
            getattr(cur, "__context__", None),
            *getattr(cur, "args", ()),
        ):
            if isinstance(child, BaseException):
                stack.append(child)
    return False


def get_metadata(path:str, silent=False) -> str:
    """Get metadata relative to metadata/computeMetadata/v1"""
    HEADERS = {"Metadata-Flavor": "Google"}
    url = f"{ROOT_URL}/{path}"
    global _metadata_unreachable
    if _metadata_unreachable:
        raise MetadataNotFoundError(f"no metadata server, not fetching {url}")
    try:
        resp = requests_lib.get(url, headers=HEADERS, timeout=METADATA_TIMEOUT)
        resp.raise_for_status()
        return resp.text
    except requests_lib.exceptions.ConnectionError as e:
        # Local ephemeral port exhaustion (EADDRNOTAVAIL / Errno 99) is transient
        # and must not permanently poison _metadata_unreachable on a cloud VM.
        if not _is_ephemeral_port_exhaustion(e):
            _metadata_unreachable = True
        if not silent:
            log.warning(f"metadata server unreachable ({url}): {e}")
        raise MetadataNotFoundError(f"failed to get_metadata from {url}")
    except (requests_lib.exceptions.Timeout, requests_lib.exceptions.HTTPError):
        if not silent:
            log.warning(f"metadata not found ({url})")
        raise MetadataNotFoundError(f"failed to get_metadata from {url}")


@lru_cache(maxsize=None)
def instance_metadata(path: str, silent:bool=False) -> str:
    if lookup().is_hybrid_setup:
        return ""
    return get_metadata(f"instance/{path}", silent=silent)

def instance_role():
    return instance_metadata("attributes/slurm_instance_role")


def instance_login_group():
    return instance_metadata("attributes/slurm_login_group")


def natural_sort(text):
    def atoi(text):
        return int(text) if text.isdigit() else text

    return [atoi(w) for w in re.split(r"(\d+)", text)]


def to_hostlist(names: Iterable[str]) -> str:
    """
    Fast implementation of `hostlist` that doesn't invoke `scontrol`
    IMPORTANT:
    * Acts as `scontrol show hostlistsorted`, i.e. original order is not preserved
    * Achieves worse compression than `scontrol show hostlist` for some cases
    """
    pref = defaultdict(list)
    tokenizer = re.compile(r"^(.*?)(\d*)$")
    for name in filter(None, names):
        matches = tokenizer.match(name)
        assert matches, name
        p, s = matches.groups()
        pref[p].append(s)

    def _compress_suffixes(ss: List[str]) -> List[str]:
        cur, res = None, []

        def cur_repr():
            assert cur
            nums, strs = cur
            if nums[0] == nums[1]:
                return strs[0]
            return f"{strs[0]}-{strs[1]}"

        for s in sorted(ss, key=int):
            n = int(s)
            if cur is None:
                cur = ((n, n), (s, s))
                continue

            nums, strs = cur
            if n == nums[1] + 1:
                cur = ((nums[0], n), (strs[0], s))
            else:
                res.append(cur_repr())
                cur = ((n, n), (s, s))
        if cur:
            res.append(cur_repr())
        return res

    res = []
    for p in sorted(pref.keys()):
        sl = defaultdict(list)
        for s in pref[p]:
            sl[len(s)].append(s)
        cs = []
        for ln in sorted(sl.keys()):
            if ln == 0:
                res.append(p)
            else:
                cs.extend(_compress_suffixes(sl[ln]))
        if not cs:
            continue
        if len(cs) == 1 and "-" not in cs[0]:
            res.append(f"{p}{cs[0]}")
        else:
            res.append(f"{p}[{','.join(cs)}]")
    return ",".join(res)

@lru_cache(maxsize=None)
def to_hostnames(nodelist: str) -> List[str]:
    """make list of hostnames from hostlist expression"""
    if not nodelist:
        return []  # avoid degenerate invocation of scontrol
    if isinstance(nodelist, str):
        hostlist = nodelist
    else:
        hostlist = ",".join(nodelist)
    hostnames = run(f"{lookup().scontrol} show hostnames {hostlist}").stdout.splitlines()
    return hostnames


_RATE_LIMIT_ERRORS = (
    "Rate Limit Exceeded",
    "rateLimitExceeded",
    "Quota Exceeded",
    "Quota exceeded",
)
_TRANSIENT_RETRY_ERRORS = (
    "backendError",
    "Backend Error",
    "Internal Error",
    "Service Unavailable",
)
_TRANSIENT_RETRY_DELAYS = (1.0, 2.0, 4.0, 8.0)


def _http_status(exc: Any) -> Optional[int]:
    status = getattr(getattr(exc, "resp", None), "status", None)
    if status is None:
        return None
    try:
        return int(status)
    except (ValueError, TypeError):
        return None


def _is_rate_limit_exception(exc: Any) -> bool:
    status = _http_status(exc)
    if status in (400, 404, 409):
        return False
    if status == 429:
        return True
    msg = str(exc)
    return any(err in msg for err in _RATE_LIMIT_ERRORS)


def retry_exception(exc) -> bool:
    """return true for exceptions that should always be retried"""
    if not isinstance(exc, HttpError) and _is_ephemeral_port_exhaustion(exc):
        return True
    status = _http_status(exc)
    msg = str(exc)
    msg_lower = msg.lower()
    # Do not retry GCE capacity stockouts on HTTP 503; let callers handle them
    # (aligned with error_handler.py & slurmsync.py capacity codes, excluding
    # rate/quota limits such as rate_limit_exceeded and resource_exhausted).
    non_retryable_capacity = (
        "insufficientcapacity",
        "insufficient_capacity",
        "insufficient_resource_capacity",
        "sufficient capacity",
        "resourcepoolexhausted",
        "resource_pool_exhausted",
        "vm_min_count_not_reached",
        "does not have enough resources available",
        "resource pool is exhausted",
    )
    if any(tok in msg_lower for tok in non_retryable_capacity):
        return False

    if status is not None and 400 <= status < 500:
        # A 4xx is permanent, except a rate limit (429, or 403 with rate-limit text).
        if status == 429:
            return True
        return status == 403 and any(err in msg for err in _RATE_LIMIT_ERRORS)
    if status in (500, 502, 503, 504):
        return True
    return any(err in msg for err in _RATE_LIMIT_ERRORS + _TRANSIENT_RETRY_ERRORS)


def ensure_execute(request):
    """Handle rate limits, transient 5xx/port exhaustion, and socket timeouts."""
    last_exc: Optional[BaseException] = None
    transient_retries = 0
    for retry, wait in enumerate(backoff_delay(0.5, timeout=10 * 60, count=20)):
        try:
            return request.execute()
        except HttpError as e:
            if not retry_exception(e):
                raise
            last_exc = e
            if _is_rate_limit_exception(e):
                delay = wait * random.uniform(0.75, 1.25) if wait > 0 else 0
                log.warning(f"retry:{retry} '{e}'")
                if delay > 0:
                    sleep(delay)
                continue
            if wait == 0 or transient_retries >= len(_TRANSIENT_RETRY_DELAYS):
                raise
            delay = _TRANSIENT_RETRY_DELAYS[transient_retries] * random.uniform(0.75, 1.25)
            transient_retries += 1
            log.warning(f"retry:{retry} '{e}'")
            sleep(delay)
            continue

        except socket.timeout as e:
            last_exc = e
            if wait == 0 or transient_retries >= len(_TRANSIENT_RETRY_DELAYS):
                raise
            delay = _TRANSIENT_RETRY_DELAYS[transient_retries] * random.uniform(0.75, 1.25)
            transient_retries += 1
            log.warning(f"retry:{retry} socket timeout: {e}")
            sleep(delay)
            continue

        except Exception as e:
            if _is_ephemeral_port_exhaustion(e):
                last_exc = e
                if wait == 0 or transient_retries >= len(_TRANSIENT_RETRY_DELAYS):
                    raise
                delay = _TRANSIENT_RETRY_DELAYS[transient_retries] * random.uniform(0.75, 1.25)
                transient_retries += 1
                log.warning(f"retry:{retry} transient local port exhaustion: {e}")
                sleep(delay)
                continue
            log.error(e, exc_info=True)
            raise

    assert last_exc is not None
    raise last_exc


def batch_execute(requests, retry_cb=None, log_err=log.error, retry=True):
    """execute list or dict<req_id, request> as batch requests
    retry if retry_cb returns true
    with retry=False a failed request is not tried again
    """
    run_request = ensure_execute if retry else (lambda req: req.execute())
    # Custom universe domains (GCD / Sovereign Cloud) do not support BatchHttpRequest.
    if universe_domain() != DEFAULT_UNIVERSE_DOMAIN:
        assert retry_cb is None, "retry_cb not supported for non-default universe domains"
        if not isinstance(requests, dict):
            requests = {str(k): v for k, v in enumerate(requests)}
        done, failed = {}, {}
        with ThreadPoolExecutor(max_workers=32) as exe:
            future_to_rid = {exe.submit(run_request, req): rid for rid, req in requests.items()}
            for future in as_completed(future_to_rid):
                rid = future_to_rid[future]
                try:
                    done[rid] = future.result()
                except Exception as e:
                    log_err(f"compute request exception {rid}: {e}")
                    failed[rid] = (requests[rid], e)
        return done, failed

    BATCH_LIMIT = 1000
    MAX_BATCH_RETRIES = 12
    MAX_TRANSIENT_BATCH_RETRIES = 3
    if not isinstance(requests, dict):
        requests = {str(k): v for k, v in enumerate(requests)}  # rid generated here
    else:
        requests = dict(requests)
    done = {}
    failed = {}
    attempts: Dict[str, int] = defaultdict(int)
    transient_attempts: Dict[str, int] = defaultdict(int)
    cb_lock = threading.Lock()
    timestamps: List[float] = []
    rate_limited = False
    transient_error = False
    transient_wave = 0

    def batch_callback(rid, resp, exc):
        nonlocal rate_limited, transient_error
        if exc is not None:
            is_retryable = retry_exception(exc)
            is_rate_limit = is_retryable and _is_rate_limit_exception(exc)
            retry_attempt = None
            max_retries = MAX_BATCH_RETRIES if is_rate_limit else MAX_TRANSIENT_BATCH_RETRIES
            failed_now = False
            with cb_lock:
                can_retry = (
                    retry
                    and is_retryable
                    and attempts[rid] < MAX_BATCH_RETRIES
                    and (is_rate_limit or transient_attempts[rid] < MAX_TRANSIENT_BATCH_RETRIES)
                )
                if can_retry:
                    attempts[rid] += 1
                    if is_rate_limit:
                        rate_limited = True
                        retry_attempt = attempts[rid]
                    else:
                        transient_attempts[rid] += 1
                        transient_error = True
                        retry_attempt = transient_attempts[rid]
                else:
                    req = requests.pop(rid, None)
                    if req is not None:
                        failed[rid] = (req, exc)
                        failed_now = True
            if retry_attempt is not None:
                log.debug(
                    f"retrying compute request {rid} "
                    f"(attempt {retry_attempt}/{max_retries}): {exc}"
                )
            elif failed_now:
                log_err(f"compute request exception {rid}: {exc}")
        else:
            # if retry_cb is set, don't move to done until it returns false
            if retry_cb is None or not retry_cb(resp):
                with cb_lock:
                    requests.pop(rid, None)
                    done[rid] = resp

    def batch_request(reqs):
        batch = lookup().compute.new_batch_http_request(callback=batch_callback)
        for rid, req in reqs:
            batch.add(req, request_id=rid)
        return batch

    with ThreadPoolExecutor() as exe:
        while requests:
            if timestamps:
                timestamps = [stamp for stamp in timestamps if stamp > time()]
            if rate_limited:
                rate_limited = False
                transient_error = False
                transient_wave = 0
                if timestamps:
                    stamp = next(iter(timestamps))
                    wait = max(stamp - time(), 0)
                    log.warning(
                        f"batch_execute rate-limited; retrying {len(requests)} requests "
                        f"after {wait:.1f}s"
                    )
                    sleep(wait)
            elif transient_error:
                transient_error = False
                transient_wave += 1
                wait = 2.0 * (2 ** min(transient_wave - 1, 2))
                log.warning(
                    f"batch_execute retrying {len(requests)} requests after transient error; "
                    f"sleeping {wait:.1f}s"
                )
                sleep(wait)
            else:
                transient_wave = 0
            # up to API_REQ_LIMIT (2000) requests
            # in chunks of up to BATCH_LIMIT (1000)
            chunks = list(chunked(islice(requests.items(), API_REQ_LIMIT), BATCH_LIMIT))
            timestamps.append(time() + 100)
            futures = [exe.submit(run_request, batch_request(chunk)) for chunk in chunks]
            for chunk, future in zip(chunks, futures):
                exc = future.exception()
                if exc is None:
                    continue
                if not isinstance(exc, Exception):
                    raise exc
                # The whole batch call failed. Fail the requests of this batch that got
                # no response and keep going, so the caller still gets the other results.
                with cb_lock:
                    lost = [(rid, requests.pop(rid)) for rid, _ in chunk if rid in requests]
                    for rid, req in lost:
                        failed[rid] = (req, exc)
                log_err(f"compute batch request failed for {len(lost)} requests: {exc}")

    return done, failed


def get_operation_req(
    lkp: "Lookup",
    name: str,
    region: Optional[str] = None,
    zone: Optional[str] = None,
) -> Any:
    """Constructs a Compute Engine Operation get request with sanitized resource names."""
    op_name = to_leaf_name(name)
    if not op_name:
        raise ValueError(f"Invalid operation name: '{name}'")
    zone_leaf = to_leaf_name(zone)
    region_leaf = to_leaf_name(region)

    if zone_leaf:
        return lkp.compute.zoneOperations().get(
            project=lkp.project, zone=zone_leaf, operation=op_name
        )
    elif region_leaf:
        return lkp.compute.regionOperations().get(
            project=lkp.project, region=region_leaf, operation=op_name
        )
    return lkp.compute.globalOperations().get(
        project=lkp.project, operation=op_name
    )

def wait_request(operation, project: str):
    """makes the appropriate wait request for a given operation"""
    if "zone" in operation:
        req = lookup().compute.zoneOperations().wait(
            project=project,
            zone=trim_self_link(operation["zone"]),
            operation=operation["name"],
        )
    elif "region" in operation:
        req = lookup().compute.regionOperations().wait(
            project=project,
            region=trim_self_link(operation["region"]),
            operation=operation["name"],
        )
    else:
        req = lookup().compute.globalOperations().wait(
            project=project, operation=operation["name"]
        )
    return req


def wait_for_operation(operation) -> Dict[str, Any]:
    """wait for given operation"""
    project = parse_self_link(operation["selfLink"]).project
    wait_req = wait_request(operation, project=project)

    while True:
        result = ensure_execute(wait_req)
        if result["status"] == "DONE":
            log_errors = " with errors" if "error" in result else ""
            log.debug(
                f"operation complete{log_errors}: type={result['operationType']}, name={result['name']}"
            )
            return result



def getThreadsPerCore(template) -> int:
    if not template.machine_type.supports_smt:
        return 1
    return template.advancedMachineFeatures.threadsPerCore or 2


@retry(
    max_retries=9,
    init_wait_time=1,
    warn_msg="Temporary failure in name resolution",
    exc_type=socket.gaierror,
)
def host_lookup(host_name: str) -> str:
    return socket.gethostbyname(host_name)


# libyaml when available, same output as the pure Python dumper at a fraction of the time
class Dumper(getattr(yaml, "CSafeDumper", yaml.SafeDumper)):  # type: ignore
    """Add representers for pathlib.Path and NSDict for yaml serialization"""

    def __init__(self, *args, **kwargs):
        super().__init__(*args, **kwargs)
        self.add_representer(NSDict, self.represent_nsdict)
        self.add_multi_representer(Path, self.represent_path)

    @staticmethod
    def represent_nsdict(dumper, data):
        return dumper.represent_mapping("tag:yaml.org,2002:map", data.items())

    @staticmethod
    def represent_path(dumper, path):
        return dumper.represent_scalar("tag:yaml.org,2002:str", str(path))


@dataclass(frozen=True)
class ReservationDetails:
    project: str
    zone: str
    name: str
    policies: List[str] # names (not URLs) of resource policies
    bulk_insert_name: str # name in format suitable for bulk insert (currently identical to user supplied name in long format)
    deployment_type: Optional[str]
    reservation_mode: Optional[str]
    assured_count: int 
    delete_at_time: Optional[datetime]

    @property
    def dense(self) -> bool:
        return self.deployment_type == "DENSE"

    @property
    def calendar(self) -> bool:
        return self.reservation_mode == "CALENDAR"

@dataclass(frozen=True)
class TpuInfo:
    """Represents information about a TPU generation and chip count per node."""
    type: str
    tpus_per_node: int

@dataclass(frozen=True)
class FutureReservation:
    project: str
    zone: str
    name: str
    specific: bool
    start_time: datetime
    end_time: datetime
    reservation_mode: Optional[str]
    active_reservation: Optional[ReservationDetails]

    @property
    def calendar(self) -> bool:
        return self.reservation_mode == "CALENDAR"

@dataclass
class Job:
    id: int
    name: Optional[str] = None
    required_nodes: Optional[str] = None
    job_state: Optional[str] = None
    duration: Optional[timedelta] = None

@dataclass(frozen=True)
class NodeState:
    base: str
    flags: frozenset

class Lookup:
    """Wrapper class for cached data access"""

    def __init__(self, cfg):
        self._cfg = cfg
        self.hybrid_setup = False
        # Serializes first-call prefetch across mig_flex.resume_tpu_chunks() worker threads.
        self._prefetch_lock = threading.Lock()
        self._prefetch_attempted = False
        # Prefetched templates are kept in memory, so later lookups need no file read
        # and the prefetch still helps when file_cache falls back to NoCache.
        self._prefetched_templates: Dict[str, NSDict] = {}

    @property
    def cfg(self):
        return self._cfg

    @property
    def project(self):
        return self.cfg.project or authentication_project()

    @cached_property
    def control_addr(self) -> Optional[str]:
        return self.cfg.get("slurm_control_addr", None)

    @property
    def control_host(self):
        return (
            self.cfg.slurm_control_host
            or (self.hostname if self.is_controller else f"{self.cfg.slurm_cluster_name}-controller")
        )
    @cached_property
    def control_host_addr(self):
        return self.control_addr or (host_lookup(self.control_host) if self.control_host else None)

    @property
    def control_host_port(self):
        return self.cfg.slurm_control_host_port

    @property
    def endpoint_versions(self):
        return self.cfg.endpoint_versions

    @property
    def scontrol(self):
        return Path(self.cfg.slurm_bin_dir or "") / "scontrol"

    @cached_property
    def instance_role(self):
        return instance_role()

    @cached_property
    def instance_role_safe(self):
        try:
            role = self.instance_role
        except Exception as e:
            log.error(e)
            role = None
        return role

    @property
    def is_controller(self):
        return self.instance_role_safe == "controller"

    @property
    def is_login_node(self):
        return self.instance_role_safe == "login"

    @property
    def is_hybrid_setup(self):
        return self.hybrid_setup

    @cached_property
    def compute(self):
        # TODO evaluate when we need to use google_app_cred_path
        if self.cfg.google_app_cred_path:
            os.environ["GOOGLE_APPLICATION_CREDENTIALS"] = self.cfg.google_app_cred_path
        return compute_service()

    @cached_property
    def hostname(self):
        return socket.gethostname()

    @cached_property
    def hostname_fqdn(self):
        return socket.getfqdn()

    @cached_property
    def zone(self):
        return instance_metadata("zone")

    @cached_property
    def _nodeset_names(self) -> frozenset:
        # _node_desc runs once per node; rebuilding this per call was O(nodes x nodesets).
        return frozenset(
            getattr(ns, "nodeset_name", None)
            for ns in chain(self.cfg.nodeset.values(), self.cfg.nodeset_dyn.values())
        )

    @lru_cache(maxsize=None)
    def _node_desc(self, node_name: str) -> dict:
        """Get parts from node name"""
        if not node_name:
            node_name = self.hostname
        node_name_short = node_name.split(".")[0]

        if node_name_short.endswith("]"):
            idx = node_name_short.rfind("-[")
            if idx == -1:
                raise Exception(f"node name {node_name} is not valid")
            prefix = node_name_short[:idx]
            suffix = node_name_short[idx + 1 :]
        else:
            parts = node_name_short.rsplit("-", 1)
            if len(parts) != 2:
                raise Exception(f"node name {node_name} is not valid")
            prefix, suffix = parts
        
        cluster_name = self.cfg.slurm_cluster_name
        if not prefix.startswith(f"{cluster_name}-"):
            raise Exception(f"node name {node_name} does not start with cluster name {cluster_name}")
            
        matched_ns = prefix[len(cluster_name)+1:]

        if matched_ns not in self._nodeset_names:
            raise Exception(f"could not find nodeset {matched_ns} for node {node_name}")
            
        is_range = suffix.startswith("[") and suffix.endswith("]")
        
        return {
            "prefix": prefix,
            "cluster": cluster_name,
            "nodeset": matched_ns,
            "suffix": None if is_range else suffix,
            "range": suffix if is_range else None,
            "node": suffix
        }

    def node_prefix(self, node_name=None):
        return self._node_desc(node_name)["prefix"]

    def node_index(self, node: str) -> int:
        """ node_index("cluster-nodeset-45") == 45 """
        suff = self._node_desc(node)["suffix"]

        if suff is None:
            raise ValueError(f"Node {node} name does not end with numeric index")
        return int(suff)

    def node_nodeset_name(self, node_name=None):
        return self._node_desc(node_name)["nodeset"]

    def node_nodeset(self, node_name=None):
        nodeset_name = self.node_nodeset_name(node_name)
        return self.cfg.nodeset[nodeset_name]

    def is_nodeset_mig(self, nodeset_name: str) -> bool:
        """Returns True if a specific NodeSet is configured with or resolved to MIG."""
        nodeset = self.cfg.nodeset.get(nodeset_name)
        if not nodeset:
            return False
        dws_flex = nodeset.get("dws_flex") if isinstance(nodeset, dict) else getattr(nodeset, "dws_flex", None)
        if dws_flex:
            enabled = dws_flex.get("enabled", False) if isinstance(dws_flex, dict) else getattr(dws_flex, "enabled", False)
            if enabled:
                return False
        engine = nodeset.get("provisioning_engine") if isinstance(nodeset, dict) else getattr(nodeset, "provisioning_engine", None)
        if engine == "BULK_INSERT":
            return False
        if engine == "MIG":
            return True
        mig_name = nodeset.get("mig_name") if isinstance(nodeset, dict) else getattr(nodeset, "mig_name", None)
        if mig_name and not isinstance(mig_name, dict):
            return True
        return False

    def is_node_mig(self, node_name: str) -> bool:
        """Returns True if the node belongs to a MIG-backed NodeSet."""
        nodeset_name = self.node_nodeset_name(node_name)
        return self.is_nodeset_mig(nodeset_name)

    def mig_name(self, nodeset_name: str, index: int = 0) -> str:
        """Returns target MIG name for a given NodeSet, indexed from 0 for consistent scale expansion."""
        return f"{self.cfg.slurm_cluster_name}-{nodeset_name}-mig-{index}"

    def nodeset_slice_size(self, nodeset_name: str) -> int:
        """Returns the slice size (hosts per slice) for a given NodeSet.
        
        For accelerator topologies (e.g. A4X with 1x72), computes hosts per slice
        or reads slice_size from config. Defaults to 1000 for standard MIGs.
        """
        nodeset = self.cfg.nodeset.get(nodeset_name)
        if not nodeset:
            return 1000
        slice_val = nodeset.get("slice_size") if isinstance(nodeset, dict) else getattr(nodeset, "slice_size", None)
        if slice_val:
            try:
                return max(1, int(slice_val))
            except (ValueError, TypeError):
                pass
        topo = nodeset.get("accelerator_topology") if isinstance(nodeset, dict) else getattr(nodeset, "accelerator_topology", None)
        if topo:
            log.debug(f"slice_size not present in config for {nodeset_name}; computing from accelerator_topology {topo}")
            try:
                dims = [int(x) for x in topo.lower().strip().split("x")]
                if len(dims) == 2 and dims[0] > 0 and dims[1] > 0:
                    total_gpus = dims[0] * dims[1]
                    gpus_per_vm = 4
                    gpu_cnt = nodeset.get("gpu_count") if isinstance(nodeset, dict) else getattr(nodeset, "gpu_count", None)
                    if not gpu_cnt:
                        gpu_attr = nodeset.get("gpu") if isinstance(nodeset, dict) else getattr(nodeset, "gpu", None)
                        gpu_cnt = gpu_attr.get("count") if isinstance(gpu_attr, dict) else getattr(gpu_attr, "count", None)
                    if gpu_cnt:
                        gpus_per_vm = int(gpu_cnt)
                    else:
                        template_link = nodeset.get("instance_template") if isinstance(nodeset, dict) else getattr(nodeset, "instance_template", None)
                        if template_link:
                            try:
                                t_info = self.template_info(template_link)
                                if t_info and t_info.machine_type and t_info.machine_type.accelerators:
                                    gpus_per_vm = t_info.machine_type.accelerators[0].count
                            except Exception:
                                pass
                    return max(1, total_gpus // max(1, gpus_per_vm))
            except Exception as e:
                log.warning(f"Failed to calculate slice size from topology {topo} for {nodeset_name}: {e}")
        return 1000

    def node_mig_name(self, node_name: str) -> str:
        """Returns the specific MIG name for a given node."""
        nodeset_name = self.node_nodeset_name(node_name)
        idx = self.node_index(node_name)
        slice_size = self.nodeset_slice_size(nodeset_name)
        return self.mig_name(nodeset_name, index=idx // slice_size)

    def node_is_fr(self, node_name:str) -> bool:
        return bool(self.node_nodeset(node_name).future_reservation)

    def is_dormant_res_node(self, node_name:str) -> bool:
        fr = self.future_reservation(self.node_nodeset(node_name))
        res = self.nodeset_reservation(self.node_nodeset(node_name))
        
        if fr is None and res is None:
            return False
        
        if fr:
            return fr.active_reservation is None
        
        if res:
            if res.calendar:
                # If reservation is calendar based, check if it is past the delete_at_time
                if res.delete_at_time is not None and now() >= res.delete_at_time:
                    log.debug(f"DWS calendar reservation {res.bulk_insert_name} is past deletion time {res.delete_at_time}, skipping resume.")
                    return True

                # If assured_count is 0 do not resume nodes as they are not active yet
                if  res.delete_at_time is not None and res.assured_count <= 0:
                    log.debug(f"DWS calendar reservation {res.bulk_insert_name} is not active yet, skipping resume.")
                    return True
                
        return False    

    def node_is_dyn(self, node_name=None) -> bool:
        nodeset = self.node_nodeset_name(node_name)
        return self.cfg.nodeset_dyn.get(nodeset) is not None

    def node_is_gke(self, node_name=None) -> bool:
        return self.nodeset_is_gke(self.node_nodeset(node_name))

    def nodeset_is_gke(self, nodeset=None) -> bool:
        if hasattr(nodeset, 'get'):
            return "gke_nodepool" in nodeset
        return False

    def node_template(self, node_name=None) -> str:
        """ Self link of nodeset template """
        return self.node_nodeset(node_name).instance_template

    def node_template_info(self, node_name=None):
        return self.template_info(self.node_template(node_name))

    def node_region(self, node_name=None):
        nodeset = self.node_nodeset(node_name)
        return parse_self_link(nodeset.subnetwork).region

    def nodeset_accelerator_topology(self, nodeset_name: str) -> Optional[str]:
        return getattr(self.cfg.nodeset[nodeset_name], 'accelerator_topology', None)

    def nodeset_prefix(self, nodeset_name):
        return f"{self.cfg.slurm_cluster_name}-{nodeset_name}"

    def nodelist_range(self, nodeset_name: str, start: int, count: int) -> str:
        assert 0 <= start and 0 < count
        pref = self.nodeset_prefix(nodeset_name)
        if count == 1:
            return f"{pref}-{start}"
        return f"{pref}-[{start}-{start + count - 1}]"

    def static_dynamic_sizes(self, nodeset: NSDict) -> Tuple[int, int]:
        return (nodeset.node_count_static or 0, nodeset.node_count_dynamic_max or 0)

    def nodelist(self, nodeset) -> str:
        cnt = sum(self.static_dynamic_sizes(nodeset))
        if cnt == 0:
            return ""
        return self.nodelist_range(nodeset.nodeset_name, 0, cnt)

    def nodenames(self, nodeset) -> Tuple[Iterable[str], Iterable[str]]:
        pref = self.nodeset_prefix(nodeset.nodeset_name)
        s_count, d_count = self.static_dynamic_sizes(nodeset)
        return (
            (f"{pref}-{i}" for i in range(s_count)),
            (f"{pref}-{i}" for i in range(s_count, s_count + d_count)),
        )

    def power_managed_nodesets(self) -> Iterable[NSDict]:
        return self.cfg.nodeset.values()

    def is_power_managed_node(self, node_name: str) -> bool:
        try:
            ns = self.node_nodeset(node_name)
            if ns is None:
                return False
            idx = int(self._node_desc(node_name)["suffix"])
            return idx < sum(self.static_dynamic_sizes(ns))
        except Exception:
            return False

    def is_static_node(self, node_name: str) -> bool:
        if not self.is_power_managed_node(node_name):
            return False
        idx = int(self._node_desc(node_name)["suffix"])
        return idx < self.node_nodeset(node_name).node_count_static

    @lru_cache(maxsize=None)
    def slurm_nodes(self) -> Dict[str, NodeState]:
        def parse_line(node_line) -> Tuple[str, NodeState]:
            """turn node,state line to (node, NodeState)"""
            # state flags include: CLOUD, COMPLETING, DRAIN, FAIL, POWERED_DOWN,
            #   POWERING_DOWN
            node, fullstate = node_line.split(",")
            state = fullstate.split("+")
            state_tuple = NodeState(base=state[0], flags=frozenset(state[1:]))
            return (node, state_tuple)

        cmd = (
            f"{self.scontrol} show nodes | "
            r"grep -oP '^NodeName=\K(\S+)|\s+State=\K(\S+)' | "
            r"paste -sd',\n'"
        )
        node_lines = run(cmd, shell=True).stdout.rstrip().splitlines()
        nodes = {
            node: state
            for node, state in map(parse_line, node_lines)
            if "CLOUD" in state.flags or "DYNAMIC_NORM" in state.flags
        }
        return nodes

    def node_state(self, nodename: str) -> Optional[NodeState]:
        state = self.slurm_nodes().get(nodename)
        if state is not None:
            return state

        # state is None => Slurm doesn't know this node,
        # there are two reasons:
        # * happy:
        #   * node belongs to removed nodeset
        #   * node belongs to downsized portion of nodeset
        #   * dynamic node that didn't register itself
        # * unhappy:
        #   * there is a drift in Slurm and SlurmGCP configurations
        #   * `slurm_nodes` function failed to handle `scontrol show nodes`,
        #      TODO: make `slurm_nodes` robust by using `scontrol show nodes --json`
        # In either of "unhappy" cases it's too dangerous to proceed - abort slurmsync.
        try:
            ns = self.node_nodeset(nodename)
        except:
            log.info(f"Unknown node {nodename}, belongs to unknown nodeset")
            return None # Can't find nodeset, may be belongs to removed nodeset

        if self.node_is_dyn(nodename):
            log.info(f"Unknown node {nodename}, belongs to dynamic nodeset")
            return None # we can't make any judjment for dynamic nodes

        cnt = sum(self.static_dynamic_sizes(ns))
        if self.node_index(nodename) >= cnt:
            log.info(f"Unknown node {nodename}, out of nodeset size boundaries ({cnt})")
            return None # node belongs to downsized nodeset

        raise RuntimeError(f"Slurm does not recognize node {nodename}, potential misconfiguration.")


    @lru_cache(maxsize=1)
    def instances(self) -> Dict[str, Instance]:
        instance_information_fields = [
            "creationTimestamp",
            "name",
            "resourceStatus",
            "scheduling",
            "status",
            "labels.slurm_instance_role",
            "zone",
            "metadata",
        ]

        instance_fields = ",".join(sorted(instance_information_fields))
        fields = f"items.zones.instances({instance_fields}),nextPageToken"
        flt = f"labels.slurm_cluster_name={self.cfg.slurm_cluster_name} AND name:{self.cfg.slurm_cluster_name}-*"
        act = self.compute.instances()
        op = act.aggregatedList(project=self.project, fields=fields, filter=flt)

        instances = {}
        while op is not None:
            result = ensure_execute(op)
            for zone in result.get("items", {}).values():
                for jo in zone.get("instances", []):
                    inst = Instance.from_json(jo)
                    if inst.name in instances:
                        log.error(f"Duplicate VM name {inst.name} across multiple zones")
                    instances[inst.name] = inst
            op = act.aggregatedList_next(op, result)
        return instances

    def instance(self, instance_name: str) -> Optional[Instance]:
        return self.instances().get(instance_name)

    @lru_cache()
    def _get_reservation(self, project: str, zone: str, name: str) -> Any:
        """See https://cloud.google.com/compute/docs/reference/rest/v1/reservations"""
        req = self.compute.reservations().get(project=project, zone=zone, reservation=name)
        return ensure_execute(req)

    @lru_cache()
    def get_mig(self, project: str, region: str, self_link: str) -> Any:
        """https://cloud.google.com/compute/docs/reference/rest/v1/regionInstanceGroupManagers"""
        req = self.compute.regionInstanceGroupManagers().get(project=project, region=region, instanceGroupManager=self_link)
        return ensure_execute(req)

    @lru_cache()
    def get_mig_instances(self, project: str, region: str, self_link: str) -> Any:
        """Returns all managed instances for a given MIG, handling pagination."""
        all_instances = []
        page_token = None
        while True:
            req = (
                self.compute.regionInstanceGroupManagers()
                .listManagedInstances(
                    project=project,
                    region=region,
                    instanceGroupManager=self_link,
                    pageToken=page_token,
                )
            )
            res = ensure_execute(req)
            all_instances.extend(res.get("managedInstances", []) if isinstance(res, dict) else [])
            page_token = res.get("nextPageToken") if isinstance(res, dict) else None
            if not page_token:
                break
        return {"managedInstances": all_instances}

    @lru_cache()
    def get_mig_instance_names(self, project: str, region: str, self_link: str) -> Set[str]:
        """Returns the set of short instance names currently managed by a given MIG."""
        mig_insts = self.get_mig_instances(project, region, self_link)
        names: Set[str] = set()
        for m_inst in mig_insts.get("managedInstances", []):
            if not isinstance(m_inst, dict):
                continue
            inst_url = m_inst.get("instance") or ""
            inst_name = inst_url.split("/")[-1] if inst_url else ""
            if inst_name:
                names.add(inst_name)
            name = m_inst.get("name")
            if name:
                names.add(name)
        return names

    @lru_cache()
    def get_mig_repairing_instances(self, project: str, region: str, self_link: str) -> Set[str]:
        """Returns the set of instance names currently in REPAIRING state in a given MIG."""
        mig_insts = self.get_mig_instances(project, region, self_link)
        repairing: Set[str] = set()
        for m_inst in mig_insts.get("managedInstances", []):
            if not isinstance(m_inst, dict):
                continue
            if m_inst.get("currentAction") in ("REPAIRING", "RESTARTING", "RECREATING"):
                name = m_inst.get("name") or (m_inst.get("instance") or "").split("/")[-1]
                if name:
                    repairing.add(name)
        return repairing

    @lru_cache()
    def get_mig_creating_instances(self, project: str, region: str, self_link: str) -> Set[str]:
        """Returns the set of short instance names currently in CREATING state in a given MIG."""
        mig_insts = self.get_mig_instances(project, region, self_link)
        creating: Set[str] = set()
        for m_inst in mig_insts.get("managedInstances", []):
            if not isinstance(m_inst, dict):
                continue
            if m_inst.get("currentAction") in ("CREATING", "CREATING_WITHOUT_RETRIES"):
                name = m_inst.get("name") or (m_inst.get("instance") or "").split("/")[-1]
                if name:
                    creating.add(name)
        return creating

    @lru_cache()
    def get_mig_instance_errors(
        self, project: str, region: str, self_link: str
    ) -> Dict[str, Tuple[str, str, str]]:
        """Returns ``{instance_name: (currentAction, code, message)}`` for failing MIG slots.

        Reads ``lastAttempt.errors.errors`` from ``listManagedInstances()`` so error state
        tracks the active managed slot with zero extra GCE RPCs and without surfacing stale
        historical entries from ``listErrors()``. Healthy/booting slots (``currentAction``
        in ``NONE``/``VERIFYING``/``REFRESHING`` with ``instanceStatus`` in
        ``RUNNING``/``PROVISIONING``/``STAGING``) and tearing-down slots
        (``DELETING`` / ``ABANDONING``) are excluded.
        """
        mig_insts = self.get_mig_instances(project, region, self_link)
        errors: Dict[str, Tuple[str, str, str]] = {}
        for m_inst in mig_insts.get("managedInstances", []):
            if not isinstance(m_inst, dict):
                continue
            action = str(m_inst.get("currentAction") or "")
            inst_status = str(m_inst.get("instanceStatus") or "")
            if action in ("DELETING", "ABANDONING"):
                continue
            if action in ("NONE", "VERIFYING", "REFRESHING") and inst_status in (
                "RUNNING",
                "PROVISIONING",
                "STAGING",
            ):
                continue
            last_attempt = m_inst.get("lastAttempt")
            if not isinstance(last_attempt, dict):
                continue
            err_container = last_attempt.get("errors")
            if not isinstance(err_container, dict):
                continue
            err_list = err_container.get("errors")
            if not isinstance(err_list, list) or not err_list:
                continue
            first_err = err_list[0]
            if not isinstance(first_err, dict):
                continue
            code = str(first_err.get("code") or "UNKNOWN").strip() or "UNKNOWN"
            message = str(first_err.get("message") or "").strip()
            name = m_inst.get("name") or (m_inst.get("instance") or "").split("/")[-1]
            if name:
                errors[name] = (action, code, message)
        return errors

    def clear_mig_caches(self) -> None:
        """Clears cached MIG instance listings and derived repair/error lookups."""
        self.get_mig_instances.cache_clear()
        self.get_mig_instance_names.cache_clear()
        self.get_mig_repairing_instances.cache_clear()
        self.get_mig_creating_instances.cache_clear()
        self.get_mig_instance_errors.cache_clear()

    @lru_cache()
    def get_mig_list(
        self, project: str, region: Optional[str] = None, zone: Optional[str] = None
    ) -> Any:
        """https://cloud.google.com/compute/docs/reference/rest/v1/regionInstanceGroupManagers"""
        if zone:
            req = self.compute.instanceGroupManagers().list(project=project, zone=zone)
        else:
            req = self.compute.regionInstanceGroupManagers().list(project=project, region=region)
        return ensure_execute(req)

    @lru_cache()
    def _get_future_reservation(self, project:str, zone:str, name: str) -> Any:
        """See https://cloud.google.com/compute/docs/reference/rest/v1/futureReservations"""
        req = self.compute.futureReservations().get(project=project, zone=zone, futureReservation=name)
        return ensure_execute(req)

    def get_reservation_details(self, project:str, zone:str, name:str, bulk_insert_name:str) -> ReservationDetails:
        try:
            reservation = self._get_reservation(project, zone, name)
        except HttpError as e:
            if e.resp.status == 403:
                log.warning(f"Could not fetch reservation details for {project}/{zone}/{name}: {e}. Proceeding with minimal reservation settings.")
                return ReservationDetails(
                    project=project,
                    zone=zone,
                    name=name,
                    policies=[],
                    bulk_insert_name=bulk_insert_name,
                    deployment_type=None,
                    reservation_mode=None,
                    assured_count=0,
                    delete_at_time=None)
            raise e

        # Converts policy URLs to names, e.g.:
        # projects/111111/regions/us-central1/resourcePolicies/zebra -> zebra
        policies = [u.split("/")[-1] for u in reservation.get("resourcePolicies", {}).values()]

        return ReservationDetails(
            project=project,
            zone=zone,
            name=name,
            policies=policies,
            deployment_type=reservation.get("deploymentType"),
            reservation_mode=reservation.get("reservationMode"),
            assured_count=int(reservation.get("specificReservation", {}).get("assuredCount", 0)),
            delete_at_time=parse_gcp_timestamp(reservation.get("deleteAtTime")) if reservation.get("deleteAtTime") else None,
            bulk_insert_name=bulk_insert_name)

    def nodeset_reservation(self, nodeset: Any) -> Optional[ReservationDetails]:
        if not nodeset.reservation_name:
            return None

        zones = list(nodeset.zone_policy_allow or [])
        assert len(zones) == 1, "Only single zone is supported if using a reservation"
        zone = zones[0]

        regex = re.compile(r'^projects/(?P<project>[^/]+)/reservations/(?P<reservation>[^/]+)(/.*)?$')
        if not (match := regex.match(nodeset.reservation_name)):
            raise ValueError(
                f"Invalid reservation name: '{nodeset.reservation_name}', expected format is 'projects/PROJECT/reservations/NAME'"
            )

        project, name = match.group("project", "reservation")
        return self.get_reservation_details(project, zone, name, nodeset.reservation_name)

    def future_reservation(self, nodeset: Any) -> Optional[FutureReservation]:
        if not nodeset.future_reservation:
            return None

        active_reservation = None
        match = re.search(r'^projects/(?P<project>[^/]+)/zones/(?P<zone>[^/]+)/futureReservations/(?P<name>[^/]+)(/.*)?$', nodeset.future_reservation)
        assert match, f"Invalid future reservation name '{nodeset.future_reservation}'"
        project, zone, name = match.group("project","zone","name")
        fr = self._get_future_reservation(project,zone,name)

        start_time = parse_gcp_timestamp(fr["timeWindow"]["startTime"])
        end_time = parse_gcp_timestamp(fr["timeWindow"]["endTime"])

        if "autoCreatedReservations" in fr["status"] and (res:=fr["status"]["autoCreatedReservations"][0]):
            if start_time <= now() <=end_time:
                match = re.search(r'projects/(?P<project>[^/]+)/zones/(?P<zone>[^/]+)/reservations/(?P<name>[^/]+)(/.*)?$',res)
                assert match, f"Unexpected reservation name '{res}'"
                res_name = match.group("name")
                bulk_insert_name = f"projects/{project}/reservations/{res_name}"
                active_reservation = self.get_reservation_details(project, zone, res_name, bulk_insert_name)

        return FutureReservation(
            project=project,
            zone=zone,
            name=name,
            specific=fr["specificReservationRequired"],
            start_time=start_time,
            end_time=end_time,
            reservation_mode=fr.get("reservationMode"),
            active_reservation=active_reservation
        )

    _GPU_TOPOLOGY_NORMALIZED_RE = re.compile(r"^[1-9][0-9]*x[1-9][0-9]*\Z")

    def _nodeset_has_block_topology(self, ns_name: str) -> bool:
        ns = self.cfg.nodeset.get(ns_name)
        if not ns:
            return False
        topo = ns.accelerator_topology
        if not isinstance(topo, str):
            return False
        if topo == "1x72" and ns.reservation_name:
            return True
        return (
            self.is_nodeset_mig(ns_name)
            and not self.is_tpu_nodeset(ns_name)
            and bool(self._GPU_TOPOLOGY_NORMALIZED_RE.match(topo))
        )

    def has_block_topology(self, partition: NSDict) -> bool:
        if not partition.partition_nodeset:
            return False
        return all(self._nodeset_has_block_topology(ns) for ns in partition.partition_nodeset)

    def has_gke_nodesets(self) -> bool:
        return any(self.nodeset_is_gke(nodeset) for nodeset in self.cfg.nodeset.values())

    @lru_cache(maxsize=1)
    def machine_types(self):
        field_names = "name,zone,guestCpus,memoryMb,accelerators"
        fields = f"items.zones.machineTypes({field_names}),nextPageToken"

        machines: Dict[str, Dict[str, Any]] = defaultdict(dict)
        act = self.compute.machineTypes()
        op = act.aggregatedList(project=self.project, fields=fields)
        while op is not None:
            result = ensure_execute(op)
            machine_iter = chain.from_iterable(
                scope.get("machineTypes", []) for scope in result["items"].values()
            )
            for machine in machine_iter:
                name = machine["name"]
                zone = machine["zone"]
                machines[name][zone] = machine

            op = act.aggregatedList_next(op, result)
        return machines

    def machine_type(self, name: str) -> MachineType:
        custom_patt = re.compile(
            r"((?P<family>\w+)-)?custom-(?P<cpus>\d+)-(?P<mem>\d+)"
        )
        if match := custom_patt.match(name):
            return MachineType(
                name=name,
                guest_cpus=int(match.group("cpus")),
                memory_mb=int(match.group("mem")),
                accelerators=[],
            )

        machines = self.machine_types()
        if name not in machines:
            raise Exception(f"machine type {name} not found")
        per_zone = machines[name]
        assert per_zone
        return MachineType.from_json(
            next(iter(per_zone.values())) # pick the first/any zone
        )

    def _machine_conf(self, machine: MachineType, threads_per_core: int, visible_cores) -> NSDict:
        machine_conf = NSDict()
        machine_conf.boards = 1  # No information, assume 1
        machine_conf.sockets = machine.sockets
        # the value below for SocketsPerBoard must be type int
        machine_conf.sockets_per_board = machine_conf.sockets // machine_conf.boards
        machine_conf.threads_per_core = threads_per_core
        _div = 2 if threads_per_core == 1 else 1
        # Check if visibleCoreCount is specified in the instance template
        if visible_cores:
            machine_conf.cpus = int(visible_cores) * threads_per_core
        else:
            machine_conf.cpus = (
                int(machine.guest_cpus / _div) if machine.supports_smt else machine.guest_cpus
            )
        # Calculate cores_per_socket once for both cases
        machine_conf.cores_per_socket = (machine_conf.cpus // machine_conf.threads_per_core) // machine_conf.sockets
        # Because the actual memory on the host will be different than
        # what is configured (e.g. kernel will take it). From
        # experiments, about 16 MB per GB are used (plus about 400 MB
        # buffer for the first couple of GB's. Using 30 MB to be safe.
        gb = machine.memory_mb // 1024
        machine_conf.memory = machine.memory_mb - (400 + (30 * gb))
        return machine_conf

    def template_machine_conf(self, template_link):
        template = self.template_info(template_link)
        amf = template.get("advancedMachineFeatures")
        return self._machine_conf(
            template.machine_type,
            getThreadsPerCore(template),
            amf.get("visibleCoreCount") if amf else None,
        )

    def nodeset_machine_conf(self, nodeset) -> NSDict:
        """Return machine_conf floored to the smallest shape across instance_flexibility_policy."""
        base = self.template_machine_conf(nodeset.instance_template)

        policy = nodeset.get("instance_flexibility_policy") if isinstance(nodeset, dict) else getattr(nodeset, "instance_flexibility_policy", None)
        selections = (policy.get("instance_selections") if isinstance(policy, dict) else getattr(policy, "instance_selections", None)) if policy else None
        if not selections:
            return NSDict(base) if isinstance(base, dict) else copy.copy(base)

        template = self.template_info(nodeset.instance_template)
        amf = template.get("advancedMachineFeatures")
        amf_tpc = amf.get("threadsPerCore") if amf else None
        visible_cores = amf.get("visibleCoreCount") if amf else None

        sel_iter = selections.values() if isinstance(selections, dict) else selections
        confs = [base]
        for name in sorted({mt for sel in sel_iter for mt in ((sel.get("machine_types") if isinstance(sel, dict) else getattr(sel, "machine_types", None)) or [])}):
            try:
                mt = self.machine_type(name)
                mt_tpc = 1 if not mt.supports_smt else (int(amf_tpc) if amf_tpc else 2)
                mt_phys_cores = max(1, mt.guest_cpus // 2) if mt.supports_smt else mt.guest_cpus
                mt_visible_cores = min(int(visible_cores), mt_phys_cores) if visible_cores else None
                confs.append(
                    self._machine_conf(
                        mt,
                        mt_tpc,
                        mt_visible_cores,
                    )
                )
            except Exception as e:
                raise RuntimeError(
                    f"Cannot size nodeset {nodeset.nodeset_name}: failed to resolve fallback machine type {name}; "
                    "emitting the primary shape would DRAIN smaller fallback VMs"
                ) from e

        min_cpu_conf = min(
            confs,
            key=lambda c: (
                c.cpus,
                c.boards * c.sockets_per_board * c.cores_per_socket,
                c.sockets,
                c.threads_per_core,
            ),
        )
        smallest = NSDict(min_cpu_conf) if isinstance(min_cpu_conf, dict) else copy.copy(min_cpu_conf)
        min_sockets = min(c.sockets for c in confs)
        min_total_cores = min(c.boards * c.sockets_per_board * c.cores_per_socket for c in confs)
        min_tpc = min(c.threads_per_core for c in confs)
        if (
            smallest.sockets > min_sockets
            or (smallest.boards * smallest.sockets_per_board * smallest.cores_per_socket) > min_total_cores
            or smallest.threads_per_core > min_tpc
        ):
            smallest.sockets = min_sockets
            smallest.sockets_per_board = max(1, min_sockets // smallest.boards)
            smallest.cores_per_socket = max(1, min_total_cores // (smallest.boards * smallest.sockets_per_board))
            smallest.threads_per_core = min_tpc
            smallest.cpus = smallest.boards * smallest.sockets_per_board * smallest.cores_per_socket * smallest.threads_per_core
        smallest.memory = min(c.memory for c in confs)
        return smallest

    @staticmethod
    def _restore_cached_template(cached: Any) -> Optional[NSDict]:
        """Validate a cached JSON template dict and restore typed fields, or return None."""
        def _pos_int(v: Any) -> TypeGuard[int]:
            return isinstance(v, int) and not isinstance(v, bool) and v > 0

        if not isinstance(cached, dict):
            return None
        mt = cached.get("machine_type")
        if (
            not isinstance(mt, dict)
            or not isinstance(cached.get("machineType"), str)
            or not cached["machineType"]
        ):
            return None
        mt_name = mt.get("name")
        guest_cpus = mt.get("guest_cpus")
        memory_mb = mt.get("memory_mb")
        raw_accels = mt.get("accelerators", [])
        if (
            not isinstance(mt_name, str)
            or not mt_name
            or not _pos_int(guest_cpus)
            or not _pos_int(memory_mb)
            or not isinstance(raw_accels, list)
        ):
            return None
        guest_accels = cached.get("guestAccelerators")
        if guest_accels is not None and (
            not isinstance(guest_accels, list)
            or any(
                not isinstance(ga, dict)
                or not isinstance(ga.get("acceleratorType"), str)
                or not _pos_int(ga.get("acceleratorCount"))
                for ga in guest_accels
            )
        ):
            return None
        accelerators = []
        for a in raw_accels:
            if (
                not isinstance(a, dict)
                or not isinstance(a.get("type"), str)
                or not _pos_int(a.get("count"))
            ):
                return None
            accelerators.append(AcceleratorInfo(type=a["type"], count=a["count"]))
        template = NSDict(cached)
        template.machine_type = MachineType(
            name=mt_name,
            guest_cpus=guest_cpus,
            memory_mb=memory_mb,
            accelerators=accelerators,
        )
        template.gpu = get_template_gpu(template)
        return template

    def _hydrate_template_props(self, template_name: str, template_link: str, props: dict) -> NSDict:
        cleaned = dict(props)
        # metadata is not read by any script, drop it to keep the cached template small
        cleaned.pop("metadata", None)
        template = NSDict(cleaned)
        # name and link are not in properties, so stick them in
        template.name = template_name
        template.link = template_link
        template.machine_type = self.machine_type(template.machineType)
        template.gpu = get_template_gpu(template)
        return template

    def _template_get_req(self, template_name: str, template_link: str):
        region = get_self_link_component(template_link, "regions")
        if region is None:
            return self.compute.instanceTemplates().get(
                project=self.project, instanceTemplate=template_name
            )
        return self.compute.regionInstanceTemplates().get(
            project=self.project, region=region, instanceTemplate=template_name
        )

    def _prefetch_nodeset_templates(self, cache) -> None:
        """Fetch all uncached nodeset templates in one batch request.

        Runs once per Lookup and is best effort: a template that could not be
        fetched here is fetched on its own by template_info().
        """
        if self._prefetch_attempted:
            return
        with self._prefetch_lock:
            if self._prefetch_attempted:
                return
            try:
                nodesets = self.cfg.nodeset or {}
                if len(nodesets) <= 1:
                    return
                missing: Dict[str, str] = {}
                for ns in nodesets.values():
                    link = (
                        ns.get("instance_template")
                        if isinstance(ns, dict)
                        else getattr(ns, "instance_template", None)
                    )
                    if not isinstance(link, str) or not link:
                        continue
                    tname = trim_self_link(link)
                    if tname and tname not in missing and not self._restore_cached_template(cache.get(tname)):
                        missing[tname] = link
                if len(missing) <= 1:
                    return
                # Load the machine type list once here, so that a failing call ends the
                # prefetch instead of being repeated for every template.
                self.machine_types()
                reqs = {tname: self._template_get_req(tname, link) for tname, link in missing.items()}
                # No retries here: a template that fails is fetched by template_info(), which retries.
                done, _ = batch_execute(reqs, log_err=log.warning, retry=False)
                for tname, resp in done.items():
                    props = resp.get("properties") if isinstance(resp, dict) else None
                    if props is not None:
                        try:
                            tpl = self._hydrate_template_props(tname, missing[tname], props)
                            # Copy for the file cache first: once published, other threads can change tpl.
                            cached_tpl = tpl.to_dict()
                            self._prefetched_templates[tname] = tpl
                            cache.set(tname, cached_tpl)
                        except Exception as e:
                            log.warning(f"Failed to prefetch template {tname}: {e}")
            except Exception as e:
                log.warning(f"Failed to prefetch nodeset templates: {e}")
            finally:
                self._prefetch_attempted = True

    @lru_cache(maxsize=None)
    def template_info(self, template_link):
        template_name = trim_self_link(template_link)
        if mem_tpl := self._prefetched_templates.get(template_name):
            return mem_tpl
        cache = file_cache.cache("template_cache")

        if cached := self._restore_cached_template(cache.get(template_name)):
            return cached

        self._prefetch_nodeset_templates(cache)
        if mem_tpl := self._prefetched_templates.get(template_name):
            return mem_tpl
        if cached := self._restore_cached_template(cache.get(template_name)):
            return cached

        props = ensure_execute(self._template_get_req(template_name, template_link)).get("properties") or {}
        template = self._hydrate_template_props(template_name, template_link, props)
        cache.set(template_name, template.to_dict())
        return template

    def _parse_job_info(self, job_info: str) -> Job:
        """Extract job details"""
        if match:= re.search(r"JobId=(\d+)", job_info):
            job_id = int(match.group(1))
        else:
            raise ValueError(f"Job ID not found in the job info: {job_info}")

        if match:= re.search(r"TimeLimit=(?:(\d+)-)?(\d{2}):(\d{2}):(\d{2})", job_info):
          days, hours, minutes, seconds = match.groups()
          duration = timedelta(
              days=int(days) if days else 0,
              hours=int(hours),
              minutes=int(minutes),
              seconds=int(seconds)
          )
        else:
            duration = None

        if match := re.search(r"JobName=([^\n]+)", job_info):
            name = match.group(1)
        else:
            name = None

        if match := re.search(r"JobState=(\w+)", job_info):
            job_state = match.group(1)
        else:
            job_state = None

        if match := re.search(r"ReqNodeList=(\S+)", job_info):
            required_nodes = match.group(1)
        else:
            required_nodes = None

        return Job(id=job_id, duration=duration, name=name, job_state=job_state, required_nodes=required_nodes)

    @lru_cache
    def get_jobs(self) -> List[Job]:
        res = run(f"{self.scontrol} show jobs", timeout=30)

        return [
            self._parse_job_info(job)
            for job in re.split(r"\n\n+(?=JobId=\d+)", res.stdout.strip())
            if job.startswith("JobId=")
        ]

    @lru_cache
    def job(self, job_id: int) -> Optional[Job]:
        job_info = run(f"{self.scontrol} show jobid {job_id}", check=False).stdout.rstrip()
        if not job_info:
            return None

        return self._parse_job_info(job_info=job_info)

    @cached_property
    def slurm_version(self) -> str:
        """Get slurm version from slurmctld -V"""
        # A hybrid deployment host has no slurmctld to interrogate, so the
        # on-prem version has to be declared in hybrid_conf instead.
        hybrid_conf = self.cfg.get("hybrid_conf")
        if hybrid_conf and hybrid_conf.get("slurm_version"):
            return hybrid_conf.get("slurm_version")

        try:
            slurmctld_path = slurmdirs.prefix / "sbin" / "slurmctld"
            result = run(f"{slurmctld_path} -V")
            # The output is expected to be like "slurm 24.11.1"
            match = re.search(r'(\d+\.\d+)', result.stdout)
            if match:
                version = match.group(1)
                log.debug(f"Detected Slurm version: {version}")
                return version
        except Exception as e:
            log.error(f"Failed to get slurm version via slurmctld: {e}")

        log.warning("Failed to determine Slurm version, returning 'unknown'")
        return "unknown"

    @property
    def etc_dir(self) -> Path:
        return Path(self.cfg.output_dir or slurmdirs.etc)

    def controller_mount_server_ip(self) -> Optional[str]:
        return self.control_addr or self.control_host or (self.hostname if self.is_controller else None)

    def normalize_ns_mount(self, ns: Union[dict, NSMount]) -> NSMount:
        if isinstance(ns, NSMount):
            return ns

        server_ip = ns.get("server_ip") or "$controller"
        if server_ip == "$controller":
            server_ip = self.controller_mount_server_ip()

        return NSMount(
            server_ip=server_ip,
            local_mount=Path(ns["local_mount"]),
            local_mount_owner=ns.get("local_mount_owner"),
            local_mount_permissions=ns.get("local_mount_permissions"),
            remote_mount=Path(ns["remote_mount"]),
            fs_type=ns["fs_type"],
            mount_options=ns["mount_options"],
        )

    @property
    def munge_mount(self) -> NSMount:
        if self.cfg.munge_mount:
            mnt = self.cfg.munge_mount
            mnt.local_mount = mnt.local_mount or "/mnt/munge"
            return self.normalize_ns_mount(mnt)
        else:
            return NSMount(
                server_ip=self.controller_mount_server_ip(),
                local_mount=Path("/mnt/munge"),
                remote_mount=dirs.munge,
                fs_type="nfs",
                mount_options="defaults,hard,intr,_netdev",
            )

    @property
    def slurm_key_mount(self) -> NSMount:
        if self.cfg.slurm_key_mount:
            mnt = self.cfg.slurm_key_mount
            mnt.local_mount = mnt.local_mount or slurmdirs.key_distribution
            return self.normalize_ns_mount(mnt)
        else:
            return NSMount(
                server_ip=self.controller_mount_server_ip(),
                local_mount=slurmdirs.key_distribution,
                remote_mount=slurmdirs.key_distribution,
                fs_type="nfs",
                mount_options="defaults,hard,intr,_netdev",
            )

    def is_tpu_nodeset(self, nodeset_name: str) -> bool:
        """Checks if the nodeset uses a TPU machine type."""
        try:
            nodeset = self.cfg.nodeset.get(nodeset_name)
            if not nodeset or not isinstance(getattr(nodeset, "instance_template", None), str):
                return False
            template = self.template_info(nodeset.instance_template)
            family = template.machine_type.family.lower()
            return family.startswith("ct") or family.startswith("tpu")
        except Exception:
            log.exception("Failed to check if nodeset uses TPU")
            return False

    def is_tpu_partition(self, partition: NSDict) -> bool:
        """Checks if the partition contains a nodeset with a TPU machine type."""
        return any(self.is_tpu_nodeset(ns) for ns in partition.partition_nodeset)

    def is_tpu_node(self, nodename: str) -> bool:
        """Checks if the node machine type uses a TPU machine type."""
        try:
            return self.is_tpu_nodeset(self.node_nodeset_name(nodename))
        except Exception:
            return False

    def has_tpu_nodesets(self) -> bool:
        """Checks if any nodeset uses a TPU machine type."""
        return any(
            self.is_tpu_nodeset(n.nodeset_name)
            for n in self.cfg.nodeset.values()
        )

    def is_tpu_static_nodeset(self, nodeset_name: str) -> bool:
        if not self.is_tpu_nodeset(nodeset_name):
            return False
        nodeset = self.cfg.nodeset.get(nodeset_name)
        return bool(nodeset and self.static_dynamic_sizes(nodeset)[0] > 0)

    def is_tpu_static_partition(self, partition: NSDict) -> bool:
        return bool(partition.partition_nodeset) and all(
            self.is_tpu_static_nodeset(ns) for ns in partition.partition_nodeset
        )

    def is_tpu_dynamic_nodeset(self, nodeset_name: str) -> bool:
        """Checks if the nodeset is a dynamic TPU nodeset."""
        if not self.is_tpu_nodeset(nodeset_name):
            return False
        nodeset = self.cfg.nodeset.get(nodeset_name)
        return bool(nodeset and self.static_dynamic_sizes(nodeset)[1] > 0)

    def is_tpu_dynamic_partition(self, partition: NSDict) -> bool:
        """Checks if the partition is a dynamic TPU partition (all dynamic nodesets)."""
        return bool(partition.partition_nodeset) and all(
            self.is_tpu_dynamic_nodeset(ns) for ns in partition.partition_nodeset
        )

    def node_tpu_info(self, nodeset: NSDict) -> Optional[TpuInfo]:
        """
        Returns TPU mapping from instance template machine family to TPU
        generation and tpus per chip.
        """
        if not self.is_tpu_nodeset(nodeset.nodeset_name):
            return None
        machine_type = self.template_info(nodeset.instance_template).machine_type
        family = machine_type.family.lower()
        name = machine_type.name.lower()
        # Initial support is limited to TPU *-4t machine types
        if not name.endswith("-4t"):
            raise ValueError(
                f"Unsupported TPU machine type family: {name}"
            )
        if family.startswith(("ct5l", "ct5lp")):
            return TpuInfo(
                type="v5e",
                tpus_per_node=4,
            )
        elif family.startswith("ct5p"):
            return TpuInfo(
                type="v5p",
                tpus_per_node=4,
            )
        elif family.startswith("ct6e"):
            return TpuInfo(
                type="v6e",
                tpus_per_node=4,
            )
        elif family.startswith("tpu7x"):
            return TpuInfo(
                type="tpu7x",
                tpus_per_node=4,
            )
        else:
            raise ValueError(
                f"Unsupported TPU machine type family: {family}"
            )

    def get_tpu_chunk_size(self, ns: NSDict) -> int:
        """Calculates chunk size (number of nodes per block) for a TPU nodeset."""
        tpu_info = self.node_tpu_info(ns)
        chips_per_slice = (
            math.prod(int(p) for p in ns.accelerator_topology.lower().split("x"))
            if getattr(ns, "accelerator_topology", None)
            else 1
        )
        return max(1, chips_per_slice // (tpu_info.tpus_per_node if tpu_info else 1))

    def group_tpu_nodes_by_chunk_idx(
        self, nodes: Iterable[str], chunk_size: int
    ) -> Dict[int, List[str]]:
        """Groups TPU nodes safely into chunk dictionaries based on node index."""
        chunks_dict = defaultdict(list)
        for node in nodes:
            try:
                chunk_idx = self.node_index(node) // chunk_size
                chunks_dict[chunk_idx].append(node)
            except Exception:
                log.warning(f"Could not parse node index for {node}. Skipping.")
        return chunks_dict

    def remove_device_constrain_nodeset(self, nodeset_name: str) -> bool:
        """Checks if the nodeset uses a machine type requiring device constrain removal."""
        try:
            nodeset = self.cfg.nodeset.get(nodeset_name)
            if not nodeset or not isinstance(getattr(nodeset, "instance_template", None), str):
                return False
            template = self.template_info(nodeset.instance_template)
            return template.machine_type.family.lower().startswith(("tpu7x", "ct5p"))
        except Exception:
            log.exception("Failed to check if nodeset requires device constrain removal")
            return False

    def remove_device_constrain(self) -> bool:
        """Checks if any nodeset requires device constrain removal."""
        return any(
            self.remove_device_constrain_nodeset(n.nodeset_name)
            for n in self.cfg.nodeset.values()
        )

    def is_flex_node(self, node: str) -> bool:
        try:
            if self.is_tpu_node(node):
                return False
            nodeset = self.node_nodeset(node)
            if nodeset.dws_flex.use_bulk_insert:
                return False #For legacy flex support
            return bool(nodeset.dws_flex.enabled)
        except:
            return False

    def is_provisioning_flex_node(self, node:str) -> bool:
        if not self.is_flex_node(node):
            return False
        short_name = node.split(".")[0]
        if self.instance(short_name) is not None:
            return True

        nodeset = self.node_nodeset(short_name)
        zones = nodeset.zone_policy_allow
        assert len(zones) > 0
        region = self.node_region(short_name)

        potential_migs=[]
        mig_list=self.get_mig_list(self.project, region)
        
        if not mig_list or not mig_list.get("items"):
            return False

        for mig in mig_list["items"]:
            template = mig.get("instanceTemplate") or (mig.get("versions", [{}])[0].get("instanceTemplate") if mig.get("versions") else None)
            if not template:
                continue
            creating_count = mig.get("currentActions", {}).get("creating", 0) if mig.get("currentActions") else 0
            if trim_self_link(template) == trim_self_link(self.node_template(short_name)) and creating_count > 0:
                potential_migs.append(self.get_mig_instances(self.project, region, trim_self_link(mig["selfLink"])))

        if not potential_migs:
            return False

        for inst_group in potential_migs:
            for instance_collection in inst_group.get("managedInstances", []):
                inst_name = (
                    instance_collection.get("name")
                    or (instance_collection.get("instance") or "").split("/")[-1]
                )
                if short_name == inst_name and instance_collection.get("currentAction") == "CREATING":
                    return True
        return False
    
    def cluster_regions(self) -> list[str]:
        """
        Returns all regions used in cluster
        NOTE: only concerned with normal nodesets, 
        neither TPU, nor dynamic, nor login node, nor controller node are considered
        """
        res = set()
        for nodeset in self.cfg.nodeset.values():
            res.add(parse_self_link(nodeset.subnetwork).region)
        return list(res)



_lkp: Optional[Lookup] = None

def _yaml_load(text: str) -> Any:
    # libyaml when available, the pure Python loader takes seconds on a big config
    return yaml.load(text, Loader=getattr(yaml, "CSafeLoader", yaml.SafeLoader))

def _load_config() -> NSDict:
    return NSDict(_yaml_load(CONFIG_FILE.read_text()))

def lookup() -> Lookup:
    global _lkp
    if _lkp is None:
        try:
            cfg =  _load_config()
        except FileNotFoundError:
            log.error(f"config file not found: {CONFIG_FILE}")
            cfg = NSDict() # TODO: fail here, once all code paths are covered (mainly init_logging)
        _lkp = Lookup(cfg)
    return _lkp

def update_config(cfg: NSDict) -> None:
    global _lkp
    _lkp = Lookup(cfg)

def _is_target_controller_up(output: str, target_role: str) -> bool:
    """Check if a specific controller role ('primary' or 'backup') is UP in scontrol ping output."""
    role = target_role.lower()
    for line in output.splitlines():
        line_lower = line.lower()
        if f"({role}" in line_lower or f"{role} controller" in line_lower:
            is_up = any(s in line_lower for s in ("is up", ": up", "(up)"))
            is_down = any(s in line_lower for s in ("is down", ": down", "(down)"))
            if is_up and not is_down:
                return True
    return False


def wait_slurmctld_up(lkp: Lookup, timeout: float = 60) -> None:
    """Wait for local slurmctld daemon to respond to scontrol ping and report UP status.
    This ensures scontrol reconfigure does not fail due to slurmctld not being ready
    after a service restart.
    """
    log.info("Waiting for slurmctld to be fully up...")
    hostname = socket.gethostname().split(".")[0]
    backup_name = lkp.cfg.get("slurm_backup_controller_name")
    backup_short = backup_name.split(".")[0] if backup_name else ""
    is_backup = bool(backup_short) and (hostname == backup_short or hostname.endswith("-1"))
    target_role = "backup" if is_backup else "primary"

    for wait in backoff_delay(0.5, timeout=timeout):
        try:
            res = run(f"{lkp.scontrol} ping", check=False, timeout=5)
            output = (res.stdout + res.stderr).lower()
            if _is_target_controller_up(output, target_role):
                log.info(f"slurmctld ({target_role}) is fully up.")
                return
        except Exception as e:
            log.debug(f"scontrol ping check failed: {e}")
        if wait > 0:
            sleep(wait)
    raise TimeoutError(f"slurmctld ({target_role}) is not fully up after {timeout} seconds")


def scontrol_reconfigure(lkp: Lookup, restart: bool = True) -> None:
    """Make Slurm pick up regenerated configuration.

    Args:
        restart: also restart slurmctld. Needed when slurm.conf/cloud.conf
            content changed. A topology-only change is picked up by `scontrol
            reconfigure` alone, and restarting for it makes slurmctld falsely
            flag nodes that register during the restart as not responding.
    """
    if restart:
        log.info("Running systemctl restart slurmctld.service")
        run("sudo systemctl restart slurmctld.service", timeout=30)
        wait_slurmctld_up(lkp)
    log.info("Running scontrol reconfigure")
    run(f"{lkp.scontrol} reconfigure")


def is_active_controller(lkp: Lookup) -> bool:
    """Returns True if the local node is the currently active Slurm controller.
    In non-HA setups, always returns True for the controller.
    In HA setups, queries scontrol ping to check if local node is active primary or active takeover backup.
    """
    if not lkp.is_controller:
        return False

    backup_name = lkp.cfg.get("slurm_backup_controller_name")
    if not backup_name:
        return True

    hostname = socket.gethostname().split(".")[0]
    backup_short = backup_name.split(".")[0] if backup_name else ""
    is_backup_instance = (backup_short and hostname == backup_short) or hostname.endswith("-1")

    try:
        res = run(f"{lkp.scontrol} ping", check=False, timeout=5)
        output = (res.stdout + res.stderr).lower()

        primary_up = _is_target_controller_up(output, "primary")
        backup_up = _is_target_controller_up(output, "backup")

        if not is_backup_instance:
            return primary_up
        else:
            return (not primary_up) and backup_up
    except Exception as e:
        log.warning(f"Failed to query scontrol ping for HA active check: {e}")
        return not is_backup_instance


def slurm_version_gte(v1: str, v2: str) -> bool:
    """Returns true if v1 >= v2, expects YY.MM format"""
    try:
        v1_parts = v1.split('.')
        v2_parts = v2.split('.')
        v1_major, v1_minor = int(v1_parts[0]), int(v1_parts[1])
        v2_major, v2_minor = int(v2_parts[0]), int(v2_parts[1])
        return (v1_major, v1_minor) >= (v2_major, v2_minor)
    except (ValueError, IndexError):
        log.error(f"Could not parse Slurm versions '{v1}' or '{v2}'. Assuming older version.")
        return False
