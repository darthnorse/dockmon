"""The agent update endpoint refuses unless the published release is newer than the agent."""

from types import SimpleNamespace
from unittest.mock import AsyncMock, MagicMock

import pytest

import main as main_module
from agent import command_executor as command_executor_module
from database import Agent, DockerHostDB, GlobalSettings
from models.docker_models import DockerHost
from tests.integration.api.test_host_scope_filtering import (  # noqa: F401 - fixtures
    client,
    seeded_hosts,
    unrestricted_client,
)
from updates import dockmon_update_checker
from utils.version import agent_update_available

HOST_ID = "h1"
LATEST = "1.2.0"


@pytest.fixture
def agent_host(db_session, seeded_hosts, monkeypatch):
    monkeypatch.setitem(main_module.monitor.hosts, HOST_ID, DockerHost(
        id=HOST_ID, name="Agent Host", url="agent://", status="online", connection_type="agent"))
    db_session.add(DockerHostDB(id=HOST_ID, name="Agent Host", url="agent://", connection_type="agent"))
    settings = db_session.query(GlobalSettings).first()
    if settings is None:
        settings = GlobalSettings(id=1)
        db_session.add(settings)
    settings.latest_agent_version = LATEST
    db_session.commit()

    executor = MagicMock()
    executor.execute_command = AsyncMock(return_value=SimpleNamespace(status=SimpleNamespace(value="success"), error=None))
    monkeypatch.setattr(command_executor_module, "get_agent_command_executor", lambda: executor)
    checker = MagicMock()
    checker.fetch_agent_checksum = AsyncMock(return_value=None)
    monkeypatch.setattr(dockmon_update_checker, "get_dockmon_update_checker", lambda db: checker)

    def with_version(version):
        db_session.add(Agent(id="agent-1", host_id=HOST_ID, engine_id="engine-1", version=version,
                             proto_version="1", capabilities={}, status="online"))
        db_session.commit()
        return executor

    return with_version


@pytest.mark.integration
class TestAgentUpdateVersionGuard:
    @pytest.mark.parametrize("version", ["1.2.0", "1.2.1-rc.2", "1.3.0", "1.2.1-moby-dev", "dev"])
    def test_refuses_when_the_release_is_not_newer(self, unrestricted_client, agent_host, version):
        executor = agent_host(version)

        response = unrestricted_client.post(f"/api/hosts/{HOST_ID}/agent/update")

        assert response.status_code == 400
        executor.execute_command.assert_not_called()

    def test_updates_an_older_agent(self, unrestricted_client, agent_host):
        executor = agent_host("1.1.0")

        response = unrestricted_client.post(f"/api/hosts/{HOST_ID}/agent/update")

        assert response.status_code == 200
        assert response.json()["target_version"] == LATEST
        executor.execute_command.assert_called_once()


@pytest.mark.parametrize("latest, current, expected", [
    ("1.2.0", "1.1.0", True),
    ("1.2.1", "1.2.1-rc.2", True),
    ("1.2.0", "1.2.0", False),
    ("1.2.0", "1.2.1-rc.2", False),
    ("1.2.0", "dev", False),
    ("1.2.0", None, False),
    (None, "1.1.0", False),
])
def test_agent_update_available(latest, current, expected):
    assert agent_update_available(latest, current) is expected
