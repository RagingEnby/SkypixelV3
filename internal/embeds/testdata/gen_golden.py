"""Write golden cases for internal/embeds from the Python embed_utils code.

Run from the repo root with the project venv:
    python internal/embeds/testdata/gen_golden.py internal/embeds/testdata/golden.json.gz
"""

import gzip
import json
import random
import sys
from copy import deepcopy

import disnake

from skypixel import alerts, embed_utils

rng = random.Random(1234)
ALPHABET = "abcdefgh  \n\t`é漢😀\u2028\x1c"


def text(n: int) -> str:
    parts = []
    while len("".join(parts)) < n:
        roll = rng.random()
        if roll < 0.08:
            parts.append("```")
        elif roll < 0.12:
            parts.append(" " * rng.randint(1, 4))
        else:
            parts.append(rng.choice(ALPHABET))
    return "".join(parts)[:n]


def random_embed() -> dict:
    data: dict = {"type": "rich"}
    if rng.random() < 0.8:
        data["title"] = text(rng.choice([5, 100, 300]))
    if rng.random() < 0.8:
        data["description"] = text(rng.choice([10, 1000, 4090, 4200]))
    count = rng.choice([0, 1, 3, 5, 26])
    fields = [
        {
            "name": text(rng.choice([3, 50, 260] if count < 26 else [3, 20])),
            "value": text(
                rng.choice([1, 100, 900, 1030, 1200] if count < 26 else [1, 30, 200])
            ),
            "inline": rng.random() < 0.5,
        }
        for _ in range(count)
    ]
    if fields:
        data["fields"] = fields
    if rng.random() < 0.6:
        data["footer"] = {
            "text": text(rng.choice([5, 500, 2100])),
            "icon_url": "https://x/y.png",
        }
    if rng.random() < 0.6:
        data["author"] = {"name": text(rng.choice([5, 200, 300])), "url": "https://a/"}
    return data


cases: dict = {"truncate": [], "fit": [], "fit_all": [], "broadcast_all": []}
for _ in range(300):
    value = text(rng.choice([0, 5, 20, 100]))
    limit = rng.randint(-5, 110)
    cases["truncate"].append(
        {"text": value, "limit": limit, "want": embed_utils.truncate(value, limit)}
    )
for _ in range(50):
    data = random_embed()
    max_length = rng.choice([6000, 6000, 3000, 500, 50, 5, 1])
    embed = disnake.Embed.from_dict(deepcopy(data))
    embed_utils.fit_embed(embed, max_length=max_length)
    cases["fit"].append(
        {
            "embed": data,
            "max_length": max_length,
            "want": embed.to_dict(),
            "want_len": len(embed),
        }
    )
for _ in range(10):
    group = [random_embed() for _ in range(rng.randint(1, 12))]
    embeds = [disnake.Embed.from_dict(deepcopy(item)) for item in group]
    result = embed_utils.fit_embeds(embeds)
    cases["fit_all"].append(
        {"embeds": group, "want": [item.to_dict() for item in result]}
    )
for _ in range(6):
    group = [random_embed() for _ in range(rng.randint(0, 14))]
    embeds = [disnake.Embed.from_dict(deepcopy(item)) for item in group]
    built = alerts.broadcast({1: "a", 2: "b"}, embeds=embeds, ping=rng.random() < 0.7)
    cases["broadcast_all"].append(
        {
            "embeds": group,
            "ping": built[0].content != "" if built else True,
            "want": [
                {
                    "channel_id": a.channel_id,
                    "content": a.content,
                    "embeds": list(a.embeds),
                }
                for a in built
            ],
        }
    )
with gzip.open(sys.argv[1], "wt", encoding="utf-8", compresslevel=9) as file:
    json.dump(cases, file, ensure_ascii=False)
