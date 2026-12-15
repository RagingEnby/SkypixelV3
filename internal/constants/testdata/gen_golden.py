"""Write golden.json with the Python values of the constants in items.go.

Run from the repository root:
    python internal/constants/testdata/gen_golden.py
"""

import json
from pathlib import Path

from skypixel import constants

golden = {
    "exotic_auctions_threads": constants.EXOTIC_AUCTIONS_THREADS,
    "templates": {
        "ItemImage": constants.ITEM_IMAGE,
        "LeatherImage": constants.LEATHER_IMAGE,
        "MCHeadImage": constants.MC_HEAD_IMAGE,
        "MCTextImage": constants.MC_TEXT_IMAGE,
        "AuctionURL": constants.AUCTION_URL,
        "StatsURL": constants.STATS_URL,
    },
    "patreon_url": constants.PATREON_URL,
    "color_codes": constants.COLOR_CODES,
    "default_embed_color": constants.DEFAULT_EMBED_COLOR,
    "rarity_colors": constants.RARITY_COLORS,
    "rank_colors": constants.RANK_COLORS,
    "minecraft_dyes": {
        str(key): value for key, value in constants.MINECRAFT_DYES.items()
    },
    "seymour_ids": constants.SEYMOUR_IDS,
    "fairy_ids": constants.FAIRY_IDS,
    "crystal_ids": sorted(constants.CRYSTAL_IDS),
    "spook_ids": sorted(constants.SPOOK_IDS),
    "admin_origin_tags": sorted(constants.ADMIN_ORIGIN_TAGS),
    "og_reforges": sorted(constants.OG_REFORGES),
}
path = Path(__file__).with_name("golden.json")
path.write_text(json.dumps(golden, indent=1, ensure_ascii=False) + "\n")
