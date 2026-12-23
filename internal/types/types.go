// Package types holds the small value types shared by the domain packages.
// It ports skypixel/domain/types.py. Python Literal types are string types
// here, each with named constants, a Valid method, and a Parse function.
package types

import (
	"fmt"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// Document is a MongoDB document or query. BSON values have many types
// (ObjectID, dates, nested documents), so the values are open.
type Document = bson.M

// ArmorType is an armor slot.
type ArmorType string

// The armor slots.
const (
	Helmet     ArmorType = "helmet"
	Chestplate ArmorType = "chestplate"
	Leggings   ArmorType = "leggings"
	Boots      ArmorType = "boots"
)

// ArmorTypes lists every armor slot in the order Python declares them.
func ArmorTypes() []ArmorType {
	return []ArmorType{Helmet, Chestplate, Leggings, Boots}
}

// Valid reports whether a is one of the armor slots.
func (a ArmorType) Valid() bool {
	switch a {
	case Helmet, Chestplate, Leggings, Boots:
		return true
	}
	return false
}

// ParseArmorType returns the armor slot named by text.
func ParseArmorType(text string) (ArmorType, error) {
	if value := ArmorType(text); value.Valid() {
		return value, nil
	}
	return "", fmt.Errorf("unknown armor type %q", text)
}

// ExoticType is the kind of unusual armor color an item has.
type ExoticType string

// The exotic color kinds.
const (
	Exotic   ExoticType = "exotic"
	Crystal  ExoticType = "crystal"
	Fairy    ExoticType = "fairy"
	OGFairy  ExoticType = "og_fairy"
	Spook    ExoticType = "spook"
	Bleached ExoticType = "bleached"
	Glitched ExoticType = "glitched"
)

// ExoticTypes lists every exotic kind in the order Python declares them.
func ExoticTypes() []ExoticType {
	return []ExoticType{Exotic, Crystal, Fairy, OGFairy, Spook, Bleached, Glitched}
}

// Valid reports whether e is one of the exotic kinds.
func (e ExoticType) Valid() bool {
	switch e {
	case Exotic, Crystal, Fairy, OGFairy, Spook, Bleached, Glitched:
		return true
	}
	return false
}

// ParseExoticType returns the exotic kind named by text.
func ParseExoticType(text string) (ExoticType, error) {
	if value := ExoticType(text); value.Valid() {
		return value, nil
	}
	return "", fmt.Errorf("unknown exotic type %q", text)
}

// PrefixRank is a rank as it appears in front of a player name, or RankNon
// for a player without a rank.
type PrefixRank string

// The rank prefixes.
const (
	RankNon         PrefixRank = "NON"
	RankVIP         PrefixRank = "[VIP]"
	RankVIPPlus     PrefixRank = "[VIP+]"
	RankMVP         PrefixRank = "[MVP]"
	RankMVPPlus     PrefixRank = "[MVP+]"
	RankMVPPlusPlus PrefixRank = "[MVP++]"
	RankYouTube     PrefixRank = "[YOUTUBE]"
	RankPig         PrefixRank = "[PIG+++]"
	RankInnit       PrefixRank = "[INNIT]"
	RankMayor       PrefixRank = "[MAYOR]"
	RankMojang      PrefixRank = "[MOJANG]"
	RankEvents      PrefixRank = "[EVENTS]"
	RankHelper      PrefixRank = "[HELPER]"
	RankMod         PrefixRank = "[MOD]"
	RankGM          PrefixRank = "[GM]"
	RankAdmin       PrefixRank = "[ADMIN]"
	RankOwner       PrefixRank = "[OWNER]"
	RankStaff       PrefixRank = "[ዞ]"
)

// PrefixRanks lists every rank prefix in the order Python declares them.
// Slash command choices use this order.
func PrefixRanks() []PrefixRank {
	return []PrefixRank{
		RankNon, RankVIP, RankVIPPlus, RankMVP, RankMVPPlus, RankMVPPlusPlus,
		RankYouTube, RankPig, RankInnit, RankMayor, RankMojang, RankEvents,
		RankHelper, RankMod, RankGM, RankAdmin, RankOwner, RankStaff,
	}
}

// Valid reports whether p is one of the rank prefixes.
func (p PrefixRank) Valid() bool {
	switch p {
	case RankNon, RankVIP, RankVIPPlus, RankMVP, RankMVPPlus, RankMVPPlusPlus,
		RankYouTube, RankPig, RankInnit, RankMayor, RankMojang, RankEvents,
		RankHelper, RankMod, RankGM, RankAdmin, RankOwner, RankStaff:
		return true
	}
	return false
}

// ParsePrefixRank returns the rank prefix named by text.
func ParsePrefixRank(text string) (PrefixRank, error) {
	if value := PrefixRank(text); value.Valid() {
		return value, nil
	}
	return "", fmt.Errorf("unknown rank prefix %q", text)
}

// SpecialRank is a rank the rank tracker follows.
type SpecialRank string

// The tracked ranks.
const (
	SpecialYouTube SpecialRank = "youtube"
	SpecialStaff   SpecialRank = "staff"
	SpecialPig     SpecialRank = "pig_plus_plus_plus"
	SpecialInnit   SpecialRank = "innit"
	SpecialEvents  SpecialRank = "events"
	SpecialMojang  SpecialRank = "mojang"
	SpecialMCP     SpecialRank = "mcp"
)

// SpecialRanks lists every tracked rank in the order Python declares them.
func SpecialRanks() []SpecialRank {
	return []SpecialRank{
		SpecialYouTube, SpecialStaff, SpecialPig, SpecialInnit,
		SpecialEvents, SpecialMojang, SpecialMCP,
	}
}

// Valid reports whether s is one of the tracked ranks.
func (s SpecialRank) Valid() bool {
	switch s {
	case SpecialYouTube, SpecialStaff, SpecialPig, SpecialInnit,
		SpecialEvents, SpecialMojang, SpecialMCP:
		return true
	}
	return false
}

// ParseSpecialRank returns the tracked rank named by text.
func ParseSpecialRank(text string) (SpecialRank, error) {
	if value := SpecialRank(text); value.Valid() {
		return value, nil
	}
	return "", fmt.Errorf("unknown special rank %q", text)
}

// Dye is one of the 16 Minecraft dyes, keyed by item damage value in
// constants.MinecraftDyes.
type Dye struct {
	Item      string `json:"item"`
	ColorName string `json:"colorName"`
	Hex       int    `json:"hex"`
	Image     string `json:"image"`
}
