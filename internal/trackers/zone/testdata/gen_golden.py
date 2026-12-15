"""Write golden.json: the alerts the Python zone tracker builds.

Python joins the new zones in set order, which changes with each process's
string hash seed, so each case has one zone. The Go tracker lists several
zones sorted.

Run from the repository root with the project's Python:

    .venv/bin/python internal/trackers/zone/testdata/gen_golden.py
"""

import json
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[4]
sys.path.insert(0, str(ROOT))

import tests.support  # noqa: E402,F401  (sets the test environment)
from skypixel import subscriptions  # noqa: E402
from skypixel.trackers import zonetracker  # noqa: E402

CHANNELS = {1: "<@&100>", 2: ""}
CASES = [
    ("one zone", ["galatea"]),
    ("unicode zone", ["Zone ü `1`"]),
]


def main() -> None:
    subscriptions.install(subscriptions.Subscriptions(zone=CHANNELS))
    cases = []
    for name, zones in CASES:
        alerts = zonetracker.ZoneTrackerCog.on_new_zone(None, set(zones))  # type: ignore[arg-type]
        cases.append(
            {
                "name": name,
                "zones": zones,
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


if __name__ == "__main__":
    main()
