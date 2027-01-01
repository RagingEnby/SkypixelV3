package auctionhouse

import (
	"context"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/RagingEnby/SkypixelV3/internal/nbt"
)

// TestPetImagesNameThePetAndItsLevel checks the thumbnail of auctions for
// pets, which all have the item id PET.
func TestPetImagesNameThePetAndItsLevel(t *testing.T) {
	const base string = "https://api.ragingenby.dev/render/skyblock/"
	bat := nbt.Compound{{Key: "type", Value: "BAT"}, {Key: "tier", Value: "LEGENDARY"}}
	cases := []struct {
		name, title, itemID string
		petInfo             any
		want                string
	}{
		{"pet", "[Lvl 57] Bat", "PET", bat, "PET_BAT.webp?lvl=57"},
		{"level over 100", "[Lvl 200] Golden Dragon ✦", "PET",
			nbt.Compound{{Key: "type", Value: "GOLDEN_DRAGON"}}, "PET_GOLDEN_DRAGON.webp?lvl=200"},
		{"color codes", "§7[Lvl 1] §6Bat", "PET", bat, "PET_BAT.webp?lvl=1"},
		{"no level", "Bat", "PET", bat, "PET_BAT.webp"},
		{"no pet info", "[Lvl 57] Bat", "PET", nil, "PET.webp?lvl=57"},
		{"pet info left as text", "Bat", "PET", "{", "PET.webp"},
		{"not a pet", "[Lvl 57] Bat", "TEST_MEMENTO", bat, "TEST_MEMENTO.webp"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			attributes := nbt.Compound{{Key: "id", Value: c.itemID}}
			if c.petInfo != nil {
				attributes = append(attributes, bson.E{Key: "petInfo", Value: c.petInfo})
			}
			item := nbt.Compound{{Key: "tag", Value: nbt.Compound{{Key: "ExtraAttributes", Value: attributes}}}}
			record := bson.D{
				{Key: "uuid", Value: "auction-uuid"},
				{Key: "auctioneer", Value: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
				{Key: "item_name", Value: c.title},
				{Key: "starting_bid", Value: 1000},
				{Key: "bin", Value: true},
				{Key: "tier", Value: "LEGENDARY"},
				{Key: "end", Value: 1700000000000},
			}
			embed, err := newFixture(t, fixtureOptions{}).tracker.makeAuctionEmbed(context.Background(), record, item)
			if err != nil {
				t.Fatal(err)
			}
			if got := embed.Thumbnail.URL; got != base+c.want {
				t.Errorf("image = %s, want %s", got, base+c.want)
			}
		})
	}
}
