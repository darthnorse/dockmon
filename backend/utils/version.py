import os

from packaging.version import InvalidVersion, parse as parse_version

_VERSION_FILE = os.path.join(os.path.dirname(__file__), '..', '..', 'VERSION')


def get_app_version() -> str:
    try:
        with open(_VERSION_FILE) as f:
            version = f.read().strip()
        return version.removeprefix('v') if version else 'dev'
    except OSError:
        return 'dev'


def release_is_newer(latest: str | None, current: str | None) -> bool:
    """True only when both versions parse and latest is newer, so a dev build is never offered a downgrade."""
    if not latest or not current:
        return False
    try:
        return parse_version(latest) > parse_version(current)
    except InvalidVersion:
        return False
