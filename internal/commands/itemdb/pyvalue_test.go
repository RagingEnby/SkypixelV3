package itemdb

import (
	"math"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestPythonStrAndRepr(t *testing.T) {
	objectID, err := bson.ObjectIDFromHex("0123456789abcdef01234567")
	if err != nil {
		t.Fatal(err)
	}
	decimal, err := bson.ParseDecimal128("1.50")
	if err != nil {
		t.Fatal(err)
	}
	moment := bson.NewDateTimeFromTime(time.Date(2023, 1, 2, 3, 4, 5, 678_000_000, time.UTC))
	midnight := bson.NewDateTimeFromTime(time.Date(2023, 1, 2, 0, 0, 0, 0, time.UTC))
	uuid := bson.Binary{Subtype: 4, Data: []byte(strings.Repeat("\x01", 16))}
	uuidBytes := "b'" + strings.Repeat(`\x01`, 16) + "'"
	// The expected text is what the bot's venv printed for the same values
	// after bson.encode and bson.decode.
	cases := []struct {
		value      any
		str, repr  string
		truthy     bool
		skipTruthy bool
	}{
		{int64(1099511627776), "1099511627776", "1099511627776", true, false},
		{int32(0), "0", "0", false, false},
		{1.0, "1.0", "1.0", true, false},
		{math.NaN(), "nan", "nan", true, false},
		{math.Inf(-1), "-inf", "-inf", true, false},
		{"it's", "it's", `"it's"`, true, false},
		{"", "", "''", false, false},
		{nil, "None", "None", false, false},
		{true, "True", "True", true, false},
		{moment, "2023-01-02 03:04:05.678000", "datetime.datetime(2023, 1, 2, 3, 4, 5, 678000)", true, false},
		{midnight, "2023-01-02 00:00:00", "datetime.datetime(2023, 1, 2, 0, 0)", true, false},
		{bson.DateTime(0), "1970-01-01 00:00:00", "datetime.datetime(1970, 1, 1, 0, 0)", true, false},
		{objectID, "0123456789abcdef01234567", "ObjectId('0123456789abcdef01234567')", true, false},
		{bson.Binary{Data: []byte("ab\x00'")}, `b"ab\x00'"`, `b"ab\x00'"`, true, false},
		{uuid, uuidBytes, "Binary(" + uuidBytes + ", 4)", true, false},
		{decimal, "1.50", "Decimal128('1.50')", true, false},
		{bson.Regex{Pattern: "^a", Options: "im"}, "Regex('^a', 10)", "Regex('^a', 10)", true, false},
		{bson.Timestamp{T: 5, I: 6}, "Timestamp(5, 6)", "Timestamp(5, 6)", true, false},
		{bson.MinKey{}, "MinKey()", "MinKey()", true, false},
		{bson.MaxKey{}, "MaxKey()", "MaxKey()", true, false},
		{bson.JavaScript("x=1"), "x=1", "Code('x=1', None)", true, false},
		{bson.Undefined{}, "None", "None", false, false},
		{bson.D{{Key: "x", Value: bson.A{int64(3), int64(1099511627776), midnight}}}, "{'x': [3, 1099511627776, datetime.datetime(2023, 1, 2, 0, 0)]}", "{'x': [3, 1099511627776, datetime.datetime(2023, 1, 2, 0, 0)]}", true, false},
		{bson.M{"b": int32(1), "a": "x"}, "{'a': 'x', 'b': 1}", "{'a': 'x', 'b': 1}", true, false},
		{bson.A{}, "[]", "[]", false, false},
		{bson.D{}, "{}", "{}", false, false},
	}
	for _, test := range cases {
		if got := pyStr(test.value); got != test.str {
			t.Errorf("str(%#v) = %q, want %q", test.value, got, test.str)
		}
		if got := pyRepr(test.value); got != test.repr {
			t.Errorf("repr(%#v) = %q, want %q", test.value, got, test.repr)
		}
		if got := pyTruthy(test.value); !test.skipTruthy && got != test.truthy {
			t.Errorf("bool(%#v) = %v, want %v", test.value, got, test.truthy)
		}
	}
}

func TestDiscordTime(t *testing.T) {
	cases := []struct {
		value any
		style string
		want  string
	}{
		{int64(1700000000123), "d", "<t:1700000000:d>"},
		{int32(999), "R", "<t:0:R>"},
		{true, "f", "<t:0:f>"},
		{false, "d", "unknown"},
		{int64(0), "d", "unknown"},
		{int64(-5), "d", "unknown"},
		{1.7e12, "d", "unknown"},
		{"1700000000000", "d", "unknown"},
		{nil, "d", "unknown"},
		{bson.D{}, "d", "unknown"},
	}
	for _, test := range cases {
		if got := discordTime(test.value, test.style); got != test.want {
			t.Errorf("discord_time(%#v, %q) = %q, want %q", test.value, test.style, got, test.want)
		}
	}
}

func TestJSONLoadsRejectsDeepNesting(t *testing.T) {
	if _, err := pyJSONLoads(strings.Repeat("[", 2000) + strings.Repeat("]", 2000)); err == nil {
		t.Fatal("deep nesting was accepted")
	}
	value, err := pyJSONLoads(strings.Repeat("[", 50) + strings.Repeat("]", 50))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := value.(bson.A); !ok {
		t.Fatalf("value %#v", value)
	}
}

func TestJSONStringsMatchPython(t *testing.T) {
	cases := map[string]string{
		`"😀"`:       "😀",
		`"\ud83d"`:  "�",
		`"\ude00x"`: "�x",
		`"a\/b"`:    "a/b",
		`"é"`:       "é",
	}
	for input, want := range cases {
		got, err := pyJSONLoads(input)
		if err != nil || got != want {
			t.Errorf("loads(%s) = %q, %v; want %q", input, got, err, want)
		}
	}
	for _, input := range []string{`"\x"`, `"\u12"`, `"abc`, "\"a\tb\"", `tru`, `[1,]`, `{"a" 1}`, `{1: 2}`} {
		if _, err := pyJSONLoads(input); err == nil {
			t.Errorf("loads(%q) succeeded", input)
		}
	}
	text, err := pyJSONDumps(bson.D{{Key: "k", Value: "\x7f\x1f😀é"}})
	if err != nil {
		t.Fatal(err)
	}
	if want := "{\n  \"k\": \"\\u007f\\u001f\\ud83d\\ude00\\u00e9\"\n}"; text != want {
		t.Fatalf("dumps %q, want %q", text, want)
	}
}
