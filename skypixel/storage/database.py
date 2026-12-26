"""Tracker state and pending alerts in one SQLite database.

Each tracker keeps its state as one JSON document in the state table. A poll
saves its new state and the alerts it found in one transaction, so the bot
never keeps a state change without its alerts or sends alerts for a state it
did not save. The outbox sender in skypixel.storage.notifications delivers
the saved alerts.

Every call opens its own connection in a worker thread through
asyncio.to_thread, so a slow disk never blocks the event loop. A write lock
keeps the bot's own writes in order. Startup work, such as loading state when
a cog is created, runs on the calling thread.
"""

import asyncio
import json
import logging
import sqlite3
import threading
import time
from collections.abc import (
    Callable,
    Generator,
    Iterator,
    Mapping,
    Sequence,
)
from contextlib import closing, contextmanager
from dataclasses import dataclass
from pathlib import Path
from typing import TYPE_CHECKING, Final, TypedDict, cast

from skypixel.domain.types import JSON

if TYPE_CHECKING:
    from disnake.types.embed import Embed as EmbedData

logger: logging.Logger = logging.getLogger(__name__)

SCHEMA_VERSION: int = 1
SCHEMA: str = """
CREATE TABLE state (
    tracker TEXT PRIMARY KEY,
    json TEXT NOT NULL
);
CREATE TABLE outbox (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    tracker TEXT NOT NULL,
    channel_id INTEGER NOT NULL,
    thread_id INTEGER,
    payload TEXT NOT NULL,
    attempts INTEGER NOT NULL DEFAULT 0,
    next_try REAL NOT NULL,
    created_at REAL NOT NULL,
    sent_at REAL,
    dead INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX outbox_due ON outbox (next_try) WHERE sent_at IS NULL AND dead = 0;
"""


# The SQL parameters that the outbox updates pass. int values fit float.
type Parameters = tuple[float, ...]
# One row of _due_alerts(): id, channel_id, thread_id, payload, attempts, and
# created_at.
type OutboxRow = tuple[int, int, int | None, str, int, float]


class AlertPayload(TypedDict):
    """The message that Alert.payload() saves in the outbox payload column."""

    content: str | None
    embeds: list[EmbedData]


@dataclass(frozen=True)
class Alert:
    """One Discord message for the outbox to send."""

    channel_id: int
    content: str | None = None
    embeds: tuple[EmbedData, ...] = ()
    thread_id: int | None = None

    def payload(self) -> str:
        message: AlertPayload = {"content": self.content, "embeds": list(self.embeds)}
        return json.dumps(message)


@dataclass(frozen=True)
class PendingAlert:
    id: int
    alert: Alert
    attempts: int
    created_at: float


class Database:
    def __init__(self, path: str | Path) -> None:
        self.path: Path = Path(path)
        self._write_lock: threading.Lock = threading.Lock()
        # Set when a transaction saves alerts, so the sender can wake early.
        self.alerts_saved: asyncio.Event = asyncio.Event()
        self.path.parent.mkdir(parents=True, exist_ok=True)
        with closing(self._connect()) as connection:
            connection.execute("PRAGMA journal_mode=WAL")
            if _user_version(connection) == 0:
                self._create()

    def _connect(self) -> sqlite3.Connection:
        return sqlite3.connect(self.path, timeout=30, isolation_level=None)

    @contextmanager
    def _transaction(self) -> Generator[sqlite3.Connection]:
        # The inner "with connection" commits, or rolls back on any exception.
        with (
            self._write_lock,
            closing(self._connect()) as connection,
            connection,
        ):
            connection.execute("BEGIN IMMEDIATE")
            yield connection

    def _create(self) -> None:
        """Create the tables in one transaction."""
        with self._transaction() as connection:
            if _user_version(connection) != 0:
                return
            # executescript() would commit the open transaction first.
            for statement in SCHEMA.split(";"):
                if statement.strip():
                    connection.execute(statement)
            connection.execute(f"PRAGMA user_version = {SCHEMA_VERSION}")
        logger.info("Created the state database at %s.", self.path)

    def load_state(self, tracker: str) -> tuple[bool, dict[str, JSON]]:
        """Return whether the tracker has saved state, and the state."""
        with closing(self._connect()) as connection:
            row: tuple[str] | None = connection.execute(
                "SELECT json FROM state WHERE tracker = ?", (tracker,)
            ).fetchone()
        if row is None:
            return False, {}
        # save() wrote this text from a dict with str keys.
        data: dict[str, JSON] = json.loads(row[0])
        return True, data

    def _save(
        self, tracker: str, data: Mapping[str, object], alerts: Sequence[Alert]
    ) -> None:
        now = time.time()
        with self._transaction() as connection:
            connection.execute(
                "INSERT INTO state (tracker, json) VALUES (?, ?) "
                "ON CONFLICT (tracker) DO UPDATE SET json = excluded.json",
                (tracker, json.dumps(data)),
            )
            connection.executemany(
                "INSERT INTO outbox (tracker, channel_id, thread_id, payload, "
                "next_try, created_at) VALUES (?, ?, ?, ?, ?, ?)",
                [
                    (
                        tracker,
                        alert.channel_id,
                        alert.thread_id,
                        alert.payload(),
                        now,
                        now,
                    )
                    for alert in alerts
                ],
            )

    async def save(
        self, tracker: str, data: Mapping[str, object], alerts: Sequence[Alert] = ()
    ) -> None:
        """Save a tracker's state and its new alerts in one transaction."""
        await _run_to_completion(self._save, tracker, data, list(alerts))
        if alerts:
            self.alerts_saved.set()

    def _due_alerts(self, now: float) -> list[PendingAlert]:
        with closing(self._connect()) as connection:
            rows: list[OutboxRow] = connection.execute(
                "SELECT id, channel_id, thread_id, payload, attempts, created_at "
                "FROM outbox WHERE sent_at IS NULL AND dead = 0 AND next_try <= ? "
                "ORDER BY id",
                (now,),
            ).fetchall()
        alerts: list[PendingAlert] = []
        for row_id, channel_id, thread_id, payload, attempts, created_at in rows:
            # Alert.payload() wrote this text.
            message: AlertPayload = json.loads(payload)
            alert = Alert(
                channel_id,
                message["content"],
                tuple(message["embeds"]),
                thread_id,
            )
            alerts.append(PendingAlert(row_id, alert, attempts, created_at))
        return alerts

    async def due_alerts(self, now: float) -> list[PendingAlert]:
        """Return unsent alerts whose next try is at or before now, oldest first."""
        return await asyncio.to_thread(self._due_alerts, now)

    def _update(self, sql: str, parameters: Parameters) -> None:
        with self._transaction() as connection:
            connection.execute(sql, parameters)

    async def mark_sent(self, alert_id: int, now: float) -> None:
        await _run_to_completion(
            self._update, "UPDATE outbox SET sent_at = ? WHERE id = ?", (now, alert_id)
        )

    async def mark_failed(self, alert_id: int, attempts: int, next_try: float) -> None:
        await _run_to_completion(
            self._update,
            "UPDATE outbox SET attempts = ?, next_try = ? WHERE id = ?",
            (attempts, next_try, alert_id),
        )

    async def mark_dead(self, alert_id: int, attempts: int) -> None:
        await _run_to_completion(
            self._update,
            "UPDATE outbox SET attempts = ?, dead = 1 WHERE id = ?",
            (attempts, alert_id),
        )

    async def prune(self, before: float) -> None:
        """Delete finished alerts created before the given time."""
        await _run_to_completion(
            self._update,
            "DELETE FROM outbox WHERE (sent_at IS NOT NULL OR dead = 1) "
            "AND created_at < ?",
            (before,),
        )


def _user_version(connection: sqlite3.Connection) -> int:
    row: tuple[int] = connection.execute("PRAGMA user_version").fetchone()
    return row[0]


async def _run_to_completion[**P, R](
    function: Callable[P, R], *args: P.args, **kwargs: P.kwargs
) -> R:
    """Run a write in a thread and wait for it even if the caller is cancelled.

    A cancelled caller must not release its state lock while the transaction
    may still commit.
    """
    task = asyncio.create_task(asyncio.to_thread(function, *args, **kwargs))
    try:
        return await asyncio.shield(task)
    except asyncio.CancelledError:
        # A failed write must not replace the cancellation, or the caller
        # would keep running after it was told to stop.
        try:
            await task
        except Exception:
            logger.exception("A database write failed after its caller was cancelled.")
        raise


# Values for the expected argument of TrackerState.set_and_save and
# remove_and_save. MISSING stands for an absent key, ANY_VALUE for no check.
MISSING: Final[object] = object()
ANY_VALUE: Final[object] = object()


class TrackerState[V = JSON](Mapping[str, V]):
    """One tracker's state, kept in memory and saved to the database.

    The in-memory copy changes only after a save commits, so a failed save
    leaves the tracker on its old state and the next poll tries again.

    V is the type of each value. It defaults to any JSON value. A tracker that
    stores one shape, such as a TypedDict, can name it as V.
    """

    def __init__(self, database: Database, tracker: str) -> None:
        self.database: Database = database
        self.tracker: str = tracker
        exists, data = database.load_state(tracker)
        self.exists: bool = exists
        # The row holds what this tracker saved, so its values have type V.
        # The checker cannot see that through json.loads.
        self.data: dict[str, V] = cast("dict[str, V]", data)
        self._save_lock: asyncio.Lock = asyncio.Lock()

    def __getitem__(self, key: str) -> V:
        return self.data[key]

    def __iter__(self) -> Iterator[str]:
        return iter(self.data)

    def __len__(self) -> int:
        return len(self.data)

    async def replace(self, data: dict[str, V], alerts: Sequence[Alert] = ()) -> None:
        """Save new state and the alerts it caused in one transaction."""
        async with self._save_lock:
            await self._replace(data, alerts)

    async def set_and_save(
        self,
        key: str,
        value: V,
        *,
        expected: object = ANY_VALUE,
        max_size: int | None = None,
    ) -> bool:
        """Save one key and return whether it was written.

        The conditions are checked under the save lock, so a concurrent remove
        or add cannot slip in between the check and the write.
        expected skips the write unless the key holds that value, or is absent
        when expected is MISSING. max_size skips adding a new key when the
        state already holds that many keys.
        """
        async with self._save_lock:
            if not self._holds(key, expected):
                return False
            if (
                max_size is not None
                and key not in self.data
                and len(self.data) >= max_size
            ):
                return False
            await self._replace({**self.data, key: value})
            return True

    async def remove_and_save(self, key: str, *, expected: object = ANY_VALUE) -> bool:
        """Remove one key and return whether it was removed.

        expected skips the removal unless the key still holds that value.
        """
        async with self._save_lock:
            if key not in self.data or not self._holds(key, expected):
                return False
            await self._replace(
                {name: value for name, value in self.data.items() if name != key}
            )
            return True

    def _holds(self, key: str, expected: object) -> bool:
        return expected is ANY_VALUE or self.data.get(key, MISSING) == expected

    async def _replace(self, data: dict[str, V], alerts: Sequence[Alert] = ()) -> None:
        await self.database.save(self.tracker, data, alerts)
        self.data = data
        self.exists = True
        logger.debug("Saved %s state.", self.tracker)
