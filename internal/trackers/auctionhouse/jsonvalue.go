package auctionhouse

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strconv"
	"unicode/utf16"
	"unicode/utf8"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// The auction API's JSON is decoded into the values Python's json.loads
// returns, so the upload documents and alert rules see the same data:
//
//   - bson.D for an object, with keys in order. A repeated key keeps its
//     first position and its last value, as a Python dict does.
//   - bson.A for an array.
//   - int for an integer that fits in int64. The MongoDB driver stores it as
//     int32 when it fits and int64 otherwise, as PyMongo stores a Python int.
//   - uint64 for an integer above int64. The driver cannot store it, so the
//     upload queue drops the document, as PyMongo did with an OverflowError.
//   - float64 for a number with a fraction or exponent, and for NaN,
//     Infinity, and -Infinity, which Python's parser also accepts.
//   - string, bool, and nil.

// maxJSONDepth stops runaway nesting. Python's parser hits its recursion
// limit near 1000 levels; real auction records are a few levels deep.
const maxJSONDepth int = 1000

// errJSON is the base of every JSON syntax error.
var errJSON = errors.New("invalid JSON")

// syntaxError reports malformed JSON at a byte offset.
func syntaxError(pos int, what string) error {
	return fmt.Errorf("%w: %s at offset %d", errJSON, what, pos)
}

// jsonParser reads one JSON text. It validates everything it reads, including
// the values it skips.
type jsonParser struct {
	data  []byte
	pos   int
	depth int
	// scratch holds the decoded bytes of a string with escapes.
	scratch []byte
	// fields holds the fields of the objects being read, innermost last,
	// so each object is allocated once at its final size.
	fields bson.D
}

// parseJSON decodes a whole JSON text into the value model above.
func parseJSON(data []byte) (any, error) {
	p := jsonParser{data: data}
	value, err := p.value()
	if err != nil {
		return nil, err
	}
	if err := p.end(); err != nil {
		return nil, err
	}
	return value, nil
}

// end checks that only whitespace follows the value.
func (p *jsonParser) end() error {
	p.space()
	if p.pos != len(p.data) {
		return syntaxError(p.pos, "extra data after the value")
	}
	return nil
}

func (p *jsonParser) space() {
	for p.pos < len(p.data) {
		switch p.data[p.pos] {
		case ' ', '\t', '\n', '\r':
			p.pos++
		default:
			return
		}
	}
}

// peek returns the next non-space byte, or 0 at the end of the input.
func (p *jsonParser) peek() byte {
	p.space()
	if p.pos >= len(p.data) {
		return 0
	}
	return p.data[p.pos]
}

func (p *jsonParser) expect(c byte) error {
	if p.peek() != c {
		return syntaxError(p.pos, fmt.Sprintf("expected %q", c))
	}
	p.pos++
	return nil
}

func (p *jsonParser) enter() error {
	p.depth++
	if p.depth > maxJSONDepth {
		return syntaxError(p.pos, "nesting is too deep")
	}
	return nil
}

// value decodes the next value.
func (p *jsonParser) value() (any, error) {
	switch c := p.peek(); {
	case c == '{':
		return p.object()
	case c == '[':
		return p.array()
	case c == '"':
		return p.string()
	case c == '-' || (c >= '0' && c <= '9') || c == 'N' || c == 'I':
		return p.number()
	case c == 't':
		return true, p.literal("true")
	case c == 'f':
		return false, p.literal("false")
	case c == 'n':
		return nil, p.literal("null")
	default:
		return nil, syntaxError(p.pos, "expected a value")
	}
}

// skip validates and passes over the next value without building it.
func (p *jsonParser) skip() error {
	switch c := p.peek(); {
	case c == '{':
		return p.each(func([]byte) error { return p.skip() })
	case c == '[':
		return p.eachElement(func(int) error { return p.skip() })
	case c == '"':
		return p.skipString()
	case c == '-' || (c >= '0' && c <= '9') || c == 'N' || c == 'I':
		_, _, err := p.numberText()
		return err
	case c == 't':
		return p.literal("true")
	case c == 'f':
		return p.literal("false")
	case c == 'n':
		return p.literal("null")
	default:
		return syntaxError(p.pos, "expected a value")
	}
}

func (p *jsonParser) literal(word string) error {
	if len(p.data)-p.pos < len(word) || string(p.data[p.pos:p.pos+len(word)]) != word {
		return syntaxError(p.pos, "invalid literal")
	}
	p.pos += len(word)
	return nil
}

func (p *jsonParser) object() (bson.D, error) {
	start := len(p.fields)
	defer func() { p.fields = p.fields[:start] }()
	err := p.each(func(rawKey []byte) error {
		// The key may sit in the scratch buffer, which the value overwrites.
		key := string(rawKey)
		value, err := p.value()
		if err != nil {
			return err
		}
		// A nested object leaves p.fields as it found it, so this
		// object's fields are still the tail. A repeated key keeps its
		// first position and takes the new value, as in setField.
		for i := start; i < len(p.fields); i++ {
			if p.fields[i].Key == key {
				p.fields[i].Value = value
				return nil
			}
		}
		p.fields = append(p.fields, bson.E{Key: key, Value: value})
		return nil
	})
	if err != nil {
		return nil, err
	}
	doc := make(bson.D, len(p.fields)-start)
	copy(doc, p.fields[start:])
	return doc, nil
}

// each walks an object and calls field with each key. field must read the
// key's value. The key bytes are valid only until the next string is read.
func (p *jsonParser) each(field func(key []byte) error) error {
	if err := p.expect('{'); err != nil {
		return err
	}
	if err := p.enter(); err != nil {
		return err
	}
	if p.peek() == '}' {
		p.pos++
		p.depth--
		return nil
	}
	for {
		if p.peek() != '"' {
			return syntaxError(p.pos, "expected an object key")
		}
		key, err := p.stringBytes()
		if err != nil {
			return err
		}
		if err := p.expect(':'); err != nil {
			return err
		}
		if err := field(key); err != nil {
			return err
		}
		switch p.peek() {
		case ',':
			p.pos++
		case '}':
			p.pos++
			p.depth--
			return nil
		default:
			return syntaxError(p.pos, "expected ',' or '}'")
		}
	}
}

func (p *jsonParser) array() (bson.A, error) {
	list := bson.A{}
	err := p.eachElement(func(int) error {
		value, err := p.value()
		if err != nil {
			return err
		}
		list = append(list, value)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return list, nil
}

// eachElement walks an array and calls element with each index. element
// must read the value.
func (p *jsonParser) eachElement(element func(index int) error) error {
	if err := p.expect('['); err != nil {
		return err
	}
	if err := p.enter(); err != nil {
		return err
	}
	if p.peek() == ']' {
		p.pos++
		p.depth--
		return nil
	}
	for index := 0; ; index++ {
		if err := element(index); err != nil {
			return err
		}
		switch p.peek() {
		case ',':
			p.pos++
		case ']':
			p.pos++
			p.depth--
			return nil
		default:
			return syntaxError(p.pos, "expected ',' or ']'")
		}
	}
}

// stringEnd returns the offset of the closing quote of the string that
// starts at p.pos, and whether the string has escapes. It checks for raw
// control characters, which Python's strict parser rejects.
func (p *jsonParser) stringEnd() (int, bool, error) {
	// Jump between quotes and backslashes, and check the text between them
	// eight bytes at a time. On any error, stringEndSlow finds and reports
	// it byte by byte.
	escaped := false
	quote := -1
	for i := p.pos + 1; ; {
		if quote < i {
			next := bytes.IndexByte(p.data[i:], '"')
			if next < 0 {
				return p.stringEndSlow(p.pos + 1)
			}
			quote = i + next
		}
		text := p.data[i:quote]
		backslash := bytes.IndexByte(text, '\\')
		if backslash < 0 {
			if hasControl(text) {
				return p.stringEndSlow(p.pos + 1)
			}
			return quote, escaped, nil
		}
		if hasControl(text[:backslash]) {
			return p.stringEndSlow(p.pos + 1)
		}
		// Skip the backslash and the character it escapes. unescape
		// checks that the escape is valid.
		escaped = true
		i += backslash + 2
		if i >= len(p.data) {
			return p.stringEndSlow(p.pos + 1)
		}
	}
}

// hasControl reports whether text has a byte below 0x20. It tests eight
// bytes at a time with the "has a byte less than n" bit trick.
func hasControl(text []byte) bool {
	const ones, highs, limit = 0x0101010101010101, 0x8080808080808080, 0x20
	i := 0
	for ; i+8 <= len(text); i += 8 {
		x := binary.LittleEndian.Uint64(text[i:])
		if (x-ones*limit)&^x&highs != 0 {
			return true
		}
	}
	for ; i < len(text); i++ {
		if text[i] < limit {
			return true
		}
	}
	return false
}

// stringEndSlow is stringEnd from offset from, which is inside the string
// and not inside an escape.
func (p *jsonParser) stringEndSlow(from int) (int, bool, error) {
	escaped := false
	for i := from; i < len(p.data); i++ {
		switch c := p.data[i]; {
		case c == '"':
			return i, escaped, nil
		case c == '\\':
			escaped = true
			i++
		case c < 0x20:
			return 0, false, syntaxError(i, "control character in a string")
		}
	}
	return 0, false, syntaxError(p.pos, "unterminated string")
}

func (p *jsonParser) skipString() error {
	end, escaped, err := p.stringEnd()
	if err != nil {
		return err
	}
	if escaped {
		if _, err := p.unescape(p.pos+1, end); err != nil {
			return err
		}
	}
	p.pos = end + 1
	return nil
}

func (p *jsonParser) string() (string, error) {
	text, err := p.stringBytes()
	if err != nil {
		return "", err
	}
	return string(text), nil
}

// stringBytes reads a string without copying it. The bytes are a view of the
// input, or of the scratch buffer when the string has escapes.
func (p *jsonParser) stringBytes() ([]byte, error) {
	end, escaped, err := p.stringEnd()
	if err != nil {
		return nil, err
	}
	start := p.pos + 1
	p.pos = end + 1
	if !escaped {
		return p.data[start:end], nil
	}
	return p.unescape(start, end)
}

// unescape decodes the string body data[start:end] into p.scratch.
func (p *jsonParser) unescape(start, end int) ([]byte, error) {
	out := p.scratch[:0]
	for i := start; i < end; i++ {
		// Copy the run up to the next escape in one step.
		run := bytes.IndexByte(p.data[i:end], '\\')
		if run < 0 {
			out = append(out, p.data[i:end]...)
			break
		}
		out = append(out, p.data[i:i+run]...)
		i += run + 1
		switch p.data[i] {
		case '"', '\\', '/':
			out = append(out, p.data[i])
		case 'b':
			out = append(out, '\b')
		case 'f':
			out = append(out, '\f')
		case 'n':
			out = append(out, '\n')
		case 'r':
			out = append(out, '\r')
		case 't':
			out = append(out, '\t')
		case 'u':
			r, ok := hex4(p.data, i+1, end)
			if !ok {
				return nil, syntaxError(i, "invalid \\u escape")
			}
			i += 4
			if utf16.IsSurrogate(r) {
				// A pair joins into one character. A lone surrogate cannot
				// be held in valid UTF-8 and becomes U+FFFD.
				if i+6 < end && p.data[i+1] == '\\' && p.data[i+2] == 'u' {
					if low, ok := hex4(p.data, i+3, end); ok {
						if joined := utf16.DecodeRune(r, low); joined != utf8.RuneError {
							r = joined
							i += 6
						}
					}
				}
				if utf16.IsSurrogate(r) {
					r = utf8.RuneError
				}
			}
			out = utf8.AppendRune(out, r)
		default:
			return nil, syntaxError(i, "invalid escape")
		}
	}
	p.scratch = out
	return out, nil
}

func hex4(data []byte, start, end int) (rune, bool) {
	if start+4 > end {
		return 0, false
	}
	var r rune
	for _, c := range data[start : start+4] {
		r <<= 4
		switch {
		case c >= '0' && c <= '9':
			r |= rune(c - '0')
		case c >= 'a' && c <= 'f':
			r |= rune(c - 'a' + 10)
		case c >= 'A' && c <= 'F':
			r |= rune(c - 'A' + 10)
		default:
			return 0, false
		}
	}
	return r, true
}

// numberText reads a number token and reports whether Python would make it
// a float. NaN, Infinity, and -Infinity are accepted as Python accepts them.
func (p *jsonParser) numberText() (text []byte, isFloat bool, err error) {
	start := p.pos
	data := p.data
	i := p.pos
	if i < len(data) && data[i] == '-' {
		i++
	}
	for _, word := range [...]string{"NaN", "Infinity"} {
		if len(data)-i >= len(word) && string(data[i:i+len(word)]) == word {
			if word == "NaN" && i != start {
				return nil, false, syntaxError(start, "invalid number")
			}
			p.pos = i + len(word)
			return data[start:p.pos], true, nil
		}
	}
	digits := func() int {
		n := 0
		for i < len(data) && data[i] >= '0' && data[i] <= '9' {
			i++
			n++
		}
		return n
	}
	if i < len(data) && data[i] == '0' {
		i++
	} else if digits() == 0 {
		return nil, false, syntaxError(start, "invalid number")
	}
	if i < len(data) && data[i] == '.' {
		i++
		isFloat = true
		if digits() == 0 {
			return nil, false, syntaxError(start, "invalid number")
		}
	}
	if i < len(data) && (data[i] == 'e' || data[i] == 'E') {
		i++
		isFloat = true
		if i < len(data) && (data[i] == '+' || data[i] == '-') {
			i++
		}
		if digits() == 0 {
			return nil, false, syntaxError(start, "invalid number")
		}
	}
	p.pos = i
	return data[start:i], isFloat, nil
}

func (p *jsonParser) number() (any, error) {
	text, isFloat, err := p.numberText()
	if err != nil {
		return nil, err
	}
	return numberValue(text, isFloat), nil
}

// numberValue converts a valid number token.
func numberValue(text []byte, isFloat bool) any {
	if !isFloat {
		if n, err := strconv.ParseInt(string(text), 10, 64); err == nil {
			return int(n)
		}
		if n, err := strconv.ParseUint(string(text), 10, 64); err == nil {
			return n
		}
	}
	switch string(text) {
	case "NaN":
		return math.NaN()
	case "Infinity":
		return math.Inf(1)
	case "-Infinity":
		return math.Inf(-1)
	}
	// An out-of-range float becomes ±Inf, as Python's float() makes it. An
	// integer past uint64 also lands here and keeps only float precision.
	f, _ := strconv.ParseFloat(string(text), 64)
	return f
}

// setField sets key in doc with Python dict semantics: an existing key keeps
// its position and takes the new value.
func setField(doc bson.D, key string, value any) bson.D {
	for i := range doc {
		if doc[i].Key == key {
			doc[i].Value = value
			return doc
		}
	}
	return append(doc, bson.E{Key: key, Value: value})
}

// lookup returns the value of key in doc.
func lookup(doc bson.D, key string) (any, bool) {
	for i := range doc {
		if doc[i].Key == key {
			return doc[i].Value, true
		}
	}
	return nil, false
}
