// Package colors classifies armor dye colors with the rules from
// TGWaffles/iTEM and finds the closest known colors. It ports
// skypixel/domain/colors.py and skypixel/domain/colorcompare.py.
//
// Python keeps the color tables in module globals that the item catalog
// rebuilds. Here a Table holds them. NewTable builds one from the catalog,
// and a Table never changes after that, so it is safe for concurrent use.
package colors

import (
	"cmp"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/RagingEnby/SkypixelV3/internal/constants"
	"github.com/RagingEnby/SkypixelV3/internal/format"
	"github.com/RagingEnby/SkypixelV3/internal/nbt"
	"github.com/RagingEnby/SkypixelV3/internal/types"
)

// Candidate is a named color that a dye color can be compared with.
type Candidate struct {
	Name string
	Lab  Lab
	RGB  [3]int
}

// Match is a candidate and its distance from the color searched for.
type Match struct {
	Name     string
	Distance float64
	RGB      [3]int
}

// Other names the table of colors shared by every armor slot: the named
// misc colors, the exotic colors, and the dyes. Python calls it "other".
const Other string = "other"

// ErrUnknownArmor is returned for an armor slot that has no color table.
var ErrUnknownArmor = errors.New("unknown armor type")

// Table holds the color data built from the item catalog.
type Table struct {
	categories   map[string]string
	defaultHexes map[string]string
	// pieces holds each slot's own colors; other holds the shared ones.
	pieces map[types.ArmorType][]Candidate
	other  []Candidate
	// candidates holds, for each slot, the merge {**piece, **other} that
	// find_closest_pieces compares with.
	candidates map[types.ArmorType][]Candidate
}

// NewTable builds the color tables from the item catalog, as Python's
// colors.configure does. Invalid default colors are logged and skipped.
// NewTable(nil, logger) gives the tables Python has before the catalog loads.
func NewTable(items []types.SkyblockItem, logger *slog.Logger) *Table {
	if logger == nil {
		logger = slog.Default()
	}
	t := &Table{
		categories:   make(map[string]string),
		defaultHexes: make(map[string]string),
	}
	pieces := make(map[string]*orderedLabs, 5)
	for _, armor := range types.ArmorTypes() {
		table := &orderedLabs{}
		for _, hexCode := range ogFairy[armor] {
			table.set(newCandidate("OG Fairy #"+hexCode, mustHexToRGB(hexCode)))
		}
		pieces[string(armor)] = table
	}
	other := &orderedLabs{}
	for _, entry := range miscHexes {
		other.set(newCandidate(entry.Name, mustHexToRGB(entry.Hex)))
	}
	pieces[Other] = other

	for _, item := range items {
		if item.Category.IsText() {
			t.categories[item.ID] = item.Category.Text
		}
	}
	for _, item := range items {
		if table, ok := pieces[leatherSlot(item.Material)]; ok && item.Color.Truthy() {
			if rgb, ok := parseRGB(item.Color); ok {
				t.defaultHexes[item.ID] = RGBToHex(rgb[0], rgb[1], rgb[2])
				if name, ok := itemName(item); ok {
					table.set(newCandidate(name, rgb))
				}
			} else {
				logger.Warn(fmt.Sprintf("Skipped an invalid default color for %s.", item.ID))
			}
		}
		if hexCode, ok := dyeHex(item.Description); ok && strings.HasPrefix(item.ID, "DYE_") {
			if name, ok := itemName(item); ok {
				other.set(newCandidate(name, mustHexToRGB(hexCode)))
			}
		}
	}

	t.pieces = make(map[types.ArmorType][]Candidate, 4)
	t.candidates = make(map[types.ArmorType][]Candidate, 4)
	t.other = other.list
	for _, armor := range types.ArmorTypes() {
		piece := pieces[string(armor)]
		t.pieces[armor] = piece.list
		merged := &orderedLabs{list: slices.Clone(piece.list)}
		for _, candidate := range other.list {
			merged.set(candidate)
		}
		t.candidates[armor] = merged.list
	}
	return t
}

// itemName returns item.get("name", item_id) when it is text.
func itemName(item types.SkyblockItem) (string, bool) {
	switch item.Name.State {
	case types.TextMissing:
		return item.ID, true
	case types.TextSet:
		return item.Name.Text, true
	}
	return "", false
}

// leatherSlot returns the lowercased material without its LEATHER_ prefix,
// or "" when the material is not leather. Only ASCII is lowered: no other
// text can lower to a slot name in Python, and Go's lowering of a few
// characters, such as U+0130, differs from Python's.
func leatherSlot(material types.OptionalText) string {
	if !material.IsText() || !strings.HasPrefix(material.Text, "LEATHER_") {
		return ""
	}
	slot := strings.TrimPrefix(material.Text, "LEATHER_")
	for i := range len(slot) {
		if slot[i] >= 0x80 {
			return ""
		}
	}
	return strings.ToLower(slot)
}

// parseRGB reads a catalog color such as "255,0,0" with Python's
// tuple(map(int, color.split(","))). It fails for text that is not three
// integers from 0 to 255, and for a value that is not text.
func parseRGB(color types.OptionalText) ([3]int, bool) {
	var rgb [3]int
	if !color.IsText() {
		return rgb, false
	}
	parts := strings.Split(color.Text, ",")
	if len(parts) != 3 {
		// Python converts every part before it checks the count, but a
		// failure either way skips the color.
		return rgb, false
	}
	for i, part := range parts {
		value, err := format.ParsePyInt(part)
		if err != nil || value < 0 || value > 255 {
			return rgb, false
		}
		rgb[i] = int(value)
	}
	return rgb, true
}

const (
	dyePrefix string = "Combinable in Anvil Changes the color of an armor piece to #"
	dyeSuffix string = "!"
)

// dyeHex returns the hex code of a dye description that fully matches
// "Combinable in Anvil Changes the color of an armor piece to #XXXXXX!".
func dyeHex(description types.OptionalText) (string, bool) {
	if !description.IsText() {
		return "", false
	}
	text := description.Text
	if len(text) != len(dyePrefix)+6+len(dyeSuffix) ||
		!strings.HasPrefix(text, dyePrefix) || !strings.HasSuffix(text, dyeSuffix) {
		return "", false
	}
	hexCode := text[len(dyePrefix) : len(dyePrefix)+6]
	for _, r := range hexCode {
		if _, ok := hexDigit(r); !ok {
			return "", false
		}
	}
	return hexCode, true
}

func mustHexToRGB(hexCode string) [3]int {
	rgb, err := hexToRGB(hexCode)
	if err != nil {
		panic(err)
	}
	return rgb
}

func newCandidate(name string, rgb [3]int) Candidate {
	return Candidate{Name: name, Lab: RGBToLab(rgb[0], rgb[1], rgb[2]), RGB: rgb}
}

// orderedLabs is a name-to-color map that keeps the order names were first
// added, as a Python dict does.
type orderedLabs struct {
	list  []Candidate
	index map[string]int
}

func (o *orderedLabs) set(candidate Candidate) {
	if o.index == nil {
		o.index = make(map[string]int, len(o.list))
		for i, candidate := range o.list {
			o.index[candidate.Name] = i
		}
	}
	if at, ok := o.index[candidate.Name]; ok {
		o.list[at] = candidate
		return
	}
	o.index[candidate.Name] = len(o.list)
	o.list = append(o.list, candidate)
}

// Category returns the catalog category of an item.
func (t *Table) Category(itemID string) (string, bool) {
	category, ok := t.categories[itemID]
	return category, ok
}

// DefaultHex returns the default color of a leather item as six uppercase
// hex digits.
func (t *Table) DefaultHex(itemID string) (string, bool) {
	hexCode, ok := t.defaultHexes[itemID]
	return hexCode, ok
}

// ArmorColors returns a copy of one color table, in order: a slot name such
// as "helmet", or Other.
func (t *Table) ArmorColors(group string) []Candidate {
	if group == Other {
		return slices.Clone(t.other)
	}
	return slices.Clone(t.pieces[types.ArmorType(group)])
}

// IsCrystal reports a Crystal color on an item that is not Crystal armor.
func IsCrystal(itemID, hexCode string) bool {
	return crystalColors[hexCode] && !constants.CrystalIDs[itemID]
}

// IsFairy reports a Fairy color on an item that is not Fairy armor.
func IsFairy(itemID, hexCode string) bool {
	_, fairyArmor := constants.FairyIDs[itemID]
	return fairyColors[hexCode] && !fairyArmor
}

// IsOGFairy matches iTEM's FairyColours.isOGFairyColour. Any piece can have
// an original fairy color. The other colors in each slot's list were
// original only for that slot.
func (t *Table) IsOGFairy(itemID, hexCode string) bool {
	if ogFairyColors[hexCode] {
		return true
	}
	category := t.categories[itemID]
	for _, slot := range ogFairyOrder {
		if strings.Contains(itemID, slot.upper) || category == slot.upper {
			return slices.Contains(ogFairy[slot.armor], hexCode)
		}
	}
	return false
}

// ogFairyOrder is the order Python's is_og_fairy checks the slots in.
var ogFairyOrder = [...]struct {
	armor types.ArmorType
	upper string
}{
	{types.Boots, "BOOTS"},
	{types.Leggings, "LEGGINGS"},
	{types.Chestplate, "CHESTPLATE"},
	{types.Helmet, "HELMET"},
}

// IsSpook reports a Great Spook color on an item that is not Great Spook
// armor.
func IsSpook(itemID, hexCode string) bool {
	return spookColors[hexCode] && !constants.SpookIDs[itemID]
}

// IsBleached reports the bleached color.
func IsBleached(hexCode string) bool {
	return hexCode == bleachedHex
}

// IsGlitched reports the color that a glitch gave some items.
func IsGlitched(itemID, hexCode string) bool {
	color, ok := glitchedColors[itemID]
	return ok && color == hexCode
}

// IsVariant reports a color the item can have normally: its default, one of
// its variants, or any color for items that are dyed by design.
func (t *Table) IsVariant(itemID, hexCode string) bool {
	_, seymour := constants.SeymourIDs[itemID]
	defaultHex, hasDefault := t.defaultHexes[itemID]
	if seymour ||
		strings.HasPrefix(itemID, "LEATHER_") ||
		itemID == "GHOST_BOOTS" ||
		(hasDefault && hexCode == defaultHex) ||
		variantColors[itemID][hexCode] {
		return true
	}
	if _, ok := constants.FairyIDs[itemID]; ok {
		return fairyColors[hexCode]
	}
	if constants.CrystalIDs[itemID] {
		return crystalColors[hexCode]
	}
	if constants.SpookIDs[itemID] {
		return spookColors[hexCode]
	}
	return false
}

// ExoticType classifies a dye color on an item. ok is false when the color
// is not exotic: the item was dyed (extraAttributes has a true dye_item), or
// the color is one the item can have normally. hexCode is uppercased first,
// so lowercase hex works; callers pass ASCII hex.
func (t *Table) ExoticType(itemID, hexCode string, extraAttributes nbt.Compound) (exotic types.ExoticType, ok bool) {
	hexCode = strings.ToUpper(hexCode)
	if dye, found := extraAttributes.Get("dye_item"); found && nbt.Truthy(dye) {
		return "", false
	}
	if t.IsVariant(itemID, hexCode) {
		return "", false
	}
	switch {
	case IsGlitched(itemID, hexCode):
		return types.Glitched, true
	case IsBleached(hexCode):
		return types.Bleached, true
	case IsCrystal(itemID, hexCode):
		return types.Crystal, true
	case t.IsOGFairy(itemID, hexCode):
		return types.OGFairy, true
	case IsFairy(itemID, hexCode):
		return types.Fairy, true
	case IsSpook(itemID, hexCode):
		return types.Spook, true
	}
	return types.Exotic, true
}

// ClosestPieces returns every candidate for the slot, closest first, with its
// CIE76 distance from color. Equal distances keep the candidates' order.
func (t *Table) ClosestPieces(armor types.ArmorType, color Lab) ([]Match, error) {
	candidates, ok := t.candidates[armor]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownArmor, armor)
	}
	// Sorting by distance and then position gives the order of Python's
	// stable sort, and an unstable sort of that is faster than a stable one.
	type ranked struct {
		distance float64
		index    int
	}
	order := make([]ranked, len(candidates))
	for i, candidate := range candidates {
		order[i] = ranked{CompareDeltaCIE(color, candidate.Lab), i}
	}
	slices.SortFunc(order, func(a, b ranked) int {
		return cmp.Or(cmp.Compare(a.distance, b.distance), cmp.Compare(a.index, b.index))
	})
	matches := make([]Match, len(order))
	for i, entry := range order {
		candidate := candidates[entry.index]
		matches[i] = Match{Name: candidate.Name, Distance: entry.distance, RGB: candidate.RGB}
	}
	return matches, nil
}

// topGroups are the color families that get_top_5 shows once each.
var topGroups = [...]string{"Great Spook", "Crystal", "Fairy"}

// Top5 returns the five closest candidates for the slot. Only the closest
// match of each family (Great Spook, Crystal, Fairy) is kept.
func (t *Table) Top5(armor types.ArmorType, color Lab) ([]Match, error) {
	matches, err := t.ClosestPieces(armor, color)
	if err != nil {
		return nil, err
	}
	top := make([]Match, 0, 5)
	var seen [len(topGroups)]bool
	for _, match := range matches {
		if len(top) >= 5 {
			break
		}
		group := -1
		for i, name := range topGroups {
			if strings.Contains(match.Name, name) {
				group = i
				break
			}
		}
		if group >= 0 {
			if seen[group] {
				continue
			}
			seen[group] = true
		}
		top = append(top, match)
	}
	return top, nil
}

// Top5Hex is Top5 for a hex color, as Python's get_top_5 with a str.
func (t *Table) Top5Hex(armor types.ArmorType, hexCode string) ([]Match, error) {
	lab, err := HexToLab(hexCode)
	if err != nil {
		return nil, err
	}
	return t.Top5(armor, lab)
}

// Top5Int is Top5 for a 0xRRGGBB color, as Python's get_top_5 with an int.
func (t *Table) Top5Int(armor types.ArmorType, color int) ([]Match, error) {
	return t.Top5(armor, IntToLab(color))
}
