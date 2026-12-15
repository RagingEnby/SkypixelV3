"""Write golden.json for the Go format tests from the Python reference.

Run from the repository root with the bot's Python:

    .venv/bin/python internal/format/testdata/gen_golden.py

The Go tests read golden.json and do not need Python.
"""

# The test strings need lookalike Unicode characters on purpose.
# ruff: noqa: RUF001

import json
import random
import struct
import unicodedata
from collections.abc import Callable
from pathlib import Path

from skypixel import formatting

random.seed(20261210)

TEXTS: list[str] = [
    "",
    "plain",
    "§c[ADMIN] &aPlayer",
    "§aHypixel §c§lSALE§r done",
    "§o§mold§r",
    "no codes",
    "§6one",
    "§kab c§rd§ke§fx",
    "§k tab\there\x1cunit\u00a0nbsp\u2003em\u3000wide§r end",
    "§§aa&&bb",
    "§",
    "&",
    "text§",
    "text&",
    "§z&g§K§L§R§A§F§G",
    "§A§B§C§D§E§F§a§b§c§d§e§f§0§1§2§3§4§5§6§7§8§9",
    "§l bold §n under §m strike §o italic §r reset",
    "§kéñ 日本\U0001f600§cé",
    "a§kb§lc§rd",
    "§k§aone§ktwo§ltree§r",
    "&7&lMIXED §x &r",
    "Â§c not really",
    "\u00a7\u00a7\u00a7c",
    "line1\nline2 §kab\ncd§r",
    "§k\x1c\x1d\x1e\x1f\x85\u1680\u2028\u2029\u202f\u205f\u200b\ufeff§r",
]

MARKDOWN: list[str] = [
    "",
    "plain",
    "under_score",
    "*bold* _it_ ~strike~ |spoiler| `code`",
    "back\\slash",
    "> quote",
    ">>> block quote",
    ">> not a quote",
    ">no space",
    "line\n> quoted\n>>> block\n>x",
    "[text](https://example.com/a_b)",
    "[a](b) and [c](d)",
    "[](x)",
    "[x]()",
    "https://example.com/a_b_c",
    "http://example.com/a_b.",
    "see https://example.com/a_b, then _x_",
    "steam://run/1_2",
    "<https://example.com/a_b>",
    "<a:b_c:123>",
    "<scheme:/path_with_under>",
    "ftp://example.com/a_b",
    "Player_Name",
    "__init__",
    "x\u00a0> y",
    ">\u00a0nbsp quote",
    ">\ttab quote",
    ">\x1cfs quote",
    "a\r\n> b",
    "https://x.y/a_b\u00a0_c",
    "https://",
    "https://a",
    "https://ab",
    "https://a_b]",
    "日本_語",
    "\U0001f600_\U0001f600",
    "multi\n[a\n](b)",
    "[a](b)\n[c](d)",
    "`*_~|\\",
    "http://a_b http://c_d",
    "<x:/y z_>",
    "https://example.com/a_b<c_d",
]

INT_NUMBERS: list[int] = [
    0,
    1,
    -1,
    5,
    999,
    -999,
    1000,
    -1000,
    1001,
    1234,
    999_994,
    999_995,
    999_999,
    1_000_000,
    1_234_567,
    7_500_000,
    -5000,
    999_999_999,
    999_994_999,
    999_995_000,
    1_000_000_000,
    999_999_999_999,
    1_000_000_000_000,
    999_999_999_999_999,
    1_000_000_000_000_000,
    12_345_678_901_234_567,
    2**53,
    2**53 + 1,
    -(2**53) - 1,
    2**63 - 1,
    -(2**63),
    9_007_199_254_740_993_000,
    1_005,
    1_015,
    1_025,
    10_050,
    100_500,
    1_005_000,
    1_015_000,
    999_949,
    999_950,
    999_989_999,
    999_990_000,
    123,
    12_345,
    123_456,
    1_500,
    2_500,
    1_250_000,
    1_999_999_999_999_999_999,
]
INT_NUMBERS += [
    random.randint(-(10**k), 10**k) for k in range(1, 19) for _ in range(12)
]

FLOAT_NUMBERS: list[float] = [
    0.0,
    -0.0,
    1.0,
    5.0,
    0.5,
    999.5,
    999.99,
    999.999,
    999.9999,
    1000.0,
    1000.5,
    1001.5,
    1002.5,
    1499.5,
    1500.5,
    2500.5,
    999_999.5,
    999_994.5,
    1234.5678,
    1e-7,
    1e-5,
    0.0001,
    123.456,
    -123.456,
    -1000.5,
    1e15,
    1e16,
    1e17,
    1e22,
    1e23,
    1.5e300,
    5e-324,
    0.1 + 0.2,
    1 / 3,
    2 / 3,
    100.0,
    1e5,
    123456789.123,
    1e21,
    9007199254740993.0,
    1.7976931348623157e308,
    2.5,
    3.5,
    0.3,
    1234567.0,
    9999999999999998.0,
    1.0000000000000002e16,
    123456789012345680.0,
    4.35,
    0.125,
    2.675,
    1.005,
    1.015,
    1.025,
    999.995,
    999.994999,
    16.0,
    1e-4,
    9.999e-5,
]
FLOAT_NUMBERS.extend(
    struct.unpack(
        ">d",
        struct.pack(
            ">Q",
            random.getrandbits(64) & ~(0x7FF << 52) | (random.randint(960, 1090) << 52),
        ),
    )[0]
    for _ in range(300)
)
FLOAT_NUMBERS.extend(random.uniform(-2_000_000, 2_000_000) for _ in range(100))
FLOAT_NUMBERS.extend(
    round(random.uniform(0, 10_000), random.randint(0, 4)) for _ in range(100)
)

ROUND_VALUES: list[float] = [
    2.675,
    1.005,
    0.125,
    0.375,
    2.5,
    3.5,
    -2.5,
    1e22,
    1e-10,
    0.005,
    0.015,
    0.025,
    123.455,
    123.445,
    5.0,
    0.0,
    -0.0,
    99.995,
    99.985,
    1.2345678,
    10.0,
    7.071067811865476,
]
ROUND_VALUES += [random.uniform(0, 500) for _ in range(300)]

INT_TEXTS: list[str] = [
    "0",
    "1",
    "-1",
    "+5",
    " 12 ",
    "\t7\n",
    "1_000",
    "1__0",
    "_1",
    "1_",
    "0x10",
    "1.0",
    "",
    " ",
    "+-1",
    "1 2",
    "１２",
    "١٢٣",
    "-٣",
    "007",
    "-0",
    "+",
    "-",
    "1_2_3",
    "१२३",
    "𝟜𝟚",
    "9223372036854775807",
    "-9223372036854775808",
    "12\x1c",
    "\x1f12",
    "\u00a012\u3000",
    "1٢3",
    "1e5",
    "0b1",
    "٠",
    "1\u200b",
    "abc",
    "12L",
    "²",
    "½",
    "1,000",
    "\x1c12 ",
    "12\x1c　",
    " \x1f12",
    "é12",
    "\x8512 ",
    "\v12\f",
    "1 2",
    "​12",
    "12﻿",
]

TIMESTAMPS: list[str] = [
    "1700000000000L",
    "1700000000000",
    "1700000000",
    "0",
    "-5",
    " 42 ",
    "12L3",
    "L",
    "LL5",
    "abcL",
    "11/26/19 4:14 PM",
    "7/1/19 4:14 PM",
    "7/1/19 4:14 pm",
    "7/1/19 4:14 Pm",
    "3/10/19 2:30 AM",
    "3/10/19 1:59 AM",
    "3/10/19 3:00 AM",
    "3/10/19 2:00 AM",
    "11/3/19 1:30 AM",
    "11/3/19 12:59 AM",
    "11/3/19 2:00 AM",
    "11/3/19 1:00 AM",
    "13/1/19 14:00",
    " 1/2/19 4:14 PM",
    "1/2/19  4:14 PM",
    "1/2/19 4:14 PM ",
    "1/ 2/19 4:14 PM",
    "01/02/69 12:00 AM",
    "1/2/68 12:30 PM",
    "2/30/19 4:14 PM",
    "2/29/20 4:14 PM",
    "2/29/19 4:14 PM",
    "2/29/00 1:00 AM",
    "30/2/19 14:00",
    "29/2/20 14:00",
    "1/2/19 4:14PM",
    "1/2/19\t4:14 PM",
    "١/٢/١٩ ٤:١٤ PM",
    "1/2/١٩ 4:1٤ PM",
    "1/2/19 24:00",
    "1/2/19 7:5",
    "1/2/19 23:59",
    "1/2/19 0:00",
    "1/2/19  7:05",
    "1/2/19 12:00 AM",
    "1/2/19 12:00 PM",
    "1/2/19 13:00 PM",
    "1/2/19 0:30 AM",
    "12/31/99 11:59 PM",
    "1/1/00 12:00 AM",
    "31/12/99 23:59",
    "1/1/69 0:00",
    "31/12/68 23:59",
    "4/31/19 1:00 AM",
    "10/10/19 10:10 AM",
    "10/10/19 10:10",
    "5/13/19 4:14 PM",
    "13/5/19 4:14 PM",
    "1/2/19 4:60 PM",
    "1/2/19 4:5 PM",
    "1/2/2019 4:14 PM",
    "1-2-19 4:14 PM",
    "",
    "not a date",
    "1/2/19",
    "1/2/19 4:14",
    "3/8/20 2:30 AM",
    "11/1/20 1:30 AM",
    "3/14/50 2:30 AM",
    "11/6/50 1:30 AM",
    "3/9/68 2:30 AM",
    "7/4/45 9:00 AM",
    "4/26/70 2:30 AM",
    "10/25/70 1:30 AM",
    "1/6/74 2:30 AM",
    "2/23/75 2:30 AM",
    "1/2/19\u00a04:14\u2003PM",
    "1/2/19\x1c4:14 PM",
    "1/2/19 4:14 ＰＭ",
    "1/2/19 4:14 AMX",
    "31/1/19 5:5",
    " 1/1/19 5:05",
    "1/ 1/19  5:05",
    "1/1/19  5:05",
]

NORMALIZE: list[int] = [
    0,
    946684800,
    1700000000,
    1700000000000,
    -1700000000000,
    99_999_999_999,
    100_000_000_000,
    -99_999_999_999,
    -100_000_000_000,
    -100_000_000_001,
    -1700000000001,
    1700000000999,
    2**62,
]


def attempt(function: Callable[..., object], *args: object) -> dict[str, object]:
    try:
        return {"value": function(*args)}
    except (ValueError, OverflowError) as error:
        return {"error": str(error)}


def digit_values() -> list[list[int]]:
    """Return [code point, value] for a sample of decimal digits of each script."""
    values: list[list[int]] = []
    for code in range(0x110000):
        char = chr(code)
        if unicodedata.category(char) == "Nd":
            values.append([code, int(char)])
    return values


def main() -> None:
    import disnake

    spaces = [code for code in range(0x110000) if chr(code).isspace()]
    golden = {
        "python_spaces": spaces,
        "digits": digit_values(),
        "remove_color_codes": [
            [text, formatting.remove_color_codes(text)] for text in TEXTS
        ],
        "to_ansi": [[text, formatting.to_ansi(text)] for text in TEXTS],
        "ansi_block": [
            [lines, formatting.ansi_block(lines)]
            for lines in ([], ["§6one", "two"], ["plain"], ["§kab", "", "§r§lx"], TEXTS)
        ],
        "escape_markdown": [
            [text, formatting.esc_mrkdwn(text)] for text in MARKDOWN + TEXTS
        ],
        "numerize_int": [
            [str(number), formatting.numerize(number)] for number in INT_NUMBERS
        ],
        "commaize_int": [
            [str(number), formatting.commaize(number)] for number in INT_NUMBERS
        ],
        "floats": [
            {
                "bits": struct.unpack(">Q", struct.pack(">d", number))[0]
                .to_bytes(8)
                .hex(),
                "str": str(number),
                "numerize": formatting.numerize(number),
                "commaize": formatting.commaize(number),
            }
            for number in FLOAT_NUMBERS
        ],
        "special_floats": {
            "nan": str(float("nan")),
            "inf": str(float("inf")),
            "-inf": str(float("-inf")),
            "commaize_nan": formatting.commaize(float("nan")),
            "commaize_inf": formatting.commaize(float("-inf")),
        },
        "round": [
            {
                "bits": struct.pack(">d", number).hex(),
                "digits": digits,
                "result": struct.pack(">d", round(number, digits)).hex(),
                "str": str(round(number, digits)),
            }
            for number in ROUND_VALUES
            for digits in (0, 1, 2, 3)
        ],
        "parse_int": [[text, attempt(int, text)] for text in INT_TEXTS],
        "timestamp_to_unix": [
            [text, attempt(formatting.timestamp_to_unix, text)] for text in TIMESTAMPS
        ],
        "normalize_timestamp": [
            [str(value), formatting.normalize_timestamp(value)] for value in NORMALIZE
        ],
        "normalize_timestamp_text": [
            [text, attempt(formatting.normalize_timestamp, text)] for text in TIMESTAMPS
        ],
        "repr": [
            [text, repr(text)]
            for text in TEXTS
            + MARKDOWN
            + INT_TEXTS
            + [
                "it's",
                'say "hi"',
                "both ' and \"",
                "tab\tnl\ncr\r",
                "\x00\x01\x7f\x80\xa0\xad",
                "\u200b\u2028\ufeff\U000e0001",
                "back\\slash",
                "\U0001f600 emoji",
                "é",
            ]
        ],
        "disnake_version": disnake.__version__,
    }
    path = Path(__file__).parent / "golden.json"
    path.write_text(
        json.dumps(golden, ensure_ascii=True, indent=1) + "\n", encoding="utf-8"
    )
    print(f"wrote {path}")


if __name__ == "__main__":
    main()
