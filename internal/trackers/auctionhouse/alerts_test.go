package auctionhouse

import (
	"bytes"
	"context"
	"errors"
	"image/png"
	"slices"
	"testing"

	"github.com/bwmarrin/discordgo"
	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/RagingEnby/SkypixelV3/internal/colors"
	"github.com/RagingEnby/SkypixelV3/internal/constants"
	"github.com/RagingEnby/SkypixelV3/internal/mongostore"
	"github.com/RagingEnby/SkypixelV3/internal/nbt"
)

func TestSeymourGraphic(t *testing.T) {
	matches := []colors.Match{{Name: "Canopy Shirt", RGB: [3]int{0, 102, 51}, Distance: 10.52}, {Name: "Kuudra Follower Chestplate", RGB: [3]int{53, 83, 10}, Distance: 18.59}, {Name: "Squash Chestplate", RGB: [3]int{3, 67, 14}, Distance: 18.89}}
	for n, h := range []int{94, 94, 124, 183} {
		data, err := renderSeymour("chestplate", "396F3F", matches[:n])
		if err != nil {
			t.Fatal(err)
		}
		img, err := png.Decode(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		if img.Bounds().Dx() != 1260 || img.Bounds().Dy() != h*3 {
			t.Fatal(img.Bounds())
		}
		if _, _, _, alpha := img.At(0, 0).RGBA(); alpha != 0 {
			t.Error("background should be transparent")
		}
		if _, _, _, alpha := img.At(354, 60).RGBA(); alpha == 0 {
			t.Error("missing divider")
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

func TestSeymourTwinAlert(t *testing.T) {
	const owner = "fa70bc4530b94f2983b027f65286f827"
	piece := mongostore.SeymourPiece{
		UUID: "7db0140c-2fde-4473-bc33-1a745f792724", ItemID: "SATIN_TROUSERS", OwnerUUID: owner,
		Since: 1690306063200, LastSeen: 1690332931800,
	}
	for _, tc := range []struct {
		name  string
		twins []mongostore.SeymourPiece
		err   error
		// extra is how many embeds follow the auction embed.
		extra int
	}{
		{name: "no twin"},
		{name: "failed lookup", err: errors.New("database down")},
		{name: "one twin", twins: []mongostore.SeymourPiece{piece}, extra: 1},
		{name: "more twins than a message holds", twins: slices.Repeat([]mongostore.SeymourPiece{piece}, 12), extra: 9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, fixtureOptions{})
			f.players.name = "Inferno_Meow"
			f.tracker.twins = func(_ context.Context, uuid, code string) ([]mongostore.SeymourPiece, error) {
				if uuid != "item-uuid" || code != "34F5AE" {
					t.Errorf("looked up %s %s", uuid, code)
				}
				return tc.twins, tc.err
			}
			auction := bson.D{
				{Key: "uuid", Value: "auction"}, {Key: "item_name", Value: "Oxford Shoes"}, {Key: "auctioneer", Value: "seller"},
				{Key: "bin", Value: true}, {Key: "starting_bid", Value: 600_000},
			}
			item := nbt.Compound{{Key: "tag", Value: nbt.Compound{
				{Key: "display", Value: nbt.Compound{{Key: "color", Value: 0x34F5AE}}},
				{Key: "ExtraAttributes", Value: nbt.Compound{{Key: "id", Value: "OXFORD_SHOES"}, {Key: "uuid", Value: "item-uuid"}}},
			}}}
			alerts, err := f.tracker.onAuction(t.Context(), auction, item, true)
			if err != nil {
				t.Fatal(err)
			}
			if len(alerts) != 1 || len(alerts[0].ImagePNG) == 0 || len(alerts[0].Embeds) != tc.extra+1 {
				t.Fatalf("got %+v", alerts)
			}
			got := alerts[0]
			if tc.extra == 0 {
				if got.Content != nil {
					t.Errorf("pinged %q without a twin", *got.Content)
				}
				return
			}
			want := twinPing(constants.SeymourTwinRole)
			if (got.Content == nil) != (want == nil) || want != nil && *got.Content != *want {
				t.Errorf("content = %v, want %v", got.Content, want)
			}
			record := got.Embeds[1]
			if record.Title != "Seymour Twin · Satin Trousers" || record.Color != 0x34F5AE ||
				record.Footer.Text != "Item ID · "+piece.UUID ||
				record.Thumbnail.URL != "https://api.ragingenby.dev/render/leather/leggings/34F5AE.png" ||
				record.Description != "Last known owner [Inferno\\_Meow](https://sky.shiiyu.moe/stats/"+owner+")\nRecorded since Jul 25, 2023\nLast seen **Jul 26, 2023**" {
				t.Errorf("record = %+v", record)
			}
		})
	}
}

func TestTwinPing(t *testing.T) {
	if got := twinPing(0); got != nil {
		t.Errorf("no role gave %q", *got)
	}
	if got := twinPing(123); got == nil || *got != "<@&123>" {
		t.Errorf("got %v", got)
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
