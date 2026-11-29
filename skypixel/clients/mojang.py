import re
import time
from datetime import UTC, datetime, timedelta
from typing import ClassVar, Self, TypedDict

from skypixel import constants
from skypixel.clients import http
from skypixel.clients.shared import SharedRequests
from skypixel.domain.types import JSON, JSONInput

PLAYER_URL: str = http.API_URL + "/mojang/player/{}"
PLAYERS_URL: str = http.API_URL + "/mojang/players"
BULK_LIMIT: int = 1000
NAME_PATTERN: re.Pattern[str] = re.compile(r"[A-Za-z0-9_]{1,16}")
UUID_PATTERN: re.Pattern[str] = re.compile(r"[0-9a-f]{32}")


def normalize_identifier(identifier: str) -> str:
    return identifier.replace("-", "").lower()


def is_valid_identifier(identifier: str) -> bool:
    """Accept a Minecraft username or a UUID with or without dashes."""
    return bool(
        NAME_PATTERN.fullmatch(identifier)
        or UUID_PATTERN.fullmatch(normalize_identifier(identifier))
    )


class Cache:
    TTL: ClassVar[timedelta] = timedelta(minutes=30)
    MAX_ENTRIES: ClassVar[int] = 2048
    CACHE: ClassVar[dict[str, MojangPlayer]] = {}

    @staticmethod
    def expired(player: MojangPlayer) -> bool:
        # last_updated comes from the API and can be older than the TTL, so the
        # cache measures age from when this process stored the player.
        return time.monotonic() - player.cached_at >= Cache.TTL.total_seconds()

    @staticmethod
    def cleanup() -> None:
        for key, player in list(Cache.CACHE.items()):
            if Cache.expired(player):
                del Cache.CACHE[key]

    @staticmethod
    def cache_player(player: MojangPlayer) -> None:
        # get() drops expired entries when it reads them. Scan the whole cache
        # only when it is full, not on every insert.
        if len(Cache.CACHE) >= Cache.MAX_ENTRIES:
            Cache.cleanup()
        uuid = normalize_identifier(player.id)
        previous = Cache.CACHE.get(uuid)
        if previous is not None and Cache.CACHE.get(previous.name.lower()) is previous:
            Cache.CACHE.pop(previous.name.lower())
        Cache.CACHE.pop(uuid, None)
        Cache.CACHE[uuid] = player
        Cache.CACHE[player.name.lower()] = player
        while len(Cache.CACHE) > Cache.MAX_ENTRIES:
            Cache.CACHE.pop(next(iter(Cache.CACHE)))

    @staticmethod
    def get(key: str) -> MojangPlayer | None:
        key = normalize_identifier(key)
        player = Cache.CACHE.get(key)
        if player is not None and Cache.expired(player):
            Cache.CACHE.pop(key)
            return None
        return player


class PlayerNotFound(KeyError):
    pass


class PlayerLookupError(RuntimeError):
    pass


class RawMojangPlayerDict(TypedDict):
    id: str
    name: str


class MojangPlayerDict(RawMojangPlayerDict):
    lastUpdated: int


class MojangPlayer:
    def __init__(
        self, name: str, uuid: str, last_updated: datetime | None = None
    ) -> None:
        self.name: str = name
        self.id: str = uuid
        self.last_updated: datetime = (last_updated or datetime.now(UTC)).astimezone(
            UTC
        )
        self.cached_at: float = time.monotonic()
        Cache.cache_player(self)

    @property
    def avatar(self) -> str:
        return constants.MC_HEAD_IMAGE.format(self.id)

    def to_dict(self) -> MojangPlayerDict:
        return {
            "id": self.id,
            "name": self.name,
            "lastUpdated": int(self.last_updated.timestamp()),
        }

    @classmethod
    def from_dict(cls, data: JSONInput) -> Self:
        if not isinstance(data, dict):
            raise ValueError("Expected a player object.")
        uuid = data.get("id", data.get("uuid"))
        name = data.get("name", data.get("username"))
        if (
            not isinstance(uuid, str)
            or not isinstance(name, str)
            or not uuid
            or not name
        ):
            raise ValueError("The player object needs an id and a name.")
        updated = data.get("lastUpdated")
        if not updated:
            last_updated = datetime.now(UTC)
        elif isinstance(updated, int | float):
            last_updated = datetime.fromtimestamp(updated, UTC)
        else:
            # datetime.fromtimestamp raises the same error type for these.
            raise TypeError("lastUpdated must be a number.")
        return cls(uuid=uuid, name=name, last_updated=last_updated)


_inflight: SharedRequests[MojangPlayer] = SharedRequests("player")


async def close() -> None:
    await _inflight.close()


async def _fetch(identifier: str) -> MojangPlayer:
    response = await http.get(PLAYER_URL.format(identifier))
    if response.status_code == 404:
        raise PlayerNotFound(identifier)
    response.raise_for_status()
    try:
        return MojangPlayer.from_dict(http.read_json(response))
    except (ValueError, TypeError, OverflowError, OSError) as error:
        # The API answered, but not with a player. That is an API fault, so do
        # not tell the user that the player does not exist.
        raise PlayerLookupError(
            f"The player API returned an unreadable answer for {identifier}."
        ) from error


async def get(identifier: str) -> MojangPlayer:
    if not is_valid_identifier(identifier):
        raise PlayerNotFound(identifier)
    if cached := Cache.get(identifier):
        return cached
    return await _inflight.run(
        normalize_identifier(identifier), lambda: _fetch(identifier)
    )


async def bulk(identifiers: list[str]) -> dict[str, MojangPlayer]:
    players: dict[str, MojangPlayer] = {}
    missing: dict[str, None] = {}
    for key in dict.fromkeys(map(normalize_identifier, identifiers)):
        if cached := Cache.get(key):
            players[key] = cached
        elif is_valid_identifier(key):
            # One invalid identifier makes the API reject the whole request.
            missing[key] = None
    keys: list[str] = list(missing)
    for start in range(0, len(keys), BULK_LIMIT):
        response = await http.post(PLAYERS_URL, json=keys[start : start + BULK_LIMIT])
        response.raise_for_status()
        data: JSON = http.read_json(response)
        raw_players = data.get("players") if isinstance(data, dict) else None
        if not isinstance(raw_players, list):
            raise ValueError("The player API did not return a players list.")
        for raw in raw_players:
            try:
                player = MojangPlayer.from_dict(raw)
            except (ValueError, TypeError, OverflowError, OSError) as error:
                raise PlayerLookupError(
                    "The player API returned an unreadable player in a bulk answer."
                ) from error
            for key in (normalize_identifier(player.id), player.name.lower()):
                if key in missing:
                    players[key] = player
    return {
        identifier
        if normalize_identifier(identifier) == normalize_identifier(player.id)
        else identifier.lower(): player
        for identifier in identifiers
        if (player := players.get(normalize_identifier(identifier))) is not None
    }
