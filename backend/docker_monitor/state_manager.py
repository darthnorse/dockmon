"""
State Management Module for DockMon
Handles container state, auto-restart configuration, and tags
"""

import logging
from typing import Dict

import docker
from docker import DockerClient
from fastapi import HTTPException

from database import DatabaseManager
from utils.keys import make_composite_key
from utils.async_docker import async_docker_call
from utils.cache import CACHE_REGISTRY
from models.docker_models import DockerHost, derive_container_tags
from models.settings_models import GlobalSettings

logger = logging.getLogger(__name__)


class StateManager:
    """Manages container state, auto-restart, and tags"""

    def __init__(self, db: DatabaseManager, hosts: Dict[str, DockerHost], clients: Dict[str, DockerClient], settings: GlobalSettings):
        self.db = db
        self.hosts = hosts
        self.clients = clients
        self.settings = settings

        # In-memory state tracking
        # Note: These get replaced with shared references from DockerMonitor
        self.auto_restart_status: Dict[str, bool] = {}
        self.restart_attempts: Dict[str, int] = {}
        self.restarting_containers: Dict[str, object] = {}

    def get_auto_restart_status(self, host_id: str, container_id: str) -> bool:
        """
        Get auto-restart status for a container.

        Args:
            host_id: Docker host ID
            container_id: Container ID

        Returns:
            True if auto-restart is enabled, False otherwise
        """
        container_key = make_composite_key(host_id, container_id)

        # Check in-memory cache first
        if container_key in self.auto_restart_status:
            return self.auto_restart_status[container_key]

        # Check database for explicit configuration
        config = self.db.get_auto_restart_config(host_id, container_id)
        if config:
            self.auto_restart_status[container_key] = config.enabled
            return config.enabled

        # No explicit configuration - use global default setting
        self.auto_restart_status[container_key] = self.settings.default_auto_restart
        return self.settings.default_auto_restart

    def toggle_auto_restart(self, host_id: str, container_id: str, container_name: str, enabled: bool) -> None:
        """
        Toggle auto-restart for a container.

        Args:
            host_id: Docker host ID
            container_id: Container ID
            container_name: Container name
            enabled: True to enable auto-restart, False to disable
        """
        # Get host name for logging
        host = self.hosts.get(host_id)
        host_name = host.name if host else 'Unknown Host'

        # Use host_id:container_id as key to prevent collisions between hosts
        container_key = make_composite_key(host_id, container_id)
        self.auto_restart_status[container_key] = enabled
        if not enabled:
            self.restart_attempts[container_key] = 0
            self.restarting_containers.pop(container_key, None)

        # Save to database
        self.db.set_auto_restart(host_id, container_id, container_name, enabled)
        logger.info(f"Auto-restart {'enabled' if enabled else 'disabled'} for container '{container_name}' on host '{host_name}'")

        if 'discover_containers_for_host' in CACHE_REGISTRY:
            CACHE_REGISTRY['discover_containers_for_host'].invalidate()

    def set_container_desired_state(self, host_id: str, container_id: str, container_name: str, desired_state: str, web_ui_url: str = None) -> None:
        """
        Set desired state for a container.

        Args:
            host_id: Docker host ID
            container_id: Container ID
            container_name: Container name
            desired_state: Desired state ('running' or 'stopped')
            web_ui_url: Optional URL to container's web interface
        """
        # Get host name for logging
        host = self.hosts.get(host_id)
        host_name = host.name if host else 'Unknown Host'

        # Save to database
        self.db.set_desired_state(host_id, container_id, container_name, desired_state, web_ui_url)
        logger.info(f"Desired state set to '{desired_state}' for container '{container_name}' on host '{host_name}'")

        # Invalidate discovery cache so the UI reflects the change without
        # waiting for the 5s TTL (parity with update_container_tags).
        if 'discover_containers_for_host' in CACHE_REGISTRY:
            CACHE_REGISTRY['discover_containers_for_host'].invalidate()

    async def update_container_tags(
        self,
        host_id: str,
        container_id: str,
        container_name: str,
        tags_to_add: list[str] = None,
        tags_to_remove: list[str] = None,
        ordered_tags: list[str] = None,
        container_labels: dict = None
    ) -> dict:
        """
        Update container custom tags in database.

        Supports two modes:
        1. Delta mode: tags_to_add/tags_to_remove (backwards compatible)
        2. Ordered mode: ordered_tags (for reordering, v2.1.8-hotfix.1+)

        Args:
            host_id: Docker host ID
            container_id: Container ID
            container_name: Container name
            tags_to_add: List of tags to add (delta mode)
            tags_to_remove: List of tags to remove (delta mode)
            ordered_tags: Complete ordered list of tags (ordered mode)
            container_labels: Container labels (optional, required for agent hosts)

        Returns:
            dict with success status and updated tags list
        """
        # Check if this is an agent host (has host entry but no Docker client)
        is_agent_host = host_id in self.hosts and host_id not in self.clients

        if not is_agent_host and host_id not in self.clients:
            raise HTTPException(status_code=404, detail="Host not found")

        try:
            if is_agent_host:
                # Agent host: use labels passed from caller (from get_containers())
                labels = container_labels if container_labels else {}
            else:
                # Docker SDK host: verify container exists and get labels
                client = self.clients[host_id]
                container = await async_docker_call(client.containers.get, container_id)
                labels = container.labels if container.labels else {}

            # Update custom tags in database (supports both modes)
            container_key = make_composite_key(host_id, container_id)
            custom_tags = self.db.update_subject_tags(
                'container',
                container_key,
                tags_to_add=tags_to_add,
                tags_to_remove=tags_to_remove,
                ordered_tags=ordered_tags,
                host_id_at_attach=host_id,
                container_name_at_attach=container_name
            )

            # Get all tags (compose, swarm, custom)
            derived_tags = derive_container_tags(labels)

            # Combine derived tags with custom tags (remove duplicates)
            all_tags_set = set(derived_tags + custom_tags)
            all_tags = sorted(list(all_tags_set))

            # Log operation
            if ordered_tags is not None:
                logger.info(f"Updated tags for container {container_name} on host {host_id}: ordered={ordered_tags}")
            else:
                logger.info(f"Updated tags for container {container_name} on host {host_id}: +{tags_to_add}, -{tags_to_remove}")

            # Invalidate container discovery cache so next request gets fresh tags
            if 'discover_containers_for_host' in CACHE_REGISTRY:
                CACHE_REGISTRY['discover_containers_for_host'].invalidate()

            return {
                "success": True,
                "tags": all_tags,
                "custom_tags": custom_tags
            }

        except docker.errors.NotFound:
            raise HTTPException(status_code=404, detail="Container not found")
        except Exception as e:
            logger.error(f"Failed to update tags for container {container_id}: {str(e)}")
            raise HTTPException(status_code=500, detail="Failed to update container tags")
