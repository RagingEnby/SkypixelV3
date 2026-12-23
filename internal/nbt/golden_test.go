package nbt

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sort"
	"strconv"
	"testing"
)

// goldenCase is one payload from testdata/golden.json, written by
// testdata/gen_golden.py. Decode holds Python's result in a typed form:
// ["int", "5"], ["float", "0x1.8p+0"], ["str", "x"], ["bool", true],
// ["null"], ["dict", [[key, value], ...]], ["list", [...]], or
// ["error", message].
type goldenCase struct {
	B64    string `json:"b64"`
	Decode []any  `json:"decode"`
}

// knownDifferences are payloads where Go knowingly differs from Python, with
// the Go result to expect instead.
var knownDifferences = map[string]func(t *testing.T, items []Compound, err error){
	// Python parses an integer past int64 and PyMongo then fails to store it.
	// Go leaves that petInfo as text.
	"pet_big_int": func(t *testing.T, items []Compound, err error) {
		if err != nil {
			t.Fatal(err)
		}
		text, ok := items[0].String("petInfo")
		if !ok || text != `{"a": 123456789012345678901234567890}` {
			t.Fatalf("petInfo = %#v, want the original text", items[0])
		}
	},
}

func loadGolden(t testing.TB) map[string]goldenCase {
	t.Helper()
	data, err := os.ReadFile("testdata/golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases map[string]goldenCase
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	return cases
}

func TestGoldenDecode(t *testing.T) {
	cases := loadGolden(t)
	names := make([]string, 0, len(cases))
	for name := range cases {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		tc := cases[name]
		t.Run(name, func(t *testing.T) {
			items, err := Decode(tc.B64)
			if check, ok := knownDifferences[name]; ok {
				check(t, items, err)
				return
			}
			if tc.Decode[0] == "error" {
				if err == nil {
					t.Fatalf("decoded %d items, want error %q", len(items), tc.Decode[1])
				}
				if err.Error() != tc.Decode[1] {
					t.Fatalf("error %q, want %q", err, tc.Decode[1])
				}
				single, singleErr := DecodeSingle(tc.B64)
				if singleErr == nil || singleErr.Error() != err.Error() {
					t.Fatalf("DecodeSingle = %v, %v; want error %q", single, singleErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error %v (cause %v)", err, unwrapCause(err))
			}
			list := make(List, len(items))
			for i, item := range items {
				list[i] = item
			}
			if problem := compare(list, tc.Decode, "items"); problem != "" {
				t.Fatal(problem)
			}
			single, err := DecodeSingle(tc.B64)
			if len(items) == 0 {
				if err != ErrNoItems {
					t.Fatalf("DecodeSingle error = %v, want %v", err, ErrNoItems)
				}
				return
			}
			if err != nil {
				t.Fatalf("DecodeSingle error = %v", err)
			}
			want := tc.Decode[1].([]any)[0]
			if problem := compare(single, want.([]any), "single"); problem != "" {
				t.Fatal(problem)
			}
		})
	}
}

func unwrapCause(err error) error {
	if decodeErr, ok := err.(*ItemDecodeError); ok {
		return decodeErr.err
	}
	return nil
}

// compare checks a Go value against Python's typed form and describes the
// first difference.
func compare(got any, want []any, path string) string {
	kind, _ := want[0].(string)
	switch kind {
	case "int":
		number, ok := got.(int)
		if !ok {
			return fmt.Sprintf("%s: got %T %v, want int %v", path, got, got, want[1])
		}
		if strconv.Itoa(number) != want[1] {
			return fmt.Sprintf("%s: got %d, want %v", path, number, want[1])
		}
	case "float":
		number, ok := got.(float64)
		if !ok {
			return fmt.Sprintf("%s: got %T %v, want float %v", path, got, got, want[1])
		}
		text := want[1].(string)
		if text == "nan" {
			if !math.IsNaN(number) {
				return fmt.Sprintf("%s: got %v, want NaN", path, number)
			}
			return ""
		}
		expected, err := strconv.ParseFloat(text, 64)
		if err != nil {
			return fmt.Sprintf("%s: bad golden float %q: %v", path, text, err)
		}
		if math.Float64bits(expected) != math.Float64bits(number) {
			return fmt.Sprintf("%s: got %v, want %v (%s)", path, number, expected, text)
		}
	case "str":
		text, ok := got.(string)
		if !ok || text != want[1] {
			return fmt.Sprintf("%s: got %T %q, want str %q", path, got, got, want[1])
		}
	case "bool":
		value, ok := got.(bool)
		if !ok || value != want[1] {
			return fmt.Sprintf("%s: got %T %v, want bool %v", path, got, got, want[1])
		}
	case "null":
		if got != nil {
			return fmt.Sprintf("%s: got %T %v, want None", path, got, got)
		}
	case "dict":
		compound, ok := got.(Compound)
		if !ok || compound == nil {
			return fmt.Sprintf("%s: got %T, want dict", path, got)
		}
		fields := want[1].([]any)
		if len(compound) != len(fields) {
			keys := make([]string, len(compound))
			for i, field := range compound {
				keys[i] = field.Key
			}
			return fmt.Sprintf("%s: got %d keys %q, want %d", path, len(compound), keys, len(fields))
		}
		for i, raw := range fields {
			pair := raw.([]any)
			if compound[i].Key != pair[0] {
				return fmt.Sprintf("%s: key %d is %q, want %q", path, i, compound[i].Key, pair[0])
			}
			if problem := compare(compound[i].Value, pair[1].([]any), path+"."+compound[i].Key); problem != "" {
				return problem
			}
		}
	case "list":
		entries := want[1].([]any)
		var values []any
		switch list := got.(type) {
		case List:
			if list == nil {
				return fmt.Sprintf("%s: got a nil List, want an empty one", path)
			}
			values = list
		case []int:
			if list == nil {
				return fmt.Sprintf("%s: got a nil []int, want an empty one", path)
			}
			for _, number := range list {
				values = append(values, number)
			}
		default:
			return fmt.Sprintf("%s: got %T, want list", path, got)
		}
		if len(values) != len(entries) {
			return fmt.Sprintf("%s: got %d entries, want %d", path, len(values), len(entries))
		}
		for i, entry := range entries {
			if problem := compare(values[i], entry.([]any), fmt.Sprintf("%s[%d]", path, i)); problem != "" {
				return problem
			}
		}
	default:
		return fmt.Sprintf("%s: unknown golden kind %q", path, kind)
	}
	return ""
}
