"""Send messages to a command user or a Discord channel."""

import logging
from contextlib import suppress
from typing import TYPE_CHECKING

import disnake

from skypixel import constants
from skypixel.embed_utils import fit_embeds, make_error

if TYPE_CHECKING:
    from skypixel.app import SkypixelBot

logger: logging.Logger = logging.getLogger(__name__)


async def respond(
    inter: disnake.Interaction[disnake.Client],
    *,
    embed: disnake.Embed,
) -> None:
    if not inter.response.is_done():
        await inter.response.send_message(embed=embed, ephemeral=True)
        return
    # The first followup replaces the public "thinking" message and is
    # public too. Delete that placeholder so this message can be private.
    with suppress(disnake.HTTPException):
        original = await inter.original_response()
        if original.flags.loading:
            await original.delete()
    await inter.followup.send(embed=embed, ephemeral=True)


async def send_error(
    inter: disnake.Interaction[disnake.Client], title: str, *args: object
) -> None:
    """Show an error to the user who ran the command, and to nobody else."""
    await respond(inter, embed=make_error(title, *args))


def is_discord_muted(bot: SkypixelBot) -> bool:
    return (bot.settings.storage_dir / "muted").exists()


class PermanentDeliveryError(Exception):
    """Raised when Discord permanently rejects a channel send."""


async def send_to_channel(
    bot: SkypixelBot,
    channel_id: int,
    content: str | None = None,
    *,
    embeds: list[disnake.Embed],
    thread_id: int | None = None,
    raise_permanent: bool = False,
) -> disnake.Message | None:
    if is_discord_muted(bot):
        logger.warning(
            "Discord output is muted; suppressed message to channel %s (thread %s).",
            channel_id,
            thread_id,
        )
        return None
    # A thread is a channel with its own ID, and a subscription can name one too.
    target_id = thread_id or channel_id
    target = bot.get_channel(target_id)
    if target is None:
        # After a restart the cache holds only active threads. An archived one
        # has to be fetched, and posting in it unarchives it.
        with suppress(disnake.HTTPException):
            target = await bot.fetch_channel(target_id)
    # The startup check in subscriptions.py accepts the same two types.
    if not isinstance(target, disnake.TextChannel | disnake.Thread):
        logger.warning("Cannot find channel %s or thread %s.", channel_id, thread_id)
        return None
    try:
        return await target.send(content, embeds=fit_embeds(embeds))
    except (disnake.Forbidden, disnake.NotFound) as error:
        if target.guild.id == constants.DEV_SERVER_ID:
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
