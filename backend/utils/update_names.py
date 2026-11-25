"""Names the update service gives the helper containers it creates during an update."""

import re

TEMP_SUFFIX = re.compile(r"-dockmon-temp-\d+$")
BACKUP_MARKER = "-dockmon-backup-"


def is_update_helper_name(name: str) -> bool:
    return BACKUP_MARKER in name or bool(TEMP_SUFFIX.search(name))
