"""Record what skypixel.domain.colors and colorcompare return.

Run from the repository root with the project's Python:

    .venv/bin/python internal/colors/testdata/gen_golden.py

It loads a test catalog with hypixel.initialize, then writes golden.json next
to this file with the color tables, exotic types, closest matches, and Lab
values. Floats are written with float.hex() so the Go test can compare bits.
"""

import json
import logging
import random
from pathlib import Path

from skypixel import constants
from skypixel.clients import hypixel
from skypixel.domain import colorcompare, colors

DYE = "Combinable in Anvil Changes the color of an armor piece to #{}!"

CATALOG: list[dict[str, object]] = [
    {
        "id": "TEST_MEMENTO",
        "name": "Test Memento",
        "category": "MEMENTO",
        "material": "PAPER",
    },
    {
        "id": "TEST_HELMET",
        "name": "Test Helmet",
        "material": "LEATHER_HELMET",
        "category": "HELMET",
        "color": "1,2,3",
    },
    {"id": "TEST_HAT", "material": "SKULL_ITEM", "category": "HELMET"},
    {
        "id": "RANCHERS_BOOTS",
        "name": "Rancher's Boots",
        "material": "LEATHER_BOOTS",
        "category": "BOOTS",
        "color": "204,85,0",
    },
    {
        "id": "REAPER_CHESTPLATE",
        "name": "Reaper Chestplate",
        "material": "LEATHER_CHESTPLATE",
        "category": "CHESTPLATE",
        "color": "27,27,27",
    },
    {
        "id": "CRYSTAL_HELMET",
        "name": "Crystal Helmet",
        "material": "LEATHER_HELMET",
        "category": "HELMET",
        "color": "160,16,255",
    },
    {
        "id": "FAIRY_LEGGINGS",
        "name": "Fairy's Trousers",
        "material": "LEATHER_LEGGINGS",
        "category": "LEGGINGS",
        "color": "204,0,102",
    },
    {
        "id": "GREAT_SPOOK_BOOTS",
        "name": "Great Spook Boots",
        "material": "LEATHER_BOOTS",
        "category": "BOOTS",
        "color": "0,0,0",
    },
    {
        "id": "SPACED_COLOR",
        "name": "Spaced Boots",
        "material": "LEATHER_BOOTS",
        "color": " 10 , +20,3_0",
    },
    {
        "id": "UNICODE_DIGITS",
        "name": "Unicode Leggings",
        "material": "LEATHER_LEGGINGS",
        "color": "١٢,0,0",
    },
    {
        "id": "SHORT_COLOR",
        "name": "Short",
        "material": "LEATHER_HELMET",
        "color": "1,2",
    },
    {
        "id": "LONG_COLOR",
        "name": "Long",
        "material": "LEATHER_HELMET",
        "color": "1,2,3,4",
    },
    {
        "id": "BIG_COLOR",
        "name": "Big",
        "material": "LEATHER_HELMET",
        "color": "256,0,0",
    },
    {
        "id": "NEGATIVE_COLOR",
        "name": "Negative",
        "material": "LEATHER_HELMET",
        "color": "-1,0,0",
    },
    {
        "id": "FLOAT_COLOR",
        "name": "Float",
        "material": "LEATHER_HELMET",
        "color": "1.5,0,0",
    },
    {"id": "NUMBER_COLOR", "name": "Number", "material": "LEATHER_HELMET", "color": 5},
    {
        "id": "LIST_COLOR",
        "name": "List",
        "material": "LEATHER_HELMET",
        "color": [1, 2, 3],
    },
    {"id": "ZERO_COLOR", "name": "Zero", "material": "LEATHER_HELMET", "color": 0},
    {"id": "EMPTY_COLOR", "name": "Empty", "material": "LEATHER_HELMET", "color": ""},
    {"id": "NULL_COLOR", "name": "Null", "material": "LEATHER_HELMET", "color": None},
    {"id": "NO_NAME_BOOTS", "material": "LEATHER_BOOTS", "color": "5,6,7"},
    {
        "id": "NULL_NAME_BOOTS",
        "name": None,
        "material": "LEATHER_BOOTS",
        "color": "8,9,10",
    },
    {
        "id": "EMPTY_NAME_BOOTS",
        "name": "",
        "material": "LEATHER_BOOTS",
        "color": "11,12,13",
    },
    {
        "id": "DUPLICATE_A",
        "name": "Same Name",
        "material": "LEATHER_CHESTPLATE",
        "color": "100,0,0",
    },
    {
        "id": "DUPLICATE_B",
        "name": "Same Name",
        "material": "LEATHER_CHESTPLATE",
        "color": "0,100,0",
    },
    {
        "id": "OTHER_SLOT",
        "name": "Other Slot",
        "material": "LEATHER_OTHER",
        "color": "50,60,70",
    },
    {
        "id": "LOWER_SLOT",
        "name": "Lower Slot",
        "material": "LEATHER_helmet",
        "color": "70,60,50",
    },
    {"id": "NON_LEATHER", "name": "Iron", "material": "IRON_HELMET", "color": "1,1,1"},
    {"id": "MATERIAL_NUMBER", "name": "Odd", "material": 7, "color": "1,1,1"},
    {"id": "DYE_PURE_RED", "name": "Pure Red Dye", "description": DYE.format("FF0000")},
    {"id": "DYE_LOWER", "name": "Lower Dye", "description": DYE.format("abcdef")},
    {"id": "DYE_SHORT", "name": "Short Dye", "description": DYE.format("123")},
    {"id": "DYE_EXTRA", "name": "Extra Dye", "description": DYE.format("123456") + " "},
    {"id": "DYE_NO_NAME", "description": DYE.format("123456")},
    {"id": "DYE_NULL_NAME", "name": None, "description": DYE.format("654321")},
    {"id": "NOT_A_DYE", "name": "Not A Dye", "description": DYE.format("111111")},
    {"id": "DYE_NUMBER", "name": "Number Dye", "description": 5},
    {"id": "DYE_FAIRY", "name": "Fairy Dye", "description": DYE.format("FF00FF")},
    {
        "id": "DYE_PURE_RED_AGAIN",
        "name": "Pure Red",
        "description": DYE.format("FE0000"),
    },
    {"id": "EMPTY_CATEGORY", "category": ""},
    {"id": "NUMBER_CATEGORY", "category": 3},
    {"id": "BOOTS_BY_CATEGORY", "category": "BOOTS"},
]

HEXES = sorted(
    {
        *colors.CRYSTAL_COLORS,
        *colors.FAIRY_COLORS,
        *colors.OG_FAIRY_COLORS,
        *colors.SPOOK_COLORS,
        *colors.GLITCHED_COLORS.values(),
        *(h for hexes in colors.VARIANT_COLORS.values() for h in hexes),
        *colors.MISC_HEXES.values(),
        "010203",
        "123456",
        "a06540",
        "ff99ff",
        "CC5500",
        "0A141E",
        "050607",
        "640000",
    }
)

ITEM_IDS = sorted(
    {
        *constants.SEYMOUR_IDS,
        *constants.FAIRY_IDS,
        *constants.CRYSTAL_IDS,
        *constants.SPOOK_IDS,
        *colors.GLITCHED_COLORS,
        *colors.VARIANT_COLORS,
        *(str(item["id"]) for item in CATALOG),
        "LEATHER_BOOTS",
        "GHOST_BOOTS",
        "DIAMOND_BOOTS",
        "DIAMOND_HELMET",
        "IRON_CHESTPLATE",
        "GOLD_LEGGINGS",
        "PLAIN_ITEM",
    }
)


def hexes(values: tuple[float, ...]) -> list[str]:
    return [value.hex() for value in values]


def main() -> None:
    warnings: list[str] = []

    class Collect(logging.Handler):
        def emit(self, record: logging.LogRecord) -> None:
            warnings.append(record.getMessage())

    colors.logger.addHandler(Collect())
    colors.logger.propagate = False
    hypixel.initialize(CATALOG)

    exotic = {}
    for item_id in ITEM_IDS:
        for hex_code in HEXES:
            exotic[f"{item_id}|{hex_code}"] = colors.get_exotic_type(item_id, hex_code)

    rng = random.Random(11)
    search_colors = [f"{rng.randrange(1 << 24):06X}" for _ in range(400)] + HEXES
    top5 = {}
    closest = {}
    for armor in ("helmet", "chestplate", "leggings", "boots"):
        for color in search_colors:
            top = colors.get_top_5(armor, color)
            top5[f"{armor}|{color}"] = [
                [name, distance.hex(), f"{name}: {round(distance, 2)}"]
                for name, distance in top.items()
            ]
        for color in search_colors[:40]:
            closest[f"{armor}|{color}"] = [
                [name, distance.hex()]
                for name, distance in colors.find_closest_pieces(armor, color).items()
            ]

    lab_colors = [rng.randrange(1 << 24) for _ in range(2000)] + [
        0,
        0xFFFFFF,
        0x010101,
        0x808080,
    ]
    labs = {str(color): hexes(colorcompare.int_to_lab(color)) for color in lab_colors}
    pairs = []
    for _ in range(300):
        first = colorcompare.int_to_lab(rng.randrange(1 << 24))
        second = colorcompare.int_to_lab(rng.randrange(1 << 24))
        pairs.append(
            [
                hexes(first),
                hexes(second),
                colorcompare.compare_delta_cie(first, second).hex(),
                colorcompare.compare_delta_e_2000(first, second).hex(),
            ]
        )
    hex_inputs = {}
    for text in (
        "FF0000",
        "#FF0000",
        "0xFF0000",
        "0x#ff0000",
        "#0xFF0000",
        "ff00",
        "GG0000",
        "+1+1+1",
        " 1 1 1",
        "-1-1-1",
        "1 2 3 ",
        "FF000",
        "FF00000",
        "éééééé",
    ):
        try:
            hex_inputs[text] = hexes(colorcompare.hex_to_lab(text))
        except ValueError as error:
            hex_inputs[text] = ["error", str(error)]

    golden = {
        "catalog": CATALOG,
        "linear": [colorcompare._linearize(c).hex() for c in range(256)],
        "warnings": warnings,
        "categories": colors.CATEGORIES,
        "default_hexes": colors.DEFAULT_HEXES,
        "armor_colors": {
            group: [[name, hexes(lab)] for name, lab in table.items()]
            for group, table in colors.ARMOR_COLORS.items()
        },
        "exotic": exotic,
        "exotic_dye_item": [
            colors.get_exotic_type("TEST_HELMET", "123456", {"dye_item": "DYE"}),
            colors.get_exotic_type("TEST_HELMET", "123456", {"dye_item": ""}),
            colors.get_exotic_type("TEST_HELMET", "123456", {"dye_item": 0}),
            colors.get_exotic_type("TEST_HELMET", "123456", {}),
        ],
        "top5": top5,
        "closest": closest,
        "labs": labs,
        "pairs": pairs,
        "hex_inputs": hex_inputs,
    }
    path = Path(__file__).with_name("golden.json")
    path.write_text(json.dumps(golden, separators=(",", ":"), ensure_ascii=True) + "\n")
    print(f"wrote {path}")


if __name__ == "__main__":
    main()
