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

"""VPC configuration and provisioning.

A network OFE creates is a Cluster Toolkit blueprint of modules/network/vpc
(network, subnets, Cloud Router and NAT, firewall rules) and
modules/network/private-service-access, deployed with `gcluster deploy` and
removed with `gcluster destroy`.

Private service access belongs to the network, as in the earlier Terraform
template: a network has one Service Networking connection, so every Cloud
SQL instance on it shares the one this blueprint creates. Created by a
cluster blueprint instead, a second Cloud SQL cluster would collide with the
first's, and destroying a cluster would try to remove the connection while
Cloud SQL still held it.

Subnets are read from the database when the blueprint is written, so
editing subnets needs no cloud call until "Apply Cloud Changes".
"""

import json
import logging
import secrets
from pathlib import Path

import yaml

from . import utils
from ..models import VirtualNetwork, VirtualSubnet

from website.settings import SITE_NAME

logger = logging.getLogger(__name__)

_GROUP = "primary"
_BLUEPRINT = "vpc.yaml"
# Same rules as the earlier Terraform template: SSH from anywhere, and all
# traffic between private (RFC 1918) addresses, whatever the subnet ranges.
_INTERNAL_RANGES = ["10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"]
# GCP resource names are at most 63 characters, and the vpc module names the
# network's resources after it. The sizing allows for its longest, the
# static Cloud NAT addresses "<network>-nat-ips-<region>-<index>" (region
# names reach 23 characters, "northamerica-northeast1"; 25 allowed). OFE
# networks use AUTO_ONLY NAT, which reserves none, but the bound is kept so
# no derived name can exceed 63. The firewall rules
# ("-fw-allow-iap-ingress", 21) are shorter.
_MAX_REGION_LEN = 25
_LONGEST_SUFFIX = len("-nat-ips-") + _MAX_REGION_LEN + len("-0")  # 36
# Network name = prefix + "-" + 6 hex characters.
_NAME_PREFIX_LEN = 63 - _LONGEST_SUFFIX - len("-abcdef")  # 20


def create_vpc(vpc: VirtualNetwork) -> None:
    """Prepare the network's folder and credential; nothing is created in
    the cloud until start_vpc."""
    base_dir = _base_dir(vpc)
    base_dir.mkdir(parents=True, exist_ok=True)
    # Owner-only: it holds the credential and the deployment's state.
    base_dir.chmod(0o700)
    utils.write_credentials_file(
        _credentials_file(vpc), f"{vpc.cloud_credential.detail}\n"
    )


class VPCDeploymentError(RuntimeError):
    """OFE cannot run gcluster for this network; the message says why."""


def start_vpc(vpc: VirtualNetwork) -> None:
    """Write the blueprint, then `gcluster create` and `gcluster deploy`."""
    try:
        _start_vpc(vpc)
    except Exception as err:
        logger.error("Deploying VPC %s failed", vpc.id, exc_info=err)
        # A failed deploy can leave some resources behind. "Unknown" keeps
        # Edit, Apply Cloud Changes and Destroy available instead of leaving
        # the network stuck in "Creating".
        vpc.cloud_state = "um"
        vpc.save()
        raise


def _start_vpc(vpc: VirtualNetwork) -> None:
    base_dir = _base_dir(vpc)
    _refuse_legacy_deployment(vpc)
    if not _credentials_file(vpc).exists():
        create_vpc(vpc)
    subnets = [s for s in vpc.subnets.all() if s.is_managed]
    if not subnets:
        # The vpc module would otherwise add a default subnet OFE does not
        # know about.
        raise _note_error(vpc, f"VPC {vpc.id} has no subnets to deploy.")

    # A first apply's names are only saved once `gcluster create` has
    # succeeded, just before `gcluster deploy`: a network with no cloud_id
    # has never been deployed, so has nothing to destroy.
    first_apply = not vpc.cloud_id
    if first_apply:
        # Stable across re-applies; random so a network never collides with
        # one from another OFE in the same project.
        vpc.cloud_id = (
            f"{vpc.name[:_NAME_PREFIX_LEN]}-{secrets.token_hex(3)}"
        )
    new_subnets = [s for s in subnets if not s.cloud_id]
    for subnet in new_subnets:
        subnet.cloud_id = _subnet_name(vpc, subnet)

    try:
        description = (
            f"OFE network {vpc.name}" if first_apply
            else _network_description(base_dir / _BLUEPRINT)
        )
        (base_dir / _BLUEPRINT).write_text(
            yaml.safe_dump(blueprint(vpc, subnets, description),
                           sort_keys=False),
            encoding="utf-8",
        )
        creds = _credentials_file(vpc)
        utils.run_gcluster(base_dir, "create", _BLUEPRINT, "-w",
                           credentials_file=creds)
    except Exception:
        if first_apply:
            vpc.cloud_id = ""
        for subnet in new_subnets:
            subnet.cloud_id = ""
        raise
    if first_apply:
        vpc.save()
    for subnet in new_subnets:
        subnet.save()

    utils.run_gcluster(base_dir, "deploy", vpc.cloud_id, "--auto-approve",
                       credentials_file=creds)

    for subnet in subnets:
        subnet.cloud_state = "m"
        subnet.save()
    vpc.cloud_state = "m"
    vpc.save()


def destroy_vpc(vpc: VirtualNetwork) -> None:
    try:
        _destroy_vpc(vpc)
    except Exception:
        # Some resources may remain. "Unknown" offers Destroy again rather
        # than leaving the network stuck in "Destroying".
        vpc.cloud_state = "um"
        vpc.save()
        raise
    vpc.cloud_state = "xm"
    vpc.save()


def _destroy_vpc(vpc: VirtualNetwork) -> None:
    base_dir = _base_dir(vpc)
    _refuse_legacy_deployment(vpc)
    if not vpc.cloud_id:
        # Never deployed: start_vpc saves the name only once `gcluster
        # create` has succeeded, just before `gcluster deploy`.
        logger.info("VPC %s was never deployed; nothing to destroy", vpc.id)
        return
    if not (base_dir / vpc.cloud_id).is_dir():
        # cloud_id is saved only after `gcluster create` wrote this folder,
        # so the network may exist (for example the OFE server was rebuilt).
        raise _note_error(vpc, (
            f"VPC {vpc.id} ({vpc.cloud_id}) has no gcluster deployment "
            f"folder at {base_dir / vpc.cloud_id} (for example after the OFE "
            f"server was rebuilt), so OFE cannot destroy it. "
            f"{_recovery_hint(vpc)}"
        ))
    utils.run_gcluster(base_dir, "destroy", vpc.cloud_id, "--auto-approve",
                       credentials_file=_credentials_file(vpc))


def unmanageable_reason(vpc: VirtualNetwork):
    """Why OFE cannot deploy, destroy or change the network's subnets, or
    None.

    Networks created by OFE before gcluster were a Terraform template in
    its folder with the same GCS state prefix as vpc.yaml uses now.
    Deploying vpc.yaml over that state would replace the live network and
    subnets, so OFE leaves such networks alone. The same goes for a deployed
    network whose vpc.yaml is gone (a rebuilt server): a blueprint written
    afresh could differ from the deployed one and recreate the network.
    Either network still exists and can still be used."""
    base_dir = _base_dir(vpc)
    blueprint_file = base_dir / _BLUEPRINT
    if blueprint_file.exists():
        return None
    if (base_dir / "main.tf").exists():
        return (
            f"VPC {vpc.id} was created by an earlier OFE release from a "
            f"Terraform template ({base_dir / 'main.tf'}). This release "
            f"deploys networks with gcluster and cannot take that network "
            f"over without recreating it. Manage it outside OFE, for example "
            f"`GOOGLE_APPLICATION_CREDENTIALS=\"$PWD/cloud_credentials\" "
            f"terraform destroy` in {base_dir} (see \"Networks created by an "
            f"earlier release\" in docs/admin_guide.md)."
        )
    if vpc.cloud_id:
        return (
            f"VPC {vpc.id} ({vpc.cloud_id}) was deployed, but its blueprint "
            f"{blueprint_file} is missing (for example after the OFE server "
            f"was rebuilt), so OFE cannot manage it without risking "
            f"recreating it. {_recovery_hint(vpc)}"
        )
    return None


def refuse_unmanageable(vpc: VirtualNetwork):
    """unmanageable_reason, also added to the network's log; checked before
    an operation claims the network, so it keeps its state."""
    reason = unmanageable_reason(vpc)
    if reason:
        _note_error(vpc, reason)
    return reason


def _refuse_legacy_deployment(vpc: VirtualNetwork) -> None:
    """The views refuse such networks before claiming them; this keeps
    gcluster away from one however it is reached."""
    reason = unmanageable_reason(vpc)
    if reason:
        raise _note_error(vpc, reason)


def _recovery_hint(vpc: VirtualNetwork) -> str:
    """How to remove a deployed network OFE cannot destroy. Deleting it in
    the console would miss its private service access, Cloud Router, NAT
    and firewall rules, and leave its state in the bucket (which stops
    `teardown.sh --delete-state-bucket`)."""
    try:
        where = (f" from state prefix "
                 f"{utils.terraform_state_prefix('vpc', vpc.id)}")
    except Exception:  # pylint: disable=broad-except
        where = ""
    return (
        f"Destroy network {vpc.cloud_id} and its resources{where} as in "
        f"\"Recovering resources after losing the service machine\" in "
        f"docs/admin_guide.md, then remove its record at /vpc/delete/{vpc.id} "
        f"(the portal offers Delete only for destroyed networks)."
    )


def _note_error(vpc: VirtualNetwork, message: str) -> VPCDeploymentError:
    """Log message, add it to the network's gcluster.log (shown on its
    page) and return the error to raise."""
    logger.error(message)
    try:
        log_file = get_log_file(vpc)
        log_file.parent.mkdir(parents=True, exist_ok=True)
        with log_file.open("a", encoding="utf-8") as log:
            log.write(f"\nOFE: {message}\n")
    except OSError:
        pass
    return VPCDeploymentError(message)


def _network_description(blueprint_file: Path):
    """The GCP description of a deployed network, from its blueprint: OFE's
    full VPC name when first applied, which the network name may shorten
    (_NAME_PREFIX_LEN). It never changes, as a new description would make
    the vpc module recreate the network.
    """
    # Errors are not caught on purpose: guessing a description for an
    # existing network would make the vpc module recreate it.
    bp = yaml.safe_load(blueprint_file.read_text(encoding="utf-8"))
    group = next(g for g in bp["deployment_groups"] if g["group"] == _GROUP)
    network = next(m for m in group["modules"] if m["id"] == "network")
    return network["settings"].get("network_description")


def blueprint(vpc: VirtualNetwork, subnets: list, description=None) -> dict:
    """The network's Cluster Toolkit blueprint."""
    project_id = json.loads(vpc.cloud_credential.detail)["project_id"]
    network = vpc.cloud_id
    network_settings = {
        "network_name": network,
        "subnetworks": [{
            "subnet_name": s.cloud_id,
            "subnet_region": s.cloud_region,
            "subnet_ip": s.cidr,
            "subnet_private_access": bool(s.private_google_access_enabled),
        } for s in subnets],
        "allowed_ssh_ip_ranges": ["0.0.0.0/0"],
        # Replaced by the wider rule below.
        "enable_internal_traffic": False,
        # As the earlier Terraform template: NAT addresses allocated on
        # demand, not static ones billed while idle.
        "nat_ip_allocate_option": "AUTO_ONLY",
    }
    if description:
        network_settings["network_description"] = description
    return {
        "blueprint_name": f"vpc-{vpc.id}",
        "terraform_backend_defaults": {
            "type": "gcs",
            "configuration": {
                "bucket": utils.get_terraform_state_bucket(),
                "prefix": utils.terraform_state_prefix("vpc", vpc.id),
            },
        },
        "vars": {
            "project_id": project_id,
            "deployment_name": network,
            "region": vpc.cloud_region,
            "labels": {"created_by": SITE_NAME},
        },
        "deployment_groups": [{
            "group": _GROUP,
            "modules": [{
                "id": "network",
                "source": "modules/network/vpc",
                "settings": network_settings,
            }, {
                # Named after the network (psconnect-<network>), which is
                # unique, by the module's default.
                "id": "private_service_access",
                "source": "modules/network/private-service-access",
                "use": ["network"],
            }, {
                # gcluster requires the vpc and private-service-access
                # modules to be used by another module of the blueprint;
                # this one holds OFE's internal traffic rule (network_name
                # comes from the vpc module, the PSA range from the other).
                "id": "internal_firewall",
                "source": "modules/network/firewall-rules",
                "use": ["network"],
                "settings": {
                    "use_subnetwork_data": False,
                    "ingress_rules": [_internal_firewall_rule(network)],
                },
            }],
        }],
    }


def _internal_firewall_rule(network: str) -> dict:
    return {
        "name": f"{network}-fw-allow-internal",
        "description": "allow traffic between private addresses and from "
                       "Google services on private service access",
        # The PSA range is usually within 10.0.0.0/8 already; listing it
        # keeps services such as Managed Lustre reachable if it is not.
        "source_ranges": _INTERNAL_RANGES
                         + ["$(private_service_access.cidr_range)"],
        "allow": [
            {"protocol": "tcp", "ports": ["0-65535"]},
            {"protocol": "udp", "ports": ["0-65535"]},
            {"protocol": "icmp"},
        ],
    }


def get_log_file(vpc: VirtualNetwork) -> Path:
    """The network's gcluster.log (every create, deploy and destroy)."""
    return _base_dir(vpc) / utils.GCLUSTER_LOG


# Service Networking's reason when a producer (Cloud SQL, for one) still
# holds the network's private service access connection.
_PSA_IN_USE = "FLOW_SN_DC_RESOURCE_PREVENTING_DELETE_CONNECTION"


def destroy_blocked_by_psa(vpc: VirtualNetwork) -> bool:
    """Whether the network's last gcluster command was a destroy that Service
    Networking refused because its private service access is still in use,
    typically by a Cloud SQL instance deleted only recently."""
    try:
        log = get_log_file(vpc).read_text(encoding="utf-8", errors="replace")
    except OSError:
        return False
    last = log.rpartition("\n$ gcluster ")[2]
    return last.startswith("destroy") and _PSA_IN_USE in last


def _subnet_name(vpc: VirtualNetwork, subnet: VirtualSubnet) -> str:
    return f"{vpc.cloud_id}-subnet-{subnet.id}"


def _base_dir(vpc: VirtualNetwork) -> Path:
    config = utils.load_config()
    return config["baseDir"] / "vpcs" / f"vpc_{vpc.id}"


def _credentials_file(vpc: VirtualNetwork) -> Path:
    return _base_dir(vpc) / "cloud_credentials"
