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

""" jobs.py """

from decimal import Decimal
from rest_framework import viewsets
from rest_framework.permissions import IsAuthenticated
from django.contrib.auth.mixins import LoginRequiredMixin
from django.contrib.auth.views import redirect_to_login
from django.contrib import messages
from django.core.exceptions import PermissionDenied
from django.db import transaction
from django.http import Http404, HttpResponseRedirect
from django.urls import reverse, reverse_lazy
from django.views import generic
from django.shortcuts import get_object_or_404
from ..permissions import (
    SuperUserRequiredMixin,
    filter_applications_for_user,
    filter_clusters_for_user,
    filter_jobs_for_user,
)
from ..models import Application, Job, Cluster, ContainerJob, User
from ..serializers import JobSerializer
from ..forms import JobForm, ContainerJobForm
from ..cluster_manager import c2, cloud_info, utils
from .view_utils import GCSFile, StreamingFileView, RegistryDataHelper
import logging

logger = logging.getLogger(__name__)

_QUOTA_ROUNDING_TOLERANCE = Decimal("0.005")
_JOB_COST_QUANT = Decimal("0.001")
_JOB_ALREADY_SUBMITTED_ERROR = (
    "Job has already been submitted and cannot be started again."
)


def _check_user_quota(user, job_cost, exclude_job_cost=Decimal(0)):
    """Return an error string if user cannot afford job_cost, else None."""
    if user.quota_type == "u":
        return None
    if user.quota_type == "l":
        current_spend = user.total_spend() - exclude_job_cost
        quota_remaining = user.quota_amount - current_spend
        # Fudge to nearest cent to avoid "apparently equal" issues in user
        # display
        if job_cost > (quota_remaining + _QUOTA_ROUNDING_TOLERANCE):
            return (
                "Error: Insufficient quota remaining (have "
                f"${quota_remaining:0.2f}, job would require "
                f"${job_cost:0.2f})"
            )
        return None
    return "Error: Cannot submit job. User quota disabled"


def _check_submission_user(user, job_cost, exclude_job_cost=Decimal(0)):
    """Return (login_uid, error_message) for user submitting job_cost."""
    quota_error = _check_user_quota(
        user, job_cost, exclude_job_cost=exclude_job_cost
    )
    if quota_error is not None:
        return None, quota_error
    try:
        return user.socialaccount_set.first().uid, None
    except AttributeError:
        if user.is_superuser:
            return "0", None
        return (
            None,
            "You are not signed in with a Google Account. "
            "This is required for job submission.",
        )


def _save_and_submit_job(view, form):
    """Quantize job_cost, check user & quota atomically, save, and dispatch."""
    view.object.job_cost = (
        view.object.node_price
        * view.object.number_of_nodes
        * view.object.wall_clock_time_limit
        / Decimal(60)
    ).quantize(_JOB_COST_QUANT)

    with transaction.atomic():
        locked_user = User.objects.select_for_update().get(
            pk=view.request.user.pk
        )
        user_uid, submit_error = _check_submission_user(
            locked_user, view.object.job_cost
        )
        if not submit_error:
            view.object.status = "p"
            view.object.save()
    if submit_error:
        form.add_error(None, submit_error)
        return view.form_invalid(form)
    try:
        BackendJobRun.dispatch_job(view.object, user_uid)
    except Exception:
        try:
            Job.objects.filter(
                pk=view.object.pk, user=view.request.user, status="p"
            ).delete()
        except Exception:  # pylint: disable=broad-except
            logger.exception(
                "Failed to delete unsubmitted job %s after dispatch error",
                view.object.pk,
            )
        raise
    messages.success(view.request, "Job sent to Cluster")
    return HttpResponseRedirect(
        reverse("job-detail", kwargs={"pk": view.object.pk})
    )


def _clusters_for_app_and_user(app, user):
    """Return clusters where app is available and user is authorized."""
    if app.install_loc:
        qs = app.install_loc.clusters_using.all()
    else:
        qs = Cluster.objects.filter(id=app.cluster_id)
    return filter_clusters_for_user(qs, user)


def _build_job_form_data(user, cluster, **extra):
    """Build JSON-serializable partition limit and quota data for job forms."""
    partition_limits = {
        str(partition.id): {
            "vcpu": partition.vCPU_per_node,
            "nodes": partition.dynamic_node_count
            + partition.static_node_count,
        }
        for partition in cluster.partitions.all()
    }
    data = {
        "partition_limits": partition_limits,
        "user_quota_type": user.quota_type,
        "user_quota_remaining": str(user.quota_remaining()),
    }
    data.update(extra)
    return data


class JobListView(LoginRequiredMixin, generic.ListView):
    """Custom ListView for Job model"""

    template_name = "job/list.html"

    def get_queryset(self):
        return filter_jobs_for_user(Job.objects.all(), self.request.user)

    def get_context_data(self, *args, **kwargs):
        loading = 0
        jobs = self.get_queryset()
        for job in jobs:
            if job.status in ["p", "q", "d", "r", "u"]:
                loading = 1
                break
        context = super().get_context_data(*args, **kwargs)
        context["loading"] = loading
        context["navtab"] = "job"
        return context


class JobDetailView(LoginRequiredMixin, generic.DetailView):
    """Custom DetailView for Job model"""

    model = Job
    template_name = "job/detail.html"

    def get_queryset(self):
        return filter_jobs_for_user(super().get_queryset(), self.request.user)

    def get_context_data(self, **kwargs):
        context = super().get_context_data(**kwargs)
        context["navtab"] = "job"
        return context


class JobCreateView(LoginRequiredMixin, generic.ListView):
    """Custom CreateView for Job model"""

    template_name = "job/select_cluster.html"
    model = Cluster

    def _get_application(self):
        return get_object_or_404(
            filter_applications_for_user(
                Application.objects.all(), self.request.user
            ),
            pk=self.kwargs["app"],
        )

    def get_queryset(self):
        # Select clusters which are valid for this application and user
        app = self._get_application()
        return _clusters_for_app_and_user(app, self.request.user)

    def get_context_data(self, **kwargs):
        context = super().get_context_data(**kwargs)
        context["application"] = self._get_application()
        context["navtab"] = "job"
        return context

    def render_to_response(self, context, **response_kwargs):
        """Redirect automatically if only one cluster is available."""
        if len(self.object_list) == 1:
            cluster_id = self.object_list[0].id
            return HttpResponseRedirect(
                reverse(
                    "job-create-2",
                    kwargs={"app": self.kwargs["app"], "cluster": cluster_id},
                )
            )
        else:
            return super().render_to_response(context, **response_kwargs)

    def post(self, request, app):
        """Handle form submission to select a cluster."""
        raw_cluster_id = request.POST.get("cluster")
        try:
            cluster_id = int(raw_cluster_id)
        except (TypeError, ValueError) as exc:
            raise Http404("Cluster not found") from exc
        cluster = get_object_or_404(self.get_queryset(), pk=cluster_id)
        return HttpResponseRedirect(
            reverse(
                "job-create-2",
                kwargs={"app": self.kwargs["app"], "cluster": cluster.pk},
            )
        )


class JobCreateView2(LoginRequiredMixin, generic.CreateView):
    """Custom CreateView for Job model"""

    template_name = "job/create_form.html"

    def _get_authorized_app_and_cluster(self):
        if not hasattr(self, "_authorized_app_and_cluster"):
            application = get_object_or_404(
                filter_applications_for_user(
                    Application.objects.all(), self.request.user
                ),
                pk=self.kwargs["app"],
            )
            cluster = get_object_or_404(
                _clusters_for_app_and_user(application, self.request.user),
                pk=self.kwargs["cluster"],
            )
            self._authorized_app_and_cluster = (application, cluster)
        return self._authorized_app_and_cluster

    def get_form_class(self):
        """Dynamically return the correct form based on application type"""
        application, _ = self._get_authorized_app_and_cluster()
        if hasattr(application, "containerapplication"):
            return ContainerJobForm
        return JobForm

    def form_valid(self, form):
        application, cluster = self._get_authorized_app_and_cluster()
        self.object = form.save(commit=False)
        if (
            self.object.cluster_id != cluster.pk
            or self.object.application_id != application.pk
            or self.object.partition is None
            or self.object.partition.cluster_id != cluster.pk
        ):
            raise PermissionDenied()
        self.object.user = self.request.user

        # Can't trust client side input for these... (bad user, no cookie)
        # self.object.node_price = self.request.POST.get('node_price')
        # self.object.job_cost = self.request.POST.get('job_cost')
        cluster = self.object.cluster
        instance_type = self.object.partition.machine_type

        try:
            node_price_float = cloud_info.get_instance_pricing(
                "GCP",
                cluster.cloud_credential.detail,
                cluster.cloud_region,
                cluster.cloud_zone,
                instance_type,
            )
            self.object.node_price = Decimal(node_price_float)
            logger.debug(
                "Got api price %0.2f for %s in %s-%s",
                self.object.node_price,
                instance_type,
                cluster.cloud_region,
                cluster.cloud_zone,
            )

        # No sense in second guessing the possible error states, if the API call
        # fails just pass the error along regardless of how we failed
        except Exception as err:  # pylint: disable=broad-except
            form.add_error(
                None,
                f"Error: Pricing API unavailable - please retry later ({err})",
            )
            return self.form_invalid(form)

        return _save_and_submit_job(self, form)

    def get_initial(self):
        application, cluster = self._get_authorized_app_and_cluster()

        initial_data = {
            "cluster": cluster,
            "application": application,
            "wall_clock_time_limit": 120,
        }

        if hasattr(application, "containerapplication"):
            container_app = application.containerapplication
            initial_data.update(
                {
                    "container_image_uri": container_app.container_image_uri,
                    "container_mounts": container_app.container_mounts,
                    "container_envvars": container_app.container_envvars,
                    "container_workdir": container_app.container_workdir,
                    "container_use_entrypoint": container_app.container_use_entrypoint,
                    "container_mount_home": container_app.container_mount_home,
                    "container_remap_root": container_app.container_remap_root,
                    "container_writable": container_app.container_writable,
                }
            )

        return initial_data

    def get_context_data(self, **kwargs):
        """Pass application details to template"""
        context = super().get_context_data(**kwargs)
        application, cluster = self._get_authorized_app_and_cluster()

        context.update(
            {
                "user_quota_type": self.request.user.quota_type,
                "job_form_data": _build_job_form_data(
                    self.request.user, cluster
                ),
                "application": application,
                "cluster": cluster,
                "navtab": "job",
                "is_container": hasattr(application, "containerapplication"),
            }
        )

        return context

    def get_success_url(self):
        return reverse("job-detail", kwargs={"pk": self.object.pk})


class JobRerunView(LoginRequiredMixin, generic.CreateView):
    """Custom CreateView for rerunning job based on existing job"""

    template_name = "job/rerun_form.html"

    def _get_authorized_job(self):
        if not hasattr(self, "_authorized_job"):
            job = get_object_or_404(
                filter_jobs_for_user(Job.objects.all(), self.request.user),
                pk=self.kwargs["job"],
            )
            if (
                job.cluster_id is None
                or not filter_clusters_for_user(
                    Cluster.objects.filter(pk=job.cluster_id),
                    self.request.user,
                ).exists()
                or not filter_applications_for_user(
                    Application.objects.filter(pk=job.application_id),
                    self.request.user,
                ).exists()
            ):
                raise PermissionDenied()
            self._authorized_job = job
        return self._authorized_job

    def get_form_class(self):
        """Dynamically return the correct form based on application type"""
        job = self._get_authorized_job()
        application = job.application
        if hasattr(application, "containerapplication"):
            return ContainerJobForm
        return JobForm

    def form_valid(self, form):
        existing_job = self._get_authorized_job()
        self.object = form.save(commit=False)
        if (
            self.object.cluster_id != existing_job.cluster_id
            or self.object.application_id != existing_job.application_id
            or self.object.partition is None
            or self.object.partition.cluster_id != self.object.cluster_id
        ):
            raise PermissionDenied()
        self.object.user = self.request.user

        # Can't trust client side input for these... (bad user, no cookie)
        # self.object.node_price = self.request.POST.get('node_price')
        # self.object.job_cost = self.request.POST.get('job_cost')
        cluster = self.object.cluster
        instance_type = self.object.partition.machine_type

        try:
            node_price_float = cloud_info.get_instance_pricing(
                "GCP",
                cluster.cloud_credential.detail,
                cluster.cloud_region,
                cluster.cloud_zone,
                instance_type,
            )
            self.object.node_price = Decimal(node_price_float)
            logger.debug(
                "Got api price %0.2f for %s in %s-%s",
                self.object.node_price,
                instance_type,
                cluster.cloud_region,
                cluster.cloud_zone,
            )
        except Exception as err:  # pylint: disable=broad-except
            form.add_error(
                None,
                f"Error: Pricing API unavailable - please retry later ({err})",
            )
            return self.form_invalid(form)

        return _save_and_submit_job(self, form)

    def get_initial(self):
        initial = super().get_initial().copy()
        existing_job = self._get_authorized_job()
        initial["application"] = existing_job.application
        initial["cluster"] = existing_job.cluster
        initial["partition"] = existing_job.partition
        initial["number_of_nodes"] = existing_job.number_of_nodes
        initial["ranks_per_node"] = existing_job.ranks_per_node
        initial["threads_per_rank"] = existing_job.threads_per_rank
        initial["wall_clock_time_limit"] = existing_job.wall_clock_time_limit
        initial["input_data"] = existing_job.input_data
        initial["result_data"] = existing_job.result_data
        initial["run_script"] = existing_job.run_script
        initial["benchmark"] = existing_job.benchmark

        # Add container-specific fields if the application supports containers
        if hasattr(existing_job.application, "containerapplication"):
            try:
                # Try to get the container job fields if this is a container job.
                container_job = existing_job.containerjob
                initial.update({
                    "container_image_uri": container_job.container_image_uri,
                    "container_mounts": container_job.container_mounts,
                    "container_envvars": container_job.container_envvars,
                    "container_workdir": container_job.container_workdir,
                    "container_use_entrypoint": container_job.container_use_entrypoint,
                    "container_mount_home": container_job.container_mount_home,
                    "container_remap_root": container_job.container_remap_root,
                    "container_writable": container_job.container_writable,
                })
            except ContainerJob.DoesNotExist:
                pass

        return initial

    def get_context_data(self, **kwargs):
        context = super().get_context_data(**kwargs)
        job = self._get_authorized_job()
        application = job.application
        cluster = application.cluster
        run_script = job.run_script
        run_script_type = "raw" if run_script.startswith("#!") else "url"

        context["user_quota_type"] = self.request.user.quota_type
        context["job_form_data"] = _build_job_form_data(
            self.request.user, cluster, run_script_type=run_script_type
        )
        context["application"] = application
        context["cluster"] = cluster
        context["navtab"] = "job"
        context["run_script"] = run_script
        return context

    def get_success_url(self):
        return reverse("job-detail", kwargs={"pk": self.object.pk})


class JobDeleteView(SuperUserRequiredMixin, generic.DeleteView):
    """Custom DeleteView for Job model"""

    # Note on SuperUserRequiredMixin use here:
    # Current cost management model means spend is tied to job records users
    # deleting their own jobs would therefore allow them to delete their spend

    model = Job
    success_url = reverse_lazy("jobs")
    template_name = "job/confirm_delete.html"

    def get_context_data(self, **kwargs):
        context = super().get_context_data(**kwargs)
        context["navtab"] = "job"
        return context


class JobLogFileView(LoginRequiredMixin, StreamingFileView):
    """View job various job scripts and logs"""

    bucket = utils.load_config()["server"]["gcs_bucket"]
    valid_logs = [
        {"title": "Job Output", "type": GCSFile, "args": (bucket, "stdout")},
        {"title": "Job Error Log", "type": GCSFile, "args": (bucket, "stderr")},
        {
            "title": "Job Submit Script",
            "type": GCSFile,
            "args": (bucket, "submit.sh"),
        },
    ]

    def _create_file_info_object(self, logfile_info, *args, **kwargs):
        return logfile_info["type"](*logfile_info["args"], *args, **kwargs)

    def get_file_info(self):
        logid = self.kwargs.get("logid", -1)
        job_id = self.kwargs.get("pk")
        job = get_object_or_404(
            filter_jobs_for_user(Job.objects.all(), self.request.user),
            pk=job_id,
        )
        cluster_id = job.application.cluster.id
        bucket_prefix = f"clusters/{cluster_id}/jobs/{job.id}"

        entry = self.valid_logs[logid]
        extra_args = [bucket_prefix]
        return self._create_file_info_object(entry, *extra_args)


class JobLogView(LoginRequiredMixin, generic.DetailView):
    """View to display job log files"""

    model = Job
    template_name = "job/log.html"

    def get_queryset(self):
        return filter_jobs_for_user(super().get_queryset(), self.request.user)

    def get_context_data(self, **kwargs):
        context = super().get_context_data(**kwargs)
        context["log_files"] = [
            {"id": n, "title": entry["title"]}
            for n, entry in enumerate(JobLogFileView.valid_logs)
        ]
        context["navtab"] = "job"
        return context


# For APIs


class JobViewSet(viewsets.ReadOnlyModelViewSet):
    """Custom ReadOnlyModelViewSet for Job model"""

    permission_classes = (IsAuthenticated,)
    serializer_class = JobSerializer

    def get_queryset(self):
        return filter_jobs_for_user(
            Job.objects.all(), self.request.user
        ).order_by("name")


# Other supporting views


class BackendJobRun(LoginRequiredMixin, generic.View):
    """Backend handler to push job info to c2daemon on the cluster"""

    def handle_no_permission(self):
        if not self.request.user.is_authenticated:
            return redirect_to_login(
                reverse("job-detail", kwargs={"pk": self.kwargs["pk"]})
            )
        return super().handle_no_permission()

    @staticmethod
    def dispatch_job(job, user_uid):
        # Determine whether this is a containerjob
        if isinstance(job, ContainerJob):
            container_job = job
            logger.info("Using containerjob instance for pk=%s", job.id)
        else:
            try:
                container_job = job.containerjob
                logger.info("Found containerjob row for pk=%s", job.id)
            except ContainerJob.DoesNotExist:
                container_job = None
                logger.info("No container row for pk=%s; normal job", job.id)

        cluster_id = job.cluster_id

        # N.B not base64 encoding the job script because the pubsub
        # library uses protobuf anyway
        # Base Job data
        message_data = {
            "job_id": job.id,
            "login_uid": user_uid,
            "run_script": job.run_script,
            "num_nodes": job.number_of_nodes,
            "partition": job.partition.name,
        }

        # MPI-specific fields
        if job.application.load_command:
            message_data["load_command"] = job.application.load_command
        if job.ranks_per_node:
            message_data["ranksPerNode"] = job.ranks_per_node
        if job.threads_per_rank:
            message_data["threadsPerRank"] = job.threads_per_rank
        if job.wall_clock_time_limit:
            message_data["wall_limit"] = job.wall_clock_time_limit
        if job.input_data:
            message_data["input_data"] = job.input_data
        if job.result_data:
            message_data["result_data"] = job.result_data
        if job.partition.GPU_per_node:
            message_data["gpus_per_node"] = job.partition.GPU_per_node

        # Container fields
        if container_job is not None:
            container_payload = container_job.get_container_payload()
            logger.debug(
                "Job is container-based. Container payload: %s",
                container_payload,
            )
            message_data.update(container_payload)

        # Log the final dict just before sending
        logger.debug("Final message_data for RUN_JOB: %s", message_data)

        c2.send_command(
            cluster_id,
            "RUN_JOB",
            callback_name="job_run",
            callback_data={"job_id": job.id},
            data=message_data,
        )

    def post(self, request, pk):
        error_message = None
        user_uid = None
        with transaction.atomic():
            user = User.objects.select_for_update().get(pk=request.user.pk)
            job = get_object_or_404(
                Job.objects.select_for_update().filter(user=request.user),
                pk=pk,
            )
            if (
                job.cluster_id is None
                or not filter_clusters_for_user(
                    Cluster.objects.filter(pk=job.cluster_id), request.user
                ).exists()
            ):
                raise PermissionDenied()

            if job.status != "n":
                error_message = _JOB_ALREADY_SUBMITTED_ERROR
            else:
                job_cost = job.job_cost or Decimal(0)
                user_uid, error_message = _check_submission_user(
                    user, job_cost, exclude_job_cost=job_cost
                )

            if error_message is None:
                updated = Job.objects.filter(
                    pk=pk, user=request.user, status="n"
                ).update(status="p")
                if not updated:
                    error_message = _JOB_ALREADY_SUBMITTED_ERROR
                else:
                    job.status = "p"

        if error_message is not None:
            messages.error(request, error_message)
            return HttpResponseRedirect(
                reverse("job-detail", kwargs={"pk": pk})
            )

        try:
            self.dispatch_job(job, user_uid)
        except Exception:
            try:
                if Job.objects.filter(
                    pk=pk, user=request.user, status="p"
                ).update(status="n"):
                    job.status = "n"
            except Exception:  # pylint: disable=broad-except
                logger.exception(
                    "Failed to revert job %s status after dispatch error", pk
                )
            raise
        messages.success(request, "Job sent to Cluster")
        return HttpResponseRedirect(reverse("job-detail", kwargs={"pk": pk}))
