"""Record what skypixel.domain.nbt.decode returns for a set of item payloads.

Run from the repository root with the project's Python:

    .venv/bin/python internal/nbt/testdata/gen_golden.py

It writes golden.json next to this file. Each case has the base64 text and
the result of decode() in a typed form, so the Go test can tell ints from
floats and keep key order. Python runs decode() in a worker
thread, as the bot does, because the recursion limits depend on stack depth.
"""

import asyncio
import gzip
import json
import math
import random
import struct
import zlib
from base64 import b64encode
from pathlib import Path

from skypixel.domain.nbt import ItemDecodeError, decode

END, BYTE, SHORT, INT, LONG, FLOAT, DOUBLE = 0, 1, 2, 3, 4, 5, 6
BYTE_ARRAY, STRING, LIST, COMPOUND, INT_ARRAY, LONG_ARRAY = 7, 8, 9, 10, 11, 12


def mutf8(text: str) -> bytes:
    out = bytearray()
    for char in text:
        code = ord(char)
        if code == 0:
            out += b"\xc0\x80"
        elif code < 0x80:
            out.append(code)
        elif code < 0x800:
            out += bytes([0xC0 | code >> 6, 0x80 | code & 0x3F])
        elif code < 0x10000:
            out += bytes(
                [0xE0 | code >> 12, 0x80 | code >> 6 & 0x3F, 0x80 | code & 0x3F]
            )
        else:
            # CESU-8 surrogate pair, as Java writes it.
            value = code - 0x10000
            for unit in (0xD800 | value >> 10, 0xDC00 | value & 0x3FF):
                out += bytes(
                    [0xE0 | unit >> 12, 0x80 | unit >> 6 & 0x3F, 0x80 | unit & 0x3F]
                )
    return bytes(out)


def string(text: str | bytes) -> bytes:
    raw = text if isinstance(text, bytes) else mutf8(text)
    return struct.pack(">H", len(raw)) + raw


# A tag is (type, payload bytes). These build payloads.
def byte(value: int) -> tuple[int, bytes]:
    return BYTE, struct.pack(">b", value)


def short(value: int) -> tuple[int, bytes]:
    return SHORT, struct.pack(">h", value)


def int_(value: int) -> tuple[int, bytes]:
    return INT, struct.pack(">i", value)


def long(value: int) -> tuple[int, bytes]:
    return LONG, struct.pack(">q", value)


def float_(value: float) -> tuple[int, bytes]:
    return FLOAT, struct.pack(">f", value)


def double(value: float) -> tuple[int, bytes]:
    return DOUBLE, struct.pack(">d", value)


def text(value: str | bytes) -> tuple[int, bytes]:
    return STRING, string(value)


def byte_array(value: bytes) -> tuple[int, bytes]:
    return BYTE_ARRAY, struct.pack(">i", len(value)) + value


def int_array(values: list[int]) -> tuple[int, bytes]:
    return INT_ARRAY, struct.pack(">i", len(values)) + b"".join(
        struct.pack(">i", v) for v in values
    )


def long_array(values: list[int]) -> tuple[int, bytes]:
    return LONG_ARRAY, struct.pack(">i", len(values)) + b"".join(
        struct.pack(">q", v) for v in values
    )


def compound(*fields: tuple[str | bytes, tuple[int, bytes]]) -> tuple[int, bytes]:
    body = b"".join(
        bytes([kind]) + string(name) + payload for name, (kind, payload) in fields
    )
    return COMPOUND, body + b"\x00"


def list_(
    kind: int, *items: tuple[int, bytes], length: int | None = None
) -> tuple[int, bytes]:
    count = len(items) if length is None else length
    return LIST, struct.pack(">bi", kind, count) + b"".join(p for _, p in items)


def root(
    *fields: tuple[str | bytes, tuple[int, bytes]], name: str | bytes = ""
) -> bytes:
    return bytes([COMPOUND]) + string(name) + compound(*fields)[1]


def items(*entries: tuple[int, bytes]) -> bytes:
    return root(("i", list_(COMPOUND, *entries)))


def item_with(*fields: tuple[str | bytes, tuple[int, bytes]]) -> bytes:
    return items(compound(*fields))


def b64(data: bytes) -> str:
    return b64encode(data).decode()


def gz(data: bytes) -> str:
    return b64(gzip.compress(data, mtime=0))


def pet(info: str) -> str:
    return gz(item_with(("petInfo", text(info))))


def canon(value: object) -> object:
    if isinstance(value, bool):
        return ["bool", value]
    if isinstance(value, int):
        return ["int", str(value)]
    if isinstance(value, float):
        if math.isnan(value):
            return ["float", "nan"]
        return ["float", value.hex()]
    if isinstance(value, str):
        return ["str", value]
    if value is None:
        return ["null"]
    if isinstance(value, dict):
        return ["dict", [[key, canon(item)] for key, item in value.items()]]
    if isinstance(value, list):
        return ["list", [canon(item) for item in value]]
    raise TypeError(type(value))


def realistic_items() -> dict[str, str]:
    lore = [
        "§7Gear Score: §d620",
        "§7Strength: §c+40 §9(+20)",
        "§7Crit Damage: §c+30%",
        "",
        "§6Full Set Bonus: Witherborn",
        "§8✪ Dungeon Item ✪",
        "§d§l§ka§r §d§lMYTHIC DUNGEON HELMET §d§l§ka",
    ]
    helmet = compound(
        ("id", short(397)),
        ("Count", byte(1)),
        (
            "tag",
            compound(
                ("ench", list_(END)),
                ("Unbreakable", byte(1)),
                ("HideFlags", int_(254)),
                (
                    "SkullOwner",
                    compound(
                        ("Id", text("2ab3c4d5-0000-4000-8000-000000000000")),
                        (
                            "Properties",
                            compound(
                                (
                                    "textures",
                                    list_(
                                        COMPOUND,
                                        compound(
                                            (
                                                "Value",
                                                text(
                                                    "ZXlKMFpYaDBkWEpsY3lJNmV5SlRTMGxPSWpwN2ZYMTk="
                                                ),
                                            )
                                        ),
                                    ),
                                )
                            ),
                        ),
                    ),
                ),
                (
                    "display",
                    compound(
                        ("Lore", list_(STRING, *(text(line) for line in lore))),
                        ("Name", text("§dWithered Necron's Helmet §6✪✪✪✪✪§c➎")),
                        ("color", int_(15132390)),
                    ),
                ),
                (
                    "ExtraAttributes",
                    compound(
                        ("modifier", text("withered")),
                        ("upgrade_level", int_(10)),
                        ("hot_potato_count", int_(15)),
                        ("gems", compound()),
                        ("id", text("POWER_WITHER_HELMET")),
                        (
                            "enchantments",
                            compound(
                                ("growth", int_(6)),
                                ("protection", int_(6)),
                                ("ultimate_wisdom", int_(5)),
                            ),
                        ),
                        ("uuid", text("c0ffee00-1234-4abc-9def-001122334455")),
                        ("donated_museum", byte(1)),
                        ("timestamp", long(1700000000000)),
                        ("originTag", text("UNKNOWN")),
                        ("boss_tier", int_(7)),
                        ("dye_item", text("DYE_PURE_BLACK")),
                    ),
                ),
            ),
        ),
        ("Damage", short(3)),
    )
    pet_info = json.dumps(
        {
            "type": "GOLDEN_DRAGON",
            "active": False,
            "exp": 25353230.5,
            "tier": "LEGENDARY",
            "hideInfo": False,
            "heldItem": None,
            "candyUsed": 0,
            "uuid": "e0d1c2b3-a4f5-4677-8899-aabbccddeeff",
            "uniqueId": "e0d1c2b3",
            "hideRightClick": False,
            "noMove": False,
            "extraData": {"blaze_kills": 12, "ratio": 0.1, "big": 9007199254740993},
        }
    )
    pet_item = compound(
        ("id", short(397)),
        ("Count", byte(1)),
        (
            "tag",
            compound(
                (
                    "display",
                    compound(("Name", text("§7[Lvl 200] §6Golden Dragon"))),
                ),
                (
                    "ExtraAttributes",
                    compound(
                        ("petInfo", text(pet_info)),
                        ("id", text("PET")),
                        ("timestamp", text("1/2/23 3:04 PM")),
                    ),
                ),
            ),
        ),
        ("Damage", short(3)),
    )
    backpack = compound(
        ("id", short(397)),
        ("Count", byte(1)),
        (
            "tag",
            compound(
                (
                    "ExtraAttributes",
                    compound(
                        ("id", text("JUMBO_BACKPACK")),
                        (
                            "jumbo_backpack_data",
                            byte_array(gzip.compress(items(helmet), mtime=0)),
                        ),
                    ),
                )
            ),
        ),
        ("Damage", short(0)),
    )
    return {
        "realistic_helmet": gz(items(helmet)),
        "realistic_pet": gz(items(pet_item)),
        "realistic_backpack": gz(items(backpack)),
        "realistic_inventory": gz(
            items(helmet, compound(), pet_item, compound(), backpack)
        ),
    }


def value_cases() -> dict[str, str]:
    return {
        "numbers": gz(
            item_with(
                ("b", byte(-128)),
                ("b2", byte(127)),
                ("s", short(-32768)),
                ("i", int_(-2147483648)),
                ("i2", int_(2147483647)),
                ("l", long(-9223372036854775808)),
                ("l2", long(9223372036854775807)),
                ("l3", long(2147483648)),
                ("l4", long(5)),
                ("f", float_(0.1)),
                ("f2", float_(-0.0)),
                ("f3", float_(float("inf"))),
                ("f4", float_(float("nan"))),
                ("d", double(1e300)),
                ("d2", double(-2.5)),
                ("d3", double(float("-inf"))),
            )
        ),
        "arrays": gz(
            item_with(
                ("ia", int_array([1, -1, 2147483647, -2147483648])),
                ("ia0", int_array([])),
                ("la", long_array([9223372036854775807, -5, 0])),
                ("la0", long_array([])),
                ("ba", byte_array(b"\x1f\x8b\x00")),
                ("ba0", byte_array(b"")),
            )
        ),
        "lists": gz(
            item_with(
                ("empty_end", list_(END)),
                ("empty_int", list_(INT)),
                ("unknown_type_empty", list_(99, length=0)),
                ("negative_length", list_(INT, length=-3)),
                ("ints", list_(INT, int_(1), int_(2))),
                ("nested", list_(LIST, list_(SHORT, short(1)), list_(END))),
                ("byte_arrays", list_(BYTE_ARRAY, byte_array(b"ab"), byte_array(b""))),
                ("compounds", list_(COMPOUND, compound(("a", byte(1))), compound())),
                ("int_arrays", list_(INT_ARRAY, int_array([1, 2]))),
                ("longs", list_(LONG, long(1), long(-(2**40)))),
                ("doubles", list_(DOUBLE, double(0.5))),
                ("floats", list_(FLOAT, float_(1.5))),
                ("strings", list_(STRING, text("a"), text(""))),
            )
        ),
        "strings": gz(
            item_with(
                ("plain", text("hello")),
                ("section", text("§6Gold §r✪")),
                ("emoji", text("smile \U0001f600")),
                ("nul", text("a\x00b")),
                ("latin1_bytes", text(b"\x80\xbf\xf0\xff")),
                ("lone_low_surrogate", text(b"\xed\xb0\x80")),
                ("high_then_ascii", text(b"\xed\xa0\xbdAAA")),
                ("overlong", text(b"\xe0\x80\x80x")),
                ("odd_pair", text(b"\xed\xa1\x80\xed\xb0\x80")),
                ("max_pair", text(b"\xed\xaf\xbf\xed\xbf\xbf")),
                ("two_byte_no_continuation", text(b"\xc3A")),
                ("utf8_four_byte", text(b"\xf0\x9f\x98\x80")),
                ("empty", text("")),
                ("§name", text("unicode key")),
            )
        ),
        "duplicate_keys": gz(
            item_with(
                ("a", int_(1)),
                ("b", int_(2)),
                ("a", text("last")),
                ("c", compound(("x", byte(1)), ("x", byte(2)))),
            )
        ),
        "duplicate_item_list": gz(
            root(
                ("i", list_(COMPOUND, compound(("first", byte(1))))),
                ("i", list_(COMPOUND, compound(("second", byte(2))))),
            )
        ),
        "named_root": gz(
            root(("i", list_(COMPOUND, compound(("a", byte(1))))), name="Root")
        ),
        "empty_items_filtered": gz(
            items(compound(), compound(("a", byte(1))), compound())
        ),
        "only_empty_items": gz(items(compound(), compound())),
        "empty_item_list": gz(items()),
        "empty_end_item_list": gz(root(("i", list_(END)))),
        "empty_int_array_item_list": gz(root(("i", int_array([])))),
        "trailing_bytes_after_root": gz(items(compound(("a", byte(1)))) + b"garbage"),
        "pet_info_not_text": gz(item_with(("petInfo", int_(5)))),
        "pet_info_nested_in_compounds": gz(
            item_with(
                (
                    "tag",
                    compound(
                        (
                            "ExtraAttributes",
                            compound(("petInfo", text('{"type":"SHEEP","exp":1.0}'))),
                        )
                    ),
                ),
                ("list", list_(COMPOUND, compound(("petInfo", text("[1, 2]"))))),
            )
        ),
        "pet_info_duplicate_key": gz(
            item_with(
                ("petInfo", text("[" * 2000 + "]" * 2000)), ("petInfo", text('{"a":1}'))
            )
        ),
    }


def pet_cases() -> dict[str, str]:
    cases = {
        "object": '{"type": "SHEEP", "active": true, "exp": 1.5e3, "held": null}',
        "array": "[1, -0, -0.0, 0.5, 1e400, -1e400, 1e-400, 1E5, 2e+2, 3e-1]",
        "string": '"just text"',
        "number": "42",
        "constants": "[NaN, Infinity, -Infinity]",
        "whitespace": ' \t\r\n {"a" : [ 1 , 2 ] } \n',
        "duplicate_keys": '{"a": 1, "b": 2, "a": 3}',
        "nested_pet_info": '{"petInfo": "{\\"inner\\": \\"{\\\\\\"x\\\\\\": 1}\\"}", "other": "{\\"y\\":2}"}',
        "nested_pet_info_not_json": '{"petInfo": "not json"}',
        "escapes": '"a\\"b\\\\c\\/d\\b\\f\\n\\r\\t\\u00e9\\u00A7\\ud83d\\ude00"',
        "escaped_key": '{"\\u0041": 1}',
        "unicode_raw": '"§6✪ \U0001f600"',
        "int64_edges": "[9223372036854775807, -9223372036854775808]",
        "big_exponent_float": "[1.0e308, 2.5E-308, 123456789012345678901234567890.0]",
        "long_fraction": "0." + "1" * 400,
        "empty_object": "{}",
        "empty_array": "[]",
        "invalid_trailing_comma": "[1, 2,]",
        "invalid_single_quote": "{'a': 1}",
        "invalid_extra_data": "{} {}",
        "invalid_leading_zero": "01",
        "invalid_dot": "1.",
        "invalid_exponent": "1e",
        "invalid_minus": "-",
        "invalid_plus": "+1",
        "invalid_control_char": '"a\nb"',
        "invalid_escape": '"\\x41"',
        "invalid_unicode_escape": '"\\u12G4"',
        "invalid_bom": "﻿{}",
        "invalid_empty": "",
        "invalid_spaces": "   ",
        "invalid_unclosed": "[" * 5000,
        "invalid_unclosed_x": "[" * 2000 + "x",
        "invalid_deep_then_garbage": "[" * 1500 + "]" * 1500 + "x",
        "invalid_nan_case": "nan",
        "invalid_true_case": "True",
        "invalid_lone_surrogate_raw": "\\ud800",
        "invalid_missing_colon": '{"a" 1}',
        "invalid_non_string_key": "{1: 2}",
        "huge_int_text": '{"a":' + "1" * 5000 + "}",
        "huge_negative_int_text": "-" + "9" * 4301,
        "deep_lists_990": "[" * 990 + "]" * 990,
        "deep_lists_991": "[" * 991 + "]" * 991,
        "deep_lists_989_leaf": "[" * 989 + "1" + "]" * 989,
        "deep_lists_990_leaf": "[" * 990 + "1" + "]" * 990,
        "deep_objects_989": '{"a":' * 989 + "1" + "}" * 989,
        "deep_objects_990": '{"a":' * 990 + "1" + "}" * 990,
        "deep_5000": "[" * 5000 + "]" * 5000,
        "deep_nested_pet_info": '{"petInfo": "' + "[" * 989 + "]" * 989 + '"}',
        "deep_nested_pet_info_fail": '{"petInfo": "' + "[" * 990 + "]" * 990 + '"}',
        # json.loads adds frames, so a flat petInfo fails 988 levels down.
        "pet_info_text_at_988": '{"a":' * 986 + '{"petInfo": "1"}' + "}" * 986,
        "pet_info_text_at_989": '{"a":' * 987 + '{"petInfo": "1"}' + "}" * 987,
        "pet_info_number_at_989": '{"a":' * 987 + '{"petInfo": 1}' + "}" * 987,
        "lone_surrogate_escape": '["\\ud800", "\\udc00x", "\\ud83d\\u0041"]',
        "bad_low_surrogate_escape": '"\\ud83d\\uZZZZ"',
        # Python keeps integers past int64. Go keeps the petInfo as text.
        "big_int": '{"a": 123456789012345678901234567890}',
    }
    return {"pet_" + key: pet(value) for key, value in cases.items()}


def nested_compounds(depth: int) -> str:
    inner: tuple[int, bytes] = compound(("x", byte(1)))
    for _ in range(depth - 1):
        inner = compound(("c", inner))
    return gz(item_with(("c", inner)))


def nested_lists(depth: int) -> str:
    inner: tuple[int, bytes] = list_(BYTE)
    for _ in range(depth - 1):
        inner = list_(LIST, inner)
    return gz(item_with(("l", inner)))


def deep_pet_in_compounds(depth: int, json_depth: int) -> str:
    inner: tuple[int, bytes] = compound(
        ("petInfo", text("[" * json_depth + "]" * json_depth))
    )
    for _ in range(depth - 1):
        inner = compound(("c", inner))
    return gz(item_with(("c", inner)))


def error_cases() -> dict[str, str]:
    good = items(compound(("a", byte(1))))
    good_gzip = gzip.compress(good, mtime=0)
    deflate = zlib.compressobj(9, zlib.DEFLATED, -15)
    raw_deflate = deflate.compress(good) + deflate.flush()
    header_flags = (
        b"\x1f\x8b\x08\x1e\x00\x00\x00\x00\x00\xff"  # FEXTRA | FNAME | FCOMMENT | FHCRC
        + b"\x03\x00abc"
        + b"name\x00"
        + b"comment\x00"
        + b"\x12\x34"
    )
    corrupt = gzip.compress(b"\x0a\x00\x00\x00" * 64, mtime=0)
    big_root = items(
        *(compound(("n", int_(n)), ("pad", text("x" * 50))) for n in range(400))
    )
    big_gzip = gzip.compress(big_root, mtime=0)
    # Bytes that do not compress, after the root, keep the total under the
    # 128 KiB that GzipFile reads at once.
    padding = random.Random(1).randbytes(60000)
    padded_gzip = gzip.compress(good + padding, mtime=0)
    return {
        "empty_text": "",
        "invalid_base64": "invalid",
        "base64_with_bang": "!" + gz(good),
        "base64_with_newline": gz(good)[:8] + "\n" + gz(good)[8:],
        "base64_with_trailing_newline": gz(good) + "\n",
        "base64_non_ascii": "é" + gz(good),
        "base64_missing_padding": gz(good).rstrip("="),
        "not_gzip": b64(good),
        "gzip_bad_method": b64(b"\x1f\x8b\x07" + good_gzip[3:]),
        "gzip_header_flags": b64(header_flags + raw_deflate + good_gzip[-8:]),
        "gzip_truncated_header": b64(good_gzip[:5]),
        "gzip_bad_crc": b64(good_gzip[:-8] + b"\x00\x00\x00\x00" + good_gzip[-4:]),
        "gzip_no_trailer": b64(good_gzip[:-8]),
        "gzip_trailing_garbage": b64(good_gzip + b"garbage"),
        "gzip_second_member": b64(good_gzip + good_gzip),
        "gzip_truncated_deflate_big": b64(big_gzip[: len(big_gzip) // 2]),
        # The NBT ends before the cut, so Python never reads the missing part.
        "gzip_truncated_after_root": b64(padded_gzip[: len(padded_gzip) * 3 // 4]),
        "gzip_empty_payload": gz(b""),
        "corrupt_deflate": b64(corrupt[:10] + bytes(len(corrupt) - 10)),
        "root_not_compound": gz(b"\x09\x00\x00\x01\x00\x00\x00\x00"),
        "root_truncated": gz(good[:-1]),
        "root_extra_key": gz(root(("i", list_(COMPOUND)), ("x", byte(1)))),
        "root_missing_i": gz(root(("x", list_(COMPOUND)))),
        "root_empty": gz(root()),
        "i_not_list": gz(root(("i", int_(1)))),
        "i_list_of_ints": gz(root(("i", list_(INT, int_(1))))),
        "i_int_array": gz(root(("i", int_array([1])))),
        "i_byte_array_empty": gz(root(("i", byte_array(b"")))),
        "list_of_end_tags": gz(
            b"\x0a\x00\x00" + b"\x09\x00\x01i" + b"\x00" + b"\x00\x00\x00\x01" + b"\x00"
        ),
        "unknown_tag_type": gz(
            root(("i", list_(COMPOUND)))[:-1] + b"\x0d\x00\x01x\x00"
        ),
        "unknown_list_type": gz(item_with(("l", list_(13, int_(1))))),
        "negative_list_type": gz(item_with(("l", list_(-1, int_(1))))),
        "negative_byte_array": gz(
            item_with(("ba", (BYTE_ARRAY, struct.pack(">i", -1))))
        ),
        "short_byte_array": gz(
            b"\x0a\x00\x00\x07\x00\x02ba" + struct.pack(">i", 10) + b"ab"
        ),
        "negative_int_array": gz(item_with(("ia", (INT_ARRAY, struct.pack(">i", -1))))),
        "negative_long_array": gz(
            item_with(("la", (LONG_ARRAY, struct.pack(">i", -1))))
        ),
        "short_int_array": gz(
            b"\x0a\x00\x00\x0b\x00\x01x\x00\x00\x00\x05\x00\x00\x00\x01"
        ),
        "truncated_string": gz(b"\x0a\x00\x00\x08\x00\x01x\x00\x09abc"),
        "nul_in_string": gz(item_with(("s", text(b"a\x00b")))),
        "truncated_mutf8": gz(item_with(("s", text(b"ab\xc3")))),
        "truncated_six_byte": gz(item_with(("s", text(b"\xed\xa0\xbd\xed\xb8")))),
        "bad_root_name": gz(root(("i", list_(COMPOUND)), name=b"\xe2\x82")),
        "bad_key": gz(item_with((b"\x00", byte(1)))),
        "huge_list_length": gz(item_with(("l", list_(INT, length=2**31 - 1)))),
        "huge_byte_array_length": gz(
            item_with(("ba", (BYTE_ARRAY, struct.pack(">i", 2**31 - 1))))
        ),
        "nested_compounds_980": nested_compounds(980),
        "nested_compounds_981": nested_compounds(981),
        "nested_lists_490": nested_lists(490),
        "nested_lists_491": nested_lists(491),
        "deep_pet_in_compounds_ok": deep_pet_in_compounds(500, 489),
        "deep_pet_in_compounds_fail": deep_pet_in_compounds(500, 491),
        "deep_pet_with_bad_list": gz(
            item_with(
                ("petInfo", text("[" * 2000 + "]" * 2000)),
                ("x", (BYTE_ARRAY, struct.pack(">i", -1))),
            )
        ),
    }


def record(encoded: str) -> dict[str, object]:
    # build() -> record() -> decode() has the same stack depth as the bot's
    # decode_items() -> decode_single() -> decode(), so the depth limits match
    # production. decode_single() is not recorded: it adds a frame here, and
    # the Go test derives it from decode().
    try:
        decoded: object = canon(decode(encoded))
    except ItemDecodeError as error:
        decoded = ["error", str(error)]
    return {"b64": encoded, "decode": decoded}


def build() -> dict[str, dict[str, object]]:
    cases: dict[str, str] = {}
    for group in (realistic_items(), value_cases(), pet_cases(), error_cases()):
        cases.update(group)
    return {name: record(encoded) for name, encoded in cases.items()}


def main() -> None:
    golden = asyncio.run(asyncio.to_thread(build))
    path = Path(__file__).with_name("golden.json")
    path.write_text(json.dumps(golden, separators=(",", ":"), ensure_ascii=True) + "\n")
    print(f"wrote {len(golden)} cases to {path}")


if __name__ == "__main__":
    main()
