"""Write golden cases for internal/commands/itemdb from the Python itemdb code.

Run from the repo root with the project venv:
    python internal/commands/itemdb/testdata/gen_golden.py internal/commands/itemdb/testdata/golden.json.gz

Item documents go through bson.encode and bson.decode, so the Python side
sees what PyMongo returns and the Go side decodes the same bytes.
"""

import asyncio
import base64
import datetime
import gzip
import json
import logging
import math
import random
import sys
from collections.abc import Coroutine
from types import SimpleNamespace
from typing import Any
from unittest.mock import AsyncMock, Mock, patch

import bson
from bson import Binary, Decimal128, ObjectId
from bson.int64 import Int64

from skypixel.clients import hypixel, mojang
from skypixel.commands import item_views, itemdb

rng = random.Random(4321)

CATALOG: list[dict[str, Any]] = [
    {
        "id": "TEST_MEMENTO",
        "name": "Test Memento",
        "category": "MEMENTO",
        "material": "PAPER",
    },
    {
        "id": "SPOOKY_MEMENTO",
        "name": "§6Spooky *Memento*",
        "category": "MEMENTO",
        "material": "PAPER",
    },
    {
        "id": "LONG_MEMENTO",
        "name": "L" * 120,
        "category": "MEMENTO",
        "material": "PAPER",
    },
    {
        "id": "LONG_MEMENTO_2",
        "name": "L" * 120 + "x",
        "category": "MEMENTO",
        "material": "PAPER",
    },
    {"id": "NAMELESS_MEMENTO", "category": "MEMENTO", "material": "PAPER"},
    {
        "id": "EMPTY_NAME_MEMENTO",
        "name": "",
        "category": "MEMENTO",
        "material": "PAPER",
    },
    {
        "id": "ACCENT_MEMENTO",
        "name": "Mémento Élan 😀",
        "category": "MEMENTO",
        "material": "PAPER",
    },
]
CATALOG += [
    {
        "id": f"MEMENTO_{i:02d}",
        "name": f"Memento Number {i}",
        "category": "MEMENTO",
        "material": "PAPER",
    }
    for i in range(30)
]
CATALOG += [
    {
        "id": "TEST_HELMET",
        "name": "Test Helmet",
        "material": "LEATHER_HELMET",
        "category": "HELMET",
        "color": "1,2,3",
    },
    {
        "id": "TEST_CHESTPLATE",
        "name": "Test Chestplate",
        "material": "LEATHER_CHESTPLATE",
        "category": "CHESTPLATE",
        "color": "10,20,30",
    },
    {"id": "IRON_THING", "name": "Iron Thing", "material": "IRON_SWORD"},
    {"id": "CAKE_SOUL", "name": "Cake Soul", "material": "SKULL_ITEM"},
    {"id": "DUECES_BUILDER_CLAY", "name": "Builder's Clay", "material": "CLAY_BALL"},
]

PLAYERS = {
    "11111111111111111111111111111111": "Alpha_Player",
    "22222222222222222222222222222222": "*bold*",
    "33333333333333333333333333333333": "under_score",
    "44444444444444444444444444444444": "Plain",
}
UNKNOWN = [
    "99999999999999999999999999999999",
    "not-a-uuid",
    "88888888888888888888888888888888",
]


async def fake_bulk(identifiers: list[str]) -> dict[str, mojang.MojangPlayer]:
    return {
        uuid: mojang.MojangPlayer(PLAYERS[uuid], uuid)
        for uuid in identifiers
        if uuid in PLAYERS
    }


async def failing_bulk(identifiers: list[str]) -> dict[str, mojang.MojangPlayer]:
    raise RuntimeError("player api down")


def text(n: int) -> str:
    alphabet = "abcXYZ019 _*`~'\"\\\n§éß漢😀\x07"
    return "".join(rng.choice(alphabet) for _ in range(n))


def scalar() -> object:
    roll = rng.randrange(20)
    if roll == 0:
        return rng.randint(-5, 5)
    if roll == 1:
        return Int64(rng.randint(-(2**62), 2**62))
    if roll == 2:
        return rng.choice(
            [
                0.1,
                1.0,
                -0.0,
                1e20,
                1e16,
                1e15,
                123.456,
                1e-5,
                0.0001,
                2.5e-7,
                math.inf,
                -math.inf,
            ]
        )
    if roll == 3:
        return text(rng.choice([0, 3, 12]))
    if roll == 4:
        return rng.choice([True, False])
    if roll == 5:
        return None
    if roll == 6:
        return datetime.datetime(
            2020, 1, 2, 3, 4, rng.choice([0, 5]), rng.choice([0, 123000])
        )
    if roll == 7:
        return ObjectId(bytes(rng.randrange(256) for _ in range(12)))
    if roll == 8:
        return bytes(rng.randrange(256) for _ in range(rng.choice([0, 3, 6])))
    if roll == 9:
        return Binary(bytes(rng.randrange(256) for _ in range(16)), 4)
    if roll == 10:
        return Decimal128(rng.choice(["1.50", "0", "-12.5E+3", "NaN", "Infinity"]))
    if roll == 11:
        return float("nan")
    if roll == 12:
        return rng.randint(0, 2**31 - 1)
    if roll == 13:
        return "'quoted'"
    if roll == 14:
        return "both ' and \""
    return rng.choice(["word", "UPPER", "with space", "§aColored", ""])


def value(depth: int = 0) -> object:
    roll = rng.random()
    if depth < 3 and roll < 0.15:
        return [value(depth + 1) for _ in range(rng.choice([0, 1, 3]))]
    if depth < 3 and roll < 0.3:
        return {
            text(rng.choice([1, 5])).replace("\x00", ""): value(depth + 1)
            for _ in range(rng.choice([0, 1, 3]))
        }
    return scalar()


def timestamp() -> object:
    return rng.choice(
        [
            1700000000000,
            Int64(1700000123456),
            999,
            0,
            -5,
            1.7e12,
            True,
            False,
            {},
            {"$numberLong": "1"},
            None,
            "1700000000000",
            "missing",
        ]
    )


def set_maybe(doc: dict[str, Any], key: str, value: object) -> None:
    if value != "missing":
        doc[key] = value


def owner_uuid() -> object:
    return rng.choice(list(PLAYERS) + UNKNOWN)


def random_doc(index: int) -> dict[str, Any]:
    doc: dict[str, Any] = {"_id": f"item-{index:04d}"}
    if rng.random() < 0.03:
        doc["_id"] = ObjectId(bytes(rng.randrange(256) for _ in range(12)))
    item_id = rng.choice(
        [
            "TEST_MEMENTO",
            "TEST_HELMET",
            "TEST_CHESTPLATE",
            "IRON_THING",
            "CAKE_SOUL",
            "UNKNOWN_ITEM",
            "TEST_HELMET",
        ]
    )
    if rng.random() > 0.02:
        doc["itemId"] = item_id
    if rng.random() < 0.6:
        doc["friendlyName"] = rng.choice(
            ["§cFancy §lName", "Plain Name", "§6" + "N" * 300, "", "**Marked**"]
        )
    elif rng.random() < 0.03:
        doc["friendlyName"] = 42
    if rng.random() < 0.6:
        doc["coflUid"] = rng.choice(["cofl123", None, 77, ""])
    owners_roll = rng.random()
    if owners_roll < 0.1:
        doc["previousOwners"] = {}
    elif owners_roll < 0.15:
        pass
    else:
        owners = []
        for _ in range(rng.choice([0, 0, 1, 2, 5, 8])):
            owner: dict[str, Any] = {"owner": {"playerUuid": owner_uuid()}}
            set_maybe(owner, "start", timestamp())
            set_maybe(owner, "end", timestamp())
            owners.append(owner)
        doc["previousOwners"] = owners
    if rng.random() > 0.02:
        doc["currentOwner"] = {"playerUuid": owner_uuid()}
    set_maybe(doc, "start", timestamp())
    set_maybe(doc, "lastChecked", timestamp())
    extra_roll = rng.random()
    if extra_roll < 0.1:
        doc["extraAttributes"] = {}
    elif extra_roll < 0.8:
        extra = {
            text(rng.choice([3, 8])).replace("\x00", ""): value()
            for _ in range(rng.choice([1, 3, 6]))
        }
        if rng.random() < 0.3:
            extra["captured_date"] = rng.choice([1600000000000, 0, 5.5, True, "x"])
        if item_id == "CAKE_SOUL" and rng.random() < 0.7:
            extra["soul_durability"] = rng.choice([0, 3, 15, 16, 20])
        if rng.random() < 0.05:
            extra["long"] = "v" * 3000
        doc["extraAttributes"] = extra
    elif extra_roll < 0.82:
        doc["extraAttributes"] = None
    if rng.random() < 0.4:
        doc["enchantments"] = {
            name: rng.randint(1, 10)
            for name in rng.sample(
                ["sharpness", "growth", "protection", "ultimate_wise"],
                rng.randint(0, 3),
            )
        }
    if rng.random() < 0.3:
        doc["attributes"] = {
            name: rng.randint(1, 10)
            for name in rng.sample(
                ["mana_pool", "life_regeneration", "speed"], rng.randint(0, 2)
            )
        }
    created = rng.random()
    if created < 0.2:
        doc["createdAt"] = rng.choice([1600000000, 1600000000000, {}, True])
    elif created < 0.4:
        doc["created_at"] = rng.choice(
            [1600000000, 1600000000000, Int64(99_999_999_999), {}, 0, 5.0]
        )
    if rng.random() < 0.6:
        doc["rarity"] = rng.choice(
            ["COMMON", "LEGENDARY", "SPECIAL", "", "VERY_SPECIAL", "MYTHIC"]
        )
    if rng.random() < 0.3:
        doc["soulbound"] = rng.choice([True, False, "COOP"])
    if rng.random() < 0.3:
        doc["reforge"] = rng.choice(["Fabled", "", "Withered"])
    colour = rng.random()
    if colour < 0.3:
        doc["colour"] = rng.choice(["FF0000", "0a0b0c", "000000", "", "ABCDEF"])
        if rng.random() < 0.5:
            doc["exoticType"] = rng.choice(["CRYSTAL", "FAIRY", "", "OG_FAIRY"])
    elif colour < 0.32:
        doc["colour"] = "GGGGGG"
    if rng.random() < 0.3:
        doc["location"] = rng.choice(["inventory", "ender_chest", ""])
    if rng.random() < 0.5:
        doc["lore"] = [
            rng.choice(["§7Line one", "§aGreen §lBold", "", "x" * 2000])
            for _ in range(rng.choice([0, 1, 3]))
        ]
    return doc


FIXED_DOCS: list[dict[str, Any]] = [
    {
        "_id": "item",
        "coflUid": "cofl",
        "itemId": "TEST_MEMENTO",
        "friendlyName": "§cMemento",
        "rarity": "SPECIAL",
        "previousOwners": [],
        "currentOwner": {"playerUuid": "player"},
        "start": 1700000000000,
        "lastChecked": 1700000000000,
        "extraAttributes": {},
    },
    {
        "_id": "item",
        "itemId": "TEST_MEMENTO",
        "previousOwners": [{"owner": {"playerUuid": "old"}}],
        "currentOwner": {"playerUuid": "player"},
        "lastChecked": {},
    },
    {
        "_id": "full",
        "itemId": "TEST_HELMET",
        "friendlyName": "§dFairy's Helmet",
        "previousOwners": [
            {
                "owner": {"playerUuid": uuid},
                "start": 1600000000000 + i,
                "end": 1650000000000 + i,
            }
            for i, uuid in enumerate(list(PLAYERS) * 2)
        ],
        "currentOwner": {"playerUuid": "11111111111111111111111111111111"},
        "start": 1700000000000,
        "lastChecked": 1710000000000,
        "coflUid": "abc",
        "extraAttributes": {
            "id": "TEST_HELMET",
            "timestamp": 1600000000000,
            "nested": {"a": [1, 2.5, "x"]},
        },
        "enchantments": {"growth": 5},
        "attributes": {"mana_pool": 3},
        "createdAt": 1600000000,
        "rarity": "LEGENDARY",
        "soulbound": True,
        "reforge": "Fabled",
        "colour": "FF00FF",
        "exoticType": "FAIRY",
        "location": "inventory",
        "lore": ["§7A §lfine§r helmet", "", "§6§lLEGENDARY HELMET"],
    },
    {
        "_id": "soul",
        "itemId": "CAKE_SOUL",
        "friendlyName": "§dCake Soul",
        "previousOwners": [],
        "currentOwner": {"playerUuid": "22222222222222222222222222222222"},
        "extraAttributes": {
            "captured_player": "§b[MVP§c+§b] Someone",
            "captured_date": 1600000000000,
            "soul_durability": 3,
        },
    },
    {
        "_id": "missing-owner",
        "itemId": "TEST_MEMENTO",
        "previousOwners": [],
    },
    {
        "_id": "text-lore",
        "itemId": "TEST_MEMENTO",
        "currentOwner": {"playerUuid": "player"},
        "lore": "§aab§",
    },
    {
        "_id": "document-lore",
        "itemId": "TEST_MEMENTO",
        "currentOwner": {"playerUuid": "player"},
        "lore": {"§cfirst": 1, "second": 2},
    },
    {
        "_id": "bad-lore",
        "itemId": "TEST_MEMENTO",
        "currentOwner": {"playerUuid": "player"},
        "lore": ["ok", 5],
    },
    {
        "_id": "none-lore",
        "itemId": "TEST_MEMENTO",
        "currentOwner": {"playerUuid": "player"},
        "lore": None,
        "friendlyName": None,
    },
]


def b64(doc: dict[str, Any]) -> str:
    return base64.b64encode(bson.encode(doc)).decode()


def run[T](coro: Coroutine[object, object, T]) -> T:
    return asyncio.get_event_loop().run_until_complete(coro)


def error_name(exc: BaseException) -> str:
    return type(exc).__name__


def embed_case(raw: dict[str, Any], fail: bool) -> dict[str, Any]:
    doc = bson.decode(bson.encode(raw))
    out: dict[str, Any] = {"bson": b64(raw), "fail_lookup": fail}
    bulk = failing_bulk if fail else fake_bulk
    with patch.object(item_views.mojang, "bulk", side_effect=bulk):
        logger = logging.getLogger("skypixel.commands.item_views")
        logger.disabled = True
        try:
            out["embed"] = run(item_views.make_item_embed(doc)).to_dict()
        except Exception as exc:  # noqa: BLE001
            out["embed_error"] = error_name(exc)
        finally:
            logger.disabled = False

    async def build_view() -> list[Any]:
        # A disnake view needs a running event loop.
        return item_views.make_item_view(doc).to_components()

    try:
        out["view"] = run(build_view())
    except Exception as exc:  # noqa: BLE001
        out["view_error"] = error_name(exc)
    out["lore"] = lore_case(doc)
    return out


def make_cog(item_db: object, owner: bool = True) -> itemdb.ItemDBCog:
    bot = SimpleNamespace(
        services=SimpleNamespace(item_db=item_db),
        is_owner=AsyncMock(return_value=owner),
    )
    return itemdb.ItemDBCog(bot)  # type: ignore[arg-type]


def make_inter() -> Mock:
    return Mock(
        send=AsyncMock(),
        response=Mock(
            is_done=Mock(return_value=False),
            send_message=AsyncMock(),
            defer=AsyncMock(),
        ),
        author=Mock(),
        user="owner",
    )


def lore_case(doc: dict[str, Any]) -> dict[str, Any]:
    item_db = Mock(get_item=AsyncMock(return_value=doc))
    cog = make_cog(item_db)
    inter = Mock(
        component=Mock(custom_id="view_lore|x"),
        response=Mock(defer=AsyncMock()),
        send=AsyncMock(),
    )
    try:
        run(cog.on_button_click(inter))
    except Exception as exc:  # noqa: BLE001
        return {"error": error_name(exc)}
    kwargs = inter.send.call_args.kwargs
    return {
        "embed": kwargs["embed"].to_dict(),
        "ephemeral": kwargs.get("ephemeral", False),
    }


class Capture(logging.Handler):
    def __init__(self) -> None:
        super().__init__()
        self.messages: list[str] = []

    def emit(self, record: logging.LogRecord) -> None:
        self.messages.append(record.getMessage())


def capture_logs(name: str) -> Capture:
    handler = Capture()
    logger = logging.getLogger(name)
    logger.addHandler(handler)
    logger.setLevel(logging.DEBUG)
    logger.propagate = False
    return handler


def reply(inter: Mock) -> dict[str, Any]:
    """Return what the command sent: an error reply or a message."""
    if inter.response.send_message.call_args is not None:
        kwargs = inter.response.send_message.call_args.kwargs
        return {
            "error_title": kwargs["embed"].title,
            "ephemeral": kwargs.get("ephemeral", False),
        }
    if inter.send.call_args is None:
        return {}
    kwargs = inter.send.call_args.kwargs
    embeds = [kwargs["embed"]] if "embed" in kwargs else kwargs.get("embeds", [])
    out: dict[str, Any] = {"embeds": [embed.to_dict() for embed in embeds]}
    if kwargs.get("view") is not None:
        out["components"] = kwargs["view"].to_components()
    return out


RANKS = [None, "NON", "[VIP]", "[MVP+]", "[ADMIN]", "[ዞ]", "[PIG+++]"]
NAMES = [None, "Player", "a.b", "Some_Name", "x+y(z)", "Ünï"]


def search_cases() -> list[dict[str, Any]]:
    result_doc = FIXED_DOCS[2]
    cases: list[dict[str, Any]] = []
    for _ in range(160):
        command = rng.choice(
            [
                "clay-search",
                "basket-search",
                "elevator-search",
                "memento-search",
                "racinghelm-search",
                "spacehelm-search",
            ]
        )
        number = lambda: rng.choice([None, None, 0, 1, 42, -3, 2**40])  # noqa: E731
        if command in ("clay-search", "elevator-search", "spacehelm-search"):
            options = {
                "edition": number(),
                "sender_rank": rng.choice(RANKS),
                "sender_name": rng.choice(NAMES),
                "recipient_rank": rng.choice(RANKS),
                "recipient_name": rng.choice(NAMES),
            }
        elif command == "basket-search":
            options = {
                "edition": number(),
                "basket_player_rank": rng.choice(RANKS),
                "basket_player_name": rng.choice(NAMES),
            }
        elif command == "memento-search":
            options = {
                "memento": rng.choice(
                    [
                        None,
                        None,
                        "TEST_MEMENTO",
                        "test memento",
                        "§6Spooky *Memento*",
                        "nope",
                        "MEMENTO_05",
                        "memento number 7",
                        "NAMELESS_MEMENTO",
                        "l" * 120,
                    ]
                ),
                "edition": number(),
                "recipient_rank": rng.choice(RANKS),
                "recipient_name": rng.choice(NAMES),
                "recipient_id": rng.choice([None, "uuid-1"]),
            }
        else:
            options = {
                "auction": number(),
                "bid": number(),
                "price": number(),
                "buyer_rank": rng.choice(RANKS),
                "buyer_name": rng.choice(NAMES),
            }
        found = rng.random() < 0.6
        results = [bson.decode(bson.encode(result_doc))] if found else []
        item_db = Mock(search=AsyncMock(return_value=results), cache_items=Mock())
        cog = make_cog(item_db)
        inter = make_inter()
        handler = capture_logs("skypixel.commands.itemdb")
        method = {
            "clay-search": cog.clay_search_cmd,
            "basket-search": cog.basket_search_cmd,
            "elevator-search": cog.elevator_search_cmd,
            "memento-search": cog.memento_search_cmd,
            "racinghelm-search": cog.racinghelm_search_cmd,
            "spacehelm-search": cog.spacehelm_search_cmd,
        }[command]
        kwargs = {key: value for key, value in options.items() if value is not None}
        call_kwargs = dict(kwargs)
        if command == "memento-search":
            # The memento default is a commands.Param, which only disnake
            # turns into None.
            call_kwargs.setdefault("memento", None)
        with patch.object(item_views.mojang, "bulk", side_effect=fake_bulk):
            run(method.callback(cog, inter, **call_kwargs))
        logging.getLogger("skypixel.commands.itemdb").removeHandler(handler)
        cases.append(
            {
                "command": command,
                "options": kwargs,
                "found": found,
                "logs": handler.messages,
                "reply": reply(inter),
                "search_calls": len(item_db.search.await_args_list),
            }
        )
    return cases


OWNER_QUERIES = [
    '{"itemId": "TEST_MEMENTO", "extraAttributes.edition": 5}',
    '{"itemId": "TEST_MEMENTO"}',
    '{"itemId": ""}',
    '{"itemId": "X", "a": null}',
    '{"a": null}',
    "{}",
    "[]",
    "[1, 2]",
    "123",
    "null",
    '"text"',
    "abc-123",
    '  {"_id": "x"}  ',
    '{"_id": "x"} extra',
    '{"a": 1, "a": 2, "b": 3}',
    '{"a": NaN, "b": Infinity, "c": -Infinity}',
    '{"a": 1.5, "b": 1e400, "c": -0.0, "d": 10000000000000000000000}',
    '{"a": "\\u00e9\\ud83d\\ude00\\n\\t\\"q\\"", "\\u00a7": ["x", {"y": [true, false, null]}]}',
    '{"$where": "sleep(1000)"}',
    '{"a": 1e5, "b": 1E-7, "c": 12345678901234567890.0, "d": 0.1}',
    '{"a": [], "b": {}, "c": [[]], "d": {"e": {}}}',
    "{'single': 1}",
    '{"a": 1.}',
    '{"a": 01}',
    '{"a": -}',
    '{"a": 1e}',
    '﻿{"a": 1}',
    '{"a": "\x01"}',
    '{"a": 9223372036854775807, "b": -9223372036854775808}',
    '{"a": 9223372036854775808}',
    '{"itemId": 0}',
    '{"itemId": []}',
    '{"itemId": {"$in": []}}',
    "",
    " ",
]


def owner_cases() -> list[dict[str, Any]]:
    cases = []
    for query in OWNER_QUERIES:
        item_db = Mock(search=AsyncMock(return_value=[]), cache_items=Mock())
        cog = make_cog(item_db)
        inter = make_inter()
        handler = capture_logs("skypixel.commands.itemdb")
        error = None
        try:
            run(cog.search.callback(cog, inter, query))
        except Exception as exc:  # noqa: BLE001
            error = error_name(exc)
        logging.getLogger("skypixel.commands.itemdb").removeHandler(handler)
        cases.append(
            {
                "query": query,
                "logs": handler.messages,
                "reply": reply(inter),
                "error": error,
                "search_calls": len(item_db.search.await_args_list),
            }
        )
    return cases


def autocomplete_cases() -> list[dict[str, Any]]:
    cases = []
    for typed in [
        "",
        "memento",
        "MEMENTO_1",
        "spooky",
        "§6",
        "*",
        "l",
        "LONG",
        "élan",
        "😀",
        "nameless",
        "zzz",
        "number 2",
        "test",
    ]:
        result = run(itemdb.autocomplete_memento(None, typed))  # type: ignore[arg-type]
        cases.append(
            {
                "text": typed,
                "choices": [[name, value] for name, value in result.items()],
                "find": itemdb.find_memento(typed),
            }
        )
    return cases


class FakeCursor:
    def __init__(self, docs: list[dict[str, Any]]) -> None:
        self.docs = docs
        self.skip_value = 0
        self.sorts: list[Any] = []

    def sort(self, keys: object) -> FakeCursor:
        self.sorts.append(keys)
        return self

    def skip(self, value: int) -> FakeCursor:
        self.skip_value = value
        return self

    def limit(self, value: int) -> FakeCursor:
        return self

    async def next(self) -> dict[str, Any]:
        if self.skip_value >= len(self.docs):
            raise StopAsyncIteration
        return self.docs[self.skip_value]


def soul_doc(index: int) -> dict[str, Any]:
    return {
        "_id": f"soul-{index}",
        "itemId": "CAKE_SOUL",
        "friendlyName": "§dCake Soul",
        "previousOwners": [],
        "currentOwner": {"playerUuid": rng.choice(list(PLAYERS))},
        "extraAttributes": {
            "captured_player": "§b[MVP§c+§b] Someone",
            "captured_date": 1600000000000 - index,
            "soul_durability": index % 18,
        },
    }


def soul_cases() -> list[dict[str, Any]]:
    cases = []
    for i in range(40):
        ranks = rng.sample(
            ["NON", "[VIP]", "[MVP+]", "[ADMIN]", "[MVP++]", "[OWNER]"],
            rng.randint(0, 5),
        )
        results = {rank: rng.choice([1, 1, 2, 3, 7, 100]) for rank in ranks}
        if i == 0:
            results = {"NON": 1}
        if i == 1:
            results = {}
        if i == 2:
            results = {"[VIP]": 2, "NON": 5, "[MVP+]": 2, "[ADMIN]": 5}
        total = sum(results.values())
        available = rng.choice([total, total, max(total - 2, 0), 0, 1])
        docs = [
            bson.decode(bson.encode(soul_doc(index)))
            for index in range(min(available, 12))
        ]
        options = {
            "captured_rank": rng.choice(RANKS),
            "captured_player": rng.choice(NAMES),
            "captured_by_rank": rng.choice(RANKS),
            "captured_by_name": rng.choice(NAMES),
            "cake_owner_rank": rng.choice(RANKS),
            "cake_owner_name": rng.choice(NAMES),
        }
        kwargs = {key: value for key, value in options.items() if value is not None}
        cursor = FakeCursor(docs)
        item_db = Mock(
            search_souls=AsyncMock(return_value=results),
            find_one=AsyncMock(return_value=docs[0] if docs else None),
            find=Mock(return_value=cursor),
        )
        cog = make_cog(item_db)
        inter = make_inter()
        handler = capture_logs("skypixel.commands.itemdb")
        moves = [rng.choice([1, 1, -1, 3, -5]) for _ in range(rng.choice([0, 3, 6]))]
        pages: list[dict[str, Any]] = []
        with patch.object(item_views.mojang, "bulk", side_effect=fake_bulk):
            run(cog.soul_search_cmd.callback(cog, inter, **kwargs))
            # Read the reply now. The page moves below change the view.
            first_reply = reply(inter)
            sent = inter.send.call_args.kwargs
            view = sent.get("view")
            if view is not None:
                for move in moves:
                    press = Mock(
                        response=Mock(defer=AsyncMock()),
                        edit_original_message=AsyncMock(),
                    )
                    button = view.next if move > 0 else view.previous
                    for _ in range(abs(move)):
                        run(button.callback(press))
                    edit = press.edit_original_message.call_args.kwargs
                    pages.append(
                        {
                            "move": move,
                            "embeds": [embed.to_dict() for embed in edit["embeds"]],
                            "components": edit["view"].to_components(),
                            "index": view.index,
                            "count": view.count,
                        }
                    )
                view.stop()
        logging.getLogger("skypixel.commands.itemdb").removeHandler(handler)
        query = item_db.search_souls.await_args.args[0]
        cases.append(
            {
                "options": kwargs,
                "results": [[rank, count] for rank, count in results.items()],
                "docs": [base64.b64encode(bson.encode(doc)).decode() for doc in docs],
                "query": json.loads(json.dumps(query)),
                "logs": handler.messages,
                "reply": first_reply,
                "find_one_calls": len(item_db.find_one.await_args_list),
                "sorts": [json.loads(json.dumps(sort)) for sort in cursor.sorts[:1]],
                "pages": pages,
            }
        )
    return cases


def main() -> None:
    # add_footer picks a random footer. Seed it so the footers repeat between
    # runs. disnake's random custom ids still change; the Go test ignores them.
    random.seed(1)
    asyncio.set_event_loop(asyncio.new_event_loop())
    hypixel.initialize(CATALOG)  # type: ignore[arg-type]
    docs = list(FIXED_DOCS) + [random_doc(i) for i in range(400)]
    embed_cases = [embed_case(doc, fail=False) for doc in docs]
    embed_cases += [embed_case(doc, fail=True) for doc in docs[:3]]
    golden = {
        "catalog": CATALOG,
        "players": PLAYERS,
        "embeds": embed_cases,
        "searches": search_cases(),
        "owner": owner_cases(),
        "autocomplete": autocomplete_cases(),
        "souls": soul_cases(),
    }
    data = json.dumps(golden, ensure_ascii=False, allow_nan=False).encode()
    with open(sys.argv[1], "wb") as file:
        file.write(gzip.compress(data, mtime=0))


if __name__ == "__main__":
    main()
