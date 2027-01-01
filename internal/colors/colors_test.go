package colors

import (
	"encoding/json"
	"io"
	"log/slog"
	"math"
	"testing"

	"github.com/RagingEnby/SkypixelV3/internal/nbt"
	"github.com/RagingEnby/SkypixelV3/internal/types"
)

// These tests port tests/test_colors.py and the exotic rules in
// tests/test_contract.py.

// supportItems is tests/support.py ITEMS.
const supportItems string = `[
	{"id": "TEST_MEMENTO", "name": "Test Memento", "category": "MEMENTO", "material": "PAPER"},
	{"id": "TEST_HELMET", "name": "Test Helmet", "material": "LEATHER_HELMET", "category": "HELMET", "color": "1,2,3"}
]`

func catalog(t testing.TB, entries ...string) []types.SkyblockItem {
	t.Helper()
	var items []types.SkyblockItem
	if err := json.Unmarshal([]byte(supportItems), &items); err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		var item types.SkyblockItem
		if err := json.Unmarshal([]byte(entry), &item); err != nil {
			t.Fatal(err)
		}
		items = append(items, item)
	}
	return items
}

func only(t testing.TB, entries ...string) []types.SkyblockItem {
	t.Helper()
	return catalog(t, entries...)[2:]
}

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func find(candidates []Candidate, name string) (Lab, bool) {
	for _, candidate := range candidates {
		if candidate.Name == name {
			return candidate.Lab, true
		}
	}
	return Lab{}, false
}

func TestOptionalCatalogFieldsAndInvalidDyesDoNotBreakStartup(t *testing.T) {
	table := NewTable(only(t,
		`{"id": "EMPTY", "material": null, "description": null}`,
		`{"id": "DYE_SHORT", "description": "Combinable in Anvil Changes the color of an armor piece to #123!"}`,
		`{"id": "DYE_VALID", "description": "Combinable in Anvil Changes the color of an armor piece to #123456!"}`,
	), quiet)
	other := table.ArmorColors(Other)
	if _, ok := find(other, "DYE_SHORT"); ok {
		t.Error("DYE_SHORT is in the other colors")
	}
	want, _ := HexToLab("123456")
	if got, ok := find(other, "DYE_VALID"); !ok || got != want {
		t.Errorf("DYE_VALID = %v, %v; want %v", got, ok, want)
	}
}

func TestReloadingTheCatalogInvalidatesColorMatches(t *testing.T) {
	before := NewTable(catalog(t), quiet)
	if _, err := before.Top5Hex(types.Helmet, "010203"); err != nil {
		t.Fatal(err)
	}
	after := NewTable(only(t,
		`{"id": "NEW", "name": "New Helmet", "material": "LEATHER_HELMET", "color": "1,2,3"}`,
	), quiet)
	matches, err := after.Top5Hex(types.Helmet, "010203")
	if err != nil {
		t.Fatal(err)
	}
	if matches[0].Name != "New Helmet" || matches[0].Distance != 0 {
		t.Fatalf("first match = %+v, want New Helmet at 0", matches[0])
	}
}

func TestLabWhiteAndBlackMatchTheReferenceEndpoints(t *testing.T) {
	cases := []struct {
		rgb  [3]int
		want Lab
	}{
		{[3]int{0, 0, 0}, Lab{0, 0, 0}},
		{[3]int{255, 255, 255}, Lab{100, 0, 0}},
	}
	for _, tc := range cases {
		got := RGBToLab(tc.rgb[0], tc.rgb[1], tc.rgb[2])
		for i := range 3 {
			if math.Abs(got[i]-tc.want[i]) > 0.02 {
				t.Errorf("RGBToLab(%v) = %v, want about %v", tc.rgb, got, tc.want)
			}
		}
	}
}

func TestColorDistancesAreSymmetricAndZeroForIdenticalColors(t *testing.T) {
	first, _ := HexToLab("123456")
	second, _ := HexToLab("ABCDEF")
	for name, distance := range map[string]func(Lab, Lab) float64{
		"compare_delta_cie":    CompareDeltaCIE,
		"compare_delta_e_2000": CompareDeltaE2000,
	} {
		if got := distance(first, first); got != 0 {
			t.Errorf("%s(first, first) = %v", name, got)
		}
		if a, b := distance(first, second), distance(second, first); math.Abs(a-b) > 1e-7 {
			t.Errorf("%s is not symmetric: %v, %v", name, a, b)
		}
	}
}

func TestOGFairyColorsMatchTheItemRules(t *testing.T) {
	table := NewTable(catalog(t, `{"id": "TEST_HAT", "material": "SKULL_ITEM", "category": "HELMET"}`), quiet)
	cases := []struct {
		itemID, hexCode string
		want            types.ExoticType
	}{
		{"DIAMOND_BOOTS", "FF99FF", types.OGFairy},
		{"DIAMOND_BOOTS", "CC0066", types.OGFairy},
		{"DIAMOND_HELMET", "CC0066", types.Fairy},
		{"TEST_HAT", "FF66B2", types.OGFairy},
		{"FAIRY_BOOTS", "FF99FF", ""},
		{"FAIRY_BOOTS", "CC0066", ""},
	}
	for _, tc := range cases {
		got, ok := table.ExoticType(tc.itemID, tc.hexCode, nil)
		if got != tc.want || ok != (tc.want != "") {
			t.Errorf("ExoticType(%s, %s) = %q, %v; want %q", tc.itemID, tc.hexCode, got, ok, tc.want)
		}
	}
}

func TestExoticRules(t *testing.T) {
	table := NewTable(catalog(t), quiet)
	cases := []struct {
		itemID, hexCode string
		want            types.ExoticType
	}{
		{"TEST_HELMET", "010203", ""},
		{"TEST_HELMET", "a06540", types.Bleached},
		{"TEST_HELMET", "1F0030", types.Crystal},
		{"TEST_HELMET", "330066", types.OGFairy},
		{"TEST_HELMET", "FF007F", types.Fairy},
		{"TEST_HELMET", "070008", types.Spook},
		{"TEST_HELMET", "123456", types.Exotic},
		{"SHARK_SCALE", "FFDC51", types.Glitched},
		{"VELVET_TOP_HAT", "123456", ""},
		{"STARRED_REAPER_CHESTPLATE", "FF0000", ""},
		{"STARRED_REAPER_LEGGINGS", "FF0000", ""},
		{"STARRED_REAPER_BOOTS", "FF0000", ""},
	}
	for _, tc := range cases {
		got, ok := table.ExoticType(tc.itemID, tc.hexCode, nil)
		if got != tc.want || ok != (tc.want != "") {
			t.Errorf("ExoticType(%s, %s) = %q, %v; want %q", tc.itemID, tc.hexCode, got, ok, tc.want)
		}
	}
	if got, ok := table.ExoticType("TEST_HELMET", "123456", nbt.Compound{{Key: "dye_item", Value: "DYE"}}); ok {
		t.Errorf("a dyed item is exotic: %q", got)
	}
}

func TestUnknownArmorIsAnError(t *testing.T) {
	table := NewTable(nil, quiet)
	if _, err := table.Top5(types.ArmorType("other"), Lab{}); err == nil {
		t.Fatal("no error for an unknown armor type")
	}
	if _, err := table.Top5Hex(types.Helmet, "12345"); err == nil || err.Error() != "12345" {
		t.Fatalf("error = %v, want the Python ValueError text", err)
	}
}

func TestEmptyTableHasTheImportTimeColors(t *testing.T) {
	table := NewTable(nil, quiet)
	if got := len(table.ArmorColors(Other)); got != 9+16+24+16+25 {
		t.Errorf("other has %d colors", got)
	}
	helmet := table.ArmorColors(string(types.Helmet))
	if len(helmet) != 3 || helmet[0].Name != "OG Fairy #FFCCE5" {
		t.Errorf("helmet colors = %v", helmet)
	}
}

func TestTableIsSafeForConcurrentReads(t *testing.T) {
	table := NewTable(catalog(t), quiet)
	done := make(chan struct{})
	for range 8 {
		go func() {
			defer func() { done <- struct{}{} }()
			for range 100 {
				_, _ = table.Top5Hex(types.Boots, "123456")
				_, _ = table.ExoticType("TEST_HELMET", "123456", nil)
			}
		}()
	}
	for range 8 {
		<-done
	}
}

func BenchmarkTop5(b *testing.B) {
	table := NewTable(mustGolden(b).Catalog, quiet)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := table.Top5Hex(types.Helmet, "123456"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkExoticType(b *testing.B) {
	table := NewTable(mustGolden(b).Catalog, quiet)
	b.ReportAllocs()
	for b.Loop() {
		table.ExoticType("DIAMOND_HELMET", "cc0066", nil)
	}
}

func BenchmarkHexToLab(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		if _, err := HexToLab("123456"); err != nil {
			b.Fatal(err)
		}
	}
}

func TestTop5HexPreservesRGB(t *testing.T) {
	table := NewTable(catalog(t), quiet)
	for _, test := range []struct {
		hex, name string
		rgb       [3]int
	}{
		{"010203", "Test Helmet", [3]int{1, 2, 3}},
		{"FFFFFF", "Pure White", [3]int{255, 255, 255}},
		{"000000", "Pure Black", [3]int{}},
	} {
		matches, err := table.Top5Hex(types.Helmet, test.hex)
		if err != nil {
			t.Fatal(err)
		}
		if len(matches) == 0 || matches[0].Name != test.name || matches[0].RGB != test.rgb {
			t.Errorf("Top5Hex(%q) = %+v, want first match %s with RGB %v", test.hex, matches, test.name, test.rgb)
		}
	}
}
