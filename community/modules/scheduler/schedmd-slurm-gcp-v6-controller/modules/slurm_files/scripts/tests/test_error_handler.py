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

import json

import httplib2
import pytest
from googleapiclient.errors import HttpError  # type: ignore

from error_handler import classify_gcp_error, extract_gcp_error, Action


def _http_error(status: int, **error) -> HttpError:
    """An HttpError with message "Too many requests" and the given extra fields in its JSON error."""
    body = json.dumps({"error": {"code": status, "message": "Too many requests", **error}})
    return HttpError(httplib2.Response({"status": str(status), "content-type": "application/json"}), body.encode())


@pytest.mark.parametrize("exc, expected", [
    # not an API error: the text is both reason and details
    (RuntimeError("createInstances operation failed"), ("createInstances operation failed",) * 2),
    # the reasons of error_details go in front, a repeated reason is used once
    (
        _http_error(403, errors=[{"reason": "rateLimitExceeded", "message": "a"}, {"reason": "rateLimitExceeded", "message": "b"}]),
        ("rateLimitExceeded: Too many requests", "a; b"),
    ),
    # no error_details: the message is both reason and details
    (_http_error(403, errors=[]), ("Too many requests", "Too many requests")),
    # error.details is used when present; its entries without a message are not put in the details
    (
        _http_error(
            403,
            errors=[{"reason": "rateLimitExceeded", "message": "Too many requests"}],
            details=[{"@type": "type.googleapis.com/google.rpc.ErrorInfo", "reason": "RATE_LIMIT_EXCEEDED"}, {"@type": "type.googleapis.com/google.rpc.Help"}],
        ),
        ("RATE_LIMIT_EXCEEDED: Too many requests", "Too many requests"),
    ),
    # HTTP 429 without a reason is a rate limit
    (_http_error(429), ("rate_limit_exceeded: Too many requests", "Too many requests")),
])
def test_extract_gcp_error(exc, expected):
    assert extract_gcp_error(exc) == expected


@pytest.mark.parametrize("error_code, expected_comment", [
    ("ZONE_RESOURCE_POOL_EXHAUSTED", "GCP Capacity Exhausted: msg"),
    ("rateLimitExceeded: Too many requests", "GCP Rate Limit Exceeded: msg"),
    # a rate limit whose text says "Quota exceeded" is still a rate limit
    ("RATE_LIMIT_EXCEEDED: Quota exceeded for quota metric 'Queries'", "GCP Rate Limit Exceeded: msg"),
    ("QUOTA_EXCEEDED", "GCP Quota Exceeded: msg"),
])
def test_classify_gcp_error_comment(error_code, expected_comment):
    assert classify_gcp_error(error_code, "msg") == (Action.REQUEUE, expected_comment)

class TestErrorHandler:
    @pytest.mark.parametrize("error_code, error_msg, expected_action", [
        # Explicit Quota/Capacity failures -> REQUEUE
        ("quotaExceeded", "Quota PREEMPTIBLE_CPUS exceeded", Action.REQUEUE),
        ("quotaExceeded: Quota exceeded for quota metric", "Rate limit", Action.REQUEUE),
        ("ZONE_RESOURCE_POOL_EXHAUSTED", "The zone 'abc' does not have enough resources", Action.REQUEUE),
        ("RESOURCE_EXHAUSTED", "Resource exhausted", Action.REQUEUE),
        ("RATE_LIMIT_EXCEEDED", "rateLimitExceeded", Action.REQUEUE),
        ("rateLimitExceeded: Too many requests", "Too many requests", Action.REQUEUE),
        ("Rate Limit Exceeded", "HttpError 403 Rate Limit Exceeded", Action.REQUEUE),
        (
            "VM_MIN_COUNT_NOT_REACHED+RESOURCE_ALREADY_EXISTS",
            "VM_MIN_COUNT_NOT_REACHED: min count not reached; RESOURCE_ALREADY_EXISTS: already exists",
            Action.REQUEUE,
        ),
        
        # Message fallback match -> REQUEUE
        ("random_code", "we do not have sufficient capacity for this instance type", Action.REQUEUE),
        ("The zone does not have sufficient capacity", "", Action.REQUEUE),

        # Non-capacity errors -> IGNORE
        ("invalidParameter", "Invalid value for field 'resource.networkInterfaces[0].network'", Action.IGNORE),
        ("notFound", "The resource 'projects/.../machineTypes/a3-highgpu-8g' was not found", Action.IGNORE),
        ("permissionDenied", "Required 'compute.instances.create' permission for 'projects/abc'", Action.IGNORE),
    ])
    def test_classify_gcp_error(self, error_code, error_msg, expected_action):
        action, _ = classify_gcp_error(error_code, error_msg)
        assert action == expected_action
