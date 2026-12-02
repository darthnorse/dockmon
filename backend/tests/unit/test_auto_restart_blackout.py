"""Container auto-restart (die event, polling safety net, restart task) honours the gate.

A blocked restart must consume nothing: no attempt charged, no reservation left
behind, so the polling safety net restarts the container once the block lifts.
"""

import asyncio
from types import SimpleNamespace
from unittest.mock import AsyncMock, MagicMock, patch

import pytest

from docker_monitor.monitor import DockerMonitor
from models.docker_models import Container
from utils.keys import make_composite_key

HOST = "7be442c9-24bc-4047-b33a-41bbf51ea2f9"
CID = "67c5d2141338"
KEY = make_composite_key(HOST, CID)


def make_container(name="plex", status="exited", short_id=CID):
    return Container(
        id=short_id, short_id=short_id, name=name, state=status, status=status,
        host_id=HOST, host_name="media", image="plex:latest", created="2026-11-24T00:00:00Z",
    )


def make_monitor(blackout=(False, None), auto_restart=True, containers=None):
    monitor = DockerMonitor.__new__(DockerMonitor)
    monitor.hosts = {}
    monitor.alert_evaluation_service = None
    monitor.restart_attempts = {}
    monitor.restarting_containers = {}
    monitor.auto_restart_status = {KEY: auto_restart}
    monitor._state_lock = asyncio.Lock()
    monitor.settings = SimpleNamespace(max_retries=3, retry_delay=0)
    monitor._last_containers = containers if containers is not None else [make_container()]
    monitor.event_logger = MagicMock()
    monitor.manager = SimpleNamespace(broadcast=AsyncMock())
    monitor.start_container = AsyncMock(return_value=True)
    monitor._get_auto_restart_status = lambda host_id, cid: monitor.auto_restart_status.get(
        make_composite_key(host_id, cid), False
    )
    blackout_manager = MagicMock()
    blackout_manager.blackout_state.return_value = blackout
    monitor.notification_service = SimpleNamespace(blackout_manager=blackout_manager)
    return monitor


def blackout_reads(monitor):
    return monitor.notification_service.blackout_manager.blackout_state.call_count


def die_event(name="plex"):
    return {"action": "die", "container_id": CID, "container_name": name, "host_id": HOST,
            "attributes": {"exitCode": "0"}, "timestamp": "2026-11-24T02:00:00Z"}


@pytest.fixture(autouse=True)
def no_update_executor():
    with patch("updates.update_executor.get_update_executor", return_value=None):
        yield


async def drain():
    for _ in range(5):
        await asyncio.sleep(0)


class TestDieEvent:
    @pytest.mark.asyncio
    async def test_a_die_during_a_blackout_starts_nothing_and_charges_nothing(self):
        monitor = make_monitor(blackout=(True, "Nightly backup"))

        await monitor._handle_docker_event(die_event())
        await drain()

        monitor.start_container.assert_not_awaited()
        assert monitor.restart_attempts.get(KEY, 0) == 0
        assert not monitor.restarting_containers.get(KEY)

    @pytest.mark.asyncio
    async def test_a_die_outside_a_blackout_restarts(self):
        monitor = make_monitor()

        await monitor._handle_docker_event(die_event())
        await drain()

        monitor.start_container.assert_awaited_once_with(HOST, CID)
        assert monitor.restart_attempts[KEY] == 0
        assert KEY not in monitor.restarting_containers
        assert blackout_reads(monitor) == 1

    @pytest.mark.asyncio
    async def test_a_container_without_auto_restart_costs_no_settings_read(self):
        monitor = make_monitor(blackout=(True, "Nightly"), auto_restart=False)

        await monitor._handle_docker_event(die_event())
        await drain()

        assert blackout_reads(monitor) == 0
        monitor.start_container.assert_not_awaited()

    @pytest.mark.asyncio
    async def test_an_updating_container_is_left_alone(self):
        executor = MagicMock()
        executor.is_container_updating.return_value = True
        monitor = make_monitor()
        with patch("updates.update_executor.get_update_executor", return_value=executor):
            await monitor._handle_docker_event(die_event())
            await drain()

        monitor.start_container.assert_not_awaited()


class TestRestartTask:
    @pytest.mark.asyncio
    async def test_a_queued_first_attempt_rechecks_before_dispatch(self):
        monitor = make_monitor(blackout=(True, "Nightly"))
        token = monitor.restarting_containers[KEY] = object()

        await monitor.auto_restart_container(make_container(), token)

        monitor.start_container.assert_not_awaited()
        assert monitor.restart_attempts.get(KEY, 0) == 0
        assert KEY not in monitor.restarting_containers

    @pytest.mark.asyncio
    async def test_a_blackout_opening_during_the_retry_sleep_stops_the_retry(self):
        monitor = make_monitor()
        monitor.restart_attempts[KEY] = 1
        token = monitor.restarting_containers[KEY] = object()

        async def window_opens(_seconds):
            monitor.notification_service.blackout_manager.blackout_state.return_value = (True, "Nightly")

        with patch("docker_monitor.monitor.asyncio.sleep", side_effect=window_opens):
            await monitor.auto_restart_container(make_container(), token)

        monitor.start_container.assert_not_awaited()
        assert monitor.restart_attempts[KEY] == 1
        assert KEY not in monitor.restarting_containers

    @pytest.mark.asyncio
    async def test_disabling_during_the_sleep_cancels_the_retry(self):
        monitor = make_monitor()
        monitor.restart_attempts[KEY] = 1
        token = monitor.restarting_containers[KEY] = object()

        async def disabled(_seconds):
            monitor.auto_restart_status[KEY] = False

        with patch("docker_monitor.monitor.asyncio.sleep", side_effect=disabled):
            await monitor.auto_restart_container(make_container(), token)

        monitor.start_container.assert_not_awaited()

    @pytest.mark.asyncio
    async def test_a_superseded_task_neither_dispatches_nor_clears_the_newer_reservation(self):
        monitor = make_monitor()
        monitor.restart_attempts[KEY] = 1
        old = monitor.restarting_containers[KEY] = object()
        newer = object()

        async def toggled_and_re_reserved(_seconds):
            monitor.restarting_containers[KEY] = newer

        with patch("docker_monitor.monitor.asyncio.sleep", side_effect=toggled_and_re_reserved):
            await monitor.auto_restart_container(make_container(), old)

        monitor.start_container.assert_not_awaited()
        assert monitor.restarting_containers[KEY] is newer

    @pytest.mark.asyncio
    async def test_stale_cleanup_during_the_sleep_is_not_undone(self):
        monitor = make_monitor()
        monitor.restart_attempts[KEY] = 1
        token = monitor.restarting_containers[KEY] = object()

        async def cleaned_up(_seconds):
            del monitor.restarting_containers[KEY]
            del monitor.restart_attempts[KEY]

        with patch("docker_monitor.monitor.asyncio.sleep", side_effect=cleaned_up):
            await monitor.auto_restart_container(make_container(), token)

        monitor.start_container.assert_not_awaited()
        assert KEY not in monitor.restarting_containers
        assert KEY not in monitor.restart_attempts

    @pytest.mark.asyncio
    async def test_a_failed_start_still_counts_the_attempt(self):
        monitor = make_monitor()
        monitor.start_container.side_effect = RuntimeError("engine down")
        token = monitor.restarting_containers[KEY] = object()

        await monitor.auto_restart_container(make_container(), token)

        assert monitor.restart_attempts[KEY] == 1
        assert KEY not in monitor.restarting_containers


class TestPollingSafetyNet:
    @pytest.mark.asyncio
    async def test_nothing_restarts_during_a_blackout_and_settings_are_read_once(self):
        other = make_container("sonarr", short_id="aaaaaaaaaaaa")
        monitor = make_monitor(blackout=(True, "Nightly"))
        monitor.auto_restart_status[make_composite_key(HOST, other.short_id)] = True

        await monitor._reconcile_auto_restarts([make_container(), other])
        await drain()

        monitor.start_container.assert_not_awaited()
        assert blackout_reads(monitor) == 1
        assert monitor.restarting_containers == {}

    @pytest.mark.asyncio
    async def test_the_first_poll_after_the_window_restarts_it(self):
        monitor = make_monitor(blackout=(True, "Nightly"))
        await monitor._reconcile_auto_restarts([make_container()])
        await drain()

        monitor.notification_service.blackout_manager.blackout_state.return_value = (False, None)
        await monitor._reconcile_auto_restarts([make_container()])
        await drain()

        monitor.start_container.assert_awaited_once_with(HOST, CID)
        assert monitor.restart_attempts[KEY] == 0

    @pytest.mark.asyncio
    async def test_no_exited_auto_restart_containers_costs_no_settings_read(self):
        monitor = make_monitor()
        await monitor._reconcile_auto_restarts([make_container(status="running")])
        assert blackout_reads(monitor) == 0

    @pytest.mark.asyncio
    async def test_a_container_out_of_retries_costs_no_settings_read(self):
        monitor = make_monitor(blackout=(True, "Nightly"))
        monitor.restart_attempts[KEY] = monitor.settings.max_retries
        await monitor._reconcile_auto_restarts([make_container()])
        assert blackout_reads(monitor) == 0

    @pytest.mark.asyncio
    @pytest.mark.parametrize("name", ["plex-dockmon-temp-1794266276", "plex-dockmon-backup-20261124"])
    async def test_update_helper_containers_are_skipped(self, name):
        monitor = make_monitor()
        await monitor._reconcile_auto_restarts([make_container(name)])
        await drain()
        monitor.start_container.assert_not_awaited()

    @pytest.mark.asyncio
    async def test_an_updating_container_is_skipped(self):
        executor = MagicMock()
        executor.is_container_updating.return_value = True
        monitor = make_monitor()
        with patch("updates.update_executor.get_update_executor", return_value=executor):
            await monitor._reconcile_auto_restarts([make_container()])
            await drain()

        monitor.start_container.assert_not_awaited()
        assert monitor.restarting_containers == {}
