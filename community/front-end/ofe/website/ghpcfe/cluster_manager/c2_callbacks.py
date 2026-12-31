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
"""Named response callback handlers for C2 ACK and UPDATE messages."""

from decimal import Decimal, InvalidOperation
import logging
import math

# Models are imported lazily inside each handler so this module can be loaded
# during Django app startup before all models are ready.
# pylint: disable=import-outside-toplevel

logger = logging.getLogger(__name__)

_APP_STATUSES = frozenset({"p", "q", "i", "r", "e"})
_CLUSTER_SYNC_STATUSES = frozenset({"i", "r", "e"})
_JOB_STATUSES = frozenset({"p", "q", "d", "r", "u", "c", "e"})
_MAX_SLURM_JOB_ID = 2**31 - 1  # Django PositiveIntegerField upper bound
_JOB_COST_QUANT = Decimal("0.001")
_MAX_JOB_COST = Decimal("999999999.999")  # Job.job_cost DecimalField(12, 3)


def _is_valid_id(value):
    return isinstance(value, int) and not isinstance(value, bool) and value >= 0


def _coerce_str(value):
    return value if isinstance(value, str) else ""


def _coerce_finite_float(value, default):
    if isinstance(value, bool) or value is None:
        return default
    try:
        parsed = float(value)
    except (TypeError, ValueError):
        return default
    return parsed if math.isfinite(parsed) else default


def _coerce_slurm_job_id(value):
    if _is_valid_id(value):
        parsed = value
    elif isinstance(value, str) and value.isascii() and value.isdigit():
        stripped = value.lstrip("0") or "0"
        if len(stripped) > 10:
            return None
        parsed = int(stripped)
    else:
        return None
    return parsed if 1 <= parsed <= _MAX_SLURM_JOB_ID else None


def _validate_entity_id(message, data, key, label):
    expected_id = data.get(key)
    if not _is_valid_id(expected_id):
        logger.error(
            "%s callback has invalid stored %s %r. Ignoring",
            label,
            key,
            expected_id,
        )
        return None
    incoming_id = message.get(key)
    if not _is_valid_id(incoming_id) or incoming_id != expected_id:
        logger.error(
            "%s ID mismatch versus callback: expected %r, received %r",
            label,
            expected_id,
            incoming_id,
        )
        return None
    return expected_id


def _validate_app_install(message, data):
    app_id = _validate_entity_id(message, data, "app_id", "Application")
    if app_id is None:
        return None, None
    if "log_message" in message:
        logger.info("Install log message: %s", message["log_message"])
    new_status = message.get("status")
    if not new_status:
        return None, None
    if not isinstance(new_status, str) or new_status not in _APP_STATUSES:
        logger.warning(
            "Ignoring app install callback for app %s with invalid status %r",
            app_id,
            new_status,
        )
        return None, None
    return app_id, new_status


def app_install(message, data):
    """Handle INSTALL_APPLICATION response messages."""
    from ..models import Application

    app_id, new_status = _validate_app_install(message, data)
    if not new_status:
        return
    cluster_id = data.get("cluster_id")
    # Pub/Sub delivers at-least-once and unordered, and the subscriber
    # dispatches messages concurrently, so a delayed or redelivered
    # non-terminal update (p/q/i) can be applied after the terminal one
    # and must not revert a finished install back to "installing".
    # Apply terminal states unconditionally; apply non-terminal states
    # only while not already terminal, atomically at the database level
    # so concurrent callbacks cannot lose the terminal write.
    qs = Application.objects.filter(pk=app_id, cluster_id=cluster_id)
    if new_status in ("r", "e"):
        qs.update(status=new_status)
    else:
        qs.exclude(status__in=("r", "e")).update(status=new_status)


def spack_install(message, data):
    """Handle SPACK_INSTALL response messages."""
    from ..models import Application, SpackApplication

    app_id, new_status = _validate_app_install(message, data)
    if not new_status:
        return
    cluster_id = data.get("cluster_id")
    # See app_install: guard against a concurrent or out-of-order non-terminal
    # update clobbering a completed install using atomic database-level updates.
    app_qs = Application.objects.filter(pk=app_id, cluster_id=cluster_id)
    if new_status == "r":
        updated = app_qs.update(
            status="r",
            load_command=_coerce_str(message.get("load_command", "")),
            installed_architecture=_coerce_str(message.get("spack_arch", "")),
            compiler=_coerce_str(message.get("compiler", "")),
            mpi=_coerce_str(message.get("mpi", "")),
        )
        if updated:
            # spack_hash lives on the SpackApplication subclass table; gate on
            # the cluster-scoped parent update and filter by pk only to avoid a
            # multi-table filter in update().
            SpackApplication.objects.filter(pk=app_id).update(
                spack_hash=_coerce_str(message.get("spack_hash", ""))
            )
    elif new_status == "e":
        app_qs.update(status="e")
    else:
        app_qs.exclude(status__in=("r", "e")).update(status=new_status)


def cluster_sync(message, data):
    """Handle SYNC response messages."""
    from ..models import Cluster

    cluster_id = data.get("cluster_id")
    logger.info("Received SYNC Complete: %s", message)
    raw_status = message.get("status")
    if raw_status is None:
        new_status = "r"
    elif isinstance(raw_status, str) and raw_status in _CLUSTER_SYNC_STATUSES:
        new_status = raw_status
    else:
        logger.warning(
            "Ignoring SYNC callback for cluster %s with invalid status %r",
            cluster_id,
            raw_status,
        )
        return

    # On successful sync, c2daemon sends ACK(status="i") and immediately
    # restarts, emitting CLUSTER_STATUS(status="r"). Avoid letting delayed
    # sync replies resurrect terminating/deleted clusters or revert active ones.
    qs = Cluster.objects.filter(pk=cluster_id).exclude(status__in=("d", "t"))
    if new_status == "i":
        qs = qs.exclude(status__in=("r", "e", "re", "s"))
    updated = qs.update(status=new_status)
    if not updated and not Cluster.objects.filter(pk=cluster_id).exists():
        logger.warning(
            "Ignoring SYNC callback for missing cluster %s", cluster_id
        )


def job_run(message, data):
    """Handle RUN_JOB response messages."""
    from ..models import Job

    job_id = _validate_entity_id(message, data, "job_id", "Job")
    if job_id is None:
        return

    new_status = message.get("status")
    if not isinstance(new_status, str) or new_status not in _JOB_STATUSES:
        logger.warning(
            "Ignoring job callback for job %s with invalid status %r",
            job_id,
            new_status,
        )
        return

    cluster_id = data.get("cluster_id")
    job_qs = Job.objects.filter(pk=job_id, cluster_id=cluster_id)
    logger.info("Processing job message, id %s, status %s", job_id, new_status)

    if "slurm_job_id" in message:
        slurm_job_id = _coerce_slurm_job_id(message["slurm_job_id"])
        if slurm_job_id is not None:
            job_qs.filter(slurm_jobid__isnull=True).update(
                slurm_jobid=slurm_job_id
            )

    if new_status in ("c", "e"):
        pricing = job_qs.values("number_of_nodes", "node_price").first()
        if pricing is None:
            logger.warning(
                "Ignoring job callback for missing job %s on cluster %s",
                job_id,
                cluster_id,
            )
            return

        runtime = _coerce_finite_float(message.get("job_runtime"), 0.0)
        if runtime < 0:
            runtime = 0.0
        result_unit = _coerce_str(message.get("result_unit", ""))[:20]
        result_value = _coerce_finite_float(message.get("result_value"), None)

        try:
            job_runtime_hours = Decimal(str(runtime)) / Decimal(3600)
            job_cost = (
                Decimal(pricing["number_of_nodes"])
                * job_runtime_hours
                * pricing["node_price"]
            )
            if not job_cost.is_finite() or job_cost < 0:
                job_cost = Decimal(0)
            else:
                job_cost = job_cost.quantize(_JOB_COST_QUANT)
                if job_cost > _MAX_JOB_COST:
                    logger.error(
                        "Calculated job cost %s exceeds field limit for job %s",
                        job_cost,
                        job_id,
                    )
                    job_cost = Decimal(0)
        except (InvalidOperation, TypeError, ValueError) as err:
            logger.error("Error calculating job cost: %s", err)
            job_cost = Decimal(0)

        job_qs.update(
            status=new_status,
            runtime=runtime,
            result_unit=result_unit,
            result_value=result_value,
            job_cost=job_cost,
        )
    else:
        # Guard against delayed non-terminal updates reverting a finished job.
        updated = job_qs.exclude(status__in=("c", "e")).update(
            status=new_status
        )
        if not updated and not job_qs.exists():
            logger.warning(
                "Ignoring job callback for missing job %s on cluster %s",
                job_id,
                cluster_id,
            )


# C2Callback rows store these names; keep existing keys while rows may refer to them.
RESPONSE_CALLBACKS = {
    "app_install": app_install,
    "cluster_sync": cluster_sync,
    "job_run": job_run,
    "spack_install": spack_install,
}
