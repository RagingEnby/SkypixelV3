package minecraft

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ComponentKind says what one parsed piece of a MOTD is.
type ComponentKind uint8

const (
	// ComponentText is literal text.
	ComponentText ComponentKind = iota
	// ComponentColor is one of the sixteen color codes. Value is the code.
	ComponentColor
	// ComponentFormatting is a style code or the reset code. Value is the code.
	ComponentFormatting
	// ComponentInvalidFormatting is a code that Minecraft does not define.
	ComponentInvalidFormatting
	// ComponentWebColor is a hex color. Value is "#rrggbb".
	ComponentWebColor
	// ComponentTranslation is a translation key. It has no text form.
	ComponentTranslation
)

// Component is one piece of a parsed MOTD.
type Component struct {
	Kind  ComponentKind
	Value string
}

// MOTD is a server's message of the day, parsed the way mcstatus parses it.
type MOTD struct {
	// Parsed holds the pieces in order. It keeps codes that have no effect.
	Parsed []Component
	// Raw is the "description" value as the server sent it. It is nil when
	// the status had no description.
	Raw json.RawMessage
}

const resetCode string = "r"

// formattingStyle is one style a chat component can turn on or off.
type formattingStyle struct {
	// key is the component field, such as "bold".
	key  string
	code string
}

// formattingStyles lists the styles in the order mcstatus checks them.
var formattingStyles = [...]formattingStyle{
	{"bold", "l"},
	{"italic", "o"},
	{"underlined", "n"},
	{"strikethrough", "m"},
	{"obfuscated", "k"},
	{"reset", resetCode},
}

// colorNames maps a chat component color name to its code.
var colorNames = map[string]string{
	"BLACK":        "0",
	"DARK_BLUE":    "1",
	"DARK_GREEN":   "2",
	"DARK_AQUA":    "3",
	"DARK_RED":     "4",
	"DARK_PURPLE":  "5",
	"GOLD":         "6",
	"GRAY":         "7",
	"DARK_GRAY":    "8",
	"BLUE":         "9",
	"GREEN":        "a",
	"AQUA":         "b",
	"RED":          "c",
	"LIGHT_PURPLE": "d",
	"YELLOW":       "e",
	"WHITE":        "f",
}

// codeComponent classifies the text after a section sign.
func codeComponent(code string) Component {
	if len(code) == 1 {
		switch c := code[0]; {
		case (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f'):
			return Component{Kind: ComponentColor, Value: code}
		case strings.IndexByte("lonmkr", c) >= 0:
			return Component{Kind: ComponentFormatting, Value: code}
		}
	}
	return Component{Kind: ComponentInvalidFormatting, Value: code}
}

// Minecraft returns the MOTD as legacy text with section-sign codes. It
// matches mcstatus's Motd.to_minecraft, which the Python bot read as the
// status description.
func (m MOTD) Minecraft() string {
	var text strings.Builder
	for _, component := range m.Parsed {
		switch component.Kind {
		case ComponentText:
			text.WriteString(component.Value)
		case ComponentColor, ComponentFormatting, ComponentInvalidFormatting:
			text.WriteString("§")
			text.WriteString(component.Value)
		}
	}
	return text.String()
}

// Plain returns the MOTD text without colors or styles.
func (m MOTD) Plain() string {
	var text strings.Builder
	for _, component := range m.Parsed {
		if component.Kind == ComponentText {
			text.WriteString(component.Value)
		}
	}
	return text.String()
}

// parseMOTD parses a "description" value. raw is nil when the status had none.
func parseMOTD(raw json.RawMessage) (MOTD, error) {
	if raw == nil {
		return MOTD{}, nil
	}
	value, err := parseJSONValue(raw)
	if err != nil {
		return MOTD{}, err
	}
	var parsed []Component
	switch value.kind {
	case jsonString:
		parsed = parseMOTDString(nil, value.text)
	case jsonArray:
		// A list is shorthand for a component that has only children.
		wrapped := jsonValue{
			kind:   jsonObject,
			keys:   []string{"extra"},
			fields: map[string]jsonValue{"extra": value},
		}
		parsed, err = parseMOTDObject(wrapped, nil)
	case jsonObject:
		parsed, err = parseMOTDObject(value, nil)
	default:
		err = malformed("the description is %s, not a string, an object, or a list", raw)
	}
	if err != nil {
		return MOTD{}, err
	}
	return MOTD{Parsed: parsed, Raw: raw}, nil
}

// isCodeMarker reports whether r starts a formatting code. mcstatus accepts
// the pipe as well as the section sign and the ampersand.
func isCodeMarker(r rune) bool {
	return r == '§' || r == '&' || r == '|'
}

// isCodeChar reports whether r can follow a marker. Python's
// case-insensitive [0-9A-Z] also matches four letters outside ASCII.
func isCodeChar(r rune) bool {
	switch {
	case r >= '0' && r <= '9', r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z':
		return true
	}
	return r == 'İ' || r == 'ı' || r == 'ſ' || r == 'K'
}

// parseMOTDString appends the pieces of a legacy-formatted string to parsed.
func parseMOTDString(parsed []Component, raw string) []Component {
	start := 0
	for i := 0; i < len(raw); {
		marker, markerSize := utf8.DecodeRuneInString(raw[i:])
		if isCodeMarker(marker) {
			code, codeSize := utf8.DecodeRuneInString(raw[i+markerSize:])
			if codeSize > 0 && isCodeChar(code) {
				end := i + markerSize + codeSize
				parsed = appendMOTDElement(parsed, raw[start:i])
				parsed = appendMOTDElement(parsed, raw[i:end])
				i, start = end, end
				continue
			}
		}
		i += markerSize
	}
	return appendMOTDElement(parsed, raw[start:])
}

// appendMOTDElement appends one piece of a split string: a code or the text
// between two codes.
//
// mcstatus reads every piece that starts with a section sign or an ampersand
// as a code, even text such as "& more" that no code pattern matched. That
// text comes out lowercased behind a single section sign. The MOTD tracker's
// saved state holds text in that form, so this keeps the behavior.
func appendMOTDElement(parsed []Component, element string) []Component {
	if element == "" {
		return parsed
	}
	if !strings.HasPrefix(element, "§") && !strings.HasPrefix(element, "&") {
		return append(parsed, Component{Kind: ComponentText, Value: element})
	}
	return append(parsed, codeComponent(pythonLower(strings.TrimLeft(element, "&§"))))
}

// parseMOTDObject appends the pieces of one chat component to inherited,
// which holds the styles of the parent component.
func parseMOTDObject(item jsonValue, inherited []Component) ([]Component, error) {
	parsed := inherited
	if color, ok := item.present("color"); ok {
		component, err := parseMOTDColor(color)
		if err != nil {
			return nil, err
		}
		parsed = append(parsed, component)
	}
	for _, style := range formattingStyles {
		value, ok := item.present(style.key)
		if !ok {
			continue
		}
		component := Component{Kind: ComponentFormatting, Value: style.code}
		if value.kind == jsonBool && !value.boolean {
			// Some servers turn a style off that was never on.
			parsed = removeFirst(parsed, component)
			continue
		}
		parsed = append(parsed, component)
	}
	if text, ok := item.present("text"); ok {
		if text.kind != jsonString {
			return nil, malformed("a description component has a text that is not a string")
		}
		parsed = parseMOTDString(parsed, text.text)
	}
	if translate, ok := item.present("translate"); ok {
		parsed = append(parsed, Component{Kind: ComponentTranslation, Value: translate.text})
	}
	parsed = append(parsed, Component{Kind: ComponentFormatting, Value: resetCode})

	extra, ok := item.get("extra")
	if !ok {
		return parsed, nil
	}
	// Children inherit the styles of this component, but not its color.
	var styles []Component
	for _, component := range parsed {
		if component.Kind == ComponentFormatting && component.Value != resetCode {
			styles = append(styles, component)
		}
	}
	children, err := extraElements(extra)
	if err != nil {
		return nil, err
	}
	for _, child := range children {
		// Each child gets its own copy, because a child can remove a style.
		inheritedStyles := append([]Component(nil), styles...)
		switch child.kind {
		case jsonObject:
			pieces, err := parseMOTDObject(child, inheritedStyles)
			if err != nil {
				return nil, err
			}
			parsed = append(parsed, pieces...)
		case jsonString:
			parsed = append(parsed, parseMOTDString(inheritedStyles, child.text)...)
		default:
			return nil, malformed("a description component has a child that is not a string or an object")
		}
	}
	return parsed, nil
}

// extraElements returns what mcstatus gets when it loops over an "extra"
// value. Python loops over the characters of a string and the keys of an
// object, so those are accepted as well as a list.
func extraElements(extra jsonValue) ([]jsonValue, error) {
	switch extra.kind {
	case jsonArray:
		return extra.items, nil
	case jsonString:
		elements := make([]jsonValue, 0, len(extra.text))
		for _, r := range extra.text {
			elements = append(elements, jsonValue{kind: jsonString, text: string(r)})
		}
		return elements, nil
	case jsonObject:
		elements := make([]jsonValue, 0, len(extra.keys))
		for _, key := range extra.keys {
			elements = append(elements, jsonValue{kind: jsonString, text: key})
		}
		return elements, nil
	default:
		return nil, malformed("a description component has children that are not a list")
	}
}

func removeFirst(components []Component, target Component) []Component {
	for i, component := range components {
		if component == target {
			return append(components[:i], components[i+1:]...)
		}
	}
	return components
}

// parseMOTDColor reads a component's color: a color name, "reset", or a hex
// color.
func parseMOTDColor(color jsonValue) (Component, error) {
	if color.kind != jsonString {
		return Component{}, malformed("a description component has a color that is not a string")
	}
	if code, ok := colorNames[strings.ToUpper(color.text)]; ok {
		return Component{Kind: ComponentColor, Value: code}, nil
	}
	if color.text == "reset" {
		// Servers send reset as a color, but it clears the styles too.
		return Component{Kind: ComponentFormatting, Value: resetCode}, nil
	}
	hex, ok := webColor(color.text)
	if !ok {
		return Component{}, malformed("unable to parse the description color %s", strconv.Quote(color.text))
	}
	return Component{Kind: ComponentWebColor, Value: hex}, nil
}

// webColor normalizes a hex color such as "#fa0" or "ffaa00" to "#ffaa00".
func webColor(color string) (string, bool) {
	digits := []rune(strings.TrimLeft(color, "#"))
	switch len(digits) {
	case 3:
		digits = []rune{digits[0], digits[0], digits[1], digits[1], digits[2], digits[2]}
	case 6:
	default:
		return "", false
	}
	var rgb [3]int
	for i := range rgb {
		value, ok := pythonHexByte(digits[2*i], digits[2*i+1])
		if !ok {
			return "", false
		}
		rgb[i] = value
	}
	return fmt.Sprintf("#%02x%02x%02x", rgb[0], rgb[1], rgb[2]), true
}

// pythonHexByte parses two characters the way Python's int(text, 16) does and
// rejects a negative result. Python allows a sign or a space where a digit
// could be, so "+f" and " f" are valid and "-f" is not.
func pythonHexByte(first, second rune) (int, bool) {
	high, highOK := hexDigit(first)
	low, lowOK := hexDigit(second)
	switch {
	case highOK && lowOK:
		return high<<4 | low, true
	case lowOK && (first == '+' || unicode.IsSpace(first)):
		return low, true
	case lowOK && first == '-' && low == 0:
		return 0, true
	case highOK && unicode.IsSpace(second):
		return high, true
	}
	return 0, false
}

func hexDigit(r rune) (int, bool) {
	switch {
	case r >= '0' && r <= '9':
		return int(r - '0'), true
	case r >= 'a' && r <= 'f':
		return int(r-'a') + 10, true
	case r >= 'A' && r <= 'F':
		return int(r-'A') + 10, true
	}
	return 0, false
}

// pythonLower lowercases text the way Python's str.lower does. It differs
// from strings.ToLower for two letters: the dotted capital I becomes an i
// with a combining dot, and a capital sigma at the end of a word becomes the
// final sigma.
func pythonLower(text string) string {
	plain := true
	for _, r := range text {
		if r == 'İ' || r == 'Σ' {
			plain = false
			break
		}
	}
	if plain {
		return strings.ToLower(text)
	}
	runes := []rune(text)
	var lowered strings.Builder
	lowered.Grow(len(text) + 2)
	for i, r := range runes {
		switch r {
		case 'İ':
			lowered.WriteString("i̇")
		case 'Σ':
			if isFinalSigma(runes, i) {
				lowered.WriteRune('ς')
			} else {
				lowered.WriteRune('σ')
			}
		default:
			lowered.WriteRune(unicode.ToLower(r))
		}
	}
	return lowered.String()
}

// isFinalSigma reports whether the sigma at index i ends a word: a cased
// letter comes before it and none comes after it, skipping characters that
// case rules ignore.
func isFinalSigma(runes []rune, i int) bool {
	before := i - 1
	for before >= 0 && isCaseIgnorable(runes[before]) {
		before--
	}
	if before < 0 || !isCased(runes[before]) {
		return false
	}
	after := i + 1
	for after < len(runes) && isCaseIgnorable(runes[after]) {
		after++
	}
	return after == len(runes) || !isCased(runes[after])
}

func isCased(r rune) bool {
	return unicode.IsUpper(r) || unicode.IsLower(r) || unicode.IsTitle(r) ||
		unicode.Is(unicode.Other_Lowercase, r) || unicode.Is(unicode.Other_Uppercase, r)
}

// isCaseIgnorable approximates Unicode's Case_Ignorable property: marks,
// format characters, modifier letters and symbols, and the punctuation that
// can sit inside a word.
func isCaseIgnorable(r rune) bool {
	if unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf, unicode.Lm, unicode.Sk) {
		return true
	}
	switch r {
	case '\'', '.', ':', '·', '·', '՟', '״', '‘', '’',
		'․', '‧', '︓', '﹒', '﹕', '＇', '．', '：':
		return true
	}
	return false
}
