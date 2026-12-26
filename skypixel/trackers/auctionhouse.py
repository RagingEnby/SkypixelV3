import asyncio
import logging
import sqlite3
import time
from collections.abc import Awaitable, Callable, Mapping
from dataclasses import dataclass
from typing import TYPE_CHECKING, NotRequired, TypedDict

import disnake
from curl_cffi.requests.exceptions import RequestException

from skypixel import alerts, constants, embed_utils, formatting
from skypixel.clients import http, mojang
from skypixel.domain import colors
from skypixel.domain.nbt import ItemDecodeError, NBTData, decode_single
from skypixel.domain.types import JSON, Document
from skypixel.storage.database import Alert, TrackerState
from skypixel.storage.mongo import UploadQueue, spool_path
from skypixel.trackers import ranktracker
from skypixel.trackers.base import PollingCog

if TYPE_CHECKING:
    from skypixel.app import SkypixelBot


logger: logging.Logger = logging.getLogger(__name__)
ACTIVE_URL: str = "https://api.hypixel.net/v2/skyblock/auctions?page={}"
ENDED_URL: str = "https://api.hypixel.net/v2/skyblock/auctions_ended"
# How many milliseconds before the last snapshot a scan looks again. The API
# leaves many new auctions out of the snapshot made just after they were listed.
# They appear in the next one with a last_updated before the first snapshot.
SCAN_OVERLAP: int = 60_000

# One auction record as the auction API returns it.
type Auction = dict[str, JSON]
# The decoded NBT of an auction's item.
type Item = dict[str, NBTData]


class AuctionPage(TypedDict):
    """The parts of an auction API response that the scanners read."""

    lastUpdated: int
    auctions: list[Auction]
    totalPages: NotRequired[int]


async def finish_tasks[T](*tasks: Awaitable[T]) -> list[T]:
    results = await asyncio.gather(*tasks, return_exceptions=True)
    values: list[T] = []
    for result in results:
        if isinstance(result, BaseException):
            raise result
        values.append(result)
    return values


def validate_auctions(data: JSON) -> AuctionPage:
    if (
        not isinstance(data, dict)
        or not isinstance(last_updated := data.get("lastUpdated"), int)
        or not isinstance(auctions := data.get("auctions"), list)
    ):
        raise ValueError(
            "The auction API did not return a timestamp and auctions list."
        )
    if not all(isinstance(auction, dict) for auction in auctions):
        raise ValueError("Each auction must be a JSON object.")
    page: AuctionPage = {
        "lastUpdated": last_updated,
        "auctions": [auction for auction in auctions if isinstance(auction, dict)],
    }
    if "totalPages" in data:
        total_pages = data["totalPages"]
        if not isinstance(total_pages, int):
            raise ValueError("The auction API page count is not a number.")
        page["totalPages"] = total_pages
    return page


def as_number(value: JSON, key: str) -> int | float:
    if not isinstance(value, int | float):
        raise ValueError(f"The auction {key} is not a number.")
    return value


def auction_number(auction: Mapping[str, JSON], key: str) -> int | float:
    return as_number(auction[key], key)


def changed_at(auction: Mapping[str, JSON]) -> int | float:
    """Return when the auction last changed. The API sorts its pages by this."""
    return as_number(
        auction.get("last_updated", auction.get("start", 0)), "last_updated"
    )


def auction_text(auction: Mapping[str, JSON], key: str) -> str:
    value = auction[key]
    if not isinstance(value, str):
        raise ValueError(f"The auction {key} is not text.")
    return value


def compound(data: Mapping[str, NBTData], key: str) -> Item:
    """Return the NBT compound at key. A missing key raises KeyError."""
    value = data[key]
    if not isinstance(value, dict):
        raise ValueError(f"The item {key} is not a compound tag.")
    return value


def optional_compound(data: Mapping[str, NBTData], key: str) -> Item:
    """Return the NBT compound at key, or an empty one when the key is missing."""
    return compound(data, key) if key in data else {}


def extra_attributes(item: Item) -> Item:
    return optional_compound(optional_compound(item, "tag"), "ExtraAttributes")


def item_color(item: Item) -> int | None:
    color = optional_compound(optional_compound(item, "tag"), "display").get("color")
    if color is not None and not isinstance(color, int):
        raise ValueError("The item color is not a number.")
    return color


def item_text(data: Mapping[str, NBTData], key: str) -> str | None:
    """Return a text tag, or None when the tag is missing or empty."""
    value = data.get(key)
    if not value:
        return None
    if not isinstance(value, str):
        raise ValueError(f"The item {key} is not text.")
    return value


def item_timestamp(attributes: Mapping[str, NBTData]) -> int | None:
    value = attributes.get("timestamp")
    if not value:
        return None
    if not isinstance(value, str | int):
        raise ValueError("The item timestamp is not text or a number.")
    return formatting.normalize_timestamp(value)


def decode_items(auctions: list[Auction]) -> list[Item | None]:
    """Decode each auction's item, or return None for a malformed one."""
    items: list[Item | None] = []
    for auction in auctions:
        try:
            items.append(decode_single(auction["item_bytes"]))
        except (ItemDecodeError, KeyError):  # fmt: skip
            items.append(None)
    return items


async def get_active_auctions(page: int = 0) -> AuctionPage:
    return validate_auctions(await http.get_json(ACTIVE_URL.format(page)))


async def get_ended_auctions() -> AuctionPage:
    return validate_auctions(await http.get_json(ENDED_URL))


async def make_auction_embed(auction: Auction, item: Item) -> disnake.Embed:
    tag = optional_compound(item, "tag")
    color = item_color(item)
    tier = auction.get("tier", "COMMON")
    embed = disnake.Embed(
        url=constants.AUCTION_URL.format(auction["uuid"]),
        title=auction["item_name"],
        color=color & 0xFFFFFF
        if color is not None
        else constants.RARITY_COLORS.get(tier)
        if isinstance(tier, str)
        else None,
    )
    damage = item.get("Damage")
    embed.set_thumbnail(
        embed_utils.get_item_image(
            # The URL formats any id with str(), so convert it the same way.
            item_id=str(optional_compound(tag, "ExtraAttributes").get("id", "DIRT")),
            color=f"{color & 0xFFFFFF:06X}" if color is not None else None,
            durability=damage if isinstance(damage, int) else None,
        )
    )
    embed.set_footer(text="/viewauction " + auction_text(auction, "uuid"))
    embed.add_field(
        name="Price" if auction["bin"] else "Starting Bid",
        value=formatting.numerize(auction_number(auction, "starting_bid")),
        inline=True,
    )
    if not auction["bin"]:
        embed.add_field(
            name="Auction End",
            value=f"<t:{auction_number(auction, 'end') // 1000}:R>",
            inline=True,
        )
    uuid = auction["auctioneer"]
    try:
        name = (await mojang.get(auction_text(auction, "auctioneer"))).name
    except Exception:
        # The alert matters more than the seller's name. Show the UUID instead.
        logger.warning("Cannot find the name of auctioneer %s.", uuid, exc_info=True)
        name = uuid
    embed.set_author(
        name=name,
        icon_url=constants.MC_HEAD_IMAGE.format(uuid),
        url=constants.STATS_URL.format(uuid),
    )
    return embed


@dataclass(frozen=True)
class AuctionInfo:
    """The fields of an auction that the alert rules read."""

    auction: Auction
    item: Item
    extra_attributes: Item
    item_id: str | None
    timestamp: int | None
    hex_code: str | None
    exotic_type: colors.ExoticType | None
    edition: int | None
    accessory: bool

    @classmethod
    def read(cls, auction: Auction, item: Item) -> AuctionInfo:
        attributes = extra_attributes(item)
        item_id = attributes.get("id")
        color = item_color(item)
        hex_code = f"{color & 0xFFFFFF:06X}" if color is not None else None
        edition = attributes.get("edition", attributes.get("basket_edition"))
        if edition and not isinstance(edition, int):
            raise ValueError("The item edition is not a number.")
        categories = auction.get("categories", [])
        return cls(
            auction=auction,
            item=item,
            extra_attributes=attributes,
            item_id=item_id if isinstance(item_id, str) else None,
            timestamp=item_timestamp(attributes),
            hex_code=hex_code,
            exotic_type=colors.get_exotic_type(item_id, hex_code)
            if isinstance(item_id, str)
            and item_id
            and hex_code
            and not attributes.get("dye_item")
            else None,
            edition=edition if isinstance(edition, int) else None,
            accessory=auction.get("category") == "accessories"
            or (isinstance(categories, list) and "accessories" in categories),
        )


async def add_origin_tag(embed: disnake.Embed, info: AuctionInfo) -> None:
    embed.add_field(
        name="Origin Tag", value=info.extra_attributes["originTag"], inline=True
    )


async def add_reforge(embed: disnake.Embed, info: AuctionInfo) -> None:
    embed.add_field(
        name="Reforge", value=info.extra_attributes["modifier"], inline=True
    )


async def poi_author_name(uuid: str) -> str:
    """Return the seller's rank name, or their plain username if that fails.

    A failed rank lookup should not drop the auction alert.
    """
    try:
        return formatting.remove_color_codes(await ranktracker.get_rankname(uuid))
    except (
        RequestException,
        ValueError,
        mojang.PlayerNotFound,
        mojang.PlayerLookupError,
    ):
        logger.warning("Cannot load the rank name of %s. Using the username.", uuid)
    try:
        return (await mojang.get(uuid)).name
    except (
        RequestException,
        ValueError,
        mojang.PlayerNotFound,
        mojang.PlayerLookupError,
    ):
        logger.warning("Cannot load the username of %s. Using the UUID.", uuid)
    return uuid


async def show_rankname(embed: disnake.Embed, info: AuctionInfo) -> None:
    rankname: str = await poi_author_name(auction_text(info.auction, "auctioneer"))
    embed.set_author(
        name=rankname,
        icon_url=constants.MC_HEAD_IMAGE.format(info.auction["auctioneer"]),
    )


async def add_created_at(embed: disnake.Embed, info: AuctionInfo) -> None:
    embed.add_field(
        name="Created At",
        value=f"<t:{info.timestamp}>\n-# <t:{info.timestamp}:R>",
        inline=True,
    )


async def add_seymour_matches(embed: disnake.Embed, info: AuctionInfo) -> None:
    assert info.hex_code is not None
    embed.add_field(name="Hex Code", value=f"#{info.hex_code}", inline=True)
    assert info.item_id is not None
    armor_type = constants.SEYMOUR_IDS[info.item_id]
    top_5 = colors.get_top_5(armor_type, info.hex_code)
    embed.description = (
        "```\n" + "\n".join([f"{k}: {round(v, 2)}" for k, v in top_5.items()]) + "```"
    )


async def add_exotic_type(embed: disnake.Embed, info: AuctionInfo) -> None:
    assert info.exotic_type is not None
    embed.add_field(name="Hex Code", value=f"#{info.hex_code}")
    embed.add_field(
        name="Exotic Type",
        value=info.exotic_type.replace("_", " ").title(),
        inline=True,
    )


async def describe_cake_soul(embed: disnake.Embed, info: AuctionInfo) -> str:
    auction, item = info.auction, info.item
    damage = item.get("Damage")
    dye_data = constants.MINECRAFT_DYES.get(damage) if isinstance(damage, int) else None
    if dye_data:
        embed.title = dye_data["colorName"].title() + " Cake Soul"
        embed.color = dye_data["hex"]
    cake_owner = item_text(info.extra_attributes, "cake_owner") or "None"
    embed.add_field(
        name="Cake Owner",
        value=formatting.remove_color_codes(cake_owner),
        inline=True,
    )
    pings: list[str] = []
    if (
        auction["bin"]
        and auction_number(auction, "starting_bid") <= 7_500_000
        and dye_data
        and dye_data["colorName"] == "red"
    ):
        pings.append(f"<@&{constants.CHEAP_RED_SOUL_ROLE}>")
    if auction["bin"] and auction_number(auction, "starting_bid") <= 5_000_000:
        pings.append(f"<@&{constants.CHEAP_SOUL_ROLE}>")
    return " ".join(pings)


async def add_edition(embed: disnake.Embed, info: AuctionInfo) -> None:
    assert info.edition is not None
    embed.add_field(
        name="Edition", value=f"#{formatting.commaize(info.edition)}", inline=True
    )
    recipient_name = item_text(info.extra_attributes, "recipient_name")
    if recipient_name:
        embed.add_field(
            name="Recipient Name",
            value=formatting.esc_mrkdwn(formatting.remove_color_codes(recipient_name)),
            inline=True,
        )
    if info.timestamp:
        await add_created_at(embed, info)


def exotic_thread(info: AuctionInfo) -> tuple[int, int] | None:
    assert info.exotic_type is not None
    thread_id = constants.EXOTIC_AUCTIONS_THREADS.get(info.exotic_type)
    if not thread_id:
        return None
    return constants.EXOTIC_AUCTIONS_THREADS_PARENT, thread_id


@dataclass(frozen=True)
class Rule:
    """One auction alert: when it fires, where it goes, and what it adds.

    decorate changes the shared auction embed and may return the message
    text, such as role pings. thread returns an extra (parent channel, thread)
    destination for the same message.
    """

    name: str
    matches: Callable[[AuctionInfo], object]
    channel: int
    decorate: Callable[[disnake.Embed, AuctionInfo], Awaitable[str | None]]
    thread: Callable[[AuctionInfo], tuple[int, int] | None] | None = None


RULES: tuple[Rule, ...] = (
    Rule(
        "admin_spawned",
        lambda info: (
            info.extra_attributes.get("originTag") in constants.ADMIN_ORIGIN_TAGS
        ),
        constants.ADMIN_SPAWNED_ITEMS_CHANNEL,
        add_origin_tag,
    ),
    Rule(
        "og_reforge",
        lambda info: (
            not info.accessory
            and info.extra_attributes.get("modifier") in constants.OG_REFORGES
        ),
        constants.OG_REFORGES_CHANNEL,
        add_reforge,
    ),
    Rule(
        "semi_og_reforge",
        lambda info: (
            info.accessory and info.extra_attributes.get("modifier", "none") != "none"
        ),
        constants.SEMI_OG_REFORGES_CHANNEL,
        add_reforge,
    ),
    Rule(
        "poi",
        lambda info: info.auction["auctioneer"] in ranktracker.POI_UUIDS,
        constants.POI_AUCTIONS_CHANNEL,
        show_rankname,
    ),
    Rule(
        "old_item",
        lambda info: (
            info.timestamp
            and info.timestamp <= 1575910800
            and auction_number(info.auction, "starting_bid") <= 100_000_000
        ),
        constants.OLD_ITEM_AUCTIONS_CHANNEL,
        add_created_at,
    ),
    Rule(
        "seymour",
        lambda info: info.item_id in constants.SEYMOUR_IDS and info.hex_code,
        constants.SEYMOUR_AUCTIONS_CHANNEL,
        add_seymour_matches,
    ),
    Rule(
        "exotic",
        lambda info: info.exotic_type and info.hex_code,
        constants.EXOTIC_AUCTIONS_CHANNEL,
        add_exotic_type,
        thread=exotic_thread,
    ),
    Rule(
        "cake_soul",
        lambda info: info.item_id == "CAKE_SOUL",
        constants.CAKE_SOUL_AUCTIONS_CHANNEL,
        describe_cake_soul,
    ),
    Rule(
        "editioned",
        lambda info: info.edition and info.edition > 0,
        constants.EDITIONED_AUCTIONS_CHANNEL,
        add_edition,
    ),
)


async def build_alerts(rule: Rule, info: AuctionInfo) -> list[Alert]:
    embed = await make_auction_embed(info.auction, info.item)
    content = await rule.decorate(embed, info)
    result: list[Alert] = [alerts.make_alert(rule.channel, content, embed=embed)]
    thread = rule.thread(info) if rule.thread is not None else None
    if thread is not None:
        parent, thread_id = thread
        result.append(
            alerts.make_alert(parent, content, thread_id=thread_id, embed=embed)
        )
    return result


class AuctionTrackerCog(PollingCog):
    interval: float = 15
    max_cursor_age: int = 10 * 60

    def __init__(self, bot: SkypixelBot) -> None:
        super().__init__(bot)
        storage_dir = bot.settings.storage_dir
        self.active_uploads: UploadQueue = UploadQueue(
            bot.settings.mongodb_uri,
            "SkyBlock",
            "auctions",
            spool_path(storage_dir, "SkyBlock", "auctions"),
        )
        self.ended_uploads: UploadQueue = UploadQueue(
            bot.settings.mongodb_uri,
            "SkyBlock",
            "ended_auctions",
            spool_path(storage_dir, "SkyBlock", "ended_auctions"),
        )
        # Save the scan cursors so a quick restart picks up where it stopped.
        # After a long outage, start fresh instead of alerting on every
        # auction made while the bot was down.
        self.cursors: TrackerState[int] = TrackerState(bot.database, "auctions")
        fresh = time.time() * 1000 - self.max_cursor_age * 1000
        self.last_scanned_active: int = self._load_cursor("active", fresh)
        self.last_scanned_ended: int = self._load_cursor("ended", fresh)
        # The last_updated of each auction the active scan has recently handled,
        # by UUID. None until the first scan after a start, which has nothing to
        # compare with and so takes only what changed after the cursor.
        self._seen: dict[str, int | float] | None = None
        self._scan_semaphore: asyncio.Semaphore = asyncio.Semaphore(20)
        self._late_polls: dict[str, int] = {"active": 0, "ended": 0}

    def _load_cursor(self, name: str, fresh: float) -> int:
        cursor: object = self.cursors.get(name)
        return cursor if isinstance(cursor, int) and cursor >= fresh else 0

    async def save_cursors(self, alerts: list[Alert] | None = None) -> None:
        """Save the scan cursors, and in the same transaction any new alerts.

        The auction records go to disk first. The cursors skip auctions that
        were already scanned, so a crash in between would lose their records.
        """
        # Read the cursors before saving the records. The other scanner may
        # add records and move its cursor during the save.
        cursors: dict[str, int] = {
            "active": self.last_scanned_active,
            "ended": self.last_scanned_ended,
        }
        if alerts or cursors != self.cursors.to_dict():
            # A failed save keeps the records in memory. Go on anyway, because
            # a broken spool file must not stop the alerts.
            await finish_tasks(
                self.active_uploads.persist(), self.ended_uploads.persist()
            )
            await self.cursors.replace(cursors, alerts or [])

    def next_delay(self, scanner: str, last_updated: int, changed: bool) -> float:
        """Wait for the next API update, backing off while the API is late."""
        if changed:
            self._late_polls[scanner] = 0
        time_until_update = last_updated / 1000 + 60 - time.time()
        if time_until_update > 0:
            return time_until_update
        late_polls = self._late_polls[scanner]
        self._late_polls[scanner] = late_polls + 1
        return float(min(2**late_polls, 16))

    async def upload_queue(self) -> None:
        """Save the new records to disk and start uploading them.

        This does not wait for MongoDB, so a locked or slow server cannot stop
        the scans.
        """
        await finish_tasks(
            self.active_uploads.schedule_flush(), self.ended_uploads.schedule_flush()
        )

    def log_auction(self, auction: Auction, item: Item, ended: bool) -> None:
        # item_data is the decoded item_bytes, so storing both doubles the item.
        doc: Document = {
            key: value for key, value in auction.items() if key != "item_bytes"
        }
        doc["item_data"] = item
        if ended:
            doc["_id"] = doc.pop("auction_id")
            self.ended_uploads.append(doc)
        else:
            doc["_id"] = doc.pop("uuid")
            self.active_uploads.append(doc)

    async def on_auction(
        self, auction: Auction, item: Item, new: bool = True
    ) -> list[Alert]:
        self.log_auction(auction, item, ended=False)
        if not new:
            return []
        if not extra_attributes(item).get("uuid"):
            return []
        info = AuctionInfo.read(auction, item)
        tasks = [build_alerts(rule, info) for rule in RULES if rule.matches(info)]
        # One failed alert, such as a failed rank lookup, must not drop the
        # other alerts for the same auction.
        result: list[Alert] = []
        for outcome in await asyncio.gather(*tasks, return_exceptions=True):
            if isinstance(outcome, Exception):
                logger.error("Cannot process auction record.", exc_info=outcome)
            elif isinstance(outcome, BaseException):
                raise outcome
            else:
                result += outcome
        return result

    async def on_auction_end(self, auction: Auction, item: Item) -> None:
        self.log_auction(auction, item, ended=True)

    async def process_auction(
        self,
        auction: Auction,
        item: Item | None,
        *,
        ended: bool = False,
        new: bool = True,
    ) -> list[Alert]:
        if item is None:
            logger.warning(
                "Skipped malformed item data in auction %s.",
                auction.get("auction_id" if ended else "uuid"),
            )
            return []
        async with self._scan_semaphore:
            try:
                if ended:
                    await self.on_auction_end(auction, item)
                    return []
                return await self.on_auction(auction, item, new=new)
            except Exception:
                logger.exception("Cannot process auction record.")
                return []

    async def active_scanner(self) -> float:
        page_0 = await get_active_auctions()
        if not self.last_scanned_active:
            self.last_scanned_active = page_0["lastUpdated"]
        # A stale cached snapshot can be older than the cursor. Moving the
        # cursor back would make the next scan alert on the same auctions again.
        changed = page_0["lastUpdated"] > self.last_scanned_active
        if changed:
            seen = self._seen or {}
            cutoff = self.last_scanned_active
            if self._seen is not None:
                cutoff -= SCAN_OVERLAP
            pages = [page_0]
            page = page_0
            while (
                page["auctions"]
                and len(pages) < page_0.get("totalPages", 1)
                and min(map(changed_at, page["auctions"])) > cutoff
            ):
                page = await get_active_auctions(len(pages))
                if page["lastUpdated"] != page_0["lastUpdated"]:
                    raise ValueError("The auction API changed snapshots between pages.")
                pages.append(page)
            decoded_pages: list[tuple[list[Auction], list[Item | None]]] = []
            for page in pages:
                auctions = [
                    a
                    for a in page["auctions"]
                    if changed_at(a) >= cutoff
                    and seen.get(str(a.get("uuid"))) != changed_at(a)
                ]
                logger.debug("got %s auctions", len(auctions))
                # One thread call per page. The NBT parser holds the GIL, so
                # more threads would not decode faster.
                items = await asyncio.to_thread(decode_items, auctions)
                decoded_pages.append((auctions, items))
            new_alerts: list[Alert] = []
            for auctions, items in decoded_pages:
                results = await finish_tasks(
                    *[
                        self.process_auction(
                            a,
                            item,
                            new=str(a.get("uuid")) not in seen
                            and as_number(a.get("start", 0), "start") >= cutoff,
                        )
                        for a, item in zip(auctions, items, strict=True)
                    ]
                )
                new_alerts += [alert for result in results for alert in result]
            # Save the alerts with the cursor that skips their auctions. If the
            # save fails, the cursor stays put and the next scan finds them again.
            scanned = self.last_scanned_active
            self.last_scanned_active = page_0["lastUpdated"]
            try:
                await self.save_cursors(new_alerts)
            except BaseException:
                self.last_scanned_active = scanned
                raise
            self._remember(pages)
            logger.debug("processed auctions")
        elif self._seen is None and page_0["lastUpdated"] == self.last_scanned_active:
            # The first scan after a start found the snapshot that the next scan
            # continues from.
            self._remember([page_0])
        return self.next_delay("active", self.last_scanned_active, changed)

    def _remember(self, pages: list[AuctionPage]) -> None:
        """Keep the auctions that the next scan will look at again.

        This adds to the earlier ones instead of replacing them, in case a
        snapshot leaves out an auction that was listed before.
        """
        oldest = pages[0]["lastUpdated"] - SCAN_OVERLAP
        listed = {
            str(a.get("uuid")): changed_at(a)
            for page in pages
            for a in page["auctions"]
        }
        self._seen = {
            uuid: changed
            for uuid, changed in ((self._seen or {}) | listed).items()
            if changed >= oldest
        }

    async def ended_scanner(self) -> float:
        data = await get_ended_auctions()
        if not self.last_scanned_ended:
            self.last_scanned_ended = data["lastUpdated"]
        # Never move the cursor back to an older, stale snapshot.
        changed = data["lastUpdated"] > self.last_scanned_ended
        if changed:
            auctions = [
                a
                for a in data["auctions"]
                if as_number(a.get("timestamp", 0), "timestamp")
                >= self.last_scanned_ended
            ]
            logger.debug("got %s ended auctions", len(auctions))
            items = await asyncio.to_thread(decode_items, auctions)
            await finish_tasks(
                *(
                    self.process_auction(a, item, ended=True)
                    for a, item in zip(auctions, items, strict=True)
                )
            )
            self.last_scanned_ended = data["lastUpdated"]
            logger.debug("processed ended auctions")
        return self.next_delay("ended", self.last_scanned_ended, changed)

    async def poll(self) -> float:
        delays = await asyncio.gather(
            self.active_scanner(), self.ended_scanner(), return_exceptions=True
        )
        try:
            await self.upload_queue()
        except Exception:
            # The queues handle disk and MongoDB errors themselves. The records
            # stay queued and the next poll tries again.
            logger.exception("Cannot queue auction records for upload.")
        try:
            await self.save_cursors()
        except OSError, sqlite3.Error:
            logger.exception("Cannot save the auction scan cursors.")
        for delay in delays:
            if isinstance(delay, BaseException):
                raise delay
        return min(delay for delay in delays if not isinstance(delay, BaseException))

    async def close_resources(self) -> None:
        await finish_tasks(self.active_uploads.close(), self.ended_uploads.close())
