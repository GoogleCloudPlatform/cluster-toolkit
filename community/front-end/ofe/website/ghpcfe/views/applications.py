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
""" applications.py """
import logging

from django.contrib import messages
from django.contrib.auth.mixins import LoginRequiredMixin
from django.contrib.auth.views import redirect_to_login
from django.http import HttpResponseRedirect
from django.shortcuts import get_object_or_404
from django.urls import reverse
from django.urls import reverse_lazy
from django.views import generic
from rest_framework import viewsets
from rest_framework.authentication import (
    SessionAuthentication,
    TokenAuthentication,
)
from rest_framework.permissions import IsAuthenticated
from rest_framework.response import Response

from ..cluster_manager import c2
from ..cluster_manager import spack
from ..cluster_manager import utils
from ..cluster_manager.clusterinfo import ClusterInfo
from ..forms import ApplicationEditForm
from ..forms import ApplicationForm
from ..forms import CustomInstallationApplicationForm
from ..forms import SpackApplicationForm
from ..forms import ContainerApplicationForm
from ..models import Application
from ..models import Cluster
from ..models import CustomInstallationApplication
from ..models import SpackApplication
from ..models import ContainerApplication
from ..permissions import (
    ClusterAdminRequiredMixin,
    filter_applications_for_user,
    is_cluster_admin,
)
from ..serializers import ApplicationSerializer
from .view_utils import GCSFile
from .view_utils import StreamingFileView
from .view_utils import RegistryDataHelper

logger = logging.getLogger(__name__)


class ApplicationListView(LoginRequiredMixin, generic.ListView):
    """Custom ListView for Application model"""

    model = Application
    template_name = "application/list.html"

    def get_queryset(self):
        queryset = super().get_queryset()
        if is_cluster_admin(self.request.user):
            pass
        else:
            wanted_items = set()
            for application in queryset:
                cluster = application.cluster
                if (
                    self.request.user in cluster.authorised_users.all()
                    and cluster.status == "r"
                    and application.status == "r"
                ):
                    wanted_items.add(application.pk)
            queryset = queryset.filter(pk__in=wanted_items)
        for item in queryset:
            if hasattr(item, "spackapplication"):
                item.type = "spack"
            elif hasattr(item, "custominstallationapplication"):
                item.type = "custom"
            elif hasattr(item, "containerapplication"):
                item.type = "container"
            else:
                item.type = "pre-installed"
        return queryset

    def get_context_data(self, *args, **kwargs):
        loading = 0
        apps = getattr(self, "object_list", None)
        if apps is None:
            apps = self.get_queryset()
        for application in apps:
            if application.status in ["p", "q", "i"]:
                loading = 1
                break
        context = super().get_context_data(*args, **kwargs)
        context["loading"] = loading
        context["admin_view"] = 1 if is_cluster_admin(self.request.user) else 0
        context["navtab"] = "application"
        short_status_messages = {
            "n": "Newly configured",
            "p": "Being prepared",
            "q": "Queueing",
            "i": "Being installed",
            "r": "Installed and ready",
            "e": "Installation failed",
            "x": "Cluster destroyed",
        }
        context["status_messages"] = short_status_messages
        return context


class ApplicationDetailView(LoginRequiredMixin, generic.DetailView):
    """Custom DetailView for Application model"""

    model = Application
    template_name = "application/detail.html"

    def get_queryset(self):
        return filter_applications_for_user(
            super().get_queryset(), self.request.user
        )

    def get_template_names(self):
        logger.debug(
            "ApplicationDetailView:  Object type: %s", type(self.get_object())
        )
        if hasattr(self.get_object(), "spackapplication"):
            return ["application/spack_detail.html"]
        if hasattr(self.get_object(), "containerapplication"):
            return ["application/container_detail.html"]
        return super().get_template_names()

    def get_context_data(self, **kwargs):
        admin_view = 1 if is_cluster_admin(self.request.user) else 0

        context = super().get_context_data(**kwargs)

        application = self.get_object()

        if hasattr(self.get_object(), "spackapplication"):
            spack_application = SpackApplication.objects.get(
                pk=context["application"].id
            )
            context["application"].spack_spec = spack_application.spack_spec
            load = context["application"].load_command
            if load and load.startswith("spack load /"):
                context["application"].spack_hash = load.split("/", 1)[1]

        if hasattr(application, "containerapplication"):
            container_application = application.containerapplication
            logger.info(f"Container Application Retrieved: {container_application}")

            # Ensure correct object reference
            context["application"] = container_application
            context["application"].container_image = (
                container_application.container_image.split("/")[-1] if container_application.container_image else "N/A"
            )
            context["application"].full_container_image_uri = container_application.get_full_container_image_uri()

            # Registry Debugging
            context["application"].registry = container_application.registry
            if container_application.registry:
                logger.info(f"Registry Found: {container_application.registry}")
                context["registry_console_url"] = container_application.registry.get_registry_console_url()
                context["registry_mode"] = container_application.registry.get_repo_mode_display()
            else:
                logger.warning("Registry Not Found")
                context["registry_console_url"] = None
                context["registry_mode"] = "N/A"

            logger.info(
                f"Container Image: {context['application'].container_image}, "
                f"Full URI: {context['application'].full_container_image_uri}, "
                f"Registry: {context['application'].registry}"
            )

        context["navtab"] = "application"
        context["admin_view"] = admin_view
        return context


class ApplicationCreateSelectView(ClusterAdminRequiredMixin, generic.ListView):
    """Custom view to select application install types"""

    model = Cluster
    template_name = "application/select_form.html"

    def get_queryset(self):
        queryset = super().get_queryset()
        return queryset.filter(status="r")

    def get_context_data(self, **kwargs):
        context = super().get_context_data(**kwargs)
        context["navtab"] = "application"
        return context

    def post(self, request):
        """Custom post handler to redirect based on application type"""

        if request.POST["application-type"] == "spack":
            itemtype = "application-create-spack-cluster"
        elif request.POST["application-type"] == "custom":
            itemtype = "application-create-install"
        elif request.POST["application-type"] == "installed":
            itemtype = "application-create"
        elif request.POST["application-type"] == "container":
            itemtype = "application-create-container"
        return HttpResponseRedirect(
            reverse(itemtype, kwargs={"cluster": request.POST["cluster"]})
        )


class ApplicationCreateView(ClusterAdminRequiredMixin, generic.CreateView):
    """Custom CreateView for Application model"""

    success_url = reverse_lazy("applications")
    template_name = "application/create_form.html"
    form_class = ApplicationForm

    def get_initial(self):
        return {"cluster": Cluster.objects.get(pk=self.kwargs["cluster"])}

    def get_context_data(self, **kwargs):
        context = super().get_context_data(**kwargs)
        context["cluster"] = Cluster.objects.get(pk=self.kwargs["cluster"])
        context["navtab"] = "application"
        return context

    def form_valid(self, form):
        self.object = form.save(commit=False)
        self.object.status = "r"
        cluster = ClusterInfo(self.object.cluster)
        self.object.install_loc = cluster.get_app_install_loc(
            form.cleaned_data["installation_path"]
        )
        self.object.save()
        return HttpResponseRedirect(self.get_success_url())


class CustomInstallationApplicationCreateView(ClusterAdminRequiredMixin, generic.CreateView):  # pylint: disable=line-too-long
    """CreateView for Custom Installation of Application"""

    template_name = "application/custom_install_create_form.html"
    form_class = CustomInstallationApplicationForm

    def get_initial(self):
        return {"cluster": Cluster.objects.get(pk=self.kwargs["cluster"])}

    def get_context_data(self, **kwargs):
        """Perform extra query to populate instance types data"""
        context = super().get_context_data(**kwargs)
        context["cluster"] = Cluster.objects.get(pk=self.kwargs["cluster"])
        context["navtab"] = "application"
        return context

    def get_success_url(self):
        return reverse("application-detail", kwargs={"pk": self.object.pk})

    def form_valid(self, form):
        self.object = form.save(commit=False)
        cluster = ClusterInfo(self.object.cluster)
        self.object.install_loc = cluster.get_app_install_loc(
            form.cleaned_data["install_loc"]
        )
        if form.cleaned_data["module_name"]:
            self.object.load_command = (
                f'module load {form.cleaned_data["module_name"]}'
            )
        self.object.save()
        messages.success(
            self.request,
            f'Application "{self.object.name}" created in database. Click '
            '"Install" button below to actually install it on cluster.',
        )
        return HttpResponseRedirect(self.get_success_url())


class SpackApplicationCreateView(ClusterAdminRequiredMixin, generic.CreateView):
    """Custom CreateView for Application model"""

    # success_url = reverse_lazy('applications'})
    template_name = "application/spack_create_form.html"
    form_class = SpackApplicationForm

    def get_initial(self):
        return {"cluster": Cluster.objects.get(pk=self.kwargs["cluster"])}

    def get_context_data(self, **kwargs):
        """Perform extra query to populate instance types data"""
        context = super().get_context_data(**kwargs)
        context["cluster"] = Cluster.objects.get(pk=self.kwargs["cluster"])
        context["navtab"] = "application"
        return context

    def get_success_url(self):
        return reverse("application-detail", kwargs={"pk": self.object.pk})

    def form_valid(self, form):
        self.object = form.save(commit=False)
        self.object.install_loc = self.object.cluster.spack_install
        if self.object.version:
            # We need to insert the version immediately following the app name
            # and eventually support compiler...
            self.object.spack_spec = (
                f"@{self.object.version}"
                f'{self.object.spack_spec if self.object.spack_spec else ""}'
            )

        # Check if install_partition is not null
        if not self.object.install_partition:
            messages.error(
                self.request,
                'Please select an "Install Partition" before saving the application.'
            )
            return self.form_invalid(form)

        self.object.save()
        form.save_m2m()
        messages.success(
            self.request,
            f'Application "{self.object.name}" created in database. Click '
            '"Spack install" button below to actually install it on cluster.',
        )
        return HttpResponseRedirect(self.get_success_url())


class ContainerApplicationCreateView(ClusterAdminRequiredMixin, generic.CreateView):
    """CreateView for Containerised Applications"""

    template_name = "application/container_create_form.html"
    form_class = ContainerApplicationForm

    def get_initial(self):
        """Ensure cluster is set as an initial value"""
        return {"cluster": self.get_cluster()}

    def get_context_data(self, **kwargs):
        """Pass cluster to the template, matching other views"""
        context = super().get_context_data(**kwargs)
        context["cluster"] = self.get_cluster()
        context["navtab"] = "application"
        return context

    def get_cluster(self):
        """Retrieve the cluster from the URL kwargs"""
        return get_object_or_404(Cluster, pk=self.kwargs["cluster"])

    def get_form_kwargs(self):
        """Pass cluster explicitly to the form"""
        kwargs = super().get_form_kwargs()
        kwargs["cluster"] = self.get_cluster()
        return kwargs

    def form_valid(self, form):
        """Set status and save container application"""
        self.object = form.save(commit=False)
        self.object.cluster = self.get_cluster()  # Ensure cluster is set
        self.object.status = "r"

        if not self.object.registry:
            logger.warning("No registry set for Container Application")

        self.object.save()
        messages.success(
            self.request,
            f'Container Application "{self.object.name}" created successfully.',
        )
        return HttpResponseRedirect(self.get_success_url())

    def get_success_url(self):
        return reverse("application-detail", kwargs={"pk": self.object.pk})


class ApplicationUpdateView(ClusterAdminRequiredMixin, generic.UpdateView):
    """Custom UpdateView for Application model"""

    model = Application
    template_name = "application/edit_form.html"
    form_class = ApplicationEditForm

    def get_context_data(self, **kwargs):
        context = super().get_context_data(**kwargs)
        context["navtab"] = "application"
        return context

    def get_success_url(self):
        return reverse_lazy("application-detail", kwargs={"pk": self.object.pk})


class ApplicationDeleteView(ClusterAdminRequiredMixin, generic.DeleteView):
    """Custom DeleteView for Application model"""

    model = Application
    success_url = reverse_lazy("applications")
    template_name = "application/check_delete.html"

    def get_context_data(self, **kwargs):
        context = super().get_context_data(**kwargs)
        context["navtab"] = "application"
        return context


class ApplicationLogFileView(ClusterAdminRequiredMixin, StreamingFileView):
    """View for application installation logs"""

    bucket = utils.load_config()["server"]["gcs_bucket"]
    valid_logs = [
        {
            "title": "Installation Output",
            "type": GCSFile,
            "args": (bucket, "stdout"),
        },
        {
            "title": "Installation Error Log",
            "type": GCSFile,
            "args": (bucket, "stderr"),
        },
    ]

    def _create_file_info_object(self, logfile_info, *args, **kwargs):
        return logfile_info["type"](*logfile_info["args"], *args, **kwargs)

    def get_file_info(self):
        logid = self.kwargs.get("logid", -1)
        application_id = self.kwargs.get("pk")
        application = get_object_or_404(Application, pk=application_id)

        cluster_id = application.cluster.id
        bucket_prefix = f"clusters/{cluster_id}/installs/{application_id}"

        entry = self.valid_logs[logid]
        return self._create_file_info_object(entry, *[bucket_prefix])


class ApplicationLogView(ClusterAdminRequiredMixin, generic.DetailView):
    """View to display application log files"""

    model = Application
    template_name = "application/log.html"

    def get_context_data(self, **kwargs):
        context = super().get_context_data(**kwargs)
        context["log_files"] = [
            {"id": n, "title": entry["title"]}
            for n, entry in enumerate(ApplicationLogFileView.valid_logs)
        ]
        context["navtab"] = "application"
        return context


# For APIs


class ApplicationViewSet(viewsets.ReadOnlyModelViewSet):
    """Custom ReadOnlyModelViewSet for Application model"""

    permission_classes = (IsAuthenticated,)
    serializer_class = ApplicationSerializer

    def get_queryset(self):
        return filter_applications_for_user(
            Application.objects.all(), self.request.user
        ).order_by("name")


class SpackPackageViewSet(viewsets.ViewSet):
    """Download a list of Spack packages available"""

    permission_classes = (IsAuthenticated,)
    authentication_classes = [SessionAuthentication, TokenAuthentication]

    def list(self, request):
        return Response(spack.get_package_list())

    def retrieve(self, request, pk=None):
        pkgs = spack.get_package_list()
        if pk in pkgs:
            return Response(spack.get_package_info([pk]))
        return Response("Package Not Found", status=404)


# Other supporting views


class BackendCustomAppInstall(ClusterAdminRequiredMixin, generic.View):
    """Backend logic to launch a custom app installation"""

    def handle_no_permission(self):
        if not self.request.user.is_authenticated:
            return redirect_to_login(
                reverse("application-detail", kwargs={"pk": self.kwargs["pk"]})
            )
        return super().handle_no_permission()

    def post(self, request, pk):
        app = get_object_or_404(CustomInstallationApplication, pk=pk)
        app.status = "p"
        app.save()
        cluster_id = app.cluster.id
        app_id = app.id

        def response(message):
            if message.get("cluster_id") != cluster_id:
                logger.error(
                    "Cluster ID mismatch to callback: expected %s, received %s",
                    cluster_id,
                    message.get("cluster_id"),
                )
                return
            if message.get("app_id") != app_id:
                logger.error(
                    "Application ID mismatch to callback:  expected %s, "
                    "received %s",
                    app_id,
                    message.get("app_id"),
                )
                return

            if "log_message" in message:
                logger.info("Install log message:  %s", message["log_message"])

            new_status = message.get("status")
            if not new_status:
                return
            # Pub/Sub delivers at-least-once and unordered, and the subscriber
            # dispatches messages concurrently, so a delayed or redelivered
            # non-terminal update (p/q/i) can be applied after the terminal one
            # and must not revert a finished install back to "installing".
            # Apply terminal states unconditionally; apply non-terminal states
            # only while not already terminal, atomically at the database level
            # so concurrent callbacks cannot lose the terminal write.
            if new_status in ("r", "e"):
                Application.objects.filter(pk=pk).update(status=new_status)
            else:
                Application.objects.filter(pk=pk).exclude(
                    status__in=("r", "e")
                ).update(status=new_status)

        c2.send_command(
            cluster_id,
            "INSTALL_APPLICATION",
            on_response=response,
            data={
                "app_id": app.id,
                "name": app.name,
                "install_script": app.install_script,
                "module_name": app.module_name,
                "module_script": app.module_script,
                "partition": app.install_partition.name,
            },
        )

        return HttpResponseRedirect(
            reverse("application-detail", kwargs={"pk": pk})
        )


class BackendSpackInstall(ClusterAdminRequiredMixin, generic.View):
    """Backend logic to launch app installation via Spack"""

    def handle_no_permission(self):
        if not self.request.user.is_authenticated:
            return redirect_to_login(
                reverse("application-detail", kwargs={"pk": self.kwargs["pk"]})
            )
        return super().handle_no_permission()

    def post(self, request, pk):
        app = get_object_or_404(SpackApplication, pk=pk)
        app.status = "p"
        app.save()
        cluster_id = app.cluster.id
        app_id = app.id

        def response(message):
            if message.get("cluster_id") != cluster_id:
                logger.error(
                    "Cluster ID mismatch versus callback: expected %s, "
                    "received %s",
                    cluster_id,
                    message.get("cluster_id"),
                )
                return
            if message.get("app_id") != app_id:
                logger.error(
                    "Application ID mismatch versus callback: expected %s, "
                    "received %s",
                    app_id,
                    message.get("app_id"),
                )
                return

            if "log_message" in message:
                logger.info("Install log message: %s", message["log_message"])

            new_status = message.get("status")
            if not new_status:
                return
            # See the custom-install callback: guard against a concurrent or
            # out-of-order non-terminal update clobbering a completed install,
            # using atomic database-level updates rather than a read-modify-write
            # save (which races the Pub/Sub subscriber's concurrent dispatch).
            if new_status == "r":
                Application.objects.filter(pk=pk).update(
                    status="r",
                    load_command=message.get("load_command", ""),
                    installed_architecture=message.get("spack_arch", ""),
                    compiler=message.get("compiler", ""),
                    mpi=message.get("mpi", ""),
                )
                # spack_hash lives on the SpackApplication subclass table.
                SpackApplication.objects.filter(pk=pk).update(
                    spack_hash=message.get("spack_hash", "")
                )
            elif new_status == "e":
                Application.objects.filter(pk=pk).update(status="e")
            else:
                Application.objects.filter(pk=pk).exclude(
                    status__in=("r", "e")
                ).update(status=new_status)

        c2.send_command(
            cluster_id,
            "SPACK_INSTALL",
            on_response=response,
            data={
                "app_id": app.id,
                "name": app.spack_name,
                "spec": app.spack_spec,
                "partition": app.install_partition.name,
                "extra_sbatch": [f"--gpus={app.install_partition.GPU_per_node}"]
                if app.install_partition.GPU_per_node
                else [],
            },
        )
        return HttpResponseRedirect(
            reverse("application-detail", kwargs={"pk": pk})
        )
