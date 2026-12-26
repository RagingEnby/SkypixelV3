import atexit
import os
import tempfile
from contextlib import AbstractContextManager
from itertools import chain, repeat
from pathlib import Path
from typing import TYPE_CHECKING
from unittest.mock import DEFAULT, AsyncMock, Mock, patch

if TYPE_CHECKING:
    from disnake.types.interactions import EditApplicationCommand

    from skypixel.clients.hypixel import SkyblockItem
    from skypixel.domain.nbt import NBTData
    from skypixel.domain.types import JSON
    from skypixel.storage.database import Alert, Database
    from skypixel.trackers.auctionhouse import Auction, Item

TEST_STORAGE = tempfile.TemporaryDirectory(prefix="skypixel-tests-")
atexit.register(TEST_STORAGE.cleanup)
os.environ["SKYPIXEL_STORAGE_DIR"] = TEST_STORAGE.name
os.environ["SKYPIXEL_BOT_TOKEN"] = "test-token"
os.environ["SKYPIXEL_MONGODB_URI"] = "mongodb://127.0.0.1:9"

ITEMS: list[SkyblockItem] = [
    {
        "id": "TEST_MEMENTO",
        "name": "Test Memento",
        "category": "MEMENTO",
        "material": "PAPER",
    },
    {
        "id": "TEST_HELMET",
        "name": "Test Helmet",
        "material": "LEATHER_HELMET",
        "category": "HELMET",
        "color": "1,2,3",
    },
]


from skypixel.clients import hypixel  # noqa: E402
from skypixel.services import Services  # noqa: E402
from skypixel.settings import Settings  # noqa: E402

SETTINGS = Settings.load()
hypixel.initialize(ITEMS)


def make_database() -> Database:
    """Return a state database in a new temporary directory."""
    from skypixel.storage.database import Database

    return Database(Path(tempfile.mkdtemp(dir=TEST_STORAGE.name)) / "skypixel.db")


def fail_next_save(
    database: Database, error: BaseException
) -> AbstractContextManager[Mock]:
    """Patch the database so the next save raises and later ones work."""
    return patch.object(
        database,
        "_save",
        wraps=database._save,  # pyright: ignore[reportPrivateUsage]
        side_effect=chain([error], repeat(DEFAULT)),
    )


def queued_alerts(database: Database) -> list[Alert]:
    """Return the alerts waiting in the outbox, oldest first."""
    pending = database._due_alerts(float("inf"))  # pyright: ignore[reportPrivateUsage]
    return [row.alert for row in pending]


def make_bot(**kwargs: object) -> Mock:
    """Return a mock bot with the test settings and an empty state database."""
    kwargs.setdefault("database", make_database())
    kwargs.setdefault("services", Services(SETTINGS))
    bot = Mock(settings=SETTINGS)
    bot.configure_mock(**kwargs)
    return bot


def make_inter(**kwargs: object) -> Mock:
    """Return a mock command interaction that has not been answered yet."""
    inter = Mock(
        send=AsyncMock(),
        response=Mock(
            is_done=Mock(return_value=False),
            send_message=AsyncMock(),
            defer=AsyncMock(),
        ),
    )
    inter.configure_mock(**kwargs)
    return inter


def make_auction(**fields: JSON) -> Auction:
    return {
        "uuid": "auction-uuid",
        "auctioneer": "a" * 32,
        "item_name": "Test Item",
        "starting_bid": 1_000,
        "bin": True,
        "tier": "EPIC",
        "end": 1_700_000_000_000,
        **fields,
    }


def make_item(
    extra: dict[str, NBTData] | None = None,
    color: int | None = None,
    **fields: NBTData,
) -> Item:
    tag: Item = {
        "ExtraAttributes": {"uuid": "item-uuid", "id": "TEST_HELMET", **(extra or {})}
    }
    if color is not None:
        tag["display"] = {"color": color}
    return {"tag": tag, **fields}


def error_title(inter: Mock) -> str:
    """Return the title of the private error sent to a make_inter() mock."""
    call = inter.response.send_message.call_args
    assert call.kwargs["ephemeral"]
    return call.kwargs["embed"].title


def command_schema() -> list[EditApplicationCommand]:
    import asyncio

    import disnake
    from disnake.ext import commands

    loop = asyncio.new_event_loop()
    bot = commands.InteractionBot(
        loop=loop,
        intents=disnake.Intents.none(),
        command_sync_flags=commands.CommandSyncFlags.none(),
    )
    try:
        from skypixel.commands.itemdb import ItemDBCog
        from skypixel.trackers.ranktracker import RankTrackerCog

        for cog_type in (ItemDBCog, RankTrackerCog):
            bot.add_cog(cog_type.__new__(cog_type))
        return sorted(
            (command.body.to_dict() for command in bot.slash_commands),
            key=lambda command: command["name"],
        )
    finally:
        loop.run_until_complete(bot.close())
        loop.close()
