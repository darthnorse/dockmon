"""Kill and rename failures answer with a generic message, not the Docker error text."""

from types import SimpleNamespace
from unittest.mock import MagicMock

import pytest
from fastapi import HTTPException

from docker_monitor.operations import ContainerOperations

HOST_ID = "7be442c9-24bc-4047-b33a-41bbf51ea2f9"
SECRET = "dial unix /var/run/secret-path.sock: permission denied"


def operations():
    client = MagicMock()
    client.containers.get.return_value = SimpleNamespace(name="web")
    ops = ContainerOperations(
        hosts={HOST_ID: SimpleNamespace(name="docker-1")}, clients={HOST_ID: client},
        event_logger=MagicMock(), recent_user_actions={}, db=MagicMock(), monitor=MagicMock(),
    )
    ops.agent_manager = MagicMock(get_agent_for_host=MagicMock(return_value=None))
    return ops, client


@pytest.mark.asyncio
async def test_kill_failure_hides_the_docker_error(monkeypatch):
    ops, _ = operations()

    async def fail(*_):
        raise RuntimeError(SECRET)
    monkeypatch.setattr("utils.async_docker.async_container_kill", fail)

    with pytest.raises(HTTPException) as raised:
        await ops.kill_container(HOST_ID, "abc123abc123")

    assert (raised.value.status_code, raised.value.detail) == (500, "Failed to kill container")


@pytest.mark.asyncio
async def test_rename_failure_hides_the_docker_error(monkeypatch):
    ops, client = operations()
    container = MagicMock()
    container.name = "web"
    container.rename.side_effect = RuntimeError(SECRET)
    client.containers.get.return_value = container

    with pytest.raises(HTTPException) as raised:
        await ops.rename_container(HOST_ID, "abc123abc123", "web2")

    assert (raised.value.status_code, raised.value.detail) == (500, "Failed to rename container")

