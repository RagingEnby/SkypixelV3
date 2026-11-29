"""Send messages to a command user or a Discord channel."""

import logging
from contextlib import suppress
from pathlib import Path
from typing import TypedDict, Unpack

import disnake

from skypixel import constants
from skypixel.embed_utils import fit_embed, fit_embeds, make_error

logger: logging.Logger = logging.getLogger(__name__)


async def respond(
    inter: disnake.Interaction[disnake.Client],
    *,
    embed: disnake.Embed,
    ephemeral: bool = True,
) -> None:
    embed = fit_embed(embed)
    if not inter.response.is_done():
        await inter.response.send_message(embed=embed, ephemeral=ephemeral)
        return
    if ephemeral:
        # The first followup replaces the public "thinking" message and is
        # public too. Delete that placeholder so this message can be private.
        with suppress(disnake.HTTPException):
            original = await inter.original_response()
            if original.flags.loading:
                await original.delete()
    await inter.followup.send(embed=embed, ephemeral=ephemeral)


async def send_error(
    inter: disnake.Interaction[disnake.Client], title: str, *args: object
) -> None:
    """Show an error to the user who ran the command, and to nobody else."""
    await respond(inter, embed=make_error(title, *args))


def is_discord_muted(bot: disnake.Client) -> bool:
    settings = getattr(bot, "settings", None)
    storage_dir = getattr(settings, "storage_dir", None)
    if not isinstance(storage_dir, Path):
        return False
    return (storage_dir / "muted").exists()


class PermanentDeliveryError(Exception):
    """Raised when Discord permanently rejects a channel send."""


def _is_external_guild(target: disnake.abc.Messageable) -> bool:
    guild = getattr(target, "guild", None)
    guild_id = getattr(guild, "id", None)
    return isinstance(guild_id, int) and guild_id != constants.DEV_SERVER_ID


class SendOptions(TypedDict, total=False):
    """Keyword arguments that send_to_channel() passes on to Discord."""

    embed: disnake.Embed
    embeds: list[disnake.Embed]


async def fetch_thread(
    bot: disnake.Client, channel_id: int, thread_id: int
) -> disnake.Thread | None:
    """Fetch a thread that is missing from the cache.

    After a restart the cache holds only active threads. An archived thread has
    to be fetched, and posting in it unarchives it.
    """
    try:
        thread = await bot.fetch_channel(thread_id)
    except disnake.HTTPException:
        return None
    if isinstance(thread, disnake.Thread) and thread.parent_id == channel_id:
        return thread
    return None


async def send_to_channel(
    bot: disnake.Client,
    channel_id: int,
    *args: str | None,
    thread_id: int | None = None,
    raise_permanent: bool = False,
    **kwargs: Unpack[SendOptions],
) -> disnake.Message | None:
    if is_discord_muted(bot):
        logger.warning(
            "Discord output is muted; suppressed message to channel %s (thread %s).",
            channel_id,
            thread_id,
        )
        return None
    channel = bot.get_channel(channel_id)
    if thread_id is not None:
        if not isinstance(channel, (disnake.TextChannel, disnake.ForumChannel)):
            logger.warning("Cannot find the parent channel %s.", channel_id)
            return None
        target = channel.get_thread(thread_id) or await fetch_thread(
            bot, channel_id, thread_id
        )
    else:
        if channel is None:
            # A subscription can name an archived thread, which is missing
            # from the cache after a restart.
            with suppress(disnake.HTTPException):
                channel = await bot.fetch_channel(channel_id)
        # A subscription can name a thread directly. The startup check in
        # subscriptions.py accepts the same two types.
        target = (
            channel
            if isinstance(channel, disnake.TextChannel | disnake.Thread)
            else None
        )
    if target is None:
        logger.warning("Cannot find channel %s or thread %s.", channel_id, thread_id)
        return None
    if embed := kwargs.get("embed"):
        fit_embed(embed)
    if "embeds" in kwargs:
        kwargs["embeds"] = fit_embeds(kwargs["embeds"])
    try:
        # disnake's overloads take embed or embeds, not a dict that may hold
        # either. The method itself accepts both forms.
        return await target.send(*args, **kwargs)  # pyright: ignore[reportCallIssue, reportUnknownVariableType]
    except (disnake.Forbidden, disnake.NotFound) as error:
        if not _is_external_guild(target):
            # A permission mistake in the bot's own server can be fixed, so
            # the outbox keeps the alert and retries it.
            logger.exception(
                "Cannot send to channel %s or thread %s.", channel_id, thread_id
            )
            return None
        logger.warning(
            "Cannot send to external channel %s or thread %s: %s",
            channel_id,
            thread_id,
            error,
        )
        if raise_permanent:
            raise PermanentDeliveryError(str(error)) from error
        return None
    except disnake.HTTPException:
        logger.exception(
            "Cannot send to channel %s or thread %s.", channel_id, thread_id
        )
        return None
