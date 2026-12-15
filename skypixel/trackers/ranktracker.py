import asyncio
import logging
import time
from collections import Counter
from collections.abc import Awaitable, Mapping
from typing import TYPE_CHECKING, TypedDict, TypeGuard

import disnake
from curl_cffi.requests.exceptions import HTTPError, RequestException
from disnake.ext import commands

from skypixel import alerts, constants, delivery, embed_utils, formatting, subscriptions
from skypixel.clients import http, mojang
from skypixel.clients.shared import SharedRequests
from skypixel.commands.rank_views import RankListView
from skypixel.domain.types import JSON, SpecialRank
from skypixel.storage.database import MISSING, Alert, TrackerState
from skypixel.trackers.base import PollingCog

if TYPE_CHECKING:
    from skypixel.app import SkypixelBot


class RankPlayer(TypedDict):
    """One player in a rank list from the rank API."""

    id: str
    name: str


class PlayerRank(TypedDict):
    """The rank and name of one player, keyed by UUID in ranks.json."""

    rank: str
    name: str


class WatchedPlayer(TypedDict, total=False):
    rankname: str | None
    name: str
    added_by: int


# Entries saved before the watchlist recorded who added a player are the rank
# name itself.
type WatchEntry = str | WatchedPlayer
type RankLists = dict[str, list[RankPlayer]]

logger: logging.Logger = logging.getLogger(__name__)

URL: str = http.API_URL + "/hypixel/ranks"
RANK_URL: str = URL + "/{}"
COUNTS_URL: str = RANK_URL.format("counts")
RAW_URL: str = RANK_URL.format("raw")
RANKNAME_URL: str = http.API_URL + "/hypixel/rank/{}"
# Keep this below the rank tracker's poll interval so every poll refetches.
RANK_LIST_CACHE_TTL_SECONDS: int = 180
# The bot status only shows a count, so it accepts lists up to two polls old
# instead of calling the counts endpoint between polls.
RANK_STATUS_MAX_AGE_SECONDS: int = 600
RANK_LIST_CACHE: RankLists | None = None
RANK_LIST_CACHE_TIME: float = 0.0
RANK_LIST_CACHE_LOCK: asyncio.Lock = asyncio.Lock()
RANK_LIST_GENERATION: int = 0
POI_UUIDS: set[str] = set()
WATCH_LIST_LIMIT: int = 25


def _is_player_list(players: JSON) -> TypeGuard[list[RankPlayer]]:
    return isinstance(players, list) and not any(
        not isinstance(player, dict)
        or not isinstance(player.get("id"), str)
        or not isinstance(player.get("name"), str)
        for player in players
    )


def _is_rank_lists(data: JSON) -> TypeGuard[RankLists]:
    return (
        isinstance(data, dict)
        and bool(data)
        and all(_is_player_list(players) for players in data.values())
    )


def watched_rankname(entry: WatchEntry) -> str | None:
    """Return the rank name stored for a watched player.

    Entries saved before the watchlist recorded who added a player are the
    rank name itself.
    """
    return entry.get("rankname") if isinstance(entry, dict) else entry


def _fresh_rank_lists(
    max_age: float = RANK_LIST_CACHE_TTL_SECONDS,
) -> RankLists | None:
    if time.monotonic() - RANK_LIST_CACHE_TIME >= max_age:
        return None
    return RANK_LIST_CACHE


def invalidate_rank_lists() -> None:
    """Refetch the player lists on the next read, even during a fetch."""
    global RANK_LIST_CACHE, RANK_LIST_GENERATION
    # Tests patch these names, so they keep their uppercase spelling.
    RANK_LIST_CACHE = None  # pyright: ignore[reportConstantRedefinition]
    RANK_LIST_GENERATION += 1  # pyright: ignore[reportConstantRedefinition]


_rankname_inflight: SharedRequests[str] = SharedRequests("rankname")


async def get_rankname(identifier: str) -> str:
    """Share one lookup between callers that ask for the same player at once.

    Hypixel answers a second lookup of the same player within a short window
    with a 429, which the API passes on.
    """
    if not mojang.is_valid_identifier(identifier):
        raise mojang.PlayerNotFound(identifier)
    return await _rankname_inflight.run(
        mojang.normalize_identifier(identifier), lambda: _fetch_rankname(identifier)
    )


async def _fetch_rankname(identifier: str) -> str:
    response = await http.get(RANKNAME_URL.format(identifier))
    if response.status_code == 404:
        raise mojang.PlayerNotFound(identifier)
    response.raise_for_status()
    data = http.read_json(response)
    rankname = data.get("rankname") if isinstance(data, dict) else None
    if not isinstance(rankname, str):
        raise ValueError("The rank API did not return a rank name.")
    return rankname


async def get_rank_counts() -> dict[str, int]:
    data = await http.get_json(COUNTS_URL)
    if not isinstance(data, dict) or not all(
        isinstance(count, int) for count in data.values()
    ):
        raise ValueError("The rank API did not return rank counts.")
    counts = {rank: count for rank, count in data.items() if isinstance(count, int)}
    logger.debug("rank counts: %s", counts)
    return dict(sorted(counts.items(), key=lambda item: item[1], reverse=True))


def get_cached_rank_count(rank: str) -> int | None:
    rank_lists: RankLists | None = _fresh_rank_lists(RANK_STATUS_MAX_AGE_SECONDS)
    if rank_lists is None:
        return None
    return len(rank_lists.get(rank, []))


async def get_rank_list(rank: SpecialRank) -> list[RankPlayer]:
    players = await http.get_json(RANK_URL.format(rank))
    if not _is_player_list(players):
        raise ValueError("The rank API did not return a player list.")
    return players


async def edit_stat_channels(bot: SkypixelBot, rank_data: RankLists) -> None:
    rank_channels = subscriptions.current().rank
    rank_data = rank_data.copy()
    rank_data["special"] = [
        player
        for key, players in rank_data.items()
        if key not in rank_channels
        for player in players
    ]
    tasks: list[Awaitable[disnake.TextChannel | None]] = []
    for rank, channels in rank_channels.items():
        players = rank_data.get(rank, [])
        for channel_id in channels:
            channel = bot.get_channel(channel_id)
            name = f"{rank}-{len(players)}"
            # Rank lists may hold threads, and an archived thread is not cached.
            # Only text channels can be stat channels, so skip the rest quietly
            # instead of logging an error on every poll.
            if not isinstance(channel, disnake.TextChannel):
                continue
            if channel.name.startswith(f"{rank}-") and channel.name != name:
                logger.info("renaming #%s (%s) to %s", channel.name, channel.id, name)
                tasks.append(channel.edit(name=name))
    results = await asyncio.gather(*tasks, return_exceptions=True)
    for result in results:
        if isinstance(result, Exception):
            logger.error("Cannot rename a rank channel.", exc_info=result)


async def get_rank_lists() -> RankLists:
    global RANK_LIST_CACHE, RANK_LIST_CACHE_TIME
    async with RANK_LIST_CACHE_LOCK:
        rank_lists = _fresh_rank_lists()
        if rank_lists is None:
            generation = RANK_LIST_GENERATION
            fetched = await http.get_json(
                URL, retry_statuses=http.RETRY_STATUSES - {429}
            )
            if not _is_rank_lists(fetched):
                raise ValueError("The rank API did not return player lists.")
            rank_lists = RANK_LIST_CACHE = fetched  # pyright: ignore[reportConstantRedefinition]
            RANK_LIST_CACHE_TIME = (  # pyright: ignore[reportConstantRedefinition]
                time.monotonic()
                if generation == RANK_LIST_GENERATION
                else float("-inf")
            )
        data = {
            rank: [player.copy() for player in players]
            for rank, players in rank_lists.items()
        }
        POI_UUIDS.clear()
        POI_UUIDS.update(
            player["id"] for players in data.values() for player in players
        )
    return data


def _is_uuid_lists(data: JSON) -> TypeGuard[dict[str, list[str]]]:
    return (
        isinstance(data, dict)
        and bool(data)
        and all(
            isinstance(uuids, list) and all(isinstance(uuid, str) for uuid in uuids)
            for uuids in data.values()
        )
    )


async def get_raw_rank_lists() -> dict[str, list[str]]:
    data = await http.get_json(RAW_URL)
    if not _is_uuid_lists(data):
        raise ValueError("The raw rank API did not return UUID lists.")
    POI_UUIDS.clear()
    POI_UUIDS.update(uuid for uuids in data.values() for uuid in uuids)
    return data


async def get_player_ranks() -> dict[str, PlayerRank]:
    data = await get_rank_lists()
    return {
        player["id"]: {"rank": rank, "name": player["name"]}
        for rank, players in data.items()
        for player in players
    }


def send(rank: str, embed: disnake.Embed, ping: bool = True) -> list[Alert]:
    rank_channels = subscriptions.current().rank
    if rank not in rank_channels:
        rank = "special"
    return alerts.broadcast(rank_channels[rank], embed=embed, ping=ping)


def shrunken_ranks(
    before: Mapping[str, PlayerRank], after: Mapping[str, PlayerRank]
) -> list[str]:
    """Return ranks with at least five players that lost more than half."""
    old_counts = Counter(player["rank"] for player in before.values())
    new_counts = Counter(player["rank"] for player in after.values())
    return sorted(
        rank
        for rank, count in old_counts.items()
        if count >= 5 and new_counts[rank] < count / 2
    )


def format_rank(rank: str) -> str:
    if rank.lower() == "staff":
        return "[ዞ]"
    return "[" + rank.replace("_plus", "+").replace("_", " ").upper() + "]"


def make_embed(uuid: str, name: str, rank: str, title: str) -> disnake.Embed:
    embed = embed_utils.add_footer(
        disnake.Embed(
            title=title,
            color=constants.RANK_COLORS.get(rank, constants.DEFAULT_EMBED_COLOR),
        )
    )
    return embed.set_author(
        name=f"{format_rank(rank)} {name}",
        icon_url=constants.MC_HEAD_IMAGE.format(uuid),
    )


class RankTrackerCog(PollingCog):
    interval: float = 240
    confirm_polls: int = 3

    def __init__(self, bot: SkypixelBot) -> None:
        super().__init__(bot)
        self.data: TrackerState[PlayerRank] = TrackerState(bot.database, "ranks")
        self.watch_list: TrackerState[WatchEntry] = TrackerState(
            bot.database, "rankwatchlist"
        )
        if stored := self.data.to_dict():
            POI_UUIDS.update(stored)
        else:
            logger.warning("The saved rank lists are empty.")
        self.shrunken_polls: int = 0
        self.shrunken_changes: frozenset[tuple[str, str, str | None]] | None = None

    async def update_stat_channels(
        self, player_ranks: Mapping[str, PlayerRank]
    ) -> None:
        ranks: RankLists = {}
        for uuid, player in player_ranks.items():
            ranks.setdefault(player["rank"], []).append(
                {"id": uuid, "name": player["name"]}
            )
        await edit_stat_channels(self.bot, ranks)

    def on_rank_add(self, uuid: str, name: str, rank: str) -> list[Alert]:
        embed = make_embed(
            uuid,
            name,
            rank,
            f"{formatting.esc_mrkdwn(name)} now has {format_rank(rank)} rank!",
        )
        logger.info("rank tracker alert: %s", embed.title)
        return send(rank, embed)

    def on_rank_change(
        self, uuid: str, name: str, before: str, after: str
    ) -> list[Alert]:
        """Send one alert to every channel that follows the old or the new rank."""
        embed = make_embed(
            uuid,
            name,
            after,
            f"{formatting.esc_mrkdwn(name)} went from {format_rank(before)} "
            f"to {format_rank(after)} rank!",
        )
        logger.info("rank tracker alert: %s", embed.title)
        rank_channels = subscriptions.current().rank
        channels: dict[int, str] = {}
        for rank in (before, after):
            key = rank if rank in rank_channels else "special"
            channels.update(rank_channels[key])
        return alerts.broadcast(channels, embed=embed)

    def on_rank_remove(self, uuid: str, name: str, rank: str) -> list[Alert]:
        embed = make_embed(
            uuid,
            name,
            rank,
            f"{formatting.esc_mrkdwn(name)} has lost {format_rank(rank)} rank",
        )
        logger.info("rank tracker alert: %s", embed.title)
        return send(rank, embed)

    def on_name_change(
        self, uuid: str, before: str, after: str, rank: str
    ) -> list[Alert]:
        embed = make_embed(
            uuid,
            after,
            rank,
            f"{formatting.esc_mrkdwn(before)} changed their IGN to {formatting.esc_mrkdwn(after)}",
        )
        logger.info("rank tracker alert: %s", embed.title)
        return send(rank, embed, ping=False)

    async def do_watchlist(self) -> None:
        for uuid, entry in list(self.watch_list.items()):
            last_rankname = watched_rankname(entry)
            try:
                rankname = await get_rankname(uuid)
                logger.info("rank watchlist: %s -> %s", last_rankname, rankname)
                # /ranks unwatch or watch may have changed the entry during the
                # lookup. Write only if it is still the entry read above.
                if last_rankname is None:
                    await self.watch_list.set_and_save(
                        uuid,
                        {**entry, "rankname": rankname}
                        if isinstance(entry, dict)
                        else rankname,
                        expected=entry,
                    )
                    continue
                if rankname != last_rankname:
                    invalidate_rank_lists()
                    await self.watch_list.remove_and_save(uuid, expected=entry)
            except HTTPError as error:
                # curl_cffi leaves HTTPError.response untyped, so read it with getattr.
                response: object = getattr(error, "response", None)
                status_code: object = getattr(response, "status_code", None)
                if status_code == 429:
                    logger.warning(
                        "The rank API rate limit stopped the watchlist scan."
                    )
                    return
                logger.exception("Cannot update player %s in the rank watchlist.", uuid)
            except mojang.PlayerNotFound:
                # The rank API has no record of this player yet. This is not
                # an error, so it should not log a traceback on every poll.
                logger.warning("The rank API does not know watched player %s.", uuid)
            except (RequestException, KeyError, ValueError):  # fmt: skip
                logger.exception("Cannot update player %s in the rank watchlist.", uuid)

    @commands.slash_command(
        name="ranks",
        description="Various utilities relating to Special Hypixel ranks!",
        install_types=disnake.ApplicationInstallTypes.all(),
        contexts=disnake.InteractionContextTypes.all(),
    )
    async def ranks(self, inter: disnake.AppCmdInter[disnake.Client]) -> None:
        await inter.response.defer()

    @ranks.sub_command(
        name="update", description="Update a player's rank in my database"
    )
    async def update(
        self, inter: disnake.AppCmdInter[disnake.Client], player: str
    ) -> None:
        """
        Parameters
        ----------
        player: A Minecraft username or UUID
        """
        try:
            rankname = await get_rankname(player)
            invalidate_rank_lists()
        except mojang.PlayerNotFound:
            if not mojang.is_valid_identifier(player):
                return await delivery.send_error(
                    inter, "Invalid player!", "Enter a Minecraft username or UUID."
                )
            return await delivery.send_error(
                inter,
                "Player not found!",
                f"No player named [{player}](https://namemc.com/search?q={player.lower()}) was found. Please check your spelling and try again.",
            )
        unformatted = formatting.remove_color_codes(rankname)
        embed = embed_utils.add_footer(
            disnake.Embed(
                description=f"Successfully updated `{unformatted}`",
                color=constants.COLOR_CODES["a"],
            )
        )
        embed.set_image(url=embed_utils.to_mc_text(rankname))
        return await inter.send(embed=embed)

    @ranks.sub_command(
        name="watch", description="Check a player for rank changes more often"
    )
    async def watch(
        self, inter: disnake.AppCmdInter[disnake.Client], player: str
    ) -> None:
        """
        Parameters
        ----------
        player: A Minecraft username or UUID
        """
        try:
            player_obj = await mojang.get(player)
        except mojang.PlayerNotFound:
            return await delivery.send_error(
                inter,
                "Player not found!",
                f"I couldn't find the player `{player.replace('`', '')}`!",
            )
        if player_obj.id in self.watch_list:
            return await delivery.send_error(
                inter,
                "Already Watching!",
                f"`{player_obj.name}` is already in the watchlist.",
            )
        # The limit and presence are checked under the save lock, so two watch
        # commands at once cannot both take the last slot or overwrite each
        # other's entry.
        added: bool = await self.watch_list.set_and_save(
            player_obj.id,
            {"rankname": None, "name": player_obj.name, "added_by": inter.author.id},
            expected=MISSING,
            max_size=WATCH_LIST_LIMIT,
        )
        if not added and player_obj.id in self.watch_list:
            return await delivery.send_error(
                inter,
                "Already Watching!",
                f"`{player_obj.name}` is already in the watchlist.",
            )
        if not added:
            return await delivery.send_error(
                inter,
                "Watchlist Full!",
                f"The watchlist can hold {WATCH_LIST_LIMIT} players. "
                "Wait for a watched player's rank to change, "
                "or remove one with /ranks unwatch.",
            )
        await inter.send(
            embed=embed_utils.add_footer(
                disnake.Embed(
                    title="Added To Watchlist",
                    description=f"Now tracking `{player_obj.name}` for rank changes!",
                    color=constants.DEFAULT_EMBED_COLOR,
                )
            )
        )

    @ranks.sub_command(
        name="unwatch", description="Remove a player you added from the watchlist"
    )
    async def unwatch(
        self, inter: disnake.AppCmdInter[disnake.Client], player: str
    ) -> None:
        """
        Parameters
        ----------
        player: A Minecraft username or UUID
        """
        try:
            player_obj = await mojang.get(player)
        except mojang.PlayerNotFound:
            return await delivery.send_error(
                inter,
                "Player not found!",
                f"I couldn't find the player `{player.replace('`', '')}`!",
            )
        if player_obj.id not in self.watch_list:
            return await delivery.send_error(
                inter, "Not Watching!", f"`{player_obj.name}` is not in the watchlist."
            )
        entry = self.watch_list[player_obj.id]
        added_by = entry.get("added_by") if isinstance(entry, dict) else None
        if added_by != inter.author.id and not await self.bot.is_owner(inter.author):
            return await delivery.send_error(
                inter,
                "Not Your Player!",
                "Only the user who added this player can remove them.",
            )
        if not await self.watch_list.remove_and_save(player_obj.id, expected=entry):
            return await delivery.send_error(
                inter,
                "Watchlist Changed!",
                "This entry changed while you were removing it. Check /ranks watchlist and try again.",
            )
        await inter.send(
            embed=embed_utils.add_footer(
                disnake.Embed(
                    title="Removed From Watchlist",
                    description=f"No longer tracking `{player_obj.name}`.",
                    color=constants.DEFAULT_EMBED_COLOR,
                )
            )
        )

    @ranks.sub_command(name="watchlist", description="Show the watched players")
    async def show_watchlist(self, inter: disnake.AppCmdInter[disnake.Client]) -> None:
        lines: list[str] = []
        for uuid, entry in self.watch_list.items():
            if isinstance(entry, dict):
                lines.append(
                    f"`{entry.get('name', uuid)}` added by <@{entry.get('added_by')}>"
                )
            else:
                lines.append(f"`{uuid}`")
        await inter.send(
            embed=embed_utils.add_footer(
                disnake.Embed(
                    title=f"Watchlist ({len(lines)}/{WATCH_LIST_LIMIT})",
                    description="\n".join(lines) or "Nobody is being watched.",
                    color=constants.DEFAULT_EMBED_COLOR,
                )
            )
        )

    @ranks.sub_command(
        name="counts", description="Get the number of players with each rank"
    )
    async def counts(self, inter: disnake.AppCmdInter[disnake.Client]) -> None:
        counts = await get_rank_counts()
        counts.pop("normal", None)
        embed = embed_utils.add_footer(
            disnake.Embed(
                title="Rank Counts",
                description="\n".join(
                    [
                        f"**{format_rank(rank)}:** `{formatting.commaize(count)}`"
                        for rank, count in counts.items()
                    ]
                ),
                color=constants.DEFAULT_EMBED_COLOR,
            )
        )
        return await inter.send(embed=embed)

    @ranks.sub_command(
        name="list", description="Get a list of players with a specific rank"
    )
    async def list(
        self, inter: disnake.AppCmdInter[disnake.Client], rank: SpecialRank
    ) -> None:
        """
        Parameters
        ----------
        rank: The rank to list
        """
        rank_list = await get_rank_list(rank)
        rank_list.sort(key=lambda player: player["name"].lower())
        color = constants.RANK_COLORS.get(rank, constants.DEFAULT_EMBED_COLOR)
        embeds = [
            disnake.Embed(
                title=f"{format_rank(rank)} Ranks! ({len(rank_list)})",
                description="",
                color=color,
            )
        ]
        index = 0
        for i, player in enumerate(rank_list):
            cur = embeds[index]
            desc = cur.description or ""
            if len(desc) >= 1000:
                index += 1
                embeds.append(
                    disnake.Embed(
                        title=f"{format_rank(rank)} Ranks! ({len(rank_list)})",
                        description="",
                        color=color,
                    )
                )
                cur = embeds[index]
                desc = cur.description or ""
            desc += formatting.esc_mrkdwn(player["name"]) + (
                ", " if i < len(rank_list) - 1 else ""
            )
            cur.description = desc
        if len(embeds) == 1:
            return await inter.send(embed=embed_utils.add_footer(embeds[0]))
        view = RankListView(embeds, inter)
        await inter.send(embed=view.embeds[view.page], view=view)

    async def _get_raw_player_ranks(
        self,
    ) -> dict[str, PlayerRank] | None:
        existing: dict[str, PlayerRank] = self.data.to_dict()
        if not existing:
            return None
        raw_lists: dict[str, list[str]] = await get_raw_rank_lists()
        new_uuids: list[str] = [
            uuid
            for uuids in raw_lists.values()
            for uuid in uuids
            if uuid not in existing
        ]
        names: dict[str, str] = {}
        if new_uuids:
            try:
                players: dict[str, mojang.MojangPlayer] = await mojang.bulk(new_uuids)
            except (RequestException, ValueError, mojang.PlayerLookupError):  # fmt: skip
                logger.warning(
                    "Cannot resolve %s new ranked players during the raw rank fallback.",
                    len(new_uuids),
                )
            else:
                names = {uuid: player.name for uuid, player in players.items()}
        player_ranks: dict[str, PlayerRank] = {}
        skipped: int = 0
        for rank, uuids in raw_lists.items():
            for uuid in uuids:
                old_data: PlayerRank | None = existing.get(uuid)
                name: str | None = (
                    old_data["name"] if old_data is not None else names.get(uuid)
                )
                if name is None:
                    skipped += 1
                    continue
                player_ranks[uuid] = {"rank": rank, "name": name}
        logger.warning(
            "The rank list API returned 429. Used raw rank UUIDs; name changes are paused until it recovers%s.",
            f" ({skipped} new player lookups deferred)" if skipped else "",
        )
        return player_ranks

    async def poll(self) -> None:
        await self.do_watchlist()
        try:
            player_ranks = await get_player_ranks()
        except HTTPError as error:
            if error.response is None or error.response.status_code != 429:  # pyright: ignore[reportUnknownMemberType]
                raise
            fallback = await self._get_raw_player_ranks()
            if fallback is None:
                raise
            player_ranks = fallback
        if not self.data.to_dict():
            await self.data.replace(player_ranks)
            await self.update_stat_channels(player_ranks)
            logger.info("Saved the first rank lists without alerts.")
            return
        if shrunken := shrunken_ranks(self.data.to_dict(), player_ranks):
            new_ranks = {uuid: player["rank"] for uuid, player in player_ranks.items()}
            changes = frozenset(
                (uuid, old["rank"], new_ranks.get(uuid))
                for uuid, old in self.data.items()
                if old["rank"] != new_ranks.get(uuid)
            )
            self.shrunken_polls = (
                self.shrunken_polls + 1 if changes == self.shrunken_changes else 1
            )
            self.shrunken_changes = changes
            if self.shrunken_polls < self.confirm_polls:
                # A partial API response would announce mass rank removals.
                # Refetch and require the same result before trusting it.
                logger.error(
                    "Rank lists shrank by more than half for %s. Check %s of %s.",
                    ", ".join(shrunken),
                    self.shrunken_polls,
                    self.confirm_polls,
                )
                invalidate_rank_lists()
                # The fetch already replaced POI_UUIDS with the partial lists.
                # Keep watching the saved players until the result is confirmed.
                POI_UUIDS.update(self.data.data)
                return
        self.shrunken_polls = 0
        self.shrunken_changes = None
        alerts: list[Alert] = []
        for uuid, data in player_ranks.items():
            old_data = self.data.get(uuid)
            if not old_data:
                alerts += self.on_rank_add(uuid, data["name"], data["rank"])
                continue
            if old_data["rank"] != data["rank"]:
                alerts += self.on_rank_change(
                    uuid, data["name"], old_data["rank"], data["rank"]
                )
            if old_data["name"] != data["name"]:
                alerts += self.on_name_change(
                    uuid, old_data["name"], data["name"], data["rank"]
                )
        for uuid, data in self.data.data.items():
            if uuid not in player_ranks:
                alerts += self.on_rank_remove(uuid, data["name"], data["rank"])
        # Most polls find no change. Skip the write for those.
        if player_ranks != self.data.to_dict():
            await self.data.replace(player_ranks, alerts)
        await self.update_stat_channels(player_ranks)
