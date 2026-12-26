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

"""Cloud interrogation routines"""

import json
import logging
import time
from collections import defaultdict
from functools import lru_cache

import archspec.cpu
import google.cloud.exceptions
import googleapiclient.discovery
import googleapiclient.errors
import requests
from google.api_core.exceptions import Aborted, Conflict, PreconditionFailed
from google.cloud import storage as gcs
import google.cloud.secretmanager as secretmanager
from google.cloud.billing_v1.services import cloud_catalog
from google.oauth2 import service_account

logger = logging.getLogger(__name__)

gcp_machine_table = defaultdict(
    lambda: defaultdict(lambda: "x86_64"),
    {
        # General Purpose
        "e2": defaultdict(lambda: "x86_64"),
        "n2": defaultdict(lambda: "cascadelake"),
        "n2d": defaultdict(lambda: "zen2"),
        "n1": defaultdict(lambda: "x86_64"),
        "c3": defaultdict(lambda: "sapphirerapids"),
        "c3d": defaultdict(lambda: "zen2"),
        "c4": defaultdict(lambda: "emeraldrapids"),
        # Compute Optimized
        "c2": defaultdict(lambda: "cascadelake"),
        "c2d": defaultdict(
            lambda: "zen2"  # TODO: Should be zen3, but CentOS7 doesn't have
        ),  # a new enough kernel to recognize as such.
        "t2d": defaultdict(lambda: "zen2"),  # TODO: Should also be zen3
        "h3": defaultdict(lambda: "sapphirerapids"),
        # Memory Optimized
        "m2": defaultdict(lambda: "cascadelake"),
        "m1": defaultdict(
            lambda: "broadwell",
            {"megamem": "skylake_avx512", "ultramem": "broadwell"},
        ),
        # Accelerated
        "a2": defaultdict(lambda: "cascadelake"),
    },
)


def _get_arch_for_node_type_gcp(instance):
    try:
        family, group, _ = instance.split("-", maxsplit=2)
        return gcp_machine_table[family][group]
    except ValueError:
        logger.error(f"Invalid instance format: {instance}")
        return None
    except KeyError:
        logger.error(f"Keys not found in gcp_machine_table: {instance}")
        return None


def _get_gcp_client(credentials, service="compute", api_version="v1"):
    cred_info = json.loads(credentials)
    creds = service_account.Credentials.from_service_account_info(cred_info)
    return (
        cred_info["project_id"],
        googleapiclient.discovery.build(
            service, api_version, credentials=creds, cache_discovery=False
        ),
    )


def _get_vm_reservations(credentials, zone, ttl_hash=None):
    try:
        # logger.info(f"Fetching VM reservations for credentials: {credentials}, zone: {zone}")
        project, client = _get_gcp_client(credentials)

        req = client.reservations().list(project=project, zone=zone)
        resp = req.execute()

        if "items" not in resp:
            # logger.info("No reservations found")
            return {}

        data = {
            reservation["name"]: {
                "name": reservation["name"],
                "specificReservationRequired": reservation.get("specificReservationRequired", False),
                "status": reservation["status"],
                "instanceProperties": {
                    "machineType": reservation
                        .get("specificReservation", {})
                        .get("instanceProperties", {})
                        .get("machineType", ""),
                    "minCpuPlatform": reservation
                        .get("specificReservation", {})
                        .get("instanceProperties", {})
                        .get("minCpuPlatform", ""),
                    "availableCount": int(
                        reservation
                            .get("specificReservation", {})
                            .get("count", 0)
                    )
                },
                "shareSettings": reservation.get("shareSettings", {}),
            }
            for reservation in resp["items"]
        }

        # logger.info(f"Reservations data: {data}")
        return data
    except Exception as e:
        logger.error(f"Error fetching VM reservations: {e}")
        return {}

def get_vm_reservations(cloud_provider, credentials, unused_region, zone):
    if cloud_provider == "GCP":
        return _get_vm_reservations(credentials, zone, ttl_hash=_get_ttl_hash())
    else:
        raise Exception(f'Unsupported Cloud Provider "{cloud_provider}"')


@lru_cache
def _get_gcp_disk_types(
    credentials, zone, ttl_hash=None
):  # pylint: disable=unused-argument
    (project, client) = _get_gcp_client(credentials)

    req = client.diskTypes().list(project=project, zone=zone)
    resp = req.execute()
    return [
        {
            "description": x["description"],
            "name": x["name"],
            "minSizeGB": int(x["validDiskSize"].split("-")[0][:-2]),
            "maxSizeGB": int(x["validDiskSize"].split("-")[1][:-2]),
        }
        for x in resp.get("items", [])
    ]

def get_disk_types(cloud_provider, credentials, unused_region, zone):
    if cloud_provider == "GCP":
        return _get_gcp_disk_types(
            credentials, zone, ttl_hash=_get_ttl_hash()
        )
    else:
        raise Exception(f'Unsupport Cloud Provider "{cloud_provider}"')


@lru_cache
def _get_gcp_machine_types(
    credentials, zone, ttl_hash=None
):  # pylint: disable=unused-argument
    (project, client) = _get_gcp_client(credentials)

    # Fetch disk types dynamically
    disk_types = _get_gcp_disk_types(credentials, zone, ttl_hash=ttl_hash)
    disk_type_names = [disk_type["name"] for disk_type in disk_types]

    req = client.machineTypes().list(
        project=project, zone=zone, filter="isSharedCpu=False"
    )

    resp = req.execute()
    if "items" not in resp:
        return []

    invalid_disk_types = {
        "c4-": [
            "local-ssd", "pd-standard", "pd-balanced", "pd-ssd",
            "pd-extreme", "hyperdisk-ml", "hyperdisk-throughput"
        ],
        "c3-": [
            "pd-extreme", "pd-standard"
        ],
        "c3d-": [
            "pd-standard", "pd-extreme", "hyperdisk-extreme"
        ],
        "n4-": [
            "local-ssd", "pd-standard", "pd-balanced", "pd-ssd",
            "pd-extreme", "hyperdisk-extreme", "hyperdisk-ml",
            "hyperdisk-throughput"
        ],
        "n2-": [
            "hyperdisk-balanced", "hyperdisk-ml"
        ],
        "n2d-": [
            "pd-extreme", "hyperdisk-ml", "hyperdisk-balanced",
            "hyperdisk-extreme"
        ],
        "t2d-": [
            "pd-extreme", "local-ssd", "hyperdisk-balanced",
            "hyperdisk-ml", "hyperdisk-extreme"
        ],
        "t2a-": [
            "local-ssd", "pd-extreme", "hyperdisk-balanced",
            "hyperdisk-ml", "hyperdisk-extreme",
            "hyperdisk-throughput"
        ],
        "e2-": [
            "local-ssd", "pd-extreme", "hyperdisk-balanced",
            "hyperdisk-ml", "hyperdisk-extreme",
            "hyperdisk-throughput"
        ],
        "z3-": [
            "pd-extreme", "pd-standard", "hyperdisk-balanced",
            "hyperdisk-ml"
        ],
        "h3-": [
            "local-ssd", "pd-standard", "pd-ssd", "pd-extreme",
            "hyperdisk-ml", "hyperdisk-extreme"
        ],
        "c2-": [
            "pd-extreme", "hyperdisk-balanced", "hyperdisk-extreme",
            "hyperdisk-ml", "hyperdisk-throughput"
        ],
        "c2d-": [
            "pd-extreme", "hyperdisk-balanced", "hyperdisk-extreme",
            "hyperdisk-ml", "hyperdisk-throughput"
        ],
        "x4-": [
            "local-ssd", "pd-ssd", "pd-standard", "pd-balanced",
            "pd-extreme", "hyperdisk-ml", "hyperdisk-throughput"
        ],
        "m3-": [
            "hyperdisk-throughput", "hyperdisk-ml", "pd-standard"
        ],
        "m2-": [
            "local-ssd", "hyperdisk-ml", "hyperdisk-throughput"
        ],
        "m1-": [
            "hyperdisk-ml", "hyperdisk-throughput"
        ],
        "n1-": [
            "pd-extreme", "hyperdisk-balanced", "hyperdisk-ml",
            "hyperdisk-extreme", "hyperdisk-throughput"
        ],
        "a3-": [
            "pd-extreme", "pd-standard",
            "hyperdisk-balanced"
        ],
        "a2-": [
            "pd-extreme", "hyperdisk-throughput",
            "hyperdisk-balanced", "hyperdisk-extreme"
        ],
        "g2-": [
            "pd-extreme", "pd-standard", "hyperdisk-balanced",
            "hyperdisk-extreme"
        ]
    }

    def get_invalid_disk_types(machine_type_name):
        family = machine_type_name.split("-")[0] + "-"
        return invalid_disk_types.get(family, [])

    data = {
        mt["name"]: {
            "name": mt["name"],
            "family": mt["name"].split("-")[0],
            "memory": mt["memoryMb"],
            "vCPU": mt["guestCpus"],
            "arch": _get_arch_for_node_type_gcp(mt["name"]),
            "accelerators": {
                acc["guestAcceleratorType"]: {
                    "min_count": acc["guestAcceleratorCount"],
                    "max_count": acc["guestAcceleratorCount"],
                }
                for acc in mt.get("accelerators", [])
            },
            "invalid_disk_types": get_invalid_disk_types(mt["name"])
        }
        for mt in resp["items"]
    }

    # Grab the Accelerators
    accels = (
        client.acceleratorTypes()
        .list(project=project, zone=zone)
        .execute()
    )
    # Set N1-associated Accelerators
    n1_accels = {
        acc["name"]: {
            "description": acc["description"],
            "min_count": 0,
            "max_count": acc["maximumCardsPerInstance"],
        }
        for acc in accels.get("items", [])
        if "nvidia-tesla-a100" not in acc["name"]
    }
    for mach in data.keys():
        if data[mach]["family"] == "n1":
            data[mach]["accelerators"] = n1_accels
        # Fix up description for A100 (or others)
        elif data[mach]["accelerators"]:
            for acc_name in data[mach]["accelerators"].keys():
                items = [
                    x
                    for x in accels.get("items", [])
                    if x["name"] == acc_name
                ]
                if items:
                    data[mach]["accelerators"][acc_name]["description"] = (
                        items[0]["description"]
                    )

    # logger.info(data)

    return data


def _get_ttl_hash(seconds=3600 * 24):
    """Return the same value within `seconds` time period.

    Default to 1 day of caching
    """
    return round(time.time() / seconds)


def get_machine_types(cloud_provider, credentials, unused_region, zone):
    if cloud_provider == "GCP":
        return _get_gcp_machine_types(
            credentials, zone, ttl_hash=_get_ttl_hash()
        )
    else:
        raise Exception(f'Unsupport Cloud Provider "{cloud_provider}"')


def _get_arch_ancestry(arch):
    ancestry = {arch.name}
    for p in arch.parents:
        ancestry.update(_get_arch_ancestry(p))
    return ancestry


def get_common_arch(archs):
    archs = [archspec.cpu.TARGETS[a] for a in archs]
    common_arch_set = set.intersection(*[_get_arch_ancestry(a) for a in archs])
    if not common_arch_set:
        return None
    return max([archspec.cpu.TARGETS[a] for a in common_arch_set]).name


def get_arch_ancestry(arch_name):
    arch = archspec.cpu.TARGETS[arch_name]
    res = [arch_name]
    if arch.family != arch:
        for x in arch.parents:
            res.extend(get_arch_ancestry(x.name))
    return res


def get_arch_family(arch):
    return archspec.cpu.TARGETS[arch].family.name


def sort_architectures(arch_names):
    archs = [archspec.cpu.TARGETS[a] for a in arch_names]
    return [x.name for x in sorted(archs)]


@lru_cache
def _get_gcp_region_zone_info(
    credentials, ttl_hash=None
):  # pylint: disable=unused-argument
    (project, client) = _get_gcp_client(credentials)

    req = client.zones().list(project=project)
    results = defaultdict(list)
    while req is not None:
        resp = req.execute()
        for zone in resp["items"]:
            region = "-".join(zone["name"].split("-")[:-1])
            results[region].append(zone["name"])
        req = client.zones().list_next(
            previous_request=req, previous_response=resp
        )
    return results


def get_region_zone_info(cloud_provider, credentials):
    if cloud_provider == "GCP":
        return _get_gcp_region_zone_info(credentials, ttl_hash=_get_ttl_hash())
    else:
        raise Exception("Unsupported Cloud Provider")


def _get_gcp_subnets(credentials):
    (project, client) = _get_gcp_client(credentials)

    req = client.subnetworks().listUsable(project=project)
    results = req.execute()
    entries = results["items"]
    subnets = []
    for entry in entries:
        # subnet in the form of https://www.googleapis.com/compute/v1/projects/<project>/regions/<region>/subnetworks/<name>
        tokens = entry["subnetwork"].split("/")
        region = tokens[8]
        subnet = tokens[10]
        # vpc in the form of https://www.googleapis.com/compute/v1/projects/<project>/global/networks/<name>
        tokens = entry["network"].split("/")
        vpc = tokens[9]
        # cidr in standard form xxx.xxx.xxx.xxx/yy
        cidr = entry["ipCidrRange"]
        subnets.append([vpc, region, subnet, cidr])
    return subnets


def get_subnets(cloud_provider, credentials):
    if cloud_provider == "GCP":
        return _get_gcp_subnets(credentials)
    else:
        raise Exception("Unsupported Cloud Provider")


def _get_gcp_subnet_egress_info(credentials, region, subnet_name):
    """Report how a GCP subnet can reach Google APIs / the internet.

    Cluster nodes have no external IP, so during bootstrap they depend on the
    subnet having either Private Google Access (reaches Google APIs, including
    the control bucket) or a Cloud NAT on its network (reaches package
    mirrors). Returns a dict with keys ``found``, ``private_google_access``,
    ``cloud_nat`` and ``network``. ``found`` is False (and the booleans left
    False) when the subnet can't be read, so callers can fail open.
    """
    info = {
        "found": False,
        "private_google_access": False,
        "cloud_nat": False,
        "network": None,
    }
    (project, client) = _get_gcp_client(credentials)
    try:
        sn = (
            client.subnetworks()
            .get(project=project, region=region, subnetwork=subnet_name)
            .execute()
        )
    except Exception as e:  # noqa: BLE001 - best-effort probe, fail open
        logger.warning(
            "Could not read subnet %s in %s: %s", subnet_name, region, e
        )
        return info

    info["found"] = True
    info["private_google_access"] = bool(sn.get("privateIpGoogleAccess", False))
    info["network"] = sn.get("network")

    # A Cloud NAT lives on a Cloud Router in the subnet's region. Treat the
    # subnet as NAT-covered if a router on the same network has a NAT that
    # either covers all subnets or names this subnet explicitly.
    try:
        routers = []
        req = client.routers().list(project=project, region=region)
        while req is not None:
            resp = req.execute()
            routers.extend(resp.get("items", []))
            req = client.routers().list_next(
                previous_request=req, previous_response=resp
            )

        subnet_network = (info["network"] or "").split("/")[-1]
        for router in routers:
            router_network = router.get("network", "").split("/")[-1]
            if subnet_network and router_network != subnet_network:
                continue
            for nat in router.get("nats", []):
                mode = nat.get("sourceSubnetworkIpRangesToNat", "")
                if mode in (
                    "ALL_SUBNETWORKS_ALL_IP_RANGES",
                    "ALL_SUBNETWORKS_ALL_PRIMARY_IP_RANGES",
                ):
                    info["cloud_nat"] = True
                    break
                for nat_subnet in nat.get("subnetworks", []):
                    name = nat_subnet.get("name", "")
                    if name == subnet_name or name.endswith("/" + subnet_name):
                        info["cloud_nat"] = True
                        break
                if info["cloud_nat"]:
                    break
            if info["cloud_nat"]:
                break
    except Exception as e:  # noqa: BLE001 - best-effort probe, fail open
        logger.warning("Could not list Cloud Routers in %s: %s", region, e)

    return info


def get_subnet_egress_info(cloud_provider, credentials, region, subnet_name):
    if cloud_provider == "GCP":
        return _get_gcp_subnet_egress_info(credentials, region, subnet_name)
    else:
        raise Exception("Unsupported Cloud Provider")


_gcp_services_list = None
_gcp_compute_sku_list = None


def _get_gcp_instance_pricing(
    credentials,
    region,
    zone,
    instance_type,
    gpu_info=None
):
    global _gcp_services_list
    global _gcp_compute_sku_list

    creds = service_account.Credentials.from_service_account_info(
        json.loads(credentials)
    )
    catalog = cloud_catalog.CloudCatalogClient(credentials=creds)
    # Step one:  Find the Compute Engine service
    if not _gcp_services_list:
        _gcp_services_list = [
            x
            for x in catalog.list_services()
            if "Compute Engine" == x.display_name
        ]
    services = _gcp_services_list
    if len(services) != 1:
        raise Exception("Did not find Compute Engine Service")
    # Step two: Get all the SKUs associated with the Compute Engine service
    if not _gcp_compute_sku_list:
        _gcp_compute_sku_list = list(catalog.list_skus(parent=services[0].name))

    skus = [x for x in _gcp_compute_sku_list if region in x.service_regions]

    # To zero'th degree, pricing for an instance is made up of:
    #   # cores * Price/PerCore of instance semi-family
    #   # GB RAM * Price/GBhr of instance semi-family
    #   <OTHER THINGS - local SSD, GPUs, Tier 1 networking>  THESE ARE TODO
    #   # Disk Storage - Just assume a 20GB disk - that's what we currently get

    # Google's Billing API has SKUs, but the SKUs don't map to anything - you
    # can't get SKU info from the actual products. We have to look up sku's
    # with pricing info, and try to map the SKU's description to the actual
    # Compute infrastructure we're using.  We do have to look at the
    # "description" field, which feels hazardous and liable to change

    def price_expr_to_unit_price(expr):
        """Convert a "Price Expression" to a unit (hourly) price"""
        unit = expr.tiered_rates[0].unit_price
        return unit.units + (unit.nanos * 1e-9)

    def get_disk_price(disk_size, skus):
        def disk_sku_filter(elem):
            if elem.category.resource_family != "Storage":
                return False
            if elem.category.resource_group != "PDStandard":
                return False
            if region not in elem.service_regions:
                return False
            if not elem.description.startswith("Storage PD Capacity"):
                # Filter out 'Regional Storage PD Capacity...'
                return False
            return True

        disk_sku = [x for x in skus if disk_sku_filter(x)]
        if len(disk_sku) != 1:
            raise Exception("Failed to find singular appropriate disk")
        disk_price_expression = disk_sku[0].pricing_info[0].pricing_expression
        unit_price = price_expr_to_unit_price(disk_price_expression)
        disk_cost_per_month = disk_size * unit_price
        disk_cost_per_hr = disk_cost_per_month / (24 * 30)
        return disk_cost_per_hr

    def get_cpu_price(num_cores, instance_type, skus):
        instance_description_mapper = {
            "e2": "E2 Instance Core",
            "n2d": "N2D AMD Instance Core",
            "h3": "Compute optimized Core",
            "c3": "Compute optimized Core",
            "c4": "Compute optimized Core",
            "c2": "Compute optimized Core",
            "c2d": "C2D AMD Instance Core",
            "c3d": "C3D AMD Instance Core",
            "c4a": "C4A Arm Instance Core",
            "t2a": "T2A Arm Instance Core",
            "t2d": "T2D AMD Instance Core",
            "a2": "A2 Instance Core",
            "a3": "A3 Instance Core",
            "g2": "G2 Custom Instance Core",
            "m1": "Memory-optimized Instance Core",  # ??
            "m2": "Memory Optimized Upgrade Premium for Memory-optimized Instance Core",  # pylint: disable=line-too-long
            "m3": "Memory-optimized Instance Core",
            "n2": "N2 Instance Core",
            "n1": "Custom Instance Core",  # ??
            "n4": "N4 Custom Instance Core",
        }
        instance_class = instance_type.split("-")[0]
        if instance_class not in instance_description_mapper:
            raise NotImplementedError(
                "Do not yet have a price mapping for instance type "
                f"{instance_type}"
            )

        def cpu_sku_filter(elem):
            if elem.category.resource_family != "Compute":
                return False
            if elem.category.resource_group != "CPU":
                return False
            if elem.category.usage_type != "OnDemand":
                return False
            if region not in elem.service_regions:
                return False
            if "Sole Tenancy" in elem.description:
                return False
            if not elem.description.startswith(
                instance_description_mapper[instance_class]
            ):
                return False
            return True

        cpu_sku = [x for x in skus if cpu_sku_filter(x)]
        if len(cpu_sku) != 1:
            raise Exception("Failed to find singular appropriate cpu billing")
        cpu_price_expression = cpu_sku[0].pricing_info[0].pricing_expression
        unit_price = price_expr_to_unit_price(cpu_price_expression)
        cpu_price_per_hr = num_cores * unit_price
        return cpu_price_per_hr

    def get_mem_price(num_gb, instance_type, skus):
        instance_description_mapper = {
            "e2": "E2 Instance Ram",
            "n2d": "N2D AMD Instance Ram",
            "c2": "Compute optimized Ram",
            "c3": "Compute optimized Ram",
            "h3": "Compute optimized Ram",
            "c2d": "C2D AMD Instance Ram",
            "c3d": "C3D AMD Instance Ram",
            "c4a": "C4A Instance Ram",
            "t2a": "T2A Instance Ram",
            "c4": "C4 Instance RAM",
            "t2d": "T2D AMD Instance Ram",
            "a2": "A2 Instance Ram",
            "a3": "A3 Instance Ram",
            "g2": "G2 Custom Instance Ram",
            "m1": "Memory-optimized Instance Ram",
            "m2": "Memory-optimized Instance Ram",
            "m3": "Memory-optimized Instance Ram",  # ??
            "n2": "N2 Instance Ram",
            "n1": "Custom Instance Ram", # ??
            "n4": "N4 Instance Ram",
        }
        # TODO: Deal with 'Extended Instance Ram'
        instance_class = instance_type.split("-")[0]
        if instance_class not in instance_description_mapper:
            raise NotImplementedError(
                "Do not yet have a price mapping for instance type "
                f"{instance_type}"
            )

        def mem_sku_filter(elem):
            if elem.category.resource_family != "Compute":
                return False
            if elem.category.resource_group != "RAM":
                return False
            if elem.category.usage_type != "OnDemand":
                return False
            if region not in elem.service_regions:
                return False
            if "Sole Tenancy" in elem.description:
                return False
            if not elem.description.startswith(
                instance_description_mapper[instance_class]
            ):
                return False
            return True

        mem_sku = [x for x in skus if mem_sku_filter(x)]
        if len(mem_sku) != 1:
            raise Exception("Failed to find singular appropriate RAM billing")
        mem_price_expression = mem_sku[0].pricing_info[0].pricing_expression
        unit_price = price_expr_to_unit_price(mem_price_expression)
        ram_price_per_hr = num_gb * unit_price
        return ram_price_per_hr

    def get_accel_price(gpu_description, gpu_count, skus):
        def gpu_sku_filter(elem):
            if elem.category.resource_family != "Compute":
                return False
            if elem.category.resource_group != "GPU":
                return False
            if elem.category.usage_type != "OnDemand":
                return False
            return elem.description.lower().startswith(
                gpu_description.lower())

        gpu_sku = [x for x in skus if gpu_sku_filter(x)]

        if len(gpu_sku) != 1:
            raise Exception("Failed to find singular appropriate GPU billing")
        gpu_price_expression = gpu_sku[0].pricing_info[0].pricing_expression
        unit_price = price_expr_to_unit_price(gpu_price_expression)
        gpu_price_per_hr = gpu_count * unit_price
        return gpu_price_per_hr


    machine = _get_gcp_machine_types(credentials, zone)[instance_type]
    instance_price = (
        get_cpu_price(machine["vCPU"], instance_type, skus)
        + get_mem_price(machine["memory"] / 1024, instance_type, skus)
        # TODO: Actual disk size (20 is GHPC default)
        + get_disk_price(20.0, skus)
    )
    if gpu_info:
        (gpu_name, gpu_count) = gpu_info
        if gpu_count:
            # Need to map GPU name to GPU description for Pricing API
            try:
                gpu_desc = machine["accelerators"][gpu_name]["description"]
                instance_price += get_accel_price(gpu_desc, gpu_count, skus)
            except KeyError as err:
                raise Exception(
                    "Failed to map accelerator to instance"
                ) from err


    return instance_price


def get_instance_pricing(
    cloud_provider, credentials, region, zone, instance_type, gpu_info=None
):
    """Return price per hour for an instance"""
    if cloud_provider == "GCP":
        return _get_gcp_instance_pricing(
            credentials, region, zone, instance_type, gpu_info
        )
    else:
        raise Exception(f'Unsupported Cloud Provider "{cloud_provider}"')


def _same_iam_condition(cond_a, cond_b):
    def _norm(cond):
        if not cond:
            return None
        return (
            cond.get("title", ""),
            cond.get("description", ""),
            cond.get("expression", ""),
        )

    return _norm(cond_a) == _norm(cond_b)


def _member_matches(member, account):
    return member == account or member.startswith(f"deleted:{account}?")


def _update_bucket_iam_policy(bucket, mutator, max_retries=5):
    """Read-modify-write GCS bucket IAM policy (v3) with ETag conflict retry."""
    client = gcs.Client()
    try:
        gcs_bucket = client.get_bucket(bucket)
        for attempt in range(max_retries):
            policy = gcs_bucket.get_iam_policy(requested_policy_version=3)
            if not mutator(policy):
                return
            has_conditions = any(b.get("condition") for b in policy.bindings)
            if has_conditions or getattr(policy, "version", 0) >= 3:
                policy.version = 3
            try:
                gcs_bucket.set_iam_policy(policy)
                return
            except (PreconditionFailed, Conflict, Aborted):
                if attempt == max_retries - 1:
                    raise
                time.sleep(0.1 * (attempt + 1))
    finally:
        client.close()


def gcs_apply_bucket_acl(
    bucket, account, permission="roles/storage.objectViewer", condition=None
):

    logger.info(
        "Attempting to grant %s to gs://%s/ for user %s",
        permission,
        bucket,
        account,
    )

    def _mutate(policy):
        for binding in policy.bindings:
            if binding["role"] == permission and _same_iam_condition(
                binding.get("condition"), condition
            ):
                if account in binding["members"]:
                    return False
                binding["members"].add(account)
                return True
        new_binding = {"role": permission, "members": {account}}
        if condition:
            new_binding["condition"] = dict(condition)
        policy.bindings.append(new_binding)
        return True

    try:
        _update_bucket_iam_policy(bucket, _mutate)
    # Myriad errors could occur, none of them handleable so just log and move on
    except Exception as err:  # pylint: disable=broad-except
        logger.error("Failed to apply GCS Policy", exc_info=err)


def gcs_remove_bucket_acl(
    bucket, account=None, permission=None, condition_title_prefix=None
):
    """Remove account (including deleted: SA entries) and/or matching conditional bindings."""
    logger.info(
        "Attempting to revoke %s on gs://%s/ for user %s (condition prefix=%s)",
        permission or "all roles",
        bucket,
        account,
        condition_title_prefix,
    )

    def _mutate(policy):
        changed = False
        new_bindings = []
        for binding in policy.bindings:
            if permission is None or binding["role"] == permission:
                cond = binding.get("condition") or {}
                if (
                    condition_title_prefix
                    and (cond.get("title") or "").startswith(
                        condition_title_prefix
                    )
                ):
                    changed = True
                    continue
                if account is not None:
                    members = binding["members"]
                    to_remove = [
                        m for m in members if _member_matches(m, account)
                    ]
                    if to_remove:
                        for m in to_remove:
                            members.remove(m)
                        changed = True
                    if not members:
                        continue
            new_bindings.append(binding)
        if changed:
            policy.bindings[:] = new_bindings
        return changed

    try:
        _update_bucket_iam_policy(bucket, _mutate)
    except Exception as err:  # pylint: disable=broad-except
        logger.error("Failed to revoke GCS Policy", exc_info=err)


def gcs_upload_file(bucket, path, contents, extra_acl=None):
    extra_acl = extra_acl if extra_acl else []
    logger.info(
        "Attempting to upload to gs://%s/%s", bucket, path if path else ""
    )
    client = gcs.Client()
    gcs_bucket = client.bucket(bucket)
    blob = gcs_bucket.blob(path)
    blob.upload_from_string(contents)
    for acl in extra_acl:
        user = acl.get("user", None)
        permission = acl.get("permission", None)
        if user and permission:
            if permission in ["OWNER", "READER", "WRITER"]:
                blob.acl.user(user).grant(permission)
        blob.acl.save()
    client.close()


def gcs_fetch_file(bucket, paths):
    client = gcs.Client()
    gcs_bucket = client.bucket(bucket)
    results = {}
    for path in paths:
        try:
            logger.debug(
                "Attempting to download from gs://%s/%s",
                bucket,
                path if path else "",
            )
            blob = gcs_bucket.blob(path)
            results[path] = blob.download_as_text()
        except google.cloud.exceptions.NotFound as nf:
            logger.info(
                "Attempt failed (Not Found) to download {path}", exc_info=nf
            )
    client.close()
    return results


def gcs_get_blob(bucket, path):
    """Returns a blob object - it may or may not exist"""
    client = gcs.Client()
    gcs_bucket = client.bucket(bucket)
    return gcs_bucket.blob(path)


def get_gcp_workbench_region_zone_info(
    credentials, service="notebooks", api_version="v1"
):

    (project, nb) = _get_gcp_client(credentials, service, api_version)
    request = nb.projects().locations().list(name=f"projects/{project}")
    result = request.execute()
    locations = [x["locationId"] for x in result["locations"]]
    return locations


def get_gcp_filestores(credentials):
    """Returns an array of Filestore instance information
    E.g.
    [
      {'createTime': ...,
       'fileShares': [{'capacityGb': '2660', 'name': 'data'}],
       'name': 'projects/<project>/locations/<zone>/instances/<name>',
       'networks': [
        {'ipAddresses': ['10.241.201.242'],
         'modes': ['MODE_IPV4'],
         'network': '<network-name>',
         'reservedIpRange': '10.241.201.240/29'
         }
       ],
       'state': 'READY',
       'tier': 'PREMIUM'
      },
      ...
    ]
    """
    (project, client) = _get_gcp_client(credentials, "file", "v1")
    request = (
        client.projects()
        .locations()
        .instances()
        .list(parent=f"projects/{project}/locations/-")
    )
    result = request.execute()
    return result["instances"]


def get_secret_value(credentials_json, project_id, secret_name):
    """
    Retrieve the latest secret value from Google Secret Manager.

    Args:
        credentials_json (str): JSON string of the service account credentials.
        project_id (str): The GCP project where the secret is located.
        secret_name (str): The name of the secret (without 'projects/...').

    Returns:
        str: The secret value (decoded to UTF-8).
    """
    # Parse the JSON credentials
    creds_info = json.loads(credentials_json)
    creds = service_account.Credentials.from_service_account_info(creds_info)

    # Build the Secret Manager client
    client = secretmanager.SecretManagerServiceClient(credentials=creds)

    # Construct the resource name of the secret version to access
    # e.g. "projects/my-gcp-project/secrets/guacamole-auth-token/versions/latest"
    secret_version_path = f"projects/{project_id}/secrets/{secret_name}/versions/latest"

    # Access the secret
    response = client.access_secret_version(request={"name": secret_version_path})

    # Decode the secret payload
    secret_value = response.payload.data.decode("UTF-8")

    return secret_value


# IAP gateway (cluster_manager.iap_gateway)

def get_gcp_global_addresses(credentials):
    """Reserved, unused global external IPv4 addresses: [(address, name)].

    The ones a global load balancer, such as the IAP gateway, can
    take.
    """
    (project, client) = _get_gcp_client(credentials)
    addresses = []
    request = client.globalAddresses().list(project=project)
    while request is not None:
        response = request.execute()
        for entry in response.get("items", []):
            if (
                entry.get("addressType", "EXTERNAL") == "EXTERNAL"
                and entry.get("ipVersion", "IPV4") == "IPV4"
                and entry.get("status") == "RESERVED"
            ):
                addresses.append((entry["address"], entry["name"]))
        request = client.globalAddresses().list_next(request, response)
    return sorted(addresses, key=lambda item: item[1])


def get_backend_health(credentials, backend_service):
    """[(instance self link, health state)] for each endpoint of a global
    backend service, as its load balancer's health check last saw them
    (HEALTHY, UNHEALTHY, ...). Empty until the check has run; None if the
    backend service does not exist."""
    (project, client) = _get_gcp_client(credentials)
    try:
        service = client.backendServices().get(
            project=project, backendService=backend_service
        ).execute()
    except googleapiclient.errors.HttpError as err:
        if err.resp.status == 404:
            return None
        raise
    endpoints = []
    for backend in service.get("backends", []):
        response = client.backendServices().getHealth(
            project=project,
            backendService=backend_service,
            body={"group": backend["group"]},
        ).execute()
        endpoints.extend(
            (status.get("instance", ""), status.get("healthState", "UNKNOWN"))
            for status in response.get("healthStatus", [])
        )
    return endpoints


def get_instance_last_start(credentials, instance_link):
    """When an instance, by self link, last started (an RFC 3339 string), or
    None if it does not exist or has not started."""
    parts = instance_link.split("/")
    try:
        project = parts[parts.index("projects") + 1]
        zone = parts[parts.index("zones") + 1]
        name = parts[parts.index("instances") + 1]
    except (ValueError, IndexError):
        return None
    (_, client) = _get_gcp_client(credentials)
    try:
        instance = client.instances().get(
            project=project, zone=zone, instance=name
        ).execute()
    except googleapiclient.errors.HttpError as err:
        if err.resp.status == 404:
            return None
        raise
    return instance.get("lastStartTimestamp")


def get_managed_certificate_state(credentials, name):
    """A Certificate Manager certificate's state (ACTIVE, PROVISIONING,
    FAILED), or None if it does not exist."""
    (project, client) = _get_gcp_client(
        credentials, service="certificatemanager", api_version="v1"
    )
    try:
        certificate = client.projects().locations().certificates().get(
            name=f"projects/{project}/locations/global/certificates/{name}"
        ).execute()
    except googleapiclient.errors.HttpError as err:
        if err.resp.status == 404:
            return None
        raise
    return certificate.get("managed", {}).get("state")


# DNS-over-HTTPS: answers as the internet sees them, not as this host's
# resolver has cached them, and for record types the socket module cannot ask.
PUBLIC_DNS_URL = "https://dns.google/resolve"
_DNS_TYPE_CODES = {"A": 1, "CNAME": 5}


def get_public_dns_records(name, record_type):
    """The values a public resolver returns for a name, without trailing dots;
    an empty list if the name has no such record."""
    response = requests.get(
        PUBLIC_DNS_URL, params={"name": name, "type": record_type}, timeout=5
    )
    response.raise_for_status()
    answer = response.json()
    # Anything but NOERROR (0) or NXDOMAIN (3) means the lookup itself failed.
    if answer.get("Status") not in (0, 3):
        raise RuntimeError(f"DNS lookup of {name} failed: {answer}")
    return [
        entry["data"].rstrip(".").lower()
        for entry in answer.get("Answer", [])
        if entry.get("type") == _DNS_TYPE_CODES[record_type]
    ]
