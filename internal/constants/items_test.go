package constants

import (
	"encoding/json"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/RagingEnby/SkypixelV3/internal/types"
)

// golden holds the Python values written by testdata/gen_golden.py.
type golden struct {
	ExoticAuctionsThreads map[types.ExoticType]int64 `json:"exotic_auctions_threads"`
	Templates             map[string]string          `json:"templates"`
	PatreonURL            string                     `json:"patreon_url"`
	ColorCodes            map[string]int             `json:"color_codes"`
	DefaultEmbedColor     int                        `json:"default_embed_color"`
	RarityColors          map[string]int             `json:"rarity_colors"`
	RankColors            map[string]int             `json:"rank_colors"`
	MinecraftDyes         map[int]types.Dye          `json:"minecraft_dyes"`
	SeymourIDs            map[string]types.ArmorType `json:"seymour_ids"`
	FairyIDs              map[string]types.ArmorType `json:"fairy_ids"`
	CrystalIDs            []string                   `json:"crystal_ids"`
	SpookIDs              []string                   `json:"spook_ids"`
	AdminOriginTags       []string                   `json:"admin_origin_tags"`
	OGReforges            []string                   `json:"og_reforges"`
}

func keys(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for key, ok := range set {
		if ok {
			out = append(out, key)
		}
	}
	sort.Strings(out)
	return out
}

func TestConstantsMatchPython(t *testing.T) {
	data, err := os.ReadFile("testdata/golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var want golden
	if err := json.Unmarshal(data, &want); err != nil {
		t.Fatal(err)
	}
	templates := map[string]string{
		"ItemImage": ItemImage, "LeatherImage": LeatherImage, "MCHeadImage": MCHeadImage,
		"MCTextImage": MCTextImage, "AuctionURL": AuctionURL, "StatsURL": StatsURL,
	}
	// Go uses the RagingEnbyAPI item render. Python used SkyCrypt's.
	want.Templates["ItemImage"] = "https://api.ragingenby.dev/render/skyblock/{}.webp"
	for name, python := range want.Templates {
		if got := strings.ReplaceAll(templates[name], "%s", "{}"); got != python {
			t.Errorf("%s = %q, Python has %q", name, templates[name], python)
		}
	}
	checks := []struct {
		name      string
		got, want any
	}{
		{"ExoticAuctionsThreads", ExoticAuctionsThreads, want.ExoticAuctionsThreads},
		{"PatreonURL", PatreonURL, want.PatreonURL},
		{"ColorCodes", ColorCodes, want.ColorCodes},
		{"DefaultEmbedColor", DefaultEmbedColor, want.DefaultEmbedColor},
		{"RarityColors", RarityColors, want.RarityColors},
		{"RankColors", RankColors, want.RankColors},
		{"MinecraftDyes", MinecraftDyes, want.MinecraftDyes},
		{"SeymourIDs", SeymourIDs, want.SeymourIDs},
		{"FairyIDs", FairyIDs, want.FairyIDs},
		{"CrystalIDs", keys(CrystalIDs), want.CrystalIDs},
		{"SpookIDs", keys(SpookIDs), want.SpookIDs},
		{"AdminOriginTags", keys(AdminOriginTags), want.AdminOriginTags},
		{"OGReforges", keys(OGReforges), want.OGReforges},
	}
	for _, check := range checks {
		if !reflect.DeepEqual(check.got, check.want) {
			t.Errorf("%s = %v, Python has %v", check.name, check.got, check.want)
		}
	}
	for code, color := range ColorCodes {
		if got, ok := ColorCode(code[0]); len(code) != 1 || !ok || got != color {
			t.Errorf("ColorCode(%q) = %d, %v", code, got, ok)
		}
	}
	if _, ok := ColorCode('z'); ok {
		t.Error("ColorCode('z') has a color")
	}
}
