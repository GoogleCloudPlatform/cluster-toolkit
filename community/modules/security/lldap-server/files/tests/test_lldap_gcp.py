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

"""Tests of lldap_gcp with urllib replaced; no network is used."""

import base64
import http.client
import importlib
import io
import json
import os
import stat
import sys
import urllib.error

import pytest

FILES_DIR = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
if FILES_DIR not in sys.path:
    sys.path.insert(0, FILES_DIR)

TOKEN_URL = "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token"


class Resp:
    """Minimal urlopen() response."""

    def __init__(self, body, etag=""):
        self.body = body if isinstance(body, bytes) else body.encode("utf-8")
        self.headers = {"ETag": etag}

    def read(self):
        return self.body

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        return False


def http_error(url, code, detail=b"detail"):
    return urllib.error.HTTPError(url, code, "error", {}, io.BytesIO(detail))


class FakeNet:
    """Answers urlopen() calls from queued results, per URL prefix.

    A queued item is a Resp to return or an exception to raise. Token
    requests get a fresh token ("tok1", "tok2", ...) unless queued.
    """

    def __init__(self):
        self.queues = {}
        self.calls = []
        self.tokens = 0

    def queue(self, prefix, *items):
        self.queues.setdefault(prefix, []).extend(items)

    def urlopen(self, req, timeout=None):
        url = req.full_url
        self.calls.append((req.get_method(), url, req.get_header("Authorization")))
        for prefix, items in self.queues.items():
            if url.startswith(prefix) and items:
                item = items.pop(0)
                if isinstance(item, BaseException):
                    raise item
                return item
        if url == TOKEN_URL:
            self.tokens += 1
            return Resp(json.dumps({"access_token": f"tok{self.tokens}", "expires_in": 3600}))
        raise AssertionError("unexpected request " + url)

    def api_calls(self):
        return [c for c in self.calls if not c[1].startswith(TOKEN_URL)]


@pytest.fixture(name="gcp")
def fixture_gcp(monkeypatch):
    import lldap_gcp  # pylint: disable=import-outside-toplevel
    mod = importlib.reload(lldap_gcp)
    net = FakeNet()
    clock = {"now": 1000.0}
    sleeps = []
    monkeypatch.setattr(mod.urllib.request, "urlopen", net.urlopen)
    monkeypatch.setattr(mod.time, "monotonic", lambda: clock["now"])
    monkeypatch.setattr(mod.time, "sleep", sleeps.append)
    return mod, net, clock, sleeps


SECRET = "https://secretmanager.googleapis.com/v1/projects/p/secrets/s"


def payload(value):
    return Resp(json.dumps({"payload": {"data": base64.b64encode(value).decode()}}))


def test_token_is_cached_on_the_monotonic_clock(gcp, monkeypatch):
    mod, net, clock, _ = gcp
    # A wall clock step must not matter.
    monkeypatch.setattr(mod.time, "time", lambda: 0.0)
    assert mod.access_token() == "tok1"
    clock["now"] += 3000
    assert mod.access_token() == "tok1"
    clock["now"] += 600  # within 60 s of expiry
    assert mod.access_token() == "tok2"


def test_metadata_error_while_getting_the_token_is_retried(gcp):
    mod, net, _, sleeps = gcp
    net.queue(TOKEN_URL, urllib.error.URLError("metadata unreachable"))
    net.queue(SECRET, payload(b"v"))
    assert mod.secret_get("p", "s") == b"v"
    assert len(sleeps) == 1


def test_401_drops_the_token_and_retries_once(gcp):
    mod, net, _, sleeps = gcp
    net.queue(SECRET, http_error(SECRET, 401), payload(b"v"))
    assert mod.secret_get("p", "s") == b"v"
    auth = [c[2] for c in net.api_calls()]
    assert auth == ["Bearer tok1", "Bearer tok2"]
    assert sleeps == []


def test_second_401_is_an_error(gcp):
    mod, net, _, _ = gcp
    net.queue(SECRET, http_error(SECRET, 401), http_error(SECRET, 401, b"denied"))
    with pytest.raises(RuntimeError, match="HTTP 401: denied"):
        mod.secret_get("p", "s")


@pytest.mark.parametrize("error", [
    http_error(SECRET, 429),
    http_error(SECRET, 503),
    urllib.error.URLError("refused"),
    TimeoutError("read timed out"),
    ConnectionResetError("reset"),
    http.client.RemoteDisconnected("closed"),
], ids=["429", "503", "urlerror", "timeout", "reset", "remote-disconnected"])
def test_transient_errors_are_retried(gcp, error):
    mod, net, _, sleeps = gcp
    net.queue(SECRET, error, payload(b"v"))
    assert mod.secret_get("p", "s") == b"v"
    assert sleeps == [2]


def test_retries_back_off_and_give_up(gcp):
    mod, net, _, sleeps = gcp
    net.queue(SECRET, *[TimeoutError("slow")] * 6)
    with pytest.raises(RuntimeError, match="slow"):
        mod.secret_get("p", "s")
    assert sleeps == [2, 4, 8, 16, 32]


def test_403_is_not_retried(gcp):
    mod, net, _, sleeps = gcp
    net.queue(SECRET, http_error(SECRET, 403, b"forbidden"))
    with pytest.raises(RuntimeError, match="HTTP 403: forbidden"):
        mod.secret_get("p", "s")
    assert sleeps == [] and len(net.api_calls()) == 1


def test_404_raises_not_found(gcp):
    mod, net, _, _ = gcp
    net.queue(SECRET, http_error(SECRET, 404))
    with pytest.raises(mod.NotFound):
        mod.secret_get("p", "s")


def test_secret_add_posts_base64_payload(gcp, monkeypatch):
    mod, net, _, _ = gcp
    sent = []
    real = net.urlopen

    def capture(req, timeout=None):
        if req.full_url.endswith(":addVersion"):
            sent.append(json.loads(req.data))
        return real(req, timeout)

    monkeypatch.setattr(mod.urllib.request, "urlopen", capture)
    net.queue(SECRET + ":addVersion", Resp("{}"))
    mod.secret_add("p", "s", b"pw")
    assert sent == [{"payload": {"data": base64.b64encode(b"pw").decode()}}]


def test_secret_has_version_follows_pages(gcp):
    mod, net, _, _ = gcp
    net.queue(SECRET + "/versions",
              Resp(json.dumps({"versions": [{"state": "DESTROYED"}], "nextPageToken": "n"})),
              Resp(json.dumps({"versions": [{"state": "ENABLED"}]})))
    assert mod.secret_has_version("p", "s") is True
    assert net.api_calls()[1][1].endswith("/versions?pageToken=n")


def test_secret_has_version_false_without_enabled_versions(gcp):
    mod, net, _, _ = gcp
    net.queue(SECRET + "/versions", Resp(json.dumps({"versions": [{"state": "DISABLED"}]})))
    assert mod.secret_has_version("p", "s") is False
    net.queue(SECRET + "/versions", Resp(b""))
    assert mod.secret_has_version("p", "s") is False


def test_cli_secret_get(gcp, tmp_path):
    mod, net, _, _ = gcp
    out = tmp_path / "out"
    net.queue(SECRET, payload(b"value"))
    assert mod.main(["x", "secret-get", "p", "s", str(out)]) == 0
    assert out.read_bytes() == b"value"
    assert stat.S_IMODE(out.stat().st_mode) == 0o600


def test_cli_secret_get_exits_3_when_there_is_no_version(gcp, tmp_path):
    mod, net, _, _ = gcp
    net.queue(SECRET, http_error(SECRET, 404))
    out = tmp_path / "out"
    assert mod.main(["x", "secret-get", "p", "s", str(out)]) == 3
    assert not out.exists()


def test_cli_secret_ensure_generates_and_stores_a_value(gcp, tmp_path):
    mod, net, _, _ = gcp
    net.queue(SECRET + "/versions/latest:access", http_error(SECRET, 404))
    net.queue(SECRET + ":addVersion", Resp("{}"))
    out = tmp_path / "out"
    assert mod.main(["x", "secret-ensure", "p", "s", str(out)]) == 0
    value = out.read_text()
    assert len(value) == 32 and value.isalnum()


def test_cli_secret_ensure_reuses_the_stored_value(gcp, tmp_path):
    mod, net, _, _ = gcp
    net.queue(SECRET, payload(b"kept"))
    out = tmp_path / "out"
    assert mod.main(["x", "secret-ensure", "p", "s", str(out)]) == 0
    assert out.read_bytes() == b"kept"
    assert not any(c[1].endswith(":addVersion") for c in net.calls)


@pytest.mark.parametrize("current,adds", [(b"same", 0), (b"old", 1), (None, 1)])
def test_cli_secret_sync_adds_only_on_change(gcp, tmp_path, current, adds):
    mod, net, _, _ = gcp
    src = tmp_path / "in"
    src.write_bytes(b"same")
    net.queue(SECRET + "/versions/latest:access",
              payload(current) if current is not None else http_error(SECRET, 404))
    net.queue(SECRET + ":addVersion", Resp("{}"))
    assert mod.main(["x", "secret-sync", "p", "s", str(src)]) == 0
    assert sum(c[1].endswith(":addVersion") for c in net.calls) == adds


def test_cli_gcs_upload(gcp, tmp_path):
    mod, net, _, _ = gcp
    src = tmp_path / "a.tar.gz"
    src.write_bytes(b"data")
    net.queue("https://storage.googleapis.com/upload/storage/v1/b/bkt/o?", Resp("{}"))
    assert mod.main(["x", "gcs-upload", "bkt", "lldap/a.tar.gz", str(src)]) == 0
    method, url, _ = net.api_calls()[0]
    assert method == "POST" and "name=lldap%2Fa.tar.gz" in url


def test_cli_metadata(gcp, capsys):
    mod, net, _, _ = gcp
    net.queue("http://metadata.google.internal/computeMetadata/v1/instance/hostname",
              Resp("vm.example.internal"))
    assert mod.main(["x", "metadata", "instance/hostname"]) == 0
    assert capsys.readouterr().out == "vm.example.internal\n"


@pytest.mark.parametrize("argv", [["x"], ["x", "nope"], ["x", "secret-get", "p"]])
def test_cli_usage_errors_exit_2(gcp, argv):
    mod, _, _, _ = gcp
    assert mod.main(argv) == 2
