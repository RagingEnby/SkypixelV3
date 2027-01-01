package auctionhouse

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/RagingEnby/SkypixelV3/internal/embeds"
	"github.com/RagingEnby/SkypixelV3/internal/nbt"
	"github.com/RagingEnby/SkypixelV3/internal/safego"
	"github.com/RagingEnby/SkypixelV3/internal/store"
)

// The tests in this file check that a panic in a worker goroutine comes
// back as a *safego.PanicError and does not stop the process.

func panicValue(t *testing.T, err error) any {
	t.Helper()
	var panicked *safego.PanicError
	if !errors.As(err, &panicked) {
		t.Fatalf("got %v, want a *safego.PanicError", err)
	}
	return panicked.Value
}

func TestBothReturnsPanicsAsErrors(t *testing.T) {
	err := both(func() error { panic("first") }, func() error { panic("second") })
	text := err.Error()
	if !strings.Contains(text, "panic: first") || !strings.Contains(text, "panic: second") {
		t.Errorf("got %q, want both panics", text)
	}
	if value := panicValue(t, both(func() error { return nil }, func() error { panic("second") })); value != "second" {
		t.Errorf("value = %v, want second", value)
	}
}

func TestParallelReturnsAPanicAsAnError(t *testing.T) {
	err := parallel(context.Background(), 100, func(i int) error {
		if i == 37 {
			panic("item 37")
		}
		return nil
	})
	if value := panicValue(t, err); value != "item 37" {
		t.Errorf("value = %v, want item 37", value)
	}
}

// panickingSource panics on the scripted page or on the ended page, and
// otherwise reads from the fake source.
type panickingSource struct {
	*fakeSource
	page  int // the active page that panics, or -1 for none
	ended bool
}

func (s *panickingSource) Active(ctx context.Context, number int) (*Page, error) {
	if number == s.page {
		panic("active page read")
	}
	return s.fakeSource.Active(ctx, number)
}

func (s *panickingSource) Ended(ctx context.Context) (*Page, error) {
	if s.ended {
		panic("ended page read")
	}
	return s.fakeSource.Ended(ctx)
}

func TestPanickingPageFetchFailsTheScan(t *testing.T) {
	for _, concurrency := range concurrencies {
		f := scanFixture(t, concurrency)
		f.source.addActive(0, response{page: testPage(0, []int64{190_000}, 200_000)})
		// Page 1 is read on a goroutine of its own, even with no read-ahead.
		f.tracker.source = &panickingSource{fakeSource: f.source, page: 1}
		_, err := f.tracker.scanActive(ctx)
		if value := panicValue(t, err); value != "active page read" {
			t.Errorf("concurrency %d: value = %v, want the page read panic", concurrency, value)
		}
		if f.active.appends != 0 {
			t.Errorf("concurrency %d: auctions were processed", concurrency)
		}
		if active, _ := f.tracker.Cursors(); active != 100_000 {
			t.Errorf("concurrency %d: cursor = %d, want 100000", concurrency, active)
		}
	}
}

func TestPollReturnsAScannerPanicAsAnError(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.setCursors(100_000, 100_000)
	f.source.addActive(0, response{page: testPage(0, []int64{90_000}, 200_000)})
	f.tracker.source = &panickingSource{fakeSource: f.source, page: -1, ended: true}
	_, err := f.tracker.Poll(ctx)
	if value := panicValue(t, err); value != "ended page read" {
		t.Errorf("value = %v, want the ended scanner's panic", value)
	}
	// The active scanner still ran to the end.
	if got := f.source.calls(); !slices.Equal(got, []int{0}) {
		t.Errorf("active pages read = %v, want [0]", got)
	}

	f = newFixture(t, fixtureOptions{})
	f.tracker.source = &panickingSource{fakeSource: f.source, page: 0}
	f.source.ended = []response{{page: testPage(0, nil, 200_000)}}
	if value := panicValue(t, func() error { _, err := f.tracker.Poll(ctx); return err }()); value != "active page read" {
		t.Errorf("value = %v, want the active scanner's panic", value)
	}
}

func TestPanickingAlertBuildIsLoggedAndKeepsTheOtherAlerts(t *testing.T) {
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
			panic("build failed")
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
	lines := f.logs.Lines(slog.LevelError)
	if len(lines) != 1 || lines[0].Message != "Cannot process auction record." {
		t.Fatalf("errors = %+v", lines)
	}
	if value := panicValue(t, lines[0].Error); value != "build failed" {
		t.Errorf("value = %v, want the build panic", value)
	}
}
