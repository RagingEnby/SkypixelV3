"""Write golden cases for internal/trackers/auctionhouse from the Python tracker.

Run from the repo root with the project venv:
    python internal/trackers/auctionhouse/testdata/gen_golden.py \
        internal/trackers/auctionhouse/testdata/golden.json

Each alert case runs AuctionTrackerCog.process_auction on one auction and
item with the player and rank lookups patched, and records the alerts it
returns, the documents it queues for upload, and the log lines. The cases
from tests/test_auction_alerts.py come first, so the Go test can also compare
them with tests/fixtures/auction_alerts.json.
"""

import asyncio
import json
import logging
import math
import sys
from types import SimpleNamespace
from unittest.mock import AsyncMock, patch

import tests.support as support
from skypixel import formatting
from skypixel.storage.database import Alert
from skypixel.trackers import auctionhouse, ranktracker
from tests.test_auction_alerts import CASES, POI, SELLER, auction, item


class Recorder(logging.Handler):
    def __init__(self) -> None:
        super().__init__(level=logging.DEBUG)
        self.lines: list[list[str]] = []

    def emit(self, record: logging.LogRecord) -> None:
        if record.levelno >= logging.WARNING:
            self.lines.append([record.levelname, record.getMessage()])


def case(
    auction_fields: dict,
    item_value: dict,
    *,
    player: str | None = "Seller",
    rankname: str | None = "§c[ADMIN] Special",
    poi: tuple[str, ...] = (POI,),
    new: bool = True,
) -> dict:
    return {
        "auction": auction_fields,
        "item": item_value,
        "player": player,
        "rankname": rankname,
        "poi": list(poi),
        "new": new,
    }


EXTRA: dict[str, dict] = {
    "leather_low_24_bits": case(
        {
            "uuid": "a",
            "item_name": "Boots",
            "bin": True,
            "starting_bid": 1,
            "auctioneer": "b" * 32,
        },
        {
            "tag": {
                "display": {"color": 0x1123456},
                "ExtraAttributes": {"uuid": "i", "id": "TEST_HELMET"},
            }
        },
    ),
    "name_lookup_fails": case(auction(), item({"modifier": "strong"}), player=None),
    "rank_fails_username_ok": case(auction(auctioneer=POI), item(), rankname=None),
    "rank_and_username_fail": case(
        auction(auctioneer=POI), item(), rankname=None, player=None
    ),
    "float_prices_and_end": case(
        auction(bin=False, starting_bid=1234.5, end=1_700_000_000_123.0),
        item({"originTag": "ITEM_MENU"}),
    ),
    "small_float_price": case(
        auction(starting_bid=5.0), item({"originTag": "ITEM_MENU"})
    ),
    "big_int_price": case(
        auction(starting_bid=999_999_999), item({"originTag": "ITEM_MENU"})
    ),
    "negative_end": case(auction(bin=False, end=-1), item({"originTag": "ITEM_MENU"})),
    "infinite_end": case(
        auction(bin=False, end=math.inf), item({"originTag": "ITEM_MENU"})
    ),
    "nan_price": case(auction(starting_bid=math.nan), item({"originTag": "ITEM_MENU"})),
    "int_item_name": case(auction(item_name=12345), item({"originTag": "ITEM_MENU"})),
    "null_item_name": case(auction(item_name=None), item({"originTag": "ITEM_MENU"})),
    "empty_item_name": case(auction(item_name=""), item({"originTag": "ITEM_MENU"})),
    "missing_tier": case(
        {k: v for k, v in auction().items() if k != "tier"},
        item({"originTag": "ITEM_MENU"}),
    ),
    "unknown_tier": case(auction(tier="WEIRD"), item({"originTag": "ITEM_MENU"})),
    "number_tier": case(auction(tier=5), item({"originTag": "ITEM_MENU"})),
    "number_auctioneer": case(
        auction(auctioneer=123), item({"originTag": "ITEM_MENU"})
    ),
    "missing_uuid": case(
        {k: v for k, v in auction().items() if k != "uuid"},
        item({"originTag": "ITEM_MENU"}),
    ),
    "number_uuid": case(auction(uuid=77), item({"originTag": "ITEM_MENU"})),
    "item_without_uuid": case(
        auction(), {"tag": {"ExtraAttributes": {"id": "X", "originTag": "ITEM_MENU"}}}
    ),
    "not_new": case(auction(), item({"originTag": "ITEM_MENU"}), new=False),
    "missing_bin": case(
        {k: v for k, v in auction().items() if k != "bin"},
        item({"originTag": "ITEM_MENU"}),
    ),
    "semi_og_number_modifier": case(
        auction(category="accessories"), item({"modifier": 5})
    ),
    "semi_og_none_modifier": case(
        auction(category="accessories"), item({"modifier": "none"})
    ),
    "og_reforge_compound_modifier": case(auction(), item({"modifier": {"a": 1}})),
    "origin_tag_number": case(auction(), item({"originTag": 5})),
    "dyed_exotic": case(auction(), item({"dye_item": "DYE_JADE"}, color=0)),
    "seymour_jacket": case(auction(), item({"id": "CASHMERE_JACKET"}, color=0xABCDEF)),
    "seymour_trousers": case(auction(), item({"id": "SATIN_TROUSERS"}, color=0x1F0030)),
    "seymour_shoes": case(auction(), item({"id": "OXFORD_SHOES"}, color=0x330066)),
    "exotic_crystal": case(auction(), item(color=0x1F0030)),
    "exotic_fairy": case(auction(), item(color=0x330066)),
    "exotic_other": case(auction(), item(color=0xABCDEF)),
    "exotic_default_color": case(auction(), item(color=0x010203)),
    "exotic_negative_color": case(auction(), item(color=-1)),
    "cake_soul_blue_no_ping": case(
        auction(starting_bid=6_000_000), item({"id": "CAKE_SOUL"}, Damage=4)
    ),
    "cake_soul_red_only_red_ping": case(
        auction(starting_bid=7_000_000),
        item({"id": "CAKE_SOUL", "cake_owner": "§cRed§r"}, Damage=1),
    ),
    "cake_soul_owner_number": case(
        auction(), item({"id": "CAKE_SOUL", "cake_owner": 5})
    ),
    "cake_soul_bad_damage": case(auction(), item({"id": "CAKE_SOUL"}, Damage=99)),
    "cake_soul_auction_with_dye": case(
        auction(bin=False, starting_bid=10), item({"id": "CAKE_SOUL"}, Damage=15)
    ),
    "edition_text_timestamp": case(
        auction(),
        item(
            {
                "edition": 5_000_000,
                "recipient_name": "§a_Under*score",
                "timestamp": "12/25/20 3:04 PM",
            }
        ),
    ),
    "edition_zero": case(auction(), item({"edition": 0, "basket_edition": 9})),
    "edition_negative": case(auction(), item({"edition": -3})),
    "edition_float": case(auction(), item({"edition": 2.5})),
    "edition_empty_text": case(auction(), item({"edition": ""})),
    "recipient_number": case(auction(), item({"edition": 3, "recipient_name": 7})),
    "old_item_milliseconds": case(
        auction(starting_bid=100_000_000), item({"timestamp": 1_500_000_000_000})
    ),
    "old_item_too_expensive": case(
        auction(starting_bid=100_000_001), item({"timestamp": 1_500_000_000})
    ),
    "old_item_negative_timestamp": case(auction(), item({"timestamp": -5})),
    "old_item_missing_price": case(
        {k: v for k, v in auction().items() if k != "starting_bid"},
        item({"timestamp": 1_500_000_000}),
    ),
    "old_item_text_price": case(
        auction(starting_bid="cheap"), item({"timestamp": 1_500_000_000})
    ),
    "bad_timestamp_text": case(auction(), item({"timestamp": "yesterday"})),
    "float_timestamp": case(auction(), item({"timestamp": 1.5e9})),
    "categories_mixed": case(
        auction(categories=[1, {"a": 1}, "accessories"]), item({"modifier": "rich"})
    ),
    "categories_not_list": case(
        auction(categories="accessories"), item({"modifier": "rich"})
    ),
    "tag_not_compound": case(auction(), {"tag": "x"}),
    "display_not_compound": case(
        auction(),
        {
            "tag": {
                "display": 5,
                "ExtraAttributes": {"uuid": "i", "originTag": "ITEM_MENU"},
            }
        },
    ),
    "color_not_number": case(auction(), item({"originTag": "ITEM_MENU"}, color="red")),
    "missing_auctioneer": case(
        {k: v for k, v in auction().items() if k != "auctioneer"}, item()
    ),
    "list_auctioneer": case(auction(auctioneer=["x"]), item()),
    "no_item_id": case(
        auction(), {"tag": {"ExtraAttributes": {"uuid": "i", "originTag": "ITEM_MENU"}}}
    ),
    "number_item_id": case(auction(), item({"id": 42, "originTag": "ITEM_MENU"})),
    "auction_has_item_data_and_id": case(
        {"_id": "old", "item_data": "old", **auction(), "item_bytes": "raw"},
        item({"originTag": "ITEM_COMMAND"}),
    ),
    "unicode_name": case(
        auction(item_name="§6✪ Hyperion ✪"), item({"modifier": "hurtful"})
    ),
}


def describe_alert(alert: Alert) -> dict:
    return {
        "channel_id": alert.channel_id,
        "thread_id": alert.thread_id,
        "content": alert.content,
        "embeds": list(alert.embeds),
    }


async def run_case(spec: dict) -> dict:
    cog = auctionhouse.AuctionTrackerCog(support.make_bot())
    player = spec["player"]
    rankname = spec["rankname"]
    mojang_get = (
        AsyncMock(return_value=SimpleNamespace(name=player))
        if player is not None
        else AsyncMock(side_effect=ValueError("no player"))
    )
    rank_get = (
        AsyncMock(return_value=rankname)
        if rankname is not None
        else AsyncMock(side_effect=ValueError("no rank"))
    )
    recorder = Recorder()
    auctionhouse.logger.addHandler(recorder)
    try:
        with (
            patch.object(auctionhouse.mojang, "get", mojang_get),
            patch.object(ranktracker, "get_rankname", rank_get),
            patch.object(ranktracker, "POI_UUIDS", set(spec["poi"])),
        ):
            alerts = await cog.process_auction(
                json.loads(json.dumps(spec["auction"])),
                json.loads(json.dumps(spec["item"])),
                new=spec["new"],
            )
    finally:
        auctionhouse.logger.removeHandler(recorder)
    return {
        **spec,
        "alerts": [describe_alert(alert) for alert in alerts],
        "uploads": cog.active_uploads.docs,
        "logs": recorder.lines,
    }


def python_text(value: object) -> str:
    return str(value)


def numerize_result(value: int | float) -> dict:
    try:
        return {"text": formatting.numerize(value)}
    except (ValueError, OverflowError) as error:
        return {"error": type(error).__name__}


PAGES = [
    '{"lastUpdated": 5, "auctions": []}',
    '{"lastUpdated": 5, "totalPages": 3, "auctions": [{"start": 1}, {"start": 2.5}]}',
    '{"lastUpdated": true, "auctions": []}',
    '{"lastUpdated": 5.0, "auctions": []}',
    '{"lastUpdated": "5", "auctions": []}',
    '{"auctions": []}',
    '{"lastUpdated": 5}',
    '{"lastUpdated": 5, "auctions": {}}',
    '{"lastUpdated": 5, "auctions": [1]}',
    '{"lastUpdated": 5, "auctions": [{}, []]}',
    '{"lastUpdated": 5, "auctions": [], "totalPages": "3"}',
    '{"lastUpdated": 5, "auctions": [], "totalPages": 3.0}',
    '{"lastUpdated": 5, "auctions": [], "totalPages": null}',
    '{"lastUpdated": 5, "auctions": [{"a": 1}], "auctions": []}',
    '{"lastUpdated": 1, "lastUpdated": 7, "auctions": []}',
    '{"success": false}',
    "[]",
    "5",
    '"text"',
    "null",
    '{"lastUpdated": 5, "auctions": [{"start": NaN, "x": [Infinity, -Infinity]}]}',
    '{"lastUpdated": 5, "auctions": []',
    '{"lastUpdated": 5, "auctions": [],}',
    '{"lastUpdated": 05, "auctions": []}',
    '{"lastUpdated": 5, "auctions": ["\\ud83d\\ude00"]}',
    '{"lastUpdated": 5, "auctions": [{"k": "\\x"}]}',
    '{"lastUpdated": 5, "auctions": [{"k": "a\tb"}]}',
    '  {"lastUpdated": 5, "auctions": []}  \n',
    '{"lastUpdated": 5, "auctions": []} x',
    '{"lastUpdated": -0, "auctions": [{"start": 1e2, "last_updated": -1.5E-3}]}',
]


def page_result(text: str) -> dict:
    try:
        data = json.loads(text)
    except json.JSONDecodeError:
        return {"error": "json"}
    try:
        page = auctionhouse.validate_auctions(data)
    except ValueError as error:
        return {"error": str(error)}
    return {
        "lastUpdated": page["lastUpdated"],
        "totalPages": page.get("totalPages"),
        "count": len(page["auctions"]),
    }


VALUES = [
    None,
    True,
    False,
    0,
    -12,
    2**63 - 1,
    1.0,
    1.5e300,
    1e-7,
    -0.0,
    "text",
    "it's",
    'say "hi"',
    "both ' and \"",
    "tab\tnewline\n",
    "\x00\x1f\x7f",
    "é漢😀",
    [],
    [1, "a", None, 2.5, [True]],
    {},
    {"a": 1, "b": [{"c": "d"}], "e's": None},
]

FLOATS = [
    0.0,
    -0.0,
    1.0,
    999.0,
    1000.0,
    1999.5,
    -1.0,
    -999.0,
    -1000.5,
    1_700_000_000_123.0,
    1.7e12,
    1e300,
    -1e300,
    5e-324,
    -5e-324,
    0.1,
    2.5e15 + 0.5,
    math.inf,
    -math.inf,
    math.nan,
]

NUMBERS = [
    0,
    999,
    1000,
    -1000,
    999_999,
    1_234_567,
    10**15,
    0.5,
    5.0,
    999.9,
    999.99999,
    1000.0,
    1234.5,
    999_999.5,
    1e18,
    -2500.0,
    math.inf,
    -math.inf,
    math.nan,
]

TITLES = [
    "og fairy",
    "dark green",
    "light_blue",
    "SPOOK",
    "mIxEd cAsE",
    "a1b2 c3",
    "o'neil",
    "élan vital",
    "",
    "  spaced  out ",
]


async def build() -> dict[str, object]:
    cases = {}
    for name, (case_auction, case_item) in CASES.items():
        cases[name] = await run_case(case(case_auction, case_item))
    for name, spec in EXTRA.items():
        cases[name] = await run_case(spec)
    golden = {
        "seller": SELLER,
        "poi": POI,
        "fixture_cases": list(CASES),
        "cases": cases,
        "pages": [[text, page_result(text)] for text in PAGES],
        "values": [[value, str(value), repr(value)] for value in VALUES],
        "floor_div": [[value, str(value // 1000)] for value in FLOATS],
        "numerize": [[value, numerize_result(value)] for value in NUMBERS],
        "titles": [[text, text.title()] for text in TITLES],
    }
    return golden


def main(path: str) -> None:
    golden = asyncio.run(build())
    with open(path, "w", encoding="utf-8") as file:
        json.dump(golden, file, indent=1, ensure_ascii=False)
        file.write("\n")


if __name__ == "__main__":
    main(sys.argv[1])
