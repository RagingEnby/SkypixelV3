package auctionhouse

import (
	"context"
	"testing"

	"github.com/bwmarrin/discordgo"
	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/RagingEnby/SkypixelV3/internal/colors"
	"github.com/RagingEnby/SkypixelV3/internal/nbt"
)

func TestFormatSeymourMatches(t *testing.T) {
	matches := []colors.Match{
		{Name: "Bleached", RGB: [3]int{160, 101, 64}, Distance: 1.234},
		{Name: "Pure White", RGB: [3]int{255, 255, 255}},
		{Name: "Pure Black"},
		{Name: "Great Spook #1B001F", RGB: [3]int{27, 0, 31}},
	}
	want := "```ansi\n" +
		"\x1b[38;2;160;101;64mBleached\x1b[0m: 1.23\n" +
		"\x1b[38;2;255;255;255mPure White\x1b[0m: 0.0\n" +
		"\x1b[48;2;240;240;240m\x1b[38;2;0;0;0mPure Black\x1b[0m: 0.0\n" +
		"\x1b[48;2;240;240;240m\x1b[38;2;27;0;31mGreat Spook #1B001F\x1b[0m: 0.0```"
	if got := formatSeymourMatches(matches); got != want {
		t.Errorf("formatSeymourMatches = %q, want %q", got, want)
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
