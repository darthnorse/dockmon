"""
WebSocket Connection Management for DockMon
Handles WebSocket connections and message broadcasting
"""

import asyncio
import json
import logging
from dataclasses import dataclass, field
from datetime import datetime
from typing import Optional, Union

from fastapi import WebSocket

from auth.api_key_auth import (
    Capabilities,
    check_ip_allowed,
    get_capabilities_for_group,
    get_capabilities_for_user,
    get_visible_host_ids_for_groups,
    get_visible_host_ids_for_user,
    host_is_visible,
)
from utils.response_filtering import DROP, PRUNE, WS_HOST_VISIBILITY, filter_ws_container_message, filter_ws_host_visibility


logger = logging.getLogger(__name__)

# Maps every emitted WS message type to the capability it requires (None = no
# capability). Kept in lockstep with WS_HOST_VISIBILITY and the emitter inventory
# by tests/unit/websocket/test_ws_host_visibility.py. Note: initial_state is sent
# directly in main.py with its own per-field capability filtering.
MESSAGE_CAPABILITY_MAP: dict[str, Optional[str]] = {
    "containers_update": "containers.view",
    "container_recreated": "containers.view",
    "container_update_progress": "containers.view",
    "container_update_layer_progress": "containers.view",
    "container_update_warning": "containers.view",
    "container_update_complete": "containers.view",
    "container_stats": "containers.view",
    "auto_restart_success": "containers.view",
    "auto_restart_failed": "containers.view",
    "batch_job_update": "batch.view",
    "batch_item_update": "batch.view",
    "host_added": "hosts.view",
    "host_removed": "hosts.view",
    "host_migrated": "hosts.view",
    "host_status_changed": "hosts.view",
    "migration_choice_needed": "hosts.view",
    "new_event": "events.view",
    "agent_update_progress": "containers.view",
    "blackout_status_changed": None,
    "deployment_created": "stacks.view",
    "deployment_progress": "stacks.view",
    "deployment_completed": "stacks.view",
    "deployment_failed": "stacks.view",
    "deployment_rolled_back": "stacks.view",
    "deployment_service_progress": "stacks.view",
    "deployment_layer_progress": "stacks.view",
}

# API-key sockets get a small, stable set of message types; the rest is internal to the UI.
API_KEY_DEFAULT_TYPES = frozenset({
    "new_event", "host_status_changed", "container_recreated", "host_added", "host_removed",
})
# Heavier message types an API-key socket must ask for with {"type": "subscribe", "topics": [...]}
API_KEY_TOPICS: dict[str, frozenset] = {
    "containers": frozenset({"containers_update"}),
}

_warned_unmapped_types: set[str] = set()


def _warn_unmapped(msg_type: str) -> None:
    if msg_type not in _warned_unmapped_types:
        _warned_unmapped_types.add(msg_type)
        logger.warning(f"WS message type '{msg_type}' has no host-visibility rule; dropped for scoped connections")


@dataclass(frozen=True)
class UserPrincipal:
    """A browser session: permissions are the union of the user's groups."""
    user_id: int
    counts_as_viewer = True

    def capabilities(self) -> set:
        return set(get_capabilities_for_user(self.user_id))

    def visible_hosts(self) -> Optional[set]:
        return get_visible_host_ids_for_user(self.user_id)

    def receives(self, msg_type: str) -> bool:
        return True


@dataclass(frozen=True)
class ApiKeyPrincipal:
    """An integration connected with an API key: permissions come from the key's group."""
    api_key_id: int
    group_id: int
    created_by_user_id: Optional[int]
    client_ip: str
    expires_at: Optional[datetime]
    topics: set = field(default_factory=set, compare=False)
    # An always-connected integration must not keep the live stats streams running
    counts_as_viewer = False

    def capabilities(self) -> set:
        return set(get_capabilities_for_group(self.group_id))

    def visible_hosts(self) -> Optional[set]:
        return get_visible_host_ids_for_groups([self.group_id])

    def receives(self, msg_type: str) -> bool:
        if msg_type in API_KEY_DEFAULT_TYPES:
            return True
        return any(msg_type in API_KEY_TOPICS[topic] for topic in self.topics)


Principal = Union[UserPrincipal, ApiKeyPrincipal]


class DateTimeEncoder(json.JSONEncoder):
    """Custom JSON encoder for datetime objects"""
    def default(self, obj):
        if isinstance(obj, datetime):
            return obj.isoformat() + 'Z'
        return super().default(obj)


class ConnectionManager:
    """Manages WebSocket connections with thread-safe operations.

    Every connection has one principal (a session user or an API key) that
    its capabilities, host scope and message selection are derived from.
    """

    def __init__(self):
        self.active_connections: list[WebSocket] = []
        self._connection_principals: dict[WebSocket, Principal] = {}
        self._connection_capabilities: dict[WebSocket, set] = {}
        # None = unrestricted; a set = only these host ids (fail-closed per message type)
        self._connection_visible_hosts: dict[WebSocket, Optional[set]] = {}
        # Interactive shells are not broadcast targets, but a user delete or a scope
        # change must still be able to close them: (user_id, host_id) per socket
        self._shell_sockets: dict[WebSocket, tuple[int, str]] = {}
        # Bumped on every refresh so a connection resolving its visible set
        # concurrently with a scope change can detect the lost update.
        self._visibility_generation = 0
        self._lock = asyncio.Lock()
        self.realtime = None  # Set by monitor after initialization

    @property
    def visibility_generation(self) -> int:
        return self._visibility_generation

    async def connect(self, websocket: WebSocket, principal: Principal, capabilities: set,
                      visible_host_ids: Optional[set]):
        """Accept the connection and register its principal with the capabilities and
        host scope resolved for it (visible_host_ids None = unrestricted)."""
        await websocket.accept()
        async with self._lock:
            self.active_connections.append(websocket)
            self._connection_principals[websocket] = principal
            self._connection_capabilities[websocket] = capabilities
            self._connection_visible_hosts[websocket] = visible_host_ids
        logger.debug(f"New WebSocket connection. Total connections: {len(self.active_connections)}")

    async def disconnect(self, websocket: WebSocket):
        async with self._lock:
            self._forget(websocket)
        logger.debug(f"WebSocket disconnected. Total connections: {len(self.active_connections)}")

    def _forget(self, websocket: WebSocket) -> None:
        """Drop every record of a connection; the caller holds the lock."""
        if websocket in self.active_connections:
            self.active_connections.remove(websocket)
        self._connection_principals.pop(websocket, None)
        self._connection_capabilities.pop(websocket, None)
        self._connection_visible_hosts.pop(websocket, None)

    def get_principal(self, websocket: WebSocket) -> Optional[Principal]:
        return self._connection_principals.get(websocket)

    def get_capabilities(self, websocket: WebSocket) -> set:
        """Current capability set of a connection; unknown sockets have none."""
        return self._connection_capabilities.get(websocket, set())

    def get_visible_hosts(self, websocket: WebSocket) -> Optional[set]:
        """Current host scope of a connection; None = unrestricted. A socket this
        manager does not know (already evicted) sees nothing, never everything."""
        return self._connection_visible_hosts.get(websocket, set())

    async def set_visible_hosts(self, websocket: WebSocket, visible_host_ids: Optional[set]) -> None:
        async with self._lock:
            if websocket in self._connection_capabilities:
                self._connection_visible_hosts[websocket] = visible_host_ids

    def has_receiver(self, msg_type: str) -> bool:
        """Whether any connection takes this message type (API-key sockets opt in to some)."""
        return any(principal.receives(msg_type) for principal in self._connection_principals.values())

    def viewer_count(self) -> int:
        """Connections that keep the live stats streams running (browser sessions)."""
        return sum(1 for principal in self._connection_principals.values() if principal.counts_as_viewer)

    async def set_topics(self, websocket: WebSocket, topics: set) -> None:
        """Replace the optional topics of an API-key connection; topics must be known."""
        async with self._lock:
            principal = self._connection_principals.get(websocket)
            if isinstance(principal, ApiKeyPrincipal):
                principal.topics.clear()
                principal.topics.update(topics)

    async def broadcast(self, message: dict, filter_containers: bool = False):
        """Send message to all connected clients.

        Args:
            message: Message to broadcast
            filter_containers: If True, filter container env vars based on user capabilities
        """
        msg_type = message.get("type")
        required_cap = MESSAGE_CAPABILITY_MAP.get(msg_type)

        # Get snapshot of connections with lock
        async with self._lock:
            connections = self.active_connections.copy()
            principals_snapshot = dict(self._connection_principals)
            caps_snapshot = dict(self._connection_capabilities)
            visible_snapshot = dict(self._connection_visible_hosts)

        # Send messages without lock (IO can block)
        dead_connections = []
        for connection in connections:
            principal = principals_snapshot.get(connection)
            if principal is None or not principal.receives(msg_type):
                continue
            conn_caps = caps_snapshot.get(connection, set())
            if required_cap is not None and required_cap not in conn_caps:
                continue

            try:
                outgoing = self._scope_message(message, msg_type, visible_snapshot.get(connection))
                if outgoing is None:
                    continue
                if filter_containers and msg_type == "containers_update":
                    can_view_env = Capabilities.CONTAINERS_VIEW_ENV in conn_caps
                    outgoing = filter_ws_container_message(outgoing, can_view_env)
                payload = json.dumps(outgoing, cls=DateTimeEncoder)
            except Exception:
                # Withhold this message from this connection; only a failed send marks it dead
                logger.exception(f"Failed to prepare WS message '{msg_type}' for a connection; skipped")
                continue
            try:
                await connection.send_text(payload)
            except Exception as e:
                logger.error(f"Error sending message: {e}")
                dead_connections.append(connection)

        # Clean up dead connections with lock
        if dead_connections:
            async with self._lock:
                for conn in dead_connections:
                    self._forget(conn)

    @staticmethod
    def _scope_message(message: dict, msg_type: str, visible: Optional[set]) -> Optional[dict]:
        """Apply the connection's host scope; None = drop. Unrestricted connections
        get the message back untouched. Pruning runs before the env filter so the
        env filter's deep copy only covers the visible subset."""
        if visible is None:
            return message
        rule = WS_HOST_VISIBILITY.get(msg_type)
        if rule is None:
            _warn_unmapped(msg_type)
            return None
        if rule is PRUNE:
            return filter_ws_host_visibility(message, visible)
        hosts = rule(message)
        if hosts is DROP or not hosts <= visible:
            return None
        return message

    async def refresh_capabilities_for_user(self, user_id: int):
        """Re-fetch cached capabilities for all connections belonging to a user."""
        target = UserPrincipal(user_id)
        caps = target.capabilities()
        async with self._lock:
            self._visibility_generation += 1
            for ws, principal in self._connection_principals.items():
                if principal == target:
                    self._connection_capabilities[ws] = caps
        await self._close_shells_without_capability({user_id: caps})

    async def refresh_all_capabilities(self):
        """Re-fetch cached capabilities for every connection, users and API keys."""
        # Snapshot principals under lock, fetch capabilities outside to minimize critical section
        async with self._lock:
            ws_principals = list(self._connection_principals.items())

        per_principal = {principal: principal.capabilities() for principal in {p for _, p in ws_principals}}

        async with self._lock:
            self._visibility_generation += 1
            for ws, principal in ws_principals:
                if ws in self._connection_capabilities:
                    self._connection_capabilities[ws] = per_principal[principal]
            shell_users = {uid for uid, _ in self._shell_sockets.values()}
        await self._close_shells_without_capability({uid: set(get_capabilities_for_user(uid)) for uid in shell_users})

    async def refresh_connection(self, websocket: WebSocket) -> None:
        """Re-resolve one connection's capabilities and host scope from its principal."""
        principal = self.get_principal(websocket)
        if principal is None:
            return
        caps = principal.capabilities()
        visible = principal.visible_hosts()
        async with self._lock:
            if websocket in self._connection_capabilities:
                self._connection_capabilities[websocket] = caps
                self._connection_visible_hosts[websocket] = visible
        if self.realtime is not None:
            await self.realtime.revoke_hidden_subscriptions(websocket, visible)

    async def _close_shells_without_capability(self, caps_by_user: dict[int, set]) -> None:
        """An open shell is root-equivalent on its container; losing containers.shell ends it."""
        async with self._lock:
            revoked = [ws for ws, (uid, _) in self._shell_sockets.items()
                       if uid in caps_by_user and Capabilities.CONTAINERS_SHELL not in caps_by_user[uid]]
        for ws in revoked:
            await self._close(ws, 4403, "Shell access revoked")
            await self.unregister_shell(ws)

    async def register_shell(self, websocket: WebSocket, user_id: int, host_id: str):
        async with self._lock:
            self._shell_sockets[websocket] = (user_id, host_id)

    async def unregister_shell(self, websocket: WebSocket):
        async with self._lock:
            self._shell_sockets.pop(websocket, None)

    async def _close(self, websocket: WebSocket, code: int, reason: str):
        try:
            await websocket.close(code=code, reason=reason)
        except Exception as e:
            logger.debug(f"Closing socket ({reason}): {e}")

    async def _close_connections(self, matches, code: int, reason: str) -> None:
        """Close and forget every connection whose principal matches."""
        async with self._lock:
            self._visibility_generation += 1
            sockets = [ws for ws, principal in self._connection_principals.items() if matches(principal)]
        for ws in sockets:
            await self._close(ws, code, reason)
            await self.disconnect(ws)

    async def disconnect_user(self, user_id: int):
        """Close every connection of a deleted account: its sessions, its shells, and
        the sockets of the API keys it created (those keys are revoked with it)."""
        def belongs_to_user(principal: Principal) -> bool:
            if isinstance(principal, ApiKeyPrincipal):
                return principal.created_by_user_id == user_id
            return principal.user_id == user_id

        await self._close_connections(belongs_to_user, 4401, "User account deleted")
        async with self._lock:
            shells = [ws for ws, (uid, _) in self._shell_sockets.items() if uid == user_id]
        for ws in shells:
            await self._close(ws, 4401, "User account deleted")
            await self.unregister_shell(ws)

    async def disconnect_api_key(self, api_key_id: int, reason: str = "API key revoked"):
        """Close every connection that authenticated with this API key."""
        def uses_key(principal: Principal) -> bool:
            return isinstance(principal, ApiKeyPrincipal) and principal.api_key_id == api_key_id

        await self._close_connections(uses_key, 4401, reason)

    async def recheck_api_key_ips(self, api_key_id: int, allowed_ips: Optional[str]):
        """Close this key's connections whose client IP the new allowed_ips no longer admits."""
        if allowed_ips is None:
            return

        def ip_no_longer_allowed(principal: Principal) -> bool:
            if not isinstance(principal, ApiKeyPrincipal) or principal.api_key_id != api_key_id:
                return False
            return not check_ip_allowed(principal.client_ip, allowed_ips)

        await self._close_connections(ip_no_longer_allowed, 4403, "IP address no longer allowed")

    async def refresh_visible_hosts_for_user(self, user_id: int):
        """Recompute the host scope of every connection belonging to a user and
        revoke stats subscriptions that fell outside it."""
        target = UserPrincipal(user_id)
        await self._refresh_visible_hosts(lambda principal: principal == target)

    async def refresh_all_visible_hosts(self):
        """Recompute every connection's host scope (scope, membership or host-tag change)."""
        await self._refresh_visible_hosts(lambda principal: True)

    async def _refresh_visible_hosts(self, applies_to) -> None:
        async with self._lock:
            self._visibility_generation += 1
            ws_principals = [(ws, p) for ws, p in self._connection_principals.items() if applies_to(p)]
            shells = [(ws, UserPrincipal(uid), host_id) for ws, (uid, host_id) in self._shell_sockets.items()
                      if applies_to(UserPrincipal(uid))]

        per_principal: dict[Principal, Optional[set]] = {}
        for principal in {p for _, p in ws_principals} | {p for _, p, _ in shells}:
            per_principal[principal] = principal.visible_hosts()

        async with self._lock:
            refreshed = [(ws, per_principal[p]) for ws, p in ws_principals if ws in self._connection_capabilities]
            for ws, visible in refreshed:
                self._connection_visible_hosts[ws] = visible

        if self.realtime is not None:
            for ws, visible in refreshed:
                await self.realtime.revoke_hidden_subscriptions(ws, visible)

        for ws, principal, host_id in shells:
            if not host_is_visible(host_id, per_principal[principal]):
                await self._close(ws, 4404, "Not found")
                await self.unregister_shell(ws)
