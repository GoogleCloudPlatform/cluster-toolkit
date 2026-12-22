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

import enum

class Action(enum.Enum):
    REQUEUE = "REQUEUE"
    IGNORE = "IGNORE"

_CAPACITY_CODES = ("zone_resource_pool_exhausted", "vm_min_count_not_reached", "insufficient_resource_capacity", "resource_exhausted")
_RATE_LIMIT_CODES = ("rate_limit_exceeded", "ratelimitexceeded", "rate limit exceeded")


def extract_gcp_error(exc: Exception) -> tuple[str, str]:
    """
    Returns (reason, details) of an API exception, ready for classify_gcp_error.
    Reasons from the structured error_details of an HttpError are put in front of
    the reason, e.g. "rateLimitExceeded: Too many requests". An HTTP 429 without
    a reason counts as a rate limit.
    """
    reason = exc._get_reason() if hasattr(exc, "_get_reason") else str(exc) # type: ignore
    details = reason
    reasons: dict[str, None] = {}
    err_details = getattr(exc, "error_details", None)
    if err_details:
        if isinstance(err_details, list):
            reasons = dict.fromkeys(
                str(err["reason"])
                for err in err_details
                if isinstance(err, dict) and err.get("reason")
            )
            # entries without a message (e.g. ErrorInfo, Help) are left out
            messages = dict.fromkeys(
                str(err["message"]) if isinstance(err, dict) else str(err)
                for err in err_details
                if not isinstance(err, dict) or err.get("message")
            )
            if messages:
                details = "; ".join(messages)
        else:
            details = str(err_details)
    if not reasons and getattr(getattr(exc, "resp", None), "status", None) == 429:
        reasons = {"rate_limit_exceeded": None}
    if reasons:
        reason = f"{'+'.join(reasons)}: {reason}"
    return reason, details

def classify_gcp_error(error_code: str, error_message: str) -> tuple[Action, str]:
    """
    Classifies a GCP API error into an actionable Slurm response.
    Returns: (Action Enum, Normalized Reason String)
    """
    msg_lower = error_message.lower()
    code_lower = error_code.lower()

    # 1. API Rate Limits -> Transient, require REQUEUE
    # Checked first: the message of a rate limit often reads "Quota exceeded for quota metric ...".
    if any(code in code_lower for code in _RATE_LIMIT_CODES):
        return Action.REQUEUE, f"GCP Rate Limit Exceeded: {error_message}"

    # 2. Quota Errors -> Transient (active usage limits), require REQUEUE
    if (("quota" in code_lower and "exceeded" in code_lower) or 
        ("quota" in msg_lower and "exceeded" in msg_lower)):
        return Action.REQUEUE, f"GCP Quota Exceeded: {error_message}"
        
    # 3. Capacity Errors -> Transient, require REQUEUE
    if (any(code in code_lower for code in _CAPACITY_CODES)
            or "sufficient capacity" in code_lower
            or "sufficient capacity" in msg_lower):
        return Action.REQUEUE, f"GCP Capacity Exhausted: {error_message}"

    # 4. Default fallback
    return Action.IGNORE, f"GCP Error [{error_code}]: {error_message}"
