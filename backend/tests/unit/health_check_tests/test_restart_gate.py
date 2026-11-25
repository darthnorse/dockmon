"""HTTP health-check auto-restart honours blackout windows and updates, and consumes nothing when blocked."""

import asyncio
from types import SimpleNamespace
from unittest.mock import AsyncMock, MagicMock, patch

import pytest

from health_check.http_checker import HttpHealthChecker

HOST = "7be442c9-24bc-4047-b33a-41bbf51ea2f9"
CID = "67c5d2141338"
KEY = f"{HOST}:{CID}"


def make_checker(blackout=(False, None)):
    monitor = MagicMock()
    monitor.restart_container = AsyncMock(return_value=True)
    monitor.notification_service.blackout_manager.blackout_state.return_value = blackout
    monitor.get_last_containers.return_value = [SimpleNamespace(host_id=HOST, short_id=CID, name="plex")]
    return HttpHealthChecker(monitor, MagicMock())


def event_data(**overrides):
    data = {
        "auto_restart_on_failure": True,
        "max_restart_attempts": 3,
        "restart_retry_delay_seconds": 120,
        "container_name": "plex",
    }
    data.update(overrides)
    return data


def blackout_reads(checker):
    return checker.monitor.notification_service.blackout_manager.blackout_state.call_count


@pytest.fixture(autouse=True)
def no_update_executor():
    with patch("updates.update_executor.get_update_executor", return_value=None):
        yield


@pytest.mark.asyncio
async def test_a_blackout_blocks_without_consuming_the_budget():
    checker = make_checker(blackout=(True, "Nightly"))

    await checker.trigger_auto_restart(HOST, KEY, event_data())

    checker.monitor.restart_container.assert_not_awaited()
    assert checker.restart_episode_attempts.get(KEY, 0) == 0
    assert checker.restart_history.get(KEY, []) == []
    assert KEY not in checker.last_restart_time


@pytest.mark.asyncio
async def test_the_next_cycle_after_the_window_restarts_as_attempt_one():
    checker = make_checker(blackout=(True, "Nightly"))
    await checker.trigger_auto_restart(HOST, KEY, event_data())

    checker.monitor.notification_service.blackout_manager.blackout_state.return_value = (False, None)
    await checker.trigger_auto_restart(HOST, KEY, event_data())

    checker.monitor.restart_container.assert_awaited_once_with(HOST, CID)
    assert checker.restart_episode_attempts[KEY] == 1


@pytest.mark.asyncio
async def test_an_updating_container_is_left_alone():
    checker = make_checker()
    executor = MagicMock()
    executor.is_container_updating.return_value = True
    with patch("updates.update_executor.get_update_executor", return_value=executor):
        await checker.trigger_auto_restart(HOST, KEY, event_data())

    checker.monitor.restart_container.assert_not_awaited()
    executor.is_container_updating.assert_called_once_with(HOST, CID, "plex")


@pytest.mark.asyncio
async def test_the_name_falls_back_to_the_container_cache():
    checker = make_checker()
    executor = MagicMock()
    executor.is_container_updating.return_value = False
    with patch("updates.update_executor.get_update_executor", return_value=executor):
        await checker.trigger_auto_restart(HOST, KEY, event_data(container_name=None))

    executor.is_container_updating.assert_called_once_with(HOST, CID, "plex")


@pytest.mark.asyncio
async def test_auto_restart_off_means_no_restart():
    checker = make_checker()
    await checker.trigger_auto_restart(HOST, KEY, event_data(auto_restart_on_failure=False))
    checker.monitor.restart_container.assert_not_awaited()


@pytest.mark.asyncio
async def test_a_result_already_ruled_out_by_cooldown_reads_no_settings():
    checker = make_checker()
    await checker.trigger_auto_restart(HOST, KEY, event_data())
    reads_after_first = blackout_reads(checker)

    await checker.trigger_auto_restart(HOST, KEY, event_data())

    assert checker.monitor.restart_container.await_count == 1
    assert blackout_reads(checker) == reads_after_first


@pytest.mark.asyncio
async def test_a_restart_still_in_flight_is_not_started_again():
    checker = make_checker()
    release = asyncio.Event()

    async def slow_restart(*_args):
        await release.wait()
        return True

    checker.monitor.restart_container.side_effect = slow_restart
    data = event_data(restart_retry_delay_seconds=0)
    first = asyncio.create_task(checker.trigger_auto_restart(HOST, KEY, data))
    await asyncio.sleep(0)
    await checker.trigger_auto_restart(HOST, KEY, data)
    release.set()
    await first

    assert checker.monitor.restart_container.await_count == 1
    assert KEY not in checker._restart_in_flight


@pytest.mark.asyncio
async def test_forgetting_a_check_resets_its_budget():
    checker = make_checker()
    await checker.trigger_auto_restart(HOST, KEY, event_data(max_restart_attempts=1))

    checker.forget_restart_state(KEY)

    assert KEY not in checker.restart_history
    assert KEY not in checker.restart_episode_attempts
    assert KEY not in checker.last_restart_time
    await checker.trigger_auto_restart(HOST, KEY, event_data(max_restart_attempts=1))
    assert checker.monitor.restart_container.await_count == 2


@pytest.mark.asyncio
async def test_forgetting_a_check_mid_restart_keeps_the_in_flight_guard():
    checker = make_checker()
    release = asyncio.Event()

    async def slow_restart(*_args):
        await release.wait()
        return True

    checker.monitor.restart_container.side_effect = slow_restart
    first = asyncio.create_task(checker.trigger_auto_restart(HOST, KEY, event_data()))
    await asyncio.sleep(0)

    checker.forget_restart_state(KEY)
    await checker.trigger_auto_restart(HOST, KEY, event_data())
    release.set()
    await first

    assert checker.monitor.restart_container.await_count == 1
    assert KEY not in checker._restart_in_flight
