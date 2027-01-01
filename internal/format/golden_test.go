package format

import (
	"encoding/hex"
	"encoding/json"
	"math"
	"os"
	"regexp"
	"slices"
	"strconv"
	"testing"
	"unicode"
)

// result is one recorded Python call: its value, or the message of the
// ValueError it raised.
type result struct {
	Value *json.Number `json:"value"`
	Error *string      `json:"error"`
}

type floatCase struct {
	Bits     string `json:"bits"`
	Str      string `json:"str"`
	Numerize string `json:"numerize"`
	Commaize string `json:"commaize"`
}

type roundCase struct {
	Bits   string `json:"bits"`
	Digits int    `json:"digits"`
	Result string `json:"result"`
	Str    string `json:"str"`
}

type blockCase struct {
	Lines []string
	Want  string
}

func (b *blockCase) UnmarshalJSON(data []byte) error {
	var pair [2]json.RawMessage
	if err := json.Unmarshal(data, &pair); err != nil {
		return err
	}
	if err := json.Unmarshal(pair[0], &b.Lines); err != nil {
		return err
	}
	return json.Unmarshal(pair[1], &b.Want)
}

type textResult struct {
	Text string
	Want result
}

func (r *textResult) UnmarshalJSON(data []byte) error {
	var pair [2]json.RawMessage
	if err := json.Unmarshal(data, &pair); err != nil {
		return err
	}
	if err := json.Unmarshal(pair[0], &r.Text); err != nil {
		return err
	}
	return json.Unmarshal(pair[1], &r.Want)
}

// golden is testdata/golden.json, which testdata/gen_golden.py writes from
// the Python functions.
type golden struct {
	PythonSpaces           []rune            `json:"python_spaces"`
	Digits                 [][2]int          `json:"digits"`
	RemoveColorCodes       [][2]string       `json:"remove_color_codes"`
	ToANSI                 [][2]string       `json:"to_ansi"`
	ANSIBlock              []blockCase       `json:"ansi_block"`
	EscapeMarkdown         [][2]string       `json:"escape_markdown"`
	NumerizeInt            [][2]string       `json:"numerize_int"`
	CommaizeInt            [][2]string       `json:"commaize_int"`
	Floats                 []floatCase       `json:"floats"`
	SpecialFloats          map[string]string `json:"special_floats"`
	Round                  []roundCase       `json:"round"`
	ParseInt               []textResult      `json:"parse_int"`
	TimestampToUnix        []textResult      `json:"timestamp_to_unix"`
	NormalizeTimestamp     [][2]json.Number  `json:"normalize_timestamp"`
	NormalizeTimestampText []textResult      `json:"normalize_timestamp_text"`
	Repr                   [][2]string       `json:"repr"`
}

func loadGolden(t *testing.T) golden {
	t.Helper()
	data, err := os.ReadFile("testdata/golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var value golden
	if err := json.Unmarshal(data, &value); err != nil {
		t.Fatal(err)
	}
	return value
}

func floatFromHex(t *testing.T, bits string) float64 {
	t.Helper()
	raw, err := hex.DecodeString(bits)
	if err != nil || len(raw) != 8 {
		t.Fatalf("bad float bits %q", bits)
	}
	var value uint64
	for _, b := range raw {
		value = value<<8 | uint64(b)
	}
	return math.Float64frombits(value)
}

// ampersandCode matches what the recorded Python functions read as a code and
// the bot no longer does, outside rank names. Python dropped it in 5ca6a11.
var ampersandCode = regexp.MustCompile(`&[0-9a-fA-Fklmnor]`)

func withoutAmpersandCodes(cases [][2]string) [][2]string {
	return slices.DeleteFunc(slices.Clone(cases), func(test [2]string) bool { return ampersandCode.MatchString(test[0]) })
}

func TestGoldenText(t *testing.T) {
	g := loadGolden(t)
	checks := []struct {
		name     string
		cases    [][2]string
		function func(string) string
	}{
		{"CleanRankname", g.RemoveColorCodes, CleanRankname},
		{"RemoveColorCodes", withoutAmpersandCodes(g.RemoveColorCodes), RemoveColorCodes},
		{"ToANSI", withoutAmpersandCodes(g.ToANSI), ToANSI},
		{"EscapeMarkdown", g.EscapeMarkdown, EscapeMarkdown},
		{"PyReprString", g.Repr, PyReprString},
	}
	for _, check := range checks {
		if len(check.cases) == 0 {
			t.Errorf("%s has no golden cases", check.name)
		}
		for _, test := range check.cases {
			if got := check.function(test[0]); got != test[1] {
				t.Errorf("%s(%q) = %q, want %q", check.name, test[0], got, test[1])
			}
		}
	}
	for _, test := range g.ANSIBlock {
		if slices.ContainsFunc(test.Lines, ampersandCode.MatchString) {
			continue
		}
		if got := ANSIBlock(test.Lines); got != test.Want {
			t.Errorf("ANSIBlock(%q) = %q, want %q", test.Lines, got, test.Want)
		}
	}
}

func TestGoldenIntegers(t *testing.T) {
	g := loadGolden(t)
	for index, test := range g.NumerizeInt {
		number, err := strconv.ParseInt(test[0], 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		if got := Numerize(number); got != test[1] {
			t.Errorf("Numerize(%d) = %q, want %q", number, got, test[1])
		}
		if got, want := Commaize(number), g.CommaizeInt[index][1]; got != want {
			t.Errorf("Commaize(%d) = %q, want %q", number, got, want)
		}
	}
}

func TestGoldenFloats(t *testing.T) {
	g := loadGolden(t)
	if len(g.Floats) < 500 {
		t.Fatalf("only %d float cases", len(g.Floats))
	}
	for _, test := range g.Floats {
		number := floatFromHex(t, test.Bits)
		if got := PyFloat(number); got != test.Str {
			t.Errorf("PyFloat(%s) = %q, want %q", test.Bits, got, test.Str)
		}
		if got := NumerizeFloat(number); got != test.Numerize {
			t.Errorf("NumerizeFloat(%s) = %q, want %q", test.Str, got, test.Numerize)
		}
		if got := CommaizeFloat(number); got != test.Commaize {
			t.Errorf("CommaizeFloat(%s) = %q, want %q", test.Str, got, test.Commaize)
		}
	}
	special := map[string]string{
		"nan":          PyFloat(math.NaN()),
		"inf":          PyFloat(math.Inf(1)),
		"-inf":         PyFloat(math.Inf(-1)),
		"commaize_nan": CommaizeFloat(math.NaN()),
		"commaize_inf": CommaizeFloat(math.Inf(-1)),
	}
	for name, got := range special {
		if want := g.SpecialFloats[name]; got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
}

func TestGoldenRound(t *testing.T) {
	g := loadGolden(t)
	for _, test := range g.Round {
		number := floatFromHex(t, test.Bits)
		got := PyRound(number, test.Digits)
		if want := floatFromHex(t, test.Result); math.Float64bits(got) != math.Float64bits(want) {
			t.Errorf("PyRound(%v, %d) = %v, want %v", number, test.Digits, got, want)
		}
		if text := PyFloat(got); text != test.Str {
			t.Errorf("PyFloat(PyRound(%v, %d)) = %q, want %q", number, test.Digits, text, test.Str)
		}
	}
}

func checkResult(t *testing.T, name, text string, got int64, err error, want result) {
	t.Helper()
	switch {
	case want.Error != nil:
		if err == nil {
			t.Errorf("%s(%q) = %d, want error %q", name, text, got, *want.Error)
		} else if err.Error() != *want.Error {
			t.Errorf("%s(%q) error = %q, want %q", name, text, err, *want.Error)
		}
	case err != nil:
		t.Errorf("%s(%q) error = %v, want %s", name, text, err, *want.Value)
	case strconv.FormatInt(got, 10) != want.Value.String():
		t.Errorf("%s(%q) = %d, want %s", name, text, got, *want.Value)
	}
}

func TestGoldenParseInt(t *testing.T) {
	g := loadGolden(t)
	for _, test := range g.ParseInt {
		got, err := ParsePyInt(test.Text)
		checkResult(t, "ParsePyInt", test.Text, got, err, test.Want)
	}
}

func TestGoldenTimestamps(t *testing.T) {
	g := loadGolden(t)
	if len(g.TimestampToUnix) < 80 {
		t.Fatalf("only %d timestamp cases", len(g.TimestampToUnix))
	}
	for _, test := range g.TimestampToUnix {
		got, err := TimestampToUnix(test.Text)
		checkResult(t, "TimestampToUnix", test.Text, got, err, test.Want)
	}
	for _, test := range g.NormalizeTimestampText {
		got, err := NormalizeTimestampText(test.Text)
		checkResult(t, "NormalizeTimestampText", test.Text, got, err, test.Want)
	}
	for _, test := range g.NormalizeTimestamp {
		value, err := strconv.ParseInt(test[0].String(), 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		if got := NormalizeTimestamp(value); strconv.FormatInt(got, 10) != test[1].String() {
			t.Errorf("NormalizeTimestamp(%d) = %d, want %s", value, got, test[1])
		}
	}
}

// Python and Go can ship different Unicode versions, so a digit that only
// one of them knows is skipped.
func TestGoldenUnicodeTables(t *testing.T) {
	g := loadGolden(t)
	spaces := make(map[rune]bool, len(g.PythonSpaces))
	for _, r := range g.PythonSpaces {
		spaces[r] = true
	}
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if IsPySpace(r) != spaces[r] {
			t.Errorf("IsPySpace(%U) = %v, want %v", r, IsPySpace(r), spaces[r])
		}
	}
	checked := 0
	for _, digit := range g.Digits {
		r := rune(digit[0])
		if !unicode.Is(unicode.Nd, r) {
			continue
		}
		checked++
		if got, ok := decimalDigit(r); !ok || got != digit[1] {
			t.Errorf("decimalDigit(%U) = %d, %v, want %d", r, got, ok, digit[1])
		}
	}
	if checked < 600 {
		t.Errorf("checked only %d digits", checked)
	}
}
