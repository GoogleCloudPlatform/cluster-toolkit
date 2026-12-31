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

"""Request routing in the broker: what gets a session, what is counted."""

import asyncio
import os
import socket
import tempfile
import types
from pathlib import Path

import pytest

pytest.importorskip("aiohttp")

from desktop_broker import novnc  # noqa: E402
from desktop_broker.app import Broker  # noqa: E402
from desktop_broker.errors import BrokerError  # noqa: E402
from desktop_broker.novnc import NoVncFrontend  # noqa: E402


class _Request:
    def __init__(self, path, upgrade=None, origin=None, host="login.example.com"):
        self.path = path
        self.host = host
        self.headers = {"Upgrade": upgrade} if upgrade else {}
        if origin is not None:
            self.headers["Origin"] = origin


class _Frontend(NoVncFrontend):
    def __init__(self):
        self.served = []

    async def handle(self, request, session):
        self.served.append((request.path, session))
        return "response"


class _Sessions:
    def __init__(self):
        self.ensured = 0
        self.opened = 0
        self.closed = 0

    def ensure_sync(self, username):
        self.ensured += 1
        return {"username": username}

    def connection_opened(self, username):
        self.opened += 1

    def connection_closed(self, username):
        self.closed += 1


class _Store:
    def __init__(self):
        self.touched = []

    def user_lock(self, username):
        return asyncio.Lock()

    def touch(self, username):
        self.touched.append(username)


@pytest.fixture
def broker():
    # Assembled by hand: the real constructor builds every component.
    broker = Broker.__new__(Broker)
    broker.frontend = _Frontend()
    broker.sessions = _Sessions()
    broker.store = _Store()

    async def authenticate(request):
        return "alice"

    broker.authenticate = authenticate
    return broker


def handle(broker, request):
    return asyncio.run(broker.handle(request))


@pytest.mark.parametrize("path", ["/", "/vnc.html", "/index.html"])
def test_entry_documents_get_a_session(broker, path):
    handle(broker, _Request(path))
    assert broker.sessions.ensured == 1
    assert broker.frontend.served == [(path, {"username": "alice"})]


@pytest.mark.parametrize("path", ["/app/ui.js", "/app/styles/base.css", "/app/images/icons/novnc.png"])
def test_static_assets_are_served_without_touching_the_session(broker, path):
    # A page load fetches dozens of these in parallel; each must not take the
    # user's lock, rewrite their record and probe the display.
    handle(broker, _Request(path))
    assert broker.sessions.ensured == 0
    assert broker.frontend.served == [(path, None)]


def test_websocket_is_counted_for_its_whole_life(broker):
    seen = {}

    async def relay(request, session):
        seen["open_during"] = broker.sessions.opened - broker.sessions.closed
        return "ws"

    broker.frontend.handle = relay
    assert handle(broker, _Request("/websockify", upgrade="websocket")) == "ws"
    assert broker.sessions.ensured == 1
    assert seen["open_during"] == 1
    assert broker.sessions.opened == broker.sessions.closed == 1
    # Closing is when the record last learns the desktop was in use.
    assert broker.store.touched == ["alice"]


def test_websocket_count_is_released_when_the_relay_fails(broker):
    async def failing_relay(request, session):
        raise OSError("display went away")

    broker.frontend.handle = failing_relay
    response = handle(broker, _Request("/websockify", upgrade="websocket"))
    assert response.status == 500
    assert broker.sessions.opened == broker.sessions.closed == 1
    assert broker.store.touched == ["alice"]


def test_needs_session_ignores_the_query_string():
    frontend = NoVncFrontend(types.SimpleNamespace(novnc_dir=None))
    # The runtime health check is /vnc.html?path=websockify; aiohttp's
    # request.path carries no query, which is what this relies on.
    assert frontend.needs_session(_Request("/vnc.html"))
    assert not frontend.needs_session(_Request("/vnc.html.map"))


class _Transport:
    def __init__(self, family):
        self.connection = types.SimpleNamespace(family=family)

    def get_extra_info(self, name):
        return self.connection if name == "socket" else None


class _Iap:
    def subject(self, headers):
        return headers["x-goog-iap-jwt-assertion"]


class _Directory:
    def username_for_subject(self, subject):
        return {"1234": "alice_example_com"}[subject]


def _tcp_request(assertion="1234"):
    request = _Request("/vnc.html")
    request.headers = {"x-goog-iap-jwt-assertion": assertion}
    request.transport = _Transport(socket.AF_INET)
    return request


def _authenticator(iap):
    broker = Broker.__new__(Broker)
    broker.iap = iap
    broker.oslogin = _Directory()
    return broker


def test_tcp_callers_are_named_by_their_iap_assertion():
    broker = _authenticator(_Iap())
    assert asyncio.run(broker.authenticate(_tcp_request())) == "alice_example_com"


def test_tcp_is_refused_without_an_iap_verifier():
    # The TCP listener only exists alongside a verifier; if one ever arrives
    # without it, nobody may be taken at their word.
    broker = _authenticator(None)
    with pytest.raises(BrokerError) as excinfo:
        asyncio.run(broker.authenticate(_tcp_request()))
    assert excinfo.value.status == 403


@pytest.mark.parametrize(
    "origin, host",
    [
        ("https://login.example.com", "login.example.com"),
        ("http://localhost:6080", "localhost:6080"),
        (None, "login.example.com"),
    ],
    ids=["load-balancer", "ssh-tunnel", "no-origin"],
)
def test_same_site_websockets_are_relayed(broker, origin, host):
    async def relay(request, session):
        return "ws"

    broker.frontend.handle = relay
    request = _Request("/websockify", upgrade="websocket", origin=origin, host=host)
    assert handle(broker, request) == "ws"


@pytest.mark.parametrize(
    "origin",
    ["https://evil.example.net", "https://login.example.com.evil.net", "null",
     "http://localhost:6080"],
)
def test_cross_site_websockets_are_refused_before_a_session(broker, origin):
    request = _Request("/websockify", upgrade="websocket", origin=origin)
    response = handle(broker, request)
    assert response.status == 403
    assert broker.sessions.ensured == 0
    assert broker.frontend.served == []


def _bind_display_listener(path):
    listener = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    listener.bind(str(path))
    listener.listen(1)
    return listener


@pytest.mark.parametrize("bad_uid", [None, 0, True])
def test_bridge_refuses_invalid_session_uid(bad_uid):
    frontend = NoVncFrontend(types.SimpleNamespace(novnc_dir=None))
    with pytest.raises(BrokerError) as excinfo:
        asyncio.run(frontend._bridge(_Request("/websockify"), {"uid": bad_uid, "vnc_socket": "/tmp/x.sock"}))
    assert excinfo.value.status == 403


def test_bridge_refuses_symlinked_display_socket_without_connecting():
    frontend = NoVncFrontend(types.SimpleNamespace(novnc_dir=None))
    with tempfile.TemporaryDirectory(dir="/tmp") as short:
        other_sock = Path(short) / "other.sock"
        link_sock = Path(short) / "vnc.sock"
        listener = _bind_display_listener(other_sock)
        link_sock.symlink_to(other_sock)
        try:
            with pytest.raises(BrokerError) as excinfo:
                asyncio.run(frontend._bridge(_Request("/websockify"), {"uid": 1001, "vnc_socket": str(link_sock)}))
            assert excinfo.value.status == 403
            listener.setblocking(False)
            with pytest.raises(BlockingIOError):
                listener.accept()
        finally:
            listener.close()


@pytest.mark.parametrize("peer_uid", [0, 1002])
def test_bridge_refuses_mismatched_peer_uid_and_closes_writer(monkeypatch, peer_uid):
    frontend = NoVncFrontend(types.SimpleNamespace(novnc_dir=None))
    state = {"closed": False, "prepared": False}

    class _FakeWriter:
        transport = object()

        def close(self):
            state["closed"] = True

        async def wait_closed(self):
            raise OSError("broken pipe")

    class _FakeWS:
        def __init__(self, **kwargs):
            self.prepared = False

        async def prepare(self, request):
            state["prepared"] = True

    async def fake_open(path):
        return object(), _FakeWriter()

    with tempfile.TemporaryDirectory(dir="/tmp") as short:
        sock_path = Path(short) / "vnc.sock"
        listener = _bind_display_listener(sock_path)
        monkeypatch.setattr(asyncio, "open_unix_connection", fake_open)
        monkeypatch.setattr(novnc.identity, "peer_uid", lambda transport: peer_uid)
        monkeypatch.setattr(novnc.web, "WebSocketResponse", _FakeWS)
        try:
            with pytest.raises(BrokerError) as excinfo:
                asyncio.run(frontend._bridge(_Request("/websockify"), {"uid": 1001, "vnc_socket": str(sock_path)}))
            assert excinfo.value.status == 403
            assert state == {"closed": True, "prepared": False}
        finally:
            listener.close()


@pytest.mark.skipif(
    os.getuid() == 0 or not hasattr(socket, "SO_PEERCRED"),
    reason="requires non-root uid on Linux",
)
def test_bridge_relays_bytes_for_owned_display_socket(monkeypatch):
    frontend = NoVncFrontend(types.SimpleNamespace(novnc_dir=None))
    received_by_client, received_by_display = [], []

    class _FakeWS:
        def __init__(self, **kwargs):
            self.prepared = self.closed = False

        async def prepare(self, request):
            self.prepared = True

        async def send_bytes(self, data):
            received_by_client.append(data)

        async def close(self):
            self.closed = True

        def __aiter__(self):
            async def gen():
                yield types.SimpleNamespace(type=novnc.WSMsgType.BINARY, data=b"from-browser")
                await asyncio.Event().wait()

            return gen()

    monkeypatch.setattr(novnc.web, "WebSocketResponse", _FakeWS)

    async def run():
        with tempfile.TemporaryDirectory(dir="/tmp") as short:
            sock_path = Path(short) / "vnc.sock"

            async def handle_display(reader, writer):
                received_by_display.append(await reader.read(64))
                writer.write(b"from-display")
                await writer.drain()
                writer.close()
                await writer.wait_closed()

            server = await asyncio.start_unix_server(handle_display, path=str(sock_path))
            try:
                ws = await frontend._bridge(
                    _Request("/websockify"),
                    {"uid": os.getuid(), "vnc_socket": str(sock_path)},
                )
                assert ws.prepared and ws.closed
            finally:
                server.close()
                await server.wait_closed()

    asyncio.run(run())
    assert received_by_display == [b"from-browser"]
    assert received_by_client == [b"from-display"]
