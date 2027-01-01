package auctionhouse

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/RagingEnby/SkypixelV3/internal/format"
	"github.com/RagingEnby/SkypixelV3/internal/nbt"
)

// DataError is an auction API answer or item the tracker cannot read. Its
// message is the text of the ValueError, KeyError, or TypeError that Python
// raised for the same data.
type DataError struct{ Message string }

func (e *DataError) Error() string { return e.Message }

func dataError(format string, args ...any) *DataError {
	return &DataError{Message: fmt.Sprintf(format, args...)}
}

// keyError is Python's KeyError for a missing auction field.
func keyError(key string) *DataError {
	return &DataError{Message: "KeyError: " + format.PyReprString(key)}
}

// truthy reports whether Python would treat a JSON or NBT value as true.
func truthy(value any) bool {
	switch v := value.(type) {
	case bson.D:
		return len(v) > 0
	case bson.A:
		return len(v) > 0
	case uint64:
		return v != 0
	}
	return nbt.Truthy(value)
}

// pyStr returns Python's str() of a JSON or NBT value.
func pyStr(value any) string {
	if text, ok := value.(string); ok {
		return text
	}
	return pyRepr(value)
}

// pyRepr returns Python's repr() of a JSON or NBT value.
func pyRepr(value any) string {
	var out strings.Builder
	writeRepr(&out, value)
	return out.String()
}

func writeRepr(out *strings.Builder, value any) {
	switch v := value.(type) {
	case nil:
		out.WriteString("None")
	case bool:
		if v {
			out.WriteString("True")
		} else {
			out.WriteString("False")
		}
	case int:
		out.WriteString(strconv.Itoa(v))
	case uint64:
		out.WriteString(strconv.FormatUint(v, 10))
	case float64:
		out.WriteString(format.PyFloat(v))
	case string:
		out.WriteString(format.PyReprString(v))
	case bson.D:
		writeDict(out, []bson.E(v))
	case nbt.Compound:
		writeDict(out, []bson.E(v))
	case bson.A:
		writeList(out, []any(v))
	case nbt.List:
		writeList(out, []any(v))
	case []int:
		out.WriteByte('[')
		for i, n := range v {
			if i > 0 {
				out.WriteString(", ")
			}
			out.WriteString(strconv.Itoa(n))
		}
		out.WriteByte(']')
	default:
		fmt.Fprint(out, v)
	}
}

func writeDict(out *strings.Builder, fields []bson.E) {
	out.WriteByte('{')
	for i, field := range fields {
		if i > 0 {
			out.WriteString(", ")
		}
		out.WriteString(format.PyReprString(field.Key))
		out.WriteString(": ")
		writeRepr(out, field.Value)
	}
	out.WriteByte('}')
}

func writeList(out *strings.Builder, values []any) {
	out.WriteByte('[')
	for i, value := range values {
		if i > 0 {
			out.WriteString(", ")
		}
		writeRepr(out, value)
	}
	out.WriteByte(']')
}

// unhashable reports whether Python would refuse value as a set member, and
// returns the TypeError it raises.
func unhashable(value any) error {
	switch value.(type) {
	case bson.D, nbt.Compound:
		return &DataError{Message: "TypeError: unhashable type: 'dict'"}
	case bson.A, nbt.List, []int:
		return &DataError{Message: "TypeError: unhashable type: 'list'"}
	}
	return nil
}

// inStringSet ports Python's `value in names` for a set of strings.
func inStringSet(value any, names map[string]bool) (bool, error) {
	if text, ok := value.(string); ok {
		return names[text], nil
	}
	return false, unhashable(value)
}

// number is a JSON number as Python holds it: an int or a float. A bool
// counts as an int, as it does in Python.
type number struct {
	i       int64
	f       float64
	isFloat bool
}

// toNumber returns value as a number when Python's isinstance(value, int |
// float) is true.
func toNumber(value any) (number, bool) {
	switch v := value.(type) {
	case int:
		return number{i: int64(v)}, true
	case bool:
		if v {
			return number{i: 1}, true
		}
		return number{}, true
	case float64:
		return number{f: v, isFloat: true}, true
	case uint64:
		// Only an integer above int64 is held as uint64. Comparing it as a
		// float is exact enough for timestamps and prices.
		return number{f: float64(v), isFloat: true}, true
	}
	return number{}, false
}

// asNumber ports Python's as_number: value must be a number.
func asNumber(value any, key string) (number, error) {
	n, ok := toNumber(value)
	if !ok {
		return number{}, dataError("The auction %s is not a number.", key)
	}
	return n, nil
}

func (n number) float() float64 {
	if n.isFloat {
		return n.f
	}
	return float64(n.i)
}

// less is Python's n < m. A NaN compares false either way.
func (n number) less(m number) bool {
	if !n.isFloat && !m.isFloat {
		return n.i < m.i
	}
	return n.float() < m.float()
}

func (n number) cmpInt(c int64) (less, equal, greater bool) {
	if !n.isFloat {
		return n.i < c, n.i == c, n.i > c
	}
	f := float64(c)
	return n.f < f, n.f == f, n.f > f
}

// atLeast is Python's n >= c.
func (n number) atLeast(c int64) bool {
	_, equal, greater := n.cmpInt(c)
	return equal || greater
}

// above is Python's n > c.
func (n number) above(c int64) bool {
	_, _, greater := n.cmpInt(c)
	return greater
}

// atMost is Python's n <= c.
func (n number) atMost(c int64) bool {
	less, equal, _ := n.cmpInt(c)
	return less || equal
}

// equals is Python's n == c.
func (n number) equals(c int64) bool {
	_, equal, _ := n.cmpInt(c)
	return equal
}

// String prints the number as Python's str() does.
func (n number) String() string {
	if n.isFloat {
		return format.PyFloat(n.f)
	}
	return strconv.FormatInt(n.i, 10)
}

// numerize ports formatting.numerize. Python raises for a NaN or infinite
// float when it rounds the value, so this returns an error there too.
func (n number) numerize() (string, error) {
	if !n.isFloat {
		return format.Numerize(n.i), nil
	}
	// abs(nan) < 1000 is false, so Python rounds NaN as well as infinity.
	if math.IsNaN(n.f) || math.IsInf(n.f, 0) {
		return "", &DataError{Message: "cannot convert float " + format.PyFloat(n.f) + " to integer"}
	}
	return format.NumerizeFloat(n.f), nil
}

// floorDiv1000 is Python's n // 1000.
func (n number) floorDiv1000() number {
	if !n.isFloat {
		quotient := n.i / 1000
		if n.i%1000 < 0 {
			quotient--
		}
		return number{i: quotient}
	}
	return number{f: pyFloorDiv(n.f, 1000), isFloat: true}
}

// pyFloorDiv ports CPython's float floor division (_float_div_mod), so the
// result matches Python's to the last bit.
func pyFloorDiv(vx, wx float64) float64 {
	mod := math.Mod(vx, wx)
	div := (vx - mod) / wx
	if mod != 0 {
		if (wx < 0) != (mod < 0) {
			div -= 1.0
		}
	}
	if div != 0 {
		floor := math.Floor(div)
		if div-floor > 0.5 {
			floor += 1.0
		}
		return floor
	}
	return math.Copysign(0, vx/wx)
}

// pyTitle ports Python's str.title: each run of cased letters starts with a
// capital and continues in lowercase.
func pyTitle(text string) string {
	var out strings.Builder
	out.Grow(len(text))
	previousCased := false
	for _, r := range text {
		cased := unicode.IsUpper(r) || unicode.IsLower(r) || unicode.IsTitle(r)
		switch {
		case !cased:
			out.WriteRune(r)
		case previousCased:
			out.WriteRune(unicode.ToLower(r))
		default:
			out.WriteRune(unicode.ToTitle(r))
		}
		previousCased = cased
	}
	return out.String()
}
