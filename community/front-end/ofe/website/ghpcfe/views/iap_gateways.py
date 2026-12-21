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

"""Views for IAP gateways"""

import logging

from asgiref.sync import sync_to_async
from django.contrib import messages
from django.contrib.auth.views import redirect_to_login
from django.core.exceptions import PermissionDenied
from django.http import HttpResponseRedirect, JsonResponse
from django.shortcuts import get_object_or_404
from django.urls import reverse
from django.views import generic
from django.views.generic.edit import CreateView, DeleteView

from ..cluster_manager import cloud_info
from ..cluster_manager.iap_gateway import BUSY, IAPGatewayInfo, get_log_file
from ..forms import IAPGatewayForm
from ..models import Credential, IAPGateway
from ..permissions import SuperUserRequiredMixin
from .asyncview import BackendAsyncView
from .view_utils import LocalFile, StreamingFileView

logger = logging.getLogger(__name__)


class IAPGatewayListView(SuperUserRequiredMixin, generic.ListView):
    """Every gateway, one row each"""

    model = IAPGateway
    template_name = "iap_gateway/list.html"

    def get_queryset(self):
        return IAPGateway.objects.order_by("id")

    def get_context_data(self, *args, **kwargs):
        context = super().get_context_data(*args, **kwargs)
        # From the database only, so the list stays quick.
        context["gateways"] = [
            (gateway, len(IAPGatewayInfo(gateway).routes())
             if gateway.status != "d" else 0)
            for gateway in context["object_list"]
        ]
        context["loading"] = any(
            gateway.status in BUSY for gateway in context["object_list"])
        context["navtab"] = "iap-gateway"
        return context


class IAPGatewayDetailView(SuperUserRequiredMixin, generic.DetailView):
    """One gateway: its DNS records, certificate, routes and log.
    ?check=1 also looks the records up in public DNS."""

    model = IAPGateway
    template_name = "iap_gateway/detail.html"

    def get_context_data(self, **kwargs):
        context = super().get_context_data(**kwargs)
        gateway = self.object
        info = IAPGatewayInfo(gateway)
        deployed = gateway.status in ("r", "u")
        dns_checked = deployed and "check" in self.request.GET
        context.update({
            "routes": info.routes() if gateway.status != "d" else [],
            "certificate": info.certificate_state() if deployed else None,
            "records": (info.dns_status() if dns_checked
                        else gateway.dns_records()),
            "dns_checked": dns_checked,
            "loading": gateway.status in BUSY,
            "navtab": "iap-gateway",
        })
        return context


class IAPGatewayStatesView(SuperUserRequiredMixin, generic.View):
    """The certificate's state and each route's health, which the detail
    page polls: a route works once its DNS record resolves, the certificate
    is active and its backend passes its health check."""

    def get(self, request, pk):
        gateway = get_object_or_404(IAPGateway, pk=pk)
        if gateway.status not in ("r", "u"):
            return JsonResponse({"certificate": None, "routes": {}})
        info = IAPGatewayInfo(gateway)
        return JsonResponse({
            "certificate": info.certificate_state(),
            "routes": info.route_states(),
        })


class IAPGatewayLogView(SuperUserRequiredMixin, StreamingFileView):
    """The gateway's gcluster.log"""

    def get_file_info(self):
        gateway = get_object_or_404(IAPGateway, pk=self.kwargs["pk"])
        return LocalFile(get_log_file(gateway))


class IAPGatewayCreateView1(SuperUserRequiredMixin, generic.ListView):
    """First step: the credential, and so the project, of the gateway"""

    model = Credential
    template_name = "credential/select_form.html"

    def get_context_data(self, **kwargs):
        context = super().get_context_data(**kwargs)
        context["navtab"] = "iap-gateway"
        return context

    def post(self, request):
        return HttpResponseRedirect(reverse(
            "iap-gateway-create2",
            kwargs={"credential": request.POST["credential"]},
        ))


class IAPGatewayCreateView2(SuperUserRequiredMixin, CreateView):
    """Second step: the domain and a reserved address in the project"""

    form_class = IAPGatewayForm
    template_name = "iap_gateway/create_form.html"

    def get_initial(self):
        try:
            addresses = cloud_info.get_gcp_global_addresses(
                self.cloud_credential.detail)
        except Exception:  # pylint: disable=broad-except
            logger.warning("Could not list global addresses for credential "
                           "%s", self.cloud_credential.name, exc_info=True)
            addresses = []
        return {"cloud_credential": self.cloud_credential,
                "addresses": addresses}

    def get(self, request, *args, **kwargs):
        self.cloud_credential = get_object_or_404(
            Credential, pk=kwargs["credential"])
        return super().get(request, *args, **kwargs)

    def post(self, request, *args, **kwargs):
        self.cloud_credential = get_object_or_404(
            Credential, pk=request.POST["cloud_credential"])
        return super().post(request, *args, **kwargs)

    def form_valid(self, form):
        self.object = form.save(commit=False)
        # A global load balancer: there is no region.
        self.object.cloud_region = "global"
        self.object.save()
        messages.success(self.request, f"{self.object} added. Deploy it to "
                         "create its certificate.")
        return HttpResponseRedirect(
            reverse("iap-gateway-detail", kwargs={"pk": self.object.pk}))

    def get_context_data(self, **kwargs):
        context = super().get_context_data(**kwargs)
        context["navtab"] = "iap-gateway"
        return context


class IAPGatewayDeleteView(SuperUserRequiredMixin, DeleteView):
    """Delete the record of a gateway with nothing in the cloud"""

    model = IAPGateway
    template_name = "iap_gateway/check_delete.html"

    def form_valid(self, form):
        if self.object.status not in ("n", "d"):
            messages.error(self.request,
                           "Cannot delete - destroy the gateway first.")
            return HttpResponseRedirect(reverse(
                "iap-gateway-detail", kwargs={"pk": self.object.pk}))
        messages.success(self.request, f"{self.object} deleted.")
        return super().form_valid(form)

    def get_success_url(self):
        return reverse("iap-gateways")

    def get_context_data(self, **kwargs):
        context = super().get_context_data(**kwargs)
        context["navtab"] = "iap-gateway"
        return context


class IAPGatewayDestroyView(SuperUserRequiredMixin, generic.DetailView):
    """Confirm destroying a gateway"""

    model = IAPGateway
    template_name = "iap_gateway/check_destroy.html"

    def get_context_data(self, **kwargs):
        context = super().get_context_data(**kwargs)
        context["routes"] = IAPGatewayInfo(self.object).routes()
        context["navtab"] = "iap-gateway"
        return context


class _BackendIAPGateway(BackendAsyncView):
    """Claims the gateway from one of from_states, so two requests cannot
    both start, then runs cmd in the background."""

    title = None
    from_states = ()
    claim_state = None

    @sync_to_async
    def get_orm(self, gateway_id):
        gateway = IAPGateway.objects.get(pk=gateway_id)
        claimed = gateway.status in self.from_states and (
            IAPGateway.objects.filter(pk=gateway.pk, status=gateway.status)
            .update(status=self.claim_state))
        if not claimed:
            messages.error(
                self.request,
                f"Cannot {self.title.lower()} - the gateway is "
                f"{gateway.get_status_display().lower()}.",
            )
            return None
        gateway.refresh_from_db()
        return (gateway,)

    async def post(self, request, pk):
        """this will invoke the background tasks and return immediately"""
        # Mixins don't yet work with Async views
        detail = reverse("iap-gateway-detail", kwargs={"pk": pk})
        if not await sync_to_async(lambda: request.user.is_authenticated)():
            return redirect_to_login(detail)
        if not await sync_to_async(lambda: request.user.is_superuser)():
            raise PermissionDenied
        args = await self.get_orm(pk)
        if args:
            await self.create_task(f"{self.title} IAP gateway", *args)
        return HttpResponseRedirect(detail)


class BackendDeployIAPGateway(_BackendIAPGateway):
    """Create the certificate and route the project's apps"""

    title = "Deploy"
    from_states = ("n", "e")
    claim_state = "c"

    def cmd(self, unused_task_id, unused_token, gateway):
        IAPGatewayInfo(gateway).deploy()


class BackendDestroyIAPGateway(_BackendIAPGateway):
    """Remove the load balancer and certificate"""

    title = "Destroy"
    from_states = ("r", "e")
    claim_state = "t"

    def cmd(self, unused_task_id, unused_token, gateway):
        IAPGatewayInfo(gateway).destroy()
