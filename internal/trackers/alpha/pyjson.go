package alpha

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"reflect"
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
// Numbers compare by value, so 1 equals 1.0 as in Python, and objects
// compare without regard to key order.
func equalJSON(a, b json.RawMessage) bool {
	if len(a) == 0 {
		a = null
	}
	if len(b) == 0 {
		b = null
	}
	var left, right any
	if json.Unmarshal(a, &left) != nil || json.Unmarshal(b, &right) != nil {
		return bytes.Equal(a, b)
	}
	return reflect.DeepEqual(left, right)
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
