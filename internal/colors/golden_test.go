package colors

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/RagingEnby/SkypixelV3/internal/format"
	"github.com/RagingEnby/SkypixelV3/internal/nbt"
	"github.com/RagingEnby/SkypixelV3/internal/types"
)

// golden is testdata/golden.json, written by testdata/gen_golden.py. Floats
// are Python float.hex() strings.
type golden struct {
	Catalog       []types.SkyblockItem       `json:"catalog"`
	Linear        []string                   `json:"linear"`
	Warnings      []string                   `json:"warnings"`
	Categories    map[string]string          `json:"categories"`
	DefaultHexes  map[string]string          `json:"default_hexes"`
	ArmorColors   map[string][][2]any        `json:"armor_colors"`
	Exotic        map[string]*string         `json:"exotic"`
	ExoticDyeItem []*string                  `json:"exotic_dye_item"`
	Top5          map[string][][3]string     `json:"top5"`
	Closest       map[string][][2]string     `json:"closest"`
	Labs          map[string][3]string       `json:"labs"`
	Pairs         [][4]json.RawMessage       `json:"pairs"`
	HexInputs     map[string]json.RawMessage `json:"hex_inputs"`
}

var loadGolden = sync.OnceValues(func() (*golden, error) {
	data, err := os.ReadFile("testdata/golden.json")
	if err != nil {
		return nil, err
	}
	var g golden
	err = json.Unmarshal(data, &g)
	return &g, err
})

func mustGolden(t testing.TB) *golden {
	t.Helper()
	g, err := loadGolden()
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func pyHex(t testing.TB, text string) float64 {
	t.Helper()
	value, err := strconv.ParseFloat(text, 64)
	if err != nil {
		t.Fatalf("bad float %q: %v", text, err)
	}
	return value
}

func goldenTable(t testing.TB, logs *bytes.Buffer) *Table {
	t.Helper()
	g := mustGolden(t)
	logger := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{
		ReplaceAttr: func(groups []string, attr slog.Attr) slog.Attr {
			if attr.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return attr
		},
	}))
	return NewTable(g.Catalog, logger)
}

func TestGoldenLinearTable(t *testing.T) {
	g := mustGolden(t)
	for channel, text := range g.Linear {
		if want := pyHex(t, text); linearTable[channel] != want {
			t.Errorf("linearTable[%d] = %v, want %v", channel, linearTable[channel], want)
		}
	}
}

func TestGoldenTables(t *testing.T) {
	g := mustGolden(t)
	var logs bytes.Buffer
	table := goldenTable(t, &logs)

	var warnings []string
	for line := range strings.Lines(logs.String()) {
		if !strings.HasPrefix(line, "level=WARN msg=") {
			t.Errorf("unexpected log line %q", line)
			continue
		}
		message, err := strconv.Unquote(strings.TrimSpace(strings.TrimPrefix(line, "level=WARN msg=")))
		if err != nil {
			t.Fatal(err)
		}
		warnings = append(warnings, message)
	}
	if strings.Join(warnings, "\n") != strings.Join(g.Warnings, "\n") {
		t.Errorf("warnings = %q, want %q", warnings, g.Warnings)
	}

	if len(table.categories) != len(g.Categories) {
		t.Errorf("categories = %v, want %v", table.categories, g.Categories)
	}
	for id, want := range g.Categories {
		if got, ok := table.Category(id); !ok || got != want {
			t.Errorf("Category(%q) = %q, %v; want %q", id, got, ok, want)
		}
	}
	if len(table.defaultHexes) != len(g.DefaultHexes) {
		t.Errorf("default hexes = %v, want %v", table.defaultHexes, g.DefaultHexes)
	}
	for id, want := range g.DefaultHexes {
		if got, ok := table.DefaultHex(id); !ok || got != want {
			t.Errorf("DefaultHex(%q) = %q, %v; want %q", id, got, ok, want)
		}
	}

	for group, entries := range g.ArmorColors {
		got := table.ArmorColors(group)
		if len(got) != len(entries) {
			t.Errorf("%s: %d colors, want %d", group, len(got), len(entries))
			continue
		}
		for i, entry := range entries {
			name := entry[0].(string)
			if got[i].Name != name {
				t.Errorf("%s[%d] = %q, want %q", group, i, got[i].Name, name)
				continue
			}
			for j, raw := range entry[1].([]any) {
				if want := pyHex(t, raw.(string)); got[i].Lab[j] != want {
					t.Errorf("%s %q lab[%d] = %v, want %v", group, name, j, got[i].Lab[j], want)
				}
			}
		}
	}
}

func TestGoldenExoticTypes(t *testing.T) {
	g := mustGolden(t)
	var logs bytes.Buffer
	table := goldenTable(t, &logs)
	for key, want := range g.Exotic {
		itemID, hexCode, _ := strings.Cut(key, "|")
		got, ok := table.ExoticType(itemID, hexCode, nil)
		if want == nil {
			if ok {
				t.Errorf("ExoticType(%s, %s) = %q, want None", itemID, hexCode, got)
			}
			continue
		}
		if !ok || string(got) != *want {
			t.Errorf("ExoticType(%s, %s) = %q, %v; want %q", itemID, hexCode, got, ok, *want)
		}
	}
	extras := []nbt.Compound{
		{{Key: "dye_item", Value: "DYE"}},
		{{Key: "dye_item", Value: ""}},
		{{Key: "dye_item", Value: 0}},
		{},
	}
	for i, extra := range extras {
		got, ok := table.ExoticType("TEST_HELMET", "123456", extra)
		want := g.ExoticDyeItem[i]
		if (want == nil) == ok || (want != nil && string(got) != *want) {
			t.Errorf("ExoticType with %v = %q, %v; want %v", extra, got, ok, want)
		}
	}
}

// display is how the auction tracker shows a match: f"{k}: {round(v, 2)}".
func display(match Match) string {
	return match.Name + ": " + format.PyFloat(format.PyRound(match.Distance, 2))
}

func TestGoldenTop5(t *testing.T) {
	g := mustGolden(t)
	var logs bytes.Buffer
	table := goldenTable(t, &logs)
	inexact := 0
	for key, want := range g.Top5 {
		armor, color, _ := strings.Cut(key, "|")
		got, err := table.Top5Hex(types.ArmorType(armor), color)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != len(want) {
			t.Errorf("%s: %d matches, want %d", key, len(got), len(want))
			continue
		}
		for i, entry := range want {
			if got[i].Name != entry[0] || display(got[i]) != entry[2] {
				t.Errorf("%s[%d] = %q, want %q", key, i, display(got[i]), entry[2])
			}
			if got[i].Distance != pyHex(t, entry[1]) {
				inexact++
			}
		}
	}
	// Labs differ from Python in the last bits for about 0.1% of colors.
	if inexact > len(g.Top5) {
		t.Errorf("%d distances differ from Python in the last bits", inexact)
	}
	t.Logf("%d of %d top-5 searches; %d distances not bit-exact", len(g.Top5), len(g.Top5), inexact)
}

func TestGoldenClosestPieces(t *testing.T) {
	g := mustGolden(t)
	var logs bytes.Buffer
	table := goldenTable(t, &logs)
	for key, want := range g.Closest {
		armor, color, _ := strings.Cut(key, "|")
		lab, err := HexToLab(color)
		if err != nil {
			t.Fatal(err)
		}
		got, err := table.ClosestPieces(types.ArmorType(armor), lab)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != len(want) {
			t.Errorf("%s: %d matches, want %d", key, len(got), len(want))
			continue
		}
		for i, entry := range want {
			distance := pyHex(t, entry[1])
			if got[i].Name != entry[0] || math.Abs(got[i].Distance-distance) > 1e-9 {
				t.Errorf("%s[%d] = %s %v, want %s %v", key, i, got[i].Name, got[i].Distance, entry[0], distance)
			}
		}
	}
}

func TestGoldenLabs(t *testing.T) {
	g := mustGolden(t)
	inexact := 0
	for key, want := range g.Labs {
		color, _ := strconv.Atoi(key)
		got := IntToLab(color)
		exact := true
		for i := range 3 {
			expected := pyHex(t, want[i])
			if got[i] != expected {
				exact = false
				if math.Abs(got[i]-expected) > 1e-12*max(1, math.Abs(expected)) {
					t.Errorf("IntToLab(%06X)[%d] = %v, want %v", color, i, got[i], expected)
				}
			}
		}
		if !exact {
			inexact++
		}
	}
	// glibc's pow is off by one unit in the last place for about 0.08% of
	// inputs, where Go's result is the correctly rounded one.
	if inexact*200 > len(g.Labs) {
		t.Errorf("%d of %d Labs are not bit-exact", inexact, len(g.Labs))
	}
	t.Logf("%d of %d Labs not bit-exact", inexact, len(g.Labs))
}

func TestGoldenDistances(t *testing.T) {
	g := mustGolden(t)
	for i, pair := range g.Pairs {
		var first, second [3]string
		var cie, e2000 string
		_ = json.Unmarshal(pair[0], &first)
		_ = json.Unmarshal(pair[1], &second)
		_ = json.Unmarshal(pair[2], &cie)
		_ = json.Unmarshal(pair[3], &e2000)
		var a, b Lab
		for j := range 3 {
			a[j], b[j] = pyHex(t, first[j]), pyHex(t, second[j])
		}
		if got, want := CompareDeltaCIE(a, b), pyHex(t, cie); got != want {
			t.Errorf("pair %d: CompareDeltaCIE = %v, want %v", i, got, want)
		}
		// atan2, cos, and exp differ from the C library in the last bits.
		if got, want := CompareDeltaE2000(a, b), pyHex(t, e2000); math.Abs(got-want) > 1e-9 {
			t.Errorf("pair %d: CompareDeltaE2000 = %v, want %v", i, got, want)
		}
	}
}

func TestGoldenHexInputs(t *testing.T) {
	g := mustGolden(t)
	for text, raw := range g.HexInputs {
		var want []string
		if err := json.Unmarshal(raw, &want); err != nil {
			t.Fatal(err)
		}
		got, err := HexToLab(text)
		if want[0] == "error" {
			if err == nil || err.Error() != want[1] {
				t.Errorf("HexToLab(%q) error = %v, want %q", text, err, want[1])
			}
			continue
		}
		if err != nil {
			t.Errorf("HexToLab(%q) error = %v", text, err)
			continue
		}
		for i := range 3 {
			if expected := pyHex(t, want[i]); got[i] != expected {
				t.Errorf("HexToLab(%q)[%d] = %v, want %v", text, i, got[i], expected)
			}
		}
	}
}
