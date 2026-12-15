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
""" credentials.py """

import logging

from django.http import HttpResponseRedirect, JsonResponse
from django.urls import reverse, reverse_lazy
from django.views import generic
from django.views.generic.edit import CreateView, UpdateView, DeleteView
from django.contrib import messages
from django.db.models import RestrictedError
from rest_framework import viewsets
from rest_framework.views import APIView
from rest_framework.permissions import IsAuthenticated
from rest_framework.response import Response
from rest_framework import status
from ..models import Credential
from ..forms import CredentialForm
from ..serializers import CredentialSerializer
from ..permissions import CredentialPermission, SuperUserRequiredMixin
from ..cluster_manager import validate_credential

logger = logging.getLogger(__name__)


def _warn_on_deploy_permissions(request, detail):
    """Warn, without blocking, if a credential cannot manage the custom IAM
    roles and buckets a deploy creates."""
    try:
        warning = validate_credential.check_deploy_permissions(detail)
    except Exception:  # pylint: disable=broad-except
        logger.exception("Could not check the credential's deploy permissions")
        warning = (
            "Could not check whether this credential can manage custom IAM "
            "roles and Cloud Storage buckets; see the server log."
        )
    if warning:
        messages.warning(request, warning)


class CredentialListView(SuperUserRequiredMixin, generic.ListView):
    """Custom ListView for Credential model"""

    model = Credential
    template_name = "credential/list.html"

    def get_context_data(self, **kwargs):
        context = super().get_context_data(**kwargs)
        context["navtab"] = "credential"
        return context


class CredentialDetailView(SuperUserRequiredMixin, generic.DetailView):
    """Custom DetailView for Credential model"""

    model = Credential
    template_name = "credential/detail.html"

    def get_context_data(self, **kwargs):
        context = super().get_context_data(**kwargs)
        context["navtab"] = "credential"
        return context


class CredentialCreateView(SuperUserRequiredMixin, CreateView):
    """Custom CreateView for Credential model"""

    success_url = reverse_lazy("credentials")
    template_name = "credential/create_form.html"
    form_class = CredentialForm

    def get_context_data(self, **kwargs):
        context = super().get_context_data(**kwargs)
        context["navtab"] = "credential"
        return context

    def form_valid(self, form):
        self.object = form.save(commit=False)
        self.object.owner = self.request.user

        self.object.save()
        messages.success(self.request, f"Credential {self.object.name} validated and saved.")
        _warn_on_deploy_permissions(self.request, self.object.detail)
        return HttpResponseRedirect(self.get_success_url())

class CredentialUpdateView(SuperUserRequiredMixin, UpdateView):
    """Custom UpdateView for Credential model"""

    model = Credential
    success_url = reverse_lazy("credentials")
    template_name = "credential/update_form.html"
    form_class = CredentialForm

    def get_context_data(self, **kwargs):
        context = super().get_context_data(**kwargs)
        context["navtab"] = "credential"
        return context

    def get_initial(self):
        initial = super().get_initial()
        # do not show existing credential details in edit form
        initial[ "detail" ] = ""
        return initial

    def form_valid(self, form):
        response = super().form_valid(form)
        _warn_on_deploy_permissions(self.request, self.object.detail)
        return response

class CredentialDeleteView(SuperUserRequiredMixin, DeleteView):
    """Custom DeleteView for Credential model"""

    model = Credential
    template_name = "credential/check_delete.html"

    def get_context_data(self, **kwargs):
        context = super().get_context_data(**kwargs)
        context["navtab"] = "credential"
        return context

    def get_success_url(self):
        return reverse("credentials")
    
    def post(self, request, *args, **kwargs):
        try:
            delete_request = super().delete(request, *args, **kwargs)
            messages.success(self.request, "Credential successfully deleted.")
            return delete_request
        except RestrictedError:
            msg = """Credential deletion failed due to a foreign key constraint.
            It is used by other objects such as clusters. In order to 
            delete the credential, archived objects should be completely deleted.
             """
            messages.error(request, msg)
            return HttpResponseRedirect(reverse('credentials'))

# For APIs


class CredentialViewSet(viewsets.ModelViewSet):
    """Custom ModelViewSet for Credential model"""

    permission_classes = (
        IsAuthenticated,
        CredentialPermission,
    )
    queryset = Credential.objects.all()
    serializer_class = CredentialSerializer

    def create(self, request):
        request.data._mutable = True  # pylint: disable=protected-access
        request.data["owner"] = request.user.id
        request.data._mutable = False  # pylint: disable=protected-access
        serializer = CredentialSerializer(data=request.data)
        if serializer.is_valid():
            credential = serializer.save()
            data = serializer.data
            data.update({"id": credential.id})
            return JsonResponse(data)
        else:
            print(serializer.errors)
            return Response(
                serializer.errors, status=status.HTTP_400_BAD_REQUEST
            )


class CredentialValidateAPIView(APIView):
    """Validate credential against cloud platform"""

    def post(self, request):
        credential = request.data.__getitem__("detail").rstrip()
        result = validate_credential.validate_credential("GCP", credential)
        res = {"validated": result}
        return JsonResponse(res)
