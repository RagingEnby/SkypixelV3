"""Write golden cases for internal/commands/owner from the Python Execute command.

Run from the repo root with the project venv:
    python internal/commands/owner/testdata/gen_golden.py internal/commands/owner/testdata/golden.json

It records the command payload disnake syncs, the "Not Owner" embed, and for
each message text the code Execute compiles. compile is replaced, so no
owner code runs here.
"""

import asyncio
import json
import sys
from types import SimpleNamespace
from typing import Any
from unittest.mock import AsyncMock, Mock, patch

import disnake
from disnake.ext import commands

from skypixel.commands import owner

CONTENTS = [
    "```py\nprint('hi')\n```",
    "```\nawait x()\n```",
    "run\nline one\n  line two\n\n\tline three",
    "no newline at all",
    "```py\n\u201csmart\u201d and \u2018single\u2019 quotes\n```",
    "⁨```py\n⁩a = 1⁩\n```⁨",
    "```py\n```",
    "first\n``inner``\n```",
    "first\n   \n x\n",
    "```py\né漢\U0001f600 = 'unicode'\n```",
]


async def main() -> dict[str, Any]:
    loop = asyncio.get_running_loop()
    bot = commands.InteractionBot(
        loop=loop,
        intents=disnake.Intents.none(),
        command_sync_flags=commands.CommandSyncFlags.none(),
    )
    owner.register(bot)
    command = bot.get_message_command("Execute")
    assert command is not None
    out: dict[str, Any] = {
        "payload": command.body.to_dict(),
        "guild_ids": list(command.guild_ids or ()),
    }

    bot.is_owner = AsyncMock(return_value=False)
    inter = Mock(send=AsyncMock())
    await command.callback(
        inter, Mock(content="```py\npass\n```", add_reaction=AsyncMock())
    )
    out["not_owner"] = inter.send.call_args.kwargs["embed"].to_dict()

    bot.is_owner = AsyncMock(return_value=True)
    cases = []
    for content in CONTENTS:
        compiled: list[str] = []

        def fake_compile(code: str, *_: object, compiled: list[str] = compiled) -> None:
            compiled.append(code)
            raise RuntimeError("stop")

        inter = SimpleNamespace(
            author="owner",
            response=SimpleNamespace(defer=AsyncMock()),
            send=AsyncMock(),
        )
        with (
            patch.object(owner, "compile", fake_compile, create=True),
            patch.object(owner.logger, "exception"),
        ):
            await command.callback(
                inter, Mock(content=content, add_reaction=AsyncMock())
            )
        cases.append({"content": content, "code": compiled[0]})
    out["sources"] = cases
    await bot.close()
    return out


def write_golden(path: str, out: dict[str, Any]) -> None:
    with open(path, "w") as f:
        json.dump(out, f, indent=1, ensure_ascii=False)
        f.write("\n")


write_golden(sys.argv[1], asyncio.run(main()))
