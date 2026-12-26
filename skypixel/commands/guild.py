import logging
from datetime import UTC, datetime
from typing import TYPE_CHECKING, Literal

import disnake
from disnake.ext import commands

from skypixel import constants, delivery

if TYPE_CHECKING:
    from skypixel.app import SkypixelBot


logger: logging.Logger = logging.getLogger(__name__)
JoinLeave = Literal["join", "leave"]


class GuildCog(commands.Cog):
    def __init__(self, bot: SkypixelBot) -> None:
        self.bot: SkypixelBot = bot

    async def on_bot_joinleave(self, guild: disnake.Guild, action: JoinLeave) -> None:
        if not guild.members:
            return
        verb = "joined" if action == "join" else "left"
        embed = disnake.Embed(
            title=f"Skypixel {verb} {guild.name}",
            color=constants.COLOR_CODES["a"]
            if action == "join"
            else constants.COLOR_CODES["c"],
            timestamp=datetime.now(UTC),
        )
        embed.set_thumbnail(guild.icon.url if guild.icon else None)
        creation_unix = int(guild.created_at.timestamp())
        embed.add_field(
            name="Guild Info",
            value=f"**ID:** {guild.id}\n**Created:** <t:{creation_unix}> (<t:{creation_unix}:R>)",
        )
        # guild.owner needs the owner in the member cache. The bot does not
        # chunk guilds and has no presences intent, so a new guild's owner is
        # almost never cached. owner_id is always known.
        owner: str = f"<@{guild.owner_id}>" if guild.owner_id else "`Unknown`"
        embed.add_field(
            name="Member Info",
            value=f"**Members:** {guild.member_count}\n**Owner:** {owner}",
        )
        await delivery.send_to_channel(
            self.bot, constants.INVITE_LOG_CHANNEL, embeds=[embed]
        )

    async def on_member_joinleave(
        self,
        member: disnake.Member | disnake.User,
        guild: disnake.Guild,
        action: JoinLeave,
    ) -> None:
        if guild.id != constants.DEV_SERVER_ID:
            return
        verb = "joined" if action == "join" else "left"
        logger.info("%s %s %s", member.name, verb, guild.name)
        # A member who left is only a User when they were not cached, and then
        # the join date is unknown.
        joined_at: datetime | None = (
            member.joined_at if isinstance(member, disnake.Member) else None
        )
        embed = disnake.Embed(
            color=constants.COLOR_CODES["a"]
            if action == "join"
            else constants.COLOR_CODES["c"],
            timestamp=joined_at
            if action == "leave" and joined_at
            else datetime.now(UTC),
        )
        embed.set_author(
            name=f"{member.display_name} {verb} the server!",
            icon_url=member.display_avatar,
        )
        embed.set_footer(
            text=guild.name,
            icon_url=guild.icon.url if guild.icon else None,
        )
        await delivery.send_to_channel(
            self.bot, constants.JOIN_LOG_CHANNEL, member.mention, embeds=[embed]
        )

    @commands.Cog.listener()
    async def on_member_join(self, member: disnake.Member) -> None:
        return await self.on_member_joinleave(member, member.guild, "join")

    # on_member_remove fires only for cached members. The bot does not chunk
    # guilds, so members who joined before a restart are not cached. The raw
    # event fires for every leave.
    @commands.Cog.listener()
    async def on_raw_member_remove(
        self, payload: disnake.RawGuildMemberRemoveEvent
    ) -> None:
        guild: disnake.Guild | None = self.bot.get_guild(payload.guild_id)
        if guild is None:
            return
        return await self.on_member_joinleave(payload.user, guild, "leave")

    @commands.Cog.listener()
    async def on_guild_join(self, guild: disnake.Guild) -> None:
        return await self.on_bot_joinleave(guild, "join")

    @commands.Cog.listener()
    async def on_guild_remove(self, guild: disnake.Guild) -> None:
        return await self.on_bot_joinleave(guild, "leave")
