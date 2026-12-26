# pyright: reportPrivateUsage=false
import json
import tempfile
import unittest
from pathlib import Path
from unittest.mock import AsyncMock, MagicMock, patch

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
        collection = Collection(MagicMock(), "test", "items")
        with patch.object(collection.collection, "bulk_write", AsyncMock()) as write:
            await collection.update_many([{"_id": "item", "value": 1}])
        operation = write.call_args.args[0][0]
        self.assertEqual(operation._filter, {"_id": "item"})
        self.assertEqual(operation._doc, {"$set": {"value": 1}})
        self.assertTrue(operation._upsert)
        self.assertFalse(write.call_args.kwargs["ordered"])

    async def test_reads_stop_after_the_time_limit(self) -> None:
        collection = Collection(MagicMock(), "test", "items")
        with (
            patch.object(collection.collection, "find") as find,
            patch.object(collection.collection, "find_one", AsyncMock()) as find_one,
            patch.object(
                collection.collection, "count_documents", AsyncMock()
            ) as count,
        ):
            collection.find({})
            await collection.find_one({})
            await collection.count_documents({})
        self.assertEqual(find.call_args.kwargs["max_time_ms"], 30_000)
        self.assertEqual(find_one.call_args.kwargs["max_time_ms"], 30_000)
        self.assertEqual(count.call_args.kwargs["maxTimeMS"], 30_000)
