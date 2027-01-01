package nbt

import (
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

// The NBT tag types.
const (
	tagEnd       byte = 0
	tagByte      byte = 1
	tagShort     byte = 2
	tagInt       byte = 3
	tagLong      byte = 4
	tagFloat     byte = 5
	tagDouble    byte = 6
	tagByteArray byte = 7
	tagString    byte = 8
	tagList      byte = 9
	tagCompound  byte = 10
	tagIntArray  byte = 11
	tagLongArray byte = 12
)

// maxParseCost is the deepest container the Python nbt parser reaches before
// it raises RecursionError, measured in Python stack frames above the root
// compound. A compound inside a compound costs one frame and anything inside
// a list costs two, because the parser builds list elements through their
// constructor. The number was measured with the bot's stack depth: an item
// with 980 nested compounds or 490 nested lists decodes, one more fails.
const maxParseCost int = 983

var (
	errEOF          = errors.New("nbt: unexpected end of data")
	errRootType     = errors.New("nbt: first record is not a compound tag")
	errTooDeepParse = errors.New("nbt: nesting exceeds the recursion limit")
	errEndList      = errors.New("nbt: list of TAG_End with elements")
	errNegativeSize = errors.New("nbt: negative array length")
)

// parser reads NBT from a byte slice. Every string it returns is a copy, so
// the slice can be reused after parsing.
type parser struct {
	data []byte
	pos  int
}

// parseRoot reads the root compound. Data after it is ignored, as in Python.
func parseRoot(data []byte) (Compound, error) {
	p := parser{data: data}
	kind, err := p.byte()
	if err != nil {
		return nil, err
	}
	if kind != tagCompound {
		return nil, errRootType
	}
	// The root name is decoded only so a bad name fails as it does in Python.
	if _, err := p.string(); err != nil {
		return nil, err
	}
	return p.compound(0)
}

func (p *parser) need(n int) ([]byte, error) {
	if n < 0 || n > len(p.data)-p.pos {
		return nil, errEOF
	}
	chunk := p.data[p.pos : p.pos+n]
	p.pos += n
	return chunk, nil
}

func (p *parser) byte() (byte, error) {
	if p.pos >= len(p.data) {
		return 0, errEOF
	}
	b := p.data[p.pos]
	p.pos++
	return b, nil
}

func (p *parser) uint16() (uint16, error) {
	chunk, err := p.need(2)
	if err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint16(chunk), nil
}

func (p *parser) uint32() (uint32, error) {
	chunk, err := p.need(4)
	if err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint32(chunk), nil
}

func (p *parser) uint64() (uint64, error) {
	chunk, err := p.need(8)
	if err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint64(chunk), nil
}

func (p *parser) string() (string, error) {
	size, err := p.uint16()
	if err != nil {
		return "", err
	}
	chunk, err := p.need(int(size))
	if err != nil {
		return "", err
	}
	return decodeMUTF8(chunk)
}

// key reads a compound key. Common SkyBlock keys come from a fixed table so
// they do not allocate.
func (p *parser) key() (string, error) {
	size, err := p.uint16()
	if err != nil {
		return "", err
	}
	chunk, err := p.need(int(size))
	if err != nil {
		return "", err
	}
	if known, ok := commonKeys[string(chunk)]; ok {
		return known, nil
	}
	return decodeMUTF8(chunk)
}

func validType(kind byte) bool {
	return kind >= tagByte && kind <= tagLongArray
}

func (p *parser) compound(cost int) (Compound, error) {
	if cost > maxParseCost {
		return nil, errTooDeepParse
	}
	var fields builder
	for {
		kind, err := p.byte()
		if err != nil {
			return nil, err
		}
		if kind == tagEnd {
			return fields.compound(), nil
		}
		name, err := p.key()
		if err != nil {
			return nil, err
		}
		if !validType(kind) {
			return nil, fmt.Errorf("nbt: unrecognised tag type %d", int8(kind))
		}
		value, err := p.value(kind, cost+1)
		if err != nil {
			return nil, err
		}
		fields.set(name, value)
	}
}

func (p *parser) list(cost int) (List, error) {
	if cost > maxParseCost {
		return nil, errTooDeepParse
	}
	kind, err := p.byte()
	if err != nil {
		return nil, err
	}
	size, err := p.uint32()
	if err != nil {
		return nil, err
	}
	length := int(int32(size))
	if length <= 0 {
		// Python loops over range(length), so the element type is never
		// looked up and a negative length gives an empty list.
		return List{}, nil
	}
	if kind == tagEnd {
		return nil, errEndList
	}
	if !validType(kind) {
		return nil, fmt.Errorf("nbt: unrecognised list type %d", int8(kind))
	}
	// Every element takes at least one byte, which bounds the allocation.
	items := make(List, 0, min(length, len(p.data)-p.pos))
	for range length {
		value, err := p.value(kind, cost+2)
		if err != nil {
			return nil, err
		}
		items = append(items, value)
	}
	return items, nil
}

func (p *parser) value(kind byte, cost int) (any, error) {
	switch kind {
	case tagByte:
		b, err := p.byte()
		return int(int8(b)), err
	case tagShort:
		v, err := p.uint16()
		return int(int16(v)), err
	case tagInt:
		v, err := p.uint32()
		return int(int32(v)), err
	case tagLong:
		v, err := p.uint64()
		return int(int64(v)), err
	case tagFloat:
		v, err := p.uint32()
		return float64(math.Float32frombits(v)), err
	case tagDouble:
		v, err := p.uint64()
		return math.Float64frombits(v), err
	case tagByteArray:
		return p.byteArray()
	case tagString:
		return p.string()
	case tagList:
		return p.list(cost)
	case tagCompound:
		return p.compound(cost)
	case tagIntArray:
		return p.intArray(4)
	case tagLongArray:
		return p.intArray(8)
	}
	return nil, fmt.Errorf("nbt: unrecognised tag type %d", int8(kind))
}

// byteArray returns the bytes as base64 text, the form ensure_all_decoded
// stores them in. A negative or short length always fails in Python too:
// the parser reads to the end of the data and the enclosing compound then
// finds no TAG_End.
func (p *parser) byteArray() (string, error) {
	size, err := p.uint32()
	if err != nil {
		return "", err
	}
	length := int(int32(size))
	if length < 0 {
		return "", errNegativeSize
	}
	chunk, err := p.need(length)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(chunk), nil
}

func (p *parser) intArray(width int) ([]int, error) {
	size, err := p.uint32()
	if err != nil {
		return nil, err
	}
	length := int(int32(size))
	if length < 0 {
		return nil, errNegativeSize
	}
	if length > (len(p.data)-p.pos)/width {
		return nil, errEOF
	}
	chunk, _ := p.need(length * width)
	values := make([]int, length)
	for i := range values {
		if width == 4 {
			values[i] = int(int32(binary.BigEndian.Uint32(chunk[i*4:])))
		} else {
			values[i] = int(int64(binary.BigEndian.Uint64(chunk[i*8:])))
		}
	}
	return values, nil
}

// commonKeys holds the keys most SkyBlock items repeat, so reading them
// does not allocate a new string each time.
var commonKeys = func() map[string]string {
	keys := []string{
		"i", "id", "Count", "tag", "Damage", "display", "Name", "Lore", "color",
		"ExtraAttributes", "uuid", "timestamp", "originTag", "enchantments",
		"modifier", "petInfo", "ench", "Unbreakable", "HideFlags", "SkullOwner",
		"Id", "Properties", "textures", "Value", "Signature", "rarity_upgrades",
		"hot_potato_count", "upgrade_level", "dungeon_item_level", "gems",
		"donated_museum", "dye_item", "runes", "attributes", "champion_combat_xp",
		"anvil_uses", "art_of_war_count", "recipient_name", "edition", "boss_tier",
		"baseStatBoostPercentage", "item_tier", "stats_book", "farmed_cultivating",
		"hecatomb_s_runs", "power_ability_scroll", "ability_scroll", "unlocked_slots",
		"captured_player", "captured_date", "new_year_cake_bag_data", "winning_bid",
		"auction", "bid", "player", "is_shiny", "thunder_charge", "spray",
	}
	table := make(map[string]string, len(keys))
	for _, key := range keys {
		table[key] = key
	}
	return table
}()
