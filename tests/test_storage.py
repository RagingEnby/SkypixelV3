# pyright: reportPrivateUsage=false
import asyncio
import json
import tempfile
import threading
import unittest
from pathlib import Path
from unittest.mock import AsyncMock, Mock, patch

from skypixel.storage import json_store as storage
from skypixel.storage.json_store import StorageError
from skypixel.storage.mongo import Collection


class JsonFileTests(unittest.IsolatedAsyncioTestCase):
    """The item catalog cache is still a JSON file."""

    def setUp(self) -> None:
        self.directory: tempfile.TemporaryDirectory[str] = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.path: Path = Path(self.directory.name) / "items.json"

    async def test_save_and_reload(self) -> None:
        await storage.write_json(self.path, {"value": 1})
        self.assertEqual(storage.read_json(self.path), {"value": 1})
        self.assertEqual(storage.read_json(self.path.with_name("missing.json")), {})

    async def test_save_keeps_the_existing_file_mode(self) -> None:
        self.path.write_text("{}")
        self.path.chmod(0o640)
        await storage.write_json(self.path, {"value": 1})
        self.assertEqual(self.path.stat().st_mode & 0o777, 0o640)

    async def test_failed_replace_preserves_original_file(self) -> None:
        self.path.write_text('{"old": 1}')
        with patch(
            "skypixel.storage.json_store.os.replace",
            side_effect=OSError("disk failure"),
        ):
            with self.assertRaises(OSError):
                await storage.write_json(self.path, {"new": 2})
        self.assertEqual(json.loads(self.path.read_text()), {"old": 1})
        self.assertEqual(list(self.path.parent.iterdir()), [self.path])

    async def test_cancelled_write_finishes_before_the_caller_sees_the_cancel(
        self,
    ) -> None:
        started = asyncio.Event()
        release = threading.Event()
        loop = asyncio.get_running_loop()
        original = storage._write_atomic

        def write(path: Path, content: str) -> None:
            loop.call_soon_threadsafe(started.set)
            if not release.wait(timeout=2):
                raise TimeoutError("The test did not release the write.")
            original(path, content)

        with patch.object(storage, "_write_atomic", side_effect=write):
            task = asyncio.create_task(storage.write_json(self.path, {"value": 1}))
            await asyncio.wait_for(started.wait(), timeout=1)
            task.cancel()
            await asyncio.sleep(0)
            self.assertFalse(task.done())
            release.set()
            with self.assertRaises(asyncio.CancelledError):
                await task
        self.assertEqual(storage.read_json(self.path), {"value": 1})

    async def test_corrupt_file_is_not_silently_discarded(self) -> None:
        self.path.write_text('{"unfinished":')
        with self.assertRaises(StorageError):
            storage.read_json(self.path)
        self.assertEqual(self.path.read_text(), '{"unfinished":')

    async def test_non_object_file_is_rejected(self) -> None:
        self.path.write_text("[]")
        with self.assertRaises(StorageError):
            storage.read_json(self.path)


class MongoStorageTests(unittest.IsolatedAsyncioTestCase):
    async def test_update_many_upserts_without_an_order(self) -> None:
        collection = Collection("mongodb://localhost", "test", "items")
        write = AsyncMock()
        with patch.object(Collection, "collection", Mock(bulk_write=write)):
            await collection.update_many([{"_id": "item", "value": 1}])
        operation = write.call_args.args[0][0]
        self.assertEqual(operation._filter, {"_id": "item"})
        self.assertEqual(operation._doc, {"$set": {"value": 1}})
        self.assertTrue(operation._upsert)
        self.assertFalse(write.call_args.kwargs["ordered"])

    async def test_close_is_idempotent(self) -> None:
        client = Mock(close=AsyncMock())
        with patch("skypixel.storage.mongo.AsyncMongoClient", return_value=client):
            collection = Collection("mongodb://localhost", "test", "items")
            _ = collection.client
            await collection.close()
            await collection.close()
        client.close.assert_awaited_once()
        with self.assertRaises(RuntimeError):
            _ = collection.client

    async def test_reads_stop_after_the_time_limit(self) -> None:
        collection = Collection("mongodb://localhost", "test", "items")
        inner = Mock(count_documents=AsyncMock(), find=Mock())
        with patch.object(Collection, "collection", inner):
            collection.find({})
            await collection.count_documents({})
        self.assertEqual(inner.find.call_args.kwargs["max_time_ms"], 30_000)
        self.assertEqual(inner.count_documents.await_args.kwargs["maxTimeMS"], 30_000)

    async def test_collections_share_one_client_until_the_last_one_closes(self) -> None:
        client = Mock(close=AsyncMock())
        with patch(
            "skypixel.storage.mongo.AsyncMongoClient", return_value=client
        ) as factory:
            first = Collection("mongodb://localhost", "test", "one")
            second = Collection("mongodb://localhost", "test", "two")
            self.assertIs(first.client, second.client)
            factory.assert_called_once()
            await first.close()
            client.close.assert_not_awaited()
            await second.close()
        client.close.assert_awaited_once()
