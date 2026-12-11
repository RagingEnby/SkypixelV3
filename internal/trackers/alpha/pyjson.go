package alpha

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"strconv"
	"strings"

	"github.com/RagingEnby/SkypixelV3/internal/format"
)

// The alpha state holds raw JSON values: a version name, a number, or the
// server's MOTD, which can be text or a chat component object. These helpers
// read them the way Python read the values json.loads returned.

// null is a missing value, as Python's dict.get returned None.
var null = json.RawMessage("null")

// equalJSON reports whether two JSON values decode to equal Python values.
// Numbers compare by value as Python compares them: ints exactly, so
// 9007199254740993 differs from 9007199254740992, 1 equals 1.0, and true
// equals 1. Objects compare without regard to key order.
func equalJSON(a, b json.RawMessage) bool {
	if len(a) == 0 {
		a = null
	}
	if len(b) == 0 {
		b = null
	}
	left, leftErr := decodeExact(a)
	right, rightErr := decodeExact(b)
	if leftErr != nil || rightErr != nil {
		return bytes.Equal(a, b)
	}
	return pyEqual(left, right)
}

// decodeExact decodes one JSON value with its numbers kept as text.
func decodeExact(raw json.RawMessage) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, errUnexpectedToken
	}
	return value, nil
}

// pyEqual compares two values from decodeExact as Python's == compares
// what json.loads returns.
func pyEqual(a, b any) bool {
	switch left := a.(type) {
	case nil:
		return b == nil
	case string:
		right, ok := b.(string)
		return ok && left == right
	case []any:
		right, ok := b.([]any)
		if !ok || len(left) != len(right) {
			return false
		}
		for i := range left {
			if !pyEqual(left[i], right[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		right, ok := b.(map[string]any)
		if !ok || len(left) != len(right) {
			return false
		}
		for key, value := range left {
			other, ok := right[key]
			if !ok || !pyEqual(value, other) {
				return false
			}
		}
		return true
	}
	left, ok := exactNumber(a)
	if !ok {
		return false
	}
	right, ok := exactNumber(b)
	return ok && left.Cmp(right) == 0
}

// exactNumber returns the exact value of a JSON number or bool, which Python
// compares as the int 1 or 0. A float that is out of range reads as
// infinity, as in Python.
func exactNumber(value any) (*big.Float, bool) {
	switch number := value.(type) {
	case bool:
		if number {
			return big.NewFloat(1), true
		}
		return big.NewFloat(0), true
	case json.Number:
		text := string(number)
		if !strings.ContainsAny(text, ".eE") {
			integer, ok := new(big.Int).SetString(text, 10)
			if !ok {
				return nil, false
			}
			return new(big.Float).SetInt(integer), true
		}
		parsed, err := strconv.ParseFloat(text, 64)
		if err != nil && !errors.Is(err, strconv.ErrRange) {
			return nil, false
		}
		return new(big.Float).SetFloat64(parsed), true
	}
	return nil, false
}

// jsonText returns the value as text when it is a JSON string.
func jsonText(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 || raw[0] != '"' {
		return "", false
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return "", false
	}
	return text, true
}

// pyStr returns str(value) for the Python value of raw: text as is, and
// anything else as its repr.
func pyStr(raw json.RawMessage) string {
	if text, ok := jsonText(raw); ok {
		return text
	}
	return pyRepr(raw)
}

// pyRepr returns repr(value) for the Python value of raw, with object keys
// in their JSON order. Unreadable JSON is returned as sent.
func pyRepr(raw json.RawMessage) string {
	if len(raw) == 0 {
		raw = null
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var out strings.Builder
	if err := writeRepr(&out, decoder); err != nil {
		return string(raw)
	}
	return out.String()
}

var errUnexpectedToken = errors.New("unexpected JSON token")

func writeRepr(out *strings.Builder, decoder *json.Decoder) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	switch value := token.(type) {
	case json.Delim:
		switch value {
		case '{':
			out.WriteByte('{')
			for first := true; decoder.More(); first = false {
				key, err := decoder.Token()
				if err != nil {
					return err
				}
				name, ok := key.(string)
				if !ok {
					return errUnexpectedToken
				}
				if !first {
					out.WriteString(", ")
				}
				out.WriteString(format.PyReprString(name))
				out.WriteString(": ")
				if err := writeRepr(out, decoder); err != nil {
					return err
				}
			}
			out.WriteByte('}')
		case '[':
			out.WriteByte('[')
			for first := true; decoder.More(); first = false {
				if !first {
					out.WriteString(", ")
				}
				if err := writeRepr(out, decoder); err != nil {
					return err
				}
			}
			out.WriteByte(']')
		default:
			return errUnexpectedToken
		}
		// Read the closing delimiter.
		if _, err := decoder.Token(); err != nil && !errors.Is(err, io.EOF) {
			return err
		}
	case string:
		out.WriteString(format.PyReprString(value))
	case json.Number:
		out.WriteString(pyNumber(string(value)))
	case bool:
		if value {
			out.WriteString("True")
		} else {
			out.WriteString("False")
		}
	case nil:
		out.WriteString("None")
	default:
		return errUnexpectedToken
	}
	return nil
}

// pyNumber prints a JSON number as Python prints the int or float that
// json.loads makes of it.
func pyNumber(text string) string {
	if !strings.ContainsAny(text, ".eE") {
		if number, ok := new(big.Int).SetString(text, 10); ok {
			return number.String()
		}
		return text
	}
	// Python reads an out-of-range float as inf, as ParseFloat does.
	value, err := strconv.ParseFloat(text, 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return text
	}
	return format.PyFloat(value)
}
