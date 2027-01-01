package auctionhouse

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/RagingEnby/SkypixelV3/internal/nbt"
)

const (
	seenSnapshot1 int64 = 1_798_000_000_000
	seenSnapshot2 int64 = seenSnapshot1 + 60_000
	seenSnapshot3 int64 = seenSnapshot2 + 60_000
)

// bin is an auction on a seen test page.
type bin struct {
	id             string
	start, updated int64
}

// seenPage returns a page of a listing with the given number of pages.
func seenPage(t *testing.T, snapshot int64, total int, bins ...bin) response {
	t.Helper()
	var records []string
	for _, b := range bins {
		records = append(records, fmt.Sprintf(
			`{"uuid":%q,"start":%d,"end":%d,"last_updated":%d,"bin":true,"item_bytes":%q,"item_name":"Memento","auctioneer":"seller","starting_bid":1500000}`,
			b.id, b.start, b.start+3_600_000, b.updated, b.id))
	}
	return response{page: parsedPage(t, fmt.Sprintf(`{"lastUpdated":%d,"totalPages":%d,"auctions":[%s]}`, snapshot, total, strings.Join(records, ",")))}
}

// old is an auction from long ago. A scan reads no page after it.
var old = bin{id: "old", start: 1000, updated: seenSnapshot1 - 600_000}

// seenFixture returns a tracker whose last scan was snapshot 1.
func seenFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t, fixtureOptions{now: float64(seenSnapshot3)/1000 + 1})
	f.setCursors(seenSnapshot1, 0)
	return f
}

// scan runs one active scan and returns the auctions it uploaded.
func (f *fixture) scan(t *testing.T) []any {
	t.Helper()
	before := len(f.active.ids())
	if _, err := f.tracker.scanActive(context.Background()); err != nil {
		t.Fatal(err)
	}
	return f.active.ids()[before:]
}

func TestAuctionListedASnapshotLateIsHandledOnce(t *testing.T) {
	f := seenFixture(t)
	f.tracker.decode = func(id string) (nbt.Compound, error) {
		return nbt.Compound{{Key: "tag", Value: nbt.Compound{{Key: "ExtraAttributes", Value: nbt.Compound{
			{Key: "id", Value: "TEST_MEMENTO"}, {Key: "uuid", Value: id}, {Key: "edition", Value: 5},
		}}}}}, nil
	}
	inTime := bin{"in-time", seenSnapshot1 + 50_000, seenSnapshot1 + 50_000}
	late := bin{"late", seenSnapshot2 - 20_000, seenSnapshot2 - 20_000}
	changed := bin{"late", late.start, seenSnapshot3 + 1000}
	f.source.addActive(0,
		seenPage(t, seenSnapshot1, 2, old),
		seenPage(t, seenSnapshot2, 2, inTime, old),
		seenPage(t, seenSnapshot3, 2, late, inTime, old),
		seenPage(t, seenSnapshot3+60_000, 2, late, inTime, old),
		seenPage(t, seenSnapshot3+120_000, 2, changed, inTime, old),
	)
	for i, want := range []struct {
		uploaded []any
		alerts   int
	}{{nil, 0}, {[]any{"in-time"}, 1}, {[]any{"late"}, 2}, {nil, 2}, {[]any{"late"}, 2}} {
		if got := f.scan(t); !slices.Equal(got, want.uploaded) {
			t.Errorf("scan %d uploaded %v, want %v", i, got, want.uploaded)
		}
		alerts, err := f.db.DueAlerts(context.Background(), math.Inf(1))
		if err != nil {
			t.Fatal(err)
		}
		if len(alerts) != want.alerts {
			t.Errorf("%d alerts after scan %d, want %d", len(alerts), i, want.alerts)
		}
	}
}

// The alert rules must see a late auction as new, but not one that was
// handled before and then changed.
func TestLateAuctionIsNewAndAChangedOneIsNot(t *testing.T) {
	seen := (*seenAuctions)(nil).next([]*Page{seenPage(t, seenSnapshot2, 2, bin{"a", seenSnapshot2 - 9000, seenSnapshot2 - 9000}, old).page})
	if got, want := seen.cutoff(seenSnapshot2), seenSnapshot2-scanOverlap.Milliseconds(); got != want {
		t.Errorf("cutoff = %d, want %d", got, want)
	}
	page := seenPage(t, seenSnapshot3, 2,
		bin{"a", seenSnapshot2 - 9000, seenSnapshot2 - 9000},
		bin{"a", seenSnapshot2 - 9000, seenSnapshot2 + 5},
		bin{"late", seenSnapshot2 - 9000, seenSnapshot2 - 9000}).page
	want := [][2]bool{{true, true}, {true, false}, {false, false}}
	for i, record := range page.auctions {
		at, _ := toNumber(record.changedAt())
		if known, same := seen.check(record, at); [2]bool{known, same} != want[i] {
			t.Errorf("auction %d: known %v, same %v, want %v", i, known, same, want[i])
		}
	}
}

// Without the last snapshot, a scan cannot tell late auctions from those
// handled before the restart, so it must take neither.
func TestFirstScanAfterARestartTakesOnlyNewerChanges(t *testing.T) {
	f := seenFixture(t)
	handled := bin{"handled", seenSnapshot1 - 9000, seenSnapshot1 - 9000}
	newer := bin{"newer", seenSnapshot1 + 9000, seenSnapshot1 + 9000}
	late := bin{"late", seenSnapshot2 - 1000, seenSnapshot2 - 1000}
	f.source.addActive(0,
		seenPage(t, seenSnapshot2, 2, newer, handled, old),
		seenPage(t, seenSnapshot3, 2, late, newer, handled, old),
	)
	for i, want := range [][]any{{"newer"}, {"late"}} {
		if got := f.scan(t); !slices.Equal(got, want) {
			t.Errorf("scan %d uploaded %v, want %v", i, got, want)
		}
	}
}

func TestFailedScanDoesNotMarkItsAuctionsAsSeen(t *testing.T) {
	f := seenFixture(t)
	late := bin{"late", seenSnapshot1 - 9000, seenSnapshot1 - 9000}
	f.source.addActive(0, seenPage(t, seenSnapshot1, 2, old),
		seenPage(t, seenSnapshot2, 2, late, old), seenPage(t, seenSnapshot2, 2, late, old))
	f.scan(t)
	f.tracker.decode = failOnce()
	if _, err := f.tracker.scanActive(context.Background()); err == nil {
		t.Fatal("the scan did not fail")
	}
	if got := f.scan(t); !slices.Equal(got, []any{"late"}) {
		t.Errorf("uploaded %v, want the late auction", got)
	}
}

// Auctions below the pages that were read are unknown, so the next scan must
// not take them for late ones.
func TestPagesThatWereNotReadLimitTheOverlap(t *testing.T) {
	recent := bin{"recent", 1000, seenSnapshot2 - 5000}
	for _, c := range []struct {
		total int
		want  int64
	}{{2, seenSnapshot2 - 4999}, {1, seenSnapshot2 - scanOverlap.Milliseconds()}} {
		seen := (*seenAuctions)(nil).next([]*Page{seenPage(t, seenSnapshot2, c.total, recent).page})
		if got := seen.cutoff(seenSnapshot2); got != c.want {
			t.Errorf("%d pages: cutoff = %d, want %d", c.total, got, c.want)
		}
	}
}

func TestForgetsAuctionsBeforeTheOverlap(t *testing.T) {
	seen := (*seenAuctions)(nil).next([]*Page{seenPage(t, seenSnapshot1, 1, bin{"a", 1000, seenSnapshot1 - 1}).page})
	seen = seen.next([]*Page{seenPage(t, seenSnapshot2, 1, old).page})
	if len(seen.updated) != 0 {
		t.Errorf("remembers %v", seen.updated)
	}
}
