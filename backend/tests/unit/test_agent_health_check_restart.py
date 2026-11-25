"""Agent-reported health results restart through the shared health-check restart policy.

Regression: the agent path imported a class that doesn't exist, so it never
restarted anything, and it only ever tried on the transition to unhealthy.
"""

import asyncio
from contextlib import contextmanager
from types import SimpleNamespace
from unittest.mock import AsyncMock, MagicMock, patch

import pytest

from agent.websocket_handler import AgentWebSocketHandler

HOST = "7be442c9-24bc-4047-b33a-41bbf51ea2f9"
CID = "67c5d2141338"
KEY = f"{HOST}:{CID}"


def make_row(**overrides):
    row = SimpleNamespace(
        enabled=True, check_from="agent", auto_restart_on_failure=True,
        max_restart_attempts=3, restart_retry_delay_seconds=120, container_name="plex",
        current_status="healthy", consecutive_failures=0, consecutive_successes=0,
        failure_threshold=1, success_threshold=1, last_checked_at=None, last_response_time_ms=None,
        last_success_at=None, last_failure_at=None, last_error_message=None,
    )
    for name, value in overrides.items():
        setattr(row, name, value)
    return row


def make_handler(row):
    handler = AgentWebSocketHandler.__new__(AgentWebSocketHandler)
    handler.agent_id = "agent-1"
    handler.host_id = HOST
    handler._restart_tasks = set()
    session = MagicMock()
    session.query.return_value.filter.return_value.first.return_value = row

    @contextmanager
    def get_session():
        yield session

    handler.db_manager = SimpleNamespace(get_session=get_session)
    checker = MagicMock()
    checker.trigger_auto_restart = AsyncMock()
    handler.monitor = SimpleNamespace(http_health_checker=checker)
    return handler


def result(healthy):
    return {"container_id": CID, "healthy": healthy, "status_code": 200 if healthy else 0,
            "response_time_ms": 5, "error_message": None if healthy else "connection refused"}


async def deliver(handler, healthy):
    await handler.handle_agent_message(
        {"type": "event", "command": "health_check_result", "payload": result(healthy)}
    )
    await asyncio.sleep(0)


def restart_calls(handler):
    return handler.monitor.http_health_checker.trigger_auto_restart.await_args_list


@pytest.mark.asyncio
async def test_turning_unhealthy_schedules_a_restart_with_the_rows_policy():
    handler = make_handler(make_row())

    await deliver(handler, healthy=False)

    (call,) = restart_calls(handler)
    host_id, key, event_data = call.args
    assert (host_id, key) == (HOST, KEY)
    assert event_data == {
        "auto_restart_on_failure": True, "max_restart_attempts": 3,
        "restart_retry_delay_seconds": 120, "container_name": "plex",
    }


@pytest.mark.asyncio
async def test_each_later_failing_result_retries_the_restart():
    row = make_row()
    handler = make_handler(row)

    await deliver(handler, healthy=False)
    await deliver(handler, healthy=False)

    assert len(restart_calls(handler)) == 2


@pytest.mark.asyncio
async def test_the_restart_runs_outside_the_receive_loop():
    handler = make_handler(make_row())
    pending = asyncio.Event()

    async def restart_waiting_for_its_response(*_args):
        await pending.wait()

    handler.monitor.http_health_checker.trigger_auto_restart.side_effect = restart_waiting_for_its_response
    executor = MagicMock()
    with patch("agent.websocket_handler.get_agent_command_executor", return_value=executor):
        await asyncio.wait_for(deliver(handler, healthy=False), timeout=1)
        await handler.handle_agent_message({"type": "response", "correlation_id": "c1", "payload": {}})

    executor.handle_agent_response.assert_called_once()
    assert len(handler._restart_tasks) == 1
    pending.set()
    await asyncio.sleep(0)
    await asyncio.sleep(0)
    assert handler._restart_tasks == set()


@pytest.mark.asyncio
async def test_recovery_resets_the_episode():
    row = make_row(current_status="unhealthy")
    handler = make_handler(row)

    await deliver(handler, healthy=True)

    handler.monitor.http_health_checker.reset_episode_attempts.assert_called_once_with(KEY)
    assert restart_calls(handler) == []


@pytest.mark.asyncio
async def test_auto_restart_turned_off_is_passed_through():
    handler = make_handler(make_row(auto_restart_on_failure=False))

    await deliver(handler, healthy=False)

    (call,) = restart_calls(handler)
    assert call.args[2]["auto_restart_on_failure"] is False


@pytest.mark.asyncio
@pytest.mark.parametrize("overrides", [{"enabled": False}, {"check_from": "backend"}])
async def test_a_late_result_for_a_disabled_or_moved_check_is_ignored(overrides):
    row = make_row(**overrides)
    handler = make_handler(row)

    await deliver(handler, healthy=False)

    assert restart_calls(handler) == []
    assert row.consecutive_failures == 0
    assert row.current_status == "healthy"
