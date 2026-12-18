"""Closing a direct shell session hangs up the processes it started."""

import re
from pathlib import Path
from unittest.mock import MagicMock

import pytest

import main as main_module
from utils.shell_session import HANGUP_SCRIPT, HANGUP_TIMEOUT_SECONDS, hang_up_shell, shell_environment


def _api():
    api = MagicMock()
    api.exec_create.side_effect = lambda container, **kw: {"Id": f"exec-{api.exec_create.call_count}"}
    return api


@pytest.mark.asyncio
async def test_hang_up_runs_a_detached_exec_that_names_the_session_only_in_its_environment():
    client = MagicMock(api=_api())

    await hang_up_shell(client, "abc123abc123", "sess-1")

    client.api.exec_create.assert_called_once_with(
        "abc123abc123", cmd=["/bin/sh", "-c", HANGUP_SCRIPT], environment={"DOCKMON_KILL_SESSION": "sess-1"},
    )
    assert "sess-1" not in HANGUP_SCRIPT
    client.api.exec_start.assert_called_once_with("exec-1", detach=True)


@pytest.mark.asyncio
async def test_hang_up_failure_is_swallowed():
    client = MagicMock(api=_api())
    client.api.exec_create.side_effect = RuntimeError("container stopped")

    await hang_up_shell(client, "abc123abc123", "sess-1")


def test_shell_environment_carries_the_marker():
    assert shell_environment("sess-1") == {"TERM": "xterm-256color", "DOCKMON_SHELL_SESSION": "sess-1"}


class _ClosingWebSocket:
    def __init__(self):
        self.accepted = False

    async def accept(self):
        self.accepted = True

    async def receive(self):
        return {"type": "websocket.disconnect"}

    async def send_bytes(self, data):
        pass

    async def close(self, code=1000, reason=None):
        pass


@pytest.mark.asyncio
@pytest.mark.parametrize("attach_fails", [False, True])
async def test_direct_session_hangs_up_its_shell_on_close(monkeypatch, attach_fails):
    client = MagicMock(api=_api())
    client.containers.get.return_value = MagicMock(status="running", short_id="abc123abc123")
    sock = MagicMock()
    sock.recv.return_value = b""
    if attach_fails:
        client.api.exec_start.side_effect = lambda exec_id, **kw: (_ for _ in ()).throw(RuntimeError("attach")) if not kw.get("detach") else None
    else:
        client.api.exec_start.side_effect = lambda exec_id, **kw: None if kw.get("detach") else MagicMock(_sock=sock)
    monkeypatch.setitem(main_module.monitor.clients, "h-direct", client)

    await main_module._handle_direct_shell_session(_ClosingWebSocket(), "h-direct", "abc123abc123", {"username": "u"})

    shell_create, hangup_create = client.api.exec_create.call_args_list
    session_id = shell_create.kwargs["environment"]["DOCKMON_SHELL_SESSION"]
    assert session_id
    assert hangup_create.kwargs["environment"] == {"DOCKMON_KILL_SESSION": session_id}
    client.api.exec_start.assert_called_with("exec-2", detach=True)


@pytest.mark.asyncio
async def test_direct_session_closes_the_attach_response_before_its_socket(monkeypatch):
    client = MagicMock(api=_api())
    client.containers.get.return_value = MagicMock(status="running", short_id="abc123abc123")
    order = []
    attach = MagicMock()
    attach._sock.recv.return_value = b""
    attach._response.close.side_effect = lambda: order.append("response")
    attach.close.side_effect = lambda: order.append("socket")
    client.api.exec_start.side_effect = lambda exec_id, **kw: None if kw.get("detach") else attach
    monkeypatch.setitem(main_module.monitor.clients, "h-direct", client)

    await main_module._handle_direct_shell_session(_ClosingWebSocket(), "h-direct", "abc123abc123", {"username": "u"})

    assert order == ["response", "socket"]


AGENT_SHELL_GO = Path(__file__).resolve().parents[3] / "agent" / "internal" / "handlers" / "shell.go"


@pytest.mark.skipif(not AGENT_SHELL_GO.exists(), reason="agent source not present")
def test_hang_up_matches_the_agent():
    go = AGENT_SHELL_GO.read_text()

    script = re.search(r"^const shellHangupScript = `(.*)`$", go, re.M)
    assert script and script.group(1) == HANGUP_SCRIPT
    assert re.search(r"^const shellHangupTimeout = (\d+) \* time\.Second$", go, re.M).group(1) == str(HANGUP_TIMEOUT_SECONDS)
    assert '"DOCKMON_SHELL_SESSION=" + session.SessionID' in go
    assert '"DOCKMON_KILL_SESSION=" + session.SessionID' in go
