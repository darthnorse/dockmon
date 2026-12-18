"""Migration 050 rewrites bare container IDs in event_logs to composite keys."""
import os
import tempfile
from pathlib import Path

import pytest
from alembic import command
from alembic.config import Config
from sqlalchemy import create_engine
from sqlalchemy.orm import sessionmaker

from database import Base, EventLog

BACKEND_DIR = Path(__file__).resolve().parents[2]
HOST_ID = "7be442c9-24bc-4047-b33a-41bbf51ea2f9"
SHORT_ID = "67c5d2141338"
FULL_ID = SHORT_ID + "c397f4d9947f28cb513377db1fcc74633efd0d13793c45d4f2abcd"


def event(title, container_id, host_id=HOST_ID):
    return EventLog(category="container", event_type="action_taken", severity="info",
                    title=title, host_id=host_id, container_id=container_id)


@pytest.fixture
def migrated_session():
    fd, path = tempfile.mkstemp(suffix=".db")
    os.close(fd)
    url = f"sqlite:///{path}"
    engine = create_engine(url)
    try:
        Base.metadata.create_all(bind=engine)
        with sessionmaker(bind=engine)() as session:
            session.add_all([
                event("bare-short", SHORT_ID),
                event("bare-full", FULL_ID),
                event("composite", f"{HOST_ID}:{SHORT_ID}"),
                event("no-host", SHORT_ID, host_id=None),
                event("no-container", None),
            ])
            session.commit()
        engine.dispose()

        cfg = Config(str(BACKEND_DIR / "alembic.ini"))
        cfg.set_main_option("script_location", str(BACKEND_DIR / "alembic"))
        cfg.set_main_option("sqlalchemy.url", url)
        command.stamp(cfg, "049_verified_image")
        command.upgrade(cfg, "050_event_container_keys")

        migrated = create_engine(url)
        with sessionmaker(bind=migrated)() as session:
            yield session
        migrated.dispose()
    finally:
        os.unlink(path)


def container_id_of(session, title):
    return session.query(EventLog).filter_by(title=title).one().container_id


@pytest.mark.parametrize("title", ["bare-short", "bare-full", "composite"])
def test_container_rows_end_up_composite(migrated_session, title):
    assert container_id_of(migrated_session, title) == f"{HOST_ID}:{SHORT_ID}"


def test_rows_without_a_host_or_container_are_untouched(migrated_session):
    assert container_id_of(migrated_session, "no-host") == SHORT_ID
    assert container_id_of(migrated_session, "no-container") is None
