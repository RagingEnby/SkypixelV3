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
from pymongo.errors import BulkWriteError

from skypixel.domain.types import Document
from skypixel.storage.spool import UploadSpool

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


def _log_rejected(
    collection_name: str, batch: list[Document], error: BulkWriteError
) -> None:
    """Log the documents MongoDB refused for good, or raise to retry.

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
    logger.error(
        "MongoDB rejected %s documents in %s: %s",
        len(write_errors),
        collection_name,
        [batch[e["index"]].get("_id") for e in write_errors[:10]],
    )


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
            self._client = _acquire_client(self.uri)
        return self._client

    @property
    def collection(self) -> AsyncCollection[Document]:
        return self.client[self.db_name][self.collection_name]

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

    async def update_many(self, docs: list[Document]) -> None:
        operations = [
            UpdateOne(
                {"_id": doc["_id"]},
                {"$set": {key: value for key, value in doc.items() if key != "_id"}},
                upsert=True,
            )
            for doc in docs
        ]
        await self.collection.bulk_write(operations, ordered=False)

    async def close(self) -> None:
        if self._closed:
            return
        self._closed = True
        client, self._client = self._client, None
        if client is not None:
            await _release_client(self.uri)
        logger.debug("Closed %s.%s", self.db_name, self.collection_name)


def spool_path(storage_dir: Path, db: str, collection: str) -> Path:
    """Return where the upload queue for one collection keeps its spool."""
    return storage_dir / "upload-spool" / f"{db}.{collection}.db"


class UploadQueue:
    """Collect documents and upsert them into one collection in batches.

    schedule_flush() saves the documents to disk and uploads them in a
    background task, so a poll never waits on MongoDB and a restart does not
    lose documents MongoDB has not taken yet. If the disk save fails, the
    documents stay in memory and are uploaded from there.
    """

    # Documents held in memory between saves to the spool.
    max_docs: int = 50_000
    # Documents kept on disk while MongoDB is unavailable. The busiest hour
    # seen in November 2026 queued about 18,000 auction documents.
    max_spooled: int = 250_000

    def __init__(self, uri: str, db: str, collection: str, spool_path: Path) -> None:
        self.docs: list[Document] = []
        self.collection: Collection = Collection(uri, db, collection)
        self.spool: UploadSpool = UploadSpool(spool_path)
        self.dropped: int = 0
        self._flush_lock: asyncio.Lock = asyncio.Lock()
        # Keeps persist() and an upload from memory from removing documents
        # from self.docs at the same time. Both remove them by position.
        self._docs_lock: asyncio.Lock = asyncio.Lock()
        self._uploading_memory: bool = False
        # The last spool row that MongoDB took but a full disk kept in the file,
        # or 0. Sending such a row again could overwrite a newer copy.
        self._undeleted_seq: int = 0
        self._sender: asyncio.Task[None] | None = None
        self._failing: bool = False
        self._spool_failing: bool = False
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
                    "The %s upload queue is full. Dropping new documents.", self.name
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

    def _encode_docs(self) -> list[bytes]:
        """Encode the documents in memory and drop those that BSON cannot hold.

        MongoDB could never take them either (an int above 2^63, a lone
        surrogate), and one of them would fail its whole batch forever.
        """
        good: list[Document] = []
        encoded: list[bytes] = []
        bad: list[object] = []
        for doc in self.docs:
            try:
                encoded.append(bson.encode(doc))
                good.append(doc)
            except InvalidDocument, OverflowError, UnicodeEncodeError:
                bad.append(doc.get("_id"))
        self.docs[:] = good
        if bad:
            logger.error(
                "Dropped %s documents that MongoDB cannot encode from %s: %s",
                len(bad),
                self.name,
                bad[:10],
            )
        return encoded

    async def persist(self) -> bool:
        """Move the documents in memory to the spool file.

        Return False if they have to stay in memory for now, because the save
        failed or because a flush is uploading them from memory.
        """
        if not self.docs:
            return True
        async with self._docs_lock:
            if self._uploading_memory:
                return False
            encoded = self._encode_docs()
            try:
                full: int = await asyncio.to_thread(
                    self.spool.add, encoded, self.max_spooled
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
            # append() only adds at the end, so these are still the same ones.
            del self.docs[: len(encoded)]
        if self._spool_failing:
            logger.info("Saving %s uploads to disk works again.", self.name)
            self._spool_failing = False
        if full:
            logger.warning(
                "The %s upload spool is full. Dropped %s new documents.",
                self.name,
                full,
            )
        return True

    async def _upload(self, batch: list[Document]) -> None:
        """Send one batch. Return once MongoDB has taken or refused it."""
        try:
            # pymongo.timeout does not stop a stalled DNS lookup, so the asyncio
            # limit is a backstop.
            async with asyncio.timeout(WRITE_TIMEOUT * 2):
                with pymongo.timeout(WRITE_TIMEOUT):
                    await self.collection.update_many(batch)
        except BulkWriteError as error:
            _log_rejected(self.name, batch, error)

    async def _send_spooled(self) -> None:
        """Upload the spool oldest first, deleting each batch once it is in."""
        while batch := await asyncio.to_thread(
            self.spool.peek, BATCH_SIZE, self._undeleted_seq
        ):
            await self._upload([row.doc for row in batch])
            self._undeleted_seq = batch[-1].seq
            try:
                await asyncio.to_thread(self.spool.remove, self._undeleted_seq)
                self._undeleted_seq = 0
            except OSError, sqlite3.Error:
                # The next batch that is deleted takes these rows with it.
                logger.debug(
                    "Cannot delete uploaded rows from the %s spool.",
                    self.name,
                    exc_info=True,
                )

    async def _send_unsaved(self) -> None:
        """Upload when the disk save failed: the spool first, then memory."""
        try:
            # The spool holds older documents, so send it first. Otherwise an
            # old copy of a document could overwrite a newer one.
            await self._send_spooled()
        except TimeoutError:
            # This is the upload giving up, not a disk error.
            raise
        except OSError, sqlite3.Error:
            logger.debug("Cannot use the %s spool.", self.name, exc_info=True)
        async with self._docs_lock:
            self._uploading_memory = True
        try:
            while batch := self.docs[:BATCH_SIZE]:
                await self._upload(batch)
                del self.docs[: len(batch)]
        finally:
            self._uploading_memory = False

    async def flush(self) -> None:
        """Save new documents, then upload everything queued. Raise on failure."""
        async with self._flush_lock:
            if await self.persist():
                await self._send_spooled()
            else:
                await self._send_unsaved()
            self._report_dropped()

    async def _flush_in_background(self) -> None:
        try:
            await self.flush()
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
            # The documents are safe once they are on disk. One short upload
            # try is enough, and the next start sends whatever is left.
            await self.persist()
            try:
                # The PyMongo limit also reaches the server, and it caps the
                # longer one for each batch.
                async with asyncio.timeout(CLOSE_TIMEOUT):
                    with pymongo.timeout(CLOSE_TIMEOUT):
                        await self.flush()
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
