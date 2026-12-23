"""A SQLite file that holds MongoDB uploads until MongoDB accepts them.

The upload queues keep documents in memory, so a restart during a MongoDB
outage used to lose them. The spool writes each document to disk before the
upload starts, and deletes it only after MongoDB has taken the batch. A
document can be sent twice if the bot stops between the upload and the
delete. The uploads are upserts by _id, so sending one again is harmless.
"""

import sqlite3
import threading
from collections.abc import Generator, Sequence
from contextlib import closing, contextmanager
from dataclasses import dataclass
from pathlib import Path

import bson

from skypixel.domain.types import Document

SCHEMA: str = """
CREATE TABLE IF NOT EXISTS uploads (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    doc BLOB NOT NULL
)
"""


def _decode(data: bytes) -> Document:
    # The stubs leave one overload's array type unparameterized.
    return bson.decode(data)  # pyright: ignore[reportUnknownMemberType]


@dataclass(frozen=True)
class SpooledDoc:
    seq: int
    doc: Document


class UploadSpool:
    """Store documents for one collection in arrival order.

    The methods block on disk I/O, so callers run them in a thread. Only one
    process may use a spool file, because the row count is kept in memory.
    """

    def __init__(self, path: Path) -> None:
        self.path: Path = path
        self._count: int | None = None
        # A cancelled task can leave its thread running, so the asyncio lock
        # in UploadQueue is not enough to keep the count right.
        self._lock: threading.RLock = threading.RLock()

    def _connect(self) -> sqlite3.Connection:
        self.path.parent.mkdir(parents=True, exist_ok=True)
        connection = sqlite3.connect(self.path, timeout=30, isolation_level=None)
        connection.execute("PRAGMA busy_timeout = 30000")
        connection.execute("PRAGMA journal_mode = WAL")
        # FULL syncs the WAL on every commit, so a power cut keeps the rows too.
        connection.execute("PRAGMA synchronous = FULL")
        connection.execute(SCHEMA)
        return connection

    @contextmanager
    def _transaction(self) -> Generator[sqlite3.Connection]:
        with closing(self._connect()) as connection:
            connection.execute("BEGIN IMMEDIATE")
            try:
                yield connection
            except BaseException:
                connection.execute("ROLLBACK")
                raise
            connection.execute("COMMIT")

    def count(self) -> int:
        with self._lock:
            if self._count is None:
                if not self.path.exists():
                    self._count = 0
                else:
                    with closing(self._connect()) as connection:
                        row: tuple[int] = connection.execute(
                            "SELECT COUNT(*) FROM uploads"
                        ).fetchone()
                        self._count = row[0]
            return self._count

    def add(self, encoded: Sequence[bytes], max_rows: int) -> int:
        """Save BSON-encoded documents in one transaction.

        Keep at most max_rows in the file, and return how many of the new
        documents did not fit.
        """
        with self._lock:
            count = self.count()
            kept: Sequence[bytes] = encoded[: max(max_rows - count, 0)]
            if kept:
                with self._transaction() as connection:
                    connection.executemany(
                        "INSERT INTO uploads (doc) VALUES (?)",
                        [(doc,) for doc in kept],
                    )
                self._count = count + len(kept)
            return len(encoded) - len(kept)

    def peek(self, limit: int) -> list[SpooledDoc]:
        """Return the oldest documents without removing them."""
        with self._lock:
            if not self.count():
                return []
            with closing(self._connect()) as connection:
                rows: list[tuple[int, bytes]] = connection.execute(
                    "SELECT seq, doc FROM uploads ORDER BY seq LIMIT ?", (limit,)
                ).fetchall()
        return [SpooledDoc(seq, _decode(doc)) for seq, doc in rows]

    def remove(self, seqs: Sequence[int]) -> None:
        if not seqs:
            return
        with self._lock:
            count = self.count()
            with self._transaction() as connection:
                removed = connection.executemany(
                    "DELETE FROM uploads WHERE seq = ?", [(seq,) for seq in seqs]
                ).rowcount
            self._count = max(count - removed, 0)
