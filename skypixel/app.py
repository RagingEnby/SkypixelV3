import asyncio
import fcntl
import logging
import os
import signal
from collections.abc import Generator
from contextlib import contextmanager, suppress
from pathlib import Path
from types import ModuleType
from typing import Any, Protocol, runtime_checkable

import disnake
from disnake.ext import commands

from skypixel import checks, constants, subscriptions
from skypixel.commands import owner
from skypixel.commands.guild import GuildCog
from skypixel.commands.itemdb import ItemDBCog
from skypixel.commands.logger import LoggerCog
from skypixel.log_setup import configure_logging
from skypixel.services import Services
from skypixel.settings import ConfigurationError, Settings
from skypixel.storage.database import Database
from skypixel.storage.notifications import Outbox
from skypixel.trackers.alphatracker import AlphaTrackerCog
from skypixel.trackers.auctionhouse import AuctionTrackerCog
from skypixel.trackers.firesaletracker import FireSaleTrackerCog
from skypixel.trackers.jobtracker import JobTrackerCog
from skypixel.trackers.motdtracker import MotdTrackerCog
from skypixel.trackers.ranktracker import RankTrackerCog
from skypixel.trackers.status import StatusUpdaterCog
from skypixel.trackers.versiontracker import VersionTrackerCog
from skypixel.trackers.zonetracker import ZoneTrackerCog

# Optional host-local error reporting hook. The module is gitignored and only
# exists on the deploy host.
error_inbox_client: ModuleType | None
try:
    from skypixel import (
        error_inbox_client,  # pyright: ignore[reportAttributeAccessIssue, reportUnknownVariableType]
    )
except ImportError:
    error_inbox_client = None

logger: logging.Logger = logging.getLogger(__name__)
PROJECT_ROOT: Path = Path(__file__).resolve().parents[1]
# The Go bot locks the same file name (internal/storagelock).
STORAGE_LOCK_FILE: str = "skypixel.lock"


class StorageInUseError(Exception):
    """Another bot process holds the lock on the storage folder."""

    def __init__(self, storage_dir: Path) -> None:
        super().__init__(
            "Another Skypixel bot is already using the storage folder "
            f"{storage_dir}. Stop it before you start this one."
        )
        self.storage_dir: Path = storage_dir


@contextmanager
def lock_storage(storage_dir: Path) -> Generator[None]:
    """Hold an exclusive lock on the storage folder for the with block.

    The Go bot takes the same flock, so only one bot, Go or Python, can use a
    storage folder at a time. The folder is made if it does not exist. Raises
    StorageInUseError at once if another process holds the lock.
    """
    storage_dir.mkdir(parents=True, exist_ok=True)
    descriptor = os.open(storage_dir / STORAGE_LOCK_FILE, os.O_RDWR | os.O_CREAT, 0o644)
    try:
        try:
            fcntl.flock(descriptor, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError as error:
            raise StorageInUseError(storage_dir) from error
        yield
    finally:
        # Closing the file releases the lock. The file stays for the next start.
        os.close(descriptor)


@runtime_checkable
class ClosableCog(Protocol):
    """A cog with resources, such as a database client, to release on shutdown."""

    async def close(self) -> None: ...


class SkypixelBot(commands.InteractionBot):
    # disnake takes the other options as **options: Any, so these match it.
    def __init__(
        self,
        settings: Settings,
        services: Services | None = None,
        **kwargs: Any,  # noqa: ANN401
    ) -> None:
        self.settings: Settings = settings
        self.services: Services = services or Services(settings)
        intents = disnake.Intents.default()
        intents.members = True
        kwargs.setdefault("chunk_guilds_at_startup", False)
        super().__init__(intents=intents, owner_id=constants.OWNER_ID, **kwargs)
        self._close_lock: asyncio.Lock = asyncio.Lock()
        self._resources_closed: bool = False
        # Imports the old JSON state files the first time the database is made.
        self.database: Database = Database(
            settings.storage_dir / "skypixel.db", legacy_dir=settings.storage_dir
        )
        self.notifications: Outbox = Outbox(self, self.database)
        self._notification_task: asyncio.Task[None] | None = None
        self._subscriptions_checked: bool = False

    async def close(self) -> None:
        async with self._close_lock:
            if self._resources_closed:
                return
            self._resources_closed = True
            try:
                results = await asyncio.gather(
                    *(
                        cog.close()
                        for cog in self.cogs.values()
                        if isinstance(cog, ClosableCog)
                    ),
                    return_exceptions=True,
                )
                for result in results:
                    if isinstance(result, BaseException):
                        logger.error("A cog failed to close.", exc_info=result)
                if self._notification_task is not None:
                    self._notification_task.cancel()
                    with suppress(asyncio.CancelledError):
                        await self._notification_task
                for error in await self.services.close():
                    logger.error("A client failed to close.", exc_info=error)
            finally:
                await super().close()
            logger.info("The bot has shut down.")

    async def on_error(
        self, event_method: str, *args: object, **kwargs: object
    ) -> None:
        # disnake prints unhandled event errors to stderr. Logging them lets the
        # log file and the error inbox see them.
        logger.exception("The %s event failed.", event_method)

    async def on_ready(self) -> None:
        logger.info("Logged in as %s.", self.user)
        if not self._resources_closed and (
            self._notification_task is None or self._notification_task.done()
        ):
            self._notification_task = asyncio.create_task(
                self.notifications.run(), name="skypixel-notifications"
            )
        if not self._subscriptions_checked:
            self._subscriptions_checked = True
            subscriptions.check_channels(self)


def load_cogs() -> list[type[commands.Cog]]:
    return [
        AlphaTrackerCog,
        AuctionTrackerCog,
        FireSaleTrackerCog,
        GuildCog,
        ItemDBCog,
        LoggerCog,
        MotdTrackerCog,
        RankTrackerCog,
        StatusUpdaterCog,
        VersionTrackerCog,
        ZoneTrackerCog,
        JobTrackerCog,
    ]


# The extra options go to SkypixelBot, which passes them to disnake.
def create_bot(
    settings: Settings,
    services: Services | None = None,
    **kwargs: Any,  # noqa: ANN401
) -> SkypixelBot:
    bot = SkypixelBot(settings, services, **kwargs)
    for cog in load_cogs():
        bot.add_cog(cog(bot))
    owner.register(bot)

    # disnake leaves the interaction type in this decorator's signature open.
    @bot.application_command_check()  # pyright: ignore[reportUnknownMemberType]
    async def patron_only_check(inter: disnake.Interaction[disnake.Client]) -> bool:
        return await checks.patron_only_check(bot, inter)

    return bot


async def run() -> None:
    settings = Settings.load()
    settings.validate()
    subscriptions.install(subscriptions.load())
    # The lock comes before the logs, the database, and the item cache touch
    # the folder, and it lasts until the bot has shut down.
    with lock_storage(settings.storage_dir):
        await _start(settings)


async def _start(settings: Settings) -> None:
    """Run the bot on a storage folder that run has locked."""
    secrets: tuple[str, ...] = (settings.bot_token, settings.mongodb_uri)
    configure_logging(settings.storage_dir, secrets=secrets)
    if error_inbox_client is not None:
        error_inbox_client.install(
            "skypixel",
            project_root=PROJECT_ROOT,
            secrets=secrets,
            loggers=("", "disnake"),
        )
    services = Services(settings)
    bot: SkypixelBot | None = None
    shutdown_task: asyncio.Task[None] | None = None
    installed_signals: list[signal.Signals] = []
    loop = asyncio.get_running_loop()
    try:
        await services.load_catalog(settings.storage_dir)
        bot = create_bot(settings, services)

        def stop() -> None:
            nonlocal shutdown_task
            if shutdown_task is None:
                shutdown_task = asyncio.create_task(
                    bot.close(), name="skypixel-shutdown"
                )

        for signum in (signal.SIGINT, signal.SIGTERM):
            try:
                loop.add_signal_handler(signum, stop)
            except NotImplementedError:
                continue
            installed_signals.append(signum)
        await bot.start(settings.bot_token)
    finally:
        for signum in installed_signals:
            loop.remove_signal_handler(signum)
        if shutdown_task is not None:
            await shutdown_task
        if bot is not None:
            await bot.close()
        else:
            for error in await services.close():
                logger.error("A client failed to close.", exc_info=error)


def main() -> None:
    try:
        asyncio.run(run())
    except (ConfigurationError, StorageInUseError) as error:
        raise SystemExit(str(error)) from error
    except KeyboardInterrupt:
        pass
