"""
Unit tests for the details the event bus stores with each logged event.

The log's event_type is coarse: a start and a restart are both state_change with
new_state "running". details["event"] keeps the bus event type apart for API consumers.
"""

from unittest.mock import MagicMock

import pytest

from event_bus import Event, EventBus, EventType


def container_event(event_type, data=None):
    return Event(
        event_type=event_type,
        scope_type='container',
        scope_id='abc123def456',
        scope_name='web',
        host_id='host-1',
        host_name='docker1',
        data=data,
    )


async def logged_details(event):
    monitor = MagicMock()
    bus = EventBus(monitor)

    await bus._log_event_to_database(event)

    return monitor.event_logger.log_event.call_args.kwargs['details']


@pytest.mark.parametrize('event_type', [
    EventType.CONTAINER_STARTED,
    EventType.CONTAINER_RESTARTED,
])
async def test_start_and_restart_keep_their_own_event_type(event_type):
    event = container_event(event_type, {'old_state': 'exited', 'new_state': 'running'})

    assert await logged_details(event) == {'event': event_type.value}


async def test_died_container_keeps_its_exit_code():
    event = container_event(EventType.CONTAINER_DIED, {'exit_code': 137})

    assert await logged_details(event) == {'event': 'container_died', 'exit_code': 137}


async def test_clean_stop_keeps_exit_code_zero():
    event = container_event(EventType.CONTAINER_STOPPED, {'exit_code': 0})

    assert await logged_details(event) == {'event': 'container_stopped', 'exit_code': 0}


async def test_event_without_data_has_only_its_event_type():
    event = container_event(EventType.UPDATE_AVAILABLE)

    assert await logged_details(event) == {'event': 'update_available'}
