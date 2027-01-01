package auctionhouse

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/RagingEnby/SkypixelV3/internal/nbt"
	"github.com/RagingEnby/SkypixelV3/internal/store"
)

// The snapshot times of the bid tests, a minute apart as the API makes them.
const (
	bidSnapshot1 int64 = 1_798_000_000_000
	bidSnapshot2 int64 = bidSnapshot1 + 60_000
	bidSnapshot3 int64 = bidSnapshot2 + 60_000
)

// listed is one auction on a bid test page.
type listed struct {
	id      string
	bid     int64
	updated int64
	bin     bool
}

// bidPage returns page JSON parsed as the HTTP source does. The auctions
// started long ago, so they alert nobody.
func bidPage(t *testing.T, snapshot int64, total int, auctions ...listed) *Page {
	t.Helper()
	var records []string
	for _, a := range auctions {
		records = append(records, fmt.Sprintf(
			`{"uuid":%q,"start":1000,"end":%d,"last_updated":%d,"bin":%v,"highest_bid_amount":%d,"item_bytes":"","bids":[{"amount":1}]}`,
			a.id, snapshot+3_600_000, a.updated, a.bin, a.bid))
	}
	return parsedPage(t, fmt.Sprintf(`{"lastUpdated":%d,"totalPages":%d,"auctions":[%s]}`, snapshot, total, strings.Join(records, ",")))
}

func endedPage(t *testing.T, snapshot int64, records ...string) *Page {
	t.Helper()
	return parsedPage(t, fmt.Sprintf(`{"lastUpdated":%d,"auctions":[%s]}`, snapshot, strings.Join(records, ",")))
}

// newBidFixture returns a tracker whose last scan was snapshot 1 and whose
// clock is a second after snapshot 2, following the given auctions. Each has
// a posted message that shows no bid.
func newBidFixture(t *testing.T, ids ...string) *fixture {
	t.Helper()
	f := newFixture(t, fixtureOptions{now: float64(bidSnapshot2)/1000 + 1})
	f.setCursors(bidSnapshot1, bidSnapshot1)
	f.follow(t, ids...)
	return f
}

func (f *fixture) follow(t *testing.T, ids ...string) {
	t.Helper()
	ctx := context.Background()
	for _, id := range ids {
		alert := store.Alert{ChannelID: 1, Auction: &store.AuctionBid{AuctionID: id, EndsAt: bidSnapshot3 + 3_600_000}}
		if err := f.db.Commit(ctx, "test", map[string]string{}, []store.Alert{alert}); err != nil {
			t.Fatal(err)
		}
	}
	due, err := f.db.DueAlerts(ctx, math.Inf(1))
	if err != nil {
		t.Fatal(err)
	}
	for _, alert := range due {
		message := store.AuctionMessage{MessageID: alert.ID, ChannelID: 1, AuctionID: alert.Auction.AuctionID}
		if err := f.db.MarkAuctionSent(ctx, alert.ID, 1, message); err != nil {
			t.Fatal(err)
		}
	}
}

// newBids returns the bids that posted messages do not show yet, in the
// order the auctions were followed.
func (f *fixture) newBids(t *testing.T) []int64 {
	t.Helper()
	edits, err := f.db.DueBidEdits(context.Background(), math.Inf(1))
	if err != nil {
		t.Fatal(err)
	}
	var bids []int64
	for _, edit := range edits {
		bids = append(bids, edit.Bid)
	}
	return bids
}

func (f *fixture) poll(t *testing.T) time.Duration {
	t.Helper()
	delay, err := f.tracker.Poll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return delay
}

func TestAuctionAlertsShowAndFollowTheBid(t *testing.T) {
	item := nbt.Compound{{Key: "tag", Value: nbt.Compound{{Key: "ExtraAttributes", Value: nbt.Compound{
		{Key: "id", Value: "TEST_MEMENTO"}, {Key: "uuid", Value: "item"}, {Key: "edition", Value: 5},
	}}}}}
	for _, c := range []struct {
		name, fields string
		want         []string
		followed     *store.AuctionBid
	}{
		{"no bids", `"bin":false,"highest_bid_amount":0`, []string{"Starting Bid=1.5M", "Current Bid=No bids", "Auction End=<t:2:R>"}, &store.AuctionBid{AuctionID: "a", EndsAt: 2000}},
		{"bids", `"bin":false,"highest_bid_amount":46123456,"bids":[{"amount":5,"bidder":"low","timestamp":1},{"amount":46123456,"bidder":"top","timestamp":1700999}]`, []string{"Starting Bid=1.5M", "Current Bid=46.12M\n-# by Some\\_Name\n-# <t:1700:R>", "Auction End=<t:2:R>"}, &store.AuctionBid{AuctionID: "a", Bid: 46123456, Bidder: "top", BidAt: 1700999, EndsAt: 2000}},
		{"bin", `"bin":true,"highest_bid_amount":0`, []string{"Price=1.5M", "Edition=#5"}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t, fixtureOptions{})
			f.players.name = "Some_Name"
			record := mustJSON(t, `{"uuid":"a","item_name":"Memento","auctioneer":"seller","starting_bid":1500000,"end":2000,`+c.fields+`}`)
			alerts, err := f.tracker.onAuction(context.Background(), record.(bson.D), item, true)
			if err != nil || len(alerts) != 1 {
				t.Fatalf("alerts = %v, %v", alerts, err)
			}
			var got []string
			for _, field := range alerts[0].Embeds[0].Fields[:len(c.want)] {
				got = append(got, field.Name+"="+field.Value)
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("fields = %q, want %q", got, c.want)
			}
			if auction := alerts[0].Auction; (auction == nil) != (c.followed == nil) || auction != nil && *auction != *c.followed {
				t.Errorf("followed auction = %v, want %v", auction, c.followed)
			}
		})
	}
}

func TestPollSavesNewBidsFromTheScannedPage(t *testing.T) {
	f := newBidFixture(t, "a", "b", "other")
	// The page reaches back past the last check, so no other page is read.
	f.tracker.bidsChecked = bidSnapshot1
	f.source.addActive(0, response{page: bidPage(t, bidSnapshot2, 40,
		listed{id: "a", bid: 5000, updated: bidSnapshot1 + 30_000},
		listed{id: "stranger", bid: 9000, updated: bidSnapshot1 + 20_000},
		listed{id: "b", bid: 7000, updated: bidSnapshot1 + 10_000},
		listed{id: "old", bid: 1, updated: bidSnapshot1 - 1},
	)})
	f.source.ended = []response{{page: endedPage(t, bidSnapshot2)}}
	if delay := f.poll(t); delay != 59*time.Second {
		t.Errorf("delay = %v, want 59s", delay)
	}
	if got := f.newBids(t); !slices.Equal(got, []int64{5000, 7000}) {
		t.Errorf("new bids = %v", got)
	}
	if calls := f.source.calls(); !slices.Equal(calls, []int{0}) {
		t.Errorf("read pages %v, want only page 0", calls)
	}
	if want := bidSnapshot2 - bidOverlap.Milliseconds(); f.tracker.bidsChecked != want {
		t.Errorf("bidsChecked = %d, want %d", f.tracker.bidsChecked, want)
	}
}

func TestBidCheckReadsDeeperPagesUntilOldUpdates(t *testing.T) {
	f := newBidFixture(t, "a", "b", "quiet")
	f.tracker.bidsChecked = bidSnapshot1
	// The scan stops at page 0 because its auctions started long ago, but all
	// of them changed since the last check.
	f.source.addActive(0, response{page: bidPage(t, bidSnapshot2, 40, listed{id: "x", bid: 1, updated: bidSnapshot1 + 50_000})})
	f.source.addActive(1, response{page: bidPage(t, bidSnapshot2, 40, listed{id: "a", bid: 100, updated: bidSnapshot1 + 40_000})})
	f.source.addActive(2, response{page: bidPage(t, bidSnapshot2, 40, listed{id: "b", bid: 200, updated: bidSnapshot1 + 30_000})})
	f.source.addActive(3, response{page: bidPage(t, bidSnapshot2, 40, listed{id: "quiet", bid: 300, updated: bidSnapshot1 - 1})})
	f.source.ended = []response{{page: endedPage(t, bidSnapshot2)}}
	f.poll(t)
	if got := f.newBids(t); !slices.Equal(got, []int64{100, 200}) {
		t.Errorf("new bids = %v", got)
	}
	if calls := f.source.calls(); !slices.Equal(calls, []int{0, 1, 2, 3}) {
		t.Errorf("read pages %v, want 0 to 3", calls)
	}
}

func TestFirstBidCheckStopsAtTheLastFollowedAuction(t *testing.T) {
	f := newBidFixture(t, "a", "b")
	f.source.addActive(0, response{page: bidPage(t, bidSnapshot2, 40, listed{id: "a", bid: 100, updated: bidSnapshot1 - 1})})
	// The bid came in while the bot was down.
	f.source.addActive(1, response{page: bidPage(t, bidSnapshot2, 40, listed{id: "b", bid: 200, updated: bidSnapshot1 - 7_200_000})})
	f.source.ended = []response{{page: endedPage(t, bidSnapshot2)}}
	f.poll(t)
	if got := f.newBids(t); !slices.Equal(got, []int64{100, 200}) {
		t.Errorf("new bids = %v", got)
	}
	if calls := f.source.calls(); !slices.Equal(calls, []int{0, 1}) {
		t.Errorf("read pages %v, want 0 and 1", calls)
	}
}

func TestNoFollowedAuctionReadsNoExtraPages(t *testing.T) {
	f := newBidFixture(t)
	f.source.addActive(0, response{page: bidPage(t, bidSnapshot2, 40, listed{id: "x", bid: 1, updated: bidSnapshot1 + 1})})
	f.source.ended = []response{{page: endedPage(t, bidSnapshot2)}}
	f.poll(t)
	if calls := f.source.calls(); !slices.Equal(calls, []int{0}) || f.tracker.sweep != nil {
		t.Errorf("read pages %v, sweep %v", calls, f.tracker.sweep)
	}
}

func TestFinalPriceOfAnEndedAuctionIsSaved(t *testing.T) {
	f := newBidFixture(t, "a", "bin", "late")
	f.source.addActive(0, response{page: bidPage(t, bidSnapshot1, 1)})
	at := bidSnapshot1 + 1
	f.source.ended = []response{{page: endedPage(t, bidSnapshot2,
		fmt.Sprintf(`{"auction_id":"a","timestamp":%d,"price":8000,"buyer":"winner","bin":false,"item_bytes":""}`, at),
		fmt.Sprintf(`{"auction_id":"bin","timestamp":%d,"price":9000,"bin":true,"item_bytes":""}`, at),
		// This sale was missing from the snapshot before.
		fmt.Sprintf(`{"auction_id":"late","timestamp":%d,"price":7000,"bin":false,"item_bytes":""}`, bidSnapshot1-5000),
	)}}
	f.poll(t)
	edits, err := f.db.DueBidEdits(context.Background(), math.Inf(1))
	if err != nil || len(edits) == 0 || edits[0].Bidder != "winner" || edits[0].BidAt != at {
		t.Errorf("edits = %+v, %v", edits, err)
	}
	if got := f.newBids(t); !slices.Equal(got, []int64{8000, 7000}) {
		t.Errorf("new bids = %v", got)
	}
}

func TestShutdownDuringAnUploadKeepsTheFinalBid(t *testing.T) {
	f := newBidFixture(t, "a")
	f.source.addActive(0, response{page: bidPage(t, bidSnapshot1, 1)})
	f.source.ended = []response{{page: endedPage(t, bidSnapshot2,
		fmt.Sprintf(`{"auction_id":"a","timestamp":%d,"price":8000,"bin":false,"item_bytes":""}`, bidSnapshot1+1))}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.ended.onFlush = cancel
	f.ended.flushErr = context.Canceled
	if _, err := f.tracker.Poll(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Poll() error = %v", err)
	}
	if got := f.newBids(t); !slices.Equal(got, []int64{8000}) {
		t.Errorf("new bids = %v", got)
	}
}

func TestEndedAuctionDoesNotMakeTheFirstCheckReadEveryPage(t *testing.T) {
	f := newBidFixture(t, "a")
	alert := store.Alert{ChannelID: 1, Auction: &store.AuctionBid{AuctionID: "over", EndsAt: bidSnapshot2 - endOverlap.Milliseconds() - 1}}
	if err := f.db.Commit(context.Background(), "test", map[string]string{}, []store.Alert{alert}); err != nil {
		t.Fatal(err)
	}
	f.source.addActive(0, response{page: bidPage(t, bidSnapshot2, 40, listed{id: "a", bid: 100, updated: bidSnapshot1 + 1})})
	f.source.ended = []response{{page: endedPage(t, bidSnapshot2)}}
	f.poll(t)
	if calls := f.source.calls(); !slices.Equal(calls, []int{0}) {
		t.Errorf("read pages %v, want only page 0", calls)
	}
}

func TestFailedFinalBidSaveDoesNotHoldBackTheScanAndIsRetried(t *testing.T) {
	f := newBidFixture(t, "a")
	f.tracker.finals = []store.AuctionBid{{AuctionID: "a", Bid: 8000}}
	good := f.tracker.db
	broken, err := store.Open(context.Background(), t.TempDir()+"/broken.db", "", quiet)
	if err != nil {
		t.Fatal(err)
	}
	if err := broken.Close(); err != nil {
		t.Fatal(err)
	}
	f.tracker.db = broken
	f.source.addActive(0, response{page: bidPage(t, bidSnapshot1, 1)}, response{page: bidPage(t, bidSnapshot1, 1)})
	f.source.ended = []response{{page: endedPage(t, bidSnapshot2)}, {page: endedPage(t, bidSnapshot2)}}
	f.poll(t)
	if _, ended := f.tracker.Cursors(); ended != bidSnapshot2 {
		t.Errorf("ended cursor = %d, want %d", ended, bidSnapshot2)
	}
	f.tracker.db = good
	f.poll(t)
	if got := f.newBids(t); !slices.Equal(got, []int64{8000}) {
		t.Errorf("new bids = %v", got)
	}
}

func TestBidCheckStopsBeforeTheNextScanAndResumes(t *testing.T) {
	f := newBidFixture(t, "a", "b")
	// Snapshot 3 is due 1.2 seconds from now, which leaves the check 0.2.
	f.clock.set(float64(bidSnapshot2)/1000 + 58.8)
	f.source.addActive(0, response{page: bidPage(t, bidSnapshot2, 3, listed{id: "a", bid: 100, updated: bidSnapshot1 + 1})})
	f.source.addActive(1, response{wait: make(chan struct{})})
	f.source.ended = []response{{page: endedPage(t, bidSnapshot2)}}
	started := time.Now()
	f.poll(t)
	if took := time.Since(started); took > 900*time.Millisecond {
		t.Errorf("the poll took %v, past the next scan", took)
	}
	if got := f.newBids(t); !slices.Equal(got, []int64{100}) {
		t.Errorf("bids after the first poll = %v", got)
	}
	if f.tracker.bidsChecked != 0 || f.tracker.sweep == nil {
		t.Fatalf("an unfinished check counts as finished: %d, %v", f.tracker.bidsChecked, f.tracker.sweep)
	}
	if lines := f.logs.Messages(slog.LevelWarn); len(lines) != 0 {
		t.Errorf("logged %q", lines)
	}

	// The API is late, so the next poll sees snapshot 2 again and goes on.
	f.clock.set(float64(bidSnapshot2)/1000 + 30)
	f.source.addActive(0, response{page: bidPage(t, bidSnapshot2, 3)})
	f.source.addActive(1, response{page: bidPage(t, bidSnapshot2, 3, listed{id: "b", bid: 200, updated: 5})})
	f.source.ended = []response{{page: endedPage(t, bidSnapshot2)}}
	f.poll(t)
	if got := f.newBids(t); !slices.Equal(got, []int64{100, 200}) {
		t.Errorf("bids after the second poll = %v", got)
	}
}

func TestInterruptedBidCheckLooksAgainInTheNextSnapshot(t *testing.T) {
	f := newBidFixture(t, "a", "b")
	f.source.addActive(0, response{page: bidPage(t, bidSnapshot2, 2, listed{id: "a", bid: 100, updated: bidSnapshot1 + 1})})
	f.source.addActive(1, response{page: bidPage(t, bidSnapshot3, 2)})
	f.source.ended = []response{{page: endedPage(t, bidSnapshot2)}}
	f.poll(t)
	if f.tracker.sweep != nil || f.tracker.bidsChecked != 0 {
		t.Fatalf("sweep = %v, bidsChecked = %d", f.tracker.sweep, f.tracker.bidsChecked)
	}
	f.clock.set(float64(bidSnapshot3)/1000 + 1)
	f.source.addActive(0, response{page: bidPage(t, bidSnapshot3, 2, listed{id: "a", bid: 100, updated: bidSnapshot1 + 1})})
	f.source.addActive(1, response{page: bidPage(t, bidSnapshot3, 2, listed{id: "b", bid: 200, updated: 5})})
	f.source.ended = []response{{page: endedPage(t, bidSnapshot3)}}
	f.poll(t)
	if got := f.newBids(t); !slices.Equal(got, []int64{100, 200}) {
		t.Errorf("new bids = %v", got)
	}
}

func TestBidCheckFailureDoesNotFailThePoll(t *testing.T) {
	f := newBidFixture(t, "a", "b")
	f.source.addActive(0, response{page: bidPage(t, bidSnapshot2, 2, listed{id: "a", bid: 100, updated: bidSnapshot1 + 1})})
	f.source.addActive(1, response{err: errors.New("page failed")})
	f.source.ended = []response{{page: endedPage(t, bidSnapshot2)}}
	if delay := f.poll(t); delay != 59*time.Second {
		t.Errorf("delay = %v, want 59s", delay)
	}
	if lines := f.logs.Messages(slog.LevelWarn); !slices.Equal(lines, []string{"Cannot check auctions for new bids."}) {
		t.Errorf("logged %q", lines)
	}
	if active, _ := f.tracker.Cursors(); active != bidSnapshot2 {
		t.Errorf("active cursor = %d", active)
	}
}

func TestScanErrorStillSavesTheBidsAlreadyRead(t *testing.T) {
	f := newBidFixture(t, "a", "b")
	f.source.addActive(0, response{page: bidPage(t, bidSnapshot2, 2, listed{id: "a", bid: 100, updated: bidSnapshot1 + 1})})
	failure := errors.New("ended failed")
	f.source.ended = []response{{err: failure}}
	if _, err := f.tracker.Poll(context.Background()); !errors.Is(err, failure) {
		t.Fatalf("Poll() error = %v", err)
	}
	if got := f.newBids(t); !slices.Equal(got, []int64{100}) {
		t.Errorf("new bids = %v", got)
	}
	if calls := f.source.calls(); !slices.Equal(calls, []int{0}) {
		t.Errorf("read pages %v after an error, want only page 0", calls)
	}
}
