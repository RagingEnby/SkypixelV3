package auctionhouse

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/RagingEnby/SkypixelV3/internal/constants"
	"github.com/RagingEnby/SkypixelV3/internal/embeds"
	"github.com/RagingEnby/SkypixelV3/internal/nbt"
	"github.com/RagingEnby/SkypixelV3/internal/store"
	"github.com/RagingEnby/SkypixelV3/internal/types"
)

// The tests in this file port tests/test_auction_scanning.py and the auction
// tests of tests/test_trackers.py and tests/test_notifications.py. Where a
// Python test patched process_auction and counted its calls, the Go test
// counts the documents queued for upload: each processed auction with an
// item queues one.

var ctx = context.Background()

func errorMessages(f *fixture) []string { return f.logs.Messages(slog.LevelError) }

// --- tests/test_auction_scanning.py: PoiAuthorTests ---

func TestFailedRankLookupFallsBackToTheUsername(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.ranks.err = errors.New("HTTP Error 429")
	f.players.name = "Player"
	name, err := f.tracker.poiAuthorName(ctx, strings.Repeat("a", 32))
	if err != nil || name != "Player" {
		t.Fatalf("got %q, %v, want Player", name, err)
	}
}

func TestFailedUsernameLookupFallsBackToTheUUID(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.ranks.err = errors.New("down")
	f.players.err = errors.New("down")
	uuid := strings.Repeat("a", 32)
	name, err := f.tracker.poiAuthorName(ctx, uuid)
	if err != nil || name != uuid {
		t.Fatalf("got %q, %v, want the UUID", name, err)
	}
	if got := f.logs.Messages(slog.LevelWarn); len(got) != 2 {
		t.Errorf("warnings = %q, want two", got)
	}
}

func TestCancelledRankLookupStopsTheAlert(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	f.ranks.err = context.Canceled
	if _, err := f.tracker.poiAuthorName(cancelled, "a"); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want the cancellation", err)
	}
}

// --- tests/test_auction_scanning.py: AuctionScanningTests ---

// recordBuilds replaces the alert builder, as the Python tests patched
// build_alerts, and returns the calls it saw.
type buildCall struct {
	rule string
	info *auctionInfo
}

func recordBuilds(f *fixture, build func(r *rule) ([]store.Alert, error)) *[]buildCall {
	var mu sync.Mutex
	calls := &[]buildCall{}
	f.tracker.build = func(_ context.Context, r *rule, info *auctionInfo) ([]store.Alert, error) {
		mu.Lock()
		*calls = append(*calls, buildCall{rule: r.name, info: info})
		mu.Unlock()
		if build == nil {
			return nil, nil
		}
		return build(r)
	}
	return calls
}

func TestBlackArmorKeepsItsColorThumbnailAndExoticAlert(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	record := bson.D{
		{Key: "uuid", Value: "auction"},
		{Key: "auctioneer", Value: strings.Repeat("a", 32)},
		{Key: "item_name", Value: "Black Helmet"},
		{Key: "starting_bid", Value: 1},
		{Key: "bin", Value: true},
	}
	item := toNBT(mustJSON(t, `{"tag": {"display": {"color": 0}, "ExtraAttributes": {"uuid": "item", "id": "TEST_HELMET"}}}`)).(nbt.Compound)
	calls := recordBuilds(f, nil)
	if _, err := f.tracker.onAuction(ctx, record, item, true); err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 1 || (*calls)[0].rule != "exotic" {
		t.Fatalf("builds = %v, want one exotic alert", *calls)
	}
	info := (*calls)[0].info
	if info.exotic != types.Spook || info.hexCode != "000000" {
		t.Errorf("exotic = %q, hex = %q, want spook 000000", info.exotic, info.hexCode)
	}
	embed, err := f.tracker.makeAuctionEmbed(ctx, record, item)
	if err != nil {
		t.Fatal(err)
	}
	if embed.Color != 0 || !strings.HasSuffix(embed.Thumbnail.URL, "/000000.png") {
		t.Errorf("color = %d, thumbnail = %s", embed.Color, embed.Thumbnail.URL)
	}
}

func TestAccessoryReforgesAcceptBothCategoryFields(t *testing.T) {
	for _, fields := range []string{
		`{"category": "accessories"}`,
		`{"categories": ["accessories"]}`,
		`{"category": "accessories", "categories": []}`,
		`{"category": "armor", "categories": ["accessories"]}`,
	} {
		t.Run(fields, func(t *testing.T) {
			f := newFixture(t, fixtureOptions{})
			record := append(bson.D{
				{Key: "uuid", Value: "auction"},
				{Key: "auctioneer", Value: strings.Repeat("a", 32)},
			}, mustJSON(t, fields).(bson.D)...)
			item := toNBT(mustJSON(t, `{"tag": {"ExtraAttributes": {"uuid": "item", "id": "TEST_HELMET", "modifier": "forceful"}}}`)).(nbt.Compound)
			calls := recordBuilds(f, nil)
			if _, err := f.tracker.onAuction(ctx, record, item, true); err != nil {
				t.Fatal(err)
			}
			var fired []string
			for _, call := range *calls {
				fired = append(fired, call.rule)
			}
			if slices.Contains(fired, "og_reforge") {
				t.Errorf("og_reforge fired for an accessory: %v", fired)
			}
			index := slices.Index(fired, "semi_og_reforge")
			if index < 0 || slices.Index(fired[index+1:], "semi_og_reforge") >= 0 {
				t.Fatalf("fired = %v, want semi_og_reforge once", fired)
			}
			if info := (*calls)[index].info; !deepEqual(info.auction, record) || !deepEqual(jsonModel(info.item), jsonModel(item)) {
				t.Error("the rule did not get the auction and item")
			}
		})
	}
}

func TestOneFailedAlertKeepsTheOtherAlertsForTheAuction(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	record := bson.D{
		{Key: "uuid", Value: "auction"},
		{Key: "auctioneer", Value: strings.Repeat("a", 32)},
		{Key: "category", Value: "armor"},
	}
	item := nbt.Compound{{Key: "tag", Value: nbt.Compound{{Key: "ExtraAttributes", Value: nbt.Compound{
		{Key: "uuid", Value: "item"},
		{Key: "id", Value: "TEST_HELMET"},
		{Key: "originTag", Value: "ITEM_MENU"},
		{Key: "modifier", Value: "forceful"},
	}}}}}
	kept := embeds.MakeAlert(1, ptr("kept"), 0)
	recordBuilds(f, func(r *rule) ([]store.Alert, error) {
		if r.name == "admin_spawned" {
			return nil, errors.New("lookup failed")
		}
		return []store.Alert{kept}, nil
	})
	alerts, err := f.tracker.onAuction(ctx, record, item, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(alerts) != 1 || *alerts[0].Content != "kept" {
		t.Fatalf("alerts = %v, want only the kept alert", alerts)
	}
	if got := errorMessages(f); !slices.Equal(got, []string{"Cannot process auction record."}) {
		t.Errorf("errors = %q", got)
	}
}

func ptr(text string) *string { return &text }

func scanFixture(t *testing.T, concurrency int) *fixture {
	t.Helper()
	f := newFixture(t, fixtureOptions{pageConcurrency: concurrency})
	f.setCursors(100_000, 0)
	return f
}

// concurrencies runs a page test with pages read one by one, as Python read
// them, and with pages read ahead.
var concurrencies = []int{1, DefaultPageConcurrency}

func TestStaleSnapshotNeverMovesTheCursorBack(t *testing.T) {
	f := scanFixture(t, 1)
	f.source.addActive(0, response{page: testPage(0, []int64{90_000}, 50_000)})
	if _, err := f.tracker.scanActive(ctx); err != nil {
		t.Fatal(err)
	}
	if f.active.appends != 0 {
		t.Error("the stale snapshot was processed")
	}
	if active, _ := f.tracker.Cursors(); active != 100_000 {
		t.Errorf("cursor = %d, want 100000", active)
	}
}

func TestNextPageIsReadWhileAllStartsExceedTheCutoff(t *testing.T) {
	for _, concurrency := range concurrencies {
		f := scanFixture(t, concurrency)
		f.source.addActive(0, response{page: testPage(0, []int64{150_000, 140_000}, 200_000)})
		f.source.addActive(1, response{page: testPage(1, []int64{130_000, 100_000}, 200_000)})
		if _, err := f.tracker.scanActive(ctx); err != nil {
			t.Fatal(err)
		}
		if concurrency == 1 && !slices.Equal(f.source.activeCalls, []int{0, 1}) {
			t.Errorf("pages read = %v, want [0 1]", f.source.activeCalls)
		}
		if got := f.active.ids(); !slices.Equal(got, []any{"0-0", "0-1", "1-0", "1-1"}) {
			t.Errorf("processed %v, want all four auctions", got)
		}
		if active, _ := f.tracker.Cursors(); active != 200_000 {
			t.Errorf("cursor = %d, want 200000", active)
		}
	}
}

func TestEmptyPageAndLastPageStopPagination(t *testing.T) {
	for _, concurrency := range concurrencies {
		for _, emptyTail := range []bool{true, false} {
			f := scanFixture(t, concurrency)
			f.source.addActive(0, response{page: testPage(0, []int64{180_000}, 200_000)})
			want, used := []int{0, 1}, []any{"0-0"}
			if emptyTail {
				f.source.addActive(1, response{page: testPage(1, nil, 200_000)})
			} else {
				f.source.addActive(1, response{page: testPage(1, []int64{175_000}, 200_000)})
				f.source.addActive(2, response{page: testPage(2, []int64{170_000}, 200_000)})
				want, used = []int{0, 1, 2}, []any{"0-0", "1-0", "2-0"}
			}
			if _, err := f.tracker.scanActive(ctx); err != nil {
				t.Fatal(err)
			}
			// Reading ahead may read page 2 after an empty page 1, but the
			// scan uses only the pages Python read.
			if got := f.source.calls(); concurrency == 1 && !slices.Equal(got, want) {
				t.Errorf("empty tail %v: pages read = %v, want %v", emptyTail, got, want)
			}
			if got := f.active.ids(); !slices.Equal(got, used) {
				t.Errorf("concurrency %d, empty tail %v: processed %v, want %v", concurrency, emptyTail, got, used)
			}
		}
	}
}

func TestFirstPageIsEnoughAtOrBelowTheCutoff(t *testing.T) {
	for _, concurrency := range concurrencies {
		for _, earliest := range []int64{99_999, 100_000} {
			f := scanFixture(t, concurrency)
			f.source.addActive(0, response{page: testPage(0, []int64{190_000, earliest}, 200_000)})
			if _, err := f.tracker.scanActive(ctx); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(f.source.calls(), []int{0}) {
				t.Errorf("pages read = %v, want only page 0", f.source.calls())
			}
		}
	}
}

func TestFailedPageFetchKeepsTheCheckpointAndSendsNoAlerts(t *testing.T) {
	for _, concurrency := range concurrencies {
		f := scanFixture(t, concurrency)
		failure := errors.New("connection reset")
		f.source.addActive(0, response{page: testPage(0, []int64{190_000}, 200_000)})
		f.source.addActive(1, response{err: failure})
		if _, err := f.tracker.scanActive(ctx); !errors.Is(err, failure) {
			t.Fatalf("got %v, want the fetch error", err)
		}
		if f.active.appends != 0 {
			t.Error("auctions were processed")
		}
		if active, _ := f.tracker.Cursors(); active != 100_000 {
			t.Errorf("cursor = %d, want 100000", active)
		}
	}
}

func TestChangedSnapshotKeepsTheCheckpointAndSendsNoAlerts(t *testing.T) {
	for _, concurrency := range concurrencies {
		f := scanFixture(t, concurrency)
		f.source.addActive(0, response{page: testPage(0, []int64{190_000}, 200_000)})
		f.source.addActive(1, response{page: testPage(1, []int64{170_000}, 260_000)})
		_, err := f.tracker.scanActive(ctx)
		if err == nil || !strings.Contains(err.Error(), "changed snapshots") {
			t.Fatalf("got %v, want the snapshot error", err)
		}
		if f.active.appends != 0 {
			t.Error("auctions were processed")
		}
		if active, _ := f.tracker.Cursors(); active != 100_000 {
			t.Errorf("cursor = %d, want 100000", active)
		}
	}
}

// failOnce returns a decoder that fails its first call with a non-NBT
// error, as the Python tests made decode_items raise RuntimeError.
func failOnce() func(string) (nbt.Compound, error) {
	var mu sync.Mutex
	calls := 0
	return func(string) (nbt.Compound, error) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if calls == 1 {
			return nil, errors.New("decode failed")
		}
		return nbt.Compound{}, nil
	}
}

func TestFailedDecodeKeepsBothScannerCheckpointsForRetry(t *testing.T) {
	for _, ended := range []bool{false, true} {
		f := scanFixture(t, 1)
		f.setCursors(100_000, 100_000)
		page := testPage(0, []int64{150_000}, 200_000)
		page.TotalPages = 1
		page.auctions[0].doc = append(page.auctions[0].doc,
			bson.E{Key: "timestamp", Value: 150_000}, bson.E{Key: "auction_id", Value: "0-0"})
		page.auctions[0].timestamp = field{value: 150_000, present: true}
		scan, queue := f.tracker.scanActive, f.active
		if ended {
			f.source.ended = []response{{page: page}, {page: page}}
			scan, queue = f.tracker.scanEnded, f.ended
		} else {
			f.source.addActive(0, response{page: page}, response{page: page})
		}
		f.tracker.decode = failOnce()
		if _, err := scan(ctx); err == nil || err.Error() != "decode failed" {
			t.Fatalf("got %v, want the decode error", err)
		}
		if active, endedCursor := f.tracker.Cursors(); active != 100_000 || endedCursor != 100_000 {
			t.Errorf("cursors = %d, %d, want both 100000", active, endedCursor)
		}
		if _, err := scan(ctx); err != nil {
			t.Fatal(err)
		}
		if queue.appends != 1 {
			t.Errorf("processed %d auctions, want 1", queue.appends)
		}
	}
}

func TestFailedDecodeOnTheSecondPageSendsNoFirstPageAlerts(t *testing.T) {
	for _, concurrency := range concurrencies {
		f := scanFixture(t, concurrency)
		second := testPage(1, []int64{100_000}, 200_000)
		second.auctions[0].doc = setField(second.auctions[0].doc, "item_bytes", "fail")
		f.source.addActive(0, response{page: testPage(0, []int64{190_000}, 200_000)})
		f.source.addActive(1, response{page: second})
		f.tracker.decode = func(itemBytes string) (nbt.Compound, error) {
			if itemBytes == "fail" {
				return nil, errors.New("decode failed")
			}
			return nbt.Compound{}, nil
		}
		if _, err := f.tracker.scanActive(ctx); err == nil {
			t.Fatal("the scan did not fail")
		}
		if f.active.appends != 0 {
			t.Error("first page auctions were processed")
		}
		if active, _ := f.tracker.Cursors(); active != 100_000 {
			t.Errorf("cursor = %d, want 100000", active)
		}
	}
}

func TestOverflowWithinTheNextMinuteReadsTheSecondPage(t *testing.T) {
	for _, concurrency := range concurrencies {
		f := scanFixture(t, concurrency)
		starts := make([]int64, 1000)
		for i := range starts {
			starts[i] = 150_000
		}
		f.source.addActive(0, response{page: testPage(0, starts, 160_000)})
		f.source.addActive(1, response{page: testPage(1, []int64{140_000, 99_999}, 160_000)})
		if _, err := f.tracker.scanActive(ctx); err != nil {
			t.Fatal(err)
		}
		if concurrency == 1 && !slices.Equal(f.source.activeCalls, []int{0, 1}) {
			t.Errorf("pages read = %v, want [0 1]", f.source.activeCalls)
		}
		if f.active.appends != 1001 {
			t.Errorf("processed %d auctions, want 1001", f.active.appends)
		}
		if active, _ := f.tracker.Cursors(); active != 160_000 {
			t.Errorf("cursor = %d, want 160000", active)
		}
	}
}

func TestAlertEmbedShowsTheUUIDWhenTheNameLookupFails(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.players.err = errors.New("KeyError")
	uuid := strings.Repeat("a", 32)
	record := bson.D{
		{Key: "uuid", Value: "auction"},
		{Key: "auctioneer", Value: uuid},
		{Key: "item_name", Value: "Item"},
		{Key: "starting_bid", Value: 1},
		{Key: "bin", Value: true},
	}
	embed, err := f.tracker.makeAuctionEmbed(ctx, record, nbt.Compound{})
	if err != nil {
		t.Fatal(err)
	}
	if embed.Author.Name != uuid {
		t.Errorf("author = %q, want the UUID", embed.Author.Name)
	}
	if len(f.logs.Messages(slog.LevelWarn)) == 0 {
		t.Error("no warning was logged")
	}
}

func TestRecentScanCursorsSurviveARestart(t *testing.T) {
	now := time.Now()
	recent := now.UnixMilli() - 60_000
	old := now.UnixMilli() - 3_600_000
	f := newFixture(t, fixtureOptions{})
	f.setCursors(recent, old)
	if err := f.tracker.saveCursors(ctx, nil); err != nil {
		t.Fatal(err)
	}
	restarted := newFixture(t, fixtureOptions{db: f.db})
	active, ended := restarted.tracker.Cursors()
	if active != recent {
		t.Errorf("active cursor = %d, want %d", active, recent)
	}
	// A cursor from before a long outage would alert on every auction.
	if ended != 0 {
		t.Errorf("ended cursor = %d, want 0", ended)
	}
}

func TestStoredAuctionsKeepTheDecodedItemOnly(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.tracker.logAuction(bson.D{{Key: "uuid", Value: "a"}, {Key: "item_bytes", Value: "raw"}},
		decodedItem{item: nbt.Compound{{Key: "id", Value: 1}}, ok: true}, false)
	f.tracker.logAuction(bson.D{{Key: "auction_id", Value: "b"}, {Key: "item_bytes", Value: "raw"}},
		decodedItem{item: nbt.Compound{{Key: "id", Value: 2}}, ok: true}, true)
	want := func(id string, n int) []bson.D {
		return []bson.D{{{Key: "item_data", Value: nbt.Compound{{Key: "id", Value: n}}}, {Key: "_id", Value: id}}}
	}
	if !deepEqual(jsonModel(f.active.docs[0]), jsonModel(want("a", 1)[0])) || len(f.active.docs) != 1 {
		t.Errorf("active uploads = %v", f.active.docs)
	}
	if !deepEqual(jsonModel(f.ended.docs[0]), jsonModel(want("b", 2)[0])) || len(f.ended.docs) != 1 {
		t.Errorf("ended uploads = %v", f.ended.docs)
	}
}

// --- tests/test_trackers.py ---

func TestFailedActiveUploadDoesNotSkipEndedUploads(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.active.flushErr = errors.New("disk full")
	if err := f.tracker.uploadQueue(ctx); !errors.Is(err, f.active.flushErr) {
		t.Fatalf("got %v, want the active error", err)
	}
	if f.ended.flushes != 1 {
		t.Errorf("ended flushes = %d, want 1", f.ended.flushes)
	}
}

func TestFailedActiveCloseDoesNotSkipTheEndedCollection(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.active.closeErr = errors.New("disk full")
	if err := f.tracker.Close(ctx); !errors.Is(err, f.active.closeErr) {
		t.Fatalf("got %v, want the active error", err)
	}
	if f.ended.closes != 1 {
		t.Errorf("ended closes = %d, want 1", f.ended.closes)
	}
}

func TestAuctionFailureWaitsForOtherTasks(t *testing.T) {
	failure := errors.New("failed request")
	completed := false
	err := both(func() error { return failure }, func() error {
		time.Sleep(10 * time.Millisecond)
		completed = true
		return nil
	})
	if !errors.Is(err, failure) {
		t.Fatalf("got %v, want the failure", err)
	}
	if !completed {
		t.Error("both returned before the other call finished")
	}
}

func TestAuctionPollUploadsTheSuccessfulScannerAfterAFailure(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.setCursors(1000, 1000)
	failure := errors.New("connection reset")
	f.source.addActive(0, response{err: failure})
	f.source.ended = []response{{page: &Page{LastUpdated: 2000, auctions: []*auction{newAuction(bson.D{
		{Key: "auction_id", Value: "ended"}, {Key: "timestamp", Value: 1500}, {Key: "item_bytes", Value: ""},
	})}}}}
	var seen []any
	f.ended.onFlush = func() { seen = f.ended.ids() }
	if _, err := f.tracker.Poll(ctx); !errors.Is(err, failure) {
		t.Fatalf("got %v, want the active scanner's error", err)
	}
	if !slices.Equal(seen, []any{"ended"}) || f.ended.flushes != 1 {
		t.Errorf("the upload saw %v after %d flushes, want the ended auction once", seen, f.ended.flushes)
	}
}

func TestAuctionFetchRejectsAMalformedResponse(t *testing.T) {
	_, err := ParsePage([]byte(`{"success": false}`))
	if !errors.Is(err, errNoAuctions) {
		t.Fatalf("got %v, want the missing list error", err)
	}
}

func TestBadAuctionDoesNotStopTheBatch(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.active.appendErrs = []error{errors.New("bad item")}
	records := []*auction{newAuction(bson.D{{Key: "uuid", Value: "bad"}}), newAuction(bson.D{{Key: "uuid", Value: "good"}})}
	items := []decodedItem{{item: nbt.Compound{}, ok: true}, {item: nbt.Compound{}, ok: true}}
	if _, err := f.tracker.processActive(ctx, records, items, []bool{true, true}); err != nil {
		t.Fatal(err)
	}
	if f.active.appends != 2 || !slices.Equal(f.active.ids(), []any{"good"}) {
		t.Errorf("appends = %d, queued %v", f.active.appends, f.active.ids())
	}
	if len(errorMessages(f)) != 1 {
		t.Errorf("errors = %q, want one", errorMessages(f))
	}
}

func TestFailedAlertDoesNotRepeatTheScannedAuctions(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.setCursors(1000, 0)
	page := func(updated int64) *Page {
		return &Page{LastUpdated: updated, auctions: []*auction{
			newAuction(bson.D{{Key: "uuid", Value: "a"}, {Key: "start", Value: 1500}, {Key: "item_bytes", Value: ""}}),
			newAuction(bson.D{{Key: "uuid", Value: "b"}, {Key: "start", Value: 1500}, {Key: "item_bytes", Value: ""}}),
		}}
	}
	f.source.addActive(0, response{page: page(2000)}, response{page: page(3000)})
	f.active.appendErrs = []error{errors.New("player lookup failed")}
	for range 2 {
		if _, err := f.tracker.scanActive(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if f.active.appends != 2 {
		t.Errorf("processed %d auctions, want 2", f.active.appends)
	}
	if active, _ := f.tracker.Cursors(); active != 3000 {
		t.Errorf("cursor = %d, want 3000", active)
	}
	if len(errorMessages(f)) != 1 {
		t.Errorf("errors = %q, want one", errorMessages(f))
	}
}

// unchangedPages serves pages that match the cursors, so the scanners only
// compute their delays: 40 s for active and 30 s for ended at t = 1000 s.
func unchangedPages(f *fixture) {
	f.clock.set(1000)
	f.setCursors(980_000, 970_000)
	f.source.addActive(0, response{page: &Page{LastUpdated: 980_000}})
	f.source.ended = []response{{page: &Page{LastUpdated: 970_000}}}
}

func TestUploadFailureKeepsTheScannerSchedule(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	unchangedPages(f)
	f.active.flushErr = errors.New("mongo down")
	delay, err := f.tracker.Poll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if delay != 30*time.Second {
		t.Errorf("delay = %v, want 30s", delay)
	}
	if got := errorMessages(f); !slices.Equal(got, []string{"Cannot upload auction records."}) {
		t.Errorf("errors = %q", got)
	}
}

func TestLateAuctionAPIBacksOffUntilItUpdates(t *testing.T) {
	f := newFixture(t, fixtureOptions{now: 1000})
	if got := f.tracker.nextDelay(activeScanner, 950_000, false); got != 10*time.Second {
		t.Errorf("delay = %v, want 10s", got)
	}
	var delays []time.Duration
	for range 6 {
		delays = append(delays, f.tracker.nextDelay(activeScanner, 900_000, false))
	}
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 16 * time.Second}
	if !slices.Equal(delays, want) {
		t.Errorf("delays = %v, want %v", delays, want)
	}
	if got := f.tracker.nextDelay(endedScanner, 900_000, false); got != time.Second {
		t.Errorf("ended delay = %v, want 1s", got)
	}
	if got := f.tracker.nextDelay(activeScanner, 900_000, true); got != time.Second {
		t.Errorf("delay after an update = %v, want 1s", got)
	}
}

func TestEndedAuctionsDecodeInTheBackgroundAndUploadInOrder(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.setCursors(0, 1000)
	f.source.ended = []response{{page: &Page{LastUpdated: 2000, auctions: []*auction{
		newAuction(bson.D{{Key: "auction_id", Value: "a"}, {Key: "item_bytes", Value: "x"}, {Key: "timestamp", Value: 1500}}),
		newAuction(bson.D{{Key: "auction_id", Value: "b"}, {Key: "item_bytes", Value: "y"}, {Key: "timestamp", Value: 1500}}),
	}}}}
	var mu sync.Mutex
	var decoded []string
	f.tracker.decode = func(itemBytes string) (nbt.Compound, error) {
		mu.Lock()
		decoded = append(decoded, itemBytes)
		mu.Unlock()
		return nbt.Compound{}, nil
	}
	if _, err := f.tracker.scanEnded(ctx); err != nil {
		t.Fatal(err)
	}
	slices.Sort(decoded)
	if !slices.Equal(decoded, []string{"x", "y"}) {
		t.Errorf("decoded %v", decoded)
	}
	if got := f.ended.ids(); !slices.Equal(got, []any{"a", "b"}) {
		t.Errorf("uploaded %v, want [a b]", got)
	}
}

func TestMalformedAuctionItemsAreSkipped(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.tracker.decode = nbt.DecodeSingle
	records := []*auction{newAuction(bson.D{{Key: "uuid", Value: "a"}}), newAuction(bson.D{{Key: "uuid", Value: "b"}, {Key: "item_bytes", Value: "not base64!"}})}
	items, err := f.tracker.decodeItems(ctx, records, "uuid")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.tracker.processActive(ctx, records, items, []bool{true, true}); err != nil {
		t.Fatal(err)
	}
	if len(f.active.docs) != 0 {
		t.Errorf("queued %v", f.active.ids())
	}
	want := []string{"Skipped malformed item data in auction a.", "Skipped malformed item data in auction b."}
	if got := f.logs.Messages(slog.LevelWarn); !slices.Equal(got, want) {
		t.Errorf("warnings = %q, want %q", got, want)
	}
}

func TestLeatherColorsUseTheLow24Bits(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	record := bson.D{
		{Key: "uuid", Value: "a"},
		{Key: "item_name", Value: "Boots"},
		{Key: "bin", Value: true},
		{Key: "starting_bid", Value: 1},
		{Key: "auctioneer", Value: strings.Repeat("b", 32)},
	}
	item := toNBT(mustJSON(t, `{"tag": {"display": {"color": 17970262}, "ExtraAttributes": {"id": "TEST_HELMET"}}}`)).(nbt.Compound)
	embed, err := f.tracker.makeAuctionEmbed(ctx, record, item)
	if err != nil {
		t.Fatal(err)
	}
	if embed.Color != 0x123456 || !strings.HasSuffix(embed.Thumbnail.URL, "/123456.png") {
		t.Errorf("color = %#x, thumbnail = %s", embed.Color, embed.Thumbnail.URL)
	}
}

func TestPollIntervalMatchesTheExistingBot(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	if f.tracker.Name() != "AuctionTrackerCog" || f.tracker.Interval() != 15*time.Second {
		t.Errorf("name = %s, interval = %v", f.tracker.Name(), f.tracker.Interval())
	}
}

// --- tests/test_notifications.py ---

func TestFailedAuctionAlertSaveKeepsTheScanCheckpointForRetry(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.setCursors(100_000, 0)
	record := bson.D{
		{Key: "uuid", Value: "auction"},
		{Key: "auctioneer", Value: strings.Repeat("a", 32)},
		{Key: "item_name", Value: "Soul"},
		{Key: "start", Value: 150_000},
		{Key: "bin", Value: true},
		{Key: "starting_bid", Value: 1},
		{Key: "item_bytes", Value: ""},
	}
	f.source.addActive(0,
		response{page: &Page{LastUpdated: 200_000, auctions: []*auction{newAuction(record)}}},
		response{page: &Page{LastUpdated: 200_000, auctions: []*auction{newAuction(record)}}})
	f.tracker.decode = func(string) (nbt.Compound, error) {
		return toNBT(mustJSON(t, `{"tag": {"ExtraAttributes": {"uuid": "item", "id": "CAKE_SOUL"}}}`)).(nbt.Compound), nil
	}
	failure := errors.New("disk I/O error")
	f.db.SetWriteHook(func(point store.WritePoint, tracker string) error {
		if point == store.PointSave && tracker == StateName {
			return failure
		}
		return nil
	})
	if _, err := f.tracker.scanActive(ctx); !errors.Is(err, failure) {
		t.Fatalf("got %v, want the save error", err)
	}
	if active, _ := f.tracker.Cursors(); active != 100_000 {
		t.Errorf("cursor = %d, want 100000", active)
	}
	if due, err := f.db.DueAlerts(ctx, math.Inf(1)); err != nil || len(due) != 0 {
		t.Fatalf("due alerts = %d, %v, want none", len(due), err)
	}
	f.db.SetWriteHook(nil)
	if _, err := f.tracker.scanActive(ctx); err != nil {
		t.Fatal(err)
	}
	if active, _ := f.tracker.Cursors(); active != 200_000 {
		t.Errorf("cursor = %d, want 200000", active)
	}
	restarted := newFixture(t, fixtureOptions{db: f.db})
	if raw, _ := restarted.tracker.cursors.Get(activeCursor); string(raw) != "200000" {
		t.Errorf("saved cursor = %s, want 200000", raw)
	}
	due, err := f.db.DueAlerts(ctx, math.Inf(1))
	if err != nil || len(due) != 1 {
		t.Fatalf("due alerts = %d, %v, want one", len(due), err)
	}
	if !strings.Contains(string(due[0].Embeds[0]), `"title":"Soul"`) {
		t.Errorf("embed = %s, want the Soul title", due[0].Embeds[0])
	}
	if due[0].ChannelID != constants.CakeSoulAuctionsChannel {
		t.Errorf("channel = %d", due[0].ChannelID)
	}
}

func TestAuctionPollLogsADatabaseErrorFromTheCursorSave(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	unchangedPages(f)
	f.source.active[0] = []response{{page: &Page{LastUpdated: 945_000}}}
	f.source.ended = []response{{page: &Page{LastUpdated: 947_000}}}
	f.setCursors(945_000, 947_000)
	f.db.SetWriteHook(func(store.WritePoint, string) error { return errors.New("database is locked") })
	delay, err := f.tracker.Poll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if delay != 5*time.Second {
		t.Errorf("delay = %v, want 5s", delay)
	}
	if got := errorMessages(f); !slices.Equal(got, []string{"Cannot save the auction scan cursors."}) {
		t.Errorf("errors = %q", got)
	}
}
