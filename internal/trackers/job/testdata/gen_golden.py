"""Write golden.json: the alerts the Python job tracker builds.

Run from the repository root with the project's Python:

    .venv/bin/python internal/trackers/job/testdata/gen_golden.py
"""

import json
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[4]
sys.path.insert(0, str(ROOT))

import tests.support  # noqa: E402,F401  (sets the test environment)
from skypixel import subscriptions  # noqa: E402
from skypixel.trackers import jobtracker  # noqa: E402

CHANNELS = {1: "<@&100>", 2: ""}
JOBS = [
    {
        "title": "Developer - Minecraft Project",
        "listingId": 42,
        "qualifications": ["Java", "Two years of **experience**"],
        "responsibilities": ["Ship features", "Fix bugs"],
        "weCanOffer": ["Remote work", "Flexible hours ü"],
    },
    {
        "title": "QA Tester",
        "listingId": 7,
        "qualifications": [],
        "responsibilities": None,
        "weCanOffer": ["Remote"],
    },
    {
        "title": "Artist",
        "listingId": 9,
        "qualifications": ["Art"],
        "responsibilities": [],
        "weCanOffer": [],
    },
]


def main() -> None:
    subscriptions.install(subscriptions.Subscriptions(job=CHANNELS))
    cases = []
    for data in JOBS:
        job = jobtracker.Job.from_dict(data)
        for added in (True, False):
            alerts = jobtracker.JobTrackerCog.on_job_update(None, job, added)  # type: ignore[arg-type]
            cases.append(
                {
                    "name": f"{job.title} added={added}",
                    "job": data,
                    "added": added,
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
