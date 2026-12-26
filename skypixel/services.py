"""Shared clients that the cogs use, built once when the bot starts."""

import asyncio

from pymongo import AsyncMongoClient

from skypixel.clients import http, mojang
from skypixel.domain.types import Document
from skypixel.settings import Settings
from skypixel.storage.items import ItemRepository


class Services:
    """Hold the MongoDB client and own the lifecycle of the shared clients.

    The HTTP session, the Mojang player cache, and the item catalog still live
    in their modules, because many callers use the module functions. This
    object closes every client on shutdown.
    """

    def __init__(self, settings: Settings) -> None:
        # Each client keeps its own connection pool and monitor tasks, so every
        # collection shares this one. It connects on first use.
        self.mongo: AsyncMongoClient[Document] = AsyncMongoClient(
            settings.mongodb_uri, serverSelectionTimeoutMS=10000
        )
        self.item_db: ItemRepository = ItemRepository(self.mongo)
        self._closed: bool = False

    async def close(self) -> list[BaseException]:
        """Close every client and return the errors instead of raising them."""
        if self._closed:
            return []
        self._closed = True
        results = await asyncio.gather(
            self.mongo.close(),
            mojang.close(),
            http.close(),
            return_exceptions=True,
        )
        return [result for result in results if isinstance(result, BaseException)]
