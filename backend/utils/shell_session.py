import asyncio
import logging

from utils.async_docker import async_docker_call

logger = logging.getLogger(__name__)

HANGUP_TIMEOUT_SECONDS = 5

# Docker never ends a TTY exec when its attach closes, so a session's processes are hung up
# from a second exec, found by the marker their environment inherited. The scan retries
# because the daemon answers the attach before it spawns the shell.
HANGUP_SCRIPT = (
    "found=; i=0; while [ $i -lt 25 ]; do for p in /proc/[0-9]*; do tr '\\0' '\\n' < \"$p/environ\" 2>/dev/null"
    " | grep -qxF \"DOCKMON_SHELL_SESSION=$DOCKMON_KILL_SESSION\" && kill -HUP \"${p#/proc/}\" 2>/dev/null && found=1; done;"
    " [ -n \"$found\" ] && break; i=$((i+1)); sleep 0.2; done; true"
)


def shell_environment(session_id: str) -> dict:
    return {"TERM": "xterm-256color", "DOCKMON_SHELL_SESSION": session_id}


async def hang_up_shell(client, container_id: str, session_id: str) -> None:
    """Best effort: a stopped container or an image without tr/grep leaves nothing to do."""
    async def run():
        exec_instance = await async_docker_call(
            client.api.exec_create, container_id,
            cmd=["/bin/sh", "-c", HANGUP_SCRIPT], environment={"DOCKMON_KILL_SESSION": session_id},
        )
        await async_docker_call(client.api.exec_start, exec_instance["Id"], detach=True)

    try:
        await asyncio.wait_for(run(), HANGUP_TIMEOUT_SECONDS)
    except Exception as e:
        logger.debug(f"Failed to hang up shell session {session_id[:8]} processes: {e}")
