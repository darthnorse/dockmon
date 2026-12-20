"""
Update Checker Service

Background task that periodically checks all containers for available updates.
Runs daily by default, configurable via global settings.
"""

import asyncio
import json
import logging
import os
import re
from dataclasses import dataclass, field
from datetime import datetime, timedelta, timezone
from typing import Any, List, Dict, Optional, Tuple

from docker.errors import NotFound
from sqlalchemy.exc import IntegrityError
from database import Agent, DatabaseManager, ContainerUpdate, GlobalSettings, RegistryCredential, UpdatePolicy

# Image cache TTL configuration (in seconds)
# Can be overridden via environment variables
CACHE_TTL_LATEST = int(os.getenv('DOCKMON_CACHE_TTL_LATEST', 30 * 60))  # 30 minutes
CACHE_TTL_PINNED = int(os.getenv('DOCKMON_CACHE_TTL_PINNED', 24 * 3600))  # 24 hours
CACHE_TTL_FLOATING = int(os.getenv('DOCKMON_CACHE_TTL_FLOATING', 6 * 3600))  # 6 hours
CACHE_TTL_DEFAULT = int(os.getenv('DOCKMON_CACHE_TTL_DEFAULT', 6 * 3600))  # 6 hours
CACHE_TTL_DIGEST = int(os.getenv('DOCKMON_CACHE_TTL_DIGEST', 30 * 24 * 3600))  # 30 days: a digest never changes
# A deleted digest stays deleted, but manifest GETs count against Docker Hub's pull limit
CACHE_TTL_MISSING_DIGEST = 6 * 3600
from updates.registry_adapter import OCI_VERSION_KEY, get_registry_adapter, TransientRegistryError
from updates.changelog_resolver import resolve_changelog_url
from alerts.engine import resolve_update_available_alerts
from event_bus import Event, EventType, get_event_bus
from updates.types import MANIFEST_LIST_TYPES, match_platform_manifest
from utils.keys import make_composite_key
from utils.encryption import decrypt_password
from utils.container_id import normalize_container_id
from utils.image_ref import extract_image_repository, has_tag, image_platform, is_registry_host, sha256_digest_or_none, without_tag
from utils.async_docker import async_docker_call

logger = logging.getLogger(__name__)


@dataclass(frozen=True)
class RunningImage:
    """What a container is really running. Only image_id survives the image record being deleted."""
    image_id: Optional[str]
    repo_digests: List[str] = field(default_factory=list)
    labels: Dict[str, str] = field(default_factory=dict)
    platform: Optional[str] = None
    created: Optional[str] = None


# Container fields excluded from the API and live broadcast that the checker still reads.
CHECKER_ONLY_FIELDS = ("image_id", "image_platform", "image_created")


def _build_time(value: Any) -> Optional[datetime]:
    """An image's build time, or None when missing or a reproducible-build placeholder."""
    if not isinstance(value, str):
        return None
    try:
        built = datetime.fromisoformat(value)
    except ValueError:
        return None
    if built.year < 2000:
        return None
    return built if built.tzinfo else built.replace(tzinfo=timezone.utc)


def _version_parts(ref: Optional[str]) -> Optional[Tuple[int, ...]]:
    """The version numbers a tag or image reference spells out (one to three), or None."""
    if not ref:
        return None
    if has_tag(ref):
        ref = ref.rsplit(":", 1)[1]
    elif "/" in ref:
        return None
    match = re.match(r"v?(\d+)(?:\.(\d+))?(?:\.(\d+))?", ref)
    if not match:
        return None
    return tuple(int(part) for part in match.groups() if part is not None)


def _read_running_image(client, container_id: str) -> RunningImage:
    dc = client.containers.get(container_id)
    image_id = dc.attrs.get("Image")
    image_id = image_id if isinstance(image_id, str) and image_id else None
    try:
        attrs = dc.image.attrs
    except NotFound:
        return RunningImage(image_id=image_id)
    repo_digests = attrs.get("RepoDigests")
    labels = (attrs.get("Config") or {}).get("Labels")
    return RunningImage(
        image_id=image_id,
        repo_digests=repo_digests if isinstance(repo_digests, list) else [],
        labels=labels if isinstance(labels, dict) else {},
        platform=image_platform(attrs),
        created=attrs.get("Created"),
    )


def _resolve_cleared_update_alerts(session, composite_key: str) -> None:
    resolve_update_available_alerts(session, composite_key, "No update available", require_auto_resolve=True)


def _parse_verified_image(raw) -> Optional[Dict[str, str]]:
    if not isinstance(raw, str):
        return None
    try:
        parsed = json.loads(raw)
    except ValueError:
        return None
    if not isinstance(parsed, dict):
        return None
    if not all(isinstance(parsed.get(key), str) for key in ("image_id", "platform", "ref")):
        return None
    return parsed


# Marker for "no resolvable digest + no local RepoDigests": most likely built locally.
# (Registries 401/403 on missing images, so a private image needing auth looks the same.)
DEFAULT_PLATFORM = "linux/amd64"
LOCAL_IMAGE_STATUS = "local_image"
# An update found by the no-RepoDigests fallback with no proof the running image came from the
# registry (it may be a local build with a public name). Shown, but auto-update skips it.
UNVERIFIED_IMAGE_STATUS = "unverified_image"


class UpdateChecker:
    """
    Service that checks containers for available image updates.

    Workflow:
    1. Fetch all containers from all hosts
    2. For each container:
       - Get current image digest from Docker
       - Compute floating tag based on tracking mode
       - Resolve floating tag to latest digest
       - Compare digests to determine if update available
    3. Store results in container_updates table
    4. Create events for newly available updates
    """

    def __init__(self, db: DatabaseManager, monitor=None):
        self.db = db
        self.monitor = monitor
        self.registry = get_registry_adapter()

    def _get_registry_credentials(self, image_name: str) -> Optional[Dict[str, str]]:
        """Get credentials for registry from image name (delegates to shared utility)."""
        from utils.registry_credentials import get_registry_credentials
        return get_registry_credentials(self.db, image_name)

    def _compute_cache_ttl_seconds(self, image_tag: str) -> int:
        """
        Compute cache TTL in seconds based on tag pattern.

        Issue #62: Different TTLs to balance freshness vs rate limits.

        TTLs can be configured via environment variables:
        - DOCKMON_CACHE_TTL_LATEST: For :latest tags (default: 1800s / 30min)
        - DOCKMON_CACHE_TTL_PINNED: For pinned versions like 1.25.3 (default: 86400s / 24h)
        - DOCKMON_CACHE_TTL_FLOATING: For floating tags like 1.25 (default: 21600s / 6h)
        - DOCKMON_CACHE_TTL_DEFAULT: For other tags (default: 21600s / 6h)

        Args:
            image_tag: Full image reference (e.g., "nginx:1.25.3", "ghcr.io/org/app:latest")

        Returns:
            TTL in seconds
        """
        # Check for :latest tag
        if ':latest' in image_tag:
            return CACHE_TTL_LATEST

        # Extract just the tag portion
        tag = image_tag.split(':')[-1] if ':' in image_tag else 'latest'

        # Pinned version (1.25.3, v2.0.1, 1.2.3.4)
        if re.match(r'^v?\d+\.\d+\.\d+', tag):
            return CACHE_TTL_PINNED

        # Floating minor/major (1.25, 1, v2)
        if re.match(r'^v?\d+(\.\d+)?$', tag):
            return CACHE_TTL_FLOATING

        # Default (alpine, stable, bullseye, etc.)
        return CACHE_TTL_DEFAULT

    async def check_all_containers(self, host_ids: Optional[set] = None) -> Dict[str, int]:
        """
        Check all containers for updates.

        Args:
            host_ids: Restrict the check to these hosts (None = every host)

        Returns:
            Dict with keys: total, checked, updates_found, errors
        """
        logger.info("Starting update check for all containers")

        stats = {
            "total": 0,
            "checked": 0,
            "updates_found": 0,
            "errors": 0,
        }

        # Get global settings
        with self.db.get_session() as session:
            settings = session.query(GlobalSettings).first()
            skip_compose = settings.skip_compose_containers if settings else True

        # Get all containers
        containers = await self._get_all_containers()
        if host_ids is not None:
            containers = [c for c in containers if c.get("host_id") in host_ids]
        stats["total"] = len(containers)

        logger.info(f"Found {len(containers)} containers to check")

        # Load ignore patterns once before the loop
        ignore_patterns = self._get_ignore_patterns()

        # Check each container
        for container in containers:
            try:
                # Skip compose containers if configured
                if skip_compose and self._is_compose_container(container):
                    logger.debug(f"Skipping compose container: {container['name']}")
                    continue

                # Skip containers matching ignore patterns (Issue #85)
                if self._matches_ignore_pattern(container, ignore_patterns):
                    logger.debug(f"Skipping ignored container: {container['name']}")
                    continue

                # Check for update
                update_info = await self._check_container_update(container)

                # Likely-local image (no resolvable digest): persist the marker so
                # the badge shows after the nightly sweep AND any stale pending-update
                # state is cleared (prevents a phantom update / erroneous auto-update).
                if update_info and update_info.get("status") == LOCAL_IMAGE_STATUS:
                    logger.debug(f"Marking locally-built container (no resolvable registry digest): {container['name']}")
                    self._store_local_image_info(container)
                    stats["checked"] += 1
                    continue

                if update_info:
                    # Capture old digest BEFORE updating database
                    previous_digest = self._get_previous_digest(container)

                    # Store in database
                    self._store_update_info(container, update_info)
                    stats["checked"] += 1

                    if update_info["update_available"]:
                        stats["updates_found"] += 1
                        logger.info(f"Update available for {container['name']}: {update_info['current_digest'][:12]} → {update_info['latest_digest'][:12]}")

                        # Create event for new update (pass previous_digest for proper comparison)
                        await self._create_update_event(container, update_info, previous_digest)

            except Exception as e:
                logger.error(f"Error checking container {container.get('name', 'unknown')}: {e}")
                stats["errors"] += 1

        logger.info(f"Update check complete: {stats}")
        return stats

    async def check_single_container(self, host_id: str, container_id: str, bypass_cache: bool = False) -> Optional[Dict]:
        """
        Check a single container for updates (manual trigger).

        Args:
            host_id: Host UUID
            container_id: Container short ID (12 chars)
            bypass_cache: If True, skip cache lookup and query registry directly.
                         Default True for manual checks (Issue #101).

        Returns:
            Dict with update info or None if check failed
        """
        logger.info(f"Checking container {container_id} on host {host_id} (bypass_cache={bypass_cache})")

        # Get container info
        container = await self._get_container_async(host_id, container_id)
        if not container:
            logger.error(f"Container not found: {container_id} on {host_id}")
            return None

        # Check for update
        update_info = await self._check_container_update(container, bypass_cache=bypass_cache)

        # Likely-local image (no resolvable digest): persist a marker so the UI
        # reflects it after refresh, but no normal update record or event.
        if update_info and update_info.get("status") == LOCAL_IMAGE_STATUS:
            logger.info(f"No resolvable registry digest for {container['name']} (likely built locally)")
            self._store_local_image_info(container)
            return update_info

        if update_info:
            # Capture old digest BEFORE updating database
            previous_digest = self._get_previous_digest(container)

            # Store in database
            self._store_update_info(container, update_info)

            if update_info["update_available"]:
                logger.info(f"Update available for {container['name']}")
                # Create event (pass previous_digest for proper comparison)
                await self._create_update_event(container, update_info, previous_digest)
            else:
                logger.info(f"No update available for {container['name']}")

            return update_info

        return None

    async def _check_container_update(self, container: Dict, bypass_cache: bool = False) -> Optional[Dict]:
        """
        Check if update is available for a container.

        Args:
            container: Dict with keys: host_id, id, name, image, image_id, etc.
            bypass_cache: If True, skip cache lookup and query registry directly.
                         Use for manual single-container checks (Issue #101).

        Returns:
            Dict with update info or None if check failed
        """
        image = container.get("image")
        if not image:
            logger.warning(f"Container {container['name']} has no image info")
            return None

        # Get or create container_update record to get tracking mode
        # DEFENSIVE: Normalize container ID (agents may send 64-char IDs)
        container_id = normalize_container_id(container['id'])
        composite_key = make_composite_key(container['host_id'], container_id)
        tracking_mode = self._get_tracking_mode(composite_key)

        # Compute floating tag based on tracking mode
        floating_tag = self.registry.compute_floating_tag(image, tracking_mode)

        logger.info(f"[{container['name']}] Checking {image} with mode '{tracking_mode}' → tracking {floating_tag}")

        # Look up registry credentials for this image
        auth = self._get_registry_credentials(image)
        if auth:
            logger.debug(f"Using credentials for {container['name']}")

        running = await self._inspect_running_image(container)
        stored_evidence = self._get_verified_image(composite_key)
        # Without the image record the platform is unknown, which also rules out reporting stale: the
        # updater could not read the old image's defaults, and would pin its env and labels on the new container.
        platform_verified = bool(running and running.platform)
        if platform_verified:
            platform = running.platform
        elif running is None:
            platform = container.get("image_platform") or self._agent_platform(container.get("host_id"))
        else:
            platform = None
        platform_known = platform is not None
        platform = platform or DEFAULT_PLATFORM

        # Get current digest from Docker API (the actual digest the container is running)
        current_digest = await self._get_container_image_digest(container, running)
        current_digest_from_registry = False
        current_tag_image_ids = set()
        if not current_digest:
            # Fallback for digest-pinned images (Issue #143)
            # Images pulled by digest (e.g., image@sha256:...) don't have RepoDigests.
            # Query registry for the current image tag's digest instead.
            current_image = container.get("image")
            if current_image and '@' not in current_image:
                # Not a digest reference (image@sha256:...) - query registry
                # Images without explicit tag default to :latest
                logger.info(f"[{container['name']}] No local digest available, querying registry for {current_image}")
                try:
                    current_result = await self.registry.resolve_tag(current_image, platform=platform, auth=auth)
                    if current_result:
                        current_digest = current_result["digest"]
                        current_digest_from_registry = True
                        current_tag_image_ids = self._registry_image_ids(current_result["digest"], current_result.get("manifest") or {}, platform)
                        logger.info(f"[{container['name']}] Got current digest from registry: {current_digest[:16]}...")
                except TransientRegistryError:
                    # Retryable (timeout/429/5xx) - don't fall through to local classification
                    logger.warning(f"[{container['name']}] Transient registry failure - will retry next check")
                    return None
                except Exception as e:
                    logger.warning(f"[{container['name']}] Registry fallback failed: {e}")

        if not current_digest:
            # Unresolvable + no explicit registry host => most likely built locally.
            if self._looks_unresolvable_local(image):
                return self._local_image_marker(container, image)

            logger.warning(f"Could not get current digest for {container['name']}")
            return None

        # Get current version from local Docker image
        current_version = await self._get_container_image_version(container, running)

        # Build cache key for this image:tag:platform combination
        cache_key = f"{floating_tag}:{platform}"

        # Check database cache first (Issue #62: rate limit mitigation)
        # Skip cache if bypass_cache=True (Issue #101: manual checks should get fresh data)
        cached_result = None
        if not bypass_cache:
            try:
                cached_result = self.db.get_cached_image_digest(cache_key)
            except Exception as e:
                logger.warning(f"Failed to check image cache: {e}")
        else:
            logger.info(f"[{container['name']}] Bypassing cache (manual check)")

        if cached_result:
            # Cache hit - use cached data
            logger.info(f"[{container['name']}] Cache hit for {floating_tag}")
            latest_digest = cached_result["digest"]
            registry_url = cached_result["registry_url"]

            # Parse cached manifest for labels and platform digest fallback
            latest_manifest = {}
            latest_manifest_labels = {}
            if cached_result.get("manifest_json"):
                try:
                    parsed_manifest = json.loads(cached_result["manifest_json"])
                    latest_manifest_labels = self._manifest_labels(parsed_manifest)
                    latest_manifest = parsed_manifest
                except (ValueError, AttributeError):
                    pass
        else:
            # Cache miss - call registry
            try:
                latest_result = await self.registry.resolve_tag(floating_tag, platform=platform, auth=auth)
            except TransientRegistryError:
                # Retryable failure - do NOT mark local (would clobber a real pending update)
                logger.warning(f"[{container['name']}] Transient registry failure resolving {floating_tag} - will retry next check")
                return None
            if not latest_result:
                logger.warning(f"Could not resolve floating tag: {floating_tag}")
                # Same classification as the no-digest path.
                if self._looks_unresolvable_local(image):
                    return self._local_image_marker(container, image)
                return None

            latest_digest = latest_result["digest"]
            registry_url = latest_result["registry"]
            latest_manifest = latest_result.get("manifest", {})

            # Extract manifest labels
            latest_manifest_labels = self._manifest_labels(latest_manifest)

            # Store in cache for future lookups
            try:
                ttl_seconds = self._compute_cache_ttl_seconds(floating_tag)
                manifest_json = json.dumps(latest_manifest)
                self.db.cache_image_digest(
                    cache_key=cache_key,
                    digest=latest_digest,
                    manifest_json=manifest_json,
                    registry_url=registry_url,
                    ttl_seconds=ttl_seconds
                )
                logger.debug(f"Cached {floating_tag} with TTL {ttl_seconds}s")
            except Exception as e:
                logger.warning(f"Failed to cache image digest: {e}")

        # Compare digests - Issue #105: check if latest_digest is in ANY local RepoDigest
        # This handles the case where the same image ID has multiple manifest digests
        # (e.g., after registry re-signing or manifest list updates)
        platform_digest = self._extract_platform_digest(latest_manifest, platform)
        digest_is_local = self._has_digest(container, latest_digest) or bool(platform_digest and self._has_digest(container, platform_digest))
        if digest_is_local:
            # Handles the multi-digest case and the platform digest of a multi-platform image
            update_available = False
            logger.debug(f"[{container['name']}] Latest or platform digest found in local RepoDigests - no update needed")
        else:
            # Fall back to simple comparison (handles case where repo_digests not available)
            update_available = current_digest != latest_digest

        # A new index can differ only for other platforms (e.g. a late riscv64 build): then this
        # host's image is the same. The image store keeps only the index digest, so ask the registry.
        running_manifest = None
        running_manifest_fetched = False
        if update_available and platform_digest and platform_known:
            running_manifest = await self._running_image_manifest(image, current_digest, platform, auth)
            running_manifest_fetched = True
            if running_manifest and self._extract_platform_digest(running_manifest, platform) == platform_digest:
                update_available = False
                logger.info(f"[{container['name']}] {floating_tag} changed only for other platforms; the {platform} image is the same")

        verified_image = None
        stale = False
        if running and running.image_id and platform_verified:
            config_digest = self._config_digest(latest_manifest)
            evidence = {"image_id": running.image_id, "platform": platform, "ref": floating_tag}
            registry_digests = self._registry_image_ids(latest_digest, latest_manifest, platform)
            if running.image_id in registry_digests:
                update_available = False
            if digest_is_local or running.image_id in registry_digests:
                verified_image = json.dumps(evidence, sort_keys=True)
            elif current_digest_from_registry and config_digest and stored_evidence == evidence:
                # This ID matched this reference on an earlier check, so the registry has moved on. A
                # mismatch alone proves nothing: a local build would be replaced by auto-update.
                update_available = True
                stale = True
                current_digest = running.image_id
                logger.info(f"[{container['name']}] Running image {running.image_id[:16]}... no longer matches the registry")

        logger.info(f"[{container['name']}] Digest comparison: current={current_digest[:16]}... latest={latest_digest[:16]}... update_available={update_available}")

        # Resolve changelog URL (v2.0.1+)
        # Get existing record to check if re-resolution needed
        existing_record = None
        with self.db.get_session() as session:
            existing_record = session.query(ContainerUpdate).filter_by(
                container_id=composite_key
            ).first()

        # The OCI annotation describes the image itself; a label may be inherited from its base image
        annotated = latest_manifest.get("annotated_version")
        registry_version = self._manifest_version(latest_manifest)
        if not update_available and registry_version:
            current_version = registry_version
        elif annotated:
            # Compare like with like: the running image's own annotation, never a possibly inherited label.
            # A stale check knows only the image ID, which names no manifest in the registry.
            if stale:
                running_manifest = None
            elif not running_manifest_fetched:
                running_manifest = await self._running_image_manifest(image, current_digest, platform, auth)
            current_version = (running_manifest or {}).get("annotated_version")

        # Fall back to the image tag when no version was published
        latest_version = registry_version or self._extract_version_from_tag(floating_tag)
        if not current_version:
            current_version = self._extract_version_from_tag(image)

        if current_version or latest_version:
            logger.debug(f"Version info: current={current_version}, latest={latest_version}")

        if update_available:
            reason = self._downgrade_reason(
                current_version or image,
                latest_version or floating_tag,
                running.created if running else container.get("image_created"),
                (latest_manifest.get("config") or {}).get("created"),
            )
            if reason:
                update_available = False
                logger.info(f"[{container['name']}] Suppressing update: {floating_tag} {reason}")

        check_status = None
        if current_digest_from_registry and update_available and not stale:
            # A lost image record makes even a matching ID untrustworthy: the updater would pin the old env.
            if platform_verified:
                proof_id = running.image_id
            elif running is None:
                proof_id = container.get("image_id")
            else:
                proof_id = None
            if proof_id not in current_tag_image_ids:
                check_status = UNVERIFIED_IMAGE_STATUS
                logger.info(f"[{container['name']}] Update not applied automatically: can't confirm the running image came from the registry")

        # Check if user has manually set a changelog URL (v2.0.2+)
        # If manual, skip auto-detection to preserve user's choice
        if existing_record and existing_record.changelog_source == 'manual':
            changelog_url = existing_record.changelog_url
            changelog_source = 'manual'
            changelog_checked_at = existing_record.changelog_checked_at
        else:
            # Resolve changelog URL with 3-tier strategy
            changelog_url, changelog_source, changelog_checked_at = await resolve_changelog_url(
                image_name=floating_tag,
                manifest_labels=latest_manifest_labels,
                current_url=existing_record.changelog_url if existing_record else None,
                current_source=existing_record.changelog_source if existing_record else None,
                last_checked=existing_record.changelog_checked_at if existing_record else None
            )

        return {
            "current_image": image,
            "current_digest": current_digest,
            "latest_image": floating_tag,
            "latest_digest": latest_digest,
            "update_available": update_available,
            "registry_url": registry_url,
            "platform": platform,
            "floating_tag_mode": tracking_mode,
            "verified_image": verified_image,
            "check_status": check_status,
            "current_version": current_version,
            "latest_version": latest_version,
            "changelog_url": changelog_url,
            "changelog_source": changelog_source,
            "changelog_checked_at": changelog_checked_at,
        }

    def _local_image_marker(self, container: Dict, image: str) -> Dict:
        """Marker for an unresolvable image treated as locally built (logged once)."""
        logger.info(f"[{container['name']}] No resolvable registry digest - treating as locally built (may instead be a private registry image)")
        return {"status": LOCAL_IMAGE_STATUS, "current_image": image}

    def _looks_unresolvable_local(self, image_ref: str) -> bool:
        """True when an unresolvable image is most likely a local build.

        No digest pin and no explicit registry host (ghcr.io/..., localhost/..., reg:5000/...)
        means a bare/compose-style name that, when the registry can't resolve it, is almost
        certainly built locally. Explicit-host or digest-pinned refs are treated as real
        registry images, so a resolution failure there stays a registry/auth error.
        """
        if not image_ref or "@" in image_ref:
            return False
        first_segment = image_ref.split("/", 1)[0]
        has_explicit_host = "/" in image_ref and is_registry_host(first_segment)
        return not has_explicit_host

    def _extract_digest_from_repo_digests(self, repo_digests: List[str]) -> Optional[str]:
        """Extract sha256 digest from RepoDigests list.

        Args:
            repo_digests: List like ["ghcr.io/org/app@sha256:abc123..."]

        Returns:
            Digest string like "sha256:abc123..." or None
        """
        for repo_digest in repo_digests:
            if "@sha256:" in repo_digest:
                return repo_digest.split("@", 1)[1]
        return None

    def _has_digest(self, container: Dict, digest: str) -> bool:
        """
        Check if container's image already has a specific digest in RepoDigests.

        Issue #105: Images can have multiple manifest digests pointing to the same
        image ID (e.g., after registry re-signing). This method checks if ANY of
        the local RepoDigests contains the specified digest.

        Args:
            container: Container dict with optional 'repo_digests' key
            digest: The digest to search for (e.g., "sha256:abc123...")

        Returns:
            True if digest is found in any RepoDigest entry, False otherwise
        """
        repo_digests = container.get("repo_digests")
        if not repo_digests or not isinstance(repo_digests, list):
            return False

        # Defensive: ensure digest is a valid string
        if not digest or not isinstance(digest, str):
            return False

        search_pattern = f"@{digest}"
        for repo_digest in repo_digests:
            # Defensive: skip non-string elements
            if isinstance(repo_digest, str) and search_pattern in repo_digest:
                return True

        return False

    def _extract_platform_digest(self, manifest: Dict, platform: str) -> Optional[str]:
        """
        Extract platform-specific manifest digest from a manifest list.

        For multi-platform images, the registry returns the manifest list (index)
        digest, but Docker may store the platform-specific manifest digest in
        RepoDigests instead. This extracts the platform digest directly from the
        manifest list body (no extra HTTP request needed).
        """
        if not manifest or manifest.get("mediaType", "") not in MANIFEST_LIST_TYPES:
            return None

        desc = match_platform_manifest(manifest, platform)
        return desc.get("digest") if desc else None

    @staticmethod
    def _config_digest(manifest: Dict) -> Optional[str]:
        return sha256_digest_or_none(manifest.get("config_digest"))

    def _registry_image_ids(self, index_digest: str, manifest: Dict, platform: str) -> set:
        """Every ID a pulled copy of this registry image can run under: index, platform manifest or config."""
        ids = {index_digest, self._extract_platform_digest(manifest, platform), self._config_digest(manifest)}
        ids.discard(None)
        return ids

    async def _running_image_manifest(self, image: str, image_digest: str, platform: str, auth) -> Optional[Dict]:
        """The running image's digest resolved in its repository; cached for long, as a digest never changes."""
        # Scoped to the repository: a mirror may still hold a digest another repository deleted,
        # and one registry must not answer for a digest pulled from another.
        cache_key = f"{without_tag(image)}@{image_digest}:{platform}"
        try:
            cached = self.db.get_cached_image_digest(cache_key)
        except Exception as e:
            logger.warning(f"Failed to check image cache: {e}")
            cached = None
        if cached:
            try:
                return json.loads(cached["manifest_json"])
            except (TypeError, ValueError):
                logger.warning(f"Ignoring an unreadable cache entry for {cache_key}")
        try:
            result = await self.registry.resolve_digest(image, image_digest, platform=platform, auth=auth)
        except TransientRegistryError:
            logger.warning(f"Transient registry failure resolving the running image {image_digest[:16]}...")
            return None
        manifest = result["manifest"] if result else None
        try:
            self.db.cache_image_digest(
                cache_key=cache_key,
                digest=image_digest,
                manifest_json=json.dumps(manifest),
                registry_url=result["registry"] if result else None,
                ttl_seconds=CACHE_TTL_DIGEST if result else CACHE_TTL_MISSING_DIGEST,
            )
        except Exception as e:
            logger.warning(f"Failed to cache image digest: {e}")
        return manifest

    @staticmethod
    def _manifest_version(manifest: Optional[Dict]) -> Optional[str]:
        """Version of a resolved manifest: its annotation, else its config label."""
        if not manifest:
            return None
        return manifest.get("annotated_version") or UpdateChecker._manifest_labels(manifest).get(OCI_VERSION_KEY)

    @staticmethod
    def _manifest_labels(manifest: Dict) -> Dict:
        return ((manifest.get("config") or {}).get("config") or {}).get("Labels") or {}

    def _extract_version_from_tag(self, image_ref: str) -> Optional[str]:
        """
        Extract version string from an image reference tag.

        Used as fallback when OCI version label is missing.
        Returns the version portion only (e.g., "nginx:1.25.3-alpine" -> "1.25.3").
        Returns None for non-version tags like "latest", "stable", "edge".
        """
        if not image_ref or ":" not in image_ref:
            return None
        tag = image_ref.rsplit(":", 1)[1]
        version_match = re.match(r"v?(\d+(?:\.\d+)+)", tag)
        return version_match.group(1) if version_match else None

    def _downgrade_reason(self, current_ref: str, latest_ref: str,
                          current_created: Any, latest_created: Any) -> Optional[str]:
        """Why the floating tag's image would be a downgrade, or None.

        A version read from a floating tag only names its series ("32.0" is the newest
        32.0.x), so two versions are compared only as far as both spell out, and the build
        dates decide within the series: some registries let a floating tag lag behind the
        release it names. Without both build dates the full version is compared, the guard
        that predates them.
        """
        current_built, latest_built = _build_time(current_created), _build_time(latest_created)
        dates_known = bool(current_built and latest_built)
        current_parts, latest_parts = _version_parts(current_ref), _version_parts(latest_ref)
        if current_parts and latest_parts:
            precision = min(len(current_parts), len(latest_parts)) if dates_known else 3
            current_ver = (current_parts + (0, 0))[:precision]
            latest_ver = (latest_parts + (0, 0))[:precision]
            if current_ver != latest_ver:
                if self._is_downgrade(current_ver, latest_ver):
                    return f"version {latest_ver} is older than current {current_ver}"
                return None
        if dates_known and latest_built < current_built:
            return f"was built {latest_created}, before the running image ({current_created})"
        return None

    def _is_downgrade(self, current_ver: Tuple[int, int, int], latest_ver: Tuple[int, int, int]) -> bool:
        """
        Check if the "latest" version would actually be a downgrade.

        Note: Returns True only if latest is STRICTLY older than current.
        Same version with different digest is allowed (could be security
        patches in base image or 3rd party library updates).

        Args:
            current_ver: Current version tuple (major, minor, patch)
            latest_ver: Latest version tuple (major, minor, patch)

        Returns:
            True if latest_ver < current_ver (would be downgrade)
        """
        return latest_ver < current_ver

    async def _inspect_running_image(self, container: Dict) -> Optional[RunningImage]:
        """Read what the container is running. None when there is no Docker client (agent hosts)."""
        try:
            client = self.monitor.clients.get(container.get("host_id")) if self.monitor else None
            if client:
                return await async_docker_call(_read_running_image, client, container["id"])
        except Exception as e:
            logger.warning(f"[{container.get('name', 'unknown')}] Error inspecting running image: {e}")
        return None

    def _agent_platform(self, host_id: Optional[str]) -> Optional[str]:
        """Fallback when the agent didn't report the image's platform: the agent's own architecture, if known."""
        with self.db.get_session() as session:
            agent = session.query(Agent).filter_by(host_id=host_id).first()
            arch = agent.agent_arch if agent else None
        return f"linux/{arch}" if arch else None

    def _get_verified_image(self, composite_key: str) -> Optional[Dict[str, str]]:
        with self.db.get_session() as session:
            record = session.query(ContainerUpdate).filter_by(container_id=composite_key).first()
            return _parse_verified_image(record.verified_image) if record else None

    async def _get_container_image_digest(self, container: Dict, running: Optional[RunningImage]) -> Optional[str]:
        """
        Get the actual image digest that the container is running.

        Priority order:
        1. Use stored repo_digests from container discovery (agent hosts, v2.2.0+)
        2. Query Docker API directly (legacy hosts with direct Docker access)

        Args:
            container: Container dict with host_id and id

        Returns:
            sha256 digest string or None if not available
        """
        container_name = container.get("name", "unknown")

        try:
            # PRIORITY 1: Check if we have repo_digests stored from agent discovery (v2.2.0+)
            # This is the only way to get digest info from agent-monitored hosts
            repo_digests = container.get("repo_digests")
            if repo_digests and isinstance(repo_digests, list) and len(repo_digests) > 0:
                digest = self._extract_digest_from_repo_digests(repo_digests)
                if digest:
                    logger.debug(f"[{container_name}] Got container image digest from stored data: {digest[:16]}...")
                    return digest

            # PRIORITY 2: Fall back to Docker API query for legacy hosts
            if not running:
                logger.debug(f"[{container_name}] No Docker access (likely agent host)")
                return None

            if running.repo_digests:
                # Store full list for _has_digest to use (Issue #105)
                # This enables multi-digest detection for local/mTLS hosts
                container["repo_digests"] = running.repo_digests
                digest = self._extract_digest_from_repo_digests(running.repo_digests)
                if digest:
                    logger.debug(f"[{container_name}] Got container image digest from Docker API: {digest[:16]}...")
                    return digest

            logger.warning(f"[{container_name}] No RepoDigests found (image may be built locally)")
            return None

        except Exception as e:
            logger.warning(f"[{container_name}] Error getting container image digest: {e}", exc_info=True)
            return None

    async def _get_container_image_version(self, container: Dict, running: Optional[RunningImage]) -> Optional[str]:
        """
        Get the OCI version label from the container or its local image.

        Checks container labels first (works for all hosts including agent-monitored),
        then falls back to Docker API image inspection.

        Returns:
            Version string from org.opencontainers.image.version label or None
        """
        # Container labels include inherited image labels (Config.Labels),
        # so the OCI version is available without Docker API access.
        container_labels = container.get("labels") or {}
        version = container_labels.get("org.opencontainers.image.version")
        if version:
            return version

        return running.labels.get("org.opencontainers.image.version") if running else None

    async def _get_all_containers(self) -> List[Dict]:
        """
        Get all containers from all hosts via monitor.

        Returns:
            List of container dicts with keys: host_id, id, name, image, etc.
        """
        if not self.monitor:
            logger.error("Monitor not set - cannot fetch containers")
            return []

        try:
            containers = await self.monitor.get_containers()
            return [self._checker_dict(c) for c in containers]
        except Exception as e:
            logger.error(f"Error fetching containers: {e}", exc_info=True)
            return []

    @staticmethod
    def _checker_dict(container) -> Dict:
        """dict() drops fields excluded from the API, which the checker still needs."""
        return {**container.dict(), **{name: getattr(container, name) for name in CHECKER_ONLY_FIELDS}}

    async def _get_container_async(self, host_id: str, container_id: str) -> Optional[Dict]:
        """
        Get a single container from monitor (async version).

        Args:
            host_id: Host UUID
            container_id: Container short ID (12 chars)

        Returns:
            Container dict or None if not found
        """
        if not self.monitor:
            logger.error("Monitor not set - cannot fetch container")
            return None

        try:
            # Get all containers and find the one we want
            containers = await self.monitor.get_containers()

            # Match by short_id or full id - check with truncation for robustness
            def matches(c):
                if c.host_id != host_id:
                    return False
                # Truncate both IDs to 12 chars for comparison (handles both 12-char and 64-char IDs)
                c_short = c.id[:12] if len(c.id) > 12 else c.id
                c_short_from_field = c.short_id[:12] if len(c.short_id) > 12 else c.short_id
                search_short = container_id[:12] if len(container_id) > 12 else container_id

                return c_short == search_short or c_short_from_field == search_short or c.id == container_id

            container = next((c for c in containers if matches(c)), None)
            return self._checker_dict(container) if container else None
        except Exception as e:
            logger.error(f"Error fetching container: {e}")
            return None

    def _get_tracking_mode(self, composite_key: str) -> str:
        """
        Get tracking mode for container from database.

        Args:
            composite_key: host_id:container_id

        Returns:
            Tracking mode (exact, patch, minor, latest) - defaults to 'exact'
        """
        with self.db.get_session() as session:
            record = session.query(ContainerUpdate).filter_by(
                container_id=composite_key
            ).first()

            if record:
                return record.floating_tag_mode
            else:
                # Default to exact tracking
                return "exact"

    def _get_previous_digest(self, container: Dict) -> Optional[str]:
        """
        Get the previously stored latest_digest before updating.

        Args:
            container: Container dict with host_id and id

        Returns:
            Previous latest_digest from database, or None if no record exists (first check)
        """
        container_id = normalize_container_id(container['id'])
        composite_key = make_composite_key(container['host_id'], container_id)
        with self.db.get_session() as session:
            record = session.query(ContainerUpdate).filter_by(
                container_id=composite_key
            ).first()
            return record.latest_digest if record else None

    def _store_update_info(self, container: Dict, update_info: Dict):
        """
        Store or update container update info in database.

        Args:
            container: Container dict
            update_info: Update info dict from _check_container_update
        """
        container_id = normalize_container_id(container['id'])
        composite_key = make_composite_key(container['host_id'], container_id)

        with self.db.get_session() as session:
            record = session.query(ContainerUpdate).filter_by(
                container_id=composite_key
            ).first()

            if record:
                # Update existing record
                record.current_image = update_info["current_image"]
                record.current_digest = update_info["current_digest"]
                record.latest_image = update_info["latest_image"]
                record.latest_digest = update_info["latest_digest"]
                record.update_available = update_info["update_available"]
                if update_info.get("verified_image"):
                    record.verified_image = update_info["verified_image"]
                record.check_status = update_info.get("check_status")
                record.registry_url = update_info["registry_url"]
                record.platform = update_info["platform"]
                record.last_checked_at = datetime.now(timezone.utc)
                record.updated_at = datetime.now(timezone.utc)
                record.current_version = update_info.get("current_version")
                record.latest_version = update_info.get("latest_version")
                record.changelog_url = update_info.get("changelog_url")
                record.changelog_source = update_info.get("changelog_source")
                record.changelog_checked_at = update_info.get("changelog_checked_at")
                # Update container_name if available (for reattachment)
                if container.get("name"):
                    record.container_name = container["name"]
            else:
                # Create new record
                record = ContainerUpdate(
                    container_id=composite_key,
                    host_id=container["host_id"],
                    container_name=container.get("name"),
                    current_image=update_info["current_image"],
                    current_digest=update_info["current_digest"],
                    latest_image=update_info["latest_image"],
                    latest_digest=update_info["latest_digest"],
                    update_available=update_info["update_available"],
                    verified_image=update_info.get("verified_image"),
                    check_status=update_info.get("check_status"),
                    floating_tag_mode=update_info["floating_tag_mode"],
                    registry_url=update_info["registry_url"],
                    platform=update_info["platform"],
                    last_checked_at=datetime.now(timezone.utc),
                    current_version=update_info.get("current_version"),
                    latest_version=update_info.get("latest_version"),
                    changelog_url=update_info.get("changelog_url"),
                    changelog_source=update_info.get("changelog_source"),
                    changelog_checked_at=update_info.get("changelog_checked_at"),
                )
                session.add(record)

            if not update_info["update_available"]:
                _resolve_cleared_update_alerts(session, composite_key)

            try:
                session.commit()
            except IntegrityError:
                # Race condition: Another check created the record between our query and insert
                # This is extremely rare (single-process async + SQLite locking), but handle it properly
                session.rollback()
                logger.debug(f"Concurrent insert detected for {composite_key}, updating with our data")

                # Re-query for the record that was created concurrently
                record = session.query(ContainerUpdate).filter_by(
                    container_id=composite_key
                ).first()

                if record:
                    # NOTE: Inline duplication of update logic (exception to DRY principle)
                    # Extracting to method adds unnecessary abstraction for extremely rare code path
                    record.current_image = update_info["current_image"]
                    record.current_digest = update_info["current_digest"]
                    record.latest_image = update_info["latest_image"]
                    record.latest_digest = update_info["latest_digest"]
                    record.update_available = update_info["update_available"]
                    if update_info.get("verified_image"):
                        record.verified_image = update_info["verified_image"]
                    record.check_status = update_info.get("check_status")
                    record.registry_url = update_info["registry_url"]
                    record.platform = update_info["platform"]
                    record.last_checked_at = datetime.now(timezone.utc)
                    record.updated_at = datetime.now(timezone.utc)
                    record.current_version = update_info.get("current_version")
                    record.latest_version = update_info.get("latest_version")
                    record.changelog_url = update_info.get("changelog_url")
                    record.changelog_source = update_info.get("changelog_source")
                    record.changelog_checked_at = update_info.get("changelog_checked_at")
                    # Update container_name if available (for reattachment)
                    if container.get("name"):
                        record.container_name = container["name"]
                    if not update_info["update_available"]:
                        _resolve_cleared_update_alerts(session, composite_key)
                    session.commit()
                else:
                    # Record vanished between operations - extremely unlikely
                    logger.warning(f"Record vanished during race condition handling for {composite_key}")
                    raise

    def _store_local_image_info(self, container: Dict):
        """Persist a lightweight 'built locally' marker (no registry digest).

        Stamps last_checked_at + check_status so the UI shows a stable
        "nothing to check" state after refresh. Preserves user settings on an
        existing row; uses a current_digest="" placeholder for new rows.
        """
        container_id = normalize_container_id(container['id'])
        composite_key = make_composite_key(container['host_id'], container_id)
        now = datetime.now(timezone.utc)

        def apply_marker(record):
            record.check_status = LOCAL_IMAGE_STATUS
            record.update_available = False
            # Drop stale registry data from any prior resolvable check so the row
            # carries no phantom update target alongside the local marker. current_digest
            # is cleared too, matching new local rows and the check-update API response.
            record.latest_image = None
            record.latest_digest = None
            record.latest_version = None
            record.current_digest = ""
            record.current_image = container.get("image") or record.current_image
            record.last_checked_at = now
            if container.get("name"):
                record.container_name = container["name"]

        with self.db.get_session() as session:
            record = session.query(ContainerUpdate).filter_by(
                container_id=composite_key
            ).first()

            if record:
                apply_marker(record)
            else:
                record = ContainerUpdate(
                    container_id=composite_key,
                    host_id=container["host_id"],
                    container_name=container.get("name"),
                    current_image=container.get("image") or "",
                    current_digest="",  # local image has no registry digest
                    update_available=False,
                    check_status=LOCAL_IMAGE_STATUS,
                    last_checked_at=now,
                )
                session.add(record)
            _resolve_cleared_update_alerts(session, composite_key)

            try:
                session.commit()
            except IntegrityError:
                # Rare concurrent insert: re-query and stamp the winner with the full marker
                session.rollback()
                record = session.query(ContainerUpdate).filter_by(
                    container_id=composite_key
                ).first()
                if record:
                    apply_marker(record)
                    _resolve_cleared_update_alerts(session, composite_key)
                    session.commit()
                else:
                    logger.warning(f"Record vanished during race handling for {composite_key}")
                    raise

    async def _create_update_event(
        self,
        container: Dict,
        update_info: Dict,
        previous_digest: Optional[str] = None
    ):
        """
        Emit update_available event via EventBus.

        Only emits if this is a NEW update (digest changed from previous check).

        Args:
            container: Container dict
            update_info: Update info dict
            previous_digest: Previously stored latest_digest, or None if first check
        """
        # Determine if event should be emitted by comparing previous vs new digest
        should_emit_event = False

        if previous_digest is None:
            # First time checking this container - emit event
            should_emit_event = True
        elif previous_digest != update_info["latest_digest"]:
            # Digest changed (new update available) - emit event
            should_emit_event = True

        # Emit event if conditions met
        if should_emit_event:
            try:
                logger.info(f"New update available for {container['name']}: {update_info['latest_image']}")

                # Get host name
                host_name = self.monitor.hosts.get(container["host_id"]).name if container["host_id"] in self.monitor.hosts else container["host_id"]

                # Emit event via EventBus - it handles database logging and alert triggering
                event_bus = get_event_bus(self.monitor)
                # DEFENSIVE: Normalize container ID (agents may send 64-char IDs)
                container_id = normalize_container_id(container["id"])
                data = {
                    'current_image': update_info['current_image'],
                    'latest_image': update_info['latest_image'],
                    'current_digest': update_info['current_digest'],
                    'latest_digest': update_info['latest_digest'],
                    'current_version': update_info.get('current_version'),
                    'latest_version': update_info.get('latest_version'),
                    'changelog_url': update_info.get('changelog_url'),
                    'update_detected': True,  # For alert engine
                }
                if update_info.get("check_status") == UNVERIFIED_IMAGE_STATUS:
                    data['auto_update_paused'] = True
                await event_bus.emit(Event(
                    event_type=EventType.UPDATE_AVAILABLE,
                    scope_type='container',
                    scope_id=make_composite_key(container["host_id"], container_id),
                    scope_name=container["name"],
                    host_id=container["host_id"],
                    host_name=host_name,
                    data=data,
                ))

                logger.debug(f"Emitted UPDATE_AVAILABLE event for {container['name']}")

            except Exception as e:
                logger.error(f"Could not emit update event: {e}", exc_info=True)

    def _is_compose_container(self, container: Dict) -> bool:
        """
        Check if container is managed by Docker Compose.

        Args:
            container: Container dict

        Returns:
            True if container has compose labels
        """
        labels = container.get("labels", {})
        return any(
            label.startswith("com.docker.compose")
            for label in labels.keys()
        )

    def _get_ignore_patterns(self) -> List[str]:
        """
        Get list of patterns with action='ignore' for skipping update checks.

        Returns:
            List of pattern strings to match against container/image names
        """
        with self.db.get_session() as session:
            patterns = session.query(UpdatePolicy).filter_by(
                enabled=True,
                action='ignore'
            ).all()
            return [p.pattern.lower() for p in patterns]

    def _matches_ignore_pattern(self, container: Dict, ignore_patterns: List[str]) -> bool:
        """
        Check if container matches any ignore pattern.

        Args:
            container: Container dict with 'name' and 'image' keys
            ignore_patterns: List of pattern strings (lowercase)

        Returns:
            True if container name or image matches any ignore pattern
        """
        if not ignore_patterns:
            return False

        container_name = container.get('name', '').lower()
        # Match against the image *name* (repository) only - never the tag or
        # the registry host, both of which cause false matches.
        image_repo = extract_image_repository(container.get('image', '')).lower()

        for pattern in ignore_patterns:
            if pattern in container_name or pattern in image_repo:
                return True

        return False


# Global singleton instance
_update_checker = None


def get_update_checker(db: DatabaseManager = None, monitor=None) -> UpdateChecker:
    """Get or create global UpdateChecker instance"""
    global _update_checker
    if _update_checker is None:
        if db is None:
            db = DatabaseManager('/app/data/dockmon.db')
        _update_checker = UpdateChecker(db, monitor)
    # Update monitor if provided (in case it wasn't available on first creation)
    if monitor and _update_checker.monitor is None:
        _update_checker.monitor = monitor
    return _update_checker
