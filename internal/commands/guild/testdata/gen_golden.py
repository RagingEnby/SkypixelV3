"""Write golden cases for internal/commands/guild from the Python GuildCog.

Run from the repo root with the project venv:
    python internal/commands/guild/testdata/gen_golden.py internal/commands/guild/testdata/golden.json

Each case holds Discord payloads, the fixed "now", and the send_to_channel
call GuildCog made (null when it sent nothing).
"""

import asyncio
import json
import sys
from datetime import datetime, tzinfo
from typing import Any
from unittest.mock import AsyncMock, Mock, patch

import disnake

from skypixel import constants, delivery
from skypixel.commands import guild as guild_module
from skypixel.commands.guild import GuildCog

DEV = str(constants.DEV_SERVER_ID)

state = Mock()
state.member_cache_flags = disnake.MemberCacheFlags.all()
state.self_id = 99
state.store_user = lambda data, **_: disnake.User(state=state, data=data)


def user(
    uid: str,
    name: str,
    *,
    global_name: str | None = None,
    avatar: str | None = None,
    discriminator: str = "0",
) -> dict[str, Any]:
    return {
        "id": uid,
        "username": name,
        "global_name": global_name,
        "avatar": avatar,
        "discriminator": discriminator,
    }


def member(
    u: dict[str, Any],
    *,
    nick: str | None = None,
    avatar: str | None = None,
    joined_at: str = "2024-01-02T00:00:00+00:00",
) -> dict[str, Any]:
    return {
        "user": u,
        "nick": nick,
        "avatar": avatar,
        "joined_at": joined_at,
        "roles": [],
    }


BOT_MEMBER = member(user("99", "skypixel"))


def guild(
    gid: str,
    name: str,
    *,
    icon: str | None = None,
    owner_id: str | None = "5",
    member_count: int = 12,
    members: list[dict[str, Any]] | None = None,
) -> dict[str, Any]:
    data: dict[str, Any] = {
        "id": gid,
        "name": name,
        "icon": icon,
        "member_count": member_count,
        "members": [BOT_MEMBER] if members is None else members,
    }
    if owner_id is not None:
        data["owner_id"] = owner_id
    return data


def make_guild(data: dict[str, Any]) -> disnake.Guild:
    return disnake.Guild(data=data, state=state)


def fixed(now: datetime) -> type[datetime]:
    class Fixed(datetime):
        @classmethod
        def now(cls, tz: tzinfo | None = None) -> datetime:
            return now

    return Fixed


async def run(case: dict[str, Any]) -> dict[str, Any] | None:
    now = datetime.fromisoformat(case["now"])
    bot = Mock()
    g = make_guild(case["guild"])
    bot.get_guild = Mock(return_value=g)
    cog = GuildCog(bot)
    with (
        patch.object(delivery, "send_to_channel", new_callable=AsyncMock) as send,
        patch.object(guild_module, "datetime", fixed(now)),
    ):
        kind = case["kind"]
        if kind == "bot_join":
            await cog.on_guild_join(g)
        elif kind == "bot_leave":
            await cog.on_guild_remove(g)
        elif kind == "member_join":
            await cog.on_member_join(
                disnake.Member(data=case["member"], guild=g, state=state)
            )
        elif kind == "member_leave_cached":
            m = disnake.Member(data=case["member"], guild=g, state=state)
            await cog.on_raw_member_remove(Mock(user=m, guild_id=g.id))
        elif kind == "member_leave_uncached":
            u = disnake.User(state=state, data=case["member"]["user"])
            await cog.on_raw_member_remove(Mock(user=u, guild_id=g.id))
        else:
            raise ValueError(kind)
    if send.await_args is None:
        return None
    args, kwargs = send.await_args.args, send.await_args.kwargs
    return {
        "channel": args[1],
        "content": args[2] if len(args) > 2 else "",
        "embed": kwargs["embed"].to_dict(),
    }


NOW = "2024-05-06T07:08:09.123456+00:00"
NOW_WHOLE = "2024-05-06T07:08:09+00:00"
cases: list[dict[str, Any]] = [
    {
        "name": "join with static icon",
        "kind": "bot_join",
        "now": NOW,
        "guild": guild("1150164916578299000", "Some *Server*", icon="abc"),
    },
    {
        "name": "join with animated icon",
        "kind": "bot_join",
        "now": NOW_WHOLE,
        "guild": guild("1150164916578299001", "Anim", icon="a_def", member_count=1),
    },
    {
        "name": "leave without icon",
        "kind": "bot_leave",
        "now": NOW,
        "guild": guild("1150164916578299002", "Plain"),
    },
    {
        "name": "join with unknown owner",
        "kind": "bot_join",
        "now": NOW,
        "guild": guild("1150164916578299003", "Ownerless", owner_id=None),
    },
    {
        "name": "join with owner id 0",
        "kind": "bot_join",
        "now": NOW,
        "guild": guild("1150164916578299004", "Zero", owner_id="0"),
    },
    {
        "name": "join with no cached members",
        "kind": "bot_join",
        "now": NOW,
        "guild": guild("1150164916578299005", "Empty", members=[]),
    },
    {
        "name": "leave with no cached members",
        "kind": "bot_leave",
        "now": NOW,
        "guild": guild("1150164916578299006", "Empty", members=[]),
    },
    {
        "name": "member join with nick and server avatar",
        "kind": "member_join",
        "now": NOW,
        "guild": guild(DEV, "Dev", icon="ic"),
        "member": member(
            user("123456789012345678", "user", global_name="Global", avatar="uav"),
            nick="Nick",
            avatar="a_gav",
        ),
    },
    {
        "name": "member join with global name",
        "kind": "member_join",
        "now": NOW,
        "guild": guild(DEV, "Dev"),
        "member": member(
            user("123456789012345679", "user", global_name="Global", avatar="a_uav")
        ),
    },
    {
        "name": "member join with legacy discriminator",
        "kind": "member_join",
        "now": NOW_WHOLE,
        "guild": guild(DEV, "Dev", icon="a_ic"),
        "member": member(user("123456789012345680", "old", discriminator="1234")),
    },
    {
        "name": "member join outside the dev server",
        "kind": "member_join",
        "now": NOW,
        "guild": guild("1150164916578299007", "Other"),
        "member": member(user("123456789012345681", "user")),
    },
    {
        "name": "cached member leave shows the join date",
        "kind": "member_leave_cached",
        "now": NOW,
        "guild": guild(DEV, "Dev", icon="ic"),
        "member": member(
            user("123456789012345682", "user", avatar="uav"),
            nick="Nick",
            joined_at="2024-01-02T03:04:05.678901+00:00",
        ),
    },
    {
        "name": "uncached member leave uses now",
        "kind": "member_leave_uncached",
        "now": NOW,
        "guild": guild(DEV, "Dev"),
        "member": member(user("123456789012345683", "user", global_name="Gone")),
    },
    {
        "name": "leave outside the dev server",
        "kind": "member_leave_uncached",
        "now": NOW,
        "guild": guild("1150164916578299008", "Other"),
        "member": member(user("123456789012345684", "user")),
    },
]


async def main() -> None:
    for case in cases:
        case["expected"] = await run(case)


def write_golden(path: str) -> None:
    with open(path, "w") as out:
        json.dump(cases, out, indent=1, ensure_ascii=False)
        out.write("\n")


asyncio.run(main())
write_golden(sys.argv[1])
