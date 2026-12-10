"""Write golden.json: the alerts the Python MOTD tracker builds.

Run from the repository root with the project's Python:

    .venv/bin/python internal/trackers/motd/testdata/gen_golden.py
"""

import json
import sys
from pathlib import Path
from types import SimpleNamespace

ROOT = Path(__file__).resolve().parents[4]
sys.path.insert(0, str(ROOT))

import tests.support  # noqa: E402,F401  (sets the test environment)
from skypixel import subscriptions  # noqa: E402
from skypixel.trackers import motdtracker  # noqa: E402

CHANNELS = {1: "<@&100>", 2: ""}
CASES = [
    (
        "ping",
        True,
        ["§aHypixel Network §c[1.8-1.21]", "§6§lSKYBLOCK §e0.23"],
        ["§aHypixel Network §c[1.8-1.21]", "§b§lNEW UPDATE §kxx"],
    ),
    ("no ping", False, ["Line 1"], ["Line 1", "Line 2 ü"]),
]


def main() -> None:
    subscriptions.install(subscriptions.Subscriptions(motd=CHANNELS))
    cases = []
    for name, ping, before, after in CASES:
        cog = SimpleNamespace(should_ping=lambda ping=ping: ping)
        alerts = motdtracker.MotdTrackerCog.on_motd_update(cog, before, after)  # type: ignore[arg-type]
        cases.append(
            {
                "name": name,
                "ping": ping,
                "before": before,
                "after": after,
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
