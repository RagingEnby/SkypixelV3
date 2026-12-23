"""Time one Python rank poll over the fixture that BenchmarkPoll uses.

Run from the repository root with the project's Python:

    .venv/bin/python internal/trackers/ranktracker/testdata/bench_poll.py

The lists are decoded from JSON inside the timed call, as the Go poll
decodes them from its HTTP response. The watchlist scan and the stat
channel renames are patched out; the Go benchmark has no watched players
and no channels.
"""

import asyncio
import json
import statistics
import sys
import time
from pathlib import Path
from unittest.mock import AsyncMock, patch

ROOT = Path(__file__).resolve().parents[4]
sys.path.insert(0, str(ROOT))

import tests.support as support  # noqa: E402  (sets the test environment)
from skypixel import subscriptions  # noqa: E402
from skypixel.trackers import ranktracker  # noqa: E402

PLAYERS = 5000
NEW = 50
RANKS = ["youtube", "staff", "pig_plus_plus_plus", "innit", "events", "mojang", "mcp"]
RANK_CHANNELS = {
    "youtube": {1: "<@&11>", 2: ""},
    "staff": {2: "<@&22>", 3: "<@&33>"},
    "mojang": {4: ""},
    "special": {5: "<@&55>", 1: "<@&99>"},
}
RUNS = 20


def uuid(i: int) -> str:
    return f"{i:032x}"


def fixture() -> tuple[dict, bytes]:
    before = {}
    lists: dict[str, list] = {rank: [] for rank in RANKS}
    for i in range(PLAYERS):
        rank = RANKS[i % len(RANKS)]
        name = f"Player{i}"
        before[uuid(i)] = {"rank": rank, "name": name}
        if i % 100 == 1:
            lists[RANKS[(i + 1) % len(RANKS)]].append({"id": uuid(i), "name": name})
        elif i % 100 == 2:
            lists[rank].append({"id": uuid(i), "name": f"Renamed{i}"})
        elif i % 100 == 3:
            pass
        else:
            lists[rank].append({"id": uuid(i), "name": name})
    for i in range(PLAYERS, PLAYERS + NEW):
        lists[RANKS[i % len(RANKS)]].append({"id": uuid(i), "name": f"Player{i}"})
    return before, json.dumps(lists).encode()


async def one_poll(before: dict, body: bytes) -> tuple[float, int, int]:
    cog = ranktracker.RankTrackerCog(support.make_bot())
    cog.data.data = dict(before)
    with (
        patch.object(cog, "do_watchlist", new_callable=AsyncMock),
        patch.object(
            ranktracker.http,
            "get_json",
            new_callable=AsyncMock,
            side_effect=lambda *a, **k: json.loads(body),
        ),
        patch.object(ranktracker, "edit_stat_channels", new_callable=AsyncMock),
        patch.object(ranktracker, "RANK_LIST_CACHE", None),
        patch.object(ranktracker, "RANK_LIST_CACHE_TIME", 0.0),
    ):
        start = time.perf_counter()
        await cog.poll()
        elapsed = time.perf_counter() - start
    alerts = len(support.queued_alerts(cog.bot.database))
    return elapsed, alerts, len(cog.data.to_dict())


async def main() -> None:
    subscriptions.install(subscriptions.Subscriptions(rank=RANK_CHANNELS))
    before, body = fixture()
    times = []
    for _ in range(RUNS):
        elapsed, alerts, saved = await one_poll(before, body)
        times.append(elapsed)
    print(f"{alerts} alerts queued, {saved} players saved")
    print(
        f"{RUNS} polls: median {statistics.median(times) * 1000:.1f} ms, "
        f"min {min(times) * 1000:.1f} ms, max {max(times) * 1000:.1f} ms"
    )


if __name__ == "__main__":
    asyncio.run(main())
