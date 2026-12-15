// Package items ports skypixel/domain/items.py: repairs for old item
// documents, item images and embed colors, and MongoDB query builders for
// player names, ranks, and cake souls.
package items

import (
	"fmt"
	"math"
	"reflect"
	"strings"
	"unicode"
	"unicode/utf8"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/RagingEnby/SkypixelV3/internal/catalog"
	"github.com/RagingEnby/SkypixelV3/internal/constants"
	"github.com/RagingEnby/SkypixelV3/internal/format"
	"github.com/RagingEnby/SkypixelV3/internal/types"
)

// colorCodePattern matches any run of Minecraft color codes.
const colorCodePattern string = "(§[0-9a-fk-or])*"

// Error is an error from this package. Its message is the text of the
// matching Python exception.
type Error struct{ Message string }

func (e *Error) Error() string { return e.Message }

// ErrNoPlayer is returned by MakePlayerRegex when both the rank and the
// player name are empty, where Python raises ValueError.
var ErrNoPlayer error = &Error{Message: "Provide a player name or a rank."}

// MissingFieldError reports a document field that Python reads with
// item[field] and that is missing, where Python raises KeyError.
type MissingFieldError struct{ Field string }

func (e *MissingFieldError) Error() string { return format.PyReprString(e.Field) }

// FixItem repairs old owner and timestamp fields before an item is shown, as
// Python's fix_item does. It returns a shallow copy and leaves item alone.
//
//   - previousOwners becomes an empty list when it is not a list.
//   - createdAt moves to created_at.
//   - lastChecked, start, and created_at become 0 when they are documents.
//   - An integer created_at below 100,000,000,000 in size is in seconds and
//     becomes milliseconds.
//
// Numbers that this function writes are int64.
func FixItem(item types.Document) types.Document {
	fixed := make(types.Document, len(item)+1)
	for key, value := range item {
		fixed[key] = value
	}
	if !isList(fixed["previousOwners"]) {
		fixed["previousOwners"] = bson.A{}
	}
	if value, ok := fixed["createdAt"]; ok {
		delete(fixed, "createdAt")
		fixed["created_at"] = value
	}
	for _, field := range [...]string{"lastChecked", "start", "created_at"} {
		if isDocument(fixed[field]) {
			fixed[field] = int64(0)
		}
	}
	if seconds, ok := pyInt(fixed["created_at"]); ok && seconds > -100_000_000_000 && seconds < 100_000_000_000 {
		fixed["created_at"] = seconds * 1000
	}
	return fixed
}

// GetItemImage returns the image URL for an item document, as Python's
// get_item_image does. itemId is required.
func GetItemImage(cat *catalog.Catalog, item types.Document) (string, error) {
	itemID, err := requireString(item, "itemId")
	if err != nil {
		return "", err
	}
	var durability *int
	if index, ok := dyeIndex(lookup(item["extraAttributes"], "soul_durability")); ok {
		durability = &index
	}
	return cat.ItemImage(itemID, colorText(item["colour"]), durability), nil
}

// GetItemColor returns the embed color for an item document, as Python's
// get_item_color does: the item's own colour, then the dye color of a cake
// soul, then the rarity color.
func GetItemColor(item types.Document) (int, error) {
	if colour := item["colour"]; truthy(colour) {
		text, ok := colour.(string)
		if !ok {
			return 0, &Error{Message: "int() can't convert non-string with explicit base"}
		}
		return parseHexInt(text)
	}
	itemID, ok := item["itemId"]
	if !ok {
		return 0, &MissingFieldError{Field: "itemId"}
	}
	if itemID == "CAKE_SOUL" {
		if index, ok := dyeIndex(lookup(item["extraAttributes"], "soul_durability")); ok {
			return constants.MinecraftDyes[index].Hex, nil
		}
	}
	if rarity, ok := item["rarity"].(string); ok {
		if color, ok := constants.RarityColors[rarity]; ok {
			return color, nil
		}
	}
	return constants.DefaultEmbedColor, nil
}

// MakePlayernameRegex matches a stored player name with any rank in front
// and any color codes after it, ignoring case.
func MakePlayernameRegex(playername string) bson.D {
	return bson.D{
		{Key: "$regex", Value: "(§7| )" + PyEscape(playername) + colorCodePattern + "$"},
		{Key: "$options", Value: "i"},
	}
}

// MakeRankRegex matches a stored player name that starts with rank, allowing
// color codes between its characters. RankNon matches a name with no space,
// which is a name without a rank.
func MakeRankRegex(rank types.PrefixRank) bson.D {
	if rank == types.RankNon {
		// A positive regex, because $not would also match a missing field.
		return bson.D{{Key: "$regex", Value: "^[^ ]*$"}}
	}
	return bson.D{{Key: "$regex", Value: "^" + colorCodePattern + rankPattern(rank)}}
}

// MakePlayerRegex matches a stored player name by rank, name, or both. It
// returns ErrNoPlayer when both are empty.
func MakePlayerRegex(rank types.PrefixRank, playername string) (bson.D, error) {
	switch {
	case playername != "" && rank != "":
		// The stored text is the rank, a space, and the name, with color
		// codes anywhere between. A player without a rank is stored as §7
		// and the name.
		name := PyEscape(playername) + colorCodePattern + "$"
		if rank == types.RankNon {
			return bson.D{
				{Key: "$regex", Value: "^[^ ]*§7" + name},
				{Key: "$options", Value: "i"},
			}, nil
		}
		return bson.D{
			{Key: "$regex", Value: "^" + colorCodePattern + rankPattern(rank) + ".*(§7| )" + name},
			{Key: "$options", Value: "i"},
		}, nil
	case playername != "":
		return MakePlayernameRegex(playername), nil
	case rank != "":
		return MakeRankRegex(rank), nil
	}
	return nil, ErrNoPlayer
}

// PlayerFilter matches a player by rank, name, or both. It returns nil when
// both are empty, where Python returns None.
func PlayerFilter(rank types.PrefixRank, playername string) bson.D {
	if playername == "" && rank == "" {
		return nil
	}
	query, _ := MakePlayerRegex(rank, playername)
	return query
}

// SearchSoulsQuery turns a search into a cake soul query, as Python's
// search_souls_query does. It drops nil values, sets the item ID, and
// requires a captured player when the search names none. query is not
// changed.
func SearchSoulsQuery(query types.Document) types.Document {
	result := make(types.Document, len(query)+2)
	for key, value := range query {
		if value != nil {
			result[key] = value
		}
	}
	result["itemId"] = "CAKE_SOUL"
	if !truthy(result["extraAttributes.captured_player"]) {
		result["extraAttributes.captured_player"] = bson.D{{Key: "$exists", Value: true}}
	}
	return result
}

// rankPattern escapes each character of rank and allows color codes between
// them.
func rankPattern(rank types.PrefixRank) string {
	chars := make([]string, 0, len(rank))
	for _, r := range string(rank) {
		chars = append(chars, PyEscape(string(r)))
	}
	return strings.Join(chars, colorCodePattern)
}

// PyEscape escapes text as Python's re.escape does. Python 3.7 and later
// escape only these characters: ()[]{}?*+-|^$\.&~# and whitespace from
// \t to \r and space. Go regexp and MongoDB's PCRE both read each of these
// escapes as the plain character.
func PyEscape(text string) string {
	var out strings.Builder
	out.Grow(len(text))
	for _, r := range text {
		if strings.ContainsRune("()[]{}?*+-|^$\\.&~# \t\n\r\v\f", r) {
			out.WriteByte('\\')
		}
		out.WriteRune(r)
	}
	return out.String()
}

func requireString(item types.Document, field string) (string, error) {
	value, ok := item[field]
	if !ok {
		return "", &MissingFieldError{Field: field}
	}
	if text, ok := value.(string); ok {
		return text, nil
	}
	// Python formats a non-string ID into the URL with str().
	return fmt.Sprint(value), nil
}

// colorText returns the colour value for an image URL. Python passes it to
// str.format, and a falsy value means no color.
func colorText(value any) string {
	if !truthy(value) {
		return ""
	}
	if text, ok := value.(string); ok {
		return text
	}
	return fmt.Sprint(value)
}

// lookup returns document[key] for any document type the driver decodes,
// or nil.
func lookup(document any, key string) any {
	switch doc := document.(type) {
	case bson.M:
		return doc[key]
	case map[string]any:
		return doc[key]
	case bson.D:
		for _, field := range doc {
			if field.Key == key {
				return field.Value
			}
		}
	case bson.Raw:
		if value, err := doc.LookupErr(key); err == nil {
			var decoded any
			if value.Unmarshal(&decoded) == nil {
				return decoded
			}
		}
	}
	return nil
}

// dyeIndex reports the MinecraftDyes key equal to value, as Python's
// "value in MINECRAFT_DYES" does: an int, a bool, or a whole float.
func dyeIndex(value any) (int, bool) {
	var index int64
	if number, ok := pyInt(value); ok {
		index = number
	} else {
		var real float64
		switch v := value.(type) {
		case float64:
			real = v
		case float32:
			real = float64(v)
		default:
			return 0, false
		}
		if real != math.Trunc(real) || real < 0 || real > 15 {
			return 0, false
		}
		index = int64(real)
	}
	if _, ok := constants.MinecraftDyes[int(index)]; !ok || index < 0 || index > 15 {
		return 0, false
	}
	return int(index), true
}

// pyInt returns value as an integer when Python's isinstance(value, int)
// holds, which includes bool.
func pyInt(value any) (int64, bool) {
	switch v := value.(type) {
	case int:
		return int64(v), true
	case int32:
		return int64(v), true
	case int64:
		return v, true
	case bool:
		if v {
			return 1, true
		}
		return 0, true
	}
	return 0, false
}

// isList reports whether value is a list, as Python's isinstance(value,
// list) does for decoded BSON.
func isList(value any) bool {
	switch value.(type) {
	case bson.A, []any:
		return true
	case nil, []byte, string:
		return false
	}
	return reflect.ValueOf(value).Kind() == reflect.Slice
}

// isDocument reports whether value is an embedded document, as Python's
// isinstance(value, dict) does for decoded BSON.
func isDocument(value any) bool {
	switch value.(type) {
	case bson.M, bson.D, map[string]any, bson.Raw:
		return true
	}
	return false
}

// truthy reports whether Python would treat value as true: nil, false,
// zero numbers, and empty text, lists, and documents are false.
func truthy(value any) bool {
	if value == nil {
		return false
	}
	switch v := value.(type) {
	case bson.Null, bson.Undefined:
		return false
	case bson.Decimal128:
		return !v.IsZero()
	}
	reflected := reflect.ValueOf(value)
	switch reflected.Kind() {
	case reflect.Bool:
		return reflected.Bool()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return reflected.Int() != 0
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return reflected.Uint() != 0
	case reflect.Float32, reflect.Float64:
		return reflected.Float() != 0
	case reflect.String, reflect.Slice, reflect.Map:
		return reflected.Len() > 0
	}
	return true
}

// parseHexInt parses text as Python's int(text, 16) does: surrounding
// whitespace, a sign, a 0x prefix, single underscores between digits, and
// decimal digits from any script are allowed. The error message is the
// Python ValueError text.
func parseHexInt(text string) (int, error) {
	fail := func() (int, error) {
		return 0, &Error{Message: "invalid literal for int() with base 16: " + format.PyReprString(text)}
	}
	// Python first turns decimal digits from any script into ASCII digits.
	var ascii strings.Builder
	for _, r := range strings.TrimFunc(text, unicode.IsSpace) {
		if r < utf8.RuneSelf {
			ascii.WriteRune(r)
		} else if digit, ok := format.DecimalDigit(r); ok {
			ascii.WriteByte(byte('0' + digit))
		} else {
			return fail()
		}
	}
	body := ascii.String()
	negative := false
	if body != "" && (body[0] == '+' || body[0] == '-') {
		negative = body[0] == '-'
		body = body[1:]
	}
	afterPrefix := false
	if len(body) >= 2 && body[0] == '0' && (body[1] == 'x' || body[1] == 'X') {
		body = body[2:]
		afterPrefix = true
	}
	if body == "" {
		return fail()
	}
	var value uint64
	digits := 0
	underscore := false
	for i := 0; i < len(body); i++ {
		c := body[i]
		if c == '_' {
			if underscore || (digits == 0 && !afterPrefix) {
				return fail()
			}
			underscore = true
			continue
		}
		digit, ok := hexDigit(c)
		if !ok {
			return fail()
		}
		underscore = false
		digits++
		if value > (math.MaxInt64-uint64(digit))/16 {
			// Python ints have no limit. A value this large is no color.
			return 0, &Error{Message: "The color " + format.PyReprString(text) + " is too large."}
		}
		value = value*16 + uint64(digit)
	}
	if underscore || digits == 0 {
		return fail()
	}
	if negative {
		return -int(value), nil
	}
	return int(value), nil
}

func hexDigit(c byte) (int, bool) {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0'), true
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10, true
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10, true
	}
	return 0, false
}
