"""Auto-restart pauses for blackout windows and in-progress updates."""

from types import SimpleNamespace
from unittest.mock import MagicMock, patch

import pytest

from blackout_manager import BlackoutManager
from docker_monitor.auto_restart_gate import (
    auto_restart_block_reason,
    blackout_block_reason,
    container_block_reason,
)

HOST = "7be442c9-24bc-4047-b33a-41bbf51ea2f9"
SHORT_ID = "67c5d2141338"
FULL_ID = SHORT_ID + "46c397f4d9947f28cb513377db1fcc74633efd0d13793c45d4f2"


def monitor_with_blackout(state=(False, None), error=None):
    manager = MagicMock()
    if error:
        manager.blackout_state.side_effect = error
    else:
        manager.blackout_state.return_value = state
    return SimpleNamespace(notification_service=SimpleNamespace(blackout_manager=manager))


def patch_executor(executor):
    return patch("updates.update_executor.get_update_executor", return_value=executor)


class TestBlackout:
    def test_an_active_window_blocks_with_its_name(self):
        assert blackout_block_reason(monitor_with_blackout((True, "Nightly backup"))) == (
            "blackout window 'Nightly backup'"
        )

    def test_no_active_window_allows(self):
        assert blackout_block_reason(monitor_with_blackout()) is None

    def test_an_unreadable_blackout_state_blocks(self):
        reason = blackout_block_reason(monitor_with_blackout(error=RuntimeError("database is locked")))
        assert reason == "blackout state unknown"


class TestBlackoutManagerReadFailure:
    def test_blackout_state_raises_but_the_alert_lookup_still_swallows(self):
        db = MagicMock()
        db.get_settings.side_effect = RuntimeError("database is locked")
        manager = BlackoutManager(db)

        with pytest.raises(RuntimeError):
            manager.blackout_state()
        assert manager.is_in_blackout_window() == (False, None)


class TestContainer:
    @pytest.mark.parametrize("name", ["plex-dockmon-temp-1794266276", "plex-dockmon-backup-20261124"])
    def test_update_helper_containers_are_blocked(self, name):
        with patch_executor(None):
            assert container_block_reason(HOST, SHORT_ID, name) == "update helper container"

    def test_a_name_that_only_mentions_temp_is_not_a_helper(self):
        with patch_executor(None):
            assert container_block_reason(HOST, SHORT_ID, "dockmon-temp-notes") is None

    def test_an_updating_container_is_blocked(self):
        executor = MagicMock()
        executor.is_container_updating.return_value = True
        with patch_executor(executor):
            assert container_block_reason(HOST, SHORT_ID, "plex") == "update in progress"
        executor.is_container_updating.assert_called_once_with(HOST, SHORT_ID, "plex")

    def test_a_full_id_is_normalized_before_the_update_lookup(self):
        executor = MagicMock()
        executor.is_container_updating.return_value = False
        with patch_executor(executor):
            assert container_block_reason(HOST, FULL_ID, "plex") is None
        executor.is_container_updating.assert_called_once_with(HOST, SHORT_ID, "plex")

    def test_an_uninitialized_executor_means_not_updating(self):
        with patch_executor(None):
            assert container_block_reason(HOST, SHORT_ID, "plex") is None

    def test_a_failing_update_lookup_allows_and_warns(self, caplog):
        executor = MagicMock()
        executor.is_container_updating.side_effect = RuntimeError("boom")
        with patch_executor(executor):
            assert container_block_reason(HOST, SHORT_ID, "plex") is None
        assert "Could not check update status" in caplog.text


class TestCombined:
    def test_container_reason_wins_without_reading_blackout(self):
        monitor = monitor_with_blackout((True, "Nightly"))
        executor = MagicMock()
        executor.is_container_updating.return_value = True
        with patch_executor(executor):
            assert auto_restart_block_reason(monitor, HOST, SHORT_ID, "plex") == "update in progress"
        monitor.notification_service.blackout_manager.blackout_state.assert_not_called()

    def test_blackout_applies_when_the_container_is_otherwise_eligible(self):
        with patch_executor(None):
            reason = auto_restart_block_reason(monitor_with_blackout((True, "Nightly")), HOST, SHORT_ID, "plex")
        assert reason == "blackout window 'Nightly'"

    def test_nothing_blocks(self):
        with patch_executor(None):
            assert auto_restart_block_reason(monitor_with_blackout(), HOST, SHORT_ID, "plex") is None
