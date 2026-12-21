"""Who keeps the live stats running: browsers do, an always-connected API-key socket does not."""
import asyncio
import json
import types
from unittest.mock import AsyncMock, MagicMock

import pytest

import docker_monitor.monitor as monitor_module
from docker_monitor.monitor import DockerMonitor
from docker_monitor.stats_history import ContainerStatsHistoryBuffer, StatsHistoryBuffer
from models.docker_models import Container, DockerHost
from websocket.connection import ApiKeyPrincipal, ConnectionManager, UserPrincipal

HOST_ID = "7be442c9-24bc-4047-b33a-41bbf51ea2f9"
CONTAINER_ID = "67c5d2141338"
CONTAINER_KEY = f"{HOST_ID}:{CONTAINER_ID}"
POLLING_INTERVAL = 2
IDLE_INTERVAL = 10


class StopLoop(Exception):
    pass


def _key(*topics):
    return ApiKeyPrincipal(api_key_id=1, group_id=1, created_by_user_id=1, client_ip="10.0.0.5",
                           expires_at=None, topics=set(topics))


@pytest.fixture
def monitor(monkeypatch):
    monkeypatch.setattr(monitor_module, "get_stats_client", lambda: types.SimpleNamespace(connect_event_stream=AsyncMock()))
    mon = DockerMonitor.__new__(DockerMonitor)
    mon.hosts = {HOST_ID: DockerHost(id=HOST_ID, name="local", url="unix:///var/run/docker.sock", status="online")}
    mon.settings = types.SimpleNamespace(polling_interval=POLLING_INTERVAL, stats_persistence_enabled=False)
    mon.stats_manager = MagicMock(sync_container_streams=AsyncMock(), streaming_containers=set())
    mon.stats_manager.should_broadcast_host_metrics.return_value = True
    mon.stats_history = StatsHistoryBuffer()
    mon.container_stats_history = ContainerStatsHistoryBuffer()
    mon.manager = ConnectionManager()
    mon._last_containers = []
    mon._last_net_stats = {}
    mon._state_lock = asyncio.Lock()
    mon._container_states = {}
    mon._container_state_timestamps = {}
    mon._container_state_sources = {}
    mon._reconcile_stats_service = AsyncMock()
    mon._reconcile_auto_restarts = AsyncMock()
    mon.get_containers = AsyncMock(return_value=[Container(
        id=CONTAINER_ID, short_id=CONTAINER_ID, name="web", image="nginx:latest", state="running", status="running",
        host_id=HOST_ID, host_name="local", created="2026-12-20T00:00:00Z",
    )])
    return mon


async def _run_one_pass(monitor, monkeypatch, *principals, capabilities=frozenset({"containers.view"})):
    """Run one pass of the loop; returns each socket's received messages and the sleep that followed."""
    sockets = []
    for principal in principals:
        socket = AsyncMock()
        await monitor.manager.connect(socket, principal, set(capabilities), None)
        sockets.append(socket)
    slept = []

    async def stop_after_first_pass(seconds):
        slept.append(seconds)
        raise StopLoop

    monkeypatch.setattr(monitor_module.asyncio, "sleep", stop_after_first_pass)
    with pytest.raises(StopLoop):
        await monitor.monitor_containers()
    return [[call.args[0] for call in socket.send_text.await_args_list] for socket in sockets], slept[0]


async def test_browser_gets_streams_history_and_the_update(monitor, monkeypatch):
    (received,), slept = await _run_one_pass(monitor, monkeypatch, UserPrincipal(1))
    monitor.stats_manager.sync_container_streams.assert_awaited_once()
    assert len(received) == 1
    assert set(json.loads(received[0])["data"]["host_metrics"]) == {HOST_ID}
    assert monitor.container_stats_history.get_sparklines(CONTAINER_KEY)["cpu"] == [0]
    assert slept == POLLING_INTERVAL


async def test_unsubscribed_key_socket_leaves_the_loop_idle(monitor, monkeypatch):
    (received,), slept = await _run_one_pass(monitor, monkeypatch, _key())
    monitor.stats_manager.sync_container_streams.assert_not_awaited()
    assert received == []
    assert monitor.container_stats_history.get_sparklines(CONTAINER_KEY)["cpu"] == []
    assert slept == IDLE_INTERVAL


async def test_subscribed_key_socket_gets_updates_without_starting_streams(monitor, monkeypatch):
    (received,), slept = await _run_one_pass(monitor, monkeypatch, _key("containers"))
    monitor.stats_manager.sync_container_streams.assert_not_awaited()
    assert len(received) == 1
    assert slept == POLLING_INTERVAL


async def test_zeros_from_stopped_streams_stay_out_of_history_and_payload(monitor, monkeypatch):
    (received,), _ = await _run_one_pass(monitor, monkeypatch, _key("containers"))
    assert json.loads(received[0])["data"]["host_metrics"] == {}
    assert monitor.container_stats_history.get_sparklines(CONTAINER_KEY)["cpu"] == []
    assert monitor.stats_history.get_sparklines(HOST_ID)["cpu"] == []
    assert monitor._last_net_stats == {}


async def test_persistence_keeps_streams_and_stats_for_a_subscribed_key_socket(monitor, monkeypatch):
    monitor.settings.stats_persistence_enabled = True
    (received,), _ = await _run_one_pass(monitor, monkeypatch, _key("containers"))
    monitor.stats_manager.sync_container_streams.assert_awaited_once()
    assert set(json.loads(received[0])["data"]["host_metrics"]) == {HOST_ID}


async def test_subscribed_key_without_the_capability_leaves_the_loop_idle(monitor, monkeypatch):
    (received,), slept = await _run_one_pass(monitor, monkeypatch, _key("containers"), capabilities=())
    assert received == []
    assert slept == IDLE_INTERVAL


async def test_agent_host_metrics_do_not_depend_on_the_streams(monitor, monkeypatch):
    monitor.hosts[HOST_ID].connection_type = "agent"
    (received,), _ = await _run_one_pass(monitor, monkeypatch, _key("containers"))
    assert set(json.loads(received[0])["data"]["host_metrics"]) == {HOST_ID}
