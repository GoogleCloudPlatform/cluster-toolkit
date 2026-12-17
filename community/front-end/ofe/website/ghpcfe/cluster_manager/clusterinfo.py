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
# To create a cluster, we need:
# 1) Know which Cloud Provider & region/zone/project
# 2) Know authentication credentials
# 3) Know an "ID Number" or name - for directory to store state info
# 1 - Supplied via commandline
# 2 - Supplied via... Env vars / commandline?
# 3 - Supplied via commandline
"""Cluster specification and management routines"""

import json
import logging
import subprocess
import re

import yaml

from django.template import engines as template_engines
from django.utils import timezone
from google.api_core.exceptions import PermissionDenied as GCPPermissionDenied
from website.settings import SITE_NAME

from . import c2
from . import cloud_info
from . import utils

from ..models import Cluster, ApplicationInstallationLocation, ComputeInstance, ContainerRegistry

logger = logging.getLogger(__name__)



class ClusterInfo:
    """Expected process:

    ClusterInfo object - represent a cluster
    - Call prepare()
        - This will create the directory, dump a YAML file for GHPC
    - Call update()
        - This will dump a new YAML file
    - Call start_cluster()
        - Runs `gcluster create` on the blueprint
        - Runs `gcluster deploy`"""

    def __init__(self, cluster):
        self.config = utils.load_config()

        self.cluster = cluster
        self.cluster_dir = (
            self.config["baseDir"] / "clusters" / f"cluster_{self.cluster.id}"
        )

        self.env = template_engines["django"]

    def prepare(self, credentials):
        """Prepares the cluster for deployment.

        This method performs the necessary steps to prepare the cluster for deployment.
        It creates the required directory, sets up authentication credentials, and updates
        the cluster configuration. This method must be called before starting the cluster.

        Args:
            credentials (str): The authentication credentials required to access the cloud
            provider's resources. This should be a JSON-formatted string containing the
            necessary authentication details.

        Raises:
            subprocess.CalledProcessError: If there is an error during the preparation
            process, this exception will be raised, indicating that the process failed.

        Note:
            The required credentials can be obtained from the cloud provider's dashboard or
            by following the documentation for obtaining authentication credentials.
        """
        #self._create_cluster_dir()
        #self._set_credentials(credentials)
        #self.update()

    def update(self):
        self.cluster.ensure_buckets(self.cluster.cloud_id)
        self._prepare_ghpc_yaml()

    def start_cluster(self, credentials):
        # A Retry of a cluster whose earlier apply succeeded, or whose
        # destroy failed part-way ("um"), must not forget that its resources
        # may exist.
        if self.cluster.cloud_state not in ("m", "um"):
            self.cluster.cloud_state = "nm"
        self.cluster.status = "c"
        self.cluster.save()

        try:
            self._create_cluster_dir()
            self._set_credentials(credentials)
            self.update()
            self._run_ghpc()
            self._deploy_cluster()

            # The cluster is now "initialising" until its controller reports
            # ready, which it does once, when its C2 daemon starts. If the
            # controller was already up (a retry, or a redeploy after an
            # interrupted task) that has happened already, so ask the daemon
            # to answer instead. Sent after the last save above, so a fast
            # answer is not overwritten.
            c2.ping_cluster(self.cluster.id)

        # Not a lot we can do if gcluster fails, it's on the admin user to
        # investigate and fix the errors shown in the log.
        # cloud_state is left alone: it becomes "m" as soon as the apply
        # succeeds, so a later failure keeps the cluster managed.
        except Exception:  # pylint: disable=broad-except
            self.cluster.status = "e"
            self.cluster.save()
            raise

    def reconfigure_cluster(self):
        try:
            self.update()
            self._run_ghpc()
            self._deploy_cluster()
            self.cluster.status = "r"
            self.cluster.cloud_state = "m"
            self.cluster.save()

        # Not a lot we can do if gcluster fails, it's on the admin user to
        # investigate and fix the errors shown in the log.
        # The cluster was running before this reconfigure and still exists,
        # so it stays managed.
        except Exception:  # pylint: disable=broad-except
            self.cluster.status = "e"
            self.cluster.save()
            raise

    def stop_cluster(self):
        self._destroy_cluster()

    def get_cluster_access_key(self):
        return self.cluster.get_access_key()

    def _create_cluster_dir(self):
        try:
            self.cluster_dir.mkdir(parents=True)
        except FileExistsError:
            pass  # Do nothing if the directory already exists

    def _get_credentials_file(self):
        return self.cluster_dir / "cloud_credentials"

    def _set_credentials(self, creds=None):
        credfile = self._get_credentials_file()
        if not creds:
            # pull from DB
            creds = self.cluster.cloud_credential.detail
        with credfile.open("w") as fp:
            fp.write(creds)

        # Create SSH Keys
        self._create_ssh_key(self.cluster_dir)

    def _create_ssh_key(self, target_dir):
        # ssh-keygen -t rsa -f <tgtdir>/.ssh/id_rsa -N ""
        sshdir = target_dir / ".ssh"

        if not sshdir.exists():
            sshdir.mkdir(mode=0o711)

            priv_key_file = sshdir / "id_rsa"

            subprocess.run(
                [
                    "ssh-keygen",
                    "-t",
                    "rsa",
                    "-f",
                    priv_key_file.as_posix(),
                    "-N",
                    "",
                    "-C",
                    "citc@mgmt",
                ],
                check=True,
            )
        else:
            # Directory already exists, no need to create it again
            pass

    def indent_text(self, text, indent_level):
        indent = '  ' * indent_level  # 2 spaces per indent level, adjust as needed
        return '\n'.join(indent + line if line else line for line in text.split('\n'))

    def _prepare_ghpc_filesystems(self):
        filesystems_yaml = []
        refs = []
        template = self.env.get_template('blueprint/filesystem_config.yaml.j2')

        for (count, mp) in enumerate(self.cluster.mount_points.order_by("mount_order")):
            storage_id = f"mount_num_{mp.id}"
            server_ip = "'$controller'" if mp.export in self.cluster.shared_fs.exports.all() else mp.export.server_name
            context = {
                'storage_id': storage_id,
                'server_ip': server_ip,
                'remote_mount': mp.export.export_name,
                'local_mount': mp.mount_path,
                'mount_options': mp.mount_options,
                'fs_type': mp.fstype_name
            }
            rendered_yaml = template.render(context)
            indented_yaml = self.indent_text(rendered_yaml, 1) # Indent as necessary...
            filesystems_yaml.append(indented_yaml)
            refs.append(context['storage_id'])

        return ("\n\n".join(filesystems_yaml), refs)

    def _prepare_ghpc_artifact_registry(self):
        if not getattr(self.cluster, "use_containers", False):
            return "", False

        artifact_registry_yaml = []
        template = self.env.get_template('blueprint/artifact_registry_config.yaml.j2')

        registries = self.cluster.container_registry_relations.exclude(status="d")

        has_registries = registries.exists()  # Check if any registries exist

        for registry in registries:
            # logger.info(f"Processing registry ID: {registry.id}, repo_mode: {registry.repo_mode}")

            registry.status = "i"
            registry.cloud_state = "nm"
            registry.save(update_fields=["status"])

            context = {
                "registry_id": f"registry_{registry.id}",
                "repo_mode": registry.repo_mode,
                "format": registry.format,
                "use_public_repository": registry.use_public_repository,
                "repo_mirror_url": registry.repo_mirror_url,
                "repo_username": registry.repo_username,
                "repo_password": registry.repo_password,
                "use_upstream_credentials": registry.use_upstream_credentials,
            }

            # logger.info(f"Registry Context: {json.dumps(context, indent=2)}")
            rendered_yaml = template.render(context)
            if not rendered_yaml.strip():
                logger.warning(f"Rendered YAML for registry {registry.id} (mode: {registry.repo_mode}) is EMPTY!")

            indented_yaml = self.indent_text(rendered_yaml, 1)
            artifact_registry_yaml.append(indented_yaml)

        return "\n\n".join(artifact_registry_yaml), has_registries

    def _prepare_ghpc_partitions(self, part_uses):
        partitions_yaml = []
        refs = []
        template = self.env.get_template('blueprint/partition_config.yaml.j2')
        uses_str = self._yaml_refs_to_uses(part_uses, indent_level=1)

        for part in self.cluster.partitions.all():
            disk_range = list(range(part.additional_disk_count))
            exclusive = 'True' if part.enable_placement or not part.enable_node_reuse else 'False'
            # The nodeset module defaults on_host_maintenance to TERMINATE, which
            # GCP rejects for non-preemptible e2 instances. Emit MIGRATE for e2
            # partitions instead. GPU nodes must keep TERMINATE (GPUs cannot
            # live-migrate). The partition form (forms.py ClusterPartitionForm.clean)
            # already refuses enable_placement for e2, so MIGRATE here can never
            # silently deactivate a placement group.
            machine_family = part.machine_type.split("-")[0]
            use_migrate_maintenance = (
                machine_family == "e2" and part.GPU_per_node == 0
            )
            context = {
                'part': part,
                'part_id': f"partition_{part.id}",
                'uses_str': uses_str,
                'cluster': self.cluster,
                'disk_range': disk_range,
                'exclusive': exclusive,
                'use_migrate_maintenance': use_migrate_maintenance,
            }
            rendered_yaml = template.render(context)
            indented_yaml = self.indent_text(rendered_yaml, 1)   # Same here
            partitions_yaml.append(indented_yaml)
            refs.append(context['part_id'])

        return ("\n\n".join(partitions_yaml), refs)

    def _prepare_cloudsql_yaml(self):
        if not self.cluster.use_cloudsql:
            return "", []
        template = self.env.get_template('blueprint/cloudsql_config.yaml.j2')
        context = {
            'cluster_id': self.cluster.cloud_id
        }
        rendered_yaml = template.render(context)
        indented_yaml = self.indent_text(rendered_yaml, 1)  # Adjust indent as necessary

        return indented_yaml, ['slurm-sql']

    def _yaml_refs_to_uses(self, use_list, indent_level=0):
        indent = '  ' * indent_level
        use_lines = [f"{indent}- {item}" for item in use_list]
        return "\n".join(use_lines)

    def _prepare_ghpc_yaml(self):
        try:
            yaml_file = self.cluster_dir / "cluster.yaml"
            project_id = json.loads(self.cluster.cloud_credential.detail)["project_id"]
            filesystems_yaml, filesystems_refs = self._prepare_ghpc_filesystems()
            partitions_yaml, partitions_refs = self._prepare_ghpc_partitions(filesystems_refs)
            artifact_registry_yaml, use_containers = self._prepare_ghpc_artifact_registry()
            # Before rendering: the registry bindings and container setup
            # below depend on it.
            self.use_containers = use_containers
            cloudsql_yaml, cloudsql_refs = self._prepare_cloudsql_yaml()

            # Use a template to generate the final YAML configuration
            template = self.env.get_template('blueprint/cluster_config.yaml.j2')
            controller_uses_refs = ["hpc_network"] + partitions_refs + filesystems_refs + cloudsql_refs
            context = {
                "project_id": project_id,
                "site_name": SITE_NAME,
                "slurm_cluster_name": self._slurm_cluster_name(),
                "filesystems_yaml": filesystems_yaml,
                "partitions_yaml": partitions_yaml,
                "artifact_registry_yaml": artifact_registry_yaml,
                "cloudsql_yaml": cloudsql_yaml,
                "cluster": self.cluster,
                "controller_uses": self._yaml_refs_to_uses(controller_uses_refs, indent_level=2),
                "login_uses": self._yaml_refs_to_uses(filesystems_refs, indent_level=2),
                "buckets_group_yaml": yaml.safe_dump(
                    [utils.resource_buckets_group(self.cluster.state_bucket)],
                    sort_keys=False,
                ),
                "uses_placement": self._uses_placement(),
                "uses_mig": self._uses_mig(),
                "registry_bindings_yaml": self._registry_bindings_yaml(),
                "controller_access_yaml": self._controller_access_yaml(),
                "startup_modules_yaml": self.indent_text(yaml.safe_dump(
                    [self._startup_module(role)
                     for role in ("controller", "login", "compute")],
                    sort_keys=False,
                ), 1),
            }
            rendered_yaml = template.render(context)

            # logger.debug("Generated YAML Output:\n" + rendered_yaml)

            if self.cluster.controller_node_image is not None:
                context["controller_image_yaml"] = f"""instance_image:
            family: image-{self.cluster.controller_node_image.family}
            project: {self.cluster.project_id}
            """

            if self.cluster.login_node_image is not None:
                context["login_image_yaml"] = f"""instance_image:
            family: image-{self.cluster.login_node_image.family}
            project: {self.cluster.project_id}
            """

            with yaml_file.open("w") as f:
                f.write(rendered_yaml)

        except Exception as e:
            logger.exception(f"Exception happened creating blueprint for cluster {self.cluster.name} - {e}")
            raise

    def _slurm_cluster_name(self):
        """Slurm's name for the cluster, which slurm-gcp starts every
        instance name with and the controller's name-scoped IAM role matches
        (service-account-profiles' instance_name_prefixes): up to 5 letters
        and digits of the cluster's name, then the last 5 hex digits of
        cloud_id's random suffix. Left to derive it from deployment_name,
        slurm-gcp takes its first 10 letters and digits, the same for
        "production-a" and "production-b"."""
        name = re.sub(r"^[^a-z]+|[^a-z0-9]", "",
                      self.cluster.name.lower())[:5] or "ofe"
        return name + self.cluster.cloud_id[-5:]

    # Each node role's setup, in order: scripts in
    # infrastructure_files/cluster_startup/scripts, run by the role's
    # startup-script module on the node's first boot (slurm-gcp skips
    # setup on later boots), so each must also be safe to run again.
    _ROLE_SCRIPTS = {
        "controller": ["node_setup", "spack_install", "spack_setup"],
        "login": ["node_setup", "dev_env", "spack_setup"],
        "compute": ["node_setup", "dev_env", "spack_setup"],
    }

    def _startup_module(self, role):
        """The startup-script module a node role boots from (its slurm
        module's startup script): the role's setup scripts, the container
        setup where jobs run containers, and on the controller the front
        end's C2 daemon, started last as it reports the cluster ready.
        startup-script uploads them to a bucket only the role's service
        account can read."""
        # Forms and the API validate spackdir, but Model.save() does not and
        # older rows are never revalidated, so check it again here.
        error = utils.validate_spack_dir(self.cluster.spackdir)
        if error:
            raise ValueError(f"Cluster {self.cluster.id}: {error}")
        startup_dir = (self.config["baseDir"] / "infrastructure_files"
                       / "cluster_startup")
        scripts = list(self._ROLE_SCRIPTS[role])
        if role in ("controller", "compute") and self.use_containers:
            scripts.append("containers")
        runners = []
        for script in scripts:
            runner = {"type": "shell", "destination": f"{script}.sh",
                      "source": str(startup_dir / "scripts" / f"{script}.sh")}
            if script.startswith("spack_"):
                runner["args"] = self.cluster.spackdir
            runners.append(runner)
        if role == "controller":
            runners += self._c2_daemon_runners(startup_dir / "c2_daemon")
        return {
            "id": f"{role}_startup",
            "source": "modules/scripts/startup-script",
            "settings": {
                "bucket_viewers": [
                    f"serviceAccount:$({self._SA_PROFILES[role]}"
                    ".service_account_email)"
                ],
                "runners": runners,
            },
        }

    def _c2_daemon_runners(self, c2_dir):
        """The C2 daemon, its configuration and its unit, then the runner
        that installs and starts it."""
        config = {
            "topic_path": c2.get_topic_path(),
            "subscription_path": c2.get_cluster_subscription_path(
                self.cluster.id),
            "cluster_id": self.cluster.id,
            # Job and install logs go to the front end's bucket, under
            # clusters/<id>/.
            "cluster_bucket": self.config["server"]["gcs_bucket"],
            "spack_path": self.cluster.spackdir,
        }
        return [
            {"type": "data", "destination": "/usr/local/sbin/ghpcfe_c2daemon.py",
             "source": str(c2_dir / "ghpcfe_c2daemon.py")},
            {"type": "data", "destination": "/usr/local/etc/ghpcfe_c2.yaml",
             "content": yaml.safe_dump(config, sort_keys=False)},
            {"type": "data", "destination": "/etc/systemd/system/ghpcfe_c2.service",
             "source": str(c2_dir / "ghpcfe_c2.service")},
            {"type": "shell", "destination": "c2_daemon_install.sh",
             "source": str(c2_dir / "install.sh")},
        ]

    def _run_ghpc(self):
        try:
            logger.info("Invoking gcluster create")
            utils.run_gcluster(
                self.cluster_dir, "create", "cluster.yaml", "-w",
                "--validation-level", "WARNING",
                credentials_file=self._get_credentials_file(),
            )
        except subprocess.CalledProcessError as cpe:
            logger.error("gcluster create failed", exc_info=cpe)
            raise

    def _gcluster_deploy_dir(self):
        """The deployment folder `gcluster create` wrote (deployment_name)."""
        return self.cluster.cloud_id

    def _get_tf_state_resource(self, state, filters):
        """Given a Terraform State json file, look for the Resource that matches
        each entry in the supplied filters dictionary.

        Returns each match
        """
        print(state["resources"])
        print(filters)

        def matches(x):
            try:
                for k, v in filters.items():
                    if x[k] != v:
                        return False
                return True
            except KeyError:
                return False

        return list(filter(matches, state["resources"]))

    def _create_model_instances_from_tf_state(self, state, filters):
        tf_resources = self._get_tf_state_resource(state, filters)
        print(tf_resources)

        if not tf_resources:
            logger.error(f"No resources found for filters: {filters}")
            return []

        tf_nodes = tf_resources[0].get("instances", [])
        if not tf_nodes:
            logger.error(f"No instances found for resource with filters: {filters}")
            return []

        def model_from_tf(tf):
            ci_kwargs = {
                "id": None,
                "cloud_credential": self.cluster.cloud_credential,
                "cloud_state": "m",
                "cloud_region": self.cluster.cloud_region,
                "cloud_zone": self.cluster.cloud_zone,
            }

            try:
                ci_kwargs["cloud_id"] = tf["attributes"]["name"]
                ci_kwargs["instance_type"] = tf["attributes"]["machine_type"]
            except KeyError:
                pass

            try:
                nic = tf["attributes"]["network_interface"][0]
                ci_kwargs["internal_ip"] = nic["network_ip"]
                ci_kwargs["public_ip"] = nic["access_config"][0]["nat_ip"]
            except (KeyError, IndexError):
                pass

            try:
                service_acct = tf["attributes"]["service_account"][0]
                ci_kwargs["service_account"] = service_acct["email"]
            except (KeyError, IndexError):
                pass

            # Check if a model with the same attributes exists
            try:
                existing_instance = ComputeInstance.objects.get(
                    internal_ip=ci_kwargs["internal_ip"]
                )
                # If the instance already exists, update its attributes
                for key, value in ci_kwargs.items():
                    setattr(existing_instance, key, value)
                existing_instance.save()
                return existing_instance  # Return the existing instance
            except ComputeInstance.DoesNotExist:
                # If the instance doesn't exist, create a new one
                return ComputeInstance(**ci_kwargs)

        return [model_from_tf(instance) for instance in tf_nodes]

    # Each node role's service-account-profiles module in cluster_config.yaml.j2.
    _SA_PROFILES = {"controller": "ctl_profile", "login": "lgn_profile",
                    "compute": "cmp_profile"}

    def _get_service_accounts(self, tf_state):
        """Each node role's service account, from its profile module's
        service_account_email output."""
        outputs = tf_state.get("outputs", {})
        return {
            role: outputs[f"service_account_email_{module}"]["value"]
            for role, module in self._SA_PROFILES.items()
        }

    def _uses_mig(self):
        """Whether the controller needs to manage instance groups, which
        grants it setMetadata on every instance in the project. The nodeset's
        AUTO provisioning engine puts only a pure-static nodeset, without
        placement or a reservation, in a managed instance group; every other
        nodeset uses bulkInsert."""
        return any(p.static_node_count > 0 and p.dynamic_node_count == 0
                   and not p.enable_placement and not p.reservation_name
                   for p in self.cluster.partitions.all())

    def _uses_placement(self):
        """Whether the controller needs placement-policy permissions: any
        partition with placement, or on a reservation (which can carry its
        own resource policies)."""
        return any(p.enable_placement or p.reservation_name
                   for p in self.cluster.partitions.all())

    def _registry_bindings_yaml(self):
        """artifact_registry_bindings for the controller and compute
        profiles: read access to each repository the cluster creates, which
        both pull containers from (scripts/containers.sh)."""
        if not getattr(self, "use_containers", False):
            return ""
        ids = [f"registry_{r.id}" for r in
               self.cluster.container_registry_relations.exclude(status="d")]
        if not ids:
            return ""
        lines = ["      artifact_registry_bindings:"]
        for rid in ids:
            lines += [f"        {rid}:",
                      "          location: $(vars.region)",
                      f"          repository_id: $({rid}.repository_id)",
                      "          role: roles/artifactregistry.reader"]
        return "\n".join(lines) + "\n"

    def _ofe_access_in_blueprint(self):
        """Whether the blueprint grants the controller what it needs from the
        front end (_controller_access_yaml). Only in the front end's own
        project: the cluster's credential cannot grant on another project's
        bucket or topic, so there the front end grants it after deploy
        instead (_apply_service_account_permissions)."""
        return self.cluster.project_id == self.config["server"]["gcp_project"]

    # The controller's access to the front end's bucket: objects under
    # clusters/<id>/ only (_logs_condition).
    _LOGS_ROLE = "roles/storage.objectUser"

    def _logs_condition(self):
        bucket = self.config["server"]["gcs_bucket"]
        return {
            "title": f"ofe-cluster-{self.cluster.id}-logs",
            "description": "Only this cluster's job and install logs",
            "expression": (
                f'resource.name.startsWith("projects/_/buckets/'
                f'{bucket}/objects/clusters/{self.cluster.id}/")'
            ),
        }

    def _controller_access_yaml(self):
        """The controller profile's settings for what its C2 daemon needs
        from the front end: writing job and install logs to its bucket,
        under clusters/<id>/ only, and its command-and-control topic and
        subscription. Granted in the blueprint, the controller boots only
        once the grants have propagated (the profile's service_account_email
        output waits for them), and Terraform removes them with the cluster.
        Login and compute nodes need nothing from the front end."""
        if not self._ofe_access_in_blueprint():
            return ""
        server = self.config["server"]
        settings = {
            "bucket_bindings": {"ofe_logs": {
                "bucket": server["gcs_bucket"],
                "role": self._LOGS_ROLE,
                "condition": self._logs_condition(),
            }},
            "pubsub_topic_bindings": {"ofe_c2": {
                "project": server["gcp_project"],
                "topic": c2.get_topic_path(),
                "role": "roles/pubsub.publisher",
            }},
            "pubsub_subscription_bindings": {"ofe_c2": {
                "project": server["gcp_project"],
                "subscription": c2.get_cluster_subscription_path(
                    self.cluster.id),
                "role": "roles/pubsub.subscriber",
            }},
        }
        text = yaml.safe_dump(settings, sort_keys=False)
        return "".join(f"      {line}\n" for line in text.splitlines())

    def _apply_service_account_permissions(self, service_accounts):
        """For a cluster in another project (see _ofe_access_in_blueprint),
        what the controller needs from the front end: its bucket, for logs,
        and command and control. Login and compute nodes need nothing from
        it."""
        if self._ofe_access_in_blueprint():
            return
        controller = service_accounts["controller"]
        # The same grant as in the front end's project, never bucket-wide:
        # the bucket also holds the front end's own configuration and
        # startup script.
        try:
            cloud_info.gcs_apply_bucket_acl(
                self.config["server"]["gcs_bucket"],
                f"serviceAccount:{controller}",
                permission=self._LOGS_ROLE,
                condition=self._logs_condition(),
            )
        except Exception as err:  # pylint: disable=broad-except
            message = (
                f"Could not grant the controller ({controller}) access to "
                f"the front end's bucket for its logs: {err}")
            logger.error(message)
            utils.note_in_log(self.cluster_dir, message)

        # Give Command & Control access
        try:
            c2.add_cluster_subscription_service_account(
                self.cluster.id, controller
            )
        except GCPPermissionDenied:
            logger.warning(
                "Permission Denied attempting to add IAM permissions for "
                "service account to PubSub Subscription/Topic.  Command and "
                "Control may not work.  Please grant the role of pubsub.admin "
                "to FrontEnd service account."
            )
            logger.error(
                "Cluster project differs from FrontEnd project.  C&C will "
                "not work."
            )

    def extract_and_update_registry_info(self, tf_state):
        """Extract repository_id and secret_id from terraform state and update existing ContainerRegistry models."""
        filters = {
            "type": "google_artifact_registry_repository",
        }
        tf_resources = self._get_tf_state_resource(tf_state, filters)

        if not tf_resources:
            logger.error("No repository resources found in terraform state.")
            return

        # Track updated registry IDs to prevent redundant updates
        updated_registry_ids = set()

        for resource in tf_resources:
            instances = resource.get("instances", [])
            for instance in instances:
                attributes = instance.get("attributes", {})
                repo_id = attributes.get("repository_id")

                # Construct secret_id directly based on the repo_id pattern
                secret_id = f"{repo_id}-secret" if repo_id else None

                if repo_id:
                    # Extract the numeric ID from the module name in tfstate
                    # Example: "module.registry_5" should extract "5"
                    module_name = resource.get("module", "")
                    match = re.search(r"module\.registry_(\d+)", module_name)
                    if match:
                        django_registry_id = int(match.group(1))
                        logger.info(f"Attempting to match registry ID: {django_registry_id} to repo_id: {repo_id}")

                        # Match by model ID (primary key)
                        registry = self.cluster.container_registry_relations.filter(id=django_registry_id).first()

                        if registry:
                            # Update repository_id if missing or different
                            if not registry.repository_id or registry.repository_id != repo_id:
                                registry.repository_id = repo_id  # Full name with unique identifier
                                registry.cloud_state = "nm"
                                registry.status = "i"
                                registry.save(update_fields=["status"])

                            # Update secret_id if missing or different
                            if secret_id and (not registry.secret_id or registry.secret_id != secret_id):
                                registry.secret_id = secret_id

                            # Set status to ready if both repository_id and secret_id are available
                            if registry.repository_id and registry.secret_id:
                                registry.cloud_state = "m"
                                registry.status = "r"
                                registry.save(update_fields=["status"])

                            # Save updates
                            registry.save()
                            logger.info(f"Updated registry '{registry.get_registry_url()}' with repository_id '{repo_id}' and secret_id '{secret_id}'.")
                            updated_registry_ids.add(registry.id)
                        else:
                            logger.warning(f"No existing ContainerRegistry found for Django registry ID '{django_registry_id}' in cluster {self.cluster.id}")
                    else:
                        logger.warning(f"Could not extract registry ID from module name: {module_name}")

        # Log info about missing registries if any
        if not updated_registry_ids:
            logger.warning("No ContainerRegistry entries were updated with repository or secret information.")

    def _deploy_cluster(self):
        terraform_dir = self.get_terraform_dir()

        # Create C&C Subscription
        c2.create_cluster_subscription(self.cluster.id)

        extra_env = {
            "GOOGLE_APPLICATION_CREDENTIALS": self._get_credentials_file()
        }
        try:
            logger.info("Invoking gcluster deploy")
            utils.deploy_deployment(
                self.cluster_dir, self._gcluster_deploy_dir(),
                self.cluster.state_bucket, self._get_credentials_file(),
            )

            # The deploy succeeded, so the cluster's resources exist. Record
            # that before anything below can fail (reading the state back,
            # registry or node bookkeeping), so the cluster stays managed.
            self.cluster.internal_name = self.cluster.name
            self.cluster.cloud_state = "m"
            self.cluster.save()

            # Look for Management and Login Nodes in the Terraform state
            # (read-only; gcluster deploy leaves the group initialised)
            state = utils.get_terraform_state(terraform_dir, extra_env)

            # Extract and save Artifact Registry repository and secret information (if any)
            self.extract_and_update_registry_info(state)

            # Apply Perms to the service accounts
            try:
                service_accounts = self._get_service_accounts(state)
                self._apply_service_account_permissions(service_accounts)
            except Exception as e:
                # Be nicer to the user and continue creating cluster
                logger.warning(f"An error occurred while applying permissions to service accounts: {e}")


            # Cluster initialization is now running. Stamp the start time
            # so a bootstrap that stalls (controller never reports ready)
            # can be surfaced instead of spinning on "initialising".
            self.cluster.status = "i"
            self.cluster.initialization_started = timezone.now()
            self.cluster.save()

            # Filters for Management Nodes (Controller)
            mgmt_filters = {
                "module": "module.slurm_controller",
                "type": "google_compute_instance_from_template",
                "name": "controller",
            }
            mgmt_nodes = self._create_model_instances_from_tf_state(
                state,
                mgmt_filters,
            )
            if len(mgmt_nodes) != 1:
                logger.warning(
                    "Found %d controller nodes, there should be only 1",
                    len(mgmt_nodes),
                )
            if len(mgmt_nodes):
                node = mgmt_nodes[0]
                node.save()
                self.cluster.controller_node = node
                logger.info(
                    "Created cluster controller node with IP address %s",
                    node.public_ip if node.public_ip else node.internal_ip,
                )

            # Filters for Login Nodes
            login_filters = {
                "module": 'module.slurm_controller.module.login["slurm-login"].module.instance',
                "type": "google_compute_instance_from_template",
                "name": "slurm_instance",
            }
            login_nodes = self._create_model_instances_from_tf_state(
                state,
                login_filters,
            )
            if len(login_nodes) != self.cluster.num_login_nodes:
                logger.warning(
                    "Found %d login nodes, expected %d from config",
                    len(login_nodes),
                    self.cluster.num_login_nodes,
                )
            for lnode in login_nodes:
                lnode.cluster_login = self.cluster
                lnode.save()
                logger.info(
                    "Created login node with IP address %s",
                    lnode.public_ip
                    if lnode.public_ip
                    else lnode.internal_ip,
                )

            # Set up Spack Install location
            self._configure_spack_install_loc()

            self.cluster.save()

        except subprocess.CalledProcessError as err:
            # We can error during provisioning, in which case Terraform
            # doesn't tear things down. Either gcluster deploy failed
            # (run_gcluster logged its output) or reading the state back did
            # (stderr).
            logger.error("Deploying cluster %s failed", self.cluster.id,
                         exc_info=err)
            if err.stderr:
                logger.info("stderr:\n%s\n",
                            err.stderr.decode("utf-8", errors="replace"))
            raise

    def _destroy_cluster(self):
        controller_sa = None
        never_deployed = self._never_deployed()
        try:
            self.cluster.status = "t"
            self.cluster.cloud_state = "dm"
            self.cluster.save()

            if never_deployed:
                logger.info("Cluster %s was never deployed; nothing for"
                            " gcluster to destroy", self.cluster.id)
            else:
                logger.info("Invoking gcluster destroy")
                utils.destroy_deployment(
                    self.cluster_dir, self._gcluster_deploy_dir(),
                    self.cluster.state_bucket, self._get_credentials_file(),
                )

            # Dynamic compute nodes are created directly via the GCP API by
            # slurm-gcp at job-schedule time, so they are not in Terraform state
            # and can survive the destroy above (still running and billing).
            # Sweep any that carry this cluster's Slurm label.
            self._sweep_orphaned_compute_nodes()

            # Mark Container Registry objects as deleted
            registries = ContainerRegistry.objects.filter(cluster=self.cluster)
            registry_count = 0
            for registry in registries:
                registry.status = "d"
                registry.save(update_fields=["status"])
                registry_count += 1

            # A cluster whose deploy failed early has no controller node.
            if self.cluster.controller_node:
                controller_sa = self.cluster.controller_node.service_account
                self.cluster.controller_node.delete()
            self.cluster.login_nodes.all().delete()
            # Refresh so our python object gets the SET_NULL's from the above
            # deletes
            self.cluster = Cluster.objects.get(id=self.cluster.id)

            self.cluster.status = "d"
            self.cluster.cloud_state = "xm"
            self.cluster.save()
        except Exception as err:  # pylint: disable=broad-except
            # Some resources may remain. "Error" offers Destroy again rather
            # than leaving the cluster stuck in "Terminating".
            self.cluster.status = "e"
            self.cluster.cloud_state = "um"
            self.cluster.save(update_fields=["status", "cloud_state"])
            logger.error("Destroying cluster %s failed", self.cluster.id,
                         exc_info=err)
            raise

        # The cluster is gone; its C2 subscription and the front end's
        # grants to its controller are only bookkeeping, so a failure to
        # remove them must not mark the cluster failed again. In the front
        # end's project Terraform removed the grants with the cluster.
        cross_project = not self._ofe_access_in_blueprint()
        try:
            c2.delete_cluster_subscription(
                self.cluster.id, controller_sa if cross_project else None)
        except Exception as err:  # pylint: disable=broad-except
            logger.warning("Could not delete the C2 subscription of cluster"
                           " %s: %s", self.cluster.id, err)
        if cross_project and controller_sa:
            try:
                cloud_info.gcs_remove_bucket_member(
                    self.config["server"]["gcs_bucket"],
                    f"serviceAccount:{controller_sa}")
            except Exception as err:  # pylint: disable=broad-except
                logger.warning("Could not remove cluster %s's controller from"
                               " the front end's bucket: %s",
                               self.cluster.id, err)
        logger.info("gcluster destroy completed")

    def _never_deployed(self):
        """Whether a cluster that is "New" ("nm") never got as far as
        `gcluster deploy`: start_cluster failed before or during `gcluster
        create`, so there is no deployment folder and its gcluster.log
        records no deploy. Without that log (a rebuilt server) there is no
        telling, so it is not assumed."""
        if self.cluster.cloud_state != "nm":
            return False
        deploy_dir = self._gcluster_deploy_dir()
        if not deploy_dir:
            # No deployment name, so gcluster never deployed it (the
            # cluster's form was never saved).
            return True
        if (self.cluster_dir / deploy_dir).exists():
            return False
        try:
            log = (self.cluster_dir / utils.GCLUSTER_LOG).read_text(
                encoding="utf-8", errors="replace")
        except OSError:
            return False
        return "\n$ gcluster deploy " not in log

    def _sweep_orphaned_compute_nodes(self):
        """Delete any leftover compute instances still labelled for this cluster.

        Best-effort safety net: slurm-gcp creates burst compute nodes directly
        through the GCP API, so they are not tracked by Terraform and a destroy
        (or the controller dying mid-teardown) can leave them running. Failures
        here must never break teardown, which has already completed.
        """
        try:
            from google.cloud import compute_v1
            from google.oauth2 import service_account

            project_id = self.cluster.project_id
            cluster_name = self.cluster.cloud_id
            if not project_id or not cluster_name:
                return

            credentials = service_account.Credentials.from_service_account_info(
                json.loads(self.cluster.cloud_credential.detail)
            )
            client = compute_v1.InstancesClient(credentials=credentials)
            request = compute_v1.AggregatedListInstancesRequest(
                project=project_id,
                filter=f"labels.slurm_cluster_name={cluster_name}",
                return_partial_success=True,
            )

            deleted = 0
            for zone_scope, scoped in client.aggregated_list(request=request):
                for instance in getattr(scoped, "instances", []) or []:
                    # Skip nodes GCP is already tearing down.
                    if instance.status in ("STOPPING", "TERMINATED"):
                        continue
                    zone = zone_scope.split("/")[-1]
                    logger.warning(
                        "Deleting orphaned compute node %s in %s "
                        "(cluster %s left it running after destroy)",
                        instance.name, zone, cluster_name,
                    )
                    # One failed delete (transient API error, node already
                    # going away) must not abandon the rest of the sweep.
                    try:
                        client.delete(
                            project=project_id, zone=zone, instance=instance.name
                        )
                        deleted += 1
                    except Exception as delete_err:  # noqa: BLE001
                        logger.warning(
                            "Failed to delete orphaned node %s in %s: %s",
                            instance.name, zone, delete_err,
                        )

            if deleted:
                logger.warning(
                    "Swept %d orphaned compute node(s) for cluster %s",
                    deleted, cluster_name,
                )
        except Exception as err:  # noqa: BLE001 - best-effort cleanup
            logger.warning(
                "Orphaned compute node sweep failed for cluster %s: %s",
                self.cluster.cloud_id, err,
            )

    def _configure_spack_install_loc(self):
        """Configures the spack_install field.
        Could point to an existing install, if paths match appropriately,
        otherwise, create a new DB entry.
        """
        cluster_spack_dir = self.cluster.spackdir
        # Find the mount point that best matches our spack dir
        spack_mp = None
        for mp in self.cluster.mount_points.order_by("mount_order"):
            if cluster_spack_dir.startswith(mp.mount_path):
                spack_mp = mp

        if not spack_mp:
            logger.error(
                "Cannot find a mount_point matching configured spack path %s",
                cluster_spack_dir,
            )
            return

        partial_path = cluster_spack_dir[len(spack_mp.mount_path) + 1 :]
        # Now we have a Mount Point, Find app Install locs with that MP's export
        possible_apps = ApplicationInstallationLocation.objects.filter(
            fs_export=spack_mp.export
        ).filter(path=partial_path)
        if possible_apps:
            self.cluster.spack_install = possible_apps[0]
        else:
            # Need to create a new entry
            self.cluster.spack_install = ApplicationInstallationLocation(
                fs_export=spack_mp.export, path=partial_path
            )
            self.cluster.spack_install.save()
        self.cluster.save()

    def get_app_install_loc(self, install_path):
        my_mp = None
        for mp in self.cluster.mount_points.order_by("mount_order"):
            if install_path.startswith(mp.mount_path):
                my_mp = mp

        if not my_mp:
            logger.warning(
                "Unable to find a mount_point matching path %s", install_path
            )
            return None

        partial_path = install_path[len(my_mp.mount_path) + 1 :]
        possible_apps = ApplicationInstallationLocation.objects.filter(
            fs_export=my_mp.export
        ).filter(path=partial_path)
        if possible_apps:
            return possible_apps[0]
        else:
            # Need to create a new entry
            install_loc = ApplicationInstallationLocation(
                fs_export=my_mp.export, path=partial_path
            )
            install_loc.save()
            return install_loc

    def get_terraform_dir(self):
        return self.cluster_dir / self.cluster.cloud_id / "primary"
