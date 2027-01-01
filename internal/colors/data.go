package colors

import (
	"slices"

	"github.com/RagingEnby/SkypixelV3/internal/types"
)

// The tables in this file are read-only. They are copied from
// skypixel/domain/colors.py.

const bleachedHex string = "A06540"

func set(values ...string) map[string]bool {
	out := make(map[string]bool, len(values))
	for _, value := range values {
		out[value] = true
	}
	return out
}

var crystalColors = set(
	"1F0030", "46085E", "54146E", "5D1C78", "63237D", "6A2C82", "7E4196", "8E51A6",
	"9C64B3", "A875BD", "B88BC9", "C6A3D4", "D9C1E3", "E5D1ED", "EFE1F5", "FCF3FF",
)

var fairyColors = set(
	"330066", "4C0099", "660033", "660066", "6600CC", "7F00FF", "99004C", "990099",
	"9933FF", "B266FF", "CC0066", "CC00CC", "CC99FF", "E5CCFF", "FF007F", "FF00FF",
	"FF3399", "FF33FF", "FF66B2", "FF66FF", "FF99CC", "FF99FF", "FFCCE5", "FFCCFF",
)

var ogFairyColors = set(
	"FF99FF", "FFCCFF", "E5CCFF", "CC99FF", "CC00CC", "FF00FF", "FF33FF", "FF66FF",
	"B266FF", "9933FF", "7F00FF", "660066", "6600CC", "4C0099", "330066", "990099",
)

var spookColors = set(
	"000000", "070008", "0E000F", "150017", "1B001F", "220027", "29002E", "300036",
	"37003E", "3E0046", "45004D", "4C0055", "52005D", "590065", "60006C", "670074",
	"6E007C", "750084", "7C008B", "830093", "89009B", "9000A3", "9700AA", "993399",
	"9E00B2",
)

var glitchedColors = map[string]string{
	"SHARK_SCALE":             "FFDC51",
	"FROZEN_BLAZE":            "F7DA33",
	"BAT_PERSON":              "606060",
	"POWER_WITHER_CHESTPLATE": "E7413C",
	"TANK_WITHER_CHESTPLATE":  "45413C",
	"SPEED_WITHER_CHESTPLATE": "4A14B7",
	"WISE_WITHER_CHESTPLATE":  "1793C4",
	"WITHER_CHESTPLATE":       "000000",
	"POWER_WITHER_LEGGINGS":   "E75C3C",
	"TANK_WITHER_LEGGINGS":    "65605A",
	"SPEED_WITHER_LEGGINGS":   "5D2FB9",
	"WISE_WITHER_LEGGINGS":    "17A8C4",
	"WITHER_LEGGINGS":         "000000",
	"POWER_WITHER_BOOTS":      "E76E3C",
	"TANK_WITHER_BOOTS":       "88837E",
	"SPEED_WITHER_BOOTS":      "8969C8",
	"WISE_WITHER_BOOTS":       "1CD4E4",
	"WITHER_BOOTS":            "000000",
}

var (
	adaptiveChestplate = set("3ABE78", "82E3D8", "BFBCB2", "D579FF", "FF4242", "FFC234")
	adaptiveLower      = set("169F57", "2AB5A5", "6E00A0", "BB0000", "BFBCB2", "FFF7E6")
)

var variantColors = map[string]map[string]bool{
	"RANCHERS_BOOTS":              set("CC5500", "000000"),
	"REAPER_BOOTS":                set("1B1B1B", "FF0000"),
	"REAPER_LEGGINGS":             set("1B1B1B", "FF0000"),
	"REAPER_CHESTPLATE":           set("1B1B1B", "FF0000"),
	"STARRED_REAPER_BOOTS":        set("1B1B1B", "FF0000"),
	"STARRED_REAPER_LEGGINGS":     set("1B1B1B", "FF0000"),
	"STARRED_REAPER_CHESTPLATE":   set("1B1B1B", "FF0000"),
	"STARRED_ADAPTIVE_CHESTPLATE": adaptiveChestplate,
	"ADAPTIVE_CHESTPLATE":         adaptiveChestplate,
	"STARRED_ADAPTIVE_LEGGINGS":   adaptiveLower,
	"ADAPTIVE_LEGGINGS":           adaptiveLower,
	"STARRED_ADAPTIVE_BOOTS":      adaptiveLower,
	"ADAPTIVE_BOOTS":              adaptiveLower,
}

// ogFairy lists, for each slot, the colors that were original fairy colors
// for that slot.
var ogFairy = map[types.ArmorType][]string{
	types.Helmet:     {"FFCCE5", "FF99CC", "FF66B2"},
	types.Chestplate: {"660033", "FFCCE5", "FF99CC"},
	types.Leggings:   {"660033", "99004C", "FFCCE5"},
	types.Boots:      {"660033", "99004C", "CC0066"},
}

type namedHex struct{ Name, Hex string }

// miscHexes is Python's MISC_HEXES in its order: the named colors, then the
// Crystal, Fairy, OG Fairy, and Great Spook colors, each sorted.
var miscHexes = func() []namedHex {
	out := []namedHex{
		{"Bleached", bleachedHex},
		{"Pure Red", "FF0000"},
		{"Pure Green", "00FF00"},
		{"Pure Yellow", "FFFF00"},
		{"Pure Cyan", "00FFFF"},
		{"Pure Pink", "FF00FF"},
		{"Pure White", "FFFFFF"},
		{"Pure Black", "000000"},
		{"Pure Blue", "0000FF"},
	}
	for _, family := range []struct {
		prefix string
		colors map[string]bool
	}{
		{"Crystal #", crystalColors},
		{"Fairy #", fairyColors},
		{"OG Fairy #", ogFairyColors},
		{"Great Spook #", spookColors},
	} {
		hexes := make([]string, 0, len(family.colors))
		for hexCode := range family.colors {
			hexes = append(hexes, hexCode)
		}
		slices.Sort(hexes)
		for _, hexCode := range hexes {
			out = append(out, namedHex{family.prefix + hexCode, hexCode})
		}
	}
	return out
}()
