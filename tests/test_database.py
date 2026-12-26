import asyncio
import sqlite3
import tempfile
import threading
import unittest
from collections.abc import Mapping, Sequence
from contextlib import closing
from pathlib import Path
from unittest.mock import patch

from skypixel.storage import database as database_module
from skypixel.storage.database import SCHEMA, Alert, Database, TrackerState


class TrackerStateTests(unittest.IsolatedAsyncioTestCase):
    def setUp(self) -> None:
        self.directory: tempfile.TemporaryDirectory[str] = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.path: Path = Path(self.directory.name) / "skypixel.db"
        self.database: Database = Database(self.path)

    async def test_save_and_reload(self) -> None:
        state = TrackerState(self.database, "ranks")
        self.assertFalse(state.exists)
        await state.replace({"player": {"rank": "staff", "name": "Player"}})
        reloaded = TrackerState(Database(self.path), "ranks")
        self.assertTrue(reloaded.exists)
        self.assertEqual(reloaded.data, state.data)
        self.assertEqual(TrackerState(self.database, "zones").data, {})

    async def test_database_uses_wal_mode(self) -> None:
        with closing(sqlite3.connect(self.path)) as connection:
            row: tuple[str] = connection.execute("PRAGMA journal_mode").fetchone()
        mode = row[0]
        self.assertEqual(mode, "wal")

    async def test_replace_updates_memory_only_after_a_successful_save(self) -> None:
        state = TrackerState(self.database, "motd")
        await state.replace({"old": 1})
        with patch.object(self.database, "_save", side_effect=OSError):
            with self.assertRaises(OSError):
                await state.replace({"new": 2})
        self.assertEqual(state.data, {"old": 1})
        self.assertEqual(TrackerState(self.database, "motd").data, {"old": 1})
        await state.replace({"new": 2})
        self.assertEqual(TrackerState(self.database, "motd").data, {"new": 2})

    async def test_failed_save_rolls_back_the_state_and_its_alerts(self) -> None:
        state = TrackerState(self.database, "version")
        alert = Alert(1, "ping")
        with patch.object(Alert, "payload", side_effect=ValueError("bad alert")):
            with self.assertRaises(ValueError):
                await state.replace({"version": "new"}, [alert])
        self.assertFalse(TrackerState(self.database, "version").exists)
        self.assertEqual(await self.database.due_alerts(float("inf")), [])

    async def test_a_full_disk_is_reported_as_full(self) -> None:
        connect = self.database._connect  # pyright: ignore[reportPrivateUsage]

        def full() -> sqlite3.Connection:
            connection = connect()
            connection.execute("PRAGMA max_page_count = 10")
            return connection

        state = TrackerState(self.database, "version")
        with patch.object(self.database, "_connect", side_effect=full):
            with self.assertRaisesRegex(sqlite3.OperationalError, "disk is full"):
                await state.replace({"version": "x" * 100_000})
        self.assertFalse(TrackerState(self.database, "version").exists)

    async def test_a_failed_create_leaves_an_empty_file_for_the_next_start(
        self,
    ) -> None:
        path = self.path.with_name("broken.db")
        with patch.object(database_module, "SCHEMA", SCHEMA + "BROKEN;"):
            with self.assertRaises(sqlite3.OperationalError):
                Database(path)
        self.assertFalse(TrackerState(Database(path), "version").exists)

    async def test_concurrent_watchlist_edits_preserve_both_updates(self) -> None:
        state = TrackerState(self.database, "rankwatchlist")
        started, release = asyncio.Event(), asyncio.Event()
        original = self.database.save

        async def save(
            tracker: str, data: Mapping[str, object], alerts: Sequence[Alert] = ()
        ) -> None:
            if data == {"first": 1}:
                started.set()
                await release.wait()
            await original(tracker, data, alerts)

        with patch.object(self.database, "save", side_effect=save):
            first = asyncio.create_task(state.set_and_save("first", 1))
            await asyncio.wait_for(started.wait(), timeout=1)
            second = asyncio.create_task(state.set_and_save("second", 2))
            await asyncio.sleep(0)
            release.set()
            await asyncio.gather(first, second)
            await state.remove_and_save("first")
        self.assertEqual(state.data, {"second": 2})
        self.assertEqual(
            TrackerState(self.database, "rankwatchlist").data, {"second": 2}
        )

    async def test_cancelled_save_commits_before_releasing_the_lock(self) -> None:
        state = TrackerState(self.database, "jobs")
        started = asyncio.Event()
        release, second_started = threading.Event(), threading.Event()
        loop = asyncio.get_running_loop()
        original = self.database._save  # pyright: ignore[reportPrivateUsage]

        def save(
            tracker: str, data: Mapping[str, object], alerts: Sequence[Alert]
        ) -> None:
            if data == {"first": 1}:
                loop.call_soon_threadsafe(started.set)
                if not release.wait(timeout=2):
                    raise TimeoutError("The test did not release the first save.")
            else:
                second_started.set()
            original(tracker, data, alerts)

        with patch.object(self.database, "_save", side_effect=save):
            first = asyncio.create_task(state.replace({"first": 1}))
            try:
                await asyncio.wait_for(started.wait(), timeout=1)
                first.cancel()
                second = asyncio.create_task(state.replace({"second": 2}))
                await asyncio.sleep(0)
                self.assertFalse(first.done())
                self.assertFalse(second_started.is_set())
            finally:
                release.set()
            with self.assertRaises(asyncio.CancelledError):
                await first
            await second
        self.assertEqual(TrackerState(self.database, "jobs").data, {"second": 2})

    async def test_a_failed_write_keeps_the_caller_cancelled(self) -> None:
        started = asyncio.Event()
        release = threading.Event()
        loop = asyncio.get_running_loop()

        def write() -> None:
            loop.call_soon_threadsafe(started.set)
            release.wait(timeout=2)
            raise sqlite3.OperationalError("database is locked")

        task = asyncio.create_task(
            database_module._run_to_completion(write)  # pyright: ignore[reportPrivateUsage]
        )
        await asyncio.wait_for(started.wait(), timeout=1)
        task.cancel()
        await asyncio.sleep(0)
        release.set()
        with (
            self.assertLogs(database_module.logger, level="ERROR"),
            self.assertRaises(asyncio.CancelledError),
        ):
            await task
