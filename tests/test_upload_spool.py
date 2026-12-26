# pyright: reportPrivateUsage=false
import asyncio
import os
import shutil
import socket
import sqlite3
import subprocess
import tempfile
import time
import unittest
from pathlib import Path
from unittest.mock import MagicMock, patch

import bson
from pymongo import AsyncMongoClient, MongoClient
from pymongo.errors import BulkWriteError, ServerSelectionTimeoutError

from skypixel.domain.types import Document
from skypixel.storage import mongo
from skypixel.storage.mongo import UploadQueue
from skypixel.storage.spool import UploadSpool
from tests import support


def make_queue(
    directory: Path, client: AsyncMongoClient[Document] | None = None
) -> UploadQueue:
    return UploadQueue(client or MagicMock(), "test", "items", directory)


class UploadSpoolTests(unittest.TestCase):
    def setUp(self) -> None:
        self.directory: Path = Path(tempfile.mkdtemp(dir=support.TEST_STORAGE.name))

    def test_rows_come_back_in_order_and_survive_a_new_instance(self) -> None:
        spool = UploadSpool(self.directory / "spool.db")
        self.assertEqual(spool.add([bson.encode({"_id": i}) for i in range(3)], 10), 0)
        reopened = UploadSpool(self.directory / "spool.db")
        self.assertEqual(reopened.count(), 3)
        rows = reopened.peek(2)
        self.assertEqual([row.doc for row in rows], [{"_id": 0}, {"_id": 1}])
        reopened.remove(rows[-1].seq)
        self.assertEqual([row.doc for row in reopened.peek(10)], [{"_id": 2}])
        self.assertEqual(reopened.count(), 1)

    def test_a_missing_file_is_empty_and_not_created_by_reads(self) -> None:
        spool = UploadSpool(self.directory / "missing.db")
        self.assertEqual(spool.peek(10), [])
        self.assertFalse(spool.path.exists())


class SpooledUploadQueueTests(unittest.IsolatedAsyncioTestCase):
    def setUp(self) -> None:
        self.directory: Path = Path(tempfile.mkdtemp(dir=support.TEST_STORAGE.name))

    async def test_a_restart_uploads_what_the_last_run_saved(self) -> None:
        first = make_queue(self.directory)
        first.append({"_id": "a", "price": 1})
        first.append({"_id": "b", "price": 2})
        await first.persist()
        self.assertEqual(first.docs, [])
        # The process dies here without a clean close.

        second = make_queue(self.directory)
        uploaded: list[Document] = []

        async def update(docs: list[Document]) -> None:
            uploaded.extend(docs)

        with patch.object(second.collection, "update_many", side_effect=update):
            await second.flush()
        self.assertEqual(uploaded, [{"_id": "a", "price": 1}, {"_id": "b", "price": 2}])
        self.assertEqual(second.spool.count(), 0)

    async def test_failed_uploads_stay_on_disk_and_replay_once_it_works(self) -> None:
        queue = make_queue(self.directory)
        for index in range(1500):
            queue.append({"_id": index})
        with patch.object(
            queue.collection,
            "update_many",
            side_effect=ServerSelectionTimeoutError("down"),
        ):
            with self.assertRaises(ServerSelectionTimeoutError):
                await queue.flush()
        self.assertEqual(queue.spool.count(), 1500)
        with patch.object(queue.collection, "update_many") as write:
            await queue.flush()
        self.assertEqual(
            [len(call.args[0]) for call in write.await_args_list], [1000, 500]
        )
        self.assertEqual(queue.spool.count(), 0)

    async def test_a_hanging_write_does_not_block_the_poll(self) -> None:
        queue = make_queue(self.directory)
        started, never = asyncio.Event(), asyncio.Event()

        async def hang(docs: list[Document]) -> None:
            started.set()
            await never.wait()

        queue.append({"_id": "first"})
        with patch.object(queue.collection, "update_many", side_effect=hang):
            await asyncio.wait_for(queue.schedule_flush(), timeout=1)
            await asyncio.wait_for(started.wait(), timeout=1)
            # Later polls still save their records while the upload hangs.
            queue.append({"_id": "second"})
            await asyncio.wait_for(queue.schedule_flush(), timeout=1)
            self.assertEqual(queue.spool.count(), 2)
            with (
                patch.object(mongo, "CLOSE_TIMEOUT", 0.05),
                self.assertLogs("skypixel.storage.mongo", level="WARNING"),
            ):
                closing = time.monotonic()
                await asyncio.wait_for(queue.close(), timeout=1)
        # Close gave up instead of waiting on the server. wait_for cannot show
        # that alone, because close() swallows the cancellation.
        self.assertLess(time.monotonic() - closing, 1)
        reopened = make_queue(self.directory)
        self.assertEqual(
            [row.doc["_id"] for row in reopened.spool.peek(10)], ["first", "second"]
        )

    async def test_write_timeout_reaches_pymongo(self) -> None:
        queue = make_queue(self.directory)
        queue.append({"_id": "a"})
        seen: list[float | None] = []

        async def update(docs: list[Document]) -> None:
            from pymongo import _csot

            seen.append(_csot.get_timeout())

        with patch.object(queue.collection, "update_many", side_effect=update):
            await queue.flush()
        self.assertEqual(seen, [mongo.WRITE_TIMEOUT])

    async def test_rejected_documents_are_removed_from_disk(self) -> None:
        queue = make_queue(self.directory)
        for index in range(3):
            queue.append({"_id": index})
        error = BulkWriteError(
            {"writeErrors": [{"index": 1, "code": 2, "errmsg": "bad document"}]}
        )
        with (
            patch.object(queue.collection, "update_many", side_effect=error),
            self.assertLogs("skypixel.storage.mongo", level="ERROR") as logs,
        ):
            await queue.flush()
        self.assertEqual(queue.spool.count(), 0)
        self.assertIn("[1]", logs.output[0])

    async def test_unencodable_documents_are_dropped_before_the_save(self) -> None:
        queue = make_queue(self.directory)
        queue.append({"_id": "big", "value": 2**64})
        queue.append({"_id": "surrogate", "value": "\ud800"})
        queue.append({"_id": "fine"})
        with self.assertLogs("skypixel.storage.mongo", level="ERROR") as logs:
            await queue.persist()
        self.assertIn("['big', 'surrogate']", logs.output[0])
        self.assertEqual([row.doc["_id"] for row in queue.spool.peek(10)], ["fine"])

    async def test_unencodable_documents_do_not_block_an_upload_from_memory(
        self,
    ) -> None:
        queue = make_queue(self.directory)
        queue.append({"_id": "big", "value": 2**64})
        queue.append({"_id": "fine"})
        with (
            patch.object(queue.spool, "add", side_effect=OSError),
            patch.object(queue.collection, "update_many") as write,
            self.assertLogs("skypixel.storage.mongo", level="ERROR"),
        ):
            await queue.flush()
        write.assert_awaited_once_with([{"_id": "fine"}])

    async def test_a_full_memory_queue_drops_new_documents(self) -> None:
        queue = make_queue(self.directory)
        queue.max_docs = 2
        with self.assertLogs("skypixel.storage.mongo", level="WARNING"):
            for index in range(4):
                queue.append({"_id": index})
        self.assertEqual(queue.docs, [{"_id": 0}, {"_id": 1}])
        with (
            patch.object(queue.collection, "update_many"),
            self.assertLogs("skypixel.storage.mongo", level="WARNING") as logs,
        ):
            await queue.flush()
        self.assertIn("dropped 2 documents", logs.output[0])
        self.assertEqual(queue.dropped, 0)

    async def test_an_empty_flush_does_not_contact_mongodb(self) -> None:
        queue = make_queue(self.directory)
        with patch.object(queue.collection, "update_many") as write:
            await queue.flush()
            await queue.close()
        write.assert_not_called()

    async def test_a_full_spool_drops_new_documents(self) -> None:
        queue = make_queue(self.directory)
        queue.max_spooled = 2
        for index in range(3):
            queue.append({"_id": index})
        with self.assertLogs("skypixel.storage.mongo", level="WARNING") as logs:
            await queue.persist()
        self.assertIn("Dropped 1 new", logs.output[0])
        self.assertEqual([row.doc["_id"] for row in queue.spool.peek(10)], [0, 1])

    async def test_background_failures_log_once_until_uploads_recover(self) -> None:
        queue = make_queue(self.directory)
        queue.append({"_id": "a"})
        with patch.object(queue.collection, "update_many", side_effect=OSError):
            with self.assertLogs("skypixel.storage.mongo", level="DEBUG") as logs:
                await queue._flush_in_background()
                await queue._flush_in_background()
        self.assertEqual(
            [record.levelname for record in logs.records], ["ERROR", "DEBUG"]
        )
        with (
            patch.object(queue.collection, "update_many"),
            self.assertLogs("skypixel.storage.mongo", level="INFO") as logs,
        ):
            await queue._flush_in_background()
        self.assertIn("work again", logs.output[0])

    async def test_close_saves_new_documents_even_when_mongodb_is_down(self) -> None:
        queue = make_queue(self.directory)
        queue.append({"_id": "late"})
        with (
            patch.object(queue.collection, "update_many", side_effect=OSError),
            self.assertLogs("skypixel.storage.mongo", level="WARNING"),
        ):
            await queue.close()
        self.assertEqual(queue.spool.count(), 1)
        with self.assertRaises(RuntimeError):
            await queue.schedule_flush()

    async def test_server_trouble_keeps_the_batch(self) -> None:
        # The empty case is a write concern error, which names no document.
        for codes in ([50], [112], [371], [14031], []):
            with self.subTest(codes=codes):
                queue = make_queue(self.directory / str(codes))
                queue.append({"_id": "a"})
                error = BulkWriteError(
                    {
                        "writeErrors": [
                            {"index": 0, "code": code, "errmsg": "busy"}
                            for code in codes
                        ]
                    }
                )
                with patch.object(queue.collection, "update_many", side_effect=error):
                    with self.assertRaises(BulkWriteError):
                        await queue.flush()
                self.assertEqual(queue.spool.count(), 1)

    async def test_a_broken_spool_uploads_older_rows_then_memory(self) -> None:
        queue = make_queue(self.directory)
        queue.append({"_id": "a", "price": 1})
        await queue.persist()
        queue.append({"_id": "a", "price": 2})
        uploaded: list[Document] = []

        async def update(docs: list[Document]) -> None:
            uploaded.extend(docs)

        with (
            patch.object(queue.spool, "add", side_effect=sqlite3.OperationalError),
            patch.object(queue.collection, "update_many", side_effect=update),
            self.assertLogs("skypixel.storage.mongo", level="ERROR") as logs,
        ):
            await queue.schedule_flush()
            assert queue._sender is not None
            await queue._sender
        self.assertEqual(uploaded, [{"_id": "a", "price": 1}, {"_id": "a", "price": 2}])
        self.assertEqual(queue.docs, [])
        # The poll and the sender both failed to save, but only one logs it.
        self.assertEqual(len(logs.records), 1)

    async def test_a_full_disk_never_sends_an_old_copy_over_a_newer_one(self) -> None:
        queue = make_queue(self.directory)
        queue.append({"_id": "a", "bid": 1})
        await queue.persist()
        stored: dict[object, Document] = {}

        async def update(docs: list[Document]) -> None:
            stored.update((doc["_id"], doc) for doc in docs)

        full = sqlite3.OperationalError("database or disk is full")
        with patch.object(queue.collection, "update_many", side_effect=update):
            queue.append({"_id": "a", "bid": 2})
            with (
                patch.object(queue.spool, "add", side_effect=full),
                patch.object(queue.spool, "remove", side_effect=full),
                self.assertLogs("skypixel.storage.mongo", level="ERROR"),
            ):
                await queue.flush()
            self.assertEqual(stored["a"]["bid"], 2)
            # The disk works again, and the old row is still in the file.
            await queue.flush()
            self.assertEqual(stored["a"]["bid"], 2)
            queue.append({"_id": "b", "bid": 1})
            await queue.flush()
        self.assertEqual(set(stored), {"a", "b"})
        self.assertEqual(queue.spool.count(), 0)

    async def test_rows_that_cannot_be_deleted_are_logged_once(self) -> None:
        queue = make_queue(self.directory)
        with (
            patch.object(queue.collection, "update_many") as write,
            patch.object(queue.spool, "remove", side_effect=OSError),
            self.assertLogs("skypixel.storage.mongo", level="ERROR") as logs,
        ):
            for name in ("a", "b"):
                queue.append({"_id": name})
                await queue.flush()
        self.assertEqual(
            [call.args[0] for call in write.await_args_list],
            [[{"_id": "a"}], [{"_id": "b"}]],
        )
        self.assertEqual(len(logs.records), 1)

    async def test_an_unusable_spool_folder_still_uploads_and_closes(self) -> None:
        blocker = self.directory / "file"
        blocker.write_text("not a folder")
        queue = make_queue(blocker)
        queue.append({"_id": "a"})
        with (
            patch.object(queue.collection, "update_many") as write,
            self.assertLogs("skypixel.storage.mongo", level="ERROR"),
        ):
            await queue.close()
        write.assert_awaited_once()
        self.assertEqual(queue.docs, [])

    async def test_a_save_during_a_memory_upload_loses_nothing(self) -> None:
        queue = make_queue(self.directory)
        queue.append({"_id": "first"})
        started, release = asyncio.Event(), asyncio.Event()
        uploaded: list[object] = []

        async def update(docs: list[Document]) -> None:
            started.set()
            await release.wait()
            uploaded.extend(doc["_id"] for doc in docs)

        with patch.object(queue.collection, "update_many", side_effect=update):
            with (
                patch.object(queue.spool, "add", side_effect=OSError),
                self.assertLogs("skypixel.storage.mongo", level="ERROR"),
            ):
                flush = asyncio.create_task(queue.flush())
                await asyncio.wait_for(started.wait(), timeout=1)
            # The disk works again while the first upload is still running.
            queue.append({"_id": "second"})
            queue.append({"_id": "third"})
            self.assertFalse(await queue.persist())
            release.set()
            await flush
        self.assertEqual(uploaded, ["first", "second", "third"])
        self.assertEqual(queue.docs, [])
        self.assertEqual(queue.spool.count(), 0)

    async def test_close_reports_documents_nobody_took(self) -> None:
        queue = make_queue(self.directory)
        queue.append({"_id": "a"})
        with (
            patch.object(queue.spool, "add", side_effect=OSError),
            patch.object(
                queue.collection,
                "update_many",
                side_effect=ServerSelectionTimeoutError("down"),
            ),
            self.assertLogs("skypixel.storage.mongo", level="ERROR") as logs,
        ):
            await queue.close()
        self.assertIn("Lost 1 documents", logs.output[-1])

    async def test_close_limits_the_whole_upload_not_each_batch(self) -> None:
        queue = make_queue(self.directory)
        for index in range(10):
            queue.append({"_id": index})

        async def slow(docs: list[Document]) -> None:
            await asyncio.sleep(0.15)

        started = time.monotonic()
        with (
            patch.object(mongo, "BATCH_SIZE", 1),
            patch.object(mongo, "CLOSE_TIMEOUT", 0.3),
            patch.object(queue.collection, "update_many", side_effect=slow),
            self.assertLogs("skypixel.storage.mongo", level="WARNING"),
        ):
            await queue.close()
        self.assertLess(time.monotonic() - started, 1)
        reopened = make_queue(self.directory)
        self.assertGreater(reopened.spool.count(), 0)


def _free_port() -> int:
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        return sock.getsockname()[1]


MONGOD: str | None = os.environ.get("SKYPIXEL_TEST_MONGOD")


@unittest.skipUnless(MONGOD, "Set SKYPIXEL_TEST_MONGOD to a mongod binary to run.")
class DisposableMongoTests(unittest.IsolatedAsyncioTestCase):
    """Lock a throwaway mongod the way a backup would, then unlock it.

    The server runs on a free local port with its own temporary data folder,
    and is killed afterwards.
    """

    def setUp(self) -> None:
        assert MONGOD is not None
        self.data: str = tempfile.mkdtemp(prefix="skypixel-mongod-")
        self.addCleanup(shutil.rmtree, self.data, ignore_errors=True)
        self.port: int = _free_port()
        self.server: subprocess.Popen[bytes] = subprocess.Popen(
            [
                MONGOD,
                "--dbpath",
                self.data,
                "--port",
                str(self.port),
                "--bind_ip",
                "127.0.0.1",
                "--wiredTigerCacheSizeGB",
                "0.25",
                "--quiet",
            ],
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
        )
        # Cleanups run even when the ping below fails. tearDown would not.
        self.addCleanup(self.server.wait)
        self.addCleanup(self.server.kill)
        self.uri: str = f"mongodb://127.0.0.1:{self.port}"
        self.admin: MongoClient[Document] = MongoClient(
            self.uri, serverSelectionTimeoutMS=20_000
        )
        self.addCleanup(self.admin.close)
        self.admin.admin.command("ping")
        self.directory: Path = Path(tempfile.mkdtemp(dir=support.TEST_STORAGE.name))

    async def test_a_locked_server_times_out_and_the_batch_replays(self) -> None:
        self.admin.admin.command("fsync", lock=True)
        client: AsyncMongoClient[Document] = AsyncMongoClient(self.uri)
        self.addAsyncCleanup(client.close)
        queue = make_queue(self.directory, client)
        for index in range(5):
            queue.append({"_id": index, "value": index})
        with patch.object(mongo, "WRITE_TIMEOUT", 2):
            started = time.monotonic()
            await asyncio.wait_for(queue.schedule_flush(), timeout=1)
            assert queue._sender is not None
            with self.assertLogs("skypixel.storage.mongo", level="ERROR"):
                await asyncio.wait_for(queue._sender, timeout=30)
            self.assertLess(time.monotonic() - started, 15)
        self.assertEqual(queue.spool.count(), 5)
        # A restart while locked keeps the batch on disk.
        with (
            patch.object(mongo, "CLOSE_TIMEOUT", 1),
            self.assertLogs("skypixel.storage.mongo", level="WARNING"),
        ):
            await queue.close()

        self.admin.admin.command("fsyncUnlock")
        restarted = make_queue(self.directory, client)
        restarted.append({"_id": 4, "value": 40})
        await restarted.flush()
        await restarted.flush()
        await restarted.close()
        stored = list(self.admin.test.items.find().sort("_id"))
        self.assertEqual(
            stored,
            [{"_id": i, "value": i} for i in range(4)] + [{"_id": 4, "value": 40}],
        )
