package nbt

import (
	"encoding/base64"
	"errors"
	"math"
	"strconv"
	"strings"
)

// Python's ensure_all_decoded recurses once per nested value and runs into
// the recursion limit. With the bot's stack depth, a value nested 990 levels
// below the item decodes and one more level fails. Parsing petInfo text also
// calls json.loads, which takes three more frames, so a petInfo string more
// than 988 levels down fails even when its JSON is flat.
const (
	maxValueDepth   int = 990
	maxPetInfoDepth int = 988
	// maxJSONDepth stops runaway recursion on text that did not come from
	// NBT. NBT strings are at most 65535 bytes, so they never reach it.
	maxJSONDepth int = 1 << 20
)

const petInfoKey string = "petInfo"

var errJSONTooDeep = errors.New("json: nesting exceeds the parser limit")

// EnsureAllDecoded ports Python's ensure_all_decoded for a value built in Go.
// It parses each petInfo text value that is valid JSON, recursively, and
// turns each []byte into base64 text. Compounds and lists are changed in
// place. It returns ErrTooDeep where Python would hit its recursion limit.
// Decode already applies this to every item.
func EnsureAllDecoded(value any) (any, error) {
	return ensure(value, 0)
}

func ensure(value any, depth int) (any, error) {
	if depth > maxValueDepth {
		return nil, ErrTooDeep
	}
	switch v := value.(type) {
	case Compound:
		for i := range v {
			field := &v[i]
			if text, ok := field.Value.(string); ok && field.Key == petInfoKey {
				if depth+1 > maxPetInfoDepth {
					return nil, ErrTooDeep
				}
				parsed, err := parsePythonJSON(text)
				if errors.Is(err, errJSONTooDeep) {
					return nil, ErrTooDeep
				}
				if err == nil {
					field.Value = parsed
				}
			}
			decoded, err := ensure(field.Value, depth+1)
			if err != nil {
				return nil, err
			}
			field.Value = decoded
		}
		return v, nil
	case List:
		for i := range v {
			decoded, err := ensure(v[i], depth+1)
			if err != nil {
				return nil, err
			}
			v[i] = decoded
		}
		return v, nil
	case []any:
		return ensure(List(v), depth)
	case []int:
		if len(v) > 0 && depth+1 > maxValueDepth {
			return nil, ErrTooDeep
		}
		return v, nil
	case []byte:
		return base64.StdEncoding.EncodeToString(v), nil
	}
	return value, nil
}

// jsonError is returned for text that Python's json.loads rejects.
type jsonError struct {
	msg string
	pos int
}

func (e *jsonError) Error() string {
	return "json: " + e.msg + " at offset " + strconv.Itoa(e.pos)
}

// parsePythonJSON parses text the way Python's json.loads does, so the same
// petInfo texts parse and the same ones stay text:
//
//   - NaN, Infinity, and -Infinity are numbers
//   - a number with a fraction or exponent is a float64, others are ints
//   - a repeated object key keeps its first position and last value
//   - control characters inside strings are errors
//   - only space, tab, newline, and carriage return count as whitespace
//
// Python parses an integer of any size up to 4300 digits. An integer outside
// the int64 range is an error here, so its petInfo stays text. PyMongo could
// not have stored the Python value either. A lone surrogate escape becomes
// U+FFFD.
func parsePythonJSON(text string) (any, error) {
	p := jsonParser{s: text}
	p.skipSpace()
	value, err := p.value(0)
	if err != nil {
		return nil, err
	}
	p.skipSpace()
	if p.pos != len(p.s) {
		return nil, p.fail("extra data")
	}
	return value, nil
}

type jsonParser struct {
	s   string
	pos int
}

func (p *jsonParser) fail(msg string) error {
	return &jsonError{msg: msg, pos: p.pos}
}

func (p *jsonParser) skipSpace() {
	for p.pos < len(p.s) {
		switch p.s[p.pos] {
		case ' ', '\t', '\n', '\r':
			p.pos++
		default:
			return
		}
	}
}

func (p *jsonParser) literal(word string, value any) (any, error) {
	if !strings.HasPrefix(p.s[p.pos:], word) {
		return nil, p.fail("expecting value")
	}
	p.pos += len(word)
	return value, nil
}

func (p *jsonParser) value(depth int) (any, error) {
	if depth > maxJSONDepth {
		return nil, errJSONTooDeep
	}
	if p.pos >= len(p.s) {
		return nil, p.fail("expecting value")
	}
	switch c := p.s[p.pos]; c {
	case '"':
		p.pos++
		return p.string()
	case '{':
		p.pos++
		return p.object(depth)
	case '[':
		p.pos++
		return p.array(depth)
	case 'n':
		return p.literal("null", nil)
	case 't':
		return p.literal("true", true)
	case 'f':
		return p.literal("false", false)
	case 'N':
		return p.literal("NaN", math.NaN())
	case 'I':
		return p.literal("Infinity", math.Inf(1))
	case '-':
		if strings.HasPrefix(p.s[p.pos:], "-Infinity") {
			p.pos += len("-Infinity")
			return math.Inf(-1), nil
		}
	}
	return p.number()
}

func (p *jsonParser) object(depth int) (any, error) {
	var fields builder
	p.skipSpace()
	if p.pos < len(p.s) && p.s[p.pos] == '}' {
		p.pos++
		return Compound{}, nil
	}
	for {
		if p.pos >= len(p.s) || p.s[p.pos] != '"' {
			return nil, p.fail("expecting property name enclosed in double quotes")
		}
		p.pos++
		key, err := p.string()
		if err != nil {
			return nil, err
		}
		p.skipSpace()
		if p.pos >= len(p.s) || p.s[p.pos] != ':' {
			return nil, p.fail("expecting ':' delimiter")
		}
		p.pos++
		p.skipSpace()
		value, err := p.value(depth + 1)
		if err != nil {
			return nil, err
		}
		fields.set(key.(string), value)
		p.skipSpace()
		if p.pos < len(p.s) && p.s[p.pos] == '}' {
			p.pos++
			return fields.compound(), nil
		}
		if p.pos >= len(p.s) || p.s[p.pos] != ',' {
			return nil, p.fail("expecting ',' delimiter")
		}
		p.pos++
		p.skipSpace()
	}
}

func (p *jsonParser) array(depth int) (any, error) {
	items := List{}
	p.skipSpace()
	if p.pos < len(p.s) && p.s[p.pos] == ']' {
		p.pos++
		return items, nil
	}
	for {
		value, err := p.value(depth + 1)
		if err != nil {
			return nil, err
		}
		items = append(items, value)
		p.skipSpace()
		if p.pos < len(p.s) && p.s[p.pos] == ']' {
			p.pos++
			return items, nil
		}
		if p.pos >= len(p.s) || p.s[p.pos] != ',' {
			return nil, p.fail("expecting ',' delimiter")
		}
		p.pos++
		p.skipSpace()
	}
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// number follows the C scanner in Python's _json module, including how it
// backs off an exponent with no digits.
func (p *jsonParser) number() (any, error) {
	start := p.pos
	i := p.pos
	if i < len(p.s) && p.s[i] == '-' {
		i++
	}
	switch {
	case i < len(p.s) && p.s[i] >= '1' && p.s[i] <= '9':
		i++
		for i < len(p.s) && isDigit(p.s[i]) {
			i++
		}
	case i < len(p.s) && p.s[i] == '0':
		i++
	default:
		return nil, p.fail("expecting value")
	}
	isFloat := false
	if i+1 < len(p.s) && p.s[i] == '.' && isDigit(p.s[i+1]) {
		isFloat = true
		i += 2
		for i < len(p.s) && isDigit(p.s[i]) {
			i++
		}
	}
	if i < len(p.s) && (p.s[i] == 'e' || p.s[i] == 'E') {
		exponent := i
		i++
		if i < len(p.s) && (p.s[i] == '+' || p.s[i] == '-') {
			i++
		}
		digits := i
		for i < len(p.s) && isDigit(p.s[i]) {
			i++
		}
		if i > digits {
			isFloat = true
		} else {
			i = exponent
		}
	}
	p.pos = i
	literal := p.s[start:i]
	if isFloat {
		// ParseFloat returns ±Inf or 0 with ErrRange where Python's float()
		// returns the same values without an error.
		value, err := strconv.ParseFloat(literal, 64)
		if err != nil && !errors.Is(err, strconv.ErrRange) {
			return nil, err
		}
		return value, nil
	}
	value, err := strconv.ParseInt(literal, 10, 64)
	if err != nil {
		return nil, err
	}
	return int(value), nil
}

// string reads a JSON string after its opening quote, as Python's strict
// scanstring does.
func (p *jsonParser) string() (any, error) {
	start := p.pos
	// Fast path: no escapes and no control characters.
	for i := start; i < len(p.s); i++ {
		c := p.s[i]
		if c == '"' {
			p.pos = i + 1
			return p.s[start:i], nil
		}
		if c == '\\' || c < 0x20 {
			break
		}
	}
	var out strings.Builder
	for {
		if p.pos >= len(p.s) {
			return nil, p.fail("unterminated string")
		}
		c := p.s[p.pos]
		switch {
		case c == '"':
			p.pos++
			return out.String(), nil
		case c < 0x20:
			return nil, p.fail("invalid control character")
		case c != '\\':
			out.WriteByte(c)
			p.pos++
			continue
		}
		p.pos++
		if p.pos >= len(p.s) {
			return nil, p.fail("unterminated string")
		}
		escape := p.s[p.pos]
		p.pos++
		switch escape {
		case '"', '\\', '/':
			out.WriteByte(escape)
		case 'b':
			out.WriteByte('\b')
		case 'f':
			out.WriteByte('\f')
		case 'n':
			out.WriteByte('\n')
		case 'r':
			out.WriteByte('\r')
		case 't':
			out.WriteByte('\t')
		case 'u':
			r, err := p.hex4()
			if err != nil {
				return nil, err
			}
			if r >= 0xD800 && r <= 0xDBFF && strings.HasPrefix(p.s[p.pos:], `\u`) {
				save := p.pos
				p.pos += 2
				low, err := p.hex4()
				if err != nil {
					return nil, err
				}
				if low >= 0xDC00 && low <= 0xDFFF {
					r = 0x10000 + (r-0xD800)<<10 + (low - 0xDC00)
				} else {
					p.pos = save
				}
			}
			out.WriteRune(r)
		default:
			return nil, p.fail("invalid \\escape")
		}
	}
}

func (p *jsonParser) hex4() (rune, error) {
	if len(p.s)-p.pos < 4 {
		return 0, p.fail("invalid \\uXXXX escape")
	}
	var r rune
	for _, c := range []byte(p.s[p.pos : p.pos+4]) {
		r <<= 4
		switch {
		case c >= '0' && c <= '9':
			r |= rune(c - '0')
		case c >= 'a' && c <= 'f':
			r |= rune(c-'a') + 10
		case c >= 'A' && c <= 'F':
			r |= rune(c-'A') + 10
		default:
			return 0, p.fail("invalid \\uXXXX escape")
		}
	}
	p.pos += 4
	return r, nil
}
