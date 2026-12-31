# Copyright 2026 Google LLC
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

from typing import Optional, Type

import pytest
from mock import Mock, PropertyMock, call
from datetime import datetime, timezone, timedelta
import unittest

from common import TstNodeset, TstCfg, TstPartition # needed to import util
import file_cache
import util
from setup import check_slurmdbd_ready, check_sackd_ready
from util import NodeState, MachineType, AcceleratorInfo, UpcomingMaintenance, InstanceResourceStatus, FutureReservation, ReservationDetails
from google.api_core.client_options import ClientOptions  # noqa: E402
import httplib2
from googleapiclient.errors import HttpError # type: ignore
from util import NSDict

# Note: need to install pytest-mock

@pytest.mark.parametrize(
    "name,expected",
    [
        (
            "az-buka-23",
            {
                "cluster": "az",
                "nodeset": "buka",
                "node": "23",
                "prefix": "az-buka",
                "range": None,
                "suffix": "23",
            },
        ),
        (
            "az-buka-xyzf",
            {
                "cluster": "az",
                "nodeset": "buka",
                "node": "xyzf",
                "prefix": "az-buka",
                "range": None,
                "suffix": "xyzf",
            },
        ),
        (
            "az-buka-[2-3]",
            {
                "cluster": "az",
                "nodeset": "buka",
                "node": "[2-3]",
                "prefix": "az-buka",
                "range": "[2-3]",
                "suffix": None,
            },
        ),
    ],
)
def test_node_desc(name, expected):
    cfg = TstCfg(
        slurm_cluster_name="az",
        nodeset={"buka": TstNodeset(nodeset_name="buka")},
    )
    lkp = util.Lookup(cfg)
    assert lkp._node_desc(name) == expected


@pytest.mark.parametrize(
    "name,expected",
    [
        ("az-buka-23", 23),
        ("az-buka-0", 0),
        ("az-buka", Exception),
        ("az-buka-xyzf", ValueError),
        ("az-buka-[2-3]", ValueError),
    ],
)
def test_node_index(name, expected):
    cfg = TstCfg(
        slurm_cluster_name="az",
        nodeset={"buka": TstNodeset(nodeset_name="buka")},
    )
    lkp = util.Lookup(cfg)
    if  type(expected) is type and issubclass(expected, Exception):
        with pytest.raises(expected):
            lkp.node_index(name) 
    else:
        assert lkp.node_index(name) == expected


@pytest.mark.parametrize(
    "name",
    [
        "az-buka",
    ],
)
def test_node_desc_fail(name):
    with pytest.raises(Exception):
        util.lookup()._node_desc(name)


@pytest.mark.parametrize(
    "names,expected",
    [
        ("pedro,pedro-1,pedro-2,pedro-01,pedro-02", "pedro,pedro-[1-2,01-02]"),
        ("pedro,,pedro-1,,pedro-2", "pedro,pedro-[1-2]"),
        ("pedro-8,pedro-9,pedro-10,pedro-11", "pedro-[8-9,10-11]"),
        ("pedro-08,pedro-09,pedro-10,pedro-11", "pedro-[08-11]"),
        ("pedro-08,pedro-09,pedro-8,pedro-9", "pedro-[8-9,08-09]"),
        ("pedro-10,pedro-08,pedro-09,pedro-8,pedro-9", "pedro-[8-9,08-10]"),
        ("pedro-8,pedro-9,juan-10,juan-11", "juan-[10-11],pedro-[8-9]"),
        ("az,buki,vedi", "az,buki,vedi"),
        ("a0,a1,a2,a3,a4,a5,a6,a7,a8,a9,a10,a11,a12", "a[0-9,10-12]"),
        ("a0,a2,a4,a6,a7,a8,a11,a12", "a[0,2,4,6-8,11-12]"),
        ("seas7-0,seas7-1", "seas7-[0-1]"),
    ],
)
def test_to_hostlist(names, expected):
    assert util.to_hostlist(names.split(",")) == expected


@pytest.mark.parametrize(
    "api,ep_ver,expected",
    [
        (
            util.ApiEndpoint.BQ,
            "v1",
            ClientOptions(api_endpoint="https://bq.googleapis.com/v1/"),
        ),
        (
            util.ApiEndpoint.COMPUTE,
            "staging_v1",
            ClientOptions(api_endpoint="https://compute.googleapis.com/staging_v1/"),
        ),
        (
            util.ApiEndpoint.SECRET,
            "v1",
            ClientOptions(api_endpoint="https://secret_manager.googleapis.com/v1/"),
        ),
        (
            util.ApiEndpoint.STORAGE,
            "beta",
            ClientOptions(api_endpoint="https://storage.googleapis.com/beta/"),
        ),
    ],
)
def test_create_client_options(
    api: util.ApiEndpoint, ep_ver: str, expected: ClientOptions, mocker
):
    ud_mock = mocker.patch("util.universe_domain")
    ep_mock = mocker.patch("util.endpoint_version")
    ud_mock.return_value = "googleapis.com"
    ep_mock.return_value = ep_ver
    assert util.create_client_options(api).__repr__() == expected.__repr__()



@pytest.mark.parametrize(
        "nodeset,err",
        [
            (TstNodeset(reservation_name="projects/x/reservations/y"), AssertionError), # no zones
            (TstNodeset(
                reservation_name="projects/x/reservations/y",
                zone_policy_allow=["eine", "zwei"]), AssertionError), # multiples zones
            (TstNodeset(
                reservation_name="robin",
                zone_policy_allow=["eine"]), ValueError), # invalid name
            (TstNodeset(
                reservation_name="projects/reservations/y",
                zone_policy_allow=["eine"]), ValueError), # invalid name
            (TstNodeset(
                reservation_name="projects/x/zones/z/reservations/y",
                zone_policy_allow=["eine"]), ValueError), # invalid name
        ]
)
def test_nodeset_reservation_err(nodeset, err):
    lkp = util.Lookup(TstCfg())
    lkp._get_reservation = Mock()
    with pytest.raises(err):
        lkp.nodeset_reservation(nodeset)
    lkp._get_reservation.assert_not_called() # type: ignore

@pytest.mark.parametrize(
        "nodeset,policies,expected",
        [
            (TstNodeset(), [], None), # no reservation
            (TstNodeset(
                reservation_name="projects/bobin/reservations/robin",
                zone_policy_allow=["eine"]),
                [],
                util.ReservationDetails(
                    project="bobin",
                    zone="eine",
                    name="robin",
                    policies=[],
                    deployment_type=None,
                    reservation_mode=None,
                    assured_count=0,
                    delete_at_time=None,
                    bulk_insert_name="projects/bobin/reservations/robin")),
            (TstNodeset(
                reservation_name="projects/bobin/reservations/robin",
                zone_policy_allow=["eine"]),
                ["seven/wanders", "five/red/apples", "yum"],
                util.ReservationDetails(
                    project="bobin",
                    zone="eine",
                    name="robin",
                    policies=["wanders", "apples", "yum"],
                    deployment_type=None,
                    reservation_mode=None,
                    assured_count=0,
                    delete_at_time=None,
                    bulk_insert_name="projects/bobin/reservations/robin")),
            (TstNodeset(
                reservation_name="projects/bobin/reservations/robin/snek/cheese-brie-6",
                zone_policy_allow=["eine"]),
                [],
                util.ReservationDetails(
                    project="bobin",
                    zone="eine",
                    name="robin",
                    policies=[],
                    deployment_type=None,
                    reservation_mode=None,
                    assured_count=0,
                    delete_at_time=None,
                    bulk_insert_name="projects/bobin/reservations/robin/snek/cheese-brie-6")),

        ])

def test_nodeset_reservation_ok(nodeset, policies, expected):
    lkp = util.Lookup(TstCfg())
    lkp._get_reservation = Mock()

    if not expected:
        assert lkp.nodeset_reservation(nodeset) is None
        lkp._get_reservation.assert_not_called() # type: ignore
        return

    lkp._get_reservation.return_value = { # type: ignore
        "resourcePolicies": {i: p for i, p in enumerate(policies)},
    }
    assert lkp.nodeset_reservation(nodeset) == expected
    lkp._get_reservation.assert_called_once_with(expected.project, expected.zone, expected.name) # type: ignore

@pytest.mark.parametrize(
    "job_info,expected_job",
    [
        (
            """JobId=123
            TimeLimit=02:00:00
            JobName=myjob
            JobState=PENDING
            ReqNodeList=node-[1-10]""",
            util.Job(
                id=123,
                duration=timedelta(days=0, hours=2, minutes=0, seconds=0),
                name="myjob",
                job_state="PENDING",
                required_nodes="node-[1-10]"
            ),
        ),
        (
            """JobId=456
            JobName=anotherjob
            JobState=PENDING
            ReqNodeList=node-group1""",
            util.Job(
                id=456,
                duration=None,
                name="anotherjob",
                job_state="PENDING",
                required_nodes="node-group1"
            ),
        ),
        (
            """JobId=789
            TimeLimit=00:30:00
            JobState=COMPLETED""",
            util.Job(
                id=789,
                duration=timedelta(minutes=30),
                name=None,
                job_state="COMPLETED",
                required_nodes=None
            ),
        ),
        (
            """JobId=101112
            TimeLimit=1-00:30:00
            JobState=COMPLETED,
            ReqNodeList=node-[1-10],grob-pop-[2,1,44-77]""",
            util.Job(
                id=101112,
                duration=timedelta(days=1, hours=0, minutes=30, seconds=0),
                name=None,
                job_state="COMPLETED",
                required_nodes="node-[1-10],grob-pop-[2,1,44-77]"
            ),
        ),
        (
            """JobId=131415
            TimeLimit=1-00:30:00
            JobName=mynode-1_maintenance
            JobState=COMPLETED,
            ReqNodeList=node-[1-10],grob-pop-[2,1,44-77]""",
            util.Job(
                id=131415,
                duration=timedelta(days=1, hours=0, minutes=30, seconds=0),
                name="mynode-1_maintenance",
                job_state="COMPLETED",
                required_nodes="node-[1-10],grob-pop-[2,1,44-77]"
            ),
        ),
    ],
)
def test_parse_job_info(job_info, expected_job):
    lkp = util.Lookup(TstCfg())
    assert lkp._parse_job_info(job_info) == expected_job


@pytest.mark.parametrize(
    "stdout,expected_jobs",
    [
        ("No jobs in the system\n", []),
        (
            "JobId=16 JobName=bash\n"
            "   JobState=COMPLETED\n"
            "   TimeLimit=00:05:00\n"
            "   ReqNodeList=(null) ExcNodeList=(null)\n"
            "   Command=bash -c \"\n"
            "echo hello\n"
            "\"\n"
            "\n"
            "   WorkDir=/home/user\n"
            "   TresPerNode=gres/tpu:v5p:4\n"
            "   Layout=v5p=2x2x1\n"
            "\n"
            "JobId=17 JobName=python\n"
            "   JobState=RUNNING\n"
            "   TimeLimit=01:00:00\n"
            "   ReqNodeList=node-0 ExcNodeList=(null)\n"
            "   Command=/tmp/job.sh\n"
            "   WorkDir=/home/user\n"
            "\n",
            [
                util.Job(
                    id=16,
                    duration=timedelta(minutes=5),
                    name="bash",
                    job_state="COMPLETED",
                    required_nodes="(null)",
                ),
                util.Job(
                    id=17,
                    duration=timedelta(hours=1),
                    name="python",
                    job_state="RUNNING",
                    required_nodes="node-0",
                ),
            ],
        ),
    ],
)
def test_get_jobs(mocker, stdout, expected_jobs):
    lkp = util.Lookup(TstCfg())
    mocker.patch.object(util, "run", return_value=Mock(stdout=stdout))
    assert lkp.get_jobs() == expected_jobs




@pytest.mark.parametrize(
    "node,state,want",
    [
        ("c-n-2", NodeState("DOWN", frozenset([])), NodeState("DOWN", frozenset([]))), # happy scenario
        ("c-d-vodoo", None, None), # dynamic nodeset
        ("c-x-44", None, None), # unknown(removed) nodeset
        ("c-n-7", None, None), # Out of bounds: c-n-[0-4] - downsized nodeset
        ("c-n-2", None, RuntimeError), # something is wrong
        
        # Check boundaries match [0-5)
        ("c-n-5", None, None), # out of boundaries
        ("c-n-4", None, RuntimeError), # within boundaries
    ])
def test_node_state(node: str, state: Optional[NodeState], want: NodeState | None | Type[Exception]):
    cfg = TstCfg(
        slurm_cluster_name="c",
        nodeset={
            "n": TstNodeset(nodeset_name="n", node_count_static=2, node_count_dynamic_max=3)},
        nodeset_dyn={
            "d": TstNodeset(nodeset_name="d")},
    )
    lkp = util.Lookup(cfg)
    lkp.slurm_nodes = lambda: {node: state} if state else {} # type: ignore[assignment]
    # ... see https://github.com/python/typeshed/issues/6347    
        
    if  type(want) is type and issubclass(want, Exception):
        with pytest.raises(want):
            lkp.node_state(node)
    else:
        assert lkp.node_state(node) == want
        


@pytest.mark.parametrize(
    "jo,want",
    [
        ({
            "accelerators": [ { "guestAcceleratorCount": 1, "guestAcceleratorType": "nvidia-tesla-a100" } ],
            "creationTimestamp": "1969-12-31T16:00:00.000-08:00",
            "description": "Accelerator Optimized: 1 NVIDIA Tesla A100 GPU, 12 vCPUs, 85GB RAM",
            "guestCpus": 12,
            "id": "1000012",
            "imageSpaceGb": 0,
            "isSharedCpu": False,
            "kind": "compute#machineType",
            "maximumPersistentDisks": 128,
            "maximumPersistentDisksSizeGb": "263168",
            "memoryMb": 87040,
            "name": "a2-highgpu-1g",
            "selfLink": "https://www.googleapis.com/compute/v1/projects/io-playground/zones/us-central1-a/machineTypes/a2-highgpu-1g",
            "zone": "us-central1-a"
        }, MachineType(
            name="a2-highgpu-1g",
            guest_cpus=12,
            memory_mb=87040,
            accelerators=[
                AcceleratorInfo(type="nvidia-tesla-a100", count=1)
            ]
        )),
        ({
            "architecture": "X86_64",
            "creationTimestamp": "1969-12-31T16:00:00.000-08:00",
            "description": "8 vCPUs, 32 GB RAM",
            "guestCpus": 8,
            "id": "1210008",
            "imageSpaceGb": 0,
            "isSharedCpu": False,
            "kind": "compute#machineType",
            "maximumPersistentDisks": 128,
            "maximumPersistentDisksSizeGb": "263168",
            "memoryMb": 32768,
            "name": "t2d-standard-8",
            "selfLink": "https://www.googleapis.com/compute/v1/projects/io-playground/zones/europe-north2-b/machineTypes/t2d-standard-8",
            "zone": "europe-north2-b"
        }, MachineType(
            name="t2d-standard-8",
            guest_cpus=8,
            memory_mb=32768,
            accelerators=[]
        )),
    ])
def test_MachineType_from_json(jo: dict, want: MachineType):
    assert MachineType.from_json(jo) == want


@pytest.mark.parametrize(
    "template,expected",
    [
        (
            NSDict({
                "machine_type": MachineType(
                                    name="e2",
                                    guest_cpus=12,
                                    memory_mb=87040,
                                    accelerators=[]),
            }),
            None
        ),
        (
            NSDict({
                "machine_type": MachineType(
                                    name="tpu-machine",
                                    guest_cpus=12,
                                    memory_mb=87040,
                                    accelerators=[
                                        AcceleratorInfo(type="tpu-v6", count=1)
                                    ]),
            }),
            None
        ),
        (
            NSDict({
                "machine_type": MachineType(
                                    name="a2-highgpu-1g",
                                    guest_cpus=12,
                                    memory_mb=87040,
                                    accelerators=[AcceleratorInfo(type="nvidia-tesla-a100", count=1)]
                                    ),
            }),
            AcceleratorInfo(type="nvidia-tesla-a100", count=1)
        ),
        (
            NSDict({
                "machine_type": MachineType(
                                    name="a2-highgpu-1g",
                                    guest_cpus=12,
                                    memory_mb=87040,
                                    accelerators=[]),
                "guestAccelerators":[ { "acceleratorCount": 1, "acceleratorType": "nvidia-tesla-a100" } ],
            }),
            AcceleratorInfo(type="nvidia-tesla-a100", count=1)
        ),
    ],
)
def test_get_template_gpu(template, expected):
    assert util.get_template_gpu(template) == expected


UTC, PST = timezone.utc, timezone(timedelta(hours=-8))

@pytest.mark.parametrize(
    "got,want",
    [
        # from instance.creationTimestamp: 
        ("2024-11-30T12:47:51.676-08:00", datetime(2024, 11, 30, 12, 47, 51, 676000, tzinfo=PST)),
        # from futureReservation.creationTimestamp
        ("2024-11-05T15:23:33.702-08:00", datetime(2024, 11, 5, 15, 23, 33, 702000, tzinfo=PST)), 
        # from futureReservation.timeWindow.endTime
        ("2025-01-15T00:00:00Z", datetime(2025, 1, 15, 0, 0, tzinfo=UTC)),
        # fallback to UTC if no tz is specified
        ("2025-01-15T00:00:00", datetime(2025, 1, 15, 0, 0, tzinfo=UTC)),
    ])
def test_parse_gcp_timestamp(got: str, want: datetime):
    assert util.parse_gcp_timestamp(got) == want


@pytest.mark.parametrize(
    "got,want",
    [
        (None, None),
        (dict(
            windowStartTime="2025-01-15T00:00:00Z",
            somethingToIgnore="past failures",
        ), UpcomingMaintenance(window_start_time=datetime(2025, 1, 15, 0, 0, tzinfo=UTC))),
        (dict(
            startTimeWindow=dict(
                earliest="2025-01-15T00:00:00Z"),
            somethingToIgnore="past failures",
        ), UpcomingMaintenance(window_start_time=datetime(2025, 1, 15, 0, 0, tzinfo=UTC))),
        (dict(
            windowStartTime="2025-01-15T00:00:00Z",
            startTimeWindow=dict(
                earliest="2025-01-25T00:00:00Z"), # ignored
            somethingToIgnore="past failures",
        ), UpcomingMaintenance(window_start_time=datetime(2025, 1, 15, 0, 0, tzinfo=UTC))),
    ])
def tests_parse_UpcomingMaintenance_OK(got: dict, want: Optional[UpcomingMaintenance]):
    assert UpcomingMaintenance.from_json(got) == want


@pytest.mark.parametrize(
    "got",
    [
        {},
        dict(
            windowStartTime=dict(
                earliest="2025-01-15T00:00:00Z")),
    ])
def tests_parse_UpcomingMaintenance_FAIL(got: dict):
    with pytest.raises(ValueError):
            UpcomingMaintenance.from_json(got)


@pytest.mark.parametrize(
    "got,want",
    [
        (None,  InstanceResourceStatus(
            physical_host=None,
            upcoming_maintenance=None)),
        ({}, InstanceResourceStatus(
            physical_host=None,
            upcoming_maintenance=None)),
        (dict(
            physicalHost="/aaa/bbb/ccc"), 
        InstanceResourceStatus(
            physical_host="/aaa/bbb/ccc",
            upcoming_maintenance=None)),
        (dict(  # invalid upcomingMaintenance field to be ignored
            physicalHost="/aaa/bbb/ccc",
            upcomingMaintenance="maintenance is upon us"),
        InstanceResourceStatus(
            physical_host="/aaa/bbb/ccc",
            upcoming_maintenance=None)),
        (dict(
            physicalHost="/aaa/bbb/ccc",
            upcomingMaintenance=dict(windowStartTime="2025-01-15T00:00:00Z")), 
        InstanceResourceStatus(
            physical_host="/aaa/bbb/ccc",
            upcoming_maintenance=UpcomingMaintenance(
                window_start_time=datetime(2025, 1, 15, 0, 0, tzinfo=UTC)))),
    ])
def test_parse_InstanceResourceStatus(got: dict, want: Optional[InstanceResourceStatus]):
    assert InstanceResourceStatus.from_json(got) == want


@pytest.mark.parametrize(
    "link,component_name,expected",
    [
        (
            "mylink/regions/us-cental1/other",
            "regions",
            "us-cental1"
        ),
        (
            "mylink/global/other",
            "regions",
            None
        ),
    ],
)
def test_get_self_link_component(link, component_name, expected):
    assert util.get_self_link_component(link, component_name) == expected


def test_future_reservation_none():
    lkp = util.Lookup(TstCfg())
    assert lkp.future_reservation(TstNodeset()) == None


def test_future_reservation_declined():
    lkp = util.Lookup(TstCfg())
    lkp._get_future_reservation = Mock(return_value=dict(
        timeWindow = { "startTime": "2025-01-27T23:30:00Z", "endTime": "2025-02-03T23:30:00Z" },
        status = {"procurementStatus": "DECLINED"},
        reservationMode = "CALENDAR",
        specificReservationRequired = True,
    ))

    assert lkp.future_reservation(
        TstNodeset(future_reservation="projects/manhattan/zones/danger/futureReservations/zebra")) == FutureReservation(
            project='manhattan', 
            zone='danger', 
            name='zebra', 
            specific=True, 
            start_time=datetime(2025, 1, 27, 23, 30, tzinfo=timezone.utc), 
            end_time=datetime(2025, 2, 3, 23, 30, tzinfo=timezone.utc),
            reservation_mode="CALENDAR",
            active_reservation=None)
    lkp._get_future_reservation.assert_called_once_with("manhattan", "danger", "zebra")

@unittest.mock.patch('util.now', return_value=datetime(2025, 2, 13, 0, 0, tzinfo=timezone.utc))
def test_future_reservation_active(_):
    lkp = util.Lookup(TstCfg())
    lkp._get_future_reservation = Mock(return_value=dict(
        timeWindow = { "startTime": "2025-01-27T23:30:00Z", "endTime": "2025-02-21T23:30:00Z" },
        status = {
            "procurementStatus": "FULFILLED",
            "autoCreatedReservations": [
                "https://www.googleapis.com/compute/alpha/projects/manhattan/zones/danger/reservations/melon"
            ],
        },
        specificReservationRequired = True,
    ))
    lkp._get_reservation = Mock(return_value=dict())

    assert lkp.future_reservation(
        TstNodeset(future_reservation="projects/manhattan/zones/danger/futureReservations/zebra")) == FutureReservation(
            project='manhattan', 
            zone='danger', 
            name='zebra', 
            specific=True, 
            start_time=datetime(2025, 1, 27, 23, 30, tzinfo=timezone.utc), 
            end_time=datetime(2025, 2, 21, 23, 30, tzinfo=timezone.utc),
            reservation_mode=None, 
            active_reservation=ReservationDetails(
                project='manhattan',
                zone='danger',
                name='melon',
                policies=[],
                reservation_mode=None,
                assured_count=0,
                delete_at_time=None,
                bulk_insert_name="projects/manhattan/reservations/melon",
                deployment_type=None))
    
    lkp._get_future_reservation.assert_called_once_with("manhattan", "danger", "zebra")
    lkp._get_reservation.assert_called_once_with("manhattan", "danger", "melon")

@unittest.mock.patch('util.now', return_value=datetime(2025, 2, 28, 0, 0, tzinfo=timezone.utc))
def test_future_reservation_inactive(_):
    lkp = util.Lookup(TstCfg())
    lkp._get_future_reservation = Mock(return_value=dict(
        timeWindow = { "startTime": "2025-01-27T23:30:00Z", "endTime": "2025-02-21T23:30:00Z" },
        status = {
            "procurementStatus": "FULFILLED",
            "autoCreatedReservations": [
                "https://www.googleapis.com/compute/alpha/projects/manhattan/zones/danger/reservations/melon"
            ],
        },
        reservationMode = "DEFAULT",
        specificReservationRequired = True,
    ))
    lkp._get_reservation = Mock()

    assert lkp.future_reservation(
        TstNodeset(future_reservation="projects/manhattan/zones/danger/futureReservations/zebra")) == FutureReservation(
            project='manhattan', 
            zone='danger', 
            name='zebra', 
            specific=True, 
            start_time=datetime(2025, 1, 27, 23, 30, tzinfo=timezone.utc), 
            end_time=datetime(2025, 2, 21, 23, 30, tzinfo=timezone.utc), 
            reservation_mode="DEFAULT",
            active_reservation=None)
    
    lkp._get_future_reservation.assert_called_once_with("manhattan", "danger", "zebra")
    lkp._get_reservation.assert_not_called()

@pytest.mark.parametrize(
    "v1, v2, expected",
    [
        ("22.05", "21.08", True),
        ("21.08", "22.05", False),
        ("22.05", "22.05", True),
        ("22.05", "22.04", True),
        ("22.04", "22.05", False),
        ("22.05.1", "22.05", True),
        ("22.05", "22.05.1", True),
        ("22.05.1", "22.05.2", True),
        ("invalid", "22.05", False),
        ("22.05", "invalid", False),
        ("21.08.1", "22.05.3", False),
    ],
)
def test_slurm_version_gte(v1, v2, expected):
    assert util.slurm_version_gte(v1, v2) == expected

@pytest.mark.parametrize(
    "stdout_data, exception_to_raise, expected_version",
    [
        ("slurm 23.02.6", None, "23.02"),
        ("slurm version 24.11.0-pre1", None, "24.11"),
        ("Some other output", None, "unknown"),
        ("", None, "unknown"),
        (None, FileNotFoundError("slurmctld not found"), "unknown"),
        (None, Exception("simulated command failure"), "unknown"),
    ],
)
def test_slurm_version(stdout_data, exception_to_raise, expected_version, mocker):
    mock_run = mocker.patch("util.run")

    if exception_to_raise:
        mock_run.side_effect = exception_to_raise
    else:
        mock_run.return_value = mocker.Mock(stdout=stdout_data)

    lkp = util.Lookup(TstCfg())
    version = lkp.slurm_version
    
    assert version == expected_version
    mock_run.assert_called_once()


def test_get_reservation_details_403(mocker):
    lkp = util.Lookup(TstCfg())
    
    # Mock HttpError 403
    mock_resp = Mock()
    mock_resp.status = 403
    error = HttpError(mock_resp, b'Forbidden')
    
    lkp._get_reservation = Mock(side_effect=error)
    
    details = lkp.get_reservation_details(
        project="my-project",
        zone="us-central1-a",
        name="my-reservation",
        bulk_insert_name="projects/my-project/reservations/my-reservation"
    )
    
    assert details.policies == []
    assert details.deployment_type is None
    assert details.reservation_mode is None
    assert details.assured_count == 0
    assert details.bulk_insert_name == "projects/my-project/reservations/my-reservation"
    
    lkp._get_reservation.assert_called_once_with("my-project", "us-central1-a", "my-reservation")


def test_get_reservation_details_error(mocker):
    lkp = util.Lookup(TstCfg())
    
    # Mock HttpError 500
    mock_resp = Mock()
    mock_resp.status = 500
    error = HttpError(mock_resp, b'Internal Server Error')
    
    lkp._get_reservation = Mock(side_effect=error)
    
    with pytest.raises(HttpError):
        lkp.get_reservation_details(
            project="my-project",
            zone="us-central1-a",
            name="my-reservation",
            bulk_insert_name="projects/my-project/reservations/my-reservation"
        )
    
    lkp._get_reservation.assert_called_once_with("my-project", "us-central1-a", "my-reservation")


def test_batch_execute_custom_universe_domain(mocker):
    mocker.patch("util.universe_domain", return_value="apis-sovereign.goog")
    req0 = Mock()
    req0.execute.return_value = {"status": "DONE", "name": "op-0"}
    req1 = Mock()
    req1.execute.return_value = {"status": "DONE", "name": "op-1"}

    requests = {
        "node-0": req0,
        "node-1": req1,
    }
    done, failed = util.batch_execute(requests)
    assert len(done) == 2
    assert len(failed) == 0
    assert done["node-0"]["name"] == "op-0"
    assert done["node-1"]["name"] == "op-1"
    req0.execute.assert_called_once()
    req1.execute.assert_called_once()


def test_batch_execute_custom_universe_partial_failure(mocker):
    mocker.patch("util.universe_domain", return_value="apis-sovereign.goog")
    req_ok = Mock()
    req_ok.execute.return_value = {"status": "DONE"}
    req_err = Mock()
    req_err.execute.side_effect = RuntimeError("API error")

    requests = {
        "node-ok": req_ok,
        "node-err": req_err,
    }
    done, failed = util.batch_execute(requests)
    assert len(done) == 1
    assert len(failed) == 1
    assert "node-ok" in done
    assert "node-err" in failed
    req_ok.execute.assert_called_once()
    req_err.execute.assert_called_once()


def test_compute_service_default_universe_domain(mocker):
    mocker.patch("util.universe_domain", return_value="googleapis.com")
    mocker.patch("util.get_credentials", return_value=None)
    mocker.patch("util.get_dev_key", return_value=None)
    mock_build = mocker.patch("googleapiclient.discovery.build")

    util.compute_service()
    mock_build.assert_called_once()
    args, kwargs = mock_build.call_args
    assert args == ("compute", "beta")
    assert kwargs.get("discoveryServiceUrl") == "https://www.googleapis.com/discovery/v1/apis/{api}/{apiVersion}/rest"
    assert kwargs.get("static_discovery") is False
    assert kwargs.get("client_options") is None


def test_compute_service_custom_universe_domain(mocker):
    mocker.patch("util.universe_domain", return_value="apis-sovereign.goog")
    mocker.patch("util.get_credentials", return_value=None)
    mocker.patch("util.get_dev_key", return_value=None)
    mock_build = mocker.patch("googleapiclient.discovery.build")

    util.compute_service()
    mock_build.assert_called_once()
    args, kwargs = mock_build.call_args
    assert args == ("compute", "beta")
    assert kwargs.get("discoveryServiceUrl") is None
    assert kwargs.get("static_discovery") is True
    assert kwargs.get("client_options").api_endpoint == "https://compute.apis-sovereign.goog/compute/beta/"
    assert kwargs.get("client_options").universe_domain == "apis-sovereign.goog"


def test_mig_name():
    cfg = TstCfg(
        slurm_cluster_name="testcl",
        nodeset={
            "ns1": TstNodeset(nodeset_name="ns1", node_count_dynamic_max=100),
            "ns2": TstNodeset(nodeset_name="ns2", node_count_dynamic_max=1200),
        }
    )
    lkp = util.Lookup(cfg)
    assert lkp.mig_name("ns1") == "testcl-ns1-mig-0"
    assert lkp.mig_name("ns2", index=0) == "testcl-ns2-mig-0"


def test_is_node_mig():
    cfg = TstCfg(
        slurm_cluster_name="testcl",
        nodeset={
            "ns_mig": TstNodeset(nodeset_name="ns_mig", mig_name="testcl-ns_mig-mig-0", provisioning_engine="MIG"),
            "ns_bulk": TstNodeset(nodeset_name="ns_bulk", provisioning_engine="BULK_INSERT"),
        }
    )
    lkp = util.Lookup(cfg)
    assert lkp.is_nodeset_mig("ns_mig")
    assert not lkp.is_nodeset_mig("ns_bulk")
    assert lkp.is_node_mig("testcl-ns_mig-0")
    assert not lkp.is_node_mig("testcl-ns_bulk-0")

    # Cross-NodeSet Isolation: Legacy NodeSet without provisioning_engine in a hybrid cluster
    cfg_hybrid = TstCfg(
        slurm_cluster_name="testcl",
        provisioning_engine="AUTO",
        nodeset={
            "ns_mig": TstNodeset(nodeset_name="ns_mig", mig_name="testcl-ns_mig-mig-0", provisioning_engine="MIG"),
            "ns_legacy": TstNodeset(nodeset_name="ns_legacy"),  # No provisioning_engine field
        }
    )
    lkp_hybrid = util.Lookup(cfg_hybrid)
    assert lkp_hybrid.is_nodeset_mig("ns_mig")
    assert not lkp_hybrid.is_nodeset_mig("ns_legacy")
    assert lkp_hybrid.is_node_mig("testcl-ns_mig-0")
    assert not lkp_hybrid.is_node_mig("testcl-ns_legacy-0")


def test_get_mig_repairing_instances_empty_filter():
    cfg = TstCfg(slurm_cluster_name="testcl")
    lkp = util.Lookup(cfg)
    lkp.get_mig_instances = unittest.mock.MagicMock(return_value={
        "managedInstances": [
            {"currentAction": "REPAIRING", "name": "node-1"},
            {"currentAction": "RECREATING", "instance": "https://.../instances/node-2"},
            {"currentAction": "RESTARTING", "name": "node-4"},
            {"currentAction": "REPAIRING", "name": None, "instance": None},  # Ephemeral unassigned
            {"currentAction": "NONE", "name": "node-3"},
        ]
    })
    res = lkp.get_mig_repairing_instances("p", "r", "mig-0")
    assert res == {"node-1", "node-2", "node-4"}
    assert "" not in res


def test_is_provisioning_flex_node(monkeypatch):
    cfg = TstCfg(
        slurm_cluster_name="testcl",
        project="testproj",
        nodeset={
            "flex_ns": TstNodeset(
                nodeset_name="flex_ns",
                region="us-central1",
                zone_policy_allow=["us-central1-a"],
                instance_template="projects/testproj/global/instanceTemplates/flex-tpl",
                dws_flex=NSDict(enabled=True, use_bulk_insert=False),
            ),
            "non_flex_ns": TstNodeset(
                nodeset_name="non_flex_ns",
                region="us-central1",
                dws_flex=NSDict(enabled=False),
            ),
        },
    )
    lkp = util.Lookup(cfg)

    # Non-flex node returns False immediately
    assert not lkp.is_provisioning_flex_node("testcl-non_flex_ns-0")

    # Mock instances call returning None (node not created yet)
    monkeypatch.setattr(lkp, "instance", lambda node: None)

    # Mock get_mig_list returning MIGs with versioned template
    fake_migs = {
        "items": [
            {
                "selfLink": "https://www.googleapis.com/compute/v1/projects/testproj/regions/us-central1/instanceGroupManagers/unrelated-mig",
                "versions": [{"instanceTemplate": "projects/testproj/global/instanceTemplates/other-tpl"}],
                "currentActions": {"creating": 1},
            },
            {
                "selfLink": "https://www.googleapis.com/compute/v1/projects/testproj/regions/us-central1/instanceGroupManagers/job-mig",
                "versions": [{"instanceTemplate": "projects/testproj/global/instanceTemplates/flex-tpl"}],
                "currentActions": {"creating": 1},
            },
        ]
    }
    monkeypatch.setattr(lkp, "get_mig_list", lambda proj, reg: fake_migs)

    def mock_get_mig_instances(proj, reg, mig_name):
        if mig_name == "job-mig":
            return {
                "managedInstances": [
                    {"instance": "projects/testproj/zones/us-central1-a/instances/testcl-flex_ns-0", "currentAction": "CREATING"}
                ]
            }
        return {"managedInstances": []}

    monkeypatch.setattr(lkp, "get_mig_instances", mock_get_mig_instances)

    assert lkp.is_provisioning_flex_node("testcl-flex_ns-0")
    assert lkp.is_provisioning_flex_node("testcl-flex_ns-0.c.testproj.internal")
    assert not lkp.is_provisioning_flex_node("testcl-flex_ns-1")


def test_is_nodeset_mig():
    import types
    cfg = TstCfg(
        slurm_cluster_name="testcl",
        nodeset={
            "static_mig_ns": TstNodeset(nodeset_name="static_mig_ns", provisioning_engine="MIG", mig_name="testcl-static_mig_ns-mig-0"),
            "flex_ns": TstNodeset(nodeset_name="flex_ns", provisioning_engine="MIG", dws_flex=types.SimpleNamespace(enabled=True)),
            "bulk_ns": TstNodeset(nodeset_name="bulk_ns", provisioning_engine="BULK_INSERT"),
            "bulk_override_ns": TstNodeset(nodeset_name="bulk_override_ns", provisioning_engine="BULK_INSERT", mig_name="testcl-bulk_override_ns-mig-0"),
            "topo_auto_ns": TstNodeset(nodeset_name="topo_auto_ns", provisioning_engine="AUTO", accelerator_topology="1x72"),
            "topo_default_ns": TstNodeset(nodeset_name="topo_default_ns", accelerator_topology="1x72"),
        },
    )
    lkp = util.Lookup(cfg)
    assert lkp.is_nodeset_mig("static_mig_ns") is True
    assert lkp.is_nodeset_mig("flex_ns") is False
    assert lkp.is_nodeset_mig("bulk_ns") is False
    assert lkp.is_nodeset_mig("bulk_override_ns") is False
    assert lkp.is_nodeset_mig("topo_auto_ns") is False
    assert lkp.is_nodeset_mig("topo_default_ns") is False


def test_mig_name_multi_mig():
    cfg = TstCfg(
        slurm_cluster_name="testcl",
        nodeset={
            "small_ns": TstNodeset(nodeset_name="small_ns", node_count_static=50, node_count_dynamic_max=0),
            "large_static_ns": TstNodeset(nodeset_name="large_static_ns", node_count_static=2500, node_count_dynamic_max=0),
            "large_dynamic_ns": TstNodeset(nodeset_name="large_dynamic_ns", node_count_static=0, node_count_dynamic_max=1500),
        },
    )
    lkp = util.Lookup(cfg)

    # <= 1000 nodes -> indexed MIG name starting at 0
    assert lkp.mig_name("small_ns") == "testcl-small_ns-mig-0"
    assert lkp.node_mig_name("testcl-small_ns-0") == "testcl-small_ns-mig-0"
    assert lkp.node_mig_name("testcl-small_ns-49") == "testcl-small_ns-mig-0"

    # > 1000 static nodes -> indexed MIG names
    assert lkp.mig_name("large_static_ns", index=0) == "testcl-large_static_ns-mig-0"
    assert lkp.mig_name("large_static_ns", index=1) == "testcl-large_static_ns-mig-1"
    assert lkp.mig_name("large_static_ns", index=2) == "testcl-large_static_ns-mig-2"
    assert lkp.node_mig_name("testcl-large_static_ns-0") == "testcl-large_static_ns-mig-0"
    assert lkp.node_mig_name("testcl-large_static_ns-999") == "testcl-large_static_ns-mig-0"
    assert lkp.node_mig_name("testcl-large_static_ns-1000") == "testcl-large_static_ns-mig-1"
    assert lkp.node_mig_name("testcl-large_static_ns-1999") == "testcl-large_static_ns-mig-1"
    assert lkp.node_mig_name("testcl-large_static_ns-2000") == "testcl-large_static_ns-mig-2"

    # > 1000 dynamic nodes -> indexed MIG names
    assert lkp.node_mig_name("testcl-large_dynamic_ns-500") == "testcl-large_dynamic_ns-mig-0"
    assert lkp.node_mig_name("testcl-large_dynamic_ns-1200") == "testcl-large_dynamic_ns-mig-1"


@unittest.mock.patch("util.ensure_execute")
@unittest.mock.patch.object(util.Lookup, "compute", new_callable=unittest.mock.PropertyMock)
def test_suspend_mig_nodes_multi_mig(mock_compute_prop, mock_execute):
    import suspend

    cfg = TstCfg(
        slurm_cluster_name="testcl",
        project="testproj",
        nodeset={
            "large_ns": TstNodeset(nodeset_name="large_ns", region="us-central1", node_count_static=2500, node_count_dynamic_max=0),
        },
    )
    lkp = util.Lookup(cfg)
    mock_compute = unittest.mock.MagicMock()
    mock_compute_prop.return_value = mock_compute
    mock_execute.side_effect = lambda req: req.execute()
    mock_compute.regionInstanceGroupManagers().listManagedInstances().execute.return_value = {
        "managedInstances": [
            {"instance": "projects/testproj/zones/us-central1-a/instances/testcl-large_ns-0"},
            {"instance": "projects/testproj/zones/us-central1-a/instances/testcl-large_ns-1005"},
        ]
    }

    # Pass duplicate entries ("testcl-large_ns-0" twice) and absent node "testcl-large_ns-999"; duplicates and absent nodes must be safely handled
    suspend.suspend_mig_nodes(["testcl-large_ns-0.c.testproj.internal", "testcl-large_ns-0", "testcl-large_ns-999", "testcl-large_ns-1005"], lkp=lkp)

    delete_calls = mock_compute.regionInstanceGroupManagers().deleteInstances.call_args_list
    assert len(delete_calls) == 2
    # Group 0 for node index 0 (FQDN normalized to short name, node 999 is skipped from body)
    assert delete_calls[0].kwargs["instanceGroupManager"] == "testcl-large_ns-mig-0"
    assert delete_calls[0].kwargs["body"]["instances"] == ["projects/testproj/zones/us-central1-a/instances/testcl-large_ns-0"]
    assert delete_calls[0].kwargs["body"]["skipInstancesOnValidationError"] is True
    # Group 1 for node index 1005
    assert delete_calls[1].kwargs["instanceGroupManager"] == "testcl-large_ns-mig-1"
    assert delete_calls[1].kwargs["body"]["instances"] == ["projects/testproj/zones/us-central1-a/instances/testcl-large_ns-1005"]
    assert delete_calls[1].kwargs["body"]["skipInstancesOnValidationError"] is True

    pic_del_calls = mock_compute.regionInstanceGroupManagers().deletePerInstanceConfigs.call_args_list
    assert len(pic_del_calls) == 2
    assert pic_del_calls[0].kwargs["instanceGroupManager"] == "testcl-large_ns-mig-0"
    assert set(pic_del_calls[0].kwargs["body"]["names"]) == {"testcl-large_ns-0", "testcl-large_ns-999"}
    assert pic_del_calls[1].kwargs["instanceGroupManager"] == "testcl-large_ns-mig-1"
    assert set(pic_del_calls[1].kwargs["body"]["names"]) == {"testcl-large_ns-1005"}


@unittest.mock.patch.object(util.Lookup, "instance", return_value=None)
@unittest.mock.patch.object(util.Lookup, "compute", new_callable=unittest.mock.PropertyMock)
@unittest.mock.patch("slurmsync.lookup")
def test_slurmsync_mig_auto_repair(mock_lookup, mock_compute_prop, mock_inst):
    import slurmsync

    cfg = TstCfg(
        slurm_cluster_name="testcl",
        project="testproj",
        provisioning_engine="MIG",
        nodeset={
            "ns": TstNodeset(nodeset_name="ns", region="us-central1", provisioning_engine="MIG", node_count_static=10, node_count_dynamic_max=0),
        },
    )
    lkp = util.Lookup(cfg)
    mock_compute = unittest.mock.MagicMock()
    mock_compute_prop.return_value = mock_compute
    mock_compute.regionInstanceGroupManagers().listManagedInstances().execute.return_value = {
        "managedInstances": [
            {"instance": "projects/testproj/zones/us-central1-a/instances/testcl-ns-0", "currentAction": "REPAIRING"},
            {"name": "testcl-ns-1", "currentAction": "REPAIRING"},
            {"instance": "projects/testproj/zones/us-central1-a/instances/testcl-ns-2", "currentAction": "NONE"},
        ]
    }
    mock_lookup.return_value = lkp

    # Verify set cache
    assert lkp.get_mig_repairing_instances("testproj", "us-central1", "testcl-ns-mig-0") == {"testcl-ns-0", "testcl-ns-1"}

    # When node exists in Slurm and is IDLE (not DOWN) -> NodeActionDown
    with unittest.mock.patch.object(util.Lookup, "node_state", return_value=slurmsync.NodeState(base="IDLE", flags=frozenset())):
        action0 = slurmsync.get_node_action("testcl-ns-0")
        assert isinstance(action0, slurmsync.NodeActionDown)
        assert "MIG Auto-Healing" in action0.reason

        # Test resolution when API returns 'name' field
        action1 = slurmsync.get_node_action("testcl-ns-1.c.testproj.internal")
        assert isinstance(action1, slurmsync.NodeActionDown)
        assert "MIG Auto-Healing" in action1.reason

    # When node does not exist in Slurm (node_state returns None) -> NodeActionUnchanged (don't run scontrol on invalid node)
    with unittest.mock.patch.object(util.Lookup, "node_state", return_value=None):
        action_none = slurmsync.get_node_action("testcl-ns-0")
        assert isinstance(action_none, slurmsync.NodeActionUnchanged)

    # When node was marked DOWN due to auto-healing and instance is now RUNNING -> NodeActionIdle
    with unittest.mock.patch.object(util.Lookup, "instance", return_value=unittest.mock.MagicMock(status="RUNNING")):
        with unittest.mock.patch.object(util.Lookup, "node_state", return_value=slurmsync.NodeState(base="DOWN", flags=frozenset())):
            with unittest.mock.patch("slurmsync.get_node_reason", return_value="MIG Auto-Healing instance repair in progress") as mock_get_reason:
                action_recovered = slurmsync.get_node_action("testcl-ns-2")
                assert isinstance(action_recovered, slurmsync.NodeActionIdle)
                mock_get_reason.assert_called_with("testcl-ns-2")

                # Verify FQDN is normalized to short name when calling get_node_reason
                action_recovered_fqdn = slurmsync.get_node_action("testcl-ns-2.c.testproj.internal")
                assert isinstance(action_recovered_fqdn, slurmsync.NodeActionIdle)
                mock_get_reason.assert_called_with("testcl-ns-2")


@unittest.mock.patch.object(util.Lookup, "compute", new_callable=unittest.mock.PropertyMock)
@unittest.mock.patch("slurmsync.lookup")
def test_slurmsync_mig_preempted_spot_waits_for_auto_healing(mock_lookup, mock_compute_prop):
    import slurmsync

    cfg = TstCfg(
        slurm_cluster_name="testcl",
        project="testproj",
        nodeset={
            "ns": TstNodeset(nodeset_name="ns", region="us-central1", provisioning_engine="MIG", node_count_static=2, node_count_dynamic_max=0),
            "bulk": TstNodeset(nodeset_name="bulk", region="us-central1", provisioning_engine="BULK_INSERT", node_count_static=2, node_count_dynamic_max=0),
        },
    )
    lkp = util.Lookup(cfg)
    mock_compute = unittest.mock.MagicMock()
    mock_compute_prop.return_value = mock_compute
    # Window before MIG reports RECREATING: VM is TERMINATED, currentAction NONE.
    mock_compute.regionInstanceGroupManagers().listManagedInstances().execute.return_value = {
        "managedInstances": [{"name": "testcl-ns-0", "currentAction": "NONE"}]
    }
    mock_lookup.return_value = lkp
    preempted = unittest.mock.MagicMock(status="TERMINATED")
    preempted.scheduling.preemptible = True

    with unittest.mock.patch.object(util.Lookup, "instance", return_value=preempted):
        with unittest.mock.patch.object(util.Lookup, "node_state", return_value=slurmsync.NodeState(base="ALLOCATED", flags=frozenset())):
            action = slurmsync.get_node_action("testcl-ns-0")
            assert isinstance(action, slurmsync.NodeActionDown)
            assert "MIG Auto-Healing" in action.reason
            # Non-MIG nodeset keeps the existing restart behaviour.
            assert isinstance(slurmsync.get_node_action("testcl-bulk-0"), slurmsync.NodeActionPrempt)

        with unittest.mock.patch.object(util.Lookup, "node_state", return_value=slurmsync.NodeState(base="DOWN", flags=frozenset())):
            assert isinstance(slurmsync.get_node_action("testcl-ns-0"), slurmsync.NodeActionUnchanged)


def test_is_target_controller_up_hostname_containing_role():
    line = "Slurmctld(backup) at primary-cluster-controller-1 is UP"
    assert util._is_target_controller_up(line, "primary") is False
    assert util._is_target_controller_up(line, "backup") is True

def test_wait_slurmctld_up_timeout(mocker):
    mocker.patch("socket.gethostname", return_value="slurmctld-0")
    mocker.patch("util.run", return_value=Mock(returncode=1, stdout="", stderr="DOWN"))
    mocker.patch("util.sleep")
    lkp = util.Lookup(TstCfg())
    with pytest.raises(TimeoutError, match=r"slurmctld \(primary\) is not fully up"):
        util.wait_slurmctld_up(lkp, timeout=2)

def test_is_target_controller_up():
    # Single controller ping format ('Slurmctld (primary)...')
    output_single_up = "Slurmctld (primary) at controller is UP"
    output_single_down = "Slurmctld (primary) at controller is DOWN"
    assert util._is_target_controller_up(output_single_up, "primary") is True
    assert util._is_target_controller_up(output_single_down, "primary") is False

    # HA primary
    output_ha_restarting_primary = (
        "Slurmctld(primary) at slurmctld-0 is DOWN\n"
        "Slurmctld(backup) at slurmctld-1 is UP"
    )
    assert util._is_target_controller_up(output_ha_restarting_primary, "primary") is False

    # HA backup
    assert util._is_target_controller_up(output_ha_restarting_primary, "backup") is True

    output_ha_both_up = (
        "Slurmctld(primary) at slurmctld-0 is UP\n"
        "Slurmctld(backup) at slurmctld-1 is UP"
    )
    assert util._is_target_controller_up(output_ha_both_up, "primary") is True
    assert util._is_target_controller_up(output_ha_both_up, "backup") is True

    # Overlapping hostname checks: ensure 'primary' or 'backup' in hostname does not produce false positives
    output_ha_hostname_primary = (
        "Slurmctld(primary) at primary-cluster-controller-0 is DOWN\n"
        "Slurmctld(backup) at primary-cluster-controller-1 is UP"
    )
    assert util._is_target_controller_up(output_ha_hostname_primary, "primary") is False
    assert util._is_target_controller_up(output_ha_hostname_primary, "backup") is True

    output_ha_hostname_backup = (
        "Slurmctld(primary) at backup-cluster-controller-0 is UP\n"
        "Slurmctld(backup) at backup-cluster-controller-1 is DOWN"
    )
    assert util._is_target_controller_up(output_ha_hostname_backup, "primary") is True
    assert util._is_target_controller_up(output_ha_hostname_backup, "backup") is False


def test_is_active_controller(mocker):
    mocker.patch.object(util.Lookup, "is_controller", PropertyMock(return_value=True))
    mocker.patch.object(util.Lookup, "scontrol", PropertyMock(return_value="scontrol"))

    cfg = TstCfg(slurm_backup_controller_name="slurmctld-1")
    lkp = util.Lookup(cfg)

    # Primary active: Primary node (-0), primary UP
    mocker.patch("socket.gethostname", return_value="slurmctld-0")
    mocker.patch(
        "util.run",
        return_value=Mock(
            returncode=0,
            stdout="Slurmctld(primary) at slurmctld-0 is UP\nSlurmctld(backup) at slurmctld-1 is UP",
            stderr="",
        ),
    )
    assert util.is_active_controller(lkp) is True

    # Backup takeover: Backup node (-1), primary DOWN, backup UP
    mocker.patch("socket.gethostname", return_value="slurmctld-1")
    mocker.patch(
        "util.run",
        return_value=Mock(
            returncode=0,
            stdout="Slurmctld(primary) at slurmctld-0 is DOWN\nSlurmctld(backup) at slurmctld-1 is UP",
            stderr="",
        ),
    )
    assert util.is_active_controller(lkp) is True

    # Backup takeover with hostname containing 'primary': Backup node (-1), primary DOWN, backup UP
    mocker.patch("socket.gethostname", return_value="primary-cluster-controller-1")
    lkp_primary_cluster = util.Lookup(TstCfg(slurm_backup_controller_name="primary-cluster-controller-1"))
    mocker.patch(
        "util.run",
        return_value=Mock(
            returncode=0,
            stdout="Slurmctld(primary) at primary-cluster-controller-0 is DOWN\nSlurmctld(backup) at primary-cluster-controller-1 is UP",
            stderr="",
        ),
    )
    assert util.is_active_controller(lkp_primary_cluster) is True

    # Backup standby: Backup node (-1), primary UP
    mocker.patch("socket.gethostname", return_value="slurmctld-1")
    mocker.patch(
        "util.run",
        return_value=Mock(
            returncode=0,
            stdout="Slurmctld(primary) at slurmctld-0 is UP\nSlurmctld(backup) at slurmctld-1 is UP",
            stderr="",
        ),
    )
    assert util.is_active_controller(lkp) is False

    # Non-HA: No backup controller configured
    mock_run = mocker.patch("util.run")
    lkp_non_ha = util.Lookup(TstCfg(slurm_backup_controller_name=None))
    assert util.is_active_controller(lkp_non_ha) is True
    mock_run.assert_not_called()


def test_check_slurmdbd_ready_fast_success(mocker):
    """Verify check_slurmdbd_ready returns immediately on first try when ready without sleeping."""
    mock_run = mocker.patch("setup.run", return_value=Mock(returncode=0))
    mock_sleep = mocker.patch("setup.time.sleep")

    check_slurmdbd_ready(maxtries=30, max_interval=15.0)

    mock_run.assert_called_once_with(
        f"{util.slurmdirs.prefix}/bin/sacctmgr -n -i show cluster",
        check=False,
        timeout=10,
    )
    mock_sleep.assert_not_called()


def test_check_slurmdbd_ready_retry_and_timeout(mocker):
    """Verify check_slurmdbd_ready retries on failure and raises RuntimeError on timeout."""
    mock_run = mocker.patch("setup.run", return_value=Mock(returncode=1))
    mock_sleep = mocker.patch("setup.time.sleep")

    with pytest.raises(RuntimeError, match="Slurmdbd is not ready"):
        check_slurmdbd_ready(maxtries=4, max_interval=15.0)

    assert mock_run.call_count == 4
    assert mock_sleep.call_count == 3
    mock_sleep.assert_has_calls([call(10.0), call(15.0), call(15.0)])


def test_check_sackd_ready_fast_success(mocker):
    """Verify check_sackd_ready enables and starts sackd without sleeping when healthy."""
    mock_run = mocker.patch("setup.run", return_value=Mock(returncode=0))
    mock_sleep = mocker.patch("setup.time.sleep")

    check_sackd_ready(maxtries=40, max_interval=15.0)

    assert mock_run.call_args_list == [
        call("systemctl enable sackd", timeout=30),
        call("systemctl restart sackd", timeout=60, check=False),
        call("systemctl is-active sackd", timeout=15, check=False),
    ]
    mock_sleep.assert_not_called()


def test_check_sackd_ready_retry_and_exhaustion(mocker):
    """Verify check_sackd_ready retries with backoff and calls status upon exhaustion."""
    mock_run = mocker.patch(
        "setup.run",
        side_effect=[
            Mock(returncode=0),  # enable sackd
            Mock(returncode=1),  # try 1 restart fails
            Mock(returncode=1),  # try 2 restart fails
            Mock(returncode=3),  # status sackd
        ],
    )
    mock_sleep = mocker.patch("setup.time.sleep")

    check_sackd_ready(maxtries=2, max_interval=15.0)

    assert mock_run.call_count == 4
    mock_run.assert_called_with("systemctl status sackd", timeout=30, check=False)
    assert mock_sleep.call_count == 1
    mock_sleep.assert_has_calls([call(10.0)])


@pytest.mark.parametrize(
    "restart,expect_restart",
    [
        (True, True),
        (False, False),
    ],
)
def test_scontrol_reconfigure(restart, expect_restart, mocker):
    """`scontrol reconfigure` always runs; the slurmctld restart is opt-out.

    `update_topology` runs on every node power-up, so restarting slurmctld there
    put a controller restart on the autoscaling hot path.
    """
    mock_run = mocker.patch("util.run")
    mock_wait = mocker.patch("util.wait_slurmctld_up")
    lkp = mocker.Mock(scontrol="scontrol")

    util.scontrol_reconfigure(lkp, restart=restart)

    commands = [c.args[0] for c in mock_run.call_args_list]
    assert "scontrol reconfigure" in commands
    assert ("sudo systemctl restart slurmctld.service" in commands) == expect_restart
    assert mock_wait.called == expect_restart


@pytest.mark.parametrize(
    "config_changed,topology_changed,expect_restart",
    [
        (True, False, True),
        (True, True, True),
        (False, True, False),
    ],
)
def test_slurmsync_deferred_reconfigure_restart(
    config_changed, topology_changed, expect_restart, mocker
):
    """slurmsync restarts slurmctld for a config change, but not for topology alone."""
    import slurmsync

    mocker.patch("slurmsync.lookup", return_value=Mock(is_controller=True))
    mocker.patch("slurmsync.reconfigure_slurm", return_value=config_changed)
    mocker.patch("slurmsync.update_topology", return_value=(topology_changed, Mock()))
    mocker.patch("util.should_mount_slurm_bucket", return_value=False)
    mocker.patch("util.is_active_controller", return_value=True)
    mocker.patch("util.run")
    for name in (
        "process_messages",
        "sync_instances",
        "sync_flex_migs",
        "sync_placement_groups",
        "sync_maintenance_reservation",
        "sync_opportunistic_maintenance",
        "install_custom_scripts",
        "repair.poll_operations",
    ):
        mocker.patch(f"slurmsync.{name}")
    mock_reconfigure = mocker.patch("util.scontrol_reconfigure")

    slurmsync.main()

    mock_reconfigure.assert_called_once()
    assert mock_reconfigure.call_args.kwargs["restart"] is expect_restart
def test_nodeset_slice_size():
    cfg = TstCfg(
        slurm_cluster_name="testcl",
        nodeset={
            "std_ns": TstNodeset(nodeset_name="std_ns"),
            "explicit_slice_ns": TstNodeset(nodeset_name="explicit_slice_ns", slice_size=18),
            "a4x_ns": TstNodeset(nodeset_name="a4x_ns", accelerator_topology="1x72", gpu={"count": 4}),
            "a4x_2slice_ns": TstNodeset(nodeset_name="a4x_2slice_ns", accelerator_topology="2x72", gpu={"count": 4}),
            "a3_topo_ns": TstNodeset(nodeset_name="a3_topo_ns", accelerator_topology="1x16", gpu={"count": 8}),
        },
    )
    lkp = util.Lookup(cfg)

    assert lkp.nodeset_slice_size("std_ns") == 1000
    assert lkp.nodeset_slice_size("explicit_slice_ns") == 18
    assert lkp.nodeset_slice_size("a4x_ns") == 18
    assert lkp.nodeset_slice_size("a4x_2slice_ns") == 36
    assert lkp.nodeset_slice_size("a3_topo_ns") == 2
    assert lkp.nodeset_slice_size("non_existent_ns") == 1000


def test_nodeset_slice_size_no_attrdict_autovivification():
    raw_dict = util.AttrDict({"nodeset_name": "cpu_ns"})
    cfg = TstCfg(slurm_cluster_name="testcl")
    setattr(cfg, "nodeset", {"cpu_ns": raw_dict})
    lkp = util.Lookup(cfg)
    assert lkp.nodeset_slice_size("cpu_ns") == 1000
    assert lkp.is_nodeset_mig("cpu_ns") is False
    # Confirm keys were not auto-vivified into raw_dict
    assert "slice_size" not in raw_dict
    assert "accelerator_topology" not in raw_dict
    assert "provisioning_engine" not in raw_dict
    assert "mig_name" not in raw_dict


def test_node_mig_name_gpu_topology_slices():
    cfg = TstCfg(
        slurm_cluster_name="testcl",
        nodeset={
            "a4x": TstNodeset(
                nodeset_name="a4x",
                node_count_static=36,
                accelerator_topology="1x72",
                gpu={"count": 4},
                slice_size=18,
                provisioning_engine="MIG",
            ),
        },
    )
    lkp = util.Lookup(cfg)

    # Slice 0 (nodes 0-17) -> mig-0
    assert lkp.node_mig_name("testcl-a4x-0") == "testcl-a4x-mig-0"
    assert lkp.node_mig_name("testcl-a4x-17") == "testcl-a4x-mig-0"

    # Slice 1 (nodes 18-35) -> mig-1
    assert lkp.node_mig_name("testcl-a4x-18") == "testcl-a4x-mig-1"
    assert lkp.node_mig_name("testcl-a4x-35") == "testcl-a4x-mig-1"


@unittest.mock.patch("util.ensure_execute")
@unittest.mock.patch.object(util.Lookup, "compute", new_callable=unittest.mock.PropertyMock)
def test_suspend_mig_nodes_gpu_topology_slices(mock_compute_prop, mock_execute):
    import suspend

    cfg = TstCfg(
        slurm_cluster_name="testcl",
        project="testproj",
        nodeset={
            "a4x": TstNodeset(
                nodeset_name="a4x",
                region="us-central1",
                node_count_static=36,
                accelerator_topology="1x72",
                gpu={"count": 4},
                slice_size=18,
                provisioning_engine="MIG",
            ),
        },
    )
    lkp = util.Lookup(cfg)
    mock_compute = unittest.mock.MagicMock()
    mock_compute_prop.return_value = mock_compute
    mock_execute.side_effect = lambda req: req.execute()
    mock_compute.regionInstanceGroupManagers().listManagedInstances().execute.return_value = {
        "managedInstances": [
            {"instance": "projects/testproj/zones/us-central1-a/instances/testcl-a4x-0"},
            {"instance": "projects/testproj/zones/us-central1-a/instances/testcl-a4x-18"},
        ]
    }

    # Suspend nodes across both slices
    suspend.suspend_mig_nodes(["testcl-a4x-0", "testcl-a4x-18"], lkp=lkp)

    delete_calls = mock_compute.regionInstanceGroupManagers().deleteInstances.call_args_list
    assert len(delete_calls) == 2
    del_migs = {call.kwargs["instanceGroupManager"] for call in delete_calls}
    assert del_migs == {"testcl-a4x-mig-0", "testcl-a4x-mig-1"}


def test_nodeset_slice_size_attrdict_no_autovivification():
    gpu_attr = util.AttrDict(type="nvidia-gb200")
    nodeset = TstNodeset(
        nodeset_name="a4x",
        node_count_static=36,
        accelerator_topology="1x72",
        gpu=gpu_attr,
        instance_template="projects/testproj/global/instanceTemplates/a4x-tmpl",
    )
    cfg = TstCfg(
        slurm_cluster_name="testcl",
        nodeset={"a4x": nodeset},
    )
    lkp = util.Lookup(cfg)

    mock_tmpl = unittest.mock.MagicMock()
    mock_accel = unittest.mock.MagicMock()
    mock_accel.count = 8
    mock_tmpl.machine_type.accelerators = [mock_accel]
    lkp.template_info = unittest.mock.MagicMock(return_value=mock_tmpl)

    slice_size = lkp.nodeset_slice_size("a4x")

    assert "count" not in gpu_attr
    lkp.template_info.assert_called_once_with("projects/testproj/global/instanceTemplates/a4x-tmpl")
    assert slice_size == 9


def test_is_nodeset_mig_strict_opt_in():
    """Verify is_nodeset_mig honors strict opt-in: accelerator_topology with AUTO or BULK_INSERT returns False."""
    cfg = TstCfg(
        slurm_cluster_name="testcl",
        nodeset={
            "a4x_auto": TstNodeset(
                nodeset_name="a4x_auto",
                accelerator_topology="1x72",
                provisioning_engine="AUTO",
            ),
            "a4x_bi": TstNodeset(
                nodeset_name="a4x_bi",
                accelerator_topology="1x72",
                provisioning_engine="BULK_INSERT",
            ),
            "a4x_mig": TstNodeset(
                nodeset_name="a4x_mig",
                accelerator_topology="1x72",
                provisioning_engine="MIG",
            ),
        },
    )
    lkp = util.Lookup(cfg)
    assert lkp.is_nodeset_mig("a4x_auto") is False
    assert lkp.is_nodeset_mig("a4x_bi") is False
    assert lkp.is_nodeset_mig("a4x_mig") is True



def test_has_block_topology_requires_exact_lowercase_topology():
    """Pins the contract that forces the nodeset module to normalize accelerator_topology.

    has_block_topology() compares against the literal "1x72". The nodeset module's
    outputs accept "1X72" and " 1x72 " (the validation regex is case-insensitive and
    trims), and every Terraform consumer normalizes with lower(trimspace(...)). If the
    value written into config.yaml were NOT normalized at source, such a nodeset would
    build correct slice MIGs with correct workload policies and then silently drop from
    topology/block to topology/tree, straddling NVLink domains with no error raised.

    If this test starts failing, do not relax it -- check that
    community/modules/compute/schedmd-slurm-gcp-v6-nodeset/main.tf still emits
    lower(trimspace(var.accelerator_topology)).
    """
    def _cfg(topo):
        return TstCfg(
            slurm_cluster_name="c",
            nodeset={
                "a4x": TstNodeset(
                    nodeset_name="a4x",
                    accelerator_topology=topo,
                    reservation_name="a4x-res",
                ),
            },
            partitions={"p": TstPartition(partition_name="p", partition_nodeset=["a4x"])},
        )

    part = NSDict(partition_name="p", partition_nodeset=["a4x"])

    # Normalized value: block topology is enabled.
    assert util.Lookup(_cfg("1x72")).has_block_topology(part) is True

    # Un-normalized variants must NOT silently enable block topology. These are exactly
    # the strings the nodeset module is responsible for folding into "1x72".
    for bad in ("1X72", "1x72 ", " 1x72"):
        assert util.Lookup(_cfg(bad)).has_block_topology(part) is False, (
            f"has_block_topology matched {bad!r}; the exact-match contract changed"
        )

    # A reservation is still required (pre-existing behavior, unchanged).
    no_res = TstCfg(
        slurm_cluster_name="c",
        nodeset={"a4x": TstNodeset(nodeset_name="a4x", accelerator_topology="1x72", reservation_name="")},
    )
    assert util.Lookup(no_res).has_block_topology(part) is False


def test_nodeset_slice_size_absent_for_non_mig_nodesets():
    """Zero-regression guard: Terraform must only hand slice_size/gpu_count to static MIG
    nodesets. partition.tf gates both on
    (nodeset_resolved_engine == "MIG" && !dws_flex.enabled).

    DWS Flex resolves to engine "MIG" but gets no slice MIGs, so it must be excluded too --
    it keeps using the runtime placement path, which derives hosts-per-slice from the live
    GCE machine type.
    """
    cfg = TstCfg(
        slurm_cluster_name="c",
        nodeset={
            # AUTO/BULK_INSERT and DWS Flex: Terraform emits null for both fields.
            "a4x_auto": TstNodeset(nodeset_name="a4x_auto", accelerator_topology="1x72",
                                   provisioning_engine="BULK_INSERT"),
            "a4x_flex": TstNodeset(nodeset_name="a4x_flex", accelerator_topology="1x72",
                                   provisioning_engine="MIG",
                                   dws_flex=util.NSDict(enabled=True, use_bulk_insert=False)),
            # Static MIG: Terraform supplies the authoritative slice size.
            "a4x_mig": TstNodeset(nodeset_name="a4x_mig", accelerator_topology="1x72",
                                  provisioning_engine="MIG", slice_size=18, gpu_count=4),
        },
    )
    lkp = util.Lookup(cfg)

    for ns in ("a4x_auto", "a4x_flex"):
        # TstNodeset is a dataclass, not an NSDict, so use getattr here. Production config
        # is an NSDict and takes the .get() branch in util/resume; both are covered.
        assert getattr(lkp.cfg.nodeset[ns], "slice_size", None) is None, f"{ns}: slice_size leaked"
        assert getattr(lkp.cfg.nodeset[ns], "gpu_count", None) is None, f"{ns}: gpu_count leaked"

    # Neither is a MIG nodeset at runtime, so node_mig_name is never reached for them.
    assert lkp.is_nodeset_mig("a4x_auto") is False
    assert lkp.is_nodeset_mig("a4x_flex") is False
    assert lkp.is_nodeset_mig("a4x_mig") is True

    # The static MIG nodeset shards on 18; a MIG nodeset without a topology keeps 1000.
    assert lkp.nodeset_slice_size("a4x_mig") == 18
    assert lkp.node_mig_name("c-a4x_mig-17") == "c-a4x_mig-mig-0"
    assert lkp.node_mig_name("c-a4x_mig-18") == "c-a4x_mig-mig-1"

def _mk_tpu_tpl(machine_name: str):
    return Mock(
        machine_type=MachineType(
            name=machine_name, guest_cpus=0, memory_mb=0, accelerators=[]
        ),
        gpu=None,
    )


@pytest.mark.parametrize(
    "machine_type,topology,expected_type,expected_chunk_size",
    [
        ("ct5lp-hightpu-4t", "2x4", "v5e", 2),
        ("ct5l-hightpu-4t", "2x4", "v5e", 2),
        ("ct5p-hightpu-4t", "2x2x2", "v5p", 2),
        ("ct6e-standard-4t", "2x4", "v6e", 2),
        ("tpu7x-standard-4t", "2x2x2", "tpu7x", 2),
        ("ct6e-standard-8t", "2x4", ValueError, None),
        ("ct6e-standard-1t", "2x4", ValueError, None),
        ("n1-standard-4", None, None, 1),
    ],
)

def test_node_tpu_info_and_chunk_size(
    machine_type, topology, expected_type, expected_chunk_size
):
    ns = TstNodeset(
        "tpuns",
        instance_template="tpl-tpuns",
        accelerator_topology=topology,
    )
    cfg = TstCfg(slurm_cluster_name="c", nodeset={"tpuns": ns})
    lkp = util.Lookup(cfg)
    lkp.template_info = Mock(return_value=_mk_tpu_tpl(machine_type))
    if expected_type is ValueError:
        with pytest.raises(ValueError, match="Unsupported TPU machine type"):
            lkp.node_tpu_info(ns) # type: ignore[arg-type]
    elif expected_type is None:
        assert lkp.node_tpu_info(ns) is None # type: ignore[arg-type]
        assert lkp.get_tpu_chunk_size(ns) == expected_chunk_size # type: ignore[arg-type]
    else:
        info = lkp.node_tpu_info(ns) # type: ignore[arg-type]
        assert info is not None
        assert info.type == expected_type
        assert info.tpus_per_node == 4
        assert lkp.get_tpu_chunk_size(ns) == expected_chunk_size # type: ignore[arg-type]

def test_tpu_lookup_and_device_constrain():
    from common import TstPartition

    ns_v6e_static = TstNodeset(
        "v6es",
        instance_template="tpl-v6e",
        node_count_static=4,
        node_count_dynamic_max=0,
        accelerator_topology="2x4",
    )
    ns_7x_dyn = TstNodeset(
        "tpu7xd",
        instance_template="tpl-7x",
        node_count_static=0,
        node_count_dynamic_max=4,
        accelerator_topology=None,
    )
    ns_cpu = TstNodeset(
        "cpu",
        instance_template="tpl-cpu",
        node_count_static=2,
        node_count_dynamic_max=0,
    )
    cfg = TstCfg(
        slurm_cluster_name="c",
        nodeset={"v6es": ns_v6e_static, "tpu7xd": ns_7x_dyn, "cpu": ns_cpu},
        partitions={
            "p_static": TstPartition("p_static", partition_nodeset=["v6es"]),
            "p_dyn": TstPartition("p_dyn", partition_nodeset=["tpu7xd"]),
            "p_cpu": TstPartition("p_cpu", partition_nodeset=["cpu"]),
        },
    )
    lkp = util.Lookup(cfg)

    def fake_template_info(tpl_link):
        if tpl_link == "tpl-v6e":
            return _mk_tpu_tpl("ct6e-standard-4t")
        if tpl_link == "tpl-7x":
            return _mk_tpu_tpl("tpu7x-standard-4t")
        return _mk_tpu_tpl("c2-standard-60")

    lkp.template_info = Mock(side_effect=fake_template_info)

    assert lkp.has_tpu_nodesets() is True
    assert lkp.is_tpu_nodeset("v6es") is True
    assert lkp.is_tpu_static_nodeset("v6es") is True
    assert lkp.is_tpu_dynamic_nodeset("v6es") is False

    assert lkp.is_tpu_nodeset("tpu7xd") is True
    assert lkp.is_tpu_static_nodeset("tpu7xd") is False
    assert lkp.is_tpu_dynamic_nodeset("tpu7xd") is True

    assert lkp.is_tpu_nodeset("cpu") is False
    assert lkp.is_tpu_static_partition(cfg.partitions["p_static"]) is True # type: ignore[arg-type]
    assert lkp.is_tpu_dynamic_partition(cfg.partitions["p_dyn"]) is True # type: ignore[arg-type]
    assert lkp.is_tpu_partition(cfg.partitions["p_cpu"]) is False # type: ignore[arg-type]

    assert lkp.remove_device_constrain_nodeset("v6es") is False
    assert lkp.remove_device_constrain_nodeset("tpu7xd") is True
    assert lkp.remove_device_constrain_nodeset("cpu") is False

    assert lkp.group_tpu_nodes_by_chunk_idx(
        ["c-v6es-0", "c-v6es-1", "c-v6es-2", "c-v6es-3"], chunk_size=2
    ) == {
        0: ["c-v6es-0", "c-v6es-1"],
        1: ["c-v6es-2", "c-v6es-3"],
    }


# ==============================================================================
# Tests for to_leaf_name, trim_self_link, and get_operation_req
# ==============================================================================


@pytest.mark.parametrize(
    "val,expected",
    [
        ("https://www.googleapis.com/compute/v1/projects/p/zones/us-central1-a", "us-central1-a"),
        ("https://www.googleapis.com/compute/v1/projects/p/zones/us-central1-a/", "us-central1-a"),
        ("https://www.googleapis.com/compute/v1/projects/p/zones/us-central1-a///", "us-central1-a"),
        ("projects/p/regions/us-central1", "us-central1"),
        ("us-central1-a", "us-central1-a"),
        ("  us-central1-a/  ", "us-central1-a"),
        ("  https://compute.googleapis.com/compute/v1/projects/p/zones/us-central1-a /  ", "us-central1-a"),
        ("a", "a"),
        ("//", ""),
        (" / ", ""),
        ("   ", ""),
        ("", ""),
        (None, ""),
        ("///", ""),
    ],
)
def test_to_leaf_name(val, expected):
    assert util.to_leaf_name(val) == expected


@pytest.mark.parametrize(
    "link,expected",
    [
        ("https://www.googleapis.com/compute/v1/projects/p/regions/us-central1", "us-central1"),
        ("https://www.googleapis.com/compute/v1/projects/p/regions/us-central1/", "us-central1"),
        ("us-central1", "us-central1"),  # Previously raised Exception!
        ("bare-resource-name", "bare-resource-name"),
        ("", ""),
    ],
)
def test_trim_self_link_idempotent(link, expected):
    """Verify trim_self_link is non-throwing and idempotent on bare names."""
    assert util.trim_self_link(link) == expected


def test_get_operation_req_zonal():
    lkp = unittest.mock.MagicMock()
    lkp.project = "test-project"

    # Full selfLink with trailing slash
    util.get_operation_req(
        lkp,
        "https://compute.googleapis.com/compute/v1/projects/p/zones/us-central1-a/operations/op-123/",
        zone="https://compute.googleapis.com/compute/v1/projects/p/zones/us-central1-a/",
    )
    lkp.compute.zoneOperations().get.assert_called_with(
        project="test-project", zone="us-central1-a", operation="op-123"
    )

    # Bare zone name
    util.get_operation_req(lkp, "op-456", zone="us-east1-b")
    lkp.compute.zoneOperations().get.assert_called_with(
        project="test-project", zone="us-east1-b", operation="op-456"
    )


def test_get_operation_req_regional():
    lkp = unittest.mock.MagicMock()
    lkp.project = "test-project"

    util.get_operation_req(
        lkp, "op-789", region="https://.../regions/europe-west4/"
    )
    lkp.compute.regionOperations().get.assert_called_with(
        project="test-project", region="europe-west4", operation="op-789"
    )


def test_get_operation_req_global():
    lkp = unittest.mock.MagicMock()
    lkp.project = "test-project"

    util.get_operation_req(lkp, "op-global")
    lkp.compute.globalOperations().get.assert_called_with(
        project="test-project", operation="op-global"
    )


def test_get_operation_req_empty_name():
    lkp = unittest.mock.MagicMock()
    lkp.project = "test-project"

    with pytest.raises(ValueError, match="Invalid operation name"):
        util.get_operation_req(lkp, "")

    with pytest.raises(ValueError, match="Invalid operation name"):
        util.get_operation_req(lkp, "   ///   ")
def _flex_lkp(machines: dict, selections):
    """Lookup whose primary template is n2-standard-16 plus the given fallback selections."""
    lkp = util.Lookup(TstCfg())
    lkp.template_info = Mock(return_value=NSDict({  # type: ignore[method-assign]
        "machine_type": machines["n2-standard-16"],
        "advancedMachineFeatures": NSDict({"threadsPerCore": None, "visibleCoreCount": None}),
    }))
    lkp.machine_type = Mock(side_effect=lambda n: machines[n])  # type: ignore[method-assign]

    nodeset = NSDict({
        "nodeset_name": "flex",
        "instance_template": "tpl",
        "instance_flexibility_policy": None if selections is None else NSDict(
            {"instance_selections": [NSDict(s) for s in selections]}
        ),
    })
    return lkp, nodeset


FLEX_MACHINES = {
    "n2-standard-16": util.MachineType(name="n2-standard-16", guest_cpus=16, memory_mb=65536, accelerators=[]),
    "n2-standard-8": util.MachineType(name="n2-standard-8", guest_cpus=8, memory_mb=32768, accelerators=[]),
    "n2-highmem-8": util.MachineType(name="n2-highmem-8", guest_cpus=8, memory_mb=65536, accelerators=[]),
}


def test_nodeset_machine_conf_no_policy_matches_template():
    lkp, nodeset = _flex_lkp(FLEX_MACHINES, None)
    assert lkp.nodeset_machine_conf(nodeset) == lkp.template_machine_conf("tpl")


def test_nodeset_machine_conf_floors_to_smallest_shape():
    lkp, nodeset = _flex_lkp(FLEX_MACHINES, [
        {"name": "fb", "rank": 2, "machine_types": ["n2-standard-8"]},
    ])
    got = lkp.nodeset_machine_conf(nodeset)
    primary = lkp.template_machine_conf("tpl")

    assert primary.cpus == 16 and got.cpus == 8
    assert got.memory < primary.memory
    # slurmctld rejects a node line whose geometry does not multiply out to CPUs.
    assert got.sockets * got.cores_per_socket * got.threads_per_core == got.cpus


def test_nodeset_machine_conf_mixes_min_cpu_and_min_memory():
    # n2-highmem-8 has the same memory as the 16-vCPU primary but half the CPUs.
    lkp, nodeset = _flex_lkp(FLEX_MACHINES, [
        {"name": "a", "rank": 1, "machine_types": ["n2-highmem-8"]},
        {"name": "b", "rank": 2, "machine_types": ["n2-standard-8"]},
    ])
    got = lkp.nodeset_machine_conf(nodeset)
    assert got.cpus == 8
    assert got.memory == lkp._machine_conf(FLEX_MACHINES["n2-standard-8"], 2, None).memory


def test_nodeset_machine_conf_raises_on_unresolvable_machine_type():
    machines = dict(FLEX_MACHINES)
    lkp, nodeset = _flex_lkp(machines, [
        {"name": "fb", "rank": 2, "machine_types": ["nonexistent-machine-type"]},
    ])
    # Falling back to the primary shape would oversize the node and DRAIN smaller fallback VMs.
    with pytest.raises(RuntimeError, match="nonexistent-machine-type"):
        lkp.nodeset_machine_conf(nodeset)


def test_nodeset_machine_conf_does_not_mutate_base_conf():
    # When the primary template has the fewest CPUs (e.g. n2-standard-8 primary with n2-standard-16
    # fallback that has less memory in a custom shape), nodeset_machine_conf must not mutate the
    # object returned by template_machine_conf in place.
    machines = {
        "n2-standard-16": util.MachineType(name="n2-standard-16", guest_cpus=16, memory_mb=65536, accelerators=[]),
        "n2-custom-32-32768": util.MachineType(name="n2-custom-32-32768", guest_cpus=32, memory_mb=32768, accelerators=[]),
    }
    lkp, nodeset = _flex_lkp(machines, [
        {"name": "fb", "rank": 2, "machine_types": ["n2-custom-32-32768"]},
    ])
    cached_base = lkp.template_machine_conf("tpl")
    orig_mem = cached_base.memory
    lkp.template_machine_conf = Mock(return_value=cached_base)  # type: ignore[method-assign]

    got = lkp.nodeset_machine_conf(nodeset)
    assert got.cpus == 16
    assert got.memory < orig_mem
    assert cached_base.memory == orig_mem


def test_machine_conf_does_not_autovivify_cached_template():
    # Non-SMT family so getThreadsPerCore short-circuits and never touches advancedMachineFeatures.
    machines = {
        "c4a-standard-16": util.MachineType(name="c4a-standard-16", guest_cpus=16, memory_mb=65536, accelerators=[]),
        "c4a-standard-8": util.MachineType(name="c4a-standard-8", guest_cpus=8, memory_mb=32768, accelerators=[]),
    }
    lkp = util.Lookup(TstCfg())
    template = NSDict({"machine_type": machines["c4a-standard-16"], "machineType": "c4a-standard-16"})
    lkp.template_info = Mock(return_value=template)  # type: ignore[method-assign]
    lkp.machine_type = Mock(side_effect=lambda n: machines[n])  # type: ignore[method-assign]
    nodeset = NSDict({
        "nodeset_name": "flex",
        "instance_template": "tpl",
        "instance_flexibility_policy": NSDict({"instance_selections": [NSDict({"machine_types": ["c4a-standard-8"]})]}),
    })

    lkp.template_machine_conf("tpl")
    got = lkp.nodeset_machine_conf(nodeset)

    assert got.cpus == 8
    assert "advancedMachineFeatures" not in template


def test_nodeset_machine_conf_visible_core_count_not_applied_to_smaller_fallback():
    lkp, nodeset = _flex_lkp(FLEX_MACHINES, [
        {"name": "fb", "rank": 2, "machine_types": ["n2-standard-8"]},
    ])
    lkp.template_info.return_value["machineType"] = "n2-standard-16"  # type: ignore[attr-defined]
    lkp.template_info.return_value["advancedMachineFeatures"]["visibleCoreCount"] = 6  # type: ignore[attr-defined]

    got = lkp.nodeset_machine_conf(nodeset)
    # Primary with visibleCoreCount=6 has 12 vCPUs (6 * 2 threads/core), whereas fallback
    # n2-standard-8 has 4 physical cores (8 vCPUs). Clamping visibleCoreCount to each shape's
    # physical core count yields min(6, 4) = 4 cores (8 vCPUs) rather than inflating to 12.
    assert got.cpus == 8
    assert got.cores_per_socket == 4

    # Conversely, when fallback has more physical cores than visibleCoreCount (e.g. t2d-standard-16
    # with 16 physical cores, tpc=1), it still inherits visibleCoreCount=6 from the template and
    # boots with 6 CPUs (6 cores * 1 thread/core).
    machines = dict(FLEX_MACHINES)
    machines["t2d-standard-16"] = util.MachineType(name="t2d-standard-16", guest_cpus=16, memory_mb=65536, accelerators=[])
    lkp2, nodeset2 = _flex_lkp(machines, [
        {"name": "fb", "rank": 2, "machine_types": ["t2d-standard-16"]},
    ])
    lkp2.template_info.return_value["machineType"] = "n2-standard-16"  # type: ignore[attr-defined]
    lkp2.template_info.return_value["advancedMachineFeatures"]["visibleCoreCount"] = 6  # type: ignore[attr-defined]
    got2 = lkp2.nodeset_machine_conf(nodeset2)
    assert got2.cpus == 6
    assert got2.cores_per_socket == 6
    assert got2.threads_per_core == 1


def test_nodeset_machine_conf_mixed_smt_and_non_smt_shapes():
    # Case A: Non-SMT primary (t2d-standard-16: 16 cores, supports_smt=False -> tpc=1) with
    # SMT fallback (n2d-standard-16: 8 cores, supports_smt=True -> tpc=2). Flooring across both
    # shapes must cap cores_per_socket to 8 (for n2d) and threads_per_core to 1 (for t2d).
    machines = {
        "t2d-standard-16": util.MachineType(name="t2d-standard-16", guest_cpus=16, memory_mb=65536, accelerators=[]),
        "n2d-standard-16": util.MachineType(name="n2d-standard-16", guest_cpus=16, memory_mb=65536, accelerators=[]),
    }
    lkp = util.Lookup(TstCfg())
    lkp.template_info = Mock(return_value=NSDict({  # type: ignore[method-assign]
        "machineType": "t2d-standard-16",
        "machine_type": machines["t2d-standard-16"],
        "advancedMachineFeatures": NSDict({"threadsPerCore": None, "visibleCoreCount": None}),
    }))
    lkp.machine_type = Mock(side_effect=lambda n: machines[n])  # type: ignore[method-assign]
    nodeset = NSDict({
        "nodeset_name": "flex_smt",
        "instance_template": "tpl",
        "instance_flexibility_policy": NSDict({
            "instance_selections": [
                NSDict({"name": "primary", "rank": 1, "machine_types": ["t2d-standard-16"]}),
                NSDict({"name": "fallback", "rank": 2, "machine_types": ["n2d-standard-16"]}),
            ]
        }),
    })
    got = lkp.nodeset_machine_conf(nodeset)
    assert got.cpus == 8
    assert got.cores_per_socket == 8
    assert got.threads_per_core == 1

    # Case B: SMT primary (n2d-standard-16) with smaller non-SMT fallback (t2d-standard-8:
    # 8 physical cores, tpc=1). Fallback must have tpc=1 and cores_per_socket=8, not tpc=2.
    machines["t2d-standard-8"] = util.MachineType(name="t2d-standard-8", guest_cpus=8, memory_mb=32768, accelerators=[])
    lkp.template_info.return_value["machineType"] = "n2d-standard-16"  # type: ignore[attr-defined]
    lkp.template_info.return_value["machine_type"] = machines["n2d-standard-16"]  # type: ignore[attr-defined]
    nodeset.instance_flexibility_policy.instance_selections = [
        NSDict({"name": "fb", "rank": 2, "machine_types": ["t2d-standard-8"]}),
    ]
    got_b = lkp.nodeset_machine_conf(nodeset)
    assert got_b.cpus == 8
    assert got_b.cores_per_socket == 8
    assert got_b.threads_per_core == 1


def test_nodeset_machine_conf_deterministic_tie_breaker():
    # n2-standard-32 (Sockets=2, CoresPerSocket=8, TPC=2) and c2d-standard-32
    # (Sockets=1, CoresPerSocket=16, TPC=2) both have 32 vCPUs and 16 physical cores.
    # Selection must be deterministic regardless of selection order.
    machines = {
        "n2-standard-64": util.MachineType(name="n2-standard-64", guest_cpus=64, memory_mb=262144, accelerators=[]),
        "n2-standard-32": util.MachineType(name="n2-standard-32", guest_cpus=32, memory_mb=131072, accelerators=[]),
        "c2d-standard-32": util.MachineType(name="c2d-standard-32", guest_cpus=32, memory_mb=131072, accelerators=[]),
    }
    lkp1 = util.Lookup(TstCfg())
    lkp1.template_info = Mock(return_value=NSDict({  # type: ignore[method-assign]
        "machineType": "n2-standard-64",
        "machine_type": machines["n2-standard-64"],
        "advancedMachineFeatures": NSDict({"threadsPerCore": None, "visibleCoreCount": None}),
    }))
    lkp1.machine_type = Mock(side_effect=lambda n: machines[n])  # type: ignore[method-assign]

    ns1 = NSDict({
        "nodeset_name": "flex_tie",
        "instance_template": "tpl",
        "instance_flexibility_policy": NSDict({
            "instance_selections": [
                NSDict({"name": "s1", "rank": 1, "machine_types": ["n2-standard-32", "c2d-standard-32"]}),
            ]
        }),
    })
    ns2 = NSDict({
        "nodeset_name": "flex_tie",
        "instance_template": "tpl",
        "instance_flexibility_policy": NSDict({
            "instance_selections": [
                NSDict({"name": "s1", "rank": 1, "machine_types": ["c2d-standard-32", "n2-standard-32"]}),
            ]
        }),
    })
    got1 = lkp1.nodeset_machine_conf(ns1)
    got2 = lkp1.nodeset_machine_conf(ns2)
    assert got1 == got2
    assert got1.cpus == 32
    assert got1.sockets == 1
    assert got1.cores_per_socket == 16


def test_nodeset_machine_conf_arm64_n4a_and_none_advanced_machine_features():
    # n4a and h3 are non-SMT families (supports_smt == False -> tpc=1), and
    # template.advancedMachineFeatures can be None on older/raw GCE template payloads.
    machines = {
        "c4a-standard-16": util.MachineType(name="c4a-standard-16", guest_cpus=16, memory_mb=65536, accelerators=[]),
        "n4a-standard-8": util.MachineType(name="n4a-standard-8", guest_cpus=8, memory_mb=32768, accelerators=[]),
        "h3-standard-88": util.MachineType(name="h3-standard-88", guest_cpus=88, memory_mb=360448, accelerators=[]),
    }
    assert machines["n4a-standard-8"].supports_smt is False
    assert machines["h3-standard-88"].supports_smt is False

    lkp = util.Lookup(TstCfg())
    lkp.template_info = Mock(return_value=NSDict({  # type: ignore[method-assign]
        "machineType": "c4a-standard-16",
        "machine_type": machines["c4a-standard-16"],
        "advancedMachineFeatures": None,
    }))
    lkp.machine_type = Mock(side_effect=lambda n: machines[n])  # type: ignore[method-assign]
    nodeset = NSDict({
        "nodeset_name": "flex_arm",
        "instance_template": "tpl",
        "instance_flexibility_policy": NSDict({
            "instance_selections": [
                NSDict({"name": "fb", "rank": 2, "machine_types": ["n4a-standard-8"]}),
            ]
        }),
    })
    got = lkp.nodeset_machine_conf(nodeset)
    assert got.cpus == 8
    assert got.cores_per_socket == 8
    assert got.threads_per_core == 1


def test_nodeset_machine_conf_physical_core_and_socket_inversion():
    # Physical-core inversion: n2-standard-24 (24 vCPUs, 12 cores, tpc=2) + t2d-standard-16 (16 vCPUs, 16 cores, tpc=1)
    # Must clamp cores_per_socket to min_total_cores=12 so n2-standard-24 does not DRAIN under CR_Core_Memory.
    machines = {
        "n2-standard-24": util.MachineType(name="n2-standard-24", guest_cpus=24, memory_mb=98304, accelerators=[]),
        "t2d-standard-16": util.MachineType(name="t2d-standard-16", guest_cpus=16, memory_mb=65536, accelerators=[]),
        "c3-standard-44": util.MachineType(name="c3-standard-44", guest_cpus=44, memory_mb=180224, accelerators=[]),
        "n2-standard-32": util.MachineType(name="n2-standard-32", guest_cpus=32, memory_mb=131072, accelerators=[]),
    }
    lkp = util.Lookup(TstCfg())
    lkp.template_info = Mock(return_value=NSDict({  # type: ignore[method-assign]
        "machineType": "n2-standard-24",
        "machine_type": machines["n2-standard-24"],
        "advancedMachineFeatures": NSDict({"threadsPerCore": None, "visibleCoreCount": None}),
    }))
    lkp.machine_type = Mock(side_effect=lambda n: machines[n])  # type: ignore[method-assign]

    # Also verify dict-formatted instance_selections
    nodeset = NSDict({
        "nodeset_name": "flex_core_inv",
        "instance_template": "tpl",
        "instance_flexibility_policy": NSDict({
            "instance_selections": {
                "selection-1": NSDict({"rank": 1, "machine_types": ["n2-standard-24", "t2d-standard-16"]}),
            }
        }),
    })
    got = lkp.nodeset_machine_conf(nodeset)
    assert got.sockets == 1
    assert got.cores_per_socket == 12
    assert got.threads_per_core == 1
    assert got.cpus == 12

    # Socket-count inversion: c3-standard-44 (1 socket, 22 cores) + n2-standard-32 (2 sockets, 8 cores/socket = 16 cores)
    lkp.template_info = Mock(return_value=NSDict({  # type: ignore[method-assign]
        "machineType": "c3-standard-44",
        "machine_type": machines["c3-standard-44"],
        "advancedMachineFeatures": NSDict({"threadsPerCore": None, "visibleCoreCount": None}),
    }))
    nodeset_sock = NSDict({
        "nodeset_name": "flex_sock_inv",
        "instance_template": "tpl",
        "instance_flexibility_policy": NSDict({
            "instance_selections": [
                NSDict({"rank": 1, "machine_types": ["c3-standard-44", "n2-standard-32"]}),
            ]
        }),
    })
    got_sock = lkp.nodeset_machine_conf(nodeset_sock)
    assert got_sock.sockets == 1
    assert got_sock.sockets_per_board == 1
    assert got_sock.cores_per_socket == 16
    assert got_sock.cpus == 32


def test_fetch_config_downloads_keep_order():
    from mock import patch
    def blob(text):
        return Mock(download_as_text=Mock(return_value=text))
    blobs = Mock(
        hash="new",
        core=blob("slurm_cluster_name: m22"),
        controller_addr=None,
        partition=[],
        nodeset=[blob(f"nodeset_name: ns{i}") for i in range(200)],
        nodeset_dyn=[],
        login_group=[],
    )
    with patch.object(util, "_list_config_blobs", return_value=blobs), \
         patch.object(util, "_assemble_config", side_effect=lambda **kw: kw):
        res = util._fetch_config(old_hash="old")
    assert res is not None
    kw, h = res
    assert h == "new"
    assert kw["core"] == {"slurm_cluster_name": "m22"}
    assert kw["nodesets"] == [{"nodeset_name": f"ns{i}"} for i in range(200)]


def test_fetch_config_download_error_propagates():
    from mock import patch
    bad = Mock(download_as_text=Mock(side_effect=RuntimeError("boom")))
    blobs = Mock(
        hash="new",
        core=Mock(download_as_text=Mock(return_value="slurm_cluster_name: m22")),
        controller_addr=None,
        partition=[],
        nodeset=[bad],
        nodeset_dyn=[],
        login_group=[],
    )
    with patch.object(util, "_list_config_blobs", return_value=blobs), \
         pytest.raises(RuntimeError, match="boom"):
        util._fetch_config(old_hash="old")


def test_yaml_load_reads_dumped_config():
    cfg = util.NSDict({"nodeset": {"a": {"node_conf": {"Weight": 1}, "zones": ["us-east1-b"]}}, "x": None})
    assert util._yaml_load(util.yaml.dump(cfg, Dumper=util.Dumper)) == cfg


def test_has_block_topology_for_unreserved_static_mig_slices():
    part = NSDict(partition_name="p", partition_nodeset=["a4x"])

    # Unreserved static MIG with normalized 2D GPU topology -> block topology enabled
    for topo in ("1x72", "2x36", "1x36"):
        cfg = TstCfg(
            slurm_cluster_name="c",
            nodeset={
                "a4x": TstNodeset(
                    nodeset_name="a4x",
                    provisioning_engine="MIG",
                    accelerator_topology=topo,
                    reservation_name="",
                ),
            },
            partitions={"p": TstPartition(partition_name="p", partition_nodeset=["a4x"])},
        )
        assert util.Lookup(cfg).has_block_topology(part) is True, topo

    # Un-normalized topology strings remain rejected even on MIG
    for bad in ("1X72", "1x72 ", " 1x72", "1x72\n", "2x2x4", ""):
        cfg = TstCfg(
            slurm_cluster_name="c",
            nodeset={
                "a4x": TstNodeset(
                    nodeset_name="a4x",
                    provisioning_engine="MIG",
                    accelerator_topology=bad,
                    reservation_name="",
                ),
            },
        )
        assert util.Lookup(cfg).has_block_topology(part) is False, bad

    # DWS Flex and TPU nodesets are excluded from A4X block topology
    flex_cfg = TstCfg(
        slurm_cluster_name="c",
        nodeset={
            "a4x": TstNodeset(
                nodeset_name="a4x",
                provisioning_engine="MIG",
                accelerator_topology="1x72",
                dws_flex=NSDict(enabled=True),
            ),
        },
    )
    assert util.Lookup(flex_cfg).has_block_topology(part) is False

    tpu_cfg = TstCfg(
        slurm_cluster_name="c",
        nodeset={
            "a4x": TstNodeset(
                nodeset_name="a4x",
                provisioning_engine="MIG",
                accelerator_topology="2x4",
                instance_template="tpu-tpl",
            ),
        },
    )
    lkp_tpu = util.Lookup(tpu_cfg)
    lkp_tpu.is_tpu_nodeset = Mock(return_value=True)  # type: ignore[method-assign]
    assert lkp_tpu.has_block_topology(part) is False

    # Empty partition_nodeset never enables block topology
    assert util.Lookup(tpu_cfg).has_block_topology(NSDict(partition_name="empty", partition_nodeset=[])) is False


def test_get_metadata_ephemeral_port_exhaustion_does_not_poison_unreachable(mocker):
    import errno
    import requests as requests_lib

    orig_unreachable = util._metadata_unreachable
    try:
        util._metadata_unreachable = False
        mock_get = mocker.patch("util.requests_lib.get")

        # 1. EADDRNOTAVAIL (Errno 99) must NOT poison _metadata_unreachable
        port_err = requests_lib.exceptions.ConnectionError(
            OSError(errno.EADDRNOTAVAIL, "Cannot assign requested address")
        )
        mock_get.side_effect = port_err
        with pytest.raises(util.MetadataNotFoundError):
            util.get_metadata("instance/name", silent=True)
        assert util._metadata_unreachable is False

        # 2. Genuine missing metadata server (e.g. ECONNREFUSED on-prem) still sets _metadata_unreachable
        conn_refused = requests_lib.exceptions.ConnectionError(
            OSError(errno.ECONNREFUSED, "Connection refused")
        )
        mock_get.side_effect = conn_refused
        with pytest.raises(util.MetadataNotFoundError):
            util.get_metadata("instance/name", silent=True)
        assert util._metadata_unreachable is True
        assert mock_get.call_count == 2
    finally:
        util._metadata_unreachable = orig_unreachable


def test_retry_exception_includes_transient_5xx():
    json_hdr = {"content-type": "application/json"}
    err_502 = HttpError(httplib2.Response({"status": "502", **json_hdr}), b'{"error":{"message":"Bad Gateway"}}')
    assert util.retry_exception(err_502) is True
    err_503 = HttpError(httplib2.Response({"status": "503", **json_hdr}), b'{"error":{"message":"Backend Error"}}')
    assert util.retry_exception(err_503) is True

    # HTTP 503 stockout variants must fail fast so callers can handle capacity errors
    for payload in (
        b'{"error":{"code":503,"message":"Region does not currently have sufficient capacity","errors":[{"reason":"insufficientCapacity"}]}}',
        b'{"error":{"code":503,"message":"Pool exhausted","errors":[{"reason":"resourcePoolExhausted"}]}}',
        b'{"error":{"code":503,"message":"RESOURCE_POOL_EXHAUSTED"}}',
        b'{"error":{"code":503,"message":"INSUFFICIENT_CAPACITY"}}',
        b'{"error":{"code":503,"message":"The zone \'projects/p/zones/z\' does not have enough resources available to fulfill the request.","errors":[{"reason":"backendError"}]}}',
        b'{"error":{"code":503,"message":"The regional resource pool is exhausted.","errors":[{"reason":"backendError"}]}}',
    ):
        err_503_stockout = HttpError(httplib2.Response({"status": "503", **json_hdr}), payload)
        assert util.retry_exception(err_503_stockout) is False

    # HTTP 429 quota/rate limit (RESOURCE_EXHAUSTED) must still retry
    err_429 = HttpError(
        httplib2.Response({"status": "429", **json_hdr}),
        b'{"error":{"status":"RESOURCE_EXHAUSTED","message":"Quota exceeded"}}',
    )
    assert util.retry_exception(err_429) is True

    err_400 = HttpError(httplib2.Response({"status": "400", **json_hdr}), b'{"error":{"message":"Invalid value"}}')
    assert util.retry_exception(err_400) is False

    # Client errors (400/404/409) never retry even if body contains retryable tokens
    for status in ("400", "404", "409"):
        err_client = HttpError(
            httplib2.Response({"status": status, **json_hdr}),
            b'{"error":{"message":"Rate Limit Exceeded Backend Error Cannot assign requested address"}}',
        )
        assert util.retry_exception(err_client) is False

    # Other 4xx codes are permanent too, even if the body contains transient tokens
    for status in ("401", "403", "405", "412"):
        err_client = HttpError(
            httplib2.Response({"status": status, **json_hdr}),
            b'{"error":{"message":"Backend Error Internal Error Service Unavailable"}}',
        )
        assert util.retry_exception(err_client) is False

    # A 403 rate limit must still retry
    err_403 = HttpError(
        httplib2.Response({"status": "403", **json_hdr}),
        b'{"error":{"message":"Rate Limit Exceeded","errors":[{"reason":"rateLimitExceeded"}]}}',
    )
    assert util.retry_exception(err_403) is True
    assert util._is_rate_limit_exception(err_403) is True


def test_ensure_execute_retries_ephemeral_port_exhaustion(mocker):
    import errno

    mocker.patch("util.sleep")
    req = Mock()
    port_err = RuntimeError("RefreshError: [Errno 99] Cannot assign requested address")
    port_err.__cause__ = OSError(errno.EADDRNOTAVAIL, "Cannot assign requested address")
    req.execute.side_effect = [port_err, {"status": "DONE"}]

    assert util.ensure_execute(req) == {"status": "DONE"}
    assert req.execute.call_count == 2
    assert util.retry_exception(port_err) is True


def test_ensure_execute_retries_socket_timeout_and_raises_on_exhaustion(mocker):
    import socket

    mock_sleep = mocker.patch("util.sleep")
    mock_warn = mocker.patch.object(util.log, "warning")
    mock_err = mocker.patch.object(util.log, "error")

    req_503 = Mock()
    err_503 = HttpError(httplib2.Response({"status": "503"}), b"Backend Error")
    req_503.execute.side_effect = [err_503, {"status": "DONE"}]
    assert util.ensure_execute(req_503) == {"status": "DONE"}
    assert mock_warn.call_count == 1
    assert mock_err.call_count == 0

    # Persistent 503 uses short transient retry budget (< 30s total sleep, 5 attempts)
    mock_sleep.reset_mock()
    req_503_fail = Mock()
    req_503_fail.execute.side_effect = err_503
    with pytest.raises(HttpError):
        util.ensure_execute(req_503_fail)
    assert req_503_fail.execute.call_count == 5
    slept_503 = sum(c.args[0] for c in mock_sleep.call_args_list)
    assert 0 < slept_503 < 30

    req = Mock()
    req.execute.side_effect = [socket.timeout("read timed out"), {"status": "DONE"}]
    assert util.ensure_execute(req) == {"status": "DONE"}
    assert req.execute.call_count == 2

    # Persistent socket.timeout also uses short transient retry budget (< 30s total sleep)
    mock_sleep.reset_mock()
    req_fail = Mock()
    req_fail.execute.side_effect = socket.timeout("persistent read timeout")
    with pytest.raises(socket.timeout, match="persistent read timeout"):
        util.ensure_execute(req_fail)
    assert req_fail.execute.call_count == 5
    slept_timeout = sum(c.args[0] for c in mock_sleep.call_args_list)
    assert 0 < slept_timeout < 30

    # Rate-limit 429 keeps the full 20-attempt backoff_delay window and raises on exhaustion
    mock_sleep.reset_mock()
    err_429 = HttpError(httplib2.Response({"status": "429"}), b"Rate Limit Exceeded")
    req_429_fail = Mock()
    req_429_fail.execute.side_effect = err_429
    with pytest.raises(HttpError):
        util.ensure_execute(req_429_fail)
    assert req_429_fail.execute.call_count == 20


def _fake_batch_api(mocker, on_exec):
    """Patch util so that batch_execute talks to a fake compute batch API.

    Each batch.execute() calls on_exec(added, callback), where added is the list of
    (request_id, request) pairs in that batch. Returns the util.sleep mock.
    """
    def fake_new_batch(callback):
        added = []
        batch = Mock()
        batch.add.side_effect = lambda req, request_id: added.append((request_id, req))
        batch.execute.side_effect = lambda: on_exec(added, callback)
        return batch

    lkp = Mock()
    lkp.compute.new_batch_http_request.side_effect = fake_new_batch
    mocker.patch("util.universe_domain", return_value=util.DEFAULT_UNIVERSE_DOMAIN)
    mocker.patch("util.lookup", return_value=lkp)
    return mocker.patch("util.sleep")


def test_batch_execute_caps_transient_retries(mocker):
    err_503 = HttpError(httplib2.Response({"status": "503"}), b"Backend Error")
    exec_calls = 0
    node0_calls = 0

    def on_exec_503(added, callback):
        nonlocal exec_calls, node0_calls
        exec_calls += 1
        for rid, _ in added:
            if rid == "node-0":
                node0_calls += 1
            # Newly pulled wave-2 request fails once on wave 5 then succeeds on wave 6
            if rid == "late-node" and exec_calls > 5:
                callback(rid, {"status": "DONE"}, None)
            else:
                callback(rid, None, err_503)

    mock_sleep = _fake_batch_api(mocker, on_exec_503)
    mocker.patch.object(util, "API_REQ_LIMIT", 1)
    mock_warn = mocker.patch.object(util.log, "warning")
    log_err = Mock()

    req_bad = Mock()
    req_late = Mock()
    orig_requests = {"node-0": req_bad, "late-node": req_late}
    done, failed = util.batch_execute(orig_requests, log_err=log_err)
    assert orig_requests == {"node-0": req_bad, "late-node": req_late}
    assert done == {"late-node": {"status": "DONE"}}
    assert failed == {"node-0": (req_bad, err_503)}
    assert node0_calls == 4  # the first try and 3 retries
    assert exec_calls == 6  # 4 attempts (3 retries) on node-0 + 2 attempts on late-node
    assert log_err.call_count == 1
    assert mock_warn.call_count >= 1
    total_slept = sum(c.args[0] for c in mock_sleep.call_args_list)
    assert 0 < total_slept < 60

    # Rate-limit 429 still uses the 100s quota window and caps at 12 retries per request
    err_429 = HttpError(httplib2.Response({"status": "429"}), b"Rate Limit Exceeded")
    rl_calls = 0

    def on_exec_429(added, callback):
        nonlocal rl_calls
        rl_calls += 1
        for rid, _ in added:
            callback(rid, None, err_429)

    mock_sleep = _fake_batch_api(mocker, on_exec_429)
    req_rl = Mock()
    done_rl, failed_rl = util.batch_execute({"rl-0": req_rl}, log_err=Mock())
    assert done_rl == {}
    assert failed_rl == {"rl-0": (req_rl, err_429)}
    assert rl_calls == 13
    assert mock_sleep.call_count == 12
    assert all(c.args[0] > 50 for c in mock_sleep.call_args_list)


def test_batch_execute_request_with_rate_limit_then_transient_error(mocker):
    err_429 = HttpError(httplib2.Response({"status": "429"}), b"Rate Limit Exceeded")
    err_503 = HttpError(httplib2.Response({"status": "503"}), b"Backend Error")
    answers = [err_429, err_503, None]  # the third try succeeds

    def on_exec(added, callback):
        exc = answers.pop(0)
        for rid, _ in added:
            callback(rid, None if exc else {"status": "DONE"}, exc)

    mock_sleep = _fake_batch_api(mocker, on_exec)
    log_err = Mock()

    done, failed = util.batch_execute({"node-0": Mock()}, log_err=log_err)
    assert done == {"node-0": {"status": "DONE"}}
    assert failed == {}
    log_err.assert_not_called()
    waits = [c.args[0] for c in mock_sleep.call_args_list]
    assert len(waits) == 2
    assert waits[0] > 50  # rate limit: rest of the 100 s window
    assert waits[1] == 2.0  # transient error: short wait


def test_batch_execute_without_retry(mocker):
    err_429 = HttpError(httplib2.Response({"status": "429"}), b"Rate Limit Exceeded")
    err_503 = HttpError(httplib2.Response({"status": "503"}), b"Backend Error")
    calls = 0

    def on_exec(added, callback):
        nonlocal calls
        calls += 1
        for rid, _ in added:
            if rid == "ok":
                callback(rid, {"status": "DONE"}, None)
            else:
                callback(rid, None, err_429)

    mock_sleep = _fake_batch_api(mocker, on_exec)
    req_bad = Mock()
    done, failed = util.batch_execute({"ok": Mock(), "bad": req_bad}, log_err=Mock(), retry=False)
    assert done == {"ok": {"status": "DONE"}}
    assert failed == {"bad": (req_bad, err_429)}
    assert calls == 1
    mock_sleep.assert_not_called()

    # a batch call that fails as a whole is not tried again either
    calls = 0

    def on_exec_fail(added, callback):
        nonlocal calls
        calls += 1
        raise err_503

    mock_sleep = _fake_batch_api(mocker, on_exec_fail)
    req = Mock()
    done, failed = util.batch_execute({"a": req}, log_err=Mock(), retry=False)
    assert (done, failed) == ({}, {"a": (req, err_503)})
    assert calls == 1
    mock_sleep.assert_not_called()


def test_ensure_execute_last_attempt_transient_error_raises_without_sleep(mocker):
    """A transient error on the last attempt is raised at once: no retry follows it."""
    import errno
    import socket

    mock_sleep = mocker.patch("util.sleep")
    err_429 = HttpError(httplib2.Response({"status": "429"}), b"Rate Limit Exceeded")
    err_503 = HttpError(httplib2.Response({"status": "503"}), b"Backend Error")
    port_err = RuntimeError("RefreshError: [Errno 99] Cannot assign requested address")
    port_err.__cause__ = OSError(errno.EADDRNOTAVAIL, "Cannot assign requested address")

    for last in (err_503, socket.timeout("read timed out"), port_err):
        mock_sleep.reset_mock()
        req = Mock()
        req.execute.side_effect = [err_429] * 19 + [last]
        with pytest.raises(type(last)):
            util.ensure_execute(req)
        assert req.execute.call_count == 20
        # 19 rate-limit waits, none after the last attempt
        assert mock_sleep.call_count == 19


def test_ensure_execute_does_not_retry_client_or_capacity_errors(mocker):
    mock_sleep = mocker.patch("util.sleep")
    json_hdr = {"content-type": "application/json"}
    errors = [
        HttpError(httplib2.Response({"status": "404", **json_hdr}), b'{"error":{"message":"not found"}}'),
        HttpError(httplib2.Response({"status": "409", **json_hdr}), b'{"error":{"message":"already exists"}}'),
        HttpError(
            httplib2.Response({"status": "503", **json_hdr}),
            b'{"error":{"code":503,"message":"Zone does not currently have sufficient capacity","errors":[{"reason":"insufficientCapacity"}]}}',
        ),
    ]
    for err in errors:
        req = Mock()
        req.execute.side_effect = err
        with pytest.raises(HttpError):
            util.ensure_execute(req)
        assert req.execute.call_count == 1
    mock_sleep.assert_not_called()


def test_batch_execute_failed_batch_keeps_results_of_other_batches(mocker):
    err_403 = HttpError(httplib2.Response({"status": "403"}), b"Forbidden")

    def on_exec(added, callback):
        # 1,001 requests give a batch of 1,000 and a batch of 1; the small one fails as a whole
        if len(added) == 1:
            raise err_403
        for rid, _ in added:
            callback(rid, {"status": "DONE"}, None)

    mock_sleep = _fake_batch_api(mocker, on_exec)
    log_err = Mock()

    requests = {f"node-{i}": Mock() for i in range(1001)}
    done, failed = util.batch_execute(requests, log_err=log_err)  # must not raise
    assert len(requests) == 1001  # the caller's dict is untouched
    assert set(done) == {f"node-{i}" for i in range(1000)}
    assert failed == {"node-1000": (requests["node-1000"], err_403)}
    assert log_err.call_count == 1
    mock_sleep.assert_not_called()  # a 403 is not retried


def test_reservation_lookups_retry_via_ensure_execute(mocker):
    mocker.patch("util.sleep")
    err_503 = HttpError(httplib2.Response({"status": "503"}), b"Backend Error")
    res_req = Mock()
    res_req.execute.side_effect = [err_503, {"name": "res-1"}]
    fut_req = Mock()
    fut_req.execute.side_effect = [err_503, {"name": "fut-1"}]

    compute = Mock()
    compute.reservations.return_value.get.return_value = res_req
    compute.futureReservations.return_value.get.return_value = fut_req

    lkp = util.Lookup(TstCfg())
    mocker.patch.object(util.Lookup, "compute", new_callable=mocker.PropertyMock, return_value=compute)

    assert lkp._get_reservation("p", "us-central1-a", "res-1") == {"name": "res-1"}
    assert res_req.execute.call_count == 2
    assert lkp._get_future_reservation("p", "us-central1-a", "fut-1") == {"name": "fut-1"}
    assert fut_req.execute.call_count == 2


@pytest.mark.parametrize(
    "machine_type_name,mt_accels,guest_accels,expected_gpu",
    [
        (
            "a3-highgpu-8g",
            [AcceleratorInfo(type="nvidia-h100-80gb", count=8)],
            [],
            AcceleratorInfo(type="nvidia-h100-80gb", count=8),
        ),
        (
            "n1-standard-8",
            [],
            [{"acceleratorType": "nvidia-tesla-t4", "acceleratorCount": 2}],
            AcceleratorInfo(type="nvidia-tesla-t4", count=2),
        ),
        ("c3-standard-44", [], None, None),
        (
            "tpu7x-standard-4t",
            [AcceleratorInfo(type="tpu7x", count=4)],
            None,
            None,
        ),
    ],
)
def test_template_info_json_cache_round_trip(
    tmp_path, mocker, machine_type_name, mt_accels, guest_accels, expected_gpu
):
    cache_dir = tmp_path / "cache"
    cache_dir.mkdir(mode=0o700)
    fc = file_cache.FileCache(cache_dir)
    mocker.patch("file_cache.cache", return_value=fc)
    mt = MachineType(
        name=machine_type_name,
        guest_cpus=44,
        memory_mb=180224,
        accelerators=mt_accels,
    )
    props: dict = {"machineType": machine_type_name}
    if guest_accels is not None:
        props["guestAccelerators"] = guest_accels
    ensure_mock = mocker.patch(
        "util.ensure_execute",
        return_value={"properties": props},
    )
    mocker.patch.object(util.Lookup, "machine_type", return_value=mt)
    mocker.patch.object(util.Lookup, "compute", new_callable=PropertyMock, return_value=Mock())

    link = f"projects/p/global/instanceTemplates/tpl-{machine_type_name}"
    first = util.Lookup(TstCfg()).template_info(link)
    second = util.Lookup(TstCfg()).template_info(link)

    assert ensure_mock.call_count == 1
    assert second.name == f"tpl-{machine_type_name}"
    assert second.link == link
    assert second.machineType == machine_type_name
    assert isinstance(second.machine_type, MachineType)
    assert second.machine_type == mt
    assert second.machine_type.family == mt.family
    assert second.machine_type.sockets == mt.sockets
    assert second.machine_type.supports_smt == mt.supports_smt
    assert second.gpu == expected_gpu
    assert first.gpu == expected_gpu


@pytest.mark.parametrize(
    "bad_cached",
    [
        None,
        "text",
        ["not", "a", "dict"],
        {"machine_type": {"name": "c3-standard-44", "guest_cpus": 4, "memory_mb": 1024}},
        {"machineType": "", "machine_type": {"name": "c3-standard-44", "guest_cpus": 4, "memory_mb": 1024}},
        {"machineType": 123, "machine_type": {"name": "c3-standard-44", "guest_cpus": 4, "memory_mb": 1024}},
        {"machineType": "c3-standard-44", "machine_type": "c3-standard-44"},
        {"machineType": "c3-standard-44", "machine_type": {"name": "", "guest_cpus": 4, "memory_mb": 1024}},
        {"machineType": "c3-standard-44", "machine_type": {"name": "c3-standard-44"}},
        {"machineType": "c3-standard-44", "machine_type": {"name": "c3-standard-44", "guest_cpus": True, "memory_mb": 1024}},
        {"machineType": "c3-standard-44", "machine_type": {"name": "c3-standard-44", "guest_cpus": 0, "memory_mb": 1024}},
        {"machineType": "c3-standard-44", "machine_type": {"name": "c3-standard-44", "guest_cpus": 4, "memory_mb": -1}},
        {"machineType": "c3-standard-44", "machine_type": {"name": "c3-standard-44", "guest_cpus": 4, "memory_mb": 1024, "accelerators": "bad"}},
        {"machineType": "c3-standard-44", "machine_type": {"name": "c3-standard-44", "guest_cpus": 4, "memory_mb": 1024, "accelerators": [{"type": "gpu", "count": 0}]}},
        {"machineType": "n1-standard-8", "machine_type": {"name": "n1-standard-8", "guest_cpus": 8, "memory_mb": 1024}, "guestAccelerators": "bad"},
        {"machineType": "n1-standard-8", "machine_type": {"name": "n1-standard-8", "guest_cpus": 8, "memory_mb": 1024}, "guestAccelerators": [{"acceleratorType": "nvidia-tesla-t4"}]},
    ],
)
def test_restore_cached_template_rejects_invalid_shapes(bad_cached):
    assert util.Lookup._restore_cached_template(bad_cached) is None


def test_template_info_refetches_and_overwrites_incompatible_cache(tmp_path, mocker):
    cache_dir = tmp_path / "cache"
    cache_dir.mkdir(mode=0o700)
    fc = file_cache.FileCache(cache_dir)
    fc.set("tpl-bad", {"name": "tpl-bad", "machine_type": {"name": "c3-standard-44"}})
    assert (cache_dir / "tpl-bad").exists()
    mocker.patch("file_cache.cache", return_value=fc)
    mt = MachineType(name="c3-standard-44", guest_cpus=44, memory_mb=180224, accelerators=[])
    ensure_mock = mocker.patch(
        "util.ensure_execute",
        return_value={"properties": {"machineType": "c3-standard-44"}},
    )
    mocker.patch.object(util.Lookup, "machine_type", return_value=mt)
    mocker.patch.object(util.Lookup, "compute", new_callable=PropertyMock, return_value=Mock())

    link = "projects/p/global/instanceTemplates/tpl-bad"
    got = util.Lookup(TstCfg()).template_info(link)
    got_again = util.Lookup(TstCfg()).template_info(link)
    assert ensure_mock.call_count == 1
    assert got.machine_type == mt
    assert got_again.machine_type == mt


def test_template_info_prefetches_uncached_nodeset_templates_and_strips_metadata(mocker, tmp_path):
    cache = file_cache.FileCache(tmp_path)
    mocker.patch("file_cache.cache", return_value=cache)

    ns_without_tpl = NSDict(nodeset_name="notpl")
    cfg = TstCfg(
        project="hpc-proj",
        nodeset={
            "ns0": TstNodeset("ns0", instance_template="projects/hpc-proj/global/instanceTemplates/tpl-0"),
            "ns1": TstNodeset("ns1", instance_template="projects/hpc-proj/regions/us-central1/instanceTemplates/tpl-1"),
            "notpl": ns_without_tpl,  # type: ignore[dict-item]
        },
    )
    lkp = util.Lookup(cfg)
    lkp.hybrid_setup = True
    lkp.machine_type = Mock(  # type: ignore[method-assign]
        return_value=util.MachineType(name="c2d-standard-2", guest_cpus=2, memory_mb=8192, accelerators=[])
    )
    lkp.machine_types = Mock(return_value={})  # type: ignore[method-assign]
    mock_compute = Mock()
    mocker.patch.object(util.Lookup, "compute", new_callable=PropertyMock, return_value=mock_compute)

    batch_mock = mocker.patch(
        "util.batch_execute",
        return_value=(
            {
                "tpl-0": {"properties": {"machineType": "c2d-standard-2", "metadata": {"items": [{"key": "startup-script", "value": "x" * 1000}]}}},
                "tpl-1": {"properties": {"machineType": "c2d-standard-2", "metadata": {"items": [{"key": "startup-script", "value": "y" * 1000}]}}},
            },
            {},
        ),
    )
    single_mock = mocker.patch("util.ensure_execute")

    t0 = lkp.template_info("projects/hpc-proj/global/instanceTemplates/tpl-0")
    cache_get = mocker.spy(cache, "get")
    t1 = lkp.template_info("projects/hpc-proj/regions/us-central1/instanceTemplates/tpl-1")
    cache_get.assert_not_called()  # tpl-1 is served from memory, not read back from the file cache

    # one request per template, keyed by template name; a failed request is only a warning
    batch_mock.assert_called_once_with(
        {
            "tpl-0": mock_compute.instanceTemplates.return_value.get.return_value,
            "tpl-1": mock_compute.regionInstanceTemplates.return_value.get.return_value,
        },
        log_err=util.log.warning,
        retry=False,
    )
    single_mock.assert_not_called()
    mock_compute.instanceTemplates().get.assert_called_once_with(
        project="hpc-proj", instanceTemplate="tpl-0"
    )
    mock_compute.regionInstanceTemplates().get.assert_called_once_with(
        project="hpc-proj", region="us-central1", instanceTemplate="tpl-1"
    )
    assert "instance_template" not in ns_without_tpl
    assert t0.name == "tpl-0"
    assert t1.name == "tpl-1"
    assert "metadata" not in t0
    assert "metadata" not in t1

    # Fresh Lookup reloads both templates from FileCache without any API calls.
    batch_mock.reset_mock()
    lkp2 = util.Lookup(cfg)
    lkp2.hybrid_setup = True
    lkp2.machine_type = lkp.machine_type  # type: ignore[method-assign]
    t0_cached = lkp2.template_info("projects/hpc-proj/global/instanceTemplates/tpl-0")
    t1_cached = lkp2.template_info("projects/hpc-proj/regions/us-central1/instanceTemplates/tpl-1")
    batch_mock.assert_not_called()
    single_mock.assert_not_called()
    assert t0_cached.name == "tpl-0"
    assert t1_cached.name == "tpl-1"
    assert "metadata" not in t0_cached


def test_prefetch_nodeset_templates_isolates_broken_template(tmp_path, mocker):
    cache = file_cache.FileCache(tmp_path)
    mocker.patch("file_cache.cache", return_value=cache)
    tpl_base = "projects/hpc-proj/global/instanceTemplates"
    cfg = TstCfg(
        project="hpc-proj",
        nodeset={
            "bad": TstNodeset("bad", instance_template=f"{tpl_base}/tpl-bad"),
            "good": TstNodeset("good", instance_template=f"{tpl_base}/tpl-good"),
        },
    )
    lkp = util.Lookup(cfg)
    lkp.hybrid_setup = True
    mocker.patch.object(util.Lookup, "compute", new_callable=PropertyMock, return_value=Mock())
    lkp.machine_types = Mock(return_value={})  # type: ignore[method-assign]
    mocker.patch(
        "util.batch_execute",
        return_value=(
            {
                "tpl-bad": {"properties": {"machineType": "missing-type"}},
                "tpl-good": {"properties": {"machineType": "n2-custom-4-8192"}},
            },
            {},
        ),
    )
    good_info = lkp.template_info(f"{tpl_base}/tpl-good")
    assert good_info.name == "tpl-good"

    # The broken template is not hidden: asking for it raises its error.
    mocker.patch("util.ensure_execute", return_value={"properties": {"machineType": "missing-type"}})
    with pytest.raises(Exception, match="machine type missing-type not found"):
        lkp.template_info(f"{tpl_base}/tpl-bad")


def test_prefetch_nodeset_templates_tries_failing_machine_types_once(tmp_path, mocker):
    """A failing machine type list ends the prefetch after one attempt, before the batch request,
    and the single lookup then raises the error."""
    mocker.patch("file_cache.cache", return_value=file_cache.FileCache(tmp_path))
    mocker.patch.object(util.Lookup, "compute", new_callable=PropertyMock, return_value=Mock())
    tpl_base = "projects/hpc-proj/global/instanceTemplates"
    cfg = TstCfg(
        project="hpc-proj",
        nodeset={f"ns{i}": TstNodeset(f"ns{i}", instance_template=f"{tpl_base}/tpl-{i}") for i in range(5)},
    )
    lkp = util.Lookup(cfg)
    lkp.machine_types = Mock(side_effect=RuntimeError("list failed"))  # type: ignore[method-assign]
    batch_mock = mocker.patch("util.batch_execute")
    mocker.patch("util.ensure_execute", return_value={"properties": {"machineType": "c2d-standard-2"}})

    for name in ("tpl-0", "tpl-1"):
        with pytest.raises(RuntimeError, match="list failed"):
            lkp.template_info(f"{tpl_base}/{name}")

    batch_mock.assert_not_called()
    assert lkp.machine_types.call_count == 3  # once in the prefetch, once per single lookup


def test_prefetch_nodeset_templates_caches_copy_taken_before_publishing(tmp_path, mocker):
    """A reader that changes a prefetched template does not change what is written to the file cache."""
    cache = file_cache.FileCache(tmp_path)
    mocker.patch("file_cache.cache", return_value=cache)
    mocker.patch.object(util.Lookup, "compute", new_callable=PropertyMock, return_value=Mock())
    tpl_base = "projects/hpc-proj/global/instanceTemplates"
    cfg = TstCfg(
        project="hpc-proj",
        nodeset={f"ns{i}": TstNodeset(f"ns{i}", instance_template=f"{tpl_base}/tpl-{i}") for i in range(2)},
    )
    mocker.patch(
        "util.batch_execute",
        return_value=({f"tpl-{i}": {"properties": {"machineType": "n2-custom-4-8192"}} for i in range(2)}, {}),
    )

    class ReadOnPublish(dict):
        def __setitem__(self, name, tpl):
            super().__setitem__(name, tpl)
            tpl.advancedMachineFeatures  # reading a missing attribute adds the key to the template

    lkp = util.Lookup(cfg)
    lkp.machine_types = Mock(return_value={})  # type: ignore[method-assign]
    lkp._prefetched_templates = ReadOnPublish()
    assert "advancedMachineFeatures" in lkp.template_info(f"{tpl_base}/tpl-0")
    cached = cache.get("tpl-0")
    assert cached is not None and "advancedMachineFeatures" not in cached


def test_prefetch_nodeset_templates_nocache_fallback_and_single_bypass(tmp_path, mocker):
    tpl_base = "projects/hpc-proj/global/instanceTemplates"
    mt = util.MachineType(name="c2d-standard-2", guest_cpus=2, memory_mb=8192, accelerators=[])
    mocker.patch.object(util.Lookup, "compute", new_callable=PropertyMock, return_value=Mock())
    mocker.patch.object(util.Lookup, "machine_types", return_value={})

    cfg2 = TstCfg(
        project="hpc-proj",
        nodeset={
            "ns0": TstNodeset("ns0", instance_template=f"{tpl_base}/tpl-0"),
            "ns1": TstNodeset("ns1", instance_template=f"{tpl_base}/tpl-1"),
        },
    )

    # 1. NoCache still serves prefetched templates from memory without serial fallback GETs.
    mocker.patch("file_cache.cache", return_value=file_cache.NoCache())
    batch_mock = mocker.patch(
        "util.batch_execute",
        return_value=(
            {
                "tpl-0": {"properties": {"machineType": "c2d-standard-2"}},
                "tpl-1": {"properties": {"machineType": "c2d-standard-2"}},
            },
            {},
        ),
    )
    single_mock = mocker.patch("util.ensure_execute")
    lkp_nc = util.Lookup(cfg2)
    lkp_nc.machine_type = Mock(return_value=mt)  # type: ignore[method-assign]
    assert lkp_nc.template_info(f"{tpl_base}/tpl-0").name == "tpl-0"
    assert lkp_nc.template_info(f"{tpl_base}/tpl-1").name == "tpl-1"
    batch_mock.assert_called_once()
    single_mock.assert_not_called()

    # 2. Partial batch failure falls back to single ensure_execute for the missing template.
    cache_part = file_cache.FileCache(tmp_path / "partial")
    (tmp_path / "partial").mkdir(mode=0o700)
    mocker.patch("file_cache.cache", return_value=cache_part)
    batch_mock = mocker.patch(
        "util.batch_execute",
        return_value=({"tpl-0": {"properties": {"machineType": "c2d-standard-2"}}}, {"tpl-1": (Mock(), RuntimeError("404"))}),
    )
    single_mock = mocker.patch(
        "util.ensure_execute",
        return_value={"properties": {"machineType": "c2d-standard-2"}},
    )
    lkp_part = util.Lookup(cfg2)
    lkp_part.machine_type = Mock(return_value=mt)  # type: ignore[method-assign]
    assert lkp_part.template_info(f"{tpl_base}/tpl-0").name == "tpl-0"
    assert lkp_part.template_info(f"{tpl_base}/tpl-1").name == "tpl-1"
    batch_mock.assert_called_once()
    single_mock.assert_called_once()

    # 3. Outer batch_execute exception logs warning and falls back to ensure_execute, which also
    #    strips metadata. The batch is not tried again for the next template.
    cache_err = file_cache.FileCache(tmp_path / "outer_err")
    (tmp_path / "outer_err").mkdir(mode=0o700)
    mocker.patch("file_cache.cache", return_value=cache_err)
    batch_mock = mocker.patch("util.batch_execute", side_effect=RuntimeError("batch endpoint 502"))
    single_mock = mocker.patch(
        "util.ensure_execute",
        return_value={"properties": {"machineType": "c2d-standard-2", "metadata": {"items": []}}},
    )
    # 3 nodesets, so that 2 templates are still uncached after the first lookup
    cfg3 = TstCfg(
        project="hpc-proj",
        nodeset={**cfg2.nodeset, "ns2": TstNodeset("ns2", instance_template=f"{tpl_base}/tpl-2")},
    )
    lkp_err = util.Lookup(cfg3)
    lkp_err.machine_type = Mock(return_value=mt)  # type: ignore[method-assign]
    for name in ("tpl-0", "tpl-1"):
        tpl = lkp_err.template_info(f"{tpl_base}/{name}")
        assert tpl.name == name and "metadata" not in tpl
    batch_mock.assert_called_once()
    assert single_mock.call_count == 2

    # 4. Single missing template (1 of 2 already cached) skips batch_execute and uses ensure_execute.
    cache_one = file_cache.FileCache(tmp_path / "single_missing")
    (tmp_path / "single_missing").mkdir(mode=0o700)
    cache_one.set("tpl-0", {"name": "tpl-0", "machineType": "c2d-standard-2", "machine_type": mt})
    mocker.patch("file_cache.cache", return_value=cache_one)
    batch_mock = mocker.patch("util.batch_execute")
    single_mock = mocker.patch(
        "util.ensure_execute",
        return_value={"properties": {"machineType": "c2d-standard-2"}},
    )
    lkp_one = util.Lookup(cfg2)
    lkp_one.machine_type = Mock(return_value=mt)  # type: ignore[method-assign]
    assert lkp_one.template_info(f"{tpl_base}/tpl-1").name == "tpl-1"
    batch_mock.assert_not_called()
    single_mock.assert_called_once()


def test_prefetch_nodeset_templates_lock_serializes_concurrent_callers(tmp_path, mocker):
    import threading
    import time
    from concurrent.futures import ThreadPoolExecutor
    cache = file_cache.FileCache(tmp_path)
    mocker.patch("file_cache.cache", return_value=cache)
    mocker.patch.object(util.Lookup, "compute", new_callable=PropertyMock, return_value=Mock())

    tpl_base = "projects/hpc-proj/global/instanceTemplates"
    n_threads = 4
    cfg = TstCfg(
        project="hpc-proj",
        nodeset={
            f"ns{i}": TstNodeset(f"ns{i}", instance_template=f"{tpl_base}/tpl-{i}")
            for i in range(n_threads)
        },
    )
    lkp = util.Lookup(cfg)
    lkp.machine_type = Mock(  # type: ignore[method-assign]
        return_value=util.MachineType(name="c2d-standard-2", guest_cpus=2, memory_mb=8192, accelerators=[])
    )
    lkp.machine_types = Mock(return_value={})  # type: ignore[method-assign]

    batch_calls = 0
    calls_lock = threading.Lock()
    start_barrier = threading.Barrier(n_threads, timeout=5)

    def slow_batch(reqs, **_kwargs):
        nonlocal batch_calls
        with calls_lock:
            batch_calls += 1
        time.sleep(0.05)
        return ({t: {"properties": {"machineType": "c2d-standard-2"}} for t in reqs}, {})

    mocker.patch("util.batch_execute", side_effect=slow_batch)
    single_mock = mocker.patch("util.ensure_execute")

    def worker(idx: int):
        start_barrier.wait()
        return lkp.template_info(f"{tpl_base}/tpl-{idx}").name

    with ThreadPoolExecutor(max_workers=n_threads) as exe:
        names = list(exe.map(worker, range(n_threads)))

    assert names == [f"tpl-{i}" for i in range(n_threads)]
    assert batch_calls == 1
    single_mock.assert_not_called()
