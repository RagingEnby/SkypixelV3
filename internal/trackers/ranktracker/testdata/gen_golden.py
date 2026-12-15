"""Write golden.json: what the Python rank tracker builds for the same input.

Run from the repository root with the project's Python:

    .venv/bin/python internal/trackers/ranktracker/testdata/gen_golden.py

The random credit footer text is replaced with "<credit>"; the Go test checks
that its footer is one of the credit footers and does the same.
"""

import asyncio
import json
import sys
from pathlib import Path
from unittest.mock import AsyncMock, patch

ROOT = Path(__file__).resolve().parents[4]
sys.path.insert(0, str(ROOT))

import tests.support as support  # noqa: E402  (sets the test environment)
from skypixel import subscriptions  # noqa: E402
from skypixel.trackers import ranktracker  # noqa: E402

RANK_CHANNELS = {
    "youtube": {1: "<@&11>", 2: ""},
    "staff": {2: "<@&22>", 3: "<@&33>"},
    "mojang": {4: ""},
    "special": {5: "<@&55>", 1: "<@&99>"},
}

RANKS = [
    "youtube",
    "staff",
    "STAFF",
    "Staff",
    "pig_plus_plus_plus",
    "innit",
    "events",
    "mojang",
    "mcp",
    "mvp_plus_plus",
    "vip_plus",
    "normal",
    "game_master",
    "admin",
    "owner",
    "_plus_",
    "",
    "ünïcode_plus",
]

NAMES = [
    "Player",
    "_under_score_",
    "*star*",
    "a~b|c",
    "`tick`",
    "> quote",
    "name\\slash",
]


def footer_free(embed: dict) -> dict:
    footer = embed.get("footer")
    if footer is not None:
        footer["text"] = "<credit>"
    return embed


def alert_dicts(alerts: list) -> list:
    out = []
    for alert in alerts:
        payload = json.loads(alert.payload())
        payload["embeds"] = [footer_free(embed) for embed in payload.get("embeds", [])]
        out.append(
            {
                "channel_id": alert.channel_id,
                "thread_id": alert.thread_id,
                "payload": payload,
            }
        )
    return out


def event_cases(cog: ranktracker.RankTrackerCog) -> list:
    cases = []
    for name in NAMES:
        for rank in ("youtube", "staff", "pig_plus_plus_plus", "events"):
            cases.append(
                {
                    "kind": "add",
                    "args": ["uuid-" + rank, name, rank],
                    "alerts": alert_dicts(cog.on_rank_add("uuid-" + rank, name, rank)),
                }
            )
            cases.append(
                {
                    "kind": "remove",
                    "args": ["uuid-" + rank, name, rank],
                    "alerts": alert_dicts(
                        cog.on_rank_remove("uuid-" + rank, name, rank)
                    ),
                }
            )
            cases.append(
                {
                    "kind": "name",
                    "args": ["uuid-" + rank, name, name + "2", rank],
                    "alerts": alert_dicts(
                        cog.on_name_change("uuid-" + rank, name, name + "2", rank)
                    ),
                }
            )
    for before, after in (
        ("youtube", "staff"),
        ("staff", "youtube"),
        ("events", "mcp"),
        ("youtube", "special"),
        ("mojang", "innit"),
    ):
        cases.append(
            {
                "kind": "change",
                "args": ["uuid", "*Name*", before, after],
                "alerts": alert_dicts(
                    cog.on_rank_change("uuid", "*Name*", before, after)
                ),
            }
        )
    return cases


def player(i: int) -> str:
    return f"{i:032x}"


async def poll_case() -> dict:
    """One poll with every kind of change, saved alerts and state included."""
    cog = ranktracker.RankTrackerCog(support.make_bot())
    before = {
        player(i): {"rank": rank, "name": f"P{i}"}
        for i, rank in enumerate(
            ["youtube", "youtube", "staff", "staff", "mojang", "innit", "events", "mcp"]
        )
    }
    cog.data.data = dict(before)
    after_lists = {
        "staff": [
            {"id": player(0), "name": "P0"},
            {"id": player(2), "name": "P2_renamed"},
            {"id": player(20), "name": "New*Staff"},
        ],
        "youtube": [
            {"id": player(1), "name": "P1"},
            {"id": player(21), "name": "Tuber"},
        ],
        "mojang": [{"id": player(4), "name": "P4"}],
        "innit": [{"id": player(5), "name": "P5"}],
        "events": [{"id": player(7), "name": "P7x"}],
        "pig_plus_plus_plus": [{"id": player(22), "name": "Pig"}],
    }
    with (
        patch.object(cog, "do_watchlist", new_callable=AsyncMock),
        patch.object(
            ranktracker.http,
            "get_json",
            new_callable=AsyncMock,
            return_value=after_lists,
        ),
        patch.object(ranktracker, "edit_stat_channels", new_callable=AsyncMock),
        patch.object(ranktracker, "RANK_LIST_CACHE", None),
        patch.object(ranktracker, "RANK_LIST_CACHE_TIME", 0.0),
    ):
        await cog.poll()
    return {
        "before": before,
        "lists": after_lists,
        "alerts": alert_dicts(support.queued_alerts(cog.bot.database)),
        "state": cog.data.to_dict(),
    }


def shrunken_cases() -> list:
    def ranks(*counts: tuple[str, int]) -> dict:
        out = {}
        i = 0
        for rank, count in counts:
            for _ in range(count):
                out[player(i)] = {"rank": rank, "name": f"P{i}"}
                i += 1
        return out

    pairs = [
        (ranks(("youtube", 6)), ranks(("youtube", 1))),
        (ranks(("youtube", 6)), ranks(("youtube", 3))),
        (ranks(("youtube", 6)), ranks(("youtube", 2))),
        (ranks(("youtube", 5)), ranks(("youtube", 2))),
        (ranks(("youtube", 5)), ranks(("youtube", 3))),
        (ranks(("youtube", 4)), {}),
        (ranks(("staff", 10), ("youtube", 7)), ranks(("staff", 4))),
        (ranks(("mojang", 1)), {}),
        ({}, ranks(("youtube", 6))),
    ]
    return [
        {
            "before": before,
            "after": after,
            "shrunken": ranktracker.shrunken_ranks(before, after),
        }
        for before, after in pairs
    ]


def main() -> None:
    subscriptions.install(subscriptions.Subscriptions(rank=RANK_CHANNELS))
    with patch("skypixel.embed_utils.random.choice", side_effect=lambda seq: seq[0]):
        cog = ranktracker.RankTrackerCog(support.make_bot())
        golden = {
            "format_rank": {rank: ranktracker.format_rank(rank) for rank in RANKS},
            "rank_channels": {
                rank: [[cid, ping] for cid, ping in channels.items()]
                for rank, channels in RANK_CHANNELS.items()
            },
            "events": event_cases(cog),
            "poll": asyncio.run(poll_case()),
            "shrunken": shrunken_cases(),
        }
    out = Path(__file__).with_name("golden.json")
    out.write_text(json.dumps(golden, indent=1, ensure_ascii=False) + "\n")


if __name__ == "__main__":
    main()
