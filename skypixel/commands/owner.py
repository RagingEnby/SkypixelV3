import asyncio
import logging
import textwrap
import traceback
from typing import Any

import disnake
from disnake.ext import commands

from skypixel import constants, embed_utils
from skypixel.clients import http

logger: logging.Logger = logging.getLogger(__name__)


async def _react(message: disnake.Message, emoji: str) -> None:
    # The reaction is a hint. A full reaction list or a missing permission
    # must not turn a finished run into a reported failure.
    try:
        await message.add_reaction(emoji)
    except disnake.HTTPException:
        logger.warning("Cannot react to the owner command message.", exc_info=True)


def register(bot: commands.InteractionBot) -> None:
    # The command runs any code the owner sends. Register it in the dev server
    # only, so no other server or user install lists it.
    # disnake types the callback interaction as MessageCommandInteraction with no
    # client type, so pyright sees the decorator as partly unknown.
    @bot.message_command(name="Execute", guild_ids=[constants.DEV_SERVER_ID])  # pyright: ignore[reportUnknownMemberType]
    async def execute(
        inter: disnake.MessageCommandInteraction[disnake.Client],
        message: disnake.Message,
    ) -> None:
        if not await bot.is_owner(inter.author):
            return await inter.send(
                embed=embed_utils.make_error(
                    "Not Owner", "You must be the bot owner to use this command!"
                )
            )
        await inter.response.defer()
        try:
            clean_content = message.content.replace("\u2069", "").replace("\u2068", "")
            source = clean_content.partition("\n")[2].strip("`")
            source = (
                source.replace("\u201c", '"')
                .replace("\u201d", '"')
                .replace("\u2019", "'")
                .replace("\u2018", "'")
            )
            code = "async def temp_func():\n" + textwrap.indent(source, "    ") + "\n"
            # The owner's code can read and define values of any type here.
            namespace: dict[str, Any] = {
                **globals(),
                **locals(),
                "constants": constants,
                "http": http,
                **{name: type(cog) for name, cog in bot.cogs.items()},
            }
            exec(compile(code, "<owner command>", "exec"), namespace)
            await namespace["temp_func"]()
        except Exception:
            error = traceback.format_exc()
            logger.exception("The owner command failed.")
            await asyncio.gather(
                _react(message, "\u274c"),
                inter.send(f"Error while running code:\n```py\n{error[-1900:]}```"),
            )
            return
        # Answer the deferred response too, or Discord shows the command as
        # failed after the code ran fine.
        await asyncio.gather(
            _react(message, "\u2705"), inter.send("Code ran without errors.")
        )
