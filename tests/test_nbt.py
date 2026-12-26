import gzip
import io
import unittest
from base64 import b64encode

from nbt import nbt

from skypixel.domain.nbt import ItemDecodeError, decode_single, ensure_all_decoded


def encode_items(tag_type: type[nbt.TAG], *tags: nbt.TAG) -> str:
    """Return base64 item data with these tags in its item list."""
    root = nbt.NBTFile()
    items = nbt.TAG_List(name="i", type=tag_type)
    items.tags.extend(tags)
    root.tags.append(items)
    buffer = io.BytesIO()
    root.write_file(buffer=buffer)
    return b64encode(gzip.compress(buffer.getvalue())).decode()


class NbtTests(unittest.TestCase):
    def test_non_compound_items_have_a_clear_error(self) -> None:
        encoded = encode_items(nbt.TAG_Int, nbt.TAG_Int(value=1))
        with self.assertRaises(ItemDecodeError):
            decode_single(encoded)

    def test_list_of_end_tags_is_a_decode_error(self) -> None:
        # A root compound holding a TAG_List of type TAG_End with one element.
        # The parser fails on this with a TypeError.
        data = b"\x0a\x00\x00" + b"\x09\x00\x01i" + b"\x00" + b"\x00\x00\x00\x01"
        encoded = b64encode(gzip.compress(data + b"\x00")).decode()
        with self.assertRaises(ItemDecodeError):
            decode_single(encoded)

    def test_invalid_base64_characters_are_rejected(self) -> None:
        encoded = encode_items(nbt.TAG_Compound)
        with self.assertRaisesRegex(ItemDecodeError, "base64"):
            decode_single("!" + encoded)

    def test_non_text_item_data_has_a_clear_error(self) -> None:
        values: tuple[object, ...] = (None, {}, 1)
        for value in values:
            with self.subTest(value=value), self.assertRaises(ItemDecodeError):
                decode_single(value)

    def test_fork_reads_modified_utf8_strings(self) -> None:
        encoded = b"\x00\x09a\xc0\x80\xed\xa0\xbd\xed\xb8\x80"
        tag = nbt.TAG_String(buffer=io.BytesIO(encoded))
        self.assertEqual(tag.value, "a\x00\U0001f600")

    def test_round_trip_item_and_pet_info(self) -> None:
        item = nbt.TAG_Compound()
        item.tags.append(nbt.TAG_String(name="petInfo", value='{"type": "SHEEP"}'))
        encoded = encode_items(nbt.TAG_Compound, item)
        self.assertEqual(decode_single(encoded), {"petInfo": {"type": "SHEEP"}})

    def test_deeply_nested_pet_info_is_a_decode_error(self) -> None:
        item = nbt.TAG_Compound()
        pet_info = "[" * 5000 + "]" * 5000
        item.tags.append(nbt.TAG_String(name="petInfo", value=pet_info))
        encoded = encode_items(nbt.TAG_Compound, item)
        with self.assertRaises(ItemDecodeError):
            decode_single(encoded)

    def test_pet_info_with_a_huge_number_stays_text(self) -> None:
        pet_info = '{"a":' + "1" * 5000 + "}"
        self.assertEqual(
            ensure_all_decoded({"petInfo": pet_info}), {"petInfo": pet_info}
        )

    def test_nested_lists_decode(self) -> None:
        self.assertEqual(
            ensure_all_decoded({"nested": [[{"petInfo": '{"type":"SHEEP"}'}]]}),
            {"nested": [[{"petInfo": {"type": "SHEEP"}}]]},
        )

    def test_empty_item_list_has_a_clear_error(self) -> None:
        with self.assertRaisesRegex(ItemDecodeError, "no items"):
            decode_single(encode_items(nbt.TAG_Compound))

    def test_corrupt_compressed_data_has_a_clear_error(self) -> None:
        data = gzip.compress(b"\x0a\x00\x00\x00" * 64)
        corrupt = data[:10] + bytes(len(data) - 10)
        with self.assertRaises(ItemDecodeError):
            decode_single(b64encode(corrupt).decode())

    def test_byte_arrays_are_stored_as_base64_text(self) -> None:
        self.assertEqual(
            ensure_all_decoded({"data": bytearray(b"\x1f\x8b\x00")}), {"data": "H4sA"}
        )
