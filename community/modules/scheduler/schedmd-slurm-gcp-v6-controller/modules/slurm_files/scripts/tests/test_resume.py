# Copyright 2026 "Google LLC"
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

from typing import Any, Optional, cast

import json
import os
import pytest
import unittest.mock
import unittest
import tempfile
import uuid

import httplib2
from googleapiclient.errors import HttpError  # type: ignore

from common import SOME_TS, TstCfg, TstNodeset, TstPartition # needed to import util
import util
import error_handler
import resume
from resume import ResumeData, ResumeJobData, BulkChunk, PlacementAndNodes

def test_get_resume_file_data_no_env():
  with unittest.mock.patch.dict(os.environ, {"SLURM_RESUME_FILE": ""}):
    assert resume.get_resume_file_data() is None


def test_get_resume_file_data():
  with tempfile.NamedTemporaryFile() as f:
    f.write(b"""{
  "jobs": [
    {
      "extra": null,
      "job_id": 1,
      "features": null,
      "nodes_alloc": "green-[0-2]",
      "nodes_resume": "green-[0-1]",
      "oversubscribe": "OK",
      "partition": "red",
      "reservation": null
    }
  ],
  "all_nodes_resume": "green-[0-1]"
}""")
    f.flush()
    with (
      unittest.mock.patch.dict(os.environ, {"SLURM_RESUME_FILE": f.name}),
      unittest.mock.patch("util.to_hostnames") as mock_to_hostnames,
    ):
      mock_to_hostnames.return_value = ["green-0", "green-1", "green-2"]
      assert resume.get_resume_file_data() == ResumeData(jobs=[
        ResumeJobData(
          job_id = 1,
          partition="red",
          nodes_alloc=["green-0", "green-1", "green-2"],
        )
      ])
      mock_to_hostnames.assert_called_once_with("green-[0-2]")


@unittest.mock.patch("resume.create_placements")
def test_group_nodes_bulk(mock_create_placements):
  cfg = TstCfg(
      slurm_cluster_name="c",
      nodeset={
        "n": TstNodeset(nodeset_name="n"),
      },
      partitions={
        "p1": TstPartition(
          partition_name="p1",
          enable_job_exclusive=True,
        ),
      }
  )
  lkp = util.Lookup(cfg)

  def mock_create_placements_se(nodes, excl_job_id, lkp):
    args = (set(nodes), excl_job_id)
    if ({'c-n-1', 'c-n-2'}, None) == args:
      return [
        PlacementAndNodes("g0", ["c-n-1", "c-n-2"]),
      ]
    if ({"c-n-0", "c-n-8"}, 1) == args:
      return [
        PlacementAndNodes("g10", ["c-n-0"]),
        PlacementAndNodes("g11", ["c-n-8"]), 
      ]
    raise AssertionError(f"unexpected invocation: '{args}'")
  mock_create_placements.side_effect = mock_create_placements_se

  got = resume.group_nodes_bulk(
    ["c-n-0", "c-n-1", "c-n-2"],
    ResumeData(jobs=[
      ResumeJobData(job_id=1, partition="p1", nodes_alloc=["c-n-0", "c-n-8"]),
    ]), lkp)
  mock_create_placements.assert_called()
  assert got == {
    "c-n:jobNone:g0:0": BulkChunk(
      nodes=["c-n-1", "c-n-2"], prefix="c-n", chunk_idx=0, excl_job_id=None, placement_group="g0"),
    "c-n:job1:g10:0": BulkChunk(
      nodes=["c-n-0"], prefix="c-n", chunk_idx=0, excl_job_id=1, placement_group="g10", is_job_request=True),
  }


@pytest.mark.parametrize(
    "nodes,excl_job_id,expected",
    [
        ( # disabled placements - no placemens
          ["c-x-0", "c-x-2"], 4, [PlacementAndNodes(None, ["c-x-0", "c-x-2"])]
        ),
        ( # excl_job
          ["c-n-0", "c-n-uno", "c-n-2", "c-n-2011"], 4, [
            PlacementAndNodes("c-slurmgcp-managed-n-4-0", ["c-n-0", "c-n-uno", "c-n-2", "c-n-2011"])
          ]
        ),
        ( # no excl_job
          ["c-n-0", "c-n-uno", "c-n-2", "c-n-2011"], None, [
            PlacementAndNodes("c-slurmgcp-managed-n-0-0", ["c-n-0", "c-n-2"]),
            PlacementAndNodes('c-slurmgcp-managed-n-0-1', ['c-n-2011']),
            PlacementAndNodes(None, ["c-n-uno"]),
          ]
        ),
    ],
)
def test_allocate_nodes_to_placements(nodes: list[str], excl_job_id: Optional[int], expected: list[PlacementAndNodes]):
  cfg = TstCfg(
      slurm_cluster_name="c",
      nodeset={
        "n": TstNodeset(nodeset_name="n", enable_placement=True),
        "x": TstNodeset(nodeset_name="x", enable_placement=False)
      })
  lkp = util.Lookup(cfg)

  with unittest.mock.patch("resume.valid_placement_node") as mock_valid_placement_node:
    mock_valid_placement_node.return_value = True
    lkp.template_info = unittest.mock.Mock(return_value=unittest.mock.Mock(machine_type=unittest.mock.Mock(family="n1")))

    assert resume._allocate_nodes_to_placements(nodes, excl_job_id, lkp) == expected


def test_dws_flex_placement_not_short_circuited():
  cfg = TstCfg(
      slurm_cluster_name="c",
      nodeset={
          "flex": TstNodeset(
              nodeset_name="flex",
              region="us-central1",
              enable_placement=True,
              placement_max_distance=2,
              dws_flex=util.NSDict(enabled=True, use_bulk_insert=False),
              zone_policy_allow=["us-central1-a"],
          ),
          "static_mig": TstNodeset(
              nodeset_name="static_mig",
              region="us-central1",
              provisioning_engine="MIG",
              enable_placement=True,
          ),
      },
  )
  lkp = util.Lookup(cfg)
  nodes = ["c-flex-0", "c-flex-1"]
  with unittest.mock.patch("resume.valid_placement_node") as mock_valid, \
       unittest.mock.patch("resume.create_placement_request") as mock_req, \
       unittest.mock.patch("resume.ensure_execute") as mock_exec, \
       unittest.mock.patch("resume.wait_for_operation") as mock_wait:
    mock_valid.return_value = True
    lkp.template_info = unittest.mock.Mock(
        return_value=unittest.mock.Mock(machine_type=unittest.mock.Mock(family="a3"))
    )
    # Flex nodes should generate placement groups (not short-circuited to no_pp)
    alloc = resume._allocate_nodes_to_placements(nodes, excl_job_id=123, lkp=lkp)
    assert len(alloc) == 1
    assert alloc[0].placement is not None
    assert "c-slurmgcp-managed-flex-123-0" in alloc[0].placement
    assert alloc[0].nodes == nodes

    # create_nodeset_placements should proceed to create placement requests for flex
    mock_req.return_value = unittest.mock.MagicMock()
    mock_exec.return_value = {"name": "op-flex-1"}
    mock_wait.return_value = {"name": "op-flex-1"}
    placements = resume.create_nodeset_placements(nodes, excl_job_id=123, lkp=lkp)
    assert len(placements) == 1
    assert mock_req.called
    assert mock_wait.called

  # In contrast, static MIG nodes should bypass runtime placement allocation
  static_nodes = ["c-static_mig-0", "c-static_mig-1"]
  static_alloc = resume._allocate_nodes_to_placements(static_nodes, excl_job_id=123, lkp=lkp)
  assert len(static_alloc) == 1
  assert static_alloc[0].placement is None
  assert static_alloc[0].nodes == static_nodes


def test_topology_without_mig_optin_keeps_runtime_placement():
  """Zero-regression guard: A4X nodesets with accelerator_topology but WITHOUT an
  explicit provisioning_engine = 'MIG' opt-in must keep the pre-existing Bulk Insert
  behavior, i.e. runtime placement policies are still allocated for them."""
  cfg = TstCfg(
      slurm_cluster_name="c",
      nodeset={
          # Existing production A4X blueprints: topology set, engine left at AUTO.
          "a4x_auto": TstNodeset(
              nodeset_name="a4x_auto",
              region="us-central1",
              node_count_static=18,
              accelerator_topology="1x72",
              provisioning_engine="AUTO",
              enable_placement=True,
          ),
          # Explicit Bulk Insert with topology.
          "a4x_bulk": TstNodeset(
              nodeset_name="a4x_bulk",
              region="us-central1",
              node_count_static=18,
              accelerator_topology="1x72",
              provisioning_engine="BULK_INSERT",
              enable_placement=True,
          ),
      },
  )
  lkp = util.Lookup(cfg)

  # Neither nodeset is a MIG nodeset: MIG is strictly opt-in.
  assert lkp.is_nodeset_mig("a4x_auto") is False
  assert lkp.is_nodeset_mig("a4x_bulk") is False

  with unittest.mock.patch("resume.valid_placement_node") as mock_valid:
    mock_valid.return_value = True
    # A4X reports 4 accelerators per VM from machineTypes.get. Terraform does NOT emit
    # slice_size for these nodesets (they never opted in to MIG), so hosts-per-slice must
    # be derived from this live machine type -- 72 / 4 = 18 -- exactly as on the base branch.
    mt = util.NSDict(
        family="a4x",
        name="a4x-highgpu-4g",
        accelerators=[util.NSDict(count=4, type="nvidia-gb200")],
    )
    lkp.template_info = unittest.mock.Mock(return_value=unittest.mock.Mock(machine_type=mt))
    for ns_name in ("a4x_auto", "a4x_bulk"):
      ns = lkp.cfg.nodeset[ns_name]
      # Terraform must not have handed these nodesets a precomputed slice size.
      # TstNodeset is a dataclass, not an NSDict, so use getattr here.
      assert not getattr(ns, "slice_size", None), f"{ns_name}: slice_size leaked to a non-MIG nodeset"
      assert not getattr(ns, "gpu_count", None), f"{ns_name}: gpu_count leaked to a non-MIG nodeset"
      # Chunking falls back to the live machine type, not to a config-supplied value.
      assert resume.calculate_chunk_size(ns, lkp) == 18, f"{ns_name}: chunk size regressed"

      nodes = [f"c-{ns_name}-0", f"c-{ns_name}-1"]
      alloc = resume._allocate_nodes_to_placements(nodes, excl_job_id=77, lkp=lkp)
      # A runtime placement policy must still be produced (NOT short-circuited to no_pp).
      assert len(alloc) == 1, f"{ns_name}: expected one placement group"
      assert alloc[0].placement is not None, (
          f"{ns_name}: runtime placement policy was dropped - this is a Bulk Insert regression"
      )
      assert alloc[0].nodes == nodes


@unittest.mock.patch("resume.ensure_execute")
@unittest.mock.patch.object(util.Lookup, "compute", new_callable=unittest.mock.PropertyMock)
def test_resume_mig_nodes(mock_compute_prop, mock_execute):
  cfg = TstCfg(
      slurm_cluster_name="c",
      provisioning_engine="MIG",
      nodeset={
          "n": TstNodeset(nodeset_name="n"),
      }
  )
  lkp = util.Lookup(cfg)
  mock_compute = unittest.mock.MagicMock()
  mock_compute_prop.return_value = mock_compute
  mock_compute.instances().aggregatedList().execute.return_value = {}
  mock_compute.instances().aggregatedList_next.return_value = None

  # Pass an FQDN to verify instance name normalization
  resume.resume_mig_nodes(["c-n-0.c.testproj.internal", "c-n-1"], excl_job_id=101, lkp=lkp)

  assert mock_compute.regionInstanceGroupManagers().createInstances.called
  call_args = mock_compute.regionInstanceGroupManagers().createInstances.call_args
  assert call_args.kwargs["instanceGroupManager"] == "c-n-mig-0"
  assert call_args.kwargs["body"]["instances"] == [
      {"name": "c-n-0", "preservedState": {"metadata": {"slurm_job_id": "101"}}},
      {"name": "c-n-1", "preservedState": {"metadata": {"slurm_job_id": "101"}}},
  ]
  # a requestId lets GCE ignore the duplicate if ensure_execute sends the request again
  assert str(uuid.UUID(call_args.kwargs["requestId"])) == call_args.kwargs["requestId"]


@unittest.mock.patch("resume.log_api_request")
@unittest.mock.patch("resume.instance_properties", return_value={})
@unittest.mock.patch("resume.lookup")
def test_create_instances_request_sets_request_id(mock_lookup, _props, _log_req):
  lkp = mock_lookup.return_value
  lkp.node_nodeset.return_value = TstNodeset(nodeset_name="n", zone_policy_allow=["us-central1-a"])
  bulk_insert = lkp.compute.instances.return_value.bulkInsert

  resume.create_instances_request(["c-n-0", "c-n-1"], None, None, False)
  resume.create_instances_request(["c-n-2"], None, None, False)

  ids = [c.kwargs["requestId"] for c in bulk_insert.call_args_list]
  assert len(ids) == 2 and ids[0] != ids[1]  # one id per request, not shared
  for rid in ids:
    assert str(uuid.UUID(rid)) == rid


@unittest.mock.patch("resume.ensure_execute")
@unittest.mock.patch.object(util.Lookup, "compute", new_callable=unittest.mock.PropertyMock)
def test_resume_mig_nodes_drift_update(mock_compute_prop, mock_execute):
  cfg = TstCfg(
      slurm_cluster_name="c",
      provisioning_engine="MIG",
      project="p",
      nodeset={
          "n": TstNodeset(nodeset_name="n", region="r", instance_template="projects/p/global/instanceTemplates/t2"),
      }
  )
  lkp = util.Lookup(cfg)
  mock_compute = unittest.mock.MagicMock()
  mock_compute_prop.return_value = mock_compute
  mock_compute.instances().aggregatedList().execute.return_value = {}
  mock_compute.instances().aggregatedList_next.return_value = None
  mock_compute.regionInstanceGroupManagers().get().execute.return_value = {
      "instanceTemplate": "projects/p/global/instanceTemplates/t1"
  }

  resume.resume_mig_nodes(["c-n-0"], excl_job_id=None, lkp=lkp)

  assert mock_compute.regionInstanceGroupManagers().patch.called
  patch_call = mock_compute.regionInstanceGroupManagers().patch.call_args
  assert patch_call.kwargs["instanceGroupManager"] == "c-n-mig-0"
  assert patch_call.kwargs["body"]["versions"][0]["instanceTemplate"] == "projects/p/global/instanceTemplates/t2"


@unittest.mock.patch("resume.ensure_execute")
@unittest.mock.patch.object(util.Lookup, "compute", new_callable=unittest.mock.PropertyMock)
def test_resume_mig_nodes_drift_update_preserves_version_name(mock_compute_prop, mock_execute):
  cfg = TstCfg(
      slurm_cluster_name="c",
      provisioning_engine="MIG",
      project="p",
      nodeset={
          "n": TstNodeset(nodeset_name="n", region="r", instance_template="t2"),
      }
  )
  lkp = util.Lookup(cfg)
  mock_compute = unittest.mock.MagicMock()
  mock_compute_prop.return_value = mock_compute
  mock_compute.instances().aggregatedList().execute.return_value = {}
  mock_compute.instances().aggregatedList_next.return_value = None
  mock_compute.regionInstanceGroupManagers().get().execute.return_value = {
      "versions": [{"name": "primary-v1", "instanceTemplate": "t1"}]
  }

  resume.resume_mig_nodes(["c-n-0"], excl_job_id=None, lkp=lkp)

  assert mock_compute.regionInstanceGroupManagers().patch.called
  patch_call = mock_compute.regionInstanceGroupManagers().patch.call_args
  assert patch_call.kwargs["instanceGroupManager"] == "c-n-mig-0"
  assert patch_call.kwargs["body"]["versions"][0]["instanceTemplate"] == "t2"
  assert patch_call.kwargs["body"]["versions"][0]["name"] == "primary-v1"


@unittest.mock.patch("resume.ensure_execute")
@unittest.mock.patch.object(util.Lookup, "compute", new_callable=unittest.mock.PropertyMock)
def test_resume_mig_nodes_no_drift(mock_compute_prop, mock_execute):
  cfg = TstCfg(
      slurm_cluster_name="c",
      provisioning_engine="MIG",
      project="p",
      nodeset={
          "n": TstNodeset(nodeset_name="n", region="r", instance_template="projects/p/global/instanceTemplates/t1"),
      }
  )
  lkp = util.Lookup(cfg)
  mock_compute = unittest.mock.MagicMock()
  mock_compute_prop.return_value = mock_compute
  mock_compute.instances().aggregatedList().execute.return_value = {}
  mock_compute.instances().aggregatedList_next.return_value = None
  mock_compute.regionInstanceGroupManagers().get().execute.return_value = {
      "instanceTemplate": "projects/p/global/instanceTemplates/t1"
  }

  resume.resume_mig_nodes(["c-n-0"], excl_job_id=None, lkp=lkp)

  assert not mock_compute.regionInstanceGroupManagers().patch.called


@unittest.mock.patch("resume.ensure_execute")
@unittest.mock.patch.object(util.Lookup, "compute", new_callable=unittest.mock.PropertyMock)
def test_resume_mig_nodes_chunking(mock_compute_prop, mock_execute):
  cfg = TstCfg(
      slurm_cluster_name="c",
      provisioning_engine="MIG",
      nodeset={
          "n": TstNodeset(nodeset_name="n", node_count_static=1200, instance_template="projects/p/global/instanceTemplates/t1"),
      }
  )
  lkp = util.Lookup(cfg)
  mock_compute = unittest.mock.MagicMock()
  mock_compute_prop.return_value = mock_compute
  mock_compute.instances().aggregatedList().execute.return_value = {}
  mock_compute.instances().aggregatedList_next.return_value = None

  # Resume 1200 nodes
  large_nodes = [f"c-n-{i}" for i in range(1200)]
  resume.resume_mig_nodes(large_nodes, excl_job_id=None, lkp=lkp)

  # Verify createInstances was called for each instance group
  create_calls = mock_compute.regionInstanceGroupManagers().createInstances.call_args_list
  assert len(create_calls) == 2
  assert create_calls[0].kwargs["instanceGroupManager"] == "c-n-mig-0"
  assert len(create_calls[0].kwargs["body"]["instances"]) == 1000
  assert create_calls[1].kwargs["instanceGroupManager"] == "c-n-mig-1"
  assert len(create_calls[1].kwargs["body"]["instances"]) == 200


@unittest.mock.patch("resume.handle_resume_failure")
@unittest.mock.patch.object(util.Lookup, "compute", new_callable=unittest.mock.PropertyMock)
def test_resume_mig_nodes_exception_handling(mock_compute_prop, mock_handle_failure):
  cfg = TstCfg(
      slurm_cluster_name="c",
      provisioning_engine="MIG",
      nodeset={
          "n": TstNodeset(nodeset_name="n", node_count_static=2, instance_template="projects/p/global/instanceTemplates/t1"),
      }
  )
  lkp = util.Lookup(cfg)
  mock_compute = unittest.mock.MagicMock()
  mock_compute_prop.return_value = mock_compute
  mock_compute.instances().aggregatedList().execute.return_value = {}
  mock_compute.instances().aggregatedList_next.return_value = None
  mock_compute.regionInstanceGroupManagers().createInstances.side_effect = Exception("Quota Exceeded")

  resume.resume_mig_nodes(["c-n-0", "c-n-1"], excl_job_id=None, lkp=lkp)

  mock_handle_failure.assert_called_once()
  assert mock_handle_failure.call_args[0][0] == ["c-n-0", "c-n-1"]
  assert "Quota Exceeded" in mock_handle_failure.call_args[0][1]


@unittest.mock.patch("resume.handle_resume_failure")
@unittest.mock.patch.object(util.Lookup, "compute", new_callable=unittest.mock.PropertyMock)
def test_resume_mig_nodes_rate_limit_is_requeued(mock_compute_prop, mock_handle_failure):
  """A structured rateLimitExceeded error on createInstances requeues, like on the bulkInsert path."""
  cfg = TstCfg(
      slurm_cluster_name="c",
      provisioning_engine="MIG",
      nodeset={
          "n": TstNodeset(nodeset_name="n", node_count_static=2, instance_template="projects/p/global/instanceTemplates/t1"),
      }
  )
  lkp = util.Lookup(cfg)
  mock_compute = unittest.mock.MagicMock()
  mock_compute_prop.return_value = mock_compute
  mock_compute.instances().aggregatedList().execute.return_value = {}
  mock_compute.instances().aggregatedList_next.return_value = None
  mock_compute.regionInstanceGroupManagers().createInstances.side_effect = HttpError(
      httplib2.Response({"status": "403", "content-type": "application/json"}),
      b'{"error": {"code": 403, "message": "Too many requests", '
      b'"errors": [{"reason": "rateLimitExceeded", "message": "Too many requests"}]}}',
  )

  resume.resume_mig_nodes(["c-n-0", "c-n-1"], excl_job_id=None, lkp=lkp)

  mock_handle_failure.assert_called_once()
  assert mock_handle_failure.call_args.args[0] == ["c-n-0", "c-n-1"]
  assert mock_handle_failure.call_args.args[1] == "GCP Error: rateLimitExceeded: Too many requests"
  assert mock_handle_failure.call_args.args[3] == error_handler.Action.REQUEUE
  assert mock_handle_failure.call_args.args[4] == "GCP Rate Limit Exceeded: Too many requests"


@unittest.mock.patch("resume.ensure_execute")
@unittest.mock.patch.object(util.Lookup, "compute", new_callable=unittest.mock.PropertyMock)
def test_resume_mig_nodes_multi_mig_shard_continuity(mock_compute_prop, mock_execute):
  """Verifies that if shard 0 has all instances existing, shard 1 is still processed (continue, not return)."""
  cfg = TstCfg(
      slurm_cluster_name="c",
      provisioning_engine="MIG",
      nodeset={
          "n": TstNodeset(nodeset_name="n", node_count_static=1200, instance_template="projects/p/global/instanceTemplates/t1"),
      }
  )
  lkp = util.Lookup(cfg)
  mock_compute = unittest.mock.MagicMock()
  mock_compute_prop.return_value = mock_compute
  mock_compute.instances().aggregatedList().execute.return_value = {}
  mock_compute.instances().aggregatedList_next.return_value = None

  # Shard 0 has c-n-0 existing; Shard 1 has no instances
  def mock_list_instances(project, region, instanceGroupManager, **kwargs):
    mock_req = unittest.mock.MagicMock()
    if instanceGroupManager == "c-n-mig-0":
      mock_req.execute.return_value = {"managedInstances": [{"name": "c-n-0"}]}
    else:
      mock_req.execute.return_value = {"managedInstances": []}
    return mock_req

  mock_compute.regionInstanceGroupManagers().listManagedInstances.side_effect = mock_list_instances

  # Resume 1 node from shard 0 and 1 node from shard 1
  resume.resume_mig_nodes(["c-n-0", "c-n-1001"], excl_job_id=None, lkp=lkp)

  # Shard 0 (c-n-mig-0) had all instances existing -> skipped
  # Shard 1 (c-n-mig-1) must still have createInstances called!
  create_calls = mock_compute.regionInstanceGroupManagers().createInstances.call_args_list
  assert len(create_calls) == 1
  assert create_calls[0].kwargs["instanceGroupManager"] == "c-n-mig-1"
  assert create_calls[0].kwargs["body"]["instances"] == [{"name": "c-n-1001"}]


@unittest.mock.patch("resume.ensure_execute")
@unittest.mock.patch.object(util.Lookup, "compute", new_callable=unittest.mock.PropertyMock)
def test_resume_mig_nodes_deduplication(mock_compute_prop, mock_execute):
  """Verifies that duplicate entries in requested nodes list are filtered out before createInstances."""
  cfg = TstCfg(
      slurm_cluster_name="c",
      provisioning_engine="MIG",
      nodeset={
          "n": TstNodeset(nodeset_name="n", node_count_static=2, instance_template="projects/p/global/instanceTemplates/t1"),
      }
  )
  lkp = util.Lookup(cfg)
  mock_compute = unittest.mock.MagicMock()
  mock_compute_prop.return_value = mock_compute
  mock_compute.instances().aggregatedList().execute.return_value = {}
  mock_compute.instances().aggregatedList_next.return_value = None
  mock_compute.regionInstanceGroupManagers().listManagedInstances().execute.return_value = {"managedInstances": []}

  resume.resume_mig_nodes(["c-n-0", "c-n-0", "c-n-1", "c-n-1"], excl_job_id=None, lkp=lkp)

  create_calls = mock_compute.regionInstanceGroupManagers().createInstances.call_args_list
  assert len(create_calls) == 1
  assert create_calls[0].kwargs["body"]["instances"] == [{"name": "c-n-0"}, {"name": "c-n-1"}]


@unittest.mock.patch("resume.handle_resume_failure")
@unittest.mock.patch("resume.wait_for_operation")
@unittest.mock.patch("resume.ensure_execute")
@unittest.mock.patch.object(util.Lookup, "compute", new_callable=unittest.mock.PropertyMock)
def test_resume_mig_nodes_async_operation_error(mock_compute_prop, mock_execute, mock_wait_op, mock_handle_failure):
  """Verifies that when createInstances returns an operation that completes with error, resume_mig_nodes raises and calls handle_resume_failure."""
  cfg = TstCfg(
      slurm_cluster_name="c",
      provisioning_engine="MIG",
      nodeset={
          "n": TstNodeset(nodeset_name="n", node_count_static=2, instance_template="projects/p/global/instanceTemplates/t1"),
      }
  )
  lkp = util.Lookup(cfg)
  mock_compute = unittest.mock.MagicMock()
  mock_compute_prop.return_value = mock_compute
  mock_compute.instances().aggregatedList().execute.return_value = {}
  mock_compute.instances().aggregatedList_next.return_value = None

  # ensure_execute returns operation object with selfLink
  mock_execute.return_value = {
      "name": "op-123",
      "selfLink": "https://.../operations/op-123",
      "status": "RUNNING",
  }

  # wait_for_operation returns operation completed with error
  mock_wait_op.return_value = {
      "status": "DONE",
      "error": {
          "errors": [{
              "code": "ZONE_RESOURCE_POOL_EXHAUSTED",
              "message": "Stockout in zone",
          }]
      }
  }

  resume.resume_mig_nodes(["c-n-0", "c-n-1"], excl_job_id=None, lkp=lkp)

  mock_handle_failure.assert_called_once()
  assert mock_handle_failure.call_args[0][0] == ["c-n-0", "c-n-1"]
  assert "ZONE_RESOURCE_POOL_EXHAUSTED" in mock_handle_failure.call_args[0][1]


@unittest.mock.patch("time.sleep")
@unittest.mock.patch("resume.handle_resume_failure")
@unittest.mock.patch.object(util.Lookup, "compute", new_callable=unittest.mock.PropertyMock)
def test_resume_mig_nodes_inflight_deletion_timeout(mock_compute_prop, mock_handle_failure, mock_sleep):
  """Verifies that if an instance remains deleting after polling timeout, handle_resume_failure is called with Action.REQUEUE."""
  cfg = TstCfg(
      slurm_cluster_name="c",
      provisioning_engine="MIG",
      nodeset={
          "n": TstNodeset(nodeset_name="n", node_count_static=1, instance_template="projects/p/global/instanceTemplates/t1"),
      }
  )
  lkp = util.Lookup(cfg)
  mock_compute = unittest.mock.MagicMock()
  mock_compute_prop.return_value = mock_compute
  mock_compute.instances().aggregatedList().execute.return_value = {}
  mock_compute.instances().aggregatedList_next.return_value = None

  # Instance is deleting and never finishes deleting during the timeout
  mock_compute.regionInstanceGroupManagers().listManagedInstances().execute.return_value = {
      "managedInstances": [{
          "instance": "https://www.googleapis.com/compute/v1/projects/p/zones/z/instances/c-n-0",
          "name": "c-n-0",
          "currentAction": "DELETING",
          "instanceStatus": "STOPPING",
      }]
  }

  resume.resume_mig_nodes(["c-n-0"], excl_job_id=None, lkp=lkp)

  mock_handle_failure.assert_called_once()
  call_args = mock_handle_failure.call_args
  assert call_args[0][0] == ["c-n-0"]
  assert call_args[0][3] == error_handler.Action.REQUEUE
  # Verify createInstances was never called for this node
  assert not mock_compute.regionInstanceGroupManagers().createInstances.called


@unittest.mock.patch("time.sleep")
@unittest.mock.patch("resume.handle_resume_failure")
@unittest.mock.patch.object(util.Lookup, "compute", new_callable=unittest.mock.PropertyMock)
def test_resume_mig_nodes_inflight_deletion_timeout_multinode_exclusive(mock_compute_prop, mock_handle_failure, mock_sleep):
  """Verifies that for exclusive multi-node jobs, if any node times out deleting, all nodes in the job are failed and createInstances is aborted."""
  cfg = TstCfg(
      slurm_cluster_name="c",
      provisioning_engine="MIG",
      nodeset={
          "n": TstNodeset(nodeset_name="n", node_count_static=2, instance_template="projects/p/global/instanceTemplates/t1"),
      }
  )
  lkp = util.Lookup(cfg)
  mock_compute = unittest.mock.MagicMock()
  mock_compute_prop.return_value = mock_compute
  mock_compute.instances().aggregatedList().execute.return_value = {}
  mock_compute.instances().aggregatedList_next.return_value = None

  # c-n-0 is deleting, c-n-1 is ready/not in MIG
  mock_compute.regionInstanceGroupManagers().listManagedInstances().execute.return_value = {
      "managedInstances": [{
          "instance": "https://www.googleapis.com/compute/v1/projects/p/zones/z/instances/c-n-0",
          "name": "c-n-0",
          "currentAction": "DELETING",
          "instanceStatus": "STOPPING",
      }]
  }

  resume.resume_mig_nodes(["c-n-0", "c-n-1"], excl_job_id=101, lkp=lkp)

  mock_handle_failure.assert_called_once()
  call_args = mock_handle_failure.call_args
  # Entire allocation failed to preserve atomicity and avoid orphan VMs
  assert call_args[0][0] == ["c-n-0", "c-n-1"]
  assert call_args[0][3] == error_handler.Action.REQUEUE
  # createInstances should NOT be called for c-n-1
  assert not mock_compute.regionInstanceGroupManagers().createInstances.called


@unittest.mock.patch("time.sleep")
@unittest.mock.patch("resume.handle_resume_failure")
@unittest.mock.patch.object(util.Lookup, "compute", new_callable=unittest.mock.PropertyMock)
def test_resume_mig_nodes_inflight_deletion_timeout_multishard_exclusive(mock_compute_prop, mock_handle_failure, mock_sleep):
  """Verifies that for multi-shard exclusive jobs, if shard 0 times out deleting, all shards are aborted and all nodes failed."""
  cfg = TstCfg(
      slurm_cluster_name="c",
      provisioning_engine="MIG",
      nodeset={
          "n": TstNodeset(nodeset_name="n", node_count_static=2000, instance_template="projects/p/global/instanceTemplates/t1"),
      }
  )
  lkp = util.Lookup(cfg)
  mock_compute = unittest.mock.MagicMock()
  mock_compute_prop.return_value = mock_compute
  mock_compute.instances().aggregatedList().execute.return_value = {}
  mock_compute.instances().aggregatedList_next.return_value = None

  # c-n-0 on Shard 0 is DELETING; c-n-1001 is on Shard 1
  def mock_list_instances(project, region, instanceGroupManager, **kwargs):
    mock_req = unittest.mock.MagicMock()
    if instanceGroupManager == "c-n-mig-0":
      mock_req.execute.return_value = {
          "managedInstances": [{
              "instance": "https://www.googleapis.com/compute/v1/projects/p/zones/z/instances/c-n-0",
              "name": "c-n-0",
              "currentAction": "DELETING",
              "instanceStatus": "STOPPING",
          }]
      }
    else:
      mock_req.execute.return_value = {"managedInstances": []}
    return mock_req

  mock_compute.regionInstanceGroupManagers().listManagedInstances.side_effect = mock_list_instances

  resume.resume_mig_nodes(["c-n-0", "c-n-1001"], excl_job_id=101, lkp=lkp)

  mock_handle_failure.assert_called_once()
  call_args = mock_handle_failure.call_args
  # All nodes across all shards must be reported to handle_resume_failure
  assert call_args[0][0] == ["c-n-0", "c-n-1001"]
  assert call_args[0][3] == error_handler.Action.REQUEUE
  # Shard 1 must NOT be called for createInstances
  assert not mock_compute.regionInstanceGroupManagers().createInstances.called


@unittest.mock.patch("resume.handle_resume_failure")
@unittest.mock.patch("resume.ensure_execute")
@unittest.mock.patch.object(util.Lookup, "compute", new_callable=unittest.mock.PropertyMock)
def test_resume_mig_nodes_stockout_multishard_exclusive(mock_compute_prop, mock_execute, mock_handle_failure):
  """Verifies that for multi-shard exclusive jobs, if shard 0 fails createInstances, all shards are aborted and all nodes failed."""
  cfg = TstCfg(
      slurm_cluster_name="c",
      provisioning_engine="MIG",
      nodeset={
          "n": TstNodeset(nodeset_name="n", node_count_static=2000, instance_template="projects/p/global/instanceTemplates/t1"),
      }
  )
  lkp = util.Lookup(cfg)
  mock_compute = unittest.mock.MagicMock()
  mock_compute_prop.return_value = mock_compute
  mock_compute.instances().aggregatedList().execute.return_value = {}
  mock_compute.instances().aggregatedList_next.return_value = None

  # Both shards have empty managed instances
  mock_compute.regionInstanceGroupManagers().listManagedInstances().execute.return_value = {"managedInstances": []}

  # First createInstances call (Shard 0) fails with stockout exception
  from googleapiclient.errors import HttpError  # type: ignore
  import httplib2
  resp = httplib2.Response({"status": 503})
  stockout_err = HttpError(resp, b"ZONE_RESOURCE_POOL_EXHAUSTED")
  mock_execute.side_effect = stockout_err

  resume.resume_mig_nodes(["c-n-0", "c-n-1001"], excl_job_id=101, lkp=lkp)

  mock_handle_failure.assert_called_once()
  call_args = mock_handle_failure.call_args
  # All nodes across all shards must be reported to handle_resume_failure
  assert call_args[0][0] == ["c-n-0", "c-n-1001"]
  # createInstances should only have been attempted once (Shard 0), Shard 1 must be aborted
  create_calls = mock_compute.regionInstanceGroupManagers().createInstances.call_args_list
  assert len(create_calls) == 1
  assert create_calls[0].kwargs["instanceGroupManager"] == "c-n-mig-0"


@unittest.mock.patch("resume.create_placement_request")
@unittest.mock.patch("resume.ensure_execute")
@unittest.mock.patch("resume._allocate_nodes_to_placements")
def test_create_nodeset_placements_failure_logs_error(mock_allocate, mock_execute, mock_request, caplog):
  from googleapiclient.errors import HttpError  # type: ignore
  import httplib2
  import json
  mock_allocate.return_value = [PlacementAndNodes("c-slurmgcp-managed-n-4-0", ["c-n-0", "c-n-1"])]
  resp = httplib2.Response({"status": 403})
  content = json.dumps({"error": {
      "code": 403,
      "message": "Required 'compute.resourcePolicies.create' permission for 'projects/p/regions/r/resourcePolicies/c-slurmgcp-managed-n-4-0'",
      "errors": [{"reason": "forbidden"}],
  }}).encode()
  mock_execute.side_effect = HttpError(resp, content)
  lkp = unittest.mock.MagicMock()

  # A failed placement-policy create must be logged with the API's own message, not crash
  # the resume with a TypeError that hides the missing permission.
  placements = resume.create_nodeset_placements(["c-n-0", "c-n-1"], 4, lkp)

  assert placements == [PlacementAndNodes("c-slurmgcp-managed-n-4-0", ["c-n-0", "c-n-1"])]
  assert "failed to create placement policies" in caplog.text
  assert "compute.resourcePolicies.create" in caplog.text


@unittest.mock.patch("suspend.suspend_mig_nodes")
@unittest.mock.patch("resume.handle_resume_failure")
@unittest.mock.patch("resume.ensure_execute")
@unittest.mock.patch.object(util.Lookup, "compute", new_callable=unittest.mock.PropertyMock)
def test_resume_mig_nodes_stockout_cleanup_previous_shards(mock_compute_prop, mock_execute, mock_handle_failure, mock_suspend_nodes):
  """Verifies that if shard 0 succeeds and shard 1 fails, shard 0 instances are immediately cleaned up and all nodes failed."""
  cfg = TstCfg(
      slurm_cluster_name="c",
      provisioning_engine="MIG",
      nodeset={
          "n": TstNodeset(nodeset_name="n", node_count_static=2000, instance_template="projects/p/global/instanceTemplates/t1"),
      }
  )
  lkp = util.Lookup(cfg)
  mock_compute = unittest.mock.MagicMock()
  mock_compute_prop.return_value = mock_compute
  mock_compute.instances().aggregatedList().execute.return_value = {}
  mock_compute.instances().aggregatedList_next.return_value = None

  mock_compute.regionInstanceGroupManagers().get().execute.return_value = {
      "instanceTemplate": "projects/p/global/instanceTemplates/t1"
  }
  mock_compute.regionInstanceGroupManagers().listManagedInstances().execute.return_value = {"managedInstances": []}

  from googleapiclient.errors import HttpError  # type: ignore
  import httplib2
  resp = httplib2.Response({"status": 503})
  stockout_err = HttpError(resp, b"ZONE_RESOURCE_POOL_EXHAUSTED")

  # First call (shard 0) succeeds, second call (shard 1) raises stockout
  mock_execute.side_effect = [{"name": "op-0"}, stockout_err]

  resume.resume_mig_nodes(["c-n-0", "c-n-1001"], excl_job_id=101, lkp=lkp)

  # Instances across both successful shard and failing shard must be cleaned up via suspend_mig_nodes
  mock_suspend_nodes.assert_called_once_with(["c-n-0", "c-n-1001"], lkp)

  # Both nodes must be failed and requeued
  mock_handle_failure.assert_called_once()
  call_args = mock_handle_failure.call_args
  assert call_args[0][0] == ["c-n-0", "c-n-1001"]


@unittest.mock.patch("resume.wait_for_operation", return_value={"status": "DONE"})
@unittest.mock.patch("resume.handle_resume_failure")
@unittest.mock.patch("resume.ensure_execute")
@unittest.mock.patch.object(util.Lookup, "compute", new_callable=unittest.mock.PropertyMock)
def test_resume_mig_nodes_stockout_rollback_clears_cache_and_deletes_instances(
    mock_compute_prop, mock_execute, mock_handle_failure, mock_wait_op
):
  """Verifies that rollback invalidates get_mig_instances cache and calls deleteInstances for shard 0."""
  cfg = TstCfg(
      slurm_cluster_name="c",
      provisioning_engine="MIG",
      nodeset={
          "n": TstNodeset(
              nodeset_name="n",
              node_count_static=2000,
              instance_template="projects/p/global/instanceTemplates/t1",
          ),
      },
  )
  lkp = util.Lookup(cfg)
  mock_compute = unittest.mock.MagicMock()
  mock_compute_prop.return_value = mock_compute
  mock_compute.instances().aggregatedList().execute.return_value = {}
  mock_compute.instances().aggregatedList_next.return_value = None

  mock_compute.regionInstanceGroupManagers().get().execute.return_value = {
      "instanceTemplate": "projects/p/global/instanceTemplates/t1"
  }

  from googleapiclient.errors import HttpError  # type: ignore
  import httplib2

  resp = httplib2.Response({"status": 503})
  stockout_err = HttpError(resp, b"ZONE_RESOURCE_POOL_EXHAUSTED")

  # Return empty instances during resume pre-flight check, then return created instance during rollback in suspend_mig_nodes
  mock_compute.regionInstanceGroupManagers().listManagedInstances().execute.side_effect = [
      {"managedInstances": []},  # Shard 0 pre-flight in resume_mig_nodes
      {"managedInstances": []},  # Shard 1 pre-flight in resume_mig_nodes
      {"managedInstances": [{"instance": "projects/p/zones/z/instances/c-n-0", "name": "c-n-0"}]},  # Shard 0 in suspend_mig_nodes
      {"managedInstances": []},  # Shard 1 in suspend_mig_nodes
  ]

  # ensure_execute: createInstances for Shard 0 succeeds, Shard 1 raises stockout
  mock_execute.side_effect = [{"name": "op-0", "selfLink": "https://..."}, stockout_err]

  resume.resume_mig_nodes(["c-n-0", "c-n-1001"], excl_job_id=101, lkp=lkp)

  # Verify deleteInstances was invoked on Shard 0 (c-n-mig-0) for c-n-0
  del_calls = mock_compute.regionInstanceGroupManagers().deleteInstances.call_args_list
  assert len(del_calls) >= 1
  del_call_kwargs = del_calls[0].kwargs
  assert del_call_kwargs["instanceGroupManager"] == "c-n-mig-0"
  assert del_call_kwargs["body"]["instances"] == ["projects/p/zones/z/instances/c-n-0"]



def test_calculate_chunk_size_standard_cluster_max_distance():
  """Verifies calculate_chunk_size respects placement_max_distance for non-topology nodesets."""
  cfg = TstCfg(
      slurm_cluster_name="c",
      project="p",
      nodeset={"standard": TstNodeset(nodeset_name="standard", instance_template="t1", placement_max_distance=1)},
  )
  lkp = util.Lookup(cfg)
  lkp.template_info = unittest.mock.Mock(return_value=unittest.mock.Mock(machine_type=unittest.mock.Mock(family="c2")))

  # Even if slice_size is set, it must NOT override max_distance unless accelerator_topology is set
  ns_dict = util.NSDict(
      nodeset_name="standard",
      instance_template="t1",
      placement_max_distance=1,
      slice_size=1000,
      accelerator_topology=None,
  )
  assert resume.calculate_chunk_size(ns_dict, lkp) == 22

  # Test max_distance = 2 on non-a3 machine
  ns_dict_dist2 = util.NSDict(
      nodeset_name="standard",
      instance_template="t1",
      placement_max_distance=2,
      slice_size=1000,
      accelerator_topology=None,
  )
  assert resume.calculate_chunk_size(ns_dict_dist2, lkp) == 150

  # Test max_distance = 2 on a3 machine
  lkp.template_info.return_value = unittest.mock.Mock(machine_type=unittest.mock.Mock(family="a3-highgpu-8g"))
  assert resume.calculate_chunk_size(ns_dict_dist2, lkp) == 256

  # Test max_distance = 3
  ns_dict_dist3 = util.NSDict(
      nodeset_name="standard",
      instance_template="t1",
      placement_max_distance=3,
      slice_size=1000,
      accelerator_topology=None,
  )
  assert resume.calculate_chunk_size(ns_dict_dist3, lkp) == 1500


def test_calculate_chunk_size_accelerator_topology():
  """Verifies calculate_chunk_size uses slice size for accelerator topology nodesets."""
  cfg = TstCfg(
      slurm_cluster_name="c",
      project="p",
      nodeset={
          "a4x": TstNodeset(
              nodeset_name="a4x",
              instance_template="t_a4x",
              accelerator_topology="1x72",
              slice_size=18,
          )
      },
  )
  lkp = util.Lookup(cfg)
  lkp.template_info = unittest.mock.Mock(return_value=unittest.mock.Mock(machine_type=unittest.mock.Mock(family="a4x")))

  ns_dict = util.NSDict(
      nodeset_name="a4x",
      instance_template="t_a4x",
      accelerator_topology="1x72",
      slice_size=18,
  )
  assert resume.calculate_chunk_size(ns_dict, lkp) == 18


def test_calculate_hosts_per_topo_error_handling():
  """Verifies calculate_hosts_per_topo raises ValueError on invalid format or zero GPUs."""
  mt_no_gpu = util.NSDict(accelerators=[])
  with pytest.raises(ValueError, match="no accelerators"):
    resume.calculate_hosts_per_topo("1x72", mt_no_gpu)

  mt_gpu = util.NSDict(accelerators=[util.NSDict(count=4)])
  with pytest.raises(ValueError, match="formatted incorrectly"):
    resume.calculate_hosts_per_topo("1x72x1", mt_gpu)

  with pytest.raises(ValueError, match="not a factor of the accelerator topology"):
    resume.calculate_hosts_per_topo("1x70", mt_gpu)

  # Verifies uppercase "X" and whitespace padding are correctly normalized
  assert resume.calculate_hosts_per_topo(" 1X72 ", mt_gpu) == 18



def test_group_nodes_bulk_mig_multi_slice_atomic():
  """Verifies that multi-slice static MIG nodes remain in a single chunk for atomic execution."""
  cfg = TstCfg(
      slurm_cluster_name="testcl",
      project="testproj",
      nodeset={
          "a4x": TstNodeset(
              nodeset_name="a4x",
              node_count_static=36,
              enable_placement=True,
              accelerator_topology="1x72",
              gpu=util.NSDict(count=4),
              slice_size=18,
              provisioning_engine="MIG",
              subnetwork="projects/testproj/regions/us-central1/subnetworks/default",
          ),
      },
  )
  lkp = util.Lookup(cfg)
  nodes = [f"testcl-a4x-{i}" for i in range(36)]
  job = resume.ResumeJobData(job_id=500, partition="p1", nodes_alloc=nodes)
  chunks = resume.group_nodes_bulk(nodes, resume.ResumeData(jobs=[job]), lkp)
  assert len(chunks) == 1
  chunk = list(chunks.values())[0]
  assert len(chunk.nodes) == 36
  assert chunk.excl_job_id == 500

  # Test large allocation spanning > 1000 nodes (e.g. 1080 nodes across 60 slices)
  nodes_large = [f"testcl-a4x-{i}" for i in range(1080)]
  job_large = resume.ResumeJobData(job_id=501, partition="p1", nodes_alloc=nodes_large)
  chunks_large = resume.group_nodes_bulk(nodes_large, resume.ResumeData(jobs=[job_large]), lkp)
  assert len(chunks_large) == 1
  chunk_large = list(chunks_large.values())[0]
  assert len(chunk_large.nodes) == 1080
  assert chunk_large.excl_job_id == 501


@unittest.mock.patch("util.ensure_execute")
@unittest.mock.patch.object(util.Lookup, "compute", new_callable=unittest.mock.PropertyMock)
def test_resume_mig_nodes_gpu_topology_slices(mock_compute_prop, mock_execute):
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
    mock_compute.instances().aggregatedList().execute.return_value = {}
    mock_compute.instances().aggregatedList_next.return_value = None
    mock_execute.side_effect = lambda req: req.execute()

    # Empty existing instances
    mock_compute.regionInstanceGroupManagers().listManagedInstances().execute.return_value = {
        "managedInstances": []
    }
    mock_compute.regionInstanceGroupManagers().get().execute.return_value = {
        "instanceTemplate": "projects/testproj/global/instanceTemplates/tmpl"
    }

    # Resume nodes spanning slice 0 and slice 1
    resume.resume_mig_nodes(["testcl-a4x-0", "testcl-a4x-18"], excl_job_id=None, lkp=lkp)

    create_calls = mock_compute.regionInstanceGroupManagers().createInstances.call_args_list
    assert len(create_calls) == 2
    called_migs = {call.kwargs["instanceGroupManager"] for call in create_calls}
    assert called_migs == {"testcl-a4x-mig-0", "testcl-a4x-mig-1"}


@unittest.mock.patch("resume.handle_resume_failure")
@unittest.mock.patch("resume.ensure_execute")
@unittest.mock.patch.object(util.Lookup, "compute", new_callable=unittest.mock.PropertyMock)
def test_resume_mig_nodes_gpu_topology_stockout_multislice_exclusive(mock_compute_prop, mock_execute, mock_handle_failure):
    """Verifies that for multi-slice GPU exclusive jobs, if slice 0 experiences stockout, all slices are aborted and all nodes failed."""
    from googleapiclient.errors import HttpError  # type: ignore
    import httplib2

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
    mock_compute.instances().aggregatedList().execute.return_value = {}
    mock_compute.instances().aggregatedList_next.return_value = None

    # Empty existing instances
    mock_compute.regionInstanceGroupManagers().listManagedInstances().execute.return_value = {
        "managedInstances": []
    }
    mock_compute.regionInstanceGroupManagers().get().execute.return_value = {
        "instanceTemplate": "projects/testproj/global/instanceTemplates/tmpl"
    }

    # Slice 0 createInstances raises stockout
    resp = httplib2.Response({"status": 503})
    stockout_err = HttpError(resp, b"ZONE_RESOURCE_POOL_EXHAUSTED")
    mock_execute.side_effect = stockout_err

    resume.resume_mig_nodes(["testcl-a4x-0", "testcl-a4x-18"], excl_job_id=500, lkp=lkp)

    mock_handle_failure.assert_called_once()
    call_args = mock_handle_failure.call_args
    # All nodes across all slices must be reported to handle_resume_failure
    assert call_args[0][0] == ["testcl-a4x-0", "testcl-a4x-18"]
    # createInstances should only have been attempted once (Slice 0), Slice 1 must be aborted
    create_calls = mock_compute.regionInstanceGroupManagers().createInstances.call_args_list
    assert len(create_calls) == 1
    assert create_calls[0].kwargs["instanceGroupManager"] == "testcl-a4x-mig-0"


@unittest.mock.patch("time.sleep")
@unittest.mock.patch("suspend.suspend_mig_nodes")
@unittest.mock.patch("resume.handle_resume_failure")
@unittest.mock.patch.object(util.Lookup, "compute", new_callable=unittest.mock.PropertyMock)
def test_resume_mig_nodes_inflight_deletion_timeout_multislice_cleanup(mock_compute_prop, mock_handle_failure, mock_suspend, mock_sleep):
    """Verifies that if Slice 0 succeeds, but Slice 1 hits deletion timeout, Slice 0 instances are cleaned up."""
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
    mock_compute.instances().aggregatedList().execute.return_value = {}
    mock_compute.instances().aggregatedList_next.return_value = None

    def mock_list_instances(project, region, instanceGroupManager, **kwargs):
        mock_req = unittest.mock.MagicMock()
        if instanceGroupManager == "testcl-a4x-mig-0":
            mock_req.execute.return_value = {"managedInstances": []}
        else:
            mock_req.execute.return_value = {
                "managedInstances": [{
                    "instance": "https://www.googleapis.com/compute/v1/projects/testproj/zones/z/instances/testcl-a4x-18",
                    "name": "testcl-a4x-18",
                    "currentAction": "DELETING",
                    "instanceStatus": "STOPPING",
                }]
            }
        return mock_req

    mock_compute.regionInstanceGroupManagers().listManagedInstances.side_effect = mock_list_instances
    mock_compute.regionInstanceGroupManagers().get().execute.return_value = {
        "instanceTemplate": "projects/testproj/global/instanceTemplates/tmpl"
    }
    mock_op = unittest.mock.MagicMock()
    mock_op.execute.return_value = {"name": "op-create-slice0"}
    mock_compute.regionInstanceGroupManagers().createInstances.return_value = mock_op
    mock_compute.regionOperations().get().execute.return_value = {"status": "DONE"}

    resume.resume_mig_nodes(["testcl-a4x-0", "testcl-a4x-18"], excl_job_id=500, lkp=lkp)

    # 1. Slice 0's instance was created
    assert mock_compute.regionInstanceGroupManagers().createInstances.call_count == 1
    call_mig = mock_compute.regionInstanceGroupManagers().createInstances.call_args.kwargs["instanceGroupManager"]
    assert call_mig == "testcl-a4x-mig-0"

    # 2. Slice 0's created instances must be passed to suspend_mig_nodes for cleanup
    mock_suspend.assert_called_once()
    assert mock_suspend.call_args[0][0] == ["testcl-a4x-0"]

    # 3. All nodes in the allocation are failed
    mock_handle_failure.assert_called_once()
    assert mock_handle_failure.call_args[0][0] == ["testcl-a4x-0", "testcl-a4x-18"]
    assert mock_handle_failure.call_args[0][3] == error_handler.Action.REQUEUE


def test_calculate_hosts_per_topo_integrated_gpu_machine_type():
    """Verify integrated-GPU machine types (where GCE machineTypes.get returns accelerators=[]) extract GPU count from machine_type.name."""
    mt = util.NSDict(name="a4x-highgpu-4g", accelerators=[])
    assert resume.calculate_hosts_per_topo("1x72", mt) == 18

    mt_8g = util.NSDict(name="a3-ultragpu-8g", accelerators=[])
    assert resume.calculate_hosts_per_topo("1x72", mt_8g) == 9


@unittest.mock.patch("resume.handle_resume_failure")
@unittest.mock.patch("suspend.suspend_mig_nodes")
@unittest.mock.patch("resume.wait_for_operation")
@unittest.mock.patch("util.Lookup.compute", new_callable=unittest.mock.PropertyMock)
def test_resume_mig_nodes_non_exclusive_cleanup_on_failure(mock_compute_prop, mock_wait, mock_suspend, mock_handle_failure):
    """Verify failed createInstances on non-exclusive jobs (excl_job_id=None) cleans up failed chunk_nodes via suspend_mig_nodes."""
    cfg = TstCfg(
        slurm_cluster_name="testcl",
        nodeset={
            "a4x": TstNodeset(
                nodeset_name="a4x",
                node_count_static=18,
                accelerator_topology="1x72",
                gpu_count=4,
                slice_size=18,
                provisioning_engine="MIG",
            ),
        },
    )
    lkp = util.Lookup(cfg)
    mock_compute = unittest.mock.MagicMock()
    mock_compute_prop.return_value = mock_compute
    mock_compute.instances().aggregatedList().execute.return_value = {}
    mock_compute.instances().aggregatedList_next.return_value = None
    mock_compute.regionInstanceGroupManagers().listManagedInstances().execute.return_value = {"managedInstances": []}
    mock_compute.regionInstanceGroupManagers().get().execute.return_value = {
        "instanceTemplate": "projects/testproj/global/instanceTemplates/tmpl"
    }
    mock_op = unittest.mock.MagicMock()
    mock_op.execute.return_value = {"name": "op-fail", "selfLink": "https://compute.googleapis.com/op-fail"}
    mock_compute.regionInstanceGroupManagers().createInstances.return_value = mock_op
    # Operation completes with an error, driving resume_mig_nodes into its cleanup branch
    mock_wait.return_value = {
        "name": "op-fail",
        "status": "DONE",
        "error": {"errors": [{"code": "ZONE_RESOURCE_POOL_EXHAUSTED", "message": "Stockout"}]},
    }

    resume.resume_mig_nodes(["testcl-a4x-0", "testcl-a4x-1"], excl_job_id=None, lkp=lkp)

    # Non-exclusive job: only the failed chunk_nodes are cleaned up in GCE (no prior-slice rollback)
    mock_suspend.assert_called_once()
    assert mock_suspend.call_args[0][0] == ["testcl-a4x-0", "testcl-a4x-1"]
    mock_handle_failure.assert_called_once()
    assert mock_handle_failure.call_args[0][0] == ["testcl-a4x-0", "testcl-a4x-1"]


@unittest.mock.patch("resume.handle_resume_failure")
@unittest.mock.patch("suspend.suspend_mig_nodes")
@unittest.mock.patch("resume.wait_for_operation")
@unittest.mock.patch("util.Lookup.compute", new_callable=unittest.mock.PropertyMock)
def test_resume_mig_nodes_no_cleanup_when_operation_unobservable(mock_compute_prop, mock_wait, mock_suspend, mock_handle_failure):
    """GCE accepted createInstances but polling the operation died.

    The instances are very likely provisioning normally, so resume must NOT delete them.
    The nodes are still marked down, leaving reclamation to Slurm's suspend path.
    """
    cfg = TstCfg(
        slurm_cluster_name="testcl",
        nodeset={
            "a4x": TstNodeset(
                nodeset_name="a4x",
                node_count_static=18,
                accelerator_topology="1x72",
                gpu_count=4,
                slice_size=18,
                provisioning_engine="MIG",
            ),
        },
    )
    lkp = util.Lookup(cfg)
    mock_compute = unittest.mock.MagicMock()
    mock_compute_prop.return_value = mock_compute
    mock_compute.instances().aggregatedList().execute.return_value = {}
    mock_compute.instances().aggregatedList_next.return_value = None
    mock_compute.regionInstanceGroupManagers().listManagedInstances().execute.return_value = {"managedInstances": []}
    mock_compute.regionInstanceGroupManagers().get().execute.return_value = {
        "instanceTemplate": "projects/testproj/global/instanceTemplates/tmpl"
    }
    mock_op = unittest.mock.MagicMock()
    # Request accepted: a selfLink is returned, so the operation is in flight.
    mock_op.execute.return_value = {"name": "op-inflight", "selfLink": "https://compute.googleapis.com/op-inflight"}
    mock_compute.regionInstanceGroupManagers().createInstances.return_value = mock_op
    # Polling the operation dies; the outcome is unknown, not known-failed.
    mock_wait.side_effect = TimeoutError("lost visibility polling operation")

    resume.resume_mig_nodes(["testcl-a4x-0", "testcl-a4x-1"], excl_job_id=None, lkp=lkp)

    mock_suspend.assert_not_called()
    mock_handle_failure.assert_called_once()
    assert mock_handle_failure.call_args[0][0] == ["testcl-a4x-0", "testcl-a4x-1"]




def test_calculate_chunk_size_without_slice_size_uses_live_machine_type():
  """Zero-regression guard for the Bulk Insert / DWS Flex path.

  Terraform only emits slice_size for static MIG nodesets. When it is absent,
  calculate_chunk_size must derive hosts-per-slice from the live GCE machine type
  (calculate_hosts_per_topo), exactly as on the base branch -- NOT from the config's
  gpu/gpu_count, and NOT from lkp.nodeset_slice_size(), which prefers config values.

  The machine type here reports 1 GPU while the config carries a deliberately wrong
  gpu=4 / gpu_count=4, so the two derivations give different answers (8 vs 2) and the
  test can tell which one ran.
  """
  cfg = TstCfg(
      slurm_cluster_name="c",
      nodeset={
          "g": TstNodeset(
              nodeset_name="g",
              instance_template="t_g",
              accelerator_topology="1x8",
              provisioning_engine="BULK_INSERT",
              # Deliberately wrong config values; must be ignored on this path.
              gpu=util.NSDict(count=4, type="nvidia-l4"),
              gpu_count=4,
          ),
      },
  )
  lkp = util.Lookup(cfg)
  mt = util.NSDict(family="g2", name="g2-standard-4",
                   accelerators=[util.NSDict(count=1, type="nvidia-l4")])
  lkp.template_info = unittest.mock.Mock(return_value=unittest.mock.Mock(machine_type=mt))

  # 8 GPUs in the topology / 1 GPU per VM = 8 hosts. Deriving from the config's bogus
  # gpu_count=4 would yield 2.
  assert resume.calculate_chunk_size(lkp.cfg.nodeset["g"], lkp) == 8


def test_calculate_chunk_size_prefers_slice_size_on_mig_path():
  """Complement of the above: when Terraform DID supply slice_size (static MIG only),
  it is authoritative and no machineTypes lookup is needed."""
  cfg = TstCfg(
      slurm_cluster_name="c",
      nodeset={
          "a4x": TstNodeset(
              nodeset_name="a4x",
              instance_template="t_a4x",
              accelerator_topology="1x72",
              provisioning_engine="MIG",
              slice_size=18,
              gpu_count=4,
          ),
      },
  )
  lkp = util.Lookup(cfg)
  lkp.template_info = unittest.mock.Mock(
      side_effect=AssertionError("template_info must not be called when slice_size is present")
  )
  assert resume.calculate_chunk_size(lkp.cfg.nodeset["a4x"], lkp) == 18


@unittest.mock.patch("suspend.suspend_mig_nodes")
@unittest.mock.patch("resume.handle_resume_failure")
@unittest.mock.patch("resume.wait_for_operation")
@unittest.mock.patch.object(util.Lookup, "compute", new_callable=unittest.mock.PropertyMock)
def test_unobservable_operation_requeues_so_suspend_reclaims(
    mock_compute_prop, mock_wait, mock_handle_failure, mock_suspend):
  """When wait_for_operation dies we skip inline deletion on purpose, because the VMs are
  probably healthy. That defers reclamation to the suspend path -- which only runs if the
  nodes are returned to power_down. handle_resume_failure only issues power_down on the
  REQUEUE branch, so this path must force REQUEUE or the VMs are orphaned."""
  cfg = TstCfg(
      slurm_cluster_name="c",
      provisioning_engine="MIG",
      nodeset={"n": TstNodeset(nodeset_name="n", node_count_static=2,
                               provisioning_engine="MIG",
                               instance_template="projects/p/global/instanceTemplates/t1")},
  )
  lkp = util.Lookup(cfg)
  mock_compute = unittest.mock.MagicMock()
  mock_compute_prop.return_value = mock_compute
  mock_compute.instances().aggregatedList().execute.return_value = {}
  mock_compute.instances().aggregatedList_next.return_value = None
  mock_compute.regionInstanceGroupManagers().get().execute.return_value = {
      "instanceTemplate": "projects/p/global/instanceTemplates/t1"
  }
  # GCE accepted the request, then polling blew up: the ambiguous window.
  mock_wait.side_effect = RuntimeError("controller lost the operation")

  with unittest.mock.patch("resume.ensure_execute", return_value={"selfLink": "op/1"}):
    resume.resume_mig_nodes(["c-n-0", "c-n-1"], None, lkp, None)

  # No inline deletion of possibly-healthy VMs.
  mock_suspend.assert_not_called()
  # ...but the nodes are requeued, which is what actually triggers power_down -> suspend.
  mock_handle_failure.assert_called_once()
  assert mock_handle_failure.call_args.args[3] == error_handler.Action.REQUEUE

def test_mig_flex_tpu_resume(mocker):
    import mig_flex
    from util import MachineType

    ns_dyn = TstNodeset(
        "tpudyn",
        node_count_static=0,
        node_count_dynamic_max=4,
        accelerator_topology=None,
        enable_placement=False,
        zone_policy_allow=["us-central1-a"],
        instance_template="https://www.googleapis.com/compute/v1/projects/p/global/instanceTemplates/tpl-1",
    )
    ns_static = TstNodeset(
        "tpustatic",
        node_count_static=4,
        node_count_dynamic_max=0,
        accelerator_topology="2x4",
        zone_policy_allow=["us-central1-a"],
        instance_template="https://www.googleapis.com/compute/v1/projects/p/global/instanceTemplates/tpl-2",
    )
    cfg = TstCfg(
        slurm_cluster_name="c",
        nodeset={"tpudyn": ns_dyn, "tpustatic": ns_static},
        partitions={
            "tpudyn": TstPartition(
                partition_name="tpudyn",
                partition_nodeset=["tpudyn"],
                enable_job_exclusive=True,
            )
        },
    )
    lkp = util.Lookup(cfg)
    lkp.template_info = unittest.mock.Mock(
        return_value=unittest.mock.Mock(
            machine_type=MachineType(
                name="ct6e-standard-4t", guest_cpus=0, memory_mb=0, accelerators=[]
            ),
            gpu=None,
        )
    )

    mock_run = mocker.patch("mig_flex.util.run")
    mock_resume_single = mocker.patch("mig_flex._resume_single_tpu_node")

    # 1. Partial static TPU slice (vmcount=2, only 1 node passed) -> aborts and powers down slice
    mig_flex.resume_tpu_chunk(["c-tpustatic-0"], job_id=10, lkp=lkp, topology=None)
    mock_resume_single.assert_not_called()
    mock_run.assert_called_once()
    assert "state=POWER_DOWN_FORCE" in mock_run.call_args[0][0]
    assert "nodename=c-tpustatic-[0-1]" in mock_run.call_args[0][0]

    # 2. Dynamic TPU slice with job topology="2x4" -> calls _resume_single_tpu_node with full slice and topology="2x4"
    mock_run.reset_mock()
    mig_flex.resume_tpu_chunk(
        ["c-tpudyn-0", "c-tpudyn-1"], job_id=11, lkp=lkp, topology="2x4"
    )
    mock_resume_single.assert_called_once_with(
        ["c-tpudyn-0", "c-tpudyn-1"], 11, lkp, topology="2x4"
    )

    # 3. When resume_tpu_chunk raises INVALID_FIELD_VALUE (e.g. 1x2x4 on tpu7x-standard-4t),
    # resume_nodes clears POWERING_UP state via handle_resume_failure and cancels the bad job.
    mocker.patch("resume.lookup", return_value=lkp)
    mocker.patch(
        "resume.create_placements",
        side_effect=lambda nodes, *a, **kw: [PlacementAndNodes(None, nodes)] if nodes else [],
    )
    mock_handle_failure = mocker.patch("resume.handle_resume_failure")
    mock_resume_run = mocker.patch("resume.run")
    mocker.patch(
        "mig_flex.resume_tpu_chunk",
        side_effect=RuntimeError("INVALID_FIELD_VALUE: Accelerator topology: 1x2x4 is not compatible"),
    )
    resume_data = ResumeData(
        jobs=[
            ResumeJobData(
                job_id=19,
                partition="tpudyn",
                nodes_alloc=["c-tpudyn-0", "c-tpudyn-1"],
                accelerator_topology="1x2x4",
            )
        ]
    )
    resume.resume_nodes(["c-tpudyn-0", "c-tpudyn-1"], resume_data)
    mock_handle_failure.assert_called_once()
    assert mock_handle_failure.call_args[0][0] == ["c-tpudyn-0", "c-tpudyn-1"]
    assert mock_handle_failure.call_args[0][3] == error_handler.Action.REQUEUE
    assert any("notify 19" in call.args[0] for call in mock_resume_run.call_args_list)
    assert any("scancel 19" in call.args[0] for call in mock_resume_run.call_args_list)

    # 4. Concurrent multi-slice resume_tpu_chunks isolates failure of one slice while succeeding on others
    mock_handle_failure.reset_mock()
    mocker.patch(
        "mig_flex.resume_tpu_chunk",
        side_effect=[None, RuntimeError("ZONE_RESOURCE_POOL_EXHAUSTED")],
    )
    resume.resume_nodes(
        ["c-tpustatic-0", "c-tpustatic-1", "c-tpustatic-2", "c-tpustatic-3"],
        ResumeData(jobs=[]),
    )
    mock_handle_failure.assert_called_once()
    assert mock_handle_failure.call_args[0][0] == ["c-tpustatic-2", "c-tpustatic-3"]
    assert mock_handle_failure.call_args[0][3] == error_handler.Action.REQUEUE


@unittest.mock.patch("resume.handle_resume_failure")
@unittest.mock.patch("resume.ensure_execute")
@unittest.mock.patch.object(util.Lookup, "compute", new_callable=unittest.mock.PropertyMock)
def test_resume_mig_nodes_skips_running_legacy_standalone_vm(
    mock_compute_prop, mock_execute, mock_handle_failure
):
  """A live standalone VM from pre-MIG upgrade must be skipped, never disrupted or 409'd."""
  cfg = TstCfg(
      slurm_cluster_name="c",
      project="p",
      provisioning_engine="MIG",
      nodeset={"n": TstNodeset(nodeset_name="n", region="us-central1", node_count_static=2)},
  )
  lkp = util.Lookup(cfg)
  mock_compute = unittest.mock.MagicMock()
  mock_compute_prop.return_value = mock_compute
  mock_compute.regionInstanceGroupManagers().listManagedInstances().execute.return_value = {
      "managedInstances": []
  }
  legacy_running = util.Instance(
      name="c-n-0",
      zone="us-central1-a",
      status="RUNNING",
      creation_timestamp=SOME_TS,
      role="compute",
      resource_status=util.InstanceResourceStatus.from_json(None),
      metadata={},
      scheduling=util.NSDict({}),
  )
  with unittest.mock.patch.object(
      util.Lookup,
      "instance",
      side_effect=lambda name: legacy_running if name == "c-n-0" else None,
  ):
    resume.resume_mig_nodes(["c-n-0", "c-n-1"], excl_job_id=None, lkp=lkp)

  mock_handle_failure.assert_not_called()
  create_call = mock_compute.regionInstanceGroupManagers().createInstances.call_args
  assert create_call.kwargs["body"]["instances"] == [{"name": "c-n-1"}]


@unittest.mock.patch("resume.handle_resume_failure")
@unittest.mock.patch("resume.ensure_execute")
@unittest.mock.patch.object(util.Lookup, "compute", new_callable=unittest.mock.PropertyMock)
def test_resume_mig_nodes_blocks_terminated_legacy_vm_non_exclusive(
    mock_compute_prop, mock_execute, mock_handle_failure
):
  """A stopped standalone VM outside the MIG is marked DOWN; healthy siblings still resume."""
  cfg = TstCfg(
      slurm_cluster_name="c",
      project="p",
      provisioning_engine="MIG",
      nodeset={"n": TstNodeset(nodeset_name="n", region="us-central1", node_count_static=2)},
  )
  lkp = util.Lookup(cfg)
  mock_compute = unittest.mock.MagicMock()
  mock_compute_prop.return_value = mock_compute
  mock_compute.regionInstanceGroupManagers().listManagedInstances().execute.return_value = {
      "managedInstances": []
  }
  legacy_stopped = util.Instance(
      name="c-n-0",
      zone="us-central1-a",
      status="TERMINATED",
      creation_timestamp=SOME_TS,
      role="compute",
      resource_status=util.InstanceResourceStatus.from_json(None),
      metadata={},
      scheduling=util.NSDict({}),
  )
  with unittest.mock.patch.object(
      util.Lookup,
      "instance",
      side_effect=lambda name: legacy_stopped if name == "c-n-0" else None,
  ):
    resume.resume_mig_nodes(["c-n-0", "c-n-1"], excl_job_id=None, lkp=lkp)

  mock_handle_failure.assert_called_once()
  args = mock_handle_failure.call_args.args
  assert args[0] == ["c-n-0"]
  assert "TERMINATED" in args[1]
  assert "[" not in args[1]
  assert args[3] == error_handler.Action.IGNORE
  create_call = mock_compute.regionInstanceGroupManagers().createInstances.call_args
  assert create_call.kwargs["body"]["instances"] == [{"name": "c-n-1"}]


@unittest.mock.patch("suspend.suspend_mig_nodes")
@unittest.mock.patch("resume.handle_resume_failure")
@unittest.mock.patch("resume.ensure_execute", return_value={})
@unittest.mock.patch.object(util.Lookup, "compute", new_callable=unittest.mock.PropertyMock)
def test_resume_mig_nodes_terminated_legacy_vm_aborts_exclusive_multishard(
    mock_compute_prop, mock_execute, mock_handle_failure, mock_suspend_mig
):
  """In an exclusive multi-shard job, a stopped standalone VM rolls back prior shards safely."""
  cfg = TstCfg(
      slurm_cluster_name="c",
      project="p",
      provisioning_engine="MIG",
      nodeset={"n": TstNodeset(nodeset_name="n", region="us-central1", node_count_static=2000)},
  )
  lkp = util.Lookup(cfg)
  mock_compute = unittest.mock.MagicMock()
  mock_compute_prop.return_value = mock_compute
  mock_compute.regionInstanceGroupManagers().listManagedInstances().execute.return_value = {
      "managedInstances": []
  }
  legacy_stopped = util.Instance(
      name="c-n-1001",
      zone="us-central1-a",
      status="TERMINATED",
      creation_timestamp=SOME_TS,
      role="compute",
      resource_status=util.InstanceResourceStatus.from_json(None),
      metadata={},
      scheduling=util.NSDict({}),
  )
  with unittest.mock.patch.object(
      util.Lookup,
      "instance",
      side_effect=lambda name: legacy_stopped if name == "c-n-1001" else None,
  ):
    resume.resume_mig_nodes(["c-n-0", "c-n-1001"], excl_job_id=77, lkp=lkp)

  # Shard 0 (c-n-0) rolled back with default retire_standalone=False
  mock_suspend_mig.assert_called_once_with(["c-n-0"], lkp)
  # c-n-1001 stays DOWN (Action.IGNORE), clean sibling c-n-0 is REQUEUEd
  assert mock_handle_failure.call_count == 2
  assert mock_handle_failure.call_args_list[0].args[0] == ["c-n-1001"]
  assert mock_handle_failure.call_args_list[0].args[3] == error_handler.Action.IGNORE
  assert mock_handle_failure.call_args_list[1].args[0] == ["c-n-0"]
  assert mock_handle_failure.call_args_list[1].args[3] == error_handler.Action.REQUEUE


@unittest.mock.patch("resume.handle_resume_failure")
@unittest.mock.patch("resume.ensure_execute")
@unittest.mock.patch.object(util.Lookup, "compute", new_callable=unittest.mock.PropertyMock)
def test_resume_mig_nodes_skips_same_mig_owner_and_blocks_foreign_mig(
    mock_compute_prop, mock_execute, mock_handle_failure
):
  cfg = TstCfg(
      slurm_cluster_name="c",
      project="p",
      provisioning_engine="MIG",
      nodeset={"n": TstNodeset(nodeset_name="n", region="us-central1", node_count_static=3)},
  )
  lkp = util.Lookup(cfg)
  mock_compute = unittest.mock.MagicMock()
  mock_compute_prop.return_value = mock_compute
  mock_compute.regionInstanceGroupManagers().listManagedInstances().execute.return_value = {
      "managedInstances": []
  }
  same_mig = util.Instance(
      name="c-n-0",
      zone="us-central1-a",
      status="RUNNING",
      creation_timestamp=SOME_TS,
      role="compute",
      resource_status=util.InstanceResourceStatus.from_json(None),
      metadata={"created-by": "projects/1/regions/us-central1/instanceGroupManagers/c-n-mig-0"},
      scheduling=util.NSDict({}),
  )
  other_mig = util.Instance(
      name="c-n-1",
      zone="us-central1-a",
      status="RUNNING",
      creation_timestamp=SOME_TS,
      role="compute",
      resource_status=util.InstanceResourceStatus.from_json(None),
      metadata={"created-by": "projects/1/regions/us-central1/instanceGroupManagers/other-mig"},
      scheduling=util.NSDict({}),
  )
  by_name = {"c-n-0": same_mig, "c-n-1": other_mig}
  with unittest.mock.patch.object(util.Lookup, "instance", side_effect=lambda n: by_name.get(n)):
    resume.resume_mig_nodes(["c-n-0", "c-n-1", "c-n-2"], excl_job_id=None, lkp=lkp)

  mock_handle_failure.assert_called_once()
  assert mock_handle_failure.call_args.args[0] == ["c-n-1"]
  assert "managed by different MIG (other-mig)" in mock_handle_failure.call_args.args[1]
  assert "power_down" not in mock_handle_failure.call_args.args[1]
  assert mock_handle_failure.call_args.args[3] == error_handler.Action.IGNORE
  create_call = mock_compute.regionInstanceGroupManagers().createInstances.call_args
  assert create_call.kwargs["body"]["instances"] == [{"name": "c-n-2"}]


@unittest.mock.patch("resume.handle_resume_failure")
@unittest.mock.patch("resume.ensure_execute")
@unittest.mock.patch.object(util.Lookup, "compute", new_callable=unittest.mock.PropertyMock)
def test_resume_mig_nodes_stopping_legacy_vm_reason(
    mock_compute_prop, mock_execute, mock_handle_failure
):
  cfg = TstCfg(
      slurm_cluster_name="c",
      project="p",
      provisioning_engine="MIG",
      nodeset={"n": TstNodeset(nodeset_name="n", region="us-central1", node_count_static=2)},
  )
  lkp = util.Lookup(cfg)
  mock_compute = unittest.mock.MagicMock()
  mock_compute_prop.return_value = mock_compute
  mock_compute.regionInstanceGroupManagers().listManagedInstances().execute.return_value = {
      "managedInstances": []
  }
  stopping_vm = util.Instance(
      name="c-n-0",
      zone="us-central1-a",
      status="STOPPING",
      creation_timestamp=SOME_TS,
      role="compute",
      resource_status=util.InstanceResourceStatus.from_json(None),
      metadata={},
      scheduling=util.NSDict({}),
  )
  with unittest.mock.patch.object(
      util.Lookup, "instance", side_effect=lambda n: stopping_vm if n == "c-n-0" else None
  ):
    resume.resume_mig_nodes(["c-n-0", "c-n-1"], excl_job_id=None, lkp=lkp)

  mock_handle_failure.assert_called_once()
  assert mock_handle_failure.call_args.args[0] == ["c-n-0"]
  assert "stopping/deleting" in mock_handle_failure.call_args.args[1]
  assert "power_down" not in mock_handle_failure.call_args.args[1]
  assert mock_handle_failure.call_args.args[3] == error_handler.Action.IGNORE
  create_call = mock_compute.regionInstanceGroupManagers().createInstances.call_args
  assert create_call.kwargs["body"]["instances"] == [{"name": "c-n-1"}]


@unittest.mock.patch("resume.handle_resume_failure")
@unittest.mock.patch("resume.ensure_execute", return_value={})
@unittest.mock.patch.object(util.Lookup, "compute", new_callable=unittest.mock.PropertyMock)
def test_resume_mig_nodes_instance_lookup_error_trips_circuit_breaker(
    mock_compute_prop, mock_execute, mock_handle_failure
):
  cfg = TstCfg(
      slurm_cluster_name="c",
      project="p",
      provisioning_engine="MIG",
      nodeset={"n": TstNodeset(nodeset_name="n", region="us-central1", node_count_static=2000)},
  )
  lkp = util.Lookup(cfg)
  mock_compute = unittest.mock.MagicMock()
  mock_compute_prop.return_value = mock_compute
  mock_compute.regionInstanceGroupManagers().listManagedInstances().execute.return_value = {
      "managedInstances": []
  }

  with unittest.mock.patch.object(
      util.Lookup, "instance", side_effect=RuntimeError("503")
  ) as mock_inst:
    resume.resume_mig_nodes(["c-n-0", "c-n-1", "c-n-1000", "c-n-1001"], excl_job_id=None, lkp=lkp)

  assert mock_inst.call_count == 1
  mock_handle_failure.assert_not_called()
  assert mock_compute.regionInstanceGroupManagers().createInstances.call_count == 2


@unittest.mock.patch("resume.handle_resume_failure")
@unittest.mock.patch("resume.ensure_execute")
@unittest.mock.patch.object(util.Lookup, "compute", new_callable=unittest.mock.PropertyMock)
def test_resume_mig_nodes_blocks_non_running_same_mig_vm_absent_from_listing(
    mock_compute_prop, mock_execute, mock_handle_failure
):
  """STOPPING deletion-lag or abandoned same-MIG VMs must NOT be silently skipped."""
  cfg = TstCfg(
      slurm_cluster_name="c",
      project="p",
      provisioning_engine="MIG",
      nodeset={"n": TstNodeset(nodeset_name="n", region="us-central1", node_count_static=3)},
  )
  same_mig_meta = {
      "created-by": "projects/1/regions/us-central1/instanceGroupManagers/c-n-mig-0"
  }

  for status, expected_action, expected_substr, forbidden_substr in (
      ("STOPPING", error_handler.Action.REQUEUE, "stopping/deleting", "power_down"),
      ("TERMINATED", error_handler.Action.IGNORE, "delete it directly in GCE", "power_down"),
  ):
    mock_handle_failure.reset_mock()
    lkp = util.Lookup(cfg)
    mock_compute = unittest.mock.MagicMock()
    mock_compute_prop.return_value = mock_compute
    mock_compute.regionInstanceGroupManagers().listManagedInstances().execute.return_value = {
        "managedInstances": []
    }
    vm = util.Instance(
        name="c-n-0",
        zone="us-central1-a",
        status=status,
        creation_timestamp=SOME_TS,
        role="compute",
        resource_status=util.InstanceResourceStatus.from_json(None),
        metadata=same_mig_meta,
        scheduling=util.NSDict({}),
    )
    with unittest.mock.patch.object(
        util.Lookup, "instance", side_effect=lambda n, target=vm: target if n == "c-n-0" else None
    ):
      resume.resume_mig_nodes(["c-n-0", "c-n-1"], excl_job_id=None, lkp=lkp)

    mock_handle_failure.assert_called_once()
    assert mock_handle_failure.call_args.args[0] == ["c-n-0"]
    assert expected_substr in mock_handle_failure.call_args.args[1]
    assert forbidden_substr not in mock_handle_failure.call_args.args[1]
    assert mock_handle_failure.call_args.args[3] == expected_action
    create_call = mock_compute.regionInstanceGroupManagers().createInstances.call_args
    assert create_call.kwargs["body"]["instances"] == [{"name": "c-n-1"}]

  # Mixed batch: STOPPING gets REQUEUE and TERMINATED gets IGNORE separately
  mock_handle_failure.reset_mock()
  lkp_mix = util.Lookup(cfg)
  mock_compute_mix = unittest.mock.MagicMock()
  mock_compute_prop.return_value = mock_compute_mix
  mock_compute_mix.regionInstanceGroupManagers().listManagedInstances().execute.return_value = {
      "managedInstances": []
  }
  by_name_mix = {
      "c-n-0": util.Instance(
          name="c-n-0",
          zone="us-central1-a",
          status="STOPPING",
          creation_timestamp=SOME_TS,
          role="compute",
          resource_status=util.InstanceResourceStatus.from_json(None),
          metadata=same_mig_meta,
          scheduling=util.NSDict({}),
      ),
      "c-n-1": util.Instance(
          name="c-n-1",
          zone="us-central1-a",
          status="TERMINATED",
          creation_timestamp=SOME_TS,
          role="compute",
          resource_status=util.InstanceResourceStatus.from_json(None),
          metadata=same_mig_meta,
          scheduling=util.NSDict({}),
      ),
  }
  with unittest.mock.patch.object(
      util.Lookup, "instance", side_effect=lambda n: by_name_mix.get(n)
  ):
    resume.resume_mig_nodes(["c-n-0", "c-n-1", "c-n-2"], excl_job_id=None, lkp=lkp_mix)

  assert mock_handle_failure.call_count == 2
  assert mock_handle_failure.call_args_list[0].args[0] == ["c-n-0"]
  assert mock_handle_failure.call_args_list[0].args[3] == error_handler.Action.REQUEUE
  assert "stopping/deleting" in mock_handle_failure.call_args_list[0].args[1]
  assert mock_handle_failure.call_args_list[1].args[0] == ["c-n-1"]
  assert mock_handle_failure.call_args_list[1].args[3] == error_handler.Action.IGNORE
  assert "delete it directly in GCE" in mock_handle_failure.call_args_list[1].args[1]
  create_call_mix = mock_compute_mix.regionInstanceGroupManagers().createInstances.call_args
  assert create_call_mix.kwargs["body"]["instances"] == [{"name": "c-n-2"}]


@unittest.mock.patch("resume.handle_resume_failure")
@unittest.mock.patch("resume.ensure_execute")
@unittest.mock.patch.object(util.Lookup, "compute", new_callable=unittest.mock.PropertyMock)
def test_resume_mig_nodes_job_abort_protects_live_standalone_vm_from_power_down(
    mock_compute_prop, mock_execute, mock_handle_failure
):
  """A skipped live standalone VM must NEVER be requeued (state=power_down) on job failure."""
  cfg = TstCfg(
      slurm_cluster_name="c",
      project="p",
      provisioning_engine="MIG",
      nodeset={"n": TstNodeset(nodeset_name="n", region="us-central1", node_count_static=3)},
  )
  live_standalone = util.Instance(
      name="c-n-0",
      zone="us-central1-a",
      status="RUNNING",
      creation_timestamp=SOME_TS,
      role="compute",
      resource_status=util.InstanceResourceStatus.from_json(None),
      metadata={},
      scheduling=util.NSDict({}),
  )
  stopped_standalone = util.Instance(
      name="c-n-1",
      zone="us-central1-a",
      status="TERMINATED",
      creation_timestamp=SOME_TS,
      role="compute",
      resource_status=util.InstanceResourceStatus.from_json(None),
      metadata={},
      scheduling=util.NSDict({}),
  )

  # Case 1: Blocked sibling (c-n-1 TERMINATED) -> only clean sibling c-n-2 is REQUEUEd
  lkp = util.Lookup(cfg)
  mock_compute = unittest.mock.MagicMock()
  mock_compute_prop.return_value = mock_compute
  mock_compute.regionInstanceGroupManagers().listManagedInstances().execute.return_value = {
      "managedInstances": []
  }
  by_name = {"c-n-0": live_standalone, "c-n-1": stopped_standalone}
  with unittest.mock.patch.object(util.Lookup, "instance", side_effect=lambda n: by_name.get(n)):
    resume.resume_mig_nodes(["c-n-0", "c-n-1", "c-n-2"], excl_job_id=42, lkp=lkp)

  assert mock_handle_failure.call_count == 2
  assert mock_handle_failure.call_args_list[0].args[0] == ["c-n-1"]
  assert mock_handle_failure.call_args_list[0].args[3] == error_handler.Action.IGNORE
  assert mock_handle_failure.call_args_list[1].args[0] == ["c-n-2"]
  assert mock_handle_failure.call_args_list[1].args[3] == error_handler.Action.REQUEUE
  assert "TERMINATED" in mock_handle_failure.call_args_list[1].args[4]

  # Case 2: createInstances fails on sibling c-n-2 -> c-n-0 is excluded from failed_nodes
  mock_handle_failure.reset_mock()
  mock_execute.side_effect = RuntimeError("ZONE_RESOURCE_POOL_EXHAUSTED")
  lkp = util.Lookup(cfg)
  with (
      unittest.mock.patch("suspend.suspend_mig_nodes"),
      unittest.mock.patch.object(
          util.Lookup, "instance", side_effect=lambda n: live_standalone if n == "c-n-0" else None
      ),
  ):
    resume.resume_mig_nodes(["c-n-0", "c-n-2"], excl_job_id=43, lkp=lkp)

  mock_handle_failure.assert_called_once()
  assert mock_handle_failure.call_args.args[0] == ["c-n-2"]

  # Case 3: Unscanned later shard (c-n-1001) is a live standalone VM when shard 0 fails createInstances
  multishard_cfg = TstCfg(
      slurm_cluster_name="c",
      project="p",
      provisioning_engine="MIG",
      nodeset={"n": TstNodeset(nodeset_name="n", region="us-central1", node_count_static=2000)},
  )
  unscanned_live = util.Instance(
      name="c-n-1001",
      zone="us-central1-a",
      status="RUNNING",
      creation_timestamp=SOME_TS,
      role="compute",
      resource_status=util.InstanceResourceStatus.from_json(None),
      metadata={},
      scheduling=util.NSDict({}),
  )
  mock_handle_failure.reset_mock()
  lkp_ms = util.Lookup(multishard_cfg)
  with (
      unittest.mock.patch("suspend.suspend_mig_nodes"),
      unittest.mock.patch.object(
          util.Lookup, "instance", side_effect=lambda n: unscanned_live if n == "c-n-1001" else None
      ),
  ):
    resume.resume_mig_nodes(["c-n-0", "c-n-1001"], excl_job_id=44, lkp=lkp_ms)

  mock_handle_failure.assert_called_once()
  assert mock_handle_failure.call_args.args[0] == ["c-n-0"]

  # Case 4: Shard 0 blocked by TERMINATED VM while later shard (c-n-1001) is live standalone
  mock_handle_failure.reset_mock()
  mock_execute.side_effect = None
  lkp_ms2 = util.Lookup(multishard_cfg)
  by_name_ms = {"c-n-1": stopped_standalone, "c-n-1001": unscanned_live}
  with unittest.mock.patch.object(
      util.Lookup, "instance", side_effect=lambda n: by_name_ms.get(n)
  ):
    resume.resume_mig_nodes(["c-n-1", "c-n-1000", "c-n-1001"], excl_job_id=45, lkp=lkp_ms2)

  assert mock_handle_failure.call_count == 2
  assert mock_handle_failure.call_args_list[0].args[0] == ["c-n-1"]
  assert mock_handle_failure.call_args_list[0].args[3] == error_handler.Action.IGNORE
  assert mock_handle_failure.call_args_list[1].args[0] == ["c-n-1000"]
  assert mock_handle_failure.call_args_list[1].args[3] == error_handler.Action.REQUEUE

  # Case 5: Non-exclusive in-flight deletion timeout excludes live standalone sibling
  mock_handle_failure.reset_mock()
  mock_compute_del = unittest.mock.MagicMock()
  mock_compute_prop.return_value = mock_compute_del
  mock_compute_del.regionInstanceGroupManagers().listManagedInstances().execute.return_value = {
      "managedInstances": [{"name": "c-n-1", "currentAction": "DELETING"}]
  }
  lkp_del = util.Lookup(cfg)
  resume_data_del = resume.ResumeData(
      jobs=[resume.ResumeJobData(job_id=99, partition="p", nodes_alloc=["c-n-0", "c-n-1"])]
  )
  with (
      unittest.mock.patch("resume.time.sleep"),
      unittest.mock.patch.object(
          util.Lookup, "instance", side_effect=lambda n: live_standalone if n == "c-n-0" else None
      ),
  ):
    resume.resume_mig_nodes(
        ["c-n-0", "c-n-1", "c-n-2"], excl_job_id=None, lkp=lkp_del, resume_data=resume_data_del
    )

  mock_handle_failure.assert_called_once()
  assert mock_handle_failure.call_args.args[0] == ["c-n-1"]
  assert mock_handle_failure.call_args.args[3] == error_handler.Action.REQUEUE
  create_call_del = mock_compute_del.regionInstanceGroupManagers().createInstances.call_args
  assert create_call_del.kwargs["body"]["instances"] == [{"name": "c-n-2"}]


@unittest.mock.patch("resume.handle_resume_failure")
@unittest.mock.patch("resume.ensure_execute")
@unittest.mock.patch.object(util.Lookup, "compute", new_callable=unittest.mock.PropertyMock)
def test_resume_mig_nodes_abort_fails_closed_on_lookup_error_and_protects_non_live_standalone(
    mock_compute_prop, mock_execute, mock_handle_failure
):
  """Lookup failures must downgrade unverified nodes to IGNORE; unscanned standalone never REQUEUEd."""
  multishard_cfg = TstCfg(
      slurm_cluster_name="c",
      project="p",
      provisioning_engine="MIG",
      nodeset={"n": TstNodeset(nodeset_name="n", region="us-central1", node_count_static=2000)},
  )
  mock_compute = unittest.mock.MagicMock()
  mock_compute_prop.return_value = mock_compute
  mock_compute.regionInstanceGroupManagers().listManagedInstances().execute.return_value = {
      "managedInstances": []
  }

  # 1. Non-exclusive failure after instance lookup trips -> fail closed to IGNORE (not power_down)
  lkp1 = util.Lookup(multishard_cfg)
  mock_execute.side_effect = RuntimeError("ZONE_RESOURCE_POOL_EXHAUSTED")
  with (
      unittest.mock.patch("suspend.suspend_mig_nodes"),
      unittest.mock.patch.object(util.Lookup, "instance", side_effect=RuntimeError("503")),
  ):
    resume.resume_mig_nodes(["c-n-0"], excl_job_id=None, lkp=lkp1)
  mock_handle_failure.assert_called_once()
  assert mock_handle_failure.call_args.args[0] == ["c-n-0"]
  assert mock_handle_failure.call_args.args[3] == error_handler.Action.IGNORE

  # 2. Multi-shard exclusive abort: shard 0 creates c-n-0 cleanly, shard 1 fails createInstances,
  #    instance lookup raises 503 on unscanned c-n-1001. Partition runs BEFORE suspend_mig_nodes rollback.
  mock_handle_failure.reset_mock()
  mock_execute.side_effect = [{}, RuntimeError("ZONE_RESOURCE_POOL_EXHAUSTED")]
  call_order = []

  def _inst_side(name):
    call_order.append(f"inst:{name}")
    if name == "c-n-0":
      return None
    if name == "c-n-1000":
      return None
    raise RuntimeError("503")

  def _suspend_side(nodes, lkp):
    call_order.append("suspend")

  lkp2 = util.Lookup(multishard_cfg)
  with (
      unittest.mock.patch("suspend.suspend_mig_nodes", side_effect=_suspend_side),
      unittest.mock.patch.object(util.Lookup, "instance", side_effect=_inst_side),
  ):
    resume.resume_mig_nodes(["c-n-0", "c-n-1000", "c-n-1001"], excl_job_id=50, lkp=lkp2)
  # Wait: c-n-1001 lookup happens in shard 1 pre-check tripping breaker BEFORE createInstances fails
  assert call_order[-1] == "suspend"
  assert mock_handle_failure.call_count == 2
  assert mock_handle_failure.call_args_list[0].args[0] == ["c-n-1001"]
  assert mock_handle_failure.call_args_list[0].args[3] == error_handler.Action.IGNORE
  assert mock_handle_failure.call_args_list[1].args[0] == ["c-n-0", "c-n-1000"]
  assert mock_handle_failure.call_args_list[1].args[3] == error_handler.Action.REQUEUE

  # 3. Unscanned standalone VMs in REPAIRING (skipped) and SUSPENDED/STOPPING/TERMINATED (IGNORE)
  mock_handle_failure.reset_mock()
  mock_execute.side_effect = RuntimeError("ZONE_RESOURCE_POOL_EXHAUSTED")
  insts = {
      "c-n-1000": util.Instance(
          name="c-n-1000",
          zone="us-central1-a",
          status="REPAIRING",
          creation_timestamp=SOME_TS,
          role="compute",
          resource_status=util.InstanceResourceStatus.from_json(None),
          metadata={},
          scheduling=util.NSDict({}),
      ),
      "c-n-1001": util.Instance(
          name="c-n-1001",
          zone="us-central1-a",
          status="SUSPENDED",
          creation_timestamp=SOME_TS,
          role="compute",
          resource_status=util.InstanceResourceStatus.from_json(None),
          metadata={},
          scheduling=util.NSDict({}),
      ),
      "c-n-1002": util.Instance(
          name="c-n-1002",
          zone="us-central1-a",
          status="TERMINATED",
          creation_timestamp=SOME_TS,
          role="compute",
          resource_status=util.InstanceResourceStatus.from_json(None),
          metadata={},
          scheduling=util.NSDict({}),
      ),
  }
  lkp3 = util.Lookup(multishard_cfg)
  with (
      unittest.mock.patch("suspend.suspend_mig_nodes"),
      unittest.mock.patch.object(util.Lookup, "instance", side_effect=lambda n: insts.get(n)),
  ):
    resume.resume_mig_nodes(
        ["c-n-0", "c-n-1000", "c-n-1001", "c-n-1002"], excl_job_id=51, lkp=lkp3
    )
  assert mock_handle_failure.call_count == 2
  # Unscanned SUSPENDED & TERMINATED downgraded to IGNORE; REPAIRING skipped completely
  assert mock_handle_failure.call_args_list[0].args[0] == ["c-n-1001", "c-n-1002"]
  assert mock_handle_failure.call_args_list[0].args[3] == error_handler.Action.IGNORE
  assert mock_handle_failure.call_args_list[1].args[0] == ["c-n-0"]
  assert mock_handle_failure.call_args_list[1].args[3] == error_handler.Action.REQUEUE


@unittest.mock.patch("resume.handle_resume_failure")
@unittest.mock.patch("resume.ensure_execute", return_value={})
@unittest.mock.patch.object(util.Lookup, "compute", new_callable=unittest.mock.PropertyMock)
def test_resume_mig_nodes_list_failure_legacy_split_and_single_requeue_batch(
    mock_compute_prop, mock_execute, mock_handle_failure
):
  """Verify mig_list_success guard, mixed legacy split, and single exclusive REQUEUE batch."""
  cfg = TstCfg(
      slurm_cluster_name="c",
      project="p",
      provisioning_engine="MIG",
      nodeset={"n": TstNodeset(nodeset_name="n", region="us-central1", node_count_static=5)},
  )
  same_mig_meta = {
      "created-by": "projects/1/regions/us-central1/instanceGroupManagers/c-n-mig-0"
  }

  # 1. listManagedInstances() fails -> same-MIG STOPPING/TERMINATED must NOT claim "absent" or REQUEUE
  mock_compute = unittest.mock.MagicMock()
  mock_compute_prop.return_value = mock_compute
  mock_compute.regionInstanceGroupManagers().listManagedInstances().execute.side_effect = (
      RuntimeError("503")
  )
  by_name_err = {
      "c-n-0": util.Instance(
          name="c-n-0", zone="us-central1-a", status="STOPPING", creation_timestamp=SOME_TS,
          role="compute", resource_status=util.InstanceResourceStatus.from_json(None),
          metadata=same_mig_meta, scheduling=util.NSDict({}),
      ),
      "c-n-1": util.Instance(
          name="c-n-1", zone="us-central1-a", status="TERMINATED", creation_timestamp=SOME_TS,
          role="compute", resource_status=util.InstanceResourceStatus.from_json(None),
          metadata=same_mig_meta, scheduling=util.NSDict({}),
      ),
  }
  lkp1 = util.Lookup(cfg)
  with unittest.mock.patch.object(util.Lookup, "instance", side_effect=lambda n: by_name_err.get(n)):
    resume.resume_mig_nodes(["c-n-0", "c-n-1"], excl_job_id=None, lkp=lkp1)
  mock_handle_failure.assert_called_once()
  assert mock_handle_failure.call_args.args[0] == ["c-n-0", "c-n-1"]
  assert mock_handle_failure.call_args.args[3] == error_handler.Action.IGNORE
  assert "LIST_UNAVAILABLE" in mock_handle_failure.call_args.args[1]
  assert "delete it directly" not in mock_handle_failure.call_args.args[1]

  # 2. Mixed legacy_blocking_nodes (STOPPING + TERMINATED) split with distinct messages
  mock_handle_failure.reset_mock()
  mock_compute.regionInstanceGroupManagers().listManagedInstances().execute.side_effect = None
  mock_compute.regionInstanceGroupManagers().listManagedInstances().execute.return_value = {
      "managedInstances": []
  }
  by_name_leg = {
      "c-n-0": util.Instance(
          name="c-n-0", zone="us-central1-a", status="STOPPING", creation_timestamp=SOME_TS,
          role="compute", resource_status=util.InstanceResourceStatus.from_json(None),
          metadata={}, scheduling=util.NSDict({}),
      ),
      "c-n-1": util.Instance(
          name="c-n-1", zone="us-central1-a", status="TERMINATED", creation_timestamp=SOME_TS,
          role="compute", resource_status=util.InstanceResourceStatus.from_json(None),
          metadata={}, scheduling=util.NSDict({}),
      ),
  }
  lkp2 = util.Lookup(cfg)
  with unittest.mock.patch.object(util.Lookup, "instance", side_effect=lambda n: by_name_leg.get(n)):
    resume.resume_mig_nodes(["c-n-0", "c-n-1"], excl_job_id=None, lkp=lkp2)
  assert mock_handle_failure.call_count == 2
  assert mock_handle_failure.call_args_list[0].args[0] == ["c-n-0"]
  assert "stopping/deleting" in mock_handle_failure.call_args_list[0].args[1]
  assert "power_down" not in mock_handle_failure.call_args_list[0].args[1]
  assert mock_handle_failure.call_args_list[0].args[3] == error_handler.Action.IGNORE
  assert mock_handle_failure.call_args_list[1].args[0] == ["c-n-1"]
  assert "run power_down" in mock_handle_failure.call_args_list[1].args[1]
  assert mock_handle_failure.call_args_list[1].args[3] == error_handler.Action.IGNORE

  # 3. Exclusive job batches same-MIG STOPPING + clean siblings into ONE single Action.REQUEUE call
  mock_handle_failure.reset_mock()
  by_name_excl = {
      "c-n-0": util.Instance(
          name="c-n-0", zone="us-central1-a", status="STOPPING", creation_timestamp=SOME_TS,
          role="compute", resource_status=util.InstanceResourceStatus.from_json(None),
          metadata=same_mig_meta, scheduling=util.NSDict({}),
      ),
      "c-n-1": util.Instance(
          name="c-n-1", zone="us-central1-a", status="TERMINATED", creation_timestamp=SOME_TS,
          role="compute", resource_status=util.InstanceResourceStatus.from_json(None),
          metadata=same_mig_meta, scheduling=util.NSDict({}),
      ),
  }
  lkp3 = util.Lookup(cfg)
  with unittest.mock.patch.object(util.Lookup, "instance", side_effect=lambda n: by_name_excl.get(n)):
    resume.resume_mig_nodes(["c-n-0", "c-n-1", "c-n-2"], excl_job_id=77, lkp=lkp3)
  assert mock_handle_failure.call_count == 2
  assert mock_handle_failure.call_args_list[0].args[0] == ["c-n-1"]
  assert mock_handle_failure.call_args_list[0].args[3] == error_handler.Action.IGNORE
  assert mock_handle_failure.call_args_list[1].args[0] == ["c-n-0", "c-n-2"]
  assert mock_handle_failure.call_args_list[1].args[3] == error_handler.Action.REQUEUE
  assert "STOPPING" in mock_handle_failure.call_args_list[1].args[4]
  assert "TERMINATED" in mock_handle_failure.call_args_list[1].args[4]


@unittest.mock.patch("resume.handle_resume_failure")
@unittest.mock.patch("resume.ensure_execute")
@unittest.mock.patch.object(util.Lookup, "compute", new_callable=unittest.mock.PropertyMock)
def test_resume_mig_nodes_creating_slot_rechecks_standalone_ownership_on_abort(
    mock_compute_prop, mock_execute, mock_handle_failure
):
  """Orphan CREATING* slot must NOT bypass standalone VM protection on exclusive abort."""
  cfg = TstCfg(
      slurm_cluster_name="c",
      project="p",
      provisioning_engine="MIG",
      nodeset={"n": TstNodeset(nodeset_name="n", region="us-central1", node_count_static=5)},
  )
  mock_compute = unittest.mock.MagicMock()
  mock_compute_prop.return_value = mock_compute
  mock_compute.regionInstanceGroupManagers().listManagedInstances().execute.return_value = {
      "managedInstances": [
          {"name": "c-n-0", "currentAction": "CREATING"},
          {"name": "c-n-1", "currentAction": "CREATING_WITHOUT_RETRIES"},
          {"name": "c-n-2", "currentAction": "CREATING"},
      ]
  }
  by_name = {
      # c-n-0 collides with live standalone VM -> MUST be excluded from abort completely
      "c-n-0": util.Instance(
          name="c-n-0", zone="us-central1-a", status="RUNNING", creation_timestamp=SOME_TS,
          role="compute", resource_status=util.InstanceResourceStatus.from_json(None),
          metadata={}, scheduling=util.NSDict({}),
      ),
      # c-n-1 collides with non-live standalone VM -> MUST downgrade to Action.IGNORE
      "c-n-1": util.Instance(
          name="c-n-1", zone="us-central1-a", status="TERMINATED", creation_timestamp=SOME_TS,
          role="compute", resource_status=util.InstanceResourceStatus.from_json(None),
          metadata={}, scheduling=util.NSDict({}),
      ),
      # c-n-2 is genuinely absent -> safe to Action.REQUEUE
  }
  mock_execute.side_effect = RuntimeError("ZONE_RESOURCE_POOL_EXHAUSTED")
  lkp = util.Lookup(cfg)
  with (
      unittest.mock.patch("suspend.suspend_mig_nodes"),
      unittest.mock.patch.object(util.Lookup, "instance", side_effect=lambda n: by_name.get(n)),
  ):
    resume.resume_mig_nodes(["c-n-0", "c-n-1", "c-n-2", "c-n-3"], excl_job_id=88, lkp=lkp)
  assert mock_handle_failure.call_count == 2
  assert mock_handle_failure.call_args_list[0].args[0] == ["c-n-1"]
  assert mock_handle_failure.call_args_list[0].args[3] == error_handler.Action.IGNORE
  assert mock_handle_failure.call_args_list[1].args[0] == ["c-n-2", "c-n-3"]
  assert mock_handle_failure.call_args_list[1].args[3] == error_handler.Action.REQUEUE

  # Same orphan CREATING slot under instance-lookup 503 -> fails closed to Action.IGNORE
  mock_handle_failure.reset_mock()
  lkp_err = util.Lookup(cfg)
  with (
      unittest.mock.patch("suspend.suspend_mig_nodes"),
      unittest.mock.patch.object(util.Lookup, "instance", side_effect=RuntimeError("503")),
  ):
    resume.resume_mig_nodes(["c-n-0", "c-n-3"], excl_job_id=89, lkp=lkp_err)
  mock_handle_failure.assert_called_once()
  assert mock_handle_failure.call_args.args[0] == ["c-n-0", "c-n-3"]
  assert mock_handle_failure.call_args.args[3] == error_handler.Action.IGNORE


@unittest.mock.patch("resume.handle_resume_failure")
@unittest.mock.patch("suspend.suspend_mig_nodes")
@unittest.mock.patch("resume.wait_for_operation")
@unittest.mock.patch("resume.ensure_execute")
@unittest.mock.patch.object(util.Lookup, "compute", new_callable=unittest.mock.PropertyMock)
def test_resume_mig_nodes_member_already_exists_preserves_live_vm(
    mock_compute_prop, mock_execute, mock_wait_op, mock_suspend, mock_handle_failure
):
  """MEMBER_ALREADY_EXISTS during concurrent resume must never delete an existing MIG VM."""
  cfg = TstCfg(
      slurm_cluster_name="c",
      project="p",
      provisioning_engine="MIG",
      nodeset={"n": TstNodeset(nodeset_name="n", region="us-central1", node_count_static=2000)},
  )
  member_err_op = {
      "status": "DONE",
      "error": {
          "errors": [{
              "code": "MEMBER_ALREADY_EXISTS",
              "message": "Resource c-n-0 is already a member of c-n-mig-0.",
          }]
      },
  }
  self_link = {"name": "op-1", "selfLink": "https://.../operations/op-1"}

  # 1. Single node concurrently created -> re-list sees active c-n-0 -> skip cleanup & failure
  mock_compute = unittest.mock.MagicMock()
  mock_compute_prop.return_value = mock_compute
  mock_compute.regionInstanceGroupManagers().listManagedInstances().execute.side_effect = [
      {"managedInstances": []},
      {"managedInstances": [{"name": "c-n-0", "currentAction": "CREATING"}]},
  ]
  mock_execute.return_value = self_link
  mock_wait_op.return_value = member_err_op
  with unittest.mock.patch.object(util.Lookup, "instance", return_value=None):
    resume.resume_mig_nodes(["c-n-0"], excl_job_id=None, lkp=util.Lookup(cfg))
  mock_suspend.assert_not_called()
  mock_handle_failure.assert_not_called()

  # 2. Partial batch [c-n-0, c-n-1]: c-n-0 already active -> retry ONLY c-n-1 and succeed
  mock_compute.regionInstanceGroupManagers().createInstances.reset_mock()
  mock_compute.regionInstanceGroupManagers().listManagedInstances().execute.side_effect = [
      {"managedInstances": []},
      {"managedInstances": [{"name": "c-n-0", "currentAction": "NONE", "instanceStatus": "RUNNING"}]},
  ]
  mock_wait_op.side_effect = [member_err_op, {"status": "DONE"}]
  with unittest.mock.patch.object(util.Lookup, "instance", return_value=None):
    resume.resume_mig_nodes(["c-n-0", "c-n-1"], excl_job_id=None, lkp=util.Lookup(cfg))
  mock_suspend.assert_not_called()
  mock_handle_failure.assert_not_called()
  first_call, retry_call = mock_compute.regionInstanceGroupManagers().createInstances.call_args_list
  assert retry_call.kwargs["body"]["instances"] == [{"name": "c-n-1"}]
  # the retry is a new request, so it must not reuse the first requestId
  assert retry_call.kwargs["requestId"] != first_call.kwargs["requestId"]

  # 3. Exclusive partial batch: retry of c-n-1 fails with stockout -> cleanup ONLY c-n-1,
  #    downgrade c-n-0 to IGNORE (never power_down) and REQUEUE c-n-1
  mock_suspend.reset_mock()
  mock_handle_failure.reset_mock()
  mock_compute.regionInstanceGroupManagers().listManagedInstances().execute.side_effect = [
      {"managedInstances": []},
      {"managedInstances": [{"name": "c-n-0", "currentAction": "NONE", "instanceStatus": "RUNNING"}]},
  ]
  mock_wait_op.side_effect = [
      member_err_op,
      {"status": "DONE", "error": {"errors": [{"code": "ZONE_RESOURCE_POOL_EXHAUSTED", "message": "out"}]}},
  ]
  with unittest.mock.patch.object(util.Lookup, "instance", return_value=None):
    resume.resume_mig_nodes(["c-n-0", "c-n-1"], excl_job_id=42, lkp=util.Lookup(cfg))
  mock_suspend.assert_called_once()
  assert mock_suspend.call_args.args[0] == ["c-n-1"]
  assert mock_handle_failure.call_count == 2
  assert mock_handle_failure.call_args_list[0].args[0] == ["c-n-0"]
  assert mock_handle_failure.call_args_list[0].args[3] == error_handler.Action.IGNORE
  assert mock_handle_failure.call_args_list[1].args[0] == ["c-n-1"]
  assert mock_handle_failure.call_args_list[1].args[3] == error_handler.Action.REQUEUE

  # 4. Mixed error (MEMBER_ALREADY_EXISTS + stockout) on shard 1 of exclusive job ->
  #    roll back ONLY shard 0 (c-n-0), never delete shard 1 (c-n-1000)
  mock_suspend.reset_mock()
  mock_handle_failure.reset_mock()
  mock_compute.regionInstanceGroupManagers().listManagedInstances().execute.side_effect = [
      {"managedInstances": []},
      {"managedInstances": []},
  ]
  mock_wait_op.side_effect = [
      {"status": "DONE"},
      {
          "status": "DONE",
          "error": {
              "errors": [
                  {"code": "MEMBER_ALREADY_EXISTS", "message": "already member"},
                  {"code": "ZONE_RESOURCE_POOL_EXHAUSTED", "message": "stockout"},
              ]
          },
      },
  ]
  with unittest.mock.patch.object(util.Lookup, "instance", return_value=None):
    resume.resume_mig_nodes(["c-n-0", "c-n-1000"], excl_job_id=43, lkp=util.Lookup(cfg))
  mock_suspend.assert_called_once()
  assert mock_suspend.call_args.args[0] == ["c-n-0"]
  assert mock_handle_failure.call_args_list[0].args[0] == ["c-n-1000"]
  assert mock_handle_failure.call_args_list[0].args[3] == error_handler.Action.IGNORE
  assert mock_handle_failure.call_args_list[1].args[0] == ["c-n-0"]
  assert mock_handle_failure.call_args_list[1].args[3] == error_handler.Action.REQUEUE

  # 5. MEMBER_ALREADY_EXISTS followed by listManagedInstances 503 -> fail-closed: no delete
  mock_suspend.reset_mock()
  mock_handle_failure.reset_mock()
  mock_compute.regionInstanceGroupManagers().listManagedInstances().execute.side_effect = [
      {"managedInstances": []},
      RuntimeError("503"),
  ]
  mock_wait_op.side_effect = [member_err_op]
  with unittest.mock.patch.object(util.Lookup, "instance", return_value=None):
    resume.resume_mig_nodes(["c-n-0"], excl_job_id=None, lkp=util.Lookup(cfg))
  mock_suspend.assert_not_called()
  mock_handle_failure.assert_called_once()
  assert mock_handle_failure.call_args.args[3] == error_handler.Action.IGNORE

  # 6. Synchronous already-exists / HTTP 409 exceptions -> no delete of conflicting node
  for label, err_exc in (
      ("plain_code", RuntimeError("HttpError 409: MEMBER_ALREADY_EXISTS")),
      (
          "camel_error_details",
          type(
              "FakeErr",
              (RuntimeError,),
              {"error_details": [{"domain": "global", "reason": "alreadyExists"}]},
          )("The resource 'projects/p/zones/us-central1-a/instances/c-n-0' already exists"),
      ),
      (
          "resp_409",
          type(
              "FakeHttp409",
              (RuntimeError,),
              {"resp": type("Resp", (), {"status": 409})()},
          )("Conflict"),
      ),
      (
          "camel_reason_no_409",
          type(
              "FakeCamelOnly",
              (RuntimeError,),
              {"error_details": [{"reason": "alreadyExists"}]},
          )("generic wrapper message"),
      ),
  ):
    mock_suspend.reset_mock()
    mock_handle_failure.reset_mock()
    mock_compute.regionInstanceGroupManagers().listManagedInstances().execute.side_effect = [
        {"managedInstances": []},
    ]
    mock_execute.side_effect = err_exc
    with unittest.mock.patch.object(util.Lookup, "instance", return_value=None):
      resume.resume_mig_nodes(["c-n-0"], excl_job_id=None, lkp=util.Lookup(cfg))
    mock_suspend.assert_not_called()
    mock_handle_failure.assert_called_once()
    assert mock_handle_failure.call_args.args[3] == error_handler.Action.IGNORE, label

  # Negative check: real HttpError-shaped 503 stockout still cleans up chunk
  mock_suspend.reset_mock()
  mock_handle_failure.reset_mock()
  mock_compute.regionInstanceGroupManagers().listManagedInstances().execute.side_effect = [
      {"managedInstances": []},
  ]
  mock_execute.side_effect = type(
      "FakeHttp503",
      (RuntimeError,),
      {
          "resp": type("Resp", (), {"status": 503})(),
          "error_details": [{"reason": "backendError"}],
      },
  )("ZONE_RESOURCE_POOL_EXHAUSTED")
  with unittest.mock.patch.object(util.Lookup, "instance", return_value=None):
    resume.resume_mig_nodes(["c-n-0"], excl_job_id=None, lkp=util.Lookup(cfg))
  mock_suspend.assert_called_once()
  assert mock_suspend.call_args.args[0] == ["c-n-0"]
  assert mock_handle_failure.call_args.args[3] == error_handler.Action.REQUEUE

  # 7. Real googleapiclient HttpError helper unit check (status 409 / alreadyExists)
  from googleapiclient.errors import HttpError
  import httplib2
  body = (
      b'{"error": {"code": 409, "message": "The resource \'c-n-0\' already exists", '
      b'"errors": [{"message": "The resource \'c-n-0\' already exists", '
      b'"domain": "global", "reason": "alreadyExists"}]}}'
  )
  real_409 = HttpError(httplib2.Response({"status": "409"}), body)
  assert resume._exc_has_already_exists(real_409) is True
  real_400 = HttpError(httplib2.Response({"status": "400"}), b'{"error": {"message": "bad req"}}')
  assert resume._exc_has_already_exists(real_400) is False


@unittest.mock.patch("resume.handle_resume_failure")
@unittest.mock.patch("resume.ensure_execute")
@unittest.mock.patch.object(util.Lookup, "compute", new_callable=unittest.mock.PropertyMock)
def test_resume_mig_nodes_reservation_type_fail_fast(
    mock_compute_prop, mock_execute, mock_handle_failure
):
  """Explicit MIG nodesets fail fast on DENSE/CALENDAR/policy-attached reservations,
  while allowing standard reservations and 403-unreadable shared reservations through."""
  from googleapiclient.errors import HttpError
  import httplib2

  res_path = "projects/host-proj/reservations/res-a"

  def _make_cfg(extra_nodesets=None):
    nodesets = {
        "n": TstNodeset(
            nodeset_name="n",
            region="us-central1",
            node_count_static=4,
            provisioning_engine="MIG",
            reservation_name=res_path,
            zone_policy_allow=["us-central1-a"],
        )
    }
    if extra_nodesets:
      nodesets.update(extra_nodesets)
    return TstCfg(
        slurm_cluster_name="c",
        project="p",
        provisioning_engine="MIG",
        nodeset=nodesets,
    )

  # 1-4. DENSE, CALENDAR, policy-attached, and combined reservations all fail fast before createInstances
  for label, raw_res, expected_substrs in (
      ("dense", {"deploymentType": "DENSE"}, ["DENSE deployment requires RESERVATION_BOUND", "BULK_INSERT or AUTO"]),
      ("calendar", {"reservationMode": "CALENDAR"}, ["CALENDAR mode requires RESERVATION_BOUND"]),
      ("policies", {"resourcePolicies": {"p1": "projects/host-proj/regions/us-central1/resourcePolicies/pol1"}}, ["attached resourcePolicies"]),
      (
          "combined",
          {
              "deploymentType": "DENSE",
              "reservationMode": "CALENDAR",
              "resourcePolicies": {"p1": "projects/host-proj/regions/us-central1/resourcePolicies/pol1"},
          },
          ["DENSE deployment", "CALENDAR mode", "attached resourcePolicies"],
      ),
  ):
    mock_execute.reset_mock()
    mock_handle_failure.reset_mock()
    mock_compute = unittest.mock.MagicMock()
    mock_compute_prop.return_value = mock_compute
    mock_compute.reservations().get().execute.return_value = raw_res
    lkp = util.Lookup(_make_cfg())
    with unittest.mock.patch.object(util.Lookup, "instance", return_value=None):
      resume.resume_mig_nodes(["c-n-0", "c-n-1"], excl_job_id=None, lkp=lkp)
    mock_execute.assert_not_called()
    mock_compute.regionInstanceGroupManagers().createInstances.assert_not_called()
    mock_handle_failure.assert_called_once()
    assert mock_handle_failure.call_args.args[0] == ["c-n-0", "c-n-1"], label
    assert mock_handle_failure.call_args.args[3] == error_handler.Action.IGNORE, label
    for s in expected_substrs:
      assert s in mock_handle_failure.call_args.args[1], (label, s, mock_handle_failure.call_args.args[1])

  # 5. Standard reservation (no DENSE/CALENDAR/policies) proceeds to createInstances
  mock_execute.reset_mock()
  mock_handle_failure.reset_mock()
  mock_compute = unittest.mock.MagicMock()
  mock_compute_prop.return_value = mock_compute
  mock_compute.reservations().get().execute.return_value = {
      "specificReservation": {"assuredCount": 4}
  }
  mock_compute.regionInstanceGroupManagers().listManagedInstances().execute.return_value = {
      "managedInstances": []
  }
  mock_execute.return_value = {"status": "DONE"}
  lkp_std = util.Lookup(_make_cfg())
  with unittest.mock.patch.object(util.Lookup, "instance", return_value=None):
    resume.resume_mig_nodes(["c-n-0"], excl_job_id=None, lkp=lkp_std)
  mock_handle_failure.assert_not_called()
  mock_compute.regionInstanceGroupManagers().createInstances.assert_called_once()

  # 6. Shared reservation returning 403 on host project -> util catches 403 -> proceeds (no false block)
  mock_execute.reset_mock()
  mock_handle_failure.reset_mock()
  mock_compute = unittest.mock.MagicMock()
  mock_compute_prop.return_value = mock_compute
  mock_compute.reservations().get().execute.side_effect = HttpError(
      httplib2.Response({"status": "403"}), b"Forbidden"
  )
  mock_compute.regionInstanceGroupManagers().listManagedInstances().execute.return_value = {
      "managedInstances": []
  }
  mock_execute.return_value = {"status": "DONE"}
  lkp_403 = util.Lookup(_make_cfg())
  with unittest.mock.patch.object(util.Lookup, "instance", return_value=None):
    resume.resume_mig_nodes(["c-n-0"], excl_job_id=None, lkp=lkp_403)
  mock_handle_failure.assert_not_called()
  mock_compute.regionInstanceGroupManagers().createInstances.assert_called_once()

  # 7. Live standalone VM inside dense-reservation nodeset is never marked DOWN
  mock_execute.reset_mock()
  mock_handle_failure.reset_mock()
  mock_compute = unittest.mock.MagicMock()
  mock_compute_prop.return_value = mock_compute
  mock_compute.reservations().get().execute.return_value = {"deploymentType": "DENSE"}
  live_standalone = util.Instance(
      name="c-n-0", zone="us-central1-a", status="RUNNING", creation_timestamp=SOME_TS,
      role="compute", resource_status=util.InstanceResourceStatus.from_json(None),
      metadata={}, scheduling=util.NSDict({}),
  )
  lkp_live = util.Lookup(_make_cfg())
  with unittest.mock.patch.object(
      util.Lookup, "instance", side_effect=lambda name: live_standalone if name == "c-n-0" else None
  ):
    resume.resume_mig_nodes(["c-n-0", "c-n-1"], excl_job_id=None, lkp=lkp_live)
  mock_handle_failure.assert_called_once()
  assert mock_handle_failure.call_args.args[0] == ["c-n-1"]
  assert mock_handle_failure.call_args.args[3] == error_handler.Action.IGNORE

  # 8. Single-nodeset exclusive job on blocked MIG nodeset -> IGNORE (DOWN), no createInstances
  mock_execute.reset_mock()
  mock_handle_failure.reset_mock()
  mock_compute = unittest.mock.MagicMock()
  mock_compute_prop.return_value = mock_compute
  mock_compute.reservations().get().execute.return_value = {"deploymentType": "DENSE"}
  lkp_excl = util.Lookup(_make_cfg())
  with unittest.mock.patch.object(util.Lookup, "instance", return_value=None):
    resume.resume_mig_nodes(["c-n-0", "c-n-1"], excl_job_id=77, lkp=lkp_excl)
  mock_compute.regionInstanceGroupManagers().createInstances.assert_not_called()
  mock_handle_failure.assert_called_once()
  assert mock_handle_failure.call_args.args[0] == ["c-n-0", "c-n-1"]
  assert mock_handle_failure.call_args.args[1].startswith(util.MIG_UNSUPPORTED_RESERVATION_PREFIX)
  assert mock_handle_failure.call_args.args[3] == error_handler.Action.IGNORE
  assert mock_handle_failure.call_args.args[4] == mock_handle_failure.call_args.args[1]

  # 9. Cross-nodeset exclusive job via resume_nodes(): create_placements() splits into single-nodeset
  #    chunks, so resume_mig_nodes is invoked once per nodeset (blocked -> IGNORE, healthy -> resumes)
  mock_execute.reset_mock()
  mock_handle_failure.reset_mock()
  mock_compute = unittest.mock.MagicMock()
  mock_compute_prop.return_value = mock_compute
  mock_compute.reservations().get().execute.return_value = {"deploymentType": "DENSE"}
  mock_compute.regionInstanceGroupManagers().listManagedInstances().execute.return_value = {
      "managedInstances": []
  }
  mock_execute.return_value = {"status": "DONE"}
  cfg_multi = _make_cfg({
      "ok": TstNodeset(
          nodeset_name="ok",
          region="us-central1",
          node_count_static=2,
          provisioning_engine="MIG",
      )
  })
  lkp_cross = util.Lookup(cfg_multi)
  excl_resume_data = resume.ResumeData(
      jobs=[resume.ResumeJobData(job_id=77, partition="p", nodes_alloc=["c-n-0", "c-ok-0"])]
  )
  with (
      unittest.mock.patch("resume.lookup", return_value=lkp_cross),
      unittest.mock.patch("resume.resume_mig_nodes", wraps=resume.resume_mig_nodes) as spy_mig,
      unittest.mock.patch.object(util.Lookup, "instance", return_value=None),
      unittest.mock.patch.object(util.Lookup, "is_provisioning_flex_node", return_value=False),
      unittest.mock.patch.object(util.Lookup, "is_tpu_node", return_value=False),
  ):
    resume.resume_nodes(["c-n-0", "c-ok-0"], resume_data=excl_resume_data)
  assert spy_mig.call_count == 2
  dispatched = {(tuple(c.args[0]), c.args[1]) for c in spy_mig.call_args_list}
  assert dispatched == {(("c-n-0",), 77), (("c-ok-0",), 77)}
  mock_handle_failure.assert_called_once()
  assert mock_handle_failure.call_args.args[0] == ["c-n-0"]
  assert mock_handle_failure.call_args.args[1].startswith(util.MIG_UNSUPPORTED_RESERVATION_PREFIX)
  assert mock_handle_failure.call_args.args[3] == error_handler.Action.IGNORE
  mock_compute.regionInstanceGroupManagers().createInstances.assert_called_once()
  assert mock_compute.regionInstanceGroupManagers().createInstances.call_args.kwargs["body"]["instances"] == [
      {"name": "c-ok-0", "preservedState": {"metadata": {"slurm_job_id": "77"}}}
  ]

  # 10. Dormant (upcoming) CALENDAR reservation on explicit MIG fails fast immediately via resume_nodes
  #     while BULK_INSERT still treats it as dormant ("Reservation is not active")
  mock_execute.reset_mock()
  mock_handle_failure.reset_mock()
  mock_compute = unittest.mock.MagicMock()
  mock_compute_prop.return_value = mock_compute
  mock_compute.reservations().get().execute.return_value = {
      "reservationMode": "CALENDAR",
      "specificReservation": {"assuredCount": 0},
      "deleteAtTime": "2099-01-01T00:00:00Z",
  }
  cfg_dormant = _make_cfg({
      "bi": TstNodeset(
          nodeset_name="bi",
          region="us-central1",
          node_count_static=2,
          provisioning_engine="BULK_INSERT",
          reservation_name=res_path,
          zone_policy_allow=["us-central1-a"],
      ),
      "tp": TstNodeset(
          nodeset_name="tp",
          region="us-central1",
          node_count_static=4,
          provisioning_engine="MIG",
          reservation_name=res_path,
          zone_policy_allow=["us-central1-a"],
      ),
  })
  lkp_dormant = util.Lookup(cfg_dormant)
  with (
      unittest.mock.patch("resume.lookup", return_value=lkp_dormant),
      unittest.mock.patch("resume.down_nodes_notify_jobs") as mock_down_notify,
      unittest.mock.patch.object(util.Lookup, "instance", return_value=None),
      unittest.mock.patch.object(util.Lookup, "is_provisioning_flex_node", return_value=False),
      unittest.mock.patch.object(
          util.Lookup, "is_tpu_node", side_effect=lambda name: name.startswith("c-tp-")
      ),
  ):
    resume.resume_nodes(["c-n-0", "c-bi-0", "c-tp-0"], resume_data=None)
  mock_down_notify.assert_called_once_with(
      ["c-bi-0", "c-tp-0"], "Reservation is not active, nodes cannot be resumed", None
  )
  mock_handle_failure.assert_called_once()
  assert mock_handle_failure.call_args.args[0] == ["c-n-0"]
  assert mock_handle_failure.call_args.args[3] == error_handler.Action.IGNORE
  assert "CALENDAR mode requires RESERVATION_BOUND" in mock_handle_failure.call_args.args[1]


@unittest.mock.patch("resume.ensure_execute")
@unittest.mock.patch.object(util.Lookup, "compute", new_callable=unittest.mock.PropertyMock)
def test_resume_mig_nodes_skips_template_patch_when_proactive(
    mock_compute_prop, mock_execute, caplog
):
  """Refuse drift template patch if a live MIG's updatePolicy.type was mutated to PROACTIVE,
  while continuing to patch normally when updatePolicy.type is OPPORTUNISTIC."""
  cfg = TstCfg(
      slurm_cluster_name="c",
      project="p",
      provisioning_engine="MIG",
      nodeset={
          "n": TstNodeset(
              nodeset_name="n",
              region="us-central1",
              node_count_static=2,
              provisioning_engine="MIG",
              instance_template="projects/p/global/instanceTemplates/tpl-new",
          )
      },
  )

  # 1. PROACTIVE updatePolicy -> log error and skip patch(), still createInstances
  mock_compute = unittest.mock.MagicMock()
  mock_compute_prop.return_value = mock_compute
  mock_compute.regionInstanceGroupManagers().get().execute.return_value = {
      "updatePolicy": {"type": "PROACTIVE"},
      "versions": [{"instanceTemplate": "projects/p/global/instanceTemplates/tpl-old"}],
  }
  mock_compute.regionInstanceGroupManagers().listManagedInstances().execute.return_value = {
      "managedInstances": []
  }
  mock_execute.return_value = {"status": "DONE"}

  with caplog.at_level("ERROR"), unittest.mock.patch.object(util.Lookup, "instance", return_value=None):
    resume.resume_mig_nodes(["c-n-0"], excl_job_id=None, lkp=util.Lookup(cfg))

  mock_compute.regionInstanceGroupManagers().patch.assert_not_called()
  mock_compute.regionInstanceGroupManagers().createInstances.assert_called_once()
  assert any("PROACTIVE" in rec.message and "skipping template patch" in rec.message for rec in caplog.records)

  # 1b. PROACTIVE updatePolicy with NO drift -> logs misconfiguration without claiming skipped patch
  caplog.clear()
  mock_compute = unittest.mock.MagicMock()
  mock_compute_prop.return_value = mock_compute
  mock_compute.regionInstanceGroupManagers().get().execute.return_value = {
      "updatePolicy": {"type": "PROACTIVE"},
      "versions": [{"instanceTemplate": "projects/p/global/instanceTemplates/tpl-new"}],
  }
  mock_compute.regionInstanceGroupManagers().listManagedInstances().execute.return_value = {
      "managedInstances": []
  }
  mock_execute.return_value = {"status": "DONE"}

  with caplog.at_level("ERROR"), unittest.mock.patch.object(util.Lookup, "instance", return_value=None):
    resume.resume_mig_nodes(["c-n-0"], excl_job_id=None, lkp=util.Lookup(cfg))

  mock_compute.regionInstanceGroupManagers().patch.assert_not_called()
  mock_compute.regionInstanceGroupManagers().createInstances.assert_called_once()
  assert any(
      "PROACTIVE" in rec.message and "set updatePolicy.type back to 'OPPORTUNISTIC'" in rec.message
      for rec in caplog.records
  )

  # 2. OPPORTUNISTIC updatePolicy -> template drift patch() executes normally
  caplog.clear()
  mock_compute = unittest.mock.MagicMock()
  mock_compute_prop.return_value = mock_compute
  mock_compute.regionInstanceGroupManagers().get().execute.return_value = {
      "updatePolicy": {"type": "OPPORTUNISTIC"},
      "versions": [{"instanceTemplate": "projects/p/global/instanceTemplates/tpl-old"}],
  }
  mock_compute.regionInstanceGroupManagers().listManagedInstances().execute.return_value = {
      "managedInstances": []
  }
  mock_execute.return_value = {"status": "DONE"}

  with unittest.mock.patch.object(util.Lookup, "instance", return_value=None):
    resume.resume_mig_nodes(["c-n-0"], excl_job_id=None, lkp=util.Lookup(cfg))

  mock_compute.regionInstanceGroupManagers().patch.assert_called_once()
  mock_compute.regionInstanceGroupManagers().createInstances.assert_called_once()


@unittest.mock.patch("resume.log_api_request")
@unittest.mock.patch("resume.lookup")
def test_create_placement_request_sets_request_id(mock_lookup, mock_log):
  resume.create_placement_request("pg-0", "us-central1", None, None)
  kwargs = mock_lookup().compute.resourcePolicies().insert.call_args.kwargs
  # a requestId lets GCE ignore the duplicate if ensure_execute sends the request again
  assert str(uuid.UUID(kwargs["requestId"])) == kwargs["requestId"]


def test_group_nodes_bulk_batches_single_node_array_jobs_and_preserves_multinode_atomic():
    """Single-node jobs on non-exclusive BulkInsert partitions coalesce per nodeset without
    allocating shared placement policies, while multi-node and unknown-partition jobs stay per-job."""
    cfg = TstCfg(
        slurm_cluster_name="c",
        nodeset={
            "n": TstNodeset(
                nodeset_name="n",
                region="us-central1",
                enable_placement=True,
                node_count_dynamic_max=3000,
                instance_template="projects/p/global/instanceTemplates/tpl-cpu",
            ),
            "m": TstNodeset(
                nodeset_name="m",
                region="us-east4",
                enable_placement=True,
                node_count_dynamic_max=100,
                instance_template="projects/p/global/instanceTemplates/tpl-cpu",
            ),
        },
        partitions={
            "compute": TstPartition(
                partition_name="compute",
                partition_nodeset=["n", "m"],
                enable_job_exclusive=False,
            )
        },
    )
    lkp = util.Lookup(cfg)
    lkp.template_info = unittest.mock.Mock(
        return_value=unittest.mock.Mock(
            machine_type=unittest.mock.Mock(
                name="c2d-standard-2", family="c2d", guest_cpus=2, memory_mb=8192, accelerators=[]
            ),
            gpu=None,
        )
    )

    array_jobs = [
        ResumeJobData(job_id=100 + i, partition="compute", nodes_alloc=[f"c-n-{i}"])
        for i in range(5)
    ] + [
        ResumeJobData(job_id=200 + i, partition="compute", nodes_alloc=[f"c-m-{i}"])
        for i in range(2)
    ]
    multinode_job = ResumeJobData(
        job_id=999, partition="compute", nodes_alloc=["c-n-10", "c-n-11"]
    )
    unmanaged_part_job = ResumeJobData(
        job_id=1000, partition="extra_custom", nodes_alloc=["c-n-12"]
    )
    resume_nodes = [f"c-n-{i}" for i in range(5)] + ["c-m-0", "c-m-1", "c-n-10", "c-n-11", "c-n-12"]

    with unittest.mock.patch("resume.valid_placement_node", return_value=True), \
         unittest.mock.patch("resume.create_placement_request") as mock_place_req, \
         unittest.mock.patch("resume.ensure_execute", return_value={"name": "op-pg"}), \
         unittest.mock.patch("resume.wait_for_operation", return_value={"name": "op-pg"}):
        mock_place_req.return_value = unittest.mock.MagicMock()
        got = resume.group_nodes_bulk(
            resume_nodes, ResumeData(jobs=array_jobs + [multinode_job, unmanaged_part_job]), lkp
        )

    # Only the 2-node job (999) creates a placement policy; coalesced 1-node array jobs do not.
    assert mock_place_req.call_count == 1
    assert mock_place_req.call_args.args[0] == "c-slurmgcp-managed-n-999-0"

    assert got == {
        "c-n:0": BulkChunk(
            nodes=["c-n-0", "c-n-1", "c-n-2", "c-n-3", "c-n-4"],
            prefix="c-n",
            chunk_idx=0,
            excl_job_id=None,
            placement_group=None,
            is_job_request=False,
        ),
        "c-m:0": BulkChunk(
            nodes=["c-m-0", "c-m-1"],
            prefix="c-m",
            chunk_idx=0,
            excl_job_id=None,
            placement_group=None,
            is_job_request=False,
        ),
        "c-n:job999:c-slurmgcp-managed-n-999-0:0": BulkChunk(
            nodes=["c-n-10", "c-n-11"],
            prefix="c-n",
            chunk_idx=0,
            excl_job_id=999,
            placement_group="c-slurmgcp-managed-n-999-0",
            is_job_request=True,
        ),
        "c-n:job1000:0": BulkChunk(
            nodes=["c-n-12"],
            prefix="c-n",
            chunk_idx=0,
            excl_job_id=1000,
            placement_group=None,
            is_job_request=True,
        ),
    }


def test_group_nodes_bulk_merges_coalesced_single_nodes_into_existing_jobless_group():
    """One jobless node plus a coalesced single-node job on the same nodeset merge into
    a single chunk instead of colliding on chunk name 'prefix:0'."""
    cfg = TstCfg(
        slurm_cluster_name="c",
        nodeset={
            "n": TstNodeset(
                nodeset_name="n",
                enable_placement=False,
                node_count_dynamic_max=10,
            ),
        },
        partitions={
            "compute": TstPartition(
                partition_name="compute",
                partition_nodeset=["n"],
                enable_job_exclusive=False,
            )
        },
    )
    lkp = util.Lookup(cfg)
    jobs = [ResumeJobData(job_id=101, partition="compute", nodes_alloc=["c-n-1"])]
    got = resume.group_nodes_bulk(["c-n-0", "c-n-1"], ResumeData(jobs=jobs), lkp)
    assert got == {
        "c-n:0": BulkChunk(
            nodes=["c-n-0", "c-n-1"],
            prefix="c-n",
            chunk_idx=0,
            excl_job_id=None,
            placement_group=None,
            is_job_request=False,
        )
    }


def test_group_nodes_bulk_keeps_coalesced_single_nodes_out_of_jobless_placement_group():
    """With enable_placement=True the jobless node gets a placement group; a coalesced
    single-node job on the same nodeset must stay in its own chunk without one."""
    cfg = TstCfg(
        slurm_cluster_name="c",
        nodeset={
            "n": TstNodeset(
                nodeset_name="n",
                region="us-central1",
                enable_placement=True,
                node_count_dynamic_max=10,
                instance_template="projects/p/global/instanceTemplates/tpl-cpu",
            ),
        },
        partitions={
            "compute": TstPartition(
                partition_name="compute",
                partition_nodeset=["n"],
                enable_job_exclusive=False,
            )
        },
    )
    lkp = util.Lookup(cfg)
    lkp.template_info = unittest.mock.Mock(
        return_value=unittest.mock.Mock(
            machine_type=unittest.mock.Mock(
                name="c2d-standard-2", family="c2d", guest_cpus=2, memory_mb=8192, accelerators=[]
            ),
            gpu=None,
        )
    )
    jobs = [ResumeJobData(job_id=101, partition="compute", nodes_alloc=["c-n-1"])]

    with unittest.mock.patch("resume.valid_placement_node", return_value=True), \
         unittest.mock.patch("resume.create_placement_request") as mock_place_req, \
         unittest.mock.patch("resume.ensure_execute", return_value={"name": "op-pg"}), \
         unittest.mock.patch("resume.wait_for_operation", return_value={"name": "op-pg"}):
        got = resume.group_nodes_bulk(["c-n-0", "c-n-1"], ResumeData(jobs=jobs), lkp)

    by_node = {node: chunk for chunk in got.values() for node in chunk.nodes}
    assert by_node["c-n-0"].nodes == ["c-n-0"]
    assert by_node["c-n-0"].placement_group == "c-slurmgcp-managed-n-0-0"
    assert by_node["c-n-1"].nodes == ["c-n-1"]
    assert by_node["c-n-1"].placement_group is None
    assert [c.args[0] for c in mock_place_req.call_args_list] == ["c-slurmgcp-managed-n-0-0"]


@pytest.mark.parametrize(
    "guard_kind",
    ["exclusive_part", "mig", "tpu", "flex", "accelerator_topology", "dws_job_duration"],
)
def test_group_nodes_bulk_exclusive_guards_prevent_coalescing(guard_kind):
    """Single-node jobs stay per-job when partition is exclusive or nodeset uses
    MIG, TPU, flex, accelerator_topology, or DWS use_job_duration."""
    ns = TstNodeset(
        nodeset_name="n",
        enable_placement=False,
        node_count_dynamic_max=10,
        accelerator_topology="2x2" if guard_kind == "accelerator_topology" else "",
        dws_flex=(
            util.NSDict(enabled=True, use_bulk_insert=True, use_job_duration=True)
            if guard_kind == "dws_job_duration"
            else None
        ),
    )
    cfg = TstCfg(
        slurm_cluster_name="c",
        nodeset={"n": ns},
        partitions={
            "compute": TstPartition(
                partition_name="compute",
                partition_nodeset=["n"],
                enable_job_exclusive=(guard_kind == "exclusive_part"),
            )
        },
    )
    lkp = util.Lookup(cfg)
    job = ResumeJobData(job_id=77, partition="compute", nodes_alloc=["c-n-0"])

    with unittest.mock.patch.object(lkp, "is_node_mig", return_value=(guard_kind == "mig")), \
         unittest.mock.patch.object(lkp, "is_tpu_node", return_value=(guard_kind == "tpu")), \
         unittest.mock.patch.object(lkp, "is_flex_node", return_value=(guard_kind == "flex")):
        got = resume.group_nodes_bulk(["c-n-0"], ResumeData(jobs=[job]), lkp)

    assert "c-n:job77:0" in got
    assert got["c-n:job77:0"].excl_job_id == 77
    assert got["c-n:job77:0"].is_job_request is True


@pytest.mark.parametrize("use_bulk_insert,expected", [(True, False), (False, True)])
def test_requires_exclusive_job_group_coalesces_dws_flex_without_job_duration(use_bulk_insert, expected):
    """A single-node job on a DWS Flex nodeset is coalesced only when use_bulk_insert is on
    and use_job_duration is off."""
    ns = TstNodeset(
        nodeset_name="n",
        dws_flex=util.NSDict(enabled=True, use_bulk_insert=use_bulk_insert, use_job_duration=False),
    )
    cfg = TstCfg(
        slurm_cluster_name="c",
        nodeset={"n": ns},
        partitions={"compute": TstPartition(partition_name="compute", partition_nodeset=["n"])},
    )
    lkp = util.Lookup(cfg)
    job = ResumeJobData(job_id=77, partition="compute", nodes_alloc=["c-n-0"])

    assert resume._requires_exclusive_job_group(job, lkp) is expected


def test_handle_resume_failure_batches_multi_task_array_backoff_via_squeue():
    """Verifies handle_resume_failure queries comma-separated job IDs via squeue --jobs --json
    (scontrol show job takes a single job id) and assigns identical StartTime backoff across array tasks."""
    cfg = TstCfg(slurm_cluster_name="c", slurm_bin_dir="/usr/local/bin")
    lkp = util.Lookup(cfg)
    resume_data = ResumeData(
        jobs=[
            ResumeJobData(job_id=18579, partition="compute", nodes_alloc=["c-n-0"]),
            ResumeJobData(job_id=18586, partition="compute", nodes_alloc=["c-n-1"]),
        ]
    )
    squeue_payload = json.dumps({
        "jobs": [
            {
                "job_id": 18579,
                "job_state": ["PENDING"],
                "array_job_id": {"set": True, "infinite": False, "number": 18439},
                "het_job_id": {"set": True, "infinite": False, "number": 0},
            },
            {
                "job_id": 18586,
                "job_state": ["PENDING"],
                "array_job_id": {"set": True, "infinite": False, "number": 18439},
                "het_job_id": {"set": True, "infinite": False, "number": 0},
            },
        ]
    })

    def fake_run(cmd, **kwargs):
        res = unittest.mock.MagicMock()
        res.returncode = 0
        res.stdout = squeue_payload if "squeue --jobs=" in cmd else ""
        res.stderr = ""
        return res

    with unittest.mock.patch("resume.lookup", return_value=lkp), \
         unittest.mock.patch("resume.run", side_effect=fake_run) as mock_run:
        resume.handle_resume_failure(
            ["c-n-0", "c-n-1"],
            "ZONE_RESOURCE_POOL_EXHAUSTED",
            resume_data,
            error_handler.Action.REQUEUE,
            "Stockout in zone",
        )

    cmds = [c.args[0] for c in mock_run.call_args_list]
    assert any("/usr/local/bin/squeue --jobs=18579,18586 --json" in c for c in cmds)
    assert not any("scontrol show job" in c for c in cmds)
    # one admin-comment update for both jobs, not one per job
    comment_cmds = [c for c in cmds if "admincomment=" in c]
    assert len(comment_cmds) == 1
    assert "update jobid=18579,18586 admincomment=" in comment_cmds[0]
    backoff_cmds = [c for c in cmds if "StartTime=" in c]
    assert len(backoff_cmds) == 1
    assert "JobId=18579,18586 StartTime=" in backoff_cmds[0]


def test_handle_resume_failure_filters_expanded_array_siblings():
    """When squeue --jobs expands unallocated sibling tasks while another target job is still
    CONFIGURING, handle_resume_failure ignores siblings and keeps polling until all targets are PENDING."""
    cfg = TstCfg(slurm_cluster_name="c", slurm_bin_dir="/usr/local/bin")
    lkp = util.Lookup(cfg)
    resume_data = ResumeData(
        jobs=[
            ResumeJobData(job_id=18948, partition="compute", nodes_alloc=["c-n-0"]),
            ResumeJobData(job_id=19000, partition="compute", nodes_alloc=["c-n-1"]),
        ]
    )
    # Poll 1: 18948 and expanded sibling 18949 are PENDING, while target 19000 is still CONFIGURING.
    # Without target_job_ids filtering, pending_jobs reaches len 2 on poll 1 and skips 19000.
    poll_1 = json.dumps({
        "jobs": [
            {
                "job_id": 18948,
                "job_state": ["PENDING"],
                "array_job_id": {"set": True, "infinite": False, "number": 18948},
                "het_job_id": {"set": True, "infinite": False, "number": 0},
            },
            {
                "job_id": 18949,
                "job_state": ["PENDING"],
                "array_job_id": {"set": True, "infinite": False, "number": 18948},
                "het_job_id": {"set": True, "infinite": False, "number": 0},
            },
            {
                "job_id": 19000,
                "job_state": ["CONFIGURING"],
                "array_job_id": {"set": False, "infinite": False, "number": 0},
                "het_job_id": {"set": True, "infinite": False, "number": 0},
            },
        ]
    })
    poll_2 = json.dumps({
        "jobs": [
            {
                "job_id": 19000,
                "job_state": ["PENDING"],
                "array_job_id": {"set": False, "infinite": False, "number": 0},
                "het_job_id": {"set": True, "infinite": False, "number": 0},
            },
        ]
    })
    squeue_calls = 0

    def fake_run(cmd, **kwargs):
        nonlocal squeue_calls
        res = unittest.mock.MagicMock()
        res.returncode = 0
        res.stderr = ""
        if "squeue --jobs=" in cmd:
            squeue_calls += 1
            res.stdout = poll_1 if squeue_calls == 1 else poll_2
        else:
            res.stdout = ""
        return res

    with unittest.mock.patch("resume.lookup", return_value=lkp), \
         unittest.mock.patch("resume.run", side_effect=fake_run) as mock_run, \
         unittest.mock.patch("resume.time.sleep"):
        resume.handle_resume_failure(
            ["c-n-0", "c-n-1"],
            "ZONE_RESOURCE_POOL_EXHAUSTED",
            resume_data,
            error_handler.Action.REQUEUE,
            "Stockout in zone",
        )

    assert squeue_calls == 2
    backoff_cmds = [c.args[0] for c in mock_run.call_args_list if "StartTime=" in c.args[0]]
    assert len(backoff_cmds) == 2
    assert any("JobId=18948 " in c for c in backoff_cmds)
    assert any("JobId=19000 " in c for c in backoff_cmds)
    assert not any("18949" in c for c in backoff_cmds)


def test_handle_resume_failure_splits_job_updates_into_batches():
    """Job ids are passed to scontrol in batches of JOB_BATCH_SIZE."""
    lkp = util.Lookup(TstCfg(slurm_cluster_name="c", slurm_bin_dir="/usr/local/bin"))
    nodes = ["c-n-0", "c-n-1", "c-n-2"]
    resume_data = ResumeData(
        jobs=[ResumeJobData(job_id=10 + i, partition="compute", nodes_alloc=[n]) for i, n in enumerate(nodes)]
    )

    with unittest.mock.patch("resume.lookup", return_value=lkp), \
         unittest.mock.patch("resume.run") as mock_run, \
         unittest.mock.patch.object(resume, "JOB_BATCH_SIZE", 2):
        resume.handle_resume_failure(nodes, "bad template", resume_data, error_handler.Action.IGNORE, "bad template")

    comment_cmds = [c.args[0] for c in mock_run.call_args_list if "admincomment=" in c.args[0]]
    assert len(comment_cmds) == 2
    assert "update jobid=10,11 admincomment=" in comment_cmds[0]
    assert "update jobid=12 admincomment=" in comment_cmds[1]


def _make_bulk_op(errors: list[tuple[str, str]], target: int, created: int, deleted: int = 0) -> dict:
    """A DONE bulkInsert operation with the given (code, message) errors and VM counts."""
    return {
        "name": "op-bulk-1",
        "operationType": "bulkInsert",
        "status": "DONE",
        "operationGroupId": "gid-1",
        "error": {"errors": [{"code": code, "message": msg} for code, msg in errors]},
        "instancesBulkInsertOperationMetadata": {
            "perLocationStatus": {
                "zones/us-central1-a": {
                    "targetVmCount": target,
                    "createdVmCount": created,
                    "deletedVmCount": deleted,
                }
            }
        },
    }


def _make_failed_insert(node: str, code: str, msg: str) -> dict:
    """The failed insert operation of one VM of a bulkInsert."""
    return {
        "name": f"op-ins-{node}",
        "targetLink": f"https://www.googleapis.com/compute/v1/projects/p/zones/us-central1-a/instances/{node}",
        "error": {"errors": [{"code": code, "message": msg}]},
    }


def test_handle_bulk_insert_op_real_gce_rollback_payload_requeues_rolled_back_nodes():
    """Payload shape of a GCE bulkInsert rollback: createdVmCount == deletedVmCount == 7
    with RESOURCE_ALREADY_EXISTS on node -7 must immediately REQUEUE rolled-back nodes 0..6."""
    exists_msg = "The resource 'projects/p/zones/us-central1-a/instances/c-n-7' already exists"
    op = _make_bulk_op(
        [
            ("VM_MIN_COUNT_NOT_REACHED", "Requested minimum count of 8 VMs could not be created."),
            ("RESOURCE_ALREADY_EXISTS", exists_msg),
        ],
        target=8,
        created=7,
        deleted=7,
    )
    zonal_failed = [_make_failed_insert("c-n-7", "RESOURCE_ALREADY_EXISTS", exists_msg)]
    nodes = [f"c-n-{i}" for i in range(8)]
    resume_data = ResumeData(jobs=[ResumeJobData(job_id=1, partition="debug", nodes_alloc=nodes)])

    with unittest.mock.patch("resume._get_failed_instance_inserts", return_value=zonal_failed), \
         unittest.mock.patch("resume.util.lookup"), \
         unittest.mock.patch("resume.handle_resume_failure") as mock_fail:
        resume._handle_bulk_insert_op(op, nodes, resume_data)

    mock_fail.assert_called_once()
    assert mock_fail.call_args.args[0] == [f"c-n-{i}" for i in range(7)]
    assert mock_fail.call_args.args[2] == resume_data
    assert mock_fail.call_args.args[3] == error_handler.Action.REQUEUE

    # When the per-VM operations cannot be listed, or do not show the node that already has
    # a VM, no node is touched.
    for listing in (
        unittest.mock.Mock(side_effect=RuntimeError("HTTP 403")),
        unittest.mock.Mock(return_value=[]),
    ):
        with unittest.mock.patch("resume._get_failed_instance_inserts", listing), \
             unittest.mock.patch("resume.util.lookup"), \
             unittest.mock.patch("resume.handle_resume_failure") as mock_fail:
            resume._handle_bulk_insert_op(op, nodes, resume_data)

        mock_fail.assert_not_called()


def test_handle_bulk_insert_op_without_per_vm_operations_handles_all_nodes():
    """A bulkInsert that fails before any VM insert starts has no per-VM operations,
    so all its nodes are handled with the error of the bulkInsert itself."""
    op = _make_bulk_op([("QUOTA_EXCEEDED", "Quota 'CPUS' exceeded.")], target=2, created=0)
    nodes = ["c-n-0", "c-n-1"]

    with unittest.mock.patch("resume._get_failed_instance_inserts", return_value=[]), \
         unittest.mock.patch("resume.util.lookup"), \
         unittest.mock.patch("resume.handle_resume_failure") as mock_fail:
        resume._handle_bulk_insert_op(op, nodes, None)

    mock_fail.assert_called_once_with(
        nodes,
        "GCP Error: QUOTA_EXCEEDED: Quota 'CPUS' exceeded.",
        None,
        error_handler.Action.REQUEUE,
        "GCP Quota Exceeded: QUOTA_EXCEEDED: Quota 'CPUS' exceeded.",
    )


def test_handle_bulk_insert_op_partial_failure_preserves_surviving_vms():
    """With minCount=1 and a partial failure (surviving > 0), only the failed node is
    handled; created VMs must not be powered down."""
    op = _make_bulk_op([("ZONE_RESOURCE_POOL_EXHAUSTED", "partial stockout")], target=4, created=3)
    zonal_failed = [_make_failed_insert("c-n-3", "ZONE_RESOURCE_POOL_EXHAUSTED", "no stock")]
    nodes = ["c-n-0", "c-n-1", "c-n-2", "c-n-3"]
    resume_data = ResumeData(
        jobs=[ResumeJobData(job_id=10 + i, partition="compute", nodes_alloc=[nodes[i]]) for i in range(4)]
    )

    with unittest.mock.patch("resume._get_failed_instance_inserts", return_value=zonal_failed), \
         unittest.mock.patch("resume.util.lookup"), \
         unittest.mock.patch("resume.handle_resume_failure") as mock_fail:
        resume._handle_bulk_insert_op(op, nodes, resume_data)

    mock_fail.assert_called_once()
    assert mock_fail.call_args.args[0] == ["c-n-3"]


@pytest.mark.parametrize(
    "child_code,child_msg,expected_action,expected_comment",
    [
        (
            "ZONE_RESOURCE_POOL_EXHAUSTED",
            "zone out of stock",
            error_handler.Action.REQUEUE,
            "GCP Capacity Exhausted: ZONE_RESOURCE_POOL_EXHAUSTED: zone out of stock",
        ),
        (
            "INVALID_FIELD_VALUE",
            "invalid template field",
            error_handler.Action.IGNORE,
            "GCP Error [INVALID_FIELD_VALUE]: INVALID_FIELD_VALUE: invalid template field",
        ),
    ],
)
def test_handle_bulk_insert_op_vm_min_count_rollback_preserves_root_cause_and_skips_duplicate_job(
    child_code, child_msg, expected_action, expected_comment
):
    """The rolled-back nodes get the action, comment and message of the child error that caused
    the rollback (including a permanent IGNORE), and only the jobs that are not handled yet."""
    op = _make_bulk_op(
        [("VM_MIN_COUNT_NOT_REACHED", "Requested minimum count of 4 VMs could not be created.")],
        target=4,
        created=3,
        deleted=3,
    )
    zonal_failed = [_make_failed_insert("c-n-2", child_code, child_msg)]
    nodes = ["c-n-0", "c-n-1", "c-n-2", "c-n-3"]
    failed_job = ResumeJobData(job_id=42, partition="compute", nodes_alloc=["c-n-2"])
    rolled_back_job = ResumeJobData(job_id=43, partition="compute", nodes_alloc=["c-n-0", "c-n-1", "c-n-3"])
    resume_data = ResumeData(jobs=[failed_job, rolled_back_job])

    with unittest.mock.patch("resume._get_failed_instance_inserts", return_value=zonal_failed), \
         unittest.mock.patch("resume.util.lookup"), \
         unittest.mock.patch("resume.handle_resume_failure") as mock_fail:
        resume._handle_bulk_insert_op(op, nodes, resume_data)

    reason = f"GCP Error: {child_code}: {child_msg}"
    assert mock_fail.call_args_list == [
        unittest.mock.call(["c-n-2"], reason, resume_data, expected_action, expected_comment),
        unittest.mock.call(
            ["c-n-0", "c-n-1", "c-n-3"],
            reason,
            ResumeData(jobs=[rolled_back_job]),
            expected_action,
            expected_comment,
        ),
    ]


@pytest.mark.parametrize("first,second", [("stockout", "invalid"), ("invalid", "stockout")])
def test_handle_bulk_insert_op_rollback_mixed_child_errors_prefer_permanent(first, second):
    """With a transient and a permanent child error, the rolled-back nodes get the permanent
    action (IGNORE) and its message whichever child is seen first, so a broken template is not
    requeued in a loop."""
    children = {
        "stockout": ("c-n-1", "ZONE_RESOURCE_POOL_EXHAUSTED", "zone out of stock"),
        "invalid": ("c-n-2", "INVALID_FIELD_VALUE", "invalid template field"),
    }
    op = _make_bulk_op(
        [("VM_MIN_COUNT_NOT_REACHED", "minimum count not reached")], target=4, created=2, deleted=2
    )
    zonal_failed = [_make_failed_insert(*children[name]) for name in (first, second)]
    nodes = ["c-n-0", "c-n-1", "c-n-2", "c-n-3"]

    with unittest.mock.patch("resume._get_failed_instance_inserts", return_value=zonal_failed), \
         unittest.mock.patch("resume.util.lookup"), \
         unittest.mock.patch("resume.handle_resume_failure") as mock_fail:
        resume._handle_bulk_insert_op(op, nodes, None)

    by_nodes = {tuple(c.args[0]): (c.args[3], c.args[1]) for c in mock_fail.call_args_list}
    permanent = (error_handler.Action.IGNORE, "GCP Error: INVALID_FIELD_VALUE: invalid template field")
    assert by_nodes == {
        ("c-n-1",): (
            error_handler.Action.REQUEUE,
            "GCP Error: ZONE_RESOURCE_POOL_EXHAUSTED: zone out of stock",
        ),
        ("c-n-2",): permanent,
        ("c-n-0", "c-n-3"): permanent,
    }


def test_get_failed_zonal_instance_inserts_without_group_id_or_on_list_failure():
    """No operationGroupId means no API call; a failing list call is raised to the caller."""
    cfg = TstCfg(slurm_cluster_name="c", project="proj-1")
    lkp = util.Lookup(cfg)
    mock_compute = unittest.mock.MagicMock()
    mock_zops = mock_compute.zoneOperations.return_value

    with unittest.mock.patch.object(
        util.Lookup, "compute", new_callable=unittest.mock.PropertyMock, return_value=mock_compute
    ), unittest.mock.patch("util.ensure_execute", side_effect=RuntimeError("HTTP 403")) as mock_exec:
        assert resume._get_failed_zonal_instance_inserts({}, "us-central1-f", lkp) == []
        mock_zops.list.assert_not_called()
        mock_exec.assert_not_called()

        with pytest.raises(RuntimeError, match="HTTP 403"):
            resume._get_failed_zonal_instance_inserts({"operationGroupId": "gid-1"}, "us-central1-f", lkp)
        mock_exec.assert_called_once()


def test_get_failed_zonal_instance_inserts_uses_aip160_operation_group_filter():
    cfg = TstCfg(slurm_cluster_name="c", project="proj-1")
    lkp = util.Lookup(cfg)
    mock_compute = unittest.mock.MagicMock()
    mock_zops = mock_compute.zoneOperations.return_value
    mock_zops.list.return_value = unittest.mock.MagicMock()
    mock_zops.list_next.return_value = None

    failed_op = {
        "name": "op-1",
        "operationGroupId": "gid-123",
        "targetLink": "https://www.googleapis.com/compute/v1/projects/proj-1/zones/us-central1-f/instances/c-n-1",
        "error": {"errors": [{"code": "ZONE_RESOURCE_POOL_EXHAUSTED"}]},
    }
    ok_op = {"name": "op-2", "operationGroupId": "gid-123"}

    with unittest.mock.patch.object(
        util.Lookup, "compute", new_callable=unittest.mock.PropertyMock, return_value=mock_compute
    ), unittest.mock.patch("util.ensure_execute", return_value={"items": [failed_op, ok_op]}):
        bulk_op = {
            "operationGroupId": "gid-123",
            "user": "sa@developer.gserviceaccount.com",
            "startTime": "2026-11-05T12:06:28.523-08:00",
            "endTime": "2026-11-05T12:12:07.818-08:00",
        }
        res = resume._get_failed_zonal_instance_inserts(bulk_op, "us-central1-f", lkp)

    assert res == [failed_op]
    called_filter = mock_zops.list.call_args.kwargs["filter"]
    assert " eq " not in called_filter
    assert called_filter == '(operationGroupId = "gid-123") AND (operationType = "insert")'


def test_resume_nodes_parallel_bulk_insert_poll_exception_logs_and_continues(caplog):
    """If polling one bulkInsert operation raises an exception, or handling a completed one does,
    resume_nodes logs the error and still handles the other chunks without powering down nodes."""
    cfg = TstCfg(
        slurm_cluster_name="c",
        nodeset={
            name: TstNodeset(nodeset_name=name, enable_placement=False, node_count_dynamic_max=2)
            for name in ("n1", "n2", "n3")
        },
        partitions={
            "compute": TstPartition(partition_name="compute", partition_nodeset=["n1", "n2", "n3"]),
        },
    )
    lkp = util.Lookup(cfg)

    def fake_wait(op):
        if op["name"] == "op-1":
            raise TimeoutError("poll timeout")
        return {
            "name": op["name"],
            "operationType": "bulkInsert",
            "status": "DONE",
            "operationGroupId": op["operationGroupId"],
            "instancesBulkInsertOperationMetadata": {
                "perLocationStatus": {"zones/us-central1-a": {"createdVmCount": 1}}
            },
        }

    ops_by_req = {f"req-{i}": {"name": f"op-{i}", "operationGroupId": f"gid-{i}"} for i in (1, 2, 3)}

    with unittest.mock.patch("resume.lookup", return_value=lkp), \
         unittest.mock.patch("resume.create_instances_request", side_effect=list(ops_by_req)), \
         unittest.mock.patch("resume.ensure_execute", side_effect=lambda req: ops_by_req[req]), \
         unittest.mock.patch("resume.wait_for_operation", side_effect=fake_wait), \
         unittest.mock.patch("resume.handle_resume_failure") as mock_fail, \
         unittest.mock.patch(
             "resume._handle_bulk_insert_op", side_effect=[RuntimeError("boom"), None]
         ) as mock_handle_op:
        resume.resume_nodes(["c-n1-0", "c-n2-0", "c-n3-0"], ResumeData(jobs=[]))

    mock_fail.assert_not_called()
    assert "Failed waiting on bulkInsert operation" in caplog.text
    assert "name=op-1" in caplog.text
    assert "operationGroupId=gid-1" in caplog.text
    assert "Unexpected error handling bulkInsert operation" in caplog.text
    assert [c.args[1] for c in mock_handle_op.call_args_list] == [["c-n2-0"], ["c-n3-0"]]


def test_resume_nodes_propagates_http_error_details_reason_to_classifier():
    """HTTP bulkInsert exceptions carrying structured error_details reasons pass them to
    classify_gcp_error so camelCase reasons (e.g. rateLimitExceeded) requeue."""
    cfg = TstCfg(
        slurm_cluster_name="c",
        nodeset={"n1": TstNodeset(nodeset_name="n1", enable_placement=False, node_count_dynamic_max=2)},
        partitions={"compute": TstPartition(partition_name="compute", partition_nodeset=["n1"])},
    )
    lkp = util.Lookup(cfg)

    # The message alone ("Too many requests") is not a known code; only the reason is.
    err = HttpError(
        httplib2.Response({"status": "403", "content-type": "application/json"}),
        b'{"error": {"code": 403, "message": "Too many requests", '
        b'"errors": [{"reason": "rateLimitExceeded", "message": "Too many requests"}]}}',
    )

    with unittest.mock.patch("resume.lookup", return_value=lkp), \
         unittest.mock.patch("resume.create_instances_request", return_value="req-1"), \
         unittest.mock.patch("resume.ensure_execute", side_effect=err), \
         unittest.mock.patch("resume.handle_resume_failure") as mock_fail:
        resume.resume_nodes(["c-n1-0"], ResumeData(jobs=[]))

    mock_fail.assert_called_once()
    assert mock_fail.call_args.args[0] == ["c-n1-0"]
    assert mock_fail.call_args.args[1] == "GCP Error: rateLimitExceeded: Too many requests"
    assert mock_fail.call_args.args[3] == error_handler.Action.REQUEUE
    assert mock_fail.call_args.args[4] == "GCP Rate Limit Exceeded: Too many requests"


def test_create_instances_request_coerces_target_shape_for_placement():
    """Compact placement policies in regional bulkInsert coerce targetShape to ANY_SINGLE_ZONE,
    while non-placement, plain future reservation, and user resourcePolicies preserve ANY."""
    cfg = TstCfg(
        slurm_cluster_name="c",
        project="testproj",
        nodeset={
            "n": cast(
                Any,
                util.NSDict(
                    nodeset_name="n",
                    region="us-central1",
                    subnetwork="projects/testproj/regions/us-central1/subnetworks/default",
                    zone_policy_allow=["us-central1-a", "us-central1-b"],
                    zone_target_shape="ANY",
                    enable_placement=True,
                    dws_flex=util.NSDict(enabled=False, use_bulk_insert=False),
                    instance_template="projects/testproj/global/instanceTemplates/tpl-1",
                ),
            ),
        },
    )
    lkp = util.Lookup(cfg)
    lkp.template_info = unittest.mock.Mock(return_value=util.NSDict(disks=[]))
    mock_compute = unittest.mock.MagicMock()

    with unittest.mock.patch("resume.lookup", return_value=lkp), \
         unittest.mock.patch.object(util.Lookup, "compute", new_callable=unittest.mock.PropertyMock, return_value=mock_compute), \
         unittest.mock.patch("resume.log_api_request"), \
         unittest.mock.patch.object(resume.log, "info") as mock_info:
        resume.create_instances_request(
            ["c-n-0", "c-n-1"],
            placement_group="projects/testproj/regions/us-central1/resourcePolicies/pg-1",
            excl_job_id=42,
            is_job_request=True,
        )
        pg_body = mock_compute.regionInstances().bulkInsert.call_args.kwargs["body"]
        assert pg_body["locationPolicy"]["targetShape"] == "ANY_SINGLE_ZONE"
        # the replaced value is logged once, and only when it was replaced
        shape_logs = [c.args[0] for c in mock_info.call_args_list if "targetShape" in c.args[0]]
        assert shape_logs == [
            "nodeset n: using targetShape ANY_SINGLE_ZONE instead of ANY, "
            "an attached placement policy needs a single zone"
        ]
        mock_info.reset_mock()

        mock_compute.regionInstances().bulkInsert.reset_mock()
        resume.create_instances_request(
            ["c-n-0", "c-n-1"],
            placement_group=None,
            excl_job_id=None,
            is_job_request=False,
        )
        nopg_body = mock_compute.regionInstances().bulkInsert.call_args.kwargs["body"]
        assert nopg_body["locationPolicy"]["targetShape"] == "ANY"

        # A plain future reservation drops the placement policy, so ANY is preserved.
        plain_res = unittest.mock.Mock(
            bulk_insert_name="projects/testproj/reservations/r1", dense=False, policies=[]
        )
        future_res = unittest.mock.Mock(specific=True, active_reservation=plain_res, calendar=False)
        mock_compute.regionInstances().bulkInsert.reset_mock()
        with unittest.mock.patch.object(lkp, "future_reservation", return_value=future_res):
            resume.create_instances_request(
                ["c-n-0", "c-n-1"],
                placement_group="projects/testproj/regions/us-central1/resourcePolicies/pg-1",
                excl_job_id=42,
                is_job_request=True,
            )
        res_body = mock_compute.regionInstances().bulkInsert.call_args.kwargs["body"]
        assert not res_body["instanceProperties"].get("resourcePolicies")
        assert res_body["locationPolicy"]["targetShape"] == "ANY"

        # User-supplied resourcePolicies without compact placement preserve ANY.
        cfg.nodeset["n"]["instance_properties"] = {  # type: ignore[index]
            "resourcePolicies": ["projects/testproj/regions/us-central1/resourcePolicies/sched-1"]
        }
        mock_compute.regionInstances().bulkInsert.reset_mock()
        resume.create_instances_request(
            ["c-n-0", "c-n-1"],
            placement_group=None,
            excl_job_id=None,
            is_job_request=False,
        )
        user_pol_body = mock_compute.regionInstances().bulkInsert.call_args.kwargs["body"]
        assert user_pol_body["locationPolicy"]["targetShape"] == "ANY"

        # User-supplied resourcePolicies replace the placement policy, so ANY is preserved here too.
        mock_compute.regionInstances().bulkInsert.reset_mock()
        resume.create_instances_request(
            ["c-n-0", "c-n-1"],
            placement_group="projects/testproj/regions/us-central1/resourcePolicies/pg-1",
            excl_job_id=42,
            is_job_request=True,
        )
        user_pg_body = mock_compute.regionInstances().bulkInsert.call_args.kwargs["body"]
        assert user_pg_body["instanceProperties"]["resourcePolicies"] == [
            "projects/testproj/regions/us-central1/resourcePolicies/sched-1"
        ]
        assert user_pg_body["locationPolicy"]["targetShape"] == "ANY"
        # none of the cases that keep ANY log a replacement
        assert not [c for c in mock_info.call_args_list if "targetShape" in c.args[0]]

        # A policy attached to the reservation needs a single zone too, also without a
        # placement group and with zone_target_shape not set.
        ns = cast(Any, cfg.nodeset["n"])
        ns.pop("instance_properties")
        ns["zone_target_shape"] = None
        policy_res = unittest.mock.Mock(
            bulk_insert_name="projects/testproj/reservations/r2",
            dense=True,
            policies=["projects/testproj/regions/us-central1/resourcePolicies/res-pg"],
        )
        future_res = unittest.mock.Mock(specific=True, active_reservation=policy_res, calendar=False)
        mock_compute.regionInstances().bulkInsert.reset_mock()
        with unittest.mock.patch.object(lkp, "future_reservation", return_value=future_res):
            resume.create_instances_request(
                ["c-n-0", "c-n-1"],
                placement_group=None,
                excl_job_id=None,
                is_job_request=False,
            )
        res_pol_body = mock_compute.regionInstances().bulkInsert.call_args.kwargs["body"]
        assert res_pol_body["instanceProperties"]["resourcePolicies"] == policy_res.policies
        assert res_pol_body["locationPolicy"]["targetShape"] == "ANY_SINGLE_ZONE"
        assert [c.args[0] for c in mock_info.call_args_list if "targetShape" in c.args[0]] == [
            "nodeset n: using targetShape ANY_SINGLE_ZONE instead of unset, "
            "an attached placement policy needs a single zone"
        ]
