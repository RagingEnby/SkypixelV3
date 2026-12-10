"""Write golden.json: the alerts the Python alpha tracker builds.

Run from the repository root with the project's Python:

    .venv/bin/python internal/trackers/alpha/testdata/gen_golden.py
"""

import json
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[4]
sys.path.insert(0, str(ROOT))

import tests.support  # noqa: E402,F401  (sets the test environment)
from skypixel import subscriptions  # noqa: E402
from skypixel.trackers import alphatracker  # noqa: E402

CHANNELS = {1: "<@&100>", 2: ""}
BASE = {
    "MC Version": "1.8",
    "Version Protocol": 47,
    "Max Players": 100,
    "MOTD": "Alpha",
}
CASES = [
    ("version", BASE, {**BASE, "MC Version": "1.21.4", "Version Protocol": 769}),
    (
        "colored motd",
        {**BASE, "MOTD": "§aHypixel Alpha\n§cClosed"},
        {**BASE, "MOTD": "§aHypixel Alpha\n§bOpen §lnow"},
    ),
    (
        "component motd",
        BASE,
        {
            **BASE,
            "MOTD": {"extra": [{"color": "green", "text": "Alpha"}], "text": ""},
            "Max Players": 1.5,
        },
    ),
    (
        "missing key and odd values",
        {"MC Version": "1.8", "Version Protocol": 47, "Max Players": 100},
        {
            "MC Version": None,
            "Version Protocol": True,
            "Max Players": 10**20,
            "MOTD": "It's \"quoted\"\n§r",
        },
    ),
    ("unchanged", BASE, dict(BASE)),
]


def main() -> None:
    subscriptions.install(subscriptions.Subscriptions(alpha=CHANNELS))
    cases = []
    for name, before, after in CASES:
        alerts = alphatracker.AlphaTrackerCog.on_status_update(None, before, after)  # type: ignore[arg-type]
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
