"""Write golden.json: what the Python /ranks command and rank list view send.

Run from the repository root with the project's Python:

    .venv/bin/python internal/commands/rankviews/testdata/gen_golden.py

The random credit footer text becomes "<credit>" and random custom ids are
dropped; the Go test does the same after checking them.
"""

import asyncio
import json
import sys
from collections.abc import Awaitable, Callable
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import AsyncMock, Mock, patch

ROOT = Path(__file__).resolve().parents[4]
sys.path.insert(0, str(ROOT))

import disnake  # noqa: E402

import tests.support as support  # noqa: E402  (sets the test environment)
from skypixel.clients import mojang  # noqa: E402
from skypixel.commands.rank_views import GotoPageModal, RankListView  # noqa: E402
from skypixel.storage.database import TrackerState  # noqa: E402
from skypixel.trackers import ranktracker  # noqa: E402


def clean_embed(embed: disnake.Embed) -> dict:
    data = embed.to_dict()
    footer = data.get("footer")
    if (
        footer is not None
        and footer.get("text") in ranktracker.constants.CREDIT_FOOTERS
    ):
        footer["text"] = "<credit>"
    return data


def clean_components(components: object) -> object:
    if isinstance(components, list):
        return [clean_components(item) for item in components]
    if isinstance(components, dict):
        return {
            key: clean_components(value)
            for key, value in components.items()
            if key != "custom_id" or value == "goto_page"
        }
    return components


def make_inter(user_id: int = 1) -> Mock:
    inter = support.make_inter(author=Mock(id=user_id))
    inter.user = user_id
    return inter


def reply_of(inter: Mock) -> dict:
    """Return the one message a command sent: an error or a send."""
    if inter.response.send_message.await_count:
        call = inter.response.send_message.call_args
        return {
            "kind": "error",
            "ephemeral": call.kwargs["ephemeral"],
            "embed": clean_embed(call.kwargs["embed"]),
        }
    call = inter.send.call_args
    out: dict = {"kind": "send", "embed": clean_embed(call.kwargs["embed"])}
    view = call.kwargs.get("view")
    if view is not None:
        out["pages"] = [clean_embed(embed) for embed in view.embeds]
        out["components"] = clean_components(view.to_components())
        view.stop()
    return out


def player(name: str, uuid: str) -> Mock:
    obj = Mock(id=uuid)
    obj.name = name
    return obj


def cog_with(watch: dict, is_owner: bool = False) -> ranktracker.RankTrackerCog:
    cog = ranktracker.RankTrackerCog(
        support.make_bot(is_owner=AsyncMock(return_value=is_owner))
    )
    cog.watch_list = TrackerState(support.make_database(), "rankwatchlist")
    cog.watch_list.data = dict(watch)
    return cog


WATCHED = {"b": {"rankname": None, "name": "Player", "added_by": 1}}


async def command_cases() -> list:
    cases = []

    async def run(
        name: str, args: dict, coro_factory: Callable[[Mock], Awaitable[object]]
    ) -> None:
        inter = make_inter(args.get("user", 1))
        await coro_factory(inter)
        cases.append({"name": name, "args": args, "reply": reply_of(inter)})

    for rankname in ("§c[ADMIN] Player", "[MVP§c+§r] Some_Name", "§7Plain"):
        cog = cog_with({})
        with patch.object(
            ranktracker, "get_rankname", AsyncMock(return_value=rankname)
        ):
            await run(
                "update ok",
                {"player": "Player", "rankname": rankname},
                lambda inter, cog=cog: cog.update.callback(cog, inter, "Player"),
            )
    cog = cog_with({})
    await run(
        "update invalid",
        {"player": "../bad name"},
        lambda inter: cog.update.callback(cog, inter, "../bad name"),
    )
    with patch.object(
        ranktracker,
        "get_rankname",
        AsyncMock(side_effect=mojang.PlayerNotFound("Nobody_Here")),
    ):
        await run(
            "update not found",
            {"player": "Nobody_Here"},
            lambda inter: cog.update.callback(cog, inter, "Nobody_Here"),
        )

    with patch.object(
        ranktracker.mojang, "get", AsyncMock(side_effect=mojang.PlayerNotFound("x"))
    ):
        for name in ("Nobody", "`bad`name`"):
            await run(
                "watch not found",
                {"player": name},
                lambda inter, name=name: cog.watch.callback(cog, inter, name),
            )
            await run(
                "unwatch not found",
                {"player": name},
                lambda inter, name=name: cog.unwatch.callback(cog, inter, name),
            )

    with patch.object(
        ranktracker.mojang, "get", AsyncMock(return_value=player("Player", "b"))
    ):
        cog = cog_with(WATCHED)
        await run(
            "watch already",
            {"player": "player", "watch": WATCHED},
            lambda inter: cog.watch.callback(cog, inter, "player"),
        )
        full = {f"u{i}": "rank" for i in range(25)}
        cog = cog_with(full)
        await run(
            "watch full",
            {"player": "player", "watch": full},
            lambda inter: cog.watch.callback(cog, inter, "player"),
        )
        cog = cog_with({})
        await run(
            "watch added",
            {"player": "player", "watch": {}, "user": 7},
            lambda inter: cog.watch.callback(cog, inter, "player"),
        )
        cases[-1]["saved"] = cog.watch_list.to_dict()
        cog = cog_with({})
        await run(
            "unwatch not watching",
            {"player": "player", "watch": {}},
            lambda inter: cog.unwatch.callback(cog, inter, "player"),
        )
        cog = cog_with(WATCHED)
        await run(
            "unwatch not yours",
            {"player": "player", "watch": WATCHED, "user": 2},
            lambda inter: cog.unwatch.callback(cog, inter, "player"),
        )
        cog = cog_with(WATCHED)
        await run(
            "unwatch removed",
            {"player": "player", "watch": WATCHED, "user": 1},
            lambda inter: cog.unwatch.callback(cog, inter, "player"),
        )
        cog = cog_with(WATCHED, is_owner=True)
        await run(
            "unwatch by owner",
            {"player": "player", "watch": WATCHED, "user": 2, "owner": True},
            lambda inter: cog.unwatch.callback(cog, inter, "player"),
        )
        legacy = {"b": "[VIP] Player"}
        cog = cog_with(legacy)
        await run(
            "unwatch legacy entry",
            {"player": "player", "watch": legacy, "user": 1},
            lambda inter: cog.unwatch.callback(cog, inter, "player"),
        )

    for watch in (
        {},
        {
            "legacy": "[VIP] Old",
            "b": {"rankname": None, "name": "Player", "added_by": 1},
            "c": {"rankname": "§7C", "added_by": 447861538095759365},
            "d": {"rankname": None, "name": "*Star*"},
        },
    ):
        cog = cog_with(watch)
        await run(
            "watchlist",
            {"watch": watch},
            lambda inter, cog=cog: cog.show_watchlist.callback(cog, inter),
        )

    for counts in (
        {
            "youtube": 31,
            "normal": 123456789,
            "staff": 1204,
            "mcp": 31,
            "pig_plus_plus_plus": 1,
            "events": 0,
        },
        {"normal": 5},
    ):
        cog = cog_with({})
        with patch.object(ranktracker.http, "get_json", AsyncMock(return_value=counts)):
            await run(
                "counts",
                {"counts": counts},
                lambda inter, cog=cog: cog.counts.callback(cog, inter),
            )
    return cases


def names(count: int, prefix: str) -> list:
    return [
        {"id": f"{i:032x}", "name": f"{prefix}{(i * 7919) % 1000:03d}_x"}
        for i in range(count)
    ]


LISTS = [
    ("youtube", []),
    ("staff", [{"id": "a", "name": "solo"}]),
    (
        "pig_plus_plus_plus",
        [
            {"id": "a", "name": "bob"},
            {"id": "b", "name": "Alice"},
            {"id": "c", "name": "_under_"},
            {"id": "d", "name": "alice"},
            {"id": "e", "name": "*star*"},
            {"id": "f", "name": "Zed"},
        ],
    ),
    ("events", names(120, "Ev")),
    ("mcp", names(260, "Mc")),
    ("innit", [{"id": f"u{i}", "name": "ü" * 30 + str(i)} for i in range(80)]),
    ("mojang", [{"id": f"u{i}", "name": "x" * 998} for i in range(3)]),
]


async def list_cases() -> list:
    cases = []
    for rank, players in LISTS:
        cog = cog_with({})
        inter = make_inter()
        with patch.object(
            ranktracker.http,
            "get_json",
            AsyncMock(return_value=[dict(p) for p in players]),
        ):
            await cog.list.callback(cog, inter, rank)
        cases.append({"rank": rank, "players": players, "reply": reply_of(inter)})
    return cases


async def view_case() -> dict:
    """Walk a four page view with the buttons and the go to page modal."""
    pages = [disnake.Embed(title=f"Page {i}", description="x") for i in range(4)]
    owner = make_inter()
    view = RankListView(pages, owner)
    steps = []

    async def press(action: str, text: str | None = None) -> None:
        inter = SimpleNamespace(
            user=1,
            text_values={"goto_page": text} if text is not None else {},
            response=SimpleNamespace(
                edit_message=AsyncMock(), send_message=AsyncMock()
            ),
        )
        if action == "previous":
            await view.previous.callback(inter)
        elif action == "next":
            await view.next.callback(inter)
        else:
            await GotoPageModal(view).callback(inter)
        step: dict = {"action": action, "text": text, "page": view.page}
        if inter.response.edit_message.await_count:
            kwargs = inter.response.edit_message.call_args.kwargs
            step["embed"] = clean_embed(kwargs["embed"])
            step["components"] = clean_components(kwargs["view"].to_components())
        if inter.response.send_message.await_count:
            kwargs = inter.response.send_message.call_args.kwargs
            step["error"] = clean_embed(kwargs["embed"])
            step["ephemeral"] = kwargs["ephemeral"]
        steps.append(step)

    start = {
        "embed": clean_embed(view.embeds[view.page]),
        "components": clean_components(view.to_components()),
    }
    for action, text in (
        ("previous", None),
        ("next", None),
        ("next", None),
        ("goto", "4"),
        ("next", None),
        ("goto", " 1 "),
        ("goto", "abc"),
        ("goto", ""),
        ("goto", "0"),
        ("goto", "5"),
        ("goto", "-1"),
        ("goto", "1_0"),
        ("goto", "\uff12"),
        ("goto", "+3"),
    ):
        await press(action, text)
    modal = GotoPageModal(view).to_components()
    modal.pop("custom_id")
    view.stop()
    await press("goto", "2")
    return {"start": start, "steps": steps, "modal": modal}


async def main() -> None:
    with patch("skypixel.embed_utils.random.choice", side_effect=lambda seq: seq[0]):
        golden = {
            "commands": await command_cases(),
            "lists": await list_cases(),
            "view": await view_case(),
        }
    out = Path(__file__).with_name("golden.json")
    out.write_text(json.dumps(golden, indent=1, ensure_ascii=False) + "\n")


if __name__ == "__main__":
    asyncio.run(main())
