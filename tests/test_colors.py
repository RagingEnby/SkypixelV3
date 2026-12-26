import unittest

import tests.support as support
from skypixel.clients import hypixel
from skypixel.domain import colorcompare, colors


class ColorTests(unittest.TestCase):
    def setUp(self) -> None:
        self.addCleanup(hypixel.initialize, support.ITEMS)

    def test_optional_catalog_fields_and_invalid_dyes_do_not_break_startup(
        self,
    ) -> None:
        hypixel.initialize(
            [
                {"id": "EMPTY", "material": None, "description": None},
                {
                    "id": "DYE_SHORT",
                    "description": "Combinable in Anvil Changes the color of an armor piece to #123!",
                },
                {
                    "id": "DYE_VALID",
                    "description": "Combinable in Anvil Changes the color of an armor piece to #123456!",
                },
            ]
        )
        self.assertNotIn("DYE_SHORT", colors.ARMOR_COLORS["other"])
        self.assertEqual(
            colors.ARMOR_COLORS["other"]["DYE_VALID"],
            colorcompare.hex_to_lab("123456"),
        )

    def test_reloading_the_catalog_invalidates_color_matches(self) -> None:
        colors.get_top_5("helmet", "010203")
        hypixel.initialize(
            [
                {
                    "id": "NEW",
                    "name": "New Helmet",
                    "material": "LEATHER_HELMET",
                    "color": "1,2,3",
                }
            ]
        )
        matches = colors.get_top_5("helmet", "010203")
        self.assertEqual(next(iter(matches)), "New Helmet")
        self.assertEqual(matches["New Helmet"], 0)

    def test_leather_armor_uses_the_slot_in_its_id(self) -> None:
        hypixel.initialize(
            [
                {
                    "id": "FALLEN_STAR_BOOTS",
                    "name": "Fallen Star Boots",
                    "material": "LEATHER_CHESTPLATE",
                    "category": "CHESTPLATE",
                    "color": "88,97,88",
                }
            ]
        )
        self.assertEqual(colors.get_top_5("boots", "586158")["Fallen Star Boots"], 0)
        self.assertNotIn("Fallen Star Boots", colors.ARMOR_COLORS["chestplate"])
        self.assertEqual(hypixel.get_material("FALLEN_STAR_BOOTS"), "LEATHER_BOOTS")

    def test_lab_white_and_black_match_the_reference_endpoints(self) -> None:
        for rgb, expected in (((0, 0, 0), (0, 0, 0)), ((255, 255, 255), (100, 0, 0))):
            with self.subTest(rgb=rgb):
                for value, reference in zip(
                    colorcompare.rgb_to_lab(rgb), expected, strict=True
                ):
                    self.assertAlmostEqual(value, reference, delta=0.02)

    def test_color_distances_are_symmetric_and_zero_for_identical_colors(self) -> None:
        first = colorcompare.hex_to_lab("123456")
        second = colorcompare.hex_to_lab("ABCDEF")
        distance = colorcompare.compare_delta_cie
        self.assertEqual(distance(first, first), 0)
        self.assertAlmostEqual(distance(first, second), distance(second, first))

    def test_og_fairy_colors_match_the_item_rules(self) -> None:
        hypixel.initialize(
            [
                *support.ITEMS,
                {"id": "TEST_HAT", "material": "SKULL_ITEM", "category": "HELMET"},
            ]
        )
        cases = {
            ("DIAMOND_BOOTS", "FF99FF"): "og_fairy",
            ("DIAMOND_BOOTS", "CC0066"): "og_fairy",
            ("DIAMOND_HELMET", "CC0066"): "fairy",
            ("TEST_HAT", "FF66B2"): "og_fairy",
            ("FAIRY_BOOTS", "FF99FF"): None,
            ("FAIRY_BOOTS", "CC0066"): None,
        }
        for (item_id, hex_code), expected in cases.items():
            with self.subTest(item_id=item_id, hex_code=hex_code):
                self.assertEqual(colors.get_exotic_type(item_id, hex_code), expected)
