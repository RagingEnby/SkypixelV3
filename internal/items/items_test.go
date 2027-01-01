package items

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"reflect"
	"regexp"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/RagingEnby/SkypixelV3/internal/catalog"
	"github.com/RagingEnby/SkypixelV3/internal/httpx"
	"github.com/RagingEnby/SkypixelV3/internal/types"
)

func regex(t *testing.T, query bson.D) string {
	t.Helper()
	for _, field := range query {
		if field.Key == "$regex" {
			return field.Value.(string)
		}
	}
	t.Fatalf("no $regex in %v", query)
	return ""
}

// TestItemQueries ports test_contract.py test_item_queries.
func TestItemQueries(t *testing.T) {
	got := SearchSoulsQuery(types.Document{"owner": nil})
	want := types.Document{
		"itemId":                          "CAKE_SOUL",
		"extraAttributes.captured_player": bson.D{{Key: "$exists", Value: true}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("SearchSoulsQuery = %v", got)
	}
	if got := MakeRankRegex(types.RankNon); !reflect.DeepEqual(got, bson.D{{Key: "$regex", Value: "^[^ ]*$"}}) {
		t.Errorf("MakeRankRegex(NON) = %v", got)
	}
	wantName := bson.D{{Key: "$regex", Value: `(§7| )A\.B(§[0-9a-fk-or])*$`}, {Key: "$options", Value: "i"}}
	if got := MakePlayernameRegex("A.B"); !reflect.DeepEqual(got, wantName) {
		t.Errorf("MakePlayernameRegex = %v", got)
	}
}

// TestOldFieldsAreRepairedWithoutChangingTheCachedItem ports the test_items.py
// test of the same name.
func TestOldFieldsAreRepairedWithoutChangingTheCachedItem(t *testing.T) {
	raw := types.Document{
		"previousOwners": bson.M{},
		"lastChecked":    bson.D{},
		"start":          map[string]any{},
		"createdAt":      int32(1700000000),
	}
	fixed := FixItem(raw)
	want := types.Document{
		"previousOwners": bson.A{},
		"lastChecked":    int64(0),
		"start":          int64(0),
		"created_at":     int64(1700000000000),
	}
	if !reflect.DeepEqual(fixed, want) {
		t.Fatalf("FixItem = %v", fixed)
	}
	if _, ok := raw["previousOwners"].(bson.M); !ok || raw["createdAt"] != int32(1700000000) {
		t.Fatalf("FixItem changed its input: %v", raw)
	}
}

// TestFixItemCreatedAt uses the results of Python's fix_item.
func TestFixItemCreatedAt(t *testing.T) {
	cases := []struct {
		in, want any
	}{
		{true, int64(1000)},
		{int64(5), int64(5000)},
		{int64(99_999_999_999), int64(99_999_999_999_000)},
		{int64(100_000_000_000), int64(100_000_000_000)},
		{int32(-5), int64(-5000)},
		{1.5, 1.5},
		{bson.Raw(bson.D{}.String()), int64(0)},
	}
	for _, tc := range cases {
		got := FixItem(types.Document{"created_at": tc.in, "previousOwners": "x"})
		if !reflect.DeepEqual(got["created_at"], tc.want) || !reflect.DeepEqual(got["previousOwners"], bson.A{}) {
			t.Errorf("FixItem(%v) = %v", tc.in, got)
		}
	}
	owners := []string{"a"}
	if got := FixItem(types.Document{"previousOwners": owners}); !reflect.DeepEqual(got["previousOwners"], owners) {
		t.Errorf("a list of owners was replaced: %v", got)
	}
	if _, ok := FixItem(types.Document{})["created_at"]; ok {
		t.Error("FixItem added created_at")
	}
}

// TestRankAndNameFiltersApplyTogether ports the test_items.py test of the same
// name. Python runs the patterns with re.IGNORECASE.
func TestRankAndNameFiltersApplyTogether(t *testing.T) {
	cases := []struct {
		rank types.PrefixRank
		text string
		want bool
	}{
		{"[ADMIN]", "§c[ADMIN] Player§f", true},
		{"[ADMIN]", "§b[MVP§c+§b] Player", false},
		{"[ADMIN]", "§c[ADMIN] Other", false},
		{"[MVP+]", "§b[MVP§c+§b] player", true},
		{"NON", "§7Player", true},
		{"NON", "§a[VIP] Player", false},
	}
	for _, tc := range cases {
		query, err := MakePlayerRegex(tc.rank, "Player")
		if err != nil {
			t.Fatal(err)
		}
		pattern := regexp.MustCompile("(?i)" + regex(t, query))
		if got := pattern.MatchString(tc.text); got != tc.want {
			t.Errorf("%s %q matched = %v", tc.rank, tc.text, got)
		}
	}
	query, _ := MakePlayerRegex("", "Player")
	if !reflect.DeepEqual(query, MakePlayernameRegex("Player")) {
		t.Errorf("name only = %v", query)
	}
}

// TestPlayerFilterIsNilWithoutARankOrName ports the test_items.py test of the
// same name.
func TestPlayerFilterIsNilWithoutARankOrName(t *testing.T) {
	if got := PlayerFilter("", ""); got != nil {
		t.Errorf("PlayerFilter = %v", got)
	}
	nonQuery, _ := MakePlayerRegex(types.RankNon, "")
	if got := PlayerFilter(types.RankNon, ""); !reflect.DeepEqual(got, nonQuery) {
		t.Errorf("PlayerFilter(NON) = %v", got)
	}
	vipQuery, _ := MakePlayerRegex(types.RankVIP, "Player")
	if got := PlayerFilter(types.RankVIP, "Player"); !reflect.DeepEqual(got, vipQuery) {
		t.Errorf("PlayerFilter(VIP, Player) = %v", got)
	}
	if _, err := MakePlayerRegex("", ""); !errors.Is(err, ErrNoPlayer) || err.Error() != "Provide a player name or a rank." {
		t.Errorf("MakePlayerRegex error = %v", err)
	}
}

// TestRegexesMatchPython uses the patterns Python builds for the same input.
func TestRegexesMatchPython(t *testing.T) {
	const c = "(§[0-9a-fk-or])*"
	cases := []struct {
		rank           types.PrefixRank
		rankOnly, both string
	}{
		{types.RankNon, `^[^ ]*$`, `^[^ ]*§7A\.b_c` + c + `$`},
		{types.RankMVPPlusPlus,
			`^` + c + `\[` + c + `M` + c + `V` + c + `P` + c + `\+` + c + `\+` + c + `\]`,
			`^` + c + `\[` + c + `M` + c + `V` + c + `P` + c + `\+` + c + `\+` + c + `\].*(§7| )A\.b_c` + c + `$`},
		{types.RankStaff,
			`^` + c + `\[` + c + `ዞ` + c + `\]`,
			`^` + c + `\[` + c + `ዞ` + c + `\].*(§7| )A\.b_c` + c + `$`},
	}
	for _, tc := range cases {
		if got := regex(t, MakeRankRegex(tc.rank)); got != tc.rankOnly {
			t.Errorf("MakeRankRegex(%s) = %s, want %s", tc.rank, got, tc.rankOnly)
		}
		query, _ := MakePlayerRegex(tc.rank, "A.b_c")
		if got := regex(t, query); got != tc.both {
			t.Errorf("MakePlayerRegex(%s) = %s, want %s", tc.rank, got, tc.both)
		}
		if _, err := regexp.Compile(tc.both); err != nil {
			t.Errorf("Go cannot compile %s: %v", tc.both, err)
		}
	}
}

// TestPyEscape uses the results of Python's re.escape.
func TestPyEscape(t *testing.T) {
	cases := map[string]string{
		"A.B":      `A\.B`,
		"a b\tc":   "a\\ b\\\tc",
		"[MVP+]":   `\[MVP\+\]`,
		"x_y-z#&~": `x_y\-z\#\&\~`,
		"é§ዞ":      "é§ዞ",
		`\(){}`:    `\\\(\)\{\}`,
	}
	for in, want := range cases {
		if got := PyEscape(in); got != want {
			t.Errorf("PyEscape(%q) = %q, want %q", in, got, want)
		}
		if !regexp.MustCompile("^" + PyEscape(in) + "$").MatchString(in) {
			t.Errorf("the escaped %q does not match itself in Go", in)
		}
	}
}

func TestSearchSoulsQuery(t *testing.T) {
	query := types.Document{"owner": nil, "extraAttributes.captured_player": "", "x": 0}
	got := SearchSoulsQuery(query)
	want := types.Document{"extraAttributes.captured_player": bson.D{{Key: "$exists", Value: true}}, "x": 0, "itemId": "CAKE_SOUL"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("SearchSoulsQuery = %v", got)
	}
	if len(query) != 3 {
		t.Errorf("SearchSoulsQuery changed its input: %v", query)
	}
	got = SearchSoulsQuery(types.Document{"extraAttributes.captured_player": "Bob"})
	if want := (types.Document{"extraAttributes.captured_player": "Bob", "itemId": "CAKE_SOUL"}); !reflect.DeepEqual(got, want) {
		t.Errorf("SearchSoulsQuery = %v", got)
	}
}

// TestGetItemColor uses the results of Python's get_item_color.
func TestGetItemColor(t *testing.T) {
	cases := []struct {
		item types.Document
		want int
	}{
		{types.Document{"colour": "FF0000", "itemId": "X"}, 16711680},
		{types.Document{"colour": "", "itemId": "CAKE_SOUL", "extraAttributes": bson.D{{Key: "soul_durability", Value: int32(3)}}}, 8606770},
		{types.Document{"itemId": "CAKE_SOUL", "extraAttributes": bson.M{"soul_durability": 3.0}}, 8606770},
		{types.Document{"itemId": "CAKE_SOUL", "extraAttributes": bson.M{"soul_durability": true}}, 11546150},
		{types.Document{"itemId": "CAKE_SOUL", "extraAttributes": bson.M{"soul_durability": 16}}, 43520},
		{types.Document{"itemId": "X", "rarity": "LEGENDARY"}, 16755200},
		{types.Document{"itemId": "X", "rarity": nil}, 43520},
		{types.Document{"itemId": "X", "rarity": "NOPE"}, 43520},
	}
	for _, tc := range cases {
		got, err := GetItemColor(tc.item)
		if err != nil || got != tc.want {
			t.Errorf("GetItemColor(%v) = %d, %v, want %d", tc.item, got, err, tc.want)
		}
	}
	var missing *MissingFieldError
	if _, err := GetItemColor(types.Document{}); !errors.As(err, &missing) || err.Error() != "'itemId'" {
		t.Errorf("missing itemId error = %v", err)
	}
	if _, err := GetItemColor(types.Document{"colour": 5}); err == nil {
		t.Error("a number colour parsed")
	}
}

// TestParseHexInt uses the results of Python's int(text, 16).
func TestParseHexInt(t *testing.T) {
	valid := map[string]int{
		"FF0000": 16711680, "ff00ff": 16711935, " 0xFF ": 255, "0X_1f": 31,
		"-a": -10, "a_b": 171, "　ab　": 171, "１２": 18,
	}
	for in, want := range valid {
		if got, err := parseHexInt(in); err != nil || got != want {
			t.Errorf("parseHexInt(%q) = %d, %v, want %d", in, got, err, want)
		}
	}
	invalid := map[string]string{
		"+_a":  "invalid literal for int() with base 16: '+_a'",
		"a__b": "invalid literal for int() with base 16: 'a__b'",
		"a_":   "invalid literal for int() with base 16: 'a_'",
		"0x":   "invalid literal for int() with base 16: '0x'",
		"":     "invalid literal for int() with base 16: ''",
		"zz":   "invalid literal for int() with base 16: 'zz'",
	}
	for in, want := range invalid {
		if _, err := parseHexInt(in); err == nil || err.Error() != want {
			t.Errorf("parseHexInt(%q) error = %v, want %s", in, err, want)
		}
	}
}

func TestGetItemImage(t *testing.T) {
	var catalogItems []types.SkyblockItem
	data := `[{"id": "TEST_HELMET", "material": "LEATHER_HELMET"}]`
	if err := json.Unmarshal([]byte(data), &catalogItems); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	client := httpx.New("http://127.0.0.1:1", logger)
	defer client.Close()
	cat := catalog.New(client, logger)
	if err := cat.Initialize(catalogItems); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		item types.Document
		want string
	}{
		{types.Document{"itemId": "CAKE_SOUL", "extraAttributes": bson.D{{Key: "soul_durability", Value: int32(1)}}},
			"https://github.com/RagingEnby/SkypixelRepo/blob/main/cakesouls/images/red.png?raw=true"},
		{types.Document{"itemId": "CAKE_SOUL", "extraAttributes": bson.M{"soul_durability": 2.5}},
			"https://api.ragingenby.dev/render/skyblock/CAKE_SOUL.webp"},
		{types.Document{"itemId": "TEST_HELMET", "colour": "FF0000"},
			"https://api.ragingenby.dev/render/leather/helmet/FF0000.png"},
		{types.Document{"itemId": "TEST_HELMET", "colour": ""},
			"https://api.ragingenby.dev/render/skyblock/TEST_HELMET.webp"},
	}
	for _, tc := range cases {
		got, err := GetItemImage(cat, tc.item)
		if err != nil || got != tc.want {
			t.Errorf("GetItemImage(%v) = %s, %v, want %s", tc.item, got, err, tc.want)
		}
	}
	if _, err := GetItemImage(cat, types.Document{}); err == nil {
		t.Error("an item without itemId has an image")
	}
}
