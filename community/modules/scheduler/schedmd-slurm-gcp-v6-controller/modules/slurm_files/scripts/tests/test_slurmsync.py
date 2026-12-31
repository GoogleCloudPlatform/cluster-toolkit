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

import errno
import fcntl
import json
import logging
import os
import shutil
import stat
import subprocess
import sys
import textwrap
import time
from datetime import datetime
from pathlib import Path
from typing import Any, Dict, List, Optional
from unittest import mock

import pytest

from common import SOME_TS, TstCfg, TstNodeset
import slurmsync
import util


def _make_instance(
    name: str,
    status: str = "RUNNING",
    preemptible: bool = False,
    metadata: Optional[Dict[str, str]] = None,
    zone: str = "us-central1-a",
) -> util.Instance:
    return util.Instance(
        name=name,
        zone=zone,
        status=status,
        creation_timestamp=SOME_TS,
        role="compute",
        resource_status=util.InstanceResourceStatus.from_json(None),
        metadata=metadata if metadata is not None else {},
        scheduling=util.NSDict({"preemptible": preemptible}),
    )


def _make_lookup(managed_instances: List[Dict[str, Any]]) -> tuple[util.Lookup, mock.MagicMock]:
    cfg = TstCfg(
        slurm_cluster_name="testcl",
        project="testproj",
        nodeset={
            "ns": TstNodeset(
                nodeset_name="ns",
                region="us-central1",
                provisioning_engine="MIG",
                node_count_static=4,
                node_count_dynamic_max=0,
            ),
        },
    )
    lkp = util.Lookup(cfg)
    mock_compute = mock.MagicMock()
    mock_compute.regionInstanceGroupManagers().listManagedInstances().execute.return_value = {
        "managedInstances": managed_instances,
    }
    return lkp, mock_compute


def test_instance_created_by_mig_helper():
    regional = _make_instance(
        "testcl-ns-0",
        metadata={
            "created-by": "projects/123/regions/us-central1/instanceGroupManagers/testcl-ns-mig-0"
        },
    )
    zonal = _make_instance(
        "testcl-ns-1",
        metadata={
            "created-by": "projects/123/zones/us-central1-a/instanceGroupManagers/testcl-ns-mig-0/"
        },
    )
    standalone = _make_instance("testcl-ns-2", metadata={"slurm_cluster_name": "testcl"})
    other = _make_instance("testcl-ns-3", metadata={"created-by": "manual-script"})

    assert util.instance_created_by_mig(regional) == "testcl-ns-mig-0"
    assert util.instance_created_by_mig(zonal) == "testcl-ns-mig-0"
    assert util.instance_created_by_mig(standalone) is None
    assert util.instance_created_by_mig(other) is None
    assert util.instance_created_by_mig(None) is None


def test_get_mig_instance_errors_filters_healthy_and_deleting():
    lkp, mock_compute = _make_lookup([
        {
            "name": "testcl-ns-0",
            "currentAction": "CREATING",
            "lastAttempt": {
                "errors": {
                    "errors": [
                        {"code": "QUOTA_EXCEEDED", "message": "Quota 'CPUS' exceeded\nin region."}
                    ]
                }
            },
        },
        {
            # Healthy slot carrying a leftover lastAttempt must be ignored
            "name": "testcl-ns-1",
            "currentAction": "NONE",
            "instanceStatus": "RUNNING",
            "lastAttempt": {
                "errors": {
                    "errors": [{"code": "ZONE_RESOURCE_POOL_EXHAUSTED", "message": "stale"}]
                }
            },
        },
        {
            # Deleting slot must be ignored
            "name": "testcl-ns-2",
            "currentAction": "DELETING",
            "lastAttempt": {
                "errors": {"errors": [{"code": "BUSY", "message": "ignore"}]}
            },
        },
        {
            # URL-only entry (no top-level "name")
            "instance": "projects/testproj/zones/us-central1-a/instances/testcl-ns-3",
            "currentAction": "RECREATING",
            "lastAttempt": {
                "errors": {
                    "errors": [{"code": "IP_SPACE_EXHAUSTED", "message": "No free IPs"}]
                }
            },
        },
    ])
    with mock.patch.object(
        util.Lookup, "compute", new_callable=mock.PropertyMock, return_value=mock_compute
    ):
        errs = lkp.get_mig_instance_errors("testproj", "us-central1", "testcl-ns-mig-0")

    assert errs == {
        "testcl-ns-0": ("CREATING", "QUOTA_EXCEEDED", "Quota 'CPUS' exceeded\nin region."),
        "testcl-ns-3": ("RECREATING", "IP_SPACE_EXHAUSTED", "No free IPs"),
    }


def test_format_mig_error_reason_sanitizes_brackets_and_truncates():
    reason = slurmsync._format_mig_error_reason(
        "CREATING",
        "QUOTA_EXCEEDED",
        "Line1\nLine2 [tag]\t" + "x" * 250,
    )
    assert "[" not in reason and "]" not in reason
    assert "\n" not in reason and "\t" not in reason
    assert reason.startswith("MIG Error (QUOTA_EXCEEDED): Line1 Line2 (tag) ")
    assert len(reason) <= slurmsync._MIG_REASON_MAX_LEN
    assert reason.endswith("...")

    repair_reason = slurmsync._format_mig_error_reason("RECREATING", "QUOTA_EXCEEDED", "")
    assert repair_reason == "MIG Auto-Healing failed (QUOTA_EXCEEDED)"


@mock.patch.object(util.Lookup, "instance", return_value=None)
@mock.patch.object(util.Lookup, "compute", new_callable=mock.PropertyMock)
@mock.patch("slurmsync.lookup")
def test_slurmsync_mig_error_surfaces_in_node_reason(mock_lookup, mock_compute_prop, _mock_inst):
    lkp, mock_compute = _make_lookup([
        {
            "name": "testcl-ns-0",
            "currentAction": "CREATING",
            "lastAttempt": {
                "errors": {
                    "errors": [
                        {
                            "code": "QUOTA_EXCEEDED",
                            "message": "Quota 'CPUS' exceeded in region [us-central1].",
                        }
                    ]
                }
            },
        },
        {
            "name": "testcl-ns-1",
            "currentAction": "CREATING",
            "lastAttempt": {
                "errors": {
                    "errors": [
                        {
                            "code": "ZONE_RESOURCE_POOL_EXHAUSTED",
                            "message": "The zone does not have enough resources.",
                        }
                    ]
                }
            },
        },
        {
            "name": "testcl-ns-2",
            "currentAction": "REPAIRING",
            "lastAttempt": {
                "errors": {
                    "errors": [
                        {
                            "code": "QUOTA_EXCEEDED",
                            "message": "Quota 'GPUS' exceeded.",
                        }
                    ]
                }
            },
        },
    ])
    mock_compute_prop.return_value = mock_compute
    mock_lookup.return_value = lkp

    # QUOTA_EXCEEDED during POWERING_UP -> mark DOWN immediately with specific GCE error
    powering_up = slurmsync.NodeState(base="IDLE", flags=frozenset(("POWERING_UP",)))
    with mock.patch.object(util.Lookup, "node_state", return_value=powering_up):
        act0 = slurmsync.get_node_action("testcl-ns-0")
        assert isinstance(act0, slurmsync.NodeActionDown)
        assert act0.reason == "MIG Error (QUOTA_EXCEEDED): Quota 'CPUS' exceeded in region (us-central1)."

        # Transient capacity exhaustion during POWERING_UP -> stay queued (no-op)
        act1 = slurmsync.get_node_action("testcl-ns-1")
        assert isinstance(act1, slurmsync.NodeActionUnchanged)

    # Once POWERING_UP clears, even ZONE_RESOURCE_POOL_EXHAUSTED surfaces in reason
    idle = slurmsync.NodeState(base="IDLE", flags=frozenset())
    with mock.patch.object(util.Lookup, "node_state", return_value=idle):
        act1_idle = slurmsync.get_node_action("testcl-ns-1")
        assert isinstance(act1_idle, slurmsync.NodeActionDown)
        assert "ZONE_RESOURCE_POOL_EXHAUSTED" in act1_idle.reason

    # Existing generic "MIG Auto-Healing instance repair in progress" upgrades to real error
    down = slurmsync.NodeState(base="DOWN", flags=frozenset())
    with mock.patch.object(util.Lookup, "node_state", return_value=down):
        with mock.patch("slurmsync.get_node_reason", return_value=slurmsync._MIG_REPAIRING_REASON):
            act2 = slurmsync.get_node_action("testcl-ns-2")
            assert isinstance(act2, slurmsync.NodeActionDown)
            assert act2.reason == "MIG Auto-Healing failed (QUOTA_EXCEEDED): Quota 'GPUS' exceeded."

        # Already holding the exact same error reason -> no redundant scontrol update and NOT powered down
        with mock.patch("slurmsync.get_node_reason", return_value=act2.reason):
            assert isinstance(slurmsync.get_node_action("testcl-ns-2"), slurmsync.NodeActionUnchanged)

        # Same for CREATING error: do NOT fall through to NodeActionPowerDown (which would wipe reason)
        with mock.patch("slurmsync.get_node_reason", return_value=act0.reason):
            assert isinstance(slurmsync.get_node_action("testcl-ns-0"), slurmsync.NodeActionUnchanged)

        # Operator's custom DOWN reason must NOT be overwritten
        with mock.patch("slurmsync.get_node_reason", return_value="bad DIMM replaced tomorrow"):
            assert isinstance(slurmsync.get_node_action("testcl-ns-0"), slurmsync.NodeActionUnchanged)
            assert isinstance(slurmsync.get_node_action("testcl-ns-2"), slurmsync.NodeActionUnchanged)

    # POWERED_DOWN (down~) clears via existing logic, never marked DOWN again for MIG error
    down_pd = slurmsync.NodeState(base="DOWN", flags=frozenset(("POWERED_DOWN",)))
    with mock.patch.object(util.Lookup, "node_state", return_value=down_pd):
        assert isinstance(slurmsync.get_node_action("testcl-ns-0"), slurmsync.NodeActionIdle)


@mock.patch.object(util.Lookup, "compute", new_callable=mock.PropertyMock)
@mock.patch("slurmsync.lookup")
def test_slurmsync_mig_error_auto_resumes_when_running(mock_lookup, mock_compute_prop):
    lkp, mock_compute = _make_lookup([
        {
            "name": "testcl-ns-0",
            "currentAction": "NONE",
            # Deliberately omit instanceStatus to confirm live inst.status == RUNNING still resumes
            "lastAttempt": {
                "errors": {"errors": [{"code": "QUOTA_EXCEEDED", "message": "stale"}]}
            },
        },
    ])
    mock_compute_prop.return_value = mock_compute
    mock_lookup.return_value = lkp

    running = _make_instance("testcl-ns-0", status="RUNNING")
    down = slurmsync.NodeState(base="DOWN", flags=frozenset())
    with mock.patch.object(util.Lookup, "instance", return_value=running):
        with mock.patch.object(util.Lookup, "node_state", return_value=down):
            with mock.patch(
                "slurmsync.get_node_reason",
                return_value="MIG Error (QUOTA_EXCEEDED): Quota 'CPUS' exceeded",
            ):
                assert isinstance(slurmsync.get_node_action("testcl-ns-0"), slurmsync.NodeActionIdle)

            with mock.patch(
                "slurmsync.get_node_reason",
                return_value="MIG Auto-Healing failed (QUOTA_EXCEEDED): Quota 'CPUS' exceeded",
            ):
                assert isinstance(slurmsync.get_node_action("testcl-ns-0"), slurmsync.NodeActionIdle)

            # Manual admin DOWN reason stays DOWN even when VM is RUNNING
            with mock.patch("slurmsync.get_node_reason", return_value="hardware maintenance"):
                assert isinstance(
                    slurmsync.get_node_action("testcl-ns-0"), slurmsync.NodeActionUnchanged
                )


@mock.patch.object(util.Lookup, "compute", new_callable=mock.PropertyMock)
@mock.patch("slurmsync.lookup")
def test_slurmsync_terminated_legacy_standalone_vm_uses_legacy_path(mock_lookup, mock_compute_prop):
    # MIG is empty (post-upgrade cluster with pre-existing standalone BULK_INSERT VMs)
    lkp, mock_compute = _make_lookup([])
    mock_compute_prop.return_value = mock_compute
    mock_lookup.return_value = lkp

    alloc = slurmsync.NodeState(base="ALLOCATED", flags=frozenset())

    # Legacy standalone Spot VM -> NodeActionPrempt (not stuck waiting on MIG auto-healing)
    spot_standalone = _make_instance("testcl-ns-0", status="TERMINATED", preemptible=True)
    with mock.patch.object(util.Lookup, "instance", return_value=spot_standalone):
        with mock.patch.object(util.Lookup, "node_state", return_value=alloc):
            assert isinstance(slurmsync.get_node_action("testcl-ns-0"), slurmsync.NodeActionPrempt)

    # Legacy standalone standard VM -> NodeActionDown("Instance terminated")
    std_standalone = _make_instance("testcl-ns-1", status="TERMINATED", preemptible=False)
    with mock.patch.object(util.Lookup, "instance", return_value=std_standalone):
        with mock.patch.object(util.Lookup, "node_state", return_value=alloc):
            action = slurmsync.get_node_action("testcl-ns-1")
            assert isinstance(action, slurmsync.NodeActionDown)
            assert action.reason == "Instance terminated"

    # VM carrying MIG created-by metadata (even if listManagedInstances lags and returns [])
    # MUST stay on MIG auto-healing wait path.
    mig_owned = _make_instance(
        "testcl-ns-2",
        status="TERMINATED",
        preemptible=True,
        metadata={
            "created-by": "projects/123/regions/us-central1/instanceGroupManagers/testcl-ns-mig-0"
        },
    )
    with mock.patch.object(util.Lookup, "instance", return_value=mig_owned):
        with mock.patch.object(util.Lookup, "node_state", return_value=alloc):
            action = slurmsync.get_node_action("testcl-ns-2")
            assert isinstance(action, slurmsync.NodeActionDown)
            assert action.reason == slurmsync._MIG_REPAIRING_REASON

    # Preemptible VM owned by a DIFFERENT MIG must NOT trigger NodeActionPrempt (start_instances)
    foreign_mig = _make_instance(
        "testcl-ns-3",
        status="TERMINATED",
        preemptible=True,
        metadata={
            "created-by": "projects/123/regions/us-central1/instanceGroupManagers/other-mig"
        },
    )
    with mock.patch.object(util.Lookup, "instance", return_value=foreign_mig):
        with mock.patch.object(util.Lookup, "node_state", return_value=alloc):
            action = slurmsync.get_node_action("testcl-ns-3")
            assert isinstance(action, slurmsync.NodeActionDown)
            assert "other-mig" in action.reason


@mock.patch.object(util.Lookup, "compute", new_callable=mock.PropertyMock)
@mock.patch("slurmsync.lookup")
def test_slurmsync_terminated_mig_list_error_fails_safe(mock_lookup, mock_compute_prop):
    lkp, mock_compute = _make_lookup([])
    mock_compute.regionInstanceGroupManagers().listManagedInstances().execute.side_effect = (
        RuntimeError("transient 503")
    )
    mock_compute_prop.return_value = mock_compute
    mock_lookup.return_value = lkp

    vm = _make_instance("testcl-ns-0", status="TERMINATED", preemptible=True)
    alloc = slurmsync.NodeState(base="ALLOCATED", flags=frozenset())
    with mock.patch.object(util.Lookup, "instance", return_value=vm):
        with mock.patch.object(util.Lookup, "node_state", return_value=alloc):
            action = slurmsync.get_node_action("testcl-ns-0")
            assert isinstance(action, slurmsync.NodeActionDown)
            assert action.reason == slurmsync._MIG_REPAIRING_REASON


def test_mig_listing_ignores_non_dict_entries():
    lkp, mock_compute = _make_lookup([
        None,  # type: ignore[list-item]
        "unexpected-entry",  # type: ignore[list-item]
        {"name": "testcl-ns-0", "currentAction": "REPAIRING"},
    ])
    with mock.patch.object(
        util.Lookup, "compute", new_callable=mock.PropertyMock, return_value=mock_compute
    ):
        assert lkp.get_mig_instance_names("testproj", "us-central1", "testcl-ns-mig-0") == {
            "testcl-ns-0"
        }
        assert lkp.get_mig_repairing_instances("testproj", "us-central1", "testcl-ns-mig-0") == {
            "testcl-ns-0"
        }
        assert lkp.get_mig_instance_errors("testproj", "us-central1", "testcl-ns-mig-0") == {}


def test_can_update_mig_reason_case_insensitive_and_preserves_manual():
    # Lookup failure (None) must fail safe so manual operator DOWN reasons are never overwritten
    assert slurmsync._can_update_mig_reason(None) is False

    for reason in (
        "",
        "   ",
        "unbacked instance",
        "UNBACKED INSTANCE",
        "Instance Terminated",
        "Not responding",
        "Node unexpectedly rebooted",
        "MIG Auto-Healing instance repair in progress",
        "MIG Error (QUOTA_EXCEEDED): old",
    ):
        assert slurmsync._can_update_mig_reason(reason) is True

    for manual in (
        "bad DIMM replaced tomorrow",
        "admin drain for firmware",
        "HC failure",
        "[MAINT] bad DIMM",
        "[TICKET-42] hold",
        "hold: debugging MIG Auto-Healing flake",
    ):
        assert slurmsync._can_update_mig_reason(manual) is False
        assert slurmsync._is_mig_managed_reason(manual) is False


def test_normalize_reason_preserves_leading_brackets():
    assert slurmsync._normalize_reason(None) is None
    assert slurmsync._normalize_reason("") == ""
    assert (
        slurmsync._normalize_reason("[MAINT] bad DIMM [admin@2026-11-23T00:00:00]")
        == "[MAINT] bad DIMM"
    )
    assert slurmsync._normalize_reason("[TICKET-42] hold") == "[TICKET-42] hold"
    assert (
        slurmsync._normalize_reason("Not responding [slurm@2026-11-23T00:00:00]")
        == "Not responding"
    )


@mock.patch("slurmsync.run")
@mock.patch("slurmsync.lookup")
def test_sync_instances_prefetches_node_reasons_and_clears_cache(mock_lookup, mock_run):
    lkp, mock_compute = _make_lookup([
        {
            "name": "testcl-ns-0",
            "currentAction": "CREATING",
            "lastAttempt": {
                "errors": {"errors": [{"code": "QUOTA_EXCEEDED", "message": "No CPUs"}]}
            },
        },
        {
            "name": "testcl-ns-1",
            "currentAction": "CREATING",
            "lastAttempt": {
                "errors": {"errors": [{"code": "QUOTA_EXCEEDED", "message": "No CPUs"}]}
            },
        },
    ])
    mock_lookup.return_value = lkp
    bulk_json = (
        '{"nodes": ['
        '{"name": "testcl-ns-0", "reason": "Not responding [slurm@2026-11-23T00:00:00]"},'
        '{"name": "testcl-ns-1", "reason": "admin maintenance [root@2026-11-23T00:00:00]"}'
        ']}'
    )
    mock_run.return_value = mock.MagicMock(stdout=bulk_json)
    down = slurmsync.NodeState(base="DOWN", flags=frozenset())

    with (
        mock.patch.object(util.Lookup, "compute", new_callable=mock.PropertyMock, return_value=mock_compute),
        mock.patch.object(util.Lookup, "instances", return_value={}),
        mock.patch.object(
            util.Lookup, "slurm_nodes", return_value={"testcl-ns-0": down, "testcl-ns-1": down}
        ),
        mock.patch.object(util.Lookup, "node_state", return_value=down),
    ):
        slurmsync.sync_instances()

    # Cache must always be cleared after sync_instances finishes
    assert slurmsync._node_reasons_cache is None
    cmds = [call.args[0] for call in mock_run.call_args_list]
    # Single bulk scontrol show nodes --json, NO per-node show node queries
    assert any("show nodes --json" in c for c in cmds)
    assert not any("show node " in c for c in cmds)
    # Only testcl-ns-0 updated; manual reason on testcl-ns-1 preserved
    down_cmds = [c for c in cmds if "state=down" in c]
    assert len(down_cmds) == 1
    assert "testcl-ns-0" in down_cmds[0]
    assert "testcl-ns-1" not in down_cmds[0]


@mock.patch("slurmsync.run")
@mock.patch("slurmsync.lookup")
def test_load_all_node_reasons_fallback_on_error(mock_lookup, mock_run):
    lkp, _ = _make_lookup([])
    mock_lookup.return_value = lkp
    mock_run.side_effect = [
        slurmsync.subprocess.CalledProcessError(1, "scontrol"),
        mock.MagicMock(stdout='{"nodes": [{"name": "testcl-ns-0", "reason": "Instance terminated [slurm@now]"}]}'),
    ]

    assert slurmsync._load_all_node_reasons() is None
    assert slurmsync.get_node_reason("testcl-ns-0") == "Instance terminated"


@mock.patch.object(util.Lookup, "compute", new_callable=mock.PropertyMock)
@mock.patch("slurmsync.lookup")
def test_mig_stale_error_ignored_while_vm_provisioning_or_staging(mock_lookup, mock_compute_prop):
    for status in ("PROVISIONING", "STAGING"):
        lkp, mock_compute = _make_lookup([
            {
                "name": "testcl-ns-0",
                "currentAction": "NONE",
                "instanceStatus": status,
                "lastAttempt": {
                    "errors": {"errors": [{"code": "QUOTA_EXCEEDED", "message": "stale"}]}
                },
            },
            {
                # instanceStatus omitted on slot, live instance lookup reports booting status
                "name": "testcl-ns-1",
                "currentAction": "NONE",
                "lastAttempt": {
                    "errors": {"errors": [{"code": "QUOTA_EXCEEDED", "message": "stale"}]}
                },
            },
        ])
        mock_compute_prop.return_value = mock_compute
        mock_lookup.return_value = lkp
        assert "testcl-ns-0" not in lkp.get_mig_instance_errors(
            "testproj", "us-central1", "testcl-ns-mig-0"
        )
        booting = _make_instance("testcl-ns-1", status=status)
        powering_up = slurmsync.NodeState(base="IDLE", flags=frozenset(("POWERING_UP",)))
        with (
            mock.patch.object(util.Lookup, "instance", return_value=booting),
            mock.patch.object(util.Lookup, "node_state", return_value=powering_up),
        ):
            assert isinstance(slurmsync.get_node_action("testcl-ns-1"), slurmsync.NodeActionUnchanged)


@mock.patch("slurmsync.run")
@mock.patch("slurmsync.lookup")
def test_sync_instances_skips_bulk_scontrol_when_healthy(mock_lookup, mock_run):
    """Pure healthy ticks must NOT spawn scontrol show nodes --json."""
    lkp, mock_compute = _make_lookup([])
    mock_lookup.return_value = lkp
    running = _make_instance("testcl-ns-0", status="RUNNING")
    idle = slurmsync.NodeState(base="IDLE", flags=frozenset())

    with (
        mock.patch.object(
            util.Lookup, "compute", new_callable=mock.PropertyMock, return_value=mock_compute
        ),
        mock.patch.object(util.Lookup, "instances", return_value={"testcl-ns-0": running}),
        mock.patch.object(util.Lookup, "slurm_nodes", return_value={"testcl-ns-0": idle}),
        mock.patch.object(util.Lookup, "node_state", return_value=idle),
    ):
        slurmsync.sync_instances()

    mock_run.assert_not_called()
    assert slurmsync._node_reasons_cache is None
    assert slurmsync._prefetch_node_reasons_enabled is False


@mock.patch("slurmsync.run")
@mock.patch("slurmsync.lookup")
def test_sync_instances_preserves_bracketed_manual_and_lookup_failure_reasons(
    mock_lookup, mock_run
):
    lkp, mock_compute = _make_lookup([
        {
            "name": "testcl-ns-0",
            "currentAction": "CREATING",
            "lastAttempt": {
                "errors": {"errors": [{"code": "QUOTA_EXCEEDED", "message": "No CPUs"}]}
            },
        },
        {
            "name": "testcl-ns-1",
            "currentAction": "CREATING",
            "lastAttempt": {
                "errors": {"errors": [{"code": "QUOTA_EXCEEDED", "message": "No CPUs"}]}
            },
        },
    ])
    mock_lookup.return_value = lkp
    down = slurmsync.NodeState(base="DOWN", flags=frozenset())

    # 1. Leading bracket manual reason is preserved; empty reason node IS updated
    bulk_json = (
        '{"nodes": ['
        '{"name": "testcl-ns-0", "reason": "[MAINT] bad DIMM [admin@2026-11-23T00:00:00]"},'
        '{"name": "testcl-ns-1", "reason": ""}'
        ']}'
    )
    mock_run.return_value = mock.MagicMock(stdout=bulk_json)
    with (
        mock.patch.object(
            util.Lookup, "compute", new_callable=mock.PropertyMock, return_value=mock_compute
        ),
        mock.patch.object(util.Lookup, "instances", return_value={}),
        mock.patch.object(
            util.Lookup, "slurm_nodes", return_value={"testcl-ns-0": down, "testcl-ns-1": down}
        ),
        mock.patch.object(util.Lookup, "node_state", return_value=down),
    ):
        slurmsync.sync_instances()

    down_cmds = [c.args[0] for c in mock_run.call_args_list if "state=down" in c.args[0]]
    assert len(down_cmds) == 1
    assert "testcl-ns-1" in down_cmds[0]
    assert "testcl-ns-0" not in down_cmds[0]

    # 2. Failed bulk + per-node scontrol lookup (returns None) fails safe and keeps node untouched
    mock_run.reset_mock()
    mock_run.side_effect = slurmsync.subprocess.CalledProcessError(1, "scontrol")
    with (
        mock.patch.object(
            util.Lookup, "compute", new_callable=mock.PropertyMock, return_value=mock_compute
        ),
        mock.patch.object(util.Lookup, "instances", return_value={}),
        mock.patch.object(
            util.Lookup, "slurm_nodes", return_value={"testcl-ns-0": down, "testcl-ns-1": down}
        ),
        mock.patch.object(util.Lookup, "node_state", return_value=down),
    ):
        slurmsync.sync_instances()

    cmds = [c.args[0] for c in mock_run.call_args_list]
    # Bulk prefetch attempted only ONCE despite 2 failing DOWN nodes
    assert sum("show nodes --json" in c for c in cmds) == 1
    assert not any("state=down" in c for c in cmds)


@mock.patch("slurmsync.repair.store_operation")
@mock.patch("slurmsync.repair.call_rr_api", return_value="op-123")
@mock.patch("slurmsync.repair.is_node_being_repaired", return_value=False)
@mock.patch("slurmsync.run")
@mock.patch("slurmsync.lookup")
def test_sync_instances_drain_repair_uses_lazy_bulk_reason_cache(
    mock_lookup, mock_run, mock_being_repaired, mock_call_rr, mock_store_op
):
    """DRAINed nodes checking repair.REPAIR_REASONS reuse the lazy bulk scontrol cache."""
    cfg = TstCfg(
        slurm_cluster_name="testcl",
        project="testproj",
        nodeset={
            "ns": TstNodeset(
                nodeset_name="ns",
                region="us-central1",
                provisioning_engine="BULK_INSERT",
                node_count_static=4,
                node_count_dynamic_max=0,
            ),
        },
    )
    lkp = util.Lookup(cfg)
    mock_lookup.return_value = lkp
    running0 = _make_instance("testcl-ns-0", status="RUNNING")
    running1 = _make_instance("testcl-ns-1", status="RUNNING")
    drain = slurmsync.NodeState(base="IDLE", flags=frozenset(("DRAIN",)))
    mock_run.return_value = mock.MagicMock(
        stdout=(
            '{"nodes": ['
            '{"name": "testcl-ns-0", "reason": "XID [admin@2026-11-23T00:00:00]"},'
            '{"name": "testcl-ns-1", "reason": "manual drain [admin@2026-11-23T00:00:00]"}'
            "]}"
        )
    )

    with (
        mock.patch.object(
            util.Lookup, "instances", return_value={"testcl-ns-0": running0, "testcl-ns-1": running1}
        ),
        mock.patch.object(
            util.Lookup, "slurm_nodes", return_value={"testcl-ns-0": drain, "testcl-ns-1": drain}
        ),
        mock.patch.object(util.Lookup, "node_state", return_value=drain),
    ):
        slurmsync.sync_instances()

    cmds = [c.args[0] for c in mock_run.call_args_list]
    assert sum("show nodes --json" in c for c in cmds) == 1
    assert not any("show node " in c for c in cmds)
    mock_being_repaired.assert_called_once_with("testcl-ns-0")
    mock_call_rr.assert_called_once_with("testcl-ns-0", "XID")
    mock_store_op.assert_called_once_with("testcl-ns-0", "op-123", "XID")


@mock.patch("slurmsync.run")
@mock.patch("slurmsync.lookup")
def test_sync_instances_mig_list_failure_circuit_breaker_and_no_power_down(mock_lookup, mock_run):
    """A failing listManagedInstances() must trip once per tick and not power_down DOWN nodes."""
    lkp, mock_compute = _make_lookup([])
    mock_compute.regionInstanceGroupManagers().listManagedInstances().execute.side_effect = (
        RuntimeError("503")
    )
    mock_lookup.return_value = lkp
    term0 = _make_instance("testcl-ns-0", status="TERMINATED")
    term1 = _make_instance("testcl-ns-1", status="TERMINATED")
    idle = slurmsync.NodeState(base="IDLE", flags=frozenset())
    down = slurmsync.NodeState(base="DOWN", flags=frozenset())

    states = {
        "testcl-ns-0": idle,
        "testcl-ns-1": idle,
        "testcl-ns-2": down,
        "testcl-ns-3": slurmsync.NodeState(base="IDLE", flags=frozenset(("POWERED_DOWN",))),
    }
    with (
        mock.patch.object(
            util.Lookup, "compute", new_callable=mock.PropertyMock, return_value=mock_compute
        ),
        mock.patch.object(
            util.Lookup, "instances", return_value={"testcl-ns-0": term0, "testcl-ns-1": term1}
        ),
        mock.patch.object(util.Lookup, "slurm_nodes", return_value=states),
        mock.patch.object(util.Lookup, "node_state", side_effect=lambda n: states.get(n)),
    ):
        slurmsync.sync_instances()

    assert mock_compute.regionInstanceGroupManagers().listManagedInstances().execute.call_count == 1
    cmds = [c.args[0] for c in mock_run.call_args_list]
    assert not any("power_down" in c for c in cmds)
    assert not any("power_up" in c for c in cmds)
    assert slurmsync._failed_migs is None


@mock.patch("slurmsync.lookup")
def test_slurmsync_power_down_flags_and_creating_retry_safety(mock_lookup):
    """Active MIG slots must not resume mid-suspend, power_up mid-repair, or wipe DOWN reasons."""
    lkp, mock_compute = _make_lookup([
        {"name": "testcl-ns-0", "currentAction": "RECREATING"},
        {"name": "testcl-ns-1", "currentAction": "CREATING"},
        {"name": "testcl-ns-2", "currentAction": "CREATING_WITHOUT_RETRIES"},
        {"name": "testcl-ns-3", "currentAction": "DELETING"},
    ])
    mock_lookup.return_value = lkp
    with (
        mock.patch.object(
            util.Lookup, "compute", new_callable=mock.PropertyMock, return_value=mock_compute
        ),
        mock.patch.object(util.Lookup, "instances", return_value={}),
    ):
        powering_down = slurmsync.NodeState(base="IDLE", flags=frozenset(("POWERING_DOWN",)))
        with mock.patch.object(util.Lookup, "node_state", return_value=powering_down):
            assert isinstance(slurmsync.get_node_action("testcl-ns-0"), slurmsync.NodeActionUnchanged)
            assert isinstance(slurmsync.get_node_action("testcl-ns-1"), slurmsync.NodeActionUnchanged)
            assert isinstance(slurmsync.get_node_action("testcl-ns-3"), slurmsync.NodeActionIdle)

        idle_pd = slurmsync.NodeState(base="IDLE", flags=frozenset(("POWERED_DOWN",)))
        with mock.patch.object(util.Lookup, "node_state", return_value=idle_pd):
            assert isinstance(slurmsync.get_node_action("testcl-ns-0"), slurmsync.NodeActionUnchanged)
            assert isinstance(slurmsync.get_node_action("testcl-ns-1"), slurmsync.NodeActionUnchanged)
            assert isinstance(slurmsync.get_node_action("testcl-ns-3"), slurmsync.NodeActionPowerUp)

        down_plain = slurmsync.NodeState(base="DOWN", flags=frozenset())
        with mock.patch.object(util.Lookup, "node_state", return_value=down_plain):
            assert isinstance(slurmsync.get_node_action("testcl-ns-1"), slurmsync.NodeActionUnchanged)
            assert isinstance(slurmsync.get_node_action("testcl-ns-2"), slurmsync.NodeActionUnchanged)
            assert isinstance(slurmsync.get_node_action("testcl-ns-3"), slurmsync.NodeActionPowerDown)

        # DOWN+POWERED_DOWN (down~) still resets cleanly to idle~
        down_pd = slurmsync.NodeState(base="DOWN", flags=frozenset(("POWERED_DOWN",)))
        with mock.patch.object(util.Lookup, "node_state", return_value=down_pd):
            assert isinstance(slurmsync.get_node_action("testcl-ns-0"), slurmsync.NodeActionIdle)
            assert isinstance(slurmsync.get_node_action("testcl-ns-1"), slurmsync.NodeActionIdle)


@mock.patch("slurmsync.lookup")
def test_slurmsync_verifying_refreshing_and_live_standalone_creating_collision(mock_lookup):
    """Exempt VERIFYING/REFRESHING healthy slots and avoid DOWNing live standalone collisions."""
    for action in ("VERIFYING", "REFRESHING"):
        lkp, mock_compute = _make_lookup([
            {
                "name": "testcl-ns-0",
                "currentAction": action,
                "instanceStatus": "RUNNING",
                "lastAttempt": {
                    "errors": {"errors": [{"code": "QUOTA_EXCEEDED", "message": "old"}]}
                },
            },
            {
                "name": "testcl-ns-1",
                "currentAction": action,
                # Omit instanceStatus so slurmsync's own is_healthy_or_booting guard runs
                "lastAttempt": {
                    "errors": {"errors": [{"code": "QUOTA_EXCEEDED", "message": "old"}]}
                },
            },
        ])
        mock_lookup.return_value = lkp
        running0 = _make_instance("testcl-ns-0", status="RUNNING")
        running1 = _make_instance("testcl-ns-1", status="RUNNING")
        idle = slurmsync.NodeState(base="IDLE", flags=frozenset())
        with (
            mock.patch.object(
                util.Lookup, "compute", new_callable=mock.PropertyMock, return_value=mock_compute
            ),
            mock.patch.object(
                util.Lookup, "instances", return_value={"testcl-ns-0": running0, "testcl-ns-1": running1}
            ),
            mock.patch.object(util.Lookup, "node_state", return_value=idle),
        ):
            assert lkp.get_mig_instance_errors("testproj", "us-central1", "testcl-ns-mig-0").get(
                "testcl-ns-0"
            ) is None
            assert isinstance(slurmsync.get_node_action("testcl-ns-0"), slurmsync.NodeActionUnchanged)
            assert isinstance(slurmsync.get_node_action("testcl-ns-1"), slurmsync.NodeActionUnchanged)

    # Live standalone VM (no created-by metadata) colliding with orphan CREATING slot error
    lkp_col, mock_compute_col = _make_lookup([
        {
            "name": "testcl-ns-0",
            "currentAction": "CREATING",
            "lastAttempt": {
                "errors": {"errors": [{"code": "RESOURCE_ALREADY_EXISTS", "message": "exists"}]}
            },
        }
    ])
    mock_lookup.return_value = lkp_col
    for status in ("RUNNING", "REPAIRING"):
        live_standalone = _make_instance("testcl-ns-0", status=status, metadata={})
        alloc = slurmsync.NodeState(base="ALLOCATED", flags=frozenset())
        with (
            mock.patch.object(
                util.Lookup, "compute", new_callable=mock.PropertyMock, return_value=mock_compute_col
            ),
            mock.patch.object(util.Lookup, "instances", return_value={"testcl-ns-0": live_standalone}),
            mock.patch.object(util.Lookup, "node_state", return_value=alloc),
        ):
            assert isinstance(
                slurmsync.get_node_action("testcl-ns-0"), slurmsync.NodeActionUnchanged
            )


@mock.patch("slurmsync.lookup")
def test_slurmsync_creating_standalone_collision_allows_orphan_cleanup(mock_lookup):
    """Orphan CREATING* standalone collisions must still reach NodeActionDelete() when
    state is None or POWERED_DOWN, while POWERING_DOWN/POWER_DOWN remain safe no-ops."""
    from datetime import timedelta

    lkp, mock_compute = _make_lookup([
        {
            "name": "testcl-ns-0",
            "currentAction": "CREATING",
            "lastAttempt": {
                "errors": {"errors": [{"code": "RESOURCE_ALREADY_EXISTS", "message": "exists"}]}
            },
        },
        {
            "name": "testcl-ns-1",
            "currentAction": "CREATING_WITHOUT_RETRIES",
            "lastAttempt": {
                "errors": {"errors": [{"code": "RESOURCE_ALREADY_EXISTS", "message": "exists"}]}
            },
        },
    ])
    mock_lookup.return_value = lkp
    old_ts = util.now() - timedelta(minutes=10)
    fresh_ts = util.now() - timedelta(seconds=10)
    old_standalone_0 = _make_instance("testcl-ns-0", status="RUNNING", metadata={})
    old_standalone_0 = util.Instance(
        name=old_standalone_0.name, zone=old_standalone_0.zone, status="RUNNING",
        creation_timestamp=old_ts, role="compute",
        resource_status=old_standalone_0.resource_status, metadata={},
        scheduling=old_standalone_0.scheduling,
    )
    old_standalone_1 = util.Instance(
        name="testcl-ns-1", zone=old_standalone_0.zone, status="RUNNING",
        creation_timestamp=old_ts, role="compute",
        resource_status=old_standalone_0.resource_status, metadata={},
        scheduling=old_standalone_0.scheduling,
    )
    fresh_standalone_0 = util.Instance(
        name="testcl-ns-0", zone=old_standalone_0.zone, status="RUNNING",
        creation_timestamp=fresh_ts, role="compute",
        resource_status=old_standalone_0.resource_status, metadata={},
        scheduling=old_standalone_0.scheduling,
    )

    # Removed from Slurm (state=None) and POWERED_DOWN (idle~/down~) -> orphan cleanup NodeActionDelete
    for node_state in (
        None,
        slurmsync.NodeState(base="IDLE", flags=frozenset(("POWERED_DOWN",))),
        slurmsync.NodeState(base="DOWN", flags=frozenset(("POWERED_DOWN",))),
    ):
        with (
            mock.patch.object(
                util.Lookup, "compute", new_callable=mock.PropertyMock, return_value=mock_compute
            ),
            mock.patch.object(
                util.Lookup,
                "instances",
                return_value={"testcl-ns-0": old_standalone_0, "testcl-ns-1": old_standalone_1},
            ),
            mock.patch.object(util.Lookup, "node_state", return_value=node_state),
        ):
            assert isinstance(slurmsync.get_node_action("testcl-ns-0"), slurmsync.NodeActionDelete)
            assert isinstance(slurmsync.get_node_action("testcl-ns-1"), slurmsync.NodeActionDelete)

    # POWERING_DOWN / POWER_DOWN -> safe no-op (suspend already in progress)
    for node_state in (
        slurmsync.NodeState(base="IDLE", flags=frozenset(("POWERING_DOWN",))),
        slurmsync.NodeState(base="IDLE", flags=frozenset(("POWER_DOWN",))),
    ):
        with (
            mock.patch.object(
                util.Lookup, "compute", new_callable=mock.PropertyMock, return_value=mock_compute
            ),
            mock.patch.object(
                util.Lookup, "instances", return_value={"testcl-ns-0": old_standalone_0}
            ),
            mock.patch.object(util.Lookup, "node_state", return_value=node_state),
        ):
            assert isinstance(slurmsync.get_node_action("testcl-ns-0"), slurmsync.NodeActionUnchanged)

    # Fresh standalone VM (<90s) with state=None still respects orphan age threshold
    with (
        mock.patch.object(
            util.Lookup, "compute", new_callable=mock.PropertyMock, return_value=mock_compute
        ),
        mock.patch.object(
            util.Lookup, "instances", return_value={"testcl-ns-0": fresh_standalone_0}
        ),
        mock.patch.object(util.Lookup, "node_state", return_value=None),
    ):
        assert isinstance(slurmsync.get_node_action("testcl-ns-0"), slurmsync.NodeActionUnchanged)


@mock.patch("slurmsync.get_node_reason")
@mock.patch("slurmsync.lookup")
def test_slurmsync_preserves_mig_unsupported_reservation_down_reason(
    mock_lookup, mock_get_reason
):
    """Static MIG nodes marked DOWN for an unsupported reservation must not be
    power-cycled by slurmsync, but should auto-recover once reconfigured away
    from MIG or without reservation_name."""
    down_state = slurmsync.NodeState(base="DOWN", flags=frozenset())
    down_nr_state = slurmsync.NodeState(base="DOWN", flags=frozenset(("NOT_RESPONDING",)))
    unsupported_reason = (
        f"{util.MIG_UNSUPPORTED_RESERVATION_PREFIX} my-dense-res "
        "(DENSE deployment requires RESERVATION_BOUND); use provisioning_engine = BULK_INSERT or AUTO"
    )

    def _make_res_lookup(engine: str = "MIG", reservation_name: str = "my-dense-res"):
        cfg = TstCfg(
            slurm_cluster_name="testcl",
            project="testproj",
            nodeset={
                "ns": TstNodeset(
                    nodeset_name="ns",
                    region="us-central1",
                    provisioning_engine=engine,
                    node_count_static=4,
                    node_count_dynamic_max=0,
                    reservation_name=reservation_name,
                ),
            },
        )
        lkp = util.Lookup(cfg)
        mc = mock.MagicMock()
        mc.regionInstanceGroupManagers().listManagedInstances().execute.return_value = {
            "managedInstances": [],
        }
        return lkp, mc

    # 1. MIG + reservation_name + unsupported reason -> stays DOWN (no power_down loop)
    lkp_mig, mc_mig = _make_res_lookup(engine="MIG", reservation_name="my-dense-res")
    mock_lookup.return_value = lkp_mig
    mock_get_reason.return_value = unsupported_reason
    for state in (down_state, down_nr_state):
        with (
            mock.patch.object(
                util.Lookup, "compute", new_callable=mock.PropertyMock, return_value=mc_mig
            ),
            mock.patch.object(util.Lookup, "instances", return_value={}),
            mock.patch.object(util.Lookup, "node_state", return_value=state),
        ):
            assert isinstance(
                slurmsync.get_node_action("testcl-ns-0"), slurmsync.NodeActionUnchanged
            )

    # 2. Same MIG + reservation_name, but transient/other DOWN reason -> normal power_down
    mock_get_reason.return_value = "Unbacked instance"
    with (
        mock.patch.object(
            util.Lookup, "compute", new_callable=mock.PropertyMock, return_value=mc_mig
        ),
        mock.patch.object(util.Lookup, "instances", return_value={}),
        mock.patch.object(util.Lookup, "node_state", return_value=down_state),
    ):
        assert isinstance(
            slurmsync.get_node_action("testcl-ns-0"), slurmsync.NodeActionPowerDown
        )

    # 3. Reconfigured to BULK_INSERT -> auto-recovers via NodeActionPowerDown (no get_node_reason call)
    lkp_bi, _ = _make_res_lookup(engine="BULK_INSERT", reservation_name="my-dense-res")
    mock_lookup.return_value = lkp_bi
    mock_get_reason.reset_mock()
    mock_get_reason.return_value = unsupported_reason
    with (
        mock.patch.object(util.Lookup, "instances", return_value={}),
        mock.patch.object(util.Lookup, "node_state", return_value=down_state),
    ):
        assert isinstance(
            slurmsync.get_node_action("testcl-ns-0"), slurmsync.NodeActionPowerDown
        )
    mock_get_reason.assert_not_called()

    # 4. Reconfigured on MIG with reservation_name cleared -> auto-recovers (no get_node_reason call)
    lkp_nores, mc_nores = _make_res_lookup(engine="MIG", reservation_name="")
    mock_lookup.return_value = lkp_nores
    mock_get_reason.reset_mock()
    mock_get_reason.return_value = unsupported_reason
    with (
        mock.patch.object(
            util.Lookup, "compute", new_callable=mock.PropertyMock, return_value=mc_nores
        ),
        mock.patch.object(util.Lookup, "instances", return_value={}),
        mock.patch.object(util.Lookup, "node_state", return_value=down_state),
    ):
        assert isinstance(
            slurmsync.get_node_action("testcl-ns-0"), slurmsync.NodeActionPowerDown
        )
    mock_get_reason.assert_not_called()

    # 5. TPU node -> not blocked by static-MIG guard (no get_node_reason call)
    mock_lookup.return_value = lkp_mig
    mock_get_reason.reset_mock()
    mock_get_reason.return_value = unsupported_reason
    with (
        mock.patch.object(util.Lookup, "is_tpu_node", return_value=True),
        mock.patch.object(util.Lookup, "instances", return_value={}),
        mock.patch.object(util.Lookup, "node_state", return_value=down_state),
    ):
        assert isinstance(
            slurmsync.get_node_action("testcl-ns-0"), slurmsync.NodeActionPowerDown
        )
    mock_get_reason.assert_not_called()


def test_slurmsync_allocated_power_down_unbacked_instance(mocker):
    cfg = TstCfg(
        slurm_cluster_name="testcl",
        project="testproj",
        nodeset={
            "ns": TstNodeset(
                nodeset_name="ns", node_count_static=0, node_count_dynamic_max=10
            )
        },
    )
    lkp = util.Lookup(cfg)
    mocker.patch("slurmsync.lookup", return_value=lkp)
    mocker.patch.object(util.Lookup, "instance", return_value=None)

    # NOT_RESPONDING appears once slurmd on the vanished VM stops answering
    for active_base in ("ALLOCATED", "MIXED"):
        for extra in ((), ("NOT_RESPONDING",)):
            mocker.patch.object(
                util.Lookup,
                "node_state",
                return_value=util.NodeState(
                    base=active_base,
                    flags=frozenset({"CLOUD", "POWER_DOWN", *extra}),
                ),
            )
            act = slurmsync.get_node_action("testcl-ns-0")
            assert isinstance(act, slurmsync.NodeActionDown)
            assert act.reason == "Unbacked instance"

    # IDLE+CLOUD+POWER_DOWN during normal suspend and booting/powered-down ALLOCATED
    # nodes carrying POWER_DOWN must NOT be marked DOWN
    for state in (
        util.NodeState(base="IDLE", flags=frozenset({"CLOUD", "POWER_DOWN"})),
        util.NodeState(
            base="ALLOCATED", flags=frozenset({"CLOUD", "POWERED_DOWN", "POWER_DOWN"})
        ),
        util.NodeState(
            base="ALLOCATED", flags=frozenset({"CLOUD", "POWERING_UP", "POWER_DOWN"})
        ),
    ):
        mocker.patch.object(util.Lookup, "node_state", return_value=state)
        assert isinstance(
            slurmsync.get_node_action("testcl-ns-0"), slurmsync.NodeActionUnchanged
        )


def test_slurmsync_main_lockfile_behavior(tmp_path):
    real_dir = tmp_path / "real"
    real_dir.mkdir()
    script_copy = real_dir / "slurmsync.py"
    shutil.copy2(Path(slurmsync.__file__).resolve(), script_copy)
    link_dir = tmp_path / "link_dir"
    link_dir.mkdir()
    script_link = link_dir / "slurmsync.py"
    script_link.symlink_to(script_copy)
    scripts_dir = str(Path(slurmsync.__file__).resolve().parent)
    pid_file = real_dir / "slurmsync.pid"

    runner = textwrap.dedent(
        """\
        import runpy, sys
        sys.path.insert(0, sys.argv[1])
        import util
        util.init_log_and_parse = lambda parser: None
        def stop_lookup(*args, **kwargs):
            print("ENTERED_MAIN")
            sys.exit(42)
        util.lookup = stop_lookup
        runpy.run_path(sys.argv[2], run_name="__main__")
        """
    )

    def run_sync(entry: Path = script_copy) -> subprocess.CompletedProcess[str]:
        return subprocess.run(
            [sys.executable, "-c", runner, scripts_dir, str(entry)],
            capture_output=True,
            text=True,
            timeout=10,
            check=False,
        )

    # Symlinked invocation resolves to real_dir/slurmsync.pid with mode 0o600.
    res = run_sync(script_link)
    assert res.returncode == 42, res.stderr
    assert "ENTERED_MAIN" in res.stdout
    assert pid_file.exists()
    assert not (link_dir / "slurmsync.pid").exists()
    assert stat.S_IMODE(pid_file.stat().st_mode) == 0o600

    # Already-locked pid file exits 0 without truncating or invoking main().
    pid_file.write_text("existing-content", encoding="utf-8")
    with pid_file.open("a") as fp:
        fcntl.lockf(fp, fcntl.LOCK_EX | fcntl.LOCK_NB)
        locked = run_sync()
    assert locked.returncode == 0, locked.stderr
    assert "ENTERED_MAIN" not in locked.stdout
    assert pid_file.read_text(encoding="utf-8") == "existing-content"

    # Existing and dangling symlinks fail with ELOOP and leave targets untouched.
    for create_target in (True, False):
        pid_file.unlink(missing_ok=True)
        target = tmp_path / f"target_{create_target}"
        if create_target:
            target.write_text("keep", encoding="utf-8")
        pid_file.symlink_to(target)
        sym = run_sync()
        assert sym.returncode != 0
        assert "ENTERED_MAIN" not in sym.stdout
        assert (
            f"[Errno {errno.ELOOP}]" in sym.stderr
            or "Too many levels of symbolic links" in sym.stderr
        )
        if create_target:
            assert target.read_text(encoding="utf-8") == "keep"
        else:
            assert not target.exists()

    # FIFO fails immediately without blocking (with or without a reader).
    pid_file.unlink()
    os.mkfifo(pid_file)
    fifo_no_reader = run_sync()
    assert fifo_no_reader.returncode != 0
    assert "ENTERED_MAIN" not in fifo_no_reader.stdout
    assert (
        f"[Errno {errno.ENXIO}]" in fifo_no_reader.stderr
        or "No such device or address" in fifo_no_reader.stderr
    )
    rfd = os.open(pid_file, os.O_RDONLY | os.O_NONBLOCK)
    try:
        fifo_with_reader = run_sync()
    finally:
        os.close(rfd)
    assert fifo_with_reader.returncode != 0
    assert "not a regular file" in fifo_with_reader.stderr


@pytest.mark.parametrize(
    "euid,file_uid,parent_uid,parent_gid,nlink,expect_fchown,fchown_err",
    [
        (0, 0, 981, 982, 1, True, None),
        (0, 0, 0, 0, 1, False, None),
        (0, 981, 981, 982, 1, False, None),
        (981, 0, 981, 982, 1, False, None),
        (0, 0, 981, 982, 2, False, None),
        (0, 0, 981, 982, 1, True, OSError("not permitted")),
    ],
)
def test_open_pid_file_root_fchown(
    tmp_path,
    mocker,
    caplog,
    euid,
    file_uid,
    parent_uid,
    parent_gid,
    nlink,
    expect_fchown,
    fchown_err,
):
    def fake_stat_result(
        base: os.stat_result, uid: int, gid: int, st_nlink: int | None = None
    ) -> os.stat_result:
        return os.stat_result(
            (
                base.st_mode,
                base.st_ino,
                base.st_dev,
                base.st_nlink if st_nlink is None else st_nlink,
                uid,
                gid,
                base.st_size,
                base.st_atime,
                base.st_mtime,
                base.st_ctime,
            )
        )

    real_fstat = os.fstat
    real_stat = os.stat
    mocker.patch("os.geteuid", return_value=euid)
    mocker.patch(
        "os.fstat",
        side_effect=lambda fd: fake_stat_result(
            real_fstat(fd), file_uid, file_uid, nlink
        ),
    )
    mocker.patch(
        "os.stat",
        side_effect=lambda *a, **kw: fake_stat_result(
            real_stat(*a, **kw), parent_uid, parent_gid
        ),
    )
    fchown_mock = mocker.patch("os.fchown", side_effect=fchown_err)

    pid_file = tmp_path / "slurmsync.pid"
    with caplog.at_level(logging.WARNING), slurmsync._open_pid_file(pid_file):
        pass

    if expect_fchown:
        fchown_mock.assert_called_once()
        assert fchown_mock.call_args.args[1:] == (parent_uid, parent_gid)
    else:
        fchown_mock.assert_not_called()
    if fchown_err is not None:
        assert "Failed to adjust ownership" in caplog.text


@pytest.fixture
def local_tz_controller(monkeypatch):
    """Run on a controller whose local time has DST (US Pacific)."""
    with monkeypatch.context() as m:
        m.setenv("TZ", "PST8PDT,M3.2.0,M11.1.0")
        time.tzset()
        yield
    time.tzset()


def _maintenance_lookup(window_start: str) -> mock.MagicMock:
    lkp = mock.MagicMock()
    lkp.scontrol = "scontrol"
    inst = mock.MagicMock()
    inst.resource_status.upcoming_maintenance.window_start_time = (
        util.parse_gcp_timestamp(window_start)
    )
    lkp.instances.return_value = {"testcl-ns-0": inst}
    nodeset = TstNodeset()
    nodeset.enable_maintenance_reservation = True  # type: ignore[attr-defined]
    lkp.node_nodeset.return_value = nodeset
    return lkp


def _sync_maintenance(lkp, reservations) -> List[Any]:
    with mock.patch.object(util, "run") as mock_run:
        mock_run.return_value.stdout = json.dumps({"reservations": reservations})
        slurmsync.sync_maintenance_reservation(lkp)
    return mock_run.call_args_list


def test_sync_maintenance_reservation_uses_utc(local_tz_controller):
    # 09:30 UTC is 01:30 local, which happens twice when DST ends
    lkp = _maintenance_lookup("2026-11-01T01:30:00-08:00")

    calls = _sync_maintenance(lkp, [])

    create = next(c for c in calls if " create reservation " in c.args[0])
    assert "starttime=2026-11-01T09:30:00 " in create.args[0]
    assert create.kwargs["env"]["TZ"] == "UTC"


def test_sync_maintenance_reservation_keeps_matching_reservation(local_tz_controller):
    lkp = _maintenance_lookup("2026-12-30T02:00:00-08:00")
    reservation = {
        "name": "testcl-ns-0_maintenance",
        "node_list": "testcl-ns-0",
        "node_count": 1,
        "start_time": {
            "number": int(
                datetime.fromisoformat("2026-12-30T10:00:00+00:00").timestamp()
            )
        },
    }

    calls = _sync_maintenance(lkp, [reservation])

    assert [c.args[0] for c in calls] == ["scontrol show reservation --json"]
