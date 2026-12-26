"""A SQLite file that holds MongoDB uploads until MongoDB accepts them.

Each document is saved here before its upload starts and deleted only after
MongoDB has taken the batch, so a restart during an outage does not lose it. A
document can be sent twice if the bot stops between the upload and the delete.
The uploads are upserts by _id, so sending one again is harmless.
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


def _count(connection: sqlite3.Connection) -> int:
    row: tuple[int] = connection.execute("SELECT COUNT(*) FROM uploads").fetchone()
    return row[0]


@dataclass(frozen=True)
class SpooledDoc:
    seq: int
    doc: Document


class UploadSpool:
    """Store documents for one collection in arrival order.

    The methods block on disk I/O, so callers run them in a thread.
    """

    def __init__(self, path: Path) -> None:
        self.path: Path = path
        # Two connections that both switch a new file to WAL mode fail with
        # "database is locked", and the busy timeout does not cover that.
        self._lock: threading.Lock = threading.Lock()

    def _connect(self) -> sqlite3.Connection:
        self.path.parent.mkdir(parents=True, exist_ok=True)
        connection = sqlite3.connect(self.path, timeout=30, isolation_level=None)
        connection.execute("PRAGMA journal_mode = WAL")
        # FULL syncs the WAL on every commit, so a power cut keeps the rows too.
        connection.execute("PRAGMA synchronous = FULL")
        connection.execute(SCHEMA)
        return connection

    @contextmanager
    def _transaction(self) -> Generator[sqlite3.Connection]:
        # The last "with connection" commits, or rolls back on any exception.
        with (
            self._lock,
            closing(self._connect()) as connection,
            connection,
        ):
            connection.execute("BEGIN IMMEDIATE")
            yield connection

    def count(self) -> int:
        if not self.path.exists():
            return 0
        with self._lock, closing(self._connect()) as connection:
            return _count(connection)

    def add(self, encoded: Sequence[bytes], max_rows: int) -> int:
        """Save BSON-encoded documents in one transaction.

        Keep at most max_rows in the file, and return how many of the new
        documents did not fit.
        """
        with self._transaction() as connection:
            kept: Sequence[bytes] = encoded[: max(max_rows - _count(connection), 0)]
            connection.executemany(
                "INSERT INTO uploads (doc) VALUES (?)", [(doc,) for doc in kept]
            )
        return len(encoded) - len(kept)

    def peek(self, limit: int, after: int = 0) -> list[SpooledDoc]:
        """Return the oldest documents past a row number, without removing them."""
        if not self.path.exists():
            return []
        with self._lock, closing(self._connect()) as connection:
            rows: list[tuple[int, bytes]] = connection.execute(
                "SELECT seq, doc FROM uploads WHERE seq > ? ORDER BY seq LIMIT ?",
                (after, limit),
            ).fetchall()
        return [SpooledDoc(seq, _decode(doc)) for seq, doc in rows]

    def remove(self, through: int) -> None:
        """Delete every document up to and including this row number."""
        with self._transaction() as connection:
            connection.execute("DELETE FROM uploads WHERE seq <= ?", (through,))
