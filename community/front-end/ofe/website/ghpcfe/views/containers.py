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

import json
import logging
import uuid
from django.http import JsonResponse
from django.shortcuts import get_object_or_404
from django.views import View
from django.shortcuts import redirect
from django.contrib import messages
from django.contrib.auth.views import redirect_to_login
from django.core.exceptions import PermissionDenied
from django.db import transaction
from django.urls import reverse
from google.cloud.devtools import cloudbuild_v1
from google.cloud import artifactregistry_v1
from google.cloud import secretmanager
from google.oauth2 import service_account
from google.api_core import exceptions
from google.protobuf import duration_pb2
from ..models import ContainerRegistry
from ..forms import PullContainerForm
from ..permissions import (
    ClusterAdminRequiredMixin,
    LoginRequiredMixin,
    filter_registries_for_user,
)
from .view_utils import container_images_cache, RegistryDataHelper
from ..views.asyncview import BackendAsyncView
from asgiref.sync import sync_to_async

logger = logging.getLogger(__name__)

""" containers.py """


class PullToArtifactRegistryView(BackendAsyncView):
    """
    Async view to pull an image from a remote repository into GCP Artifact Registry using Cloud Build.
    """

    @sync_to_async
    def is_duplicate_request(self, registry, source_uri, container_tag):
        normalized_dest = self.normalize_dest_image_sync(registry, source_uri, container_tag)
        for build in registry.build_info or []:
            if build["dest_image"] == normalized_dest and build["status"] in ("s", "i"):
                return True
        return False

    @staticmethod
    def _parse_source_uri(source_uri):
        cleaned = source_uri.strip().split("://", 1)[-1].lstrip("/")
        first_part = cleaned.split("/", 1)[0]
        if "/" in cleaned and (
            "." in first_part
            or ":" in first_part
            or first_part.lower() == "localhost"
        ):
            return cleaned, first_part
        return cleaned, "docker.io"

    @staticmethod
    def normalize_dest_image_sync(registry, source_uri, tag):
        cleaned_source, source_domain = (
            PullToArtifactRegistryView._parse_source_uri(source_uri)
        )
        normalized_source = "".join(ch for ch in source_domain if ch.isalnum())

        last_component = cleaned_source.rsplit("/", 1)[-1]
        if ":" in last_component:
            image_name, source_label = last_component.rsplit(":", 1)
        else:
            image_name, source_label = last_component, "latest"

        tag = (tag or "").strip() or "latest"
        image_name = f"{normalized_source}-{image_name}-{source_label}".lower()
        registry_url = registry.get_registry_url().split("://", 1)[-1]
        return f"{registry_url}/{image_name}:{tag}"

    async def post(self, request, registry_id):
        if not await sync_to_async(lambda: request.user.is_authenticated)():
            return redirect_to_login(
                reverse("registry-detail", kwargs={"pk": registry_id})
            )
        await self.test_user_is_cluster_admin(request.user)
        registry = await sync_to_async(get_object_or_404)(ContainerRegistry, id=registry_id)
        form = PullContainerForm(request.POST)
        if form.is_valid():
            data = form.cleaned_data
            source_uri = data.get("source_uri")
            container_tag = data.get("container_tag")
            repo_username = data.get("repo_username")
            repo_password = data.get("repo_password")

            # Properly wrapped duplicate check
            if await self.is_duplicate_request(registry, source_uri, container_tag):
                messages.error(request, "Duplicate image/tag detected. Already pulled.")
                return redirect(reverse("registry-detail", args=[registry.id]))

            await self.create_task(
                "Pull Container via Cloud Build",
                registry, source_uri, container_tag,
                repo_username, repo_password
            )
            messages.success(request, "Pull operation started successfully.")
            return redirect(reverse("registry-detail", args=[registry.id]))
        else:
            for errors in form.errors.values():
                for err in errors:
                    messages.error(request, err)
            return redirect(reverse("registry-detail", args=[registry.id]))

    def cmd(self, unused_task_id, unused_token, registry, source_uri, tag, registry_username, registry_password):
        build_id = "unknown"
        dest_image = ""
        secret_name = None
        sm_client = None
        cleaned_tag = (tag or "").strip() or "latest"
        record = {
            "build_id": build_id,
            "status": "i",
            "dest_image": dest_image,
            "source_image": source_uri,
            "name": "",
            "tags": cleaned_tag,
        }
        try:
            cleaned_source, source_repo = self._parse_source_uri(source_uri)
            dest_image = self.normalize_dest_image_sync(
                registry, cleaned_source, cleaned_tag
            )
            record["dest_image"] = dest_image
            record["name"] = dest_image.rsplit("/", 1)[-1].split(":", 1)[0]
            logger.info("Destination image: %s", dest_image)

            credential_info = json.loads(registry.cluster.cloud_credential.detail)
            credentials = service_account.Credentials.from_service_account_info(credential_info)
            scoped_credentials = credentials.with_scopes(["https://www.googleapis.com/auth/cloud-platform"])
            client = cloudbuild_v1.CloudBuildClient(credentials=scoped_credentials)
            project_id = registry.get_project_id()

            build_steps = []
            build_kwargs = {
                "timeout": duration_pb2.Duration(seconds=3600),
                "options": cloudbuild_v1.BuildOptions(
                    machine_type=cloudbuild_v1.BuildOptions.MachineType.E2_HIGHCPU_8
                ),
            }
            if registry_username and registry_password:
                sa_email = credential_info.get("client_email")
                if not sa_email:
                    raise ValueError(
                        "Service account email is required for authenticated registry pulls."
                    )
                sm_client = secretmanager.SecretManagerServiceClient(
                    credentials=scoped_credentials
                )
                secret_id = f"ofe-pull-{uuid.uuid4().hex[:16]}"
                # Secret expires automatically after 3h (covering queue time
                # plus the 1h build timeout) and is deleted immediately below
                # if starting the build fails.
                created = sm_client.create_secret(
                    parent=f"projects/{project_id}",
                    secret_id=secret_id,
                    secret={
                        "replication": {"automatic": {}},
                        "ttl": duration_pb2.Duration(seconds=10800),
                    },
                )
                secret_name = created.name
                version = sm_client.add_secret_version(
                    parent=secret_name,
                    payload={"data": registry_password.encode("utf-8")},
                )
                build_steps = [
                    cloudbuild_v1.BuildStep(
                        name="gcr.io/cloud-builders/docker",
                        entrypoint="bash",
                        secret_env=["REGISTRY_PASSWORD"],
                        args=[
                            "-c",
                            # Double '$' escapes Cloud Build template substitution
                            # so bash receives literal env/positional values.
                            'printf "%s" "$$REGISTRY_PASSWORD" | docker login --username="$$1" --password-stdin -- "$$2"',
                            "docker-login",  # $0 placeholder for bash -c
                            registry_username.replace("$", "$$"),
                            source_repo.replace("$", "$$"),
                        ],
                    )
                ]
                build_kwargs["available_secrets"] = cloudbuild_v1.Secrets(
                    secret_manager=[
                        cloudbuild_v1.SecretManagerSecret(
                            version_name=version.name,
                            env="REGISTRY_PASSWORD",
                        )
                    ]
                )
                sa_project_id = credential_info.get("project_id") or project_id
                build_kwargs["service_account"] = (
                    f"projects/{sa_project_id}/serviceAccounts/{sa_email}"
                )
                # Cloud Build requires an explicit logging mode when a custom
                # service_account is configured.
                build_kwargs["options"] = cloudbuild_v1.BuildOptions(
                    machine_type=cloudbuild_v1.BuildOptions.MachineType.E2_HIGHCPU_8,
                    logging=cloudbuild_v1.BuildOptions.LoggingMode.CLOUD_LOGGING_ONLY,
                )

            escaped_source = cleaned_source.replace("$", "$$")
            escaped_dest = dest_image.replace("$", "$$")
            build_steps.extend([
                cloudbuild_v1.BuildStep(
                    name="gcr.io/cloud-builders/docker",
                    args=["pull", "--", escaped_source],
                ),
                cloudbuild_v1.BuildStep(
                    name="gcr.io/cloud-builders/docker",
                    args=["tag", "--", escaped_source, escaped_dest],
                ),
                cloudbuild_v1.BuildStep(
                    name="gcr.io/cloud-builders/docker",
                    args=["push", "--", escaped_dest],
                ),
            ])

            build = cloudbuild_v1.Build(steps=build_steps, **build_kwargs)
            operation = client.create_build(project_id=project_id, build=build)

            build_id = (
                operation.metadata.build.id
                if operation.metadata and operation.metadata.build
                else "unknown"
            )
            record["build_id"] = build_id

        except Exception as err:  # pylint: disable=broad-except
            logger.error("Failed to start pull operation: %s", err, exc_info=True)
            if sm_client and secret_name:
                try:
                    sm_client.delete_secret(name=secret_name)
                except Exception:  # pylint: disable=broad-except
                    logger.warning(
                        "Failed to remove temporary secret %s",
                        secret_name,
                        exc_info=True,
                    )
            record["status"] = "f"

        with transaction.atomic():
            fresh_registry = ContainerRegistry.objects.select_for_update().get(
                pk=registry.pk
            )
            updated_builds = list(fresh_registry.build_info or [])
            updated_builds.append(record)
            fresh_registry.build_info = updated_builds
            fresh_registry.save(update_fields=["build_info"])
            registry.build_info = updated_builds


class ContainerBuildStatusView(LoginRequiredMixin, View):
    def get(self, request, registry_id):
        registry = get_object_or_404(
            filter_registries_for_user(
                ContainerRegistry.objects.all(), request.user
            ),
            id=registry_id,
        )
        # Build a dict mapping build_id to status
        build_statuses = {}
        for info in registry.build_info:
            build_id = info.get("build_id", "unknown")
            status = info.get("status", "n")
            build_statuses[build_id] = status
        return JsonResponse({"build_statuses": build_statuses})


class GetContainerImagesView(LoginRequiredMixin, View):
    """View to fetch container images dynamically based on selected registry"""

    def get(self, request, registry_id, *args, **kwargs):
        try:
            registry = filter_registries_for_user(
                ContainerRegistry.objects.all(), request.user
            ).get(id=registry_id)
        except ContainerRegistry.DoesNotExist:
            return JsonResponse({"error": "Registry not found"}, status=404)

        helper = RegistryDataHelper(request, registry)
        container_images, _ = helper.get_data()

        return JsonResponse(container_images, safe=False)


class DeleteContainerView(ClusterAdminRequiredMixin, View):
    """
    Deletes the entire Docker package (all digests) from Artifact Registry,
    and removes the corresponding builds from ContainerRegistry.build_info.
    """

    def handle_no_permission(self):
        if not self.request.user.is_authenticated:
            return redirect_to_login(
                reverse(
                    "registry-detail",
                    kwargs={"pk": self.kwargs["registry_id"]},
                )
            )
        return super().handle_no_permission()

    def post(self, request, registry_id, image_name):
        registry = get_object_or_404(ContainerRegistry, id=registry_id)

        logger.info("User requested to delete the ENTIRE Docker image: %s", image_name)

        # 1) Convert '.../dockerImages/...@sha256:...' to '.../packages/<NAME>'
        #    and validate it belongs to this registry before loading credentials.
        package_resource = image_name.replace("/dockerImages/", "/packages/")
        logger.info("Replaced 'dockerImages' -> 'packages': %s", package_resource)

        no_digest_package = package_resource.split("@", 1)[0]
        logger.info("Final package resource (no digest): %s", no_digest_package)

        expected_prefix = (
            f"projects/{registry.get_project_id()}"
            f"/locations/{registry.cluster.cloud_region}"
            f"/repositories/{registry.repository_id}/packages/"
        )
        if not no_digest_package.startswith(expected_prefix):
            raise PermissionDenied("Package does not belong to this registry.")
        package_name_only = no_digest_package[len(expected_prefix):]
        if (
            not package_name_only
            or "/" in package_name_only
            or package_name_only in (".", "..")
        ):
            raise PermissionDenied("Invalid package name.")
        logger.info("Extracted package name only: %s", package_name_only)

        # 2) Load credentials
        try:
            credential_info = json.loads(registry.cluster.cloud_credential.detail)
            credentials = service_account.Credentials.from_service_account_info(credential_info)
            client = artifactregistry_v1.ArtifactRegistryClient(credentials=credentials)
        except Exception as e:
            logger.exception("Failed to load Artifact Registry credentials.")
            messages.error(request, f"Invalid or missing cloud credentials: {e}")
            return redirect("registry-detail", pk=registry_id)

        # 3) Delete the entire package (removing all versions/digests)
        try:
            client.delete_package(name=no_digest_package)
            messages.success(request, "Deleted entire container package successfully.")
            logger.info("Successfully deleted package %s", no_digest_package)
        except exceptions.NotFound:
            logger.warning("Package resource not found: %s", no_digest_package, exc_info=True)
            messages.error(request, "Package not found in Artifact Registry.")
        except exceptions.PermissionDenied:
            logger.warning("Permission denied while deleting package: %s", no_digest_package, exc_info=True)
            messages.error(request, "You do not have permission to delete this container.")
        except Exception as e:
            logger.error("Error deleting package '%s': %s", no_digest_package, e, exc_info=True)
            messages.error(request, f"Error deleting image: {e}")
            return redirect("registry-detail", pk=registry_id)

        # 4) Remove matching build_info entries whose normalized destination
        #    package name matches `package_name_only`.
        old_build_info = registry.build_info or []
        new_build_info = []
        removed_count = 0

        for build in old_build_info:
            dest_image = build.get("dest_image", "")
            dest_package = RegistryDataHelper.normalize_image(dest_image).rsplit(
                "/", 1
            )[-1]
            if dest_package == package_name_only:
                logger.info("Removing build %s referencing package %s from registry ID %s",
                            build.get("build_id"), package_name_only, registry.id)
                removed_count += 1
            else:
                new_build_info.append(build)

        if removed_count > 0:
            registry.build_info = new_build_info
            registry.save(update_fields=["build_info"])
            logger.info("Removed %d build_info entries for package %s", removed_count, package_name_only)

        return redirect("registry-detail", pk=registry_id)
