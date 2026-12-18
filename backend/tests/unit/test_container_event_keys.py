"""Container action and auto-restart events must be stored under the composite key the Events tab queries."""

from unittest.mock import MagicMock

import pytest

from event_logger import EventLogger

HOST_ID = "7be442c9-24bc-4047-b33a-41bbf51ea2f9"
SHORT_ID = "67c5d2141338"
FULL_ID = SHORT_ID + "c397f4d9947f28cb513377db1fcc74633efd0d13793c45d4f2abcd"


@pytest.fixture
def logger_and_calls():
    el = EventLogger(db=MagicMock(), websocket_manager=None)
    el.log_event = MagicMock()
    return el, el.log_event


@pytest.mark.parametrize("container_id", [SHORT_ID, FULL_ID])
def test_container_action_uses_composite_key(logger_and_calls, container_id):
    el, log_event = logger_and_calls
    el.log_container_action(
        action="stop", container_name="web", container_id=container_id,
        host_name="local", host_id=HOST_ID, success=True,
    )
    assert log_event.call_args.kwargs["context"].container_id == f"{HOST_ID}:{SHORT_ID}"


@pytest.mark.parametrize("container_id", [SHORT_ID, FULL_ID])
def test_auto_restart_attempt_uses_composite_key(logger_and_calls, container_id):
    el, log_event = logger_and_calls
    el.log_auto_restart_attempt(
        container_name="web", container_id=container_id, host_name="local",
        host_id=HOST_ID, attempt=1, max_attempts=3, success=False, error_message="boom",
    )
    assert log_event.call_args.kwargs["context"].container_id == f"{HOST_ID}:{SHORT_ID}"


@pytest.mark.parametrize("container_id", ["abc123", "web"])
def test_short_prefix_or_name_does_not_fail_the_logged_action(logger_and_calls, container_id):
    el, log_event = logger_and_calls
    el.log_container_action(
        action="restart", container_name="web", container_id=container_id,
        host_name="local", host_id=HOST_ID, success=True,
    )
    assert log_event.call_args.kwargs["context"].container_id == f"{HOST_ID}:{container_id}"
