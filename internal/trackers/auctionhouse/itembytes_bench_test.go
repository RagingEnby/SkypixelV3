package auctionhouse

import (
	"encoding/json"
	"testing"

	"github.com/RagingEnby/SkypixelV3/internal/nbt"
)

// benchItemBytes returns the item_bytes of every auction on the bench page.
func benchItemBytes(tb testing.TB) []string {
	tb.Helper()
	var page struct {
		Auctions []struct {
			ItemBytes string `json:"item_bytes"`
		} `json:"auctions"`
	}
	if err := json.Unmarshal(benchPage(benchSize, benchUpdated), &page); err != nil {
		tb.Fatal(err)
	}
	blobs := make([]string, len(page.Auctions))
	for i, auction := range page.Auctions {
		blobs[i] = auction.ItemBytes
	}
	return blobs
}

// BenchmarkDecodeItemBytes times nbt.DecodeSingle on one auction's
// item_bytes, cycling through the 1000 auctions of the bench page.
// docs/go-rewrite/swarm/bench/bench_nbt.py times the same blobs in Python.
func BenchmarkDecodeItemBytes(b *testing.B) {
	blobs := benchItemBytes(b)
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		if _, err := nbt.DecodeSingle(blobs[i]); err != nil {
			b.Fatal(err)
		}
		i++
		if i == len(blobs) {
			i = 0
		}
	}
}
