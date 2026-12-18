"""v2.5.x upgrade - composite container keys on old action and auto-restart events

Revision ID: 050_event_container_keys
Revises: 049_verified_image
Create Date: 2026-12-18

CHANGES:
- event_logs: container_id rewritten to {host_id}:{short id} on rows that stored a bare
  container ID (user actions and auto-restart attempts). The container Events tab queries
  by composite key, so these rows never showed there. Rows without a host_id are left alone.

Data only.
"""
from alembic import op
import sqlalchemy as sa

revision = '050_event_container_keys'
down_revision = '049_verified_image'
branch_labels = None
depends_on = None


def upgrade():
    if 'event_logs' not in sa.inspect(op.get_bind()).get_table_names():
        return
    op.execute("""
        UPDATE event_logs
        SET container_id = host_id || ':' || substr(container_id, 1, 12)
        WHERE container_id IS NOT NULL AND container_id != ''
          AND instr(container_id, ':') = 0
          AND host_id IS NOT NULL AND host_id != ''
    """)


def downgrade():
    pass
