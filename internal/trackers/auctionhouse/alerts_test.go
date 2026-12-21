package auctionhouse

import (
	"context"
	"slices"
	"testing"

	"github.com/bwmarrin/discordgo"
	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/RagingEnby/SkypixelV3/internal/colors"
	"github.com/RagingEnby/SkypixelV3/internal/nbt"
)

func TestFormatSeymourMatches(t *testing.T) {
	matches := []colors.Match{
		{Name: "Café Noir", Distance: 1.999},
		{Name: "Black", Distance: 2},
		{Name: "White", RGB: [3]int{255, 255, 255}, Distance: 4.999},
		{Name: "White", RGB: [3]int{255, 255, 255}, Distance: 5},
		{Name: "White", RGB: [3]int{255, 255, 255}, Distance: 9.999},
		{Name: "White", RGB: [3]int{255, 255, 255}, Distance: 10},
		{Name: "White", RGB: [3]int{255, 255, 255}, Distance: 20},
	}
	want := "```ansi\n" +
		"\x1b[38;2;148;155;164mMatch       Dist\x1b[0m\n" +
		"\x1b[38;2;109;111;120m────────────────\x1b[0m\n" +
		"\x1b[48;2;240;240;240m\x1b[38;2;0;0;0mCafé Noir\x1b[0m   \x1b[38;2;255;85;255m2.00\x1b[0m\n" +
		"\x1b[48;2;240;240;240m\x1b[38;2;0;0;0mBlack\x1b[0m       \x1b[38;2;255;170;0m2.00\x1b[0m\n" +
		"\x1b[38;2;255;255;255mWhite\x1b[0m       \x1b[38;2;255;170;0m5.00\x1b[0m\n" +
		"\x1b[38;2;255;255;255mWhite\x1b[0m       \x1b[38;2;255;255;255m5.00\x1b[0m\n" +
		"\x1b[38;2;255;255;255mWhite\x1b[0m      \x1b[38;2;255;255;255m10.00\x1b[0m\n" +
		"\x1b[38;2;255;255;255mWhite\x1b[0m      \x1b[38;2;170;170;170m10.00\x1b[0m\n" +
		"\x1b[38;2;255;255;255mWhite\x1b[0m      \x1b[38;2;170;170;170m20.00\x1b[0m```"
	if got := formatSeymourMatches(matches); got != want {
		t.Errorf("formatSeymourMatches = %q, want %q", got, want)
	}

	for _, empty := range [][]colors.Match{nil, {{Distance: 20.001}}} {
		if got := formatSeymourMatches(selectSeymourMatches(empty)); got != "" {
			t.Errorf("expected no table for %v, got %q", empty, got)
		}
	}
}

func TestCakeSoulPingThresholds(t *testing.T) {
	const (
		redPing     = "<@&1366215277834014721>"
		generalPing = "<@&1366217072346136688>"
	)
	for _, tc := range []struct {
		name   string
		damage int
		price  int
		want   string
	}{
		{"red at red cutoff", 1, 7_500_000, redPing},
		{"red above general cutoff", 1, 4_000_000, redPing},
		{"red at general cutoff", 1, 2_500_000, redPing + " " + generalPing},
		{"non-red at general cutoff", 15, 2_500_000, generalPing},
		{"non-red above general cutoff", 15, 2_500_001, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := &auctionInfo{
				auction: bson.D{{Key: "bin", Value: true}, {Key: "starting_bid", Value: tc.price}},
				item:    nbt.Compound{{Key: "Damage", Value: tc.damage}},
			}
			got, err := describeCakeSoul(context.Background(), nil, &discordgo.MessageEmbed{}, info)
			if err != nil {
				t.Fatal(err)
			}
			if got == nil {
				t.Fatal("missing alert content")
			}
			if *got != tc.want {
				t.Errorf("pings = %q, want %q", *got, tc.want)
			}
		})
	}
}

func TestSelectSeymourMatches(t *testing.T) {
	names := []string{
		"OG Fairy #FFCCE5", "OG Fairy #FF99FF",
		"Fairy #330066", "Fairy #660033",
		"Crystal #1F0030", "Crystal #46085E",
		"Great Spook #000000", "Great Spook #29002E",
		"Fairy Armor", "Pure Black",
	}
	var matches []colors.Match
	for i, name := range names {
		matches = append(matches, colors.Match{Name: name, Distance: float64(i)})
	}
	want := []colors.Match{matches[0], matches[2], matches[4], matches[6], matches[8]}
	if got := selectSeymourMatches(matches); !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	boundary := []colors.Match{{Distance: 20}, {Distance: 20.001}}
	if got := selectSeymourMatches(boundary); !slices.Equal(got, boundary[:1]) {
		t.Fatalf("expected only the match at 20, got %v", got)
	}
}
