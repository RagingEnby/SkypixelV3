package auctionhouse

import (
	"errors"
	"testing"
)

func TestFailedUploadSaveKeepsBothCursors(t *testing.T) {
	f := newFixture(t, fixtureOptions{now: 1000})
	f.setCursors(900000, 900000)
	f.source.addActive(0, response{page: parsedPage(t, `{"lastUpdated":960000,"auctions":[{"start":930000,"uuid":"a","item_bytes":"x"}]}`)})
	f.source.ended = []response{{page: parsedPage(t, `{"lastUpdated":960000,"auctions":[{"timestamp":930000,"auction_id":"b","item_bytes":"y"}]}`)}}
	f.active.saveErr = errors.New("disk full")
	f.ended.saveErr = f.active.saveErr
	if _, err := f.tracker.Poll(t.Context()); !errors.Is(err, f.active.saveErr) {
		t.Fatalf("got %v, want the storage failure", err)
	}
	restart := newFixture(t, fixtureOptions{db: f.db, now: 1001})
	if a, b := restart.tracker.Cursors(); a != 900000 || b != 900000 {
		t.Fatalf("advanced cursors despite the failed save: %d %d", a, b)
	}
}
