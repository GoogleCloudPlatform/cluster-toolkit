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

"""A failure after a successful `gcluster deploy` keeps the resource managed.

Once the deploy succeeds the resource exists in the cloud, so a later failure
(reading the state back from the bucket, or bookkeeping after it) must not
mark it "New" or leave it "Creating": either hides the actions that manage or
destroy it, and the resource keeps running and billing.

Like test_tf_state_backend.py, these tests import no Django: vpc.py and
clusterinfo.py are loaded by path with their Django-dependent imports stubbed.
"""

import importlib.util
import subprocess
import sys
import tempfile
import types
import unittest
from pathlib import Path
from unittest import mock

import yaml

OFE_DIR = Path(__file__).resolve().parents[3]
GHPCFE = Path(__file__).resolve().parents[1]
CLUSTER_MANAGER = OFE_DIR / "website" / "ghpcfe" / "cluster_manager"


def _module(name, **attrs):
    module = types.ModuleType(name)
    for key, value in attrs.items():
        setattr(module, key, value)
    return module


def _package(name):
    package = _module(name)
    package.__path__ = []
    return package


def _load(name, stubs):
    """Load cluster_manager/<name>.py inside a throwaway package."""
    with mock.patch.dict(sys.modules, stubs):
        spec = importlib.util.spec_from_file_location(
            f"ofe_stub.cluster_manager.{name}", CLUSTER_MANAGER / f"{name}.py"
        )
        module = importlib.util.module_from_spec(spec)
        sys.modules[spec.name] = module
        spec.loader.exec_module(module)
    return module


def _load_utils():
    spec = importlib.util.spec_from_file_location(
        "ofe_post_apply_utils", CLUSTER_MANAGER / "utils.py"
    )
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


utils = _load_utils()
# A destroy looks the resource's state bucket up (destroy_deployment); here
# it always exists, so every destroy runs `gcluster destroy`.
utils.state_bucket_exists = lambda bucket, credentials_file: True
# The copy of the buckets group's state in the state bucket (deploy_ and
# destroy_deployment) needs Cloud Storage; test_gcluster_runner.py tests it.
utils.restore_buckets_state = lambda *args: None
utils.save_buckets_state = lambda *args: None


def _common_stubs(**models):
    manager = _package("ofe_stub.cluster_manager")
    manager.utils = utils
    stubs = {
        "ofe_stub": _package("ofe_stub"),
        "ofe_stub.cluster_manager": manager,
        "ofe_stub.cluster_manager.utils": utils,
        "ofe_stub.models": _module("ofe_stub.models", **models),
    }
    return stubs


def _load_vpc():
    stubs = _common_stubs(
        VirtualNetwork=mock.MagicMock(), VirtualSubnet=mock.MagicMock()
    )
    stubs.update(
        {
            "website": _package("website"),
            "website.settings": _module(
                "website.settings", SITE_NAME="test-site"
            ),
        }
    )
    return _load("vpc", stubs)


def _load_filesystem():
    stubs = _common_stubs(
        GCPFilestoreFilesystem=mock.MagicMock(), Filesystem=mock.MagicMock(),
        FilesystemImpl=mock.MagicMock(),
    )
    stubs.update({
        "website": _package("website"),
        "website.settings": _module("website.settings", SITE_NAME="test-site"),
    })
    return _load("filesystem", stubs)


def _load_image():
    stubs = _common_stubs()
    google = _package("google")
    stubs.update({
        "django": _package("django"),
        "django.conf": _module("django.conf", settings=mock.MagicMock()),
        "google": google,
        "google.api_core": _package("google.api_core"),
        "google.api_core.exceptions": _module(
            "google.api_core.exceptions", NotFound=Exception
        ),
        "google.cloud": _module("google.cloud", compute_v1=mock.MagicMock()),
    })
    return _load("image", stubs)


def _load_clusterinfo():
    stubs = _common_stubs(
        Cluster=mock.MagicMock(),
        ApplicationInstallationLocation=mock.MagicMock(),
        ComputeInstance=mock.MagicMock(),
        ContainerRegistry=mock.MagicMock(),
    )
    for name in ("c2", "cloud_info"):
        stubs[f"ofe_stub.cluster_manager.{name}"] = mock.MagicMock()
    stubs.update(
        {
            "django": _package("django"),
            "django.template": _module(
                "django.template", engines=mock.MagicMock()
            ),
            "django.utils": _module(
                "django.utils", timezone=mock.MagicMock()
            ),
            "google": _package("google"),
            "google.api_core": _package("google.api_core"),
            "google.api_core.exceptions": _module(
                "google.api_core.exceptions",
                PermissionDenied=type("PermissionDenied", (Exception,), {}),
            ),
            "website": _package("website"),
            "website.settings": _module(
                "website.settings", SITE_NAME="test-site"
            ),
        }
    )
    return _load("clusterinfo", stubs)


vpc_module = _load_vpc()
clusterinfo = _load_clusterinfo()
image_module = _load_image()
filesystem = _load_filesystem()

STATE_PULL_FAILED = subprocess.CalledProcessError(
    1, ["terraform", "state", "pull"]
)
DEPLOY_FAILED = subprocess.CalledProcessError(1, ["gcluster", "deploy"])


def _fake_vpc(cloud_state="cm"):
    vpc = mock.MagicMock()
    vpc.id = 7
    vpc.name = "net"
    vpc.cloud_id = ""
    vpc.cloud_region = "europe-west4"
    vpc.cloud_state = cloud_state
    vpc.state_bucket = "ofe-net-0a1b2c3d-tfstate"
    vpc.cloud_credential.detail = '{"project_id": "p1"}'
    subnet = mock.MagicMock()
    subnet.id = 3
    subnet.cloud_id = ""
    subnet.is_managed = True
    subnet.cloud_region = "europe-west4"
    subnet.cidr = "10.0.0.0/24"
    subnet.private_google_access_enabled = True
    vpc.subnets.all.return_value = [subnet]
    return vpc, subnet


class StartVpcTests(unittest.TestCase):
    """Networks are deployed with gcluster and never left "Creating"."""

    def setUp(self):
        self._tmp = tempfile.TemporaryDirectory()
        self.dir = Path(self._tmp.name)
        self.addCleanup(self._tmp.cleanup)
        patcher = mock.patch.object(
            vpc_module, "_base_dir", return_value=self.dir
        )
        patcher.start()
        self.addCleanup(patcher.stop)

    def _start(self, vpc, deploy_error=None):
        def run(base_dir, *args, credentials_file=None):
            if args[0] == "deploy" and deploy_error:
                raise deploy_error

        with mock.patch.object(
            utils, "run_gcluster", side_effect=run
        ) as run_gcluster:
            vpc_module.start_vpc(vpc)
        return run_gcluster

    def test_deploy_failure_marks_vpc_unknown_not_creating(self):
        vpc, _ = _fake_vpc()
        with self.assertRaises(subprocess.CalledProcessError):
            self._start(vpc, deploy_error=DEPLOY_FAILED)
        self.assertEqual(vpc.cloud_state, "um")
        vpc.save.assert_called()

    def test_any_error_marks_vpc_unknown_not_creating(self):
        # e.g. a corrupt vpc.yaml, or gcluster missing.
        vpc, _ = _fake_vpc()
        with mock.patch.object(utils, "run_gcluster",
                               side_effect=FileNotFoundError("gcluster")):
            with self.assertRaises(FileNotFoundError):
                vpc_module.start_vpc(vpc)
        self.assertEqual(vpc.cloud_state, "um")

    def test_saved_subnet_names_are_kept(self):
        vpc, subnet = _fake_vpc(cloud_state="m")
        vpc.cloud_id = "net-abc123"
        subnet.cloud_id = "older-subnet-name"
        self._write_deployed_blueprint()
        self._start(vpc)
        self.assertEqual(subnet.cloud_id, "older-subnet-name")

    def test_nat_addresses_are_allocated_on_demand(self):
        # Static addresses (the module's default) are billed while idle.
        vpc, _ = _fake_vpc()
        self._start(vpc)
        self.assertEqual(self._network_settings()["nat_ip_allocate_option"],
                         "AUTO_ONLY")

    def _write_deployed_blueprint(self, description="OFE network net"):
        """vpc.yaml as an earlier apply left it."""
        settings = {"network_name": "net-abc123"}
        if description:
            settings["network_description"] = description
        (self.dir / "vpc.yaml").write_text(yaml.safe_dump({
            "deployment_groups": [{"group": "primary", "modules": [
                {"id": "network", "settings": settings}]}],
        }))

    def _write_legacy_template(self):
        (self.dir / "main.tf").write_text("# earlier OFE VPC template\n")

    def test_network_from_earlier_terraform_template_is_not_deployed(self):
        # vpc.yaml uses the same state prefix, so deploying it would replace
        # the live network.
        vpc, subnet = _fake_vpc(cloud_state="m")
        vpc.cloud_id = "projects/p1/global/networks/old"
        subnet.cloud_id = "old-subnet-3"
        self._write_legacy_template()
        with mock.patch.object(utils, "run_gcluster") as run_gcluster:
            with self.assertRaises(vpc_module.VPCDeploymentError):
                vpc_module.start_vpc(vpc)
        run_gcluster.assert_not_called()
        self.assertEqual(subnet.cloud_id, "old-subnet-3")
        self.assertFalse((self.dir / "vpc.yaml").exists())
        self.assertEqual(vpc.cloud_state, "um")
        self.assertIn("not deployed with gcluster",
                      (self.dir / "gcluster.log").read_text())

    def test_network_from_earlier_terraform_template_is_not_destroyed(self):
        vpc, _ = _fake_vpc(cloud_state="dm")
        vpc.cloud_id = "projects/p1/global/networks/old"
        self._write_legacy_template()
        with mock.patch.object(utils, "run_gcluster") as run_gcluster:
            with self.assertRaises(vpc_module.VPCDeploymentError):
                vpc_module.destroy_vpc(vpc)
        run_gcluster.assert_not_called()
        self.assertEqual(vpc.cloud_state, "um")

    def test_success_creates_then_deploys_and_records_names(self):
        vpc, subnet = _fake_vpc()
        run_gcluster = self._start(vpc)
        commands = [c.args[1] for c in run_gcluster.call_args_list]
        self.assertEqual(commands, ["create", "deploy"])
        self.assertEqual(vpc.cloud_state, "m")
        self.assertTrue(vpc.cloud_id.startswith("net-"))
        self.assertEqual(subnet.cloud_id, f"{vpc.cloud_id}-subnet-3")
        self.assertEqual(subnet.cloud_state, "m")

    def test_blueprint_lists_subnets(self):
        vpc, _ = _fake_vpc()
        self._start(vpc)
        bp = yaml.safe_load((self.dir / "vpc.yaml").read_text())
        # The network's own state bucket first; its group keeps its state
        # there.
        vpc.ensure_buckets.assert_called_once_with("net")
        self.assertNotIn("terraform_backend_defaults", bp)
        buckets, primary = bp["deployment_groups"]
        self.assertEqual(buckets, utils.resource_buckets_group(vpc.state_bucket))
        self.assertEqual(primary["terraform_backend"],
                         utils.state_backend(vpc.state_bucket, "primary"))
        modules = primary["modules"]
        # One private service access per network, shared by its Cloud SQL
        # clusters; the firewall rule uses its range, which gcluster needs.
        self.assertEqual(
            [m["source"] for m in modules],
            ["modules/network/vpc", "modules/network/private-service-access",
             "modules/network/firewall-rules"],
        )
        self.assertEqual(modules[1]["use"], ["network"])
        self.assertNotIn("settings", modules[1])  # default psconnect-<network>
        self.assertEqual(modules[2]["use"], ["network"])
        self.assertIn(
            "$(private_service_access.cidr_range)",
            modules[2]["settings"]["ingress_rules"][0]["source_ranges"],
        )
        subnets = modules[0]["settings"]["subnetworks"]
        self.assertEqual(
            subnets,
            [{
                "subnet_name": f"{vpc.cloud_id}-subnet-3",
                "subnet_region": "europe-west4",
                "subnet_ip": "10.0.0.0/24",
                "subnet_private_access": True,
            }],
        )

    def test_longest_vpc_name_keeps_every_resource_name_within_63(self):
        vpc, subnet = _fake_vpc()
        vpc.name = "a" * 63  # the longest name the model accepts
        subnet.id = 99999
        self._start(vpc)
        network = vpc.cloud_id
        self.assertLessEqual(len(network), 27)
        derived = [
            network,
            subnet.cloud_id,
            f"psconnect-{network}",
            f"{network}-router",
            f"{network}-fw-allow-iap-ingress",
            f"{network}-fw-allow-ssh-ingress",
            # The vpc module's Cloud NAT addresses, the longest: they include
            # the region (up to 23 characters today, 25 allowed).
            f"{network}-nat-ips-northamerica-northeast1-1",
            f"{network}-nat-ips-{'r' * 25}-1",
        ]
        bp = yaml.safe_load((self.dir / "vpc.yaml").read_text())
        rules = bp["deployment_groups"][1]["modules"][2]["settings"]
        derived += [r["name"] for r in rules["ingress_rules"]]
        for name in derived:
            with self.subTest(name=name):
                self.assertLessEqual(len(name), 63)

    def _network_settings(self):
        bp = yaml.safe_load((self.dir / "vpc.yaml").read_text())
        return bp["deployment_groups"][1]["modules"][0]["settings"]

    def test_new_network_is_described_with_the_full_vpc_name(self):
        vpc, _ = _fake_vpc()
        vpc.name = "a-long-descriptive-network-name-for-the-team"
        self._start(vpc)
        self.assertEqual(self._network_settings()["network_description"],
                         "OFE network a-long-descriptive-network-name-for-the-team")

    def test_description_never_changes_after_first_apply(self):
        # Changing it would make the vpc module recreate the network.
        vpc, _ = _fake_vpc()
        self._start(vpc)
        vpc.name = "renamed"
        self._start(vpc)
        self.assertEqual(self._network_settings()["network_description"],
                         "OFE network net")

    def test_network_created_without_description_keeps_none(self):
        vpc, _ = _fake_vpc(cloud_state="m")
        vpc.cloud_id = "net-abc123"
        self._write_deployed_blueprint(description=None)  # earlier OFE
        self._start(vpc)
        self.assertNotIn("network_description", self._network_settings())

    def test_existing_network_name_is_kept(self):
        vpc, _ = _fake_vpc(cloud_state="m")
        vpc.cloud_id = "net-abc123"
        self._write_deployed_blueprint()
        self._start(vpc)
        self.assertEqual(vpc.cloud_id, "net-abc123")

    def test_destroy_uses_gcluster(self):
        vpc, _ = _fake_vpc(cloud_state="m")
        vpc.cloud_id = "net-abc123"
        self._write_deployed_blueprint()
        (self.dir / "net-abc123").mkdir()
        with mock.patch.object(utils, "run_gcluster") as run_gcluster:
            vpc_module.destroy_vpc(vpc)
        self.assertEqual(run_gcluster.call_args.args[1:3],
                         ("destroy", "net-abc123"))
        self.assertEqual(vpc.cloud_state, "xm")

    def test_psa_blocked_destroy_is_recognised_from_the_log(self):
        vpc, _ = _fake_vpc()
        log = self.dir / "gcluster.log"
        blocked = ("\n$ gcluster destroy net --auto-approve\nError: Unable to "
                   "remove Service Networking Connection ... reason: "
                   "FLOW_SN_DC_RESOURCE_PREVENTING_DELETE_CONNECTION\n")
        cases = {
            "no log": None,
            "blocked destroy": "\n$ gcluster deploy net\nok\n" + blocked,
            "other destroy error": "\n$ gcluster destroy net\nError: quota\n",
            # A later command supersedes the blocked destroy.
            "deployed since": blocked + "\n$ gcluster deploy net\nok\n",
        }
        expected = {"no log": False, "blocked destroy": True,
                    "other destroy error": False, "deployed since": False}
        for name, text in cases.items():
            with self.subTest(case=name):
                if text is None:
                    log.unlink(missing_ok=True)
                else:
                    log.write_text(text)
                self.assertEqual(vpc_module.destroy_blocked_by_psa(vpc),
                                 expected[name])

    def test_destroy_failure_marks_vpc_unknown_so_destroy_is_offered(self):
        # e.g. the network still used by a leftover PSA address.
        vpc, _ = _fake_vpc(cloud_state="dm")
        vpc.cloud_id = "net-abc123"
        self._write_deployed_blueprint()
        (self.dir / "net-abc123").mkdir()
        failed = subprocess.CalledProcessError(1, ["gcluster", "destroy"])
        with mock.patch.object(utils, "run_gcluster", side_effect=failed):
            with self.assertRaises(subprocess.CalledProcessError):
                vpc_module.destroy_vpc(vpc)
        self.assertEqual(vpc.cloud_state, "um")
        vpc.save.assert_called()

    def test_destroy_of_never_applied_vpc_just_marks_it_destroyed(self):
        # Created, then destroyed without "Apply Cloud Changes".
        vpc, _ = _fake_vpc(cloud_state="nm")
        with mock.patch.object(utils, "run_gcluster") as run_gcluster:
            vpc_module.destroy_vpc(vpc)
        run_gcluster.assert_not_called()
        self.assertEqual(vpc.cloud_state, "xm")

    def test_failed_create_saves_no_names_so_destroy_has_nothing_to_do(self):
        vpc, subnet = _fake_vpc()
        failed = subprocess.CalledProcessError(1, ["gcluster", "create"])
        with mock.patch.object(utils, "run_gcluster", side_effect=failed):
            with self.assertRaises(subprocess.CalledProcessError):
                vpc_module.start_vpc(vpc)
        self.assertEqual((vpc.cloud_id, subnet.cloud_id), ("", ""))
        subnet.save.assert_not_called()
        self.assertEqual(vpc.cloud_state, "um")
        with mock.patch.object(utils, "run_gcluster") as run_gcluster:
            vpc_module.destroy_vpc(vpc)
        run_gcluster.assert_not_called()
        self.assertEqual(vpc.cloud_state, "xm")

    def test_names_are_saved_before_deploy(self):
        # A failed deploy may have created the network: Destroy must find it.
        vpc, subnet = _fake_vpc()
        with self.assertRaises(subprocess.CalledProcessError):
            self._start(vpc, deploy_error=DEPLOY_FAILED)
        self.assertTrue(vpc.cloud_id.startswith("net-"))
        subnet.save.assert_called()

    def test_vpc_without_subnets_is_not_deployed(self):
        # The vpc module would add a default subnet of its own.
        vpc, _ = _fake_vpc()
        vpc.subnets.all.return_value = []
        with mock.patch.object(utils, "run_gcluster") as run_gcluster:
            with self.assertRaises(vpc_module.VPCDeploymentError):
                vpc_module.start_vpc(vpc)
        run_gcluster.assert_not_called()

    def test_deployed_vpc_without_its_blueprint_is_not_redeployed(self):
        # e.g. a rebuilt server: a fresh vpc.yaml at the same state prefix
        # could replace the live network.
        vpc, _ = _fake_vpc(cloud_state="m")
        vpc.cloud_id = "net-abc123"
        with mock.patch.object(utils, "run_gcluster") as run_gcluster:
            with self.assertRaises(vpc_module.VPCDeploymentError):
                vpc_module.start_vpc(vpc)
        run_gcluster.assert_not_called()
        self.assertEqual(vpc.cloud_id, "net-abc123")

    def test_deployed_vpc_without_its_folder_is_never_marked_destroyed(self):
        # e.g. a rebuilt server: the network may still exist and bill, so
        # repeated Destroys keep failing rather than archiving it.
        for name, blueprint in (("no blueprint", False), ("blueprint", True)):
            with self.subTest(case=name):
                (self.dir / "vpc.yaml").unlink(missing_ok=True)
                if blueprint:
                    self._write_deployed_blueprint()
                vpc, _ = _fake_vpc(cloud_state="m")
                vpc.cloud_id = "net-abc123"
                for _ in range(2):
                    with mock.patch.object(utils,
                                           "run_gcluster") as run_gcluster:
                        with self.assertRaises(vpc_module.VPCDeploymentError):
                            vpc_module.destroy_vpc(vpc)
                    run_gcluster.assert_not_called()
                    self.assertEqual(vpc.cloud_state, "um")

    def test_refusal_is_shown_in_the_log_even_without_a_folder(self):
        gone = self.dir / "gone"
        vpc, _ = _fake_vpc(cloud_state="m")
        vpc.cloud_id = "net-abc123"
        with mock.patch.object(vpc_module, "_base_dir", return_value=gone):
            with self.assertRaises(vpc_module.VPCDeploymentError):
                vpc_module.destroy_vpc(vpc)
        self.assertIn("OFE: ", (gone / "gcluster.log").read_text())


def _cluster_info(cloud_state):
    """A ClusterInfo with every step that touches disk or the cloud mocked."""
    info = object.__new__(clusterinfo.ClusterInfo)
    info.cluster = mock.MagicMock()
    info.cluster.cloud_state = cloud_state
    info.cluster.name = "c1"
    info.cluster.project_id = "ofe-proj"
    info.cluster_dir = Path("/x")
    info.config = {"server": {"gcp_project": "ofe-proj",
                              "gcs_bucket": "ofe-bucket"}}
    for step in (
        "_create_cluster_dir",
        "_set_credentials",
        "update",
        "_run_ghpc",
    ):
        setattr(info, step, mock.MagicMock())
    return info


class ClusterPostApplyTests(unittest.TestCase):
    """A cluster stays managed once its apply has succeeded."""

    def _start(self, info, state_error=STATE_PULL_FAILED):
        with mock.patch.object(utils, "run_gcluster"), mock.patch.object(
            utils, "get_terraform_state", side_effect=state_error
        ):
            info.start_cluster(None)

    def test_state_read_failure_after_create_keeps_cluster_managed(self):
        for error in (STATE_PULL_FAILED, RuntimeError("bad state")):
            with self.subTest(error=type(error).__name__):
                info = _cluster_info("nm")
                with self.assertRaises(type(error)):
                    self._start(info, state_error=error)
                self.assertEqual(info.cluster.cloud_state, "m")
                self.assertEqual(info.cluster.status, "e")
                self.assertEqual(info.cluster.internal_name, "c1")

    def test_failure_before_apply_leaves_new_cluster_unmanaged(self):
        info = _cluster_info("nm")
        info._run_ghpc.side_effect = RuntimeError("gcluster failed")
        with self.assertRaises(RuntimeError):
            info.start_cluster(None)
        self.assertEqual(info.cluster.cloud_state, "nm")
        self.assertEqual(info.cluster.status, "e")

    def test_retry_of_running_cluster_keeps_it_managed(self):
        info = _cluster_info("m")
        info._run_ghpc.side_effect = RuntimeError("gcluster failed")
        with self.assertRaises(RuntimeError):
            info.start_cluster(None)
        self.assertEqual(info.cluster.cloud_state, "m")
        self.assertEqual(info.cluster.status, "e")

    def test_reconfigure_failure_keeps_running_cluster_managed(self):
        for failing_step in ("update", "_run_ghpc"):
            with self.subTest(step=failing_step):
                info = _cluster_info("m")
                getattr(info, failing_step).side_effect = RuntimeError("x")
                with self.assertRaises(RuntimeError):
                    info.reconfigure_cluster()
                self.assertEqual(info.cluster.cloud_state, "m")
                self.assertEqual(info.cluster.status, "e")

    def test_reconfigure_state_read_failure_keeps_cluster_managed(self):
        info = _cluster_info("m")
        with mock.patch.object(utils, "run_gcluster"), mock.patch.object(
            utils, "get_terraform_state", side_effect=STATE_PULL_FAILED
        ):
            with self.assertRaises(subprocess.CalledProcessError):
                info.reconfigure_cluster()
        self.assertEqual(info.cluster.cloud_state, "m")
        self.assertEqual(info.cluster.status, "e")

    def test_successful_start_pings_controller_after_last_save(self):
        # A redeploy of a cluster whose controller is already up gets no new
        # "ready" message; the PING's answer stands in for it.
        info = _cluster_info("m")
        info.cluster.id = 18
        info._deploy_cluster = mock.MagicMock()
        calls = mock.MagicMock()
        info.cluster.save = calls.save
        with mock.patch.object(clusterinfo, "c2") as c2:
            c2.ping_cluster = calls.ping_cluster
            info.start_cluster(None)
        names = [c[0] for c in calls.mock_calls]
        self.assertEqual(names[-1], "ping_cluster")
        calls.ping_cluster.assert_called_once_with(18)

    def test_failed_start_does_not_ping(self):
        info = _cluster_info("nm")
        info._run_ghpc.side_effect = RuntimeError("gcluster failed")
        with mock.patch.object(clusterinfo, "c2") as c2:
            with self.assertRaises(RuntimeError):
                info.start_cluster(None)
        c2.ping_cluster.assert_not_called()

    def test_retry_after_failed_destroy_keeps_unknown(self):
        info = _cluster_info("um")
        info._run_ghpc.side_effect = RuntimeError("gcluster failed")
        with self.assertRaises(RuntimeError):
            info.start_cluster(None)
        self.assertEqual(info.cluster.cloud_state, "um")

    def test_destroy_of_cluster_without_controller_completes(self):
        # A deploy that failed early never recorded a controller node.
        info = _cluster_info("um")
        info.cluster.controller_node = None
        info._sweep_orphaned_compute_nodes = mock.MagicMock()
        destroyed = mock.MagicMock(status="t", cloud_state="dm")
        with mock.patch.object(utils, "run_gcluster"), \
                mock.patch.object(clusterinfo, "c2") as c2, \
                mock.patch.object(clusterinfo, "ContainerRegistry"), \
                mock.patch.object(clusterinfo, "Cluster") as cluster_model:
            cluster_model.objects.get.return_value = destroyed
            info.stop_cluster()
        self.assertEqual((destroyed.status, destroyed.cloud_state),
                         ("d", "xm"))
        c2.delete_cluster_subscription.assert_called_once_with(
            info.cluster.id, None
        )

    def test_missing_subscription_does_not_undo_a_destroy(self):
        info = _cluster_info("m")
        info._sweep_orphaned_compute_nodes = mock.MagicMock()
        destroyed = mock.MagicMock(status="t", cloud_state="dm")
        with mock.patch.object(utils, "run_gcluster"), \
                mock.patch.object(clusterinfo, "c2") as c2, \
                mock.patch.object(clusterinfo, "ContainerRegistry"), \
                mock.patch.object(clusterinfo, "Cluster") as cluster_model:
            cluster_model.objects.get.return_value = destroyed
            c2.delete_cluster_subscription.side_effect = RuntimeError("404")
            info.stop_cluster()
        self.assertEqual((destroyed.status, destroyed.cloud_state),
                         ("d", "xm"))

    def _new_cluster_info(self, tmp, log=None, folder=False):
        info = _cluster_info("nm")
        info.cluster.status = "e"
        info.cluster.cloud_id = "c1-abc"
        info.cluster_dir = Path(tmp)
        info._sweep_orphaned_compute_nodes = mock.MagicMock()
        if log is not None:
            (Path(tmp) / "gcluster.log").write_text(log)
        if folder:
            (Path(tmp) / "c1-abc").mkdir()
        return info

    def _stop(self, info):
        with mock.patch.object(utils, "run_gcluster") as run_gcluster, \
                mock.patch.object(clusterinfo, "c2"), \
                mock.patch.object(clusterinfo, "ContainerRegistry"), \
                mock.patch.object(clusterinfo, "Cluster") as cluster_model:
            cluster_model.objects.get.return_value = info.cluster
            info.stop_cluster()
        return run_gcluster

    def test_delete_after_failed_create_skips_gcluster_destroy(self):
        # Otherwise `gcluster destroy` fails on the missing folder forever.
        with tempfile.TemporaryDirectory() as tmp:
            info = self._new_cluster_info(
                tmp, log="\n$ gcluster create cluster.yaml -w\nError: x\n")
            run_gcluster = self._stop(info)
        run_gcluster.assert_not_called()
        self.assertEqual(info.cluster.cloud_state, "xm")

    def test_delete_of_new_cluster_destroys_when_it_may_exist(self):
        cases = {
            "folder written": dict(log="", folder=True),
            "deploy logged": dict(log="\n$ gcluster deploy c1-abc\n"),
            "no log (rebuilt server)": dict(log=None),
        }
        for name, kwargs in cases.items():
            with self.subTest(case=name), \
                    tempfile.TemporaryDirectory() as tmp:
                info = self._new_cluster_info(tmp, **kwargs)
                run_gcluster = self._stop(info)
                # Its groups, then its state bucket (destroy_deployment).
                self.assertEqual(
                    [c.args[1] for c in run_gcluster.call_args_list],
                    ["destroy", "destroy"])

    def test_any_destroy_error_marks_cluster_error(self):
        # e.g. gcluster missing: never left in "Terminating".
        info = _cluster_info("m")
        with mock.patch.object(utils, "run_gcluster",
                               side_effect=FileNotFoundError("gcluster")):
            with self.assertRaises(FileNotFoundError):
                info.stop_cluster()
        self.assertEqual(info.cluster.status, "e")
        self.assertEqual(info.cluster.cloud_state, "um")

    def test_destroy_failure_marks_cluster_error_so_destroy_is_offered(self):
        # e.g. Service Networking refusing to drop a connection still in use:
        # the cluster must not stay in "Terminating", which offers no Destroy.
        info = _cluster_info("m")
        failed = subprocess.CalledProcessError(1, ["gcluster", "destroy"])
        with mock.patch.object(utils, "run_gcluster", side_effect=failed):
            with self.assertRaises(subprocess.CalledProcessError):
                info.stop_cluster()
        self.assertEqual(info.cluster.status, "e")
        self.assertEqual(info.cluster.cloud_state, "um")
        info.cluster.save.assert_called()


class ClusterNodeAccessTests(unittest.TestCase):
    """A cluster deploys in one gcluster deploy; each node role boots from
    its own startup-script module, and only the controller is granted
    anything by the front end."""

    SERVER = {"gcp_project": "ofe-proj", "gcs_bucket": "ofe-bucket",
              "c2_topic": "ofe"}

    def _info(self, project="ofe-proj"):
        info = object.__new__(clusterinfo.ClusterInfo)
        info.cluster = mock.MagicMock(project_id=project, id=4)
        info.config = {"server": dict(self.SERVER)}
        return info

    def _settings(self, info):
        with mock.patch.object(clusterinfo, "c2") as c2:
            c2.get_topic_path.return_value = "projects/ofe-proj/topics/ofe"
            c2.get_cluster_subscription_path.return_value = (
                "projects/ofe-proj/subscriptions/ofe-cluster_4")
            text = info._controller_access_yaml()
        self.assertTrue(all(line.startswith("      ")
                            for line in text.splitlines()))
        return yaml.safe_load(text)

    def test_one_deploy_of_every_group(self):
        info = _cluster_info("nm")
        with mock.patch.object(utils, "run_gcluster") as run_gcluster, \
                mock.patch.object(utils, "get_terraform_state",
                                  side_effect=STATE_PULL_FAILED), \
                mock.patch.object(clusterinfo, "c2"):
            with self.assertRaises(subprocess.CalledProcessError):
                info.start_cluster(None)
        [deploy] = run_gcluster.call_args_list
        self.assertEqual(deploy.args[1], "deploy")
        self.assertNotIn("--only", deploy.args)

    def test_controller_writes_only_its_own_logs_and_uses_c2(self):
        settings = self._settings(self._info())
        logs = settings["bucket_bindings"]["ofe_logs"]
        self.assertEqual(list(settings["bucket_bindings"]), ["ofe_logs"])
        self.assertEqual(logs["bucket"], "ofe-bucket")
        self.assertEqual(logs["role"], "roles/storage.objectUser")
        self.assertEqual(
            logs["condition"]["expression"],
            'resource.name.startsWith("projects/_/buckets/ofe-bucket/'
            'objects/clusters/4/")')
        self.assertEqual(settings["pubsub_topic_bindings"]["ofe_c2"]["role"],
                         "roles/pubsub.publisher")
        self.assertEqual(
            settings["pubsub_subscription_bindings"]["ofe_c2"]["subscription"],
            "projects/ofe-proj/subscriptions/ofe-cluster_4")

    def test_in_the_front_ends_project_nothing_is_granted_after_deploy(self):
        with mock.patch.object(clusterinfo, "cloud_info") as cloud_info, \
                mock.patch.object(clusterinfo, "c2") as c2:
            self._info()._apply_service_account_permissions(
                {"controller": "c@x", "login": "l@x", "compute": "m@x"})
        cloud_info.gcs_apply_bucket_acl.assert_not_called()
        c2.add_cluster_subscription_service_account.assert_not_called()

    def test_in_another_project_the_controller_is_granted_after_deploy(self):
        info = self._info("other-proj")
        self.assertEqual(info._controller_access_yaml(), "")
        with mock.patch.object(clusterinfo, "cloud_info") as cloud_info, \
                mock.patch.object(clusterinfo, "c2") as c2:
            info._apply_service_account_permissions(
                {"controller": "c@x", "login": "l@x", "compute": "m@x"})
        # Never bucket-wide: the same clusters/<id>/ condition as in the
        # front end's project.
        cloud_info.gcs_apply_bucket_acl.assert_called_once_with(
            "ofe-bucket", "serviceAccount:c@x",
            permission="roles/storage.objectUser",
            condition=info._logs_condition())
        self.assertIn('objects/clusters/4/")',
                      info._logs_condition()["expression"])
        c2.add_cluster_subscription_service_account.assert_called_once_with(
            4, "c@x")

    def test_service_accounts_come_from_the_profile_outputs(self):
        state = {"outputs": {
            f"service_account_email_{module}": {"value": f"{module}@x"}
            for module in ("ctl_profile", "lgn_profile", "cmp_profile")}}
        self.assertEqual(self._info()._get_service_accounts(state), {
            "controller": "ctl_profile@x", "login": "lgn_profile@x",
            "compute": "cmp_profile@x"})

    def test_template_boots_each_role_from_its_startup_script(self):
        blueprint = GHPCFE / "templates" / "blueprint"
        text = (blueprint / "cluster_config.yaml.j2").read_text()
        self.assertNotIn("hpc_service_account", text)
        self.assertNotIn("gcloud storage", text)
        self.assertIn("{{ controller_access_yaml | safe }}",
                      text.split("  - id: ctl_profile\n")[1].split("  - id: ")[0])
        # One startup-script per role (ClusterInfo._startup_module).
        self.assertIn("{{ startup_modules_yaml | safe }}", text)
        self.assertIn("enable_mig: {{ uses_mig }}",
                      text.split("  - id: ctl_profile\n")[1].split("  - id: ")[0])
        self.assertIn(
            "controller_startup_script: $(controller_startup.startup_script)",
            text)
        self.assertIn("login_startup_script: $(login_startup.startup_script)",
                      text)
        self.assertIn("service_account_email: $(ctl_profile.service_account_email)",
                      text)
        self.assertIn("service_account_email: $(lgn_profile.service_account_email)",
                      text)
        partition = (blueprint / "partition_config.yaml.j2").read_text()
        self.assertIn("startup_script: $(compute_startup.startup_script)",
                      partition)
        self.assertIn("$(cmp_profile.service_account_email)", partition)

    def test_controller_manages_instance_groups_only_with_static_nodes(self):
        info = self._info()
        partitions = info.cluster.partitions.all
        for counts, expected in (((0, 0), False), ((0, 1), True), ((2, 0), True)):
            with self.subTest(static=counts):
                partitions.return_value = [mock.MagicMock(static_node_count=n)
                                           for n in counts]
                self.assertEqual(info._uses_mig(), expected)

class ImageCloudStateTests(unittest.TestCase):
    """Images report cloud_state/cloud_id like the other resources."""

    def _backend(self):
        image = mock.MagicMock()
        image.name = "img"
        image.cloud_state = "nm"
        image.cloud_id = None
        backend = image_module.ImageBackend.__new__(image_module.ImageBackend)
        backend.image = image
        return backend, image

    def test_status_sets_cloud_state(self):
        for status, cloud_state in (("c", "cm"), ("r", "m"), ("e", "um")):
            with self.subTest(status=status):
                backend, image = self._backend()
                backend.update_image_status(status)
                self.assertEqual(image.status, status)
                self.assertEqual(image.cloud_state, cloud_state)
                image.save.assert_called()

    def test_ready_image_records_its_gcp_name(self):
        backend, image = self._backend()
        backend.update_image_status("r")
        self.assertEqual(image.cloud_id, "image-img")

    def test_failed_image_has_no_cloud_id(self):
        backend, image = self._backend()
        backend.update_image_status("e")
        self.assertIsNone(image.cloud_id)


class ImageBuilderCleanupTests(unittest.TestCase):
    """The builder network is removed whether or not the build succeeds."""

    def _backend(self, tmp, deploy_error=None, destroy_error=None):
        image = mock.MagicMock()
        image.id = 5
        image.name = "img"
        image.status = "n"
        backend = image_module.ImageBackend.__new__(image_module.ImageBackend)
        backend.image = image
        backend.image_dir = Path(tmp)
        backend.blueprint_name = "image-img"
        backend.credentials_file = Path(tmp) / "cloud_credentials"
        (Path(tmp) / "image-img").mkdir()
        for step in ("_create_image_dir", "_create_blueprint", "_run_ghpc"):
            setattr(backend, step, mock.MagicMock())

        def run(base_dir, *args, credentials_file=None):
            if args[0] == "deploy" and deploy_error:
                raise deploy_error
            if args[0] == "destroy" and destroy_error:
                raise destroy_error

        return backend, image, run

    def test_failed_build_still_destroys_builder(self):
        with tempfile.TemporaryDirectory() as tmp:
            backend, image, run = self._backend(tmp, deploy_error=DEPLOY_FAILED)
            with mock.patch.object(utils, "run_gcluster",
                                   side_effect=run) as run_gcluster:
                with self.assertRaises(subprocess.CalledProcessError):
                    backend.prepare()
        # The builder's groups, then (only once they are gone) its state
        # bucket: destroy_deployment.
        self.assertEqual([c.args[1:4] for c in run_gcluster.call_args_list][1:],
                         [("destroy", backend.blueprint_name, "--skip"),
                          ("destroy", backend.blueprint_name, "--only")])
        self.assertEqual(run_gcluster.call_args_list[0].args[1], "deploy")
        self.assertEqual(image.status, "e")

    def test_cleanup_failure_keeps_built_image_ready(self):
        failed = subprocess.CalledProcessError(1, ["gcluster", "destroy"])
        with tempfile.TemporaryDirectory() as tmp:
            backend, image, run = self._backend(tmp, destroy_error=failed)
            with mock.patch.object(utils, "run_gcluster", side_effect=run):
                with self.assertRaises(subprocess.CalledProcessError):
                    backend.prepare()
        self.assertEqual(image.status, "r")


class FilesystemStateTests(unittest.TestCase):
    """A Filestore is never left "Creating"/"Destroying", nor forgotten."""

    def setUp(self):
        self._tmp = tempfile.TemporaryDirectory()
        self.dir = Path(self._tmp.name)
        self.addCleanup(self._tmp.cleanup)
        patcher = mock.patch.object(filesystem, "_base_dir_for_fs",
                                    return_value=self.dir)
        patcher.start()
        self.addCleanup(patcher.stop)

    @staticmethod
    def _fs(cloud_state):
        fs = mock.MagicMock()
        fs.id = 4
        fs.name = "share"
        fs.cloud_state = cloud_state
        return fs

    def _start(self, fs, fail=None, state=None):
        def run(base_dir, *args, credentials_file=None):
            if args[0] == fail:
                raise subprocess.CalledProcessError(1, ["gcluster", fail])

        state = state or {"outputs": {"network_storage_share": {
            "value": {"server_ip": "10.0.0.2"}}}}
        with mock.patch.object(utils, "run_gcluster", side_effect=run), \
                mock.patch.object(utils, "get_terraform_state",
                                  return_value=state):
            filesystem.start_filesystem(fs)

    def test_success_marks_managed_with_address(self):
        fs = self._fs("nm")
        self._start(fs)
        self.assertEqual((fs.cloud_state, fs.hostname_or_ip),
                         ("m", "10.0.0.2"))

    def test_failure_state_depends_on_what_may_exist(self):
        cases = (
            # (state before, failing command, state after)
            ("nm", "create", "nm"),  # nothing was created
            ("nm", "deploy", "um"),  # the deploy may have created some
            ("m", "create", "um"),   # a re-apply: the Filestore exists
            ("um", "create", "um"),
        )
        for before, fail, after in cases:
            with self.subTest(before=before, fail=fail):
                fs = self._fs(before)
                with self.assertRaises(subprocess.CalledProcessError):
                    self._start(fs, fail=fail)
                self.assertEqual(fs.cloud_state, after)

    def test_setup_error_is_not_left_creating(self):
        fs = self._fs("nm")
        with mock.patch.object(filesystem, "_get_credentials_file",
                               side_effect=RuntimeError("config")):
            with self.assertRaises(RuntimeError):
                filesystem.start_filesystem(fs)
        self.assertEqual(fs.cloud_state, "nm")

    def test_address_read_failure_keeps_it_managed(self):
        fs = self._fs("nm")
        with self.assertRaises(KeyError):
            self._start(fs, state={"outputs": {}})
        self.assertEqual(fs.cloud_state, "m")

    def test_destroy_failure_offers_destroy_again(self):
        fs = self._fs("dm")
        failed = subprocess.CalledProcessError(1, ["gcluster", "destroy"])
        with mock.patch.object(utils, "run_gcluster", side_effect=failed):
            with self.assertRaises(subprocess.CalledProcessError):
                filesystem.destroy_filesystem(fs)
        self.assertEqual(fs.cloud_state, "um")

    def test_destroy_runs_gcluster_destroy_on_its_deployment(self):
        fs = self._fs("dm")
        with mock.patch.object(utils, "run_gcluster") as run_gcluster:
            filesystem.destroy_filesystem(fs)
        self.assertEqual(run_gcluster.call_args.args[1:3],
                         ("destroy", "share"))


class ImageFailureTests(unittest.TestCase):
    """Any failure of an image build marks the image failed."""

    def test_unexpected_error_marks_image_failed(self):
        backend = image_module.ImageBackend.__new__(image_module.ImageBackend)
        backend.image = mock.MagicMock(status="n")
        for step in ("_create_image_dir", "_create_blueprint",
                     "_create_image", "_destroy_builder_env"):
            setattr(backend, step, mock.MagicMock())
        backend._run_ghpc = mock.MagicMock(
            side_effect=FileNotFoundError("gcluster"))
        with self.assertRaises(FileNotFoundError):
            backend.prepare()
        self.assertEqual((backend.image.status, backend.image.cloud_state),
                         ("e", "um"))


if __name__ == "__main__":
    unittest.main()
