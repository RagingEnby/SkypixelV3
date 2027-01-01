package constants

import "github.com/RagingEnby/SkypixelV3/internal/types"

// The tables in this file are read-only. Nothing may write to the maps after
// the program starts.

// ExoticAuctionsThreads maps an exotic kind to its thread under
// ExoticAuctionsThreadsParent.
var ExoticAuctionsThreads = map[types.ExoticType]int64{
	types.Crystal:  1425548847895019592,
	types.OGFairy:  1425548888030318793,
	types.Fairy:    1425548921119314063,
	types.Spook:    1425548968695435425,
	types.Bleached: 1425549003461755072,
	types.Glitched: 1425549032729739305,
	types.Exotic:   1425549071636107346,
}

// URL templates. Each %s takes the value that Python's str.format put in {}.
const (
	// ItemImage takes an item id.
	ItemImage string = "https://api.ragingenby.dev/render/skyblock/%s.webp"
	// LeatherImage takes an armor slot and a six-digit hex color.
	LeatherImage string = "https://api.ragingenby.dev/render/leather/%s/%s.png"
	// MCHeadImage takes a player UUID.
	MCHeadImage string = "https://cravatar.eu/helmavatar/%s/600.png"
	// MCTextImage takes URL-quoted text.
	MCTextImage string = "https://api.ragingenby.dev/render/text.png?scale=4&text=%s"
	// AuctionURL takes an auction UUID.
	AuctionURL string = "https://sky.coflnet.com/auction/%s"
	// StatsURL takes a player UUID.
	StatsURL string = "https://sky.shiiyu.moe/stats/%s"
	// PatreonURL is the owner's Patreon page.
	PatreonURL string = "https://patreon.com/ragingenby"
)

// Minecraft's 16 chat colors as RGB values.
const (
	ColorBlack       int = 0x000000
	ColorDarkBlue    int = 0x0000AA
	ColorDarkGreen   int = 0x00AA00
	ColorDarkAqua    int = 0x00AAAA
	ColorDarkRed     int = 0xAA0000
	ColorDarkPurple  int = 0xAA00AA
	ColorGold        int = 0xFFAA00
	ColorGray        int = 0xAAAAAA
	ColorDarkGray    int = 0x555555
	ColorBlue        int = 0x5555FF
	ColorGreen       int = 0x55FF55
	ColorAqua        int = 0x55FFFF
	ColorRed         int = 0xFF5555
	ColorLightPurple int = 0xFF55FF
	ColorYellow      int = 0xFFFF55
	ColorWhite       int = 0xFFFFFF
)

// ColorCodes maps a Minecraft color code character to its RGB value.
var ColorCodes = map[string]int{
	"0": ColorBlack,
	"1": ColorDarkBlue,
	"2": ColorDarkGreen,
	"3": ColorDarkAqua,
	"4": ColorDarkRed,
	"5": ColorDarkPurple,
	"6": ColorGold,
	"7": ColorGray,
	"8": ColorDarkGray,
	"9": ColorBlue,
	"a": ColorGreen,
	"b": ColorAqua,
	"c": ColorRed,
	"d": ColorLightPurple,
	"e": ColorYellow,
	"f": ColorWhite,
}

// ColorCode returns the RGB value of a lowercase Minecraft color code
// character. It is ColorCodes without the map lookup, for hot paths.
func ColorCode(code byte) (int, bool) {
	switch code {
	case '0':
		return ColorBlack, true
	case '1':
		return ColorDarkBlue, true
	case '2':
		return ColorDarkGreen, true
	case '3':
		return ColorDarkAqua, true
	case '4':
		return ColorDarkRed, true
	case '5':
		return ColorDarkPurple, true
	case '6':
		return ColorGold, true
	case '7':
		return ColorGray, true
	case '8':
		return ColorDarkGray, true
	case '9':
		return ColorBlue, true
	case 'a':
		return ColorGreen, true
	case 'b':
		return ColorAqua, true
	case 'c':
		return ColorRed, true
	case 'd':
		return ColorLightPurple, true
	case 'e':
		return ColorYellow, true
	case 'f':
		return ColorWhite, true
	}
	return 0, false
}

// DefaultEmbedColor is the embed color used when nothing more specific fits.
const DefaultEmbedColor int = ColorDarkGreen

// RarityColors maps an item rarity to its embed color.
var RarityColors = map[string]int{
	"COMMON":       ColorWhite,
	"UNCOMMON":     ColorGreen,
	"RARE":         ColorBlue,
	"EPIC":         ColorDarkPurple,
	"LEGENDARY":    ColorGold,
	"MYTHIC":       ColorLightPurple,
	"DIVINE":       ColorAqua,
	"SPECIAL":      ColorRed,
	"VERY_SPECIAL": ColorRed,
	"ULTIMATE":     ColorDarkRed,
	"ADMIN":        ColorDarkRed,
}

// RankColors maps a tracked rank to its embed color.
var RankColors = map[string]int{
	"youtube":            ColorRed,
	"staff":              ColorRed,
	"owner":              ColorRed,
	"pig_plus_plus_plus": ColorLightPurple,
	"innit":              ColorLightPurple,
	"innit_plus":         ColorLightPurple,
	"events":             ColorGold,
	"mojang":             ColorGold,
	"mcp":                ColorRed,
}

const cakeSoulImages string = "https://github.com/RagingEnby/SkypixelRepo/blob/main/cakesouls/images/"

// MinecraftDyes maps an item damage value from 0 to 15 to its dye.
var MinecraftDyes = map[int]types.Dye{
	0:  {Item: "Ink Sac", ColorName: "black", Hex: 0x1D1D21, Image: cakeSoulImages + "black.png?raw=true"},
	1:  {Item: "Rose Red", ColorName: "red", Hex: 0xB02E26, Image: cakeSoulImages + "red.png?raw=true"},
	2:  {Item: "Cactus Green", ColorName: "dark green", Hex: 0x5E7C16, Image: cakeSoulImages + "green.png?raw=true"},
	3:  {Item: "Cocoa Beans", ColorName: "brown", Hex: 0x835432, Image: cakeSoulImages + "brown.png?raw=true"},
	4:  {Item: "Lapis Lazuli", ColorName: "dark blue", Hex: 0x3C44AA, Image: cakeSoulImages + "blue.png?raw=true"},
	5:  {Item: "Purple Dye", ColorName: "purple", Hex: 0x8932B8, Image: cakeSoulImages + "purple.png?raw=true"},
	6:  {Item: "Cyan Dye", ColorName: "cyan", Hex: 0x169C9C, Image: cakeSoulImages + "cyan.png?raw=true"},
	7:  {Item: "Light Gray Dye", ColorName: "light gray", Hex: 0x9D9D97, Image: cakeSoulImages + "light_gray.png?raw=true"},
	8:  {Item: "Gray Dye", ColorName: "gray", Hex: 0x474F52, Image: cakeSoulImages + "gray.png?raw=true"},
	9:  {Item: "Pink Dye", ColorName: "pink", Hex: 0xF38BAA, Image: cakeSoulImages + "pink.png?raw=true"},
	10: {Item: "Lime Dye", ColorName: "lime green", Hex: 0x80C71F, Image: cakeSoulImages + "lime.png?raw=true"},
	11: {Item: "Dandelion Yellow", ColorName: "yellow", Hex: 0xFED83D, Image: cakeSoulImages + "yellow.png?raw=true"},
	12: {Item: "Light Blue Dye", ColorName: "light blue", Hex: 0x3AB3DA, Image: cakeSoulImages + "light_blue.png?raw=true"},
	13: {Item: "Magenta Dye", ColorName: "magenta", Hex: 0xC74EBD, Image: cakeSoulImages + "magenta.png?raw=true"},
	14: {Item: "Orange Dye", ColorName: "orange", Hex: 0xF9801D, Image: cakeSoulImages + "orange.png?raw=true"},
	15: {Item: "Bone Meal", ColorName: "white", Hex: 0xF9FFFE, Image: cakeSoulImages + "white.png?raw=true"},
}

// SeymourIDs maps each Seymour armor piece to its slot.
var SeymourIDs = map[string]types.ArmorType{
	"VELVET_TOP_HAT":  types.Helmet,
	"CASHMERE_JACKET": types.Chestplate,
	"SATIN_TROUSERS":  types.Leggings,
	"OXFORD_SHOES":    types.Boots,
}

// FairyIDs maps each Fairy armor piece to its slot.
var FairyIDs = map[string]types.ArmorType{
	"FAIRY_HELMET":     types.Helmet,
	"FAIRY_CHESTPLATE": types.Chestplate,
	"FAIRY_LEGGINGS":   types.Leggings,
	"FAIRY_BOOTS":      types.Boots,
}

// CrystalIDs is the set of Crystal armor pieces.
var CrystalIDs = map[string]bool{
	"CRYSTAL_HELMET":     true,
	"CRYSTAL_CHESTPLATE": true,
	"CRYSTAL_LEGGINGS":   true,
	"CRYSTAL_BOOTS":      true,
}

// SpookIDs is the set of Great Spook armor pieces.
var SpookIDs = map[string]bool{
	"GREAT_SPOOK_HELMET":     true,
	"GREAT_SPOOK_CHESTPLATE": true,
	"GREAT_SPOOK_LEGGINGS":   true,
	"GREAT_SPOOK_BOOTS":      true,
}

// AdminOriginTags is the set of origin tags that mark an admin-spawned item.
var AdminOriginTags = map[string]bool{"ITEM_MENU": true, "ITEM_COMMAND": true}

// OGReforges is the set of reforges that can no longer be applied.
var OGReforges = map[string]bool{
	"forceful": true, "strong": true, "hurtful": true,
	"demonic": true, "rich": true, "odd": true,
}
