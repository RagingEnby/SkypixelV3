package itemdb

import (
	"fmt"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/RagingEnby/SkypixelV3/internal/format"
)

// The Python code shows MongoDB values with str() and f-strings, and logs
// queries with json.dumps. The helpers below reproduce that text for the
// values that the Go driver decodes, so the embeds and logs read the same.

// pyStr returns str(value) for a decoded BSON value, as an f-string shows it.
func pyStr(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case bson.ObjectID:
		return v.Hex()
	case bson.DateTime:
		return pyDatetimeStr(v)
	case bson.Binary:
		// Binary is a bytes subclass, so str shows the bytes.
		return pyBytesRepr(v.Data)
	case bson.Decimal128:
		return v.String()
	case bson.JavaScript:
		return string(v)
	case bson.Symbol:
		return string(v)
	}
	return pyRepr(value)
}

// pyRepr returns repr(value) for a decoded BSON value. Documents and lists
// show their contents with repr, as Python's dict and list do.
func pyRepr(value any) string {
	var b strings.Builder
	writeRepr(&b, value)
	return b.String()
}

func writeRepr(b *strings.Builder, value any) {
	switch v := value.(type) {
	case nil, bson.Null, bson.Undefined:
		// PyMongo decodes null and undefined as None.
		b.WriteString("None")
	case string:
		b.WriteString(format.PyReprString(v))
	case bool:
		if v {
			b.WriteString("True")
		} else {
			b.WriteString("False")
		}
	case int:
		b.WriteString(strconv.Itoa(v))
	case int32:
		b.WriteString(strconv.FormatInt(int64(v), 10))
	case int64:
		b.WriteString(strconv.FormatInt(v, 10))
	case float64:
		b.WriteString(pyFloatRepr(v))
	case bson.D:
		b.WriteByte('{')
		for i, field := range v {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(format.PyReprString(field.Key))
			b.WriteString(": ")
			writeRepr(b, field.Value)
		}
		b.WriteByte('}')
	case bson.M:
		writeMapRepr(b, v)
	case map[string]any:
		writeMapRepr(b, v)
	case bson.A:
		writeListRepr(b, v)
	case []any:
		writeListRepr(b, v)
	case bson.ObjectID:
		b.WriteString("ObjectId('" + v.Hex() + "')")
	case bson.DateTime:
		b.WriteString(pyDatetimeRepr(v))
	case bson.Binary:
		// PyMongo decodes subtype 0 as bytes and keeps other subtypes as
		// Binary, whose str and repr are the same.
		if v.Subtype == 0 {
			b.WriteString(pyBytesRepr(v.Data))
		} else {
			fmt.Fprintf(b, "Binary(%s, %d)", pyBytesRepr(v.Data), v.Subtype)
		}
	case []byte:
		b.WriteString(pyBytesRepr(v))
	case bson.Decimal128:
		b.WriteString("Decimal128('" + v.String() + "')")
	case bson.Timestamp:
		fmt.Fprintf(b, "Timestamp(%d, %d)", v.T, v.I)
	case bson.MinKey:
		b.WriteString("MinKey()")
	case bson.MaxKey:
		b.WriteString("MaxKey()")
	case bson.Regex:
		fmt.Fprintf(b, "Regex(%s, %d)", format.PyReprString(v.Pattern), regexFlags(v.Options))
	case bson.JavaScript:
		b.WriteString("Code(" + format.PyReprString(string(v)) + ", None)")
	case bson.Symbol:
		b.WriteString(format.PyReprString(string(v)))
	default:
		fmt.Fprint(b, value)
	}
}

// writeMapRepr writes an unordered document with its keys sorted, so the
// text is stable. The driver decodes nested documents as bson.D, so this
// only runs for documents built in Go.
func writeMapRepr[M ~map[string]any](b *strings.Builder, m M) {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	b.WriteByte('{')
	for i, key := range keys {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(format.PyReprString(key))
		b.WriteString(": ")
		writeRepr(b, m[key])
	}
	b.WriteByte('}')
}

func writeListRepr[L ~[]any](b *strings.Builder, list L) {
	b.WriteByte('[')
	for i, item := range list {
		if i > 0 {
			b.WriteString(", ")
		}
		writeRepr(b, item)
	}
	b.WriteByte(']')
}

// pyFloatRepr returns repr(value) for a Python float.
func pyFloatRepr(value float64) string {
	switch {
	case math.IsNaN(value):
		return "nan"
	case math.IsInf(value, 1):
		return "inf"
	case math.IsInf(value, -1):
		return "-inf"
	}
	return format.PyFloat(value)
}

// pyBytesRepr returns repr(data) for Python bytes.
func pyBytesRepr(data []byte) string {
	quote := byte('\'')
	if slices.Contains(data, '\'') && !slices.Contains(data, '"') {
		quote = '"'
	}
	var b strings.Builder
	b.WriteString("b")
	b.WriteByte(quote)
	for _, c := range data {
		switch {
		case c == quote || c == '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		case c == '\t':
			b.WriteString(`\t`)
		case c == '\n':
			b.WriteString(`\n`)
		case c == '\r':
			b.WriteString(`\r`)
		case c < 0x20 || c >= 0x7f:
			fmt.Fprintf(&b, `\x%02x`, c)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte(quote)
	return b.String()
}

// regexFlags turns MongoDB regex options into the flag value of PyMongo's
// Regex repr.
func regexFlags(options string) int {
	flags := 0
	for _, option := range options {
		switch option {
		case 'i':
			flags |= 2
		case 'l':
			flags |= 4
		case 'm':
			flags |= 8
		case 's':
			flags |= 16
		case 'u':
			flags |= 32
		case 'x':
			flags |= 64
		}
	}
	return flags
}

// PyMongo decodes BSON dates as naive UTC datetimes with millisecond
// precision.
func pyDatetime(value bson.DateTime) time.Time {
	return time.UnixMilli(int64(value)).UTC()
}

func pyDatetimeStr(value bson.DateTime) string {
	t := pyDatetime(value)
	text := fmt.Sprintf("%04d-%02d-%02d %02d:%02d:%02d", t.Year(), int(t.Month()), t.Day(), t.Hour(), t.Minute(), t.Second())
	if micro := t.Nanosecond() / 1000; micro != 0 {
		text += fmt.Sprintf(".%06d", micro)
	}
	return text
}

func pyDatetimeRepr(value bson.DateTime) string {
	t := pyDatetime(value)
	text := fmt.Sprintf("datetime.datetime(%d, %d, %d, %d, %d", t.Year(), int(t.Month()), t.Day(), t.Hour(), t.Minute())
	micro := t.Nanosecond() / 1000
	if t.Second() != 0 || micro != 0 {
		text += fmt.Sprintf(", %d", t.Second())
	}
	if micro != 0 {
		text += fmt.Sprintf(", %d", micro)
	}
	return text + ")"
}

// pyTruthy reports whether Python treats a decoded BSON value as true: None,
// False, zero numbers, and empty text, lists, and documents are false.
// Dates, ids, and other objects are true.
func pyTruthy(value any) bool {
	switch v := value.(type) {
	case nil, bson.Null, bson.Undefined:
		return false
	case bool:
		return v
	case int:
		return v != 0
	case int32:
		return v != 0
	case int64:
		return v != 0
	case float64:
		return v != 0
	case string:
		return v != ""
	case bson.D:
		return len(v) > 0
	case bson.M:
		return len(v) > 0
	case map[string]any:
		return len(v) > 0
	case bson.A:
		return len(v) > 0
	case []any:
		return len(v) > 0
	case []byte:
		return len(v) > 0
	case bson.Binary:
		return len(v.Data) > 0
	case bson.Decimal128:
		return !v.IsZero()
	case bigInt:
		return true
	}
	return true
}

// isDocument reports whether value is an embedded document, as Python's
// isinstance(value, dict) does for decoded BSON.
func isDocument(value any) bool {
	switch value.(type) {
	case bson.D, bson.M, map[string]any:
		return true
	}
	return false
}

// docGet returns a field of a document and whether it is there, like
// Python's dict.get. value must be a document.
func docGet(doc any, key string) (any, bool) {
	switch d := doc.(type) {
	case bson.D:
		for _, field := range d {
			if field.Key == key {
				return field.Value, true
			}
		}
	case bson.M:
		value, ok := d[key]
		return value, ok
	case map[string]any:
		value, ok := d[key]
		return value, ok
	}
	return nil, false
}

// docItems returns the fields of a document in order, like dict.items().
// An unordered map gives its keys sorted.
func docItems(doc any) bson.D {
	switch d := doc.(type) {
	case bson.D:
		return d
	case bson.M:
		return sortedFields(d)
	case map[string]any:
		return sortedFields(d)
	}
	return nil
}

func sortedFields[M ~map[string]any](m M) bson.D {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	fields := make(bson.D, 0, len(keys))
	for _, key := range keys {
		fields = append(fields, bson.E{Key: key, Value: m[key]})
	}
	return fields
}

// listItems returns the elements of a decoded list, and false when value is
// not a list.
func listItems(value any) ([]any, bool) {
	switch v := value.(type) {
	case bson.A:
		return v, true
	case []any:
		return v, true
	case nil, string, []byte:
		return nil, false
	}
	reflected := reflect.ValueOf(value)
	if reflected.Kind() != reflect.Slice {
		return nil, false
	}
	out := make([]any, reflected.Len())
	for i := range out {
		out[i] = reflected.Index(i).Interface()
	}
	return out, true
}

// pyJSONDumps returns json.dumps(value, indent=2) for a query or a result:
// ASCII only, ", " never used between items, ": " between keys and values.
func pyJSONDumps(value any) (string, error) {
	var b strings.Builder
	if err := writeJSON(&b, value, 0); err != nil {
		return "", err
	}
	return b.String(), nil
}

func writeJSON(b *strings.Builder, value any, depth int) error {
	switch v := value.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		if v {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case string:
		writeJSONString(b, v)
	case int:
		b.WriteString(strconv.Itoa(v))
	case int32:
		b.WriteString(strconv.FormatInt(int64(v), 10))
	case int64:
		b.WriteString(strconv.FormatInt(v, 10))
	case bigInt:
		b.WriteString(string(v))
	case float64:
		switch {
		case math.IsNaN(v):
			b.WriteString("NaN")
		case math.IsInf(v, 1):
			b.WriteString("Infinity")
		case math.IsInf(v, -1):
			b.WriteString("-Infinity")
		default:
			b.WriteString(format.PyFloat(v))
		}
	case bson.D:
		return writeJSONObject(b, v, depth)
	case bson.M:
		return writeJSONObject(b, sortedFields(v), depth)
	case map[string]any:
		return writeJSONObject(b, sortedFields(v), depth)
	case bson.A:
		return writeJSONArray(b, v, depth)
	case []any:
		return writeJSONArray(b, v, depth)
	case []string:
		list := make([]any, len(v))
		for i, item := range v {
			list[i] = item
		}
		return writeJSONArray(b, list, depth)
	default:
		return fmt.Errorf("a value of type %T cannot be written as JSON", value)
	}
	return nil
}

func writeIndent(b *strings.Builder, depth int) {
	b.WriteByte('\n')
	for range depth {
		b.WriteString("  ")
	}
}

func writeJSONObject(b *strings.Builder, fields bson.D, depth int) error {
	if len(fields) == 0 {
		b.WriteString("{}")
		return nil
	}
	b.WriteByte('{')
	for i, field := range fields {
		if i > 0 {
			b.WriteByte(',')
		}
		writeIndent(b, depth+1)
		writeJSONString(b, field.Key)
		b.WriteString(": ")
		if err := writeJSON(b, field.Value, depth+1); err != nil {
			return err
		}
	}
	writeIndent(b, depth)
	b.WriteByte('}')
	return nil
}

func writeJSONArray(b *strings.Builder, list []any, depth int) error {
	if len(list) == 0 {
		b.WriteString("[]")
		return nil
	}
	b.WriteByte('[')
	for i, item := range list {
		if i > 0 {
			b.WriteByte(',')
		}
		writeIndent(b, depth+1)
		if err := writeJSON(b, item, depth+1); err != nil {
			return err
		}
	}
	writeIndent(b, depth)
	b.WriteByte(']')
	return nil
}

// writeJSONString writes text as Python's json.dumps does with ensure_ascii.
func writeJSONString(b *strings.Builder, text string) {
	b.WriteByte('"')
	for _, r := range text {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		default:
			// Python escapes everything outside the printable ASCII range.
			switch {
			case r >= 0x10000:
				r -= 0x10000
				fmt.Fprintf(b, `\u%04x\u%04x`, 0xd800+(r>>10), 0xdc00+(r&0x3ff))
			case r < 0x20 || r > 0x7e:
				fmt.Fprintf(b, `\u%04x`, r)
			default:
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
}

// bigInt is a JSON integer outside int64. Python's json.loads reads it as an
// int, which PyMongo then refuses to encode.
type bigInt string

// errBigInt is PyMongo's OverflowError text for such an integer.
var errBigInt error = overflowError{}

type overflowError struct{}

func (overflowError) Error() string { return "MongoDB can only handle up to 8-byte ints" }

// hasBigInt reports whether a parsed query holds an integer that MongoDB
// cannot store.
func hasBigInt(value any) bool {
	switch v := value.(type) {
	case bigInt:
		return true
	case bson.D:
		for _, field := range v {
			if hasBigInt(field.Value) {
				return true
			}
		}
	case bson.A:
		return slices.ContainsFunc(v, hasBigInt)
	}
	return false
}

// pyJSONLoads parses text as Python's json.loads does: any JSON value at the
// top level, objects as ordered bson.D with a repeated key keeping its first
// position and last value, integers as int64 (bigInt when larger), other
// numbers as float64, and NaN, Infinity, and -Infinity accepted.
func pyJSONLoads(text string) (any, error) {
	p := jsonParser{text: text}
	p.skipSpace()
	value, err := p.value(0)
	if err != nil {
		return nil, err
	}
	p.skipSpace()
	if p.pos != len(p.text) {
		return nil, p.fail("Extra data")
	}
	return value, nil
}

// maxJSONDepth stops runaway nesting. Python's limit is its recursion limit,
// near 1000.
const maxJSONDepth = 990

type jsonParser struct {
	text string
	pos  int
}

type jsonError struct {
	Message string
	Pos     int
}

func (e *jsonError) Error() string { return fmt.Sprintf("%s: char %d", e.Message, e.Pos) }

func (p *jsonParser) fail(message string) error {
	return &jsonError{Message: message, Pos: p.pos}
}

func (p *jsonParser) skipSpace() {
	for p.pos < len(p.text) {
		switch p.text[p.pos] {
		case ' ', '\t', '\n', '\r':
			p.pos++
		default:
			return
		}
	}
}

func (p *jsonParser) literal(word string) bool {
	if strings.HasPrefix(p.text[p.pos:], word) {
		p.pos += len(word)
		return true
	}
	return false
}

func (p *jsonParser) value(depth int) (any, error) {
	if depth > maxJSONDepth {
		return nil, p.fail("Too deeply nested")
	}
	if p.pos >= len(p.text) {
		return nil, p.fail("Expecting value")
	}
	switch c := p.text[p.pos]; {
	case c == '{':
		return p.object(depth)
	case c == '[':
		return p.array(depth)
	case c == '"':
		return p.str()
	case p.literal("null"):
		return nil, nil
	case p.literal("true"):
		return true, nil
	case p.literal("false"):
		return false, nil
	case p.literal("NaN"):
		return math.NaN(), nil
	case p.literal("Infinity"):
		return math.Inf(1), nil
	case p.literal("-Infinity"):
		return math.Inf(-1), nil
	case c == '-' || (c >= '0' && c <= '9'):
		return p.number()
	}
	return nil, p.fail("Expecting value")
}

func (p *jsonParser) object(depth int) (any, error) {
	p.pos++ // {
	doc := bson.D{}
	p.skipSpace()
	if p.pos < len(p.text) && p.text[p.pos] == '}' {
		p.pos++
		return doc, nil
	}
	for {
		p.skipSpace()
		if p.pos >= len(p.text) || p.text[p.pos] != '"' {
			return nil, p.fail("Expecting property name enclosed in double quotes")
		}
		key, err := p.str()
		if err != nil {
			return nil, err
		}
		p.skipSpace()
		if p.pos >= len(p.text) || p.text[p.pos] != ':' {
			return nil, p.fail("Expecting ':' delimiter")
		}
		p.pos++
		p.skipSpace()
		value, err := p.value(depth + 1)
		if err != nil {
			return nil, err
		}
		if index := slices.IndexFunc(doc, func(field bson.E) bool { return field.Key == key }); index >= 0 {
			doc[index].Value = value
		} else {
			doc = append(doc, bson.E{Key: key, Value: value})
		}
		p.skipSpace()
		if p.pos >= len(p.text) {
			return nil, p.fail("Expecting ',' delimiter")
		}
		switch p.text[p.pos] {
		case ',':
			p.pos++
		case '}':
			p.pos++
			return doc, nil
		default:
			return nil, p.fail("Expecting ',' delimiter")
		}
	}
}

func (p *jsonParser) array(depth int) (any, error) {
	p.pos++ // [
	list := bson.A{}
	p.skipSpace()
	if p.pos < len(p.text) && p.text[p.pos] == ']' {
		p.pos++
		return list, nil
	}
	for {
		p.skipSpace()
		value, err := p.value(depth + 1)
		if err != nil {
			return nil, err
		}
		list = append(list, value)
		p.skipSpace()
		if p.pos >= len(p.text) {
			return nil, p.fail("Expecting ',' delimiter")
		}
		switch p.text[p.pos] {
		case ',':
			p.pos++
		case ']':
			p.pos++
			return list, nil
		default:
			return nil, p.fail("Expecting ',' delimiter")
		}
	}
}

func (p *jsonParser) number() (any, error) {
	start := p.pos
	if p.text[p.pos] == '-' {
		p.pos++
	}
	digits := func() int {
		begin := p.pos
		for p.pos < len(p.text) && p.text[p.pos] >= '0' && p.text[p.pos] <= '9' {
			p.pos++
		}
		return p.pos - begin
	}
	if p.pos < len(p.text) && p.text[p.pos] == '0' {
		p.pos++
	} else if digits() == 0 {
		p.pos = start
		return nil, p.fail("Expecting value")
	}
	isFloat := false
	if p.pos+1 < len(p.text) && p.text[p.pos] == '.' && isDigit(p.text[p.pos+1]) {
		p.pos++
		digits()
		isFloat = true
	}
	if p.pos < len(p.text) && (p.text[p.pos] == 'e' || p.text[p.pos] == 'E') {
		mark := p.pos
		p.pos++
		if p.pos < len(p.text) && (p.text[p.pos] == '+' || p.text[p.pos] == '-') {
			p.pos++
		}
		if digits() == 0 {
			// Python's pattern leaves an incomplete exponent out of the
			// number, and the parse then fails on the extra text.
			p.pos = mark
		} else {
			isFloat = true
		}
	}
	text := p.text[start:p.pos]
	if isFloat {
		value, err := strconv.ParseFloat(text, 64)
		if err != nil && !isRangeError(err) {
			return nil, err
		}
		return value, nil
	}
	value, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		if isRangeError(err) {
			return bigInt(text), nil
		}
		return nil, err
	}
	return value, nil
}

func isRangeError(err error) bool {
	numErr, ok := err.(*strconv.NumError)
	return ok && numErr.Err == strconv.ErrRange
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func (p *jsonParser) str() (string, error) {
	p.pos++ // opening quote
	var b strings.Builder
	for {
		if p.pos >= len(p.text) {
			return "", p.fail("Unterminated string starting at")
		}
		c := p.text[p.pos]
		switch {
		case c == '"':
			p.pos++
			return b.String(), nil
		case c == '\\':
			p.pos++
			if p.pos >= len(p.text) {
				return "", p.fail("Unterminated string starting at")
			}
			escape := p.text[p.pos]
			p.pos++
			switch escape {
			case '"':
				b.WriteByte('"')
			case '\\':
				b.WriteByte('\\')
			case '/':
				b.WriteByte('/')
			case 'b':
				b.WriteByte('\b')
			case 'f':
				b.WriteByte('\f')
			case 'n':
				b.WriteByte('\n')
			case 'r':
				b.WriteByte('\r')
			case 't':
				b.WriteByte('\t')
			case 'u':
				r, err := p.hex4()
				if err != nil {
					return "", err
				}
				if r >= 0xd800 && r <= 0xdbff && strings.HasPrefix(p.text[p.pos:], `\u`) {
					mark := p.pos
					p.pos += 2
					low, err := p.hex4()
					if err != nil {
						return "", err
					}
					if low >= 0xdc00 && low <= 0xdfff {
						r = 0x10000 + (r-0xd800)<<10 + (low - 0xdc00)
					} else {
						p.pos = mark
					}
				}
				// A lone surrogate cannot be held in a Go string and
				// becomes U+FFFD.
				b.WriteRune(r)
			default:
				return "", p.fail("Invalid \\escape")
			}
		case c < 0x20:
			return "", p.fail("Invalid control character at")
		default:
			r, size := utf8.DecodeRuneInString(p.text[p.pos:])
			b.WriteRune(r)
			p.pos += size
		}
	}
}

func (p *jsonParser) hex4() (rune, error) {
	if p.pos+4 > len(p.text) {
		return 0, p.fail("Invalid \\uXXXX escape")
	}
	value, err := strconv.ParseUint(p.text[p.pos:p.pos+4], 16, 32)
	if err != nil {
		return 0, p.fail("Invalid \\uXXXX escape")
	}
	p.pos += 4
	return rune(value), nil
}
