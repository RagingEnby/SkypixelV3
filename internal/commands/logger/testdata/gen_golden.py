"""Write golden cases for internal/commands/logger from the Python LoggerCog.

Run from the repo root with the project venv:
    python internal/commands/logger/testdata/gen_golden.py internal/commands/logger/testdata/golden.json

Interactions are real disnake objects built from Discord payloads, so option
parsing, authors, and timestamps come from disnake itself. The credit footer
of error embeds is random, so the Go test checks it separately.
"""

import asyncio
import functools
import json
import sys
import traceback
from typing import Any
from unittest.mock import AsyncMock, Mock, patch

import disnake
from disnake.ext import commands
from disnake.state import ConnectionState

from skypixel import checks, constants, delivery
from skypixel.commands import logger as logger_module
from skypixel.commands.logger import (
    LoggerCog,
    check_error_embed,
    make_command_log_embed,
)

DEV = str(constants.DEV_SERVER_ID)
SECRETS = ("token-secret", "mongodb://user:pw@host")

state = Mock()
state.member_cache_flags = disnake.MemberCacheFlags.all()
state.self_id = 99
state.store_user = lambda data, **_: disnake.User(state=state, data=data)
GUILDS: dict[int, disnake.Guild] = {}
state._get_guild = lambda gid: GUILDS.get(gid)
state._get_partial_interaction_channel = functools.partial(
    ConnectionState._get_partial_interaction_channel, state
)


def add_guild(gid: str, name: str, icon: str | None) -> None:
    GUILDS[int(gid)] = disnake.Guild(
        data={"id": gid, "name": name, "icon": icon, "members": []}, state=state
    )


add_guild(DEV, "Dev *Server*", "a_icon")
add_guild("1150164916578299000", "Plain", None)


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


def interaction(
    iid: str,
    data: dict[str, Any],
    *,
    guild_id: str | None = None,
    author: dict[str, Any],
    nick: str | None = None,
    guild_avatar: str | None = None,
) -> dict[str, Any]:
    payload: dict[str, Any] = {
        "id": iid,
        "application_id": "1",
        "type": 2,
        "token": "t",
        "version": 1,
        "channel_id": "5",
        "locale": "en-US",
        "app_permissions": "0",
        "attachment_size_limit": 1000,
        "authorizing_integration_owners": {"1": author["id"]},
        "channel": {"id": "5", "type": 0 if guild_id else 1, "name": "general"},
        "data": data,
    }
    if guild_id:
        payload["guild_id"] = guild_id
        payload["channel"]["guild_id"] = guild_id
        payload["member"] = {
            "user": author,
            "nick": nick,
            "avatar": guild_avatar,
            "roles": [],
            "joined_at": "2024-01-01T00:00:00+00:00",
            "permissions": "0",
        }
    else:
        payload["user"] = author
    return payload


def make_inter(payload: dict[str, Any]) -> disnake.ApplicationCommandInteraction:
    if payload["data"].get("type") == 3:
        return disnake.MessageCommandInteraction(data=payload, state=state)
    return disnake.ApplicationCommandInteraction(data=payload, state=state)


BOB = user("447861538095759365", "bob")
ALICE = user("123456789012345678", "alice", global_name="Alice", avatar="a_av")
OLD = user("123456789012345679", "old", discriminator="0042", avatar="plain")

command_cases: list[dict[str, Any]] = [
    {
        "name": "dm with a subcommand",
        "payload": interaction(
            "1300000000000000000",
            {
                "id": "9",
                "name": "itemdb",
                "type": 1,
                "options": [
                    {
                        "name": "search",
                        "type": 1,
                        "options": [
                            {"name": "query", "type": 3, "value": "x y"},
                            {"name": "n", "type": 4, "value": 5},
                        ],
                    }
                ],
            },
            author=BOB,
        ),
    },
    {
        "name": "cached server with a nickname and server avatar",
        "payload": interaction(
            "1300000000000000001",
            {
                "id": "9",
                "name": "ranks",
                "type": 1,
                "options": [
                    {"name": "flag", "type": 5, "value": True},
                    {"name": "off", "type": 5, "value": False},
                    {"name": "ratio", "type": 10, "value": 1.5},
                    {"name": "whole", "type": 10, "value": 2},
                    {"name": "big", "type": 10, "value": 1e20},
                    {"name": "who", "type": 6, "value": "123456789012345679"},
                    {"name": "role", "type": 8, "value": "55"},
                    {"name": "where", "type": 7, "value": "66"},
                    {"name": "file", "type": 11, "value": "77"},
                    {"name": "any", "type": 9, "value": "55"},
                ],
                "resolved": {
                    "users": {"123456789012345679": OLD},
                    "roles": {
                        "55": {
                            "id": "55",
                            "name": "Patron",
                            "color": 0,
                            "colors": {
                                "primary_color": 0,
                                "secondary_color": None,
                                "tertiary_color": None,
                            },
                            "hoist": False,
                            "position": 1,
                            "permissions": "0",
                            "managed": False,
                            "mentionable": False,
                        }
                    },
                    "channels": {
                        "66": {
                            "id": "66",
                            "name": "general",
                            "type": 0,
                            "permissions": "0",
                        }
                    },
                    "attachments": {
                        "77": {
                            "id": "77",
                            "filename": "a.png",
                            "size": 1,
                            "url": "https://cdn.example/a.png",
                            "proxy_url": "https://proxy.example/a.png",
                        }
                    },
                },
            },
            guild_id=DEV,
            author=ALICE,
            nick="Ali",
            guild_avatar="gav",
        ),
    },
    {
        "name": "uncached server",
        "payload": interaction(
            "1300000000000000002",
            {
                "id": "9",
                "name": "ranks",
                "type": 1,
                "options": [{"name": "rank", "type": 3, "value": "MVP+"}],
            },
            guild_id="1234",
            author=OLD,
        ),
    },
    {
        "name": "cached server without an icon and no options",
        "payload": interaction(
            "1300000000000000003",
            {"id": "9", "name": "ranks", "type": 1},
            guild_id="1150164916578299000",
            author=ALICE,
        ),
    },
    {
        "name": "subcommand group",
        "payload": interaction(
            "1300000000000000004",
            {
                "id": "9",
                "name": "itemdb",
                "type": 1,
                "options": [
                    {
                        "name": "group",
                        "type": 2,
                        "options": [
                            {
                                "name": "sub",
                                "type": 1,
                                "options": [{"name": "q", "type": 3, "value": "1"}],
                            }
                        ],
                    }
                ],
            },
            author=BOB,
        ),
    },
    {
        "name": "subcommand without options",
        "payload": interaction(
            "1300000000000000005",
            {
                "id": "9",
                "name": "itemdb",
                "type": 1,
                "options": [{"name": "stats", "type": 1}],
            },
            author=BOB,
        ),
    },
    {
        "name": "long title is cut",
        "payload": interaction(
            "1300000000000000006",
            {
                "id": "9",
                "name": "itemdb",
                "type": 1,
                "options": [{"name": "query", "type": 3, "value": "q" * 400}],
            },
            author=BOB,
        ),
    },
    {
        "name": "message command",
        "payload": interaction(
            "1300000000000000007",
            {
                "id": "9",
                "name": "Execute",
                "type": 3,
                "target_id": "88",
                "resolved": {
                    "messages": {
                        "88": {
                            "id": "88",
                            "channel_id": "5",
                            "content": "hi",
                            "author": BOB,
                            "attachments": [],
                            "embeds": [],
                            "mentions": [],
                            "mention_roles": [],
                            "pinned": False,
                            "mention_everyone": False,
                            "tts": False,
                            "timestamp": "2024-01-01T00:00:00+00:00",
                            "edited_timestamp": None,
                            "flags": 0,
                            "components": [],
                            "type": 0,
                        }
                    }
                },
            },
            guild_id=DEV,
            author=BOB,
        ),
    },
]

check_cases: list[dict[str, Any]] = [
    {
        "name": "not a patron",
        "reason": "UserNotAPatron",
        "error": checks.UserNotAPatron("Missing role"),
    },
    {
        "name": "not in the dev server",
        "reason": "UserNotInDevServer",
        "error": checks.UserNotInDevServer("x"),
    },
    {
        "name": "dev server unavailable",
        "reason": "DevServerUnavailable",
        "error": checks.DevServerUnavailable("x"),
    },
    {
        "name": "plain check failure",
        "reason": "CheckFailed",
        "error": commands.CheckFailure("x"),
    },
]

LONG_TRACE = (
    "Traceback (most recent call last):\n"
    + "".join(f'  File "x.py", line {n}, in f token-secret\n' for n in range(200))
    + "RuntimeError: boom\n"
)
error_cases: list[dict[str, Any]] = [
    {
        "name": "short trace",
        "message": "boom token-secret",
        "trace": "Traceback (most recent call last):\nRuntimeError: boom token-secret\n",
        "payload": command_cases[0]["payload"],
    },
    {
        "name": "long trace keeps the end",
        "message": "failed for mongodb://user:pw@host",
        "trace": LONG_TRACE,
        "payload": command_cases[1]["payload"],
    },
    {
        "name": "code block in the trace",
        "message": "x",
        "trace": "a```b\n" * 10,
        "payload": command_cases[3]["payload"],
    },
]


def dm(
    mid: str,
    content: str,
    attachments: list[tuple[str, str]],
    author: dict[str, Any],
    *,
    bot: bool = False,
    guild: bool = False,
) -> dict[str, Any]:
    return {
        "id": mid,
        "content": content,
        "attachments": [{"filename": f, "url": u} for f, u in attachments],
        "author": {**author, "bot": bot},
        "guild": guild,
    }


dm_cases: list[dict[str, Any]] = [
    {
        "name": "text only",
        "message": dm("1300000000000000100", "hello *there*", [], ALICE),
    },
    {
        "name": "attachments only",
        "message": dm(
            "1300000000000000101", "", [("a.png", "link"), ("b.png", "x" * 600)], BOB
        ),
    },
    {
        "name": "text and attachments",
        "message": dm(
            "1300000000000000102", "look", [("a.png", "https://cdn/a.png")], OLD
        ),
    },
    {
        "name": "long text is cut before links",
        "message": dm(
            "1300000000000000103",
            "t" * 4000,
            [(f"{i}.png", "u" * 230) for i in range(10)],
            BOB,
        ),
    },
    {
        "name": "long text with spaces is cut",
        "message": dm(
            "1300000000000000104",
            ("word " * 900) + "```code",
            [(f"{i}.png", "u" * 600) for i in range(12)],
            BOB,
        ),
    },
    {
        "name": "very long text",
        "message": dm("1300000000000000105", "v" * 5000, [], BOB),
    },
    {
        "name": "bots are ignored",
        "message": dm("1300000000000000106", "hi", [], BOB, bot=True),
    },
    {
        "name": "server messages are ignored",
        "message": dm("1300000000000000107", "hi", [], BOB, guild=True),
    },
    {
        "name": "empty messages are ignored",
        "message": dm("1300000000000000108", "", [], BOB),
    },
]


def first_footer(seq: list[str]) -> str:
    return seq[0]


async def main() -> None:
    bot = Mock(settings=Mock(bot_token=SECRETS[0], mongodb_uri=SECRETS[1]))
    bot.database = Mock()
    with patch.object(logger_module, "TrackerState", Mock()):
        cog = LoggerCog(bot)
    cog.dm_notices = Mock(__contains__=Mock(return_value=True))

    for case in command_cases:
        case["expected"] = make_command_log_embed(make_inter(case["payload"])).to_dict()

    for case in check_cases:
        case["expected"] = check_error_embed(case.pop("error")).to_dict()

    for case in error_cases:
        inter = make_inter(case["payload"])
        with (
            patch.object(delivery, "send_to_channel", new_callable=AsyncMock) as send,
            patch.object(delivery, "respond", new_callable=AsyncMock) as respond,
            patch.object(
                logger_module.traceback,
                "format_exception",
                return_value=[case["trace"]],
            ),
            patch.object(logger_module.logger, "error"),
        ):
            error = commands.CommandInvokeError(RuntimeError(case["message"]))
            await cog.on_slash_command_error(inter, error)
        args, kwargs = send.await_args.args, send.await_args.kwargs
        case["expected"] = {
            "channel": args[1],
            "content": args[2],
            "embeds": [embed.to_dict() for embed in kwargs["embeds"]],
            "reply": respond.await_args.kwargs["embed"].to_dict(),
        }

    for case in dm_cases:
        data = case["message"]
        author = disnake.User(state=state, data=data["author"])
        message = Mock(
            content=data["content"],
            guild=Mock() if data["guild"] else None,
            attachments=[
                Mock(url=a["url"], filename=a["filename"]) for a in data["attachments"]
            ],
            created_at=disnake.utils.snowflake_time(int(data["id"])),
            channel=Mock(send=AsyncMock()),
            author=author,
        )
        with patch.object(delivery, "send_to_channel", new_callable=AsyncMock) as send:
            await cog.on_message(message)
        case["expected"] = (
            None
            if send.await_args is None
            else {
                "channel": send.await_args.args[1],
                "embed": send.await_args.kwargs["embed"].to_dict(),
            }
        )


def write_golden(path: str) -> None:
    with open(path, "w") as out:
        json.dump(
            {
                "command_log": command_cases,
                "check_errors": check_cases,
                "command_errors": error_cases,
                "dm_log": dm_cases,
            },
            out,
            indent=1,
            ensure_ascii=False,
        )
        out.write("\n")


assert traceback  # imported for the patch target
asyncio.run(main())
write_golden(sys.argv[1])
