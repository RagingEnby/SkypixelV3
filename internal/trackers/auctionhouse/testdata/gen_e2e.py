"""Record what the Python tracker does with a realistic auction page.

The page comes from the Go test helper benchPage, which builds 1000
auctions with real gzipped NBT item data. Run from the repo root with the
project venv:

    AUCTION_BENCH_PAGE=/tmp/auction-page.json \
        go test -run TestWriteBenchPage ./internal/trackers/auctionhouse/
    python internal/trackers/auctionhouse/testdata/gen_e2e.py \
        /tmp/auction-page.json internal/trackers/auctionhouse/testdata/e2e.json

The script runs AuctionTrackerCog.active_scanner once on the page with the
player and rank lookups patched, and writes the alerts it saves, a digest of
each document it queues for upload, and the log lines. It then times more
scans of the same page and prints the median, for comparison with
BenchmarkScan in the Go package.
"""

import asyncio
import hashlib
import json
import logging
import statistics
import sys
import time
from types import SimpleNamespace
from unittest.mock import AsyncMock, patch

import tests.support as support
from skypixel.storage.database import Alert
from skypixel.trackers import auctionhouse, ranktracker

# These match benchPOI, benchUpdated and benchCursor in benchpage_test.go.
POI = "c" * 32
UPDATED = 1_765_400_000_000
CURSOR = UPDATED - 30_000
TIMED_RUNS = 7


class Recorder(logging.Handler):
    def __init__(self) -> None:
        super().__init__(level=logging.DEBUG)
        self.lines: list[list[str]] = []

    def emit(self, record: logging.LogRecord) -> None:
        if record.levelno >= logging.WARNING:
            self.lines.append([record.levelname, record.getMessage()])


def digest(doc: object) -> str:
    """Hash the compact JSON of an upload document, keys in order."""
    text = json.dumps(doc, separators=(",", ":"))
    return hashlib.sha256(text.encode("ascii")).hexdigest()


def describe_alert(alert: Alert) -> dict:
    return {
        "channel_id": alert.channel_id,
        "thread_id": alert.thread_id,
        "content": alert.content,
        "embeds": list(alert.embeds),
    }


def make_cog() -> tuple[auctionhouse.AuctionTrackerCog, list]:
    """Return a cog at the test cursor and the list its saved alerts go to."""
    cog = auctionhouse.AuctionTrackerCog(support.make_bot())
    cog.last_scanned_active = CURSOR
    saved: list = []
    save_cursors = cog.save_cursors

    async def save(alerts: list[Alert] | None = None) -> None:
        saved.extend(alerts or [])
        await save_cursors(alerts)

    cog.save_cursors = save
    return cog, saved


async def record(text: bytes) -> tuple[dict[str, object], list[float]]:
    """Scan the page once for the result, then time more scans of it."""

    async def get_active_auctions(page: int = 0) -> auctionhouse.AuctionPage:
        if page != 0:
            raise AssertionError(f"the scan read page {page}")
        return auctionhouse.validate_auctions(json.loads(text))

    recorder = Recorder()
    auctionhouse.logger.addHandler(recorder)
    with (
        patch.object(auctionhouse, "get_active_auctions", get_active_auctions),
        patch.object(
            auctionhouse.mojang,
            "get",
            AsyncMock(return_value=SimpleNamespace(name="Seller")),
        ),
        patch.object(
            ranktracker, "get_rankname", AsyncMock(return_value="§c[ADMIN] Special")
        ),
        patch.object(ranktracker, "POI_UUIDS", {POI}),
    ):
        cog, saved = make_cog()
        await cog.active_scanner()
        auctionhouse.logger.removeHandler(recorder)
        result = {
            "page_sha256": hashlib.sha256(text).hexdigest(),
            "cursor": CURSOR,
            "alerts": [describe_alert(alert) for alert in saved],
            "uploads": [[doc["_id"], digest(doc)] for doc in cog.active_uploads.docs],
            "logs": recorder.lines,
        }

        times: list[float] = []
        for _ in range(TIMED_RUNS):
            cog, _ = make_cog()
            started = time.perf_counter()
            await cog.active_scanner()
            times.append(time.perf_counter() - started)
    return result, times


def main(page_path: str, out_path: str) -> None:
    with open(page_path, "rb") as file:
        text = file.read()
    result, times = asyncio.run(record(text))
    with open(out_path, "w", encoding="utf-8") as file:
        json.dump(result, file, indent=1, ensure_ascii=False)
        file.write("\n")
    print(
        f"{len(result['uploads'])} uploads, {len(result['alerts'])} alerts; "
        f"median active scan {statistics.median(times) * 1000:.1f} ms "
        f"over {TIMED_RUNS} runs"
    )


if __name__ == "__main__":
    main(sys.argv[1], sys.argv[2])
