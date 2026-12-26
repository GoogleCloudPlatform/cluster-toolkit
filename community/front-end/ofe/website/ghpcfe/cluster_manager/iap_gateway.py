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

"""IAP gateways: one HTTPS load balancer behind Identity-Aware Proxy per
project, publishing each of the project's web apps (IAPRoute) at
https://<name>.<domain>.

The gateway is a Cluster Toolkit deployment of two groups, each deployed with
`gcluster deploy --only`. "certificate" holds the wildcard certificate,
created once. "lb" holds the load balancer, its URL map rendered from the
project's IAPRoute rows whenever they change. A URL map needs a backend
service, so the lb group is destroyed while there are no routes.

Publishing an app: create its backend service in the app's own blueprint
with community/modules/network/iap-backend-service (which also sets who IAP
admits), then call publish() once it is deployed, and withdraw() before its
backend service is deleted, as clusterinfo does for login desktops. The app
needs no gateway: its routes are kept, and published when one is deployed.
"""

import fcntl
import json
import logging
from contextlib import contextmanager
from datetime import datetime, timedelta, timezone
from pathlib import Path

import yaml

from website.settings import SITE_NAME
from . import cloud_info
from . import utils
from ..models import IAPGateway, IAPRoute

logger = logging.getLogger(__name__)

_BLUEPRINT = "gateway.yaml"
_CERTIFICATE = "certificate"
_LB = "lb"
# A gcluster command is running for the gateway in these states.
BUSY = ("c", "u", "t")


class GatewayNotReady(RuntimeError):
    """The gateway may still route to backend services that are about to be
    deleted: the message says what to do."""


# ------------------------------------------------------------------ apps


def publish(owner, routes):
    """Record an app's routes, once its backend services exist, and route
    them if the project has a ready gateway. routes: [{name, backend_service,
    title, link?, path?, install_seconds?}], where link is the app's page in
    OFE. Best effort: the app works without its routes, and the gateway's
    page shows a failure. Returns whether they are routed."""
    project_id = owner.project_id
    for route in routes:
        taken = IAPRoute.objects.filter(
            project_id=project_id, name=route["name"]).exclude(owner=owner)
        if taken.exists():
            # Never take over another app's hostname.
            logger.error("IAP route %s in project %s belongs to another "
                         "resource; not publishing it", route["name"],
                         project_id)
            continue
        IAPRoute.objects.update_or_create(
            project_id=project_id, name=route["name"],
            defaults={
                "owner": owner,
                "backend_service": route["backend_service"],
                "title": route["title"],
                "link": route.get("link", ""),
                "path": route.get("path", "/"),
                "install_seconds": route.get("install_seconds"),
            },
        )
    try:
        return sync_project(project_id)
    except Exception:  # pylint: disable=broad-except
        logger.exception("Could not route the IAP gateway of project %s",
                         project_id)
        return False


def withdraw(owner, keep=()):
    """Remove an app's routes, except those named in keep, before their
    backend services are deleted. Raises if the gateway may still route to
    them: a URL map that names a backend service stops it being deleted."""
    IAPRoute.objects.filter(owner=owner).exclude(name__in=keep).delete()
    sync_project(owner.project_id)


def sync_project(project_id):
    """Bring the project's gateway, if any, in line with its routes. Returns
    whether a ready gateway routes them."""
    gateway = IAPGateway.in_project(project_id)
    if gateway is None:
        return False
    return IAPGatewayInfo(gateway).sync()


# --------------------------------------------------------------- health


def backend_state(credentials, backend_service, install_seconds=None,
                  updating=False):
    """An app's state from its backend service's health check:

      ready      an endpoint passes the health check
      starting   none does yet: the check has not run, the gateway is
                 adding the route, or a host started less than
                 install_seconds ago
      unhealthy  none does, after that, or the backend service is missing
      unknown    the health could not be read
    """
    try:
        endpoints = cloud_info.get_backend_health(credentials, backend_service)
        if endpoints is None:  # the backend service does not exist
            return "starting" if updating else "unhealthy"
        if any(state == "HEALTHY" for _, state in endpoints):
            return "ready"
        if updating or not endpoints or (install_seconds and any(
            _recently_started(credentials, link, install_seconds)
            for link, _ in endpoints
        )):
            return "starting"
        return "unhealthy"
    except Exception:  # pylint: disable=broad-except
        logger.warning("Could not read health of %s", backend_service,
                       exc_info=True)
        return "unknown"


def _recently_started(credentials, instance_link, seconds):
    started = cloud_info.get_instance_last_start(credentials, instance_link)
    if not started:
        return False
    started = datetime.fromisoformat(started.replace("Z", "+00:00"))
    return datetime.now(timezone.utc) - started < timedelta(seconds=seconds)


# ------------------------------------------------------------ blueprint


def get_log_file(gateway) -> Path:
    """The gateway's gcluster.log, shown on its page."""
    return _base_dir(gateway) / utils.GCLUSTER_LOG


def _base_dir(gateway) -> Path:
    return (utils.load_config()["baseDir"] / "iap_gateways"
            / f"gateway_{gateway.id}")


def _deployment_name(gateway) -> str:
    return f"ofe-iap-{gateway.id}"


def _route_keys(routes):
    """Routes as the load balancer has them, [{host, backend_service}] in
    host order, so two sets compare equal when they route the same."""
    return sorted(
        ({"host": r["host"], "backend_service": r["backend_service"]}
         for r in routes),
        key=lambda r: r["host"],
    )


def blueprint(gateway, routes) -> dict:
    """The gateway's blueprint, its load balancer routing routes
    ([{host, backend_service}]). Each group has its own state prefix."""
    name = _deployment_name(gateway)
    project_id = gateway.project_id
    bucket = utils.get_terraform_state_bucket()
    prefix = utils.terraform_state_prefix("iap_gateway", gateway.id)

    def backend(group):
        return {"type": "gcs", "configuration": {
            "bucket": bucket, "prefix": f"{prefix}/{group}"}}

    return {
        "blueprint_name": name,
        "vars": {
            "project_id": project_id,
            "deployment_name": name,
            "labels": {"created_by": SITE_NAME},
        },
        "deployment_groups": [{
            "group": _CERTIFICATE,
            "terraform_backend": backend(_CERTIFICATE),
            "modules": [{
                "id": "gateway_certificate",
                "source": "community/modules/network/managed-certificate",
                "outputs": ["dns_records"],
                "settings": {"name": name, "domains": [f"*.{gateway.domain}"]},
            }],
        }, {
            "group": _LB,
            "terraform_backend": backend(_LB),
            "modules": [{
                "id": "gateway_lb",
                "source": "community/modules/network/ext-app-lb",
                "settings": {
                    "name": name,
                    "address": gateway.address,
                    # managed-certificate's certificate_map, by name: `gcluster
                    # create -w` clears the outputs one group passes the next,
                    # so `deploy --only lb` could not read it.
                    "certificate_map": (
                        f"projects/{project_id}/locations/global/"
                        f"certificateMaps/{name}"
                    ),
                    "routes": [
                        {key: utils.escape_bp_expr(value)
                         for key, value in route.items()}
                        for route in _route_keys(routes)
                    ],
                },
            }],
        }],
    }


# ------------------------------------------------------------- gateway


class IAPGatewayInfo:
    """Deploys, updates and destroys one IAPGateway. status says what OFE
    is doing with it, cloud_state whether its resources may exist, and
    deployed_routes what its load balancer may route to."""

    def __init__(self, gateway):
        self.gateway = gateway
        self.gateway_dir = _base_dir(gateway)
        self.deployment_name = _deployment_name(gateway)

    def deploy(self):
        """Create the certificate, then route the project's apps."""
        with self._locked():
            deploying = False
            try:
                self._set(status="c")
                self._render(self.gateway.deployed_routes)
                deploying = True
                self._gcluster("deploy", _CERTIFICATE)
                self._set(cloud_state="m")
                self._record_certificate_dns()
                self._set(status="r")
            except Exception:
                if deploying and self.gateway.cloud_state != "m":
                    self._set(cloud_state="um")
                self._set(status="e")
                raise
        self.sync()

    def sync(self):
        """Bring the load balancer's routes in line with the project's
        IAPRoute rows. Returns whether the gateway is ready, so routes
        them."""
        with self._locked():
            deployed = _route_keys(self.gateway.deployed_routes)
            wanted = _route_keys(self.routes())
            ready = self.gateway.status in ("r", "u")
            if wanted == deployed:
                return ready
            if not ready:
                removing = [r["host"] for r in deployed if r not in wanted]
                if removing:
                    raise GatewayNotReady(
                        f"{self.gateway} is "
                        f"{self.gateway.get_status_display().lower()} and may "
                        f"still route to {', '.join(removing)}, whose backend "
                        "services cannot be deleted while it does. Deploy the "
                        "gateway again from its page, then retry."
                    )
                return False
            self._set(status="u")
            try:
                if wanted:
                    self._render(wanted)
                    # A failed deploy may leave the earlier routes or these.
                    self._set(deployed_routes=_route_keys(deployed + [
                        r for r in wanted if r not in deployed]))
                    self._gcluster("deploy", _LB)
                else:
                    # Destroyed with the routes it has: a URL map with none
                    # is invalid.
                    self._render(deployed)
                    self._gcluster("destroy", _LB)
                self._set(deployed_routes=wanted)
            except Exception:
                self._set(status="e")
                raise
            self._set(status="r")
            return True

    def destroy(self):
        """Remove the load balancer and the certificate. The apps' routes
        are kept, and published by the project's next gateway."""
        with self._locked():
            try:
                self._set(status="t", cloud_state="dm")
                deployed = _route_keys(self.gateway.deployed_routes)
                # Rendered from the database, as the deployment folder may be
                # missing (a rebuilt server).
                self._render(deployed)
                if deployed:
                    self._gcluster("destroy", _LB)
                    self._set(deployed_routes=[])
                self._gcluster("destroy", _CERTIFICATE)
                self._set(certificate_dns_record="", cloud_state="xm",
                          status="d")
            except Exception:
                # Some resources may remain: Destroy is offered again.
                self._set(cloud_state="um", status="e")
                raise

    # ------------------------------------------------------------ queries

    def _project_routes(self):
        return IAPRoute.objects.filter(
            project_id=self.gateway.project_id).order_by("name")

    def routes(self):
        """[{host, url, backend_service, title, link}] for each route."""
        project_id = self.gateway.project_id
        return [{
            "host": self.gateway.hostname(route.name),
            "url": route.url(self.gateway),
            "backend_service": (f"projects/{project_id}/global/"
                                f"backendServices/{route.backend_service}"),
            "title": route.title,
            "link": route.link,
        } for route in self._project_routes()]

    def route_states(self):
        """{host: backend_state} for each route. While the gateway adds a
        route, its health check may not have run yet."""
        credentials = self.gateway.cloud_credential.detail
        updating = self.gateway.status == "u"
        return {
            self.gateway.hostname(route.name): backend_state(
                credentials, route.backend_service, route.install_seconds,
                updating)
            for route in self._project_routes()
        }

    def dns_status(self):
        """The records the gateway needs, each with what public DNS answers
        for it: state "ok", "outdated", "missing" or "unknown", and the
        values "found"."""

        def check(record):
            # Any name under the wildcard will do.
            name = record["name"].rstrip(".").replace("*", "ofe-check", 1)
            expected = record["data"].rstrip(".").lower()
            try:
                found = cloud_info.get_public_dns_records(name, record["type"])
            except Exception:  # pylint: disable=broad-except
                logger.warning("Could not look up %s", name, exc_info=True)
                return {**record, "state": "unknown", "found": []}
            if expected in found:
                state = "ok"
            else:
                state = "outdated" if found else "missing"
            return {**record, "state": state, "found": found}

        return [check(record) for record in self.gateway.dns_records()]

    def certificate_state(self):
        """ACTIVE, PROVISIONING or FAILED; None before the certificate
        exists, "UNKNOWN" if it cannot be read. It becomes ACTIVE some time
        after its DNS record resolves."""
        try:
            return cloud_info.get_managed_certificate_state(
                self.gateway.cloud_credential.detail, self.deployment_name)
        except Exception:  # pylint: disable=broad-except
            logger.warning("Could not read certificate state", exc_info=True)
            return "UNKNOWN"

    # ---------------------------------------------------------- internals

    def _credentials_file(self):
        return self.gateway_dir / "cloud_credentials"

    def _render(self, routes):
        """Write the blueprint, its load balancer routing routes, and
        `gcluster create` the deployment folder from it."""
        utils.write_credentials_file(self._credentials_file(),
                                     self.gateway.cloud_credential.detail)
        (self.gateway_dir / _BLUEPRINT).write_text(
            yaml.safe_dump(blueprint(self.gateway, routes), sort_keys=False),
            encoding="utf-8",
        )
        utils.run_gcluster(self.gateway_dir, "create", _BLUEPRINT, "-w",
                           credentials_file=self._credentials_file())

    def _gcluster(self, command, group):
        utils.run_gcluster(
            self.gateway_dir, command, self.deployment_name,
            "--only", group, "--auto-approve",
            credentials_file=self._credentials_file(),
        )

    def _record_certificate_dns(self):
        state = utils.get_terraform_state(
            self.gateway_dir / self.deployment_name / _CERTIFICATE,
            {"GOOGLE_APPLICATION_CREDENTIALS": str(self._credentials_file())},
        )
        # The wildcard is the only domain, so there is one record.
        [record] = state["outputs"]["dns_records_gateway_certificate"]["value"]
        self._set(certificate_dns_record=json.dumps(record))

    def _set(self, **fields):
        for name, value in fields.items():
            setattr(self.gateway, name, value)
        self.gateway.save(update_fields=list(fields))

    @contextmanager
    def _locked(self):
        """One render and gcluster run at a time in the gateway's folder
        (apps publishing at once each sync it), each starting from the
        record as the last one saved it."""
        self.gateway_dir.mkdir(parents=True, exist_ok=True)
        # Owner-only: it holds the credential and the deployment.
        self.gateway_dir.chmod(0o700)
        with (self.gateway_dir / ".lock").open("w") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX)
            try:
                self.gateway.refresh_from_db()
                yield
            finally:
                fcntl.flock(lock, fcntl.LOCK_UN)

