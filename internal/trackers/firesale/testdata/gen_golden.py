"""Write golden.json: the alerts the Python fire sale tracker builds.

The item catalog is the one tests/support.py installs, with TEST_MEMENTO and
TEST_HELMET.

Run from the repository root with the project's Python:

    .venv/bin/python internal/trackers/firesale/testdata/gen_golden.py
"""

import json
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[4]
sys.path.insert(0, str(ROOT))

import tests.support  # noqa: E402  (sets the test environment)
from skypixel import subscriptions  # noqa: E402
from skypixel.trackers import firesaletracker  # noqa: E402

CHANNELS = {1: "<@&100>", 2: ""}
SALE = {"amount": 5000, "price": 650, "start": 1765400000000, "end": 1765832000000}
CASES = [
    ("known item", [("TEST_HELMET", SALE)]),
    ("unknown item", [("UNKNOWN_THING", {**SALE, "extra": {"a": [1, 2]}})]),
    (
        "float and large numbers",
        [
            (
                "TEST_MEMENTO",
                {
                    "amount": 1234567.5,
                    "price": 10**20,
                    "start": 1765400000123.0,
                    "end": -1500,
                },
            )
        ],
    ),
    (
        "split broadcast",
        [(f"ITEM_{index}", SALE) for index in range(12)],
    ),
]


def main() -> None:
    subscriptions.install(subscriptions.Subscriptions(fire_sale=CHANNELS))
    cases = []
    for name, sales in CASES:
        embeds = [
            firesaletracker.FireSaleTrackerCog.make_fire_sale_embed(item_id, sale)
            for item_id, sale in sales
        ]
        alerts = firesaletracker.send(embeds)
        cases.append(
            {
                "name": name,
                "sales": [
                    {"item_id": item_id, "sale": sale} for item_id, sale in sales
                ],
                "alerts": [
                    {
                        "channel_id": alert.channel_id,
                        "thread_id": alert.thread_id,
                        "payload": json.loads(alert.payload()),
                    }
                    for alert in alerts
                ],
            }
        )
    out = Path(__file__).with_name("golden.json")
    out.write_text(json.dumps(cases, indent=2, ensure_ascii=False) + "\n")
    items = Path(__file__).with_name("items.json")
    items.write_text(json.dumps({"items": tests.support.ITEMS}, indent=2) + "\n")


if __name__ == "__main__":
    main()
