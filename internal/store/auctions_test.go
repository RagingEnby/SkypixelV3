package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
)

// A database from the Python bot, or from before auction bids were followed,
// gets the auction tables when it is opened. The schema version stays, so
// the Python bot can still open the file.
func TestOpenAddsTheAuctionTablesToAnOlderDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "skypixel.db")
	conn, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(Schema + fmt.Sprintf("PRAGMA user_version = %d", SchemaVersion)); err != nil {
		t.Fatal(err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for range 2 {
		db, _ := openDB(t, path, "")
		alert := Alert{ChannelID: 1, Auction: &AuctionBid{AuctionID: "a", Bid: 5, EndsAt: 10}}
		if err := db.Commit(ctx, "auctions", map[string]int{}, []Alert{alert}); err != nil {
			t.Fatal(err)
		}
		followed, err := db.FollowedAuctions(ctx, 10)
		if err != nil || len(followed) != 1 {
			t.Fatalf("followed auctions = %v, %v", followed, err)
		}
		if version, err := userVersion(ctx, db.sql); err != nil || version != SchemaVersion {
			t.Fatalf("schema version = %d, %v", version, err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
