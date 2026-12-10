package format

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The helpers in this file print and parse numbers the way Python does. The
// bot's messages hold numbers that Python formatted with str(), round(), and
// int(), so the Go bot needs the same text.

// PyFloat returns str(value) for a Python float: the shortest digits that
// read back as the same number, in fixed notation for exponents from -4 to
// 15 and in scientific notation outside that range.
func PyFloat(value float64) string {
	switch {
	case math.IsNaN(value):
		return "nan"
	case math.IsInf(value, 1):
		return "inf"
	case math.IsInf(value, -1):
		return "-inf"
	}
	var scratch [32]byte
	// The 'e' form is d.ddde±xx with the shortest digits.
	text := strconv.AppendFloat(scratch[:0], value, 'e', -1, 64)
	negative := text[0] == '-'
	if negative {
		text = text[1:]
	}
	mark := strings.IndexByte(string(text), 'e')
	exponent, _ := strconv.Atoi(string(text[mark+1:]))
	digits := make([]byte, 0, 20)
	digits = append(digits, text[0])
	if mark > 2 {
		digits = append(digits, text[2:mark]...)
	}
	// point is where the decimal point sits relative to the digits.
	point := exponent + 1

	var out strings.Builder
	out.Grow(len(digits) + 8)
	if negative {
		out.WriteByte('-')
	}
	if point <= -4 || point > 16 {
		out.WriteByte(digits[0])
		if len(digits) > 1 {
			out.WriteByte('.')
			out.Write(digits[1:])
		}
		out.WriteByte('e')
		if exponent < 0 {
			out.WriteByte('-')
			exponent = -exponent
		} else {
			out.WriteByte('+')
		}
		if exponent < 10 {
			out.WriteByte('0')
		}
		out.WriteString(strconv.Itoa(exponent))
		return out.String()
	}
	switch {
	case point <= 0:
		out.WriteString("0.")
		for range -point {
			out.WriteByte('0')
		}
		out.Write(digits)
	case point >= len(digits):
		out.Write(digits)
		for range point - len(digits) {
			out.WriteByte('0')
		}
		out.WriteString(".0")
	default:
		out.Write(digits[:point])
		out.WriteByte('.')
		out.Write(digits[point:])
	}
	return out.String()
}

// PyRound returns round(value, digits) for a Python float. Python rounds the
// exact binary value to the nearest decimal, ties to even, which is what
// strconv does for the 'f' format.
func PyRound(value float64, digits int) float64 {
	if math.IsNaN(value) || math.IsInf(value, 0) || digits > 22 {
		return value
	}
	if digits < 0 {
		scale := math.Pow(10, float64(-digits))
		return math.RoundToEven(value/scale) * scale
	}
	rounded, err := strconv.ParseFloat(strconv.FormatFloat(value, 'f', digits, 64), 64)
	if err != nil {
		return value
	}
	return rounded
}

// IsPySpace reports whether Python's str.isspace is true for r. Python counts
// the four ASCII separators U+001C to U+001F as spaces. Go does not.
func IsPySpace(r rune) bool {
	return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f)
}

// ParsePyInt parses text the way Python's int(text) does for base 10: it
// allows spaces around the number, a sign, single underscores between digits,
// and decimal digits from any script. Python has no size limit. This returns
// an error for a number outside the int64 range.
func ParsePyInt(text string) (int64, error) {
	// int() does not treat the separators U+001C to U+001F as spaces, unlike
	// str.isspace, so this is Go's definition of a space.
	rest := strings.TrimFunc(text, unicode.IsSpace)
	negative := false
	if rest != "" && (rest[0] == '+' || rest[0] == '-') {
		negative = rest[0] == '-'
		rest = rest[1:]
	}
	if rest == "" {
		return 0, intError(text)
	}
	// The value is built as a negative number so the smallest int64 fits.
	var value int64
	lastWasDigit := false
	for len(rest) > 0 {
		r, size := utf8.DecodeRuneInString(rest)
		rest = rest[size:]
		if r == '_' {
			if !lastWasDigit || rest == "" {
				return 0, intError(text)
			}
			lastWasDigit = false
			continue
		}
		digit, ok := decimalDigit(r)
		if !ok {
			return 0, intError(text)
		}
		if value < (math.MinInt64+int64(digit))/10 {
			return 0, fmt.Errorf("integer %s does not fit in 64 bits", strings.TrimSpace(text))
		}
		value = value*10 - int64(digit)
		lastWasDigit = true
	}
	if !lastWasDigit {
		return 0, intError(text)
	}
	if negative {
		return value, nil
	}
	if value == math.MinInt64 {
		return 0, fmt.Errorf("integer %s does not fit in 64 bits", strings.TrimSpace(text))
	}
	return -value, nil
}

// PyIntError is the error for text that Python's int() rejects. Its message
// is the message of the Python ValueError.
type PyIntError struct{ Text string }

func (e *PyIntError) Error() string {
	return "invalid literal for int() with base 10: " + PyReprString(e.Text)
}

func intError(text string) error { return &PyIntError{Text: text} }

// DecimalDigit returns the value of a decimal digit from any script, as
// Python's int() reads it.
func DecimalDigit(r rune) (int, bool) { return decimalDigit(r) }

// decimalDigit returns the value of a decimal digit from any script. Unicode
// keeps the ten digits of a script together and in order, so the value is
// the offset inside the run of ten.
func decimalDigit(r rune) (int, bool) {
	if r >= '0' && r <= '9' {
		return int(r - '0'), true
	}
	if r < 0x80 {
		return 0, false
	}
	for _, block := range unicode.Nd.R16 {
		if r < rune(block.Lo) {
			return 0, false
		}
		if r <= rune(block.Hi) {
			return int(r-rune(block.Lo)) % 10, true
		}
	}
	for _, block := range unicode.Nd.R32 {
		if r < rune(block.Lo) {
			return 0, false
		}
		if r <= rune(block.Hi) {
			return int(r-rune(block.Lo)) % 10, true
		}
	}
	return 0, false
}

// PyReprString returns repr(text) for a Python str: the text in quotes with
// control and unprintable characters escaped.
func PyReprString(text string) string {
	quote := byte('\'')
	if strings.IndexByte(text, '\'') >= 0 && strings.IndexByte(text, '"') < 0 {
		quote = '"'
	}
	var out strings.Builder
	out.Grow(len(text) + 2)
	out.WriteByte(quote)
	for _, r := range text {
		switch {
		case r == rune(quote) || r == '\\':
			out.WriteByte('\\')
			out.WriteRune(r)
		case r == '\t':
			out.WriteString(`\t`)
		case r == '\n':
			out.WriteString(`\n`)
		case r == '\r':
			out.WriteString(`\r`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&out, `\x%02x`, r)
		case r < 0x7f:
			out.WriteRune(r)
		case unicode.IsPrint(r):
			out.WriteRune(r)
		case r <= 0xff:
			fmt.Fprintf(&out, `\x%02x`, r)
		case r <= 0xffff:
			fmt.Fprintf(&out, `\u%04x`, r)
		default:
			fmt.Fprintf(&out, `\U%08x`, r)
		}
	}
	out.WriteByte(quote)
	return out.String()
}
