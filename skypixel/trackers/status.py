import logging
import time
from typing import TYPE_CHECKING, cast

import disnake
from disnake.gateway import DiscordWebSocket

from skypixel import utils
from skypixel.clients import hypixel
from skypixel.trackers import ranktracker
from skypixel.trackers.base import PollingCog

if TYPE_CHECKING:
    from skypixel.app import SkypixelBot
    from skypixel.storage.mongo import Collection


logger: logging.Logger = logging.getLogger(__name__)


class StatusUpdaterCog(PollingCog):
    interval: float = 20
    rank_statuses: tuple[str, ...] = (
        "staff",
        "youtube",
        "pig_plus_plus_plus",
        "innit",
        "events",
        "mojang",
        "mcp",
    )
    item_count_statuses: tuple[str, ...] = (
        "CAKE_SOUL",
        "DUECES_BUILDER_CLAY",
        "POTATO_BASKET",
        "ANCIENT_ELEVATOR",
        "WIZARD_PORTAL_MEMENTO",
        "RACING_HELMET",
        "DCTR_SPACE_HELM",
    )

    # The item counts change slowly, so count each item twice an hour at most.
    count_ttl: int = 30 * 60

    def __init__(self, bot: SkypixelBot) -> None:
        super().__init__(bot)
        self.index: int = 0
        self._counts: dict[str, tuple[float, int]] = {}

    async def change_presence(self, text: str) -> None:
        # bot.ws is None between gateway connections. ws.open is False once
        # its socket has closed.
        # disnake types bot.ws as never None, so widen it here.
        ws: DiscordWebSocket | None = cast("DiscordWebSocket | None", self.bot.ws)
        if ws is None or not ws.open:
            logger.warning(
                "Skipping status update while the Discord gateway is reconnecting."
            )
            return
        logger.debug("Changing status to '%s'", text)
        try:
            await self.bot.change_presence(
                status=disnake.Status.online, activity=disnake.CustomActivity(name=text)
            )
        except (ConnectionResetError, disnake.ConnectionClosed) as exc:
            logger.warning(
                "Skipping status update while the Discord gateway is reconnecting: %s",
                exc,
            )

    async def _rank_status(self, rank: str) -> None:
        count: int | None = ranktracker.get_cached_rank_count(rank)
        if count is None:
            rank_counts: dict[str, int] = await ranktracker.get_rank_counts()
            # A rank with no players can be missing from the counts response.
            count = rank_counts.get(rank, 0)
            logger.debug("Updated the rank status using the counts endpoint.")
        await self._show_rank_count(rank, count)

    async def _show_rank_count(self, rank: str, count: int) -> None:
        await self.change_presence(
            f"Tracking {utils.commaize(count)} {ranktracker.format_rank(rank)} players"
        )

    async def _item_count(self, item_id: str) -> int:
        cached = self._counts.get(item_id)
        if cached and time.monotonic() - cached[0] < self.count_ttl:
            return cached[1]
        item_db: Collection | None = getattr(
            self.bot.get_cog("ItemDBCog"), "item_db", None
        )
        if item_db is None:
            return 0
        count = await item_db.count_documents({"itemId": item_id})
        self._counts[item_id] = (time.monotonic(), count)
        return count

    async def _item_count_status(self, item_id: str) -> None:
        try:
            name = hypixel.get_name(item_id)
        except (KeyError, ValueError):  # fmt: skip
            name = item_id
        count = await self._item_count(item_id)
        return await self.change_presence(
            f"Tracking {utils.commaize(count)} {name} items"
        )

    async def change_status(self) -> None:
        if self.index == 0:
            await self.change_presence(f"In {len(self.bot.guilds)} servers")
        elif self.index == 1:
            await self.change_presence("Made by @ragingenby")
        elif self.index < 2 + len(self.rank_statuses):
            await self._rank_status(self.rank_statuses[self.index - 2])
        else:
            await self._item_count_status(
                self.item_count_statuses[self.index - 2 - len(self.rank_statuses)]
            )

    async def poll(self) -> None:
        try:
            await self.change_status()
        finally:
            self.index = (self.index + 1) % (
                2 + len(self.rank_statuses) + len(self.item_count_statuses)
            )
