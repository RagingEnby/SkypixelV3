"""Write golden.json: the alerts the Python version tracker builds.

Run from the repository root with the project's Python:

    .venv/bin/python internal/trackers/version/testdata/gen_golden.py
"""

import json
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[4]
sys.path.insert(0, str(ROOT))

import tests.support  # noqa: E402,F401  (sets the test environment)
from skypixel import subscriptions  # noqa: E402
from skypixel.trackers import versiontracker  # noqa: E402

CHANNELS = {1: "<@&100>", 2: ""}
CASES = [
    ("update", "0.23.1", "0.23.2"),
    ("text with backticks", "a`b", "ü ➡ 2"),
]


def main() -> None:
    subscriptions.install(subscriptions.Subscriptions(version=CHANNELS))
    cases = []
    for name, before, after in CASES:
        alerts = versiontracker.VersionTrackerCog.on_version_change(None, before, after)  # type: ignore[arg-type]
        cases.append(
            {
                "name": name,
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
