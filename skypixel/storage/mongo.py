import asyncio
import logging
import sqlite3
from collections.abc import Mapping
from contextlib import suppress
from pathlib import Path
from typing import Any, NotRequired, TypedDict

import bson
import pymongo
from bson.errors import InvalidDocument
from pymongo import AsyncMongoClient, UpdateOne
from pymongo.asynchronous.collection import AsyncCollection
from pymongo.asynchronous.cursor import AsyncCursor
from pymongo.asynchronous.database import AsyncDatabase
from pymongo.errors import BulkWriteError
from pymongo.results import BulkWriteResult

from skypixel.domain.types import Document
from skypixel.storage.spool import SpooledDoc, UploadSpool

logger: logging.Logger = logging.getLogger(__name__)
# Stop a read after 30 seconds. A slow search would otherwise keep running on
# the server after Discord gave up on the command.
QUERY_TIME_LIMIT_MS: int = 30_000
# Give up on one upload batch after a minute. A locked server (fsyncLock)
# holds a write without failing it, and the upload would wait forever. The
# timeout also reaches the server as maxTimeMS, so the abandoned write does
# not run later. The batch stays queued and the next upload sends it again.
WRITE_TIMEOUT: float = 60
# Shutdown should not wait a full minute on a server that is down. This limits
# the whole last upload, not each batch. Spooled documents stay on disk for the
# next start.
CLOSE_TIMEOUT: float = 10
BATCH_SIZE: int = 1000
# Write error codes that mean the server did not finish the write, not that
# the document is bad. A batch with one of these is kept and sent again.
TRANSIENT_WRITE_ERRORS: frozenset[int] = frozenset(
    {
        6,  # HostUnreachable
        7,  # HostNotFound
        50,  # MaxTimeMSExpired
        89,  # NetworkTimeout
        91,  # ShutdownInProgress
        112,  # WriteConflict
        189,  # PrimarySteppedDown
        262,  # ExceededTimeLimit
        371,  # UserWritesBlocked
        9001,  # SocketException
        10107,  # NotWritablePrimary
        11600,  # InterruptedAtShutdown
        11602,  # InterruptedDueToReplStateChange
        13435,  # NotPrimaryNoSecondaryOk
        13436,  # NotPrimaryOrSecondary
        14031,  # OutOfDiskSpace
    }
)


class WriteError(TypedDict):
    """The part of a MongoDB write error that this module reads."""

    index: int
    code: NotRequired[int]


def _encodable(doc: Document) -> bool:
    try:
        bson.encode(doc)
    except InvalidDocument, OverflowError, UnicodeEncodeError:
        return False
    return True


def _rejected(error: BulkWriteError) -> list[WriteError]:
    """Return the documents MongoDB refused for good, or raise to retry.

    The batch is unordered, so MongoDB wrote every document it did not reject.
    Retrying a refused document would only repeat the error forever, but a
    timeout or a shutdown says nothing about the document, so those batches
    are kept.
    """
    details: Mapping[str, Any] = error.details
    write_errors: list[WriteError] = details.get("writeErrors", [])
    if not write_errors or any(
        e.get("code") in TRANSIENT_WRITE_ERRORS for e in write_errors
    ):
        raise error
    return write_errors


def _log_rejected(
    collection_name: str, batch: list[Document], write_errors: list[WriteError]
) -> None:
    logger.error(
        "MongoDB rejected %s documents in %s: %s",
        len(write_errors),
        collection_name,
        [batch[e["index"]].get("_id") for e in write_errors[:10]],
    )


async def flush_queue(
    collection: Collection, queue: list[Document], timeout: float | None = None
) -> None:
    limit: float = WRITE_TIMEOUT if timeout is None else timeout
    while queue:
        batch = queue[:BATCH_SIZE]
        try:
            with pymongo.timeout(limit):
                await collection.update_many(batch)
        except InvalidDocument, OverflowError, UnicodeEncodeError:
            # PyMongo encodes on the client, so one document it cannot encode
            # (an int above 2^63, a lone surrogate) fails the whole batch before
            # anything is sent. Keeping the batch would block the queue forever,
            # so drop only the documents that cannot be encoded and go on.
            bad: list[int] = [i for i, doc in enumerate(batch) if not _encodable(doc)]
            if not bad:
                raise
            logger.error(
                "Dropped %s documents that MongoDB cannot encode from %s: %s",
                len(bad),
                getattr(collection, "collection_name", "a collection"),
                [batch[i].get("_id") for i in bad[:10]],
            )
            # The batch is still at the front of the queue, because append
            # only adds at the end.
            for i in reversed(bad):
                del queue[i]
            continue
        except BulkWriteError as error:
            _log_rejected(
                getattr(collection, "collection_name", "a collection"),
                batch,
                _rejected(error),
            )
        del queue[: len(batch)]


# One client per URI. Each client keeps its own connection pool and monitor
# threads, so the collections share one instead of opening four.
_clients: dict[str, AsyncMongoClient[Document]] = {}
_users: dict[str, int] = {}


def _acquire_client(uri: str) -> AsyncMongoClient[Document]:
    if uri not in _clients:
        _clients[uri] = AsyncMongoClient(uri, serverSelectionTimeoutMS=10000)
    _users[uri] = _users.get(uri, 0) + 1
    return _clients[uri]


async def _release_client(uri: str) -> None:
    _users[uri] -= 1
    if _users[uri] == 0:
        del _users[uri]
        await _clients.pop(uri).close()


class Collection:
    """Open the shared MongoDB connection when the collection is first used."""

    def __init__(self, uri: str, db: str, collection: str) -> None:
        self.uri: str = uri
        self.db_name: str = db
        self.collection_name: str = collection
        self._client: AsyncMongoClient[Document] | None = None
        self._closed: bool = False

    @property
    def client(self) -> AsyncMongoClient[Document]:
        if self._closed:
            raise RuntimeError("The database collection has shut down.")
        if self._client is None:
            if not self.uri:
                raise ValueError("Set SKYPIXEL_MONGODB_URI.")
            self._client = _acquire_client(self.uri)
        return self._client

    @property
    def db(self) -> AsyncDatabase[Document]:
        return self.client[self.db_name]

    @property
    def collection(self) -> AsyncCollection[Document]:
        return self.db[self.collection_name]

    # The methods below pass their arguments through to PyMongo, which types
    # them as Any too.
    def find(self, *args: Any, **kwargs: Any) -> AsyncCursor[Document]:  # noqa: ANN401
        kwargs.setdefault("max_time_ms", QUERY_TIME_LIMIT_MS)
        return self.collection.find(*args, **kwargs)

    async def find_one(self, *args: Any, **kwargs: Any) -> Document | None:  # noqa: ANN401
        kwargs.setdefault("max_time_ms", QUERY_TIME_LIMIT_MS)
        return await self.collection.find_one(*args, **kwargs)

    async def count_documents(self, *args: Any, **kwargs: Any) -> int:  # noqa: ANN401
        kwargs.setdefault("maxTimeMS", QUERY_TIME_LIMIT_MS)
        return await self.collection.count_documents(*args, **kwargs)

    async def bulk_write(self, *args: Any, **kwargs: Any) -> BulkWriteResult:  # noqa: ANN401
        return await self.collection.bulk_write(*args, **kwargs)

    async def update_many(self, docs: list[Document]) -> BulkWriteResult | None:
        if not docs:
            return None
        operations = [
            UpdateOne(
                {"_id": doc["_id"]},
                {"$set": {key: value for key, value in doc.items() if key != "_id"}},
                upsert=True,
            )
            for doc in docs
        ]
        return await self.bulk_write(operations, ordered=False)

    async def close(self) -> None:
        if self._closed:
            return
        self._closed = True
        client, self._client = self._client, None
        if client is not None:
            await _release_client(self.uri)
        logger.debug("Closed %s.%s", self.db_name, self.collection_name)

    async def search(
        self, query: Document, projection: Document | None = None, limit: int = 50
    ) -> list[Document]:
        if limit < 1:
            raise ValueError("The search limit must be positive.")
        return await self.find(query, projection=projection).to_list(length=limit)


def spool_path(storage_dir: Path, db: str, collection: str) -> Path:
    """Return where the upload queue for one collection keeps its spool."""
    return storage_dir / "upload-spool" / f"{db}.{collection}.db"


class UploadQueue:
    """Collect documents and upsert them into one collection in batches.

    With a spool path, schedule_flush() saves the documents to disk and
    uploads them in a background task, so a poll never waits on MongoDB and
    a restart does not lose documents MongoDB has not taken yet. If the disk
    save fails, the documents stay in memory and are uploaded from there.
    """

    # Documents held in memory between saves to the spool.
    max_docs: int = 50_000
    # Documents kept on disk while MongoDB is unavailable. The busiest hour
    # seen in November 2026 queued about 18,000 auction documents.
    max_spooled: int = 250_000

    def __init__(
        self, uri: str, db: str, collection: str, spool_path: Path | None = None
    ) -> None:
        self.docs: list[Document] = []
        self.collection: Collection = Collection(uri, db, collection)
        self.spool: UploadSpool | None = (
            UploadSpool(spool_path) if spool_path is not None else None
        )
        self.dropped: int = 0
        self._flush_lock: asyncio.Lock = asyncio.Lock()
        # Serializes spool file access, which also keeps its row count right.
        self._spool_lock: asyncio.Lock = asyncio.Lock()
        self._sender: asyncio.Task[None] | None = None
        self._failing: bool = False
        self._spool_failing: bool = False
        # True while a flush uploads self.docs directly. persist() must leave
        # the list alone then, because both remove documents by position.
        self._uploading_memory: bool = False
        self._closed: bool = False

    @property
    def name(self) -> str:
        return self.collection.collection_name

    def append(self, doc: Document) -> None:
        if self._closed:
            raise RuntimeError("The upload queue has shut down.")
        # Drop new documents rather than old ones. A flush in progress removes
        # its batch from the front of the list by position.
        if len(self.docs) >= self.max_docs:
            if not self.dropped:
                logger.warning(
                    "The %s upload queue is full. Dropping new documents.",
                    self.collection.collection_name,
                )
            self.dropped += 1
            return
        self.docs.append(doc)

    def _report_dropped(self) -> None:
        if self.dropped:
            logger.warning(
                "The %s upload queue dropped %s documents.", self.name, self.dropped
            )
            self.dropped = 0

    async def persist(self) -> bool:
        """Move the documents in memory to the spool file.

        Return False if they have to stay in memory for now, because the save
        failed or because a flush is uploading them from memory.

        Documents that BSON cannot encode are dropped here, since MongoDB
        could never take them either. Without a spool this does nothing.
        """
        spool = self.spool
        if spool is None or not self.docs:
            return True
        async with self._spool_lock:
            if self._uploading_memory:
                return False
            # append() only adds at the end, so the first len(docs) entries
            # are still these documents when the save finishes.
            docs: list[Document] = self.docs[:]
            encoded: list[bytes] = []
            bad: list[object] = []
            for doc in docs:
                try:
                    encoded.append(bson.encode(doc))
                except InvalidDocument, OverflowError, UnicodeEncodeError:
                    bad.append(doc.get("_id"))
            try:
                full: int = await asyncio.to_thread(
                    spool.add, encoded, self.max_spooled
                )
            except OSError, sqlite3.Error:
                # Log only the first failure, like the uploads do.
                if not self._spool_failing:
                    logger.exception(
                        "Cannot save %s uploads to disk. They stay in memory.",
                        self.name,
                    )
                self._spool_failing = True
                return False
            del self.docs[: len(docs)]
        if self._spool_failing:
            logger.info("Saving %s uploads to disk works again.", self.name)
            self._spool_failing = False
        if bad:
            logger.error(
                "Dropped %s documents that MongoDB cannot encode from %s: %s",
                len(bad),
                self.name,
                bad[:10],
            )
        if full:
            logger.warning(
                "The %s upload spool is full. Dropped %s new documents.",
                self.name,
                full,
            )
        return True

    async def _peek(self, spool: UploadSpool) -> list[SpooledDoc]:
        async with self._spool_lock:
            return await asyncio.to_thread(spool.peek, BATCH_SIZE)

    async def _remove(self, spool: UploadSpool, batch: list[SpooledDoc]) -> None:
        async with self._spool_lock:
            await asyncio.to_thread(spool.remove, [row.seq for row in batch])

    async def _send_spooled(self, spool: UploadSpool, timeout: float) -> None:
        """Upload the spool oldest first, deleting each batch once it is in."""
        while batch := await self._peek(spool):
            docs: list[Document] = [row.doc for row in batch]
            try:
                # PyMongo enforces the timeout itself. The asyncio limit is a
                # backstop in case a call ignores it.
                async with asyncio.timeout(timeout * 2):
                    with pymongo.timeout(timeout):
                        await self.collection.update_many(docs)
            except BulkWriteError as error:
                _log_rejected(self.name, docs, _rejected(error))
            await self._remove(spool, batch)

    async def _send_unsaved(self, spool: UploadSpool, timeout: float) -> None:
        """Upload when the disk save failed: the spool first, then memory."""
        try:
            # The spool holds older documents, so send it first. Otherwise an
            # old copy of a document could overwrite a newer one.
            await self._send_spooled(spool, timeout)
        except TimeoutError:
            # This is the upload giving up, not a disk error.
            raise
        except OSError, sqlite3.Error:
            logger.debug("Cannot use the %s spool.", self.name, exc_info=True)
        async with self._spool_lock:
            self._uploading_memory = True
        try:
            await flush_queue(self.collection, self.docs, timeout)
        finally:
            self._uploading_memory = False

    async def flush(self, timeout: float | None = None) -> None:
        """Save new documents, then upload everything queued. Raise on failure.

        Each batch gets timeout seconds, WRITE_TIMEOUT by default.
        """
        async with self._flush_lock:
            if self.spool is None:
                await flush_queue(self.collection, self.docs)
            else:
                limit: float = WRITE_TIMEOUT if timeout is None else timeout
                if await self.persist():
                    await self._send_spooled(self.spool, limit)
                else:
                    await self._send_unsaved(self.spool, limit)
            self._report_dropped()

    async def _flush_in_background(self) -> None:
        try:
            await self.flush()
        except asyncio.CancelledError:
            raise
        except Exception:
            # Log the first failure in full and the rest quietly, so an outage
            # does not post an error every poll.
            if not self._failing:
                logger.exception(
                    "Cannot upload to %s. The documents stay queued.", self.name
                )
            else:
                logger.debug("Still cannot upload to %s.", self.name, exc_info=True)
            self._failing = True
        else:
            if self._failing:
                logger.info("Uploads to %s work again.", self.name)
            self._failing = False

    async def schedule_flush(self) -> None:
        """Save new documents to disk, then upload in the background.

        Return once the save is done. The upload runs in its own task, so a
        slow or locked MongoDB server does not hold up the caller. If the save
        fails, the upload sends the documents from memory.
        """
        if self._closed:
            raise RuntimeError("The upload queue has shut down.")
        await self.persist()
        if self._sender is None or self._sender.done():
            self._sender = asyncio.create_task(
                self._flush_in_background(), name=f"upload-{self.name}"
            )

    async def close(self) -> None:
        if self._closed:
            return
        self._closed = True
        sender, self._sender = self._sender, None
        if sender is not None:
            sender.cancel()
            with suppress(asyncio.CancelledError):
                await sender
        try:
            if self.spool is None:
                async with self._flush_lock:
                    await flush_queue(self.collection, self.docs)
                return
            # The documents are safe once they are on disk. One short upload
            # try is enough, and the next start sends whatever is left.
            await self.persist()
            try:
                async with asyncio.timeout(CLOSE_TIMEOUT):
                    await self.flush(CLOSE_TIMEOUT)
            except Exception:
                if self.docs:
                    logger.exception(
                        "Lost %s documents for %s. Neither the disk nor MongoDB"
                        " took them before shutdown.",
                        len(self.docs),
                        self.name,
                    )
                    return
                logger.warning(
                    "Cannot upload to %s before shutdown. The documents stay in"
                    " %s for the next start.",
                    self.name,
                    self.spool.path,
                    exc_info=True,
                )
        finally:
            await self.collection.close()
