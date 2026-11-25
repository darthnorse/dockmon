"""Shared decision on whether DockMon may auto-restart a container right now.

Every auto-restart trigger (die event, polling safety net, backend and agent HTTP
health checks) asks here immediately before it dispatches. A blocked restart must
consume nothing (no attempt, no reservation), so the normal trigger restarts the
container once the block lifts.
"""

import logging
import re
from typing import Optional

from utils.container_id import normalize_container_id

logger = logging.getLogger(__name__)

_UPDATE_HELPER_NAME = re.compile(r"-dockmon-backup-|-dockmon-temp-\d+$")


def blackout_block_reason(monitor) -> Optional[str]:
    """Why auto-restart is paused for every container, or None.

    Fails closed: when the blackout state can't be read the restart is deferred,
    and every trigger re-evaluates later, so nothing is lost.
    """
    try:
        active, window_name = monitor.notification_service.blackout_manager.blackout_state()
    except Exception as e:
        logger.warning(f"Deferring auto-restart: blackout state unknown ({e})")
        return "blackout state unknown"
    if active:
        return f"blackout window '{window_name}'"
    return None


def container_block_reason(host_id: str, container_id: str, container_name: Optional[str]) -> Optional[str]:
    """Why auto-restart must not touch this container, ignoring blackouts, or None.

    Fails open on an update-lookup error, matching the die handler's long-standing
    behaviour: a broken lookup must not silently disable auto-restart everywhere.
    """
    if container_name and _UPDATE_HELPER_NAME.search(container_name):
        return "update helper container"
    # Local import: update_executor -> agent_executor -> agent -> websocket_handler -> this module.
    from updates.update_executor import get_update_executor
    try:
        executor = get_update_executor()
        if executor and executor.is_container_updating(
            host_id, normalize_container_id(container_id), container_name
        ):
            return "update in progress"
    except Exception as e:
        logger.warning(f"Could not check update status for {container_name or container_id}: {e}")
    return None


def auto_restart_block_reason(
    monitor, host_id: str, container_id: str, container_name: Optional[str]
) -> Optional[str]:
    """Why auto-restart must not run for this container right now, or None if it may."""
    return container_block_reason(host_id, container_id, container_name) or blackout_block_reason(monitor)
